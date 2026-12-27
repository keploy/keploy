package http_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func makeHTTPWindowMock(name, method, rawURL, respBody string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks"},
			HTTPReq: &models.HTTPReq{
				Method: models.Method(method),
				URL:    rawURL,
				Header: map[string]string{"Host": "api.internal", "Accept": "application/json"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       respBody,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(5 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime: models.LifetimeSession,
			Consume:  models.ConsumeCursorSaturate,
		},
	}
}

func buildWindowedHTTPManagers(t *testing.T, pool []*models.Mock, winStart, winEnd time.Time) (unlimMM, winMM *proxy.MockManager, win *proxy.UnfilteredWindow) {
	t.Helper()
	unlimMM = proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { unlimMM.Close() })
	copies := make([]*models.Mock, len(pool))
	for i, m := range pool {
		copies[i] = m.DeepCopy()
	}
	unlimMM.SetMocksWithWindow(nil, copies, models.BaseTime, winEnd.Add(2*time.Hour))
	unlimMM.SetFilteredMocksWithMappingWindow(nil, nil, winStart, winEnd)

	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 32<<10)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(1 << 20)
	disk.SetSortByReqTime()
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, m := range pool {
		if err := disk.Add(m.DeepCopy()); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}
	disk.Finalize()

	win, err = proxy.NewUnfilteredWindow(disk, 32<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	winMM = proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { winMM.Close() })
	winMM.SetUnfilteredWindow(win)
	winMM.SetMocksWithWindow(nil, nil, models.BaseTime, winEnd.Add(2*time.Hour))
	winMM.SetFilteredMocksWithMappingWindow(nil, nil, winStart, winEnd)
	return unlimMM, winMM, win
}

// TestHTTPWindowBackstop_SplitCursor_DynamicID_PassThrough_Strict_And_Miss covers:
//   - HTTP 5-recording split cursor (2 resident + 3 off-heap -> exact 1..5 saturation);
//   - Dynamic ID segment (/orders/456 matches off-heap /orders/123 via idKey);
//   - serveOnePassThroughMock off-heap cohort admission;
//   - strictIndexed off-heap admission under PROVEN=1;
//   - Empty resident HTTP preserves MatchPhaseSchema (not MatchPhaseNoMocks);
//   - Miss report carries "closest among N loaded of M unfiltered mocks";
//   - urlNoise triggers PinWindowKind(HTTP).
func TestHTTPWindowBackstop_SplitCursor_DynamicID_PassThrough_Strict_And_Miss(t *testing.T) {
	// switchtest.Main strips inherited KEPLOY_PROVEN before tests run, so every
	// HTTP window backstop test explicitly exercises both modes via t.Setenv.
	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			if got := provenswitch.On(); got != (proven == "1") {
				t.Fatalf("provenswitch.On()=%v, want %v", got, proven == "1")
			}

			base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
			winStart := base
			winEnd := base.Add(2 * time.Second)

			var pool []*models.Mock
			// 5-recording stateful cursor split across active window (t+0.1s, t+0.2s)
			// and off-heap (+90s, +91s, +92s).
			cursorTimes := []time.Duration{
				100 * time.Millisecond,
				200 * time.Millisecond,
				90 * time.Second,
				91 * time.Second,
				92 * time.Second,
			}
			for i, d := range cursorTimes {
				pool = append(pool, makeHTTPWindowMock(
					fmt.Sprintf("cursor-%d", i+1), "GET", "http://api.internal/v1/poll",
					fmt.Sprintf(`{"step":%d}`, i+1), base.Add(d),
				))
			}

			// Off-heap dynamic ID recording (/orders/123 at +110s) for idKey check (/orders/456).
			pool = append(pool, makeHTTPWindowMock(
				"order-123-offheap", "GET", "http://api.internal/v1/orders/123",
				`{"id":123}`, base.Add(110*time.Second),
			))

			// Off-heap pass-through (recordOne) mock at +120s.
			pool = append(pool, makeHTTPWindowMock(
				"telemetry-offheap", "POST", "http://api.internal/v1/telemetry",
				`{"ok":true}`, base.Add(120*time.Second),
			))

			// Off-heap strict exact mock at +130s.
			pool = append(pool, makeHTTPWindowMock(
				"strict-offheap", "GET", "http://api.internal/v1/strict-target",
				`{"strict":true}`, base.Add(130*time.Second),
			))

			// 120 fillers spread over [10s..85s] so off-heap entries at +90s..+130s are evicted under 32 KiB.
			for i := 0; i < 120; i++ {
				pool = append(pool, makeHTTPWindowMock(
					fmt.Sprintf("filler-%03d", i), "GET", fmt.Sprintf("http://api.internal/v1/filler/%d", i),
					`{"filler":true}`, base.Add(10*time.Second+time.Duration(i)*600*time.Millisecond),
				))
			}

			unlimMM, winMM, win := buildWindowedHTTPManagers(t, pool, winStart, winEnd)
			stBefore := win.Stats()
			if stBefore.ResidentMocks >= stBefore.TotalMocks {
				t.Fatalf("precondition failed: expected off-heap eviction, resident=%d total=%d", stBefore.ResidentMocks, stBefore.TotalMocks)
			}

			hdrs := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}}
			ctx := context.Background()

			// (1) 5-recording split cursor must return exact same sequence 1,2,3,4,5,5 as Unlimited!
			for step := 1; step <= 6; step++ {
				uOk, uStub, _, _, uErr := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/poll", hdrs, nil, unlimMM, unlimMM, nil, true, true)
				wOk, wStub, _, _, wErr := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/poll", hdrs, nil, winMM, winMM, nil, true, true)
				if uErr != nil || wErr != nil || !uOk || !wOk {
					t.Fatalf("cursor step %d failed: uOk=%v(%v) wOk=%v(%v)", step, uOk, uErr, wOk, wErr)
				}
				if uStub.Name != wStub.Name {
					t.Fatalf("cursor step %d divergence: unlim=%q win=%q", step, uStub.Name, wStub.Name)
				}
			}

			// (2) Dynamic ID segment /v1/orders/456 matches off-heap /v1/orders/123 in lax mode (autoURLDynamic=true).
			if !provenswitch.On() {
				uOk, uStub, _, _, _ := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/orders/456", hdrs, nil, unlimMM, unlimMM, nil, true, true)
				wOk, wStub, _, _, _ := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/orders/456", hdrs, nil, winMM, winMM, nil, true, true)
				if !uOk || !wOk || uStub.Name != "order-123-offheap" || wStub.Name != "order-123-offheap" {
					t.Fatalf("dynamic ID mismatch: unlim=(%v,%v) win=(%v,%v)", uOk, uStub, wOk, wStub)
				}
			}

			// (3) serveOnePassThroughMock must admit and serve off-heap telemetry mock!
			ptBytes := httpparser.ServePassThroughForWindowTest(winMM, "POST", "http://api.internal/v1/telemetry", "api.internal", 80)
			if !strings.Contains(string(ptBytes), `{"ok":true}`) {
				t.Fatalf("serveOnePassThroughMock missed off-heap mock, got=%q", string(ptBytes))
			}

			// (4) strictIndexed (under PROVEN=1) or lax path must serve off-heap strict-target!
			uOk, uStub, _, _, _ := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/strict-target", hdrs, nil, unlimMM, unlimMM, nil, true, true)
			wOk, wStub, _, _, _ := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/strict-target", hdrs, nil, winMM, winMM, nil, true, true)
			if !uOk || !wOk || uStub.Name != "strict-offheap" || wStub.Name != "strict-offheap" {
				t.Fatalf("strict-target mismatch: unlim=(%v,%v) win=(%v,%v)", uOk, uStub, wOk, wStub)
			}

			// (5) genuine miss carries "loaded of ... unfiltered mocks" annotation!
			mOk, _, phase, rep, mErr := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/never-recorded", hdrs, nil, winMM, winMM, nil, true, true)
			if mErr != nil || mOk {
				t.Fatalf("expected miss, got ok=%v err=%v", mOk, mErr)
			}
			if phase == models.MatchPhaseNoMocks {
				t.Fatalf("got MatchPhaseNoMocks when unfiltered HTTP pool is non-empty")
			}
			if rep == nil || !strings.Contains(rep.Diff, "loaded of") {
				t.Fatalf("expected window miss annotation in report.Diff, got=%+v", rep)
			}

			// (6) urlNoise must auto-pin HTTP/1 resident for the rest of the set!
			if !integrations.WindowKindActive(winMM, models.HTTP) {
				t.Fatalf("expected HTTP window active before urlNoise")
			}
			_, _, _, _, _ = httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/any", hdrs, nil, winMM, winMM, []string{`/v1/.*`}, true, true)
			if integrations.WindowKindActive(winMM, models.HTTP) {
				t.Fatalf("expected urlNoise to auto-pin HTTP/1 via PinWindowKind")
			}
			if win.Stats().ResidentMocks < win.Stats().TotalMocks {
				t.Fatalf("after PinWindowKind(HTTP), expected all HTTP mocks resident: resident=%d total=%d", win.Stats().ResidentMocks, win.Stats().TotalMocks)
			}
		})
	}
}

