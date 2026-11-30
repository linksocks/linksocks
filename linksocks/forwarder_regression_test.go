package linksocks

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
)

func TestForwarderDeliversBytesReturnedWithEOF(t *testing.T) {
	for _, batching := range []bool{false, true} {
		name := "immediate"
		if batching {
			name = "batching"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := NewRelay(zerolog.Nop(), NewDefaultRelayOption().WithDynamicBatching(batching))
			defer r.Close()
			w := &migrationTestWriter{}
			errs := make(chan error, 4)
			manager := NewSendManager(ctx, zerolog.Nop(), uuid.New(), w, r, "tcp", errs)
			manager.ProcessReads(iotest.DataErrReader(strings.NewReader("last bytes")))
			messages := w.snapshot()
			if len(messages) != 1 {
				t.Fatalf("expected final data message, got %d", len(messages))
			}
			msg, ok := messages[0].(DataMessage)
			if !ok || string(msg.Data) != "last bytes" {
				t.Fatalf("last data message: %#v", messages[0])
			}
			select {
			case err := <-errs:
				if !errors.Is(err, io.EOF) {
					t.Fatalf("read error = %v, want EOF", err)
				}
			default:
				t.Fatal("read error was not reported")
			}
		})
	}
}

type failingBatchWriter struct{ calls int }

func (w *failingBatchWriter) WriteMessage(BaseMessage) error {
	w.calls++
	return errors.New("write failed")
}
func (w *failingBatchWriter) Label() string { return "failing-batch" }

func TestForwarderDoesNotResendFailedBatchOnExit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := NewRelay(zerolog.Nop(), NewDefaultRelayOption().WithDynamicBatching(true))
	defer r.Close()
	w := &failingBatchWriter{}
	errs := make(chan error, 8)
	manager := NewSendManager(ctx, zerolog.Nop(), uuid.New(), w, r, "tcp", errs)
	manager.ProcessReads(strings.NewReader("once"))
	if w.calls != 1 {
		t.Fatalf("failed batch was written %d times, want 1", w.calls)
	}
	if len(errs) != 1 {
		t.Fatalf("reported %d terminal errors, want 1", len(errs))
	}
}
