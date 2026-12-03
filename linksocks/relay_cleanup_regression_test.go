package linksocks

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
)

type relayCleanupTestWriter struct{}

func (relayCleanupTestWriter) WriteMessage(BaseMessage) error { return nil }
func (relayCleanupTestWriter) Label() string                  { return "relay-cleanup-test" }

func TestDelayedDisconnectCleanupPreservesResumedChannel(t *testing.T) {
	delay := 30 * time.Millisecond
	relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption().WithChannelCleanupDelay(delay))
	defer relay.Close()

	channelID := uuid.New()
	oldWriter := relayCleanupTestWriter{}
	channel := relay.registerLogicalChannel(channelID, "tcp", oldWriter, oldWriter, channelPathRelay)
	queue := make(chan BaseMessage, 1)
	relay.messageQueues.Store(channelID, queue)

	relay.disconnectChannel(channelID)
	if err := channel.Switch(relayCleanupTestWriter{}, channelPathRelay); err != nil {
		t.Fatalf("resume channel: %v", err)
	}

	time.Sleep(5 * delay)
	if current, ok := relay.logicalChannel(channelID); !ok || current != channel {
		t.Fatal("delayed cleanup removed a channel that resumed before its cleanup deadline")
	}
	if current, ok := relay.messageQueues.Load(channelID); !ok || current != queue {
		t.Fatal("delayed cleanup removed the resumed channel's message queue")
	}
}

func TestImmediateDisconnectCleanupPreservesResumedChannel(t *testing.T) {
	relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	defer relay.Close()

	channelID := uuid.New()
	oldWriter := relayCleanupTestWriter{}
	channel := relay.registerLogicalChannel(channelID, "tcp", oldWriter, oldWriter, channelPathRelay)
	queue, ok := relay.messageQueues.Load(channelID)
	if !ok {
		t.Fatal("registered channel has no message queue")
	}
	_, writerGen := channel.writerSnapshot()
	if err := channel.Switch(relayCleanupTestWriter{}, channelPathRelay); err != nil {
		t.Fatalf("resume channel: %v", err)
	}

	relay.cleanupChannelStateIfCurrent(channelID, channel, writerGen)
	if current, ok := relay.logicalChannel(channelID); !ok || current != channel {
		t.Fatal("immediate cleanup removed a channel that resumed while setup was pending")
	}
	if current, ok := relay.messageQueues.Load(channelID); !ok || current != queue {
		t.Fatal("immediate cleanup removed the resumed channel's message queue")
	}
}

func TestDuplicateConnectWithoutResumeDoesNotReuseExistingChannel(t *testing.T) {
	relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	defer relay.Close()

	channelID := uuid.New()
	writer := relayCleanupTestWriter{}
	existing := relay.registerLogicalChannel(channelID, "tcp", writer, writer, channelPathRelay)

	err := relay.HandleNetworkConnection(context.Background(), writer, ConnectMessage{
		ChannelID: channelID,
		Protocol:  "tcp",
		Address:   "127.0.0.1",
		Port:      0,
	})
	if err == nil {
		t.Fatal("duplicate ConnectMessage without Resume was accepted")
	}
	if current, ok := relay.logicalChannel(channelID); !ok || current != existing {
		t.Fatal("duplicate ConnectMessage caused cleanup of the existing channel")
	}
}

func TestDirectChannelPreRegistrationIsAcceptedByNetworkHandler(t *testing.T) {
	relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	defer relay.Close()

	channelID := uuid.New()
	writer := &relayCleanupTestWriter{}
	request := ConnectMessage{ChannelID: channelID, Protocol: "tcp", Address: "127.0.0.1", Port: 0}
	channel := relay.registerLogicalChannel(channelID, request.Protocol, writer, writer, channelPathDirect)
	channel.setRequest(request)

	err := relay.HandleNetworkConnection(context.Background(), writer, request)
	if err == nil || err.Error() != "invalid port number: 0" {
		t.Fatalf("pre-registered direct channel handler error = %v, want invalid port validation", err)
	}
}

func TestRegisterLogicalChannelIfAbsentPreservesExistingQueue(t *testing.T) {
	relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	defer relay.Close()

	channelID := uuid.New()
	existingWriter := &relayCleanupTestWriter{}
	existing := relay.registerLogicalChannel(channelID, "tcp", existingWriter, existingWriter, channelPathRelay)
	queue, ok := relay.messageQueues.Load(channelID)
	if !ok {
		t.Fatal("existing channel has no message queue")
	}

	newWriter := &relayCleanupTestWriter{}
	channel, created := relay.registerLogicalChannelIfAbsent(channelID, "tcp", newWriter, newWriter, channelPathDirect)
	if created || channel != nil {
		t.Fatal("duplicate direct registration unexpectedly replaced the existing channel")
	}
	if current, ok := relay.logicalChannel(channelID); !ok || current != existing {
		t.Fatal("duplicate direct registration replaced the existing logical channel")
	}
	if current, ok := relay.messageQueues.Load(channelID); !ok || current != queue {
		t.Fatal("duplicate direct registration replaced the existing message queue")
	}
}

func TestRegisterLogicalChannelIfAbsentSerializesDuplicateConnects(t *testing.T) {
	relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	defer relay.Close()

	channelID := uuid.New()
	writer := relayCleanupTestWriter{}
	start := make(chan struct{})
	var wait sync.WaitGroup
	var created atomic.Int32

	for i := 0; i < 32; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			channel, ok := relay.registerLogicalChannelIfAbsent(channelID, "tcp", writer, writer, channelPathRelay)
			if ok {
				if channel == nil {
					t.Error("successful registration returned a nil channel")
				}
				created.Add(1)
			}
		}()
	}
	close(start)
	wait.Wait()

	if got := created.Load(); got != 1 {
		t.Fatalf("successful registrations = %d, want exactly one", got)
	}
	if _, ok := relay.logicalChannel(channelID); !ok {
		t.Fatal("the winning channel registration was not retained")
	}
}
