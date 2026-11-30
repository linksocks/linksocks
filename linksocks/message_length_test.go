package linksocks

import (
	"encoding/binary"
	"testing"
)

func TestBinaryMessageRejectsOversizedLengths(t *testing.T) {
	for _, tc := range []struct {
		kind       byte
		sizeOffset int
	}{
		{BinaryTypeData, 18}, {BinaryTypeSealed, 16}, {BinaryTypeWebData, 17},
		{BinaryTypeLog, 0}, {BinaryTypePartners, 0}, {BinaryTypeDirectCapabilities, 0},
		{BinaryTypeDirectRendezvous, 0}, {BinaryTypeDirectStatus, 0}, {BinaryTypeDirectSealed, 0},
		{BinaryTypeWebRegister, 0}, {BinaryTypeWebResponse, 0},
	} {
		for _, length := range []uint32{0x7fffffff, 0x80000000, 0xffffffff} {
			payload := make([]byte, tc.sizeOffset+4)
			if tc.kind == BinaryTypeData {
				payload[0] = BinaryProtocolTCP
			}
			binary.BigEndian.PutUint32(payload[tc.sizeOffset:], length)
			if _, err := parseMessageBody(tc.kind, payload); err == nil {
				t.Errorf("type %02x accepted length %d", tc.kind, length)
			}
		}
	}
}
