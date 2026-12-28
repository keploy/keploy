package replayer_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.uber.org/zap"
	yamlLib "gopkg.in/yaml.v3"
)

func loadRec30SampleMocks(t *testing.T) []*models.Mock {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "rec30_sample_mocks.yaml"))
	if err != nil {
		t.Fatalf("read testdata/rec30_sample_mocks.yaml: %v", err)
	}
	var docs []*yaml.NetworkTrafficDoc
	dec := yamlLib.NewDecoder(bytes.NewReader(raw))
	for {
		doc := &yaml.NetworkTrafficDoc{}
		if err := dec.Decode(doc); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("decode rec30 yaml doc %d: %v", len(docs), err)
		}
		docs = append(docs, doc)
	}
	mocks, err := mockdb.DecodeMocks(docs, zap.NewNop())
	if err != nil {
		t.Fatalf("DecodeMocks rec30: %v", err)
	}
	if len(mocks) < 150 {
		t.Fatalf("expected >=150 rec30 mocks, got %d", len(mocks))
	}
	for i, m := range mocks {
		m.DeriveLifetime()
		m.TestModeInfo.SortOrder = int64(i + 1)
	}
	return mocks
}

// stageRec30RealMockManager stages the verbatim rec30 mocks with realistic
// keploy-test lifetime partitioning: all lifetime:perTest mocks (both ownT1
// and outside worker mocks) go into the filtered tier, and only connection
// mocks go into the unfiltered tier.
func stageRec30RealMockManager(t *testing.T, mocks []*models.Mock, liveClock time.Time, phase string) *proxy.MockManager {
	t.Helper()
	t1Start := time.Date(2026, 12, 27, 13, 1, 51, 56590719, time.UTC)
	t1End := time.Date(2026, 12, 27, 13, 1, 51, 210145621, time.UTC)
	t2Start := time.Date(2026, 12, 27, 13, 1, 53, 221000000, time.UTC)
	t2End := time.Date(2026, 12, 27, 13, 1, 53, 372000000, time.UTC)

	var (
		ownT1      []*models.Mock
		outside    []*models.Mock
		allPerTest []*models.Mock
		outNames   []string
		conns      []*models.Mock
	)
	for _, m := range mocks {
		if m.TestModeInfo.Lifetime == models.LifetimeConnection {
			conns = append(conns, m)
			continue
		}
		allPerTest = append(allPerTest, m)
		ts := m.Spec.ReqTimestampMock
		if !ts.Before(t1Start) && !ts.After(t1End) {
			ownT1 = append(ownT1, m)
		} else {
			outside = append(outside, m)
			outNames = append(outNames, m.Name)
		}
	}
	if len(ownT1) < 20 || len(outside) < 100 {
		t.Fatalf("unexpected rec30 split: ownT1=%d outside=%d conns=%d", len(ownT1), len(outside), len(conns))
	}

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveClock, true })
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "get-t-by-id-1", Start: t1Start, End: t1End},
		{TestCase: "get-t-by-id-2", Start: t2Start, End: t2End},
	})
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range mocks {
			mc := m
			if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
				return nil
			}
		}
		return nil
	})
	mm.SetMocksWithWindow(allPerTest, conns, models.BaseTime, t2End.Add(time.Hour))
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)
	switch phase {
	case "start":
		mm.ServeExactPool("start", outNames)
	case "open":
		mm.ServeExactWorker(outNames)
		mm.ServeExactTest("get-t-by-id-1", ownT1)
	case "gap":
		mm.ServeExactTest("get-t-by-id-1", ownT1)
		mm.ReleaseExactTest("get-t-by-id-1", t1End)
		mm.ServeExactPool("gap1", outNames)
	default:
		t.Fatalf("unknown phase %q", phase)
	}
	if dvOpts := integrations.DynamicValOptions(mm, time.Time{}); dvOpts.IndexIncomplete {
		t.Fatalf("precondition: expected complete origin index for rec30 fixture, got IndexIncomplete=true skipped=%v", dvOpts.SkippedBodies)
	}
	return mm
}

