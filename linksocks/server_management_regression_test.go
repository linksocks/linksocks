package linksocks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func TestServerServeReportsBindFailure(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	port := listener.Addr().(*net.TCPAddr).Port
	srv := NewLinkSocksServer(DefaultServerOption().WithWSHost("127.0.0.1").WithWSPort(port).WithLogger(zerolog.Nop()))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	err = srv.Serve(ctx)
	var opErr *net.OpError
	if !errors.As(err, &opErr) || opErr.Op != "listen" {
		t.Fatalf("Serve returned %v, want the listener bind error", err)
	}
}

func newManagementRegressionServer(t *testing.T, pool *PortPool) (*LinkSocksServer, string) {
	t.Helper()
	srv := NewLinkSocksServer(DefaultServerOption().WithPortPool(pool).WithLogger(zerolog.Nop()).WithAPI("primary"))
	t.Cleanup(srv.Close)
	mux := http.NewServeMux()
	NewAPIHandler(srv, "primary").RegisterHandlers(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return srv, ts.URL
}

func TestReverseTokenAPIRejectsInvalidPort(t *testing.T) {
	for _, port := range []int{-1, -10, 65536, 100000} {
		t.Run(string(mustManagementJSON(t, port)), func(t *testing.T) {
			srv, url := newManagementRegressionServer(t, NewPortPool([]int{18080}))
			req := TokenRequest{Type: "reverse", Token: "invalid-port", Port: port}
			_, body := apiRequest(t, http.MethodPost, url+"/api/token", "primary", mustManagementJSON(t, req))
			var resp TokenResponse
			if err := json.Unmarshal(body, &resp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if resp.Success {
				t.Errorf("invalid port %d was accepted: %+v", port, resp)
			}
			if srv.tokenExists(req.Token) {
				t.Errorf("invalid port %d left a registered token", port)
			}
		})
	}
}

func mustManagementJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestFailedReverseTokenAllocationLeavesNoIndex(t *testing.T) {
	srv, url := newManagementRegressionServer(t, NewPortPool([]int{18080}))
	if _, err := srv.AddReverseToken(&ReverseTokenOptions{Token: "existing", Port: 18080}); err != nil {
		t.Fatal(err)
	}
	srv.mu.RLock()
	before := len(srv.sha256TokenMap)
	srv.mu.RUnlock()

	req := TokenRequest{Type: "reverse", Token: "failed-allocation", Port: 18080}
	_, body := apiRequest(t, http.MethodPost, url+"/api/token", "primary", mustManagementJSON(t, req))
	var resp TokenResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Success {
		t.Fatal("expected the allocated port to be rejected")
	}

	hash := sha256.Sum256([]byte(req.Token))
	srv.mu.RLock()
	_, exists := srv.sha256TokenMap[hex.EncodeToString(hash[:])]
	after := len(srv.sha256TokenMap)
	srv.mu.RUnlock()
	if exists || after != before {
		t.Errorf("failed allocation left a token index: exists=%v, before=%d, after=%d", exists, before, after)
	}
	if srv.tokenExists(req.Token) {
		t.Error("failed allocation left a registered token")
	}
}

func TestForwardTokenStatusCountsOnlyItsClients(t *testing.T) {
	srv, url := newManagementRegressionServer(t, NewPortPool([]int{18080}))
	for _, token := range []string{"connected", "unused"} {
		if _, err := srv.AddForwardToken(token); err != nil {
			t.Fatal(err)
		}
	}

	ws, _ := newLifecycleWebSocketPair(t)
	hash := sha256.Sum256([]byte("connected"))
	req := httptest.NewRequest(http.MethodGet, "/socket?token="+hex.EncodeToString(hash[:]), nil)
	auth, ok := srv.authenticateWebSocketClient(ws, req)
	if !ok || !srv.registerWebSocketClient(auth, ws) {
		t.Fatal("failed to register the connected token")
	}
	t.Cleanup(func() { srv.cleanupConnection(auth.clientID, auth.internalToken) })

	code, body := apiRequest(t, http.MethodGet, url+"/api/status", "primary", nil)
	if code != http.StatusOK {
		t.Fatalf("status API: %d %s", code, body)
	}
	var resp struct {
		Tokens []TokenStatus
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	counts := make(map[string]int)
	for _, token := range resp.Tokens {
		counts[token.Token] = token.ClientsCount
	}
	if count, exists := counts["connected"]; !exists || count != 1 {
		t.Errorf("connected token count: %d, exists=%v; want 1", count, exists)
	}
	if count, exists := counts["unused"]; !exists || count != 0 {
		t.Errorf("unused token count: %d, exists=%v; want 0", count, exists)
	}
	if count := srv.GetTokenClientCount("unused"); count != 0 {
		t.Errorf("GetTokenClientCount for unused token: %d, want 0", count)
	}
}