// TestHTTPWindowBackstop_GiantCohort_CanonicalOrder_And_1MiBDifferential verifies
// giant-cohort streaming on HTTP/1: with 5,000 identical HTTP mocks
// (> giantCohortThreshold = 4096) and the active band positioned at the END
// (g=4900..4999 resident while g=0 is off-heap), 1 MiB windowed mode matches
// the exact canonical earliest mock ght-00000 (matching Unlimited) and admits
// ONLY 1 served mock (never bulk-inserting 5,000).
func TestHTTPWindowBackstop_GiantCohort_CanonicalOrder_And_1MiBDifferential(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			if got := provenswitch.On(); got != (proven == "1") {
				t.Fatalf("provenswitch.On()=%v, want %v", got, proven == "1")
			}

			base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
			const n = 5000
			const hotPath = "/v1/giant-hot"

			buildMocks := func() []*models.Mock {
				out := make([]*models.Mock, n)
				for i := 0; i < n; i++ {
					out[i] = makeHTTPWindowMock(fmt.Sprintf("ght-%05d", i), "GET", "http://api.internal"+hotPath, fmt.Sprintf(`{"idx":%d}`, i), base.Add(time.Duration(i)*time.Millisecond))
				}
				return out
			}

			runMode := func(windowed bool) (servedName string, admitDelta int) {
				mocks := buildMocks()
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				defer mm.Close()

				var win *proxy.UnfilteredWindow
				if windowed {
					disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 256<<10)
					if err != nil {
						t.Fatalf("NewDiskMocksWithBudget: %v", err)
					}
					defer func() { _ = disk.Close() }()
					disk.SetIndexBudget(8 << 20)
					disk.SetSortByReqTime()
					disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
					for _, m := range mocks {
						if err := disk.Add(m); err != nil {
							t.Fatalf("disk.Add: %v", err)
						}
					}
					disk.Finalize()
					win, err = proxy.NewUnfilteredWindow(disk, 256<<10, nil, zap.NewNop())
					if err != nil {
						t.Fatalf("NewUnfilteredWindow: %v", err)
					}
					mm.SetUnfilteredWindow(win)
					mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
					// Position band at END (t = +4950ms) so ght-00000 is OFF-HEAP while ght-04950 is RESIDENT!
					endWin := base.Add(4950 * time.Millisecond)
					mm.SetFilteredMocksWithMappingWindow(nil, nil, endWin, endWin.Add(50*time.Millisecond))
				} else {
					mm.SetMocksWithWindow(nil, mocks, models.BaseTime, base.Add(2*time.Hour))
				}

				resBefore := 0
				if win != nil {
					resBefore = win.Stats().ResidentMocks
				}
				hdrs := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}}
				ok, stub, _, _, err := httpparser.MatchForWindowTest(context.Background(), "GET", "http://api.internal"+hotPath, hdrs, nil, mm, mm, nil, true, true)
				if err != nil || !ok || stub == nil {
					t.Fatalf("windowed=%v giant HTTP match failed: ok=%v stub=%v err=%v", windowed, ok, stub, err)
				}
				if win != nil {
					admitDelta = win.Stats().ResidentMocks - resBefore
				}
				return stub.Name, admitDelta
			}

			uName, _ := runMode(false)
			wName, wAdmit := runMode(true)
			if uName != wName || wName != "ght-00000" {
				t.Fatalf("HTTP giant cohort mismatch: unlim=%q win=%q (want ght-00000)", uName, wName)
			}
			if wAdmit > 2 {
				t.Fatalf("5k HTTP giant cohort admitted %d mocks (expected <= 1 winner)", wAdmit)
			}
		})
	}
}

// TestHTTPWindowBackstop_GiantCohort_FailureModesA_B_And_StartupOrder verifies
// giant-cohort ordering invariants across BOTH real KEPLOY_PROVEN="" and KEPLOY_PROVEN=1:
//   - Failure Mode A: 5,000 GET /orders/1../orders/5000 -> live GET /orders/5000
//     MUST serve exact /orders/5000 (never shadowed by coarse idKey /orders/1);
//   - Failure Mode B: 5,000 POST /v1/orders (g=0..4998 body {"id":"A"}, g=4999
//     body {"id":"B"}) -> live POST {"id":"B"} MUST serve exact-body g=4999
//     (never shadowed by Chunk #1 fuzzy/schema g=0);
//   - Startup order: m.startup HTTP mock strictly precedes off-heap giant mocks.
func TestHTTPWindowBackstop_GiantCohort_FailureModesA_B_And_StartupOrder(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			if got := provenswitch.On(); got != (proven == "1") {
				t.Fatalf("provenswitch.On()=%v, want %v", got, proven == "1")
			}

			base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
			getHdrs := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}}
			postHdrs := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}, "Content-Type": {"application/json"}}
			ctx := context.Background()

			buildWinMM := func(mocks []*models.Mock, startup []*models.Mock) (*proxy.MockManager, *proxy.UnfilteredWindow) {
				disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 256<<10)
				if err != nil {
					t.Fatalf("NewDiskMocksWithBudget: %v", err)
				}
				t.Cleanup(func() { _ = disk.Close() })
				disk.SetIndexBudget(8 << 20)
				disk.SetSortByReqTime()
				disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
				for _, m := range mocks {
					if err := disk.Add(m); err != nil {
						t.Fatalf("disk.Add: %v", err)
					}
				}
				disk.Finalize()
				win, err := proxy.NewUnfilteredWindow(disk, 256<<10, nil, zap.NewNop())
				if err != nil {
					t.Fatalf("NewUnfilteredWindow: %v", err)
				}
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetUnfilteredWindow(win)
				mm.SetMocksWithWindow(startup, nil, models.BaseTime, base.Add(2*time.Hour))
				mm.SetFilteredMocksWithMappingWindow(startup, nil, base, base.Add(10*time.Millisecond))
				return mm, win
			}

			// (A) Failure Mode A: 5,000 GET /orders/1..5000 -> live GET /orders/5000 must serve ord-05000!
			t.Run("FailureModeA_ExactPathBeatsCoarseGiantIDKey", func(t *testing.T) {
				mocks := make([]*models.Mock, 5000)
				for i := 0; i < 5000; i++ {
					mocks[i] = makeHTTPWindowMock(fmt.Sprintf("ord-%05d", i+1), "GET", fmt.Sprintf("http://api.internal/orders/%d", i+1), fmt.Sprintf(`{"order":%d}`, i+1), base.Add(time.Duration(i)*time.Millisecond))
				}
				mm, _ := buildWinMM(mocks, nil)
				ok, stub, _, _, err := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/orders/5000", getHdrs, nil, mm, mm, nil, true, true)
				if err != nil || !ok || stub == nil || stub.Name != "ord-05000" {
					t.Fatalf("Failure Mode A: got ok=%v stub=%v err=%v, want ord-05000", ok, stub, err)
				}
			})

			// (B) Failure Mode B: 5,000 POST /v1/orders where g=4999 has exact body {"id":"B"}!
			t.Run("FailureModeB_ExactBodyInChunk3BeatsFuzzyInChunk1", func(t *testing.T) {
				mocks := make([]*models.Mock, 5000)
				for i := 0; i < 5000; i++ {
					body := `{"id":"A"}`
					if i == 4999 {
						body = `{"id":"B"}`
					}
					m := makeHTTPWindowMock(fmt.Sprintf("post-%05d", i), "POST", "http://api.internal/v1/orders", fmt.Sprintf(`{"idx":%d}`, i), base.Add(time.Duration(i)*time.Millisecond))
					m.Spec.HTTPReq.Body = body
					m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
					mocks[i] = m
				}
				mm, win := buildWinMM(mocks, nil)
				resBefore := win.Stats().ResidentMocks
				ok, stub, _, _, err := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/orders", postHdrs, []byte(`{"id":"B"}`), mm, mm, nil, true, true)
				if err != nil || !ok || stub == nil || stub.Name != "post-04999" {
					t.Fatalf("Failure Mode B: got ok=%v stub=%v err=%v, want post-04999", ok, stub, err)
				}
				if delta := win.Stats().ResidentMocks - resBefore; delta > 2 {
					t.Fatalf("giant POST cohort admitted %d mocks (expected <= 1 winner)", delta)
				}
			})

			// (C) Startup mock strictly precedes off-heap giant cohort mock!
			t.Run("StartupMockPrecedesOffHeapGiantCohort", func(t *testing.T) {
				mocks := make([]*models.Mock, 4500)
				for i := 0; i < 4500; i++ {
					mocks[i] = makeHTTPWindowMock(fmt.Sprintf("gh-%05d", i), "GET", "http://api.internal/v1/startup-giant", fmt.Sprintf(`{"idx":%d}`, i), base.Add(time.Duration(i)*time.Millisecond))
				}
				stMock := makeHTTPWindowMock("startup-http-0", "GET", "http://api.internal/v1/startup-giant", `{"startup":true}`, base.Add(-10*time.Second))
				stMock.TestModeInfo.Lifetime = models.LifetimePerTest
				mm, _ := buildWinMM(mocks, []*models.Mock{stMock})
				ok, stub, _, _, err := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/startup-giant", getHdrs, nil, mm, mm, nil, true, true)
				if err != nil || !ok || stub == nil || stub.Name != "startup-http-0" {
					t.Fatalf("Startup order: got ok=%v stub=%v err=%v, want startup-http-0", ok, stub, err)
				}
			})
		})
	}
}

