package generic

import (
	"bytes"
	"context"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

const genericOutsideWriteScanSubKind uint8 = 1

var (
	genericSharedOutsideWriteScanBuilds  atomic.Int64
	genericSharedOutsideWriteScanHits    atomic.Int64
	genericDisableSharedWriteScanForTest atomic.Bool
)

func genericSharedOutsideWriteScanStats() (builds, hits int64) {
	return genericSharedOutsideWriteScanBuilds.Load(), genericSharedOutsideWriteScanHits.Load()
}

func resetGenericSharedOutsideWriteScanStats() {
	genericSharedOutsideWriteScanBuilds.Store(0)
	genericSharedOutsideWriteScanHits.Store(0)
}

func withGenericDisableSharedWriteScan(disabled bool) func() {
	prev := genericDisableSharedWriteScanForTest.Swap(disabled)
	return func() {
		genericDisableSharedWriteScanForTest.Store(prev)
	}
}

type outsideWritePreparedGroup struct {
	groupIdx    int
	rep         *models.Mock
	repPrep     *preparedGenericPayload
	hasDateCand bool
	mocks       []*models.Mock
}

type outsideWriteScanItem struct {
	mock    *models.Mock
	group   *outsideWritePreparedGroup
	isNoisy bool
}

type outsideWriteScanSummaryState struct {
	groups     []*outsideWritePreparedGroup
	noisyMocks []*models.Mock
	totalMocks int

	sortOnce  sync.Once
	allSorted []*models.Mock

	receiptOnce sync.Once
	receiptOnly bool
}

func (st *outsideWriteScanSummaryState) isReceiptOnly(echo *genericDynamicEchoState, echoEpoch uint64, liveShapeKey string) bool {
	if st == nil || len(st.allSorted) == 0 {
		return false
	}
	st.receiptOnce.Do(func() {
		st.receiptOnly = genericShapeIsReceiptOnly(echo, echoEpoch, liveShapeKey, st.allSorted)
	})
	return st.receiptOnly
}

func (st *outsideWriteScanSummaryState) ensureSorted() {
	if st == nil {
		return
	}
	st.sortOnce.Do(func() {
		all := make([]*models.Mock, 0, st.totalMocks)
		for _, g := range st.groups {
			if len(g.mocks) > 1 {
				sort.SliceStable(g.mocks, func(i, j int) bool {
					return earlierRecordedGeneric(g.mocks[i], g.mocks[j])
				})
			}
			all = append(all, g.mocks...)
		}
		if len(st.noisyMocks) > 1 {
			sort.SliceStable(st.noisyMocks, func(i, j int) bool {
				return earlierRecordedGeneric(st.noisyMocks[i], st.noisyMocks[j])
			})
		}
		all = append(all, st.noisyMocks...)
		if len(all) > 1 && (len(st.groups) > 1 || len(st.noisyMocks) > 0) {
			sort.SliceStable(all, func(i, j int) bool {
				return earlierRecordedGeneric(all[i], all[j])
			})
		}
		st.allSorted = all
	})
}

type outsideWriteScanSummary struct {
	state *outsideWriteScanSummaryState
}

func isKnownPlainTextWriteVerb(v string) bool {
	switch strings.ToLower(v) {
	case "insert", "update", "delete", "replace", "create", "alter", "drop",
		"truncate", "merge", "upsert", "pub", "hpub", "publish", "send",
		"put", "post", "patch", "set", "del", "exec", "eval", "call",
		"write", "begin", "commit", "rollback":
		return true
	}
	return false
}

func isKnownPlainTextReadOnlyVerb(v string) bool {
	switch strings.ToLower(v) {
	case "read", "get", "select", "fetch", "find", "list", "scan",
		"query", "search", "head", "ping", "echo", "show", "describe",
		"explain", "count", "exists", "mget", "hget", "hgetall",
		"lrange", "smembers", "zrange":
		return true
	}
	return false
}

// genericPlainTextLeadingVerb returns the leading plain command verb when raw
// is a single-line non-JSON/XML UTF-8 text command (such as "WRITE log 123\n"
// or "READ own 456\n"), or "" otherwise.
func genericPlainTextLeadingVerb(raw []byte) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || len(trimmed) > 512 || !utf8.Valid(trimmed) {
		return ""
	}
	if bytes.IndexByte(trimmed, 0) >= 0 || bytes.IndexByte(trimmed, '\n') >= 0 || bytes.IndexByte(trimmed, '\r') >= 0 {
		return ""
	}
	switch trimmed[0] {
	case '{', '[', '<':
		return ""
	}
	fields := strings.Fields(stripLeadingSQLComments(string(trimmed)))
	if len(fields) == 0 || !isPlainCommandVerb(fields[0]) {
		return ""
	}
	return fields[0]
}

