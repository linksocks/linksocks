package linksocks

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func openRegressionSOCKS(t *testing.T, address string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", address, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte{5, 1, 0}); err != nil {
		t.Fatal(err)
	}
	response := make([]byte, 2)
	if _, err := io.ReadFull(conn, response); err != nil {
		t.Fatal(err)
	}
	if response[0] != 5 || response[1] != 0 {
		t.Fatalf("unexpected SOCKS greeting response %x", response)
	}
	return conn
}

func openRegressionUDPAssociation(t *testing.T, address string) *net.UDPAddr {
	t.Helper()
	conn := openRegressionSOCKS(t, address)
	if _, err := conn.Write([]byte{5, 3, 0, 1, 0, 0, 0, 0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	header := make([]byte, 4)
	if _, err := io.ReadFull(conn, header); err != nil {
		t.Fatalf("UDP association failed: %v", err)
	}
	if header[0] != 5 || header[1] != 0 {
		t.Fatalf("unexpected UDP association response %x", header)
	}
	var size int
	switch header[3] {
	case 1:
		size = net.IPv4len
	case 4:
		size = net.IPv6len
	default:
		t.Fatalf("unexpected UDP association address type %d", header[3])
	}
	body := make([]byte, size+2)
	if _, err := io.ReadFull(conn, body); err != nil {
		t.Fatal(err)
	}
	return &net.UDPAddr{IP: net.IP(body[:size]), Port: int(binary.BigEndian.Uint16(body[size:]))}
}

func startRegressionProxyClient(t *testing.T, url, token, host string, version byte) (*LinkSocksClient, string) {
	t.Helper()
	client := NewLinkSocksClient(token, DefaultClientOption().WithWSURL(url).
		WithSocksHost(host).WithSocksPort(0).WithProtocolVersion(version).
		WithLogger(zerolog.Nop()))
	t.Cleanup(client.Close)
	if err := client.WaitReady(context.Background(), 2*time.Second); err != nil {
		t.Fatal(err)
	}
	client.mu.RLock()
	address := client.socksListener.Addr().String()
	client.mu.RUnlock()
	return client, address
}

func TestForwardTokenRulesAllowPermittedUDP(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version byte
	}{
		{"v1", ProtocolVersionV1},
		{"v2", ProtocolVersionV2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, url := newClientLifecycleServer(t)
			target := newUDPTestSocket(t)
			port := target.LocalAddr().(*net.UDPAddr).Port
			token, err := srv.AddForwardTokenWithRules("udp-restricted", []AccessRule{{
				Addrs: []string{"127.0.0.1"}, Ports: []PortSpec{SinglePort(port)},
			}})
			if err != nil {
				t.Fatal(err)
			}
			_, address := startRegressionProxyClient(t, url, token, "127.0.0.1", tc.version)
			requireRegressionUDPAccess(t, address, target)
		})
	}
}

func requireRegressionUDPAccess(t *testing.T, address string, allowed *net.UDPConn) {
	t.Helper()
	association := openRegressionUDPAssociation(t, address)
	blocked := newUDPTestSocket(t)
	sender := newUDPTestSocket(t)
	send := func(target *net.UDPConn, payload string) {
		t.Helper()
		port := target.LocalAddr().(*net.UDPAddr).Port
		packet := []byte{0, 0, 0, 1, 127, 0, 0, 1, byte(port >> 8), byte(port)}
		packet = append(packet, []byte(payload)...)
		if _, err := sender.WriteToUDP(packet, association); err != nil {
			t.Fatal(err)
		}
	}
	send(blocked, "blocked")
	send(allowed, "allowed")
	buf := make([]byte, 64)
	_ = allowed.SetReadDeadline(time.Now().Add(time.Second))
	n, _, err := allowed.ReadFromUDP(buf)
	if err != nil || string(buf[:n]) != "allowed" {
		t.Errorf("permitted UDP destination did not receive packet: %q, %v", buf[:n], err)
	}
	_ = blocked.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if n, _, err := blocked.ReadFromUDP(buf); err == nil {
		t.Errorf("blocked UDP destination received packet: %q", buf[:n])
	}
}

func TestProviderRulesAllowPermittedUDPThroughRelay(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version byte
	}{
		{"v1", ProtocolVersionV1},
		{"v2", ProtocolVersionV2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, url := newClientLifecycleServer(t)
			target := newUDPTestSocket(t)
			port := target.LocalAddr().(*net.UDPAddr).Port
			ac, err := NewAccessControl([]AccessRule{{
				Addrs: []string{"127.0.0.1"}, Ports: []PortSpec{SinglePort(port)},
			}})
			if err != nil {
				t.Fatal(err)
			}
			providerToken, err := srv.AddReverseToken(&ReverseTokenOptions{Token: "udp-provider"})
			if err != nil {
				t.Fatal(err)
			}
			provider := NewLinkSocksClient(providerToken.Token, DefaultClientOption().
				WithWSURL(url).WithReverse(true).WithProtocolVersion(tc.version).
				WithDialAccessControl(ac).WithLogger(zerolog.Nop()))
			t.Cleanup(provider.Close)
			if err := provider.WaitReady(context.Background(), 2*time.Second); err != nil {
				t.Fatal(err)
			}
			token, err := srv.AddConnectorToken("udp-connector", providerToken.Token)
			if err != nil {
				t.Fatal(err)
			}
			_, address := startRegressionProxyClient(t, url, token, "127.0.0.1", tc.version)
			requireRegressionUDPAccess(t, address, target)
		})
	}
}

