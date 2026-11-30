package linksocks

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/rs/zerolog"
)

func TestDirectRecoveryReportsReadyAfterCooldown(t *testing.T) {
	received := make(chan BaseMessage, 8)
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		raw, err := (&websocket.Upgrader{}).Upgrade(response, request, nil)
		if err != nil {
			return
		}
		ws := NewWSConn(raw, "peer", zerolog.Nop())
		defer ws.Close()
		for {
			msg, err := ws.ReadMessage()
			if err != nil {
				return
			}
			received <- msg
		}
	}))
	defer server.Close()
	raw, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	ws := NewWSConn(raw, "test", zerolog.Nop())
	c := NewLinkSocksClient("test", DefaultClientOption().WithLogger(zerolog.Nop()))
	defer c.Close()
	c.protocolVersion = ProtocolVersionV1
	c.websockets = []*WSConn{ws}
	c.directPairSessionID = uuid.New()
	next := func() BaseMessage {
		t.Helper()
		select {
		case msg := <-received:
			return msg
		case <-time.After(time.Second):
			t.Fatal("status message not received")
			return nil
		}
	}
	now := time.Now()
	c.directMarkDegraded(now, 5*time.Second, "test")
	if msg, ok := next().(DirectStatusMessage); !ok || msg.Status != "degraded" {
		t.Fatalf("expected degraded status, got %#v", msg)
	}
	c.directMarkRecovered(now.Add(time.Millisecond))
	if err := ws.WriteMessage(LogMessage{Level: LogLevelDebug, Msg: "barrier"}); err != nil {
		t.Fatal(err)
	}
	msg := next()
	if marker, ok := msg.(LogMessage); !ok || marker.Msg != "barrier" {
		t.Fatalf("reported recovery before cooldown expired: %#v", msg)
	}
	c.directMarkRecovered(now.Add(3 * time.Second))
	if msg, ok := next().(DirectStatusMessage); !ok || msg.Status != "ready" {
		t.Fatalf("expected ready after cooldown, got %#v", msg)
	}
}

func TestDirectQUICAgentWaitsForProbe(t *testing.T) {
	local, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()

	c := NewLinkSocksClient("test", DefaultClientOption().WithLogger(zerolog.Nop()))
	defer c.Close()
	c.reconnectDelay = 20 * time.Millisecond
	c.directProbeConn = local
	c.directRemoteSessionID = uuid.New()
	c.directPairRemoteSessionID = c.directRemoteSessionID
	c.directPairSessionID = minUUID(c.directLocalSessionID, c.directRemoteSessionID)
	c.directPairSessionSet = true
	c.directPairKeyReady = true
	c.directPairSessionKey = make([]byte, 32)
	c.directPeerReady = true
	c.directPeerStatusSession = c.directPairSessionID
	c.directProbing = true
	addr := peer.LocalAddr().(*net.UDPAddr)
	c.directRemoteCandidates = []DirectCandidate{{Addr: addr.IP.String(), Port: addr.Port, Kind: "host"}}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.directQUICAgent(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	buffer := make([]byte, 2048)
	_ = peer.SetReadDeadline(time.Now().Add(350 * time.Millisecond))
	if n, _, err := peer.ReadFromUDP(buffer); err == nil {
		t.Fatalf("QUIC sent %d bytes while the probe was reading the same UDP socket", n)
	} else if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
		t.Fatal(err)
	}

	c.directMu.Lock()
	c.directProbing = false
	c.directMu.Unlock()
	c.quicNotify()
	_ = peer.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := peer.ReadFromUDP(buffer); err != nil {
		t.Fatalf("QUIC did not begin after probing stopped: %v", err)
	}
}

func TestWaitContextStopsBackoffOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan bool, 1)
	go func() {
		done <- waitContext(ctx, time.Hour)
	}()
	time.Sleep(10 * time.Millisecond)

	start := time.Now()
	cancel()
	select {
	case waited := <-done:
		if waited {
			t.Fatal("waitContext returned true after cancellation")
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatalf("waitContext did not observe cancellation within %v", time.Since(start))
	}
}

