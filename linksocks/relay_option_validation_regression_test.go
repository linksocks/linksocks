package linksocks

import (
	"testing"

	"github.com/rs/zerolog"
)

func TestNewRelayNormalizesNonPositiveBufferSize(t *testing.T) {
	for _, size := range []int{0, -1} {
		t.Run(map[bool]string{true: "zero", false: "negative"}[size == 0], func(t *testing.T) {
			option := NewDefaultRelayOption()
			option.BufferSize = size
			relay := NewRelay(zerolog.Nop(), option)
			defer relay.Close()

			if relay.option.BufferSize != DefaultBufferSize {
				t.Fatalf("effective buffer size = %d, want %d", relay.option.BufferSize, DefaultBufferSize)
			}
			if option.BufferSize != size {
				t.Fatalf("constructor mutated caller option buffer size to %d", option.BufferSize)
			}
			buffer := *(relay.bufferPool.Get().(*[]byte))
			if len(buffer) != DefaultBufferSize {
				t.Fatalf("pooled buffer length = %d, want %d", len(buffer), DefaultBufferSize)
			}
			relay.bufferPool.Put(&buffer)
		})
	}
}