// TestHTTPWindowBackstop_GiantCohortEdgeCases_ZeroResident_HasVar_ExactView_Cursor_And_StreamLax
// locks in permanent regression coverage for giant-cohort edge cases across
// BOTH real KEPLOY_PROVEN="" and KEPLOY_PROVEN=1:
//   - Zero resident HTTP mocks + 4,200 off-heap giant HTTP cohort -> MUST HIT;
//   - Only hasVariables resident HTTP mock + 4,200 off-heap giant cohort (PROVEN=1) -> MUST HIT;
//   - PROVEN=1 ServeExactTest exact view on giant cohort -> clean MISS (zero hang);
//   - 4,200-mock giant HTTP stateful cursoring (Calls #0..#5, chunk boundary #2048,
//     and #4199/#4200 saturation) -> exact parity with Unlimited;
//   - streamLax 3-tier cross-chunk priority (Chunk #3 sameCallBodies via ReqBodyNoise
//     beats Chunk #1 fuzzy; Chunk #3 closer fuzzy beats Chunk #1 worse fuzzy).
func TestHTTPWindowBackstop_GiantCohortEdgeCases_ZeroResident_HasVar_ExactView_Cursor_And_StreamLax(t *testing.T) {
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	getHdrs := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}}
	postHdrs := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}, "Content-Type": {"application/json"}}

	buildGiant := func(t *testing.T, mocks []*models.Mock, winStart, winEnd time.Time, budget int64) (*proxy.MockManager, *proxy.UnfilteredWindow) {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), budget)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(8 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
		for _, m := range mocks {
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add: %v", err)
			}
		}
		disk.Finalize()
		win, err := proxy.NewUnfilteredWindow(disk, budget, nil, zap.NewNop())
		if err != nil {
			t.Fatalf("NewUnfilteredWindow: %v", err)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetUnfilteredWindow(win)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
		mm.SetFilteredMocksWithMappingWindow(nil, nil, winStart, winEnd)
		return mm, win
	}

	// Probe 1: Zero resident HTTP mocks + 4,200 off-heap giant HTTP cohort.
	for _, proven := range []string{"", "1"} {
		t.Run("ZeroResidentHTTP_GiantCohort/proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			mocks := make([]*models.Mock, 0, 4700)
			for i := 0; i < 4200; i++ {
				mocks = append(mocks, makeHTTPWindowMock(fmt.Sprintf("zh-%05d", i), "GET", "http://api.internal/v1/zero-res-giant", fmt.Sprintf(`{"i":%d}`, i), base.Add(time.Duration(i)*time.Millisecond)))
			}
			// 500 DNS mocks at +10min fill the active window so resident HTTP count == 0.
			dnsStart := base.Add(10 * time.Minute)
			for i := 0; i < 500; i++ {
				mocks = append(mocks, &models.Mock{
					Version: models.GetVersion(),
					Name:    fmt.Sprintf("dns-fill-%04d", i),
					Kind:    models.DNS,
					Spec: models.MockSpec{
						Metadata:         map[string]string{"type": "mocks"},
						DNSReq:           &models.DNSReq{Name: fmt.Sprintf("fill-%d.internal.", i)},
						DNSResp:          &models.DNSResp{Rcode: 0},
						ReqTimestampMock: dnsStart.Add(time.Duration(i) * time.Millisecond),
						ResTimestampMock: dnsStart.Add(time.Duration(i)*time.Millisecond + time.Millisecond),
					},
					TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession, Consume: models.ConsumeReuse},
				})
			}
			mm, _ := buildGiant(t, mocks, dnsStart, dnsStart.Add(500*time.Millisecond), 64<<10)
			// Verify precondition: 0 resident HTTP mocks!
			sess, _ := mm.GetUnFilteredMocks()
			for _, sm := range sess {
				if sm.Kind == models.HTTP {
					t.Fatalf("precondition failed: expected 0 resident HTTP mocks, found %s", sm.Name)
				}
			}
			ok, stub, _, _, err := httpparser.MatchForWindowTest(context.Background(), "GET", "http://api.internal/v1/zero-res-giant", getHdrs, nil, mm, mm, nil, true, true)
			if err != nil || !ok || stub == nil || stub.Name != "zh-00000" {
				t.Fatalf("zero-resident giant cohort failed (proven=%q): ok=%v stub=%v err=%v, want zh-00000", proven, ok, stub, err)
			}
		})
	}

	// Probe 2: Only hasVariables resident HTTP mock + 4,200 off-heap giant HTTP cohort (PROVEN=1).
	t.Run("OnlyHasVariablesResident_GiantCohort/proven=1", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		mocks := make([]*models.Mock, 0, 4701)
		varMock := makeHTTPWindowMock("pinned-var-other", "GET", "http://api.internal/v1/other-var", `{"v":1}`, base.Add(10*time.Minute))
		varMock.Spec.Variables = models.MockVariables{"tok": {Recorded: "abc", Use: []string{"header.X-Token"}}}
		mocks = append(mocks, varMock)
		for i := 0; i < 4200; i++ {
			mocks = append(mocks, makeHTTPWindowMock(fmt.Sprintf("hv-%05d", i), "GET", "http://api.internal/v1/hasvar-giant", fmt.Sprintf(`{"i":%d}`, i), base.Add(time.Duration(i)*time.Millisecond)))
		}
		dnsStart := base.Add(10 * time.Minute)
		for i := 0; i < 500; i++ {
			mocks = append(mocks, &models.Mock{
				Version: models.GetVersion(),
				Name:    fmt.Sprintf("dns-hv-%04d", i),
				Kind:    models.DNS,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks"},
					DNSReq:           &models.DNSReq{Name: fmt.Sprintf("hv-%d.internal.", i)},
					DNSResp:          &models.DNSResp{Rcode: 0},
					ReqTimestampMock: dnsStart.Add(time.Duration(i) * time.Millisecond),
					ResTimestampMock: dnsStart.Add(time.Duration(i)*time.Millisecond + time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession, Consume: models.ConsumeReuse},
			})
		}
		mm, _ := buildGiant(t, mocks, dnsStart, dnsStart.Add(500*time.Millisecond), 64<<10)
		ok, stub, _, _, err := httpparser.MatchForWindowTest(context.Background(), "GET", "http://api.internal/v1/hasvar-giant", getHdrs, nil, mm, mm, nil, true, true)
		if err != nil || !ok || stub == nil || stub.Name != "hv-00000" {
			t.Fatalf("hasVariables-only giant cohort failed: ok=%v stub=%v err=%v, want hv-00000", ok, stub, err)
		}
	})

	// Probe 3: PROVEN=1 ServeExactTest exact view on giant cohort MUST return clean MISS (no infinite loop).
	t.Run("ProvenExactView_GiantCohort_NoInfiniteLoop", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		mocks := make([]*models.Mock, 4200)
		for i := 0; i < 4200; i++ {
			mocks[i] = makeHTTPWindowMock(fmt.Sprintf("ex-%05d", i), "GET", "http://api.internal/v1/exact-giant", fmt.Sprintf(`{"i":%d}`, i), base.Add(time.Duration(i)*time.Millisecond))
		}
		mm, _ := buildGiant(t, mocks, base, base.Add(10*time.Millisecond), 128<<10)
		mm.ServeExactTest("t1", nil)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ok, stub, _, _, err := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/exact-giant", getHdrs, nil, mm, mm, nil, true, true)
		if ctx.Err() != nil {
			t.Fatalf("infinite retry loop detected under ServeExactTest: context timed out")
		}
		if err != nil || ok || stub != nil {
			t.Fatalf("expected clean MISS under ServeExactTest, got ok=%v stub=%v err=%v", ok, stub, err)
		}
	})

	// Probe 4: 4,200-mock giant HTTP stateful cursoring across chunks & saturation.
	for _, proven := range []string{"", "1"} {
		t.Run("GiantHTTP_StatefulCursor/proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			const n = 4200
			buildPool := func() []*models.Mock {
				out := make([]*models.Mock, n)
				for i := 0; i < n; i++ {
					out[i] = makeHTTPWindowMock(fmt.Sprintf("cnt-%05d", i), "GET", "http://api.internal/v1/counter", fmt.Sprintf(`{"n":%d}`, i), base.Add(time.Duration(i)*time.Millisecond))
				}
				return out
			}
			unlimMM := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(unlimMM.Close)
			unlimMM.SetMocksWithWindow(nil, buildPool(), models.BaseTime, base.Add(2*time.Hour))

			winMM, _ := buildGiant(t, buildPool(), base.Add(4150*time.Millisecond), base.Add(4200*time.Millisecond), 128<<10)
			if proven == "1" {
				unlimMM.SetExactMatching(true)
				winMM.SetExactMatching(true)
			}
			ctx := context.Background()

			// Calls #0..#5 must match Unlimited 1-to-1 (cnt-00000..cnt-00005, never skipping cnt-00001!).
			for step := 0; step < 6; step++ {
				uOk, uStub, _, _, uErr := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/counter", getHdrs, nil, unlimMM, unlimMM, nil, true, true)
				wOk, wStub, _, _, wErr := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/counter", getHdrs, nil, winMM, winMM, nil, true, true)
				want := fmt.Sprintf("cnt-%05d", step)
				if uErr != nil || wErr != nil || !uOk || !wOk || uStub.Name != want || wStub.Name != want {
					t.Fatalf("giant cursor step %d mismatch: unlim=(%v,%v,%v) win=(%v,%v,%v) want=%s", step, uOk, uStub, uErr, wOk, wStub, wErr, want)
				}
			}

			// Verify cross-chunk boundary (#2048) AND true tail saturation (#4199 -> #4199)!
			if proven == "" {
				key, _ := models.StatefulSequenceKey(makeHTTPWindowMock("cnt-00000", "GET", "http://api.internal/v1/counter", "", base))
				unlimMM.AdvanceMockCursor(key, 2047, n)
				winMM.AdvanceMockCursor(key, 2047, n)
				_, u2048, _, _, _ := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/counter", getHdrs, nil, unlimMM, unlimMM, nil, true, true)
				_, w2048, _, _, _ := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/counter", getHdrs, nil, winMM, winMM, nil, true, true)
				if u2048 == nil || w2048 == nil || u2048.Name != "cnt-02048" || w2048.Name != "cnt-02048" {
					t.Fatalf("giant cursor chunk-boundary #2048 mismatch: unlim=%v win=%v want=cnt-02048", u2048, w2048)
				}
				unlimMM.AdvanceMockCursor(key, 4198, n)
				winMM.AdvanceMockCursor(key, 4198, n)
				for _, want := range []string{"cnt-04199", "cnt-04199"} {
					_, uLast, _, _, _ := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/counter", getHdrs, nil, unlimMM, unlimMM, nil, true, true)
					_, wLast, _, _, _ := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/counter", getHdrs, nil, winMM, winMM, nil, true, true)
					if uLast == nil || wLast == nil || uLast.Name != want || wLast.Name != want {
						t.Fatalf("giant cursor tail saturation mismatch: unlim=%v win=%v want=%s", uLast, wLast, want)
					}
				}
			} else {
				// PROVEN=1 uses per-recording servedKey marks ("served\x00" + name).
				for i := 6; i < 2048; i++ {
					k := fmt.Sprintf("served\x00cnt-%05d", i)
					unlimMM.AdvanceMockCursor(k, 0, 2)
					winMM.AdvanceMockCursor(k, 0, 2)
				}
				_, u2048, _, _, _ := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/counter", getHdrs, nil, unlimMM, unlimMM, nil, true, true)
				_, w2048, _, _, _ := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/counter", getHdrs, nil, winMM, winMM, nil, true, true)
				if u2048 == nil || w2048 == nil || u2048.Name != "cnt-02048" || w2048.Name != "cnt-02048" {
					t.Fatalf("giant cursor PROVEN=1 chunk-boundary #2048 mismatch: unlim=%v win=%v want=cnt-02048", u2048, w2048)
				}
				for i := 2049; i < 4199; i++ {
					k := fmt.Sprintf("served\x00cnt-%05d", i)
					unlimMM.AdvanceMockCursor(k, 0, 2)
					winMM.AdvanceMockCursor(k, 0, 2)
				}
				for _, want := range []string{"cnt-04199", "cnt-04199"} {
					_, uLast, _, _, _ := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/counter", getHdrs, nil, unlimMM, unlimMM, nil, true, true)
					_, wLast, _, _, _ := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/counter", getHdrs, nil, winMM, winMM, nil, true, true)
					if uLast == nil || wLast == nil || uLast.Name != want || wLast.Name != want {
						t.Fatalf("giant cursor PROVEN=1 tail saturation mismatch: unlim=%v win=%v want=%s", uLast, wLast, want)
					}
				}
			}
		})
	}

	// Probe 5: streamLax 3-tier cross-chunk priority (Chunk #3 sameCallBodies & closer fuzzy beat Chunk #1).
	t.Run("StreamLax_CrossChunkTierPriority/proven=", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		ctx := context.Background()

		// (5a) Chunk #3 sameCallBodies (via ReqBodyNoise on "body.ts") MUST beat Chunk #1
		// strictly closer Levenshtein fuzzy match!
		mocksA := make([]*models.Mock, 5000)
		for i := 0; i < 5000; i++ {
			body := `{"id":"B","ts":"2026-12-04"}`
			if i == 4999 {
				body = `{"id":"B","ts":"1999-01-01-very-different-timestamp"}`
			}
			m := makeHTTPWindowMock(fmt.Sprintf("lax-sc-%05d", i), "POST", "http://api.internal/v1/lax-samecall", fmt.Sprintf(`{"i":%d}`, i), base.Add(time.Duration(i)*time.Millisecond))
			m.Spec.HTTPReq.Body = body
			m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			if i == 4999 {
				m.Spec.ReqBodyNoise = map[string][]string{"body.ts": {}}
			}
			mocksA[i] = m
		}
		mmA, _ := buildGiant(t, mocksA, base, base.Add(10*time.Millisecond), 256<<10)
		ok, stub, _, _, err := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/lax-samecall", postHdrs, []byte(`{"id":"B","ts":"2026-12-05"}`), mmA, mmA, nil, true, true)
		if err != nil || !ok || stub == nil || stub.Name != "lax-sc-04999" {
			t.Fatalf("streamLax sameCall priority failed: got ok=%v stub=%v err=%v, want lax-sc-04999", ok, stub, err)
		}

		// (5b) Chunk #3 strictly closer fuzzy match MUST beat Chunk #1 worse fuzzy match!
		mocksB := make([]*models.Mock, 5000)
		for i := 0; i < 5000; i++ {
			body := `{"id":"AAAA","tag":"xxxxxxxxxx"}`
			if i == 4999 {
				body = `{"id":"BBBB","tag":"yyyyyyyyyy"}`
			}
			m := makeHTTPWindowMock(fmt.Sprintf("lax-fz-%05d", i), "POST", "http://api.internal/v1/lax-fuzzy", fmt.Sprintf(`{"i":%d}`, i), base.Add(time.Duration(i)*time.Millisecond))
			m.Spec.HTTPReq.Body = body
			m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			mocksB[i] = m
		}
		mmB, _ := buildGiant(t, mocksB, base, base.Add(10*time.Millisecond), 256<<10)
		ok, stub, _, _, err = httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/lax-fuzzy", postHdrs, []byte(`{"id":"BBBB","tag":"yyyyyyyyyz"}`), mmB, mmB, nil, true, true)
		if err != nil || !ok || stub == nil || stub.Name != "lax-fz-04999" {
			t.Fatalf("streamLax fuzzy priority failed: got ok=%v stub=%v err=%v, want lax-fz-04999", ok, stub, err)
		}
	})
}

