package linksocks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/rs/zerolog"
)

// expBackoff advances d by factor, capped at max.
func expBackoff(d time.Duration, factor float64, max time.Duration) time.Duration {
	d = time.Duration(float64(d) * factor)
	if d > max {
		d = max
	}
	return d
}

func waitContext(ctx context.Context, delay time.Duration) bool {
	if delay <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func init() {
	// quic-go attempts to increase UDP socket buffer sizes for better throughput.
	// On systems with low rmem/wmem limits or without CAP_NET_ADMIN, it prints a
	// one-time warning via the standard library logger. We silence that warning
	// here and rely on our own diagnostics (direct-quic buffer sizing).
	//
	// Ref: https://github.com/quic-go/quic-go/wiki/UDP-Buffer-Sizes
	if _, ok := os.LookupEnv("QUIC_GO_DISABLE_RECEIVE_BUFFER_WARNING"); !ok {
		_ = os.Setenv("QUIC_GO_DISABLE_RECEIVE_BUFFER_WARNING", "true")
	}
}

const (
	MaxRedirects = 5 // Maximum number of WebSocket redirects to follow

	// directProbeBackoffBase is the default starting delay for direct
	// probe retries; doubles per consecutive failure (see directProbeBackoff).
	directProbeBackoffBase = 2 * time.Second
	// stunDiscoverTimeout is the default per-round STUN discovery timeout.
	stunDiscoverTimeout = 2 * time.Second
)

// nonRetriableError represents an error that should not be retried
type nonRetriableError struct {
	msg string
}

func (e *nonRetriableError) Error() string {
	return e.msg
}

// connectionEstablishedError wraps an error from a connection that was
// successfully established but later dropped (e.g. network reset).
// Callers use this to reset exponential backoff so the reconnect delay
// does not keep growing after a successful session.
type connectionEstablishedError struct {
	cause error
}

func (e *connectionEstablishedError) Error() string { return e.cause.Error() }
func (e *connectionEstablishedError) Unwrap() error { return e.cause }

// LinkSocksClient represents a SOCKS5 over WebSocket protocol client
type LinkSocksClient struct {
	Connected    chan struct{} // Channel that is closed when connection is established
	Disconnected chan struct{} // Channel that is closed when connection is lost
	IsConnected  bool          // Boolean flag indicating current connection status
	errors       chan error    // Channel for errors
	closed       bool          // Flag to track if client has been closed

	instanceID            uuid.UUID
	relay                 *Relay
	log                   zerolog.Logger
	token                 string
	actualToken           string // Token assigned by the server when connecting anonymously
	wsURL                 string
	reverse               bool
	socksHost             string
	socksPort             int
	socksUsername         string
	socksPassword         string
	socksWaitServer       bool
	socksReady            chan struct{}
	proxyHandshakeLimiter *proxyHandshakeLimiter
	noEnvProxy            bool
	echMode               string
	echConfig             []byte
	numPartners           int

	// protocolVersion selects the protocol generation this client speaks:
	// ProtocolVersionV2 (encrypted channels) or ProtocolVersionV1 (legacy
	// plaintext).
	protocolVersion byte

	// Direct signaling (experimental)
	directMode       DirectMode
	directDiscovery  DirectDiscovery
	stunServers      []string
	directOnlyAction DirectOnlyAction
	directHostCands  DirectHostCandidatesMode

	directHostCandsEnabled bool

	directUPnP        bool
	directUPnPLease   time.Duration
	directUPnPKeep    bool
	directUPnPExtPort int

	directProbeBackoffBase time.Duration
	stunTimeout            time.Duration
	directHandshakeTimeout time.Duration

	directStartOnce sync.Once
	directMu        sync.Mutex
	directNotifyCh  chan struct{}
	quicNotifyCh    chan struct{}

	directLocalSessionID     uuid.UUID
	directLocalCandidates    []DirectCandidate
	directLocalCandidatesSig string
	directLocalPublicKey     []byte
	directLocalKeyPair       *directKeyPair
	directProbeConn          *net.UDPConn
	directUDPReadMu          sync.Mutex
	directRemotePublicKey    []byte
	// directRemoteTokenID is the relay handle a connector announced with its
	// direct key; the provider resolves it to the connector-token key that
	// salts the direct plane for this peer.
	directRemoteTokenID string
	directLocalReady    bool

	directRemoteSessionID uuid.UUID
	directPeerGeneration  uint64
	// directPeerSelected pins this client to one peer; provider pools remain available through the relay.
	directPeerSelected          bool
	directRemoteCandidates      []DirectCandidate
	directRemoteProtocolVersion byte
	directRemoteCapabilities    uint32
	remoteProtocolVersion       byte
	// directPeerSealed records that the peer announced its signaling key and
	// expects the candidate/rendezvous exchange sealed.
	directPeerSealed     bool
	directSignalingKey   []byte
	directSignalingSess  uuid.UUID
	directDiscoveryLabel string
	// directHelloSent is the peer session this side last announced its key
	// to. Responding to every announcement would make two peers bounce
	// key announcements back and forth forever.
	directHelloSent uuid.UUID
	// directProbePeer is the observed UDP endpoint of the peer that responded
	// to the last successful direct probe. It is used to pick a single QUIC dial
	// target and avoid creating multiple concurrent QUIC connections that may
	// lead to each side selecting a different active connection.
	directProbePeer *net.UDPAddr

	directPairSessionID  uuid.UUID
	directPairSessionKey []byte
	directPairKeyReady   bool
	directPairSessionSet bool
	// directPairRemoteSessionID is the peer client session the pair was
	// formed with. The live remote-session field can move to another peer
	// while an established pair (and its QUIC plane) stays up, so anything
	// that must name the peer behind a transport — a channel bind, a resume
	// target — uses this instead.
	directPairRemoteSessionID uuid.UUID

	directPendingRendezvous   map[uuid.UUID]struct{}
	directProbing             bool
	directReady               bool
	directProbeBackoffSess    uuid.UUID
	directProbeFailCount      int
	directProbeNext           time.Time
	directProbeRetryArmed     bool
	directProbeLastFailSess   uuid.UUID
	directProbeLastFailAt     time.Time
	directProbeLastFailReason string

	directAwaitHostSess  uuid.UUID
	directAwaitHostUntil time.Time
	directAwaitHostArmed bool

	directUserLogSess   uuid.UUID
	directUserLogState  string
	directUserLogReason string

	directPeerLastStatus        string
	directPeerLastStatusSession uuid.UUID
	directPeerLastStatusAt      time.Time
	directPeerReady             bool
	directPeerStatusSession     uuid.UUID
	directDegradedUntil         time.Time
	directReadBackoff           time.Duration
	directRefuseSocks           bool

	directQUICStartOnce sync.Once
	directQUICMu        sync.Mutex
	directQUICManager   *DirectQUICManager
	directQUICPlane     *DirectQUICDataPlane
	directQUICReadyCh   chan struct{}
	// directQUICPeerSessionID is the peer client session of the current
	// direct QUIC plane. The live remote-session field can move to another
	// provider while this plane stays up, so bindings that must name the
	// machine behind the plane use this one.
	directQUICPeerSessionID uuid.UUID
	// Reserved for future fine-grained QUIC health tracking.
	directQUICBadUntil time.Time
	directQUICBadCount int

	websockets        []*WSConn // Multiple WebSocket connections
	currentIndex      int       // Current WebSocket index for round-robin
	socksListener     net.Listener
	reconnect         bool
	reconnectDelay    time.Duration
	retryAuthFailure  bool
	threads           int // Number of concurrent WebSocket connections
	connectorManageMu sync.Mutex
	connectorTokens   map[string]struct{}
	connectorSecrets  map[string]struct{}

	// Connector-token secret state. connectorTokenID is the relay-visible
	// handle derived from the secret; connectorPSK is the end-to-end key;
	// connectorKeys holds the keys of every secret this client registered,
	// which the provider side uses to verify incoming channel proofs.
	connectorTokenID string
	connectorPSK     []byte
	connectorKeysMu  sync.Mutex
	connectorKeys    map[string][]byte

	mu           sync.RWMutex // General mutex
	connectionMu sync.Mutex   // Dedicated mutex for connection status

	cancelFunc context.CancelFunc
	startOnce  sync.Once
	failure    runFailure

	batchLogger *batchLogger
}

func (c *LinkSocksClient) directIsUsable(now time.Time) bool {
	c.directMu.Lock()
	ready := c.directReady
	degraded := !c.directDegradedUntil.IsZero() && now.Before(c.directDegradedUntil)
	c.directMu.Unlock()
	return ready && !degraded
}

func (c *LinkSocksClient) directQUICIsActive() bool {
	c.directQUICMu.Lock()
	mgr := c.directQUICManager
	pl := c.directQUICPlane
	c.directQUICMu.Unlock()
	if mgr == nil || pl == nil {
		return false
	}
	return mgr.Active() != nil
}

// IsDirectQUICActive reports whether the direct QUIC dataplane currently has an active connection.
// Intended for tests and diagnostics.
func (c *LinkSocksClient) IsDirectQUICActive() bool {
	return c.directQUICIsActive()
}

// ForceCloseDirectQUIC closes and clears the current direct QUIC dataplane (if any).
// Intended for tests and controlled fault injection.
func (c *LinkSocksClient) ForceCloseDirectQUIC() {
	c.closeDirectQUIC(nil, false)
}

func (c *LinkSocksClient) forceCloseDirectQUICIfCurrent(expected *DirectQUICManager) bool {
	return c.closeDirectQUIC(expected, true)
}

func (c *LinkSocksClient) closeDirectQUIC(expected *DirectQUICManager, requireCurrent bool) bool {
	c.directQUICMu.Lock()
	if requireCurrent && c.directQUICManager != expected {
		c.directQUICMu.Unlock()
		return false
	}
	pl := c.directQUICPlane
	mgr := c.directQUICManager
	c.directQUICPlane = nil
	c.directQUICManager = nil
	c.directQUICPeerSessionID = uuid.Nil
	c.directQUICMu.Unlock()

	if pl != nil {
		_ = pl.Close()
	}
	if mgr != nil {
		_ = mgr.Close()
	}
	c.quicNotify()
	return true
}

// directQUICPeerSession returns the peer client session of the current direct
// QUIC plane — the machine that terminates the running connection — or Nil
// when no plane is active.
func (c *LinkSocksClient) directQUICPeerSession() uuid.UUID {
	c.directQUICMu.Lock()
	defer c.directQUICMu.Unlock()
	return c.directQUICPeerSessionID
}

func (c *LinkSocksClient) directMarkDegraded(now time.Time, d time.Duration, reason string) {
	if d <= 0 {
		d = 30 * time.Second
	}
	c.directMu.Lock()
	c.directDegradedUntil = now.Add(d)
	sid := c.directPairSessionID
	remoteSess := c.directRemoteSessionID
	c.directMu.Unlock()
	logSess := sid
	if remoteSess != uuid.Nil {
		logSess = remoteSess
	}
	if c.directUserLogShouldEmit(logSess, "degraded", reason) {
		e := c.log.Info().Str("session_id", sid.String()).Str("reason", reason).Dur("cooldown", d)
		if remoteSess != uuid.Nil {
			e = e.Str("remote_session_id", remoteSess.String())
		}
		if protocolMajor(c.protocolVersion) == protocolMajor(ProtocolVersionV2) {
			// V2 channels are sealed end to end; a broken direct path
			// re-establishes the same channel through a fresh sealed session
			// on the relay, so the connection survives instead of falling
			// back to plaintext.
			e.Msg("Direct connectivity degraded; established channels resume through a fresh sealed relay session")
		} else {
			e.Msg("Direct connectivity degraded; falling back to relay")
		}
	}
	_ = c.sendDirectMessage(DirectStatusMessage{SessionID: sid, Status: "degraded", Metrics: DirectMetrics{Reason: reason}})
}

func (c *LinkSocksClient) directMarkRecovered(now time.Time) {
	c.directMu.Lock()
	if c.directDegradedUntil.IsZero() {
		c.directMu.Unlock()
		return
	}
	// Reduce oscillation by keeping a short cooldown even after recovery.
	if now.Before(c.directDegradedUntil) {
		cooldown := now.Add(2 * time.Second)
		if cooldown.Before(c.directDegradedUntil) {
			c.directDegradedUntil = cooldown
		}
		c.directMu.Unlock()
		return
	}
	c.directDegradedUntil = time.Time{}
	sid := c.directPairSessionID
	c.directMu.Unlock()
	_ = c.sendDirectMessage(DirectStatusMessage{SessionID: sid, Status: "ready"})
}

// ForceDirectDegraded is intended for tests and controlled fault injection.
// It marks direct transport as degraded for the provided duration.
func (c *LinkSocksClient) ForceDirectDegraded(d time.Duration, reason string) {
	c.directMarkDegraded(time.Now(), d, reason)
}

// ForceDirectReset closes the direct QUIC dataplane and resets the peer state
// so the probe can re-trigger. Useful for testing the disconnect → recovery cycle.
func (c *LinkSocksClient) ForceDirectReset() {
	c.directResetPeerTransport()
	c.directNotify()
}

// ConnectedChan returns the current connection-ready signal channel.
// The returned channel may be replaced during reconnect/disconnect cycles.
func (c *LinkSocksClient) ConnectedChan() <-chan struct{} {
	c.connectionMu.Lock()
	ch := c.Connected
	c.connectionMu.Unlock()
	return ch
}

// DisconnectedChan returns the current disconnection signal channel.
// The returned channel may be replaced during reconnect/disconnect cycles.
func (c *LinkSocksClient) DisconnectedChan() <-chan struct{} {
	c.connectionMu.Lock()
	ch := c.Disconnected
	c.connectionMu.Unlock()
	return ch
}

// IsServerConnected reports whether at least one authenticated relay link is active.
func (c *LinkSocksClient) IsServerConnected() bool {
	c.connectionMu.Lock()
	defer c.connectionMu.Unlock()
	return c.IsConnected
}

// GetSocksPort reports the local proxy port, or -1 when no port is available.
func (c *LinkSocksClient) GetSocksPort() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.reverse || c.closed {
		return -1
	}
	if c.socksListener != nil {
		if addr, ok := c.socksListener.Addr().(*net.TCPAddr); ok {
			return addr.Port
		}
	}
	if c.socksPort > 0 {
		return c.socksPort
	}
	return -1
}

// GetServerToken returns the token assigned by the server after
// authentication, or an empty string if the server did not assign one.
func (c *LinkSocksClient) GetServerToken() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.actualToken
}

// GetRTT returns the most recent WebSocket round-trip time measured against
// the link server, or -1 if no pong has been received yet.
func (c *LinkSocksClient) GetRTT() time.Duration {
	ws := c.getNextWebSocket()
	if ws == nil {
		return -1
	}
	rtt := ws.RTT()
	if rtt <= 0 {
		return -1
	}
	return rtt
}

// DataPath reports which transport currently carries tunnel data: "direct"
// when the direct QUIC dataplane is active and usable, otherwise "relay".
func (c *LinkSocksClient) DataPath() string {
	now := time.Now()
	if c.directMode != DirectModeRelayOnly && c.directQUICIsActive() && c.directIsUsable(now) {
		return "direct"
	}
	return "relay"
}

// ChannelPath reports the transport currently selected for a logical channel.
// It returns an empty string when the channel is not known locally.
func (c *LinkSocksClient) ChannelPath(channelID uuid.UUID) string {
	return c.relay.logicalChannelPath(channelID)
}

// GetRemoteProtocolVersion returns the latest protocol version received from the peer.
func (c *LinkSocksClient) GetRemoteProtocolVersion() byte {
	c.directMu.Lock()
	version := c.remoteProtocolVersion
	c.directMu.Unlock()
	return version
}

// GetDirectRTT returns the smoothed RTT of the active direct QUIC dataplane,
// or -1 when no direct connection or RTT measurement is available.
func (c *LinkSocksClient) GetDirectRTT() time.Duration {
	c.directQUICMu.Lock()
	pl := c.directQUICPlane
	c.directQUICMu.Unlock()
	if pl == nil {
		return -1
	}
	rtt := pl.RTT()
	if rtt <= 0 {
		return -1
	}
	return rtt
}

// ClientOption represents configuration options for LinkSocksClient
type ClientOption struct {
	WSURL            string
	Reverse          bool
	SocksHost        string
	SocksPort        int
	SocksUsername    string
	SocksPassword    string
	SocksWaitServer  bool
	Reconnect        bool
	ReconnectDelay   time.Duration
	RetryAuthFailure bool
	Logger           zerolog.Logger
	BufferSize       int
	ChannelTimeout   time.Duration
	ConnectTimeout   time.Duration
	// TransportGrace is how long established channels survive a broken
	// WebSocket link before being torn down. Zero disables survival.
	TransportGrace    time.Duration
	Threads           int
	FastOpen          bool
	UpstreamProxy     string
	UpstreamUsername  string
	UpstreamPassword  string
	UpstreamProxyType ProxyType
	NoEnvProxy        bool // Ignore environment proxy settings
	// ECH enables Encrypted Client Hello for relay connections when the relay
	// host publishes an ECH config (ECHAuto, the default) or disables it
	// (ECHOff).
	ECH string
	// ECHConfig pins the ECH config list, replacing DNS discovery.
	ECHConfig []byte

	// Direct connection options (default auto with STUN discovery)
	DirectMode       DirectMode
	DirectDiscovery  DirectDiscovery
	StunServers      []string
	DirectOnlyAction DirectOnlyAction
	DirectHostCands  DirectHostCandidatesMode

	DirectUPnP        bool
	DirectUPnPLease   time.Duration
	DirectUPnPKeep    bool
	DirectUPnPExtPort int

	// DirectProbeBackoffBase is the starting delay for direct-connection
	// probe retries after a failed probe; doubles per consecutive failure.
	DirectProbeBackoffBase time.Duration
	// StunTimeout bounds a single STUN discovery round.
	StunTimeout time.Duration
	// DirectQUICHandshakeTimeout bounds a quic-go handshake attempt.
	// Zero uses the default (2s).
	DirectQUICHandshakeTimeout time.Duration
	// ChannelCleanupDelay is how long a channel teardown waits before it
	// cancels the local TCP/UDP forward after the channel is disconnected.
	// Zero uses the relay default (5s).
	ChannelCleanupDelay time.Duration

	// EntryAccessControl restricts which destinations this client's local
	// SOCKS5/HTTP proxy may request. Nil means no restriction.
	EntryAccessControl *AccessControl

	// DialAccessControl restricts which destinations this client may connect
	// to when it acts as the network provider (performs the actual dial).
	// Nil means no restriction.
	DialAccessControl *AccessControl

	// ProtocolVersion selects the protocol generation this client speaks.
	// Zero means ProtocolVersionV2 (end-to-end encrypted channels). Set
	// ProtocolVersionV1 only to talk to relays that have not been upgraded;
	// V2 never falls back to V1 on its own.
	ProtocolVersion byte

	// ConnectorTokenSecret marks the client's connector token as a shared
	// secret. The client then authenticates with a derived handle (the relay
	// never learns the secret) and requires sealed channels to prove the
	// same secret before any destination or payload is sent.
	ConnectorTokenSecret string
}