func TestMySQL_Rec30RealBytes_Frozen30x2RepeatedRenewal(t *testing.T) {
	ctx := context.Background()
	mocks := loadRec30SampleMocks(t)
	const (
		lockPrepSQL  = "UPDATE shedlock SET lock_until = ?, locked_at = ?, locked_by = ? WHERE name = ?"
		writePrepSQL = "UPDATE stock SET seen_at = ? WHERE sku = ?"
	)

	t.Run("open_test_lock_and_lockp_and_write_and_writep_repeated_identical_answered", func(t *testing.T) {
		liveClock := time.Date(2026, 12, 28, 13, 2, 21, 0, time.UTC)
		mm := stageRec30RealMockManager(t, mocks, liveClock, "open")
		baseAt := time.Date(2026, 12, 27, 13, 2, 19, 6000000, time.UTC)

		// Replay 6 pairs (12 calls each, exceeding the 5-6 own mocks in
		// get-t-by-id-1) of identical frozen+30s lock, lockp, write, and writep
		// calls while get-t-by-id-1 is open. All 12/12 must answer with 0 refusals.
		for pair := 0; pair < 6; pair++ {
			at := baseAt.Add(time.Duration(pair) * 30 * time.Millisecond)
			until := at.Add(time.Minute)
			lockSQL := fmt.Sprintf(
				"UPDATE shedlock SET lock_until = '%s', locked_at = '%s', locked_by = 'shop-7d9f6c5b8-x2k4q' WHERE name = 'job1'",
				until.Format("2006-01-02 15:04:05.000"),
				at.Format("2006-01-02 15:04:05.000"),
			)
			for dup := 0; dup < 2; dup++ {
				req, dc := mkPauseQueryLive(lockSQL)
				dc.Database = "shop"
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("rec30 frozen+30x2 COM_QUERY lock pair %d dup %d refused: ok=%v err=%v miss=%s", pair, dup, ok, err, miss)
				}
			}
			for dup := 0; dup < 2; dup++ {
				reqP, dcP := mkPauseExecLive(lockPrepSQL, []mysql.Parameter{
					{Type: 0xfe, Value: until.Format("2006-01-02 15:04:05.000")},
					{Type: 0xfe, Value: at.Format("2006-01-02 15:04:05.000")},
					{Type: 0xfe, Value: "shop-7d9f6c5b8-x2k4q"},
					{Type: 0xfe, Value: "job2"},
				})
				dcP.Database = "shop"
				respP, okP, missP, errP := replayer.MatchForTest(ctx, zap.NewNop(), reqP, mm, dcP)
				if errP != nil || !okP || respP == nil {
					t.Fatalf("rec30 frozen+30x2 COM_STMT_EXECUTE lockp pair %d dup %d refused: ok=%v err=%v miss=%s", pair, dup, okP, errP, missP)
				}
			}
			writeSQL := fmt.Sprintf(
				"UPDATE stock SET seen_at = '%s' WHERE sku = 'lamp-1'",
				at.Format("2006-01-02 15:04:05.000"),
			)
			for dup := 0; dup < 2; dup++ {
				reqW, dcW := mkPauseQueryLive(writeSQL)
				dcW.Database = "shop"
				respW, okW, missW, errW := replayer.MatchForTest(ctx, zap.NewNop(), reqW, mm, dcW)
				if errW != nil || !okW || respW == nil {
					t.Fatalf("rec30 frozen+30x2 COM_QUERY write pair %d dup %d refused: ok=%v err=%v miss=%s", pair, dup, okW, errW, missW)
				}
			}
			for dup := 0; dup < 2; dup++ {
				reqWP, dcWP := mkPauseExecLive(writePrepSQL, []mysql.Parameter{
					{Type: 0xfe, Value: at.Format("2006-01-02 15:04:05.000")},
					{Type: 0xfe, Value: "lamp-2"},
				})
				dcWP.Database = "shop"
				respWP, okWP, missWP, errWP := replayer.MatchForTest(ctx, zap.NewNop(), reqWP, mm, dcWP)
				if errWP != nil || !okWP || respWP == nil {
					t.Fatalf("rec30 frozen+30x2 COM_STMT_EXECUTE writep pair %d dup %d refused: ok=%v err=%v miss=%s", pair, dup, okWP, errWP, missWP)
				}
			}
		}

		// Unknown lock name job9 and unknown stock sku lamp-9 must remain refused
		// in open test on real rec30 bytes.
		badSQL := fmt.Sprintf(
			"UPDATE shedlock SET lock_until = '%s', locked_at = '%s', locked_by = 'shop-7d9f6c5b8-x2k4q' WHERE name = 'job9'",
			baseAt.Add(time.Minute).Format("2006-01-02 15:04:05.000"),
			baseAt.Format("2006-01-02 15:04:05.000"),
		)
		for i := 0; i < 3; i++ {
			req, dc := mkPauseQueryLive(badSQL)
			dc.Database = "shop"
			if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err == nil && ok {
				t.Fatalf("rec30 open test unknown lock name job9 call %d must be refused", i)
			}
		}
		badStockSQL := fmt.Sprintf(
			"UPDATE stock SET seen_at = '%s' WHERE sku = 'lamp-9'",
			baseAt.Format("2006-01-02 15:04:05.000"),
		)
		for i := 0; i < 3; i++ {
			req, dc := mkPauseQueryLive(badStockSQL)
			dc.Database = "shop"
			if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err == nil && ok {
				t.Fatalf("rec30 open test unknown sku lamp-9 call %d must be refused", i)
			}
		}
	})
}

func TestMySQL_Rec30RealBytes_ReadvZeroRefusals(t *testing.T) {
	ctx := context.Background()
	mocks := loadRec30SampleMocks(t)
	liveClock := time.Date(2026, 12, 28, 13, 2, 21, 0, time.UTC)
	baseAt := time.Date(2026, 12, 27, 13, 2, 19, 6000000, time.UTC)

	// Replay prbatch's varying-answer readv loop across app start, open test,
	// and gap (40 calls each, exceeding the 22 outside recordings in the
	// fixture so wrap-around is exercised too). Zero calls may be refused.
	for _, phase := range []string{"start", "open", "gap"} {
		t.Run(phase, func(t *testing.T) {
			mm := stageRec30RealMockManager(t, mocks, liveClock, phase)
			for i := 0; i < 40; i++ {
				at := baseAt.Add(time.Duration(i/2) * 30 * time.Millisecond)
				q := fmt.Sprintf(
					"SELECT CONCAT(v, ' recorded ', DATE_FORMAT(SYSDATE(3), '%%H:%%i:%%s.%%f')) FROM price WHERE item = 'desk-3' AND since < '%s'",
					at.Format("2006-01-02 15:04:05.000"),
				)
				req, dc := mkPauseQueryLive(q)
				dc.Database = "shop"
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("rec30 readv phase=%s call=%d refused: ok=%v err=%v miss=%s", phase, i, ok, err, miss)
				}
			}
		})
	}
}

