package linksocks

import (
	"context"
	"strings"
	"testing"

	"github.com/rs/zerolog"
)

func TestDialTCPDestinationRejectsUnknownUpstreamProxyType(t *testing.T) {
	option := NewDefaultRelayOption()
	option.UpstreamProxy = "127.0.0.1:1"
	option.UpstreamProxyType = ProxyType("http2")
	relay := NewRelay(zerolog.Nop(), option)
	defer relay.Close()

	_, err := relay.dialTCPDestination(context.Background(), "example.com", 80)
	if err == nil || !strings.Contains(err.Error(), "unsupported upstream proxy type") {
		t.Fatalf("dial error = %v, want unsupported upstream proxy type", err)
	}
}