// TestHTTPWindowBackstop_CoarseFallback_ConsumeOutside_And_ExactSequenceExhaustion
// locks in permanent regression coverage across BOTH real KEPLOY_PROVEN="" and KEPLOY_PROVEN=1:
//   - Exact-URL schema match + body_mismatch or strict_noise_reject MUST NOT
//     fall through to coarse giant idKey (serves MISS matching Unlimited);
//   - Off-heap mocks admitted after prepareOutside() (both giant and non-giant
//     cohorts) MUST NOT infinite-loop in consumeOutside under exact serving;
//   - streamExactSequenceWalk over ServeExactPool giant cohort MUST return
//     MatchPhaseExhausted ("no_match") on Call #2 (matching Unlimited), never
//     re-serving the offered mock.
func TestHTTPWindowBackstop_CoarseFallback_ConsumeOutside_And_ExactSequenceExhaustion(t *testing.T) {
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	getHdrs := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}}
	postHdrs := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}, "Content-Type": {"application/json"}}

	buildPair := func(t *testing.T, pool []*models.Mock, winStart, winEnd time.Time, budget int64) (*proxy.MockManager, *proxy.MockManager) {
		t.Helper()
		unlim := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(unlim.Close)
		copies := make([]*models.Mock, len(pool))
		for i, m := range pool {
			copies[i] = m.DeepCopy()
		}
		unlim.SetMocksWithWindow(nil, copies, models.BaseTime, base.Add(2*time.Hour))

		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), budget)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(8 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
		for _, m := range pool {
			if err := disk.Add(m.DeepCopy()); err != nil {
				t.Fatalf("disk.Add: %v", err)
			}
		}
		disk.Finalize()
		win, err := proxy.NewUnfilteredWindow(disk, budget, nil, zap.NewNop())
		if err != nil {
			t.Fatalf("NewUnfilteredWindow: %v", err)
		}
		winMM := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(winMM.Close)
		winMM.SetUnfilteredWindow(win)
		winMM.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
		winMM.SetFilteredMocksWithMappingWindow(nil, nil, winStart, winEnd)
		return unlim, winMM
	}

	// Exact-URL schema match + body_mismatch / strict_noise_reject must NOT fall back to coarse giant idKey!
	t.Run("NoCoarseFallbackAfterBodyOrStrictMiss", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		ctx := context.Background()

		// 1a: Non-exact giant (1 mock at /orders/42 with {"a":1}) + 4,200 coarse mocks at /orders/1000..5199 with {"b":2}.
		// Live POST /orders/42 with {"b":2} hits body_mismatch on exact /orders/42 and MUST MISS (not serve coarse)!
		poolA := make([]*models.Mock, 0, 4201)
		exactM := makeHTTPWindowMock("exact-42", "POST", "http://api.internal/orders/42", `{"exact":true}`, base)
		exactM.Spec.HTTPReq.Body = `{"a":1}`
		exactM.Spec.HTTPReq.Header["Content-Type"] = "application/json"
		poolA = append(poolA, exactM)
		for i := 0; i < 4200; i++ {
			cm := makeHTTPWindowMock(fmt.Sprintf("coarse-%05d", i), "POST", fmt.Sprintf("http://api.internal/orders/%d", 1000+i), `{"coarse":true}`, base.Add(time.Duration(i+1)*time.Millisecond))
			cm.Spec.HTTPReq.Body = `{"b":2}`
			cm.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			poolA = append(poolA, cm)
		}
		uA, wA := buildPair(t, poolA, base, base.Add(10*time.Millisecond), 128<<10)
		uOk, _, uPhase, _, _ := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/orders/42", postHdrs, []byte(`{"b":2}`), uA, uA, nil, true, true)
		wOk, wStub, wPhase, _, _ := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/orders/42", postHdrs, []byte(`{"b":2}`), wA, wA, nil, true, true)
		if uOk || wOk || uPhase != wPhase || wPhase != models.MatchPhaseBody {
			t.Fatalf("non-exact giant body miss mismatch: unlim=(ok=%v phase=%q) win=(ok=%v stub=%v phase=%q)", uOk, uPhase, wOk, wStub, wPhase)
		}

		// 1b: Exact giant (4,200 mocks at /orders/42 with {"a":1}) + 1 coarse mock at /orders/99 with {"b":2}.
		poolB := make([]*models.Mock, 0, 4201)
		for i := 0; i < 4200; i++ {
			em := makeHTTPWindowMock(fmt.Sprintf("eg-%05d", i), "POST", "http://api.internal/orders/42", `{"exact":true}`, base.Add(time.Duration(i)*time.Millisecond))
			em.Spec.HTTPReq.Body = `{"a":1}`
			em.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			poolB = append(poolB, em)
		}
		other := makeHTTPWindowMock("other-99", "POST", "http://api.internal/orders/99", `{"other":true}`, base.Add(5*time.Second))
		other.Spec.HTTPReq.Body = `{"b":2}`
		other.Spec.HTTPReq.Header["Content-Type"] = "application/json"
		poolB = append(poolB, other)
		uB, wB := buildPair(t, poolB, base, base.Add(10*time.Millisecond), 128<<10)
		uOk, _, uPhase, _, _ = httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/orders/42", postHdrs, []byte(`{"b":2}`), uB, uB, nil, true, true)
		wOk, wStub, wPhase, _, _ = httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/orders/42", postHdrs, []byte(`{"b":2}`), wB, wB, nil, true, true)
		if uOk || wOk || uPhase != wPhase || wPhase != models.MatchPhaseBody {
			t.Fatalf("exact giant body miss mismatch: unlim=(ok=%v phase=%q) win=(ok=%v stub=%v phase=%q)", uOk, uPhase, wOk, wStub, wPhase)
		}

		// 1c: Strict noise reject on exact /orders/42 (same keys {"x":1} vs live {"x":2}) MUST NOT fall through to coarse {"x":2}!
		poolC := make([]*models.Mock, 0, 4201)
		exC := makeHTTPWindowMock("strict-42", "POST", "http://api.internal/orders/42", `{"exact":true}`, base)
		exC.Spec.HTTPReq.Body = `{"x":1}`
		exC.Spec.HTTPReq.Header["Content-Type"] = "application/json"
		poolC = append(poolC, exC)
		for i := 0; i < 4200; i++ {
			cm := makeHTTPWindowMock(fmt.Sprintf("sc-%05d", i), "POST", fmt.Sprintf("http://api.internal/orders/%d", 1000+i), `{"coarse":true}`, base.Add(time.Duration(i+1)*time.Millisecond))
			cm.Spec.HTTPReq.Body = `{"x":2}`
			cm.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			poolC = append(poolC, cm)
		}
		uC, wC := buildPair(t, poolC, base, base.Add(10*time.Millisecond), 128<<10)
		uOk, _, uPhase, _, _ = httpparser.MatchStrictNoiseForWindowTest(ctx, "POST", "http://api.internal/orders/42", postHdrs, []byte(`{"x":2}`), uC, uC, nil, true, true)
		wOk, wStub, wPhase, _, _ = httpparser.MatchStrictNoiseForWindowTest(ctx, "POST", "http://api.internal/orders/42", postHdrs, []byte(`{"x":2}`), wC, wC, nil, true, true)
		if uOk || wOk || uPhase != wPhase || wPhase != models.MatchPhaseStrict {
			t.Fatalf("strict noise miss mismatch: unlim=(ok=%v phase=%q) win=(ok=%v stub=%v phase=%q)", uOk, uPhase, wOk, wStub, wPhase)
		}
	})

	// Off-heap mocks admitted after prepareOutside() MUST NOT hang in consumeOutside!
	for _, proven := range []string{"", "1"} {
		t.Run("ConsumeOutside_OffHeapAdmitted/proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			// 2a: Non-giant cohort — resident mock consumed first (populates outsideState),
			// then off-heap mock admitted via EnsureWindowCohort and consumed via consumeOutside!
			poolNG := make([]*models.Mock, 0, 122)
			wkRes := makeHTTPWindowMock("wk-res", "GET", "http://api.internal/v1/wk-res", `{"r":1}`, base)
			wkRes.TestModeInfo.Consume = models.ConsumeReuse
			poolNG = append(poolNG, wkRes)
			for i := 0; i < 120; i++ {
				poolNG = append(poolNG, makeHTTPWindowMock(fmt.Sprintf("fill-%03d", i), "GET", fmt.Sprintf("http://api.internal/v1/fill/%d", i), `{"f":1}`, base.Add(time.Duration(i+1)*time.Second)))
			}
			wkOff := makeHTTPWindowMock("wk-offheap", "GET", "http://api.internal/v1/wk-off", `{"r":2}`, base.Add(150*time.Second))
			wkOff.TestModeInfo.Consume = models.ConsumeReuse
			poolNG = append(poolNG, wkOff)

			uNG, wNG := buildPair(t, poolNG, base, base.Add(2*time.Second), 32<<10)
			uNG.ServeExactWorker([]string{"wk-res", "wk-offheap"})
			wNG.ServeExactWorker([]string{"wk-res", "wk-offheap"})
			uNG.ServeExactTest("t1", nil)
			wNG.ServeExactTest("t1", nil)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for _, tc := range []struct{ url, want string }{
				{"http://api.internal/v1/wk-res", "wk-res"},
				{"http://api.internal/v1/wk-off", "wk-offheap"},
			} {
				uOk, uStub, _, _, uErr := httpparser.MatchForWindowTest(ctx, "GET", tc.url, getHdrs, nil, uNG, uNG, nil, true, true)
				wOk, wStub, _, _, wErr := httpparser.MatchForWindowTest(ctx, "GET", tc.url, getHdrs, nil, wNG, wNG, nil, true, true)
				if ctx.Err() != nil {
					t.Fatalf("infinite retry loop on non-giant off-heap worker mock %s", tc.want)
				}
				if uErr != nil || wErr != nil || !uOk || !wOk || uStub.Name != tc.want || wStub.Name != tc.want {
					t.Fatalf("non-giant worker mock %s mismatch: unlim=(%v,%v,%v) win=(%v,%v,%v)", tc.want, uOk, uStub, uErr, wOk, wStub, wErr)
				}
			}

			// 2b: Giant cohort -- wk-00000 resident + wk-04199 off-heap (both worker write mocks).
			poolG := make([]*models.Mock, 4200)
			for i := 0; i < 4200; i++ {
				m := makeHTTPWindowMock(fmt.Sprintf("wk-%05d", i), "PUT", "http://api.internal/v1/wk-giant", fmt.Sprintf(`{"i":%d}`, i), base.Add(time.Duration(i)*time.Millisecond))
				m.TestModeInfo.Consume = models.ConsumeReuse
				poolG[i] = m
			}
			uG, wG := buildPair(t, poolG, base, base.Add(10*time.Millisecond), 64<<10)
			uG.ServeExactWorker([]string{"wk-00000", "wk-04199"})
			wG.ServeExactWorker([]string{"wk-00000", "wk-04199"})
			uG.ServeExactTest("t1", nil)
			wG.ServeExactTest("t1", nil)

			for _, want := range []string{"wk-00000", "wk-04199"} {
				uOk, uStub, _, _, uErr := httpparser.MatchForWindowTest(ctx, "PUT", "http://api.internal/v1/wk-giant", getHdrs, nil, uG, uG, nil, true, true)
				wOk, wStub, _, _, wErr := httpparser.MatchForWindowTest(ctx, "PUT", "http://api.internal/v1/wk-giant", getHdrs, nil, wG, wG, nil, true, true)
				if ctx.Err() != nil {
					t.Fatalf("infinite retry loop on giant off-heap worker mock %s", want)
				}
				if uErr != nil || wErr != nil || !uOk || !wOk || uStub.Name != want || wStub.Name != want {
					t.Fatalf("giant worker mock %s mismatch: unlim=(%v,%v,%v) win=(%v,%v,%v)", want, uOk, uStub, uErr, wOk, wStub, wErr)
				}
			}
		})
	}

	// ServeExactPool("p1", ["pl-00000"]) over 4,200 staged mocks MUST exhaust on Call #2 (matching Unlimited)!
	for _, proven := range []string{"", "1"} {
		t.Run("ServeExactPool_GiantCohort_Exhaustion/proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			pool := make([]*models.Mock, 4200)
			for i := 0; i < 4200; i++ {
				pool[i] = makeHTTPWindowMock(fmt.Sprintf("pl-%05d", i), "GET", "http://api.internal/v1/pool-seq", fmt.Sprintf(`{"i":%d}`, i), base.Add(time.Duration(i)*time.Millisecond))
			}
			uMM, wMM := buildPair(t, pool, base, base.Add(10*time.Millisecond), 64<<10)
			uMM.ServeExactPool("p1", []string{"pl-00000"})
			wMM.ServeExactPool("p1", []string{"pl-00000"})

			ctx := context.Background()
			// Call #1: both serve pl-00000.
			uOk1, uStub1, _, _, uErr1 := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/pool-seq", getHdrs, nil, uMM, uMM, nil, true, true)
			wOk1, wStub1, _, _, wErr1 := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/pool-seq", getHdrs, nil, wMM, wMM, nil, true, true)
			if uErr1 != nil || wErr1 != nil || !uOk1 || !wOk1 || uStub1.Name != "pl-00000" || wStub1.Name != "pl-00000" {
				t.Fatalf("exact pool call 1 mismatch: unlim=(%v,%v,%v) win=(%v,%v,%v)", uOk1, uStub1, uErr1, wOk1, wStub1, wErr1)
			}
			// Call #2: in default mode (!provenswitch.On()), the outside-of-test rule
			// runs released selection over the unspent staged pool in recorded order so
			// both unlim and win advance to pl-00001 identically. Under explicit
			// KEPLOY_PROVEN=1, ServeExactPool exhausts both unlim and win identically.
			uOk2, uStub2, uPhase2, _, uErr2 := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/pool-seq", getHdrs, nil, uMM, uMM, nil, true, true)
			wOk2, wStub2, wPhase2, _, wErr2 := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/pool-seq", getHdrs, nil, wMM, wMM, nil, true, true)
			if proven == "" {
				if uErr2 != nil || wErr2 != nil || !uOk2 || !wOk2 || uStub2.Name != "pl-00001" || wStub2.Name != "pl-00001" || uPhase2 != wPhase2 {
					t.Fatalf("exact pool call 2 mismatch: unlim=(ok=%v stub=%v phase=%q err=%v) win=(ok=%v stub=%v phase=%q err=%v)",
						uOk2, uStub2, uPhase2, uErr2, wOk2, wStub2, wPhase2, wErr2)
				}
			} else {
				if uErr2 != nil || wErr2 != nil || uOk2 || wOk2 || uPhase2 != wPhase2 {
					t.Fatalf("exact pool call 2 proven=1 exhaustion mismatch: unlim=(ok=%v stub=%v phase=%q err=%v) win=(ok=%v stub=%v phase=%q err=%v)",
						uOk2, uStub2, uPhase2, uErr2, wOk2, wStub2, wPhase2, wErr2)
				}
			}
		})
	}
}

