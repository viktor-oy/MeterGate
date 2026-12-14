package shield

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"testing"
	"time"
)

type blocks struct {
	mu  sync.Mutex
	ips []netip.Addr
	ttl time.Duration
	err error
}

func (b *blocks) block(ip netip.Addr, ttl time.Duration) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ips = append(b.ips, ip)
	b.ttl = ttl
	return b.err
}

func (b *blocks) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.ips)
}

var (
	ipA = netip.MustParseAddr("203.0.113.7")
	ipB = netip.MustParseAddr("198.51.100.9")
)

func TestDetector_BlocksAtThreshold(t *testing.T) {
	var b blocks
	d := NewDetector(3, time.Minute, 90*time.Second, b.block)
	d.observe(ipA)
	d.observe(ipB)
	d.observe(ipA)
	if b.count() != 0 {
		t.Fatal("blocked below the threshold")
	}
	d.observe(ipA)
	if b.count() != 1 || b.ips[0] != ipA || b.ttl != 90*time.Second {
		t.Fatalf("blocks = %v ttl %v, want [%v] for 90s", b.ips, b.ttl, ipA)
	}
	// The count starts over after a block, and other IPs keep their own.
	d.observe(ipA)
	d.observe(ipB)
	if b.count() != 1 {
		t.Fatalf("blocks = %v after a reset", b.ips)
	}
}

func TestDetector_ForgetsAfterQuietWindow(t *testing.T) {
	var b blocks
	d := NewDetector(2, 50*time.Millisecond, time.Second, b.block)
	d.observe(ipA)
	time.Sleep(120 * time.Millisecond)
	d.observe(ipA)
	if b.count() != 0 {
		t.Fatal("401s a window apart were added up")
	}
	d.observe(ipA)
	if b.count() != 1 {
		t.Fatal("two 401s inside the window did not block")
	}
}

func TestDetector_BoundedMemory(t *testing.T) {
	var b blocks
	d := NewDetector(2, time.Minute, time.Second, b.block)
	for i := 0; i < maxTracked+10; i++ {
		d.observe(netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}))
	}
	if n := d.seen.Len(); n != maxTracked {
		t.Fatalf("tracking %d IPs, want the %d bound", n, maxTracked)
	}
	d.observe(netip.AddrFrom4([4]byte{10, 0, 0, 0})) // evicted, so this is its first 401 again
	if b.count() != 0 {
		t.Fatal("an evicted IP kept its count")
	}
}

func TestDetector_ReportFeedsRun(t *testing.T) {
	var b blocks
	d := NewDetector(100, time.Minute, time.Second, b.block)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { d.Run(ctx); close(done) }()
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				d.Report(ipA)
			}
		}()
	}
	wg.Wait()
	deadline := time.Now().Add(5 * time.Second)
	for b.count() < 10 && time.Now().Before(deadline) { // 1000 401s, threshold 100
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	if b.count() != 10 {
		t.Fatalf("%d blocks, want 10", b.count())
	}
}

func TestDetector_ReportNeverBlocks(t *testing.T) {
	d := NewDetector(2, time.Minute, time.Second, func(netip.Addr, time.Duration) error { return nil })
	for i := 0; i < queueSize*2; i++ { // nobody runs the queue
		d.Report(ipA)
	}
	if len(d.q) != queueSize {
		t.Fatalf("queue holds %d, want it full at %d", len(d.q), queueSize)
	}
}

func TestDetector_BlockErrorIsSurvivable(t *testing.T) {
	b := blocks{err: errors.New("map full")}
	d := NewDetector(1, time.Minute, time.Second, b.block)
	d.observe(ipA)
	d.observe(ipA)
	if b.count() != 2 {
		t.Fatalf("%d block attempts, want 2", b.count())
	}
}
