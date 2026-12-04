package linksocks

import (
	"testing"

	"github.com/google/uuid"
)

func TestDirectResumeReplaysPendingDataAndClearsSuspendedState(t *testing.T) {
	channelID := uuid.New()
	writer := &migrationTestWriter{}
	channel := newLogicalChannel(channelID, "tcp", &migrationTestWriter{}, &migrationTestWriter{}, channelPathRelay)
	channel.enableMigration(true)
	channel.mu.Lock()
	channel.sequence = 1
	channel.pending[1] = DataMessage{ChannelID: channelID, Sequence: 1, Data: []byte("pending")}
	channel.mu.Unlock()
	if !channel.suspend(channelResumeGrace) {
		t.Fatal("channel did not enter suspended state")
	}

	if err := channel.resumeDirect(writer); err != nil {
		t.Fatalf("resume direct: %v", err)
	}

	messages := writer.snapshot()
	if len(messages) != 1 {
		t.Fatalf("resumed direct writer received %d messages, want one pending frame", len(messages))
	}
	data, ok := messages[0].(DataMessage)
	if !ok || data.Sequence != 1 || string(data.Data) != "pending" {
		t.Fatalf("resumed direct writer received %#v, want sequence 1 pending", messages[0])
	}
	if channel.suspended() {
		t.Fatal("channel remained suspended after direct resume")
	}
	_, generation := channel.writerSnapshot()
	if err := channel.resumeWithWriter(writer, channelPathDirect); err != nil {
		t.Fatalf("repeat direct resume: %v", err)
	}
	_, repeatedGeneration := channel.writerSnapshot()
	if repeatedGeneration != generation+1 {
		t.Fatalf("repeating resume advanced writer generation from %d to %d, want %d", generation, repeatedGeneration, generation+1)
	}

}