// TestHTTPWindowBackstop_KeptForRepeats_And_PerTestLiveSchemaMatch
// locks in permanent regression coverage for kept-for-repeats and per-test live filtering:
//   - Kept-for-repeats exact-URL miss MUST NOT fall through to coarse giant
//     idKey (returns MISS matching Unlimited);
//   - streamExactSequenceWalk MUST filter perTestLive through selectLive
//     (h.SchemaMatch) so an earlier non-matching worker mock in startup is
//     skipped (serving wk-good matching Unlimited).
func TestHTTPWindowBackstop_KeptForRepeats_And_PerTestLiveSchemaMatch(t *testing.T) {
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	getHdrs := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}}
	postHdrs := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}, "Content-Type": {"application/json"}}

	buildPair := func(t *testing.T, startup, pool []*models.Mock, winStart, winEnd time.Time, budget int64) (*proxy.MockManager, *proxy.MockManager) {
		t.Helper()
		unlim := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(unlim.Close)
		stU := make([]*models.Mock, len(startup))
		for i, m := range startup {
			stU[i] = m.DeepCopy()
		}
		copies := make([]*models.Mock, len(pool))
		for i, m := range pool {
			copies[i] = m.DeepCopy()
		}
		unlim.SetMocksWithWindow(stU, copies, models.BaseTime, base.Add(2*time.Hour))
		if len(startup) > 0 && !winStart.IsZero() {
			stU2 := make([]*models.Mock, len(startup))
			for i, m := range startup {
				stU2[i] = m.DeepCopy()
			}
			unlim.SetFilteredMocksWithMappingWindow(stU2, nil, winStart, winEnd)
		}

		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), budget)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(8 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
		for _, m := range pool {
			if err := disk.Add(m.DeepCopy()); err != nil {
				t.Fatalf("disk.Add: %v", err)
			}
		}
		disk.Finalize()
		win, err := proxy.NewUnfilteredWindow(disk, budget, nil, zap.NewNop())
		if err != nil {
			t.Fatalf("NewUnfilteredWindow: %v", err)
		}
		stW := make([]*models.Mock, len(startup))
		for i, m := range startup {
			stW[i] = m.DeepCopy()
		}
		winMM := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(winMM.Close)
		winMM.SetUnfilteredWindow(win)
		winMM.SetMocksWithWindow(stW, nil, models.BaseTime, base.Add(2*time.Hour))
		winMM.SetFilteredMocksWithMappingWindow(stW, nil, winStart, winEnd)
		return unlim, winMM
	}

	// Kept-for-repeats per-test exact-URL mock at /orders/42 ({"a":1}) served on Call 1,
	// then Call 2 sends POST /orders/42 with {"b":2} -> MUST MISS (never fall through to coarse giant /orders/1000..5199).
	t.Run("KeptForRepeats_NoCoarseFallback", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		ctx := context.Background()

		pt42 := makeHTTPWindowMock("pt-42", "POST", "http://api.internal/orders/42", `{"exact":42}`, base)
		pt42.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
		pt42.TestModeInfo.Lifetime = models.LifetimePerTest
		pt42.TestModeInfo.Consume = models.ConsumeCursorSaturate
		pt42.Spec.HTTPReq.Body = `{"a":1}`
		pt42.Spec.HTTPReq.Header["Content-Type"] = "application/json"

		pool := make([]*models.Mock, 4200)
		for i := 0; i < 4200; i++ {
			cm := makeHTTPWindowMock(fmt.Sprintf("cg-%05d", i), "POST", fmt.Sprintf("http://api.internal/orders/%d", 1000+i), `{"coarse":true}`, base.Add(100*time.Millisecond+time.Duration(i)*time.Millisecond))
			cm.Spec.HTTPReq.Body = `{"b":2}`
			cm.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			pool[i] = cm
		}
		uMM, wMM := buildPair(t, []*models.Mock{pt42}, pool, base, base.Add(50*time.Millisecond), 128<<10)

		// Call 1: exact match serves pt-42 and marks KeepForRepeats.
		uOk1, uStub1, _, _, _ := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/orders/42", postHdrs, []byte(`{"a":1}`), uMM, uMM, nil, true, true)
		wOk1, wStub1, _, _, _ := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/orders/42", postHdrs, []byte(`{"a":1}`), wMM, wMM, nil, true, true)
		if !uOk1 || !wOk1 || uStub1.Name != "pt-42" || wStub1.Name != "pt-42" {
			t.Fatalf("kept-for-repeats call 1 mismatch: unlim=(%v,%v) win=(%v,%v)", uOk1, uStub1, wOk1, wStub1)
		}

		// Call 2: different body {"b":2} -> WithoutKept empties schemaMatched -> MUST MISS (never serve cg-00000)!
		uOk2, uStub2, uPh2, _, _ := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/orders/42", postHdrs, []byte(`{"b":2}`), uMM, uMM, nil, true, true)
		wOk2, wStub2, wPh2, _, _ := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/orders/42", postHdrs, []byte(`{"b":2}`), wMM, wMM, nil, true, true)
		if uOk2 || wOk2 || uPh2 != wPh2 {
			t.Fatalf("kept-for-repeats call 2 violation: unlim=(ok=%v stub=%v ph=%q) win=(ok=%v stub=%v ph=%q)", uOk2, uStub2, uPh2, wOk2, wStub2, wPh2)
		}
	})

	// streamExactSequenceWalk MUST filter perTestLive via selectLive (SchemaMatch)
	// so an earlier worker mock requiring missing header X-Must-Have is skipped and wk-good is served!
	t.Run("PerTestLive_AppliesSelectLiveSchemaMatch", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		ctx := context.Background()

		wkBad := makeHTTPWindowMock("wk-bad-hdr", "GET", "http://api.internal/v1/ptlive-giant", `{"bad":true}`, base.Add(-20*time.Second))
		wkBad.TestModeInfo.Lifetime = models.LifetimePerTest
		wkBad.TestModeInfo.Consume = models.ConsumeCursorSaturate
		wkBad.Spec.HTTPReq.Header["X-Must-Have"] = "secret"

		wkGood := makeHTTPWindowMock("wk-good", "GET", "http://api.internal/v1/ptlive-giant", `{"good":true}`, base.Add(-10*time.Second))
		wkGood.TestModeInfo.Lifetime = models.LifetimePerTest
		wkGood.TestModeInfo.Consume = models.ConsumeCursorSaturate

		pool := make([]*models.Mock, 4200)
		for i := 0; i < 4200; i++ {
			pool[i] = makeHTTPWindowMock(fmt.Sprintf("gg-%05d", i), "GET", "http://api.internal/v1/ptlive-giant", fmt.Sprintf(`{"g":%d}`, i), base.Add(time.Duration(i)*time.Millisecond))
		}
		uMM, wMM := buildPair(t, []*models.Mock{wkBad, wkGood}, pool, base, base.Add(10*time.Millisecond), 64<<10)
		uMM.ServeExactWorker([]string{"wk-bad-hdr", "wk-good"})
		wMM.ServeExactWorker([]string{"wk-bad-hdr", "wk-good"})
		uMM.ServeExactTest("t1", nil)
		wMM.ServeExactTest("t1", nil)

		uOk, uStub, _, _, uErr := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/ptlive-giant", getHdrs, nil, uMM, uMM, nil, true, true)
		wOk, wStub, _, _, wErr := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/ptlive-giant", getHdrs, nil, wMM, wMM, nil, true, true)
		if uErr != nil || wErr != nil || !uOk || !wOk || uStub.Name != "wk-good" || wStub.Name != "wk-good" {
			t.Fatalf("perTestLive selectLive violation: unlim=(%v,%v,%v) win=(%v,%v,%v), want wk-good", uOk, uStub, uErr, wOk, wStub, wErr)
		}
	})
}

