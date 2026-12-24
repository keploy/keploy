package http_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestHTTPWindowBackstop_Pass1_MixedPartitionGiantReuse_CanonicalParity pins
// the canonical (SortOrder, ID) pool order of a Pass-1 (!applyMapping) giant
// HTTP cohort that is matched WITHOUT a cursor (ConsumeReuse, statefulMocks
// off). mergeHTTPGiantChunks merges the resident session tier with the
// off-heap stream by mockOrderLess, so the off-heap stream must arrive in the
// same (SortOrder, ID) order: in timestamp mode that is every in-window mock
// (filteredPartition, SortOrder < 0) ahead of every out-of-window
// type:config / session mock (SortOrder >= 0). Fed in recorded-time order
// instead, an earlier out-of-window config recording reaches the first-fit
// before the in-window one an unwindowed pool (KEPLOY_MOCK_WINDOW=off, and
// origin/main, which never windowed Pass-1) serves.
func TestHTTPWindowBackstop_Pass1_MixedPartitionGiantReuse_CanonicalParity(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
			firstStart := base.Add(50 * time.Second)
			winStart := base.Add(100 * time.Second)
			winEnd := base.Add(110 * time.Second)
			const rawURL = "http://api.internal/v1/mixed-cfg"

			const total = 100
			pool := make([]*models.Mock, 0, total)
			for i := 0; i < total; i++ {
				var ts time.Time
				var lifetime models.Lifetime
				metaType := "mocks"
				reqBody := `{"q":"x"}`
				switch {
				case i < 40:
					// Earlier out-of-window config/session recordings of the
					// live call (filteredPartition=false, SortOrder >= 0).
					ts = base.Add(10*time.Second + time.Duration(i)*500*time.Millisecond)
					lifetime = models.LifetimeSession
					metaType = "config"
				case i < 90:
					// In-window recordings of the same endpoint with another
					// body: these fill the truncated eager floor.
					ts = winStart.Add(time.Duration(i-40) * 100 * time.Millisecond)
					reqBody = fmt.Sprintf(`{"q":"other-%03d"}`, i)
				default:
					// In-window recordings of the live call, beyond the floor
					// (filteredPartition=true, SortOrder < 0).
					ts = winStart.Add(time.Duration(i-40) * 100 * time.Millisecond)
				}
				m := makeHTTPWindowMock(fmt.Sprintf("mixed-%03d", i), "POST", rawURL, fmt.Sprintf(`{"seq":%d}`, i), ts)
				m.Spec.Metadata = map[string]string{"type": metaType}
				m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
				m.Spec.HTTPReq.Body = reqBody
				m.TestModeInfo.Lifetime = lifetime
				m.TestModeInfo.Consume = models.ConsumeReuse
				pool = append(pool, m)
			}

			// Reference: the Pass-1 pool staged whole (KEPLOY_MOCK_WINDOW=off).
			unlimCopies := make([]*models.Mock, len(pool))
			for i, m := range pool {
				unlimCopies[i] = m.DeepCopy()
			}
			unlimFiltered := pkg.FilterConfigMocksTierAwareNoDeepCopy(context.Background(), zap.NewNop(), unlimCopies, winStart, winEnd, false, firstStart, true)
			unlimMM := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(unlimMM.Close)
			unlimMM.SeedStartupCutoff(firstStart)
			unlimMM.SetMocksWithWindow(nil, unlimFiltered, winStart, winEnd)

			// Windowed Pass-1 manager: a 32 KiB budget defers the 100-mock
			// cohort (>64 and over budget) and leaves the in-window live-call
			// recordings off-heap beyond the truncated floor.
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
			win, err := proxy.NewUnfilteredWindow(disk, 32<<10, nil, zap.NewNop())
			if err != nil {
				t.Fatalf("NewUnfilteredWindow: %v", err)
			}
			winMM := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(winMM.Close)
			winMM.SeedStartupCutoff(firstStart)
			winMM.SetUnfilteredWindow(win)
			winMM.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
			winMM.SetMocksWithWindow(nil, nil, winStart, winEnd)
			// Reported, not required: origin/main admits the whole cohort (and
			// must serve the same); a WP9 build defers it off-heap.
			t.Logf("window residency: %d of %d", win.Stats().ResidentMocks, total)

			hdrs := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}, "Content-Type": {"application/json"}}
			ctx := context.Background()
			for call := 0; call < 3; call++ {
				uOK, uStub, _, _, uErr := httpparser.MatchForWindowTest(ctx, "POST", rawURL, hdrs.Clone(), []byte(`{"q":"x"}`), unlimMM, unlimMM, nil, true, false)
				wOK, wStub, _, _, wErr := httpparser.MatchForWindowTest(ctx, "POST", rawURL, hdrs.Clone(), []byte(`{"q":"x"}`), winMM, winMM, nil, true, false)
				if uErr != nil || wErr != nil || !uOK || !wOK || uStub == nil || wStub == nil {
					t.Fatalf("call %d match failed: unlim=(%v,%v,%v) win=(%v,%v,%v)", call, uOK, uStub, uErr, wOK, wStub, wErr)
				}
				if wStub.Name != uStub.Name {
					t.Fatalf("call %d canonical-order parity mismatch: windowed served %q (ts %s), unwindowed served %q (ts %s)",
						call, wStub.Name, wStub.Spec.ReqTimestampMock.Format(time.RFC3339Nano), uStub.Name, uStub.Spec.ReqTimestampMock.Format(time.RFC3339Nano))
				}
			}
			if disk.LoadAllCalls() != 0 {
				t.Fatalf("Pass-1 giant reuse match triggered LoadAll=%d, want 0", disk.LoadAllCalls())
			}
		})
	}
}

