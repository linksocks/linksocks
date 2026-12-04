package linksocks

import (
	"testing"

	"github.com/google/uuid"
)

func newSecureResumeTestSession(hub *secureHub, channelID uuid.UUID) *secureSession {
	return &secureSession{
		hub:       hub,
		channelID: channelID,
		done:      make(chan struct{}),
		authWait:  make(chan struct{}),
	}
}

func TestSecureHubClosesSessionWhenResumeCannotSwitchClosedChannel(t *testing.T) {
	hub, _, _, _ := newWarmTestHub(t)
	channelID := uuid.New()
	channel := newLogicalChannel(channelID, "tcp", &migrationTestWriter{}, &migrationTestWriter{}, channelPathDirect)
	channel.Close()
	sess := newSecureResumeTestSession(hub, channelID)
	hub.sessions.Store(channelID, sess)

	if err := hub.switchResumedSession(channel, sess); err == nil {
		t.Fatal("switching a closed channel unexpectedly succeeded")
	}
	if _, ok := hub.session(channelID); ok {
		t.Fatal("failed resume left its secure session registered")
	}
	select {
	case <-sess.done:
	default:
		t.Fatal("failed resume left its secure session running")
	}
}

func TestSecureHubFailedStaleResumeDoesNotCloseReplacementSession(t *testing.T) {
	hub, _, _, _ := newWarmTestHub(t)
	channelID := uuid.New()
	channel := newLogicalChannel(channelID, "tcp", &migrationTestWriter{}, &migrationTestWriter{}, channelPathDirect)
	channel.Close()
	stale := newSecureResumeTestSession(hub, channelID)
	replacement := newSecureResumeTestSession(hub, channelID)
	hub.sessions.Store(channelID, replacement)

	if err := hub.switchResumedSession(channel, stale); err == nil {
		t.Fatal("switching a closed channel unexpectedly succeeded")
	}
	if current, ok := hub.session(channelID); !ok || current != replacement {
		t.Fatal("failed stale resume removed the replacement session")
	}
	select {
	case <-stale.done:
	default:
		t.Fatal("stale session was not closed")
	}
	select {
	case <-replacement.done:
		t.Fatal("replacement session was closed by a stale resume")
	default:
	}
}
