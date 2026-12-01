package manager

import (
	"context"
	"net/url"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils/stall"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func httpWatchMock(reqAt, resAt time.Time, rawURL, body string) *models.Mock {
	u, _ := url.Parse(rawURL)
	params := map[string]string{}
	if u != nil {
		for k, vals := range u.Query() {
			if len(vals) > 0 {
				params[k] = vals[0]
			}
		}
	}
	return &models.Mock{
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "mocks",
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
			},
			HTTPReq: &models.HTTPReq{
				Method:    models.Method("GET"),
				URL:       rawURL,
				URLParams: params,
				Header:    map[string]string{"Host": "config.internal"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       body,
			},
			ReqTimestampMock: reqAt,
			ResTimestampMock: resAt,
		},
	}
}

func isWatchLaneMock(m *models.Mock) bool {
	if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
		return false
	}
	if m.Spec.HTTPReq.URLParams["watch"] == "true" {
		return true
	}
	u, err := url.Parse(m.Spec.HTTPReq.URL)
	return err == nil && u.Query().Get("watch") == "true"
}

func advancePastStartupWindow(mgr *SyncMockManager, base time.Time) {
	mgr.SetFirstRequestSignaled()
	for i := 0; i < models.StartupMockTestCaseWindow; i++ {
		ws := base.Add(time.Duration(i) * time.Second)
		mgr.ResolveRange(ws, ws.Add(50*time.Millisecond), "boot-test-"+string(rune('a'+i)), true, false)
	}
}

func drainNonReadThrough(out <-chan *models.Mock) []*models.Mock {
	var got []*models.Mock
	for {
		select {
		case mk := <-out:
			if mk != nil && !mk.IsReadThrough() {
				got = append(got, mk)
			}
		default:
			return got
		}
	}
}

func sumLogField(logs *observer.ObservedLogs, msg, key string) int64 {
	var total int64
	for _, e := range logs.FilterMessage(msg).All() {
		for _, f := range e.Context {
			if f.Key == key {
				total += f.Integer
			}
		}
	}
	return total
}

// TestAsyncLanePreservedAcrossStaleHorizon verifies stale horizon handling:
// past StartupMockTestCaseWindow (with static_dedup OFF), a completed 15s
// HTTP ?watch=true mock (ReqTimestampMock = now-15s, ResTimestampMock = now,
// Spec.Async == nil) is dropped as dropped_outside_any_window without
// SetAsyncMatcher, and is emitted intact (Spec.Async still nil, not mapped to
// the unrelated test window) with SetAsyncMatcher under both KEPLOY_PROVEN=""
// and KEPLOY_PROVEN=1.
func TestAsyncLanePreservedAcrossStaleHorizon(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	bootBase := now.Add(-2 * time.Minute)

	for _, proven := range []string{"", "1"} {
		t.Run(provenswitch.Env+"="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			t.Run("without_matcher_drops_stale_watch", func(t *testing.T) {
				core, logs := observer.New(zapcore.DebugLevel)
				mgr := New(zap.New(core))
				mgr.clock = func() time.Time { return now }
				out := make(chan *models.Mock, 16)
				mgr.SetOutputChannel(out)
				advancePastStartupWindow(mgr, bootBase)

				watch := httpWatchMock(now.Add(-15*time.Second), now, "http://config.internal/v1/flags?watch=true", `{"v":1}`)
				if drop := mgr.AddMock(watch); drop != MockTaken {
					t.Fatalf("AddMock = %q, want %q", drop, MockTaken)
				}
				mgr.ResolveRange(now.Add(-50*time.Millisecond), now, "unrelated-test", true, false)

				if got := drainNonReadThrough(out); len(got) != 0 {
					t.Fatalf("without matcher, expected stale watch to be dropped, got %d non-read-through mocks", len(got))
				}
				if got := sumLogField(logs, "diag/ResolveRange: buffer transition", "dropped_outside_any_window"); got != 1 {
					t.Fatalf("dropped_outside_any_window = %d, want 1", got)
				}
			})

			t.Run("with_matcher_preserves_stale_watch_without_stamping_async", func(t *testing.T) {
				core, logs := observer.New(zapcore.DebugLevel)
				mgr := New(zap.New(core))
				mgr.clock = func() time.Time { return now }
				mgr.SetAsyncMatcher(isWatchLaneMock)
				out := make(chan *models.Mock, 16)
				mappings := make(chan models.TestMockMapping, 16)
				mgr.SetOutputChannel(out)
				mgr.SetMappingChannel(context.Background(), mappings)
				advancePastStartupWindow(mgr, bootBase)

				watch1 := httpWatchMock(now.Add(-15*time.Second), now, "http://config.internal/v1/flags?watch=true", `{"v":1}`)
				watch2 := httpWatchMock(now.Add(-14*time.Second), now, "http://config.internal/v1/flags?watch=true", `{"v":2}`)
				if drop := mgr.AddMock(watch1); drop != MockTaken {
					t.Fatalf("AddMock(watch1) = %q, want %q", drop, MockTaken)
				}
				if drop := mgr.AddMock(watch2); drop != MockTaken {
					t.Fatalf("AddMock(watch2) = %q, want %q", drop, MockTaken)
				}
				mgr.ResolveRange(now.Add(-50*time.Millisecond), now, "unrelated-test", true, true)

				got := drainNonReadThrough(out)
				if len(got) != 2 {
					t.Fatalf("emitted %d non-read-through mocks, want 2", len(got))
				}
				if got[0] != watch1 || got[1] != watch2 {
					t.Fatalf("emitted mocks do not match original watch mocks in order")
				}
				for i, mk := range got {
					if mk.Spec.Async != nil {
						t.Fatalf("mock[%d].Spec.Async = %+v, want nil so downstream AsyncRecorder stamps Seq/Anchor", i, mk.Spec.Async)
					}
					if !mk.TestModeInfo.IsAsyncLane {
						t.Fatalf("mock[%d].TestModeInfo.IsAsyncLane = false, want true", i)
					}
				}
				if dropped := sumLogField(logs, "diag/ResolveRange: buffer transition", "dropped_outside_any_window"); dropped != 0 {
					t.Fatalf("dropped_outside_any_window = %d, want 0", dropped)
				}
				select {
				case m := <-mappings:
					t.Fatalf("async watch mock was falsely mapped to unrelated test: %+v", m)
				default:
				}
			})
		})
	}
}

