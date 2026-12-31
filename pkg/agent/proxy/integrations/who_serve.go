package integrations

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

var errWhoServeStreamNotWhole = errors.New("who serve: shape stream incomplete (whole=false)")

// WhoServeOutcome is the three-way decision returned by WhoServe.
type WhoServeOutcome uint8

const (
	// WhoServeFallthrough means WhoServe did not decide the call (any doubt,
	// incomplete index/stream, cap hit, cancellation, or full-way required):
	// the parser runs its existing full path unchanged.
	WhoServeFallthrough WhoServeOutcome = iota
	// WhoServeRefuse means Half 1 proved zero recordings of this shape can
	// serve the live WHO values (0 recording loads).
	WhoServeRefuse
	// WhoServeServe means Half 2 narrowed (or DecideFull over the full shape
	// stream selected) Chosen.
	WhoServeServe
)

// WhoCompareVerdict is the per-recording comparison result returned by
// WhoServeAdapter.CompareOne.
type WhoCompareVerdict uint8

const (
	// WhoCompareNoMatch means cand does not serve the live call; WhoServe
	// continues to the next narrowed candidate in canonical order.
	WhoCompareNoMatch WhoCompareVerdict = iota
	// WhoCompareServe means cand is a safe direct serve (exact or unambiguous
	// in-scope match that does not require whole-shape classification).
	WhoCompareServe
	// WhoCompareNeedFullDecision means serving/refusing requires a whole-shape
	// decision (such as DecideOutsideChangedCall or distinct-answer checks):
	// WhoServe will NEVER pass a narrowed list to that decision and instead
	// hands the FULL shape stream to DecideFull.
	WhoCompareNeedFullDecision
	// WhoCompareOutOfWindow means cand matches this customer's WHO value but
	// lies in an ineligible later pause (or future window) and MUST NOT be
	// served early. When EVERY narrowed recording of this customer returns
	// WhoCompareOutOfWindow (and the refusal-eligible WHO keys prove the
	// narrowed list is complete), WhoServe returns WhoServeRefuse at once
	// without falling through to a full-shape walk.
	WhoCompareOutOfWindow
)

// WhoServeField is one structured (non-JSON or protocol-extracted) request
// field supplied by a parser adapter.
type WhoServeField struct {
	Field  string
	Value  string
	Who    bool
	Masked bool
}

// WhoServeJSONBody is one additional raw JSON payload with an optional path
// prefix (for multi-JSON-column SQL rows, multi-argument Redis commands, or
// multi-part messages).
type WhoServeJSONBody struct {
	Body   []byte
	Prefix string
}

// WhoServeExtract carries one recording's or live call's raw JSON body and/or
// structured fields for unified two-form extraction inside WhoServe.
type WhoServeExtract struct {
	JSONBody    []byte
	JSONPrefix  string
	ExtraJSON   []WhoServeJSONBody
	Fields      []WhoServeField
	BareReceipt bool
	EarlierTest bool
	Skip        bool
	Undecided   bool
}

// WhoServeAdapter is the single compile-time-complete contract every protocol
// parser implements to use WhoServe. Parsers hold zero sidecar caches and
// never walk JSON or call DecideOutsideChangedCall on a narrowed slice.
type WhoServeAdapter interface {
	// Kind returns the protocol models.Kind.
	Kind() models.Kind

	// ShapeKey returns the canonical set-wide shape key (including any
	// protocol-specific scope/DB discriminator). Empty fails open to
	// WhoServeFallthrough without caching.
	ShapeKey() string

	// StreamShape MUST stream the complete set-wide, view-independent shape
	// (never a caller-restricted open-test or held subset). Returning
	// whole=false or err!=nil fails open to WhoServeFallthrough and NEVER
	// caches a partial scan as complete.
	StreamShape(ctx context.Context, visit func(*models.Mock) bool) (whole bool, err error)

	// ExtractMock returns the raw JSON body and/or structured fields of one
	// recorded mock. Setting Undecided=true always poisons the shape (never
	// treated as Skip).
	ExtractMock(m *models.Mock) WhoServeExtract

	// ExtractLive returns the raw JSON body and/or structured fields of the
	// live request. Returning ok=false fails open to WhoServeFallthrough.
	ExtractLive() (WhoServeExtract, bool)

	// LoadByName hydrates one narrowed candidate by mock name. Any error,
	// missing mock, or ok=false fails open to WhoServeFallthrough (never turns
	// a transient load/admit error into a hard refusal).
	LoadByName(ctx context.Context, name string) (*models.Mock, bool, error)

	// CompareOne compares the live call against ONE loaded narrowed recording.
	// Implementations MUST return WhoCompareServe ONLY for exact/unambiguous
	// matches so a later narrowed candidate cannot improperly override an
	// earlier candidate's WhoCompareNeedFullDecision.
	CompareOne(cand *models.Mock) WhoCompareVerdict

	// DecideFull runs the parser's existing whole-shape decision (e.g.
	// DecideOutsideChangedCall) when narrowed comparison requires full-shape
	// classification. full ALWAYS streams the complete adapter.StreamShape,
	// never a narrowed candidate slice. Returning WhoServeFallthrough lets the
	// parser's existing path run unchanged.
	DecideFull(ctx context.Context, full func(visit func(*models.Mock) bool) (whole bool, err error)) (WhoServeOutcome, *models.Mock, error)
}

// WhoServeOptions configures caller-scoped options for one WhoServe call.
type WhoServeOptions struct {
	// CacheNamespace isolates protocols sharing models.GENERIC inside the
	// unified shapeScanStore cache.
	CacheNamespace string

	// UserNoise holds user-configured body/request noise paths (wildcards
	// honored identically across JSONBody and Fields via MaybeSamePlace).
	// Applied at query time so caller 1's UserNoise never poisons caller 2.
	UserNoise map[string][]string

	// Origin carries dynamicval.Options (OriginIndexComplete, IsInboundPair,
	// LookupInboundRecHashes). When !Origin.OriginIndexComplete(), Half 1
	// hard refusal is disabled.
	Origin dynamicval.Options

	// RemaskValue optionally maps a live (field, value) to its deterministic
	// remasked recording value when a PII remasker is active.
	RemaskValue func(field, liveVal string) (remasked string, active bool)

	// IgnoreMockNoise ignores unanchored/wildcard Mock.Noise and
	// Spec.ReqBodyNoise when building RequestPlaceMatcher (e.g. MongoDB).
	IgnoreMockNoise bool

	// TreatPIIMaskedWHOAsMarked is retained for caller compatibility. Any
	// masked or cut recorded WHO value in the shape always yields Undecided
	// (WhoServeFallthrough) so the driver never takes away a right answer.
	TreatPIIMaskedWHOAsMarked bool

	// DisableRefuse suppresses Half 1 WhoServeRefuse for this caller while
	// still allowing Half 2 narrowing or WhoServeFallthrough.
	DisableRefuse bool
}

// WhoServeResult carries the immutable decision of WhoServe.
type WhoServeResult struct {
	Outcome WhoServeOutcome
	Chosen  *models.Mock
	Summary ShapeRefusalSummary
	Err     error
}

