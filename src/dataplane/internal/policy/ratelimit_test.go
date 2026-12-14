package policy

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// fakeClock lets tests place requests at exact points inside a window.
type fakeClock struct{ t atomic.Int64 }

func newFakeClock(t time.Time) *fakeClock {
	c := &fakeClock{}
	c.t.Store(t.UnixNano())
	return c
}
func (c *fakeClock) Now() time.Time      { return time.Unix(0, c.t.Load()) }
func (c *fakeClock) Add(d time.Duration) { c.t.Add(int64(d)) }
func (c *fakeClock) Set(t time.Time)     { c.t.Store(t.UnixNano()) }

// windowStart returns the start of the minute window that contains t.
func windowStart(t time.Time, divisor int64) time.Time {
	return time.Unix(t.Unix()/divisor*divisor, 0)
}

func newLimiterAt(t time.Time) (*RateLimiter, *fakeClock) {
	clock := newFakeClock(t)
	rl := NewRateLimiter(nil)
	rl.now = clock.Now
	return rl, clock
}

func admit(rl *RateLimiter, n, limit int) int {
	allowed := 0
	for i := 0; i < n; i++ {
		if rl.CheckAndRecord("tenant", "route", 1, limit, 60).Allowed {
			allowed++
		}
	}
	return allowed
}

func TestFormatRateLimitKey(t *testing.T) {
	key, bufPtr := FormatRateLimitKey("tenant-abc", "route-xyz", 3, 28500000)
	defer redisKeyPool.Put(bufPtr)
	if want := "metergate:rate:tenant-abc:route-xyz:28500000:3"; key != want {
		t.Fatalf("got %q, want %q", key, want)
	}
	if got := rateLimitKey("tenant-abc", "route-xyz", 3, 28500000); got != key {
		t.Fatalf("rateLimitKey = %q, want %q", got, key)
	}
}

func TestFormatRateLimitKey_ZeroAlloc(t *testing.T) {
	if raceEnabled {
		t.Skip("alloc counts are unreliable under -race")
	}
	allocs := testing.AllocsPerRun(1000, func() {
		_, bufPtr := FormatRateLimitKey("tenant-abc", "route-xyz", 7, 28500000)
		redisKeyPool.Put(bufPtr)
	})
	if allocs != 0 {
		t.Fatalf("FormatRateLimitKey allocated %.1f times per call, want 0", allocs)
	}
}

func TestRandomSalt(t *testing.T) {
	if s := randomSalt(1); s != 0 {
		t.Fatalf("single shard salt = %d, want 0", s)
	}
	seen := map[int]bool{}
	for i := 0; i < 1000; i++ {
		s := randomSalt(5)
		if s < 0 || s >= 5 {
			t.Fatalf("salt %d out of [0,5)", s)
		}
		seen[s] = true
	}
	if len(seen) != 5 {
		t.Fatalf("expected all 5 salts to be used, saw %v", seen)
	}
}

func TestCheckAndRecord_CountsLocallyUpToLimit(t *testing.T) {
	rl, _ := newLimiterAt(windowStart(time.Now(), 60).Add(10 * time.Second))

	for i := 0; i < 10; i++ {
		q := rl.CheckAndRecord("tenant", "route", 1, 10, 60)
		if !q.Allowed {
			t.Fatalf("request %d denied, want allowed", i)
		}
		if want := 10 - i - 1; q.Remaining != want {
			t.Fatalf("request %d remaining = %d, want %d", i, q.Remaining, want)
		}
	}
	q := rl.CheckAndRecord("tenant", "route", 1, 10, 60)
	if q.Allowed || q.Remaining != 0 {
		t.Fatalf("11th request = %+v, want denied with 0 remaining", q)
	}
}

func TestCheckAndRecord_ResetIsWindowEnd(t *testing.T) {
	start := windowStart(time.Now(), 60)
	rl, _ := newLimiterAt(start.Add(25 * time.Second))
	q := rl.CheckAndRecord("tenant", "route", 1, 10, 60)
	if !q.Reset.Equal(start.Add(60 * time.Second)) {
		t.Fatalf("reset = %v, want %v", q.Reset, start.Add(60*time.Second))
	}
}

