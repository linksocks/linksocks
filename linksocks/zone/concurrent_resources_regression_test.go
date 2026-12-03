package zone

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestFrameQueueWaitsForSpaceForWholeFrame(t *testing.T) {
	queue := newFrameQueue(4)
	defer queue.close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	if !queue.push(ctx, []byte("abc")) {
		t.Fatal("initial frame was not queued")
	}
	done := make(chan bool, 1)
	go func() { done <- queue.push(ctx, []byte("de")) }()
	select {
	case <-done:
		t.Fatal("frame was queued despite insufficient remaining capacity")
	case <-time.After(50 * time.Millisecond):
	}
	if data, ok := queue.pop(); !ok || string(data) != "abc" {
		t.Fatalf("unexpected first frame: %q, %t", data, ok)
	}
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("waiting frame was not queued after space became available")
		}
	case <-ctx.Done():
		t.Fatal("queue did not wake the waiting producer")
	}
	if data, ok := queue.pop(); !ok || string(data) != "de" {
		t.Fatalf("unexpected second frame: %q, %t", data, ok)
	}
}

func TestConcurrentFirstIdentityLoadSucceeds(t *testing.T) {
	const workers = 32
	const rounds = 32
	type result struct {
		key []byte
		err error
	}
	for range rounds {
		path := filepath.Join(t.TempDir(), "zone.key")
		start := make(chan struct{})
		results := make(chan result, workers)
		for range workers {
			go func() {
				<-start
				key, err := loadIdentity(path)
				results <- result{key: key, err: err}
			}()
		}
		close(start)
		var first []byte
		var firstErr error
		failures := 0
		for range workers {
			got := <-results
			if got.err != nil {
				failures++
				if firstErr == nil {
					firstErr = got.err
				}
				continue
			}
			if first == nil {
				first = got.key
			} else if !bytes.Equal(first, got.key) {
				t.Error("concurrent callers loaded different identities")
			}
		}
		if failures != 0 {
			t.Errorf("%d of %d concurrent identity loads failed: %v", failures, workers, firstErr)
		}
	}
}
