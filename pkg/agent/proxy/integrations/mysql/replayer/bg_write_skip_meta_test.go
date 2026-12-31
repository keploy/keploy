package replayer_test

import (
	"context"
	"fmt"
	"math/rand"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func mkBgSkipMetaMySQLWriteMock(name, sqlText string, ts time.Time, scope string, perTest bool) *models.Mock {
	m := mkDiskStoreQueryMock(name, "shop", sqlText, "ok", ts)
	m.Spec.MySQLResponses = []mysql.Response{
		{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{
					Header: &mysql.Header{PayloadLength: 7, SequenceID: 1},
					Type:   "OK_PACKET",
				},
				Message: &mysql.OKPacket{AffectedRows: 1, LastInsertID: 0},
			},
		},
	}
	if scope != "" {
		m.Spec.Metadata["scope"] = scope
	}
	if perTest {
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.IsFiltered = true
		m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
	} else {
		m.TestModeInfo.Lifetime = models.LifetimeSession
		m.TestModeInfo.IsFiltered = false
		m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
	}
	return m
}

func wireBgSkipMetaMySQLDiskMode(t *testing.T, mocks []*models.Mock, windows []models.TestWindow, w1Start time.Time, startupNames []string, withFiltered bool) (*proxy.DiskMocks, *proxy.MockManager, []string) {
	t.Helper()
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(32 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	ob := integrations.NewOriginIndexBuilder()
	poolNames := make([]string, 0, len(mocks))
	for _, m := range mocks {
		ob.AddMock(m, m.Name)
		if err := disk.Add(m.DeepCopy()); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
		poolNames = append(poolNames, m.Name)
	}
	originSnap := ob.Freeze()
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, true, w1Start, zap.NewNop())
	if err != nil {
		t.Fatalf("NewExactPoolWindow: %v", err)
	}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ArmSetFence()
	mm.SetExactMatching(true)
	mm.SeedStartupCutoff(w1Start)
	mm.SeedRecordedWindows(windows)
	mm.SetExactPoolWindow(pw)
	mm.SetPrebuiltOriginIndex(func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
		return originSnap, integrations.PrebuiltOriginIndexReady
	})
	mm.SeedBackgroundRecordingsWithStartupOwned(nil, nil)
	mm.SetExplicitWorkerStartupMocks(startupNames)
	mm.SetRecordedOfKindPinned(disk.RangePinnedKind)
	if withFiltered {
		mm.SetAppStartRecordingSource(disk.RangeKeys)
		mm.SetRecordedByKeysFilteredRequestsOnly(disk.RangeKeysFilteredRequestsOnly)
		mm.SetRecordedOfKindFiltered(disk.RangeKindFiltered)
	}
	mm.SetRecordedOfKindRequestsOnly(disk.RangeKindRequestsOnly)
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		return disk.RangeAll(visit)
	})
	mm.SetRecordedAllRequestsOnly(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		return disk.RangeAllRequestsOnly(visit)
	})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, w1Start.Add(2*time.Hour))
	mm.ServeExactBackground(models.RecordedWithS12Routing, startupNames, nil)
	mm.SetPoolNames(poolNames)
	mm.ServeExactPool(models.PoolKeyNone, poolNames)
	return disk, mm, poolNames
}

func wireBgSkipMetaMySQLDisk(t *testing.T, mocks []*models.Mock, windows []models.TestWindow, w1Start time.Time, startupNames []string) (*proxy.DiskMocks, *proxy.MockManager, []string) {
	return wireBgSkipMetaMySQLDiskMode(t, mocks, windows, w1Start, startupNames, true)
}

