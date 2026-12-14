package engine

import (
	"bytes"
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/overload"
	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/policy"
	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/telemetry"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
)

// fakePolicy answers every request with decision; l1Hit=false forces the off-loop path.
type fakePolicy struct {
	decision policy.PolicyDecision
	l1Hit    bool
	tries    int
	resolves int
	last     policy.EvaluationContext
}

func (f *fakePolicy) TryEvaluate(ec policy.EvaluationContext) (policy.PolicyDecision, bool) {
	f.tries++
	f.last = ec
	return f.decision, f.l1Hit
}

func (f *fakePolicy) Evaluate(_ context.Context, ec policy.EvaluationContext) policy.PolicyDecision {
	f.resolves++
	f.last = ec
	return f.decision
}

var allowed = policy.PolicyDecision{
	Allowed: true, Reason: policy.ReasonAllowed, Remaining: 41,
	Reset: time.Unix(1800000000, 0), RouteID: "graphql", Plan: "bench", TenantID: "t1",
}

var testTimeouts = timeouts{
	upstream: 2 * time.Second, idle: 60 * time.Second, head: 10 * time.Second, write: 30 * time.Second,
}

// harness plays the engine: it moves bytes in and out of a session and records effects.
type harness struct {
	t        *testing.T
	s        *session
	pol      *fakePolicy
	now      int64
	fx       effect
	toClient bytes.Buffer
	toUp     bytes.Buffer
}

func newHarness(t *testing.T) *harness {
	pol := &fakePolicy{decision: allowed, l1Hit: true}
	cfg := &sessionConfig{gate: &gate{policy: pol, keyHeader: "x-api-key"}, timeouts: testTimeouts}
	h := &harness{t: t, s: newSession(cfg), pol: pol, now: time.Unix(1700000000, 0).UnixNano()}
	cfg.clock = func() int64 { return h.now }
	h.s.reset(h.now)
	return h
}

func (h *harness) advance(d time.Duration) { h.now += int64(d) }

func (h *harness) clientSends(data string) {
	for len(data) > 0 {
		buf := h.s.clientReadBuf()
		if len(buf) == 0 {
			h.t.Fatalf("client buffer full with %d bytes unsent (state %d)", len(data), h.s.st)
		}
		n := copy(buf, data)
		data = data[n:]
		h.fx |= h.s.clientRead(n, h.now)
	}
}

// flush writes everything pending in both directions, like a fast network.
func (h *harness) flush() {
	for {
		progressed := false
		if p := h.s.clientPending(); len(p) > 0 {
			h.toClient.Write(p)
			h.fx |= h.s.clientWrote(len(p), h.now)
			progressed = true
		}
		if p := h.s.upstreamPending(); len(p) > 0 {
			h.toUp.Write(p)
			h.fx |= h.s.upstreamWrote(len(p), h.now)
			progressed = true
		}
		if !progressed {
			return
		}
	}
}

func (h *harness) connect(reused bool) {
	if h.fx&fxConnect == 0 {
		h.t.Fatalf("connect without fxConnect (fx=%b, state %d)", h.fx, h.s.st)
	}
	h.fx &^= fxConnect
	h.fx |= h.s.upstreamConnected(reused, h.now)
}

func (h *harness) upstreamSends(data string) {
	for len(data) > 0 {
		buf := h.s.upstreamReadBuf()
		if len(buf) == 0 || !h.s.wantUpstreamRead() {
			h.flush()
			buf = h.s.upstreamReadBuf()
			if !h.s.wantUpstreamRead() {
				h.t.Fatalf("upstream blocked with %d bytes unsent (state %d)", len(data), h.s.st)
			}
		}
		n := copy(buf, data)
		data = data[n:]
		h.fx |= h.s.upstreamRead(n, h.now)
	}
	h.flush()
}

func (h *harness) take(e effect) bool {
	had := h.fx&e != 0
	h.fx &^= e
	return had
}

func (h *harness) clientGot() string {
	s := h.toClient.String()
	h.toClient.Reset()
	return s
}

func (h *harness) upstreamGot() string {
	s := h.toUp.String()
	h.toUp.Reset()
	return s
}