func genericOutsideWriteScanShapeKey(
	liveRaw []byte,
	liveShapeKey string,
	inOpenTest bool,
	nonExact bool,
	includeSpentBg bool,
	scopeTag string,
	extraTag string,
) (scanShape string, plainWriteVerb string) {
	var shapePart string
	if liveShapeKey != "" {
		shapePart = "p:" + liveShapeKey
	} else if verb := genericPlainTextLeadingVerb(liveRaw); verb != "" && isKnownPlainTextWriteVerb(verb) {
		plainWriteVerb = verb
		shapePart = "t:" + strings.ToLower(verb)
	} else {
		return "", ""
	}
	openTag := "0"
	if inOpenTest {
		openTag = "1"
	}
	nonExactTag := "0"
	if nonExact {
		nonExactTag = "1"
	}
	spentTag := "0"
	if includeSpentBg {
		spentTag = "1"
	}
	return scopeTag + "|" + openTag + "|" + nonExactTag + "|" + spentTag + "|" + extraTag + "|" + shapePart, plainWriteVerb
}

func runSharedOutsideWriteShapeScan(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	pool []*models.Mock,
	includeSpentBg bool,
	liveRaw []byte,
	liveShapeKey string,
	inOpenTest bool,
	nonExact bool,
	scopeTag string,
	extraTag string,
) (integrations.PreparedShapeScanResult[outsideWriteScanItem, outsideWriteScanSummary], bool, bool, error) {
	if genericDisableSharedWriteScanForTest.Load() || outsideRuleABypassFastPathForTest.Load() {
		return integrations.PreparedShapeScanResult[outsideWriteScanItem, outsideWriteScanSummary]{}, false, false, nil
	}
	scanShape, plainWriteVerb := genericOutsideWriteScanShapeKey(
		liveRaw, liveShapeKey, inOpenTest, nonExact, includeSpentBg, scopeTag, extraTag,
	)
	if scanShape == "" {
		return integrations.PreparedShapeScanResult[outsideWriteScanItem, outsideWriteScanSummary]{}, false, false, nil
	}

	key := integrations.ShapeScanKey{
		Kind:    models.GENERIC,
		SubKind: genericOutsideWriteScanSubKind,
		Shape:   scanShape,
	}
	limits := integrations.ShapeScanLimits{
		MaxItems:                     integrations.DefaultShapeScanMaxItems,
		MaxBytes:                     integrations.DefaultShapeScanMaxBytes,
		MaxBuckets:                   integrations.DefaultShapeScanMaxBuckets,
		UseStructuralOutsideRevision: true,
	}

	// Leader-local deduplication tables (accessed strictly inside the
	// singleflight leader goroutine).
	seenSig := make(map[genericReqPayloadSig]*outsideWritePreparedGroup, 8)
	rejectedSig := make(map[genericReqPayloadSig]struct{}, 8)

	stream := func(sctx context.Context, visit func(name string, load func() (*models.Mock, error)) bool) error {
		var seenPtr map[*models.Mock]struct{}
		var spentBg []*models.Mock
		if includeSpentBg {
			spentBg = integrations.SpentBackground(mockDb, models.GENERIC)
			if len(spentBg) > 0 {
				seenPtr = make(map[*models.Mock]struct{}, len(pool)+len(spentBg))
			}
		}
		for i, m := range pool {
			if i&255 == 0 && sctx != nil && sctx.Err() != nil {
				return sctx.Err()
			}
			if m == nil {
				continue
			}
			if seenPtr != nil {
				if _, dup := seenPtr[m]; dup {
					continue
				}
				seenPtr[m] = struct{}{}
			}
			mc := m
			if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
				return nil
			}
		}
		for i, m := range spentBg {
			if i&255 == 0 && sctx != nil && sctx.Err() != nil {
				return sctx.Err()
			}
			if m == nil {
				continue
			}
			if seenPtr != nil {
				if _, dup := seenPtr[m]; dup {
					continue
				}
				seenPtr[m] = struct{}{}
			}
			mc := m
			if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
				return nil
			}
		}
		return nil
	}

	prepare := func(m *models.Mock) (outsideWriteScanItem, int64, bool) {
		if m == nil || len(m.Spec.GenericRequests) == 0 {
			return outsideWriteScanItem{}, 0, false
		}
		if !genericOutsideMockBelongsToNoTest(mockDb, m) && (!inOpenTest || !integrations.InBackground(mockDb, m.Name)) {
			return outsideWriteScanItem{}, 0, false
		}
		if len(m.Noise) > 0 {
			approx := int64(256)
			if raw, okR := mockRecordedRawBounded(m); okR {
				approx += int64(len(raw)) * 2
			}
			return outsideWriteScanItem{mock: m, isNoisy: true}, approx, true
		}
		sig, okSig := genericSingleReqSig(m)
		if okSig {
			if _, rej := rejectedSig[sig]; rej {
				return outsideWriteScanItem{}, 0, false
			}
			if grp, hit := seenSig[sig]; hit {
				return outsideWriteScanItem{mock: m, group: grp}, 64, true
			}
		}
		raw, okR := mockRecordedRawBounded(m)
		if !okR {
			if okSig {
				rejectedSig[sig] = struct{}{}
			}
			return outsideWriteScanItem{}, 0, false
		}
		if liveShapeKey != "" {
			rp := prepareGenericPayload(raw, false)
			if rp == nil || rp.outsidePauseShapeKey() != liveShapeKey {
				if okSig {
					rejectedSig[sig] = struct{}{}
				}
				return outsideWriteScanItem{}, 0, false
			}
			grp := &outsideWritePreparedGroup{
				groupIdx:    -1,
				rep:         m,
				repPrep:     rp,
				hasDateCand: reqBytesContainDateCandidate(raw),
			}
			if okSig {
				seenSig[sig] = grp
			}
			return outsideWriteScanItem{mock: m, group: grp}, int64(256 + len(raw)*2), true
		}
		if plainWriteVerb != "" {
			if candVerb := genericPlainTextLeadingVerb(raw); candVerb != "" && isKnownPlainTextReadOnlyVerb(candVerb) {
				if isRefusedCommandPair(candVerb, plainWriteVerb, dynamicval.Options{}) {
					if okSig {
						rejectedSig[sig] = struct{}{}
					}
					return outsideWriteScanItem{}, 0, false
				}
			}
		}
		rp := prepareGenericPayload(raw, false)
		if rp == nil {
			if okSig {
				rejectedSig[sig] = struct{}{}
			}
			return outsideWriteScanItem{}, 0, false
		}
		grp := &outsideWritePreparedGroup{
			groupIdx:    -1,
			rep:         m,
			repPrep:     rp,
			hasDateCand: reqBytesContainDateCandidate(raw),
		}
		if okSig {
			seenSig[sig] = grp
		}
		return outsideWriteScanItem{mock: m, group: grp}, int64(256 + len(raw)*2), true
	}

	fold := func(summary *outsideWriteScanSummary, item outsideWriteScanItem, _ int64) {
		if summary.state == nil {
			summary.state = &outsideWriteScanSummaryState{}
		}
		st := summary.state
		if item.isNoisy {
			st.noisyMocks = append(st.noisyMocks, item.mock)
		} else if item.group != nil {
			if item.group.groupIdx < 0 {
				item.group.groupIdx = len(st.groups)
				st.groups = append(st.groups, item.group)
			}
			item.group.mocks = append(item.group.mocks, item.mock)
		}
		st.totalMocks++
	}

	res, fromCache, err := integrations.RunSharedPreparedShapeScan(
		ctx, mockDb, key, limits, stream, prepare, fold,
	)
	if err != nil {
		return res, fromCache, false, err
	}
	if fromCache {
		genericSharedOutsideWriteScanHits.Add(1)
	} else {
		genericSharedOutsideWriteScanBuilds.Add(1)
		if logger != nil && logger.Core().Enabled(zap.DebugLevel) {
			groups := 0
			total := 0
			if res.Summary.state != nil {
				groups = len(res.Summary.state.groups)
				total = res.Summary.state.totalMocks
			}
			logger.Debug("generic outside write shared shape scan built",
				zap.String("shape", scanShape),
				zap.Int("groups", groups),
				zap.Int("mocks", total),
				zap.Bool("complete", res.Complete),
				zap.Bool("truncated", res.Truncated))
		}
	}
	return res, fromCache, true, nil
}