// WhoServe is the single shared Half 1 (O(1) WHO refusal) + Half 2 (WHO
// narrowing + full-list fallback decision) driver.
//
// Invariants enforced by construction:
//   - Singleflight bounded caching via LoadOrBuildShapeRefusalIndex (zero
//     parser sidecar caches; recorded WHO field promotions live inside the
//     immutable *ShapeRefusalIndex so >256 eviction and rulesGen bumps can
//     never desync).
//   - Waiters block on singleflight and unblock promptly on ctx.Done() without
//     poisoning the leader or peer waiters.
//   - Every doubt (whole=false, load/stream error, cap hit, corrupt/oversized
//     recording, Undecided recording, incomplete origin index, LoadByName miss)
//     returns WhoServeFallthrough ("the way before") and never hard-refuses.
//   - Half 2 NEVER passes a narrowed slice to DecideOutsideChangedCall:
//     DecideFull always receives the full StreamShape.
//   - Form A (JSONBody) and Form B (Fields) execute the exact same masking,
//     redaction, UserNoise, inbound-exempt, DeliveredFakes, and remask rules.
func WhoServe(
	ctx context.Context,
	db MockMemDb,
	adapter WhoServeAdapter,
	opts WhoServeOptions,
) WhoServeResult {
	if ctx != nil && ctx.Err() != nil {
		return WhoServeResult{Outcome: WhoServeFallthrough, Err: ctx.Err()}
	}
	if adapter == nil {
		return WhoServeResult{Outcome: WhoServeFallthrough}
	}
	shapeKey := strings.TrimSpace(adapter.ShapeKey())
	if shapeKey == "" {
		return WhoServeResult{Outcome: WhoServeFallthrough}
	}

	// Pre-check live payload before touching the index so oversized (>4 MiB) or
	// unclear live requests fail open in O(1) without unbounded decoding.
	live, okLive := adapter.ExtractLive()
	if !okLive || live.Undecided || live.Skip {
		return WhoServeResult{Outcome: WhoServeFallthrough}
	}
	if len(live.JSONBody) > defaultJSONWHOMaxBodyBytes {
		return WhoServeResult{Outcome: WhoServeFallthrough}
	}
	hasExtraJSON := false
	for _, ej := range live.ExtraJSON {
		if len(ej.Body) > defaultJSONWHOMaxBodyBytes {
			return WhoServeResult{Outcome: WhoServeFallthrough}
		}
		if len(ej.Body) > 0 {
			hasExtraJSON = true
		}
	}
	if len(live.JSONBody) == 0 && !hasExtraJSON && len(live.Fields) == 0 {
		return WhoServeResult{Outcome: WhoServeFallthrough}
	}

	// Derive session/inbound/origin flags directly from db (falling back to
	// unwrapShapeScanBase(db)) so parsers cannot forget MockReplaySession,
	// InboundOriginOf(unread/truncated), PrebuiltOriginIndexProvider, or
	// DeliveredPIIMaskedFakes.
	rootDB := unwrapShapeScanBase(db)
	if rootDB == nil {
		rootDB = db
	}
	effOpts := opts
	if MockReplaySession(db) || (rootDB != db && MockReplaySession(rootDB)) {
		effOpts.Origin.MockReplay = true
	}
	callerInboundField := opts.Origin.IsInboundFieldValue
	callerLookupNil := opts.Origin.LookupInboundRecHashes == nil
	inboundBlocked := false
	inboundKS, unread := InboundOriginOf(db)
	if inboundKS == nil && !unread && rootDB != db {
		inboundKS, unread = InboundOriginOf(rootDB)
	}
	if inboundKS == nil && !unread && opts.Origin.PhraseScopeOwner != nil {
		inboundKS = opts.Origin.PhraseScopeOwner
	}
	if unread || (inboundKS != nil && inboundKS.InboundAnyTruncated()) {
		inboundBlocked = true
	} else if inboundKS != nil && effOpts.Origin.LookupInboundRecHashes == nil {
		effOpts.Origin.LookupInboundRecHashes = inboundKS.LookupInboundRecHashes
	}
	var prebuiltState PrebuiltOriginIndexState
	var prebuiltSnap *OriginIndexSnapshot
	if p, ok := db.(PrebuiltOriginIndexProvider); ok {
		prebuiltSnap, prebuiltState = p.PrebuiltOriginIndex()
	}
	if prebuiltState == PrebuiltOriginIndexAbsent && rootDB != db {
		if p, ok := rootDB.(PrebuiltOriginIndexProvider); ok {
			prebuiltSnap, prebuiltState = p.PrebuiltOriginIndex()
		}
	}
	if prebuiltState == PrebuiltOriginIndexIncomplete ||
		(prebuiltState == PrebuiltOriginIndexReady && (prebuiltSnap == nil || prebuiltSnap.Incomplete())) {
		inboundBlocked = true
	}
	df := DeliveredPIIMaskedFakes(db)
	if df == nil && rootDB != db {
		df = DeliveredPIIMaskedFakes(rootDB)
	}

	cacheShape := buildWhoServeCacheShape(shapeKey, effOpts)
	cfg := ShapeRefusalConfig{
		Kind:  adapter.Kind(),
		Shape: cacheShape,
		Stream: func(bctx context.Context, visit func(*models.Mock) bool) error {
			if bctx != nil && bctx.Err() != nil {
				return bctx.Err()
			}
			stopped := false
			whole, err := adapter.StreamShape(bctx, func(m *models.Mock) bool {
				if stopped {
					return false
				}
				if bctx != nil && bctx.Err() != nil {
					stopped = true
					return false
				}
				if !visit(m) {
					stopped = true
					return false
				}
				return true
			})
			if err != nil {
				return err
			}
			if !stopped && !whole {
				return errWhoServeStreamNotWhole
			}
			return nil
		},
		Extract: func() func(*models.Mock) ShapeRefusalRecordingFacts {
			var piiCache whoServePIIParseCache
			return func(m *models.Mock) ShapeRefusalRecordingFacts {
				return extractWhoServeMockFactsCached(m, adapter, effOpts, &piiCache)
			}
		}(),
	}

	buildRes := LoadOrBuildShapeRefusalIndex(ctx, db, cfg)
	if ctx != nil && ctx.Err() != nil {
		return WhoServeResult{Outcome: WhoServeFallthrough, Err: ctx.Err()}
	}
	summary := buildRes.Index.Summary()
	if buildRes.Err != nil || buildRes.Index == nil || buildRes.Status != ShapeRefusalBuildComplete {
		return WhoServeResult{Outcome: WhoServeFallthrough, Summary: summary}
	}
	idx := buildRes.Index
	if idx.NumRecordings() == 0 || summary.UndecidedCount > 0 {
		return WhoServeResult{Outcome: WhoServeFallthrough, Summary: summary}
	}

	liveKeys, refusalKeys, allRefusalKeys, extraMarked, liveOK := extractWhoServeLiveKeys(ctx, live, idx, df, inboundKS, callerInboundField, callerLookupNil, adapter.LoadByName, effOpts)
	if !liveOK || (len(liveKeys) == 0 && len(refusalKeys) == 0) {
		return WhoServeResult{Outcome: WhoServeFallthrough, Summary: summary}
	}

	// Check DeliveredPIIMaskedFakes and InboundOrigin unread/truncated state
	// before Half 1 refusal.
	refuseBlocked := effOpts.DisableRefuse || inboundBlocked || !effOpts.Origin.OriginIndexComplete()
	if df != nil && (df.HasIncomplete() || df.HasLegacy()) {
		refuseBlocked = true
	}

	// Half 1: O(1) WHO refusal with 0 recording loads.
	// Pass ONLY refusalKeys (never non-refusal find keys such as un-remasked
	// masked stand-in places or unmarked clear siblings between tests) so
	// Half 1 never refuses without certainty.
	if !refuseBlocked && len(refusalKeys) > 0 {
		qres := idx.Query(refusalKeys, true, extraMarked)
		if qres.Outcome == ShapeRefusalDefinitelyNone {
			return WhoServeResult{
				Outcome: WhoServeRefuse,
				Summary: summary,
			}
		}
	}

	if len(liveKeys) == 0 {
		return WhoServeResult{Outcome: WhoServeFallthrough, Summary: summary}
	}

	// Half 2: narrow strictly to this live WHO value's own recordings.
	// NarrowByWho NEVER returns DefinitelyNone; any ambiguity falls through.
	nres := idx.NarrowByWho(liveKeys, extraMarked)
	if nres.Outcome != ShapeRefusalHasCandidates || len(nres.CandidateNames) == 0 {
		return WhoServeResult{Outcome: WhoServeFallthrough, Summary: summary}
	}

	needFull := false
	allOutOfWindow := true
	outOfWindowCount := 0
	for _, name := range nres.CandidateNames {
		if ctx != nil && ctx.Err() != nil {
			return WhoServeResult{Outcome: WhoServeFallthrough, Summary: summary, Err: ctx.Err()}
		}
		cand, ok, err := adapter.LoadByName(ctx, name)
		if ctx != nil && ctx.Err() != nil {
			return WhoServeResult{Outcome: WhoServeFallthrough, Summary: summary, Err: ctx.Err()}
		}
		if err != nil || !ok || cand == nil {
			// Never turn a transient load/hydrate/admit error into refusal.
			return WhoServeResult{Outcome: WhoServeFallthrough, Summary: summary}
		}
		verdict := adapter.CompareOne(cand)
		if ctx != nil && ctx.Err() != nil {
			return WhoServeResult{Outcome: WhoServeFallthrough, Summary: summary, Err: ctx.Err()}
		}
		switch verdict {
		case WhoCompareServe:
			return WhoServeResult{
				Outcome: WhoServeServe,
				Chosen:  cand,
				Summary: summary,
			}
		case WhoCompareNeedFullDecision:
			needFull = true
			allOutOfWindow = false
		case WhoCompareOutOfWindow:
			outOfWindowCount++
		case WhoCompareNoMatch:
			allOutOfWindow = false
			// Continue to next candidate in canonical order (Row 7).
		default:
			return WhoServeResult{Outcome: WhoServeFallthrough, Summary: summary}
		}
	}

	if !needFull && allOutOfWindow && outOfWindowCount == len(nres.CandidateNames) &&
		!refuseBlocked && len(nres.UndecidedNames) == 0 && len(refusalKeys) > 0 {
		if allRefusalKeys {
			return WhoServeResult{
				Outcome: WhoServeRefuse,
				Summary: summary,
			}
		}
		rn := idx.NarrowByWho(refusalKeys, extraMarked)
		if rn.Outcome == ShapeRefusalHasCandidates && len(rn.UndecidedNames) == 0 &&
			len(rn.CandidateNames) > 0 && len(rn.CandidateNames) <= len(nres.CandidateNames) &&
			allCandidateNamesPresent(rn.CandidateNames, nres.CandidateNames) {
			return WhoServeResult{
				Outcome: WhoServeRefuse,
				Summary: summary,
			}
		}
	}

	if needFull {
		if ctx != nil && ctx.Err() != nil {
			return WhoServeResult{Outcome: WhoServeFallthrough, Summary: summary, Err: ctx.Err()}
		}
		fullStream := func(visit func(*models.Mock) bool) (bool, error) {
			if ctx != nil && ctx.Err() != nil {
				return false, ctx.Err()
			}
			return adapter.StreamShape(ctx, visit)
		}
		out, chosen, derr := adapter.DecideFull(ctx, fullStream)
		if ctx != nil && ctx.Err() != nil {
			return WhoServeResult{Outcome: WhoServeFallthrough, Summary: summary, Err: ctx.Err()}
		}
		if derr != nil {
			return WhoServeResult{Outcome: WhoServeFallthrough, Summary: summary, Err: derr}
		}
		if out == WhoServeServe && chosen == nil {
			return WhoServeResult{Outcome: WhoServeFallthrough, Summary: summary}
		}
		return WhoServeResult{
			Outcome: out,
			Chosen:  chosen,
			Summary: summary,
		}
	}

	return WhoServeResult{Outcome: WhoServeFallthrough, Summary: summary}
}

