package linksocks

import (
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/rs/zerolog"
)

// Relay shutdown clears channel, secure-session, and orphan state.
func TestRelayCloseClearsChannelAndSecureState(t *testing.T) {
	r := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	r.secure = newServerSecureHub(r, zerolog.Nop())
	channelID := uuid.New()
	orphanID := uuid.New()
	r.registerLogicalChannel(channelID, "tcp", nil, nil, channelPathRelay)
	r.messageQueues.Store(channelID, make(chan BaseMessage, 1))
	r.connectionSuccessMap.Store(channelID, true)

	session, err := r.secure.newSession(nil, channelID, true)
	if err != nil {
		t.Fatal(err)
	}
	r.secure.register(session)

	r.orphanMu.Lock()
	r.orphanData[orphanID] = &orphanData{
		queue: make(chan BaseMessage, 1),
		timer: time.AfterFunc(time.Hour, func() {}),
	}
	r.orphanMu.Unlock()

	r.Close()
	r.Close()

	if _, ok := r.logicalChannels.Load(channelID); ok {
		t.Fatal("logical channel remained registered after relay close")
	}
	if _, ok := r.messageQueues.Load(channelID); ok {
		t.Fatal("message queue remained registered after relay close")
	}
	if _, ok := r.connectionSuccessMap.Load(channelID); ok {
		t.Fatal("connection success state remained after relay close")
	}
	if _, ok := r.secure.sessions.Load(channelID); ok {
		t.Fatal("secure session remained registered after relay close")
	}
	if _, err := r.secure.openChannel(nil, uuid.New(), nil); err != errSecureSessionClosed {
		t.Fatalf("openChannel after close: %v", err)
	}
	if r.secure.awaitChannel(uuid.New(), time.Second) {
		t.Fatal("closed secure hub accepted a new channel waiter")
	}
	select {
	case <-session.done:
	default:
		t.Fatal("secure session was not closed")
	}
	r.orphanMu.Lock()
	orphanCount := len(r.orphanData)
	r.orphanMu.Unlock()
	if orphanCount != 0 {
		t.Fatalf("orphan data entries remained after relay close: %d", orphanCount)
	}
}

// A saturated cleanup queue must apply backpressure to the caller instead of
// spawning one cleanup goroutine per overflowed channel.
func TestDisconnectChannelNoGoroutineStorm(t *testing.T) {
	r := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	defer r.Close()

	// Fill the queue completely (4 slots may already be in workers' hands).
	for i := 0; i < cleanupQueueSize+4; i++ {
		r.disconnectChannel(uuid.New())
	}

	minCount := func() int {
		n := runtime.NumGoroutine()
		time.Sleep(50 * time.Millisecond)
		if m := runtime.NumGoroutine(); m < n {
			n = m
		}
		return n
	}
	base := minCount()

	// The caller must block; the only growth is the caller goroutine itself.
	blocked := make(chan struct{})
	go func() {
		r.disconnectChannel(uuid.New())
		close(blocked)
	}()
	time.Sleep(200 * time.Millisecond)
	select {
	case <-blocked:
		t.Fatalf("disconnectChannel did not backpressure on a saturated queue")
	default:
	}

	after := minCount()
	if after > base+1 {
		t.Fatalf("goroutine count grew from %d to %d with saturated cleanup queue: overflow spawns per-channel goroutines",
			base, after)
	}
}

func TestDisconnectChannelUnblocksWhenRelayCloses(t *testing.T) {
	r := NewRelay(zerolog.Nop(), NewDefaultRelayOption().WithChannelCleanupDelay(time.Hour))
	for i := 0; i < cleanupQueueSize+4; i++ {
		r.disconnectChannel(uuid.New())
	}

	blocked := make(chan struct{})
	go func() {
		r.disconnectChannel(uuid.New())
		close(blocked)
	}()
	select {
	case <-blocked:
		t.Fatal("disconnectChannel did not block on a saturated queue")
	case <-time.After(30 * time.Millisecond):
	}

	closed := make(chan struct{})
	go func() {
		r.Close()
		close(closed)
	}()
	select {
	case <-blocked:
	case <-time.After(250 * time.Millisecond):
		t.Fatal("disconnectChannel remained blocked after relay shutdown")
	}
	select {
	case <-closed:
	case <-time.After(250 * time.Millisecond):
		t.Fatal("relay shutdown waited for the delayed cleanup timer")
	}
	r.Close()
}

