package replayer

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
	"vitess.io/vitess/go/vt/sqlparser"
)

func TestStrictOpt_ReadsQueryAttributesZeroAllocAndUnicode(t *testing.T) {
	if !readsQueryAttributes("SELECT mysql_query_attribute_string('trace_id')") {
		t.Fatalf("expected mysql_query_attribute_string to be detected")
	}
	if !readsQueryAttributes("SELECT MYSQL_QUERY_ATTRIBUTE_STRING('café-日本語-🚀')") {
		t.Fatalf("expected uppercase + UTF-8 query attribute call to be detected")
	}
	if readsQueryAttributes("SELECT payload FROM orders WHERE note = 'café \"quoted\" 日本語 🚀'") {
		t.Fatalf("unexpected positive on normal UTF-8 query")
	}
	big := "SELECT '" + strings.Repeat("café-日本語-🚀-acme-corp-", 10000) + "'"
	allocs := testing.AllocsPerRun(5, func() {
		if readsQueryAttributes(big) {
			t.Fatalf("unexpected positive on large UTF-8 query")
		}
	})
	if allocs > 0 {
		t.Fatalf("readsQueryAttributes allocated %.1f times on large UTF-8 query, want 0", allocs)
	}
}

func TestStrictOpt_StripInertSQLCommentsLazyCopy(t *testing.T) {
	// Realistic payload with hyphens and slashes inside string literals must not allocate a copy.
	q := "INSERT INTO events(body) VALUES ('{\"tenant\":\"acme-corp\",\"path\":\"/a/b/c\",\"note\":\"-- not a comment /* nope */ café 🚀\"}')"
	if got := stripInertSQLComments(q); got != q {
		t.Fatalf("stripInertSQLComments altered quoted SQL:\n got=%s\nwant=%s", got, q)
	}
	allocs := testing.AllocsPerRun(5, func() {
		_ = stripInertSQLComments(q)
	})
	if allocs > 0 {
		t.Fatalf("stripInertSQLComments allocated %.1f times when no comments present, want 0", allocs)
	}
	// Real comment must still be stripped cleanly.
	withComment := "SELECT /* trace=123 */ id FROM orders WHERE tenant = 'acme-corp'"
	got := stripInertSQLComments(withComment)
	if strings.Contains(got, "trace=123") {
		t.Fatalf("expected inert block comment to be stripped, got %q", got)
	}
}

func TestStrictOpt_QueryIndexKeyLargeStatementOneByteDistinct(t *testing.T) {
	big := "INSERT INTO blob_store(body) VALUES ('" + string(bytes.Repeat([]byte("acme-corp-café-日本語-🚀-0123456789abcdef\n"), 512)) + "')"
	if len(big) <= queryIndexKeyMaxRaw {
		t.Fatalf("test fixture must exceed queryIndexKeyMaxRaw (%d), got %d", queryIndexKeyMaxRaw, len(big))
	}
	baseKey := queryIndexKey(big)
	if len(baseKey) > 64 {
		t.Fatalf("expected compact hashed key for large statement, got len=%d", len(baseKey))
	}
	for _, pos := range []int{40, len(big) / 2, len(big) - 5} {
		b := []byte(big)
		b[pos] ^= 0x01
		if queryIndexKey(string(b)) == baseKey {
			t.Fatalf("expected distinct queryIndexKey for 1-byte flip at pos=%d", pos)
		}
	}
}

