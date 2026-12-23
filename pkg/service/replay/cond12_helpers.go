package replay

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// sharesApplier is implemented by mapdb.MappingDb so settled concurrent shares
// are atomically applied onto an existing mappings.yaml while preserving
// comments, order, and other sections.
type sharesApplier interface {
	ApplyShares(ctx context.Context, testSetID string, s models.SetShares) (bool, error)
}

// isReadOnlyFSError reports whether err indicates a read-only filesystem or
// permission refusal (e.g. a chmod a-w CI checkout or EROFS mount).
func isReadOnlyFSError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, os.ErrPermission) ||
		errors.Is(err, syscall.EACCES) ||
		errors.Is(err, syscall.EROFS) ||
		errors.Is(err, syscall.EPERM)
}

// hasUnsettledConcurrentGroups reports whether m still has concurrency groups
// with at least one mock entry whose group has not been settled or marked
// unresolved.
func hasUnsettledConcurrentGroups(m *models.Mapping) bool {
	if m == nil || len(m.Groups) == 0 {
		return false
	}
	for _, tc := range m.TestCases {
		for _, e := range tc.Mocks {
			if e.Group != "" && e.Unresolved == "" {
				return true
			}
		}
	}
	for _, e := range m.Shared {
		if e.Group != "" && e.Unresolved == "" {
			return true
		}
	}
	return false
}

func (r *Replayer) getInMemoryMapping(testSetID string) *models.Mapping {
	if r == nil {
		return nil
	}
	r.inMemoryMappingsMu.RLock()
	defer r.inMemoryMappingsMu.RUnlock()
	return r.inMemoryMappings[testSetID]
}

func (r *Replayer) setInMemoryMapping(testSetID string, m *models.Mapping) {
	if r == nil || testSetID == "" || m == nil {
		return
	}
	r.inMemoryMappingsMu.Lock()
	if r.inMemoryMappings == nil {
		r.inMemoryMappings = make(map[string]*models.Mapping)
	}
	r.inMemoryMappings[testSetID] = m
	r.inMemoryMappingsMu.Unlock()
}

// snapshotBaseMapping captures the pre-shareConcurrent mapping shape (all test
// cases, worker scope, and concurrency groups) so settled shares can be applied
// both in-memory (for read-only CI checkouts) and onto disk (for mappingless
// legacy recordings that settled overlapping shares).
func snapshotBaseMapping(testSetID string, testCases []*models.TestCase, mappings map[string][]models.MockEntry, worker []models.MockEntry, conc *setConcurrency, recordedWith []string) *models.Mapping {
	m := &models.Mapping{
		Version:      string(models.V1Beta1),
		Kind:         models.MappingKind,
		TestSetID:    testSetID,
		Worker:       slices.Clone(worker),
		RecordedWith: slices.Clone(recordedWith),
	}
	seen := make(map[string]bool, len(mappings))
	for _, tc := range testCases {
		if tc == nil || tc.Name == "" || seen[tc.Name] {
			continue
		}
		if entries, ok := mappings[tc.Name]; ok {
			seen[tc.Name] = true
			m.TestCases = append(m.TestCases, models.MappedTestCase{
				ID:    tc.Name,
				Mocks: slices.Clone(entries),
			})
		}
	}
	for _, id := range keysSorted(mappings) {
		if seen[id] {
			continue
		}
		m.TestCases = append(m.TestCases, models.MappedTestCase{
			ID:    id,
			Mocks: slices.Clone(mappings[id]),
		})
	}
	if conc != nil {
		for _, gid := range keysSorted(conc.groups) {
			g := conc.groups[gid]
			g.Tests = slices.Clone(g.Tests)
			m.Groups = append(m.Groups, g)
		}
		for _, name := range keysSorted(conc.entries) {
			ge := conc.entries[name]
			if ge.listedBy == "" {
				m.Shared = append(m.Shared, ge.entry)
			}
		}
	}
	return m
}

func cloneMapping(src *models.Mapping) *models.Mapping {
	if src == nil {
		return nil
	}
	dst := *src
	if src.TestCases != nil {
		dst.TestCases = make([]models.MappedTestCase, len(src.TestCases))
		for i, tc := range src.TestCases {
			dst.TestCases[i] = models.MappedTestCase{
				ID:    tc.ID,
				Mocks: slices.Clone(tc.Mocks),
			}
		}
	}
	dst.Worker = slices.Clone(src.Worker)
	dst.Shared = slices.Clone(src.Shared)
	dst.RecordedWith = slices.Clone(src.RecordedWith)
	if src.Groups != nil {
		dst.Groups = make([]models.ConcurrencyGroup, len(src.Groups))
		for i, g := range src.Groups {
			g.Tests = slices.Clone(g.Tests)
			dst.Groups[i] = g
		}
	}
	return &dst
}

