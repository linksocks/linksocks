package tests

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/linksocks/linksocks/linksocks"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestEndpointAccessControlThroughDirectQUIC(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version byte
	}{
		{"v1", linksocks.ProtocolVersionV1},
		{"v2", linksocks.ProtocolVersionV2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testEndpointAccessControl(t, tc.version, true)
		})
	}
}

func testEndpointAccessControl(t *testing.T, version byte, direct bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	allowedTCP := startEchoPort(t)
	entryBlockedTCP := startEchoPort(t)
	dialBlockedTCP := startEchoPort(t)
	usedPorts := map[int]bool{allowedTCP: true, entryBlockedTCP: true, dialBlockedTCP: true}
	newUDP := func() *net.UDPConn {
		t.Helper()
		for {
			conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			require.NoError(t, err)
			port := conn.LocalAddr().(*net.UDPAddr).Port
			if usedPorts[port] {
				_ = conn.Close()
				continue
			}
			usedPorts[port] = true
			t.Cleanup(func() { _ = conn.Close() })
			return conn
		}
	}
	allowedUDP := newUDP()
	entryBlockedUDP := newUDP()
	dialBlockedUDP := newUDP()

	allowPorts := func(ports ...int) *linksocks.AccessControl {
		t.Helper()
		specs := make([]linksocks.PortSpec, 0, len(ports))
		for _, port := range ports {
			specs = append(specs, linksocks.SinglePort(port))
		}
		ac, err := linksocks.NewAccessControl([]linksocks.AccessRule{{
			Addrs: []string{"127.0.0.1"}, Ports: specs,
		}})
		require.NoError(t, err)
		return ac
	}
	entryAC := allowPorts(allowedTCP, dialBlockedTCP, allowedUDP.LocalAddr().(*net.UDPAddr).Port, dialBlockedUDP.LocalAddr().(*net.UDPAddr).Port)
	dialAC := allowPorts(allowedTCP, entryBlockedTCP, allowedUDP.LocalAddr().(*net.UDPAddr).Port, entryBlockedUDP.LocalAddr().(*net.UDPAddr).Port)

	// Server-level rules apply only to traffic for which the server is an endpoint.
	serverAC := allowPorts(1)
	wsPort := freeTCPPort(t)
	server := linksocks.NewLinkSocksServer(linksocks.DefaultServerOption().
		WithWSHost("127.0.0.1").WithWSPort(wsPort).
		WithDirectEnable(direct).
		WithEntryAccessControl(serverAC).WithDialAccessControl(serverAC).
		WithLogger(zerolog.Nop()))
	t.Cleanup(server.Close)
	require.NoError(t, server.WaitReady(ctx, 5*time.Second))
	reverse, err := server.AddReverseToken(nil)
	require.NoError(t, err)
	token, err := server.AddConnectorToken("endpoint-acl", reverse.Token)
	require.NoError(t, err)

	mode := linksocks.DirectModeRelayOnly
	var stunServers []string
	if direct {
		mode = linksocks.DirectModeDirectOnly
		addr, stopSTUN := startTestStunServer(t)
		t.Cleanup(stopSTUN)
		stunServers = []string{addr}
	}
	wsURL := fmt.Sprintf("ws://127.0.0.1:%d", wsPort)
	clientOptions := func() *linksocks.ClientOption {
		return linksocks.DefaultClientOption().
			WithWSURL(wsURL).WithProtocolVersion(version).
			WithNoEnvProxy(true).WithDirectMode(mode).
			WithDirectDiscovery(linksocks.DirectDiscoverySTUN).
			WithStunServers(stunServers).WithLogger(zerolog.Nop())
	}
	provider := linksocks.NewLinkSocksClient(reverse.Token, clientOptions().
		WithReverse(true).WithDialAccessControl(dialAC))
	t.Cleanup(provider.Close)
	require.NoError(t, provider.WaitReady(ctx, 5*time.Second))
	socksPort := freeTCPPort(t)
	connector := linksocks.NewLinkSocksClient(token, clientOptions().
		WithSocksHost("127.0.0.1").WithSocksPort(socksPort).
		WithEntryAccessControl(entryAC))
	t.Cleanup(connector.Close)
	require.NoError(t, connector.WaitReady(ctx, 5*time.Second))
	if direct {
		require.Eventually(t, func() bool {
			return provider.DataPath() == "direct" && connector.DataPath() == "direct"
		}, 15*time.Second, 50*time.Millisecond)
	}

	address := fmt.Sprintf("127.0.0.1:%d", socksPort)
	require.Equal(t, byte(0), socks5ConnectEcho(t, address, "127.0.0.1", allowedTCP, []byte("allowed")))
	require.NotEqual(t, byte(0), socks5ConnectEcho(t, address, "127.0.0.1", entryBlockedTCP, []byte("entry-blocked")))
	require.NotEqual(t, byte(0), socks5ConnectEcho(t, address, "127.0.0.1", dialBlockedTCP, []byte("dial-blocked")))

	control, err := net.DialTimeout("tcp", address, time.Second)
	require.NoError(t, err)
	defer control.Close()
	require.NoError(t, control.SetDeadline(time.Now().Add(5*time.Second)))
	_, err = control.Write([]byte{5, 1, 0})
	require.NoError(t, err)
	reply := make([]byte, 2)
	_, err = io.ReadFull(control, reply)
	require.NoError(t, err)
	require.Equal(t, []byte{5, 0}, reply)
	_, err = control.Write([]byte{5, 3, 0, 1, 0, 0, 0, 0, 0, 0})
	require.NoError(t, err)
	reply = make([]byte, 10)
	_, err = io.ReadFull(control, reply)
	require.NoError(t, err)
	require.Equal(t, []byte{5, 0, 0, 1}, reply[:4])
	association := &net.UDPAddr{IP: net.IP(reply[4:8]), Port: int(binary.BigEndian.Uint16(reply[8:]))}
	sender, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer sender.Close()
	for _, target := range []*net.UDPConn{entryBlockedUDP, dialBlockedUDP, allowedUDP} {
		port := target.LocalAddr().(*net.UDPAddr).Port
		packet := []byte{0, 0, 0, 1, 127, 0, 0, 1, byte(port >> 8), byte(port), 'o', 'k'}
		_, err := sender.WriteToUDP(packet, association)
		require.NoError(t, err)
	}
	buf := make([]byte, 64)
	require.NoError(t, allowedUDP.SetReadDeadline(time.Now().Add(3*time.Second)))
	n, _, err := allowedUDP.ReadFromUDP(buf)
	require.NoError(t, err)
	require.Equal(t, "ok", string(buf[:n]))
	for _, blocked := range []*net.UDPConn{entryBlockedUDP, dialBlockedUDP} {
		require.NoError(t, blocked.SetReadDeadline(time.Now().Add(100*time.Millisecond)))
		n, _, err := blocked.ReadFromUDP(buf)
		require.Error(t, err, "prohibited UDP destination received %q", buf[:n])
	}
}
