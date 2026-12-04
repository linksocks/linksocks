package linksocks

import (
	"context"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func TestDirectQUICChannelReadLoopStopsWhenReceiveQueueWaitIsCancelled(t *testing.T) {
	oldWait := directQueueFullWait
	directQueueFullWait = 5 * time.Second
	defer func() {
		directQueueFullWait = oldWait
	}()

	client, _, channel, queue := deliveryTestRig(t, 1)
	queue <- DataMessage{ChannelID: channel.id, Sequence: 99}

	clientConn, serverConn := newDirectQUICAuthTestPair(t)
	setupCtx, cancelSetup := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelSetup()
	sendStream, err := clientConn.OpenStreamSync(setupCtx)
	if err != nil {
		t.Fatal(err)
	}
	sender := newDirectQUICChannel(nil, channel.id, sendStream, zerolog.Nop())
	if err := sender.WriteMessage(DataMessage{
		ChannelID: channel.id,
		Sequence:  1,
		Data:      []byte("blocked"),
	}); err != nil {
		t.Fatal(err)
	}

	receiveStream, err := serverConn.AcceptStream(setupCtx)
	if err != nil {
		t.Fatal(err)
	}
	receiver := newDirectQUICChannel(nil, channel.id, receiveStream, zerolog.Nop())
	defer sender.Close()
	defer receiver.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writer := &directQUICChannelWriter{c: client, ch: receiver, ctx: ctx}
	if err := channel.Switch(writer, channelPathDirect); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		client.directQUICChannelReadLoop(ctx, receiver)
		close(done)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		channel.mu.Lock()
		received := channel.received
		channel.mu.Unlock()
		if received == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("direct read loop did not accept the test frame")
		}
		time.Sleep(time.Millisecond)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(300 * time.Millisecond):
		select {
		case <-queue:
		default:
		}
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("direct read loop remained blocked after the receive queue was released")
		}
		t.Fatal("direct read loop did not stop promptly when its context was cancelled")
	}

	channel.mu.Lock()
	received := channel.received
	channel.mu.Unlock()
	if received != 0 {
		t.Fatalf("cancelled frame remained committed at sequence %d", received)
	}
}