func TestMySQL_Rec30RealBytes_WriteShapeBucketOpenAndGap(t *testing.T) {
	ctx := context.Background()
	baseMocks := loadRec30SampleMocks(t)
	t1Start := time.Date(2026, 12, 27, 13, 1, 51, 56590719, time.UTC)
	t1End := time.Date(2026, 12, 27, 13, 1, 51, 210145621, time.UTC)
	mocks := make([]*models.Mock, 0, len(baseMocks)*12)
	mocks = append(mocks, baseMocks...)
	nextOrder := int64(len(baseMocks) + 1)
	for rep := 1; rep < 12; rep++ {
		for _, m := range baseMocks {
			if m.TestModeInfo.Lifetime == models.LifetimeConnection {
				continue
			}
			ts := m.Spec.ReqTimestampMock
			if !ts.Before(t1Start) && !ts.After(t1End) {
				continue
			}
			cp := *m
			cp.Name = fmt.Sprintf("%s-rep-%d", m.Name, rep)
			cp.TestModeInfo.SortOrder = nextOrder
			nextOrder++
			mocks = append(mocks, &cp)
		}
	}
	liveClock := time.Date(2026, 12, 28, 13, 2, 21, 0, time.UTC)
	baseAt := time.Date(2026, 12, 27, 13, 2, 19, 6000000, time.UTC)
	const (
		lockPrepSQL  = "UPDATE shedlock SET lock_until = ?, locked_at = ?, locked_by = ? WHERE name = ?"
		writePrepSQL = "UPDATE stock SET seen_at = ? WHERE sku = ?"
	)

	for _, phase := range []string{"gap", "open"} {
		t.Run(phase, func(t *testing.T) {
			mm := stageRec30RealMockManager(t, mocks, liveClock, phase)
			qBefore := replayer.MySQLShapeBucketQueryCallsForTest()

			for i := 0; i < 8; i++ {
				at := baseAt.Add(time.Duration(i) * 30 * time.Millisecond)
				until := at.Add(time.Minute)

				lockSQL := fmt.Sprintf(
					"UPDATE shedlock SET lock_until = '%s', locked_at = '%s', locked_by = 'shop-7d9f6c5b8-x2k4q' WHERE name = 'job1'",
					until.Format("2006-01-02 15:04:05.000"),
					at.Format("2006-01-02 15:04:05.000"),
				)
				reqL, dcL := mkPauseQueryLive(lockSQL)
				dcL.Database = "shop"
				if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqL, mm, dcL); err != nil || !ok || resp == nil {
					t.Fatalf("rec30 %s lock call %d refused: ok=%v err=%v miss=%s", phase, i, ok, err, miss)
				}

				reqLP, dcLP := mkPauseExecLive(lockPrepSQL, []mysql.Parameter{
					{Type: 0xfe, Value: until.Format("2006-01-02 15:04:05.000")},
					{Type: 0xfe, Value: at.Format("2006-01-02 15:04:05.000")},
					{Type: 0xfe, Value: "shop-7d9f6c5b8-x2k4q"},
					{Type: 0xfe, Value: "job2"},
				})
				dcLP.Database = "shop"
				if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqLP, mm, dcLP); err != nil || !ok || resp == nil {
					t.Fatalf("rec30 %s lockp call %d refused: ok=%v err=%v miss=%s", phase, i, ok, err, miss)
				}

				writeSQL := fmt.Sprintf(
					"UPDATE stock SET seen_at = '%s' WHERE sku = 'lamp-1'",
					at.Format("2006-01-02 15:04:05.000"),
				)
				reqW, dcW := mkPauseQueryLive(writeSQL)
				dcW.Database = "shop"
				if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqW, mm, dcW); err != nil || !ok || resp == nil {
					t.Fatalf("rec30 %s write call %d refused: ok=%v err=%v miss=%s", phase, i, ok, err, miss)
				}

				reqWP, dcWP := mkPauseExecLive(writePrepSQL, []mysql.Parameter{
					{Type: 0xfe, Value: at.Format("2006-01-02 15:04:05.000")},
					{Type: 0xfe, Value: "lamp-2"},
				})
				dcWP.Database = "shop"
				if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqWP, mm, dcWP); err != nil || !ok || resp == nil {
					t.Fatalf("rec30 %s writep call %d refused: ok=%v err=%v miss=%s", phase, i, ok, err, miss)
				}
			}

			// Unknown keys must remain refused.
			badLockSQL := fmt.Sprintf(
				"UPDATE shedlock SET lock_until = '%s', locked_at = '%s', locked_by = 'shop-7d9f6c5b8-x2k4q' WHERE name = 'job9'",
				baseAt.Add(time.Minute).Format("2006-01-02 15:04:05.000"),
				baseAt.Format("2006-01-02 15:04:05.000"),
			)
			reqBL, dcBL := mkPauseQueryLive(badLockSQL)
			dcBL.Database = "shop"
			if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqBL, mm, dcBL); err == nil && ok {
				t.Fatalf("rec30 %s unknown lock job9 must be refused", phase)
			}

			reqBLP, dcBLP := mkPauseExecLive(lockPrepSQL, []mysql.Parameter{
				{Type: 0xfe, Value: baseAt.Add(time.Minute).Format("2006-01-02 15:04:05.000")},
				{Type: 0xfe, Value: baseAt.Format("2006-01-02 15:04:05.000")},
				{Type: 0xfe, Value: "shop-7d9f6c5b8-x2k4q"},
				{Type: 0xfe, Value: "job9"},
			})
			dcBLP.Database = "shop"
			if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqBLP, mm, dcBLP); err == nil && ok {
				t.Fatalf("rec30 %s unknown lockp job9 must be refused", phase)
			}

			qDelta := replayer.MySQLShapeBucketQueryCallsForTest() - qBefore
			if qDelta < 16 {
				t.Fatalf("rec30 %s expected ShapeBucketIndex Query calls >= 16 across lock/lockp/write/writep on filtered-tier rec30 mocks, got %d", phase, qDelta)
			}
		})
	}
}

