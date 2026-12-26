package replay

import (
	"context"
	"database/sql/driver"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/models/postgres"
)

func init() {
	overlapAnswerEvidenceSetFactory = defaultOverlapAnswerEvidenceSetFactory
}

func defaultOverlapAnswerEvidenceSetFactory(
	allTests []*models.TestCase,
	allCalls []OverlapAnswerEvidenceCallInput,
) *OverlapAnswerEvidenceSet {
	return NewOverlapAnswerEvidenceSet(context.Background(), allTests, allCalls)
}

const (
	// overlapPlaceMinLenDefault is the default minimum value length (in runes)
	// allowed to emit a recorded-answer place pick. Shorter (1-2 character)
	// values require >= overlapPlaceMinAgreeShort agreeing tests across the
	// whole recording with zero contradictions.
	overlapPlaceMinLenDefault = 1
	overlapPlaceMinAgreeLong  = 2
	overlapPlaceMinAgreeShort = 10

	// Deterministic resource bounds (never wall-clock timeouts) so large
	// recordings stay fast and reproducible on every host.
	overlapPlaceMaxBodyBytes         = 256 * 1024
	overlapPlaceMaxScalarBytes       = 4096
	overlapPlaceMaxInnerTextRunes    = 4000
	overlapPlaceMaxPlacesPerTest     = 4096
	overlapPlaceMaxReqEntriesPerTest = 4096
	overlapPlaceMaxValsPerMock       = 2048
	overlapPlaceMaxTotalEntries      = 500_000
	overlapPlacePayloadBatchSize     = 128
	overlapPlacePayloadBatchMaxBytes = 1 * 1024 * 1024
	overlapPlaceMaxWorkSteps         = 4_000_000
)

// overlapPayloadDiskBytes returns the recorded on-disk byte span of mk when
// its payload is parked on disk (0 for nil or already-in-memory mocks).
func overlapPayloadDiskBytes(mk *models.Mock) int {
	if mk == nil || !mk.PayloadOnDisk() {
		return 0
	}
	if n := mk.PayloadDiskBytes(); n > 0 {
		return n
	}
	return 0
}

type overlapAnswerPlaceConfig struct {
	minLen        int
	minAgreeLong  int
	minAgreeShort int
	maxWorkSteps  int
}

func defaultOverlapAnswerPlaceConfig() overlapAnswerPlaceConfig {
	return overlapAnswerPlaceConfig{
		minLen:        overlapPlaceMinLenDefault,
		minAgreeLong:  overlapPlaceMinAgreeLong,
		minAgreeShort: overlapPlaceMinAgreeShort,
		maxWorkSteps:  overlapPlaceMaxWorkSteps,
	}
}

// overlapPlaceStopWords lists case-insensitive boolean, null, and generic
// status/boilerplate words that never serve as recorded-answer place evidence.
var overlapPlaceStopWords = map[string]struct{}{
	"true": {}, "false": {}, "null": {}, "none": {}, "nil": {},
	"yes": {}, "no": {}, "ok": {}, "okay": {},
	"success": {}, "succeeded": {}, "successful": {},
	"failure": {}, "failed": {}, "fail": {}, "error": {}, "errors": {},
	"pending": {}, "active": {}, "inactive": {},
	"open": {}, "opened": {}, "closed": {}, "close": {}, "done": {},
	"created": {}, "updated": {}, "deleted": {}, "removed": {},
	"accepted": {}, "rejected": {}, "completed": {}, "complete": {},
	"cancelled": {}, "canceled": {}, "paid": {}, "unpaid": {},
	"new": {}, "queued": {}, "running": {}, "ready": {},
	"stopped": {}, "started": {}, "waiting": {}, "shipped": {}, "delivered": {},
	"enabled": {}, "disabled": {}, "valid": {}, "invalid": {}, "unknown": {},
	"public": {}, "private": {}, "draft": {}, "published": {}, "approved": {},
	"processing": {}, "processed": {}, "available": {}, "found": {},
	"default": {}, "normal": {}, "high": {}, "low": {}, "medium": {},
	"inserted": {}, "modified": {}, "matched": {},
}

// overlapPlaceProtocolMetaKeys lists wire/protocol envelope fields that are
// excluded when walking generic or document-style dependency answers.
var overlapPlaceProtocolMetaKeys = map[string]struct{}{
	"$clusterTime":    {},
	"operationTime":   {},
	"ok":              {},
	"electionId":      {},
	"opTime":          {},
	"lastErrorObject": {},
	"n":               {},
	"nModified":       {},
	"requestId":       {},
	"message_length":  {},
	"payload_length":  {},
	"status":          {},
	"$16":             {},
}

var (
	reOverlapWhenSpan = regexp.MustCompile(
		`\d{4}-\d\d-\d\d(?:[T ]\d\d:\d\d(?::\d\d(?:\.\d+)?)?)?(?: ?(?:Z|UTC|[+-]\d\d:?\d\d))?|\b\d\d:\d\d(?::\d\d(?:\.\d+)?)?\b`,
	)
	reOverlapPathID        = regexp.MustCompile(`[0-9a-fA-F-]{8,}|\d+`)
	reOverlapMySQLLit      = regexp.MustCompile(`'[^']*'|\b\d+\b`)
	reOverlapMongoCmd      = regexp.MustCompile(`msg:\s*\{\s*\\*"(\w+)\\*"\s*:\s*\\*"?([\w.$]*)`)
	reOverlapDigits        = regexp.MustCompile(`\d+`)
	reOverlapProtoShortBlk = regexp.MustCompile(`\{((?:\s*\d+:\s*(?:SGROUP|EGROUP|!\{\}|\d+)\s)*\s*\d+:\s*(?:SGROUP|EGROUP|!\{\}|\d+)\s*)\}`)
	reOverlapProtoShortTok = regexp.MustCompile(`(\d+):\s*(SGROUP|EGROUP|!\{\}|(\d+))`)
	reOverlapProtoStr      = regexp.MustCompile(`\{"((?:[^"\\]|\\.)*)"\}`)
	reOverlapProtoIntLine  = regexp.MustCompile(`(?m)^\s*\d+: (\d+)\s*$`)
	reOverlapTrailingIdx   = regexp.MustCompile(`(?:\[\d+\]|[#~]\d+/\d+)$`)
	reOverlapAnyIdx        = regexp.MustCompile(`\[\d+\]`)
)

// OverlapAnswerEvidenceCallInput describes one owned recorded dependency call
// in the recording after Pass 1 (Step 1 window + count matching).
type OverlapAnswerEvidenceCallInput struct {
	MockIdx int32
	Mock    *models.Mock
	// FitTests lists every test index (0..len(allTests)-1) whose recorded
	// window contains this call (start <= reqAt && resAt <= end).
	FitTests []int
	// PossibleTests lists every test index this call can still belong to after
	// Step 1. Length 1 with !Doubted means the call is already certain.
	PossibleTests []int
	// Doubted is true when Step 1 could not trust this group's counts (e.g.
	// missing mappings.yaml, unlisted test in the chain, or infeasible counts),
	// meaning the call could belong to an outside/uncounted test (sentinel -1).
	Doubted bool
}

// OverlapAnswerEvidenceRoundCall describes the current state of one call
// during a Step 2a resolution round.
type OverlapAnswerEvidenceRoundCall struct {
	MockIdx       int32
	PossibleTests []int
	Doubted       bool
}

type overlapNamedPair struct {
	name string
	val  string
}

type overlapPlaceTestMeta struct {
	kind          string
	places        map[string]string
	named         map[overlapNamedPair]struct{}
	unnamed       map[string]struct{}
	reqTruncated  bool
	respTruncated bool
}

type overlapPlaceCallMeta struct {
	mockIdx   int32
	kind      string
	vals      []string
	valSet    map[string]struct{}
	fitTests  []int
	truncated bool
}

type overlapPlaceKindPair struct {
	callKind string
	testKind string
}

type overlapPlaceSureKey struct {
	callKind string
	testKind string
	place    string
}

type overlapPlaceSureStat struct {
	agree      int
	contradict int
}

type overlapPlaceKindPlace struct {
	testKind string
	place    string
}

type overlapPlacePick struct {
	callIdx int
	val     string
}

// OverlapAnswerEvidenceSet holds the precomputed whole-recording place
// statistics and compact call/test metadata for Step (2a) recorded-answer
// evidence. Raw mock and test response bodies are never retained after
// construction.
type OverlapAnswerEvidenceSet struct {
	cfg           overlapAnswerPlaceConfig
	tests         []overlapPlaceTestMeta
	calls         []overlapPlaceCallMeta
	callByMk      map[int32]int
	sure          map[overlapPlaceSureKey]overlapPlaceSureStat
	sureTruncated map[overlapPlaceKindPair]bool
	roundPossible [][]int
	roundDoubted  []bool
	steps         int
	totalEntries  int
	aborted       bool
}

// NewOverlapAnswerEvidenceSet builds compact per-test places and per-call
// returned scalars for the whole recording (including single-test components
// and unselected tests) and computes the whole-recording place table once.
// Mock payloads parked on disk (LeavePayloadOnDisk) are read in bounded chunks
// via models.WithPayloads and dropped immediately after scalar extraction.
func NewOverlapAnswerEvidenceSet(
	ctx context.Context,
	allTests []*models.TestCase,
	allCalls []OverlapAnswerEvidenceCallInput,
) *OverlapAnswerEvidenceSet {
	return newOverlapAnswerEvidenceSetWithConfig(ctx, allTests, allCalls, defaultOverlapAnswerPlaceConfig())
}

func newOverlapAnswerEvidenceSetInit(
	allTests []*models.TestCase,
	allCalls []OverlapAnswerEvidenceCallInput,
	cfg overlapAnswerPlaceConfig,
) (*OverlapAnswerEvidenceSet, [][]int, []bool) {
	if cfg.minLen <= 0 {
		cfg.minLen = overlapPlaceMinLenDefault
	}
	if cfg.minAgreeLong <= 0 {
		cfg.minAgreeLong = overlapPlaceMinAgreeLong
	}
	if cfg.minAgreeShort <= 0 {
		cfg.minAgreeShort = overlapPlaceMinAgreeShort
	}
	if cfg.maxWorkSteps <= 0 {
		cfg.maxWorkSteps = overlapPlaceMaxWorkSteps
	}

	s := &OverlapAnswerEvidenceSet{
		cfg:           cfg,
		tests:         make([]overlapPlaceTestMeta, len(allTests)),
		calls:         make([]overlapPlaceCallMeta, len(allCalls)),
		callByMk:      make(map[int32]int, len(allCalls)),
		sure:          make(map[overlapPlaceSureKey]overlapPlaceSureStat),
		sureTruncated: make(map[overlapPlaceKindPair]bool),
		roundPossible: make([][]int, len(allCalls)),
		roundDoubted:  make([]bool, len(allCalls)),
	}

	for i, tc := range allTests {
		tm := extractOverlapPlaceTestMeta(tc)
		s.totalEntries += len(tm.places) + len(tm.named) + len(tm.unnamed)
		if s.totalEntries > overlapPlaceMaxTotalEntries {
			s.tests = nil
			s.calls = nil
			s.aborted = true
			return s, nil, nil
		}
		s.tests[i] = tm
	}

	return s, make([][]int, len(allCalls)), make([]bool, len(allCalls))
}