func TestDirectResetPeerStateLockedClearsPairing(t *testing.T) {
	c := &LinkSocksClient{}
	c.remoteProtocolVersion = ProtocolVersion
	c.directPairSessionID = uuid.New()
	c.directPairSessionKey = []byte{1, 2, 3}
	c.directPairKeyReady = true
	c.directPairSessionSet = true
	c.directPendingRendezvous = map[uuid.UUID]struct{}{uuid.New(): {}}
	c.directProbePeer = mustUDPAddr(t, "127.0.0.1:1234")
	c.directReady = true
	c.directPeerReady = true
	c.directPeerStatusSession = uuid.New()
	c.directDegradedUntil = time.Now().Add(time.Minute)
	c.directPeerSelected = true

	c.directResetPeerStateLocked()

	if c.directPairSessionSet || c.directPairKeyReady {
		t.Fatalf("pairing state was not cleared")
	}
	if c.directPairSessionID != uuid.Nil || len(c.directPairSessionKey) != 0 {
		t.Fatalf("pair session values were not cleared")
	}
	if c.directProbePeer != nil || c.directReady || c.directPeerReady {
		t.Fatalf("runtime direct state was not cleared")
	}
	if len(c.directPendingRendezvous) != 0 {
		t.Fatalf("pending rendezvous was not cleared")
	}
	if !c.directDegradedUntil.IsZero() {
		t.Fatalf("degraded deadline was not cleared")
	}
	if c.GetRemoteProtocolVersion() != ProtocolVersion {
		t.Fatalf("remote protocol version was cleared by direct reset")
	}
}

func TestDirectPeerSelectionIgnoresAdditionalProviders(t *testing.T) {
	c := NewLinkSocksClient("test", DefaultClientOption().WithLogger(zerolog.Nop()))
	firstSession := uuid.New()
	secondSession := uuid.New()
	firstKey := make([]byte, 32)
	firstKey[0] = 1
	secondKey := make([]byte, 32)
	secondKey[0] = 2

	c.handleDirectCapabilities(DirectCapabilitiesMessage{
		SessionID:       firstSession,
		PublicKey:       firstKey,
		ProtocolVersion: ProtocolVersionV2,
		Sealed:          true,
	})
	c.handleDirectCapabilities(DirectCapabilitiesMessage{
		SessionID:       secondSession,
		PublicKey:       secondKey,
		ProtocolVersion: ProtocolVersionV2,
		Sealed:          true,
	})

	if c.directRemoteSessionID != firstSession {
		t.Fatalf("selected peer session = %s, want %s", c.directRemoteSessionID, firstSession)
	}
	if !c.directPeerSelected {
		t.Fatal("peer selection was not recorded")
	}
	if len(c.directRemotePublicKey) != len(firstKey) || c.directRemotePublicKey[0] != firstKey[0] {
		t.Fatal("additional provider replaced the selected peer key")
	}
	if c.directHelloSent != firstSession {
		t.Fatalf("hello target = %s, want %s", c.directHelloSent, firstSession)
	}
}

func TestDirectRendezvousIgnoresAdditionalProviders(t *testing.T) {
	c := NewLinkSocksClient("test", DefaultClientOption().WithLogger(zerolog.Nop()))
	firstSession := uuid.New()
	secondSession := uuid.New()
	c.directRemoteSessionID = firstSession
	c.directPeerSelected = true

	c.handleDirectRendezvous(DirectRendezvousMessage{
		SessionID:       c.directLocalSessionID,
		RemoteSessionID: secondSession,
		Candidates:      []DirectCandidate{{Addr: "192.0.2.10", Port: 54321, Kind: "srflx"}},
		ProtocolVersion: ProtocolVersionV2,
	})

	if c.directRemoteSessionID != firstSession {
		t.Fatalf("selected peer session = %s, want %s", c.directRemoteSessionID, firstSession)
	}
	if len(c.directRemoteCandidates) != 0 {
		t.Fatal("rendezvous from an additional provider replaced selected candidates")
	}
}

