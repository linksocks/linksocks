package linksocks

import (
	"context"
	"testing"
	"time"
)

func waitForReceivedSequence(t *testing.T, channel *logicalChannel, sequence uint64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		channel.mu.Lock()
		received := channel.received
		channel.mu.Unlock()
		if received == sequence {
			return
		}
		time.Sleep(time.Millisecond)
		if time.Now().After(deadline) {
			t.Fatalf("received sequence = %d, want %d", received, sequence)
		}
	}
}

func TestConcurrentTransportCancellationPreservesInboundSequenceOrder(t *testing.T) {
	oldWait := directQueueFullWait
	directQueueFullWait = 5 * time.Second
	defer func() { directQueueFullWait = oldWait }()

	client, _, channel, queue := deliveryTestRig(t, 1)
	queue <- DataMessage{ChannelID: channel.id, Sequence: 99}

	oldCtx, cancelOld := context.WithCancel(context.Background())
	defer cancelOld()
	oldDone := make(chan struct{})
	go func() {
		client.deliverDataMessageUntil(DataMessage{
			ChannelID: channel.id,
			Sequence:  1,
			Data:      []byte("first"),
		}, oldCtx.Done())
		close(oldDone)
	}()
	waitForReceivedSequence(t, channel, 1)

	replayStarted := make(chan struct{})
	replayDone := make(chan struct{})
	newDone := make(chan struct{})
	go func() {
		close(replayStarted)
		client.deliverDataMessageUntil(DataMessage{
			ChannelID: channel.id,
			Sequence:  1,
			Data:      []byte("first"),
		}, nil)
		close(replayDone)
		client.deliverDataMessageUntil(DataMessage{
			ChannelID: channel.id,
			Sequence:  2,
			Data:      []byte("second"),
		}, nil)
		close(newDone)
	}()
	<-replayStarted

	select {
	case <-replayDone:
		t.Fatal("replacement transport treated an in-flight frame as delivered before the old transport committed it")
	case <-time.After(50 * time.Millisecond):
	}

	cancelOld()
	select {
	case <-oldDone:
	case <-time.After(time.Second):
		t.Fatal("cancelled transport did not release its blocked delivery")
	}
	<-queue
	select {
	case <-replayDone:
	case <-time.After(time.Second):
		t.Fatal("replacement transport did not resume the replay after cancellation")
	}

	first := <-queue
	firstData, ok := first.(DataMessage)
	if !ok || firstData.Sequence != 1 || string(firstData.Data) != "first" {
		t.Fatalf("first delivered frame = %#v, want sequence 1 first", first)
	}

	select {
	case <-newDone:
	case <-time.After(time.Second):
		t.Fatal("replacement transport did not deliver the next frame")
	}
	second := <-queue
	secondData, ok := second.(DataMessage)
	if !ok || secondData.Sequence != 2 || string(secondData.Data) != "second" {
		t.Fatalf("second delivered frame = %#v, want sequence 2 second", second)
	}
}
