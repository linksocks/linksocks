package linksocks

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/quic-go/quic-go"
)

func newDirectQUICAuthTestPair(t *testing.T) (*quic.Conn, *quic.Conn) {
	t.Helper()

	serverPacket, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	clientPacket, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		_ = serverPacket.Close()
		t.Fatal(err)
	}

	serverTransport := &quic.Transport{Conn: serverPacket}
	clientTransport := &quic.Transport{Conn: clientPacket}
	var listener *quic.Listener
	var clientConn, serverConn *quic.Conn
	t.Cleanup(func() {
		if clientConn != nil {
			_ = clientConn.CloseWithError(0, "test complete")
		}
		if serverConn != nil {
			_ = serverConn.CloseWithError(0, "test complete")
		}
		if listener != nil {
			_ = listener.Close()
		}
		_ = clientTransport.Close()
		_ = serverTransport.Close()
		_ = clientPacket.Close()
		_ = serverPacket.Close()
	})

	serverTLS, err := newEphemeralDirectQUICTLSConfig()
	if err != nil {
		t.Fatal(err)
	}
	conf := &quic.Config{
		HandshakeIdleTimeout: 2 * time.Second,
		MaxIdleTimeout:       10 * time.Second,
		KeepAlivePeriod:      2 * time.Second,
	}
	listener, err = serverTransport.Listen(serverTLS, conf)
	if err != nil {
		t.Fatal(err)
	}

	setupCtx, cancelSetup := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelSetup()
	clientConn, err = clientTransport.Dial(setupCtx, serverPacket.LocalAddr(), newDirectQUICClientTLSConfig(), conf)
	if err != nil {
		t.Fatal(err)
	}
	serverConn, err = listener.Accept(setupCtx)
	if err != nil {
		t.Fatal(err)
	}
	return clientConn, serverConn
}

func waitForDirectQUICAuthDeadline(t *testing.T, done <-chan error, closePeer func(), limit time.Duration) {
	t.Helper()
	started := time.Now()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("authentication unexpectedly succeeded without a complete peer handshake")
		}
		if elapsed := time.Since(started); elapsed > limit {
			t.Fatalf("authentication returned after %s, exceeding %s", elapsed, limit)
		}
	case <-time.After(limit):
		closePeer()
		<-done
		t.Fatalf("authentication did not stop within %s after its context ended", limit)
	}
}

func TestDirectQUICServerAuthHonorsContextDeadlineDuringRead(t *testing.T) {
	clientConn, serverConn := newDirectQUICAuthTestPair(t)
	sessionID := uuid.New()
	sessionKey := []byte("server-auth-deadline-key")

	authCtx, cancelAuth := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancelAuth()
	done := make(chan error, 1)
	go func() {
		done <- directQUICServerAuth(authCtx, serverConn, sessionID, sessionKey)
	}()

	stream, err := clientConn.OpenStreamSync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Write([]byte{0x4c}); err != nil {
		t.Fatal(err)
	}

	waitForDirectQUICAuthDeadline(t, done, func() {
		_ = clientConn.CloseWithError(0, "unblock test")
	}, 600*time.Millisecond)
}

func TestDirectQUICServerAuthHonorsContextCancellationDuringRead(t *testing.T) {
	clientConn, serverConn := newDirectQUICAuthTestPair(t)
	sessionID := uuid.New()
	sessionKey := []byte("server-auth-cancel-key")

	authCtx, cancelAuth := context.WithCancel(context.Background())
	defer cancelAuth()
	done := make(chan error, 1)
	go func() {
		done <- directQUICServerAuth(authCtx, serverConn, sessionID, sessionKey)
	}()

	stream, err := clientConn.OpenStreamSync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Write([]byte{0x4c}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	cancelAuth()

	waitForDirectQUICAuthDeadline(t, done, func() {
		_ = clientConn.CloseWithError(0, "unblock test")
	}, 300*time.Millisecond)
}

func TestDirectQUICClientAuthHonorsContextDeadlineDuringRead(t *testing.T) {
	clientConn, serverConn := newDirectQUICAuthTestPair(t)
	sessionID := uuid.New()
	sessionKey := []byte("client-auth-deadline-key")
	serverReady := make(chan error, 1)

	go func() {
		stream, err := serverConn.AcceptStream(context.Background())
		if err != nil {
			serverReady <- err
			return
		}
		buf := make([]byte, directQUICHandshakeLen)
		_, err = io.ReadFull(stream, buf)
		serverReady <- err
	}()

	authCtx, cancelAuth := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancelAuth()
	done := make(chan error, 1)
	go func() {
		done <- directQUICClientAuth(authCtx, clientConn, sessionID, sessionKey)
	}()
	if err := <-serverReady; err != nil {
		t.Fatal(err)
	}

	waitForDirectQUICAuthDeadline(t, done, func() {
		_ = serverConn.CloseWithError(0, "unblock test")
	}, 600*time.Millisecond)
}

func TestDirectQUICClientAuthHonorsContextCancellationDuringRead(t *testing.T) {
	clientConn, serverConn := newDirectQUICAuthTestPair(t)
	sessionID := uuid.New()
	sessionKey := []byte("client-auth-cancel-key")
	serverReady := make(chan error, 1)

	go func() {
		stream, err := serverConn.AcceptStream(context.Background())
		if err != nil {
			serverReady <- err
			return
		}
		buf := make([]byte, directQUICHandshakeLen)
		_, err = io.ReadFull(stream, buf)
		serverReady <- err
	}()

	authCtx, cancelAuth := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- directQUICClientAuth(authCtx, clientConn, sessionID, sessionKey)
	}()
	if err := <-serverReady; err != nil {
		t.Fatal(err)
	}
	cancelAuth()

	waitForDirectQUICAuthDeadline(t, done, func() {
		_ = serverConn.CloseWithError(0, "unblock test")
	}, 300*time.Millisecond)
}
