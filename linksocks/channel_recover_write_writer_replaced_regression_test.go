package linksocks

import (
	"errors"
	"testing"

	"github.com/google/uuid"
)

type switchOnWriteFailureWriter struct {
	channel     *logicalChannel
	replacement MessageWriter
}

func (w *switchOnWriteFailureWriter) WriteMessage(BaseMessage) error {
	if err := w.channel.Switch(w.replacement, channelPathDirect); err != nil {
		return err
	}
	return errors.New("old direct writer failed after replacement")
}

func (w *switchOnWriteFailureWriter) Label() string { return "switch-on-write-failure" }

func TestWriteFailureAfterWriterReplacementReplaysPendingFrame(t *testing.T) {
	channelID := uuid.New()
	replacement := &migrationTestWriter{}
	failed := &switchOnWriteFailureWriter{replacement: replacement}
	channel := newLogicalChannel(channelID, "tcp", failed, &migrationTestWriter{}, channelPathDirect)
	failed.channel = channel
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
	if !ok {
		t.Fatalf("replacement message type = %T, want DataMessage", messages[0])
	}
	if data.Sequence != 1 || string(data.Data) != "first" {
		t.Fatalf("replacement received %#v, want sequence 1 first", data)
	}
}
