package proxy

import (
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestExactBorderCache_TenThousandOutsideReusesAcrossBordersAndRespectsSpendsAndOrder(t *testing.T) {
	const totalOutside = 10000
	base := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)

	unfiltered := make([]*models.Mock, 0, totalOutside)
	poolNames := make([]string, 0, totalOutside)
	for i := 0; i < totalOutside; i++ {
		ts := base.Add(time.Duration(i) * time.Millisecond)
		name := fmt.Sprintf("outside-%05d", i)
		mk := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP2,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(100 * time.Microsecond),
				HTTP2Req: &models.HTTP2Req{
					Method: "GET",
					URL:    fmt.Sprintf("/items/%d", i),
				},
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:  models.LifetimeSession,
				SortOrder: int64(i + 1),
			},
		}
		mk.MarkPooled()
		unfiltered = append(unfiltered, mk)
		poolNames = append(poolNames, name)
	}

	ownMocks := make([]*models.Mock, 20)
	for i := range ownMocks {
		ts := base.Add(time.Duration(totalOutside+100+i*10) * time.Millisecond)
		ownMocks[i] = &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP2,
			Name:    fmt.Sprintf("own-test-%02d", i+1),
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(100 * time.Microsecond),
				HTTP2Req: &models.HTTP2Req{
					Method: "GET",
					URL:    fmt.Sprintf("/own/%d", i+1),
				},
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:   models.LifetimePerTest,
				IsFiltered: true,
				SortOrder:  int64(totalOutside + 100 + i),
			},
		}
	}

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(ownMocks, unfiltered, models.BaseTime, base.Add(time.Hour))
	mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
	mm.ServeExactPool("p0", poolNames)

	// Warm border 1 (gap + test 1).
	gap0, err := mm.GetUnFilteredMocksByKind(models.HTTP2)
	if err != nil || len(gap0) != totalOutside {
		t.Fatalf("gap 0 GetUnFilteredMocksByKind: len=%d err=%v, want %d", len(gap0), err, totalOutside)
	}
	mm.ServeExactTestPreSend("test-1", []*models.Mock{ownMocks[0]}, nil, false, nil, nil)
	mm.ReleaseExactTest("test-1", time.Now().Add(-time.Millisecond))
	gotPerTest, err := mm.GetFilteredMocksByKind(models.HTTP2)
	if err != nil || len(gotPerTest) != 1 || gotPerTest[0].Name != ownMocks[0].Name {
		t.Fatalf("test-1 GetFilteredMocksByKind: len=%d err=%v", len(gotPerTest), err)
	}
	gotSess, err := mm.GetUnFilteredMocksByKind(models.HTTP2)
	if err != nil || len(gotSess) != totalOutside {
		t.Fatalf("test-1 GetUnFilteredMocksByKind: len=%d err=%v, want %d", len(gotSess), err, totalOutside)
	}

	// Borders 2..20 must reuse the cross-view shown/union/backgroundOrder caches
	// with zero additional extraLocked builds.
	buildsBefore := ShownBuilds()
	for i := 1; i < len(ownMocks); i++ {
		mm.ServeExactPool("p0", poolNames)
		g, err := mm.GetUnFilteredMocksByKind(models.HTTP2)
		if err != nil || len(g) != totalOutside {
			t.Fatalf("gap %d GetUnFilteredMocksByKind: len=%d err=%v", i, len(g), err)
		}
		testID := fmt.Sprintf("test-%d", i+1)
		mm.ServeExactTestPreSend(testID, []*models.Mock{ownMocks[i]}, nil, false, nil, nil)
		mm.ReleaseExactTest(testID, time.Now().Add(-time.Millisecond))

		pt, err := mm.GetFilteredMocksByKind(models.HTTP2)
		if err != nil || len(pt) != 1 || pt[0].Name != ownMocks[i].Name {
			t.Fatalf("%s GetFilteredMocksByKind: len=%d err=%v", testID, len(pt), err)
		}
		sess, err := mm.GetUnFilteredMocksByKind(models.HTTP2)
		if err != nil || len(sess) != totalOutside {
			t.Fatalf("%s GetUnFilteredMocksByKind: len=%d err=%v", testID, len(sess), err)
		}
	}
	if delta := ShownBuilds() - buildsBefore; delta != 0 {
		t.Fatalf("borders 2..20 triggered %d shown builds; want 0 (cross-view reuse)", delta)
	}

	// Oracle parity with tierReadsWalk after spending and marking outside
	// recordings used: spends and order changes must take effect immediately.
	spentName := poolNames[1]
	mm.ServeExactPool("p0", poolNames)
	mm.UpdateUnFilteredMock(unfiltered[0], unfiltered[0])
	mm.DeleteUnFilteredMock(*unfiltered[1])
	mm.MarkMockAsUsed(*unfiltered[2])

	gotPool, err := mm.GetUnFilteredMocksByKind(models.HTTP2)
	if err != nil {
		t.Fatalf("GetUnFilteredMocksByKind after used/spent: %v", err)
	}
	tierReadsWalk.Store(true)
	wantPool, err := mm.GetUnFilteredMocksByKind(models.HTTP2)
	tierReadsWalk.Store(false)
	if err != nil {
		t.Fatalf("tierReadsWalk GetUnFilteredMocksByKind: %v", err)
	}
	if len(gotPool) != len(wantPool) {
		t.Fatalf("pool len mismatch vs oracle: got %d want %d", len(gotPool), len(wantPool))
	}
	for i := range wantPool {
		if gotPool[i].Name != wantPool[i].Name {
			t.Fatalf("pool[%d] = %s, want %s (spent=%s)", i, gotPool[i].Name, wantPool[i].Name, spentName)
		}
	}
	for _, mk := range gotPool {
		if mk.Name == spentName {
			t.Fatalf("spent recording %s still returned in pool", spentName)
		}
	}
	outPool, _, ok := mm.OutsideTestPool(models.HTTP2)
	if !ok || len(outPool) != len(wantPool) {
		t.Fatalf("OutsideTestPool: ok=%v len=%d want %d", ok, len(outPool), len(wantPool))
	}
	tierReadsWalk.Store(true)
	wantOutPool, _, ok2 := mm.OutsideTestPool(models.HTTP2)
	tierReadsWalk.Store(false)
	if !ok2 || len(wantOutPool) != len(outPool) {
		t.Fatalf("tierReadsWalk OutsideTestPool: ok=%v len=%d want %d", ok2, len(wantOutPool), len(outPool))
	}
	for i := range wantOutPool {
		if outPool[i].Name != wantOutPool[i].Name {
			t.Fatalf("OutsideTestPool[%d] = %s, want %s", i, outPool[i].Name, wantOutPool[i].Name)
		}
	}

	// Verify list-ordered kind (MySQL) moves used outside recording to the tail
	// immediately even after cross-view caching warmed the pool.
	sqlMocks := make([]*models.Mock, 3)
	sqlNames := make([]string, 3)
	for i := range sqlMocks {
		ts := base.Add(time.Duration(i+1) * time.Second)
		sqlNames[i] = fmt.Sprintf("sql-pool-%d", i)
		sqlMocks[i] = &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    sqlNames[i],
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:  models.LifetimeSession,
				SortOrder: int64(i + 1),
			},
		}
		sqlMocks[i].MarkPooled()
	}
	mmSQL := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mmSQL.Close)
	mmSQL.SetMocksWithWindow(nil, sqlMocks, models.BaseTime, base.Add(time.Hour))
	mmSQL.ServeExactBackground(models.RecordedWithS12Routing, sqlNames, nil)
	mmSQL.ServeExactPool("sql-p0", sqlNames)
	// Warm the cross-view cache before marking sql-pool-0 used.
	warmSQL, err := mmSQL.GetUnFilteredMocksByKind(models.MySQL)
	if err != nil || len(warmSQL) != 3 || warmSQL[0].Name != "sql-pool-0" {
		t.Fatalf("warm MySQL pool: len=%d err=%v", len(warmSQL), err)
	}
	if !mmSQL.MarkMockAsUsed(*sqlMocks[0]) {
		t.Fatal("MarkMockAsUsed(sql-pool-0) failed")
	}
	afterSQL, err := mmSQL.GetUnFilteredMocksByKind(models.MySQL)
	if err != nil || len(afterSQL) != 3 {
		t.Fatalf("after-used MySQL pool: len=%d err=%v", len(afterSQL), err)
	}
	tierReadsWalk.Store(true)
	wantSQL, err := mmSQL.GetUnFilteredMocksByKind(models.MySQL)
	tierReadsWalk.Store(false)
	if err != nil || len(wantSQL) != 3 {
		t.Fatalf("oracle MySQL pool: len=%d err=%v", len(wantSQL), err)
	}
	for i := range wantSQL {
		if afterSQL[i].Name != wantSQL[i].Name {
			t.Fatalf("MySQL pool[%d] = %s, want %s", i, afterSQL[i].Name, wantSQL[i].Name)
		}
	}
	if afterSQL[2].Name != "sql-pool-0" {
		t.Fatalf("expected used MySQL recording sql-pool-0 to move last, got %v", verifyNames(afterSQL))
	}
}

