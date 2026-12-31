package mocknoise

import (
	"sort"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// LearnPlacement identifies which scope a candidate recording belongs to.
// PlacementUnset (zero value) is rejected fail-closed so callers can never
// omit scope classification.
type LearnPlacement uint8

const (
	PlacementUnset LearnPlacement = iota
	PlacementOwnScope
	PlacementOtherPause
	PlacementOtherTest
)

// LearnLeafExtractor selects how EvaluateLearnGuard extracts leaf values from
// recorded and live bodies. Its zero value is invalid and fails closed; callers
// must construct it with JSONBodyLeafExtractor or CustomLeafExtractor.
type LearnLeafExtractor struct {
	useJSON bool
	fn      func(body []byte, paths []string, add func(path, value string)) bool
}

// JSONBodyLeafExtractor selects the built-in JSON body leaf indexer (including
// full unreportedJSONLeafDiffs and structural wildShapes collision checks).
func JSONBodyLeafExtractor() LearnLeafExtractor {
	return LearnLeafExtractor{useJSON: true}
}

// CustomLeafExtractor wraps a protocol-specific leaf extractor that emits every
// leaf value through add(path, value). Returning false fails closed.
func CustomLeafExtractor(fn func(body []byte, paths []string, add func(path, value string)) bool) LearnLeafExtractor {
	return LearnLeafExtractor{fn: fn}
}

func (e LearnLeafExtractor) valid() bool {
	return e.useJSON || e.fn != nil
}

// LearnServeRecording holds one recording of the shape together with every
// required ownership, usage, concurrency, and match flag. Its fields are
// unexported so callers must construct it through NewLearnServeRecording (a
// missing flag is a compile-time error, never a silent default).
type LearnServeRecording struct {
	mock           *models.Mock
	recordedBody   []byte
	recordedJSON   *JSONBody
	placement      LearnPlacement
	used           bool
	reusable       bool
	concurrent     bool
	exactMatch     bool
	newIDOnlyMatch bool
	otherFieldVals map[string]string
	projected      bool
	resolve        func() (*models.Mock, bool)
}

func withProjectedResolver(rec LearnServeRecording, resolve func() (*models.Mock, bool)) LearnServeRecording {
	rec.projected = true
	rec.resolve = resolve
	return rec
}

func resolveRecordingForServe(rec LearnServeRecording) (*models.Mock, bool) {
	if !rec.projected {
		return rec.mock, rec.mock != nil
	}
	if rec.resolve == nil {
		return nil, false
	}
	realMock, ok := rec.resolve()
	if !ok || realMock == nil {
		return nil, false
	}
	if rec.mock != nil && rec.mock.Name != "" && realMock.Name != rec.mock.Name {
		return nil, false
	}
	return realMock, true
}

// NewLearnServeRecording constructs one LearnServeRecording with all required
// flags explicitly supplied by the caller.
func NewLearnServeRecording(
	mock *models.Mock,
	recordedBody []byte,
	recordedJSON *JSONBody,
	placement LearnPlacement,
	used bool,
	reusable bool,
	concurrent bool,
	exactMatch bool,
	newIDOnlyMatch bool,
	otherFieldVals map[string]string,
) LearnServeRecording {
	return LearnServeRecording{
		mock:           mock,
		recordedBody:   recordedBody,
		recordedJSON:   recordedJSON,
		placement:      placement,
		used:           used,
		reusable:       reusable,
		concurrent:     concurrent,
		exactMatch:     exactMatch,
		newIDOnlyMatch: newIDOnlyMatch,
		otherFieldVals: otherFieldVals,
	}
}

// LearnServeAdapter defines every protocol-specific hook required by
// LearnServe. Because it is an interface, omitting any hook is a compile-time
// build error rather than a silent nil default.
type LearnServeAdapter interface {
	// LeafExtractor returns either JSONBodyLeafExtractor() or
	// CustomLeafExtractor(fn) with the add(path, value) callback.
	LeafExtractor() LearnLeafExtractor

	// IsOtherCall reports whether cand is structurally or semantically a
	// different call (identity/envelope/operation/topic/acks/transactionalId/
	// key/method mismatch).
	IsOtherCall(cand *models.Mock) bool

	// FinalGate runs the parser's final safety/Rule-5/outside-pause gate on a
	// candidate BEFORE LearnServe returns LearnServeServe. When learning is
	// true, cand is the StampedClone (never the pooled mock).
	FinalGate(cand *models.Mock, learning bool, fromOtherScope bool) bool

	// KnownInOther reports whether val appears in another recording (not
	// chosenMock). Returning complete=false fails closed (DenyOriginIncomplete).
	KnownInOther(chosenMock, val string) (known bool, complete bool)

	// Step2RefusesIDField reports whether Step-2/Rule-5 refuses an ID-class
	// field change (path, recVal -> liveVal) on cand.
	Step2RefusesIDField(cand *models.Mock, path, recVal, liveVal string) bool

	// IsExemptDiff reports whether (path, recVal -> liveVal) on cand is already
	// exempted (e.g. clock/date/UUID-exempt).
	IsExemptDiff(cand *models.Mock, path, recVal, liveVal string) bool

	// NormalizePath canonicalizes a raw diff path (return ("", false) to refuse).
	NormalizePath(path string) (string, bool)

	// ExtraForbidden reports protocol-specific forbidden field names beyond
	// IsForbiddenLearnFieldForKind.
	ExtraForbidden(path string) bool

	// MatchOtherPause reports whether an OtherPause candidate matches the live
	// call's rest and live plain word (new ID aside) in ScopePresentPause.
	MatchOtherPause(cand *models.Mock, exactMatch, newIDOnlyMatch bool) bool

	// Consume atomically claims and records consumption of original (using
	// finished as the served copy carrying any merged Spec.ReqBodyNoise +
	// Spec.Metadata[AutoLearnedNoiseMetaKey] when learned is true).
	//
	// LearnServe calls Consume itself ONLY on tiers that use up a recording
	// once:
	//   - Tier 1a (own unused exact),
	//   - Tier 2 pause shift (ScopePresentPause && otherPauseExactUnused),
	//   - Tier 3 (own unused NewIDOnlyMatch),
	//   - Tier 4 (ScopePresentPause && otherPauseNonEx),
	//   - Tier 5 (guarded learning, passing original=Chosen,
	//     finished=StampedClone, learned=true).
	//
	// LearnServe NEVER calls Consume on reused reads (Tier 1b / Tier 2 reuse)
	// or cross-scope read borrows (UsedOtherTest, or UsedOtherPause in an open
	// test). Returning false signals a concurrent claim loss so LearnServe
	// drops original from further single-use consideration and tries the next
	// eligible candidate without double-serving.
	Consume(original, finished *models.Mock, learned bool) bool
}

// LearnServeOutcome is the three-way decision returned by LearnServe.
type LearnServeOutcome uint8

const (
	// LearnServeNotMine indicates LearnServe did not decide this call (for
	// example listComplete==false, app start, learning off/ended, or no
	// comparable unused own recording): the parser continues with today's
	// existing fallback path.
	LearnServeNotMine LearnServeOutcome = iota
	// LearnServeServe indicates LearnServe selected a candidate, passed
	// FinalGate, and already performed Consume when required (Consumed==true).
	// Served ALWAYS holds the finished *models.Mock ready to serve to the
	// application (equal to StampedClone carrying merged Spec.ReqBodyNoise +
	// AutoLearnedNoiseMetaKey when Learned is true; equal to Chosen when
	// Learned is false). Callers MUST serve Served directly and MUST NOT
	// consume again.
	LearnServeServe
	// LearnServeRefuse indicates a hard safety guard refused this call; the
	// parser MUST refuse and never fall back to guessing or learning.
	LearnServeRefuse
)

// LearnServeResult carries the complete outcome of LearnServe.
type LearnServeResult struct {
	Outcome        LearnServeOutcome
	Served         *models.Mock
	Chosen         *models.Mock
	StampedClone   *models.Mock
	Consumed       bool
	Learned        bool
	Drift          map[string][]string
	SortedPaths    []string
	DenyReason     LearnDenyReason
	UsedOtherPause bool
	UsedOtherTest  bool
	UsedOtherScope bool

	noticeSetGen   uint64
	noticeKind     models.Kind
	noticeShapeKey string
}

// EmitNotice logs the one-per-set learn notice (first time at Warn, subsequent
// repeats at Debug) via EmitLearnNoticeOnce. Because LearnServe already
// completed Consume before returning LearnServeServe, callers may invoke
// EmitNotice immediately when Outcome == LearnServeServe.
func (r LearnServeResult) EmitNotice(logger *zap.Logger) {
	if logger == nil || r.Outcome != LearnServeServe || !r.Learned || r.Chosen == nil || len(r.SortedPaths) == 0 {
		return
	}
	EmitLearnNoticeOnce(logger, r.noticeSetGen, r.noticeKind, r.noticeShapeKey, r.Chosen.Name, r.SortedPaths)
}

// LearnServe runs the complete shared pass-1 selection and guarded learning
// order in one place:
//  1. Before first test (ScopeBeforeFirstTest) or incomplete recording list
//     (listComplete == false): no learning, return LearnServeNotMine so today's
//     path handles the call.
//  2. Scan ALL recordings of the shape (including used and other-call entries)
//     for concurrent presence, validate placement, and run adapter.IsOtherCall.
//  3. Enforce strict precedence (every equal recording before any look-alike,
//     every candidate verified by adapter.FinalGate before serving):
//     - Tier 1 (exact): own unused exact -> (in open test) own reused exact read.
//     - Tier 2 (step b): all remaining equal recordings (other-pause unused,
//     other-test reusable reads, own-pause reused exact, other-pause reused).
//     - Tier 3 (own unused look-alike): own unused NewIDOnlyMatch.
//     - Tier 4 (pause shift): other-pause non-exact shift in ScopePresentPause.
//     - Tier 5 (guarded learning): EvaluateLearnGuard over unused own-scope
//     recordings in canonical recorded order, fail-closed on incomplete
//     KnownInOther, and verified by adapter.FinalGate(StampedClone, true, false).
func LearnServe(
	engine *Engine,
	kind models.Kind,
	scope LearnScope,
	shapeKey string,
	setGen uint64,
	learnEnded bool,
	testDirty bool,
	liveBody []byte,
	liveJSON *JSONBody,
	userNoise map[string][]string,
	origin dynamicval.Options,
	inbound *dynamicval.KnownSet,
	recordings []LearnServeRecording,
	listComplete bool,
	adapter LearnServeAdapter,
) LearnServeResult {
	if scope == ScopeBeforeFirstTest {
		return LearnServeResult{Outcome: LearnServeNotMine, DenyReason: DenyBeforeFirstTest}
	}
	if scope != ScopeOpenTest && scope != ScopePresentPause {
		return LearnServeResult{Outcome: LearnServeRefuse, DenyReason: DenyUnsafePathOrValue}
	}
	if !listComplete {
		return LearnServeResult{Outcome: LearnServeNotMine, DenyReason: DenyIncompleteList}
	}
	if adapter == nil {
		return LearnServeResult{Outcome: LearnServeRefuse, DenyReason: DenyUnsafePathOrValue}
	}
	ext := adapter.LeafExtractor()
	if !ext.valid() {
		return LearnServeResult{Outcome: LearnServeRefuse, DenyReason: DenyUnsafePathOrValue}
	}

	isPause := scope == ScopePresentPause
	hasConcurrent := false

	type exactCand struct {
		mock     *models.Mock
		rec      LearnServeRecording
		reusable bool
	}
	type learnServeCand struct {
		mock *models.Mock
		rec  LearnServeRecording
	}

	var (
		inScopeExactUnused    []exactCand
		inScopeExactReuse     []learnServeCand
		otherPauseExactUnused []exactCand
		otherPauseExactReuse  []learnServeCand
		otherTestExactUnused  []learnServeCand
		otherTestExactReuse   []learnServeCand
		inScopeNewID          []learnServeCand
		otherPauseNonEx       []learnServeCand
		guardCands            []LearnCandidate
		guardRecs             []LearnServeRecording
		ownSameCallUnused     int
	)

	for _, c := range recordings {
		if c.mock == nil {
			continue
		}
		if c.placement == PlacementUnset {
			return LearnServeResult{Outcome: LearnServeRefuse, DenyReason: DenyUnsafePathOrValue}
		}
		candConc := c.concurrent || c.mock.TestModeInfo.Concurrent
		if candConc {
			hasConcurrent = true
		}
		identityChanged := adapter.IsOtherCall(c.mock)
		candEntry := learnServeCand{mock: c.mock, rec: c}

		switch c.placement {
		case PlacementOwnScope:
			if c.used {
				if c.reusable && c.exactMatch && !identityChanged {
					inScopeExactReuse = append(inScopeExactReuse, candEntry)
				}
				continue
			}
			guardCands = append(guardCands, LearnCandidate{
				Mock:            c.mock,
				RecordedBody:    c.recordedBody,
				RecordedJSON:    c.recordedJSON,
				IdentityChanged: identityChanged,
				NewIDOnlyMatch:  c.newIDOnlyMatch,
				OtherFieldVals:  c.otherFieldVals,
			})
			guardRecs = append(guardRecs, c)
			if !identityChanged {
				ownSameCallUnused++
				if c.exactMatch {
					inScopeExactUnused = append(inScopeExactUnused, exactCand{mock: c.mock, rec: c, reusable: c.reusable})
				} else if c.newIDOnlyMatch {
					inScopeNewID = append(inScopeNewID, candEntry)
				}
			}

		case PlacementOtherPause:
			if candConc || identityChanged {
				continue
			}
			if c.exactMatch {
				// In an open test, ONLY reusable reads may be borrowed from
				// another pause (never steal an exclusive pause write).
				// In a pause, an unused other-pause recording may also shift.
				if !isPause {
					if c.reusable {
						if !c.used {
							otherPauseExactUnused = append(otherPauseExactUnused, exactCand{mock: c.mock, rec: c, reusable: true})
						} else {
							otherPauseExactReuse = append(otherPauseExactReuse, candEntry)
						}
					}
					continue
				}
				if adapter.MatchOtherPause(c.mock, true, c.newIDOnlyMatch) {
					if !c.used {
						otherPauseExactUnused = append(otherPauseExactUnused, exactCand{mock: c.mock, rec: c, reusable: c.reusable})
					} else if c.reusable {
						otherPauseExactReuse = append(otherPauseExactReuse, candEntry)
					}
				}
				continue
			}
			if isPause && !c.used && adapter.MatchOtherPause(c.mock, false, c.newIDOnlyMatch) {
				otherPauseNonEx = append(otherPauseNonEx, candEntry)
			}

		case PlacementOtherTest:
			if candConc || identityChanged {
				continue
			}
			// Exclusive writes of another test (Reusable=false) are NEVER
			// borrowed across tests.
			if c.exactMatch && c.reusable {
				if !c.used {
					otherTestExactUnused = append(otherTestExactUnused, candEntry)
				} else {
					otherTestExactReuse = append(otherTestExactReuse, candEntry)
				}
			}

		default:
			return LearnServeResult{Outcome: LearnServeRefuse, DenyReason: DenyUnsafePathOrValue}
		}
	}

	pickExactServing := func(cands []exactCand, fromOtherScope, mustConsume bool, onClaimLost func(exactCand)) (*models.Mock, bool, bool) {
		if len(cands) == 0 {
			return nil, false, false
		}
		if len(cands) > 1 {
			sort.SliceStable(cands, func(i, j int) bool {
				return CompareRecordedOrder(cands[i].mock, cands[j].mock) < 0
			})
		}
		anyGateFailed := false
		for _, c := range cands {
			realMock, ok := resolveRecordingForServe(c.rec)
			if !ok {
				return nil, anyGateFailed, true
			}
			if !adapter.FinalGate(realMock, false, fromOtherScope) {
				anyGateFailed = true
				continue
			}
			if mustConsume && !adapter.Consume(realMock, realMock, false) {
				if onClaimLost != nil {
					onClaimLost(c)
				}
				continue
			}
			return realMock, anyGateFailed, false
		}
		return nil, anyGateFailed, false
	}

	pickFirstServing := func(cands []learnServeCand, latestFirst, fromOtherScope, mustConsume bool, onClaimLost func(learnServeCand)) (*models.Mock, bool, bool) {
		if len(cands) == 0 {
			return nil, false, false
		}
		if len(cands) > 1 {
			sort.SliceStable(cands, func(i, j int) bool {
				cmp := CompareRecordedOrder(cands[i].mock, cands[j].mock)
				if latestFirst {
					return cmp > 0
				}
				return cmp < 0
			})
		}
		anyGateFailed := false
		for _, c := range cands {
			realMock, ok := resolveRecordingForServe(c.rec)
			if !ok {
				return nil, anyGateFailed, true
			}
			if !adapter.FinalGate(realMock, false, fromOtherScope) {
				anyGateFailed = true
				continue
			}
			if mustConsume && !adapter.Consume(realMock, realMock, false) {
				if onClaimLost != nil {
					onClaimLost(c)
				}
				continue
			}
			return realMock, anyGateFailed, false
		}
		return nil, anyGateFailed, false
	}

	// Tier 1 (step a): own unused exact first (consumed once); in open tests,
	// latest reusable own exact read next (not consumed). If an own-scope exact
	// candidate fails FinalGate and no candidate in the tier wins, refuse
	// immediately rather than falling through to cross-scope borrowing or
	// Tier 5 learning. If all own unused exact candidates only lost a
	// concurrent Consume race, reusable reads are promoted into
	// inScopeExactReuse and non-reusable writes are dropped from guardCands.
	if len(inScopeExactUnused) > 0 {
		m, anyGateFailed, resFailed := pickExactServing(inScopeExactUnused, false, true, func(c exactCand) {
			dropGuardCand(&guardCands, &ownSameCallUnused, c.mock)
			if c.reusable {
				inScopeExactReuse = append(inScopeExactReuse, learnServeCand{mock: c.mock, rec: c.rec})
			}
		})
		if resFailed {
			return LearnServeResult{Outcome: LearnServeRefuse, DenyReason: DenyResolveFailed}
		}
		if m != nil {
			return LearnServeResult{Outcome: LearnServeServe, Served: m, Chosen: m, Consumed: true}
		}
		if anyGateFailed {
			return LearnServeResult{Outcome: LearnServeRefuse, DenyReason: DenyFinalGateRefused}
		}
	}
	if !isPause && len(inScopeExactReuse) > 0 {
		m, _, resFailed := pickFirstServing(inScopeExactReuse, true, false, false, nil)
		if resFailed {
			return LearnServeResult{Outcome: LearnServeRefuse, DenyReason: DenyResolveFailed}
		}
		if m != nil {
			return LearnServeResult{Outcome: LearnServeServe, Served: m, Chosen: m, Consumed: false}
		}
		return LearnServeResult{Outcome: LearnServeRefuse, DenyReason: DenyFinalGateRefused}
	}

	// Tier 2 (step b): every equal recording wins before any look-alike (0 marks).
	// In ScopePresentPause, shifting an unused other-pause recording consumes it
	// once; in ScopeOpenTest, cross-scope reads are borrowed without consuming.
	if !origin.MockReplay && !hasConcurrent {
		if len(otherPauseExactUnused) > 0 {
			m, _, resFailed := pickExactServing(otherPauseExactUnused, true, isPause, func(c exactCand) {
				if c.reusable {
					otherPauseExactReuse = append(otherPauseExactReuse, learnServeCand{mock: c.mock, rec: c.rec})
				}
			})
			if resFailed {
				return LearnServeResult{Outcome: LearnServeRefuse, DenyReason: DenyResolveFailed}
			}
			if m != nil {
				return LearnServeResult{
					Outcome:        LearnServeServe,
					Served:         m,
					Chosen:         m,
					Consumed:       isPause,
					UsedOtherPause: true,
					UsedOtherScope: true,
				}
			}
		}
		if !isPause {
			if m, _, resFailed := pickFirstServing(otherTestExactUnused, false, true, false, nil); resFailed {
				return LearnServeResult{Outcome: LearnServeRefuse, DenyReason: DenyResolveFailed}
			} else if m != nil {
				return LearnServeResult{
					Outcome:        LearnServeServe,
					Served:         m,
					Chosen:         m,
					Consumed:       false,
					UsedOtherTest:  true,
					UsedOtherScope: true,
				}
			}
			if m, _, resFailed := pickFirstServing(otherPauseExactReuse, true, true, false, nil); resFailed {
				return LearnServeResult{Outcome: LearnServeRefuse, DenyReason: DenyResolveFailed}
			} else if m != nil {
				return LearnServeResult{
					Outcome:        LearnServeServe,
					Served:         m,
					Chosen:         m,
					Consumed:       false,
					UsedOtherPause: true,
					UsedOtherScope: true,
				}
			}
			if m, _, resFailed := pickFirstServing(otherTestExactReuse, true, true, false, nil); resFailed {
				return LearnServeResult{Outcome: LearnServeRefuse, DenyReason: DenyResolveFailed}
			} else if m != nil {
				return LearnServeResult{
					Outcome:        LearnServeServe,
					Served:         m,
					Chosen:         m,
					Consumed:       false,
					UsedOtherTest:  true,
					UsedOtherScope: true,
				}
			}
		}
	}
	if isPause {
		if len(inScopeExactReuse) > 0 {
			m, _, resFailed := pickFirstServing(inScopeExactReuse, true, false, false, nil)
			if resFailed {
				return LearnServeResult{Outcome: LearnServeRefuse, DenyReason: DenyResolveFailed}
			}
			if m != nil {
				return LearnServeResult{Outcome: LearnServeServe, Served: m, Chosen: m, Consumed: false}
			}
			return LearnServeResult{Outcome: LearnServeRefuse, DenyReason: DenyFinalGateRefused}
		}
		if !origin.MockReplay && !hasConcurrent {
			if m, _, resFailed := pickFirstServing(otherPauseExactReuse, true, true, false, nil); resFailed {
				return LearnServeResult{Outcome: LearnServeRefuse, DenyReason: DenyResolveFailed}
			} else if m != nil {
				return LearnServeResult{
					Outcome:        LearnServeServe,
					Served:         m,
					Chosen:         m,
					Consumed:       false,
					UsedOtherPause: true,
					UsedOtherScope: true,
				}
			}
			if m, _, resFailed := pickFirstServing(otherTestExactUnused, false, true, false, nil); resFailed {
				return LearnServeResult{Outcome: LearnServeRefuse, DenyReason: DenyResolveFailed}
			} else if m != nil {
				return LearnServeResult{
					Outcome:        LearnServeServe,
					Served:         m,
					Chosen:         m,
					Consumed:       false,
					UsedOtherTest:  true,
					UsedOtherScope: true,
				}
			}
			if m, _, resFailed := pickFirstServing(otherTestExactReuse, true, true, false, nil); resFailed {
				return LearnServeResult{Outcome: LearnServeRefuse, DenyReason: DenyResolveFailed}
			} else if m != nil {
				return LearnServeResult{
					Outcome:        LearnServeServe,
					Served:         m,
					Chosen:         m,
					Consumed:       false,
					UsedOtherTest:  true,
					UsedOtherScope: true,
				}
			}
		}
	}

	// Tier 3: own unused NewIDOnly look-alike (0 marks, consumed once).
	if len(inScopeNewID) > 0 {
		m, anyGateFailed, resFailed := pickFirstServing(inScopeNewID, false, false, true, func(lost learnServeCand) {
			dropGuardCand(&guardCands, &ownSameCallUnused, lost.mock)
		})
		if resFailed {
			return LearnServeResult{Outcome: LearnServeRefuse, DenyReason: DenyResolveFailed}
		}
		if m != nil {
			return LearnServeResult{Outcome: LearnServeServe, Served: m, Chosen: m, Consumed: true}
		}
		if anyGateFailed {
			return LearnServeResult{Outcome: LearnServeRefuse, DenyReason: DenyFinalGateRefused}
		}
	}

	// Tier 4: pause between tests, non-exact shifted look-alike from another pause (consumed once).
	if isPause && !origin.MockReplay && !hasConcurrent {
		if m, _, resFailed := pickFirstServing(otherPauseNonEx, false, true, true, nil); resFailed {
			return LearnServeResult{Outcome: LearnServeRefuse, DenyReason: DenyResolveFailed}
		} else if m != nil {
			return LearnServeResult{
				Outcome:        LearnServeServe,
				Served:         m,
				Chosen:         m,
				Consumed:       true,
				UsedOtherPause: true,
				UsedOtherScope: true,
			}
		}
	}

	// Tier 5: guarded automatic learning over unused own-scope recordings.
	// a test with a refused or unanswered call (testDirty=true)
	// learns nothing; return LearnServeNotMine(DenyTestDirty) after Tiers 1-4.
	if testDirty {
		return LearnServeResult{Outcome: LearnServeNotMine, DenyReason: DenyTestDirty}
	}
	if len(guardCands) == 0 || ownSameCallUnused == 0 {
		return LearnServeResult{Outcome: LearnServeNotMine, DenyReason: DenyNoCandidate}
	}
	if len(guardCands) > 1 {
		sort.SliceStable(guardCands, func(i, j int) bool {
			return CompareRecordedOrder(guardCands[i].Mock, guardCands[j].Mock) < 0
		})
	}

	knownIncomplete := false
	knownInOther := func(chosenMock, val string) bool {
		known, complete := adapter.KnownInOther(chosenMock, val)
		if !complete {
			knownIncomplete = true
			return true
		}
		return known
	}

	guardReq := LearnGuardRequest{
		Engine:              engine,
		Kind:                kind,
		ShapeKey:            shapeKey,
		SetGen:              setGen,
		Scope:               scope,
		LearnEnded:          learnEnded,
		TestDirty:           testDirty,
		HasConcurrent:       hasConcurrent,
		LiveBody:            liveBody,
		LiveJSON:            liveJSON,
		UserNoise:           userNoise,
		Origin:              origin,
		Inbound:             inbound,
		KnownInOther:        knownInOther,
		Step2RefusesIDField: adapter.Step2RefusesIDField,
		IsExemptDiff:        adapter.IsExemptDiff,
		NormalizePath:       adapter.NormalizePath,
		ExtraForbidden:      adapter.ExtraForbidden,
		ExtractLeafVals:     ext.fn,
		Candidates:          guardCands,
	}

	// Acquire ONE shared immutable Phase-1 result per shape snapshot across
	// concurrent callers (retaining only minimal candidate indices []int, zero
	// per-candidate leaf maps), then materialize one candidate at a time in
	// Phase 2 so live heap per caller stays O(1).
	phase1 := acquireLearnPhase1Result(guardReq)
	if knownIncomplete {
		return LearnServeResult{Outcome: LearnServeRefuse, DenyReason: DenyOriginIncomplete}
	}
	if phase1.earlyDeny.Reason != DenyNone || len(phase1.minimalIndices) == 0 {
		if isLearnServeNotMineReason(phase1.earlyDeny.Reason) {
			return LearnServeResult{Outcome: LearnServeNotMine, DenyReason: phase1.earlyDeny.Reason}
		}
		return LearnServeResult{Outcome: LearnServeRefuse, DenyReason: phase1.earlyDeny.Reason}
	}

	liveRaw := liveBody
	if len(liveRaw) == 0 && liveJSON != nil {
		liveRaw = liveJSON.Raw()
	}
	phase2Extract := newLearnLeafExtractor(guardReq)

	for _, idx := range phase1.minimalIndices {
		if idx < 0 || idx >= len(guardCands) {
			continue
		}
		knownIncomplete = false
		ev, out := evalSingleLearnCand(guardReq, guardCands[idx], liveRaw, phase2Extract)
		if out != candEvalOK {
			continue
		}
		dec := validateEvaluatedLearnCand(guardReq, ev)
		if knownIncomplete {
			return LearnServeResult{Outcome: LearnServeRefuse, DenyReason: DenyOriginIncomplete}
		}
		if dec.Allowed && dec.Chosen != nil && len(dec.Drift) > 0 {
			var (
				winRec LearnServeRecording
				found  bool
			)
			for _, r := range guardRecs {
				if r.mock == dec.Chosen {
					winRec = r
					found = true
					break
				}
			}
			if !found {
				return LearnServeResult{Outcome: LearnServeRefuse, DenyReason: DenyResolveFailed}
			}
			realChosen, ok := resolveRecordingForServe(winRec)
			if !ok {
				return LearnServeResult{Outcome: LearnServeRefuse, DenyReason: DenyResolveFailed}
			}
			clone := CloneWithLearnedNoise(realChosen, dec.Drift)
			if !adapter.FinalGate(clone, true, false) {
				return LearnServeResult{Outcome: LearnServeRefuse, DenyReason: DenyFinalGateRefused}
			}
			if adapter.Consume(realChosen, clone, true) {
				return LearnServeResult{
					Outcome:        LearnServeServe,
					Served:         clone,
					Chosen:         realChosen,
					StampedClone:   clone,
					Consumed:       true,
					Learned:        true,
					Drift:          dec.Drift,
					SortedPaths:    dec.SortedPaths,
					noticeSetGen:   setGen,
					noticeKind:     kind,
					noticeShapeKey: shapeKey,
				}
			}
			// Concurrent claim loss on this candidate: advance to the next
			// minimal index, materializing only one candidate at a time.
			continue
		}
		if isLearnServeNotMineReason(dec.Reason) {
			return LearnServeResult{Outcome: LearnServeNotMine, DenyReason: dec.Reason}
		}
		return LearnServeResult{Outcome: LearnServeRefuse, DenyReason: dec.Reason}
	}
	return LearnServeResult{Outcome: LearnServeNotMine, DenyReason: DenyNoCandidate}
}

func dropGuardCand(cands *[]LearnCandidate, ownSameCallUnused *int, m *models.Mock) {
	s := *cands
	w := 0
	for i := 0; i < len(s); i++ {
		if s[i].Mock == m {
			if !s[i].IdentityChanged && *ownSameCallUnused > 0 {
				*ownSameCallUnused--
			}
			continue
		}
		s[w] = s[i]
		w++
	}
	for i := w; i < len(s); i++ {
		s[i] = LearnCandidate{}
	}
	*cands = s[:w]
}

func isLearnServeNotMineReason(reason LearnDenyReason) bool {
	switch reason {
	case DenyOptionOff,
		DenyBeforeFirstTest,
		DenyLearnEnded,
		DenyTestDirty,
		DenyMockReplay,
		DenyNoCandidate,
		DenyNonComparable,
		DenyIncompleteList,
		DenyExactOrNewIDExists,
		DenyConcurrentPresent:
		return true
	default:
		return false
	}
}
