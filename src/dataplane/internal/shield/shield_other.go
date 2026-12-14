//go:build !linux

// Package shield drops traffic from abusive clients in the kernel. XDP is Linux only.
package shield

import (
	"errors"
	"net/netip"
	"time"
)

type Shield struct{}

func Open(iface string, port int) (*Shield, error) {
	return nil, errors.New("SHIELD_IFACE: the XDP shield needs Linux")
}

func (s *Shield) Block(netip.Addr, time.Duration) error      { return nil }
func (s *Shield) Stats() (passed, dropped uint64, err error) { return 0, 0, nil }
func (s *Shield) Close() error                               { return nil }
