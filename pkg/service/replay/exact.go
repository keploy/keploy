package replay

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// Ownership and exact consumption for keploy test, under the proven switch
// (design v14 §5.2): the replay hands the agent what each test case
// owns, and the agent serves each test case exactly its own mocks, each at
// most once and in recorded order, through the proxy's exact serving.
//
//   - A test case owns the mocks its mapping lists (the agent keeps the
//     data-plane ones). A test case the mapping omits, or lists with none,
//     owns none, and so does every test case of an all-empty mapping: a call
//     it makes is a miss. When disableMapping is set, mappings.yaml is
//     ignored and ownership is derived from test windows instead.
//   - A set with no mappings.yaml (a recording made without the switch), an
//     unreadable mappings.yaml (logged once with its file name and error), or
//     one keploy test wrote from what a replay consumed rather than keploy
//     record (models.MappingSourceKeployTest, rejecting only its test entries
//     while keeping worker: and non-window-owned startup: entries), owns what
//     its test windows held: each test case the test mocks recorded inside
//     its own window, derived as keploy record derives mappings.yaml
//     (windowOwnership, models.DeriveWindowMappings), documents this keploy
//     cannot read included.
//   - The mocks the mapping's worker scope lists (models.Mapping.Worker; with
//     no mappings.yaml, the test mocks recorded outside every window) are the
//     set's own, owned by no test case: each answers from its place in the
//     set's run on (models.MockEntry.Place), whether a test case is open or
//     not, after the open test case's own, at most one request in the set's
//     staging (D1, D2).
//   - Every other mock no test case lists is the set's pool. It answers
//     between test cases, beside the protocol-phase mocks, with reuse or
//     cursor-saturate as recorded.
//   - The set is staged on the agent once; a test case's call opens it, and
//     the call after its consumption is read serves the pool again.
//   - The replay never writes mappings.yaml: only record does.

const (
	exactFlagIdle uint8 = 1 << iota
	exactFlagOptional
	exactFlagUnheld
	exactFlagAnswerPlaced
)

// exactPlan is the set's exact serving: what each test case owns, and the
// set's pool.
type exactPlan struct {
	// learnEnded: the set's learn step has ended (endLearning), and every
	// filter the plan sends says so (models.MockFilterParams.LearnEnded).
	learnEnded bool
	owned      map[string][]string
	// lazyMu guards the lazily populated read-only lookup caches (ownedSet,
	// workerSet, workerSetLen, stagedCache, stagedCacheLen) so both the main
	// replay driver goroutine and any concurrent drain/parallel-test reader
	// remain race-free under go test -race.
	lazyMu sync.RWMutex
	// ownedSet is lazily populated on demand for large per-test ownership lists
	// (or directly set by unit tests); newExactPlanWithExcluded leaves it nil
	// to avoid duplicating every owned mock name across tests.
	ownedSet map[string]map[string]bool
	// windowOverlap marks tests whose recorded window contains a recording
	// owned by another test (computed once per set from recorded windows when
	// mappings.yaml carries no explicit concurrency groups, e.g. agent-streamed
	// cluster recordings).
	windowOverlap map[string]bool
	// piiRelaxed tracks which tests in this set were served an answer carrying
	// PII-masked values (MockState.PIIMaskedRelaxed). Once a test receives a
	// masked answer, the counterpart verdict does not turn later calls of that
	// test red; those calls stay listed in the report.
	piiRelaxedMu sync.RWMutex
	piiRelaxed   map[string]bool
	// uncertainMu guards per-test uncertain-answer and date-choice notices
	// collected across every drain (including late answers, parallel tests,
	// and shared recordings serving multiple tests), mirroring piiRelaxed.
	uncertainMu      sync.RWMutex
	uncertainNotices map[string][]models.UncertainAnswerNotice
	uncertainCounts  map[string]int
	// onDiskMySQLPreparedResolved records that resolveOnDiskMySQLPreparedCallKeysCtx
	// has already run once for this test set so missed tests never re-scan
	// on-disk MySQL payloads repeatedly.
	onDiskMySQLPreparedResolved bool
	// callKeyCache caches computed canonical call keys per recording name for
	// this test set (including "" when no key can be extracted) so on-disk
	// recordings are decoded at most once across all refused calls in the set.
	callKeyCache map[string]string
	pool         []string
	// worker is the set's worker scope (models.Mapping.Worker): the mocks of
	// it the agent holds, in recorded order, each with its place. The
	// staging call hands it to the agent, which serves each from its place
	// on.
	// worker names the worker-scope mocks of the set; workerSet indexes their
	// names for O(1) lookup by isWorker (guarded by lazyMu).
	worker         []models.MockEntry
	workerSet      map[string]struct{}
	workerSetLen   int
	stagedCache    []models.MockEntry
	stagedCacheLen int
	// mockFlags packs per-mock boolean flags (exactFlagIdle, exactFlagOptional,
	// exactFlagUnheld, exactFlagAnswerPlaced) into a single map instead of four
	// separate map[string]bool allocations. unheld stays nil in production (set
	// only by unit test literals).
	mockFlags   map[string]uint8
	unheld      map[string]bool
	unheldCount int
	// promotedGap names between-test gap mocks promoted from p.pool into
	// p.worker by promoteSyncStartupPool so they can answer inside tests during
	// replay without being artificially pinned against --remove-unused-mocks
	// pruning when unconsumed.
	promotedGap map[string]bool
	// begun names the test cases of the set's run that have begun: the
	// worker-scope mocks placed after one of them are due by the set's end.
	// One placed after a test case the run passed over without beginning it
	// (order) is served if made, never due: its call may be the skipped test
	// case's own doing.
	begun map[string]bool
	// order is every test case of the set in the order the run takes them up
	// (passOrder), those it will not open among them. The staging hands it to
	// the agent (models.ExactServing.Order) when the worker scope places a
	// mock after a test case: the agent reaches that place once the run
	// passes its test case, whether it ran or was skipped.
	order []string
	// mainPass is how many test cases of order, from its start, the set's
	// main loop takes up: those before the streaming ones (passOrder).
	mainPass int
	// rewinds: the retry cycles the set's consumed history was rewound for
	// (rewindConsumedForRetryCycle), and every filter the plan sends carries
	// it (models.MockFilterParams.ConsumedRewinds), as the windows' filters
	// carry their history's: the agent starts a new pass over the set at a
	// retry cycle's first filter.
	rewinds uint64
	// ordered says the staging handed the agent order (stagedOrder), and
	// passed how many of order, from its start, the replay has told the
	// agent the run passed as a pass of it ended (passExactRun).
	ordered bool
	passed  int
	// bootSeen: keploy started the set's application for this set, so the
	// worker-scope mocks placed at the set's start (its boot, and what the
	// application did before the first test) are due by the set's end. An
	// application kept alive from an earlier set (--keep-app-alive), or one
	// keploy did not start, booted before this set's run: those are served
	// if made, never required.
	bootSeen bool
	// ownsTestMocks: some test case owns a test mock (a data-plane mock the
	// agent holds).
	ownsTestMocks bool
	// ahead is, by test case, the mocks it owns that were in flight when it
	// began: recorded in the gap before its window, answered once it had
	// begun (models.WindowSchedule.InFlightInto, which gave it them). The
	// replay serves them with the pool just before the test case opens
	// (models.ExactServing.Ahead): the replayed app may ask in the gap, as
	// it did at record.
	ahead map[string][]string
	// aheadNamed is the test case the latest pool call named the calls in
	// flight of (serveExactPool's next), "" for none.
	aheadNamed string
	// testView is the test case whose own view the agent may still serve:
	// set as serveExactTest asks for it (a call that failed may have reached
	// the agent all the same), "" once a pool call succeeds. The next test
	// case begins only over the pool (poolBeforeBegin).
	testView string
	// share is the set's shares (concurrent_shares.go): nil for a set whose
	// mapping states no concurrency.
	share *sharePlan
	// omittedCands holds non-required unmapped in-window candidate recordings
	// for test cases omitted from a keploy-record mappings.yaml
	// (omitted_test_candidates.go). Served via models.ExactServing.Concurrent
	// without removing them from pool or making them required.
	omittedCands map[string][]string
	// legacyUntaggedCands holds pre-lifetime-tag recordings (no metadata.lifetime
	// key, deriving LifetimeSession) owned only by deleted or unselected tests
	// so surviving tests keep released session-pool parity under strict matching.
	legacyUntaggedCands []string
	// timelessCands holds unowned data-plane recordings without timestamps in
	// recorded order when all data-plane recordings of the set lack timestamps
	// (timeless_mappings.go). Served via models.ExactServing.Concurrent to
	// tests not in timelessExcludedTests without removing them from pool.
	timelessCands         []string
	timelessExcludedTests map[string]bool
	// overlap holds compact sorted window/mock spans for tests whose recorded
	// windows overlapped (overlap_candidates.go), computing each test's shared
	// candidates on demand without materializing O(W*M) maps at plan time.
	overlap *overlapPlan
	// inFlightBg tracks background recordings that started in a gap outside
	// every recorded test window and ended inside or after a later test
	// (inflight_background.go).
	inFlightBg *inFlightBgPlan
	// trailingEligible holds each test's eligible non-Generic trailing
	// recordings served via ExactServing.Trailing (separate from Ahead).
	// trailingAhead holds each test's eligible Generic trailing recordings
	// kept in ExactServing.Ahead for Generic's literal-exact ahead door.
	trailingEligible map[string][]string
	trailingAhead    map[string][]string
	lastEndedTest    string
	// overlapAnswerEvidenceSetFactory overrides the package-level Step (2a)
	// whole-recording place-evidence factory for this plan (nil uses default).
	overlapAnswerEvidenceSetFactory OverlapAnswerEvidenceSetFactory
	// overlapAnswerEvidenceFactory overrides the package-level Step (2a)
	// set-scoped factory for this plan (nil uses overlapAnswerEvidenceFactory).
	overlapAnswerEvidenceFactory OverlapAnswerEvidenceFactory
	// overlapAnswerEvidence overrides the package-level Step (2a) resolver for
	// this plan (nil uses factory or overlapAnswerEvidenceResolver).
	overlapAnswerEvidence OverlapAnswerEvidenceResolver
	// overlapTokenChain overrides the package-level Step (2b) resolver for this
	// plan (nil uses overlapTokenChainResolver).
	overlapTokenChain OverlapAnswerEvidenceResolver
	// overlapExactBounds overrides the Step (1) component/work bounds for tests
	// (nil uses defaultOverlapExactMatchBounds).
	overlapExactBounds *overlapExactMatchBounds
	// background says background serving serves the set (s12Serves): its
	// staging says so to the agent, and its end does not require its worker
	// scope answered (unansweredWorker).
	background bool
	// returned is, by mock, the owner a drift move's recording was given
	// back to (returnStaleMoves): its quarantine no longer applies.
	returned map[string]string
	// stopsDerived: the worker scope's at-stop marks (MockEntry.AtStop) are
	// derived, not recorded: the set has no mappings.yaml keploy record
	// wrote, so its windows give its worker scope, and each call of it
	// recorded after its last test ended is marked (windowOwnership). A
	// derived mark is treated exactly as a recorded one: never waited for,
	// required once keploy has stopped the application and read what it
	// consumed as it stopped, and not required of an application keploy did
	// not stop, whose end says which went unjudged (unjudgedAtStop).
	// stopsDerived only picks what a failure says of them (stopsDerivedWhy).
	stopsDerived bool
}

func (p *exactPlan) setFlag(name string, flag uint8) {
	if p.mockFlags == nil {
		p.mockFlags = make(map[string]uint8)
	}
	prev := p.mockFlags[name]
	if flag == exactFlagUnheld && prev&exactFlagUnheld == 0 {
		p.unheldCount++
	}
	p.mockFlags[name] = prev | flag
}

func (p *exactPlan) hasFlag(name string, flag uint8) bool {
	return p != nil && p.mockFlags[name]&flag != 0
}

func (p *exactPlan) isAnswerPlaced(name string) bool {
	return p.hasFlag(name, exactFlagAnswerPlaced)
}