const getReq = "GET /graphql?x=1 HTTP/1.1\r\nHost: gw\r\nx-api-key: k1\r\n\r\n"
const okResp = "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nhello"

// roundTrip sends one allowed request through and returns what the client received.
func (h *harness) roundTrip(req, resp string, reused bool) string {
	h.clientSends(req)
	h.connect(reused)
	h.flush()
	h.upstreamSends(resp)
	return h.clientGot()
}

func TestSession_ProxiesAndInjectsRateLimitHeaders(t *testing.T) {
	h := newHarness(t)
	got := h.roundTrip(getReq, okResp, false)

	if up := h.upstreamGot(); up != getReq {
		t.Fatalf("upstream got %q, want the request untouched", up)
	}
	want := "HTTP/1.1 200 OK\r\nContent-Length: 5\r\nX-RateLimit-Remaining: 41\r\nX-RateLimit-Reset: 1800000000\r\n\r\nhello"
	if got != want {
		t.Fatalf("client got %q\nwant %q", got, want)
	}
	if !h.take(fxRelease) || !h.s.upReusable {
		t.Fatal("upstream should be released for reuse")
	}
	if h.s.st != stHead || h.fx != 0 {
		t.Fatalf("state %d fx %b, want idle keep-alive", h.s.st, h.fx)
	}
	if h.pol.last.APIKey != "k1" || h.pol.last.Method != "GET" || h.pol.last.Path != "/graphql" {
		t.Fatalf("policy saw %+v", h.pol.last)
	}
}

func TestSession_KeepAliveServesSequentialRequests(t *testing.T) {
	h := newHarness(t)
	for i := 0; i < 3; i++ {
		if got := h.roundTrip(getReq, okResp, i > 0); !strings.HasSuffix(got, "hello") {
			t.Fatalf("request %d got %q", i, got)
		}
		h.take(fxRelease)
	}
}

func TestSession_BearerTokenWins(t *testing.T) {
	h := newHarness(t)
	h.clientSends("GET /graphql HTTP/1.1\r\nHost: gw\r\nAuthorization: Bearer tok\r\nx-api-key: k1\r\n\r\n")
	if h.pol.last.APIKey != "tok" {
		t.Fatalf("api key = %q, want bearer token", h.pol.last.APIKey)
	}
}

func TestSession_DeniedRequestsGetGatewayResponses(t *testing.T) {
	cases := []struct {
		name   string
		d      policy.PolicyDecision
		prefix string
		extra  []string
	}{
		{"missing key", policy.PolicyDecision{Reason: policy.ReasonMissingHeader}, "HTTP/1.1 401 ", nil},
		{"invalid key", policy.PolicyDecision{Reason: policy.ReasonInvalidKey}, "HTTP/1.1 401 ", nil},
		{"no route", policy.PolicyDecision{Reason: policy.ReasonRouteNotFound}, "HTTP/1.1 404 ", nil},
		{"internal", policy.PolicyDecision{Reason: policy.ReasonInternalError}, "HTTP/1.1 500 ", nil},
		{"rate limited", policy.PolicyDecision{
			Reason: policy.ReasonRateLimited, Plan: "free", Reset: time.Unix(1800000060, 0), RetryAfter: 7 * time.Second,
		}, "HTTP/1.1 429 ", []string{"X-RateLimit-Remaining: 0\r\n", "X-RateLimit-Reset: 1800000060\r\n", "Retry-After: 7\r\n"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.pol.decision = tc.d
			h.clientSends(getReq)
			h.flush()
			got := h.clientGot()
			if reported := h.take(fxUnauthorized); reported != (tc.prefix == "HTTP/1.1 401 ") {
				t.Fatalf("fxUnauthorized = %v for %q", reported, tc.prefix)
			}
			if !strings.HasPrefix(got, tc.prefix) || !strings.Contains(got, "Content-Length: 0\r\n") {
				t.Fatalf("got %q", got)
			}
			for _, e := range tc.extra {
				if !strings.Contains(got, e) {
					t.Fatalf("response %q lacks %q", got, e)
				}
			}
			if strings.Contains(got, "Connection: close") || h.s.st != stHead || h.fx != 0 {
				t.Fatalf("denial should keep the connection open (state %d, fx %b)", h.s.st, h.fx)
			}
			// The connection is still usable.
			h.pol.decision = allowed
			if got := h.roundTrip(getReq, okResp, false); !strings.HasSuffix(got, "hello") {
				t.Fatalf("follow-up request got %q", got)
			}
		})
	}
}

