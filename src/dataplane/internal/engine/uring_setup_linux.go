//go:build linux

package engine

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Probing, construction and ring setup for the io_uring engine. Runs once, off the hot path.

// DEFER_TASKRUN (kernel 6.1) runs completions only when the owning thread enters the ring, so
// nothing interrupts a loop between batches; it requires SINGLE_ISSUER.
const ringFlags = setupSingleIssuer | setupDeferTaskrun | setupSubmitAll

// uringProbe is swapped in tests to play a kernel or sandbox without io_uring.
var uringProbe = probeUring

// probeUring builds a throwaway ring with the real flags and checks every op the loop uses.
// Failures here (ENOSYS/EPERM under seccomp, EINVAL before 6.1) let "auto" fall back to epoll.
func probeUring() error {
	runtime.LockOSThread() // a SINGLE_ISSUER ring only answers the thread that made it
	defer runtime.UnlockOSThread()
	r, err := newRing(8, ringFlags)
	if err != nil {
		return fmt.Errorf("io_uring_setup: %w", err)
	}
	defer r.close()
	if r.features&featExtArg == 0 {
		return errors.New("io_uring_enter has no EXT_ARG")
	}
	if err := r.supports(iouAccept, iouRecv, iouSend, iouConnect, iouRead, iouClose, iouAsyncCancel); err != nil {
		return err
	}
	var b bufRing
	defer b.free()
	return b.setup(r, 0, 1, 64)
}

// newUring binds the listeners and eventfds. Rings are created later, each on its loop thread.
func newUring(cfg Config) (_ Engine, err error) {
	if err := uringProbe(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnsupported, err)
	}
	up, err := resolveUpstream(cfg.Upstream)
	if err != nil {
		return nil, err
	}
	lns, port, err := listen(cfg.Port, cfg.Loops)
	if err != nil {
		return nil, err
	}
	e := &uringEngine{base: newBase(cfg), addr: fmt.Sprintf("0.0.0.0:%d", port)}
	defer func() {
		if err != nil {
			e.cancel()
			for _, l := range e.loops {
				unix.Close(l.evfd)
			}
			for _, ln := range lns {
				unix.Close(ln.fd)
			}
		}
	}()
	e.pool.New = func() any {
		return &uconn{s: newSession(&e.cfg), cfd: -1, ufd: -1, slot: -1, parked: make([]parked, 0, parkLimit+2)}
	}
	for i := 0; i < cfg.Loops; i++ {
		// Blocking on purpose: io_uring answers a read on a non-blocking fd with EAGAIN instead of waiting.
		evfd, err := unix.Eventfd(0, unix.EFD_CLOEXEC)
		if err != nil {
			return nil, err
		}
		l := &uloop{e: e, idx: i, ln: lns[i%len(lns)], evfd: evfd,
			cqes: make([]cqe, maxEvents),
			ts:   unix.NsecToTimespec(int64(tickInterval))}
		l.one[0] = 1 // eventfd increment, host byte order
		l.setUpstream(up)
		e.loops = append(e.loops, l)
	}
	return e, nil
}

func (e *uringEngine) Run(ctx context.Context) error {
	return e.runLoops(ctx, len(e.loops),
		func(i int) error { return e.loops[i].run() },
		func(i int) { e.loops[i].requestDrain() })
}

func (l *uloop) setUpstream(sa unix.Sockaddr) {
	var port *uint16
	switch v := sa.(type) {
	case *unix.SockaddrInet4:
		raw := (*unix.RawSockaddrInet4)(unsafe.Pointer(&l.upAddr))
		raw.Family, raw.Addr, port = unix.AF_INET, v.Addr, &raw.Port
		l.upLen, l.upFamily = unix.SizeofSockaddrInet4, unix.AF_INET
		*(*[2]byte)(unsafe.Pointer(port)) = [2]byte{byte(v.Port >> 8), byte(v.Port)}
	case *unix.SockaddrInet6:
		raw := (*unix.RawSockaddrInet6)(unsafe.Pointer(&l.upAddr))
		raw.Family, raw.Addr, raw.Scope_id, port = unix.AF_INET6, v.Addr, v.ZoneId, &raw.Port
		l.upLen, l.upFamily = unix.SizeofSockaddrInet6, unix.AF_INET6
		*(*[2]byte)(unsafe.Pointer(port)) = [2]byte{byte(v.Port >> 8), byte(v.Port)}
	}
}

// open creates the ring and its two buffer groups. It must run on the loop's locked thread.
func (l *uloop) open() error {
	r, err := newRing(ringEntries, ringFlags)
	if err != nil {
		return fmt.Errorf("io_uring_setup: %w", err)
	}
	l.ring = r
	if err := l.cb.setup(r, clientGroup, ringClientBufs, ringClientBufSize); err != nil {
		return err
	}
	return l.ub.setup(r, upGroup, ringUpBufs, ringUpBufSize)
}

// enterFailed is the loop's only fatal error, kept here so the hot file has no error boxing.
func enterFailed(errno unix.Errno) error { return fmt.Errorf("io_uring_enter: %w", errno) }

// closeRing tears the ring down (cancelling whatever is still armed) and stops the wake handle.
func (l *uloop) closeRing() {
	if l.ring != nil {
		l.ring.close()
		l.ring = nil
	}
	l.cb.free()
	l.ub.free()
	l.in.stop(func() error { return unix.Close(l.evfd) })
}