// DefaultClientOption returns default client options
func DefaultClientOption() *ClientOption {
	return &ClientOption{
		WSURL:            "ws://localhost:8765",
		Reverse:          false,
		SocksHost:        "127.0.0.1",
		SocksPort:        9870,
		SocksWaitServer:  true,
		Reconnect:        false,
		ReconnectDelay:   1 * time.Second,
		RetryAuthFailure: false,
		Logger:           zerolog.New(os.Stdout).With().Timestamp().Logger(),
		BufferSize:       DefaultBufferSize,
		ChannelTimeout:   DefaultChannelTimeout,
		ConnectTimeout:   DefaultConnectTimeout,
		TransportGrace:   DefaultTransportGrace,
		Threads:          1,
		FastOpen:         false,
		UpstreamProxy:    "",
		UpstreamUsername: "",
		UpstreamPassword: "",
		NoEnvProxy:       false,

		DirectMode:       DirectModeAuto,
		DirectDiscovery:  DirectDiscoverySTUN,
		StunServers:      nil,
		DirectOnlyAction: DirectOnlyActionExit,
		DirectHostCands:  DirectHostCandidatesAuto,

		DirectUPnP:        false,
		DirectUPnPLease:   30 * time.Minute,
		DirectUPnPKeep:    false,
		DirectUPnPExtPort: 0,

		DirectProbeBackoffBase: directProbeBackoffBase,
		StunTimeout:            stunDiscoverTimeout,
	}
}

// WithWSURL sets the WebSocket server URL
func (o *ClientOption) WithWSURL(url string) *ClientOption {
	o.WSURL = url
	return o
}

func directBuildPublicIPv6Candidates(conn *net.UDPConn) []DirectCandidate {
	if conn == nil {
		return nil
	}
	la, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok || la == nil || la.Port <= 0 {
		return nil
	}
	// Only advertise IPv6 candidates when the underlying socket is IPv6-capable.
	if la.IP != nil {
		if ip4 := la.IP.To4(); ip4 != nil {
			return nil
		}
	}

	port := la.Port
	seen := make(map[string]struct{})
	out := make([]DirectCandidate, 0, 4)

	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		default:
			continue
		}
		if ip == nil {
			continue
		}
		if ip.To4() != nil {
			continue
		}
		if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
			continue
		}
		if !ip.IsGlobalUnicast() {
			continue
		}
		// Exclude unique-local / private address ranges.
		if ip.IsPrivate() {
			continue
		}

		s := ip.String()
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, DirectCandidate{Addr: s, Port: port, Kind: "srflx"})
	}
	return out
}

// WithReverse sets the reverse proxy mode
func (o *ClientOption) WithReverse(reverse bool) *ClientOption {
	o.Reverse = reverse
	return o
}

// WithSocksHost sets the SOCKS5 server host
func (o *ClientOption) WithSocksHost(host string) *ClientOption {
	o.SocksHost = host
	return o
}

// WithSocksPort sets the SOCKS5 server port
func (o *ClientOption) WithSocksPort(port int) *ClientOption {
	o.SocksPort = port
	return o
}

// WithSocksUsername sets the SOCKS5 authentication username
func (o *ClientOption) WithSocksUsername(username string) *ClientOption {
	o.SocksUsername = username
	return o
}

// WithSocksPassword sets the SOCKS5 authentication password
func (o *ClientOption) WithSocksPassword(password string) *ClientOption {
	o.SocksPassword = password
	return o
}

// WithSocksWaitServer sets whether to wait for server connection before starting SOCKS server
func (o *ClientOption) WithSocksWaitServer(wait bool) *ClientOption {
	o.SocksWaitServer = wait
	return o
}

// WithReconnect sets the reconnect behavior
func (o *ClientOption) WithReconnect(reconnect bool) *ClientOption {
	o.Reconnect = reconnect
	return o
}

// WithReconnectDelay sets the reconnect delay duration
func (o *ClientOption) WithReconnectDelay(delay time.Duration) *ClientOption {
	o.ReconnectDelay = delay
	return o
}

// WithRetryAuthFailure sets whether to retry on authentication failure
func (o *ClientOption) WithRetryAuthFailure(retry bool) *ClientOption {
	o.RetryAuthFailure = retry
	return o
}

// WithConnectorTokenSecret makes the client treat its connector token as a
// shared secret between the provider and this connector. The relay receives
// only a derived handle, and sealed channels authenticate the peer against a
// key derived from the same secret before the destination is sent.
func (o *ClientOption) WithConnectorTokenSecret(secret string) *ClientOption {
	o.ConnectorTokenSecret = secret
	return o
}

// WithLogger sets the logger instance
func (o *ClientOption) WithLogger(logger zerolog.Logger) *ClientOption {
	o.Logger = logger
	return o
}

// WithBufferSize sets the buffer size for data transfer
func (o *ClientOption) WithBufferSize(size int) *ClientOption {
	o.BufferSize = size
	return o
}

// WithChannelTimeout sets the channel timeout duration
func (o *ClientOption) WithChannelTimeout(timeout time.Duration) *ClientOption {
	o.ChannelTimeout = timeout
	return o
}

// WithConnectTimeout sets the connect timeout duration
func (o *ClientOption) WithConnectTimeout(timeout time.Duration) *ClientOption {
	o.ConnectTimeout = timeout
	return o
}

// WithTransportGrace sets how long established channels survive a broken
// WebSocket link before being torn down. Zero disables survival.
func (o *ClientOption) WithTransportGrace(grace time.Duration) *ClientOption {
	o.TransportGrace = grace
	return o
}

// WithThreads sets the number of concurrent WebSocket connections
func (o *ClientOption) WithThreads(threads int) *ClientOption {
	o.Threads = threads
	return o
}

// WithFastOpen controls whether to wait for connect success response
func (o *ClientOption) WithFastOpen(fastOpen bool) *ClientOption {
	o.FastOpen = fastOpen
	return o
}

// WithUpstreamProxy sets the upstream proxy address
func (o *ClientOption) WithUpstreamProxy(proxy string) *ClientOption {
	o.UpstreamProxy = proxy
	return o
}

// WithUpstreamProxyType sets the upstream proxy type (socks5 or http)
func (o *ClientOption) WithUpstreamProxyType(proxyType ProxyType) *ClientOption {
	o.UpstreamProxyType = proxyType
	return o
}

// WithUpstreamAuth sets the upstream proxy authentication
func (o *ClientOption) WithUpstreamAuth(username, password string) *ClientOption {
	o.UpstreamUsername = username
	o.UpstreamPassword = password
	return o
}

// WithEntryAccessControl sets destination restrictions applied at this
// client's local SOCKS5/HTTP proxy entry.
func (o *ClientOption) WithEntryAccessControl(ac *AccessControl) *ClientOption {
	o.EntryAccessControl = ac
	return o
}

// WithDialAccessControl sets destination restrictions applied when this client
// performs the actual connection as the network provider.
func (o *ClientOption) WithDialAccessControl(ac *AccessControl) *ClientOption {
	o.DialAccessControl = ac
	return o
}

// WithProtocolVersion selects the protocol generation this client speaks.
// ProtocolVersionV2 (the default) requires upgraded relays and peers; it never
// falls back to plaintext V1 by itself.
func (o *ClientOption) WithProtocolVersion(version byte) *ClientOption {
	o.ProtocolVersion = version
	return o
}

// WithNoEnvProxy sets whether to ignore environment proxy settings
func (o *ClientOption) WithNoEnvProxy(noEnvProxy bool) *ClientOption {
	o.NoEnvProxy = noEnvProxy
	return o
}

// WithECH sets the ECH mode for relay connections (auto or off).
func (o *ClientOption) WithECH(mode string) *ClientOption {
	o.ECH = mode
	return o
}

// WithECHConfig pins the ECH config list for relay connections, replacing DNS
// discovery.
func (o *ClientOption) WithECHConfig(list []byte) *ClientOption {
	o.ECHConfig = list
	return o
}

func (o *ClientOption) WithDirectMode(mode DirectMode) *ClientOption {
	o.DirectMode = mode
	return o
}

func (o *ClientOption) WithDirectDiscovery(discovery DirectDiscovery) *ClientOption {
	o.DirectDiscovery = discovery
	return o
}

func (o *ClientOption) WithStunServers(servers []string) *ClientOption {
	o.StunServers = servers
	return o
}

func (o *ClientOption) WithDirectOnlyAction(action DirectOnlyAction) *ClientOption {
	o.DirectOnlyAction = action
	return o
}

func (o *ClientOption) WithDirectHostCandidatesMode(mode DirectHostCandidatesMode) *ClientOption {
	o.DirectHostCands = mode
	return o
}

func (o *ClientOption) WithDirectUPnP(enable bool) *ClientOption {
	o.DirectUPnP = enable
	return o
}

func (o *ClientOption) WithDirectUPnPLease(lease time.Duration) *ClientOption {
	o.DirectUPnPLease = lease
	return o
}

func (o *ClientOption) WithDirectUPnPKeep(keep bool) *ClientOption {
	o.DirectUPnPKeep = keep
	return o
}

func (o *ClientOption) WithDirectUPnPExtPort(port int) *ClientOption {
	o.DirectUPnPExtPort = port
	return o
}

// WithDirectProbeBackoffBase sets the starting delay for direct-connection
// probe retries after a failed probe.
func (o *ClientOption) WithDirectProbeBackoffBase(base time.Duration) *ClientOption {
	o.DirectProbeBackoffBase = base
	return o
}

// WithStunTimeout sets the per-round STUN discovery timeout.
func (o *ClientOption) WithStunTimeout(timeout time.Duration) *ClientOption {
	o.StunTimeout = timeout
	return o
}

// WithChannelCleanupDelay sets how long a channel teardown waits before it
// cancels the local TCP/UDP forward.
func (o *ClientOption) WithChannelCleanupDelay(delay time.Duration) *ClientOption {
	o.ChannelCleanupDelay = delay
	return o
}

// WithDirectQUICHandshakeTimeout sets the quic-go handshake idle timeout for
// the direct dataplane.
func (o *ClientOption) WithDirectQUICHandshakeTimeout(timeout time.Duration) *ClientOption {
	o.DirectQUICHandshakeTimeout = timeout
	return o
}

// NewLinkSocksClient creates a new LinkSocksClient instance
func NewLinkSocksClient(token string, opt *ClientOption) *LinkSocksClient {
	if opt == nil {
		opt = DefaultClientOption()
	}

	// Validate and adjust threads parameter before using it
	numCPU := runtime.NumCPU()
	maxThreads := numCPU * 100

	if opt.Threads < 0 {
		// If negative, use all CPU cores
		opt.Threads = numCPU
		opt.Logger.Info().Int("threads", opt.Threads).Int("cpu_cores", numCPU).Msg("Negative threads value detected, using all CPU cores")
	} else if opt.Threads == 0 {
		// If zero, use default value of 1
		opt.Threads = 1
		opt.Logger.Info().Int("threads", opt.Threads).Msg("Zero threads value detected, using default value")
	} else if opt.Threads > maxThreads {
		// If greater than 100x CPU cores, limit to 100x CPU cores
		opt.Threads = maxThreads
		opt.Logger.Info().Int("threads", opt.Threads).Int("cpu_cores", numCPU).Msg("Large threads value detected, limiting to 100x CPU cores")
	}

	// Convert URL with token
	opt.WSURL = convertWSPath(opt.WSURL)

	// Use "anonymous" token if not provided
	if token == "" {
		token = "anonymous"
	}

	disconnected := make(chan struct{})
	close(disconnected)

	relayOpt := NewDefaultRelayOption().
		WithBufferSize(opt.BufferSize).
		WithChannelTimeout(opt.ChannelTimeout).
		WithConnectTimeout(opt.ConnectTimeout).
		WithTransportGrace(opt.TransportGrace).
		WithFastOpen(opt.FastOpen).
		WithUpstreamProxy(opt.UpstreamProxy).
		WithUpstreamAuth(opt.UpstreamUsername, opt.UpstreamPassword).
		WithUpstreamProxyType(opt.UpstreamProxyType).
		WithEntryAccessControl(opt.EntryAccessControl).
		WithDialAccessControl(opt.DialAccessControl)
	if opt.ChannelCleanupDelay > 0 {
		relayOpt.WithChannelCleanupDelay(opt.ChannelCleanupDelay)
	}

	client := &LinkSocksClient{
		instanceID:       uuid.New(),
		relay:            NewRelay(opt.Logger, relayOpt),
		log:              opt.Logger,
		token:            token,
		wsURL:            opt.WSURL,
		reverse:          opt.Reverse,
		socksHost:        opt.SocksHost,
		socksPort:        opt.SocksPort,
		socksUsername:    opt.SocksUsername,
		socksPassword:    opt.SocksPassword,
		socksWaitServer:  opt.SocksWaitServer,
		reconnect:        opt.Reconnect,
		reconnectDelay:   opt.ReconnectDelay,
		retryAuthFailure: opt.RetryAuthFailure,
		errors:           make(chan error, 16),
		failure:          newRunFailure(),
		Connected:        make(chan struct{}),
		Disconnected:     disconnected,
		IsConnected:      false,
		numPartners:      0,
		threads:          opt.Threads,
		websockets:       make([]*WSConn, opt.Threads),
		socksReady:       make(chan struct{}), connectorTokens: make(map[string]struct{}),
		connectorSecrets:        make(map[string]struct{}),
		connectorKeys:           make(map[string][]byte),
		noEnvProxy:              opt.NoEnvProxy,
		echMode:                 opt.ECH,
		echConfig:               opt.ECHConfig,
		protocolVersion:         clientProtocolVersion(opt),
		directMode:              clientDirectMode(opt),
		directDiscovery:         opt.DirectDiscovery,
		stunServers:             opt.StunServers,
		directOnlyAction:        opt.DirectOnlyAction,
		directHostCands:         opt.DirectHostCands,
		directUPnP:              opt.DirectUPnP,
		directUPnPLease:         opt.DirectUPnPLease,
		directUPnPKeep:          opt.DirectUPnPKeep,
		directUPnPExtPort:       opt.DirectUPnPExtPort,
		directProbeBackoffBase:  opt.DirectProbeBackoffBase,
		stunTimeout:             opt.StunTimeout,
		directHandshakeTimeout:  opt.DirectQUICHandshakeTimeout,
		directNotifyCh:          make(chan struct{}, 1),
		quicNotifyCh:            make(chan struct{}, 1),
		directLocalSessionID:    uuid.New(),
		directPendingRendezvous: make(map[uuid.UUID]struct{}),
		directQUICReadyCh:       make(chan struct{}),
	}

	// A connector token with secret semantics replaces the relay-facing
	// token with its derived handle: the secret itself never crosses the
	// wire to the relay.
	if opt.ConnectorTokenSecret != "" {
		client.connectorTokenID = deriveConnectorTokenID(opt.ConnectorTokenSecret)
		client.connectorPSK = deriveConnectorPSK(opt.ConnectorTokenSecret)
		if client.connectorTokenID != "" {
			client.token = client.connectorTokenID
		}
	}

	// Protocol V2 clients own the end-to-end encryption hub for relay
	// channels; legacy clients leave the relay in plaintext mode.
	if protocolMajor(client.protocolVersion) == protocolMajor(ProtocolVersionV2) {
		client.relay.secure = newClientSecureHub(client)
	}

	return client
}

// clientProtocolVersion resolves the protocol generation from options, with
// zero meaning the current generation.
func clientProtocolVersion(opt *ClientOption) byte {
	if opt.ProtocolVersion == 0 {
		return ProtocolVersionV2
	}
	return opt.ProtocolVersion
}

// clientDirectMode resolves the direct-mode option. Direct mode is available on
// every protocol generation: on V2 the relay still routes the signaling, but
// the candidate exchange travels sealed (see direct_signaling.go), so direct
// mode never hands peer addresses to the relay in plaintext.
func clientDirectMode(opt *ClientOption) DirectMode {
	return opt.DirectMode
}

func minUUID(a, b uuid.UUID) uuid.UUID {
	for i := 0; i < len(a); i++ {
		if a[i] < b[i] {
			return a
		}
		if a[i] > b[i] {
			return b
		}
	}
	return a
}

func (c *LinkSocksClient) directNotify() {
	select {
	case c.directNotifyCh <- struct{}{}:
	default:
	}
}

// quicNotify wakes the direct QUIC agent up from its idle tick, e.g. right
// after a forced close so the next connection attempt starts immediately.
func (c *LinkSocksClient) quicNotify() {
	select {
	case c.quicNotifyCh <- struct{}{}:
	default:
	}
}

func (c *LinkSocksClient) releaseDirectUDPReader() {
	c.directUDPReadMu.Unlock()
	c.directNotify()
	c.quicNotify()
}

func (c *LinkSocksClient) startDirectAgent(ctx context.Context) {
	if c.directMode == DirectModeRelayOnly {
		return
	}
	c.directStartOnce.Do(func() {
		go c.directAgent(ctx)
	})
}

func (c *LinkSocksClient) startDirectQUICAgent(ctx context.Context) {
	if c.directMode == DirectModeRelayOnly {
		return
	}
	c.directQUICStartOnce.Do(func() {
		go c.directQUICAgent(ctx)
	})
}