func (s *OverlapAnswerEvidenceSet) ingestHydratedCall(
	i int,
	in OverlapAnswerEvidenceCallInput,
	mk *models.Mock,
	possible [][]int,
	doubted []bool,
) (string, bool) {
	kind, vals, truncated := extractOverlapPlaceCallKindAndValues(mk)
	s.totalEntries += len(vals)
	if s.totalEntries > overlapPlaceMaxTotalEntries {
		s.tests = nil
		s.calls = nil
		s.aborted = true
		return "", false
	}
	valSet := make(map[string]struct{}, len(vals))
	for _, v := range vals {
		valSet[v] = struct{}{}
	}
	s.calls[i] = overlapPlaceCallMeta{
		mockIdx:   in.MockIdx,
		kind:      kind,
		vals:      vals,
		valSet:    valSet,
		fitTests:  in.FitTests,
		truncated: truncated,
	}
	s.callByMk[in.MockIdx] = i
	possible[i] = in.PossibleTests
	doubted[i] = in.Doubted
	return kind, true
}

func newOverlapAnswerEvidenceSetWithConfig(
	ctx context.Context,
	allTests []*models.TestCase,
	allCalls []OverlapAnswerEvidenceCallInput,
	cfg overlapAnswerPlaceConfig,
) *OverlapAnswerEvidenceSet {
	if ctx == nil {
		ctx = context.Background()
	}
	s, possible, doubted := newOverlapAnswerEvidenceSetInit(allTests, allCalls, cfg)
	if s.aborted {
		return s
	}

	// Process mocks in count- and byte-bounded chunks so large on-disk
	// payloads are never all held in memory simultaneously.
	for start := 0; start < len(allCalls); {
		end := start
		batchBytes := 0
		for end < len(allCalls) && end-start < overlapPlacePayloadBatchSize {
			sz := overlapPayloadDiskBytes(allCalls[end].Mock)
			if end > start && batchBytes+sz > overlapPlacePayloadBatchMaxBytes {
				break
			}
			batchBytes += sz
			end++
		}
		chunk := make([]*models.Mock, end-start)
		for i := start; i < end; i++ {
			chunk[i-start] = allCalls[i].Mock
		}
		resolved, _, err := models.WithPayloads(ctx, chunk)
		if err != nil || len(resolved) != len(chunk) {
			s.tests = nil
			s.calls = nil
			s.aborted = true
			return s
		}
		for i := start; i < end; i++ {
			if _, ok := s.ingestHydratedCall(i, allCalls[i], resolved[i-start], possible, doubted); !ok {
				return s
			}
		}
		start = end
	}

	s.computeWholeRecordingSure(possible, doubted)
	return s
}

// Aborted reports whether the deterministic work-step budget was exceeded while
// computing the whole-recording place table, in which case ResolveRound is a no-op.
func (s *OverlapAnswerEvidenceSet) Aborted() bool {
	return s != nil && s.aborted
}

func (s *OverlapAnswerEvidenceSet) computeWholeRecordingSure(possible [][]int, doubted []bool) {
	if s == nil || len(s.calls) == 0 || len(s.tests) == 0 {
		return
	}

	type kindTestKey struct {
		callKind string
		testIdx  int
	}
	certainByKindTest := make(map[kindTestKey][]int)
	notFull := make(map[kindTestKey]bool)
	callsByKind := make(map[string][]int)

	for i := range s.calls {
		ck := s.calls[i].kind
		callsByKind[ck] = append(callsByKind[ck], i)
		poss := possible[i]
		if len(poss) == 1 && !doubted[i] {
			t := poss[0]
			if t >= 0 && t < len(s.tests) {
				k := kindTestKey{callKind: ck, testIdx: t}
				certainByKindTest[k] = append(certainByKindTest[k], i)
			}
		} else {
			for _, t := range poss {
				if t >= 0 && t < len(s.tests) {
					notFull[kindTestKey{callKind: ck, testIdx: t}] = true
				}
			}
		}
	}

	// 1. Certain tests: every test whose calls of a given kind are all decided
	// (sorted deterministically so even a work-budget cutoff is reproducible).
	certainKeys := make([]kindTestKey, 0, len(certainByKindTest))
	for kt := range certainByKindTest {
		if !notFull[kt] {
			certainKeys = append(certainKeys, kt)
		}
	}
	sort.Slice(certainKeys, func(i, j int) bool {
		if certainKeys[i].callKind != certainKeys[j].callKind {
			return certainKeys[i].callKind < certainKeys[j].callKind
		}
		return certainKeys[i].testIdx < certainKeys[j].testIdx
	})
	for _, kt := range certainKeys {
		callIdxs := certainByKindTest[kt]
		tm := &s.tests[kt.testIdx]
		anyCallTrunc := false
		for _, ci := range callIdxs {
			if s.calls[ci].truncated {
				anyCallTrunc = true
				break
			}
		}
		if tm.respTruncated || anyCallTrunc {
			s.sureTruncated[overlapPlaceKindPair{callKind: kt.callKind, testKind: tm.kind}] = true
			continue
		}
		if s.steps+len(tm.places) > s.cfg.maxWorkSteps {
			s.aborted = true
			return
		}
		for p, v := range tm.places {
			s.steps++
			agreed := false
			if isOverlapPlaceEligibleValue(v) {
				for _, ci := range callIdxs {
					if _, ok := s.calls[ci].valSet[v]; ok {
						agreed = true
						break
					}
				}
			}
			sk := overlapPlaceSureKey{callKind: kt.callKind, testKind: tm.kind, place: p}
			st := s.sure[sk]
			if agreed {
				st.agree++
			} else {
				st.contradict++
			}
			s.sure[sk] = st
		}
	}

	// 2. Open groups per call kind (in deterministic kind order).
	kinds := make([]string, 0, len(callsByKind))
	for ck := range callsByKind {
		kinds = append(kinds, ck)
	}
	sort.Strings(kinds)

	for _, ck := range kinds {
		kindCalls := callsByKind[ck]
		var openCalls []int
		for _, ci := range kindCalls {
			if len(possible[ci]) > 1 || doubted[ci] {
				openCalls = append(openCalls, ci)
			}
		}
		if len(openCalls) == 0 {
			continue
		}
		groups := partitionOverlapPlaceOpenGroups(openCalls, possible, doubted)
		for _, g := range groups {
			H, F, ok := s.evalGroupHolds(ck, kindCalls, g, possible, &s.steps, true)
			if !ok {
				s.aborted = true
				return
			}
			for kp, picks := range H {
				sk := overlapPlaceSureKey{callKind: ck, testKind: kp.testKind, place: kp.place}
				st := s.sure[sk]
				st.agree += len(picks)
				s.sure[sk] = st
			}
			for kp := range F {
				sk := overlapPlaceSureKey{callKind: ck, testKind: kp.testKind, place: kp.place}
				st := s.sure[sk]
				st.contradict++
				s.sure[sk] = st
			}
		}
	}
}

// ResolveRound runs one Step (2a) recorded-answer place pass over the provided
// subset of calls (typically one overlap component or one call-kind group)
// using the frozen whole-recording sure table. Returns a map from open call
// MockIdx -> test index (0..len(allTests)-1).
func (s *OverlapAnswerEvidenceSet) ResolveRound(roundCalls []OverlapAnswerEvidenceRoundCall) map[int32]int {
	if s == nil || s.aborted || len(roundCalls) == 0 {
		return nil
	}

	// Reuse dense per-call buffers so repeated rounds over small components do
	// not reallocate O(totalCalls) slices on every round.
	touched := make([]int, 0, len(roundCalls))
	callsByKind := make(map[string][]int)
	for _, rc := range roundCalls {
		ci, ok := s.callByMk[rc.MockIdx]
		if !ok {
			continue
		}
		s.roundPossible[ci] = rc.PossibleTests
		s.roundDoubted[ci] = rc.Doubted
		touched = append(touched, ci)
		ck := s.calls[ci].kind
		callsByKind[ck] = append(callsByKind[ck], ci)
	}
	defer func() {
		for _, ci := range touched {
			s.roundPossible[ci] = nil
			s.roundDoubted[ci] = false
		}
	}()
	if len(callsByKind) == 0 {
		return nil
	}

	kinds := make([]string, 0, len(callsByKind))
	for ck := range callsByKind {
		kinds = append(kinds, ck)
	}
	sort.Strings(kinds)

	var out map[int32]int

	for _, ck := range kinds {
		kindCalls := callsByKind[ck]
		var openCalls []int
		for _, ci := range kindCalls {
			if len(s.roundPossible[ci]) > 1 || s.roundDoubted[ci] {
				openCalls = append(openCalls, ci)
			}
		}
		if len(openCalls) == 0 {
			continue
		}
		groups := partitionOverlapPlaceOpenGroups(openCalls, s.roundPossible, s.roundDoubted)
		for _, g := range groups {
			H, _, ok := s.evalGroupHolds(ck, kindCalls, g, s.roundPossible, &s.steps, false)
			if !ok {
				s.aborted = true
				return nil
			}
			type hitInfo struct {
				testIdx  int
				disagree bool
				emitOK   bool
			}
			hits := make(map[int]hitInfo, len(g))
			groupDisagreed := false

			for kp, picks := range H {
				sk := overlapPlaceSureKey{callKind: ck, testKind: kp.testKind, place: kp.place}
				st, exists := s.sure[sk]
				if !exists || st.contradict > 0 {
					continue
				}
				for tIdx, pick := range picks {
					vLen := utf8.RuneCountInString(pick.val)
					reqAgree := s.cfg.minAgreeShort
					if vLen >= 3 {
						reqAgree = s.cfg.minAgreeLong
					}
					if st.agree < reqAgree {
						continue
					}
					emit := vLen >= s.cfg.minLen
					prev, seen := hits[pick.callIdx]
					if !seen {
						hits[pick.callIdx] = hitInfo{testIdx: tIdx, emitOK: emit}
					} else {
						if prev.testIdx != tIdx {
							prev.disagree = true
							groupDisagreed = true
						}
						if emit {
							prev.emitOK = true
						}
						hits[pick.callIdx] = prev
					}
				}
			}
			if groupDisagreed {
				continue
			}
			for _, ci := range g {
				h, ok := hits[ci]
				if !ok || h.disagree || !h.emitOK {
					continue
				}
				if out == nil {
					out = make(map[int32]int, len(g))
				}
				out[s.calls[ci].mockIdx] = h.testIdx
			}
		}
	}
	return out
}

