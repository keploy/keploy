package proxy

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makeHeldScopeStreamMocks(n int, base time.Time) ([]*models.Mock, []string) {
	mocks := make([]*models.Mock, n)
	names := make([]string, n)
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("h2-stream-%06d", i)
		names[i] = name
		reqT := base.Add(time.Duration(i) * time.Microsecond)
		mocks[i] = &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP2,
			Name:    name,
			Spec: models.MockSpec{
				HTTP2Req: &models.HTTP2Req{
					Method:    models.Method("GET"),
					URL:       "/items",
					Authority: "svc:443",
				},
				HTTP2Resp: &models.HTTP2Resp{
					StatusCode: 200,
					Body:       "ok",
				},
				ReqTimestampMock: reqT,
				ResTimestampMock: reqT.Add(time.Nanosecond),
				Metadata:         map[string]string{"type": "mocks"},
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:        models.LifetimeSession,
				LifetimeDerived: true,
			},
		}
		mocks[i].DeriveLifetime()
	}
	return mocks, names
}

func registerTestH2RequestKeys(t *testing.T) {
	t.Helper()
	unreg := models.RegisterRequestKeys(models.HTTP2, func(m *models.Mock) []string {
		if m == nil || m.Spec.HTTP2Req == nil {
			return nil
		}
		return []string{"exact:" + string(m.Spec.HTTP2Req.Method) + ":" + m.Spec.HTTP2Req.URL}
	})
	t.Cleanup(unreg)
}

