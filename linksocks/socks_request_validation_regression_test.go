package linksocks

import (
	"bytes"
	"context"
	"testing"

	"github.com/rs/zerolog"
)

func TestSocksRejectsMalformedRequestHeader(t *testing.T) {
	relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	defer relay.Close()

	input := []byte{0x05, 0x01, 0x00, 0x05, 0x01, 0x01, 0x01, 127, 0, 0, 1, 0, 80}
	conn := newProxyTestConn(input, 0)
	if err := relay.HandleSocksRequest(context.Background(), nil, conn, "", ""); err == nil {
		t.Fatal("accepted a SOCKS request with a nonzero reserved byte")
	}
	want := []byte{0x05, 0x00, 0x05, 0x01, 0x00, 0x01, 0, 0, 0, 0, 0, 0}
	if !bytes.Equal(conn.output.Bytes(), want) {
		t.Fatalf("SOCKS response = %x, want %x", conn.output.Bytes(), want)
	}
	if !conn.closed {
		t.Fatal("malformed SOCKS request did not close the connection")
	}
}

func TestSocksRejectsEmptyDomainAddress(t *testing.T) {
	relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	defer relay.Close()

	input := []byte{0x05, 0x01, 0x00, 0x05, 0x01, 0x00, 0x03, 0x00, 0x00, 0x50}
	conn := newProxyTestConn(input, 0)
	if err := relay.HandleSocksRequest(context.Background(), nil, conn, "", ""); err == nil {
		t.Fatal("accepted a SOCKS domain address with a zero-length hostname")
	}
	want := []byte{0x05, 0x00, 0x05, 0x01, 0x00, 0x01, 0, 0, 0, 0, 0, 0}
	if !bytes.Equal(conn.output.Bytes(), want) {
		t.Fatalf("SOCKS response = %x, want %x", conn.output.Bytes(), want)
	}
	if !conn.closed {
		t.Fatal("empty-domain SOCKS request did not close the connection")
	}
}

func TestSocksRejectsUnsupportedCommand(t *testing.T) {
	relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	defer relay.Close()

	input := []byte{0x05, 0x01, 0x00, 0x05, 0x02, 0x00, 0x01, 127, 0, 0, 1, 0, 80}
	conn := newProxyTestConn(input, 0)
	if err := relay.HandleSocksRequest(context.Background(), nil, conn, "", ""); err == nil {
		t.Fatal("accepted the unsupported SOCKS BIND command")
	}
	want := []byte{0x05, 0x00, 0x05, 0x07, 0x00, 0x01, 0, 0, 0, 0, 0, 0}
	if !bytes.Equal(conn.output.Bytes(), want) {
		t.Fatalf("SOCKS response = %x, want %x", conn.output.Bytes(), want)
	}
	if !conn.closed {
		t.Fatal("unsupported SOCKS command did not close the connection")
	}
}