func TestMySQL_OpenTest_SpentReusableWriteAndReorderedOwnMock(t *testing.T) {
	ctx := context.Background()
	mocks := loadRec30SampleMocks(t)
	liveClock := time.Date(2026, 12, 28, 13, 2, 21, 0, time.UTC)
	baseAt := time.Date(2026, 12, 27, 13, 2, 19, 6000000, time.UTC)

	t.Run("unspent_own_row_B_does_not_drop_spent_reusable_write_for_row_A", func(t *testing.T) {
		t1Start := time.Date(2026, 12, 27, 13, 1, 51, 56590719, time.UTC)
		t1End := time.Date(2026, 12, 27, 13, 1, 51, 210145621, time.UTC)
		t2Start := time.Date(2026, 12, 27, 13, 1, 53, 221000000, time.UTC)
		t2End := time.Date(2026, 12, 27, 13, 1, 53, 372000000, time.UTC)

		// Stage an unspent own mock for row B (job-own-B) alongside the real
		// outside job1 shedlock mocks so the open test owns an unspent write of
		// the exact same SQL shape for a different row.
		ownRowB := mkPauseQueryMock("own-job-b",
			"UPDATE shedlock SET lock_until = '2026-12-27 13:02:51.100', locked_at = '2026-12-27 13:01:51.100', locked_by = 'shop-5c8d7f9b4-m7n2p' WHERE name = 'job-own-b'",
			0, 1, 2, t1Start.Add(10*time.Millisecond), nil)
		ownRowB.Spec.Metadata["database"] = "shop"
		ownRowB.Spec.Metadata["type"] = "mocks"
		ownRowB.TestModeInfo.Lifetime = models.LifetimePerTest
		ownRowB.TestModeInfo.IsFiltered = true
		ownRowB.TestModeInfo.SortOrder = 1

		var (
			allPerTest []*models.Mock
			outNames   []string
			conns      []*models.Mock
		)
		allPerTest = append(allPerTest, ownRowB)
		for _, m := range mocks {
			if m.TestModeInfo.Lifetime == models.LifetimeConnection {
				conns = append(conns, m)
				continue
			}
			ts := m.Spec.ReqTimestampMock
			if ts.Before(t1Start) || ts.After(t1End) {
				allPerTest = append(allPerTest, m)
				outNames = append(outNames, m.Name)
			}
		}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveClock, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "get-t-by-id-1", Start: t1Start, End: t1End},
			{TestCase: "get-t-by-id-2", Start: t2Start, End: t2End},
		})
		allDocs := append([]*models.Mock{ownRowB}, mocks...)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allDocs {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(allPerTest, conns, models.BaseTime, t2End.Add(time.Hour))
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		mm.ServeExactWorker(outNames)
		mm.ServeExactTest("get-t-by-id-1", []*models.Mock{ownRowB})

		// Send 40 job1 renewals (exceeding all 27 outside job1 mocks so spent
		// reusable writes must wrap and stay answered even while ownRowB is
		// still unspent).
		for i := 0; i < 40; i++ {
			at := baseAt.Add(time.Duration(i) * 30 * time.Millisecond)
			until := at.Add(time.Minute)
			lockSQL := fmt.Sprintf(
				"UPDATE shedlock SET lock_until = '%s', locked_at = '%s', locked_by = 'shop-7d9f6c5b8-x2k4q' WHERE name = 'job1'",
				until.Format("2006-01-02 15:04:05.000"),
				at.Format("2006-01-02 15:04:05.000"),
			)
			req, dc := mkPauseQueryLive(lockSQL)
			dc.Database = "shop"
			if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || !ok || resp == nil {
				t.Fatalf("job1 renewal call %d refused while ownRowB unspent: ok=%v err=%v miss=%s", i, ok, err, miss)
			}
		}
	})

	t.Run("reordered_column_own_mock_reachable_alongside_shape_bucket", func(t *testing.T) {
		t1Start := time.Date(2026, 12, 27, 13, 1, 51, 56590719, time.UTC)
		t1End := time.Date(2026, 12, 27, 13, 1, 51, 210145621, time.UTC)
		t2Start := time.Date(2026, 12, 27, 13, 1, 53, 221000000, time.UTC)
		t2End := time.Date(2026, 12, 27, 13, 1, 53, 372000000, time.UTC)

		ownReordered := mkPauseQueryMock("own-reordered-ins",
			"INSERT INTO items (b, a) VALUES ('val-b', 'val-a')",
			42, 1, 2, t1Start.Add(10*time.Millisecond), nil)
		ownReordered.Spec.Metadata["database"] = "shop"
		ownReordered.Spec.Metadata["type"] = "mocks"
		ownReordered.TestModeInfo.Lifetime = models.LifetimePerTest
		ownReordered.TestModeInfo.IsFiltered = true
		ownReordered.TestModeInfo.SortOrder = 1

		var (
			allPerTest []*models.Mock
			outNames   []string
			conns      []*models.Mock
		)
		allPerTest = append(allPerTest, ownReordered)
		for i := 0; i < 20; i++ {
			outIns := mkPauseQueryMock(fmt.Sprintf("out-ins-%d", i),
				fmt.Sprintf("INSERT INTO items (a, b) VALUES ('other-a-%d', 'other-b-%d')", i, i),
				0, 1, 2, t1Start.Add(-time.Duration(20-i)*time.Second), nil)
			outIns.Spec.Metadata["database"] = "shop"
			outIns.Spec.Metadata["type"] = "mocks"
			outIns.TestModeInfo.Lifetime = models.LifetimePerTest
			outIns.TestModeInfo.IsFiltered = true
			outIns.TestModeInfo.SortOrder = int64(i + 2)
			allPerTest = append(allPerTest, outIns)
			outNames = append(outNames, outIns.Name)
		}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveClock, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "get-t-by-id-1", Start: t1Start, End: t1End},
			{TestCase: "get-t-by-id-2", Start: t2Start, End: t2End},
		})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range allPerTest {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(allPerTest, conns, models.BaseTime, t2End.Add(time.Hour))
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		mm.ServeExactWorker(outNames)
		mm.ServeExactTest("get-t-by-id-1", []*models.Mock{ownReordered})

		req, dc := mkPauseQueryLive("INSERT INTO items (a, b) VALUES ('val-a', 'val-b')")
		dc.Database = "shop"
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("reordered-column own mock must stay reachable alongside shapeMocks: ok=%v err=%v miss=%s", ok, err, miss)
		}
		okp, isOK := resp.Message.(*mysql.OKPacket)
		if !isOK || okp == nil || okp.LastInsertID != 42 {
			t.Fatalf("expected own reordered mock LastInsertID=42, got %#v", resp.Message)
		}
	})
}

