package policy

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/telemetry"
	"github.com/redis/go-redis/v9"
)

const (
	aggregateInterval = 100 * time.Millisecond
	// After this long into a window, other instances have flushed their late counts for the
	// previous window, so its sum is final and no longer re-read.
	prevSettleAfter = time.Second
	// Targets with no local traffic for this long are dropped from memory.
	idleEvictAfter    = 60 * time.Second
	finalFlushTimeout = time.Second
)

// StartBackgroundAggregator flushes local counts and refreshes global sums every 100ms, in one
// Redis round trip per tick. On ctx cancellation it flushes once more and closes the returned channel.
// It runs off the request path, so it is free to allocate.
func (rl *RateLimiter) StartBackgroundAggregator(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		agg := newAggregator(rl)
		ticker := time.NewTicker(aggregateInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				flushCtx, cancel := context.WithTimeout(context.Background(), finalFlushTimeout)
				agg.tick(flushCtx)
				cancel()
				return
			case <-ticker.C:
				agg.tick(ctx)
			}
		}
	}()
	return done
}

type aggregator struct {
	rl *RateLimiter
	// settled[key] is the window whose prev sum is final.
	settled map[TargetKey]int64
	// graveyard holds targets evicted last tick. A request that loaded the old map just before
	// eviction may still have counted into them, so they get one more flush.
	graveyard []*targetState
}

func newAggregator(rl *RateLimiter) *aggregator {
	return &aggregator{rl: rl, settled: make(map[TargetKey]int64)}
}

type targetWork struct {
	st      *targetState
	window  int64
	flushed [2]int64 // [0] current window, [1] previous window
	incr    [2]*redis.IntCmd
	cur     []*redis.StringCmd
	prev    []*redis.StringCmd // nil when prev is settled
}

// tick runs one aggregation round: INCRBY+EXPIRE for local counts (atomic per key inside
// MULTI/EXEC, so no key is left without a TTL) and GET for every salt shard.
func (a *aggregator) tick(ctx context.Context) {
	now := a.rl.now()
	var pipe redis.Pipeliner
	var work []targetWork
	flushes := 0

	queue := func(st *targetState, reads bool) {
		if pipe == nil {
			pipe = a.rl.client.TxPipeline()
		}
		tw := a.queue(ctx, pipe, st, now, reads)
		if tw.incr[0] != nil || tw.incr[1] != nil {
			flushes++
		}
		work = append(work, tw)
	}
	for i := range a.rl.shards {
		for _, st := range *a.rl.shards[i].m.Load() {
			queue(st, true)
		}
	}
	buried := a.graveyard
	a.graveyard = nil
	for _, st := range buried {
		queue(st, false)
	}

	if pipe == nil {
		telemetry.MarkRateLimitAggregated(now)
		return
	}

	op := "PIPELINE_GET"
	if flushes > 0 {
		op = "PIPELINE_INCRBY"
	}
	start := time.Now()
	_, execErr := pipe.Exec(ctx)
	telemetry.RedisOperationDuration.WithLabelValues(op).Observe(time.Since(start).Seconds())

	healthy := true
	for i := range work {
		if !a.apply(&work[i], now) {
			healthy = false
		}
	}
	for _, st := range buried {
		if st.pending[0].Load() != 0 || st.pending[1].Load() != 0 {
			a.graveyard = append(a.graveyard, st) // flush failed; try again next tick
		}
	}
	if healthy {
		telemetry.MarkRateLimitAggregated(now)
	} else if execErr != nil && !errors.Is(execErr, redis.Nil) {
		slog.WarnContext(ctx, "rate limit aggregation degraded; enforcing with last known sums and local counts", "error", execErr)
	}

	a.evictIdle(now)
}

