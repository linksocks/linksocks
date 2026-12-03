package linksocks

import "github.com/google/uuid"

// serverChannelPrincipal identifies the authenticated token and role, independent
// of the particular transport link carrying a channel's messages.
type serverChannelPrincipal struct {
	token string
	role  directClientRole
}

func sameServerPrincipal(a, b *serverChannelPrincipal) bool {
	return a != nil && b != nil && *a == *b
}

func serverChannelMessageID(msg BaseMessage) (uuid.UUID, bool) {
	switch m := msg.(type) {
	case ConnectMessage:
		return m.ChannelID, true
	case ChannelOpenMessage:
		return m.ChannelID, true
	case ChannelBindMessage:
		return m.ChannelID, true
	case DataMessage:
		return m.ChannelID, true
	case SealedMessage:
		return m.ChannelID, true
	case ConnectResponseMessage:
		return m.ChannelID, true
	case DisconnectMessage:
		return m.ChannelID, true
	case ChannelMigrateMessage:
		return m.ChannelID, true
	case ChannelMigrateAckMessage:
		return m.ChannelID, true
	case ChannelDataAckMessage:
		return m.ChannelID, true
	case ChannelAuthMessage:
		return m.ChannelID, true
	default:
		return uuid.Nil, false
	}
}

// authorizeChannelMessage checks authenticated channel ownership, not the
// destination of the proxied traffic. A token may use several transport links.
func (s *LinkSocksServer) authorizeChannelMessage(ws *WSConn, clientID uuid.UUID, msg BaseMessage) bool {
	principal := ws.serverPrincipal
	if principal == nil {
		return false
	}
	id, isChannel := serverChannelMessageID(msg)
	var peer *WSConn
	if bind, ok := msg.(ChannelBindMessage); ok {
		peer = s.findDirectPeer(bind.PeerSessionID, ws)
	}
	// A sealed frame may arrive on another link before its channel open.
	if _, sealed := msg.(SealedMessage); sealed && principal.role == directClientRoleForward {
		if _, known := s.relay.serverChannelOwners.Load(id); !known && s.relay.secure != nil {
			s.relay.secure.awaitChannel(id, sealedClaimWait)
		}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || s.clients[clientID] != ws {
		return false
	}
	if !isChannel {
		return true
	}
	if id == uuid.Nil {
		return false
	}

	s.connCache.mu.Lock()
	defer s.connCache.mu.Unlock()
	cache := s.connCache
	owner := cache.channelIDToConnectorToken[id]
	localOwner, local := s.relay.serverChannelOwners.Load(id)
	open, plainOpen := msg.(ConnectMessage)
	secureOpen, encryptedOpen := msg.(ChannelOpenMessage)
	isOpen := plainOpen || encryptedOpen
	resume := (plainOpen && open.Resume) || (encryptedOpen && secureOpen.Resume)
	_, binding := msg.(ChannelBindMessage)

	if local {
		if !sameServerPrincipal(principal, localOwner.(*serverChannelPrincipal)) {
			return false
		}
		if isOpen {
			return principal.role == directClientRoleForward && resume
		}
		return !binding
	}
	if principal.role == directClientRoleForward {
		if owner != "" || cache.channelIDToConnector[id] != nil || cache.channelIDToClient[id] != nil || !isOpen {
			return false
		}
		if !resume {
			s.relay.serverChannelOwners.Store(id, principal)
		}
		return true
	}
	if principal.role == directClientRoleReverse && isOpen {
		return false
	}
	if owner != "" {
		if principal.role == directClientRoleConnector {
			if principal.token != owner {
				return false
			}
			if binding && peer != nil && peer.serverPrincipal != nil &&
				peer.serverPrincipal.token != s.connectorTokens[owner] {
				return false
			}
			return true
		}
		if principal.role != directClientRoleReverse || s.connectorTokens[owner] != principal.token {
			return false
		}
		if provider := cache.channelIDToClient[id]; provider != nil {
			if provider != ws && !sameServerPrincipal(provider.serverPrincipal, principal) {
				return false
			}
		} else if !binding {
			return false
		}
		if binding && peer != nil && (peer.serverPrincipal == nil || peer.serverPrincipal.token != owner) {
			return false
		}
		return true
	}
	// New connector channels may begin with an open, pipelined data, or a
	// direct binding. A reverse peer may establish a direct binding only
	// with a connector that has actually been paired with it.
	var connectorToken, reverseToken string
	switch principal.role {
	case directClientRoleConnector:
		switch msg.(type) {
		case ConnectMessage, ChannelOpenMessage, DataMessage, SealedMessage, ChannelBindMessage:
		default:
			return false
		}
		connectorToken = principal.token
		reverseToken = s.connectorTokens[connectorToken]
	case directClientRoleReverse:
		if !binding || peer == nil || peer.serverPrincipal == nil || peer.serverPrincipal.role != directClientRoleConnector {
			return false
		}
		connectorToken = peer.serverPrincipal.token
		reverseToken = s.connectorTokens[connectorToken]
		if reverseToken != principal.token {
			return false
		}
	default:
		return false
	}
	if reverseToken == "" {
		return false
	}
	if cache.channelIDToConnector[id] != nil || cache.channelIDToClient[id] != nil {
		return false
	}
	cache.channelIDToConnectorToken[id] = connectorToken
	if !containsChannelID(cache.tokenCache[reverseToken], id) {
		cache.tokenCache[reverseToken] = append(cache.tokenCache[reverseToken], id)
	}
	return true
}
