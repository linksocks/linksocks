package linksocks

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/flynn/noise"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
)

// secure_channel.go implements the protocol V2 end-to-end encrypted channel
// layer.
//
// Two peers run a Noise_XX handshake directly between themselves, carried
// through the relay as opaque SealedMessage frames. Every payload exchanged
// afterwards (the ConnectMessage with the destination address, DataMessages,
// peer decisions) travels inside the resulting cipher states, so the relay
// only ever sees channel IDs and ciphertext lengths.
//
// The initiator is whichever side holds the local proxy entry for a channel:
// a connector client, or the relay itself when it hosts the entry for a
// server-side proxy port. The responder is always the provider that dials.
//
// Channel teardown is deliberately kept outside the cipher: DisconnectMessage
// frames stay plaintext so the relay can release the channel binding and
// forward the close to the peer. A channel ID and the fact that it closed are
// routing metadata, not payload.
//
// Direct mode is available on V2 channels: the rendezvous and candidate
// exchange travels inside DirectSealedMessage envelopes, and when the pairing
// is backed by a connector-token secret that secret is mixed into the direct
// key material so a relay cannot impersonate either peer's direct endpoint.

const (
	// secureNoisePattern fixes the handshake pattern both peers must use.
	secureNoisePattern = "Noise_XX_25519_ChaChaPoly_SHA256"
	// secureInboundQueue bounds buffered ciphertext frames before the client
	// read loop applies backpressure.
	secureInboundQueue = channelMessageQueueSize
	// secureHandshakeStepTimeout bounds waiting for one handshake frame.
	secureHandshakeStepTimeout = 30 * time.Second
	// sealedClaimWait bounds how long a sealed frame waits for the
	// ChannelOpen that creates its session when a client spreads the two
	// messages over different links.
	sealedClaimWait = 750 * time.Millisecond
	// secureWarmPoolSize is how many established channels a client keeps
	// ready. A new proxy connection takes one of them, so the handshake that
	// costs a round trip happens while the client is idle instead of while a
	// request waits.
	secureWarmPoolSize = 2
	// secureWarmTTL bounds how long a prepared channel is offered to new
	// connections. A stale entry (provider restarted, relay-side channel
	// expired) must be discarded rather than handed to a request, so the
	// window stays short.
	secureWarmTTL = 10 * time.Second
	// secureWarmConnectTimeout closes a responder that never receives the
	// connect request which turns a prepared channel into a real one, so an
	// unclaimed channel cannot hold relay and provider state forever.
	secureWarmConnectTimeout = 60 * time.Second
	// secureAuthTimeout bounds how long the connector side waits for the
	// peer's proof of the connector-token secret before failing the channel.
	// A provider that cannot prove the secret must never receive the
	// destination or payload.
	secureAuthTimeout = 30 * time.Second
)

var errSecureSessionClosed = errors.New("secure channel: session closed")

// errChannelAuthFailed reports that a peer's channel authentication proof did
// not verify against the connector-token secret.
var errChannelAuthFailed = errors.New("secure channel auth: proof did not verify")

func newSecureCipherSuite() noise.CipherSuite {
	return noise.NewCipherSuite(noise.DH25519, noise.CipherChaChaPoly, noise.HashSHA256)
}

// secureHub owns every secure channel of one relay and bridges raw frames
// arriving from the transport to the per-channel sessions.
type secureHub struct {
	// client is set on client-side relays and nil on the server relay, where
	// only the initiator role is used for server-side proxy entries.
	client   *LinkSocksClient
	relay    *Relay
	log      zerolog.Logger
	sessions sync.Map // channelID -> *secureSession

	// waiters holds callers blocked in awaitChannel until a session for the
	// channel is registered, so a frame whose ChannelOpen is still in flight
	// on another link is not misrouted.
	waitersMu sync.Mutex
	waiters   map[uuid.UUID][]chan struct{}

	// warm holds established channels no connection has claimed yet, and
	// warming single-flights the background refill that keeps it stocked.
	warmMu  sync.Mutex
	warm    []*warmChannel
	warming bool
	closed  bool
}

// warmChannel is one prepared channel: the session, the queue its decrypted
// frames land in, and the link the relay bound it to.
type warmChannel struct {
	channelID uuid.UUID
	queue     chan BaseMessage
	session   *secureSession
	link      *WSConn
	createdAt time.Time
}

// usable reports whether a prepared channel can still be handed to a new
// connection: inside its TTL, on a link that is still connected, and with its
// session established and open.
func (w *warmChannel) usable(c *LinkSocksClient, now time.Time) bool {
	if now.Sub(w.createdAt) > secureWarmTTL {
		return false
	}
	if w.link == nil || !c.hasWebSocket(w.link) {
		return false
	}
	w.session.mu.Lock()
	defer w.session.mu.Unlock()
	return w.session.established && !w.session.closed
}

func newClientSecureHub(c *LinkSocksClient) *secureHub {
	return &secureHub{client: c, relay: c.relay, log: c.log}
}

func newServerSecureHub(r *Relay, log zerolog.Logger) *secureHub {
	return &secureHub{relay: r, log: log}
}

func (h *secureHub) has(channelID uuid.UUID) bool {
	_, ok := h.sessions.Load(channelID)
	return ok
}

func (h *secureHub) session(channelID uuid.UUID) (*secureSession, bool) {
	v, ok := h.sessions.Load(channelID)
	if !ok {
		return nil, false
	}
	return v.(*secureSession), true
}

func (h *secureHub) deliverControl(channelID uuid.UUID, msg BaseMessage) bool {
	session, ok := h.session(channelID)
	if !ok {
		return false
	}
	return session.deliverControl(msg)
}

