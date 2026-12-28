package replayer_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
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
	if len(mocks) < 100 {
		t.Fatalf("expected >=100 rec30 mocks, got %d", len(mocks))
	}
	for i, m := range mocks {
		m.DeriveLifetime()
		m.TestModeInfo.SortOrder = int64(i + 1)
	}
	return mocks
}

func stageRec30RealMockManager(t *testing.T, mocks []*models.Mock, liveClock time.Time, openTest bool) *proxy.MockManager {
	t.Helper()
	t1Start := time.Date(2026, 12, 27, 13, 1, 51, 56590719, time.UTC)
	t1End := time.Date(2026, 12, 27, 13, 1, 51, 210145621, time.UTC)
	t2Start := time.Date(2026, 12, 27, 13, 1, 53, 221000000, time.UTC)
	t2End := time.Date(2026, 12, 27, 13, 1, 53, 372000000, time.UTC)

	var (
		ownT1    []*models.Mock
		outside  []*models.Mock
		outNames []string
		conns    []*models.Mock
	)
	for _, m := range mocks {
		if m.TestModeInfo.Lifetime == models.LifetimeConnection {
			conns = append(conns, m)
			continue
		}
		ts := m.Spec.ReqTimestampMock
		if !ts.Before(t1Start) && !ts.After(t1End) {
			ownT1 = append(ownT1, m)
		} else {
			outside = append(outside, m)
			outNames = append(outNames, m.Name)
		}
	}
	if len(ownT1) < 10 || len(outside) < 80 {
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
	allSession := append(append([]*models.Mock(nil), conns...), outside...)
	mm.SetMocksWithWindow(ownT1, allSession, models.BaseTime, t2End.Add(time.Hour))
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)
	if openTest {
		mm.ServeExactWorker(outNames)
		mm.ServeExactTest("get-t-by-id-1", ownT1)
	} else {
		mm.ServeExactTest("get-t-by-id-1", ownT1)
		mm.ReleaseExactTest("get-t-by-id-1", t1End)
		mm.ServeExactPool("gap1", outNames)
	}
	if dvOpts := integrations.DynamicValOptions(mm, time.Time{}); dvOpts.IndexIncomplete {
		t.Fatalf("precondition: expected complete origin index for rec30 fixture, got IndexIncomplete=true skipped=%v", dvOpts.SkippedBodies)
	}
	return mm
}

func TestMySQL_Rec30RealBytes_Frozen30x2RepeatedRenewal(t *testing.T) {
	ctx := context.Background()
	mocks := loadRec30SampleMocks(t)
	const lockPrepSQL = "UPDATE shedlock SET lock_until = ?, locked_at = ?, locked_by = ? WHERE name = ?"

	t.Run("open_test_lock_and_lockp_and_write_repeated_identical_answered", func(t *testing.T) {
		liveClock := time.Date(2026, 12, 28, 13, 2, 21, 0, time.UTC)
		mm := stageRec30RealMockManager(t, mocks, liveClock, true)
		baseAt := time.Date(2026, 12, 27, 13, 2, 19, 6000000, time.UTC)

		// Replay 6 pairs (12 calls each, exceeding the 5-6 own mocks in
		// get-t-by-id-1) of identical frozen+30s lock (COM_QUERY), lockp
		// (COM_STMT_EXECUTE), and write (COM_QUERY) calls while get-t-by-id-1
		// is open. All 12/12 must answer with 0 refusals.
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
