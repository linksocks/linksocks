package linksocks

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func newLifecycleWebSocketPair(t *testing.T) (*WSConn, *WSConn) {
	t.Helper()
	accepted := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err == nil {
			accepted <- conn
		}
	}))
	t.Cleanup(server.Close)

	raw, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })

	select {
	case peer := <-accepted:
		t.Cleanup(func() { _ = peer.Close() })
		return NewWSConn(peer, "server", zerolog.Nop()), NewWSConn(raw, "client", zerolog.Nop())
	case <-time.After(time.Second):
		t.Fatal("WebSocket connection was not accepted")
		return nil, nil
	}
}

func TestDirectChannelBindSurvivesCapabilityLinkDeparture(t *testing.T) {
	server := NewLinkSocksServer(&ServerOption{Logger: zerolog.Nop(), DirectEnable: true})
	connector, connectorPeer := newLifecycleWebSocketPair(t)
	original, _ := newLifecycleWebSocketPair(t)
	survivor, _ := newLifecycleWebSocketPair(t)

	connectorID, originalID, survivorID := uuid.New(), uuid.New(), uuid.New()
	providerSession := uuid.New()
	const reverseToken = "reverse"
	const connectorToken = "connector"

	server.tokens[reverseToken] = 0
	server.connectorTokens[connectorToken] = reverseToken
	server.clients[connectorID] = connector
	server.clients[originalID] = original
	server.clients[survivorID] = survivor
	server.clientMeta[connectorID] = &directClientMeta{
		InternalToken: connectorToken, ReverseToken: reverseToken, Role: directClientRoleConnector,
	}
	for _, id := range []uuid.UUID{originalID, survivorID} {
		server.clientMeta[id] = &directClientMeta{InternalToken: reverseToken, Role: directClientRoleReverse}
		server.markClientSupportsDirect(id, LogMessage{
			Msg: DirectClientHelloPrefix + "direct_signaling=1;session_id=" + providerSession.String(),
		})
	}
	server.tokenClients[reverseToken] = []clientInfo{{ID: originalID, Conn: original}, {ID: survivorID, Conn: survivor}}
	server.tokenClients[connectorToken] = []clientInfo{{ID: connectorID, Conn: connector}}

	require.True(t, server.handleCommonDispatcherMessage(DirectCapabilitiesMessage{
		SessionID: providerSession, ProtocolVersion: ProtocolVersionV2, Sealed: true,
	}, original, originalID))
	require.Same(t, original, server.findDirectPeer(providerSession, connector),
		"the original capability announcement should resolve the provider")

	require.NoError(t, original.Close())
	server.cleanupConnection(originalID, reverseToken)

	_ = connectorPeer.conn.SetReadDeadline(time.Now().Add(time.Second))
	msg, err := connectorPeer.ReadMessage()
	require.NoError(t, err)
	partners, ok := msg.(PartnersMessage)
	require.True(t, ok, "expected partners update, got %T", msg)
	require.Equal(t, 1, partners.Count, "the other WebSocket of this provider remains online")
	require.Nil(t, partners.DepartedSessionID, "the provider session has not departed")

	channelID := uuid.New()
	server.bindDirectChannel(channelID, providerSession, connector, directClientRoleConnector, reverseToken)
	require.Same(t, survivor, server.boundProviderFor(channelID),
		"the surviving WebSocket of the bound provider must still be found")
}

func TestConnectorRebindPreservesTokenOwnership(t *testing.T) {
	server := NewLinkSocksServer(&ServerOption{Logger: zerolog.Nop(), DirectEnable: true})
	defer server.Close()
	const reverseToken = "reverse"
	const ownerToken = "connector-owner"
	const otherToken = "connector-other"
	server.tokens[reverseToken] = 0
	server.connectorTokens[ownerToken] = reverseToken
	server.connectorTokens[otherToken] = reverseToken

	register := func(token string, role directClientRole, sessionID uuid.UUID) (uuid.UUID, *WSConn) {
		id := uuid.New()
		ws, _ := newLifecycleWebSocketPair(t)
		meta := &directClientMeta{InternalToken: token, Role: role, SupportsDirect: true, DirectSessionID: sessionID}
		if role == directClientRoleConnector {
			meta.ReverseToken = reverseToken
		}
		server.clients[id] = ws
		server.clientMeta[id] = meta
		server.tokenClients[token] = append(server.tokenClients[token], clientInfo{ID: id, Conn: ws})
		return id, ws
	}

	providerSession := uuid.New()
	ownerSession := uuid.New()
	_, provider := register(reverseToken, directClientRoleReverse, providerSession)
	ownerID, owner := register(ownerToken, directClientRoleConnector, ownerSession)
	channelID := uuid.New()
	server.bindDirectChannel(channelID, providerSession, owner, directClientRoleConnector, reverseToken)
	server.bindChannelPeer(channelID, owner, directClientRoleConnector, reverseToken)
	require.Same(t, provider, server.boundProviderFor(channelID))

	require.NoError(t, owner.Close())
	server.cleanupConnection(ownerID, ownerToken)
	_, unrelated := register(otherToken, directClientRoleConnector, uuid.New())
	server.rebindConnectorChannels(reverseToken, unrelated)
	server.connCache.mu.RLock()
	got := server.connCache.channelIDToConnector[channelID]
	server.connCache.mu.RUnlock()
	require.NotSame(t, unrelated, got, "a connector using a different token took ownership of an existing channel")

	_, reconnected := register(ownerToken, directClientRoleConnector, ownerSession)
	server.rebindConnectorChannels(reverseToken, reconnected)
	server.connCache.mu.RLock()
	got = server.connCache.channelIDToConnector[channelID]
	server.connCache.mu.RUnlock()
	require.Same(t, reconnected, got, "the channel owner must be able to reconnect")
}

