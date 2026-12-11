package linksocks

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math/rand"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
)

func fillPendingReplayWindow(t *testing.T, channel *logicalChannel) {
	t.Helper()
	for i := 0; i < maxPendingReplayMessages; i++ {
		if err := channel.WriteMessage(DataMessage{Protocol: "tcp", ChannelID: channel.id}); err != nil {
			t.Fatalf("fill pending replay window at %d: %v", i, err)
		}
	}
}

func TestPendingReplayWaitDoesNotBlockAcknowledgementWrites(t *testing.T) {
	previousTimeout := channelQueueBackpressureTimeout
	channelQueueBackpressureTimeout = time.Second
	defer func() { channelQueueBackpressureTimeout = previousTimeout }()

	writer := &migrationTestWriter{}
	channel := newLogicalChannel(uuid.New(), "tcp", writer, writer, channelPathDirect)
	channel.enableMigration(true)
	fillPendingReplayWindow(t, channel)

	writeDone := make(chan error, 1)
	go func() {
		writeDone <- channel.WriteMessage(DataMessage{
			Protocol: "tcp", ChannelID: channel.id, Data: []byte("next"),
		})
	}()

	select {
	case err := <-writeDone:
		t.Fatalf("data write completed before replay capacity was available: %v", err)
	case <-time.After(20 * time.Millisecond):
	}

	if err := channel.WriteMessage(ChannelDataAckMessage{ChannelID: channel.id, Sequence: 1}); err != nil {
		t.Fatalf("write acknowledgement while data is waiting: %v", err)
	}
	channel.acknowledge(1)

	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("data write after acknowledgement: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("data write did not resume after acknowledgement")
	}
	if got := len(channel.pendingMessages()); got != maxPendingReplayMessages {
		t.Fatalf("pending message count = %d, want %d", got, maxPendingReplayMessages)
	}
}

func TestPendingReplayBackpressureTimesOutWithoutDroppingQueuedData(t *testing.T) {
	previousTimeout := channelQueueBackpressureTimeout
	channelQueueBackpressureTimeout = 20 * time.Millisecond
	defer func() { channelQueueBackpressureTimeout = previousTimeout }()

	writer := &migrationTestWriter{}
	channel := newLogicalChannel(uuid.New(), "tcp", writer, writer, channelPathDirect)
	channel.enableMigration(true)
	fillPendingReplayWindow(t, channel)

	err := channel.WriteMessage(DataMessage{Protocol: "tcp", ChannelID: channel.id, Data: []byte("overflow")})
	if !errors.Is(err, errChannelPendingBackpressure) {
		t.Fatalf("pending overflow error = %v, want %v", err, errChannelPendingBackpressure)
	}
	if got := len(channel.pendingMessages()); got != maxPendingReplayMessages {
		t.Fatalf("pending message count after timeout = %d, want %d", got, maxPendingReplayMessages)
	}
}

func TestPendingReplayBackpressureTerminatesChannel(t *testing.T) {
	previousTimeout := channelQueueBackpressureTimeout
	channelQueueBackpressureTimeout = 20 * time.Millisecond
	defer func() { channelQueueBackpressureTimeout = previousTimeout }()

	relay := NewRelay(zerolog.Nop(), NewDefaultRelayOption())
	defer relay.Close()

	writer := &migrationTestWriter{}
	channelID := uuid.New()
	channel := relay.registerLogicalChannel(channelID, "tcp", writer, writer, channelPathRelay)
	channel.enableMigration(true)
	fillPendingReplayWindow(t, channel)

	err := relay.writeWithTransportGrace(context.Background(), channel, DataMessage{
		Protocol: "tcp", ChannelID: channelID, Data: []byte("overflow"),
	})
	if !errors.Is(err, errChannelPendingBackpressure) {
		t.Fatalf("write error = %v, want %v", err, errChannelPendingBackpressure)
	}
	if _, ok := relay.logicalChannel(channelID); ok {
		t.Fatal("channel remained registered after pending replay backpressure")
	}
	messages := writer.snapshot()
	if len(messages) == 0 {
		t.Fatal("channel termination did not reach the writer")
	}
	if _, ok := messages[len(messages)-1].(DisconnectMessage); !ok {
		t.Fatalf("last message = %T, want DisconnectMessage", messages[len(messages)-1])
	}
}

func TestChannelFramePayloadLimits(t *testing.T) {
	channelID := uuid.New()
	oversizedData := make([]byte, MaxChannelDataSize+1)
	if _, err := PackMessage(DataMessage{Protocol: "tcp", ChannelID: channelID, Data: oversizedData}); err == nil {
		t.Fatal("PackMessage accepted an oversized channel payload")
	}
	oversizedSealed := make([]byte, maxSealedChannelFrameSize+1)
	if _, err := PackMessage(SealedMessage{ChannelID: channelID, Data: oversizedSealed}); err == nil {
		t.Fatal("PackMessage accepted an oversized sealed payload")
	}

	payload := make([]byte, 22+MaxChannelDataSize+1)
	payload[0] = BinaryProtocolTCP
	copy(payload[1:17], channelID[:])
	payload[17] = DataCompressionNone
	binary.BigEndian.PutUint32(payload[18:22], uint32(MaxChannelDataSize+1))
	if _, err := parseMessageBody(BinaryTypeData, payload); err == nil {
		t.Fatal("parser accepted an oversized uncompressed channel payload")
	}
}

func TestCompressedChannelPayloadUsesBoundedFrameOverhead(t *testing.T) {
	channelID := uuid.New()
	data := make([]byte, MaxChannelDataSize)
	if _, err := rand.New(rand.NewSource(1)).Read(data); err != nil {
		t.Fatal(err)
	}

	encoded, err := PackMessage(DataMessage{
		Protocol: "tcp", ChannelID: channelID, Compression: DataCompressionGzip, Data: data,
	})
	if err != nil {
		t.Fatalf("pack compressed channel payload: %v", err)
	}
	if len(encoded) > maxChannelFrameSize {
		t.Fatalf("encoded frame size = %d, maximum = %d", len(encoded), maxChannelFrameSize)
	}
	decoded, err := ParseMessage(encoded)
	if err != nil {
		t.Fatalf("parse compressed channel payload: %v", err)
	}
	message, ok := decoded.(DataMessage)
	if !ok {
		t.Fatalf("decoded message type = %T, want DataMessage", decoded)
	}
	if !bytes.Equal(message.Data, data) {
		t.Fatal("compressed channel payload did not round-trip")
	}
}
