package linksocks

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
)

type queueBackpressureWriter struct {
	messages chan BaseMessage
}

func (w *queueBackpressureWriter) WriteMessage(msg BaseMessage) error {
	w.messages <- msg
	return nil
}

func (w *queueBackpressureWriter) Label() string {
	return "queue-backpressure-test"
}

func TestEnqueueChannelMessageReturnsBackpressureAfterTimeout(t *testing.T) {
	queue := make(chan BaseMessage, 1)
	queue <- DataMessage{Data: []byte("occupied")}

	err := enqueueChannelMessageWithTimeout(queue, DataMessage{Data: []byte("next")}, 20*time.Millisecond, nil, nil)
	if !errors.Is(err, errChannelQueueBackpressure) {
		t.Fatalf("enqueue error = %v, want queue backpressure", err)
	}
	if len(queue) != 1 {
		t.Fatalf("queue length = %d, want the original message to remain", len(queue))
	}
}

func TestSecureSessionBackpressureDoesNotBlockSharedDispatcher(t *testing.T) {
	oldWait := sharedDispatcherBackpressureWait
	sharedDispatcherBackpressureWait = 20 * time.Millisecond
	defer func() { sharedDispatcherBackpressureWait = oldWait }()

	session := &secureSession{
		inbound: make(chan secureInboundFrame, 1),
		done:    make(chan struct{}),
	}
	session.inbound <- secureInboundFrame{ciphertext: []byte("occupied")}

	started := time.Now()
	err := session.deliver([]byte("next"))
	if !errors.Is(err, errChannelQueueBackpressure) {
		t.Fatalf("deliver error = %v, want backpressure", err)
	}
	if elapsed := time.Since(started); elapsed > 250*time.Millisecond {
		t.Fatalf("secure delivery blocked shared dispatcher for %s", elapsed)
	}
}

func TestRelayOrphanDataUsesCallerBackpressureTimeout(t *testing.T) {
	relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	defer relay.Close()
	channelID := uuid.New()
	od := newOrphanData()
	for i := 0; i < cap(od.queue); i++ {
		od.queue <- DataMessage{ChannelID: channelID, Sequence: uint64(i + 1)}
	}
	relay.orphanMu.Lock()
	relay.orphanData[channelID] = od
	relay.orphanMu.Unlock()

	started := time.Now()
	relay.bufferOrphanDataWithTimeout(
		DataMessage{ChannelID: channelID, Sequence: uint64(cap(od.queue) + 1)},
		20*time.Millisecond,
	)
	if elapsed := time.Since(started); elapsed > 250*time.Millisecond {
		t.Fatalf("orphan data delivery blocked caller for %s", elapsed)
	}
	relay.orphanMu.Lock()
	_, exists := relay.orphanData[channelID]
	relay.orphanMu.Unlock()
	if exists {
		t.Fatal("orphan queue remained registered after backpressure")
	}
}

func TestClientMessageDispatcherBackpressureIsChannelScoped(t *testing.T) {
	oldWait := sharedDispatcherBackpressureWait
	sharedDispatcherBackpressureWait = 20 * time.Millisecond
	defer func() { sharedDispatcherBackpressureWait = oldWait }()

	relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	defer relay.Close()
	client := &LinkSocksClient{relay: relay, log: zerolog.Nop()}
	ws, peer := newLifecycleWebSocketPair(t)

	blockedChannelID := uuid.New()
	activeChannelID := uuid.New()
	blockedQueue := make(chan BaseMessage, 1)
	blockedQueue <- DataMessage{ChannelID: blockedChannelID, Data: []byte("occupied")}
	activeQueue := make(chan BaseMessage, 1)
	relay.messageQueues.Store(blockedChannelID, blockedQueue)
	relay.messageQueues.Store(activeChannelID, activeQueue)

	ctx, cancel := context.WithCancel(context.Background())
	dispatchDone := make(chan struct{})
	go func() {
		defer close(dispatchDone)
		_ = client.messageDispatcher(ctx, ws)
	}()
	defer func() {
		cancel()
		_ = ws.Close()
		<-dispatchDone
	}()

	if err := peer.WriteMessage(DataMessage{ChannelID: blockedChannelID, Data: []byte("overflow")}); err != nil {
		t.Fatal(err)
	}
	if err := peer.WriteMessage(DataMessage{ChannelID: activeChannelID, Data: []byte("deliver")}); err != nil {
		t.Fatal(err)
	}

	select {
	case message := <-activeQueue:
		data, ok := message.(DataMessage)
		if !ok {
			t.Fatalf("active channel received %T, want DataMessage", message)
		}
		if string(data.Data) != "deliver" {
			t.Fatalf("active channel data = %q, want deliver", data.Data)
		}
	case <-time.After(time.Second):
		t.Fatal("a saturated channel blocked delivery to another channel on the same WebSocket")
	}

	if _, exists := relay.messageQueues.Load(blockedChannelID); exists {
		t.Fatal("the overloaded channel was not terminated")
	}
}