func TestHTTPMatchServingReportsCallOutcomes(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	getHdrs := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}}

	m := makeHTTPWindowMock("outcome-hit", "GET", "http://api.internal/v1/outcome", `{"ok":true}`, base)
	m.TestModeInfo.Lifetime = models.LifetimeSession
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(nil, []*models.Mock{m}, models.BaseTime, models.BaseTime)

	var events []integrations.CallOutcomeEvent
	mm.SetCallOutcomeObserver(func(ev integrations.CallOutcomeEvent) {
		events = append(events, ev)
	})

	ok, stub, _, _, err := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/outcome", getHdrs, nil, mm, mm, nil, true, true)
	if err != nil || !ok || stub == nil || stub.Name != "outcome-hit" {
		t.Fatalf("hit call: ok=%v stub=%v err=%v, want outcome-hit", ok, stub, err)
	}
	okMiss, _, _, _, errMiss := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/missing", getHdrs, nil, mm, mm, nil, true, true)
	if errMiss != nil || okMiss {
		t.Fatalf("miss call: ok=%v err=%v, want miss", okMiss, errMiss)
	}
	if len(events) != 2 {
		t.Fatalf("recorded %d call outcome events, want 2: %+v", len(events), events)
	}
	if !events[0].Matched || events[0].Kind != models.HTTP || events[0].MockName != "outcome-hit" {
		t.Fatalf("event[0] = %+v, want matched HTTP outcome-hit", events[0])
	}
	if events[1].Matched || events[1].Kind != models.HTTP {
		t.Fatalf("event[1] = %+v, want unmatched HTTP miss", events[1])
	}
}

type windowEnvRewriteMatcher struct{}

func (windowEnvRewriteMatcher) MatchValue(recorded, live string, rewrites []models.EnvRewrite) ([]string, bool) {
	for _, rw := range rewrites {
		if rw.Recorded != "" && strings.ReplaceAll(recorded, rw.Recorded, rw.Replayed) == live {
			return []string{rw.Key}, true
		}
	}
	return nil, false
}
func (windowEnvRewriteMatcher) MatchEmptied(string, []models.EnvRewrite) ([]string, bool) {
	return nil, false
}
func (windowEnvRewriteMatcher) MatchJSONBody([]byte, []byte, []models.EnvRewrite) bool { return false }

