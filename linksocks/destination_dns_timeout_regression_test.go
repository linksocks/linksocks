package linksocks

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

type blockingDestinationResolver struct{}

func (blockingDestinationResolver) LookupIPAddr(ctx context.Context, _ string) ([]net.IPAddr, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestDialTCPDestinationConnectTimeoutIncludesAccessDNSResolution(t *testing.T) {
	access, err := NewAccessControl([]AccessRule{{
		Addrs: []string{"192.0.2.0/24"},
		Ports: []PortSpec{SinglePort(443)},
	}})
	if err != nil {
		t.Fatal(err)
	}

	option := NewDefaultRelayOption().
		WithConnectTimeout(80 * time.Millisecond).
		WithDialAccessControl(access)
	relay := NewRelay(zerolog.Nop(), option)
	defer relay.Close()

	started := time.Now()
	_, err = relay.dialTCPDestinationWithResolver(
		context.Background(),
		"slow-dns.example",
		443,
		blockingDestinationResolver{},
	)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("dial error = %v, want context deadline exceeded", err)
	}
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Fatalf("DNS resolution took %s, want ConnectTimeout to bound the full dial", elapsed)
	}
}