func TestOrphanDataCloseReleasesBlockedSender(t *testing.T) {
	od := newOrphanData()
	for i := 0; i < cap(od.queue); i++ {
		od.queue <- DataMessage{Data: []byte{byte(i)}}
	}

	result := make(chan error, 1)
	go func() {
		result <- od.enqueue(DataMessage{Data: []byte("blocked")}, nil)
	}()
	time.Sleep(10 * time.Millisecond)
	od.close()

	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("enqueue error = %v, want cancellation after queue close", err)
		}
	case <-time.After(time.Second):
		t.Fatal("closing the orphan queue did not release its blocked sender")
	}
}
func TestOrphanDataNotifySpaceReleasesBlockedSender(t *testing.T) {
	od := newOrphanData()
	for i := 0; i < cap(od.queue); i++ {
		od.queue <- DataMessage{Sequence: uint64(i + 1)}
	}

	result := make(chan error, 1)
	go func() {
		result <- od.enqueue(DataMessage{Sequence: uint64(cap(od.queue) + 1)}, nil)
	}()
	time.Sleep(10 * time.Millisecond)

	<-od.queue
	od.notifySpace()

	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("enqueue after a queue read = %v, want success", err)
		}
	case <-time.After(time.Second):
		t.Fatal("reading from the orphan queue did not release a blocked sender")
	}
}

