package linksocks

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func newBoundaryTestLink(t *testing.T, url, token string, reverse bool) *WSConn {
	t.Helper()
	raw, _, err := websocket.DefaultDialer.Dial(url+"/socket", nil)
	require.NoError(t, err)
	ws := NewWSConn(raw, "boundary-test", zerolog.Nop())
	ws.SetProtocolVersion(ProtocolVersionV1)
	t.Cleanup(func() { _ = ws.Close() })
	require.NoError(t, ws.WriteMessage(AuthMessage{Token: token, Reverse: reverse, Instance: uuid.New()}))
	require.NoError(t, raw.SetReadDeadline(time.Now().Add(2*time.Second)))
	msg, err := ws.ReadMessage()
	require.NoError(t, err)
	resp, ok := msg.(AuthResponseMessage)
	require.True(t, ok)
	require.True(t, resp.Success, resp.Error)
	require.NoError(t, raw.SetReadDeadline(time.Time{}))
	return ws
}

func boundaryReadChannel(t *testing.T, ws *WSConn, id uuid.UUID, timeout time.Duration) (BaseMessage, error) {
	t.Helper()
	require.NoError(t, ws.conn.SetReadDeadline(time.Now().Add(timeout)))
	for {
		msg, err := ws.ReadMessage()
		if err != nil {
			return nil, err
		}
		switch m := msg.(type) {
		case ConnectMessage:
			if m.ChannelID == id {
				return m, nil
			}
		case ConnectResponseMessage:
			if m.ChannelID == id {
				return m, nil
			}
		case DataMessage:
			if m.ChannelID == id {
				return m, nil
			}
		case DisconnectMessage:
			if m.ChannelID == id {
				return m, nil
			}
		case ChannelDataAckMessage:
			if m.ChannelID == id {
				return m, nil
			}
		}
	}
}

func TestReverseProviderCannotUseRelayAsForwardExit(t *testing.T) {
	srv, url := newClientLifecycleServer(t)
	token, err := srv.AddReverseToken(&ReverseTokenOptions{Token: "boundary-provider", AllowManageConnector: true})
	require.NoError(t, err)
	provider := newBoundaryTestLink(t, url, token.Token, true)

	target, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer target.Close()
	listener := target.(*net.TCPListener)
	require.NoError(t, listener.SetDeadline(time.Now().Add(300*time.Millisecond)))
	require.NoError(t, provider.WriteMessage(ConnectMessage{
		ChannelID: uuid.New(), Protocol: "tcp", Address: "127.0.0.1",
		Port: target.Addr().(*net.TCPAddr).Port,
	}))
	conn, err := target.Accept()
	if conn != nil {
		_ = conn.Close()
	}
	require.Error(t, err, "reverse-only provider was permitted to use the server as a forward exit")
}

func TestRelayChannelOwnershipIsolatedAcrossTokens(t *testing.T) {
	for _, operation := range []string{"connector-data", "provider-data", "connector-ack", "connector-disconnect", "connector-resume"} {
		t.Run(operation, func(t *testing.T) {
			srv, url := newClientLifecycleServer(t)
			first, err := srv.AddReverseToken(&ReverseTokenOptions{Token: "boundary-provider-a"})
			require.NoError(t, err)
			second, err := srv.AddReverseToken(&ReverseTokenOptions{Token: "boundary-provider-b"})
			require.NoError(t, err)
			_, err = srv.AddConnectorToken("boundary-connector-a", first.Token)
			require.NoError(t, err)
			_, err = srv.AddConnectorToken("boundary-connector-b", second.Token)
			require.NoError(t, err)
			providerA := newBoundaryTestLink(t, url, first.Token, true)
			providerB := newBoundaryTestLink(t, url, second.Token, true)
			connectorA := newBoundaryTestLink(t, url, "boundary-connector-a", false)
			connectorB := newBoundaryTestLink(t, url, "boundary-connector-b", false)
			id := uuid.New()
			request := ConnectMessage{ChannelID: id, Protocol: "tcp", Address: "127.0.0.1", Port: 12345}
			require.NoError(t, connectorA.WriteMessage(request))
			msg, err := boundaryReadChannel(t, providerA, id, time.Second)
			require.NoError(t, err)
			require.IsType(t, ConnectMessage{}, msg)
			require.NoError(t, providerA.WriteMessage(ConnectResponseMessage{ChannelID: id, Success: true}))
			msg, err = boundaryReadChannel(t, connectorA, id, time.Second)
			require.NoError(t, err)
			require.IsType(t, ConnectResponseMessage{}, msg)

			switch operation {
			case "connector-data":
				require.NoError(t, connectorB.WriteMessage(DataMessage{ChannelID: id, Protocol: "tcp", Data: []byte("foreign")}))
				_, err = boundaryReadChannel(t, providerA, id, 200*time.Millisecond)
				require.Error(t, err, "foreign connector payload reached the existing provider channel")
			case "provider-data":
				require.NoError(t, providerB.WriteMessage(DataMessage{ChannelID: id, Protocol: "tcp", Data: []byte("foreign")}))
				_, err = boundaryReadChannel(t, connectorA, id, 200*time.Millisecond)
				require.Error(t, err, "foreign provider payload reached the existing connector channel")
			case "connector-ack":
				require.NoError(t, connectorB.WriteMessage(ChannelDataAckMessage{ChannelID: id, Sequence: 1}))
				_, err = boundaryReadChannel(t, connectorA, id, 200*time.Millisecond)
				require.Error(t, err, "foreign connector acknowledgment reached the existing connector channel")
			case "connector-disconnect":
				require.NoError(t, connectorB.WriteMessage(DisconnectMessage{ChannelID: id}))
				_, err = boundaryReadChannel(t, connectorA, id, 200*time.Millisecond)
				require.Error(t, err, "foreign connector disconnected the existing channel")
				srv.connCache.mu.RLock()
				owner := srv.connCache.channelIDToConnectorToken[id]
				srv.connCache.mu.RUnlock()
				require.Equal(t, "boundary-connector-a", owner, "foreign disconnect removed the channel")
			case "connector-resume":
				request.Resume = true
				require.NoError(t, connectorB.WriteMessage(request))
				deadline := time.Now().Add(200 * time.Millisecond)
				for {
					srv.connCache.mu.RLock()
					owner := srv.connCache.channelIDToConnectorToken[id]
					srv.connCache.mu.RUnlock()
					require.Equal(t, "boundary-connector-a", owner, "foreign connector replaced the original channel owner")
					if time.Now().After(deadline) {
						break
					}
					time.Sleep(5 * time.Millisecond)
				}
			}
		})
	}
}