// TestMySQL_Rec30RealBytes_Readv200CallersWhileTestWindowOpens exercises the
// exact edge boundary where 200 concurrent readv callers fire across the test
// window opening and closing transitions (start -> open test 1 -> gap -> open
// test 2 -> gap), verifying zero wrong refusals under -race while keeping
// never-recorded keys refused.
func TestMySQL_Rec30RealBytes_Readv200CallersWhileTestWindowOpens(t *testing.T) {
	mocks := loadRec30SampleMocks(t)
	liveClock := time.Date(2026, 12, 28, 13, 1, 52, 0, time.UTC)
	t1Start := time.Date(2026, 12, 27, 13, 1, 51, 56590719, time.UTC)
	t1End := time.Date(2026, 12, 27, 13, 1, 51, 210145621, time.UTC)
	t2Start := time.Date(2026, 12, 27, 13, 1, 53, 221000000, time.UTC)
	t2End := time.Date(2026, 12, 27, 13, 1, 53, 372000000, time.UTC)

	var (
		ownT1      []*models.Mock
		allPerTest []*models.Mock
		outNames   []string
		conns      []*models.Mock
	)
	for _, m := range mocks {
		if m.TestModeInfo.Lifetime == models.LifetimeConnection {
			conns = append(conns, m)
			continue
		}
		allPerTest = append(allPerTest, m)
		ts := m.Spec.ReqTimestampMock
		if !ts.Before(t1Start) && !ts.After(t1End) {
			ownT1 = append(ownT1, m)
		} else {
			outNames = append(outNames, m.Name)
		}
	}

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveClock, true })
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "get-t-by-id-1", Start: t1Start, End: t1End},
		{TestCase: "get-t-by-id-2", Start: t2Start, End: t2End},
	})
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range allPerTest {
			mc := m
			if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
				return nil
			}
		}
		return nil
	})
	mm.SetMocksWithWindow(allPerTest, conns, models.BaseTime, t2End.Add(time.Hour))
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)
	mm.ServeExactWorker(outNames)

	ctx := context.Background()
	const workers = 200
	var (
		answered  atomic.Int64
		refused   atomic.Int64
		firstMiss atomic.Value
		ready     sync.WaitGroup
		goCh      = make(chan struct{})
		done      sync.WaitGroup
	)
	ready.Add(workers)
	done.Add(workers)

	for i := 0; i < workers; i++ {
		id := i
		go func() {
			defer done.Done()
			ready.Done()
			<-goCh
			for iter := 0; iter < 2; iter++ {
				ts := time.Date(2026, 12, 27, 13, 2, 21, (id*2+iter)*1000000, time.UTC).Format("2006-01-02 15:04:05.000")
				q := fmt.Sprintf(
					"SELECT CONCAT(v, ' recorded ', DATE_FORMAT(SYSDATE(3), '%%H:%%i:%%s.%%f')) FROM price WHERE item = 'desk-3' AND since < '%s'",
					ts,
				)
				req, dc := mkPauseQueryLive(q)
				dc.Database = "shop"
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil {
					refused.Add(1)
					firstMiss.CompareAndSwap(nil, fmt.Sprintf("worker=%d iter=%d err=%v miss=%s", id, iter, err, miss))
					continue
				}
				answered.Add(1)
			}
		}()
	}

	ready.Wait()
	close(goCh)
	// Transition across start -> open test 1 -> gap -> open test 2 -> gap
	// while all 200 concurrent callers are in flight.
	time.Sleep(1 * time.Millisecond)
	mm.ServeExactTest("get-t-by-id-1", ownT1)
	time.Sleep(2 * time.Millisecond)
	mm.ReleaseExactTest("get-t-by-id-1", time.Time{})
	time.Sleep(1 * time.Millisecond)
	mm.ServeExactTest("get-t-by-id-2", nil)
	time.Sleep(2 * time.Millisecond)
	mm.ReleaseExactTest("get-t-by-id-2", time.Time{})
	done.Wait()

	if ref := refused.Load(); ref != 0 {
		t.Fatalf("200 concurrent readv callers across test window open/close had %d refusals (answered=%d, first=%v)", ref, answered.Load(), firstMiss.Load())
	}
	if ans := answered.Load(); ans != workers*2 {
		t.Fatalf("expected %d answered calls, got %d", workers*2, ans)
	}

	// Never-recorded lock key (name='job9') must still be refused with test open.
	mm.ServeExactTest("get-t-by-id-1", ownT1)
	badReq, badDC := mkPauseQueryLive("UPDATE shedlock SET lock_until = '2026-12-27 13:03:21.500', locked_at = '2026-12-27 13:02:21.500', locked_by = 'shop-7d9f6c5b8-x2k4q' WHERE name = 'job9'")
	badDC.Database = "shop"
	if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), badReq, mm, badDC); err != nil || ok {
		t.Fatalf("never-recorded lock name=job9 must be refused while test is open: ok=%v err=%v", ok, err)
	}
}