// TestMySQLBgWriteIndex_SkipMeta_ParityAndCacheKey verifies:
//   - Filtered skipMeta walk matches unfiltered walk across in-window writes,
//     outside writes, explicit Metadata["scope"]="startup"|"worker" in-window
//     writes, and zero-timestamp mocks (50 random rounds).
//   - Reopening the same test on the same staging never uses stale entries.
func TestMySQLBgWriteIndex_SkipMeta_ParityAndCacheKey(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	w1Start := base.Add(10 * time.Minute)
	w1End := w1Start.Add(5 * time.Minute)
	windows := []models.TestWindow{{TestCase: "t1", Start: w1Start, End: w1End}}

	rng := rand.New(rand.NewSource(164211))
	for round := 0; round < 50; round++ {
		var mocks []*models.Mock
		var startupNames []string
		bg := mkBgSkipMetaMySQLWriteMock(fmt.Sprintf("bg-%02d", round), "INSERT INTO audit_log(kind,msg) VALUES ('bg','heartbeat pulse ok')", base.Add(time.Second), "", false)
		mocks = append(mocks, bg)
		startupNames = append(startupNames, bg.Name)
		if round%2 == 0 {
			inScope := mkBgSkipMetaMySQLWriteMock(fmt.Sprintf("sc-%02d", round), "INSERT INTO audit_log(kind,msg) VALUES ('bg','worker flush done')", w1Start.Add(2*time.Second), "worker", false)
			mocks = append(mocks, inScope)
		}
		if round%3 == 0 {
			zeroTS := mkBgSkipMetaMySQLWriteMock(fmt.Sprintf("zt-%02d", round), "INSERT INTO audit_log(kind,msg) VALUES ('bg','zero timestamp entry')", time.Time{}, "", true)
			mocks = append(mocks, zeroTS)
		}
		own := mkBgSkipMetaMySQLWriteMock(fmt.Sprintf("own-%02d", round), fmt.Sprintf("INSERT INTO audit_log(kind,msg) VALUES ('own','customer order %d')", rng.Intn(1000)), w1Start.Add(5*time.Second), "", true)
		mocks = append(mocks, own)

		_, diskMM, poolNames := wireBgSkipMetaMySQLDiskMode(t, mocks, windows, w1Start, startupNames, true)
		diskMM.ServeExactTest("t1", []*models.Mock{own.DeepCopy()})

		// Controlled A/B unfiltered reference: identical disk + ExactPoolWindow,
		// WITHOUT SetRecordedOfKindFiltered so ensureBuilt runs the full unfiltered walk.
		_, refMM, _ := wireBgSkipMetaMySQLDiskMode(t, mocks, windows, w1Start, startupNames, false)
		refMM.ServeExactTest("t1", []*models.Mock{own.DeepCopy()})

		dcD := &wire.DecodeContext{Database: "shop", Username: "app"}
		dcR := &wire.DecodeContext{Database: "shop", Username: "app"}
		for _, sql := range []string{
			"INSERT INTO audit_log(kind,msg) VALUES ('own','customer order 77777')",
			"INSERT INTO audit_log(kind,msg) VALUES ('bg','heartbeat pulse ok')",
			"INSERT INTO audit_log(kind,msg) VALUES ('bg','worker flush done')",
		} {
			req := mkDiskStoreQueryReq(sql)
			respD, okD, missD, errD := replayer.MatchForTest(ctx, logger, req, diskMM, dcD)
			respR, okR, missR, errR := replayer.MatchForTest(ctx, logger, req, refMM, dcR)
			if errD != nil || errR != nil {
				t.Fatalf("round %d sql=%q errors: disk=%v ref=%v", round, sql, errD, errR)
			}
			if okD != okR {
				t.Fatalf("round %d sql=%q parity mismatch: disk=%v(miss=%q resp=%+v) ref=%v(miss=%q resp=%+v)", round, sql, okD, missD, respD, okR, missR, respR)
			}
		}
		// Row 11: same test opened a 2nd time (--retry-passing-test) still answers cleanly.
		diskMM.ServeExactPool("gap1", poolNames)
		diskMM.ServeExactTest("t1", []*models.Mock{own.DeepCopy()})
		reqRetry := mkDiskStoreQueryReq("INSERT INTO audit_log(kind,msg) VALUES ('own','customer order 88888')")
		_, okRetry, _, errRetry := replayer.MatchForTest(ctx, logger, reqRetry, diskMM, &wire.DecodeContext{Database: "shop", Username: "app"})
		if errRetry != nil || !okRetry {
			t.Fatalf("round %d retry-same-test failed: ok=%v err=%v", round, okRetry, errRetry)
		}
	}
}

