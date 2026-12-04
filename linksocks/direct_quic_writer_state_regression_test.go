package linksocks

import (
	"context"
	"sync"
	"testing"
)

func TestDirectQUICWriterStateLatchingIsRaceSafe(t *testing.T) {
	writer := newDirectQUICDialWriter(context.Background(), &LinkSocksClient{}, nil, "direct-quic")

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 1000; i++ {
			writer.latchSealedResume(ProtocolVersionV2)
			writer.latchPeerCapabilities(CapabilityTCPHalfClose)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 1000; i++ {
			_ = writer.RefuseRelayFallback()
			_ = writer.PeerCapabilities()
		}
	}()
	wg.Wait()
}
