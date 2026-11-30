package linksocks

import (
	"testing"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestRemoveConnectorTokenClearsOwnedChannelState(t *testing.T) {
	server := NewLinkSocksServer(&ServerOption{Logger: zerolog.Nop()})
	defer server.Close()
	const reverseToken = "reverse"
	const connectorToken = "connector"
	server.tokens[reverseToken] = 0
	server.connectorTokens[connectorToken] = reverseToken

	clientID := uuid.New()
	ws, _ := newLifecycleWebSocketPair(t)
	server.clients[clientID] = ws
	server.clientMeta[clientID] = &directClientMeta{
		InternalToken: connectorToken, ReverseToken: reverseToken, Role: directClientRoleConnector,
	}
	server.tokenClients[connectorToken] = []clientInfo{{ID: clientID, Conn: ws}}

	channelID := uuid.New()
	server.bindDirectChannel(channelID, uuid.Nil, ws, directClientRoleConnector, reverseToken)
	server.reserveOrphanQueue(channelID)
	server.connCache.mu.Lock()
	server.connCache.returnQueues[channelID] = &orphanData{queue: make(chan BaseMessage, 1)}
	server.connCache.mu.Unlock()

	require.True(t, server.RemoveToken(connectorToken))
	server.connCache.mu.RLock()
	defer server.connCache.mu.RUnlock()
	require.Nil(t, server.connCache.channelIDToConnector[channelID])
	require.Nil(t, server.connCache.channelIDToClient[channelID])
	require.Empty(t, server.connCache.channelIDToConnectorToken[channelID])
	require.NotContains(t, server.connCache.tokenCache[reverseToken], channelID)
	require.NotContains(t, server.connCache.orphanQueues, channelID)
	require.NotContains(t, server.connCache.returnQueues, channelID)
}

func TestRemoveReverseTokenClearsOwnedChannelState(t *testing.T) {
	server := NewLinkSocksServer(DefaultServerOption().WithLogger(zerolog.Nop()))
	defer server.Close()
	const reverseToken = "reverse"
	const connectorToken = "connector"
	server.tokens[reverseToken] = 0
	server.connectorTokens[connectorToken] = reverseToken

	clientID := uuid.New()
	ws, _ := newLifecycleWebSocketPair(t)
	server.clients[clientID] = ws
	server.clientMeta[clientID] = &directClientMeta{
		InternalToken: connectorToken, ReverseToken: reverseToken, Role: directClientRoleConnector,
	}
	server.tokenClients[connectorToken] = []clientInfo{{ID: clientID, Conn: ws}}

	channelID := uuid.New()
	server.bindDirectChannel(channelID, uuid.Nil, ws, directClientRoleConnector, reverseToken)
	server.reserveOrphanQueue(channelID)
	server.connCache.mu.Lock()
	server.connCache.returnQueues[channelID] = &orphanData{queue: make(chan BaseMessage, 1)}
	server.connCache.mu.Unlock()

	require.True(t, server.RemoveToken(reverseToken))
	server.connCache.mu.RLock()
	defer server.connCache.mu.RUnlock()
	require.Nil(t, server.connCache.channelIDToConnector[channelID])
	require.Nil(t, server.connCache.channelIDToClient[channelID])
	require.Empty(t, server.connCache.channelIDToConnectorToken[channelID])
	require.NotContains(t, server.connCache.tokenCache[reverseToken], channelID)
	require.NotContains(t, server.connCache.orphanQueues, channelID)
	require.NotContains(t, server.connCache.returnQueues, channelID)
}
