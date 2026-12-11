package linksocks

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/rs/zerolog"
)

// LinkSocksServer represents a SOCKS5 over WebSocket protocol server
type LinkSocksServer struct {
	// Core components
	relay *Relay
	log   zerolog.Logger

	// Synchronization primitives
	mu         sync.RWMutex
	ready      chan struct{}
	cancelFunc context.CancelFunc
	closed     bool // Flag to track if server has been closed

	// WebSocket server configuration
	wsHost   string
	wsPort   int
	wsServer *http.Server

	// SOCKS server configuration
	socksHost       string
	portPool        *PortPool
	socksWaitClient bool
	connectorWait   time.Duration
	transportGrace  time.Duration

	// Client connections
	clients        map[uuid.UUID]*WSConn // Maps client ID to WebSocket connection
	pendingClients map[*WSConn]*wsClientAuth

	// Token management
	forwardTokens   map[string]struct{}             // Set of valid forward proxy tokens
	tokens          map[string]int                  // Maps reverse proxy tokens to ports
	tokenClients    map[string][]clientInfo         // Maps tokens to their connected clients
	tokenIndexes    map[string]int                  // Round-robin indexes for load balancing
	tokenOptions    map[string]*ReverseTokenOptions // options per token
	providerWaits   map[string]*providerWaitState
	connectorTokens map[string]string               // Maps connector tokens to their reverse tokens
	internalTokens  map[string]map[uuid.UUID]string // Provider token -> instance -> internal token
	internalOwners  map[string]providerInstance
	sha256TokenMap  map[string]string // Maps SHA256 tokens to original tokens

	// Per-token destination rules for connections dialed by this server.
	forwardTokenAC map[string]*AccessControl

	// Connector management
	connCache *connectorCache

	// Active SOCKS servers
	socksTasks                map[int]*socksTask
	proxyHandshakeLimiter     *proxyHandshakeLimiter
	proxyHandshakeLimiterOnce sync.Once
	// Socket reuse management
	waitingSockets map[int]*waitingSocket // Sockets waiting for reuse
	waitingMu      sync.RWMutex           // Mutex for waiting sockets management
	socketManager  *SocketManager

	// API server
	apiKey  string
	apiKeys map[string]struct{} // Additional API keys; authentication only

	// Error channel
	errors chan error // Channel for errors

	// Keepalive: how often the server pings each connected client.
	pingInterval time.Duration

	// Direct signaling (experimental; WS-only, no UDP dependencies)
	directEnable bool
	clientMeta   map[uuid.UUID]*directClientMeta

	// Optional server-side UDP rendezvous (minimal STUN subset). Disabled by default.
	directRendezvousEnable bool
	directRendezvousHost   string
	directRendezvousPort   int
	directRendezvousConn   *net.UDPConn
	directRendezvousCancel context.CancelFunc

	// Start/ready guards (important for language bindings calling WaitReady repeatedly)
	startOnce sync.Once
	readyOnce sync.Once
	failure   runFailure
}

type providerWaitState struct {
	changed chan struct{}
	waiters int
}

var errProviderRevoked = errors.New("provider token revoked or server closed")

type providerInstance struct {
	token string
	id    uuid.UUID
}

type directClientRole string

const (
	directClientRoleForward   directClientRole = "forward"
	directClientRoleReverse   directClientRole = "reverse"
	directClientRoleConnector directClientRole = "connector"
)

type directClientMeta struct {
	InternalToken string
	ReverseToken  string // For connector clients only
	Role          directClientRole

	SupportsDirect  bool
	DirectSessionID uuid.UUID

	LastCapabilities *DirectCapabilitiesMessage
	LastRendezvous   *DirectRendezvousMessage
	LastStatus       *DirectStatusMessage
	UpdatedAt        time.Time
}

type clientInfo struct {
	ID   uuid.UUID
	Conn *WSConn
}

type socksTask struct {
	cancel context.CancelFunc
	done   chan struct{}
}

type waitingSocket struct {
	listener    net.Listener
	cancelTimer *time.Timer
}

type connectorCache struct {
	channelIDToClient    map[uuid.UUID]*WSConn     // Maps channel_id to reverse client WebSocket connection
	channelIDToConnector map[uuid.UUID]*WSConn     // Maps channel_id to connector WebSocket connection
	orphanQueues         map[uuid.UUID]*orphanData // Data for channels that are not bound yet
	// returnQueues holds provider return-path data (provider -> connector)
	// that could not be delivered while the connector link was down; it is
	// drained onto the fresh link when the connector reconnects.
	returnQueues              map[uuid.UUID]*orphanData
	tokenCache                map[string][]uuid.UUID // Maps reverse tokens to channel IDs
	channelIDToConnectorToken map[uuid.UUID]string
	// pumpActive tracks channels with a running forwarder pump, so a resume on
	// a reconnected connector link only rebinds the mapping instead of
	// launching a second pump over the same queue.
	pumpActive map[uuid.UUID]bool
	mu         sync.RWMutex
}

// newConnectorCache creates a new connector cache
func newConnectorCache() *connectorCache {
	return &connectorCache{
		channelIDToClient:         make(map[uuid.UUID]*WSConn),
		channelIDToConnector:      make(map[uuid.UUID]*WSConn),
		orphanQueues:              make(map[uuid.UUID]*orphanData),
		returnQueues:              make(map[uuid.UUID]*orphanData),
		tokenCache:                make(map[string][]uuid.UUID),
		channelIDToConnectorToken: make(map[uuid.UUID]string),
		pumpActive:                make(map[uuid.UUID]bool),
	}
}

// ServerOption represents configuration options for LinkSocksServer
type ServerOption struct {
	WSHost          string
	WSPort          int
	SocksHost       string
	PortPool        *PortPool
	SocksWaitClient bool
	ConnectorWait   time.Duration
	Logger          zerolog.Logger
	BufferSize      int
	APIKey          string
	// APIKeys registers additional API keys accepted for API authentication.
	// Keys are credentials only and never carry access rules; rules are bound
	// to tokens (per-token) and to the server (entry/dial access control).
	APIKeys []string
	// TransportGrace is how long established channels survive a broken
	// WebSocket link before being torn down. Zero disables survival.
	TransportGrace    time.Duration
	ChannelTimeout    time.Duration
	ConnectTimeout    time.Duration
	FastOpen          bool
	UpstreamProxy     string
	UpstreamUsername  string
	UpstreamPassword  string
	UpstreamProxyType ProxyType

	// Direct connection options (experimental; default disabled).
	DirectEnable bool

	// PingInterval is how often the server pings each connected client to
	// detect half-open links. Zero uses the default.
	PingInterval time.Duration

	// Optional server-side UDP rendezvous (minimal STUN subset).
	DirectRendezvousEnable bool
	DirectRendezvousHost   string
	DirectRendezvousPort   int

	// AccessControl restricts which destinations local proxies started by this
	// server may request at the entry. Nil means no restriction.
	AccessControl *AccessControl

	// DialAccessControl restricts which destinations this server may actually
	// connect to when it performs the dial (forward proxy mode). Nil means no
	// restriction.
	DialAccessControl *AccessControl
}

// DefaultServerOption returns default server options
func DefaultServerOption() *ServerOption {
	return &ServerOption{
		WSHost:                 "0.0.0.0",
		WSPort:                 8765,
		SocksHost:              "127.0.0.1",
		PortPool:               NewPortPoolFromRange(1024, 10240),
		SocksWaitClient:        true,
		ConnectorWait:          5 * time.Second,
		Logger:                 zerolog.New(os.Stdout).With().Timestamp().Logger(),
		BufferSize:             DefaultBufferSize,
		APIKey:                 "",
		APIKeys:                nil,
		TransportGrace:         DefaultTransportGrace,
		ChannelTimeout:         DefaultChannelTimeout,
		ConnectTimeout:         DefaultConnectTimeout,
		FastOpen:               false,
		UpstreamProxy:          "",
		UpstreamUsername:       "",
		UpstreamPassword:       "",
		DirectEnable:           false,
		PingInterval:           defaultPingInterval,
		DirectRendezvousEnable: false,
		DirectRendezvousHost:   "",
		DirectRendezvousPort:   0,
		AccessControl:          nil,
	}
}

// WithWSHost sets the WebSocket host
func (o *ServerOption) WithWSHost(host string) *ServerOption {
	o.WSHost = host
	return o
}

// WithWSPort sets the WebSocket port
func (o *ServerOption) WithWSPort(port int) *ServerOption {
	o.WSPort = port
	return o
}

// WithSocksHost sets the SOCKS host
func (o *ServerOption) WithSocksHost(host string) *ServerOption {
	o.SocksHost = host
	return o
}

// WithPortPool sets the port pool
func (o *ServerOption) WithPortPool(pool *PortPool) *ServerOption {
	o.PortPool = pool
	return o
}

// WithSocksWaitClient sets whether to wait for client before starting SOCKS server
func (o *ServerOption) WithSocksWaitClient(wait bool) *ServerOption {
	o.SocksWaitClient = wait
	return o
}

// WithConnectorWait sets how long connector requests wait for a reverse client.
func (o *ServerOption) WithConnectorWait(timeout time.Duration) *ServerOption {
	o.ConnectorWait = timeout
	return o
}

// WithPingInterval sets how often the server probes connected clients.
func (o *ServerOption) WithPingInterval(interval time.Duration) *ServerOption {
	o.PingInterval = interval
	return o
}

// WithTransportGrace sets how long established channels survive a broken
// WebSocket link before being torn down. Zero disables survival.
func (o *ServerOption) WithTransportGrace(grace time.Duration) *ServerOption {
	o.TransportGrace = grace
	return o
}

// WithLogger sets the logger
func (o *ServerOption) WithLogger(logger zerolog.Logger) *ServerOption {
	o.Logger = logger
	return o
}

// WithBufferSize sets the buffer size for data transfer
func (o *ServerOption) WithBufferSize(size int) *ServerOption {
	o.BufferSize = size
	return o
}

// WithAPI sets apiKey to enable the HTTP API
func (o *ServerOption) WithAPI(apiKey string) *ServerOption {
	o.APIKey = apiKey
	return o
}

// WithAPIKeys registers additional API keys accepted for API authentication.
// Keys only authenticate: access rules are attached per token (token creation
// API) or at the server level (entry/dial access control), never to a key.
func (o *ServerOption) WithAPIKeys(keys ...string) *ServerOption {
	o.APIKeys = append([]string(nil), keys...)
	return o
}

// WithChannelTimeout sets the channel timeout duration
func (o *ServerOption) WithChannelTimeout(timeout time.Duration) *ServerOption {
	o.ChannelTimeout = timeout
	return o
}

// WithConnectTimeout sets the connect timeout duration
func (o *ServerOption) WithConnectTimeout(timeout time.Duration) *ServerOption {
	o.ConnectTimeout = timeout
	return o
}

// WithFastOpen controls whether to wait for connect success response
func (o *ServerOption) WithFastOpen(fastOpen bool) *ServerOption {
	o.FastOpen = fastOpen
	return o
}

// WithUpstreamProxy sets the upstream proxy address
func (o *ServerOption) WithUpstreamProxy(proxy string) *ServerOption {
	o.UpstreamProxy = proxy
	return o
}

// WithUpstreamProxyType sets the upstream proxy type (socks5 or http)
func (o *ServerOption) WithUpstreamProxyType(proxyType ProxyType) *ServerOption {
	o.UpstreamProxyType = proxyType
	return o
}

// WithUpstreamAuth sets the upstream proxy authentication
func (o *ServerOption) WithUpstreamAuth(username, password string) *ServerOption {
	o.UpstreamUsername = username
	o.UpstreamPassword = password
	return o
}

func (o *ServerOption) WithDirectEnable(enable bool) *ServerOption {
	o.DirectEnable = enable
	return o
}

func (o *ServerOption) WithDirectRendezvousUDP(enable bool) *ServerOption {
	o.DirectRendezvousEnable = enable
	return o
}

func (o *ServerOption) WithDirectRendezvousHost(host string) *ServerOption {
	o.DirectRendezvousHost = host
	return o
}

func (o *ServerOption) WithDirectRendezvousPort(port int) *ServerOption {
	o.DirectRendezvousPort = port
	return o
}

// WithEntryAccessControl sets the default destination restrictions at the
// local proxy entry for proxies started by this server.
func (o *ServerOption) WithEntryAccessControl(ac *AccessControl) *ServerOption {
	o.AccessControl = ac
	return o
}

// WithDialAccessControl sets the destination restrictions applied when this
// server performs the actual connection to the target.
func (o *ServerOption) WithDialAccessControl(ac *AccessControl) *ServerOption {
	o.DialAccessControl = ac
	return o
}

// NewLinkSocksServer creates a new LinkSocksServer instance
func NewLinkSocksServer(opt *ServerOption) *LinkSocksServer {
	if opt == nil {
		opt = DefaultServerOption()
	}

	relayOpt := NewDefaultRelayOption().
		WithBufferSize(opt.BufferSize).
		WithChannelTimeout(opt.ChannelTimeout).
		WithConnectTimeout(opt.ConnectTimeout).
		WithTransportGrace(opt.TransportGrace).
		WithFastOpen(opt.FastOpen).
		WithUpstreamProxy(opt.UpstreamProxy).
		WithUpstreamAuth(opt.UpstreamUsername, opt.UpstreamPassword).
		WithUpstreamProxyType(opt.UpstreamProxyType).
		WithEntryAccessControl(opt.AccessControl).
		WithDialAccessControl(opt.DialAccessControl)

	var apiKeys map[string]struct{}
	if len(opt.APIKeys) > 0 {
		apiKeys = make(map[string]struct{}, len(opt.APIKeys))
		for _, k := range opt.APIKeys {
			apiKeys[k] = struct{}{}
		}
	}

	s := &LinkSocksServer{
		relay:                  NewRelay(opt.Logger, relayOpt),
		log:                    opt.Logger,
		wsHost:                 opt.WSHost,
		wsPort:                 opt.WSPort,
		socksHost:              opt.SocksHost,
		portPool:               opt.PortPool,
		ready:                  make(chan struct{}),
		clients:                make(map[uuid.UUID]*WSConn),
		pendingClients:         make(map[*WSConn]*wsClientAuth),
		failure:                newRunFailure(),
		forwardTokens:          make(map[string]struct{}),
		tokens:                 make(map[string]int),
		tokenClients:           make(map[string][]clientInfo),
		tokenIndexes:           make(map[string]int),
		providerWaits:          make(map[string]*providerWaitState),
		connectorTokens:        make(map[string]string),
		connCache:              newConnectorCache(),
		tokenOptions:           make(map[string]*ReverseTokenOptions),
		forwardTokenAC:         make(map[string]*AccessControl),
		socksTasks:             make(map[int]*socksTask),
		proxyHandshakeLimiter:  newProxyHandshakeLimiter(maxConcurrentProxyHandshakes),
		socksWaitClient:        opt.SocksWaitClient,
		connectorWait:          opt.ConnectorWait,
		transportGrace:         opt.TransportGrace,
		waitingSockets:         make(map[int]*waitingSocket),
		socketManager:          NewSocketManager(opt.SocksHost, opt.Logger),
		apiKey:                 opt.APIKey,
		apiKeys:                apiKeys,
		internalTokens:         make(map[string]map[uuid.UUID]string),
		internalOwners:         make(map[string]providerInstance),
		sha256TokenMap:         make(map[string]string),
		errors:                 make(chan error, 16),
		directEnable:           opt.DirectEnable,
		clientMeta:             make(map[uuid.UUID]*directClientMeta),
		pingInterval:           opt.PingInterval,
		directRendezvousEnable: opt.DirectRendezvousEnable,
		directRendezvousHost:   opt.DirectRendezvousHost,
		directRendezvousPort:   opt.DirectRendezvousPort,
	}

	// The server relay can host local proxy entries for providers. Protocol
	// V2 entries drive the initiator side of the encrypted channel through
	// this hub; V1 providers keep using plaintext channels.
	s.relay.secure = newServerSecureHub(s.relay, s.log)

	return s
}

