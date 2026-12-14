//go:build linux || darwin

package engine

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/overload"
	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/policy"
)

// syncPolicy is safe to call from every loop and resolve goroutine at once.
type syncPolicy struct {
	l1Hit    atomic.Bool
	resolves atomic.Int64
	deny     atomic.Bool
}

func (p *syncPolicy) decide() policy.PolicyDecision {
	if p.deny.Load() {
		return policy.PolicyDecision{Reason: policy.ReasonInvalidKey}
	}
	return allowed
}

func (p *syncPolicy) TryEvaluate(policy.EvaluationContext) (policy.PolicyDecision, bool) {
	if !p.l1Hit.Load() {
		return policy.PolicyDecision{}, false
	}
	return p.decide(), true
}

func (p *syncPolicy) Evaluate(context.Context, policy.EvaluationContext) policy.PolicyDecision {
	p.resolves.Add(1)
	return p.decide()
}

var (
	upOK     = []byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
	bigBody  = bytes.Repeat([]byte("x"), 4<<20)
	upBig    = append([]byte("HTTP/1.1 200 OK\r\nContent-Length: "+strconv.Itoa(len(bigBody))+"\r\n\r\n"), bigBody...)
	upChunk  = []byte("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n6\r\n world\r\n0\r\n\r\n")
	upClose  = []byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
	upEOFEnd = []byte("HTTP/1.1 200 OK\r\n\r\nuntil-close")
)

// fakeUpstream answers by path and counts connections. Steady-state GETs do not allocate.
type fakeUpstream struct {
	ln     net.Listener
	conns  atomic.Int64
	open   atomic.Int64
	inSlow atomic.Int64 // /slow requests being answered
	slow   time.Duration
}

func newFakeUpstream(t *testing.T) *fakeUpstream {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	u := &fakeUpstream{ln: ln, slow: time.Second}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			u.conns.Add(1)
			u.open.Add(1)
			go u.serve(c)
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return u
}

func (u *fakeUpstream) addr() string { return u.ln.Addr().String() }

func (u *fakeUpstream) serve(c net.Conn) {
	defer u.open.Add(-1)
	defer c.Close()
	buf := make([]byte, 64<<10)
	n := 0
	for {
		m, err := c.Read(buf[n:])
		if err != nil {
			return
		}
		n += m
		for {
			end := headLen(buf[:n])
			if end < 0 {
				break
			}
			total := end + bodyLen(buf[:end])
			if n < total {
				break
			}
			if !u.respond(c, buf[:end]) {
				return
			}
			n = copy(buf, buf[total:n])
		}
	}
}

func bodyLen(head []byte) int {
	i := bytes.Index(head, []byte("Content-Length: "))
	if i < 0 {
		return 0
	}
	j := i + len("Content-Length: ")
	k := bytes.IndexByte(head[j:], '\r')
	n, _ := strconv.Atoi(string(head[j : j+k]))
	return n
}

// respond writes the response for head; false closes the connection.
func (u *fakeUpstream) respond(c net.Conn, head []byte) bool {
	path := head[bytes.IndexByte(head, ' ')+1:]
	switch {
	case bytes.HasPrefix(path, []byte("/slow")):
		u.inSlow.Add(1)
		time.Sleep(u.slow)
		defer u.inSlow.Add(-1)
	case bytes.HasPrefix(path, []byte("/big")):
		c.Write(upBig)
		return true
	case bytes.HasPrefix(path, []byte("/chunked")):
		c.Write(upChunk)
		return true
	case bytes.HasPrefix(path, []byte("/close")):
		c.Write(upClose)
		return false
	case bytes.HasPrefix(path, []byte("/until-close")):
		c.Write(upEOFEnd)
		return false
	case bytes.HasPrefix(path, []byte("/hangup")):
		return false
	}
	c.Write(upOK)
	return true
}

type running struct {
	e      Engine
	addr   string
	pol    *syncPolicy
	cancel context.CancelFunc
	done   chan error
}

