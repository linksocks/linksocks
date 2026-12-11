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

func TestConnectorTerminalDisconnectFollowsQueuedData(t *testing.T) {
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
	server.clientMeta[connectorID] = &directClientMeta{
		InternalToken: connectorToken,
		ReverseToken:  reverseToken,
		Role:          directClientRoleConnector,
	}
	server.connectorTokens[connectorToken] = reverseToken
	server.connCache.channelIDToConnectorToken[channelID] = connectorToken
	server.connCache.channelIDToConnector[channelID] = connector
	server.connCache.channelIDToClient[channelID] = provider
	od := newOrphanData()
	server.connCache.orphanQueues[channelID] = od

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

	require.NoError(t, connectorPeer.WriteMessage(DataMessage{ChannelID: channelID, Data: []byte("payload")}))
	require.NoError(t, connectorPeer.WriteMessage(DisconnectMessage{ChannelID: channelID}))

	require.Eventually(t, func() bool { return len(od.queue) == 2 }, time.Second, 10*time.Millisecond,
		"payload and terminal disconnect were not queued")
	first := <-od.queue
	second := <-od.queue
	data, ok := first.(DataMessage)
	require.True(t, ok, "first queued message = %T, want DataMessage", first)
	require.Equal(t, "payload", string(data.Data))
	disconnect, ok := second.(DisconnectMessage)
	require.True(t, ok, "second queued message = %T, want DisconnectMessage", second)
	require.False(t, disconnect.CloseWrite)

	require.NoError(t, provider.WriteMessage(first))
	require.NoError(t, provider.WriteMessage(second))
	require.NoError(t, providerPeer.conn.SetReadDeadline(time.Now().Add(time.Second)))
	firstDelivered, err := providerPeer.ReadMessage()
	require.NoError(t, err)
	deliveredData, ok := firstDelivered.(DataMessage)
	require.True(t, ok, "first provider message = %T, want DataMessage", firstDelivered)
	require.Equal(t, "payload", string(deliveredData.Data))
	secondDelivered, err := providerPeer.ReadMessage()
	require.NoError(t, err)
	deliveredDisconnect, ok := secondDelivered.(DisconnectMessage)
	require.True(t, ok, "second provider message = %T, want DisconnectMessage", secondDelivered)
	require.Equal(t, channelID, deliveredDisconnect.ChannelID)

	server.cleanupConnectorChannel(channelID)
}

func TestConnectorReturnWorkerClosesChannelAfterFailedConnectResponse(t *testing.T) {
	server := NewLinkSocksServer(&ServerOption{Logger: zerolog.Nop()})
	defer server.Close()
	serverWS, clientWS := newLifecycleWebSocketPair(t)
	channelID := uuid.New()

	server.connCache.mu.Lock()
	server.connCache.channelIDToConnector[channelID] = serverWS
	server.connCache.mu.Unlock()

	server.bufferConnectorReturn(channelID, ConnectResponseMessage{
		ChannelID: channelID,
		Success:   false,
		Error:     "connection refused",
	}, nil)

	require.NoError(t, clientWS.conn.SetReadDeadline(time.Now().Add(time.Second)))
	msg, err := clientWS.ReadMessage()
	require.NoError(t, err)
	response, ok := msg.(ConnectResponseMessage)
	require.True(t, ok, "received %T, want ConnectResponseMessage", msg)
	require.False(t, response.Success)
	require.Equal(t, "connection refused", response.Error)

	require.Eventually(t, func() bool {
		server.connCache.mu.RLock()
		defer server.connCache.mu.RUnlock()
		_, exists := server.connCache.returnQueues[channelID]
		return !exists
	}, time.Second, 10*time.Millisecond, "failed connect response did not clean up its channel")
}

