package shield

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"os"
	"testing"
	"time"

	"github.com/cilium/ebpf"
	"golang.org/x/sys/unix"
)

const testPort = 8080

// loadForTest loads the program without attaching it; BPF_PROG_TEST_RUN feeds it packets.
func loadForTest(t *testing.T) *xdpShieldObjects {
	t.Helper()
	objs, err := load(testPort)
	if errors.Is(err, unix.EPERM) || errors.Is(err, ebpf.ErrNotSupported) {
		if os.Getenv("TEST_XDP") == "required" {
			t.Fatalf("load: %v", err)
		}
		t.Skipf("needs CAP_BPF (run in a privileged container): %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { objs.Close() })
	return objs
}

// packet builds Ethernet + IPv4 + TCP from src to dport, cut to n bytes when n >= 0.
func packet(etherType uint16, proto byte, src netip.Addr, dport uint16, ihl byte, n int) []byte {
	p := make([]byte, 14+60+20)
	binary.BigEndian.PutUint16(p[12:], etherType)
	ip := p[14:]
	ip[0] = 4<<4 | ihl
	ip[9] = proto
	s := src.As4()
	copy(ip[12:], s[:])
	copy(ip[16:], []byte{10, 0, 0, 1})
	tcp := ip[int(ihl)*4:]
	binary.BigEndian.PutUint16(tcp[0:], 40000)
	binary.BigEndian.PutUint16(tcp[2:], dport)
	end := 14 + int(ihl)*4 + 20
	if n >= 0 {
		end = n
	}
	return p[:end]
}

func TestXDP_PacketTable(t *testing.T) {
	objs := loadForTest(t)
	s := &Shield{objs: *objs}
	bad, good := netip.MustParseAddr("203.0.113.7"), netip.MustParseAddr("198.51.100.9")
	if err := s.Block(bad, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := s.Block(netip.MustParseAddr("2001:db8::1"), time.Minute); err != nil {
		t.Fatal("IPv6 block should be a no-op, got", err)
	}
	if err := s.Block(netip.MustParseAddr("192.0.2.1"), -time.Second); err != nil { // already expired
		t.Fatal(err)
	}
	const pass, drop = 2, 1 // XDP_PASS, XDP_DROP
	for _, c := range []struct {
		name string
		pkt  []byte
		want uint32
	}{
		{"blocked source to the proxy port", packet(0x0800, 6, bad, testPort, 5, -1), drop},
		{"blocked source with IP options", packet(0x0800, 6, bad, testPort, 8, -1), drop},
		{"blocked source to another port (metrics, Redis)", packet(0x0800, 6, bad, 6060, 5, -1), pass},
		{"allowed source to the proxy port", packet(0x0800, 6, good, testPort, 5, -1), pass},
		{"expired block", packet(0x0800, 6, netip.MustParseAddr("192.0.2.1"), testPort, 5, -1), pass},
		{"blocked source over UDP", packet(0x0800, 17, bad, testPort, 5, -1), pass},
		{"IPv6 frame", packet(0x86DD, 6, bad, testPort, 5, -1), pass},
		{"ARP frame", packet(0x0806, 6, bad, testPort, 5, -1), pass},
		{"bogus IHL", packet(0x0800, 6, bad, testPort, 4, -1), pass},
		{"cut inside the IPv4 header", packet(0x0800, 6, bad, testPort, 5, 14+10), pass},
		{"cut inside the TCP header", packet(0x0800, 6, bad, testPort, 5, 14+20+3), pass},
	} {
		got, err := objs.XdpShield.Run(&ebpf.RunOptions{Data: c.pkt})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got != c.want {
			t.Errorf("%s: action %d, want %d", c.name, got, c.want)
		}
	}
	passed, dropped, err := counters(objs)
	if err != nil {
		t.Fatal(err)
	}
	if passed != 2 || dropped != 2 { // only proxy-port TCP is counted
		t.Fatalf("counters passed=%d dropped=%d, want 2 and 2", passed, dropped)
	}
}

// One XDP program per interface and mode: a second shield must fail and release what it loaded.
func TestOpen_InterfaceAlreadyShielded(t *testing.T) {
	loadForTest(t) // skips without privileges
	first, err := Open("lo", testPort)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if second, err := Open("lo", testPort+1); err == nil {
		second.Close()
		t.Fatal("attached a second XDP program to lo")
	}
}

func TestOpen_RejectsUnknownInterface(t *testing.T) {
	if _, err := Open("no-such-if0", testPort); err == nil {
		t.Fatal("attached to an interface that does not exist")
	}
}