func TestExactBorderCache_BackgroundOrderAndPerTestOracleParity(t *testing.T) {
	base := time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC)
	mk := func(name string, kind models.Kind, lt models.Lifetime, at time.Time, order int64, proto bool) *models.Mock {
		m := &models.Mock{
			Version: models.GetVersion(),
			Kind:    kind,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:   lt,
				IsFiltered: lt == models.LifetimePerTest,
				SortOrder:  order,
			},
		}
		if proto {
			m.Spec.Metadata = map[string]string{"type": "config"}
		}
		m.MarkPooled()
		return m
	}

	mProto := mk("proto-0", models.HTTP2, models.LifetimeSession, base.Add(1*time.Second), 1, true)
	mPoolLate := mk("pool-late", models.HTTP2, models.LifetimeSession, base.Add(5*time.Second), 2, false)
	mPoolEarly := mk("pool-early", models.HTTP2, models.LifetimeSession, base.Add(2*time.Second), 3, false)
	mWorker1 := mk("worker-1", models.HTTP2, models.LifetimeSession, base.Add(4*time.Second), 4, false)
	mWorker0 := mk("worker-0", models.HTTP2, models.LifetimeSession, base.Add(6*time.Second), 5, false)
	mOwnT1 := mk("own-t1", models.HTTP2, models.LifetimePerTest, base.Add(10*time.Second), 6, false)
	mOwnT2 := mk("own-t2", models.HTTP2, models.LifetimePerTest, base.Add(20*time.Second), 7, false)
	mSessOwn := mk("sess-own-t2", models.HTTP2, models.LifetimeSession, base.Add(21*time.Second), 8, false)

	poolNames := []string{mPoolLate.Name, mPoolEarly.Name}
	workerNames := []string{mWorker0.Name, mWorker1.Name}

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(
		[]*models.Mock{mOwnT1, mOwnT2},
		[]*models.Mock{mProto, mPoolLate, mPoolEarly, mWorker1, mWorker0, mSessOwn},
		models.BaseTime,
		base.Add(time.Hour),
	)
	mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, workerNames)
	mm.ServeExactWorker(workerNames)

	checkAll := func(label string) {
		t.Helper()
		reads := []struct {
			name string
			fn   func() ([]*models.Mock, error)
		}{
			{"GetFilteredMocks", mm.GetFilteredMocks},
			{"GetFilteredMocksByKind", func() ([]*models.Mock, error) { return mm.GetFilteredMocksByKind(models.HTTP2) }},
			{"GetUnFilteredMocks", mm.GetUnFilteredMocks},
			{"GetUnFilteredMocksByKind", func() ([]*models.Mock, error) { return mm.GetUnFilteredMocksByKind(models.HTTP2) }},
			{"GetSessionMocks", mm.GetSessionMocks},
			{"GetStartupMocks", mm.GetStartupMocks},
		}
		for _, r := range reads {
			got, err := r.fn()
			if err != nil {
				t.Fatalf("%s %s err: %v", label, r.name, err)
			}
			tierReadsWalk.Store(true)
			want, err := r.fn()
			tierReadsWalk.Store(false)
			if err != nil {
				t.Fatalf("%s %s oracle err: %v", label, r.name, err)
			}
			if len(got) != len(want) {
				t.Fatalf("%s %s len=%d want %d (got=%v want=%v)", label, r.name, len(got), len(want), verifyNames(got), verifyNames(want))
			}
			for i := range want {
				if got[i].Name != want[i].Name {
					t.Fatalf("%s %s[%d]=%s want %s (got=%v want=%v)", label, r.name, i, got[i].Name, want[i].Name, verifyNames(got), verifyNames(want))
				}
			}
		}
	}

	mm.ServeExactPool("p0", poolNames)
	checkAll("boot-pool")

	mm.ServeExactTest("test-1", []*models.Mock{mOwnT1})
	checkAll("test-1-fresh")

	// Spend a worker recording in test-1 and verify parity immediately.
	mm.MarkMockAsUsed(*mWorker0)
	checkAll("test-1-after-worker-spend")

	// Gap + test-2 with a session-owned mock (prefix non-empty in reusable!).
	mm.ServeExactPool("p0", poolNames)
	mm.UpdateUnFilteredMock(mPoolEarly, mPoolEarly)
	checkAll("gap-after-used")

	mm.ServeExactTest("test-2", []*models.Mock{mOwnT2, mSessOwn})
	checkAll("test-2-with-session-own")

	// Test owning a mock that is also in the pool must trigger excludesFromBase
	// and never duplicate or leak the pool copy.
	mm.ServeExactTest("test-3", []*models.Mock{mPoolLate})
	checkAll("test-3-owns-pool-mock")
}