// TestAsyncLanePreservedAcrossStaticDedup verifies static dedup duplicate window handling:
// past StartupMockTestCaseWindow with static_dedup ON, a fast 2s completed
// HTTP ?watch=true mock whose ReqTimestampMock sits inside a keep=false
// duplicate window OR precedes DeleteMocksStrictlyBefore(horizon) is dropped
// as dropped_duplicate_leftovers without SetAsyncMatcher, and is emitted
// intact (Spec.Async still nil) with SetAsyncMatcher under both
// KEPLOY_PROVEN="" and KEPLOY_PROVEN=1.
func TestAsyncLanePreservedAcrossStaticDedup(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	bootBase := now.Add(-2 * time.Minute)
	dupStart := now.Add(-3 * time.Second)
	dupEnd := now.Add(-1 * time.Second)
	reqAt := now.Add(-2 * time.Second)

	for _, proven := range []string{"", "1"} {
		t.Run(provenswitch.Env+"="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			t.Run("resolve_keep_false_without_matcher_drops", func(t *testing.T) {
				core, logs := observer.New(zapcore.DebugLevel)
				mgr := New(zap.New(core))
				mgr.clock = func() time.Time { return now }
				out := make(chan *models.Mock, 16)
				mgr.SetOutputChannel(out)
				advancePastStartupWindow(mgr, bootBase)

				watch := httpWatchMock(reqAt, now, "http://config.internal/v1/flags?watch=true", `{"v":1}`)
				mgr.AddMock(watch)
				mgr.ResolveRange(dupStart, dupEnd, "dup-0", false, false)

				if got := drainNonReadThrough(out); len(got) != 0 {
					t.Fatalf("without matcher, expected duplicate-window watch to be dropped, got %d", len(got))
				}
				if dropped := sumLogField(logs, "diag/ResolveRange: buffer transition", "dropped_duplicate_leftovers"); dropped != 1 {
					t.Fatalf("dropped_duplicate_leftovers = %d, want 1", dropped)
				}
			})

			t.Run("resolve_keep_false_with_matcher_preserves", func(t *testing.T) {
				core, logs := observer.New(zapcore.DebugLevel)
				mgr := New(zap.New(core))
				mgr.clock = func() time.Time { return now }
				mgr.SetAsyncMatcher(isWatchLaneMock)
				out := make(chan *models.Mock, 16)
				mgr.SetOutputChannel(out)
				advancePastStartupWindow(mgr, bootBase)

				watch := httpWatchMock(reqAt, now, "http://config.internal/v1/flags?watch=true", `{"v":1}`)
				mgr.AddMock(watch)
				mgr.ResolveRange(dupStart, dupEnd, "dup-0", false, false)

				got := drainNonReadThrough(out)
				if len(got) != 1 || got[0] != watch {
					t.Fatalf("with matcher, got %d mocks (%v), want the original watch mock", len(got), got)
				}
				if got[0].Spec.Async != nil {
					t.Fatalf("Spec.Async = %+v, want nil", got[0].Spec.Async)
				}
				if dropped := sumLogField(logs, "diag/ResolveRange: buffer transition", "dropped_duplicate_leftovers"); dropped != 0 {
					t.Fatalf("dropped_duplicate_leftovers = %d, want 0", dropped)
				}
			})

			t.Run("delete_strictly_before_without_matcher_drops", func(t *testing.T) {
				core, logs := observer.New(zapcore.DebugLevel)
				mgr := New(zap.New(core))
				mgr.clock = func() time.Time { return now }
				out := make(chan *models.Mock, 16)
				mgr.SetOutputChannel(out)
				advancePastStartupWindow(mgr, bootBase)

				watch := httpWatchMock(reqAt, now, "http://config.internal/v1/flags?watch=true", `{"v":1}`)
				mgr.AddMock(watch)
				mgr.DeleteMocksStrictlyBefore(now.Add(-500 * time.Millisecond))

				if got := drainNonReadThrough(out); len(got) != 0 {
					t.Fatalf("without matcher, expected pre-horizon watch to be dropped, got %d", len(got))
				}
				if dropped := sumLogField(logs, "diag/DeleteMocksStrictlyBefore: buffer transition", "dropped_duplicate_leftovers"); dropped != 1 {
					t.Fatalf("dropped_duplicate_leftovers = %d, want 1", dropped)
				}
			})

			t.Run("delete_strictly_before_with_matcher_preserves", func(t *testing.T) {
				core, logs := observer.New(zapcore.DebugLevel)
				mgr := New(zap.New(core))
				mgr.clock = func() time.Time { return now }
				mgr.SetAsyncMatcher(isWatchLaneMock)
				out := make(chan *models.Mock, 16)
				mgr.SetOutputChannel(out)
				advancePastStartupWindow(mgr, bootBase)

				watch := httpWatchMock(reqAt, now, "http://config.internal/v1/flags?watch=true", `{"v":1}`)
				mgr.AddMock(watch)
				mgr.DeleteMocksStrictlyBefore(now.Add(-500 * time.Millisecond))

				got := drainNonReadThrough(out)
				if len(got) != 1 || got[0] != watch {
					t.Fatalf("with matcher, got %d mocks (%v), want the original watch mock", len(got), got)
				}
				if got[0].Spec.Async != nil {
					t.Fatalf("Spec.Async = %+v, want nil", got[0].Spec.Async)
				}
				if dropped := sumLogField(logs, "diag/DeleteMocksStrictlyBefore: buffer transition", "dropped_duplicate_leftovers"); dropped != 0 {
					t.Fatalf("dropped_duplicate_leftovers = %d, want 0", dropped)
				}
			})

			t.Run("late_flush_after_keep_false_window_with_matcher_preserves", func(t *testing.T) {
				core, logs := observer.New(zapcore.DebugLevel)
				mgr := New(zap.New(core))
				mgr.clock = func() time.Time { return now }
				mgr.SetAsyncMatcher(isWatchLaneMock)
				out := make(chan *models.Mock, 16)
				mgr.SetOutputChannel(out)
				advancePastStartupWindow(mgr, bootBase)

				// Duplicate window resolves BEFORE the watch completes and enters AddMock.
				mgr.ResolveRange(dupStart, dupEnd, "dup-0", false, false)

				watch := httpWatchMock(reqAt, now, "http://config.internal/v1/flags?watch=true", `{"v":1}`)
				mgr.AddMock(watch)
				mgr.FlushOwnedWindows()

				got := drainNonReadThrough(out)
				if len(got) != 1 || got[0] != watch {
					t.Fatalf("with matcher, late flush got %d mocks (%v), want the original watch mock", len(got), got)
				}
				if got[0].Spec.Async != nil {
					t.Fatalf("Spec.Async = %+v, want nil", got[0].Spec.Async)
				}
				if dropped := sumLogField(logs, "diag/FlushOwnedWindows: buffer transition", "dropped_duplicate_leftovers"); dropped != 0 {
					t.Fatalf("dropped_duplicate_leftovers = %d, want 0", dropped)
				}
			})
		})
	}
}

