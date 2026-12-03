package tests

import (
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/linksocks/linksocks/linksocks"
)

func TestSOCKSTCPHalfClosePreservesReverseData(t *testing.T) {
	for _, tc := range []struct {
		name            string
		protocolVersion byte
	}{
		{name: "v1", protocolVersion: linksocks.ProtocolVersionV1},
		{name: "v2", protocolVersion: linksocks.ProtocolVersionV2},
	} {
		t.Run("forward/"+tc.name, func(t *testing.T) {
			server := forwardServer(t, nil)
			defer server.Close()
			client := forwardClient(t, &ProxyTestClientOption{
				WSPort:          server.WSPort,
				Token:           server.Token,
				ProtocolVersion: tc.protocolVersion,
				DirectMode:      linksocks.DirectModeRelayOnly,
			})
			defer client.Close()
			assertSOCKSTCPHalfClose(t, client.SocksPort)
		})

		t.Run("reverse-connector/"+tc.name, func(t *testing.T) {
			server := forwardServer(t, nil)
			defer server.Close()
			reverse, err := server.Server.AddReverseToken(nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := server.Server.AddConnectorToken("CONNECTOR", reverse.Token); err != nil {
				t.Fatal(err)
			}
			provider := reverseClient(t, &ProxyTestClientOption{
				WSPort:          server.WSPort,
				Token:           reverse.Token,
				ProtocolVersion: tc.protocolVersion,
				DirectMode:      linksocks.DirectModeRelayOnly,
			})
			defer provider.Close()
			connector := forwardClient(t, &ProxyTestClientOption{
				WSPort:          server.WSPort,
				Token:           "CONNECTOR",
				ProtocolVersion: tc.protocolVersion,
				DirectMode:      linksocks.DirectModeRelayOnly,
			})
			defer connector.Close()
			assertSOCKSTCPHalfClose(t, connector.SocksPort)
		})
	}
}

func assertSOCKSTCPHalfClose(t *testing.T, socksPort int) {
	t.Helper()
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()

	backendDone := make(chan error, 1)
	go func() {
		conn, err := backend.Accept()
		if err != nil {
			backendDone <- err
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(8 * time.Second))
		request, err := io.ReadAll(conn)
		if err != nil {
			backendDone <- fmt.Errorf("read request after client half-close: %w", err)
			return
		}
		if string(request) != "request" {
			backendDone <- fmt.Errorf("request = %q, want %q", request, "request")
			return
		}
		_, err = conn.Write([]byte("response:request"))
		backendDone <- err
	}()

	proxyConn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", socksPort), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer proxyConn.Close()
	if err := proxyConn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, err := proxyConn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		t.Fatal(err)
	}
	methodReply := make([]byte, 2)
	if _, err := io.ReadFull(proxyConn, methodReply); err != nil {
		t.Fatal(err)
	}
	if string(methodReply) != string([]byte{0x05, 0x00}) {
		t.Fatalf("SOCKS method reply = %v", methodReply)
	}

	backendAddr := backend.Addr().(*net.TCPAddr)
	connectRequest := []byte{0x05, 0x01, 0x00, 0x01}
	connectRequest = append(connectRequest, backendAddr.IP.To4()...)
	connectRequest = append(connectRequest, byte(backendAddr.Port>>8), byte(backendAddr.Port))
	if _, err := proxyConn.Write(connectRequest); err != nil {
		t.Fatal(err)
	}
	connectReply := make([]byte, 10)
	if _, err := io.ReadFull(proxyConn, connectReply); err != nil {
		t.Fatal(err)
	}
	if connectReply[1] != 0x00 {
		t.Fatalf("SOCKS CONNECT failed: %v", connectReply)
	}

	if _, err := proxyConn.Write([]byte("request")); err != nil {
		t.Fatal(err)
	}
	tcpConn, ok := proxyConn.(*net.TCPConn)
	if !ok {
		t.Fatal("SOCKS connection is not a TCP connection")
	}
	if err := tcpConn.CloseWrite(); err != nil {
		t.Fatal(err)
	}

	response, err := io.ReadAll(proxyConn)
	if err != nil {
		t.Fatalf("read response after client half-close: %v", err)
	}
	if string(response) != "response:request" {
		select {
		case backendErr := <-backendDone:
			t.Fatalf("response = %q, backend write result = %v", response, backendErr)
		case <-time.After(time.Second):
			t.Fatalf("response = %q, backend did not finish reading the request", response)
		}
	}
	select {
	case err := <-backendDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("backend did not finish after the response")
	}
}
