package policy

import (
	"math"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/redis/go-redis/v9"
)

// RateLimiter is a sliding-window counter shared across Data Plane instances.
//
// The request path never talks to Redis: it counts into per-target atomics. The aggregator
// (aggregator.go) flushes those counts with INCRBY every 100ms and reads back the global sums.
type RateLimiter struct {
	client redis.UniversalClient
	shards [32]targetShard
	now    func() time.Time
}

type TargetKey struct {
	TenantID string
	RouteID  string
}

// targetShard is copy-on-write: readers load the map pointer without locking, writers
// (new target, eviction) copy the map under mu. Both are rare.
type targetShard struct {
	mu sync.Mutex
	m  atomic.Pointer[map[TargetKey]*targetState]
	_  [48]byte
}

// targetState is written by the request path (pending, lastSeen) and by the aggregator (sums).
type targetState struct {
	key        TargetKey
	shardCount atomic.Int64
	divisor    atomic.Int64

	// pending holds local counts not yet flushed to Redis, indexed by window parity.
	pending [2]atomic.Int64
	// sums is the last global view published by the aggregator.
	sums     atomic.Pointer[windowSums]
	lastSeen atomic.Int64 // unix nanos of the last request
}

type windowSums struct {
	window  int64 // window index the counts belong to
	current int64 // global count for window
	prev    int64 // global count for window-1
}

// Quota is the outcome of one CheckAndRecord call.
type Quota struct {
	Allowed    bool
	Remaining  int
	Reset      time.Time     // end of the current window
	RetryAfter time.Duration // set when denied
}

func NewRateLimiter(client redis.UniversalClient) *RateLimiter {
	rl := &RateLimiter{client: client, now: time.Now}
	for i := range rl.shards {
		empty := make(map[TargetKey]*targetState)
		rl.shards[i].m.Store(&empty)
	}
	return rl
}

func (rl *RateLimiter) getShardIndex(tenantID, routeID string) uint32 {
	hash := uint32(2166136261)
	for i := 0; i < len(tenantID); i++ {
		hash ^= uint32(tenantID[i])
		hash *= 16777619
	}
	for i := 0; i < len(routeID); i++ {
		hash ^= uint32(routeID[i])
		hash *= 16777619
	}
	return hash % uint32(len(rl.shards))
}

func (rl *RateLimiter) lookup(key TargetKey) *targetState {
	shard := &rl.shards[rl.getShardIndex(key.TenantID, key.RouteID)]
	return (*shard.m.Load())[key]
}

// target returns the state for key, creating it on first use (one allocation per target).
func (rl *RateLimiter) target(key TargetKey, shardCount int, divisor int64) *targetState {
	shard := &rl.shards[rl.getShardIndex(key.TenantID, key.RouteID)]
	if st := (*shard.m.Load())[key]; st != nil {
		if st.divisor.Load() != divisor || st.shardCount.Load() != int64(shardCount) {
			// Plan changed for this tenant: new limits apply from the next flush.
			st.divisor.Store(divisor)
			st.shardCount.Store(int64(shardCount))
		}
		return st
	}
	return rl.createTarget(shard, key, shardCount, divisor)
}

func (rl *RateLimiter) createTarget(shard *targetShard, key TargetKey, shardCount int, divisor int64) *targetState {
	shard.mu.Lock()
	defer shard.mu.Unlock()
	old := *shard.m.Load()
	if st := old[key]; st != nil {
		return st
	}
	st := &targetState{key: key}
	st.shardCount.Store(int64(shardCount))
	st.divisor.Store(divisor)
	next := make(map[TargetKey]*targetState, len(old)+1)
	for k, v := range old {
		next[k] = v
	}
	next[key] = st
	shard.m.Store(&next)
	return st
}

// CheckAndRecord admits one request if the sliding-window estimate is below limit:
//
//	estimate = prev × (time left in window / window) + current + pending
//
// It never blocks and never does I/O. Admission is exact per instance (CAS on pending); across
// instances the error is bounded by one aggregator tick of traffic.
func (rl *RateLimiter) CheckAndRecord(tenantID, routeID string, shardCount, limit int, divisor int64) Quota {
	now := rl.now()
	st := rl.target(TargetKey{TenantID: tenantID, RouteID: routeID}, shardCount, divisor)
	st.lastSeen.Store(now.UnixNano())

	windowNanos := divisor * int64(time.Second)
	w := now.UnixNano() / windowNanos
	windowEnd := (w + 1) * windowNanos
	weight := float64(windowEnd-now.UnixNano()) / float64(windowNanos)

	prev, cur := st.globalCounts(w)
	// Unflushed local counts from the previous window still belong to prev.
	prev += st.pending[(w+1)&1].Load()
	pending := &st.pending[w&1]

	for {
		p := pending.Load()
		estimate := float64(prev)*weight + float64(cur+p)
		if estimate >= float64(limit) {
			return Quota{
				Reset:      time.Unix(0, windowEnd),
				RetryAfter: retryAfter(prev, cur+p, int64(limit), weight, windowEnd-now.UnixNano(), windowNanos),
			}
		}
		if pending.CompareAndSwap(p, p+1) {
			remaining := limit - int(math.Ceil(estimate)) - 1
			if remaining < 0 {
				remaining = 0
			}
			return Quota{Allowed: true, Remaining: remaining, Reset: time.Unix(0, windowEnd)}
		}
	}
}

// globalCounts returns the aggregator's view of (prev, current) as seen from window w.
func (st *targetState) globalCounts(w int64) (prev, cur int64) {
	s := st.sums.Load()
	switch {
	case s == nil:
		return 0, 0
	case s.window == w:
		return s.prev, s.current
	case s.window == w-1: // aggregator has not rolled over yet
		return s.current, 0
	default:
		return 0, 0
	}
}

// retryAfter is how long until the estimate drops below limit with no new traffic.
func retryAfter(prev, cur, limit int64, weight float64, untilEnd, windowNanos int64) time.Duration {
	var wait int64
	if cur < limit && prev > 0 {
		// Wait for prev's weight to decay: prev × weight' + cur < limit.
		target := float64(limit-cur) / float64(prev)
		wait = int64((weight - target) * float64(windowNanos))
	} else {
		// This window is full on its own; in the next one it becomes prev.
		wait = untilEnd
		if cur > 0 {
			wait += int64((1 - float64(limit)/float64(cur)) * float64(windowNanos))
		}
	}
	// Retry-After has 1s resolution; round up so clients never retry early.
	d := (time.Duration(wait) + time.Second - 1).Truncate(time.Second)
	if d < time.Second {
		d = time.Second
	}
	return d
}

var redisKeyPool = sync.Pool{
	New: func() interface{} {
		b := make([]byte, 0, 128)
		return &b
	},
}

// FormatRateLimitKey builds a Redis key in a pooled buffer. The returned string aliases the
// buffer, so it is only valid until bufPtr goes back to redisKeyPool.
func FormatRateLimitKey(tenantID, routeID string, salt int, windowUnix int64) (string, *[]byte) {
	bufPtr := redisKeyPool.Get().(*[]byte)
	buf := (*bufPtr)[:0]

	buf = append(buf, "metergate:rate:"...)
	buf = append(buf, tenantID...)
	buf = append(buf, ':')
	buf = append(buf, routeID...)
	buf = append(buf, ':')
	buf = strconv.AppendInt(buf, windowUnix, 10)
	buf = append(buf, ':')
	buf = strconv.AppendInt(buf, int64(salt), 10)
	*bufPtr = buf

	return unsafe.String(unsafe.SliceData(buf), len(buf)), bufPtr
}
