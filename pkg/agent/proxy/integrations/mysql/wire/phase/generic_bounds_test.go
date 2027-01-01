package phase

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

// A truncated EOF payload used to panic on data[0] (empty) or on the
// protocol-4.1 fields; it must decode to an error instead.
func TestDecodeEOF_TruncatedPacketReturnsError(t *testing.T) {
	ctx := context.Background()
	for _, data := range [][]byte{nil, {}, {0xfe}, {0xfe, 0x00}, {0xfe, 0x00, 0x00, 0x00}} {
		_, err := DecodeEOF(ctx, data, mysql.CLIENT_PROTOCOL_41)
		require.Error(t, err, "data %x", data)
	}

	// A one-byte legacy EOF without protocol 4.1 remains valid.
	pkt, err := DecodeEOF(ctx, []byte{0xfe}, 0)
	require.NoError(t, err)
	require.Equal(t, byte(0xfe), pkt.Header)

	// The full protocol-4.1 EOF still decodes.
	pkt, err = DecodeEOF(ctx, []byte{0xfe, 0x01, 0x00, 0x02, 0x00}, mysql.CLIENT_PROTOCOL_41)
	require.NoError(t, err)
	require.Equal(t, uint16(1), pkt.Warnings)
	require.Equal(t, uint16(2), pkt.StatusFlags)
}

// A malformed length-encoded integer in an OK packet used to leave the
// cursor past the payload and panic when reading status flags/warnings.
func TestDecodeOk_MalformedLenEncReturnsError(t *testing.T) {
	ctx := context.Background()
	caps := uint32(mysql.CLIENT_PROTOCOL_41)

	// First lenenc integer is a lone 0xfe marker with its 8 bytes missing.
	data := []byte{0x00, 0xfe, 0x00, 0x00, 0x00, 0x00, 0x00}
	require.NotPanics(t, func() {
		_, err := DecodeOk(ctx, data, caps)
		require.Error(t, err)
	})

	// The two lenenc integers consume 9 bytes total, leaving only 3 of the
	// 4 bytes the status flags and warnings need.
	data = []byte{0x00, 0xfc, 0x00, 0x00, 0xfc, 0x00, 0x00, 0x00, 0x00, 0x00}
	require.NotPanics(t, func() {
		_, err := DecodeOk(ctx, data, caps)
		require.Error(t, err)
	})

	// First lenenc integer consumes the rest of the packet, leaving no room
	// for the second one.
	data = []byte{0x00, 0xfe, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08}
	require.NotPanics(t, func() {
		_, err := DecodeOk(ctx, data, caps)
		require.Error(t, err)
	})

	// A valid OK packet still decodes.
	pkt, err := DecodeOk(ctx, []byte{0x00, 0x00, 0x00, 0x02, 0x00, 0x01, 0x00}, caps)
	require.NoError(t, err)
	require.Equal(t, uint16(2), pkt.StatusFlags)
	require.Equal(t, uint16(1), pkt.Warnings)
}
