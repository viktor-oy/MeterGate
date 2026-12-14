//go:build integration

// In-process integration tests: MeterGate is started with the same app.New + Run that main uses,
// against a real Redis and the whoami upstream, once per I/O engine this OS has. Only the two
// addresses change per environment: TEST_UPSTREAM_URL (default http://localhost:8000) and
// REDIS_HOST (default localhost:6379).
package dataplane_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/app"
	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/engine"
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
	if errors.Is(err, engine.ErrUnsupported) && os.Getenv("TEST_IO_URING") != "available" {
		t.Skipf("app.New: %v", err) // io_uring under Docker's default seccomp profile
	}
	if err != nil && env["SHIELD_IFACE"] != "" && errors.Is(err, os.ErrPermission) && os.Getenv("TEST_XDP") != "required" {
		t.Skipf("app.New: %v (XDP needs CAP_BPF and CAP_NET_ADMIN)", err)
	}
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
		in.done <- nil // a second stop returns at once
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

// forEachEngine runs f once per I/O engine available on this OS.
func forEachEngine(t *testing.T, f func(t *testing.T, eng string)) {
	for _, eng := range engine.Supported() {
		t.Run(eng, func(t *testing.T) { f(t, eng) })
	}
}

// rawRequest sends bytes on a fresh connection and reads one response.
func rawRequest(t *testing.T, base string, req string) *http.Response {
	t.Helper()
	c, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if _, err := io.WriteString(c, req); err != nil {
		t.Fatal(err)
	}
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("reading response: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp
}

var remoteAddrRe = regexp.MustCompile(`RemoteAddr: (\S+)`)

func TestIntegration_Gateway(t *testing.T) {
	forEachEngine(t, func(t *testing.T, eng string) {
		in := start(t, 1000, map[string]string{"IO_ENGINE": eng})
		bench, tiny := seedKey(t, "bench"), seedKey(t, "tiny")

		t.Run("health, readiness and engine info", func(t *testing.T) {
			for _, path := range []string{"/health", "/ready"} {
				if resp, _ := do(t, "GET", in.diag+path, "", nil); resp.StatusCode != 200 {
					t.Fatalf("%s = %d", path, resp.StatusCode)
				}
			}
			_, body := do(t, "GET", in.diag+"/metrics", "", nil)
			if !strings.Contains(body, `metergate_dataplane_info{io_engine="`+eng+`"} 1`) || in.app.EngineName() != eng {
				t.Fatalf("engine %s not reported", eng)
			}
		})

		t.Run("first request resolves the key through Redis and reaches the upstream", func(t *testing.T) {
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
			reset, _ := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64)
			if ra, err := strconv.Atoi(resp.Header.Get("Retry-After")); err != nil || ra < 1 || ra > 7200 || reset < time.Now().Unix() {
				t.Fatalf("Retry-After %q, Reset %d", resp.Header.Get("Retry-After"), reset)
			}
		})

		t.Run("keep-alive reuses both connections", func(t *testing.T) {
			cl := &http.Client{Transport: &http.Transport{}}
			defer cl.CloseIdleConnections()
			var upstreams []string
			reused := 0
			for i := 0; i < 3; i++ {
				req, _ := http.NewRequest("GET", in.base+"/", nil)
				req.Header.Set("x-api-key", bench)
				req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
					GotConn: func(info httptrace.GotConnInfo) {
						if info.Reused {
							reused++
						}
					},
				}))
				resp, err := cl.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				b, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				m := remoteAddrRe.FindStringSubmatch(string(b))
				if m == nil {
					t.Fatalf("whoami body without RemoteAddr: %q", b)
				}
				upstreams = append(upstreams, m[1])
			}
			if reused != 2 || upstreams[0] != upstreams[1] || upstreams[1] != upstreams[2] {
				t.Fatalf("client reuse %d/2, upstream source addresses %v (want one pooled connection)", reused, upstreams)
			}
		})

		t.Run("request body limits", func(t *testing.T) {
			if resp, _ := do(t, "POST", in.base+"/graphql", bench, bytes.NewReader(make([]byte, 1<<20))); resp.StatusCode != 200 {
				t.Fatalf("1MB body: status %d", resp.StatusCode)
			}
			resp := rawRequest(t, in.base, "POST /graphql HTTP/1.1\r\nHost: gw\r\nx-api-key: "+bench+"\r\nContent-Length: 1048577\r\n\r\n")
			if resp.StatusCode != 413 || !resp.Close {
				t.Fatalf("over 1MB: status %d close=%v", resp.StatusCode, resp.Close)
			}
		})

		t.Run("head over 8KB is 431", func(t *testing.T) {
			resp := rawRequest(t, in.base, "GET / HTTP/1.1\r\nHost: gw\r\nx-api-key: "+bench+"\r\nX-Big: "+strings.Repeat("a", 9000)+"\r\n\r\n")
			if resp.StatusCode != 431 {
				t.Fatalf("status %d", resp.StatusCode)
			}
		})

		t.Run("chunked request body is 501", func(t *testing.T) {
			resp := rawRequest(t, in.base, "POST /graphql HTTP/1.1\r\nHost: gw\r\nx-api-key: "+bench+"\r\nTransfer-Encoding: chunked\r\n\r\n2\r\n{}\r\n0\r\n\r\n")
			if resp.StatusCode != 501 {
				t.Fatalf("status %d", resp.StatusCode)
			}
		})

		t.Run("chunked upstream response passes through byte for byte", func(t *testing.T) {
			_, direct := do(t, "GET", upstreamURL+"/data?size=8&unit=KB", "", nil)
			resp, body := do(t, "GET", in.base+"/data?size=8&unit=KB", bench, nil)
			if resp.StatusCode != 200 || len(resp.TransferEncoding) != 1 || body != direct || len(body) != 8<<10 {
				t.Fatalf("status %d TE %v, %d bytes (direct %d), equal=%v", resp.StatusCode, resp.TransferEncoding, len(body), len(direct), body == direct)
			}
		})

		t.Run("upstream response over 8MB", func(t *testing.T) {
			if resp, _ := do(t, "GET", in.base+"/data?size=9&unit=MB&attachment=true", bench, nil); resp.StatusCode != 502 {
				t.Fatalf("declared length: status %d", resp.StatusCode)
			}
			// A chunked one is only caught mid-stream: the client sees a cut response.
			req, _ := http.NewRequest("GET", in.base+"/data?size=9&unit=MB", nil)
			req.Header.Set("x-api-key", bench)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			n, err := io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if err == nil || n > 8<<20 {
				t.Fatalf("chunked 9MB: read %d bytes, err %v; want a cut before 8MB", n, err)
			}
		})

		t.Run("slow upstream is 504", func(t *testing.T) {
			start := time.Now()
			if resp, _ := do(t, "GET", in.base+"/?wait=1500ms", bench, nil); resp.StatusCode != 504 {
				t.Fatalf("status %d", resp.StatusCode)
			}
			if d := time.Since(start); d < 900*time.Millisecond || d > 1400*time.Millisecond {
				t.Fatalf("504 after %v, want ≈1s (upstreamTimeoutMs)", d)
			}
		})

		t.Run("chaos header still proxies", func(t *testing.T) {
			resp := rawRequest(t, in.base, "GET / HTTP/1.1\r\nHost: gw\r\nx-api-key: "+bench+"\r\n"+engine.ChaosHeader+": true\r\n\r\n")
			if resp.StatusCode != 200 {
				t.Fatalf("status %d", resp.StatusCode)
			}
		})

		t.Run("200 clients x 50 requests", func(t *testing.T) {
			// Connections are opened at most 32 at a time: macOS caps the listen backlog at
			// kern.ipc.somaxconn (128) and resets connections a 200-dial burst overflows it with,
			// whatever the server (stock net/http fails that burst more often).
			dials := make(chan struct{}, 32)
			cl := &http.Client{Transport: &http.Transport{
				MaxIdleConnsPerHost: 200,
				DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					dials <- struct{}{}
					defer func() { <-dials }()
					return (&net.Dialer{}).DialContext(ctx, network, addr)
				},
			}}
			defer cl.CloseIdleConnections()
			var wg sync.WaitGroup
			var bad atomic.Int64
			var firstErr atomic.Value
			for i := 0; i < 200; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for j := 0; j < 50; j++ {
						req, _ := http.NewRequest("GET", in.base+"/health", nil)
						req.Header.Set("x-api-key", bench)
						resp, err := cl.Do(req)
						if err != nil {
							bad.Add(1)
							firstErr.CompareAndSwap(nil, err.Error())
							continue
						}
						io.Copy(io.Discard, resp.Body)
						resp.Body.Close()
						if resp.StatusCode != 200 {
							bad.Add(1)
							firstErr.CompareAndSwap(nil, resp.Status)
						}
					}
				}()
			}
			wg.Wait()
			if bad.Load() != 0 {
				t.Fatalf("%d of 10000 requests failed, first: %v", bad.Load(), firstErr.Load())
			}
		})

		t.Run("dashboard metrics are exported", func(t *testing.T) {
			if n := metric(t, in, "metergate_requests_total"); n == 0 {
				t.Fatal("requests_total did not count the requests above")
			}
			if n := metric(t, in, "metergate_gateway_overhead_seconds_count"); n == 0 {
				t.Fatal("no gateway overhead observed")
			}
			for _, name := range []string{"go_sched_latencies_seconds_count", "go_sched_pauses_total_gc_seconds_count", "go_memstats_mallocs_total"} {
				metric(t, in, name)
			}
		})
	})
}