// synthesizeOverlapConcurrency builds concurrency groups on the fly during
// ShareConcurrent replays when an existing mappings.yaml lists no groups
// (conc == nil, e.g. a legacy sync-mode or raw overlapping recording that
// dumped all overlapping mocks onto one test and left siblings empty).
//
// Only tests whose recorded [Start, End] windows genuinely overlap (>= 2 tests
// in a connected overlap component) are grouped. Non-overlapping sets return nil.
func synthesizeOverlapConcurrency(cases []*models.TestCase, mappings map[string][]models.MockEntry, stored ...[]*models.Mock) *setConcurrency {
	type win struct {
		id         string
		start, end time.Time
	}
	var wins []win
	for _, tc := range cases {
		if tc == nil {
			continue
		}
		if len(mappings) > 0 {
			if _, mapped := mappings[tc.Name]; !mapped {
				continue
			}
		}
		w := models.RecordedWindow(tc)
		if w.TestCase == "" || w.Start.IsZero() {
			continue
		}
		end := w.End
		if end.IsZero() || end.Before(w.Start) {
			end = w.Start
		}
		wins = append(wins, win{id: w.TestCase, start: w.Start, end: end})
	}
	if len(wins) < 2 {
		return nil
	}
	sort.Slice(wins, func(i, j int) bool {
		if !wins[i].start.Equal(wins[j].start) {
			return wins[i].start.Before(wins[j].start)
		}
		if !wins[i].end.Equal(wins[j].end) {
			return wins[i].end.Before(wins[j].end)
		}
		return wins[i].id < wins[j].id
	})

	type comp struct {
		id         string
		tests      []string
		start, end time.Time
	}
	var comps []comp
	curStart, curEnd := wins[0].start, wins[0].end
	curTests := []string{wins[0].id}
	flush := func() {
		if len(curTests) >= 2 {
			comps = append(comps, comp{
				id:    fmt.Sprintf("synth-g%d", len(comps)+1),
				tests: append([]string(nil), curTests...),
				start: curStart,
				end:   curEnd,
			})
		}
	}
	for _, w := range wins[1:] {
		if !w.start.After(curEnd) {
			curTests = append(curTests, w.id)
			if w.end.After(curEnd) {
				curEnd = w.end
			}
			continue
		}
		flush()
		curStart, curEnd = w.start, w.end
		curTests = []string{w.id}
	}
	flush()
	if len(comps) == 0 {
		return nil
	}

	mockByName := map[string]*models.Mock{}
	for _, list := range stored {
		for _, mk := range list {
			if mk != nil && mk.Name != "" {
				mockByName[mk.Name] = mk
			}
		}
	}

	c := &setConcurrency{
		groups:  make(map[string]models.ConcurrencyGroup, len(comps)),
		entries: map[string]groupedEntry{},
		ofTest:  map[string][]string{},
	}
	for _, cp := range comps {
		g := models.ConcurrencyGroup{ID: cp.id, Tests: cp.tests}
		hasAny := false
		for _, testID := range cp.tests {
			for _, e := range mappings[testID] {
				if e.Name == "" || e.Unresolved != "" {
					continue
				}
				// Determine the mock's timestamp from the mapping entry or the
				// loaded mock payload. Include if timestamp is absent or lies
				// within the overlap component's [start, end] span.
				var at time.Time
				if parsed, err := models.ParseMockTimestamp(e.ReqTimestampMock); err == nil && !parsed.IsZero() {
					at = parsed
				} else if mk := mockByName[e.Name]; mk != nil && !mk.Spec.ReqTimestampMock.IsZero() {
					at = mk.Spec.ReqTimestampMock
				}
				if !at.IsZero() && (at.Before(cp.start) || at.After(cp.end)) {
					continue
				}
				ge := e
				ge.Group = cp.id
				if ge.Kind == "" {
					if mk := mockByName[e.Name]; mk != nil {
						ge.Kind = string(mk.Kind)
					}
				}
				if _, dup := c.entries[ge.Name]; !dup {
					c.entries[ge.Name] = groupedEntry{entry: ge, listedBy: testID}
					hasAny = true
				}
			}
		}
		if hasAny {
			c.groups[cp.id] = g
			for _, t := range cp.tests {
				c.ofTest[t] = append(c.ofTest[t], cp.id)
			}
		}
	}
	if len(c.groups) == 0 {
		return nil
	}
	return c
}

