package replay

import (
	"slices"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

type concurrentColdStatsPrInstr struct {
	*coldStatsPrInstr
}

func (*concurrentColdStatsPrInstr) ServesConcurrent() bool { return true }

func httpPostEventsAt(name string, ms int) *models.Mock {
	m := httpAt(name, ms)
	m.Spec.HTTPReq = &models.HTTPReq{
		Method: models.Method("POST"),
		URL:    "http://events.local/events",
	}
	return m
}

// TestRemoveUnusedMocks_KeepsPassingTestsOwnRefusedRecordings verifies that
// --remove-unused-mocks never deletes a passing test's own recorded mocks when
// one or more of its own dependency calls were refused (e.g. multiple free
// recordings of the same call key keep the test green, or a concurrent/masked
// test passes with a refused own call), while still pruning truly unused mocks
// of clean passing tests and preserving learned ReqBodyNoise on consumed mocks.
func TestRemoveUnusedMocks_KeepsPassingTestsOwnRefusedRecordings(t *testing.T) {
	t.Run("two_same_key_refused_calls_keep_both_owned_and_prune_clean_unused", func(t *testing.T) {
		setSwitch(t, false)
		h := newPartialRunHarness(t, 2, 0)
		pinWindows(h)
		h.replayer.config.Test.RemoveUnusedMocks = true

		unusedMock2 := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.REDIS,
			Name:    "unused-mock-2",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: attrAt(2020),
				ResTimestampMock: attrAt(2030),
			},
		}
		h.mocks.filtered = []*models.Mock{
			httpPostEventsAt("post-events-1", 1010),
			httpPostEventsAt("post-events-2", 1020),
			httpAt("used-mock-2", 2010),
			unusedMock2,
		}
		h.replayer.mappingDB = &shMappingDB{
			prMappingDB: &prMappingDB{},
			mapping: &models.Mapping{
				TestCases: []models.MappedTestCase{
					{ID: "test-1", Mocks: []models.MockEntry{{Name: "post-events-1"}, {Name: "post-events-2"}}},
					{ID: "test-2", Mocks: []models.MockEntry{{Name: "used-mock-2"}, {Name: "unused-mock-2"}}},
				},
			},
		}
		capDB := &updateCapturingMockDB{prMockDB: h.mocks}
		h.replayer.mockDB = capDB
		h.replayer.instrumentation = &coldStatsPrInstr{
			prInstr: h.instr,
			stats:   models.MockStats{Loaded: 4, Consumed: 1, ColdCacheCounted: true},
		}
		// test-1 makes two changed POST /events calls; both refuse naming the
		// same ClosestMock ("post-events-1") and test-1 stays PASSED because
		// two free recordings share the same call key. test-2 consumes only
		// used-mock-2 with zero misses, so unused-mock-2 should still be pruned.
		refusedCall := models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "POST http://events.local/events",
			Destination:   "events.local:80",
			MatchPhase:    models.MatchPhaseBody,
			Kind:          models.MissInTest,
			ClosestMock:   "post-events-1",
		}
		h.instr.mockErrorsFor = misses(reads(refusedCall, refusedCall), reads(), reads())
		h.replayer.hookImpl = prHooks{
			consumedFor: consumedByWindow(h, map[string][]models.MockState{
				"test-2": {{Name: "used-mock-2"}},
			}),
		}

		if status := h.run(t); status != models.TestSetStatusPassed {
			t.Fatalf("status = %q, want PASSED", status)
		}
		if capDB.updateCalls != 1 {
			t.Fatalf("UpdateMocks calls = %d, want 1", capDB.updateCalls)
		}
		for _, want := range []string{"post-events-1", "post-events-2", "used-mock-2"} {
			if _, ok := capDB.updatedConsumed[want]; !ok {
				t.Fatalf("UpdateMocks keep set %v dropped required recording %q", capDB.updatedConsumed, want)
			}
		}
		if _, leaked := capDB.updatedConsumed["unused-mock-2"]; leaked {
			t.Fatalf("UpdateMocks keep set %v unexpectedly kept unrelated unused-mock-2", capDB.updatedConsumed)
		}
	})

	t.Run("window_fallback_without_mappings_keeps_all_owned_and_preserves_noise", func(t *testing.T) {
		setSwitch(t, false)
		h := newPartialRunHarness(t, 2, 0)
		pinWindows(h)
		h.replayer.config.Test.RemoveUnusedMocks = true

		winUnused2 := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.REDIS,
			Name:    "win-unused-2",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: attrAt(2020),
				ResTimestampMock: attrAt(2030),
			},
		}
		h.mocks.filtered = []*models.Mock{
			httpPostEventsAt("win-events-1", 1010),
			httpPostEventsAt("win-events-2", 1020),
			httpAt("win-consumed-1", 1030),
			winUnused2,
		}
		capDB := &updateCapturingMockDB{prMockDB: h.mocks}
		h.replayer.mockDB = capDB
		h.replayer.instrumentation = &coldStatsPrInstr{
			prInstr: h.instr,
			stats:   models.MockStats{Loaded: 4, Consumed: 1, ColdCacheCounted: true},
		}
		refusedCall := models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "POST http://events.local/events",
			Destination:   "events.local:80",
			MatchPhase:    models.MatchPhaseBody,
			Kind:          models.MissInTest,
			ClosestMock:   "win-events-1",
		}
		h.instr.mockErrorsFor = misses(reads(refusedCall, refusedCall), reads(), reads())
		h.replayer.hookImpl = prHooks{
			consumedFor: consumedByWindow(h, map[string][]models.MockState{
				"test-1": {{Name: "win-consumed-1", ReqBodyNoise: map[string][]string{"body.ts": {}}}},
			}),
		}

		if status := h.run(t); status != models.TestSetStatusPassed {
			t.Fatalf("status = %q, want PASSED", status)
		}
		if capDB.updateCalls != 1 {
			t.Fatalf("UpdateMocks calls = %d, want 1", capDB.updateCalls)
		}
		for _, want := range []string{"win-events-1", "win-events-2", "win-consumed-1"} {
			if _, ok := capDB.updatedConsumed[want]; !ok {
				t.Fatalf("UpdateMocks keep set %v dropped required recording %q", capDB.updatedConsumed, want)
			}
		}
		if got := capDB.updatedConsumed["win-consumed-1"]; len(got.ReqBodyNoise) != 1 {
			t.Fatalf("win-consumed-1 ReqBodyNoise was clobbered: %+v", got)
		}
		if _, leaked := capDB.updatedConsumed["win-unused-2"]; leaked {
			t.Fatalf("UpdateMocks keep set %v unexpectedly kept unrelated win-unused-2", capDB.updatedConsumed)
		}
	})

	t.Run("not_owned_refused_call_does_not_hold_unrelated_test_mocks", func(t *testing.T) {
		setSwitch(t, false)
		h := newPartialRunHarness(t, 2, 0)
		pinWindows(h)
		h.replayer.config.Test.RemoveUnusedMocks = true

		h.mocks.filtered = []*models.Mock{
			httpAt("used-1", 1010),
			httpAt("unused-1", 1020),
			httpAt("bg-closest", 500),
		}
		h.replayer.mappingDB = &shMappingDB{
			prMappingDB: &prMappingDB{},
			mapping: &models.Mapping{
				TestCases: []models.MappedTestCase{
					{ID: "test-1", Mocks: []models.MockEntry{{Name: "used-1"}, {Name: "unused-1"}}},
				},
			},
		}
		capDB := &updateCapturingMockDB{prMockDB: h.mocks}
		h.replayer.mockDB = capDB
		h.replayer.instrumentation = &coldStatsPrInstr{
			prInstr: h.instr,
			stats:   models.MockStats{Loaded: 3, Consumed: 1, ColdCacheCounted: true},
		}
		notOwnedCall := models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "GET http://bg.local/poll",
			Destination:   "bg.local:80",
			MatchPhase:    models.MatchPhaseBody,
			Kind:          models.MissInTest,
			NotOwned:      true,
			ClosestMock:   "bg-closest",
		}
		h.instr.mockErrorsFor = misses(reads(notOwnedCall), reads(), reads())
		h.replayer.hookImpl = prHooks{
			consumedFor: consumedByWindow(h, map[string][]models.MockState{
				"test-1": {{Name: "used-1"}},
			}),
		}

		if status := h.run(t); status != models.TestSetStatusPassed {
			t.Fatalf("status = %q, want PASSED", status)
		}
		if capDB.updateCalls != 1 {
			t.Fatalf("UpdateMocks calls = %d, want 1", capDB.updateCalls)
		}
		if _, ok := capDB.updatedConsumed["bg-closest"]; !ok {
			t.Fatalf("UpdateMocks keep set %v dropped bg-closest", capDB.updatedConsumed)
		}
		if _, ok := capDB.updatedConsumed["used-1"]; !ok {
			t.Fatalf("UpdateMocks keep set %v dropped used-1", capDB.updatedConsumed)
		}
		if _, leaked := capDB.updatedConsumed["unused-1"]; leaked {
			t.Fatalf("UpdateMocks keep set %v unexpectedly kept unused-1 for a NotOwned miss", capDB.updatedConsumed)
		}
	})

	t.Run("background_only_miss_does_not_hold_unrelated_test_mocks", func(t *testing.T) {
		setSwitch(t, false)
		h := newPartialRunHarness(t, 2, 0)
		pinWindows(h)
		h.replayer.config.Test.RemoveUnusedMocks = true

		h.mocks.filtered = []*models.Mock{
			httpAt("used-1", 1010),
			httpAt("unused-1", 1020),
		}
		h.replayer.mappingDB = &shMappingDB{
			prMappingDB: &prMappingDB{},
			mapping: &models.Mapping{
				TestCases: []models.MappedTestCase{
					{ID: "test-1", Mocks: []models.MockEntry{{Name: "used-1"}, {Name: "unused-1"}}},
				},
			},
		}
		capDB := &updateCapturingMockDB{prMockDB: h.mocks}
		h.replayer.mockDB = capDB
		h.replayer.instrumentation = &coldStatsPrInstr{
			prInstr: h.instr,
			stats:   models.MockStats{Loaded: 2, Consumed: 1, ColdCacheCounted: true},
		}
		bgOnly := models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "GET http://bg.local/poll",
			Destination:   "bg.local:80",
			MatchPhase:    models.MatchPhaseBody,
			Kind:          models.MissExtraCall,
			Background:    true,
		}
		h.instr.mockErrorsFor = misses(reads(bgOnly), reads(), reads())
		h.replayer.hookImpl = prHooks{
			consumedFor: consumedByWindow(h, map[string][]models.MockState{
				"test-1": {{Name: "used-1"}},
			}),
		}

		if status := h.run(t); status != models.TestSetStatusPassed {
			t.Fatalf("status = %q, want PASSED", status)
		}
		if capDB.updateCalls != 1 {
			t.Fatalf("UpdateMocks calls = %d, want 1", capDB.updateCalls)
		}
		if _, ok := capDB.updatedConsumed["used-1"]; !ok {
			t.Fatalf("UpdateMocks keep set %v dropped used-1", capDB.updatedConsumed)
		}
		if _, leaked := capDB.updatedConsumed["unused-1"]; leaked {
			t.Fatalf("UpdateMocks keep set %v unexpectedly kept unused-1 for a Background-only miss", capDB.updatedConsumed)
		}
	})

	t.Run("concurrent_overlap_refused_calls_keep_concurrent_serving_recordings", func(t *testing.T) {
		setSwitch(t, false)
		h := newPartialRunHarness(t, 2, 0)
		pinWindows(h)
		// Make test-1 [1000,1500] and test-2 [1200,1800] overlap so both
		// ev-1 (1250ms) and ev-2 (1300ms) are assigned to test-1 in
		// r.exact.owned, while test-2 sees them only via concurrentServing.
		h.cases[0].HTTPReq.Timestamp = attrAt(1000)
		h.cases[0].HTTPResp.Timestamp = attrAt(1500)
		h.cases[1].HTTPReq.Timestamp = attrAt(1200)
		h.cases[1].HTTPResp.Timestamp = attrAt(1800)
		h.replayer.config.Test.RemoveUnusedMocks = true

		h.mocks.filtered = []*models.Mock{
			httpPostEventsAt("ev-1", 1250),
			httpPostEventsAt("ev-2", 1300),
		}
		capDB := &updateCapturingMockDB{prMockDB: h.mocks}
		h.replayer.mockDB = capDB
		h.replayer.instrumentation = &concurrentColdStatsPrInstr{
			coldStatsPrInstr: &coldStatsPrInstr{
				prInstr: h.instr,
				stats:   models.MockStats{Loaded: 2, Consumed: 0, ColdCacheCounted: true},
			},
		}
		// test-1 passes cleanly; test-2 has two refused own calls naming
		// ClosestMock="ev-1" and stays PASSED because it overlaps test-1.
		refusedCall := models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "POST http://events.local/events",
			Destination:   "events.local:80",
			MatchPhase:    models.MatchPhaseBody,
			Kind:          models.MissInTest,
			ClosestMock:   "ev-1",
		}
		h.instr.mockErrorsFor = misses(reads(), reads(refusedCall, refusedCall), reads())

		if status := h.run(t); status != models.TestSetStatusPassed {
			t.Fatalf("status = %q, want PASSED", status)
		}
		if capDB.updateCalls != 1 {
			t.Fatalf("UpdateMocks calls = %d, want 1", capDB.updateCalls)
		}
		if h.replayer.exact == nil {
			t.Fatalf("expected non-nil r.exact plan for concurrent overlap test")
		}
		if slices.Contains(h.replayer.exact.owned["test-2"], "ev-2") {
			t.Fatalf("test setup expected ev-2 outside exact.owned[test-2], got %v", h.replayer.exact.owned["test-2"])
		}
		if !slices.Contains(h.replayer.exact.concurrentServing("test-2"), "ev-2") {
			t.Fatalf("test setup expected ev-2 in exact.concurrentServing(test-2), got %v", h.replayer.exact.concurrentServing("test-2"))
		}
		for _, want := range []string{"ev-1", "ev-2"} {
			if _, ok := capDB.updatedConsumed[want]; !ok {
				t.Fatalf("UpdateMocks keep set %v dropped concurrent-serving recording %q", capDB.updatedConsumed, want)
			}
		}
	})
}

