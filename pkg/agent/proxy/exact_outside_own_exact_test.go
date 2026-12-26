package proxy

import (
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestFindOutsideOwnExact_NoTestBegunClockShiftedAndNeverUnstarted(t *testing.T) {
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	mkHTTP := func(name, body string, at time.Time, lt models.Lifetime) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://audit:8080/audit",
					Body:   body,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Body:       `{"ok":true}`,
				},
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:   lt,
				IsFiltered: lt == models.LifetimePerTest,
			},
		}
	}

	mEarlier := mkHTTP("mock-t1", `{"id":65,"ts":"2026-12-25T10:00:00Z"}`, base, models.LifetimePerTest)
	mNoTest := mkHTTP("mock-pool-67", `{"id":67,"ts":"2026-12-25T10:00:05Z"}`, base.Add(5*time.Second), models.LifetimeSession)
	mOwn := mkHTTP("mock-t2-own", `{"id":66,"ts":"2026-12-25T10:00:10Z"}`, base.Add(10*time.Second), models.LifetimePerTest)
	mFuture := mkHTTP("mock-t3-future", `{"id":68,"ts":"2026-12-25T10:00:20Z"}`, base.Add(20*time.Second), models.LifetimePerTest)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	var loadedOwn, loadedFuture atomic.Int32
	all := []*models.Mock{mEarlier, mNoTest, mOwn, mFuture}
	mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
		if kind != models.HTTP {
			return nil
		}
		for _, mk := range all {
			cur := mk
			if !visit(cur.Name, func() (*models.Mock, error) {
				if cur.Name == mOwn.Name {
					loadedOwn.Add(1)
				}
				if cur.Name == mFuture.Name {
					loadedFuture.Add(1)
				}
				return cur, nil
			}) {
				break
			}
		}
		return nil
	})
	mm.SetMocksWithWindow(nil, []*models.Mock{mNoTest}, models.BaseTime, base.Add(time.Hour))
	mm.SetPoolNames([]string{mNoTest.Name})
	mm.ServeExactPool(models.PoolKeyNone, []string{mNoTest.Name})
	mm.ServeExactTest("test-1", []*models.Mock{mEarlier})
	mm.ServeExactPool(models.PoolKeyNone, []string{mNoTest.Name})
	mm.ServeExactTest("test-2", []*models.Mock{mOwn})

	call := mm.MarkCallRound()

	t.Run("finds_no_test_pool_exact_counterpart_while_test2_open", func(t *testing.T) {
		got, restaged := integrations.FindOutsideOwnExact(mm, models.HTTP, call, func(mk *models.Mock) bool {
			return mk.Spec.HTTPReq != nil && mk.Spec.HTTPReq.Body == `{"id":67,"ts":"2026-12-25T10:00:05Z"}`
		})
		if restaged || got != "mock-pool-67" {
			t.Fatalf("got (%q, restaged=%v), want (mock-pool-67, false)", got, restaged)
		}
	})

	t.Run("finds_already_begun_earlier_test_counterpart_from_disk", func(t *testing.T) {
		got, restaged := integrations.FindOutsideOwnExact(mm, models.HTTP, call, func(mk *models.Mock) bool {
			return mk.Spec.HTTPReq != nil && mk.Spec.HTTPReq.Body == `{"id":65,"ts":"2026-12-25T10:00:00Z"}`
		})
		if restaged || got != "mock-t1" {
			t.Fatalf("got (%q, restaged=%v), want (mock-t1, false)", got, restaged)
		}
		if loadedOwn.Load() != 0 || loadedFuture.Load() != 0 {
			t.Fatalf("ineligible mocks decoded from disk: own=%d future=%d, want 0/0", loadedOwn.Load(), loadedFuture.Load())
		}
	})

	t.Run("finds_clock_moved_plus_one_day_counterpart", func(t *testing.T) {
		replayNow := base.Add(24*time.Hour + 5*time.Second)
		got, restaged := integrations.FindOutsideOwnExact(mm, models.HTTP, call, func(mk *models.Mock) bool {
			if mk.Spec.HTTPReq == nil {
				return false
			}
			opts := dynamicval.Options{
				Now:        replayNow,
				RecordedAt: mk.Spec.ReqTimestampMock,
			}
			// Same id=67, timestamp moved +1 day with the replay clock.
			if mk.Name != "mock-pool-67" {
				return false
			}
			v, _, _ := dynamicval.MatchFieldValueVerdict("ts", "2026-12-25T10:00:05Z", "2026-12-26T10:00:05Z", opts)
			return v == dynamicval.VerdictAppMinted
		})
		if restaged || got != "mock-pool-67" {
			t.Fatalf("clock-moved +1d counterpart: got (%q, restaged=%v), want (mock-pool-67, false)", got, restaged)
		}
	})

	t.Run("never_returns_open_test_own_or_unstarted_future_test_or_unknown_value", func(t *testing.T) {
		if got, _ := integrations.FindOutsideOwnExact(mm, models.HTTP, call, func(mk *models.Mock) bool {
			return mk.Spec.HTTPReq != nil && mk.Spec.HTTPReq.Body == `{"id":66,"ts":"2026-12-25T10:00:10Z"}`
		}); got != "" {
			t.Fatalf("open test own mock returned as outside counterpart: %q", got)
		}
		if got, _ := integrations.FindOutsideOwnExact(mm, models.HTTP, call, func(mk *models.Mock) bool {
			return mk.Spec.HTTPReq != nil && mk.Spec.HTTPReq.Body == `{"id":68,"ts":"2026-12-25T10:00:20Z"}`
		}); got != "" {
			t.Fatalf("unstarted future test mock returned as outside counterpart: %q", got)
		}
		if got, _ := integrations.FindOutsideOwnExact(mm, models.HTTP, call, func(mk *models.Mock) bool {
			return mk.Spec.HTTPReq != nil && mk.Spec.HTTPReq.Body == `{"id":999,"ts":"2026-12-25T10:00:05Z"}`
		}); got != "" {
			t.Fatalf("unknown changed value matched outside counterpart: %q", got)
		}
	})
}

