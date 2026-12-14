package policy

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/redis/go-redis/v9"
)

func TestGetRateLimitKey_SingleShard(t *testing.T) {
	tenantID := "tenant-abc"
	routeID := "route-xyz"
	shardCount := 1
	var window int64 = 28500000 // Fixed timestamp for deterministic testing

	key, bufPtr := GetRateLimitKey(tenantID, routeID, shardCount, window)
	expected := "metergate:rate:tenant-abc:route-xyz:28500000:0"

	if key != expected {
		t.Errorf("Expected %s, got %s", expected, key)
	}
	redisKeyPool.Put(bufPtr)
}

func TestGetRateLimitKey_MultiShard(t *testing.T) {
	tenantID := "tenant-ent"
	routeID := "route-heavy"
	shardCount := 10
	var window int64 = 28500000

	key, bufPtr := GetRateLimitKey(tenantID, routeID, shardCount, window)

	// Since fastrand introduces non-determinism, we verify the prefix and suffix range.
	prefix := "metergate:rate:tenant-ent:route-heavy:28500000:"
	if !strings.HasPrefix(key, prefix) {
		t.Errorf("Expected prefix %s, got key %s", prefix, key)
	}

	saltStr := strings.TrimPrefix(key, prefix)
	salt := -1
	for i := 0; i < shardCount; i++ {
		if saltStr == string(rune('0'+i)) || saltStr == "10" { // simple check, robust enough for 0-9
			// We can parse properly
			importStrConv := saltStr // just checking it's single/double digit
			_ = importStrConv
			salt = i
			break
		}
	}

	if salt == -1 {
		// Just parse it to be sure
		t.Errorf("Invalid salt suffix in key: %s", key)
	}
	redisKeyPool.Put(bufPtr)
}

type mockIncrClient struct {
	redis.UniversalClient
	mu        sync.Mutex
	incrKeys  []string
	incrCalls int
}

func (m *mockIncrClient) Incr(ctx context.Context, key string) *redis.IntCmd {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.incrCalls++
	m.incrKeys = append(m.incrKeys, key)
	return redis.NewIntResult(int64(m.incrCalls), nil)
}

func (m *mockIncrClient) callCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.incrCalls
}

func (m *mockIncrClient) lastKey() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.incrKeys) == 0 {
		return ""
	}
	return m.incrKeys[len(m.incrKeys)-1]
}

func TestRateLimiter_CheckAndRecord_AllowedUnderLimit(t *testing.T) {
	mock := &mockIncrClient{}
	rl := NewRateLimiter(mock)
	ctx := context.Background()

	// Initial L1 is 0, limit is 10. Should allow and report remaining 9.
	allowed, remaining := rl.CheckAndRecord(ctx, "tenant-test", "route-test", 1, 10, 60)
	if !allowed {
		t.Fatalf("expected request to be allowed")
	}
	if remaining != 9 {
		t.Errorf("expected remaining 9, got %d", remaining)
	}
	if mock.callCount() != 1 {
		t.Errorf("expected 1 Redis Incr call, got %d", mock.callCount())
	}
	if !strings.HasPrefix(mock.lastKey(), "metergate:rate:tenant-test:route-test:") {
		t.Errorf("expected key to match tenant-test:route-test, got %s", mock.lastKey())
	}
}

func TestRateLimiter_CheckAndRecord_AllowedAtBoundary(t *testing.T) {
	mock := &mockIncrClient{}
	rl := NewRateLimiter(mock)
	ctx := context.Background()

	// Pre-populate L1 cache to 9 when limit is 10.
	key := TargetKey{TenantID: "tenant-b", RouteID: "route-b"}
	shard := rl.sumShards[rl.getShardIndex("tenant-b", "route-b")]
	shard.Lock()
	shard.data[key] = 9
	shard.Unlock()

	allowed, remaining := rl.CheckAndRecord(ctx, "tenant-b", "route-b", 1, 10, 60)
	if !allowed {
		t.Fatalf("expected boundary request to be allowed")
	}
	if remaining != 0 {
		t.Errorf("expected remaining 0, got %d", remaining)
	}
	if mock.callCount() != 1 {
		t.Errorf("expected 1 Redis Incr call, got %d", mock.callCount())
	}
}

