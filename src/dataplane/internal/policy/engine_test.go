package policy_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/cache"
	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/config"
	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/policy"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
)

// mockRedisClient is a lightweight stub that implements just enough of redis.UniversalClient
// to satisfy the unit tests without needing a real Redis instance.
type mockRedisClient struct {
	redis.UniversalClient
	mockData map[string]string
	gets     atomic.Int32
}

func (m *mockRedisClient) Get(ctx context.Context, key string) *redis.StringCmd {
	m.gets.Add(1)
	if val, ok := m.mockData[key]; ok {
		return redis.NewStringResult(val, nil)
	}
	return redis.NewStringResult("", redis.Nil)
}

func TestCoreEngine_Evaluate_Unit(t *testing.T) {
	cfg := &config.MeterGateConfig{
		ProtectedRoutes: []config.RouteConfig{
			{
				ID:         "graphql",
				Method:     "POST",
				PathPrefix: "/graphql",
				PlanGroup:  "api",
			},
			{
				ID:         "metrics",
				Method:     "GET",
				PathPrefix: "/metrics",
				PlanGroup:  "internal",
			},
		},
		Plans: map[string]config.Plan{
			"standard": {
				ShardCount: 1,
				Groups: map[string]config.RateLimitGroupConfig{
					"api":      {Limit: 100, Unit: "minute"},
					"internal": {Limit: 100, Unit: "minute"},
				},
			},
		},
	}

	l1Cache := cache.NewL1Cache(30)
	mockRedis := &mockRedisClient{
		mockData: make(map[string]string),
	}
	rl := policy.NewRateLimiter(mockRedis)
	os.Setenv("METERGATE_KEY_HASH_SECRET", "test-secret")
	engine, err := policy.NewCoreEngine(cfg, l1Cache, rl, mockRedis)
	if err != nil {
		t.Fatalf("Failed to create engine: %v", err)
	}
	ctx := context.Background()

	// 1. Pre-seed the mock L2 Redis cache
	apiKey := "valid-key"
	secret := "test-secret"
	h := sha256.New()
	h.Write([]byte(secret + ":" + apiKey))
	keyHash := hex.EncodeToString(h.Sum(nil))

	tenantData := map[string]interface{}{
		"tenantId": "tenant-123",
		"planCode": "standard",
		"revoked":  false,
	}
	val, _ := json.Marshal(tenantData)
	mockRedis.mockData["metergate:cache:apikey:"+keyHash] = string(val)

	t.Run("Missing API Key", func(t *testing.T) {
		evalCtx := policy.EvaluationContext{
			APIKey: "",
			Method: "POST",
			Path:   "/graphql",
		}

		decision := engine.Evaluate(ctx, evalCtx)
		assert.False(t, decision.Allowed)
		assert.Equal(t, policy.ReasonMissingHeader, decision.Reason)
	})

	t.Run("Invalid API Key (Not in Mock Redis)", func(t *testing.T) {
		evalCtx := policy.EvaluationContext{
			APIKey: "invalid-key",
			Method: "POST",
			Path:   "/graphql",
		}

		decision := engine.Evaluate(ctx, evalCtx)
		assert.False(t, decision.Allowed)
		assert.Equal(t, policy.ReasonInvalidKey, decision.Reason)
	})

	t.Run("Route Not Found", func(t *testing.T) {
		evalCtx := policy.EvaluationContext{
			APIKey: "valid-key",
			Method: "POST",
			Path:   "/unknown",
		}

		decision := engine.Evaluate(ctx, evalCtx)
		assert.False(t, decision.Allowed)
		assert.Equal(t, policy.ReasonRouteNotFound, decision.Reason)
	})

	t.Run("Valid Route - Allowed", func(t *testing.T) {
		evalCtx := policy.EvaluationContext{
			APIKey: "valid-key",
			Method: "GET",
			Path:   "/metrics/prometheus",
		}

		decision := engine.Evaluate(ctx, evalCtx)
		assert.True(t, decision.Allowed)
		assert.Equal(t, policy.ReasonAllowed, decision.Reason)
		assert.Equal(t, "metrics", decision.RouteID)
		assert.Equal(t, "tenant-123", decision.TenantID)
	})
}

func newTestEngine(t *testing.T, limit int) (*policy.CoreEngine, *mockRedisClient) {
	t.Helper()
	cfg := &config.MeterGateConfig{
		ProtectedRoutes: []config.RouteConfig{
			{ID: "graphql", Method: "POST", PathPrefix: "/graphql", PlanGroup: "api"},
			{ID: "open", Method: "GET", PathPrefix: "/open", PlanGroup: "unlimited"},
		},
		Plans: map[string]config.Plan{
			"standard": {
				ShardCount: 1,
				Groups:     map[string]config.RateLimitGroupConfig{"api": {Limit: limit, Unit: "minute"}},
			},
		},
	}
	mockRedis := &mockRedisClient{mockData: make(map[string]string)}
	t.Setenv("METERGATE_KEY_HASH_SECRET", "test-secret")
	engine, err := policy.NewCoreEngine(cfg, cache.NewL1Cache(30), policy.NewRateLimiter(mockRedis), mockRedis)
	if err != nil {
		t.Fatalf("NewCoreEngine: %v", err)
	}
	return engine, mockRedis
}

