package wire

import (
	"context"
	"fmt"
	"net"
	"testing"

	connection "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/conn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

const loginCaps = mysql.CLIENT_PROTOCOL_41 | mysql.CLIENT_PLUGIN_AUTH | mysql.CLIENT_SECURE_CONNECTION

func framed(seq byte, payload []byte) []byte {
	return append([]byte{byte(len(payload)), byte(len(payload) >> 8), byte(len(payload) >> 16), seq}, payload...)
}

// afterGreeting returns a connection whose server greeting has been decoded.
func afterGreeting(t *testing.T, mode models.Mode) (net.Conn, *DecodeContext) {
	t.Helper()
	client, peer := net.Pipe()
	t.Cleanup(func() { _ = client.Close(); _ = peer.Close() })
	decodeCtx := &DecodeContext{Mode: mode, LastOp: NewLastOpMap(), ServerGreetings: NewGreetings()}
	decodeCtx.LastOp.Store(client, mysql.HandshakeV10)
	decodeCtx.ServerGreetings.Store(client, &mysql.HandshakeV10Packet{CapabilityFlags: loginCaps})
	return client, decodeCtx
}

func loginWithFirstByte(t *testing.T, first byte) []byte {
	t.Helper()
	payload, err := connection.EncodeHandshakeResponse41(context.Background(), zap.NewNop(), &mysql.HandshakeResponse41Packet{
		CapabilityFlags: loginCaps | uint32(first),
		MaxPacketSize:   1 << 24,
		CharacterSet:    0x21,
		Username:        "appuser",
		AuthResponse:    make([]byte, 20),
		Database:        "app",
		AuthPluginName:  "mysql_native_password",
	})
	if err != nil {
		t.Fatal(err)
	}
	if payload[0] != first {
		t.Fatalf("the login begins with 0x%02x; want 0x%02x", payload[0], first)
	}
	return payload
}

// A login opens with the low byte of the client's capability flags, which can
// be any value: MariaDB's connectors send 0x0a, the number of a server greeting,
// when a database is set and LOAD DATA LOCAL is off. It leaves no last operation
// behind, so an OK, an ERR, an AuthMoreData and an AuthSwitchRequest that answer
// the login are each decoded as such whatever that byte was, with and without
// TLS.
func TestTheAnswerToALoginIsDecodedWhateverTheLoginsFirstByte(t *testing.T) {
	answers := []struct {
		name    string
		payload []byte
		want    string
	}{
		{"OK", []byte{0x00, 0x00, 0x00, 0x02, 0x00, 0x00, 0x00}, mysql.StatusToString(mysql.OK)},
		{"ERR", append([]byte{0xff, 0x15, 0x04}, "#28000Access denied"...), mysql.StatusToString(mysql.ERR)},
		{"AuthMoreData", []byte{0x01, 0x03}, mysql.AuthStatusToString(mysql.AuthMoreData)},
		{"AuthSwitchRequest", append(append([]byte{0xfe}, "mysql_native_password\x00"...), make([]byte, 21)...), mysql.AuthStatusToString(mysql.AuthSwitchRequest)},
	}
	for _, mode := range []models.Mode{models.MODE_RECORD, models.MODE_TEST} {
		for _, tls := range []bool{false, true} {
			for _, answer := range answers {
				t.Run(fmt.Sprintf("%s/tls=%v/%s", mode, tls, answer.name), func(t *testing.T) {
					for first := 0; first < 256; first++ {
						client, decodeCtx := afterGreeting(t, mode)
						decode := func(packet []byte) (string, error) {
							pkt, err := DecodePayload(context.Background(), zap.NewNop(), packet, client, decodeCtx)
							if err != nil {
								return "", err
							}
							return pkt.Header.Type, nil
						}
						login := loginWithFirstByte(t, byte(first))
						seq := byte(1)
						if tls {
							// The SSLRequest is the login's first 32 bytes.
							request := append([]byte(nil), login[:32]...)
							request[1] |= byte(mysql.CLIENT_SSL >> 8)
							if got, err := decode(framed(seq, request)); err != nil || got != mysql.SSLRequest {
								t.Errorf("first byte 0x%02x: the SSLRequest is decoded as %q, %v", first, got, err)
								continue
							}
							seq++
						}
						if got, err := decode(framed(seq, login)); err != nil || got != mysql.HandshakeResponse41 {
							t.Errorf("first byte 0x%02x: the login is decoded as %q, %v", first, got, err)
							continue
						}
						if op, ok := decodeCtx.LastOp.Load(client); !ok || op != RESET {
							t.Errorf("first byte 0x%02x: the last operation after the login is 0x%02x (set: %v); want none", first, op, ok)
						}
						if got, err := decode(framed(seq+1, answer.payload)); err != nil || got != answer.want {
							t.Errorf("first byte 0x%02x: the answer is decoded as %q, %v; want %q", first, got, err, answer.want)
						}
					}
				})
			}
		}
	}
}
