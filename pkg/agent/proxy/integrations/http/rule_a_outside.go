package http

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/xml"
	"errors"
	"io"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// httpXMLBodiesWhitespaceEqual reports whether two XML payloads have identical
// token sequences after ignoring inter-tag whitespace so formatted SOAP/XML
// bodies are never mistaken for changed values on a bare-receipt write.
func httpXMLBodiesWhitespaceEqual(a, b string) bool {
	if !strings.HasPrefix(a, "<") || !strings.HasPrefix(b, "<") {
		return false
	}
	nextTok := func(dec *xml.Decoder) (xml.Token, bool, error) {
		for {
			tok, err := dec.Token()
			if errors.Is(err, io.EOF) {
				return nil, false, nil
			}
			if err != nil {
				return nil, false, err
			}
			switch t := tok.(type) {
			case xml.CharData:
				if trimmed := bytes.TrimSpace(t); len(trimmed) > 0 {
					cp := make([]byte, len(trimmed))
					copy(cp, trimmed)
					return xml.CharData(cp), true, nil
				}
			case xml.Comment:
				continue
			case xml.StartElement:
				return t.Copy(), true, nil
			case xml.EndElement:
				return t, true, nil
			case xml.ProcInst:
				return t.Copy(), true, nil
			case xml.Directive:
				return t.Copy(), true, nil
			}
		}
	}
	da := xml.NewDecoder(strings.NewReader(a))
	db := xml.NewDecoder(strings.NewReader(b))
	sawAny := false
	for {
		ta, oka, erra := nextTok(da)
		tb, okb, errb := nextTok(db)
		if erra != nil || errb != nil || oka != okb {
			return false
		}
		if !oka {
			return sawAny
		}
		sawAny = true
		switch x := ta.(type) {
		case xml.StartElement:
			y, ok := tb.(xml.StartElement)
			if !ok || x.Name != y.Name || len(x.Attr) != len(y.Attr) {
				return false
			}
			for i := range x.Attr {
				if x.Attr[i] != y.Attr[i] {
					return false
				}
			}
		case xml.EndElement:
			y, ok := tb.(xml.EndElement)
			if !ok || x.Name != y.Name {
				return false
			}
		case xml.CharData:
			y, ok := tb.(xml.CharData)
			if !ok || !bytes.Equal(x, y) {
				return false
			}
		case xml.ProcInst:
			y, ok := tb.(xml.ProcInst)
			if !ok || x.Target != y.Target || !bytes.Equal(x.Inst, y.Inst) {
				return false
			}
		case xml.Directive:
			y, ok := tb.(xml.Directive)
			if !ok || !bytes.Equal(x, y) {
				return false
			}
		default:
			return false
		}
	}
}

// httpWriteAdmitFieldName attaches the HTTP route path to a diff field name
// (stripping the generic body./query. wrapper) so the shared dynamicval admit
// list sees both the endpoint/table context and the column name.
func httpWriteAdmitFieldName(input *req, diffPath string) string {
	field := strings.TrimSpace(diffPath)
	for _, pfx := range []string{"body.", "query.", "header."} {
		if strings.HasPrefix(field, pfx) {
			field = strings.TrimPrefix(field, pfx)
			break
		}
	}
	if input != nil && input.url != nil {
		route := strings.Trim(strings.TrimSpace(input.url.Path), "/")
		if route != "" && field != "" {
			return route + "." + field
		}
	}
	return field
}

// httpWriteDiffDisallowed enforces the frozen shared bare-receipt write admit
// list (dynamicval.AdmitBareReceiptWriteDiffWithOptions) on HTTP/1.1 writes:
//  1. Bare or equal-answer receipts (isHTTPDataFreeWrite || shapeDataFree):
//     refuse every differing value (including non-JSON whole bodies and
//     added/removed/empty JSON keys) unless admitted by the shared admit list
//     or by the named HTTP protocol exception (sequence counters and
//     non-entity ephemeral request/trace IDs).
//  2. Data-carrying writes with a moved clock date: refuse if any other
//     non-counter, non-ephemeral field differs and is not admitted by the
//     shared admit list (e.g. UUID + moved date + changed amount/mail/weekday).
//
// httpIsLockRenewalWrite reports whether input appears to be a distributed
// lock/lease renewal write so never-recorded lock names stay refused even at
// app start. Only explicit ShedLock/Quartz paths count by path name alone;
// generic /lock or /lease paths require a lock-owner or lock-time field so
// ordinary business data such as PUT /leases/42 is never mistaken for a lock.
func httpIsLockRenewalWrite(input *req, m *models.Mock) bool {
	if input == nil || isReadOnlyHTTPInput(input) || !isHTTPDataFreeWrite(input, m) {
		return false
	}
	return httpInputIsLockRenewal(input)
}

func httpWriteDiffDisallowed(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	m *models.Mock,
	diffs []strictField,
	shapeDataFree bool,
) bool {
	if len(diffs) == 0 || m == nil || isReadOnlyHTTPInput(input) {
		return false
	}
	if !hasOutsideGuardPhaseInfo(mockDb) {
		return false
	}
	if isHTTPBeforeFirstTest(mockDb) && !httpIsLockRenewalWrite(input, m) {
		return false
	}
	if !isHTTPBeforeFirstTest(mockDb) && !isOutsideCallInGap(mockDb) && !integrations.IsOutsideEveryTestRecording(mockDb, m) && !httpIsLockRenewalWrite(input, m) {
		return false
	}
	return httpWriteDiffDisallowedCore(ctx, mockDb, input, m, diffs, shapeDataFree)
}

// httpWriteDiffDisallowedForOutsideBare unconditionally checks every diff on an
// outside-every-test bare-receipt write through AdmitBareReceiptWriteDiffWithOptions
// (never skipping on BeforeFirstTest or missing phase info).
func httpWriteDiffDisallowedForOutsideBare(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	m *models.Mock,
	diffs []strictField,
) bool {
	if len(diffs) == 0 || m == nil || isReadOnlyHTTPInput(input) {
		return false
	}
	if !integrations.IsOutsideEveryTestRecording(mockDb, m) {
		return true
	}
	return httpWriteDiffDisallowedCore(ctx, mockDb, input, m, diffs, false)
}

func httpWriteDiffDisallowedCore(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	m *models.Mock,
	diffs []strictField,
	shapeDataFree bool,
) bool {
	recAt := recordedTimestampOf(m)
	opts := integrations.DynamicValOptions(mockDb, recAt)
	if opts.Now.IsZero() {
		opts.Now = integrations.AppClockNow(mockDb, time.Now())
	}
	if opts.AppZone == nil {
		opts.AppZone = httpAppZoneOf(ctx)
	}
	bareReceipt := isHTTPDataFreeWrite(input, m) || shapeDataFree
	hasMovedClock := false
	hasUnadmittedOther := false
	for _, f := range diffs {
		single := []strictField{f}
		// Named HTTP protocol exception (3.13.23): sequence counters,
		// JSON-RPC root correlation id, and non-entity ephemeral fields stay
		// admitted.
		if isOutsideCounterFieldAllowedByRule5(ctx, mockDb, nil, input, m, f) || allDiffsAreNonEntityEphemeralAllowedByRule5(ctx, mockDb, nil, input, m, single) ||
			(strings.EqualFold(f.diff.Path, "body.id") && bytes.Contains(input.body, []byte(`"jsonrpc"`))) {
			continue
		}
		if strong, _ := isAPIKeyQueryParamName(f.diff.Path); strong &&
			looksLikeAPIKeyCredentialValue(unquoteStrictDiffVal(f.diff.Expected)) &&
			looksLikeAPIKeyCredentialValue(unquoteStrictDiffVal(f.diff.Actual)) {
			continue
		}
		fieldName := httpWriteAdmitFieldName(input, f.diff.Path)
		fieldOpts := opts
		fieldOpts.FieldName = fieldName
		if f.diff.Path == "path" {
			rSegs := strings.Split(strings.Trim(strings.TrimSpace(unquoteStrictDiffVal(f.diff.Expected)), "/"), "/")
			lSegs := strings.Split(strings.Trim(strings.TrimSpace(unquoteStrictDiffVal(f.diff.Actual)), "/"), "/")
			if len(rSegs) != len(lSegs) {
				if bareReceipt {
					return true
				}
				hasUnadmittedOther = true
				continue
			}
			for i := range rSegs {
				rSeg := strings.TrimSpace(rSegs[i])
				lSeg := strings.TrimSpace(lSegs[i])
				if rSeg == lSeg {
					continue
				}
				if rSeg == "" || lSeg == "" {
					if bareReceipt {
						return true
					}
					hasUnadmittedOther = true
					continue
				}
				if !bareReceipt && len(rSeg) >= 6 && len(lSeg) >= 6 && !fieldOpts.RecordedAt.IsZero() &&
					(dynamicval.MatchTimestamp(rSeg, lSeg, fieldOpts) || isClockDateOrTimePair(rSeg, fieldOpts.RecordedAt, lSeg, fieldOpts.Now)) {
					hasMovedClock = true
					continue
				}
				if dynamicval.AdmitBareReceiptWriteDiffWithOptions(fieldName, rSeg, lSeg, fieldOpts) ||
					isEmbeddedDatedTextSameNonDatePair(rSeg, recAt, lSeg, opts.Now) ||
					(!isClockDateOrTimeToken(rSeg) && !isClockDateOrTimeToken(lSeg) && isDatedTextAllowedPair(rSeg, recAt, lSeg, opts.Now)) {
					continue
				}
				if bareReceipt {
					return true
				}
				hasUnadmittedOther = true
			}
			continue
		}
		if f.diff.Path == "body" {
			recRaw := strings.TrimSpace(string(recordedBody(m.Spec.HTTPReq)))
			liveRaw := strings.TrimSpace(string(input.body))
			if recRaw == liveRaw || httpXMLBodiesWhitespaceEqual(recRaw, liveRaw) {
				continue
			}
			if recRaw != "" && liveRaw != "" {
				if !bareReceipt && len(recRaw) >= 6 && len(liveRaw) >= 6 && !fieldOpts.RecordedAt.IsZero() &&
					(dynamicval.MatchTimestamp(recRaw, liveRaw, fieldOpts) || isClockDateOrTimePair(recRaw, fieldOpts.RecordedAt, liveRaw, fieldOpts.Now)) {
					hasMovedClock = true
					continue
				}
				if dynamicval.AdmitBareReceiptWriteDiffWithOptions(fieldName, recRaw, liveRaw, fieldOpts) {
					continue
				}
			}
			if bareReceipt {
				return true
			}
			hasUnadmittedOther = true
			continue
		}
		rec := strings.TrimSpace(unquoteStrictDiffVal(f.diff.Expected))
		live := strings.TrimSpace(unquoteStrictDiffVal(f.diff.Actual))
		if strings.Contains(f.diff.Path, "[]") && rec == "" && live == "" {
			if f.diff.Kind != "" && f.diff.Kind != models.DiffKindValueChanged {
				if bareReceipt {
					return true
				}
				hasUnadmittedOther = true
				continue
			}
			if httpArrayBodyOnlyClockOrEphemeralDiff(mockDb, input, m, diffs, false) {
				if bareReceipt {
					return false
				}
				hasMovedClock = true
				continue
			}
			if !bareReceipt && !isReadOnlyOrLookupHTTPInput(input) && httpArrayBodyNonClockDiffsAdmitted(input, m, fieldOpts) {
				continue
			}
			if bareReceipt {
				return true
			}
			hasUnadmittedOther = true
			continue
		}
		if bareReceipt && ((f.diff.Kind != "" && f.diff.Kind != models.DiffKindValueChanged) || rec == "" || live == "") {
			return true
		}
		if rec == live {
			continue
		}
		if rec == "" || live == "" {
			hasUnadmittedOther = true
			continue
		}
		if !bareReceipt && len(rec) >= 6 && len(live) >= 6 && !fieldOpts.RecordedAt.IsZero() &&
			(dynamicval.MatchTimestamp(rec, live, fieldOpts) || isClockDateOrTimePair(rec, fieldOpts.RecordedAt, live, fieldOpts.Now)) {
			hasMovedClock = true
			continue
		}
		if bareReceipt && isOutsideCallInGap(mockDb) && !httpIsLockRenewalWrite(input, m) && isUUID36(rec) && isUUID36(live) {
			fieldOpts.IsKnownRecordedValue = nil
		}
		if dynamicval.AdmitBareReceiptWriteDiffWithOptions(fieldName, rec, live, fieldOpts) ||
			isEmbeddedDatedTextSameNonDatePair(rec, recAt, live, opts.Now) ||
			(!isClockDateOrTimeToken(rec) && !isClockDateOrTimeToken(live) && isDatedTextAllowedPair(rec, recAt, live, opts.Now)) ||
			(!bareReceipt && httpProseOnlyCounterOrHexDiffers(rec, live)) {
			continue
		}
		if bareReceipt {
			return true
		}
		hasUnadmittedOther = true
	}
	return hasMovedClock && hasUnadmittedOther
}