func TestSession_L1MissResolvesOffLoop(t *testing.T) {
	h := newHarness(t)
	h.pol.l1Hit = false
	h.clientSends(getReq)
	if !h.take(fxResolve) || h.s.st != stPolicy {
		t.Fatalf("want fxResolve in stPolicy, got fx %b state %d", h.fx, h.s.st)
	}
	ec := h.s.evalCtx
	// The copied context must not alias the client buffer.
	for i := range h.s.cin {
		h.s.cin[i] = 'X'
	}
	if ec.APIKey != "k1" || ec.Path != "/graphql" || ec.Method != "GET" {
		t.Fatalf("evalCtx aliases the buffer: %+v", ec)
	}
	if h.s.wantClientRead() {
		t.Fatal("client reads must pause while the policy is resolved")
	}
	h.fx |= h.s.policyResolved(h.pol.Evaluate(context.Background(), ec), h.now)
	if !h.take(fxConnect) || h.s.st != stConnect {
		t.Fatalf("want fxConnect after resolve, got fx %b state %d", h.fx, h.s.st)
	}
	// A late duplicate result is ignored.
	if fx := h.s.policyResolved(allowed, h.now); fx != 0 {
		t.Fatalf("stale policy result produced fx %b", fx)
	}
}

func TestSession_OffLoop401IsReported(t *testing.T) {
	h := newHarness(t)
	h.pol.l1Hit = false
	h.clientSends(getReq)
	if !h.take(fxResolve) {
		t.Fatalf("want fxResolve, got fx %b", h.fx)
	}
	if fx := h.s.policyResolved(policy.PolicyDecision{Reason: policy.ReasonInvalidKey}, h.now); fx != fxUnauthorized {
		t.Fatalf("off-loop 401 gave fx %b, want fxUnauthorized", fx)
	}
}

func TestSession_OverloadSlots(t *testing.T) {
	limited := func(t *testing.T, lim *overload.Limiter) *harness {
		h := newHarness(t)
		h.s.cfg.gate.limiter = lim
		return h
	}
	t.Run("past the limit is a 503 that never reaches the policy", func(t *testing.T) {
		lim := overload.New(overload.Config{Max: 1, Min: 1, Tolerance: 2})
		busy, shed := limited(t, lim), limited(t, lim)
		busy.clientSends(getReq)
		shed.clientSends(getReq)
		shed.flush()
		got := shed.clientGot()
		if !strings.HasPrefix(got, "HTTP/1.1 503 ") || !strings.Contains(got, "Retry-After: 1\r\n") || shed.pol.tries != 0 {
			t.Fatalf("got %q after %d policy calls", got, shed.pol.tries)
		}
		if shed.s.st != stHead || shed.fx != 0 {
			t.Fatalf("a shed request should keep the connection (state %d, fx %b)", shed.s.st, shed.fx)
		}
		busy.connect(false)
		busy.flush()
		busy.upstreamSends(okResp)
		if lim.Inflight() != 0 {
			t.Fatalf("inflight %d after the response", lim.Inflight())
		}
	})
	t.Run("a policy denial gives the slot back", func(t *testing.T) {
		lim := overload.New(overload.Config{Max: 1, Min: 1, Tolerance: 2})
		h := limited(t, lim)
		h.pol.decision = policy.PolicyDecision{Reason: policy.ReasonInvalidKey}
		h.clientSends(getReq)
		if lim.Inflight() != 0 {
			t.Fatalf("inflight %d after a 401", lim.Inflight())
		}
	})
	t.Run("closing mid-request gives the slot back once", func(t *testing.T) {
		lim := overload.New(overload.Config{Max: 1, Min: 1, Tolerance: 2})
		h := limited(t, lim)
		h.clientSends(getReq)
		h.connect(false)
		h.s.abandon()
		h.s.abandon()
		if lim.Inflight() != 0 {
			t.Fatalf("inflight %d after abandon", lim.Inflight())
		}
	})
	t.Run("an upstream timeout counts as a failure", func(t *testing.T) {
		lim := overload.New(overload.Config{Max: 4, Min: 1, Tolerance: 2})
		h := limited(t, lim)
		h.clientSends(getReq)
		h.connect(false)
		h.flush()
		h.advance(3 * time.Second)
		h.fx |= h.s.tick(h.now)
		h.flush()
		if got := h.clientGot(); !strings.HasPrefix(got, "HTTP/1.1 504 ") {
			t.Fatalf("got %q", got)
		}
		lim.Tick()
		if lim.Limit() != 1 || lim.Inflight() != 0 {
			t.Fatalf("limit %d inflight %d, want a backoff to 1 and the slot back", lim.Limit(), lim.Inflight())
		}
	})
	t.Run("time to the response head is sampled", func(t *testing.T) {
		lim := overload.New(overload.Config{Max: 4, Min: 2, Tolerance: 2})
		h := limited(t, lim)
		for i := 0; i < 8; i++ {
			h.clientSends(getReq)
			h.connect(i > 0)
			h.flush()
			h.advance(50 * time.Millisecond)
			h.upstreamSends(okResp)
			h.clientGot()
			h.take(fxRelease)
		}
		lim.Tick() // 50ms against the 5ms minimum baseline: congested
		if lim.Limit() != 2 {
			t.Fatalf("limit %d, want the floor after slow responses", lim.Limit())
		}
	})
}