// isOwnedByTest reports whether test owns mockName in this plan's mapping.
// Multi-owner mocks (a mock listed in >1 test's owned slice) are preserved
// without lossy 1:1 collapsing; ownedSet is built lazily under lazyMu only if
// a large per-test slice is actually queried.
func (p *exactPlan) isOwnedByTest(test, mockName string) bool {
	if p == nil || test == "" || mockName == "" {
		return false
	}
	p.lazyMu.RLock()
	set := p.ownedSet[test]
	p.lazyMu.RUnlock()
	if set != nil {
		return set[mockName]
	}
	names := p.owned[test]
	if len(names) > 32 {
		p.lazyMu.Lock()
		if p.ownedSet == nil {
			p.ownedSet = make(map[string]map[string]bool)
		}
		set = p.ownedSet[test]
		if set == nil {
			set = make(map[string]bool, len(names))
			for _, n := range names {
				if n != "" {
					set[n] = true
				}
			}
			p.ownedSet[test] = set
		}
		p.lazyMu.Unlock()
		return set[mockName]
	}
	return slices.Contains(names, mockName)
}

func (p *exactPlan) markPIIMaskedRelaxedTests(tests []string) {
	if p == nil || len(tests) == 0 {
		return
	}
	p.piiRelaxedMu.Lock()
	if p.piiRelaxed == nil {
		p.piiRelaxed = make(map[string]bool)
	}
	for _, name := range tests {
		if name != "" {
			p.piiRelaxed[name] = true
		}
	}
	p.piiRelaxedMu.Unlock()
}

// isOwnedExclusivelyByOtherTest reports whether mockName is owned by a test
// other than test (and not by test itself) in this plan's mapping.
func (p *exactPlan) isOwnedExclusivelyByOtherTest(test, mockName string) bool {
	if p == nil || mockName == "" || p.isOwnedByTest(test, mockName) {
		return false
	}
	if len(p.owned) > 0 {
		for other := range p.owned {
			if other != test && p.isOwnedByTest(other, mockName) {
				return true
			}
		}
		return false
	}
	if len(p.ownedSet) > 0 {
		for other, set := range p.ownedSet {
			if other != test && set[mockName] {
				return true
			}
		}
	}
	return false
}

// notePIIMaskedRelaxed records which test(s) consumed an answer carrying
// PII-masked values (MockState.PIIMaskedRelaxed), so the counterpart gate keeps
// only those tests green and lists any later changed call instead of turning
// them red. When MockState.PIIMaskedRelaxedTests is populated (exact serving),
// only those named tests are credited so late-settling or undrained serves from
// an earlier test never relax another test.
func (p *exactPlan) notePIIMaskedRelaxed(test string, states []models.MockState) {
	if p == nil {
		return
	}
	for _, st := range states {
		if !st.PIIMaskedRelaxed {
			continue
		}
		if len(st.PIIMaskedRelaxedTests) > 0 {
			p.markPIIMaskedRelaxedTests(st.PIIMaskedRelaxedTests)
			continue
		}
		if test != "" && !p.isOwnedExclusivelyByOtherTest(test, st.Name) {
			p.markPIIMaskedRelaxedTests([]string{test})
		}
	}
}

// notePIIMaskedRelaxedNamed records PII-masked relaxation solely for tests
// explicitly named in MockState.PIIMaskedRelaxedTests (used on gap, worker, and
// set-end drains so late-settling serves still credit their originating test
// without ever relaxing an unrelated test).
func (p *exactPlan) notePIIMaskedRelaxedNamed(states []models.MockState) {
	if p == nil {
		return
	}
	for _, st := range states {
		if st.PIIMaskedRelaxed && len(st.PIIMaskedRelaxedTests) > 0 {
			p.markPIIMaskedRelaxedTests(st.PIIMaskedRelaxedTests)
		}
	}
}

// notePIIMaskedRelaxedOwned records PII-masked relaxation for test from a
// pre-test gap drain (answeredInGap): when MockState.PIIMaskedRelaxedTests is
// populated, only those named tests are credited; otherwise (older agent) only
// mocks owned by test are accepted so a previous test's trailing masked serve
// never relaxes the next test.
func (p *exactPlan) notePIIMaskedRelaxedOwned(test string, states []models.MockState) {
	if p == nil {
		return
	}
	for _, st := range states {
		if !st.PIIMaskedRelaxed {
			continue
		}
		if len(st.PIIMaskedRelaxedTests) > 0 {
			p.markPIIMaskedRelaxedTests(st.PIIMaskedRelaxedTests)
			continue
		}
		if test != "" && p.isOwnedByTest(test, st.Name) {
			p.markPIIMaskedRelaxedTests([]string{test})
		}
	}
}

// clearPIIMaskedRelaxed clears test's recorded PII-masked relaxation before a
// fresh test run or retry cycle so each cycle is judged on its own serves.
func (p *exactPlan) clearPIIMaskedRelaxed(test string) {
	if p == nil || test == "" {
		return
	}
	p.piiRelaxedMu.Lock()
	delete(p.piiRelaxed, test)
	p.piiRelaxedMu.Unlock()
}

// isPIIMaskedRelaxed reports whether test consumed a PII-masked answer that
// relaxed strict matching for its remaining calls.
func (p *exactPlan) isPIIMaskedRelaxed(test string) bool {
	if p == nil || test == "" {
		return false
	}
	p.piiRelaxedMu.RLock()
	ok := p.piiRelaxed[test]
	p.piiRelaxedMu.RUnlock()
	return ok
}

func (p *exactPlan) addUncertainNoticeForTest(test string, n models.UncertainAnswerNotice) {
	if p == nil || test == "" {
		return
	}
	if n.Field == "" && n.Reason == "" && n.Kind == "" && n.Recorded == "" && n.Live == "" {
		return
	}
	p.uncertainMu.Lock()
	defer p.uncertainMu.Unlock()
	if p.uncertainNotices == nil {
		p.uncertainNotices = make(map[string][]models.UncertainAnswerNotice)
	}
	p.uncertainNotices[test] = models.AppendUncertainAnswerCapped(
		p.uncertainNotices[test],
		n,
		models.MaxUncertainAnswersPerTest,
	)
}

func (p *exactPlan) addUncertainCount(test string, delta int) {
	if p == nil || test == "" || delta <= 0 {
		return
	}
	p.uncertainMu.Lock()
	if p.uncertainCounts == nil {
		p.uncertainCounts = make(map[string]int)
	}
	p.uncertainCounts[test] += delta
	if s := models.SumUncertainNoticeCounts(p.uncertainNotices[test]); s > p.uncertainCounts[test] {
		p.uncertainCounts[test] = s
	}
	p.uncertainMu.Unlock()
}

// applyUncertainStateCounts adds exact per-test counts for one drained
// MockState. Every GetConsumedMocks() drain is strictly one-shot, so counts
// across multiple mocks and multiple drains in a test accumulate additively.
func (p *exactPlan) applyUncertainStateCounts(st models.MockState, fallbackTest string, namedSeen map[string]int, namedOnly bool) {
	if len(st.UncertainAnswerCounts) > 0 {
		for target, cnt := range st.UncertainAnswerCounts {
			if target == "" || cnt <= 0 {
				continue
			}
			p.addUncertainCount(target, cnt)
		}
		return
	}
	if st.UncertainAnswerCount > 0 {
		if len(namedSeen) == 1 {
			for target, seen := range namedSeen {
				c := st.UncertainAnswerCount
				if seen > c {
					c = seen
				}
				p.addUncertainCount(target, c)
			}
			return
		}
		if len(namedSeen) > 1 {
			totalSeen := 0
			for target, seen := range namedSeen {
				p.addUncertainCount(target, seen)
				totalSeen += seen
			}
			if rem := st.UncertainAnswerCount - totalSeen; rem > 0 && !namedOnly && fallbackTest != "" {
				p.addUncertainCount(fallbackTest, rem)
			}
			return
		}
		if !namedOnly && fallbackTest != "" {
			p.addUncertainCount(fallbackTest, st.UncertainAnswerCount)
		}
		return
	}
	for target, seen := range namedSeen {
		p.addUncertainCount(target, seen)
	}
}

// noteUncertainAnswers attributes drained MockState.UncertainAnswers to the
// exact test named in each notice (TestName), falling back to test only when
// TestName is empty (older agent) and the mock is not owned exclusively by
// another test. Mirrors notePIIMaskedRelaxed.
func (p *exactPlan) noteUncertainAnswers(test string, states []models.MockState) {
	if p == nil {
		return
	}
	for _, st := range states {
		if len(st.UncertainAnswers) == 0 && st.UncertainAnswerCount <= 0 && len(st.UncertainAnswerCounts) == 0 {
			continue
		}
		namedSeen := map[string]int{}
		for _, n := range st.UncertainAnswers {
			target := n.TestName
			if target == "" && test != "" && !p.isOwnedExclusivelyByOtherTest(test, st.Name) {
				target = test
				n.TestName = target
			}
			if target == "" {
				continue
			}
			p.addUncertainNoticeForTest(target, n)
			namedSeen[target] += models.UncertainNoticeCount(n)
		}
		fallback := ""
		if test != "" && !p.isOwnedExclusivelyByOtherTest(test, st.Name) {
			fallback = test
		}
		p.applyUncertainStateCounts(st, fallback, namedSeen, false)
	}
}

// noteUncertainAnswersNamed attributes drained notices ONLY to tests
// explicitly named in notice.TestName (used on gap, worker, and set-end drains
// so late-settling serves still credit their originating test without ever
// landing on an unrelated test). Mirrors notePIIMaskedRelaxedNamed.
func (p *exactPlan) noteUncertainAnswersNamed(states []models.MockState) {
	if p == nil {
		return
	}
	for _, st := range states {
		if len(st.UncertainAnswers) == 0 && len(st.UncertainAnswerCounts) == 0 {
			continue
		}
		namedSeen := map[string]int{}
		for _, n := range st.UncertainAnswers {
			if n.TestName == "" {
				continue
			}
			p.addUncertainNoticeForTest(n.TestName, n)
			namedSeen[n.TestName] += models.UncertainNoticeCount(n)
		}
		p.applyUncertainStateCounts(st, "", namedSeen, true)
	}
}

// noteUncertainAnswersOwned attributes notices from a pre-test gap drain:
// notices carrying TestName always credit that named test; unnamed notices
// credit test only when test owns the mock. Mirrors notePIIMaskedRelaxedOwned.
func (p *exactPlan) noteUncertainAnswersOwned(test string, states []models.MockState) {
	if p == nil {
		return
	}
	for _, st := range states {
		if len(st.UncertainAnswers) == 0 && st.UncertainAnswerCount <= 0 && len(st.UncertainAnswerCounts) == 0 {
			continue
		}
		namedSeen := map[string]int{}
		for _, n := range st.UncertainAnswers {
			target := n.TestName
			if target == "" && test != "" && p.isOwnedByTest(test, st.Name) {
				target = test
				n.TestName = target
			}
			if target == "" {
				continue
			}
			p.addUncertainNoticeForTest(target, n)
			namedSeen[target] += models.UncertainNoticeCount(n)
		}
		fallback := ""
		if test != "" && p.isOwnedByTest(test, st.Name) {
			fallback = test
		}
		p.applyUncertainStateCounts(st, fallback, namedSeen, false)
	}
}

// clearUncertainAnswers clears test's recorded uncertain-answer notices before
// a fresh test run or retry cycle so each retry is judged on its own serves.
func (p *exactPlan) clearUncertainAnswers(test string) {
	if p == nil || test == "" {
		return
	}
	p.uncertainMu.Lock()
	delete(p.uncertainNotices, test)
	delete(p.uncertainCounts, test)
	p.uncertainMu.Unlock()
}

// uncertainAnswersForTest returns a copy of test's attributed uncertain-answer
// notices and total event count.
func (p *exactPlan) uncertainAnswersForTest(test string) ([]models.UncertainAnswerNotice, int) {
	if p == nil || test == "" {
		return nil, 0
	}
	p.uncertainMu.RLock()
	defer p.uncertainMu.RUnlock()
	src := p.uncertainNotices[test]
	cnt := p.uncertainCounts[test]
	if len(src) == 0 && cnt == 0 {
		return nil, 0
	}
	out := make([]models.UncertainAnswerNotice, len(src))
	copy(out, src)
	if s := models.SumUncertainNoticeCounts(out); s > cnt {
		cnt = s
	}
	return out, cnt
}

