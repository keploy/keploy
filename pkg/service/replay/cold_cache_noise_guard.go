package replay

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// runPreHookColdCacheNoiseGuard probes the agent's cold-cache stats before
// BeforeTestResult runs and enforces fail-closed unknown handling when stats
// or consumed recordings could not be read:
//   - Failed stats probe or agent ColdCacheError: emit one Warn for the set and
//     attach AnswerColdCacheOtherTest to failed/obsolete tests so downstream
//     noise learners skip learning for them without turning green tests red.
//   - Cross-test cold-cache hits with anyConsumedFetchErr: do not report an
//     unused own recording as fact; apply the same unknown-guard handling.
//   - Otherwise evaluate cross-test hits via applyColdCacheNoiseGuard and print
//     blocked-learning notices for non-passing tests.
func (r *Replayer) runPreHookColdCacheNoiseGuard(
	ctx context.Context,
	testRunID string,
	testSetID string,
	anyConsumedFetchErr bool,
	testCaseResults []models.TestResult,
	consumers map[string][]string,
	totalConsumed map[string]models.MockState,
	mockLookup map[string]mockDisplayInfo,
	expectedTestMockMappings map[string][]models.MockEntry,
	recordedWindowExpected map[string][]models.MockEntry,
	testSetStatus *models.TestSetStatus,
) bool {
	if r == nil || !r.instrument || r.noAgent || r.instrumentation == nil || !r.exactMatchingForSet() {
		return false
	}
	preHookStats, preHookErr := r.probeMockStats(ctx)
	if preHookErr != nil {
		return r.blockColdCacheNoiseGuardUnknown(
			ctx, testRunID, testSetID,
			"could not read agent mock stats before noise learning",
			preHookErr, testCaseResults, testSetStatus,
		)
	}
	if preHookStats.ColdCacheError != "" {
		return r.blockColdCacheNoiseGuardUnknown(
			ctx, testRunID, testSetID,
			"agent could not read cold-cache stats before noise learning: "+preHookStats.ColdCacheError,
			nil, testCaseResults, testSetStatus,
		)
	}
	if len(preHookStats.ColdCacheCrossTest) == 0 {
		return false
	}
	if anyConsumedFetchErr {
		return r.blockColdCacheNoiseGuardUnknown(
			ctx, testRunID, testSetID,
			"could not verify consumed recordings after cross-test cold-cache hits",
			nil, testCaseResults, testSetStatus,
		)
	}
	changed := r.applyColdCacheNoiseGuard(
		ctx, testRunID, testSetID, preHookStats,
		testCaseResults, consumers, totalConsumed,
		mockLookup, expectedTestMockMappings, recordedWindowExpected,
		testSetStatus,
	)
	if changed {
		for _, tr := range testCaseResults {
			if tr.Status == models.TestStatusPassed {
				continue
			}
			for _, line := range models.ColdCacheNoiseBlockedLines(tr.TestCaseID, tr.Answers) {
				_, _ = fmt.Fprintln(r.out(), line)
			}
		}
	}
	return changed
}