func TestIntegration_ClosedUpstreamIs502(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := "http://" + ln.Addr().String()
	ln.Close()
	forEachEngine(t, func(t *testing.T, eng string) {
		in := start(t, 1000, map[string]string{"IO_ENGINE": eng, "METERGATE_UPSTREAM_URL": dead})
		if resp, _ := do(t, "GET", in.base+"/", seedKey(t, "bench"), nil); resp.StatusCode != 502 {
			t.Fatalf("status %d", resp.StatusCode)
		}
	})
}

func TestIntegration_DrainOnShutdown(t *testing.T) {
	forEachEngine(t, func(t *testing.T, eng string) {
		in := start(t, 5000, map[string]string{"IO_ENGINE": eng})
		bench := seedKey(t, "bench")
		do(t, "GET", in.base+"/", bench, nil) // warm L1

		type result struct {
			resp *http.Response
			err  error
		}
		got := make(chan result, 1)
		go func() {
			req, _ := http.NewRequest("GET", in.base+"/?wait=700ms", nil)
			req.Header.Set("x-api-key", bench)
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
			got <- result{resp, err}
		}()
		time.Sleep(300 * time.Millisecond) // request is waiting on the upstream
		in.cancel()

		r := <-got
		if r.err != nil || r.resp.StatusCode != 200 || !r.resp.Close {
			t.Fatalf("in-flight request: %+v (want 200 with Connection: close)", r)
		}
		select {
		case err := <-in.done:
			if err != nil {
				t.Fatal(err)
			}
			in.done <- nil
		case <-time.After(5 * time.Second):
			t.Fatal("Run did not return after the drain")
		}
		if c, err := net.DialTimeout("tcp", strings.TrimPrefix(in.base, "http://"), time.Second); err == nil {
			c.Close()
			t.Fatal("new connection accepted after shutdown")
		}
	})
}

