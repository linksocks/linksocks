package tests

import (
	"context"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/linksocks/linksocks/linksocks"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestV1DirectOnlyDoesNotRelayEstablishedTraffic(t *testing.T) {
	stunAddr, stopSTUN := startTestStunServer(t)
	t.Cleanup(stopSTUN)
	port := startEchoPort(t)
	wsPort := freeTCPPort(t)
	sink := &lockedLogSink{}
	server := linksocks.NewLinkSocksServer(linksocks.DefaultServerOption().
		WithWSHost("127.0.0.1").WithWSPort(wsPort).
		WithDirectEnable(true).WithLogger(zerolog.New(sink).Level(zerolog.TraceLevel)))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, server.WaitReady(ctx, 5*time.Second))
	reverse, err := server.AddReverseToken(nil)
	require.NoError(t, err)
	token, err := server.AddConnectorToken("direct-only-regression", reverse.Token)
	require.NoError(t, err)
	opts := func() *linksocks.ClientOption {
		return linksocks.DefaultClientOption().
			WithWSURL(fmt.Sprintf("ws://127.0.0.1:%d", wsPort)).
			WithNoEnvProxy(true).WithProtocolVersion(linksocks.ProtocolVersionV1).
			WithDirectMode(linksocks.DirectModeDirectOnly).
			WithDirectDiscovery(linksocks.DirectDiscoverySTUN).
			WithStunServers([]string{stunAddr}).WithLogger(zerolog.Nop())
	}
	provider := linksocks.NewLinkSocksClient(reverse.Token, opts().WithReverse(true))
	t.Cleanup(provider.Close)
	require.NoError(t, provider.WaitReady(ctx, 5*time.Second))
	socksPort := freeTCPPort(t)
	connector := linksocks.NewLinkSocksClient(token, opts().WithSocksHost("127.0.0.1").WithSocksPort(socksPort))
	t.Cleanup(connector.Close)
	require.NoError(t, connector.WaitReady(ctx, 5*time.Second))
	require.Eventually(t, func() bool {
		return provider.DataPath() == "direct" && connector.DataPath() == "direct"
	}, 15*time.Second, 50*time.Millisecond)

	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", socksPort), time.Second)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	_, err = conn.Write([]byte{5, 1, 0})
	require.NoError(t, err)
	reply := make([]byte, 2)
	_, err = io.ReadFull(conn, reply)
	require.NoError(t, err)
	require.Equal(t, []byte{5, 0}, reply)
	_, err = conn.Write([]byte{5, 1, 0, 1, 127, 0, 0, 1, byte(port >> 8), byte(port)})
	require.NoError(t, err)
	reply = make([]byte, 10)
	_, err = io.ReadFull(conn, reply)
	require.NoError(t, err)
	require.Equal(t, byte(0), reply[1])
	payload := []byte("direct-only-regression")
	echo := make([]byte, len(payload))
	_, err = conn.Write(payload)
	require.NoError(t, err)
	_, err = io.ReadFull(conn, echo)
	require.NoError(t, err)
	require.Equal(t, payload, echo)
	require.NotContains(t, sink.String(), "TYPE=data DIRECTION=recv", "initial transfer must use the direct path")

	provider.ForceCloseDirectQUIC()
	connector.ForceCloseDirectQUIC()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Write(payload); err == nil {
		_, _ = io.ReadFull(conn, echo)
	}
	require.NotContains(t, sink.String(), "TYPE=data DIRECTION=recv", "direct-only mode must not transfer established channel payload through the relay")
}
