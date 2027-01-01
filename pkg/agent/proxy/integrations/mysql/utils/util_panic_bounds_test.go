package utils

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Short buffers reaching the packet-field readers are malformed wire data,
// not a reason to panic the parser goroutine: they read as zero/empty.
func TestReadUint24_ShortBufferDoesNotPanic(t *testing.T) {
	for _, data := range [][]byte{nil, {}, {0x01}, {0x01, 0x02}} {
		require.NotPanics(t, func() {
			require.Zero(t, ReadUint24(data))
		})
	}
	require.Equal(t, uint32(0x030201), ReadUint24([]byte{0x01, 0x02, 0x03}))
}

func TestGetPayloadLength_ShortBufferDoesNotPanic(t *testing.T) {
	for _, data := range [][]byte{nil, {}, {0x01}, {0x01, 0x02}} {
		require.NotPanics(t, func() {
			require.Zero(t, GetPayloadLength(data))
		})
	}
	require.Equal(t, uint32(0x030201), GetPayloadLength([]byte{0x01, 0x02, 0x03}))
}
