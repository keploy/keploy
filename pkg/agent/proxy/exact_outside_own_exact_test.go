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