// blockColdCacheNoiseGuardUnknown logs one Warn for the test set and blocks
// automatic noise learning for failed/obsolete tests in the set without
// fabricating an unused-own-recording finding or turning green tests red.
func (r *Replayer) blockColdCacheNoiseGuardUnknown(
	ctx context.Context,
	testRunID string,
	testSetID string,
	reason string,
	cause error,
	testCaseResults []models.TestResult,
	testSetStatus *models.TestSetStatus,
) bool {
	if r != nil && r.logger != nil {
		fields := []zap.Field{
			zap.String("test-set", testSetID),
			zap.String("reason", reason),
		}
		if cause != nil {
			fields = append(fields, zap.Error(cause))
		}
		r.logger.Warn("cold-cache noise guard incomplete; skipping automatic noise learning for failed tests in this set", fields...)
	}
	if len(testCaseResults) == 0 {
		return false
	}
	lastIdxByTest := make(map[string]int, len(testCaseResults))
	for i := range testCaseResults {
		lastIdxByTest[testCaseResults[i].TestCaseID] = i
	}
	changed := false
	promotedObsolete := false
	for i := range testCaseResults {
		tr := &testCaseResults[i]
		if lastIdxByTest[tr.TestCaseID] != i || tr.Status == models.TestStatusPassed {
			continue
		}
		if tr.Status == models.TestStatusObsolete {
			tr.Status = models.TestStatusFailed
			tr.FailureInfo.MappingStale = ""
			promotedObsolete = true
			if testSetStatus != nil && isVerdictOverwritableSetStatus(*testSetStatus) {
				*testSetStatus = models.TestSetStatusFailed
			}
		}
		if len(models.ColdCacheNoiseBlocked(*tr)) == 0 {
			tr.Answers = append(tr.Answers, models.UnmatchedCall{
				Diff:      reason,
				Answer:    models.AnswerColdCacheOtherTest,
				NextSteps: "re-run once agent mock stats and consumed recordings can be read cleanly before learning noise",
			})
			changed = true
		}
	}
	if (changed || promotedObsolete) && r != nil && r.reportDB != nil {
		r.reportDB.ClearTestCaseResults(ctx, testRunID, testSetID)
		for i := range testCaseResults {
			if insErr := r.insertTestCaseResult(ctx, testRunID, testSetID, &testCaseResults[i]); insErr != nil {
				utils.LogError(r.logger, insErr, "failed to sync test result after cold-cache guard unknown fallback")
			}
		}
	}
	return changed || promotedObsolete
}