// eachEngine runs f once per engine this OS has, in "auto" order.
func eachEngine(t *testing.T, f func(t *testing.T, name string)) {
	for _, name := range Supported() {
		t.Run(name, func(t *testing.T) { f(t, name) })
	}
}

func startEngine(t *testing.T, name, upstream string, mod func(*Config)) *running {
	t.Helper()
	pol := &syncPolicy{}
	pol.l1Hit.Store(true)
	cfg := Config{Name: name, Upstream: upstream, Policy: pol, KeyHeader: "x-api-key", Loops: 2, Grace: 2 * time.Second, UpstreamTimeout: 2 * time.Second}
	if mod != nil {
		mod(&cfg)
	}
	e, err := New(cfg)
	if errors.Is(err, ErrUnsupported) && os.Getenv("TEST_IO_URING") != "available" {
		t.Skipf("%s: %v", name, err) // e.g. io_uring under Docker's default seccomp profile
	}
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &running{e: e, pol: pol, cancel: cancel, done: make(chan error, 1)}
	r.addr = "127.0.0.1" + e.Addr()[strings.LastIndexByte(e.Addr(), ':'):]
	go func() { r.done <- e.Run(ctx) }()
	t.Cleanup(func() { r.stop(t) })
	return r
}

func (r *running) stop(t *testing.T) {
	r.cancel()
	select {
	case err := <-r.done:
		if err != nil {
			t.Errorf("Run: %v", err)
		}
		r.done <- nil // later stops return at once
	case <-time.After(10 * time.Second):
		t.Error("Run did not return")
	}
}

type client struct {
	t  *testing.T
	c  net.Conn
	br *bufio.Reader
}

func dialClient(t *testing.T, addr string) *client {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return &client{t: t, c: c, br: bufio.NewReader(c)}
}

func (c *client) get(path string, extra string) (*http.Response, string) {
	c.t.Helper()
	if _, err := io.WriteString(c.c, "GET "+path+" HTTP/1.1\r\nHost: gw\r\nx-api-key: k1\r\n"+extra+"\r\n"); err != nil {
		c.t.Fatal(err)
	}
	return c.read()
}