func (s *LinkSocksServer) clientHelloIndicatesDirectSupport(m LogMessage) bool {
	if !strings.HasPrefix(m.Msg, DirectClientHelloPrefix) {
		return false
	}
	// Minimal parsing: treat direct_signaling=1 as the marker.
	return strings.Contains(m.Msg, "direct_signaling=1")
}

func (s *LinkSocksServer) markClientSupportsDirect(clientID uuid.UUID, hello LogMessage) {
	var sessionID uuid.UUID
	for _, field := range strings.Split(strings.TrimPrefix(hello.Msg, DirectClientHelloPrefix), ";") {
		if value, ok := strings.CutPrefix(field, "session_id="); ok {
			sessionID, _ = uuid.Parse(value)
			break
		}
	}
	s.mu.Lock()
	meta := s.clientMeta[clientID]
	if meta != nil {
		meta.SupportsDirect = true
		if sessionID != uuid.Nil {
			meta.DirectSessionID = sessionID
		}
		meta.UpdatedAt = time.Now()
	}
	s.mu.Unlock()
}

func (s *LinkSocksServer) sendKnownPeerDirectCapabilities(clientID uuid.UUID, ws *WSConn) {
	if !s.directEnable {
		return
	}

	var capsToSend []DirectCapabilitiesMessage

	s.mu.RLock()
	meta := s.clientMeta[clientID]
	if meta == nil {
		s.mu.RUnlock()
		return
	}

	switch meta.Role {
	case directClientRoleConnector:
		// Connector peers are reverse clients under meta.ReverseToken.
		if clients, ok := s.tokenClients[meta.ReverseToken]; ok {
			for _, ci := range clients {
				pm := s.clientMeta[ci.ID]
				if pm == nil || !pm.SupportsDirect || pm.LastCapabilities == nil {
					continue
				}
				capsToSend = append(capsToSend, *pm.LastCapabilities)
			}
		}

	case directClientRoleReverse:
		// Reverse peers are all connector clients mapped to this internal token.
		for connectorToken, rt := range s.connectorTokens {
			if rt != meta.InternalToken {
				continue
			}
			if clients, ok := s.tokenClients[connectorToken]; ok {
				for _, ci := range clients {
					pm := s.clientMeta[ci.ID]
					if pm == nil || !pm.SupportsDirect || pm.LastCapabilities == nil {
						continue
					}
					capsToSend = append(capsToSend, *pm.LastCapabilities)
				}
			}
		}
	}
	s.mu.RUnlock()

	for _, capMsg := range capsToSend {
		s.relay.logMessage(capMsg, "send", ws.Label())
		if err := ws.WriteMessage(capMsg); err != nil {
			s.log.Debug().Err(err).Msg("Failed to send cached direct capabilities")
		}
	}
}

func (s *LinkSocksServer) forwardDirectMessageFromClient(clientID uuid.UUID, msg BaseMessage) {
	if !s.directEnable {
		return
	}

	var targets []*WSConn

	s.mu.RLock()
	meta := s.clientMeta[clientID]
	if meta == nil {
		s.mu.RUnlock()
		return
	}

	switch meta.Role {
	case directClientRoleConnector:
		if clients, ok := s.tokenClients[meta.ReverseToken]; ok {
			for _, ci := range clients {
				pm := s.clientMeta[ci.ID]
				if pm == nil || !pm.SupportsDirect {
					continue
				}
				targets = append(targets, ci.Conn)
			}
		}

	case directClientRoleReverse:
		for connectorToken, rt := range s.connectorTokens {
			if rt != meta.InternalToken {
				continue
			}
			if clients, ok := s.tokenClients[connectorToken]; ok {
				for _, ci := range clients {
					pm := s.clientMeta[ci.ID]
					if pm == nil || !pm.SupportsDirect {
						continue
					}
					targets = append(targets, ci.Conn)
				}
			}
		}
	}
	s.mu.RUnlock()

	for _, t := range targets {
		s.relay.logMessage(msg, "send", t.Label())
		if err := t.WriteMessage(msg); err != nil {
			s.log.Debug().Err(err).Msg("Failed to forward direct signaling message")
		}
	}
}

func (s *LinkSocksServer) forwardChannelControl(channelID uuid.UUID, source *WSConn, msg BaseMessage) {
	s.connCache.mu.RLock()
	connector := s.connCache.channelIDToConnector[channelID]
	client := s.connCache.channelIDToClient[channelID]
	isReturnPath := source != nil && (source == client ||
		(source.serverPrincipal != nil && source.serverPrincipal.role == directClientRoleReverse))
	isConnectorPath := source != nil && (source == connector ||
		(source.serverPrincipal != nil && source.serverPrincipal.role == directClientRoleConnector))
	var target *WSConn
	if source == connector {
		target = client
	} else if source == client {
		target = connector
	} else if source != nil && source.serverPrincipal != nil && source.serverPrincipal.role == directClientRoleReverse {
		target = connector
	} else if source != nil && source.serverPrincipal != nil && source.serverPrincipal.role == directClientRoleConnector {
		target = client
	}
	s.connCache.mu.RUnlock()

	if isReturnPath {
		s.bufferConnectorReturn(channelID, msg, source)
		return
	}
	if isConnectorPath {
		s.routeConnectorPayload(channelID, msg, source)
		return
	}
	if target == nil || target == source {
		return
	}
	if err := target.WriteMessage(msg); err != nil {
		s.log.Debug().Err(err).Str("channel_id", channelID.String()).Msg("Failed to forward channel control message")
		if disconnect, ok := msg.(DisconnectMessage); ok && disconnect.CloseWrite {
			s.bufferOrphanPayload(channelID, msg, source)
		}
	}
}
func (s *LinkSocksServer) closeChannelForUnsupportedHalfClose(channelID uuid.UUID, source, target *WSConn) {
	fullDisconnect := DisconnectMessage{ChannelID: channelID, Error: "peer does not support TCP half-close"}
	isReturnPath := false
	isConnectorPath := false
	if source != nil {
		s.connCache.mu.RLock()
		client := s.connCache.channelIDToClient[channelID]
		connector := s.connCache.channelIDToConnector[channelID]
		isReturnPath = source == client ||
			(source.serverPrincipal != nil && source.serverPrincipal.role == directClientRoleReverse)
		isConnectorPath = source == connector ||
			(source.serverPrincipal != nil && source.serverPrincipal.role == directClientRoleConnector)
		s.connCache.mu.RUnlock()
	}
	if isReturnPath {
		s.relay.logMessage(fullDisconnect, "send", source.Label())
		_ = source.WriteMessage(fullDisconnect)
		s.bufferConnectorReturn(channelID, fullDisconnect, source)
		return
	}
	if isConnectorPath {
		s.relay.logMessage(fullDisconnect, "send", source.Label())
		_ = source.WriteMessage(fullDisconnect)
		s.routeConnectorPayload(channelID, fullDisconnect, source)
		return
	}
	if target != nil {
		s.relay.logMessage(fullDisconnect, "send", target.Label())
		_ = target.WriteMessage(fullDisconnect)
	}
	if source != nil {
		s.relay.logMessage(fullDisconnect, "send", source.Label())
		_ = source.WriteMessage(fullDisconnect)
	}
	s.cleanupConnectorChannel(channelID)
	s.relay.disconnectChannel(channelID)
}

func (s *LinkSocksServer) handleHalfCloseFromClient(channelID uuid.UUID, source *WSConn, msg DisconnectMessage) {
	s.connCache.mu.RLock()
	target := s.connCache.channelIDToConnector[channelID]
	s.connCache.mu.RUnlock()
	if target == nil {
		if source.serverPrincipal != nil && source.serverPrincipal.role == directClientRoleReverse {
			s.bufferConnectorReturn(channelID, msg, source)
			return
		}
		s.closeChannelForUnsupportedHalfClose(channelID, source, nil)
		return
	}
	if target.PeerCapabilities()&CapabilityTCPHalfClose == 0 {
		s.closeChannelForUnsupportedHalfClose(channelID, source, target)
		return
	}
	s.forwardChannelControl(channelID, source, msg)
}

func (s *LinkSocksServer) handleHalfCloseFromConnector(channelID uuid.UUID, source *WSConn, msg DisconnectMessage) {
	target := s.boundProviderFor(channelID)
	if target == nil {
		s.bufferOrphanPayload(channelID, msg, source)
		return
	}
	if target.PeerCapabilities()&CapabilityTCPHalfClose == 0 {
		s.closeChannelForUnsupportedHalfClose(channelID, source, target)
		return
	}
	s.routeConnectorPayload(channelID, msg, source)
}

func (s *LinkSocksServer) bindChannelPeer(channelID uuid.UUID, source *WSConn, role directClientRole, token string) {
	s.connCache.mu.Lock()
	switch role {
	case directClientRoleConnector:
		s.connCache.channelIDToConnector[channelID] = source
	case directClientRoleReverse:
		s.connCache.channelIDToClient[channelID] = source
	default:
		if token != "" {
			if ids := s.connCache.tokenCache[token]; len(ids) > 0 {
				for _, id := range ids {
					if id == channelID {
						continue
					}
					if peer := s.connCache.channelIDToConnector[id]; peer != nil {
						s.connCache.channelIDToClient[channelID] = peer
						break
					}
				}
			}
		}
	}
	s.connCache.mu.Unlock()
}

func (s *LinkSocksServer) findDirectPeer(sessionID uuid.UUID, source *WSConn) *WSConn {
	if sessionID == uuid.Nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	var sourceMeta *directClientMeta
	for clientID, ws := range s.clients {
		if ws == source {
			sourceMeta = s.clientMeta[clientID]
			break
		}
	}
	if sourceMeta == nil {
		return nil
	}

	now := time.Now()
	var alternate *WSConn
	for clientID, meta := range s.clientMeta {
		if meta == nil {
			continue
		}
		switch sourceMeta.Role {
		case directClientRoleConnector:
			if meta.Role != directClientRoleReverse || meta.InternalToken != sourceMeta.ReverseToken {
				continue
			}
		case directClientRoleReverse:
			if meta.Role != directClientRoleConnector || meta.ReverseToken != sourceMeta.InternalToken {
				continue
			}
		default:
			continue
		}

		peer := s.clients[clientID]
		if peer == nil || peer == source || peer.isStale(now) {
			continue
		}
		if meta.DirectSessionID != uuid.Nil && meta.DirectSessionID != sessionID {
			continue
		}
		if meta.LastCapabilities != nil && meta.LastCapabilities.SessionID == sessionID {
			return peer
		}
		if meta.DirectSessionID == sessionID && alternate == nil {
			alternate = peer
		}
	}
	return alternate
}

func (s *LinkSocksServer) bindDirectChannel(channelID, peerSessionID uuid.UUID, source *WSConn, role directClientRole, token string) {
	peer := s.findDirectPeer(peerSessionID, source)
	connectorToken := ""
	if role == directClientRoleConnector {
		connectorToken = s.connectorTokenForLink(token, source)
	}

	s.connCache.mu.Lock()
	if connectorToken != "" {
		s.connCache.channelIDToConnectorToken[channelID] = connectorToken
	}
	switch role {
	case directClientRoleConnector:
		if _, exists := s.connCache.channelIDToConnector[channelID]; !exists {
			s.connCache.channelIDToConnector[channelID] = source
		}
		if peer != nil {
			if _, exists := s.connCache.channelIDToClient[channelID]; !exists {
				s.connCache.channelIDToClient[channelID] = peer
			}
		}
	case directClientRoleReverse:
		if _, exists := s.connCache.channelIDToClient[channelID]; !exists {
			s.connCache.channelIDToClient[channelID] = source
		}
		if peer != nil {
			if _, exists := s.connCache.channelIDToConnector[channelID]; !exists {
				s.connCache.channelIDToConnector[channelID] = peer
			}
		}
	default:
		if _, exists := s.connCache.channelIDToConnector[channelID]; !exists {
			s.connCache.channelIDToConnector[channelID] = source
		}
		if peer != nil {
			if _, exists := s.connCache.channelIDToClient[channelID]; !exists {
				s.connCache.channelIDToClient[channelID] = peer
			}
		}
	}
	if token != "" {
		ids := s.connCache.tokenCache[token]
		found := false
		for _, id := range ids {
			if id == channelID {
				found = true
				break
			}
		}
		if !found {
			s.connCache.tokenCache[token] = append(ids, channelID)
		}
	}
	s.connCache.mu.Unlock()
}

func (s *LinkSocksServer) reportError(err error) {
	if !s.failure.record(err) {
		return
	}
	select {
	case s.errors <- err:
	default:
		// Best-effort: never block background goroutines.
	}
}