// matchOutsideChangedWriteHomogeneousFast handles a complete shared-scan
// cohort where every kept recording has byte-identical request bytes (1 group,
// 0 noisy mocks, no date candidates). Evaluating dynamicval once against the
// group representative is bit-for-bit identical to evaluating every copy in
// the group and drops O(200 * 6000) work to O(200 * 1).
func matchOutsideChangedWriteHomogeneousFast(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	root integrations.MockMemDb,
	reqBuff [][]byte,
	liveRaw []byte,
	livePrep *preparedGenericPayload,
	liveShapeKey string,
	echo *genericDynamicEchoState,
	echoEpoch uint64,
	scopeKey genericDynamicScopeKey,
	hasScope bool,
	inOpenTest bool,
	baseOpts dynamicval.Options,
	isUsed func(*models.Mock) bool,
	g *outsideWritePreparedGroup,
) (matched *models.Mock, exhausted bool, refusePause bool, exactSwitchOK bool, bindings []genericDynamicBinding, outScope genericDynamicScopeKey, outHasScope bool) {
	work := 0
	opts := baseOpts
	if g.rep != nil {
		opts.RecordedAt = g.rep.Spec.ReqTimestampMock
	}
	res := matchGenericDynamicPreparedWithWriteLookup(ctx, g.repPrep, livePrep, opts, echo, scopeKey, hasScope, true, nil, nil, &work)
	if res.aborted {
		return nil, false, false, false, nil, genericDynamicScopeKey{}, false
	}
	groupFits := res.matched && !res.opaqueBinaryDiff && res.unclearReason != "binary_frame_diff" && res.unclearReason != "token_count_unclear"
	shapeCands := g.mocks
	if len(shapeCands) == 0 {
		return nil, false, false, false, nil, genericDynamicScopeKey{}, false
	}

	atAppStart := genericIsAtAppStart(mockDb, inOpenTest)
	shapeReceiptOnly := genericShapeIsReceiptOnly(echo, echoEpoch, liveShapeKey, shapeCands)
	isTDSWrite := isTDSOutsideWritePacket(liveRaw)
	isBrokerWrite := isGenericOutsideBrokerProtocolWrite(liveRaw)
	enforceBareReceiptAdmit := !isTDSWrite && !isBrokerWrite && !isGenericOutsideHandshakeOrLogin(liveRaw)
	if res.verdict.refusedTDSWhereKey {
		return nil, false, true, false, nil, genericDynamicScopeKey{}, false
	}
	if genericOutsideWriteRefusesCandidate(enforceBareReceiptAdmit, atAppStart, shapeReceiptOnly || genericMockIsBareReceipt(g.rep), g.rep, res) {
		return nil, false, true, false, nil, genericDynamicScopeKey{}, false
	}
	if groupFits && res.usedUnnamedPlainNumber && (!shapeReceiptOnly || !genericReleasedWouldAnswer(g.rep, reqBuff)) {
		return nil, false, true, false, nil, genericDynamicScopeKey{}, false
	}
	refusedPlainNumber := !groupFits && res.usedUnnamedPlainNumber
	if !groupFits && liveShapeKey == "" {
		if refusedPlainNumber && !shapeReceiptOnly {
			return nil, false, true, false, nil, genericDynamicScopeKey{}, false
		}
		return nil, false, false, false, nil, genericDynamicScopeKey{}, false
	}

	var diffs []integrations.OutsideWriteDiff
	if groupFits {
		diffs = appendGenericOutsideWriteDiffs(nil, res, false)
	} else {
		diffs = []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}}
	}

	exactRepeatAllowed := res.matched && res.unclearCount == 0 && !res.anyUnclear && res.mostlyDiffTextCount == 0 &&
		!res.nonDateAppMadeInt && !res.nonTimestampAppMadeInt && len(res.nonDateAppMadeStrHashes) == 0 && !res.nonDateAppMadeOverflow

	allFitsServedNonFitting := false
	if !inOpenTest && groupFits && echo != nil {
		allFitsServedNonFitting = true
		for _, m := range shapeCands {
			if !isUsed(m) || !echo.isOutsideWriteServedNonFitting(genericRefusedKey(m)) {
				allFitsServedNonFitting = false
				break
			}
		}
	}

	nonFitAllBlocked := false
	reqIsUsed := isUsed
	if !inOpenTest && !groupFits && g.rep != nil {
		if !genericReleasedWouldAnswer(g.rep, reqBuff) ||
			outsideRuleAViolatesChangedWHOGuard(g.repPrep.raw, liveRaw, baseOpts) ||
			outsideNonFitViolatesKnownRecordedValue(g.repPrep.raw, liveRaw, baseOpts) {
			nonFitAllBlocked = true
			reqIsUsed = func(*models.Mock) bool { return true }
		}
	}

	req := integrations.OutsideChangedCallRequest[*models.Mock]{
		ShapeKey: liveShapeKey,
		Diffs:    diffs,
		MockOf:   func(m *models.Mock) *models.Mock { return m },
		IsUsed:   reqIsUsed,
		Fits: func(*models.Mock) bool {
			return groupFits
		},
		AnswerBytes: genericCanonicalAnswerBytesForPause,
	}
	var dec integrations.OutsidePauseDecision[*models.Mock]
	if inOpenTest {
		dec = integrations.DecideInOpenTestOutsideChangedCall(root, req, shapeCands)
	} else {
		dec = integrations.DecideOutsideChangedCall(root, req, shapeCands)
	}

	var outBindings []genericDynamicBinding
	if groupFits && len(res.bindings) > 0 {
		outBindings = res.bindings
	}

	switch dec.Action {
	case integrations.OutsidePauseServe:
		if !groupFits && refusedPlainNumber && !dec.AnswersHasData && !shapeReceiptOnly {
			return nil, false, true, false, nil, genericDynamicScopeKey{}, false
		}
		if enforceBareReceiptAdmit && !groupFits && !dec.AnswersHasData && shapeReceiptOnly {
			return nil, false, true, false, nil, genericDynamicScopeKey{}, false
		}
		chosen := dec.Mock
		if !inOpenTest && !groupFits && echo != nil && chosen != nil {
			echo.markOutsideWriteServedNonFitting(genericRefusedKey(chosen))
		}
		return chosen, false, false, groupFits && (!dec.AnswersHasData || exactRepeatAllowed), outBindings, scopeKey, hasScope
	case integrations.OutsidePauseRefuse:
		if !inOpenTest && allFitsServedNonFitting && nonFitAllBlocked && groupFits {
			curPause, sched, hasSched := integrations.CurrentPauseIndex(root)
			inCurPause := func(m *models.Mock) bool {
				if !hasSched || sched == nil || dec.CurrentPause < 0 {
					return true
				}
				pIdx, okP := integrations.RecordingPauseIndex(sched, m)
				return okP && pIdx == curPause
			}
			receiptFitOK := !dec.AnswersHasData && enforceBareReceiptAdmit && shapeReceiptOnly
			for i := len(shapeCands) - 1; i >= 0; i-- {
				m := shapeCands[i]
				if inCurPause(m) && (receiptFitOK || genericReleasedWouldAnswer(m, reqBuff)) {
					return m, true, false, false, outBindings, scopeKey, hasScope
				}
			}
			for i := len(shapeCands) - 1; i >= 0; i-- {
				m := shapeCands[i]
				if receiptFitOK || genericReleasedWouldAnswer(m, reqBuff) {
					return m, true, false, false, outBindings, scopeKey, hasScope
				}
			}
		}
		if (!enforceBareReceiptAdmit || groupFits) && inOpenTest && !dec.AnswersHasData && genericShapeIsReceiptOnly(echo, echoEpoch, liveShapeKey, shapeCands) {
			if !outsideRuleAViolatesChangedWHOGuard(g.repPrep.raw, liveRaw, baseOpts) &&
				!outsideNonFitViolatesKnownRecordedValue(g.repPrep.raw, liveRaw, baseOpts) {
				for i := len(shapeCands) - 1; i >= 0; i-- {
					c := shapeCands[i]
					if c != nil && (enforceBareReceiptAdmit || genericReleasedWouldAnswer(c, reqBuff)) {
						return c, true, false, false, outBindings, scopeKey, hasScope
					}
				}
			}
		}
		if !enforceBareReceiptAdmit && !dec.AnswersHasData && !inOpenTest && !groupFits && shapeReceiptOnly {
			return nil, false, false, false, nil, genericDynamicScopeKey{}, false
		}
		return nil, false, true, false, nil, genericDynamicScopeKey{}, false
	case integrations.OutsidePauseAsToday:
		if refusedPlainNumber && !dec.AnswersHasData && !shapeReceiptOnly {
			return nil, false, true, false, nil, genericDynamicScopeKey{}, false
		}
		if enforceBareReceiptAdmit && !groupFits && !dec.AnswersHasData && shapeReceiptOnly {
			return nil, false, true, false, nil, genericDynamicScopeKey{}, false
		}
		if groupFits {
			for _, m := range shapeCands {
				if !reqIsUsed(m) {
					return m, false, false, !dec.AnswersHasData || exactRepeatAllowed, outBindings, scopeKey, hasScope
				}
			}
			for i := len(shapeCands) - 1; i >= 0; i-- {
				last := shapeCands[i]
				if genericReleasedWouldAnswer(last, reqBuff) {
					return last, true, false, false, outBindings, scopeKey, hasScope
				}
			}
		}
		if !enforceBareReceiptAdmit && !dec.AnswersHasData {
			if !inOpenTest && integrations.OutsideTestView(mockDb) {
				return nil, false, false, false, nil, genericDynamicScopeKey{}, false
			}
			if !outsideRuleAViolatesChangedWHOGuard(g.repPrep.raw, liveRaw, baseOpts) &&
				!outsideNonFitViolatesKnownRecordedValue(g.repPrep.raw, liveRaw, baseOpts) {
				for i := len(shapeCands) - 1; i >= 0; i-- {
					c := shapeCands[i]
					if c != nil && genericReleasedWouldAnswer(c, reqBuff) {
						return c, true, false, false, outBindings, scopeKey, hasScope
					}
				}
			}
		}
		return nil, false, true, false, nil, genericDynamicScopeKey{}, false
	case integrations.OutsidePauseFallbackReleased:
		singleNonReceiptData := false
		if len(shapeCands) == 1 && !dec.AnswersHasData && !dec.SingleAnswerReceiptOnly && shapeCands[0] != nil {
			if inOpenTest || !atAppStart {
				singleNonReceiptData = true
			} else if ans := genericCanonicalAnswerBytesForPause(shapeCands[0]); len(ans) >= 8 && ans[0] == 0x04 {
				singleNonReceiptData = true
			}
		}
		if singleNonReceiptData {
			single := shapeCands[0]
			curPause, sched, hasSched := integrations.CurrentPauseIndex(root)
			inAllowedPause := func(m *models.Mock) bool {
				if !hasSched || sched == nil || dec.CurrentPause < 0 {
					return true
				}
				pIdx, okP := integrations.RecordingPauseIndex(sched, m)
				if okP && pIdx == curPause {
					return true
				}
				if inOpenTest && okP && curPause < sched.Len() {
					win := sched.Window(curPause)
					at := models.PlaceOf(m)
					if !win.Start.IsZero() && !win.End.IsZero() && !at.Before(win.Start) && !at.After(win.End) {
						return true
					}
				}
				return false
			}
			if isUsed(single) || !inAllowedPause(single) {
				return nil, false, true, false, nil, genericDynamicScopeKey{}, false
			}
			if inOpenTest {
				if !groupFits {
					return nil, false, true, false, nil, genericDynamicScopeKey{}, false
				}
				for _, d := range diffs {
					if !d.MarkedOrMasked && !d.ListOrderOnly &&
						(d.Verdict != dynamicval.VerdictAppMinted || d.Kind != dynamicval.KindTimestamp) {
						return nil, false, true, false, nil, genericDynamicScopeKey{}, false
					}
				}
			} else if !groupFits {
				if nonFitAllBlocked ||
					outsideRuleAViolatesChangedWHOGuard(g.repPrep.raw, liveRaw, baseOpts) ||
					outsideNonFitViolatesKnownRecordedValue(g.repPrep.raw, liveRaw, baseOpts) {
					return nil, false, true, false, nil, genericDynamicScopeKey{}, false
				}
				if echo != nil {
					echo.markOutsideWriteServedNonFitting(genericRefusedKey(single))
				}
			}
			return single, false, false, groupFits && exactRepeatAllowed, outBindings, scopeKey, hasScope
		}
		if groupFits {
			curPause, sched, hasSched := integrations.CurrentPauseIndex(root)
			inCurPause := func(m *models.Mock) bool {
				if !hasSched || sched == nil || dec.CurrentPause < 0 {
					return true
				}
				pIdx, okP := integrations.RecordingPauseIndex(sched, m)
				return okP && pIdx == curPause
			}
			for _, m := range shapeCands {
				if !isUsed(m) && inCurPause(m) {
					return m, false, false, !dec.AnswersHasData || exactRepeatAllowed, outBindings, scopeKey, hasScope
				}
			}
			allowDataRepeat := atAppStart || (!dec.AnswersHasData && (dec.SingleAnswerReceiptOnly || genericShapeIsReceiptOnly(echo, echoEpoch, liveShapeKey, shapeCands)))
			if !allowDataRepeat {
				return nil, false, true, false, nil, genericDynamicScopeKey{}, false
			}
			receiptFitOK := !dec.AnswersHasData && enforceBareReceiptAdmit && shapeReceiptOnly
			for i := len(shapeCands) - 1; i >= 0; i-- {
				m := shapeCands[i]
				if inCurPause(m) && (receiptFitOK || genericReleasedWouldAnswer(m, reqBuff)) {
					return m, true, false, false, outBindings, scopeKey, hasScope
				}
			}
			for i := len(shapeCands) - 1; i >= 0; i-- {
				m := shapeCands[i]
				if receiptFitOK || genericReleasedWouldAnswer(m, reqBuff) {
					return m, true, false, false, outBindings, scopeKey, hasScope
				}
			}
			return nil, false, true, false, nil, genericDynamicScopeKey{}, false
		}
		return nil, false, enforceBareReceiptAdmit && shapeReceiptOnly && !dec.AnswersHasData, false, nil, genericDynamicScopeKey{}, false
	default:
		return nil, false, false, false, nil, genericDynamicScopeKey{}, false
	}
}