func TestUnsupportedHalfClosePreservesConnectorPayloadOrder(t *testing.T) {
	server := NewLinkSocksServer(&ServerOption{Logger: zerolog.Nop()})
	defer server.Close()
	connector, connectorPeer := newLifecycleWebSocketPair(t)
	provider, providerPeer := newLifecycleWebSocketPair(t)
	channelID := uuid.New()
	connector.serverPrincipal = &serverChannelPrincipal{token: "connector", role: directClientRoleConnector}
	provider.serverPrincipal = &serverChannelPrincipal{token: "reverse", role: directClientRoleReverse}
	od := newOrphanData()

	server.connCache.mu.Lock()
	server.connCache.channelIDToConnector[channelID] = connector
	server.connCache.channelIDToClient[channelID] = provider
	server.connCache.orphanQueues[channelID] = od
	server.connCache.mu.Unlock()

	require.NoError(t, od.enqueue(DataMessage{ChannelID: channelID, Data: []byte("before-half-close")}, server.relay.done))
	server.closeChannelForUnsupportedHalfClose(channelID, connector, provider)

	first := <-od.queue
	second := <-od.queue
	data, ok := first.(DataMessage)
	require.True(t, ok, "first queued message = %T, want DataMessage", first)
	require.Equal(t, "before-half-close", string(data.Data))
	disconnect, ok := second.(DisconnectMessage)
	require.True(t, ok, "second queued message = %T, want DisconnectMessage", second)
	require.False(t, disconnect.CloseWrite)
	require.Equal(t, "peer does not support TCP half-close", disconnect.Error)

	require.NoError(t, connectorPeer.conn.SetReadDeadline(time.Now().Add(time.Second)))
	connectorMessage, err := connectorPeer.ReadMessage()
	require.NoError(t, err)
	connectorDisconnect, ok := connectorMessage.(DisconnectMessage)
	require.True(t, ok, "connector received %T, want DisconnectMessage", connectorMessage)
	require.Equal(t, channelID, connectorDisconnect.ChannelID)

	require.NoError(t, provider.WriteMessage(first))
	require.NoError(t, provider.WriteMessage(second))
	require.NoError(t, providerPeer.conn.SetReadDeadline(time.Now().Add(time.Second)))
	providerFirst, err := providerPeer.ReadMessage()
	require.NoError(t, err)
	providerData, ok := providerFirst.(DataMessage)
	require.True(t, ok, "provider received %T, want DataMessage", providerFirst)
	require.Equal(t, "before-half-close", string(providerData.Data))
	providerSecond, err := providerPeer.ReadMessage()
	require.NoError(t, err)
	providerDisconnect, ok := providerSecond.(DisconnectMessage)
	require.True(t, ok, "provider received %T, want DisconnectMessage", providerSecond)
	require.Equal(t, channelID, providerDisconnect.ChannelID)

	server.cleanupConnectorChannel(channelID)
}

func TestConnectorControlMessageFollowsQueuedData(t *testing.T) {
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
	server.clientMeta[connectorID] = &directClientMeta{
		InternalToken: connectorToken,
		ReverseToken:  reverseToken,
		Role:          directClientRoleConnector,
	}
	server.connectorTokens[connectorToken] = reverseToken
	server.connCache.channelIDToConnectorToken[channelID] = connectorToken
	server.connCache.channelIDToConnector[channelID] = connector
	server.connCache.channelIDToClient[channelID] = provider
	od := newOrphanData()
	server.connCache.orphanQueues[channelID] = od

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

	require.NoError(t, connectorPeer.WriteMessage(DataMessage{ChannelID: channelID, Data: []byte("payload")}))
	require.NoError(t, connectorPeer.WriteMessage(ChannelDataAckMessage{ChannelID: channelID, Sequence: 1}))
	require.Eventually(t, func() bool { return len(od.queue) == 2 }, time.Second, 10*time.Millisecond,
		"data and channel acknowledgement were not queued")

	first := <-od.queue
	second := <-od.queue
	data, ok := first.(DataMessage)
	require.True(t, ok, "first queued message = %T, want DataMessage", first)
	require.Equal(t, "payload", string(data.Data))
	ack, ok := second.(ChannelDataAckMessage)
	require.True(t, ok, "second queued message = %T, want ChannelDataAckMessage", second)
	require.Equal(t, uint64(1), ack.Sequence)

	require.NoError(t, provider.WriteMessage(first))
	require.NoError(t, provider.WriteMessage(second))
	require.NoError(t, providerPeer.conn.SetReadDeadline(time.Now().Add(time.Second)))
	firstDelivered, err := providerPeer.ReadMessage()
	require.NoError(t, err)
	deliveredData, ok := firstDelivered.(DataMessage)
	require.True(t, ok, "provider received %T, want DataMessage", firstDelivered)
	require.Equal(t, "payload", string(deliveredData.Data))
	secondDelivered, err := providerPeer.ReadMessage()
	require.NoError(t, err)
	deliveredAck, ok := secondDelivered.(ChannelDataAckMessage)
	require.True(t, ok, "provider received %T, want ChannelDataAckMessage", secondDelivered)
	require.Equal(t, uint64(1), deliveredAck.Sequence)

	server.cleanupConnectorChannel(channelID)
}

