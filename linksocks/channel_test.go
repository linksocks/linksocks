package linksocks

import (
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"
)

type migrationTestWriter struct {
	mu       sync.Mutex
	messages []BaseMessage
	err      error
}

func (w *migrationTestWriter) WriteMessage(msg BaseMessage) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return w.err
	}
	w.messages = append(w.messages, msg)
	return nil
}

func (w *migrationTestWriter) Label() string {
	return "test"
}

func (w *migrationTestWriter) snapshot() []BaseMessage {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]BaseMessage(nil), w.messages...)
}

func TestLogicalChannelReplayOwnsPayload(t *testing.T) {
	id := uuid.New()
	relay := &migrationTestWriter{}
	direct := &migrationTestWriter{}
	channel := newLogicalChannel(id, "udp", direct, relay, channelPathDirect)
	channel.enableMigration(true)
	payload := []byte("first")
	if err := channel.WriteMessage(DataMessage{Protocol: "udp", ChannelID: id, Data: payload}); err != nil {
		t.Fatal(err)
	}
	copy(payload, []byte("later"))
	if err := channel.switchToFallback("test"); err != nil {
		t.Fatal(err)
	}
	messages := relay.snapshot()
	if len(messages) != 2 {
		t.Fatalf("unexpected messages: %v", messages)
	}
	replayed, ok := messages[1].(DataMessage)
	if !ok || string(replayed.Data) != "first" {
		t.Fatalf("replayed payload = %q, want first", replayed.Data)
	}
}

func TestLogicalChannelSwitchAndReplay(t *testing.T) {
	id := uuid.New()
	relay := &migrationTestWriter{}
	direct := &migrationTestWriter{}
	channel := newLogicalChannel(id, "tcp", direct, relay, channelPathDirect)
	channel.enableMigration(true)

	data := DataMessage{Protocol: "tcp", ChannelID: id, Data: []byte("payload")}
	if err := channel.WriteMessage(data); err != nil {
		t.Fatalf("write data: %v", err)
	}
	if got := channel.Path(); got != string(channelPathDirect) {
		t.Fatalf("direct path = %q", got)
	}

	if err := channel.switchToFallback("test"); err != nil {
		t.Fatalf("switch to fallback: %v", err)
	}

	messages := relay.snapshot()
	if len(messages) != 2 {
		t.Fatalf("relay messages = %d, want migration plus replay", len(messages))
	}
	if _, ok := messages[0].(ChannelMigrateMessage); !ok {
		t.Fatalf("first relay message = %T, want ChannelMigrateMessage", messages[0])
	}
	replayed, ok := messages[1].(DataMessage)
	if !ok || replayed.Sequence != 1 {
		t.Fatalf("replayed message = %#v, want sequence 1", messages[1])
	}
}

type replayCloseWriter struct {
	onData func()
}

func (w *replayCloseWriter) Label() string { return "close-during-replay" }

func (w *replayCloseWriter) WriteMessage(msg BaseMessage) error {
	if _, ok := msg.(DataMessage); ok {
		w.onData()
	}
	return nil
}

func TestLogicalChannelRecoveryHandlesCloseDuringReplay(t *testing.T) {
	for _, sealed := range []bool{false, true} {
		name := "legacy"
		if sealed {
			name = "sealed"
		}
		t.Run(name, func(t *testing.T) {
			id := uuid.New()
			direct := &migrationTestWriter{}
			replacement := &replayCloseWriter{}
			channel := newLogicalChannel(id, "tcp", direct, replacement, channelPathDirect)
			channel.enableMigration(true)
			replacement.onData = channel.Close
			if err := channel.WriteMessage(DataMessage{Protocol: "tcp", Data: []byte("pending")}); err != nil {
				t.Fatal(err)
			}
			if sealed {
				channel.setResumeFn(func() error {
					return channel.Switch(replacement, channelPathRelay)
				})
				if err := channel.Switch(&sealedFailWriter{err: errors.New("transport unavailable")}, channelPathDirect); err != nil {
					t.Fatal(err)
				}
			} else {
				direct.err = errors.New("transport unavailable")
			}
			if err := channel.WriteMessage(DisconnectMessage{ChannelID: id}); err == nil {
				t.Fatal("write succeeded after the channel closed during recovery")
			}
		})
	}
}