// generateRandomToken generates a random token string
func generateRandomToken(length int) string {
	b := make([]byte, length/2)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// ReverseTokenOptions represents configuration options for reverse token
type ReverseTokenOptions struct {
	Token                string
	Port                 int
	Username             string
	Password             string
	AllowManageConnector bool // Allows managing connectors via WebSocket messages
	// AccessControl restricts which destinations this token's local proxy may
	// connect to. Nil falls back to the server-wide default.
	AccessControl *AccessControl
}

// ReverseTokenResult represents the result of adding a reverse token
type ReverseTokenResult struct {
	Token string // The token that was created or used
	Port  int    // The port assigned to the token
}

// DefaultReverseTokenOptions returns default options for reverse token
func DefaultReverseTokenOptions() *ReverseTokenOptions {
	return &ReverseTokenOptions{
		Token:                "",    // Will be auto-generated
		Port:                 0,     // Will be assigned from pool
		AllowManageConnector: false, // Default to false for security
	}
}

// tokenExists checks if a token already exists in any form (forward, reverse, or connector)
func (s *LinkSocksServer) tokenExists(token string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.tokenExistsLocked(token)
}

func (s *LinkSocksServer) tokenExistsLocked(token string) bool {

	// Check if token exists as a forward token
	if _, exists := s.forwardTokens[token]; exists {
		return true
	}

	// Check if token exists as a reverse token
	if _, exists := s.tokens[token]; exists {
		return true
	}

	// Check if token exists as a connector token
	if _, exists := s.connectorTokens[token]; exists {
		return true
	}

	return false
}

// AddReverseToken adds a new token for reverse socks and assigns a port
func (s *LinkSocksServer) AddReverseToken(opts *ReverseTokenOptions) (*ReverseTokenResult, error) {
	if opts == nil {
		opts = DefaultReverseTokenOptions()
	}
	options := *opts
	opts = &options
	if opts.AllowManageConnector && !opts.AccessControl.Empty() {
		return nil, errors.New("provider tokens without a local proxy do not support access rules; configure dial access rules on the provider client")
	}

	// Reject "anonymous" as a token
	if opts.Token == "anonymous" {
		return nil, fmt.Errorf("'anonymous' is reserved and cannot be used as a token")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Generate random token if not provided
	token := opts.Token
	if token == "" {
		token = generateRandomToken(16)
	}

	if s.tokenExistsLocked(token) {
		return nil, fmt.Errorf("token already exists")
	}

	// Generate SHA256 version of the token
	hash := sha256.Sum256([]byte(token))
	sha256Token := hex.EncodeToString(hash[:])

	// For autonomy tokens, don't allocate a port
	if opts.AllowManageConnector {
		s.tokens[token] = -1 // Use -1 to indicate no SOCKS port
		s.sha256TokenMap[sha256Token] = token
		s.tokenOptions[token] = opts
		s.log.Info().Msg("New autonomy reverse token added")
		return &ReverseTokenResult{
			Token: token,
			Port:  -1,
		}, nil
	}

	if s.closed {
		return nil, errors.New("server is closed")
	}
	if opts.Port < 0 || opts.Port > 65535 {
		return nil, fmt.Errorf("invalid port: %d", opts.Port)
	}
	if s.portPool == nil {
		return nil, errors.New("port pool is not configured")
	}
	assignedPort, err := s.allocateReversePortLocked(token, opts.Port)
	if err != nil {
		return nil, err
	}

	s.sha256TokenMap[sha256Token] = token
	s.tokens[token] = assignedPort
	s.tokenOptions[token] = opts

	s.log.Info().Int("port", assignedPort).Msg("New reverse proxy token added")
	s.log.Debug().Str("sha256Token", sha256Token).Msg("SHA256 for the token")
	return &ReverseTokenResult{
		Token: token,
		Port:  assignedPort,
	}, nil
}

// allocateReversePortLocked reserves a port and binds the eager listener before
// publication. Temporarily hold failed candidates so automatic allocation
// tries each available port at most once.
func (s *LinkSocksServer) allocateReversePortLocked(token string, requested int) (int, error) {
	var failed []int
	defer func() {
		for _, port := range failed {
			s.portPool.Put(port)
		}
	}()
	var lastErr error
	for {
		port := s.portPool.Get(requested)
		if port == 0 {
			if lastErr != nil {
				return 0, fmt.Errorf("no available SOCKS listener port: %w", lastErr)
			}
			return 0, fmt.Errorf("cannot allocate port: %d", requested)
		}
		if s.wsServer == nil || s.socksWaitClient {
			return port, nil
		}
		if err := s.startSocksTaskLocked(context.Background(), token, port); err != nil {
			lastErr = fmt.Errorf("failed to start SOCKS listener on port %d: %w", port, err)
			failed = append(failed, port)
			if requested != 0 {
				return 0, lastErr
			}
			continue
		}
		return port, nil
	}
}

// AddForwardToken adds a new token for forward socks proxy
func (s *LinkSocksServer) AddForwardToken(token string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addForwardTokenLocked(token)
}

func (s *LinkSocksServer) addForwardTokenLocked(token string) (string, error) {
	if token == "anonymous" {
		return "", fmt.Errorf("'anonymous' is reserved and cannot be used as a token")
	}
	if token == "" {
		token = generateRandomToken(16)
	}
	if s.tokenExistsLocked(token) {
		return "", fmt.Errorf("token already exists")
	}

	// Generate SHA256 version of the token
	hash := sha256.Sum256([]byte(token))
	sha256Token := hex.EncodeToString(hash[:])
	s.sha256TokenMap[sha256Token] = token

	s.forwardTokens[token] = struct{}{}
	s.log.Info().Msg("New forward proxy token added")
	s.log.Debug().Str("sha256Token", sha256Token).Msg("SHA256 for the token")
	return token, nil
}

// AddConnectorToken adds a new connector token that forwards requests to a reverse token
func (s *LinkSocksServer) AddConnectorToken(connectorToken string, reverseToken string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addConnectorTokenLocked(connectorToken, reverseToken)
}

func (s *LinkSocksServer) addConnectorTokenLocked(connectorToken string, reverseToken string) (string, error) {
	if connectorToken == "anonymous" {
		return "", fmt.Errorf("'anonymous' is reserved and cannot be used as a connector token")
	}

	// Generate random token if not provided
	if connectorToken == "" {
		connectorToken = generateRandomToken(16)
	}

	// Verify reverse token exists
	if _, exists := s.tokens[reverseToken]; !exists {
		return "", fmt.Errorf("reverse token does not exist")
	}

	// If the connector token already exists, allow idempotent add when it maps
	// to the same reverse token; otherwise reject.
	if rt, exists := s.connectorTokens[connectorToken]; exists {
		if rt == reverseToken {
			return connectorToken, nil
		}
		return "", fmt.Errorf("connector token already exists")
	}

	// Disallow collisions with existing forward/reverse tokens.
	if _, exists := s.forwardTokens[connectorToken]; exists {
		return "", fmt.Errorf("connector token already exists")
	}
	if _, exists := s.tokens[connectorToken]; exists {
		return "", fmt.Errorf("connector token already exists")
	}

	// Generate SHA256 version of the token
	hash := sha256.Sum256([]byte(connectorToken))
	sha256Token := hex.EncodeToString(hash[:])
	s.sha256TokenMap[sha256Token] = connectorToken

	// Store connector token mapping
	s.connectorTokens[connectorToken] = reverseToken

	s.log.Info().Msg("New connector token added")

	return connectorToken, nil
}

// AddForwardTokenWithRules adds a forward token restricted to the given
// destinations. Rules are checked on the server before dialing on behalf of
// this token; when nil the server-level dial control applies.
func (s *LinkSocksServer) AddForwardTokenWithRules(token string, rules []AccessRule) (string, error) {
	ac, err := NewAccessControl(rules)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tok, err := s.addForwardTokenLocked(token)
	if err != nil {
		return "", err
	}
	s.forwardTokenAC[tok] = ac
	return tok, nil
}

// AddConnectorTokenWithRules is retained for source compatibility.
//
// Deprecated: use AddConnectorToken and configure access rules on the
// connector entry or provider dial side. Nonempty relay rules are rejected.
func (s *LinkSocksServer) AddConnectorTokenWithRules(connectorToken string, reverseToken string, rules []AccessRule) (string, error) {
	if len(rules) != 0 {
		return "", errors.New("connector tokens do not support access rules; configure access rules on the connector or provider client")
	}
	return s.AddConnectorToken(connectorToken, reverseToken)
}

// RemoveToken removes a token and disconnects all its clients
func (s *LinkSocksServer) RemoveToken(token string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.removeTokenLocked(token)
}

func (s *LinkSocksServer) removeTokenLocked(token string) bool {
	s.removeTokenHashLocked(token)
	s.revokePendingClientsLocked(token)

	for _, internal := range s.internalTokens[token] {
		s.removeTokenLocked(internal)
	}
	delete(s.internalTokens, token)
	if owner, exists := s.internalOwners[token]; exists {
		delete(s.internalOwners, token)
		delete(s.internalTokens[owner.token], owner.id)
		if len(s.internalTokens[owner.token]) == 0 {
			delete(s.internalTokens, owner.token)
		}
	}

	// Handle connector proxy token
	if _, isConnector := s.connectorTokens[token]; isConnector {
		s.connCache.mu.RLock()
		var channelIDs []uuid.UUID
		for channelID, owner := range s.connCache.channelIDToConnectorToken {
			if owner == token {
				channelIDs = append(channelIDs, channelID)
			}
		}
		s.connCache.mu.RUnlock()
		for _, channelID := range channelIDs {
			s.cleanupConnectorChannel(channelID)
		}

		// Close all client connections for this token
		if clients, ok := s.tokenClients[token]; ok {
			for _, client := range clients {
				client.Conn.Close()
				delete(s.clients, client.ID)
			}
			delete(s.tokenClients, token)
		}

		// Clean up token related data
		delete(s.connectorTokens, token)

		s.log.Info().Str("token", token).Msg("Connector token removed")

		return true
	}

	// Handle reverse proxy token
	if port, isReverse := s.tokens[token]; isReverse {
		s.connCache.mu.RLock()
		channelIDs := append([]uuid.UUID(nil), s.connCache.tokenCache[token]...)
		s.connCache.mu.RUnlock()
		for _, channelID := range channelIDs {
			s.cleanupConnectorChannel(channelID)
		}
		// Remove all connector tokens using this reverse token
		for connectorToken, rt := range s.connectorTokens {
			if rt == token {
				s.removeTokenLocked(connectorToken)
			}
		}

		// Close all client connections for this token
		if clients, ok := s.tokenClients[token]; ok {
			for _, client := range clients {
				client.Conn.Close()
				delete(s.clients, client.ID)
			}
			delete(s.tokenClients, token)
		}

		// Clean up token related data
		delete(s.tokens, token)
		delete(s.tokenIndexes, token)
		delete(s.tokenOptions, token)
		s.revokeProviderWaitLocked(token)

		s.stopSocksTaskLocked(port)
		if !s.closed && port > 0 && s.portPool != nil {
			s.portPool.Put(port)
		}

		s.log.Info().Str("token", token).Msg("Reverse token removed")

		return true
	}

	// Handle forward proxy token
	if _, isForward := s.forwardTokens[token]; isForward {
		// Close all client connections for this token
		if clients, ok := s.tokenClients[token]; ok {
			for _, client := range clients {
				client.Conn.Close()
				delete(s.clients, client.ID)
			}
			delete(s.tokenClients, token)
		}

		// Clean up token related data
		delete(s.forwardTokens, token)
		delete(s.forwardTokenAC, token)

		s.log.Info().Str("token", token).Msg("Forward token removed")

		return true
	}

	return true
}

func (s *LinkSocksServer) revokePendingClientsLocked(token string) {
	if token == "" {
		return
	}
	revoked := map[string]bool{token: true}
	for _, internal := range s.internalTokens[token] {
		revoked[internal] = true
	}
	owner, isInternal := s.internalOwners[token]
	for ws, auth := range s.pendingClients {
		if auth == nil {
			continue
		}
		if revoked[auth.token] || revoked[auth.internalToken] || revoked[auth.reverseToken] ||
			(isInternal && auth.token == owner.token && auth.instance == owner.id) {
			delete(s.pendingClients, ws)
			_ = ws.Close()
		}
	}
}

func (s *LinkSocksServer) removeTokenHashLocked(token string) {
	hash := sha256.Sum256([]byte(token))
	delete(s.sha256TokenMap, hex.EncodeToString(hash[:]))
}

// handlePendingToken handles starting SOCKS server for a token
func (s *LinkSocksServer) handlePendingToken(ctx context.Context, token string) error {
	if s.socksWaitClient {
		return nil // Don't start SOCKS server if waiting for client
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	socksPort, exists := s.tokens[token]
	if !exists || socksPort <= 0 {
		return nil
	}
	return s.startSocksTaskLocked(ctx, token, socksPort)
}

// Serve starts the WebSocket server and waits for clients
func (s *LinkSocksServer) Serve(ctx context.Context) error {
	// Optional UDP rendezvous server.
	if s.directRendezvousEnable {
		if err := s.startDirectRendezvousUDP(ctx); err != nil {
			return err
		}
	}

	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool {
			return true // Allow all origins
		},
	}

	mux := http.NewServeMux()

	// Register API handlers if enabled
	if s.apiKey != "" {
		apiHandler := NewAPIHandler(s, s.apiKey)
		apiHandler.RegisterHandlers(mux)
		s.log.Info().Int("port", s.wsPort).Msg("API endpoints enabled")
	}

	handleWSUpgrade := func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			s.log.Warn().Err(err).Msg("Failed to upgrade connection")
			return
		}
		go s.handleWebSocket(ctx, conn, r)
	}

	// Register WebSocket handlers
	mux.HandleFunc("/socket/", handleWSUpgrade)
	mux.HandleFunc("/socket", handleWSUpgrade)

	// Update root handler
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			if s.apiKey != "" {
				fmt.Fprintf(w, "LinkSocks %s is running. API endpoints available at /api/*\n", Version)
			} else {
				fmt.Fprintf(w, "LinkSocks %s is running but API is not enabled.\n", Version)
			}
			return
		}
		http.NotFound(w, r)
	})

	srv := &http.Server{
		Addr:    net.JoinHostPort(s.wsHost, fmt.Sprintf("%d", s.wsPort)),
		Handler: mux,
	}

	// Bind before starting pending local listeners or publishing readiness.
	listener, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w", srv.Addr, err)
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = listener.Close()
		return errors.New("server is closed")
	}
	s.wsServer = srv
	s.mu.Unlock()
	defer s.Close()
	defer listener.Close()

	// Handle all pending tokens
	s.mu.RLock()
	tokens := make([]string, 0, len(s.tokens))
	for token := range s.tokens {
		tokens = append(tokens, token)
	}
	s.mu.RUnlock()

	for _, token := range tokens {
		if err := s.handlePendingToken(ctx, token); err != nil {
			return fmt.Errorf("failed to start pending SOCKS listener: %w", err)
		}
	}

	s.log.Info().
		Str("listen", srv.Addr).
		Str("url", fmt.Sprintf("http://localhost:%d", s.wsPort)).
		Msg("LinkSocks server started")
	s.readyOnce.Do(func() {
		close(s.ready)
	})

	stopClose := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stopClose()
	if err := srv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return ctx.Err()
}

