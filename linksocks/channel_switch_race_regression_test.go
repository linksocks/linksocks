package linksocks

import (
	"runtime"
	"testing"
	"time"

	"github.com/google/uuid"
)

type switchToRelayRaceWriter struct {
	channel     *logicalChannel
	replacement MessageWriter
	started     chan struct{}
	done        chan struct{}
}

func (w *switchToRelayRaceWriter) WriteMessage(BaseMessage) error { return nil }

func (w *switchToRelayRaceWriter) Label() string { return "switch-race" }

func (w *switchToRelayRaceWriter) RefuseRelayFallback() bool {
	go func() {
		for !w.channel.mu.TryLock() {
			select {
			case <-w.started:
			default:
				close(w.started)
			}
		}
		w.channel.writer = w.replacement
		w.channel.path = channelPathDirect
		w.channel.writerGen++
		w.channel.wakeResumeWaitersLocked()
		w.channel.mu.Unlock()
		close(w.done)
	}()
	<-w.started
	time.Sleep(2 * time.Millisecond)
	return false
}

func TestSwitchToRelayDoesNotOverwriteConcurrentSealedWriter(t *testing.T) {
	oldProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(oldProcs)

	sealed := &sealedFailWriter{}
	fallback := &migrationTestWriter{}
	initial := &switchToRelayRaceWriter{
		replacement: sealed,
		started:     make(chan struct{}),
		done:        make(chan struct{}),
	}
	channel := newLogicalChannel(uuid.New(), "tcp", initial, fallback, channelPathDirect)
	initial.channel = channel

	if err := channel.switchToRelay(); err != nil {
		t.Fatalf("switch to relay: %v", err)
	}
	select {
	case <-initial.done:
	case <-time.After(time.Second):
		t.Fatal("concurrent direct writer switch did not complete")
	}

	if got := channel.currentWriter(); got != sealed {
		t.Fatalf("concurrent sealed writer was overwritten by %T", got)
	}
	if got := channel.Path(); got != string(channelPathDirect) {
		t.Fatalf("channel path = %q, want direct", got)
	}
}
