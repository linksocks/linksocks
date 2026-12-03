package linksocks

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
)

func newConnectorOwnershipServer(t *testing.T) (*LinkSocksServer, string) {
	t.Helper()
	reserved := reserveLifecyclePort(t)
	port := reserved.Addr().(*net.TCPAddr).Port
	if err := reserved.Close(); err != nil {
		t.Fatal(err)
	}
	srv := NewLinkSocksServer(DefaultServerOption().WithWSHost("127.0.0.1").WithWSPort(port).WithLogger(zerolog.Nop()))
	t.Cleanup(srv.Close)
	for _, token := range []string{"provider-a", "provider-b"} {
		if _, err := srv.AddReverseToken(&ReverseTokenOptions{Token: token, AllowManageConnector: true}); err != nil {
			t.Fatal(err)
		}
	}
	if err := srv.WaitReady(context.Background(), time.Second); err != nil {
		t.Fatal(err)
	}
	return srv, fmt.Sprintf("ws://127.0.0.1:%d", port)
}

func newOwnershipProvider(t *testing.T, url, token string, threads int) *LinkSocksClient {
	t.Helper()
	client := NewLinkSocksClient(token, DefaultClientOption().WithWSURL(url).
		WithReverse(true).WithThreads(threads).WithLogger(zerolog.Nop()))
	t.Cleanup(client.Close)
	if err := client.WaitReady(context.Background(), 2*time.Second); err != nil {
		t.Fatal(err)
	}
	return client
}