func (c *LinkSocksClient) directQUICAgent(ctx context.Context) {
	const (
		quicBackoffMax    = 10 * time.Minute
		quicBackoffFactor = 1.5
	)
	quicBackoff := c.reconnectDelay
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		c.directMu.Lock()
		ready := c.directReady
		generation := c.directPeerGeneration
		probing := c.directProbing
		remoteProtocolVersion := c.directRemoteProtocolVersion
		remoteCapabilities := c.directRemoteCapabilities
		pairSet := c.directPairSessionSet
		pairSession := c.directPairSessionID
		pairRemoteSession := c.directPairRemoteSessionID
		localSession := c.directLocalSessionID
		pairKeyReady := c.directPairKeyReady
		pairKey := append([]byte(nil), c.directPairSessionKey...)
		rcands := append([]DirectCandidate(nil), c.directRemoteCandidates...)
		probePeer := c.directProbePeer
		peerReady := c.directPeerReady && c.directPeerStatusSession == pairSession
		c.directMu.Unlock()

		c.directQUICMu.Lock()
		plane := c.directQUICPlane
		mgr := c.directQUICManager
		c.directQUICMu.Unlock()

		if mgr != nil && mgr.Active() == nil {
			if !c.forceCloseDirectQUICIfCurrent(mgr) {
				continue
			}
			plane = nil
			mgr = nil
		}
		if plane != nil && mgr != nil && mgr.Active() != nil {
			// Keep using an established direct path even if a peer temporarily reports degraded.
			// A ForceClose (or auto-cleanup) that already replaced the manager must
			// not idle on the stale connection: fall through and reconnect now.
			c.directQUICMu.Lock()
			current := c.directQUICManager
			c.directQUICMu.Unlock()
			if current != mgr {
				mgr = nil
				plane = nil
				continue
			}
			c.directMarkRecovered(time.Now())
			select {
			case <-ctx.Done():
				return
			case <-c.quicNotifyCh:
			case <-time.After(2 * time.Second):
			}
			continue
		}

		// The degraded flag must not gate reconnection attempts: a peer-reported
		// degraded status carries a 30s cooldown that is refreshed on every
		// failed connect, which would permanently stall this side while the
		// peer waits for us to listen. Backoff below is the real anti-flap.
		if !pairSet || !pairKeyReady || pairSession == uuid.Nil || len(pairKey) == 0 {
			if !waitContext(ctx, quicBackoff) {
				return
			}
			quicBackoff = expBackoff(quicBackoff, quicBackoffFactor, quicBackoffMax)
			continue
		}
		// Start QUIC once either side indicates direct is possible.
		if !ready && !peerReady {
			if !waitContext(ctx, quicBackoff) {
				return
			}
			quicBackoff = expBackoff(quicBackoff, quicBackoffFactor, quicBackoffMax)
			continue
		}
		// Both sides need at least one dial target for bidirectional traversal.
		if probePeer == nil && len(rcands) == 0 {
			if !waitContext(ctx, quicBackoff) {
				return
			}
			quicBackoff = expBackoff(quicBackoff, quicBackoffFactor, quicBackoffMax)
			continue
		}

		// Reuse the same UDP socket used for probing/candidate advertisement so
		// peers can dial the correct port.
		c.directMu.Lock()
		udpConn := c.directProbeConn
		c.directMu.Unlock()
		if udpConn == nil {
			if !waitContext(ctx, quicBackoff) {
				return
			}
			quicBackoff = expBackoff(quicBackoff, quicBackoffFactor, quicBackoffMax)
			continue
		}

		if probing || !c.directUDPReadMu.TryLock() {
			if !waitContext(ctx, 50*time.Millisecond) {
				return
			}
			continue
		}
		c.directMu.Lock()
		stale := c.directPeerGeneration != generation || c.directProbing
		c.directMu.Unlock()
		if stale {
			c.releaseDirectUDPReader()
			continue
		}
		mgr, err := NewDirectQUICManagerWithHandshakeTimeout(udpConn, pairSession, pairKey, c.log, c.directHandshakeTimeout)
		if err != nil {
			c.releaseDirectUDPReader()
			c.directMarkDegraded(time.Now(), quicBackoff, fmt.Sprintf("quic manager init: %v", err))
			c.log.Debug().Err(err).Dur("backoff", quicBackoff).Msg("Direct QUIC manager init failed")
			if !waitContext(ctx, quicBackoff) {
				return
			}
			quicBackoff = expBackoff(quicBackoff, quicBackoffFactor, quicBackoffMax)
			continue
		}

		mgr.releasePacketReader = c.releaseDirectUDPReader

		// Both sides dial simultaneously for bidirectional NAT traversal.
		// preferAccept ensures both peers agree on the same QUIC connection:
		// the peer with the smaller session id prefers the dialed (client) side,
		// the peer with the larger session id prefers the accepted (server) side.
		preferAccept := localSession != pairSession
		dialCandidates := directSelectQUICDialCandidates(localSession, pairSession, probePeer, rcands)
		connectCtx, cancelConnect := context.WithTimeout(ctx, 12*time.Second)
		conn, err := mgr.Connect(connectCtx, dialCandidates, preferAccept)
		cancelConnect()
		c.directMu.Lock()
		stale = c.directPeerGeneration != generation || ctx.Err() != nil
		c.directMu.Unlock()
		if stale {
			_ = mgr.Close()
			quicBackoff = c.reconnectDelay
			continue
		}
		if err != nil {
			_ = mgr.Close()
			c.directMarkDegraded(time.Now(), quicBackoff, fmt.Sprintf("quic connect: %v", err))
			c.log.Debug().Err(err).Dur("backoff", quicBackoff).Msg("Direct QUIC connect failed")
			if !waitContext(ctx, quicBackoff) {
				return
			}
			quicBackoff = expBackoff(quicBackoff, quicBackoffFactor, quicBackoffMax)
			continue
		}

		plane, err = NewDirectQUICDataPlane(conn, c.log)
		if err != nil {
			_ = mgr.Close()
			c.directMarkDegraded(time.Now(), quicBackoff, fmt.Sprintf("quic dataplane init: %v", err))
			c.log.Debug().Err(err).Dur("backoff", quicBackoff).Msg("Direct QUIC dataplane init failed")
			if !waitContext(ctx, quicBackoff) {
				return
			}
			quicBackoff = expBackoff(quicBackoff, quicBackoffFactor, quicBackoffMax)
			continue
		}

		if ctx.Err() != nil {
			_ = plane.Close()
			_ = mgr.Close()
			return
		}

		// Start accept loop to handle inbound QUIC streams.
		// This must run on both sides, because either peer can initiate streams.
		_ = plane.Serve(ctx, func(streamCtx context.Context, ch *directQUICChannel, req ConnectMessage) error {
			w := newDirectQUICBoundWriter(c, plane, ch, "direct-quic")
			// The bind must name the peer behind the running plane, not the
			// live remote-session field (see directQUICPeerSession).
			peerSessionID := pairRemoteSession
			// Latch the sealed-resume contract for the writer's lifetime, so
			// a transiently zero version can never let this channel slip onto
			// the plaintext relay writer.
			w.latchSealedResume(remoteProtocolVersion)
			w.latchPlaintextMigration(remoteProtocolVersion)
			w.latchPeerCapabilities(remoteCapabilities)
			if req.Resume {

				if channel, ok := c.relay.logicalChannel(req.ChannelID); ok {
					if err := channel.resumeDirect(w); err != nil {
						return err
					}
					go c.directQUICChannelReadLoop(streamCtx, ch)
					return nil
				}
				return fmt.Errorf("resume requested for unknown channel %s", req.ChannelID)
			}

			channel, created := c.relay.registerLogicalChannelIfAbsent(req.ChannelID, req.Protocol, w, newClientRelayWriter(c), channelPathDirect)
			if !created {
				response := ConnectResponseMessage{Success: false, Error: "channel already exists", ChannelID: req.ChannelID}
				if err := ch.WriteMessage(response); err != nil {
					return err
				}
				return fmt.Errorf("direct channel %s already exists", req.ChannelID)
			}
			channel.setRequest(req)
			channel.enableMigration(w.usesMigration(req.Protocol))
			// Report this channel's direct binding to the relay. The relay
			// cannot see the direct stream, and a later sealed resume must be
			// routed to this machine, which holds the dialed connection.
			// The send is best-effort: losing it only degrades resume routing.
			go func() {
				bind := ChannelBindMessage{ChannelID: req.ChannelID, Protocol: req.Protocol, PeerSessionID: peerSessionID}
				if err := newClientRelayWriter(c).WriteMessage(bind); err != nil {
					c.log.Debug().Err(err).Str("channel_id", req.ChannelID.String()).
						Msg("Failed to report direct channel binding to the relay")
				}
			}()
			go c.directQUICChannelReadLoop(streamCtx, ch)
			go func() {
				if err := c.relay.HandleNetworkConnection(ctx, w, req); err != nil && !errors.Is(err, context.Canceled) {
					c.log.Debug().Err(err).Msg("Error handling direct QUIC network connection")
				}
			}()
			return nil
		})

		quicBackoff = c.reconnectDelay
		c.directMu.Lock()
		generationChanged := c.directPeerGeneration != generation
		cancelled := ctx.Err() != nil
		if generationChanged || cancelled {
			c.directMu.Unlock()
			_ = plane.Close()
			_ = mgr.Close()
			if cancelled {
				return
			}
			continue
		}
		c.directQUICMu.Lock()
		if ctx.Err() != nil {
			c.directQUICMu.Unlock()
			c.directMu.Unlock()
			_ = plane.Close()
			_ = mgr.Close()
			return
		}
		c.directReadBackoff = 0
		c.directReady = true
		c.directQUICManager = mgr
		c.directQUICPlane = plane
		c.directQUICPeerSessionID = pairRemoteSession
		readyCh := c.directQUICReadyCh
		c.directQUICMu.Unlock()
		c.directMu.Unlock()

		// Auto-cleanup when the QUIC connection is closed, so a future reconnect
		// doesn't reuse a Transport that is still registered in quic-go's global
		// conn multiplexer.
		go func(expected *DirectQUICManager) {
			select {
			case <-ctx.Done():
				return
			case <-conn.Context().Done():
			}

			c.forceCloseDirectQUICIfCurrent(expected)
		}(mgr)

		select {
		case <-readyCh:
		default:
			close(readyCh)
		}

		peerAddr := ""
		if conn != nil && conn.RemoteAddr() != nil {
			peerAddr = conn.RemoteAddr().String()
		}
		role := "listener"
		if !preferAccept {
			role = "dialer"
		}
		remoteSess := pairRemoteSession
		logSess := pairSession
		if remoteSess != uuid.Nil {
			logSess = remoteSess
		}
		if c.directUserLogShouldEmit(logSess, "ready", "") {
			e := c.log.Info().Str("session_id", pairSession.String()).Str("transport", "direct-quic").Str("role", role)
			if remoteSess != uuid.Nil {
				e = e.Str("remote_session_id", remoteSess.String())
			}
			if peerAddr != "" {
				e = e.Str("peer_addr", peerAddr)
			}
			e.Msg("Direct connectivity ready")
		} else {
			c.log.Debug().Msg("Direct QUIC dataplane ready")
		}
		c.directMarkRecovered(time.Now())
		if protocolSupportsMigration(remoteProtocolVersion) {
			c.resumeLogicalChannels(ctx, plane)
		}
	}
}

func (c *LinkSocksClient) resumeRelayChannels(ws MessageWriter) {
	if ws == nil {
		return
	}
	c.relay.logicalChannels.Range(func(_, value interface{}) bool {
		channel, ok := value.(*logicalChannel)
		if !ok || !channel.canResume() || channel.Path() == string(channelPathDirect) {
			return true
		}
		if c.relay.secure != nil && c.relay.secure.has(channel.id) {
			// V2 channels rebind with a plaintext ChannelOpen resume; the
			// Noise session itself survives the link swap.
			open := ChannelOpenMessage{ChannelID: channel.id, Resume: true}
			c.relay.logMessage(open, "send", ws.Label())
			if err := ws.WriteMessage(open); err != nil {
				c.log.Debug().Err(err).Str("channel_id", channel.id.String()).Msg("Secure channel resume on reconnect failed")
				return true
			}
			if err := channel.resumeWithWriter(channel.currentWriter(), channelPathRelay); err != nil {
				c.log.Debug().Err(err).Str("channel_id", channel.id.String()).Msg("Secure channel pending data replay failed")
			}
			return true
		}
		request := channel.requestMessage()
		request.Resume = true
		c.relay.logMessage(request, "send", ws.Label())
		if err := ws.WriteMessage(request); err != nil {
			c.log.Debug().Err(err).Str("channel_id", request.ChannelID.String()).Msg("Relay channel resume on reconnect failed")
			return true
		}
		if err := channel.resumeWithWriter(channel.currentWriter(), channelPathRelay); err != nil {
			c.log.Debug().Err(err).Str("channel_id", request.ChannelID.String()).Msg("Relay channel pending data replay failed")
		}
		return true
	})
}

func (c *LinkSocksClient) resumeLogicalChannels(ctx context.Context, plane *DirectQUICDataPlane) {
	if plane == nil {
		return
	}
	c.relay.logicalChannels.Range(func(_, value interface{}) bool {
		channel, ok := value.(*logicalChannel)
		if !ok || !channel.canResume() || channel.Path() == string(channelPathDirect) {
			return true
		}
		request := channel.requestMessage()
		request.Resume = true
		channel.enableMigration(true)
		writer := newDirectQUICDialWriter(ctx, c, plane, "direct-quic")
		if err := writer.WriteMessage(request); err != nil {
			c.log.Debug().Err(err).Str("channel_id", request.ChannelID.String()).Msg("Direct channel resume failed")
			return true
		}
		if err := channel.resumeWithWriter(writer, channelPathDirect); err != nil {
			c.log.Debug().Err(err).Str("channel_id", request.ChannelID.String()).Msg("Direct channel pending data replay failed")
		}
		writer.startReadLoop()
		return true
	})
}

func directSelectQUICDialCandidates(localSession uuid.UUID, pairSession uuid.UUID, probePeer *net.UDPAddr, rcands []DirectCandidate) []DirectCandidate {
	// Both sides always dial to handle asymmetric NAT traversal.
	if probePeer != nil && probePeer.IP != nil && probePeer.Port > 0 {
		return []DirectCandidate{{Addr: probePeer.IP.String(), Port: probePeer.Port, Kind: "probe"}}
	}
	return rcands
}

// directPeerPSKLocked resolves the connector-token key that salts the direct
// plane for the current peer. The connector uses its own secret; the provider
// resolves the handle the connector announced. An empty result keeps the
// legacy, unsalted derivation. Callers hold directMu.
func (c *LinkSocksClient) directPeerPSKLocked() []byte {
	if !c.reverse {
		return c.connectorPSK
	}
	if c.directRemoteTokenID == "" {
		return nil
	}
	return c.connectorAuthKey(c.directRemoteTokenID)
}

// directSignalingMaterial returns the AEAD key and session identifiers needed
// to seal or open signaling with the current peer. It reports false until both
// sides have announced their X25519 keys and session ids.
func (c *LinkSocksClient) directSignalingMaterial() (key []byte, pairSession, localSession, remoteSession uuid.UUID, ok bool) {
	c.directMu.Lock()
	defer c.directMu.Unlock()

	localSession = c.directLocalSessionID
	remoteSession = c.directRemoteSessionID
	if c.directLocalKeyPair == nil || len(c.directRemotePublicKey) != 32 || localSession == uuid.Nil || remoteSession == uuid.Nil {
		return nil, uuid.Nil, localSession, remoteSession, false
	}
	psk := c.directPeerPSKLocked()
	pairSession = minUUID(localSession, remoteSession)
	if len(c.directSignalingKey) == directSignalingKeyLen && c.directSignalingSess == pairSession {
		return c.directSignalingKey, pairSession, localSession, remoteSession, true
	}
	derived, err := deriveDirectSignalingKey(pairSession, c.directLocalKeyPair.priv, c.directRemotePublicKey, psk)
	if err != nil {
		return nil, pairSession, localSession, remoteSession, false
	}
	c.directSignalingKey = derived
	c.directSignalingSess = pairSession
	return derived, pairSession, localSession, remoteSession, true
}

// sendDirectHello announces this side's session id and X25519 key. It carries
// no addresses, so a V2 peer can route it without learning how to reach us; it
// is the bootstrap for the sealed exchange.
func (c *LinkSocksClient) sendDirectHello(peerSession uuid.UUID) {
	c.directMu.Lock()
	if peerSession != uuid.Nil && c.directHelloSent == peerSession {
		c.directMu.Unlock()
		return
	}
	if peerSession != uuid.Nil {
		c.directHelloSent = peerSession
	}
	msg := DirectCapabilitiesMessage{
		SessionID:       c.directLocalSessionID,
		PublicKey:       append([]byte(nil), c.directLocalPublicKey...),
		ProtocolVersion: c.protocolVersion,
		Capabilities:    SupportedCapabilities,
		Sealed:          true,
	}
	if !c.reverse && c.connectorTokenID != "" {
		msg.TokenID = c.connectorTokenID
	}
	c.directMu.Unlock()
	if len(msg.PublicKey) == 0 {
		return
	}
	ws := c.getNextWebSocket()
	if ws == nil {
		return
	}
	c.relay.logMessage(msg, "send", ws.Label())
	if err := ws.WriteMessage(msg); err != nil {
		c.log.Debug().Err(err).Msg("Failed to send direct key announcement")
	}
}

// sendDirectCandidates publishes the local candidate list. V2 peers receive it
// sealed; a peer that did not announce a key keeps the legacy plaintext path.
func (c *LinkSocksClient) sendDirectCandidates() {
	c.directMu.Lock()
	msg := DirectCapabilitiesMessage{
		SessionID:       c.directLocalSessionID,
		Candidates:      append([]DirectCandidate(nil), c.directLocalCandidates...),
		Discoveries:     []string{c.directDiscoveryLabel},
		PublicKey:       append([]byte(nil), c.directLocalPublicKey...),
		ProtocolVersion: c.protocolVersion,
		Capabilities:    SupportedCapabilities,
	}
	if !c.reverse && c.connectorTokenID != "" {
		msg.TokenID = c.connectorTokenID
	}
	c.directMu.Unlock()
	if len(msg.Discoveries) == 1 && msg.Discoveries[0] == "" {
		msg.Discoveries = nil
	}
	if err := c.sendDirectMessage(msg); err != nil {
		c.log.Debug().Err(err).Msg("Failed to send direct capabilities")
	}
}