// partitionOverlapPlaceOpenGroups groups open calls that can still exchange
// tests through shared candidate tests in possible[ci] (ignoring sentinel -1),
// keeping every component of size > 1 or containing a doubted call.
func partitionOverlapPlaceOpenGroups(openCalls []int, possible [][]int, doubted []bool) [][]int {
	if len(openCalls) == 0 {
		return nil
	}
	nOpen := len(openCalls)
	parent := make([]int, nOpen)
	for i := range parent {
		parent[i] = i
	}
	find := func(x int) int {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	union := func(a, b int) {
		ra, rb := find(a), find(b)
		if ra != rb {
			if ra < rb {
				parent[rb] = ra
			} else {
				parent[ra] = rb
			}
		}
	}

	firstOwnerOfTest := make(map[int]int, nOpen*2)
	for pos, ci := range openCalls {
		for _, t := range possible[ci] {
			if t < 0 {
				continue
			}
			if prev, exists := firstOwnerOfTest[t]; exists {
				union(prev, pos)
			} else {
				firstOwnerOfTest[t] = pos
			}
		}
	}

	compMap := make(map[int][]int)
	var roots []int
	for pos, ci := range openCalls {
		r := find(pos)
		if _, exists := compMap[r]; !exists {
			roots = append(roots, r)
		}
		compMap[r] = append(compMap[r], ci)
	}
	sort.Ints(roots)

	out := make([][]int, 0, len(roots))
	for _, r := range roots {
		g := compMap[r]
		if len(g) > 1 || (len(g) == 1 && doubted[g[0]]) {
			out = append(out, g)
		}
	}
	return out
}

// evalGroupHolds checks every (testKind, place) present in open group g for
// exact 1-to-1 correspondence between tests of that kind and calls near g,
// with request exclusion and reverse uniqueness across all candidate tests.
func (s *OverlapAnswerEvidenceSet) evalGroupHolds(
	callKind string,
	kindCalls []int,
	group []int,
	possible [][]int,
	steps *int,
	recordTrunc bool,
) (map[overlapPlaceKindPlace]map[int]overlapPlacePick, map[overlapPlaceKindPlace]struct{}, bool) {
	testSet := make(map[int]struct{}, len(group)*2)
	for _, ci := range group {
		for _, t := range possible[ci] {
			if t >= 0 && t < len(s.tests) {
				testSet[t] = struct{}{}
			}
		}
	}
	if len(testSet) == 0 {
		return nil, nil, true
	}

	// Collect all calls of this kind whose possible tests intersect testSet
	// (including already-certain calls of those tests) and build an inverted
	// index value -> near call indices for O(1) lookup per (test, place).
	var near []int
	callsByVal := make(map[string][]int)
	possibleSets := make(map[int]map[int]struct{})

	for _, ci := range kindCalls {
		poss := possible[ci]
		touches := false
		for _, t := range poss {
			if _, ok := testSet[t]; ok {
				touches = true
				break
			}
		}
		if !touches {
			continue
		}
		if s.calls[ci].truncated {
			// Incomplete scalar set on a call near this group: uniqueness cannot
			// be proven, so fail closed and emit zero evidence for this group.
			// When building the whole-recording sure table, poison every
			// (callKind, testKind) in this group so a hidden contradiction in
			// this truncated open group cannot be skipped.
			if recordTrunc {
				for t := range testSet {
					s.sureTruncated[overlapPlaceKindPair{callKind: callKind, testKind: s.tests[t].kind}] = true
				}
			}
			return nil, nil, true
		}
		near = append(near, ci)
		if len(poss) > 16 {
			ps := make(map[int]struct{}, len(poss))
			for _, t := range poss {
				if t >= 0 {
					ps[t] = struct{}{}
				}
			}
			possibleSets[ci] = ps
		}
		for _, v := range s.calls[ci].vals {
			callsByVal[v] = append(callsByVal[v], ci)
		}
	}
	if len(near) == 0 {
		return nil, nil, true
	}

	callHasPossible := func(ci, t int) bool {
		if ps, ok := possibleSets[ci]; ok {
			_, found := ps[t]
			return found
		}
		for _, x := range possible[ci] {
			if x == t {
				return true
			}
		}
		return false
	}

	// Group candidate tests by testKind.
	testsByKind := make(map[string][]int)
	for t := range testSet {
		tk := s.tests[t].kind
		testsByKind[tk] = append(testsByKind[tk], t)
	}
	for tk := range testsByKind {
		sort.Ints(testsByKind[tk])
	}

	H := make(map[overlapPlaceKindPlace]map[int]overlapPlacePick)
	F := make(map[overlapPlaceKindPlace]struct{})

	testKinds := make([]string, 0, len(testsByKind))
	for tk := range testsByKind {
		testKinds = append(testKinds, tk)
	}
	sort.Strings(testKinds)

	for _, testKind := range testKinds {
		if s.sureTruncated[overlapPlaceKindPair{callKind: callKind, testKind: testKind}] {
			continue
		}
		tkTests := testsByKind[testKind]
		anyTestTrunc := false
		for _, t := range tkTests {
			if s.tests[t].respTruncated || s.tests[t].reqTruncated {
				anyTestTrunc = true
				break
			}
		}
		if anyTestTrunc {
			if recordTrunc {
				s.sureTruncated[overlapPlaceKindPair{callKind: callKind, testKind: testKind}] = true
			}
			continue
		}
		placeUnion := make(map[string]struct{})
		for _, t := range tkTests {
			for p := range s.tests[t].places {
				placeUnion[p] = struct{}{}
			}
		}
		sortedPlaces := make([]string, 0, len(placeUnion))
		for p := range placeUnion {
			sortedPlaces = append(sortedPlaces, p)
		}
		sort.Strings(sortedPlaces)
		for _, p := range sortedPlaces {
			*steps++
			if *steps > s.cfg.maxWorkSteps {
				return nil, nil, false
			}
			pName := overlapPlaceFieldName(p)
			picks := make(map[int]overlapPlacePick, len(tkTests))
			usedCalls := make(map[int]struct{}, len(tkTests))
			bad := false

			for _, t := range tkTests {
				v, hasPlace := s.tests[t].places[p]
				if !hasPlace {
					continue
				}
				cands := callsByVal[v]
				matchedCall := -1
				matchCount := 0
				for _, ci := range cands {
					*steps++
					if *steps > s.cfg.maxWorkSteps {
						return nil, nil, false
					}
					if callHasPossible(ci, t) {
						matchedCall = ci
						matchCount++
						if matchCount > 1 {
							break
						}
					}
				}
				if matchCount != 1 {
					bad = true
					break
				}
				// Request exclusion: check every test whose recorded window
				// contains the matched call.
				np := overlapNamedPair{name: pName, val: v}
				for _, x := range s.calls[matchedCall].fitTests {
					if x < 0 || x >= len(s.tests) {
						continue
					}
					tm := &s.tests[x]
					if tm.reqTruncated {
						bad = true
						break
					}
					if _, u := tm.unnamed[v]; u {
						bad = true
						break
					}
					if _, nm := tm.named[np]; nm {
						bad = true
						break
					}
				}
				if bad {
					break
				}
				if _, dup := usedCalls[matchedCall]; dup {
					bad = true
					break
				}
				usedCalls[matchedCall] = struct{}{}
				picks[t] = overlapPlacePick{callIdx: matchedCall, val: v}
			}

			if !bad {
				// Reverse uniqueness: no matched call may also have one of its
				// returned values sitting at the same place p of another
				// still-possible test x != t.
				for t, pk := range picks {
					valSet := s.calls[pk.callIdx].valSet
					for _, x := range possible[pk.callIdx] {
						if x == t || x < 0 || x >= len(s.tests) {
							continue
						}
						*steps++
						if *steps > s.cfg.maxWorkSteps {
							return nil, nil, false
						}
						if vx, ok := s.tests[x].places[p]; ok {
							if _, ret := valSet[vx]; ret {
								bad = true
								break
							}
						}
					}
					if bad {
						break
					}
				}
			}

			kp := overlapPlaceKindPlace{testKind: testKind, place: p}
			if bad {
				F[kp] = struct{}{}
			} else {
				H[kp] = picks
			}
		}
	}
	return H, F, true
}

// --- Test metadata (kind, answer places, request exclusions) ---

func addNamedReqExclusion(meta *overlapPlaceTestMeta, name, val string) {
	if val == "" {
		return
	}
	if len(val) > overlapPlaceMaxScalarBytes {
		meta.reqTruncated = true
		return
	}
	np := overlapNamedPair{name: name, val: strings.Clone(val)}
	if _, exists := meta.named[np]; exists {
		return
	}
	if len(meta.named) >= overlapPlaceMaxReqEntriesPerTest {
		meta.reqTruncated = true
		return
	}
	meta.named[np] = struct{}{}
}

func addUnnamedReqExclusion(meta *overlapPlaceTestMeta, val string) {
	if val == "" {
		return
	}
	if len(val) > overlapPlaceMaxScalarBytes {
		meta.reqTruncated = true
		return
	}
	v := strings.Clone(val)
	if _, exists := meta.unnamed[v]; exists {
		return
	}
	if len(meta.unnamed) >= overlapPlaceMaxReqEntriesPerTest {
		meta.reqTruncated = true
		return
	}
	meta.unnamed[v] = struct{}{}
}

func extractOverlapPlaceTestMeta(tc *models.TestCase) overlapPlaceTestMeta {
	meta := overlapPlaceTestMeta{
		places:  make(map[string]string),
		named:   make(map[overlapNamedPair]struct{}),
		unnamed: make(map[string]struct{}),
	}
	if tc == nil {
		return meta
	}

	if tc.Kind == models.GRPC_EXPORT {
		path := ""
		if tc.GrpcReq.Headers.PseudoHeaders != nil {
			path = tc.GrpcReq.Headers.PseudoHeaders[":path"]
		}
		meta.kind = "grpc\x00" + strings.Clone(path)
		respBody, respTrunc := truncatePlaceBody(tc.GrpcResp.Body.DecodedData)
		if respTrunc {
			meta.respTruncated = true
		}
		extractAnswerPlaces(respBody, meta.places, &meta.respTruncated)
		for k, v := range tc.GrpcReq.Headers.OrdinaryHeaders {
			addNamedReqExclusion(&meta, overlapPlaceFieldName(k), v)
		}
		reqBody, reqTrunc := truncatePlaceBody(tc.GrpcReq.Body.DecodedData)
		if reqTrunc {
			meta.reqTruncated = true
		}
		if reqBody != "" {
			for _, w := range extractUnicodeWords(reqBody) {
				addUnnamedReqExclusion(&meta, w)
			}
			var protoVals []string
			extractPlaceGRPCDecodedScalars(reqBody, &protoVals, overlapPlaceMaxReqEntriesPerTest, &meta.reqTruncated)
			for _, pv := range protoVals {
				addUnnamedReqExclusion(&meta, pv)
			}
		}
		return meta
	}

	rawURL := tc.HTTPReq.URL
	uPath, rawQuery := splitURLPathAndQuery(rawURL)
	meta.kind = string(tc.HTTPReq.Method) + "\x00" + normalizeOverlapPathIDs(uPath)

	respBody, respTrunc := truncatePlaceBody(tc.HTTPResp.Body)
	if respTrunc {
		meta.respTruncated = true
	}
	extractAnswerPlaces(respBody, meta.places, &meta.respTruncated)

	// Request exclusions (named query/header/form/body fields and unnamed path/text):
	// 1. URL query parameters -> named.
	if rawQuery != "" {
		for _, kv := range parseQueryKeepBlank(rawQuery) {
			addNamedReqExclusion(&meta, overlapPlaceFieldName(kv[0]), kv[1])
		}
	}
	// 2. Request headers -> named.
	for k, v := range tc.HTTPReq.Header {
		addNamedReqExclusion(&meta, overlapPlaceFieldName(k), v)
	}
	// 3. Multipart/structured Form fields -> named.
	for _, fd := range tc.HTTPReq.Form {
		fn := overlapPlaceFieldName(fd.Key)
		for _, fv := range fd.Values {
			addNamedReqExclusion(&meta, fn, fv)
		}
	}
	// 4. Request body places -> named (plus positional/root plain-text -> unnamed).
	rawReqBody := tc.HTTPReq.Body
	if rawReqBody == "" && len(tc.HTTPReq.BodyRaw) > 0 {
		if utf8.Valid(tc.HTTPReq.BodyRaw) {
			rawReqBody = string(tc.HTTPReq.BodyRaw)
		} else {
			meta.reqTruncated = true
		}
	}
	reqBody, reqTrunc := truncatePlaceBody(rawReqBody)
	if reqTrunc {
		meta.reqTruncated = true
	}
	var reqPlaces map[string]string
	if reqBody != "" {
		reqPlaces = make(map[string]string)
		isJSON := extractAnswerPlaces(reqBody, reqPlaces, &meta.reqTruncated)
		if !isJSON && strings.Contains(reqBody, "=") {
			for _, kv := range parseQueryKeepBlank(reqBody) {
				addNamedReqExclusion(&meta, overlapPlaceFieldName(kv[0]), kv[1])
			}
		}
		for k, v := range reqPlaces {
			addNamedReqExclusion(&meta, overlapPlaceFieldName(k), v)
			if k == "$" {
				addUnnamedReqExclusion(&meta, v)
			} else if tilde := strings.LastIndexByte(k, '~'); tilde >= 0 && strings.IndexByte(k[tilde+1:], '#') < 0 {
				addUnnamedReqExclusion(&meta, v)
			}
		}
	}
	// 5. URL path segments (verbatim for hyphenated IDs/UUIDs) and words -> unnamed.
	if uPath != "" {
		for _, seg := range strings.Split(uPath, "/") {
			if seg == "" {
				continue
			}
			addUnnamedReqExclusion(&meta, seg)
			if unesc, err := url.PathUnescape(seg); err == nil && unesc != "" && unesc != seg {
				addUnnamedReqExclusion(&meta, unesc)
			}
		}
		for _, w := range extractUnicodeWords(uPath) {
			addUnnamedReqExclusion(&meta, w)
		}
	}
	// 6. Bare non-form, non-place request body words -> unnamed.
	if reqBody != "" && len(reqPlaces) == 0 && !strings.Contains(reqBody, "=") {
		for _, w := range extractUnicodeWords(reqBody) {
			addUnnamedReqExclusion(&meta, w)
		}
	}

	return meta
}

func truncatePlaceBody(s string) (string, bool) {
	if len(s) > overlapPlaceMaxBodyBytes {
		return strings.Clone(s[:overlapPlaceMaxBodyBytes]), true
	}
	return s, false
}

func splitURLPathAndQuery(rawURL string) (string, string) {
	if rawURL == "" {
		return "", ""
	}
	if u, err := url.Parse(rawURL); err == nil {
		return u.Path, u.RawQuery
	}
	s := rawURL
	if idx := strings.Index(s, "://"); idx >= 0 {
		s = s[idx+3:]
		if slash := strings.IndexByte(s, '/'); slash >= 0 {
			s = s[slash:]
		} else {
			s = ""
		}
	}
	if q := strings.IndexByte(s, '?'); q >= 0 {
		return s[:q], s[q+1:]
	}
	return s, ""
}

func parseQueryKeepBlank(qs string) [][2]string {
	if qs == "" {
		return nil
	}
	var out [][2]string
	for _, part := range strings.Split(qs, "&") {
		if part == "" {
			continue
		}
		eq := strings.IndexByte(part, '=')
		if eq < 0 {
			continue
		}
		kRaw, vRaw := part[:eq], part[eq+1:]
		k, err := url.QueryUnescape(kRaw)
		if err != nil {
			k = kRaw
		}
		v, err := url.QueryUnescape(vRaw)
		if err != nil {
			v = vRaw
		}
		out = append(out, [2]string{k, v})
	}
	return out
}

func normalizeOverlapPathIDs(path string) string {
	return reOverlapPathID.ReplaceAllString(path, "N")
}

// extractAnswerPlaces extracts JSON scalar paths and inner-text places from a
// body. Returns true when body decoded as a whole JSON object or array.
func extractAnswerPlaces(body string, out map[string]string, truncated *bool) bool {
	if body == "" {
		return false
	}
	dec := json.NewDecoder(strings.NewReader(body))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err == nil {
		// Ensure trailing non-whitespace doesn't falsely treat a JSON prefix as
		// whole JSON (matches json.loads).
		var extra any
		if errors.Is(dec.Decode(&extra), io.EOF) {
			switch v.(type) {
			case map[string]any, []any:
				walkJSONAnswerPlaces(v, "$", out, truncated)
				return true
			}
		}
	}
	// Plain text or JSON scalar: inner text places, plus "$" if single token.
	addInnerTextPlaces(body, "$", out, truncated)
	if len(tokenizePlaceText(body)) == 1 {
		trimmed := strings.TrimSpace(body)
		if len(trimmed) > overlapPlaceMaxScalarBytes {
			*truncated = true
		} else if len(out) >= overlapPlaceMaxPlacesPerTest {
			*truncated = true
		} else if _, exists := out["$"]; !exists {
			out["$"] = strings.Clone(trimmed)
		}
	}
	return false
}

func setAnswerPlace(out map[string]string, path, val string, truncated *bool) {
	if len(val) > overlapPlaceMaxScalarBytes {
		*truncated = true
		return
	}
	if _, exists := out[path]; !exists && len(out) >= overlapPlaceMaxPlacesPerTest {
		*truncated = true
		return
	}
	out[path] = strings.Clone(val)
}

func walkJSONAnswerPlaces(v any, path string, out map[string]string, truncated *bool) {
	if len(out) >= overlapPlaceMaxPlacesPerTest {
		*truncated = true
		return
	}
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if len(out) >= overlapPlaceMaxPlacesPerTest {
				*truncated = true
				return
			}
			walkJSONAnswerPlaces(x[k], path+"."+k, out, truncated)
		}
	case []any:
		for i, child := range x {
			if len(out) >= overlapPlaceMaxPlacesPerTest {
				*truncated = true
				return
			}
			walkJSONAnswerPlaces(child, path+"["+strconv.Itoa(i)+"]", out, truncated)
		}
	case string:
		setAnswerPlace(out, path, x, truncated)
		addInnerTextPlaces(x, path, out, truncated)
	case json.Number:
		setAnswerPlace(out, path, x.String(), truncated)
	case bool:
		if x {
			setAnswerPlace(out, path, "true", truncated)
		} else {
			setAnswerPlace(out, path, "false", truncated)
		}
	case nil:
		setAnswerPlace(out, path, "null", truncated)
	case float64:
		setAnswerPlace(out, path, strconv.FormatFloat(x, 'f', -1, 64), truncated)
	case int64:
		setAnswerPlace(out, path, strconv.FormatInt(x, 10), truncated)
	case int:
		setAnswerPlace(out, path, strconv.Itoa(x), truncated)
	}
}

