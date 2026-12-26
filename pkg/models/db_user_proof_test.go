package models

import (
	"encoding/base64"
	"fmt"
	"math/big"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

func pgReadMock(name, user, db, sql string, binds, lits PostgresV3Cells, rows []PostgresV3Cells, ts time.Time, txState, class string) *Mock {
	return &Mock{
		Name: name,
		Kind: PostgresV3,
		Spec: MockSpec{
			Metadata:         map[string]string{"user": user, "database": db},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(2 * time.Millisecond),
			PostgresV3: &PostgresV3Spec{
				Type: PostgresV3TypeQuery,
				Query: &PostgresV3QuerySpec{
					Class:            class,
					SQLNormalized:    sql,
					PrecedingTxState: txState,
					BindValues:       binds,
					Literals:         lits,
					Response: &PostgresV3Response{
						Rows:            rows,
						CommandComplete: fmt.Sprintf("SELECT %d", len(rows)),
					},
				},
			},
		},
	}
}

func pgWriteMock(name, user, db, sql, tag string, ts time.Time, resp *PostgresV3Response) *Mock {
	if resp == nil {
		resp = &PostgresV3Response{CommandComplete: tag}
	}
	return &Mock{
		Name: name,
		Kind: PostgresV3,
		Spec: MockSpec{
			Metadata:         map[string]string{"user": user, "database": db},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(5 * time.Millisecond),
			PostgresV3: &PostgresV3Spec{
				Type: PostgresV3TypeQuery,
				Query: &PostgresV3QuerySpec{
					SQLNormalized: sql,
					Response:      resp,
				},
			},
		},
	}
}

func pgRow(vals ...any) PostgresV3Cells {
	out := make(PostgresV3Cells, len(vals))
	for i, v := range vals {
		out[i] = NewValueCell(v)
	}
	return out
}

func pgQ(db, sql string, binds, lits PostgresV3Cells) DBUserProofQuestion {
	return DBUserProofQuestion{
		Kind:      PostgresV3,
		Database:  db,
		Statement: sql,
		Params:    FormatPGProofParams(binds, lits),
	}
}

func TestDBUserViewProof_PG_PerQuestionAndAlternation(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	sqlOrders := "SELECT id FROM orders WHERE status = $1"
	bindsOpen := PostgresV3Cells{NewValueCell("open")}
	bindsClosed := PostgresV3Cells{NewValueCell("closed")}
	qOpen := pgQ("app", sqlOrders, bindsOpen, nil)
	qClosed := pgQ("app", sqlOrders, bindsClosed, nil)
	qCountries := pgQ("app", "SELECT code FROM countries", nil, nil)

	t.Run("alternating_ABAB_proves_only_that_exact_question", func(t *testing.T) {
		p := BuildDBUserViewProof(PostgresV3, []*Mock{
			pgReadMock("r1", "tenant_a", "app", sqlOrders, bindsOpen, nil, []PostgresV3Cells{pgRow(int64(1))}, t0.Add(1*time.Second), "idle", "APP"),
			pgReadMock("r2", "tenant_b", "app", sqlOrders, bindsOpen, nil, []PostgresV3Cells{pgRow(int64(2))}, t0.Add(2*time.Second), "idle", "APP"),
			pgReadMock("r3", "tenant_a", "app", sqlOrders, bindsOpen, nil, []PostgresV3Cells{pgRow(int64(1))}, t0.Add(3*time.Second), "", "APP"),
			pgReadMock("r4", "tenant_b", "app", sqlOrders, bindsOpen, nil, []PostgresV3Cells{pgRow(int64(2))}, t0.Add(4*time.Second), "idle", "APP"),
		})
		if p.Incomplete() {
			t.Fatal("unexpected incomplete proof")
		}
		if !p.UsersSeeDifferentDataOn(qOpen, "tenant_a", "tenant_b") {
			t.Fatal("expected A,B,A,B proof to be true")
		}
		if !p.UsersSeeDifferentDataOn(qOpen, "tenant_b", "tenant_a") {
			t.Fatal("expected UsersSeeDifferentDataOn to be symmetric")
		}
		if p.UsersSeeDifferentDataOn(qClosed, "tenant_a", "tenant_b") {
			t.Fatal("proof must not leak to different bind params")
		}
		if p.UsersSeeDifferentDataOn(qCountries, "tenant_a", "tenant_b") {
			t.Fatal("proof must not leak to another table/question")
		}
		if p.UsersSeeDifferentDataOn(pgQ("otherdb", sqlOrders, bindsOpen, nil), "tenant_a", "tenant_b") {
			t.Fatal("proof must not leak to another database")
		}
		if p.UsersSeeDifferentDataOn(qOpen, "tenant_a", "tenant_c") {
			t.Fatal("proof must not leak to unseen user")
		}
		if p.UsersSeeDifferentDataOn(qOpen, "tenant_a", "tenant_a") || p.UsersSeeDifferentDataOn(qOpen, "", "tenant_b") {
			t.Fatal("same or empty user must be false")
		}
		var nilP *DBUserViewProof
		if nilP.UsersSeeDifferentDataOn(qOpen, "tenant_a", "tenant_b") {
			t.Fatal("nil proof must return false")
		}
	})

	t.Run("non_alternating_or_short_sequences_are_false", func(t *testing.T) {
		rA := func(n string, s int, v int64) *Mock {
			return pgReadMock(n, "tenant_a", "app", sqlOrders, bindsOpen, nil, []PostgresV3Cells{pgRow(v)}, t0.Add(time.Duration(s)*time.Second), "idle", "APP")
		}
		rB := func(n string, s int, v int64) *Mock {
			return pgReadMock(n, "tenant_b", "app", sqlOrders, bindsOpen, nil, []PostgresV3Cells{pgRow(v)}, t0.Add(time.Duration(s)*time.Second), "idle", "APP")
		}
		cases := []struct {
			name  string
			mocks []*Mock
			want  bool
		}{
			{"two_reads_AB", []*Mock{rA("1", 1, 1), rB("2", 2, 2)}, false},
			{"three_reads_ABA", []*Mock{rA("1", 1, 1), rB("2", 2, 2), rA("3", 3, 1)}, false},
			{"grouped_AABB", []*Mock{rA("1", 1, 1), rA("2", 2, 1), rB("3", 3, 2), rB("4", 4, 2)}, false},
			{"BABA_order", []*Mock{rB("1", 1, 2), rA("2", 2, 1), rB("3", 3, 2), rA("4", 4, 1)}, true},
			{"answer_flip_mid_span", []*Mock{rA("1", 1, 1), rB("2", 2, 2), rA("3", 3, 2), rB("4", 4, 2)}, false},
			{"post_span_replica_catchup_without_write", []*Mock{rA("1", 1, 1), rB("2", 2, 2), rA("3", 3, 1), rB("4", 4, 2), rA("5", 50, 2)}, false},
			{"post_span_change_after_recorded_write", []*Mock{
				rA("1", 1, 1), rB("2", 2, 2), rA("3", 3, 1), rB("4", 4, 2),
				pgWriteMock("w1", "tenant_a", "app", "UPDATE orders SET status = $1", "UPDATE 1", t0.Add(10*time.Second), nil),
				rA("5", 50, 2),
			}, true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				p := BuildDBUserViewProof(PostgresV3, tc.mocks)
				if got := p.UsersSeeDifferentDataOn(qOpen, "tenant_a", "tenant_b"); got != tc.want {
					t.Fatalf("got %v, want %v", got, tc.want)
				}
			})
		}
	})
}