func buildWhoServeCacheShape(shapeKey string, opts WhoServeOptions) string {
	var b strings.Builder
	ns := strings.TrimSpace(opts.CacheNamespace)
	b.WriteString("ns")
	b.WriteString(strconv.Itoa(len(ns)))
	b.WriteByte('=')
	b.WriteString(ns)
	b.WriteByte(0)
	b.WriteString(shapeKey)
	if opts.IgnoreMockNoise {
		b.WriteString("\x00imn=1")
	} else {
		b.WriteString("\x00imn=0")
	}
	return b.String()
}

type whoServePIIParseCache struct {
	initialized bool
	raw         string
	extraKind   string
	entries     []string
	truncated   bool
	kinds       []parsedPIIKindEntry
}

func (c *whoServePIIParseCache) get(piiRaw, extraKind string) ([]string, bool, []parsedPIIKindEntry) {
	if c != nil && c.initialized && c.raw == piiRaw && c.extraKind == extraKind {
		return c.entries, c.truncated, c.kinds
	}
	entries, _, truncated := parseJSONWHOPIIFields(piiRaw, extraKind)
	var kinds []parsedPIIKindEntry
	if !truncated && piiRaw != "" {
		kinds = parsePIIEntryKinds(piiRaw, extraKind)
	}
	if c != nil {
		c.initialized = true
		c.raw = piiRaw
		c.extraKind = extraKind
		c.entries = entries
		c.truncated = truncated
		c.kinds = kinds
	}
	return entries, truncated, kinds
}

type whoServePlaceMaskChecker interface {
	IsPlaceMasked(path, recordedVal string) bool
}

type whoServeFastLiteralMasker struct {
	lits [8]string
	n    int
}

func (fm *whoServeFastLiteralMasker) IsPlaceMasked(_, recordedVal string) bool {
	if fm == nil || fm.n == 0 || recordedVal == "" {
		return false
	}
	for i := 0; i < fm.n; i++ {
		lit := fm.lits[i]
		if recordedVal == lit {
			return true
		}
		if len(lit) < len(recordedVal) && containsBoundedLiteralSpan(recordedVal, lit) {
			return true
		}
	}
	return false
}

func containsBoundedLiteralSpan(val, lit string) bool {
	if lit == "" || len(lit) > len(val) {
		return false
	}
	off := 0
	for off+len(lit) <= len(val) {
		idx := strings.Index(val[off:], lit)
		if idx < 0 {
			return false
		}
		start := off + idx
		end := start + len(lit)
		leftOK := start == 0 || !isASCIIAlphaNum(val[start-1])
		rightOK := end == len(val) || !isASCIIAlphaNum(val[end])
		if leftOK && rightOK {
			return true
		}
		off = start + 1
	}
	return false
}

func isASCIIAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func isSimpleQuoteMetaByte(c byte) bool {
	switch c {
	case '\\', '.', '+', '*', '?', '(', ')', '|', '[', ']', '{', '}', '^', '$':
		return true
	default:
		return false
	}
}

func extractSimpleAnchoredLiteral(pat string) (string, bool) {
	if len(pat) < 3 || len(pat) > 256 || pat[0] != '^' || pat[len(pat)-1] != '$' {
		return "", false
	}
	bs := 0
	for i := len(pat) - 2; i >= 1 && pat[i] == '\\'; i-- {
		bs++
	}
	if bs%2 == 1 {
		return "", false
	}
	inner := pat[1 : len(pat)-1]
	hasEscape := false
	for i := 0; i < len(inner); i++ {
		c := inner[i]
		if c == '\\' {
			hasEscape = true
			break
		}
		if isSimpleQuoteMetaByte(c) {
			return "", false
		}
	}
	if !hasEscape {
		return inner, len(inner) > 0
	}
	var buf [256]byte
	n := 0
	for i := 0; i < len(inner); i++ {
		c := inner[i]
		if c == '\\' {
			if i+1 >= len(inner) {
				return "", false
			}
			next := inner[i+1]
			if !isSimpleQuoteMetaByte(next) {
				return "", false
			}
			buf[n] = next
			n++
			i++
			continue
		}
		if isSimpleQuoteMetaByte(c) {
			return "", false
		}
		buf[n] = c
		n++
	}
	if n == 0 {
		return "", false
	}
	return string(buf[:n]), true
}