// WaitReady starts the server and waits for the server to be ready with optional timeout
func (s *LinkSocksServer) WaitReady(ctx context.Context, timeout time.Duration) error {
	if err := s.failure.current(); err != nil {
		return err
	}
	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()
	if closed {
		return errors.New("server is closed")
	}

	s.startOnce.Do(func() {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			s.reportError(errors.New("server is closed"))
			return
		}
		serveCtx, cancel := context.WithCancel(ctx)
		s.cancelFunc = cancel
		s.mu.Unlock()
		go func() {
			defer cancel()
			defer func() {
				if r := recover(); r != nil {
					s.reportError(fmt.Errorf("panic in server Serve: %v", r))
				}
			}()
			err := s.Serve(serveCtx)
			if err == nil {
				err = errors.New("server stopped")
			}
			s.reportError(err)
		}()
	})

	return s.failure.wait(ctx, timeout, s.ready, "timeout waiting for server to be ready")
}

// handleWebSocket handles WebSocket connection
// wsClientAuth carries the outcome of authenticating a WebSocket client.
type wsClientAuth struct {
	clientID         uuid.UUID
	token            string
	internalToken    string
	reverseToken     string
	isUrlAuth        bool
	isValidReverse   bool
	isValidForward   bool
	isValidConnector bool
	instance         uuid.UUID
	authMsg          AuthMessage
}

// handleWebSocket authenticates the client, registers it, and runs the
// message dispatcher for the lifetime of the connection.
func (s *LinkSocksServer) handleWebSocket(ctx context.Context, ws *websocket.Conn, r *http.Request) {
	// Wrap the websocket connection
	wsConn := NewWSConn(ws, "", s.log)
	// Default to the legacy generation until the connection identifies
	// itself, so a client that has not been upgraded is never answered with
	// V2-stamped frames.
	wsConn.SetProtocolVersion(ProtocolVersionV1)
	wsConn.SetClientIPFromRequest(r) // Extract and set client IP
	defer wsConn.Close()
	defer func() {
		s.mu.Lock()
		delete(s.pendingClients, wsConn)
		s.mu.Unlock()
	}()
	stopClose := context.AfterFunc(ctx, func() { _ = wsConn.Close() })
	defer stopClose()

	auth, ok := s.authenticateWebSocketClient(wsConn, r)
	if !ok {
		wsConn.Close()
		return
	}
	wsConn.setLabel(auth.clientID.String())

	defer func() {
		wsConn.Close()
		if auth.clientID != uuid.Nil {
			s.cleanupConnection(auth.clientID, auth.internalToken)
		}
	}()

	// Start the SOCKS server before the auth response is sent so the local
	// proxy port accepts connections by the time the provider is told it is
	// authenticated.
	if auth.isValidReverse {
		s.startReverseSocksServer(ctx, auth.token, wsConn)
	}

	if !s.registerWebSocketClient(auth, wsConn) {
		return
	}

	// Start message handling goroutines
	errChan := make(chan error, 2)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Probe the link so a half-open TCP connection is detected and cleaned up
	// instead of lingering forever; closing the socket unblocks the
	// dispatcher's read and triggers the normal cleanup path.
	go func() {
		if err := wsConn.KeepAlive(ctx, s.pingInterval); err != nil {
			wsConn.Close()
		}
	}()

	// A reconnected connector link takes over the channels that were bound to
	// its dead predecessor, so provider replies keep flowing without waiting
	// for the connector to re-send a Resume.
	if auth.isValidConnector {
		s.rebindConnectorChannels(auth.reverseToken, wsConn)
	}

	// Start message dispatcher
	if auth.isValidConnector {
		go func() {
			errChan <- s.connectorMessageDispatcher(ctx, wsConn, auth.reverseToken, auth.clientID)
		}()
	} else {
		go func() {
			errChan <- s.messageDispatcher(ctx, wsConn, auth.clientID)
		}()
	}

	// Wait for either routine to finish
	<-errChan

	// Forward-mode channels carried by this link survive within the transport
	// grace window: once the link is gone, idle channels are torn down here
	// when the window expires (busy ones are torn down by the relay's
	// write-retry path). Connector/provider channels are covered by
	// scheduleChannelGraceCleanup in cleanupConnection.
	if !auth.isValidConnector {
		s.relay.scheduleChannelExpiry(wsConn, s.transportGrace)
	}
}

// authenticateWebSocketClient resolves the client's token and role from
// either the URL query token or the first AuthMessage on the wire, and
// assigns the client ID and internal token. On failure an error auth
// response is written and ok is false.
func (s *LinkSocksServer) authenticateWebSocketClient(wsConn *WSConn, r *http.Request) (*wsClientAuth, bool) {
	auth := &wsClientAuth{clientID: uuid.New()}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = wsConn.Close()
		return nil, false
	}
	s.pendingClients[wsConn] = nil
	s.mu.Unlock()

	reject := func(reason string) (*wsClientAuth, bool) {
		s.mu.Lock()
		delete(s.pendingClients, wsConn)
		s.mu.Unlock()
		authResponse := AuthResponseMessage{Success: false, Error: reason}
		s.relay.logMessage(authResponse, "send", wsConn.Label())
		_ = wsConn.WriteMessage(authResponse)
		return nil, false
	}

	query := r.URL.Query()
	tokenParam := query.Get("token")
	if tokenParam != "" {
		if v := query.Get("version"); v != "" {
			if parsed, perr := ParseProtocolVersionParam(v); perr == nil {
				wsConn.SetProtocolVersion(parsed)
			}
		}
		if rawCapabilities := query.Get("capabilities"); rawCapabilities != "" {
			if parsed, perr := strconv.ParseUint(rawCapabilities, 10, 32); perr == nil {
				auth.authMsg.Capabilities = uint32(parsed)
			}
		}
		if len(tokenParam) != 64 {
			return reject("invalid token format")
		}
		auth.isUrlAuth = true
	} else {
		msg, peerVersion, err := wsConn.ReadMessageWithVersion()
		if err != nil {
			s.log.Debug().Err(err).Msg("Failed to read auth message")
			return reject("invalid auth message: " + err.Error())
		}
		wsConn.SetProtocolVersion(peerVersion)
		if !protocolMinorIsCurrent(peerVersion) {
			knownMinor, _ := protocolKnownMinorForMajor(protocolMajor(peerVersion))
			s.log.Warn().
				Uint8("peer_minor_version", peerVersion&0x0f).
				Uint8("server_minor_version", knownMinor).
				Msg("Minor protocol version mismatch detected; connection allowed but features may differ")
		}
		s.relay.logMessage(msg, "recv", wsConn.Label())
		authMsg, ok := msg.(AuthMessage)
		if !ok {
			return reject("invalid auth message")
		}
		auth.authMsg = authMsg
		auth.token = authMsg.Token
	}

	wsConn.SetPeerCapabilities(auth.authMsg.Capabilities)

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return reject("server is closed")
	}
	if auth.isUrlAuth {
		var exists bool
		auth.token, exists = s.sha256TokenMap[tokenParam]
		if !exists {
			s.mu.Unlock()
			return reject("invalid token")
		}
	}
	if _, internal := s.internalOwners[auth.token]; internal {
		s.mu.Unlock()
		return reject("invalid token")
	}
	auth.isValidReverse = s.tokens[auth.token] != 0
	_, auth.isValidForward = s.forwardTokens[auth.token]
	reverseToken, isConnector := s.connectorTokens[auth.token]
	auth.reverseToken = reverseToken
	auth.isValidConnector = isConnector && s.tokens[reverseToken] != 0
	if auth.isUrlAuth {
		if reverseStr := query.Get("reverse"); reverseStr != "" {
			isReverse := reverseStr == "true" || reverseStr == "1"
			if isReverse {
				auth.isValidForward = false
				auth.isValidConnector = false
			} else {
				auth.isValidReverse = false
			}
		}
	} else if auth.authMsg.Reverse {
		auth.isValidForward = false
		auth.isValidConnector = false
	} else {
		auth.isValidReverse = false
	}
	if !auth.isValidReverse && !auth.isValidForward && !auth.isValidConnector {
		s.mu.Unlock()
		return reject("invalid token")
	}

	auth.internalToken = auth.token
	if auth.isValidReverse {
		if opts := s.tokenOptions[auth.token]; opts != nil && opts.AllowManageConnector {
			auth.instance = auth.authMsg.Instance
			if auth.isUrlAuth {
				auth.instance, _ = uuid.Parse(query.Get("instance"))
			}
			if auth.instance == uuid.Nil {
				auth.instance = uuid.New()
			}
			if internal := s.internalTokens[auth.token][auth.instance]; internal != "" {
				auth.internalToken = internal
			}
		}
	}
	// Publish the validated identity atomically with the token lookup.
	s.pendingClients[wsConn] = auth
	s.mu.Unlock()
	return auth, true
}

// startReverseSocksServer binds the local listener before the provider is
// registered, so successful startup makes the port immediately available.
func (s *LinkSocksServer) startReverseSocksServer(ctx context.Context, token string, wsConn *WSConn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	socksPort := s.tokens[token]
	if socksPort <= 0 || s.closed {
		return
	}
	if err := s.startSocksTaskLocked(ctx, token, socksPort); err != nil {
		s.log.Warn().Err(err).Int("port", socksPort).Msg("SOCKS server error")
	}
}

// registerWebSocketClient publishes the connection only after the auth response
// is sent. A revocation or shutdown during the write invalidates the pending
// registration without holding the server mutex across network I/O.
func (s *LinkSocksServer) registerWebSocketClient(auth *wsClientAuth, wsConn *WSConn) bool {
	s.mu.RLock()
	valid := !s.closed && s.pendingClients[wsConn] == auth
	s.mu.RUnlock()
	if !valid {
		_ = wsConn.Close()
		return false
	}

	authResponse := AuthResponseMessage{Success: true, Capabilities: negotiateCapabilities(auth.authMsg.Capabilities)}
	s.relay.logMessage(authResponse, "send", wsConn.Label())
	if err := wsConn.WriteMessage(authResponse); err != nil {
		s.mu.Lock()
		delete(s.pendingClients, wsConn)
		s.mu.Unlock()
		s.log.Debug().Err(err).Msg("Failed to send auth response")
		return false
	}

	s.mu.Lock()
	if s.closed || s.pendingClients[wsConn] != auth {
		s.mu.Unlock()
		_ = wsConn.Close()
		return false
	}
	delete(s.pendingClients, wsConn)
	if auth.isValidReverse && auth.instance != uuid.Nil {
		instances := s.internalTokens[auth.token]
		if instances == nil {
			instances = make(map[uuid.UUID]string)
			s.internalTokens[auth.token] = instances
		}
		internal := instances[auth.instance]
		if internal == "" {
			for {
				internal = uuid.New().String()
				if !s.tokenExistsLocked(internal) {
					break
				}
			}
			instances[auth.instance] = internal
			s.internalOwners[internal] = providerInstance{token: auth.token, id: auth.instance}
			s.tokenOptions[internal] = s.tokenOptions[auth.token]
			s.tokens[internal] = -1
		}
		auth.internalToken = internal
	}
	if _, exists := s.tokenClients[auth.internalToken]; !exists {
		s.tokenClients[auth.internalToken] = make([]clientInfo, 0)
	}
	s.tokenClients[auth.internalToken] = append(s.tokenClients[auth.internalToken], clientInfo{ID: auth.clientID, Conn: wsConn})
	s.clients[auth.clientID] = wsConn
	role := directClientRoleForward
	metaReverseToken := ""
	if auth.isValidReverse {
		role = directClientRoleReverse
		s.notifyTokenAvailabilityLocked(auth.internalToken)
	} else if auth.isValidConnector {
		role = directClientRoleConnector
		metaReverseToken = auth.reverseToken
	}
	wsConn.serverPrincipal = &serverChannelPrincipal{token: auth.internalToken, role: role}
	s.clientMeta[auth.clientID] = &directClientMeta{
		InternalToken:    auth.internalToken,
		ReverseToken:     metaReverseToken,
		Role:             role,
		SupportsDirect:   false,
		UpdatedAt:        time.Now(),
		LastCapabilities: nil,
		LastRendezvous:   nil,
		LastStatus:       nil,
	}
	s.mu.Unlock()

	switch {
	case auth.isValidReverse:
		// Handle reverse proxy client
		s.log.Info().Str("client_id", auth.clientID.String()).Str("client_ip", wsConn.GetClientIP()).Msg("Reverse client authenticated")
		// Notify connectors about new reverse client
		s.broadcastPartnersToConnectors("", uuid.Nil)
	case auth.isValidConnector:
		// Handle connector proxy client
		s.log.Info().Str("client_id", auth.clientID.String()).Str("client_ip", wsConn.GetClientIP()).Msg("Connector client authenticated")
		// Notify reverse clients about new connector
		s.broadcastPartnersToReverseClients(auth.reverseToken, uuid.Nil)
	default:
		// Handle forward proxy client
		s.log.Info().Str("client_id", auth.clientID.String()).Str("client_ip", wsConn.GetClientIP()).Msg("Forward client authenticated")
	}

	if s.directEnable {
		hello := LogMessage{Level: LogLevelDebug, Msg: DirectServerHelloPrefix + "direct_signaling=1"}
		s.relay.logMessage(hello, "send", wsConn.Label())
		if err := wsConn.WriteMessage(hello); err != nil {
			s.log.Debug().Err(err).Msg("Failed to send direct signaling server hello")
		}
	}

	// Send initial partner status for connector clients
	if auth.isValidConnector {
		s.mu.RLock()
		reverseCount := len(s.tokenClients[auth.reverseToken])
		s.mu.RUnlock()

		// Send partners message
		partnersMsg := PartnersMessage{
			Count: reverseCount,
		}
		s.relay.logMessage(partnersMsg, "send", wsConn.Label())
		if err := wsConn.WriteMessage(partnersMsg); err != nil {
			s.log.Debug().Err(err).Msg("Failed to send initial partners status")
		}
	}

	return true
}