// sendDirectMessage writes one signaling message to the paired peer. When the
// peer asked for sealed signaling the message is encrypted first; if that was
// requested but the key material is not ready yet, the message is dropped
// rather than sent in the clear.
func (c *LinkSocksClient) sendDirectMessage(msg BaseMessage) error {
	c.directMu.Lock()
	sealRequired := c.directPeerSealed || protocolMajor(c.protocolVersion) == protocolMajor(ProtocolVersionV2)
	c.directMu.Unlock()

	// Sealing is opt-in per peer: a V2 peer announces its key first, and only
	// then does this side switch the exchange to ciphertext. Legacy peers keep
	// the plaintext exchange they understand.
	if sealRequired {
		key, pairSession, localSession, remoteSession, ok := c.directSignalingMaterial()
		if !ok {
			return errors.New("direct signaling: no key available yet, refusing to send in the clear")
		}
		sealed, err := sealDirectSignaling(key, pairSession, localSession, remoteSession, msg)
		if err != nil {
			return err
		}
		msg = sealed
	}

	ws := c.getNextWebSocket()
	if ws == nil {
		return errors.New("direct: not connected")
	}
	c.relay.logMessage(msg, "send", ws.Label())
	return ws.WriteMessage(msg)
}

// directSignalingReady reports whether sealed signaling can be produced now.
func (c *LinkSocksClient) directSignalingReady() bool {
	_, _, _, _, ok := c.directSignalingMaterial()
	return ok
}

// handleDirectCapabilities records a peer's announcement. A V2 peer first sends
// a key-only announcement (Sealed) and expects the candidate list sealed; a V1
// peer sends candidates in the clear and gets a plaintext rendezvous back.
func (c *LinkSocksClient) handleDirectCapabilities(m DirectCapabilitiesMessage) {
	if !protocolAllowsDirectPeer(m.ProtocolVersion) {
		c.log.Warn().Str("peer_version", protocolVersionDebugString(m.ProtocolVersion)).Msg("Direct peer protocol version is unsupported")
		return
	}
	// A connector that announced a relay handle proves this pairing is
	// backed by a shared secret. A provider that does not hold that secret
	// cannot salt the direct keys identically, so it keeps the relay path
	// instead of starting a negotiation that must fail closed.
	if tokenID := strings.TrimSpace(m.TokenID); tokenID != "" && c.reverse && len(c.connectorAuthKey(tokenID)) == 0 {
		c.log.Warn().Str("token_id", tokenID).Msg("Direct peer announced a connector secret this client does not hold; keeping the relay path")
		return
	}
	peerChanged := false
	c.directMu.Lock()
	if c.directPeerSelected && c.directRemoteSessionID != uuid.Nil && c.directRemoteSessionID != m.SessionID {
		selectedSession := c.directRemoteSessionID
		c.directMu.Unlock()
		c.log.Debug().
			Str("selected_peer_session_id", selectedSession.String()).
			Str("ignored_peer_session_id", m.SessionID.String()).
			Msg("Ignoring additional direct peer")
		return
	}
	if c.directRemoteSessionID != uuid.Nil && c.directRemoteSessionID != m.SessionID {
		peerChanged = true
	}
	if !peerChanged && len(c.directRemotePublicKey) > 0 && len(m.PublicKey) > 0 && !bytes.Equal(c.directRemotePublicKey, m.PublicKey) {
		peerChanged = true
	}
	if !peerChanged && c.directRemoteTokenID != "" && m.TokenID != c.directRemoteTokenID {
		peerChanged = true
	}
	if peerChanged {
		c.directResetPeerStateLocked()
	}
	c.directRemoteSessionID = m.SessionID
	c.directPeerSelected = true
	c.directRemoteTokenID = m.TokenID
	if !m.Sealed {
		c.directRemoteCandidates = append([]DirectCandidate(nil), m.Candidates...)
	}
	c.directRemoteProtocolVersion = m.ProtocolVersion
	c.directRemoteCapabilities = m.Capabilities
	if len(m.PublicKey) > 0 {
		c.directRemotePublicKey = append([]byte(nil), m.PublicKey...)
	}
	if m.Sealed {
		c.directPeerSealed = true
	}
	localReady := c.directLocalReady
	localCandidates := append([]DirectCandidate(nil), c.directLocalCandidates...)
	localPub := append([]byte(nil), c.directLocalPublicKey...)
	localSession := c.directLocalSessionID
	sealed := c.directPeerSealed
	if !localReady {
		c.directPendingRendezvous[m.SessionID] = struct{}{}
	}
	c.directMu.Unlock()
	if peerChanged {
		c.directResetPeerTransport()
	}

	c.log.Debug().
		Str("session_id", m.SessionID.String()).
		Int("candidates", len(m.Candidates)).
		Bool("sealed", m.Sealed).
		Msg("Received direct capabilities")

	if m.Sealed {
		// Key announcement: answer with our key (once per peer) and, when our
		// candidates are ready, with the sealed list. This reply must not
		// depend on local discovery: a peer with no candidates still needs to
		// complete the key exchange.
		c.sendDirectHello(m.SessionID)
		if localReady {
			c.sendDirectCandidates()
		}
		c.directNotify()
		return
	}
	if !localReady {
		return
	}
	if !sealed {
		// Legacy peer: keep the plaintext rendezvous reply it expects.
		rendezvous := DirectRendezvousMessage{SessionID: m.SessionID, RemoteSessionID: localSession, Candidates: localCandidates, PublicKey: localPub, ProtocolVersion: c.protocolVersion, Capabilities: SupportedCapabilities}
		if err := c.sendDirectMessage(rendezvous); err != nil {
			c.log.Debug().Err(err).Msg("Failed to send direct rendezvous")
		}
	}
	c.directNotify()
}

// handleDirectRendezvous records the peer's candidate list (the reply to our
// capabilities announcement).
func (c *LinkSocksClient) handleDirectRendezvous(m DirectRendezvousMessage) {
	if !protocolAllowsDirectPeer(m.ProtocolVersion) {
		c.log.Warn().Str("peer_version", protocolVersionDebugString(m.ProtocolVersion)).Msg("Direct peer protocol version is unsupported")
		return
	}
	peerChanged := false
	c.directMu.Lock()
	if m.SessionID == c.directLocalSessionID {
		if m.RemoteSessionID != uuid.Nil && c.directPeerSelected && c.directRemoteSessionID != uuid.Nil && c.directRemoteSessionID != m.RemoteSessionID {
			selectedSession := c.directRemoteSessionID
			c.directMu.Unlock()
			c.log.Debug().
				Str("selected_peer_session_id", selectedSession.String()).
				Str("ignored_peer_session_id", m.RemoteSessionID.String()).
				Msg("Ignoring rendezvous from additional direct peer")
			return
		}
		if m.RemoteSessionID != uuid.Nil && c.directRemoteSessionID != uuid.Nil && c.directRemoteSessionID != m.RemoteSessionID {
			peerChanged = true
		}
		if !peerChanged && len(c.directRemotePublicKey) > 0 && len(m.PublicKey) > 0 && !bytes.Equal(c.directRemotePublicKey, m.PublicKey) {
			peerChanged = true
		}
		if peerChanged {
			c.directResetPeerStateLocked()
		}
		if m.RemoteSessionID != uuid.Nil {
			c.directRemoteSessionID = m.RemoteSessionID
			c.directPeerSelected = true
		}
		c.directRemoteCandidates = append([]DirectCandidate(nil), m.Candidates...)
		c.directRemoteProtocolVersion = m.ProtocolVersion
		c.directRemoteCapabilities = m.Capabilities
		if len(m.PublicKey) > 0 {
			c.directRemotePublicKey = append([]byte(nil), m.PublicKey...)
		}
	}
	c.directMu.Unlock()
	if peerChanged {
		c.directResetPeerTransport()
	}
	c.log.Debug().Str("session_id", m.SessionID.String()).Int("candidates", len(m.Candidates)).Msg("Received direct rendezvous")
	c.directNotify()
}

// handleDirectStatus applies the peer's probing result for the current session.
func (c *LinkSocksClient) handleDirectStatus(ctx context.Context, m DirectStatusMessage) {
	status := strings.ToLower(strings.TrimSpace(m.Status))
	reason := strings.TrimSpace(m.Metrics.Reason)
	e := c.log.Debug().
		Str("session_id", m.SessionID.String()).
		Str("status", status)
	if reason != "" {
		e = e.Str("reason", reason)
	}
	e.Msg("Received direct status")

	// DirectStatus session_id is the pair session id. Use it to seed the local
	// pairing state only when it matches the current peer identity/generation.
	if m.SessionID != uuid.Nil {
		applyStatus := true
		currentSession := uuid.Nil
		c.directMu.Lock()
		applyStatus = c.directShouldApplyStatusSessionLocked(m.SessionID)
		currentSession = c.directPairSessionID
		c.directMu.Unlock()
		if !applyStatus {
			c.log.Debug().
				Str("current_session_id", currentSession.String()).
				Str("stale_session_id", m.SessionID.String()).
				Msg("Ignoring stale direct status session id")
			return
		}
	}

	now := time.Now()
	switch status {
	case "probing":
		// Peer status is debug-only; local probe outcome drives user-visible logs.

	case "degraded":
		c.directMu.Lock()
		until := now.Add(30 * time.Second)
		if until.After(c.directDegradedUntil) {
			c.directDegradedUntil = until
		}
		c.directMu.Unlock()

	case "failed":
		c.directMu.Lock()
		c.directPeerReady = false
		until := now.Add(30 * time.Second)
		if until.After(c.directDegradedUntil) {
			c.directDegradedUntil = until
		}
		c.directMu.Unlock()

		if c.directMode == DirectModeDirectOnly {
			c.directMu.Lock()
			c.directRefuseSocks = true
			action := c.directOnlyAction
			c.directMu.Unlock()
			if action == DirectOnlyActionExit {
				c.log.Error().Msg("Direct-only mode: exiting due to direct failure")
				c.reportError(fmt.Errorf("direct-only: peer reported failed"))
				c.Close()
			}
		}

	case "ready":
		c.directMu.Lock()
		c.directPeerReady = true
		c.directPeerStatusSession = m.SessionID
		c.directMu.Unlock()
		c.directMarkRecovered(now)
		c.startDirectQUICAgent(ctx)

	default:
		// Ignore unknown status.
	}
	c.directNotify()
}

// handleDirectSealed authenticates and dispatches one sealed signaling envelope.
func (c *LinkSocksClient) handleDirectSealed(ctx context.Context, m DirectSealedMessage) {
	key, pairSession, localSession, remoteSession, ok := c.directSignalingMaterial()
	if !ok || m.SenderSessionID != remoteSession {
		c.log.Debug().Str("sender_session_id", m.SenderSessionID.String()).Msg("Dropped sealed direct signaling without key material")
		return
	}
	msg, err := openDirectSignaling(key, pairSession, localSession, m)
	if err != nil {
		c.log.Debug().Err(err).Str("sender_session_id", m.SenderSessionID.String()).Msg("Dropped sealed direct signaling")
		return
	}
	switch inner := msg.(type) {
	case DirectCapabilitiesMessage:
		c.handleDirectCapabilities(inner)
	case DirectRendezvousMessage:
		c.handleDirectRendezvous(inner)
	case DirectStatusMessage:
		c.handleDirectStatus(ctx, inner)
	default:
		c.log.Debug().Str("type", msg.GetType()).Msg("Dropped unexpected sealed direct signaling")
	}
}