// httpProseOnlyCounterOrHexDiffers reports whether rec and live are multi-word
// prose strings with identical fixed word tokens where every differing token is
// a pure integer counter or an app-minted hex/UUID trace token (for example,
// "heartbeat 1, trace 9a4f8a60fc71e310" vs "heartbeat 19, trace 88a19d8e7e30bcae").
func httpProseOnlyCounterOrHexDiffers(rec, live string) bool {
	split := func(s string) []string {
		return strings.FieldsFunc(s, func(r rune) bool {
			return r == ' ' || r == '\t' || r == ',' || r == ';' || r == ':' || r == '='
		})
	}
	rToks := split(rec)
	lToks := split(live)
	if len(rToks) < 2 || len(rToks) != len(lToks) {
		return false
	}
	isDigits := func(s string) bool {
		if len(s) == 0 {
			return false
		}
		for i := 0; i < len(s); i++ {
			if s[i] < '0' || s[i] > '9' {
				return false
			}
		}
		return true
	}
	isHexTrace := func(s string) bool {
		if isUUID36(s) || isAppMintedIDToken(s) {
			return true
		}
		if len(s) < 16 {
			return false
		}
		for i := 0; i < len(s); i++ {
			c := s[i]
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
				return false
			}
		}
		return true
	}
	hasSharedWord := false
	hasDiff := false
	for i := range rToks {
		rt, lt := rToks[i], lToks[i]
		if rt == lt {
			if !isDigits(rt) && !isHexTrace(rt) {
				hasSharedWord = true
			}
			continue
		}
		hasDiff = true
		if (isDigits(rt) && isDigits(lt)) || (isHexTrace(rt) && isHexTrace(lt)) {
			continue
		}
		return false
	}
	return hasSharedWord && hasDiff
}

// httpRuleAWriteDiffHasPlainEntityOrEcho reports whether any dynamicval-different
// diff in diffs (plain numbers or words, excluding UUIDs, long hex, random
// tokens, timestamps, clock-shifted dates, JSON-RPC root id, counters, and
// non-entity ephemeral fields) either names a plain entity ID field or has its
// recorded value echoed in m's response body.
func httpRuleAWriteDiffHasPlainEntityOrEcho(mockDb integrations.MockMemDb, input *req, m *models.Mock, diffs []strictField) bool {
	if len(diffs) == 0 {
		return false
	}
	opts := integrations.DynamicValOptions(mockDb, recordedTimestampOf(m))
	if opts.Now.IsZero() {
		opts.Now = integrations.AppClockNow(mockDb, time.Now())
	}
	jsonRPCChecked := false
	jsonRPCBoth := false
	for _, f := range diffs {
		single := []strictField{f}
		if allDiffsAreNonEntityEphemeralAllowedByRule5(context.Background(), mockDb, nil, input, m, single) || isOutsideCounterFieldAllowedByRule5(context.Background(), mockDb, nil, input, m, f) {
			continue
		}
		rec := strings.TrimSpace(unquoteStrictDiffVal(f.diff.Expected))
		live := strings.TrimSpace(unquoteStrictDiffVal(f.diff.Actual))
		fieldOpts := opts
		fieldOpts.FieldName = f.diff.Path
		if f.diff.Path == "body.id" {
			if !jsonRPCChecked {
				jsonRPCChecked = true
				jsonRPCBoth = bodiesAreJSONRPCObjects(m.Spec.HTTPReq, input)
			}
			fieldOpts.JSONRPCRootID = jsonRPCBoth
		}
		v, _, _ := dynamicval.MatchFieldValueVerdict(f.diff.Path, rec, live, fieldOpts)
		if dynamicval.SameClockDistance(rec, live, fieldOpts) || isClockDateOrTimePair(rec, opts.RecordedAt, live, opts.Now) {
			continue
		}
		if v == dynamicval.VerdictDifferent {
			if anyDiffIsPlainEntityIDField(single) || responseEchoesNonClockRecordedDiffValue(mockDb, m, single) {
				return true
			}
			continue
		}
		if v == dynamicval.VerdictAppMinted && !isReadOnlyHTTPInput(input) && responseEchoesNonClockRecordedDiffValue(mockDb, m, single) {
			return true
		}
	}
	return false
}

// filterSameRecordedBody returns the subset of fits whose recorded request body
// is byte-equal to chosen's recorded request body, preserving slice order.
func filterSameRecordedBody(fits []*models.Mock, chosen *models.Mock) []*models.Mock {
	if len(fits) <= 1 || chosen == nil || chosen.Spec.HTTPReq == nil {
		return fits
	}
	want := recordedBody(chosen.Spec.HTTPReq)
	out := make([]*models.Mock, 0, len(fits))
	for _, m := range fits {
		if m != nil && m.Spec.HTTPReq != nil && bytes.Equal(recordedBody(m.Spec.HTTPReq), want) {
			out = append(out, m)
		}
	}
	if len(out) == 0 {
		return []*models.Mock{chosen}
	}
	return out
}

// byteEqualBodyMatches returns all mocks in schemaMatched whose recorded body
// is byte-equal to body, preserving candidate order.
func (h *HTTP) byteEqualBodyMatches(body []byte, schemaMatched []*models.Mock) []*models.Mock {
	var out []*models.Mock
	for _, mock := range schemaMatched {
		if mock == nil || mock.Spec.HTTPReq == nil {
			continue
		}
		if bytes.Equal(recordedBody(mock.Spec.HTTPReq), body) {
			out = append(out, mock)
		}
	}
	return out
}

// isHTTPOutsideTestAnyMode reports whether db is outside every open test
// regardless of KEPLOY_PROVEN so outside second look's non-consuming second look applies in
// both shipped-default and KEPLOY_PROVEN=1 modes.
func (h *HTTP) isHTTPOutsideTestAnyMode(db, base integrations.MockMemDb) bool {
	if db == nil {
		return false
	}
	if t, ok := db.(integrations.TrackerAheadTeller); ok && t.TrackerAhead() {
		return false
	}
	if v, ok := db.(integrations.OutsideTestViewer); ok {
		if outside, decided := v.OutsideTestView(); decided {
			return outside
		}
	}
	if sv, exact := integrations.SequenceViewOf(db); exact {
		return sv.Test == ""
	}
	if entry := h.outsidePoolIx.lookup(base, db); entry != nil {
		return entry.ok
	}
	return false
}

func hashOutsideExactContent(method, normPath string, cleanQ map[string]string, body []byte) [32]byte {
	h := sha256.New()
	_, _ = h.Write([]byte(method))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(normPath))
	_, _ = h.Write([]byte{0})
	if len(cleanQ) > 0 {
		keys := make([]string, 0, len(cleanQ))
		for k := range cleanQ {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			_, _ = h.Write([]byte(k))
			_, _ = h.Write([]byte{'='})
			_, _ = h.Write([]byte(cleanQ[k]))
			_, _ = h.Write([]byte{0})
		}
	}
	_, _ = h.Write([]byte{1})
	_, _ = h.Write(body)
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func outsideExactContentKeyFromMock(m *models.Mock, normPath string) [32]byte {
	var cleanQ map[string]string
	r := m.Spec.HTTPReq
	if len(r.URLParams) > 0 {
		cleanQ = make(map[string]string, len(r.URLParams))
		for k, v := range r.URLParams {
			if strings.HasPrefix(strings.ToLower(k), "keploy") {
				continue
			}
			cleanQ[k] = v
		}
	} else if u, err := url.Parse(r.URL); err == nil {
		uq := u.Query()
		if len(uq) > 0 {
			cleanQ = make(map[string]string, len(uq))
			for k, vs := range uq {
				if strings.HasPrefix(strings.ToLower(k), "keploy") {
					continue
				}
				cleanQ[k] = strings.Join(vs, ", ")
			}
		}
	}
	return hashOutsideExactContent(string(r.Method), normPath, cleanQ, recordedBody(r))
}

func outsideExactContentKey(method, normPath string, liveQuery url.Values, body []byte) [32]byte {
	var cleanQ map[string]string
	if len(liveQuery) > 0 {
		cleanQ = make(map[string]string, len(liveQuery))
		for k, vs := range liveQuery {
			if strings.HasPrefix(strings.ToLower(k), "keploy") {
				continue
			}
			cleanQ[k] = strings.Join(vs, ", ")
		}
	}
	return hashOutsideExactContent(method, normPath, cleanQ, body)
}

// findAllExactHTTPMatchesInRecordedSet looks up every exact byte-equal HTTP
// recording (same method, path, query, compatible host, and byte-equal body,
// including marked fields) in the immutable recorded set. When mockDb tracks
// recorded-set generations, it consults the per-set exactSetSnapshot index
// (O(1) on miss, targeted loads on hit) so changed outside writes never scan
// the whole set per call.
func findAllExactHTTPMatchesInRecordedSet(mockDb integrations.MockMemDb, input *req, live destination) []*models.Mock {
	return findAllExactHTTPMatchesInRecordedSetCtx(context.Background(), mockDb, input, live)
}