// dispatchMessages runs the shared per-connection read loop and hands every
// decoded message to the role-specific handler. The loop ends only when the
// context is cancelled or the link fails.
func (s *LinkSocksServer) dispatchMessages(ctx context.Context, ws *WSConn, handle func(BaseMessage)) error {
	var lastPeerVersion byte
	versionSeen := false
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
			msg, peerVersion, err := ws.ReadMessageWithVersion()
			if err != nil {
				if errors.Is(err, errUnsupportedProtocolMajor) {
					s.log.Warn().Err(err).Msg("Client protocol major version mismatch")
				} else if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
					s.log.Debug().Err(err).Msg("WebSocket read error")
				}
				return err
			}
			// Track the connection's generation for both outbound stamping
			// and same-generation pairing.
			ws.SetProtocolVersion(peerVersion)

			if (!versionSeen || lastPeerVersion != peerVersion) && !protocolMinorIsCurrent(peerVersion) {
				knownMinor, _ := protocolKnownMinorForMajor(protocolMajor(peerVersion))
				knownVersion := protocolMajor(peerVersion)<<4 | knownMinor
				warning := fmt.Sprintf("Protocol minor version mismatch: peer=%s server=%s; connection allowed but features may differ", protocolVersionDebugString(peerVersion), protocolVersionDebugString(knownVersion))
				s.log.Warn().Msg(warning)
				if err := ws.WriteMessage(LogMessage{Level: LogLevelWarn, Msg: warning}); err != nil {
					return err
				}
			}
			lastPeerVersion = peerVersion
			versionSeen = true

			// Any frame keeps the link alive; silence makes it expire.
			ws.TouchReadDeadline()

			s.relay.logMessage(msg, "recv", ws.Label())

			handle(msg)
		}
	}
}

// handleCommonDispatcherMessage handles the message types shared by forward
// and connector links; it reports whether the message was consumed.
func (s *LinkSocksServer) handleCommonDispatcherMessage(msg BaseMessage, ws *WSConn, clientID uuid.UUID) bool {
	switch m := msg.(type) {
	case LogMessage:
		if s.directEnable && s.clientHelloIndicatesDirectSupport(m) {
			s.markClientSupportsDirect(clientID, m)
			s.sendKnownPeerDirectCapabilities(clientID, ws)
		}

	case DirectCapabilitiesMessage:
		if s.directEnable {
			s.mu.Lock()
			if meta := s.clientMeta[clientID]; meta != nil {
				meta.SupportsDirect = true
				tmp := m
				meta.LastCapabilities = &tmp
				meta.UpdatedAt = time.Now()
			}
			s.mu.Unlock()
			s.forwardDirectMessageFromClient(clientID, m)
		}

	case DirectRendezvousMessage:
		if s.directEnable {
			s.mu.Lock()
			if meta := s.clientMeta[clientID]; meta != nil {
				meta.SupportsDirect = true
				tmp := m
				meta.LastRendezvous = &tmp
				meta.UpdatedAt = time.Now()
			}
			s.mu.Unlock()
			s.forwardDirectMessageFromClient(clientID, m)
		}

	case DirectStatusMessage:
		if s.directEnable {
			s.mu.Lock()
			if meta := s.clientMeta[clientID]; meta != nil {
				meta.SupportsDirect = true
				tmp := m
				meta.LastStatus = &tmp
				meta.UpdatedAt = time.Now()
			}
			s.mu.Unlock()
			s.forwardDirectMessageFromClient(clientID, m)
		}

	case DirectSealedMessage:
		// Sealed signaling: forward the envelope by role like the plaintext
		// announcements. The relay cannot read the candidates inside it.
		if s.directEnable {
			s.mu.Lock()
			if meta := s.clientMeta[clientID]; meta != nil {
				meta.SupportsDirect = true
				meta.UpdatedAt = time.Now()
			}
			s.mu.Unlock()
			s.forwardDirectMessageFromClient(clientID, m)
		}

	case ChannelMigrateMessage:
		s.forwardChannelControl(m.ChannelID, ws, m)

	case ChannelMigrateAckMessage:
		s.forwardChannelControl(m.ChannelID, ws, m)

	case ChannelDataAckMessage:
		s.forwardChannelControl(m.ChannelID, ws, m)

	case UnknownMessage:
		// Forward compatibility: ignore.

	default:
		return false
	}
	return true
}

// messageDispatcher handles WebSocket message distribution
func (s *LinkSocksServer) messageDispatcher(ctx context.Context, ws *WSConn, clientID uuid.UUID) error {
	return s.dispatchMessages(ctx, ws, func(msg BaseMessage) {
		if !s.authorizeChannelMessage(ws, clientID, msg) {
			return
		}
		if s.handleCommonDispatcherMessage(msg, ws, clientID) {
			return
		}

		// Handle message sequentially (not in a goroutine)
		switch m := msg.(type) {
		case ChannelBindMessage:
			s.mu.RLock()
			meta := s.clientMeta[clientID]
			role := directClientRoleForward
			if meta != nil {
				role = meta.Role
			}
			internalToken := ""
			if meta != nil {
				internalToken = meta.InternalToken
			}
			s.mu.RUnlock()
			s.bindDirectChannel(m.ChannelID, m.PeerSessionID, ws, role, internalToken)
			s.bindChannelPeer(m.ChannelID, ws, role, internalToken)
			s.forwardChannelControl(m.ChannelID, ws, m)

		case DataMessage:
			if queue, ok := s.relay.messageQueues.Load(m.ChannelID); ok {
				s.enqueueLocalChannelMessage(m.ChannelID, queue.(chan BaseMessage), m, ws)
				return
			}
			s.bufferConnectorReturn(m.ChannelID, m, ws)

		case SealedMessage:
			if s.relay.secure != nil && s.relay.secure.has(m.ChannelID) {
				s.relay.secure.deliver(m.ChannelID, m.Data)
				return
			}
			isForwardSender := false
			s.mu.RLock()
			if meta := s.clientMeta[clientID]; meta != nil {
				isForwardSender = meta.Role == directClientRoleForward
			}
			s.mu.RUnlock()

			s.connCache.mu.RLock()
			_, exists := s.connCache.channelIDToConnector[m.ChannelID]
			s.connCache.mu.RUnlock()

			if !exists && isForwardSender && s.relay.secure != nil &&
				s.relay.secure.awaitChannel(m.ChannelID, sealedClaimWait) {
				s.relay.secure.deliver(m.ChannelID, m.Data)
				return
			}
			s.bufferConnectorReturn(m.ChannelID, m, ws)

		case ChannelOpenMessage: // is the dialer and runs the responder side of the handshake.
			// Token-bound destination rules stay enforceable here: the relay
			// decrypts the sealed connect before dialing.
			s.mu.RLock()
			var fwdAC *AccessControl
			if meta := s.clientMeta[clientID]; meta != nil {
				fwdAC = s.forwardTokenAC[meta.InternalToken]
			}
			isForwardClient := s.clients[clientID] == ws && ws.serverPrincipal.role == directClientRoleForward
			s.mu.RUnlock()
			if isForwardClient && s.relay.secure != nil {
				s.relay.secure.acceptChannel(ws, m, fwdAC)
			}

		case ConnectMessage:
			s.mu.RLock()
			isForwardClient := s.clients[clientID] == ws && ws.serverPrincipal.role == directClientRoleForward
			var fwdAC *AccessControl
			if meta := s.clientMeta[clientID]; meta != nil {
				fwdAC = s.forwardTokenAC[meta.InternalToken]
			}
			s.mu.RUnlock()

			if isForwardClient {

				// Create buffered channel with larger capacity SYNCHRONOUSLY
				// This prevents race condition where DataMessage arrives before queue creation.
				// On resume the existing queue is reused so the channel's
				// forwarding loop keeps draining the same buffer.
				if !m.Resume {
					s.relay.messageQueues.LoadOrStore(m.ChannelID, make(chan BaseMessage, channelMessageQueueSize))
				}
			}

			go func(m ConnectMessage) {
				if isForwardClient {
					// The handler must outlive this link so an established
					// channel can resume after a reconnect; the relay cancels
					// it on teardown or shutdown.
					hctx := ctx
					if s.transportGrace > 0 {
						hctx = context.Background()
					}
					hctx = withDialAccessControl(hctx, fwdAC)
					go func() {
						if err := s.relay.HandleNetworkConnection(hctx, ws, m); err != nil {
							if m.Resume && !errors.Is(err, context.Canceled) {
								// The channel already expired or was never
								// known; tell the caller to close it.
								disc := DisconnectMessage{ChannelID: m.ChannelID, Error: "channel expired"}
								s.relay.logMessage(disc, "send", ws.Label())
								if werr := ws.WriteMessage(disc); werr != nil {
									s.log.Debug().Err(werr).Msg("Failed to send channel-expired disconnect")
								}
							}
							if !errors.Is(err, context.Canceled) {
								s.log.Debug().Err(err).Msg("Error handling network connection")
							}
						}
					}()
				}
			}(m)

		case ConnectResponseMessage:
			if queue, ok := s.relay.messageQueues.Load(m.ChannelID); ok {
				if s.relay.option.FastOpen {
					if m.Success {
						s.relay.SetConnectionSuccess(m.ChannelID)
					} else {
						s.disconnectChannel(m.ChannelID, ws, m)
					}
					return
				}
				s.enqueueLocalChannelMessage(m.ChannelID, queue.(chan BaseMessage), m, ws)
				return
			}
			s.bufferConnectorReturn(m.ChannelID, m, ws)

		case DisconnectMessage:
			if m.CloseWrite {
				if s.relay.secure != nil && s.relay.secure.has(m.ChannelID) {
					_ = s.relay.secure.deliverControl(m.ChannelID, m)
					return
				}
				if queue, hasLocalQueue := s.relay.messageQueues.Load(m.ChannelID); hasLocalQueue {
					s.enqueueLocalChannelMessage(m.ChannelID, queue.(chan BaseMessage), m, ws)
					return
				}
				s.handleHalfCloseFromClient(m.ChannelID, ws, m)
				return
			}
			s.disconnectChannel(m.ChannelID, ws, m)

		case ConnectorMessage:
			go s.handleConnectorMessage(m, ws, clientID)
		}
	})
}

func (s *LinkSocksServer) handleConnectorMessage(m ConnectorMessage, ws *WSConn, clientID uuid.UUID) {
	response := ConnectorResponseMessage{ChannelID: m.ChannelID}
	s.mu.Lock()
	meta := s.clientMeta[clientID]
	var token string
	if !s.closed && s.clients[clientID] == ws && meta != nil && meta.Role == directClientRoleReverse {
		token = meta.InternalToken
	}
	opts := s.tokenOptions[token]
	if token == "" || opts == nil || !opts.AllowManageConnector || s.tokens[token] == 0 {
		response.Error = "Unauthorized connector management attempt"
	} else {
		switch m.Operation {
		case "add":
			newToken, err := s.addConnectorTokenLocked(m.ConnectorToken, token)
			if err != nil {
				response.Error = err.Error()
			} else {
				response.Success = true
				response.ConnectorToken = newToken
			}
		case "remove":
			if owner, exists := s.connectorTokens[m.ConnectorToken]; !exists || owner != token {
				response.Error = "Unauthorized connector management attempt"
			} else {
				response.Success = s.removeTokenLocked(m.ConnectorToken)
			}
		default:
			response.Error = fmt.Sprintf("Unknown connector operation: %s", m.Operation)
		}
	}
	s.mu.Unlock()

	s.relay.logMessage(response, "send", ws.Label())
	if err := ws.WriteMessage(response); err != nil {
		s.log.Warn().Err(err).Msg("Failed to send connector response")
	}
}

// connectorMessageDispatcher handles WebSocket message distribution for connector tokens
func (s *LinkSocksServer) connectorMessageDispatcher(ctx context.Context, ws *WSConn, reverseToken string, clientID uuid.UUID) error {
	return s.dispatchMessages(ctx, ws, func(msg BaseMessage) {
		if !s.authorizeChannelMessage(ws, clientID, msg) {
			return
		}
		if s.handleCommonDispatcherMessage(msg, ws, clientID) {
			return
		}

		switch m := msg.(type) {
		case ChannelBindMessage:
			s.bindDirectChannel(m.ChannelID, m.PeerSessionID, ws, directClientRoleConnector, reverseToken)
			s.bindChannelPeer(m.ChannelID, ws, directClientRoleConnector, reverseToken)
			s.forwardChannelControl(m.ChannelID, ws, m)

		case ConnectMessage:
			// Ensure the channel has a buffer. Data may already have been
			// arriving for it (fast-open pipelining does not depend on the
			// message order), and the provider binding below runs in a
			// goroutine. Reserve the buffer synchronously so no data is
			// dropped while the mapping is unpublished.
			s.reserveOrphanQueue(m.ChannelID)
			s.startConnectorPump(m, ws, reverseToken, ctx)

		case ChannelOpenMessage:
			// Protocol V2 channel request: the destination stays sealed, so
			// the relay only reserves the buffer and binds a matching
			// provider before routing ciphertext.
			s.reserveOrphanQueue(m.ChannelID)
			s.startConnectorPumpV2(m, ws, reverseToken, ctx)

		case DataMessage:
			s.routeConnectorData(m, ws)

		case SealedMessage:
			s.routeConnectorSealed(m, ws)

		case DisconnectMessage:
			if m.CloseWrite {
				s.handleHalfCloseFromConnector(m.ChannelID, ws, m)
				return
			}
			s.routeConnectorPayload(m.ChannelID, m, ws)
		}
	})
}

// disconnectChannel forwards terminal disconnects in the same order as
// return-path data, then cleans up after the connector confirms the write.
func (s *LinkSocksServer) disconnectChannel(channelID uuid.UUID, ws *WSConn, msg BaseMessage) {
	if _, hasLocalQueue := s.relay.messageQueues.Load(channelID); !hasLocalQueue && ws != nil {
		s.connCache.mu.RLock()
		client := s.connCache.channelIDToClient[channelID]
		isReturnPath := ws == client ||
			(ws.serverPrincipal != nil && ws.serverPrincipal.role == directClientRoleReverse)
		s.connCache.mu.RUnlock()
		if isReturnPath {
			s.bufferConnectorReturn(channelID, msg, ws)
			return
		}
	}

	s.connCache.mu.RLock()
	targetWS := s.connCache.channelIDToConnector[channelID]
	s.connCache.mu.RUnlock()
	if targetWS != nil {
		s.relay.logMessage(msg, "send", ws.Label())
		if err := targetWS.WriteMessage(msg); err != nil {
			s.log.Debug().Err(err).Msg("Failed to forward disconnect message")
		}
	}
	s.cleanupConnectorChannel(channelID)
	s.relay.disconnectChannel(channelID)
}

