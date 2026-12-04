package linksocks

import (
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

type blockingFallbackMigrationWriter struct {
	started  chan struct{}
	release  chan struct{}
	mu       sync.Mutex
	messages []BaseMessage
}

func (w *blockingFallbackMigrationWriter) WriteMessage(msg BaseMessage) error {
	w.mu.Lock()
	w.messages = append(w.messages, msg)
	w.mu.Unlock()
	if _, ok := msg.(ChannelMigrateMessage); ok {
		close(w.started)
		<-w.release
	}
	return nil
}

func (w *blockingFallbackMigrationWriter) Label() string { return "blocking-fallback" }

func (w *blockingFallbackMigrationWriter) snapshot() []BaseMessage {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]BaseMessage(nil), w.messages...)
}

func TestSwitchToFallbackSerializesMigrationAndConcurrentWrites(t *testing.T) {
	channelID := uuid.New()
	fallback := &blockingFallbackMigrationWriter{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	channel := newLogicalChannel(channelID, "tcp", &recordingWriter{}, fallback, channelPathDirect)
	channel.enableMigration(true)
	channel.mu.Lock()
	channel.sequence = 1
	channel.pending[1] = DataMessage{ChannelID: channelID, Sequence: 1, Data: []byte("first")}
	channel.mu.Unlock()

	switchDone := make(chan error, 1)
	go func() {
		switchDone <- channel.switchToFallback("direct read failure")
	}()
	select {
	case <-fallback.started:
	case <-time.After(time.Second):
		t.Fatal("fallback migration message was not written")
	}

	writeStarted := make(chan struct{})
	writeDone := make(chan error, 1)
	go func() {
		close(writeStarted)
		writeDone <- channel.WriteMessage(DataMessage{ChannelID: channelID, Data: []byte("second")})
	}()
	<-writeStarted
	select {
	case err := <-writeDone:
		t.Fatalf("concurrent write completed before migration and pending replay finished: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(fallback.release)
	select {
	case err := <-switchDone:
		if err != nil {
			t.Fatalf("switch to fallback: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("fallback switch did not finish")
	}
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("write after fallback switch: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("concurrent write did not resume after fallback replay")
	}

	messages := fallback.snapshot()
	if len(messages) != 3 {
		t.Fatalf("fallback received %d messages, want migration + replayed first + new second", len(messages))
	}
	if _, ok := messages[0].(ChannelMigrateMessage); !ok {
		t.Fatalf("first fallback message has type %T, want ChannelMigrateMessage", messages[0])
	}
	first, ok := messages[1].(DataMessage)
	if !ok || first.Sequence != 1 || string(first.Data) != "first" {
		t.Fatalf("second fallback message = %#v, want sequence 1 first", messages[1])
	}
	second, ok := messages[2].(DataMessage)
	if !ok || second.Sequence != 2 || string(second.Data) != "second" {
		t.Fatalf("third fallback message = %#v, want sequence 2 second", messages[2])
	}
}
