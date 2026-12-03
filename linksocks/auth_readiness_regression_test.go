package linksocks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rs/zerolog"
)

func TestRevokedTokenCannotCompletePendingAuthentication(t *testing.T) {
	for _, role := range []string{"forward", "reverse", "connector"} {
		t.Run(role, func(t *testing.T) {
			srv := NewLinkSocksServer(DefaultServerOption().WithLogger(zerolog.Nop()))
			t.Cleanup(srv.Close)
			const token = "pending-auth"
			if role == "forward" {
				if _, err := srv.AddForwardToken(token); err != nil {
					t.Fatal(err)
				}
			} else {
				reverseToken := token
				if role == "connector" {
					reverseToken = "provider"
				}
				if _, err := srv.AddReverseToken(&ReverseTokenOptions{Token: reverseToken, Port: 18080}); err != nil {
					t.Fatal(err)
				}
				if role == "connector" {
					if _, err := srv.AddConnectorToken(token, reverseToken); err != nil {
						t.Fatal(err)
					}
				}
			}
			ws, _ := newLifecycleWebSocketPair(t)
			hash := sha256.Sum256([]byte(token))
			request := httptest.NewRequest(http.MethodGet,
				fmt.Sprintf("/socket?token=%s&reverse=%t", hex.EncodeToString(hash[:]), role == "reverse"), nil)
			auth, ok := srv.authenticateWebSocketClient(ws, request)
			if !ok {
				t.Fatal("valid token did not authenticate")
			}
			if !srv.RemoveToken(token) {
				t.Fatal("token removal failed")
			}
			if srv.registerWebSocketClient(auth, ws) {
				t.Error("registration succeeded after token revocation")
			}
			if count := srv.GetClientCount(); count != 0 {
				t.Errorf("revoked token registered %d online clients", count)
			}
		})
	}
}

func TestServerShutdownClosesPendingAuthenticationSocket(t *testing.T) {
	reserved := reserveLifecyclePort(t)
	port := reserved.Addr().(*net.TCPAddr).Port
	if err := reserved.Close(); err != nil {
		t.Fatal(err)
	}
	srv := NewLinkSocksServer(DefaultServerOption().WithWSHost("127.0.0.1").WithWSPort(port).WithLogger(zerolog.Nop()))
	t.Cleanup(srv.Close)
	if err := srv.WaitReady(context.Background(), time.Second); err != nil {
		t.Fatal(err)
	}
	url := fmt.Sprintf("ws://127.0.0.1:%d/socket", port)
	ws, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.Close() })

	srv.Close()
	if err := ws.SetReadDeadline(time.Now().Add(300 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	_, _, err = ws.ReadMessage()
	if err == nil {
		t.Fatal("pending authentication socket remained usable after shutdown")
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		t.Fatal("server did not close the pending authentication socket on shutdown")
	}
}

func TestServerWaitReadyRetainsStartupError(t *testing.T) {
	blocker := reserveLifecyclePort(t)
	port := blocker.Addr().(*net.TCPAddr).Port
	srv := NewLinkSocksServer(DefaultServerOption().WithWSHost("127.0.0.1").WithWSPort(port).WithLogger(zerolog.Nop()))
	t.Cleanup(srv.Close)
	for attempt := 1; attempt <= 2; attempt++ {
		err := srv.WaitReady(context.Background(), 200*time.Millisecond)
		var bindErr *net.OpError
		if !errors.As(err, &bindErr) || bindErr.Op != "listen" {
			t.Errorf("WaitReady attempt %d: got %v, want the original bind failure", attempt, err)
		}
	}
}

func TestClientWaitReadyRetainsAuthenticationError(t *testing.T) {
	_, url := newClientLifecycleServer(t)
	client := NewLinkSocksClient("invalid-token", DefaultClientOption().WithWSURL(url).WithLogger(zerolog.Nop()))
	t.Cleanup(client.Close)
	for attempt := 1; attempt <= 2; attempt++ {
		err := client.WaitReady(context.Background(), 200*time.Millisecond)
		var authErr *nonRetriableError
		if !errors.As(err, &authErr) {
			t.Errorf("WaitReady attempt %d: got %v, want the original authentication failure", attempt, err)
		}
	}
}

func TestLatencyMeasurementIgnoresUnrelatedPong(t *testing.T) {
	local, peer := newLifecycleWebSocketPair(t)
	pingSeen := make(chan struct{}, 1)
	peer.conn.SetPingHandler(func(payload string) error {
		pingSeen <- struct{}{}
		return peer.conn.WriteControl(websocket.PongMessage, []byte(payload+"-unrelated"), time.Now().Add(time.Second))
	})
	localRead := make(chan error, 1)
	peerRead := make(chan error, 1)
	go func() {
		_, err := local.ReadMessage()
		localRead <- err
	}()
	go func() {
		_, err := peer.ReadMessage()
		peerRead <- err
	}()
	defer func() {
		_ = local.Close()
		_ = peer.Close()
		<-localRead
		<-peerRead
	}()
	latency, err := local.MeasureLatency(200 * time.Millisecond)
	select {
	case <-pingSeen:
	case <-time.After(time.Second):
		t.Fatal("peer never received the measurement ping")
	}
	if err == nil {
		t.Fatalf("unrelated pong completed the latency measurement: %v", latency)
	}
	if !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("expected a measurement timeout, got %v", err)
	}
}

