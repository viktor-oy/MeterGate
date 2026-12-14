//go:build linux

package engine

import (
	"errors"

	"golang.org/x/sys/unix"
)

// "auto" tries io_uring first and falls back to epoll when the kernel or sandbox refuses it.
var candidates = []candidate{
	{name: "io_uring", build: newUring},
	{name: "epoll", build: func(cfg Config) (Engine, error) { return newReactor("epoll", cfg, newEpoll) }},
}

// The kernel hashes connections across SO_REUSEPORT sockets, so each loop gets its own listener.
const reusePortBalances = true

// epollPoller is level-triggered; an eventfd wakes it from other goroutines.
type epollPoller struct {
	epfd, evfd int
	raw        []unix.EpollEvent
	ev         unix.EpollEvent
	one        [8]byte
	sink       [8]byte
}

func newEpoll() (poller, error) {
	epfd, err := unix.EpollCreate1(unix.EPOLL_CLOEXEC)
	if err != nil {
		return nil, err
	}
	evfd, err := unix.Eventfd(0, unix.EFD_NONBLOCK|unix.EFD_CLOEXEC)
	if err != nil {
		unix.Close(epfd)
		return nil, err
	}
	p := &epollPoller{epfd: epfd, evfd: evfd, raw: make([]unix.EpollEvent, maxEvents)}
	p.one[0] = 1 // eventfd counter increment, host byte order (little-endian on amd64/arm64)
	if err := p.add(evfd, wantR); err != nil {
		p.close()
		return nil, err
	}
	return p, nil
}

func epollBits(in interest) uint32 {
	var e uint32
	if in&wantR != 0 {
		e |= unix.EPOLLIN
	}
	if in&wantW != 0 {
		e |= unix.EPOLLOUT
	}
	return e
}

func (p *epollPoller) add(fd int, in interest) error {
	p.ev = unix.EpollEvent{Events: epollBits(in), Fd: int32(fd)}
	return unix.EpollCtl(p.epfd, unix.EPOLL_CTL_ADD, fd, &p.ev)
}

func (p *epollPoller) mod(fd int, _, in interest) error {
	p.ev = unix.EpollEvent{Events: epollBits(in), Fd: int32(fd)}
	return unix.EpollCtl(p.epfd, unix.EPOLL_CTL_MOD, fd, &p.ev)
}

func (p *epollPoller) del(fd int) error {
	return unix.EpollCtl(p.epfd, unix.EPOLL_CTL_DEL, fd, &p.ev)
}

func (p *epollPoller) wait(out []pollEvent, timeoutMs int) (int, error) {
	n, err := unix.EpollWait(p.epfd, p.raw[:len(out)], timeoutMs)
	if err != nil {
		return 0, err
	}
	for i := 0; i < n; i++ {
		e := &p.raw[i]
		if int(e.Fd) == p.evfd {
			out[i] = pollEvent{wake: true}
			continue
		}
		out[i] = pollEvent{
			fd:  e.Fd,
			r:   e.Events&unix.EPOLLIN != 0,
			w:   e.Events&unix.EPOLLOUT != 0,
			hup: e.Events&(unix.EPOLLHUP|unix.EPOLLERR) != 0,
		}
	}
	return n, nil
}

func (p *epollPoller) wake() error {
	_, err := unix.Write(p.evfd, p.one[:])
	return err
}

func (p *epollPoller) ackWake() { unix.Read(p.evfd, p.sink[:]) }

func (p *epollPoller) close() error {
	err := unix.Close(p.evfd)
	if e := unix.Close(p.epfd); err == nil {
		err = e
	}
	return err
}

func socket(domain int) (int, error) {
	return unix.Socket(domain, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
}

func acceptConn(lfd int) (int, error) {
	fd, _, err := unix.Accept4(lfd, unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC)
	if err != nil {
		return -1, err
	}
	unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_NODELAY, 1)
	return fd, nil
}

var errEmptyMask = errors.New("empty affinity mask")

// allowedCPUs is the affinity mask the process started with (a container's cpuset included).
func allowedCPUs() ([]int, error) {
	var set unix.CPUSet
	if err := unix.SchedGetaffinity(0, &set); err != nil {
		return nil, err
	}
	var cpus []int
	for i := 0; i < len(set)*64; i++ {
		if set.IsSet(i) {
			cpus = append(cpus, i)
		}
	}
	if len(cpus) == 0 {
		return nil, errEmptyMask
	}
	return cpus, nil
}

// pinThread binds the calling OS thread to one CPU.
func pinThread(cpu int) error {
	var set unix.CPUSet
	set.Set(cpu)
	return unix.SchedSetaffinity(0, &set)
}
