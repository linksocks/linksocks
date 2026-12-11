package linksocks

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
)

func TestSecureInboundBackpressureTerminatesSessionAndChannel(t *testing.T) {
	oldTimeout := channelQueueBackpressureTimeout
	channelQueueBackpressureTimeout = 20 * time.Millisecond
	defer func() { channelQueueBackpressureTimeout = oldTimeout }()

	relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	defer relay.Close()

	channelID := uuid.New()
	writer := &queueBackpressureWriter{messages: make(chan BaseMessage, 4)}
	relay.registerLogicalChannel(channelID, "tcp", writer, writer, channelPathRelay)

	hub := newServerSecureHub(relay, zerolog.Nop())
	session := &secureSession{
		hub:       hub,
		link:      writer,
		channelID: channelID,
		log:       zerolog.Nop(),
		inbound:   make(chan secureInboundFrame, 1),
		done:      make(chan struct{}),
		authWait:  make(chan struct{}),
	}
	session.inbound <- secureInboundFrame{ciphertext: []byte("occupied")}
	hub.sessions.Store(channelID, session)

	hub.deliver(channelID, []byte("overflow"))

	select {
	case <-session.done:
	case <-time.After(time.Second):
		t.Fatal("secure session remained open after inbound queue backpressure")
	}
	if _, ok := relay.logicalChannel(channelID); ok {
		t.Fatal("logical channel remained open after secure queue backpressure")
	}
	select {
	case msg := <-writer.messages:
		disconnect, ok := msg.(DisconnectMessage)
		if !ok || disconnect.ChannelID != channelID {
			t.Fatalf("peer notification = %#v, want channel disconnect", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("secure peer was not notified about queue backpressure")
	}
}

func TestSecureLocalQueueBackpressureTerminatesSessionAndChannel(t *testing.T) {
	oldTimeout := channelQueueBackpressureTimeout
	channelQueueBackpressureTimeout = 20 * time.Millisecond
	defer func() { channelQueueBackpressureTimeout = oldTimeout }()

	relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	defer relay.Close()

	channelID := uuid.New()
	writer := &queueBackpressureWriter{messages: make(chan BaseMessage, 4)}
	relay.registerLogicalChannel(channelID, "tcp", writer, writer, channelPathRelay)

	hub := newServerSecureHub(relay, zerolog.Nop())
	session := &secureSession{
		hub:       hub,
		link:      writer,
		channelID: channelID,
		log:       zerolog.Nop(),
		queue:     make(chan BaseMessage, 1),
		done:      make(chan struct{}),
		authWait:  make(chan struct{}),
	}
	hub.sessions.Store(channelID, session)
	session.queue <- DataMessage{ChannelID: channelID, Data: []byte("occupied")}

	err := session.deliverToQueue(DataMessage{ChannelID: channelID, Data: []byte("overflow")})
	session.handleQueueDeliveryError(err)

	select {
	case <-session.done:
	case <-time.After(time.Second):
		t.Fatal("secure session remained open after local queue backpressure")
	}
	if _, ok := relay.logicalChannel(channelID); ok {
		t.Fatal("logical channel remained open after local queue backpressure")
	}
}

func TestDirectReceiveBackpressureTerminatesChannel(t *testing.T) {
	oldTimeout := directQueueFullWait
	directQueueFullWait = 20 * time.Millisecond
	defer func() { directQueueFullWait = oldTimeout }()

	relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	defer relay.Close()

	channelID := uuid.New()
	writer := &queueBackpressureWriter{messages: make(chan BaseMessage, 4)}
	relay.registerLogicalChannel(channelID, "tcp", writer, writer, channelPathRelay)
	queueValue, ok := relay.messageQueues.Load(channelID)
	if !ok {
		t.Fatal("logical channel has no receive queue")
	}
	queue := queueValue.(chan BaseMessage)
	for i := 0; i < cap(queue); i++ {
		queue <- DataMessage{ChannelID: channelID, Data: []byte{byte(i)}}
	}

	client := &LinkSocksClient{relay: relay, log: zerolog.Nop()}
	client.deliverDataMessageUntil(DataMessage{ChannelID: channelID, Sequence: 1, Data: []byte("overflow")}, nil)

	if _, ok := relay.logicalChannel(channelID); ok {
		t.Fatal("direct receive queue overflow did not terminate the channel")
	}
	select {
	case msg := <-writer.messages:
		disconnect, ok := msg.(DisconnectMessage)
		if !ok || disconnect.ChannelID != channelID {
			t.Fatalf("peer notification = %#v, want channel disconnect", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("peer was not notified about direct receive queue backpressure")
	}
}
