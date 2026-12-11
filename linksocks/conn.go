package linksocks

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rs/zerolog"
)

const (
	MaxWebSocketMessageSize   = 32 * 1024 * 1024 // 32MB web publishing message limit
	MaxChannelDataSize        = 1024 * 1024      // 1MB maximum channel payload
	maxSealedChannelFrameSize = MaxChannelDataSize + 1024
	maxChannelFrameSize       = MaxChannelDataSize + 2048
	// defaultWriteTimeout bounds a single WebSocket write so a half-open
	// link cannot block a dispatcher or forwarding loop forever.
	defaultWriteTimeout = 60 * time.Second
	// defaultPingInterval is how often a link sends a keepalive ping.
	defaultPingInterval = 30 * time.Second
	// readTimeout bounds silence between inbound frames.
	readTimeout = 2 * defaultPingInterval
	// connStaleAfter bounds how long a link may go without a pong.
	connStaleAfter = 3 * defaultPingInterval
)

// WSConn wraps a websocket.Conn with mutex protection
type WSConn struct {
	conn *websocket.Conn
	mu   sync.Mutex

	// protocolVersion is the version stamped on frames sent over this link.
	// It defaults to the build's generation and is switched to the peer's
	// generation once the first frame identifies it, so one relay process can
	// answer V1 and V2 connections on their own generation.
	protocolVersion  atomic.Int32
	peerCapabilities atomic.Uint32

	// All timestamps are unix-millis stored atomically.
	pingSentMillis int64 // when the last ping was sent
	lastPongMillis int64 // when the last pong arrived; zero means never
	rttNS          int64 // last measured RTT in nanoseconds

	pingMu        sync.Mutex
	pingSequence  uint64
	heartbeatID   string
	heartbeatSent time.Time
	probes        map[string]*latencyProbe

	// Set once, before the server publishes the authenticated link.
	serverPrincipal *serverChannelPrincipal

	label    string
	clientIP string
}

type latencyProbe struct {
	sent   time.Time
	result chan time.Duration
}

// SetProtocolVersion switches the generation stamped on outgoing frames.
func (c *WSConn) SetProtocolVersion(v byte) {
	c.protocolVersion.Store(int32(v))
}

// ProtocolVersion returns the generation stamped on outgoing frames.
func (c *WSConn) ProtocolVersion() byte {
	return byte(c.protocolVersion.Load())
}

func (c *WSConn) SetPeerCapabilities(capabilities uint32) {
	c.peerCapabilities.Store(capabilities)
}

func (c *WSConn) PeerCapabilities() uint32 {
	return c.peerCapabilities.Load()
}

// isStale reports whether the link has been silent long enough to be treated
// as dead, even though it may still be registered as online.
func (c *WSConn) isStale(now time.Time) bool {
	lastPong := atomic.LoadInt64(&c.lastPongMillis)
	if lastPong != 0 {
		return now.Sub(time.UnixMilli(lastPong)) > connStaleAfter
	}
	// No pong has ever arrived. The link is stale only if a ping has already
	// gone unanswered for the stale window; a fresh link that never had a
	// ping round yet must not be treated as dead. (time.UnixMilli(0) is not
	// the zero time, so comparing it directly would mark every fresh link
	// stale.)
	lastPing := atomic.LoadInt64(&c.pingSentMillis)
	return lastPing != 0 && now.Sub(time.UnixMilli(lastPing)) > connStaleAfter
}

func (c *WSConn) Label() string {
	return c.label
}

func (c *WSConn) setLabel(label string) {
	c.label = label
}

// GetClientIP returns the client IP address
func (c *WSConn) GetClientIP() string {
	return c.clientIP
}

// SetClientIPFromRequest extracts and sets the client IP from HTTP request
func (c *WSConn) SetClientIPFromRequest(r *http.Request) {
	c.clientIP = getClientIPFromRequest(r)
}

// getClientIPFromRequest extracts client IP from HTTP request
func getClientIPFromRequest(r *http.Request) string {
	// Check CF-Connecting-IP header first
	if ip := r.Header.Get("CF-Connecting-IP"); ip != "" {
		return ip
	}

	// Check X-Forwarded-For header
	if ip := r.Header.Get("X-Forwarded-For"); ip != "" {
		// X-Forwarded-For can contain multiple IPs, take the first one
		if idx := strings.Index(ip, ","); idx != -1 {
			return strings.TrimSpace(ip[:idx])
		}
		return strings.TrimSpace(ip)
	}

	// Get the remote address
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return ip
}

// NewWSConn creates a new mutex-protected websocket connection
func NewWSConn(conn *websocket.Conn, label string, logger zerolog.Logger) *WSConn {
	wsConn := &WSConn{
		conn:  conn,
		label: label,
	}
	wsConn.protocolVersion.Store(int32(ProtocolVersion))

	// Channel links carry bounded protocol frames; web publishing uses its own connection limit.
	conn.SetReadLimit(maxChannelFrameSize)
	wsConn.armReadDeadline()
	// Install the pong handler once, before the read loop starts.
	conn.SetPongHandler(func(payload string) error {
		now := time.Now()
		wsConn.pingMu.Lock()
		var sent time.Time
		var probe *latencyProbe
		if payload != "" && payload == wsConn.heartbeatID {
			sent = wsConn.heartbeatSent
			wsConn.heartbeatID = ""
		} else if probe = wsConn.probes[payload]; probe != nil {
			sent = probe.sent
			delete(wsConn.probes, payload)
		}
		if !sent.IsZero() {
			rtt := now.Sub(sent)
			atomic.StoreInt64(&wsConn.lastPongMillis, now.UnixMilli())
			atomic.StoreInt64(&wsConn.rttNS, int64(rtt))
			if probe != nil {
				probe.result <- rtt / 2
			}
			logger.Trace().Int64("rtt_ms", rtt.Milliseconds()).Msg("WebSocket pong received, RTT measured")
		}
		wsConn.pingMu.Unlock()
		wsConn.armReadDeadline()
		return nil
	})

	return wsConn
}

