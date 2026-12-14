//go:build linux || darwin

package engine

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"sync"
	"time"
)

// Construction and run/drain lifecycle shared by every engine. Runs once, off the hot path.

const resolveTimeout = 3 * time.Second // L1-miss lookup, Redis included

type base struct {
	cfg     sessionConfig
	grace   time.Duration
	epoch   time.Time
	pin     bool
	cpus    []int
	denied  func(netip.Addr)
	baseCtx context.Context
	cancel  context.CancelFunc
	resolve sync.WaitGroup
}

func newBase(cfg Config) *base {
	b := &base{
		cfg:    sessionConfig{gate: &gate{limiter: cfg.Overload, policy: cfg.Policy, keyHeader: cfg.KeyHeader}, timeouts: sessionTimeouts(cfg)},
		grace:  cfg.Grace,
		epoch:  time.Now(),
		pin:    cfg.PinCPUs,
		denied: cfg.Unauthorized,
	}
	b.cfg.clock = b.clock
	b.baseCtx, b.cancel = context.WithCancel(context.Background())
	if b.pin {
		var err error
		if b.cpus, err = allowedCPUs(); err != nil {
			slog.Warn("IO_PIN_CPUS ignored", "reason", err)
			b.pin = false
		}
	}
	return b
}

// runLoops runs loop i with run(i) on its own goroutine until ctx is cancelled or a loop fails,
// then asks every loop to drain and waits for all of them and for pending lookups.
func (b *base) runLoops(ctx context.Context, n int, run func(int) error, drain func(int)) error {
	errc := make(chan error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := run(i); err != nil {
				errc <- fmt.Errorf("loop %d: %w", i, err)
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
	for i := 0; i < n; i++ {
		drain(i)
	}
	<-done
	b.cancel()
	b.resolve.Wait()
	if err == nil {
		select {
		case err = <-errc:
		default:
		}
	}
	return err
}
