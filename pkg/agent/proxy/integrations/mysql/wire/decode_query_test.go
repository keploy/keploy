package wire

import (
	"context"
	"encoding/hex"
	"net"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// The reading a released keploy made of a COM_QUERY with query attributes (no
// attribute names) is kept at replay only, to match what it recorded; a
// recording never carries it.
func TestDecodePayload_AnOlderKeploysReadingOfAQueryIsKeptAtReplayOnly(t *testing.T) {
	const tp = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	p := []byte{mysql.COM_QUERY, 0x01, 0x01, 0x00, 0x01, byte(mysql.FieldTypeString), 0x00, byte(len("traceparent"))}
	p = append(p, "traceparent"...)
	p = append(append(p, byte(len(tp))), tp...)
	p = append(p, "SELECT 1 AS v"...)
	packet := append([]byte{byte(len(p)), byte(len(p) >> 8), byte(len(p) >> 16), 0}, p...)
	for mode, want := range map[models.Mode]bool{models.MODE_RECORD: false, models.MODE_TEST: true} {
		client, peer := net.Pipe()
		decodeCtx := &DecodeContext{
			Mode: mode, LastOp: NewLastOpMap(), ServerGreetings: NewGreetings(),
			ClientCapabilities: mysql.CLIENT_QUERY_ATTRIBUTES | mysql.CLIENT_PROTOCOL_41,
		}
		decodeCtx.ServerGreetings.Store(client, &mysql.HandshakeV10Packet{CapabilityFlags: mysql.CLIENT_PROTOCOL_41 | mysql.CLIENT_QUERY_ATTRIBUTES})
		decodeCtx.LastOp.Store(client, RESET)
		b, err := DecodePayload(context.Background(), zap.NewNop(), packet, client, decodeCtx)
		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		got := b.Message.(*mysql.QueryPacket)
		if got.Query != "SELECT 1 AS v" || len(got.Parameters) != 1 || got.Parameters[0].Name != "traceparent" {
			t.Fatalf("%s: decoded %+v", mode, got)
		}
		if (got.LegacyQuery != "") != want || (got.LegacyParameters != nil) != want {
			t.Errorf("%s: the older keploy's reading is %q %+v; want it kept: %v", mode, got.LegacyQuery, got.LegacyParameters, want)
		}
		_ = client.Close()
		_ = peer.Close()
	}
}

// A client that announced query attributes sends a COM_QUERY with their count
// only to a server that announced them too. libmysqlclient, from 8.0.23 on,
// announces them to every server: a query it sent to MySQL 5.7 or MariaDB,
// which have none, was read as beginning with their count, did not decode and
// was not recorded. The packet itself tells, also when the greeting at hand is
// another server's. The packets are libmysqlclient's own (8.0.46, and the mysql
// command line 8.4.13 for the one with an attribute), captured on the way to
// the server; those with more attributes, a newline or a tab are made from them.
func TestDecodePayload_AQueryHasAttributesWhereItBeginsWithTheirCount(t *testing.T) {
	const (
		mysql84, mysql57, mariadb118 = uint32(0xdfffffff), uint32(0x81fff7ff), uint32(0x81fffffe)
		libmysqlclient               = uint32(0x19bfa28d)
		libmariadb                   = uint32(0x00bea28d)
		unknown                      = CLIENT_DEPRECATE_EOF // a connection joined midway, whose login was not seen
		sql                          = "53454c454354203431202b2031"
		plain                        = "03" + sql
		withCount                    = "030001" + sql
		withAttribute                = "0301010001fe00026e31027631" + sql
	)
	attributes := func(count string, n int) string { // each named n1, with the value v1
		return "03" + count + "01" + strings.Repeat("00", (n+7)/8) + "01" + strings.Repeat("fe00026e31", n) + strings.Repeat("027631", n) + sql
	}
	for name, tc := range map[string]struct {
		server, client uint32
		packet         string
		before         string // the query, before its SELECT 41 + 1
		attributes     int
	}{
		"both, and none sent":                       {mysql84, libmysqlclient, withCount, "", 0},
		"both, and one sent":                        {mysql84, libmysqlclient, withAttribute, "", 1},
		"both, and nine sent, a tab's byte":         {mysql84, libmysqlclient, attributes("09", 9), "", 9},
		"both, and 251 sent, a count of 3 bytes":    {mysql84, libmysqlclient, attributes("fcfb00", 251), "", 251},
		"the client alone, MySQL 5.7":               {mysql57, libmysqlclient, plain, "", 0},
		"the client alone, MariaDB 11.8":            {mariadb118, libmysqlclient, plain, "", 0},
		"the client alone, a newline first":         {mysql57, libmysqlclient, "030a" + sql, "\n", 0},
		"the client alone, a tab first":             {mysql57, libmysqlclient, "0309" + sql, "    ", 0}, // see replaceTabsWithSpaces
		"the server alone":                          {mysql84, libmariadb, plain, "", 0},
		"neither":                                   {mysql57, libmariadb, plain, "", 0},
		"a client whose capabilities are not known": {mysql57, unknown, plain, "", 0},

		"MySQL 8.4 behind MySQL 5.7's greeting, none sent": {mysql57, libmysqlclient, withCount, "", 0},
		"MySQL 8.4 behind MySQL 5.7's greeting, one sent":  {mysql57, libmysqlclient, withAttribute, "", 1},
		"MySQL 5.7 behind MySQL 8.4's greeting":            {mysql84, libmysqlclient, plain, "", 0},
		"MySQL 5.7 behind it, a newline first":             {mysql84, libmysqlclient, "030a" + sql, "\n", 0},
	} {
		for _, mode := range []models.Mode{models.MODE_RECORD, models.MODE_TEST} {
			t.Run(name+", "+string(mode), func(t *testing.T) {
				p, err := hex.DecodeString(tc.packet)
				if err != nil {
					t.Fatal(err)
				}
				client, peer := net.Pipe()
				t.Cleanup(func() { _ = client.Close(); _ = peer.Close() })
				decodeCtx := &DecodeContext{Mode: mode, LastOp: NewLastOpMap(), ServerGreetings: NewGreetings(), ClientCapabilities: tc.client}
				decodeCtx.ServerGreetings.Store(client, &mysql.HandshakeV10Packet{CapabilityFlags: tc.server})
				decodeCtx.LastOp.Store(client, RESET)
				b, err := DecodePayload(context.Background(), zap.NewNop(), append([]byte{byte(len(p)), byte(len(p) >> 8), 0, 0}, p...), client, decodeCtx)
				if err != nil {
					t.Fatal(err)
				}
				got := b.Message.(*mysql.QueryPacket)
				if want := tc.before + "SELECT 41 + 1"; got.Query != want || len(got.Parameters) != tc.attributes {
					t.Fatalf("decoded %+v, want %q and %d attributes", got, want, tc.attributes)
				}
				for _, a := range got.Parameters {
					if a.Name != "n1" || a.Value != "v1" {
						t.Errorf("decoded the attribute %+v, want n1 and v1", a)
					}
				}
			})
		}
	}
}
