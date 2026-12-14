//go:build linux

package engine

import (
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/unix"
)

// A minimal io_uring binding over raw syscalls, covering only what the loop uses. Layouts follow
// include/uapi/linux/io_uring.h. Little-endian only (amd64, arm64): see bufRing.publish.

const (
	iouAccept      uint8 = 13
	iouAsyncCancel uint8 = 14
	iouConnect     uint8 = 16
	iouClose       uint8 = 19
	iouRead        uint8 = 22
	iouSend        uint8 = 26
	iouRecv        uint8 = 27

	setupSubmitAll    = 1 << 7
	setupSingleIssuer = 1 << 12
	setupDeferTaskrun = 1 << 13

	featSingleMmap = 1 << 0
	featExtArg     = 1 << 8

	enterGetEvents = 1 << 0
	enterExtArg    = 1 << 3

	sqeBufferSelect = 1 << 5
	acceptMultishot = 1 << 0 // sqe.ioprio
	recvMultishot   = 1 << 1 // sqe.ioprio

	cancelAll = 1 << 0 // sqe.opFlags of an async cancel
	cancelFd  = 1 << 1

	cqeFBuffer     = 1 << 0
	cqeFMore       = 1 << 1
	cqeBufferShift = 16

	offSQRing = 0
	offCQRing = 0x8000000
	offSQEs   = 0x10000000

	registerProbe    = 8
	registerPbufRing = 22
	probeOpSupported = 1 << 0
)

type sqe struct {
	opcode      uint8
	flags       uint8
	ioprio      uint16
	fd          int32
	off         uint64 // also addr2
	addr        uint64
	len         uint32
	opFlags     uint32 // msg_flags, accept_flags, cancel_flags...
	userData    uint64
	bufGroup    uint16
	personality uint16
	spliceFdIn  int32
	addr3       uint64
	_           uint64
}

type cqe struct {
	userData uint64
	res      int32
	flags    uint32
}

type sqOffsets struct {
	head, tail, ringMask, ringEntries, flags, dropped, array, resv1 uint32
	userAddr                                                        uint64
}

type cqOffsets struct {
	head, tail, ringMask, ringEntries, overflow, cqes, flags, resv1 uint32
	userAddr                                                        uint64
}

type uringParams struct {
	sqEntries, cqEntries, flags, sqThreadCPU, sqThreadIdle, features, wqFd uint32
	resv                                                                   [3]uint32
	sqOff                                                                  sqOffsets
	cqOff                                                                  cqOffsets
}

type geteventsArg struct {
	sigmask   uint64
	sigmaskSz uint32
	_         uint32
	ts        uint64
}

type ring struct {
	fd       int
	features uint32
	sqMem    []byte
	cqMem    []byte // nil when the kernel maps both rings at once
	sqeMem   []byte

	sqHead, sqTail *uint32
	sqMask, sqLen  uint32
	sqes           []sqe
	tail           uint32 // next SQE to hand out; the kernel sees it on enter

	cqHead, cqTail *uint32
	cqMask         uint32
	cqes           []cqe

	arg geteventsArg
}

// get returns a zeroed SQE, or nil when the submission queue is full.
func (r *ring) get() *sqe {
	if r.tail-atomic.LoadUint32(r.sqHead) >= r.sqLen {
		return nil
	}
	e := &r.sqes[r.tail&r.sqMask]
	r.tail++
	*e = sqe{}
	return e
}

func (e *sqe) prep(op uint8, fd int, addr uintptr, n uint32, off uint64) {
	e.opcode, e.fd, e.addr, e.len, e.off = op, int32(fd), uint64(addr), n, off
}

// enter submits queued SQEs and runs pending completions (DEFER_TASKRUN only runs them here).
// With ts set it also waits, up to ts, for a completion if none is ready. 0 means success.
func (r *ring) enter(ts *unix.Timespec) unix.Errno {
	atomic.StoreUint32(r.sqTail, r.tail)
	submit := r.tail - atomic.LoadUint32(r.sqHead)
	flags, min, arg, argSz := uintptr(enterGetEvents), uintptr(0), uintptr(0), uintptr(0)
	if ts != nil && r.ready() == 0 {
		r.arg.ts = uint64(uintptr(unsafe.Pointer(ts)))
		flags |= enterExtArg
		min, arg, argSz = 1, uintptr(unsafe.Pointer(&r.arg)), unsafe.Sizeof(r.arg)
	}
	_, _, errno := unix.Syscall6(unix.SYS_IO_URING_ENTER, uintptr(r.fd), uintptr(submit), min, flags, arg, argSz)
	return errno
}

func (r *ring) ready() uint32 { return atomic.LoadUint32(r.cqTail) - *r.cqHead }

// reap copies out up to len(out) completions and returns their slots to the kernel.
func (r *ring) reap(out []cqe) int {
	head := *r.cqHead
	tail := atomic.LoadUint32(r.cqTail)
	n := 0
	for ; head != tail && n < len(out); head, n = head+1, n+1 {
		out[n] = r.cqes[head&r.cqMask]
	}
	atomic.StoreUint32(r.cqHead, head)
	return n
}

// bufRingEntry is struct io_uring_buf. Entry 0's last field doubles as the ring tail.
type bufRingEntry struct {
	addr uint64
	len  uint32
	bid  uint16
	_    uint16
}