func overheadSamples(t *testing.T) (uint64, float64) {
	var m dto.Metric
	if err := telemetry.GatewayOverhead.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetHistogram().GetSampleCount(), m.GetHistogram().GetSampleSum()
}

func TestSession_GatewayOverhead(t *testing.T) {
	expect := func(t *testing.T, before uint64, beforeSum float64, n uint64, d time.Duration) {
		t.Helper()
		count, sum := overheadSamples(t)
		if count-before != n || math.Abs(sum-beforeSum-d.Seconds()) > 1e-9 {
			t.Fatalf("observed %d samples summing %.9fs, want %d summing %v", count-before, sum-beforeSum, n, d)
		}
	}
	t.Run("proxied: upstream time is left out", func(t *testing.T) {
		h := newHarness(t)
		requests := testutil.ToFloat64(telemetry.Requests)
		n, sum := overheadSamples(t)
		h.clientSends(getReq)
		h.connect(false)
		h.advance(30 * time.Microsecond) // policy, connect, first write
		h.flush()
		h.advance(5 * time.Millisecond) // the upstream works
		buf := h.s.upstreamReadBuf()
		h.fx |= h.s.upstreamRead(copy(buf, okResp), h.now)
		h.advance(20 * time.Microsecond) // until the response reaches the client socket
		h.flush()
		expect(t, n, sum, 1, 50*time.Microsecond)
		if got := testutil.ToFloat64(telemetry.Requests) - requests; got != 1 {
			t.Fatalf("requests_total +%v, want +1", got)
		}
	})
	t.Run("answered by the gateway: head to first write", func(t *testing.T) {
		h := newHarness(t)
		h.pol.decision = policy.PolicyDecision{Reason: policy.ReasonInvalidKey}
		n, sum := overheadSamples(t)
		h.clientSends(getReq)
		h.advance(15 * time.Microsecond)
		h.flush()
		expect(t, n, sum, 1, 15*time.Microsecond)
	})
	t.Run("upstream failures are not overhead", func(t *testing.T) {
		h := newHarness(t)
		n, sum := overheadSamples(t)
		h.clientSends(getReq)
		h.connect(false)
		h.flush()
		h.advance(3 * time.Second)
		h.fx |= h.s.tick(h.now)
		h.flush()
		expect(t, n, sum, 0, 0)
	})
}