func TestProviderCannotRemoveAnotherProvidersConnector(t *testing.T) {
	srv, url := newConnectorOwnershipServer(t)
	a := newOwnershipProvider(t, url, "provider-a", 1)
	b := newOwnershipProvider(t, url, "provider-b", 1)
	token, err := b.AddConnector("connector-b")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.RemoveConnector(token); err == nil {
		t.Error("removal of a connector owned by another provider succeeded")
	}
	channelID := uuid.New()
	responses := make(chan BaseMessage, 1)
	a.relay.messageQueues.Store(channelID, responses)
	defer a.relay.messageQueues.Delete(channelID)
	if err := a.getNextWebSocket().WriteMessage(ConnectorMessage{
		Operation: "remove", ChannelID: channelID, ConnectorToken: token,
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case msg := <-responses:
		response, ok := msg.(ConnectorResponseMessage)
		if !ok || response.Success {
			t.Fatal("server accepted a removal request from a different provider")
		}
	case <-time.After(time.Second):
		t.Fatal("server did not respond to connector removal request")
	}
	if !srv.tokenExists(token) {
		t.Error("another provider's connector was removed")
	}
}

func TestRevokingAutonomyProviderRemovesOwnedConnectors(t *testing.T) {
	srv, url := newConnectorOwnershipServer(t)
	provider := newOwnershipProvider(t, url, "provider-a", 1)
	token, err := provider.AddConnector("connector-a")
	if err != nil {
		t.Fatal(err)
	}
	connector := NewLinkSocksClient(token, DefaultClientOption().WithWSURL(url).
		WithSocksHost("127.0.0.1").WithSocksPort(0).WithLogger(zerolog.Nop()))
	t.Cleanup(connector.Close)
	if err := connector.WaitReady(context.Background(), 2*time.Second); err != nil {
		t.Fatal(err)
	}
	if !srv.RemoveToken("provider-a") {
		t.Fatal("provider token removal failed")
	}
	if srv.tokenExists(token) {
		t.Error("connector token remains after its parent provider was revoked")
	}
	if count := srv.GetTokenClientCount(token); count != 0 {
		t.Errorf("revoked provider's connector still has %d active clients", count)
	}
	replacement := newOwnershipProvider(t, url, "provider-b", 1)
	if _, err := replacement.AddConnector(token); err != nil {
		t.Errorf("removed provider's connector token cannot be reused: %v", err)
	}
}

func TestMultithreadedAutonomyProviderSharesConnectorIdentity(t *testing.T) {
	srv, url := newConnectorOwnershipServer(t)
	provider := newOwnershipProvider(t, url, "provider-a", 2)
	waitLifecycleCondition(t, func() bool {
		return srv.GetClientCount() == 2
	}, "provider did not establish both WebSocket connections")
	waitLifecycleCondition(t, func() bool {
		provider.mu.RLock()
		defer provider.mu.RUnlock()
		count := 0
		for _, ws := range provider.websockets {
			if ws != nil {
				count++
			}
		}
		return count == 2
	}, "both provider connections were not available")
	for i := 0; i < 4; i++ {
		if _, err := provider.AddConnector("shared-connector"); err != nil {
			t.Fatalf("registration on provider link %d failed: %v", i+1, err)
		}
	}
}

func TestAutonomyProviderRestoresConnectorAfterRelayLinkReconnect(t *testing.T) {
	srv, url := newConnectorOwnershipServer(t)
	provider := NewLinkSocksClient("provider-a", DefaultClientOption().WithWSURL(url).
		WithReverse(true).WithThreads(1).WithReconnect(true).
		WithReconnectDelay(20*time.Millisecond).WithLogger(zerolog.Nop()))
	t.Cleanup(provider.Close)
	if err := provider.WaitReady(context.Background(), 2*time.Second); err != nil {
		t.Fatal(err)
	}
	token, err := provider.AddConnector("reconnect-connector")
	if err != nil {
		t.Fatal(err)
	}
	old := provider.getNextWebSocket()
	if old == nil {
		t.Fatal("initial WebSocket connection is missing")
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	waitLifecycleCondition(t, func() bool {
		current := provider.getNextWebSocket()
		return current != nil && current != old && srv.GetClientCount() == 1
	}, "provider did not reconnect")
	if _, err := provider.AddConnector(token); err != nil {
		t.Fatalf("provider could not restore its connector on the same relay after reconnect: %v", err)
	}
}

func TestAutonomyProviderInstanceIsScopedToParentToken(t *testing.T) {
	srv, url := newConnectorOwnershipServer(t)
	instance := uuid.New()
	connect := func(token string) *LinkSocksClient {
		t.Helper()
		client := NewLinkSocksClient(token, DefaultClientOption().WithWSURL(url).
			WithReverse(true).WithLogger(zerolog.Nop()))
		client.instanceID = instance
		t.Cleanup(client.Close)
		if err := client.WaitReady(context.Background(), 2*time.Second); err != nil {
			t.Fatal(err)
		}
		return client
	}
	a := connect("provider-a")
	b := connect("provider-b")
	first, err := a.AddConnector("scoped-a")
	if err != nil {
		t.Fatal(err)
	}
	second, err := b.AddConnector("scoped-b")
	if err != nil {
		t.Fatal(err)
	}
	srv.mu.RLock()
	ownerA, ownerB := srv.connectorTokens[first], srv.connectorTokens[second]
	srv.mu.RUnlock()
	if ownerA == "" || ownerB == "" || ownerA == ownerB {
		t.Fatalf("different parent tokens share an internal identity: %q, %q", ownerA, ownerB)
	}
	if err := b.RemoveConnector(first); err == nil {
		t.Fatal("provider can remove another parent's connector")
	}
	if err := a.RemoveConnector(first); err != nil {
		t.Fatal(err)
	}
	if srv.tokenExists(first) {
		t.Fatal("owned connector was not removed")
	}
	if !srv.RemoveToken("provider-a") || !srv.tokenExists(second) {
		t.Fatal("revoking one parent affected another parent's connector")
	}
	if _, err := b.AddConnector(second); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentTokenCreationAcrossRolesHasSingleWinner(t *testing.T) {
	srv := NewLinkSocksServer(DefaultServerOption().WithLogger(zerolog.Nop()))
	t.Cleanup(srv.Close)
	if _, err := srv.AddReverseToken(&ReverseTokenOptions{Token: "parent", AllowManageConnector: true}); err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 100; attempt++ {
		token := fmt.Sprintf("shared-role-%d", attempt)
		start := make(chan struct{})
		results := make(chan error, 4)
		create := []func() error{
			func() error { _, err := srv.AddForwardToken(token); return err },
			func() error {
				_, err := srv.AddReverseToken(&ReverseTokenOptions{Token: token, Port: 18080})
				return err
			},
			func() error {
				_, err := srv.AddReverseToken(&ReverseTokenOptions{Token: token, AllowManageConnector: true})
				return err
			},
			func() error { _, err := srv.AddConnectorToken(token, "parent"); return err },
		}
		for _, fn := range create {
			go func() {
				<-start
				results <- fn()
			}()
		}
		close(start)
		successes := 0
		for range create {
			if err := <-results; err == nil {
				successes++
			}
		}
		if successes != 1 {
			t.Fatalf("attempt %d: %d token creations succeeded across different roles", attempt, successes)
		}
		if !srv.RemoveToken(token) || srv.tokenExists(token) {
			t.Fatal("created token could not be removed")
		}
	}
}

func TestConcurrentForwardTokenCreationHasSingleWinner(t *testing.T) {
	srv := NewLinkSocksServer(DefaultServerOption().WithLogger(zerolog.Nop()))
	t.Cleanup(srv.Close)
	const workers = 64
	for attempt := 0; attempt < 100; attempt++ {
		token := fmt.Sprintf("concurrent-%d", attempt)
		start := make(chan struct{})
		results := make(chan error, workers)
		var ready sync.WaitGroup
		ready.Add(workers)
		for i := 0; i < workers; i++ {
			go func() {
				ready.Done()
				<-start
				_, err := srv.AddForwardToken(token)
				results <- err
			}()
		}
		ready.Wait()
		close(start)
		successes := 0
		for i := 0; i < workers; i++ {
			if err := <-results; err == nil {
				successes++
			}
		}
		if successes != 1 {
			t.Fatalf("attempt %d: %d concurrent creations reported success for a single token", attempt, successes)
		}
	}
}
