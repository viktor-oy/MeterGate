//go:build linux || darwin

package engine

import (
	"context"
	"log/slog"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/policy"
	"golang.org/x/sys/unix"
)

// The reactor runs one readiness loop per CPU (epoll on Linux, kqueue on macOS). Each loop owns
// its connections, upstream pool and buffers, so the hot path takes no locks. Polling is
// level-triggered: one read or write per readiness event, the same choice Redis makes.

const (
	tickInterval    = 100 * time.Millisecond
	maxEvents       = 256
	acceptBatch     = 64
	maxIdlePerLoop  = 256
	idleUpstreamTTL = 30 * time.Second
	initialFdTable  = 1024
	resolveTimeout  = 3 * time.Second // L1-miss lookup, Redis included
)

type interest uint8

const (
	wantR interest = 1 << iota
	wantW
)

// pollEvent is one readiness report. hup means the socket is dead (epoll HUP/ERR): it is
// reported even for fds with no interest, so it must be acted on or the loop would spin.
type pollEvent struct {
	fd   int32
	r, w bool
	hup  bool
	wake bool
}

type poller interface {
	add(fd int, in interest) error
	mod(fd int, old, in interest) error
	del(fd int) error
	wait(ev []pollEvent, timeoutMs int) (int, error)
	wake() error // any goroutine, under loop.mu
	ackWake()    // loop thread, after a wake event
	close() error
}

type fdKind uint8

const (
	kindFree fdKind = iota
	kindListener
	kindClient
	kindUpstream // attached to a conn
	kindIdle     // pooled keep-alive upstream connection
)

type fdRef struct {
	kind fdKind
	c    *conn
}

type conn struct {
	s          *session
	cfd, ufd   int
	cReg, uReg interest // what the poller has
	connecting bool
	resolving  bool // an off-loop policy lookup still points at this conn
	closed     bool
	slot       int // index in loop.conns
}

type idleUpstream struct {
	fd    int
	since int64
}

type resolved struct {
	c   *conn
	gen uint32
	d   policy.PolicyDecision
}

// listener is shared by every loop on macOS (one socket) and owned by one loop on Linux
// (SO_REUSEPORT). The last loop to stop watching it closes it.
type listener struct {
	fd   int
	refs atomic.Int32
}

type reactor struct {
	name    string
	addr    string
	cfg     sessionConfig
	loops   []*loop
	pin     bool
	cpus    []int
	grace   time.Duration
	epoch   time.Time
	pool    sync.Pool // *conn
	resolve sync.WaitGroup
	baseCtx context.Context
	cancel  context.CancelFunc
}

type loop struct {
	r        *reactor
	idx      int
	p        poller
	ln       *listener
	lnPaused bool
	upstream unix.Sockaddr // per loop: Connect writes into it
	fds      []fdRef
	closing  []int // closed after the batch, so a number is never reused while its events are pending
	conns    []*conn
	idle     []idleUpstream
	events   []pollEvent
	now      int64
	lastTick int64
	draining bool
	deadline int64

	drainReq atomic.Bool
	woken    atomic.Bool
	mu       sync.Mutex // guards queue, stopped and the wake handle
	queue    []resolved
	spare    []resolved
	stopped  bool
}

func (r *reactor) Name() string { return r.name }
func (r *reactor) Addr() string { return r.addr }
func (r *reactor) Loops() int   { return len(r.loops) }

func (r *reactor) clock() int64 { return int64(time.Since(r.epoch)) }

func (r *reactor) getConn() *conn { return r.pool.Get().(*conn) }

func (r *reactor) putConn(c *conn) {
	c.s.restoreBuffers()
	r.pool.Put(c)
}

// run is the event loop. It returns after a drain, or on a poller error.
func (l *loop) run() error {
	runtime.LockOSThread()
	// A pinned thread is left locked so it exits with the goroutine instead of carrying its
	// affinity back into the scheduler (the main thread can't exit; the runtime wedges it).
	if l.r.pin {
		if err := pinThread(l.r.cpus[l.idx%len(l.r.cpus)]); err != nil {
			slog.Warn("CPU pinning failed", "loop", l.idx, "error", err)
		}
	} else {
		defer runtime.UnlockOSThread()
	}
	defer l.shutdown()

	l.now = l.r.clock()
	l.lastTick = l.now
	for {
		n, err := l.p.wait(l.events, int(tickInterval/time.Millisecond))
		if err != nil && err != unix.EINTR {
			return err
		}
		l.now = l.r.clock()
		for i := 0; i < n; i++ {
			l.handle(&l.events[i])
		}
		if !l.draining && l.drainReq.Load() {
			l.beginDrain()
		}
		if l.now-l.lastTick >= int64(tickInterval) {
			l.lastTick = l.now
			l.tick()
		}
		l.flushCloses()
		if l.draining && (len(l.conns) == 0 || l.now > l.deadline) {
			return nil
		}
	}
}

