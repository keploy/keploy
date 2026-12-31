package recorder

import (
	"context"
	"encoding/hex"
	"testing"
	"time"

	connphase "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/conn"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// libmysqlclientLogin is a login (HandshakeResponse41) of libmysqlclient
// 8.0.46, which announces query attributes.
const libmysqlclientLogin = "a80000018da2bf1900000040ff0000000000000000000000000000000000000000000000726f6f740014032e4d86a33fc0e220e0634660465f016af53ce164656d6f006d7973716c5f6e61746976655f70617373776f72640052045f7069640436393134095f706c6174666f726d067838365f36340f5f636c69656e745f76657273696f6e06382e302e3436035f6f73054c696e75780c5f636c69656e745f6e616d65086c69626d7973716c"

// libmysqlclient, from 8.0.23 on, announces query attributes to every server,
// and sends them only to one that announced them. Every query of an
// application on it to MySQL 5.7 or MariaDB was read as beginning with their
// count and left out of the recording. The connection is Python's mysqlclient
// 1.4.6 on libmysqlclient 8.0.46 to MySQL 5.7.44, captured packet by packet.
//
// One kind of SQL still reads as a count: a "#" comment that starts with the
// byte 0x01. It is left out, with a warning.
func TestRecordV2_ALibmysqlclientQueryToAServerWithoutAttributesIsRecorded(t *testing.T) {
	packet := func(s string) []byte {
		b, err := hex.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for name, tc := range map[string]struct {
		sql     string
		want    []string
		leftOut int
	}{
		"as captured":                   {"SELECT 41 + 1", []string{"set autocommit=0", "SELECT 41 + 1"}, 0},
		"a comment that reads as count": {"#\x01\nSELECT 41 + 1", []string{"set autocommit=0"}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			resetWarnLimiters() // so not parallel
			core, logs := observer.New(zapcore.WarnLevel)
			got, leftOut, err := recordConnection(t, func(h *v2Harness, at func() time.Time) {
				h.logger = zap.New(core)
				h.sess.Logger = h.logger
				h.pushDest(packet("4a0000000a352e372e343400090000003864445d3337656000fff7080200ff81150000000000000000000031434874132a5d7b0d37297a006d7973716c5f6e61746976655f70617373776f726400"), at())
				h.pushClient(packet(libmysqlclientLogin), at())
				h.pushDest(packet("1000000200000002400000000701050464656d6f"), at())
				h.pushClient(packet("1100000003736574206175746f636f6d6d69743d30"), at())
				h.pushDest(packet("1a000001000000004000000011000f0a6175746f636f6d6d6974034f4646"), at())
				h.pushClient(wrapPacket(append([]byte{mysql.COM_QUERY}, tc.sql...), 0), at())
				for _, p := range []string{"0100000101", "1c00000203646566000000063431202b2031000c3f0004000000088100000000", "03000003023432", "07000004fe000000000000"} {
					h.pushDest(packet(p), at())
				}
				h.pushClient(packet("0100000001"), at())
			})
			if err != nil {
				t.Fatal(err)
			}
			queries := mocksOf(got, "COM_QUERY")
			if len(queries) != len(tc.want) || leftOut.count() != tc.leftOut {
				t.Fatalf("recorded %d queries and left out %d exchanges, want %d and %d", len(queries), leftOut.count(), len(tc.want), tc.leftOut)
			}
			if w := logs.FilterMessage(supervisor.LeftOutWarnMsg).All(); len(w) != tc.leftOut {
				t.Errorf("warned %d times of an exchange left out, want %d: %v", len(w), tc.leftOut, w)
			}
			for i, want := range tc.want {
				if q := queries[i].Spec.MySQLRequests[0].Message.(*mysql.QueryPacket); q.Query != want || q.ParameterCount != 0 {
					t.Errorf("query %d recorded %+v, want %q and no attributes", i, q, want)
				}
			}
			if tc.leftOut > 0 {
				return
			}
			rs, ok := queries[1].Spec.MySQLResponses[0].Message.(*mysql.TextResultSet)
			if !ok || len(rs.Rows) != 1 || len(rs.Rows[0].Values) != 1 || rs.Rows[0].Values[0].Value != "42" {
				t.Errorf("the SELECT recorded the answer %+v, want one row, 42", queries[1].Spec.MySQLResponses[0].Message)
			}
		})
	}
}

// A connection joined midway, whose login was not seen, tells nothing of its
// client's query attributes. None are read then, whatever the server
// announced: a query without them is recorded as it was sent.
func TestRecordV2_AQueryOnAConnectionJoinedMidwayIsReadWithoutAttributes(t *testing.T) {
	t.Parallel()
	for name, server := range map[string]uint32{"MySQL 5.7": 0x81fff7ff, "MariaDB 11.8": 0x81fffffe, "MySQL 8.4": 0xdfffffff} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newV2Harness(t)
			base := time.Date(2026, 4, 23, 12, 0, 0, 0, time.UTC)
			hs, err := connphase.DecodeHandshakeV10(context.Background(), zap.NewNop(), cannedHandshakeV10(t)[4:])
			if err != nil {
				t.Fatal(err)
			}
			hs.CapabilityFlags = server
			b, err := connphase.EncodeHandshakeV10(context.Background(), zap.NewNop(), hs)
			if err != nil {
				t.Fatal(err)
			}
			greeting := wrapPacket(b, 0)
			h.pushClient(cannedCOMQuery(t, 0, "SELECT 41 + 1"), base.Add(20*time.Millisecond))
			h.pushDest(cannedOK(t, 1, server), base.Add(25*time.Millisecond))
			// The server's greeting was seen on another connection.
			h.sess.Opts.NetNS = testNetNS
			ctx := postTLSCtx(t, greeting, cannedSSLRequest(t, 1), base, 3306)
			store, _ := ctx.Value(models.TLSHandshakeStoreKey).(*models.TLSHandshakeStore)
			store.RememberLast(lastGreetingKey(h.sess.Opts.PassThroughScope, h.sess.Opts.NetNS, h.sess.Opts.DstCfg), models.TLSHandshakeEntry{
				RespPackets: [][]byte{greeting}, ReqPackets: [][]byte{cannedSSLRequest(t, 1)}, ReqTimestamp: base})
			got := runPostTLS(t, h, ctx, 2)
			if q := got[1].Spec.MySQLRequests[0].Message.(*mysql.QueryPacket); q.Query != "SELECT 41 + 1" || q.ParameterCount != 0 {
				t.Errorf("recorded %+v, want SELECT 41 + 1 and no attributes", q)
			}
		})
	}
}