func TestConnectorPumpRetriesControlMessageAfterProviderReconnect(t *testing.T) {
	server := NewLinkSocksServer(&ServerOption{Logger: zerolog.Nop()})
	defer server.Close()
	server.connectorWait = 3 * time.Second
	server.transportGrace = 5 * time.Second

	reverseToken := "reverse-control-retry"
	connectorToken := "connector-control-retry"
	server.mu.Lock()
	server.tokens[reverseToken] = 0
	server.connectorTokens[connectorToken] = reverseToken
	server.mu.Unlock()

	connector, connectorPeer := newLifecycleWebSocketPair(t)
	connectorID := uuid.New()
	connector.serverPrincipal = &serverChannelPrincipal{token: connectorToken, role: directClientRoleConnector}
	server.mu.Lock()
	server.clients[connectorID] = connector
	server.clientMeta[connectorID] = &directClientMeta{
		InternalToken: connectorToken,
		ReverseToken:  reverseToken,
		Role:          directClientRoleConnector,
	}
	server.mu.Unlock()

	provider1, provider1Peer := newLifecycleWebSocketPair(t)
	provider1ID := uuid.New()
	provider1.serverPrincipal = &serverChannelPrincipal{token: reverseToken, role: directClientRoleReverse}
	server.mu.Lock()
	server.clients[provider1ID] = provider1
	server.clientMeta[provider1ID] = &directClientMeta{
		InternalToken: reverseToken,
		Role:          directClientRoleReverse,
	}
	server.tokenClients[reverseToken] = []clientInfo{{ID: provider1ID, Conn: provider1}}
	server.notifyTokenAvailabilityLocked(reverseToken)
	server.mu.Unlock()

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

	channelID := uuid.New()
	require.NoError(t, connectorPeer.WriteMessage(ConnectMessage{
		Protocol:  "tcp",
		Address:   "example.test",
		Port:      443,
		ChannelID: channelID,
	}))

	require.NoError(t, provider1Peer.conn.SetReadDeadline(time.Now().Add(time.Second)))
	firstBind, err := provider1Peer.ReadMessage()
	require.NoError(t, err)
	bind, ok := firstBind.(ConnectMessage)
	require.True(t, ok, "first provider received %T, want ConnectMessage", firstBind)
	require.Equal(t, channelID, bind.ChannelID)

	require.NoError(t, provider1.Close())
	server.cleanupConnection(provider1ID, reverseToken)
	require.NoError(t, connectorPeer.WriteMessage(ChannelDataAckMessage{ChannelID: channelID, Sequence: 7}))
	require.Eventually(t, func() bool {
		return server.GetConnectorWaitCount(reverseToken) > 0
	}, time.Second, 10*time.Millisecond, "pump did not wait for a replacement provider")

	provider2, provider2Peer := newLifecycleWebSocketPair(t)
	provider2ID := uuid.New()
	provider2.serverPrincipal = &serverChannelPrincipal{token: reverseToken, role: directClientRoleReverse}
	server.mu.Lock()
	server.clients[provider2ID] = provider2
	server.clientMeta[provider2ID] = &directClientMeta{
		InternalToken: reverseToken,
		Role:          directClientRoleReverse,
	}
	server.tokenClients[reverseToken] = append(server.tokenClients[reverseToken], clientInfo{ID: provider2ID, Conn: provider2})
	server.notifyTokenAvailabilityLocked(reverseToken)
	server.mu.Unlock()

	require.NoError(t, provider2Peer.conn.SetReadDeadline(time.Now().Add(2*time.Second)))
	secondBind, err := provider2Peer.ReadMessage()
	require.NoError(t, err)
	rebind, ok := secondBind.(ConnectMessage)
	require.True(t, ok, "replacement provider received %T, want ConnectMessage", secondBind)
	require.Equal(t, channelID, rebind.ChannelID)

	retriedControl, err := provider2Peer.ReadMessage()
	require.NoError(t, err)
	ack, ok := retriedControl.(ChannelDataAckMessage)
	require.True(t, ok, "replacement provider received %T, want ChannelDataAckMessage", retriedControl)
	require.Equal(t, uint64(7), ack.Sequence)

	server.cleanupConnectorChannel(channelID)
}