func (c *client) read() (*http.Response, string) {
	c.t.Helper()
	c.c.SetReadDeadline(time.Now().Add(10 * time.Second))
	resp, err := http.ReadResponse(c.br, nil)
	if err != nil {
		c.t.Fatalf("reading response: %v", err)
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatalf("reading body: %v", err)
	}
	return resp, string(b)
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestEngine_ProxiesAndReusesConnections(t *testing.T) {
	eachEngine(t, func(t *testing.T, name string) {
		up := newFakeUpstream(t)
		r := startEngine(t, name, up.addr(), func(c *Config) { c.Loops = 1 })
		cl := dialClient(t, r.addr)
		for i := 0; i < 5; i++ {
			resp, body := cl.get("/", "")
			if resp.StatusCode != 200 || body != "ok" || resp.Header.Get("X-RateLimit-Remaining") != "41" {
				t.Fatalf("request %d: %d %q %v", i, resp.StatusCode, body, resp.Header)
			}
		}
		if n := up.conns.Load(); n != 1 {
			t.Fatalf("upstream saw %d connections for 5 sequential requests, want 1 (pooled)", n)
		}
	})
}

func TestEngine_ResponseShapes(t *testing.T) {
	eachEngine(t, func(t *testing.T, name string) {
		up := newFakeUpstream(t)
		r := startEngine(t, name, up.addr(), nil)
		cl := dialClient(t, r.addr)

		resp, body := cl.get("/chunked", "")
		if resp.StatusCode != 200 || body != "hello world" {
			t.Fatalf("chunked: %d %q", resp.StatusCode, body)
		}
		resp, body = cl.get("/big", "")
		if resp.StatusCode != 200 || body != string(bigBody) {
			t.Fatalf("big: %d, %d bytes", resp.StatusCode, len(body))
		}
		resp, body = cl.get("/close", "")
		if resp.StatusCode != 200 || body != "ok" {
			t.Fatalf("upstream close: %d %q", resp.StatusCode, body)
		}
		resp, body = cl.get("/", "") // the pool must not hand out the closed connection
		if resp.StatusCode != 200 || body != "ok" {
			t.Fatalf("after upstream close: %d %q", resp.StatusCode, body)
		}
		resp, body = cl.get("/until-close", "")
		if body != "until-close" || !resp.Close {
			t.Fatalf("close-delimited: %q close=%v", body, resp.Close)
		}
	})
}

func TestEngine_GatewayErrors(t *testing.T) {
	eachEngine(t, func(t *testing.T, name string) {
		up := newFakeUpstream(t)
		t.Run("upstream hangs up before answering", func(t *testing.T) {
			r := startEngine(t, name, up.addr(), nil)
			if resp, _ := dialClient(t, r.addr).get("/hangup", ""); resp.StatusCode != 502 {
				t.Fatalf("status %d", resp.StatusCode)
			}
		})
		t.Run("nothing listens upstream", func(t *testing.T) {
			ln, _ := net.Listen("tcp", "127.0.0.1:0")
			dead := ln.Addr().String()
			ln.Close()
			r := startEngine(t, name, dead, nil)
			cl := dialClient(t, r.addr)
			for i := 0; i < 2; i++ { // the connection stays usable
				if resp, _ := cl.get("/", ""); resp.StatusCode != 502 {
					t.Fatalf("status %d", resp.StatusCode)
				}
			}
		})
		t.Run("slow upstream is a 504", func(t *testing.T) {
			r := startEngine(t, name, up.addr(), func(c *Config) { c.UpstreamTimeout = 200 * time.Millisecond })
			start := time.Now()
			resp, _ := dialClient(t, r.addr).get("/slow", "")
			if resp.StatusCode != 504 || time.Since(start) > 900*time.Millisecond {
				t.Fatalf("status %d after %v", resp.StatusCode, time.Since(start))
			}
		})
		t.Run("policy denial never reaches the upstream", func(t *testing.T) {
			r := startEngine(t, name, up.addr(), nil)
			r.pol.deny.Store(true)
			before := up.conns.Load()
			if resp, _ := dialClient(t, r.addr).get("/", ""); resp.StatusCode != 401 {
				t.Fatalf("status %d", resp.StatusCode)
			}
			if up.conns.Load() != before {
				t.Fatal("denied request opened an upstream connection")
			}
		})
		t.Run("malformed request closes the connection", func(t *testing.T) {
			r := startEngine(t, name, up.addr(), nil)
			cl := dialClient(t, r.addr)
			io.WriteString(cl.c, "NOT HTTP\r\n\r\n")
			resp, _ := cl.read()
			if resp.StatusCode != 400 || !resp.Close {
				t.Fatalf("status %d close=%v", resp.StatusCode, resp.Close)
			}
		})
	})
}

func TestEngine_Reports401ClientIPs(t *testing.T) {
	eachEngine(t, func(t *testing.T, name string) {
		up := newFakeUpstream(t)
		var mu sync.Mutex
		var got []netip.Addr
		r := startEngine(t, name, up.addr(), func(c *Config) {
			c.Unauthorized = func(ip netip.Addr) { mu.Lock(); got = append(got, ip); mu.Unlock() }
		})
		cl := dialClient(t, r.addr)
		cl.get("/", "") // allowed: not reported
		r.pol.deny.Store(true)
		for _, hit := range []bool{true, false} { // decided on the loop, then off it
			r.pol.l1Hit.Store(hit)
			if resp, _ := cl.get("/", ""); resp.StatusCode != 401 {
				t.Fatalf("status %d", resp.StatusCode)
			}
		}
		mu.Lock()
		defer mu.Unlock()
		lo := netip.MustParseAddr("127.0.0.1")
		if len(got) != 2 || got[0] != lo || got[1] != lo {
			t.Fatalf("reported %v, want 127.0.0.1 twice", got)
		}
	})
}

func TestEngine_ShedsPastTheOverloadLimit(t *testing.T) {
	eachEngine(t, func(t *testing.T, name string) {
		up := newFakeUpstream(t)
		up.slow = 300 * time.Millisecond
		lim := overload.New(overload.Config{Max: 1, Min: 1, Tolerance: 2})
		r := startEngine(t, name, up.addr(), func(c *Config) { c.Overload = lim })
		busy := dialClient(t, r.addr)
		io.WriteString(busy.c, "GET /slow HTTP/1.1\r\nHost: gw\r\nx-api-key: k1\r\n\r\n")
		eventually(t, "the /slow request to reach the upstream", func() bool { return up.inSlow.Load() == 1 })
		resp, _ := dialClient(t, r.addr).get("/", "")
		if resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "1" {
			t.Fatalf("status %d Retry-After %q, want 503 and 1", resp.StatusCode, resp.Header.Get("Retry-After"))
		}
		if resp, _ := busy.read(); resp.StatusCode != 200 {
			t.Fatalf("held request: status %d", resp.StatusCode)
		}
		// A client that leaves mid-request gives its slot back too.
		gone := dialClient(t, r.addr)
		io.WriteString(gone.c, "GET /slow HTTP/1.1\r\nHost: gw\r\nx-api-key: k1\r\n\r\n")
		eventually(t, "the /slow request to reach the upstream", func() bool { return up.inSlow.Load() == 1 })
		gone.c.Close()
		eventually(t, "every overload slot to be released", func() bool { return lim.Inflight() == 0 })
		if lim.Shed() != 1 {
			t.Fatalf("shed %d, want 1", lim.Shed())
		}
	})
}

func TestEngine_L1MissResolvesOffLoop(t *testing.T) {
	eachEngine(t, func(t *testing.T, name string) {
		up := newFakeUpstream(t)
		r := startEngine(t, name, up.addr(), nil)
		r.pol.l1Hit.Store(false)
		cl := dialClient(t, r.addr)
		for i := 0; i < 3; i++ {
			if resp, body := cl.get("/", ""); resp.StatusCode != 200 || body != "ok" {
				t.Fatalf("status %d %q", resp.StatusCode, body)
			}
		}
		if n := r.pol.resolves.Load(); n != 3 {
			t.Fatalf("resolves = %d, want 3", n)
		}
	})
}

// A client that leaves while its request is upstream is noticed on the next write; the completed
// upstream response leaves that connection reusable.
func TestEngine_ClientGoneMidRequest(t *testing.T) {
	eachEngine(t, func(t *testing.T, name string) {
		up := newFakeUpstream(t)
		up.slow = 200 * time.Millisecond
		r := startEngine(t, name, up.addr(), func(c *Config) { c.Loops = 1 })
		gone := dialClient(t, r.addr)
		io.WriteString(gone.c, "GET /slow HTTP/1.1\r\nHost: gw\r\nx-api-key: k1\r\n\r\n")
		eventually(t, "request upstream", func() bool { return up.inSlow.Load() == 1 })
		gone.c.Close()
		time.Sleep(400 * time.Millisecond)
		if resp, body := dialClient(t, r.addr).get("/", ""); resp.StatusCode != 200 || body != "ok" {
			t.Fatalf("next client: %d %q", resp.StatusCode, body)
		}
		if n := up.conns.Load(); n != 1 {
			t.Fatalf("upstream saw %d connections, want the first one reused", n)
		}
	})
}

func TestEngine_ConcurrentClients(t *testing.T) {
	eachEngine(t, func(t *testing.T, name string) {
		up := newFakeUpstream(t)
		r := startEngine(t, name, up.addr(), nil)
		var wg sync.WaitGroup
		var failed atomic.Int64
		for i := 0; i < 50; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				c, err := net.Dial("tcp", r.addr)
				if err != nil {
					failed.Add(1)
					return
				}
				defer c.Close()
				br := bufio.NewReader(c)
				for j := 0; j < 40; j++ {
					io.WriteString(c, "GET / HTTP/1.1\r\nHost: gw\r\nx-api-key: k1\r\n\r\n")
					resp, err := http.ReadResponse(br, nil)
					if err != nil {
						failed.Add(1)
						return
					}
					b, _ := io.ReadAll(resp.Body)
					if resp.StatusCode != 200 || string(b) != "ok" {
						failed.Add(1)
					}
				}
			}()
		}
		wg.Wait()
		if failed.Load() != 0 {
			t.Fatalf("%d of 2000 requests failed", failed.Load())
		}
	})
}

