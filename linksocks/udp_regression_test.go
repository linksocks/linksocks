package linksocks

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
)

type udpRegressionWriter struct {
	data chan DataMessage
}

func (w *udpRegressionWriter) Label() string { return "udp-regression" }

func (w *udpRegressionWriter) WriteMessage(msg BaseMessage) error {
	if data, ok := msg.(DataMessage); ok {
		data.Data = bytes.Clone(data.Data)
		w.data <- data
	}
	return nil
}

func newUDPTestSocket(t *testing.T) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func startUDPRegressionAssociation(t *testing.T) (*net.UDPConn, *udpRegressionWriter) {
	t.Helper()
	r := NewRelay(zerolog.Nop(), NewDefaultRelayOption().WithChannelCleanupDelay(time.Millisecond))
	ctx, cancel := context.WithCancel(context.Background())
	control, peer := net.Pipe()
	socket := newUDPTestSocket(t)
	w := &udpRegressionWriter{data: make(chan DataMessage, 16)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = r.HandleSocksUDPForward(ctx, w, socket, control, uuid.New())
	}()
	t.Cleanup(func() {
		cancel()
		peer.Close()
		control.Close()
		socket.Close()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("association did not exit")
		}
		r.Close()
	})
	return socket, w
}

func sendUDPTestPacket(t *testing.T, client, socket *net.UDPConn, packet []byte) {
	t.Helper()
	if _, err := client.WriteToUDP(packet, socket.LocalAddr().(*net.UDPAddr)); err != nil {
		t.Fatal(err)
	}
}

func requireUDPTestData(t *testing.T, w *udpRegressionWriter, want string) {
	t.Helper()
	select {
	case data := <-w.data:
		if string(data.Data) != want || data.TargetAddr != "127.0.0.1" || data.TargetPort != 53 {
			t.Fatalf("unexpected UDP packet: %#v; want payload %q", data, want)
		}
	case <-time.After(time.Second):
		t.Fatal("valid UDP packet was not forwarded")
	}
}

func TestSOCKSUDPTruncatedDatagramsDoNotCrash(t *testing.T) {
	socket, w := startUDPRegressionAssociation(t)
	client := newUDPTestSocket(t)
	for _, packet := range [][]byte{
		{0, 0, 0, 1},
		{0, 0, 0, 3},
		{0, 0, 0, 3, 10, 'a'},
		{0, 0, 0, 4, 0, 0},
	} {
		sendUDPTestPacket(t, client, socket, packet)
	}
	sendUDPTestPacket(t, client, socket, []byte{0, 0, 0, 1, 127, 0, 0, 1, 0, 53, 'o', 'k'})
	requireUDPTestData(t, w, "ok")
}

func TestSOCKSUDPRejectsFragmentsAndInvalidReservedBytes(t *testing.T) {
	socket, w := startUDPRegressionAssociation(t)
	client := newUDPTestSocket(t)
	sendUDPTestPacket(t, client, socket, []byte{0, 0, 1, 1, 127, 0, 0, 1, 0, 53, 'x'})
	sendUDPTestPacket(t, client, socket, []byte{1, 0, 0, 1, 127, 0, 0, 1, 0, 53, 'y'})
	sendUDPTestPacket(t, client, socket, []byte{0, 0, 0, 1, 127, 0, 0, 1, 0, 53, 'o', 'k'})
	requireUDPTestData(t, w, "ok")
}

func TestSOCKSUDPAssociationKeepsOriginalClient(t *testing.T) {
	socket, w := startUDPRegressionAssociation(t)
	client := newUDPTestSocket(t)
	other := newUDPTestSocket(t)
	sendUDPTestPacket(t, client, socket, []byte{0, 0, 0, 1, 127, 0, 0, 1, 0, 53, 'a'})
	requireUDPTestData(t, w, "a")
	sendUDPTestPacket(t, other, socket, []byte{0, 0, 0, 1, 127, 0, 0, 1, 0, 53, 'x'})
	sendUDPTestPacket(t, client, socket, []byte{0, 0, 0, 1, 127, 0, 0, 1, 0, 53, 'b'})
	requireUDPTestData(t, w, "b")
}

func TestRemoteUDPEnforcesDialAccessControl(t *testing.T) {
	blocked := newUDPTestSocket(t)
	allowed := newUDPTestSocket(t)
	blockedPort := blocked.LocalAddr().(*net.UDPAddr).Port
	allowedPort := allowed.LocalAddr().(*net.UDPAddr).Port
	ac, err := NewAccessControl([]AccessRule{{Addrs: []string{"127.0.0.1"}, Ports: []PortSpec{SinglePort(allowedPort)}}})
	if err != nil {
		t.Fatal(err)
	}
	r := NewRelay(zerolog.Nop(), NewDefaultRelayOption().WithDialAccessControl(ac).WithChannelCleanupDelay(time.Millisecond))
	ctx, cancel := context.WithCancel(context.Background())
	socket := newUDPTestSocket(t)
	id := uuid.New()
	queue := make(chan BaseMessage, 2)
	r.messageQueues.Store(id, queue)
	w := &udpRegressionWriter{data: make(chan DataMessage, 16)}
	done := make(chan struct{})
	go func() { defer close(done); _ = r.HandleRemoteUDPForward(ctx, w, socket, id) }()
	defer func() { cancel(); socket.Close(); <-done; r.Close() }()
	queue <- DataMessage{Protocol: "udp", ChannelID: id, TargetAddr: "127.0.0.1", TargetPort: blockedPort, Data: []byte("blocked")}
	queue <- DataMessage{Protocol: "udp", ChannelID: id, TargetAddr: "127.0.0.1", TargetPort: allowedPort, Data: []byte("allowed")}
	buf := make([]byte, 64)
	_ = allowed.SetReadDeadline(time.Now().Add(time.Second))
	n, _, err := allowed.ReadFromUDP(buf)
	if err != nil || string(buf[:n]) != "allowed" {
		t.Fatalf("allowed packet: %q %v", buf[:n], err)
	}
	_ = blocked.SetReadDeadline(time.Now().Add(75 * time.Millisecond))
	if n, _, err := blocked.ReadFromUDP(buf); err == nil {
		t.Fatalf("blocked destination received %q", buf[:n])
	}
}
