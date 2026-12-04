package linksocks

import (
	"net"
	"testing"
	"time"
)

func TestHTTPProxyClientConnCloseUnblocksRequestPipeWriter(t *testing.T) {
	requestReader, requestWriter := net.Pipe()
	clientConn, peerConn := net.Pipe()
	defer peerConn.Close()

	combined := &httpProxyClientConn{
		Conn:        clientConn,
		reader:      requestReader,
		closeReader: requestReader,
	}

	writeDone := make(chan error, 1)
	go func() {
		_, err := requestWriter.Write([]byte("pending request body"))
		_ = requestWriter.Close()
		writeDone <- err
	}()

	if err := combined.Close(); err != nil {
		t.Fatalf("close combined HTTP proxy connection: %v", err)
	}

	select {
	case err := <-writeDone:
		if err == nil {
			t.Fatal("request pipe write succeeded after its reader was closed")
		}
	case <-time.After(time.Second):
		t.Fatal("closing the HTTP proxy connection left its request writer blocked")
	}
}
