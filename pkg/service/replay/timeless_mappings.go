package replay

import (
	"slices"
	"sort"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// assignTimelessMocksFromFile assigns stored data-plane recordings that have
// no timestamp (ReqTimestampMock.IsZero()) to the test case that mappings.yaml
// names when ownership otherwise falls back to recorded windows (such as a
// source: keploy test file). Timed recordings stay governed by window
// ownership, explicit worker-scope entries stay in workerScope, and tests with
// both timed and timeless recordings merge them in mappings.yaml's list order.
func (r *Replayer) assignTimelessMocksFromFile(
	testSetID string,
	testCases []*models.TestCase,
	servingMappings map[string][]models.MockEntry,
	fileMappings map[string][]models.MockEntry,
	workerScope []models.MockEntry,
	stored ...[]*models.Mock,
) map[string][]models.MockEntry {
	if len(fileMappings) == 0 {
		return servingMappings
	}
	var timelessByName map[string]*models.Mock
	for _, list := range stored {
		for _, mk := range list {
			if mk == nil || mk.Name == "" {
				continue
			}
			wm := models.NewWindowedMock(mk)
			if !wm.TestMock || !wm.At.IsZero() || !wm.Place.IsZero() {
				continue
			}
			if timelessByName == nil {
				timelessByName = make(map[string]*models.Mock)
			}
			if _, dup := timelessByName[mk.Name]; !dup {
				timelessByName[mk.Name] = mk
			}
		}
	}
	if len(timelessByName) == 0 {
		return servingMappings
	}

	inWorker := make(map[string]bool, len(workerScope))
	for _, e := range workerScope {
		if e.Name != "" {
			inWorker[e.Name] = true
		}
	}

	if servingMappings == nil {
		servingMappings = make(map[string][]models.MockEntry)
	}
	windowOwned := make(map[string]bool, len(timelessByName))
	for _, entries := range servingMappings {
		for _, e := range entries {
			if e.Name != "" {
				windowOwned[e.Name] = true
			}
		}
	}

	// Walk test cases in recorded/file order first, then any remaining keys in
	// mappings.yaml sorted by name, so multi-test assignment is deterministic.
	order := make([]string, 0, len(fileMappings))
	seenTC := make(map[string]bool, len(fileMappings))
	for _, tc := range testCases {
		if tc == nil || tc.Name == "" || seenTC[tc.Name] {
			continue
		}
		if _, ok := fileMappings[tc.Name]; ok {
			order = append(order, tc.Name)
			seenTC[tc.Name] = true
		}
	}
	if len(seenTC) < len(fileMappings) {
		extra := make([]string, 0, len(fileMappings)-len(seenTC))
		for tcID := range fileMappings {
			if !seenTC[tcID] {
				extra = append(extra, tcID)
			}
		}
		slices.Sort(extra)
		order = append(order, extra...)
	}

	assignedMocks := 0
	assignedTests := 0
	for _, tcID := range order {
		fileEntries := fileMappings[tcID]
		hasNew := false
		for _, e := range fileEntries {
			if e.Name != "" && timelessByName[e.Name] != nil && !inWorker[e.Name] && !windowOwned[e.Name] {
				hasNew = true
				break
			}
		}
		if !hasNew {
			continue
		}

		existing := servingMappings[tcID]
		existingByName := make(map[string]models.MockEntry, len(existing))
		for _, e := range existing {
			if e.Name != "" {
				existingByName[e.Name] = e
			}
		}

		merged := make([]models.MockEntry, 0, len(existing)+len(fileEntries))
		emitted := make(map[string]bool, len(existing)+len(fileEntries))
		addedForTest := 0
		for _, fe := range fileEntries {
			if fe.Name == "" || emitted[fe.Name] {
				continue
			}
			if cur, ok := existingByName[fe.Name]; ok {
				merged = append(merged, cur)
				emitted[fe.Name] = true
				continue
			}
			if mk := timelessByName[fe.Name]; mk != nil && !inWorker[fe.Name] && !windowOwned[fe.Name] {
				entry := fe
				if entry.Kind == "" {
					entry.Kind = string(mk.Kind)
				}
				merged = append(merged, entry)
				emitted[fe.Name] = true
				addedForTest++
			}
		}
		for _, cur := range existing {
			if cur.Name != "" && !emitted[cur.Name] {
				merged = append(merged, cur)
				emitted[cur.Name] = true
			}
		}
		if addedForTest > 0 {
			servingMappings[tcID] = merged
			assignedMocks += addedForTest
			assignedTests++
		}
	}

	if assignedMocks > 0 && r.logger != nil {
		r.logger.Info("assigned recordings without timestamps from mappings.yaml",
			zap.String("testSetID", testSetID),
			zap.Int("timelessMocks", assignedMocks),
			zap.Int("tests", assignedTests))
	}
	return servingMappings
}

// promoteTimelessStartupToWorker appends stored timeless data-plane recordings
// listed under startup: in mappings.yaml (and not already owned by a test or
// listed in workerScope) into workerScope with Place "" and Optional true so a
// boot recording repeated inside a test remains reachable under window-derived
// ownership (where promoteSyncStartupPool does not run).
func promoteTimelessStartupToWorker(
	servingMappings map[string][]models.MockEntry,
	workerScope []models.MockEntry,
	startupMockNames []string,
	stored ...[]*models.Mock,
) []models.MockEntry {
	if len(startupMockNames) == 0 {
		return workerScope
	}
	startupSet := make(map[string]bool, len(startupMockNames))
	for _, n := range startupMockNames {
		if n != "" {
			startupSet[n] = true
		}
	}
	if len(startupSet) == 0 {
		return workerScope
	}
	ownedOrWorker := make(map[string]bool, len(workerScope))
	for _, e := range workerScope {
		if e.Name != "" {
			ownedOrWorker[e.Name] = true
		}
	}
	for _, entries := range servingMappings {
		for _, e := range entries {
			if e.Name != "" {
				ownedOrWorker[e.Name] = true
			}
		}
	}
	seen := make(map[string]bool, len(startupSet))
	for _, list := range stored {
		for _, mk := range list {
			if mk == nil || mk.Name == "" || !startupSet[mk.Name] || ownedOrWorker[mk.Name] || seen[mk.Name] {
				continue
			}
			seen[mk.Name] = true
			wm := models.NewWindowedMock(mk)
			if !wm.TestMock || !wm.At.IsZero() || !wm.Place.IsZero() || mk.IsAsync() || mk.ServedAsSessionCall() {
				continue
			}
			workerScope = append(workerScope, models.MockEntry{
				Name:     mk.Name,
				Kind:     string(mk.Kind),
				Place:    "",
				Optional: true,
			})
		}
	}
	return workerScope
}

// planTimelessPoolCandidates attaches unowned data-plane recordings without
// timestamps as non-required in-order candidates (models.ExactServing.Concurrent)
// when ALL data-plane recordings of the set lack timestamps (unless recorded
// with s12 routing where mappings.yaml is authoritative). When mappings.yaml
// lists non-empty entries for some tests (under any source: keploy test,
// keploy record, or omitted source), only tests without non-empty mapped
// entries receive the unowned pool candidates, while listed tests keep their
// exact mapped mocks. When only some recordings lack timestamps and no
// mappings.yaml assigns them, those recordings stay outside every test while
// timed ones stay on windows.
func (r *Replayer) planTimelessPoolCandidates(
	testSetID string,
	excluded map[string]bool,
	fromWindows bool,
	recordedWith []string,
	servingMappings map[string][]models.MockEntry,
	fileMappings map[string][]models.MockEntry,
	skipped []models.WindowedMock,
	stored ...[]*models.Mock,
) {
	if r.exact == nil || !r.agentServesConcurrent() {
		return
	}
	if !fromWindows && slices.Contains(recordedWith, models.RecordedWithS12Routing) {
		return
	}
	hasTimed := false
	for _, w := range skipped {
		if w.TestMock && (!w.At.IsZero() || !w.Place.IsZero()) {
			hasTimed = true
			break
		}
	}

	poolSet := make(map[string]bool, len(r.exact.pool))
	for _, n := range r.exact.pool {
		poolSet[n] = true
	}
	if len(poolSet) == 0 {
		return
	}

	type timelessItem struct {
		name string
		seq  int
	}
	seen := make(map[string]bool, len(poolSet))
	cands := make([]timelessItem, 0, len(poolSet))
	seq := 0
	for _, list := range stored {
		for _, mk := range list {
			if mk == nil || mk.Name == "" || seen[mk.Name] {
				continue
			}
			seen[mk.Name] = true
			wm := models.NewWindowedMock(mk)
			if !wm.TestMock {
				continue
			}
			if !wm.At.IsZero() || !wm.Place.IsZero() {
				hasTimed = true
				continue
			}
			if !poolSet[mk.Name] || excluded[mk.Name] || wm.Idle {
				continue
			}
			cands = append(cands, timelessItem{name: mk.Name, seq: seq})
			seq++
		}
	}
	if len(cands) == 0 {
		return
	}

	sort.SliceStable(cands, func(i, j int) bool {
		if c := models.CompareRecordedNumbers(cands[i].name, cands[j].name); c != 0 {
			return c < 0
		}
		return cands[i].seq < cands[j].seq
	})

	names := make([]string, len(cands))
	for i, c := range cands {
		names[i] = c.name
	}
	if hasTimed {
		// At least one data-plane recording has a timestamp or answer
		// placement; partial timeless recordings without mappings.yaml stay
		// outside tests, with one notice per set naming them and the way out.
		if r.logger != nil {
			const maxNoticeNames = 10
			shown := names
			omitted := 0
			if len(shown) > maxNoticeNames {
				omitted = len(shown) - maxNoticeNames
				shown = shown[:maxNoticeNames]
			}
			fields := []zap.Field{
				zap.String("testSetID", testSetID),
				zap.Int("timelessMocks", len(names)),
				zap.Strings("recordings", shown),
				zap.String("next_step", "list them in mappings.yaml"),
			}
			if omitted > 0 {
				fields = append(fields, zap.Int("omittedRecordings", omitted))
			}
			r.logger.Warn("recordings without timestamps in a partly timed set are kept outside tests; list them in mappings.yaml to serve them to specific tests",
				fields...)
		}
		return
	}
	var excludedTests map[string]bool
	markMapped := func(m map[string][]models.MockEntry) {
		for tcID, entries := range m {
			if tcID == "" || len(entries) == 0 {
				continue
			}
			hasStored := false
			for _, e := range entries {
				if e.Name != "" && seen[e.Name] {
					hasStored = true
					break
				}
			}
			if !hasStored {
				continue
			}
			if excludedTests == nil {
				excludedTests = make(map[string]bool, len(m))
			}
			excludedTests[tcID] = true
		}
	}
	markMapped(fileMappings)
	markMapped(servingMappings)
	r.exact.timelessCands = names
	r.exact.timelessExcludedTests = excludedTests
	r.exact.ownsTestMocks = true
	if r.logger != nil {
		r.logger.Info("serving unowned recordings without timestamps as in-order candidates across unlisted tests because the set has no timestamps",
			zap.String("testSetID", testSetID),
			zap.Int("timelessMocks", len(names)),
			zap.Int("listedTestsExcluded", len(excludedTests)))
	}
}