func TestV1DirectOnlyRejectsRelayMigration(t *testing.T) {
	for _, operation := range []string{"transport-failure", "peer-migration"} {
		t.Run(operation, func(t *testing.T) {
			client := &LinkSocksClient{
				directMode:                  DirectModeDirectOnly,
				protocolVersion:             ProtocolVersionV1,
				directRemoteProtocolVersion: ProtocolVersionV1,
			}
			direct := newDirectQUICDialWriter(context.Background(), client, nil, "boundary-direct")
			fallback := &recordingWriter{}
			channel := newLogicalChannel(uuid.New(), "tcp", direct, fallback, channelPathDirect)
			channel.enableMigration(true)
			var err error
			if operation == "transport-failure" {
				err = channel.switchToFallback("direct transport unavailable")
			} else {
				err = channel.switchToRelay()
			}
			require.Error(t, err, "direct-only channel accepted relay migration")
			require.Equal(t, string(channelPathDirect), channel.Path())
			require.Empty(t, fallback.sent)
		})
	}
}
func TestClosedServerRetainsTokenConfiguration(t *testing.T) {
	srv := NewLinkSocksServer(DefaultServerOption().WithLogger(zerolog.Nop()))
	_, err := srv.AddReverseToken(&ReverseTokenOptions{Token: "boundary-parent", AllowManageConnector: true})
	require.NoError(t, err)
	srv.Close()
	_, err = srv.AddForwardToken("after-close-forward")
	require.NoError(t, err)
	_, err = srv.AddReverseToken(&ReverseTokenOptions{Token: "after-close-provider", AllowManageConnector: true})
	require.NoError(t, err)
	_, err = srv.AddConnectorToken("after-close-connector", "boundary-parent")
	require.NoError(t, err)
}

func TestFailedDialReleasesChannelState(t *testing.T) {
	for _, reason := range []string{"access-denied", "connection-refused"} {
		t.Run(reason, func(t *testing.T) {
			opt := NewDefaultRelayOption().WithChannelCleanupDelay(10 * time.Millisecond)
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			require.NoError(t, err)
			port := listener.Addr().(*net.TCPAddr).Port
			require.NoError(t, listener.Close())
			if reason == "access-denied" {
				ac, err := NewAccessControl([]AccessRule{{Addrs: []string{"127.0.0.2"}, Ports: []PortSpec{SinglePort(port)}}})
				require.NoError(t, err)
				opt.WithDialAccessControl(ac)
			}
			relay := NewRelay(zerolog.Nop(), opt)
			defer relay.Close()
			id := uuid.New()
			relay.messageQueues.Store(id, make(chan BaseMessage, 1))
			writer := &recordingWriter{}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = relay.HandleNetworkConnection(ctx, writer, ConnectMessage{ChannelID: id, Protocol: "tcp", Address: "127.0.0.1", Port: port})
			require.NotEmpty(t, writer.sent)
			resp, ok := writer.sent[0].(ConnectResponseMessage)
			require.True(t, ok)
			require.False(t, resp.Success)
			time.Sleep(100 * time.Millisecond)
			_, hasQueue := relay.messageQueues.Load(id)
			_, hasChannel := relay.logicalChannel(id)
			if hasQueue || hasChannel {
				t.Errorf("failed dial retained channel state: queue=%t logical_channel=%t", hasQueue, hasChannel)
			}
		})
	}
}