// TestMySQLBgWriteIndex_SkipMeta_30k_200Concurrent_Race verifies that 200
// concurrent callers under -race through replayer.MatchForTest on 30,000 MySQL
// mocks (1 startup mock + 29,999 in-window mocks) trigger only 1 disk load in
// mysqlBgWriteIndex.ensureBuilt via RangeKindFiltered skipMeta.
func TestMySQLBgWriteIndex_SkipMeta_30k_200Concurrent_Race(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	w1Start := base.Add(10 * time.Minute)
	w1End := w1Start.Add(10 * time.Minute)
	windows := []models.TestWindow{{TestCase: "t1", Start: w1Start, End: w1End}}

	const totalMocks = 30000
	mocks := make([]*models.Mock, 0, totalMocks)
	var ownMocks []*models.Mock
	startMock := mkBgSkipMetaMySQLWriteMock("mysql-start-0", "INSERT INTO boot_events(msg) VALUES ('app started ok')", base.Add(time.Second), "", false)
	mocks = append(mocks, startMock)
	for i := 1; i < totalMocks; i++ {
		ts := w1Start.Add(time.Duration(i) * time.Microsecond)
		var m *models.Mock
		if i <= 100 {
			m = mkBgSkipMetaMySQLWriteMock(
				fmt.Sprintf("mysql-own-w-%03d", i),
				fmt.Sprintf("INSERT INTO orders(cust,amount,span,ip) VALUES ('cust-%03d','123.45','1 day','10.0.0.%d')", i, i%250),
				ts, "", true,
			)
			ownMocks = append(ownMocks, m.DeepCopy())
		} else {
			m = mkDiskStoreQueryMock(
				fmt.Sprintf("mysql-inwin-%05d", i),
				"shop",
				fmt.Sprintf("SELECT v FROM tbl_%03d WHERE k = 'k-%05d'", i%200, i),
				fmt.Sprintf("val-%05d", i),
				ts,
			)
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.IsFiltered = true
			if i <= 200 {
				ownMocks = append(ownMocks, m.DeepCopy())
			}
		}
		mocks = append(mocks, m)
	}

	disk, mm, _ := wireBgSkipMetaMySQLDisk(t, mocks, windows, w1Start, []string{"mysql-start-0"})
	// Measure exact DiskMocks.DiskLoads() performed by loaders emitted from
	// RangeKeysFilteredRequestsOnly and RangeKindFiltered across 200
	// concurrent callers.
	var keyedDiskLoads atomic.Int64
	var filteredDiskLoads atomic.Int64
	mm.SetAppStartRecordingSource(disk.RangeKeys)
	mm.SetRecordedByKeysFilteredRequestsOnly(func(kind models.Kind, keys []string, skipMeta func(proxy.OffHeapEntryMeta) bool, visit func(name string, reqTsNano int64, load func() (*models.Mock, error)) bool) error {
		return disk.RangeKeysFilteredRequestsOnly(kind, keys, skipMeta, func(name string, reqTsNano int64, load func() (*models.Mock, error)) bool {
			return visit(name, reqTsNano, func() (*models.Mock, error) {
				before := disk.DiskLoads()
				m, err := load()
				keyedDiskLoads.Add(disk.DiskLoads() - before)
				return m, err
			})
		})
	})
	mm.SetRecordedOfKindFiltered(func(kind models.Kind, requestsOnly bool, skipMeta func(proxy.OffHeapEntryMeta) bool, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
		return disk.RangeKindFiltered(kind, requestsOnly, skipMeta, func(name string, load func() (*models.Mock, error)) bool {
			return visit(name, func() (*models.Mock, error) {
				before := disk.DiskLoads()
				m, err := load()
				filteredDiskLoads.Add(disk.DiskLoads() - before)
				return m, err
			})
		})
	})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, w1Start.Add(2*time.Hour))
	mm.ServeExactBackground(models.RecordedWithS12Routing, []string{"mysql-start-0"}, nil)
	mm.ServeExactTest("t1", ownMocks)

	const callers = 200
	var wg sync.WaitGroup
	errCh := make(chan error, callers)
	for c := 0; c < callers; c++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			var sql string
			if id%2 == 0 {
				slot := 1 + (id / 2) // 100 distinct own writes (1..100) for 100 concurrent write callers
				sql = fmt.Sprintf("INSERT INTO orders(cust,amount,span,ip) VALUES ('cust-%03d','123.45','1 day','10.0.0.%d')", slot, slot%250)
			} else {
				slot := 101 + (id / 2) // 100 distinct own reads (101..200) for 100 concurrent read callers
				sql = fmt.Sprintf("SELECT v FROM tbl_%03d WHERE k = 'k-%05d'", slot%200, slot)
			}
			req := mkDiskStoreQueryReq(sql)
			// Each concurrent caller owns its own per-connection DecodeContext.
			connDC := &wire.DecodeContext{Database: "shop", Username: "app"}
			_, ok, miss, err := replayer.MatchForTest(ctx, logger, req, mm, connDC)
			if err != nil {
				errCh <- fmt.Errorf("caller %d err: %w", id, err)
				return
			}
			if !ok {
				errCh <- fmt.Errorf("caller %d missed sql=%q: %s", id, sql, miss)
			}
		}(c)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	gotFiltered := filteredDiskLoads.Load()
	gotKeyed := keyedDiskLoads.Load()
	if gotFiltered != 0 || gotKeyed != 0 {
		t.Fatalf("MySQL 30k x 200c matching-skeleton own writes: filteredLoads=%d keyedLoads=%d, want 0/0 (short-circuit before bg write scan!)", gotFiltered, gotKeyed)
	}
	t.Logf("MySQL 30k x 200 concurrent callers (-race): filteredLoads=%d keyedLoads=%d (vs 30,000 unfiltered)", gotFiltered, gotKeyed)
}

