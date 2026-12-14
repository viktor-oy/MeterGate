//go:build linux || darwin

package engine

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// Construction and lifecycle: everything here runs once per engine, off the hot path.

// newReactor binds the listeners and creates one poller per loop. Nothing runs until Run.
func newReactor(name string, cfg Config, newPoller func() (poller, error)) (_ *reactor, err error) {
	up, err := resolveUpstream(cfg.Upstream)
	if err != nil {
		return nil, err
	}
	r := &reactor{
		name:  name,
		cfg:   sessionConfig{gate: &gate{policy: cfg.Policy, keyHeader: cfg.KeyHeader}, timeouts: sessionTimeouts(cfg)},
		pin:   cfg.PinCPUs,
		grace: cfg.Grace,
		epoch: time.Now(),
	}
	r.pool.New = func() any { return &conn{s: newSession(&r.cfg), cfd: -1, ufd: -1} }
	if r.pin {
		if r.cpus, err = allowedCPUs(); err != nil {
			slog.Warn("IO_PIN_CPUS ignored", "reason", err)
			r.pin = false
		}
	}

	lns, port, err := listen(cfg.Port, cfg.Loops)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			r.closeAll(lns)
		}
	}()
	r.addr = fmt.Sprintf("0.0.0.0:%d", port)

	for i := 0; i < cfg.Loops; i++ {
		p, err := newPoller()
		if err != nil {
			return nil, err
		}
		l := &loop{r: r, idx: i, p: p, upstream: cloneSockaddr(up),
			fds: make([]fdRef, initialFdTable), events: make([]pollEvent, maxEvents), closing: make([]int, 0, maxEvents)}
		r.loops = append(r.loops, l)
		l.ln = lns[i%len(lns)]
		if err := p.add(l.ln.fd, wantR); err != nil {
			return nil, err
		}
		l.track(l.ln.fd, kindListener, nil)
	}
	return r, nil
}

func (r *reactor) closeAll(lns []*listener) {
	for _, l := range r.loops {
		l.p.close()
	}
	for _, ln := range lns {
		unix.Close(ln.fd)
	}
}

// Run starts every loop on its own locked OS thread and returns once they have drained.
func (r *reactor) Run(ctx context.Context) error {
	r.baseCtx, r.cancel = context.WithCancel(context.Background())
	errc := make(chan error, len(r.loops))
	var wg sync.WaitGroup
	for _, l := range r.loops {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := l.run(); err != nil {
				errc <- fmt.Errorf("loop %d: %w", l.idx, err)
			}
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()

	var err error
	select {
	case <-ctx.Done():
	case err = <-errc: // one loop died: drain the rest
	case <-done:
	}
	for _, l := range r.loops {
		l.requestDrain()
	}
	<-done
	r.cancel()
	r.resolve.Wait()
	if err == nil {
		select {
		case err = <-errc:
		default:
		}
	}
	return err
}

// resolveUpstream turns host:port into a socket address once, at startup. IPv4 is preferred.
func resolveUpstream(hostport string) (unix.Sockaddr, error) {
	addr, err := net.ResolveTCPAddr("tcp4", hostport)
	if err != nil {
		if addr, err = net.ResolveTCPAddr("tcp", hostport); err != nil {
			return nil, fmt.Errorf("upstream %q: %w", hostport, err)
		}
	}
	if ip4 := addr.IP.To4(); ip4 != nil {
		sa := &unix.SockaddrInet4{Port: addr.Port}
		copy(sa.Addr[:], ip4)
		return sa, nil
	}
	sa := &unix.SockaddrInet6{Port: addr.Port}
	copy(sa.Addr[:], addr.IP.To16())
	return sa, nil
}

func cloneSockaddr(sa unix.Sockaddr) unix.Sockaddr {
	switch v := sa.(type) {
	case *unix.SockaddrInet4:
		c := *v
		return &c
	case *unix.SockaddrInet6:
		c := *v
		return &c
	}
	return sa
}

// listen binds n SO_REUSEPORT sockets where the kernel spreads connections (Linux),
// or one shared socket (macOS, whose SO_REUSEPORT does not balance).
func listen(port, loops int) ([]*listener, int, error) {
	n := 1
	if reusePortBalances {
		n = loops
		// SO_REUSEPORT would let us join a port another process already serves; a plain bind
		// fails fast instead.
		if port != 0 {
			fd, err := listenSocket(port, false)
			if err != nil {
				return nil, 0, fmt.Errorf("listen on :%d: %w", port, err)
			}
			unix.Close(fd)
		}
	}
	var lns []*listener
	for i := 0; i < n; i++ {
		fd, err := listenSocket(port, reusePortBalances)
		if err != nil {
			for _, ln := range lns {
				unix.Close(ln.fd)
			}
			return nil, 0, fmt.Errorf("listen on :%d: %w", port, err)
		}
		if port == 0 { // the rest join the port the kernel picked
			sa, _ := unix.Getsockname(fd)
			if v, ok := sa.(*unix.SockaddrInet4); ok {
				port = v.Port
			}
		}
		ln := &listener{fd: fd}
		ln.refs.Store(int32(loops / n))
		lns = append(lns, ln)
	}
	return lns, port, nil
}

func listenSocket(port int, reusePort bool) (int, error) {
	fd, err := socket(unix.AF_INET)
	if err != nil {
		return -1, err
	}
	if err = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); err == nil && reusePort {
		err = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
	}
	if err == nil {
		err = unix.Bind(fd, &unix.SockaddrInet4{Port: port})
	}
	if err == nil {
		err = unix.Listen(fd, 4096) // capped by net.core.somaxconn
	}
	if err != nil {
		unix.Close(fd)
		return -1, err
	}
	return fd, nil
}
