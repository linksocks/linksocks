package linksocks

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func TestConnectorSecretCanBeRemovedUsingReturnedToken(t *testing.T) {
	srv, url := newConnectorOwnershipServer(t)
	provider := newOwnershipProvider(t, url, "provider-a", 1)
	secret, err := provider.AddConnectorSecret("local-regression-secret")
	if err != nil {
		t.Fatal(err)
	}
	handle := deriveConnectorTokenID(secret)
	if !srv.tokenExists(handle) {
		t.Fatal("connector was not registered")
	}
	if err := provider.RemoveConnector(secret); err != nil {
		t.Errorf("removal using the returned connector token failed: %v", err)
	}
	if srv.tokenExists(handle) {
		t.Error("connector remains registered after removal")
	}
}

func TestRemovedConnectorSecretDoesNotReturnOnReplay(t *testing.T) {
	srv, url := newConnectorOwnershipServer(t)
	provider := newOwnershipProvider(t, url, "provider-a", 1)
	secret, err := provider.AddConnectorSecret("local-regression-replay")
	if err != nil {
		t.Fatal(err)
	}
	handle := deriveConnectorTokenID(secret)
	if err := provider.RemoveConnector(handle); err != nil {
		t.Fatal(err)
	}
	if srv.tokenExists(handle) {
		t.Fatal("connector removal did not reach server")
	}
	provider.replayConnectorTokens()
	if srv.tokenExists(handle) {
		t.Error("removed connector was registered again by reconnect replay")
	}
	if key := provider.connectorAuthKey(handle); len(key) != 0 {
		t.Error("removed connector retains its authentication key")
	}
}

