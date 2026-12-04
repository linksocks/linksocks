package linksocks

import (
	"context"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func TestStaleDirectQUICStreamEOFDoesNotDisconnectResumedChannel(t *testing.T) {
	client, relay, channel, _ := deliveryTestRig(t, 4)
	clientConn, serverConn := newDirectQUICAuthTestPair(t)

	setupCtx, cancelSetup := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelSetup()
	sendStream, err := clientConn.OpenStreamSync(setupCtx)
	if err != nil {
		t.Fatal(err)
	}
	sender := newDirectQUICChannel(nil, channel.id, sendStream, zerolog.Nop())
	if err := sender.WriteMessage(DataMessage{ChannelID: channel.id, Sequence: 1, Data: []byte("frame")}); err != nil {
		t.Fatal(err)
	}
	receiveStream, err := serverConn.AcceptStream(setupCtx)
	if err != nil {
		t.Fatal(err)
	}

	oldChannel := newDirectQUICChannel(nil, channel.id, receiveStream, zerolog.Nop())
	oldWriter := &directQUICChannelWriter{c: client, ch: oldChannel, ctx: context.Background()}
	if err := channel.Switch(oldWriter, channelPathDirect); err != nil {
		t.Fatal(err)
	}

	readCtx, cancelRead := context.WithCancel(context.Background())
	defer cancelRead()
	readDone := make(chan struct{})
	go func() {
		client.directQUICChannelReadLoop(readCtx, oldChannel)
		close(readDone)
	}()

	deadline := time.Now().Add(time.Second)
	for {
		channel.mu.Lock()
		received := channel.received
		channel.mu.Unlock()
		if received == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("old direct stream did not deliver its initial frame")
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)

	newChannel := newDirectQUICChannel(nil, channel.id, nil, zerolog.Nop())
	newWriter := &directQUICChannelWriter{c: client, ch: newChannel, ctx: context.Background()}
	if err := channel.Switch(newWriter, channelPathDirect); err != nil {
		t.Fatal(err)
	}

	_ = sendStream.Close()
	select {
	case <-readDone:
	case <-time.After(2 * time.Second):
		t.Fatal("old direct QUIC read loop did not stop after its stream closed")
	}

	time.Sleep(50 * time.Millisecond)
	if current, ok := relay.logicalChannel(channel.id); !ok || current != channel {
		t.Fatal("EOF from the replaced direct QUIC stream disconnected the resumed channel")
	}
	if current := channel.currentWriter(); current != newWriter {
		t.Fatal("the resumed direct QUIC writer was not retained")
	}
}