func TestConnectorDisconnectNotifiesProvider(t *testing.T) {
	server := NewLinkSocksServer(&ServerOption{Logger: zerolog.Nop()})
	defer server.Close()
	connector, connectorPeer := newLifecycleWebSocketPair(t)
	provider, providerPeer := newLifecycleWebSocketPair(t)
	connectorID, channelID := uuid.New(), uuid.New()
	const reverseToken = "reverse"
	const connectorToken = "connector"
	connector.serverPrincipal = &serverChannelPrincipal{token: connectorToken, role: directClientRoleConnector}
	provider.serverPrincipal = &serverChannelPrincipal{token: reverseToken, role: directClientRoleReverse}
	server.clients[connectorID] = connector
	server.connectorTokens[connectorToken] = reverseToken
	server.connCache.channelIDToConnectorToken[channelID] = connectorToken
	server.connCache.channelIDToConnector[channelID] = connector
	server.connCache.channelIDToClient[channelID] = provider

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.connectorMessageDispatcher(ctx, connector, reverseToken, connectorID)
	}()
	defer func() {
		cancel()
		_ = connector.Close()
		<-done
	}()

	require.NoError(t, connectorPeer.WriteMessage(DisconnectMessage{ChannelID: channelID}))
	require.Eventually(t, func() bool {
		server.connCache.mu.RLock()
		defer server.connCache.mu.RUnlock()
		return server.connCache.channelIDToConnector[channelID] == nil &&
			server.connCache.channelIDToClient[channelID] == nil
	}, time.Second, 10*time.Millisecond, "disconnect did not clean up the channel")

	require.NoError(t, providerPeer.conn.SetReadDeadline(time.Now().Add(250*time.Millisecond)))
	message, err := providerPeer.ReadMessage()
	if err != nil {
		_ = connectorPeer.conn.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
		echo, echoErr := connectorPeer.ReadMessage()
		t.Fatalf("provider did not receive disconnect: %v; connector received %T (%v)", err, echo, echoErr)
	}
	disconnect, ok := message.(DisconnectMessage)
	require.True(t, ok, "expected disconnect, got %T", message)
	require.Equal(t, channelID, disconnect.ChannelID)
}

func TestConnectorChannelCleanupRemovesTokenIndex(t *testing.T) {
	server := NewLinkSocksServer(&ServerOption{Logger: zerolog.Nop()})
	defer server.Close()
	connector, _ := newLifecycleWebSocketPair(t)
	const token = "reverse"
	active := uuid.New()
	server.bindDirectChannel(active, uuid.Nil, connector, directClientRoleConnector, token)
	for i := 0; i < 64; i++ {
		channelID := uuid.New()
		server.bindDirectChannel(channelID, uuid.Nil, connector, directClientRoleConnector, token)
		server.cleanupConnectorChannel(channelID)
	}
	server.connCache.mu.RLock()
	ids := append([]uuid.UUID(nil), server.connCache.tokenCache[token]...)
	server.connCache.mu.RUnlock()
	require.Len(t, ids, 1, "closed channel IDs accumulated in the token index")
	require.Equal(t, active, ids[0], "cleanup removed the active channel index")
	server.cleanupConnectorChannel(active)
	server.connCache.mu.RLock()
	remaining := len(server.connCache.tokenCache[token])
	server.connCache.mu.RUnlock()
	require.Zero(t, remaining, "the final closed channel remained indexed")
}

func TestTransportGraceNotifiesSurvivingChannelPeer(t *testing.T) {
	for _, departedRole := range []directClientRole{directClientRoleReverse, directClientRoleConnector} {
		t.Run(string(departedRole), func(t *testing.T) {
			server := NewLinkSocksServer(&ServerOption{Logger: zerolog.Nop()})
			connector, connectorPeer := newLifecycleWebSocketPair(t)
			provider, providerPeer := newLifecycleWebSocketPair(t)
			channelID := uuid.New()

			server.connCache.channelIDToConnector[channelID] = connector
			server.connCache.channelIDToClient[channelID] = provider

			departed, survivingPeer := provider, connectorPeer
			if departedRole == directClientRoleConnector {
				departed, survivingPeer = connector, providerPeer
			}
			require.NoError(t, departed.Close())

			server.scheduleChannelGraceCleanup(departed, 10*time.Millisecond)
			require.Eventually(t, func() bool {
				server.connCache.mu.RLock()
				defer server.connCache.mu.RUnlock()
				return server.connCache.channelIDToConnector[channelID] == nil &&
					server.connCache.channelIDToClient[channelID] == nil
			}, 2*time.Second, 10*time.Millisecond, "expired channel was not removed")

			_ = survivingPeer.conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
			msg, err := survivingPeer.ReadMessage()
			require.NoError(t, err, "the surviving peer must receive a disconnect after transport grace")
			disc, ok := msg.(DisconnectMessage)
			require.True(t, ok, "expected disconnect, got %T", msg)
			require.Equal(t, channelID, disc.ChannelID)
		})
	}
}