// persistSettledShares persists settled concurrent mock pins onto mappings.yaml
// ONLY after a cleanly completed, passing ShareConcurrent round (never on
// interrupted, cancelled, or failed runs). It also stores the settled mapping
// in memory on the Replayer so a read-only CI checkout (chmod a-w / EROFS)
// continues cleanly with the settled pins for the run.
func (r *Replayer) persistSettledShares(ctx context.Context, testSetID string, status models.TestSetStatus) {
	if r == nil || r.exact == nil || r.exact.share == nil || !r.exact.share.sharing {
		return
	}
	if status != models.TestSetStatusPassed || ctx.Err() != nil {
		return
	}
	shares, sharing := r.exact.setShares(status)
	if !sharing || shares.State != models.SharesComplete || !shares.Any() {
		return
	}

	sp := r.exact.share
	settled := cloneMapping(sp.baseMapping)
	if settled != nil {
		settled.ApplyShares(shares)
		if !settled.WasRecordedWith(models.RecordedWithS12Routing) && !settled.WasRecordedWith(models.RecordedWithProvenMigrated) {
			settled.RecordedWith = append(settled.RecordedWith, models.RecordedWithProvenMigrated)
		}
		r.setInMemoryMapping(testSetID, settled)
	}

	if r.mappingDB == nil {
		return
	}

	mapPath := filepath.Join(r.config.Path, testSetID, "mappings.yaml")
	var err error
	wrote := false

	if sp.fromWindows {
		if settled != nil {
			err = r.mappingDB.Insert(ctx, settled)
			wrote = err == nil
		}
	} else if applier, ok := r.mappingDB.(sharesApplier); ok {
		wrote, err = applier.ApplyShares(ctx, testSetID, shares)
	} else if mr, ok := r.mappingDB.(mappingReader); ok {
		var cur *models.Mapping
		cur, err = mr.GetMapping(ctx, testSetID)
		if err == nil && cur != nil {
			if cur.ApplyShares(shares) {
				err = r.mappingDB.Insert(ctx, cur)
				wrote = err == nil
			}
		}
	}

	if err != nil {
		if isReadOnlyFSError(err) {
			r.logger.Info("could not persist settled concurrent mock pins to disk (read-only filesystem); continuing with in-memory settled pins for this run",
				zap.String("testSetID", testSetID),
				zap.String("file", mapPath),
				zap.Int("pinned", len(shares.Pins)))
			return
		}
		r.logger.Warn("failed to persist settled concurrent mock pins to mappings.yaml; continuing with in-memory settled pins for this run",
			zap.String("testSetID", testSetID),
			zap.String("file", mapPath),
			zap.Error(err))
		return
	}
	if wrote {
		r.setSharesWrittenToDisk = true
		r.logger.Info("updated mappings.yaml on disk with settled concurrent mock pins",
			zap.String("testSetID", testSetID),
			zap.String("file", mapPath),
			zap.Int("pinned", len(shares.Pins)))
	}
}

// scopeAbsentTestCases distinguishes test cases ABSENT from a non-empty
// mappings.yaml (`_, present := expected[tc.Name]; !present`) from explicitly
// empty entries (`present && len(expected[tc.Name]) == 0`, i.e. `mocks: []`).
//
// Absent test cases are classified in order:
//   - Omitted 0-call recorded tests (isOmittedZeroCallTest: non-zero recorded
//     window inside the session span with zero non-excluded data-plane mocks
//     in its window and no overlap with any live mapped test) stay strictly
//     empty across both s12-routing streaming recordings and legacy recordings
//     so an unexpected dependency call fails closed.
//   - Tier 1: Window derivation (models.DeriveWindowMappings) over unmapped
//     and orphaned-test-only data-plane mocks (reclaiming orphaned mocks for
//     hand-renamed tests and scoping recorder-omitted tests to their own calls).
//   - Tier 2: Remaining unmapped/orphaned data-plane mocks for absent tests
//     with zero/skewed windows via strict one-shot ExactServing.Concurrent.
//   - Tier 3: Live mapped data-plane mocks (window-matched first, then set
//     order) via ExactServing.Concurrent for hand-added copies when no mock
//     was found in Tier 1, without stealing from mapped tests or learning drift.
//
// Explicitly empty entries (`mocks: []`) are never modified and remain strictly empty.
func (r *Replayer) scopeAbsentTestCases(
	testSetID string,
	testCases []*models.TestCase,
	expected map[string][]models.MockEntry,
	workerScope []models.MockEntry,
	mocksThatHaveMappings map[string]bool,
	passThroughMockNames map[string]bool,
	conc *setConcurrency,
	skipped []models.WindowedMock,
	stored ...[]*models.Mock,
) (absentFallback map[string][]string, updatedConc *setConcurrency) {
	return r.scopeAbsentTestCasesWithRecordInfo(testSetID, testCases, expected, workerScope, mocksThatHaveMappings, passThroughMockNames, conc, skipped, true, stored...)
}

// isOmittedZeroCallTest reports whether an absent test in a recording where
// 0-call tests may be omitted from mappings.yaml (legacy recordings or
// streaming-mapped recordings where record.go skipped len(realMockEntries)==0)
// looks like a genuine recorded 0-call test rather than a hand-renamed or
// hand-added test. Such tests MUST stay strictly empty so a new unexpected
// dependency call fails closed.
func isOmittedZeroCallTest(
	tc *models.TestCase,
	hasRecSpan bool,
	minRecStart, maxRecEnd time.Time,
	mappedWindows []models.TestWindow,
	allMockTimes []time.Time,
) bool {
	win := models.RecordedWindow(tc)
	if win.Start.IsZero() {
		return false
	}
	if !hasRecSpan {
		return false
	}
	const sessionSlack = 5 * time.Minute
	if win.Start.Before(minRecStart.Add(-sessionSlack)) || win.Start.After(maxRecEnd.Add(sessionSlack)) {
		return false
	}
	winEnd := win.End
	if winEnd.IsZero() || winEnd.Before(win.Start) {
		winEnd = win.Start
	}
	// If any data-plane mock was recorded inside this test's window, it is a
	// renamed or copied test, not an omitted 0-call test.
	for _, mt := range allMockTimes {
		if !mt.Before(win.Start) && !mt.After(winEnd) {
			return false
		}
	}
	// If this test's window overlaps any live mapped test's window (e.g. a
	// hand-added copy of a mapped test), it is not an isolated 0-call test.
	for _, mw := range mappedWindows {
		mwEnd := mw.End
		if mwEnd.IsZero() || mwEnd.Before(mw.Start) {
			mwEnd = mw.Start
		}
		if !winEnd.Before(mw.Start) && !win.Start.After(mwEnd) {
			return false
		}
	}
	return true
}