func tryBuildFastLiteralMasker(m *models.Mock, piiStamp string, hasRedactionMeta bool, ignoreMockNoise bool) (*whoServeFastLiteralMasker, bool) {
	if ignoreMockNoise || hasRedactionMeta || len(m.Noise) == 0 || len(m.Noise) > 8 {
		return nil, false
	}
	if strings.EqualFold(piiStamp, mocknoise.PIIBlankedStamp) {
		return nil, false
	}
	if len(m.Spec.Metadata) == 0 {
		return nil, false
	}
	if strings.TrimSpace(m.Spec.Metadata[mocknoise.PIINoiseMetadataKey]) == "" {
		return nil, false
	}
	if strings.TrimSpace(m.Spec.Metadata["keployPIIUnmasked"]) != "" {
		return nil, false
	}
	var fm whoServeFastLiteralMasker
	for _, pat := range m.Noise {
		if strings.TrimSpace(pat) == "" {
			continue
		}
		lit, ok := extractSimpleAnchoredLiteral(pat)
		if !ok {
			return nil, false
		}
		fm.lits[fm.n] = lit
		fm.n++
	}
	if fm.n == 0 {
		return nil, false
	}
	return &fm, true
}

func extractWhoServeMockFacts(
	m *models.Mock,
	adapter WhoServeAdapter,
	opts WhoServeOptions,
) ShapeRefusalRecordingFacts {
	return extractWhoServeMockFactsCached(m, adapter, opts, nil)
}

func extractWhoServeMockFactsCached(
	m *models.Mock,
	adapter WhoServeAdapter,
	opts WhoServeOptions,
	piiCache *whoServePIIParseCache,
) ShapeRefusalRecordingFacts {
	if m == nil {
		return ShapeRefusalRecordingFacts{Undecided: true}
	}
	ext := adapter.ExtractMock(m)
	// Undecided ALWAYS poisons the shape; never allow Skip to hide Undecided.
	if ext.Undecided {
		return ShapeRefusalRecordingFacts{
			Name:        m.Name,
			Undecided:   true,
			BareReceipt: ext.BareReceipt,
			EarlierTest: ext.EarlierTest,
		}
	}
	if ext.Skip {
		return ShapeRefusalRecordingFacts{
			Name: m.Name,
			Skip: true,
		}
	}
	if len(ext.JSONBody) > defaultJSONWHOMaxBodyBytes {
		return ShapeRefusalRecordingFacts{
			Name:        m.Name,
			Undecided:   true,
			BareReceipt: ext.BareReceipt,
			EarlierTest: ext.EarlierTest,
		}
	}
	if len(m.Spec.Variables) > 0 {
		return ShapeRefusalRecordingFacts{
			Name:        m.Name,
			Undecided:   true,
			BareReceipt: ext.BareReceipt,
			EarlierTest: ext.EarlierTest,
		}
	}

	piiRaw := ""
	piiStamp := ""
	hasPIIMeta := false
	hasRedactionMeta := false
	if len(m.Spec.Metadata) > 0 {
		piiRaw = strings.TrimSpace(m.Spec.Metadata[mocknoise.PIIFieldsMetadataKey])
		piiStamp = strings.TrimSpace(m.Spec.Metadata[mocknoise.PIIMetadataKey])
		hasPIIMeta = piiStamp != "" && !strings.EqualFold(piiStamp, "none") && !strings.EqualFold(piiStamp, mocknoise.PIIBlankedStamp)
		hasRedactionMeta = strings.TrimSpace(m.Spec.Metadata[mocknoise.RedactionMetadataKey]) != ""
	}
	extraKind := strings.ToLower(strings.TrimSpace(string(m.Kind)))
	piiEntries, piiTruncated, parsedPIIKinds := piiCache.get(piiRaw, extraKind)
	if piiTruncated {
		return ShapeRefusalRecordingFacts{
			Name:        m.Name,
			Undecided:   true,
			BareReceipt: ext.BareReceipt,
			EarlierTest: ext.EarlierTest,
		}
	}

	var rpm whoServePlaceMaskChecker
	if len(m.Spec.Metadata) > 0 || len(m.Noise) > 0 {
		if fm, okFast := tryBuildFastLiteralMasker(m, piiStamp, hasRedactionMeta, opts.IgnoreMockNoise); okFast {
			rpm = fm
		} else {
			rpmMock := m
			if len(m.Spec.ReqBodyNoise) > 0 {
				mCopy := *m
				mCopy.Spec.ReqBodyNoise = nil
				rpmMock = &mCopy
			}
			fullRPM := mocknoise.NewRequestPlaceMatcherWithOptions(rpmMock, mocknoise.RequestPlaceMatcherOptions{
				IgnoreMockNoise: opts.IgnoreMockNoise,
			})
			// A clear recording whose ONLY PII metadata is an untruncated
			// keployPIIFields place list (no keployPII mask stamp, no redaction
			// stamp, no Mock.Noise) carries readable clear values marked as
			// personal-data places by the recorder.
			clearPIIFieldsOnly := !hasPIIMeta && !hasRedactionMeta && len(m.Noise) == 0 && len(piiEntries) > 0
			if fullRPM.IsWholeRequestUnclear() || (!fullRPM.AllowsPerPlaceIndexing() && !clearPIIFieldsOnly) {
				return ShapeRefusalRecordingFacts{
					Name:        m.Name,
					Undecided:   true,
					BareReceipt: ext.BareReceipt,
					EarlierTest: ext.EarlierTest,
				}
			}
			if fullRPM.HasRequestMask() && !clearPIIFieldsOnly {
				rpm = fullRPM
			}
		}
	}

	var recMarkedList []string
	if !opts.IgnoreMockNoise && len(m.Spec.ReqBodyNoise) > 0 {
		recMarkedList = make([]string, 0, len(m.Spec.ReqBodyNoise))
		for k := range m.Spec.ReqBodyNoise {
			nk := strings.TrimSpace(k)
			if nk == "" || isWholeBodyNoiseKey(nk) {
				// Unnamed or whole-body learned mark has no narrow place: fail closed.
				return ShapeRefusalRecordingFacts{
					Name:        m.Name,
					Undecided:   true,
					BareReceipt: ext.BareReceipt,
					EarlierTest: ext.EarlierTest,
				}
			}
			recMarkedList = append(recMarkedList, nk)
		}
	}

	facts := ShapeRefusalRecordingFacts{
		Name:        m.Name,
		BareReceipt: ext.BareReceipt,
		EarlierTest: ext.EarlierTest,
	}
	if len(recMarkedList) > 0 {
		facts.MarkedFields = append(facts.MarkedFields, recMarkedList...)
	}
	if len(piiEntries) > 0 {
		facts.RecorderPIIFields = append(facts.RecorderPIIFields, piiEntries...)
	}
	recordStandin := func(field string) {
		facts.MaskedStandinFields = append(facts.MaskedStandinFields, field)
		if matchesParsedPIIEntries(piiEntries, field) {
			facts.RecorderPIIFields = append(facts.RecorderPIIFields, field)
		}
		facts.MaskedStandinKinds = append(facts.MaskedStandinKinds, ShapeRefusalStandinKind{
			Field: field,
			Kind:  piiKindForPlace(parsedPIIKinds, field),
		})
	}

	// Form A: JSONBody + ExtraJSON walked strictly by shared ExtractJSONWHOPlaces.
	// Uncomparable recordings (redacted placeholders, >4096B WHO values, >64
	// overflow, corrupt JSON) fail closed via !Complete || len(MarkedFields)>0.
	// Every recorded place is classified once by classifyWhoServePlaceMark so
	// PII-masked stand-ins and secret/noise/learned marks are never mixed.
	extractOneJSON := func(body []byte, prefix string) bool {
		if len(body) == 0 {
			return true
		}
		if len(body) > defaultJSONWHOMaxBodyBytes {
			return false
		}
		jres := ExtractJSONWHOPlaces(body, JSONWHOExtractOptions{
			PathPrefix:                prefix,
			MockKind:                  m.Kind,
			PIIFieldsRaw:              piiRaw,
			TreatPIIMaskedWHOAsMarked: false,
		})
		if !jres.Complete || len(jres.MarkedFields) > 0 {
			return false
		}
		for _, k := range jres.Keys {
			switch classifyWhoServePlaceMark(k.Field, k.Value, k.Who, false, recMarkedList, rpm, hasPIIMeta, piiEntries) {
			case whoServePlaceLearnedNoise, whoServePlaceSecretMasked:
				facts.MarkedFields = append(facts.MarkedFields, k.Field)
			case whoServePlacePIIMasked:
				facts.Keys = append(facts.Keys, k)
				recordStandin(k.Field)
			case whoServePlaceClear:
				facts.Keys = append(facts.Keys, k)
			}
		}
		return true
	}
	if !extractOneJSON(ext.JSONBody, ext.JSONPrefix) {
		return ShapeRefusalRecordingFacts{
			Name:        m.Name,
			Undecided:   true,
			BareReceipt: ext.BareReceipt,
			EarlierTest: ext.EarlierTest,
		}
	}
	for _, ej := range ext.ExtraJSON {
		if !extractOneJSON(ej.Body, ej.Prefix) {
			return ShapeRefusalRecordingFacts{
				Name:        m.Name,
				Undecided:   true,
				BareReceipt: ext.BareReceipt,
				EarlierTest: ext.EarlierTest,
			}
		}
	}

	// Form B: Structured/wire fields run through the exact same masking,
	// redaction, PII-field, inner-body JSON, cap, UTF-8, and WHO-value rules
	// as Form A.
	if len(ext.Fields) > 0 {
		fKeys, fMarks, fStandins, ok := extractWhoServeStructuredFields(
			ext.Fields,
			rpm,
			piiEntries,
			hasPIIMeta,
			recMarkedList,
			extractOneJSON,
		)
		if !ok {
			return ShapeRefusalRecordingFacts{
				Name:        m.Name,
				Undecided:   true,
				BareReceipt: ext.BareReceipt,
				EarlierTest: ext.EarlierTest,
			}
		}
		facts.Keys = append(facts.Keys, fKeys...)
		facts.MarkedFields = append(facts.MarkedFields, fMarks...)
		for _, sf := range fStandins {
			recordStandin(sf)
		}
	}
	if len(facts.MaskedStandinFields) > 0 {
		facts.StandinMockKind = m.Kind
		facts.StandinPIIStamp = piiStamp
		facts.StandinPIIFields = piiRaw
		if !m.HasSpilledResponse() {
			facts.StandinSampleMock = m
		}
	}

	return facts
}