func TestSession_StreamsRequestBodies(t *testing.T) {
	for _, size := range []int{0, 5, clientBufSize - 200, 3*clientBufSize + 17, maxRequestBody} {
		t.Run(strings.Repeat("b", 0)+itoa(size), func(t *testing.T) {
			h := newHarness(t)
			body := strings.Repeat("z", size)
			head := "POST /graphql HTTP/1.1\r\nHost: gw\r\nx-api-key: k1\r\nContent-Length: " + itoa(size) + "\r\n\r\n"
			h.clientSends(head)
			h.connect(false)
			for sent := 0; sent < len(body); {
				h.flush()
				buf := h.s.clientReadBuf()
				if !h.s.wantClientRead() {
					t.Fatalf("client reads blocked at %d/%d", sent, size)
				}
				n := copy(buf, body[sent:])
				sent += n
				h.fx |= h.s.clientRead(n, h.now)
			}
			h.flush()
			if got := h.upstreamGot(); got != head+body {
				t.Fatalf("upstream got %d bytes, want %d", len(got), len(head)+size)
			}
			h.upstreamSends(okResp)
			if !strings.HasSuffix(h.clientGot(), "hello") || h.s.st != stHead {
				t.Fatalf("response not delivered (state %d)", h.s.st)
			}
		})
	}
}

func TestSession_BackpressurePausesTheOtherSide(t *testing.T) {
	h := newHarness(t)
	h.clientSends("POST /graphql HTTP/1.1\r\nHost: gw\r\nx-api-key: k1\r\nContent-Length: 10\r\n\r\n12345")
	h.connect(false)
	if h.s.wantClientRead() {
		t.Fatal("client reads must pause while request bytes wait to go upstream")
	}
	h.flush()
	if !h.s.wantClientRead() {
		t.Fatal("client reads must resume once the upstream took the bytes")
	}
	h.clientSends("67890")
	h.flush()

	h.fx |= h.s.upstreamRead(copy(h.s.upstreamReadBuf(), "HTTP/1.1 200 OK\r\nContent-Length: 3\r\n\r\nab"), h.now)
	if h.s.wantUpstreamRead() {
		t.Fatal("upstream reads must pause while the client has bytes pending")
	}
	h.flush()
	if !h.s.wantUpstreamRead() {
		t.Fatal("upstream reads must resume once the client took the bytes")
	}
}

func TestSession_ProtocolErrorsCloseTheConnection(t *testing.T) {
	cases := []struct {
		name string
		req  string
		code string
	}{
		{"chunked request", "POST /graphql HTTP/1.1\r\nHost: gw\r\nTransfer-Encoding: chunked\r\n\r\n", "501"},
		{"body too large", "POST /graphql HTTP/1.1\r\nHost: gw\r\nContent-Length: " + itoa(maxRequestBody+1) + "\r\n\r\n", "413"},
		{"head too large", "GET / HTTP/1.1\r\nHost: gw\r\nX-Big: " + strings.Repeat("a", maxHeadSize) + "\r\n\r\n", "431"},
		{"no host", "GET / HTTP/1.1\r\n\r\n", "400"},
		{"garbage", "\x00\x01\x02 nonsense\r\n\r\n", "400"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			data := tc.req
			for len(data) > 0 && h.s.wantClientRead() {
				n := copy(h.s.clientReadBuf(), data)
				data = data[n:]
				h.fx |= h.s.clientRead(n, h.now)
			}
			h.flush()
			got := h.clientGot()
			if !strings.HasPrefix(got, "HTTP/1.1 "+tc.code+" ") || !strings.Contains(got, "Connection: close\r\n") {
				t.Fatalf("got %q, want %s with Connection: close", got, tc.code)
			}
			if !h.take(fxClose) {
				t.Fatal("connection should close after the error response")
			}
			if h.pol.tries != 0 {
				t.Fatal("policy must not run for malformed requests")
			}
		})
	}
}

func TestSession_ChunkedResponsePassesThroughUntouched(t *testing.T) {
	body := "5\r\nhello\r\n6;ext=1\r\n world\r\n0\r\nTrailer: x\r\n\r\n"
	resp := "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n" + body
	for split := 1; split < len(resp); split += 7 {
		h := newHarness(t)
		h.clientSends(getReq)
		h.connect(false)
		h.flush()
		h.upstreamSends(resp[:split])
		h.upstreamSends(resp[split:])
		got := h.clientGot()
		if !strings.HasSuffix(got, "\r\n\r\n"+body) {
			t.Fatalf("split %d: client got %q", split, got)
		}
		if !h.take(fxRelease) || !h.s.upReusable {
			t.Fatalf("split %d: upstream not released for reuse", split)
		}
	}
}