func TestRemovedConnectorSecretStaysRemovedAfterReconnect(t *testing.T) {
	srv, url := newConnectorOwnershipServer(t)
	provider := NewLinkSocksClient("provider-a", DefaultClientOption().WithWSURL(url).
		WithReverse(true).WithReconnect(true).
		WithReconnectDelay(20*time.Millisecond).WithLogger(zerolog.Nop()))
	t.Cleanup(provider.Close)
	if err := provider.WaitReady(context.Background(), 2*time.Second); err != nil {
		t.Fatal(err)
	}
	secret, err := provider.AddConnectorSecret("local-reconnect-revocation")
	if err != nil {
		t.Fatal(err)
	}
	handle := deriveConnectorTokenID(secret)
	if err := provider.RemoveConnector(handle); err != nil {
		t.Fatal(err)
	}
	if srv.tokenExists(handle) {
		t.Fatal("connector removal did not reach server")
	}
	old := provider.getNextWebSocket()
	if old == nil {
		t.Fatal("initial WebSocket connection missing")
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	waitLifecycleCondition(t, func() bool {
		current := provider.getNextWebSocket()
		return current != nil && current != old && srv.GetClientCount() == 1
	}, "provider did not reconnect")
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if srv.tokenExists(handle) {
			t.Fatal("removed connector was restored by an actual provider reconnect")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestReverseTokenOptionsAreIsolatedWhenReused(t *testing.T) {
	srv, url := newConnectorOwnershipServer(t)
	opts := &ReverseTokenOptions{
		Token:    "regular-provider",
		Username: "original-user",
		Password: "original-password",
	}
	first, err := srv.AddReverseToken(opts)
	if err != nil {
		t.Fatal(err)
	}
	if first.Port <= 0 {
		t.Fatal("regular provider was not assigned a port")
	}
	opts.Token = "managed-provider"
	opts.AllowManageConnector = true
	opts.Username = "different-user"
	opts.Password = "different-password"
	if _, err := srv.AddReverseToken(opts); err != nil {
		t.Fatal(err)
	}
	srv.mu.RLock()
	firstOptions := *srv.tokenOptions[first.Token]
	srv.mu.RUnlock()
	if firstOptions.Username != "original-user" || firstOptions.Password != "original-password" {
		t.Error("reusing the options changed credentials of the first token")
	}
	if firstOptions.AllowManageConnector {
		t.Error("reusing the options changed management permission of the first token")
	}
	regular := newOwnershipProvider(t, url, first.Token, 1)
	if _, err := regular.AddConnector("regular-provider-connector"); err == nil {
		t.Error("regular provider unexpectedly acquired connector management permission")
	}
	managed := newOwnershipProvider(t, url, opts.Token, 1)
	if _, err := managed.AddConnector("managed-provider-connector"); err != nil {
		t.Fatalf("managed provider could not register its connector: %v", err)
	}
}

func TestRevokingProviderWakesPendingConnectorWait(t *testing.T) {
	srv, _ := newConnectorOwnershipServer(t)
	result := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_, err := srv.waitForNextWebSocket(ctx, "provider-a", 5*time.Second, 0)
		result <- err
	}()
	waitLifecycleCondition(t, func() bool {
		return srv.GetConnectorWaitCount("provider-a") == 1
	}, "provider wait did not start")
	if !srv.RemoveToken("provider-a") {
		t.Fatal("provider removal failed")
	}
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("wait for revoked provider unexpectedly succeeded")
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatal("pending connector wait did not terminate when its provider was revoked")
	}
}

func TestConnectorRemovalAndReplayAreSerialized(t *testing.T) {
	srv, url := newConnectorOwnershipServer(t)
	provider := newOwnershipProvider(t, url, "provider-a", 2)
	for i := 0; i < 20; i++ {
		secret, err := provider.AddConnectorSecret(fmt.Sprintf("parallel-secret-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		token, err := provider.AddConnector(fmt.Sprintf("parallel-token-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		result := make(chan error, 2)
		var replay sync.WaitGroup
		replay.Add(1)
		go func() {
			defer replay.Done()
			<-start
			provider.replayConnectorTokens()
		}()
		for _, credential := range []string{secret, token} {
			go func() {
				<-start
				result <- provider.RemoveConnector(credential)
			}()
		}
		close(start)
		for range 2 {
			if err := <-result; err != nil {
				t.Fatal(err)
			}
		}
		replay.Wait()
		if srv.tokenExists(token) || srv.tokenExists(deriveConnectorTokenID(secret)) {
			t.Fatal("concurrent replay restored a removed connector")
		}
		if key := provider.connectorAuthKey(deriveConnectorTokenID(secret)); len(key) != 0 {
			t.Fatal("removed connector retained its authentication key")
		}
	}
}

func TestProviderWaitIsolatedFromRecreatedToken(t *testing.T) {
	srv, url := newConnectorOwnershipServer(t)
	const token = "provider-a"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	old := make(chan error, 1)
	go func() {
		_, err := srv.waitForNextWebSocket(ctx, token, 5*time.Second, 0)
		old <- err
	}()
	waitLifecycleCondition(t, func() bool {
		return srv.GetConnectorWaitCount(token) == 1
	}, "old provider wait did not start")
	if !srv.RemoveToken(token) {
		t.Fatal("provider removal failed")
	}
	if _, err := srv.AddReverseToken(&ReverseTokenOptions{Token: token}); err != nil {
		t.Fatal(err)
	}
	fresh := make(chan error, 1)
	go func() {
		_, err := srv.waitForNextWebSocket(ctx, token, 5*time.Second, 0)
		fresh <- err
	}()
	waitLifecycleCondition(t, func() bool {
		return srv.GetConnectorWaitCount(token) == 1
	}, "new provider wait did not start")
	select {
	case err := <-old:
		if !errors.Is(err, errProviderRevoked) {
			t.Fatalf("old wait returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("old wait did not terminate")
	}
	if count := srv.GetConnectorWaitCount(token); count != 1 {
		t.Fatalf("new waiter count = %d, want 1", count)
	}
	newOwnershipProvider(t, url, token, 1)
	select {
	case err := <-fresh:
		if err != nil {
			t.Fatalf("new wait returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("new provider did not wake the new waiter")
	}
}

func TestServerCloseWakesProviderWaits(t *testing.T) {
	srv, _ := newConnectorOwnershipServer(t)
	result := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_, err := srv.waitForNextWebSocket(ctx, "provider-a", 5*time.Second, 0)
		result <- err
	}()
	waitLifecycleCondition(t, func() bool {
		return srv.GetConnectorWaitCount("provider-a") == 1
	}, "provider wait did not start")
	srv.Close()
	select {
	case err := <-result:
		if !errors.Is(err, errProviderRevoked) {
			t.Fatalf("wait returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("provider wait survived server shutdown")
	}
}