func findAllExactHTTPMatchesInRecordedSetCtx(ctx context.Context, mockDb integrations.MockMemDb, input *req, live destination) []*models.Mock {
	if mockDb == nil || input == nil || input.url == nil {
		return nil
	}
	livePath := normalizeExactPath(input.url.Path)
	liveQuery := input.url.Query()
	var matches []*models.Mock
	seenMatch := make(map[string]struct{}, 4)
	consider := func(rm *models.Mock) {
		if rm == nil || rm.Kind != models.HTTP || rm.Spec.HTTPReq == nil || !hasHTTPResponseOrSpilled(rm) || isOpenAtStop(rm) || isExpectContinueRefused(rm) {
			return
		}
		if rm.Name != "" {
			if _, dup := seenMatch[rm.Name]; dup {
				return
			}
		}
		if string(rm.Spec.HTTPReq.Method) != input.method {
			return
		}
		rmPath, okP := recordedURLPath(rm.Spec.HTTPReq.URL)
		if !okP || normalizeExactPath(rmPath) != livePath {
			return
		}
		if outsideWriteHostTier(live, rm, true) > 1 {
			return
		}
		if !bytes.Equal(recordedBody(rm.Spec.HTTPReq), input.body) {
			return
		}
		if !recordedQueryEqual(rm.Spec.HTTPReq.URL, rm.Spec.HTTPReq.URLParams, liveQuery) {
			return
		}
		if rm.Name != "" {
			seenMatch[rm.Name] = struct{}{}
		}
		matches = append(matches, rm)
	}

	// Fast O(1) plain-body absent check when DiskMocks ingest metadata inspected
	// 100% of the recorded set with no URL noise/redaction and complete body
	// hashes: avoids building the full-set exactSetSnapshot (decoding 12k+
	// recordings under buildMu) when the exact body cannot exist in the set.
	if !httpCompareBypassFastPaths.Load() {
		if ep, okEp := integrations.StagingEpochOf(mockDb); okEp {
			if httpPlainBodyProvablyAbsentInSet(context.Background(), mockDb, input, strictNoise{}) {
				if ep2, okEp2 := integrations.StagingEpochOf(mockDb); okEp2 && ep2 == ep {
					return nil
				}
			}
		}
	}

	// Fast keyed path via RangeRecordedSetByKeys when the exact (method, path)
	// cohort is small or absent (<=64 recordings, e.g. unknown paths or unseen
	// entity IDs): avoids building the full-set exactSetSnapshot over 30,000
	// recordings on the first miss while inspecting 100% of matching resident
	// and on-disk recordings.
	if httpExactPathCohortSmallOrZero(mockDb, input.method, input.url.Path) {
		target := strings.Join(input.header.Values(amzTargetHeader), ",")
		reqKeys := RequestKeysOf(input.method, input.url.Path, target, false)
		loadFailed := false
		usedIdx, rErr := integrations.RangeRecordedSetByKeys(mockDb, models.HTTP, reqKeys, func(_ string, load func() (*models.Mock, error)) bool {
			rm, loadErr := load()
			if loadErr != nil {
				loadFailed = true
				return false
			}
			consider(rm)
			return true
		})
		if usedIdx && rErr == nil && !loadFailed {
			if len(matches) > 1 {
				sort.SliceStable(matches, func(i, j int) bool {
					return recordedBefore(matches[i], matches[j])
				})
			}
			return matches
		}
		matches = matches[:0]
		clear(seenMatch)
	}

	routeKey := input.method + "\x00" + livePath
	if _, snap, ok := (&HTTP{}).getOrBuildExactSetSnapshotForNoise(mockDb, strictNoise{}, ""); ok && snap != nil && snap.readErr == nil && (snap.coversDisk || snap.allRangeErr == nil) {
		if _, needsFallback := snap.outsideExactFallbackRoutes[routeKey]; !needsFallback {
			ck := outsideExactContentKey(input.method, livePath, liveQuery, input.body)
			names := snap.byOutsideExactContent[ck]
			if len(names) == 0 {
				return nil
			}
			remaining := make(map[string]struct{}, len(names))
			for _, name := range names {
				if name != "" {
					remaining[name] = struct{}{}
				}
			}
			target := strings.Join(input.header.Values(amzTargetHeader), ",")
			reqKeys := RequestKeysOf(input.method, input.url.Path, target, false)
			if len(remaining) > 0 {
				if set, okCC := integrations.ColdCacheReadPool(mockDb, models.HTTP, reqKeys); okCC && len(set.Candidates) > 0 {
					set.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
						if _, want := remaining[c.Name]; !want {
							return true
						}
						delete(remaining, c.Name)
						if rm, loadErr := c.Load(); loadErr == nil {
							consider(rm)
						}
						return len(remaining) > 0
					})
				}
			}
			if len(remaining) > 0 {
				if r, okR := mockDb.(integrations.StagedRecordingReader); okR {
					if sErr := r.RangeStagedRecordings(models.HTTP, reqKeys, func(rm *models.Mock) bool {
						if rm == nil {
							return true
						}
						if _, want := remaining[rm.Name]; !want {
							return true
						}
						delete(remaining, rm.Name)
						consider(rm)
						return len(remaining) > 0
					}); sErr != nil {
						noteHTTPStartHerdNonShareable(ctx)
					}
				}
			}
			if len(remaining) > 0 {
				whole, rErr := integrations.RangeRecordedSetForAppStart(mockDb, models.HTTP, func(name string, load func() (*models.Mock, error)) bool {
					if _, want := remaining[name]; !want {
						return true
					}
					delete(remaining, name)
					if rm, loadErr := load(); loadErr == nil {
						consider(rm)
					} else {
						noteHTTPStartHerdNonShareable(ctx)
					}
					return len(remaining) > 0
				})
				if rErr != nil {
					noteHTTPStartHerdNonShareable(ctx)
				} else if !whole && len(remaining) > 0 {
					if _, allErr := integrations.RangeAllRecordedSet(mockDb, func(name string, load func() (*models.Mock, error)) bool {
						if _, want := remaining[name]; !want {
							return true
						}
						delete(remaining, name)
						if rm, loadErr := load(); loadErr == nil {
							consider(rm)
						} else {
							noteHTTPStartHerdNonShareable(ctx)
						}
						return len(remaining) > 0
					}); allErr != nil {
						noteHTTPStartHerdNonShareable(ctx)
					}
				}
			}
			if len(matches) > 1 {
				sort.SliceStable(matches, func(i, j int) bool {
					return recordedBefore(matches[i], matches[j])
				})
			}
			return matches
		}
	}

	check := func(_ string, load func() (*models.Mock, error)) bool {
		rm, err := load()
		if err != nil {
			noteHTTPStartHerdNonShareable(ctx)
			return true
		}
		consider(rm)
		return true
	}
	if okRec, errRec := integrations.RangeRecordedSetForAppStart(mockDb, models.HTTP, check); errRec != nil || !okRec {
		if errRec != nil {
			noteHTTPStartHerdNonShareable(ctx)
		}
		if _, allErr := integrations.RangeAllRecordedSet(mockDb, check); allErr != nil {
			noteHTTPStartHerdNonShareable(ctx)
		}
	}
	if len(matches) > 1 {
		sort.SliceStable(matches, func(i, j int) bool {
			return recordedBefore(matches[i], matches[j])
		})
	}
	return matches
}

// findExactHTTPMatchInRecordedSet scans the full immutable recorded set for an
// exact byte-equal HTTP recording (same method, path, query, compatible host,
// and byte-equal body).
func findExactHTTPMatchInRecordedSet(mockDb integrations.MockMemDb, input *req, live destination) (bool, *models.Mock) {
	matches := findAllExactHTTPMatchesInRecordedSet(mockDb, input, live)
	if len(matches) == 0 {
		return false, nil
	}
	return true, matches[0]
}

// exactHTTPHeadersMatch reports whether every non-ephemeral recorded header on
// m matches input.header verbatim (including any noise-marked header).
func exactHTTPHeadersMatch(input *req, m *models.Mock) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	for hk, rv := range m.Spec.HTTPReq.Header {
		lk := strings.ToLower(hk)
		if lk == "host" || lk == "content-length" || lk == "user-agent" || lk == "accept-encoding" || lk == "connection" || isOutsideLoginEphemeralHeader(lk) {
			continue
		}
		lvs := input.header.Values(hk)
		if len(lvs) == 0 {
			for lkIn, vs := range input.header {
				if strings.EqualFold(lkIn, hk) {
					lvs = vs
					break
				}
			}
		}
		if strings.Join(lvs, ", ") != rv {
			return false
		}
	}
	return true
}

func exactPathQueryBodyMatches(input *req, pool []*models.Mock) []*models.Mock {
	if input == nil || input.url == nil || len(pool) == 0 {
		return nil
	}
	livePath := normalizeExactPath(input.url.Path)
	liveQuery := input.url.Query()
	var exactAll []*models.Mock
	var exactHdr []*models.Mock
	for _, m := range pool {
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		mp, okP := recordedURLPath(m.Spec.HTTPReq.URL)
		if !okP || normalizeExactPath(mp) != livePath {
			continue
		}
		if !bytes.Equal(recordedBody(m.Spec.HTTPReq), input.body) {
			continue
		}
		if !recordedQueryEqual(m.Spec.HTTPReq.URL, m.Spec.HTTPReq.URLParams, liveQuery) {
			continue
		}
		exactAll = append(exactAll, m)
		if exactHTTPHeadersMatch(input, m) {
			exactHdr = append(exactHdr, m)
		}
	}
	if len(exactHdr) > 0 {
		return exactHdr
	}
	return exactAll
}