func isWholeBodyNoiseKey(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || s == "*" {
		return true
	}
	s = strings.TrimSuffix(s, ".*")
	s = strings.TrimRight(s, ".")
	switch s {
	case "", "*", "body", "request", "req", "request.body", "req.body":
		return true
	default:
		return false
	}
}

func normalizeWhoServeFieldPath(raw string) (string, bool) {
	if !utf8.ValidString(raw) || strings.ContainsRune(raw, '*') {
		return "", false
	}
	place := collapseConcreteArrayIndices(normalizeShapeRefusalField(raw))
	if place == "" || len(place) > defaultJSONWHOMaxPathBytes {
		return "", false
	}
	return place, true
}

func collapseConcreteArrayIndices(place string) string {
	if strings.IndexByte(place, '[') < 0 {
		return place
	}
	var b strings.Builder
	b.Grow(len(place))
	for i := 0; i < len(place); {
		if place[i] == '[' {
			j := i + 1
			for j < len(place) && place[j] >= '0' && place[j] <= '9' {
				j++
			}
			if j > i+1 && j < len(place) && place[j] == ']' {
				b.WriteString("[]")
				i = j + 1
				continue
			}
		}
		b.WriteByte(place[i])
		i++
	}
	return b.String()
}

func isWhoServeInnerBodyLeaf(place string) bool {
	leaf := jsonWHOLeafBeforeBrackets(place)
	return leaf == "messagebody" || leaf == "raw_body" || leaf == "payloaddata"
}

func extractWhoServeStructuredFields(
	fields []WhoServeField,
	rpm whoServePlaceMaskChecker,
	piiEntries []string,
	hasPIIMeta bool,
	explicitMarks []string,
	extractInnerJSON func(body []byte, prefix string) bool,
) ([]ShapeRefusalKey, []string, []string, bool) {
	if len(fields) > defaultJSONWHOMaxTotalKeys {
		return nil, nil, nil, false
	}
	var (
		keys          []ShapeRefusalKey
		marks         []string
		standins      []string
		markedSet     map[string]struct{}
		standinSet    map[string]struct{}
		placeValCount map[string]int
		seenKeyVals   map[[16]byte]struct{}
	)
	addMark := func(place string) {
		if markedSet == nil {
			markedSet = make(map[string]struct{}, 4)
		}
		if _, exists := markedSet[place]; exists {
			return
		}
		markedSet[place] = struct{}{}
		marks = append(marks, place)
	}
	addStandin := func(place string) {
		if standinSet == nil {
			standinSet = make(map[string]struct{}, 4)
		}
		if _, exists := standinSet[place]; exists {
			return
		}
		standinSet[place] = struct{}{}
		standins = append(standins, place)
	}

	for _, f := range fields {
		if !utf8.ValidString(f.Value) {
			return nil, nil, nil, false
		}
		place, okPath := normalizeWhoServeFieldPath(f.Field)
		if !okPath {
			return nil, nil, nil, false
		}
		piiMatched := matchesParsedPIIEntries(piiEntries, place)
		fieldPathIsWHO := f.Who ||
			isStructuredFieldPathWHO(place) ||
			piiMatched
		isInnerBody := isWhoServeInnerBodyLeaf(place)
		// Check explicit learned/field noise BEFORE inner-body JSON unwrapping
		// so a marked messagebody/raw_body/payloaddata never indexes masked
		// inner WHO keys.
		if classifyWhoServePlaceMark(place, "", false, f.Masked, explicitMarks, nil, false, nil) == whoServePlaceLearnedNoise {
			if isInnerBody {
				return nil, nil, nil, false
			}
			if len(f.Value) > defaultJSONWHOMaxPlaceBytes {
				trimmedRest := skipLeadingASCIIWhitespace(f.Value)
				if len(trimmedRest) > 0 && (trimmedRest[0] == '{' || trimmedRest[0] == '[') {
					return nil, nil, nil, false
				}
				if isShapeRefusalRedactedPlaceholder(f.Value) {
					return nil, nil, nil, false
				}
			}
			addMark(place)
			continue
		}
		if isInnerBody {
			if len(f.Value) > defaultJSONWHOMaxBodyBytes {
				return nil, nil, nil, false
			}
			trimmed := strings.TrimSpace(f.Value)
			if trimmed == "" {
				continue
			}
			if len(trimmed) >= 2 && (trimmed[0] == '{' || trimmed[0] == '[') {
				if extractInnerJSON == nil || !extractInnerJSON([]byte(trimmed), place) {
					return nil, nil, nil, false
				}
				continue
			}
			return nil, nil, nil, false
		}
		if len(f.Value) > defaultJSONWHOMaxPlaceBytes {
			trimmedRest := skipLeadingASCIIWhitespace(f.Value)
			if len(trimmedRest) > 0 && (trimmedRest[0] == '{' || trimmedRest[0] == '[') {
				return nil, nil, nil, false
			}
			head := trimmedRest[:min(len(trimmedRest), 64)]
			whoOver := fieldPathIsWHO || mocknoise.IsWHOValuePrefix(head)
			if whoOver ||
				(rpm != nil && rpm.IsPlaceMasked(place, f.Value)) ||
				isShapeRefusalRedactedPlaceholder(f.Value) {
				return nil, nil, nil, false
			}
			continue
		}
		val := strings.TrimSpace(f.Value)
		// Match Form A (JSON boolean isBool && !piiMatched -> who = false) so
		// boolean flags on WHO-named fields never falsely refuse.
		if !f.Who && !piiMatched && (val == "true" || val == "false") {
			continue
		}
		who := fieldPathIsWHO || mocknoise.IsWHOValuePrefix(val)

		if val == "" {
			if rpm != nil && rpm.IsPlaceMasked(place, "") {
				if fieldPathIsWHO {
					addMark(place)
				} else {
					addMark(place)
				}
			}
			continue
		}
		if isShapeRefusalRedactedPlaceholder(val) {
			if who {
				return nil, nil, nil, false
			}
			if rpm != nil && rpm.IsPlaceMasked(place, val) {
				addMark(place)
				continue
			}
			return nil, nil, nil, false
		}
		isStandin := false
		switch classifyWhoServePlaceMark(place, val, who, false, explicitMarks, rpm, hasPIIMeta, piiEntries) {
		case whoServePlaceLearnedNoise, whoServePlaceSecretMasked:
			addMark(place)
			continue
		case whoServePlacePIIMasked:
			isStandin = true
		case whoServePlaceClear:
		}
		if !who {
			continue
		}
		if seenKeyVals == nil {
			seenKeyVals = make(map[[16]byte]struct{}, 8)
			placeValCount = make(map[string]int, 4)
		}
		kh := hashShapeRefusalKey(place, val)
		if _, dup := seenKeyVals[kh]; dup {
			if isStandin {
				addStandin(place)
			}
			continue
		}
		// Match ExtractJSONWHOPlaces per-place cap (64): overflow on a
		// recorded WHO place means not every recorded WHO value could be read.
		if placeValCount[place] >= defaultJSONWHOMaxValuesPerPlace {
			return nil, nil, nil, false
		}
		seenKeyVals[kh] = struct{}{}
		placeValCount[place]++
		if isStandin {
			addStandin(place)
		}
		keys = append(keys, ShapeRefusalKey{
			Field: place,
			Value: val,
			Who:   true,
		})
	}
	return keys, marks, standins, true
}