// TestMySQLBgWriteIndex_30kOutsideStartup_KeyedAndShortCircuit reproduces the
// 30,000 outside-window (startup/pause) MySQL pool where skipMeta alone cannot
// skip any entry:
//  1. An open test's own write matching its own fixed-word skeleton triggers
//     0 disk loads (short-circuited in mysqlBgWordSkeletonBlocksOwnWrite).
//  2. A live write carrying a DIFFERENT fixed-word skeleton (matching a
//     background write of the same SQL shape) loads ONLY the matching-shape
//     outside writes via RangeKeysFilteredRequestsOnly (<= 2 loads vs 30,000
//     full-pool loads) and blocks stealing the test's own write.
//  3. 200 concurrent callers under -race complete cleanly with O(shape) loads.
func TestMySQLBgWriteIndex_30kOutsideStartup_KeyedAndShortCircuit(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	w1Start := base.Add(10 * time.Minute)
	w1End := w1Start.Add(10 * time.Minute)
	windows := []models.TestWindow{{TestCase: "t1", Start: w1Start, End: w1End}}

	const totalOutside = 30000
	mocks := make([]*models.Mock, 0, totalOutside+102)
	startupNames := make([]string, 0, totalOutside)
	// 2 outside writes on audit_log (the shape checked in step 2; ts varies as a
	// moved clock while kind/msg stay fixed words).
	bgAudit0 := mkBgSkipMetaMySQLWriteMock("start-audit-0", "INSERT INTO audit_log(kind,msg,ts) VALUES ('bg','heartbeat pulse ok','2026-12-30T10:00:01Z')", base.Add(time.Second), "", false)
	bgAudit1 := mkBgSkipMetaMySQLWriteMock("start-audit-1", "INSERT INTO audit_log(kind,msg,ts) VALUES ('bg','heartbeat pulse ok','2026-12-30T10:00:02Z')", base.Add(2*time.Second), "", false)
	mocks = append(mocks, bgAudit0, bgAudit1)
	startupNames = append(startupNames, bgAudit0.Name, bgAudit1.Name)

	// 29,998 outside-window startup recordings (mix of SELECTs and writes on
	// unrelated tables) -- ALL strictly before w1Start so skipMeta keeps them!
	for i := 2; i < totalOutside; i++ {
		ts := base.Add(3*time.Second + time.Duration(i)*time.Microsecond)
		var m *models.Mock
		if i%3 == 0 {
			m = mkBgSkipMetaMySQLWriteMock(
				fmt.Sprintf("start-other-w-%05d", i),
				fmt.Sprintf("INSERT INTO startup_seed_%02d(k,v) VALUES ('seed-%05d','val-%05d')", i%20, i, i),
				ts, "", false,
			)
		} else {
			m = mkDiskStoreQueryMock(
				fmt.Sprintf("start-read-%05d", i),
				"shop",
				fmt.Sprintf("SELECT v FROM startup_cfg_%02d WHERE k = 'cfg-%05d'", i%20, i),
				fmt.Sprintf("cfg-val-%05d", i),
				ts,
			)
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.IsFiltered = false
		}
		mocks = append(mocks, m)
		startupNames = append(startupNames, m.Name)
	}

	// Open test t1 owns 100 own writes on orders + 1 own write on audit_log.
	ownMocks := make([]*models.Mock, 0, 101)
	ownAudit := mkBgSkipMetaMySQLWriteMock("t1-own-audit", "INSERT INTO audit_log(kind,msg,ts) VALUES ('own','customer order placed','2026-12-30T10:10:01Z')", w1Start.Add(time.Second), "", true)
	mocks = append(mocks, ownAudit)
	ownMocks = append(ownMocks, ownAudit.DeepCopy())
	for i := 1; i <= 100; i++ {
		m := mkBgSkipMetaMySQLWriteMock(
			fmt.Sprintf("t1-own-order-%03d", i),
			fmt.Sprintf("INSERT INTO orders(cust,amount,span,ip) VALUES ('cust-%03d','123.45','1 day','10.0.0.%d')", i, i%250),
			w1Start.Add(time.Duration(i+1)*time.Millisecond), "", true,
		)
		mocks = append(mocks, m)
		ownMocks = append(ownMocks, m.DeepCopy())
	}

	disk, mm, _ := wireBgSkipMetaMySQLDisk(t, mocks, windows, w1Start, startupNames)
	var keyedVisits atomic.Int64
	var keyedDiskLoads atomic.Int64
	var filteredDiskLoads atomic.Int64
	mm.SetAppStartRecordingSource(disk.RangeKeys)
	mm.SetRecordedByKeysFilteredRequestsOnly(func(kind models.Kind, keys []string, skipMeta func(proxy.OffHeapEntryMeta) bool, visit func(name string, reqTsNano int64, load func() (*models.Mock, error)) bool) error {
		return disk.RangeKeysFilteredRequestsOnly(kind, keys, skipMeta, func(name string, reqTsNano int64, load func() (*models.Mock, error)) bool {
			keyedVisits.Add(1)
			return visit(name, reqTsNano, func() (*models.Mock, error) {
				before := disk.DiskLoads()
				m, err := load()
				keyedDiskLoads.Add(disk.DiskLoads() - before)
				return m, err
			})
		})
	})
	mm.SetRecordedOfKindFiltered(func(kind models.Kind, requestsOnly bool, skipMeta func(proxy.OffHeapEntryMeta) bool, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
		return disk.RangeKindFiltered(kind, requestsOnly, skipMeta, func(name string, load func() (*models.Mock, error)) bool {
			return visit(name, func() (*models.Mock, error) {
				before := disk.DiskLoads()
				m, err := load()
				filteredDiskLoads.Add(disk.DiskLoads() - before)
				return m, err
			})
		})
	})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, w1Start.Add(2*time.Hour))
	mm.ServeExactBackground(models.RecordedWithS12Routing, startupNames, nil)
	mm.ServeExactTest("t1", ownMocks)

	// Step 1: 100 concurrent own-matching writes on orders -> 0 keyed loads, 0 full-scan loads.
	var wg sync.WaitGroup
	errCh := make(chan error, 100)
	for i := 1; i <= 100; i++ {
		wg.Add(1)
		go func(slot int) {
			defer wg.Done()
			sql := fmt.Sprintf("INSERT INTO orders(cust,amount,span,ip) VALUES ('cust-%03d','123.45','1 day','10.0.0.%d')", slot, slot%250)
			_, ok, miss, err := replayer.MatchForTest(ctx, logger, mkDiskStoreQueryReq(sql), mm, &wire.DecodeContext{Database: "shop", Username: "app"})
			if err != nil {
				errCh <- fmt.Errorf("own order %d err: %w", slot, err)
			} else if !ok {
				errCh <- fmt.Errorf("own order %d missed: %s", slot, miss)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if filteredDiskLoads.Load() != 0 || keyedDiskLoads.Load() != 0 || keyedVisits.Load() != 0 {
		t.Fatalf("Step 1 (100 own-matching writes against 30k outside mocks): filtered=%d keyed=%d visits=%d, want 0/0/0",
			filteredDiskLoads.Load(), keyedDiskLoads.Load(), keyedVisits.Load())
	}

	// Step 2: 200 concurrent conflicting-skeleton writes on audit_log (a bg
	// heartbeat with a NEW timestamp arrives during open test t1, forcing
	// mysqlBgWordSkeletonBlocksOwnWrite -> wordSkeletonsFor + pickMySQLInTestBackgroundWrite)
	// -> keyed lookup visits ONLY the 2 matching-shape outside writes (<= 4 visits,
	// 0 full-scan loads), never the other 29,998 outside-window mocks, and never
	// steals t1-own-audit!
	errCh2 := make(chan error, 200)
	liveBgBase := time.Now().UTC().Truncate(time.Second)
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			tsStr := liveBgBase.Add(-time.Duration(id) * time.Millisecond).Format(time.RFC3339Nano)
			sql := fmt.Sprintf("INSERT INTO audit_log(kind,msg,ts) VALUES ('bg','heartbeat pulse ok','%s')", tsStr)
			_, ok, miss, err := replayer.MatchForTest(ctx, logger, mkDiskStoreQueryReq(sql), mm, &wire.DecodeContext{Database: "shop", Username: "app"})
			if err != nil {
				errCh2 <- fmt.Errorf("bg write %d err: %w", id, err)
			} else if !ok {
				errCh2 <- fmt.Errorf("bg write %d missed: %s", id, miss)
			}
		}(i)
	}
	wg.Wait()
	close(errCh2)
	for err := range errCh2 {
		t.Fatal(err)
	}
	// Verify t1-own-audit is STILL unserved and answers the test's own write!
	_, okOwn, missOwn, errOwn := replayer.MatchForTest(
		ctx, logger,
		mkDiskStoreQueryReq("INSERT INTO audit_log(kind,msg,ts) VALUES ('own','customer order placed','2026-12-30T10:10:01Z')"),
		mm, &wire.DecodeContext{Database: "shop", Username: "app"},
	)
	if errOwn != nil || !okOwn {
		t.Fatalf("t1-own-audit was stolen or missed: ok=%v miss=%q err=%v", okOwn, missOwn, errOwn)
	}
	gotFiltered := filteredDiskLoads.Load()
	gotKeyed := keyedDiskLoads.Load()
	gotVisits := keyedVisits.Load()
	if gotFiltered != 0 {
		t.Fatalf("Step 2 (30k outside mocks): RangeKindFiltered full-scan loads = %d, want 0", gotFiltered)
	}
	if gotVisits == 0 || gotVisits > 4 {
		t.Fatalf("Step 2 (30k outside mocks): RangeKeysFilteredRequestsOnly visits = %d, want 1..4 (NOT 30,000!)", gotVisits)
	}
	if gotKeyed > 4 {
		t.Fatalf("Step 2 (30k outside mocks): keyedLoads=%d, want <=4 (NOT 30,000!)", gotKeyed)
	}
	t.Logf("30k outside-window MySQL startup pool x 200c (-race): filteredLoads=%d keyedVisits=%d keyedLoads=%d (vs 30,000 full-scan)", gotFiltered, gotVisits, gotKeyed)
}