// cleanupConnection cleans up resources when a client disconnects
func (s *LinkSocksServer) cleanupConnection(clientID uuid.UUID, token string) {
	if clientID == uuid.Nil {
		return
	}

	var clientIP string
	var ws *WSConn
	var role directClientRole
	// Notify connectors when a reverse (provider) leaves; notify reverse clients when
	// a connector leaves. Partners counts must update on both connect and disconnect.
	var notifyConnectors bool
	var notifyReverseToken string
	var departedSession uuid.UUID
	var departedToken string

	s.mu.Lock()
	// Get client IP from the connection
	if w, exists := s.clients[clientID]; exists {
		clientIP = w.GetClientIP()
		ws = w
	}

	// Prefer role recorded at authentication time.
	if meta, ok := s.clientMeta[clientID]; ok && meta != nil {
		role = meta.Role
		departedSession = meta.DirectSessionID
		departedToken = meta.InternalToken
		switch meta.Role {
		case directClientRoleReverse:
			notifyConnectors = true
		case directClientRoleConnector:
			notifyReverseToken = meta.ReverseToken
		}
	}

	// Clean up connection in tokenClients
	if token != "" && s.tokenClients[token] != nil {
		clients := make([]clientInfo, 0, len(s.tokenClients[token]))
		for _, client := range s.tokenClients[token] {
			if client.ID != clientID {
				clients = append(clients, client)
			}
		}
		if len(clients) == 0 {
			delete(s.tokenClients, token)
			delete(s.tokenIndexes, token)
		} else {
			s.tokenClients[token] = clients
		}

		// Fallback when clientMeta is missing (should be rare for authenticated clients).
		if role == "" {
			if _, isReverse := s.tokens[token]; isReverse {
				notifyConnectors = true
				role = directClientRoleReverse
			} else if reverseToken, isConnector := s.connectorTokens[token]; isConnector {
				notifyReverseToken = reverseToken
				role = directClientRoleConnector
			}
		}
	}

	// Clean up client connection
	delete(s.clients, clientID)
	delete(s.clientMeta, clientID)
	if departedSession != uuid.Nil {
		for _, meta := range s.clientMeta {
			if meta != nil && meta.InternalToken == departedToken && meta.Role == role &&
				meta.DirectSessionID == departedSession {
				departedSession = uuid.Nil
				break
			}
		}
	}
	s.mu.Unlock()

	// Broadcast outside the lock to avoid deadlock
	if notifyConnectors {
		s.broadcastPartnersToConnectors(departedToken, departedSession)
	}
	if notifyReverseToken != "" {
		s.broadcastPartnersToReverseClients(notifyReverseToken, departedSession)
	}

	// Established channels on a departed connector/provider link survive
	// within the transport grace window, then are torn down and the peer is
	// notified. Forward clients are covered by the relay-side retry loop.
	if s.transportGrace > 0 && ws != nil {
		switch role {
		case directClientRoleConnector, directClientRoleReverse:
			s.scheduleChannelGraceCleanup(ws, s.transportGrace)
		}
	}

	s.log.Info().Str("client_id", clientID.String()).Str("client_ip", clientIP).Msg("Client disconnected")
}

// rebindConnectorChannels points the channels of a reconnected connector link
// at the fresh connection. The previous link's channels keep their provider
// mapping while the connector is away; once it returns, provider replies must
// flow to the new link immediately instead of hitting the dead one.
func (s *LinkSocksServer) connectorTokenForLink(reverseToken string, ws *WSConn) string {
	if ws == nil {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for clientID, client := range s.clients {
		if client != ws {
			continue
		}
		meta := s.clientMeta[clientID]
		if meta == nil || meta.Role != directClientRoleConnector || meta.ReverseToken != reverseToken {
			return ""
		}
		return meta.InternalToken
	}
	return ""
}

func (s *LinkSocksServer) rebindConnectorChannels(reverseToken string, ws *WSConn) {
	if ws == nil {
		return
	}
	connectorToken := s.connectorTokenForLink(reverseToken, ws)
	if connectorToken == "" {
		return
	}
	s.connCache.mu.RLock()
	ids := append([]uuid.UUID(nil), s.connCache.tokenCache[reverseToken]...)
	s.connCache.mu.RUnlock()

	s.mu.RLock()
	online := make(map[*WSConn]bool, len(s.clients))
	for _, w := range s.clients {
		online[w] = true
	}
	s.mu.RUnlock()

	for _, id := range ids {
		s.connCache.mu.Lock()
		cur := s.connCache.channelIDToConnector[id]
		if s.connCache.channelIDToConnectorToken[id] != connectorToken {
			s.connCache.mu.Unlock()
			continue
		}

		// A connector link may be gone without the server noticing yet (no
		// pong within the staleness window): only a genuinely live link keeps
		// its channel mappings.
		stale := cur != nil && (!online[cur] || cur.isStale(time.Now()))
		if stale {
			s.connCache.channelIDToConnector[id] = ws
			s.log.Info().Str("channel_id", id.String()).Msg("Rebound connector channel onto reconnected link")
		}
		s.connCache.mu.Unlock()

		if stale {
			// The previous link was dead: replay any return-path data that
			// arrived while the connector was away onto the fresh link.
			s.drainConnectorReturn(id, ws)
		}
	}
}

// scheduleChannelGraceCleanup tears down the channels carried by a departed
// connector/provider link after the transport grace window, unless they were
// rebound in the meantime. The surviving peer is notified with a disconnect.
func (s *LinkSocksServer) scheduleChannelGraceCleanup(ws *WSConn, grace time.Duration) {
	s.connCache.mu.RLock()
	seen := make(map[uuid.UUID]struct{})
	var ids []uuid.UUID
	for id, w := range s.connCache.channelIDToConnector {
		if w == ws {
			ids = append(ids, id)
			seen[id] = struct{}{}
		}
	}
	for id, w := range s.connCache.channelIDToClient {
		if w == ws {
			if _, dup := seen[id]; dup {
				continue
			}
			ids = append(ids, id)
		}
	}
	s.connCache.mu.RUnlock()

	for _, id := range ids {
		id := id
		time.AfterFunc(grace, func() {
			s.connCache.mu.RLock()
			connector := s.connCache.channelIDToConnector[id]
			provider := s.connCache.channelIDToClient[id]
			stillDead := connector == ws || provider == ws
			var peer *WSConn
			if connector == ws {
				peer = provider
			} else if provider == ws {
				peer = connector
			}
			s.connCache.mu.RUnlock()
			if !stillDead {
				return
			}
			if peer != nil && peer != ws {
				disc := DisconnectMessage{ChannelID: id, Error: "peer link expired"}
				s.relay.logMessage(disc, "send", peer.Label())
				if err := peer.WriteMessage(disc); err != nil {
					s.log.Debug().Err(err).Msg("Failed to notify peer of expired channel")
				}
			}
			s.cleanupConnectorChannel(id)
			s.log.Warn().Str("channel_id", id.String()).Msg("Channel expired after transport grace")
		})
	}
}

// broadcastPartnersToConnectors sends each connector the current number of providers for its reverse token.
func (s *LinkSocksServer) broadcastPartnersToConnectors(departedToken string, departedSession uuid.UUID) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for connectorToken, reverseToken := range s.connectorTokens {
		partnersMsg := PartnersMessage{Count: len(s.tokenClients[reverseToken])}
		if departedSession != uuid.Nil && reverseToken == departedToken {
			partnersMsg.DepartedSessionID = &departedSession
		}
		if clients, ok := s.tokenClients[connectorToken]; ok {
			for _, client := range clients {
				s.relay.logMessage(partnersMsg, "send", client.Conn.Label())
				if err := client.Conn.WriteMessage(partnersMsg); err != nil {
					s.log.Debug().Err(err).Msg("Failed to send partners update to connector")
				}
			}
		}
	}
}

// broadcastPartnersToReverseClients sends the current number of connectors to all reverse clients for a given token
func (s *LinkSocksServer) broadcastPartnersToReverseClients(reverseToken string, departedSession uuid.UUID) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// Count total connectors for this reverse token
	connectorCount := 0
	for connectorToken, rt := range s.connectorTokens {
		if rt == reverseToken {
			if clients, ok := s.tokenClients[connectorToken]; ok {
				connectorCount += len(clients)
			}
		}
	}

	// Create partners message
	partnersMsg := PartnersMessage{
		Count: connectorCount,
	}
	if departedSession != uuid.Nil {
		partnersMsg.DepartedSessionID = &departedSession
	}

	// Send to all reverse clients
	if clients, ok := s.tokenClients[reverseToken]; ok {
		for _, client := range clients {
			s.relay.logMessage(partnersMsg, "send", client.Conn.Label())
			if err := client.Conn.WriteMessage(partnersMsg); err != nil {
				s.log.Debug().Err(err).Msg("Failed to send partners update to reverse client")
			}
		}
	}
}

// getNextWebSocketLocked returns the next available connection for token
// using round-robin, restricted to links that speak the given protocol major.
// major 0 matches any generation (used by the relay-side local proxy path).
// Caller must hold s.mu.
func (s *LinkSocksServer) getNextWebSocketLocked(token string, major byte) (*WSConn, error) {
	if _, exists := s.tokenClients[token]; !exists || len(s.tokenClients[token]) == 0 {
		return nil, fmt.Errorf("no available clients for token")
	}

	clients := s.tokenClients[token]
	count := len(clients)
	currentIndex := s.tokenIndexes[token]
	s.tokenIndexes[token] = (currentIndex + 1) % count

	for offset := 0; offset < count; offset++ {
		idx := (currentIndex + offset) % count
		conn := clients[idx].Conn
		if major == 0 || protocolMajor(conn.ProtocolVersion()) == major {
			s.log.Trace().Int("index", idx).Msg("Using client index for request")
			return conn, nil
		}
	}
	return nil, fmt.Errorf("no available clients for token with protocol major %d", major)
}

// getNextWebSocket gets next available WebSocket connection using round-robin
func (s *LinkSocksServer) getNextWebSocket(token string) (*WSConn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getNextWebSocketLocked(token, 0)
}

// getNextWebSocketForVersion returns the next connection for token that
// matches the given protocol major.
func (s *LinkSocksServer) getNextWebSocketForVersion(token string, major byte) (*WSConn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getNextWebSocketLocked(token, major)
}

// notifyTokenAvailabilityLocked wakes all requests waiting for a provider of
// token. Caller must hold s.mu.
func (s *LinkSocksServer) notifyTokenAvailabilityLocked(token string) {
	if state := s.providerWaits[token]; state != nil {
		close(state.changed)
		state.changed = make(chan struct{})
	}
}

func (s *LinkSocksServer) revokeProviderWaitLocked(token string) {
	if state := s.providerWaits[token]; state != nil {
		delete(s.providerWaits, token)
		close(state.changed)
	}
}

func (s *LinkSocksServer) providerWaitStateLocked(token string) (*providerWaitState, error) {
	if _, exists := s.tokens[token]; s.closed || !exists {
		return nil, errProviderRevoked
	}
	state := s.providerWaits[token]
	if state == nil {
		state = &providerWaitState{changed: make(chan struct{})}
		s.providerWaits[token] = state
	}
	return state, nil
}

// connectorPumpSpec describes the bind request one connector pump drives.
type connectorPumpSpec struct {
	channelID uuid.UUID
	// bindMessage builds the message forwarded to the provider on every bind
	// and rebind: the plaintext Connect for V1, ChannelOpen for V2 (whose
	// destination travels sealed between the peers).
	bindMessage func(resume bool) BaseMessage
}

// startConnectorPump runs the per-channel forwarder pump: it binds the
// channel to a provider, drains buffered data in order, and rebinds to a new
// provider (with Resume) whenever the provider link drops. The pump runs on
// its own context so it survives connector/provider link drops within the
// transport grace window; channel cleanup (cleanupConnectorChannel) closes
// the queue, which ends the pump.
func (s *LinkSocksServer) startConnectorPump(m ConnectMessage, ws *WSConn, reverseToken string, connCtx context.Context) {
	spec := connectorPumpSpec{
		channelID: m.ChannelID,
		bindMessage: func(resume bool) BaseMessage {
			req := m
			req.Resume = resume
			return req
		},
	}
	s.startConnectorPumpSpec(spec, m.Resume, ws, reverseToken, connCtx)
}

// startConnectorPumpV2 drives the same pump for a protocol V2 channel: the
// provider binds through ChannelOpen and every payload is opaque ciphertext.
func (s *LinkSocksServer) startConnectorPumpV2(m ChannelOpenMessage, ws *WSConn, reverseToken string, connCtx context.Context) {
	spec := connectorPumpSpec{
		channelID: m.ChannelID,
		bindMessage: func(resume bool) BaseMessage {
			return ChannelOpenMessage{ChannelID: m.ChannelID, Resume: resume}
		},
	}
	s.startConnectorPumpSpec(spec, m.Resume, ws, reverseToken, connCtx)
}