// applyColdCacheNoiseGuard checks whether any test had a call answered from
// another test's recording via the cold-cache read pool while an own recording
// of the same kind and call shape stayed unused. For each affected test it
// attaches an AnswerColdCacheOtherTest entry naming both the asked and
// recorded values (so downstream noise learners skip noise learning for that
// test) and promotes OBSOLETE back to FAILED so the test stays red.
func (r *Replayer) applyColdCacheNoiseGuard(
	ctx context.Context,
	testRunID string,
	testSetID string,
	coldStats models.MockStats,
	testCaseResults []models.TestResult,
	consumers map[string][]string,
	totalConsumed map[string]models.MockState,
	mockLookup map[string]mockDisplayInfo,
	expectedTestMockMappings map[string][]models.MockEntry,
	recordedWindowExpected map[string][]models.MockEntry,
	testSetStatus *models.TestSetStatus,
) bool {
	if len(coldStats.ColdCacheCrossTest) == 0 || len(testCaseResults) == 0 {
		return false
	}

	// Collect tests that had cross-test hits.
	hitTests := make(map[string]bool)
	for _, hit := range coldStats.ColdCacheCrossTest {
		if hit.ServingTest == "" || hit.OwnerTest == "" || hit.OwnerTest == "<between-tests>" || hit.OwnerTest == hit.ServingTest {
			continue
		}
		hitTests[hit.ServingTest] = true
	}
	if len(hitTests) == 0 {
		return false
	}

	// Track which tests actually ran in this replay and which tests share each
	// overlap group, plus which tests were served each mock cold. An overlap
	// entry (Group != "") is excluded only when a sibling in its group did not
	// run (subset replay) or was served that recording cold (consuming siblings
	// are already excluded below via consumers/totalConsumed). Parallel sets
	// where all group siblings ran and nobody used the recording remain guarded.
	testRan := make(map[string]bool, len(testCaseResults))
	for _, tr := range testCaseResults {
		if tr.TestCaseID != "" {
			testRan[tr.TestCaseID] = true
		}
	}
	groupMembers := make(map[string]map[string]bool)
	groupHasUnkept := make(map[string]bool)
	recordGroupMember := func(group, tcID string) {
		if group == "" || tcID == "" {
			return
		}
		m := groupMembers[group]
		if m == nil {
			m = make(map[string]bool)
			groupMembers[group] = m
		}
		m[tcID] = true
	}
	if r.exact != nil && r.exact.share != nil && r.exact.share.conc != nil {
		for gid, g := range r.exact.share.conc.groups {
			if g.Unkept > 0 {
				groupHasUnkept[gid] = true
			}
			for _, t := range g.Tests {
				recordGroupMember(gid, t)
			}
		}
	}
	for tcID, entries := range expectedTestMockMappings {
		for _, entry := range entries {
			recordGroupMember(entry.Group, tcID)
		}
	}
	for tcID, entries := range recordedWindowExpected {
		for _, entry := range entries {
			recordGroupMember(entry.Group, tcID)
		}
	}
	coldServedToTest := make(map[string]map[string]bool, len(coldStats.ColdCacheCrossTest))
	for _, hit := range coldStats.ColdCacheCrossTest {
		if hit.MockName == "" || hit.ServingTest == "" {
			continue
		}
		m := coldServedToTest[hit.MockName]
		if m == nil {
			m = make(map[string]bool)
			coldServedToTest[hit.MockName] = m
		}
		m[hit.ServingTest] = true
	}
	isExcusedOverlapEntry := func(tcID string, entry models.MockEntry) bool {
		if entry.Group == "" {
			return false
		}
		if groupHasUnkept[entry.Group] {
			return true
		}
		for member := range groupMembers[entry.Group] {
			if member == tcID {
				continue
			}
			if !testRan[member] || coldServedToTest[entry.Name][member] {
				return true
			}
		}
		return false
	}
	excusedOverlapForTest := make(map[string]map[string]bool)
	markExcusedOverlap := func(tcID, name string) {
		if tcID == "" || name == "" {
			return
		}
		m := excusedOverlapForTest[tcID]
		if m == nil {
			m = make(map[string]bool)
			excusedOverlapForTest[tcID] = m
		}
		m[name] = true
	}
	for tcID := range hitTests {
		if r.exact != nil && r.exact.share != nil && r.exact.share.conc != nil {
			for _, name := range r.exact.owned[tcID] {
				if ge, ok := r.exact.share.conc.entries[name]; ok && isExcusedOverlapEntry(tcID, ge.entry) {
					markExcusedOverlap(tcID, name)
				}
			}
		}
		for _, entry := range expectedTestMockMappings[tcID] {
			if isExcusedOverlapEntry(tcID, entry) {
				markExcusedOverlap(tcID, entry.Name)
			}
		}
		for _, entry := range recordedWindowExpected[tcID] {
			if isExcusedOverlapEntry(tcID, entry) {
				markExcusedOverlap(tcID, entry.Name)
			}
		}
	}

	ownedByTest := make(map[string][]string, len(hitTests))
	for tcID := range hitTests {
		var owned []string
		seen := make(map[string]bool)
		add := func(name string) {
			if name == "" || seen[name] || excusedOverlapForTest[tcID][name] {
				return
			}
			seen[name] = true
			owned = append(owned, name)
		}
		if r.exact != nil {
			for _, name := range r.exact.owned[tcID] {
				add(name)
			}
		}
		for _, entry := range expectedTestMockMappings[tcID] {
			add(entry.Name)
		}
		for _, entry := range recordedWindowExpected[tcID] {
			add(entry.Name)
		}
		if len(owned) > 0 {
			ownedByTest[tcID] = owned
		}
	}

	// Build per-test consumed sets from consumers (mockName -> []testCaseID)
	// plus totalConsumed BEFORE selecting which mocks need payload reads so
	// only hit recordings and UNUSED own recordings are retained during the
	// streaming walk.
	consumedByTest := make(map[string]map[string]struct{}, len(hitTests))
	markConsumed := func(tcID, mockName string) {
		if !hitTests[tcID] || mockName == "" {
			return
		}
		s := consumedByTest[tcID]
		if s == nil {
			s = make(map[string]struct{})
			consumedByTest[tcID] = s
		}
		s[mockName] = struct{}{}
	}
	for mockName, tcIDs := range consumers {
		for _, tcID := range tcIDs {
			markConsumed(tcID, mockName)
		}
	}
	// If another overlapping test already consumed an owned mock of tcID, or
	// totalConsumed recorded it via a late/gap drain, do not treat it as
	// "stayed unused".
	for tcID, owned := range ownedByTest {
		for _, name := range owned {
			if len(consumers[name]) > 0 {
				markConsumed(tcID, name)
				continue
			}
			if _, ok := totalConsumed[name]; ok {
				markConsumed(tcID, name)
			}
		}
	}

	neededMocks := make(map[string]bool)
	for tcID, owned := range ownedByTest {
		consumed := consumedByTest[tcID]
		for _, name := range owned {
			if _, ok := consumed[name]; !ok {
				neededMocks[name] = true
			}
		}
	}
	// No hit test has any unused own recording: nothing can trigger the guard,
	// so skip reading mocks from disk altogether.
	if len(neededMocks) == 0 {
		return false
	}
	for _, hit := range coldStats.ColdCacheCrossTest {
		if hit.ServingTest == "" || hit.OwnerTest == "" || hit.OwnerTest == "<between-tests>" || hit.OwnerTest == hit.ServingTest {
			continue
		}
		if hit.MockName != "" {
			neededMocks[hit.MockName] = true
		}
	}

	// Stream the set's mock file one mock at a time (WalkTestSetMocks) and keep
	// ONLY the hit recordings and UNUSED own recordings in memory so large
	// recordings never load their full payload set into heap.
	decodedByName := r.loadMocksByNamesForGuard(ctx, testSetID, neededMocks)

	findings := models.EvaluateColdCacheNoiseGuard(models.ColdCacheNoiseGuardInput{
		MockStats:       coldStats,
		TestCaseResults: testCaseResults,
		TestOwnedMocks:  ownedByTest,
		ConsumedByTest:  consumedByTest,
		ClockEqual:      dynamicval.MatchColdCacheClockValue,
		ResolveMock: func(name string) (models.ColdCacheMockInfo, bool) {
			info, hasLookup := mockLookup[name]
			m := decodedByName[name]
			if !hasLookup && m == nil {
				return models.ColdCacheMockInfo{}, false
			}
			var kind models.Kind
			if m != nil {
				kind = m.Kind
			} else if info.protocol != "" {
				kind = models.Kind(info.protocol)
			}
			callKey := ""
			if hasLookup {
				callKey = info.callKeyOf()
			}
			if callKey == "" && m != nil {
				callKey = models.MockCallKey(m)
			}
			summary := ""
			if hasLookup {
				summary = info.summaryOf()
			}
			return models.ColdCacheMockInfo{
				Kind:    kind,
				CallKey: callKey,
				Summary: summary,
				Mock:    m,
			}, true
		},
	})
	if len(findings) == 0 {
		return false
	}

	// When retries produced multiple rows for the same TestCaseID, apply the
	// guard only to the last row so earlier retry rows are not mutated.
	lastIdxByTest := make(map[string]int, len(testCaseResults))
	for i := range testCaseResults {
		lastIdxByTest[testCaseResults[i].TestCaseID] = i
	}

	changed := false
	promotedObsolete := false
	for i := range testCaseResults {
		tr := &testCaseResults[i]
		if lastIdxByTest[tr.TestCaseID] != i {
			continue
		}
		tcFindings := findings[tr.TestCaseID]
		if len(tcFindings) == 0 {
			continue
		}
		for _, f := range tcFindings {
			tr.Answers = append(tr.Answers, models.UnmatchedCall{
				Protocol:      string(f.Kind),
				ActualSummary: f.CallShape,
				ClosestMock:   f.UnusedOwnMock,
				Diff:          f.Reason,
				Answer:        models.AnswerColdCacheOtherTest,
				NextSteps:     "mark the differing request field as noise if this change is expected, or fix the request value so it matches the test's own recording",
			})
			changed = true
		}
		if tr.Status == models.TestStatusObsolete {
			tr.Status = models.TestStatusFailed
			tr.FailureInfo.MappingStale = ""
			promotedObsolete = true
			if testSetStatus != nil && isVerdictOverwritableSetStatus(*testSetStatus) {
				*testSetStatus = models.TestSetStatusFailed
			}
		}
		if r.logger != nil && tr.Status != models.TestStatusPassed {
			r.logger.Warn("test answered from another test's recording while own recording of the same kind and call shape stayed unused; skipping noise learning",
				zap.String("test-set", testSetID),
				zap.String("test-case", tr.TestCaseID),
				zap.String("reason", tcFindings[0].Reason),
				zap.String("asked-mock", tcFindings[0].AskedMock),
				zap.String("asked-owner", tcFindings[0].AskedOwner),
				zap.String("unused-own-mock", tcFindings[0].UnusedOwnMock))
		}
	}

	if (changed || promotedObsolete) && r.reportDB != nil {
		r.reportDB.ClearTestCaseResults(ctx, testRunID, testSetID)
		for i := range testCaseResults {
			if insErr := r.insertTestCaseResult(ctx, testRunID, testSetID, &testCaseResults[i]); insErr != nil {
				utils.LogError(r.logger, insErr, "failed to sync test result after cold-cache cross-test guard")
			}
		}
	}
	return changed
}

