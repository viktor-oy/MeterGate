package engine

import (
	"time"

	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/policy"
	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/telemetry"
)

// A session is one client connection plus, while a request is in flight, one upstream connection.
// It owns the buffers and the HTTP state but does no I/O: an engine (epoll, kqueue, io_uring) reads
// into the buffers it exposes, writes what it has pending, and acts on the effects it returns.

type state uint8

const (
	stHead    state = iota // waiting for a complete request head
	stPolicy               // key not in L1: waiting for Evaluate off the loop
	stConnect              // waiting for an upstream connection
	stProxy                // request going up, response coming down
	stClosing              // flush what is pending, then close
)

type effect uint8

const (
	fxConnect      effect = 1 << iota // attach an upstream connection; dial a new one if s.freshUpstream
	fxResolve                         // run gate.resolve(s.evalCtx) off the loop, then call policyResolved
	fxRelease                         // detach the upstream; pool it if s.upReusable, else close it
	fxClose                           // close the client now
	fxUnauthorized                    // a 401 was queued: report the client's IP to the shield
)

const (
	clientBufSize   = 16 << 10
	upstreamBufSize = 16 << 10
	// Room for a full upstream read plus the headers we inject into a response head.
	outBufSize = upstreamBufSize + 16<<10
)

type timeouts struct {
	upstream time.Duration // connect, and each wait for upstream bytes
	idle     time.Duration // keep-alive idle
	head     time.Duration // to receive a whole request head
	write    time.Duration // for a client to accept pending bytes
}

type sessionConfig struct {
	gate     *gate
	timeouts timeouts
	clock    func() int64 // fresh engine time; the now passed in is the loop iteration's
}

type session struct {
	cfg *sessionConfig
	p   *headParser
	st  state
	gen uint32 // bumped on reuse, so late off-loop results can be discarded

	cin  []byte // client bytes received and not yet consumed
	cout []byte // bytes for the client
	coff int    // part of cout already written
	uin  []byte // upstream bytes received and not yet consumed

	// Current request.
	bodyLeft   int64 // request body bytes not received yet
	fwdOff     int   // part of cin already written upstream
	fwdEnd     int   // end of the request bytes ready to go upstream
	closeAfter bool
	retryable  bool // whole request still in cin, so it can be resent on a fresh connection
	decision   policy.PolicyDecision
	evalCtx    policy.EvaluationContext // copied, for the off-loop path
	slot       bool                     // holds an overload limiter slot
	upStart    int64                    // when the request was cleared to go upstream

	// Gateway overhead of the current request: (sentAt - headAt) + (first client write - respAt).
	headAt int64 // loop time of the read that completed the request head
	sentAt int64 // first upstream write; 0 until then
	respAt int64 // loop time of the read that brought the response head
	timing bool  // observe at the next client write

	// Upstream side.
	hasUpstream   bool
	upReused      bool
	upReusable    bool
	freshUpstream bool
	respHeadDone  bool
	respStarted   bool  // response bytes already queued for the client
	respLeft      int64 // body bytes left; -1 chunked, -2 until the upstream closes
	respBytes     int64
	chunks        chunkScanner

	draining     bool
	lastClient   int64 // unix nanos of the last client read or write
	headStart    int64
	lastUpstream int64

	chaos      bool
	pooledCout []byte
	pooledUin  []byte
}

func newSession(cfg *sessionConfig) *session {
	return &session{
		cfg:  cfg,
		p:    newHeadParser(),
		cin:  make([]byte, 0, clientBufSize),
		cout: make([]byte, 0, outBufSize),
		uin:  make([]byte, 0, upstreamBufSize),
	}
}

// reset prepares a pooled session for a new client connection.
func (s *session) reset(now int64) {
	s.restoreBuffers()
	*s = session{
		cfg:        s.cfg,
		p:          s.p,
		gen:        s.gen + 1,
		cin:        s.cin[:0],
		cout:       s.cout[:0],
		uin:        s.uin[:0],
		lastClient: now,
	}
}

func (s *session) pendingOut() int { return len(s.cout) - s.coff }

// clientPending is what the engine should write to the client.
func (s *session) clientPending() []byte { return s.cout[s.coff:] }

// upstreamPending is what the engine should write to the upstream.
func (s *session) upstreamPending() []byte {
	if s.st != stProxy {
		return nil
	}
	return s.cin[s.fwdOff:s.fwdEnd]
}