func TestSOCKSUDPAssociationUsesProxyInterface(t *testing.T) {
	var host string
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, address := range addresses {
		ip, _, err := net.ParseCIDR(address.String())
		if err == nil && ip.To4() != nil && ip.IsGlobalUnicast() && !ip.IsLoopback() {
			host = ip.String()
			break
		}
	}
	if host == "" {
		t.Skip("no non-loopback IPv4 interface")
	}
	_, url := newClientLifecycleServer(t)
	_, address := startRegressionProxyClient(t, url, "lifecycle", host, ProtocolVersionV1)
	association := openRegressionUDPAssociation(t, address)
	if !association.IP.Equal(net.ParseIP(host)) {
		t.Error("UDP association advertises a different interface from the configured TCP proxy")
	}
	association.IP = net.ParseIP(host)
	target := newUDPTestSocket(t)
	port := target.LocalAddr().(*net.UDPAddr).Port
	sender, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(host)})
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	packet := []byte{0, 0, 0, 1, 127, 0, 0, 1, byte(port >> 8), byte(port), 'o', 'k'}
	if _, err := sender.WriteToUDP(packet, association); err != nil {
		t.Fatal(err)
	}
	_ = target.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 64)
	n, _, err := target.ReadFromUDP(buf)
	if err != nil || string(buf[:n]) != "ok" {
		t.Fatalf("proxy interface did not relay UDP packet: %q, %v", buf[:n], err)
	}
}

func TestSOCKSUDPAssociationSupportsIPv6ControlConnection(t *testing.T) {
	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	listener.Close()
	_, url := newClientLifecycleServer(t)
	_, address := startRegressionProxyClient(t, url, "lifecycle", "::1", ProtocolVersionV2)
	association := openRegressionUDPAssociation(t, address)
	if !association.IP.Equal(net.IPv6loopback) {
		t.Fatalf("UDP association advertised %v instead of IPv6 loopback", association.IP)
	}
	sender, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback})
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	target := newUDPTestSocket(t)
	port := target.LocalAddr().(*net.UDPAddr).Port
	packet := []byte{0, 0, 0, 1, 127, 0, 0, 1, byte(port >> 8), byte(port), 'o', 'k'}
	if _, err := sender.WriteToUDP(packet, association); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	_ = target.SetReadDeadline(time.Now().Add(time.Second))
	n, remote, err := target.ReadFromUDP(buf)
	if err != nil || string(buf[:n]) != "ok" {
		t.Fatalf("UDP relay failed: %q, %v", buf[:n], err)
	}
	if _, err := target.WriteToUDP([]byte("reply"), remote); err != nil {
		t.Fatal(err)
	}
	_ = sender.SetReadDeadline(time.Now().Add(time.Second))
	n, _, err = sender.ReadFromUDP(buf)
	if err != nil {
		t.Fatal(err)
	}
	_, _, payload, err := parseSOCKSUDPDatagram(buf[:n])
	if err != nil || string(payload) != "reply" {
		t.Fatalf("UDP response failed: %q, %v", payload, err)
	}
}

func TestSOCKSUDPAssociationRejectsDifferentControlPeer(t *testing.T) {
	other, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 2)})
	if err != nil {
		t.Skipf("second loopback address unavailable: %v", err)
	}
	defer other.Close()
	_, url := newClientLifecycleServer(t)
	_, address := startRegressionProxyClient(t, url, "lifecycle", "127.0.0.1", ProtocolVersionV1)
	association := openRegressionUDPAssociation(t, address)
	target := newUDPTestSocket(t)
	port := target.LocalAddr().(*net.UDPAddr).Port
	header := []byte{0, 0, 0, 1, 127, 0, 0, 1, byte(port >> 8), byte(port)}
	if _, err := other.WriteToUDP(append(append([]byte(nil), header...), 'x'), association); err != nil {
		t.Fatal(err)
	}
	sender := newUDPTestSocket(t)
	if _, err := sender.WriteToUDP(append(header, 'a'), association); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	_ = target.SetReadDeadline(time.Now().Add(time.Second))
	n, _, err := target.ReadFromUDP(buf)
	if err != nil || string(buf[:n]) != "a" {
		t.Fatalf("association accepted an unrelated peer or rejected its owner: %q, %v", buf[:n], err)
	}
	_ = target.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if n, _, err := target.ReadFromUDP(buf); err == nil {
		t.Fatalf("unexpected datagram %q", buf[:n])
	}
}

func requireClosedRegressionSOCKS(t *testing.T, conn net.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	buf := make([]byte, 1)
	_, err := conn.Read(buf)
	if err == nil {
		t.Fatal("local proxy connection remained usable")
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		t.Fatal("local proxy connection remained open after shutdown")
	}
}

func TestClientCloseReleasesIncompleteProxyHandshake(t *testing.T) {
	_, url := newClientLifecycleServer(t)
	client, address := startRegressionProxyClient(t, url, "lifecycle", "127.0.0.1", ProtocolVersionV1)
	conn := openRegressionSOCKS(t, address)
	client.Close()
	requireClosedRegressionSOCKS(t, conn)
}

func TestReverseTokenRevocationReleasesIncompleteProxyHandshake(t *testing.T) {
	srv, url := newClientLifecycleServer(t)
	result, err := srv.AddReverseToken(&ReverseTokenOptions{Token: "local-handshake"})
	if err != nil {
		t.Fatal(err)
	}
	newOwnershipProvider(t, url, result.Token, 1)
	address := fmt.Sprintf("127.0.0.1:%d", result.Port)
	conn := openRegressionSOCKS(t, address)
	if !srv.RemoveToken(result.Token) {
		t.Fatal("reverse token removal failed")
	}
	requireClosedRegressionSOCKS(t, conn)
}