func TestGetRemoteProtocolVersion(t *testing.T) {
	c := &LinkSocksClient{remoteProtocolVersion: ProtocolVersion}
	if got := c.GetRemoteProtocolVersion(); got != ProtocolVersion {
		t.Fatalf("remote protocol version = 0x%02x, want 0x%02x", got, ProtocolVersion)
	}
}

func TestV2PreservesDirectMode(t *testing.T) {
	for _, mode := range []DirectMode{DirectModeAuto, DirectModeDirectOnly, DirectModeRelayOnly} {
		t.Run(string(mode), func(t *testing.T) {
			opt := DefaultClientOption().WithLogger(zerolog.Nop()).WithDirectMode(mode)
			opt.ProtocolVersion = ProtocolVersionV2
			if got := clientDirectMode(opt); got != mode {
				t.Fatalf("V2 direct mode = %q, want %q", got, mode)
			}
		})
	}
}

func TestDirectPeerAdvertisedVersion(t *testing.T) {
	for _, test := range []struct {
		name     string
		version  byte
		accepted bool
	}{
		{name: "legacy omitted version", version: 0, accepted: true},
		{name: "direct minimum", version: MinVersionDirect, accepted: true},
		{name: "different major", version: 0x10},
	} {
		for _, rendezvous := range []bool{false, true} {
			name := test.name
			if rendezvous {
				name += "/rendezvous"
			} else {
				name += "/capabilities"
			}
			t.Run(name, func(t *testing.T) {
				client := NewLinkSocksClient("test", DefaultClientOption().WithLogger(zerolog.Nop()))
				peerID := uuid.New()
				var message BaseMessage = DirectCapabilitiesMessage{SessionID: peerID, ProtocolVersion: test.version}
				if rendezvous {
					message = DirectRendezvousMessage{SessionID: client.directLocalSessionID, RemoteSessionID: peerID, ProtocolVersion: test.version}
				}
				frame, err := PackMessage(message)
				if err != nil {
					t.Fatal(err)
				}
				server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
					ws, err := (&websocket.Upgrader{}).Upgrade(response, request, nil)
					if err != nil {
						return
					}
					defer ws.Close()
					_ = ws.WriteMessage(websocket.BinaryMessage, frame)
				}))
				defer server.Close()
				ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
				if err != nil {
					t.Fatal(err)
				}
				conn := NewWSConn(ws, "test", zerolog.Nop())
				defer conn.Close()
				_ = client.messageDispatcher(context.Background(), conn)
				got := client.directRemoteSessionID
				if test.accepted && got != peerID {
					t.Fatalf("peer session = %s, want %s", got, peerID)
				}
				if !test.accepted && got != uuid.Nil {
					t.Fatalf("unsupported peer session = %s, want none", got)
				}
			})
		}
	}
}

func TestDirectShouldApplyStatusSessionLockedRejectsStaleSession(t *testing.T) {
	local := uuid.New()
	remote := uuid.New()
	expected := minUUID(local, remote)
	stale := uuid.New()
	for stale == expected {
		stale = uuid.New()
	}

	c := &LinkSocksClient{}
	c.directLocalSessionID = local
	c.directRemoteSessionID = remote

	if !c.directShouldApplyStatusSessionLocked(expected) {
		t.Fatalf("expected matching status session to be accepted")
	}
	if !c.directPairSessionSet || c.directPairSessionID != expected {
		t.Fatalf("expected pair session to be established from matching status")
	}
	if c.directShouldApplyStatusSessionLocked(stale) {
		t.Fatalf("expected stale status session to be rejected")
	}
	if c.directPairSessionID != expected {
		t.Fatalf("stale status overwrote active pair session")
	}
}

func mustUDPAddr(t *testing.T, raw string) *net.UDPAddr {
	t.Helper()
	addr, err := net.ResolveUDPAddr("udp", raw)
	if err != nil {
		t.Fatalf("ResolveUDPAddr(%q): %v", raw, err)
	}
	return addr
}
