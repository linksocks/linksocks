package linksocks

import (
	"testing"

	"github.com/google/uuid"
)

type switchOnSuccessfulWriteWriter struct {
	channel     *logicalChannel
	replacement MessageWriter
}

func (w *switchOnSuccessfulWriteWriter) WriteMessage(BaseMessage) error {
	if err := w.channel.Switch(w.replacement, channelPathDirect); err != nil {
		return err
	}
	return nil
}

func (w *switchOnSuccessfulWriteWriter) Label() string { return "switch-on-successful-write" }

func TestSuccessfulWriteThatReplacesWriterFlushesPendingFrame(t *testing.T) {
	channelID := uuid.New()
	replacement := &migrationTestWriter{}
	initial := &switchOnSuccessfulWriteWriter{replacement: replacement}
	channel := newLogicalChannel(channelID, "tcp", initial, &migrationTestWriter{}, channelPathDirect)
	initial.channel = channel
	channel.enableMigration(true)

	if err := channel.WriteMessage(DataMessage{
		ChannelID: channelID,
		Data:      []byte("first"),
	}); err != nil {
		t.Fatalf("write after replacement: %v", err)
	}

	messages := replacement.snapshot()
	if len(messages) != 1 {
		t.Fatalf("replacement received %d messages, want one replayed frame", len(messages))
	}
	data, ok := messages[0].(DataMessage)
	if !ok || data.Sequence != 1 || string(data.Data) != "first" {
		t.Fatalf("replacement received %#v, want sequence 1 first", data)
	}
}