func TestRelayFlushOrphanDataRoutesWaitingSenderAfterBufferedMessages(t *testing.T) {
	relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	defer relay.Close()

	channelID := uuid.New()
	od := newOrphanData()
	queue := make(chan BaseMessage, cap(od.queue)+1)
	relay.messageQueues.Store(channelID, queue)
	for i := 0; i < cap(od.queue); i++ {
		od.queue <- DataMessage{ChannelID: channelID, Sequence: uint64(i + 1)}
	}
	relay.orphanMu.Lock()
	relay.orphanData[channelID] = od
	relay.orphanMu.Unlock()

	senderDone := make(chan struct{})
	go func() {
		relay.bufferOrphanData(DataMessage{ChannelID: channelID, Sequence: uint64(cap(od.queue) + 1)})
		close(senderDone)
	}()
	time.Sleep(10 * time.Millisecond)

	relay.flushOrphanData(channelID, queue)

	select {
	case <-senderDone:
	case <-time.After(time.Second):
		t.Fatal("sender was not released after orphan data drained")
	}
	for i := 0; i < cap(od.queue)+1; i++ {
		select {
		case msg := <-queue:
			data, ok := msg.(DataMessage)
			if !ok || data.Sequence != uint64(i+1) {
				t.Fatalf("message %d = %#v, want sequence %d", i, msg, i+1)
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for message %d", i)
		}
	}
}

func TestRelayOrphanQueueBackpressureTerminatesChannel(t *testing.T) {
	oldTimeout := channelQueueBackpressureTimeout
	channelQueueBackpressureTimeout = 20 * time.Millisecond
	defer func() { channelQueueBackpressureTimeout = oldTimeout }()

	relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	defer relay.Close()

	channelID := uuid.New()
	writer := &queueBackpressureWriter{messages: make(chan BaseMessage, 4)}
	relay.registerLogicalChannel(channelID, "tcp", writer, writer, channelPathRelay)

	od := newOrphanData()
	for i := 0; i < cap(od.queue); i++ {
		od.queue <- DataMessage{ChannelID: channelID, Data: []byte{byte(i)}}
	}
	relay.orphanMu.Lock()
	relay.orphanData[channelID] = od
	relay.orphanMu.Unlock()

	relay.bufferOrphanData(DataMessage{ChannelID: channelID, Data: []byte("overflow")})

	if _, ok := relay.logicalChannel(channelID); ok {
		t.Fatal("channel remained active after its orphan queue stayed full")
	}
	select {
	case msg := <-writer.messages:
		disconnect, ok := msg.(DisconnectMessage)
		if !ok || disconnect.ChannelID != channelID || disconnect.Error == "" {
			t.Fatalf("peer notification = %#v, want a channel disconnect", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("peer was not notified when the orphan queue overflowed")
	}
}

func TestRelayFlushOrphanDataPreservesOrderUnderBackpressure(t *testing.T) {
	oldTimeout := channelQueueBackpressureTimeout
	channelQueueBackpressureTimeout = 100 * time.Millisecond
	defer func() { channelQueueBackpressureTimeout = oldTimeout }()

	relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	defer relay.Close()

	channelID := uuid.New()
	queue := make(chan BaseMessage, 1)
	queue <- DataMessage{ChannelID: channelID, Data: []byte("existing")}

	od := newOrphanData()
	od.queue <- DataMessage{ChannelID: channelID, Data: []byte("first")}
	od.queue <- DataMessage{ChannelID: channelID, Data: []byte("second")}
	relay.orphanMu.Lock()
	relay.orphanData[channelID] = od
	relay.orphanMu.Unlock()

	received := make(chan BaseMessage, 3)
	go func() {
		for i := 0; i < 3; i++ {
			received <- <-queue
		}
	}()

	relay.flushOrphanData(channelID, queue)
	want := []string{"existing", "first", "second"}
	for i, expected := range want {
		select {
		case msg := <-received:
			data, ok := msg.(DataMessage)
			if !ok || string(data.Data) != expected {
				t.Fatalf("message %d = %#v, want %q", i, msg, expected)
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for message %d", i)
		}
	}
}
func TestRelayFlushOrphanDataKeepsQueueForSubsequentMessages(t *testing.T) {
	relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	defer relay.Close()

	channelID := uuid.New()
	queue := make(chan BaseMessage, 4)
	od := newOrphanData()
	od.queue <- DataMessage{ChannelID: channelID, Sequence: 1}
	relay.orphanMu.Lock()
	relay.orphanData[channelID] = od
	relay.orphanMu.Unlock()

	relay.messageQueues.Store(channelID, queue)
	relay.flushOrphanData(channelID, queue)

	first := receiveDataSequence(t, queue, 1)
	if first != 1 {
		t.Fatalf("first sequence = %d, want 1", first)
	}

	relay.bufferOrphanData(DataMessage{ChannelID: channelID, Sequence: 2})
	if got := receiveDataSequence(t, queue, 1); got != 2 {
		t.Fatalf("second sequence = %d, want 2", got)
	}
	if _, ok := relay.orphanData[channelID]; !ok {
		t.Fatal("bound orphan queue was removed before channel cleanup")
	}
}

func receiveDataSequence(t *testing.T, queue <-chan BaseMessage, timeoutSeconds int) uint64 {
	t.Helper()
	select {
	case msg := <-queue:
		data, ok := msg.(DataMessage)
		if !ok {
			t.Fatalf("message = %#v, want DataMessage", msg)
		}
		return data.Sequence
	case <-time.After(time.Duration(timeoutSeconds) * time.Second):
		t.Fatal("timed out waiting for queued data")
		return 0
	}
}

func TestServerLocalQueueBackpressureTerminatesChannel(t *testing.T) {
	oldTimeout := sharedDispatcherBackpressureWait
	sharedDispatcherBackpressureWait = 20 * time.Millisecond
	defer func() { sharedDispatcherBackpressureWait = oldTimeout }()

	server := NewLinkSocksServer(&ServerOption{Logger: zerolog.Nop()})
	defer server.Close()

	channelID := uuid.New()
	writer := &queueBackpressureWriter{messages: make(chan BaseMessage, 4)}
	server.relay.registerLogicalChannel(channelID, "tcp", writer, writer, channelPathRelay)
	queue := make(chan BaseMessage, 1)
	queue <- DataMessage{ChannelID: channelID, Data: []byte("occupied")}
	server.relay.messageQueues.Store(channelID, queue)

	server.enqueueLocalChannelMessage(channelID, queue, DataMessage{ChannelID: channelID, Data: []byte("overflow")}, nil)

	if _, ok := server.relay.logicalChannel(channelID); ok {
		t.Fatal("server kept a channel alive after its local receive queue overflowed")
	}
}

func TestConnectorOrphanQueueBackpressureTerminatesChannel(t *testing.T) {
	oldTimeout := sharedDispatcherBackpressureWait
	sharedDispatcherBackpressureWait = 20 * time.Millisecond
	defer func() { sharedDispatcherBackpressureWait = oldTimeout }()

	server := NewLinkSocksServer(&ServerOption{Logger: zerolog.Nop()})
	defer server.Close()

	channelID := uuid.New()
	writer := &queueBackpressureWriter{messages: make(chan BaseMessage, 4)}
	server.relay.registerLogicalChannel(channelID, "tcp", writer, writer, channelPathRelay)
	od := newOrphanData()
	for i := 0; i < cap(od.queue); i++ {
		od.queue <- DataMessage{ChannelID: channelID, Data: []byte{byte(i)}}
	}
	server.connCache.mu.Lock()
	server.connCache.orphanQueues[channelID] = od
	server.connCache.mu.Unlock()

	server.routeConnectorPayload(channelID, DataMessage{ChannelID: channelID, Data: []byte("overflow")}, nil)

	if _, ok := server.relay.logicalChannel(channelID); ok {
		t.Fatal("server kept a channel alive after its connector queue overflowed")
	}
}