// A failed write during drainConnectorReturn requeues the message at the tail
// of the FIFO. Any messages still buffered behind it then leapfrog the failed
// one, corrupting the stream order that bufferConnectorReturn's docs promise.
func TestDrainConnectorReturnPreservesOrder(t *testing.T) {
	srv := NewLinkSocksServer(&ServerOption{Logger: zerolog.Nop()})
	defer srv.Close()

	// Real WS pair: the server side is the drain target; closing the client
	// side forces the server-side write to fail once the message is dequeued.
	up := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	var serverWS *websocket.Conn
	upgraded := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		serverWS = c
		close(upgraded)
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer ts.Close()

	cli, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer cli.Close()
	<-upgraded

	chID := uuid.New()
	od := &orphanData{queue: make(chan BaseMessage, 10)}
	for _, s := range []string{"A", "B", "C"} {
		od.queue <- DataMessage{ChannelID: chID, Data: []byte(s)}
	}
	target := &WSConn{conn: serverWS}
	srv.connCache.mu.Lock()
	srv.connCache.returnQueues[chID] = od
	srv.connCache.channelIDToConnector[chID] = target
	srv.connCache.mu.Unlock()

	_ = cli.UnderlyingConn().Close()
	srv.drainConnectorReturn(chID, target)

	deadline := time.Now().Add(time.Second)
	for len(od.queue) != 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(od.queue) != 3 {
		t.Fatalf("buffered queue length = %d, want all 3 messages requeued", len(od.queue))
	}

	od.sendMu.Lock()
	remaining := drainQueue(od.queue)
	od.sendMu.Unlock()
	want := []string{"A", "B", "C"}
	if len(remaining) != len(want) {
		t.Fatalf("remaining message count = %d, want %d", len(remaining), len(want))
	}
	for i, msg := range remaining {
		data, ok := msg.(DataMessage)
		if !ok || string(data.Data) != want[i] {
			t.Fatalf("message %d = %#v, want %q", i, msg, want[i])
		}
	}
}

func TestConnectorReturnWorkerForwardsDataAfterQueueBecomesIdle(t *testing.T) {
	srv := NewLinkSocksServer(&ServerOption{Logger: zerolog.Nop()})
	defer srv.Close()

	up := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	var serverWS *websocket.Conn
	upgraded := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		serverWS = conn
		close(upgraded)
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer ts.Close()

	clientWS, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer clientWS.Close()
	<-upgraded
	_ = clientWS.SetReadDeadline(time.Now().Add(time.Second))

	channelID := uuid.New()
	target := NewWSConn(serverWS, "return-worker-test", zerolog.Nop())
	source := &WSConn{}
	srv.connCache.mu.Lock()
	srv.connCache.channelIDToConnector[channelID] = target
	srv.connCache.channelIDToClient[channelID] = source
	srv.connCache.mu.Unlock()

	for _, sequence := range []uint64{1, 2} {
		srv.bufferConnectorReturn(channelID, DataMessage{ChannelID: channelID, Sequence: sequence}, nil)
		_, payload, err := clientWS.ReadMessage()
		if err != nil {
			t.Fatalf("read sequence %d: %v", sequence, err)
		}
		msg, err := ParseMessage(payload)
		if err != nil {
			t.Fatalf("parse sequence %d: %v", sequence, err)
		}
		data, ok := msg.(DataMessage)
		if !ok || data.Sequence != sequence {
			t.Fatalf("message = %#v, want DataMessage sequence %d", msg, sequence)
		}
	}

	srv.disconnectChannel(channelID, source, DisconnectMessage{ChannelID: channelID})
	_, payload, err := clientWS.ReadMessage()
	if err != nil {
		t.Fatalf("read terminal disconnect: %v", err)
	}
	msg, err := ParseMessage(payload)
	if err != nil {
		t.Fatalf("parse terminal disconnect: %v", err)
	}
	if disconnect, ok := msg.(DisconnectMessage); !ok || disconnect.ChannelID != channelID {
		t.Fatalf("terminal message = %#v, want channel disconnect", msg)
	}

	deadline := time.Now().Add(time.Second)
	for {
		srv.connCache.mu.RLock()
		_, exists := srv.connCache.returnQueues[channelID]
		srv.connCache.mu.RUnlock()
		if !exists {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("terminal disconnect did not clean up the return queue")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestOrphanFlush verifies buffered and subsequent messages share one ordered
// queue after the channel binds.
func TestOrphanFlush(t *testing.T) {
	r := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	defer r.Close()
	id := uuid.New()
	r.bufferOrphanData(DataMessage{ChannelID: id, Data: []byte("a")})
	r.bufferOrphanData(DataMessage{ChannelID: id, Data: []byte("b")})

	msgChan := make(chan BaseMessage, 10)
	r.messageQueues.Store(id, msgChan)
	r.flushOrphanData(id, msgChan)

	var got []string
	for i := 0; i < 2; i++ {
		select {
		case msg := <-msgChan:
			dm := msg.(DataMessage)
			got = append(got, string(dm.Data))
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for buffered orphan data")
		}
	}
	if got[0] != "a" || got[1] != "b" {
		t.Fatalf("expected order [a b], got %v", got)
	}

	r.bufferOrphanData(DataMessage{ChannelID: id, Data: []byte("c")})
	select {
	case msg := <-msgChan:
		if got := string(msg.(DataMessage).Data); got != "c" {
			t.Fatalf("subsequent message = %q, want c", got)
		}
	case <-time.After(time.Second):
		t.Fatal("subsequent data was not forwarded through the bound orphan queue")
	}

	r.orphanMu.Lock()
	_, ok := r.orphanData[id]
	r.orphanMu.Unlock()
	if !ok {
		t.Fatal("bound orphan queue was removed before channel cleanup")
	}
}

// TestOrphanExpiry verifies data buffered for a channel that never binds
// is dropped after the relay's OrphanDataTTL.
func TestOrphanExpiry(t *testing.T) {
	r := NewRelay(zerolog.Nop(), NewDefaultRelayOption().WithOrphanDataTTL(200*time.Millisecond))
	id := uuid.New()
	r.bufferOrphanData(DataMessage{ChannelID: id, Data: []byte("x")})

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r.orphanMu.Lock()
		_, ok := r.orphanData[id]
		r.orphanMu.Unlock()
		if !ok {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("orphan data not dropped within TTL")
}
