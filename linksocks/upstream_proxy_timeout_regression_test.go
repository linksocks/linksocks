package linksocks

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func TestUpstreamProxyConnectTimeoutCoversHandshake(t *testing.T) {
	for _, proxyType := range []ProxyType{ProxyTypeHTTP, ProxyTypeSocks5} {
		t.Run(string(proxyType), func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()

			requestSeen := make(chan error, 1)
			go func() {
				_ = listener.(*net.TCPListener).SetDeadline(time.Now().Add(2 * time.Second))
				conn, err := listener.Accept()
				if err != nil {
					requestSeen <- err
					return
				}
				defer conn.Close()

				if proxyType == ProxyTypeHTTP {
					reader := bufio.NewReader(conn)
					for {
						line, err := reader.ReadString('\n')
						if err != nil {
							requestSeen <- err
							return
						}
						if line == "\r\n" {
							break
						}
					}
				} else {
					greeting := make([]byte, 3)
					if _, err := io.ReadFull(conn, greeting); err != nil {
						requestSeen <- err
						return
					}
				}
				requestSeen <- nil
				_, _ = io.Copy(io.Discard, conn)
			}()

			option := NewDefaultRelayOption()
			option.UpstreamProxy = listener.Addr().String()
			option.UpstreamProxyType = proxyType
			option.ConnectTimeout = 150 * time.Millisecond
			relay := NewRelay(zerolog.Nop(), option)
			defer relay.Close()

			started := time.Now()
			_, err = relay.dialTCPDestination(context.Background(), "example.com", 80)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("dial error = %v, want context deadline exceeded", err)
			}
			if elapsed := time.Since(started); elapsed > time.Second {
				t.Fatalf("proxy handshake took %s, want timeout within one second", elapsed)
			}
			select {
			case err := <-requestSeen:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("upstream proxy did not receive the handshake before timeout")
			}
		})
	}
}
