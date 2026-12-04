package linksocks

import (
	"testing"

	"github.com/google/uuid"
)

func TestSecureHubRegisterClosesReplacedSession(t *testing.T) {
	hub, _, _, _ := newWarmTestHub(t)
	channelID := uuid.New()
	old := &secureSession{
		hub:       hub,
		channelID: channelID,
		done:      make(chan struct{}),
		authWait:  make(chan struct{}),
	}
	replacement := &secureSession{
		hub:       hub,
		channelID: channelID,
		done:      make(chan struct{}),
		authWait:  make(chan struct{}),
	}

	if !hub.register(old) {
		t.Fatal("failed to register the initial session")
	}
	if !hub.register(replacement) {
		t.Fatal("failed to register the replacement session")
	}

	select {
	case <-old.done:
	default:
		t.Fatal("replaced secure session was left running")
	}
	if current, ok := hub.session(channelID); !ok || current != replacement {
		t.Fatal("replacement session was not retained in the hub")
	}
	select {
	case <-replacement.done:
		t.Fatal("replacement session was closed while registering it")
	default:
	}
}