// TestNonMatchingHTTPMockStillPrunedWithAsyncMatcher ensures installing an
// async matcher does not relax StaleHorizon or static-dedup pruning for
// ordinary non-matching HTTP mocks.
func TestNonMatchingHTTPMockStillPrunedWithAsyncMatcher(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	bootBase := now.Add(-2 * time.Minute)

	for _, proven := range []string{"", "1"} {
		t.Run(provenswitch.Env+"="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			t.Run("stale_horizon", func(t *testing.T) {
				core, logs := observer.New(zapcore.DebugLevel)
				mgr := New(zap.New(core))
				mgr.clock = func() time.Time { return now }
				mgr.SetAsyncMatcher(isWatchLaneMock)
				out := make(chan *models.Mock, 16)
				mgr.SetOutputChannel(out)
				advancePastStartupWindow(mgr, bootBase)

				regular := httpWatchMock(now.Add(-15*time.Second), now, "http://config.internal/v1/orders?watch=false", `{"order":1}`)
				mgr.AddMock(regular)
				mgr.ResolveRange(now.Add(-50*time.Millisecond), now, "fresh-test", true, false)

				if got := drainNonReadThrough(out); len(got) != 0 {
					t.Fatalf("non-matching stale HTTP mock leaked through: %d mocks", len(got))
				}
				if dropped := sumLogField(logs, "diag/ResolveRange: buffer transition", "dropped_outside_any_window"); dropped != 1 {
					t.Fatalf("dropped_outside_any_window = %d, want 1", dropped)
				}
			})

			t.Run("duplicate_window_and_delete_before", func(t *testing.T) {
				core, logs := observer.New(zapcore.DebugLevel)
				mgr := New(zap.New(core))
				mgr.clock = func() time.Time { return now }
				mgr.SetAsyncMatcher(isWatchLaneMock)
				out := make(chan *models.Mock, 16)
				mgr.SetOutputChannel(out)
				advancePastStartupWindow(mgr, bootBase)

				dupStart := now.Add(-3 * time.Second)
				dupEnd := now.Add(-1 * time.Second)
				regular1 := httpWatchMock(now.Add(-2*time.Second), now, "http://config.internal/v1/orders", `{"order":1}`)
				mgr.AddMock(regular1)
				mgr.ResolveRange(dupStart, dupEnd, "dup-0", false, false)

				if got := drainNonReadThrough(out); len(got) != 0 {
					t.Fatalf("non-matching duplicate-window HTTP mock leaked through: %d mocks", len(got))
				}
				if dropped := sumLogField(logs, "diag/ResolveRange: buffer transition", "dropped_duplicate_leftovers"); dropped != 1 {
					t.Fatalf("ResolveRange dropped_duplicate_leftovers = %d, want 1", dropped)
				}

				regular2 := httpWatchMock(now.Add(-2*time.Second), now, "http://config.internal/v1/orders", `{"order":2}`)
				mgr.AddMock(regular2)
				mgr.DeleteMocksStrictlyBefore(now.Add(-500 * time.Millisecond))

				if got := drainNonReadThrough(out); len(got) != 0 {
					t.Fatalf("non-matching pre-horizon HTTP mock leaked through: %d mocks", len(got))
				}
				if dropped := sumLogField(logs, "diag/DeleteMocksStrictlyBefore: buffer transition", "dropped_duplicate_leftovers"); dropped != 1 {
					t.Fatalf("DeleteMocksStrictlyBefore dropped_duplicate_leftovers = %d, want 1", dropped)
				}
			})
		})
	}
}