func (r *Replayer) loadMocksByNamesForGuard(ctx context.Context, testSetID string, names map[string]bool) map[string]*models.Mock {
	if r == nil || r.mockDB == nil || len(names) == 0 {
		return nil
	}
	needed := make(map[string]bool, len(names))
	for name := range names {
		if strings.TrimSpace(name) != "" {
			needed[name] = true
		}
	}
	if len(needed) == 0 {
		return nil
	}
	out := make(map[string]*models.Mock, len(needed))
	if walker, ok := r.mockDB.(pkg.TestSetMockWalker); ok {
		if err := walker.WalkTestSetMocks(ctx, testSetID, func(m *models.Mock, _, _ bool) {
			if m == nil || !needed[m.Name] {
				return
			}
			if _, exists := out[m.Name]; !exists {
				out[m.Name] = m
			}
		}); err != nil && r.logger != nil {
			r.logger.Warn("cold-cache noise guard mock walk failed",
				zap.String("test-set", testSetID),
				zap.Error(err))
		}
		// Never fall back to full-file reads on a store that supports
		// WalkTestSetMocks: the walk already visited every mock in the set
		// one at a time without moving the prune read mark.
		return out
	}
	if reader, ok := r.mockDB.(pkg.TestSetMocksReader); ok {
		if set, err := reader.GetTestSetMocks(ctx, testSetID, models.BaseTime, time.Now(), nil, needed); err == nil {
			for _, m := range set.Filtered {
				if m != nil && needed[m.Name] {
					out[m.Name] = m
				}
			}
			for _, m := range set.Unfiltered {
				if m != nil && needed[m.Name] {
					if _, exists := out[m.Name]; !exists {
						out[m.Name] = m
					}
				}
			}
			if len(out) >= len(needed) {
				return out
			}
		}
	}
	if filtered, err := r.mockDB.GetFilteredMocks(ctx, testSetID, models.BaseTime, time.Now(), nil, needed); err == nil {
		for _, m := range filtered {
			if m != nil && needed[m.Name] {
				if _, exists := out[m.Name]; !exists {
					out[m.Name] = m
				}
			}
		}
	}
	if len(out) < len(needed) {
		if unfiltered, err := r.mockDB.GetUnFilteredMocks(ctx, testSetID, models.BaseTime, time.Now(), nil, needed); err == nil {
			for _, m := range unfiltered {
				if m != nil && needed[m.Name] {
					if _, exists := out[m.Name]; !exists {
						out[m.Name] = m
					}
				}
			}
		}
	}
	return out
}

// isVerdictOverwritableSetStatus reports whether a test set status is a
// normal pass/running/obsolete verdict that promoting an obsolete test to
// FAILED may turn into FAILED, rather than a terminal non-verdict status
// (APP_HALTED, USER_ABORT, INTERNAL_ERR, APP_FAULT, SCRIPT_FAULT, etc.).
func isVerdictOverwritableSetStatus(st models.TestSetStatus) bool {
	switch st {
	case "", models.TestSetStatusRunning, models.TestSetStatusPassed, models.TestSetStatus("OBSOLETE"):
		return true
	default:
		return false
	}
}
