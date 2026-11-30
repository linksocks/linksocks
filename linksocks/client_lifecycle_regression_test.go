package linksocks

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func newClientLifecycleServer(t *testing.T) (*LinkSocksServer, string) {
	t.Helper()
	reserved := reserveLifecyclePort(t)
	port := reserved.Addr().(*net.TCPAddr).Port
	if err := reserved.Close(); err != nil {
		t.Fatal(err)
	}
	srv := NewLinkSocksServer(DefaultServerOption().WithWSHost("127.0.0.1").WithWSPort(port).WithLogger(zerolog.Nop()))
	t.Cleanup(srv.Close)
	if _, err := srv.AddForwardToken("lifecycle"); err != nil {
		t.Fatal(err)
	}
	if err := srv.WaitReady(context.Background(), time.Second); err != nil {
		t.Fatal(err)
	}
	return srv, fmt.Sprintf("ws://127.0.0.1:%d", port)
}

func TestClientRejectedAuthenticationDoesNotLeaveUsableSocket(t *testing.T) {
	_, url := newClientLifecycleServer(t)
	client := NewLinkSocksClient("invalid-token", DefaultClientOption().WithWSURL(url).WithLogger(zerolog.Nop()))
	t.Cleanup(client.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := client.WaitReady(ctx, time.Second); err == nil {
		t.Fatal("invalid token unexpectedly authenticated")
	} else {
		var authErr *nonRetriableError
		if !errors.As(err, &authErr) {
			t.Fatalf("expected authentication rejection, got %v", err)
		}
	}
	if ws := client.getNextWebSocket(); ws != nil {
		t.Errorf("rejected connection remains available in the client pool: %s", ws.Label())
	}
}

func TestClientConnectionPoolPreservesOutOfOrderWorkers(t *testing.T) {
	srv, url := newClientLifecycleServer(t)
	client := NewLinkSocksClient("lifecycle", DefaultClientOption().WithWSURL(url).WithThreads(2).WithLogger(zerolog.Nop()))
	t.Cleanup(client.Close)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 2)
	go func() {
		done <- client.maintainWebSocketConnection(ctx, 1)
	}()
	waitLifecycleCondition(t, func() bool {
		client.mu.RLock()
		defer client.mu.RUnlock()
		for _, ws := range client.websockets {
			if ws != nil && ws.Label() == "1" {
				return srv.GetTokenClientCount("lifecycle") == 1
			}
		}
		return false
	}, "worker 1 did not authenticate")
	go func() {
		done <- client.maintainWebSocketConnection(ctx, 0)
	}()
	waitLifecycleCondition(t, func() bool {
		return srv.GetTokenClientCount("lifecycle") == 2
	}, "worker 0 did not authenticate")
	waitLifecycleCondition(t, func() bool {
		client.mu.RLock()
		defer client.mu.RUnlock()
		labels := make(map[string]bool)
		for _, ws := range client.websockets {
			if ws != nil {
				labels[ws.Label()] = true
			}
		}
		return len(labels) == 2 && labels["0"] && labels["1"]
	}, "server has two authenticated workers, but client pool lost a connection")
	cancel()
	for i := 0; i < 2; i++ {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("connection worker did not stop")
		}
	}
}

func TestClientCanceledContextReleasesLocalListener(t *testing.T) {
	_, url := newClientLifecycleServer(t)
	reserved := reserveLifecyclePort(t)
	port := reserved.Addr().(*net.TCPAddr).Port
	address := reserved.Addr().String()
	if err := reserved.Close(); err != nil {
		t.Fatal(err)
	}
	client := NewLinkSocksClient("lifecycle", DefaultClientOption().
		WithWSURL(url).WithSocksHost("127.0.0.1").WithSocksPort(port).WithLogger(zerolog.Nop()))
	t.Cleanup(client.Close)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := client.WaitReady(ctx, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	disconnected := client.DisconnectedChan()
	cancel()
	select {
	case <-disconnected:
	case <-time.After(2 * time.Second):
		t.Fatal("client did not disconnect after context cancellation")
	}
	waitLifecycleCondition(t, func() bool {
		listener, err := net.Listen("tcp", address)
		if err != nil {
			return false
		}
		_ = listener.Close()
		return true
	}, "local listener remains bound after client context cancellation")
}

func TestServerCanceledServeContextStopsHTTPListener(t *testing.T) {
	reserved := reserveLifecyclePort(t)
	port := reserved.Addr().(*net.TCPAddr).Port
	address := reserved.Addr().String()
	if err := reserved.Close(); err != nil {
		t.Fatal(err)
	}
	srv := NewLinkSocksServer(DefaultServerOption().WithWSHost("127.0.0.1").WithWSPort(port).WithLogger(zerolog.Nop()))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	select {
	case <-srv.ready:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not become ready")
	}
	httpClient := &http.Client{Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	response, err := httpClient.Get("http://" + address)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("unexpected HTTP status %d", response.StatusCode)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return")
	}
	response, err = httpClient.Get("http://" + address)
	if err == nil {
		response.Body.Close()
		t.Errorf("HTTP listener still serves requests after Serve returned: %d", response.StatusCode)
	}
}
