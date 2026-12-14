package engine

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/policy"
)

func TestHeadLen(t *testing.T) {
	cases := map[string]int{
		"GET / HTTP/1.1\r\nHost: a\r\n\r\n":     27,
		"GET / HTTP/1.1\r\nHost: a\r\n\r\nbody": 27,
		"GET / HTTP/1.1\r\nHost: a\r\n":         -1,
		"":                                      -1,
	}
	for in, want := range cases {
		if got := headLen([]byte(in)); got != want {
			t.Errorf("headLen(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestRequestPath(t *testing.T) {
	cases := map[string]string{"/a/b?x=1&y": "/a/b", "/a": "/a", "/?": "/", "": ""}
	for in, want := range cases {
		if got := string(requestPath([]byte(in))); got != want {
			t.Errorf("requestPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseRequestFields(t *testing.T) {
	p := newHeadParser()
	head := "POST /graphql?q=1 HTTP/1.1\r\nHost: gw\r\nX-Api-Key: k1\r\nContent-Length: 12\r\n" + ChaosHeader + ": true\r\n\r\n"
	if err := p.parseRequest([]byte(head)); err != nil {
		t.Fatal(err)
	}
	g := &gate{keyHeader: "x-api-key"}
	ec := g.evalContext(&p.req)
	if ec.Method != "POST" || ec.Path != "/graphql" || ec.APIKey != "k1" {
		t.Fatalf("evalContext = %+v", ec)
	}
	if p.req.ContentLength() != 12 || !isChaos(&p.req) || p.req.ConnectionClose() {
		t.Fatal("content length, chaos or connection flags misparsed")
	}

	if err := p.parseRequest([]byte("GET / HTTP/1.1\r\nHost: gw\r\n" + ChaosHeader + ": false\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	if isChaos(&p.req) {
		t.Fatal("only the value true enables chaos")
	}
}

func TestStatusFor(t *testing.T) {
	cases := map[string]int{
		policy.ReasonMissingHeader: 401, policy.ReasonInvalidKey: 401, policy.ReasonRateLimited: 429,
		policy.ReasonRouteNotFound: 404, policy.ReasonInternalError: 500, "": 500,
	}
	for reason, want := range cases {
		if got := statusFor(reason); got != want {
			t.Errorf("statusFor(%q) = %d, want %d", reason, got, want)
		}
	}
}

// Every gateway response must parse as a valid, body-less HTTP/1.1 response.
func TestAppendResponseIsValidHTTP(t *testing.T) {
	d := &policy.PolicyDecision{Plan: "free", Remaining: 3, Reset: time.Unix(1800000000, 0)}
	for _, code := range []int{400, 401, 404, 413, 429, 431, 500, 501, 502, 503, 504} {
		for _, closeConn := range []bool{false, true} {
			raw := appendResponse(nil, code, d, 2*time.Second, closeConn)
			p := newHeadParser()
			if err := p.parseResponse(raw); err != nil {
				t.Fatalf("%d: %v\n%s", code, err, raw)
			}
			if p.resp.StatusCode() != code || p.resp.ContentLength() != 0 || p.resp.ConnectionClose() != closeConn {
				t.Fatalf("%d close=%v: parsed status %d cl %d close %v", code, closeConn, p.resp.StatusCode(), p.resp.ContentLength(), p.resp.ConnectionClose())
			}
			if string(p.resp.Peek("Retry-After")) != "2" || string(p.resp.Peek("X-RateLimit-Remaining")) != "3" {
				t.Fatalf("%d: missing gateway headers in %q", code, raw)
			}
		}
	}
	if got := string(appendResponse(nil, 401, nil, 0, false)); got != "HTTP/1.1 401 Unauthorized\r\nContent-Length: 0\r\n\r\n" {
		t.Fatalf("plain 401 = %q", got)
	}
}

func TestAppendResponseHead(t *testing.T) {
	head := []byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n")
	d := &policy.PolicyDecision{Plan: "p", Remaining: 9, Reset: time.Unix(1800000000, 0)}
	got := string(appendResponseHead(nil, head, d, true))
	want := "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nX-RateLimit-Remaining: 9\r\nX-RateLimit-Reset: 1800000000\r\nConnection: close\r\n\r\n"
	if got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	if got := appendResponseHead(nil, head, &policy.PolicyDecision{}, false); !bytes.Equal(got, head) {
		t.Fatalf("head without gateway headers changed: %q", got)
	}
}

func TestParserZeroAlloc(t *testing.T) {
	if raceEnabled {
		t.Skip("alloc counts are unreliable under -race")
	}
	p := newHeadParser()
	req := []byte("POST /graphql?x=1 HTTP/1.1\r\nHost: localhost:8080\r\nx-api-key: mg_bench_local_plaintext_key\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n")
	resp := []byte("HTTP/1.1 200 OK\r\nContent-Length: 313\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n")
	g := &gate{keyHeader: "x-api-key"}
	out := make([]byte, 0, 1024)
	d := &policy.PolicyDecision{Plan: "bench", Remaining: 99, Reset: time.Unix(1800000000, 0)}
	allocs := testing.AllocsPerRun(1000, func() {
		_ = p.parseRequest(req)
		_ = g.evalContext(&p.req)
		_ = isChaos(&p.req)
		_ = p.parseResponse(resp)
		out = appendResponseHead(out[:0], resp, d, false)
		out = appendResponse(out[:0], 429, d, time.Second, false)
	})
	if allocs != 0 {
		t.Fatalf("parse + respond allocated %.1f times, want 0", allocs)
	}
}

func BenchmarkSessionRoundTrip(b *testing.B) {
	h := newHarness(&testing.T{})
	req, resp := []byte(getReq), []byte(okResp)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		s := h.s
		s.clientRead(copy(s.clientReadBuf(), req), h.now)
		s.upstreamConnected(true, h.now)
		s.upstreamWrote(len(s.upstreamPending()), h.now)
		s.upstreamRead(copy(s.upstreamReadBuf(), resp), h.now)
		s.clientWrote(len(s.clientPending()), h.now)
	}
}

func FuzzRequestHead(f *testing.F) {
	f.Add([]byte(getReq))
	f.Add([]byte("POST /x HTTP/1.1\r\nHost: a\r\nContent-Length: 3\r\n\r\nabc"))
	f.Add([]byte("GET / HTTP/1.0\r\n\r\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		h := newHarness(t)
		for len(data) > 0 && h.s.wantClientRead() {
			n := copy(h.s.clientReadBuf(), data)
			data = data[n:]
			h.fx |= h.s.clientRead(n, h.now)
		}
		// Whatever came in, the session is in a consistent state and its output is valid HTTP.
		if out := h.s.clientPending(); len(out) > 0 && !bytes.HasPrefix(out, []byte("HTTP/1.1 ")) {
			t.Fatalf("invalid output %q", out)
		}
		if h.s.st == stProxy {
			t.Fatal("no upstream was attached")
		}
	})
}

func FuzzResponseHead(f *testing.F) {
	f.Add([]byte(okResp))
	f.Add([]byte("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n"))
	f.Add([]byte("HTTP/1.1 204 No Content\r\n\r\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		h := newHarness(t)
		h.clientSends(getReq)
		h.connect(false)
		h.flush()
		for len(data) > 0 && h.s.wantUpstreamRead() {
			n := copy(h.s.upstreamReadBuf(), data)
			data = data[n:]
			h.fx |= h.s.upstreamRead(n, h.now)
			h.flush()
		}
		if got := h.toClient.String(); got != "" && !strings.HasPrefix(got, "HTTP/") {
			t.Fatalf("client got %q", got)
		}
	})
}