func TestAsyncMatcherPressureNilAndClear(t *testing.T) {
	// Nil receiver must not panic.
	var nilMgr *SyncMockManager
	nilMgr.SetAsyncMatcher(isWatchLaneMock)

	mgr := New(zap.NewNop())
	out := make(chan *models.Mock, 16)
	mgr.SetOutputChannel(out)
	mgr.SetAsyncMatcher(isWatchLaneMock)
	now := time.Now()
	advancePastStartupWindow(mgr, now.Add(-2*time.Minute))

	// Under memory pressure, a matching async-lane mock survives while a
	// non-matching per-test HTTP mock is dropped.
	mgr.SetMemoryPressure(true)
	during := time.Now()
	watch := httpWatchMock(during, during, "http://config.internal/v1/flags?watch=true", `{"v":1}`)
	regular := httpWatchMock(during, during, "http://config.internal/v1/orders", `{"order":1}`)
	if drop := mgr.AddMock(watch); drop != MockTaken {
		t.Fatalf("AddMock(watch) during pressure = %q, want %q", drop, MockTaken)
	}
	if drop := mgr.AddMock(regular); drop != MockDroppedUnderPressure {
		t.Fatalf("AddMock(regular) during pressure = %q, want %q", drop, MockDroppedUnderPressure)
	}
	mgr.SetMemoryPressure(false)
	mgr.FlushOwnedWindows()

	got := drainNonReadThrough(out)
	if len(got) != 1 || got[0] != watch {
		t.Fatalf("after pressure flush got %d mocks, want the watch mock", len(got))
	}

	// Clearing the matcher restores normal pruning for subsequent watch mocks.
	mgr.SetAsyncMatcher(nil)
	fixedNow := time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC)
	mgr.clock = func() time.Time { return fixedNow }
	staleWatch := httpWatchMock(fixedNow.Add(-15*time.Second), fixedNow, "http://config.internal/v1/flags?watch=true", `{"v":2}`)
	mgr.AddMock(staleWatch)
	mgr.ResolveRange(fixedNow.Add(-50*time.Millisecond), fixedNow, "after-clear", true, false)
	if got := drainNonReadThrough(out); len(got) != 0 {
		t.Fatalf("after SetAsyncMatcher(nil), stale watch mock should be dropped, got %d", len(got))
	}
}

