package linksocks

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestServerCloseReturnsPortsToSharedPool(t *testing.T) {
	reserved := reserveLifecyclePort(t)
	port := reserved.Addr().(*net.TCPAddr).Port
	require.NoError(t, reserved.Close())
	pool := NewPortPool([]int{port})
	newServer := func() *LinkSocksServer {
		srv := NewLinkSocksServer(DefaultServerOption().
			WithWSHost("127.0.0.1").WithWSPort(0).
			WithSocksHost("127.0.0.1").WithSocksWaitClient(false).
			WithPortPool(pool).WithLogger(zerolog.Nop()))
		t.Cleanup(srv.Close)
		return srv
	}
	first := newServer()
	result, err := first.AddReverseToken(&ReverseTokenOptions{Token: "first-server"})
	require.NoError(t, err)
	require.Equal(t, port, result.Port)
	require.NoError(t, first.WaitReady(context.Background(), time.Second))
	first.Close()

	second := newServer()
	result, err = second.AddReverseToken(&ReverseTokenOptions{Token: "second-server"})
	require.NoError(t, err, "closing the first server must release its pool reservation")
	require.Equal(t, port, result.Port)
	require.NoError(t, second.WaitReady(context.Background(), time.Second))

	first.Close()
	first.RemoveToken("first-server")
	require.Zero(t, pool.Get(port), "a closed server must not release a newer server's reservation")
	_, err = first.AddReverseToken(&ReverseTokenOptions{Token: "closed-server", Port: port})
	require.Error(t, err)
	second.Close()
	_, err = first.AddReverseToken(&ReverseTokenOptions{Token: "closed-server", Port: port})
	require.Error(t, err, "a closed server must not reserve a free port")
	require.Equal(t, port, pool.Get(port))
	pool.Put(port)
}

func TestUnstartedServerReturnsPortsToSharedPool(t *testing.T) {
	pool := NewPortPool([]int{20000})
	srv := NewLinkSocksServer(DefaultServerOption().WithPortPool(pool).WithLogger(zerolog.Nop()))
	defer srv.Close()
	result, err := srv.AddReverseToken(&ReverseTokenOptions{Token: "pending-server"})
	require.NoError(t, err)
	require.Equal(t, 20000, result.Port)
	srv.Close()
	require.Equal(t, 20000, pool.Get(20000))
	pool.Put(20000)
}