func (s *LinkSocksServer) startConnectorPumpSpec(spec connectorPumpSpec, initialResume bool, ws *WSConn, reverseToken string, connCtx context.Context) {
	connectorToken := s.connectorTokenForLink(reverseToken, ws)
	go func() {
		m := spec.channelID
		// A resume on a reconnected connector link must not start a second
		// pump over the same queue; rebind the mapping only.
		s.connCache.mu.Lock()
		if connectorToken == "" || s.connCache.channelIDToConnectorToken[m] != connectorToken || s.connCache.orphanQueues[m] == nil {
			s.connCache.mu.Unlock()
			return
		}
		returnBuffer := s.connCache.returnQueues[m]
		if s.connCache.pumpActive[m] {
			if initialResume {
				s.connCache.channelIDToConnector[m] = ws
			}
			if connectorToken != "" {
				s.connCache.channelIDToConnectorToken[m] = connectorToken
			}
			s.connCache.mu.Unlock()
			if initialResume {
				s.startConnectorReturnWorker(m, returnBuffer)
			}
			return
		}
		s.connCache.pumpActive[m] = true
		s.connCache.mu.Unlock()

		// The pump owns the channel state; a resume handled above must not run cleanup.
		defer s.cleanupConnectorChannel(m)
		defer func() {
			s.connCache.mu.Lock()
			delete(s.connCache.pumpActive, m)
			s.connCache.mu.Unlock()
		}()

		pumpCtx := connCtx
		if s.transportGrace > 0 {
			pumpCtx = context.Background()
		}
		boundBefore := initialResume
		var reverseWS *WSConn
		// pending preserves the exact next channel message across provider
		// link failure so data and control frames retain their stream order.
		var pending BaseMessage
		// The first provider selection prefers the channel's reported bind. A
		// V2 direct channel tells the relay which provider holds its dialed
		// connection, and a sealed resume must reach that machine instead of
		// a fresh round-robin pick. Later rebinds keep the round-robin heal
		// path so one stale binding cannot pin the pump to a dead link.
		preferBound := true

		for {
			if !s.pumpQueueAlive(m) {
				return
			}
			if reverseWS == nil {
				var w *WSConn
				if preferBound {
					preferBound = false
					w = s.boundProviderFor(m)
					if w != nil {
						s.log.Trace().Str("channel_id", m.String()).Str("provider", w.Label()).
							Msg("Binding channel to its reported direct peer")
					}
				}
				if w == nil {
					var err error
					w, err = s.waitForNextWebSocket(pumpCtx, reverseToken, s.connectorWait, protocolMajor(ws.ProtocolVersion()))
					if err != nil {
						if errors.Is(err, errProviderRevoked) || pumpCtx.Err() != nil || !s.pumpQueueAlive(m) {
							return
						}
						if !boundBefore {
							s.log.Debug().Err(err).Msg("Refusing connector connect")
							response := ConnectResponseMessage{
								ChannelID: m,
								Success:   false,
								Error:     "no available reverse clients",
							}
							s.relay.logMessage(response, "send", ws.Label())
							if werr := ws.WriteMessage(response); werr != nil {
								s.log.Debug().Err(werr).Msg("Failed to send connect failure response")
							}
							return
						}
						// Rebind path: no provider is currently online for the
						// token; back off instead of spinning on the token lookup.
						time.Sleep(200 * time.Millisecond)
						continue
					}
				}
				reverseWS = w
			}

			// Store channel_id mapping for connector. The mapping is published
			// only after the bind message is written below, so data drained
			// from the buffer can never overtake it. A rebind must not
			// overwrite a channel that a reconnected connector link already
			// claimed via rebindConnectorChannels; the pump only publishes
			// the mapping when it owns it (missing or still the same link).
			s.connCache.mu.Lock()
			if s.connCache.channelIDToConnectorToken[m] != connectorToken {
				s.connCache.mu.Unlock()
				return
			}
			if cur := s.connCache.channelIDToConnector[m]; cur == nil || cur == ws {
				s.connCache.channelIDToConnector[m] = ws
			}
			returnBuffer := s.connCache.returnQueues[m]
			if returnBuffer == nil {
				returnBuffer = newOrphanData()
				s.connCache.returnQueues[m] = returnBuffer
			}
			if connectorToken != "" {
				s.connCache.channelIDToConnectorToken[m] = connectorToken
			}
			s.connCache.channelIDToClient[m] = reverseWS
			if !containsChannelID(s.connCache.tokenCache[reverseToken], m) {
				s.connCache.tokenCache[reverseToken] = append(s.connCache.tokenCache[reverseToken], m)
			}
			var queue chan BaseMessage
			var queueDone <-chan struct{}
			var queueBuffer *orphanData
			if od, ok := s.connCache.orphanQueues[m]; ok {
				if od.timer != nil {
					od.timer.Stop()
					od.timer = nil
				}
				queueBuffer = od
				queue = od.queue
				queueDone = od.done
			}
			if queue == nil {
				queueBuffer = newOrphanData()
				s.connCache.orphanQueues[m] = queueBuffer
				queueBuffer.timer = time.AfterFunc(orphanDataTTL, func() { s.expireOrphanData(m, queueBuffer) })
				queue = queueBuffer.queue
				queueDone = queueBuffer.done
			}
			s.connCache.mu.Unlock()
			req := spec.bindMessage(boundBefore)
			s.relay.logMessage(req, "send", ws.Label())
			if err := reverseWS.WriteMessage(req); err != nil {
				s.log.Debug().Err(err).Msg("Failed to bind provider, retrying")
				if !boundBefore {
					boundBefore = true
				}
				reverseWS = nil
				continue
			}
			boundBefore = true
			s.log.Trace().Str("channel_id", m.String()).Msg("Channel bound to provider")

			s.startConnectorReturnWorker(m, returnBuffer)
		drain:
			for {
				var msg BaseMessage
				if pending != nil {
					msg = pending
					pending = nil
				} else {
					select {
					case <-s.relay.done:
						return
					case <-pumpCtx.Done():
						return
					case <-queueDone:
						return
					case dm, ok := <-queue:
						if !ok {
							return
						}
						msg = dm
						queueBuffer.notifySpace()
					}
				}
				s.relay.logMessage(msg, "send", ws.Label())
				if err := reverseWS.WriteMessage(msg); err != nil {
					s.log.Debug().Err(err).Msg("Provider link dropped, rebinding")
					pending = msg
					reverseWS = nil
					break drain
				}
				if isTerminalChannelMessage(msg) {
					s.cleanupConnectorChannel(m)
					s.relay.disconnectChannel(m)
					return
				}
			}
		}
	}()
}

// pumpQueueAlive reports whether the channel still has a buffer, i.e. it has
// not been cleaned up.
func (s *LinkSocksServer) pumpQueueAlive(channelID uuid.UUID) bool {
	s.connCache.mu.RLock()
	_, ok := s.connCache.orphanQueues[channelID]
	s.connCache.mu.RUnlock()
	return ok
}

func containsChannelID(ids []uuid.UUID, id uuid.UUID) bool {
	for _, existing := range ids {
		if existing == id {
			return true
		}
	}
	return false
}

func (s *LinkSocksServer) terminateOverloadedChannel(channelID uuid.UUID, source *WSConn, reason string) {
	disconnect := DisconnectMessage{ChannelID: channelID, Error: reason}
	targets := make(map[*WSConn]struct{}, 3)
	if source != nil {
		targets[source] = struct{}{}
	}
	s.connCache.mu.RLock()
	if target := s.connCache.channelIDToConnector[channelID]; target != nil {
		targets[target] = struct{}{}
	}
	if target := s.connCache.channelIDToClient[channelID]; target != nil {
		targets[target] = struct{}{}
	}
	s.connCache.mu.RUnlock()

	for target := range targets {
		s.relay.logMessage(disconnect, "send", target.Label())
		_ = target.WriteMessage(disconnect)
	}
	s.cleanupConnectorChannel(channelID)
	s.relay.cleanupChannelState(channelID)
}

func (s *LinkSocksServer) enqueueLocalChannelMessage(channelID uuid.UUID, queue chan BaseMessage, msg BaseMessage, source *WSConn) {
	err := enqueueChannelMessageWithTimeout(queue, msg, sharedDispatcherBackpressureWait, nil, s.relay.done)
	if errors.Is(err, errChannelQueueBackpressure) || errors.Is(err, errChannelQueueUnavailable) {
		s.log.Warn().Str("channel_id", channelID.String()).Msg("Channel receive queue remained full")
		s.terminateOverloadedChannel(channelID, source, err.Error())
	}
}

// routeConnectorData forwards a connector DataMessage to the mapped reverse
// client. Data for an unbound channel is retained until its pump binds it.
func (s *LinkSocksServer) routeConnectorData(m DataMessage, src *WSConn) {
	s.routeConnectorPayload(m.ChannelID, m, src)
}

// routeConnectorSealed forwards one protocol V2 ciphertext frame from a
// connector to the mapped provider without inspecting its contents.
func (s *LinkSocksServer) routeConnectorSealed(m SealedMessage, src *WSConn) {
	s.routeConnectorPayload(m.ChannelID, m, src)
}

func (s *LinkSocksServer) routeConnectorPayload(channelID uuid.UUID, msg BaseMessage, src *WSConn) {
	s.connCache.mu.RLock()
	od, queued := s.connCache.orphanQueues[channelID]
	targetWS := s.connCache.channelIDToClient[channelID]
	s.connCache.mu.RUnlock()

	if queued {
		err := od.enqueueWithTimeout(msg, s.relay.done, sharedDispatcherBackpressureWait)
		if errors.Is(err, errChannelQueueBackpressure) || errors.Is(err, errChannelQueueUnavailable) {
			s.log.Warn().Str("channel_id", channelID.String()).Msg("Orphan data queue remained full")
			s.terminateOverloadedChannel(channelID, src, err.Error())
		}
		return
	}
	if targetWS != nil {
		s.relay.logMessage(msg, "send", src.Label())
		if err := targetWS.WriteMessage(msg); err != nil {
			s.log.Debug().Err(err).Str("channel_id", channelID.String()).Msg("Failed to forward channel payload")
			s.terminateOverloadedChannel(channelID, src, "channel payload delivery failed")
			return
		}
		if isTerminalChannelMessage(msg) {
			s.cleanupConnectorChannel(channelID)
			s.relay.disconnectChannel(channelID)
		}
		return
	}
	s.bufferOrphanPayload(channelID, msg, src)
}

// bufferConnectorReturn serializes all provider-to-connector traffic through
// one bounded queue so a reconnect cannot reorder newer frames ahead of
// messages that were waiting for the previous connector link.
func (s *LinkSocksServer) bufferConnectorReturn(channelID uuid.UUID, m BaseMessage, source *WSConn) {
	s.connCache.mu.Lock()
	od, ok := s.connCache.returnQueues[channelID]
	if !ok {
		od = newOrphanData()
		s.connCache.returnQueues[channelID] = od
	}
	if od.timer == nil {
		od.timer = time.AfterFunc(orphanDataTTL, func() { s.expireConnectorReturn(channelID, od) })
	}
	s.connCache.mu.Unlock()

	err := od.enqueueWithTimeout(m, s.relay.done, sharedDispatcherBackpressureWait)
	if err == nil {
		s.log.Trace().Str("channel_id", channelID.String()).Msg("Buffered return-path data for connector link")
		s.startConnectorReturnWorker(channelID, od)
		return
	}
	if errors.Is(err, errChannelQueueBackpressure) || errors.Is(err, errChannelQueueUnavailable) {
		s.log.Warn().Str("channel_id", channelID.String()).Msg("Return-path data queue remained full")
		s.terminateOverloadedChannel(channelID, source, err.Error())
	}
}

func (s *LinkSocksServer) startConnectorReturnWorker(channelID uuid.UUID, expected *orphanData) {
	if expected == nil {
		return
	}
	expected.sendMu.Lock()
	expected.initializeLocked()
	if expected.closed {
		expected.sendMu.Unlock()
		return
	}
	if !expected.workerStarted {
		expected.workerStarted = true
		go s.runConnectorReturnWorker(channelID, expected)
	}
	select {
	case expected.wake <- struct{}{}:
	default:
	}
	expected.sendMu.Unlock()
}

func (s *LinkSocksServer) runConnectorReturnWorker(channelID uuid.UUID, od *orphanData) {
	od.sendMu.Lock()
	od.initializeLocked()
	done := od.done
	wake := od.wake
	od.sendMu.Unlock()

	var failedTarget *WSConn
	for {
		select {
		case <-done:
			return
		case <-wake:
		}

		for {
			s.connCache.mu.RLock()
			target := s.connCache.channelIDToConnector[channelID]
			s.connCache.mu.RUnlock()
			if target == nil || target == failedTarget {
				break
			}

			od.sendMu.Lock()
			if od.closed {
				od.sendMu.Unlock()
				return
			}
			var msg BaseMessage
			hasMessage := false
			select {
			case msg = <-od.queue:
				od.notifySpaceLocked()
				hasMessage = true
			default:
			}
			od.sendMu.Unlock()
			if !hasMessage {
				break
			}

			s.relay.logMessage(msg, "send", target.Label())
			if err := target.WriteMessage(msg); err != nil {
				s.log.Debug().Err(err).Str("channel_id", channelID.String()).Msg("Failed to deliver buffered return-path data")
				od.sendMu.Lock()
				if od.closed {
					od.sendMu.Unlock()
					return
				}
				merged := append([]BaseMessage{msg}, drainQueue(od.queue)...)
				if len(merged) > cap(od.queue) {
					od.sendMu.Unlock()
					s.terminateOverloadedChannel(channelID, target, "buffered return data exceeded queue capacity after connector link failure")
					return
				}
				for _, buffered := range merged {
					od.queue <- buffered
				}
				if len(od.queue) < cap(od.queue) {
					od.notifySpaceLocked()
				}
				od.sendMu.Unlock()
				failedTarget = target
				break
			}
			failedTarget = nil
			if isTerminalChannelMessage(msg) {
				s.cleanupConnectorChannel(channelID)
				s.relay.disconnectChannel(channelID)
				return
			}
		}
	}
}

func (s *LinkSocksServer) drainConnectorReturn(channelID uuid.UUID, target *WSConn) {
	if target == nil {
		return
	}
	s.connCache.mu.RLock()
	od := s.connCache.returnQueues[channelID]
	s.connCache.mu.RUnlock()
	s.startConnectorReturnWorker(channelID, od)
}

// expireConnectorReturn terminates a channel whose connector did not return
// before its buffered response data expired.
func (s *LinkSocksServer) expireConnectorReturn(channelID uuid.UUID, expected *orphanData) {
	s.connCache.mu.Lock()
	od, ok := s.connCache.returnQueues[channelID]
	if !ok || od != expected {
		s.connCache.mu.Unlock()
		return
	}
	if _, bound := s.connCache.channelIDToConnector[channelID]; bound {
		od.timer = nil
		s.connCache.mu.Unlock()
		return
	}
	delete(s.connCache.returnQueues, channelID)
	od.close()
	s.connCache.mu.Unlock()

	s.log.Warn().Str("channel_id", channelID.String()).Msg("Connector did not reconnect before buffered data expired")
	s.terminateOverloadedChannel(channelID, nil, "connector did not reconnect before buffered data expired")
}

func isTerminalChannelMessage(msg BaseMessage) bool {
	switch m := msg.(type) {
	case DisconnectMessage:
		return !m.CloseWrite
	case ConnectResponseMessage:
		return !m.Success
	default:
		return false
	}
}

// drainQueue non-blockingly empties a buffered message queue.
func drainQueue(q chan BaseMessage) []BaseMessage {
	var out []BaseMessage
	for {
		select {
		case m := <-q:
			out = append(out, m)
		default:
			return out
		}
	}
}

// bufferOrphanPayload retains frames until the channel pump binds the provider.
func (s *LinkSocksServer) bufferOrphanPayload(channelID uuid.UUID, msg BaseMessage, source *WSConn) {
	s.connCache.mu.Lock()
	od, ok := s.connCache.orphanQueues[channelID]
	if !ok {
		od = newOrphanData()
		s.connCache.orphanQueues[channelID] = od
		od.timer = time.AfterFunc(orphanDataTTL, func() { s.expireOrphanData(channelID, od) })
	}
	s.connCache.mu.Unlock()

	err := od.enqueueWithTimeout(msg, s.relay.done, sharedDispatcherBackpressureWait)
	if err == nil {
		s.log.Trace().Str("channel_id", channelID.String()).Msg("Buffered data for unbound channel")
		return
	}
	if errors.Is(err, errChannelQueueBackpressure) || errors.Is(err, errChannelQueueUnavailable) {
		s.log.Warn().Str("channel_id", channelID.String()).Msg("Orphan data queue remained full")
		s.terminateOverloadedChannel(channelID, source, err.Error())
	}
}

