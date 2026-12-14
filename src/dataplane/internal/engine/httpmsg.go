package engine

import (
	"bufio"
	"bytes"
	"io"
	"strconv"
	"time"
	"unsafe"

	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/policy"
	"github.com/valyala/fasthttp"
)

const (
	maxHeadSize     = 8 << 10
	maxRequestBody  = 1 << 20
	maxResponseBody = 8 << 20

	// ChaosHeader makes one request use freshly allocated buffers instead of pooled ones.
	ChaosHeader = "X-MeterGate-Chaos-Disable-Zero-Alloc"
)

var crlfcrlf = []byte("\r\n\r\n")

// headLen returns the length of the HTTP head in b including the blank line, or -1 if incomplete.
func headLen(b []byte) int {
	if i := bytes.Index(b, crlfcrlf); i >= 0 {
		return i + 4
	}
	return -1
}

type sliceReader struct{ b []byte }

func (r *sliceReader) Read(p []byte) (int, error) {
	if len(r.b) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.b)
	r.b = r.b[n:]
	return n, nil
}

// headParser parses complete heads with fasthttp's header parser (no server or client).
// One per session; it does not allocate once warm.
type headParser struct {
	req  fasthttp.RequestHeader
	resp fasthttp.ResponseHeader
	src  sliceReader
	br   *bufio.Reader
}

func newHeadParser() *headParser {
	return &headParser{br: bufio.NewReaderSize(nil, maxHeadSize+64)}
}

func (p *headParser) parseRequest(head []byte) error {
	p.src.b = head
	p.br.Reset(&p.src)
	p.req.Reset()
	return p.req.Read(p.br)
}

func (p *headParser) parseResponse(head []byte) error {
	p.src.b = head
	p.br.Reset(&p.src)
	p.resp.Reset()
	return p.resp.Read(p.br)
}

// b2s views b as a string without copying. Only valid while b is unchanged.
func b2s(b []byte) string {
	return unsafe.String(unsafe.SliceData(b), len(b))
}

// requestPath is the URI without its query string.
func requestPath(uri []byte) []byte {
	if i := bytes.IndexByte(uri, '?'); i >= 0 {
		return uri[:i]
	}
	return uri
}

var bearerPrefix = []byte("Bearer ")

// apiKey reads "Authorization: Bearer <key>", falling back to the configured key header.
func apiKey(h *fasthttp.RequestHeader, keyHeader string) []byte {
	if auth := h.Peek("Authorization"); bytes.HasPrefix(auth, bearerPrefix) {
		return auth[len(bearerPrefix):]
	}
	return h.Peek(keyHeader)
}

func isChaos(h *fasthttp.RequestHeader) bool {
	return string(h.Peek(ChaosHeader)) == "true"
}

func statusLine(code int) string {
	switch code {
	case 400:
		return "HTTP/1.1 400 Bad Request\r\n"
	case 401:
		return "HTTP/1.1 401 Unauthorized\r\n"
	case 404:
		return "HTTP/1.1 404 Not Found\r\n"
	case 413:
		return "HTTP/1.1 413 Content Too Large\r\n"
	case 429:
		return "HTTP/1.1 429 Too Many Requests\r\n"
	case 431:
		return "HTTP/1.1 431 Request Header Fields Too Large\r\n"
	case 501:
		return "HTTP/1.1 501 Not Implemented\r\n"
	case 502:
		return "HTTP/1.1 502 Bad Gateway\r\n"
	case 503:
		return "HTTP/1.1 503 Service Unavailable\r\n"
	case 504:
		return "HTTP/1.1 504 Gateway Timeout\r\n"
	default:
		return "HTTP/1.1 500 Internal Server Error\r\n"
	}
}

func statusFor(reason string) int {
	switch reason {
	case policy.ReasonMissingHeader, policy.ReasonInvalidKey:
		return 401
	case policy.ReasonRateLimited:
		return 429
	case policy.ReasonRouteNotFound:
		return 404
	default:
		return 500
	}
}

// appendResponse appends a body-less gateway response.
func appendResponse(dst []byte, code int, d *policy.PolicyDecision, retryAfter time.Duration, closeConn bool) []byte {
	dst = append(dst, statusLine(code)...)
	dst = append(dst, "Content-Length: 0\r\n"...)
	if d != nil {
		dst = appendRateLimitHeaders(dst, d)
	}
	if retryAfter > 0 {
		dst = append(dst, "Retry-After: "...)
		dst = strconv.AppendInt(dst, int64(retryAfter/time.Second), 10)
		dst = append(dst, "\r\n"...)
	}
	if closeConn {
		dst = append(dst, "Connection: close\r\n"...)
	}
	return append(dst, "\r\n"...)
}

func appendRateLimitHeaders(dst []byte, d *policy.PolicyDecision) []byte {
	if d.Plan == "" || d.Reset.IsZero() {
		return dst
	}
	dst = append(dst, "X-RateLimit-Remaining: "...)
	dst = strconv.AppendInt(dst, int64(d.Remaining), 10)
	dst = append(dst, "\r\nX-RateLimit-Reset: "...)
	dst = strconv.AppendInt(dst, d.Reset.Unix(), 10)
	return append(dst, "\r\n"...)
}

// appendResponseHead copies an upstream response head, adding gateway headers before the blank line.
func appendResponseHead(dst, head []byte, d *policy.PolicyDecision, addClose bool) []byte {
	dst = append(dst, head[:len(head)-2]...)
	dst = appendRateLimitHeaders(dst, d)
	if addClose {
		dst = append(dst, "Connection: close\r\n"...)
	}
	return append(dst, "\r\n"...)
}
