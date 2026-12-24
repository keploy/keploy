package replay

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func piiCounterpartRealValueDiffMiss(mockName string) func() ([]models.UnmatchedCall, error) {
	return func() ([]models.UnmatchedCall, error) {
		return []models.UnmatchedCall{{
			Protocol:      "HTTP",
			ActualSummary: "POST /orders",
			ClosestMock:   mockName,
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs: []models.MockFieldDiff{
				{Path: "body.amount", Kind: models.DiffKindValueChanged, Expected: "100", Actual: "200"},
			},
			Kind: models.MissInTest,
		}}, nil
	}
}

// TestRunTestSet_CounterpartVerdictRespectsPerTestPIIMaskedRelaxed verifies
// end-to-end through RunTestSet in default strict mode (KEPLOY_PROVEN unset)
// that after an open test is served a PII-masked answer
// (MockState.PIIMaskedRelaxed=true), the counterpart verdict keeps that test
// green and lists any later changed call, while leaving tests without a masked
// answer -- and other tests in the same set, even across early simulation exits,
// shared pool mock names, or late-settling in-flight calls -- red as before.
func TestRunTestSet_CounterpartVerdictRespectsPerTestPIIMaskedRelaxed(t *testing.T) {
	t.Setenv(provenswitch.Env, "")

	t.Run("masked_answer_then_changed_call_is_green_and_listed", func(t *testing.T) {
		h := newPartialRunHarness(t, 1, 0)
		pinWindows(h)
		mPII := piiReplayMock("mock-pii-1", map[string]string{
			models.PIIMetadataKey:       "v1:deadbeef",
			models.PIIFieldsMetadataKey: "body.email",
		})
		mOrder := httpPostAt("mock-order-1", 1010, "http://orders.svc:8080/orders")
		h.mocks.filtered = []*models.Mock{mPII, mOrder}
		mappingFile(t, h, map[string][]models.MockEntry{
			"test-1": {
				{Name: mPII.Name, Kind: string(models.HTTP)},
				{Name: mOrder.Name, Kind: string(models.HTTP)},
			},
		})
		var call atomic.Int32
		h.replayer.hookImpl = prHooks{
			consumedFor: func() []models.MockState {
				if call.Add(1) == 2 {
					return []models.MockState{{
						Name:                  mPII.Name,
						Kind:                  models.HTTP,
						Usage:                 models.Deleted,
						IsFiltered:            true,
						PIIMaskedRelaxed:      true,
						PIIMaskedRelaxedTests: []string{"test-1"},
					}}
				}
				return nil
			},
		}
		h.instr.mockErrorsFor = missesByTest(piiCounterpartRealValueDiffMiss(mOrder.Name))

		status := h.run(t)
		rep := h.report.report
		if status != models.TestSetStatusPassed || rep.Status != string(models.TestSetStatusPassed) {
			t.Fatalf("status=%s report.Status=%s; want PASSED after masked answer", status, rep.Status)
		}
		t1 := resultOf(t, h, "test-1")
		if t1.Status != models.TestStatusPassed {
			t.Fatalf("test-1 status=%s; want PASSED", t1.Status)
		}
		if hasCategory(t1, models.CallUnmatched) {
			t.Fatalf("test-1 categories=%v; must not carry CALL_UNMATCHED after masked answer", t1.FailureInfo.Category)
		}
		if len(t1.FailureInfo.UnmatchedCalls) != 1 || t1.FailureInfo.UnmatchedCalls[0].ClosestMock != mOrder.Name {
			t.Fatalf("test-1 UnmatchedCalls=%+v; want 1 listed call referencing %s", t1.FailureInfo.UnmatchedCalls, mOrder.Name)
		}
		if got := countNotice(rep.CaptureWarnings, models.PIIMaskedStrictNotice); got != 1 {
			t.Fatalf("CaptureWarnings=%+v; want %q once", rep.CaptureWarnings, models.PIIMaskedStrictNotice)
		}
		if rep.Success != 1 || rep.Failure != 0 {
			t.Fatalf("header success=%d failure=%d; want 1/0", rep.Success, rep.Failure)
		}
	})

	t.Run("no_masked_answer_then_changed_call_is_red", func(t *testing.T) {
		h := newPartialRunHarness(t, 1, 0)
		pinWindows(h)
		mPlain := piiReplayMock("mock-plain-1", nil)
		mOrder := httpPostAt("mock-order-1", 1010, "http://orders.svc:8080/orders")
		h.mocks.filtered = []*models.Mock{mPlain, mOrder}
		mappingFile(t, h, map[string][]models.MockEntry{
			"test-1": {
				{Name: mPlain.Name, Kind: string(models.HTTP)},
				{Name: mOrder.Name, Kind: string(models.HTTP)},
			},
		})
		var call atomic.Int32
		h.replayer.hookImpl = prHooks{
			consumedFor: func() []models.MockState {
				if call.Add(1) == 2 {
					return []models.MockState{{Name: mPlain.Name, Kind: models.HTTP, Usage: models.Deleted, IsFiltered: true, PIIMaskedRelaxed: false}}
				}
				return nil
			},
		}
		h.instr.mockErrorsFor = missesByTest(piiCounterpartRealValueDiffMiss(mOrder.Name))

		status := h.run(t)
		rep := h.report.report
		if status != models.TestSetStatusFailed || rep.Status != string(models.TestSetStatusFailed) {
			t.Fatalf("status=%s report.Status=%s; want FAILED without masked answer", status, rep.Status)
		}
		t1 := resultOf(t, h, "test-1")
		if t1.Status != models.TestStatusFailed || !hasCategory(t1, models.CallUnmatched) {
			t.Fatalf("test-1 status=%s categories=%v; want FAILED with CALL_UNMATCHED", t1.Status, t1.FailureInfo.Category)
		}
		if rep.Success != 0 || rep.Failure != 1 {
			t.Fatalf("header success=%d failure=%d; want 0/1", rep.Success, rep.Failure)
		}
	})

	t.Run("masked_answer_in_another_test_keeps_unrelaxed_test_red", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		pinWindows(h)
		mShared := piiReplayMock("mock-shared-pii", map[string]string{
			models.PIIMetadataKey:       "v1:deadbeef",
			models.PIIFieldsMetadataKey: "body.email",
		})
		mShared.TestModeInfo.IsFiltered = false
		mOrder1 := httpPostAt("mock-order-1", 1010, "http://orders.svc:8080/orders")
		mOrder2 := httpPostAt("mock-order-2", 2010, "http://orders.svc:8080/orders")
		h.mocks.filtered = []*models.Mock{mOrder1, mOrder2, mShared}
		mappingFile(t, h, map[string][]models.MockEntry{
			"test-1": {{Name: mOrder1.Name, Kind: string(models.HTTP)}},
			"test-2": {{Name: mOrder2.Name, Kind: string(models.HTTP)}},
		})
		var call atomic.Int32
		h.replayer.hookImpl = prHooks{
			consumedFor: func() []models.MockState {
				switch call.Add(1) {
				case 2:
					return []models.MockState{{Name: mShared.Name, Kind: models.HTTP, Usage: models.Updated, PIIMaskedRelaxed: true, PIIMaskedRelaxedTests: []string{"test-1"}}}
				case 3:
					return []models.MockState{{Name: mShared.Name, Kind: models.HTTP, Usage: models.Updated, PIIMaskedRelaxed: false}}
				default:
					return nil
				}
			},
		}
		h.instr.mockErrorsFor = missesByTest(
			piiCounterpartRealValueDiffMiss(mOrder1.Name),
			piiCounterpartRealValueDiffMiss(mOrder2.Name),
		)

		status := h.run(t)
		rep := h.report.report
		if status != models.TestSetStatusFailed || rep.Status != string(models.TestSetStatusFailed) {
			t.Fatalf("status=%s report.Status=%s; want FAILED because test-2 had no masked answer", status, rep.Status)
		}
		t1 := resultOf(t, h, "test-1")
		if t1.Status != models.TestStatusPassed || len(t1.FailureInfo.UnmatchedCalls) != 1 || hasCategory(t1, models.CallUnmatched) {
			t.Fatalf("test-1 status=%s unmatched=%d categories=%v; want PASSED + 1 listed call", t1.Status, len(t1.FailureInfo.UnmatchedCalls), t1.FailureInfo.Category)
		}
		t2 := resultOf(t, h, "test-2")
		if t2.Status != models.TestStatusFailed || !hasCategory(t2, models.CallUnmatched) {
			t.Fatalf("test-2 status=%s categories=%v; want FAILED with CALL_UNMATCHED", t2.Status, t2.FailureInfo.Category)
		}
		if rep.Success != 1 || rep.Failure != 1 {
			t.Fatalf("header success=%d failure=%d; want 1/1", rep.Success, rep.Failure)
		}
	})

	t.Run("early_simulate_exit_with_real_MockManager_never_relaxes_next_test", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		pinWindows(h)
		mPII := piiReplayMock("mock-pii-early", map[string]string{
			models.PIIMetadataKey:       "v1:deadbeef",
			models.PIIFieldsMetadataKey: "body.email",
		})
		mOrder2 := httpPostAt("mock-order-2", 2010, "http://orders.svc:8080/orders")
		h.mocks.filtered = []*models.Mock{mPII, mOrder2}
		mappingFile(t, h, map[string][]models.MockEntry{
			"test-1": {{Name: mPII.Name, Kind: string(models.HTTP)}},
			"test-2": {{Name: mOrder2.Name, Kind: string(models.HTTP)}},
		})

		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetFilteredMocks([]*models.Mock{mPII, mOrder2})
		mm.ServeExactTest("test-1", []*models.Mock{mPII})

		h.replayer.hookImpl = &piiSimHooks{
			prHooks: prHooks{
				consumedFor: func() []models.MockState {
					return mm.GetConsumedMocks()
				},
			},
			simulate: func(ctx context.Context, tc *models.TestCase, testSetID string) (interface{}, error) {
				if tc.Name == "test-1" {
					// test-1 consumes its PII-masked mock on the real store, then
					// fails simulate early (leaving consumedList undrained).
					if !mm.DeleteFilteredMock(*mPII) {
						t.Errorf("expected DeleteFilteredMock(%s) to succeed in test-1", mPII.Name)
					}
					return nil, errors.New("upstream connection timeout")
				}
				mm.ServeExactTest("test-2", []*models.Mock{mOrder2})
				return nil, nil
			},
		}
		h.instr.mockErrorsFor = missesByTest(nil, piiCounterpartRealValueDiffMiss(mOrder2.Name))

		status := h.run(t)
		if status != models.TestSetStatusFailed {
			t.Fatalf("status=%s; want FAILED", status)
		}
		t2 := resultOf(t, h, "test-2")
		if t2.Status != models.TestStatusFailed || !hasCategory(t2, models.CallUnmatched) {
			t.Fatalf("test-2 status=%s categories=%v; undrained test-1 PII serve must not relax test-2", t2.Status, t2.FailureInfo.Category)
		}
	})

	t.Run("late_settling_heldScope_from_test1_during_test2_never_relaxes_test2", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		pinWindows(h)
		mBgPII := piiReplayMock("mock-bg-pii", map[string]string{
			models.PIIMetadataKey:       "v1:deadbeef",
			models.PIIFieldsMetadataKey: "body.email",
		})
		mBgPII.TestModeInfo.IsFiltered = false
		mOrder1 := httpPostAt("mock-order-1", 1010, "http://orders.svc:8080/orders")
		mOrder2 := httpPostAt("mock-order-2", 2010, "http://orders.svc:8080/orders")
		h.mocks.filtered = []*models.Mock{mOrder1, mOrder2, mBgPII}
		mappingFile(t, h, map[string][]models.MockEntry{
			"test-1": {{Name: mOrder1.Name, Kind: string(models.HTTP)}},
			"test-2": {{Name: mOrder2.Name, Kind: string(models.HTTP)}},
		})

		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetFilteredMocks([]*models.Mock{mOrder1, mOrder2})
		mm.SetUnFilteredMocks([]*models.Mock{mBgPII})
		mm.ServeExactWorker([]string{mBgPII.Name})
		mm.ServeExactPool("test-set-0", []string{mBgPII.Name})

		var held1 integrations.MockMemDb
		h.replayer.hookImpl = &piiSimHooks{
			prHooks: prHooks{
				consumedFor: func() []models.MockState {
					return mm.GetConsumedMocks()
				},
			},
			simulate: func(ctx context.Context, tc *models.TestCase, testSetID string) (interface{}, error) {
				if tc.Name == "test-1" {
					mm.ServeExactTest("test-1", []*models.Mock{mOrder1})
					call1 := integrations.MarkCallRound(mm)
					held1, _ = integrations.HoldToRound(mm, call1)
					return nil, nil
				}
				mm.ServeExactTest("test-2", []*models.Mock{mOrder2})
				// test-1's held call settles a reusable PII-masked mock while test-2 is open.
				if !held1.MarkMockAsUsed(*mBgPII) {
					t.Errorf("expected held1.MarkMockAsUsed(%s) to succeed", mBgPII.Name)
				}
				return nil, nil
			},
		}
		h.instr.mockErrorsFor = missesByTest(nil, piiCounterpartRealValueDiffMiss(mOrder2.Name))

		status := h.run(t)
		if status != models.TestSetStatusFailed {
			t.Fatalf("status=%s; want FAILED (test-2 was not relaxed)", status)
		}
		t2 := resultOf(t, h, "test-2")
		if t2.Status != models.TestStatusFailed || !hasCategory(t2, models.CallUnmatched) {
			t.Fatalf("test-2 status=%s categories=%v; late-settling held1 serve must not relax test-2", t2.Status, t2.FailureInfo.Category)
		}
		// test-1 must have been credited via PIIMaskedRelaxedTests so any late call of test-1 is relaxed.
		if !h.replayer.exact.isPIIMaskedRelaxed("test-1") {
			t.Fatal("expected test-1 to be credited from PIIMaskedRelaxedTests on held1 serve")
		}
		if h.replayer.exact.isPIIMaskedRelaxed("test-2") {
			t.Fatal("test-2 must not be marked PII-masked relaxed by test-1's held1 serve")
		}
	})

	t.Run("post_loop_failTestsWithMisses_respects_per_test_pii_relaxed", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		pinWindows(h)
		mPII := piiReplayMock("mock-pii-1", map[string]string{
			models.PIIMetadataKey:       "v1:deadbeef",
			models.PIIFieldsMetadataKey: "body.email",
		})
		mOrder1 := httpPostAt("mock-order-1", 1010, "http://orders.svc:8080/orders")
		mOrder2 := httpPostAt("mock-order-2", 2010, "http://orders.svc:8080/orders")
		h.mocks.filtered = []*models.Mock{mPII, mOrder1, mOrder2}
		mappingFile(t, h, map[string][]models.MockEntry{
			"test-1": {
				{Name: mPII.Name, Kind: string(models.HTTP)},
				{Name: mOrder1.Name, Kind: string(models.HTTP)},
			},
			"test-2": {{Name: mOrder2.Name, Kind: string(models.HTTP)}},
		})
		var call atomic.Int32
		h.replayer.hookImpl = prHooks{
			consumedFor: func() []models.MockState {
				if call.Add(1) == 2 {
					return []models.MockState{{Name: mPII.Name, Kind: models.HTTP, Usage: models.Deleted, IsFiltered: true, PIIMaskedRelaxed: true, PIIMaskedRelaxedTests: []string{"test-1"}}}
				}
				return nil
			},
		}
		miss1, _ := piiCounterpartRealValueDiffMiss(mOrder1.Name)()
		miss2, _ := piiCounterpartRealValueDiffMiss(mOrder2.Name)()
		h.replayer.reportDB = &injectPostLoopMissMultiDB{
			prReportDB: h.report,
			inject: map[string][]models.UnmatchedCall{
				"test-1": miss1,
				"test-2": miss2,
			},
		}

		status := h.run(t)
		rep := h.report.report
		if status != models.TestSetStatusFailed {
			t.Fatalf("status=%s; want FAILED (test-2 unrelaxed post-loop miss)", status)
		}
		t1 := resultOf(t, h, "test-1")
		if t1.Status != models.TestStatusPassed || len(t1.FailureInfo.UnmatchedCalls) != 1 || hasCategory(t1, models.CallUnmatched) {
			t.Fatalf("test-1 post-loop status=%s unmatched=%d categories=%v; want PASSED + 1 listed call", t1.Status, len(t1.FailureInfo.UnmatchedCalls), t1.FailureInfo.Category)
		}
		t2 := resultOf(t, h, "test-2")
		if t2.Status != models.TestStatusFailed || !hasCategory(t2, models.CallUnmatched) {
			t.Fatalf("test-2 post-loop status=%s categories=%v; want FAILED with CALL_UNMATCHED", t2.Status, t2.FailureInfo.Category)
		}
		if rep.Success != 1 || rep.Failure != 1 {
			t.Fatalf("header success=%d failure=%d; want 1/1", rep.Success, rep.Failure)
		}
	})

	t.Run("streaming_in_stream_additionalMocks_masked_test_green_and_unrelaxed_red", func(t *testing.T) {
		h := newPartialRunHarness(t, 2, 0)
		pinWindows(h)
		mPII := piiReplayMock("mock-pii-stream", map[string]string{
			models.PIIMetadataKey:       "v1:deadbeef",
			models.PIIFieldsMetadataKey: "body.email",
		})
		mOrder1 := httpPostAt("mock-order-1", 1010, "http://orders.svc:8080/orders")
		mOrder2 := httpPostAt("mock-order-2", 2010, "http://orders.svc:8080/orders")
		h.mocks.filtered = []*models.Mock{mPII, mOrder1, mOrder2}
		mappingFile(t, h, map[string][]models.MockEntry{
			"test-1": {
				{Name: mPII.Name, Kind: string(models.HTTP)},
				{Name: mOrder1.Name, Kind: string(models.HTTP)},
			},
			"test-2": {{Name: mOrder2.Name, Kind: string(models.HTTP)}},
		})
		h.streaming("test-1")
		h.streaming("test-2")
		var call atomic.Int32
		h.replayer.hookImpl = prHooks{
			consumedFor: func() []models.MockState {
				// Call 1 = startup drain; Call 2 = test-1 pre-stream drain (empty);
				// Call 3 = test-1 post-stream additionalMocks drain (PII masked).
				if call.Add(1) == 3 {
					return []models.MockState{{Name: mPII.Name, Kind: models.HTTP, Usage: models.Deleted, IsFiltered: true, PIIMaskedRelaxed: true, PIIMaskedRelaxedTests: []string{"test-1"}}}
				}
				return nil
			},
		}
		h.instr.mockErrorsFor = missesByTest(
			piiCounterpartRealValueDiffMiss(mOrder1.Name),
			piiCounterpartRealValueDiffMiss(mOrder2.Name),
		)

		status := h.run(t)
		rep := h.report.report
		if status != models.TestSetStatusFailed {
			t.Fatalf("streaming status=%s; want FAILED (test-2 unrelaxed)", status)
		}
		t1 := resultOf(t, h, "test-1")
		if t1.Status != models.TestStatusPassed || len(t1.FailureInfo.UnmatchedCalls) != 1 || hasCategory(t1, models.CallUnmatched) {
			t.Fatalf("streaming test-1 status=%s unmatched=%d categories=%v; want PASSED + 1 listed call", t1.Status, len(t1.FailureInfo.UnmatchedCalls), t1.FailureInfo.Category)
		}
		t2 := resultOf(t, h, "test-2")
		if t2.Status != models.TestStatusFailed || !hasCategory(t2, models.CallUnmatched) {
			t.Fatalf("streaming test-2 status=%s categories=%v; want FAILED with CALL_UNMATCHED", t2.Status, t2.FailureInfo.Category)
		}
		if rep.Success != 1 || rep.Failure != 1 {
			t.Fatalf("streaming header success=%d failure=%d; want 1/1", rep.Success, rep.Failure)
		}
	})

	t.Run("retry_passing_clears_prior_cycle_relaxation_and_preserves_cycle0_row", func(t *testing.T) {
		// RetryPassing re-runs passing siblings (test-1) in cycle 1 when another
		// test (test-2) failed in cycle 0.
		h := newPartialRunHarness(t, 2, 0)
		pinWindows(h)
		h.replayer.config.RetryPassing = true
		mPII := piiReplayMock("mock-pii-retry", map[string]string{
			models.PIIMetadataKey:       "v1:deadbeef",
			models.PIIFieldsMetadataKey: "body.email",
		})
		mOrder := httpPostAt("mock-order-1", 1010, "http://orders.svc:8080/orders")
		h.mocks.filtered = []*models.Mock{mPII, mOrder}
		mappingFile(t, h, map[string][]models.MockEntry{
			"test-1": {
				{Name: mPII.Name, Kind: string(models.HTTP)},
				{Name: mOrder.Name, Kind: string(models.HTTP)},
			},
		})
		var t1Runs atomic.Int32
		h.replayer.hookImpl = &piiSimHooks{
			prHooks: prHooks{
				wrongBody: map[string]bool{"test-2": true},
				consumedFor: func() []models.MockState {
					if t1Runs.Load() == 1 {
						return []models.MockState{{Name: mPII.Name, Kind: models.HTTP, Usage: models.Deleted, IsFiltered: true, PIIMaskedRelaxed: true, PIIMaskedRelaxedTests: []string{"test-1"}}}
					}
					return nil
				},
			},
			simulate: func(ctx context.Context, tc *models.TestCase, testSetID string) (interface{}, error) {
				if tc.Name == "test-1" && t1Runs.Add(1) > 1 {
					// Cycle 1 fails simulate early after clearPIIMaskedRelaxed runs.
					return nil, errors.New("cycle-1 simulate error")
				}
				return nil, nil
			},
		}
		h.instr.mockErrorsFor = missesByTest(piiCounterpartRealValueDiffMiss(mOrder.Name), nil)

		status := h.run(t)
		if status != models.TestSetStatusFailed {
			t.Fatalf("status=%s; want FAILED", status)
		}
		if t1Runs.Load() < 2 {
			t.Fatalf("test-1 ran %d time(s); expected RetryPassing to re-run test-1 in cycle 1", t1Runs.Load())
		}
		// Historical cycle-0 row for test-1 must remain PASSED (not retroactively
		// flipped to CALL_UNMATCHED when cycle 1 cleared test-1's relaxation).
		var t1Rows []models.TestResult
		for _, row := range h.report.report.Tests {
			if row.TestCaseID == "test-1" {
				t1Rows = append(t1Rows, row)
			}
		}
		if len(t1Rows) < 2 {
			t.Fatalf("expected >=2 cycle rows for test-1 in report, got %d", len(t1Rows))
		}
		if t1Rows[0].Status != models.TestStatusPassed || hasCategory(t1Rows[0], models.CallUnmatched) {
			t.Fatalf("test-1 cycle-0 row corrupted: status=%s categories=%v; want PASSED without CALL_UNMATCHED", t1Rows[0].Status, t1Rows[0].FailureInfo.Category)
		}
		if t1Rows[1].Status != models.TestStatusFailed {
			t.Fatalf("test-1 cycle-1 row status=%s; want FAILED", t1Rows[1].Status)
		}
	})
}

