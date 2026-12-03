package linksocks

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestWebBackendPreservesRequestURI(t *testing.T) {
	cases := []struct {
		name       string
		basePath   string
		requestURI string
		want       string
	}{
		{"plain", "/base", "/objects/item?view=raw", "/base/objects/item?view=raw"},
		{"escaped-request", "/base", "/objects/a%2Fb?view=raw", "/base/objects/a%2Fb?view=raw"},
		{"escaped-base", "/v%2F1", "/objects/item", "/v%2F1/objects/item"},
		{"empty-query", "/base", "/objects/item?", "/base/objects/item?"},
		{"escaped-boundary", "/base%2F", "/%2fobject?view=a%2Fb", "/base%2F/%2fobject?view=a%2Fb"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			received := make(chan string, 1)
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				received <- r.RequestURI
				_, _ = w.Write([]byte("ok"))
			}))
			defer origin.Close()
			target, err := buildBackendURL(origin.URL+tc.basePath, tc.requestURI)
			require.NoError(t, err)
			client := newWebHTTPClient(false)
			defer client.CloseIdleConnections()
			client.Timeout = time.Second
			response, err := client.Get(target)
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			select {
			case got := <-received:
				require.Equal(t, tc.want, got)
			case <-time.After(time.Second):
				t.Fatal("origin did not receive the request")
			}
		})
	}
}

func TestWebProviderClosesIdleBackendConnections(t *testing.T) {
	idle := make(chan struct{}, 1)
	closed := make(chan struct{}, 1)
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	origin.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateIdle:
			select {
			case idle <- struct{}{}:
			default:
			}
		case http.StateClosed:
			select {
			case closed <- struct{}{}:
			default:
			}
		}
	}
	origin.Start()
	defer origin.Close()

	responseDone := make(chan error, 1)
	releaseRelay := make(chan struct{})
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			responseDone <- err
			return
		}
		defer ws.Close()
		_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
		write := func(msg BaseMessage) error {
			data, err := PackMessageWithVersion(msg, ProtocolVersionV1)
			if err != nil {
				return err
			}
			return ws.WriteMessage(websocket.BinaryMessage, data)
		}
		read := func() (BaseMessage, error) {
			_, data, err := ws.ReadMessage()
			if err != nil {
				return nil, err
			}
			return ParseMessage(data)
		}
		exchange := func() error {
			if err := write(AuthResponseMessage{Success: true}); err != nil {
				return err
			}
			msg, err := read()
			if err != nil {
				return err
			}
			if _, ok := msg.(WebRegisterMessage); !ok {
				return fmt.Errorf("expected registration, got %T", msg)
			}
			if err := write(WebRegisterResponseMessage{Success: true, Host: "local.example", URL: "https://local.example"}); err != nil {
				return err
			}
			id := uuid.New()
			if err := write(WebRequestMessage{ChannelID: id, Method: "GET", Path: "/"}); err != nil {
				return err
			}
			msg, err = read()
			if err != nil {
				return err
			}
			resp, ok := msg.(WebResponseMessage)
			if !ok || resp.Status != http.StatusOK {
				return fmt.Errorf("unexpected response: %v", msg)
			}
			for {
				msg, err := read()
				if err != nil {
					return err
				}
				chunk, ok := msg.(WebDataMessage)
				if !ok {
					return fmt.Errorf("expected response body, got %T", msg)
				}
				if chunk.End {
					return nil
				}
			}
		}
		responseDone <- exchange()
		<-releaseRelay
	}))
	defer relay.Close()
	defer close(releaseRelay)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- RunWeb(ctx, WebOption{URL: relay.URL, Token: "local-test", Backends: []string{origin.URL}, NoReconnect: true, Logger: zerolog.Nop()})
	}()
	select {
	case err := <-responseDone:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("web response did not complete")
	}
	select {
	case <-idle:
	case <-time.After(time.Second):
		t.Fatal("backend connection did not become idle")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("web provider did not stop")
	}
	select {
	case <-closed:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("idle backend connection survived provider shutdown")
	}
}

func TestWebInvalidRelayURLReturnsConfigurationError(t *testing.T) {
	for _, tc := range []struct {
		url  string
		want string
	}{
		{"ftp://localhost", "unsupported server scheme"},
		{"ws:///socket", "server URL requires a hostname"},
	} {
		t.Run(tc.url, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			err := RunWeb(ctx, WebOption{
				URL: tc.url, Backends: []string{"http://127.0.0.1:1"},
				Logger: zerolog.Nop(),
			})
			require.Error(t, err)
			require.True(t, strings.Contains(err.Error(), tc.want), "expected invalid URL error, got %v", err)
		})
	}
}