func (c *LinkSocksClient) directAgent(ctx context.Context) {
	var discovery DirectDiscovery
	var stunServers []string
	var localSession uuid.UUID
	var action DirectOnlyAction
	var hostMode DirectHostCandidatesMode

	c.directMu.Lock()
	discovery = c.directDiscovery
	stunServers = append([]string(nil), c.stunServers...)
	localSession = c.directLocalSessionID
	action = c.directOnlyAction
	hostMode = c.directHostCands
	c.directMu.Unlock()

	// Determine whether to advertise host (RFC1918) candidates.
	initialHostEnabled := false
	if hostMode == DirectHostCandidatesAlways {
		initialHostEnabled = true
	} else if hostMode == DirectHostCandidatesNever {
		initialHostEnabled = false
	} else {
		enable, _ := directShouldAdvertiseHostCandidates(c.wsURL)
		initialHostEnabled = enable
	}
	c.directMu.Lock()
	c.directHostCandsEnabled = initialHostEnabled
	c.directMu.Unlock()

	if discovery == DirectDiscoveryAuto {
		// Prefer STUN when configured; otherwise fall back to server discovery for
		// local testing and self-hosted deployments.
		if len(stunServers) > 0 {
			discovery = DirectDiscoverySTUN
		} else {
			discovery = DirectDiscoveryServer
		}
	}
	if discovery != DirectDiscoverySTUN && discovery != DirectDiscoveryServer {
		c.log.Warn().Str("direct_discovery", string(discovery)).Msg("Direct discovery not supported")
		return
	}

	kp, err := newDirectKeyPair()
	if err != nil {
		c.log.Warn().Err(err).Msg("Direct keypair generation failed")
		return
	}

	c.directMu.Lock()
	c.directLocalKeyPair = kp
	c.directLocalPublicKey = append([]byte(nil), kp.pub...)
	c.directMu.Unlock()

	// Announce the key before discovery: the announcement carries no
	// addresses, and a peer needs it to set up the sealed exchange even when
	// candidate discovery is slow or fails.
	if protocolMajor(c.protocolVersion) == protocolMajor(ProtocolVersionV2) {
		c.sendDirectHello(uuid.Nil)
	}

	var listenConfig net.ListenConfig
	packetConn, err := listenConfig.ListenPacket(ctx, "udp", ":0")
	if err != nil {
		c.log.Warn().Err(err).Msg("Direct UDP listen failed")
		return
	}
	conn := packetConn.(*net.UDPConn)

	upnpExternalPort := 0

	if c.directUPnP {
		localPort := conn.LocalAddr().(*net.UDPAddr).Port
		requestedExternalPort := c.directUPnPExtPort
		if requestedExternalPort <= 0 {
			requestedExternalPort = localPort
		}
		m, cleanup, err := MapUPnPUDP(ctx, localPort, upnpMappingOption{
			ExternalPort: c.directUPnPExtPort,
			Lease:        c.directUPnPLease,
			Keep:         c.directUPnPKeep,
			AutoRenew:    true,
		}, c.log)
		if err != nil {
			c.log.Warn().
				Err(err).
				Int("internal_port", localPort).
				Int("requested_external_port", requestedExternalPort).
				Dur("lease", c.directUPnPLease).
				Bool("keep", c.directUPnPKeep).
				Msg("Direct UPnP mapping failed")
		} else {
			upnpExternalPort = int(m.externalPort)
			defer cleanup()
		}
	}

	// Keep this socket for QUIC dataplane to ensure the advertised candidate port
	// matches the actual QUIC listener.
	defer func() {
		c.directMu.Lock()
		if c.directProbeConn == conn {
			c.directProbeConn = nil
		}
		c.directMu.Unlock()
		_ = conn.Close()
	}()

	var localCandidates []DirectCandidate
	if discovery == DirectDiscoverySTUN {
		stunRes, err := StunDiscoverFromConn(ctx, conn, &StunDiscoverOption{Servers: stunServers, Timeout: c.stunTimeoutOrDefault(), Logger: c.log})
		if err != nil {
			c.log.Warn().Err(err).Msg("Direct STUN discovery failed")
			if c.directMode == DirectModeDirectOnly {
				if action == DirectOnlyActionExit {
					c.reportError(fmt.Errorf("direct-only: STUN discovery failed: %w", err))
					c.Close()
				} else {
					c.directMu.Lock()
					c.directRefuseSocks = true
					c.directMu.Unlock()
				}
			}
			return
		}
		localCandidates = []DirectCandidate{stunRes.Candidate}
		if upnpExternalPort > 0 {
			localCandidates = directDedupCandidates(append(localCandidates, DirectCandidate{Addr: stunRes.Candidate.Addr, Port: upnpExternalPort, Kind: "srflx"}))
		}

		// For local/LAN testing, srflx candidates may be unreachable due to NAT
		// hairpin restrictions. In that case, also advertise host candidates so
		// direct probing (and the QUIC dataplane) can succeed.
		c.directMu.Lock()
		hostEnabled := c.directHostCandsEnabled
		c.directMu.Unlock()
		if hostEnabled {
			includeLoopback := false
			if hostMode == DirectHostCandidatesAuto {
				_, includeLoopback = directShouldAdvertiseHostCandidates(c.wsURL)
			}
			hostCands := directBuildHostCandidates(conn, includeLoopback)
			if len(hostCands) > 0 {
				localCandidates = directDedupCandidates(append(hostCands, localCandidates...))
			}
		}
	} else {
		// Server discovery: ask the server-side UDP rendezvous endpoint for the
		// observed src ip:port (srflx). This avoids leaking private host addresses
		// by default.
		u, err := url.Parse(c.wsURL)
		if err != nil {
			c.log.Warn().Err(err).Msg("Direct server discovery: invalid ws url")
			return
		}
		h := strings.TrimSpace(u.Hostname())
		p := u.Port()
		if h == "" || p == "" {
			c.log.Warn().Str("ws_url", c.wsURL).Msg("Direct server discovery: missing host/port")
			return
		}
		serverAddr := net.JoinHostPort(h, p)
		cand, err := DirectRendezvousDiscoverFromConn(ctx, conn, serverAddr, 2*time.Second)
		if err != nil {
			c.log.Warn().Err(err).Str("server", serverAddr).Msg("Direct server discovery failed")
			if c.directMode == DirectModeDirectOnly {
				if action == DirectOnlyActionExit {
					c.reportError(fmt.Errorf("direct-only: server discovery failed: %w", err))
					c.Close()
				} else {
					c.directMu.Lock()
					c.directRefuseSocks = true
					c.directMu.Unlock()
				}
			}
			return
		}
		localCandidates = []DirectCandidate{*cand}
		if upnpExternalPort > 0 {
			localCandidates = directDedupCandidates(append(localCandidates, DirectCandidate{Addr: cand.Addr, Port: upnpExternalPort, Kind: "srflx"}))
		}

		// For local/LAN testing, also allow explicit host candidates when connecting
		// to a local/private server endpoint.
		c.directMu.Lock()
		hostEnabled := c.directHostCandsEnabled
		c.directMu.Unlock()
		if hostEnabled {
			includeLoopback := false
			if hostMode == DirectHostCandidatesAuto {
				_, includeLoopback = directShouldAdvertiseHostCandidates(c.wsURL)
			}
			hostCands := directBuildHostCandidates(conn, includeLoopback)
			if len(hostCands) > 0 {
				localCandidates = directDedupCandidates(append(hostCands, localCandidates...))
			}
		}
	}

	// If the host has a public IPv6 address and the socket is IPv6-capable,
	// include it in advertised candidates.
	if v6 := directBuildPublicIPv6Candidates(conn); len(v6) > 0 {
		localCandidates = directDedupCandidates(append(localCandidates, v6...))
	}

	c.directMu.Lock()
	c.directProbeConn = conn
	c.directMu.Unlock()

	localPub := append([]byte(nil), c.directLocalPublicKey...)
	discLabel := "stun"
	if discovery == DirectDiscoveryServer {
		discLabel = "server"
	}

	broadcastLocalCandidates := func(cands []DirectCandidate, reason string) {
		sig := directCandidatesSignature(cands)
		hostCount := 0
		srflxCount := 0
		for _, cand := range cands {
			switch strings.ToLower(strings.TrimSpace(cand.Kind)) {
			case "host":
				hostCount++
			case "srflx":
				srflxCount++
			}
		}

		c.directMu.Lock()
		changed := c.directLocalCandidatesSig != sig
		c.directLocalCandidatesSig = sig
		c.directLocalCandidates = cands
		c.directLocalReady = true
		pending := make([]uuid.UUID, 0, len(c.directPendingRendezvous))
		for sid := range c.directPendingRendezvous {
			pending = append(pending, sid)
		}
		c.directPendingRendezvous = make(map[uuid.UUID]struct{})
		c.directMu.Unlock()
		c.directNotify()
		if changed {
			c.log.Debug().
				Str("reason", reason).
				Int("candidates", len(cands)).
				Int("host_candidates", hostCount).
				Int("srflx_candidates", srflxCount).
				Msg("Direct candidates updated")
			c.log.Debug().Str("reason", reason).Interface("candidates", cands).Msg("Direct candidates detail")
		}

		capMsg := DirectCapabilitiesMessage{SessionID: localSession, Candidates: cands, Discoveries: []string{discLabel}, PublicKey: localPub, Capabilities: SupportedCapabilities}
		capMsg.ProtocolVersion = c.protocolVersion
		c.directMu.Lock()
		c.directDiscoveryLabel = discLabel
		c.directMu.Unlock()
		if protocolMajor(c.protocolVersion) == protocolMajor(ProtocolVersionV2) {
			// V2: announce the key (no addresses) and let the sealed exchange
			// carry the candidates once both public keys are known.
			c.sendDirectHello(uuid.Nil)
			if c.directSignalingReady() {
				c.sendDirectCandidates()
			}
		} else if err := c.sendDirectMessage(capMsg); err != nil {
			c.log.Debug().Err(err).Msg("Failed to send direct capabilities")
		}
		for _, sid := range pending {
			rendezvous := DirectRendezvousMessage{SessionID: sid, RemoteSessionID: localSession, Candidates: cands, PublicKey: localPub, ProtocolVersion: c.protocolVersion, Capabilities: SupportedCapabilities}
			_ = c.sendDirectMessage(rendezvous)
		}
		c.directNotify()
	}

	broadcastLocalCandidates(localCandidates, "initial")

	// When using STUN, refresh srflx candidates once the local interface IP set
	// changes (rate-limited to once per minute). This helps when the host network
	// changes without restarting the process.
	if discovery == DirectDiscoverySTUN {
		lastSnap := directHostIPSnapshot()
		go func() {
			ticker := time.NewTicker(10 * time.Second)
			defer ticker.Stop()
			needRefresh := false
			nextAllowed := time.Time{}
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					snap := directHostIPSnapshot()
					if snap != "" && snap != lastSnap {
						lastSnap = snap
						needRefresh = true
					}
					if !needRefresh {
						continue
					}
					now := time.Now()
					if !nextAllowed.IsZero() && now.Before(nextAllowed) {
						continue
					}
					if !c.directUDPReadMu.TryLock() {
						continue
					}
					nextAllowed = now.Add(1 * time.Minute)

					rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
					stunRes, err := StunDiscoverFromConn(rctx, conn, &StunDiscoverOption{Servers: stunServers, Timeout: c.stunTimeoutOrDefault(), Logger: c.log})
					cancel()
					c.releaseDirectUDPReader()
					if err != nil {
						c.log.Debug().Err(err).Msg("Direct STUN rediscovery failed")
						continue
					}

					newCandidates := []DirectCandidate{stunRes.Candidate}
					c.directMu.Lock()
					includeHost := c.directHostCandsEnabled
					c.directMu.Unlock()
					if includeHost {
						includeLoopback := false
						if hostMode == DirectHostCandidatesAuto {
							_, includeLoopback = directShouldAdvertiseHostCandidates(c.wsURL)
						}
						hostCands := directBuildHostCandidates(conn, includeLoopback)
						if len(hostCands) > 0 {
							newCandidates = directDedupCandidates(append(hostCands, newCandidates...))
						}
					}
					if v6 := directBuildPublicIPv6Candidates(conn); len(v6) > 0 {
						newCandidates = directDedupCandidates(append(newCandidates, v6...))
					}
					broadcastLocalCandidates(newCandidates, "stun-refresh")
					needRefresh = false
				}
			}
		}()
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-c.directNotifyCh:
			var remoteSession uuid.UUID
			var remoteCandidates []DirectCandidate
			var remotePub []byte
			var pairSession uuid.UUID
			var pairSet bool
			var pairKey []byte
			var pairKeyReady bool
			var alreadyProbing bool
			var alreadyReady bool
			var hostEnabled bool
			var localCandidatesSnap []DirectCandidate

			c.directMu.Lock()
			remoteSession = c.directRemoteSessionID
			generation := c.directPeerGeneration
			remoteCandidates = append([]DirectCandidate(nil), c.directRemoteCandidates...)
			remotePub = append([]byte(nil), c.directRemotePublicKey...)
			pairSession = c.directPairSessionID
			pairSet = c.directPairSessionSet
			pairKey = append([]byte(nil), c.directPairSessionKey...)
			pairKeyReady = c.directPairKeyReady
			alreadyProbing = c.directProbing
			alreadyReady = c.directReady
			hostEnabled = c.directHostCandsEnabled
			localCandidatesSnap = append([]DirectCandidate(nil), c.directLocalCandidates...)
			c.directMu.Unlock()

			// auto: if both peers share the same srflx public address, also advertise
			// RFC1918 host candidates for LAN connectivity.
			if discovery == DirectDiscoverySTUN && hostMode == DirectHostCandidatesAuto && !hostEnabled {
				localSrflx := directCandidateAddrByKind(localCandidatesSnap, "srflx")
				remoteSrflx := directCandidateAddrByKind(remoteCandidates, "srflx")
				if localSrflx != "" && remoteSrflx != "" && localSrflx == remoteSrflx {
					awaitSess := pairSession
					if awaitSess == uuid.Nil && remoteSession != uuid.Nil {
						awaitSess = minUUID(localSession, remoteSession)
					}
					c.directMu.Lock()
					armAwait := false
					if !c.directHostCandsEnabled {
						c.directHostCandsEnabled = true
						hostEnabled = true
						if awaitSess != uuid.Nil {
							c.directAwaitHostSess = awaitSess
							c.directAwaitHostUntil = time.Now().Add(5 * time.Second)
							armAwait = !c.directAwaitHostArmed
							if armAwait {
								c.directAwaitHostArmed = true
							}
						}
						c.directMu.Unlock()
						c.log.Debug().Str("public_addr", localSrflx).Msg("Direct host candidates enabled")
					} else {
						// Keep awaiting when host candidates were enabled earlier.
						if awaitSess != uuid.Nil && c.directAwaitHostSess == uuid.Nil {
							c.directAwaitHostSess = awaitSess
							c.directAwaitHostUntil = time.Now().Add(5 * time.Second)
							armAwait = !c.directAwaitHostArmed
							if armAwait {
								c.directAwaitHostArmed = true
							}
						}
						c.directMu.Unlock()
					}
					if armAwait && awaitSess != uuid.Nil {
						c.log.Debug().Str("session_id", awaitSess.String()).Msg("Direct awaiting peer host candidates")
						go func(sid uuid.UUID, until time.Time) {
							t := time.NewTimer(time.Until(until))
							defer t.Stop()
							select {
							case <-ctx.Done():
								c.directMu.Lock()
								c.directAwaitHostArmed = false
								c.directMu.Unlock()
								return
							case <-t.C:
								c.directMu.Lock()
								if c.directAwaitHostSess == sid && !c.directAwaitHostUntil.IsZero() && time.Now().After(c.directAwaitHostUntil) {
									c.directAwaitHostUntil = time.Time{}
								}
								c.directAwaitHostArmed = false
								c.directMu.Unlock()
								c.directNotify()
							}
						}(awaitSess, time.Now().Add(5*time.Second))
					}
					if hostEnabled {
						hostCands := directBuildHostCandidates(conn, false)
						if len(hostCands) > 0 {
							broadcastLocalCandidates(directDedupCandidates(append(hostCands, localCandidatesSnap...)), "same-srflx")
						}
					}
				}
			}

			if alreadyReady || alreadyProbing {
				continue
			}
			if len(remoteCandidates) == 0 {
				continue
			}
			// If we missed the peer's DirectCapabilities message (which carries the peer session id),
			// we can still proceed if the peer already advertised the pair session id via DirectStatus.
			if remoteSession == uuid.Nil && !pairSet {
				c.log.Debug().Int("candidates", len(remoteCandidates)).Msg("Direct probe waiting for peer session id")
				continue
			}

			if !pairSet {
				pairSession = minUUID(localSession, remoteSession)
				c.directMu.Lock()
				if c.directPeerGeneration != generation {
					c.directMu.Unlock()
					continue
				}
				c.directPairSessionID = pairSession
				c.directPairRemoteSessionID = remoteSession
				c.directPairSessionSet = true
				c.directMu.Unlock()
			}

			// If we just enabled host candidates due to same srflx, give the peer a
			// short window to advertise their host candidates before probing/logging a failure.
			if discovery == DirectDiscoverySTUN && hostMode == DirectHostCandidatesAuto {
				localSrflx := directCandidateAddrByKind(localCandidatesSnap, "srflx")
				remoteSrflx := directCandidateAddrByKind(remoteCandidates, "srflx")
				remoteHasHost := directHasCandidatesKind(remoteCandidates, "host")
				if localSrflx != "" && remoteSrflx != "" && localSrflx == remoteSrflx && !remoteHasHost {
					c.directMu.Lock()
					awaitSess := c.directAwaitHostSess
					awaitUntil := c.directAwaitHostUntil
					c.directMu.Unlock()
					if awaitSess == pairSession && !awaitUntil.IsZero() && time.Now().Before(awaitUntil) {
						c.log.Debug().Str("session_id", pairSession.String()).Msg("Direct probe waiting for peer host candidates")
						continue
					}
				}
			}

			now := time.Now()
			c.directMu.Lock()
			if c.directProbeBackoffSess != pairSession {
				c.directProbeBackoffSess = pairSession
				c.directProbeFailCount = 0
				c.directProbeNext = time.Time{}
				c.directProbeRetryArmed = false
			}
			nextProbe := c.directProbeNext
			c.directMu.Unlock()
			if !nextProbe.IsZero() && now.Before(nextProbe) {
				continue
			}

			if !pairKeyReady {
				if len(remotePub) != 32 {
					// Peer does not support LSHP-060 yet; keep relay path.
					continue
				}
				c.directMu.Lock()
				psk := c.directPeerPSKLocked()
				c.directMu.Unlock()
				k, err := deriveDirectSessionKey(pairSession, kp.priv, remotePub, psk)
				if err != nil {
					c.log.Debug().Err(err).Msg("Direct session key derivation failed")
					continue
				}
				pairKey = k
				c.directMu.Lock()
				if c.directPeerGeneration != generation {
					c.directMu.Unlock()
					continue
				}
				c.directPairSessionKey = append([]byte(nil), k...)
				c.directPairKeyReady = true
				c.directMu.Unlock()
			}

			e := c.log.Debug().
				Str("pair_session_id", pairSession.String()).
				Str("local_session_id", localSession.String()).
				Int("remote_candidates", len(remoteCandidates))
			if remoteSession != uuid.Nil {
				e = e.Str("remote_session_id", remoteSession.String())
			}
			e.Msg("Starting direct probe")

			if !c.directUDPReadMu.TryLock() {
				continue
			}
			c.directMu.Lock()
			if c.directPeerGeneration != generation || c.directReady {
				c.directMu.Unlock()
				c.releaseDirectUDPReader()
				continue
			}
			c.directProbing = true
			c.directMu.Unlock()
			prober := NewDirectProber(conn, pairSession, pairKey, c.log)

			_ = c.sendDirectMessage(DirectStatusMessage{SessionID: pairSession, Status: "probing"})
			proberCtx, cancelProber := context.WithCancel(ctx)
			proberDone := make(chan struct{})
			go func() {
				defer close(proberDone)
				prober.Start(proberCtx)
			}()

			probeCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
			res, err := prober.Probe(probeCtx, remoteCandidates, 800*time.Millisecond)
			cancel()
			cancelProber()
			// Wait for prober to stop reading from the UDP socket before QUIC reuses it.
			<-proberDone
			c.directMu.Lock()
			if c.directPeerGeneration != generation {
				c.directMu.Unlock()
				c.releaseDirectUDPReader()
				continue
			}

			if err == nil && res != nil {
				c.directReady = true
				c.directProbing = false
				c.directProbeFailCount = 0
				c.directProbeNext = time.Time{}
				c.directProbeRetryArmed = false
				if res.From != nil {
					peer := *res.From
					if peer.IP != nil {
						peer.IP = append([]byte(nil), peer.IP...)
					}
					c.directProbePeer = &peer
				}
				c.directMu.Unlock()
				c.releaseDirectUDPReader()

				_ = c.sendDirectMessage(DirectStatusMessage{
					SessionID: pairSession,
					Status:    "ready",
					Metrics:   DirectMetrics{RTTMs: res.RTT.Milliseconds()},
				})

				role := "listener"
				if localSession == pairSession {
					role = "dialer"
				}
				logSess := pairSession
				if remoteSession != uuid.Nil {
					logSess = remoteSession
				}
				if c.directUserLogShouldEmit(logSess, "ready", "") {
					e := c.log.Info().
						Str("session_id", pairSession.String()).
						Str("role", role).
						Int64("rtt_ms", res.RTT.Milliseconds()).
						Str("transport", "direct-probe/udp")
					if remoteSession != uuid.Nil {
						e = e.Str("remote_session_id", remoteSession.String())
					}
					if res.From != nil {
						e = e.Str("peer_addr", res.From.String())
					}
					e.Msg("Direct connectivity ready")
				}

				c.startDirectQUICAgent(ctx)
				continue
			}

			var backoff time.Duration
			c.directProbing = false
			c.directProbeBackoffSess = pairSession
			c.directProbeFailCount++
			failCount := c.directProbeFailCount
			backoff = c.directProbeBackoff(failCount)
			c.directProbeNext = time.Now().Add(backoff)
			armRetry := !c.directProbeRetryArmed
			if armRetry {
				c.directProbeRetryArmed = true
			}
			c.directMu.Unlock()
			c.releaseDirectUDPReader()

			deferFail := false
			if discovery == DirectDiscoverySTUN && hostMode == DirectHostCandidatesAuto {
				localSrflx := directCandidateAddrByKind(localCandidatesSnap, "srflx")
				remoteSrflx := directCandidateAddrByKind(remoteCandidates, "srflx")
				remoteHasHost := directHasCandidatesKind(remoteCandidates, "host")
				if localSrflx != "" && remoteSrflx != "" && localSrflx == remoteSrflx && !remoteHasHost {
					c.directMu.Lock()
					awaitSess := c.directAwaitHostSess
					awaitUntil := c.directAwaitHostUntil
					c.directMu.Unlock()
					if awaitSess == pairSession && !awaitUntil.IsZero() && time.Now().Before(awaitUntil) {
						deferFail = true
					}
				}
			}

			if !deferFail {
				if err != nil {
					_ = c.sendDirectMessage(DirectStatusMessage{SessionID: pairSession, Status: "failed", Metrics: DirectMetrics{Reason: err.Error()}})
				} else {
					_ = c.sendDirectMessage(DirectStatusMessage{SessionID: pairSession, Status: "failed", Metrics: DirectMetrics{Reason: "unknown"}})
				}
			}
			reason := "unknown"
			if err != nil {
				reason = err.Error()
			}
			c.directMu.Lock()
			c.directProbeLastFailSess = pairSession
			c.directProbeLastFailAt = time.Now()
			c.directProbeLastFailReason = reason
			c.directMu.Unlock()
			c.log.Debug().Err(err).Str("session_id", pairSession.String()).Dur("retry_in", backoff).Int("fail_count", failCount).Msg("Direct probe failed")
			role := "listener"
			if localSession == pairSession {
				role = "dialer"
			}
			logSess := pairSession
			if remoteSession != uuid.Nil {
				logSess = remoteSession
			}
			if !deferFail && c.directUserLogShouldEmit(logSess, "failed", reason) {
				// Use the current stored candidates for user-visible logs, because the
				// local snapshot may be stale if we just enabled/advertised host candidates.
				var localForLog []DirectCandidate
				var remoteForLog []DirectCandidate
				c.directMu.Lock()
				localForLog = append([]DirectCandidate(nil), c.directLocalCandidates...)
				remoteForLog = append([]DirectCandidate(nil), c.directRemoteCandidates...)
				c.directMu.Unlock()

				lf := c.log.Info().Str("session_id", pairSession.String()).Str("role", role)
				if remoteSession != uuid.Nil {
					lf = lf.Str("remote_session_id", remoteSession.String())
				}
				if reason != "" {
					lf = lf.Str("reason", reason)
				}
				lf = lf.Interface("local_candidates", localForLog).Interface("remote_candidates", remoteForLog)
				lf.Msg("Direct connectivity failed")
			}

			if armRetry && backoff > 0 {
				go func(d time.Duration) {
					t := time.NewTimer(d)
					defer t.Stop()
					select {
					case <-ctx.Done():
						c.directMu.Lock()
						c.directProbeRetryArmed = false
						c.directMu.Unlock()
						return
					case <-t.C:
						c.directMu.Lock()
						c.directProbeRetryArmed = false
						c.directMu.Unlock()
						c.directNotify()
					}
				}(backoff)
			}

			if c.directMode == DirectModeDirectOnly && !deferFail {
				if action == DirectOnlyActionExit {
					c.reportError(fmt.Errorf("direct-only: probe failed: %w", err))
					c.Close()
					return
				}
				c.directMu.Lock()
				c.directRefuseSocks = true
				c.directMu.Unlock()
			}
		}
	}
}