func (r *Replayer) scopeAbsentTestCasesWithRecordInfo(
	testSetID string,
	testCases []*models.TestCase,
	expected map[string][]models.MockEntry,
	workerScope []models.MockEntry,
	mocksThatHaveMappings map[string]bool,
	passThroughMockNames map[string]bool,
	conc *setConcurrency,
	skipped []models.WindowedMock,
	_ bool,
	stored ...[]*models.Mock,
) (absentFallback map[string][]string, updatedConc *setConcurrency) {
	updatedConc = conc
	if len(expected) == 0 || len(testCases) == 0 {
		return nil, updatedConc
	}

	liveTestIDs := make(map[string]bool, len(testCases))
	var rawAbsent []*models.TestCase
	var mappedWindows []models.TestWindow
	var minRecStart, maxRecEnd time.Time
	hasRecSpan := false
	extendSpan := func(start, end time.Time) {
		if start.IsZero() {
			return
		}
		if end.IsZero() || end.Before(start) {
			end = start
		}
		if !hasRecSpan || start.Before(minRecStart) {
			minRecStart = start
		}
		if !hasRecSpan || end.After(maxRecEnd) {
			maxRecEnd = end
		}
		hasRecSpan = true
	}
	for _, tc := range testCases {
		if tc == nil || tc.Name == "" {
			continue
		}
		liveTestIDs[tc.Name] = true
		if _, present := expected[tc.Name]; !present {
			rawAbsent = append(rawAbsent, tc)
			continue
		}
		if w := models.RecordedWindow(tc); !w.Start.IsZero() {
			mappedWindows = append(mappedWindows, w)
			extendSpan(w.Start, w.End)
		}
	}
	if len(rawAbsent) == 0 {
		return nil, updatedConc
	}

	// Partition mapped mocks into live-test-owned vs orphaned-test-owned vs
	// non-test (startup/worker-rule/curated/passthrough/live-concurrency)
	// BEFORE checking isOmittedZeroCallTest so background worker, startup,
	// curated, or passthrough mocks inside a 0-call test's recorded window
	// never defeat fail-closed isolation.
	allExpectedMocks := make(map[string]bool, len(mocksThatHaveMappings))
	liveMapped := make(map[string]bool, len(mocksThatHaveMappings))
	for testID, entries := range expected {
		isLive := liveTestIDs[testID]
		for _, e := range entries {
			if e.Name == "" {
				continue
			}
			allExpectedMocks[e.Name] = true
			if isLive {
				liveMapped[e.Name] = true
			}
		}
	}

	nonTestExcluded := make(map[string]bool, len(workerScope)+len(passThroughMockNames))
	for n := range mocksThatHaveMappings {
		if !allExpectedMocks[n] {
			// Startup, worker-rule, or curated mock not owned by any test entry.
			nonTestExcluded[n] = true
		}
	}
	for _, w := range workerScope {
		if w.Name != "" {
			nonTestExcluded[w.Name] = true
		}
	}
	for n := range passThroughMockNames {
		nonTestExcluded[n] = true
	}
	if conc != nil {
		for n, ge := range conc.entries {
			if ge.listedBy == "" || liveTestIDs[ge.listedBy] {
				nonTestExcluded[n] = true
				continue
			}
			if grp, ok := conc.groups[ge.entry.Group]; ok {
				for _, tid := range grp.Tests {
					if liveTestIDs[tid] {
						nonTestExcluded[n] = true
						break
					}
				}
			}
		}
	}

	var allMockTimes []time.Time
	for _, list := range stored {
		for _, mk := range list {
			if mk == nil || nonTestExcluded[mk.Name] || mk.OutsideTestScopes() || mk.IsAsync() || mk.IsReadThrough() {
				continue
			}
			if !mk.Spec.ReqTimestampMock.IsZero() {
				allMockTimes = append(allMockTimes, mk.Spec.ReqTimestampMock)
				extendSpan(mk.Spec.ReqTimestampMock, mk.Spec.ResTimestampMock)
			}
			if place := models.PlaceOf(mk); !place.IsZero() && !place.Equal(mk.Spec.ReqTimestampMock) {
				allMockTimes = append(allMockTimes, place)
				extendSpan(place, place)
			}
		}
	}
	for _, w := range skipped {
		if !w.TestMock || nonTestExcluded[w.Name] {
			continue
		}
		if !w.At.IsZero() {
			allMockTimes = append(allMockTimes, w.At)
			extendSpan(w.At, w.At)
		}
		if !w.Place.IsZero() && !w.Place.Equal(w.At) {
			allMockTimes = append(allMockTimes, w.Place)
			extendSpan(w.Place, w.Place)
		}
	}

	var absentCases []*models.TestCase
	var absentNames []string
	for _, tc := range rawAbsent {
		if isOmittedZeroCallTest(tc, hasRecSpan, minRecStart, maxRecEnd, mappedWindows, allMockTimes) {
			// Omitted 0-call test from a legacy or streaming-mapped recording:
			// keep strictly empty so any new unexpected dependency call fails
			// closed.
			continue
		}
		absentCases = append(absentCases, tc)
		absentNames = append(absentNames, tc.Name)
	}
	if len(absentCases) == 0 {
		return nil, updatedConc
	}

	// Tier 1/2 exclusion set: non-test mocks and live-mapped mocks are off-limits
	// to reclamation, while truly unmapped and orphaned-test-only mocks enter
	// the candidate pool.
	excluded := make(map[string]bool, len(nonTestExcluded)+len(liveMapped))
	for n := range nonTestExcluded {
		excluded[n] = true
	}
	for n := range liveMapped {
		excluded[n] = true
	}

	var unmappedWindowed []models.WindowedMock
	var unmappedDataMocks []*models.Mock
	seen := map[string]bool{}
	for _, list := range stored {
		for _, mk := range list {
			if mk == nil || mk.Name == "" || seen[mk.Name] || excluded[mk.Name] || mk.OutsideTestScopes() || mk.IsAsync() || mk.IsReadThrough() {
				continue
			}
			seen[mk.Name] = true
			unmappedDataMocks = append(unmappedDataMocks, mk)
			unmappedWindowed = append(unmappedWindowed, models.NewWindowedMock(mk))
		}
	}
	for _, w := range skipped {
		if w.Name == "" || seen[w.Name] || excluded[w.Name] || !w.TestMock {
			continue
		}
		seen[w.Name] = true
		unmappedWindowed = append(unmappedWindowed, w)
	}

	// Tier 1: Derive recorded-window ownership over ONLY the absent test cases
	// and the unmapped/orphaned data-plane mocks.
	assignedToAbsent := map[string]bool{}
	if len(unmappedWindowed) > 0 {
		windows := make([]models.TestWindow, 0, len(absentCases))
		for _, tc := range absentCases {
			windows = append(windows, models.RecordedWindow(tc))
		}
		derived := models.DeriveWindowMappings(windows, unmappedWindowed)
		for _, mtc := range derived.Tests {
			if len(mtc.Mocks) == 0 {
				continue
			}
			expected[mtc.ID] = mtc.Mocks
			for _, e := range mtc.Mocks {
				assignedToAbsent[e.Name] = true
			}
		}
		if len(assignedToAbsent) > 0 {
			// Strip reclaimed mocks from orphaned mapping entries so ownersOf()
			// attributes them solely to the renamed test, while leaving any
			// unreclaimed deleted-test mocks in their orphaned entry (out of pool).
			for testID, entries := range expected {
				if liveTestIDs[testID] {
					continue
				}
				var kept []models.MockEntry
				for _, e := range entries {
					if !assignedToAbsent[e.Name] {
						kept = append(kept, e)
					}
				}
				expected[testID] = kept
			}
		}
		if len(derived.Groups) > 0 {
			absentConc := concurrencyOf(derived.Groups, expected, nil)
			updatedConc = mergeConcurrency(updatedConc, absentConc)
		}
	}

	// Tier 2: For any absent test case that got 0 window-derived mocks (e.g.
	// hand-added or renamed test with zero/skewed timestamps), expose remaining
	// unassigned unmapped/orphaned data-plane mocks via strict one-shot exact
	// serving without touching any mock owned by a live mapped test.
	sortDataMocks := func(ms []*models.Mock) {
		sort.SliceStable(ms, func(i, j int) bool {
			a, b := ms[i], ms[j]
			if !a.Spec.ReqTimestampMock.Equal(b.Spec.ReqTimestampMock) {
				return a.Spec.ReqTimestampMock.Before(b.Spec.ReqTimestampMock)
			}
			if c := models.CompareRecordedNumbers(a.Name, b.Name); c != 0 {
				return c < 0
			}
			return a.Name < b.Name
		})
	}
	var remaining []*models.Mock
	for _, mk := range unmappedDataMocks {
		if !assignedToAbsent[mk.Name] {
			remaining = append(remaining, mk)
		}
	}
	if len(remaining) > 0 {
		sortDataMocks(remaining)
		remainingNames := make([]string, 0, len(remaining))
		for _, mk := range remaining {
			remainingNames = append(remainingNames, mk.Name)
		}
		for _, tc := range absentCases {
			if len(expected[tc.Name]) > 0 {
				continue
			}
			if absentFallback == nil {
				absentFallback = make(map[string][]string)
			}
			absentFallback[tc.Name] = append([]string(nil), remainingNames...)
		}
	}

	// Tier 3: For any absent test case that STILL has 0 mocks (e.g. a hand-added
	// copy like test-4.yaml when every mock in the set belongs to a live mapped
	// test), serve live data-plane mocks via ExactServing.Concurrent (window-
	// matched mocks first, then remaining set data-plane mocks in recorded
	// order). Mapped tests use ServeExactTest (ignoring exact.claims) and read
	// fresh copies from mocksByName, so borrowing can never steal from a mapped
	// test, never learns drift (Concurrent=true), and still strictly exact-
	// matches every outbound call across all protocols.
	var needBorrow []*models.TestCase
	for _, tc := range absentCases {
		if len(expected[tc.Name]) == 0 {
			needBorrow = append(needBorrow, tc)
		}
	}
	borrowedCount := 0
	if len(needBorrow) > 0 {
		var liveDataMocks []*models.Mock
		var liveWindowed []models.WindowedMock
		seenLive := map[string]bool{}
		for _, list := range stored {
			for _, mk := range list {
				if mk == nil || mk.Name == "" || seenLive[mk.Name] || !liveMapped[mk.Name] || nonTestExcluded[mk.Name] || mk.OutsideTestScopes() || mk.IsAsync() || mk.IsReadThrough() {
					continue
				}
				seenLive[mk.Name] = true
				liveDataMocks = append(liveDataMocks, mk)
				liveWindowed = append(liveWindowed, models.NewWindowedMock(mk))
			}
		}
		for _, w := range skipped {
			if w.Name == "" || seenLive[w.Name] || !liveMapped[w.Name] || nonTestExcluded[w.Name] || !w.TestMock {
				continue
			}
			seenLive[w.Name] = true
			liveWindowed = append(liveWindowed, w)
		}
		sortDataMocks(liveDataMocks)
		if len(liveDataMocks) > 0 {
			for _, tc := range needBorrow {
				existing := absentFallback[tc.Name]
				var winMatched []string
				winSeen := map[string]bool{}
				win := models.RecordedWindow(tc)
				if !win.Start.IsZero() || !win.End.IsZero() {
					d := models.DeriveWindowMappings([]models.TestWindow{win}, liveWindowed)
					for _, mtc := range d.Tests {
						for _, e := range mtc.Mocks {
							if e.Name != "" && !winSeen[e.Name] {
								winSeen[e.Name] = true
								winMatched = append(winMatched, e.Name)
							}
						}
					}
				}
				// When Tier 2 already provided unassigned unmapped/orphaned mocks for
				// a zero-window absent test, keep that unmapped pool intact. Only
				// supplement with live data-plane mocks when the test has no Tier 2
				// mocks yet OR when its recorded window matches live mocks (e.g. a
				// hand-added copy of a live test in a set that also has a deleted test).
				if len(existing) > 0 && len(winMatched) == 0 {
					continue
				}
				if absentFallback == nil {
					absentFallback = make(map[string][]string, len(needBorrow))
				}
				var ranked []string
				added := map[string]bool{}
				for _, name := range winMatched {
					if !added[name] {
						added[name] = true
						ranked = append(ranked, name)
					}
				}
				for _, name := range existing {
					if !added[name] {
						added[name] = true
						ranked = append(ranked, name)
					}
				}
				for _, mk := range liveDataMocks {
					if !added[mk.Name] {
						added[mk.Name] = true
						ranked = append(ranked, mk.Name)
					}
				}
				absentFallback[tc.Name] = ranked
				borrowedCount = len(liveDataMocks)
			}
		}
	}

	sort.Strings(absentNames)
	r.logger.Info("some test cases are absent from mappings.yaml; scoping them from recorded windows and unmapped/orphaned/borrowed exact mocks (explicitly empty entries remain strictly empty)",
		zap.String("testSetID", testSetID),
		zap.Int("count", len(absentNames)),
		zap.Strings("absentTests", absentNames[:min(len(absentNames), 20)]),
		zap.Int("unmappedOrOrphanedMocks", len(unmappedWindowed)),
		zap.Int("borrowedLiveMocks", borrowedCount))

	return absentFallback, updatedConc
}