// noteWindowOverlaps detects, once per set, tests that overlapped in recorded
// time — either directly by pairwise recorded-window overlap across testCases
// or because one test's recorded window contains a data-plane recording owned
// by another test. Both sides of every overlap are marked symmetrically. This
// covers mappings.yaml files without explicit concurrency groups (such as
// agent-streamed cluster recordings) so tests recorded side by side stay
// notices rather than turning red.
func (p *exactPlan) noteWindowOverlaps(testCases []*models.TestCase, stored ...[]*models.Mock) {
	if p == nil || len(testCases) < 2 {
		return
	}
	mark := func(name string) {
		if name == "" {
			return
		}
		if p.windowOverlap == nil {
			p.windowOverlap = make(map[string]bool)
		}
		p.windowOverlap[name] = true
	}

	// 1. Direct pairwise recorded-window overlap across all test cases
	// (covers 0-mock and asymmetric overlapping tests symmetrically).
	type tcWin struct {
		name  string
		start time.Time
		end   time.Time
	}
	wins := make([]tcWin, 0, len(testCases))
	for _, tc := range testCases {
		if tc == nil || tc.Name == "" {
			continue
		}
		w := models.RecordedWindow(tc)
		if w.Start.IsZero() || w.End.IsZero() || w.End.Before(w.Start) {
			continue
		}
		wins = append(wins, tcWin{name: tc.Name, start: w.Start, end: w.End})
	}
	sort.Slice(wins, func(i, j int) bool {
		if !wins[i].start.Equal(wins[j].start) {
			return wins[i].start.Before(wins[j].start)
		}
		if !wins[i].end.Equal(wins[j].end) {
			return wins[i].end.Before(wins[j].end)
		}
		return wins[i].name < wins[j].name
	})
	// Single linear pass over sorted windows: O(T) even when all T tests overlap.
	// Strict Before(maxEnd) treats exact boundary-touching sequential tests
	// (end == next.start) as non-overlapping.
	var maxEnd time.Time
	var maxEndName string
	for i := 0; i < len(wins); i++ {
		if i > 0 && wins[i].start.Before(maxEnd) {
			mark(maxEndName)
			mark(wins[i].name)
		}
		if i == 0 || wins[i].end.After(maxEnd) {
			maxEnd = wins[i].end
			maxEndName = wins[i].name
		}
	}

	// 2. Owned data-plane recording falling inside another test's window
	// (deterministic across multiple owners; marks both sides). Sort stamps
	// once and binary-search each test window (O(R log R + T log R)).
	if len(p.owned) == 0 || len(wins) == 0 {
		return
	}
	ownersOf := make(map[string][]string, len(p.owned)*2)
	for test, names := range p.owned {
		for _, n := range names {
			if n != "" {
				ownersOf[n] = append(ownersOf[n], test)
			}
		}
	}
	type ownedStamp struct {
		owners []string
		at     time.Time
	}
	stamps := make([]ownedStamp, 0, len(ownersOf))
	for _, list := range stored {
		for _, mk := range list {
			if mk == nil || mk.Name == "" || mk.OutsideTestScopes() || p.isWorker(mk.Name) {
				continue
			}
			owners := ownersOf[mk.Name]
			if len(owners) == 0 {
				continue
			}
			ts := mk.Spec.ReqTimestampMock
			if ts.IsZero() {
				continue
			}
			stamps = append(stamps, ownedStamp{owners: owners, at: ts})
		}
	}
	sort.Slice(stamps, func(i, j int) bool {
		return stamps[i].at.Before(stamps[j].at)
	})
	// Disjoint-set next pointer over stamps so each stamp whose owners are all
	// already marked is skipped in O(1), preventing O(T*R) scans when many
	// windows overlap simultaneously.
	nextStamp := make([]int, len(stamps)+1)
	for i := range nextStamp {
		nextStamp[i] = i
	}
	var findNext func(int) int
	findNext = func(i int) int {
		for nextStamp[i] != i {
			nextStamp[i] = nextStamp[nextStamp[i]]
			i = nextStamp[i]
		}
		return i
	}
	for _, w := range wins {
		idx := sort.Search(len(stamps), func(i int) bool {
			return !stamps[i].at.Before(w.start)
		})
		for j := findNext(idx); j < len(stamps) && !stamps[j].at.After(w.end); j = findNext(j + 1) {
			allMarked := true
			for _, owner := range stamps[j].owners {
				if owner != w.name {
					mark(w.name)
					mark(owner)
				}
				if !p.windowOverlap[owner] {
					allMarked = false
				}
			}
			if allMarked && p.windowOverlap[w.name] && stamps[j].at.Before(w.end) {
				nextStamp[j] = findNext(j + 1)
			}
		}
	}
}

// noteAhead fills p.ahead from what each test case of cases owns: its mapped
// mocks the agent holds placed before the case's recorded window, which a
// mapping gives a test only for a call in flight when it began
// (models.DeriveWindowMappings). A mock's place is its recorded request, or
// its answer for one placed at its answer (models.PlaceOf): a parser holds
// such a call until a window brings its recording, so one answered in the
// window is not in flight, and is not served in the gap.
func (p *exactPlan) noteAhead(mappings map[string][]models.MockEntry, cases []*models.TestCase, stored ...[]*models.Mock) {
	if p == nil {
		return
	}
	var storedByName map[string]*models.Mock
	lookupStored := func(name string) *models.Mock {
		if storedByName == nil && len(stored) > 0 {
			ownedAll := map[string]bool{}
			for _, tc := range cases {
				for _, n := range p.owned[tc.Name] {
					ownedAll[n] = true
				}
			}
			storedByName = make(map[string]*models.Mock, len(ownedAll))
			for _, list := range stored {
				for _, mk := range list {
					if mk != nil && ownedAll[mk.Name] {
						storedByName[mk.Name] = mk
					}
				}
			}
		}
		return storedByName[name]
	}
	for _, tc := range cases {
		start := models.RecordedWindow(tc).Start
		if start.IsZero() {
			continue
		}
		owned := make(map[string]bool, len(p.owned[tc.Name]))
		for _, n := range p.owned[tc.Name] {
			owned[n] = true
		}
		for _, e := range mappings[tc.Name] {
			if !owned[e.Name] {
				continue
			}
			at := e.ReqTimestampMock
			if p.isAnswerPlaced(e.Name) {
				at = e.ResTimestampMock
			}
			var place time.Time
			if at != "" {
				var err error
				place, err = models.ParseMockTimestamp(at)
				if err != nil {
					continue
				}
			} else if mk := lookupStored(e.Name); mk != nil {
				place = mk.Spec.ReqTimestampMock
				if p.isAnswerPlaced(e.Name) {
					place = mk.Spec.ResTimestampMock
				}
			}
			if place.IsZero() || !place.Before(start) {
				continue
			}
			if p.ahead == nil {
				p.ahead = map[string][]string{}
			}
			p.ahead[tc.Name] = append(p.ahead[tc.Name], e.Name)
		}
	}
}

// begin notes that test case name of the set's run has begun.
func (p *exactPlan) begin(name string) {
	if p == nil {
		return
	}
	if p.begun == nil {
		p.begun = map[string]bool{}
	}
	p.begun[name] = true
	if p.share != nil && p.share.sharing {
		p.share.noteRun(name, len(p.share.cands[name]) > 0)
	}
}

// passOrder is the names of cases (recorded order) in the order keploy test's
// run takes them up: recorded order, with the streaming test cases, which it
// runs in a pass after the rest (deferredStreaming), last. It holds the test
// cases the run will not open too: a selection leaves them out, verdicts.yaml
// quarantines them, or they are refused. A streaming one the run skips is
// last as well: the agent is told the run passed it no earlier than it did.
// main is how many of the order, from its start, the main loop takes up:
// the test cases that are not streaming ones.
func passOrder(cases []*models.TestCase) (order []string, main int) {
	out := make([]string, 0, len(cases))
	var streaming []string
	for _, tc := range cases {
		if deferredStreaming(tc) {
			streaming = append(streaming, tc.Name)
			continue
		}
		out = append(out, tc.Name)
	}
	return append(out, streaming...), len(out)
}

// deferredStreaming reports whether keploy test runs test case tc (not nil)
// in the streaming pass after the set's other test cases: an HTTP streaming
// one.
func deferredStreaming(tc *models.TestCase) bool {
	return tc.Kind == models.HTTP && pkg.IsHTTPStreamingTestCase(tc)
}

// stagedOrder is the run's order the staging hands the agent (order): only
// when a mock of the worker scope it stages (staged) is placed after a test
// case, the one thing the agent reads it for; nil otherwise, and with no plan
// (staged is then empty).
func (p *exactPlan) stagedOrder() []string {
	for _, e := range p.staged() {
		if e.Place != "" {
			return append([]string(nil), p.order...)
		}
	}
	return nil
}

// stagedOwners returns the recording-name -> owning-test-ID map for the
// staging call (ExactServing.Owners), iterating tests in p.order first for
// determinism. Returns nil when no test owns any mock.
func (p *exactPlan) stagedOwners() map[string]string {
	if p == nil || (len(p.owned) == 0 && len(p.timelessCands) == 0) {
		return nil
	}
	var owners map[string]string
	addTest := func(testID string) {
		for _, name := range p.owned[testID] {
			if name == "" {
				continue
			}
			if owners == nil {
				owners = make(map[string]string)
			}
			if _, exists := owners[name]; !exists {
				owners[name] = testID
			}
		}
	}
	seen := make(map[string]bool, len(p.order))
	for _, t := range p.order {
		seen[t] = true
		addTest(t)
	}
	if len(seen) < len(p.owned) {
		extra := make([]string, 0, len(p.owned))
		for t := range p.owned {
			if !seen[t] {
				extra = append(extra, t)
			}
		}
		sort.Strings(extra)
		for _, t := range extra {
			addTest(t)
		}
	}
	for _, name := range p.timelessCands {
		if name == "" {
			continue
		}
		if owners == nil {
			owners = make(map[string]string, len(p.timelessCands))
		}
		if _, exists := owners[name]; !exists {
			owners[name] = ""
		}
	}
	return owners
}

func (p *exactPlan) isUnheld(name string) bool {
	return p != nil && (p.mockFlags[name]&exactFlagUnheld != 0 || p.unheld[name])
}

// staged is the worker scope the agent stages: the entries of the mocks it
// holds, in order. When every worker mock is held (the common case), returns
// p.worker directly with zero allocation; otherwise caches the filtered slice
// under lazyMu.
func (p *exactPlan) staged() []models.MockEntry {
	if p == nil || len(p.worker) == 0 {
		return nil
	}
	if p.unheldCount == 0 && len(p.unheld) == 0 {
		return p.worker
	}
	p.lazyMu.RLock()
	if p.stagedCache != nil && p.stagedCacheLen == len(p.worker) {
		out := p.stagedCache
		p.lazyMu.RUnlock()
		return out
	}
	p.lazyMu.RUnlock()

	p.lazyMu.Lock()
	defer p.lazyMu.Unlock()
	if p.stagedCache != nil && p.stagedCacheLen == len(p.worker) {
		return p.stagedCache
	}
	capHint := len(p.worker) - p.unheldCount - len(p.unheld)
	if capHint < 0 {
		capHint = 0
	}
	out := make([]models.MockEntry, 0, capHint)
	for _, e := range p.worker {
		if !p.isUnheld(e.Name) {
			out = append(out, e)
		}
	}
	p.stagedCache = out
	p.stagedCacheLen = len(p.worker)
	return out
}

// isWorker reports whether name is one of the set's worker-scope mocks in O(1).
func (p *exactPlan) isWorker(name string) bool {
	if p == nil || len(p.worker) == 0 {
		return false
	}
	p.lazyMu.RLock()
	if p.workerSet != nil && p.workerSetLen == len(p.worker) {
		_, ok := p.workerSet[name]
		p.lazyMu.RUnlock()
		return ok
	}
	p.lazyMu.RUnlock()

	p.lazyMu.Lock()
	if p.workerSet == nil || p.workerSetLen != len(p.worker) {
		ws := make(map[string]struct{}, len(p.worker))
		for _, e := range p.worker {
			if e.Name != "" {
				ws[e.Name] = struct{}{}
			}
		}
		p.workerSet = ws
		p.workerSetLen = len(p.worker)
	}
	_, ok := p.workerSet[name]
	p.lazyMu.Unlock()
	return ok
}

// isIdleWorker reports whether name is an idle worker-scope mock (models.IsIdleAnswer).
func (p *exactPlan) isIdleWorker(name string) bool {
	return p.hasFlag(name, exactFlagIdle)
}