func TestLogicalChannelWriteFailureFallsBackAndReplays(t *testing.T) {
	id := uuid.New()
	relay := &migrationTestWriter{}
	direct := &migrationTestWriter{err: errors.New("direct unavailable")}
	channel := newLogicalChannel(id, "tcp", direct, relay, channelPathDirect)
	channel.enableMigration(true)

	if err := channel.WriteMessage(DataMessage{Protocol: "tcp", ChannelID: id, Data: []byte("payload")}); err != nil {
		t.Fatalf("write after fallback: %v", err)
	}
	if got := channel.Path(); got != string(channelPathRelay) {
		t.Fatalf("path = %q, want relay", got)
	}
	messages := relay.snapshot()
	if len(messages) != 2 {
		t.Fatalf("relay messages = %d, want migration plus replay", len(messages))
	}
}

func TestLogicalChannelWithoutMigrationUsesLegacyDataPath(t *testing.T) {
	id := uuid.New()
	relay := &migrationTestWriter{}
	direct := &migrationTestWriter{err: errors.New("direct unavailable")}
	channel := newLogicalChannel(id, "tcp", direct, relay, channelPathDirect)

	if err := channel.WriteMessage(DataMessage{Protocol: "tcp", ChannelID: id, Data: []byte("payload")}); err != nil {
		t.Fatalf("write after fallback: %v", err)
	}
	if got := channel.Path(); got != string(channelPathRelay) {
		t.Fatalf("path = %q, want relay", got)
	}
	messages := relay.snapshot()
	if len(messages) != 1 {
		t.Fatalf("relay messages = %d, want one legacy data message", len(messages))
	}
	data, ok := messages[0].(DataMessage)
	if !ok {
		t.Fatalf("relay message = %T, want DataMessage", messages[0])
	}
	if data.Sequence != 0 {
		t.Fatalf("legacy data sequence = %d, want zero", data.Sequence)
	}
	if len(channel.pendingMessages()) != 0 {
		t.Fatal("legacy channel retained pending messages")
	}
}

func TestProtocolSupportsMigration(t *testing.T) {
	tests := []struct {
		name string
		v    byte
		want bool
	}{
		{name: "missing version", v: 0x00, want: false},
		{name: "legacy minor", v: 0x01, want: false},
		{name: "migration version", v: MinVersionMigration, want: true},
		{name: "newer minor", v: 0x03, want: true},
		{name: "different major", v: 0x10, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := protocolSupportsMigration(tt.v); got != tt.want {
				t.Fatalf("protocolSupportsMigration(0x%02x) = %v, want %v", tt.v, got, tt.want)
			}
		})
	}
}

func TestProtocolFeatureMinimums(t *testing.T) {
	tests := []struct {
		name    string
		version byte
		minimum byte
		want    bool
	}{
		{name: "direct below minimum", version: 0x00, minimum: MinVersionDirect},
		{name: "direct minimum", version: 0x01, minimum: MinVersionDirect, want: true},
		{name: "migration below minimum", version: 0x01, minimum: MinVersionMigration},
		{name: "migration minimum", version: 0x02, minimum: MinVersionMigration, want: true},
		{name: "web below minimum", version: 0x02, minimum: MinVersionWeb},
		{name: "web minimum", version: 0x03, minimum: MinVersionWeb, want: true},
		{name: "newer minor", version: 0x04, minimum: MinVersionWeb, want: true},
		{name: "different major", version: 0x10, minimum: MinVersionDirect},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := protocolSupportsFeature(test.version, test.minimum); got != test.want {
				t.Fatalf("protocolSupportsFeature(0x%02x, 0x%02x) = %v, want %v", test.version, test.minimum, got, test.want)
			}
		})
	}
	if !protocolAllowsDirectPeer(0) {
		t.Fatal("legacy direct peers without an advertised version must remain compatible")
	}
	if protocolAllowsDirectPeer(0x10) {
		t.Fatal("direct peers advertising a different major version must be rejected")
	}
}

func TestLogicalChannelRejectDataDoesNotAdvanceSequence(t *testing.T) {
	channel := newLogicalChannel(uuid.New(), "tcp", &migrationTestWriter{}, &migrationTestWriter{}, channelPathRelay)
	msg := DataMessage{Sequence: 1}
	if !channel.acceptData(msg) {
		t.Fatal("first data message was rejected")
	}
	channel.rejectData(1)
	if !channel.acceptData(msg) {
		t.Fatal("rejected data was not available for retry")
	}
}