type piiSimHooks struct {
	prHooks
	simulate func(context.Context, *models.TestCase, string) (interface{}, error)
}

func (s *piiSimHooks) SimulateRequest(ctx context.Context, tc *models.TestCase, testSetID string) (interface{}, error) {
	if s.simulate != nil {
		resp, err := s.simulate(ctx, tc, testSetID)
		if resp != nil || err != nil {
			return resp, err
		}
	}
	return s.prHooks.SimulateRequest(ctx, tc, testSetID)
}

type injectPostLoopMissMultiDB struct {
	*prReportDB
	inject map[string][]models.UnmatchedCall
}

func (d *injectPostLoopMissMultiDB) GetTestCaseResults(ctx context.Context, testRunID, testSetID string) ([]models.TestResult, error) {
	rows, err := d.prReportDB.GetTestCaseResults(ctx, testRunID, testSetID)
	if err != nil {
		return rows, err
	}
	for i := range rows {
		if calls := d.inject[rows[i].TestCaseID]; len(calls) > 0 {
			rows[i].FailureInfo.UnmatchedCalls = append(rows[i].FailureInfo.UnmatchedCalls, calls...)
		}
	}
	return rows, nil
}

// TestLateAndEarlierSetCallsRespectPerTestPIIMaskedRelaxed verifies the
// remaining two counterpart verdict gates -- same-set late calls
// (before_set_calls.go) and earlier-set late calls (earlier_set_calls.go) --
// plus gap-drain isolation, retry-cycle reset, and concurrent read/write race
// safety on exactPlan.
func TestLateAndEarlierSetCallsRespectPerTestPIIMaskedRelaxed(t *testing.T) {
	t.Setenv(provenswitch.Env, "")

	t0 := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	m1 := httpPostAt("mock-order-1", 1010, "http://orders.svc:8080/orders")
	m2 := httpPostAt("mock-order-2", 2010, "http://orders.svc:8080/orders")
	plan := &exactPlan{
		owned: map[string][]string{
			"test-1": {m1.Name},
			"test-2": {m2.Name},
		},
		ownedSet: map[string]map[string]bool{
			"test-1": {m1.Name: true},
			"test-2": {m2.Name: true},
		},
	}
	lookup := map[string]mockDisplayInfo{
		m1.Name: {callKey: models.MockCallKey(m1)},
		m2.Name: {callKey: models.MockCallKey(m2)},
	}
	// Mark only test-1 as PII-masked relaxed.
	plan.notePIIMaskedRelaxed("test-1", []models.MockState{{Name: "mock-pii-1", PIIMaskedRelaxed: true, PIIMaskedRelaxedTests: []string{"test-1"}}})
	// Gap drain carrying test-1's mock (with or without explicit test name) must NOT relax test-2.
	plan.notePIIMaskedRelaxedOwned("test-2", []models.MockState{{Name: m1.Name, PIIMaskedRelaxed: true}})
	if plan.isPIIMaskedRelaxed("test-2") {
		t.Fatal("gap drain with test-1's mock falsely relaxed test-2")
	}

	t.Run("same_set_late_call_before_set_calls", func(t *testing.T) {
		var sc setCalls
		sc.noteResponseReceived("test-1", t0.Add(2*time.Second), time.Millisecond)
		sc.noteResponseReceived("test-2", t0.Add(5*time.Second), time.Millisecond)

		late1 := models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "POST /orders",
			ClosestMock:   m1.Name,
			MatchPhase:    models.MatchPhaseBody,
			FieldDiffs:    []models.MockFieldDiff{{Path: "body.amount", Kind: models.DiffKindValueChanged, Expected: "100", Actual: "200"}},
			Kind:          models.MissInTest,
			Late:          true,
			MadeIn:        "test-1",
			At:            t0.Add(time.Second),
			ArrivalAt:     true,
		}
		late2 := late1
		late2.ClosestMock = m2.Name
		late2.MadeIn = "test-2"
		late2.At = t0.Add(4 * time.Second)
		sc.calls = []models.UnmatchedCall{late1, late2}

		failing := sc.failingBeforeResponseForPlan(plan, nil, lookup, true)
		if len(failing) != 1 || failing[0].MadeIn != "test-2" {
			t.Fatalf("failingBeforeResponseForPlan = %+v; want only test-2 (test-1 relaxed)", failing)
		}
		// test-1's call stays unclaimed and therefore listed in outside(false).
		outside := sc.outside(false)
		if len(outside) != 1 || outside[0].MadeIn != "test-1" {
			t.Fatalf("outside(false) = %+v; want test-1's late call listed", outside)
		}
	})

	t.Run("earlier_set_late_call_earlier_set_calls", func(t *testing.T) {
		var ec earlierSetCalls
		ec.begin("test-set-a")
		ec.noteSpan("test-set-a", "test-1", testSpan{ended: t0.Add(2 * time.Second), unc: time.Millisecond})
		ec.noteSpan("test-set-a", "test-2", testSpan{ended: t0.Add(5 * time.Second), unc: time.Millisecond})
		ec.noteSetPlan("test-set-a", plan, map[string]models.MockState{}, lookup)
		ec.begin("test-set-b")

		c1 := models.UnmatchedCall{
			Protocol:       "HTTP",
			ActualSummary:  "POST /orders",
			ClosestMock:    m1.Name,
			MatchPhase:     models.MatchPhaseBody,
			FieldDiffs:     []models.MockFieldDiff{{Path: "body.amount", Kind: models.DiffKindValueChanged, Expected: "100", Actual: "200"}},
			Kind:           models.MissOutsideTest,
			EarlierSetTest: "test-1",
			EarlierSet:     1,
			At:             t0.Add(time.Second),
			ArrivalAt:      true,
		}
		c2 := c1
		c2.ClosestMock = m2.Name
		c2.EarlierSetTest = "test-2"
		c2.At = t0.Add(4 * time.Second)

		_, taken := ec.take([]models.UnmatchedCall{c1, c2})
		if len(taken) != 2 {
			t.Fatalf("taken = %d; want 2 earlier-set calls recorded", len(taken))
		}
		failing := ec.failing()
		if len(failing) != 1 || failing[0].call.EarlierSetTest != "test-2" {
			t.Fatalf("earlierSetCalls.failing() = %+v; want only test-2 failing (test-1 relaxed and listed)", failing)
		}
	})

	t.Run("retry_passing_cycle0_relaxed_late_call_does_not_fail_cycle1_unmasked_pass", func(t *testing.T) {
		// Cycle 0: test-1 consumes a PII-masked mock, passes, and leaves a
		// before-response late call (MadeIn="test-1") in r.setCalls; test-2 fails,
		// so RetryPassing triggers cycle 1 for passing test-1.
		// Cycle 1: test-1 re-runs cleanly WITHOUT a PII-masked mock (clearing
		// r.exact.piiRelaxed["test-1"]). At set end, failingBeforeResponseForPlan
		// must NOT claim Cycle 0's relaxed late call into UnclaimedCalls (it must
		// remain a notice in OutsideTestMisses).
		h := newPartialRunHarness(t, 2, 0)
		pinWindows(h)
		h.replayer.config.RetryPassing = true
		mPII := piiReplayMock("mock-pii-late-retry", map[string]string{
			models.PIIMetadataKey:       "v1:deadbeef",
			models.PIIFieldsMetadataKey: "body.email",
		})
		mOrder := httpPostAt("mock-order-late-retry", 1010, "http://orders.svc:8080/orders")
		h.mocks.filtered = []*models.Mock{mPII, mOrder}
		mappingFile(t, h, map[string][]models.MockEntry{
			"test-1": {
				{Name: mPII.Name, Kind: string(models.HTTP)},
				{Name: mOrder.Name, Kind: string(models.HTTP)},
			},
		})
		var t1Runs, t2Runs atomic.Int32
		h.replayer.hookImpl = &piiSimHooks{
			prHooks: prHooks{
				consumedFor: func() []models.MockState {
					if t1Runs.Load() == 1 && t2Runs.Load() == 0 {
						return []models.MockState{{Name: mPII.Name, Kind: models.HTTP, Usage: models.Deleted, IsFiltered: true, PIIMaskedRelaxed: true, PIIMaskedRelaxedTests: []string{"test-1"}}}
					}
					return nil
				},
			},
			simulate: func(ctx context.Context, tc *models.TestCase, testSetID string) (interface{}, error) {
				switch tc.Name {
				case "test-1":
					t1Runs.Add(1)
					return &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`}, nil
				case "test-2":
					t2Runs.Add(1)
					return &models.HTTPResp{StatusCode: 200, Body: `{"ok":false}`}, nil
				}
				return nil, nil
			},
		}
		var errReads atomic.Int32
		h.instr.mockErrorsFor = func() ([]models.UnmatchedCall, error) {
			// Read 1: startup; Read 2: test-1 cycle 0 (none); Read 3: test-2 cycle 0
			// delivers a late before-response call made in test-1 during cycle 0.
			if errReads.Add(1) == 3 {
				baseCalls, _ := piiCounterpartRealValueDiffMiss(mOrder.Name)()
				late := baseCalls[0]
				late.Late = true
				late.MadeIn = "test-1"
				late.At = time.Now().UTC().Add(-time.Second)
				late.ArrivalAt = true
				return []models.UnmatchedCall{late}, nil
			}
			return nil, nil
		}

		_ = h.run(t)
		if t1Runs.Load() < 2 {
			t.Fatalf("t1Runs=%d; expected RetryPassing to re-run passing test-1 in cycle 1", t1Runs.Load())
		}
		if len(h.report.report.UnclaimedCalls) != 0 {
			t.Fatalf("UnclaimedCalls = %+v; want 0 (Cycle-0 PII-relaxed late call must not be claimed as failing after Cycle-1 clear)", h.report.report.UnclaimedCalls)
		}
		if len(h.report.report.OutsideTestMisses) != 1 {
			t.Fatalf("OutsideTestMisses = %+v; want 1 notice preserved for Cycle-0 relaxed late call", h.report.report.OutsideTestMisses)
		}
	})

	t.Run("older_agent_fallback_blocks_other_tests_exclusive_mock", func(t *testing.T) {
		p := &exactPlan{
			owned: map[string][]string{
				"test-1": {"mock-t1-only"},
				"test-2": {"mock-t2-only"},
			},
			ownedSet: map[string]map[string]bool{
				"test-1": {"mock-t1-only": true},
				"test-2": {"mock-t2-only": true},
			},
		}
		// Older agent omits PIIMaskedRelaxedTests: test-1's exclusive mock drained
		// while test-2 is active must NOT relax test-2, whereas an unowned pool
		// mock still relaxes test-2.
		p.notePIIMaskedRelaxed("test-2", []models.MockState{{Name: "mock-t1-only", PIIMaskedRelaxed: true}})
		if p.isPIIMaskedRelaxed("test-2") {
			t.Fatal("older-agent fallback must not relax test-2 from a mock exclusively owned by test-1")
		}
		p.notePIIMaskedRelaxed("test-2", []models.MockState{{Name: "mock-shared-pool", PIIMaskedRelaxed: true}})
		if !p.isPIIMaskedRelaxed("test-2") {
			t.Fatal("older-agent fallback must still relax test-2 from an unowned pool mock")
		}
	})

	t.Run("proven_on_parity_preserved", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		p := &exactPlan{
			owned:    map[string][]string{"test-1": {m1.Name}},
			ownedSet: map[string]map[string]bool{"test-1": {m1.Name: true}},
		}
		p.notePIIMaskedRelaxed("test-1", []models.MockState{{Name: "mock-pii", PIIMaskedRelaxed: true, PIIMaskedRelaxedTests: []string{"test-1"}}})
		if !p.isPIIMaskedRelaxed("test-1") {
			t.Fatal("expected exactPlan PII-masked relaxation state to work under KEPLOY_PROVEN=1")
		}
		c1List, _ := piiCounterpartRealValueDiffMiss(m1.Name)()
		c2List, _ := piiCounterpartRealValueDiffMiss(m2.Name)()
		if got := recordedValueMismatchCountForTest(p, "test-1", c1List, nil, lookup); got != 0 {
			t.Fatalf("recordedValueMismatchCountForTest under KEPLOY_PROVEN=1 = %d; want 0 for relaxed test", got)
		}
		if got := recordedValueMismatchCountForTest(p, "test-2", c2List, nil, lookup); got != 0 {
			t.Fatalf("unowned test-2 count = %d; want 0", got)
		}
	})

	t.Run("retry_clear_and_concurrent_access", func(t *testing.T) {
		p := &exactPlan{
			owned:    map[string][]string{"test-1": {m1.Name}},
			ownedSet: map[string]map[string]bool{"test-1": {m1.Name: true}},
		}
		p.notePIIMaskedRelaxed("test-1", []models.MockState{{Name: "mock-pii", PIIMaskedRelaxed: true, PIIMaskedRelaxedTests: []string{"test-1"}}})
		if !p.isPIIMaskedRelaxed("test-1") {
			t.Fatal("expected test-1 relaxed before clear")
		}
		p.clearPIIMaskedRelaxed("test-1")
		if p.isPIIMaskedRelaxed("test-1") {
			t.Fatal("expected clearPIIMaskedRelaxed to clear stale cycle state")
		}
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < 100; j++ {
					p.notePIIMaskedRelaxed("test-1", []models.MockState{{Name: "mock-pii", PIIMaskedRelaxed: true, PIIMaskedRelaxedTests: []string{"test-1"}}})
					_ = p.isPIIMaskedRelaxed("test-1")
					p.clearPIIMaskedRelaxed("test-1")
				}
			}()
		}
		wg.Wait()
	})
}