func (h *secureHub) register(s *secureSession) bool {
	h.warmMu.Lock()
	if h.closed {
		h.warmMu.Unlock()
		s.close(errSecureSessionClosed)
		return false
	}
	// A replacement handshake supersedes the old reader for this channel ID.
	old, replaced := h.sessions.Swap(s.channelID, s)
	h.warmMu.Unlock()
	if replaced {
		previous := old.(*secureSession)
		if previous != s {
			previous.close(errSecureSessionClosed)
		}
	}
	h.wakeWaiters(s.channelID)
	return true
}

func (h *secureHub) closeAll() {
	h.warmMu.Lock()
	h.closed = true
	warm := h.warm
	h.warm = nil
	h.warming = false
	h.warmMu.Unlock()

	h.sessions.Range(func(key, value any) bool {
		h.close(key.(uuid.UUID))
		return true
	})

	h.waitersMu.Lock()
	waiters := h.waiters
	h.waiters = make(map[uuid.UUID][]chan struct{})
	h.waitersMu.Unlock()
	for _, list := range waiters {
		for _, waiter := range list {
			close(waiter)
		}
	}

	for _, entry := range warm {
		if entry.session != nil {
			entry.session.close(errSecureSessionClosed)
		}
		if h.relay != nil {
			h.relay.disconnectChannel(entry.channelID)
		}
	}
}

// awaitChannel waits until a session for the channel is registered. A client
// with several links may send ChannelOpen and the first handshake frame over
// different links; the frame can be dispatched before the open that creates
// the session, so handlers give the session a bounded moment to appear.
func (h *secureHub) awaitChannel(channelID uuid.UUID, timeout time.Duration) bool {
	if h.has(channelID) {
		return true
	}
	waiter := make(chan struct{})
	h.warmMu.Lock()
	if h.closed {
		h.warmMu.Unlock()
		return false
	}
	if h.has(channelID) {
		h.warmMu.Unlock()
		return true
	}
	h.waitersMu.Lock()
	if h.waiters == nil {
		h.waiters = make(map[uuid.UUID][]chan struct{})
	}
	h.waiters[channelID] = append(h.waiters[channelID], waiter)
	h.waitersMu.Unlock()
	h.warmMu.Unlock()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-waiter:
		return h.has(channelID)
	case <-timer.C:
		h.waitersMu.Lock()
		list := h.waiters[channelID]
		for i, w := range list {
			if w == waiter {
				h.waiters[channelID] = append(list[:i], list[i+1:]...)
				break
			}
		}
		if len(h.waiters[channelID]) == 0 {
			delete(h.waiters, channelID)
		}
		h.waitersMu.Unlock()
		// The session may have been registered as the timer fired.
		return h.has(channelID)
	}
}

func (h *secureHub) wakeWaiters(channelID uuid.UUID) {
	h.waitersMu.Lock()
	list := h.waiters[channelID]
	delete(h.waiters, channelID)
	h.waitersMu.Unlock()
	for _, w := range list {
		close(w)
	}
}

// remove drops a session registration if it still points at s, so a session
// being torn down can never unregister a newer one that took its place.
func (h *secureHub) remove(s *secureSession) {
	if h.sessions.CompareAndDelete(s.channelID, s) && h.client == nil {
		h.relay.serverChannelOwners.Delete(s.channelID)
	}
}

// close tears the session for a channel down, if any, and unregisters it.
func (h *secureHub) close(channelID uuid.UUID) {
	if v, ok := h.sessions.LoadAndDelete(channelID); ok {
		v.(*secureSession).close(errSecureSessionClosed)
	}
}

// closeSession removes and closes exactly one session without affecting a replacement for the same channel ID.
func (h *secureHub) closeSession(sess *secureSession, err error) {
	h.remove(sess)
	sess.close(err)
}
func (s *secureSession) terminateForQueueFailure(reason string) {
	if s == nil {
		return
	}
	err := errors.New(reason)
	if s.hub == nil || s.hub.relay == nil {
		s.close(err)
		return
	}
	_ = s.writePlain(DisconnectMessage{ChannelID: s.channelID, Error: reason})
	s.hub.closeSession(s, err)
	s.hub.relay.cleanupChannelState(s.channelID)
}

// switchResumedSession releases the new session if its logical channel closed during the resume handshake.
func (h *secureHub) switchResumedSession(channel *logicalChannel, sess *secureSession) error {
	if err := channel.resumeWithWriter(sess, channelPathRelay); err != nil {
		h.closeSession(sess, err)
		return err
	}
	return nil
}

func (h *secureHub) switchResumedSessionLocked(channel *logicalChannel, sess *secureSession) error {
	if err := channel.resumeWithWriterLocked(sess, channelPathRelay); err != nil {
		h.closeSession(sess, err)
		return err
	}
	return nil
}

// deliver hands one ciphertext frame from the transport to its session.
// Frames for unknown channels are dropped because no session owns them.
func (h *secureHub) deliver(channelID uuid.UUID, data []byte) {
	s, ok := h.session(channelID)
	if !ok {
		h.log.Debug().Str("channel_id", channelID.String()).Msg("Dropped sealed frame for unknown channel")
		return
	}
	if err := s.deliver(data); errors.Is(err, errChannelQueueBackpressure) {
		s.terminateForQueueFailure(err.Error())
	}
}

