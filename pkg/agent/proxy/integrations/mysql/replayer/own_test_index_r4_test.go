package replayer

import (
	"context"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

type partialAppStartMySQLDb struct {
	integrations.MockMemDb
	recGen      uint64
	p0          *models.Mock
	t2          *models.Mock
	kept        map[any]any
	p0Loads     int
	reqOnlyKind int
	reqOnlyAll  int
	fullAll     int
}

func (d *partialAppStartMySQLDb) RecordedSetGen() uint64 { return d.recGen }
func (d *partialAppStartMySQLDb) Keep(slot any, build func() any) (any, bool) {
	if d.kept == nil {
		d.kept = make(map[any]any)
	}
	if v, ok := d.kept[slot]; ok {
		return v, true
	}
	v := build()
	d.kept[slot] = v
	return v, true
}
func (d *partialAppStartMySQLDb) WhenRestaged(func()) func() { return func() {} }
func (d *partialAppStartMySQLDb) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	return nil, nil
}
func (d *partialAppStartMySQLDb) GetStartupMocks() ([]*models.Mock, error) {
	return []*models.Mock{d.p0}, nil
}
func (d *partialAppStartMySQLDb) GetSessionScopedMocks() ([]*models.Mock, error) {
	return nil, nil
}
func (d *partialAppStartMySQLDb) RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if kind == models.MySQL && d.p0 != nil {
		visit(d.p0.Name, func() (*models.Mock, error) {
			d.p0Loads++
			return d.p0, nil
		})
	}
	// Simulates app-start RangeRecordedSet hiding Test 2 -> whole=false.
	return false, nil
}
func (d *partialAppStartMySQLDb) RangeRecordedSetRequestsOnly(_ integrations.MockMemDb, kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	d.reqOnlyKind++
	if kind == models.MySQL && d.p0 != nil {
		visit(d.p0.Name, func() (*models.Mock, error) {
			d.p0Loads++
			return d.p0, nil
		})
	}
	// Also simulate a disk-hidden later mock returning (nil, nil) so we prove
	// seenRangeNames does NOT suppress it before RangeAllRecordedSetRequestsOnly.
	if kind == models.MySQL && d.t2 != nil {
		visit(d.t2.Name, func() (*models.Mock, error) { return nil, nil })
	}
	return false, nil
}
func (d *partialAppStartMySQLDb) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	d.fullAll++
	for _, mk := range []*models.Mock{d.p0, d.t2} {
		cur := mk
		if cur != nil && !visit(cur.Name, func() (*models.Mock, error) {
			if cur == d.p0 {
				d.p0Loads++
			}
			return cur, nil
		}) {
			break
		}
	}
	return true, nil
}
func (d *partialAppStartMySQLDb) RangeAllRecordedSetRequestsOnly(_ integrations.MockMemDb, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	d.reqOnlyAll++
	for _, mk := range []*models.Mock{d.p0, d.t2} {
		cur := mk
		if cur != nil && !visit(cur.Name, func() (*models.Mock, error) {
			if cur == d.p0 {
				d.p0Loads++
			}
			return cur, nil
		}) {
			break
		}
	}
	return true, nil
}

func makeMySQLQueryMockForR4(name, q string) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks"},
			MySQLRequests: []mysql.Request{{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(q) + 1)}, Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Command: 0x03, Query: q},
			}},
		},
	}
}

// TestAppStartMySQLOwnTestIndexIncludesTest2OnDiskSet proves that when
// RangeRecordedSet returns whole=false at app start (because Test 2 is hidden),
// loadMySQLSetExactLookup falls back to RangeAllRecordedSetRequestsOnly so
// Test 2's MySQL recordings are indexed and never lost for Test 1.
func TestAppStartMySQLOwnTestIndexIncludesTest2OnDiskSet(t *testing.T) {
	p0 := makeMySQLQueryMockForR4("mysql-p0", "SELECT val FROM boot_cfg WHERE k = 'a'")
	t2 := makeMySQLQueryMockForR4("mysql-t2", "SELECT val FROM orders WHERE id = 9999")
	db := &partialAppStartMySQLDb{recGen: 11, p0: p0, t2: t2}

	lookup := loadMySQLSetExactLookup(db)
	rkT2, ok := mysqlRecordedCallKey(t2)
	if !ok {
		t.Fatal("failed to compute mysqlRecordedCallKey for t2")
	}
	if _, found := lookup.keys[rkT2]; !found {
		t.Fatalf("Test 2 MySQL recording missing from loadMySQLSetExactLookup built at app start (whole=false must fall back to RangeAllRecordedSetRequestsOnly)")
	}
	if db.reqOnlyAll != 1 || db.fullAll != 0 {
		t.Fatalf("expected RequestsOnly all-set fallback (reqOnlyAll=%d fullAll=%d)", db.reqOnlyAll, db.fullAll)
	}
	if db.p0Loads != 1 {
		t.Fatalf("expected Pause-0 mock to be loaded ONCE across partial + all-set fallback, got %d", db.p0Loads)
	}
}