// gobClearingSpillFactory wraps fakeSpillFactory so Put clones the mock and
// clears runtime-only IsAsyncLane, matching gob-encoded disk spills whose
// decode zeroes TestModeInfo.IsAsyncLane via clearRuntimeOnly.
type gobClearingSpillFactory struct {
	fakeSpillFactory
}

func (f *gobClearingSpillFactory) NewLane() OutQueueSpillLane {
	return &gobClearingSpillLane{inner: f.fakeSpillFactory.NewLane()}
}

type gobClearingSpillLane struct {
	inner OutQueueSpillLane
}

func (l *gobClearingSpillLane) Put(mock *models.Mock, owner string, size int64) bool {
	cp := *mock
	cp.TestModeInfo.IsAsyncLane = false
	return l.inner.Put(&cp, owner, size)
}

func (l *gobClearingSpillLane) Len() int { return l.inner.Len() }
func (l *gobClearingSpillLane) Peek() (*models.Mock, string, int64, error) {
	return l.inner.Peek()
}
func (l *gobClearingSpillLane) Pop()         { l.inner.Pop() }
func (l *gobClearingSpillLane) Discard() int { return l.inner.Discard() }
func (l *gobClearingSpillLane) Detach() OutQueueSpillLane {
	d := l.inner.Detach()
	if d == nil {
		return nil
	}
	return &gobClearingSpillLane{inner: d}
}