// TestHTTPWindowBackstop_Pass1_MixedPartitionOneCursorGroup_RecordOrderParity
// pins the record order of ONE stateful (ConsumeCursorSaturate) cursor group
// that spans both Pass-1 partitions: unstated per-test recordings of the same
// call served from the unfiltered tier, so none is the open test's own and
// cursorGroup keeps them in one group: the in-window ones (filteredPartition,
// SortOrder < 0) and the lax-promoted ones before and after the window
// (SortOrder >= 0). The unwindowed pool walks that group in recorded order
// (recordedBefore); a windowed giant cohort is walked through
// mergeHTTPGiantByReqTime, which needs its off-heap stream in the same
// recorded order, not partition by partition.
func TestHTTPWindowBackstop_Pass1_MixedPartitionOneCursorGroup_RecordOrderParity(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	firstStart := base.Add(50 * time.Second)
	winStart := base.Add(100 * time.Second)
	winEnd := base.Add(110 * time.Second)
	const rawURL = "http://api.internal/v1/one-cursor"

	const total = 100
	pool := make([]*models.Mock, 0, total)
	for i := 0; i < total; i++ {
		var ts time.Time
		switch {
		case i < 30:
			// After the set's first test began, before this window: lax-promoted.
			ts = base.Add(60*time.Second + time.Duration(i)*300*time.Millisecond)
		case i < 70:
			// In the window.
			ts = winStart.Add(time.Duration(i-30) * 200 * time.Millisecond)
		default:
			// After the window: lax-promoted.
			ts = base.Add(200*time.Second + time.Duration(i-70)*300*time.Millisecond)
		}
		m := makeHTTPWindowMock(fmt.Sprintf("cur-%03d", i), "GET", rawURL, fmt.Sprintf(`{"seq":%d}`, i), ts)
		m.Spec.Metadata = map[string]string{"type": "mocks"}
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.Consume = models.ConsumeCursorSaturate
		pool = append(pool, m)
	}

	unlimCopies := make([]*models.Mock, len(pool))
	for i, m := range pool {
		unlimCopies[i] = m.DeepCopy()
	}
	unlimFiltered := pkg.FilterConfigMocksTierAwareNoDeepCopy(context.Background(), zap.NewNop(), unlimCopies, winStart, winEnd, false, firstStart, true)
	unlimMM := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(unlimMM.Close)
	unlimMM.SeedStartupCutoff(firstStart)
	unlimMM.SetMocksWithWindow(nil, unlimFiltered, winStart, winEnd)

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
	win, err := proxy.NewUnfilteredWindow(disk, 32<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	winMM := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(winMM.Close)
	winMM.SeedStartupCutoff(firstStart)
	winMM.SetUnfilteredWindow(win)
	winMM.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
	winMM.SetMocksWithWindow(nil, nil, winStart, winEnd)
	// Reported, not required (origin/main admits the whole cohort).
	t.Logf("window residency: %d of %d", win.Stats().ResidentMocks, total)

	hdrs := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}}
	ctx := context.Background()
	for call := 0; call < total+3; call++ {
		uOK, uStub, _, _, uErr := httpparser.MatchForWindowTest(ctx, "GET", rawURL, hdrs.Clone(), nil, unlimMM, unlimMM, nil, true, true)
		wOK, wStub, _, _, wErr := httpparser.MatchForWindowTest(ctx, "GET", rawURL, hdrs.Clone(), nil, winMM, winMM, nil, true, true)
		if uErr != nil || wErr != nil || !uOK || !wOK || uStub == nil || wStub == nil {
			t.Fatalf("call %d match failed: unlim=(%v,%v,%v) win=(%v,%v,%v)", call, uOK, uStub, uErr, wOK, wStub, wErr)
		}
		if wStub.Name != uStub.Name {
			t.Fatalf("call %d record-order parity mismatch: windowed served %q (ts %s), unwindowed served %q (ts %s)",
				call, wStub.Name, wStub.Spec.ReqTimestampMock.Format(time.RFC3339Nano), uStub.Name, uStub.Spec.ReqTimestampMock.Format(time.RFC3339Nano))
		}
	}
	if disk.LoadAllCalls() != 0 {
		t.Fatalf("Pass-1 giant cursor triggered LoadAll=%d, want 0", disk.LoadAllCalls())
	}
}
