// Package overload sheds requests before they pile up on a slow upstream. An AIMD loop moves a
// concurrency limit: it shrinks when upstream latency rises well above its baseline or requests
// fail, and grows by one while the limit is being hit and the upstream stays healthy.
package overload

import (
	"context"
	"sync/atomic"
	"time"
)

const (
	Interval   = 100 * time.Millisecond
	minSamples = 8 // a window closes once it has this many latency samples (or a failure)
	backoff    = 0.9
	// The baseline is never taken below this, so jitter on a fast upstream is not congestion.
	minBaseline = 5 * time.Millisecond
	// The baseline drops to a faster window at once and drifts 1/64 of the way to a slower one.
	baselineDrift = 64
)

type Config struct {
	Max       int     // starting limit and ceiling
	Min       int     // floor
	Tolerance float64 // latency above baseline × Tolerance is congestion
}

// Limiter is shared by every event loop. The request path only touches atomics.
type Limiter struct {
	inflight  atomic.Int64
	limit     atomic.Int64
	shed      atomic.Uint64
	peak      atomic.Int64 // most requests in flight this window
	saturated atomic.Bool  // the limit was reached this window
	samples   atomic.Int64
	latency   atomic.Int64 // nanoseconds, summed over samples
	failures  atomic.Int64

	cfg      Config
	baseline time.Duration // Tick only
}

func New(cfg Config) *Limiter {
	l := &Limiter{cfg: cfg}
	l.limit.Store(int64(cfg.Max))
	return l
}

// Acquire takes a slot for a request about to be admitted; false means shed it.
func (l *Limiter) Acquire() bool {
	n, lim := l.inflight.Add(1), l.limit.Load()
	if n >= lim && !l.saturated.Load() {
		l.saturated.Store(true)
	}
	if n > lim {
		l.inflight.Add(-1)
		l.shed.Add(1)
		return false
	}
	for p := l.peak.Load(); n > p && !l.peak.CompareAndSwap(p, n); p = l.peak.Load() {
	}
	return true
}

// Release gives back the slot of a finished request.
func (l *Limiter) Release() { l.inflight.Add(-1) }

// Sample records how long the upstream took to start answering.
func (l *Limiter) Sample(d time.Duration) {
	l.latency.Add(int64(d))
	l.samples.Add(1)
}

// Fail records an upstream error or timeout.
func (l *Limiter) Fail() { l.failures.Add(1) }

func (l *Limiter) Inflight() int64 { return l.inflight.Load() }
func (l *Limiter) Limit() int64    { return l.limit.Load() }
func (l *Limiter) Shed() uint64    { return l.shed.Load() }

// Run calls Tick every Interval until ctx is done.
func (l *Limiter) Run(ctx context.Context) {
	t := time.NewTicker(Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			l.Tick()
		}
	}
}

// Tick closes the window if it holds enough evidence and moves the limit.
func (l *Limiter) Tick() {
	failed := l.failures.Swap(0) > 0
	n, sum := l.samples.Swap(0), l.latency.Swap(0)
	if n < minSamples && !failed {
		l.samples.Add(n) // keep collecting
		l.latency.Add(sum)
		return
	}
	congested := failed
	if n >= minSamples {
		avg := time.Duration(sum / n)
		ref := max(l.baseline, minBaseline)
		congested = congested || float64(avg) > float64(ref)*l.cfg.Tolerance
		if l.baseline == 0 || avg < l.baseline {
			l.baseline = avg
		} else {
			l.baseline += (avg - l.baseline) / baselineDrift
		}
	}
	peak := l.peak.Swap(l.inflight.Load())
	saturated := l.saturated.Swap(false)
	lim := l.limit.Load()
	switch {
	case congested:
		// Back off from what was really in flight, not from a limit nobody reached.
		lim = max(int64(l.cfg.Min), int64(float64(min(lim, peak))*backoff))
	case saturated:
		lim = min(int64(l.cfg.Max), lim+1)
	}
	l.limit.Store(lim)
}