// takeWorker moves, of the mocks consumed before the set's first test that
// partitionInitialConsumed would re-arm (rearm), the worker-scope ones into
// counted (the startup consumption, counted as consumed): the agent spent
// each for the staging, so none is served again, and the set's end counts it
// answered. With no plan both are returned as they are.
func (p *exactPlan) takeWorker(counted, rearm []models.MockState) ([]models.MockState, []models.MockState) {
	if p == nil || len(p.worker) == 0 {
		return counted, rearm
	}
	var keep []models.MockState
	for _, m := range rearm {
		if p.isWorker(m.Name) {
			counted = append(counted, m)
			continue
		}
		keep = append(keep, m)
	}
	return counted, keep
}

// unansweredWorker is, in recorded order, the worker-scope mocks the set's
// end requires answered and consumed does not hold: those whose place the
// run reached (a test case that has begun, or the set's start when keploy
// started its application: bootSeen; a test case it passed over without
// beginning it makes none due, begun), but for the ones whose answer is idle
// (D3, D4). One the recording made as keploy record stopped the application
// (MockEntry.AtStop) is required only once keploy has stopped this set's
// application and read what it consumed as it stopped (stopped), one marked
// so because no mappings.yaml says which calls the stop made (stopsDerived)
// as well.
func (p *exactPlan) unansweredWorker(consumed map[string]models.MockState, stopped bool) []string {
	if p == nil {
		return nil
	}
	if !p.background {
		return p.unansweredWorkerOf(consumed, stopped)
	}
	// Under the background rules the set's end requires none but the
	// trailing writes: what a background call answered is judged by record's
	// judging, and a background call that stops happening is a limit the run
	// says (unansweredBackground) and NEXT names. A recording a trail move
	// put in the worker scope (models.MockEntry.Trails) is no call the
	// application repeats on its own schedule: it made it for the test it
	// trails, and keploy requires it once per run that reached its place, as
	// without the background rules.
	trailing := p.trailingWrites()
	var out []string
	for _, n := range p.unansweredWorkerOf(consumed, stopped) {
		if trailing[n] {
			out = append(out, n)
		}
	}
	return out
}

// trailingWrites names the set's worker-scope recordings a trail move put
// there (models.MockEntry.Trails): each is required by the set's end under
// the background rules too (unansweredWorker).
func (p *exactPlan) trailingWrites() map[string]bool {
	if p == nil {
		return nil
	}
	out := make(map[string]bool)
	for _, e := range p.worker {
		if e.Trails != "" {
			out[e.Name] = true
		}
	}
	return out
}

// unansweredWorkerOf is the worker-scope recordings today's rule requires by
// the set's end that consumed holds none of (unansweredWorker), whatever rules
// serve the set.
func (p *exactPlan) unansweredWorkerOf(consumed map[string]models.MockState, stopped bool) []string {
	if p == nil {
		return nil
	}
	var out []string
	for _, e := range p.worker {
		switch {
		case p.hasFlag(e.Name, exactFlagIdle|exactFlagOptional), e.Optional, e.AtStop && !stopped:
			continue
		case e.Place == "" && !p.bootSeen, e.Place != "" && !p.begun[e.Place]:
			continue
		}
		if _, ok := consumed[e.Name]; !ok {
			out = append(out, e.Name)
		}
	}
	return out
}

// exactServing reports whether this replay serves each test case exactly
// its own mocks: under the proven switch, with an agent to serve them.
func (r *Replayer) exactServing() bool {
	return r.exactMatchingForSet() && r.instrument && !r.noAgent
}

// provenMappings reads what each test case of testSetID owns, under the
// proven switch, and an error for a mapping that cannot be read. It gives
// none, and why, for a set whose ownership its test windows then give
// (windowOwnership): one with no mapping store or no mappings.yaml, and one
// whose mappings.yaml keploy test wrote (models.MappingSourceKeployTest),
// which lists what a replay consumed, not what each test recorded. A
// mappings.yaml with no source is trusted as recorded: one keploy test wrote
// before it said so cannot be told from keploy record's.
func (r *Replayer) provenMappings(ctx context.Context, testSetID string) (map[string][]models.MockEntry, []models.MockEntry, string, error) {
	mappings, worker, _, _, why, err := r.provenMappingsOf(ctx, testSetID)
	return mappings, worker, why, err
}

// provenMappingsOf is provenMappings, the set's concurrency as its
// mappings.yaml states it (models.Mapping.Groups, Shared: nil for none),
// and what it says keploy record recorded the set with
// (models.Mapping.RecordedWith): none for a set with no such mark, and for
// one whose ownership its test windows give.
func (r *Replayer) provenMappingsOf(ctx context.Context, testSetID string) (map[string][]models.MockEntry, []models.MockEntry, *setConcurrency, []string, string, error) {
	mappings, worker, conc, recordedWith, why, _, err := r.provenMappingsWithCounts(ctx, testSetID)
	return mappings, worker, conc, recordedWith, why, err
}

// provenMappingsWithCounts extends provenMappingsOf by also returning the
// per-test entry map from a source: keploy test mappings.yaml (including
// tests explicitly listed with 0 mocks) so Step (1) overlap matching can read
// each test's exact call count while ownership itself stays window-derived.
func (r *Replayer) provenMappingsWithCounts(ctx context.Context, testSetID string) (map[string][]models.MockEntry, []models.MockEntry, *setConcurrency, []string, string, map[string][]models.MockEntry, error) {
	const absent = "the test set has no mappings.yaml"
	if r.config != nil && r.config.DisableMapping {
		return map[string][]models.MockEntry{}, nil, nil, nil, "mapping is disabled (disableMapping)", nil, nil
	}
	if r.mappingDB == nil {
		return map[string][]models.MockEntry{}, nil, nil, nil, absent, nil, nil
	}
	mappingFile := filepath.Join(testSetID, "mappings.yaml")
	if r.config != nil && strings.TrimSpace(r.config.Path) != "" {
		mappingFile = filepath.Join(r.config.Path, mappingFile)
	}
	if mr, ok := r.mappingDB.(mappingReader); ok {
		m, err := mr.GetMapping(ctx, testSetID)
		if err != nil {
			r.logger.Warn("could not read mappings.yaml; deriving mock ownership from test windows",
				zap.String("testSetID", testSetID),
				zap.String("file", mappingFile),
				zap.Error(err))
			return map[string][]models.MockEntry{}, nil, nil, nil, fmt.Sprintf("its mappings.yaml (%s) could not be read: %v", mappingFile, err), nil, nil
		}
		if m != nil && m.Source == models.MappingSourceKeployTest {
			// Reject only the file's test entries for direct ownership; keep
			// its worker: entries alongside window-derived background entries,
			// and expose its listed per-test entries for exact-count overlap
			// matching.
			var countEntries map[string][]models.MockEntry
			if len(m.TestCases) > 0 {
				countEntries = make(map[string][]models.MockEntry, len(m.TestCases))
				for _, tc := range m.TestCases {
					countEntries[tc.ID] = tc.Mocks
				}
			}
			return map[string][]models.MockEntry{}, append([]models.MockEntry(nil), m.Worker...), nil, nil, "the test set's mappings.yaml was written by keploy test, from what a replay consumed, not by keploy record", countEntries, nil
		}
		mappings := map[string][]models.MockEntry{}
		var worker []models.MockEntry
		var conc *setConcurrency
		var recordedWith []string
		if m != nil {
			for _, tc := range m.TestCases {
				mappings[tc.ID] = tc.Mocks
			}
			// Keep user record.workerMocks rule entries, curated-background
			// entries, and hand-written worker: entries even when the file has
			// no tests: section. When mappings is empty (window-owned set),
			// leave out only drift moves (e.Drift or e.Owner set) so stale
			// move-backs in the file are not read.
			if len(mappings) > 0 {
				worker = append([]models.MockEntry(nil), m.Worker...)
			} else {
				for _, e := range m.Worker {
					if !e.Drift && (e.Owner == "" || models.IsWorkerRuleEntry(e) || models.IsCuratedBackgroundEntry(e)) {
						worker = append(worker, e)
					}
				}
			}
			conc = concurrencyOf(m.Groups, mappings, m.Shared)
			recordedWith = m.RecordedWith
		}
		return mappings, worker, conc, recordedWith, absent, nil, nil
	}
	mappings, _, err := r.mappingDB.Get(ctx, testSetID)
	if err != nil {
		r.logger.Warn("could not read mappings.yaml; deriving mock ownership from test windows",
			zap.String("testSetID", testSetID),
			zap.String("file", mappingFile),
			zap.Error(err))
		return map[string][]models.MockEntry{}, nil, nil, nil, fmt.Sprintf("its mappings.yaml (%s) could not be read: %v", mappingFile, err), nil, nil
	}
	if mappings == nil {
		mappings = map[string][]models.MockEntry{}
	}
	return mappings, nil, nil, nil, absent, nil, nil
}

// s12Serves reports, under the proven switch (the caller's), whether background
// serving serves testSetID (s12_serving.go): its mappings.yaml carries a
// proven-routing record's mark (recordedWith holds models.RecordedWithS12Routing) and a
// registered func enables it (S12Serving). A set without the mark, and a
// marked set this build does not enable it for, has every recorded
// background call answered exactly and required by its end; for a set
// without the mark that is said once per set under KEPLOY_PROVEN=1.
func (r *Replayer) s12Serves(testSetID string, recordedWith []string) bool {
	if !(&models.Mapping{RecordedWith: recordedWith}).WasRecordedWith(models.RecordedWithS12Routing) {
		if provenswitch.On() {
			r.sayRecordedWithoutRouting(testSetID, recordedWith)
		}
		return false
	}
	if S12Serving() {
		return true
	}
	if !provenswitch.On() {
		r.logger.Debug("keploy answers a call only with a recording that matches it; calls that differ are listed in the report",
			zap.String("testSetID", testSetID))
		return false
	}
	r.logger.Info("this test set was recorded under proven routing (mappings.yaml recordedWith: "+models.RecordedWithS12Routing+"), which this keploy does not enable: its worker scope and pool are served as a set recorded without proven routing, every recorded background call answered exactly and required by the set's end ("+provenswitch.Env+"=1)",
		zap.String("testSetID", testSetID),
		zap.String("next_step", "replay it with the keploy build that recorded it (keploy enterprise), whose judging proven routing rests on"))
	return false
}

// sayRecordedWithoutRouting says, in one line under KEPLOY_PROVEN=1, that
// testSetID carries no proven-routing mark; in default mode it logs plain
// guidance at Debug without internal terms.
func (r *Replayer) sayRecordedWithoutRouting(testSetID string, recordedWith []string) {
	if !provenswitch.On() {
		r.logger.Debug("keploy answers a call only with a recording that matches it; calls that differ are listed in the report",
			zap.String("testSetID", testSetID))
		return
	}
	fix := "record the test set again with " + provenswitch.Env + "=1"
	next := fix + ", without --sync and with mapping on: that recording learns its varying fields, routes its background calls and marks its mappings.yaml recordedWith: " + models.RecordedWithS12Routing
	if !S12Serving() {
		fix += " using keploy enterprise"
		next = fix + ", whose judging learns a set's varying fields and routes its background calls: this keploy build marks no set it records"
	}
	r.logger.Info("this test set was recorded without proven routing (its mappings.yaml does not carry recordedWith: "+models.RecordedWithS12Routing+"): under "+provenswitch.Env+"=1 its calls are matched exactly, every recorded background call required by the set's end, and its varying fields (those that vary between runs) were never learned, so a call whose value of one differs from its recording is refused; to correct it, "+fix+" to learn them",
		zap.String("testSetID", testSetID),
		zap.Strings("recordedWith", recordedWith),
		zap.String("next_step", next))
}

// confirmBackground keeps background serving for the staged set only when the agent
// says, answering its staging, that it serves the set by those rules
// (pkg.BackgroundRulesReader, models.BackgroundRulesHeader): an agent that
// predates them, or that runs without the proven switch, serves by today's,
// and the replay then keeps today's checks (its worker scope required by its
// end), never looser than how the set was served. Said once, as a warning.
func (r *Replayer) confirmBackground(asked string) {
	if r.exact == nil || !r.exact.background {
		return
	}
	served := ""
	if br, ok := r.instrumentation.(pkg.BackgroundRulesReader); ok {
		served = br.AgentServesBackground()
	}
	if served == asked {
		return
	}
	r.exact.background = false
	if !provenswitch.On() {
		r.logger.Warn("keploy's agent is older than this CLI: keploy answers each call only with a recording that matches it, and calls that differ are listed in the report",
			zap.String("asked", asked),
			zap.String("served", served),
			zap.String("next_step", "update the keploy agent to match this CLI version"))
		return
	}
	r.logger.Warn("keploy's agent does not serve this test set by the proven routing it was recorded under: the set is judged as one recorded without proven routing, every recorded background call answered exactly and required by its end ("+provenswitch.Env+"=1)",
		zap.String("asked", asked),
		zap.String("served", served),
		zap.String("next_step", "run the keploy agent of this keploy build, with "+provenswitch.Env+"=1"))
}

