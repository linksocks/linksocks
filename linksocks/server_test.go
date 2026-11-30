package linksocks

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

// A connector link that died with a half-open TCP connection stays in
// s.clients: its last pong is stale (beyond the staleness window) but the
// server has not cleaned it up yet. rebindConnectorChannels must still point
// its channels at the fresh link, because a reconnect only ever happens once
// the old link is known-dead from the client side.
func TestRebindConnectorChannelsDetectsHalfOpenDeadLink(t *testing.T) {
	srv := NewLinkSocksServer(&ServerOption{})
	dead := &WSConn{label: "dead-half-open"}
	dead.lastPongMillis = time.Now().Add(-2 * time.Minute).UnixMilli()
	fresh := &WSConn{label: "fresh"}
	chID := uuid.New()
	token := "rev-token"

	// Both connector links belong to the same reverse token and connector identity.
	deadID, freshID := uuid.New(), uuid.New()
	const connectorToken = "connector-token"
	srv.mu.Lock()
	srv.clients[deadID] = dead
	srv.clientMeta[deadID] = &directClientMeta{
		InternalToken: connectorToken, ReverseToken: token, Role: directClientRoleConnector,
	}
	srv.clients[freshID] = fresh
	srv.clientMeta[freshID] = &directClientMeta{
		InternalToken: connectorToken, ReverseToken: token, Role: directClientRoleConnector,
	}
	srv.mu.Unlock()

	srv.connCache.mu.Lock()
	srv.connCache.tokenCache[token] = []uuid.UUID{chID}
	srv.connCache.channelIDToConnector[chID] = dead
	srv.connCache.channelIDToConnectorToken[chID] = connectorToken
	srv.connCache.mu.Unlock()

	srv.rebindConnectorChannels(token, fresh)

	srv.connCache.mu.RLock()
	got := srv.connCache.channelIDToConnector[chID]
	srv.connCache.mu.RUnlock()

	if got != fresh {
		t.Fatalf("channel still bound to stale link %p; want fresh %p: half-open link believed online",
			got, fresh)
	}
}