// openChannel drives the initiator side of one relay channel: it asks the
// relay to bind the channel (ChannelOpenMessage) through the given link,
// performs the handshake with the assigned provider over sealed frames and
// returns the session once the transport keys are ready. Relay refusals
// arrive as plaintext ConnectResponseMessage failures on the channel queue
// and abort the wait.
func (h *secureHub) openChannel(link MessageWriter, channelID uuid.UUID, queue chan BaseMessage) (*secureSession, error) {
	sess, err := h.newSession(link, channelID, true)
	if err != nil {
		return nil, err
	}
	sess.queue = queue
	if !h.register(sess) {
		return nil, errSecureSessionClosed
	}

	open := ChannelOpenMessage{ChannelID: channelID}
	if err := sess.writeWithGrace(func(link MessageWriter) error { return link.WriteMessage(open) }); err != nil {
		h.closeSession(sess, err)
		return nil, err
	}

	go sess.run()

	timer := time.NewTimer(h.relay.option.ConnectTimeout + 10*time.Second)
	defer timer.Stop()
	for {
		select {
		case <-sess.ready:
			if err := sess.awaitChannelAuth(secureAuthTimeout); err != nil {
				h.closeSession(sess, err)
				return nil, err
			}
			return sess, nil
		case <-sess.done:
			return nil, sess.resultErr()
		case msg := <-queue:
			// The relay refuses an open with a plaintext ConnectResponse.
			if resp, ok := msg.(ConnectResponseMessage); ok && !resp.Success {
				reason := resp.Error
				if reason == "" {
					reason = "channel open refused by relay"
				}
				err := errors.New(reason)
				h.closeSession(sess, err)
				return nil, err
			}
			// Nothing else can legitimately precede the handshake; put it
			// back for the connect wait that follows this call.
			select {
			case queue <- msg:
			default:
			}
		case <-timer.C:
			err := errors.New("secure channel handshake timeout")
			h.closeSession(sess, err)
			return nil, err
		}
	}
}

// resumeChannel re-establishes one established channel on the relay after its
// direct transport failed. It opens a fresh sealed session for the same
// channel, asks the peer through it to reuse the connection it already dialed,
// and points the channel at the new session. The caller holds the channel's
// write lock, so the unacknowledged buffer is replayed before any new data.
func (h *secureHub) resumeChannel(channel *logicalChannel) error {
	if h.client == nil {
		return errors.New("secure channel resume: no client side")
	}
	var queue chan BaseMessage
	if v, ok := h.relay.messageQueues.Load(channel.id); ok {
		queue = v.(chan BaseMessage)
	}
	sess, err := h.openChannel(newClientRelayWriter(h.client), channel.id, queue)
	if err != nil {
		return err
	}
	req := channel.requestMessage()
	if req.ChannelID == uuid.Nil {
		req.ChannelID = channel.id
	}
	req.Resume = true
	if err := sess.WriteMessage(req); err != nil {
		h.closeSession(sess, err)
		return err
	}
	h.log.Info().Str("channel_id", channel.id.String()).Msg("Resumed direct channel through the relay")
	return h.switchResumedSessionLocked(channel, sess)
}

func (h *secureHub) newSession(link MessageWriter, channelID uuid.UUID, initiator bool) (*secureSession, error) {
	keypair, err := newSecureCipherSuite().GenerateKeypair(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("secure channel keypair: %w", err)
	}
	hs, err := noise.NewHandshakeState(noise.Config{
		CipherSuite:   newSecureCipherSuite(),
		Pattern:       noise.HandshakeXX,
		Initiator:     initiator,
		StaticKeypair: keypair,
	})
	if err != nil {
		return nil, fmt.Errorf("secure channel handshake: %w", err)
	}
	sess := &secureSession{
		hub:       h,
		link:      link,
		channelID: channelID,
		initiator: initiator,
		log:       h.log.With().Str("channel_id", channelID.String()).Logger(),
		inbound:   make(chan secureInboundFrame, secureInboundQueue),
		ready:     make(chan struct{}),
		done:      make(chan struct{}),
		authWait:  make(chan struct{}),
		hs:        hs,
	}
	// Only the connector side can require a proof: it holds the connector
	// token secret, so it must not send the destination until the provider
	// has proved it knows the same secret.
	if initiator && h.client != nil && len(h.client.ownConnectorPSK()) > 0 {
		sess.authRequired = true
	} else {
		sess.settleAuth(nil)
	}
	return sess, nil
}

// acceptChannel starts the responder side when a ChannelOpen arrives. It
// serves both the provider role (a client dials for the entry peer) and the
// relay-dialer role (the relay dials for a forward client's entry). A resume
// for an unknown channel is answered with a plaintext disconnect so the relay
// tears the stale binding down.
//
// Token-bound dial rules apply to decrypted connection requests and UDP
// datagrams when the relay itself is the secure channel responder.
func (h *secureHub) acceptChannel(link MessageWriter, m ChannelOpenMessage, dialAccess *AccessControl) {
	// Client-side responders write through the dynamic relay writer so their
	// frames follow the live link across reconnects; the relay keeps the
	// forward client's link and updates it on resume.
	if h.client != nil {
		link = newClientRelayWriter(h.client)
	}
	if sess, ok := h.session(m.ChannelID); ok {
		// Resume after a link swap: the cipher state is still valid; point
		// the session at the fresh link and keep routing by channel ID.
		sess.setLink(link)
		h.log.Debug().
			Str("channel_id", m.ChannelID.String()).
			Msg("Secure channel resumed on a new link")
		return
	}
	if m.Resume {
		h.log.Warn().
			Str("channel_id", m.ChannelID.String()).
			Msg("Secure channel resume for an unknown channel")
		disc := DisconnectMessage{ChannelID: m.ChannelID, Error: "channel expired"}
		_ = link.WriteMessage(disc)
		return
	}
	sess, err := h.newSession(link, m.ChannelID, false)
	if err != nil {
		h.log.Warn().Err(err).Msg("Failed to start secure channel responder")
		return
	}
	sess.dialAccess = dialAccess
	if !h.register(sess) {
		return
	}
	go sess.run()
}