// returnStaleMoves gives each drift move whose owner this run runs back to
// that owner (the compatibility audit's B4): record's judging
// moved the recording to the worker scope on a drifted pairing
// (models.MockEntry.Drift) and quarantined its owner (MockEntry.Owner) as
// keploy/unseparable_write, keploy being unable to tell the owner's own write
// from it. An owner the run runs (runs) is not quarantined now: its test was
// edited since, so its entry no longer applies, or verdicts.yaml lost it. Run
// beside the moved write, its own write could be answered unchecked, so the
// recording is the owner's own again, in recorded order: today's rule, failing
// closed. A call the recording answered elsewhere then misses, and the miss
// names the owner (markRecordedIn). An exact move, and one whose owner the run
// skips or the set no longer has (cases), stays where judging put it.
//
// It returns mappings and worker as they are when nothing is given back, else
// copies with each returned recording moved, and, by recording, the owner it
// went back to. Under the proven switch, whatever serves the set: it only
// tightens.
func returnStaleMoves(mappings map[string][]models.MockEntry, worker []models.MockEntry, cases []*models.TestCase, runs func(name string) bool) (map[string][]models.MockEntry, []models.MockEntry, map[string]string) {
	has := make(map[string]bool, len(cases))
	for _, tc := range cases {
		if tc != nil {
			has[tc.Name] = true
		}
	}
	var returned map[string]string
	for _, e := range worker {
		if e.Drift && e.Owner != "" && has[e.Owner] && runs(e.Owner) {
			if returned == nil {
				returned = map[string]string{}
			}
			returned[e.Name] = e.Owner
		}
	}
	if len(returned) == 0 {
		return mappings, worker, nil
	}
	outMappings := make(map[string][]models.MockEntry, len(mappings)+1)
	for id, entries := range mappings {
		outMappings[id] = entries
	}
	outWorker := make([]models.MockEntry, 0, len(worker))
	for _, e := range worker {
		owner, back := returned[e.Name]
		if !back {
			outWorker = append(outWorker, e)
			continue
		}
		if slices.ContainsFunc(outMappings[owner], func(o models.MockEntry) bool { return o.Name == e.Name }) {
			continue
		}
		// Back as recorded: no place, no line, no move.
		e.Place, e.Reason, e.Owner, e.Drift, e.Trails, e.Rule, e.Series = "", "", "", false, "", "", ""
		outMappings[owner] = insertByRecordedTime(outMappings[owner], e)
	}
	return outMappings, outWorker, returned
}

// insertByRecordedTime is entries with e inserted before the first entry
// recorded after it (its request time), entries left as they are: a copy.
func insertByRecordedTime(entries []models.MockEntry, e models.MockEntry) []models.MockEntry {
	at := e.RecordedAt()
	i := len(entries)
	for j, o := range entries {
		if o.RecordedAt().After(at) {
			i = j
			break
		}
	}
	out := make([]models.MockEntry, 0, len(entries)+1)
	out = append(out, entries[:i]...)
	out = append(out, e)
	return append(out, entries[i:]...)
}

// returnedWhy says, for the calls of calls whose closest recording
// (models.UnmatchedCall.ClosestMock) returnStaleMoves gave back to its owner,
// why that recording answered none of them: "" for none. A set's failure
// reason ends with it, so the miss names the owner and the remedy.
func (p *exactPlan) returnedWhy(calls []models.UnmatchedCall) string {
	if p == nil || len(p.returned) == 0 {
		return ""
	}
	var parts []string
	seen := map[string]bool{}
	for _, c := range calls {
		owner, ok := p.returned[c.ClosestMock]
		if !ok || seen[c.ClosestMock] {
			continue
		}
		seen[c.ClosestMock] = true
		parts = append(parts, fmt.Sprintf("%s is %s's own again: record's judging moved it to the background on %s's quarantine (keploy/unseparable_write), which no longer applies, as this run runs %s", c.ClosestMock, owner, owner, owner))
	}
	if len(parts) == 0 {
		return ""
	}
	return "; " + strings.Join(parts, "; ") + "; record the test set again"
}

// returnedMissed names, for each test of results with a call no mock answered
// whose closest recording returnStaleMoves gave back to another test, the call
// and that owner: "test: call (mock, given back to owner)".
func (p *exactPlan) returnedMissed(results []models.TestResult) []string {
	if p == nil || len(p.returned) == 0 {
		return nil
	}
	var out []string
	for _, r := range lastResultOfEachTest(results) {
		for _, c := range r.FailureInfo.UnmatchedCalls {
			if owner, ok := p.returned[c.ClosestMock]; ok && owner != r.TestCaseID {
				out = append(out, fmt.Sprintf("%s: %s (%s, given back to %s)", r.TestCaseID, models.UnmatchedCallLogName(c), c.ClosestMock, owner))
			}
		}
	}
	return out
}

// lastResultOfEachTest is results with only each test's last row (a test
// retried in another cycle has one row per cycle), in the order each test
// first appears.
func lastResultOfEachTest(results []models.TestResult) []models.TestResult {
	at := make(map[string]int, len(results))
	out := make([]models.TestResult, 0, len(results))
	for _, r := range results {
		if i, seen := at[r.TestCaseID]; seen {
			out[i] = r
			continue
		}
		at[r.TestCaseID] = len(out)
		out = append(out, r)
	}
	return out
}

// logReturnedMoves says, at WARN, each recording returnStaleMoves gave back to
// its owner, and what follows.
func (r *Replayer) logReturnedMoves(testSetID string, returned map[string]string) {
	if !provenswitch.On() {
		return
	}
	names := make([]string, 0, len(returned))
	for n := range returned {
		names = append(names, n)
	}
	sort.Strings(names)
	// A build that registers no judging (S12Serving: keploy enterprise
	// registers it) reads no verdicts.yaml: it runs every test, a
	// quarantined owner too.
	judged := S12Serving()
	for _, n := range names {
		owner := returned[n]
		cause := owner + "'s test was edited since the judging, or verdicts.yaml lost its entry"
		next := "record the test set again: a recording re-derives what each test owns, and its judging what moves"
		if !judged {
			cause = "this keploy build reads no verdicts.yaml (it has no judging: keploy enterprise's does), so it runs every test, " + owner + " among them"
			next = "replay the test set with the keploy build that recorded and judged it, which skips " + owner + " while its quarantine applies; or record it again"
		}
		msg := "a recording record's judging moved to the test set's background is its test's own again: the move rested on " + owner + "'s quarantine (keploy/unseparable_write), and this run runs " + owner + ", so that quarantine no longer applies"
		if provenswitch.On() {
			msg += " (" + provenswitch.Env + "=1)"
		}
		r.logger.Warn(msg,
			zap.String("testSetID", testSetID),
			zap.String("mock", n),
			zap.String("owner", owner),
			zap.String("why", cause+"; run beside the moved write, its own write could be answered unchecked, so "+n+" answers only as "+owner+"'s own, as recorded, and a call it answered elsewhere misses"),
			zap.String("next_step", next))
	}
}

// mappingReader is the part of a mapping store that reads a set's whole
// mappings.yaml, which says which keploy command wrote its test entries
// (models.Mapping.Source): nil for no file.
type mappingReader interface {
	GetMapping(ctx context.Context, testSetID string) (*models.Mapping, error)
}

// windowOwnership is what each test case of testSetID owns when no
// mappings.yaml keploy record wrote says so (why, from provenMappings): the
// test mocks recorded inside its own window, the earliest-opened one where
// two were open (models.DeriveWindowMappings), as keploy record derives a
// recording's mappings.yaml under the switch (S3). A recording made without
// the switch has none; replayed under it, a test case owns what its window
// held, never nothing, and never another test's call. cases are every test
// case of the set, run or not, so a mock of one not selected is no other's.
// stored is every mock read, both pools; skipped the documents the decoders
// could not read (models.TestSetMocks.SkippedWindowed): a test case owns a
// recorded call this keploy cannot serve, and is judged for it. The replay
// never writes what it derives.
func (r *Replayer) windowOwnership(testSetID string, cases []*models.TestCase, why string, skipped []models.WindowedMock, stored ...[]*models.Mock) (map[string][]models.MockEntry, []models.MockEntry) {
	out, worker, _ := r.windowOwnershipOf(testSetID, cases, why, skipped, stored...)
	return out, worker
}

// windowOwnershipOf is windowOwnership, and the concurrency its windows
// derive (models.WindowMappings.Groups): which tests were open together while
// each call was recorded.
func (r *Replayer) windowOwnershipOf(testSetID string, cases []*models.TestCase, why string, skipped []models.WindowedMock, stored ...[]*models.Mock) (map[string][]models.MockEntry, []models.MockEntry, *setConcurrency) {
	windows := make([]models.TestWindow, 0, len(cases))
	for _, tc := range cases {
		windows = append(windows, models.RecordedWindow(tc))
	}
	capMocks := len(skipped)
	for _, list := range stored {
		capMocks += len(list)
	}
	mocks := make([]models.WindowedMock, 0, capMocks)
	seen := make(map[string]bool, capMocks)
	for _, list := range stored {
		for _, mk := range list {
			if mk == nil || mk.Name == "" || seen[mk.Name] || mk.IsReadThrough() {
				continue
			}
			seen[mk.Name] = true
			mocks = append(mocks, models.NewWindowedMock(mk))
		}
	}
	for _, w := range skipped {
		if w.Name == "" || seen[w.Name] {
			continue
		}
		seen[w.Name] = true
		mocks = append(mocks, w)
	}
	derived := models.DeriveWindowMappingsWith(windows, mocks, models.DeriveOptions{OmitFormattedTimestamps: true})
	out := make(map[string][]models.MockEntry, len(derived.Tests))
	mapped := 0
	for _, tc := range derived.Tests {
		out[tc.ID] = tc.Mocks
		mapped += len(tc.Mocks)
	}
	// No mappings.yaml says which calls keploy record's stop made
	// (MockEntry.AtStop): each worker-scope call recorded after the set's last
	// test ended may be one, so each is marked as one, and judged as a
	// recorded mark is (exactPlan.stopsDerived): the set's end never waits
	// for it, and requires it once keploy has stopped the application.
	// A mock with no place (one built without it) is read by its request
	// time, as the derivation places it.
	lastEnd := models.LastWindowEnd(windows)
	if len(derived.Worker) > 0 && !lastEnd.IsZero() {
		var placed map[string]time.Time
		for _, m := range mocks {
			at := m.Place
			if at.IsZero() {
				at = m.At
			}
			if !at.IsZero() && !at.Before(lastEnd) {
				if placed == nil {
					placed = make(map[string]time.Time)
				}
				placed[m.Name] = at
			}
		}
		if len(placed) > 0 {
			models.MarkAtStop(derived.Worker, placed, lastEnd)
		}
	}
	atStop := 0
	for _, e := range derived.Worker {
		if e.AtStop {
			atStop++
		}
	}
	winMsg := "keploy matched each test case to the dependency calls recorded during its window"
	winNext := "calls that differ from their recording are listed in the report"
	concNext := "if a test fails due to an unexpected or missing dependency call, record the test set one request at a time"
	if provenswitch.On() {
		winMsg = "under KEPLOY_PROVEN each test case of this test set owns the calls recorded inside its own window, as keploy record maps a recording made under the switch"
		winNext = "record the test set again under KEPLOY_PROVEN for a mappings.yaml keploy record writes"
		concNext = "if one of these tests fails with a call it did not make or a call no recorded mock answered, record the test set again under KEPLOY_PROVEN, one request at a time"
	}
	r.logger.Info(winMsg,
		zap.String("testSetID", testSetID),
		zap.String("reason", why),
		zap.Int("numTests", len(out)),
		zap.Int("ownedMocks", mapped),
		zap.Int("workerMocks", len(derived.Worker)),
		zap.Int("workerMocksAfterTheLastTest", atStop),
		zap.String("next_step", winNext))
	if n := len(derived.Concurrent); n > 0 {
		r.logger.Warn("some tests of this test set were recorded while another test's request was still open: a call recorded while two tests were open is owned by the test whose request came first, which may not be the test that made it",
			zap.String("testSetID", testSetID),
			zap.Int("count", n),
			zap.Strings("tests", derived.Concurrent[:min(n, 20)]),
			zap.String("next_step", concNext))
	}
	return out, derived.Worker, concurrencyOf(derived.Groups, out, nil)
}