func addInnerTextPlaces(text, path string, out map[string]string, truncated *bool) {
	if text == "" {
		return
	}
	if len(out) >= overlapPlaceMaxPlacesPerTest {
		*truncated = true
		return
	}
	if utf8.RuneCountInString(text) > overlapPlaceMaxInnerTextRunes {
		*truncated = true
		return
	}
	z := tokenizePlaceText(text)
	if len(z) == 0 || (len(z) == 1 && z[0] == text) {
		return
	}
	seen := make(map[string]int, len(z))
	totalStr := strconv.Itoa(len(z))
	for k, v := range z {
		if len(out) >= overlapPlaceMaxPlacesPerTest {
			*truncated = true
			return
		}
		if k > 0 && z[k-1] != "_time_" && isPlaceNameToken(z[k-1]) {
			b := strings.ToLower(z[k-1])
			seen[b]++
			setAnswerPlace(out, path+"~"+b+"#"+strconv.Itoa(seen[b]), v, truncated)
		} else {
			setAnswerPlace(out, path+"~"+strconv.Itoa(k+1)+"/"+totalStr, v, truncated)
		}
	}
}

func tokenizePlaceText(x string) []string {
	if x == "" {
		return nil
	}
	masked := reOverlapWhenSpan.ReplaceAllString(x, " _time_ ")
	var out []string
	start := -1
	for i, r := range masked {
		if isPlaceSplitRune(r) {
			if start >= 0 {
				if tok := trimPlaceToken(masked[start:i]); tok != "" {
					out = append(out, tok)
				}
				start = -1
			}
		} else if start < 0 {
			start = i
		}
	}
	if start >= 0 {
		if tok := trimPlaceToken(masked[start:]); tok != "" {
			out = append(out, tok)
		}
	}
	return out
}

