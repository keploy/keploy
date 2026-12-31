//go:build nightly

package replayer_test

import (
	"context"
	"fmt"
	"runtime"
	"runtime/debug"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestMySQL_BodyKey_JSONContainsAndParams_1300Calls_30000_Nightly covers the
// 30,000-row COM_QUERY JSON_CONTAINS stress cases moved behind -tags nightly
// while exec_5000_{between,open} (>4,096 giant cohort) and query_1900_{between,open}
// run on every PR in TestMySQL_BodyKey_JSONContainsAndParams_1300Calls_DiskReadAndBuildCounters.
func TestMySQL_BodyKey_JSONContainsAndParams_1300Calls_30000_Nightly(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	const recDay = "2026-12-28"
	const liveDay = "2026-12-29"

	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(45 * time.Second)},
		{TestCase: "T3", Start: t0.Add(70 * time.Second), End: t0.Add(75 * time.Second)},
		{TestCase: "T4", Start: t0.Add(100 * time.Second), End: t0.Add(105 * time.Second)},
	}
	pauseAt := []time.Time{
		t0.Add(20 * time.Second),
		t0.Add(50 * time.Second),
		t0.Add(80 * time.Second),
	}

	for _, sc := range []struct {
		name     string
		openTest bool
	}{
		{name: "query_30000_between", openTest: false},
		{name: "query_30000_open", openTest: true},
	} {
		t.Run(sc.name, func(t *testing.T) {
			runtime.GC()
			debug.FreeOSMemory()
			prevLim := debug.SetMemoryLimit(850 << 20)
			t.Cleanup(func() {
				debug.SetMemoryLimit(prevLim)
				runtime.GC()
				debug.FreeOSMemory()
			})
			const nRecs = 30000
			allMocks := make([]*models.Mock, 0, nRecs)
			poolNames := make([]string, 0, nRecs)
			for i := 0; i < nRecs; i++ {
				p := i % len(pauseAt)
				ts := pauseAt[p].Add(time.Duration(i) * time.Microsecond)
				name := fmt.Sprintf("bk-%05d", i)
				body := fmt.Sprintf(
					`{"request_id":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"open"}]}`,
					r11UUID(100000+i), recDay,
				)
				sqlText := fmt.Sprintf("SELECT value FROM settings WHERE JSON_CONTAINS('%s', tag) LIMIT 1", body)
				m := mkBodyKeyTextSelectMock(name, sqlText, "own-open", ts, int64(i+1))
				allMocks = append(allMocks, m)
				poolNames = append(poolNames, name)
			}

			mm, _, diskLoads, shapeIndexScans := setupMySQLBodyKeyDiskEnv(
				t, allMocks, poolNames, windows, t0, liveNow, sc.openTest, 1,
			)

			const totalCalls = 1300
			slowBefore := replayer.MySQLShapeBucketSlowPathCallsForTest()
			sessBefore := replayer.MySQLSessionShapeBuildCountForTest()
			var maxReadsAfterPrime int64
			for c := 0; c < totalCalls; c++ {
				liveBody := fmt.Sprintf(
					`{"request_id":"%s","filters":[{"field":"created_at","op":"gte","value":"%s"},{"field":"status","op":"eq","value":"open"}]}`,
					r11UUID(900000+c), liveDay,
				)
				liveSQL := fmt.Sprintf("SELECT value FROM settings WHERE JSON_CONTAINS('%s', tag) LIMIT 1", liveBody)
				req, dc := mkBodyKeyTextSelectLive(liveSQL)
				before := diskLoads.Load()
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				readsThisCall := diskLoads.Load() - before
				if err != nil || !ok || resp == nil || firstRowString(resp) != "own-open" {
					t.Fatalf("call %d/%d failed: ok=%v got=%q err=%v miss=%s", c+1, totalCalls, ok, firstRowString(resp), err, miss)
				}
				if c > 0 {
					if readsThisCall > maxReadsAfterPrime {
						maxReadsAfterPrime = readsThisCall
					}
					if readsThisCall > 64 {
						t.Fatalf("call %d/%d read %d recordings from disk (want <= 64)", c+1, totalCalls, readsThisCall)
					}
				}
			}
			if scans := shapeIndexScans.Load(); scans > 1 {
				t.Fatalf("1,300 calls triggered %d shape index builds/scans (want <= 1)", scans)
			}
			if sessBuilds := replayer.MySQLSessionShapeBuildCountForTest() - sessBefore; sessBuilds > 1 {
				t.Fatalf("1,300 calls triggered %d session shape snapshot rebuilds (want <= 1)", sessBuilds)
			}
			if bkEntries := integrations.BodyKeyStoreEntryCount(mm); bkEntries > 1 {
				t.Fatalf("body-key store retained %d entries after 1,300 calls (want <= 1)", bkEntries)
			}
			if slowDelta := replayer.MySQLShapeBucketSlowPathCallsForTest() - slowBefore; slowDelta != 0 {
				t.Fatalf("giant cohort triggered %d slow-path scans (want 0)", slowDelta)
			}
		})
	}
}