// TestDBUserViewProof_FinalReviewWalks covers every false-positive run and
// blocker from FINAL-REVIEW-DB-USER-PROOF-318f798f07-1226.md plus INBOX 12:48 (1).
func TestDBUserViewProof_FinalReviewWalks(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	t.Run("walk1_replica_lag_30s_lead_window", func(t *testing.T) {
		sql := "SELECT id FROM orders WHERE id = $1"
		b := PostgresV3Cells{NewValueCell(int64(7))}
		q := pgQ("app", sql, b, nil)
		// Write ends at t0+5ms; A,B,A,B at +10ms..+40ms -> inside 30s lead -> false.
		pBlocked := BuildDBUserViewProof(PostgresV3, []*Mock{
			pgWriteMock("w0", "app_rw", "app", "INSERT INTO orders VALUES ($1)", "INSERT 0 1", t0, nil),
			pgReadMock("r1", "app_ro", "app", sql, b, nil, nil, t0.Add(10*time.Millisecond), "idle", "APP"),
			pgReadMock("r2", "app_rw", "app", sql, b, nil, []PostgresV3Cells{pgRow(int64(7))}, t0.Add(20*time.Millisecond), "idle", "APP"),
			pgReadMock("r3", "app_ro", "app", sql, b, nil, nil, t0.Add(30*time.Millisecond), "idle", "APP"),
			pgReadMock("r4", "app_rw", "app", sql, b, nil, []PostgresV3Cells{pgRow(int64(7))}, t0.Add(40*time.Millisecond), "idle", "APP"),
		})
		if pBlocked.UsersSeeDifferentDataOn(q, "app_ro", "app_rw") {
			t.Fatal("write within 30s before first read must block proof")
		}
		// Write ends at first.ReqTS - 29s -> still blocked.
		p29 := BuildDBUserViewProof(PostgresV3, []*Mock{
			pgWriteMock("w0", "app_rw", "app", "INSERT INTO orders VALUES ($1)", "INSERT 0 1", t0, nil),
			pgReadMock("r1", "app_ro", "app", sql, b, nil, nil, t0.Add(29*time.Second), "idle", "APP"),
			pgReadMock("r2", "app_rw", "app", sql, b, nil, []PostgresV3Cells{pgRow(int64(7))}, t0.Add(30*time.Second), "idle", "APP"),
			pgReadMock("r3", "app_ro", "app", sql, b, nil, nil, t0.Add(31*time.Second), "idle", "APP"),
			pgReadMock("r4", "app_rw", "app", sql, b, nil, []PostgresV3Cells{pgRow(int64(7))}, t0.Add(32*time.Second), "idle", "APP"),
		})
		if p29.UsersSeeDifferentDataOn(q, "app_ro", "app_rw") {
			t.Fatal("write 29s before first read must block proof")
		}
		// Write ends at first.ReqTS - 31s -> outside 30s lead -> allowed.
		p31 := BuildDBUserViewProof(PostgresV3, []*Mock{
			pgWriteMock("w0", "app_rw", "app", "INSERT INTO orders VALUES ($1)", "INSERT 0 1", t0, nil),
			pgReadMock("r1", "app_ro", "app", sql, b, nil, nil, t0.Add(32*time.Second), "idle", "APP"),
			pgReadMock("r2", "app_rw", "app", sql, b, nil, []PostgresV3Cells{pgRow(int64(7))}, t0.Add(33*time.Second), "idle", "APP"),
			pgReadMock("r3", "app_ro", "app", sql, b, nil, nil, t0.Add(34*time.Second), "idle", "APP"),
			pgReadMock("r4", "app_rw", "app", sql, b, nil, []PostgresV3Cells{pgRow(int64(7))}, t0.Add(35*time.Second), "idle", "APP"),
		})
		if !p31.UsersSeeDifferentDataOn(q, "app_ro", "app_rw") {
			t.Fatal("write >30s before first read should allow alternating proof")
		}
	})

	t.Run("walk2_walk3_unrecorded_write_or_dropped_duplicate", func(t *testing.T) {
		sql := "SELECT count(*) FROM orders"
		p := BuildDBUserViewProof(PostgresV3, []*Mock{
			pgReadMock("r1", "app_ro", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(41))}, t0, "idle", "APP"),
			pgReadMock("r2", "app_rw", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(42))}, t0.Add(3*time.Second), "idle", "APP"),
		})
		if p.UsersSeeDifferentDataOn(pgQ("app", sql, nil, nil), "app_ro", "app_rw") {
			t.Fatal("single read each with missing write must not prove")
		}
	})

	t.Run("walk4_walk5_walk6_walk7_walk13_server_write_barriers_same_db", func(t *testing.T) {
		sql := "SELECT count(*) FROM active_orders"
		q := pgQ("app", sql, nil, nil)
		barriers := []struct {
			name string
			m    *Mock
		}{
			{"trigger_other_table_insert", pgWriteMock("w", "app_rw", "app", "INSERT INTO order_items VALUES ($1)", "INSERT 0 1", t0.Add(2500*time.Millisecond), nil)},
			{"view_base_table_insert", pgWriteMock("w", "app_rw", "app", "INSERT INTO orders VALUES ($1)", "INSERT 0 1", t0.Add(2500*time.Millisecond), nil)},
			{"stored_proc_call", pgWriteMock("w", "app_rw", "app", "CALL sync_everything()", "CALL", t0.Add(2500*time.Millisecond), nil)},
			{"with_insert_returning_select_tag", pgWriteMock("w", "app_rw", "app", "WITH x AS (INSERT INTO orders VALUES ($1) RETURNING id) SELECT * FROM x", "SELECT 1", t0.Add(2500*time.Millisecond), nil)},
			{"commit_tag", pgWriteMock("w", "app_rw", "app", "COMMIT", "COMMIT", t0.Add(2500*time.Millisecond), nil)},
			{"unknown_tag", pgWriteMock("w", "app_rw", "app", "DO $$ BEGIN END $$", "CUSTOMTAG", t0.Add(2500*time.Millisecond), nil)},
			{"empty_tag", pgWriteMock("w", "app_rw", "app", "SOME OP", "", t0.Add(2500*time.Millisecond), nil)},
			{"nil_response", &Mock{Name: "w", Kind: PostgresV3, Spec: MockSpec{Metadata: map[string]string{"database": "app"}, ReqTimestampMock: t0.Add(2500 * time.Millisecond), PostgresV3: &PostgresV3Spec{Query: &PostgresV3QuerySpec{SQLNormalized: "UPDATE orders SET x=1"}}}}},
			{"unknown_db_write", pgWriteMock("w", "app_rw", "", "INSERT INTO orders VALUES ($1)", "INSERT 0 1", t0.Add(2500*time.Millisecond), nil)},
		}
		for _, tc := range barriers {
			t.Run(tc.name, func(t *testing.T) {
				p := BuildDBUserViewProof(PostgresV3, []*Mock{
					pgReadMock("r1", "app_ro", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(5))}, t0.Add(1*time.Second), "idle", "APP"),
					pgReadMock("r2", "app_rw", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(6))}, t0.Add(2*time.Second), "idle", "APP"),
					tc.m,
					pgReadMock("r3", "app_ro", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(5))}, t0.Add(3*time.Second), "idle", "APP"),
					pgReadMock("r4", "app_rw", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(6))}, t0.Add(4*time.Second), "idle", "APP"),
				})
				if p.UsersSeeDifferentDataOn(q, "app_ro", "app_rw") {
					t.Fatalf("barrier %s must block proof", tc.name)
				}
			})
		}
		// Write in a DIFFERENT database must NOT block proof in "app".
		pOtherDB := BuildDBUserViewProof(PostgresV3, []*Mock{
			pgReadMock("r1", "app_ro", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(5))}, t0.Add(1*time.Second), "idle", "APP"),
			pgReadMock("r2", "app_rw", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(6))}, t0.Add(2*time.Second), "idle", "APP"),
			pgWriteMock("w", "app_rw", "analytics", "INSERT INTO events VALUES ($1)", "INSERT 0 1", t0.Add(2500*time.Millisecond), nil),
			pgReadMock("r3", "app_ro", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(5))}, t0.Add(3*time.Second), "idle", "APP"),
			pgReadMock("r4", "app_rw", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(6))}, t0.Add(4*time.Second), "idle", "APP"),
		})
		if !pOtherDB.UsersSeeDifferentDataOn(q, "app_ro", "app_rw") {
			t.Fatal("write in unrelated database must not block proof")
		}
	})

	t.Run("walk8_select_writing_function", func(t *testing.T) {
		sql := "SELECT count(*) FROM orders"
		p := BuildDBUserViewProof(PostgresV3, []*Mock{
			pgReadMock("r1", "app_ro", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(5))}, t0.Add(1*time.Second), "idle", "APP"),
			pgReadMock("fn", "app_rw", "app", "SELECT create_order($1)", PostgresV3Cells{NewValueCell(int64(1))}, nil, []PostgresV3Cells{pgRow(int64(99))}, t0.Add(2*time.Second), "idle", "APP"),
			pgReadMock("r2", "app_rw", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(6))}, t0.Add(3*time.Second), "idle", "APP"),
			pgReadMock("r3", "app_ro", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(6))}, t0.Add(4*time.Second), "idle", "APP"),
			pgReadMock("r4", "app_rw", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(6))}, t0.Add(5*time.Second), "idle", "APP"),
		})
		if p.UsersSeeDifferentDataOn(pgQ("app", sql, nil, nil), "app_ro", "app_rw") {
			t.Fatal("SELECT of writing function changing count must not prove")
		}
	})

	t.Run("walk9_walk10_walk11_walk12_walk15_clock_volatile_catalog_never_prove", func(t *testing.T) {
		nonProof := []struct {
			sql   string
			class string
		}{
			{"SELECT count(*) FROM sessions WHERE expires_at > now()", "APP"},
			{"SELECT count(*) FROM sessions WHERE expires_at > CURRENT_TIMESTAMP", "APP"},
			{"SELECT count(*) FROM sessions WHERE day = CURRENT_DATE", "APP"},
			{"SELECT clock_timestamp()", "APP"},
			{"SELECT random()", "APP"},
			{"SELECT nextval('orders_id_seq')", "APP"},
			{"SELECT current_user", "APP"},
			{"SELECT current_setting('app.mode')", "APP"},
			{"SELECT version()", "APP"},
			{"SELECT pg_try_advisory_xact_lock(1)", "APP"},
			{"SELECT sequence_name FROM information_schema.sequences", "APP"},
			{"SELECT relname FROM pg_catalog.pg_class", "APP"},
			{"SELECT id FROM items", "CATALOG"},
			{"SELECT id FROM items", "MIGRATION"},
			{"SELECT id FROM items", "VALIDATION"},
		}
		for _, tc := range nonProof {
			p := BuildDBUserViewProof(PostgresV3, []*Mock{
				pgReadMock("r1", "app_rw", "app", tc.sql, nil, nil, []PostgresV3Cells{pgRow(int64(8))}, t0.Add(1*time.Second), "idle", tc.class),
				pgReadMock("r2", "app_ro", "app", tc.sql, nil, nil, []PostgresV3Cells{pgRow(int64(0))}, t0.Add(2*time.Second), "idle", tc.class),
				pgReadMock("r3", "app_rw", "app", tc.sql, nil, nil, []PostgresV3Cells{pgRow(int64(8))}, t0.Add(3*time.Second), "idle", tc.class),
				pgReadMock("r4", "app_ro", "app", tc.sql, nil, nil, []PostgresV3Cells{pgRow(int64(0))}, t0.Add(4*time.Second), "idle", tc.class),
			})
			if p.UsersSeeDifferentDataOn(pgQ("app", tc.sql, nil, nil), "app_rw", "app_ro") {
				t.Fatalf("non-proof query (%s / %s) must never prove", tc.sql, tc.class)
			}
		}
		// Walk 9: differing timestamps only -> masked -> false.
		sqlDate := "SELECT updated_at FROM meta WHERE id = 1"
		pDate := BuildDBUserViewProof(PostgresV3, []*Mock{
			pgReadMock("r1", "a", "app", sqlDate, nil, nil, []PostgresV3Cells{pgRow(t0)}, t0.Add(1*time.Second), "idle", "APP"),
			pgReadMock("r2", "b", "app", sqlDate, nil, nil, []PostgresV3Cells{pgRow(t0.Add(5 * time.Minute))}, t0.Add(2*time.Second), "idle", "APP"),
			pgReadMock("r3", "a", "app", sqlDate, nil, nil, []PostgresV3Cells{pgRow(t0.Add(1 * time.Minute))}, t0.Add(3*time.Second), "idle", "APP"),
			pgReadMock("r4", "b", "app", sqlDate, nil, nil, []PostgresV3Cells{pgRow(t0.Add(6 * time.Minute))}, t0.Add(4*time.Second), "idle", "APP"),
		})
		if pDate.UsersSeeDifferentDataOn(pgQ("app", sqlDate, nil, nil), "a", "b") {
			t.Fatal("answers differing only in timestamps must not prove")
		}
	})

	t.Run("walk16_walk17_walk19_walk20_walk24_txstate", func(t *testing.T) {
		sql := "SELECT id FROM items"
		q := pgQ("app", sql, nil, nil)
		// Walk 16: unordered rows [1,2] vs [2,1] -> equal -> false.
		pOrd := BuildDBUserViewProof(PostgresV3, []*Mock{
			pgReadMock("r1", "a", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(1)), pgRow(int64(2))}, t0.Add(1*time.Second), "idle", "APP"),
			pgReadMock("r2", "b", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(2)), pgRow(int64(1))}, t0.Add(2*time.Second), "idle", "APP"),
			pgReadMock("r3", "a", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(1)), pgRow(int64(2))}, t0.Add(3*time.Second), "idle", "APP"),
			pgReadMock("r4", "b", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(2)), pgRow(int64(1))}, t0.Add(4*time.Second), "idle", "APP"),
		})
		if pOrd.UsersSeeDifferentDataOn(q, "a", "b") {
			t.Fatal("row order difference alone must not prove")
		}
		// Walk 17: 42501 permission error vs rows -> never proves.
		errMock := func(n string, s int) *Mock {
			return &Mock{
				Name: n, Kind: PostgresV3,
				Spec: MockSpec{
					Metadata: map[string]string{"user": "app_ro", "database": "app"}, ReqTimestampMock: t0.Add(time.Duration(s) * time.Second),
					PostgresV3: &PostgresV3Spec{Query: &PostgresV3QuerySpec{SQLNormalized: sql, Response: &PostgresV3Response{Error: &PostgresV3Error{Code: "42501", Message: "permission denied"}}}},
				},
			}
		}
		pErr := BuildDBUserViewProof(PostgresV3, []*Mock{
			pgReadMock("r1", "app_rw", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(1))}, t0.Add(1*time.Second), "idle", "APP"),
			errMock("e1", 2),
			pgReadMock("r2", "app_rw", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(1))}, t0.Add(3*time.Second), "idle", "APP"),
			errMock("e2", 4),
		})
		if pErr.UsersSeeDifferentDataOn(q, "app_rw", "app_ro") {
			t.Fatal("permission error answer must never prove")
		}
		// Walk 19: bind $1=7 vs literal 7 -> distinct questions -> false.
		sqlP := "SELECT id FROM items WHERE id = $1"
		b7, l7 := PostgresV3Cells{NewValueCell(int64(7))}, PostgresV3Cells{NewValueCell("7")}
		pLit := BuildDBUserViewProof(PostgresV3, []*Mock{
			pgReadMock("r1", "a", "app", sqlP, b7, nil, []PostgresV3Cells{pgRow(int64(1))}, t0.Add(1*time.Second), "idle", "APP"),
			pgReadMock("r2", "b", "app", sqlP, nil, l7, []PostgresV3Cells{pgRow(int64(2))}, t0.Add(2*time.Second), "idle", "APP"),
			pgReadMock("r3", "a", "app", sqlP, b7, nil, []PostgresV3Cells{pgRow(int64(1))}, t0.Add(3*time.Second), "idle", "APP"),
			pgReadMock("r4", "b", "app", sqlP, nil, l7, []PostgresV3Cells{pgRow(int64(2))}, t0.Add(4*time.Second), "idle", "APP"),
		})
		if pLit.UsersSeeDifferentDataOn(pgQ("app", sqlP, b7, nil), "a", "b") || pLit.UsersSeeDifferentDataOn(pgQ("app", sqlP, nil, l7), "a", "b") {
			t.Fatal("bind vs literal must be distinct questions")
		}
		// Walk 20: numeric & JSON text vs binary formatting -> equal -> false.
		pFmt := BuildDBUserViewProof(PostgresV3, []*Mock{
			pgReadMock("r1", "a", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(42), `{"b":1,"a":2}`)}, t0.Add(1*time.Second), "idle", "APP"),
			pgReadMock("r2", "b", "app", sql, nil, nil, []PostgresV3Cells{pgRow("42", `{"a": 2, "b": 1}`)}, t0.Add(2*time.Second), "idle", "APP"),
			pgReadMock("r3", "a", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(42), `{"b":1,"a":2}`)}, t0.Add(3*time.Second), "idle", "APP"),
			pgReadMock("r4", "b", "app", sql, nil, nil, []PostgresV3Cells{pgRow("42", `{"a": 2, "b": 1}`)}, t0.Add(4*time.Second), "idle", "APP"),
		})
		if pFmt.UsersSeeDifferentDataOn(q, "a", "b") {
			t.Fatal("equivalent text/binary numbers and JSON must not prove")
		}
		// Walk 24: v3.13.23 legacy recording with empty user/database -> false.
		pOld := BuildDBUserViewProof(PostgresV3, []*Mock{
			pgReadMock("r1", "", "", sql, nil, nil, []PostgresV3Cells{pgRow(int64(1))}, t0.Add(1*time.Second), "idle", "APP"),
			pgReadMock("r2", "", "", sql, nil, nil, []PostgresV3Cells{pgRow(int64(2))}, t0.Add(2*time.Second), "idle", "APP"),
		})
		if pOld.UsersSeeDifferentDataOn(q, "a", "b") {
			t.Fatal("legacy recording without user/db must not prove")
		}
		// Recorder's real PrecedingTxState names: "in_tx" and "in_failed_tx" rejected!
		for _, tx := range []string{"in_tx", "in_failed_tx"} {
			pTx := BuildDBUserViewProof(PostgresV3, []*Mock{
				pgReadMock("r1", "a", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(1))}, t0.Add(1*time.Second), tx, "APP"),
				pgReadMock("r2", "b", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(2))}, t0.Add(2*time.Second), tx, "APP"),
				pgReadMock("r3", "a", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(1))}, t0.Add(3*time.Second), tx, "APP"),
				pgReadMock("r4", "b", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(2))}, t0.Add(4*time.Second), tx, "APP"),
			})
			if pTx.UsersSeeDifferentDataOn(q, "a", "b") {
				t.Fatalf("PrecedingTxState=%q must be rejected", tx)
			}
		}
	})
}

