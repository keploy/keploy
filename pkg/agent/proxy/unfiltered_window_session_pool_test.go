package proxy

import (
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

const testStreamingWindowKind models.Kind = "TestStreamingWindowKind"

func registerTestStreamingWindowExtractor(t *testing.T) {
	t.Helper()
	unreg := integrations.RegisterWindowKeyExtractor(testStreamingWindowKind, func(m *models.Mock) ([]string, bool, uint8) {
		if m == nil || m.Spec.Metadata == nil {
			return nil, true, 0
		}
		k := m.Spec.Metadata["wkey"]
		if k == "" {
			return nil, true, 0
		}
		return []string{"swk\x00" + k}, false, 0
	})
	integrations.RegisterWindowStreamingKind(testStreamingWindowKind)
	t.Cleanup(unreg)
}

func TestUnfilteredWindow_Pass1SameTimestampBurstBoundedAndKeyed(t *testing.T) {
	registerTestStreamingWindowExtractor(t)
	base := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)

	// Simulate a large session pool where every mock shares the same timestamp
	// inside the active test window (Pass-1 / timestamp mode). Eager staging must
	// stay strictly bounded while EnsureCohort / StreamOffHeapCohort resolves
	// every requested key accurately.
	const (
		keyCount     = 30
		copiesPerKey = 200
		totalMocks   = keyCount * copiesPerKey
	)
	mocks := make([]*models.Mock, 0, totalMocks)
	for k := 0; k < keyCount; k++ {
		for c := 0; c < copiesPerKey; c++ {
			name := fmt.Sprintf("sess-k%02d-c%03d", k, c)
			mocks = append(mocks, makeTestWindowMock(name, testStreamingWindowKind, base.Add(time.Duration(k)*time.Millisecond), map[string]string{
				"wkey": fmt.Sprintf("key-%02d", k),
				"val":  fmt.Sprintf("val-%02d-%03d", k, c),
			}))
		}
	}

	disk := newTestWindowDisk(t, mocks)
	// Budget small enough (512 KiB) that only a fraction of the 6,000 mocks fit.
	win, err := NewUnfilteredWindow(disk, 512<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mm.SetUnfilteredWindow(win)

	// Pass-1 BaseTime staging (applyMapping == false).
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	stBase := win.Stats()
	if stBase.ResidentMocks >= totalMocks/2 {
		t.Fatalf("BaseTime eager resident=%d too large for 512KiB budget (total=%d)", stBase.ResidentMocks, totalMocks)
	}

	// Pass-1 test window covering ALL 6,000 timestamps.
	mm.SetMocksWithWindow(nil, nil, base, base.Add(5*time.Second))
	stSlide := win.Stats()
	if stSlide.ResidentMocks >= totalMocks/2 {
		t.Fatalf("Pass-1 timestamp slide eager resident=%d blew 512KiB budget (total=%d)", stSlide.ResidentMocks, totalMocks)
	}
	if disk.LoadAllCalls() != 0 {
		t.Fatalf("LoadAllCalls = %d, want 0", disk.LoadAllCalls())
	}

	// Query keys across the entire pool: each must be found either resident via
	// EnsureCohort or via StreamOffHeapCohort (when byte-deferred) without
	// dropping any hit or confusing keys with different values.
	for _, targetK := range []int{0, 14, 29} {
		lookupKey := fmt.Sprintf("swk\x00key-%02d", targetK)
		wantVal := fmt.Sprintf("val-%02d-000", targetK)
		wrongVal := fmt.Sprintf("val-%02d-000", (targetK+1)%keyCount)

		endCall := mm.BeginWindowCall()
		if err := mm.EnsureWindowCohort(testStreamingWindowKind, lookupKey); err != nil {
			endCall()
			t.Fatalf("EnsureWindowCohort(%s): %v", lookupKey, err)
		}
		foundEqual := false
		foundWrong := false
		// Scan resident cohort first (just as real parsers do), then stream any
		// deferred off-heap remainder so neither band is missed.
		res, err := mm.GetUnFilteredMocksByKind(testStreamingWindowKind)
		if err != nil {
			endCall()
			t.Fatalf("GetUnFilteredMocksByKind: %v", err)
		}
		for _, mk := range res {
			if mk.Spec.Metadata["wkey"] == fmt.Sprintf("key-%02d", targetK) {
				if mk.Spec.Metadata["val"] == wantVal {
					foundEqual = true
				}
				if mk.Spec.Metadata["val"] == wrongVal {
					foundWrong = true
				}
			}
		}
		if mm.HasDeferredGiantCohort(testStreamingWindowKind, lookupKey) {
			if err := mm.StreamWindowOffHeapCohort(testStreamingWindowKind, []string{lookupKey}, 64, func(chunk []*models.Mock) bool {
				for _, mk := range chunk {
					if mk.Spec.Metadata["val"] == wantVal {
						foundEqual = true
					}
					if mk.Spec.Metadata["val"] == wrongVal {
						foundWrong = true
					}
				}
				return true
			}); err != nil {
				endCall()
				t.Fatalf("StreamWindowOffHeapCohort(%s): %v", lookupKey, err)
			}
		}
		endCall()
		if !foundEqual {
			t.Fatalf("key %s missed expected value %s", lookupKey, wantVal)
		}
		if foundWrong {
			t.Fatalf("key %s returned wrong key's value %s", lookupKey, wrongVal)
		}
	}
	if disk.LoadAllCalls() != 0 {
		t.Fatalf("LoadAllCalls after queries = %d, want 0", disk.LoadAllCalls())
	}
}

func TestUnfilteredWindow_StreamingByteBudgetDeferralBoundary(t *testing.T) {
	registerTestStreamingWindowExtractor(t)
	base := time.Date(2026, 7, 1, 11, 0, 0, 0, time.UTC)

	// Build two cohorts:
	//  - "below": exactly streamingByteDeferMinCount (64) mocks -> admitted even when over budget;
	//  - "above": streamingByteDeferMinCount + 1 (65) mocks -> deferred to StreamOffHeapCohort
	//    when admitting it would push residentBytes past budgetBytes.
	var mocks []*models.Mock
	for i := 0; i < streamingByteDeferMinCount; i++ {
		mocks = append(mocks, makeTestWindowMock(
			fmt.Sprintf("below-%03d", i),
			testStreamingWindowKind,
			base.Add(time.Duration(i)*time.Millisecond),
			map[string]string{"wkey": "below", "tag": fmt.Sprintf("b-%d", i)},
		))
	}
	for i := 0; i < streamingByteDeferMinCount+1; i++ {
		mocks = append(mocks, makeTestWindowMock(
			fmt.Sprintf("above-%03d", i),
			testStreamingWindowKind,
			base.Add(time.Minute+time.Duration(i)*time.Millisecond),
			map[string]string{"wkey": "above", "tag": fmt.Sprintf("a-%d", i)},
		))
	}
	disk := newTestWindowDisk(t, mocks)
	// Tiny 32 KiB budget so a 65-mock cohort (~195 KiB) exceeds budgetBytes.
	win, err := NewUnfilteredWindow(disk, 32<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mm.SetUnfilteredWindow(win)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	mm.SetMocksWithWindow(nil, nil, base.Add(10*time.Minute), base.Add(11*time.Minute))

	endCall := mm.BeginWindowCall()
	defer endCall()

	// Just below/at threshold (64): admitted directly, NOT deferred.
	if err := mm.EnsureWindowCohort(testStreamingWindowKind, "swk\x00below"); err != nil {
		t.Fatalf("EnsureWindowCohort(below): %v", err)
	}
	if mm.HasDeferredGiantCohort(testStreamingWindowKind, "swk\x00below") {
		t.Fatalf("cohort of %d mocks should be admitted directly, not deferred", streamingByteDeferMinCount)
	}

	// Just above threshold (65) and over budget: deferred to streaming, with all
	// 65 mocks reachable via StreamWindowOffHeapCohort (zero dropped hits).
	if err := mm.EnsureWindowCohort(testStreamingWindowKind, "swk\x00above"); err != nil {
		t.Fatalf("EnsureWindowCohort(above): %v", err)
	}
	if !mm.HasDeferredGiantCohort(testStreamingWindowKind, "swk\x00above") {
		t.Fatalf("over-budget streaming cohort of %d mocks should defer to StreamOffHeapCohort", streamingByteDeferMinCount+1)
	}
	seenNames := make(map[string]struct{}, streamingByteDeferMinCount+1)
	seenDifferent := 0
	resAbove, err := mm.GetUnFilteredMocksByKind(testStreamingWindowKind)
	if err != nil {
		t.Fatalf("GetUnFilteredMocksByKind(above): %v", err)
	}
	for _, mk := range resAbove {
		if mk.Spec.Metadata["wkey"] == "above" {
			seenNames[mk.Name] = struct{}{}
		}
	}
	streamedCount := 0
	if err := mm.StreamWindowOffHeapCohort(testStreamingWindowKind, []string{"swk\x00above"}, 16, func(chunk []*models.Mock) bool {
		for _, mk := range chunk {
			if mk.Spec.Metadata["wkey"] == "above" {
				if _, dup := seenNames[mk.Name]; dup {
					t.Errorf("StreamWindowOffHeapCohort returned already-resident mock %s", mk.Name)
				}
				seenNames[mk.Name] = struct{}{}
				streamedCount++
			} else {
				seenDifferent++
			}
		}
		return true
	}); err != nil {
		t.Fatalf("StreamWindowOffHeapCohort(above): %v", err)
	}
	if streamedCount == 0 || len(seenNames) != streamingByteDeferMinCount+1 || seenDifferent != 0 {
		t.Fatalf("above cohort (resident+streamed): unique=%d streamed=%d different=%d, want %d (>0 streamed) and 0",
			len(seenNames), streamedCount, seenDifferent, streamingByteDeferMinCount+1)
	}
}

func TestUnfilteredWindow_ScopedMockDbTwoProcesses(t *testing.T) {
	registerTestStreamingWindowExtractor(t)
	base := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)

	// Two processes share one MockManager backed by UnfilteredWindow; each
	// process's FilterWindowChunk must expose only its own process-visible mocks
	// in both query orders.
	var mocks []*models.Mock
	for i := 0; i < 80; i++ {
		proc := "proc-a"
		if i%2 == 1 {
			proc = "proc-b"
		}
		mocks = append(mocks, makeTestWindowMock(
			fmt.Sprintf("%s-m%03d", proc, i),
			testStreamingWindowKind,
			base.Add(time.Duration(i)*time.Millisecond),
			map[string]string{"wkey": "shared", "owner": proc},
		))
	}
	disk := newTestWindowDisk(t, mocks)
	win, err := NewUnfilteredWindow(disk, 32<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mm.SetUnfilteredWindow(win)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	mm.SetMocksWithWindow(nil, nil, base.Add(5*time.Minute), base.Add(6*time.Minute))

	// Wrap mm in two scoped views with disjoint allow-lists via a minimal
	// WindowChunkFilter wrapper mirroring scopedMockDb's per-process filtering.
	p1 := &testProcScopedDb{MockMemDb: mm, wantOwner: "proc-a"}
	p2 := &testProcScopedDb{MockMemDb: mm, wantOwner: "proc-b"}

	for _, order := range [][2]*testProcScopedDb{{p1, p2}, {p2, p1}} {
		for _, view := range order {
			end := integrations.BeginWindowCall(view)
			if err := integrations.EnsureWindowCohort(view, testStreamingWindowKind, "swk\x00shared"); err != nil {
				end()
				t.Fatalf("EnsureWindowCohort(%s): %v", view.wantOwner, err)
			}
			seen := make(map[string]struct{}, 40)
			resProc, err := view.GetUnFilteredMocksByKind(testStreamingWindowKind)
			if err != nil {
				end()
				t.Fatalf("GetUnFilteredMocksByKind(%s): %v", view.wantOwner, err)
			}
			for _, mk := range view.FilterWindowChunk(resProc) {
				if mk.Spec.Metadata["owner"] != view.wantOwner {
					t.Errorf("process %s leaked resident mock %s owned by %s", view.wantOwner, mk.Name, mk.Spec.Metadata["owner"])
				}
				seen[mk.Name] = struct{}{}
			}
			if err := integrations.StreamWindowOffHeapCohort(view, testStreamingWindowKind, []string{"swk\x00shared"}, 16, func(chunk []*models.Mock) bool {
				for _, mk := range chunk {
					if mk.Spec.Metadata["owner"] != view.wantOwner {
						t.Errorf("process %s leaked mock %s owned by %s", view.wantOwner, mk.Name, mk.Spec.Metadata["owner"])
					}
					if _, dup := seen[mk.Name]; dup {
						t.Errorf("process %s saw duplicate mock %s across resident and stream", view.wantOwner, mk.Name)
					}
					seen[mk.Name] = struct{}{}
				}
				return true
			}); err != nil {
				end()
				t.Fatalf("StreamWindowOffHeapCohort(%s): %v", view.wantOwner, err)
			}
			end()
			if len(seen) != 40 {
				t.Fatalf("process %s saw %d mocks, want 40", view.wantOwner, len(seen))
			}
		}
	}
}

type testProcScopedDb struct {
	integrations.MockMemDb
	wantOwner string
}

func (s *testProcScopedDb) BaseMockDb() integrations.MockMemDb { return s.MockMemDb }

func (s *testProcScopedDb) FilterWindowChunk(chunk []*models.Mock) []*models.Mock {
	out := make([]*models.Mock, 0, len(chunk))
	for _, mk := range chunk {
		if mk != nil && mk.Spec.Metadata["owner"] == s.wantOwner {
			out = append(out, mk)
		}
	}
	return out
}

func TestDiskMocks_RangeWindowAndLoadWindowKeyed(t *testing.T) {
	t.Cleanup(models.RegisterRequestKeys(models.HTTP, func(m *models.Mock) []string {
		if m == nil || m.Spec.HTTPReq == nil || m.Spec.HTTPReq.URL == "" {
			return nil
		}
		return []string{m.Spec.HTTPReq.URL}
	}))
	base := time.Date(2026, 7, 1, 13, 0, 0, 0, time.UTC)
	for _, compact := range []bool{false, true} {
		t.Run(fmt.Sprintf("compact=%v", compact), func(t *testing.T) {
			disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1<<16)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			if compact {
				disk.SetIndexBudget(1 << 20)
			}
			for i := 0; i < 40; i++ {
				path := "/items/alpha"
				if i%2 == 1 {
					path = "/items/beta"
				}
				ts := base.Add(time.Duration(i) * time.Second)
				m := &models.Mock{
					Version: "api.keploy.io/v1beta1",
					Name:    fmt.Sprintf("m-%02d", i),
					Kind:    models.HTTP,
					Spec: models.MockSpec{
						ReqTimestampMock: ts,
						ResTimestampMock: ts.Add(time.Millisecond),
						HTTPReq: &models.HTTPReq{
							Method: models.Method("GET"),
							URL:    "http://svc:8080" + path,
						},
						HTTPResp: &models.HTTPResp{StatusCode: 200, Body: fmt.Sprintf("resp-%d", i)},
					},
				}
				if err := disk.Add(m); err != nil {
					t.Fatalf("Add(%d): %v", i, err)
				}
			}

			// RangeWindow must stream all mocks in [base+10s, base+29s] in chunks
			// and respect early stop.
			var seen []string
			if err := disk.RangeWindow(base.Add(10*time.Second), base.Add(29*time.Second), 7, func(chunk []*models.Mock) bool {
				for _, mk := range chunk {
					seen = append(seen, mk.Name)
				}
				return true
			}); err != nil {
				t.Fatalf("RangeWindow: %v", err)
			}
			if len(seen) != 20 {
				t.Fatalf("RangeWindow count = %d, want 20", len(seen))
			}
			earlyCount := 0
			if err := disk.RangeWindow(base, base.Add(39*time.Second), 5, func(chunk []*models.Mock) bool {
				earlyCount += len(chunk)
				return false
			}); err != nil {
				t.Fatalf("RangeWindow early stop: %v", err)
			}
			if earlyCount != 5 {
				t.Fatalf("RangeWindow early stop read %d mocks, want 5", earlyCount)
			}

			// Inverted window clamps to start instant (matching LoadWindow).
			var inv []string
			if err := disk.RangeWindow(base.Add(10*time.Second), base.Add(5*time.Second), 4, func(chunk []*models.Mock) bool {
				for _, mk := range chunk {
					inv = append(inv, mk.Name)
				}
				return true
			}); err != nil {
				t.Fatalf("RangeWindow inverted: %v", err)
			}
			if len(inv) != 1 || inv[0] != "m-10" {
				t.Fatalf("RangeWindow inverted = %v, want [m-10]", inv)
			}

			// LoadWindowKeyed returns only matching key in window and honors
			// maxDecodedBytes truncation cleanly.
			sampleKeys := models.RequestKeys(&models.Mock{
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{Method: models.Method("GET"), URL: "http://svc:8080/items/alpha"},
				},
			})
			if len(sampleKeys) == 0 {
				t.Skip("HTTP RequestKeys not registered in proxy package test")
			}
			gotAll, truncAll, err := disk.LoadWindowKeyed(base.Add(10*time.Second), base.Add(29*time.Second), models.HTTP, sampleKeys, 0)
			if err != nil {
				t.Fatalf("LoadWindowKeyed(unbounded): %v", err)
			}
			if truncAll || len(gotAll) != 10 {
				t.Fatalf("LoadWindowKeyed(unbounded) = (%d, trunc=%v), want (10, false)", len(gotAll), truncAll)
			}
			gotCap, truncCap, err := disk.LoadWindowKeyed(base.Add(10*time.Second), base.Add(29*time.Second), models.HTTP, sampleKeys, 8000)
			if err != nil {
				t.Fatalf("LoadWindowKeyed(capped): %v", err)
			}
			if !truncCap || len(gotCap) == 0 || len(gotCap) >= len(gotAll) {
				t.Fatalf("LoadWindowKeyed(capped) = (%d, trunc=%v), want truncated subset of %d", len(gotCap), truncCap, len(gotAll))
			}
		})
	}
}