func TestEngine_SlowReaderGetsEveryByte(t *testing.T) {
	eachEngine(t, func(t *testing.T, name string) {
		up := newFakeUpstream(t)
		r := startEngine(t, name, up.addr(), nil)
		c, err := net.Dial("tcp", r.addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		io.WriteString(c, "GET /big HTTP/1.1\r\nHost: gw\r\nx-api-key: k1\r\n\r\n")
		time.Sleep(300 * time.Millisecond) // socket buffers fill and the proxy stops reading upstream
		c.SetReadDeadline(time.Now().Add(10 * time.Second))
		resp, err := http.ReadResponse(bufio.NewReaderSize(c, 1024), nil)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.Copy(io.Discard, resp.Body)
		if err != nil || got != int64(len(bigBody)) {
			t.Fatalf("got %d bytes, err %v", got, err)
		}
	})
}

func TestEngine_DrainFinishesInFlightAndRefusesNew(t *testing.T) {
	eachEngine(t, func(t *testing.T, name string) {
		up := newFakeUpstream(t)
		up.slow = 400 * time.Millisecond
		r := startEngine(t, name, up.addr(), nil)
		idle := dialClient(t, r.addr)
		idle.get("/", "")
		busy := dialClient(t, r.addr)
		io.WriteString(busy.c, "GET /slow HTTP/1.1\r\nHost: gw\r\nx-api-key: k1\r\n\r\n")
		eventually(t, "request upstream", func() bool { return up.inSlow.Load() == 1 })

		r.cancel()
		resp, body := busy.read()
		if resp.StatusCode != 200 || body != "ok" || !resp.Close {
			t.Fatalf("in-flight request: %d %q close=%v", resp.StatusCode, body, resp.Close)
		}
		idle.c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := idle.br.ReadByte(); !errors.Is(err, io.EOF) {
			t.Fatalf("idle keep-alive connection: %v, want EOF", err)
		}
		select {
		case err := <-r.done:
			if err != nil {
				t.Fatal(err)
			}
			r.done <- nil
		case <-time.After(5 * time.Second):
			t.Fatal("Run did not return after the drain")
		}
		if c, err := net.DialTimeout("tcp", r.addr, time.Second); err == nil {
			c.Close()
			t.Fatal("new connection accepted after the drain")
		}
	})
}

func TestEngine_DrainGivesUpAfterGrace(t *testing.T) {
	eachEngine(t, func(t *testing.T, name string) {
		up := newFakeUpstream(t)
		up.slow = 5 * time.Second
		r := startEngine(t, name, up.addr(), func(c *Config) { c.Grace = 300 * time.Millisecond; c.UpstreamTimeout = 10 * time.Second })
		cl := dialClient(t, r.addr)
		io.WriteString(cl.c, "GET /slow HTTP/1.1\r\nHost: gw\r\nx-api-key: k1\r\n\r\n")
		eventually(t, "request upstream", func() bool { return up.inSlow.Load() == 1 })
		start := time.Now()
		r.cancel()
		<-r.done
		r.done <- nil
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("drain took %v with a 300ms grace", d)
		}
	})
}