func (c *LinkSocksClient) directProbeBackoff(fails int) time.Duration {
	if fails <= 0 {
		return 0
	}
	base := c.directProbeBackoffBase
	if base <= 0 {
		base = directProbeBackoffBase
	}
	backoff := base
	shift := fails - 1
	if shift < 0 {
		shift = 0
	}
	if shift > 4 {
		shift = 4
	}
	backoff = backoff << shift
	max := 1 * time.Minute
	if backoff > max {
		return max
	}
	return backoff
}

// stunTimeoutOrDefault returns the per-round STUN discovery timeout.
func (c *LinkSocksClient) stunTimeoutOrDefault() time.Duration {
	if c.stunTimeout <= 0 {
		return stunDiscoverTimeout
	}
	return c.stunTimeout
}

func directCandidateAddrByKind(cands []DirectCandidate, kind string) string {
	k := strings.ToLower(strings.TrimSpace(kind))
	if k == "" {
		return ""
	}
	for _, c := range cands {
		if strings.ToLower(strings.TrimSpace(c.Kind)) != k {
			continue
		}
		addr := strings.TrimSpace(c.Addr)
		if addr == "" {
			continue
		}
		return addr
	}
	return ""
}

func directHasCandidatesKind(cands []DirectCandidate, kind string) bool {
	k := strings.ToLower(strings.TrimSpace(kind))
	if k == "" {
		return false
	}
	for _, c := range cands {
		if strings.ToLower(strings.TrimSpace(c.Kind)) == k {
			addr := strings.TrimSpace(c.Addr)
			if addr != "" && c.Port > 0 {
				return true
			}
		}
	}
	return false
}

func directCandidatesSignature(cands []DirectCandidate) string {
	if len(cands) == 0 {
		return ""
	}
	parts := make([]string, 0, len(cands))
	for _, c := range cands {
		addr := strings.TrimSpace(c.Addr)
		if addr == "" || c.Port <= 0 {
			continue
		}
		kind := strings.ToLower(strings.TrimSpace(c.Kind))
		parts = append(parts, fmt.Sprintf("%s|%s|%d", kind, addr, c.Port))
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

func directDedupCandidates(cands []DirectCandidate) []DirectCandidate {
	if len(cands) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(cands))
	out := make([]DirectCandidate, 0, len(cands))
	for _, c := range cands {
		addr := strings.TrimSpace(c.Addr)
		if addr == "" || c.Port <= 0 {
			continue
		}
		kind := strings.ToLower(strings.TrimSpace(c.Kind))
		key := fmt.Sprintf("%s|%s|%d", kind, addr, c.Port)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, c)
	}
	return out
}

func directHostIPSnapshot() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	set := make(map[string]struct{})
	for _, addr := range addrs {
		var ip net.IP
		switch v := addr.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		default:
			continue
		}
		if ip == nil {
			continue
		}
		if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
			continue
		}
		if !ip.IsGlobalUnicast() {
			continue
		}
		set[ip.String()] = struct{}{}
	}
	ips := make([]string, 0, len(set))
	for s := range set {
		ips = append(ips, s)
	}
	sort.Strings(ips)
	return strings.Join(ips, ",")
}

func (c *LinkSocksClient) directUserLogShouldEmit(session uuid.UUID, state string, reason string) bool {
	if session == uuid.Nil || strings.TrimSpace(state) == "" {
		return false
	}
	reason = strings.TrimSpace(reason)

	c.directMu.Lock()
	defer c.directMu.Unlock()
	if c.directUserLogSess != session {
		c.directUserLogSess = session
		c.directUserLogState = ""
		c.directUserLogReason = ""
	}
	if c.directUserLogState == state {
		// Allow re-emit when the reason changes, so users can see meaningful
		// progress (e.g. switching from probe failure to QUIC timeout).
		if reason == "" || reason == c.directUserLogReason {
			return false
		}
	}
	c.directUserLogState = state
	c.directUserLogReason = reason
	return true
}

func (c *LinkSocksClient) directResetUserLog() {
	c.directMu.Lock()
	c.directUserLogSess = uuid.Nil
	c.directUserLogState = ""
	c.directUserLogReason = ""
	c.directMu.Unlock()
}

func (c *LinkSocksClient) directResetPeerStateLocked() {
	c.directPeerGeneration++
	c.directRemoteSessionID = uuid.Nil
	c.directRemoteCandidates = nil
	c.directRemoteProtocolVersion = 0
	c.directRemoteCapabilities = 0
	c.directRemotePublicKey = nil
	c.directRemoteTokenID = ""
	c.directPeerSelected = false
	c.directPeerSealed = false
	c.directSignalingKey = nil
	c.directSignalingSess = uuid.Nil
	c.directHelloSent = uuid.Nil
	c.directProbePeer = nil
	c.directPairSessionID = uuid.Nil
	c.directPairSessionKey = nil
	c.directPairKeyReady = false
	c.directPairSessionSet = false
	c.directPairRemoteSessionID = uuid.Nil
	c.directPendingRendezvous = make(map[uuid.UUID]struct{})
	c.directProbing = false
	c.directReady = false
	c.directProbeBackoffSess = uuid.Nil
	c.directProbeFailCount = 0
	c.directProbeNext = time.Time{}
	c.directProbeRetryArmed = false
	c.directProbeLastFailSess = uuid.Nil
	c.directProbeLastFailAt = time.Time{}
	c.directProbeLastFailReason = ""
	c.directAwaitHostSess = uuid.Nil
	c.directAwaitHostUntil = time.Time{}
	c.directAwaitHostArmed = false
	c.directPeerLastStatus = ""
	c.directPeerLastStatusSession = uuid.Nil
	c.directPeerLastStatusAt = time.Time{}
	c.directPeerReady = false
	c.directPeerStatusSession = uuid.Nil
	c.directDegradedUntil = time.Time{}
	c.directReadBackoff = 0
	c.directRefuseSocks = false
}

func (c *LinkSocksClient) directResetPeerTransport() {
	c.ForceCloseDirectQUIC()
	c.directQUICMu.Lock()
	c.directQUICReadyCh = make(chan struct{})
	c.directQUICMu.Unlock()
	c.directResetUserLog()
}

func (c *LinkSocksClient) directShouldApplyStatusSessionLocked(session uuid.UUID) bool {
	if session == uuid.Nil {
		return true
	}
	if c.directRemoteSessionID != uuid.Nil {
		expected := minUUID(c.directLocalSessionID, c.directRemoteSessionID)
		if expected != session {
			return false
		}
	}
	if !c.directPairSessionSet || c.directPairSessionID == uuid.Nil {
		c.directPairSessionID = session
		c.directPairSessionSet = true
		if c.directRemoteSessionID != uuid.Nil {
			c.directPairRemoteSessionID = c.directRemoteSessionID
		}
		return true
	}
	return c.directPairSessionID == session
}

func (c *LinkSocksClient) reportError(err error) {
	if !c.failure.record(err) {
		return
	}
	select {
	case c.errors <- err:
	default:
	}
}

// convertWSPath converts HTTP(S) URLs to WS(S) URLs and ensures proper path
func convertWSPath(wsURL string) string {
	if !strings.Contains(wsURL, "://") {
		wsURL = "wss://" + wsURL
	}

	u, err := url.Parse(wsURL)
	if err != nil {
		return wsURL
	}

	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	}

	// Set path to /socket only if it's root path
	if u.Path == "" || u.Path == "/" {
		u.Path = "/socket"
	}

	return u.String()
}

func directShouldAdvertiseHostCandidates(wsURL string) (enable bool, includeLoopback bool) {
	u, err := url.Parse(wsURL)
	if err != nil {
		return false, false
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return false, false
	}
	if strings.EqualFold(host, "localhost") {
		return true, true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		// Hostnames could point to public endpoints; avoid leaking private IPs.
		return false, false
	}
	if ip.IsLoopback() {
		return true, true
	}
	if ip.IsPrivate() {
		return true, false
	}
	return false, false
}

func directBuildHostCandidates(conn *net.UDPConn, includeLoopback bool) []DirectCandidate {
	if conn == nil {
		return nil
	}
	la, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok || la == nil || la.Port <= 0 {
		return nil
	}
	port := la.Port

	seen := make(map[string]struct{})
	out := make([]DirectCandidate, 0, 8)

	if includeLoopback {
		ip := "127.0.0.1"
		seen[ip] = struct{}{}
		out = append(out, DirectCandidate{Addr: ip, Port: port, Kind: "host"})
	}

	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return out
	}
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok || ipNet.IP == nil {
			continue
		}
		ip := ipNet.IP
		if ip4 := ip.To4(); ip4 != nil {
			ip = ip4
		}
		// Only advertise IPv4 private addresses.
		if ip == nil || ip.To4() == nil {
			continue
		}
		if ip.IsLoopback() || ip.IsLinkLocalUnicast() {
			continue
		}
		if !ip.IsPrivate() {
			continue
		}
		key := ip.String()
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, DirectCandidate{Addr: key, Port: port, Kind: "host"})
	}
	return out
}

// WaitReady start the client and waits for the client to be ready with optional timeout
func (c *LinkSocksClient) WaitReady(ctx context.Context, timeout time.Duration) error {
	if err := c.failure.current(); err != nil {
		return err
	}
	c.mu.RLock()
	closed := c.closed
	c.mu.RUnlock()
	if closed {
		return errors.New("client is closed")
	}

	c.startOnce.Do(func() {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			c.reportError(errors.New("client is closed"))
			return
		}
		runCtx, cancel := context.WithCancel(ctx)
		c.cancelFunc = cancel
		c.mu.Unlock()
		go func() {
			defer cancel()
			defer func() {
				if r := recover(); r != nil {
					c.reportError(fmt.Errorf("panic in client Connect: %v", r))
				}
			}()
			err := c.Connect(runCtx)
			if err == nil {
				err = runCtx.Err()
				if err == nil {
					err = errors.New("client stopped")
				}
			}
			c.reportError(err)
		}()
	})

	if err := c.failure.wait(ctx, timeout, c.ConnectedChan(), "timeout waiting for client to be ready"); err != nil {
		return err
	}
	if !c.reverse {
		c.mu.RLock()
		socksReady := c.socksReady
		c.mu.RUnlock()
		return c.failure.wait(ctx, timeout, socksReady, "timeout waiting for SOCKS server to be ready")
	}
	return nil
}

// Connect starts the client operation
func (c *LinkSocksClient) Connect(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// threads parameter is already validated in NewLinkSocksClient
	c.log.Info().Str("url", c.wsURL).Msg("LinkSocks Client is connecting to")

	if c.reverse {
		return c.startReverse(ctx)
	}
	return c.startForward(ctx)
}

// getNextWebSocket returns the next available WebSocket connection in round-robin fashion
// hasWebSocket reports whether a link is still in the pool of live links.
func (c *LinkSocksClient) hasWebSocket(target *WSConn) bool {
	if target == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ws := range c.websockets {
		if ws == target {
			return true
		}
	}
	return false
}

func (c *LinkSocksClient) getNextWebSocket() *WSConn {
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.websockets) == 0 {
		return nil
	}

	// Find next available WebSocket
	for i := 0; i < len(c.websockets); i++ {
		c.currentIndex = (c.currentIndex + 1) % len(c.websockets)
		if c.websockets[c.currentIndex] != nil {
			return c.websockets[c.currentIndex]
		}
	}

	return nil
}

