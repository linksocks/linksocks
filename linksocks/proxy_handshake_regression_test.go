package linksocks

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func TestLocalProxyHandshakeHasDeadline(t *testing.T) {
	ctx := withProxyHandshakeTimeout(context.Background(), 20*time.Millisecond)
	relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	defer relay.Close()

	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()

	result := make(chan error, 1)
	go func() {
		result <- relay.HandleLocalProxyRequest(ctx, &queueBackpressureWriter{messages: make(chan BaseMessage, 1)}, serverConn, "", "")
	}()

	select {
	case err := <-result:
		if err == nil {
			t.Fatal("idle local proxy handshake unexpectedly succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal("idle local proxy handshake did not time out")
	}
}

func TestLocalProxyHandshakeTimeoutAfterPartialProtocol(t *testing.T) {
	ctx := withProxyHandshakeTimeout(context.Background(), 20*time.Millisecond)
	for _, input := range [][]byte{
		{0x05},
		[]byte("GET / HTTP/1.1\r\nHost: example.test\r\n"),
	} {
		relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
		serverConn, clientConn := net.Pipe()
		result := make(chan error, 1)
		go func() {
			result <- relay.HandleLocalProxyRequest(ctx, &queueBackpressureWriter{messages: make(chan BaseMessage, 1)}, serverConn, "", "")
		}()
		if _, err := clientConn.Write(input); err != nil {
			t.Fatalf("write partial handshake: %v", err)
		}
		select {
		case err := <-result:
			if err == nil {
				t.Fatal("partial local proxy handshake unexpectedly succeeded")
			}
		case <-time.After(time.Second):
			t.Fatal("partial local proxy handshake did not time out")
		}
		_ = clientConn.Close()
		relay.Close()
	}
}

func TestProxyHandshakeLimiterBoundsConcurrentHandshakes(t *testing.T) {
	limiter := newProxyHandshakeLimiter(1)
	release, ok := limiter.tryAcquire()
	if !ok {
		t.Fatal("first handshake slot was not available")
	}
	if _, ok := limiter.tryAcquire(); ok {
		t.Fatal("limiter admitted more handshakes than its capacity")
	}
	release()

	nextRelease, ok := limiter.tryAcquire()
	if !ok {
		t.Fatal("released handshake slot was not reusable")
	}
	nextRelease()
}

func TestCompletingProxyHandshakeReleasesLimiterSlot(t *testing.T) {
	limiter := newProxyHandshakeLimiter(1)
	release, ok := limiter.tryAcquire()
	if !ok {
		t.Fatal("handshake slot was not available")
	}
	ctx := withProxyHandshakeLease(context.Background(), release)
	completeProxyHandshake(ctx, nil)

	nextRelease, ok := limiter.tryAcquire()
	if !ok {
		t.Fatal("parsing a proxy request did not release its handshake slot")
	}
	nextRelease()
}
