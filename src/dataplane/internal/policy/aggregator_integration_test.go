//go:build integration

package policy

import (
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// failFirstPipelineHook makes the first pipeline execution fail without reaching Redis,
// simulating a transient network error while the aggregator is applying EXPIRE commands.
type failFirstPipelineHook struct{ pipelines atomic.Int32 }

func (h *failFirstPipelineHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *failFirstPipelineHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return next
}
func (h *failFirstPipelineHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if h.pipelines.Add(1) == 1 {
			return &net.OpError{Op: "write", Err: fmt.Errorf("injected failure")}
		}
		return next(ctx, cmds)
	}
}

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

func shardKey(tenant, route string, window int64, shard int) string {
	return "metergate:rate:" + tenant + ":" + route + ":" + strconv.FormatInt(window, 10) + ":" + strconv.Itoa(shard)
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for: %s", timeout, what)
}

func ttlOf(client *redis.Client, key string) time.Duration {
	d, _ := client.TTL(context.Background(), key).Result()
	return d
}

func l1Sum(rl *RateLimiter, tenant, route string) (int, bool) {
	s := rl.sumShards[rl.getShardIndex(tenant, route)]
	s.RLock()
	defer s.RUnlock()
	v, ok := s.data[TargetKey{TenantID: tenant, RouteID: route}]
	return v, ok
}

// A one-hour divisor keeps the window stable for the duration of a test (no boundary flakes).
const stableDivisor = 3600