func TestStrictOpt_MaskedLiteralsEqualAndIsDMLParity(t *testing.T) {
	samples := []string{
		"SELECT payload FROM pool_orders_0 WHERE tenant = 'acme-corp' AND id = 42 AND price = 3.14e2",
		"SELECT payload FROM pool_orders_17 WHERE tenant = 'other' AND id = 99",
		"INSERT INTO events(`id`, \"col\") VALUES (0x1f, 'café ''quoted'' \\' 日本語 🚀')",
		"UPDATE orders SET count = 123 WHERE utf8mb4 = 'ok'",
		"DELETE FROM sessions WHERE id = 7",
		"REPLACE INTO kv(k, v) VALUES ('a', 'b')",
		"/*+ HINT */ SELECT 1",
		"   \t\nSELECT 1",
		"-- insert",
		"--foo\nINSERT INTO t VALUES (1)",
		"SELECT 'unterminated",
	}
	for _, s := range samples {
		if got, want := isDMLIdentity(s), sqlparser.IsDML(s); got != want {
			t.Fatalf("isDMLIdentity(%q) = %v, want %v", s, got, want)
		}
		masked := maskSQLLiterals(s)
		if !maskedLiteralsEqual(s, masked) {
			t.Fatalf("maskedLiteralsEqual(%q, %q) = false, want true", s, masked)
		}
		if maskedLiteralsEqual(s, masked+"x") {
			t.Fatalf("maskedLiteralsEqual matched extra trailing byte for %q", s)
		}
	}
	target := maskSQLLiterals(samples[0])
	allocs := testing.AllocsPerRun(5, func() {
		if maskedLiteralsEqual(samples[1], target) {
			t.Fatalf("expected mismatch between pool_orders_17 and pool_orders_0")
		}
		if !maskedLiteralsEqual(samples[0], target) {
			t.Fatalf("expected exact masked match")
		}
	})
	if allocs > 0 {
		t.Fatalf("maskedLiteralsEqual allocated %.1f times, want 0", allocs)
	}
}

func TestStrictOpt_EqualFoldCollapsedSpaceParity(t *testing.T) {
	cases := [][3]any{
		{"SELECT  a,   b\tFROM t", "select a, b\nfrom t", true},
		{"  SELECT a FROM t  ", "select a from t", true},
		{"SELECT a FROM t", "SELECT b FROM t", false},
		{"SELECT 'café'", "select 'CAFÉ'", true},
	}
	for _, tc := range cases {
		a, b, want := tc[0].(string), tc[1].(string), tc[2].(bool)
		if got := equalFoldCollapsedSpace(a, b); got != want {
			t.Fatalf("equalFoldCollapsedSpace(%q, %q) = %v, want %v", a, b, got, want)
		}
	}
	allocs := testing.AllocsPerRun(5, func() {
		if equalFoldCollapsedSpace("SELECT payload FROM orders WHERE note = 'café 日本語 🚀' AND id = 1", "SELECT payload FROM orders WHERE note = 'café 日本語 🚀' AND id = 2") {
			t.Fatalf("expected mismatch")
		}
	})
	if allocs > 0 {
		t.Fatalf("equalFoldCollapsedSpace allocated %.1f times on UTF-8 SQL, want 0", allocs)
	}
}

