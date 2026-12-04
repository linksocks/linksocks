package linksocks

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/quic-go/quic-go"
	"github.com/rs/zerolog"
)

const (
	directQUICHandshakeMagic   uint32 = 0x4C535148 // "LSQH"
	directQUICHandshakeVersion byte   = 1

	directQUICHandshakeTypeHello byte = 1
	directQUICHandshakeTypeAck   byte = 2
)

const directQUICHandshakeLen = 4 + 1 + 1 + 16 + 8 + directProbeMACLen

// defaultDirectQUICHandshakeTimeout bounds a quic-go handshake attempt; the
// peer's listener may start slightly later during a simultaneous double-dial.
const defaultDirectQUICHandshakeTimeout = 2 * time.Second

type directQUICHandshake struct {
	Version   byte
	Type      byte
	SessionID uuid.UUID
	Nonce     [8]byte
	MAC       [directProbeMACLen]byte
}

// directQUICBindingLabel is the RFC 5705 exporter label used to bind the
// authentication handshake to the live QUIC/TLS connection.
const directQUICBindingLabel = "linksocks-direct-auth"

// directQUICConnBinding derives a channel-binding value from the established
// QUIC/TLS session. Both ends of one connection compute the same value, while
// a mediator that terminates two connections (one per peer) gets different
// values. Mixing it into the handshake MAC therefore ties the session-key
// proof to the connection it was received on instead of to a forwarded
// message that a man-in-the-middle could relay.
func directQUICConnBinding(conn *quic.Conn) ([]byte, error) {
	if conn == nil {
		return nil, errors.New("direct quic: missing connection")
	}
	cs := conn.ConnectionState()
	binding, err := cs.TLS.ExportKeyingMaterial(directQUICBindingLabel, nil, 32)
	if err != nil {
		return nil, fmt.Errorf("direct quic: connection binding: %w", err)
	}
	return binding, nil
}

func computeDirectQUICHandshakeMAC(sessionKey []byte, binding []byte, version byte, typ byte, sessionID uuid.UUID, nonce [8]byte) [directProbeMACLen]byte {
	var out [directProbeMACLen]byte
	if len(sessionKey) == 0 {
		return out
	}

	b := make([]byte, 0, 1+1+16+8+len(binding))
	b = append(b, version)
	b = append(b, typ)
	b = append(b, sessionID[:]...)
	b = append(b, nonce[:]...)
	b = append(b, binding...)

	m := hmac.New(sha256.New, sessionKey)
	_, _ = m.Write(b)
	sum := m.Sum(nil)
	copy(out[:], sum[:directProbeMACLen])
	return out
}

func verifyDirectQUICHandshakeMAC(sessionKey []byte, binding []byte, version byte, typ byte, sessionID uuid.UUID, nonce [8]byte, mac [directProbeMACLen]byte) bool {
	if len(sessionKey) == 0 || len(binding) == 0 {
		return false
	}
	expected := computeDirectQUICHandshakeMAC(sessionKey, binding, version, typ, sessionID, nonce)
	return subtle.ConstantTimeCompare(expected[:], mac[:]) == 1
}

func packDirectQUICHandshake(h directQUICHandshake) []byte {
	b := make([]byte, directQUICHandshakeLen)
	binary.BigEndian.PutUint32(b[0:4], directQUICHandshakeMagic)
	b[4] = h.Version
	b[5] = h.Type
	copy(b[6:22], h.SessionID[:])
	copy(b[22:30], h.Nonce[:])
	copy(b[30:30+directProbeMACLen], h.MAC[:])
	return b
}

func parseDirectQUICHandshake(b []byte) (directQUICHandshake, bool) {
	if len(b) < directQUICHandshakeLen {
		return directQUICHandshake{}, false
	}
	if binary.BigEndian.Uint32(b[0:4]) != directQUICHandshakeMagic {
		return directQUICHandshake{}, false
	}
	ver := b[4]
	if ver != directQUICHandshakeVersion {
		return directQUICHandshake{}, false
	}
	typ := b[5]
	if typ != directQUICHandshakeTypeHello && typ != directQUICHandshakeTypeAck {
		return directQUICHandshake{}, false
	}
	var sid uuid.UUID
	copy(sid[:], b[6:22])
	var nonce [8]byte
	copy(nonce[:], b[22:30])
	var mac [directProbeMACLen]byte
	copy(mac[:], b[30:30+directProbeMACLen])
	return directQUICHandshake{Version: ver, Type: typ, SessionID: sid, Nonce: nonce, MAC: mac}, true
}

func newEphemeralDirectQUICTLSConfig() (*tls.Config, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}

	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return nil, err
	}

	now := time.Now()
	tmpl := x509.Certificate{
		SerialNumber: serial,
		NotBefore:    now.Add(-1 * time.Hour),
		NotAfter:     now.Add(24 * time.Hour),

		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}

	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, key.Public(), key)
	if err != nil {
		return nil, err
	}

	cert := tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
	}

	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"linksocks-direct"},
		MinVersion:   tls.VersionTLS13,
	}, nil
}