// TestRemoveUnusedMocks_KeepsLateCallRecordingsWithoutLifetime proves that
// refused calls arriving after a test's HTTP response (late calls) preserve
// their recordings across --remove-unused-mocks even when the recording states
// no lifetime (legacy HTTP and MySQL recordings) and even when ClosestMock is
// empty or shared across multiple late calls, so a subsequent replay still has
// the recordings available to answer.
func TestRemoveUnusedMocks_KeepsLateCallRecordingsWithoutLifetime(t *testing.T) {
	t.Run("old_http_and_mysql_without_lifetime_late_refused_empty_closest_kept_for_replay2", func(t *testing.T) {
		setSwitch(t, false)
		h := newPartialRunHarness(t, 2, 0)
		pinWindows(h)
		h.replayer.config.Test.RemoveUnusedMocks = true

		// Legacy HTTP recording (no MetadataLifetimeKey) inside test-1 window.
		oldHTTP := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    "legacy-http-late-1",
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "HTTP_CLIENT"},
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://audit.local/late",
					Body:   `{"event":"created"}`,
				},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
				ReqTimestampMock: h.cases[0].HTTPReq.Timestamp.Add(50 * time.Millisecond),
				ResTimestampMock: h.cases[0].HTTPReq.Timestamp.Add(60 * time.Millisecond),
			},
		}
		// Legacy MySQL recording (no MetadataLifetimeKey) inside test-1 window,
		// plus a post-response gap MySQL recording (outside test-1 window, in
		// worker scope when no mappings.yaml exists).
		oldMySQLOwn := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    "legacy-mysql-late-own",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: h.cases[0].HTTPReq.Timestamp.Add(70 * time.Millisecond),
				ResTimestampMock: h.cases[0].HTTPReq.Timestamp.Add(80 * time.Millisecond),
			},
		}
		oldMySQLGap := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    "legacy-mysql-late-gap",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: h.cases[0].HTTPResp.Timestamp.Add(50 * time.Millisecond),
				ResTimestampMock: h.cases[0].HTTPResp.Timestamp.Add(60 * time.Millisecond),
			},
		}
		// Unrelated different-protocol unused recording owned by test-2 (which
		// had no late refusal) should still be pruned.
		unrelated := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.REDIS,
			Name:    "unused-test2",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: h.cases[1].HTTPReq.Timestamp.Add(50 * time.Millisecond),
				ResTimestampMock: h.cases[1].HTTPReq.Timestamp.Add(60 * time.Millisecond),
			},
		}

		h.mocks.filtered = []*models.Mock{oldHTTP, oldMySQLOwn, oldMySQLGap, unrelated}
		capDB := &updateCapturingMockDB{prMockDB: h.mocks}
		h.replayer.mockDB = capDB
		h.replayer.instrumentation = &coldStatsPrInstr{
			prInstr: h.instr,
			stats:   models.MockStats{Loaded: 4, Consumed: 0, ColdCacheCounted: true},
		}

		// Both late HTTP and late MySQL calls arrive AFTER test-1's HTTP
		// response and are read at test-2's end with empty ClosestMock (MySQL
		// has no NotOwned lookup and between-tests hides test-1's mocks).
		lateHTTP := models.UnmatchedCall{
			Protocol:      "HTTP",
			ActualSummary: "POST http://audit.local/late",
			Destination:   "audit.local:80",
			MatchPhase:    models.MatchPhaseBody,
			Kind:          models.MissInTest,
			Marked:        models.MissMark{Known: true, Test: "test-1"},
			Late:          true,
			MadeIn:        "test-1",
			At:            h.cases[0].HTTPResp.Timestamp.Add(50 * time.Millisecond),
			ArrivalAt:     true,
		}
		lateMySQL := models.UnmatchedCall{
			Protocol:      "MySQL",
			ActualSummary: "INSERT INTO audit_log",
			Destination:   "mysql:3306",
			MatchPhase:    models.MatchPhaseBody,
			Kind:          models.MissOutsideTest,
			Between:       true,
			MadeAfter:     "test-1",
			At:            h.cases[0].HTTPResp.Timestamp.Add(75 * time.Millisecond),
			ArrivalAt:     true,
		}
		h.instr.mockErrorsFor = misses(reads(), reads(lateHTTP, lateMySQL), reads())

		// Replay 1 with --remove-unused-mocks: set passes, prune runs.
		if status := h.run(t); status != models.TestSetStatusPassed {
			t.Fatalf("replay 1 status = %q, want PASSED", status)
		}
		if capDB.updateCalls != 1 {
			t.Fatalf("replay 1 UpdateMocks calls = %d, want 1", capDB.updateCalls)
		}
		for _, want := range []string{"legacy-http-late-1", "legacy-mysql-late-own", "legacy-mysql-late-gap"} {
			if _, ok := capDB.updatedConsumed[want]; !ok {
				t.Fatalf("replay 1 UpdateMocks keep set %v dropped late-call recording %q", capDB.updatedConsumed, want)
			}
		}
		if _, leaked := capDB.updatedConsumed["unused-test2"]; leaked {
			t.Fatalf("replay 1 UpdateMocks keep set %v unexpectedly kept unrelated unused-test2", capDB.updatedConsumed)
		}

		// Simulate disk after prune: retain only recordings in updatedConsumed
		// and verify replay 2 still has both legacy HTTP and MySQL recordings.
		var surviving []*models.Mock
		for _, m := range h.mocks.filtered {
			if _, ok := capDB.updatedConsumed[m.Name]; ok {
				surviving = append(surviving, m)
			}
		}
		if len(surviving) != 3 {
			t.Fatalf("replay 2 surviving mocks = %d, want 3 (old HTTP + old MySQL own + old MySQL gap)", len(surviving))
		}
	})

	// Red-first for walk B1: a late MySQL INSERT fired after test-1's HTTP
	// response was recorded inside test-2's window (back-to-back or parallel
	// requests, no lifetime). Replay refuses it with MadeAfter="test-1" and
	// empty ClosestMock; --remove-unused-mocks must keep test-2's unconsumed
	// MySQL recording while still pruning an unrelated Redis mock, and a
	// second replay on the surviving mocks still sees the MySQL recording.
	t.Run("old_mysql_recorded_in_next_test_window_kept_and_replay2_passes", func(t *testing.T) {
		setSwitch(t, false)
		h := newPartialRunHarness(t, 2, 0)
		pinWindows(h)
		h.replayer.config.Test.RemoveUnusedMocks = true

		oldMySQLInTest2 := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    "legacy-mysql-late-in-test2",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: h.cases[1].HTTPReq.Timestamp.Add(20 * time.Millisecond),
				ResTimestampMock: h.cases[1].HTTPReq.Timestamp.Add(30 * time.Millisecond),
			},
		}
		unrelatedRedis := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.REDIS,
			Name:    "unused-redis-test2",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: h.cases[1].HTTPReq.Timestamp.Add(40 * time.Millisecond),
				ResTimestampMock: h.cases[1].HTTPReq.Timestamp.Add(50 * time.Millisecond),
			},
		}

		h.mocks.filtered = []*models.Mock{oldMySQLInTest2, unrelatedRedis}
		capDB := &updateCapturingMockDB{prMockDB: h.mocks}
		h.replayer.mockDB = capDB
		h.replayer.instrumentation = &coldStatsPrInstr{
			prInstr: h.instr,
			stats:   models.MockStats{Loaded: 2, Consumed: 0, ColdCacheCounted: true},
		}
		lateMySQL := models.UnmatchedCall{
			Protocol:      "MySQL",
			ActualSummary: "INSERT INTO audit_log",
			Destination:   "mysql:3306",
			MatchPhase:    models.MatchPhaseBody,
			Kind:          models.MissOutsideTest,
			Between:       true,
			MadeAfter:     "test-1",
			At:            h.cases[0].HTTPResp.Timestamp.Add(10 * time.Millisecond),
			ArrivalAt:     true,
		}
		h.instr.mockErrorsFor = misses(reads(), reads(lateMySQL), reads())

		if status := h.run(t); status != models.TestSetStatusPassed {
			t.Fatalf("replay 1 status = %q, want PASSED", status)
		}
		if capDB.updateCalls != 1 {
			t.Fatalf("replay 1 UpdateMocks calls = %d, want 1", capDB.updateCalls)
		}
		if _, ok := capDB.updatedConsumed["legacy-mysql-late-in-test2"]; !ok {
			t.Fatalf("replay 1 UpdateMocks keep set %v dropped cross-window late MySQL recording %q", capDB.updatedConsumed, "legacy-mysql-late-in-test2")
		}
		if _, leaked := capDB.updatedConsumed["unused-redis-test2"]; leaked {
			t.Fatalf("replay 1 UpdateMocks keep set %v unexpectedly kept different-protocol unused-redis-test2", capDB.updatedConsumed)
		}

		// Replay 2 using only the surviving recordings: simulate the late
		// MySQL call now being answered and consumed from the surviving mock.
		var surviving []*models.Mock
		for _, m := range h.mocks.filtered {
			if _, ok := capDB.updatedConsumed[m.Name]; ok {
				surviving = append(surviving, m)
			}
		}
		h2 := newPartialRunHarness(t, 2, 0)
		pinWindows(h2)
		h2.mocks.filtered = surviving
		h2.replayer.mockDB = h2.mocks
		h2.replayer.instrumentation = &coldStatsPrInstr{
			prInstr: h2.instr,
			stats:   models.MockStats{Loaded: len(surviving), Consumed: 1, ColdCacheCounted: true},
		}
		h2.replayer.hookImpl = prHooks{
			consumedFor: consumedByWindow(h2, map[string][]models.MockState{
				"test-2": {{Name: "legacy-mysql-late-in-test2"}},
			}),
		}
		if status := h2.run(t); status != models.TestSetStatusPassed {
			t.Fatalf("replay 2 status = %q, want PASSED", status)
		}
	})

	// Late call landing inside test-2's own view even when test-2 has its own
	// MySQL recording named as ClosestMock (wrong closest) must still preserve
	// test-1's unconsumed MySQL recording while pruning unrelated Redis.
	t.Run("late_mysql_in_other_test_view_wrong_closest_keeps_same_protocol", func(t *testing.T) {
		setSwitch(t, false)
		h := newPartialRunHarness(t, 2, 0)
		pinWindows(h)
		h.replayer.config.Test.RemoveUnusedMocks = true

		oldMySQLInTest1 := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    "legacy-mysql-in-test1",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: h.cases[0].HTTPReq.Timestamp.Add(20 * time.Millisecond),
				ResTimestampMock: h.cases[0].HTTPReq.Timestamp.Add(30 * time.Millisecond),
			},
		}
		test2MySQL := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    "test2-sessions-mysql",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: h.cases[1].HTTPReq.Timestamp.Add(20 * time.Millisecond),
				ResTimestampMock: h.cases[1].HTTPReq.Timestamp.Add(30 * time.Millisecond),
			},
		}
		unrelatedRedis := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.REDIS,
			Name:    "unused-redis-test1",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: h.cases[0].HTTPReq.Timestamp.Add(40 * time.Millisecond),
				ResTimestampMock: h.cases[0].HTTPReq.Timestamp.Add(50 * time.Millisecond),
			},
		}
		h.mocks.filtered = []*models.Mock{oldMySQLInTest1, test2MySQL, unrelatedRedis}
		capDB := &updateCapturingMockDB{prMockDB: h.mocks}
		h.replayer.mockDB = capDB
		h.replayer.instrumentation = &coldStatsPrInstr{
			prInstr: h.instr,
			stats:   models.MockStats{Loaded: 3, Consumed: 1, ColdCacheCounted: true},
		}
		h.replayer.hookImpl = prHooks{
			consumedFor: consumedByWindow(h, map[string][]models.MockState{
				"test-2": {{Name: "test2-sessions-mysql"}},
			}),
		}
		// Late audit INSERT arrives during test-2 and MySQL names test-2's own
		// INSERT INTO sessions as ClosestMock (non-empty wrong closest).
		inViewWrongClosest := models.UnmatchedCall{
			Protocol:      "MySQL",
			ActualSummary: "INSERT INTO audit_log",
			Destination:   "mysql:3306",
			MatchPhase:    models.MatchPhaseBody,
			Kind:          models.MissInTest,
			ClosestMock:   "test2-sessions-mysql",
		}
		h.instr.mockErrorsFor = misses(reads(), reads(inViewWrongClosest), reads())

		if status := h.run(t); status != models.TestSetStatusPassed {
			t.Fatalf("status = %q, want PASSED", status)
		}
		if _, ok := capDB.updatedConsumed["legacy-mysql-in-test1"]; !ok {
			t.Fatalf("UpdateMocks keep set %v dropped legacy-mysql-in-test1", capDB.updatedConsumed)
		}
		if _, leaked := capDB.updatedConsumed["unused-redis-test1"]; leaked {
			t.Fatalf("UpdateMocks keep set %v unexpectedly kept different-protocol unused-redis-test1", capDB.updatedConsumed)
		}
	})
}

