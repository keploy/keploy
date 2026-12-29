package replayer

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/directive"
	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/recorder"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// A route is how the recorder is given a connection.
type route string

const (
	noTLS route = "without TLS"
	// The proxy ends the application's TLS and opens its own to the server.
	proxyTLS route = "TLS ended by the proxy"
	// The capture sees the greeting and the SSLRequest on the raw connection
	// and the rest where the application's TLS library reads and writes it.
	observedTLS route = "TLS observed in the application"
)

// recordOver is recordCapture for a connection given to the recorder by via.
func recordOver(t *testing.T, conv []capturedPacket, via route) []*models.Mock {
	t.Helper()
	if via == noTLS {
		return recordCapture(t, conv)
	}
	base := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	seen := conv
	if via == observedTLS {
		store := models.NewTLSHandshakeStore()
		store.Push(models.HandshakeStoreKey("", 3306), models.TLSHandshakeEntry{
			RespPackets: [][]byte{conv[0].bytes}, ReqPackets: [][]byte{conv[1].bytes}, ReqTimestamp: base,
		})
		ctx = context.WithValue(context.WithValue(ctx, models.PostTLSModeKey, true), models.TLSHandshakeStoreKey, store)
		seen = conv[2:]
	}
	clientCh := make(chan fakeconn.Chunk, len(seen))
	destCh := make(chan fakeconn.Chunk, len(seen))
	mocks := make(chan *models.Mock, len(seen)+1)
	for i, p := range seen {
		at := base.Add(time.Duration(i+1) * time.Millisecond)
		c := fakeconn.Chunk{ConnSeq: fakeconn.ConnSeqOf(uint64(i + 1)), Bytes: p.bytes, ReadAt: at, WrittenAt: at, Dir: fakeconn.FromClient}
		if p.fromServer {
			c.Dir = fakeconn.FromDest
			destCh <- c
		} else {
			clientCh <- c
		}
	}
	close(clientCh)
	close(destCh)
	directives, acks := make(chan directive.Directive, 4), make(chan directive.Ack, 4)
	go func() {
		select {
		case d := <-directives:
			acks <- directive.Ack{Kind: d.Kind, OK: true, BoundaryReadAt: base, BoundaryWrittenAt: base}
		case <-ctx.Done():
		}
	}()
	sess := &supervisor.Session{
		ClientStream: fakeconn.New(clientCh, nil, nil),
		DestStream:   fakeconn.New(destCh, nil, nil),
		Directives:   directives,
		Acks:         acks,
		Mocks:        mocks,
		Logger:       zap.NewNop(),
		Ctx:          ctx,
		ClientConnID: "1",
		DestConnID:   "2",
		Opts:         models.OutgoingOptions{DstCfg: &models.ConditionalDstCfg{Addr: testDBAddr, Port: 3306}},
	}
	if err := recorder.RecordV2(ctx, zap.NewNop(), sess); err != nil && err != io.EOF {
		t.Logf("RecordV2 ended with %v", err)
	}
	close(mocks)
	var got []*models.Mock
	for m := range mocks {
		got = append(got, m)
	}
	return got
}