// On TLS that keploy reads without relaying it, a connection can be recorded
// with the greeting of another server on the same port (greetingShared,
// greetingCached). Its queries are read by what they hold: an application on
// MySQL 8.4 recorded with MySQL 5.7's greeting sends the count of its query
// attributes, and one on 5.7 recorded with 8.4's sends none.
func TestRecordV2_PostTLS_AQueryIsReadRightBehindAnotherServersGreeting(t *testing.T) {
	t.Parallel()
	const mysql57, mysql84 = uint32(0x81fff7ff), uint32(0xdfffffff)
	for name, tc := range map[string]struct {
		greeting uint32
		query    string // what libmysqlclient sends to the server it is connected to
	}{
		"MySQL 5.7":                             {mysql57, "SELECT 41 + 1"},
		"MySQL 8.4":                             {mysql84, "\x00\x01SELECT 41 + 1"},
		"MySQL 5.7 behind MySQL 8.4's greeting": {mysql84, "SELECT 41 + 1"},
		"MySQL 8.4 behind MySQL 5.7's greeting": {mysql57, "\x00\x01SELECT 41 + 1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newV2Harness(t)
			base := time.Date(2026, 4, 23, 12, 0, 0, 0, time.UTC)
			hs, err := connphase.DecodeHandshakeV10(context.Background(), zap.NewNop(), cannedHandshakeV10(t)[4:])
			if err != nil {
				t.Fatal(err)
			}
			hs.CapabilityFlags = tc.greeting
			greeting, err := connphase.EncodeHandshakeV10(context.Background(), zap.NewNop(), hs)
			if err != nil {
				t.Fatal(err)
			}
			login, err := hex.DecodeString(libmysqlclientLogin)
			if err != nil {
				t.Fatal(err)
			}
			h.pushClient(wrapPacket(login[4:], 2), base.Add(5*time.Millisecond)) // 1 was the SSLRequest
			h.pushDest(cannedOK(t, 3, tc.greeting), base.Add(10*time.Millisecond))
			h.pushClient(wrapPacket(append([]byte{mysql.COM_QUERY}, tc.query...), 0), base.Add(20*time.Millisecond))
			h.pushDest(cannedOK(t, 1, tc.greeting), base.Add(25*time.Millisecond))
			got := runPostTLS(t, h, postTLSCtx(t, wrapPacket(greeting, 0), cannedSSLRequest(t, 1), base, 3306), 2)
			if q := got[1].Spec.MySQLRequests[0].Message.(*mysql.QueryPacket); q.Query != "SELECT 41 + 1" || q.ParameterCount != 0 {
				t.Errorf("recorded %+v, want SELECT 41 + 1 and no attributes", q)
			}
		})
	}
}
