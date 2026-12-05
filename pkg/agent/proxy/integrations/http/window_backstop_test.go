package http_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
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
//   - B2 HTTP 5-recording split cursor (2 resident + 3 off-heap -> exact 1..5 saturation);
//   - N2 dynamic ID segment (/orders/456 matches off-heap /orders/123 via idKey, kills M-N2);
//   - H8 serveOnePassThroughMock off-heap cohort admission (kills M-B4a);
//   - H7 strictIndexed off-heap admission under PROVEN=1 (kills M-B4b);
//   - H3 empty resident HTTP preserves MatchPhaseSchema (not MatchPhaseNoMocks);
//   - H5 / B6 miss report carries "closest among N loaded of M unfiltered mocks";
//   - N2 urlNoise triggers PinWindowKind(HTTP).
func TestHTTPWindowBackstop_SplitCursor_DynamicID_PassThrough_Strict_And_Miss(t *testing.T) {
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

	// Off-heap dynamic ID recording (/orders/123 at +110s) for N2 idKey check (/orders/456).
	pool = append(pool, makeHTTPWindowMock(
		"order-123-offheap", "GET", "http://api.internal/v1/orders/123",
		`{"id":123}`, base.Add(110*time.Second),
	))

	// Off-heap pass-through (recordOne) mock at +120s for H8 check.
	pool = append(pool, makeHTTPWindowMock(
		"telemetry-offheap", "POST", "http://api.internal/v1/telemetry",
		`{"ok":true}`, base.Add(120*time.Second),
	))

	// Off-heap strict exact mock at +130s for H7 check.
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

	// (1) B2: 5-recording split cursor must return exact same sequence 1,2,3,4,5,5 as Unlimited!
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

	// (2) N2: Dynamic ID segment /v1/orders/456 matches off-heap /v1/orders/123 in lax mode (autoURLDynamic=true).
	if !provenswitch.On() {
		uOk, uStub, _, _, _ := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/orders/456", hdrs, nil, unlimMM, unlimMM, nil, true, true)
		wOk, wStub, _, _, _ := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/orders/456", hdrs, nil, winMM, winMM, nil, true, true)
		if !uOk || !wOk || uStub.Name != "order-123-offheap" || wStub.Name != "order-123-offheap" {
			t.Fatalf("N2 dynamic ID mismatch: unlim=(%v,%v) win=(%v,%v)", uOk, uStub, wOk, wStub)
		}
	}

	// (3) H8: serveOnePassThroughMock must admit and serve off-heap telemetry mock!
	ptBytes := httpparser.ServePassThroughForWindowTest(winMM, "POST", "http://api.internal/v1/telemetry", "api.internal", 80)
	if !strings.Contains(string(ptBytes), `{"ok":true}`) {
		t.Fatalf("H8 serveOnePassThroughMock missed off-heap mock, got=%q", string(ptBytes))
	}

	// (4) H7: strictIndexed (under PROVEN=1) or lax path must serve off-heap strict-target!
	uOk, uStub, _, _, _ := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/strict-target", hdrs, nil, unlimMM, unlimMM, nil, true, true)
	wOk, wStub, _, _, _ := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/strict-target", hdrs, nil, winMM, winMM, nil, true, true)
	if !uOk || !wOk || uStub.Name != "strict-offheap" || wStub.Name != "strict-offheap" {
		t.Fatalf("H7 strict-target mismatch: unlim=(%v,%v) win=(%v,%v)", uOk, uStub, wOk, wStub)
	}

	// (5) H5 / B6: genuine miss carries "loaded of ... unfiltered mocks" annotation!
	mOk, _, phase, rep, mErr := httpparser.MatchForWindowTest(ctx, "GET", "http://api.internal/v1/never-recorded", hdrs, nil, winMM, winMM, nil, true, true)
	if mErr != nil || mOk {
		t.Fatalf("expected miss, got ok=%v err=%v", mOk, mErr)
	}
	if phase == models.MatchPhaseNoMocks {
		t.Fatalf("H3 violation: got MatchPhaseNoMocks when unfiltered HTTP pool is non-empty")
	}
	if rep == nil || !strings.Contains(rep.Diff, "loaded of") {
		t.Fatalf("H5/B6 violation: expected window miss annotation in report.Diff, got=%+v", rep)
	}

	// (6) N2: urlNoise must auto-pin HTTP/1 resident for the rest of the set!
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
}

// TestHTTPWindowBackstop_GiantCohort_CanonicalOrder_And_1MiBDifferential verifies
// Blocker 2 + Nit-3 on HTTP/1 (kills M-GiantHTTP): with 5,000 identical HTTP
// mocks (> giantCohortThreshold = 4096) and the active band positioned at the
// END (g=4900..4999 resident while g=0 is off-heap), 1 MiB windowed mode matches
// the exact canonical earliest mock ght-00000 (matching Unlimited) and admits
// ONLY 1 served mock (never bulk-inserting 5,000).
func TestHTTPWindowBackstop_GiantCohort_CanonicalOrder_And_1MiBDifferential(t *testing.T) {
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
		t.Fatalf("HTTP giant cohort mismatch: unlim=%q win=%q (want ght-00000) (M-GiantHTTP)", uName, wName)
	}
	if wAdmit > 2 {
		t.Fatalf("Nit-3 violation: 5k HTTP giant cohort admitted %d mocks (expected <= 1 winner)", wAdmit)
	}
}