func mergeConcurrency(a, b *setConcurrency) *setConcurrency {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	out := &setConcurrency{
		groups:  make(map[string]models.ConcurrencyGroup, len(a.groups)+len(b.groups)),
		entries: make(map[string]groupedEntry, len(a.entries)+len(b.entries)),
		ofTest:  make(map[string][]string, len(a.ofTest)+len(b.ofTest)),
	}
	for k, v := range a.groups {
		out.groups[k] = v
	}
	for k, v := range a.entries {
		out.entries[k] = v
	}
	for k, v := range a.ofTest {
		out.ofTest[k] = append([]string(nil), v...)
	}
	idMap := map[string]string{}
	for gid, g := range b.groups {
		newID := gid
		for _, exists := out.groups[newID]; exists; _, exists = out.groups[newID] {
			newID = "absent-" + newID
		}
		idMap[gid] = newID
		g.ID = newID
		out.groups[newID] = g
		for _, t := range g.Tests {
			out.ofTest[t] = append(out.ofTest[t], newID)
		}
	}
	for name, ge := range b.entries {
		if _, dup := out.entries[name]; dup {
			continue
		}
		if mapped, ok := idMap[ge.entry.Group]; ok {
			ge.entry.Group = mapped
		}
		out.entries[name] = ge
	}
	return out
}