func extractWhoServeLiveKeys(
	ctx context.Context,
	live WhoServeExtract,
	idx *ShapeRefusalIndex,
	df *mocknoise.DeliveredFakes,
	inboundKS *dynamicval.KnownSet,
	callerInboundField func(fieldName, val string) bool,
	callerLookupNil bool,
	loadByName func(context.Context, string) (*models.Mock, bool, error),
	opts WhoServeOptions,
) ([]ShapeRefusalKey, []ShapeRefusalKey, bool, map[string]struct{}, bool) {
	var (
		keys      []ShapeRefusalKey
		markedSet map[string]struct{}
	)
	addMark := func(place string) {
		p := strings.TrimSpace(place)
		if p == "" {
			return
		}
		if markedSet == nil {
			markedSet = make(map[string]struct{}, 4)
		}
		markedSet[p] = struct{}{}
	}

	// UserNoise paths apply identically to Form A and Form B. Empty or
	// whole-body UserNoise keys fail open immediately so Half 1 never refuses
	// a call carrying an unnamed/blanket noise rule.
	var userNoiseSet map[string]struct{}
	var userNoiseList []string
	if len(opts.UserNoise) > 0 {
		userNoiseSet = make(map[string]struct{}, len(opts.UserNoise))
		userNoiseList = make([]string, 0, len(opts.UserNoise))
		for k := range opts.UserNoise {
			nk := strings.TrimSpace(k)
			if nk == "" || isWholeBodyNoiseKey(nk) {
				return nil, nil, false, nil, false
			}
			addMark(nk)
			userNoiseSet[nk] = struct{}{}
			userNoiseList = append(userNoiseList, nk)
		}
	}

	// Form A: JSONBody + ExtraJSON walked strictly by shared ExtractJSONWHOPlaces.
	// Only genuine WHO places (standard WHO field names or value-shaped WHO
	// tokens) are extracted so heterogeneous non-WHO fields (e.g. a free-text
	// "note" field holding an email in one recording and plain text in another)
	// never falsely refuse exact recorded calls.
	livePIIFieldsRaw := idx.RecorderPIIFieldsRaw()
	extractLiveJSON := func(body []byte, prefix string) bool {
		if len(body) == 0 {
			return true
		}
		if len(body) > defaultJSONWHOMaxBodyBytes {
			return false
		}
		jres := ExtractJSONWHOPlaces(body, JSONWHOExtractOptions{
			PathPrefix:   prefix,
			MarkedFields: userNoiseSet,
			PIIFieldsRaw: livePIIFieldsRaw,
		})
		if !jres.Complete {
			return false
		}
		for _, m := range jres.MarkedFields {
			addMark(m)
		}
		for _, k := range jres.Keys {
			if !k.Who {
				continue
			}
			keys = append(keys, ShapeRefusalKey{
				Field: k.Field,
				Value: k.Value,
				Who:   true,
			})
		}
		return true
	}
	if !extractLiveJSON(live.JSONBody, live.JSONPrefix) {
		return nil, nil, false, nil, false
	}
	for _, ej := range live.ExtraJSON {
		if !extractLiveJSON(ej.Body, ej.Prefix) {
			return nil, nil, false, nil, false
		}
	}

	// Form B: Structured/wire fields run through the exact same UserNoise,
	// inner-body JSON, UTF-8, cap, redaction, and WHO rules as Form A.
	if len(live.Fields) > 0 {
		if len(live.Fields) > defaultJSONWHOMaxTotalKeys {
			return nil, nil, false, nil, false
		}
		var (
			livePlaceCount    map[string]int
			liveSeenKeyVals   map[[16]byte]struct{}
			livePlaceOverflow map[string]struct{}
		)
		for _, f := range live.Fields {
			if !utf8.ValidString(f.Value) {
				return nil, nil, false, nil, false
			}
			place, okPath := normalizeWhoServeFieldPath(f.Field)
			if !okPath {
				return nil, nil, false, nil, false
			}
			// Check explicit masking BEFORE inner-body JSON unwrapping so a
			// masked live messagebody/raw_body/payloaddata never triggers
			// refusal on its masked inner WHO values.
			if f.Masked || matchesExplicitMarks(userNoiseList, place) {
				addMark(place)
				continue
			}
			if isWhoServeInnerBodyLeaf(place) {
				if len(f.Value) > defaultJSONWHOMaxBodyBytes {
					return nil, nil, false, nil, false
				}
				trimmed := strings.TrimSpace(f.Value)
				if trimmed == "" {
					continue
				}
				if len(trimmed) >= 2 && (trimmed[0] == '{' || trimmed[0] == '[') {
					if !extractLiveJSON([]byte(trimmed), place) {
						return nil, nil, false, nil, false
					}
					continue
				}
				return nil, nil, false, nil, false
			}
			piiMarked := idx.HasRecorderPIIField(place)
			if len(f.Value) > defaultJSONWHOMaxPlaceBytes {
				trimmedRest := skipLeadingASCIIWhitespace(f.Value)
				if len(trimmedRest) > 0 && (trimmedRest[0] == '{' || trimmedRest[0] == '[') {
					return nil, nil, false, nil, false
				}
				head := trimmedRest[:min(len(trimmedRest), 64)]
				whoOver := f.Who ||
					piiMarked ||
					isStructuredFieldPathWHO(place) ||
					mocknoise.IsWHOValuePrefix(head)
				if whoOver || isShapeRefusalRedactedPlaceholder(f.Value) {
					return nil, nil, false, nil, false
				}
				continue
			}
			val := strings.TrimSpace(f.Value)
			if val == "" {
				continue
			}
			// Match Form A (JSON boolean isBool && !piiMatched -> who = false) on WHO-named fields.
			if !f.Who && !piiMarked && (val == "true" || val == "false") {
				continue
			}
			who := f.Who ||
				piiMarked ||
				isStructuredFieldPathWHO(place) ||
				mocknoise.IsWHOValuePrefix(val)
			if isShapeRefusalRedactedPlaceholder(val) {
				if who {
					addMark(place)
					continue
				}
				return nil, nil, false, nil, false
			}
			if !who {
				continue
			}
			if livePlaceOverflow != nil {
				if _, ov := livePlaceOverflow[place]; ov {
					continue
				}
			}
			if liveSeenKeyVals == nil {
				liveSeenKeyVals = make(map[[16]byte]struct{}, 8)
				livePlaceCount = make(map[string]int, 4)
			}
			kh := hashShapeRefusalKey(place, val)
			if _, dup := liveSeenKeyVals[kh]; dup {
				continue
			}
			if livePlaceCount[place] >= defaultJSONWHOMaxValuesPerPlace {
				if livePlaceOverflow == nil {
					livePlaceOverflow = make(map[string]struct{}, 2)
				}
				livePlaceOverflow[place] = struct{}{}
				addMark(place)
				continue
			}
			liveSeenKeyVals[kh] = struct{}{}
			livePlaceCount[place]++
			keys = append(keys, ShapeRefusalKey{
				Field: place,
				Value: val,
				Who:   true,
			})
		}
		if len(livePlaceOverflow) > 0 && len(keys) > 0 {
			filtered := keys[:0]
			for _, k := range keys {
				if _, ov := livePlaceOverflow[k.Field]; ov {
					continue
				}
				filtered = append(filtered, k)
			}
			keys = filtered
		}
	}

	// Decide unrecorded live WHO keys with zero field-name lists, zero
	// value-shape guessing, and zero letter-case rules:
	//   - Templatized inbound pairs and DeliveredPIIMaskedFakes are exempt.
	//   - Optional RemaskValue runs BEFORE the unrecorded refusal gate so a
	//     PII-masked stand-in place compares through its deterministic stand-in
	//     value (serving recorded masked customers in 1 load and refusing
	//     unrecorded ones in 0 loads). Without an active RemaskValue, an
	//     unmatched live value on a MaskedStandinField gives no opinion while
	//     clear siblings stay active.
	//   - Inside an open test (!MockReplay && hasOpenTest): origin decides via
	//     FromOutside + same-field HasInboundFieldValue (never cross-field
	//     HasAnyInboundFieldValue).
	//   - Between tests (!MockReplay && !hasOpenTest): the recorder's own
	//     keployPIIFields mark decides (idx.HasRecorderPIIField); unmarked
	//     places give no opinion ("the way before").
	//   - Omitted keys drop ONLY that key from outKeys (never poisoning
	//     markedSet for duplicate keys or sibling fields).
	hasOpenTest := inboundKS != nil || callerInboundField != nil
	canRefuseUnrecorded := func(field, origVal string) bool {
		if opts.Origin.MockReplay {
			return true
		}
		if hasOpenTest {
			return liveValueCameInWithTest(inboundKS, callerInboundField, field, origVal)
		}
		return idx.HasRecorderPIIField(field)
	}

	outKeys := keys[:0]
	var refusalKeys []ShapeRefusalKey
	allRefusalKeys := true
	appendKey := func(k ShapeRefusalKey, eligible bool) {
		outKeys = append(outKeys, k)
		if !eligible {
			if allRefusalKeys {
				allRefusalKeys = false
				if len(outKeys) > 1 {
					refusalKeys = make([]ShapeRefusalKey, len(outKeys)-1)
					copy(refusalKeys, outKeys[:len(outKeys)-1])
				}
			}
			return
		}
		if !allRefusalKeys {
			refusalKeys = append(refusalKeys, k)
		}
	}

	for i := range keys {
		lk := keys[i]
		if isLiveValueInboundPairExempt(opts.Origin, callerLookupNil, lk.Value) {
			continue
		}
		origVal := lk.Value
		hasOrig := idx.HasRecordedKey(lk.Field, origVal)
		isMaskedStandin := idx.HasMaskedStandinField(lk.Field)
		if df != nil && (df.ContainsLiveFake(origVal) || df.IsDerivedFromLiveFake(origVal)) {
			// Echoed live fakes never refuse, yet a literal match against a
			// recorded masked stand-in still takes part in finding (1 load).
			if isMaskedStandin && hasOrig {
				appendKey(lk, false)
			}
			continue
		}
		remaskResolved := false
		var remasked string
		var remaskActive bool
		if opts.RemaskValue != nil && lk.Who {
			remasked, remaskActive = opts.RemaskValue(lk.Field, origVal)
		} else if isMaskedStandin && lk.Who {
			remasked, remaskActive = idx.RemaskStandinValue(ctx, lk.Field, origVal, loadByName)
		}
		if remaskActive {
			if remasked == "" {
				// Active non-deterministic remasker: never refuses, yet a
				// literal stand-in match still takes part in finding (1 load).
				if isMaskedStandin && hasOrig {
					appendKey(lk, false)
				}
				continue
			}
			remaskResolved = true
			if remasked != origVal {
				if isLiveValueInboundPairExempt(opts.Origin, callerLookupNil, remasked) ||
					(df != nil && (df.ContainsLiveFake(remasked) || df.IsDerivedFromLiveFake(remasked))) {
					if isMaskedStandin && hasOrig {
						appendKey(lk, false)
					}
					continue
				}
				hasRem := idx.HasRecordedKey(lk.Field, remasked)
				if hasOrig && hasRem {
					// Both clear and remasked recordings exist: omit this value.
					continue
				}
				if !hasOrig && hasRem {
					lk.Value = remasked
					appendKey(lk, canRefuseUnrecorded(lk.Field, origVal))
					continue
				}
				if !hasOrig && !hasRem {
					if !canRefuseUnrecorded(lk.Field, origVal) {
						continue
					}
					lk.Value = remasked
					appendKey(lk, true)
					continue
				}
				// hasOrig && !hasRem: live value literally equals a recorded
				// value (e.g. stand-in passed through). Always takes part in
				// finding; only unmasked places refuse without remask match.
				appendKey(lk, !isMaskedStandin && canRefuseUnrecorded(lk.Field, origVal))
				continue
			}
		}
		if !hasOrig {
			if isMaskedStandin && !remaskResolved {
				// Recorded place holds a masked stand-in and no active
				// deterministic remasker translated the live value: omit
				// this masked place while keeping clear siblings active.
				continue
			}
			if !canRefuseUnrecorded(lk.Field, origVal) {
				continue
			}
			appendKey(lk, true)
			continue
		}
		// hasOrig == true: a masked place always takes part in finding when
		// literally equal to a recorded stand-in (1 load); only refusing
		// requires certainty (active remasker or unmasked place).
		appendKey(lk, (!isMaskedStandin || remaskResolved) && canRefuseUnrecorded(lk.Field, origVal))
	}

	if allRefusalKeys {
		refusalKeys = outKeys
	}
	return outKeys, refusalKeys, allRefusalKeys, markedSet, true
}