func TestDBUserViewProof_MySQL(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	hs := func(connID, user, db string, ts time.Time) *Mock {
		return &Mock{
			Kind: MySQL,
			Spec: MockSpec{
				Metadata:         map[string]string{"connID": connID},
				ReqTimestampMock: ts,
				MySQLRequests:    []mysql.Request{{PacketBundle: mysql.PacketBundle{Message: &mysql.HandshakeResponse41Packet{Username: user, Database: db}}}},
				MySQLResponses:   []mysql.Response{{PacketBundle: mysql.PacketBundle{Message: &mysql.OKPacket{}}}},
			},
		}
	}
	qRead := func(connID, sql string, val any, ts time.Time) *Mock {
		return &Mock{
			Kind: MySQL,
			Spec: MockSpec{
				Metadata:         map[string]string{"connID": connID},
				ReqTimestampMock: ts,
				MySQLRequests:    []mysql.Request{{PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{Query: sql}}}},
				MySQLResponses:   []mysql.Response{{PacketBundle: mysql.PacketBundle{Message: &mysql.TextResultSet{Rows: []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Value: val}}}}}}}},
			},
		}
	}

	t.Run("handshake_after_reads_in_visit_order_still_resolves_and_proves", func(t *testing.T) {
		sql := "SELECT id FROM orders"
		q := DBUserProofQuestion{Kind: MySQL, Database: "shop", Statement: sql}
		// Visit reads BEFORE startup handshakes (mirrors m.filtered before m.startup).
		p := BuildDBUserViewProof(MySQL, []*Mock{
			qRead("c1", sql, []byte("10"), t0.Add(1*time.Second)),
			qRead("c2", sql, []byte("20"), t0.Add(2*time.Second)),
			qRead("c1", sql, []byte("10"), t0.Add(3*time.Second)),
			qRead("c2", sql, []byte("20"), t0.Add(4*time.Second)),
			hs("c1", "tenant_a", "shop", t0),
			hs("c2", "tenant_b", "shop", t0.Add(10*time.Millisecond)),
		})
		if !p.UsersSeeDifferentDataOn(q, "tenant_a", "tenant_b") {
			t.Fatal("MySQL A,B,A,B with startup handshakes visited late must prove")
		}
	})

	t.Run("prepared_stmt_params_and_text_vs_binary_normalization", func(t *testing.T) {
		prep := func(connID string, id uint32, sql string, ts time.Time) *Mock {
			return &Mock{
				Kind: MySQL,
				Spec: MockSpec{
					Metadata:         map[string]string{"connID": connID},
					ReqTimestampMock: ts,
					MySQLRequests:    []mysql.Request{{PacketBundle: mysql.PacketBundle{Message: &mysql.StmtPreparePacket{Query: sql}}}},
					MySQLResponses:   []mysql.Response{{PacketBundle: mysql.PacketBundle{Message: &mysql.StmtPrepareOkPacket{StatementID: id}}}},
				},
			}
		}
		execBin := func(connID string, id uint32, param, val any, ts time.Time) *Mock {
			return &Mock{
				Kind: MySQL,
				Spec: MockSpec{
					Metadata:         map[string]string{"connID": connID},
					ReqTimestampMock: ts,
					MySQLRequests:    []mysql.Request{{PacketBundle: mysql.PacketBundle{Message: &mysql.StmtExecutePacket{StatementID: id, Parameters: []mysql.Parameter{{Value: param}}}}}},
					MySQLResponses:   []mysql.Response{{PacketBundle: mysql.PacketBundle{Message: &mysql.BinaryProtocolResultSet{Rows: []*mysql.BinaryRow{{Values: []mysql.ColumnEntry{{Value: val}}}}}}}},
				},
			}
		}
		sql := "SELECT total FROM orders WHERE id = ?"
		p := BuildDBUserViewProof(MySQL, []*Mock{
			hs("c1", "tenant_a", "shop", t0),
			hs("c2", "tenant_b", "shop", t0),
			prep("c1", 1, sql, t0.Add(10*time.Millisecond)),
			prep("c2", 2, sql, t0.Add(10*time.Millisecond)),
			execBin("c1", 1, int64(7), int64(100), t0.Add(1*time.Second)),
			execBin("c2", 2, int64(7), int64(200), t0.Add(2*time.Second)),
			execBin("c1", 1, int64(7), int64(100), t0.Add(3*time.Second)),
			execBin("c2", 2, int64(7), int64(200), t0.Add(4*time.Second)),
		})
		q7 := DBUserProofQuestion{Kind: MySQL, Database: "shop", Statement: sql, Params: FormatMySQLProofParams([]mysql.Parameter{{Value: int64(7)}})}
		q8 := DBUserProofQuestion{Kind: MySQL, Database: "shop", Statement: sql, Params: FormatMySQLProofParams([]mysql.Parameter{{Value: int64(8)}})}
		if !p.UsersSeeDifferentDataOn(q7, "tenant_a", "tenant_b") {
			t.Fatal("prepared MySQL A,B,A,B must prove exact params")
		}
		if p.UsersSeeDifferentDataOn(q8, "tenant_a", "tenant_b") {
			t.Fatal("different prepared params must return false")
		}

		// Text "1.23457" vs binary float32(1.2345678) -> equal -> false (Walk 20/26).
		sqlF := "SELECT price FROM items"
		pFloat := BuildDBUserViewProof(MySQL, []*Mock{
			hs("c1", "a", "shop", t0), hs("c2", "b", "shop", t0),
			prep("c2", 1, sqlF, t0.Add(10*time.Millisecond)),
			qRead("c1", sqlF, []byte("1.23457"), t0.Add(1*time.Second)),
			{
				Kind: MySQL,
				Spec: MockSpec{
					Metadata: map[string]string{"connID": "c2"}, ReqTimestampMock: t0.Add(2 * time.Second),
					MySQLRequests:  []mysql.Request{{PacketBundle: mysql.PacketBundle{Message: &mysql.StmtExecutePacket{StatementID: 1}}}},
					MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{Message: &mysql.BinaryProtocolResultSet{Rows: []*mysql.BinaryRow{{Values: []mysql.ColumnEntry{{Value: float32(1.2345678)}}}}}}}},
				},
			},
			qRead("c1", sqlF, []byte("1.23457"), t0.Add(3*time.Second)),
			{
				Kind: MySQL,
				Spec: MockSpec{
					Metadata: map[string]string{"connID": "c2"}, ReqTimestampMock: t0.Add(4 * time.Second),
					MySQLRequests:  []mysql.Request{{PacketBundle: mysql.PacketBundle{Message: &mysql.StmtExecutePacket{StatementID: 1}}}},
					MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{Message: &mysql.BinaryProtocolResultSet{Rows: []*mysql.BinaryRow{{Values: []mysql.ColumnEntry{{Value: float32(1.2345678)}}}}}}}},
				},
			},
		})
		if pFloat.UsersSeeDifferentDataOn(DBUserProofQuestion{Kind: MySQL, Database: "shop", Statement: sqlF}, "a", "b") {
			t.Fatal("MySQL text vs binary float32 must normalize equal")
		}
	})

	t.Run("writes_commit_xa_inTx_and_err_packet_block_proof", func(t *testing.T) {
		sql := "SELECT id FROM orders"
		q := DBUserProofQuestion{Kind: MySQL, Database: "shop", Statement: sql}
		okQuery := func(connID, stmt string, aff uint64, flags uint16, ts time.Time) *Mock {
			return &Mock{
				Kind: MySQL,
				Spec: MockSpec{
					Metadata: map[string]string{"connID": connID}, ReqTimestampMock: ts,
					MySQLRequests:  []mysql.Request{{PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{Query: stmt}}}},
					MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{Message: &mysql.OKPacket{AffectedRows: aff, StatusFlags: flags}}}},
				},
			}
		}
		for _, tc := range []struct {
			name string
			mid  *Mock
		}{
			{"affected_rows", okQuery("c1", "UPDATE orders SET x=1", 1, 0, t0.Add(2500*time.Millisecond))},
			{"commit", okQuery("c1", "COMMIT", 0, 0, t0.Add(2500*time.Millisecond))},
			{"xa_commit", okQuery("c1", "XA COMMIT 'x1'", 0, 0, t0.Add(2500*time.Millisecond))},
			{"begin_in_tx", okQuery("c1", "BEGIN", 0, 0x0001, t0.Add(500*time.Millisecond))},
		} {
			p := BuildDBUserViewProof(MySQL, []*Mock{
				hs("c1", "a", "shop", t0), hs("c2", "b", "shop", t0),
				tc.mid,
				qRead("c1", sql, []byte("1"), t0.Add(1*time.Second)),
				qRead("c2", sql, []byte("2"), t0.Add(2*time.Second)),
				qRead("c1", sql, []byte("1"), t0.Add(3*time.Second)),
				qRead("c2", sql, []byte("2"), t0.Add(4*time.Second)),
			})
			if p.UsersSeeDifferentDataOn(q, "a", "b") {
				t.Fatalf("MySQL %s must block proof", tc.name)
			}
		}
		// ERRPacket must never prove.
		errResp := func(ts time.Time) *Mock {
			return &Mock{
				Kind: MySQL,
				Spec: MockSpec{
					Metadata: map[string]string{"connID": "c2"}, ReqTimestampMock: ts,
					MySQLRequests:  []mysql.Request{{PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{Query: sql}}}},
					MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{Message: &mysql.ERRPacket{ErrorCode: 1142}}}},
				},
			}
		}
		pErr := BuildDBUserViewProof(MySQL, []*Mock{
			hs("c1", "a", "shop", t0), hs("c2", "b", "shop", t0),
			qRead("c1", sql, []byte("1"), t0.Add(1*time.Second)), errResp(t0.Add(2 * time.Second)),
			qRead("c1", sql, []byte("1"), t0.Add(3*time.Second)), errResp(t0.Add(4 * time.Second)),
		})
		if pErr.UsersSeeDifferentDataOn(q, "a", "b") {
			t.Fatal("MySQL ERRPacket must never prove")
		}
	})
}