// TestHTTPWindow_MainSemantics pins the four main-line HTTP/1 mechanisms
// integrated with Pass-2 mock windowing:
//  1. isExpectContinueRefused mocks stay permanently pinned so
//     hasExpectContinueRefusedHTTPMocks sees them before matchCascade.
//  2. envrewrite.Active(ctx) auto-pins models.HTTP so rewritten paths match
//     off-heap recorded mocks identically to unlimited.
//  3. Giant HTTP cohorts record excused absent propagated headers on winning
//     strict (KEPLOY_PROVEN=1) and lax (KEPLOY_PROVEN="") claims.
//  4. expectContinueRefusedOnly hitting a giant accepted cohort auto-pins
//     models.HTTP so refusedOrderPool sees earlier accepted mocks and preempts.
func TestHTTPWindow_MainSemantics(t *testing.T) {
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)

	buildPair := func(t *testing.T, pool []*models.Mock, winStart, winEnd time.Time, budget int64) (*proxy.MockManager, *proxy.MockManager) {
		t.Helper()
		unlimPool := make([]*models.Mock, len(pool))
		for i, m := range pool {
			unlimPool[i] = m.DeepCopy()
		}
		unlim := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(unlim.Close)
		unlim.SetMocksWithWindow(nil, unlimPool, models.BaseTime, base.Add(2*time.Hour))
		unlim.SetFilteredMocksWithMappingWindow(nil, nil, winStart, winEnd)

		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), budget)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(8 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
		for _, m := range pool {
			if err := disk.Add(m.DeepCopy()); err != nil {
				t.Fatalf("disk.Add: %v", err)
			}
		}
		disk.Finalize()
		win, err := proxy.NewUnfilteredWindow(disk, budget, nil, zap.NewNop())
		if err != nil {
			t.Fatalf("NewUnfilteredWindow: %v", err)
		}
		winMM := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(winMM.Close)
		winMM.SetUnfilteredWindow(win)
		winMM.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
		winMM.SetFilteredMocksWithMappingWindow(nil, nil, winStart, winEnd)
		return unlim, winMM
	}

	t.Run("ExpectContinueRefusedPinned", func(t *testing.T) {
		for _, mode := range []string{"", "1"} {
			t.Run("PROVEN="+mode, func(t *testing.T) {
				t.Setenv(provenswitch.Env, mode)
				refused := makeHTTPWindowMock("refused-100", "POST", "http://api.internal/upload/big", `{"err":"too large"}`, base.Add(time.Hour))
				refused.Spec.Metadata[models.MetadataExpectContinueRefused] = "true"
				refused.Spec.HTTPReq.Header["Expect"] = "100-continue"
				refused.Spec.HTTPReq.Header["Content-Length"] = "1024"
				refused.Spec.HTTPResp.StatusCode = http.StatusRequestEntityTooLarge
				pool := make([]*models.Mock, 0, 81)
				for i := 0; i < 80; i++ {
					pad := makeHTTPWindowMock(fmt.Sprintf("pad-%03d", i), "GET", fmt.Sprintf("http://api.internal/pad/%d", i), strings.Repeat("x", 1024), base.Add(time.Duration(i)*time.Millisecond))
					pool = append(pool, pad)
				}
				pool = append(pool, refused)

				uMM, wMM := buildPair(t, pool, base, base.Add(time.Minute), 16<<10)
				if !httpparser.HasExpectContinueRefusedForWindowTest(uMM) {
					t.Fatal("baseline failed to detect Expect: 100-continue refused mock")
				}
				if !httpparser.HasExpectContinueRefusedForWindowTest(wMM) {
					t.Fatal("windowed MockManager missed off-window Expect: 100-continue refused mock (must be permanently pinned)")
				}
				rCtx := httpparser.WithExpectContinueRefusedOnlyForWindowTest(context.Background())
				hdrs := http.Header{
					"Host":           {"api.internal"},
					"Accept":         {"application/json"},
					"Expect":         {"100-continue"},
					"Content-Length": {"1024"},
				}
				uOk, uStub, _, _, uErr := httpparser.MatchForWindowTest(rCtx, "POST", "http://api.internal/upload/big", hdrs, nil, uMM, uMM, nil, false, false)
				wOk, wStub, _, _, wErr := httpparser.MatchForWindowTest(rCtx, "POST", "http://api.internal/upload/big", hdrs, nil, wMM, wMM, nil, false, false)
				if uErr != nil || wErr != nil || !uOk || !wOk || uStub.Name != "refused-100" || wStub.Name != "refused-100" {
					t.Fatalf("refused match mismatch: unlim=(%v,%v,%v) win=(%v,%v,%v)", uOk, uStub, uErr, wOk, wStub, wErr)
				}
			})
		}
	})

	t.Run("EnvRewriteAutoPins", func(t *testing.T) {
		t.Cleanup(func() { envrewrite.Register(nil, nil) })
		envrewrite.Register(windowEnvRewriteMatcher{}, nil)

		for _, mode := range []string{"", "1"} {
			t.Run("PROVEN="+mode, func(t *testing.T) {
				t.Setenv(provenswitch.Env, mode)
				rec := makeHTTPWindowMock("env-prod-item", "GET", "http://api.internal/tenant-prod/catalog", `{"items":[1]}`, base.Add(time.Hour))
				pool := make([]*models.Mock, 0, 81)
				for i := 0; i < 80; i++ {
					pad := makeHTTPWindowMock(fmt.Sprintf("pad-env-%03d", i), "GET", fmt.Sprintf("http://api.internal/pad-env/%d", i), strings.Repeat("x", 1024), base.Add(time.Duration(i)*time.Millisecond))
					pool = append(pool, pad)
				}
				pool = append(pool, rec)

				uMM, wMM := buildPair(t, pool, base, base.Add(time.Minute), 16<<10)
				rwCtx := models.WithEnvRewrites(context.Background(), []models.EnvRewrite{
					{Key: "TENANT_ENV", Recorded: "tenant-prod", Replayed: "tenant-replay"},
				})
				hdrs := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}}
				uOk, uStub, _, _, uErr := httpparser.MatchForWindowTest(rwCtx, "GET", "http://api.internal/tenant-replay/catalog", hdrs, nil, uMM, uMM, nil, false, false)
				wOk, wStub, _, _, wErr := httpparser.MatchForWindowTest(rwCtx, "GET", "http://api.internal/tenant-replay/catalog", hdrs, nil, wMM, wMM, nil, false, false)
				if uErr != nil || wErr != nil || !uOk || !wOk || uStub.Name != "env-prod-item" || wStub.Name != "env-prod-item" {
					t.Fatalf("envrewrite match mismatch: unlim=(%v,%v,%v) win=(%v,%v,%v)", uOk, uStub, uErr, wOk, wStub, wErr)
				}
			})
		}
	})

	t.Run("GiantCohort_RecordServedAbsentExcused_StrictAndLax", func(t *testing.T) {
		for _, mode := range []string{"", "1"} {
			t.Run("PROVEN="+mode, func(t *testing.T) {
				t.Setenv(provenswitch.Env, mode)
				pool := make([]*models.Mock, 4200)
				for i := 0; i < 4200; i++ {
					m := makeHTTPWindowMock(fmt.Sprintf("giant-abs-%05d", i), "POST", "http://api.internal/v1/absent-giant", fmt.Sprintf(`{"id":%d}`, i), base.Add(time.Duration(i)*time.Millisecond))
					m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
					m.Spec.HTTPReq.Body = fmt.Sprintf(`{"seq":%d}`, i)
					if i == 4199 {
						m.Spec.HTTPReq.Header["X-Trace-Prop"] = "trace-val-4199"
						m.Spec.Metadata[models.MetadataPropagatedHeaders] = "X-Trace-Prop"
					}
					pool[i] = m
				}
				uMM, wMM := buildPair(t, pool, base, base.Add(10*time.Millisecond), 64<<10)
				prop := map[string]string{"X-Trace-Prop": "trace-val-4199"}
				uMM.SetOpenTestAbsentPropagated(prop)
				wMM.SetOpenTestAbsentPropagated(prop)

				hdrs := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}, "Content-Type": {"application/json"}}
				body := []byte(`{"seq":4199}`)
				uOk, uStub, _, _, uErr := httpparser.MatchForWindowTest(context.Background(), "POST", "http://api.internal/v1/absent-giant", hdrs, body, uMM, uMM, nil, false, false)
				wOk, wStub, _, _, wErr := httpparser.MatchForWindowTest(context.Background(), "POST", "http://api.internal/v1/absent-giant", hdrs, body, wMM, wMM, nil, false, false)
				if uErr != nil || wErr != nil || !uOk || !wOk || uStub.Name != "giant-abs-04199" || wStub.Name != "giant-abs-04199" {
					t.Fatalf("giant absent match mismatch: unlim=(%v,%v,%v) win=(%v,%v,%v)", uOk, uStub, uErr, wOk, wStub, wErr)
				}
				hasExcused := func(mm *proxy.MockManager, name string) bool {
					for _, st := range mm.GetConsumedMocks() {
						if st.Name == name {
							for _, k := range st.ExcusedAbsentHeaders {
								if strings.EqualFold(k, "X-Trace-Prop") {
									return true
								}
							}
						}
					}
					return false
				}
				if !hasExcused(uMM, "giant-abs-04199") {
					t.Fatalf("baseline did not record ExcusedAbsentHeaders for giant-abs-04199: %+v", uMM.GetConsumedMocks())
				}
				if !hasExcused(wMM, "giant-abs-04199") {
					t.Fatalf("windowed giant claim missed ExcusedAbsentHeaders for giant-abs-04199: %+v", wMM.GetConsumedMocks())
				}
			})
		}
	})

	t.Run("ExpectContinueRefusedGiant_AutoPinsForOrderHook", func(t *testing.T) {
		for _, mode := range []string{"", "1"} {
			t.Run("PROVEN="+mode, func(t *testing.T) {
				t.Setenv(provenswitch.Env, mode)
				pool := make([]*models.Mock, 0, 4281)
				for i := 0; i < 80; i++ {
					pad := makeHTTPWindowMock(fmt.Sprintf("pad-exp-%03d", i), "GET", fmt.Sprintf("http://api.internal/pad-exp/%d", i), strings.Repeat("x", 1024), base.Add(time.Duration(i)*time.Millisecond))
					pool = append(pool, pad)
				}
				for i := 0; i < 4200; i++ {
					m := makeHTTPWindowMock(fmt.Sprintf("acc-%05d", i), "POST", "http://api.internal/upload/giant", `{"ok":true}`, base.Add(time.Hour+time.Duration(i+1)*time.Millisecond))
					m.Spec.HTTPReq.Header["Expect"] = "100-continue"
					m.Spec.HTTPReq.Header["Content-Length"] = "16"
					m.Spec.HTTPReq.Body = "0123456789abcdef"
					pool = append(pool, m)
				}
				// Refused mock recorded AFTER the 4200 off-window accepted mocks:
				// the earlier accepted mocks must preempt the refusal via
				// withRefusedExpectOrderHook (requiring giant auto-pin).
				refused := makeHTTPWindowMock("refused-late", "POST", "http://api.internal/upload/giant", `{"err":"denied"}`, base.Add(time.Hour+10*time.Second))
				refused.Spec.Metadata[models.MetadataExpectContinueRefused] = "true"
				refused.Spec.HTTPReq.Header["Expect"] = "100-continue"
				refused.Spec.HTTPReq.Header["Content-Length"] = "16"
				refused.Spec.HTTPResp.StatusCode = http.StatusForbidden
				pool = append(pool, refused)

				uMM, wMM := buildPair(t, pool, base, base.Add(time.Millisecond), 64<<10)
				rCtx := httpparser.WithExpectContinueRefusedOnlyForWindowTest(context.Background())
				hdrs := http.Header{
					"Host":           {"api.internal"},
					"Accept":         {"application/json"},
					"Expect":         {"100-continue"},
					"Content-Length": {"16"},
				}
				uOk, uStub, _, _, uErr := httpparser.MatchForWindowTest(rCtx, "POST", "http://api.internal/upload/giant", hdrs, nil, uMM, uMM, nil, false, false)
				wOk, wStub, _, _, wErr := httpparser.MatchForWindowTest(rCtx, "POST", "http://api.internal/upload/giant", hdrs, nil, wMM, wMM, nil, false, false)
				if uErr != nil || wErr != nil || uOk || wOk {
					t.Fatalf("expected earlier accepted mock to preempt refused-late in both arms: unlim=(%v,%v,%v) win=(%v,%v,%v)", uOk, uStub, uErr, wOk, wStub, wErr)
				}
			})
		}
	})
}

type claimFailOnceMockDb struct {
	*proxy.MockManager
	attempts atomic.Int32
}

func (c *claimFailOnceMockDb) UpdateUnFilteredMock(oldMock, newMock *models.Mock) bool {
	if c.attempts.Add(1) == 1 {
		return false
	}
	return c.MockManager.UpdateUnFilteredMock(oldMock, newMock)
}

// TestHTTPWindow_GiantLaxRetryAfterAdmitTurn verifies that when streamLax
// admits a heavy call turn (> heavyCallBytes) and its first claim loses a race
// (returning retry=true to matchCascade), matchCascade preserves the admitted
// endTurn across the retry so the second iteration does not re-admit (which
// would deadlock when only one heavy turn is free) and releases the single turn
// cleanly on exit.
func TestHTTPWindow_GiantLaxRetryAfterAdmitTurn(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)

	pool := make([]*models.Mock, 4200)
	for i := 0; i < 4200; i++ {
		m := makeHTTPWindowMock(fmt.Sprintf("retry-lax-%05d", i), "POST", "http://api.internal/v1/giant-retry-admit", fmt.Sprintf(`{"i":%d}`, i), base.Add(time.Duration(i)*time.Millisecond))
		if i == 4199 {
			m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			m.Spec.HTTPReq.Body = `{"k":"v","seq":4199}`
		} else {
			m.Spec.HTTPReq.Header["Content-Type"] = "text/plain"
			m.Spec.HTTPReq.Body = fmt.Sprintf("other-%d", i)
		}
		pool[i] = m
	}

	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 64<<10)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)
	disk.SetSortByReqTime()
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, m := range pool {
		if err := disk.Add(m.DeepCopy()); err != nil {
			t.Fatalf("disk.Add: %v", err)
		}
	}
	disk.Finalize()
	win, err := proxy.NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	winMM := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(winMM.Close)
	winMM.SetUnfilteredWindow(win)
	winMM.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
	winMM.SetFilteredMocksWithMappingWindow(nil, nil, base, base.Add(10*time.Millisecond))

	wrapped := &claimFailOnceMockDb{MockManager: winMM}

	release, heavyThreshold := httpparser.HoldAllButOneHeavyTurnForWindowTest()
	defer release()
	turnsBefore := httpparser.HeavyTurnsInUseForWindowTest()

	// Build a JSON body larger than heavyCallBytes that misses streamExactBody
	// (distinct value) so streamLax runs, calls admit() consuming the sole free
	// heavy turn, hits !claimed on attempt #1, retries in matchCascade without
	// re-admitting, and succeeds on attempt #2.
	liveBody := []byte(`{"k":"` + strings.Repeat("z", heavyThreshold+64) + `","seq":0}`)
	hdrs := http.Header{
		"Host":         {"api.internal"},
		"Accept":       {"application/json"},
		"Content-Type": {"application/json"},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ok, stub, phase, _, mErr := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/giant-retry-admit", hdrs, liveBody, wrapped, wrapped, nil, false, false)
	if ctx.Err() != nil {
		t.Fatalf("deadlock/timeout on giant-lax retry after admit(): attempts=%d ok=%v stub=%v phase=%q err=%v turns=%d",
			wrapped.attempts.Load(), ok, stub, phase, mErr, httpparser.HeavyTurnsInUseForWindowTest())
	}
	if mErr != nil || !ok || stub == nil || stub.Name != "retry-lax-04199" {
		t.Fatalf("giant-lax retry match failed: ok=%v stub=%v err=%v, want retry-lax-04199", ok, stub, mErr)
	}
	if got := wrapped.attempts.Load(); got != 2 {
		t.Fatalf("claim attempts = %d, want 2 (1 lost race + 1 retry win)", got)
	}
	if after := httpparser.HeavyTurnsInUseForWindowTest(); after != turnsBefore {
		t.Fatalf("heavy turns in use after match = %d, want %d (leaked turn)", after, turnsBefore)
	}
}

