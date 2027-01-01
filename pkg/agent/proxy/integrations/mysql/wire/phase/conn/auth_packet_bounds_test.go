package conn

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// Empty auth packets used to panic on data[0] instead of returning a decode
// error to the connection handler.
func TestDecodeAuthPackets_EmptyPayloadReturnsError(t *testing.T) {
	ctx := context.Background()

	require.NotPanics(t, func() {
		_, err := DecodeAuthMoreData(ctx, nil)
		require.Error(t, err)
	})
	require.NotPanics(t, func() {
		_, err := DecodeAuthSwitchRequest(ctx, nil)
		require.Error(t, err)
	})

	// Minimal one-byte payloads remain valid.
	more, err := DecodeAuthMoreData(ctx, []byte{0x03})
	require.NoError(t, err)
	require.Equal(t, byte(0x03), more.StatusTag)

	sw, err := DecodeAuthSwitchRequest(ctx, []byte{0xfe})
	require.NoError(t, err)
	require.Equal(t, byte(0xfe), sw.StatusTag)
}