func TestHeldScope_RangeByKeys_StreamsEarlyStop_6000And30000_200Callers(t *testing.T) {
	registerTestH2RequestKeys(t)
	base := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "t1", Start: base.Add(10 * time.Minute), End: base.Add(11 * time.Minute)},
	}

	type doorSpec struct {
		name    string
		atStart bool
		call    func(h *heldScope, keys []string, visit func(string, func() (*models.Mock, error)) bool) (bool, error)
	}
	doors := []doorSpec{
		{
			name:    "RangeRecordedSetByKeys",
			atStart: false,
			call: func(h *heldScope, keys []string, visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
				return h.RangeRecordedSetByKeys(h, models.HTTP2, keys, visit)
			},
		},
		{
			name:    "RangeAllRecordedSetByKeys",
			atStart: false,
			call: func(h *heldScope, keys []string, visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
				return h.RangeAllRecordedSetByKeys(h, models.HTTP2, keys, visit)
			},
		},
		{
			name:    "RangeAppStartByKeys",
			atStart: true,
			call: func(h *heldScope, keys []string, visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
				return h.RangeAppStartByKeys(h, models.HTTP2, keys, visit)
			},
		},
	}

	for _, n := range []int{6000, 30000} {
		mocks, names := makeHeldScopeStreamMocks(n, base)
		for _, door := range doors {
			t.Run(fmt.Sprintf("%s_%d", door.name, n), func(t *testing.T) {
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				mm.SeedRecordedWindows(windows)

				var srcVisits atomic.Int64
				mm.SetAppStartRecordingSource(func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
					if kind != models.HTTP2 || len(keys) == 0 || keys[0] != "exact:GET:/items" {
						return nil
					}
					for _, mk := range mocks {
						srcVisits.Add(1)
						cur := mk
						if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
							return nil
						}
					}
					return nil
				})
				mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
					if kind != models.HTTP2 || len(keys) == 0 || keys[0] != "exact:GET:/items" {
						return nil
					}
					for _, mk := range mocks {
						srcVisits.Add(1)
						cur := mk
						if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
							return nil
						}
					}
					return nil
				}, true)
				mm.SetMocksWithWindow(mocks, nil, models.BaseTime, base.Add(time.Hour))
				mm.ServeExactPool(models.PoolKeyNone, names)
				if !door.atStart {
					// Move into gap after t1 (not at app start).
					mm.ServeExactPool("t1", nil)
					mm.ServeExactPool(models.PoolKeyNone, names)
				}

				type posCase struct {
					label     string
					key       string
					targetIdx int // -1 for unknown
					maxPer    int64
				}
				cases := []posCase{
					{label: "first", key: "exact:GET:/items", targetIdx: 0, maxPer: 1},
					{label: "middle", key: "exact:GET:/items", targetIdx: n / 2, maxPer: int64(n/2 + 1)},
					{label: "end", key: "exact:GET:/items", targetIdx: n - 1, maxPer: int64(n)},
					{label: "unknown", key: "exact:GET:/never-recorded", targetIdx: -1, maxPer: 0},
				}

				const callers = 200
				for _, pc := range cases {
					srcVisits.Store(0)
					var callerVisits atomic.Int64
					var matchedCount atomic.Int64
					var usedFail atomic.Int64
					targetName := ""
					if pc.targetIdx >= 0 {
						targetName = names[pc.targetIdx]
					}

					start := time.Now()
					var wg sync.WaitGroup
					wg.Add(callers)
					for c := 0; c < callers; c++ {
						go func() {
							defer wg.Done()
							heldDB, release := integrations.HoldToRound(mm, integrations.MarkCallRound(mm))
							defer release()
							h := heldDB.(*heldScope)
							used, err := door.call(h, []string{pc.key}, func(name string, _ func() (*models.Mock, error)) bool {
								callerVisits.Add(1)
								if targetName != "" && name == targetName {
									matchedCount.Add(1)
									return false
								}
								return true
							})
							if err != nil || !used {
								usedFail.Add(1)
							}
						}()
					}
					wg.Wait()
					elapsed := time.Since(start)

					if usedFail.Load() != 0 {
						t.Fatalf("%s/%s: usedIndex=false or err on %d/%d callers", door.name, pc.label, usedFail.Load(), callers)
					}
					wantMatch := int64(0)
					if pc.targetIdx >= 0 {
						wantMatch = callers
					}
					if matchedCount.Load() != wantMatch {
						t.Fatalf("%s/%s: matched=%d want=%d", door.name, pc.label, matchedCount.Load(), wantMatch)
					}
					gotSrc := srcVisits.Load()
					gotCaller := callerVisits.Load()
					t.Logf("HELDSCOPE_STREAM_RECEIPT door=%s copies=%d callers=%d pos=%s src_visits=%d caller_visits=%d src_per_caller=%.1f wall_ms=%.2f",
						door.name, n, callers, pc.label, gotSrc, gotCaller, float64(gotSrc)/float64(callers), float64(elapsed.Microseconds())/1000.0)
					maxTotal := int64(callers) * pc.maxPer
					if door.atStart && pc.targetIdx >= 0 && pc.targetIdx < maxAppStartDiskKeySliceLen {
						// First concurrent callers on RangeAppStartByKeys may hit the
						// one-time overflow probe (4096 entries) before overflowKeys
						// routes subsequent callers straight to streaming.
						maxTotal = int64(callers)*pc.maxPer + int64(maxAppStartDiskKeySliceLen)*8
						if maxTotal >= int64(callers)*int64(n) {
							maxTotal = int64(callers)*int64(n) - 1
						}
					}
					if gotSrc > maxTotal {
						t.Fatalf("%s/%s: source visits=%d exceeded streaming bound=%d (expected <= %d per caller, got %.1f)",
							door.name, pc.label, gotSrc, maxTotal, pc.maxPer, float64(gotSrc)/float64(callers))
					}
					wantCaller := int64(callers) * pc.maxPer
					if gotCaller != wantCaller {
						t.Fatalf("%s/%s: caller visits=%d want=%d", door.name, pc.label, gotCaller, wantCaller)
					}
				}
			})
		}
	}
}

