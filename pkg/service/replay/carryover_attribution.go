package replay

import (
	"slices"
	"sort"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// carryOverAttribution decides where a mock consumed outside its own test
// window belongs. The agent flags such a consume MockState.CarryOver: a
// registered kind's carry-over mock (a SEND the app published while handling a
// server push), or its per-test mock consumed late through MarkMockAsUsed (the
// push itself, delivered after its window). See models.RegisterCarryOver.
//
// Such a mock belongs to the test whose recorded window releases its recorded
// time (models.WindowSchedule, the same rule the agent paces with), not to the
// test that happened to be running when the application got to it. Two
// consequences, both applied only to flagged mocks, so nothing else changes:
//
//   - Prune: consumed outside its own window, it is kept whatever the running
//     test's verdict, as the startup mocks consumed before the first test are.
//     Otherwise, under PreserveFailedMocks=false, a push delivered during a
//     failing test would be deleted from the recording although the app used
//     it. One never consumed is pruned by the normal rule.
//   - Mappings: it is mapped to its own window's test, where a mapping-mode
//     replay loads it (the carry-over tier keeps it reachable after that);
//     before every window, to the startup section. The window filter that
//     drops out-of-window mocks from the running test's list would otherwise
//     leave it mapped nowhere.
//
// A flagged mock consumed before the set's first test is not attributed
// here: RunTestSet keeps it and maps it to the startup section, whatever its
// window (splitCarriedConsumed). An unflagged per-test mock the app's startup
// asked for (requested before the set's first test) is the startup section's,
// whichever drain caught it (bootBand), unless that drain is the test whose
// window its answer came in: that test's window filter keeps it there.
type carryOverAttribution struct {
	sched *models.WindowSchedule
	// mapped holds the tests whose consumed mocks this run has already put in
	// the mapping. A mock is mapped to its own test only if that test is one of
	// them: an entry for a test this run did not map would replace that test's
	// recorded mapping with this one mock.
	mapped map[string]struct{}
	// consumedSome holds the tests mapConsumed was given at least one
	// consumed mock for that is their own: not the startup section's, and not
	// a flagged mock another test owns by the release rule. In any call (a
	// RetryPassing cycle calls it again): a test once in it stays.
	consumedSome map[string]struct{}
	// caughtOthers holds the tests mapConsumed was given a flagged mock for
	// that another test owns by the release rule (a carry-over the running
	// test's drain caught), in any call. A mapped test in neither set
	// consumed nothing but startup traffic, if anything (consumedNothing).
	caughtOthers map[string]struct{}
	// early holds, by owning test, the flagged mocks consumed while that test
	// was not mapped yet: a carry-over SEND the app published before its own
	// test ran (the lookahead lets it land up to a few windows early). They
	// are added to the owner's entry when the owner is mapped, and to none if
	// it never is.
	early map[string][]models.MockState
	// bootEnd is the set's first recorded test's start
	// (firstRecordedTestStart): a mock requested before it is the app's
	// startup traffic (bootBand). The agent stages the startup band by it,
	// or by an earlier cutoff when the replay reports the first test deleted
	// (recordedSetShape); a mock between the two is listed, never staged.
	bootEnd time.Time
	// bootListed: the startup section lists startup traffic of the app's
	// (bootBand), which it writes in recorded order (sortByRecordedTime).
	bootListed bool
	// isIdleWorker reports whether a mock name is an idle worker-scope answer
	// (exactPlan.idle / models.IsIdleAnswer: empty Kafka Fetch polls, empty
	// SQS polls). Idle worker answers belong to no test window, so catching
	// one in a test's drain must not mark that test as having consumed an
	// unattributable test-owned mock (consumedSome), while leaving all
	// attribution (bootBand, carry-over, non-idle worker mocks) unchanged.
	isIdleWorker func(name string) bool
}

func newCarryOverAttribution(testCases []*models.TestCase) *carryOverAttribution {
	return &carryOverAttribution{
		sched:        models.NewWindowSchedule(recordedTestWindows(testCases)),
		mapped:       make(map[string]struct{}),
		consumedSome: make(map[string]struct{}),
		caughtOthers: make(map[string]struct{}),
		early:        make(map[string][]models.MockState),
		bootEnd:      firstRecordedTestStart(testCases),
	}
}

// consumedNothing names the tests whose consumption mapConsumed was given and
// that consumed nothing, or only the startup section's mocks: no mock of
// their own, and no flagged mock another test owns. Only these may get an
// entry with no mock (addConsumedNothingEntries). A test whose drain caught
// only startup traffic (a boot consumer still fetching, a flagged mock
// released before the first test) is one: the section, in the same file,
// lists those mocks, and a replay that loads by name serves them to every
// test. A test that consumed an unflagged mock its window filter dropped (one
// recorded in another test's window, or in none) keeps what record gave it,
// as before; so does one that caught another test's flagged mock
// (caughtOnlyOthers).
func (a *carryOverAttribution) consumedNothing() map[string]struct{} {
	out := make(map[string]struct{}, len(a.mapped))
	for id := range a.mapped {
		_, some := a.consumedSome[id]
		_, others := a.caughtOthers[id]
		if !some && !others {
			out[id] = struct{}{}
		}
	}
	return out
}

// caughtOnlyOthers names the mapped tests whose every consumed mock was the
// startup section's or a flagged mock another test owns, at least one of them
// the latter: a carry-over (a pushed message, a send the app published early
// or late) the test's drain caught, which the release rule gives to the test
// whose window recorded it. Its owner's entry lists it, as it always has. The
// run did not establish what the catching test itself needs, so it gets no
// entry: a file that exists keeps its recorded one, and a new file is created
// without one, as before (RunTestSet does not hold the file for it).
func (a *carryOverAttribution) caughtOnlyOthers() map[string]struct{} {
	out := make(map[string]struct{}, len(a.caughtOthers))
	for id := range a.caughtOthers {
		if _, some := a.consumedSome[id]; !some {
			out[id] = struct{}{}
		}
	}
	return out
}

// bootBand is the per-test mocks of consumed, caught by the drain of the
// running test, that the app's startup asked for and that the startup section
// must list whatever their lifetime, as it lists the reusable ones: a boot
// consumer's fetches (bootBandOf). A replay that loads by name (a
// mapping-mode test, a fetch of the mapped mocks alone) reaches no other: the
// window filter maps such a mock to no test, and nothing re-stages it by its
// recorded time.
func (a *carryOverAttribution) bootBand(consumed []models.MockState, running string) []models.MockState {
	if a == nil {
		return nil
	}
	return bootBandOf(consumed, a.sched, a.bootEnd, running)
}

// bootBandOf is the per-test mocks of consumed the app's startup asked for
// (requested before bootEnd, the set's first recorded test's start; not
// reusable, not flagged carry-over, not DNS) that the drain that caught them
// does not own. drain is the test whose drain this is, "" for the set's setup
// drain before any test. A replay answers such a fetch as soon as the app asks
// for it, whenever its answer came at record, so the drain that caught it is
// when a replay asks for it: the startup section's, unless the drain is the
// test whose window its answer came in, whose window filter keeps it in that
// test's list. Listing it under that test from another drain would expect the
// test to consume what a replay serves before it. Nothing when bootEnd is zero.
//
// Left out:
//   - the reusable tiers, as before (the window filter keeps them in each
//     test's list);
//   - a per-test mock recorded inside a test's window and consumed before
//     the first test (a readiness gate's). It is its test's. The startup
//     band is staged by recorded time (DiskMocks.LoadBefore), so listing it
//     there would not serve it at boot either, and it would drop it from its
//     test's report (dropStartupMockInfos, report-only).
func bootBandOf(consumed []models.MockState, sched *models.WindowSchedule, bootEnd time.Time, drain string) []models.MockState {
	if bootEnd.IsZero() {
		return nil
	}
	var out []models.MockState
	for _, st := range consumed {
		if !bootAsked(st, bootEnd) {
			continue
		}
		if drain != "" && answerOwner(st, sched) == drain {
			continue
		}
		out = append(out, st)
	}
	return out
}

// withoutStartupTraffic is what running consumed less the app's startup
// traffic: what the mapping's startup section lists (startupNames) and the
// boot band of running's drain (bootBand). A streaming test's mismatch
// compares what it consumed with its own entry, and startup traffic it
// consumed (a boot consumer still catching up, which the startup section's
// names, merged into its load, let it reach) is no other test's: it is no
// divergence of its mapping, as the regular path drops startup names from both
// sides (dropStartupMockInfos). Without that, a wrong answer was demoted to
// OBSOLETE for it. consumed itself when there is nothing to drop.
func (a *carryOverAttribution) withoutStartupTraffic(consumed []models.MockState, startupNames []string, running string) []models.MockState {
	return a.withoutStartupTrafficSet(consumed, buildStartupMockNameSet(startupNames), running)
}

// withoutStartupTrafficSet is the pre-indexed counterpart of
// withoutStartupTraffic, reusing a test-set-scoped startup name set built once
// via buildStartupMockNameSet instead of allocating a full startup map on every
// streaming test case.
func (a *carryOverAttribution) withoutStartupTrafficSet(consumed []models.MockState, startup map[string]struct{}, running string) []models.MockState {
	bootBand := a.bootBand(consumed, running)
	if len(startup) == 0 && len(bootBand) == 0 {
		return consumed
	}
	var bootDrop map[string]struct{}
	if len(bootBand) > 0 {
		bootDrop = make(map[string]struct{}, len(bootBand))
		for _, st := range bootBand {
			bootDrop[st.Name] = struct{}{}
		}
	}
	out := make([]models.MockState, 0, len(consumed))
	for _, st := range consumed {
		if _, isStartup := startup[st.Name]; isStartup {
			continue
		}
		if _, isBoot := bootDrop[st.Name]; isBoot {
			continue
		}
		out = append(out, st)
	}
	return out
}

// sortByRecordedTime orders entries by recorded request time, stably (an
// entry without one first, as recorded).
func sortByRecordedTime(entries []models.MockEntry) {
	at := func(e models.MockEntry) time.Time {
		t, _ := models.ParseMockTimestamp(e.ReqTimestampMock)
		return t
	}
	sort.SliceStable(entries, func(i, j int) bool { return at(entries[i]).Before(at(entries[j])) })
}

// bootAsked reports whether st is a per-test mock the app's startup asked
// for: placed before bootEnd (requested, or answered for a mock placed at its
// answer, MockState.AnswerPlaced), not reusable, not flagged carry-over, not
// DNS.
func bootAsked(st models.MockState, bootEnd time.Time) bool {
	if isReusableTierState(st) || st.CarryOver || strings.EqualFold(string(st.Kind), string(models.DNS)) || st.ReqTimestampMock == "" {
		return false
	}
	placed := st.ReqTimestampMock
	if st.AnswerPlaced && st.ResTimestampMock != "" {
		placed = st.ResTimestampMock
	}
	at, err := models.ParseMockTimestamp(placed)
	return err == nil && !at.IsZero() && at.Before(bootEnd)
}

// answerOwner is the test of the earliest recorded window st's answer came in,
// "" for none.
func answerOwner(st models.MockState, sched *models.WindowSchedule) string {
	res, err := models.ParseMockTimestamp(st.ResTimestampMock)
	if err != nil || res.IsZero() {
		return ""
	}
	if idx := sched.IndexOf(res); idx >= 0 {
		return sched.Window(idx).TestCase
	}
	return ""
}

// releaseIndex is the recorded window st belongs to (-1: before every window).
// ok is false when st is not flagged, has no usable timestamp, or there are no
// windows.
func (a *carryOverAttribution) releaseIndex(st models.MockState) (int, bool) {
	if a == nil || !st.CarryOver || a.sched.Len() == 0 || st.ReqTimestampMock == "" {
		return 0, false
	}
	placed := st.ReqTimestampMock // a mock placed at its answer, by its answer
	if st.AnswerPlaced && st.ResTimestampMock != "" {
		placed = st.ResTimestampMock
	}
	t, err := models.ParseMockTimestamp(placed)
	if err != nil || t.IsZero() {
		return 0, false
	}
	return a.sched.ReleaseIndex(t), true
}

// consumedOutsideOwnWindow reports whether the running test consumed st
// outside st's own window: flagged, and owned by another test or by the
// startup band. A flagged mock whose owner cannot be told counts as outside:
// the agent saw it consumed outside the running window, and keeping it is the
// safe side of a prune.
func (a *carryOverAttribution) consumedOutsideOwnWindow(st models.MockState, running string) bool {
	if !st.CarryOver {
		return false
	}
	idx, ok := a.releaseIndex(st)
	if !ok || idx < 0 {
		return true
	}
	return a.sched.Window(idx).TestCase != running
}

// keepWhateverTheVerdict adds to passing every mock the running test consumed
// outside that mock's own window, and every mock its drain credits to an
// earlier test (creditedElsewhere): that test's consumption, which the
// running test's verdict does not judge. Call it for every test, passed or not.
func (a *carryOverAttribution) keepWhateverTheVerdict(passing map[string]models.MockState, running string, consumed []models.MockState) {
	for _, st := range consumed {
		if a.consumedOutsideOwnWindow(st, running) || creditedElsewhere(st, running) {
			passing[st.Name] = st
		}
	}
}

// creditedElsewhere reports whether st, in the drain of the test running, is
// credited to another test's call (MockState.CreditTo: the agent's window
// reclaim moved that test's credit to it).
func creditedElsewhere(st models.MockState, running string) bool {
	return st.CreditTo != "" && st.CreditTo != running
}

// recredit applies a window reclaim's credits (MockState.CreditTo), each to
// the entry of the test it names: the mock takes the place of the recording
// that test was credited with (CreditReplaces), so each recording is listed
// for one call and each call lists one. An entry that does not list that
// recording gets the mock added; a test not mapped yet gets it when it is
// (early), as a flagged mock's owner does.
func (a *carryOverAttribution) recredit(mapping *models.Mapping, credits []models.MockState) {
	for _, st := range credits {
		if _, mapped := a.mapped[st.CreditTo]; !mapped {
			a.early[st.CreditTo] = append(a.early[st.CreditTo], st)
			continue
		}
		if !replaceMockEntry(mapping, st.CreditTo, st.CreditReplaces, mockEntryOf(st)) {
			upsertActualTestMockMapping(mapping, st.CreditTo, []models.MockState{st}, time.Time{}, time.Time{})
		}
	}
}

// replaceMockEntry puts entry in the place of the mock named old in test's
// entry of mapping, and reports whether test's entry lists entry after it: an
// entry that lists it already (a credit a retry cycle applied before) drops
// old and keeps its one listing. It reports false when the entry lists
// neither, or there is no entry for test.
func replaceMockEntry(mapping *models.Mapping, test, old string, entry models.MockEntry) bool {
	for i := range mapping.TestCases {
		tc := &mapping.TestCases[i]
		if tc.ID != test {
			continue
		}
		at := slices.IndexFunc(tc.Mocks, func(e models.MockEntry) bool { return e.Name == old })
		listed := slices.ContainsFunc(tc.Mocks, func(e models.MockEntry) bool { return e.Name == entry.Name })
		switch {
		case at >= 0 && listed:
			tc.Mocks = slices.Delete(tc.Mocks, at, at+1)
		case at >= 0:
			tc.Mocks[at] = entry
		case !listed:
			return false
		}
		return true
	}
	return false
}

// mapConsumed records what the running test consumed: its own mocks through
// upsertActualTestMockMapping's window filter, as before, and each flagged
// mock under the test (or startup section) it belongs to, unfiltered. A
// flagged mock whose test is not mapped yet is held for that test (early) and
// added when it is mapped. A mock the edge rule gave the running test's window
// (MockState.EdgeOwned), which its recorded window does not hold, is listed
// under it unfiltered too; and a window reclaim's credits to earlier tests
// (MockState.CreditTo) go to those tests' entries (recredit).
func (a *carryOverAttribution) mapConsumed(mapping *models.Mapping, running string, tcReq, tcResp time.Time, consumed []models.MockState) {
	if mapping == nil || running == "" {
		return
	}
	a.mapped[running] = struct{}{}
	own := make([]models.MockState, 0, len(consumed))
	var startup, edge, credits []models.MockState
	byOwner := map[int][]models.MockState{}
	// othersFlagged counts the flagged mocks of consumed that another test
	// owns by the release rule, and the mocks credited to another test's
	// call: theirs, not the running test's consumption.
	othersFlagged := 0
	for _, st := range consumed {
		if st.ReadThrough {
			// Read-through mocks are reusable session-scoped cache warmers,
			// never owned by a single test in mappings.yaml.
			startup = append(startup, st)
			continue
		}
		if creditedElsewhere(st, running) {
			credits = append(credits, st)
			othersFlagged++
			continue
		}
		idx, ok := a.releaseIndex(st)
		switch {
		case !ok && st.EdgeOwned:
			edge = append(edge, st)
		case !ok:
			own = append(own, st)
		case idx < 0:
			startup = append(startup, st)
		default:
			owner := a.sched.Window(idx).TestCase
			if owner != running {
				othersFlagged++
			}
			if _, mapped := a.mapped[owner]; !mapped {
				// Its test is not in the mappings yet: hold it for that test,
				// and leave it to the running test's window filter as well,
				// which is what happened before when its test is never mapped
				// this run (not selected, or not run).
				a.early[owner] = append(a.early[owner], st)
				own = append(own, st)
				continue
			}
			byOwner[idx] = append(byOwner[idx], st)
		}
	}
	// A startup mock the running test's drain caught (a boot consumer still
	// fetching what the app's startup was recorded fetching) is the startup
	// section's, unless its answer came in the running test's window: the
	// window filter below keeps that one in the test's list.
	var inBoot map[string]bool
	if boot := a.bootBand(own, running); len(boot) > 0 {
		startup = append(startup, boot...)
		a.bootListed = true
		inBoot = make(map[string]bool, len(boot))
		for _, st := range boot {
			inBoot[st.Name] = true
		}
	}
	// startup, unlisted idle worker polls (models.IsIdleAnswer), and the
	// flagged mocks other tests own are parts of consumed, apart, each mock
	// once (bootBand takes no flagged mock): a consumed mock outside all three
	// is the running test's own (consumedNothing).
	idleWorkerUnlisted := 0
	if a.isIdleWorker != nil {
		for _, st := range own {
			if a.isIdleWorker(st.Name) && !st.CarryOver && !inBoot[st.Name] {
				idleWorkerUnlisted++
			}
		}
	}
	if len(consumed) > len(startup)+othersFlagged+idleWorkerUnlisted {
		a.consumedSome[running] = struct{}{}
	}
	if othersFlagged > 0 {
		a.caughtOthers[running] = struct{}{}
	}
	upsertActualTestMockMapping(mapping, running, own, tcReq, tcResp)
	// Zero window: no filter. The edge rule gave these to the running test,
	// placed just outside every recorded window.
	if len(edge) > 0 {
		upsertActualTestMockMapping(mapping, running, edge, time.Time{}, time.Time{})
	}
	a.recredit(mapping, credits)
	// A call in flight when the running test began (sent in the gap before
	// it, answered after it ended) is its own, though the window filter
	// above drops it: no request or response time of it is in the window.
	if late := a.inFlightAnsweredLate(own, tcReq, tcResp); len(late) > 0 {
		upsertActualTestMockMapping(mapping, running, late, time.Time{}, time.Time{})
	}
	if held := a.early[running]; len(held) > 0 {
		delete(a.early, running)
		var heldOwn, heldCredits []models.MockState
		for _, st := range held {
			if st.CreditTo != "" {
				heldCredits = append(heldCredits, st)
			} else {
				heldOwn = append(heldOwn, st)
			}
		}
		// Zero window: no filter. These are the running test's own by the
		// release rule, consumed while an earlier test ran.
		upsertActualTestMockMapping(mapping, running, heldOwn, time.Time{}, time.Time{})
		// A reclaim's credits to the running test, made while an earlier
		// test ran: each takes the place of the recording the running
		// test's own drain, mapped above, lists (recredit).
		a.recredit(mapping, heldCredits)
	}
	owners := make([]int, 0, len(byOwner))
	for idx := range byOwner {
		owners = append(owners, idx)
	}
	sort.Ints(owners)
	for _, idx := range owners {
		// Zero window: no filter. The mock is its owner's by the release
		// rule, including one recorded in the gap after the owner's window.
		upsertActualTestMockMapping(mapping, a.sched.Window(idx).TestCase, byOwner[idx], time.Time{}, time.Time{})
	}
	addStartupMocks(mapping, startup)
}

// mapDrained attributes, by the release rule, the flagged mocks of a drain no
// test's mapping reads (a connection reset's check, the set's end): each goes
// to the entry of the test whose window recorded it, or, that test not mapped
// yet, is held for it (early), as mapConsumed does with a test's own drain.
// So a test whose carry-over (a publish it made after it answered, a send it
// made early) landed in such a drain consumed it all the same, and is not
// taken for one that consumed nothing. A mock its owner's entry already lists
// is not listed again. A window reclaim's credits go to the tests they name
// (recredit) and into passing, the prune's keep set. Every other mock of the
// drain is left out of the mapping, as before.
func (a *carryOverAttribution) mapDrained(mapping *models.Mapping, passing map[string]models.MockState, consumed []models.MockState) {
	if a == nil || mapping == nil {
		return
	}
	// A window reclaim's credits name their test (recredit), whichever drain
	// caught them, and are kept whatever any verdict says: each is the
	// credited test's consumption, which this drain's test (none, or one whose
	// request failed) does not judge. Kept here, with the mapping, so no drain
	// a mapping lists a credit from leaves the prune to delete it.
	var credits []models.MockState
	for _, st := range consumed {
		if st.CreditTo != "" {
			credits = append(credits, st)
			if passing != nil {
				passing[st.Name] = st
			}
		}
	}
	a.recredit(mapping, credits)
	listed := map[string]map[string]bool{}
	for _, tc := range mapping.TestCases {
		for _, m := range tc.Mocks {
			if listed[tc.ID] == nil {
				listed[tc.ID] = map[string]bool{}
			}
			listed[tc.ID][m.Name] = true
		}
	}
	byOwner := map[int][]models.MockState{}
	for _, st := range consumed {
		if st.CreditTo != "" {
			// Its test's by the credit, above, not by the release rule.
			continue
		}
		idx, ok := a.releaseIndex(st)
		if !ok || idx < 0 {
			continue
		}
		owner := a.sched.Window(idx).TestCase
		if _, mapped := a.mapped[owner]; !mapped {
			a.early[owner] = append(a.early[owner], st)
			continue
		}
		if listed[owner][st.Name] {
			continue
		}
		if listed[owner] == nil {
			listed[owner] = map[string]bool{}
		}
		listed[owner][st.Name] = true
		byOwner[idx] = append(byOwner[idx], st)
	}
	owners := make([]int, 0, len(byOwner))
	for idx := range byOwner {
		owners = append(owners, idx)
	}
	sort.Ints(owners)
	for _, idx := range owners {
		upsertActualTestMockMapping(mapping, a.sched.Window(idx).TestCase, byOwner[idx], time.Time{}, time.Time{})
	}
}

// unattributedCarryOverOwners names the tests whose recording holds a
// carry-over mock (mockDisplayInfo.carryOver) that the run attributed to no one:
// mapping, as this run builds it, lists it in no test's entry and not in the
// startup section. A read that took it does not count unless it placed it: a
// publish consumed while its own window was the agent's current one comes
// unflagged, and a later test's window filter, or the read at the set's end,
// places it nowhere. Each is named under the test the release rule gives its
// place to (its window, or the gap after it); one placed before every window
// is the startup section's, set-level, and names no test.
func (a *carryOverAttribution) unattributedCarryOverOwners(lookup map[string]mockDisplayInfo, mapping *models.Mapping) map[string]struct{} {
	out := map[string]struct{}{}
	if a == nil || a.sched.Len() == 0 || mapping == nil {
		return out
	}
	listed := map[string]bool{}
	for _, tc := range mapping.TestCases {
		for _, m := range tc.Mocks {
			listed[m.Name] = true
		}
	}
	for _, m := range mapping.Startup {
		listed[m.Name] = true
	}
	for name, info := range lookup {
		if !info.carryOver || info.place.IsZero() || listed[name] {
			continue
		}
		if idx := a.sched.ReleaseIndex(info.place); idx >= 0 {
			out[a.sched.Window(idx).TestCase] = struct{}{}
		}
	}
	return out
}

// inFlightAnsweredLate is the unflagged per-test mocks of consumed that were in
// flight when the test of window [tcReq, tcResp] began (models.WindowSchedule.
// InFlightInto) and answered after it ended: the test's own, which the window
// filter drops. One answered within the window the filter keeps, as it keeps
// every DNS, session and connection mock (upsertActualTestMockMapping), so
// none of those is listed twice. A connection failure is no test's but its
// own window's (models.InFlightEligible).
func (a *carryOverAttribution) inFlightAnsweredLate(consumed []models.MockState, tcReq, tcResp time.Time) []models.MockState {
	if a == nil || a.sched.Len() == 0 || tcReq.IsZero() || tcResp.IsZero() {
		return nil
	}
	var out []models.MockState
	for _, st := range consumed {
		// A mock placed at its answer (MockState.AnswerPlaced) is its
		// answer's window's, wherever it was sent: the in-flight rule is not
		// its own (models.InFlightEligible).
		if st.CarryOver || st.AnswerPlaced || st.ReqTimestampMock == "" || st.ResTimestampMock == "" {
			continue
		}
		if st.Lifetime != models.LifetimePerTest || strings.EqualFold(string(st.Kind), string(models.DNS)) || models.WindowBound(st.Kind) {
			continue
		}
		req, rerr := models.ParseMockTimestamp(st.ReqTimestampMock)
		res, serr := models.ParseMockTimestamp(st.ResTimestampMock)
		if rerr != nil || serr != nil {
			continue
		}
		if res.After(tcResp) && a.sched.InFlightInto(req, res, tcReq) {
			out = append(out, st)
		}
	}
	return out
}

// addStartupMocks appends to the startup section the mocks it does not list yet.
func addStartupMocks(mapping *models.Mapping, consumed []models.MockState) {
	if len(consumed) == 0 {
		return
	}
	have := make(map[string]struct{}, len(mapping.Startup))
	for _, e := range mapping.Startup {
		have[e.Name] = struct{}{}
	}
	var add []models.MockState
	for _, st := range consumed {
		if _, dup := have[st.Name]; dup || st.Name == "" {
			continue
		}
		have[st.Name] = struct{}{}
		add = append(add, st)
	}
	if len(add) == 0 {
		return
	}
	existing := mapping.Startup
	setStartupMocks(mapping, add)
	mapping.Startup = append(existing, mapping.Startup...)
}