// TestIntegration_AllocationsPerRequest measures the whole process while a raw TCP client (which
// allocates nothing itself) sends keep-alive requests through the gateway to whoami. Background
// work (the rate-limit aggregator's Redis pipeline every 100ms) allocates by time, not by request,
// so its idle rate over the same span is subtracted.
func TestIntegration_AllocationsPerRequest(t *testing.T) {
	if raceEnabled {
		t.Skip("sync.Pool drops items under -race")
	}
	forEachEngine(t, func(t *testing.T, eng string) {
		in := start(t, 2500, map[string]string{"IO_ENGINE": eng, "OVERLOAD_MAX_INFLIGHT": "256"}) // as deployed
		bench := seedKey(t, "bench")
		mallocs := func() uint64 {
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			return m.Mallocs
		}
		measure := func(extra string) (raw, adjusted float64) {
			c, err := net.Dial("tcp", strings.TrimPrefix(in.base, "http://"))
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			req := []byte("GET /health HTTP/1.1\r\nHost: gw\r\nx-api-key: " + bench + "\r\n" + extra + "\r\n")
			buf := make([]byte, 4096)
			end := []byte("\r\n\r\n")
			roundTrip := func() {
				if _, err := c.Write(req); err != nil {
					t.Fatal(err)
				}
				n := 0
				for n < 4 || !bytes.Equal(buf[n-4:n], end) {
					m, err := c.Read(buf[n:])
					if err != nil {
						t.Fatal(err)
					}
					n += m
				}
				if !bytes.HasPrefix(buf, []byte("HTTP/1.1 200 ")) {
					t.Fatalf("response %q", buf[:n])
				}
			}
			for i := 0; i < 2000; i++ {
				roundTrip()
			}
			const n = 10000
			before, start := mallocs(), time.Now()
			for i := 0; i < n; i++ {
				roundTrip()
			}
			loaded, took := mallocs()-before, time.Since(start)
			before = mallocs()
			time.Sleep(took)
			idle := mallocs() - before
			return float64(loaded) / n, (float64(loaded) - float64(idle)) / n
		}
		raw, normal := measure("")
		chaosRaw, chaos := measure(engine.ChaosHeader + ": true\r\n")
		t.Logf("%s: %.3f allocations per request (%.3f before subtracting idle background), chaos header %.3f (%.3f)",
			eng, normal, raw, chaos, chaosRaw)
		if normal >= 0.2 {
			t.Fatalf("%.3f allocations per request, want < 0.2", normal)
		}
		if chaos < 1.5 {
			t.Fatalf("chaos header: %.3f allocations per request, want its two fresh buffers", chaos)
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
	forEachEngine(t, redisOutage)
}

func redisOutage(t *testing.T, eng string) {
	awayFromWindowEdge(t)
	rl := newRelay(t, strings.Split(redisHost, ",")[0])
	in := start(t, 2500, map[string]string{"REDIS_HOST": rl.addr(), "IO_ENGINE": eng})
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

// metric reads one sample, e.g. name or name{label="v"}, from the diagnostics port.
func metric(t *testing.T, in *instance, name string) float64 {
	t.Helper()
	_, body := do(t, "GET", in.diag+"/metrics", "", nil)
	for _, line := range strings.Split(body, "\n") {
		if v, ok := strings.CutPrefix(line, name+" "); ok {
			f, err := strconv.ParseFloat(v, 64)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			return f
		}
	}
	t.Fatalf("%s not exported", name)
	return 0
}

// With shedding on, a slow upstream and more clients than the limit get fast 503s, and the AIMD
// limit falls because latency rose far above the fast-upstream baseline.
func TestIntegration_OverloadShedsWhenUpstreamSlows(t *testing.T) {
	forEachEngine(t, func(t *testing.T, eng string) {
		in := start(t, 2500, map[string]string{"IO_ENGINE": eng, "OVERLOAD_MAX_INFLIGHT": "16", "OVERLOAD_MIN_INFLIGHT": "2"})
		bench := seedKey(t, "bench")
		for i := 0; i < 24; i++ { // fast requests set the baseline
			if resp, _ := do(t, "GET", in.base+"/", bench, nil); resp.StatusCode != 200 {
				t.Fatalf("warm-up: status %d", resp.StatusCode)
			}
		}
		if limit := metric(t, in, "metergate_overload_concurrency_limit"); limit != 16 {
			t.Fatalf("limit %v before the slowdown, want 16", limit)
		}

		var ok, shed, other atomic.Int64
		var wg sync.WaitGroup
		for c := 0; c < 32; c++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < 6; i++ {
					req, _ := http.NewRequest("GET", in.base+"/?wait=300ms", nil)
					req.Header.Set("x-api-key", bench)
					resp, err := http.DefaultClient.Do(req)
					if err != nil {
						other.Add(1)
						continue
					}
					io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
					switch {
					case resp.StatusCode == 200:
						ok.Add(1)
					case resp.StatusCode == 503 && resp.Header.Get("Retry-After") == "1":
						shed.Add(1)
					default:
						other.Add(1)
					}
				}
			}()
		}
		wg.Wait()
		limit := metric(t, in, "metergate_overload_concurrency_limit")
		t.Logf("%s: %d ok, %d shed, limit 16 → %v", eng, ok.Load(), shed.Load(), limit)
		if ok.Load() == 0 || shed.Load() == 0 || other.Load() != 0 {
			t.Fatalf("%d ok, %d shed, %d other: want both 200s and 503s only", ok.Load(), shed.Load(), other.Load())
		}
		if limit >= 16 {
			t.Fatalf("limit %v did not drop while the upstream was slow", limit)
		}
		if got := metric(t, in, "metergate_overload_shed_total"); got != float64(shed.Load()) {
			t.Fatalf("shed_total %v, clients saw %d 503s", got, shed.Load())
		}
		if got := metric(t, in, "metergate_overload_inflight"); got != 0 {
			t.Fatalf("inflight %v after every response", got)
		}
	})
}

// After enough 401s the XDP shield drops the client's packets to the proxy port in the kernel,
// while other ports (diagnostics here) still answer it.
func TestIntegration_XDPShieldBlocksRepeated401s(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("XDP needs Linux")
	}
	forEachEngine(t, func(t *testing.T, eng string) {
		in := start(t, 2500, map[string]string{"IO_ENGINE": eng, "SHIELD_IFACE": "lo", "SHIELD_401_THRESHOLD": "5"})
		proxy := strings.TrimPrefix(in.base, "http://")
		for i := 0; i < 5; i++ {
			if resp := rawRequest(t, in.base, "GET / HTTP/1.1\r\nHost: gw\r\nx-api-key: not-a-real-key\r\n\r\n"); resp.StatusCode != 401 {
				t.Fatalf("request %d: status %d", i, resp.StatusCode)
			}
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			c, err := net.DialTimeout("tcp", proxy, 300*time.Millisecond)
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				break // the SYN was dropped: no SYN-ACK and no RST
			}
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			c.Close()
			if time.Now().After(deadline) {
				t.Fatal("the proxy port still accepts a client blocked for repeated 401s")
			}
			time.Sleep(50 * time.Millisecond)
		}
		if resp, _ := do(t, "GET", in.diag+"/health", "", nil); resp.StatusCode != 200 {
			t.Fatalf("diagnostics port = %d for a blocked client, want 200", resp.StatusCode)
		}
		if n := metric(t, in, `metergate_xdp_packets_total{action="drop"}`); n == 0 {
			t.Fatal("the XDP drop counter did not move")
		}
	})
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

func TestIntegration_BadSettingsAreRejected(t *testing.T) {
	cases := []struct{ env, value, want string }{
		{"METERGATE_PORT", "not-a-port", "METERGATE_PORT"},
		{"METERGATE_UPSTREAM_URL", "https://upstream:443", "upstreamUrl"},
		{"METERGATE_UPSTREAM_URL", "http://upstream:80/prefix", "upstreamUrl"},
		{"IO_ENGINE", "carrier-pigeon", "IO_ENGINE"},
		{"IO_PIN_CPUS", "sometimes", "IO_PIN_CPUS"},
		{"SHIELD_IFACE", "no-such-if0", "SHIELD_IFACE"}, // fails after the engine is built, so this also checks it is released
		{"SHIELD_401_THRESHOLD", "0", "SHIELD_401_THRESHOLD"},
		{"SHIELD_401_WINDOW", "soon", "SHIELD_401_WINDOW"},
		{"SHIELD_BLOCK_FOR", "-1s", "SHIELD_BLOCK_FOR"},
		{"OVERLOAD_MAX_INFLIGHT", "lots", "OVERLOAD_MAX_INFLIGHT"},
	}
	for _, tc := range cases {
		t.Run(tc.env+"="+tc.value, func(t *testing.T) {
			cfgPath := filepath.Join(t.TempDir(), "metergate.yml")
			os.WriteFile(cfgPath, []byte(fmt.Sprintf(configTemplate, upstreamURL, 2500)), 0o644)
			t.Setenv("METERGATE_CONFIG_PATH", cfgPath)
			t.Setenv("REDIS_HOST", redisHost)
			t.Setenv("METERGATE_KEY_HASH_SECRET", testSecret)
			t.Setenv("METERGATE_PORT", "0")
			t.Setenv("METERGATE_METRICS_PORT", "0")
			t.Setenv(tc.env, tc.value)
			if _, err := app.New(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("app.New = %v, want an error naming %s", err, tc.want)
			}
		})
	}
}
