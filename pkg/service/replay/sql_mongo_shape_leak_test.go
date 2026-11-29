package replay

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type sqlProbeDiskSrc struct{ orig *models.Mock }

func (s sqlProbeDiskSrc) LoadPayload(context.Context, models.PayloadAt) (*models.Mock, error) {
	c := *s.orig
	return &c, nil
}
func (sqlProbeDiskSrc) SetPayloadMutator(models.PayloadMutator) {}
func (sqlProbeDiskSrc) PayloadMutator() models.PayloadMutator   { return nil }

// End-to-end unmade-row probe (both in-memory and on-disk payloads, console
// OUTGOING CALL DIFFS table and zap JSON WARN log) verifying that SQL-kind
// operations carrying bare-word values (Postgres SET, libpq/ODBC connection
// strings, DSN URLs, DDL/DCL passwords, VALUES tuples, non-SQL operations)
// leak zero credential markers.
func TestUnmadeSQLBareWordValuesLeakNoCredentialMarkers(t *testing.T) {
	type probeCase struct {
		name    string
		kind    models.Kind
		op      string
		secrets []string
		isMySQL bool
	}
	cases := []probeCase{
		{"pg-set-bare", models.PostgresV2, "SET app.api_key = sk_live_APIKEYSECRET", []string{"sk_live_APIKEYSECRET"}, false},
		{"pg-set-lower", models.PostgresV2, "SET LOCAL app.token TO resettokenlowerq", []string{"resettokenlowerq"}, false},
		{"pg-set-camel", models.PostgresV3, "SET SESSION app.link = MagicLinkTokenAbc", []string{"MagicLinkTokenAbc"}, false},
		{"pg-libpq-conn", models.PostgresV2, "host=db.internal user=alice password=PA55W0RDA dbname=prod", []string{"alice", "PA55W0RDA", "db.internal", "prod"}, false},
		{"pg-odbc-conn", models.PostgresV2, "Server=db.internal;Uid=bobuser;Pwd=HUNTER2X;", []string{"bobuser", "HUNTER2X", "db.internal"}, false},
		{"pg-dsn-url", models.PostgresV2, "postgres://alice:PA55W0RDA@db:5432/prod?token=TOKQUERYA", []string{"alice", "PA55W0RDA", "TOKQUERYA"}, false},
		{"pg-alter-pw-bare", models.PostgresV3, "ALTER USER bob WITH PASSWORD PGV3SECRET", []string{"bob", "PGV3SECRET"}, false},
		{"pg-values-bare", models.PostgresV2, "INSERT INTO sessions VALUES (PGSQSECRET, 4111111111111111)", []string{"PGSQSECRET", "4111111111111111"}, false},
		{"pg-non-sql-auth", models.Postgres, "AUTH default REDISAUTHPW", []string{"default", "REDISAUTHPW"}, false},
		{"mysql-set-bare", models.MySQL, "COM_QUERY SET @api_key = MYSQLDQSECRET", []string{"MYSQLDQSECRET"}, true},
		{"mysql-create-user-bare", models.MySQL, "COM_QUERY CREATE USER bob IDENTIFIED BY MYSQLIDENTSECRET", []string{"bob", "MYSQLIDENTSECRET"}, true},
		{"mysql-change-user", models.MySQL, "COM_CHANGE_USER alice MYSQLBSSECRET", []string{"alice", "MYSQLBSSECRET"}, true},
		{"mongo-non-coll-idempotent", models.Mongo, "createUser on admin.MONGOPWSECRET", []string{"MONGOPWSECRET"}, false},
	}

	makeMock := func(c probeCase) *models.Mock {
		m := &models.Mock{
			Version: "api.keploy.io/v1beta1",
			Name:    "mock-" + c.name,
			Kind:    c.kind,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":      "mocks",
					"lifetime":  models.MetadataLifetimePerTest,
					"operation": c.op,
					"destAddr":  "db:5432",
				},
				ReqTimestampMock: attrAt(1040),
				ResTimestampMock: attrAt(1045),
			},
		}
		if c.isMySQL {
			m.Spec.MySQLRequests = []mysql.Request{{}}
		}
		if c.kind == models.Mongo {
			m.Spec.MongoRequests = []models.MongoRequest{{}}
		}
		return m
	}

	for _, onDisk := range []bool{false, true} {
		lookup := map[string]mockDisplayInfo{}
		var missing []models.UnconsumedMock
		for _, c := range cases {
			m := makeMock(c)
			m.DeriveLifetime()
			if onDisk {
				m.LeavePayloadOnDisk(sqlProbeDiskSrc{orig: makeMock(c)}, models.PayloadAt{Name: m.Name})
			}
			addMockDisplayInfo(lookup, []*models.Mock{m})
			info := lookup[m.Name]
			info.testDriven = true
			lookup[m.Name] = info
			missing = append(missing, models.UnconsumedMock{Name: m.Name, Kind: string(m.Kind)})
		}

		rows := buildUnmadeOutgoingCallRows("ts-sql", "tc-sql", missing, lookup)
		if len(rows) != len(cases) {
			t.Fatalf("onDisk=%v: got %d rows, want %d", onDisk, len(rows), len(cases))
		}

		var table bytes.Buffer
		NewTestFailureStore().PrintOutgoingDiffTable(&table, rows)
		core, logs := observer.New(zapcore.DebugLevel)
		zap.New(core).Warn("unmade", zap.Strings("unmade_calls", unmadeCallDescriptions(rows)))
		enc := zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig())
		var warnLine string
		for _, e := range logs.All() {
			buf, err := enc.EncodeEntry(e.Entry, e.Context)
			if err != nil {
				t.Fatal(err)
			}
			warnLine += buf.String()
		}

		for _, c := range cases {
			for _, sec := range c.secrets {
				if strings.Contains(table.String(), sec) {
					t.Errorf("LEAK console table onDisk=%v %s: %q in:\n%s", onDisk, c.name, sec, table.String())
				}
				if strings.Contains(warnLine, sec) {
					t.Errorf("LEAK warn log onDisk=%v %s: %q in %s", onDisk, c.name, sec, warnLine)
				}
			}
		}
	}
}
