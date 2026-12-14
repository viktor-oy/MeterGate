//go:build integration

// In-process integration tests: MeterGate is started with the same app.New + Run that main uses,
// against a real Redis and the whoami upstream. Only their addresses change per environment:
// TEST_UPSTREAM_URL (default http://localhost:8000) and REDIS_HOST (default localhost:6379).
package dataplane_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/app"
	"github.com/redis/go-redis/v9"
)

const testSecret = "integration-test-secret"

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

var (
	upstreamURL = envOr("TEST_UPSTREAM_URL", "http://localhost:8000")
	redisHost   = envOr("REDIS_HOST", "localhost:6379")
)

const configTemplate = `
server:
  port: 0
  apiKeyHeader: x-api-key
proxy:
  upstreamUrl: %s
  upstreamTimeoutMs: %d
cache:
  l1: {maxItems: 1000, routeTtlSeconds: 300, apiKeyTtlSeconds: 30, tenantPlanTtlSeconds: 60, configTtlSeconds: 300}
  l2: {apiKeyTtlSeconds: 30, tenantPlanTtlSeconds: 60}
protectedRoutes:
  - {id: graphql, method: POST, pathPrefix: /graphql, upstreamPath: /graphql, planGroup: api}
  - {id: data, method: GET, pathPrefix: /, upstreamPath: /, planGroup: api}
plans:
  bench:
    displayName: Bench
    shardCount: 3
    groups: {api: {limit: 100000000, unit: minute}}
  tiny:
    displayName: Tiny
    shardCount: 1
    groups: {api: {limit: 3, unit: hour}}
`

type instance struct {
	app    *app.App
	base   string // http://proxy-addr
	diag   string // http://metrics-addr
	cancel context.CancelFunc
	done   chan error
}

// start runs MeterGate in-process with the given environment overrides.
func start(t *testing.T, upstreamTimeoutMs int, env map[string]string) *instance {
	t.Helper()
	cfgPath := filepath.Join(t.TempDir(), "metergate.yml")
	if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf(configTemplate, upstreamURL, upstreamTimeoutMs)), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("METERGATE_CONFIG_PATH", cfgPath)
	t.Setenv("METERGATE_UPSTREAM_URL", "")
	t.Setenv("REDIS_HOST", redisHost)
	t.Setenv("METERGATE_PORT", "0")
	t.Setenv("METERGATE_METRICS_PORT", "0")
	t.Setenv("METERGATE_KEY_HASH_SECRET", testSecret)
	for k, v := range env {
		t.Setenv(k, v)
	}

	a, err := app.New()
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	inst := &instance{app: a, cancel: cancel, done: make(chan error, 1)}
	go func() { inst.done <- a.Run(ctx) }()
	select {
	case <-a.Ready():
	case err := <-inst.done:
		t.Fatalf("Run exited early: %v", err)
	}
	inst.base = "http://" + localAddr(a.ProxyAddr())
	inst.diag = "http://" + localAddr(a.MetricsAddr())
	t.Cleanup(func() { inst.stop(t) })
	return inst
}

func (in *instance) stop(t *testing.T) {
	in.cancel()
	select {
	case err := <-in.done:
		if err != nil {
			t.Errorf("Run returned %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Error("Run did not return after cancel")
	}
}

// localAddr turns a wildcard listen address into one a client can dial.
func localAddr(addr string) string {
	i := strings.LastIndexByte(addr, ':')
	return "127.0.0.1" + addr[i:]
}

func redisClient(t *testing.T) *redis.Client {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: strings.Split(redisHost, ",")[0]})
	if err := rdb.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("Redis not reachable at %s: %v", redisHost, err)
	}
	t.Cleanup(func() { rdb.Close() })
	return rdb
}

// awayFromWindowEdge waits out the last seconds of an hourly window. Right after a boundary the
// sliding-window estimate weights the previous window just under 1, which can admit one extra request.
func awayFromWindowEdge(t *testing.T) {
	if left := time.Until(time.Now().Truncate(time.Hour).Add(time.Hour)); left < 10*time.Second {
		t.Logf("waiting %v for the hourly window to roll over", left)
		time.Sleep(left + time.Second)
	}
}

// seedKey publishes an API key the way the Control Plane does, and returns the plaintext key.
func seedKey(t *testing.T, plan string) string {
	t.Helper()
	rdb := redisClient(t)
	key := fmt.Sprintf("it-%s-%d", plan, time.Now().UnixNano())
	sum := sha256.Sum256([]byte(testSecret + ":" + key))
	val, _ := json.Marshal(map[string]any{"tenantId": "tenant-" + key, "planCode": plan, "revoked": false})
	redisKey := "metergate:cache:apikey:" + hex.EncodeToString(sum[:])
	if err := rdb.Set(context.Background(), redisKey, val, time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rdb.Del(context.Background(), redisKey) })
	return key
}

func do(t *testing.T, method, url, apiKey string, body io.Reader) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatal(err)
	}
	if apiKey != "" {
		req.Header.Set("x-api-key", apiKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading body: %v", err)
	}
	return resp, string(b)
}