// startForward connects to WebSocket server in forward proxy mode
func (c *LinkSocksClient) startForward(ctx context.Context) error {
	c.mu.Lock()
	if c.socksReady == nil {
		c.socksReady = make(chan struct{})
	}
	c.mu.Unlock()
	if !c.socksWaitServer {
		// Start SOCKS server immediately without waiting
		go func() {
			if err := c.runSocksServer(ctx); err != nil {
				c.reportError(fmt.Errorf("socks server error: %w", err))
			}
		}()
	}

	var wg sync.WaitGroup
	errChan := make(chan error, c.threads)

	// Start multiple WebSocket connections
	for i := 0; i < c.threads; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			relayBackoff := c.reconnectDelay
			for {
				select {
				case <-ctx.Done():
					return
				default:
					if err := c.maintainWebSocketConnection(ctx, index); err != nil {
						if ctx.Err() != nil {
							return
						}
						var nrErr *nonRetriableError
						if !c.reconnect || errors.As(err, &nrErr) {
							errChan <- err
							return
						}
						var ceErr *connectionEstablishedError
						if errors.As(err, &ceErr) {
							relayBackoff = c.reconnectDelay
						}
						c.batchLogger.log("retry_error", c.threads, func(count, total int) {
							c.log.Warn().Err(err).Msgf("Connection error, waiting %s before retrying%s", relayBackoff, formatBatchProgressSuffix(count, total))
						})
						if !waitForReconnect(ctx, relayBackoff) {
							return
						}
						if !errors.As(err, &ceErr) {
							relayBackoff = expBackoff(relayBackoff, 1.5, 10*time.Minute)
						}
					} else {
						relayBackoff = c.reconnectDelay
					}
				}
			}
		}(i)
	}

	// If socksWaitServer is true, start SOCKS server after at least one WebSocket connection is established
	if c.socksWaitServer {
		connectedCh := c.ConnectedChan()
		select {
		case <-connectedCh:
			go func() {
				if err := c.runSocksServer(ctx); err != nil {
					c.reportError(fmt.Errorf("socks server error: %w", err))
				}
			}()
		case <-c.failure.done:
			return c.failure.err
		case err := <-errChan:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	// Wait for all goroutines to finish or first error
	go func() {
		wg.Wait()
		close(errChan)
	}()

	// Monitor both WebSocket errors and SOCKS server errors
	select {
	case err := <-errChan:
		return err
	case <-c.failure.done:
		return c.failure.err
	}
}

// maintainWebSocketConnection maintains a single WebSocket connection
func (c *LinkSocksClient) maintainWebSocketConnection(ctx context.Context, index int) error {
	// Create batch logger if not exists
	c.mu.Lock()
	if c.batchLogger == nil {
		c.batchLogger = newBatchLogger(c.log)
	}
	c.mu.Unlock()

	if !c.noEnvProxy {
		if httpProxy, httpsProxy := os.Getenv("http_proxy"), os.Getenv("https_proxy"); httpProxy != "" || httpsProxy != "" {
			c.batchLogger.log("proxy_env", c.threads, func(count, total int) {
				c.log.Info().
					Str("http_proxy", httpProxy).
					Str("https_proxy", httpsProxy).
					Msg("Using proxy from environment to connect to the server" + formatBatchProgressSuffix(count, total))
			})
		}
	}

	// Parse URL to check path
	wsURLWithParams := c.wsURL
	u, err := url.Parse(wsURLWithParams)
	if err == nil && u.Path == "/socket" {
		// Only add query parameters for /socket path
		// Calculate SHA256 hash of the token
		hash := sha256.Sum256([]byte(c.token))
		// Convert to hex string
		hashStr := hex.EncodeToString(hash[:])

		q := u.Query()
		q.Set("token", hashStr)
		q.Set("reverse", strconv.FormatBool(c.reverse))
		q.Set("instance", c.instanceID.String())
		q.Set("capabilities", strconv.FormatUint(uint64(SupportedCapabilities), 10))
		if protocolMajor(c.protocolVersion) == protocolMajor(ProtocolVersionV2) {
			// Advertise the generation so an upgraded relay stamps its
			// answers with V2; an unupgraded relay ignores the parameter and
			// the version check below refuses to continue.
			q.Set("version", fmt.Sprintf("0x%02X", c.protocolVersion))
		}
		u.RawQuery = q.Encode()
		wsURLWithParams = u.String()
	}

	// Dial with redirect support; the helper also offers ECH when the relay
	// host publishes an ECH config.
	ws, err := dialRelayWebSocket(ctx, wsURLWithParams, relayDialOptions{
		ECHMode:    c.echMode,
		ECHConfig:  c.echConfig,
		NoEnvProxy: c.noEnvProxy,
		Logger:     c.log,
	})
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, websocket.ErrBadHandshake) {
			c.batchLogger.log("handshake_error", c.threads, func(count, total int) {
				c.log.Warn().Err(err).Msg("WebSocket handshake failed" + formatBatchProgressSuffix(count, total))
			})
		} else {
			c.batchLogger.log("dial_error", c.threads, func(count, total int) {
				c.log.Warn().Err(err).Msg("Failed to dial WebSocket" + formatBatchProgressSuffix(count, total))
			})
		}
		return err
	}

	wsConn := NewWSConn(ws, strconv.Itoa(index), c.log)
	// Stamp this link with the generation this client speaks so a V2 client
	// never receives V1-stamped frames (and vice versa).
	wsConn.SetProtocolVersion(c.protocolVersion)

	defer wsConn.Close()
	stopClose := context.AfterFunc(ctx, func() { _ = wsConn.Close() })
	defer stopClose()
	c.directMu.Lock()
	c.remoteProtocolVersion = 0
	c.directMu.Unlock()

	// Send authentication if not using /socket path
	if u.Path != "/socket" {
		authMsg := AuthMessage{
			Reverse:      c.reverse,
			Token:        c.token,
			Instance:     c.instanceID,
			Capabilities: SupportedCapabilities,
		}

		c.relay.logMessage(authMsg, "send", wsConn.Label())
		if err := wsConn.WriteMessage(authMsg); err != nil {
			wsConn.Close()
			c.batchLogger.log("auth_send_error", c.threads, func(count, total int) {
				c.log.Warn().Err(err).Msg("Failed to send auth message" + formatBatchProgressSuffix(count, total))
			})
			return err
		}
	}

	// Read auth response
	msg, version, err := wsConn.ReadMessageWithVersion()
	if err != nil {
		wsConn.Close()
		c.batchLogger.log("auth_read_error", c.threads, func(count, total int) {
			c.log.Warn().Err(err).Msg("Failed to read auth response" + formatBatchProgressSuffix(count, total))
		})
		return err
	}
	c.directMu.Lock()
	c.remoteProtocolVersion = version
	c.directMu.Unlock()

	// A V2 client refuses to continue against a relay that answered in a
	// different generation: falling back to plaintext silently would defeat
	// the point of V2.
	if protocolMajor(c.protocolVersion) == protocolMajor(ProtocolVersionV2) && protocolMajor(version) != protocolMajor(ProtocolVersionV2) {
		wsConn.Close()
		return &nonRetriableError{msg: fmt.Sprintf(
			"relay does not support protocol V2 (relay speaks %s); upgrade the relay or select protocol version v1",
			protocolVersionDebugString(version),
		)}
	}

	c.relay.logMessage(msg, "recv", wsConn.Label())
	authResponse, ok := msg.(AuthResponseMessage)
	if !ok {
		wsConn.Close()
		return errors.New("unexpected message type for auth response")
	}

	if !authResponse.Success {
		c.batchLogger.log("auth_failed", c.threads, func(count, total int) {
			c.log.Error().Msg("Authentication failed" + formatBatchProgressSuffix(count, total))
		})
		wsConn.Close()
		// When retryAuthFailure is enabled, return a retriable error so the
		// reconnect loop keeps trying (useful in Docker / ephemeral-token setups).
		if c.retryAuthFailure {
			return errors.New("authentication failed")
		}
		serverErr := strings.TrimSpace(authResponse.Error)
		if len(c.connectorPSK) > 0 {
			detail := serverErr
			if detail == "" {
				detail = "invalid token"
			}
			return &nonRetriableError{msg: "authentication failed: " + detail +
				" (the relay does not hold a handle for this connector secret; run the provider with the same --connector-token, or pass --legacy-token when the server itself configured this connector token)"}
		}
		if serverErr != "" {
			return &nonRetriableError{msg: "authentication failed: " + serverErr}
		}
		if c.token == "anonymous" {
			return &nonRetriableError{msg: "authentication failed: please provide a token with -t or set LINKSOCKS_TOKEN"}
		}
		return &nonRetriableError{msg: "authentication failed: invalid token"}
	}

	wsConn.SetPeerCapabilities(authResponse.Capabilities)

	// Remember the token assigned by the server (e.g. for anonymous
	// providers) and use it for reconnects so the same relay is reused.
	if authResponse.Token != "" {
		c.mu.Lock()
		c.actualToken = authResponse.Token
		c.token = authResponse.Token
		c.mu.Unlock()
	}

	// Advertise direct signaling support in a backward-compatible way.
	if c.directMode != DirectModeRelayOnly {
		hello := c.directClientHello()
		c.relay.logMessage(hello, "send", wsConn.Label())
		if err := wsConn.WriteMessage(hello); err != nil {
			wsConn.Close()
			return err
		}
	}

	c.mu.Lock()
	if c.closed || ctx.Err() != nil {
		c.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		return errors.New("client is closed")
	}
	if index >= len(c.websockets) {
		c.websockets = append(c.websockets, make([]*WSConn, index-len(c.websockets)+1)...)
	}
	c.websockets[index] = wsConn
	c.setConnectionStatus(true)
	c.mu.Unlock()

	c.batchLogger.log("auth_success", c.threads, func(count, total int) {
		mode := "forward"
		if c.reverse {
			mode = "reverse"
		}
		c.log.Info().Msg(fmt.Sprintf("Authentication successful for %s proxy", mode) + formatBatchProgressSuffix(count, total))
	})

	if index == 0 {
		c.startDirectAgent(ctx)
	}
	// A reconnect carries over the previously established relay channels whose
	// server-side writer is still bound to the dead link. Send Resume for each
	// so the server rebinds them onto this fresh connection, even when the
	// channel was idle at link-drop time and never hit a write failure (which
	// is what normally triggers the resume path).
	c.resumeRelayChannels(wsConn)

	// Measure latency using ping/pong asynchronously
	go func() {
		latency, err := wsConn.MeasureLatency(10 * time.Second)
		if err != nil {
			c.log.Debug().Err(err).Msg("Latency measurement failed")
			return
		}
		c.log.Info().Msgf("Server ready, latency: %s", latency.Round(time.Millisecond))
	}()

	errChan := make(chan error, 2)

	// Start message dispatcher and heartbeat
	go func() {
		errChan <- c.messageDispatcher(ctx, wsConn)
	}()
	go func() {
		errChan <- c.heartbeatHandler(ctx, wsConn)
	}()

	if index == 0 {
		go c.replayConnectorTokens()
	}

	// Wait for first error
	err = <-errChan
	// Close the dead link explicitly so pending writers fail fast instead of
	// hanging on a half-open TCP connection.
	_ = wsConn.Close()

	c.mu.Lock()
	if index < len(c.websockets) && c.websockets[index] == wsConn {
		c.websockets[index] = nil
	}
	// Check if all connections are down
	allDown := true
	for _, ws := range c.websockets {
		if ws != nil {
			allDown = false
			break
		}
	}
	if allDown {
		c.setConnectionStatus(false)
	}
	c.mu.Unlock()

	return &connectionEstablishedError{cause: err}
}

// startReverse connects to WebSocket server in reverse proxy mode
func (c *LinkSocksClient) startReverse(ctx context.Context) error {
	var wg sync.WaitGroup
	errChan := make(chan error, c.threads)

	// Start multiple WebSocket connections
	for i := 0; i < c.threads; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			relayBackoff := c.reconnectDelay
			for {
				select {
				case <-ctx.Done():
					return
				default:
					if err := c.maintainWebSocketConnection(ctx, index); err != nil {
						if ctx.Err() != nil {
							return
						}
						var nrErr *nonRetriableError
						if !c.reconnect || errors.As(err, &nrErr) {
							errChan <- err
							return
						}
						var ceErr *connectionEstablishedError
						if errors.As(err, &ceErr) {
							relayBackoff = c.reconnectDelay
						}
						c.batchLogger.log("retry_error", c.threads, func(count, total int) {
							c.log.Warn().Err(err).Msgf("Connection error, waiting %s before retrying%s", relayBackoff, formatBatchProgressSuffix(count, total))
						})
						if !waitForReconnect(ctx, relayBackoff) {
							return
						}
						if !errors.As(err, &ceErr) {
							relayBackoff = expBackoff(relayBackoff, 1.5, 10*time.Minute)
						}
					} else {
						relayBackoff = c.reconnectDelay
					}
				}
			}
		}(i)
	}

	// Wait for all goroutines to finish or first error
	go func() {
		wg.Wait()
		close(errChan)
	}()

	select {
	case err := <-errChan:
		return err
	case <-c.failure.done:
		return c.failure.err
	}
}

func waitForReconnect(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// messageDispatcher handles global WebSocket message dispatching
func (c *LinkSocksClient) messageDispatcher(ctx context.Context, ws *WSConn) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
			msg, version, err := ws.ReadMessageWithVersion()
			if err != nil {
				return err
			}
			c.directMu.Lock()
			c.remoteProtocolVersion = version
			c.directMu.Unlock()

			c.relay.logMessage(msg, "recv", ws.Label())

			switch m := msg.(type) {
			case DirectCapabilitiesMessage:
				c.handleDirectCapabilities(m)

			case DirectRendezvousMessage:
				c.handleDirectRendezvous(m)

			case DirectSealedMessage:
				c.handleDirectSealed(ctx, m)

			case DirectStatusMessage:
				c.handleDirectStatus(ctx, m)

			case UnknownMessage:
				c.log.Trace().Int("binary_type", int(m.BinaryType)).Msg("Dropped unknown binary message")

			case DataMessage:
				c.deliverDataMessageUntilWithTimeout(m, nil, sharedDispatcherBackpressureWait)

			case ChannelBindMessage:
				// The relay uses this message to establish the peer mapping.

			case ChannelDataAckMessage:
				if channel, ok := c.relay.logicalChannel(m.ChannelID); ok {
					channel.acknowledge(m.Sequence)
				}

			case ChannelMigrateMessage:
				ack := ChannelMigrateAckMessage{ChannelID: m.ChannelID, Success: false, Error: "unknown channel"}
				if channel, ok := c.relay.logicalChannel(m.ChannelID); ok {
					if !channel.migrationEnabled() {
						continue
					}
					if err := channel.switchToRelay(); err == nil {
						ack.Success = true
						ack.Error = ""
						if writer := channel.currentWriter(); writer != nil {
							_ = writer.WriteMessage(ack)
							continue
						}
					}
				}
				_ = ws.WriteMessage(ack)

			case ChannelMigrateAckMessage:
				if channel, ok := c.relay.logicalChannel(m.ChannelID); ok && channel.migrationEnabled() && !m.Success {
					_ = c.handleDirectChannelFailure(m.ChannelID, m.Error)
				}

			case ConnectMessage:
				if c.reverse {
					if protocolMajor(c.protocolVersion) == protocolMajor(ProtocolVersionV2) {
						// A V2 provider only dials for sealed requests; a
						// plaintext Connect means the peer or relay is not
						// V2, and acting on it would silently downgrade.
						c.log.Warn().Str("channel_id", m.ChannelID.String()).Msg("Refusing plaintext connect on a V2 provider")
						_ = ws.WriteMessage(DisconnectMessage{ChannelID: m.ChannelID, Error: "protocol v2 requires an encrypted channel"})
						continue
					}
					queue, ok := c.relay.messageQueues.Load(m.ChannelID)
					if !ok {
						msgChan := make(chan BaseMessage, channelMessageQueueSize)
						c.relay.messageQueues.Store(m.ChannelID, msgChan)
						queue = msgChan
					}
					go func() {
						if err := c.relay.HandleNetworkConnection(context.Background(), newClientRelayWriter(c), m); err != nil && !errors.Is(err, context.Canceled) {
							c.log.Debug().Err(err).Msg("Error handling network connection")
						}
					}()
					c.relay.flushOrphanData(m.ChannelID, queue.(chan BaseMessage))
				}
			case ConnectResponseMessage:
				if c.relay.option.FastOpen {
					if m.Success {
						c.relay.SetConnectionSuccess(m.ChannelID)
					} else {
						c.relay.disconnectChannel(m.ChannelID)
					}
				} else if queue, ok := c.relay.messageQueues.Load(m.ChannelID); ok {
					err := enqueueChannelMessageWithTimeout(queue.(chan BaseMessage), m, sharedDispatcherBackpressureWait, nil, c.relay.done)
					if errors.Is(err, errChannelQueueBackpressure) || errors.Is(err, errChannelQueueUnavailable) {
						c.log.Warn().Str("channel_id", m.ChannelID.String()).Msg("Connect response queue remained full")
						c.relay.terminateChannelBackpressure(m.ChannelID, err.Error())
					}
				}

			case DisconnectMessage:
				if m.CloseWrite {
					if c.relay.secure != nil && c.relay.secure.has(m.ChannelID) {
						_ = c.relay.secure.deliverControl(m.ChannelID, m)
						continue
					}
					if queue, ok := c.relay.messageQueues.Load(m.ChannelID); ok {
						err := enqueueChannelMessageWithTimeout(queue.(chan BaseMessage), m, sharedDispatcherBackpressureWait, nil, c.relay.done)
						if errors.Is(err, errChannelQueueBackpressure) || errors.Is(err, errChannelQueueUnavailable) {
							c.log.Warn().Str("channel_id", m.ChannelID.String()).Msg("Half-close queue remained full")
							c.relay.terminateChannelBackpressure(m.ChannelID, err.Error())
						}
						continue
					}
					if !c.relay.deliverChannelControlUntil(m.ChannelID, m, ctx.Done()) {
						if ctx.Err() != nil {
							return ctx.Err()
						}
						c.log.Warn().Str("channel_id", m.ChannelID.String()).Msg("Failed to deliver TCP half-close")
						c.relay.disconnectChannel(m.ChannelID)
					}
					continue
				}
				if m.Error != "" {
					c.log.Debug().Str("channel_id", m.ChannelID.String()).Str("reason", m.Error).Msg("Disconnected by remote")
				} else {
					c.log.Debug().Str("channel_id", m.ChannelID.String()).Msg("Disconnected")
				}
				c.handlePeerDisconnect(m)

			case ChannelOpenMessage:
				if c.relay.secure != nil {
					c.relay.secure.acceptChannel(ws, m, nil)
				}

			case SealedMessage:
				if c.relay.secure != nil {
					c.relay.secure.deliver(m.ChannelID, m.Data)
				}

			case ConnectorResponseMessage:
				if queue, ok := c.relay.messageQueues.Load(m.ChannelID); ok {
					if err := enqueueChannelMessageWithTimeout(queue.(chan BaseMessage), m, sharedDispatcherBackpressureWait, nil, c.relay.done); err != nil {
						c.log.Warn().Err(err).Str("channel_id", m.ChannelID.String()).Msg("Failed to deliver connector management response")
						if errors.Is(err, errChannelQueueBackpressure) || errors.Is(err, errChannelQueueUnavailable) {
							c.relay.terminateChannelBackpressure(m.ChannelID, err.Error())
						}
					}
				}

			case LogMessage:
				if m.Level == LogLevelTrace && strings.HasPrefix(m.Msg, ProviderLivenessProbe) {
					pongInfo, marshalErr := json.Marshal(struct {
						Version string `json:"version"`
					}{Version: Version})
					if marshalErr != nil {
						return marshalErr
					}
					response := LogMessage{
						Level: LogLevelTrace,
						Msg:   ProviderLivenessPong + string(pongInfo),
					}
					c.relay.logMessage(response, "send", ws.Label())
					if err := ws.WriteMessage(response); err != nil {
						return err
					}
					continue
				}

				// Handle log message by outputting to server logs
				switch m.Level {
				case LogLevelTrace:
					c.log.Trace().Str("client", ws.Label()).Msg(m.Msg)
				case LogLevelDebug:
					c.log.Debug().Str("client", ws.Label()).Msg(m.Msg)
				case LogLevelInfo:
					c.log.Info().Str("client", ws.Label()).Msg(m.Msg)
				case LogLevelWarn:
					c.log.Warn().Str("client", ws.Label()).Msg(m.Msg)
				case LogLevelError:
					c.log.Error().Str("client", ws.Label()).Msg(m.Msg)
				default:
					c.log.Debug().Str("client", ws.Label()).Str("level", m.Level).Msg(m.Msg)
				}

			case PartnersMessage:
				c.handlePartners(m)

			default:
				c.log.Warn().Str("type", msg.GetType()).Msg("Received unknown message type, dropping message")
			}
		}
	}
}

func (c *LinkSocksClient) directClientHello() LogMessage {
	return LogMessage{
		Level: LogLevelDebug,
		Msg: fmt.Sprintf("%sdirect_signaling=1;protocol_version=0x%02X;session_id=%s",
			DirectClientHelloPrefix, c.protocolVersion, c.directLocalSessionID),
	}
}

func (c *LinkSocksClient) handlePartners(m PartnersMessage) {
	c.mu.Lock()
	c.numPartners = m.Count
	c.mu.Unlock()
	c.directMu.Lock()
	selectedDeparted := m.DepartedSessionID != nil && *m.DepartedSessionID == c.directRemoteSessionID
	refresh := c.directPeerSelected && selectedDeparted && m.Count > 0
	if m.Count == 0 || selectedDeparted {
		// Keep the direct transport until a replacement session is selected.
		c.directPeerSelected = false
	}
	c.directMu.Unlock()
	if refresh {
		// Request the relay's cached announcements from the remaining peers.
		if ws := c.getNextWebSocket(); ws != nil {
			if err := ws.WriteMessage(c.directClientHello()); err != nil {
				c.log.Debug().Err(err).Msg("Failed to refresh direct peer announcements")
			}
		}
	}
	c.log.Debug().Int("partners", m.Count).Msg("Updated partners count")
}

// handlePeerDisconnect applies a disconnect coming from the peer or the relay
// and tears down any secure session for the channel.
func (c *LinkSocksClient) handlePeerDisconnect(m DisconnectMessage) {
	if c.relay.secure != nil {
		c.relay.secure.close(m.ChannelID)
	}
	c.relay.disconnectChannel(m.ChannelID)
}

// handleSecureConnect starts the provider side of a V2 channel once the
// peer's sealed ConnectMessage has been decrypted. The session doubles as the
// channel writer, so every byte the provider sends from here on is sealed.
func (c *LinkSocksClient) handleSecureConnect(writer MessageWriter, m ConnectMessage) {
	queue, ok := c.relay.messageQueues.Load(m.ChannelID)
	if !ok {
		msgChan := make(chan BaseMessage, channelMessageQueueSize)
		c.relay.messageQueues.Store(m.ChannelID, msgChan)
		queue = msgChan
	}
	go func() {
		if err := c.relay.HandleNetworkConnection(context.Background(), writer, m); err != nil && !errors.Is(err, context.Canceled) {
			c.log.Debug().Err(err).Msg("Error handling secure network connection")
		}
	}()
	c.relay.flushOrphanData(m.ChannelID, queue.(chan BaseMessage))
}

