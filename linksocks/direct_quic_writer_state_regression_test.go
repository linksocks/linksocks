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

func TestDirectQUICWriterMigrationContractIsLatched(t *testing.T) {
	v1Client := &LinkSocksClient{}
	v1Client.directRemoteProtocolVersion = MinVersionMigration
	v1Writer := newDirectQUICDialWriter(context.Background(), v1Client, nil, "direct-quic")
	v1Client.directMu.Lock()
	v1Client.directRemoteProtocolVersion = 0
	v1Client.directMu.Unlock()
	if !v1Writer.usesMigration("tcp") {
		t.Fatal("V1 migration contract was lost when the peer version reset")
	}

	v2Client := &LinkSocksClient{}
	v2Client.directRemoteProtocolVersion = ProtocolVersionV2
	v2Writer := newDirectQUICDialWriter(context.Background(), v2Client, nil, "direct-quic")
	v2Client.directMu.Lock()
	v2Client.directRemoteProtocolVersion = 0
	v2Client.directMu.Unlock()
	if !v2Writer.usesMigration("tcp") {
		t.Fatal("V2 TCP sealed-resume contract was lost when the peer version reset")
	}
	if v2Writer.usesMigration("udp") {
		t.Fatal("V2 UDP unexpectedly enabled ordered replay")
	}
}