func TestFailedSOCKSConnectionClearsServerChannels(t *testing.T) {
	srv, url := newClientLifecycleServer(t)
	_, address := startRegressionProxyClient(t, url, "lifecycle", "127.0.0.1", ProtocolVersionV1)
	target, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	port := target.Addr().(*net.TCPAddr).Port
	require.NoError(t, target.Close())
	for range 3 {
		conn := openRegressionSOCKS(t, address)
		_, err := conn.Write([]byte{5, 1, 0, 1, 127, 0, 0, 1, byte(port >> 8), byte(port)})
		require.NoError(t, err)
		reply := make([]byte, 10)
		_, err = io.ReadFull(conn, reply)
		require.NoError(t, err)
		require.NotEqual(t, byte(0), reply[1], "the destination should refuse the connection")
		require.NoError(t, conn.Close())
	}
	count := func() (int, int) {
		queues, channels := 0, 0
		srv.relay.messageQueues.Range(func(_, _ any) bool {
			queues++
			return true
		})
		srv.relay.logicalChannels.Range(func(_, _ any) bool {
			channels++
			return true
		})
		return queues, channels
	}
	deadline := time.Now().Add(channelCleanupDelay + time.Second)
	for time.Now().Before(deadline) {
		queues, channels := count()
		if queues == 0 && channels == 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	queues, channels := count()
	t.Fatalf("failed SOCKS requests left %d queues and %d logical channels on the server", queues, channels)
}

func TestWebCancelStopsActiveBackendRequest(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		t.Run(method, func(t *testing.T) {
			started := make(chan struct{})
			canceled := make(chan struct{})
			release := make(chan struct{})
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				close(started)
				select {
				case <-r.Context().Done():
					close(canceled)
				case <-release:
				}
			}))
			defer backend.Close()
			defer close(release)
			ws, _ := newLifecycleWebSocketPair(t)
			c := &webConn{
				opt: WebOption{Backends: []string{backend.URL}}, ws: ws.conn,
				log: zerolog.Nop(), client: backend.Client(),
				pending:    make(map[uuid.UUID]*webPendingRequest),
				webSockets: make(map[uuid.UUID]*webSocketChannel),
				sem:        make(chan struct{}, 1),
			}
			id := uuid.New()
			hasBody := method == http.MethodPost
			require.NoError(t, c.handleMessage(WebRequestMessage{ChannelID: id, Method: method, Path: "/", HasBody: hasBody}))
			if hasBody {
				require.NoError(t, c.handleMessage(WebDataMessage{ChannelID: id, Data: []byte("test"), End: true}))
			}
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("backend request did not start")
			}
			require.NoError(t, c.handleMessage(WebCancelMessage{ChannelID: id}))
			select {
			case <-canceled:
			case <-time.After(300 * time.Millisecond):
				t.Fatal("active backend request survived WebCancel")
			}
		})
	}
}

func TestBinaryProtocolDoesNotSilentlyTruncateFields(t *testing.T) {
	id := uuid.New()
	long := strings.Repeat("x", 300)
	for _, tc := range []struct {
		name string
		msg  BaseMessage
	}{
		{"auth-token", AuthMessage{Token: long, Instance: id}},
		{"connector-token", ConnectorMessage{ChannelID: id, ConnectorToken: long, Operation: "add"}},
		{"tcp-address", ConnectMessage{ChannelID: id, Protocol: "tcp", Address: long, Port: 80}},
		{"tcp-port", ConnectMessage{ChannelID: id, Protocol: "tcp", Address: "127.0.0.1", Port: 65536 + 80}},
		{"udp-target", DataMessage{ChannelID: id, Protocol: "udp", Data: []byte("data"), TargetAddr: long, TargetPort: 80}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			packed, err := PackMessageWithVersion(tc.msg, ProtocolVersionV1)
			if err != nil {
				return
			}
			parsed, err := ParseMessage(packed)
			if err != nil {
				t.Fatalf("serializer emitted a frame rejected by its parser: %v", err)
			}
			if !reflect.DeepEqual(tc.msg, parsed) {
				t.Error("serializer accepted an out-of-range field but changed its value on the wire")
			}
		})
	}
}
