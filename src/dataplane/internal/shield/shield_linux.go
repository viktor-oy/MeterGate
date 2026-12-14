//go:build linux

// Package shield drops traffic from abusive clients in the kernel: an XDP program filters the
// proxy port against a blocklist that user space fills from repeated 401s.
package shield

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"time"

	"github.com/cilium/ebpf/link"
	"github.com/cilium/ebpf/rlimit"
	"golang.org/x/sys/unix"
)

// Shield is the XDP program attached to one interface.
type Shield struct {
	objs xdpShieldObjects
	link link.Link
}

// Open loads the program for the proxy port and attaches it to iface in generic (skb) mode,
// which every interface supports, veth included.
func Open(iface string, port int) (*Shield, error) {
	ifc, err := net.InterfaceByName(iface)
	if err != nil {
		return nil, fmt.Errorf("SHIELD_IFACE: %w", err)
	}
	objs, err := load(port)
	if err != nil {
		return nil, err
	}
	l, err := link.AttachXDP(link.XDPOptions{Program: objs.XdpShield, Interface: ifc.Index, Flags: link.XDPGenericMode})
	if err != nil {
		objs.Close()
		return nil, fmt.Errorf("attach XDP to %s: %w", iface, err)
	}
	return &Shield{objs: *objs, link: l}, nil
}

// load builds the program and maps for port without attaching them.
func load(port int) (*xdpShieldObjects, error) {
	if err := rlimit.RemoveMemlock(); err != nil { // kernels before 5.11 charge BPF maps to memlock
		return nil, fmt.Errorf("memlock: %w", err)
	}
	spec, err := loadXdpShield()
	if err != nil {
		return nil, err
	}
	if err := spec.Variables[xdpShieldVarProxyPort].Set(uint16(port)); err != nil {
		return nil, err
	}
	var objs xdpShieldObjects
	if err := spec.LoadAndAssign(&objs, nil); err != nil {
		return nil, fmt.Errorf("load XDP program: %w", err)
	}
	return &objs, nil
}

// Block drops proxy-port packets from ip for ttl. Only IPv4 is filtered (the listeners are IPv4).
func (s *Shield) Block(ip netip.Addr, ttl time.Duration) error {
	ip = ip.Unmap()
	if !ip.Is4() {
		return nil
	}
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &now); err != nil { // bpf_ktime_get_ns' clock
		return err
	}
	return s.objs.Blocklist.Put(ip.As4(), uint64(now.Nano()+int64(ttl)))
}

// Stats sums, over CPUs, the packets to the proxy port the program passed and dropped.
func (s *Shield) Stats() (passed, dropped uint64, err error) {
	return counters(&s.objs)
}

func counters(objs *xdpShieldObjects) (passed, dropped uint64, err error) {
	var perCPU []uint64
	for i, total := range []*uint64{&passed, &dropped} {
		if err := objs.Counters.Lookup(uint32(i), &perCPU); err != nil {
			return 0, 0, err
		}
		for _, n := range perCPU {
			*total += n
		}
	}
	return passed, dropped, nil
}

// Close detaches the program and frees its maps.
func (s *Shield) Close() error {
	return errors.Join(s.link.Close(), s.objs.Close())
}
