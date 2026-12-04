package linksocks

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestReplacedSecureSessionCancellationDoesNotDisconnectChannel(t *testing.T) {
	hub, _, _, relay := newWarmTestHub(t)
	relay.option.ChannelCleanupDelay = 20 * time.Millisecond

	channelID := uuid.New()
	writer := &migrationTestWriter{}
	channel := relay.registerLogicalChannel(channelID, "tcp", writer, writer, channelPathRelay)
	queue := make(chan BaseMessage, 1)
	queue <- DataMessage{ChannelID: channelID, Sequence: 99}
	relay.messageQueues.Store(channelID, queue)

	old := newSecureResumeTestSession(hub, channelID)
	old.initiator = false
	replacement := newSecureResumeTestSession(hub, channelID)
	replacement.initiator = false
	if !hub.register(old) {
		t.Fatal("failed to register the initial secure session")
	}

	dispatchStarted := make(chan struct{})
	dispatchDone := make(chan struct{})
	go func() {
		close(dispatchStarted)
		old.dispatch(DisconnectMessage{ChannelID: channelID, CloseWrite: true})
		close(dispatchDone)
	}()
	<-dispatchStarted
	select {
	case <-dispatchDone:
		t.Fatal("half-close dispatch did not wait for the full queue")
	case <-time.After(50 * time.Millisecond):
	}

	if !hub.register(replacement) {
		t.Fatal("failed to register the replacement secure session")
	}
	select {
	case <-dispatchDone:
	case <-time.After(250 * time.Millisecond):
		t.Fatal("replaced session remained blocked after cancellation")
	}

	time.Sleep(50 * time.Millisecond)
	if current, ok := relay.logicalChannel(channelID); !ok || current != channel {
		t.Fatal("cancellation of a replaced session disconnected the active logical channel")
	}
	if current, ok := hub.session(channelID); !ok || current != replacement {
		t.Fatal("replacement secure session was not retained")
	}
}
