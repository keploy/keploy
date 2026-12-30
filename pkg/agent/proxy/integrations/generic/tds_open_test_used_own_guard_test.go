package generic_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestSQLServer_OpenTest_NeverRepeatUsedOwnForNewID verifies that in SQL Server
// with a test open, once the test's own recordings are used (whether by new IDs
// or by recorded IDs, partially or completely), a subsequent call with a
// brand-new ID never receives a used own row again -- it gets a marked outside
// recording if one matches, or is refused if none matches; while a recorded
// outside ID still returns its own outside recording.
func TestSQLServer_OpenTest_NeverRepeatUsedOwnForNewID(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)

	mkOwnRPC := func(id string) []byte {
		return buildTDSPauseRPC(
			"SELECT value FROM own WHERE id = @p1",
			"@p1 nvarchar(36)",
			[]string{"@p1"},
			[]string{id},
		)
	}
	mkUUID := func(tag string, n int) string {
		h := sha256.Sum256([]byte(fmt.Sprintf("tds-open-own-%s-%d", tag, n)))
		h[6] = (h[6] & 0x0f) | 0x40
		h[8] = (h[8] & 0x3f) | 0x80
		return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
			h[0:4], h[4:6], h[6:8], h[8:10], h[10:16])
	}

	buildEnv := func(t *testing.T, withMarkedOutside bool) (
		mm *proxy.MockManager,
		ownIDs []string,
		outsideID0 string,
		markedID string,
	) {
		t.Helper()
		t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), recTS.Add(11*time.Second), models.LifetimePerTest)
		t1Own.TestModeInfo.IsFiltered = true

		const ownN = 5
		ownIDs = make([]string, ownN)
		t2Own := make([]*models.Mock, 0, ownN)
		for i := 0; i < ownN; i++ {
			id := mkUUID("own", i+1)
			ownIDs[i] = id
			m := mkFinalReviewBinMock(
				fmt.Sprintf("own-%d", i),
				mkOwnRPC(id),
				[]byte(fmt.Sprintf("own-row-%d", i)),
				recTS.Add(31*time.Second+time.Duration(i)*10*time.Millisecond),
				models.LifetimePerTest,
			)
			m.TestModeInfo.IsFiltered = true
			t2Own = append(t2Own, m)
		}

		const bgN = 300
		bgMocks := make([]*models.Mock, 0, bgN)
		bgNames := make([]string, 0, bgN)
		outsideID0 = mkUUID("bg", 1)
		markedID = mkUUID("marked", 42)
		for i := 0; i < bgN; i++ {
			id := mkUUID("bg", i+1)
			nm := fmt.Sprintf("bg-%03d", i)
			resp := fmt.Sprintf("bg-row-%03d", i)
			if withMarkedOutside && i == 150 {
				id = markedID
				nm = "bg-marked"
				resp = "marked-outside-row"
			}
			m := mkFinalReviewBinMock(
				nm,
				mkOwnRPC(id),
				[]byte(resp),
				recTS.Add(21*time.Second+time.Duration(i)*10*time.Millisecond),
				models.LifetimeSession,
			)
			if withMarkedOutside && i == 150 {
				m.Noise = []string{"^" + markedID + "$"}
			}
			bgMocks = append(bgMocks, m)
			bgNames = append(bgNames, nm)
		}

		mm = proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
		all := make([]*models.Mock, 0, 1+len(t2Own)+len(bgMocks))
		all = append(all, t1Own)
		all = append(all, t2Own...)
		all = append(all, bgMocks...)
		seedRecordedAllForTest(mm, all)
		filtered := append([]*models.Mock{t1Own}, t2Own...)
		mm.SetMocksWithWindow(filtered, bgMocks, models.BaseTime, liveNow.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
		mm.ServeExactTest("test-2", t2Own)
		return mm, ownIDs, outsideID0, markedID
	}

	t.Run("marked_outside_1c_and_200c_new_ids", func(t *testing.T) {
		mm1, _, _, _ := buildEnv(t, true)
		seen1 := make(map[string]int)
		for i := 0; i < 5; i++ {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkOwnRPC(mkUUID("live1c", i+1))}, mm1)
			if err != nil || !ok {
				t.Fatalf("1c call %d/5: want own answer, got ok=%v err=%v", i+1, ok, err)
			}
			got := decodeGenericRespData(t, resp)
			if !strings.HasPrefix(got, "own-") {
				t.Fatalf("1c call %d/5: want own-* row, got %q", i+1, got)
			}
			seen1[got]++
		}
		if len(seen1) != 5 {
			t.Fatalf("1c x5: expected 5 distinct own rows, got %v", seen1)
		}
		ok6, resp6, err6 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkOwnRPC(mkUUID("live1c", 99))}, mm1)
		if err6 != nil || !ok6 || decodeGenericRespData(t, resp6) != "marked-outside-row" {
			t.Fatalf("1c call 6 (after 5 own used): want marked-outside-row, got ok=%v resp=%q err=%v", ok6, decodeGenericRespData(t, resp6), err6)
		}

		mm200, _, _, _ := buildEnv(t, true)
		const callers = 200
		var mu sync.Mutex
		counts := make(map[string]int)
		var refused atomic.Int64
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(callers)
		for c := 0; c < callers; c++ {
			go func(idx int) {
				defer wg.Done()
				<-start
				ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkOwnRPC(mkUUID("live200m", idx+1))}, mm200)
				if err != nil || !ok {
					refused.Add(1)
					return
				}
				got := decodeGenericRespData(t, resp)
				mu.Lock()
				counts[got]++
				mu.Unlock()
			}(c)
		}
		close(start)
		wg.Wait()

		if refused.Load() != 0 {
			t.Fatalf("200c marked: expected 0 refusals, got %d (counts=%v)", refused.Load(), counts)
		}
		ownDistinct := 0
		ownTotal := 0
		for k, v := range counts {
			if strings.HasPrefix(k, "own-") {
				ownDistinct++
				ownTotal += v
				if v != 1 {
					t.Fatalf("200c marked: used own row %q handed out %d times (must be 1); counts=%v", k, v, counts)
				}
			}
		}
		if ownDistinct != 5 || ownTotal != 5 || counts["marked-outside-row"] != 195 {
			t.Fatalf("200c marked: want 5 distinct own (1 each) + 195 marked-outside-row, got ownDistinct=%d ownTotal=%d counts=%v", ownDistinct, ownTotal, counts)
		}
	})

	t.Run("unmarked_outside_200c_new_ids_refuses_after_5_own", func(t *testing.T) {
		mm, _, _, _ := buildEnv(t, false)
		const callers = 200
		var mu sync.Mutex
		counts := make(map[string]int)
		var refused atomic.Int64
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(callers)
		for c := 0; c < callers; c++ {
			go func(idx int) {
				defer wg.Done()
				<-start
				ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkOwnRPC(mkUUID("live200u", idx+1))}, mm)
				if err != nil || !ok {
					refused.Add(1)
					return
				}
				got := decodeGenericRespData(t, resp)
				mu.Lock()
				counts[got]++
				mu.Unlock()
			}(c)
		}
		close(start)
		wg.Wait()

		ownTotal := 0
		for k, v := range counts {
			if strings.HasPrefix(k, "own-") {
				ownTotal += v
				if v != 1 {
					t.Fatalf("200c unmarked: used own row %q handed out %d times (must be 1); counts=%v", k, v, counts)
				}
			} else {
				t.Fatalf("200c unmarked: unexpected foreign row %q (%d times)", k, v)
			}
		}
		if ownTotal != 5 || refused.Load() != 195 {
			t.Fatalf("200c unmarked: want 5 own + 195 refused, got ownTotal=%d refused=%d counts=%v", ownTotal, refused.Load(), counts)
		}
	})

	t.Run("recorded_ids_consume_own_then_new_id_never_gets_used_own", func(t *testing.T) {
		for _, withMarked := range []bool{true, false} {
			name := "unmarked"
			if withMarked {
				name = "marked"
			}
			t.Run(name, func(t *testing.T) {
				mm, ownIDs, outsideID0, _ := buildEnv(t, withMarked)
				for i, id := range ownIDs {
					ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkOwnRPC(id)}, mm)
					want := fmt.Sprintf("own-row-%d", i)
					if err != nil || !ok || decodeGenericRespData(t, resp) != want {
						t.Fatalf("recorded own %d: want %q, got ok=%v resp=%q err=%v", i, want, ok, decodeGenericRespData(t, resp), err)
					}
				}
				okSame, respSame, errSame := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkOwnRPC(ownIDs[0])}, mm)
				if errSame != nil || !okSame || decodeGenericRespData(t, respSame) != "own-row-0" {
					t.Fatalf("repeat same recorded own ID: want %q, got ok=%v resp=%q err=%v", "own-row-0", okSame, decodeGenericRespData(t, respSame), errSame)
				}
				okNew, respNew, errNew := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkOwnRPC(mkUUID("liveafterrec", 1))}, mm)
				gotNew := decodeGenericRespData(t, respNew)
				if withMarked {
					if errNew != nil || !okNew || gotNew != "marked-outside-row" {
						t.Fatalf("new ID after recorded-ID own consume (marked): want marked-outside-row, got ok=%v resp=%q err=%v", okNew, gotNew, errNew)
					}
				} else {
					if errNew != nil || okNew {
						t.Fatalf("new ID after recorded-ID own consume (unmarked): MUST refuse, got ok=%v resp=%q err=%v", okNew, gotNew, errNew)
					}
				}
				okOut, respOut, errOut := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkOwnRPC(outsideID0)}, mm)
				wantOut := "bg-row-000"
				if errOut != nil || !okOut || decodeGenericRespData(t, respOut) != wantOut {
					t.Fatalf("recorded outside ID: want %q, got ok=%v resp=%q err=%v", wantOut, okOut, decodeGenericRespData(t, respOut), errOut)
				}
			})
		}
	})

	t.Run("partial_prespend_own0_by_recorded_id_then_5_new_ids", func(t *testing.T) {
		for _, withMarked := range []bool{true, false} {
			name := "unmarked"
			if withMarked {
				name = "marked"
			}
			t.Run(name, func(t *testing.T) {
				mm, ownIDs, _, _ := buildEnv(t, withMarked)
				// Spend ONLY own-0 using its exact recorded ID; own-1..own-4 stay unspent.
				ok0, resp0, err0 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkOwnRPC(ownIDs[0])}, mm)
				if err0 != nil || !ok0 || decodeGenericRespData(t, resp0) != "own-row-0" {
					t.Fatalf("prespend own-0: want own-row-0, got ok=%v resp=%q err=%v", ok0, decodeGenericRespData(t, resp0), err0)
				}
				// Next 4 new IDs must get own-1..own-4 (never own-0).
				seen := make(map[string]int)
				for i := 0; i < 4; i++ {
					ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkOwnRPC(mkUUID("partial", i+1))}, mm)
					if err != nil || !ok {
						t.Fatalf("partial new call %d/4: want remaining own row, got ok=%v err=%v", i+1, ok, err)
					}
					got := decodeGenericRespData(t, resp)
					if got == "own-row-0" || !strings.HasPrefix(got, "own-row-") {
						t.Fatalf("partial new call %d/4: got %q (must be own-row-1..4, never spent own-row-0)", i+1, got)
					}
					seen[got]++
				}
				if len(seen) != 4 {
					t.Fatalf("partial new calls 1..4: want 4 distinct remaining own rows, got %v", seen)
				}
				// Call 5 with a new ID must get marked-outside-row (if marked) or refuse (if unmarked), never own-0.
				ok5, resp5, err5 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkOwnRPC(mkUUID("partial", 5))}, mm)
				got5 := decodeGenericRespData(t, resp5)
				if withMarked {
					if err5 != nil || !ok5 || got5 != "marked-outside-row" {
						t.Fatalf("partial call 5 (marked): want marked-outside-row, got ok=%v resp=%q err=%v", ok5, got5, err5)
					}
				} else {
					if err5 != nil || ok5 {
						t.Fatalf("partial call 5 (unmarked): MUST refuse, got ok=%v resp=%q err=%v", ok5, got5, err5)
					}
				}
			})
		}
	})
}