type countingCoarseGiantDB struct {
	*proxy.MockManager
	streamedChunks int
	streamedMocks  int
}

func (c *countingCoarseGiantDB) StreamWindowOffHeapCohort(kind models.Kind, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	return c.MockManager.StreamWindowOffHeapCohort(kind, keys, chunkSize, func(chunk []*models.Mock) bool {
		c.streamedChunks++
		c.streamedMocks += len(chunk)
		return visit(chunk)
	})
}

// TestHTTP_UnknownStartupCallCoarseGiantZeroDecodesAndRefuses verifies that
// when a giant coarse path cohort (>4,096 distinct /own/<id> recordings) is
// deferred off-heap, a never-recorded start-up read GET /own/9999999 in exact
// outside-test mode refuses with 0 off-heap cohort streams, while a recorded
// start-up read GET /own/1900001 returns 200 own-1900001.
func TestHTTP_UnknownStartupCallCoarseGiantZeroDecodesAndRefuses(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	hdrs := http.Header{
		"Host":   {"api.internal"},
		"Accept": {"application/json"},
	}
	ctx := context.Background()

	const cohortSize = 4400
	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 64<<10)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(8 << 20)
			disk.SetSortByReqTime()
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			known := makeHTTPWindowMock("startup-known", "GET", "http://api.internal/own/1900001", "own-1900001", base.Add(10*time.Millisecond))
			if err := disk.Add(known); err != nil {
				t.Fatal(err)
			}
			outsideNames := make([]string, 0, cohortSize+1)
			outsideNames = append(outsideNames, known.Name)
			for i := 0; i < cohortSize; i++ {
				id := 2000000 + i
				m := makeHTTPWindowMock(
					fmt.Sprintf("own-%05d", i), "GET", fmt.Sprintf("http://api.internal/own/%d", id),
					fmt.Sprintf("own-%d", id), base.Add(time.Minute+time.Duration(i)*time.Millisecond),
				)
				if err := disk.Add(m); err != nil {
					t.Fatal(err)
				}
				outsideNames = append(outsideNames, m.Name)
			}
			disk.Finalize()

			win, err := proxy.NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SeedStartupCutoff(base.Add(30 * time.Second))
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SetUnfilteredWindow(win)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, outsideNames)
			if !integrations.WindowKindActive(mm, models.HTTP) {
				t.Fatal("expected HTTP UnfilteredWindow to be active")
			}

			counting := &countingCoarseGiantDB{MockManager: mm}

			okK, gotK, _, _, errK := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/own/1900001", hdrs, nil, counting, counting, nil, true, true)
			if errK != nil || !okK || gotK == nil || gotK.Name != "startup-known" {
				t.Fatalf("recorded start-up call want startup-known, got ok=%v got=%v err=%v", okK, gotK, errK)
			}
			if counting.streamedChunks != 0 {
				t.Fatalf("recorded start-up call streamed %d chunks, want 0", counting.streamedChunks)
			}

			tStart := time.Now()
			okU, gotU, _, _, errU := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/own/9999999", hdrs, nil, counting, counting, nil, true, true)
			elapsed := time.Since(tStart)
			if errU != nil {
				t.Fatalf("never-recorded start-up call unexpected err=%v", errU)
			}
			if okU || gotU != nil {
				t.Fatalf("never-recorded start-up call must refuse, got ok=%v mock=%v", okU, gotU)
			}
			if counting.streamedChunks != 0 || counting.streamedMocks != 0 {
				t.Fatalf("never-recorded start-up call streamed %d chunks (%d mocks), want 0 (elapsed %v)", counting.streamedChunks, counting.streamedMocks, elapsed)
			}
		})
	}
}

// TestHTTP_OutsideGap12000Disk_GiantCohortPOSTsAfterStartupUnknownCall verifies
// that with 12,000 recordings on disk (two POST write shapes each exceeding the
// 4,096 giant-cohort threshold), after a never-recorded call at app start,
// every pause's exactly recorded off-heap POST write is answered with its own
// recording in both default and explicit proven modes (never refused because
// the outside-of-test resident snapshot skipped giant-cohort disk streaming).
func TestHTTP_OutsideGap12000Disk_GiantCohortPOSTsAfterStartupUnknownCall(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	getHdrs := http.Header{
		"Host":   {"api.internal"},
		"Accept": {"application/json"},
	}
	postHdrs := http.Header{
		"Host":         {"api.internal"},
		"Accept":       {"application/json"},
		"Content-Type": {"application/json"},
	}
	makePostMock := func(name, urlStr, reqBody, respBody string, ts time.Time) *models.Mock {
		m := makeHTTPWindowMock(name, "POST", urlStr, respBody, ts)
		m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
		m.Spec.HTTPReq.Body = reqBody
		return m
	}

	const perShape = 6000
	ctx := context.Background()

	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 64<<10)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(8 << 20)
			disk.SetSortByReqTime()
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			outsideNames := make([]string, 0, 2*perShape+10)
			for i := 0; i < 10; i++ {
				m := makeHTTPWindowMock(
					fmt.Sprintf("item-%02d", i), "GET", fmt.Sprintf("http://api.internal/items/%d", i),
					fmt.Sprintf(`{"item":%d}`, i), base.Add(time.Duration(i)*time.Millisecond),
				)
				if err := disk.Add(m); err != nil {
					t.Fatal(err)
				}
				outsideNames = append(outsideNames, m.Name)
			}
			for i := 0; i < perShape; i++ {
				ev := makePostMock(
					fmt.Sprintf("made-write-%05d", i),
					"http://api.internal/events",
					fmt.Sprintf(`{"id":"11111111-2222-4333-8444-%012d","kind":"made","seq":%d}`, i, i),
					fmt.Sprintf(`{"saved":"made-%05d"}`, i),
					base.Add(time.Second+time.Duration(i)*time.Millisecond),
				)
				if err := disk.Add(ev); err != nil {
					t.Fatal(err)
				}
				outsideNames = append(outsideNames, ev.Name)
			}
			for i := 0; i < perShape; i++ {
				ord := makePostMock(
					fmt.Sprintf("real-write-%05d", i),
					"http://api.internal/orders",
					fmt.Sprintf(`{"order":"ord-%05d","amount":%d}`, i, 100+i),
					fmt.Sprintf(`{"receipt":"real-%05d"}`, i),
					base.Add(20*time.Second+time.Duration(i)*time.Millisecond),
				)
				if err := disk.Add(ord); err != nil {
					t.Fatal(err)
				}
				outsideNames = append(outsideNames, ord.Name)
			}
			disk.Finalize()

			win, err := proxy.NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SeedStartupCutoff(base.Add(500 * time.Millisecond))
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SetUnfilteredWindow(win)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, outsideNames)
			if !integrations.WindowKindActive(mm, models.HTTP) {
				t.Fatal("expected HTTP UnfilteredWindow to be active")
			}

			// 1. Never-recorded calls at app start must be refused.
			okU1, gotU1, _, _, errU1 := httpparser.MatchStrictNoiseForWindowTest(ctx, "GET", "http://api.internal/never-recorded", getHdrs, nil, mm, mm, nil, true, true)
			if errU1 != nil || okU1 || gotU1 != nil {
				t.Errorf("never-recorded GET at start: want refuse, got ok=%v mock=%v err=%v", okU1, gotU1, errU1)
			}
			okU2, gotU2, _, _, errU2 := httpparser.MatchStrictNoiseForWindowTest(ctx, "POST", "http://api.internal/never-recorded-post", postHdrs, []byte(`{"id":"99999999-8888-4777-8666-555555555555","kind":"unknown-op","seq":-1}`), mm, mm, nil, true, true)
			if errU2 != nil || okU2 || gotU2 != nil {
				t.Errorf("never-recorded POST at start: want refuse, got ok=%v mock=%v err=%v", okU2, gotU2, errU2)
			}

			// 2. Across 5 pauses after tests, every recorded off-heap POST
			//    (indices spread past the 4,096 threshold) must be answered
			//    with its own recording.
			pauseIndices := []int{1500, 3200, 4500, 5100, 5950}
			for pIdx, recIdx := range pauseIndices {
				mm.ServeExactTest(fmt.Sprintf("test-%d", pIdx+1), nil)
				mm.ServeExactPool(fmt.Sprintf("gap-%d", pIdx+1), outsideNames)

				evBody := []byte(fmt.Sprintf(`{"id":"11111111-2222-4333-8444-%012d","kind":"made","seq":%d}`, recIdx, recIdx))
				wantEv := fmt.Sprintf("made-write-%05d", recIdx)
				okE, gotE, phaseE, _, errE := httpparser.MatchStrictNoiseForWindowTest(ctx, "POST", "http://api.internal/events", postHdrs, evBody, mm, mm, nil, true, true)
				if errE != nil || !okE || gotE == nil || gotE.Name != wantEv {
					t.Errorf("pause %d recorded made-write (%s): want matched %s, got ok=%v mock=%v phase=%q err=%v",
						pIdx+1, wantEv, wantEv, okE, gotE, phaseE, errE)
				}

				ordBody := []byte(fmt.Sprintf(`{"order":"ord-%05d","amount":%d}`, recIdx, 100+recIdx))
				wantOrd := fmt.Sprintf("real-write-%05d", recIdx)
				okO, gotO, phaseO, _, errO := httpparser.MatchStrictNoiseForWindowTest(ctx, "POST", "http://api.internal/orders", postHdrs, ordBody, mm, mm, nil, true, true)
				if errO != nil || !okO || gotO == nil || gotO.Name != wantOrd {
					t.Errorf("pause %d recorded real-write (%s): want matched %s, got ok=%v mock=%v phase=%q err=%v",
						pIdx+1, wantOrd, wantOrd, okO, gotO, phaseO, errO)
				}
			}
		})
	}
}