func (l *loop) handle(ev *pollEvent) {
	if ev.wake {
		l.p.ackWake()
		l.woken.Store(false)
		l.takeResolved()
		return
	}
	fd := int(ev.fd)
	if fd >= len(l.fds) {
		return
	}
	ref := l.fds[fd]
	switch ref.kind {
	case kindListener:
		l.accept(fd)
	case kindClient:
		c := ref.c
		var fx effect
		switch {
		case ev.hup:
			fx = c.s.clientEOF()
		case ev.r:
			fx = l.readClient(c)
		}
		l.drive(c, fx) // also writes, which covers ev.w
	case kindUpstream:
		c := ref.c
		var fx effect
		switch {
		case c.connecting:
			fx = l.finishConnect(c)
		case ev.hup && !c.s.wantUpstreamRead():
			fx = c.s.upstreamFailed(l.now)
		case ev.r || ev.hup:
			fx = l.readUpstream(c)
		}
		l.drive(c, fx)
	case kindIdle:
		l.dropIdle(fd) // a pooled connection became readable: the upstream closed it
	}
}

func (l *loop) track(fd int, kind fdKind, c *conn) {
	if fd >= len(l.fds) {
		l.fds = append(l.fds, make([]fdRef, fd-len(l.fds)+1+len(l.fds)/2)...)
	}
	l.fds[fd] = fdRef{kind: kind, c: c}
}

func (l *loop) closeFd(fd int) {
	l.fds[fd] = fdRef{}
	l.closing = append(l.closing, fd)
}

func (l *loop) flushCloses() {
	for _, fd := range l.closing {
		unix.Close(fd) // also drops it from epoll/kqueue
	}
	l.closing = l.closing[:0]
}

func (l *loop) accept(lfd int) {
	for i := 0; i < acceptBatch; i++ {
		fd, err := acceptConn(lfd)
		if err != nil {
			switch err {
			case unix.EAGAIN, unix.EINTR:
			case unix.ECONNABORTED:
				continue
			case unix.EMFILE, unix.ENFILE, unix.ENOBUFS, unix.ENOMEM:
				// The listener stays readable, so stop watching it until the next tick.
				slog.Warn("accept: out of resources, pausing", "loop", l.idx, "error", err)
				if l.p.mod(lfd, wantR, 0) == nil {
					l.lnPaused = true
				}
			default:
				slog.Error("accept failed", "loop", l.idx, "error", err)
			}
			return
		}
		c := l.r.getConn()
		c.s.reset(l.now)
		c.cfd, c.ufd = fd, -1
		c.cReg, c.uReg = wantR, 0
		c.connecting, c.resolving, c.closed = false, false, false
		if err := l.p.add(fd, wantR); err != nil {
			unix.Close(fd)
			l.r.putConn(c)
			continue
		}
		l.track(fd, kindClient, c)
		c.slot = len(l.conns)
		l.conns = append(l.conns, c)
	}
}

func (l *loop) readClient(c *conn) effect {
	if !c.s.wantClientRead() {
		return 0
	}
	n, err := unix.Read(c.cfd, c.s.clientReadBuf())
	switch {
	case err == nil && n > 0:
		return c.s.clientRead(n, l.now)
	case err == unix.EAGAIN || err == unix.EINTR:
		return 0
	default: // EOF or reset
		return c.s.clientEOF()
	}
}

func (l *loop) readUpstream(c *conn) effect {
	if !c.s.wantUpstreamRead() {
		return 0
	}
	n, err := unix.Read(c.ufd, c.s.upstreamReadBuf())
	switch {
	case err == nil && n > 0:
		return c.s.upstreamRead(n, l.now)
	case err == nil:
		return c.s.upstreamEOF(l.now)
	case err == unix.EAGAIN || err == unix.EINTR:
		return 0
	default:
		return c.s.upstreamFailed(l.now)
	}
}