// wantClientRead is false while the client must wait (backpressure).
func (s *session) wantClientRead() bool {
	if len(s.cin) == cap(s.cin) {
		return false
	}
	switch s.st {
	case stHead:
		return s.pendingOut() == 0
	case stProxy:
		return s.bodyLeft > 0 && s.fwdOff == s.fwdEnd
	}
	return false
}

func (s *session) wantUpstreamRead() bool {
	return s.st == stProxy && s.hasUpstream && s.pendingOut() == 0 && len(s.uin) < cap(s.uin)
}

// clientReadBuf is where the engine reads client bytes into.
func (s *session) clientReadBuf() []byte { return s.cin[len(s.cin):cap(s.cin)] }

// upstreamReadBuf is where the engine reads upstream bytes into.
func (s *session) upstreamReadBuf() []byte { return s.uin[len(s.uin):cap(s.uin)] }

// closeReady reports that the client can be closed now.
func (s *session) closeReady() bool { return s.st == stClosing && s.pendingOut() == 0 }

// clientRead accounts for n bytes the engine placed in clientReadBuf.
func (s *session) clientRead(n int, now int64) effect {
	if s.st == stHead && len(s.cin) == 0 {
		s.headStart = now
	}
	s.cin = s.cin[:len(s.cin)+n]
	s.lastClient = now
	switch s.st {
	case stHead:
		if s.pendingOut() > 0 {
			return 0 // parsed once the previous response is flushed
		}
		return s.parseRequest(now)
	case stProxy:
		s.extendBody()
	}
	return 0
}

func (s *session) clientWrote(n int, now int64) effect {
	s.coff += n
	s.lastClient = now
	if s.timing {
		s.timing = false
		telemetry.GatewayOverhead.Observe(float64(s.cfg.clock()-s.respAt+s.sentAt-s.headAt) / 1e9)
	}
	if s.coff < len(s.cout) {
		return 0
	}
	s.cout, s.coff = s.cout[:0], 0
	switch s.st {
	case stClosing:
		return fxClose
	case stHead:
		if s.draining {
			return fxClose
		}
		if len(s.cin) > 0 {
			s.headStart = now
			return s.parseRequest(now)
		}
	}
	return 0
}

func (s *session) parseRequest(now int64) effect {
	s.restoreBuffers()
	end := headLen(s.cin)
	if end < 0 {
		if len(s.cin) > maxHeadSize {
			return s.fail(431)
		}
		return 0
	}
	if end > maxHeadSize+4 {
		return s.fail(431)
	}
	telemetry.Requests.Inc()
	s.headAt, s.sentAt, s.timing = now, 0, false
	if err := s.p.parseRequest(s.cin[:end]); err != nil {
		return s.fail(400)
	}
	h := &s.p.req

	cl := h.ContentLength()
	switch {
	case cl == -1:
		return s.fail(501) // chunked request bodies are not supported
	case cl > maxRequestBody:
		return s.fail(413)
	case cl < 0:
		cl = 0
	}
	s.bodyLeft = int64(cl)
	s.fwdOff, s.fwdEnd = 0, end
	s.extendBody()
	s.closeAfter = h.ConnectionClose() || s.draining
	s.retryable = true
	s.chaos = isChaos(h)
	if s.chaos {
		s.useHeapBuffers()
	}

	if s.overloaded() {
		if s.bodyLeft > 0 {
			s.closeAfter = true
		}
		s.cout = appendResponse(s.cout, 503, nil, time.Second, s.closeAfter)
		s.finishRequest()
		s.answeredHere()
		return 0
	}

	ec := s.cfg.gate.evalContext(h)
	d, ok := s.cfg.gate.tryAdmit(ec)
	if !ok {
		s.evalCtx = cloneEvalContext(ec)
		s.st = stPolicy
		return fxResolve
	}
	return s.admit(d, now)
}

// policyResolved delivers the off-loop decision for the request in stPolicy.
func (s *session) policyResolved(d policy.PolicyDecision, now int64) effect {
	if s.st != stPolicy {
		return 0
	}
	s.evalCtx = policy.EvaluationContext{}
	return s.admit(d, now)
}

func (s *session) admit(d policy.PolicyDecision, now int64) effect {
	s.decision = d
	if !d.Allowed {
		if s.bodyLeft > 0 {
			s.closeAfter = true // the rest of the body is not here to skip
		}
		code := statusFor(d.Reason)
		s.cout = appendResponse(s.cout, code, &s.decision, d.RetryAfter, s.closeAfter)
		s.finishRequest()
		s.answeredHere()
		if code == 401 {
			return fxUnauthorized
		}
		return 0
	}
	s.st = stConnect
	s.upReused = false // a dial that fails before attaching is not a stale pooled connection
	s.respHeadDone, s.respStarted = false, false
	s.lastUpstream, s.upStart = now, now
	return fxConnect
}