func TestDBUserViewProof_Mongo(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	opMsg := func(doc string) *MongoOpMessage {
		return &MongoOpMessage{Sections: []string{"{ SectionSingle msg: " + doc + " }"}}
	}
	scramPayload := func(user string) string {
		return base64.StdEncoding.EncodeToString([]byte("n,,n=" + user + ",r=nonce123"))
	}
	findMock := func(connID, filter, batch string, cursorID int64, ts time.Time) *Mock {
		req := fmt.Sprintf(`{"find":"orders","filter":%s,"$db":"shop"}`, filter)
		resp := fmt.Sprintf(`{"cursor":{"id":%d,"ns":"shop.orders","firstBatch":%s},"ok":1,"$clusterTime":{"t":%d}}`, cursorID, batch, ts.Unix())
		return &Mock{
			Kind: Mongo,
			Spec: MockSpec{
				Metadata:         map[string]string{"connID": connID},
				ReqTimestampMock: ts,
				MongoRequests:    []MongoRequest{{Message: opMsg(req)}},
				MongoResponses:   []MongoResponse{{Message: opMsg(resp)}},
			},
		}
	}

	t.Run("scram_speculative_pending_promotion_and_MongoProofQuestion", func(t *testing.T) {
		helloA := &Mock{
			Kind: Mongo,
			Spec: MockSpec{
				Metadata: map[string]string{"connID": "c1"}, ReqTimestampMock: t0,
				MongoRequests:  []MongoRequest{{Message: opMsg(fmt.Sprintf(`{"hello":1,"$db":"admin","speculativeAuthenticate":{"saslStart":1,"payload":"%s"}}`, scramPayload("tenant_a")))}},
				MongoResponses: []MongoResponse{{Message: opMsg(`{"ok":1,"speculativeAuthenticate":{"done":false}}`)}},
			},
		}
		// Deliberately omit saslContinue on c1 so pendingUser promotion on first ok:1 read is exercised.
		saslB := &Mock{
			Kind: Mongo,
			Spec: MockSpec{
				Metadata: map[string]string{"connID": "c2"}, ReqTimestampMock: t0,
				MongoRequests:  []MongoRequest{{Message: opMsg(fmt.Sprintf(`{"saslStart":1,"payload":"%s","$db":"admin"}`, scramPayload("tenant_b")))}},
				MongoResponses: []MongoResponse{{Message: opMsg(`{"ok":1,"done":true}`)}},
			},
		}
		r1 := findMock("c1", `{"status":"open"}`, `[{"_id":1,"ts":{"$date":"2026-12-26T10:00:00Z"}}]`, 0, t0.Add(1*time.Second))
		r2 := findMock("c2", `{"status":"open"}`, `[{"_id":2,"ts":{"$date":"2026-12-26T10:01:00Z"}}]`, 0, t0.Add(2*time.Second))
		r3 := findMock("c1", `{"status":"open"}`, `[{"_id":1,"ts":{"$date":"2026-12-26T10:02:00Z"}}]`, 0, t0.Add(3*time.Second))
		r4 := findMock("c2", `{"status":"open"}`, `[{"_id":2,"ts":{"$date":"2026-12-26T10:03:00Z"}}]`, 0, t0.Add(4*time.Second))
		// Visit reads BEFORE startup auth mocks.
		p := BuildDBUserViewProof(Mongo, []*Mock{r1, r2, r3, r4, helloA, saslB})
		q, ok := MongoProofQuestion(r1.Spec.MongoRequests)
		if !ok {
			t.Fatal("MongoProofQuestion failed on valid find")
		}
		if !p.UsersSeeDifferentDataOn(q, "tenant_a", "tenant_b") {
			t.Fatal("Mongo A,B,A,B must prove via MongoProofQuestion")
		}
		// Different filter -> false.
		qOther := DBUserProofQuestion{Kind: Mongo, Database: "shop", Statement: "find", Collection: "orders", Params: []string{`{"status":"closed"}`}}
		if p.UsersSeeDifferentDataOn(qOther, "tenant_a", "tenant_b") {
			t.Fatal("different Mongo filter must return false")
		}
	})

	t.Run("spilled_write_stays_unhydrated_and_blocks_proof", func(t *testing.T) {
		var hydrations atomic.Int32
		w := &Mock{
			Kind: Mongo,
			Spec: MockSpec{
				Metadata: map[string]string{"connID": "c1"}, ReqTimestampMock: t0.Add(2500 * time.Millisecond),
				MongoRequests: []MongoRequest{{Message: opMsg(`{"insert":"orders","documents":[{"_id":9}],"$db":"shop"}`)}},
			},
		}
		w.SetResponseHydrator(func() (*HTTPResp, []MongoResponse, error) {
			hydrations.Add(1)
			return nil, []MongoResponse{{Message: opMsg(`{"ok":1,"n":1}`)}}, nil
		})
		r := func(u string, id int, s int) *Mock {
			m := findMock("", `{"status":"open"}`, fmt.Sprintf(`[{"_id":%d}]`, id), 0, t0.Add(time.Duration(s)*time.Second))
			m.Spec.Metadata["authUser"] = u
			return m
		}
		r1 := r("a", 1, 1)
		p := BuildDBUserViewProof(Mongo, []*Mock{r1, r("b", 2, 2), w, r("a", 1, 3), r("b", 2, 4)})
		q, _ := MongoProofQuestion(r1.Spec.MongoRequests)
		if p.UsersSeeDifferentDataOn(q, "a", "b") {
			t.Fatal("spilled Mongo write must block proof")
		}
		if hydrations.Load() != 0 {
			t.Fatalf("spilled Mongo write must NOT be hydrated, got %d hydrations", hydrations.Load())
		}
	})

	t.Run("partial_unsorted_cursor_and_txn_and_order_only_never_prove", func(t *testing.T) {
		// Unsorted partial batch (cursor.id != 0) must not prove.
		r := func(u string, id int, cid int64, s int) *Mock {
			m := findMock("", `{}`, fmt.Sprintf(`[{"_id":%d}]`, id), cid, t0.Add(time.Duration(s)*time.Second))
			m.Spec.Metadata["authUser"] = u
			return m
		}
		r1 := r("a", 1, 42, 1)
		pPart := BuildDBUserViewProof(Mongo, []*Mock{r1, r("b", 2, 43, 2), r("a", 1, 44, 3), r("b", 2, 45, 4)})
		q, _ := MongoProofQuestion(r1.Spec.MongoRequests)
		if pPart.UsersSeeDifferentDataOn(q, "a", "b") {
			t.Fatal("unsorted partial Mongo cursor (id != 0) must not prove")
		}
		// FirstBatch order difference + receipt/date difference -> equal -> false.
		m1 := findMock("", `{}`, `[{"_id":1,"at":{"$date":"2026-12-26T10:00:00Z"}},{"_id":2}]`, 0, t0.Add(1*time.Second))
		m2 := findMock("", `{}`, `[{"_id":2},{"_id":1,"at":{"$date":"2026-12-26T10:05:00Z"}}]`, 0, t0.Add(2*time.Second))
		m3 := findMock("", `{}`, `[{"_id":1,"at":{"$date":"2026-12-26T10:06:00Z"}},{"_id":2}]`, 0, t0.Add(3*time.Second))
		m4 := findMock("", `{}`, `[{"_id":2},{"_id":1,"at":{"$date":"2026-12-26T10:07:00Z"}}]`, 0, t0.Add(4*time.Second))
		m1.Spec.Metadata["authUser"], m2.Spec.Metadata["authUser"], m3.Spec.Metadata["authUser"], m4.Spec.Metadata["authUser"] = "a", "b", "a", "b"
		if BuildDBUserViewProof(Mongo, []*Mock{m1, m2, m3, m4}).UsersSeeDifferentDataOn(q, "a", "b") {
			t.Fatal("firstBatch order and date differences alone must not prove")
		}
	})

	t.Run("hello_and_auth_without_connID_or_not_ok_do_not_poison_write_window", func(t *testing.T) {
		r := func(u string, id, s int) *Mock {
			m := findMock("", `{"status":"open"}`, fmt.Sprintf(`[{"_id":%d}]`, id), 0, t0.Add(time.Duration(s)*time.Second))
			m.Spec.Metadata["authUser"] = u
			return m
		}
		hbNoCID := &Mock{
			Kind: Mongo,
			Spec: MockSpec{
				ReqTimestampMock: t0.Add(2500 * time.Millisecond),
				MongoRequests:    []MongoRequest{{Message: opMsg(`{"hello":1,"$db":"admin"}`)}},
				MongoResponses:   []MongoResponse{{Message: opMsg(`{"ok":1}`)}},
			},
		}
		hbFail := &Mock{
			Kind: Mongo,
			Spec: MockSpec{
				Metadata:         map[string]string{"connID": "c9"},
				ReqTimestampMock: t0.Add(2600 * time.Millisecond),
				MongoRequests:    []MongoRequest{{Message: opMsg(`{"isMaster":1,"$db":"admin"}`)}},
				MongoResponses:   []MongoResponse{{Message: opMsg(`{"ok":0}`)}},
			},
		}
		authNoCID := &Mock{
			Kind: Mongo,
			Spec: MockSpec{
				ReqTimestampMock: t0.Add(2700 * time.Millisecond),
				MongoRequests:    []MongoRequest{{Message: opMsg(`{"saslStart":1,"payload":"","$db":"admin"}`)}},
				MongoResponses:   []MongoResponse{{Message: opMsg(`{"ok":0}`)}},
			},
		}
		r1 := r("tenant_a", 1, 1)
		p := BuildDBUserViewProof(Mongo, []*Mock{r1, r("tenant_b", 2, 2), hbNoCID, hbFail, authNoCID, r("tenant_a", 1, 3), r("tenant_b", 2, 4)})
		q, _ := MongoProofQuestion(r1.Spec.MongoRequests)
		if !p.UsersSeeDifferentDataOn(q, "tenant_a", "tenant_b") {
			t.Fatal("Mongo hello/isMaster/saslStart without connID or !ok must NOT act as wildcard write barriers")
		}
	})
}

