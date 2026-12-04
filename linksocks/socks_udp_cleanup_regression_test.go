package linksocks

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
)

type socksUDPCleanupTestWriter struct{}

func (socksUDPCleanupTestWriter) WriteMessage(BaseMessage) error { return nil }
func (socksUDPCleanupTestWriter) Label() string                  { return "socks-udp-cleanup-test" }

func TestSocksUDPForwardClosesControlAndDatagramSocketsOnExit(t *testing.T) {
	relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	defer relay.Close()

	udpConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	controlConn, peerConn := net.Pipe()
	defer peerConn.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- relay.HandleSocksUDPForward(ctx, socksUDPCleanupTestWriter{}, udpConn, controlConn, uuid.New())
	}()

	time.Sleep(25 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("SOCKS UDP forwarding did not stop after context cancellation")
	}

	if _, err := peerConn.Write([]byte{1}); err == nil {
		t.Fatal("SOCKS UDP control connection remained open after forwarding stopped")
	}

	if _, _, err := udpConn.ReadFromUDP(make([]byte, 1)); err == nil {
		t.Fatal("SOCKS UDP datagram socket remained open after forwarding stopped")
	}
}