// answeredHere times a response MeterGate wrote itself: head to first client write.
func (s *session) answeredHere() {
	s.sentAt, s.respAt, s.timing = s.headAt, s.headAt, true
}

// overloaded asks the limiter for a slot, held until the request finishes; true means shed.
// It runs before the policy, so shed requests use no quota.
func (s *session) overloaded() bool {
	lim := s.cfg.gate.limiter
	if lim == nil {
		return false
	}
	if !lim.Acquire() {
		return true
	}
	s.slot = true
	return false
}

func (s *session) releaseSlot() {
	if s.slot {
		s.slot = false
		s.cfg.gate.limiter.Release()
	}
}

// abandon is called by the engine when it closes the client, whatever the state.
func (s *session) abandon() { s.releaseSlot() }

// extendBody marks newly received body bytes as ready to forward.
func (s *session) extendBody() {
	take := int64(len(s.cin) - s.fwdEnd)
	if take > s.bodyLeft {
		take = s.bodyLeft
	}
	s.fwdEnd += int(take)
	s.bodyLeft -= take
}

// fail answers with a gateway error and closes: the rest of the stream cannot be framed.
func (s *session) fail(code int) effect {
	s.cin = s.cin[:0]
	s.cout = appendResponse(s.cout, code, nil, 0, true)
	s.st = stClosing
	return 0
}

// finishRequest drops the request from cin and waits for the next one (or closes).
func (s *session) finishRequest() {
	s.releaseSlot()
	if s.bodyLeft > 0 {
		s.closeAfter = true
	}
	rest := copy(s.cin, s.cin[s.fwdEnd:])
	s.cin = s.cin[:rest]
	s.fwdOff, s.fwdEnd, s.bodyLeft = 0, 0, 0
	s.hasUpstream = false
	if s.closeAfter {
		s.st = stClosing
	} else {
		s.st = stHead
	}
}

// upstreamConnected is called once the engine has attached a writable upstream connection.
func (s *session) upstreamConnected(reused bool, now int64) effect {
	s.hasUpstream = true
	s.upReused = reused
	s.upReusable = false
	s.freshUpstream = false
	s.respHeadDone, s.respStarted = false, false
	s.respBytes = 0
	s.uin = s.uin[:0]
	s.fwdOff = 0
	s.extendBody() // body bytes that arrived while connecting
	s.lastUpstream = now
	s.st = stProxy
	return 0
}

func (s *session) upstreamWrote(n int, now int64) effect {
	s.fwdOff += n
	s.lastUpstream = now
	if s.sentAt == 0 {
		s.sentAt = s.cfg.clock()
	}
	if s.fwdOff == s.fwdEnd && s.bodyLeft > 0 {
		// Body bigger than what is buffered: make room for the rest.
		s.cin = s.cin[:0]
		s.fwdOff, s.fwdEnd = 0, 0
		s.retryable = false
	}
	return 0
}

func (s *session) upstreamRead(n int, now int64) effect {
	s.uin = s.uin[:len(s.uin)+n]
	s.lastUpstream = now
	if s.respHeadDone {
		return s.forwardBody(s.uin, now)
	}

	end := headLen(s.uin)
	if end < 0 {
		if len(s.uin) > maxHeadSize {
			return s.upstreamBroken(502)
		}
		return 0
	}
	if err := s.p.parseResponse(s.uin[:end]); err != nil {
		return s.upstreamBroken(502)
	}
	r := &s.p.resp
	code, cl := r.StatusCode(), r.ContentLength()
	switch {
	case code < 200:
		return s.upstreamBroken(502) // 1xx and upgrades are not supported
	case code == 204 || code == 304:
		s.respLeft = 0
	case cl == -1:
		s.respLeft = -1
		s.chunks = chunkScanner{}
	case cl == -2:
		s.respLeft = -2 // delimited by the upstream closing
		s.closeAfter = true
	case cl > maxResponseBody:
		return s.upstreamBroken(502)
	default:
		s.respLeft = int64(cl)
	}
	s.upReusable = !r.ConnectionClose() && s.respLeft != -2
	s.respAt, s.timing = now, true
	if s.slot {
		s.cfg.gate.limiter.Sample(time.Duration(now - s.upStart))
	}
	s.cout = appendResponseHead(s.cout, s.uin[:end], &s.decision, s.closeAfter && !r.ConnectionClose())
	s.respHeadDone, s.respStarted = true, true
	return s.forwardBody(s.uin[end:], now)
}

