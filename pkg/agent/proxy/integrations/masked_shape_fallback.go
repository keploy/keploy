package integrations

import (
	"net/url"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

const maxMaskedFallbackFieldDistinct = 65536

// DeliveredFakesReader is an optional MockMemDb capability exposing the bounded
// set of fake personal-data values delivered to the currently open test by
// masked dependency answers. Every MockMemDb wrapper that forwards matching
// queries (heldScope, scopedMockDb) must forward it using its own test/worker
// scope so concurrent workers never observe each other's delivered fakes.
type DeliveredFakesReader interface {
	DeliveredPIIMaskedFakes() *mocknoise.DeliveredFakes
}

// DeliveredPIIMaskedFakes returns the open test's DeliveredFakes tracker, or
// nil when db does not expose one or no masked answer has been delivered to
// this test/worker scope.
func DeliveredPIIMaskedFakes(db MockMemDb) *mocknoise.DeliveredFakes {
	if db == nil {
		return nil
	}
	r, ok := db.(DeliveredFakesReader)
	if !ok {
		return nil
	}
	df := r.DeliveredPIIMaskedFakes()
	if df == nil || !df.HasAny() {
		return nil
	}
	return df
}

// ClearIDEntry represents a single (field, value) clear-text scalar extracted
// from a request (including array elements under canonical "[]" field keys).
type ClearIDEntry struct {
	Field string
	Value string
}

// SelectOwnMaskedShapeFallbackWithLookup implements the bounded masked-answer
// fallback after exact matching and delivered-fake diff matching miss, using an
// O(1) caller-supplied lookup function (such as a singleflight-shared set index)
// to test whether a clear-text value appears in this call shape:
//   - Runs ONLY inside an open test (never outside tests) and ONLY when at
//     least one masked answer has already been delivered to THIS test scope.
//   - Considers ONLY ownUnusedInOrder (the open test's own not-yet-used
//     recordings of the same call shape, in recorded order). Never returns a
//     recording belonging to another test or an already-used recording.
//   - Clear-text ID guard (no hardcoded field-name list):
//     1. For every non-empty (field, val) in liveClearIDs that is NOT itself a
//     delivered fake, if isRecordedInShape(field, val) is true (including on
//     another test's recording), then ONLY an own unused recording carrying
//     that exact (field, val) may be selected (literal-equal rows first, in
//     recorded order); otherwise the call is refused.
//     2. For a clear-text value recorded nowhere at its field in this shape
//     (isRecordedInShape == false) that is neither a delivered fake nor a
//     cut/derived fragment of one (IsDerivedFromLiveFake): if the shape's
//     recorded values at that field repeat across recordings AND have two or
//     more distinct values (for example [A, A, B] or two repeating pods
//     [pod-1, pod-1, pod-2, pod-2]), refuse BEFORE any row is taken. When
//     every recording carries a different value (no repeats) or all
//     recordings share one single value, allow as before.
func SelectOwnMaskedShapeFallbackWithLookup(
	db MockMemDb,
	liveClearIDs []ClearIDEntry,
	ownUnusedInOrder []*models.Mock,
	isRecordedInShape func(field, val string) bool,
	extractClearIDs func(*models.Mock) []ClearIDEntry,
) (*models.Mock, bool) {
	return SelectOwnMaskedShapeFallbackWithJudge(
		db,
		liveClearIDs,
		ownUnusedInOrder,
		isRecordedInShape,
		extractClearIDs,
		nil,
	)
}

// SelectOwnMaskedShapeFallbackWithJudge is like
// SelectOwnMaskedShapeFallbackWithLookup and accepts an optional protocol
// judge callback (defaulting to exact equality when nil).
// A live value recorded in this shape (isRecordedInShape == true) prefers a
// literal-equal candidate first (in recorded order), falling back to a
// candidate where judge explicitly rules the pair VerdictAppMinted only when
// no literal-equal candidate exists.
func SelectOwnMaskedShapeFallbackWithJudge(
	db MockMemDb,
	liveClearIDs []ClearIDEntry,
	ownUnusedInOrder []*models.Mock,
	isRecordedInShape func(field, val string) bool,
	extractClearIDs func(*models.Mock) []ClearIDEntry,
	judge func(field, recVal, liveVal string) dynamicval.Verdict,
) (*models.Mock, bool) {
	return selectOwnMaskedShapeFallback(
		db,
		liveClearIDs,
		ownUnusedInOrder,
		nil,
		isRecordedInShape,
		extractClearIDs,
		judge,
	)
}

func selectOwnMaskedShapeFallback(
	db MockMemDb,
	liveClearIDs []ClearIDEntry,
	ownUnusedInOrder []*models.Mock,
	shapeHintMocks []*models.Mock,
	isRecordedInShape func(field, val string) bool,
	extractClearIDs func(*models.Mock) []ClearIDEntry,
	judge func(field, recVal, liveVal string) dynamicval.Verdict,
) (*models.Mock, bool) {
	fakes := DeliveredPIIMaskedFakes(db)
	if fakes == nil || len(ownUnusedInOrder) == 0 {
		return nil, false
	}
	if IsOutsideTest(db) {
		return nil, false
	}

	var required []ClearIDEntry
	var unrecorded []ClearIDEntry
	if len(liveClearIDs) > 0 && isRecordedInShape != nil {
		for _, e := range liveClearIDs {
			if e.Field == "" || e.Value == "" {
				continue
			}
			if fakes.ContainsLiveFake(e.Value) {
				continue
			}
			if isRecordedInShape(e.Field, e.Value) {
				required = append(required, e)
			} else {
				unrecorded = append(unrecorded, e)
			}
		}
	}

	if len(unrecorded) > 0 && extractClearIDs != nil {
		if hasRefusedUnrecordedClearValue(
			db,
			fakes,
			liveClearIDs,
			unrecorded,
			ownUnusedInOrder,
			shapeHintMocks,
			extractClearIDs,
		) {
			return nil, false
		}
	}

	var judgeFallback *models.Mock
	for _, cand := range ownUnusedInOrder {
		if cand == nil {
			continue
		}
		// Never select a start-up, outside-every-test, foreign-test, or
		// already-used recording: only the open test's own unused recordings
		// are eligible, each at most once.
		if IsOutsideEveryTestRecording(db, cand) || MappedToOtherTest(db, cand.Name) {
			continue
		}
		if o, ok := db.(TestOwner); ok && !o.OwnedByOpenTest(cand) {
			continue
		}
		if IsRecordingUsed(db, cand) {
			continue
		}
		if len(required) == 0 || extractClearIDs == nil {
			return cand, true
		}
		recEntries := extractClearIDs(cand)
		literalOK, judgeOK := clearIDEntriesMatchAll(recEntries, required, judge)
		if literalOK {
			return cand, true
		}
		if judgeOK && judgeFallback == nil {
			judgeFallback = cand
		}
	}
	if judgeFallback != nil {
		return judgeFallback, true
	}
	return nil, false
}

type maskedFieldRepeatStats struct {
	seen      map[string]uint8
	distinct  int
	hasRepeat bool
}

func (s *maskedFieldRepeatStats) isMultiRepeating() bool {
	return s.hasRepeat && s.distinct >= 2
}

// hasRefusedUnrecordedClearValue reports whether any live clear-text entry in
// unrecorded (recorded nowhere at its field in this shape and not derived from
// a delivered fake) targets a field whose recorded values in this shape both
// repeat across recordings and contain two or more distinct values.
func hasRefusedUnrecordedClearValue(
	db MockMemDb,
	fakes *mocknoise.DeliveredFakes,
	liveClearIDs []ClearIDEntry,
	unrecorded []ClearIDEntry,
	ownUnusedInOrder []*models.Mock,
	shapeHintMocks []*models.Mock,
	extractClearIDs func(*models.Mock) []ClearIDEntry,
) bool {
	var checkFields map[string]struct{}
	for _, e := range unrecorded {
		if fakes.IsDerivedFromLiveFake(e.Value) {
			continue
		}
		if checkFields == nil {
			checkFields = make(map[string]struct{}, len(unrecorded))
		}
		checkFields[e.Field] = struct{}{}
	}
	if len(checkFields) == 0 {
		return false
	}

	stats := make(map[string]*maskedFieldRepeatStats, len(checkFields))
	visitedPtr := make(map[*models.Mock]struct{}, len(ownUnusedInOrder)+len(shapeHintMocks))
	visitedName := make(map[string]struct{}, len(ownUnusedInOrder)+len(shapeHintMocks))
	shapeFields := make(map[string]struct{}, len(liveClearIDs)+4)
	for _, e := range liveClearIDs {
		if e.Field != "" {
			shapeFields[e.Field] = struct{}{}
		}
	}

	markVisited := func(m *models.Mock) bool {
		if m == nil {
			return false
		}
		if _, dup := visitedPtr[m]; dup {
			return false
		}
		if m.Name != "" {
			if _, dup := visitedName[m.Name]; dup {
				return false
			}
			visitedName[m.Name] = struct{}{}
		}
		visitedPtr[m] = struct{}{}
		return true
	}

	addEntries := func(entries []ClearIDEntry, recordShapeFields bool) bool {
		if len(entries) == 0 {
			return false
		}
		// Deduplicate (field, value) within a single recording so duplicate
		// elements in one list field do not count as a cross-recording repeat.
		var smallSeen [8]ClearIDEntry
		smallN := 0
		var largeSeen map[ClearIDEntry]struct{}
		for _, e := range entries {
			if e.Field == "" || e.Value == "" {
				continue
			}
			if recordShapeFields {
				shapeFields[e.Field] = struct{}{}
			}
			if _, want := checkFields[e.Field]; !want {
				continue
			}
			if largeSeen != nil {
				if _, dup := largeSeen[e]; dup {
					continue
				}
				largeSeen[e] = struct{}{}
			} else {
				dup := false
				for i := 0; i < smallN; i++ {
					if smallSeen[i] == e {
						dup = true
						break
					}
				}
				if dup {
					continue
				}
				if smallN < len(smallSeen) {
					smallSeen[smallN] = e
					smallN++
				} else {
					largeSeen = make(map[ClearIDEntry]struct{}, 16)
					for i := 0; i < smallN; i++ {
						largeSeen[smallSeen[i]] = struct{}{}
					}
					largeSeen[e] = struct{}{}
				}
			}

			st := stats[e.Field]
			if st == nil {
				st = &maskedFieldRepeatStats{seen: make(map[string]uint8, 4)}
				stats[e.Field] = st
			}
			switch st.seen[e.Value] {
			case 0:
				if len(st.seen) < maxMaskedFallbackFieldDistinct {
					st.seen[e.Value] = 1
					st.distinct++
				}
			case 1:
				st.seen[e.Value] = 2
				st.hasRepeat = true
			}
			if st.isMultiRepeating() {
				return true
			}
		}
		return false
	}

	// 1. Inspect all own recordings in ownUnusedInOrder (including already-used
	// own recordings when callers did not pre-filter them, but never start-up,
	// outside-every-test, or foreign-test recordings).
	var sample *models.Mock
	for _, m := range ownUnusedInOrder {
		if m == nil {
			continue
		}
		if IsOutsideEveryTestRecording(db, m) || MappedToOtherTest(db, m.Name) {
			continue
		}
		if o, ok := db.(TestOwner); ok && !o.OwnedByOpenTest(m) {
			continue
		}
		if sample == nil {
			sample = m
		}
		if !markVisited(m) {
			continue
		}
		if addEntries(extractClearIDs(m), true) {
			return true
		}
	}

	// 2. Inspect caller-supplied allShapeMocks when provided (SelectOwnMaskedShapeFallback).
	for _, m := range shapeHintMocks {
		if m == nil || IsOutsideEveryTestRecording(db, m) {
			continue
		}
		if !markVisited(m) {
			continue
		}
		if addEntries(extractClearIDs(m), true) {
			return true
		}
	}

	// 3. When protocol callers pre-filter ownUnusedInOrder to omit already-used
	// recordings (e.g. C between or C last after A1/A2 were consumed), recover
	// the open test's already-used recordings of the same shape from
	// OwnedRecordings without polluting from other shapes (such as a spent GET).
	if sample != nil {
		if ol, ok := db.(OwnedLister); ok {
			if _, owned, hasOwned := ol.OwnedRecordings(); hasOwned && len(owned) > 0 {
				for _, m := range owned {
					if m == nil {
						continue
					}
					if _, dup := visitedPtr[m]; dup {
						continue
					}
					if m.Name != "" {
						if _, dup := visitedName[m.Name]; dup {
							continue
						}
					}
					if IsOutsideEveryTestRecording(db, m) || MappedToOtherTest(db, m.Name) {
						continue
					}
					if !IsRecordingUsed(db, m) {
						continue
					}
					if !sameMaskedFallbackShapeMeta(sample, m) {
						continue
					}
					entries := extractClearIDs(m)
					if !entriesMatchMaskedShapeFields(entries, shapeFields, checkFields) {
						continue
					}
					if !markVisited(m) {
						continue
					}
					if addEntries(entries, false) {
						return true
					}
				}
			}
		}
	}

	return false
}

func sameMaskedFallbackShapeMeta(sample, cand *models.Mock) bool {
	if sample == nil || cand == nil {
		return false
	}
	if sample.Kind != cand.Kind {
		return false
	}
	for _, k := range [...]string{"operation", "type", "table", "topic", "queue", "collection"} {
		sv := sample.Spec.Metadata[k]
		cv := cand.Spec.Metadata[k]
		if sv != "" && cv != "" && sv != cv {
			return false
		}
	}
	if sample.Spec.HTTPReq != nil || cand.Spec.HTTPReq != nil {
		if sample.Spec.HTTPReq == nil || cand.Spec.HTTPReq == nil {
			return false
		}
		if sample.Spec.HTTPReq.Method != cand.Spec.HTTPReq.Method {
			return false
		}
		if !httpURLShapeCompatible(sample.Spec.HTTPReq.URL, cand.Spec.HTTPReq.URL) {
			return false
		}
	}
	if sample.Spec.HTTP2Req != nil || cand.Spec.HTTP2Req != nil {
		if sample.Spec.HTTP2Req == nil || cand.Spec.HTTP2Req == nil {
			return false
		}
		if sample.Spec.HTTP2Req.Method != cand.Spec.HTTP2Req.Method {
			return false
		}
		if !httpURLShapeCompatible(sample.Spec.HTTP2Req.URL, cand.Spec.HTTP2Req.URL) {
			return false
		}
	}
	if sample.Spec.GRPCReq != nil || cand.Spec.GRPCReq != nil {
		if sample.Spec.GRPCReq == nil || cand.Spec.GRPCReq == nil {
			return false
		}
		if sample.Spec.GRPCReq.Headers.PseudoHeaders[":path"] != cand.Spec.GRPCReq.Headers.PseudoHeaders[":path"] {
			return false
		}
	}
	if sample.Spec.PostgresV3 != nil || cand.Spec.PostgresV3 != nil {
		if sample.Spec.PostgresV3 == nil || cand.Spec.PostgresV3 == nil {
			return false
		}
		if sample.Spec.PostgresV3.Type != cand.Spec.PostgresV3.Type {
			return false
		}
	}
	if len(sample.Spec.GenericRequests) != len(cand.Spec.GenericRequests) {
		return false
	}
	if len(sample.Spec.GenericRequests) > 0 {
		sv := genericFirstTextVerb(sample.Spec.GenericRequests[0])
		cv := genericFirstTextVerb(cand.Spec.GenericRequests[0])
		if sv != "" && cv != "" && sv != cv {
			return false
		}
	}
	if len(sample.Spec.MySQLRequests) != len(cand.Spec.MySQLRequests) {
		return false
	}
	if len(sample.Spec.MongoRequests) != len(cand.Spec.MongoRequests) {
		return false
	}
	if len(sample.Spec.PostgresRequestsV2) != len(cand.Spec.PostgresRequestsV2) {
		return false
	}
	return true
}

func httpURLShapeCompatible(a, b string) bool {
	if a == b {
		return true
	}
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA == nil && errB == nil {
		if ua.Host != "" && ub.Host != "" && !strings.EqualFold(ua.Host, ub.Host) {
			return false
		}
	}
	return httpPathSegmentCount(a) == httpPathSegmentCount(b)
}

func httpPathSegmentCount(rawURL string) int {
	if rawURL == "" {
		return 0
	}
	path := rawURL
	if u, err := url.Parse(rawURL); err == nil && u.Path != "" {
		path = u.Path
	} else if idx := strings.IndexByte(path, '?'); idx >= 0 {
		path = path[:idx]
	}
	count := 0
	for _, seg := range strings.Split(path, "/") {
		if seg != "" {
			count++
		}
	}
	return count
}

func genericFirstTextVerb(p models.Payload) string {
	if len(p.Message) == 0 {
		return ""
	}
	m := p.Message[0]
	if strings.EqualFold(m.Type, "base64") || strings.EqualFold(m.Type, "binary") {
		return ""
	}
	trimmed := strings.TrimSpace(m.Data)
	if trimmed == "" || trimmed[0] == '{' || trimmed[0] == '[' {
		return ""
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

func entriesMatchMaskedShapeFields(
	entries []ClearIDEntry,
	shapeFields map[string]struct{},
	checkFields map[string]struct{},
) bool {
	if len(entries) == 0 || len(shapeFields) == 0 {
		return false
	}
	hasCheckField := false
	for _, e := range entries {
		if e.Field == "" || e.Value == "" {
			continue
		}
		if _, ok := shapeFields[e.Field]; !ok {
			return false
		}
		if _, ok := checkFields[e.Field]; ok {
			hasCheckField = true
		}
	}
	return hasCheckField
}

func clearIDEntriesMatchAll(
	have []ClearIDEntry,
	required []ClearIDEntry,
	judge func(field, recVal, liveVal string) dynamicval.Verdict,
) (literalOK, judgeOK bool) {
	literalOK = true
	judgeOK = true
	for _, want := range required {
		lit, jdg := clearIDEntriesMatchOne(have, want, judge)
		if !lit {
			literalOK = false
		}
		if !jdg {
			judgeOK = false
		}
		if !literalOK && !judgeOK {
			return false, false
		}
	}
	return literalOK, judgeOK
}

func clearIDEntriesMatchOne(
	have []ClearIDEntry,
	want ClearIDEntry,
	judge func(field, recVal, liveVal string) dynamicval.Verdict,
) (literalOK, judgeOK bool) {
	if len(have) == 0 {
		return false, false
	}
	for _, h := range have {
		if h.Field != want.Field {
			continue
		}
		if h.Value == want.Value {
			return true, true
		}
		// Only allow an explicitly non-Different protocol judge override when
		// the caller supplied one; by default a value recorded in this shape
		// (e.g. another customer's recorded ID or UUID) requires exact equality.
		if judge != nil && judge(want.Field, h.Value, want.Value) == dynamicval.VerdictAppMinted {
			judgeOK = true
		}
	}
	return false, judgeOK
}

// SelectOwnMaskedShapeFallback is the convenience wrapper over
// SelectOwnMaskedShapeFallbackWithLookup for callers holding a small in-memory
// slice of allShapeMocks. Each mock in allShapeMocks is extracted once (never
// per field).
func SelectOwnMaskedShapeFallback(
	db MockMemDb,
	liveClearIDs map[string]string,
	ownUnusedInOrder []*models.Mock,
	allShapeMocks []*models.Mock,
	extractClearIDs func(*models.Mock) map[string]string,
) (*models.Mock, bool) {
	if len(ownUnusedInOrder) == 0 {
		return nil, false
	}
	liveList := make([]ClearIDEntry, 0, len(liveClearIDs))
	for k, v := range liveClearIDs {
		liveList = append(liveList, ClearIDEntry{Field: k, Value: v})
	}
	var recorded map[ClearIDEntry]struct{}
	if len(liveList) > 0 && extractClearIDs != nil && len(allShapeMocks) > 0 {
		recorded = make(map[ClearIDEntry]struct{}, len(allShapeMocks)*2)
		for _, m := range allShapeMocks {
			if m == nil {
				continue
			}
			for k, v := range extractClearIDs(m) {
				if k != "" && v != "" {
					recorded[ClearIDEntry{Field: k, Value: v}] = struct{}{}
				}
			}
		}
	}
	lookup := func(field, val string) bool {
		if len(recorded) == 0 {
			return false
		}
		_, ok := recorded[ClearIDEntry{Field: field, Value: val}]
		return ok
	}
	extractList := func(m *models.Mock) []ClearIDEntry {
		if extractClearIDs == nil {
			return nil
		}
		kv := extractClearIDs(m)
		out := make([]ClearIDEntry, 0, len(kv))
		for k, v := range kv {
			out = append(out, ClearIDEntry{Field: k, Value: v})
		}
		return out
	}
	return selectOwnMaskedShapeFallback(db, liveList, ownUnusedInOrder, allShapeMocks, lookup, extractList, nil)
}