func TestSession_ResponseFraming(t *testing.T) {
	t.Run("204 has no body", func(t *testing.T) {
		h := newHarness(t)
		got := h.roundTrip(getReq, "HTTP/1.1 204 No Content\r\n\r\n", false)
		if !strings.HasPrefix(got, "HTTP/1.1 204") || !h.take(fxRelease) {
			t.Fatalf("got %q", got)
		}
	})
	t.Run("oversized response is a 502", func(t *testing.T) {
		h := newHarness(t)
		got := h.roundTrip(getReq, "HTTP/1.1 200 OK\r\nContent-Length: "+itoa(maxResponseBody+1)+"\r\n\r\n", false)
		if !strings.HasPrefix(got, "HTTP/1.1 502 ") || !h.take(fxRelease) || h.s.upReusable {
			t.Fatalf("got %q", got)
		}
	})
	t.Run("read until close", func(t *testing.T) {
		h := newHarness(t)
		h.clientSends(getReq)
		h.connect(false)
		h.flush()
		h.upstreamSends("HTTP/1.1 200 OK\r\n\r\npart1")
		h.upstreamSends("part2")
		h.fx |= h.s.upstreamEOF(h.now)
		h.flush()
		got := h.clientGot()
		if !strings.HasSuffix(got, "part1part2") || !h.take(fxRelease) || h.s.upReusable || !h.take(fxClose) {
			t.Fatalf("got %q fx %b", got, h.fx)
		}
	})
	t.Run("bytes after the response make the upstream unusable", func(t *testing.T) {
		h := newHarness(t)
		h.roundTrip(getReq, okResp+"junk", false)
		if !h.take(fxRelease) || h.s.upReusable {
			t.Fatal("upstream with trailing bytes must not be pooled")
		}
	})
	t.Run("upstream Connection: close is honoured", func(t *testing.T) {
		h := newHarness(t)
		h.roundTrip(getReq, "HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Length: 1\r\n\r\nx", false)
		if !h.take(fxRelease) || h.s.upReusable {
			t.Fatal("upstream that asked to close must not be pooled")
		}
	})
	t.Run("malformed chunked body", func(t *testing.T) {
		h := newHarness(t)
		h.clientSends(getReq)
		h.connect(false)
		h.flush()
		h.fx |= h.s.upstreamRead(copy(h.s.upstreamReadBuf(), "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\nzz\r\n"), h.now)
		if !h.take(fxClose) {
			t.Fatal("a broken body after the head was sent must close the client")
		}
	})
}