func TestMySQL_PreparedUnrecordedTextAndInlineLiteral_200CallersOnePass(t *testing.T) {
	ctx := context.Background()
	recDay := "2026-12-27"
	liveDay := "2026-12-28"
	recBase := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	t.Run("inline_literal_exec_200c", func(t *testing.T) {
		const total = 4500
		recSQL := fmt.Sprintf("INSERT INTO audit_log(val) SELECT ? FROM DUAL WHERE '%s' = ?", recDay)
		liveSQL := fmt.Sprintf("INSERT INTO audit_log(val) SELECT ? FROM DUAL WHERE '%s' = ?", liveDay)

		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(32 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		allNames := make([]string, 0, total)
		for i := 0; i < total; i++ {
			name := fmt.Sprintf("rec-prep-sel-%05d", i)
			m := mkPauseExecMock(
				name,
				recSQL,
				[]mysql.Parameter{
					{Type: 0x03, Value: int64(1000 + i)},
					{Type: 0xfe, Value: recDay},
				},
				0, 1, 0x0002,
				recBase.Add(time.Duration(i)*time.Microsecond),
				nil,
			)
			m.Spec.Metadata["type"] = "mocks"
			m.TestModeInfo.SortOrder = int64(i + 1)
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add %d: %v", i, err)
			}
			allNames = append(allNames, name)
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		pw, err := proxy.NewExactPoolWindow(disk, 64<<10, allNames, false, recBase, zap.NewNop())
		if err != nil {
			t.Fatalf("NewExactPoolWindow: %v", err)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "T1", Start: recBase.Add(-5 * time.Second), End: recBase.Add(-1 * time.Second)},
		})
		mm.SetExactPoolWindow(pw)

		var diskLoads atomic.Int64
		countedKeys := func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
			return disk.RangeKeys(kind, keys, func(name string, load func() (*models.Mock, error)) bool {
				return visit(name, func() (*models.Mock, error) {
					diskLoads.Add(1)
					return load()
				})
			})
		}
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetRecordingSource(countedKeys)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, recBase.Add(time.Hour))
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		mm.ServeExactTest("T1", nil)
		mm.ReleaseExactTest("T1", recBase.Add(-1*time.Second))
		mm.ServeExactPool("gap1", allNames)

		const workers = 200
		var answered atomic.Int64
		var ready, done sync.WaitGroup
		goCh := make(chan struct{})
		ready.Add(workers)
		done.Add(workers)
		qBefore := replayer.MySQLShapeBucketQueryCallsForTest()
		for i := 0; i < workers; i++ {
			id := i
			go func() {
				defer done.Done()
				ready.Done()
				<-goCh
				req, dc := mkPauseExecLive(liveSQL, []mysql.Parameter{
					{Type: 0x03, Value: int64(8900100 + id)},
					{Type: 0xfe, Value: liveDay},
				})
				dc.Database = "shop"
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err == nil && ok && resp != nil {
					answered.Add(1)
				}
			}()
		}
		ready.Wait()
		start := time.Now()
		close(goCh)
		done.Wait()
		elapsed := time.Since(start)
		loads := diskLoads.Load()
		qDelta := replayer.MySQLShapeBucketQueryCallsForTest() - qBefore
		t.Logf("inline_literal_exec_200c: answered=%d/200 queryCalls=%d diskLoads=%d (total=%d) elapsed=%v", answered.Load(), qDelta, loads, total, elapsed)
		if answered.Load() != 0 {
			t.Fatalf("inline_literal_exec_200c: want 0/200 answered, got %d", answered.Load())
		}
		if qDelta < workers {
			t.Fatalf("inline_literal_exec_200c: expected ShapeBucketIndex Query calls >= %d, got %d", workers, qDelta)
		}
		if loads > total {
			t.Fatalf("inline_literal_exec_200c: expected at most 1 pass (%d loads) across 200 callers, got %d", total, loads)
		}
	})

	t.Run("completely_new_exec_text_200c", func(t *testing.T) {
		const total = 4500
		recSQL := "INSERT INTO audit_log(id, val) VALUES (?, ?)"
		liveSQL := "INSERT INTO brand_new_orders(order_id, amount) VALUES (?, ?)"

		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(32 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		allNames := make([]string, 0, total)
		for i := 0; i < total; i++ {
			name := fmt.Sprintf("rec-new-exec-%05d", i)
			m := mkPauseExecMock(
				name,
				recSQL,
				[]mysql.Parameter{
					{Type: 0x03, Value: int64(1000 + i)},
					{Type: 0x03, Value: int64(50)},
				},
				0, 1, 0x0002,
				recBase.Add(time.Duration(i)*time.Microsecond),
				nil,
			)
			m.Spec.Metadata["type"] = "mocks"
			m.TestModeInfo.SortOrder = int64(i + 1)
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add %d: %v", i, err)
			}
			allNames = append(allNames, name)
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		pw, err := proxy.NewExactPoolWindow(disk, 64<<10, allNames, false, recBase, zap.NewNop())
		if err != nil {
			t.Fatalf("NewExactPoolWindow: %v", err)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "T1", Start: recBase.Add(-5 * time.Second), End: recBase.Add(-1 * time.Second)},
		})
		mm.SetExactPoolWindow(pw)

		var diskLoads atomic.Int64
		countedKeys := func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
			return disk.RangeKeys(kind, keys, func(name string, load func() (*models.Mock, error)) bool {
				return visit(name, func() (*models.Mock, error) {
					diskLoads.Add(1)
					return load()
				})
			})
		}
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetRecordingSource(countedKeys)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, recBase.Add(time.Hour))
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		mm.ServeExactTest("T1", nil)
		mm.ReleaseExactTest("T1", recBase.Add(-1*time.Second))
		mm.ServeExactPool("gap1", allNames)

		const workers = 200
		var answered atomic.Int64
		var ready, done sync.WaitGroup
		goCh := make(chan struct{})
		ready.Add(workers)
		done.Add(workers)
		for i := 0; i < workers; i++ {
			id := i
			go func() {
				defer done.Done()
				ready.Done()
				<-goCh
				req, dc := mkPauseExecLive(liveSQL, []mysql.Parameter{
					{Type: 0x03, Value: int64(8900100 + id)},
					{Type: 0x03, Value: int64(99)},
				})
				dc.Database = "shop"
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err == nil && ok && resp != nil {
					answered.Add(1)
				}
			}()
		}
		ready.Wait()
		start := time.Now()
		close(goCh)
		done.Wait()
		elapsed := time.Since(start)
		loads := diskLoads.Load()
		t.Logf("completely_new_exec_text_200c: answered=%d/200 diskLoads=%d elapsed=%v", answered.Load(), loads, elapsed)
		if answered.Load() != 0 {
			t.Fatalf("completely_new_exec_text_200c: want 0/200 answered, got %d", answered.Load())
		}
		if loads != 0 {
			t.Fatalf("completely_new_exec_text_200c: want 0 disk loads, got %d", loads)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("completely_new_exec_text_200c: 200 callers took %v (want < 2s)", elapsed)
		}
	})

	t.Run("unrecorded_prepare_text_200c", func(t *testing.T) {
		const prepRecs = 400
		recPrepSQL := fmt.Sprintf("INSERT INTO audit_log(val) SELECT ? FROM DUAL WHERE '%s' = ?", recDay)
		newPrepSQL := "INSERT INTO brand_new_table_after_deploy(id, amount) VALUES (?, ?)"

		prepMocks := make([]*models.Mock, 0, prepRecs)
		names := make([]string, 0, prepRecs)
		for i := 0; i < prepRecs; i++ {
			name := fmt.Sprintf("prep-%04d", i)
			m := &models.Mock{
				Version: models.GetVersion(),
				Name:    name,
				Kind:    models.MySQL,
				Spec: models.MockSpec{
					Metadata: map[string]string{"type": "config", "database": "shop"},
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(recPrepSQL) + 1)}, Type: "COM_STMT_PREPARE"},
							Message: &mysql.StmtPreparePacket{Command: 0x16, Query: recPrepSQL},
						},
					}},
					MySQLResponses: []mysql.Response{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 12, SequenceID: 1}, Type: "COM_STMT_PREPARE_OK"},
							Message: &mysql.StmtPrepareOkPacket{StatementID: 1, NumColumns: 0, NumParams: 2},
						},
					}},
					ReqTimestampMock: recBase.Add(time.Duration(i) * time.Millisecond),
					ResTimestampMock: recBase.Add(time.Duration(i)*time.Millisecond + time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession, SortOrder: int64(i + 1)},
			}
			prepMocks = append(prepMocks, m)
			names = append(names, name)
		}

		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 4<<20)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(8 << 20)
		for _, m := range prepMocks {
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add prep: %v", err)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		for _, phase := range []string{"gap", "open"} {
			t.Run(phase, func(t *testing.T) {
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "T1", Start: recBase.Add(-5 * time.Second), End: recBase.Add(-1 * time.Second)},
				})
				var diskLoads atomic.Int64
				countedKeys := func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
					return disk.RangeKeys(kind, keys, func(name string, load func() (*models.Mock, error)) bool {
						return visit(name, func() (*models.Mock, error) {
							diskLoads.Add(1)
							return load()
						})
					})
				}
				mm.SetRecordedAll(disk.RangeAll)
				mm.SetRecordedOfKind(disk.RangeKind)
				mm.SetRecordingSource(countedKeys)
				mm.SetMocksWithWindow(nil, prepMocks, models.BaseTime, recBase.Add(time.Hour))
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)
				if phase == "gap" {
					mm.ServeExactTest("T1", nil)
					mm.ReleaseExactTest("T1", recBase.Add(-1*time.Second))
					mm.ServeExactPool("gap1", names)
				} else {
					mm.ServeExactWorker(names)
					mm.ServeExactTest("T1", nil)
				}

				const workers = 200
				var answered atomic.Int64
				var ready, done sync.WaitGroup
				goCh := make(chan struct{})
				ready.Add(workers)
				done.Add(workers)
				hitsBefore := replayer.MySQLPrepShapeCacheHitsForTest()
				for i := 0; i < workers; i++ {
					go func() {
						defer done.Done()
						ready.Done()
						<-goCh
						req := mysql.Request{
							PacketBundle: mysql.PacketBundle{
								Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(newPrepSQL) + 1)}, Type: "COM_STMT_PREPARE"},
								Message: &mysql.StmtPreparePacket{Command: 0x16, Query: newPrepSQL},
							},
						}
						dc := &wire.DecodeContext{Database: "shop"}
						resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
						if err == nil && ok && resp != nil {
							answered.Add(1)
						}
					}()
				}
				ready.Wait()
				start := time.Now()
				close(goCh)
				done.Wait()
				elapsed := time.Since(start)
				loads := diskLoads.Load()
				cacheHits := replayer.MySQLPrepShapeCacheHitsForTest() - hitsBefore
				t.Logf("unrecorded_prepare_text_200c/%s: answered=%d/200 cacheHits=%d diskLoads=%d elapsed=%v", phase, answered.Load(), cacheHits, loads, elapsed)
				if answered.Load() != workers {
					t.Fatalf("unrecorded_prepare_text_200c/%s: want %d synthetic PREPARE_OK, got %d", phase, workers, answered.Load())
				}
				if cacheHits < workers-1 {
					t.Fatalf("unrecorded_prepare_text_200c/%s: expected >= %d shared PREPARE cache hits (1 look for all 200 callers), got %d", phase, workers-1, cacheHits)
				}
				if loads != 0 {
					t.Fatalf("unrecorded_prepare_text_200c/%s: want 0 disk loads, got %d", phase, loads)
				}
			})
		}
	})
}