func TestHeldScope_RangeByKeys_MoveMidWalk_FailsClosed(t *testing.T) {
	registerTestH2RequestKeys(t)
	base := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "t1", Start: base.Add(10 * time.Minute), End: base.Add(11 * time.Minute)},
	}
	mocks, names := makeHeldScopeStreamMocks(500, base)

	type doorCase struct {
		name    string
		atStart bool
		call    func(h *heldScope, keys []string, visit func(string, func() (*models.Mock, error)) bool) (bool, error)
	}
	doors := []doorCase{
		{
			name:    "RangeRecordedSetByKeys",
			atStart: false,
			call: func(h *heldScope, keys []string, visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
				return h.RangeRecordedSetByKeys(h, models.HTTP2, keys, visit)
			},
		},
		{
			name:    "RangeAllRecordedSetByKeys",
			atStart: false,
			call: func(h *heldScope, keys []string, visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
				return h.RangeAllRecordedSetByKeys(h, models.HTTP2, keys, visit)
			},
		},
		{
			name:    "RangeAppStartByKeys",
			atStart: true,
			call: func(h *heldScope, keys []string, visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
				return h.RangeAppStartByKeys(h, models.HTTP2, keys, visit)
			},
		},
	}

	for _, dc := range doors {
		t.Run(dc.name, func(t *testing.T) {
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SeedRecordedWindows(windows)

			var srcVisits int
			mm.SetAppStartRecordingSource(func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, mk := range mocks {
					srcVisits++
					cur := mk
					if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
						return nil
					}
				}
				return nil
			})
			mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, mk := range mocks {
					srcVisits++
					cur := mk
					if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
						return nil
					}
				}
				return nil
			}, true)
			mm.SetMocksWithWindow(mocks, nil, models.BaseTime, base.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, names)
			if !dc.atStart {
				mm.ServeExactPool("t1", nil)
				mm.ServeExactPool(models.PoolKeyNone, names)
			}

			heldDB, release := integrations.HoldToRound(mm, integrations.MarkCallRound(mm))
			defer release()
			h := heldDB.(*heldScope)

			visited := 0
			used, err := dc.call(h, []string{"exact:GET:/items"}, func(name string, _ func() (*models.Mock, error)) bool {
				visited++
				if visited == 3 {
					// Advance staging epoch mid-walk!
					mm.stagingEpoch.Add(1)
				}
				return true
			})
			if err != nil {
				t.Fatalf("%s: unexpected err=%v", dc.name, err)
			}
			if used {
				t.Fatalf("%s: moved mid-walk must return used=false, got used=true (visited=%d srcVisits=%d)", dc.name, visited, srcVisits)
			}
			if visited != 3 {
				t.Fatalf("%s: expected exactly 3 visits before mid-walk move, got visited=%d srcVisits=%d", dc.name, visited, srcVisits)
			}
			if !dc.atStart && srcVisits > 4 {
				t.Fatalf("%s: source did not stop after h.moved(): srcVisits=%d want <= 4", dc.name, srcVisits)
			}
		})
	}
}

func TestHeldScope_RangeByKeys_ReentrantCallback_NoDeadlock(t *testing.T) {
	registerTestH2RequestKeys(t)
	base := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "t1", Start: base.Add(10 * time.Minute), End: base.Add(11 * time.Minute)},
	}
	mocks, names := makeHeldScopeStreamMocks(50, base)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedRecordedWindows(windows)
	mm.SetAppStartRecordingSource(func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, mk := range mocks {
			cur := mk
			if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
				return nil
			}
		}
		return nil
	})
	mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, mk := range mocks {
			cur := mk
			if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
				return nil
			}
		}
		return nil
	}, true)
	mm.SetMocksWithWindow(mocks, nil, models.BaseTime, base.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, names)

	heldDB, release := integrations.HoldToRound(mm, integrations.MarkCallRound(mm))
	defer release()
	h := heldDB.(*heldScope)

	checkReentrant := func(label string, fn func(func(string, func() (*models.Mock, error)) bool) (bool, error)) {
		t.Helper()
		seen := 0
		used, err := fn(func(name string, load func() (*models.Mock, error)) bool {
			seen++
			// Re-entrantly call MockManager / heldScope methods that take store locks.
			_ = h.MockSpent(name)
			_, _ = h.GetPerTestMocksInWindow()
			_, _ = h.GetSessionScopedMocks()
			_ = mm.StagingEpoch()
			mk, lerr := load()
			if lerr != nil || mk == nil {
				t.Errorf("%s: load(%s) failed: %v", label, name, lerr)
				return false
			}
			return seen < 2
		})
		if err != nil || !used || seen != 2 {
			t.Fatalf("%s: used=%v err=%v seen=%d", label, used, err, seen)
		}
	}

	checkReentrant("RangeAppStartByKeys", func(v func(string, func() (*models.Mock, error)) bool) (bool, error) {
		return h.RangeAppStartByKeys(h, models.HTTP2, []string{"exact:GET:/items"}, v)
	})
	checkReentrant("RangeRecordedSetByKeys", func(v func(string, func() (*models.Mock, error)) bool) (bool, error) {
		return h.RangeRecordedSetByKeys(h, models.HTTP2, []string{"exact:GET:/items"}, v)
	})
	checkReentrant("RangeAllRecordedSetByKeys", func(v func(string, func() (*models.Mock, error)) bool) (bool, error) {
		return h.RangeAllRecordedSetByKeys(h, models.HTTP2, []string{"exact:GET:/items"}, v)
	})
}

