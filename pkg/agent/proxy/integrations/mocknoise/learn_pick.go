package mocknoise

import (
	"maps"
	"sort"
	"strings"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// LearnPickAction describes the outcome of PickPass1Learn.
type LearnPickAction uint8

const (
	// LearnPickDeny refuses to serve via pass-1 selection or learning.
	// DenyReason explains why.
	LearnPickDeny LearnPickAction = iota
	// LearnPickServeNoLearn serves Chosen with zero noise marks persisted
	// (exact in-scope recording, exact read recording of another test or exact
	// recording of another pause, own unused new-ID-only recording, or a
	// cross-pause shifted recording whose plain word and rest already match).
	LearnPickServeNoLearn
	// LearnPickServeAndLearn serves Chosen and persists Drift plus the per-field
	// AutoLearnedNoiseMetaKey stamp (pre-built on StampedClone for final gate
	// verification without mutating the pooled mock). Callers must invoke
	// EmitNotice only after final gate verification and claim succeed.
	LearnPickServeAndLearn
)

// LearnPickCandidate is one protocol-neutral candidate recording supplied by a
// parser to PickPass1Learn.
//
// InScope marks a recording belonging to the active open test or present pause.
// OtherPause marks a recording from another pause between tests, and OtherTest
// marks a recording from another test.
// Reusable marks a read/idempotent recording (whether Used=false or Used=true;
// never a waiting/blocking poll such as Kafka fetch, SQS receive, or Redis
// BLPOP). Exclusive writes (Reusable=false) are NEVER borrowed across tests:
// OtherTest candidates participate in step (b) ONLY when Reusable=true.
// When Used=true and Reusable=true, a recording may still satisfy an exact
// match with 0 marks learned (choosing the latest recorded answer; in pauses,
// after all unused tiers in the same scope, and ahead of other-test reads and
// look-alikes). Non-exact guessing and learning always require Used=false.
type LearnPickCandidate struct {
	Mock            *models.Mock
	RecordedBody    []byte
	RecordedJSON    *JSONBody
	InScope         bool
	OtherPause      bool
	OtherTest       bool
	Used            bool
	Reusable        bool
	Concurrent      bool
	IdentityChanged bool
	ExactMatch      bool
	NewIDOnlyMatch  bool
	OtherFieldVals  map[string]string
}

// LearnPickRequest configures PickPass1Learn for any protocol parser.
type LearnPickRequest struct {
	// Guard carries all shared learn-guard parameters forwarded directly to
	// EvaluateLearnGuard. PickPass1Learn populates Guard.Candidates,
	// Guard.HasConcurrent, and Guard.OtherPauseMatch from Candidates.
	Guard LearnGuardRequest

	// Candidates is the protocol's same-shape/same-route candidate pool.
	Candidates []LearnPickCandidate

	// MatchOtherPause optionally reports whether an OtherPause candidate
	// matches the live request's rest and live plain word (new ID aside) for the
	// cross-pause shift rule in ScopePresentPause (ignored in ScopeOpenTest).
	// When nil, PickPass1Learn checks ExactMatch first and NewIDOnlyMatch second
	// among non-concurrent, identity-unchanged OtherPause candidates.
	MatchOtherPause func(cand LearnPickCandidate) bool
}

// LearnPickResult is the single decision returned by PickPass1Learn.
type LearnPickResult struct {
	Action         LearnPickAction
	Chosen         *models.Mock
	StampedClone   *models.Mock
	Drift          map[string][]string
	SortedPaths    []string
	DenyReason     LearnDenyReason
	UsedOtherPause bool
	// UsedOtherTest is true when Chosen came from another test's recording
	// (only possible for Reusable=true reads). Callers receiving
	// UsedOtherTest=true MUST NOT mark Chosen as consumed (Used=true) so the
	// owning test retains its own recording, and callers must set
	// Reusable=true on both unused and used reads so Step (b) can borrow them.
	UsedOtherTest  bool
	UsedOtherScope bool

	noticeSetGen   uint64
	noticeKind     models.Kind
	noticeShapeKey string
}

// EmitNotice logs the one-per-set learn notice (first time at Warn, subsequent
// repeats at Debug) via EmitLearnNoticeOnce. Callers must invoke EmitNotice
// only after final MayServe verification on StampedClone and claim succeed so a
// refused or lost-race learn never consumes the per-set dedup slot.
func (r LearnPickResult) EmitNotice(logger *zap.Logger) {
	if logger == nil || r.Action != LearnPickServeAndLearn || r.Chosen == nil || len(r.SortedPaths) == 0 {
		return
	}
	EmitLearnNoticeOnce(logger, r.noticeSetGen, r.noticeKind, r.noticeShapeKey, r.Chosen.Name, r.SortedPaths)
}

// CompareRecordedOrder orders two mocks in canonical recorded order:
// ReqTimestampMock ascending, then TestModeInfo.ID ascending, then Name ascending.
// Nil mocks sort after non-nil mocks.
func CompareRecordedOrder(a, b *models.Mock) int {
	switch {
	case a == b:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	}
	if !a.Spec.ReqTimestampMock.Equal(b.Spec.ReqTimestampMock) {
		if a.Spec.ReqTimestampMock.Before(b.Spec.ReqTimestampMock) {
			return -1
		}
		return 1
	}
	if a.TestModeInfo.ID != b.TestModeInfo.ID {
		if a.TestModeInfo.ID < b.TestModeInfo.ID {
			return -1
		}
		return 1
	}
	return strings.Compare(a.Name, b.Name)
}

// AttachAutoLearnedNoise merges drift into spec.ReqBodyNoise and stamps the
// exact per-field paths into spec.Metadata[AutoLearnedNoiseMetaKey] using fresh
// maps (copy-on-write; never mutates aliased pooled mock maps).
func AttachAutoLearnedNoise(spec *models.MockSpec, drift map[string][]string) {
	if spec == nil || len(drift) == 0 {
		return
	}
	spec.ReqBodyNoise = MergeLearned(spec.ReqBodyNoise, drift)
	meta := make(map[string]string, len(spec.Metadata)+1)
	maps.Copy(meta, spec.Metadata)
	paths := make([]string, 0, len(drift))
	for k := range drift {
		if t := strings.TrimSpace(k); t != "" {
			paths = append(paths, t)
		}
	}
	sort.Strings(paths)
	if len(paths) > 0 {
		meta[AutoLearnedNoiseMetaKey] = models.MergeAutoLearnedNoiseStamp(
			meta[AutoLearnedNoiseMetaKey],
			models.EncodeAutoLearnedNoiseStamp(paths),
		)
	}
	spec.Metadata = meta
}

// PickPass1Learn runs the shared pass-1 selection and guarded learning flow
// across protocol parsers on top of EvaluateLearnGuard:
//  1. Never learns or shifts across scopes before the first test
//     (ScopeBeforeFirstTest).
//  2. Scans candidates in a single linear pass tracking canonical recorded order
//     (CompareRecordedOrder) and concurrent presence across all candidates.
//  3. Enforces strict precedence (0 marks persisted) - every equal recording
//     wins before any look-alike with a new ID:
//     (a) in-scope unused exact match; in open tests, latest reusable own exact
//     read next,
//     (b) all remaining equal exact recordings (other-test reads require
//     Reusable=true, never exclusive writes; non-MockReplay, non-concurrent for
//     cross-scope reads; both auto-replay and CI modes):
//     in open tests, unused other-pause -> unused other-test -> latest reused
//     other-pause -> latest reused other-test;
//     in pauses, unused other-pause -> latest reused own-pause -> latest reused
//     other-pause -> unused other-test -> latest reused other-test,
//     (c) unused in-scope new-ID-only look-alike,
//     (d) in ScopePresentPause (non-MockReplay, non-concurrent): unused
//     other-pause non-exact shift look-alike (both auto-replay and CI modes).
//  4. Delegates all remaining guards to EvaluateLearnGuard over unused in-scope
//     recordings in canonical recorded order; on approval builds StampedClone
//     via CloneWithLearnedNoise and returns LearnPickServeAndLearn without
//     emitting the notice prematurely (callers invoke res.EmitNotice post-claim).
func PickPass1Learn(req LearnPickRequest) LearnPickResult {
	if req.Guard.Scope == ScopeBeforeFirstTest {
		return LearnPickResult{Action: LearnPickDeny, DenyReason: DenyBeforeFirstTest}
	}

	hasConcurrent := req.Guard.HasConcurrent
	isPause := req.Guard.Scope == ScopePresentPause

	var (
		bestInScopeExact          *models.Mock
		bestInScopeExactReuse     *models.Mock
		bestOtherPauseExactUnused *models.Mock
		bestOtherPauseExactReuse  *models.Mock
		bestOtherTestExactUnused  *models.Mock
		bestOtherTestExactReuse   *models.Mock
		bestInScopeNewID          *models.Mock
		bestOtherPauseNonEx       *models.Mock
		inScopeUnusedCount        int
	)

	for _, c := range req.Candidates {
		if c.Mock == nil {
			continue
		}
		candConc := c.Concurrent || c.Mock.TestModeInfo.Concurrent
		if candConc {
			hasConcurrent = true
		}
		if c.InScope {
			if c.Used {
				if c.Reusable && c.ExactMatch && !c.IdentityChanged {
					if bestInScopeExactReuse == nil || CompareRecordedOrder(c.Mock, bestInScopeExactReuse) > 0 {
						bestInScopeExactReuse = c.Mock
					}
				}
				continue
			}
			inScopeUnusedCount++
			if !c.IdentityChanged {
				if c.ExactMatch {
					if bestInScopeExact == nil || CompareRecordedOrder(c.Mock, bestInScopeExact) < 0 {
						bestInScopeExact = c.Mock
					}
				} else if c.NewIDOnlyMatch {
					if bestInScopeNewID == nil || CompareRecordedOrder(c.Mock, bestInScopeNewID) < 0 {
						bestInScopeNewID = c.Mock
					}
				}
			}
			continue
		}
		if !c.OtherTest && !c.OtherPause {
			continue
		}
		if candConc || c.IdentityChanged {
			continue
		}
		if c.ExactMatch {
			// Exclusive writes of another test (OtherTest && !Reusable) are NEVER
			// borrowed across tests; only reads (Reusable=true) may be lent from
			// another test.
			eligibleExact := c.Reusable || (!c.Used && !c.OtherTest)
			if eligibleExact && (!isPause || !c.OtherPause || req.MatchOtherPause == nil || req.MatchOtherPause(c)) {
				if c.OtherPause {
					if !c.Used {
						if bestOtherPauseExactUnused == nil || CompareRecordedOrder(c.Mock, bestOtherPauseExactUnused) < 0 {
							bestOtherPauseExactUnused = c.Mock
						}
					} else if bestOtherPauseExactReuse == nil || CompareRecordedOrder(c.Mock, bestOtherPauseExactReuse) > 0 {
						bestOtherPauseExactReuse = c.Mock
					}
				} else {
					if !c.Used {
						if bestOtherTestExactUnused == nil || CompareRecordedOrder(c.Mock, bestOtherTestExactUnused) < 0 {
							bestOtherTestExactUnused = c.Mock
						}
					} else if bestOtherTestExactReuse == nil || CompareRecordedOrder(c.Mock, bestOtherTestExactReuse) > 0 {
						bestOtherTestExactReuse = c.Mock
					}
				}
			}
			continue
		}
		if isPause && c.OtherPause && !c.Used {
			if (req.MatchOtherPause != nil && req.MatchOtherPause(c)) || (req.MatchOtherPause == nil && c.NewIDOnlyMatch) {
				if bestOtherPauseNonEx == nil || CompareRecordedOrder(c.Mock, bestOtherPauseNonEx) < 0 {
					bestOtherPauseNonEx = c.Mock
				}
			}
		}
	}

	// Tier 1 (step a): exact equal unused in-scope recording wins first (0 marks).
	// In open tests, a reusable own exact read (latest recorded answer) also wins
	// before borrowing from another scope or learning. In pauses, unused
	// other-pause exact runs before repeating own pause's reused exact read, and
	// every equal read runs before any look-alike.
	if bestInScopeExact != nil {
		return LearnPickResult{
			Action: LearnPickServeNoLearn,
			Chosen: bestInScopeExact,
		}
	}
	if !isPause && bestInScopeExactReuse != nil {
		return LearnPickResult{
			Action: LearnPickServeNoLearn,
			Chosen: bestInScopeExactReuse,
		}
	}

	// Tier 2 (step b): every equal recording wins before any look-alike with a
	// new ID (0 marks learned, both auto-replay and CI modes; cross-scope reads
	// require !MockReplay && !hasConcurrent; other-test reads require
	// Reusable=true, never exclusive writes):
	//   - Open tests: unused OtherPause -> unused OtherTest -> reused OtherPause
	//     (latest) -> reused OtherTest (latest).
	//   - Pauses: unused OtherPause -> own-pause reused exact (latest) -> reused
	//     OtherPause (latest) -> unused OtherTest -> reused OtherTest (latest).
	if !req.Guard.Origin.MockReplay && !hasConcurrent {
		if bestOtherPauseExactUnused != nil {
			return LearnPickResult{
				Action:         LearnPickServeNoLearn,
				Chosen:         bestOtherPauseExactUnused,
				UsedOtherPause: true,
				UsedOtherScope: true,
			}
		}
		if !isPause {
			if bestOtherTestExactUnused != nil {
				return LearnPickResult{
					Action:         LearnPickServeNoLearn,
					Chosen:         bestOtherTestExactUnused,
					UsedOtherTest:  true,
					UsedOtherScope: true,
				}
			}
			if bestOtherPauseExactReuse != nil {
				return LearnPickResult{
					Action:         LearnPickServeNoLearn,
					Chosen:         bestOtherPauseExactReuse,
					UsedOtherPause: true,
					UsedOtherScope: true,
				}
			}
			if bestOtherTestExactReuse != nil {
				return LearnPickResult{
					Action:         LearnPickServeNoLearn,
					Chosen:         bestOtherTestExactReuse,
					UsedOtherTest:  true,
					UsedOtherScope: true,
				}
			}
		}
	}
	if isPause {
		if bestInScopeExactReuse != nil {
			return LearnPickResult{
				Action: LearnPickServeNoLearn,
				Chosen: bestInScopeExactReuse,
			}
		}
		if !req.Guard.Origin.MockReplay && !hasConcurrent {
			if bestOtherPauseExactReuse != nil {
				return LearnPickResult{
					Action:         LearnPickServeNoLearn,
					Chosen:         bestOtherPauseExactReuse,
					UsedOtherPause: true,
					UsedOtherScope: true,
				}
			}
			if bestOtherTestExactUnused != nil {
				return LearnPickResult{
					Action:         LearnPickServeNoLearn,
					Chosen:         bestOtherTestExactUnused,
					UsedOtherTest:  true,
					UsedOtherScope: true,
				}
			}
			if bestOtherTestExactReuse != nil {
				return LearnPickResult{
					Action:         LearnPickServeNoLearn,
					Chosen:         bestOtherTestExactReuse,
					UsedOtherTest:  true,
					UsedOtherScope: true,
				}
			}
		}
	}

	// Tier 3: own unused look-alike recording whose rest and live plain words
	// equal except a new app-made ID wins only after every equal recording fails
	// to match (0 marks learned).
	if bestInScopeNewID != nil {
		return LearnPickResult{
			Action: LearnPickServeNoLearn,
			Chosen: bestInScopeNewID,
		}
	}

	// Tier 4: in a pause between tests, a non-exact shifted look-alike from
	// another pause (same rest + live plain word, new ID aside) answers in both
	// auto-replay and CI modes with 0 marks learned.
	otherPauseMatch := bestOtherPauseNonEx
	if otherPauseMatch == nil {
		otherPauseMatch = req.Guard.OtherPauseMatch
	}
	if isPause && otherPauseMatch != nil && !req.Guard.Origin.MockReplay && !hasConcurrent {
		return LearnPickResult{
			Action:         LearnPickServeNoLearn,
			Chosen:         otherPauseMatch,
			UsedOtherPause: true,
			UsedOtherScope: true,
		}
	}

	// Tier 5: guarded automatic learning via EvaluateLearnGuard over unused
	// in-scope recordings in canonical recorded order.
	guardCands := make([]LearnCandidate, 0, inScopeUnusedCount)
	inOrder := true
	var prevMock *models.Mock
	for _, c := range req.Candidates {
		if c.Mock == nil || !c.InScope || c.Used {
			continue
		}
		if prevMock != nil && CompareRecordedOrder(prevMock, c.Mock) > 0 {
			inOrder = false
		}
		prevMock = c.Mock
		guardCands = append(guardCands, LearnCandidate{
			Mock:            c.Mock,
			RecordedBody:    c.RecordedBody,
			RecordedJSON:    c.RecordedJSON,
			IdentityChanged: c.IdentityChanged,
			NewIDOnlyMatch:  c.NewIDOnlyMatch,
			OtherFieldVals:  c.OtherFieldVals,
		})
	}
	if !inOrder {
		sort.SliceStable(guardCands, func(i, j int) bool {
			return CompareRecordedOrder(guardCands[i].Mock, guardCands[j].Mock) < 0
		})
	}

	guardReq := req.Guard
	guardReq.HasConcurrent = hasConcurrent
	guardReq.OtherPauseMatch = otherPauseMatch
	guardReq.Candidates = guardCands

	dec := EvaluateLearnGuard(guardReq)
	if dec.Allowed && dec.Chosen != nil && len(dec.Drift) > 0 {
		clone := CloneWithLearnedNoise(dec.Chosen, dec.Drift)
		return LearnPickResult{
			Action:         LearnPickServeAndLearn,
			Chosen:         dec.Chosen,
			StampedClone:   clone,
			Drift:          dec.Drift,
			SortedPaths:    dec.SortedPaths,
			noticeSetGen:   guardReq.SetGen,
			noticeKind:     guardReq.Kind,
			noticeShapeKey: guardReq.ShapeKey,
		}
	}
	return LearnPickResult{
		Action:     LearnPickDeny,
		DenyReason: dec.Reason,
	}
}
