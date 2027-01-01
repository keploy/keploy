package preparedstmt

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// An empty COM_STMT_PREPARE payload used to panic on data[0]; it must be a
// decode error instead.
func TestDecodeStmtPrepare_EmptyPayloadReturnsError(t *testing.T) {
	require.NotPanics(t, func() {
		_, err := DecodeStmtPrepare(context.Background(), nil)
		require.Error(t, err)
	})

	pkt, err := DecodeStmtPrepare(context.Background(), []byte{0x16, 'S', 'E', 'L', 'E', 'C', 'T'})
	require.NoError(t, err)
	require.Equal(t, byte(0x16), pkt.Command)
	require.Equal(t, "SELECT", pkt.Query)
}