func TestIsMessageDelivery_CachedNoAndCustomHookPreserved(t *testing.T) {
	// Regular HTTP/2 per-test mock: DeriveLifetime must cache deliveryNo so
	// IsMessageDelivery never re-parses SQS bodies/headers on hot paths, while
	// RegisterMessageDelivery hooks still fire.
	mk := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP2,
		Name:    "h2-per-test-non-sqs",
		Spec: models.MockSpec{
			HTTP2Req: &models.HTTP2Req{
				Method:    models.Method("POST"),
				URL:       "/orders",
				Authority: "api:443",
				Headers:   map[string]string{"content-type": "application/json"},
				Body:      `{"id":1}`,
			},
			HTTP2Resp: &models.HTTP2Resp{
				StatusCode: 200,
				Body:       `{"ok":true}`,
			},
			Metadata: map[string]string{
				"type":                     "mocks",
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
			},
		},
	}
	mk.DeriveLifetime()
	if models.IsMessageDelivery(mk) {
		t.Fatalf("regular HTTP/2 mock must not be classified as message delivery")
	}

	// Custom RegisterMessageDelivery hook must still work even after deliveryNo is cached.
	var hookCalls atomic.Int32
	unreg := models.RegisterMessageDelivery(models.HTTP2, func(m *models.Mock) bool {
		hookCalls.Add(1)
		return m != nil && m.Name == "h2-per-test-non-sqs"
	})
	defer unreg()
	if !models.IsMessageDelivery(mk) {
		t.Fatalf("RegisterMessageDelivery hook must still classify mock as delivery")
	}
	if hookCalls.Load() == 0 {
		t.Fatalf("expected custom hook to be invoked")
	}

	// Ensure integrations.RangeRecordedSetByKeys / RangeAllRecordedSetByKeys /
	// RangeAppStartByKeys interfaces stay satisfied on *heldScope.
	var _ integrations.RecordedSetKeyRanger = (*heldScope)(nil)
	var _ integrations.AllRecordedSetKeyRanger = (*heldScope)(nil)
	var _ integrations.AppStartKeyRanger = (*heldScope)(nil)
}