func mkBgExecWriteMock(name, storedSQL string, params []mysql.Parameter, ts time.Time, scope string, perTest bool) *models.Mock {
	m := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"database": "shop",
				"user":     "app",
				"connID":   "1",
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			MySQLRequests: []mysql.Request{
				{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{PayloadLength: 16, SequenceID: 0},
							Type:   "COM_STMT_EXECUTE",
						},
						Message: &mysql.StmtExecutePacket{
							StatementID:       1,
							NewParamsBindFlag: 1,
							Parameters:        params,
						},
					},
				},
			},
			MySQLResponses: []mysql.Response{
				{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{PayloadLength: 7, SequenceID: 1},
							Type:   "OK_PACKET",
						},
						Message: &mysql.OKPacket{AffectedRows: 1, LastInsertID: 0},
					},
				},
			},
		},
	}
	if storedSQL != "" {
		m.Spec.MySQLRequests[0].SetStoredQuery(storedSQL)
	}
	if scope != "" {
		m.Spec.Metadata["scope"] = scope
	}
	if perTest {
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.IsFiltered = true
		m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
	} else {
		m.TestModeInfo.Lifetime = models.LifetimeSession
		m.TestModeInfo.IsFiltered = false
		m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
	}
	return m
}

// TestMySQLBgWriteIndex_SameShape5k_ZeroRetentionAndEarlyStop verifies that
// even when 5,000 outside-window startup mocks share the EXACT SAME write
// shape:
//   - hasShape stops on the 1st matching outside write (loads == 1, 0 retained
//     *models.Mock in byShape).
//   - wordSkeletonsFor extracts all distinct skeleton strings while retaining
//     0 *models.Mock in byShape.
func TestMySQLBgWriteIndex_SameShape5k_ZeroRetentionAndEarlyStop(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	w1Start := base.Add(10 * time.Minute)
	w1End := w1Start.Add(5 * time.Minute)
	windows := []models.TestWindow{{TestCase: "t1", Start: w1Start, End: w1End}}

	const N = 5000
	mocks := make([]*models.Mock, 0, N)
	startupNames := make([]string, 0, N)
	words := []string{"heartbeat alpha", "heartbeat beta", "heartbeat gamma"}
	for i := 0; i < N; i++ {
		msg := words[i%len(words)]
		m := mkBgSkipMetaMySQLWriteMock(
			fmt.Sprintf("same-shape-%04d", i),
			fmt.Sprintf("INSERT INTO audit_log(kind,msg,seq) VALUES ('bg','%s',%d)", msg, i),
			base.Add(time.Duration(i+1)*time.Millisecond),
			"",
			false,
		)
		mocks = append(mocks, m)
		startupNames = append(startupNames, m.Name)
	}

	disk, mm, poolNames := wireBgSkipMetaMySQLDiskMode(t, mocks, windows, w1Start, startupNames, true)
	var keyedLoads atomic.Int64
	mm.SetAppStartRecordingSource(disk.RangeKeys)
	mm.SetRecordedByKeysFilteredRequestsOnly(func(kind models.Kind, keys []string, skipMeta func(proxy.OffHeapEntryMeta) bool, visit func(name string, reqTsNano int64, load func() (*models.Mock, error)) bool) error {
		return disk.RangeKeysFilteredRequestsOnly(kind, keys, skipMeta, func(name string, reqTsNano int64, load func() (*models.Mock, error)) bool {
			return visit(name, reqTsNano, func() (*models.Mock, error) {
				before := disk.DiskLoads()
				m, err := load()
				keyedLoads.Add(disk.DiskLoads() - before)
				return m, err
			})
		})
	})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, w1Start.Add(2*time.Hour))
	mm.ServeExactBackground(models.RecordedWithS12Routing, startupNames, nil)
	mm.SetPoolNames(poolNames)
	mm.ServeExactPool(models.PoolKeyNone, poolNames)

	key, ok := replayer.BgWriteQueryShapeKeyForTest("INSERT INTO audit_log(kind,msg,seq) VALUES ('bg','heartbeat alpha',0)")
	if !ok {
		t.Fatalf("BgWriteQueryShapeKeyForTest failed")
	}

	idx := replayer.NewBgWriteIndexForTest()
	if !idx.HasShape(ctx, mm, key) {
		t.Fatalf("HasShape = false, want true")
	}
	if got := keyedLoads.Load(); got != 1 {
		t.Fatalf("HasShape loads = %d, want 1 (early stop on 1st match!)", got)
	}
	if retained := idx.RetainedCount(key); retained != 0 {
		t.Fatalf("HasShape retained %d mocks in byShape, want 0", retained)
	}

	skels := idx.WordSkeletonsFor(ctx, mm, key)
	if len(skels) != 3 {
		t.Fatalf("WordSkeletonsFor got %d distinct skeletons (%v), want 3", len(skels), skels)
	}
	if retained := idx.RetainedCount(key); retained != 0 {
		t.Fatalf("WordSkeletonsFor retained %d mocks in byShape, want 0 (streaming must not retain *models.Mock!)", retained)
	}
}