// TestDroppedAsyncLaneMockLeavesOutNoTests verifies that dropping an
// async-lane mock on its way out (output-queue full, corrupt spill, or stalled
// consumer after gob-like spill decode) leaves out ZERO test cases — neither
// later tests nor tests whose window overlapped the watch's request time —
// matching the recorder's fateExcluded policy for async mocks.
func TestDroppedAsyncLaneMockLeavesOutNoTests(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		t.Run(provenswitch.Env+"="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			t.Run("output_full_past_startup", func(t *testing.T) {
				now := time.Now()
				mgr := New(zap.NewNop())
				mgr.SetAsyncMatcher(isWatchLaneMock)
				out := make(chan *models.Mock, 64)
				mgr.SetOutputChannel(out)
				advancePastStartupWindow(mgr, now.Add(-2*time.Minute))

				req := now.Add(-20 * time.Second)
				// Record an already-sent test whose window overlaps the watch request.
				if !mgr.SendingTestCase("t-overlap-sent", req.Add(-1*time.Second), req.Add(1*time.Second)) {
					t.Fatal("baseline overlapping test case should be allowed before drop")
				}

				watch := httpWatchMock(req, req.Add(100*time.Millisecond), "http://config.internal/v1/flags?watch=true", `{"v":1}`)
				mgr.AddMock(watch)
				if !watch.TestModeInfo.IsAsyncLane {
					t.Fatal("watch mock should be tagged IsAsyncLane")
				}
				mgr.dropOut(watch, "", mgr.revokeEpoch.Load(), string(MockDroppedOutputFull))

				if mgr.WasMockDroppedForTC("t-overlap-sent") {
					t.Fatal("dropped async-lane mock revoked an already-sent overlapping test case")
				}
				if !mgr.SendingTestCase("t-overlap-later", req.Add(-500*time.Millisecond), req.Add(500*time.Millisecond)) {
					t.Fatal("dropped async-lane mock left out an overlapping test case")
				}
				later := time.Now()
				if orphaned, _ := mgr.WasMockOrphanedInWindow(later.Add(-50*time.Millisecond), later); orphaned {
					t.Fatal("dropped async-lane mock opened a shared orphan span for later tests")
				}
				if !mgr.SendingTestCase("t-later", later.Add(-50*time.Millisecond), later) {
					t.Fatal("dropped async-lane mock left out a later test case")
				}
			})

			t.Run("output_full_boot_startup", func(t *testing.T) {
				now := time.Now()
				mgr := New(zap.NewNop())
				mgr.SetAsyncMatcher(isWatchLaneMock)
				out := make(chan *models.Mock, 64)
				mgr.SetOutputChannel(out)
				// Do NOT advance past startup window so watch is tagged IsStartup too.
				req := now.Add(-20 * time.Second)
				watch := httpWatchMock(req, req.Add(100*time.Millisecond), "http://config.internal/v1/flags?watch=true", `{"v":1}`)
				mgr.AddMock(watch)
				if !watch.TestModeInfo.IsAsyncLane || !watch.TestModeInfo.IsStartup {
					t.Fatalf("expected IsAsyncLane=true and IsStartup=true, got (%v, %v)",
						watch.TestModeInfo.IsAsyncLane, watch.TestModeInfo.IsStartup)
				}
				mgr.dropOut(watch, "", mgr.revokeEpoch.Load(), string(MockDroppedOutputFull))

				later := time.Now()
				if orphaned, _ := mgr.WasMockOrphanedInWindow(later.Add(-50*time.Millisecond), later); orphaned {
					t.Fatal("dropped boot async-lane mock opened a shared orphan span")
				}
				if !mgr.SendingTestCase("t-later", later.Add(-50*time.Millisecond), later) {
					t.Fatal("dropped boot async-lane mock left out a later test case")
				}
			})

			t.Run("corrupt_spill", func(t *testing.T) {
				req := time.Now().Add(-time.Minute)
				mgr := New(zap.NewNop())
				mgr.outClock, mgr.outStall = &stall.ManualClock{}, time.Hour
				mgr.SetAsyncMatcher(isWatchLaneMock)
				out := make(chan *models.Mock, 1)
				out <- &models.Mock{Name: "filler"}
				mgr.SetOutputChannel(out)
				base := processOutQueued.Load()
				mgr.SetOutQueueSpill(&fakeSpillFactory{ramLimit: 1, failPeekAt: 1})
				registerSpillCleanup(t, mgr, out, base, nil)

				// Keep watch as a startup async-lane mock (worst case for leave-out).
				watch := httpWatchMock(req.Add(time.Millisecond), req.Add(2*time.Millisecond), "http://config.internal/v1/flags?watch=true", `{"v":1}`)
				watch.Name = "spilled-watch"
				watch.DeriveLifetime()
				watch.TestModeInfo.IsAsyncLane = true
				watch.TestModeInfo.IsStartup = true

				mgr.send(makeSizedMock("head", 1024, req), "", nil) // RAM head
				mgr.send(watch, "", nil)                            // spills to disk
				<-out                                               // filler
				<-out                                               // head -> triggers Peek error -> dropCorruptSpill

				deadline := time.Now().Add(5 * time.Second)
				for mgr.OutQueued() && time.Now().Before(deadline) {
					time.Sleep(5 * time.Millisecond)
				}
				if orphaned, _ := mgr.WasMockOrphanedInWindow(req.Add(10*time.Second), req.Add(11*time.Second)); orphaned {
					t.Fatal("corrupt-spilled async-lane mock opened a shared orphan span")
				}
				if !mgr.SendingTestCase("later", req.Add(10*time.Second), req.Add(11*time.Second)) {
					t.Fatal("corrupt-spilled async-lane mock left out a later test case")
				}
				if !mgr.SendingTestCase("overlap", req, req.Add(5*time.Millisecond)) {
					t.Fatal("corrupt-spilled async-lane mock left out an overlapping test case")
				}
				mgr.CloseOutChan()
			})

			t.Run("stalled_spill_gob_clears_runtime_field", func(t *testing.T) {
				req := time.Now().Add(-time.Minute)
				mgr := New(zap.NewNop())
				clk := &stall.ManualClock{}
				mgr.outClock, mgr.outStall = clk, 50*time.Millisecond
				mgr.SetAsyncMatcher(isWatchLaneMock)
				out := make(chan *models.Mock, 1)
				out <- &models.Mock{Name: "filler"}
				mgr.SetOutputChannel(out)
				base := processOutQueued.Load()
				sf := &gobClearingSpillFactory{fakeSpillFactory: fakeSpillFactory{ramLimit: 1}}
				mgr.SetOutQueueSpill(sf)
				registerSpillCleanup(t, mgr, out, base, nil)

				watch := httpWatchMock(req.Add(time.Millisecond), req.Add(2*time.Millisecond), "http://config.internal/v1/flags?watch=true", `{"v":1}`)
				watch.Name = "spilled-gob-watch"
				watch.DeriveLifetime()
				watch.TestModeInfo.IsAsyncLane = true
				watch.TestModeInfo.IsStartup = true

				// Put an async-lane mock in the RAM head too so head's drop doesn't leave out tests.
				head := httpWatchMock(req, req, "http://config.internal/v1/flags?watch=true", `{"v":0}`)
				head.Name = "head-watch"
				head.DeriveLifetime()
				head.TestModeInfo.IsAsyncLane = true
				head.TestModeInfo.IsStartup = true

				mgr.send(head, "", nil)
				mgr.send(watch, "", nil)

				// Stall the drainer without draining out -> giveUpOutQueue -> dropSpilledLane.
				deadline := time.Now().Add(5 * time.Second)
				for mgr.OutQueued() && time.Now().Before(deadline) {
					clk.Advance(100 * time.Millisecond)
					time.Sleep(5 * time.Millisecond)
				}
				if mgr.OutQueued() {
					t.Fatal("drainer did not give up stalled out queue")
				}
				if orphaned, _ := mgr.WasMockOrphanedInWindow(req.Add(10*time.Second), req.Add(11*time.Second)); orphaned {
					t.Fatal("stalled gob-spilled async-lane mock opened a shared orphan span")
				}
				if !mgr.SendingTestCase("later", req.Add(10*time.Second), req.Add(11*time.Second)) {
					t.Fatal("stalled gob-spilled async-lane mock left out a later test case")
				}
				if !mgr.SendingTestCase("overlap", req, req.Add(5*time.Millisecond)) {
					t.Fatal("stalled gob-spilled async-lane mock left out an overlapping test case")
				}
				mgr.CloseOutChan()
			})

			t.Run("stalled_after_spill_pop_gob_clears_runtime_field", func(t *testing.T) {
				req := time.Now().Add(-time.Minute)
				mgr := New(zap.NewNop())
				clk := &stall.ManualClock{}
				mgr.outClock, mgr.outStall = clk, 50*time.Millisecond
				mgr.SetAsyncMatcher(isWatchLaneMock)
				out := make(chan *models.Mock, 1)
				out <- &models.Mock{Name: "filler"}
				mgr.SetOutputChannel(out)
				base := processOutQueued.Load()
				peeked := make(chan struct{}, 1)
				sf := &gobClearingSpillFactory{fakeSpillFactory: fakeSpillFactory{
					ramLimit: 1,
					onPeek: func() {
						select {
						case peeked <- struct{}{}:
						default:
						}
					},
				}}
				mgr.SetOutQueueSpill(sf)
				registerSpillCleanup(t, mgr, out, base, nil)

				if !mgr.SendingTestCase("t-overlap-sent", req, req.Add(5*time.Millisecond)) {
					t.Fatal("baseline overlapping test case should be allowed before drop")
				}

				watch := httpWatchMock(req.Add(time.Millisecond), req.Add(2*time.Millisecond), "http://config.internal/v1/flags?watch=true", `{"v":1}`)
				watch.Name = "spilled-popped-gob-watch"
				watch.DeriveLifetime()
				watch.TestModeInfo.IsAsyncLane = true
				watch.TestModeInfo.IsStartup = true

				// Queue a normal RAM head first so watch spills to disk with IsAsyncLane cleared.
				mgr.send(makeSizedMock("head", 1024, req), "", nil)
				mgr.send(watch, "", nil)
				if gotPuts := sf.puts.Load(); gotPuts != 1 {
					t.Fatalf("spill puts = %d, want 1", gotPuts)
				}

				// Drain only the filler so drainOutQueue delivers head into out (filling out
				// again), pops the spilled watch from disk, restores IsAsyncLane, and then
				// stalls on the channel send for that popped watch.
				if got := <-out; got == nil || got.Name != "filler" {
					t.Fatalf("first read from out = %v, want filler", got)
				}
				select {
				case <-peeked:
				case <-time.After(5 * time.Second):
					t.Fatal("drainer did not pop spilled async-lane mock after head was delivered")
				}

				deadline := time.Now().Add(5 * time.Second)
				for mgr.OutQueued() && time.Now().Before(deadline) {
					clk.Advance(100 * time.Millisecond)
					time.Sleep(5 * time.Millisecond)
				}
				if mgr.OutQueued() {
					t.Fatal("drainer did not give up stalled out queue after popping spilled mock")
				}

				select {
				case gotHead := <-out:
					if gotHead == nil || gotHead.Name != "head" {
						t.Fatalf("second read from out = %v, want head", gotHead)
					}
				default:
					t.Fatal("expected head mock to be delivered before stall on popped spilled watch")
				}

				if mgr.WasMockDroppedForTC("t-overlap-sent") {
					t.Fatal("dropped post-spill-pop async-lane mock revoked an already-sent overlapping test case")
				}
				if orphaned, _ := mgr.WasMockOrphanedInWindow(req.Add(10*time.Second), req.Add(11*time.Second)); orphaned {
					t.Fatal("dropped post-spill-pop async-lane mock opened a shared orphan span")
				}
				if !mgr.SendingTestCase("later", req.Add(10*time.Second), req.Add(11*time.Second)) {
					t.Fatal("dropped post-spill-pop async-lane mock left out a later test case")
				}
				if !mgr.SendingTestCase("overlap", req, req.Add(5*time.Millisecond)) {
					t.Fatal("dropped post-spill-pop async-lane mock left out an overlapping test case")
				}
				mgr.CloseOutChan()
			})
		})
	}
}

