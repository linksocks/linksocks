package linksocks

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

type failingHTTPProxyBody struct {
	err error
}

func (b failingHTTPProxyBody) Read([]byte) (int, error) { return 0, b.err }
func (b failingHTTPProxyBody) Close() error             { return nil }

type blockingHTTPProxyBody struct {
	closed chan struct{}
	once   sync.Once
}

func (b *blockingHTTPProxyBody) Read([]byte) (int, error) {
	<-b.closed
	return 0, io.ErrClosedPipe
}

func (b *blockingHTTPProxyBody) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}

type httpProxyBodyErrorWriter struct{}

func (httpProxyBodyErrorWriter) WriteMessage(BaseMessage) error { return nil }
func (httpProxyBodyErrorWriter) Label() string                  { return "http-proxy-body-error-test" }

func TestHTTPAbsoluteProxyClosesBlockedRequestBodyWhenForwardingStops(t *testing.T) {
	option := NewDefaultRelayOption()
	option.FastOpen = true
	relay := NewRelay(zerolog.Nop(), option)
	defer relay.Close()

	serverConn, peerConn := net.Pipe()
	defer peerConn.Close()

	body := &blockingHTTPProxyBody{closed: make(chan struct{})}
	request := &http.Request{
		Method:        "POST",
		URL:           &url.URL{Scheme: "http", Host: "example.com", Path: "/upload"},
		Host:          "example.com",
		Header:        make(http.Header),
		Body:          body,
		ContentLength: 4,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	started := time.Now()
	err := relay.handleHTTPAbsoluteRequest(ctx, httpProxyBodyErrorWriter{}, newBufferedConn(serverConn), request)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("HTTP proxy error = %v, want context deadline exceeded", err)
	}
	select {
	case <-body.closed:
	case <-time.After(time.Second):
		t.Fatal("request body was not closed after forwarding stopped")
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("HTTP proxy shutdown took %s, want less than one second", elapsed)
	}
}

func TestHTTPAbsoluteProxyPropagatesRequestBodyReadFailure(t *testing.T) {
	bodyErr := errors.New("request body read failed")
	option := NewDefaultRelayOption()
	option.FastOpen = true
	relay := NewRelay(zerolog.Nop(), option)
	defer relay.Close()

	serverConn, peerConn := net.Pipe()
	defer peerConn.Close()

	request := &http.Request{
		Method:        "POST",
		URL:           &url.URL{Scheme: "http", Host: "example.com", Path: "/upload"},
		Host:          "example.com",
		Header:        make(http.Header),
		Body:          failingHTTPProxyBody{err: bodyErr},
		ContentLength: 4,
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	err := relay.handleHTTPAbsoluteRequest(ctx, httpProxyBodyErrorWriter{}, newBufferedConn(serverConn), request)
	if err == nil || !strings.Contains(err.Error(), bodyErr.Error()) {
		t.Fatalf("HTTP proxy error = %v, want request body read failure", err)
	}
}