func TestStrictOpt_ExecuteParamKeyCrossTypeAndSkipSentinel(t *testing.T) {
	stmt := foldKey("SELECT v FROM t WHERE id = ? AND price = ?")
	kInt, ok1 := executeParamKey(stmt, []mysql.Parameter{{Value: int64(5)}, {Value: float32(9.99)}})
	kFlt, ok2 := executeParamKey(stmt, []mysql.Parameter{{Value: float64(5.0)}, {Value: float64(9.99)}})
	if !ok1 || !ok2 || kInt != kFlt {
		t.Fatalf("cross-type numeric param keys must match: ok=(%v,%v) kInt=%q kFlt=%q", ok1, ok2, kInt, kFlt)
	}
	kStr, ok3 := executeParamKey(stmt, []mysql.Parameter{{Value: "5"}, {Value: float64(9.99)}})
	if !ok3 || kStr == kInt {
		t.Fatalf("string vs numeric param keys must stay distinct")
	}
	noisyMock := &models.Mock{
		Kind: models.MySQL,
		Spec: models.MockSpec{
			ReqBodyNoise: map[string][]string{"body.parameters.0": {}},
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: comStmtExecute},
					Meta:    map[string]string{mysql.MetaQuery: "SELECT v FROM t WHERE id = ?"},
					Message: &mysql.StmtExecutePacket{Parameters: []mysql.Parameter{{Value: "x"}}},
				},
			}},
		},
	}
	keys := executeParamKeys(noisyMock)
	wantSkip := keyExecuteParamSkip + foldKey("SELECT v FROM t WHERE id = ?")
	if len(keys) != 1 || keys[0] != wantSkip {
		t.Fatalf("noisy mock executeParamKeys = %v, want [%q]", keys, wantSkip)
	}

	// Double-rounding boundary (>2^53): int64(576460855382638591) equals
	// float64(576460855382638592.0) under paramValueEqual, but float32(x) !=
	// float32(float64(x)), so execParamsHash must refuse and file under skip.
	const dblRoundInt = int64(576460855382638591)
	if _, ok := execParamsHash([]mysql.Parameter{{Value: dblRoundInt}}); ok {
		t.Fatalf("expected execParamsHash to refuse double-rounding int64 %d", dblRoundInt)
	}
	dblMock := &models.Mock{
		Kind: models.MySQL,
		Spec: models.MockSpec{
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: comStmtExecute},
					Meta:    map[string]string{mysql.MetaQuery: "SELECT v FROM t WHERE id = ?"},
					Message: &mysql.StmtExecutePacket{Parameters: []mysql.Parameter{{Value: dblRoundInt}}},
				},
			}},
		},
	}
	if got := executeParamKeys(dblMock); len(got) != 1 || got[0] != wantSkip {
		t.Fatalf("double-rounding int64 mock executeParamKeys = %v, want [%q]", got, wantSkip)
	}

	// Clocks and Variables must also set the skip sentinel.
	clockMock := &models.Mock{
		Kind: models.MySQL,
		Spec: models.MockSpec{
			Clocks: map[string]models.ClockOffset{"body.parameters.0.value": {}},
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: comStmtExecute},
					Meta:    map[string]string{mysql.MetaQuery: "SELECT v FROM t WHERE id = ?"},
					Message: &mysql.StmtExecutePacket{Parameters: []mysql.Parameter{{Value: "x"}}},
				},
			}},
		},
	}
	if got := executeParamKeys(clockMock); len(got) != 1 || got[0] != wantSkip {
		t.Fatalf("clock mock executeParamKeys = %v, want [%q]", got, wantSkip)
	}
}

func TestStrictOpt_TryMySQLLearnCancelledCtxDoesNotMatch(t *testing.T) {
	recTime := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	recMock := &models.Mock{
		Name: "mock-mysql-cancel-1",
		Kind: models.MySQL,
		Spec: models.MockSpec{
			ReqTimestampMock: recTime,
			ResTimestampMock: recTime.Add(time.Millisecond),
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_QUERY)},
					Message: &mysql.QueryPacket{
						Query: "INSERT INTO orders (request_id, item) VALUES ('1111aaaa-2222-48d1-8aaa-0123456789ab', 'book')",
					},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: mysql.StatusToString(mysql.OK)},
					Message: &mysql.OKPacket{AffectedRows: 1},
				},
			}},
		},
	}
	liveReq := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_QUERY)},
			Message: &mysql.QueryPacket{
				Query: "INSERT INTO orders (request_id, item) VALUES ('9999cccc-7777-4c9e-9bbb-fedcba987654', 'book')",
			},
		},
	}

	tracker := learn.NewTracker()
	tracker.NewSet()
	tracker.Begin()

	// Control: live ctx pairs cleanly.
	liveCtx := learn.WithTracker(context.Background(), tracker)
	if cand, resp, _ := tryMySQLLearn(liveCtx, zap.NewNop(), nil, []*models.Mock{recMock}, liveReq, nil, nil, func(*models.Mock) bool { return true }, nil, time.Time{}); cand == nil || resp == nil {
		t.Fatal("control: expected live ctx tryMySQLLearn to pair")
	}

	// Cancelled ctx must refuse without matching.
	cancelCtx, cancel := context.WithCancel(liveCtx)
	cancel()
	if cand, resp, _ := tryMySQLLearn(cancelCtx, zap.NewNop(), nil, []*models.Mock{recMock}, liveReq, nil, nil, func(*models.Mock) bool { return true }, nil, time.Time{}); cand != nil || resp != nil {
		t.Fatalf("cancelled ctx tryMySQLLearn matched %v, want nil", cand)
	}
}
