package linksocks

import (
	"context"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func TestDirectQUICWriterResumeReplaysPendingDataBeforeStartingReadLoop(t *testing.T) {
	client, _, channel, _ := deliveryTestRig(t, 1)
	channel.setRequest(ConnectMessage{ChannelID: channel.id, Protocol: "tcp"})
	channel.markResumeOwner()
	channel.enableMigration(true)
	channel.mu.Lock()
	channel.sequence = 1
	channel.pending[1] = DataMessage{ChannelID: channel.id, Sequence: 1, Data: []byte("pending")}
	channel.mu.Unlock()
	if !channel.suspend(channelResumeGrace) {
		t.Fatal("channel did not enter suspended state")
	}

	clientConn, serverConn := newDirectQUICAuthTestPair(t)
	plane, err := NewDirectQUICDataPlane(clientConn, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer plane.Close()

	client.directMu.Lock()
	client.directRemoteProtocolVersion = ProtocolVersionV2
	client.directMu.Unlock()

	writer := newDirectQUICDialWriter(context.Background(), client, plane, "direct-quic")
	writer.disableReadLoop = true
	request := channel.requestMessage()
	request.Resume = true
	if err := writer.WriteMessage(request); err != nil {
		t.Fatalf("write direct resume: %v", err)
	}
	if err := channel.resumeWithWriter(writer, channelPathDirect); err != nil {
		t.Fatalf("replay direct resume: %v", err)
	}
	writer.startReadLoop()

	readCtx, cancelRead := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelRead()
	stream, err := serverConn.AcceptStream(readCtx)
	if err != nil {
		t.Fatal(err)
	}
	remote := newDirectQUICChannel(nil, channel.id, stream, zerolog.Nop())
	defer remote.Close()

	first, err := remote.ReadMessage(readCtx)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := first.(ConnectMessage); !ok {
		t.Fatalf("first direct message = %T, want ConnectMessage", first)
	}
	second, err := remote.ReadMessage(readCtx)
	if err != nil {
		t.Fatal(err)
	}
	data, ok := second.(DataMessage)
	if !ok || data.Sequence != 1 || string(data.Data) != "pending" {
		t.Fatalf("second direct message = %#v, want sequence 1 pending", second)
	}
	if channel.suspended() {
		t.Fatal("channel remained suspended after direct writer resume")
	}
	if current := channel.currentWriter(); current != writer {
		t.Fatal("logical channel did not retain the resumed direct writer")
	}
}
