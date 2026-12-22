package learn

import (
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// DNS wire metadata (rcode, qclass, qtype, answers), PostgresV3 wire metadata
// (session.protocolVersion, rowDescription[].typeOid, paramOids, bindFormats,
// resultFormats, volatilePositions, sqlAstHash, postgresV3.type), and
// models.MockSpec Go struct field names ("query", "postgresV3", "response")
// must not appear in RawOf's searchable payload text, so unserved startup or
// protocol mocks never falsely claim a drifted dynamic value came from them.
// Real application values and user-data map keys must remain searchable.
func TestRawOfExcludesProtocolWireMetadataAndStructKeys(t *testing.T) {
	t.Run("DNS wire metadata is excluded", func(t *testing.T) {
		m := &models.Mock{
			Name: "mock-dns-0",
			Kind: models.DNS,
			Spec: models.MockSpec{
				DNSReq:  &models.DNSReq{Name: "postgres.", Qtype: 1, Qclass: 1},
				DNSResp: &models.DNSResp{Rcode: 0, Answers: []string{"postgres. 60 IN A 172.18.0.2"}},
			},
		}
		r := RawOf(m, false)
		for _, tok := range []string{"0", "1", "60", "172", "postgres", "rcode", "qclass", "dnsResp"} {
			if ContainsToken(r.Text(), tok) {
				t.Errorf("DNS mock RawOf text %q contains wire token %q", r.Text(), tok)
			}
		}
	})

	t.Run("PostgresV3 session and query wire metadata and struct keys are excluded while real data stays", func(t *testing.T) {
		sess := &models.Mock{
			Name: "mock-pg-sess",
			Kind: models.PostgresV3,
			Spec: models.MockSpec{
				PostgresV3: &models.PostgresV3Spec{
					Type: models.PostgresV3TypeSession,
					Session: &models.PostgresV3SessionSpec{
						ProtocolVersion:  "3.0",
						SSLResponse:      "N",
						ObservedAuthMode: "scram-sha-256",
						ServerVersion:    "16.4",
						ParameterStatus:  map[string]string{"TimeZone": "UTC", "custom_param": "app-val"},
						BackendProcessID: 4242,
						BackendSecretKey: 98765,
					},
				},
			},
		}
		rs := RawOf(sess, false)
		for _, bad := range []string{"3", "0", "protocolVersion", "session", "postgresV3", "scram-sha-256"} {
			if ContainsToken(rs.Text(), bad) {
				t.Errorf("PostgresV3 session RawOf text %q contains wire/struct token %q", rs.Text(), bad)
			}
		}
		for _, good := range []string{"16.4", "UTC", "custom_param", "app-val", "4242", "98765"} {
			if !strings.Contains(rs.Text(), good) {
				t.Errorf("PostgresV3 session RawOf text %q missing real value %q", rs.Text(), good)
			}
		}

		qry := &models.Mock{
			Name: "mock-pg-query",
			Kind: models.PostgresV3,
			Spec: models.MockSpec{
				PostgresV3: &models.PostgresV3Spec{
					Type: models.PostgresV3TypeQuery,
					Query: &models.PostgresV3QuerySpec{
						Class:             "write",
						Lifetime:          "per-test",
						SQLAstHash:        "deadbeef1234",
						SQLNormalized:     "INSERT INTO audit_event (msg, latency_ms) VALUES ($1, $2) RETURNING id",
						ParamOIDs:         []uint32{25, 23},
						VolatilePositions: []int{1},
						PrecedingTxState:  "I",
						BindValues:        models.PostgresV3Cells{models.NewValueCell("hello-audit"), models.NewValueCell(int64(77))},
						BindFormats:       []int{0, 1},
						ResultFormats:     []int{0},
						Response: &models.PostgresV3Response{
							RowDescription: []models.PostgresV3ColumnDescriptor{
								{Name: "id", TableOID: 16384, ColAttrNum: 1, TypeOID: 23, TypeSize: 4, TypeMod: -1, Format: 0},
							},
							Rows:            []models.PostgresV3Cells{{models.NewValueCell("row-9001")}},
							CommandComplete: "INSERT 0 1",
						},
					},
				},
			},
		}
		rq := RawOf(qry, false)
		for _, bad := range []string{"23", "25", "16384", "query", "postgresV3", "rowDescription", "typeOid", "deadbeef1234", "per-test"} {
			if ContainsToken(rq.Text(), bad) {
				t.Errorf("PostgresV3 query RawOf text %q contains wire/struct token %q", rq.Text(), bad)
			}
		}
		for _, good := range []string{"hello-audit", "77", "row-9001"} {
			if !strings.Contains(rq.Text(), good) {
				t.Errorf("PostgresV3 query RawOf text %q missing real data %q", rq.Text(), good)
			}
		}
	})

	t.Run("unserved startup DNS and PG mocks do not block learning latency or query substring", func(t *testing.T) {
		at := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
		raw := []Raw{
			RawOf(&models.Mock{
				Name: "mock-0",
				Kind: models.DNS,
				Spec: models.MockSpec{
					ReqTimestampMock: at.Add(-2 * time.Second),
					ResTimestampMock: at.Add(-2*time.Second + time.Millisecond),
					DNSReq:           &models.DNSReq{Name: "postgres.", Qtype: 1, Qclass: 1},
					DNSResp:          &models.DNSResp{Rcode: 0, Answers: []string{"postgres. 60 IN A 172.18.0.2"}},
				},
			}, false),
			RawOf(&models.Mock{
				Name: "mock-4",
				Kind: models.PostgresV3,
				Spec: models.MockSpec{
					ReqTimestampMock: at.Add(-time.Second),
					ResTimestampMock: at.Add(-time.Second + time.Millisecond),
					PostgresV3: &models.PostgresV3Spec{
						Type: models.PostgresV3TypeQuery,
						Query: &models.PostgresV3QuerySpec{
							SQLNormalized: "SELECT name FROM users",
							Response: &models.PostgresV3Response{
								RowDescription: []models.PostgresV3ColumnDescriptor{{Name: "name", TypeOID: 23}},
								Rows:           []models.PostgresV3Cells{{models.NewValueCell("alice")}},
							},
						},
					},
				},
			}, false),
		}
		for _, tc := range []struct{ path, rec, live string }{
			{"bind.$1", "0", "4"},
			{"bind.$2", "23", "19"},
			{"bind.$3", "search-query-1", "search-query-2"},
		} {
			got := ClassifyFollowing(NewDriftCache(), []string{tc.path},
				Shape{Leaves: map[string]Leaf{tc.path: {Path: tc.path, Type: String, Value: tc.live}}},
				Shape{Leaves: map[string]Leaf{tc.path: {Path: tc.path, Type: String, Value: tc.rec}}},
				at, nil, raw, nil, nil, nil)
			if len(got) != 1 || got[0].Kind != KindNoise {
				t.Errorf("%s (%q -> %q): got %+v, want KindNoise", tc.path, tc.rec, tc.live, got)
			}
		}
	})
}