func canReturnEarlyOnBgSnapRefuse(
	mockDb integrations.MockMemDb,
	reqBuff [][]byte,
	ownRem []*models.Mock,
	skipFn func(*models.Mock) bool,
	isRead bool,
) bool {
	if isRead {
		return false
	}
	if len(ownRem) == 0 {
		return true
	}
	total := totalBytes(reqBuff)
	if total == 0 || total > maxGenericDynamicValBytes {
		return false
	}
	liveRaw := joinChunksBounded(reqBuff, total)
	if isAMQP091PureHeartbeat(reqBuff) {
		return false
	}
	if frames, ok := parseAMQP091Frames(liveRaw); ok && len(frames) > 0 {
		return false
	}
	if _, ok := parseLDAPBERRequestOp(liveRaw); ok {
		return false
	}
	if _, _, ok := extractStrictWriteTarget(liveRaw); ok {
		return false
	}
	if units, _, ok := splitMQTTPublishUnits(liveRaw); ok && len(units) > 0 {
		return false
	}
	if units, ok := splitSTOMPSendUnits(liveRaw); ok && len(units) > 0 {
		return false
	}
	if isGenericOutsideHandshakeOrLogin(liveRaw) || !genericExactMatching(mockDb) {
		return false
	}
	allowOwn := func(m *models.Mock) bool {
		if m == nil || (skipFn != nil && skipFn(m)) {
			return false
		}
		if isExactOrMaskedMatch(m, reqBuff) {
			return true
		}
		if integrations.BorrowedByChangedCall(mockDb, m.Name, dynamicval.VerdictUnclear) {
			return false
		}
		return genericAllowChangedValue(mockDb, m, dynamicval.VerdictUnclear, dynamicval.KindNone, false, true)
	}
	if findExactMatchOutcomeFiltered(ownRem, reqBuff, allowOwn) != -1 {
		return false
	}
	if findBinaryMatchFiltered(ownRem, reqBuff, liveRaw, 0.9, allowOwn) != -1 {
		return false
	}
	return true
}

