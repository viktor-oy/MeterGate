//go:build !linux

package shield

import (
	"net/netip"
	"testing"
	"time"
)

func TestShield_IsLinuxOnly(t *testing.T) {
	if _, err := Open("lo0", 8080); err == nil {
		t.Fatal("Open succeeded off Linux")
	}
	var s Shield
	if err := s.Block(netip.MustParseAddr("192.0.2.1"), time.Minute); err != nil {
		t.Fatal(err)
	}
	if passed, dropped, err := s.Stats(); passed != 0 || dropped != 0 || err != nil {
		t.Fatalf("Stats = %d %d %v", passed, dropped, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}
