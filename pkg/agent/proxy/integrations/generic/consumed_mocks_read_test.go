package generic_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func genericConsumedHasName(mm *proxy.MockManager, name string) bool {
	for _, st := range mm.GetConsumedMocks() {
		if st.Name == name {
			return true
		}
	}
	return false
}

// TestGenericAndTDS_ShapeBucketRead_RecordedInGetConsumedMocks verifies that
// every Generic and SQL Server (TDS) read answered via the ShapeBucket fast
// paths (gap read, exact-serving open read, and non-snapshot open read) marks
// the answered recording on the real MockManager so GetConsumedMocks includes
// it (preventing --remove-unused-mocks from deleting live recordings) while
// keeping reads repeatable across sequential and 200-caller concurrent runs.
func TestGenericAndTDS_ShapeBucketRead_RecordedInGetConsumedMocks(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recDay := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveDay := recDay.Add(24 * time.Hour)
	meta := map[string]string{"type": "config", "connID": "1"}
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: recDay.Add(5 * time.Second), End: recDay.Add(10 * time.Second)},
		{TestCase: "test-2", Start: recDay.Add(40 * time.Second), End: recDay.Add(45 * time.Second)},
	}

	type modeKind int
	const (
		modeGap modeKind = iota
		modeOpenExactSnap
		modeOpenWindowNoSnap
	)

	type matrixCase struct {
		name    string
		isTDS   bool
		size    int
		mode    modeKind
		callers int
	}

	cases := []matrixCase{
		// Generic plain-text reads: small (20) & big (320), gap & open (both exits), 1c & 200c
		{name: "generic_small_gap_1c", isTDS: false, size: 20, mode: modeGap, callers: 1},
		{name: "generic_small_gap_200c", isTDS: false, size: 20, mode: modeGap, callers: 200},
		{name: "generic_small_open_snap_1c", isTDS: false, size: 20, mode: modeOpenExactSnap, callers: 1},
		{name: "generic_small_open_snap_200c", isTDS: false, size: 20, mode: modeOpenExactSnap, callers: 200},
		{name: "generic_small_open_nosnap_1c", isTDS: false, size: 20, mode: modeOpenWindowNoSnap, callers: 1},
		{name: "generic_big_gap_1c", isTDS: false, size: 320, mode: modeGap, callers: 1},
		{name: "generic_big_gap_200c", isTDS: false, size: 320, mode: modeGap, callers: 200},
		{name: "generic_big_open_snap_1c", isTDS: false, size: 320, mode: modeOpenExactSnap, callers: 1},
		{name: "generic_big_open_snap_200c", isTDS: false, size: 320, mode: modeOpenExactSnap, callers: 200},
		{name: "generic_big_open_nosnap_200c", isTDS: false, size: 320, mode: modeOpenWindowNoSnap, callers: 200},
		// SQL Server (TDS) reads: small (20) & big (320), gap & open (both exits), 1c & 200c
		{name: "tds_small_gap_1c", isTDS: true, size: 20, mode: modeGap, callers: 1},
		{name: "tds_small_gap_200c", isTDS: true, size: 20, mode: modeGap, callers: 200},
		{name: "tds_small_open_snap_1c", isTDS: true, size: 20, mode: modeOpenExactSnap, callers: 1},
		{name: "tds_small_open_snap_200c", isTDS: true, size: 20, mode: modeOpenExactSnap, callers: 200},
		{name: "tds_small_open_nosnap_1c", isTDS: true, size: 20, mode: modeOpenWindowNoSnap, callers: 1},
		{name: "tds_big_gap_1c", isTDS: true, size: 320, mode: modeGap, callers: 1},
		{name: "tds_big_gap_200c", isTDS: true, size: 320, mode: modeGap, callers: 200},
		{name: "tds_big_open_snap_1c", isTDS: true, size: 320, mode: modeOpenExactSnap, callers: 1},
		{name: "tds_big_open_snap_200c", isTDS: true, size: 320, mode: modeOpenExactSnap, callers: 200},
		{name: "tds_big_open_nosnap_200c", isTDS: true, size: 320, mode: modeOpenWindowNoSnap, callers: 200},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t1Own := makeTDSGenericMock("own-t1", []byte("READ own 1000001 2026-12-27\n"), []byte("own-1000001\n"),
				recDay.Add(7*time.Second), map[string]string{"type": "mocks", "connID": "1"}, models.LifetimePerTest)
			t1Own.TestModeInfo.IsFiltered = true
			t2Own := makeTDSGenericMock("own-t2", []byte("READ own 1000002 2026-12-27\n"), []byte("own-1000002\n"),
				recDay.Add(42*time.Second), map[string]string{"type": "mocks", "connID": "1"}, models.LifetimePerTest)
			t2Own.TestModeInfo.IsFiltered = true

			bg := make([]*models.Mock, tc.size)
			bgNames := make([]string, tc.size)
			for i := 0; i < tc.size; i++ {
				id := fmt.Sprintf("%d", 1500000+i)
				nm := fmt.Sprintf("rec-%04d", i)
				var reqBytes, respBytes []byte
				if tc.isTDS {
					reqBytes = buildTDSDatedSelectRPC(id, "2026-12-27")
					respBytes = mkTDSPauseRowResp("own-" + id)
				} else {
					reqBytes = []byte(fmt.Sprintf("READ own %s 2026-12-27\n", id))
					respBytes = []byte(fmt.Sprintf("own-%s\n", id))
				}
				bg[i] = makeTDSGenericMock(nm, reqBytes, respBytes,
					recDay.Add(15*time.Second+time.Duration(i)*time.Millisecond), meta, models.LifetimeSession)
				bgNames[i] = nm
			}

			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveDay, true })
			mm.SeedRecordedWindows(windows)
			all := append([]*models.Mock{t1Own, t2Own}, bg...)
			seedRecordedAllForTest(mm, all)

			switch tc.mode {
			case modeGap:
				mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, liveDay.Add(time.Hour))
				mm.ServeExactTest("test-1", []*models.Mock{t1Own})
				mm.ServeExactPool("after-test-1", bgNames)
			case modeOpenExactSnap:
				mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, liveDay.Add(time.Hour))
				mm.SetMocksWithWindow([]*models.Mock{t2Own}, bg, windows[1].Start, windows[1].End)
				mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
				mm.ServeExactTest("test-2", []*models.Mock{t2Own})
			case modeOpenWindowNoSnap:
				mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, liveDay.Add(time.Hour))
				mm.SetMocksWithWindow([]*models.Mock{t2Own}, bg, windows[1].Start, windows[1].End)
			}

			targetIdx := tc.size / 2
			targetID := fmt.Sprintf("%d", 1500000+targetIdx)
			wantName := fmt.Sprintf("rec-%04d", targetIdx)
			var liveReq []byte
			if tc.isTDS {
				liveReq = buildTDSDatedSelectRPC(targetID, "2026-12-28")
			} else {
				liveReq = []byte(fmt.Sprintf("READ own %s 2026-12-28\n", targetID))
			}

			if tc.callers == 1 {
				// Call twice to prove reads remain repeatable after being marked consumed.
				for attempt := 1; attempt <= 2; attempt++ {
					ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveReq}, mm)
					if err != nil {
						t.Fatalf("attempt %d FuzzyMatchForTest err: %v", attempt, err)
					}
					if !ok || len(resp) == 0 {
						t.Fatalf("attempt %d expected repeatable read answer for %s, got ok=%v respLen=%d", attempt, wantName, ok, len(resp))
					}
				}
			} else {
				start := make(chan struct{})
				var wg sync.WaitGroup
				var answered, failed atomic.Int64
				for i := 0; i < tc.callers; i++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
						defer cancel()
						ok, resp, err := generic.FuzzyMatchForTest(cctx, logger, [][]byte{liveReq}, mm)
						if err != nil || !ok || len(resp) == 0 {
							failed.Add(1)
							return
						}
						answered.Add(1)
					}()
				}
				close(start)
				wg.Wait()
				if failed.Load() != 0 || answered.Load() != int64(tc.callers) {
					t.Fatalf("expected all %d concurrent repeatable reads to answer, got answered=%d failed=%d",
						tc.callers, answered.Load(), failed.Load())
				}
			}

			if !genericConsumedHasName(mm, wantName) {
				t.Fatalf("answered read mock %q missing from GetConsumedMocks() (would be deleted by --remove-unused-mocks)", wantName)
			}
		})
	}
}