// TestAsyncLaneNotAttributedReusable pins the separation between
// isAsyncPreserved and attributedReusable under both KEPLOY_PROVEN="" and
// KEPLOY_PROVEN=1: async-lane mocks are preserved across per-test reapers via
// isAsyncPreserved without being classified as attributedReusable.
func TestAsyncLaneNotAttributedReusable(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for _, proven := range []string{"", "1"} {
		t.Run(provenswitch.Env+"="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			mgr := New(zap.NewNop())
			mgr.SetAsyncMatcher(isWatchLaneMock)
			out := make(chan *models.Mock, 16)
			mgr.SetOutputChannel(out)

			laneMock := httpWatchMock(now.Add(-time.Second), now, "http://config.internal/v1/flags?watch=true", `{"v":1}`)
			if drop := mgr.AddMock(laneMock); drop != MockTaken {
				t.Fatalf("AddMock(laneMock) = %q, want %q", drop, MockTaken)
			}
			if !laneMock.TestModeInfo.IsAsyncLane {
				t.Fatal("laneMock.TestModeInfo.IsAsyncLane = false, want true")
			}
			if laneMock.Spec.Async != nil {
				t.Fatalf("laneMock.Spec.Async = %+v, want nil", laneMock.Spec.Async)
			}
			if !isAsyncPreserved(laneMock) {
				t.Fatal("isAsyncPreserved(laneMock) = false, want true")
			}
			if attributedReusable(laneMock) {
				t.Fatal("attributedReusable(laneMock) = true, want false")
			}

			regular := httpWatchMock(now.Add(-time.Second), now, "http://config.internal/v1/orders", `{"order":1}`)
			if drop := mgr.AddMock(regular); drop != MockTaken {
				t.Fatalf("AddMock(regular) = %q, want %q", drop, MockTaken)
			}
			if isAsyncPreserved(regular) {
				t.Fatal("isAsyncPreserved(regular) = true, want false")
			}
			if attributedReusable(regular) {
				t.Fatal("attributedReusable(regular) = true, want false")
			}
		})
	}
}
