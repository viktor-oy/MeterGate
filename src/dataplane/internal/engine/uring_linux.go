//go:build linux

package engine

import (
	"log/slog"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/policy"
	"golang.org/x/sys/unix"
)

// The io_uring engine runs the same sessions as the readiness reactor, but completion-based:
// one ring per loop thread (SINGLE_ISSUER | DEFER_TASKRUN), multishot accept, multishot recv
// from a provided buffer ring, and one io_uring_enter per iteration that both submits and waits.
//
// Ownership rules the code below depends on:
//   - The kernel only writes into ring buffers, never into session memory, so a late completion
//     can't corrupt a session that moved on. Data is copied into the session when it wants it.
//   - Sends read session memory: a conn isn't reused until its sends have completed.
//   - Every op is tagged with an identity that changes when its fd is detached, so completions
//     for a closed client or a released upstream are recognised and dropped.
//   - fds are closed through the ring, after any SQE that still names them.

const (
	ringEntries = 4096 // SQ; the CQ is twice that
	parkLimit   = 2    // client buffers held before the multishot recv is cancelled
	clientGroup = 0
	upGroup     = 1
)

// Provided-buffer pools per loop. Tests shrink them to force ENOBUFS.
var (
	ringClientBufs, ringClientBufSize = 256, 16 << 10
	ringUpBufs, ringUpBufSize         = 128, 16 << 10
)

type op uint8

const (
	opWake op = iota + 1
	opAccept
	opCRecv
	opCSend
	opURecv
	opUSend
	opConnect
	opIgnore // close and cancel
)

// userData packs an op, the conn slot (24 bits) and the identity tag the op was issued under.
func userData(o op, slot int32, tag uint32) uint64 {
	return uint64(o) | uint64(uint32(slot))<<8 | uint64(tag)<<32
}

type parked struct {
	bid      uint16
	off, end int32
}

type uconn struct {
	s    *session
	slot int32
	tag  uint32 // client identity
	utag uint32 // upstream identity, new for every attach
	cfd  int
	ufd  int

	sends int32 // in flight on any fd this conn had

	cRecv, cCancel, cEOF bool // multishot recv armed, cancel issued, client sent FIN
	cSend                bool
	uRecv, uSend         bool
	connecting           bool
	cStarved, uStarved   bool // recv stopped on ENOBUFS; in loop.starved
	resolving            bool
	closed               bool

	parked []parked // client bytes in ring buffers the session doesn't want yet
}

type uringEngine struct {
	*base
	addr  string
	loops []*uloop
	pool  sync.Pool // *uconn
}

func (e *uringEngine) Name() string { return "io_uring" }
func (e *uringEngine) Addr() string { return e.addr }
func (e *uringEngine) Loops() int   { return len(e.loops) }

func (e *uringEngine) putConn(c *uconn) {
	c.s.restoreBuffers()
	e.pool.Put(c)
}

// bufRing is a provided-buffer group: the kernel picks a buffer when data arrives.
type bufRing struct {
	entries []bufRingEntry // shared with the kernel
	ringMem []byte
	tail    uint16
	mask    uint16
	mem     []byte
	size    int
	added   int    // given back since the last publish
	gave    uint64 // total given back; starved recvs wait for it to move
}

func (b *bufRing) buf(bid uint16) []byte {
	off := int(bid) * b.size
	return b.mem[off : off+b.size : off+b.size]
}

func (b *bufRing) giveBack(bid uint16) {
	e := &b.entries[(b.tail+uint16(b.added))&b.mask]
	e.addr = uint64(uintptr(unsafe.Pointer(&b.mem[int(bid)*b.size])))
	e.len = uint32(b.size)
	e.bid = bid
	b.added++
	b.gave++
}

// publish makes given-back buffers visible to the kernel by moving the tail.
func (b *bufRing) publish() {
	if b.added == 0 {
		return
	}
	b.tail += uint16(b.added)
	b.added = 0
	// The tail is the high half of entry 0's bid word: one release store covers both.
	atomic.StoreUint32((*uint32)(unsafe.Pointer(&b.entries[0].bid)), uint32(b.entries[0].bid)|uint32(b.tail)<<16)
}

type uringStats struct {
	clientStarved, upstreamStarved uint64 // ENOBUFS seen
}

