package replayer

import (
	"context"
	"fmt"
	"math/rand"
	"sync/atomic"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

// BgWriteShapeKeyForTest is a test-only wrapper exposing mysqlBgWriteShapeKey
// to external package replayer_test without widening the production API.
type BgWriteShapeKeyForTest struct {
	key mysqlBgWriteShapeKey
}

// BgWriteQueryShapeKeyForTest builds a COM_QUERY write-shape key for tests.
func BgWriteQueryShapeKeyForTest(sqlText string) (BgWriteShapeKeyForTest, bool) {
	id := sqlStatementIdentity(sqlText)
	tmpl := mysqlQueryWriteShapeTemplateFast(id)
	if tmpl == "" {
		return BgWriteShapeKeyForTest{}, false
	}
	return BgWriteShapeKeyForTest{
		key: mysqlBgWriteShapeKey{reqType: comQuery, shape: tmpl},
	}, true
}

// BgWriteExecShapeKeyForTest builds a COM_STMT_EXECUTE write-shape key for tests.
func BgWriteExecShapeKeyForTest(sqlText string, paramLen int) BgWriteShapeKeyForTest {
	return BgWriteShapeKeyForTest{
		key: mysqlBgWriteShapeKey{
			reqType:  comStmtExecute,
			shape:    foldKey(sqlStatementIdentity(sqlText)),
			paramLen: paramLen,
		},
	}
}

// BgWriteIndexForTest wraps mysqlBgWriteIndex for external black-box tests.
type BgWriteIndexForTest struct {
	idx mysqlBgWriteIndex
}

// NewBgWriteIndexForTest constructs an isolated mysqlBgWriteIndex for tests.
func NewBgWriteIndexForTest() *BgWriteIndexForTest {
	return &BgWriteIndexForTest{}
}

func (w *BgWriteIndexForTest) HasShape(ctx context.Context, db integrations.MockMemDb, k BgWriteShapeKeyForTest) bool {
	return w.idx.hasShape(ctx, db, nil, k.key)
}

func (w *BgWriteIndexForTest) WordSkeletonsFor(ctx context.Context, db integrations.MockMemDb, k BgWriteShapeKeyForTest) map[string]struct{} {
	return w.idx.wordSkeletonsFor(ctx, db, nil, k.key)
}

func (w *BgWriteIndexForTest) ShapeEntriesFor(ctx context.Context, db integrations.MockMemDb, k BgWriteShapeKeyForTest) []*models.Mock {
	list, _ := w.idx.shapeEntriesFor(ctx, db, nil, k.key)
	return list
}

func (w *BgWriteIndexForTest) EnsureBuilt(ctx context.Context, db integrations.MockMemDb, k BgWriteShapeKeyForTest) ([]*models.Mock, map[string]struct{}) {
	byShape := w.idx.ensureBuilt(ctx, db, nil)
	w.idx.mu.Lock()
	skels := w.idx.bgWordSkels[k.key]
	w.idx.mu.Unlock()
	return byShape[k.key], skels
}

func (w *BgWriteIndexForTest) RetainedCount(k BgWriteShapeKeyForTest) int {
	w.idx.mu.Lock()
	defer w.idx.mu.Unlock()
	return len(w.idx.byShape[k.key])
}

// TestMySQLWriteShapeTemplateFast_ExactParity verifies that the literal-masked
// cached write-shape template used in models.RegisterRequestKeys matches
// extractQueryShape(id).template on every tricky SQL edge case and across 200
// randomized DML statements.
func TestMySQLWriteShapeTemplateFast_ExactParity(t *testing.T) {
	cases := []string{
		"INSERT INTO t(a,b) VALUES ('hello', 42)",
		"INSERT INTO t(a,b) VALUES ('it\\'s ''quoted''', -42)",
		"INSERT INTO t(a,b,c) VALUES (0x1a2b, x'deadbeef', b'1010')",
		"INSERT INTO t(a,b,c) VALUES (12.34, .5, 1.5e-3)",
		"INSERT INTO t(a,b) VALUES (+7, -0.25)",
		"INSERT INTO `tbl_001`(`col1`, `123`) VALUES ('v1', 999)",
		"INSERT INTO t(a,b) VALUES ('k', 1) ON DUPLICATE KEY UPDATE b = b + 5, a = 'updated'",
		"INSERT INTO t(a,b) VALUES (1, 'a'), (2, 'b'), (3, 'c')",
		"UPDATE orders SET status = 'done', total = 99.95 WHERE id = -7 LIMIT 5",
		"DELETE FROM sessions WHERE expires_at < '2026-12-30 10:00:00' AND tenant = 12",
		"REPLACE INTO kv(k, v) VALUES ('k1', CAST(123 AS CHAR(10)))",
		"INSERT /* trace=abc */ INTO audit(msg) VALUES ('ok')",
		"INSERT INTO audit(msg) VALUES ('ok') -- trailing comment",
		"UPDATE t SET x = 'a#b' WHERE id = 1",
		"CREATE TABLE tmp_items (id INT, name VARCHAR(255))",
		"ALTER TABLE tmp_items ADD COLUMN note VARCHAR(64)",
		"UPDATE t SET a = 1 + 2 * 3 WHERE b = 4 - 5",
		"INSERT INTO t(a) VALUES (INTERVAL 5 DAY)",
		"INSERT INTO audit_log(msg, ts) VALUES ('ok', NOW(6))",
		"INSERT INTO audit_log(msg, ts) VALUES ('ok', NOW( 6 ))",
		"UPDATE orders SET updated_at = CURRENT_TIMESTAMP(3) WHERE id = 42",
		"INSERT INTO events(ts) VALUES (UTC_TIMESTAMP(6))",
		"INSERT INTO events(ts) VALUES (SYSDATE(6))",
		"INSERT INTO events(ts) VALUES (LOCALTIMESTAMP(3))",
		"INSERT INTO events(ts) VALUES (CURTIME(6))",
		"INSERT INTO events(ts) VALUES (LOCALTIME(6))",
		"INSERT INTO events(ts) VALUES (UTC_TIME(3))",
		"INSERT INTO events(ts) VALUES (CURRENT_TIME(6))",
		"UPDATE t SET j = JSON_VALUE(doc, '$.a' RETURNING DECIMAL(10,2)) WHERE id = 5",
		"UPDATE t SET j = JSON_VALUE(doc, '$.a' RETURNING DATETIME(6)) WHERE id = 5",
	}
	for _, sqlText := range cases {
		id := sqlStatementIdentity(sqlText)
		want := ""
		if sh := extractQueryShape(id); sh != nil && sh.ok {
			want = sh.template
		}
		got := mysqlQueryWriteShapeTemplateFast(id)
		if got != want {
			t.Fatalf("SQL %q: fast=%q want=%q", sqlText, got, want)
		}
	}

	rng := rand.New(rand.NewSource(174101))
	for i := 0; i < 200; i++ {
		var sqlText string
		switch i % 4 {
		case 0:
			sqlText = fmt.Sprintf("INSERT INTO tbl_%d(a,b,c) VALUES ('s-%d', %d, %.3f)", i%5, rng.Intn(10000), rng.Intn(200)-100, rng.Float64()*100)
		case 1:
			sqlText = fmt.Sprintf("UPDATE tbl_%d SET b = %d, a = 'u-%d' WHERE id = %d", i%5, rng.Intn(500)-250, rng.Intn(9999), rng.Intn(5000))
		case 2:
			sqlText = fmt.Sprintf("DELETE FROM tbl_%d WHERE id = %d AND tag = 't-%d'", i%5, rng.Intn(5000), rng.Intn(99))
		case 3:
			sqlText = fmt.Sprintf("REPLACE INTO tbl_%d(k,v) VALUES ('k-%d', x'%04x')", i%5, rng.Intn(1000), rng.Intn(65535))
		}
		id := sqlStatementIdentity(sqlText)
		want := ""
		if sh := extractQueryShape(id); sh != nil && sh.ok {
			want = sh.template
		}
		got := mysqlQueryWriteShapeTemplateFast(id)
		if got != want {
			t.Fatalf("rand %d SQL %q: fast=%q want=%q", i, sqlText, got, want)
		}
	}
}

type restagingBgMockDb struct {
	integrations.MockMemDb
	gen    atomic.Uint64
	onScan func()
	mock   *models.Mock
}

func (r *restagingBgMockDb) RecordedSetGen() uint64 {
	return r.gen.Load()
}

func (r *restagingBgMockDb) RangeAllRecordedSetByKeysFilteredRequestsOnly(
	_ integrations.MockMemDb,
	_ models.Kind,
	_ []string,
	_ func(integrations.RecordedSetEntryMeta) bool,
	visit func(name string, load func() (*models.Mock, error)) bool,
) (bool, error) {
	if r.onScan != nil {
		r.onScan()
	}
	if r.mock != nil {
		visit(r.mock.Name, func() (*models.Mock, error) { return r.mock, nil })
	}
	return true, nil
}

// TestMySQLBgWriteIndex_StaleSetKeyCannotWipeNewGeneration verifies that a
// pre-restage scan begun for generation S1 cannot overwrite or wipe usedSeq or
// cached shapes populated for a newer generation S2 once restaging occurs
// mid-scan.
func TestMySQLBgWriteIndex_StaleSetKeyCannotWipeNewGeneration(t *testing.T) {
	sqlText := "INSERT INTO audit_log(msg, ts) VALUES ('ok', NOW(6))"
	k, ok := BgWriteQueryShapeKeyForTest(sqlText)
	if !ok {
		t.Fatalf("BgWriteQueryShapeKeyForTest returned ok=false for %q", sqlText)
	}
	oldMock := &models.Mock{
		Kind: models.MySQL,
		Name: "bg-old",
		Spec: models.MockSpec{
			Metadata: map[string]string{"scope": "startup"},
			MySQLRequests: []mysql.Request{{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 1}, Type: comQuery},
				Message: &mysql.QueryPacket{Query: sqlText},
			}},
		},
	}
	newMock := &models.Mock{
		Kind: models.MySQL,
		Name: "bg-new",
		Spec: models.MockSpec{
			Metadata: map[string]string{"scope": "startup"},
			MySQLRequests: []mysql.Request{{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 1}, Type: comQuery},
				Message: &mysql.QueryPacket{Query: sqlText},
			}},
		},
	}

	var idx mysqlBgWriteIndex
	db := &restagingBgMockDb{mock: oldMock}
	db.gen.Store(1)
	db.onScan = func() {
		// Simulate a concurrent restage to generation 2 that already populated
		// usedSeq and cached shapes for S2 while S1's scan was in flight.
		db.gen.Store(2)
		idx.mu.Lock()
		idx.setKey = 2
		idx.usedSeq = map[string]uint64{"bg-new": 7}
		idx.nextSeq = 7
		idx.byShape = map[mysqlBgWriteShapeKey][]*models.Mock{k.key: {newMock}}
		idx.shapeLoaded = map[mysqlBgWriteShapeKey]bool{k.key: true}
		idx.hasShapeCache = map[mysqlBgWriteShapeKey]bool{k.key: true}
		idx.mu.Unlock()
	}

	// Run all three lazy scan entry points with S1->S2 restage mid-scan.
	for _, fn := range []func(){
		func() { _, _ = idx.shapeEntriesFor(context.Background(), db, nil, k.key) },
		func() { _ = idx.wordSkeletonsFor(context.Background(), db, nil, k.key) },
		func() { _ = idx.hasShape(context.Background(), db, nil, k.key) },
	} {
		db.gen.Store(1)
		idx.mu.Lock()
		idx.resetLocked()
		idx.mu.Unlock()
		fn()
		idx.mu.Lock()
		gotSetKey := idx.setKey
		gotSeq := idx.usedSeq["bg-new"]
		gotList := idx.byShape[k.key]
		idx.mu.Unlock()
		if gotSetKey != 2 {
			t.Fatalf("stale S1 scan overwrote setKey: got %d, want 2", gotSetKey)
		}
		if gotSeq != 7 {
			t.Fatalf("stale S1 scan wiped S2 usedSeq: got %d, want 7", gotSeq)
		}
		if len(gotList) != 1 || gotList[0].Name != "bg-new" {
			t.Fatalf("stale S1 scan overwrote S2 cached entries: got %v, want [bg-new]", gotList)
		}
	}
}
