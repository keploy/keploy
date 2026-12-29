package integrations

import (
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

// ExactServingReader is an optional MockMemDb capability: a store that can
// serve each test exactly its own mocks (the proven switch, design v14
// §5.2). While it does, every read shows one view, which changes as a test
// begins and ends, and a consume the view refuses fails: a test mock that
// already answered, perhaps on another connection, or a mock the view no
// longer shows (one read before a test began or ended, one another consume
// evicted). The agent's MockManager implements it, and every MockMemDb wrapper
// that passes the consume doors through to its store must forward it: one that
// drops it hides exact serving from the parsers it serves, and they take a
// refused consume for failed bookkeeping and answer with the mock. A wrapper
// whose doors never fail (http's answeredOnly) has nothing to forward.
type ExactServingReader interface {
	ExactServing() bool
}

// ExactServing reports whether db serves each test exactly its own mocks now.
// Exact serving can begin and end while a connection is open, so a parser
// asks at each decision that depends on it, never once per connection.
func ExactServing(db MockMemDb) bool {
	es, ok := db.(ExactServingReader)
	return ok && es.ExactServing()
}

// MockReplaySessionReader is an optional MockMemDb capability reporting
// whether the active session is `keploy mock replay`. Set from the session
// (never from an environment variable). Every MockMemDb wrapper that forwards
// matching or value-judge calls to its underlying store must forward it.
type MockReplaySessionReader interface {
	MockReplaySession() bool
}

// MockReplaySession reports whether db belongs to a `keploy mock replay`
// session. Returns false when db is nil or does not implement
// MockReplaySessionReader.
func MockReplaySession(db MockMemDb) bool {
	r, ok := db.(MockReplaySessionReader)
	return ok && r.MockReplaySession()
}

// MockModeReader is an optional MockMemDb capability reporting whether the
// active agent session is running in `keploy mock replay` mode (Agent.MockMode
// == true), independent of KEPLOY_PROVEN.
type MockModeReader interface {
	IsMockMode() bool
}

// IsMockMode reports whether db belongs to a `keploy mock replay` agent
// session (config.Agent.MockMode == true).
func IsMockMode(db MockMemDb) bool {
	r, ok := db.(MockModeReader)
	return ok && r.IsMockMode()
}

// ExactMatchingReader is an optional MockMemDb capability: a store that can
// enforce exact request matching (refusing fuzzy or similarity fallbacks)
// even when no per-test exact view is armed (for example during keploy mock
// replay). Unlike ExactServing, ExactMatching does not imply an exact view is
// installed, so callers that rely on exact-view consumption semantics,
// pass-through scoping, or staging-generation caching keep checking
// ExactServing.
type ExactMatchingReader interface {
	ExactMatchingArmed() bool
}

// ExactMatchingSuppressedReader is retained as an optional MockMemDb capability
// for backward compatibility with older callers. Serving a masked dependency
// answer never disables exact request matching, so stores always report false.
type ExactMatchingSuppressedReader interface {
	ExactMatchingSuppressed() bool
}

// ExactMatching reports whether db enforces exact request matching now, either
// because an exact view is armed (ExactServing) or because exact matching was
// explicitly armed on the store (ExactMatchingReader). A masked dependency
// answer never disables exact matching.
func ExactMatching(db MockMemDb) bool {
	if ExactServing(db) {
		return true
	}
	em, ok := db.(ExactMatchingReader)
	return ok && em.ExactMatchingArmed()
}

// MappedOwnerReader is an optional MockMemDb capability answering whether the
// active test set's mapping file (mappings.yaml, NOT window-derived ownership)
// explicitly assigns mockName to another active test in this set besides the
// currently open test.
//
// Returns false when no test is open (app start, between tests, pre-send, or
// after a test closes -- outside-test rules decide there), when the set has no
// mapping file (window-derived ownership or source: keploy test), when
// mockName belongs to the open test (including a shared recording listed under
// both the open test and another test), when the recorded owner is not a test
// in this set (renamed or omitted test), or when mockName is in worker scope
// (ServeExactWorker / ServeExactWorkerSkipped / worker rules) or pool scope.
// Returns true when a test is open and a mapping file assigns mockName only to
// one or more other tests in this set.
//
// Every MockMemDb wrapper that forwards exact or matching queries to its
// underlying store (heldScope, scopedMockDb) must forward this interface using
// its own view's open test.
type MappedOwnerReader interface {
	MappedToOtherTest(mockName string) bool
}

// MappedToOtherTest reports whether the active test set's mapping file
// explicitly assigns mockName to another active test in this set besides the
// currently open test. Parsers must NOT call MappedToOtherTest directly; call
// BorrowedByChangedCall instead so equal and app-made calls never skip shared
// candidates.
//
// Returns false when db is nil, mockName is empty, db does not implement
// MappedOwnerReader, no test is open, no mapping file is in force, the owner
// is not in this set's test order, or mockName belongs to the open test,
// worker scope, or pool.
func MappedToOtherTest(db MockMemDb, mockName string) bool {
	if db == nil || mockName == "" {
		return false
	}
	r, ok := db.(MappedOwnerReader)
	return ok && r.MappedToOtherTest(mockName)
}

// BorrowedByChangedCall reports whether a call whose value-judge verdict is
// changed (dynamicval.VerdictDifferent or dynamicval.VerdictUnclear) would
// borrow mockName from another active test in this set according to the set's
// mapping file.
//
// Rules for parsers (call ONLY this helper, never raw MappedToOtherTest):
//   - Compare first, ask last. Equal calls and calls differing only by
//     app-made values (own ID, now(), clock-shifted dates), order, or
//     noise-marked fields are NOT changed and must never ask (or pass
//     dynamicval.VerdictAppMinted, which always returns false), including for
//     shared TestModeInfo.Concurrent candidates offered across overlapping
//     tests.
//   - true means "skip this recording and try the next candidate"; it never
//     means "refuse the call".
//   - false only means no mapping file gives mockName to another test in this
//     set; it does not prove mockName belongs to the open test.
//   - Ask with the store the call was held on (heldScope or scopedMockDb),
//     never the bare MockManager, and forward MappedOwnerReader in any wrapper.
//   - Returns false when no test is open (outside-test rules decide there) and
//     when the recorded owner is not a test of this set (renamed or omitted).
//   - Ask once, for the recording you are about to serve, never inside a
//     per-candidate scan loop: live mock replay resolves process ownership
//     through /proc under the registry lock.
func BorrowedByChangedCall(db MockMemDb, mockName string, verdict dynamicval.Verdict) bool {
	if verdict != dynamicval.VerdictDifferent && verdict != dynamicval.VerdictUnclear {
		return false
	}
	return MappedToOtherTest(db, mockName)
}

// ConsumeRefused reports whether MarkMockAsUsed's false for the mock named
// name is a refusal: the mock may not answer, and the parser matches again
// against what the store shows now, or misses.
//
// It is one while db serves exactly, for a named mock. Without exact serving
// MarkMockAsUsed's false only ever said its bookkeeping failed, and the mock
// answers as before. MarkMockAsUsed turns a mock with no name away before it
// asks the view, so that false is bookkeeping too, and refusing it would have
// a parser match it again forever.
//
// It is one too, for any mock, from a store HoldToRound returned that could
// not hold its call to its round (UnheldWhy: the fail-closed store, or a view
// over one). That store refuses every consume and offers no exact serving,
// so read by exact serving alone its false would be bookkeeping, and the
// parser would answer with a recording the hold never let it read. Every
// read of it finds no recording, so a parser that matches again misses,
// and saying so (UnheldNote).
//
// The other doors need no such question. A delete door's false
// (DeleteFilteredMock, DeleteUnFilteredMock, DeleteStartupMock) already says
// that door did not take the mock, with or without exact serving; under exact
// serving every door refuses what the view refuses, so a parser that falls
// through from one to MarkMockAsUsed learns of the refusal there (for a named
// mock).
// UpdateUnFilteredMock's false is never a refusal on its own: under exact
// serving it is also a mock the view shows that the tree it updates does not
// hold, so a parser that updates a reusable mock asks MarkMockAsUsed after it.
func ConsumeRefused(db MockMemDb, name string) bool {
	if UnheldWhy(db) != "" {
		return true
	}
	return name != "" && (ExactServing(db) || (S12Background(db) && InBackground(db, name)))
}

// ExactConcurrentReader is an optional MockMemDb capability under exact
// serving: what the open test's view says of the recordings it shares with
// the tests whose requests were open beside its own at record time
// (models.ExactServing.Concurrent, models.Mock.TestModeInfo.Concurrent on the
// copies it shows). Those recordings answer at most once in the staging, for
// whichever of the tests makes its call first, and a parser's learn step never
// learns against one (another of those tests may have made it): it reads here
// which of them another test took, so a call closest to one is a conflict.
// Only keploy record's full round shares recordings; every other view has
// none, and every answer here is empty.
type ExactConcurrentReader interface {
	// ClaimantOf is the test that answered a call with the shared recording
	// name in the current staging, if one did.
	ClaimantOf(name string) (test string, ok bool)
	// ExactTakenCandidates are, of the open test's shared recordings of kind
	// (every kind for ""), those another test answered a call with: the view
	// shows them no longer, and a parser only compares a call with them. The
	// manager's copies, in recorded order; read-only.
	ExactTakenCandidates(kind models.Kind) []*models.Mock
}

// StagingGenerations is what a store that serves exactly offers a parser that
// keeps an index of what it reads, so the index is built once per staging
// generation instead of on every consume (MockManager.StagingGeneration):
//
//   - StagingGeneration (StagingGenerationByKind for one kind's reads) moves
//     whenever Revision (RevisionByKind) does, except for a consume or a spend
//     under exact serving.
//   - MockSpent reports the mocks such a consume or spend dropped from the
//     reads since the generation began: while one generation holds, a read
//     gives what it gave when the generation began, less those.
//
// So a parser samples the generation, reads, builds its index, and samples it
// again (keeping the index only when both samples agree, as with Revision);
// at lookup it skips any candidate MockSpent reports. The consume it then
// makes is still settled against the view in force, and refused when the mock
// may not answer (ConsumeRefused), so the skip saves a refused consume and
// never decides alone whether a mock answers.
//
// A store held to a call (RoundHolder) reports the generation of what it can
// read: the store's while the staging is still the call's, and
// RestagedGeneration once it moved, when it reads nothing. So an index a
// parser built from a held read the staging moved under is never kept for
// the generation of the set staged after the call, which an unheld read (or
// a call marked after the staging) finds whole. A held store that reads in a
// view other than the one in force (a test's begin or end landed between the
// call's mark and its read) reports a generation of its own
// (ElsewhereGeneration), and MockSpent of the view it reads in: what it reads
// is of no generation another call reads.
type StagingGenerations interface {
	StagingGeneration() uint64
	StagingGenerationByKind(kind models.Kind) uint64
	MockSpent(name string) bool
}

// RestagedGeneration is the staging generation (and the revision) a store held
// to a call (RoundHolder) reports once the staging moved from the call's: it
// reads nothing then, so the generation names the empty set, the same for
// every such call. A store's own generations and revisions count up from zero
// by one per change (a view over a store adds its own small version) and
// never reach it, so no index of a staged set is keyed on it.
const RestagedGeneration uint64 = 1 << 63

// ElsewhereGeneration is where the generations (and the revisions) begin
// that a store held to a call (RoundHolder) reports while it reads in a view
// other than the one in force: a test's begin or end landed between the
// call's mark and its read, and the store reads in the view the call was
// read in. Each such store reports one of its own, the same at each sample
// while it reads there, which no other store reports: what it reads is
// neither the view in force's reads nor another call's, so no index of them
// is kept for another call, and none of the view in force answers it. A
// store's own generations never reach it (RestagedGeneration).
const ElsewhereGeneration uint64 = 1 << 62

// KeptGeneration reports whether gen names reads a parser may keep an index
// of for the calls that sample it: false for RestagedGeneration's empty set
// and for a held store's reads in another view (ElsewhereGeneration), which
// the call reads from the store instead.
func KeptGeneration(gen uint64) bool { return gen < ElsewhereGeneration }

// StagingGenerationOf returns db's staging generation for kind's reads (every
// kind's for ""), and false when db keeps none: the parser then keys its index
// on Revision as before.
func StagingGenerationOf(db MockMemDb, kind models.Kind) (uint64, bool) {
	sg, ok := db.(StagingGenerations)
	if !ok {
		return 0, false
	}
	if kind == "" {
		return sg.StagingGeneration(), true
	}
	return sg.StagingGenerationByKind(kind), true
}

// SharedGen is the generation of the shared part of an open test's reads
// (SharedReads): View names what the test's view shows beyond the trees and
// its own recordings, the same for every test view that shows the same (the
// reached worker scope, the background rules, the kept learning), and Store
// moves on each staging, store into a tree or delete of the kind, never on a
// test's open or close.
type SharedGen struct {
	View, Store uint64
}

// SharedReads is what a store that serves exactly offers a parser whose index
// of the reads would otherwise be built again at each test's open or close,
// which moves the staging generation (StagingGenerations): while a test is
// open its per-test and session reads are the open test's unanswered
// recordings (OwnedUnanswered), which lead each read, then a shared part
// (SharedMocks), which every test's view with the same SharedGen shows alike.
//
//   - GetPerTestMocksInWindow is OwnedUnanswered then perTest less what
//     MockSpent reports.
//   - GetSessionMocks is OwnedUnanswered then session less what MockSpent
//     reports.
//
// The two parts never overlap: the shared part holds none of the test's own
// recordings, answered or not, so each read holds each recording once, and a
// recording the test answered with is in neither.
//
// The shared part is static: it holds what a view spent too, since a spend
// lasts only as long as its view, so a parser keeps one index of it per
// SharedGen and skips at lookup what MockSpent reports. Every method reports
// false (or nothing) while no test is open, and for a store held to a call
// once the staging moved from the call's. SharedGeneration and SharedMocks
// report false, too, while such a store reads in a view other than the one
// in force (RoundHolder, ElsewhereGeneration): a parser keys on the staging
// generation then. The owned reads of such a store are those of the view it
// reads in, while that view is a test's: a call keploy decides after the
// replay began the next test is still its own test's.
//
// A parser builds its index in this order: sample SharedGeneration, read
// SharedMocks, sample SharedGeneration again, and keep the index only when
// both samples agree (and report true). A staging swaps the trees and then
// moves the generation, and SharedMocks never reads between the two, so when
// both samples agree the read is of the trees they name. A parser that reads
// SharedMocks before its first sample may file the trees a staging is
// replacing under the generation that staging moves to, and keep serving
// them until the next move.
//
// The open test's own part can be indexed too: OwnedRecordings is all of the
// test's own recordings, answered or not, in OwnedUnanswered's order, with
// the number of the view that shows them, and the list never changes while
// that number holds (each test's open shows a new one). A parser files them
// once per number, and reads what is left of a bucket with
// OwnedUnansweredAt: OwnedUnanswered is OwnedUnansweredAt of every position.
type SharedReads interface {
	StagingGenerations
	SharedGeneration(kind models.Kind) (SharedGen, bool)
	SharedMocks() (perTest, session []*models.Mock, ok bool)
	OwnedUnanswered() ([]*models.Mock, bool)
	// OwnedRecordings is the open test's own recordings and the number of
	// the view that shows them (for a held store, the test's whose view its
	// call was read in); the caller never changes the list. False while no
	// test is open.
	OwnedRecordings() (view uint64, owned []*models.Mock, ok bool)
	// OwnedUnansweredAt is the positions of at, in OwnedRecordings of the
	// view numbered view, whose recordings have not answered, in at's
	// order. False when that view is not the one OwnedRecordings reads now.
	OwnedUnansweredAt(view uint64, at []int) ([]int, bool)
}

// SharedGenerationOf returns db's SharedGen for kind's reads, and false where
// db offers none now (SharedReads).
func SharedGenerationOf(db MockMemDb, kind models.Kind) (SharedGen, bool) {
	sr, ok := db.(SharedReads)
	if !ok {
		return SharedGen{}, false
	}
	return sr.SharedGeneration(kind)
}

// SharedVariablesReader is an optional capability on a SharedReads store
// reporting whether any recording reachable through SharedMocks (or any active
// kept-learning overlay) may declare Spec.Variables.
type SharedVariablesReader interface {
	SharedHasVariables() bool
}

// SharedHasVariables reports whether db's shared reads may include any
// recording declaring Spec.Variables. Returns true when db does not implement
// SharedVariablesReader (fail-safe).
func SharedHasVariables(db MockMemDb) bool {
	if r, ok := db.(SharedVariablesReader); ok {
		return r.SharedHasVariables()
	}
	return true
}

// Restaged is a store that tells a parser when it lets go of the recordings
// its reads handed out: at a staging (which moves SharedGen's Store) and at
// its Close, never at a store into its trees or a delete from them, whose
// recordings are of the same set. A parser that keeps data built
// from a store's reads (an index of one staging's recordings) asks to be told
// (WhenRestaged), so the data, and the recordings it points at, go with the
// store's own rather than at the parser's next call, which may come only in a
// later set, or never.
type Restaged interface {
	// WhenRestaged runs release once, at the next staging (after its moves)
	// or Close; at once on a closed store. One slot keeps one release: a
	// later one for the same slot replaces it.
	WhenRestaged(slot any, release func())
}

// WhenRestaged asks db to run release once it lets go of the recordings its
// reads handed out (Restaged), and reports false where db does not tell: the
// parser then keeps its data until its next call reads another generation.
func WhenRestaged(db MockMemDb, slot any, release func()) bool {
	r, ok := db.(Restaged)
	if !ok {
		return false
	}
	r.WhenRestaged(slot, release)
	return true
}

// ParserKeep is a store that keeps a parser's data with itself (Keep): the
// data is that store's alone and goes with it. No other store reads it, a
// connection of the store still reads it once the store is closed (reads
// stay legal after Close), and it is collected with the store. It lives as
// long as the store, through every staging and replay session of it: a
// parser lets go of what it keeps itself (WhenRestaged tells it when).
//
// A slot is a comparable value of a type the parser does not export, so no
// two parsers share one. A view over a store that hands the parser the
// store's recordings forwards Keep; over a view that does not, the parser
// keeps its data where it would for a store that keeps nothing.
type ParserKeep interface {
	// Keep returns the value kept for slot, made by mk when slot holds
	// none: one value a slot (two first calls at once may both run mk, and
	// one value is kept). False where the store keeps nothing.
	Keep(slot any, mk func() any) (any, bool)
}

// Keep returns the value db keeps for slot (ParserKeep), made by mk when slot
// holds none, and false where db keeps nothing.
func Keep(db MockMemDb, slot any, mk func() any) (any, bool) {
	k, ok := db.(ParserKeep)
	if !ok {
		return nil, false
	}
	return k.Keep(slot, mk)
}
