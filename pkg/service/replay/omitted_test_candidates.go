package replay

import (
	"slices"
	"sort"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// planOmittedTestCandidates attaches unmapped in-window data-plane recordings
// for test cases omitted from a keploy-record mappings.yaml.
//
// Older recordings made with --static-dedup (e.g. v3.13.23) could complete the
// first incoming request before switching per-test mock buffering on, storing
// that request's outgoing calls unmapped in mocks.yaml and omitting the test
// from mappings.yaml while later tests were mapped normally. Two-pass curation
// also omits tests that failed pass 1 from mappings.yaml.
//   - When the agent advertises ExactConcurrentHeader, those mocks are offered
//     as ExactServing.Concurrent candidates (never Owned and never removed from
//     exactPlan.pool).
//   - When a wrapper instrumentation does not expose concurrentServer (for
//     example k8s-proxy wrapping an agent client), strictly omitted tests
//     absent from mappings.yaml receive their in-window unowned recordings via
//     ExactServing.Owned while keeping the recordings in exactPlan.pool so
//     zero-call omitted tests and between-test calls stay green. Overlapping
//     omitted tests divide recordings by fewest assigned so far, then earliest
//     window end, skipping unselected tests when SelectedTests is set.
//   - When the instrumentation implements concurrentServer and reports false,
//     no candidate or owned entry is added.
//   - Tests explicitly listed in mappings.yaml (including empty entries on the
//     wrapper path) and sets without omitted tests are unchanged.
func (r *Replayer) planOmittedTestCandidates(
	testSetID string,
	testCases []*models.TestCase,
	expected map[string][]models.MockEntry,
	excluded map[string]bool,
	fromWindows bool,
	recordedWith []string,
	stored ...[]*models.Mock,
) {
	if r.exact == nil || slices.Contains(recordedWith, models.RecordedWithS12Routing) {
		return
	}
	cs, knowsConcurrent := r.instrumentation.(concurrentServer)
	servesConcurrent := knowsConcurrent && cs.ServesConcurrent()
	if servesConcurrent {
		r.planLegacyUntaggedOrphanCandidates(testSetID, testCases, excluded, stored...)
	} else if knowsConcurrent {
		// The instrumentation explicitly reports ExactConcurrentHeader and the
		// agent did not advertise concurrent-candidate support: stay silent and
		// never send ExactServing.Concurrent.
		return
	}
	if fromWindows || len(expected) == 0 {
		return
	}

	var selectedSet map[string]bool
	if !servesConcurrent && r.config != nil {
		if sel := r.config.Test.SelectedTests[testSetID]; len(sel) > 0 {
			selectedSet = make(map[string]bool, len(sel))
			for _, n := range sel {
				selectedSet[n] = true
			}
		}
	}

	inSet := make(map[string]bool, len(testCases))
	omitted := make([]models.TestWindow, 0)
	for _, tc := range testCases {
		if tc == nil || tc.Name == "" {
			continue
		}
		inSet[tc.Name] = true
		if servesConcurrent {
			if entries, present := expected[tc.Name]; present && len(entries) > 0 {
				continue
			}
		} else {
			// Without ExactServing.Concurrent (e.g. a wrapper instrumentation
			// that does not forward ServesConcurrent), fall back to owned-window
			// serving strictly for selected tests absent from mappings.yaml,
			// leaving explicit empty entries untouched.
			if _, present := expected[tc.Name]; present {
				continue
			}
			if len(selectedSet) > 0 && !selectedSet[tc.Name] {
				continue
			}
		}
		w := models.RecordedWindow(tc)
		if w.Start.IsZero() || w.End.IsZero() || w.End.Before(w.Start) {
			continue
		}
		omitted = append(omitted, w)
	}
	if len(omitted) == 0 {
		return
	}

	// Candidate pool for omitted tests: unowned pool recordings plus
	// orphan-owner recordings listed in mappings.yaml only under test names
	// absent from testCases (e.g. a renamed test whose test file name changed
	// without updating mappings.yaml, or a deleted test whose mapping held an
	// overlapping omitted test's call). Recordings owned by any surviving test
	// in testCases are never included.
	candSet := make(map[string]bool, len(r.exact.pool))
	for _, n := range r.exact.pool {
		candSet[n] = true
	}
	activeOwned := make(map[string]bool)
	for tcID, names := range r.exact.owned {
		if !inSet[tcID] {
			continue
		}
		for _, n := range names {
			if n != "" {
				activeOwned[n] = true
			}
		}
	}
	for tcID, names := range r.exact.owned {
		if inSet[tcID] {
			continue
		}
		for _, n := range names {
			if n != "" && !activeOwned[n] {
				candSet[n] = true
			}
		}
	}
	if len(candSet) == 0 {
		return
	}

	type timedMock struct {
		name string
		at   time.Time
	}
	seen := make(map[string]bool, len(candSet))
	cands := make([]timedMock, 0)
	for _, list := range stored {
		for _, mk := range list {
			if mk == nil || mk.Name == "" || !candSet[mk.Name] || seen[mk.Name] {
				continue
			}
			seen[mk.Name] = true
			if excluded[mk.Name] {
				continue
			}
			wm := models.NewWindowedMock(mk)
			if !wm.TestMock || wm.Idle {
				continue
			}
			at := wm.Place
			if at.IsZero() {
				at = wm.At
			}
			if at.IsZero() {
				continue
			}
			cands = append(cands, timedMock{name: mk.Name, at: at})
		}
	}
	if len(cands) == 0 {
		return
	}

	// Sweep in time order: O((W + M) log(W + M)) with zero quadratic blowup.
	sort.Slice(omitted, func(i, j int) bool {
		if !omitted[i].Start.Equal(omitted[j].Start) {
			return omitted[i].Start.Before(omitted[j].Start)
		}
		if !omitted[i].End.Equal(omitted[j].End) {
			return omitted[i].End.Before(omitted[j].End)
		}
		return omitted[i].TestCase < omitted[j].TestCase
	})
	sort.SliceStable(cands, func(i, j int) bool {
		if !cands[i].at.Equal(cands[j].at) {
			return cands[i].at.Before(cands[j].at)
		}
		if c := models.CompareRecordedNumbers(cands[i].name, cands[j].name); c != 0 {
			return c < 0
		}
		return cands[i].name < cands[j].name
	})

	assigned := make(map[string][]string)
	active := make([]models.TestWindow, 0)
	nextWin := 0
	totalLinks := 0
	for _, cm := range cands {
		for nextWin < len(omitted) && !omitted[nextWin].Start.After(cm.at) {
			active = append(active, omitted[nextWin])
			nextWin++
		}
		if len(active) == 0 {
			continue
		}
		kept := active[:0]
		for _, w := range active {
			if w.End.Before(cm.at) {
				continue
			}
			kept = append(kept, w)
			if servesConcurrent {
				assigned[w.TestCase] = append(assigned[w.TestCase], cm.name)
				totalLinks++
			}
		}
		active = kept
		if !servesConcurrent && len(active) > 0 {
			// Divide overlapping omitted-test recordings across active windows
			// by fewest assigned so far, then earliest window end, earliest
			// start, and test name so concurrent omitted tests each receive
			// their own write without double-owning one recording.
			best := active[0]
			bestCount := len(assigned[best.TestCase])
			for _, w := range active[1:] {
				c := len(assigned[w.TestCase])
				if c < bestCount ||
					(c == bestCount && (w.End.Before(best.End) ||
						(w.End.Equal(best.End) && (w.Start.Before(best.Start) ||
							(w.Start.Equal(best.Start) && w.TestCase < best.TestCase))))) {
					best = w
					bestCount = c
				}
			}
			assigned[best.TestCase] = append(assigned[best.TestCase], cm.name)
			totalLinks++
		}
	}
	if len(assigned) == 0 {
		return
	}

	if servesConcurrent {
		r.exact.omittedCands = assigned
		r.exact.ownsTestMocks = true
		if r.logger != nil {
			r.logger.Info("serving unmapped in-window recordings as non-required candidates for test cases omitted from mappings.yaml",
				zap.String("testSetID", testSetID),
				zap.Int("omittedTestsWithCandidates", len(assigned)),
				zap.Int("candidateLinks", totalLinks))
		}
		return
	}

	// Wrapper instrumentations (such as k8s-proxy) that do not implement
	// concurrentServer cannot report ExactConcurrentHeader. Serve each omitted
	// test its unowned in-window recordings via ExactServing.Owned while
	// leaving them in exactPlan.pool so zero-call omitted tests and between-test
	// calls keep working, without sending ex.Concurrent or mutating
	// expectedTestMockMappings.
	if r.exact.owned == nil {
		r.exact.owned = make(map[string][]string, len(assigned))
	}
	if r.exact.ownedSet == nil {
		r.exact.ownedSet = make(map[string]map[string]bool, len(assigned))
	}
	for tcID, names := range assigned {
		r.exact.owned[tcID] = append(r.exact.owned[tcID], names...)
		set := r.exact.ownedSet[tcID]
		if set == nil {
			set = make(map[string]bool, len(names))
			r.exact.ownedSet[tcID] = set
		}
		for _, n := range names {
			if n != "" {
				set[n] = true
			}
		}
	}
	r.exact.ownsTestMocks = true
	if r.logger != nil {
		r.logger.Info("serving unmapped in-window recordings as owned mocks for test cases omitted from mappings.yaml",
			zap.String("testSetID", testSetID),
			zap.Int("omittedTestsWithOwned", len(assigned)),
			zap.Int("ownedLinks", totalLinks))
	}
}

// planLegacyUntaggedOrphanCandidates attaches pre-lifetime-tag recordings
// (no metadata.lifetime key, deriving LifetimeSession in released keploy)
// owned solely by deleted or unselected tests as non-required Concurrent
// candidates for surviving tests under strict matching. Recordings with a
// stated metadata.lifetime or owned by any test running in this pass are
// untouched.
func (r *Replayer) planLegacyUntaggedOrphanCandidates(
	testSetID string,
	testCases []*models.TestCase,
	excluded map[string]bool,
	stored ...[]*models.Mock,
) {
	if r == nil || r.exact == nil || len(r.exact.owned) == 0 || len(testCases) == 0 {
		return
	}
	var selectedSet map[string]bool
	if r.config != nil {
		if sel := r.config.Test.SelectedTests[testSetID]; len(sel) > 0 {
			selectedSet = make(map[string]bool, len(sel))
			for _, n := range sel {
				selectedSet[n] = true
			}
		}
	}
	willRun := make(map[string]bool, len(testCases))
	for _, tc := range testCases {
		if tc == nil || tc.Name == "" {
			continue
		}
		if len(selectedSet) > 0 && !selectedSet[tc.Name] {
			continue
		}
		willRun[tc.Name] = true
	}
	activeOwned := make(map[string]bool)
	for tcID, names := range r.exact.owned {
		if !willRun[tcID] {
			continue
		}
		for _, n := range names {
			if n != "" {
				activeOwned[n] = true
			}
		}
	}
	orphanOwned := make(map[string]bool)
	for tcID, names := range r.exact.owned {
		if willRun[tcID] {
			continue
		}
		for _, n := range names {
			if n != "" && !activeOwned[n] {
				orphanOwned[n] = true
			}
		}
	}
	if len(orphanOwned) == 0 {
		return
	}
	seen := make(map[string]bool, len(orphanOwned))
	var cands []string
	for _, list := range stored {
		for _, mk := range list {
			if mk == nil || mk.Name == "" || !orphanOwned[mk.Name] || seen[mk.Name] {
				continue
			}
			seen[mk.Name] = true
			if excluded[mk.Name] || r.exact.isWorker(mk.Name) || r.exact.answerPlaced[mk.Name] {
				continue
			}
			if strings.TrimSpace(mk.Spec.Metadata[models.MetadataLifetimeKey]) != "" {
				continue
			}
			if mk.OutsideTestScopes() || mk.IsAsync() || models.WindowBound(mk.Kind) ||
				models.IsMessageDelivery(mk) || models.IsCarryOver(mk) || models.IsAnswerPlaced(mk) {
				continue
			}
			lt := mk.TestModeInfo.Lifetime
			if !mk.TestModeInfo.LifetimeDerived {
				cp := *mk
				cp.DeriveLifetime()
				lt = cp.TestModeInfo.Lifetime
			}
			if lt != models.LifetimeSession {
				continue
			}
			cands = append(cands, mk.Name)
		}
	}
	if len(cands) == 0 {
		return
	}
	r.exact.legacyUntaggedCands = cands
	r.exact.ownsTestMocks = true
}
