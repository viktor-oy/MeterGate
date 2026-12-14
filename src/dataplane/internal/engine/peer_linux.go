package engine

import (
	"net/netip"
	"unsafe"

	"golang.org/x/sys/unix"
)

// peerIP is getpeername into a stack buffer: unix.Getpeername would allocate a Sockaddr.
func peerIP(fd int) (netip.Addr, bool) {
	var sa unix.RawSockaddrInet6 // large enough for either family
	n := uint32(unsafe.Sizeof(sa))
	_, _, e := unix.RawSyscall(unix.SYS_GETPEERNAME, uintptr(fd), uintptr(unsafe.Pointer(&sa)), uintptr(unsafe.Pointer(&n)))
	if e != 0 {
		return netip.Addr{}, false
	}
	switch sa.Family {
	case unix.AF_INET:
		return netip.AddrFrom4((*unix.RawSockaddrInet4)(unsafe.Pointer(&sa)).Addr), true
	case unix.AF_INET6:
		return netip.AddrFrom16(sa.Addr).Unmap(), true
	}
	return netip.Addr{}, false
}