func splitSortedQueryVals(vals []string, fromJoined bool) []string {
	var out []string
	for _, v := range vals {
		if fromJoined && strings.Contains(v, ", ") {
			out = append(out, strings.Split(v, ", ")...)
		} else {
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

func recordedQueryEqual(rawURL string, urlParams map[string]string, liveQuery url.Values) bool {
	if len(urlParams) == 0 && len(liveQuery) == 0 {
		if u, err := url.Parse(rawURL); err == nil && len(u.Query()) == 0 {
			return true
		}
	}
	recQ := url.Values{}
	fromJoined := false
	if len(urlParams) > 0 {
		fromJoined = true
		for k, v := range urlParams {
			if strings.HasPrefix(strings.ToLower(k), "keploy") {
				continue
			}
			recQ.Set(k, v)
		}
	} else if u, err := url.Parse(rawURL); err == nil {
		for k, vs := range u.Query() {
			if strings.HasPrefix(strings.ToLower(k), "keploy") {
				continue
			}
			recQ[k] = vs
		}
	}
	liveClean := url.Values{}
	for k, vs := range liveQuery {
		if strings.HasPrefix(strings.ToLower(k), "keploy") {
			continue
		}
		liveClean[k] = vs
	}
	if len(recQ) != len(liveClean) {
		return false
	}
	for k, lv := range liveClean {
		rv, ok := recQ[k]
		if !ok {
			return false
		}
		if strings.Join(rv, ", ") == strings.Join(lv, ", ") {
			continue
		}
		rs := splitSortedQueryVals(rv, fromJoined)
		ls := splitSortedQueryVals(lv, false)
		if !slices.Equal(rs, ls) {
			return false
		}
	}
	return true
}

// outsideRuleAQueryValuesOK enforces outside second look on outside-of-test second-look
// candidates: query parameter keys must match, and each differing query value
// is accepted only when it is a date/time token or same-class dynamic/app-made
// value (matching v3.13.23, which refuses changed query words like ?env=ci
// against ?env=prod outside a test).
func outsideRuleAQueryValuesOK(mockDb integrations.MockMemDb, input *req, m *models.Mock) bool {
	if input == nil || input.url == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	liveQ := cleanNonKeployQuery(input.url.Query())
	recQ := recordedCleanQuery(m.Spec.HTTPReq.URL, m.Spec.HTTPReq.URLParams)
	fromJoined := len(m.Spec.HTTPReq.URLParams) > 0
	if len(recQ) != len(liveQ) {
		return false
	}
	for k, lvs := range liveQ {
		rvs, ok := recQ[k]
		if !ok {
			return false
		}
		rv := strings.Join(rvs, ", ")
		lv := strings.Join(lvs, ", ")
		if rv == lv {
			continue
		}
		if slices.Equal(splitSortedQueryVals(rvs, fromJoined), splitSortedQueryVals(lvs, false)) {
			continue
		}
		recAt := recordedTimestampOf(m)
		liveNow := integrations.AppClockNow(mockDb, time.Now())
		if isClockDateOrTimePair(rv, recAt, lv, liveNow) {
			continue
		}
		if v, isCal := matchHTTPDatedPathSegment(rv, lv, dynamicval.Options{
			RecordedAt: recAt,
			Now:        liveNow,
		}); isCal && v != dynamicval.VerdictDifferent {
			continue
		}
		if hasDatedTextNonDateMismatch(rv, recAt, lv, liveNow) ||
			(isOutsidePlainNumberedID(rv) && isOutsidePlainNumberedID(lv)) {
			return false
		}
		if rc := queryValueTypeClass(rv); rc != "" && rc == queryValueTypeClass(lv) {
			continue
		}
		return false
	}
	return true
}

func cleanNonKeployQuery(q url.Values) url.Values {
	out := make(url.Values, len(q))
	for k, vs := range q {
		if strings.HasPrefix(strings.ToLower(k), "keploy") {
			continue
		}
		out[k] = vs
	}
	return out
}

func recordedCleanQuery(rawURL string, urlParams map[string]string) url.Values {
	out := url.Values{}
	if len(urlParams) > 0 {
		for k, v := range urlParams {
			if strings.HasPrefix(strings.ToLower(k), "keploy") {
				continue
			}
			out.Set(k, v)
		}
		return out
	}
	if u, err := url.Parse(rawURL); err == nil {
		for k, vs := range u.Query() {
			if strings.HasPrefix(strings.ToLower(k), "keploy") {
				continue
			}
			out[k] = vs
		}
	}
	return out
}

func hasAnyHeaderURLUserinfoMismatch(input *req, m *models.Mock, n strictNoise) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	var (
		k     strictKnown
		kInit bool
	)
	for hk, rv := range m.Spec.HTTPReq.Header {
		if !hasHeaderURLUserinfo(rv) {
			continue
		}
		lvs := input.header.Values(hk)
		if len(lvs) == 0 {
			for lk, vs := range input.header {
				if strings.EqualFold(lk, hk) {
					lvs = vs
					break
				}
			}
		}
		if len(lvs) == 0 {
			return true
		}
		lv := strings.Join(lvs, ",")
		if rv == lv {
			continue
		}
		if !kInit {
			k = newStrictKnown(m, n, nil)
			kInit = true
		}
		if k.headerURLUserinfoMismatch(rv, lv) {
			return true
		}
	}
	return false
}

func outsideRuleAWorkloadTokenDiff(m *models.Mock, input *req, d strictField) bool {
	rv := unquoteStrictDiffVal(d.diff.Expected)
	lv := unquoteStrictDiffVal(d.diff.Actual)
	if rv == "" && lv == "" && m != nil && m.Spec.HTTPReq != nil && input != nil && strings.HasPrefix(d.diff.Path, "body.") {
		key := strings.TrimPrefix(d.diff.Path, "body.")
		if rf, err := url.ParseQuery(string(recordedBody(m.Spec.HTTPReq))); err == nil {
			if vs := rf[key]; len(vs) == 1 {
				rv = vs[0]
			}
		}
		if lf, err := url.ParseQuery(string(input.body)); err == nil {
			if vs := lf[key]; len(vs) == 1 {
				lv = vs[0]
			}
		}
	}
	return models.BothWorkloadTokens(rv, lv)
}

func outsideRuleAProtectedBodyDiff(ctx context.Context, mockDb integrations.MockMemDb, input *req, live destination, m *models.Mock, n strictNoise, cands []*models.Mock, distinctLoginCount int) bool {
	if input == nil || m == nil || len(input.body) == 0 {
		return false
	}
	diffs := strictDiff(ctx, input, live, m, n)
	soleCISignIn := isOutsideLoginBodyRoute(input) &&
		distinctLoginCount <= 1 &&
		!hasSeenRecordedBodyPrincipalLive(mockDb, input, m)
	for _, d := range diffs {
		if leaf, ok := outsideLoginLeafKey(d.diff.Path); ok {
			if (isOutsideLoginTokenKey(leaf) && outsideRuleAWorkloadTokenDiff(m, input, d)) ||
				isOutsideLoginEphemeralSessionKey(leaf) ||
				leaf == "role" || leaf == "rolearn" || leaf == "role_arn" {
				continue
			}
		}
		if soleCISignIn && isOutsideCISignInBodyField(d.diff.Path) {
			continue
		}
		if outsideProtectedBodyDiffBlocked(mockDb, m, d) {
			return true
		}
		if isOutsideWriteEnvOrServiceBodyKey(d.diff.Path) && outsideEnvOrServiceDiffBlocked(mockDb, m, cands, d) {
			return true
		}
	}
	return false
}

// selectOutsideRuleASecondLook implements outside second look outside every open test:
// after the strict outside choice finds nothing, take a second look using
// 3.13.23's own selection over visible recordings, enforcing only outside second look's
// known-other-host/tenant/user wall and Row 118's exact-in-set guard.
// Candidates already used or belonging to no test are preferred ahead of
// unspent recordings belonging to a test still to come, and the caller MUST
// serve the returned mock as a ShallowCopy WITHOUT marking it used or moving
// any cursor.
func (h *HTTP) selectOutsideRuleASecondLook(
	ctx context.Context,
	input *req,
	live destination,
	mockDb integrations.MockMemDb,
	n strictNoise,
	cands []*models.Mock,
	userBodyNoise map[string][]string,
) *models.Mock {
	return h.selectOutsideRuleASecondLookOpt(ctx, input, live, mockDb, n, cands, userBodyNoise, true)
}

func (h *HTTP) selectOutsideRuleASecondLookOpt(
	ctx context.Context,
	input *req,
	live destination,
	mockDb integrations.MockMemDb,
	n strictNoise,
	cands []*models.Mock,
	userBodyNoise map[string][]string,
	reserveEqualBody bool,
) *models.Mock {
	if input == nil || integrations.MockReplaySession(mockDb) {
		return nil
	}
	ctx = withHTTPMayServeStateFromStrictNoise(ctx, mockDb, input, n)
	ctx = withLazyHTTPRule5ForStore(ctx, mockDb, cands, input)
	if len(models.EnvRewritesOf(ctx)) > 0 && !envrewrite.Active(ctx) {
		return nil
	}
	windows, _ := mockDb.(integrations.TestWindows)
	pools, _ := mockDb.(integrations.PoolMembership)
	owner, _ := mockDb.(integrations.TestOwnership)
	servedTracker := servedInReplayFor(mockDb)
	liveHostKnown := recordedSetHasDestinationCtx(ctx, mockDb, cands, live)
	liveH := buildLiveHeaderLower(input.header)
	liveLoginKnownInCands := anyFitHasExactLogin(cands, liveH)
	livePerson := models.RequestPersonIdentity(liveH, string(input.body))
	namelessPersonPref := livePerson == "" && h.namelessPersonPreferred(input, cands)
	livePersonKnownInCands := false
	outsidePersonRank := func(m *models.Mock, prefNameless bool) int {
		cp := h.cachedMockPerson(m)
		if livePerson != "" {
			if cp == livePerson {
				return 0
			}
			if cp == "" {
				return 1
			}
			return 2
		}
		if prefNameless && cp != "" {
			return 1
		}
		return 0
	}
	oneLoginTr := h.oneLoginCITrackerFor(mockDb)
	var loginWallIdx *models.LoginWallIndex
	getLoginWallIdx := func() *models.LoginWallIndex {
		if loginWallIdx == nil {
			loginWallIdx = httpLoginWallIndexFor(mockDb, cands)
		}
		return loginWallIdx
	}
	isLoginHeaderNoise := func(lk string) bool {
		return n.header[lk] || len(n.headerPats[lk]) > 0
	}
	loginHost := live.host
	if loginHost == "" {
		loginHost = liveHost(input)
	}

	var readableLoginGuard *outsideWriteReadableLoginGuard
	ensureLoginGuard := func() *outsideWriteReadableLoginGuard {
		if readableLoginGuard == nil {
			readableLoginGuard = h.newOutsideWriteReadableLoginGuard(input, live, mockDb, n, cands, liveH, getLoginWallIdx(), oneLoginTr)
		}
		return readableLoginGuard
	}
	passesRouteAndAuthWall := func(m *models.Mock) bool {
		if m == nil || m.Spec.HTTPReq == nil || !hasHTTPResponseOrSpilled(m) || isOpenAtStop(m) || isExpectContinueRefused(m) {
			return false
		}
		if outsideGapPlainTextWriteBodyChanged(ctx, mockDb, input, m) {
			return false
		}
		if string(m.Spec.HTTPReq.Method) != input.method {
			return false
		}
		if (provenswitch.On() || hasURLRedaction()) && mockHasRedactedURLSlot(m) {
			return false
		}
		// outside second look guard (c) + INBOX 12:59 (1): same path (modulo dated or
		// dynamic ID segments; never another static word in the path), and
		// query values equal apart from dates, app-made tokens, or "ONLY ONE
		// VALUE" exception (1 distinct recorded value at that query key and
		// live value not known elsewhere).
		if input.url != nil {
			mp, okP := recordedURLPath(m.Spec.HTTPReq.URL)
			if !okP {
				return false
			}
			if normalizeExactPath(mp) != normalizeExactPath(input.url.Path) &&
				!pathMatchesModuloDynamicSegmentsWithOpts(mp, input.url.Path, dynamicval.Options{
					RecordedAt: recordedTimestampOf(m),
					Now:        integrations.AppClockNow(mockDb, time.Now()),
				}) {
				return false
			}
			if !outsideRuleAQueryValuesOK(mockDb, input, m) {
				return false
			}
		}
		if outsideWriteHostTier(live, m, liveHostKnown) < 0 {
			return false
		}
		if !outsideWriteTenantHeadersMatch(input, m, n) && ensureLoginGuard().blocksDiffTenant(input, m, n) {
			return false
		}
		lr, _ := outsideWriteLoginRank(input, m, n)
		if lr >= 2 {
			if ensureLoginGuard().blocksDiffReadable(m) {
				return false
			}
		}
		if liveLoginKnownInCands && lr > 0 && !anyFitHasExactLogin([]*models.Mock{m}, liveH) && !outsideWriteCredentialMasked(m, n) {
			return false
		}
		if oneLoginTr != nil && !anyFitHasExactLogin([]*models.Mock{m}, liveH) &&
			oneLoginTr.hasSeenRecordedLoginLive(loginHost, liveH, m, getLoginWallIdx(), isLoginHeaderNoise) {
			return false
		}
		if hasAnyHeaderURLUserinfoMismatch(input, m, n) {
			return false
		}
		return true
	}

	distinctLoginComputed := false
	distinctLoginCount := 0
	getDistinctLoginCount := func() int {
		if !distinctLoginComputed {
			if isOutsideLoginBodyRoute(input) {
				distinctLoginCount = countDistinctLoginRecordingsAtRoute(cands, input)
			}
			distinctLoginComputed = true
		}
		return distinctLoginCount
	}

	passesWall := func(m *models.Mock) bool {
		if !passesRouteAndAuthWall(m) {
			return false
		}
		if outsideRuleAProtectedBodyDiff(ctx, mockDb, input, live, m, n, cands, getDistinctLoginCount()) {
			return false
		}
		return true
	}

	if livePerson != "" {
		for _, m := range cands {
			if m == nil || m.Spec.HTTPReq == nil || !hasHTTPResponseOrSpilled(m) || isOpenAtStop(m) || isExpectContinueRefused(m) {
				continue
			}
			if string(m.Spec.HTTPReq.Method) != input.method {
				continue
			}
			if outsideWriteHostTier(live, m, liveHostKnown) < 0 {
				continue
			}
			if !outsideWriteTenantHeadersMatch(input, m, n) && ensureLoginGuard().blocksDiffTenant(input, m, n) {
				continue
			}
			if h.cachedMockPerson(m) == livePerson {
				livePersonKnownInCands = true
				break
			}
		}
	}

	// At app start (before the first test), check the shared exact disk store
	// first so hits are consumed through MarkMockAsUsed (retained by pruning)
	// and legacy recordings without a stated lifetime answer before any
	// similarity or changed-value step.
	if diskHit, diskErr := h.tryFindExactAppStartDiskMock(ctx, mockDb, input, live, nil); diskErr == nil && diskHit != nil {
		return diskHit
	}

	// Equal in everything including marked fields first, from the whole
	// recorded set, never from a test that has not begun (except when all
	// wall-passing visible route candidates share the same plain receipt
	// answer, in which case serve non-consumingly without touching the future
	// test's recording). Under explicit exact-serving pools without recorded
	// time windows (ServeExactPool), stay strictly within the visible pool.
	var exactAll []*models.Mock
	if !integrations.ExactServing(mockDb) || integrations.RecordedWindowScheduleOf(mockDb) != nil {
		exactAll = findAllExactHTTPMatchesInRecordedSetCtx(ctx, mockDb, input, live)
	}
	if len(exactAll) > 0 {
		var exactWall []*models.Mock
		var safeExact []*models.Mock
		for _, em := range exactAll {
			if em == nil || !passesWall(em) {
				continue
			}
			if livePerson != "" && livePersonKnownInCands {
				if cp := h.cachedMockPerson(em); cp != "" && cp != livePerson {
					continue
				}
			}
			exactWall = append(exactWall, em)
			if !integrations.IsAppStartHidden(mockDb, em) && isHTTPOutsideSafeExactMock(mockDb, em) {
				safeExact = append(safeExact, em)
			}
		}
		if len(safeExact) > 0 {
			var exactHdr []*models.Mock
			for _, em := range safeExact {
				if exactHTTPHeadersMatch(input, em) {
					exactHdr = append(exactHdr, em)
				}
			}
			chosenExact := safeExact
			if len(exactHdr) > 0 {
				chosenExact = exactHdr
			}
			namelessExactPref := livePerson == "" && h.namelessPersonPreferred(input, chosenExact)
			sort.SliceStable(chosenExact, func(i, j int) bool {
				hi := outsideWriteHostTier(live, chosenExact[i], liveHostKnown)
				hj := outsideWriteHostTier(live, chosenExact[j], liveHostKnown)
				if hi != hj {
					return hi < hj
				}
				pi := outsidePersonRank(chosenExact[i], namelessExactPref)
				pj := outsidePersonRank(chosenExact[j], namelessExactPref)
				if pi != pj {
					return pi < pj
				}
				li, _ := outsideWriteLoginRank(input, chosenExact[i], n)
				lj, _ := outsideWriteLoginRank(input, chosenExact[j], n)
				if li != lj {
					return li < lj
				}
				return recordedBefore(chosenExact[i], chosenExact[j])
			})
			isReadOnlyExact := input.method == "GET" || input.method == "HEAD" ||
				isReadOnlyHTTPMock(chosenExact[0])
			topExactEnd := 1
			topExactHost := outsideWriteHostTier(live, chosenExact[0], liveHostKnown)
			topExactPerson := outsidePersonRank(chosenExact[0], namelessExactPref)
			for topExactEnd < len(chosenExact) &&
				outsideWriteHostTier(live, chosenExact[topExactEnd], liveHostKnown) == topExactHost &&
				outsidePersonRank(chosenExact[topExactEnd], namelessExactPref) == topExactPerson {
				topExactEnd++
			}
			allowRepeatEqual := func(p []*models.Mock) bool {
				if isReadOnlyExact || !isOutsideCallInGap(mockDb) {
					return true
				}
				for _, m := range p {
					if m != nil && isHTTPDataFreeWrite(input, m) {
						return true
					}
				}
				return false
			}
			pickedExact := h.ruleAPickForCallChecked(mockDb, chosenExact[:topExactEnd], isReadOnlyExact, servedTracker, allowRepeatEqual)
			if pickedExact == nil && topExactEnd < len(chosenExact) {
				pickedExact = h.ruleAPickForCallChecked(mockDb, chosenExact[topExactEnd:], isReadOnlyExact, servedTracker, allowRepeatEqual)
			}
			if pickedExact != nil {
				h.emitRuleAOutsideNotice(mockDb, input, pickedExact)
				return h.renderOutsidePickedMock(input, pickedExact)
			}
			return nil
		}
		if len(exactWall) > 0 && len(cands) > 0 {
			receiptPool := make([]*models.Mock, 0, len(cands)+1)
			receiptPool = append(receiptPool, exactWall[0])
			for _, cm := range cands {
				if cm != nil && passesRouteAndAuthWall(cm) {
					receiptPool = append(receiptPool, cm)
				}
			}
			if len(receiptPool) >= 2 && outsideWritePoolHasPlainReceiptAnswer(receiptPool) {
				h.emitRuleAOutsideNotice(mockDb, input, exactWall[0])
				return h.renderOutsidePickedMock(input, exactWall[0])
			}
		}
		return nil
	}

	inGapFast := isOutsideCallInGap(mockDb) && !envrewrite.Active(ctx) &&
		len(n.url) == 0 && n.body.Empty() &&
		!requestHasClockDateOrTime(input) && !requestHasOutsideLoginOrEphemeralKey(input) &&
		!requestHasAppMintedIDToken(input)

	var safeTier []*models.Mock
	var testTier []*models.Mock
	for _, m := range cands {
		if inGapFast && m != nil && m.Spec.HTTPReq != nil &&
			!isHTTPDataFreeWrite(input, m) &&
			!httpMockHasRequestNoise(m) && len(m.Spec.ReqBodyNoise) == 0 && len(m.Spec.Clocks) == 0 && !mockMayHaveMaskedURL(m) {
			if !mockMatchesExactPathAndQuery(input, m) ||
				(len(input.body) > 0 && plainBodyCannotMatchExact(recordedBody(m.Spec.HTTPReq), input.body)) {
				continue
			}
		}
		if !passesWall(m) {
			continue
		}
		if livePerson != "" && livePersonKnownInCands {
			if cp := h.cachedMockPerson(m); cp != "" && cp != livePerson {
				continue
			}
		}
		usedOrUnowned := outsideMockBelongsToNoTest(m, owner, pools, windows) ||
			integrations.OutsideUsedBetween(mockDb, m.Name) ||
			(servedTracker != nil && servedTracker.wasServedInReplay(m.Name))
		if usedOrUnowned {
			safeTier = append(safeTier, m)
		} else {
			testTier = append(testTier, m)
		}
	}

	chosenTier := safeTier
	if len(chosenTier) == 0 {
		chosenTier = testTier
	}
	if len(chosenTier) == 0 {
		return nil
	}

	// 3.13.23 selection within the winning tier, advancing through equally-good
	// candidates via outside second look's non-consuming per-set mark:
	// READs repeat the last recording (polling: 1,2,3,3,3); used-up WRITEs
	// with distinct per-call answers (e.g. an ID already given out) refuse,
	// while single recordings and identical-receipt writes continue to answer.
	isReadOnlyCall := input.method == "GET" || input.method == "HEAD" ||
		(len(chosenTier) > 0 && isReadOnlyHTTPMock(chosenTier[0]))
	allowRepeatEqual := func([]*models.Mock) bool { return true }
	sortTier := func(tier []*models.Mock) bool {
		tierNamelessPref := livePerson == "" && (namelessPersonPref || h.namelessPersonPreferred(input, tier))
		if len(tier) <= 1 {
			return tierNamelessPref
		}
		sort.SliceStable(tier, func(i, j int) bool {
			hi := outsideWriteHostTier(live, tier[i], liveHostKnown)
			hj := outsideWriteHostTier(live, tier[j], liveHostKnown)
			if hi != hj {
				return hi < hj
			}
			pi := outsidePersonRank(tier[i], tierNamelessPref)
			pj := outsidePersonRank(tier[j], tierNamelessPref)
			if pi != pj {
				return pi < pj
			}
			li, _ := outsideWriteLoginRank(input, tier[i], n)
			lj, _ := outsideWriteLoginRank(input, tier[j], n)
			if li != lj {
				return li < lj
			}
			return recordedBefore(tier[i], tier[j])
		})
		return tierNamelessPref
	}
	pickSorted := func(tier []*models.Mock) *models.Mock {
		if len(tier) == 0 {
			return nil
		}
		// Between tests with outside-guard phase info, delegate the full tier
		// to resolveOutsideBeforeFuzzy BEFORE byteEqualBodyMatches so empty-body
		// GET calls with changing query/headers (e.g. GET /poll?ts=<new> vs
		// GET /ping?ts=<new>) and login token renewals always go through
		// exact-first -> login renewal -> DecideOutsideChangedCall.
		if hasOutsideGuardPhaseInfo(mockDb) {
			if pickedOutside, pauseRefused, handled := h.resolveOutsideBeforeFuzzy(ctx, input, live, mockDb, n, tier, nil, false, false, false); handled {
				if pauseRefused {
					return nil
				}
				if pickedOutside != nil {
					if tr := h.oneLoginCITrackerFor(mockDb); tr != nil {
						tr.markRuleAServed(pickedOutside.Name)
					}
					return pickedOutside
				}
			}
		}
		if byteEq := h.byteEqualBodyMatches(input.body, tier); len(byteEq) > 0 {
			return h.ruleAPickForCallChecked(mockDb, byteEq, isReadOnlyCall, servedTracker, allowRepeatEqual)
		}
		callBody := callBodyRead{raw: input.body}
		if sameCall := h.sameCallBodies(tier, callBody.get(), userBodyNoise); len(sameCall) > 0 {
			return h.ruleAPickForCall(mockDb, sameCall, isReadOnlyCall, servedTracker)
		}
		pool := tier
		if len(pool) == 1 {
			return h.ruleAPickForCall(mockDb, pool, isReadOnlyCall, servedTracker)
		}
		// For writes with multiple route candidates, find the closest request
		// over the whole tier (used and unused included) BEFORE dropping used
		// recordings. Otherwise a repeated operation (e.g. a second JSON-RPC
		// eth_blockNumber or second ops notify) could have its used recording
		// dropped and fall onto an unrelated unused operation (eth_getBalance
		// or billing notify).
		if !isReadOnlyCall {
			minDiffs := -1
			var closest []*models.Mock
			for _, m := range pool {
				if m == nil {
					continue
				}
				diffs := strictDiff(ctx, input, live, m, n)
				if minDiffs < 0 || len(diffs) < minDiffs {
					minDiffs = len(diffs)
					closest = closest[:0]
					closest = append(closest, m)
				} else if len(diffs) == minDiffs {
					closest = append(closest, m)
				}
			}
			if len(closest) > 0 && len(closest) < len(pool) {
				pool = closest
				if len(pool) == 1 {
					return h.ruleAPickForCall(mockDb, pool, isReadOnlyCall, servedTracker)
				}
			}
		}
		// Filter to candidates not yet served by outside second look's non-consuming
		// mark first so polling sequences (loading, loading, ready)
		// advance 1, 2, 3, 3, 3 even when bodies are identical.
		candPool := pool
		if tr := h.oneLoginCITrackerFor(mockDb); tr != nil {
			var unserved []*models.Mock
			for _, m := range pool {
				if m == nil || tr.wasRuleAServed(m.Name) {
					continue
				}
				if !isReadOnlyCall && (integrations.IsRecordingUsed(mockDb, m) || (servedTracker != nil && servedTracker.wasServedInReplay(m.Name))) {
					continue
				}
				unserved = append(unserved, m)
			}
			if len(unserved) > 0 {
				candPool = unserved
			} else if isReadOnlyCall || outsideWritePoolHasPlainReceiptAnswer(pool) {
				candPool = pool[len(pool)-1:]
			} else {
				candPool = nil
			}
		}
		if len(candPool) == 0 {
			return nil
		}
		if len(candPool) == 1 {
			return h.ruleAPickForCall(mockDb, candPool, isReadOnlyCall, servedTracker)
		}
		// Between tests, likeness (performFuzzyMatch) must never pick a used
		// recording or jump recorded order: check exact byte-equal body first
		// (skipping already-used non-read-only recordings and reserving
		// atomically), then pick the earliest unused recording in order.
		reqBody := string(input.body)
		claims := outsidePauseClaimsFor(mockDb)
		tr := h.oneLoginCITrackerFor(mockDb)
		for _, m := range candPool {
			if m == nil || m.Spec.HTTPReq == nil || m.Spec.HTTPReq.EffectiveBody() != reqBody {
				continue
			}
			if !isReadOnlyCall && httpIsOutsideWriteMockUsed(mockDb, servedTracker, tr, claims, m) {
				continue
			}
			if reserveEqualBody && !isReadOnlyCall && claims != nil && !claims.tryReserve(m.Name) {
				continue
			}
			if tr != nil {
				tr.markRuleAServed(m.Name)
			}
			return m
		}
		if !isReadOnlyCall && !isOutsideCallInGap(mockDb) && len(candPool) > 1 && requestHasClockDateOrTime(input) && !isHTTPDataFreeWrite(input, candPool[0]) {
			// At startup (before the first test), non-consuming second look for
			// an unrecorded timestamped write (e.g. startup nums qty=90219)
			// must answer without marking the recording used so all recorded
			// startup calls still find their own recordings.
			return candPool[0]
		}
		return h.ruleAPickForCall(mockDb, candPool, isReadOnlyCall, servedTracker)
	}
	pickWithTopHostPerson := func(tier []*models.Mock, tierNamelessPref bool, exactOnly bool) *models.Mock {
		if len(tier) == 0 {
			return nil
		}
		topTierEnd := 1
		topHost := outsideWriteHostTier(live, tier[0], liveHostKnown)
		topPerson := outsidePersonRank(tier[0], tierNamelessPref)
		topLogin, _ := outsideWriteLoginRank(input, tier[0], n)
		for topTierEnd < len(tier) &&
			outsideWriteHostTier(live, tier[topTierEnd], liveHostKnown) == topHost &&
			outsidePersonRank(tier[topTierEnd], tierNamelessPref) == topPerson {
			if lr, _ := outsideWriteLoginRank(input, tier[topTierEnd], n); lr != topLogin {
				break
			}
			topTierEnd++
		}
		if exactOnly {
			if p := h.ruleAPickForCallChecked(mockDb, tier[:topTierEnd], isReadOnlyCall, servedTracker, allowRepeatEqual); p != nil {
				return p
			}
			if topTierEnd < len(tier) {
				return h.ruleAPickForCallChecked(mockDb, tier[topTierEnd:], isReadOnlyCall, servedTracker, allowRepeatEqual)
			}
			return nil
		}
		topSlice := tier[:topTierEnd]
		if len(topSlice) > 1 && requestHasClockDateOrTime(input) {
			topSlice = h.stableOrderMocksByDateZoneRank(ctx, mockDb, input, live, n, topSlice, integrations.AppClockNow(mockDb, time.Now()))
		}
		if p := pickSorted(topSlice); p != nil {
			return p
		}
		if topTierEnd < len(tier) {
			restSlice := tier[topTierEnd:]
			if len(restSlice) > 1 && requestHasClockDateOrTime(input) {
				// Keep host -> person -> login strictly ahead of date-zone rank.
				now := integrations.AppClockNow(mockDb, time.Now())
				orderedRest := make([]*models.Mock, 0, len(restSlice))
				for i := 0; i < len(restSlice); {
					gh := outsideWriteHostTier(live, restSlice[i], liveHostKnown)
					gp := outsidePersonRank(restSlice[i], tierNamelessPref)
					gl, _ := outsideWriteLoginRank(input, restSlice[i], n)
					j := i + 1
					for j < len(restSlice) &&
						outsideWriteHostTier(live, restSlice[j], liveHostKnown) == gh &&
						outsidePersonRank(restSlice[j], tierNamelessPref) == gp {
						if jl, _ := outsideWriteLoginRank(input, restSlice[j], n); jl != gl {
							break
						}
						j++
					}
					group := restSlice[i:j]
					if len(group) > 1 {
						group = h.stableOrderMocksByDateZoneRank(ctx, mockDb, input, live, n, group, now)
					}
					orderedRest = append(orderedRest, group...)
					i = j
				}
				restSlice = orderedRest
			}
			return pickSorted(restSlice)
		}
		return nil
	}
	var picked *models.Mock
	if exactAllFields := exactPathQueryBodyMatches(input, chosenTier); len(exactAllFields) > 0 {
		tierNamelessPref := sortTier(exactAllFields)
		picked = pickWithTopHostPerson(exactAllFields, tierNamelessPref, true)
		if picked != nil && !httpFinalMayServe(ctx, mockDb, input, picked, cands) {
			if allowed := filterHTTPMayServeCandidates(ctx, mockDb, input, exactAllFields, cands); len(allowed) > 0 {
				picked = pickWithTopHostPerson(allowed, tierNamelessPref, true)
			} else {
				picked = nil
			}
		}
	}
	if picked == nil {
		filteredTier := make([]*models.Mock, 0, len(chosenTier))
		multiExactURLPollWrite := !isReadOnlyCall && input.url != nil &&
			isHTTPOutsidePollHeartbeatPath(input.url.Path) && len(chosenTier) > 1
		shapeDataFree := !isReadOnlyCall && isHTTPShapeDataFreeFromAnswers(input, cands)
		readMemo := newOutsideReadPoolMemo(ctx)
		for _, m := range chosenTier {
			if hasDatedTextDiffMismatch(ctx, mockDb, input, live, m, n) {
				continue
			}
			exactURL := mockMatchesExactPathAndQuery(input, m)
			if multiExactURLPollWrite && exactURL && !h.outsideDiffsHaveIDOrEcho(ctx, mockDb, input, live, m, n) {
				filteredTier = append(filteredTier, m)
				continue
			}
			enforceSingle := isReadOnlyCall || !exactURL
			if !h.allowOutsideChangedValueForMockWithPoolAndDataFree(ctx, mockDb, input, live, m, n, servedTracker, enforceSingle, cands, shapeDataFree, readMemo) {
				continue
			}
			if isNarrowOutsideHTTPWrite(input) {
				if diffs := strictDiff(ctx, input, live, m, n); httpWriteDiffDisallowed(ctx, mockDb, input, m, diffs, shapeDataFree) {
					continue
				}
			}
			if isNarrowOutsideHTTPWrite(input) && !shapeDataFree && !isHTTPDataFreeWrite(input, m) {
				if len(chosenTier) > 1 {
					if diffs := strictDiff(ctx, input, live, m, n); httpRuleAWriteDiffHasPlainEntityOrEcho(mockDb, input, m, diffs) {
						continue
					}
				} else if len(m.Spec.Correlations) == 0 {
					if diffs := strictDiff(ctx, input, live, m, n); (isOutsideCallInGap(mockDb) && responseEchoesNonClockRecordedDiffValue(mockDb, m, diffs)) || responseEchoesAppMintedDiffValue(mockDb, m, diffs) {
						continue
					}
				}
			}
			filteredTier = append(filteredTier, m)
		}
		if len(filteredTier) > 1 && isReadOnlyCall && input.url != nil {
			// Equality on path/non-clock identity (e.g. a recorded UUID in path
			// or query/body) MUST win before date-zone ordering or recorded
			// timestamp so an earlier/better-dated neighbor UUID never steals a
			// recorded UUID's call.
			liveExact := normalizeExactPath(input.url.Path)
			var exactPathFits []*models.Mock
			for _, fm := range filteredTier {
				if fm != nil && fm.Spec.HTTPReq != nil {
					if mp, okP := recordedURLPath(fm.Spec.HTTPReq.URL); okP && normalizeExactPath(mp) == liveExact {
						exactPathFits = append(exactPathFits, fm)
					}
				}
			}
			if len(exactPathFits) > 0 && len(exactPathFits) < len(filteredTier) {
				filteredTier = exactPathFits
			}
			if len(filteredTier) > 1 && requestHasClockDateOrTime(input) {
				now := integrations.AppClockNow(mockDb, time.Now())
				var clockOnlyFits []*models.Mock
				for _, fm := range filteredTier {
					if fm == nil {
						continue
					}
					diffs := strictDiff(ctx, input, live, fm, n)
					recAt := recordedTimestampOf(fm)
					opts := integrations.DynamicValOptions(mockDb, recAt)
					if opts.Now.IsZero() {
						opts.Now = now
					}
					onlyClock := true
					for _, d := range diffs {
						if isOutsideCounterFieldAllowedByRule5(ctx, mockDb, filteredTier, input, fm, d) || allDiffsAreNonEntityEphemeralAllowedByRule5(ctx, mockDb, filteredTier, input, fm, []strictField{d}) {
							continue
						}
						if d.diff.Path == "path" {
							rSegs := strings.Split(strings.Trim(strings.TrimSpace(unquoteStrictDiffVal(d.diff.Expected)), "/"), "/")
							lSegs := strings.Split(strings.Trim(strings.TrimSpace(unquoteStrictDiffVal(d.diff.Actual)), "/"), "/")
							if len(rSegs) != len(lSegs) {
								onlyClock = false
								break
							}
							for i := range rSegs {
								if rSegs[i] == lSegs[i] {
									continue
								}
								fo := opts
								fo.FieldName = "path"
								if !dynamicval.SameClockDistance(rSegs[i], lSegs[i], fo) && !isClockDateOrTimePair(rSegs[i], recAt, lSegs[i], opts.Now) {
									onlyClock = false
									break
								}
							}
							if !onlyClock {
								break
							}
							continue
						}
						rv := strings.TrimSpace(unquoteStrictDiffVal(d.diff.Expected))
						lv := strings.TrimSpace(unquoteStrictDiffVal(d.diff.Actual))
						fo := opts
						fo.FieldName = d.diff.Path
						if !dynamicval.SameClockDistance(rv, lv, fo) && !isClockDateOrTimePair(rv, recAt, lv, opts.Now) {
							onlyClock = false
							break
						}
					}
					if onlyClock {
						clockOnlyFits = append(clockOnlyFits, fm)
					}
				}
				if len(clockOnlyFits) > 0 && len(clockOnlyFits) < len(filteredTier) {
					filteredTier = clockOnlyFits
				}
			}
		}
		if len(filteredTier) > 0 {
			if len(input.body) > 0 && pkg.IsJSON(input.body) {
				bm, bErr := h.PerformBodyMatch(ctx, filteredTier, input.body)
				if bErr != nil || len(bm) == 0 {
					filteredTier = nil
				} else {
					filteredTier = bm
				}
			}
		}
		if len(filteredTier) > 0 {
			tierNamelessPref := sortTier(filteredTier)
			picked = pickWithTopHostPerson(filteredTier, tierNamelessPref, false)
			if picked != nil && !httpFinalMayServe(ctx, mockDb, input, picked, cands) {
				rem := make([]*models.Mock, 0, len(filteredTier)-1)
				for _, m := range filteredTier {
					if m != picked {
						rem = append(rem, m)
					}
				}
				picked = nil
				for len(rem) > 0 {
					next := pickWithTopHostPerson(rem, tierNamelessPref, false)
					if next == nil {
						break
					}
					if httpFinalMayServe(ctx, mockDb, input, next, cands) {
						picked = next
						break
					}
					filtered := rem[:0]
					for _, m := range rem {
						if m != next {
							filtered = append(filtered, m)
						}
					}
					rem = filtered
				}
			}
		}
	}
	if picked == nil {
		return nil
	}
	h.emitRuleAOutsideNotice(mockDb, input, picked)
	recordHTTPUnmatchedRedactedURLNotice(mockDb, input, picked, n.url)
	if diffs := strictDiff(ctx, input, live, picked, n); len(diffs) > 0 {
		if lf, okLogin := httpLoginRenewalAllowed(mockDb, input, picked, diffs, cands); okLogin {
			integrations.RecordUncertainAnswer(mockDb, models.UncertainAnswerNotice{
				Protocol: "http",
				Kind:     integrations.UncertainKindChangedValue,
				MockName: picked.Name,
				Field:    lf,
				Reason:   "renewed login token",
			})
		}
	}
	return h.renderOutsidePickedMock(input, picked)
}

// renderOutsidePickedMock returns a shallow copy of picked with any matching
// released request->response correlation bindings rendered onto the copy so
// repeated start-up writes echo the live request's ID instead of the stale
// recorded ID.
func (h *HTTP) renderOutsidePickedMock(input *req, picked *models.Mock) *models.Mock {
	if picked == nil {
		return nil
	}
	out := picked
	if picked.HasSpilledResponse() {
		loaded, err := withResponse(picked)
		if err != nil || loaded == nil {
			return nil
		}
		out = loaded
	} else {
		out = picked.ShallowCopy()
	}
	if input != nil && len(input.body) > 0 && len(out.Spec.Correlations) > 0 {
		if okC, _, bindings := h.correlationMatch(input.body, []*models.Mock{out}, true); okC && len(bindings) > 0 {
			out = renderCorrelations(out, bindings)
		}
	}
	return out
}

// outsideCandidateMatchesReleasedHeadersAndType applies the released
// SchemaMatch content-type, body-type, and header-presence checks to a single
// candidate without mutating any state.
func (h *HTTP) outsideCandidateMatchesReleasedHeadersAndType(
	ctx context.Context,
	input *req,
	m *models.Mock,
	db integrations.MockMemDb,
	headerNoise map[string][]string,
) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	inputCTValues := input.header.Values("Content-Type")
	mockCT := m.Spec.HTTPReq.Header["Content-Type"]
	if len(inputCTValues) > 0 && mockCT != "" {
		mockMediaTypes := parseMediaTypes(mockCT)
		inputMediaTypes := parseMediaTypes(strings.Join(inputCTValues, ","))
		if mediaTypesRefused(mockMediaTypes, inputMediaTypes) {
			return false
		}
	}
	var reqBodyType models.BodyType
	reqBodyTypeRead := false
	if !h.matchMockBodyType(m, input.body, &reqBodyType, &reqBodyTypeRead) {
		return false
	}
	absentNames := integrations.AbsentNamesFor(db)
	absentBucket := absentHeaderBucketFrom(ctx)
	absentVerdict := integrations.AbsentVerdictFor(db, m)
	host := liveHost(input)
	ok, _ := h.headersContainKeysWithAbsentCtx(ctx, m.Spec.HTTPReq.Header, input.header, headerNoise, m.Spec.Metadata, absentVerdict, absentNames, absentBucket, host)
	return ok
}

func (h *HTTP) emitRuleAOutsideNotice(mockDb integrations.MockMemDb, input *req, picked *models.Mock) {
	if pairsTracker := h.headerPreferencePairsFor(mockDb); pairsTracker != nil && h.Logger != nil {
		shapeKey := "outside_rule_a:" + noticeRouteKey(input, picked)
		if pairsTracker.EmitNoticeOnce(shapeKey) {
			h.Logger.Info("HTTP replay notice: outside-of-test call answered by non-consuming second look (reported once per call shape; values omitted)",
				zap.String("route", noticeRouteKey(input, picked)))
		}
	}
}

// selectOutsideRuleASecondLookFromStore gathers 3.13.23-visible HTTP mocks
// from db after a strict miss outside every open test (e.g. under
// KEPLOY_PROVEN=1) and runs selectOutsideRuleASecondLook without consuming
// any recording or moving any cursor.
func (h *HTTP) selectOutsideRuleASecondLookFromStore(
	ctx context.Context,
	input *req,
	live destination,
	db integrations.MockMemDb,
	n strictNoise,
	headerNoise map[string][]string,
	userBodyNoise map[string][]string,
	urlNoise []string,
	autoURLDynamic bool,
) *models.Mock {
	if db == nil || input == nil || input.url == nil || integrations.MockReplaySession(db) {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return nil
	}
	var raw []*models.Mock
	seen := make(map[string]struct{}, 32)
	addMock := func(m *models.Mock) {
		if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil || !hasHTTPResponseOrSpilled(m) || hasVariables(m) || isOpenAtStop(m) || isExpectContinueRefused(m) {
			return
		}
		if integrations.IsAppStartHidden(db, m) {
			return
		}
		if string(m.Spec.HTTPReq.Method) != input.method {
			return
		}
		if (provenswitch.On() || hasURLRedaction()) && mockHasRedactedURLSlot(m) {
			return
		}
		if m.Name != "" {
			if _, dup := seen[m.Name]; dup {
				return
			}
			seen[m.Name] = struct{}{}
		}
		raw = append(raw, m)
	}
	strictPoolOnly := integrations.ExactServing(db) && integrations.RecordedWindowScheduleOf(db) == nil
	if !strictPoolOnly {
		if pool, _, okOT := integrations.OutsideTestPool(db, models.HTTP); okOT {
			for _, m := range pool {
				addMock(m)
			}
		}
	}
	allowDiskStream := !integrations.ExactServing(db) || integrations.RecordedWindowScheduleOf(db) != nil
	if allowDiskStream || strictPoolOnly {
		if sess, err := db.GetSessionMocks(); err == nil {
			for _, m := range sess {
				addMock(m)
			}
		}
		if ptm, ok := db.(interface {
			GetPerTestMocksInWindow() ([]*models.Mock, error)
		}); ok {
			if pt, err := ptm.GetPerTestMocksInWindow(); err == nil {
				for _, m := range pt {
					addMock(m)
				}
			}
		}
	}
	laxCtx := withExactMatching(withOutsideTest(context.WithValue(ctx, storeKey{}, db), true), false)
	var cands []*models.Mock
	exactHit := false
	if len(raw) > 0 {
		var err error
		cands, err = h.SchemaMatch(laxCtx, input, raw, headerNoise, urlNoise, false)
		if err != nil {
			return nil
		}
		exactHit = len(cands) > 0
		if !exactHit && autoURLDynamic {
			cands, err = h.SchemaMatch(laxCtx, input, raw, headerNoise, urlNoise, true)
			if err != nil {
				return nil
			}
		}
	}
	// If resident pool/session candidates yielded no exact-path match
	// (including when 1+ other boot HTTP calls such as startup-1900001 are
	// staged while this exact path was recorded on disk), consult the indexed
	// disk store. When resident candidates already had a coarse match, query
	// ONLY exact path keys on disk so exact-path recordings are never skipped
	// and never trigger a coarse or full-store walk.
	exactOnlyDisk := len(cands) > 0 && !exactHit
	if (len(cands) == 0 || exactOnlyDisk) && allowDiskStream && !httpGapExactBodyDefinitelyAbsent(ctx, db, input, urlNoise, n.body.Empty()) {
		liveNorm := idKey(input.method, input.url.Path)
		liveExact := normalizeExactPath(input.url.Path)
		amzTarget := strings.Join(input.header.Values(amzTargetHeader), ",")
		skipCoarseGiant := exactOnlyDisk || (outsideReadCannotMatchDifferentPath(ctx, db, input, urlNoise) &&
			integrations.HasDeferredGiantCohort(db, models.HTTP, httpWindowCoarseKey(input.method, input.url.Path)))

		runDiskRange := func(rctx context.Context, visit func(name string, load func() (*models.Mock, error)) bool) (wholeDone bool, err error) {
			stoppedEarly := false
			wrapped := func(name string, load func() (*models.Mock, error)) bool {
				if !visit(name, load) {
					stoppedEarly = true
					return false
				}
				return true
			}
			var (
				usedIdx  bool
				rangeErr error
			)
			if len(urlNoise) == 0 && !httpCompareBypassFastPaths.Load() {
				diskKeys := RequestKeysOf(input.method, input.url.Path, amzTarget, false)
				if !exactOnlyDisk && autoURLDynamic && !skipCoarseGiant {
					if ck := CoarseRequestKeyOf(input.method, input.url.Path); ck != "" {
						diskKeys = append(diskKeys, ck)
					}
				}
				usedIdx, rangeErr = integrations.RangeRecordedSetByKeys(db, models.HTTP, diskKeys, wrapped)
			}
			if usedIdx || (exactOnlyDisk && len(urlNoise) == 0 && !httpCompareBypassFastPaths.Load()) {
				return true, rangeErr
			}
			if !stoppedEarly && rangeErr == nil && (rctx == nil || rctx.Err() == nil) {
				var whole bool
				whole, rangeErr = integrations.RangeRecordedSetForAppStart(db, models.HTTP, wrapped)
				if !stoppedEarly && rangeErr == nil && !whole && (rctx == nil || rctx.Err() == nil) {
					whole, rangeErr = integrations.RangeAllRecordedSet(db, wrapped)
				}
				return whole || stoppedEarly, rangeErr
			}
			return stoppedEarly, rangeErr
		}

		matchesShapeMock := func(m *models.Mock) bool {
			if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil || !hasHTTPResponseOrSpilled(m) || hasVariables(m) || isOpenAtStop(m) || isExpectContinueRefused(m) {
				return false
			}
			if integrations.IsAppStartHidden(db, m) {
				return false
			}
			if string(m.Spec.HTTPReq.Method) != input.method {
				return false
			}
			if (provenswitch.On() || hasURLRedaction()) && mockHasRedactedURLSlot(m) {
				return false
			}
			mp, okP := recordedURLPath(m.Spec.HTTPReq.URL)
			if !okP {
				return false
			}
			if autoURLDynamic && !skipCoarseGiant {
				return idKey(input.method, mp) == liveNorm
			}
			return normalizeExactPath(mp) == liveExact || (autoURLDynamic && idKey(input.method, mp) == liveNorm)
		}

		var (
			scanRes integrations.ShapeScanResult[*models.Mock]
			scanErr error
		)
		if !httpCompareBypassFastPaths.Load() {
			shapeStr := buildHTTPRuleASecondLookShapeKey(
				input.method,
				liveExact,
				liveNorm,
				amzTarget,
				autoURLDynamic,
				skipCoarseGiant,
				strictPoolOnly,
				provenswitch.On(),
				hasURLRedaction(),
				len(urlNoise) == 0,
			)
			scanRes, _, scanErr = integrations.RunSharedShapeScan[*models.Mock](
				ctx,
				db,
				integrations.ShapeScanKey{
					Kind:    models.HTTP,
					SubKind: httpShapeScanKindRuleASecondLk,
					Shape:   shapeStr,
				},
				httpShapeScanLimits(maxHTTPShapeScanCachedMocks),
				func(bctx context.Context, emit func(*models.Mock, int64) bool) error {
					scanSeen := make(map[string]struct{}, 64)
					warnedLoadErr := false
					hadLoadErr := false
					stoppedByCap := false
					wholeDone, rangeErr := runDiskRange(bctx, func(name string, load func() (*models.Mock, error)) bool {
						if bctx != nil && bctx.Err() != nil {
							return false
						}
						if name != "" {
							if _, dup := scanSeen[name]; dup {
								return true
							}
						}
						m, err := load()
						if err != nil {
							hadLoadErr = true
							if !warnedLoadErr && h.Logger != nil {
								warnedLoadErr = true
								h.Logger.Warn("failed loading recorded HTTP mock during outside second look; skipping",
									zap.String("mock", name), zap.Error(err))
							}
							return true
						}
						if !matchesShapeMock(m) {
							return true
						}
						if m.Name != "" {
							if _, dup := scanSeen[m.Name]; dup {
								return true
							}
							scanSeen[m.Name] = struct{}{}
						}
						if !emit(m, integrations.ApproxMockBytes(m)) {
							stoppedByCap = true
							return false
						}
						return true
					})
					if bctx != nil && bctx.Err() != nil {
						return bctx.Err()
					}
					if rangeErr != nil {
						return rangeErr
					}
					if hadLoadErr {
						return errIncompleteHTTPShapeScan
					}
					if !stoppedByCap && !wholeDone {
						return errNoHTTPDiskRecordedSet
					}
					return nil
				},
			)
		} else {
			// Bypass mode: stream directly without touching the shared cache.
			scanRes.Truncated = true
		}

		if ctx != nil && ctx.Err() != nil {
			return nil
		}
		if scanErr != nil {
			if !errors.Is(scanErr, errNoHTTPDiskRecordedSet) {
				noteHTTPStartHerdNonShareable(ctx)
			}
			if !errors.Is(scanErr, errIncompleteHTTPShapeScan) && !errors.Is(scanErr, errNoHTTPDiskRecordedSet) && h.Logger != nil {
				h.Logger.Warn("failed streaming recorded HTTP set during outside second look", zap.Error(scanErr))
			}
			// Fall back to direct bounded streaming so a transient load error
			// on one mock still lets healthy recordings answer without caching.
			scanRes.Truncated = true
		}

		// Merge resident raw + bounded disk head into one combined slice.
		// When truncated (>512 mocks or >4 MiB), acquire a concurrency-bounded
		// stream slot OUTSIDE RunSharedShapeScan (never nested) and gather the
		// remaining disk candidates so selectOutsideRuleASecondLook always runs
		// ONCE over the exact whole tier.
		if scanRes.Truncated {
			if ctx != nil && ctx.Err() != nil {
				return nil
			}
			releaseSlot, okSlot := acquireHTTPShapeStreamSlot(ctx, db)
			if !okSlot {
				return nil
			}
			defer releaseSlot()
		}

		addedDisk := false
		for _, m := range scanRes.Items {
			if m == nil {
				continue
			}
			if m.Name != "" {
				if _, dup := seen[m.Name]; dup {
					continue
				}
				seen[m.Name] = struct{}{}
			}
			raw = append(raw, m)
			addedDisk = true
		}

		if scanRes.Truncated && (ctx == nil || ctx.Err() == nil) {
			warnedStreamErr := false
			_, streamErr := runDiskRange(ctx, func(name string, load func() (*models.Mock, error)) bool {
				if ctx != nil && ctx.Err() != nil {
					return false
				}
				if name != "" {
					if _, dup := seen[name]; dup {
						return true
					}
				}
				m, err := load()
				if err != nil {
					if !warnedStreamErr && h.Logger != nil {
						warnedStreamErr = true
						h.Logger.Warn("failed loading recorded HTTP mock during truncated outside second look; skipping",
							zap.String("mock", name), zap.Error(err))
					}
					return true
				}
				if !matchesShapeMock(m) {
					return true
				}
				if m.Name != "" {
					if _, dup := seen[m.Name]; dup {
						return true
					}
					seen[m.Name] = struct{}{}
				}
				raw = append(raw, m)
				addedDisk = true
				return true
			})
			if ctx != nil && ctx.Err() != nil {
				return nil
			}
			if streamErr != nil && h.Logger != nil {
				h.Logger.Warn("failed streaming truncated recorded HTTP set during outside second look", zap.Error(streamErr))
			}
		}

		if addedDisk {
			var err error
			cands, err = h.SchemaMatch(laxCtx, input, raw, headerNoise, urlNoise, false)
			if err != nil {
				return nil
			}
			if len(cands) == 0 && autoURLDynamic {
				cands, err = h.SchemaMatch(laxCtx, input, raw, headerNoise, urlNoise, true)
				if err != nil {
					return nil
				}
			}
		}
	}
	if len(raw) == 0 {
		return nil
	}
	// If SchemaMatch found no dated/id match (e.g. a dated path with empty clock
	// or extra query param drift), still allow exact check via empty cands.
	if len(cands) == 0 {
		// Include same-path (exact or dated/id-normalized) candidates ONLY when
		// they still pass released SchemaMatch content-type, body-type, and
		// header-presence checks (so query-value drift and dated paths still
		// reach the second look while missing headers or wrong content-types
		// always miss just as released SchemaMatch does).
		liveNorm := idKey(input.method, input.url.Path)
		liveExact := normalizeExactPath(input.url.Path)
		for _, m := range raw {
			if !h.outsideCandidateMatchesReleasedHeadersAndType(laxCtx, input, m, db, headerNoise) {
				continue
			}
			if mp, okP := recordedURLPath(m.Spec.HTTPReq.URL); okP {
				if normalizeExactPath(mp) == liveExact || (autoURLDynamic && idKey(input.method, mp) == liveNorm) {
					cands = append(cands, m)
				}
			}
		}
	}
	_ = dynamicval.VerdictAppMinted
	_ = time.Now
	return h.selectOutsideRuleASecondLook(laxCtx, input, live, db, n, cands, userBodyNoise)
}