func seedKey(m *mockRedisClient, apiKey, tenantID, plan string, revoked bool) {
	sum := sha256.Sum256([]byte("test-secret:" + apiKey))
	val, _ := json.Marshal(map[string]interface{}{"tenantId": tenantID, "planCode": plan, "revoked": revoked})
	m.mockData["metergate:cache:apikey:"+hex.EncodeToString(sum[:])] = string(val)
}

func TestNewCoreEngine_RequiresSecret(t *testing.T) {
	t.Setenv("METERGATE_KEY_HASH_SECRET", "")
	if _, err := policy.NewCoreEngine(&config.MeterGateConfig{}, cache.NewL1Cache(30), nil, nil); err == nil {
		t.Fatal("expected an error without METERGATE_KEY_HASH_SECRET")
	}
}

func TestTryEvaluate_NeverTouchesRedis(t *testing.T) {
	engine, mockRedis := newTestEngine(t, 100)
	seedKey(mockRedis, "valid-key", "tenant-1", "standard", false)
	req := policy.EvaluationContext{APIKey: "valid-key", Method: "POST", Path: "/graphql"}

	if _, ok := engine.TryEvaluate(req); ok {
		t.Fatal("TryEvaluate must report an L1 miss for an unseen key")
	}
	if n := mockRedis.gets.Load(); n != 0 {
		t.Fatalf("TryEvaluate made %d Redis calls, want 0", n)
	}

	// The off-loop fallback populates L1...
	if d := engine.Evaluate(context.Background(), req); !d.Allowed {
		t.Fatalf("Evaluate = %+v, want allowed", d)
	}
	// ...after which TryEvaluate answers from memory.
	d, ok := engine.TryEvaluate(req)
	if !ok || !d.Allowed || d.TenantID != "tenant-1" || d.RouteID != "graphql" {
		t.Fatalf("TryEvaluate = %+v, %v; want allowed hit", d, ok)
	}
	if n := mockRedis.gets.Load(); n != 1 {
		t.Fatalf("expected exactly 1 Redis GET (the L1 miss), got %d", n)
	}
}

func TestTryEvaluate_MissingKeyNeedsNoLookup(t *testing.T) {
	engine, _ := newTestEngine(t, 100)
	d, ok := engine.TryEvaluate(policy.EvaluationContext{Method: "POST", Path: "/graphql"})
	if !ok || d.Allowed || d.Reason != policy.ReasonMissingHeader {
		t.Fatalf("TryEvaluate = %+v, %v; want missing-header denial", d, ok)
	}
}

func TestEvaluate_QuotaFields(t *testing.T) {
	engine, mockRedis := newTestEngine(t, 3)
	seedKey(mockRedis, "valid-key", "tenant-q", "standard", false)
	req := policy.EvaluationContext{APIKey: "valid-key", Method: "POST", Path: "/graphql"}
	ctx := context.Background()

	for want := 2; want >= 0; want-- {
		d := engine.Evaluate(ctx, req)
		if !d.Allowed || d.Remaining != want {
			t.Fatalf("decision = %+v, want allowed with remaining %d", d, want)
		}
		if d.RetryAfter != 0 {
			t.Fatalf("allowed decision has RetryAfter %v", d.RetryAfter)
		}
		if d.Reset.Unix()%60 != 0 || time.Until(d.Reset) <= 0 || time.Until(d.Reset) > time.Minute {
			t.Fatalf("Reset = %v, want the end of the current minute window", d.Reset)
		}
	}

	d := engine.Evaluate(ctx, req)
	if d.Allowed || d.Reason != policy.ReasonRateLimited {
		t.Fatalf("decision = %+v, want rate limited", d)
	}
	if d.RetryAfter < time.Second || d.Remaining != 0 || d.Plan != "standard" {
		t.Fatalf("denied decision = %+v, want RetryAfter ≥ 1s, 0 remaining, plan set", d)
	}
}

func TestEvaluate_RevokedKeyAndUnknownPlan(t *testing.T) {
	engine, mockRedis := newTestEngine(t, 100)
	seedKey(mockRedis, "revoked-key", "tenant-r", "standard", true)
	seedKey(mockRedis, "orphan-key", "tenant-o", "no-such-plan", false)
	ctx := context.Background()

	if d := engine.Evaluate(ctx, policy.EvaluationContext{APIKey: "revoked-key", Method: "POST", Path: "/graphql"}); d.Reason != policy.ReasonInvalidKey {
		t.Fatalf("revoked key reason = %q, want %q", d.Reason, policy.ReasonInvalidKey)
	}
	if d := engine.Evaluate(ctx, policy.EvaluationContext{APIKey: "orphan-key", Method: "POST", Path: "/graphql"}); d.Reason != policy.ReasonInternalError {
		t.Fatalf("unknown plan reason = %q, want %q", d.Reason, policy.ReasonInternalError)
	}
}

func TestEvaluate_GroupWithoutLimitIsAllowed(t *testing.T) {
	engine, mockRedis := newTestEngine(t, 1)
	seedKey(mockRedis, "valid-key", "tenant-u", "standard", false)
	req := policy.EvaluationContext{APIKey: "valid-key", Method: "GET", Path: "/open/anything"}
	for i := 0; i < 5; i++ {
		if d := engine.Evaluate(context.Background(), req); !d.Allowed || d.RouteID != "open" {
			t.Fatalf("request %d = %+v, want allowed on unlimited group", i, d)
		}
	}
}
