//go:build darwin

package engine

import (
	"errors"

	"golang.org/x/sys/unix"
)

var candidates = []candidate{
	{name: "kqueue", build: func(cfg Config) (Engine, error) { return newReactor("kqueue", cfg, newKqueue) }},
}

// macOS SO_REUSEPORT does not spread connections, so every loop watches one shared listener.
const reusePortBalances = false

const wakeIdent = 0

// kqueuePoller keeps a read and a write filter per fd and enables or disables them. Filters are
// level-triggered; an EVFILT_USER event wakes it from other goroutines.
type kqueuePoller struct {
	kq      int
	raw     []unix.Kevent_t
	changes [2]unix.Kevent_t
	trigger [1]unix.Kevent_t
	ts      unix.Timespec
}

func newKqueue() (poller, error) {
	kq, err := unix.Kqueue()
	if err != nil {
		return nil, err
	}
	unix.CloseOnExec(kq)
	p := &kqueuePoller{kq: kq, raw: make([]unix.Kevent_t, maxEvents)}
	p.trigger[0] = unix.Kevent_t{Ident: wakeIdent, Filter: unix.EVFILT_USER, Flags: unix.EV_ADD | unix.EV_CLEAR}
	if _, err := unix.Kevent(kq, p.trigger[:], nil, nil); err != nil {
		unix.Close(kq)
		return nil, err
	}
	p.trigger[0] = unix.Kevent_t{Ident: wakeIdent, Filter: unix.EVFILT_USER, Fflags: unix.NOTE_TRIGGER}
	return p, nil
}

func onOff(on bool) uint16 {
	if on {
		return unix.EV_ENABLE
	}
	return unix.EV_DISABLE
}

func (p *kqueuePoller) add(fd int, in interest) error {
	p.changes[0] = unix.Kevent_t{Ident: uint64(fd), Filter: unix.EVFILT_READ, Flags: unix.EV_ADD | onOff(in&wantR != 0)}
	p.changes[1] = unix.Kevent_t{Ident: uint64(fd), Filter: unix.EVFILT_WRITE, Flags: unix.EV_ADD | onOff(in&wantW != 0)}
	_, err := unix.Kevent(p.kq, p.changes[:], nil, nil)
	return err
}

func (p *kqueuePoller) mod(fd int, old, in interest) error {
	n := 0
	if (old^in)&wantR != 0 {
		p.changes[n] = unix.Kevent_t{Ident: uint64(fd), Filter: unix.EVFILT_READ, Flags: onOff(in&wantR != 0)}
		n++
	}
	if (old^in)&wantW != 0 {
		p.changes[n] = unix.Kevent_t{Ident: uint64(fd), Filter: unix.EVFILT_WRITE, Flags: onOff(in&wantW != 0)}
		n++
	}
	if n == 0 {
		return nil
	}
	_, err := unix.Kevent(p.kq, p.changes[:n], nil, nil)
	return err
}

func (p *kqueuePoller) del(fd int) error {
	p.changes[0] = unix.Kevent_t{Ident: uint64(fd), Filter: unix.EVFILT_READ, Flags: unix.EV_DELETE}
	p.changes[1] = unix.Kevent_t{Ident: uint64(fd), Filter: unix.EVFILT_WRITE, Flags: unix.EV_DELETE}
	_, err := unix.Kevent(p.kq, p.changes[:], nil, nil)
	return err
}

func (p *kqueuePoller) wait(out []pollEvent, timeoutMs int) (int, error) {
	p.ts = unix.NsecToTimespec(int64(timeoutMs) * 1e6)
	n, err := unix.Kevent(p.kq, nil, p.raw[:len(out)], &p.ts)
	if err != nil {
		return 0, err
	}
	for i := 0; i < n; i++ {
		e := &p.raw[i]
		switch e.Filter {
		case unix.EVFILT_USER:
			out[i] = pollEvent{wake: true}
		case unix.EVFILT_READ:
			out[i] = pollEvent{fd: int32(e.Ident), r: true}
		default:
			out[i] = pollEvent{fd: int32(e.Ident), w: true}
		}
	}
	return n, nil
}

func (p *kqueuePoller) wake() error {
	_, err := unix.Kevent(p.kq, p.trigger[:], nil, nil)
	return err
}

func (p *kqueuePoller) ackWake() {} // EV_CLEAR resets it

func (p *kqueuePoller) close() error { return unix.Close(p.kq) }

func socket(domain int) (int, error) {
	fd, err := unix.Socket(domain, unix.SOCK_STREAM, 0)
	if err != nil {
		return -1, err
	}
	if err := prepare(fd); err != nil {
		unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

// prepare does what SOCK_NONBLOCK|SOCK_CLOEXEC do on Linux, and turns SIGPIPE into EPIPE.
func prepare(fd int) error {
	unix.CloseOnExec(fd)
	if err := unix.SetNonblock(fd, true); err != nil {
		return err
	}
	return unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_NOSIGPIPE, 1)
}

func acceptConn(lfd int) (int, error) {
	fd, _, err := unix.Accept(lfd)
	if err != nil {
		return -1, err
	}
	if err := prepare(fd); err != nil {
		unix.Close(fd)
		return -1, unix.ECONNABORTED
	}
	unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_NODELAY, 1)
	return fd, nil
}

var errNoAffinity = errors.New("thread affinity is not available on macOS")

func allowedCPUs() ([]int, error) { return nil, errNoAffinity }

func pinThread(int) error { return errNoAffinity }