// armReadDeadline re-arms the read deadline; any incoming frame (data or
// control) keeps the connection alive while a silent one expires.
func (c *WSConn) armReadDeadline() {
	c.conn.SetReadDeadline(time.Now().Add(readTimeout))
}

// TouchReadDeadline re-arms the read deadline after a received frame.
func (c *WSConn) TouchReadDeadline() {
	c.armReadDeadline()
}

// Ping sends a WebSocket ping and records the send time so the pong handler
// can measure the round-trip time.
func (c *WSConn) Ping() error {
	_, err := c.sendPing(nil)
	return err
}

func (c *WSConn) sendPing(probe *latencyProbe) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.pingMu.Lock()
	c.pingSequence++
	id := strconv.FormatUint(c.pingSequence, 10)
	now := time.Now()
	if probe == nil {
		c.heartbeatID = id
		c.heartbeatSent = now
	} else {
		if c.probes == nil {
			c.probes = make(map[string]*latencyProbe)
		}
		probe.sent = now
		c.probes[id] = probe
	}
	atomic.StoreInt64(&c.pingSentMillis, now.UnixMilli())
	c.pingMu.Unlock()

	if err := c.conn.WriteControl(websocket.PingMessage, []byte(id), now.Add(10*time.Second)); err != nil {
		c.pingMu.Lock()
		if c.heartbeatID == id {
			c.heartbeatID = ""
		}
		delete(c.probes, id)
		c.pingMu.Unlock()
		return "", err
	}
	return id, nil
}

// KeepAlive pings the peer at a fixed interval until ctx is done or a ping
// fails, so a half-open link is detected and cleaned up.
func (c *WSConn) KeepAlive(ctx context.Context, interval time.Duration) error {
	if interval <= 0 {
		interval = defaultPingInterval
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			if err := c.Ping(); err != nil {
				return err
			}
		}
	}
}

// RTT returns the most recently measured round-trip time, or zero if no pong
// has been received yet.
func (c *WSConn) RTT() time.Duration {
	return time.Duration(atomic.LoadInt64(&c.rttNS))
}

// SyncWriteBinary performs a mutex-protected WebSocket binary write with a
// bounded write deadline, so a dead link cannot block callers indefinitely.
func (c *WSConn) SyncWriteBinary(data []byte) error {
	if len(data) > maxChannelFrameSize {
		return errors.New("websocket channel frame exceeds maximum size")
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.conn.SetWriteDeadline(time.Now().Add(defaultWriteTimeout)); err != nil {
		return err
	}
	defer c.conn.SetWriteDeadline(time.Time{})
	return c.conn.WriteMessage(websocket.BinaryMessage, data)
}

// ReadMessage reads a BaseMessage from the websocket connection
func (c *WSConn) ReadMessage() (BaseMessage, error) {
	_, data, err := c.conn.ReadMessage()
	if err != nil {
		return nil, err
	}
	return ParseMessage(data)
}

// ReadMessageWithVersion reads a BaseMessage and returns the peer's protocol version
func (c *WSConn) ReadMessageWithVersion() (BaseMessage, byte, error) {
	_, data, err := c.conn.ReadMessage()
	if err != nil {
		return nil, 0, err
	}
	return ParseMessageWithVersion(data)
}

// WriteMessage writes a BaseMessage to the websocket connection, stamped with
// the generation negotiated on this link.
func (c *WSConn) WriteMessage(msg BaseMessage) error {
	data, err := PackMessageWithVersion(msg, c.ProtocolVersion())
	if err != nil {
		return err
	}
	if err := c.SyncWriteBinary(data); err != nil {
		return &transportDownError{cause: err}
	}
	return nil
}

// SyncWriteControl performs thread-safe control message writes.
func (c *WSConn) SyncWriteControl(messageType int, data []byte, deadline time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn.WriteControl(messageType, data, deadline)
}

// MeasureLatency sends a ping and waits for the pong to measure the
// round-trip time. Returns the one-way latency (RTT/2) or an error on
// timeout or write failure.
func (c *WSConn) MeasureLatency(timeout time.Duration) (time.Duration, error) {
	probe := &latencyProbe{result: make(chan time.Duration, 1)}
	id, err := c.sendPing(probe)
	if err != nil {
		return 0, err
	}
	defer func() {
		c.pingMu.Lock()
		delete(c.probes, id)
		c.pingMu.Unlock()
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case latency := <-probe.result:
		return latency, nil
	case <-timer.C:
		return 0, errors.New("timeout waiting for pong")
	}
}

// Close closes the underlying websocket connection
func (c *WSConn) Close() error {
	return c.conn.Close()
}
