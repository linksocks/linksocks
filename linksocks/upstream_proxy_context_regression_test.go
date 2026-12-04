package linksocks

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func TestDialTCPDestinationCancelsUpstreamProxyHandshake(t *testing.T) {
	for _, proxyType := range []ProxyType{ProxyTypeHTTP, ProxyTypeSocks5} {
		t.Run(string(proxyType), func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()

			requestSeen := make(chan struct{})
			serverConn := make(chan net.Conn, 1)
			serverErr := make(chan error, 1)
			go func() {
				conn, err := listener.Accept()
				if err != nil {
					serverErr <- err
					return
				}
				serverConn <- conn
				defer conn.Close()

				switch proxyType {
				case ProxyTypeHTTP:
					request, err := http.ReadRequest(bufio.NewReader(conn))
					if err != nil {
						serverErr <- err
						return
					}
					_ = request.Body.Close()
				case ProxyTypeSocks5:
					greeting := make([]byte, 3)
					if _, err := io.ReadFull(conn, greeting); err != nil {
						serverErr <- err
						return
					}
					if _, err := conn.Write([]byte{0x05, 0x00}); err != nil {
						serverErr <- err
						return
					}
					header := make([]byte, 4)
					if _, err := io.ReadFull(conn, header); err != nil {
						serverErr <- err
						return
					}
					var remaining int
					switch header[3] {
					case 0x01:
						remaining = 4 + 2
					case 0x03:
						length := []byte{0}
						if _, err := io.ReadFull(conn, length); err != nil {
							serverErr <- err
							return
						}
						remaining = int(length[0]) + 2
					case 0x04:
						remaining = 16 + 2
					default:
						serverErr <- errors.New("invalid SOCKS5 address type")
						return
					}
					if _, err := io.CopyN(io.Discard, conn, int64(remaining)); err != nil {
						serverErr <- err
						return
					}
				}
				close(requestSeen)
				_, _ = io.Copy(io.Discard, conn)
			}()

			option := NewDefaultRelayOption()
			option.ConnectTimeout = 0
			option.UpstreamProxy = listener.Addr().String()
			option.UpstreamProxyType = proxyType
			relay := NewRelay(zerolog.Nop(), option)
			defer relay.Close()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				conn, err := relay.dialTCPDestination(ctx, "example.com", 80)
				if conn != nil {
					_ = conn.Close()
				}
				done <- err
			}()

			select {
			case <-requestSeen:
			case err := <-serverErr:
				t.Fatalf("upstream proxy did not receive a complete request: %v", err)
			case <-time.After(2 * time.Second):
				t.Fatal("upstream proxy request was not sent")
			}

			cancel()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("dial succeeded after its context was cancelled")
				}
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("dial error = %v, want context cancellation", err)
				}
			case <-time.After(250 * time.Millisecond):
				conn := <-serverConn
				_ = conn.Close()
				t.Fatal("upstream proxy handshake did not stop after context cancellation")
			}
		})
	}
}