// TestDBUserViewProof_R1BlockerRegressions covers every B1-B5 and Fix-along
// finding from Partner R1 (span poisoning, overlapping intervals, zero-TS,
// Mongo projection/unsorted limit/distinct multiset, SQL LIMIT/SHOW/comments,
// MySQL multi-packet handshake & databaseUnknown, PG int32/Numeric/Raw/bool).
func TestDBUserViewProof_R1BlockerRegressions(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	sqlOrders := "SELECT id FROM orders"
	qOrders := pgQ("app", sqlOrders, nil, nil)

	t.Run("B1_span_poisoned_by_flip_or_equal_contradiction_until_recorded_write", func(t *testing.T) {
		rA := func(s int, v int64) *Mock {
			return pgReadMock("a", "a", "app", sqlOrders, nil, nil, []PostgresV3Cells{pgRow(v)}, t0.Add(time.Duration(s)*time.Second), "idle", "APP")
		}
		rB := func(s int, v int64) *Mock {
			return pgReadMock("b", "b", "app", sqlOrders, nil, nil, []PostgresV3Cells{pgRow(v)}, t0.Add(time.Duration(s)*time.Second), "idle", "APP")
		}
		// Flip A:2 -> A:1 followed by B:2, A:1, B:2 in same write-free span -> false.
		if BuildDBUserViewProof(PostgresV3, []*Mock{rA(1, 2), rA(2, 1), rB(3, 2), rA(4, 1), rB(5, 2)}).UsersSeeDifferentDataOn(qOrders, "a", "b") {
			t.Fatal("B1: answer flip in same write-free span must poison trailing A,B,A,B")
		}
		// Equal contradiction A:1, B:1 followed by A:1, B:2, A:1, B:2 without write -> false.
		if BuildDBUserViewProof(PostgresV3, []*Mock{rA(1, 1), rB(2, 1), rA(3, 1), rB(4, 2), rA(5, 1), rB(6, 2)}).UsersSeeDifferentDataOn(qOrders, "a", "b") {
			t.Fatal("B1: equal-answer contradiction in same write-free span must poison trailing A,B,A,B")
		}
		// Recorded write opens a fresh span >30s later -> true.
		if !BuildDBUserViewProof(PostgresV3, []*Mock{
			rA(1, 1), rB(2, 1),
			pgWriteMock("w", "a", "app", "UPDATE orders SET x=1", "UPDATE 1", t0.Add(5*time.Second), nil),
			rA(40, 1), rB(41, 2), rA(42, 1), rB(43, 2),
		}).UsersSeeDifferentDataOn(qOrders, "a", "b") {
			t.Fatal("B1: recorded write must open a new span >30s later")
		}
	})

	t.Run("B2_overlapping_inflight_reads_and_zero_timestamps_rejected", func(t *testing.T) {
		mk := func(u string, v int64, sMs, eMs int) *Mock {
			m := pgReadMock(u, u, "app", sqlOrders, nil, nil, []PostgresV3Cells{pgRow(v)}, t0.Add(time.Duration(sMs)*time.Millisecond), "idle", "APP")
			m.Spec.ResTimestampMock = t0.Add(time.Duration(eMs) * time.Millisecond)
			return m
		}
		// A1=[0,50]->41, B1=[1,80]->42, A2=[2,5]->41, B2=[70,75]->42 -> overlapping -> false!
		if BuildDBUserViewProof(PostgresV3, []*Mock{mk("a", 41, 0, 50), mk("b", 42, 1, 80), mk("a", 41, 2, 5), mk("b", 42, 70, 75)}).UsersSeeDifferentDataOn(qOrders, "a", "b") {
			t.Fatal("B2: overlapping in-flight reads must NOT satisfy A,B,A,B")
		}
		// Zero timestamps with 0 writes -> false!
		zA := pgReadMock("a", "a", "app", sqlOrders, nil, nil, []PostgresV3Cells{pgRow(int64(1))}, time.Time{}, "idle", "APP")
		zB := pgReadMock("b", "b", "app", sqlOrders, nil, nil, []PostgresV3Cells{pgRow(int64(2))}, time.Time{}, "idle", "APP")
		zA.Spec.ResTimestampMock, zB.Spec.ResTimestampMock = time.Time{}, time.Time{}
		if BuildDBUserViewProof(PostgresV3, []*Mock{zA, zB, zA, zB}).UsersSeeDifferentDataOn(qOrders, "a", "b") {
			t.Fatal("B2: zero-timestamp reads must never prove")
		}
	})

	t.Run("B3_mongo_projection_unsorted_limit_sample_and_distinct_multiset", func(t *testing.T) {
		opMsg := func(doc string) *MongoOpMessage {
			return &MongoOpMessage{Sections: []string{"{ SectionSingle msg: " + doc + " }"}}
		}
		mkM := func(u, req, resp string, s int) *Mock {
			return &Mock{
				Kind: Mongo,
				Spec: MockSpec{
					Metadata: map[string]string{"authUser": u}, ReqTimestampMock: t0.Add(time.Duration(s) * time.Second),
					ResTimestampMock: t0.Add(time.Duration(s)*time.Second + time.Millisecond),
					MongoRequests:    []MongoRequest{{Message: opMsg(req)}},
					MongoResponses:   []MongoResponse{{Message: opMsg(resp)}},
				},
			}
		}
		// Different projection -> distinct questions -> false.
		rA := mkM("a", `{"find":"orders","filter":{},"projection":{"a":1},"$db":"shop"}`, `{"cursor":{"id":0,"firstBatch":[{"a":1}]},"ok":1}`, 1)
		rB := mkM("b", `{"find":"orders","filter":{},"projection":{"b":1},"$db":"shop"}`, `{"cursor":{"id":0,"firstBatch":[{"b":2}]},"ok":1}`, 2)
		rA2 := mkM("a", `{"find":"orders","filter":{},"projection":{"a":1},"$db":"shop"}`, `{"cursor":{"id":0,"firstBatch":[{"a":1}]},"ok":1}`, 3)
		rB2 := mkM("b", `{"find":"orders","filter":{},"projection":{"b":1},"$db":"shop"}`, `{"cursor":{"id":0,"firstBatch":[{"b":2}]},"ok":1}`, 4)
		pProj := BuildDBUserViewProof(Mongo, []*Mock{rA, rB, rA2, rB2})
		qA, _ := MongoProofQuestion(rA.Spec.MongoRequests)
		if pProj.UsersSeeDifferentDataOn(qA, "a", "b") {
			t.Fatal("B3: differing Mongo projections must not share a question hash")
		}
		// Unsorted find with limit:1 (cursor.id==0) -> rejected.
		u1 := mkM("a", `{"find":"orders","filter":{},"limit":1,"$db":"shop"}`, `{"cursor":{"id":0,"firstBatch":[{"_id":1}]},"ok":1}`, 1)
		u2 := mkM("b", `{"find":"orders","filter":{},"limit":1,"$db":"shop"}`, `{"cursor":{"id":0,"firstBatch":[{"_id":2}]},"ok":1}`, 2)
		u3 := mkM("a", `{"find":"orders","filter":{},"limit":1,"$db":"shop"}`, `{"cursor":{"id":0,"firstBatch":[{"_id":1}]},"ok":1}`, 3)
		u4 := mkM("b", `{"find":"orders","filter":{},"limit":1,"$db":"shop"}`, `{"cursor":{"id":0,"firstBatch":[{"_id":2}]},"ok":1}`, 4)
		if _, ok := MongoProofQuestion(u1.Spec.MongoRequests); ok {
			t.Fatal("B3: unsorted find with limit:1 must be rejected")
		}
		if len(BuildDBUserViewProof(Mongo, []*Mock{u1, u2, u3, u4}).proven) != 0 {
			t.Fatal("B3: unsorted limit:1 must not prove")
		}
		// Aggregate with $sample -> rejected.
		s1 := mkM("a", `{"aggregate":"orders","pipeline":[{"$sample":{"size":1}}],"$db":"shop"}`, `{"cursor":{"id":0,"firstBatch":[{"_id":1}]},"ok":1}`, 1)
		if _, ok := MongoProofQuestion(s1.Spec.MongoRequests); ok {
			t.Fatal("B3: aggregate $sample must be rejected")
		}
		// Distinct values differing only in order -> equal -> false.
		d1 := mkM("a", `{"distinct":"orders","key":"tag","query":{},"$db":"shop"}`, `{"values":["x","y"],"ok":1}`, 1)
		d2 := mkM("b", `{"distinct":"orders","key":"tag","query":{},"$db":"shop"}`, `{"values":["y","x"],"ok":1}`, 2)
		d3 := mkM("a", `{"distinct":"orders","key":"tag","query":{},"$db":"shop"}`, `{"values":["x","y"],"ok":1}`, 3)
		d4 := mkM("b", `{"distinct":"orders","key":"tag","query":{},"$db":"shop"}`, `{"values":["y","x"],"ok":1}`, 4)
		qD, ok := MongoProofQuestion(d1.Spec.MongoRequests)
		if !ok || BuildDBUserViewProof(Mongo, []*Mock{d1, d2, d3, d4}).UsersSeeDifferentDataOn(qD, "a", "b") {
			t.Fatal("B3: distinct values differing only in order must not prove")
		}
	})

	t.Run("B4_sql_limit_without_order_show_grants_comments_and_extra_tokens", func(t *testing.T) {
		for _, sql := range []string{
			"SELECT id FROM orders LIMIT 1",
			"SELECT id FROM orders OFFSET 5",
			"SELECT pg_backend_pid()",
			"SELECT CONNECTION_ID()",
			"SELECT tablename FROM pg_tables",
			"SELECT id FROM orders WHERE ts > now ()",
			"SELECT id FROM orders FOR UPDATE",
			"SELECT id INTO tmp_orders FROM orders",
		} {
			p := BuildDBUserViewProof(PostgresV3, []*Mock{
				pgReadMock("1", "a", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(1))}, t0.Add(1*time.Second), "idle", "APP"),
				pgReadMock("2", "b", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(2))}, t0.Add(2*time.Second), "idle", "APP"),
				pgReadMock("3", "a", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(1))}, t0.Add(3*time.Second), "idle", "APP"),
				pgReadMock("4", "b", "app", sql, nil, nil, []PostgresV3Cells{pgRow(int64(2))}, t0.Add(4*time.Second), "idle", "APP"),
			})
			if p.UsersSeeDifferentDataOn(pgQ("app", sql, nil, nil), "a", "b") {
				t.Fatalf("B4: %q must not prove", sql)
			}
		}
		// Leading SQL comment before WITH ... INSERT must still act as a write barrier!
		pCommentWrite := BuildDBUserViewProof(PostgresV3, []*Mock{
			pgReadMock("1", "a", "app", sqlOrders, nil, nil, []PostgresV3Cells{pgRow(int64(1))}, t0.Add(1*time.Second), "idle", "APP"),
			pgReadMock("2", "b", "app", sqlOrders, nil, nil, []PostgresV3Cells{pgRow(int64(2))}, t0.Add(2*time.Second), "idle", "APP"),
			pgWriteMock("w", "a", "app", "/* traceparent=00-abc */ WITH x AS (INSERT INTO orders VALUES (1) RETURNING id) SELECT * FROM x", "SELECT 1", t0.Add(2500*time.Millisecond), nil),
			pgReadMock("3", "a", "app", sqlOrders, nil, nil, []PostgresV3Cells{pgRow(int64(1))}, t0.Add(3*time.Second), "idle", "APP"),
			pgReadMock("4", "b", "app", sqlOrders, nil, nil, []PostgresV3Cells{pgRow(int64(2))}, t0.Add(4*time.Second), "idle", "APP"),
		})
		if pCommentWrite.UsersSeeDifferentDataOn(qOrders, "a", "b") {
			t.Fatal("B4: commented WITH...INSERT must still act as a write barrier")
		}
		// MySQL SHOW GRANTS returning TextResultSet must not prove!
		mkShow := func(u, val string, s int) *Mock {
			return &Mock{
				Kind: MySQL,
				Spec: MockSpec{
					Metadata: map[string]string{"user": u, "database": "shop"}, ReqTimestampMock: t0.Add(time.Duration(s) * time.Second),
					MySQLRequests:  []mysql.Request{{PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{Query: "SHOW GRANTS"}}}},
					MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{Message: &mysql.TextResultSet{Rows: []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Value: val}}}}}}}},
				},
			}
		}
		if BuildDBUserViewProof(MySQL, []*Mock{mkShow("rw", "ALL", 1), mkShow("ro", "SELECT", 2), mkShow("rw", "ALL", 3), mkShow("ro", "SELECT", 4)}).
			UsersSeeDifferentDataOn(DBUserProofQuestion{Kind: MySQL, Database: "shop", Statement: "SHOW GRANTS"}, "rw", "ro") {
			t.Fatal("B4: MySQL SHOW GRANTS must not prove")
		}
	})

	t.Run("B5_mysql_real_handshake_databaseUnknown_and_pg_int32_numeric_bool_raw", func(t *testing.T) {
		// Real MySQL handshake: MySQLResponses[0] is HandshakeV10, last is OKPacket!
		realHS := func(cid, user, db string) *Mock {
			return &Mock{
				Kind: MySQL,
				Spec: MockSpec{
					Metadata: map[string]string{"connID": cid}, ReqTimestampMock: t0,
					MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{Message: &mysql.HandshakeResponse41Packet{Username: user, Database: db}}}},
					MySQLResponses: []mysql.Response{
						{PacketBundle: mysql.PacketBundle{Message: &mysql.HandshakeV10Packet{}}},
						{PacketBundle: mysql.PacketBundle{Message: &mysql.OKPacket{}}},
					},
				},
			}
		}
		myRead := func(cid, val string, s int) *Mock {
			return &Mock{
				Kind: MySQL,
				Spec: MockSpec{
					Metadata: map[string]string{"connID": cid}, ReqTimestampMock: t0.Add(time.Duration(s) * time.Second),
					MySQLRequests:  []mysql.Request{{PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{Query: "SELECT id FROM orders"}}}},
					MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{Message: &mysql.TextResultSet{Rows: []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Value: val}}}}}}}},
				},
			}
		}
		qMy := DBUserProofQuestion{Kind: MySQL, Database: "shop", Statement: "SELECT id FROM orders"}
		if !BuildDBUserViewProof(MySQL, []*Mock{realHS("c1", "a", "shop"), realHS("c2", "b", "shop"), myRead("c1", "1", 1), myRead("c2", "2", 2), myRead("c1", "1", 3), myRead("c2", "2", 4)}).
			UsersSeeDifferentDataOn(qMy, "a", "b") {
			t.Fatal("B5: real MySQL handshake (HandshakeV10 + final OKPacket) must resolve user/db")
		}
		// databaseUnknown=true write on conn c1 (whose c.db is "db_a") must block proof in "shop"!
		unkWrite := &Mock{
			Kind: MySQL,
			Spec: MockSpec{
				Metadata: map[string]string{"connID": "c3", "databaseUnknown": "true"}, ReqTimestampMock: t0.Add(2500 * time.Millisecond),
				MySQLRequests:  []mysql.Request{{PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{Query: "INSERT INTO t VALUES (1)"}}}},
				MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{Message: &mysql.OKPacket{AffectedRows: 1}}}},
			},
		}
		if BuildDBUserViewProof(MySQL, []*Mock{realHS("c1", "a", "shop"), realHS("c2", "b", "shop"), realHS("c3", "a", "db_a"), myRead("c1", "1", 1), myRead("c2", "2", 2), unkWrite, myRead("c1", "1", 3), myRead("c2", "2", 4)}).
			UsersSeeDifferentDataOn(qMy, "a", "b") {
			t.Fatal("B5: databaseUnknown=true write must file as global write and block proof in shop")
		}
		// PG int32 vs int64 bind params & pgtype.Numeric equal decimal value (different *big.Int pointers) & bool vs "t" & PostgresV3CellRaw fail-closed.
		sqlP := "SELECT amt, flag FROM invoices WHERE id = $1"
		n1 := pgtype.Numeric{Int: big.NewInt(150), Exp: -2, Valid: true}
		n2 := pgtype.Numeric{Int: big.NewInt(15), Exp: -1, Valid: true}
		pNum := BuildDBUserViewProof(PostgresV3, []*Mock{
			pgReadMock("1", "a", "app", sqlP, PostgresV3Cells{NewValueCell(int64(7))}, nil, []PostgresV3Cells{pgRow(n1, true)}, t0.Add(1*time.Second), "idle", "APP"),
			pgReadMock("2", "b", "app", sqlP, PostgresV3Cells{NewValueCell(int32(7))}, nil, []PostgresV3Cells{pgRow(n2, "t")}, t0.Add(2*time.Second), "idle", "APP"),
			pgReadMock("3", "a", "app", sqlP, PostgresV3Cells{NewValueCell(int64(7))}, nil, []PostgresV3Cells{pgRow(n1, true)}, t0.Add(3*time.Second), "idle", "APP"),
			pgReadMock("4", "b", "app", sqlP, PostgresV3Cells{NewValueCell(int32(7))}, nil, []PostgresV3Cells{pgRow(n2, "t")}, t0.Add(4*time.Second), "idle", "APP"),
		})
		if pNum.UsersSeeDifferentDataOn(pgQ("app", sqlP, PostgresV3Cells{NewValueCell(int32(7))}, nil), "a", "b") {
			t.Fatal("B5: equal pgtype.Numeric decimals and bool vs 't' must hash equal")
		}
		// Distinct values with int32 lookup against int64 recorded bind -> must match!
		pDiff := BuildDBUserViewProof(PostgresV3, []*Mock{
			pgReadMock("1", "a", "app", sqlP, PostgresV3Cells{NewValueCell(int64(7))}, nil, []PostgresV3Cells{pgRow(n1, true)}, t0.Add(1*time.Second), "idle", "APP"),
			pgReadMock("2", "b", "app", sqlP, PostgresV3Cells{NewValueCell(int32(7))}, nil, []PostgresV3Cells{pgRow(pgtype.Numeric{Int: big.NewInt(999), Exp: -2, Valid: true}, false)}, t0.Add(2*time.Second), "idle", "APP"),
			pgReadMock("3", "a", "app", sqlP, PostgresV3Cells{NewValueCell(int64(7))}, nil, []PostgresV3Cells{pgRow(n1, true)}, t0.Add(3*time.Second), "idle", "APP"),
			pgReadMock("4", "b", "app", sqlP, PostgresV3Cells{NewValueCell(int32(7))}, nil, []PostgresV3Cells{pgRow(pgtype.Numeric{Int: big.NewInt(999), Exp: -2, Valid: true}, false)}, t0.Add(4*time.Second), "idle", "APP"),
		})
		if !pDiff.UsersSeeDifferentDataOn(pgQ("app", sqlP, PostgresV3Cells{NewValueCell(int32(7))}, nil), "a", "b") {
			t.Fatal("B5: int32 query param must match int64 YAML-decoded bind param")
		}
		// PostgresV3CellRaw (unknown OID) must fail closed.
		rawRow := []PostgresV3Cells{{NewValueCell(PostgresV3CellRaw{Format: 0, Bytes: []byte("a")})}}
		rawRow2 := []PostgresV3Cells{{NewValueCell(PostgresV3CellRaw{Format: 1, Bytes: []byte("b")})}}
		if BuildDBUserViewProof(PostgresV3, []*Mock{
			pgReadMock("1", "a", "app", sqlOrders, nil, nil, rawRow, t0.Add(1*time.Second), "idle", "APP"),
			pgReadMock("2", "b", "app", sqlOrders, nil, nil, rawRow2, t0.Add(2*time.Second), "idle", "APP"),
			pgReadMock("3", "a", "app", sqlOrders, nil, nil, rawRow, t0.Add(3*time.Second), "idle", "APP"),
			pgReadMock("4", "b", "app", sqlOrders, nil, nil, rawRow2, t0.Add(4*time.Second), "idle", "APP"),
		}).UsersSeeDifferentDataOn(qOrders, "a", "b") {
			t.Fatal("B5: PostgresV3CellRaw rows must fail closed")
		}
		// Fix-along 6: redacted user names rejected.
		if BuildDBUserViewProof(PostgresV3, []*Mock{
			pgReadMock("1", "[REDACTED]", "app", sqlOrders, nil, nil, []PostgresV3Cells{pgRow(int64(1))}, t0.Add(1*time.Second), "idle", "APP"),
			pgReadMock("2", "***", "app", sqlOrders, nil, nil, []PostgresV3Cells{pgRow(int64(2))}, t0.Add(2*time.Second), "idle", "APP"),
			pgReadMock("3", "[REDACTED]", "app", sqlOrders, nil, nil, []PostgresV3Cells{pgRow(int64(1))}, t0.Add(3*time.Second), "idle", "APP"),
			pgReadMock("4", "***", "app", sqlOrders, nil, nil, []PostgresV3Cells{pgRow(int64(2))}, t0.Add(4*time.Second), "idle", "APP"),
		}).UsersSeeDifferentDataOn(qOrders, "[REDACTED]", "***") {
			t.Fatal("Fix-along 6: redacted user names must not prove")
		}
	})

	t.Run("cc1_walk_B2_F2_F3_timestamptz_raw_mysql_TIME_call_resultset_65_users", func(t *testing.T) {
		// PG timestamptz text (+05:30 raw cell) vs binary time.Time -> not proven (Walk B2).
		sqlTS := "SELECT id, created_at FROM orders WHERE id = $1"
		b42 := PostgresV3Cells{NewValueCell(int64(42))}
		rawTS := PostgresV3CellRaw{Format: 0, Bytes: []byte("2026-12-26 15:30:00+05:30")}
		if BuildDBUserViewProof(PostgresV3, []*Mock{
			pgReadMock("1", "app_ro", "app", sqlTS, b42, nil, []PostgresV3Cells{pgRow(int64(42), rawTS)}, t0.Add(1*time.Second), "idle", "APP"),
			pgReadMock("2", "app_rw", "app", sqlTS, b42, nil, []PostgresV3Cells{pgRow(int64(42), t0)}, t0.Add(2*time.Second), "idle", "APP"),
			pgReadMock("3", "app_ro", "app", sqlTS, b42, nil, []PostgresV3Cells{pgRow(int64(42), rawTS)}, t0.Add(3*time.Second), "idle", "APP"),
			pgReadMock("4", "app_rw", "app", sqlTS, b42, nil, []PostgresV3Cells{pgRow(int64(42), t0)}, t0.Add(4*time.Second), "idle", "APP"),
		}).UsersSeeDifferentDataOn(pgQ("app", sqlTS, b42, nil), "app_ro", "app_rw") {
			t.Fatal("cc1 walk B2: PG raw timestamptz (+05:30) vs binary time.Time must not prove")
		}
		// MySQL TIME text "09:00:00" vs binary "0 09:00:00.000000" -> equal -> not proven (Walk B2).
		sqlT := "SELECT opens_at FROM hours"
		mkMy := func(u, val string, s int, bin bool) *Mock {
			var msg any = &mysql.TextResultSet{Rows: []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Value: val}}}}}
			if bin {
				msg = &mysql.BinaryProtocolResultSet{Rows: []*mysql.BinaryRow{{Values: []mysql.ColumnEntry{{Value: val}}}}}
			}
			return &Mock{
				Kind: MySQL,
				Spec: MockSpec{
					Metadata: map[string]string{"user": u, "database": "shop"}, ReqTimestampMock: t0.Add(time.Duration(s) * time.Second),
					MySQLRequests:  []mysql.Request{{PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{Query: sqlT}}}},
					MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{Message: msg}}},
				},
			}
		}
		if BuildDBUserViewProof(MySQL, []*Mock{
			mkMy("a", "09:00:00", 1, false),
			mkMy("b", "0 09:00:00.000000", 2, true),
			mkMy("a", "09:00:00", 3, false),
			mkMy("b", "0 09:00:00.000000", 4, true),
		}).UsersSeeDifferentDataOn(DBUserProofQuestion{Kind: MySQL, Database: "shop", Statement: sqlT}, "a", "b") {
			t.Fatal("cc1 walk B2: MySQL TIME text vs binary format must hash equal")
		}
		// MySQL CALL returning a TextResultSet acts as a write barrier (cc1 walk F2).
		callRS := &Mock{
			Kind: MySQL,
			Spec: MockSpec{
				Metadata: map[string]string{"user": "a", "database": "shop"}, ReqTimestampMock: t0.Add(2500 * time.Millisecond),
				MySQLRequests:  []mysql.Request{{PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{Query: "CALL create_order(1)"}}}},
				MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{Message: &mysql.TextResultSet{Rows: []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Value: "1"}}}}}}}},
			},
		}
		qMy := DBUserProofQuestion{Kind: MySQL, Database: "shop", Statement: "SELECT id FROM orders"}
		mkMyO := func(u, val string, s int) *Mock {
			return &Mock{
				Kind: MySQL,
				Spec: MockSpec{
					Metadata: map[string]string{"user": u, "database": "shop"}, ReqTimestampMock: t0.Add(time.Duration(s) * time.Second),
					MySQLRequests:  []mysql.Request{{PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{Query: "SELECT id FROM orders"}}}},
					MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{Message: &mysql.TextResultSet{Rows: []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Value: val}}}}}}}},
				},
			}
		}
		if BuildDBUserViewProof(MySQL, []*Mock{mkMyO("a", "1", 1), mkMyO("b", "2", 2), callRS, mkMyO("a", "1", 3), mkMyO("b", "2", 4)}).UsersSeeDifferentDataOn(qMy, "a", "b") {
			t.Fatal("cc1 walk F2: MySQL CALL returning TextResultSet must act as a write barrier")
		}
		// Over 64 logins on one question skips only THAT question without marking whole set incomplete (cc1 walk F3).
		var mocks65 []*Mock
		for i := 0; i < 65; i++ {
			u := fmt.Sprintf("u%02d", i)
			mocks65 = append(mocks65,
				pgReadMock("h1", u, "app", "SELECT id FROM hot_tbl", nil, nil, []PostgresV3Cells{pgRow(int64(i))}, t0.Add(time.Duration(i*20)*time.Millisecond), "idle", "APP"),
				pgReadMock("h2", u, "app", "SELECT id FROM hot_tbl", nil, nil, []PostgresV3Cells{pgRow(int64(i))}, t0.Add(time.Duration(i*20+10)*time.Millisecond), "idle", "APP"),
			)
		}
		mocks65 = append(mocks65,
			pgReadMock("o1", "a", "app", sqlOrders, nil, nil, []PostgresV3Cells{pgRow(int64(1))}, t0.Add(10*time.Second), "idle", "APP"),
			pgReadMock("o2", "b", "app", sqlOrders, nil, nil, []PostgresV3Cells{pgRow(int64(2))}, t0.Add(11*time.Second), "idle", "APP"),
			pgReadMock("o3", "a", "app", sqlOrders, nil, nil, []PostgresV3Cells{pgRow(int64(1))}, t0.Add(12*time.Second), "idle", "APP"),
			pgReadMock("o4", "b", "app", sqlOrders, nil, nil, []PostgresV3Cells{pgRow(int64(2))}, t0.Add(13*time.Second), "idle", "APP"),
		)
		p65 := BuildDBUserViewProof(PostgresV3, mocks65)
		if p65.Incomplete() {
			t.Fatal("cc1 walk F3: >64 logins on one question must NOT mark whole set incomplete")
		}
		if p65.UsersSeeDifferentDataOn(pgQ("app", "SELECT id FROM hot_tbl", nil, nil), "u00", "u01") {
			t.Fatal("cc1 walk F3: >64-login question itself must stay unproven")
		}
		if !p65.UsersSeeDifferentDataOn(qOrders, "a", "b") {
			t.Fatal("cc1 walk F3: unrelated proven question must remain proven")
		}
	})
}