func TestMySQL_BetweenTests_80InTestRowsBeforeFirstPause_1And200Callers(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	t1Start := recBase.Add(1 * time.Second)
	t1End := recBase.Add(5 * time.Second)
	pause1Start := recBase.Add(6 * time.Second)

	const (
		inTestRows  = 80
		outsideRows = 280
	)
	all := make([]*models.Mock, 0, inTestRows+outsideRows)
	allNames := make([]string, 0, inTestRows+outsideRows)
	// Place 80 test-made rows BEFORE the first pause row, all sharing the
	// same giant write shape so a missing IsHidden filter would burn the
	// 64-look window before reaching the first pause-1 row.
	for i := 0; i < inTestRows; i++ {
		name := fmt.Sprintf("intest-w-%03d", i)
		ts := t1Start.Add(time.Duration(i) * 10 * time.Millisecond)
		q := fmt.Sprintf(
			"INSERT INTO audit_events(id, made, kind) VALUES ('11111111-1111-4111-8111-%012d', '%s', 'hb')",
			i, ts.Format("2006-01-02 15:04:05.000"),
		)
		m := mkPauseQueryMock(name, q, 0, 1, 0x0002, ts, nil)
		m.Spec.Metadata["type"] = "mocks"
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.SortOrder = int64(i + 1)
		all = append(all, m)
		allNames = append(allNames, name)
	}
	for i := 0; i < outsideRows; i++ {
		name := fmt.Sprintf("pause1-w-%03d", i)
		ts := pause1Start.Add(time.Duration(i) * 10 * time.Millisecond)
		q := fmt.Sprintf(
			"INSERT INTO audit_events(id, made, kind) VALUES ('22222222-2222-4222-8222-%012d', '%s', 'hb')",
			i, ts.Format("2006-01-02 15:04:05.000"),
		)
		m := mkPauseQueryMock(name, q, 0, 1, 0x0002, ts, nil)
		m.Spec.Metadata["type"] = "mocks"
		m.TestModeInfo.SortOrder = int64(inTestRows + i + 1)
		all = append(all, m)
		allNames = append(allNames, name)
	}

	for _, callers := range []int{1, 200} {
		t.Run(fmt.Sprintf("%d_callers", callers), func(t *testing.T) {
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "T1", Start: t1Start, End: t1End},
			})
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range all {
					mc := m
					if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
						return nil
					}
				}
				return nil
			})
			mm.SetMocksWithWindow(nil, all, models.BaseTime, recBase.Add(time.Hour))
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)
			mm.ServeExactTest("T1", nil)
			mm.ReleaseExactTest("T1", t1End)
			mm.ServeExactPool("gap1", allNames)

			var answered atomic.Int64
			var ready, done sync.WaitGroup
			goCh := make(chan struct{})
			ready.Add(callers)
			done.Add(callers)
			for i := 0; i < callers; i++ {
				id := i
				go func() {
					defer done.Done()
					ready.Done()
					<-goCh
					q := fmt.Sprintf(
						"INSERT INTO audit_events(id, made, kind) VALUES ('99999999-9999-4999-8999-%012d', '%s', 'hb')",
						id, liveNow.Add(time.Duration(id)*time.Millisecond).Format("2006-01-02 15:04:05.000"),
					)
					req, dc := mkPauseQueryLive(q)
					dc.Database = "shop"
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err == nil && ok && resp != nil {
						answered.Add(1)
					}
				}()
			}
			ready.Wait()
			close(goCh)
			done.Wait()
			if got := answered.Load(); got != int64(callers) {
				t.Fatalf("80 in-test rows before pause1 (%d callers): want %d/%d answered, got %d", callers, callers, callers, got)
			}
		})
	}
}