func (s *session) forwardBody(body []byte, now int64) effect {
	n, done := len(body), false
	switch {
	case s.respLeft >= 0:
		if int64(n) > s.respLeft {
			n = int(s.respLeft)
		}
		s.respLeft -= int64(n)
		done = s.respLeft == 0
	case s.respLeft == -1:
		var err error
		n, done, err = s.chunks.scan(body)
		if err != nil {
			return s.upstreamBroken(502)
		}
	}
	s.respBytes += int64(n)
	if s.respBytes > maxResponseBody {
		return s.upstreamBroken(502)
	}
	if n < len(body) {
		s.upReusable = false // bytes after the response
	}
	s.cout = append(s.cout, body[:n]...)
	s.uin = s.uin[:0]
	if done {
		return s.responseDone()
	}
	return 0
}

func (s *session) responseDone() effect {
	if s.bodyLeft > 0 {
		s.upReusable = false // upstream answered before reading the whole body
	}
	s.finishRequest()
	if s.closeReady() {
		return fxRelease | fxClose
	}
	return fxRelease
}

// upstreamEOF is called when the upstream closed its side.
func (s *session) upstreamEOF(now int64) effect {
	if s.respHeadDone && s.respLeft == -2 {
		s.upReusable = false
		return s.responseDone()
	}
	return s.upstreamFailed(now)
}

// upstreamFailed covers connect errors, resets and early closes.
func (s *session) upstreamFailed(now int64) effect {
	s.upReusable = false
	if !s.respStarted && s.upReused && s.retryable {
		// A pooled keep-alive connection went stale; resend once on a new one.
		s.hasUpstream = false
		s.freshUpstream = true
		s.upReused = false // only once
		s.st = stConnect
		s.lastUpstream = now
		return fxRelease | fxConnect
	}
	return s.upstreamBroken(502)
}

// upstreamBroken drops the upstream and answers with code if nothing was sent yet.
func (s *session) upstreamBroken(code int) effect {
	s.upReusable = false
	s.timing = false // upstream failures are not gateway overhead
	if s.slot {
		s.cfg.gate.limiter.Fail()
	}
	if s.respStarted {
		s.finishRequest()
		s.st = stClosing
		s.cout = s.cout[:s.coff] // drop what we can't complete
		return fxRelease | fxClose
	}
	s.closeAfter = s.closeAfter || s.bodyLeft > 0
	s.cout = appendResponse(s.cout, code, nil, 0, s.closeAfter)
	s.finishRequest()
	return fxRelease
}

// tick enforces deadlines. Engines call it about every 100ms.
func (s *session) tick(now int64) effect {
	t := s.cfg.timeouts
	if s.pendingOut() > 0 && now-s.lastClient > int64(t.write) {
		return s.abort()
	}
	switch s.st {
	case stHead:
		if len(s.cin) == 0 && now-s.lastClient > int64(t.idle) {
			return fxClose
		}
		if len(s.cin) > 0 && now-s.headStart > int64(t.head) {
			return fxClose
		}
	case stConnect:
		if now-s.lastUpstream > int64(t.upstream) {
			s.hasUpstream = false
			return s.upstreamBroken(504)
		}
	case stProxy:
		if s.pendingOut() == 0 && now-s.lastUpstream > int64(t.upstream) {
			return s.upstreamBroken(504)
		}
	}
	return 0
}

// abort closes the client, dropping any upstream mid-request.
func (s *session) abort() effect {
	s.upReusable = false
	if s.hasUpstream || s.st == stConnect {
		return fxRelease | fxClose
	}
	return fxClose
}

// clientEOF is called when the client closed or reset its side.
func (s *session) clientEOF() effect { return s.abort() }

// drain asks the session to finish its current request and close.
func (s *session) drain() effect {
	s.draining = true
	s.closeAfter = true
	if s.st == stHead && len(s.cin) == 0 && s.pendingOut() == 0 {
		return fxClose
	}
	return 0
}

// useHeapBuffers backs the chaos header: this request gets fresh heap buffers instead of the pooled ones.
func (s *session) useHeapBuffers() {
	s.pooledCout, s.pooledUin = s.cout, s.uin
	s.cout = make([]byte, 0, outBufSize)
	s.uin = make([]byte, 0, upstreamBufSize)
}

func (s *session) restoreBuffers() {
	if s.pooledCout == nil {
		return
	}
	s.cout, s.uin = s.pooledCout[:0], s.pooledUin[:0]
	s.pooledCout, s.pooledUin = nil, nil
}