// Keep-alive round trips through a real loop allocate nothing per request.
func TestEngine_ZeroAllocsPerRequest(t *testing.T) {
	eachEngine(t, func(t *testing.T, name string) {
		if raceEnabled {
			t.Skip("sync.Pool drops items under -race")
		}
		up := newFakeUpstream(t)
		r := startEngine(t, name, up.addr(), func(c *Config) { c.Loops = 1 })
		c, err := net.Dial("tcp", r.addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		req := []byte("GET / HTTP/1.1\r\nHost: gw\r\nx-api-key: k1\r\n\r\n")
		buf := make([]byte, 4096)
		roundTrip := func() {
			c.Write(req)
			n := 0
			for !bytes.HasSuffix(buf[:n], []byte("\r\n\r\nok")) {
				m, err := c.Read(buf[n:])
				if err != nil {
					t.Fatal(err)
				}
				n += m
			}
		}
		for i := 0; i < 1000; i++ {
			roundTrip()
		}
		const n = 5000
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for i := 0; i < n; i++ {
			roundTrip()
		}
		runtime.ReadMemStats(&after)
		if per := float64(after.Mallocs-before.Mallocs) / n; per > 0.05 {
			t.Fatalf("%.3f allocations per request (whole process), want ≈0", per)
		}
	})
}

func TestPick(t *testing.T) {
	ok := func(name string) func(Config) (Engine, error) {
		return func(Config) (Engine, error) { return fakeEngine(name), nil }
	}
	fail := func(err error) func(Config) (Engine, error) {
		return func(Config) (Engine, error) { return nil, err }
	}
	cands := func(first func(Config) (Engine, error)) []candidate {
		return []candidate{{"fast", first}, {"plain", ok("plain")}}
	}
	cases := []struct {
		name, want string
		first      func(Config) (Engine, error)
		wantErr    string
	}{
		{"auto", "fast", ok("fast"), ""},
		{"", "fast", ok("fast"), ""},
		{"auto", "plain", fail(errors.Join(ErrUnsupported, errors.New("ENOSYS"))), ""},
		{"auto", "", fail(errors.New("bind: address in use")), "address in use"},
		{"fast", "", fail(ErrUnsupported), "not supported"},
		{"plain", "plain", fail(ErrUnsupported), ""},
		{"nope", "", ok("fast"), `IO_ENGINE="nope" is not available`},
	}
	for _, tc := range cases {
		e, err := pick(Config{Name: tc.name}, cands(tc.first))
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%q: err %v, want %q", tc.name, err, tc.wantErr)
			}
			continue
		}
		if err != nil || e.Name() != tc.want {
			t.Errorf("%q: got %v, %v; want %s", tc.name, e, err, tc.want)
		}
	}
	if s := Supported(); len(s) == 0 {
		t.Fatal("no engine for this OS")
	}
}

type fakeEngine string

func (f fakeEngine) Name() string                  { return string(f) }
func (f fakeEngine) Addr() string                  { return "" }
func (f fakeEngine) Loops() int                    { return 1 }
func (f fakeEngine) Run(ctx context.Context) error { return nil }

func TestNew_RejectsBadSettings(t *testing.T) {
	eachEngine(t, func(t *testing.T, name string) {
		pol := &syncPolicy{}
		r := startEngine(t, name, "127.0.0.1:1", nil)
		if _, err := New(Config{Name: name, Upstream: "no-port", Policy: pol}); err == nil {
			t.Fatal("upstream without a port accepted")
		}
		port, _ := strconv.Atoi(r.addr[strings.LastIndexByte(r.addr, ':')+1:])
		if _, err := New(Config{Name: name, Upstream: "127.0.0.1:1", Policy: pol, Port: port}); err == nil {
			t.Fatal("second engine bound a port in use")
		}
	})
}
