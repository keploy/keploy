package utility

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// An empty COM_INIT_DB payload used to panic on data[0]; it must be a decode
// error instead.
func TestDecodeInitDb_EmptyPayloadReturnsError(t *testing.T) {
	require.NotPanics(t, func() {
		_, err := DecodeInitDb(context.Background(), nil)
		require.Error(t, err)
	})

	pkt, err := DecodeInitDb(context.Background(), []byte{0x02, 'd', 'b'})
	require.NoError(t, err)
	require.Equal(t, byte(0x02), pkt.Command)
	require.Equal(t, "db", pkt.Schema)
}
