package linksocks

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rs/zerolog"
)

func TestWebStartupCancellationStopsPendingRegistration(t *testing.T) {
	for _, phase := range []string{"authentication", "registration"} {
		t.Run(phase, func(t *testing.T) {
			waiting := make(chan struct{})
			release := make(chan struct{})
			relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer ws.Close()
				if phase == "registration" {
					frame, err := PackMessageWithVersion(AuthResponseMessage{Success: true}, ProtocolVersionV1)
					if err != nil || ws.WriteMessage(websocket.BinaryMessage, frame) != nil {
						return
					}
					if _, _, err := ws.ReadMessage(); err != nil {
						return
					}
				}
				close(waiting)
				<-release
			}))
			defer relay.Close()
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				done <- RunWeb(ctx, WebOption{
					URL: relay.URL, Token: "local-test",
					Backends:    []string{"http://127.0.0.1:1"},
					NoReconnect: true, Logger: zerolog.Nop(),
				})
			}()
			finished := false
			defer func() {
				cancel()
				close(release)
				if !finished {
					select {
					case <-done:
					case <-time.After(3 * time.Second):
						t.Error("web provider did not stop after the test relay closed")
					}
				}
			}()
			select {
			case <-waiting:
			case <-time.After(2 * time.Second):
				t.Fatal("web provider did not reach the expected startup phase")
			}
			cancel()
			select {
			case err := <-done:
				finished = true
				if !errors.Is(err, context.Canceled) {
					t.Errorf("expected context cancellation, got %v", err)
				}
			case <-time.After(300 * time.Millisecond):
				t.Fatal("web provider remained blocked after startup cancellation")
			}
		})
	}
}

func TestAutomaticReversePortAllocationSkipsOccupiedPort(t *testing.T) {
	blocker := reserveLifecyclePort(t)
	occupied := blocker.Addr().(*net.TCPAddr).Port
	availableListener := reserveLifecyclePort(t)
	available := availableListener.Addr().(*net.TCPAddr).Port
	if err := availableListener.Close(); err != nil {
		t.Fatal(err)
	}
	srv := NewLinkSocksServer(DefaultServerOption().
		WithWSHost("127.0.0.1").WithWSPort(0).
		WithSocksHost("127.0.0.1").WithSocksWaitClient(false).
		WithPortPool(NewPortPool([]int{occupied, available})).
		WithLogger(zerolog.Nop()))
	t.Cleanup(srv.Close)
	if err := srv.WaitReady(context.Background(), time.Second); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 32; i++ {
		token := fmt.Sprintf("auto-port-test-%d", i)
		result, err := srv.AddReverseToken(&ReverseTokenOptions{Token: token})
		if err != nil {
			t.Fatalf("automatic allocation failed with an available port remaining: %v", err)
		}
		if result.Port != available {
			t.Fatalf("allocated port = %d, want %d", result.Port, available)
		}
		if !srv.RemoveToken(token) {
			t.Fatal("could not release the allocated port")
		}
	}
}