func TestMySQL_ScenarioRead_B2AndB4_AdminIDAndGiantJSONRead(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	t.Run("B4_admin_id_1digit_beside_moved_date_serves_exact_id", func(t *testing.T) {
		const n = 300
		all := make([]*models.Mock, 0, n)
		names := make([]string, 0, n)
		for i := 1; i <= n; i++ {
			name := fmt.Sprintf("admin-%03d", i)
			q := fmt.Sprintf("SELECT val FROM users WHERE admin_id = %d AND day = '2026-12-26'", i)
			m := mkCountedSelectQueryMock(name, q, fmt.Sprintf("admin-row-%d", i), recBase.Add(time.Duration(i)*time.Millisecond), int64(i))
			m.Spec.Metadata["database"] = "shop"
			all = append(all, m)
			names = append(names, name)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "T1", Start: recBase.Add(-5 * time.Second), End: recBase.Add(-1 * time.Second)},
		})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, all, models.BaseTime, recBase.Add(time.Hour))
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		mm.ServeExactTest("T1", nil)
		mm.ReleaseExactTest("T1", recBase.Add(-1*time.Second))
		mm.ServeExactPool("gap1", names)

		req, dc := mkPauseQueryLive("SELECT val FROM users WHERE admin_id = 2 AND day = '2026-12-28'")
		dc.Database = "shop"
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("admin_id=2 with moved date must be answered: ok=%v err=%v miss=%s", ok, err, miss)
		}
		if got := fmt.Sprintf("%v", resp); !bytes.Contains([]byte(got), []byte("admin-row-2")) {
			t.Fatalf("admin_id=2 got wrong row: %s", got)
		}
	})

	t.Run("B2_giant_bucket_json_read_serves_matching_row_not_row_0", func(t *testing.T) {
		const n = 300
		all := make([]*models.Mock, 0, n)
		names := make([]string, 0, n)
		for i := 1; i <= n; i++ {
			name := fmt.Sprintf("evt-%03d", i)
			q := fmt.Sprintf("SELECT val FROM events WHERE day = '2026-12-26' AND payload = '{\"u\":%d}'", i)
			m := mkCountedSelectQueryMock(name, q, fmt.Sprintf("evt-row-%d", i), recBase.Add(time.Duration(i)*time.Millisecond), int64(i))
			m.Spec.Metadata["database"] = "shop"
			all = append(all, m)
			names = append(names, name)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "T1", Start: recBase.Add(-5 * time.Second), End: recBase.Add(-1 * time.Second)},
		})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, all, models.BaseTime, recBase.Add(time.Hour))
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		mm.ServeExactTest("T1", nil)
		mm.ReleaseExactTest("T1", recBase.Add(-1*time.Second))
		mm.ServeExactPool("gap1", names)

		req, dc := mkPauseQueryLive("SELECT val FROM events WHERE day = '2026-12-28' AND payload = '{\"u\":200}'")
		dc.Database = "shop"
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("payload={u:200} with moved date must be answered: ok=%v err=%v miss=%s", ok, err, miss)
		}
		if got := fmt.Sprintf("%v", resp); !bytes.Contains([]byte(got), []byte("evt-row-200")) {
			t.Fatalf("payload={u:200} got wrong row (expected evt-row-200): %s", got)
		}
	})
}