// isLiveValueInboundPairExempt reports whether liveVal is an allowed
// templatized inbound substitution pair (rec -> live) so Half 1 never refuses
// it. Plain (non-templatized) inbound request values are NOT exempt; they
// decide Half 1 refusal via liveValueCameInWithTest.
func isLiveValueInboundPairExempt(origin dynamicval.Options, callerLookupNil bool, liveVal string) bool {
	if liveVal == "" || origin.MockReplay {
		return false
	}
	if origin.LookupInboundRecHashes != nil && len(origin.LookupInboundRecHashes(liveVal)) > 0 {
		return true
	}
	// When a caller provides IsInboundPair without its own LookupInboundRecHashes,
	// pair membership cannot be checked in O(1) without scanning recorded values;
	// fail open even if db.InboundOrigin() also populated LookupInboundRecHashes.
	if origin.IsInboundPair != nil && callerLookupNil {
		return true
	}
	return false
}

// liveValueCameInWithTest reports whether val came IN with the open test's own
// inbound request using ONLY FromOutside (>=6-byte tokens) and same-field
// HasInboundFieldValue (never cross-field HasAnyInboundFieldValue, no
// field-name lists, no value-shape guessing, and no letter-case rules). Short
// pure-digit values (<4 chars) never decide by origin.
func liveValueCameInWithTest(
	inboundKS *dynamicval.KnownSet,
	callerInboundField func(fieldName, val string) bool,
	field, val string,
) bool {
	v := strings.TrimSpace(val)
	if v == "" || isShortPureDigits(v) {
		return false
	}
	leaf := jsonWHOLeafBeforeBrackets(field)
	if inboundKS != nil {
		if inboundKS.FromOutside(v) {
			return true
		}
		if inboundKS.HasInboundFieldValue(field, v) {
			return true
		}
		if leaf != "" && leaf != field && inboundKS.HasInboundFieldValue(leaf, v) {
			return true
		}
	}
	if callerInboundField != nil {
		if callerInboundField(field, v) {
			return true
		}
		if leaf != "" && leaf != field && callerInboundField(leaf, v) {
			return true
		}
	}
	return false
}

