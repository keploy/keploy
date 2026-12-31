package replay

import (
	"maps"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// LearnCleanTracker tracks per-test clean-learning eligibility across a
// RunTestSet execution so any test with a non-background refused/unanswered
// call, unreadable misses, capture loss, or a failing verdict persists zero
// auto-learned marks. Clean pause-learned mocks retain their marks, while dirty
// pause mocks are stripped at the agent and skipped.
type LearnCleanTracker struct {
	startupBgShapes map[string]struct{}
	knownBgShapes   map[string]struct{}
	dirtyMocks      map[string]bool
	cleanMocks      map[string]models.MockState
	// testRefusals stores in-test refusal shape keys per passing test together
	// with the test's own recorded shapes and consumed mocks, allowing
	// end-of-run reconciliation against background shapes discovered before
	// test 1, between tests, or recorded outside tests.
	testRefusals []testRefusalRecord
	// testMetaByName indexes observed tests by name so late pre-response
	// refusals (arriving in a subsequent test's drain with MadeIn=<test>)
	// retroactively dirty the originating test's consumed mocks in Finalize.
	testMetaByName map[string]observedTestMeta
	lateRefusals   []models.UnmatchedCall
}

type observedTestMeta struct {
	ownedShapes   map[string]struct{}
	consumedNames []string
}

type testRefusalRecord struct {
	refusedShapes   []refusalEntry
	ownedShapes     map[string]struct{}
	consumedNames   []string
	consumedStates  []models.MockState
	passedAfterResp bool
}

type refusalEntry struct {
	key    string
	bgHint bool
}

// NewLearnCleanTracker allocates an empty per-set clean-learning tracker.
func NewLearnCleanTracker() *LearnCleanTracker {
	return &LearnCleanTracker{
		startupBgShapes: make(map[string]struct{}),
		knownBgShapes:   make(map[string]struct{}),
		dirtyMocks:      make(map[string]bool),
		cleanMocks:      make(map[string]models.MockState),
		testMetaByName:  make(map[string]observedTestMeta),
	}
}

// NoteLateInTestCalls records late pre-response refusals split into lateInTest
// by setCalls.takeOfSplitAt so Finalize retroactively dirties the originating
// test (c.MadeIn) when a non-background refusal finishes parser dispatch after
// that test's HTTP response was already read.
func (t *LearnCleanTracker) NoteLateInTestCalls(late []models.UnmatchedCall) {
	if t == nil || len(late) == 0 {
		return
	}
	t.lateRefusals = append(t.lateRefusals, late...)
}

// NoteBetweenCalls records background call shapes observed before the set
// started (BeforeSet -> startupBgShapes + knownBgShapes) or explicitly tagged
// as background by parser rules (Background/BackgroundRule -> knownBgShapes
// only). Untagged between-test pause refusals (Between without BeforeSet)
// NEVER populate knownBgShapes so a late or pause refusal cannot excuse a
// subsequent open test.
func (t *LearnCleanTracker) NoteBetweenCalls(calls []models.UnmatchedCall) {
	if t == nil {
		return
	}
	for _, c := range calls {
		if c.Late {
			continue
		}
		if !c.BeforeSet && !c.Background && c.BackgroundRule == "" {
			continue
		}
		if key := models.BackgroundShapeKey(c.Protocol, c.Operation, c.Command, c.ActualSummary); key != "" {
			t.knownBgShapes[key] = struct{}{}
			if c.BeforeSet {
				t.startupBgShapes[key] = struct{}{}
			}
		}
	}
}

// NoteKnownBackgroundShape registers a known background shape (e.g. from
// recorded outside-test mocks or between-test pauses).
func (t *LearnCleanTracker) NoteKnownBackgroundShape(key string) {
	if t == nil || key == "" {
		return
	}
	t.knownBgShapes[key] = struct{}{}
}

// NoteKnownBackgroundFromLookup registers recorded outside-test mocks:
//   - Mocks recorded strictly before firstTestStart (before any test ran) are
//     registered in both startupBgShapes and knownBgShapes.
//   - Session/connection lifetime mocks recorded at or after firstTestStart are
//     registered in knownBgShapes only (subject to ownedShapes guard).
func (t *LearnCleanTracker) NoteKnownBackgroundFromLookup(lookup map[string]mockDisplayInfo, firstTestStart time.Time) {
	if t == nil || len(lookup) == 0 {
		return
	}
	for _, info := range lookup {
		recordedAt := info.recordedAt
		lifetime := info.lifetime
		if info.onDisk != nil {
			if recordedAt.IsZero() {
				recordedAt = info.onDisk.RecordedAt()
			}
			if lifetime == 0 {
				lifetime = info.onDisk.Lifetime()
			}
		}
		recordedBeforeFirst := !recordedAt.IsZero() && !firstTestStart.IsZero() && recordedAt.Before(firstTestStart)
		isOutsideLifetime := lifetime == models.LifetimeSession || lifetime == models.LifetimeConnection
		if !recordedBeforeFirst && !isOutsideLifetime {
			continue
		}
		if key := displayInfoBgShapeKey(info); key != "" {
			t.knownBgShapes[key] = struct{}{}
			if recordedBeforeFirst {
				t.startupBgShapes[key] = struct{}{}
			}
		}
	}
}

// ObserveTest records the outcome and unmatched calls for one finished test.
// ownedShapes is the set of BackgroundShapeKeys owned by this test's own
// per-test recordings. Unkeyed/verb-only refusals (empty BackgroundShapeKey),
// unreadable misses, and capture losses fail closed and dirty the test.
// Refusals are reconciled in Finalize against startupBgShapes (before test 1),
// ownedShapes (checked strictly before between-test/hint excuses), and
// knownBgShapes.
func (t *LearnCleanTracker) ObserveTest(passed bool, unmatched []models.UnmatchedCall, extraMissed int, ownedShapes map[string]struct{}, consumed []models.MockState) {
	t.ObserveTestNamed("", passed, unmatched, extraMissed, ownedShapes, consumed)
}

// ObserveTestNamed is ObserveTest with the test's name recorded so late
// pre-response refusals attributed to testName (c.MadeIn) can retroactively
// dirty its consumed mocks during Finalize.
func (t *LearnCleanTracker) ObserveTestNamed(testName string, passed bool, unmatched []models.UnmatchedCall, extraMissed int, ownedShapes map[string]struct{}, consumed []models.MockState) {
	if t == nil {
		return
	}
	if testName != "" {
		names := make([]string, 0, len(consumed))
		for _, m := range consumed {
			if m.Name != "" {
				names = append(names, m.Name)
			}
		}
		if t.testMetaByName == nil {
			t.testMetaByName = make(map[string]observedTestMeta)
		}
		prev := t.testMetaByName[testName]
		mergedOwned := prev.ownedShapes
		if len(ownedShapes) > 0 {
			if mergedOwned == nil {
				mergedOwned = make(map[string]struct{}, len(ownedShapes))
			}
			for k := range ownedShapes {
				mergedOwned[k] = struct{}{}
			}
		}
		t.testMetaByName[testName] = observedTestMeta{
			ownedShapes:   mergedOwned,
			consumedNames: append(prev.consumedNames, names...),
		}
	}
	t.NoteBetweenCalls(unmatched)

	if !passed || extraMissed > 0 {
		for _, m := range consumed {
			if m.Name != "" {
				t.dirtyMocks[m.Name] = true
				delete(t.cleanMocks, m.Name)
			}
		}
		return
	}

	var deferredRefusals []refusalEntry
	var unkeyedRefusal bool
	for _, c := range unmatched {
		// Outside-test calls (before test 1 or between tests) are not in-test
		// refusals of this open test.
		if c.Between || c.BeforeSet {
			continue
		}
		key := models.BackgroundShapeKey(c.Protocol, c.Operation, c.Command, c.ActualSummary)
		if key == "" {
			if c.Background || c.BackgroundRule != "" {
				continue
			}
			// Verb-only or unkeyed non-background refusal: fail closed.
			unkeyedRefusal = true
			continue
		}
		deferredRefusals = append(deferredRefusals, refusalEntry{
			key:    key,
			bgHint: c.Background || c.BackgroundRule != "",
		})
	}

	if unkeyedRefusal {
		for _, m := range consumed {
			if m.Name != "" {
				t.dirtyMocks[m.Name] = true
				delete(t.cleanMocks, m.Name)
			}
		}
		return
	}

	if len(deferredRefusals) > 0 {
		names := make([]string, 0, len(consumed))
		states := make([]models.MockState, 0, len(consumed))
		for _, m := range consumed {
			if m.Name != "" {
				names = append(names, m.Name)
				states = append(states, m)
			}
		}
		t.testRefusals = append(t.testRefusals, testRefusalRecord{
			refusedShapes:   deferredRefusals,
			ownedShapes:     ownedShapes,
			consumedNames:   names,
			consumedStates:  states,
			passedAfterResp: passed,
		})
		return
	}

	// Clean passing test: 0 non-background refusals, passed after response noise.
	for _, m := range consumed {
		if m.Name == "" || t.dirtyMocks[m.Name] {
			continue
		}
		t.cleanMocks[m.Name] = m
	}
}

// Finalize reconciles any deferred test refusal records against startup
// background shapes (observed/recorded before test 1), ownedShapes, and
// between-test/session background shapes.
func (t *LearnCleanTracker) Finalize() {
	if t == nil || (len(t.testRefusals) == 0 && len(t.lateRefusals) == 0) {
		return
	}
	for _, c := range t.lateRefusals {
		if c.Answer != "" || c.Between || c.BeforeSet {
			continue
		}
		owner := c.TrailsOf
		if owner == "" {
			owner = c.MadeIn
		}
		if owner == "" {
			owner = c.Marked.Test
		}
		meta, ok := t.testMetaByName[owner]
		if !ok || len(meta.consumedNames) == 0 {
			continue
		}
		key := models.BackgroundShapeKey(c.Protocol, c.Operation, c.Command, c.ActualSummary)
		if key == "" && (c.Background || c.BackgroundRule != "") {
			continue
		}
		dirty := key == ""
		if !dirty {
			_, owned := meta.ownedShapes[key]
			if owned && models.IsMutatingHTTPBackgroundShape(key) {
				dirty = true
			} else if _, startupBg := t.startupBgShapes[key]; startupBg {
				continue
			} else if owned {
				dirty = true
			} else if !c.Background && c.BackgroundRule == "" {
				if _, knownBg := t.knownBgShapes[key]; !knownBg {
					dirty = true
				}
			}
		}
		if dirty {
			for _, name := range meta.consumedNames {
				t.dirtyMocks[name] = true
				delete(t.cleanMocks, name)
			}
		}
	}
	t.lateRefusals = nil
	for _, rec := range t.testRefusals {
		dirty := !rec.passedAfterResp
		if !dirty {
			for _, ref := range rec.refusedShapes {
				_, owned := rec.ownedShapes[ref.key]
				if owned && models.IsMutatingHTTPBackgroundShape(ref.key) {
					dirty = true
					break
				}
				if _, startupBg := t.startupBgShapes[ref.key]; startupBg {
					continue
				}
				if owned {
					dirty = true
					break
				}
				if ref.bgHint {
					continue
				}
				if _, knownBg := t.knownBgShapes[ref.key]; !knownBg {
					dirty = true
					break
				}
			}
		}
		if dirty {
			for _, name := range rec.consumedNames {
				t.dirtyMocks[name] = true
				delete(t.cleanMocks, name)
			}
			continue
		}
		for _, m := range rec.consumedStates {
			if m.Name == "" || t.dirtyMocks[m.Name] {
				continue
			}
			t.cleanMocks[m.Name] = m
		}
	}
	t.testRefusals = nil
}

// StripDirtyLearnedNoise returns a copy of states retaining every mock name
// (so mock pruning keeps needed mocks) while stripping auto-learned noise from
// any mock whose consuming test was dirty (preserving pre-existing manual
// ReqBodyNoise) and marking clean observations.
func (t *LearnCleanTracker) StripDirtyLearnedNoise(states map[string]models.MockState) map[string]models.MockState {
	if t == nil || len(states) == 0 {
		return states
	}
	t.Finalize()
	out := make(map[string]models.MockState, len(states))
	for name, st := range states {
		if t.dirtyMocks[name] {
			models.ClearAutoLearnedNoise(&st)
			out[name] = st
			continue
		}
		if cleanSt, ok := t.cleanMocks[name]; ok {
			out[name] = mergeCleanState(st, cleanSt)
			continue
		}
		out[name] = st
	}
	return out
}

// FilterCleanForPersist returns the subset of consumed mock states eligible
// for prune-free PersistMockNoise write-back:
//   - Any mock consumed in a dirty or failed test has its auto-learned noise
//     stripped (and is omitted if no pre-existing manual ReqBodyNoise remains).
//   - Mocks consumed in clean passing tests and clean pauses retain their marks.
func (t *LearnCleanTracker) FilterCleanForPersist(allConsumed map[string]models.MockState) map[string]models.MockState {
	if t == nil || len(allConsumed) == 0 {
		return allConsumed
	}
	t.Finalize()
	out := make(map[string]models.MockState, len(allConsumed))
	for name, st := range allConsumed {
		if t.dirtyMocks[name] {
			models.ClearAutoLearnedNoise(&st)
			if len(st.ReqBodyNoise) > 0 {
				out[name] = st
			}
			continue
		}
		if cleanSt, ok := t.cleanMocks[name]; ok {
			out[name] = mergeCleanState(st, cleanSt)
			continue
		}
		out[name] = st
	}
	return out
}

func mergeCleanState(base, clean models.MockState) models.MockState {
	out := base
	if len(clean.ReqBodyNoise) > 0 && len(out.ReqBodyNoise) == 0 {
		out.ReqBodyNoise = maps.Clone(clean.ReqBodyNoise)
	}
	if clean.AutoLearnedNoise != "" {
		out.AutoLearnedNoise = models.MergeAutoLearnedNoiseStamp(out.AutoLearnedNoise, clean.AutoLearnedNoise)
	}
	return out
}

func displayInfoSummary(info mockDisplayInfo) string {
	if info.summary != "" {
		return info.summary
	}
	if info.onDisk != nil {
		return info.onDisk.Summary()
	}
	return ""
}

func displayInfoBgShapeKey(info mockDisplayInfo) string {
	if info.bgShapeKey != "" {
		return info.bgShapeKey
	}
	if info.onDisk != nil {
		if key := info.onDisk.BackgroundShapeKey(); key != "" {
			return key
		}
	}
	return models.BackgroundShapeKey(info.protocol, "", "", displayInfoSummary(info))
}

func ownedBackgroundShapes(names []string, lookup map[string]mockDisplayInfo) map[string]struct{} {
	if len(names) == 0 || len(lookup) == 0 {
		return nil
	}
	var out map[string]struct{}
	for _, name := range names {
		info, ok := lookup[name]
		if !ok {
			continue
		}
		if len(info.ownedBgShapeKeys) > 0 {
			if out == nil {
				out = make(map[string]struct{}, len(names))
			}
			for _, key := range info.ownedBgShapeKeys {
				if key != "" {
					out[key] = struct{}{}
				}
			}
			continue
		}
		if key := displayInfoBgShapeKey(info); key != "" {
			if out == nil {
				out = make(map[string]struct{}, len(names))
			}
			out[key] = struct{}{}
		}
	}
	return out
}

func ownedBackgroundShapesEntries(entries []models.MockEntry, reusable map[string]bool, lookup map[string]mockDisplayInfo) map[string]struct{} {
	if len(entries) == 0 || len(lookup) == 0 {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.Name == "" || e.Optional || reusable[e.Name] {
			continue
		}
		names = append(names, e.Name)
	}
	return ownedBackgroundShapes(names, lookup)
}
