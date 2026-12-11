package linksocks

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

type proxyTestConn struct {
	net.Conn
	input   *bytes.Reader
	output  bytes.Buffer
	maxRead int
	closed  bool
}

func newProxyTestConn(input []byte, maxRead int) *proxyTestConn {
	return &proxyTestConn{input: bytes.NewReader(input), maxRead: maxRead}
}

func (c *proxyTestConn) Read(p []byte) (int, error) {
	if c.maxRead > 0 && len(p) > c.maxRead {
		p = p[:c.maxRead]
	}
	return c.input.Read(p)
}

func (c *proxyTestConn) Write(p []byte) (int, error) { return c.output.Write(p) }
func (c *proxyTestConn) Close() error                { c.closed = true; return nil }
func (c *proxyTestConn) SetDeadline(time.Time) error { return nil }

func TestProxyRefusalHandlesFragmentedSOCKS5(t *testing.T) {
	r := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	defer r.Close()
	input := []byte{5, 1, 0, 5, 1, 0, 1, 127, 0, 0, 1, 0, 80}
	conn := newProxyTestConn(input, 1)
	if err := r.RefuseLocalProxyRequest(conn, 3); err != nil {
		t.Fatal(err)
	}
	want := []byte{5, 0, 5, 3, 0, 1, 0, 0, 0, 0, 0, 0}
	if !bytes.Equal(conn.output.Bytes(), want) || conn.input.Len() != 0 || !conn.closed {
		t.Fatalf("response=%x remaining=%d closed=%t; want %x, fully read, closed", conn.output.Bytes(), conn.input.Len(), conn.closed, want)
	}
}

func TestProxyRefusalHandlesCoalescedSOCKS5(t *testing.T) {
	r := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	defer r.Close()
	conn := newProxyTestConn([]byte{5, 1, 0, 5, 1, 0, 3, 1, 'a', 0, 80}, 0)
	if err := r.RefuseLocalProxyRequest(conn, 3); err != nil {
		t.Fatal(err)
	}
	want := []byte{5, 0, 5, 3, 0, 1, 0, 0, 0, 0, 0, 0}
	if !bytes.Equal(conn.output.Bytes(), want) {
		t.Fatalf("response=%x want=%x", conn.output.Bytes(), want)
	}
}

func TestProxyRejectsUnofferedSOCKS5NoAuth(t *testing.T) {
	for _, refusal := range []bool{false, true} {
		t.Run(map[bool]string{false: "normal", true: "refusal"}[refusal], func(t *testing.T) {
			r := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
			defer r.Close()
			conn := newProxyTestConn([]byte{5, 1, 2}, 0)
			if refusal {
				_ = r.RefuseLocalProxyRequest(conn, 3)
			} else {
				_ = r.HandleSocksRequest(context.Background(), nil, conn, "", "")
			}
			if !bytes.Equal(conn.output.Bytes(), []byte{5, 255}) {
				t.Fatalf("method selection=%x want=05ff", conn.output.Bytes())
			}
		})
	}
}

func TestProxyUpstreamSOCKS5RejectsUnofferedAuth(t *testing.T) {
	r := NewRelay(zerolog.Nop(), NewDefaultRelayOption().WithUpstreamAuth("user", "password"))
	defer r.Close()
	conn := newProxyTestConn([]byte{5, 0}, 0)
	if err := r.socks5Handshake(conn); err == nil {
		t.Fatal("accepted no-auth despite offering only username/password")
	}
}

func TestProxyUpstreamSOCKS5RejectsMalformedReply(t *testing.T) {
	for _, reply := range [][]byte{{5, 0, 0, 9}, {5, 0, 1, 1, 0, 0, 0, 0, 0, 0}, {5, 0, 0, 3, 0, 0, 0}} {
		t.Run(strings.ReplaceAll(string([]byte{'0' + reply[2], '0' + reply[3]}), "/", "_"), func(t *testing.T) {
			r := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
			defer r.Close()
			conn := newProxyTestConn(reply, 0)
			if err := r.socks5Connect(conn, "example.com:80"); err == nil {
				t.Fatalf("accepted invalid SOCKS5 response %x", reply)
			}
		})
	}
}

func TestProxyUpstreamSOCKS5RejectsInvalidTarget(t *testing.T) {
	for _, target := range []string{"example.com:65536", "example.com:-1", strings.Repeat("x", 256) + ":80", ":80"} {
		t.Run(target, func(t *testing.T) {
			r := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
			defer r.Close()
			conn := newProxyTestConn([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0}, 0)
			if err := r.socks5Connect(conn, target); err == nil || conn.output.Len() != 0 {
				t.Fatalf("invalid target: err=%v bytes written=%d", err, conn.output.Len())
			}
		})
	}
}

