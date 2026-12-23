package replay

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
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
// Absent test cases are scoped strictly from UNMAPPED data-plane mocks (never
// touching mocks owned by mapped tests or worker/passthrough mocks):
//  1. First by their recorded windows (models.DeriveWindowMappings).
//  2. For any absent test case whose window is zero/skewed/hand-edited and
//     received 0 window-derived mocks while unmapped data-plane mocks remain,
//     returns those remaining unmapped mocks in absentFallback so the test can
//     match strictly (one-shot) without weakening mapped or explicit-empty tests.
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
	updatedConc = conc
	if len(expected) == 0 || len(testCases) == 0 {
		return nil, updatedConc
	}

	var absentCases []*models.TestCase
	var absentNames []string
	for _, tc := range testCases {
		if tc == nil || tc.Name == "" {
			continue
		}
		if _, present := expected[tc.Name]; !present {
			absentCases = append(absentCases, tc)
			absentNames = append(absentNames, tc.Name)
		}
	}
	if len(absentCases) == 0 {
		return nil, updatedConc
	}

	// Build exclusion set: every mock already owned by a mapped test, startup,
	// worker scope, passthrough, or existing concurrency entry is off-limits.
	excluded := make(map[string]bool, len(mocksThatHaveMappings)+len(workerScope)+len(passThroughMockNames))
	for n := range mocksThatHaveMappings {
		excluded[n] = true
	}
	for _, w := range workerScope {
		if w.Name != "" {
			excluded[w.Name] = true
		}
	}
	for n := range passThroughMockNames {
		excluded[n] = true
	}
	if conc != nil {
		for n := range conc.entries {
			excluded[n] = true
		}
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

	sort.Strings(absentNames)
	r.logger.Info("some test cases are absent from mappings.yaml; scoping them from recorded windows and unmapped exact mocks (explicitly empty entries remain strictly empty)",
		zap.String("testSetID", testSetID),
		zap.Int("count", len(absentNames)),
		zap.Strings("absentTests", absentNames[:min(len(absentNames), 20)]),
		zap.Int("unmappedCandidateMocks", len(unmappedWindowed)))

	if len(unmappedWindowed) == 0 {
		return nil, updatedConc
	}

	// Tier 1: Derive recorded-window ownership over ONLY the absent test cases
	// and the unmapped data-plane mocks.
	windows := make([]models.TestWindow, 0, len(absentCases))
	for _, tc := range absentCases {
		windows = append(windows, models.RecordedWindow(tc))
	}
	derived := models.DeriveWindowMappings(windows, unmappedWindowed)
	assignedToAbsent := map[string]bool{}
	for _, mtc := range derived.Tests {
		if len(mtc.Mocks) == 0 {
			continue
		}
		expected[mtc.ID] = mtc.Mocks
		for _, e := range mtc.Mocks {
			assignedToAbsent[e.Name] = true
		}
	}
	if len(derived.Groups) > 0 {
		absentConc := concurrencyOf(derived.Groups, expected, nil)
		updatedConc = mergeConcurrency(updatedConc, absentConc)
	}

	// Tier 2: For any absent test case that got 0 window-derived mocks (e.g.
	// hand-added or renamed test with zero/skewed timestamps), expose remaining
	// unassigned unmapped data-plane mocks via strict one-shot exact serving
	// without touching any mock owned by a mapped test.
	var remaining []*models.Mock
	for _, mk := range unmappedDataMocks {
		if !assignedToAbsent[mk.Name] {
			remaining = append(remaining, mk)
		}
	}
	if len(remaining) == 0 {
		return nil, updatedConc
	}
	sort.SliceStable(remaining, func(i, j int) bool {
		a, b := remaining[i], remaining[j]
		if !a.Spec.ReqTimestampMock.Equal(b.Spec.ReqTimestampMock) {
			return a.Spec.ReqTimestampMock.Before(b.Spec.ReqTimestampMock)
		}
		if c := models.CompareRecordedNumbers(a.Name, b.Name); c != 0 {
			return c < 0
		}
		return a.Name < b.Name
	})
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