// newExactPlan is the plan for a set whose test cases own mappings, whose
// worker scope is worker, and whose stored mocks are stored (what the agent
// holds): every stored mock no mapping lists is the pool's. A test case owns
// the stored mocks its mapping lists. One it lists that the agent does not
// hold (a connection failure, which keploy never hands it, or one the store
// pruned) answers nothing: the agent is not asked for it, and the test case
// is judged for it all the same, as a recorded call it did not make
// (unconsumedTestMocks reads the whole mapping). The worker scope is the
// stored data-plane mocks it lists that no test case's mapping lists, in its
// order; it is not the pool's.
func newExactPlan(mappings map[string][]models.MockEntry, worker []models.MockEntry, stored ...[]*models.Mock) *exactPlan {
	return newExactPlanWithExcluded(mappings, worker, nil, stored...)
}

func newExactPlanWithExcluded(mappings map[string][]models.MockEntry, worker []models.MockEntry, excluded map[string]bool, stored ...[]*models.Mock) *exactPlan {
	p := &exactPlan{
		owned: make(map[string][]string, len(mappings)),
	}
	totalStored := 0
	for _, list := range stored {
		totalStored += len(list)
	}
	// held: the stored mocks by name, true for a test mock
	// (models.Mock.OutsideTestScopes: data-plane, and no answer the client
	// never read, nor a recorded HTTP mock answered by egress passthrough,
	// so whatever mapping lists one, neither its test nor the worker scope
	// requires it).
	held := make(map[string]bool, totalStored)
	storedByName := make(map[string]*models.Mock, totalStored)
	for _, list := range stored {
		for _, mk := range list {
			if mk != nil && mk.Name != "" {
				held[mk.Name] = !mk.OutsideTestScopes() && !excluded[mk.Name]
				if _, seen := storedByName[mk.Name]; !seen {
					storedByName[mk.Name] = mk
				}
				if models.IsAnswerPlaced(mk) {
					p.setFlag(mk.Name, exactFlagAnswerPlaced)
				}
			}
		}
	}
	// Reusable worker recordings (user record.workerMocks rules that are not
	// message deliveries, plus read-only non-delivery curated-background
	// entries) are staged in the worker scope so every test may be answered on
	// exact match, even when a test's mapping also lists them. Message
	// deliveries and unmarked writes fail closed and remain per-test owned.
	var reusableWorker map[string]bool
	for _, e := range worker {
		if e.Name == "" {
			continue
		}
		dataPlane, isStored := held[e.Name]
		if !isStored || !dataPlane {
			continue
		}
		mk := storedByName[e.Name]
		if (models.IsWorkerRuleEntry(e) && !models.IsMessageDelivery(mk)) ||
			(models.IsCuratedBackgroundEntry(e) && models.CanServeCuratedAsSession(mk)) {
			if reusableWorker == nil {
				reusableWorker = make(map[string]bool)
			}
			reusableWorker[e.Name] = true
		}
	}
	liftSessionCalls := !provenswitch.On() && models.SessionCallsDeclared()
	mapped := make(map[string]bool, totalStored)
	for test, entries := range mappings {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			if e.Name == "" || reusableWorker[e.Name] {
				continue
			}
			if liftSessionCalls {
				if mk := storedByName[e.Name]; mk != nil && mk.CoveredBySessionCall() && !models.IsMessageDelivery(mk) {
					continue
				}
			}
			mapped[e.Name] = true
			dataPlane, ok := held[e.Name]
			if !ok {
				continue
			}
			names = append(names, e.Name)
			p.ownsTestMocks = p.ownsTestMocks || dataPlane
		}
		p.owned[test] = names
	}
	if len(worker) > 0 {
		p.worker = make([]models.MockEntry, 0, len(worker))
		p.workerSet = make(map[string]struct{}, len(worker))
	}
	for _, e := range worker {
		if e.Name == "" || mapped[e.Name] {
			continue
		}
		// A protocol-phase mock is never required. One the agent does not
		// hold is required all the same, as a test case's own is: a
		// recorded call the application never makes fails the set, and one
		// it makes misses. A kind no assertion covers (DNS, a connection
		// failure) is not.
		dataPlane, isStored := held[e.Name]
		if (isStored && !dataPlane) || (!isStored && isUnassertedMockEntry(e, nil)) {
			continue
		}
		if !isStored {
			// User worker-rule entries that are not held (or were pruned) are
			// never required at set end; skip staging them as unheld required.
			if models.IsWorkerRuleEntry(e) {
				continue
			}
			p.setFlag(e.Name, exactFlagUnheld)
		}
		if reusableWorker[e.Name] {
			// Reachable from test 1 onward regardless of which test recorded
			// it, and optional so set end never fails if a cold worker did not
			// call it.
			e.Place = ""
			e.Optional = true
		}
		mapped[e.Name] = true
		p.worker = append(p.worker, e)
		p.workerSet[e.Name] = struct{}{}
		if mk := storedByName[e.Name]; mk != nil && models.IsIdleAnswer(mk) {
			p.setFlag(e.Name, exactFlagIdle)
		}
		if e.Optional {
			p.setFlag(e.Name, exactFlagOptional)
		}
	}
	// Reuse mapped to deduplicate pool entries without allocating a second map.
	for _, list := range stored {
		for _, mk := range list {
			if mk == nil || mk.Name == "" || mapped[mk.Name] {
				continue
			}
			mapped[mk.Name] = true
			p.pool = append(p.pool, mk.Name)
		}
	}
	return p
}

// promoteSyncStartupPool promotes unowned pre-first-test start-up recordings
// and between-test gap recordings from p.pool into p.worker (with Optional:
// true) for sets using explicit test mappings (such as recordings made with
// --sync) without background rules.
//
// Start-up recordings (named in startupNames or placed before cutoff, where
// cutoff is the earlier of the earliest remaining test and the set's earliest
// ever-recorded test) get Place "" so they answer from app start. Recordings
// placed strictly after the first remaining test and outside every remaining
// test's window get Place set to the preceding remaining test, matching
// DeriveWindowMappings. Recordings placed in [cutoff, firstRemaining) (such as
// calls from early tests removed by deduplication) stay in p.pool so they do
// not leak into remaining tests as start-up traffic.
func (p *exactPlan) promoteSyncStartupPool(cutoff time.Time, testCases []*models.TestCase, startupNames []string, excluded map[string]bool, stored ...[]*models.Mock) {
	if p == nil || len(p.pool) == 0 {
		return
	}
	var startupSet map[string]bool
	if len(startupNames) > 0 {
		startupSet = make(map[string]bool, len(startupNames))
		for _, n := range startupNames {
			if n != "" {
				startupSet[n] = true
			}
		}
	}
	firstRemaining := firstRecordedTestStart(testCases)
	if cutoff.IsZero() && firstRemaining.IsZero() && len(startupSet) == 0 {
		return
	}
	type winSpan struct {
		id    string
		start time.Time
		end   time.Time
	}
	var wins []winSpan
	for _, tc := range testCases {
		w := models.RecordedWindow(tc)
		if w.Start.IsZero() {
			continue
		}
		end := w.End
		if end.IsZero() || end.Before(w.Start) {
			end = w.Start
		}
		wins = append(wins, winSpan{id: w.TestCase, start: w.Start, end: end})
	}
	sort.SliceStable(wins, func(i, j int) bool { return wins[i].start.Before(wins[j].start) })

	byName := make(map[string]*models.Mock)
	for _, list := range stored {
		for _, mk := range list {
			if mk != nil && mk.Name != "" {
				if _, seen := byName[mk.Name]; !seen {
					byName[mk.Name] = mk
				}
			}
		}
	}
	keptPool := make([]string, 0, len(p.pool))
	for _, name := range p.pool {
		mk := byName[name]
		if mk == nil || mk.OutsideTestScopes() || excluded[name] || mk.IsAsync() || mk.ServedAsSessionCall() {
			keptPool = append(keptPool, name)
			continue
		}
		place := models.PlaceOf(mk)
		isBoot := startupSet[name] || (!cutoff.IsZero() && !place.IsZero() && place.Before(cutoff))
		workerPlace := ""
		promote := isBoot
		if !promote && !place.IsZero() && !firstRemaining.IsZero() && !place.Before(firstRemaining) && len(wins) > 0 {
			// Check whether place falls strictly in a gap between remaining
			// test windows (not inside any remaining window).
			inWindow := false
			prevID := ""
			for _, w := range wins {
				if w.start.After(place) {
					break
				}
				if !w.end.Before(place) {
					inWindow = true
					break
				}
				prevID = w.id
			}
			if !inWindow && prevID != "" {
				promote = true
				workerPlace = prevID
			}
		}
		if !promote {
			keptPool = append(keptPool, name)
			continue
		}
		p.worker = append(p.worker, models.MockEntry{
			Name:     name,
			Kind:     string(mk.Kind),
			Place:    workerPlace,
			Optional: true,
		})
		if p.workerSet == nil {
			p.workerSet = make(map[string]struct{})
		}
		p.workerSet[name] = struct{}{}
		if models.IsIdleAnswer(mk) {
			p.setFlag(name, exactFlagIdle)
		}
		p.setFlag(name, exactFlagOptional)
		if !isBoot {
			if p.promotedGap == nil {
				p.promotedGap = make(map[string]bool)
			}
			p.promotedGap[name] = true
		}
	}
	p.pool = keptPool
}

// endLearning ends the set's learn step on the agent from the plan's next
// filter on (models.MockFilterParams.LearnEnded): a retry cycle of record's
// full round runs the passing test cases again out of their recorded order,
// so it is judged and learns nothing. It stays ended for the rest of the set,
// the deferred streaming pass included, which goes back to an earlier window
// too: a set's learning is its first cycle's, and a streaming test case of a
// set that ran retry cycles, whose one run is that pass, learns nothing (one
// whose pass needs drift learned fails there). A set with no retry cycle ends
// it before that pass when a streaming test case was recorded before a test
// case that ran ahead of it: the pass then runs out of recorded order too.
// The retry cycles, and a streaming pass so run out of recorded order, are
// judged with what the round keeps of the first cycle's learning
// (serveFirstCycleLearned). A test whose consume a parser learned
// on all the same once it ended (MockState.LearnedAfterEnd: a parser that
// does not read the end) has no verdict, and its row says why
// (markLearnedAfterEnd): nothing keeps that learning. A no-op on a nil plan
// (no exact serving: no agent learns).
func (p *exactPlan) endLearning() {
	if p != nil {
		p.learnEnded = true
	}
}

// endFirstCycleLearning ends the set's learn step on the agent before its
// first retry cycle (endLearning), with the pool served again ahead of next,
// the cycle's first test case: its filter ends the learn step before the
// agent settles the calls made since the first cycle's last test, so what the
// learn step learned of them is decided by then. It returns what they
// consumed, read now: the first cycle's, kept with what it learned. Without
// exact serving or instrumentation it ends the plan's learn step only, and
// reads nothing.
func (r *Replayer) endFirstCycleLearning(ctx context.Context, plan *exactPlan, next string) ([]models.MockState, error) {
	plan.endLearning()
	if plan == nil || !r.instrument {
		return nil, nil
	}
	if err := r.serveExactPool(ctx, plan, next); err != nil {
		return nil, err
	}
	return r.hookImpl.GetConsumedMocks(ctx)
}

// serveFirstCycleLearned has the agent serve the set's retry cycles what the
// replay keeps of its first cycle's learning (kept, by mock name), or the
// deferred streaming pass of a set with none, run out of recorded order,
// what the set's other test cases learned: the pool served again ahead of
// next, the cycle's (or the pass's) first test case, its filter
// carrying, with the learn step ended, every state of kept that carries
// learning, in name order (models.MockFilterParams.Learned). A test that
// passed in the first cycle only through drift its learn step learned is so
// judged with it in the retry cycles, as the next keploy test is once it is
// persisted. A no-op without exact serving or instrumentation, or when kept
// carries no learning.
func (r *Replayer) serveFirstCycleLearned(ctx context.Context, plan *exactPlan, next string, kept map[string]models.MockState) error {
	if plan == nil || !r.instrument {
		return nil
	}
	learned := carriesLearning(kept)
	if len(learned) == 0 {
		return nil
	}
	return r.serveExactPoolWith(ctx, plan, next, learned)
}