func isShortPureDigits(s string) bool {
	if len(s) == 0 || len(s) >= 4 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isStructuredFieldPathWHO(place string) bool {
	leaf := jsonWHOLeafBeforeBrackets(place)
	if leaf == "" {
		return false
	}
	if mocknoise.IsWHOField(leaf) {
		return true
	}
	// Match parent.leaf WHO children (e.g. user.id, customer.name) without
	// falsely promoting unrelated children such as user.status or user.created_at.
	if !isJSONWHOChildLeaf(leaf) {
		return false
	}
	dot := strings.LastIndexByte(place, '.')
	if dot <= 0 {
		return false
	}
	parent := jsonWHOLeafBeforeBrackets(place[:dot])
	return parent != "" && mocknoise.IsWHOField(parent)
}

func matchesParsedPIIEntries(entries []string, place string) bool {
	if len(entries) == 0 || place == "" {
		return false
	}
	stripped := stripLeadingRootArray(place)
	for _, e := range entries {
		if e == "" {
			continue
		}
		if mocknoise.MaybeSamePlace(e, place) {
			return true
		}
		if stripped != place && mocknoise.MaybeSamePlace(e, stripped) {
			return true
		}
	}
	return false
}

func matchesExplicitMarks(marks []string, place string) bool {
	if len(marks) == 0 || place == "" {
		return false
	}
	stripped := stripLeadingRootArray(place)
	for _, m := range marks {
		if mocknoise.MaybeSamePlace(m, place) {
			return true
		}
		if stripped != place && mocknoise.MaybeSamePlace(m, stripped) {
			return true
		}
	}
	return false
}

// whoServePlaceMark is the single mark classification for one recorded place.
type whoServePlaceMark uint8

const (
	whoServePlaceClear whoServePlaceMark = iota
	whoServePlacePIIMasked
	whoServePlaceSecretMasked
	whoServePlaceLearnedNoise
)

// classifyWhoServePlaceMark is the single function that classifies the mark
// kind of ONE recorded place across both Form A (JSON) and Form B (Fields).
// Every indexing, finding, refusal, and stand-in decision asks only this
// function so personal-data masks and secret/noise/learned marks are never
// mixed:
//   - whoServePlaceLearnedNoise: explicit Spec.ReqBodyNoise or Form B Masked.
//   - whoServePlacePIIMasked: rpm-masked WHO place on a PII-stamped recording
//     whose place is explicitly marked on the request side in keployPIIFields
//     (response-only entries, empty lists, and non-stamp "none" are not marks).
//   - whoServePlaceSecretMasked: rpm-masked non-PII Mock.Noise / secret place
//     (including a Mock.Noise-masked sibling WHO field not listed in request
//     keployPIIFields, or any Mock.Noise place without a request PII mark).
//   - whoServePlaceClear: unmasked clear value.
func classifyWhoServePlaceMark(
	field, val string,
	who bool,
	explicitMasked bool,
	recMarkedList []string,
	rpm whoServePlaceMaskChecker,
	hasPIIMeta bool,
	piiEntries []string,
) whoServePlaceMark {
	if explicitMasked || (len(recMarkedList) > 0 && matchesExplicitMarks(recMarkedList, field)) {
		return whoServePlaceLearnedNoise
	}
	if rpm != nil && rpm.IsPlaceMasked(field, val) {
		if who && hasPIIMeta && matchesParsedPIIEntries(piiEntries, field) {
			return whoServePlacePIIMasked
		}
		return whoServePlaceSecretMasked
	}
	return whoServePlaceClear
}

func allCandidateNamesPresent(need, have []string) bool {
	if len(have) <= 8 {
		for _, rname := range need {
			found := false
			for _, cname := range have {
				if cname == rname {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
		return true
	}
	set := make(map[string]struct{}, len(have))
	for _, cname := range have {
		set[cname] = struct{}{}
	}
	for _, rname := range need {
		if _, ok := set[rname]; !ok {
			return false
		}
	}
	return true
}

type parsedPIIKindEntry struct {
	kind    string
	entries []string
}

// parsePIIEntryKinds parses raw keployPIIFields ONCE per recording into
// (kind, normalized entries) pairs so per-field kind lookup does zero repeated
// string splitting or re-parsing.
func parsePIIEntryKinds(raw, extraKind string) []parsedPIIKindEntry {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	var out []parsedPIIKindEntry
	for _, part := range strings.Split(trimmed, ",") {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		lhs, rhs, hasColon := strings.Cut(entry, ":")
		if !hasColon {
			continue
		}
		lhsTrim := strings.TrimSpace(lhs)
		rhsTrim := strings.TrimSpace(rhs)
		if lhsTrim == "" || rhsTrim == "" {
			continue
		}
		kind := strings.ToLower(lhsTrim)
		if strings.ContainsAny(lhsTrim, ".[]") && !strings.ContainsAny(rhsTrim, ".[]") {
			kind = strings.ToLower(rhsTrim)
		}
		entries, _, bad := parseJSONWHOPIIFields(entry, extraKind)
		if !bad && len(entries) > 0 {
			out = append(out, parsedPIIKindEntry{kind: kind, entries: entries})
		}
	}
	return out
}

func piiKindForPlace(parsed []parsedPIIKindEntry, place string) string {
	if len(parsed) == 0 || place == "" {
		return ""
	}
	for _, pe := range parsed {
		if matchesParsedPIIEntries(pe.entries, place) {
			return pe.kind
		}
	}
	return ""
}