func TestCheckAndRecord_SlidingWindowWeightsPrevious(t *testing.T) {
	cases := []struct {
		name    string
		into    time.Duration // time into the current window
		prev    int64
		current int64
		want    int // admitted out of 20 attempts, limit 10
	}{
		{"start of window, prev full", 0, 10, 0, 0},
		{"half way, prev full", 30 * time.Second, 10, 0, 5},
		{"90% in, prev full", 54 * time.Second, 10, 0, 9},
		{"half way, prev and current", 30 * time.Second, 10, 3, 2},
		{"empty prev", 30 * time.Second, 0, 4, 6},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start := windowStart(time.Now(), 60)
			rl, _ := newLimiterAt(start.Add(tc.into))
			st := rl.target(TargetKey{"tenant", "route"}, 1, 60)
			st.sums.Store(&windowSums{window: start.Unix() / 60, prev: tc.prev, current: tc.current})

			if got := admit(rl, 20, 10); got != tc.want {
				t.Fatalf("admitted %d, want %d", got, tc.want)
			}
		})
	}
}

func TestCheckAndRecord_StaleSumsRollOver(t *testing.T) {
	start := windowStart(time.Now(), 60)
	rl, _ := newLimiterAt(start.Add(30 * time.Second))
	st := rl.target(TargetKey{"tenant", "route"}, 1, 60)
	w := start.Unix() / 60

	// Aggregator still on the previous window: its current is our prev.
	st.sums.Store(&windowSums{window: w - 1, prev: 99, current: 10})
	if got := admit(rl, 20, 10); got != 5 {
		t.Fatalf("admitted %d with sums one window behind, want 5", got)
	}

	// Sums older than one window carry no weight.
	rl2, _ := newLimiterAt(start.Add(30 * time.Second))
	st2 := rl2.target(TargetKey{"tenant", "route"}, 1, 60)
	st2.sums.Store(&windowSums{window: w - 2, prev: 99, current: 99})
	if got := admit(rl2, 20, 10); got != 10 {
		t.Fatalf("admitted %d with stale sums, want 10", got)
	}
}

func TestCheckAndRecord_UnflushedPreviousWindowCountsAsPrev(t *testing.T) {
	start := windowStart(time.Now(), 60)
	rl, clock := newLimiterAt(start.Add(59 * time.Second))
	if got := admit(rl, 10, 10); got != 10 {
		t.Fatalf("admitted %d in first window, want 10", got)
	}

	// No aggregator tick: the 10 local counts are still pending for the previous window.
	clock.Set(start.Add(90 * time.Second))
	if got := admit(rl, 20, 10); got != 5 {
		t.Fatalf("admitted %d half way through next window, want 5", got)
	}
}

func TestCheckAndRecord_ConcurrentAdmissionIsExact(t *testing.T) {
	rl, _ := newLimiterAt(windowStart(time.Now(), 60).Add(time.Second))
	const limit = 500
	var allowed atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < 50; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				if rl.CheckAndRecord("tenant", "route", 4, limit, 60).Allowed {
					allowed.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if got := allowed.Load(); got != limit {
		t.Fatalf("admitted %d of 2500 concurrent requests, want exactly %d", got, limit)
	}
}

func TestCheckAndRecord_PlanChangeUpdatesTarget(t *testing.T) {
	rl, _ := newLimiterAt(time.Now())
	rl.CheckAndRecord("tenant", "route", 1, 10, 60)
	rl.CheckAndRecord("tenant", "route", 3, 10, 1)
	st := rl.lookup(TargetKey{"tenant", "route"})
	if st.divisor.Load() != 1 || st.shardCount.Load() != 3 {
		t.Fatalf("divisor=%d shards=%d, want 1 and 3", st.divisor.Load(), st.shardCount.Load())
	}
}

func TestCheckAndRecord_TargetsAreIndependent(t *testing.T) {
	rl, _ := newLimiterAt(windowStart(time.Now(), 60).Add(time.Second))
	for i := 0; i < 3; i++ {
		rl.CheckAndRecord("tenant-a", "route", 1, 3, 60)
	}
	if rl.CheckAndRecord("tenant-a", "route", 1, 3, 60).Allowed {
		t.Fatal("tenant-a should be limited")
	}
	if !rl.CheckAndRecord("tenant-b", "route", 1, 3, 60).Allowed {
		t.Fatal("tenant-b must not share tenant-a's quota")
	}
	if !rl.CheckAndRecord("tenant-a", "other", 1, 3, 60).Allowed {
		t.Fatal("another route must not share the quota")
	}
}

func TestCheckAndRecord_ZeroAlloc(t *testing.T) {
	if raceEnabled {
		t.Skip("alloc counts are unreliable under -race")
	}
	rl := NewRateLimiter(nil)
	rl.CheckAndRecord("tenant", "route", 3, 1<<30, 60) // first call creates the target
	allocs := testing.AllocsPerRun(1000, func() {
		rl.CheckAndRecord("tenant", "route", 3, 1<<30, 60)
	})
	if allocs != 0 {
		t.Fatalf("CheckAndRecord allocated %.1f times per call, want 0", allocs)
	}
}

func TestRetryAfter(t *testing.T) {
	const minute = int64(60 * time.Second)
	cases := []struct {
		name             string
		prev, cur, limit int64
		weight           float64
		untilEnd         int64
		want             time.Duration
	}{
		// prev 10 at weight 0.5 → 5; with cur 5 the total is 10. Needs weight < 0.5 → just past now.
		{"prev decays almost now", 10, 5, 10, 0.5, minute / 2, time.Second},
		// prev 20, cur 2: needs weight < 8/20 = 0.4, i.e. (0.75-0.4) × 60s.
		{"prev decay", 20, 2, 10, 0.75, 15 * int64(time.Second), 21 * time.Second},
		// cur alone fills the window: wait to the end, then until cur×weight' < limit.
		{"current full", 0, 20, 10, 0.5, 30 * int64(time.Second), 60 * time.Second},
		{"current exactly at limit", 3, 10, 10, 0.5, 30 * int64(time.Second), 30 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := retryAfter(tc.prev, tc.cur, tc.limit, tc.weight, tc.untilEnd, minute)
			if got != tc.want {
				t.Fatalf("retryAfter = %v, want %v", got, tc.want)
			}
			if got%time.Second != 0 || got < time.Second {
				t.Fatalf("retryAfter %v must be whole seconds ≥ 1s", got)
			}
		})
	}
}