func newRing(entries uint32, flags uint32) (*ring, error) {
	var p uringParams
	p.flags = flags
	fd, _, errno := unix.Syscall(unix.SYS_IO_URING_SETUP, uintptr(entries), uintptr(unsafe.Pointer(&p)), 0)
	if errno != 0 {
		return nil, errno
	}
	r := &ring{fd: int(fd), features: p.features}
	if err := r.mmap(&p); err != nil {
		r.close()
		return nil, err
	}
	return r, nil
}

func (r *ring) mmap(p *uringParams) (err error) {
	const prot, flags = unix.PROT_READ | unix.PROT_WRITE, unix.MAP_SHARED | unix.MAP_POPULATE
	sqSize := int(p.sqOff.array + p.sqEntries*4)
	cqSize := int(p.cqOff.cqes + p.cqEntries*uint32(unsafe.Sizeof(cqe{})))
	if p.features&featSingleMmap != 0 {
		sqSize = max(sqSize, cqSize)
	}
	if r.sqMem, err = unix.Mmap(r.fd, offSQRing, sqSize, prot, flags); err != nil {
		return err
	}
	cq := r.sqMem
	if p.features&featSingleMmap == 0 {
		if r.cqMem, err = unix.Mmap(r.fd, offCQRing, cqSize, prot, flags); err != nil {
			return err
		}
		cq = r.cqMem
	}
	if r.sqeMem, err = unix.Mmap(r.fd, offSQEs, int(p.sqEntries)*int(unsafe.Sizeof(sqe{})), prot, flags); err != nil {
		return err
	}
	at := func(b []byte, off uint32) *uint32 { return (*uint32)(unsafe.Pointer(&b[off])) }
	r.sqHead, r.sqTail = at(r.sqMem, p.sqOff.head), at(r.sqMem, p.sqOff.tail)
	r.sqMask, r.sqLen = *at(r.sqMem, p.sqOff.ringMask), *at(r.sqMem, p.sqOff.ringEntries)
	array := unsafe.Slice(at(r.sqMem, p.sqOff.array), r.sqLen)
	for i := range array {
		array[i] = uint32(i) // SQ slot i always holds SQE i
	}
	r.sqes = unsafe.Slice((*sqe)(unsafe.Pointer(&r.sqeMem[0])), r.sqLen)
	r.tail = atomic.LoadUint32(r.sqTail)
	r.cqHead, r.cqTail = at(cq, p.cqOff.head), at(cq, p.cqOff.tail)
	r.cqMask = *at(cq, p.cqOff.ringMask)
	r.cqes = unsafe.Slice((*cqe)(unsafe.Pointer(&cq[p.cqOff.cqes])), *at(cq, p.cqOff.ringEntries))
	r.arg.sigmaskSz = 8 // _NSIG/8; no mask is passed
	return nil
}

func (r *ring) close() {
	for _, m := range [][]byte{r.sqeMem, r.cqMem, r.sqMem} {
		if m != nil {
			unix.Munmap(m)
		}
	}
	r.sqeMem, r.cqMem, r.sqMem = nil, nil, nil
	unix.Close(r.fd)
}

func (r *ring) register(op uintptr, arg unsafe.Pointer, n uintptr) error {
	if _, _, errno := unix.Syscall6(unix.SYS_IO_URING_REGISTER, uintptr(r.fd), op, uintptr(arg), n, 0, 0); errno != 0 {
		return errno
	}
	return nil
}

type probeOp struct {
	op, _ uint8
	flags uint16
	_     uint32
}

type uringProbeResult struct {
	lastOp, opsLen uint8
	_              uint16
	_              [3]uint32
	ops            [256]probeOp
}

func (r *ring) supports(ops ...uint8) error {
	var p uringProbeResult
	if err := r.register(registerProbe, unsafe.Pointer(&p), uintptr(len(p.ops))); err != nil {
		return fmt.Errorf("probe: %w", err)
	}
	for _, op := range ops {
		if op > p.lastOp || p.ops[op].flags&probeOpSupported == 0 {
			return fmt.Errorf("opcode %d not supported", op)
		}
	}
	return nil
}

type bufReg struct {
	ringAddr    uint64
	ringEntries uint32
	bgid        uint16
	flags       uint16
	_           [3]uint64
}

// setup registers n buffers of size bytes as group gid (kernel 5.19+). n is a power of two.
func (b *bufRing) setup(r *ring, gid, n, size int) error {
	mem, err := unix.Mmap(-1, 0, n*int(unsafe.Sizeof(bufRingEntry{})), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANON|unix.MAP_PRIVATE)
	if err != nil {
		return fmt.Errorf("buffer ring %d: %w", gid, err)
	}
	reg := bufReg{ringAddr: uint64(uintptr(unsafe.Pointer(&mem[0]))), ringEntries: uint32(n), bgid: uint16(gid)}
	if err := r.register(registerPbufRing, unsafe.Pointer(&reg), 1); err != nil {
		unix.Munmap(mem)
		return fmt.Errorf("buffer ring %d: %w", gid, err)
	}
	b.ringMem, b.entries = mem, unsafe.Slice((*bufRingEntry)(unsafe.Pointer(&mem[0])), n)
	b.mask, b.size, b.tail = uint16(n-1), size, 0
	b.mem = make([]byte, n*size)
	for i := 0; i < n; i++ {
		b.giveBack(uint16(i))
	}
	b.publish()
	b.gave = 0
	return nil
}

// free unmaps our view of the ring. The kernel pinned the pages at registration, so this is
// safe even while the ring is still being torn down.
func (b *bufRing) free() {
	if b.ringMem != nil {
		unix.Munmap(b.ringMem)
	}
	b.ringMem, b.entries = nil, nil
}