// secureSession is one end-to-end encrypted channel endpoint. It implements
// MessageWriter for the channel's pumps: WriteMessage seals, and decrypted
// inbound traffic is either delivered to the channel queue (initiator) or
// dispatched directly into the client (responder).
type secureInboundFrame struct {
	ciphertext []byte
	control    BaseMessage
}

type secureSession struct {
	hub       *secureHub
	link      MessageWriter
	channelID uuid.UUID
	initiator bool
	log       zerolog.Logger

	// queue receives decrypted messages on the initiator side, where the
	// local proxy pump consumes them as if they came from the relay.
	queue chan BaseMessage

	// Dial rules for a relay-dialer responder.
	dialAccess *AccessControl

	inbound chan secureInboundFrame

	ready  chan struct{}
	done   chan struct{}
	once   sync.Once
	errMu  sync.Mutex
	failed error

	// authWait is closed once channel-side authentication has settled: the
	// peer proved the connector-token secret, the session closed, or the wait
	// timed out. The initiator waits on it before sending the destination.
	authWait     chan struct{}
	authOnce     sync.Once
	authRequired bool
	authFailed   error
	authVerified bool

	// idleTimer closes a responder whose connect request never arrives; see
	// secureWarmConnectTimeout. Only the session loop touches it.
	idleTimer *time.Timer

	mu          sync.Mutex
	writeMu     sync.Mutex
	hs          *noise.HandshakeState
	send        *noise.CipherState
	recv        *noise.CipherState
	established bool
	closed      bool
}

func (s *secureSession) Label() string {
	return fmt.Sprintf("secure/%s", s.channelID)
}
func (s *secureSession) relayDone() <-chan struct{} {
	if s == nil || s.hub == nil || s.hub.relay == nil {
		return nil
	}
	return s.hub.relay.done
}

func (s *secureSession) PeerCapabilities() uint32 {
	provider, ok := s.link.(peerCapabilitiesProvider)
	if !ok {
		return 0
	}
	return provider.PeerCapabilities()
}

// WriteMessage seals one protocol message and ships it as a SealedMessage
// frame. Disconnect stays plaintext so the relay can release the binding.
func (s *secureSession) WriteMessage(msg BaseMessage) error {
	if _, ok := msg.(DisconnectMessage); ok {
		return s.writePlain(msg)
	}

	plain, err := PackMessageWithVersion(msg, ProtocolVersionV2)
	if err != nil {
		return err
	}

	// Encrypt once, then write the same ciphertext until it lands or the
	// transport grace expires. Retrying a byte-identical frame keeps the
	// Noise nonce chain contiguous; producing a second ciphertext for the
	// same message would desynchronize the peer, so a frame that cannot be
	// delivered closes the whole session instead.
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errSecureSessionClosed
	}
	if !s.established || s.send == nil {
		s.mu.Unlock()
		return errors.New("secure channel: handshake not complete")
	}
	ct, err := s.send.Encrypt(nil, nil, plain)
	s.mu.Unlock()
	if err != nil {
		return fmt.Errorf("secure channel encrypt: %w", err)
	}

	if werr := s.writeCiphertext(ct); werr != nil {
		s.fail(fmt.Errorf("secure channel write: %w", werr))
		return werr
	}
	return nil
}

// writeCiphertext ships one ciphertext frame, retrying the same bytes while
// the link is down and the transport grace lasts. Transport frames and
// handshake frames share this path: a link drop mid-handshake must not punch
// a hole into the handshake state any more than into the nonce chain.
func (s *secureSession) writeCiphertext(ct []byte) error {
	return s.writeWithGrace(func(link MessageWriter) error {
		return link.WriteMessage(SealedMessage{ChannelID: s.channelID, Data: ct})
	})
}