func TestIntegration_Gateway(t *testing.T) {
	in := start(t, 2500, nil)
	bench, tiny := seedKey(t, "bench"), seedKey(t, "tiny")

	t.Run("health and readiness", func(t *testing.T) {
		for _, path := range []string{"/health", "/ready"} {
			if resp, _ := do(t, "GET", in.diag+path, "", nil); resp.StatusCode != 200 {
				t.Fatalf("%s = %d", path, resp.StatusCode)
			}
		}
	})

	t.Run("allowed request reaches the upstream", func(t *testing.T) {
		resp, body := do(t, "POST", in.base+"/graphql?x=1", bench, strings.NewReader("{}"))
		if resp.StatusCode != 200 || !strings.Contains(body, "POST /graphql?x=1 HTTP/1.1") {
			t.Fatalf("status %d body %q", resp.StatusCode, body)
		}
		if resp.Header.Get("X-RateLimit-Remaining") == "" || resp.Header.Get("X-RateLimit-Reset") == "" {
			t.Fatalf("missing rate-limit headers: %v", resp.Header)
		}
	})

	t.Run("missing and invalid keys are 401", func(t *testing.T) {
		for _, key := range []string{"", "not-a-real-key"} {
			if resp, _ := do(t, "GET", in.base+"/", key, nil); resp.StatusCode != 401 {
				t.Fatalf("key %q: status %d", key, resp.StatusCode)
			}
		}
	})

	t.Run("over quota is 429 with retry hints", func(t *testing.T) {
		awayFromWindowEdge(t)
		for i := 0; i < 3; i++ {
			if resp, _ := do(t, "GET", in.base+"/", tiny, nil); resp.StatusCode != 200 {
				t.Fatalf("request %d: status %d", i, resp.StatusCode)
			}
		}
		resp, _ := do(t, "GET", in.base+"/", tiny, nil)
		if resp.StatusCode != 429 || resp.Header.Get("X-RateLimit-Remaining") != "0" {
			t.Fatalf("status %d headers %v", resp.StatusCode, resp.Header)
		}
		if ra, err := strconv.Atoi(resp.Header.Get("Retry-After")); err != nil || ra < 1 || ra > 7200 {
			t.Fatalf("Retry-After = %q", resp.Header.Get("Retry-After"))
		}
	})

	t.Run("metrics are exposed", func(t *testing.T) {
		_, body := do(t, "GET", in.diag+"/metrics", "", nil)
		for _, m := range []string{"metergate_ratelimit_aggregation_age_seconds", "metergate_policy_decisions_total"} {
			if !strings.Contains(body, m) {
				t.Fatalf("metrics lack %s", m)
			}
		}
	})
}

// relay forwards TCP to Redis so a test can cut the link while MeterGate is running.
type relay struct {
	ln     net.Listener
	mu     sync.Mutex
	conns  []net.Conn
	closed bool
}

func newRelay(t *testing.T, target string) *relay {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &relay{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", target)
			if err != nil {
				c.Close()
				continue
			}
			r.mu.Lock()
			if r.closed { // accepted just before cut
				r.mu.Unlock()
				c.Close()
				up.Close()
				continue
			}
			r.conns = append(r.conns, c, up)
			r.mu.Unlock()
			go func() { io.Copy(up, c); up.Close() }()
			go func() { io.Copy(c, up); c.Close() }()
		}
	}()
	t.Cleanup(r.cut)
	return r
}

func (r *relay) addr() string { return r.ln.Addr().String() }

func (r *relay) cut() {
	r.ln.Close()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	for _, c := range r.conns {
		c.Close()
	}
	r.conns = nil
}

func TestIntegration_RedisOutage(t *testing.T) {
	awayFromWindowEdge(t)
	rl := newRelay(t, strings.Split(redisHost, ",")[0])
	in := start(t, 2500, map[string]string{"REDIS_HOST": rl.addr()})
	bench, tiny := seedKey(t, "bench"), seedKey(t, "tiny")

	// Warm L1 for both keys, then lose Redis.
	do(t, "GET", in.base+"/", bench, nil)
	do(t, "GET", in.base+"/", tiny, nil)
	rl.cut()

	if resp, _ := do(t, "GET", in.diag+"/health", "", nil); resp.StatusCode != 200 {
		t.Fatalf("liveness = %d during a Redis outage, want 200", resp.StatusCode)
	}
	if resp, _ := do(t, "GET", in.diag+"/ready", "", nil); resp.StatusCode != 503 {
		t.Fatalf("readiness = %d during a Redis outage, want 503", resp.StatusCode)
	}
	if resp, _ := do(t, "GET", in.base+"/", bench, nil); resp.StatusCode != 200 {
		t.Fatalf("cached key = %d during the outage, want 200", resp.StatusCode)
	}
	// Limits are still enforced from local counts: 1 used, 2 left of 3.
	codes := make([]int, 3)
	for i := range codes {
		resp, _ := do(t, "GET", in.base+"/", tiny, nil)
		codes[i] = resp.StatusCode
	}
	if codes[0] != 200 || codes[1] != 200 || codes[2] != 429 {
		t.Fatalf("tiny plan during the outage = %v, want [200 200 429]", codes)
	}
}

func TestIntegration_FailsFastWithoutRedis(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "metergate.yml")
	os.WriteFile(cfgPath, []byte(fmt.Sprintf(configTemplate, upstreamURL, 2500)), 0o644)
	t.Setenv("METERGATE_CONFIG_PATH", cfgPath)
	t.Setenv("METERGATE_KEY_HASH_SECRET", testSecret)
	t.Setenv("REDIS_HOST", "127.0.0.1:1")
	if _, err := app.New(); err == nil {
		t.Fatal("app.New must fail fast when Redis is unreachable")
	}
}

func TestIntegration_BadPortIsRejected(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "metergate.yml")
	os.WriteFile(cfgPath, []byte(fmt.Sprintf(configTemplate, upstreamURL, 2500)), 0o644)
	t.Setenv("METERGATE_CONFIG_PATH", cfgPath)
	t.Setenv("REDIS_HOST", redisHost)
	t.Setenv("METERGATE_KEY_HASH_SECRET", testSecret)
	t.Setenv("METERGATE_PORT", "not-a-port")
	if _, err := app.New(); err == nil || !strings.Contains(err.Error(), "METERGATE_PORT") {
		t.Fatalf("app.New = %v, want a METERGATE_PORT error", err)
	}
}