// heartbeatHandler maintains WebSocket connection with periodic pings
func (c *LinkSocksClient) heartbeatHandler(ctx context.Context, ws *WSConn) error {
	// Just send the ping - RTT will be measured when pong is received.
	err := ws.KeepAlive(ctx, defaultPingInterval)
	if errors.Is(err, context.Canceled) {
		return err
	}
	if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway) {
		c.log.Trace().Msg("WebSocket connection closed, stopping heartbeat")
	} else {
		c.log.Debug().Err(err).Msg("Heartbeat error")
	}
	return err
}

// runSocksServer runs local SOCKS5 server
func (c *LinkSocksClient) runSocksServer(ctx context.Context) error {
	c.mu.Lock()
	if c.closed || ctx.Err() != nil {
		c.mu.Unlock()
		return ctx.Err()
	}
	if c.socksListener != nil {
		c.mu.Unlock()
		return nil
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", net.JoinHostPort(c.socksHost, fmt.Sprintf("%d", c.socksPort)))
	if err != nil {
		c.mu.Unlock()
		return fmt.Errorf("failed to start SOCKS server: %w", err)
	}
	c.socksListener = listener
	if c.socksReady == nil {
		c.socksReady = make(chan struct{})
	}
	if c.proxyHandshakeLimiter == nil {
		c.proxyHandshakeLimiter = newProxyHandshakeLimiter(maxConcurrentProxyHandshakes)
	}
	limiter := c.proxyHandshakeLimiter
	select {
	case <-c.socksReady:
	default:
		close(c.socksReady)
	}
	c.mu.Unlock()

	stopClose := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer func() {
		stopClose()
		_ = listener.Close()
		c.mu.Lock()
		if c.socksListener == listener {
			c.socksListener = nil
		}
		c.mu.Unlock()
	}()

	c.log.Info().Str("addr", listener.Addr().String()).Msg("Local proxy server started (SOCKS5 + HTTP)")
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("error accepting local proxy connection: %w", err)
		}
		if ctx.Err() != nil {
			_ = conn.Close()
			return nil
		}
		release, acquired := limiter.tryAcquire()
		if !acquired {
			c.log.Warn().Int("limit", maxConcurrentProxyHandshakes).Msg("Local proxy handshake capacity reached")
			_ = conn.Close()
			continue
		}
		connCtx := withProxyHandshakeLease(ctx, release)
		go func(conn net.Conn, requestCtx context.Context) {
			defer releaseProxyHandshake(requestCtx)
			c.handleSocksRequest(requestCtx, conn)
		}(conn, connCtx)
	}
}

// handleSocksRequest handles incoming local proxy connections.
func (c *LinkSocksClient) handleSocksRequest(ctx context.Context, socksConn net.Conn) {
	defer releaseProxyHandshake(ctx)
	defer socksConn.Close()
	stopClose := context.AfterFunc(ctx, func() { _ = socksConn.Close() })
	defer stopClose()

	if c.directMode == DirectModeDirectOnly {
		c.directMu.Lock()
		refuse := c.directRefuseSocks
		action := c.directOnlyAction
		c.directMu.Unlock()
		if refuse {
			c.log.Warn().Msg("Direct-only failed, refusing local proxy request")
			_ = c.relay.refuseLocalProxyRequest(ctx, socksConn, 0x03)
			return
		}

		c.startDirectQUICAgent(ctx)
		c.directQUICMu.Lock()
		readyCh := c.directQUICReadyCh
		c.directQUICMu.Unlock()

		waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		refuseTicker := time.NewTicker(100 * time.Millisecond)
		defer refuseTicker.Stop()
		for {
			select {
			case <-readyCh:
				c.directQUICMu.Lock()
				currentReadyCh := c.directQUICReadyCh
				plane := c.directQUICPlane
				c.directQUICMu.Unlock()
				if currentReadyCh != readyCh || plane == nil {
					readyCh = nil
					continue
				}
				if !c.directIsUsable(time.Now()) || !c.directQUICIsActive() {
					c.directMu.Lock()
					c.directRefuseSocks = true
					c.directMu.Unlock()
					if action == DirectOnlyActionExit {
						c.reportError(fmt.Errorf("direct-only: direct dataplane not usable"))
						c.Close()
						return
					}
					_ = c.relay.refuseLocalProxyRequest(ctx, socksConn, 0x03)
					return
				}
				w := newDirectQUICDialWriter(ctx, c, plane, "direct-quic")
				if err := c.relay.HandleLocalProxyRequest(ctx, w, socksConn, c.socksUsername, c.socksPassword); err != nil && !errors.Is(err, context.Canceled) {
					if errors.Is(err, io.EOF) {
						c.log.Debug().Err(err).Msg("Error handling local proxy request")
					} else {
						c.log.Warn().Err(err).Msg("Error handling local proxy request")
					}
				}
				return
			case <-refuseTicker.C:
				c.directMu.Lock()
				refuseNow := c.directRefuseSocks
				c.directMu.Unlock()
				if refuseNow {
					c.log.Warn().Msg("Direct-only failed, refusing local proxy request")
					_ = c.relay.refuseLocalProxyRequest(ctx, socksConn, 0x03)
					return
				}
				c.directQUICMu.Lock()
				readyCh = c.directQUICReadyCh
				c.directQUICMu.Unlock()
			case <-waitCtx.Done():
				c.directMu.Lock()
				c.directRefuseSocks = true
				c.directMu.Unlock()
				if action == DirectOnlyActionExit {
					c.reportError(fmt.Errorf("direct-only: timeout waiting for direct dataplane"))
					c.Close()
					return
				}
				_ = c.relay.refuseLocalProxyRequest(ctx, socksConn, 0x03)
				return
			}
		}
	}

	if c.directMode != DirectModeRelayOnly {
		c.startDirectQUICAgent(ctx)
		c.directQUICMu.Lock()
		readyCh := c.directQUICReadyCh
		plane := c.directQUICPlane
		c.directQUICMu.Unlock()
		now := time.Now()
		usable := c.directIsUsable(now)

		select {
		case <-readyCh:
			if usable && plane != nil && c.directQUICIsActive() {
				w := newDirectQUICDialWriter(ctx, c, plane, "direct-quic")
				if err := c.relay.HandleLocalProxyRequest(ctx, w, socksConn, c.socksUsername, c.socksPassword); err != nil && !errors.Is(err, context.Canceled) {
					if errors.Is(err, io.EOF) {
						c.log.Debug().Err(err).Msg("Error handling local proxy request")
					} else {
						c.log.Warn().Err(err).Msg("Error handling local proxy request")
					}
				}
				return
			}
		default:
		}
	}

	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for {
		ws := c.getNextWebSocket()
		if ws != nil {
			if err := c.relay.HandleLocalProxyRequest(ctx, newClientRelayWriter(c), socksConn, c.socksUsername, c.socksPassword); err != nil && !errors.Is(err, context.Canceled) {
				if errors.Is(err, io.EOF) {
					c.log.Debug().Err(err).Msg("Error handling local proxy request")
				} else {
					c.log.Warn().Err(err).Msg("Error handling local proxy request")
				}
			}
			return
		}

		connectedCh := c.ConnectedChan()
		select {
		case <-ctx.Done():
			c.log.Debug().Msg("Context cancelled while waiting for WebSocket connection")
			_ = c.relay.refuseLocalProxyRequest(ctx, socksConn, 0x03)
			return
		case <-timer.C:
			c.log.Warn().Msg("No valid websockets connection after waiting 10s, refusing local proxy request")
			_ = c.relay.refuseLocalProxyRequest(ctx, socksConn, 0x03)
			return
		case <-connectedCh:
		}
	}
}

// DisconnectWebSockets closes all current WebSocket links without stopping the
// client, so established channels can be observed surviving a link drop and
// resuming on reconnect. Intended for tests and diagnostics.
func (c *LinkSocksClient) DisconnectWebSockets() {
	c.mu.Lock()
	conns := make([]*WSConn, 0, len(c.websockets))
	for _, ws := range c.websockets {
		if ws != nil {
			conns = append(conns, ws)
		}
	}
	c.mu.Unlock()
	for _, ws := range conns {
		if err := ws.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			c.log.Warn().Err(err).Msg("Error closing WebSocket connection")
		}
	}
}

// Close gracefully shuts down the LinkSocksClient
func (c *LinkSocksClient) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()

	// Check if already closed
	if c.closed {
		return
	}
	c.closed = true
	if c.cancelFunc != nil {
		c.cancelFunc()
		c.cancelFunc = nil
	}
	c.setConnectionStatus(false)

	// Close relay if it exists
	if c.relay != nil {
		c.relay.Close()
	}

	// Close direct QUIC components if they exist
	c.directQUICMu.Lock()
	plane := c.directQUICPlane
	mgr := c.directQUICManager
	c.directQUICPlane = nil
	c.directQUICManager = nil
	c.directQUICMu.Unlock()
	if plane != nil {
		_ = plane.Close()
	}
	if mgr != nil {
		_ = mgr.Close()
	}
	// Close SOCKS listener if it exists
	if c.socksListener != nil {
		if err := c.socksListener.Close(); err != nil {
			c.log.Warn().Err(err).Msg("Error closing SOCKS listener")
		}
		c.socksListener = nil
	}

	// Close WebSocket connections
	if c.websockets != nil {
		for _, ws := range c.websockets {
			if ws != nil {
				if err := ws.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
					c.log.Warn().Err(err).Msg("Error closing WebSocket connection")
				}
			}
		}
		c.websockets = nil
	}

	c.log.Info().Msg("Client stopped")
}

// AddConnector sends a request to add a new connector token and waits for response.
// This function is only available in reverse proxy mode. The token is
// registered literally, which the relay can read; use AddConnectorSecret when
// the connector should authenticate the channel end to end.
func (c *LinkSocksClient) AddConnector(connectorToken string) (string, error) {
	c.connectorManageMu.Lock()
	defer c.connectorManageMu.Unlock()
	registered, err := c.addConnectorToken(connectorToken)
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	c.connectorTokens[registered] = struct{}{}
	c.mu.Unlock()
	return registered, nil
}

// AddConnectorSecret registers a connector token as a shared secret with the
// relay: the relay stores only a derived handle, while this client keeps the
// end-to-end key that authenticates sealed channels opened with the token.
// An empty secret generates a fresh one locally and returns it; the relay is
// never asked to generate it. The returned value is the secret to hand to
// connectors, and it is never sent to the relay.
func (c *LinkSocksClient) AddConnectorSecret(secret string) (string, error) {
	c.connectorManageMu.Lock()
	defer c.connectorManageMu.Unlock()
	if secret == "" {
		generated, err := generateConnectorSecret()
		if err != nil {
			return "", err
		}
		secret = generated
	}
	handle := deriveConnectorTokenID(secret)
	psk := deriveConnectorPSK(secret)
	if handle == "" || len(psk) == 0 {
		return "", errors.New("connector secret: derivation failed")
	}
	if _, err := c.addConnectorToken(handle); err != nil {
		return "", err
	}
	c.connectorKeysMu.Lock()
	c.connectorKeys[handle] = psk
	c.connectorKeysMu.Unlock()
	c.mu.Lock()
	c.connectorSecrets[secret] = struct{}{}
	c.mu.Unlock()
	return secret, nil
}

// ownConnectorPSK returns the end-to-end key of this client's connector-token
// secret, or nil when the client was not configured with one.
func (c *LinkSocksClient) ownConnectorPSK() []byte {
	return c.connectorPSK
}

// connectorTokenHandle returns the relay-visible handle derived from this
// client's connector-token secret.
func (c *LinkSocksClient) connectorTokenHandle() string {
	return c.connectorTokenID
}

// connectorAuthKey resolves the end-to-end key registered for a relay handle,
// used by the provider side to verify a channel's authentication proof.
func (c *LinkSocksClient) connectorAuthKey(tokenID string) []byte {
	if tokenID == "" {
		return nil
	}
	c.connectorKeysMu.Lock()
	defer c.connectorKeysMu.Unlock()
	key := c.connectorKeys[tokenID]
	if len(key) == 0 {
		return nil
	}
	return append([]byte(nil), key...)
}

// addConnectorToken performs the relay registration round trip for one token
// handle. Callers decide what to remember locally.
func (c *LinkSocksClient) addConnectorToken(connectorToken string) (string, error) {
	if !c.reverse {
		return "", errors.New("add connector is only available in reverse proxy mode")
	}

	ws := c.getNextWebSocket()
	if ws == nil {
		return "", errors.New("client not connected")
	}

	channelID := uuid.New()
	msg := ConnectorMessage{
		Operation:      "add",
		ChannelID:      channelID,
		ConnectorToken: connectorToken,
	}

	// Create response channel
	respChan := make(chan BaseMessage, 1)
	c.relay.messageQueues.Store(channelID, respChan)
	defer c.relay.messageQueues.Delete(channelID)

	// Send request
	c.relay.logMessage(msg, "send", ws.Label())
	if err := ws.WriteMessage(msg); err != nil {
		return "", fmt.Errorf("failed to send connector request: %w", err)
	}

	// Wait for response with timeout
	select {
	case resp := <-respChan:
		connResp, ok := resp.(ConnectorResponseMessage)
		if !ok {
			return "", errors.New("unexpected message type for connector response")
		}
		if !connResp.Success {
			return "", fmt.Errorf("connector request failed: %s", connResp.Error)
		}
		return connResp.ConnectorToken, nil
	case <-c.relay.done:
		return "", errors.New("client closed while waiting for connector response")
	case <-time.After(10 * time.Second):
		return "", errors.New("timeout waiting for connector response")
	}
}

func (c *LinkSocksClient) replayConnectorTokens() {
	c.mu.RLock()
	tokens := make([]string, 0, len(c.connectorTokens))
	for token := range c.connectorTokens {
		tokens = append(tokens, token)
	}
	secrets := make([]string, 0, len(c.connectorSecrets))
	for secret := range c.connectorSecrets {
		secrets = append(secrets, secret)
	}
	c.mu.RUnlock()

	for _, token := range tokens {
		c.connectorManageMu.Lock()
		c.mu.RLock()
		_, registered := c.connectorTokens[token]
		c.mu.RUnlock()
		if registered {
			if _, err := c.addConnectorToken(token); err != nil {
				c.log.Warn().Err(err).Str("connector_token", token).Msg("Failed to replay connector token")
			}
		}
		c.connectorManageMu.Unlock()
	}
	for _, secret := range secrets {
		c.connectorManageMu.Lock()
		c.mu.RLock()
		_, registered := c.connectorSecrets[secret]
		c.mu.RUnlock()
		if registered {
			handle := deriveConnectorTokenID(secret)
			if _, err := c.addConnectorToken(handle); err != nil {
				c.log.Warn().Err(err).Str("connector_token", handle).Msg("Failed to replay connector secret")
			}
		}
		c.connectorManageMu.Unlock()
	}
}

// RemoveConnector removes a connector registered by this client. It accepts the
// original token, the original shared secret, or its relay-visible handle.
func (c *LinkSocksClient) RemoveConnector(connectorToken string) error {
	if !c.reverse {
		return errors.New("remove connector is only available in reverse proxy mode")
	}

	c.connectorManageMu.Lock()
	defer c.connectorManageMu.Unlock()

	handle := connectorToken
	c.mu.RLock()
	_, known := c.connectorTokens[connectorToken]
	if _, isSecret := c.connectorSecrets[connectorToken]; isSecret {
		handle = deriveConnectorTokenID(connectorToken)
		known = true
	}
	var secrets []string
	for secret := range c.connectorSecrets {
		if deriveConnectorTokenID(secret) == handle {
			known = true
			secrets = append(secrets, secret)
		}
	}
	c.mu.RUnlock()
	if !known {
		return errors.New("connector token is not registered by this client")
	}

	ws := c.getNextWebSocket()
	if ws == nil {
		return errors.New("client not connected")
	}

	channelID := uuid.New()
	msg := ConnectorMessage{
		Operation:      "remove",
		ChannelID:      channelID,
		ConnectorToken: handle,
	}

	// Create response channel
	respChan := make(chan BaseMessage, 1)
	c.relay.messageQueues.Store(channelID, respChan)
	defer c.relay.messageQueues.Delete(channelID)

	// Send request
	c.relay.logMessage(msg, "send", ws.Label())
	if err := ws.WriteMessage(msg); err != nil {
		return fmt.Errorf("failed to send connector request: %w", err)
	}

	// Wait for response with timeout
	select {
	case resp := <-respChan:
		connResp, ok := resp.(ConnectorResponseMessage)
		if !ok {
			return errors.New("unexpected message type for connector response")
		}
		if !connResp.Success {
			return fmt.Errorf("connector request failed: %s", connResp.Error)
		}
		c.mu.Lock()
		delete(c.connectorTokens, handle)
		for _, secret := range secrets {
			delete(c.connectorSecrets, secret)
		}
		c.mu.Unlock()
		c.connectorKeysMu.Lock()
		delete(c.connectorKeys, handle)
		c.connectorKeysMu.Unlock()
		return nil
	case <-c.relay.done:
		return errors.New("client closed while waiting for connector response")
	case <-time.After(10 * time.Second):
		return errors.New("timeout waiting for connector response")
	}
}

// setConnectionStatus safely handle channel operations
func (c *LinkSocksClient) setConnectionStatus(connected bool) {
	c.connectionMu.Lock()
	defer c.connectionMu.Unlock()

	// Only update if status actually changed
	if c.IsConnected == connected {
		return
	}

	c.IsConnected = connected
	if connected {
		c.directResetUserLog()
	}

	if connected {
		// Reset Connected channel if it was previously closed
		select {
		case <-c.Connected:
			c.Connected = make(chan struct{})
		default:
		}
		close(c.Connected)
		// Reset Disconnected channel
		c.Disconnected = make(chan struct{})
	} else {
		// Reset Connected channel
		c.Connected = make(chan struct{})
		// Reset Disconnected channel if it was previously closed
		select {
		case <-c.Disconnected:
			c.Disconnected = make(chan struct{})
		default:
		}
		close(c.Disconnected)
	}
}

// GetPartnersCount returns the current number of partners
func (c *LinkSocksClient) GetPartnersCount() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.numPartners
}