// TestAppStartMySQLAllFourIndexFallbacksUseRequestsOnlyAndSkipSeen verifies
// that collectMySQLSetWriteCols, loadMySQLSolePeerRows, and
// mysqlBgWriteIndex.ensureBuilt all fall back to RangeAllRecordedSetRequestsOnly
// when RangeRecordedSetRequestsOnly hides later mocks (whole=false), index the
// hidden Test 2 / Pause 1 writes, and never double-load already-seen Pause-0 mocks.
func TestAppStartMySQLAllFourIndexFallbacksUseRequestsOnlyAndSkipSeen(t *testing.T) {
	p0 := makeMySQLQueryMockForR4("mysql-p0-ins", "INSERT INTO audit_log (actor, msg) VALUES ('boot', 'started')")
	p0.Spec.Metadata["scope"] = "startup"
	p0.Spec.MySQLResponses = []mysql.Response{{
		Header:  &mysql.PacketInfo{Type: "OK"},
		Message: &mysql.OKPacket{AffectedRows: 1},
	}}
	p1 := makeMySQLQueryMockForR4("mysql-p1-ins", "INSERT INTO audit_log (actor, msg) VALUES ('worker', 'tick-2')")
	p1.Spec.Metadata["scope"] = "worker"
	p1.Spec.MySQLResponses = []mysql.Response{{
		Header:  &mysql.PacketInfo{Type: "OK"},
		Message: &mysql.OKPacket{AffectedRows: 1},
	}}

	t.Run("collectMySQLSetWriteCols", func(t *testing.T) {
		db := &partialAppStartMySQLDb{recGen: 21, p0: p0, t2: p1}
		byShape, _, _, _, ok := collectMySQLSetWriteCols(db, nil)
		if !ok || len(byShape) == 0 {
			t.Fatalf("collectMySQLSetWriteCols ok=%v shapes=%d; want non-empty", ok, len(byShape))
		}
		totalVals := 0
		for _, cols := range byShape {
			if len(cols) > 0 {
				totalVals += len(cols[0])
			}
		}
		if totalVals < 2 {
			t.Fatalf("collectMySQLSetWriteCols missing hidden write: totalVals=%d want >= 2", totalVals)
		}
		if db.reqOnlyAll != 1 || db.fullAll != 0 || db.p0Loads != 1 {
			t.Fatalf("collectMySQLSetWriteCols counters reqOnlyAll=%d fullAll=%d p0Loads=%d; want 1/0/1", db.reqOnlyAll, db.fullAll, db.p0Loads)
		}
	})

	t.Run("loadMySQLSolePeerRows", func(t *testing.T) {
		db := &partialAppStartMySQLDb{recGen: 22, p0: p0, t2: p1}
		rows := loadMySQLSolePeerRows(db)
		foundP1 := false
		for _, list := range rows {
			for _, r := range list {
				if r.mockName == p1.Name {
					foundP1 = true
				}
			}
		}
		if !foundP1 {
			t.Fatalf("loadMySQLSolePeerRows missing hidden write %q", p1.Name)
		}
		if db.reqOnlyAll != 1 || db.fullAll != 0 || db.p0Loads != 1 {
			t.Fatalf("loadMySQLSolePeerRows counters reqOnlyAll=%d fullAll=%d p0Loads=%d; want 1/0/1", db.reqOnlyAll, db.fullAll, db.p0Loads)
		}
	})

	t.Run("mysqlBgWriteIndex", func(t *testing.T) {
		db := &partialAppStartMySQLDb{recGen: 23, p0: p0, t2: p1}
		idx := &mysqlBgWriteIndex{}
		byShape := idx.ensureBuilt(context.Background(), db, nil)
		foundP1 := false
		for _, list := range byShape {
			for _, m := range list {
				if m != nil && m.Name == p1.Name {
					foundP1 = true
				}
			}
		}
		if !foundP1 {
			t.Fatalf("mysqlBgWriteIndex.ensureBuilt missing hidden write %q", p1.Name)
		}
		if db.reqOnlyAll != 1 || db.fullAll != 0 || db.p0Loads != 1 {
			t.Fatalf("mysqlBgWriteIndex counters reqOnlyAll=%d fullAll=%d p0Loads=%d; want 1/0/1", db.reqOnlyAll, db.fullAll, db.p0Loads)
		}
	})
}