func newDirectQUICClientTLSConfig() *tls.Config {
	return &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{"linksocks-direct"},
		MinVersion:         tls.VersionTLS13,
		ServerName:         "linksocks",
	}
}

// bindDirectQUICStreamContext extends the handshake context to stream I/O after the QUIC stream is opened.
func bindDirectQUICStreamContext(ctx context.Context, stream *quic.Stream) func() bool {
	if ctx == nil {
		ctx = context.Background()
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = stream.SetDeadline(deadline)
	} else {
		_ = stream.SetDeadline(time.Time{})
	}
	return context.AfterFunc(ctx, func() {
		_ = stream.SetDeadline(time.Now())
	})
}

func directQUICClientAuth(ctx context.Context, conn *quic.Conn, sessionID uuid.UUID, sessionKey []byte) error {
	binding, err := directQUICConnBinding(conn)
	if err != nil {
		return err
	}
	s, err := conn.OpenStreamSync(ctx)
	if err != nil {
		return err
	}
	defer s.Close()
	stopContext := bindDirectQUICStreamContext(ctx, s)
	defer stopContext()

	var nonce [8]byte
	_, _ = rand.Read(nonce[:])
	h := directQUICHandshake{Version: directQUICHandshakeVersion, Type: directQUICHandshakeTypeHello, SessionID: sessionID, Nonce: nonce}
	h.MAC = computeDirectQUICHandshakeMAC(sessionKey, binding, h.Version, h.Type, h.SessionID, h.Nonce)

	if _, err := s.Write(packDirectQUICHandshake(h)); err != nil {
		return err
	}

	buf := make([]byte, directQUICHandshakeLen)
	if _, err := io.ReadFull(s, buf); err != nil {
		return err
	}
	ack, ok := parseDirectQUICHandshake(buf)
	if !ok {
		return errors.New("direct quic: invalid handshake ack")
	}
	if ack.Type != directQUICHandshakeTypeAck {
		return errors.New("direct quic: unexpected handshake type")
	}
	if ack.SessionID != sessionID {
		return errors.New("direct quic: session_id mismatch")
	}
	if ack.Nonce != nonce {
		return errors.New("direct quic: nonce mismatch")
	}
	if !verifyDirectQUICHandshakeMAC(sessionKey, binding, ack.Version, ack.Type, ack.SessionID, ack.Nonce, ack.MAC) {
		return errors.New("direct quic: invalid ack mac")
	}
	return nil
}

func directQUICServerAuth(ctx context.Context, conn *quic.Conn, sessionID uuid.UUID, sessionKey []byte) error {
	binding, err := directQUICConnBinding(conn)
	if err != nil {
		return err
	}
	s, err := conn.AcceptStream(ctx)
	if err != nil {
		return err
	}
	defer s.Close()
	stopContext := bindDirectQUICStreamContext(ctx, s)
	defer stopContext()

	buf := make([]byte, directQUICHandshakeLen)
	if _, err := io.ReadFull(s, buf); err != nil {
		return err
	}
	h, ok := parseDirectQUICHandshake(buf)
	if !ok {
		return errors.New("direct quic: invalid handshake")
	}
	if h.Type != directQUICHandshakeTypeHello {
		return errors.New("direct quic: unexpected handshake type")
	}
	if h.SessionID != sessionID {
		return errors.New("direct quic: session_id mismatch")
	}
	if !verifyDirectQUICHandshakeMAC(sessionKey, binding, h.Version, h.Type, h.SessionID, h.Nonce, h.MAC) {
		return errors.New("direct quic: invalid hello mac")
	}

	ack := directQUICHandshake{Version: directQUICHandshakeVersion, Type: directQUICHandshakeTypeAck, SessionID: sessionID, Nonce: h.Nonce}
	ack.MAC = computeDirectQUICHandshakeMAC(sessionKey, binding, ack.Version, ack.Type, ack.SessionID, ack.Nonce)
	if _, err := s.Write(packDirectQUICHandshake(ack)); err != nil {
		return err
	}
	return nil
}

type DirectQUICManager struct {
	log zerolog.Logger

	packetConn net.PacketConn
	transport  *quic.Transport
	listener   *quic.Listener
	quicConf   *quic.Config
	serverTLS  *tls.Config
	clientTLS  *tls.Config

	sessionID  uuid.UUID
	sessionKey []byte
	ctx        context.Context
	cancel     context.CancelFunc

	connectMu           sync.Mutex
	mu                  sync.Mutex
	active              *quic.Conn
	closed              bool
	releasePacketReader func()
}