func TestPendingAuthenticationInvalidatedOnTokenRecreation(t *testing.T) {
	srv := NewLinkSocksServer(DefaultServerOption().WithLogger(zerolog.Nop()))
	t.Cleanup(srv.Close)
	const token = "recreated"
	if _, err := srv.AddForwardToken(token); err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte(token))
	request := httptest.NewRequest(http.MethodGet, "/socket?token="+hex.EncodeToString(hash[:]), nil)
	old, _ := newLifecycleWebSocketPair(t)
	auth, ok := srv.authenticateWebSocketClient(old, request)
	if !ok {
		t.Fatal("initial authentication failed")
	}
	if !srv.RemoveToken(token) {
		t.Fatal("token removal failed")
	}
	if _, err := srv.AddForwardToken(token); err != nil {
		t.Fatal(err)
	}
	if srv.registerWebSocketClient(auth, old) {
		t.Fatal("old authentication survived token recreation")
	}
	fresh, _ := newLifecycleWebSocketPair(t)
	auth, ok = srv.authenticateWebSocketClient(fresh, request)
	if !ok || !srv.registerWebSocketClient(auth, fresh) {
		t.Fatal("new authentication failed")
	}
	if count := srv.GetClientCount(); count != 1 {
		t.Fatalf("registered %d clients, want 1", count)
	}
}

func TestConcurrentWaitReadyRetainsFailure(t *testing.T) {
	blocker := reserveLifecyclePort(t)
	srv := NewLinkSocksServer(DefaultServerOption().
		WithWSHost("127.0.0.1").
		WithWSPort(blocker.Addr().(*net.TCPAddr).Port).
		WithLogger(zerolog.Nop()))
	t.Cleanup(srv.Close)
	_, url := newClientLifecycleServer(t)
	client := NewLinkSocksClient("invalid-token", DefaultClientOption().WithWSURL(url).WithLogger(zerolog.Nop()))
	t.Cleanup(client.Close)

	for _, tc := range []struct {
		name  string
		wait  func(context.Context, time.Duration) error
		valid func(error) bool
	}{
		{"server", srv.WaitReady, func(err error) bool {
			var bindErr *net.OpError
			return errors.As(err, &bindErr) && bindErr.Op == "listen"
		}},
		{"client", client.WaitReady, func(err error) bool {
			var authErr *nonRetriableError
			return errors.As(err, &authErr)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const count = 8
			results := make(chan error, count)
			for i := 0; i < count; i++ {
				go func() { results <- tc.wait(context.Background(), time.Second) }()
			}
			for i := 0; i < count; i++ {
				if err := <-results; !tc.valid(err) {
					t.Errorf("waiter received %v instead of original failure", err)
				}
			}
		})
	}
}

func TestLatencyMeasurementMatchesConcurrentPongs(t *testing.T) {
	local, peer := newLifecycleWebSocketPair(t)
	pings := make(chan string, 8)
	peer.conn.SetPingHandler(func(payload string) error {
		pings <- payload
		return nil
	})
	localRead := make(chan error, 1)
	peerRead := make(chan error, 1)
	go func() {
		_, err := local.ReadMessage()
		localRead <- err
	}()
	go func() {
		_, err := peer.ReadMessage()
		peerRead <- err
	}()
	defer func() {
		_ = local.Close()
		_ = peer.Close()
		<-localRead
		<-peerRead
	}()

	first := make(chan error, 1)
	second := make(chan error, 1)
	go func() {
		_, err := local.MeasureLatency(2 * time.Second)
		first <- err
	}()
	readPing := func() string {
		t.Helper()
		select {
		case id := <-pings:
			return id
		case <-time.After(time.Second):
			t.Fatal("ping not received")
			return ""
		}
	}
	firstID := readPing()
	go func() {
		_, err := local.MeasureLatency(2 * time.Second)
		second <- err
	}()
	secondID := readPing()
	if firstID == secondID {
		t.Fatal("concurrent measurements reused ping identifier")
	}
	if err := local.Ping(); err != nil {
		t.Fatal(err)
	}
	heartbeatID := readPing()
	pong := func(id string) {
		t.Helper()
		if err := peer.conn.WriteControl(websocket.PongMessage, []byte(id), time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	pong(heartbeatID)
	pong(secondID)
	select {
	case err := <-second:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("second measurement did not receive its pong")
	}
	select {
	case err := <-first:
		t.Fatalf("first measurement completed before its pong: %v", err)
	default:
	}
	pong(firstID)
	select {
	case err := <-first:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("first measurement did not receive its pong")
	}
}