func isPlaceSplitRune(r rune) bool {
	if unicode.IsSpace(r) {
		return true
	}
	switch r {
	case '=', ':', ',', ';', '(', ')', '[', ']', '{', '}', '<', '>', '"', '\'', '`', '|':
		return true
	}
	return false
}

func isUnicodeWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

func isUnicodeNameRune(r rune) bool {
	return unicode.IsLetter(r) || r == '_'
}

func trimPlaceToken(s string) string {
	// Trim leading runes not in [\w-].
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		if isUnicodeWordRune(r) || r == '-' {
			break
		}
		s = s[size:]
	}
	// Trim trailing runes not in \w.
	for len(s) > 0 {
		r, size := utf8.DecodeLastRuneInString(s)
		if isUnicodeWordRune(r) {
			break
		}
		s = s[:len(s)-size]
	}
	return s
}

// isPlaceNameToken reports whether s matches ^[^\W\d]+(?:[.-][^\W\d]+)*$
// (letters and '_' only, optional '.' or '-' separators, no digits).
func isPlaceNameToken(s string) bool {
	if s == "" {
		return false
	}
	expectWord := true
	for _, r := range s {
		if isUnicodeNameRune(r) {
			expectWord = false
			continue
		}
		if (r == '.' || r == '-') && !expectWord {
			expectWord = true
			continue
		}
		return false
	}
	return !expectWord
}

func extractUnicodeWords(s string) []string {
	var out []string
	start := -1
	for i, r := range s {
		if isUnicodeWordRune(r) {
			if start < 0 {
				start = i
			}
		} else if start >= 0 {
			out = append(out, s[start:i])
			start = -1
		}
	}
	if start >= 0 {
		out = append(out, s[start:])
	}
	return out
}

// overlapPlaceFieldName normalizes a place path or request key to its bare
// lowercase alphanumeric field name for named request-exclusion checks.
func overlapPlaceFieldName(p string) string {
	if tilde := strings.LastIndexByte(p, '~'); tilde >= 0 {
		a, b := p[:tilde], p[tilde+1:]
		if hash := strings.IndexByte(b, '#'); hash >= 0 {
			return stripNonAlphaNumLower(b[:hash])
		}
		p = a
	}
	p = reOverlapTrailingIdx.ReplaceAllString(p, "")
	if dot := strings.LastIndexByte(p, '.'); dot >= 0 {
		p = p[dot+1:]
	}
	p = reOverlapAnyIdx.ReplaceAllString(p, "")
	return stripNonAlphaNumLower(p)
}

func stripNonAlphaNumLower(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

// --- Call kind and returned scalar extraction ---

func extractOverlapPlaceCallKindAndValues(mk *models.Mock) (string, []string, bool) {
	if mk == nil {
		return "", nil, false
	}
	kind := strings.Clone(extractOverlapPlaceCallKind(mk))
	rawVals, truncated := extractOverlapPlaceMockValues(mk)
	if len(rawVals) == 0 {
		return kind, nil, truncated
	}
	seen := make(map[string]struct{}, min(len(rawVals), overlapPlaceMaxValsPerMock))
	filtered := make([]string, 0, min(len(rawVals), overlapPlaceMaxValsPerMock))
	for _, v := range rawVals {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if len(v) > overlapPlaceMaxScalarBytes {
			truncated = true
			continue
		}
		if !isOverlapPlaceEligibleValue(v) {
			continue
		}
		if _, dup := seen[v]; dup {
			continue
		}
		if len(filtered) >= overlapPlaceMaxValsPerMock {
			truncated = true
			break
		}
		cloned := strings.Clone(v)
		seen[cloned] = struct{}{}
		filtered = append(filtered, cloned)
	}
	return kind, filtered, truncated
}

func extractOverlapPlaceCallKind(mk *models.Mock) string {
	if mk == nil {
		return ""
	}
	switch {
	case mk.Kind == models.PostgresV3 || mk.Spec.PostgresV3 != nil:
		sqlNorm := ""
		if mk.Spec.PostgresV3 != nil && mk.Spec.PostgresV3.Query != nil {
			sqlNorm = mk.Spec.PostgresV3.Query.SQLNormalized
		}
		return "pg\x00" + sqlNorm

	case mk.Kind == models.Postgres || mk.Kind == models.PostgresV2:
		return "pg\x00" + extractPostgresV2CallKind(mk.Spec.PostgresRequestsV2)

	case mk.Kind == models.HTTP && mk.Spec.HTTPReq != nil:
		u := mk.Spec.HTTPReq.URL
		if q := strings.IndexByte(u, '?'); q >= 0 {
			u = u[:q]
		}
		return "http\x00" + string(mk.Spec.HTTPReq.Method) + "\x00" + normalizeOverlapPathIDs(u)

	case mk.Kind == models.HTTP2 && mk.Spec.HTTP2Req != nil:
		u := mk.Spec.HTTP2Req.URL
		if q := strings.IndexByte(u, '?'); q >= 0 {
			u = u[:q]
		}
		return "http\x00" + string(mk.Spec.HTTP2Req.Method) + "\x00" + normalizeOverlapPathIDs(u)

	case mk.Kind == models.GRPC_EXPORT && mk.Spec.GRPCReq != nil:
		path := ""
		if mk.Spec.GRPCReq.Headers.PseudoHeaders != nil {
			path = mk.Spec.GRPCReq.Headers.PseudoHeaders[":path"]
		}
		return "grpc\x00" + path

	case mk.Kind == models.MySQL || len(mk.Spec.MySQLRequests) > 0:
		q := ""
		if n := len(mk.Spec.MySQLRequests); n > 0 {
			last := mk.Spec.MySQLRequests[n-1]
			q = extractOverlapMySQLQuery(last.Message)
			if q == "" && last.Meta != nil {
				q = last.Meta["query"]
			}
		}
		return "mysql\x00" + reOverlapMySQLLit.ReplaceAllString(q, "?")

	case mk.Kind == models.Mongo || len(mk.Spec.MongoRequests) > 0:
		cmd, coll := extractOverlapMongoCmdColl(mk.Spec.MongoRequests)
		return "mongo\x00" + cmd + "\x00" + coll

	case mk.Kind == models.REDIS:
		w0, w1 := extractOverlapRedisCmdKey(mk.Spec.GenericRequests)
		return "redis\x00" + w0 + "\x00" + w1

	default:
		return "other\x00" + string(mk.Kind)
	}
}

func extractPostgresV2CallKind(reqs []postgres.Request) string {
	for i := len(reqs) - 1; i >= 0; i-- {
		for _, pkt := range reqs[i].Packets {
			if m, ok := pkt.Message.(map[string]any); ok {
				if q, ok := m["query"].(string); ok && q != "" {
					return reOverlapMySQLLit.ReplaceAllString(q, "?")
				}
			}
		}
	}
	return ""
}

func extractOverlapMySQLQuery(msg any) string {
	switch m := msg.(type) {
	case *mysql.QueryPacket:
		if m != nil {
			return m.Query
		}
	case mysql.QueryPacket:
		return m.Query
	case *mysql.StmtPreparePacket:
		if m != nil {
			return m.Query
		}
	case mysql.StmtPreparePacket:
		return m.Query
	case map[string]any:
		if q, ok := m["query"].(string); ok {
			return q
		}
	}
	return ""
}

func extractOverlapMongoCmdColl(reqs []models.MongoRequest) (string, string) {
	for _, r := range reqs {
		switch m := r.Message.(type) {
		case *models.MongoOpMessage:
			if m != nil {
				for _, sec := range m.Sections {
					if subs := reOverlapMongoCmd.FindStringSubmatch(sec); len(subs) == 3 {
						return subs[1], subs[2]
					}
				}
			}
		case models.MongoOpMessage:
			for _, sec := range m.Sections {
				if subs := reOverlapMongoCmd.FindStringSubmatch(sec); len(subs) == 3 {
					return subs[1], subs[2]
				}
			}
		case *models.MongoOpQuery:
			if m != nil {
				return "query", m.FullCollectionName
			}
		case models.MongoOpQuery:
			return "query", m.FullCollectionName
		case map[string]any:
			if rawSec, ok := m["sections"].([]any); ok {
				for _, s := range rawSec {
					if str, ok := s.(string); ok {
						if subs := reOverlapMongoCmd.FindStringSubmatch(str); len(subs) == 3 {
							return subs[1], subs[2]
						}
					}
				}
			}
		}
	}
	return "", ""
}

func extractOverlapRedisCmdKey(reqs []models.Payload) (string, string) {
	if len(reqs) == 0 {
		return "", ""
	}
	var sb strings.Builder
	for _, msg := range reqs[0].Message {
		data := msg.Data
		if strings.EqualFold(msg.Type, "base64") {
			if raw, err := base64.StdEncoding.DecodeString(data); err == nil {
				data = string(raw)
			}
		}
		sb.WriteString(data)
	}
	raw := sb.String()
	var words []string
	lines := strings.Split(raw, "\r\n")
	for i := 1; i < len(lines) && len(words) < 2; i++ {
		line := lines[i]
		if line == "" || line[0] == '$' || line[0] == '*' {
			continue
		}
		words = append(words, reOverlapDigits.ReplaceAllString(line, "N"))
	}
	switch len(words) {
	case 0:
		return "", ""
	case 1:
		return words[0], ""
	default:
		return words[0], words[1]
	}
}

func appendPlaceScalar(out *[]string, limit int, s string, truncated *bool) {
	if s == "" {
		return
	}
	if len(s) > overlapPlaceMaxScalarBytes {
		*truncated = true
		return
	}
	if len(*out) >= limit {
		*truncated = true
		return
	}
	*out = append(*out, strings.Clone(s))
}

func extractOverlapPlaceMockValues(mk *models.Mock) ([]string, bool) {
	if mk == nil {
		return nil, false
	}
	var out []string
	truncated := false
	limit := overlapPlaceMaxValsPerMock * 2

	switch {
	case mk.Kind == models.HTTP && mk.Spec.HTTPResp != nil:
		extractPlaceHTTPBodyScalars(mk.Spec.HTTPResp.Body, &out, limit, &truncated)

	case mk.Kind == models.HTTP2 && mk.Spec.HTTP2Resp != nil:
		extractPlaceHTTPBodyScalars(mk.Spec.HTTP2Resp.Body, &out, limit, &truncated)

	case mk.Kind == models.GRPC_EXPORT && mk.Spec.GRPCResp != nil:
		extractPlaceGRPCDecodedScalars(mk.Spec.GRPCResp.Body.DecodedData, &out, limit, &truncated)
		for _, m := range mk.Spec.GRPCResp.AdditionalMessages {
			if len(out) >= limit {
				truncated = true
				break
			}
			extractPlaceGRPCDecodedScalars(m.DecodedData, &out, limit, &truncated)
		}

	case mk.Kind == models.PostgresV3 || mk.Spec.PostgresV3 != nil:
		extractPlacePostgresV3Scalars(mk.Spec.PostgresV3, &out, limit, &truncated)

	case mk.Kind == models.Postgres || mk.Kind == models.PostgresV2 || len(mk.Spec.PostgresResponsesV2) > 0:
		extractPlacePostgresV2Scalars(mk.Spec.PostgresResponsesV2, &out, limit, &truncated)

	case mk.Kind == models.MySQL || len(mk.Spec.MySQLResponses) > 0:
		extractPlaceMySQLScalars(mk.Spec.MySQLResponses, &out, limit, &truncated)

	case mk.Kind == models.Mongo || len(mk.Spec.MongoResponses) > 0:
		extractPlaceMongoScalars(mk.Spec.MongoResponses, &out, limit, &truncated)

	case mk.Kind == models.REDIS:
		extractPlaceRedisScalars(mk.Spec.GenericResponses, &out, limit, &truncated)

	case len(mk.Spec.GenericResponses) > 0:
		extractPlaceGenericPayloadScalars(mk.Spec.GenericResponses, &out, limit, &truncated)
	}

	return out, truncated
}

func extractPlaceHTTPBodyScalars(body string, out *[]string, limit int, truncated *bool) {
	if len(body) == 0 {
		return
	}
	if len(*out) >= limit {
		*truncated = true
		return
	}
	var bodyTrunc bool
	body, bodyTrunc = truncatePlaceBody(body)
	if bodyTrunc {
		*truncated = true
	}
	if strings.HasPrefix(body, "data: ") || strings.Contains(body, "\ndata: ") {
		for _, line := range strings.Split(body, "\n") {
			if len(*out) >= limit {
				*truncated = true
				break
			}
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || strings.HasPrefix(trimmed, "event:") || strings.HasPrefix(trimmed, "id:") || strings.HasPrefix(trimmed, ":") {
				continue
			}
			if strings.HasPrefix(line, "data: ") {
				line = line[6:]
			} else if strings.HasPrefix(line, "data:") {
				line = line[5:]
			}
			appendPlaceJSONOrRawScalar(line, out, limit, truncated)
		}
		return
	}
	appendPlaceJSONOrRawScalar(body, out, limit, truncated)
}

func appendPlaceJSONOrRawScalar(s string, out *[]string, limit int, truncated *bool) {
	if len(*out) >= limit {
		*truncated = true
		return
	}
	var bodyTrunc bool
	s, bodyTrunc = truncatePlaceBody(s)
	if bodyTrunc {
		*truncated = true
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return
	}
	if appendPlaceJSONScalars(trimmed, out, limit, truncated) {
		return
	}
	appendPlaceScalar(out, limit, trimmed, truncated)
}

func appendPlaceJSONScalars(raw string, out *[]string, limit int, truncated *bool) bool {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return false
	}
	var extra any
	if !errors.Is(dec.Decode(&extra), io.EOF) {
		return false
	}
	walkPlaceJSONScalars(v, out, limit, truncated)
	return true
}