// reserveOrphanQueue ensures a per-channel buffer exists before the async
// provider lookup publishes the channel mapping.
func (s *LinkSocksServer) reserveOrphanQueue(channelID uuid.UUID) {
	s.connCache.mu.Lock()
	if _, ok := s.connCache.orphanQueues[channelID]; !ok {
		od := newOrphanData()
		s.connCache.orphanQueues[channelID] = od
		od.timer = time.AfterFunc(orphanDataTTL, func() { s.expireOrphanData(channelID, od) })
	}
	s.connCache.mu.Unlock()
}

// expireOrphanData terminates a channel whose provider binding never completed.
func (s *LinkSocksServer) expireOrphanData(channelID uuid.UUID, expected *orphanData) {
	s.connCache.mu.Lock()
	od, ok := s.connCache.orphanQueues[channelID]
	if !ok || od != expected {
		s.connCache.mu.Unlock()
		return
	}
	if _, bound := s.connCache.channelIDToClient[channelID]; bound {
		s.connCache.mu.Unlock()
		return
	}
	delete(s.connCache.orphanQueues, channelID)
	s.removeConnectorChannelIndexLocked(channelID)
	od.close()
	s.connCache.mu.Unlock()

	s.log.Warn().Str("channel_id", channelID.String()).Msg("Provider binding did not complete before buffered data expired")
	s.terminateOverloadedChannel(channelID, nil, "provider binding timed out before buffered data was delivered")
}

// cleanupConnectorChannel removes all server-side state for a connector
// channel and closes its orphan/return queues, waking goroutines draining
// them. Safe to call more than once; must not be called while holding
// connCache.mu.
func (s *LinkSocksServer) cleanupConnectorChannel(channelID uuid.UUID) {
	s.connCache.mu.Lock()
	delete(s.connCache.channelIDToClient, channelID)
	delete(s.connCache.channelIDToConnector, channelID)
	s.removeConnectorChannelIndexLocked(channelID)
	if od, ok := s.connCache.orphanQueues[channelID]; ok {
		delete(s.connCache.orphanQueues, channelID)
		od.close()
	}
	if od, ok := s.connCache.returnQueues[channelID]; ok {
		delete(s.connCache.returnQueues, channelID)
		od.close()
	}
	delete(s.connCache.pumpActive, channelID)
	s.connCache.mu.Unlock()
}

func (s *LinkSocksServer) removeConnectorChannelIndexLocked(channelID uuid.UUID) {
	delete(s.connCache.channelIDToConnectorToken, channelID)
	for token, ids := range s.connCache.tokenCache {
		filtered := ids[:0]
		for _, id := range ids {
			if id != channelID {
				filtered = append(filtered, id)
			}
		}
		if len(filtered) == 0 {
			delete(s.connCache.tokenCache, token)
		} else if len(filtered) != len(ids) {
			s.connCache.tokenCache[token] = filtered
		}
	}
}

// boundProviderFor returns the provider a channel reported through
// ChannelBind — for a V2 direct channel, the machine holding its dialed
// upstream connection — or nil when the mapping is absent or stale.
func (s *LinkSocksServer) boundProviderFor(channelID uuid.UUID) *WSConn {
	s.connCache.mu.RLock()
	ws := s.connCache.channelIDToClient[channelID]
	s.connCache.mu.RUnlock()
	if ws == nil || ws.isStale(time.Now()) {
		return nil
	}
	return ws
}

// waitForNextWebSocket waits for a provider of the given token whose protocol
// generation matches the given major (0 matches any generation).
func (s *LinkSocksServer) waitForNextWebSocket(ctx context.Context, token string, timeout time.Duration, major byte) (*WSConn, error) {
	s.mu.Lock()
	state, err := s.providerWaitStateLocked(token)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if timeout <= 0 {
		ws, err := s.getNextWebSocketLocked(token, major)
		s.mu.Unlock()
		return ws, err
	}
	state.waiters++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		state.waiters--
		s.mu.Unlock()
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		s.mu.Lock()
		if s.closed || s.providerWaits[token] != state {
			s.mu.Unlock()
			return nil, errProviderRevoked
		}
		ws, err := s.getNextWebSocketLocked(token, major)
		changed := state.changed
		s.mu.Unlock()
		if err == nil {
			return ws, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return nil, err
		case <-changed:
		}
	}
}

// GetConnectorWaitCount returns the number of connector requests currently
// waiting for a provider of the given reverse token.
func (s *LinkSocksServer) GetConnectorWaitCount(token string) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if state := s.providerWaits[token]; state != nil {
		return state.waiters
	}
	return 0
}

// waitForClients waits for clients to be available for the given token
func (s *LinkSocksServer) waitForClients(ctx context.Context, token string, addr net.Addr) error {
	s.mu.Lock()
	state, err := s.providerWaitStateLocked(token)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for {
		s.mu.RLock()
		if s.closed || s.providerWaits[token] != state {
			s.mu.RUnlock()
			return errProviderRevoked
		}
		available := len(s.tokenClients[token]) > 0
		changed := state.changed
		s.mu.RUnlock()
		if available {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			s.log.Debug().Str("addr", addr.String()).Msg("No valid clients after timeout")
			return fmt.Errorf("no valid clients after timeout")
		case <-changed:
		}
	}
}

// handleSocksRequest handles incoming local proxy connections.
func (s *LinkSocksServer) handleSocksRequest(ctx context.Context, socksConn net.Conn, addr net.Addr, token string) error {
	defer releaseProxyHandshake(ctx)
	stopClose := context.AfterFunc(ctx, func() { _ = socksConn.Close() })
	defer stopClose()

	if err := s.waitForClients(ctx, token, addr); err != nil {
		return s.relay.refuseLocalProxyRequest(ctx, socksConn, 3)
	}

	s.mu.RLock()
	maxAttempts := len(s.tokenClients[token])
	s.mu.RUnlock()
	if maxAttempts == 0 {
		return s.relay.refuseLocalProxyRequest(ctx, socksConn, 3)
	}

	var ws *WSConn
	for attempt := 0; attempt < maxAttempts; attempt++ {
		var err error
		ws, err = s.getNextWebSocket(token)
		if err != nil {
			return s.relay.refuseLocalProxyRequest(ctx, socksConn, 3)
		}
		if pingErr := ws.SyncWriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second)); pingErr != nil {
			s.log.Debug().Str("ws_label", ws.Label()).Msg("WS ping failed, trying next client")
			continue
		}
		s.log.Trace().Str("ws_label", ws.Label()).Msg("Selected reverse client for local proxy request")
		break
	}

	var username, password string
	var tokenAC *AccessControl
	s.mu.RLock()
	if auth, ok := s.tokenOptions[token]; ok {
		username = auth.Username
		password = auth.Password
		tokenAC = auth.AccessControl
	}
	s.mu.RUnlock()

	if tokenAC != nil {
		ctx = withAccessControl(ctx, tokenAC)
	}
	return s.relay.HandleLocalProxyRequest(ctx, ws, socksConn, username, password)
}

// rejectConnectRequest replies a failed connection attempt to the requester.
func (s *LinkSocksServer) rejectConnectRequest(ws *WSConn, m ConnectMessage, reason string) {
	response := ConnectResponseMessage{
		ChannelID: m.ChannelID,
		Success:   false,
		Error:     reason,
	}
	s.relay.logMessage(response, "send", ws.Label())
	if err := ws.WriteMessage(response); err != nil {
		s.log.Debug().Err(err).Msg("Failed to send access control failure response")
	}
}

// runSocksServer runs a SOCKS5 server for a specific token and port
// startSocksTaskLocked acquires one listener reference for the entire task.
// The caller holds s.mu. Binding failures never enter the task registry.
func (s *LinkSocksServer) startSocksTaskLocked(ctx context.Context, token string, socksPort int) error {
	if s.closed {
		return errors.New("server is closed")
	}
	if task := s.socksTasks[socksPort]; task != nil {
		select {
		case <-task.done:
			delete(s.socksTasks, socksPort)
		default:
			return nil
		}
	}
	listener, err := s.socketManager.GetListener(socksPort)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	task := &socksTask{cancel: cancel, done: make(chan struct{})}
	s.socksTasks[socksPort] = task
	go func() {
		err := s.serveSocksListener(ctx, token, listener)
		s.socketManager.ReleaseListener(socksPort)
		cancel()
		close(task.done)
		s.mu.Lock()
		if s.socksTasks[socksPort] == task {
			delete(s.socksTasks, socksPort)
		}
		s.mu.Unlock()
		if err != nil {
			s.log.Warn().Err(err).Int("port", socksPort).Msg("SOCKS server error")
		}
	}()
	return nil
}

// stopSocksTaskLocked waits for the accept loop to release its listener before
// the port can be assigned to another token. The worker signals done before
// acquiring s.mu to remove its registry entry.
func (s *LinkSocksServer) stopSocksTaskLocked(port int) {
	if task := s.socksTasks[port]; task != nil {
		task.cancel()
		<-task.done
		delete(s.socksTasks, port)
	}
}

func (s *LinkSocksServer) runSocksServer(ctx context.Context, token string, socksPort int) error {
	listener, err := s.socketManager.GetListener(socksPort)
	if err != nil {
		return err
	}
	defer s.socketManager.ReleaseListener(socksPort)
	return s.serveSocksListener(ctx, token, listener)
}

func (s *LinkSocksServer) serveSocksListener(ctx context.Context, token string, listener net.Listener) error {
	s.log.Debug().Str("addr", listener.Addr().String()).Msg("Local proxy server started (SOCKS5 + HTTP)")

	s.proxyHandshakeLimiterOnce.Do(func() {
		if s.proxyHandshakeLimiter == nil {
			s.proxyHandshakeLimiter = newProxyHandshakeLimiter(maxConcurrentProxyHandshakes)
		}
	})
	limiter := s.proxyHandshakeLimiter

	tcpListener := listener.(*net.TCPListener)
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = tcpListener.SetDeadline(time.Now())
		close(interrupted)
	})
	defer func() {
		if !stop() {
			<-interrupted
		}
		_ = tcpListener.SetDeadline(time.Time{})
	}()

	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if ctx.Err() != nil {
			_ = conn.Close()
			return nil
		}

		release, acquired := limiter.tryAcquire()
		if !acquired {
			s.log.Warn().Int("limit", maxConcurrentProxyHandshakes).Msg("Local proxy handshake capacity reached")
			_ = conn.Close()
			continue
		}
		connCtx := withProxyHandshakeLease(ctx, release)
		go func(conn net.Conn, requestCtx context.Context) {
			defer releaseProxyHandshake(requestCtx)
			defer conn.Close()
			if err := s.handleSocksRequest(requestCtx, conn, conn.RemoteAddr(), token); err != nil && !errors.Is(err, context.Canceled) {
				if errors.Is(err, io.EOF) {
					s.log.Debug().Err(err).Msg("Error handling local proxy request")
				} else {
					s.log.Warn().Err(err).Msg("Error handling local proxy request")
				}
			}
		}(conn, connCtx)
	}
}

func (s *LinkSocksServer) closeConnectorCache() {
	s.connCache.mu.Lock()
	for channelID, od := range s.connCache.orphanQueues {
		delete(s.connCache.orphanQueues, channelID)
		od.close()
	}
	for channelID, od := range s.connCache.returnQueues {
		delete(s.connCache.returnQueues, channelID)
		od.close()
	}
	for channelID := range s.connCache.channelIDToClient {
		delete(s.connCache.channelIDToClient, channelID)
	}
	for channelID := range s.connCache.channelIDToConnector {
		delete(s.connCache.channelIDToConnector, channelID)
	}
	for channelID := range s.connCache.channelIDToConnectorToken {
		delete(s.connCache.channelIDToConnectorToken, channelID)
	}
	for token := range s.connCache.tokenCache {
		delete(s.connCache.tokenCache, token)
	}
	for channelID := range s.connCache.pumpActive {
		delete(s.connCache.pumpActive, channelID)
	}
	s.connCache.mu.Unlock()
}

// Close gracefully shuts down the LinkSocksServer
func (s *LinkSocksServer) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Check if already closed
	if s.closed {
		return
	}
	s.closed = true
	for token := range s.providerWaits {
		s.revokeProviderWaitLocked(token)
	}
	for ws := range s.pendingClients {
		_ = ws.Close()
		delete(s.pendingClients, ws)
	}

	// Cancel main worker as early as possible to stop background goroutines.
	if s.cancelFunc != nil {
		s.cancelFunc()
		s.cancelFunc = nil
	}
	s.closeConnectorCache()

	// Stop optional direct rendezvous UDP listener.
	if s.directRendezvousCancel != nil {
		s.directRendezvousCancel()
		s.directRendezvousCancel = nil
	}
	if s.directRendezvousConn != nil {
		_ = s.directRendezvousConn.Close()
		s.directRendezvousConn = nil
	}

	// Close relay if it exists
	if s.relay != nil {
		s.relay.Close()
	}

	// Clean up all waiting sockets
	if s.waitingSockets != nil {
		s.waitingMu.Lock()
		for port, waiting := range s.waitingSockets {
			if waiting != nil {
				if waiting.cancelTimer != nil {
					waiting.cancelTimer.Stop()
				}
				if waiting.listener != nil {
					waiting.listener.Close()
				}
			}
			delete(s.waitingSockets, port)
		}
		s.waitingMu.Unlock()
	}

	// Stop accept loops before closing the socket manager.
	for port := range s.socksTasks {
		s.stopSocksTaskLocked(port)
	}

	// Clean up all client connections
	if s.clients != nil {
		for clientID, ws := range s.clients {
			if ws != nil {
				ws.Close()
			}
			delete(s.clients, clientID)
		}
	}

	// Close WebSocket server if it exists
	if s.wsServer != nil {
		if err := s.wsServer.Close(); err != nil {
			s.log.Warn().Err(err).Msg("Error closing WebSocket server")
		}
		s.wsServer = nil
	}

	// Close listeners before releasing their port reservations.
	if s.socketManager != nil {
		s.socketManager.Close()
	}
	if s.portPool != nil {
		for _, port := range s.tokens {
			if port > 0 {
				s.portPool.Put(port)
			}
		}
	}

	s.log.Info().Msg("Server stopped")
}

// GetClientCount returns the total number of connected clients
func (s *LinkSocksServer) GetClientCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.clients)
}

// HasClients returns true if there are any connected clients
func (s *LinkSocksServer) HasClients() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.clients) > 0
}

// GetTokenClientCount counts clients connected for a given token
func (s *LinkSocksServer) GetTokenClientCount(token string) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.getTokenClientCountLocked(token)
}

// getTokenClientCountLocked counts clients for a token; caller must hold s.mu
// (read or write). Kept separate so callers already holding the lock don't
// re-acquire it: sync.RWMutex is not reentrant and a second RLock while a
// writer is queued deadlocks (writer-preference RWMutex).
func (s *LinkSocksServer) getTokenClientCountLocked(token string) int {
	return len(s.tokenClients[token])
}