// carriesLearning is, in name order, every state of states that carries
// learned noise, variables, binds or clock reads.
func carriesLearning(states map[string]models.MockState) []models.MockState {
	var out []models.MockState
	for _, st := range states {
		if len(st.ReqBodyNoise) > 0 || st.AutoLearnedNoise != "" || len(st.Variables) > 0 || len(st.Binds) > 0 || len(st.Clocks) > 0 {
			out = append(out, st)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// exactTestReleaser is implemented by instrumentations whose agent supports
// holding a test's view in pre-send mode until the request is about to be sent.
type exactTestReleaser interface {
	ReleaseExactTest(ctx context.Context, testName string, notBefore time.Time) error
}

// serveExactTest opens test case name on the agent, served exactly its own
// mocks, with what its opening carries (testOpening).
func (r *Replayer) serveExactTest(ctx context.Context, plan *exactPlan, name string, open testOpening) error {
	plan.begin(name)
	plan.noteOverlapBegin(name)
	plan.lastEndedTest = ""
	plan.testView = name
	ex := &models.ExactServing{Test: name, Owned: plan.ownedServing(name)}
	// keploy record's full round: the recordings it shares with the tests
	// that ran beside it, after its own.
	ex.Concurrent = plan.concurrentServing(name)
	if _, canRelease := r.instrumentation.(exactTestReleaser); canRelease && !plan.hasMessageDelivery(name) {
		ex.PreSend = true
		ex.PreSendKeep = plan.inFlightBgNamesFor(name)
	}
	params := models.MockFilterParams{
		OpenTestID:               name,
		Variables:                open.vars,
		TestRequest:              open.request,
		OpenTestRequest:          open.openRequest,
		AbsentPropagatedHeaders:  open.absentPropagated,
		AbsentHopMintedHeaders:   open.absentHopMinted,
		AbsentMintedAgentKeys:    open.absentMintedKeys,
		ExcusedAbsentHeaderNames: open.excusedAbsentNames,
		TolerateAbsentHeaderKeys: !provenswitch.On() && open.tolerateAbsentHeaderKeys,
		Exact:                    ex,
		LearnEnded:               plan.learnEnded,
		ConsumedRewinds:          plan.rewinds,
	}
	err := r.sendFilter(ctx, params)
	if err != nil {
		utils.LogError(r.logger, err, "failed to serve the test case its own mocks", zap.String("testCase", name))
		return err
	}
	return nil
}

// releaseExactTestBeforeSend releases the agent's pre-send gate right before
// SimulateRequest sends testName's request. When the agent clock offset is
// synced, it passes the current request-send cutoff (now + off - unc); the
// agent caps notBefore at its own receipt time so a stale clock offset can
// never hold back the opening test's immediate first calls.
func (r *Replayer) releaseExactTestBeforeSend(ctx context.Context, testName string) {
	if r == nil || r.exact == nil || r.noAgent || testName == "" || r.exact.hasMessageDelivery(testName) {
		return
	}
	rel, ok := r.instrumentation.(exactTestReleaser)
	if !ok {
		return
	}
	var notBeforeAgent time.Time
	if cr, ok := r.instrumentation.(pkg.AgentClockOffsetReader); ok {
		if off, unc, synced := cr.AgentClockOffset(); synced {
			if unc < 0 {
				unc = 0
			}
			notBeforeAgent = time.Now().Add(off - unc)
		}
	}
	err := rel.ReleaseExactTest(ctx, testName, notBeforeAgent)
	if err != nil && ctx.Err() == nil {
		if !notBeforeAgent.IsZero() {
			if cr, ok := r.instrumentation.(pkg.AgentClockOffsetReader); ok {
				if off, unc, synced := cr.AgentClockOffset(); synced {
					if unc < 0 {
						unc = 0
					}
					notBeforeAgent = time.Now().Add(off - unc)
				}
			}
		}
		err = rel.ReleaseExactTest(ctx, testName, notBeforeAgent)
	}
	if err != nil {
		r.logger.Warn("failed to release pre-send exact test gate", zap.String("testCase", testName), zap.Error(err))
	}
}

// nextExactTest is the test case a replay loop opens after the one that just
// ended: the first of rest it serves (a test selected, when a selection is
// set, neither ignored nor refused). "" when none of rest is: what opens next
// is then not known yet (another retry cycle, or the deferred streaming
// pass), and serveExactAhead names it at its loop head.
func nextExactTest[V any](rest []*models.TestCase, selected, ignored map[string]bool, refused map[string][]V) string {
	for _, tc := range rest {
		if _, ok := selected[tc.Name]; !ok && len(selected) != 0 {
			continue
		}
		if ignored[tc.Name] {
			continue
		}
		if len(refused[tc.Name]) > 0 {
			continue
		}
		return tc.Name
	}
	return ""
}

// serveExactAhead names test case name's calls in flight when it began, at the
// head of the loop that opens it, when the pool call before it did not name
// them: what opens next was not known then (a retry cycle's first test case,
// the streaming pass's), or the one it named did not open (a base path that
// failed). The pool answers them until it opens. A no-op when the latest pool
// call named them, or name has none.
func (r *Replayer) serveExactAhead(ctx context.Context, plan *exactPlan, name string) {
	if plan == nil || plan.aheadNamed == name || len(plan.ahead[name]) == 0 {
		return
	}
	if err := r.serveExactPool(ctx, plan, name); err != nil {
		r.logger.Debug("could not name the next test case's calls in flight when it begins; they answer once it opens",
			zap.String("testCase", name), zap.Error(err))
	}
}

// drainAnsweredInGap reads, as test case name opens, what the gap before it
// answered of its calls in flight: ServeExactTest flags them consumed as it
// opens, and they are read here, before its request is sent, so that a drain
// after the request holds what the request consumed alone. Nothing is read
// when the pool call before it named none of its calls (plan.aheadNamed): no
// answer is flagged at its open.
func (r *Replayer) drainAnsweredInGap(ctx context.Context, plan *exactPlan, name string) ([]models.MockState, error) {
	if plan == nil || plan.aheadNamed != name || len(plan.ahead[name]) == 0 {
		return nil, nil
	}
	return r.hookImpl.GetConsumedMocks(ctx)
}

// serveExactPool serves the set's pool again, once a test case's
// consumption is read: a call the application makes between test cases is
// the pool's, but for one of next's mocks in flight when it begins
// (exactPlan.ahead), which answers as next's. next is the test case the
// replay opens next, "" for none.
func (r *Replayer) serveExactPool(ctx context.Context, plan *exactPlan, next string) error {
	return r.serveExactPoolWith(ctx, plan, next, nil)
}

// serveExactPoolWith is serveExactPool, its filter carrying learned
// (models.MockFilterParams.Learned) when it is not empty.
func (r *Replayer) serveExactPoolWith(ctx context.Context, plan *exactPlan, next string, learned []models.MockState) error {
	err := r.serveExactPoolPassed(ctx, plan, next, learned, 0)
	if err != nil {
		utils.LogError(r.logger, err, "failed to serve the test set's pool between test cases")
	}
	return err
}

// serveExactPoolPassed is serveExactPoolWith, its filter saying that the run
// has passed the first passed test cases of its order when passed is not 0
// (models.ExactServing.Passed, passExactRun). It logs nothing: its caller
// says what the agent not taking the call means.
func (r *Replayer) serveExactPoolPassed(ctx context.Context, plan *exactPlan, next string, learned []models.MockState, passed int) error {
	if plan == nil {
		return nil
	}
	// Named only once the agent has them: a test case whose naming failed
	// is named again at its loop head (serveExactAhead).
	plan.aheadNamed = ""
	if plan.testView != "" {
		plan.lastEndedTest = plan.testView
	}
	ahead, trailing := plan.poolAheadAndTrailingFor(next)
	err := r.instrumentation.UpdateMockParams(ctx, models.MockFilterParams{Exact: &models.ExactServing{Ahead: ahead, Trailing: trailing, Passed: passed}, LearnEnded: plan.learnEnded, Learned: learned, ConsumedRewinds: plan.rewinds})
	if err != nil {
		return err
	}
	plan.aheadNamed = next
	plan.testView = ""
	return nil
}

// passEndUnconfirmedMsg is the line keploy test logs when the agent does not
// take the call that tells it a pass of the set's run passed the test cases
// it skipped after the last one it ran (passExactRun).
const passEndUnconfirmedMsg = "keploy could not confirm that the agent took the end of the test set's pass: the worker-scope recordings placed after the test cases the run skipped after the last one it ran may answer no call the application makes after its last test case"

// passExactRun tells the agent, as a pass of the set's run ends with every
// test case it meant to take up taken up, that the run has passed the test
// cases of its order that pass holds (models.ExactServing.Passed): the main
// loop's (those before the streaming ones) when the streaming pass runs after
// it (streamingNext), else all of them. A test case the run skipped after the
// last one it opened then reaches the worker-scope mocks placed after it, for
// the calls the application makes after its last test case. Said on a pool
// call, as between test cases, and naming no test case's calls in flight: a
// later pass names its first test case's at its loop head
// (serveExactAhead). A no-op with no plan, when the staging handed the agent
// no order, when the agent was told as much already (a retry cycle's end),
// or once the run's context has ended (the application stopped in the pass's
// last test case, or the user stopped the run): no call comes after it. A
// pass that stopped part way says nothing (its caller's check): the test
// cases it did not take up stay unpassed.
func (r *Replayer) passExactRun(ctx context.Context, plan *exactPlan, streamingNext bool) {
	if plan == nil || !plan.ordered || ctx.Err() != nil {
		return
	}
	n := len(plan.order)
	if streamingNext {
		n = plan.mainPass
	}
	if n <= plan.passed {
		return
	}
	// The agent's answer cannot tell a call it did not take from one it took
	// whose settling it could not verify (the gap after the pass's last test
	// case): it has passed the test cases then all the same. So the line says
	// what may follow, once; the next pass end that comes (a retry cycle's,
	// the streaming pass's) tells the agent again.
	if err := r.serveExactPoolPassed(ctx, plan, "", nil, n); err != nil {
		r.logger.Warn(passEndUnconfirmedMsg, zap.Int("passed", n), zap.Error(err))
		return
	}
	plan.passed = n
}

// endStreamOnFailure logs the pool call a streamed test case that failed
// makes as it ends (endStream), when the agent did not take it: the test
// case has failed already, and the next one's loop head serves the pool
// again before it begins (poolBeforeBegin), or stops the set.
func endStreamOnFailure(logger *zap.Logger, name string, err error) {
	if err != nil {
		logger.Warn("keploy could not serve the test set's pool as a failed streaming test case ended; it serves it again before the next test case begins",
			zap.String("testCase", name), zap.Error(err))
	}
}

// poolBeforeBegin serves the pool before test case name begins, when the
// agent may still serve the last test case's own view: a test case that
// ended on an exit that served no pool, or whose pool call the agent did not
// take. Beginning name opens its capture window, and with it the learn
// step's running test on the agent (Proxy.ContinueTestErrorCapture): over
// the last test case's view, the agent's tracker files what that test case
// served as served before name, while the store still answers name's calls
// with the last one's recordings, so a value the last test case's recording
// held read as noise onto one of its own. An error when the pool cannot be
// served: name must not begin then. A no-op for no plan, or when the latest
// pool call succeeded.
func (r *Replayer) poolBeforeBegin(ctx context.Context, plan *exactPlan, name string) error {
	if plan == nil || plan.testView == "" {
		return nil
	}
	last := plan.testView
	if err := r.serveExactPool(ctx, plan, name); err != nil {
		return fmt.Errorf("keploy could not serve the test set's pool after test case %s, so it did not begin test case %s over %s's mocks: %w", last, name, last, err)
	}
	return nil
}

// logStoppedBeforeTest says, where it happens, that keploy stopped a set
// because it did not begin a test case on its agent under exact serving
// (poolBeforeBegin, openTestErrorCapture), and why. It says nothing of the
// set's verdict, which the set's end gives (logNotBegun): an agent that
// refuses while the app runs on is said even when the set ends with the
// app's status, or a failed post-script ends it before its end.
func (r *Replayer) logStoppedBeforeTest(testSetID string, err error) {
	r.logger.Warn("keploy did not begin a test case on its agent, so it stopped the test-set before that test case",
		zap.String("test-set", testSetID),
		zap.String("reason", err.Error()))
}

// logNotBegun says, at the end of a set keploy stopped because it did not
// begin a test case on its agent under exact serving (poolBeforeBegin,
// openTestErrorCapture), that the set is not judged, why, and what to do.
func (r *Replayer) logNotBegun(testSetID string, err error) {
	// Not utils.LogError, which drops an error that wraps context.Canceled:
	// a set marked not judged is always said.
	r.logger.Error("test-set is not judged: keploy did not begin one of its test cases on its agent, so it stopped the set before that test case; the run goes on to the next test-set",
		zap.String("test-set", testSetID),
		zap.String("reason", err.Error()),
		zap.String("next_step", "check the agent's log for why it did not answer and whether it is still running, then run the test-set again"))
}

// The settings exact serving deletes (design v14 §10, U18 rows):
// under the proven switch each is ignored, said once per run, and never
// weakens a verdict. The flip deletes them.

// statefulMocksDisabled is test.disableStatefulMocks, ignored under the
// switch: a test's own mocks answer once each in recorded order, and the
// pool keeps its cursors.
func (r *Replayer) statefulMocksDisabled() bool {
	if !r.config.Test.DisableStatefulMocks {
		return false
	}
	if provenswitch.On() {
		r.noteIgnored("disableStatefulMocks", "a test's own mocks answer once each, in recorded order")
		return false
	}
	return true
}

// removeUnusedMocks is test.removeUnusedMocks, ignored under the switch: a
// passing test leaves no test mock unconsumed, so pruning would only delete
// pool mocks another run may need (preserveFailedMocks goes with it).
func (r *Replayer) removeUnusedMocks() bool {
	if !r.config.Test.RemoveUnusedMocks {
		return false
	}
	if provenswitch.On() {
		r.noteIgnored("removeUnusedMocks (--remove-unused-mocks)", "a passing test leaves none of its mocks unconsumed, and the pool's are other runs' too")
		return false
	}
	return true
}

// noteIgnored says once per run that setting does not apply in exact mode.
func (r *Replayer) noteIgnored(setting, why string) {
	if _, said := r.ignoredSaid.LoadOrStore(setting, true); said {
		return
	}
	msg := setting + " is ignored: " + why
	if provenswitch.On() {
		msg = setting + " is ignored under KEPLOY_PROVEN: " + why
	}
	r.logger.Warn(msg,
		zap.String("next_step", "remove it from the configuration or the command line"))
}

// noteOwnsNothing says once per set that no test case of testSetID owns a
// test mock: every call a test case makes to a dependency misses.
func (r *Replayer) noteOwnsNothing(testSetID string) {
	if r.exact == nil || r.exact.ownsTestMocks {
		return
	}
	if !provenswitch.On() {
		// In default mode only warn when the set actually has recorded calls.
		if len(r.exact.pool) == 0 && len(r.exact.worker) == 0 {
			return
		}
		r.logger.Warn("no test case in this test set is mapped to any recorded dependency call; calls made during tests will be listed in the report",
			zap.String("testSetID", testSetID),
			zap.String("next_step", "record the test set again if your application makes dependency calls during tests"))
		return
	}
	r.logger.Warn("under KEPLOY_PROVEN no test case of this test set owns a recorded call: its mappings.yaml, or with none its test windows, list no data-plane mock the agent holds, so every call a test case makes to a dependency misses",
		zap.String("testSetID", testSetID),
		zap.String("next_step", "record the test set again with this keploy (keploy record writes mappings.yaml)"))
}

// workerStallLimit is the count of wake-ups in a row, with none of the set's
// worker-scope mocks answered, after which the set's end stops waiting for
// them (awaitWorkerScope). It counts wake-ups, not seconds: a starved replay
// starves its watchdog equally, so load alone cannot trip it. At
// workerWakeAfter's delays, 6000 wake-ups span about 600 s, as long as the
// end count's watchdog (design v14's lead decision: 600 wake-ups a second
// apart).
var workerStallLimit = 6000

// workerWakeFirst is how soon the wait for the worker scope first reads what
// the agent consumed, and workerWakeMost the longest it sleeps between two
// reads. A worker call answered as the set's last test ends (a consumer's
// poll answered just after it) is read within about workerWakeFirst, and one
// answered later in the wait at most workerWakeMost after its answer, not at
// the next whole second. A read is one request to the agent, which hands
// back only what was consumed since the read before.
const (
	workerWakeFirst = 10 * time.Millisecond
	workerWakeMost  = 100 * time.Millisecond
)

// workerWakeAfter is how long the wait for the worker scope sleeps before its
// n-th wake-up, from 0: workerWakeFirst, twice as long at each wake-up after
// it, at most workerWakeMost.
func workerWakeAfter(n int) time.Duration {
	d := workerWakeFirst
	for ; n > 0 && d < workerWakeMost; n-- {
		d *= 2
	}
	return min(d, workerWakeMost)
}

// workerWake is how the wait for the worker scope wakes: next is its next
// wake-up, which comes workerWakeAfter(n) after the wait asks for it, n the
// count of wake-ups it asked for before. A test replaces it.
var workerWake = func(context.Context) (func() <-chan time.Time, func()) {
	n := 0
	return func() <-chan time.Time {
		d := workerWakeAfter(n)
		n++
		return time.After(d)
	}, func() {}
}

// awaitWorkerScope waits, at the set's end and before its application is
// stopped, until every worker-scope mock the set's end requires answered by
// then has answered (exactPlan.unansweredWorker, those the recording made
// before its stop; D3): a worker makes its calls in its own time, after the
// last test as well. It never waits for a call marked as one the stop may
// make (MockEntry.AtStop), a mark derived for a set with no mappings.yaml
// included: an application makes such a call only once it is stopped. It
// reads what the agent consumed meanwhile into consumed (through add), as the
// set's end reads it. It returns those still
// unanswered when the run stops waiting: the set's own context ends (its
// application exited, or the user stopped it), or none of them answers
// across workerStallLimit wake-ups in a row. The wake-ups count the
// application's progress on the calls, not keploy's: a call the application
// no longer makes holds the set's end for that many. A read that fails ends
// the wait with its error: what the worker scope answered is then not known,
// and the set is not judged.
func (r *Replayer) awaitWorkerScope(ctx context.Context, plan *exactPlan, consumed map[string]models.MockState, add func([]models.MockState)) ([]string, error) {
	missing := plan.unansweredWorker(consumed, false)
	if len(missing) == 0 {
		return nil, nil
	}
	if provenswitch.On() {
		r.logger.Info("waiting for the test set's worker scope: the calls the application makes on its own that no test owns, which its recording made by the set's end ("+provenswitch.Env+"=1)",
			zap.Int("calls", len(missing)), zap.Strings("mocks", missing[:min(len(missing), 20)]))
	}
	next, stop := workerWake(ctx)
	defer stop()
	stalls := 0
	for {
		select {
		case <-ctx.Done():
			return missing, nil
		case <-next():
		}
		read, err := r.hookImpl.GetConsumedMocks(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return missing, nil
			}
			return missing, err
		}
		add(read)
		now := plan.unansweredWorker(consumed, false)
		if len(now) == 0 {
			return nil, nil
		}
		if len(now) < len(missing) {
			stalls = 0
		} else {
			stalls++
		}
		missing = now
		if stalls >= workerStallLimit {
			return missing, nil
		}
	}
}

// stopsDerivedWhy says, of missing (the worker-scope calls the set's end
// found unanswered), how many are marked as ones the stop may make only
// because no mappings.yaml says which calls keploy record's stop made
// (stopsDerived), and what keploy did with them: "" for none.
func (p *exactPlan) stopsDerivedWhy(missing []string) string {
	n := len(p.derivedAtStop(missing))
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("; %d of them were recorded after the set's last test ended, and the set has no mappings.yaml keploy record wrote to say whether the application made them on its own or as keploy record stopped it, so keploy required them by the set's end, what the application consumed as keploy stopped it included, without waiting for them", n)
}

// unjudgedAtStop is, when keploy did not stop the set's application and
// read what it consumed as it stopped (stopped false), the calls marked as
// ones the stop may make only because no mappings.yaml says which calls
// keploy record's stop made (stopsDerived) that the set's end would require
// of a stopped application and consumed does not hold: the set's end judges
// none of them (unansweredWorker), so it says which. Nil when the
// application was stopped, or under the background rules, which require
// none.
func (p *exactPlan) unjudgedAtStop(consumed map[string]models.MockState, stopped bool) []string {
	if stopped || p == nil || p.background {
		return nil
	}
	return p.derivedAtStop(p.unansweredWorkerOf(consumed, true))
}

// derivedAtStop is, in the order of names, those of names marked as calls
// the stop may make only because no mappings.yaml says which calls keploy
// record's stop made (stopsDerived): none when the set's marks are recorded.
func (p *exactPlan) derivedAtStop(names []string) []string {
	if p == nil || !p.stopsDerived {
		return nil
	}
	marked := map[string]bool{}
	for _, e := range p.worker {
		if e.AtStop {
			marked[e.Name] = true
		}
	}
	var out []string
	for _, name := range names {
		if marked[name] {
			out = append(out, name)
		}
	}
	return out
}

// workerWhy says what a set's end found of its worker scope: the calls its
// recording made that the application never did.
func workerWhy(missing []string) string {
	return fmt.Sprintf("the application never made %d of the calls the test set's worker scope recorded (the calls no test owns: %s)", len(missing), strings.Join(missing[:min(len(missing), 20)], ", "))
}

// warnKeployTestMappingEdits logs one plain warning per set when a
// source: keploy test mappings.yaml has tests: entries that differ from the
// recorded test windows (for example after a user hand-edited tests:), telling
// the user that those entries were not used for serving ownership and how to
// make hand edits count.
func (r *Replayer) warnKeployTestMappingEdits(testSetID string, fileTests, windowTests map[string][]models.MockEntry, filtered, unfiltered []*models.Mock) {
	if r == nil || r.logger == nil || len(fileTests) == 0 {
		return
	}
	reusable := make(map[string]bool)
	var passPorts, passHosts []models.PassThroughRule
	if r.config != nil {
		passPorts = r.config.Record.PassThroughPorts
		passHosts = r.config.Record.PassThroughHosts
	}
	for _, list := range [][]*models.Mock{filtered, unfiltered} {
		for _, m := range list {
			if m == nil || m.Name == "" {
				continue
			}
			if excludedFromTestMockAssertion(m, passPorts, passHosts) || models.ExcludedFromDependencyAssertion(m.Kind) {
				reusable[m.Name] = true
			}
		}
	}
	if !keployTestMappingsDiffer(fileTests, windowTests, reusable) {
		return
	}
	mappingFile := filepath.Join(testSetID, "mappings.yaml")
	if r.config != nil && strings.TrimSpace(r.config.Path) != "" {
		mappingFile = filepath.Join(r.config.Path, mappingFile)
	}
	r.logger.Warn("mappings.yaml was written by 'keploy test', so hand edits in its tests: section were not used for mock serving ownership; remove 'source: keploy test' from mappings.yaml or re-record with 'keploy record --sync' to make them count",
		zap.String("testSetID", testSetID),
		zap.String("file", mappingFile))
}

func keployTestMappingsDiffer(fileTests, windowTests map[string][]models.MockEntry, reusable map[string]bool) bool {
	toSet := func(entries []models.MockEntry) map[string]struct{} {
		s := make(map[string]struct{}, len(entries))
		for _, e := range entries {
			if e.Name == "" || reusable[e.Name] || models.ExcludedFromDependencyAssertion(models.Kind(e.Kind)) {
				continue
			}
			s[e.Name] = struct{}{}
		}
		return s
	}
	allIDs := make(map[string]struct{}, len(fileTests)+len(windowTests))
	for id := range fileTests {
		allIDs[id] = struct{}{}
	}
	for id := range windowTests {
		allIDs[id] = struct{}{}
	}
	for id := range allIDs {
		fs := toSet(fileTests[id])
		ws := toSet(windowTests[id])
		if len(fs) != len(ws) {
			return true
		}
		for name := range fs {
			if _, ok := ws[name]; !ok {
				return true
			}
		}
	}
	return false
}

// piiMaskedStrictNotice returns the set-level report notice emitted when at
// least one test in the set was served an answer carrying PII-masked personal
// data under strict matching.
func (r *Replayer) piiMaskedStrictNotice(served bool) string {
	if !served || !r.exactMatchingForSet() {
		return ""
	}
	return models.PIIMaskedStrictNotice
}
