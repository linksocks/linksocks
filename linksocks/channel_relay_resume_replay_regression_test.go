package linksocks

import (
	"testing"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
)

func TestRelayResumeReplaysPendingDataOnTheClientSide(t *testing.T) {
	relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	defer relay.Close()
	client := &LinkSocksClient{relay: relay, log: zerolog.Nop()}

	channelID := uuid.New()
	writer := &migrationTestWriter{}
	channel := relay.registerLogicalChannel(channelID, "tcp", writer, writer, channelPathRelay)
	channel.setRequest(ConnectMessage{ChannelID: channelID, Protocol: "tcp"})
	channel.markResumeOwner()
	channel.enableMigration(true)
	channel.mu.Lock()
	channel.sequence = 1
	channel.pending[1] = DataMessage{ChannelID: channelID, Sequence: 1, Data: []byte("pending")}
	channel.mu.Unlock()
	if !channel.suspend(channelResumeGrace) {
		t.Fatal("channel did not enter suspended state")
	}

	resumeWriter := &migrationTestWriter{}
	client.resumeRelayChannels(resumeWriter)

	resumeMessages := resumeWriter.snapshot()
	if len(resumeMessages) != 1 {
		t.Fatalf("resume link received %d messages, want one resume request", len(resumeMessages))
	}
	request, ok := resumeMessages[0].(ConnectMessage)
	if !ok || !request.Resume {
		t.Fatalf("resume link received %#v, want a resume ConnectMessage", resumeMessages[0])
	}

	messages := writer.snapshot()
	if len(messages) != 1 {
		t.Fatalf("client relay writer received %d pending messages, want one replayed frame", len(messages))
	}
	data, ok := messages[0].(DataMessage)
	if !ok || data.Sequence != 1 || string(data.Data) != "pending" {
		t.Fatalf("client relay writer received %#v, want sequence 1 pending", messages[0])
	}
	if channel.suspended() {
		t.Fatal("channel remained suspended after relay resume")
	}
}
