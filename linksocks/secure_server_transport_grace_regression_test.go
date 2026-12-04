package linksocks

import (
	"bytes"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestSecureServerWriteSurvivesWebSocketReplacement(t *testing.T) {
	relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption().WithTransportGrace(2*time.Second))
	defer relay.Close()

	oldLink, _ := newLifecycleWebSocketPair(t)
	newLink, peer := newLifecycleWebSocketPair(t)
	oldLink.SetProtocolVersion(ProtocolVersionV2)
	newLink.SetProtocolVersion(ProtocolVersionV2)
	require.NoError(t, oldLink.Close())

	hub := &secureHub{relay: relay, log: zerolog.Nop()}
	session := &secureSession{
		hub: hub, link: oldLink, channelID: uuid.New(),
		log: zerolog.Nop(), done: make(chan struct{}),
	}
	payload := []byte("pending ciphertext")
	firstWrite := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		result <- session.writeWithGrace(func(link MessageWriter) error {
			if link == oldLink {
				select {
				case <-firstWrite:
				default:
					close(firstWrite)
				}
			}
			return link.WriteMessage(SealedMessage{ChannelID: session.channelID, Data: payload})
		})
	}()

	select {
	case <-firstWrite:
	case <-time.After(time.Second):
		t.Fatal("write did not reach the disconnected server link")
	}
	select {
	case err := <-result:
		t.Fatalf("write failed before reconnect: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	session.setLink(newLink)

	select {
	case err := <-result:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("write did not resume on the replacement link")
	}
	require.NoError(t, peer.conn.SetReadDeadline(time.Now().Add(time.Second)))
	msg, err := peer.ReadMessage()
	require.NoError(t, err)
	frame, ok := msg.(SealedMessage)
	require.True(t, ok)
	require.Equal(t, session.channelID, frame.ChannelID)
	require.True(t, bytes.Equal(payload, frame.Data))
}
