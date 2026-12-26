package replay

import (
	"slices"
	"sort"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// planOmittedTestCandidates attaches unmapped in-window data-plane recordings
// as non-required concurrent candidates (models.ExactServing.Concurrent) for
// test cases omitted from a keploy-record mappings.yaml.
//
// Older recordings made with --static-dedup (e.g. v3.13.23) could complete the
// first incoming request before switching per-test mock buffering on, storing
// that request's outgoing calls unmapped in mocks.yaml and omitting the test
// from mappings.yaml while later tests were mapped normally. Because those
// mocks are offered only as ExactServing.Concurrent candidates (never Owned
// and never removed from exactPlan.pool):
//   - An omitted test that actually makes the recorded call is answered under
//     strict matching (a different value is still refused).
//   - An omitted test that legitimately made no outgoing call stays green even
//     if a background worker or start-up call landed inside its window, and
//     the mock stays in the pool for outside-test calls.
//   - Tests explicitly listed in mappings.yaml (including empty entries) and
//     sets without omitted tests are completely unchanged.
func (r *Replayer) planOmittedTestCandidates(
	testSetID string,
	testCases []*models.TestCase,
	expected map[string][]models.MockEntry,
	excluded map[string]bool,
	fromWindows bool,
	recordedWith []string,
	stored ...[]*models.Mock,
) {
	if r.exact == nil || fromWindows || len(expected) == 0 ||
		slices.Contains(recordedWith, models.RecordedWithS12Routing) ||
		!r.agentServesConcurrent() {
		return
	}

	inSet := make(map[string]bool, len(testCases))
	omitted := make([]models.TestWindow, 0)
	for _, tc := range testCases {
		if tc == nil || tc.Name == "" {
			continue
		}
		inSet[tc.Name] = true
		if _, present := expected[tc.Name]; present {
			continue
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
			assigned[w.TestCase] = append(assigned[w.TestCase], cm.name)
			totalLinks++
		}
		active = kept
	}
	if len(assigned) == 0 {
		return
	}

	r.exact.omittedCands = assigned
	r.exact.ownsTestMocks = true
	if r.logger != nil {
		r.logger.Info("serving unmapped in-window recordings as non-required candidates for test cases omitted from mappings.yaml",
			zap.String("testSetID", testSetID),
			zap.Int("omittedTestsWithCandidates", len(assigned)),
			zap.Int("candidateLinks", totalLinks))
	}
}