func TestHeldScope_RangeAppStartByKeys_SingleColdProber_200Callers(t *testing.T) {
	registerTestH2RequestKeys(t)
	base := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "t1", Start: base.Add(10 * time.Minute), End: base.Add(11 * time.Minute)},
	}

	t.Run("giant_6000_single_prober", func(t *testing.T) {
		const (
			n       = 6000
			callers = 200
		)
		mocks, names := makeHeldScopeStreamMocks(n, base)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows(windows)

		var srcVisits atomic.Int64
		mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, mk := range mocks {
				srcVisits.Add(1)
				cur := mk
				if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
					return nil
				}
			}
			return nil
		}, true)
		mm.SetMocksWithWindow(mocks, nil, models.BaseTime, base.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, names)

		startGate := make(chan struct{})
		var ready atomic.Int32
		var matched atomic.Int64
		var failed atomic.Int64
		var wg sync.WaitGroup
		wg.Add(callers)
		for c := 0; c < callers; c++ {
			go func() {
				defer wg.Done()
				ready.Add(1)
				<-startGate
				heldDB, release := integrations.HoldToRound(mm, integrations.MarkCallRound(mm))
				defer release()
				h := heldDB.(*heldScope)
				used, err := h.RangeAppStartByKeys(h, models.HTTP2, []string{"exact:GET:/items"}, func(name string, _ func() (*models.Mock, error)) bool {
					if name == mocks[0].Name {
						matched.Add(1)
						return false
					}
					return true
				})
				if err != nil || !used {
					failed.Add(1)
				}
			}()
		}
		for ready.Load() < callers {
			time.Sleep(time.Millisecond)
		}
		close(startGate)
		wg.Wait()

		if failed.Load() != 0 || matched.Load() != callers {
			t.Fatalf("failed=%d matched=%d want 0/%d", failed.Load(), matched.Load(), callers)
		}
		// Exactly ONE cold prober may buffer maxAppStartDiskKeySliceLen+1
		// entries (4097) before setting overflow; all other 199 callers must
		// stream directly and stop on entry 0 (1 visit each).
		wantMax := int64(maxAppStartDiskKeySliceLen+1) + int64(callers-1)
		if got := srcVisits.Load(); got > wantMax {
			t.Fatalf("cold herd started multiple probes: src_visits=%d want <= %d (single prober)", got, wantMax)
		}
	})

	t.Run("error_releases_probe_and_small_key_caches", func(t *testing.T) {
		mocks, names := makeHeldScopeStreamMocks(32, base)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows(windows)

		var failFirst atomic.Bool
		failFirst.Store(true)
		var srcCalls atomic.Int64
		mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
			srcCalls.Add(1)
			if failFirst.Swap(false) {
				return context.Canceled
			}
			for _, mk := range mocks {
				cur := mk
				if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
					return nil
				}
			}
			return nil
		}, true)
		mm.SetMocksWithWindow(mocks, nil, models.BaseTime, base.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, names)

		heldDB, release := integrations.HoldToRound(mm, integrations.MarkCallRound(mm))
		defer release()
		h := heldDB.(*heldScope)

		// First call fails mid-probe; defer must release the probing claim.
		if _, err := h.RangeAppStartByKeys(h, models.HTTP2, []string{"exact:GET:/items"}, func(string, func() (*models.Mock, error)) bool {
			return true
		}); err == nil {
			t.Fatalf("expected first probe to return error")
		}

		// Second call must re-claim the probe and populate the cache.
		var count int
		used, err := h.RangeAppStartByKeys(h, models.HTTP2, []string{"exact:GET:/items"}, func(string, func() (*models.Mock, error)) bool {
			count++
			return true
		})
		if err != nil || !used || count != len(mocks) {
			t.Fatalf("second probe failed: used=%v err=%v count=%d want %d", used, err, count, len(mocks))
		}

		// Third call must hit appStartDiskKeyCache without invoking diskSrc.
		hitsBefore := appStartDiskKeyCacheHits.Load()
		srcBefore := srcCalls.Load()
		count = 0
		used, err = h.RangeAppStartByKeys(h, models.HTTP2, []string{"exact:GET:/items"}, func(string, func() (*models.Mock, error)) bool {
			count++
			return true
		})
		if err != nil || !used || count != len(mocks) {
			t.Fatalf("cached call failed: used=%v err=%v count=%d", used, err, count)
		}
		if appStartDiskKeyCacheHits.Load() <= hitsBefore || srcCalls.Load() != srcBefore {
			t.Fatalf("expected cache hit without diskSrc call: hits %d->%d srcCalls %d->%d",
				hitsBefore, appStartDiskKeyCacheHits.Load(), srcBefore, srcCalls.Load())
		}
	})
}