func TestCheckAndRecord_DeniedHasRetryAfter(t *testing.T) {
	start := windowStart(time.Now(), 60)
	rl, _ := newLimiterAt(start.Add(30 * time.Second))
	admit(rl, 10, 10)
	q := rl.CheckAndRecord("tenant", "route", 1, 10, 60)
	if q.Allowed {
		t.Fatal("expected denial")
	}
	// Window ends in 30s; then 10 counts at weight w' must drop below 10, i.e. right away.
	if q.RetryAfter != 30*time.Second {
		t.Fatalf("RetryAfter = %v, want 30s", q.RetryAfter)
	}
}

func TestRollTo(t *testing.T) {
	cases := []struct {
		name string
		in   *windowSums
		w    int64
		want windowSums
	}{
		{"nil", nil, 10, windowSums{window: 10}},
		{"same window", &windowSums{window: 10, prev: 1, current: 2}, 10, windowSums{window: 10, prev: 1, current: 2}},
		{"next window", &windowSums{window: 9, prev: 1, current: 2}, 10, windowSums{window: 10, prev: 2}},
		{"gap", &windowSums{window: 7, prev: 1, current: 2}, 10, windowSums{window: 10}},
	}
	for _, tc := range cases {
		if got := rollTo(tc.in, tc.w); got != tc.want {
			t.Errorf("%s: rollTo = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestSumShards(t *testing.T) {
	ok := []*redis.StringCmd{
		redis.NewStringResult("4", nil),
		redis.NewStringResult("", redis.Nil),
		redis.NewStringResult("6", nil),
	}
	if sum, good := sumShards(ok); !good || sum != 10 {
		t.Fatalf("sumShards = %d, %v; want 10, true", sum, good)
	}
	bad := []*redis.StringCmd{
		redis.NewStringResult("4", nil),
		redis.NewStringResult("", errTestRead),
	}
	if _, good := sumShards(bad); good {
		t.Fatal("a failed GET must fail the whole sum")
	}
}

var errTestRead = &testErr{"injected read failure"}

type testErr struct{ s string }

func (e *testErr) Error() string { return e.s }

func TestLookupMissingTarget(t *testing.T) {
	rl := NewRateLimiter(nil)
	if rl.lookup(TargetKey{"nope", "nope"}) != nil {
		t.Fatal("lookup of unknown target must return nil")
	}
	if !strings.HasPrefix(rateLimitKey("t", "r", 0, 1), "metergate:rate:t:r:") {
		t.Fatal("unexpected key prefix")
	}
}