// writeWithGrace retries one logical write while the transport link is down
// and the grace window lasts. Consumers always replay the exact same bytes:
// the relay-visible outcome must be at-most-once for a given frame.
func (s *secureSession) writeWithGrace(write func(link MessageWriter) error) error {
	grace := s.hub.relay.option.TransportGrace
	deadline := time.Now().Add(grace)
	for {
		select {
		case <-s.done:
			return errSecureSessionClosed
		case <-s.relayDone():
			return errSecureSessionClosed
		default:
		}
		s.mu.Lock()
		link := s.link
		established := s.established
		s.mu.Unlock()
		werr := write(link)
		if werr == nil {
			s.log.Trace().Bool("established", established).Msg("Sealed frame sent")
			return nil
		}
		if !isTransportDown(werr) || grace <= 0 || time.Now().After(deadline) {
			return werr
		}
		select {
		case <-s.done:
			return errSecureSessionClosed
		case <-s.relayDone():
			// The relay is shutting down; stop retrying and drop the session.
			return errSecureSessionClosed
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// writePlain sends a control message (ChannelOpen/Disconnect) unsealed through
// the channel's link.
func (s *secureSession) writePlain(msg BaseMessage) error {
	s.mu.Lock()
	link := s.link
	s.mu.Unlock()
	return link.WriteMessage(msg)
}

// setLink points the session's outbound frames at a fresh transport link;
// used when a resume binds the channel onto a reconnected socket.
func (s *secureSession) setLink(link MessageWriter) {
	s.mu.Lock()
	s.link = link
	s.mu.Unlock()
}

// deliver applies bounded backpressure while preserving the sealed nonce order.
func (s *secureSession) deliver(data []byte) error {
	if len(data) > maxSealedChannelFrameSize {
		return fmt.Errorf("sealed channel frame exceeds %d bytes", maxSealedChannelFrameSize)
	}
	s.log.Trace().Int("bytes", len(data)).Msg("Sealed frame received")
	frame := secureInboundFrame{ciphertext: data}
	timer := time.NewTimer(sharedDispatcherBackpressureWait)
	defer timer.Stop()
	select {
	case s.inbound <- frame:
		return nil
	case <-s.done:
		return context.Canceled
	case <-s.relayDone():
		return context.Canceled
	case <-timer.C:
		select {
		case <-s.done:
			return context.Canceled
		case <-s.relayDone():
			return context.Canceled
		default:
			return errChannelQueueBackpressure
		}
	}
}

func (s *secureSession) deliverControl(msg BaseMessage) bool {
	frame := secureInboundFrame{control: msg}
	timer := time.NewTimer(sharedDispatcherBackpressureWait)
	defer timer.Stop()
	select {
	case s.inbound <- frame:
		return true
	case <-s.done:
		return false
	case <-s.relayDone():
		return false
	case <-timer.C:
		select {
		case <-s.done:
			return false
		case <-s.relayDone():
			return false
		default:
			s.terminateForQueueFailure(errChannelQueueBackpressure.Error())
			return false
		}
	}
}

func (s *secureSession) receive() (secureInboundFrame, bool) {
	// Frames buffered before the session closed must still be decrypted and
	// dispatched; only an empty buffer ends the loop.
	select {
	case frame := <-s.inbound:
		return frame, true
	default:
	}
	select {
	case frame := <-s.inbound:
		return frame, true
	case <-s.done:
		return secureInboundFrame{}, false
	}
}

func (s *secureSession) awaitFrame(timeout time.Duration) ([]byte, error) {
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-s.done:
		return nil, errSecureSessionClosed
	case frame := <-s.inbound:
		if frame.control != nil {
			return nil, fmt.Errorf("secure channel: unexpected %s during handshake", frame.control.GetType())
		}
		return frame.ciphertext, nil
	case <-t.C:
		return nil, errors.New("secure channel: handshake step timed out")
	}
}

func (s *secureSession) close(err error) {
	s.finish(err)
}

func (s *secureSession) fail(err error) {
	s.log.Debug().Err(err).Msg("Secure channel closed")
	s.finish(err)
}

func (s *secureSession) finish(err error) {
	s.errMu.Lock()
	if s.failed == nil && err != nil {
		s.failed = err
	}
	s.errMu.Unlock()
	s.settleAuth(err)
	s.once.Do(func() { close(s.done) })
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
}

// settleAuth releases the connector-side authentication wait exactly once and
// records why it settled. A nil error means the peer proved the secret.
func (s *secureSession) settleAuth(err error) {
	s.authOnce.Do(func() {
		s.mu.Lock()
		s.authFailed = err
		s.mu.Unlock()
		close(s.authWait)
	})
}

// markAuthVerified records a successful authentication and releases the wait.
func (s *secureSession) markAuthVerified() {
	s.mu.Lock()
	s.authVerified = true
	s.mu.Unlock()
	s.settleAuth(nil)
}

// awaitChannelAuth blocks the initiator until the peer proved the
// connector-token secret. Sessions that do not require a proof return
// immediately.
func (s *secureSession) awaitChannelAuth(timeout time.Duration) error {
	if !s.authRequired {
		return nil
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-s.authWait:
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.authFailed != nil {
			return s.authFailed
		}
		if !s.authVerified {
			return errSecureSessionClosed
		}
		return nil
	case <-s.done:
		return s.resultErr()
	case <-timer.C:
		return errors.New("secure channel auth: peer did not prove the connector secret")
	}
}

func (s *secureSession) resultErr() error {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	if s.failed != nil {
		return s.failed
	}
	return errSecureSessionClosed
}

// run drives the whole session lifecycle: handshake first, then transport
// frame decryption and dispatch.
func (s *secureSession) run() {
	defer s.hub.remove(s)

	var err error
	if s.initiator {
		err = s.runInitiatorHandshake()
	} else {
		err = s.runResponderHandshake()
	}
	if err != nil {
		s.fail(err)
		return
	}
	s.mu.Lock()
	s.established = true
	s.mu.Unlock()
	close(s.ready)
	s.log.Trace().Msg("Secure channel established")

	// A connector-token secret requires an authenticated peer before any
	// destination or payload is sent: prove our side now, and let
	// awaitChannelAuth hold the caller until the peer proved its side.
	if s.authRequired {
		if err := s.sendInitiatorChannelAuth(); err != nil {
			s.fail(err)
			return
		}
	}

	// A responder waits for the connect request that turns the channel into
	// a real connection. Prepared channels can go unclaimed, so bound that
	// wait instead of holding relay and provider state forever.
	if !s.initiator {
		s.idleTimer = time.AfterFunc(secureWarmConnectTimeout, func() {
			s.fail(errors.New("secure channel: no connect request"))
		})
		defer s.idleTimer.Stop()
	}

	for {
		frame, ok := s.receive()
		if !ok {
			return
		}
		if frame.control != nil {
			if s.idleTimer != nil {
				s.idleTimer.Stop()
			}
			s.dispatch(frame.control)
			continue
		}
		s.mu.Lock()
		recv := s.recv
		s.mu.Unlock()
		if recv == nil {
			s.fail(errors.New("secure channel: transport key missing"))
			return
		}
		pt, err := recv.Decrypt(nil, nil, frame.ciphertext)
		if err != nil {
			s.fail(fmt.Errorf("secure channel decrypt: %w", err))
			return
		}
		msg, _, err := ParseMessageWithVersion(pt)
		if err != nil {
			s.fail(fmt.Errorf("secure channel payload parse: %w", err))
			return
		}
		if s.idleTimer != nil {
			s.idleTimer.Stop()
		}
		s.dispatch(msg)
	}
}

// runInitiatorHandshake performs the XX initiator flight: -> e, <- e ee s es,
// -> s se.
func (s *secureSession) runInitiatorHandshake() error {
	m1, _, _, err := s.hs.WriteMessage(nil, nil)
	if err != nil {
		return fmt.Errorf("secure channel handshake write 1: %w", err)
	}
	if err := s.writeCiphertext(m1); err != nil {
		return err
	}

	m2, err := s.awaitFrame(secureHandshakeStepTimeout)
	if err != nil {
		return err
	}
	if _, _, _, err := s.hs.ReadMessage(nil, m2); err != nil {
		return fmt.Errorf("secure channel handshake read 2: %w", err)
	}

	m3, initToResp, respToInit, err := s.hs.WriteMessage(nil, nil)
	if err != nil {
		return fmt.Errorf("secure channel handshake write 3: %w", err)
	}
	if err := s.writeCiphertext(m3); err != nil {
		return err
	}
	s.installCiphers(initToResp, respToInit)
	return nil
}

// runResponderHandshake performs the XX responder flight: read msg1, write
// msg2, read msg3.
func (s *secureSession) runResponderHandshake() error {
	m1, err := s.awaitFrame(secureHandshakeStepTimeout)
	if err != nil {
		return err
	}
	if _, _, _, err := s.hs.ReadMessage(nil, m1); err != nil {
		return fmt.Errorf("secure channel handshake read 1: %w", err)
	}

	m2, _, _, err := s.hs.WriteMessage(nil, nil)
	if err != nil {
		return fmt.Errorf("secure channel handshake write 2: %w", err)
	}
	if err := s.writeCiphertext(m2); err != nil {
		return err
	}

	m3, err := s.awaitFrame(secureHandshakeStepTimeout)
	if err != nil {
		return err
	}
	if _, initToResp, respToInit, err := s.hs.ReadMessage(nil, m3); err != nil {
		return fmt.Errorf("secure channel handshake read 3: %w", err)
	} else {
		s.installCiphers(initToResp, respToInit)
	}
	return nil
}

// installCiphers wires the split ciphers. Split always returns the
// initiator->responder cipher first; each side sends with the cipher pointing
// the other way.
func (s *secureSession) installCiphers(initToResp, respToInit *noise.CipherState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.initiator {
		s.send, s.recv = initToResp, respToInit
	} else {
		s.send, s.recv = respToInit, initToResp
	}
}

// dispatch routes one decrypted message. The initiator feeds its local proxy
// pump through the channel queue; the responder dials (either a provider
// client or the relay itself for a forward client's entry).
func (s *secureSession) dispatch(msg BaseMessage) {
	if id, ok := serverChannelMessageID(msg); ok && id != s.channelID {
		s.log.Warn().Msg("Dropping message for a different secure channel")
		return
	}
	c := s.hub.client
	switch m := msg.(type) {
	case ConnectMessage:
		if s.initiator {
			s.log.Warn().Msg("Dropping unexpected connect on the entry side")
			return
		}
		if c != nil {
			c.handleSecureConnect(s, m)
			return
		}
		if _, ok := s.hub.relay.messageQueues.Load(m.ChannelID); !ok {
			s.hub.relay.messageQueues.Store(m.ChannelID, make(chan BaseMessage, channelMessageQueueSize))
		}
		go func() {
			if err := s.hub.relay.HandleNetworkConnection(withDialAccessControl(context.Background(), s.dialAccess), s, m); err != nil && !errors.Is(err, context.Canceled) {
				s.hub.log.Debug().Err(err).Msg("Error handling secure network connection")
			}
		}()

	case ConnectResponseMessage:
		if !s.initiator {
			s.log.Warn().Msg("Dropping unexpected connect response on the dialer side")
			return
		}
		if err := s.deliverToQueue(m); err != nil {
			s.handleQueueDeliveryError(err)
		}

	case DataMessage:
		if s.initiator {
			channel, hasChannel := s.hub.relay.logicalChannel(m.ChannelID)
			if hasChannel {
				channel.receiveMu.Lock()
				defer channel.receiveMu.Unlock()
			}
			if !s.acceptInboundData(m) {
				return
			}
			if err := s.deliverToQueue(m); err != nil {
				if hasChannel {
					channel.rejectData(m.Sequence)
				}
				s.handleQueueDeliveryError(err)
			}
			return
		}
		if c != nil {
			c.deliverDataMessageUntil(m, s.done)
			return
		}
		queue, ok := s.hub.relay.messageQueues.Load(m.ChannelID)
		if !ok {
			s.terminateForQueueFailure(errChannelQueueUnavailable.Error())
			return
		}
		if err := enqueueChannelMessage(queue.(chan BaseMessage), m, s.done, s.relayDone()); err != nil {
			s.handleQueueDeliveryError(err)
		}

	case ChannelDataAckMessage:
		if channel, ok := s.hub.relay.logicalChannel(m.ChannelID); ok {
			channel.acknowledge(m.Sequence)
		}

	case ChannelAuthMessage:
		s.handleChannelAuth(m)

	case DisconnectMessage:
		if m.CloseWrite {
			if s.initiator {
				if err := s.deliverToQueue(m); err != nil {
					s.handleQueueDeliveryError(err)
				}
				return
			}
			if !s.hub.relay.deliverChannelControlUntil(m.ChannelID, m, s.done) {
				select {
				case <-s.done:
					return
				default:
					s.terminateForQueueFailure("failed to deliver TCP half-close")
				}
			}
			return
		}
		if s.initiator {
			if err := s.deliverToQueue(m); err != nil {
				s.handleQueueDeliveryError(err)
			}
			return
		}
		if c != nil {
			c.handlePeerDisconnect(m)
		} else {
			s.hub.relay.cleanupChannelState(m.ChannelID)
		}

	default:
		s.log.Warn().Str("type", msg.GetType()).Msg("Dropping unexpected sealed message")
	}
}

func (s *secureSession) handleQueueDeliveryError(err error) {
	if errors.Is(err, errChannelQueueBackpressure) || errors.Is(err, errChannelQueueUnavailable) {
		s.terminateForQueueFailure(err.Error())
	}
}

// sendInitiatorChannelAuth proves this side's knowledge of the connector-token
// secret over the completed handshake transcript. The destination is only sent
// after the peer's counter-proof arrives (awaitChannelAuth).
func (s *secureSession) sendInitiatorChannelAuth() error {
	c := s.hub.client
	if c == nil {
		return errors.New("secure channel auth: no client for the initiator")
	}
	psk := c.ownConnectorPSK()
	if len(psk) == 0 {
		return errors.New("secure channel auth: missing connector secret")
	}
	binding := s.hs.ChannelBinding()
	return s.WriteMessage(ChannelAuthMessage{
		ChannelID: s.channelID,
		TokenID:   c.connectorTokenHandle(),
		Role:      connectorAuthRoleInitiator,
		Proof:     channelAuthProof(psk, connectorAuthRoleInitiator, s.channelID, binding),
	})
}

// handleChannelAuth verifies the peer's proof. The responder selects the
// secret by the announced relay handle, records the verification and answers
// with its own proof so the initiator can release the destination. A proof
// that does not verify closes the channel: a peer that cannot prove the
// secret must never reach the destination or payload.
func (s *secureSession) handleChannelAuth(m ChannelAuthMessage) {
	if m.ChannelID != s.channelID {
		s.fail(errors.New("secure channel auth: channel id mismatch"))
		return
	}
	binding := s.hs.ChannelBinding()
	c := s.hub.client
	if c == nil {
		s.fail(errors.New("secure channel auth: proof on a relay-side responder"))
		return
	}
	if s.initiator {
		psk := c.ownConnectorPSK()
		if m.Role != connectorAuthRoleResponder || len(psk) == 0 ||
			!verifyChannelAuthProof(psk, connectorAuthRoleResponder, s.channelID, binding, m.Proof) {
			s.fail(errChannelAuthFailed)
			return
		}
		s.markAuthVerified()
		s.log.Info().Msg("Channel authenticated by connector secret")
		return
	}
	if m.Role != connectorAuthRoleInitiator || m.TokenID == "" {
		s.fail(errChannelAuthFailed)
		return
	}
	psk := c.connectorAuthKey(m.TokenID)
	if len(psk) == 0 {
		s.fail(fmt.Errorf("secure channel auth: unknown connector token %s", m.TokenID))
		return
	}
	if !verifyChannelAuthProof(psk, connectorAuthRoleInitiator, s.channelID, binding, m.Proof) {
		s.fail(errChannelAuthFailed)
		return
	}
	s.mu.Lock()
	s.authVerified = true
	s.mu.Unlock()
	reply := ChannelAuthMessage{
		ChannelID: s.channelID,
		Role:      connectorAuthRoleResponder,
		Proof:     channelAuthProof(psk, connectorAuthRoleResponder, s.channelID, binding),
	}
	if err := s.WriteMessage(reply); err != nil {
		s.fail(err)
		return
	}
	s.log.Info().Msg("Channel authenticated by connector secret")
}

// deliverToQueue hands a decrypted message to the local pump with bounded backpressure.
func (s *secureSession) deliverToQueue(msg BaseMessage) error {
	return enqueueChannelMessage(s.queue, msg, s.done, s.relayDone())
}

// acceptInboundData applies the channel's sequence bookkeeping to data that
// arrived through this session on the entry side. Duplicates are re-acknowledged;
// a sequence gap terminates the stream because later bytes cannot be trusted.
func (s *secureSession) acceptInboundData(m DataMessage) bool {
	channel, ok := s.hub.relay.logicalChannel(m.ChannelID)
	if !ok {
		return true
	}
	if channel.acceptData(m) {
		return true
	}
	if channel.isDuplicate(m.Sequence) {
		_ = channel.acknowledgeMessage(m.Sequence)
		return false
	}
	s.log.Warn().
		Str("channel_id", m.ChannelID.String()).
		Uint64("sequence", m.Sequence).
		Msg("Received sealed data out of order; closing channel")
	s.terminateForQueueFailure("received out-of-order sealed data")
	return false
}

// openChannelTransport prepares the writer that carries one channel's traffic.
// Protocol V2 entries first establish the end-to-end encrypted session for
// the channel and hand back a sealing writer; legacy links keep writing
// plaintext. On the server-side entry, links that speak legacy generations
// stay plaintext because those providers cannot parse ChannelOpen.
func (r *Relay) openChannelTransport(channelID uuid.UUID, queue chan BaseMessage, ws MessageWriter) (MessageWriter, error) {
	if r.secure == nil {
		return ws, nil
	}
	// A direct QUIC link already carries an encrypted peer-to-peer transport;
	// wrapping it in the relay Noise layer would ask it to speak a protocol it
	// does not implement, and the relay never sees those frames anyway.
	if dl, ok := ws.(interface{ DirectLink() bool }); ok && dl.DirectLink() {
		return ws, nil
	}
	if vr, ok := ws.(interface{ ProtocolVersion() byte }); ok {
		peerVersion := vr.ProtocolVersion()
		if protocolMajor(peerVersion) != protocolMajor(ProtocolVersionV2) {
			// A V2 client must never fall back to plaintext against a relay
			// that speaks an older generation; fail loudly instead of
			// degrading the channel it believes is encrypted. The relay
			// itself keeps serving legacy peers on their own generation.
			if r.secure.client != nil && peerVersion != 0 {
				return nil, fmt.Errorf(
					"relay speaks legacy protocol 0x%02X: protocol V2 channels need an upgraded relay, or pass --protocol-version v1 to match it",
					peerVersion)
			}
			return ws, nil
		}
	}
	sess, err := r.secure.openChannel(ws, channelID, queue)
	if err != nil {
		return nil, err
	}
	return sess, nil
}

// openProxyChannel reserves a channel for a new proxy connection and returns
// it with the queue its decrypted frames land in. A client-side relay hands
// out a prepared channel when one is ready, which keeps the handshake out of
// the connection path; otherwise the channel is opened the usual way. On
// failure the reserved channel is torn down before returning.
func (r *Relay) openProxyChannel(ws MessageWriter) (uuid.UUID, chan BaseMessage, MessageWriter, error) {
	// A direct transport carries its own encryption and must keep using it:
	// prepared channels are bound to a relay link, so taking one here would
	// silently route the connection through the relay instead.
	relayPath := !isDirectLinkWriter(ws)
	if relayPath && r.secure != nil && r.secure.client != nil {
		if channelID, queue, transport, ok := r.secure.claimWarm(); ok {
			r.secure.scheduleWarm()
			return channelID, queue, transport, nil
		}
	}

	channelID := uuid.New()
	if link, ok := ws.(*WSConn); ok && link.serverPrincipal != nil {
		r.serverChannelOwners.Store(channelID, link.serverPrincipal)
	}
	queue := make(chan BaseMessage, channelMessageQueueSize)
	r.messageQueues.Store(channelID, queue)
	r.flushOrphanData(channelID, queue)

	transport, err := r.openChannelTransport(channelID, queue, ws)
	if err != nil {
		r.disconnectChannel(channelID)
		return uuid.Nil, nil, nil, err
	}
	if relayPath && r.secure != nil && r.secure.client != nil {
		r.secure.scheduleWarm()
	}
	return channelID, queue, transport, nil
}

// isDirectLinkWriter reports whether a writer already encrypts peer-to-peer
// and must not be wrapped in, or replaced by, the relay layer.
func isDirectLinkWriter(w MessageWriter) bool {
	dl, ok := w.(interface{ DirectLink() bool })
	return ok && dl.DirectLink()
}

// claimWarm hands a prepared channel to a new proxy connection, discarding
// entries that outlived their TTL, lost their link or closed their session.
func (h *secureHub) claimWarm() (uuid.UUID, chan BaseMessage, MessageWriter, bool) {
	c := h.client
	if c == nil {
		return uuid.Nil, nil, nil, false
	}
	now := time.Now()
	for {
		h.warmMu.Lock()
		n := len(h.warm)
		if n == 0 {
			h.warmMu.Unlock()
			return uuid.Nil, nil, nil, false
		}
		entry := h.warm[n-1]
		h.warm = h.warm[:n-1]
		h.warmMu.Unlock()

		if entry.usable(c, now) {
			h.log.Debug().Str("channel_id", entry.channelID.String()).Msg("Using prepared channel")
			return entry.channelID, entry.queue, entry.session, true
		}
		h.log.Debug().Str("channel_id", entry.channelID.String()).Msg("Discarding stale prepared channel")
		h.relay.disconnectChannel(entry.channelID)
	}
}

// scheduleWarm tops the prepared-channel pool up in the background. It does
// nothing for relays without a client side, for direct-only clients that
// never use the relay, or while a refill is already running.
func (h *secureHub) scheduleWarm() {
	c := h.client
	if c == nil || c.directMode == DirectModeDirectOnly {
		return
	}
	h.warmMu.Lock()
	if h.closed || h.warming || len(h.warm) >= secureWarmPoolSize {
		h.warmMu.Unlock()
		return
	}
	h.warming = true
	h.warmMu.Unlock()
	go h.warmLoop()
}

func (h *secureHub) warmLoop() {
	defer func() {
		h.warmMu.Lock()
		h.warming = false
		h.warmMu.Unlock()
	}()
	for {
		h.warmMu.Lock()
		need := len(h.warm) < secureWarmPoolSize
		h.warmMu.Unlock()
		if !need || !h.warmOne() {
			return
		}
	}
}

// warmOne prepares one channel: it binds it through the relay and completes
// the handshake, leaving the session waiting for the connect request that a
// real connection will send.
func (h *secureHub) warmOne() bool {
	h.warmMu.Lock()
	closed := h.closed
	h.warmMu.Unlock()
	if closed {
		return false
	}
	c := h.client
	if c == nil {
		return false
	}
	select {
	case <-h.relay.done:
		return false
	default:
	}

	writer := newClientRelayWriter(c)
	link, ok := writer.(*clientRelayWriter)
	if !ok {
		return false
	}
	ws := link.peekLink()
	if ws == nil || protocolMajor(ws.ProtocolVersion()) != protocolMajor(ProtocolVersionV2) {
		return false
	}

	channelID := uuid.New()
	queue := make(chan BaseMessage, channelMessageQueueSize)
	h.relay.messageQueues.Store(channelID, queue)
	h.relay.flushOrphanData(channelID, queue)

	sess, err := h.openChannel(writer, channelID, queue)
	if err != nil {
		h.relay.disconnectChannel(channelID)
		h.log.Debug().Err(err).Str("channel_id", channelID.String()).Msg("Prepared channel warm-up failed")
		return false
	}

	h.warmMu.Lock()
	if h.closed {
		h.warmMu.Unlock()
		h.close(channelID)
		h.relay.disconnectChannel(channelID)
		return false
	}
	h.warm = append(h.warm, &warmChannel{
		channelID: channelID,
		queue:     queue,
		session:   sess,
		link:      ws,
		createdAt: time.Now(),
	})
	h.warmMu.Unlock()
	h.log.Debug().Str("channel_id", channelID.String()).Msg("Prepared channel ready")
	return true
}
