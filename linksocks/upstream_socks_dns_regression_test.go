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

func TestUpstreamSocks5ResolvesDestinationHostnameRemotely(t *testing.T) {
	access, err := NewAccessControl([]AccessRule{{Ports: []PortSpec{SinglePort(80)}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name          string
		token, global *AccessControl
	}{
		{name: "unrestricted"},
		{name: "token-port-only", token: access},
		{name: "global-port-only", global: access},
		{name: "both-port-only", token: access, global: access},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testUpstreamSocks5RemoteDNS(t, tc.token, tc.global)
		})
	}
}

func testUpstreamSocks5RemoteDNS(t *testing.T, token, global *AccessControl) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	proxyResult := make(chan error, 1)
	go func() {
		_ = listener.(*net.TCPListener).SetDeadline(time.Now().Add(3 * time.Second))
		conn, err := listener.Accept()
		if err != nil {
			proxyResult <- err
			return
		}
		defer conn.Close()

		greeting := make([]byte, 3)
		if _, err := io.ReadFull(conn, greeting); err != nil {
			proxyResult <- err
			return
		}
		if greeting[0] != 0x05 || greeting[1] != 0x01 || greeting[2] != 0x00 {
			proxyResult <- fmt.Errorf("unexpected SOCKS greeting: %x", greeting)
			return
		}
		if _, err := conn.Write([]byte{0x05, 0x00}); err != nil {
			proxyResult <- err
			return
		}

		header := make([]byte, 4)
		if _, err := io.ReadFull(conn, header); err != nil {
			proxyResult <- err
			return
		}
		if header[0] != 0x05 || header[1] != 0x01 || header[2] != 0x00 || header[3] != 0x03 {
			proxyResult <- fmt.Errorf("destination was not sent as a SOCKS domain address: %x", header)
			return
		}

		length := []byte{0}
		if _, err := io.ReadFull(conn, length); err != nil {
			proxyResult <- err
			return
		}
		destination := make([]byte, int(length[0])+2)
		if _, err := io.ReadFull(conn, destination); err != nil {
			proxyResult <- err
			return
		}
		if got := string(destination[:length[0]]); got != "dns-over-socks.invalid" {
			proxyResult <- fmt.Errorf("SOCKS destination hostname = %q", got)
			return
		}
		if port := binary.BigEndian.Uint16(destination[len(destination)-2:]); port != 80 {
			proxyResult <- fmt.Errorf("SOCKS destination port = %d, want 80", port)
			return
		}
		if _, err := conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 80}); err != nil {
			proxyResult <- err
			return
		}
		proxyResult <- nil
	}()

	option := NewDefaultRelayOption()
	option.UpstreamProxy = listener.Addr().String()
	option.UpstreamProxyType = ProxyTypeSocks5
	option.DialAccessControl = global
	relay := NewRelay(zerolog.Nop(), option)
	defer relay.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ctx = withDialAccessControl(ctx, token)
	conn, err := relay.dialTCPDestinationWithResolver(ctx, "dns-over-socks.invalid", 80, fixedAccessResolver{err: errors.New("unexpected local DNS resolution")})
	if err != nil {
		t.Fatalf("dial through upstream SOCKS5 proxy: %v", err)
	}
	_ = conn.Close()

	select {
	case err := <-proxyResult:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("upstream SOCKS5 proxy did not receive the destination hostname")
	}
}