type uloop struct {
	e    *uringEngine
	idx  int
	ring *ring
	cb   bufRing
	ub   bufRing
	cqes []cqe
	ts   unix.Timespec

	ln        *listener
	accepting bool

	upAddr   unix.RawSockaddrAny // Connect reads it at submit time
	upLen    uint32
	upFamily int

	slots   []*uconn
	free    []int32
	live    int
	idle    []idleUpstream
	starved []*uconn
	fedAt   uint64 // cb.gave+ub.gave when starved recvs were last re-armed
	sending int    // sends in flight across conns
	seq     uint32

	evfd    int
	wakeBuf [8]byte
	one     [8]byte
	in      inbox[*uconn]

	now, lastTick, deadline int64
	draining                bool
	stats                   uringStats
}

func (l *uloop) next() uint32 {
	l.seq++
	return l.seq
}

func (l *uloop) run() error {
	runtime.LockOSThread()
	if l.e.pin {
		if err := pinThread(l.e.cpus[l.idx%len(l.e.cpus)]); err != nil {
			slog.Warn("CPU pinning failed", "loop", l.idx, "error", err)
		}
	} else {
		defer runtime.UnlockOSThread()
	}
	// SINGLE_ISSUER binds the ring to the thread that creates it: this one.
	if err := l.open(); err != nil {
		l.closeRing()
		return err
	}
	defer l.shutdown()

	l.armWake()
	l.armAccept()
	l.now = l.e.clock()
	l.lastTick = l.now
	for {
		l.cb.publish()
		l.ub.publish()
		switch errno := l.ring.enter(&l.ts); errno {
		case 0, unix.ETIME, unix.EINTR, unix.EAGAIN, unix.EBUSY:
		default:
			return enterFailed(errno)
		}
		l.now = l.e.clock()
		l.reap()
		if !l.draining && l.in.drainReq.Load() {
			l.beginDrain()
		}
		tick := l.now-l.lastTick >= int64(tickInterval)
		if tick {
			l.lastTick = l.now
			l.tick()
		}
		l.feedStarved(tick)
		if l.draining && (l.live == 0 || l.now > l.deadline) {
			return nil
		}
	}
}

// reap handles every completion the kernel has posted.
func (l *uloop) reap() {
	for {
		n := l.ring.reap(l.cqes)
		if n == 0 {
			return
		}
		for i := 0; i < n; i++ {
			e := &l.cqes[i]
			l.complete(e.userData, e.res, e.flags)
		}
	}
}

func (l *uloop) complete(ud uint64, res int32, flags uint32) {
	o := op(ud)
	switch o {
	case opWake:
		l.armWake()
		l.takeResolved()
		return
	case opAccept:
		l.accepted(res, flags)
		return
	case opIgnore:
		return
	}
	slot, tag := int32(uint32(ud)>>8), uint32(ud>>32)
	var c *uconn
	if int(slot) < len(l.slots) {
		c = l.slots[slot]
	}
	if o == opCSend || o == opUSend {
		c.sends-- // the slot is held until its sends are done, so c is the sender
		l.sending--
	}
	current := c != nil && !c.closed
	if current {
		switch o {
		case opCRecv, opCSend:
			current = tag == c.tag
		default:
			current = tag == c.utag
		}
	}
	if !current {
		if flags&cqeFBuffer != 0 {
			l.bufs(o).giveBack(uint16(flags >> cqeBufferShift))
		}
		if c != nil {
			l.maybeFree(c)
		}
		return
	}

	var fx effect
	switch o {
	case opCRecv:
		if flags&cqeFMore == 0 {
			c.cRecv, c.cCancel = false, false
		}
		switch {
		case res > 0:
			c.parked = append(c.parked, parked{bid: uint16(flags >> cqeBufferShift), end: res})
		case res == 0:
			c.cEOF = true // seen once the session wants to read, as with a readiness loop
		case res == -int32(unix.ENOBUFS):
			l.stats.clientStarved++
			l.starve(c, true)
		case res == -int32(unix.ECANCELED): // backpressure; re-armed when the session wants more
		default:
			fx = c.s.clientEOF() // reset
		}
	case opCSend:
		c.cSend = false
		if res > 0 {
			fx = c.s.clientWrote(int(res), l.now)
		} else {
			fx = c.s.clientEOF()
		}
	case opURecv:
		c.uRecv = false
		switch {
		case res > 0:
			bid := uint16(flags >> cqeBufferShift)
			dst := c.s.upstreamReadBuf()
			n := copy(dst, l.ub.buf(bid)[:res])
			l.ub.giveBack(bid)
			if n < int(res) { // the recv was sized to the free space; anything else is a bug
				fx = c.s.upstreamBroken(502)
			} else {
				fx = c.s.upstreamRead(n, l.now)
			}
		case res == 0:
			fx = c.s.upstreamEOF(l.now)
		case res == -int32(unix.ENOBUFS):
			l.stats.upstreamStarved++
			l.starve(c, false)
		default:
			fx = c.s.upstreamFailed(l.now)
		}
	case opUSend:
		c.uSend = false
		if res > 0 {
			fx = c.s.upstreamWrote(int(res), l.now)
		} else {
			fx = c.s.upstreamFailed(l.now)
		}
	case opConnect:
		c.connecting = false
		if res == 0 || res == -int32(unix.EISCONN) { // some kernels report a finished retry as EISCONN
			fx = c.s.upstreamConnected(false, l.now)
		} else {
			fx = c.s.upstreamFailed(l.now)
		}
	}
	l.drive(c, fx) // c may be back in the pool after this
}