func startProxyTestServer(t *testing.T, handler func(net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		handler(conn)
	}()
	t.Cleanup(func() { ln.Close(); <-done })
	return ln.Addr().String()
}

func TestProxyUpstreamHTTPRejectsNonSuccessStatus(t *testing.T) {
	addr := startProxyTestServer(t, func(c net.Conn) {
		if _, err := http.ReadRequest(bufio.NewReader(c)); err != nil {
			return
		}
		_, _ = io.WriteString(c, "HTTP/1.1 407 Proxy Authentication Required\r\nX-Detail: 200\r\nContent-Length: 0\r\n\r\n")
	})
	r := NewRelay(zerolog.Nop(), NewDefaultRelayOption().WithUpstreamProxy(addr).WithConnectTimeout(time.Second))
	defer r.Close()
	conn, err := r.dialViaHTTP("example.com:443")
	if conn != nil {
		conn.Close()
	}
	if err == nil {
		t.Fatal("accepted HTTP 407 because a header contained 200")
	}
}

func TestProxyUpstreamHTTPPreservesTunnelBytes(t *testing.T) {
	for _, fragmented := range []bool{false, true} {
		t.Run(map[bool]string{false: "coalesced", true: "fragmented"}[fragmented], func(t *testing.T) {
			addr := startProxyTestServer(t, func(c net.Conn) {
				if _, err := http.ReadRequest(bufio.NewReader(c)); err != nil {
					return
				}
				if fragmented {
					_, _ = io.WriteString(c, "HTTP/1.1 2")
					time.Sleep(50 * time.Millisecond)
					_, _ = io.WriteString(c, "00 Connection Established\r\nX-Test: yes\r\n\r\nhello")
				} else {
					_, _ = io.WriteString(c, "HTTP/1.1 200 Connection Established\r\nX-Test: yes\r\n\r\nhello")
				}
			})
			r := NewRelay(zerolog.Nop(), NewDefaultRelayOption().WithUpstreamProxy(addr).WithConnectTimeout(time.Second))
			defer r.Close()
			conn, err := r.dialViaHTTP("example.com:443")
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetReadDeadline(time.Now().Add(time.Second))
			payload := make([]byte, 5)
			if _, err := io.ReadFull(conn, payload); err != nil || string(payload) != "hello" {
				t.Fatalf("tunnel data=%q err=%v", payload, err)
			}
		})
	}
}

func TestHTTPProxyClientConnSupportsHalfClose(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	client, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	server, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	wrapped := &httpProxyClientConn{Conn: client, reader: client}
	if _, err := wrapped.Write([]byte("request")); err != nil {
		t.Fatal(err)
	}
	if err := closeTCPWrite(wrapped); err != nil {
		t.Fatalf("close HTTP proxy request write side: %v", err)
	}

	_ = server.SetReadDeadline(time.Now().Add(time.Second))
	request, err := io.ReadAll(server)
	if err != nil {
		t.Fatalf("read request through half-close: %v", err)
	}
	if string(request) != "request" {
		t.Fatalf("request = %q, want %q", request, "request")
	}
	if _, err := server.Write([]byte("response")); err != nil {
		t.Fatal(err)
	}

	_ = wrapped.SetReadDeadline(time.Now().Add(time.Second))
	response := make([]byte, len("response"))
	if _, err := io.ReadFull(wrapped, response); err != nil {
		t.Fatalf("read response after half-close: %v", err)
	}
	if string(response) != "response" {
		t.Fatalf("response = %q, want %q", response, "response")
	}
}

func TestProxyUpstreamHandshakeTimeout(t *testing.T) {
	for _, kind := range []string{"http", "socks5"} {
		t.Run(kind, func(t *testing.T) {
			addr := startProxyTestServer(t, func(c net.Conn) {
				_, _ = c.Read(make([]byte, 1024))
				time.Sleep(250 * time.Millisecond)
			})
			r := NewRelay(zerolog.Nop(), NewDefaultRelayOption().WithUpstreamProxy(addr).WithConnectTimeout(50*time.Millisecond))
			defer r.Close()
			var conn net.Conn
			var err error
			if kind == "http" {
				conn, err = r.dialViaHTTP("example.com:80")
			} else {
				conn, err = r.dialViaSocks5("example.com:80")
			}
			if conn != nil {
				conn.Close()
			}
			var timeout net.Error
			if !errors.As(err, &timeout) || !timeout.Timeout() {
				t.Fatalf("expected handshake timeout, got %v", err)
			}
		})
	}
}