func TestFindOutsideOwnExact_GapRecordingBehindUnstartedTestAllowed(t *testing.T) {
	base := time.Date(2026, 12, 26, 11, 26, 47, 895_000_000, time.UTC)
	mkHTTP := func(name, body string, reqAt, resAt time.Time, lt models.Lifetime) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: reqAt,
				ResTimestampMock: resAt,
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://audit:8080/audit",
					Body:   body,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Body:       `{"ok":true}`,
				},
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:   lt,
				IsFiltered: lt == models.LifetimePerTest,
			},
		}
	}

	// Open test window: [base+130us, base+665us].
	// Unstarted future test window: [base+4000us, base+5000us].
	// Unowned gap recording mock-gap-67 sits 800us AFTER the unstarted test's
	// window ends (beyond MockWindowEdgeSkew = 100us), carrying LifetimePerTest
	// and IsFiltered=true as a plain recorded write mapped to no test.
	t8Start, t8End := base.Add(130*time.Microsecond), base.Add(665*time.Microsecond)
	t11Start, t11End := base.Add(4000*time.Microsecond), base.Add(5000*time.Microsecond)
	windows := []models.TestWindow{
		{TestCase: "test-8", Start: t8Start, End: t8End},
		{TestCase: "test-11", Start: t11Start, End: t11End},
	}

	mOwn := mkHTTP("mock-t8-own", `{"id":66}`, base.Add(640*time.Microsecond), base.Add(650*time.Microsecond), models.LifetimePerTest)
	mFutureOwn := mkHTTP("mock-t11-own", `{"id":68}`, base.Add(4500*time.Microsecond), base.Add(4600*time.Microsecond), models.LifetimePerTest)
	mFutureEdge := mkHTTP("mock-t11-edge", `{"id":69}`, t11End.Add(50*time.Microsecond), t11End.Add(60*time.Microsecond), models.LifetimePerTest)
	mFutureInFlight := mkHTTP("mock-t11-inflight", `{"id":70}`, t11Start.Add(-500*time.Microsecond), t11Start.Add(200*time.Microsecond), models.LifetimePerTest)
	mUnownedInFutureWin := mkHTTP("mock-no-test-in-win", `{"id":71}`, base.Add(4700*time.Microsecond), base.Add(4750*time.Microsecond), models.LifetimePerTest)
	mGapBehindUnstarted := mkHTTP("mock-gap-67", `{"id":67}`, t11End.Add(800*time.Microsecond), t11End.Add(850*time.Microsecond), models.LifetimePerTest)

	matchBody := func(want string) func(*models.Mock) bool {
		return func(mk *models.Mock) bool {
			return mk.Spec.HTTPReq != nil && mk.Spec.HTTPReq.Body == want
		}
	}

	t.Run("cold_cache_owners_finds_unowned_gap_and_in_window_never_unstarted_owned", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		var loadedFuture atomic.Int32
		all := []*models.Mock{mOwn, mFutureOwn, mUnownedInFutureWin, mGapBehindUnstarted}
		mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
			if kind != models.HTTP {
				return nil
			}
			for _, mk := range all {
				cur := mk
				if !visit(cur.Name, func() (*models.Mock, error) {
					if cur.Name == mFutureOwn.Name {
						loadedFuture.Add(1)
					}
					return cur, nil
				}) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{mGapBehindUnstarted}, nil, models.BaseTime, base.Add(time.Hour))
		mm.SeedRecordedWindows(windows)
		mm.SetColdCacheOwners(map[string]string{
			mOwn.Name:       "test-8",
			mFutureOwn.Name: "test-11",
		}, []string{"test-8", "test-11"}, []string{mGapBehindUnstarted.Name}, false)
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.ServeExactTest("test-8", []*models.Mock{mOwn})

		call := mm.MarkCallRound()
		if got, restaged := integrations.FindOutsideOwnExact(mm, models.HTTP, call, matchBody(`{"id":67}`)); restaged || got != mGapBehindUnstarted.Name {
			t.Fatalf("gap recording behind unstarted test: got (%q, restaged=%v), want (%q, false)", got, restaged, mGapBehindUnstarted.Name)
		}
		if got, restaged := integrations.FindOutsideOwnExact(mm, models.HTTP, call, matchBody(`{"id":71}`)); restaged || got != mUnownedInFutureWin.Name {
			t.Fatalf("no-test recording inside unstarted window: got (%q, restaged=%v), want (%q, false)", got, restaged, mUnownedInFutureWin.Name)
		}
		if got, _ := integrations.FindOutsideOwnExact(mm, models.HTTP, call, matchBody(`{"id":68}`)); got != "" {
			t.Fatalf("unstarted test owned recording returned: %q", got)
		}
		if loadedFuture.Load() != 0 {
			t.Fatalf("unstarted test owned recording decoded from disk %d times, want 0", loadedFuture.Load())
		}
		if got, _ := integrations.FindOutsideOwnExact(mm, models.HTTP, call, matchBody(`{"id":66}`)); got != "" {
			t.Fatalf("open test owned recording returned: %q", got)
		}
	})

	t.Run("pool_set_with_pool_tests_allows_no_test_outside_pool_never_unstarted_owned", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		var loadedFuture atomic.Int32
		all := []*models.Mock{mOwn, mFutureOwn, mUnownedInFutureWin, mGapBehindUnstarted}
		mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
			if kind != models.HTTP {
				return nil
			}
			for _, mk := range all {
				cur := mk
				if !visit(cur.Name, func() (*models.Mock, error) {
					if cur.Name == mFutureOwn.Name {
						loadedFuture.Add(1)
					}
					return cur, nil
				}) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
		mm.SetPoolTests(map[string][]string{
			"test-8":  {mOwn.Name},
			"test-11": {mFutureOwn.Name},
		})
		// poolSet is non-nil and does NOT list mGapBehindUnstarted or mUnownedInFutureWin.
		mm.SetPoolNames([]string{"mock-unrelated-boot"})
		mm.ServeExactPool(models.PoolKeyNone, []string{"mock-unrelated-boot"})
		mm.ServeExactTest("test-8", []*models.Mock{mOwn})

		call := mm.MarkCallRound()
		if got, restaged := integrations.FindOutsideOwnExact(mm, models.HTTP, call, matchBody(`{"id":67}`)); restaged || got != mGapBehindUnstarted.Name {
			t.Fatalf("gap recording with poolSet!=nil: got (%q, restaged=%v), want (%q, false)", got, restaged, mGapBehindUnstarted.Name)
		}
		if got, restaged := integrations.FindOutsideOwnExact(mm, models.HTTP, call, matchBody(`{"id":71}`)); restaged || got != mUnownedInFutureWin.Name {
			t.Fatalf("no-test recording in unstarted window with poolSet!=nil: got (%q, restaged=%v), want (%q, false)", got, restaged, mUnownedInFutureWin.Name)
		}
		if got, _ := integrations.FindOutsideOwnExact(mm, models.HTTP, call, matchBody(`{"id":68}`)); got != "" {
			t.Fatalf("unstarted test owned recording returned with poolSet!=nil: %q", got)
		}
		if loadedFuture.Load() != 0 {
			t.Fatalf("unstarted test owned recording decoded from disk %d times, want 0", loadedFuture.Load())
		}
	})

	t.Run("window_schedule_fallback_without_owner_table_allows_only_true_gap", func(t *testing.T) {
		for _, withPoolSet := range []bool{false, true} {
			name := "poolSet_nil"
			if withPoolSet {
				name = "poolSet_non_nil"
			}
			t.Run(name, func(t *testing.T) {
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetMocksWithWindow(
					[]*models.Mock{mOwn, mFutureOwn, mFutureEdge, mFutureInFlight, mGapBehindUnstarted},
					nil,
					models.BaseTime,
					base.Add(time.Hour),
				)
				mm.SeedRecordedWindows(windows)
				if withPoolSet {
					mm.SetPoolNames([]string{"mock-unrelated-boot"})
				}
				mm.ServeExactPool(models.PoolKeyNone, nil)
				mm.ServeExactTest("test-8", []*models.Mock{mOwn})

				call := mm.MarkCallRound()
				if got, restaged := integrations.FindOutsideOwnExact(mm, models.HTTP, call, matchBody(`{"id":67}`)); restaged || got != mGapBehindUnstarted.Name {
					t.Fatalf("true gap recording behind unstarted test: got (%q, restaged=%v), want (%q, false)", got, restaged, mGapBehindUnstarted.Name)
				}
				for _, tc := range []struct {
					label string
					body  string
				}{
					{"unstarted_window_inside", `{"id":68}`},
					{"unstarted_window_edge", `{"id":69}`},
					{"unstarted_window_inflight", `{"id":70}`},
					{"open_test_own", `{"id":66}`},
				} {
					if got, _ := integrations.FindOutsideOwnExact(mm, models.HTTP, call, matchBody(tc.body)); got != "" {
						t.Fatalf("%s wrongly returned as outside counterpart: %q", tc.label, got)
					}
				}
			})
		}
	})
}