// TestMySQLBgWriteIndex_KeyedLazy_500RoundsParity verifies 100% parity between
// the keyed+filtered lazy mysqlBgWriteIndex (HasShape, WordSkeletonsFor,
// ShapeEntriesFor) and the full-scan ensureBuilt reference across 500
// randomized rounds covering COM_QUERY, COM_STMT_EXECUTE, in-window,
// outside-window, scope=worker/startup, and zero-timestamp recordings.
func TestMySQLBgWriteIndex_KeyedLazy_500RoundsParity(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	w1Start := base.Add(10 * time.Minute)
	w1End := w1Start.Add(5 * time.Minute)
	windows := []models.TestWindow{{TestCase: "t1", Start: w1Start, End: w1End}}

	qAuditKey, ok := replayer.BgWriteQueryShapeKeyForTest("INSERT INTO audit_log(kind,n) VALUES ('x',1)")
	if !ok {
		t.Fatalf("qAuditKey failed")
	}
	qEventsKey, ok := replayer.BgWriteQueryShapeKeyForTest("INSERT INTO events(kind,n) VALUES ('x',1)")
	if !ok {
		t.Fatalf("qEventsKey failed")
	}
	execJobsKey := replayer.BgWriteExecShapeKeyForTest("INSERT INTO jobs(kind,n) VALUES (?,?)", 2)
	probeKeys := []replayer.BgWriteShapeKeyForTest{qAuditKey, qEventsKey, execJobsKey}

	rng := rand.New(rand.NewSource(174105))
	for round := 0; round < 500; round++ {
		var mocks []*models.Mock
		var startupNames []string
		n := 4 + rng.Intn(5)
		for i := 0; i < n; i++ {
			var ts time.Time
			scope := ""
			perTest := false
			switch rng.Intn(4) {
			case 0: // outside startup
				ts = base.Add(time.Duration(i+1) * time.Second)
			case 1: // in-window normal
				ts = w1Start.Add(time.Duration(i+1) * time.Second)
				perTest = true
			case 2: // in-window explicit worker scope
				ts = w1Start.Add(time.Duration(i+1) * time.Second)
				scope = "worker"
			case 3: // zero-ts
				perTest = true
			}
			var m *models.Mock
			name := fmt.Sprintf("r%03d-m%d", round, i)
			if i%2 == 0 {
				word := []string{"alpha", "beta", "gamma"}[rng.Intn(3)]
				tbl := []string{"audit_log", "events"}[rng.Intn(2)]
				m = mkBgSkipMetaMySQLWriteMock(name, fmt.Sprintf("INSERT INTO %s(kind,n) VALUES ('%s',%d)", tbl, word, rng.Intn(100)), ts, scope, perTest)
			} else {
				word := []string{"execa", "execb"}[rng.Intn(2)]
				m = mkBgExecWriteMock(name, "INSERT INTO jobs(kind,n) VALUES (?,?)", []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: word},
					{Type: uint16(mysql.FieldTypeLong), Value: int32(rng.Intn(50))},
				}, ts, scope, perTest)
			}
			mocks = append(mocks, m)
			if !ts.IsZero() && ts.Before(w1Start) {
				startupNames = append(startupNames, name)
			}
		}

		keyedDisk, keyedMM, _ := wireBgSkipMetaMySQLDiskMode(t, mocks, windows, w1Start, startupNames, true)
		refDisk, refMM, _ := wireBgSkipMetaMySQLDiskMode(t, mocks, windows, w1Start, startupNames, false)

		keyedIdx := replayer.NewBgWriteIndexForTest()
		refIdx := replayer.NewBgWriteIndexForTest()
		for _, k := range probeKeys {
			wantList, wantSkels := refIdx.EnsureBuilt(ctx, refMM, k)
			gotHas := keyedIdx.HasShape(ctx, keyedMM, k)
			wantHas := len(wantList) > 0
			if gotHas != wantHas {
				t.Fatalf("round %d key=%+v HasShape=%v want=%v", round, k, gotHas, wantHas)
			}
			gotSkels := keyedIdx.WordSkeletonsFor(ctx, keyedMM, k)
			if len(gotSkels) != len(wantSkels) || (len(gotSkels) > 0 && !reflect.DeepEqual(gotSkels, wantSkels)) {
				t.Fatalf("round %d key=%+v WordSkeletons=%v want=%v", round, k, gotSkels, wantSkels)
			}
			gotList := keyedIdx.ShapeEntriesFor(ctx, keyedMM, k)
			if len(gotList) != len(wantList) {
				t.Fatalf("round %d key=%+v ShapeEntries len=%d want=%d", round, k, len(gotList), len(wantList))
			}
			for j := range gotList {
				if gotList[j].Name != wantList[j].Name {
					t.Fatalf("round %d key=%+v entry[%d]=%q want=%q", round, k, j, gotList[j].Name, wantList[j].Name)
				}
			}
		}
		keyedMM.Close()
		refMM.Close()
		_ = keyedDisk.Close()
		_ = refDisk.Close()
	}
}
