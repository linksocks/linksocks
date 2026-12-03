package main

import (
	"testing"
	"time"
)

func newTestWebHandle(notify bool) *webHandle {
	return &webHandle{
		done:              make(chan struct{}),
		registered:        make(chan struct{}),
		hostUpdateSignal:  make(chan struct{}, 1),
		notifyHostUpdates: notify,
	}
}

func TestWebHandleWaitHostUpdatePreservesRegistrationOrder(t *testing.T) {
	w := newTestWebHandle(true)
	w.setHost("first.example")
	w.setHost("second.example")

	for _, want := range []string{"first.example", "second.example"} {
		got, err := w.waitHostUpdate(time.Second)
		if err != nil {
			t.Fatalf("waitHostUpdate() error = %v", err)
		}
		if got != want {
			t.Fatalf("waitHostUpdate() = %q, want %q", got, want)
		}
	}
}

func TestWebHandleWaitHostUpdateTimeout(t *testing.T) {
	w := newTestWebHandle(true)
	got, err := w.waitHostUpdate(10 * time.Millisecond)
	if err != nil {
		t.Fatalf("waitHostUpdate() error = %v", err)
	}
	if got != "" {
		t.Fatalf("waitHostUpdate() = %q, want empty timeout result", got)
	}
}

func TestWebHandleWaitHostUpdateDrainsBeforeStop(t *testing.T) {
	w := newTestWebHandle(true)
	w.setHost("registered.example")
	close(w.done)

	got, err := w.waitHostUpdate(time.Second)
	if err != nil || got != "registered.example" {
		t.Fatalf("waitHostUpdate() = %q, %v; want registered host", got, err)
	}
	if _, err := w.waitHostUpdate(time.Second); err == nil {
		t.Fatal("waitHostUpdate() after stop returned no error")
	}
}

func TestWebHandleWaitHostUpdateRequiresOptIn(t *testing.T) {
	w := newTestWebHandle(false)
	if _, err := w.waitHostUpdate(time.Millisecond); err == nil {
		t.Fatal("waitHostUpdate() without notifications enabled returned no error")
	}
}
