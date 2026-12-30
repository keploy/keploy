package replay

import (
	"context"
	"errors"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type coldStatsPrInstr struct {
	*prInstr
	stats    models.MockStats
	statsErr error
}

func (c *coldStatsPrInstr) GetMockStats(context.Context) (models.MockStats, error) {
	if c.statsErr != nil {
		return models.MockStats{}, c.statsErr
	}
	return c.stats, nil
}

// TestRemoveUnusedMocks_KeepsColdCacheServedAndFailsClosedOnStatsError verifies
// through real RunTestSet that:
//  1. A recording that answered a cold-cache READ is preserved in the prune
//     keep set passed to UpdateMocks without being counted as consumed.
//  2. When GetMockStats fails so cold-cache keep names cannot be read,
//     pruning fails closed (UpdateMocks is NOT called at all).
func TestRemoveUnusedMocks_KeepsColdCacheServedAndFailsClosedOnStatsError(t *testing.T) {
	t.Run("keeps_cold_cache_served_recording_without_counting_consumed", func(t *testing.T) {
		setSwitch(t, false)
		h := newPartialRunHarness(t, 2, 0)
		pinWindows(h)
		h.replayer.config.Test.RemoveUnusedMocks = true

		h.mocks.filtered = []*models.Mock{
			httpAt("mock-t1", 1010),
			httpAt("mock-t8-cold", 8010),
		}
		capDB := &updateCapturingMockDB{prMockDB: h.mocks}
		h.replayer.mockDB = capDB
		h.replayer.instrumentation = &coldStatsPrInstr{
			prInstr: h.instr,
			stats: models.MockStats{
				Loaded:           2,
				Consumed:         1,
				ColdCacheCounted: true,
				ColdCacheServed:  []string{"mock-t8-cold"},
				ColdCacheNotices: []models.ColdCacheNotice{{
					Kind:      models.HTTP,
					CallShape: "GET /config",
					OwnerTest: "test-8",
					MockName:  "mock-t8-cold",
					Message:   "answered from the recording of test test-8",
				}},
			},
		}
		// Only mock-t1 was consumed; mock-t8-cold was NEVER in GetConsumedMocks.
		h.replayer.hookImpl = prHooks{
			consumedFor: consumedByWindow(h, map[string][]models.MockState{
				"test-1": {mongoAt("mock-t1", 1010)},
			}),
		}

		if status := h.run(t); status != models.TestSetStatusPassed {
			t.Fatalf("status = %q, want PASSED", status)
		}
		if capDB.updateCalls != 1 {
			t.Fatalf("UpdateMocks calls = %d, want 1", capDB.updateCalls)
		}
		if _, kept := capDB.updatedConsumed["mock-t8-cold"]; !kept {
			t.Fatalf("UpdateMocks keep set %v dropped cold-cache served recording mock-t8-cold", capDB.updatedConsumed)
		}
		if _, kept := capDB.updatedConsumed["mock-t1"]; !kept {
			t.Fatalf("UpdateMocks keep set %v dropped consumed recording mock-t1", capDB.updatedConsumed)
		}
	})

	t.Run("fails_closed_skips_pruning_when_mock_stats_fail", func(t *testing.T) {
		setSwitch(t, false)
		h := newPartialRunHarness(t, 2, 0)
		pinWindows(h)
		core, logs := observer.New(zap.WarnLevel)
		h.replayer.logger = zap.New(core)
		h.replayer.config.Test.RemoveUnusedMocks = true

		h.mocks.filtered = []*models.Mock{
			httpAt("mock-t1", 1010),
			httpAt("mock-t8-cold", 8010),
		}
		capDB := &updateCapturingMockDB{prMockDB: h.mocks}
		h.replayer.mockDB = capDB
		h.replayer.instrumentation = &coldStatsPrInstr{
			prInstr:  h.instr,
			statsErr: errors.New("agent /mock/stats unreachable"),
		}
		h.replayer.hookImpl = prHooks{
			consumedFor: consumedByWindow(h, map[string][]models.MockState{
				"test-1": {mongoAt("mock-t1", 1010)},
			}),
		}

		if status := h.run(t); status != models.TestSetStatusPassed {
			t.Fatalf("status = %q, want PASSED", status)
		}
		if capDB.updateCalls != 0 {
			t.Fatalf("UpdateMocks calls = %d on GetMockStats error, want 0 (fail closed)", capDB.updateCalls)
		}
		if logs.FilterMessageSnippet("could not read cold-cache served recording names").Len() != 1 {
			t.Fatalf("expected 1 fail-closed prune skip warning, got %+v", logs.All())
		}
	})

	t.Run("fails_closed_skips_pruning_when_proxy_reports_cold_cache_error", func(t *testing.T) {
		setSwitch(t, false)
		h := newPartialRunHarness(t, 2, 0)
		pinWindows(h)
		core, logs := observer.New(zap.WarnLevel)
		h.replayer.logger = zap.New(core)
		h.replayer.config.Test.RemoveUnusedMocks = true

		h.mocks.filtered = []*models.Mock{
			httpAt("mock-t1", 1010),
			httpAt("mock-t8-cold", 8010),
		}
		capDB := &updateCapturingMockDB{prMockDB: h.mocks}
		h.replayer.mockDB = capDB
		h.replayer.instrumentation = &coldStatsPrInstr{
			prInstr: h.instr,
			stats: models.MockStats{
				Loaded:           2,
				ActivityCounted:  true,
				ColdCacheCounted: false,
				ColdCacheError:   "no active mock manager",
			},
		}
		h.replayer.hookImpl = prHooks{
			consumedFor: consumedByWindow(h, map[string][]models.MockState{
				"test-1": {mongoAt("mock-t1", 1010)},
			}),
		}

		if status := h.run(t); status != models.TestSetStatusPassed {
			t.Fatalf("status = %q, want PASSED", status)
		}
		if capDB.updateCalls != 0 {
			t.Fatalf("UpdateMocks calls = %d on ColdCacheError, want 0 (fail closed)", capDB.updateCalls)
		}
		if logs.FilterMessageSnippet("agent could not read cold-cache served recording names").Len() != 1 {
			t.Fatalf("expected 1 fail-closed prune skip warning, got %+v", logs.All())
		}
	})

	t.Run("fails_closed_skips_pruning_when_cold_cache_uncounted_on_exact_agent", func(t *testing.T) {
		setSwitch(t, false)
		h := newPartialRunHarness(t, 2, 0)
		pinWindows(h)
		core, logs := observer.New(zap.WarnLevel)
		h.replayer.logger = zap.New(core)
		h.replayer.config.Test.RemoveUnusedMocks = true

		h.mocks.filtered = []*models.Mock{
			httpAt("mock-t1", 1010),
			httpAt("mock-t8-cold", 8010),
		}
		capDB := &updateCapturingMockDB{prMockDB: h.mocks}
		h.replayer.mockDB = capDB
		h.replayer.instrumentation = &coldStatsPrInstr{
			prInstr: h.instr,
			stats: models.MockStats{
				Loaded:           2,
				ActivityCounted:  true,
				ColdCacheCounted: false,
			},
		}
		h.replayer.hookImpl = prHooks{
			consumedFor: consumedByWindow(h, map[string][]models.MockState{
				"test-1": {mongoAt("mock-t1", 1010)},
			}),
		}

		if status := h.run(t); status != models.TestSetStatusPassed {
			t.Fatalf("status = %q, want PASSED", status)
		}
		if capDB.updateCalls != 0 {
			t.Fatalf("UpdateMocks calls = %d when ColdCacheCounted=false on exact agent, want 0 (fail closed)", capDB.updateCalls)
		}
		if logs.FilterMessageSnippet("agent did not report cold-cache served recording names").Len() != 1 {
			t.Fatalf("expected 1 fail-closed prune skip warning, got %+v", logs.All())
		}
	})
}