// reclaimUnclaimedMocksForEmptyTests recovers backward compatibility for
// recordings produced by earlier releases (e.g. non-sync --static-dedup where
// Test #1's egress calls bypassed the syncMock buffer before first-request was
// signaled, leaving Test #1 with an explicit empty `mocks: []` in mappings.yaml
// while its recorded data-plane mock(s) sit unclaimed in mocks.yaml).
//
// Rules:
//   - Only data-plane mocks claimed by NO entry anywhere in mappings.yaml
//     (not in any live or orphaned test, not in startup/worker/curated/
//     passthrough/concurrency) and not OutsideTestScopes/IsAsync/IsReadThrough/
//     IsIdleAnswer are considered.
//   - If an unclaimed mock's recorded placement time lies inside the recorded
//     window of EXACTLY ONE live test and that test has an explicit empty list
//     (`mocks: []`) in mappings.yaml, the mock is assigned directly to that
//     test in expected so strict ownership and exact matching apply cleanly.
//   - If TWO OR MORE live tests' recorded windows contain the unclaimed mock
//     (overlapping windows), it is NOT auto-assigned to any test: strict
//     default behavior is preserved (no silent wrong green) and a user-visible
//     MappingNotice is returned for each fitting test (plus a WARN log).
//   - Hand-edited mappings.yaml entries that moved a mock to another test or
//     worker scope mark that mock as claimed, so an empty test stays strictly
//     empty.
func (r *Replayer) reclaimUnclaimedMocksForEmptyTests(
	testSetID string,
	testCases []*models.TestCase,
	expected map[string][]models.MockEntry,
	workerScope []models.MockEntry,
	mocksThatHaveMappings map[string]bool,
	passThroughMockNames map[string]bool,
	conc *setConcurrency,
	skipped []models.WindowedMock,
	stored ...[]*models.Mock,
) map[string]string {
	if len(expected) == 0 || len(testCases) == 0 {
		return nil
	}

	type liveWin struct {
		id         string
		start, end time.Time
		empty      bool
	}
	var wins []liveWin
	hasEmpty := false
	for _, tc := range testCases {
		if tc == nil || tc.Name == "" {
			continue
		}
		w := models.RecordedWindow(tc)
		if w.Start.IsZero() {
			continue
		}
		end := w.End
		if end.IsZero() || end.Before(w.Start) {
			end = w.Start
		}
		entries, present := expected[tc.Name]
		empty := present && len(entries) == 0 && (conc == nil || len(conc.ofTest[tc.Name]) == 0)
		if empty {
			hasEmpty = true
		}
		wins = append(wins, liveWin{
			id:    tc.Name,
			start: w.Start,
			end:   end,
			empty: empty,
		})
	}
	if !hasEmpty {
		return nil
	}

	// Build the set of all mocks claimed anywhere in mappings.yaml (including
	// live tests, orphaned tests, startup/worker-rule/curated, passthrough,
	// and concurrency groups).
	claimed := make(map[string]bool, len(mocksThatHaveMappings)+len(workerScope)+len(passThroughMockNames))
	for _, entries := range expected {
		for _, e := range entries {
			if e.Name != "" {
				claimed[e.Name] = true
			}
		}
	}
	for n := range mocksThatHaveMappings {
		claimed[n] = true
	}
	for _, w := range workerScope {
		if w.Name != "" {
			claimed[w.Name] = true
		}
	}
	for n := range passThroughMockNames {
		claimed[n] = true
	}
	if conc != nil {
		for n := range conc.entries {
			claimed[n] = true
		}
	}
	// Preserve the explicit all-empty multi-test mapping contract
	// (TestUnderTheSwitchAnAllEmptyMappingIsNotDerivedFromWindows): when a
	// multi-test mappings.yaml claims zero mocks anywhere, every test's empty
	// list is treated as authoritative rather than a partial static-dedup
	// recording where Test #1 missed first-request buffering.
	if len(expected) >= 2 && len(claimed) == 0 {
		return nil
	}

	var unclaimed []models.WindowedMock
	seen := map[string]bool{}
	for _, list := range stored {
		for _, mk := range list {
			if mk == nil || mk.Name == "" || seen[mk.Name] || claimed[mk.Name] {
				continue
			}
			if mk.OutsideTestScopes() || mk.IsAsync() || mk.IsReadThrough() || models.IsIdleAnswer(mk) {
				continue
			}
			place := models.PlaceOf(mk)
			if place.IsZero() {
				place = mk.Spec.ReqTimestampMock
			}
			if place.IsZero() {
				continue
			}
			seen[mk.Name] = true
			unclaimed = append(unclaimed, models.WindowedMock{
				Name:  mk.Name,
				Kind:  mk.Kind,
				At:    mk.Spec.ReqTimestampMock,
				Res:   mk.Spec.ResTimestampMock,
				Place: place,
			})
		}
	}
	for _, w := range skipped {
		if w.Name == "" || seen[w.Name] || claimed[w.Name] || !w.TestMock || w.Idle {
			continue
		}
		place := w.Place
		if place.IsZero() {
			place = w.At
		}
		if place.IsZero() {
			continue
		}
		w.Place = place
		seen[w.Name] = true
		unclaimed = append(unclaimed, w)
	}
	if len(unclaimed) == 0 {
		return nil
	}

	sort.SliceStable(unclaimed, func(i, j int) bool {
		if !unclaimed[i].Place.Equal(unclaimed[j].Place) {
			return unclaimed[i].Place.Before(unclaimed[j].Place)
		}
		if c := models.CompareRecordedNumbers(unclaimed[i].Name, unclaimed[j].Name); c != 0 {
			return c < 0
		}
		return unclaimed[i].Name < unclaimed[j].Name
	})

	reclaimedByTest := map[string][]string{}
	type ambigRecord struct {
		mocks map[string]bool
		peers map[string]bool
	}
	ambigByTest := map[string]*ambigRecord{}

	for _, wm := range unclaimed {
		var fittingAll []string
		var fittingEmpty []string
		for _, w := range wins {
			if !wm.Place.Before(w.start) && !wm.Place.After(w.end) {
				fittingAll = append(fittingAll, w.id)
				if w.empty {
					fittingEmpty = append(fittingEmpty, w.id)
				}
			}
		}
		if len(fittingEmpty) == 0 {
			continue
		}
		if len(fittingAll) == 1 && len(fittingEmpty) == 1 {
			tid := fittingEmpty[0]
			expected[tid] = append(expected[tid], models.MockEntry{
				Name:             wm.Name,
				Kind:             string(wm.Kind),
				Timestamp:        wm.At.Unix(),
				ReqTimestampMock: models.FormatMockTimestamp(wm.At),
				ResTimestampMock: models.FormatMockTimestamp(wm.Res),
			})
			reclaimedByTest[tid] = append(reclaimedByTest[tid], wm.Name)
			continue
		}
		// Two or more live tests' windows contain this unclaimed mock: keep
		// strict default behavior (do not guess an owner) and emit a visible
		// notice for every fitting test.
		for _, tid := range fittingAll {
			rec := ambigByTest[tid]
			if rec == nil {
				rec = &ambigRecord{mocks: map[string]bool{}, peers: map[string]bool{}}
				ambigByTest[tid] = rec
			}
			rec.mocks[wm.Name] = true
			for _, other := range fittingAll {
				rec.peers[other] = true
			}
		}
	}

	if len(reclaimedByTest) > 0 && r != nil && r.logger != nil {
		tests := make([]string, 0, len(reclaimedByTest))
		totalMocks := 0
		for tid, ms := range reclaimedByTest {
			tests = append(tests, tid)
			totalMocks += len(ms)
		}
		sort.Strings(tests)
		r.logger.Info("reclaimed unclaimed recorded mock(s) whose recorded time lies solely inside an empty-list test window",
			zap.String("testSetID", testSetID),
			zap.Int("testCount", len(tests)),
			zap.Int("mockCount", totalMocks),
			zap.Strings("tests", tests[:min(len(tests), 20)]))
	}

	if len(ambigByTest) == 0 {
		return nil
	}

	notices := make(map[string]string, len(ambigByTest))
	affectedTests := make([]string, 0, len(ambigByTest))
	allAmbigMocks := map[string]bool{}
	for tid, rec := range ambigByTest {
		affectedTests = append(affectedTests, tid)
		mocks := make([]string, 0, len(rec.mocks))
		for m := range rec.mocks {
			mocks = append(mocks, m)
			allAmbigMocks[m] = true
		}
		sort.Strings(mocks)
		peers := make([]string, 0, len(rec.peers))
		for p := range rec.peers {
			peers = append(peers, p)
		}
		sort.Strings(peers)
		notices[tid] = fmt.Sprintf(
			"%s: unclaimed recorded mock(s) [%s] lie inside overlapping recorded windows (%s); kept default strict mapping without auto-assigning",
			tid, strings.Join(mocks, ", "), strings.Join(peers, ", "),
		)
	}
	sort.Strings(affectedTests)
	if r != nil && r.logger != nil {
		ambigMocks := make([]string, 0, len(allAmbigMocks))
		for m := range allAmbigMocks {
			ambigMocks = append(ambigMocks, m)
		}
		sort.Strings(ambigMocks)
		r.logger.Warn("unclaimed recorded mock(s) fit multiple overlapping test windows including an empty-list test; kept default strict mapping without auto-assigning",
			zap.String("testSetID", testSetID),
			zap.Strings("mocks", ambigMocks[:min(len(ambigMocks), 20)]),
			zap.Strings("overlappingTests", affectedTests[:min(len(affectedTests), 20)]))
	}
	return notices
}