func walkPlaceJSONScalars(v any, out *[]string, limit int, truncated *bool) {
	if len(*out) >= limit {
		*truncated = true
		return
	}
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if len(*out) >= limit {
				*truncated = true
				return
			}
			walkPlaceJSONScalars(x[k], out, limit, truncated)
		}
	case []any:
		for _, child := range x {
			if len(*out) >= limit {
				*truncated = true
				return
			}
			walkPlaceJSONScalars(child, out, limit, truncated)
		}
	case string:
		if s := strings.TrimSpace(x); s != "" {
			appendPlaceScalar(out, limit, s, truncated)
		}
	case json.Number:
		appendPlaceScalar(out, limit, x.String(), truncated)
	case float64:
		appendPlaceScalar(out, limit, strconv.FormatFloat(x, 'f', -1, 64), truncated)
	case int64:
		appendPlaceScalar(out, limit, strconv.FormatInt(x, 10), truncated)
	case uint64:
		appendPlaceScalar(out, limit, strconv.FormatUint(x, 10), truncated)
	case int:
		appendPlaceScalar(out, limit, strconv.Itoa(x), truncated)
	case bool:
		if x {
			appendPlaceScalar(out, limit, "true", truncated)
		} else {
			appendPlaceScalar(out, limit, "false", truncated)
		}
	case nil:
		appendPlaceScalar(out, limit, "null", truncated)
	}
}

// extractPlaceGRPCDecodedScalars extracts scalars from protoscope decoded_data,
// reassembling short ASCII strings that protoscope rendered as nested wire
// groups/varints (e.g. {6: !{}} -> "34", {7: 48} -> "80").
func extractPlaceGRPCDecodedScalars(decoded string, out *[]string, limit int, truncated *bool) {
	if decoded == "" {
		return
	}
	if len(*out) >= limit {
		*truncated = true
		return
	}
	var bodyTrunc bool
	decoded, bodyTrunc = truncatePlaceBody(decoded)
	if bodyTrunc {
		*truncated = true
	}
	reassembled := reOverlapProtoShortBlk.ReplaceAllStringFunc(decoded, func(blk string) string {
		inner := blk[1 : len(blk)-1]
		matches := reOverlapProtoShortTok.FindAllStringSubmatch(inner, -1)
		if len(matches) == 0 {
			return blk
		}
		buf := make([]byte, 0, len(matches)*2)
		for _, m := range matches {
			n, err := strconv.Atoi(m[1])
			if err != nil || n < 0 || n >= 16 {
				return blk
			}
			switch m[2] {
			case "!{}":
				buf = append(buf, byte((n<<3)&255|3), byte((n<<3)&255|4))
			case "SGROUP":
				buf = append(buf, byte(n<<3|3))
			case "EGROUP":
				buf = append(buf, byte(n<<3|4))
			default:
				val, err := strconv.Atoi(m[3])
				if err != nil || val < 0 || val >= 128 {
					return blk
				}
				buf = append(buf, byte(n<<3), byte(val))
			}
		}
		if len(buf) == 0 {
			return blk
		}
		for _, b := range buf {
			if b <= 32 || b >= 127 {
				return blk
			}
		}
		return `{"` + string(buf) + `"}`
	})

	for _, m := range reOverlapProtoStr.FindAllStringSubmatch(reassembled, -1) {
		if len(*out) >= limit {
			*truncated = true
			return
		}
		s := m[1]
		if unq, err := strconv.Unquote(`"` + s + `"`); err == nil {
			s = unq
		}
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			appendPlaceScalar(out, limit, trimmed, truncated)
		}
	}
	for _, m := range reOverlapProtoIntLine.FindAllStringSubmatch(reassembled, -1) {
		if len(*out) >= limit {
			*truncated = true
			return
		}
		appendPlaceScalar(out, limit, m[1], truncated)
	}
}

func extractPlacePostgresV3Scalars(pg *models.PostgresV3Spec, out *[]string, limit int, truncated *bool) {
	if pg == nil || pg.Query == nil || pg.Query.Response == nil {
		return
	}
	resp := pg.Query.Response
	for _, row := range resp.Rows {
		if len(*out) >= limit {
			*truncated = true
			return
		}
		for colIdx, cell := range row {
			if len(*out) >= limit {
				*truncated = true
				return
			}
			var oid uint32
			if colIdx < len(resp.RowDescription) {
				oid = resp.RowDescription[colIdx].TypeOID
			}
			switch oid {
			case 1082, 1083, 1114, 1184, 1266:
				continue
			}
			extractPlacePostgresCell(cell.Value, oid, out, limit, truncated)
		}
	}
}

func extractPlacePostgresCell(val any, oid uint32, out *[]string, limit int, truncated *bool) {
	if val == nil {
		return
	}
	if len(*out) >= limit {
		*truncated = true
		return
	}
	switch x := val.(type) {
	case time.Time, bool:
		return
	case string:
		if strings.HasPrefix(x, "B64:") {
			if len(x) > overlapPlaceMaxBodyBytes {
				*truncated = true
				return
			}
			if raw, err := base64.StdEncoding.DecodeString(x[4:]); err == nil {
				extractPlacePostgresBinary(raw, oid, out, limit, truncated)
				return
			}
		}
		if len(x) > 0 && (x[0] == '{' || x[0] == '[') {
			appendPlaceJSONOrRawScalar(x, out, limit, truncated)
		} else {
			appendPlaceScalar(out, limit, x, truncated)
		}
	case []byte:
		extractPlacePostgresBinary(x, oid, out, limit, truncated)
	case int:
		appendPlaceScalar(out, limit, strconv.Itoa(x), truncated)
	case int8:
		appendPlaceScalar(out, limit, strconv.FormatInt(int64(x), 10), truncated)
	case int16:
		appendPlaceScalar(out, limit, strconv.FormatInt(int64(x), 10), truncated)
	case int32:
		appendPlaceScalar(out, limit, strconv.FormatInt(int64(x), 10), truncated)
	case int64:
		appendPlaceScalar(out, limit, strconv.FormatInt(x, 10), truncated)
	case uint16:
		appendPlaceScalar(out, limit, strconv.FormatUint(uint64(x), 10), truncated)
	case uint32:
		appendPlaceScalar(out, limit, strconv.FormatUint(uint64(x), 10), truncated)
	case uint64:
		appendPlaceScalar(out, limit, strconv.FormatUint(x, 10), truncated)
	case float32:
		appendPlaceScalar(out, limit, strconv.FormatFloat(float64(x), 'f', -1, 32), truncated)
	case float64:
		appendPlaceScalar(out, limit, strconv.FormatFloat(x, 'f', -1, 64), truncated)
	case map[string]any:
		walkPlaceJSONScalars(x, out, limit, truncated)
	case []any:
		walkPlaceJSONScalars(x, out, limit, truncated)
	case models.PostgresV3CellRaw:
		extractPlacePostgresBinary(x.Bytes, oid, out, limit, truncated)
	case *models.PostgresV3CellRaw:
		if x != nil {
			extractPlacePostgresBinary(x.Bytes, oid, out, limit, truncated)
		}
	case driver.Valuer:
		if dv, err := x.Value(); err == nil && dv != nil {
			if s, ok := dv.(string); ok {
				extractPlacePostgresCell(s, oid, out, limit, truncated)
			} else if b, ok := dv.([]byte); ok {
				extractPlacePostgresBinary(b, oid, out, limit, truncated)
			}
		}
	default:
		s := strings.TrimSpace(fmt.Sprint(x))
		if s != "" && s[0] != '{' {
			appendPlaceScalar(out, limit, s, truncated)
		}
	}
}

