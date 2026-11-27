//go:build windows

package ech

import (
	"fmt"
	"net"
	"unsafe"

	"golang.org/x/sys/windows"
)

func configuredDNSServers() []string {
	flags := uint32(windows.GAA_FLAG_SKIP_UNICAST | windows.GAA_FLAG_SKIP_ANYCAST |
		windows.GAA_FLAG_SKIP_MULTICAST | windows.GAA_FLAG_SKIP_FRIENDLY_NAME)
	var size uint32
	if err := windows.GetAdaptersAddresses(windows.AF_UNSPEC, flags, 0, nil, &size); err != windows.ERROR_BUFFER_OVERFLOW || size == 0 {
		return nil
	}
	buffer := make([]byte, size)
	addresses := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buffer[0]))
	if err := windows.GetAdaptersAddresses(windows.AF_UNSPEC, flags, 0, addresses, &size); err != nil {
		return nil
	}

	seen := make(map[string]struct{})
	var servers []string
	for adapter := addresses; adapter != nil; adapter = adapter.Next {
		if adapter.OperStatus != windows.IfOperStatusUp {
			continue
		}
		for dnsServer := adapter.FirstDnsServerAddress; dnsServer != nil; dnsServer = dnsServer.Next {
			server := dnsServerAddress(&dnsServer.Address)
			if server == "" {
				continue
			}
			if _, ok := seen[server]; ok {
				continue
			}
			seen[server] = struct{}{}
			servers = append(servers, server)
		}
	}
	return servers
}

func dnsServerAddress(address *windows.SocketAddress) string {
	if address == nil || address.Sockaddr == nil {
		return ""
	}
	ip := address.IP()
	if len(ip) == 0 {
		return ""
	}
	host := ip.String()
	if address.Sockaddr.Addr.Family == windows.AF_INET6 {
		raw := (*windows.RawSockaddrInet6)(unsafe.Pointer(address.Sockaddr))
		if raw.Scope_id != 0 {
			host = fmt.Sprintf("%s%%%d", host, raw.Scope_id)
		}
	}
	return net.JoinHostPort(host, "53")
}
