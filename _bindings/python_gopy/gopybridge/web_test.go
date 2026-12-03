package linksocks

import (
	"testing"
	"time"
)

func newTestWeb(notify bool) *Web {
	return &Web{
		done:              make(chan struct{}),
		registered:        make(chan struct{}),
		hostUpdateSignal:  make(chan struct{}, 1),
		notifyHostUpdates: notify,
	}
}

func TestWebWaitHostUpdatePreservesRegistrationOrder(t *testing.T) {
	w := newTestWeb(true)
	w.setHost("first.example")
	w.setHost("second.example")

	for _, want := range []string{"first.example", "second.example"} {
		got, err := w.WaitHostUpdate(time.Second)
		if err != nil {
			t.Fatalf("WaitHostUpdate() error = %v", err)
		}
		if got != want {
			t.Fatalf("WaitHostUpdate() = %q, want %q", got, want)
		}
	}
}

func TestWebWaitHostUpdateTimeout(t *testing.T) {
	w := newTestWeb(true)
	got, err := w.WaitHostUpdate(10 * time.Millisecond)
	if err != nil {
		t.Fatalf("WaitHostUpdate() error = %v", err)
	}
	if got != "" {
		t.Fatalf("WaitHostUpdate() = %q, want empty timeout result", got)
	}
}

func TestWebWaitHostUpdateDrainsBeforeStop(t *testing.T) {
	w := newTestWeb(true)
	w.setHost("registered.example")
	close(w.done)

	got, err := w.WaitHostUpdate(time.Second)
	if err != nil || got != "registered.example" {
		t.Fatalf("WaitHostUpdate() = %q, %v; want registered host", got, err)
	}
	if _, err := w.WaitHostUpdate(time.Second); err == nil {
		t.Fatal("WaitHostUpdate() after stop returned no error")
	}
}

func TestWebWaitHostUpdateRequiresOptIn(t *testing.T) {
	w := newTestWeb(false)
	if _, err := w.WaitHostUpdate(time.Millisecond); err == nil {
		t.Fatal("WaitHostUpdate() without notifications enabled returned no error")
	}
}
