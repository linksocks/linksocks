package linksocks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rs/zerolog"
)

func reserveLifecyclePort(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func waitLifecycleCondition(t *testing.T, condition func() bool, failure string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal(failure)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestReverseTokenPortReuseAfterEagerListenerRemoval(t *testing.T) {
	reserved := reserveLifecyclePort(t)
	port := reserved.Addr().(*net.TCPAddr).Port
	if err := reserved.Close(); err != nil {
		t.Fatal(err)
	}

	srv := NewLinkSocksServer(DefaultServerOption().
		WithWSHost("127.0.0.1").
		WithWSPort(0).
		WithSocksHost("127.0.0.1").
		WithSocksWaitClient(false).
		WithPortPool(NewPortPool([]int{port})).
		WithLogger(zerolog.Nop()))
	t.Cleanup(srv.Close)

	if _, err := srv.AddReverseToken(&ReverseTokenOptions{Token: "first", Port: port}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.WaitReady(ctx, time.Second); err != nil {
		t.Fatal(err)
	}

	state := func() (int, bool, bool) {
		srv.socketManager.mu.RLock()
		defer srv.socketManager.mu.RUnlock()
		sock, ok := srv.socketManager.sockets[port]
		if !ok {
			return 0, false, false
		}
		return sock.refCount, sock.closeTimer != nil, true
	}

	waitLifecycleCondition(t, func() bool {
		refs, _, exists := state()
		return exists && refs == 1
	}, "first token listener did not acquire a reference")

	if !srv.RemoveToken("first") {
		t.Fatal("could not remove first token")
	}
	waitLifecycleCondition(t, func() bool {
		refs, _, _ := state()
		return refs <= 0
	}, "removed token did not release listener")

	deadline := time.Now().Add(100 * time.Millisecond)
	for time.Now().Before(deadline) {
		refs, _, _ := state()
		if refs < 0 {
			t.Errorf("removing one token underflowed the listener reference count: %d", refs)
			break
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := srv.AddReverseToken(&ReverseTokenOptions{Token: "second", Port: port}); err != nil {
		t.Fatal(err)
	}
	waitLifecycleCondition(t, func() bool {
		refs, cleanup, exists := state()
		return exists && refs == 1 && !cleanup
	}, "reused listener does not have exactly one active reference")
}

func TestReverseListenerRecoversAfterOccupiedPortAndReconnect(t *testing.T) {
	blocker := reserveLifecyclePort(t)
	port := blocker.Addr().(*net.TCPAddr).Port
	reservedWS := reserveLifecyclePort(t)
	wsPort := reservedWS.Addr().(*net.TCPAddr).Port
	if err := reservedWS.Close(); err != nil {
		t.Fatal(err)
	}

	failed := make(chan struct{}, 1)
	srv := NewLinkSocksServer(DefaultServerOption().
		WithWSHost("127.0.0.1").
		WithWSPort(wsPort).
		WithSocksHost("127.0.0.1").
		WithSocksWaitClient(true).
		WithPortPool(NewPortPool([]int{port})).
		WithLogger(zerolog.New(lifecycleLogWriter{failed: failed}).Level(zerolog.DebugLevel)))
	t.Cleanup(srv.Close)
	const token = "recovery"
	if _, err := srv.AddReverseToken(&ReverseTokenOptions{Token: token, Port: port}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.WaitReady(ctx, time.Second); err != nil {
		t.Fatal(err)
	}

	hash := sha256.Sum256([]byte(token))
	url := fmt.Sprintf("ws://127.0.0.1:%d/socket?token=%s&reverse=true", wsPort, hex.EncodeToString(hash[:]))
	connect := func() *websocket.Conn {
		t.Helper()
		conn, _, err := websocket.DefaultDialer.Dial(url, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Fatalf("read authentication response: %v", err)
		}
		return conn
	}
	first := connect()
	select {
	case <-failed:
	case <-time.After(time.Second):
		// A fixed implementation may reject the first startup synchronously.
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if err := blocker.Close(); err != nil {
		t.Fatal(err)
	}
	waitLifecycleCondition(t, func() bool {
		return srv.GetTokenClientCount(token) == 0
	}, "first provider connection did not leave")
	_ = connect()
	address := fmt.Sprintf("127.0.0.1:%d", port)
	waitLifecycleCondition(t, func() bool {
		conn, err := net.DialTimeout("tcp", address, 50*time.Millisecond)
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	}, "local listener remains unavailable after the port is freed and the provider reconnects")
}