// drive applies effects and writes in both directions until the conn has to wait for the network.
func (l *loop) drive(c *conn, fx effect) {
	for {
		if fx != 0 && !l.apply(c, fx) {
			return // closed
		}
		fx = 0
		progressed := false
		if p := c.s.clientPending(); len(p) > 0 {
			n, err := unix.Write(c.cfd, p)
			switch {
			case err == nil && n > 0:
				fx |= c.s.clientWrote(n, l.now)
				progressed = true
			case err == unix.EAGAIN || err == unix.EINTR:
			default:
				fx |= c.s.clientEOF()
			}
		}
		if c.ufd >= 0 && !c.connecting {
			if p := c.s.upstreamPending(); len(p) > 0 {
				n, err := unix.Write(c.ufd, p)
				switch {
				case err == nil && n > 0:
					fx |= c.s.upstreamWrote(n, l.now)
					progressed = true
				case err == unix.EAGAIN || err == unix.EINTR:
				default:
					fx |= c.s.upstreamFailed(l.now)
				}
			}
		}
		if fx == 0 && !progressed {
			break
		}
	}
	if c.s.closeReady() {
		l.closeConn(c)
		return
	}
	l.register(c)
}

// apply acts on effects; false means the conn was closed.
func (l *loop) apply(c *conn, fx effect) bool {
	if fx&fxRelease != 0 {
		l.release(c)
	}
	if fx&fxClose != 0 {
		l.closeConn(c)
		return false
	}
	if fx&fxResolve != 0 {
		l.resolve(c)
	}
	if fx&fxConnect != 0 {
		if more := l.connect(c); more != 0 {
			return l.apply(c, more)
		}
	}
	return true
}

// register tells the poller what each side of c waits for, skipping unchanged fds.
func (l *loop) register(c *conn) {
	var want interest
	if c.s.wantClientRead() {
		want |= wantR
	}
	if c.s.pendingOut() > 0 {
		want |= wantW
	}
	if want != c.cReg && l.p.mod(c.cfd, c.cReg, want) == nil {
		c.cReg = want
	}
	if c.ufd < 0 {
		return
	}
	want = 0
	switch {
	case c.connecting:
		want = wantW
	default:
		if c.s.wantUpstreamRead() {
			want |= wantR
		}
		if len(c.s.upstreamPending()) > 0 {
			want |= wantW
		}
	}
	if want != c.uReg && l.p.mod(c.ufd, c.uReg, want) == nil {
		c.uReg = want
	}
}

// connect attaches a pooled upstream connection, or starts a non-blocking dial.
func (l *loop) connect(c *conn) effect {
	if !c.s.freshUpstream && len(l.idle) > 0 {
		up := l.idle[len(l.idle)-1]
		l.idle = l.idle[:len(l.idle)-1]
		c.ufd, c.uReg = up.fd, wantR // pooled fds stay registered for read
		l.track(up.fd, kindUpstream, c)
		return c.s.upstreamConnected(true, l.now)
	}
	fd, err := dial(l.upstream)
	if err != nil {
		return c.s.upstreamFailed(l.now)
	}
	if err := l.p.add(fd, wantW); err != nil {
		unix.Close(fd)
		return c.s.upstreamFailed(l.now)
	}
	c.ufd, c.uReg, c.connecting = fd, wantW, true
	l.track(fd, kindUpstream, c)
	return 0
}

func (l *loop) finishConnect(c *conn) effect {
	soErr, err := unix.GetsockoptInt(c.ufd, unix.SOL_SOCKET, unix.SO_ERROR)
	if err != nil || soErr != 0 {
		return c.s.upstreamFailed(l.now)
	}
	c.connecting = false
	return c.s.upstreamConnected(false, l.now)
}

// release detaches the upstream: back to the pool if the session says it is reusable.
func (l *loop) release(c *conn) {
	fd := c.ufd
	if fd < 0 {
		return
	}
	if c.s.upReusable && !c.connecting && !l.draining && len(l.idle) < maxIdlePerLoop {
		if c.uReg != wantR && l.p.mod(fd, c.uReg, wantR) != nil {
			l.closeFd(fd)
		} else {
			l.track(fd, kindIdle, nil)
			l.idle = append(l.idle, idleUpstream{fd: fd, since: l.now})
		}
	} else {
		l.closeFd(fd)
	}
	c.ufd, c.uReg, c.connecting = -1, 0, false
}

func (l *loop) dropIdle(fd int) {
	for i := range l.idle {
		if l.idle[i].fd == fd {
			l.idle[i] = l.idle[len(l.idle)-1]
			l.idle = l.idle[:len(l.idle)-1]
			break
		}
	}
	l.closeFd(fd)
}