func extractPlacePostgresBinary(b []byte, oid uint32, out *[]string, limit int, truncated *bool) {
	if len(b) == 0 {
		return
	}
	if len(*out) >= limit {
		*truncated = true
		return
	}
	if len(b) > overlapPlaceMaxBodyBytes {
		*truncated = true
		b = b[:overlapPlaceMaxBodyBytes]
	}
	if oid == 2950 && len(b) == 16 {
		appendPlaceScalar(out, limit, formatOverlapUUIDBytes(b), truncated)
		return
	}
	if oid == 21 && len(b) == 2 {
		appendPlaceScalar(out, limit, strconv.FormatInt(int64(int16(binary.BigEndian.Uint16(b))), 10), truncated)
		return
	}
	if oid == 23 && len(b) == 4 {
		appendPlaceScalar(out, limit, strconv.FormatInt(int64(int32(binary.BigEndian.Uint32(b))), 10), truncated)
		return
	}
	if oid == 20 && len(b) == 8 {
		appendPlaceScalar(out, limit, strconv.FormatInt(int64(binary.BigEndian.Uint64(b)), 10), truncated)
		return
	}
	if len(b) == 2 || len(b) == 4 || len(b) == 8 {
		hasCtrl := false
		for _, c := range b {
			if c < 32 {
				hasCtrl = true
				break
			}
		}
		if hasCtrl {
			switch len(b) {
			case 2:
				appendPlaceScalar(out, limit, strconv.FormatInt(int64(int16(binary.BigEndian.Uint16(b))), 10), truncated)
			case 4:
				appendPlaceScalar(out, limit, strconv.FormatInt(int64(int32(binary.BigEndian.Uint32(b))), 10), truncated)
			case 8:
				appendPlaceScalar(out, limit, strconv.FormatInt(int64(binary.BigEndian.Uint64(b)), 10), truncated)
			}
			return
		}
	}
	if utf8.Valid(b) {
		s := string(b)
		if len(s) > 0 && (s[0] == '{' || s[0] == '[') {
			appendPlaceJSONOrRawScalar(s, out, limit, truncated)
		} else {
			appendPlaceScalar(out, limit, s, truncated)
		}
		return
	}
	switch len(b) {
	case 16:
		appendPlaceScalar(out, limit, formatOverlapUUIDBytes(b), truncated)
	case 4:
		appendPlaceScalar(out, limit, strconv.FormatInt(int64(int32(binary.BigEndian.Uint32(b))), 10), truncated)
	case 8:
		appendPlaceScalar(out, limit, strconv.FormatInt(int64(binary.BigEndian.Uint64(b)), 10), truncated)
	}
}

func formatOverlapUUIDBytes(b []byte) string {
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func extractPlacePostgresV2Scalars(resps []postgres.Response, out *[]string, limit int, truncated *bool) {
	for _, r := range resps {
		for _, pkt := range r.Packets {
			if len(*out) >= limit {
				*truncated = true
				return
			}
			walkPlaceGenericInterface(pkt.Message, out, limit, truncated)
		}
	}
}

func extractPlaceMySQLScalars(resps []mysql.Response, out *[]string, limit int, truncated *bool) {
	for _, r := range resps {
		if len(*out) >= limit {
			*truncated = true
			return
		}
		switch m := r.Message.(type) {
		case *mysql.OKPacket:
			if m != nil && m.LastInsertID != 0 {
				appendPlaceScalar(out, limit, strconv.FormatUint(m.LastInsertID, 10), truncated)
			}
		case mysql.OKPacket:
			if m.LastInsertID != 0 {
				appendPlaceScalar(out, limit, strconv.FormatUint(m.LastInsertID, 10), truncated)
			}
		case *mysql.TextResultSet:
			if m != nil {
				for _, row := range m.Rows {
					if row == nil {
						continue
					}
					if len(*out) >= limit {
						*truncated = true
						return
					}
					for _, col := range row.Values {
						extractPlaceMySQLVal(col.Value, out, limit, truncated)
					}
				}
			}
		case mysql.TextResultSet:
			for _, row := range m.Rows {
				if row == nil {
					continue
				}
				if len(*out) >= limit {
					*truncated = true
					return
				}
				for _, col := range row.Values {
					extractPlaceMySQLVal(col.Value, out, limit, truncated)
				}
			}
		case *mysql.BinaryProtocolResultSet:
			if m != nil {
				for _, row := range m.Rows {
					if row == nil {
						continue
					}
					if len(*out) >= limit {
						*truncated = true
						return
					}
					for _, col := range row.Values {
						extractPlaceMySQLVal(col.Value, out, limit, truncated)
					}
				}
			}
		case mysql.BinaryProtocolResultSet:
			for _, row := range m.Rows {
				if row == nil {
					continue
				}
				if len(*out) >= limit {
					*truncated = true
					return
				}
				for _, col := range row.Values {
					extractPlaceMySQLVal(col.Value, out, limit, truncated)
				}
			}
		case map[string]any:
			if id, ok := m["last_insert_id"]; ok {
				s := strings.TrimSpace(fmt.Sprint(id))
				if s != "" && s != "0" {
					appendPlaceScalar(out, limit, s, truncated)
				}
			}
			if rows, ok := m["rows"]; ok {
				walkPlaceGenericInterface(rows, out, limit, truncated)
			}
		}
	}
}

func extractPlaceMySQLVal(val any, out *[]string, limit int, truncated *bool) {
	if val == nil {
		return
	}
	if len(*out) >= limit {
		*truncated = true
		return
	}
	switch x := val.(type) {
	case time.Time, bool:
		return
	case string:
		if strings.HasPrefix(x, "B64:") {
			if len(x) > overlapPlaceMaxBodyBytes {
				*truncated = true
				return
			}
			if raw, err := base64.StdEncoding.DecodeString(x[4:]); err == nil && utf8.Valid(raw) {
				x = string(raw)
			}
		}
		if len(x) > 0 && (x[0] == '{' || x[0] == '[') {
			appendPlaceJSONOrRawScalar(x, out, limit, truncated)
		} else if x != "" {
			appendPlaceScalar(out, limit, x, truncated)
		}
	case []byte:
		if len(x) > overlapPlaceMaxBodyBytes {
			*truncated = true
			x = x[:overlapPlaceMaxBodyBytes]
		}
		if utf8.Valid(x) {
			s := string(x)
			if len(s) > 0 && (s[0] == '{' || s[0] == '[') {
				appendPlaceJSONOrRawScalar(s, out, limit, truncated)
			} else if s != "" {
				appendPlaceScalar(out, limit, s, truncated)
			}
		}
	case int:
		appendPlaceScalar(out, limit, strconv.Itoa(x), truncated)
	case int8:
		appendPlaceScalar(out, limit, strconv.FormatInt(int64(x), 10), truncated)
	case int16:
		appendPlaceScalar(out, limit, strconv.FormatInt(int64(x), 10), truncated)
	case int32:
		appendPlaceScalar(out, limit, strconv.FormatInt(int64(x), 10), truncated)
	case int64:
		appendPlaceScalar(out, limit, strconv.FormatInt(x, 10), truncated)
	case uint:
		appendPlaceScalar(out, limit, strconv.FormatUint(uint64(x), 10), truncated)
	case uint8:
		appendPlaceScalar(out, limit, strconv.FormatUint(uint64(x), 10), truncated)
	case uint16:
		appendPlaceScalar(out, limit, strconv.FormatUint(uint64(x), 10), truncated)
	case uint32:
		appendPlaceScalar(out, limit, strconv.FormatUint(uint64(x), 10), truncated)
	case uint64:
		appendPlaceScalar(out, limit, strconv.FormatUint(x, 10), truncated)
	case float32:
		appendPlaceScalar(out, limit, strconv.FormatFloat(float64(x), 'f', -1, 32), truncated)
	case float64:
		appendPlaceScalar(out, limit, strconv.FormatFloat(x, 'f', -1, 64), truncated)
	default:
		if s := strings.TrimSpace(fmt.Sprint(x)); s != "" {
			appendPlaceScalar(out, limit, s, truncated)
		}
	}
}

func extractPlaceMongoScalars(resps []models.MongoResponse, out *[]string, limit int, truncated *bool) {
	for _, r := range resps {
		if len(*out) >= limit {
			*truncated = true
			return
		}
		var sections []string
		switch m := r.Message.(type) {
		case *models.MongoOpMessage:
			if m != nil {
				sections = m.Sections
			}
		case models.MongoOpMessage:
			sections = m.Sections
		case *models.MongoOpReply:
			if m != nil {
				sections = m.Documents
			}
		case models.MongoOpReply:
			sections = m.Documents
		case map[string]any:
			if rawSec, ok := m["sections"].([]any); ok {
				for _, s := range rawSec {
					if str, ok := s.(string); ok {
						sections = append(sections, str)
					}
				}
			}
		}
		for _, sec := range sections {
			if len(*out) >= limit {
				*truncated = true
				return
			}
			if len(sec) > overlapPlaceMaxBodyBytes {
				*truncated = true
				continue
			}
			jsonBody := extractOverlapMongoSectionJSON(sec)
			if jsonBody == "" {
				continue
			}
			dec := json.NewDecoder(strings.NewReader(jsonBody))
			dec.UseNumber()
			var doc map[string]any
			if err := dec.Decode(&doc); err != nil {
				*truncated = true
				continue
			}
			for drop := range overlapPlaceProtocolMetaKeys {
				delete(doc, drop)
			}
			if cur, ok := doc["cursor"].(map[string]any); ok {
				filtered := make(map[string]any, 2)
				if fb, ok := cur["firstBatch"]; ok {
					filtered["firstBatch"] = fb
				}
				if nb, ok := cur["nextBatch"]; ok {
					filtered["nextBatch"] = nb
				}
				doc["cursor"] = filtered
			}
			walkPlaceJSONScalars(doc, out, limit, truncated)
		}
	}
}

func extractOverlapMongoSectionJSON(sec string) string {
	s := strings.TrimSpace(sec)
	if !strings.HasPrefix(s, "{") || !strings.HasSuffix(s, "}") {
		return ""
	}
	if idx := strings.Index(s, "msg: {"); idx >= 0 {
		rest := s[idx+5:]
		if end := strings.LastIndexByte(rest, '}'); end >= 0 {
			inner := strings.TrimSpace(rest[:end])
			if strings.HasSuffix(inner, "}") {
				return inner
			}
			return rest[:end+1]
		}
	}
	return s
}

func extractPlaceRedisScalars(resps []models.Payload, out *[]string, limit int, truncated *bool) {
	for _, p := range resps {
		for _, msg := range p.Message {
			if len(*out) >= limit {
				*truncated = true
				return
			}
			data := msg.Data
			if len(data) > overlapPlaceMaxBodyBytes {
				*truncated = true
				data = strings.Clone(data[:overlapPlaceMaxBodyBytes])
			}
			if strings.EqualFold(msg.Type, "base64") {
				if raw, err := base64.StdEncoding.DecodeString(data); err == nil {
					data = string(raw)
				}
			}
			for _, line := range strings.Split(data, "\r\n") {
				if len(*out) >= limit {
					*truncated = true
					return
				}
				if line == "" || isOverlapRESPFramingLine(line) {
					continue
				}
				if line[0] == ':' || line[0] == '+' || line[0] == ',' {
					line = line[1:]
				}
				if line != "" {
					appendPlaceScalar(out, limit, line, truncated)
					if line[0] == '{' || line[0] == '[' {
						appendPlaceJSONScalars(line, out, limit, truncated)
					}
				}
			}
		}
	}
}

func isOverlapRESPFramingLine(line string) bool {
	if len(line) < 2 {
		return false
	}
	switch line[0] {
	case '*', '$', '%', '~', '>':
		rest := line[1:]
		if len(rest) > 0 && rest[0] == '-' {
			rest = rest[1:]
		}
		return allOverlapASCIIDigits(rest)
	}
	return false
}

func extractPlaceGenericPayloadScalars(resps []models.Payload, out *[]string, limit int, truncated *bool) {
	for _, p := range resps {
		for _, msg := range p.Message {
			if len(*out) >= limit {
				*truncated = true
				return
			}
			data := msg.Data
			if len(data) > overlapPlaceMaxBodyBytes {
				*truncated = true
				data = strings.Clone(data[:overlapPlaceMaxBodyBytes])
			}
			if strings.EqualFold(msg.Type, "base64") {
				raw, err := base64.StdEncoding.DecodeString(data)
				if err != nil || !utf8.Valid(raw) {
					*truncated = true
					continue
				}
				data = string(raw)
			}
			appendPlaceJSONOrRawScalar(data, out, limit, truncated)
		}
	}
}

func walkPlaceGenericInterface(v any, out *[]string, limit int, truncated *bool) {
	if v == nil {
		return
	}
	if len(*out) >= limit {
		*truncated = true
		return
	}
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if len(*out) >= limit {
				*truncated = true
				return
			}
			if _, skip := overlapPlaceProtocolMetaKeys[k]; skip {
				continue
			}
			walkPlaceGenericInterface(x[k], out, limit, truncated)
		}
	case []any:
		for _, child := range x {
			if len(*out) >= limit {
				*truncated = true
				return
			}
			walkPlaceGenericInterface(child, out, limit, truncated)
		}
	case string:
		if s := strings.TrimSpace(x); s != "" {
			appendPlaceScalar(out, limit, s, truncated)
		}
	case json.Number:
		appendPlaceScalar(out, limit, x.String(), truncated)
	case int:
		appendPlaceScalar(out, limit, strconv.Itoa(x), truncated)
	case int64:
		appendPlaceScalar(out, limit, strconv.FormatInt(x, 10), truncated)
	case uint64:
		appendPlaceScalar(out, limit, strconv.FormatUint(x, 10), truncated)
	case float64:
		appendPlaceScalar(out, limit, strconv.FormatFloat(x, 'f', -1, 64), truncated)
	}
}

