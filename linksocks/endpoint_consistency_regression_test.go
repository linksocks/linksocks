package linksocks

import (
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/dns/dnsmessage"
)

func TestConcurrentChannelTeardownHonorsCleanupDelay(t *testing.T) {
	const delay = 200 * time.Millisecond
	relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption().WithChannelCleanupDelay(delay))
	t.Cleanup(relay.Close)
	const count = 32
	for range count {
		id := uuid.New()
		relay.messageQueues.Store(id, make(chan BaseMessage, 1))
		relay.disconnectChannel(id)
	}
	remaining := func() int {
		n := 0
		relay.messageQueues.Range(func(_, _ any) bool {
			n++
			return true
		})
		return n
	}
	require.Eventually(t, func() bool { return remaining() == 0 }, 3*delay, 10*time.Millisecond,
		"cleanup delays must not accumulate in proportion to the number of channels")
}

type regressionNoiseLink struct {
	peer *secureHub
}

func (l *regressionNoiseLink) Label() string { return "test-noise-link" }

func (l *regressionNoiseLink) WriteMessage(msg BaseMessage) error {
	if frame, ok := msg.(SealedMessage); ok {
		l.peer.deliver(frame.ChannelID, frame.Data)
	}
	return nil
}

func TestSealedPayloadStaysWithinItsOwnChannel(t *testing.T) {
	receiver := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	sender := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	t.Cleanup(receiver.Close)
	t.Cleanup(sender.Close)
	receiver.secure = newServerSecureHub(receiver, zerolog.Nop())
	sender.secure = newServerSecureHub(sender, zerolog.Nop())
	channelID, otherID := uuid.New(), uuid.New()
	ownQueue := make(chan BaseMessage, 2)
	otherQueue := make(chan BaseMessage, 2)
	receiver.messageQueues.Store(channelID, ownQueue)
	receiver.messageQueues.Store(otherID, otherQueue)
	initiator, err := sender.secure.newSession(&regressionNoiseLink{peer: receiver.secure}, channelID, true)
	require.NoError(t, err)
	responder, err := receiver.secure.newSession(&regressionNoiseLink{peer: sender.secure}, channelID, false)
	require.NoError(t, err)
	require.True(t, sender.secure.register(initiator))
	require.True(t, receiver.secure.register(responder))
	go responder.run()
	go initiator.run()
	for _, session := range []*secureSession{initiator, responder} {
		select {
		case <-session.ready:
		case <-time.After(2 * time.Second):
			t.Fatal("local Noise handshake did not complete")
		}
	}
	require.NoError(t, initiator.WriteMessage(DataMessage{ChannelID: channelID, Protocol: "tcp", Data: []byte("own")}))
	select {
	case msg := <-ownQueue:
		require.Equal(t, []byte("own"), msg.(DataMessage).Data)
	case <-time.After(time.Second):
		t.Fatal("correctly bound payload did not arrive")
	}

	// Exercise the receiving endpoint with an authenticated but mismatched frame.
	plain, err := PackMessageWithVersion(DataMessage{ChannelID: otherID, Protocol: "tcp", Data: []byte("foreign")}, ProtocolVersionV2)
	require.NoError(t, err)
	initiator.mu.Lock()
	sealed, err := initiator.send.Encrypt(nil, nil, plain)
	initiator.mu.Unlock()
	require.NoError(t, err)
	responder.deliver(sealed)
	select {
	case <-otherQueue:
		t.Fatal("authenticated frame was delivered outside its own channel")
	case <-time.After(250 * time.Millisecond):
	}
}

