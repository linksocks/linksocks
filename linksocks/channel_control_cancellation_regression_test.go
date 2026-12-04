package linksocks

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
)

func TestDeliverChannelControlStopsWhenOwnerContextIsCancelled(t *testing.T) {
	relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	defer relay.Close()

	channelID := uuid.New()
	queue := make(chan BaseMessage, 1)
	queue <- DataMessage{ChannelID: channelID}
	relay.messageQueues.Store(channelID, queue)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan bool, 1)
	go func() {
		done <- relay.deliverChannelControlUntil(channelID, DisconnectMessage{
			ChannelID:  channelID,
			CloseWrite: true,
		}, ctx.Done())
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case delivered := <-done:
		if delivered {
			t.Fatal("control message was reported delivered after cancellation")
		}
	case <-time.After(250 * time.Millisecond):
		t.Fatal("control delivery remained blocked after its owner context was cancelled")
	}
}