func TestSession_UpstreamFailures(t *testing.T) {
	t.Run("connect failure is a 502", func(t *testing.T) {
		h := newHarness(t)
		h.clientSends(getReq)
		h.take(fxConnect)
		h.fx |= h.s.upstreamFailed(h.now)
		h.flush()
		if got := h.clientGot(); !strings.HasPrefix(got, "HTTP/1.1 502 ") || h.s.st != stHead {
			t.Fatalf("got %q state %d", got, h.s.st)
		}
	})
	t.Run("stale pooled connection is retried once", func(t *testing.T) {
		h := newHarness(t)
		h.clientSends(getReq)
		h.connect(true)
		h.flush()
		h.upstreamGot()
		h.fx |= h.s.upstreamEOF(h.now)
		if !h.take(fxRelease) || !h.s.freshUpstream || h.s.st != stConnect {
			t.Fatalf("want a retry on a fresh connection, fx %b", h.fx)
		}
		h.connect(false)
		h.flush()
		if up := h.upstreamGot(); up != getReq {
			t.Fatalf("retry sent %q", up)
		}
		h.fx |= h.s.upstreamEOF(h.now) // fresh connection fails too: give up
		h.flush()
		if got := h.clientGot(); !strings.HasPrefix(got, "HTTP/1.1 502 ") {
			t.Fatalf("got %q", got)
		}
	})
	t.Run("retry whose dial fails is a 502, not another retry", func(t *testing.T) {
		h := newHarness(t)
		h.clientSends(getReq)
		h.connect(true)
		h.flush()
		h.fx |= h.s.upstreamEOF(h.now)
		h.take(fxRelease)
		h.take(fxConnect)
		h.fx |= h.s.upstreamFailed(h.now) // dial fails before upstreamConnected
		h.flush()
		if h.take(fxConnect) || !strings.HasPrefix(h.clientGot(), "HTTP/1.1 502 ") {
			t.Fatalf("fx %b, want one 502", h.fx)
		}
	})
	t.Run("next request's dial failure is not treated as stale", func(t *testing.T) {
		h := newHarness(t)
		h.clientSends(getReq)
		h.connect(true)
		h.flush()
		h.upstreamSends(okResp)
		h.take(fxRelease)
		h.clientGot()
		h.clientSends(getReq)
		h.take(fxConnect)
		h.fx |= h.s.upstreamFailed(h.now)
		h.flush()
		if h.take(fxConnect) || !strings.HasPrefix(h.clientGot(), "HTTP/1.1 502 ") {
			t.Fatalf("fx %b state %d, want a 502 without retry", h.fx, h.s.st)
		}
	})
	t.Run("failure mid-response closes the client", func(t *testing.T) {
		h := newHarness(t)
		h.clientSends(getReq)
		h.connect(false)
		h.flush()
		h.upstreamSends("HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\npartial")
		h.fx |= h.s.upstreamEOF(h.now)
		if !h.take(fxRelease) || !h.take(fxClose) {
			t.Fatalf("fx %b, want release and close", h.fx)
		}
	})
}

func TestSession_Deadlines(t *testing.T) {
	t.Run("slow upstream is a 504", func(t *testing.T) {
		h := newHarness(t)
		h.clientSends(getReq)
		h.connect(false)
		h.flush()
		h.advance(testTimeouts.upstream - time.Millisecond)
		if fx := h.s.tick(h.now); fx != 0 {
			t.Fatalf("fired early: fx %b", fx)
		}
		h.advance(2 * time.Millisecond)
		h.fx |= h.s.tick(h.now)
		h.flush()
		if got := h.clientGot(); !strings.HasPrefix(got, "HTTP/1.1 504 ") || !h.take(fxRelease) || h.s.upReusable {
			t.Fatalf("got %q", got)
		}
	})
	t.Run("connect timeout is a 504", func(t *testing.T) {
		h := newHarness(t)
		h.clientSends(getReq)
		h.take(fxConnect)
		h.advance(testTimeouts.upstream + time.Millisecond)
		h.fx |= h.s.tick(h.now)
		h.flush()
		if got := h.clientGot(); !strings.HasPrefix(got, "HTTP/1.1 504 ") {
			t.Fatalf("got %q", got)
		}
	})
	t.Run("idle keep-alive closes", func(t *testing.T) {
		h := newHarness(t)
		h.advance(testTimeouts.idle + time.Millisecond)
		if h.s.tick(h.now)&fxClose == 0 {
			t.Fatal("idle connection not closed")
		}
	})
	t.Run("slow head closes", func(t *testing.T) {
		h := newHarness(t)
		h.clientSends("GET / HTTP/1.1\r\n")
		h.advance(testTimeouts.head + time.Millisecond)
		if h.s.tick(h.now)&fxClose == 0 {
			t.Fatal("slow head not closed")
		}
	})
	t.Run("client that stops reading closes", func(t *testing.T) {
		h := newHarness(t)
		h.clientSends(getReq)
		h.connect(false)
		h.flush()
		h.fx |= h.s.upstreamRead(copy(h.s.upstreamReadBuf(), okResp), h.now) // nobody drains the client side
		h.advance(testTimeouts.write + time.Millisecond)
		if h.s.tick(h.now)&fxClose == 0 {
			t.Fatal("stalled client not closed")
		}
	})
}