func (a *aggregator) queue(ctx context.Context, pipe redis.Pipeliner, st *targetState, now time.Time, reads bool) targetWork {
	divisor := st.divisor.Load()
	shards := st.shardCount.Load()
	windowNanos := divisor * int64(time.Second)
	w := now.UnixNano() / windowNanos
	tw := targetWork{st: st, window: w}
	ttl := time.Duration(2*divisor) * time.Second
	tenant, route := st.key.TenantID, st.key.RouteID

	for i, win := range [2]int64{w, w - 1} {
		n := st.pending[win&1].Swap(0)
		if n == 0 {
			continue
		}
		tw.flushed[i] = n
		k := rateLimitKey(tenant, route, randomSalt(shards), win)
		tw.incr[i] = pipe.IncrBy(ctx, k, n)
		pipe.Expire(ctx, k, ttl)
	}

	// Publish the flushed counts before the round trip, so requests in the meantime still see them.
	s := rollTo(st.sums.Load(), w)
	s.current += tw.flushed[0]
	s.prev += tw.flushed[1]
	st.sums.Store(&s)

	if !reads {
		return tw
	}
	tw.cur = make([]*redis.StringCmd, shards)
	for j := range tw.cur {
		tw.cur[j] = pipe.Get(ctx, rateLimitKey(tenant, route, j, w))
	}
	if a.settled[st.key] != w {
		tw.prev = make([]*redis.StringCmd, shards)
		for j := range tw.prev {
			tw.prev[j] = pipe.Get(ctx, rateLimitKey(tenant, route, j, w-1))
		}
	}
	return tw
}

// apply publishes what the round trip returned. It reports false if any part of it failed.
func (a *aggregator) apply(tw *targetWork, now time.Time) bool {
	st := tw.st
	ok := true
	s := *st.sums.Load()

	for i, cmd := range tw.incr {
		if cmd == nil || cmd.Err() == nil {
			continue
		}
		// Not applied (or unknown): count again next tick. An ambiguous failure may double count,
		// which errs on the side of limiting.
		win := tw.window - int64(i)
		st.pending[win&1].Add(tw.flushed[i])
		if i == 0 {
			s.current -= tw.flushed[i]
		} else {
			s.prev -= tw.flushed[i]
		}
		ok = false
	}

	if tw.cur != nil {
		if cur, readOK := sumShards(tw.cur); readOK {
			s.current = cur
		} else {
			ok = false
		}
	}
	if tw.prev != nil {
		if prev, readOK := sumShards(tw.prev); readOK {
			s.prev = prev
			windowStart := time.Unix(0, tw.window*st.divisor.Load()*int64(time.Second))
			if now.Sub(windowStart) >= prevSettleAfter {
				a.settled[st.key] = tw.window
			}
		} else {
			ok = false
		}
	}
	st.sums.Store(&s)
	return ok
}

// rollTo returns s as seen from window w. A one-window step turns current into prev.
func rollTo(s *windowSums, w int64) windowSums {
	switch {
	case s == nil:
		return windowSums{window: w}
	case s.window == w:
		return *s
	case s.window == w-1:
		return windowSums{window: w, prev: s.current}
	default:
		return windowSums{window: w}
	}
}

func sumShards(cmds []*redis.StringCmd) (int64, bool) {
	var sum int64
	for _, cmd := range cmds {
		v, err := cmd.Int64()
		if errors.Is(err, redis.Nil) {
			continue
		}
		if err != nil {
			return 0, false
		}
		sum += v
	}
	return sum, true
}

func (a *aggregator) evictIdle(now time.Time) {
	cutoff := now.Add(-idleEvictAfter).UnixNano()
	for i := range a.rl.shards {
		shard := &a.rl.shards[i]
		var idle []TargetKey
		for k, st := range *shard.m.Load() {
			if st.lastSeen.Load() < cutoff && st.pending[0].Load() == 0 && st.pending[1].Load() == 0 {
				idle = append(idle, k)
			}
		}
		if len(idle) == 0 {
			continue
		}
		shard.mu.Lock()
		old := *shard.m.Load()
		next := make(map[TargetKey]*targetState, len(old))
		for k, v := range old {
			next[k] = v
		}
		for _, k := range idle {
			if st := next[k]; st != nil && st.lastSeen.Load() < cutoff {
				delete(next, k)
				delete(a.settled, k)
				a.graveyard = append(a.graveyard, st)
			}
		}
		shard.m.Store(&next)
		shard.mu.Unlock()
	}
}

// rateLimitKey is the allocating variant used by the aggregator, where go-redis keeps the
// key until the pipeline returns.
func rateLimitKey(tenantID, routeID string, salt int, window int64) string {
	k, bufPtr := FormatRateLimitKey(tenantID, routeID, salt, window)
	s := string([]byte(k))
	redisKeyPool.Put(bufPtr)
	return s
}

func randomSalt(shardCount int64) int {
	if shardCount <= 1 {
		return 0
	}
	return rand.IntN(int(shardCount))
}