func TestDBUserViewProof_Scale50k_250MB(t *testing.T) {
	const (
		totalMocks = 50000
		payloadLen = 5250 // 50,000 * 5.25 KB >= 250.3 MiB of streamed payload
	)
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	padA := strings.Repeat("a", payloadLen)
	padB := strings.Repeat("b", payloadLen)
	sqlTarget := "SELECT id, body FROM tenant_docs WHERE kind = $1"
	binds := PostgresV3Cells{NewValueCell("invoice")}
	qTarget := pgQ("app", sqlTarget, binds, nil)

	runtime.GC()
	var mBefore, mAfter runtime.MemStats
	runtime.ReadMemStats(&mBefore)
	start := time.Now()

	b := NewDBUserViewProofBuilder(PostgresV3)
	var totalBytes int64
	for i := 0; i < totalMocks; i++ {
		var mk *Mock
		ts := t0.Add(time.Duration(i) * 10 * time.Millisecond)
		if i < 4 {
			u, pad := "tenant_a", padA
			if i%2 == 1 {
				u, pad = "tenant_b", padB
			}
			mk = pgReadMock("t", u, "app", sqlTarget, binds, nil, []PostgresV3Cells{pgRow(int64(i%2), pad)}, ts, "idle", "APP")
		} else {
			u := "tenant_a"
			if i%2 == 1 {
				u = "tenant_b"
			}
			mk = pgReadMock("n", u, "app", fmt.Sprintf("SELECT id, body FROM items_%d", i%500), nil, nil, []PostgresV3Cells{pgRow(int64(i%500), padA)}, ts, "idle", "APP")
		}
		totalBytes += int64(payloadLen)
		b.Add(mk)
	}
	proof := b.Finalize()
	elapsed := time.Since(start)
	runtime.GC()
	runtime.ReadMemStats(&mAfter)

	if proof.Incomplete() {
		t.Fatal("50k recording proof unexpectedly marked incomplete")
	}
	if !proof.UsersSeeDifferentDataOn(qTarget, "tenant_a", "tenant_b") {
		t.Fatal("50k recording proof missed proven target question")
	}
	if proof.UsersSeeDifferentDataOn(pgQ("app", "SELECT id, body FROM items_0", nil, nil), "tenant_a", "tenant_b") {
		t.Fatal("50k recording proof falsely proved identical question")
	}
	var liveDeltaMB float64
	if mAfter.HeapAlloc > mBefore.HeapAlloc {
		liveDeltaMB = float64(mAfter.HeapAlloc-mBefore.HeapAlloc) / (1024 * 1024)
	}
	t.Logf("SCALE_50K_250MB: mocks=%d payload_mb=%.1f elapsed=%v retained_heap_mb=%.2f total_alloc_mb=%.1f",
		totalMocks, float64(totalBytes)/(1024*1024), elapsed, liveDeltaMB, float64(mAfter.TotalAlloc-mBefore.TotalAlloc)/(1024*1024))
}