func TestMessageDispatcherBackpressureIsChannelScoped(t *testing.T) {
	oldWait := sharedDispatcherBackpressureWait
	sharedDispatcherBackpressureWait = 20 * time.Millisecond
	defer func() { sharedDispatcherBackpressureWait = oldWait }()

	server := NewLinkSocksServer(&ServerOption{Logger: zerolog.Nop()})
	defer server.Close()
	ws, peer := newLifecycleWebSocketPair(t)
	clientID := uuid.New()
	principal := &serverChannelPrincipal{token: "forward", role: directClientRoleForward}
	ws.serverPrincipal = principal
	server.mu.Lock()
	server.clients[clientID] = ws
	server.clientMeta[clientID] = &directClientMeta{InternalToken: "forward", Role: directClientRoleForward}
	server.mu.Unlock()

	blockedChannelID := uuid.New()
	activeChannelID := uuid.New()
	server.relay.serverChannelOwners.Store(blockedChannelID, principal)
	server.relay.serverChannelOwners.Store(activeChannelID, principal)
	blockedQueue := make(chan BaseMessage, 1)
	blockedQueue <- DataMessage{ChannelID: blockedChannelID, Data: []byte("occupied")}
	activeQueue := make(chan BaseMessage, 1)
	server.relay.messageQueues.Store(blockedChannelID, blockedQueue)
	server.relay.messageQueues.Store(activeChannelID, activeQueue)

	ctx, cancel := context.WithCancel(context.Background())
	dispatchDone := make(chan struct{})
	go func() {
		defer close(dispatchDone)
		_ = server.messageDispatcher(ctx, ws, clientID)
	}()
	defer func() {
		cancel()
		_ = ws.Close()
		<-dispatchDone
	}()

	require.NoError(t, peer.WriteMessage(DataMessage{ChannelID: blockedChannelID, Data: []byte("overflow")}))
	require.NoError(t, peer.WriteMessage(DataMessage{ChannelID: activeChannelID, Data: []byte("deliver")}))

	select {
	case message := <-activeQueue:
		data, ok := message.(DataMessage)
		require.True(t, ok, "active channel received %T, want DataMessage", message)
		require.Equal(t, "deliver", string(data.Data))
	case <-time.After(time.Second):
		t.Fatal("a saturated channel blocked delivery to another channel on the same WebSocket")
	}

	_, exists := server.relay.messageQueues.Load(blockedChannelID)
	require.False(t, exists, "the overloaded channel was not terminated")
}

func TestServerCloseClosesConnectorQueues(t *testing.T) {
	server := NewLinkSocksServer(&ServerOption{Logger: zerolog.Nop()})
	orphan := newOrphanData()
	returnPath := newOrphanData()
	orphan.timer = time.AfterFunc(time.Hour, func() {})
	returnPath.timer = time.AfterFunc(time.Hour, func() {})
	channelID := uuid.New()

	server.connCache.mu.Lock()
	server.connCache.orphanQueues[channelID] = orphan
	server.connCache.returnQueues[channelID] = returnPath
	server.connCache.channelIDToClient[channelID] = &WSConn{}
	server.connCache.channelIDToConnector[channelID] = &WSConn{}
	server.connCache.channelIDToConnectorToken[channelID] = "connector"
	server.connCache.tokenCache["reverse"] = []uuid.UUID{channelID}
	server.connCache.pumpActive[channelID] = true
	server.connCache.mu.Unlock()

	server.Close()

	for name, od := range map[string]*orphanData{"orphan": orphan, "return": returnPath} {
		select {
		case <-od.done:
		default:
			t.Fatalf("%s queue was not closed during server shutdown", name)
		}
		require.True(t, od.closed, "%s queue remained open", name)
		require.False(t, od.timer.Stop(), "%s queue timer was not stopped", name)
	}

	server.connCache.mu.RLock()
	defer server.connCache.mu.RUnlock()
	require.Empty(t, server.connCache.orphanQueues)
	require.Empty(t, server.connCache.returnQueues)
	require.Empty(t, server.connCache.channelIDToClient)
	require.Empty(t, server.connCache.channelIDToConnector)
	require.Empty(t, server.connCache.channelIDToConnectorToken)
	require.Empty(t, server.connCache.tokenCache)
	require.Empty(t, server.connCache.pumpActive)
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
