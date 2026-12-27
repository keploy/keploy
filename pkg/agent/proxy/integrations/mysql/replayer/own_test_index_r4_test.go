package replayer

import (
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

type partialAppStartMySQLDb struct {
	integrations.MockMemDb
	recGen uint64
	p0     *models.Mock
	t2     *models.Mock
	kept   map[any]any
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
		visit(d.p0.Name, func() (*models.Mock, error) { return d.p0, nil })
	}
	// Simulates app-start RangeRecordedSet hiding Test 2 -> whole=false.
	return false, nil
}
func (d *partialAppStartMySQLDb) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	for _, mk := range []*models.Mock{d.p0, d.t2} {
		cur := mk
		if cur != nil && !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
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
// loadMySQLSetExactLookup falls back to RangeAllRecordedSet so Test 2's MySQL
// recordings are indexed and never lost for Test 1.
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
		t.Fatalf("Test 2 MySQL recording missing from loadMySQLSetExactLookup built at app start (whole=false must fall back to RangeAllRecordedSet)")
	}
}