func NewDirectQUICManager(conn net.PacketConn, sessionID uuid.UUID, sessionKey []byte, logger zerolog.Logger) (*DirectQUICManager, error) {
	return NewDirectQUICManagerWithHandshakeTimeout(conn, sessionID, sessionKey, logger, defaultDirectQUICHandshakeTimeout)
}

// NewDirectQUICManagerWithHandshakeTimeout is NewDirectQUICManager with a
// configurable quic-go handshake idle timeout. Tests shorten it so recovery
// from a simultaneous double-dial is not dominated by the 2s idempotent
// handshake wait.
func NewDirectQUICManagerWithHandshakeTimeout(conn net.PacketConn, sessionID uuid.UUID, sessionKey []byte, logger zerolog.Logger, handshakeTimeout time.Duration) (*DirectQUICManager, error) {
	if conn == nil {
		return nil, errors.New("direct quic: nil packet conn")
	}
	if logger.GetLevel() == zerolog.NoLevel {
		logger = zerolog.Nop()
	}
	if handshakeTimeout <= 0 {
		handshakeTimeout = defaultDirectQUICHandshakeTimeout
	}
	serverTLS, err := newEphemeralDirectQUICTLSConfig()
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	return &DirectQUICManager{
		log:        logger,
		packetConn: conn,
		sessionID:  sessionID,
		sessionKey: append([]byte(nil), sessionKey...),
		ctx:        ctx,
		cancel:     cancel,
		serverTLS:  serverTLS,
		clientTLS:  newDirectQUICClientTLSConfig(),
		quicConf: &quic.Config{
			HandshakeIdleTimeout: handshakeTimeout,
			MaxIdleTimeout:       30 * time.Second,
			KeepAlivePeriod:      5 * time.Second,
		},
	}, nil
}

