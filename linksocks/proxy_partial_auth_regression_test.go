package linksocks

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func TestSocksPartialCredentialsFailClosed(t *testing.T) {
	for _, credentials := range []struct {
		name     string
		username string
		password string
	}{
		{name: "username-only", username: "proxy-user"},
		{name: "password-only", password: "proxy-pass"},
	} {
		t.Run(credentials.name, func(t *testing.T) {
			relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
			defer relay.Close()

			conn := newProxyTestConn([]byte{0x05, 0x01, 0x00}, 0)
			if err := relay.HandleSocksRequest(context.Background(), nil, conn, credentials.username, credentials.password); err == nil {
				t.Fatal("partial SOCKS credentials unexpectedly disabled authentication")
			}
			if !bytes.Equal(conn.output.Bytes(), []byte{0x05, 0xFF}) {
				t.Fatalf("SOCKS method response = %x, want 05ff", conn.output.Bytes())
			}
			if !conn.closed {
				t.Fatal("partial SOCKS credentials did not close the connection")
			}
		})
	}
}

func TestHTTPProxyBasicAuthenticationSchemeIsCaseInsensitive(t *testing.T) {
	relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	defer relay.Close()

	credentials := base64.StdEncoding.EncodeToString([]byte("proxy-user:proxy-pass"))
	for _, scheme := range []string{"basic", "BASIC", "BaSiC"} {
		request := &http.Request{Header: make(http.Header)}
		request.Header.Set("Proxy-Authorization", scheme+" "+credentials)
		if err := relay.authenticateHTTPProxy(request, "proxy-user", "proxy-pass"); err != nil {
			t.Fatalf("scheme %q rejected: %v", scheme, err)
		}
	}
}

func TestHTTPProxyPartialCredentialsRequireAuthentication(t *testing.T) {
	for _, credentials := range []struct {
		name     string
		username string
		password string
	}{
		{name: "username-only", username: "proxy-user"},
		{name: "password-only", password: "proxy-pass"},
	} {
		t.Run(credentials.name, func(t *testing.T) {
			relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
			defer relay.Close()

			serverConn, clientConn := net.Pipe()
			defer clientConn.Close()
			requestWritten := make(chan error, 1)
			go func() {
				_, err := clientConn.Write([]byte("GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\n\r\n"))
				requestWritten <- err
			}()

			responseDone := make(chan int, 1)
			responseErr := make(chan error, 1)
			go func() {
				response, err := http.ReadResponse(bufio.NewReader(clientConn), &http.Request{Method: http.MethodGet})
				if err != nil {
					responseErr <- err
					return
				}
				_, err = io.Copy(io.Discard, response.Body)
				_ = response.Body.Close()
				if err != nil {
					responseErr <- err
					return
				}
				responseDone <- response.StatusCode
			}()

			err := relay.HandleHTTPProxyRequest(
				context.Background(),
				nil,
				newBufferedConn(serverConn),
				credentials.username,
				credentials.password,
			)
			if err == nil {
				t.Fatal("partial HTTP proxy credentials unexpectedly disabled authentication")
			}
			if writeErr := <-requestWritten; writeErr != nil {
				t.Fatalf("write HTTP request: %v", writeErr)
			}

			var statusCode int
			select {
			case statusCode = <-responseDone:
			case err := <-responseErr:
				t.Fatal(err)
			case <-time.After(time.Second):
				t.Fatal("HTTP proxy did not return an authentication challenge")
			}
			if statusCode != http.StatusProxyAuthRequired {
				t.Fatalf("HTTP response status = %d, want %d", statusCode, http.StatusProxyAuthRequired)
			}
		})
	}
}

func TestUpstreamProxyPartialCredentialsFailBeforeConnecting(t *testing.T) {
	for _, proxyType := range []ProxyType{ProxyTypeHTTP, ProxyTypeSocks5} {
		for _, credentials := range []struct {
			name     string
			username string
			password string
		}{
			{name: "username-only", username: "proxy-user"},
			{name: "password-only", password: "proxy-pass"},
		} {
			t.Run(string(proxyType)+"/"+credentials.name, func(t *testing.T) {
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer listener.Close()

				option := NewDefaultRelayOption()
				option.UpstreamProxy = listener.Addr().String()
				option.UpstreamProxyType = proxyType
				option.UpstreamUsername = credentials.username
				option.UpstreamPassword = credentials.password
				relay := NewRelay(zerolog.Nop(), option)
				defer relay.Close()

				if _, err := relay.dialTCPDestination(context.Background(), "example.com", 80); err == nil {
					t.Fatal("upstream proxy accepted partial credentials")
				}

				tcpListener := listener.(*net.TCPListener)
				_ = tcpListener.SetDeadline(time.Now().Add(100 * time.Millisecond))
				if conn, err := listener.Accept(); err == nil {
					_ = conn.Close()
					t.Fatal("partial upstream credentials still opened a proxy connection")
				} else if netErr, ok := err.(net.Error); !ok || !netErr.Timeout() {
					t.Fatalf("listener accept error = %v, want timeout without a connection", err)
				}
			})
		}
	}
}