func (l *loop) closeConn(c *conn) {
	if c.ufd >= 0 {
		l.closeFd(c.ufd)
		c.ufd = -1
	}
	l.closeFd(c.cfd)
	c.cfd = -1
	last := l.conns[len(l.conns)-1]
	l.conns[c.slot] = last
	last.slot = c.slot
	l.conns[len(l.conns)-1] = nil
	l.conns = l.conns[:len(l.conns)-1]
	c.closed, c.connecting = true, false
	c.cReg, c.uReg = 0, 0
	if !c.resolving {
		l.r.putConn(c)
	}
}

// resolve runs a policy lookup that may hit Redis off the loop, then wakes the loop with the result.
// Only L1 misses take this path.
func (l *loop) resolve(c *conn) {
	c.resolving = true
	ec, gen := c.s.evalCtx, c.s.gen
	l.r.resolve.Add(1)
	go func() {
		defer l.r.resolve.Done()
		ctx, cancel := context.WithTimeout(l.r.baseCtx, resolveTimeout)
		d := l.r.cfg.gate.resolve(ctx, ec)
		cancel()
		l.post(resolved{c: c, gen: gen, d: d})
	}()
}

func (l *loop) post(r resolved) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stopped {
		return
	}
	l.queue = append(l.queue, r)
	if !l.woken.Swap(true) {
		l.p.wake()
	}
}

func (l *loop) requestDrain() {
	l.drainReq.Store(true)
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.stopped && !l.woken.Swap(true) {
		l.p.wake()
	}
}

func (l *loop) takeResolved() {
	l.mu.Lock()
	q := l.queue
	l.queue = l.spare
	l.mu.Unlock()
	for i := range q {
		c := q[i].c
		c.resolving = false
		switch {
		case c.closed:
			l.r.putConn(c)
		case c.s.gen == q[i].gen:
			l.drive(c, c.s.policyResolved(q[i].d, l.now))
		}
		q[i] = resolved{}
	}
	l.spare = q[:0]
}

// beginDrain stops accepting and asks every session to finish its request and close.
func (l *loop) beginDrain() {
	l.draining = true
	l.deadline = l.now + int64(l.r.grace)
	l.stopListening()
	for _, up := range l.idle {
		l.closeFd(up.fd)
	}
	l.idle = l.idle[:0]
	for i := len(l.conns) - 1; i >= 0; i-- {
		if i < len(l.conns) {
			c := l.conns[i]
			l.drive(c, c.s.drain())
		}
	}
}

func (l *loop) stopListening() {
	if l.ln == nil {
		return
	}
	l.p.del(l.ln.fd)
	l.fds[l.ln.fd] = fdRef{}
	if l.ln.refs.Add(-1) == 0 {
		l.closing = append(l.closing, l.ln.fd)
	}
	l.ln = nil
}

// tick enforces session deadlines and expires idle upstream connections.
func (l *loop) tick() {
	for i := len(l.conns) - 1; i >= 0; i-- {
		if i < len(l.conns) {
			c := l.conns[i]
			if fx := c.s.tick(l.now); fx != 0 {
				l.drive(c, fx)
			}
		}
	}
	keep := l.idle[:0]
	for _, up := range l.idle {
		if l.now-up.since > int64(idleUpstreamTTL) {
			l.closeFd(up.fd)
		} else {
			keep = append(keep, up)
		}
	}
	l.idle = keep
	if l.lnPaused && l.ln != nil && l.p.mod(l.ln.fd, 0, wantR) == nil {
		l.lnPaused = false
	}
}

// shutdown force-closes whatever the drain left and releases the poller.
func (l *loop) shutdown() {
	l.stopListening()
	for len(l.conns) > 0 {
		l.closeConn(l.conns[len(l.conns)-1])
	}
	for _, up := range l.idle {
		l.closeFd(up.fd)
	}
	l.idle = nil
	l.flushCloses()
	l.mu.Lock()
	l.stopped = true
	l.queue = nil
	l.p.close()
	l.mu.Unlock()
}

// dial starts a non-blocking connect; completion is reported as writability.
func dial(sa unix.Sockaddr) (int, error) {
	domain := unix.AF_INET
	if _, ok := sa.(*unix.SockaddrInet6); ok {
		domain = unix.AF_INET6
	}
	fd, err := socket(domain)
	if err != nil {
		return -1, err
	}
	unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_NODELAY, 1)
	if err := unix.Connect(fd, sa); err != nil && err != unix.EINPROGRESS {
		unix.Close(fd)
		return -1, err
	}
	return fd, nil
}
