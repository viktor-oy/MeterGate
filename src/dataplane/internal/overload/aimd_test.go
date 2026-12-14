package overload

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newTest(max, min int) *Limiter { return New(Config{Max: max, Min: min, Tolerance: 2}) }

// window feeds minSamples latency samples and closes the window.
func (l *Limiter) window(d time.Duration) {
	for i := 0; i < minSamples; i++ {
		l.Sample(d)
	}
	l.Tick()
}

func (l *Limiter) fill(n int) {
	for i := 0; i < n; i++ {
		if !l.Acquire() {
			panic("fill past the limit")
		}
	}
}

func (l *Limiter) drain(n int) {
	for i := 0; i < n; i++ {
		l.Release()
	}
}

func TestLimiter_ShedsPastTheLimit(t *testing.T) {
	l := newTest(3, 1)
	l.fill(3)
	if l.Acquire() {
		t.Fatal("admitted a 4th request with limit 3")
	}
	if l.Shed() != 1 || l.Inflight() != 3 {
		t.Fatalf("shed %d inflight %d", l.Shed(), l.Inflight())
	}
	l.Release()
	if !l.Acquire() {
		t.Fatal("a released slot was not reusable")
	}
}

func TestLimiter_GrowsOnlyWhenSaturatedAndHealthy(t *testing.T) {
	l := newTest(10, 1)
	l.limit.Store(4)
	l.window(time.Millisecond) // not saturated
	if l.Limit() != 4 {
		t.Fatalf("limit %d grew without saturation", l.Limit())
	}
	l.fill(4)
	l.drain(4)
	l.window(time.Millisecond)
	if l.Limit() != 5 {
		t.Fatalf("limit %d, want +1 after a saturated healthy window", l.Limit())
	}
	for i := 0; i < 20; i++ {
		l.fill(int(l.Limit()))
		l.drain(int(l.Limit()))
		l.window(time.Millisecond)
	}
	if l.Limit() != 10 {
		t.Fatalf("limit %d, want the ceiling 10", l.Limit())
	}
}

func TestLimiter_LatencyInflationBacksOffFromPeak(t *testing.T) {
	l := newTest(100, 2)
	l.window(time.Millisecond) // baseline 1ms; the reference never goes below minBaseline
	l.fill(20)
	l.drain(20)
	l.window(8 * time.Millisecond) // under 2 × 5ms: jitter, not congestion
	if l.Limit() != 100 {
		t.Fatalf("limit %d after sub-threshold latency", l.Limit())
	}
	l.fill(20)
	l.drain(20)
	l.window(50 * time.Millisecond)
	if l.Limit() != 18 { // 0.9 × the 20 really in flight, not 0.9 × 100
		t.Fatalf("limit %d, want 18", l.Limit())
	}
}

func TestLimiter_FailuresBackOffToTheFloor(t *testing.T) {
	l := newTest(50, 5)
	for i := 0; i < 40; i++ {
		l.fill(int(l.Limit()))
		l.drain(int(l.Limit()))
		l.Fail()
		l.Tick() // a failure closes the window without latency samples
	}
	if l.Limit() != 5 {
		t.Fatalf("limit %d, want the floor 5", l.Limit())
	}
}

func TestLimiter_WaitsForEnoughSamples(t *testing.T) {
	l := newTest(100, 1)
	l.window(time.Millisecond)
	l.fill(10)
	l.drain(10)
	for i := 0; i < minSamples-1; i++ {
		l.Sample(time.Second)
	}
	l.Tick()
	if l.Limit() != 100 {
		t.Fatalf("limit %d moved on %d samples", l.Limit(), minSamples-1)
	}
	l.Sample(time.Second)
	l.Tick()
	if l.Limit() != 9 {
		t.Fatalf("limit %d, want 9 once the window had enough samples", l.Limit())
	}
}

// A slower upstream becomes the new normal: the baseline drifts up and the limit recovers.
func TestLimiter_BaselineAdaptsToASlowerUpstream(t *testing.T) {
	l := newTest(20, 1)
	l.window(time.Millisecond)
	l.fill(20)
	l.drain(20)
	l.window(200 * time.Millisecond)
	low := l.Limit()
	for i := 0; i < 200; i++ {
		n := int(l.Limit())
		l.fill(n)
		l.drain(n)
		l.window(200 * time.Millisecond)
	}
	if low >= 20 || l.Limit() != 20 {
		t.Fatalf("limit went %d → %d, want a drop then recovery to 20", low, l.Limit())
	}
}

func TestLimiter_ConcurrentAcquireNeverExceedsTheLimit(t *testing.T) {
	l := newTest(8, 1)
	var holders, worst atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 2000; i++ {
				if !l.Acquire() {
					continue
				}
				n := holders.Add(1)
				for w := worst.Load(); n > w && !worst.CompareAndSwap(w, n); w = worst.Load() {
				}
				holders.Add(-1)
				l.Release()
			}
		}()
	}
	wg.Wait()
	if worst.Load() > 8 || l.Inflight() != 0 {
		t.Fatalf("%d slots held at once (limit 8), inflight %d at the end", worst.Load(), l.Inflight())
	}
}