func TestOptionalExpectedEntryNotRequiredByDepAssertionOrMismatchReport(t *testing.T) {
	expected := []models.MockEntry{
		{Name: "t9-used", Kind: string(models.HTTP)},
		{Name: "t9-unused-oauth-post", Kind: string(models.HTTP), Optional: true},
		{Name: "t9-ondisk-get", Kind: string(models.HTTP), Optional: true},
	}
	kinds := map[string]models.Kind{
		"t9-used":              models.HTTP,
		"t9-unused-oauth-post": models.HTTP,
		"t9-ondisk-get":        models.HTTP,
	}

	// 1. eligibleExpectedEntries skips Optional entries so unconsumed
	// prune-retained entries never fail mockNoiseStrict / --assert-dependencies.
	eligible := eligibleExpectedEntries(expected, kinds, nil)
	if len(eligible) != 1 || eligible[0].Name != "t9-used" {
		t.Fatalf("eligibleExpectedEntries = %+v, want strictly [t9-used]", eligible)
	}
	expectedNames := []string{eligible[0].Name}
	if !isMockSubset([]string{"t9-used"}, expectedNames) {
		t.Fatalf("isMockSubset failed when optional entries were not consumed")
	}
	if !isMockSubset([]string{"t9-used", "t9-unused-oauth-post"}, expectedNames) {
		t.Fatalf("isMockSubset failed when an optional entry was consumed")
	}

	// 2. buildDepResults emits 0 missing rows and still marks Checked=true for
	// the required dependency t9-used.
	consumedUsedOnly := []models.MockState{{Name: "t9-used", Kind: models.HTTP, Lifetime: models.LifetimePerTest}}
	da := buildDepResults(expected, consumedUsedOnly, true, nil, kinds, nil)
	if !da.Checked || da.Consumed != 1 || len(da.Rows) != 0 || len(da.Missing) != 0 {
		t.Fatalf("buildDepResults(used only) = %+v, want Checked=true Consumed=1 Rows=[] Missing=[]", da)
	}
	consumedWithOpt := append(append([]models.MockState(nil), consumedUsedOnly...),
		models.MockState{Name: "t9-unused-oauth-post", Kind: models.HTTP, Lifetime: models.LifetimePerTest})
	da2 := buildDepResults(expected, consumedWithOpt, true, nil, kinds, nil)
	if !da2.Checked || da2.Consumed != 1 || len(da2.Rows) != 0 || len(da2.Missing) != 0 {
		t.Fatalf("buildDepResults(used+optional) = %+v, want Checked=true Consumed=1 Rows=[] Missing=[]", da2)
	}

	// 3. buildExpectedMockInfos omits Optional entries from the mismatch report.
	infos := buildExpectedMockInfos(expected, kinds, nil)
	if len(infos) != 1 || infos[0].Name != "t9-used" {
		t.Fatalf("buildExpectedMockInfos = %+v, want strictly [t9-used]", infos)
	}

	// 4. Streaming path keeps Optional names in expectedMocks so consuming or
	// skipping an Optional entry both satisfy isMockSubsetWithConfig (actual <= expected).
	st := newStreamingTest(&models.TestCase{Name: "t9"}, map[string][]models.MockEntry{"t9": expected})
	if !isMockSubsetWithConfig(consumedUsedOnly, st.expectedMocks) {
		t.Fatalf("streaming isMockSubsetWithConfig failed when optional entries were not consumed")
	}
	if !isMockSubsetWithConfig(consumedWithOpt, st.expectedMocks) {
		t.Fatalf("streaming isMockSubsetWithConfig failed when an optional entry was consumed")
	}

	// 5. Test whose only mapped entry is Optional has no required entries and
	// zero missing rows when unconsumed.
	onlyOpt := []models.MockEntry{{Name: "t6-audit-insert", Kind: string(models.MySQL), Optional: true}}
	if got := eligibleExpectedEntries(onlyOpt, map[string]models.Kind{"t6-audit-insert": models.MySQL}, nil); len(got) != 0 {
		t.Fatalf("eligibleExpectedEntries(only optional) = %+v, want empty", got)
	}
	daOnlyOpt := buildDepResults(onlyOpt, nil, true, nil, map[string]models.Kind{"t6-audit-insert": models.MySQL}, nil)
	if len(daOnlyOpt.Rows) != 0 || len(daOnlyOpt.Missing) != 0 {
		t.Fatalf("buildDepResults(only optional) = %+v, want no missing rows", daOnlyOpt)
	}
}