// --- Value eligibility (stop words + dates/times/epochs) ---

func isOverlapPlaceEligibleValue(s string) bool {
	if s == "" {
		return false
	}
	if _, stop := overlapPlaceStopWords[strings.ToLower(s)]; stop {
		return false
	}
	if isOverlapPlaceDateOrTime(s) {
		return false
	}
	return true
}

func isOverlapPlaceDateOrTime(s string) bool {
	n := len(s)
	if n < 5 {
		return false
	}
	// Unix epoch timestamps (s/ms/us/ns) within ~10 years of 2026:
	// 1.48e9 < int(s[:10]) < 2.12e9.
	if (n == 10 || n == 13 || n == 16 || n == 19) && allOverlapASCIIDigits(s) {
		sec, err := strconv.ParseInt(s[:10], 10, 64)
		if err == nil && sec > 1480000000 && sec < 2120000000 {
			return true
		}
	}
	// ISO date / datetime: YYYY-MM-DD([T ]HH:MM(:SS(.frac)?)?)?( ?(Z|UTC|[+-]HH(:?MM)?))?
	if n >= 10 && s[4] == '-' && s[7] == '-' &&
		allOverlapASCIIDigits(s[0:4]) && allOverlapASCIIDigits(s[5:7]) && allOverlapASCIIDigits(s[8:10]) {
		if n == 10 {
			return true
		}
		rest := s[10:]
		if rest[0] == 'T' || rest[0] == ' ' {
			if isOverlapClockWithZone(rest[1:]) {
				return true
			}
		}
		if isOverlapZoneSuffix(rest) {
			return true
		}
	}
	// Standalone clock time: HH:MM(:SS(.frac)?)?
	if n >= 5 && s[2] == ':' && allOverlapASCIIDigits(s[0:2]) && allOverlapASCIIDigits(s[3:5]) {
		if isOverlapBareClock(s) {
			return true
		}
	}
	// Weekday / RFC1123 / English calendar dates containing a 4-digit year.
	if hasOverlapWeekdayPrefix(s) && containsOverlap4DigitYear(s) {
		return true
	}
	if hasOverlapDayMonthYearPrefix(s) || hasOverlapMonthDayYearPrefix(s) {
		return true
	}
	return false
}

func allOverlapASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isOverlapBareClock(s string) bool {
	if len(s) < 5 || s[2] != ':' || !allOverlapASCIIDigits(s[0:2]) || !allOverlapASCIIDigits(s[3:5]) {
		return false
	}
	rest := s[5:]
	if rest == "" {
		return true
	}
	if len(rest) >= 3 && rest[0] == ':' && allOverlapASCIIDigits(rest[1:3]) {
		rest = rest[3:]
		if rest == "" {
			return true
		}
		if rest[0] == '.' && len(rest) > 1 && allOverlapASCIIDigits(rest[1:]) {
			return true
		}
	}
	return false
}

func isOverlapClockWithZone(s string) bool {
	if len(s) < 5 || s[2] != ':' || !allOverlapASCIIDigits(s[0:2]) || !allOverlapASCIIDigits(s[3:5]) {
		return false
	}
	i := 5
	if i+3 <= len(s) && s[i] == ':' && allOverlapASCIIDigits(s[i+1:i+3]) {
		i += 3
		if i < len(s) && s[i] == '.' {
			j := i + 1
			for j < len(s) && s[j] >= '0' && s[j] <= '9' {
				j++
			}
			if j == i+1 {
				return false
			}
			i = j
		}
	}
	if i == len(s) {
		return true
	}
	return isOverlapZoneSuffix(s[i:])
}

func isOverlapZoneSuffix(s string) bool {
	if s == "" {
		return true
	}
	if s[0] == ' ' {
		s = s[1:]
	}
	if s == "Z" || s == "UTC" {
		return true
	}
	if len(s) >= 3 && (s[0] == '+' || s[0] == '-') && allOverlapASCIIDigits(s[1:3]) {
		rest := s[3:]
		if rest == "" {
			return true
		}
		if len(rest) == 2 && allOverlapASCIIDigits(rest) {
			return true
		}
		if len(rest) == 3 && rest[0] == ':' && allOverlapASCIIDigits(rest[1:3]) {
			return true
		}
	}
	return false
}

func hasOverlapWeekdayPrefix(s string) bool {
	if len(s) < 4 {
		return false
	}
	switch s[:3] {
	case "Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun":
		i := 3
		for i < len(s) && isUnicodeWordRune(rune(s[i])) {
			i++
		}
		if i < len(s) && s[i] == ',' {
			i++
		}
		return i < len(s) && s[i] == ' '
	}
	return false
}

func hasOverlapDayMonthYearPrefix(s string) bool {
	i := 0
	for i < len(s) && i < 2 && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 || i+9 > len(s) || s[i] != ' ' {
		return false
	}
	i++
	for j := 0; j < 3; j++ {
		if !isUnicodeWordRune(rune(s[i+j])) {
			return false
		}
	}
	i += 3
	if s[i] != ' ' {
		return false
	}
	i++
	return i+4 <= len(s) && allOverlapASCIIDigits(s[i:i+4])
}

func hasOverlapMonthDayYearPrefix(s string) bool {
	if len(s) < 10 {
		return false
	}
	for j := 0; j < 3; j++ {
		if !isUnicodeWordRune(rune(s[j])) {
			return false
		}
	}
	if s[3] != ' ' {
		return false
	}
	i := 4
	dStart := i
	for i < len(s) && i < dStart+2 && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == dStart {
		return false
	}
	if i < len(s) && s[i] == ',' {
		i++
	}
	if i >= len(s) || s[i] != ' ' {
		return false
	}
	i++
	return i+4 <= len(s) && allOverlapASCIIDigits(s[i:i+4])
}

func containsOverlap4DigitYear(s string) bool {
	run := 0
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			run++
			if run == 4 {
				return true
			}
		} else {
			run = 0
		}
	}
	return false
}