func startEndpointTestDNS(t *testing.T) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	go func() {
		buf := make([]byte, 4096)
		for {
			n, addr, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			var request dnsmessage.Message
			if err := request.Unpack(buf[:n]); err != nil {
				continue
			}
			response := dnsmessage.Message{
				Header:    dnsmessage.Header{ID: request.Header.ID, Response: true, RecursionAvailable: true},
				Questions: request.Questions,
			}
			for _, question := range request.Questions {
				switch question.Type {
				case dnsmessage.TypeA:
					response.Answers = append(response.Answers, dnsmessage.Resource{
						Header: dnsmessage.ResourceHeader{Name: question.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 30},
						Body:   &dnsmessage.AResource{A: [4]byte{127, 0, 0, 1}},
					})
				case dnsmessage.TypeAAAA:
					response.Answers = append(response.Answers, dnsmessage.Resource{
						Header: dnsmessage.ResourceHeader{Name: question.Name, Type: dnsmessage.TypeAAAA, Class: dnsmessage.ClassINET, TTL: 30},
						Body:   &dnsmessage.AAAAResource{AAAA: [16]byte{15: 1}},
					})
				}
			}
			if wire, err := response.Pack(); err == nil {
				_, _ = conn.WriteToUDP(wire, addr)
			}
		}
	}()
	return conn
}

func TestTCPDialHonorsResolvedAccessRules(t *testing.T) {
	const child = "LINKSOCKS_TEST_ISOLATED_RESOLVER"
	if os.Getenv(child) != "1" {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTCPDialHonorsResolvedAccessRules$", "-test.count=1")
		cmd.Env = append(os.Environ(), child+"=1", "GODEBUG=netdns=go")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}
	dns := startEndpointTestDNS(t)
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "udp4", dns.LocalAddr().String())
		},
	}
	const host = "endpoint-test.invalid"
	allowed, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	port := allowed.Addr().(*net.TCPAddr).Port
	target, err := net.ListenTCP("tcp6", &net.TCPAddr{IP: net.IPv6loopback, Port: port})
	if err != nil {
		_ = allowed.Close()
		t.Skipf("IPv6 loopback is unavailable: %v", err)
	}
	t.Cleanup(func() { _ = target.Close() })
	t.Cleanup(func() { _ = allowed.Close() })

	resolved, err := net.DefaultResolver.LookupIPAddr(context.Background(), host)
	require.NoError(t, err)
	require.Len(t, resolved, 2)

	server, url := newClientLifecycleServer(t)
	token, err := server.AddForwardTokenWithRules("resolved-endpoint-test", []AccessRule{
		{Addrs: []string{"127.0.0.1"}, Ports: []PortSpec{SinglePort(port)}},
	})
	require.NoError(t, err)
	_, address := startRegressionProxyClient(t, url, token, "127.0.0.1", ProtocolVersionV1)
	connect := func() (net.Conn, byte) {
		t.Helper()
		conn := openRegressionSOCKS(t, address)
		req := []byte{5, 1, 0, 3, byte(len(host))}
		req = append(req, host...)
		req = append(req, byte(port>>8), byte(port))
		_, err := conn.Write(req)
		require.NoError(t, err)
		reply := make([]byte, 10)
		_, err = io.ReadFull(conn, reply)
		require.NoError(t, err)
		return conn, reply[1]
	}

	conn, code := connect()
	require.Equal(t, byte(0), code, "permitted resolved address must remain reachable")
	require.NoError(t, allowed.SetDeadline(time.Now().Add(time.Second)))
	accepted, err := allowed.Accept()
	require.NoError(t, err)
	_ = accepted.Close()
	_ = conn.Close()
	_ = allowed.Close()

	conn, code = connect()
	defer conn.Close()
	require.NotEqual(t, byte(0), code, "connection must fail when the only permitted resolved address is unavailable")
	_ = target.SetDeadline(time.Now().Add(100 * time.Millisecond))
	if accepted, err := target.Accept(); err == nil {
		_ = accepted.Close()
		t.Fatal("connection reached a resolved address that access control denied")
	} else if timeout, ok := err.(net.Error); !ok || !timeout.Timeout() {
		t.Fatalf("accept on denied target: %v", err)
	}
}
