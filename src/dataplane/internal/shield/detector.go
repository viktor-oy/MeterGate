package shield

import (
	"context"
	"log/slog"
	"net/netip"
	"time"

	"github.com/hashicorp/golang-lru/v2/expirable"
)

const (
	maxTracked = 65536 // IPs with recent 401s; the oldest are forgotten first
	queueSize  = 4096
)

// Detector counts 401s per client IP and blocks an IP once it reaches the threshold.
// A count is forgotten after window without another 401 from that IP.
type Detector struct {
	q         chan netip.Addr
	seen      *expirable.LRU[netip.Addr, int]
	threshold int
	blockFor  time.Duration
	block     func(netip.Addr, time.Duration) error
}

// NewDetector calls block(ip, blockFor) when ip collects threshold 401s.
func NewDetector(threshold int, window, blockFor time.Duration, block func(netip.Addr, time.Duration) error) *Detector {
	return &Detector{
		q:         make(chan netip.Addr, queueSize),
		seen:      expirable.NewLRU[netip.Addr, int](maxTracked, nil, window),
		threshold: threshold,
		blockFor:  blockFor,
		block:     block,
	}
}

// Report queues a 401 answered to ip. Event loops call it, so it never blocks: when the queue
// is full the report is dropped, and a client that keeps failing is caught by a later one.
func (d *Detector) Report(ip netip.Addr) {
	select {
	case d.q <- ip:
	default:
	}
}

// Run observes queued reports until ctx is done.
func (d *Detector) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case ip := <-d.q:
			d.observe(ip)
		}
	}
}

func (d *Detector) observe(ip netip.Addr) {
	n, _ := d.seen.Get(ip)
	if n++; n < d.threshold {
		d.seen.Add(ip, n)
		return
	}
	d.seen.Remove(ip)
	if err := d.block(ip, d.blockFor); err != nil {
		slog.Warn("shield: block failed", "ip", ip, "error", err)
		return
	}
	slog.Info("shield: blocked client after repeated 401s", "ip", ip, "for", d.blockFor.String())
}