// exchanges is what each mock holds, by its packets' types, with the start of
// each query.
func exchanges(mocks []*models.Mock) string {
	var b strings.Builder
	for _, m := range mocks {
		for _, r := range m.Spec.MySQLRequests {
			b.WriteString(" > " + r.Header.Type)
			if q, ok := r.Message.(*mysql.QueryPacket); ok {
				b.WriteString(" " + q.Query[:min(len(q.Query), 40)])
			}
		}
		for _, r := range m.Spec.MySQLResponses {
			b.WriteString(" < " + r.Header.Type)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// isSSLRequest reports whether p is the short login packet that asks for TLS: 32
// bytes, sent in answer to the greeting.
func isSSLRequest(p capturedPacket) bool {
	return !p.fromServer && p.bytes[3] == 1 && len(p.bytes) == 4+32
}

// withLoginBits is conv with the first byte of the client's login, and of its
// SSLRequest, changed from 0x0a to first. Nothing else in conv changes.
func withLoginBits(t *testing.T, conv []capturedPacket, first byte) []capturedPacket {
	t.Helper()
	out, logins := append([]capturedPacket(nil), conv...), 0
	for i := 1; i < len(out) && !out[i].fromServer; i++ {
		if out[i].bytes[4] != mysql.HandshakeV10 {
			t.Fatalf("the capture's login begins with 0x%02x; this test is about 0x0a", out[i].bytes[4])
		}
		out[i].bytes = bytes.Clone(out[i].bytes)
		out[i].bytes[4] = first
		logins++
	}
	if logins == 0 {
		t.Fatal("the capture holds no login")
	}
	return out
}

// MariaDB's Java connector, told not to allow LOAD DATA LOCAL and given a
// database, opens its login with 0x0a, which is also what a server greeting
// opens with (as do the default logins of Rust's sqlx, Rails' trilogy, Elixir's
// MyXQL and MariaDB's Node.js and R2DBC connectors). Such a connection is
// recorded, and replayed as the server sent it, as one whose login differs from
// it in the LOCAL_FILES bit alone: before, the server's answer to the login was
// read as a second login, and nothing of the connection was recorded.
func TestAConnectionWhoseLoginBeginsLikeAGreetingIsRecordedAndReplayed(t *testing.T) {
	const (
		localFiles = 0x80
		// What each capture holds, by its packets' types.
		queries = " > COM_QUERY set sql_mode=CONCAT(@@sql_mode,',STRICT_ < OK\n" +
			" > COM_QUERY SELECT id, name FROM t WHERE id = 1 < TextResultSet\n" +
			" > COM_QUERY SELECT name FROM t ORDER BY id LIMIT 2 < TextResultSet\n"
		mysqlLogin   = " > HandshakeResponse41 > AuthSwitchResponse < HandshakeV10 < AuthSwitchRequest < AuthMoreData < OK\n"
		mariadbLogin = " > HandshakeResponse41 < HandshakeV10 < OK\n"
	)
	for _, tc := range []struct {
		capture string
		via     route
		want    string
	}{
		{"mysql-8.4-connector-j-no-local-infile", noTLS, mysqlLogin},
		{"mysql-8.4-connector-j-no-local-infile-tls", proxyTLS, " > SSLRequest" + mysqlLogin},
		{"mysql-8.4-connector-j-no-local-infile-tls", observedTLS, " > SSLRequest" + mysqlLogin},
		{"mariadb-11.8-connector-j-no-local-infile", noTLS, mariadbLogin},
		{"mariadb-11.8-connector-j-no-local-infile-tls", proxyTLS, " > SSLRequest" + mariadbLogin},
		{"mariadb-11.8-connector-j-no-local-infile-tls", observedTLS, " > SSLRequest" + mariadbLogin},
	} {
		t.Run(tc.capture+", "+string(tc.via), func(t *testing.T) {
			whole := readCapture(t, "testdata/"+tc.capture+".txt")
			// The connection up to its user change, which is below.
			upTo := len(whole)
			for i, p := range whole {
				if !p.fromServer && p.bytes[3] == 0 && p.bytes[4] == mysql.COM_CHANGE_USER {
					upTo = i
					break
				}
			}
			if upTo == len(whole) {
				t.Fatal("the capture holds no COM_CHANGE_USER")
			}
			for _, first := range []byte{mysql.HandshakeV10, mysql.HandshakeV10 | localFiles} {
				conv := withLoginBits(t, whole[:upTo], first)
				recorded := recordOver(t, conv, tc.via)
				if got := exchanges(recorded); got != tc.want+queries {
					t.Errorf("a login that begins with 0x%02x: recorded\n%swant\n%s", first, got, tc.want+queries)
					continue
				}
				requireReplayedAsSent(t, conv, recorded)
			}

			// A user change logs in again on the connection, with no
			// capability flags. What is recorded of it and after it does
			// not depend on how the connection's first login began.
			got := exchanges(recordOver(t, whole, tc.via))
			control := exchanges(recordOver(t, withLoginBits(t, whole, mysql.HandshakeV10|localFiles), tc.via))
			if got != control || !strings.HasPrefix(got, tc.want+queries) {
				t.Errorf("with a user change, a login that begins with 0x0a: recorded\n%sone that begins with 0x8a\n%s", got, control)
			}
		})
	}
}
