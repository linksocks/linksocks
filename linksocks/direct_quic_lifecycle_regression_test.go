package linksocks

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/quic-go/quic-go"
	"github.com/rs/zerolog"
)

func TestDirectQUICManagerConcurrentConnectReturnsSameConnection(t *testing.T) {
	packetA, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer packetA.Close()
	packetB, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer packetB.Close()

	sessionID := uuid.New()
	key := []byte("concurrent-connect-key")
	managerA, err := NewDirectQUICManagerWithHandshakeTimeout(packetA, sessionID, key, zerolog.Nop(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer managerA.Close()
	managerB, err := NewDirectQUICManagerWithHandshakeTimeout(packetB, sessionID, key, zerolog.Nop(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer managerB.Close()

	addrB := packetB.LocalAddr().(*net.UDPAddr)
	candidateB := []DirectCandidate{{Addr: addrB.IP.String(), Port: addrB.Port}}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	start := make(chan struct{})
	type result struct {
		conn *quic.Conn
		err  error
	}
	resultsA := make(chan result, 2)
	resultB := make(chan result, 1)
	connectA := func() {
		<-start
		conn, err := managerA.Connect(ctx, candidateB, false)
		resultsA <- result{conn: conn, err: err}
	}
	go connectA()
	go connectA()
	go func() {
		<-start
		conn, err := managerB.Connect(ctx, nil, true)
		resultB <- result{conn: conn, err: err}
	}()
	close(start)

	a1, a2 := <-resultsA, <-resultsA
	b := <-resultB
	for i, got := range []result{a1, a2, b} {
		if got.err != nil {
			t.Fatalf("concurrent Connect result %d failed: %v", i, got.err)
		}
		if got.conn == nil {
			t.Fatalf("concurrent Connect result %d returned a nil connection", i)
		}
	}
	if a1.conn != a2.conn {
		t.Fatal("concurrent calls on one manager returned different QUIC connections")
	}
	if managerA.Active() != a1.conn || managerB.Active() != b.conn {
		t.Fatal("managers did not retain the connections returned by Connect")
	}
}

func TestDirectQUICManagerCloseUnblocksConnect(t *testing.T) {
	packetConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer packetConn.Close()

	manager, err := NewDirectQUICManager(packetConn, uuid.New(), []byte("lifecycle-key"), zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := manager.Connect(ctx, nil, true)
		done <- err
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		manager.mu.Lock()
		listening := manager.listener != nil
		manager.mu.Unlock()
		if listening {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("direct QUIC manager did not start its listener")
		}
		time.Sleep(time.Millisecond)
	}

	started := time.Now()
	if err := manager.Close(); err != nil {
		t.Fatalf("close direct QUIC manager: %v", err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Connect unexpectedly succeeded after manager close")
		}
		if time.Since(started) > 250*time.Millisecond {
			t.Fatalf("Connect took too long to stop after manager close: %v", time.Since(started))
		}
	case <-time.After(100 * time.Millisecond):
		cancel()
		<-done
		t.Fatal("closing the direct QUIC manager did not unblock Connect")
	}
}
