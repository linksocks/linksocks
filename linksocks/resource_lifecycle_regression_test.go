package linksocks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func TestSocksServerCancellationReleasesOnlyItsListenerReference(t *testing.T) {
	srv := NewLinkSocksServer(DefaultServerOption().WithLogger(zerolog.Nop()))
	t.Cleanup(srv.Close)
	const port = 0
	if _, err := srv.socketManager.GetListener(port); err != nil {
		t.Fatal(err)
	}
	defer srv.socketManager.ReleaseListener(port)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- srv.runSocksServer(ctx, "listener-owner", port)
	}()

	state := func() (int, bool) {
		srv.socketManager.mu.RLock()
		defer srv.socketManager.mu.RUnlock()
		sock := srv.socketManager.sockets[port]
		if sock == nil {
			return -1, true
		}
		return sock.refCount, sock.closeTimer != nil
	}

	deadline := time.Now().Add(time.Second)
	for {
		if refs, _ := state(); refs == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("server did not acquire its listener reference")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("server did not stop after cancellation")
	}

	deadline = time.Now().Add(100 * time.Millisecond)
	for {
		refs, cleanupScheduled := state()
		if refs != 1 || cleanupScheduled {
			t.Fatalf("stopping one listener owner affected the other: refs=%d cleanup=%v", refs, cleanupScheduled)
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
}

type lifecycleLogWriter struct {
	failed chan struct{}
}

func (w lifecycleLogWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "SOCKS server error") {
		select {
		case w.failed <- struct{}{}:
		default:
		}
	}
	return len(p), nil
}

func TestFailedSocksListenerStartClearsTask(t *testing.T) {
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	port := blocker.Addr().(*net.TCPAddr).Port
	failed := make(chan struct{}, 1)
	logger := zerolog.New(lifecycleLogWriter{failed: failed}).Level(zerolog.DebugLevel)
	srv := NewLinkSocksServer(DefaultServerOption().WithSocksHost("127.0.0.1").WithLogger(logger))
	t.Cleanup(srv.Close)

	const token = "listener-start"
	if _, err := srv.AddReverseToken(&ReverseTokenOptions{Token: token, Port: port}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv.startReverseSocksServer(ctx, token, nil)
	select {
	case <-failed:
	case <-time.After(time.Second):
		t.Fatal("expected a failed listener startup")
	}

	deadline := time.Now().Add(250 * time.Millisecond)
	for {
		srv.mu.RLock()
		_, running := srv.socksTasks[port]
		srv.mu.RUnlock()
		if !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("failed listener startup remains registered as a running task")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestRemovedTokensReleaseHashIndexes(t *testing.T) {
	srv := NewLinkSocksServer(DefaultServerOption().WithLogger(zerolog.Nop()))
	t.Cleanup(srv.Close)
	if _, err := srv.AddForwardToken("forward"); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.AddReverseToken(&ReverseTokenOptions{Token: "reverse", Port: 18080}); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.AddConnectorToken("connector", "reverse"); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.AddConnectorToken("dependent", "reverse"); err != nil {
		t.Fatal(err)
	}

	for _, token := range []string{"forward", "connector", "reverse"} {
		if !srv.RemoveToken(token) {
			t.Fatalf("could not remove %s", token)
		}
	}
	srv.mu.RLock()
	defer srv.mu.RUnlock()
	for _, token := range []string{"forward", "connector", "reverse", "dependent"} {
		t.Run(token, func(t *testing.T) {
			hash := sha256.Sum256([]byte(token))
			if _, exists := srv.sha256TokenMap[hex.EncodeToString(hash[:])]; exists {
				t.Errorf("removed token %q left a hash index", token)
			}
		})
	}
}