func TestAggregator_Integration_SetsTTLOnLateCreatedShards(t *testing.T) {
	client := newAggregatorTestClient(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tenant, route := uniqueTenant(t), "r"
	rl := NewRateLimiter(client)
	rl.Track(tenant, route, 3, stableDivisor)
	rl.StartBackgroundAggregator(ctx)

	window := time.Now().Unix() / stableDivisor
	k0, k2 := shardKey(tenant, route, window, 0), shardKey(tenant, route, window, 2)
	t.Cleanup(func() { client.Del(context.Background(), k0, k2) })

	// Shard 0 appears first (INCR creates it with no TTL)...
	client.Incr(ctx, k0)
	waitFor(t, 2*time.Second, "TTL on shard 0", func() bool { return ttlOf(client, k0) > 0 })

	// ...shard 2 appears later in the same window. It must still get a TTL (the original bug).
	client.Incr(ctx, k2)
	waitFor(t, 2*time.Second, "TTL on late-created shard 2", func() bool { return ttlOf(client, k2) > 0 })

	if got := ttlOf(client, k2); got > 2*stableDivisor*time.Second {
		t.Errorf("TTL %s exceeds 2x window", got)
	}
}

func TestAggregator_Integration_SetsTTLOnSingleShard(t *testing.T) {
	client := newAggregatorTestClient(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tenant, route := uniqueTenant(t), "r"
	rl := NewRateLimiter(client)
	rl.Track(tenant, route, 1, stableDivisor)
	rl.StartBackgroundAggregator(ctx)

	k := shardKey(tenant, route, time.Now().Unix()/stableDivisor, 0)
	t.Cleanup(func() { client.Del(context.Background(), k) })

	client.IncrBy(ctx, k, 4)
	waitFor(t, 2*time.Second, "TTL on single shard key", func() bool { return ttlOf(client, k) > 0 })
	waitFor(t, 2*time.Second, "L1 sum == 4", func() bool { v, _ := l1Sum(rl, tenant, route); return v == 4 })
}

// Uses 1-second windows (TTL = 2s) to prove keys are actually removed across a window rollover,
// including keys created right before the boundary that discovery may have missed.
func TestAggregator_Integration_KeysExpireAcrossWindowRollover(t *testing.T) {
	client := newAggregatorTestClient(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tenant, route := uniqueTenant(t), "r"
	rl := NewRateLimiter(client)
	rl.Track(tenant, route, 1, 1)
	rl.StartBackgroundAggregator(ctx)
	time.Sleep(250 * time.Millisecond) // let the aggregator observe the target once

	k := shardKey(tenant, route, time.Now().Unix(), 0)
	client.Incr(ctx, k)

	waitFor(t, 8*time.Second, "key to be expired by TTL/rollover sweep", func() bool {
		n, _ := client.Exists(ctx, k).Result()
		return n == 0
	})
}

func TestAggregator_Integration_RetriesExpireAfterPipelineFailure(t *testing.T) {
	client := newAggregatorTestClient(t)
	hook := &failFirstPipelineHook{}
	client.AddHook(hook)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tenant, route := uniqueTenant(t), "r"
	rl := NewRateLimiter(client)
	rl.Track(tenant, route, 1, stableDivisor)
	rl.StartBackgroundAggregator(ctx)

	k := shardKey(tenant, route, time.Now().Unix()/stableDivisor, 0)
	t.Cleanup(func() { client.Del(context.Background(), k) })

	client.Incr(ctx, k)
	waitFor(t, 3*time.Second, "TTL after a failed first pipeline", func() bool { return ttlOf(client, k) > 0 })
	if hook.pipelines.Load() < 2 {
		t.Errorf("expected the EXPIRE pipeline to be retried, executions=%d", hook.pipelines.Load())
	}
}

// Verifies that if a key is created in window W0 right before rollover (so W0 discovery never sees it)
// and the first rollover EXPIRE pipeline in W0+1 fails, PrevExpireWindows retries the rollover sweep
// on the next tick while LastExpireWindow remains at W0+1.
func TestAggregator_Integration_RetriesRolloverSweepAfterPipelineFailure(t *testing.T) {
	client := newAggregatorTestClient(t)
	hook := &failFirstPipelineHook{}
	client.AddHook(hook)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Align to the first 400ms of a 1-second window so the aggregator observes W0 with no keys first.
	for time.Now().Nanosecond() > 400_000_000 {
		time.Sleep(10 * time.Millisecond)
	}
	w0 := time.Now().Unix()

	tenant, route := uniqueTenant(t), "r"
	k0 := shardKey(tenant, route, w0, 0)
	t.Cleanup(func() { client.Del(context.Background(), k0) })

	rl := NewRateLimiter(client)
	rl.Track(tenant, route, 1, 1)
	rl.StartBackgroundAggregator(ctx)

	// Let at least one tick observe W0 with sum == 0 (sets LastExpireWindow = w0, no pipeline yet).
	time.Sleep(200 * time.Millisecond)

	// Wait for the clock to cross into W0+1, then create k0 (simulating a boundary write that W0
	// discovery missed; since the clock is now >= W0+1, only the rollover sweep ever targets k0).
	waitFor(t, 2*time.Second, "window rollover past w0", func() bool { return time.Now().Unix() > w0 })
	client.Incr(ctx, k0)

	waitFor(t, 3*time.Second, "TTL on previous window key after failed first rollover pipeline", func() bool {
		return ttlOf(client, k0) > 0
	})
	execAfterRetry := hook.pipelines.Load()
	if execAfterRetry < 2 {
		t.Errorf("expected rollover EXPIRE pipeline to be retried via PrevExpireWindows, executions=%d", execAfterRetry)
	}

	// Since no requests occurred in W0+1, rolling over into W0+2 must NOT queue an EXPIRE pipeline.
	w1 := time.Now().Unix()
	waitFor(t, 2*time.Second, "rollover past idle window w1", func() bool { return time.Now().Unix() > w1 })
	time.Sleep(250 * time.Millisecond)
	if got := hook.pipelines.Load(); got != execAfterRetry {
		t.Errorf("expected idle window rollover to skip EXPIRE pipeline, executions before=%d after=%d", execAfterRetry, got)
	}
}

// toggleFailHook fails EXPIRE pipelines and/or GETs on keys with a given prefix while the
// corresponding flag is set, so a test can steer the aggregator through partial outages.
type toggleFailHook struct {
	failPipelines atomic.Bool
	failReads     atomic.Bool
	readPrefix    string
}

func (h *toggleFailHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *toggleFailHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if h.failReads.Load() && cmd.Name() == "get" {
			if args := cmd.Args(); len(args) > 1 {
				if k, ok := args[1].(string); ok && len(k) >= len(h.readPrefix) && k[:len(h.readPrefix)] == h.readPrefix {
					err := &net.OpError{Op: "read", Err: fmt.Errorf("injected read failure")}
					cmd.SetErr(err)
					return err
				}
			}
		}
		return next(ctx, cmd)
	}
}
func (h *toggleFailHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if h.failPipelines.Load() {
			return &net.OpError{Op: "write", Err: fmt.Errorf("injected pipeline failure")}
		}
		return next(ctx, cmds)
	}
}

// Regression: a target whose Redis read fails is skipped for the tick, so its pending rollover sweep
// (PrevExpireWindows) is not in that tick's pipeline. A successful pipeline carrying only *other*
// targets' EXPIREs must not clear it, or the previous-window key is left without a TTL forever.
func TestAggregator_Integration_KeepsPendingSweepForSkippedTarget(t *testing.T) {
	client := newAggregatorTestClient(t)
	tenantA, tenantB, route := uniqueTenant(t)+"-a", uniqueTenant(t)+"-b", "r"
	hook := &toggleFailHook{readPrefix: "metergate:rate:" + tenantA + ":"}
	hook.failPipelines.Store(true)
	client.AddHook(hook)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start early in a 1-second window so the aggregator observes A's key inside W0.
	for time.Now().Nanosecond() > 300_000_000 {
		time.Sleep(10 * time.Millisecond)
	}
	w0 := time.Now().Unix()
	kA0 := shardKey(tenantA, route, w0, 0)
	kB := shardKey(tenantB, route, w0/stableDivisor, 0)
	t.Cleanup(func() { client.Del(context.Background(), kA0, kB) })
	client.Incr(ctx, kA0)
	client.Incr(ctx, kB)

	rl := NewRateLimiter(client)
	rl.Track(tenantA, route, 1, 1)
	rl.Track(tenantB, route, 1, stableDivisor)
	rl.StartBackgroundAggregator(ctx)

	// Roll past W0 while every pipeline fails: A now holds PrevExpireWindows=[w0] and kA0 has no TTL.
	waitFor(t, 2*time.Second, "window rollover past w0", func() bool { return time.Now().Unix() > w0 })
	time.Sleep(300 * time.Millisecond)

	// A's reads fail (A skipped every tick); then pipelines recover and carry only B's re-queued EXPIRE.
	hook.failReads.Store(true)
	time.Sleep(300 * time.Millisecond)
	hook.failPipelines.Store(false)
	time.Sleep(300 * time.Millisecond)
	hook.failReads.Store(false)

	waitFor(t, 2*time.Second, "TTL (or expiry) on A's previous-window key", func() bool {
		if n, _ := client.Exists(context.Background(), kA0).Result(); n == 0 {
			return true
		}
		return ttlOf(client, kA0) > 0
	})
}

// Cluster-mode behaviour: two Data Plane instances share one Redis. Both must converge on the
// global sum, and concurrent idempotent EXPIREs must leave a valid TTL.
func TestAggregator_Integration_TwoInstancesConverge(t *testing.T) {
	client := newAggregatorTestClient(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tenant, route := uniqueTenant(t), "r"
	rlA, rlB := NewRateLimiter(client), NewRateLimiter(client)
	for _, rl := range []*RateLimiter{rlA, rlB} {
		rl.Track(tenant, route, 2, stableDivisor)
		rl.StartBackgroundAggregator(ctx)
	}

	window := time.Now().Unix() / stableDivisor
	k0, k1 := shardKey(tenant, route, window, 0), shardKey(tenant, route, window, 1)
	t.Cleanup(func() { client.Del(context.Background(), k0, k1) })

	client.IncrBy(ctx, k0, 7)
	client.IncrBy(ctx, k1, 3)

	for name, rl := range map[string]*RateLimiter{"A": rlA, "B": rlB} {
		rl := rl
		waitFor(t, 2*time.Second, "instance "+name+" L1 sum == 10", func() bool { v, _ := l1Sum(rl, tenant, route); return v == 10 })
	}
	waitFor(t, 2*time.Second, "TTL on both shards", func() bool { return ttlOf(client, k0) > 0 && ttlOf(client, k1) > 0 })
}

// An unreadable Redis must not be mistaken for zero traffic: L1 keeps its last known sum
// (rate limits keep being enforced) and the target is not counted idle / evicted.
func TestAggregator_Integration_KeepsLastKnownSumOnRedisReadFailure(t *testing.T) {
	client := newAggregatorTestClient(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tenant, route := uniqueTenant(t), "r"
	rl := NewRateLimiter(client)
	rl.Track(tenant, route, 1, stableDivisor)
	rl.StartBackgroundAggregator(ctx)

	k := shardKey(tenant, route, time.Now().Unix()/stableDivisor, 0) // keeps its aggregator-assigned TTL; no cleanup needed

	client.IncrBy(ctx, k, 5)
	waitFor(t, 2*time.Second, "L1 sum == 5", func() bool { v, _ := l1Sum(rl, tenant, route); return v == 5 })

	// Every subsequent aggregator read now fails with "redis: client is closed".
	_ = client.Close()
	time.Sleep(500 * time.Millisecond) // ~5 failing ticks

	if v, ok := l1Sum(rl, tenant, route); !ok || v != 5 {
		t.Fatalf("expected L1 to keep last known sum 5 during Redis outage, got %d (present=%v)", v, ok)
	}
	tShard := rl.targetShards[rl.getShardIndex(tenant, route)]
	tShard.RLock()
	_, tracked := tShard.data[TargetKey{TenantID: tenant, RouteID: route}]
	tShard.RUnlock()
	if !tracked {
		t.Fatal("target must remain tracked during a Redis outage")
	}
}

// TestRateLimiter_Integration_Accumulate verifies that the background aggregator correctly sums
// traffic across multiple salt shards (shard_0, shard_1, shard_2) into the local L1 cache.
func TestRateLimiter_Integration_Accumulate(t *testing.T) {
	client := newAggregatorTestClient(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tenant, route := uniqueTenant(t), "route-int"
	rl := NewRateLimiter(client)
	shardCount := 3
	rl.Track(tenant, route, shardCount, stableDivisor)
	rl.StartBackgroundAggregator(ctx)

	// Simulate raw traffic into the Redis salts (shard_0, shard_1, shard_2)
	now := time.Now().Unix()
	window := now / stableDivisor

	shardIncrements := [...]int64{5, 10, 15}
	var expectedSum int
	for i, inc := range shardIncrements {
		k := shardKey(tenant, route, window, i)
		t.Cleanup(func() { client.Del(context.Background(), k) })
		client.IncrBy(ctx, k, inc)
		expectedSum += int(inc)
	}

	// Wait for accumulator to sweep and assert L1 cache reflects expected summation
	waitFor(t, 2*time.Second, fmt.Sprintf("L1 sum == %d", expectedSum), func() bool {
		sum, ok := l1Sum(rl, tenant, route)
		return ok && sum == expectedSum
	})
}
