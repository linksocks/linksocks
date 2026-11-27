//go:build windows

package ech

import (
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestDNSServerAddressKeepsIPv6Scope(t *testing.T) {
	address := windows.RawSockaddrInet6{
		Family:   windows.AF_INET6,
		Addr:     [16]byte{0xfe, 0x80, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1},
		Scope_id: 4,
	}
	socket := windows.SocketAddress{Sockaddr: (*syscall.RawSockaddrAny)(unsafe.Pointer(&address)), SockaddrLength: int32(unsafe.Sizeof(address))}
	if got := dnsServerAddress(&socket); got != "[fe80::1%4]:53" {
		t.Fatalf("DNS server address = %q, want [fe80::1%%4]:53", got)
	}
}