func formatNonExactExtraTag(nonExactCount int) string {
	if nonExactCount <= 0 {
		return "0"
	}
	return strconv.Itoa(nonExactCount)
}

func formatDirectPoolTag(pool []*models.Mock) string {
	n := len(pool)
	if n == 0 {
		return "0"
	}
	return strconv.Itoa(n) + ":" + pointerTag(pool[0]) + ":" + pointerTag(pool[n/2]) + ":" + pointerTag(pool[n-1])
}

func pointerTag(m *models.Mock) string {
	if m == nil {
		return "nil"
	}
	if m.Name != "" {
		return m.Name
	}
	return "anon"
}

// m0OpenTestBinaryFallbackBlocked blocks the non-exact (M0) 0.9 / 0.4 Jaccard
// binary similarity fallback while a test is open when a non-write plain-text
// or RESP call differs from the candidate on an unnamed numeric ID or command
// verb (such as "READ own 8900150\n" vs "READ own 1500001\n").
func m0OpenTestBinaryFallbackBlocked(mockDb integrations.MockMemDb, cand *models.Mock, liveRaw []byte, reqBuff [][]byte) bool {
	if cand == nil || len(liveRaw) == 0 || len(cand.Noise) > 0 {
		return false
	}
	if isGenericOutsideWriteRequest(mockDb, reqBuff) || isGenericOutsideHandshakeOrLogin(liveRaw) {
		return false
	}
	recRaw, ok := mockRecordedRawBounded(cand)
	if !ok || len(recRaw) == 0 || bytes.Equal(recRaw, liveRaw) {
		return false
	}
	if !utf8.Valid(liveRaw) || !utf8.Valid(recRaw) {
		return false
	}
	if bytes.IndexByte(liveRaw, 0) >= 0 || bytes.IndexByte(recRaw, 0) >= 0 {
		return false
	}
	rLines := strings.Split(strings.TrimSpace(string(recRaw)), "\n")
	lLines := strings.Split(strings.TrimSpace(string(liveRaw)), "\n")
	if len(rLines) != len(lLines) || len(rLines) == 0 {
		return false
	}
	hasNumDiff := false
	for li := range rLines {
		rToks := strings.Fields(strings.TrimSpace(rLines[li]))
		lToks := strings.Fields(strings.TrimSpace(lLines[li]))
		if len(rToks) != len(lToks) {
			return false
		}
		for ti := range rToks {
			if rToks[ti] == lToks[ti] {
				continue
			}
			if li == 0 && ti == 0 && isPlainCommandVerb(rToks[ti]) && isPlainCommandVerb(lToks[ti]) {
				if isRefusedCommandPair(rToks[ti], lToks[ti], dynamicval.Options{}) {
					return true
				}
			}
			if isPlainNumericWord(rToks[ti]) && isPlainNumericWord(lToks[ti]) {
				hasNumDiff = true
				continue
			}
			return false
		}
	}
	return hasNumDiff
}
