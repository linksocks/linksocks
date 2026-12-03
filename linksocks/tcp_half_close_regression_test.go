package linksocks

import (
	"testing"

	"github.com/google/uuid"
)

type halfCloseTestWriter struct {
	capabilities uint32
}

func (w *halfCloseTestWriter) WriteMessage(BaseMessage) error { return nil }
func (w *halfCloseTestWriter) Label() string                  { return "half-close-test" }
func (w *halfCloseTestWriter) PeerCapabilities() uint32       { return w.capabilities }

func TestDisconnectCloseWriteRoundTrip(t *testing.T) {
	channelID := uuid.New()
	packed, err := PackMessage(DisconnectMessage{ChannelID: channelID, CloseWrite: true})
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseMessage(packed)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := parsed.(DisconnectMessage)
	if !ok {
		t.Fatalf("parsed message type = %T, want DisconnectMessage", parsed)
	}
	if got.ChannelID != channelID || !got.CloseWrite {
		t.Fatalf("parsed half-close = %+v", got)
	}

	legacyPacked, err := PackMessage(DisconnectMessage{ChannelID: channelID})
	if err != nil {
		t.Fatal(err)
	}
	legacyParsed, err := ParseMessage(legacyPacked)
	if err != nil {
		t.Fatal(err)
	}
	legacy, ok := legacyParsed.(DisconnectMessage)
	if !ok || legacy.CloseWrite {
		t.Fatalf("legacy disconnect parsed as %+v (%T)", legacyParsed, legacyParsed)
	}
}

func TestAuthenticationCapabilitiesRoundTrip(t *testing.T) {
	instance := uuid.New()
	authPacked, err := PackMessage(AuthMessage{Token: "token", Reverse: true, Instance: instance, Capabilities: SupportedCapabilities})
	if err != nil {
		t.Fatal(err)
	}
	authParsed, err := ParseMessage(authPacked)
	if err != nil {
		t.Fatal(err)
	}
	auth, ok := authParsed.(AuthMessage)
	if !ok || auth.Capabilities != SupportedCapabilities || auth.Instance != instance {
		t.Fatalf("auth capabilities round trip = %+v (%T)", authParsed, authParsed)
	}

	responsePacked, err := PackMessage(AuthResponseMessage{Success: true, Capabilities: SupportedCapabilities})
	if err != nil {
		t.Fatal(err)
	}
	responseParsed, err := ParseMessage(responsePacked)
	if err != nil {
		t.Fatal(err)
	}
	response, ok := responseParsed.(AuthResponseMessage)
	if !ok || !response.Success || response.Capabilities != SupportedCapabilities {
		t.Fatalf("auth response capabilities round trip = %+v (%T)", responseParsed, responseParsed)
	}

	legacyResponsePacked, err := PackMessage(AuthResponseMessage{Success: true})
	if err != nil {
		t.Fatal(err)
	}
	legacyResponseParsed, err := ParseMessage(legacyResponsePacked)
	if err != nil {
		t.Fatal(err)
	}
	legacyResponse, ok := legacyResponseParsed.(AuthResponseMessage)
	if !ok || legacyResponse.Capabilities != 0 {
		t.Fatalf("legacy auth response = %+v (%T)", legacyResponseParsed, legacyResponseParsed)
	}
}

func TestCapabilityNegotiationOnlyReturnsMutualFeatures(t *testing.T) {
	if got := negotiateCapabilities(SupportedCapabilities | (1 << 31)); got != SupportedCapabilities {
		t.Fatalf("negotiated capabilities = %#x, want %#x", got, SupportedCapabilities)
	}
	if got := negotiateCapabilities(0); got != 0 {
		t.Fatalf("legacy peer negotiated capabilities = %#x, want 0", got)
	}
}

func TestSecureSessionPreservesCiphertextAndControlOrder(t *testing.T) {
	session := &secureSession{
		inbound: make(chan secureInboundFrame, 2),
		done:    make(chan struct{}),
	}
	channelID := uuid.New()
	session.deliver([]byte("sealed-data"))
	if !session.deliverControl(DisconnectMessage{ChannelID: channelID, CloseWrite: true}) {
		t.Fatal("failed to enqueue half-close control")
	}

	first, ok := session.receive()
	if !ok || string(first.ciphertext) != "sealed-data" || first.control != nil {
		t.Fatalf("first inbound frame = %+v, want sealed data", first)
	}
	second, ok := session.receive()
	if !ok || second.ciphertext != nil {
		t.Fatalf("second inbound frame = %+v, want control", second)
	}
	disconnect, ok := second.control.(DisconnectMessage)
	if !ok || disconnect.ChannelID != channelID || !disconnect.CloseWrite {
		t.Fatalf("second inbound control = %+v (%T)", second.control, second.control)
	}
}

func TestLogicalChannelHalfCloseUsesCurrentPeerCapabilities(t *testing.T) {
	channelID := uuid.New()
	writer := &halfCloseTestWriter{capabilities: SupportedCapabilities}
	channel := newLogicalChannel(channelID, "tcp", writer, writer, channelPathRelay)
	if !channel.supportsTCPHalfClose() {
		t.Fatal("channel did not expose the current writer's half-close capability")
	}

	legacyWriter := &relayCleanupTestWriter{}
	if err := channel.Switch(legacyWriter, channelPathRelay); err != nil {
		t.Fatal(err)
	}
	if channel.supportsTCPHalfClose() {
		t.Fatal("channel retained a capability from its previous writer")
	}
}