func TestRateLimiter_CheckAndRecord_BlockedAtLimit(t *testing.T) {
	mock := &mockIncrClient{}
	rl := NewRateLimiter(mock)
	ctx := context.Background()

	// Pre-populate L1 cache to 10 when limit is 10.
	key := TargetKey{TenantID: "tenant-block", RouteID: "route-block"}
	shard := rl.sumShards[rl.getShardIndex("tenant-block", "route-block")]
	shard.Lock()
	shard.data[key] = 10
	shard.Unlock()

	allowed, remaining := rl.CheckAndRecord(ctx, "tenant-block", "route-block", 1, 10, 60)
	if allowed {
		t.Fatalf("expected request to be rate-limited")
	}
	if remaining != 0 {
		t.Errorf("expected remaining 0, got %d", remaining)
	}
	// Fast-path rejection: Redis Incr must NOT be called
	if mock.callCount() != 0 {
		t.Errorf("expected 0 Redis Incr calls on rejected request, got %d", mock.callCount())
	}
}

func TestRateLimiter_CheckAndRecord_BlockedOverLimit(t *testing.T) {
	mock := &mockIncrClient{}
	rl := NewRateLimiter(mock)
	ctx := context.Background()

	// Pre-populate L1 cache to 15 when limit is 10.
	key := TargetKey{TenantID: "tenant-over", RouteID: "route-over"}
	shard := rl.sumShards[rl.getShardIndex("tenant-over", "route-over")]
	shard.Lock()
	shard.data[key] = 15
	shard.Unlock()

	allowed, remaining := rl.CheckAndRecord(ctx, "tenant-over", "route-over", 1, 10, 60)
	if allowed {
		t.Fatalf("expected over-limit request to be rate-limited")
	}
	if remaining != 0 {
		t.Errorf("expected remaining 0, got %d", remaining)
	}
	if mock.callCount() != 0 {
		t.Errorf("expected 0 Redis Incr calls, got %d", mock.callCount())
	}
}

func TestRateLimiter_CheckAndRecord_MultiShardSalting(t *testing.T) {
	mock := &mockIncrClient{}
	rl := NewRateLimiter(mock)
	ctx := context.Background()

	shardCount := 5
	limit := 100

	for i := 0; i < 20; i++ {
		allowed, _ := rl.CheckAndRecord(ctx, "tenant-multi", "route-multi", shardCount, limit, 60)
		if !allowed {
			t.Fatalf("call %d was unexpectedly rate-limited", i)
		}
	}

	if mock.callCount() != 20 {
		t.Fatalf("expected 20 Incr calls, got %d", mock.callCount())
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	for _, k := range mock.incrKeys {
		prefix := "metergate:rate:tenant-multi:route-multi:"
		if !strings.HasPrefix(k, prefix) {
			t.Errorf("key %s missing prefix %s", k, prefix)
		}
		parts := strings.Split(k, ":")
		if len(parts) != 6 {
			t.Errorf("unexpected key parts count in %s", k)
			continue
		}
		salt, err := strconv.Atoi(parts[5])
		if err != nil || salt < 0 || salt >= shardCount {
			t.Errorf("salt %d out of valid range [0, %d)", salt, shardCount)
		}
	}
}

func TestRateLimiter_CheckAndRecord_Concurrent(t *testing.T) {
	mock := &mockIncrClient{}
	rl := NewRateLimiter(mock)
	ctx := context.Background()

	concurrency := 50
	done := make(chan bool, concurrency)

	for i := 0; i < concurrency; i++ {
		go func(id int) {
			tenant := "tenant-conc"
			route := "route-conc"
			allowed, _ := rl.CheckAndRecord(ctx, tenant, route, 4, 1000, 60)
			if !allowed {
				t.Errorf("goroutine %d failed to be allowed", id)
			}
			done <- true
		}(i)
	}

	for i := 0; i < concurrency; i++ {
		<-done
	}

	if mock.callCount() != concurrency {
		t.Errorf("expected %d Incr calls, got %d", concurrency, mock.callCount())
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