func TestSession_ConnectionCloseAndDrain(t *testing.T) {
	t.Run("client asks to close", func(t *testing.T) {
		h := newHarness(t)
		got := h.roundTrip("GET /graphql HTTP/1.1\r\nHost: gw\r\nConnection: close\r\nx-api-key: k1\r\n\r\n", okResp, false)
		if !strings.Contains(got, "Connection: close\r\n") || !h.take(fxClose) {
			t.Fatalf("got %q fx %b", got, h.fx)
		}
	})
	t.Run("idle session closes at once", func(t *testing.T) {
		h := newHarness(t)
		if h.s.drain()&fxClose == 0 {
			t.Fatal("idle session should close on drain")
		}
	})
	t.Run("in-flight request finishes with Connection: close", func(t *testing.T) {
		h := newHarness(t)
		h.clientSends(getReq)
		h.connect(false)
		h.flush()
		if fx := h.s.drain(); fx != 0 {
			t.Fatalf("drain closed an in-flight request: fx %b", fx)
		}
		h.upstreamSends(okResp)
		got := h.clientGot()
		if !strings.Contains(got, "Connection: close\r\n") || !strings.HasSuffix(got, "hello") || !h.take(fxClose) {
			t.Fatalf("got %q fx %b", got, h.fx)
		}
	})
}

func TestSession_PipelinedRequestWaitsForFlush(t *testing.T) {
	h := newHarness(t)
	h.clientSends(getReq + getReq)
	h.connect(false)
	h.flush()
	if up := h.upstreamGot(); up != getReq {
		t.Fatalf("only the first request may go up, got %q", up)
	}
	h.upstreamSends(okResp)
	h.take(fxRelease)
	if !h.take(fxConnect) {
		t.Fatal("second request should be admitted once the first response is flushed")
	}
	h.fx |= fxConnect
	h.connect(true)
	h.flush()
	if up := h.upstreamGot(); up != getReq {
		t.Fatalf("second request sent %q", up)
	}
}

func TestSession_ClientGoneMidRequest(t *testing.T) {
	h := newHarness(t)
	h.clientSends(getReq)
	h.connect(false)
	h.fx |= h.s.clientEOF()
	if !h.take(fxRelease) || !h.take(fxClose) || h.s.upReusable {
		t.Fatalf("fx %b, want the upstream dropped and the client closed", h.fx)
	}
}

func TestSession_ChaosUsesHeapBuffers(t *testing.T) {
	h := newHarness(t)
	pooledOut := &h.s.cout[:1][0]
	h.clientSends("GET /graphql HTTP/1.1\r\nHost: gw\r\nx-api-key: k1\r\n" + ChaosHeader + ": true\r\n\r\n")
	if !h.s.chaos || &h.s.cout[:1][0] == pooledOut {
		t.Fatal("chaos request should switch to fresh buffers")
	}
	h.connect(false)
	h.flush()
	h.upstreamSends(okResp)
	h.clientGot()
	h.roundTrip(getReq, okResp, true)
	if h.s.chaos || &h.s.cout[:1][0] != pooledOut {
		t.Fatal("pooled buffers must come back for the next request")
	}
}

func TestSession_ResetBumpsGeneration(t *testing.T) {
	h := newHarness(t)
	gen := h.s.gen
	h.clientSends(getReq)
	h.s.reset(h.now)
	if h.s.gen != gen+1 || h.s.st != stHead || len(h.s.cin) != 0 || cap(h.s.cin) != clientBufSize {
		t.Fatalf("reset left state behind: %+v", h.s.st)
	}
}

func TestSession_RoundTripZeroAlloc(t *testing.T) {
	if raceEnabled {
		t.Skip("alloc counts are unreliable under -race")
	}
	h := newHarness(t)
	h.roundTrip(getReq, okResp, false) // warm up the parser
	h.take(fxRelease)
	req := []byte(getReq)
	resp := []byte(okResp)
	allocs := testing.AllocsPerRun(1000, func() {
		s := h.s
		s.clientRead(copy(s.clientReadBuf(), req), h.now)
		s.upstreamConnected(true, h.now)
		s.upstreamWrote(len(s.upstreamPending()), h.now)
		s.upstreamRead(copy(s.upstreamReadBuf(), resp), h.now)
		s.clientWrote(len(s.clientPending()), h.now)
	})
	if allocs != 0 {
		t.Fatalf("request round trip allocated %.1f times, want 0", allocs)
	}
}

func itoa(n int) string {
	var b [20]byte
	i := len(b)
	if n == 0 {
		return "0"
	}
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
