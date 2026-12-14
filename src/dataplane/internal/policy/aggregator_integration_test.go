//go:build integration

package policy

import (
	"context"
	"fmt"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func newAggregatorTestClient(t *testing.T) *redis.Client {
	t.Helper()
	redisURL := os.Getenv("REDIS_URL")
	if redisURL == "" {
		redisURL = "redis://localhost:6379"
	}
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		t.Fatalf("Failed to parse REDIS_URL: %v", err)
	}
	client := redis.NewClient(opts)
	if err := client.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("Redis not reachable at %s: %v", redisURL, err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// uniqueTenant isolates each test's keys so no FlushDB is needed against a shared Redis.
func uniqueTenant(t *testing.T) string {
	return fmt.Sprintf("agg-%s-%d", t.Name(), time.Now().UnixNano())
}

// testLimiter wires a limiter and its aggregator to a fake clock so ticks run synchronously.
type testLimiter struct {
	*RateLimiter
	agg *aggregator
}

func newTestLimiter(client redis.UniversalClient, clock *fakeClock) testLimiter {
	rl := NewRateLimiter(client)
	rl.now = clock.Now
	return testLimiter{RateLimiter: rl, agg: newAggregator(rl)}
}

func (l testLimiter) tick() { l.agg.tick(context.Background()) }

func (l testLimiter) record(tenant string, n, limit int, shards int, divisor int64) int {
	allowed := 0
	for i := 0; i < n; i++ {
		if l.CheckAndRecord(tenant, "r", shards, limit, divisor).Allowed {
			allowed++
		}
	}
	return allowed
}

func (l testLimiter) sums(tenant string) windowSums {
	st := l.lookup(TargetKey{TenantID: tenant, RouteID: "r"})
	if st == nil || st.sums.Load() == nil {
		return windowSums{}
	}
	return *st.sums.Load()
}

// redisTotal sums every salt shard of a window directly in Redis, and checks each key has a TTL.
func redisTotal(t *testing.T, client *redis.Client, tenant string, shards int, window, divisor int64) int64 {
	t.Helper()
	var total int64
	for j := 0; j < shards; j++ {
		k := rateLimitKey(tenant, "r", j, window)
		v, err := client.Get(context.Background(), k).Int64()
		if err == redis.Nil {
			continue
		}
		if err != nil {
			t.Fatalf("GET %s: %v", k, err)
		}
		ttl := client.TTL(context.Background(), k).Val()
		if ttl <= 0 || ttl > time.Duration(2*divisor)*time.Second {
			t.Fatalf("key %s has TTL %v, want (0, %ds]", k, ttl, 2*divisor)
		}
		total += v
	}
	return total
}

func cleanupWindows(t *testing.T, client *redis.Client, tenant string, shards int, windows ...int64) {
	t.Cleanup(func() {
		for _, w := range windows {
			for j := 0; j < shards; j++ {
				client.Del(context.Background(), rateLimitKey(tenant, "r", j, w))
			}
		}
	})
}

func TestAggregator_Integration_FlushesWithTTLAndReadsBack(t *testing.T) {
	client := newAggregatorTestClient(t)
	start := windowStart(time.Now(), 60)
	clock := newFakeClock(start.Add(5 * time.Second))
	l := newTestLimiter(client, clock)
	tenant, w := uniqueTenant(t), start.Unix()/60
	cleanupWindows(t, client, tenant, 3, w)

	l.record(tenant, 7, 100, 3, 60)
	l.tick()

	if got := redisTotal(t, client, tenant, 3, w, 60); got != 7 {
		t.Fatalf("Redis total = %d, want 7", got)
	}
	st := l.lookup(TargetKey{TenantID: tenant, RouteID: "r"})
	if p := st.pending[0].Load() + st.pending[1].Load(); p != 0 {
		t.Fatalf("pending = %d after a successful flush, want 0", p)
	}
	if s := l.sums(tenant); s.window != w || s.current != 7 {
		t.Fatalf("sums = %+v, want window %d current 7", s, w)
	}
}

func TestAggregator_Integration_TwoInstancesConverge(t *testing.T) {
	client := newAggregatorTestClient(t)
	start := windowStart(time.Now(), 60)
	clock := newFakeClock(start.Add(5 * time.Second))
	a, b := newTestLimiter(client, clock), newTestLimiter(client, clock)
	tenant, w := uniqueTenant(t), start.Unix()/60
	cleanupWindows(t, client, tenant, 2, w)

	a.record(tenant, 3, 10, 2, 60)
	b.record(tenant, 4, 10, 2, 60)
	a.tick()
	b.tick()
	a.tick()

	for name, l := range map[string]testLimiter{"A": a, "B": b} {
		if s := l.sums(tenant); s.current != 7 {
			t.Fatalf("instance %s current = %d, want global 7", name, s.current)
		}
	}
	// Each instance now sees 7 of 10 used: only 3 more are admitted between them.
	if got := a.record(tenant, 5, 10, 2, 60); got != 3 {
		t.Fatalf("A admitted %d after convergence, want 3", got)
	}
}

func TestAggregator_Integration_RolloverReadsPreviousWindow(t *testing.T) {
	client := newAggregatorTestClient(t)
	start := windowStart(time.Now(), 60)
	clock := newFakeClock(start.Add(50 * time.Second))
	a := newTestLimiter(client, clock)
	tenant, w := uniqueTenant(t), start.Unix()/60
	cleanupWindows(t, client, tenant, 1, w, w+1)

	a.record(tenant, 6, 10, 1, 60)
	a.tick()

	// 200ms into the next window; another instance flushes a late count for the previous one.
	clock.Set(start.Add(60*time.Second + 200*time.Millisecond))
	a.tick()
	if s := a.sums(tenant); s.window != w+1 || s.prev != 6 || s.current != 0 {
		t.Fatalf("sums after rollover = %+v, want window %d prev 6 current 0", s, w+1)
	}
	if err := client.IncrBy(context.Background(), rateLimitKey(tenant, "r", 0, w), 2).Err(); err != nil {
		t.Fatal(err)
	}
	a.tick()
	if s := a.sums(tenant); s.prev != 8 {
		t.Fatalf("prev = %d, want 8 (late flush from another instance)", s.prev)
	}

	// Half way through: prev 8 weighs 4, so 6 more fit under 10.
	clock.Set(start.Add(90 * time.Second))
	if got := a.record(tenant, 10, 10, 1, 60); got != 6 {
		t.Fatalf("admitted %d, want 6", got)
	}
}

func TestAggregator_Integration_PreviousWindowSettles(t *testing.T) {
	client := newAggregatorTestClient(t)
	start := windowStart(time.Now(), 60)
	clock := newFakeClock(start.Add(59 * time.Second))
	l := newTestLimiter(client, clock)
	tenant, w := uniqueTenant(t), start.Unix()/60
	cleanupWindows(t, client, tenant, 1, w, w+1)

	l.record(tenant, 5, 100, 1, 60)
	l.tick()
	clock.Set(start.Add(62 * time.Second)) // 2s into the next window: prev is final after this read
	l.tick()
	if s := l.sums(tenant); s.prev != 5 {
		t.Fatalf("prev = %d, want 5", s.prev)
	}

	// Writes to a settled window are not re-read.
	client.IncrBy(context.Background(), rateLimitKey(tenant, "r", 0, w), 100)
	l.tick()
	if s := l.sums(tenant); s.prev != 5 {
		t.Fatalf("prev = %d after settle, want 5 (not re-read)", s.prev)
	}
}

// failingHook fails pipelines and/or reads while the flags are set.
type failingHook struct {
	failPipelines atomic.Bool
	pipelines     atomic.Int32
}

func (h *failingHook) DialHook(next redis.DialHook) redis.DialHook          { return next }
func (h *failingHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook { return next }
func (h *failingHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		h.pipelines.Add(1)
		if h.failPipelines.Load() {
			err := &net.OpError{Op: "write", Err: fmt.Errorf("injected pipeline failure")}
			for _, c := range cmds {
				c.SetErr(err)
			}
			return err
		}
		return next(ctx, cmds)
	}
}

func TestAggregator_Integration_FailedFlushIsRetriedOnce(t *testing.T) {
	client := newAggregatorTestClient(t)
	hook := &failingHook{}
	client.AddHook(hook)
	start := windowStart(time.Now(), 60)
	clock := newFakeClock(start.Add(5 * time.Second))
	l := newTestLimiter(client, clock)
	tenant, w := uniqueTenant(t), start.Unix()/60
	cleanupWindows(t, client, tenant, 1, w)

	l.record(tenant, 4, 10, 1, 60)
	hook.failPipelines.Store(true)
	l.tick()

	st := l.lookup(TargetKey{TenantID: tenant, RouteID: "r"})
	if p := st.pending[w&1].Load(); p != 4 {
		t.Fatalf("pending = %d after a failed flush, want the 4 counts back", p)
	}
	// Still enforced locally: 4 used, 6 left.
	if got := l.record(tenant, 10, 10, 1, 60); got != 6 {
		t.Fatalf("admitted %d during the outage, want 6", got)
	}

	hook.failPipelines.Store(false)
	l.tick()
	if got := redisTotal(t, client, tenant, 1, w, 60); got != 10 {
		t.Fatalf("Redis total = %d after recovery, want exactly 10 (no double count)", got)
	}
}

func TestAggregator_Integration_DegradedModeKeepsLastKnownSums(t *testing.T) {
	client := newAggregatorTestClient(t)
	hook := &failingHook{}
	client.AddHook(hook)
	start := windowStart(time.Now(), 60)
	clock := newFakeClock(start.Add(5 * time.Second))
	l := newTestLimiter(client, clock)
	tenant, w := uniqueTenant(t), start.Unix()/60
	cleanupWindows(t, client, tenant, 1, w)

	// Another instance has used 5.
	client.IncrBy(context.Background(), rateLimitKey(tenant, "r", 0, w), 5)
	l.record(tenant, 1, 10, 1, 60)
	l.tick()
	if s := l.sums(tenant); s.current != 6 {
		t.Fatalf("current = %d, want 6", s.current)
	}

	hook.failPipelines.Store(true)
	for i := 0; i < 5; i++ {
		l.tick()
	}
	if s := l.sums(tenant); s.current != 6 {
		t.Fatalf("current = %d during outage, want last known 6", s.current)
	}
	if got := l.record(tenant, 10, 10, 1, 60); got != 4 {
		t.Fatalf("admitted %d during outage, want 4", got)
	}
}

func TestAggregator_Integration_EvictsIdleTargetsAndFlushesStragglers(t *testing.T) {
	client := newAggregatorTestClient(t)
	start := windowStart(time.Now(), 3600)
	clock := newFakeClock(start.Add(time.Second))
	l := newTestLimiter(client, clock)
	tenant, w := uniqueTenant(t), start.Unix()/3600
	cleanupWindows(t, client, tenant, 1, w)

	l.record(tenant, 1, 10, 1, 3600)
	l.tick()
	st := l.lookup(TargetKey{TenantID: tenant, RouteID: "r"})

	clock.Add(idleEvictAfter + time.Second)
	l.tick()
	if l.lookup(TargetKey{TenantID: tenant, RouteID: "r"}) != nil {
		t.Fatal("idle target was not evicted")
	}

	// A request that loaded the old map just before eviction counts into the old state.
	st.pending[w&1].Add(1)
	l.tick()
	if got := redisTotal(t, client, tenant, 1, w, 3600); got != 2 {
		t.Fatalf("Redis total = %d, want 2 (straggler flushed from the graveyard)", got)
	}
	if len(l.agg.graveyard) != 0 {
		t.Fatalf("graveyard still holds %d targets", len(l.agg.graveyard))
	}
}

func TestAggregator_Integration_FinalFlushOnShutdown(t *testing.T) {
	client := newAggregatorTestClient(t)
	rl := NewRateLimiter(client)
	tenant := uniqueTenant(t)
	w := time.Now().Unix() / 3600
	cleanupWindows(t, client, tenant, 1, w, w-1)

	ctx, cancel := context.WithCancel(context.Background())
	done := rl.StartBackgroundAggregator(ctx)
	for i := 0; i < 3; i++ {
		rl.CheckAndRecord(tenant, "r", 1, 10, 3600)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("aggregator did not stop")
	}
	if got := redisTotal(t, client, tenant, 1, time.Now().Unix()/3600, 3600); got != 3 {
		t.Fatalf("Redis total = %d after shutdown, want 3", got)
	}
}
