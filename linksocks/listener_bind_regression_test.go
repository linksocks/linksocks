package linksocks

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func newEagerListenerRegressionServer(t *testing.T, port int) *LinkSocksServer {
	t.Helper()
	srv := NewLinkSocksServer(DefaultServerOption().
		WithWSHost("127.0.0.1").WithWSPort(0).
		WithSocksHost("127.0.0.1").WithSocksWaitClient(false).
		WithPortPool(NewPortPool([]int{port})).
		WithLogger(zerolog.Nop()))
	t.Cleanup(srv.Close)
	return srv
}

func TestEagerReverseTokenReportsListenerBindFailure(t *testing.T) {
	blocker := reserveLifecyclePort(t)
	port := blocker.Addr().(*net.TCPAddr).Port
	srv := newEagerListenerRegressionServer(t, port)
	if err := srv.WaitReady(context.Background(), time.Second); err != nil {
		t.Fatal(err)
	}

	opts := &ReverseTokenOptions{Token: "listener-bind-regression", Port: port}
	if _, err := srv.AddReverseToken(opts); err == nil {
		t.Error("reverse token creation succeeded despite the occupied listener port")
	}
	if err := blocker.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.AddReverseToken(opts); err != nil {
		t.Errorf("retry after releasing the port failed: %v", err)
	}
}

func TestEagerServerReadinessReportsPendingListenerBindFailure(t *testing.T) {
	blocker := reserveLifecyclePort(t)
	port := blocker.Addr().(*net.TCPAddr).Port
	srv := newEagerListenerRegressionServer(t, port)

	if _, err := srv.AddReverseToken(&ReverseTokenOptions{Token: "pending-listener-bind", Port: port}); err != nil {
		return
	}
	if err := srv.WaitReady(context.Background(), time.Second); err == nil {
		t.Fatal("server reported readiness with an unavailable configured local listener")
	}
}
