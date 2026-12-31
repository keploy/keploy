package replayer

import (
	"bytes"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.uber.org/zap"
	yamlLib "gopkg.in/yaml.v3"
)

// libmysqlclient, from 8.0.23 on, announces query attributes to every server,
// and sends them only to one that announced them. An application on it is
// recorded and then replayed, from the recording written to its mocks.yaml
// and read back: every packet replay sends is the one the server sent. Its
// queries to MySQL 5.7 and MariaDB were read as beginning with their count,
// and none was recorded.
func TestALibmysqlclientConnectionIsRecordedAndReplayedAsTheServerSentIt(t *testing.T) {
	for file, server := range map[string]uint32{
		"testdata/libmysqlclient-mysql-5.7.txt":    0x81fff7ff,
		"testdata/libmysqlclient-mariadb-11.8.txt": 0x81fff7fe,
		"testdata/libmysqlclient-mysql-8.4.txt":    0x9ffff7ff,
	} {
		conv := readCapture(t, file)
		var buf bytes.Buffer
		enc := yamlLib.NewEncoder(&buf)
		for _, m := range recordCapture(t, conv) {
			doc, err := mockdb.EncodeMock(m, zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			if err := enc.Encode(doc); err != nil {
				t.Fatal(err)
			}
		}
		if err := enc.Close(); err != nil {
			t.Fatal(err)
		}
		replayRecording(t, file, buf.Bytes(), conv, server)
	}
}

// What keploy the released version's recorder wrote of the same connection to MySQL 8.4,
// where both sides announce query attributes, replays as it did.
func TestAnOlderKeploysRecordingOfALibmysqlclientConnectionIsReplayed(t *testing.T) {
	recording, err := os.ReadFile("testdata/libmysqlclient-mysql-8.4-recorded-by-3.13.23.yaml")
	if err != nil {
		t.Fatal(err)
	}
	replayRecording(t, "recorded by 3.13.23", recording, readCapture(t, "testdata/libmysqlclient-mysql-8.4.txt"), 0x9ffff7ff)
}

// replayRecording replays recording, a mocks.yaml, to the client of conv, with
// the default and with strict matching. The recorded greeting must announce
// server, and each packet replay sends must be the server's in conv.
func replayRecording(t *testing.T, name string, recording []byte, conv []capturedPacket, server uint32) {
	t.Helper()
	for _, strict := range []bool{false, true} {
		t.Run(strings.TrimPrefix(name, "testdata/")+map[bool]string{false: "", true: ", strict"}[strict], func(t *testing.T) {
			var docs []*yaml.NetworkTrafficDoc
			for dec := yamlLib.NewDecoder(bytes.NewReader(recording)); ; {
				doc := &yaml.NetworkTrafficDoc{}
				if err := dec.Decode(doc); err == io.EOF {
					break
				} else if err != nil {
					t.Fatal(err)
				}
				docs = append(docs, doc)
			}
			mocks, err := mockdb.DecodeMocks(docs, zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			db, queries := &fakeMockDb{}, []string{}
			for _, m := range mocks {
				for _, r := range m.Spec.MySQLResponses {
					if hs, ok := r.Message.(*mysql.HandshakeV10Packet); ok && hs.CapabilityFlags != server {
						t.Errorf("the recorded greeting announces %08x, the server's %08x", hs.CapabilityFlags, server)
					}
				}
				for _, r := range m.Spec.MySQLRequests {
					if q, ok := r.Message.(*mysql.QueryPacket); ok {
						queries = append(queries, q.Query)
					}
				}
				m.DeriveLifetime()
				if m.TestModeInfo.Lifetime == models.LifetimePerTest {
					db.perTest = append(db.perTest, m)
				} else {
					db.session = append(db.session, m)
				}
			}
			if want := []string{"set autocommit=0", "SELECT 41 + 1"}; !slices.Equal(queries, want) {
				t.Fatalf("recorded the queries %q, want %q", queries, want)
			}
			client, done := replayWith(t, db, models.OutgoingOptions{MockNoiseStrict: strict})
			for i, p := range conv {
				if !p.fromServer {
					client.send(p.bytes[3], p.bytes[4:])
				} else if got := client.readWholePacket(); !bytes.Equal(got, p.bytes) {
					t.Fatalf("packet %d: replay sent\n% x\nthe server sent\n% x", i, got, p.bytes)
				}
			}
			_ = client.c.Close()
			if err := <-done; err != nil && strings.Contains(err.Error(), "no mysql mocks matched") {
				t.Fatalf("Replay missed: %v", err)
			}
		})
	}
}