func (l *uloop) bufs(o op) *bufRing {
	if o == opCRecv {
		return &l.cb
	}
	return &l.ub
}

// drive applies effects and feeds parked client bytes until the session waits, then submits
// whatever I/O it now waits for.
func (l *uloop) drive(c *uconn, fx effect) {
	for {
		if fx != 0 && !l.apply(c, fx) {
			return // closed
		}
		fx = 0
		if !c.s.wantClientRead() {
			break
		}
		switch {
		case len(c.parked) > 0:
			fx = l.feed(c)
		case c.cEOF:
			fx = c.s.clientEOF()
		default:
			goto done
		}
	}
done:
	if c.s.closeReady() {
		l.closeConn(c)
		return
	}
	l.arm(c)
}

// feed copies the oldest parked client bytes into the session.
func (l *uloop) feed(c *uconn) effect {
	p := &c.parked[0]
	n := copy(c.s.clientReadBuf(), l.cb.buf(p.bid)[p.off:p.end])
	p.off += int32(n)
	if p.off == p.end {
		l.cb.giveBack(p.bid)
		c.parked = c.parked[:copy(c.parked, c.parked[1:])]
	}
	return c.s.clientRead(n, l.now)
}

func (l *uloop) apply(c *uconn, fx effect) bool {
	if fx&fxUnauthorized != 0 {
		l.e.unauthorized(c.cfd)
	}
	if fx&fxRelease != 0 {
		l.detach(c)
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

// arm submits the sends and recvs the session is now waiting on.
func (l *uloop) arm(c *uconn) {
	if c.cRecv && !c.cCancel && len(c.parked) >= parkLimit {
		l.cancelRecv(c) // backpressure: stop taking buffers for a client we aren't reading
	}
	if !c.cSend {
		if p := c.s.clientPending(); len(p) > 0 {
			l.send(c, opCSend, c.cfd, c.tag, p)
			c.cSend = true
		}
	}
	if !c.cRecv && !c.cEOF && !c.cStarved && len(c.parked) == 0 && c.s.wantClientRead() {
		l.recvClient(c)
	}
	if c.ufd < 0 || c.connecting {
		return
	}
	if !c.uSend {
		if p := c.s.upstreamPending(); len(p) > 0 {
			l.send(c, opUSend, c.ufd, c.utag, p)
			c.uSend = true
		}
	}
	if !c.uRecv && !c.uStarved && c.s.wantUpstreamRead() {
		l.recvUpstream(c)
	}
}

// sqe returns a free submission entry, handing the queue to the kernel if it is full.
func (l *uloop) sqe() *sqe {
	for {
		if e := l.ring.get(); e != nil {
			return e
		}
		l.ring.enter(nil)
	}
}

func (l *uloop) send(c *uconn, o op, fd int, tag uint32, p []byte) {
	e := l.sqe()
	e.prep(iouSend, fd, uintptr(unsafe.Pointer(&p[0])), uint32(len(p)), 0)
	e.opFlags = unix.MSG_NOSIGNAL
	e.userData = userData(o, c.slot, tag)
	c.sends++
	l.sending++
}

// recvClient arms a multishot recv: one completion per chunk until EOF, ENOBUFS or cancel.
func (l *uloop) recvClient(c *uconn) {
	e := l.sqe()
	e.prep(iouRecv, c.cfd, 0, 0, 0)
	e.ioprio = recvMultishot
	e.flags = sqeBufferSelect
	e.bufGroup = clientGroup
	e.userData = userData(opCRecv, c.slot, c.tag)
	c.cRecv = true
}

// recvUpstream arms one recv capped to the session's free space, so a completion always fits.
// Single-shot: a pooled upstream fd must have nothing armed when another conn picks it up.
func (l *uloop) recvUpstream(c *uconn) {
	n := len(c.s.upstreamReadBuf())
	if n > l.ub.size {
		n = l.ub.size
	}
	e := l.sqe()
	e.prep(iouRecv, c.ufd, 0, uint32(n), 0)
	e.flags = sqeBufferSelect
	e.bufGroup = upGroup
	e.userData = userData(opURecv, c.slot, c.utag)
	c.uRecv = true
}

func (l *uloop) cancelRecv(c *uconn) {
	l.cancel(userData(opCRecv, c.slot, c.tag))
	c.cCancel = true
}

// cancel stops the op issued with user data target.
func (l *uloop) cancel(target uint64) {
	e := l.sqe()
	e.prep(iouAsyncCancel, -1, 0, 0, 0)
	e.addr = target
	e.userData = userData(opIgnore, 0, 0)
}

// kill cancels every op still armed on fd and closes it, both through the ring so they run after
// any SQE already queued for fd. Both run inline (IORING_OP_SHUTDOWN would go to an io-wq thread).
func (l *uloop) kill(fd int, busy bool) {
	if busy {
		e := l.sqe()
		e.prep(iouAsyncCancel, fd, 0, 0, 0)
		e.opFlags = cancelFd | cancelAll
		e.userData = userData(opIgnore, 0, 0)
	}
	e := l.sqe()
	e.prep(iouClose, fd, 0, 0, 0)
	e.userData = userData(opIgnore, 0, 0)
}

func (l *uloop) starve(c *uconn, client bool) {
	if !c.cStarved && !c.uStarved {
		l.starved = append(l.starved, c)
	}
	if client {
		c.cStarved = true
	} else {
		c.uStarved = true
	}
}

// feedStarved re-arms recvs that hit ENOBUFS once buffers have come back (or on the tick).
func (l *uloop) feedStarved(force bool) {
	gave := l.cb.gave + l.ub.gave
	if len(l.starved) == 0 || (!force && gave == l.fedAt) {
		return
	}
	l.fedAt = gave
	for _, c := range l.starved {
		c.cStarved, c.uStarved = false, false
		if c.closed {
			l.maybeFree(c)
		} else {
			l.arm(c)
		}
	}
	clear(l.starved)
	l.starved = l.starved[:0]
}

func (l *uloop) armWake() {
	e := l.sqe()
	e.prep(iouRead, l.evfd, uintptr(unsafe.Pointer(&l.wakeBuf[0])), 8, 0)
	e.userData = userData(opWake, 0, 0)
}

func (l *uloop) wake() error {
	_, err := unix.Write(l.evfd, l.one[:])
	return err
}

func (l *uloop) armAccept() {
	if l.ln == nil || l.draining {
		return
	}
	e := l.sqe()
	e.prep(iouAccept, l.ln.fd, 0, 0, 0)
	e.ioprio = acceptMultishot
	e.opFlags = unix.SOCK_NONBLOCK | unix.SOCK_CLOEXEC
	e.userData = userData(opAccept, 0, 0)
	l.accepting = true
}

func (l *uloop) accepted(res int32, flags uint32) {
	more := flags&cqeFMore != 0
	if !more {
		l.accepting = false
	}
	if res < 0 {
		if !l.draining && res != -int32(unix.ECANCELED) {
			// EMFILE and friends end the multishot; the tick re-arms it.
			slog.Warn("accept failed, retrying on the next tick", "loop", l.idx, "error", unix.Errno(-res))
		}
		return
	}
	if !more {
		l.armAccept()
	}
	if l.draining {
		l.kill(int(res), false)
		return
	}
	c := l.e.pool.Get().(*uconn)
	c.s.reset(l.now)
	c.cfd, c.ufd = int(res), -1
	c.tag = l.next()
	c.sends = 0
	c.cRecv, c.cCancel, c.cEOF, c.cSend, c.uRecv, c.uSend = false, false, false, false, false, false
	c.connecting, c.cStarved, c.uStarved, c.resolving, c.closed = false, false, false, false, false
	c.parked = c.parked[:0]
	if n := len(l.free); n > 0 {
		c.slot = l.free[n-1]
		l.free = l.free[:n-1]
		l.slots[c.slot] = c
	} else {
		c.slot = int32(len(l.slots))
		l.slots = append(l.slots, c)
	}
	l.live++
	l.recvClient(c)
}

// connect attaches a pooled upstream connection or starts a dial through the ring.
func (l *uloop) connect(c *uconn) effect {
	c.utag = l.next()
	if !c.s.freshUpstream && len(l.idle) > 0 {
		up := l.idle[len(l.idle)-1]
		l.idle = l.idle[:len(l.idle)-1]
		c.ufd = up.fd
		return c.s.upstreamConnected(true, l.now)
	}
	fd, err := socket(l.upFamily)
	if err != nil {
		return c.s.upstreamFailed(l.now)
	}
	unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_NODELAY, 1)
	e := l.sqe()
	e.prep(iouConnect, fd, uintptr(unsafe.Pointer(&l.upAddr)), 0, uint64(l.upLen))
	e.userData = userData(opConnect, c.slot, c.utag)
	c.ufd, c.connecting = fd, true
	return 0
}

// detach drops the upstream: back to the pool if reusable and idle, else shut and closed.
// Ops still in flight on it carry the old tag and are ignored when they complete.
func (l *uloop) detach(c *uconn) {
	fd := c.ufd
	if fd < 0 {
		return
	}
	busy := c.connecting || c.uRecv || c.uSend
	if c.s.upReusable && !busy && !l.draining && len(l.idle) < maxIdlePerLoop {
		l.idle = append(l.idle, idleUpstream{fd: fd, since: l.now})
	} else {
		l.kill(fd, busy)
	}
	c.ufd = -1
	c.connecting, c.uRecv, c.uSend = false, false, false
	c.utag = l.next()
}

func (l *uloop) closeConn(c *uconn) {
	if c.closed {
		return
	}
	c.s.abandon()
	l.detach(c)
	l.kill(c.cfd, true) // the multishot recv is usually armed
	c.cfd = -1
	c.closed = true
	for _, p := range c.parked {
		l.cb.giveBack(p.bid)
	}
	c.parked = c.parked[:0]
	l.live--
	l.maybeFree(c)
}

// maybeFree returns a closed conn to the pool once nothing can touch its memory.
func (l *uloop) maybeFree(c *uconn) {
	if !c.closed || c.slot < 0 || c.sends > 0 || c.resolving || c.cStarved || c.uStarved {
		return
	}
	l.slots[c.slot] = nil
	l.free = append(l.free, c.slot)
	c.slot = -1
	l.e.putConn(c)
}

func (l *uloop) resolve(c *uconn) {
	c.resolving = true
	gen := c.s.gen
	l.e.lookup(c.s.evalCtx, func(d policy.PolicyDecision) {
		l.in.post(result[*uconn]{c: c, gen: gen, d: d}, l.wake)
	})
}

func (l *uloop) requestDrain() { l.in.requestDrain(l.wake) }

func (l *uloop) takeResolved() {
	q := l.in.take()
	for i := range q {
		c := q[i].c
		c.resolving = false
		switch {
		case c.closed:
			l.maybeFree(c)
		case c.s.gen == q[i].gen:
			l.drive(c, c.s.policyResolved(q[i].d, l.now))
		}
	}
	l.in.done(q)
}

func (l *uloop) beginDrain() {
	l.draining = true
	l.deadline = l.now + int64(l.e.grace)
	l.stopListening()
	for _, up := range l.idle {
		l.kill(up.fd, false)
	}
	l.idle = l.idle[:0]
	for _, c := range l.slots {
		if c != nil && !c.closed {
			l.drive(c, c.s.drain())
		}
	}
}

func (l *uloop) stopListening() {
	if l.ln == nil {
		return
	}
	if l.accepting {
		l.cancel(userData(opAccept, 0, 0))
	}
	if l.ln.refs.Add(-1) == 0 {
		l.kill(l.ln.fd, false)
	}
	l.ln = nil
}

func (l *uloop) tick() {
	for _, c := range l.slots {
		if c != nil && !c.closed {
			if fx := c.s.tick(l.now); fx != 0 {
				l.drive(c, fx)
			}
		}
	}
	keep := l.idle[:0]
	for _, up := range l.idle {
		if l.now-up.since > int64(idleUpstreamTTL) {
			l.kill(up.fd, false)
		} else {
			keep = append(keep, up)
		}
	}
	l.idle = keep
	if !l.accepting {
		l.armAccept()
	}
}

// shutdown closes what the drain left, then waits (briefly) for sends that still read session
// memory before the ring goes away.
func (l *uloop) shutdown() {
	l.stopListening()
	for _, c := range l.slots {
		if c != nil && !c.closed {
			l.closeConn(c)
		}
	}
	for _, up := range l.idle {
		l.kill(up.fd, false)
	}
	l.idle = nil
	l.ring.enter(nil)
	for deadline := time.Now().Add(time.Second); l.sending > 0 && time.Now().Before(deadline); {
		l.ring.enter(&l.ts)
		l.reap()
	}
	l.closeRing()
}