func (m *DirectQUICManager) Connect(ctx context.Context, candidates []DirectCandidate, preferAccept bool) (*quic.Conn, error) {
	m.connectMu.Lock()
	defer m.connectMu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errors.New("direct quic: manager closed")
	}
	if m.active != nil {
		c := m.active
		m.mu.Unlock()
		return c, nil
	}
	if m.ctx == nil {
		m.ctx, m.cancel = context.WithCancel(context.Background())
	}
	managerCtx := m.ctx
	m.mu.Unlock()

	if m.sessionID == uuid.Nil {
		return nil, errors.New("direct quic: empty session_id")
	}
	if len(m.sessionKey) == 0 {
		return nil, errors.New("direct quic: empty session_key")
	}

	ctxConn, cancel := context.WithCancel(ctx)
	stopManagerCancel := context.AfterFunc(managerCtx, cancel)
	defer func() {
		stopManagerCancel()
		cancel()
	}()
	connectError := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return errors.New("direct quic: manager closed")
	}

	tr := &quic.Transport{Conn: m.packetConn}
	ln, err := tr.Listen(m.serverTLS, m.quicConf)
	if err != nil {
		_ = tr.Close()
		return nil, err
	}

	m.mu.Lock()
	if m.closed || ctxConn.Err() != nil {
		m.mu.Unlock()
		_ = ln.Close()
		_ = tr.Close()
		return nil, connectError()
	}
	m.transport = tr
	m.listener = ln
	m.mu.Unlock()

	var (
		connMu       sync.Mutex
		dialedConn   *quic.Conn
		acceptedConn *quic.Conn
		dialedOnce   sync.Once
		acceptedOnce sync.Once
		dialedDone   = make(chan struct{})
		acceptedDone = make(chan struct{})
	)

	closePendingConnections := func() {
		connMu.Lock()
		dialed := dialedConn
		accepted := acceptedConn
		dialedConn = nil
		acceptedConn = nil
		connMu.Unlock()
		if dialed != nil {
			_ = dialed.CloseWithError(0, "manager closed")
		}
		if accepted != nil && accepted != dialed {
			_ = accepted.CloseWithError(0, "manager closed")
		}
	}

	trackDialed := func(c *quic.Conn) {
		connMu.Lock()
		defer connMu.Unlock()
		if ctxConn.Err() != nil {
			_ = c.CloseWithError(0, "manager closed")
			return
		}
		if dialedConn != nil {
			_ = c.CloseWithError(0, "duplicate")
			return
		}
		dialedConn = c
		dialedOnce.Do(func() { close(dialedDone) })
	}

	trackAccepted := func(c *quic.Conn) {
		connMu.Lock()
		defer connMu.Unlock()
		if ctxConn.Err() != nil {
			_ = c.CloseWithError(0, "manager closed")
			return
		}
		if acceptedConn != nil {
			_ = c.CloseWithError(0, "duplicate")
			return
		}
		acceptedConn = c
		acceptedOnce.Do(func() { close(acceptedDone) })
	}
	go func() {
		for {
			c, err := ln.Accept(ctxConn)
			if err != nil {
				return
			}
			go func(conn *quic.Conn) {
				authCtx, cancelAuth := context.WithTimeout(ctxConn, 2*time.Second)
				err := directQUICServerAuth(authCtx, conn, m.sessionID, m.sessionKey)
				cancelAuth()
				if err != nil {
					_ = conn.CloseWithError(0, "auth failed")
					return
				}
				trackAccepted(conn)
			}(c)
		}
	}()

	dialCount := 0
	for _, cand := range candidates {
		if cand.Addr == "" || cand.Port <= 0 {
			continue
		}
		addr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(cand.Addr, fmt.Sprintf("%d", cand.Port)))
		if err != nil {
			continue
		}
		dialCount++
		go func(raddr net.Addr) {
			dialCtx, cancelDial := context.WithTimeout(ctxConn, 3*time.Second)
			c, err := tr.Dial(dialCtx, raddr, m.clientTLS, m.quicConf)
			cancelDial()
			if err != nil {
				return
			}
			authCtx, cancelAuth := context.WithTimeout(ctxConn, 2*time.Second)
			err = directQUICClientAuth(authCtx, c, m.sessionID, m.sessionKey)
			cancelAuth()
			if err != nil {
				_ = c.CloseWithError(0, "auth failed")
				return
			}
			trackDialed(c)
		}(addr)
	}

	// No candidates to dial — accept only.
	if dialCount == 0 {
		select {
		case <-acceptedDone:
			m.mu.Lock()
			if m.closed || ctxConn.Err() != nil {
				m.mu.Unlock()
				closePendingConnections()
				m.Close()
				return nil, connectError()
			}
			m.active = acceptedConn
			m.mu.Unlock()
			_ = ln.Close()
			return acceptedConn, nil
		case <-ctxConn.Done():
			closePendingConnections()
			m.Close()
			return nil, connectError()
		}
	}

	selectConnection := func(c *quic.Conn, isAccepted bool) (*quic.Conn, error) {
		done := make(chan struct{})
		go func() {
			if isAccepted {
				select {
				case <-dialedDone:
				case <-done:
					return
				}
				connMu.Lock()
				dc := dialedConn
				connMu.Unlock()
				if dc != nil {
					_ = dc.CloseWithError(0, "superseded")
				}
			} else {
				select {
				case <-acceptedDone:
				case <-done:
					return
				}
				connMu.Lock()
				ac := acceptedConn
				connMu.Unlock()
				if ac != nil {
					_ = ac.CloseWithError(0, "superseded")
				}
			}
		}()

		m.mu.Lock()
		if m.closed || ctxConn.Err() != nil {
			m.mu.Unlock()
			_ = c.CloseWithError(0, "manager closed")
			close(done)
			closePendingConnections()
			return nil, connectError()
		}
		m.active = c
		m.mu.Unlock()
		_ = ln.Close()
		close(done)
		return c, nil
	}

	if preferAccept {
		select {
		case <-acceptedDone:
			return selectConnection(acceptedConn, true)
		case <-dialedDone:
			select {
			case <-acceptedDone:
				_ = dialedConn.CloseWithError(0, "superseded")
				return selectConnection(acceptedConn, true)
			case <-time.After(500 * time.Millisecond):
				return selectConnection(dialedConn, false)
			case <-ctxConn.Done():
				closePendingConnections()
				m.Close()
				return nil, connectError()
			}
		case <-ctxConn.Done():
			closePendingConnections()
			m.Close()
			return nil, connectError()
		}
	}

	select {
	case <-dialedDone:
		return selectConnection(dialedConn, false)
	case <-acceptedDone:
		select {
		case <-dialedDone:
			_ = acceptedConn.CloseWithError(0, "superseded")
			return selectConnection(dialedConn, false)
		case <-time.After(500 * time.Millisecond):
			return selectConnection(acceptedConn, true)
		case <-ctxConn.Done():
			closePendingConnections()
			m.Close()
			return nil, connectError()
		}
	case <-ctxConn.Done():
		closePendingConnections()
		m.Close()
		return nil, connectError()
	}
}
func (m *DirectQUICManager) Active() *quic.Conn {
	m.mu.Lock()
	c := m.active
	m.mu.Unlock()
	if c == nil {
		return nil
	}
	// Treat closed connections as inactive so callers can reconnect.
	select {
	case <-c.Context().Done():
		return nil
	default:
		return c
	}
}

func (m *DirectQUICManager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	cancel := m.cancel
	ln := m.listener
	tr := m.transport
	c := m.active
	release := m.releasePacketReader
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if release != nil {
		defer release()
	}
	if c != nil {
		_ = c.CloseWithError(0, "closing")
	}
	if ln != nil {
		_ = ln.Close()
	}
	if tr != nil {
		return tr.Close()
	}
	return nil
}
