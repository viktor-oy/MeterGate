//go:build linux || darwin

package engine

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/policy"
)

// How loops hear from other goroutines: off-loop policy lookups post their result to the
// loop's inbox and wake it.

// clock is monotonic nanoseconds since the engine was built.
func (b *base) clock() int64 { return int64(time.Since(b.epoch)) }

// lookup runs a policy evaluation that may hit Redis off the loop and hands the decision to
// deliver. Only L1 misses take this path.
func (b *base) lookup(ec policy.EvaluationContext, deliver func(policy.PolicyDecision)) {
	b.resolve.Add(1)
	go func() {
		defer b.resolve.Done()
		ctx, cancel := context.WithTimeout(b.baseCtx, resolveTimeout)
		d := b.cfg.gate.resolve(ctx, ec)
		cancel()
		deliver(d)
	}()
}

// unauthorized reports the peer of client fd, which was just answered 401.
func (b *base) unauthorized(fd int) {
	if b.denied == nil {
		return
	}
	if ip, ok := peerIP(fd); ok {
		b.denied(ip)
	}
}

type result[C any] struct {
	c   C
	gen uint32
	d   policy.PolicyDecision
}

// inbox carries results from other goroutines to a loop thread. Wakes are coalesced: a loop
// that was already woken is not woken again until it has looked at the queue.
type inbox[C any] struct {
	drainReq atomic.Bool
	woken    atomic.Bool
	mu       sync.Mutex // guards queue, stopped and the wake handle
	queue    []result[C]
	spare    []result[C]
	stopped  bool
}

func (b *inbox[C]) post(r result[C], wake func() error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopped {
		return
	}
	b.queue = append(b.queue, r)
	if !b.woken.Swap(true) {
		wake()
	}
}

func (b *inbox[C]) requestDrain(wake func() error) {
	b.drainReq.Store(true)
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.stopped && !b.woken.Swap(true) {
		wake()
	}
}

// take is called by the loop after a wake. Hand the slice back with done.
func (b *inbox[C]) take() []result[C] {
	b.woken.Store(false)
	b.mu.Lock()
	q := b.queue
	b.queue = b.spare
	b.mu.Unlock()
	return q
}

func (b *inbox[C]) done(q []result[C]) {
	clear(q)
	b.spare = q[:0]
}

// stop runs closeWake once no goroutine can wake the loop any more.
func (b *inbox[C]) stop(closeWake func() error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stopped = true
	b.queue = nil
	closeWake()
}
