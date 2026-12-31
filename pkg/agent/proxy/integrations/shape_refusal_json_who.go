package integrations

import (
	"bytes"
	"encoding/json"
	"io"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/authid"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

const (
	defaultJSONWHOMaxPlaceBytes      = 4096
	defaultJSONWHOMaxValuesPerPlace  = 64
	defaultJSONWHOMaxDepth           = 64
	defaultJSONWHOMaxBodyBytes       = 4 << 20
	defaultJSONWHOMaxUniquePathMarks = 256
	defaultJSONWHOMaxPathBytes       = 2048
	defaultJSONWHOMaxTokens          = 32768
	defaultJSONWHOMaxNULFragments    = 64
	defaultJSONWHOMaxTotalKeys       = 4096
	defaultJSONWHOMaxUniquePlaces    = 2048
	defaultJSONWHOMaxInnerWalkDepth  = 2
	defaultJSONWHOMaxPIIEntries      = 128
	defaultJSONWHOMaxPairFields      = 8
)

// JSONWHOExtractOptions configures ExtractJSONWHOPlaces: the single shared
// linear JSON WHO-place extractor beside ShapeRefusalIndex.
//
// Parsers with JSON bodies only supply the body bytes and optional
// prefix/marks/matcher; they do not implement their own JSON walkers.
//
// Caller contract: never pass live-extracted MarkedFields from redacted
// placeholders (e.g. a live call sending {"email":"[REDACTED]"}) as
// extraMarkedFields into ShapeRefusalIndex.Query; MarkedFields from a live
// call should only reflect explicit user/recording noise configuration.
type JSONWHOExtractOptions struct {
	// PathPrefix is prepended to extracted field paths (for example "body" ->
	// "body.email", "body.1" -> "body.1.matrix[][]"). Empty yields root paths
	// ("email", "matrix[][]").
	PathPrefix string

	// MockKind is an optional protocol kind (for example models.Kind("Memcached")
	// or future kinds like models.Kind("ClickHouse")) recognized as a valid
	// whole-body label / protocol prefix in PIIFieldsRaw.
	MockKind models.Kind

	// PlaceMatcher is an optional *mocknoise.RequestPlaceMatcher for a
	// recording. If PlaceMatcher.IsWholeRequestUnclear() is true, extraction
	// returns Complete=false (UNKNOWN). Non-WHO places matched by PlaceMatcher
	// are added to MarkedFields rather than emitted as clear keys.
	PlaceMatcher *mocknoise.RequestPlaceMatcher

	// PIIFieldsRaw is optional raw keployPIIFields metadata (for example
	// "email: body.email, phone: items[].phone", or whole-body protocol labels
	// such as "email: zookeeper", "email: memcached", "email: couchbase",
	// "email: generic", "email: request.body.MessageBody", or
	// "email: aerospike.meta.raw_body" where the WHO place lives inside the
	// JSON body). Truncated entries ("and more", "and 3 more", "...", "\u2026",
	// "a field"), wildcards ("*", "body.*"), bare kindless whole-body labels
	// ("body", "memcached"), generic catch-all whole-body kinds ("pii",
	// "custom", "secret"), or malformed empty-kind entries (": email") fail
	// closed with Complete=false.
	PIIFieldsRaw string

	// MarkedFields is an optional set of explicit noise/marked field paths
	// (such as user noise or Spec.ReqBodyNoise), matched via
	// mocknoise.MaybeSamePlace.
	MarkedFields map[string]struct{}

	// IncludePlainNonWHO, when true, also emits clear non-WHO scalar keys
	// (Who: false) in addition to WHO keys (Who: true).
	IncludePlainNonWHO bool

	// TreatPIIMaskedWHOAsMarked, when true, records WHO places matched by
	// PlaceMatcher.IsPlaceMasked in MarkedFields instead of Keys. When false
	// (default), non-placeholder WHO values are emitted with Who: true while
	// redacted placeholders ("[REDACTED]", "KEPLOY_REDACTED", "***", "XXX",
	// "###", etc.) are always placed in MarkedFields.
	TreatPIIMaskedWHOAsMarked bool

	// PreserveArrayRepeats, when true, retains duplicate values in repeated
	// "[]" JSON array places in encounter order instead of collapsing them by
	// (placePath, value), preserving array element order and multiplicity.
	PreserveArrayRepeats bool

	// MaxPlaceBytes caps one individual scalar value or field name (default
	// 4096). Exceeding it on a plain WHO scalar marks ONLY that place in
	// MarkedFields and never poisons neighbouring places; exceeding it on an
	// object key or unreadable/JSON text fails closed via leftOut
	// (Complete=false).
	MaxPlaceBytes int

	// MaxValuesPerPlace caps distinct values collected for ONE field path
	// (default 64). Exceeding it marks ONLY that path in MarkedFields and drops
	// only that path's keys, never poisoning neighbours.
	MaxValuesPerPlace int

	// MaxDepth caps JSON container nesting depth (default 64). Exceeding it
	// calls leftOut (Complete=false).
	MaxDepth int

	// MaxBodyBytes caps total JSON input length (default 4 MiB). Exceeding it
	// calls leftOut (Complete=false).
	MaxBodyBytes int
}

// JSONWHOExtractResult holds the extracted WHO places, per-place marks, and
// whether the entire JSON body was validly walked. Whenever Complete is false,
// callers MUST fail closed to UNKNOWN (Undecided) and never refuse.
type JSONWHOExtractResult struct {
	Keys         []ShapeRefusalKey
	MarkedFields []string
	Complete     bool
}

// ExtractJSONWHOPlaces performs ONE linear streaming walk over raw JSON bytes
// (objects, root arrays, 1D/2D/ND arrays, strings, json.Number, booleans,
// nulls, and NUL-separated JSON fragments) and returns canonical WHO places,
// per-place MarkedFields, and Complete.
//
// Two principles govern extraction:
//  1. One path matcher: every mark, PII entry, and place is matched through
//     mocknoise.MaybeSamePlace so protobuf numeric tags and array indices are
//     handled identically without sibling poisoning.
//  2. One way out: Complete stays true only when every leaf was inspected.
//     Any limit, unreadable input, or ambiguous filter conflict goes through
//     w.leftOut(reason), which sets Complete=false (UNKNOWN, never refusal).
func ExtractJSONWHOPlaces(raw []byte, opts JSONWHOExtractOptions) JSONWHOExtractResult {
	maxPlaceBytes := opts.MaxPlaceBytes
	if maxPlaceBytes <= 0 {
		maxPlaceBytes = defaultJSONWHOMaxPlaceBytes
	}
	maxValuesPerPlace := opts.MaxValuesPerPlace
	if maxValuesPerPlace <= 0 {
		maxValuesPerPlace = defaultJSONWHOMaxValuesPerPlace
	}
	maxDepth := opts.MaxDepth
	if maxDepth <= 0 {
		maxDepth = defaultJSONWHOMaxDepth
	}
	maxBodyBytes := opts.MaxBodyBytes
	if maxBodyBytes <= 0 {
		maxBodyBytes = defaultJSONWHOMaxBodyBytes
	}

	normPrefix := normalizeJSONWHOPrefix(opts.PathPrefix)
	w := &jsonWHOWalker{
		opts:              opts,
		normPrefix:        normPrefix,
		maxPlaceBytes:     maxPlaceBytes,
		maxValuesPerPlace: maxValuesPerPlace,
		maxDepth:          maxDepth,
		maxBodyBytes:      maxBodyBytes,
		markedSet:         make(map[string]struct{}, 4),
		placeValCount:     make(map[string]int, 8),
		seenKeyVals:       make(map[[16]byte]struct{}, 16),
	}

	if opts.PlaceMatcher != nil && opts.PlaceMatcher.IsWholeRequestUnclear() {
		w.leftOut("whole_request_unclear")
		return w.finish()
	}
	extraKind := strings.ToLower(strings.TrimSpace(string(opts.MockKind)))
	piiEntries, _, piiBad := parseJSONWHOPIIFields(opts.PIIFieldsRaw, extraKind)
	if piiBad {
		w.leftOut("pii_fields_unclear")
		return w.finish()
	}
	w.piiEntries = piiEntries

	if len(raw) == 0 || len(raw) > maxBodyBytes || !utf8.Valid(raw) {
		w.leftOut("unreadable_body")
		return w.finish()
	}
	if len(normPrefix) > defaultJSONWHOMaxPathBytes {
		w.leftOut("max_path_bytes")
		return w.finish()
	}
	if len(opts.MarkedFields) > 0 {
		w.normMarked = make([]string, 0, len(opts.MarkedFields))
		for k := range opts.MarkedFields {
			if nk := normalizeShapeRefusalField(k); nk != "" {
				w.normMarked = append(w.normMarked, nk)
			}
		}
	}

	if bytes.IndexByte(raw, 0) >= 0 {
		rest := raw
		frags := 0
		parsedAny := false
		for {
			var part []byte
			if idx := bytes.IndexByte(rest, 0); idx >= 0 {
				part = rest[:idx]
				rest = rest[idx+1:]
			} else {
				part = rest
				rest = nil
			}
			trimmed := bytes.TrimSpace(part)
			if len(trimmed) > 0 {
				frags++
				if frags > defaultJSONWHOMaxNULFragments {
					w.leftOut("max_nul_fragments")
					return w.finish()
				}
				fragCount, ok := countRawJSONValues(trimmed, w.maxDepth, defaultJSONWHOMaxTokens)
				if !ok {
					w.leftOut("uncountable_json")
					return w.finish()
				}
				w.countedValues += fragCount
				w.walkFragment(trimmed, normPrefix, 0)
				if w.incomplete {
					return w.finish()
				}
				parsedAny = true
			}
			if rest == nil {
				break
			}
		}
		if !parsedAny {
			w.leftOut("empty_nul_body")
			return w.finish()
		}
	} else {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 {
			w.leftOut("empty_body")
			return w.finish()
		}
		rawCount, ok := countRawJSONValues(trimmed, w.maxDepth, defaultJSONWHOMaxTokens)
		if !ok {
			w.leftOut("uncountable_json")
			return w.finish()
		}
		w.countedValues += rawCount
		w.walkFragment(trimmed, normPrefix, 0)
	}
	if !w.incomplete {
		w.countedOK = true
	}

	return w.finish()
}

// countRawJSONValues independently counts every scalar value (string, number,
// bool, null) in a single valid JSON container (object or array). Any syntax
// error, non-container root, trailing token, or depth/token cap returns false.
func countRawJSONValues(trimmed []byte, maxDepth, maxTokens int) (int, bool) {
	if len(trimmed) < 2 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return 0, false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	type countFrame struct {
		isArray   bool
		expectKey bool
	}
	stack := make([]countFrame, 0, 8)
	rootDone := false
	tokens := 0
	values := 0
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			if !rootDone || len(stack) != 0 {
				return 0, false
			}
			return values, true
		}
		if err != nil {
			return 0, false
		}
		tokens++
		if tokens > maxTokens || rootDone {
			return 0, false
		}
		switch tv := tok.(type) {
		case json.Delim:
			switch tv {
			case '{':
				if len(stack) >= maxDepth {
					return 0, false
				}
				if len(stack) > 0 && !stack[len(stack)-1].isArray {
					if stack[len(stack)-1].expectKey {
						return 0, false
					}
					stack[len(stack)-1].expectKey = true
				}
				stack = append(stack, countFrame{isArray: false, expectKey: true})
			case '[':
				if len(stack) >= maxDepth {
					return 0, false
				}
				if len(stack) > 0 && !stack[len(stack)-1].isArray {
					if stack[len(stack)-1].expectKey {
						return 0, false
					}
					stack[len(stack)-1].expectKey = true
				}
				stack = append(stack, countFrame{isArray: true})
			case '}':
				if len(stack) == 0 || stack[len(stack)-1].isArray || !stack[len(stack)-1].expectKey {
					return 0, false
				}
				stack = stack[:len(stack)-1]
				if len(stack) == 0 {
					rootDone = true
				}
			case ']':
				if len(stack) == 0 || !stack[len(stack)-1].isArray {
					return 0, false
				}
				stack = stack[:len(stack)-1]
				if len(stack) == 0 {
					rootDone = true
				}
			default:
				return 0, false
			}
		default:
			if len(stack) == 0 {
				return 0, false
			}
			top := &stack[len(stack)-1]
			if !top.isArray && top.expectKey {
				if _, ok := tv.(string); !ok {
					return 0, false
				}
				top.expectKey = false
				continue
			}
			if !top.isArray {
				top.expectKey = true
			}
			values++
		}
	}
}

func skipLeadingASCIIWhitespace(s string) string {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
		i++
	}
	return s[i:]
}

type jsonWHOFrame struct {
	isArray         bool
	isPairValueArr  bool
	basePath        string
	parentIsWHO     bool
	parentDotted    bool
	expectKey       bool
	curKey          string
	curPath         string
	curKeyIsWHO     bool
	curDotted       bool
	pairFields      []string
	pairVals        []string
	pairSawScalar   bool
	pairSawArray    bool
	pairSawNull     bool
	pairHasEmptyVal bool
	pairValOver     bool
	pairValMarked   bool
	pairFieldMarked bool
	pairSawVal      bool
}

type jsonWHOWalker struct {
	opts              JSONWHOExtractOptions
	normPrefix        string
	normMarked        []string
	piiEntries        []string
	maxPlaceBytes     int
	maxValuesPerPlace int
	maxDepth          int
	maxBodyBytes      int

	tokens        int
	countedValues int
	placedValues  int
	countedOK     bool
	incomplete    bool
	leftOutReason string
	keys          []ShapeRefusalKey
	markedSet     map[string]struct{}
	placeValCount map[string]int
	placeOverflow map[string]struct{}
	seenKeyVals   map[[16]byte]struct{}
}

// leftOut is the single exit whenever any leaf could not be inspected or any
// structural/ambiguity limit was hit: it sets Complete=false (UNKNOWN).
func (w *jsonWHOWalker) leftOut(reason string) {
	if !w.incomplete {
		w.incomplete = true
		w.leftOutReason = reason
	}
}

func (w *jsonWHOWalker) addMark(path string, dotted bool) {
	if path == "" || w.incomplete {
		return
	}
	if dotted || strings.Contains(path, "*") {
		w.leftOut("dotted_or_wildcard_mark")
		return
	}
	if _, ok := w.markedSet[path]; ok {
		return
	}
	if len(w.markedSet) >= defaultJSONWHOMaxUniquePathMarks {
		// Never emit "*" into MarkedFields (would poison neighbour recordings
		// on the same shape); fail closed for this recording alone.
		w.leftOut("max_unique_marks")
		return
	}
	w.markedSet[path] = struct{}{}
}

func stripLeadingRootArray(path string) string {
	if strings.HasPrefix(path, "body[].") {
		return "body." + path[len("body[]."):]
	}
	if strings.HasPrefix(path, "[].") {
		return path[len("[]."):]
	}
	return path
}

func (w *jsonWHOWalker) isExplicitlyMarked(path string) bool {
	if len(w.normMarked) == 0 || path == "" {
		return false
	}
	alt := stripLeadingRootArray(path)
	for _, m := range w.normMarked {
		if mocknoise.MaybeSamePlace(m, path) || (alt != path && mocknoise.MaybeSamePlace(m, alt)) {
			return true
		}
	}
	return false
}

func (w *jsonWHOWalker) matchesPIIEntry(path string) bool {
	if len(w.piiEntries) == 0 || path == "" {
		return false
	}
	alt := stripLeadingRootArray(path)
	for _, entry := range w.piiEntries {
		if mocknoise.MaybeSamePlace(entry, path) || (alt != path && mocknoise.MaybeSamePlace(entry, alt)) {
			return true
		}
	}
	return false
}

func (w *jsonWHOWalker) isPlaceMaskedByRPM(path, valStr string) bool {
	if w.opts.PlaceMatcher == nil {
		return false
	}
	return w.opts.PlaceMatcher.IsPlaceMasked(path, valStr)
}

func (w *jsonWHOWalker) recordPlace(placePath, keyName, valStr string, isWHOHint, parentWHO, isBool, dotted, countPlacement bool) {
	if placePath == "" || w.incomplete {
		return
	}
	placed := func() {
		if countPlacement && !w.incomplete {
			w.placedValues++
		}
	}
	if w.isExplicitlyMarked(placePath) {
		w.addMark(placePath, dotted)
		placed()
		return
	}
	piiMatched := w.matchesPIIEntry(placePath)
	who := isWHOHint || piiMatched
	if !who && !isBool {
		if parentWHO && isJSONWHOChildLeaf(keyName) {
			who = true
		} else if mocknoise.IsWHOValuePrefix(valStr) {
			who = true
		}
	}
	if isBool && !piiMatched {
		who = false
	}

	if valStr == "" {
		if w.isPlaceMaskedByRPM(placePath, "") {
			w.addMark(placePath, dotted)
		}
		placed()
		return
	}

	if isShapeRefusalRedactedPlaceholder(valStr) {
		if who || w.opts.IncludePlainNonWHO || w.isPlaceMaskedByRPM(placePath, valStr) {
			w.addMark(placePath, dotted)
			placed()
		}
		return
	}

	if w.isPlaceMaskedByRPM(placePath, valStr) {
		if !who {
			// Never silently drop a PlaceMatcher-masked leaf from both Keys
			// and MarkedFields (even when IncludePlainNonWHO is false).
			w.addMark(placePath, dotted)
			placed()
			return
		}
		if w.opts.TreatPIIMaskedWHOAsMarked {
			w.addMark(placePath, dotted)
			placed()
			return
		}
	}

	if !who && !w.opts.IncludePlainNonWHO {
		placed()
		return
	}

	if w.placeOverflow != nil {
		if _, ov := w.placeOverflow[placePath]; ov {
			placed()
			return
		}
	}
	if _, alreadyMarked := w.markedSet[placePath]; alreadyMarked {
		placed()
		return
	}
	keepArrayRepeat := w.opts.PreserveArrayRepeats && strings.Contains(placePath, "[]")
	var kh [16]byte
	if !keepArrayRepeat {
		kh = hashShapeRefusalKey(placePath, valStr)
		if _, dup := w.seenKeyVals[kh]; dup {
			placed()
			return
		}
	}
	if w.placeValCount[placePath] >= w.maxValuesPerPlace {
		if w.placeOverflow == nil {
			w.placeOverflow = make(map[string]struct{}, 2)
		}
		w.placeOverflow[placePath] = struct{}{}
		w.addMark(placePath, dotted)
		placed()
		return
	}
	if len(w.keys) >= defaultJSONWHOMaxTotalKeys || (w.placeValCount[placePath] == 0 && len(w.placeValCount) >= defaultJSONWHOMaxUniquePlaces) {
		w.leftOut("max_keys_or_places")
		return
	}
	if !keepArrayRepeat {
		w.seenKeyVals[kh] = struct{}{}
	}
	w.placeValCount[placePath]++
	w.keys = append(w.keys, ShapeRefusalKey{
		Field: placePath,
		Value: valStr,
		Who:   who,
	})
	placed()
}

func (w *jsonWHOWalker) walkFragment(trimmed []byte, rootPrefix string, innerDepth int) {
	if len(trimmed) < 2 || (trimmed[0] != '{' && trimmed[0] != '[') {
		w.leftOut("non_container_json")
		return
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()

	stack := make([]jsonWHOFrame, 0, 8)
	rootDone := false

	for {
		if w.incomplete {
			return
		}
		tok, err := dec.Token()
		if err == io.EOF {
			if !rootDone || len(stack) != 0 {
				w.leftOut("truncated_json")
			}
			return
		}
		if err != nil {
			w.leftOut("invalid_json")
			return
		}
		w.tokens++
		if w.tokens > defaultJSONWHOMaxTokens {
			w.leftOut("max_tokens")
			return
		}
		if rootDone {
			w.leftOut("trailing_json")
			return
		}

		switch tv := tok.(type) {
		case json.Delim:
			switch tv {
			case '{':
				if len(stack) >= w.maxDepth {
					w.leftOut("max_depth")
					return
				}
				var framePath string
				var parentWHO, parentDotted bool
				if len(stack) == 0 {
					framePath = rootPrefix
				} else {
					top := &stack[len(stack)-1]
					if top.isArray {
						framePath = top.basePath
						parentWHO = top.parentIsWHO
						parentDotted = top.parentDotted
						if top.isPairValueArr && len(stack) >= 2 {
							owner := &stack[len(stack)-2]
							if owner.pairSawNull {
								w.leftOut("filter_null_conflict")
								return
							}
							owner.pairSawVal = true
							owner.pairValOver = true
							owner.pairVals = nil
						}
					} else {
						framePath = top.curPath
						parentWHO = top.curKeyIsWHO
						parentDotted = top.parentDotted || top.curDotted
						if top.curKey == "value" || top.curKey == "val" {
							if top.pairSawNull {
								w.leftOut("filter_null_conflict")
								return
							}
							top.pairSawVal = true
							top.pairValOver = true
							top.pairVals = nil
						}
						top.expectKey = true
					}
				}
				if len(framePath) > defaultJSONWHOMaxPathBytes {
					w.leftOut("max_path_bytes")
					return
				}
				stack = append(stack, jsonWHOFrame{
					isArray:      false,
					basePath:     framePath,
					parentIsWHO:  parentWHO,
					parentDotted: parentDotted,
					expectKey:    true,
				})

			case '[':
				if len(stack) >= w.maxDepth {
					w.leftOut("max_depth")
					return
				}
				var elemPath string
				var parentWHO, parentDotted, isPairArr bool
				if len(stack) == 0 {
					elemPath = rootPrefix + "[]"
				} else {
					top := &stack[len(stack)-1]
					if top.isArray {
						elemPath = top.basePath + "[]"
						parentWHO = top.parentIsWHO
						parentDotted = top.parentDotted
						if top.isPairValueArr && len(stack) >= 2 {
							owner := &stack[len(stack)-2]
							if owner.pairSawNull {
								w.leftOut("filter_null_conflict")
								return
							}
							owner.pairSawVal = true
							owner.pairValOver = true
							owner.pairVals = nil
						}
					} else {
						elemPath = top.curPath + "[]"
						parentWHO = top.curKeyIsWHO
						parentDotted = top.parentDotted || top.curDotted
						if top.curKey == "value" || top.curKey == "val" {
							if top.pairSawNull {
								w.leftOut("filter_null_conflict")
								return
							}
							if top.pairSawScalar {
								w.leftOut("filter_mixed_scalar_array")
								return
							}
							top.pairSawArray = true
							top.pairSawVal = true
							isPairArr = true
						}
						top.expectKey = true
					}
				}
				if len(elemPath) > defaultJSONWHOMaxPathBytes {
					w.leftOut("max_path_bytes")
					return
				}
				stack = append(stack, jsonWHOFrame{
					isArray:        true,
					isPairValueArr: isPairArr,
					basePath:       elemPath,
					parentIsWHO:    parentWHO,
					parentDotted:   parentDotted,
				})

			case '}':
				if len(stack) == 0 || stack[len(stack)-1].isArray {
					w.leftOut("mismatched_brace")
					return
				}
				closed := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if closed.pairFieldMarked && (closed.pairSawVal || closed.pairValOver || closed.pairHasEmptyVal || closed.pairValMarked) {
					w.leftOut("marked_filter_field")
					return
				}
				if len(closed.pairFields) > 0 && (len(closed.pairVals) > 0 || closed.pairValOver || closed.pairHasEmptyVal || closed.pairValMarked) {
					for _, pf := range closed.pairFields {
						pairPath := joinJSONWHOPath(closed.basePath, pf)
						if len(pairPath) > defaultJSONWHOMaxPathBytes {
							w.leftOut("max_path_bytes")
							return
						}
						emitPath := pairPath
						if closed.pairSawArray {
							emitPath = pairPath + "[]"
						}
						if closed.pairValOver || closed.pairValMarked {
							w.addMark(emitPath, closed.parentDotted)
							continue
						}
						if closed.pairHasEmptyVal {
							w.recordPlace(pairPath, pf, "", true, false, false, closed.parentDotted, false)
						}
						for _, pv := range closed.pairVals {
							w.recordPlace(emitPath, pf, pv, true, false, false, closed.parentDotted, false)
						}
					}
				}
				if len(stack) == 0 {
					rootDone = true
				}

			case ']':
				if len(stack) == 0 || !stack[len(stack)-1].isArray {
					w.leftOut("mismatched_bracket")
					return
				}
				stack = stack[:len(stack)-1]
				if len(stack) == 0 {
					rootDone = true
				}
			}

		default:
			if len(stack) == 0 {
				w.leftOut("scalar_outside_container")
				return
			}
			top := &stack[len(stack)-1]
			if !top.isArray && top.expectKey {
				keyRaw, ok := tv.(string)
				if !ok {
					w.leftOut("non_string_key")
					return
				}
				if len(keyRaw) > w.maxPlaceBytes {
					w.leftOut("oversized_key")
					return
				}
				normKey := strings.ToLower(strings.TrimSpace(keyRaw))
				if normKey == "" || strings.ContainsAny(normKey, "*[]") {
					w.leftOut("invalid_key_chars")
					return
				}
				curPath := joinJSONWHOPath(top.basePath, normKey)
				if len(curPath) > defaultJSONWHOMaxPathBytes {
					w.leftOut("max_path_bytes")
					return
				}
				top.curKey = normKey
				top.curPath = curPath
				// Check normKey (NOT full curPath) so a WHO-named parent object
				// like "user" never turns descendant request_id/timestamps into WHO.
				top.curKeyIsWHO = mocknoise.IsWHOField(normKey) || w.matchesPIIEntry(curPath)
				top.curDotted = strings.Contains(normKey, ".")
				top.expectKey = false
				continue
			}

			isInnerBodyKey := !top.isArray && (top.curKey == "messagebody" || top.curKey == "raw_body" || top.curKey == "payloaddata")
			var (
				valStr    string
				rawOversz string
				isNull    bool
				isBool    bool
				valOver   bool
			)
			switch sv := tv.(type) {
			case nil:
				isNull = true
			case string:
				if isInnerBodyKey && len(sv) <= w.maxBodyBytes {
					valStr = strings.TrimSpace(sv)
					if len(valStr) > w.maxPlaceBytes && (len(valStr) < 2 || (valStr[0] != '{' && valStr[0] != '[')) {
						valOver = true
						rawOversz = valStr
						valStr = ""
					}
				} else if len(sv) > w.maxPlaceBytes {
					valOver = true
					rawOversz = sv
				} else {
					valStr = strings.TrimSpace(sv)
				}
			case json.Number:
				s := string(sv)
				if len(s) > w.maxPlaceBytes {
					valOver = true
					rawOversz = s
				} else {
					valStr = strings.TrimSpace(s)
				}
			case bool:
				isBool = true
				valStr = strconv.FormatBool(sv)
			default:
				w.leftOut("unknown_json_token")
				return
			}

			var placePath, keyName string
			var keyIsWHO, parentWHO, dotted bool
			if top.isArray {
				placePath = top.basePath
				keyName = jsonWHOLeafBeforeBrackets(top.basePath)
				keyIsWHO = top.parentIsWHO
				parentWHO = top.parentIsWHO
				dotted = top.parentDotted
				if top.isPairValueArr && len(stack) >= 2 {
					owner := &stack[len(stack)-2]
					if isNull {
						owner.pairSawNull = true
						if owner.pairSawVal {
							w.leftOut("filter_null_conflict")
							return
						}
					} else if !isBool {
						if owner.pairSawNull {
							w.leftOut("filter_null_conflict")
							return
						}
						owner.pairSawVal = true
						if w.isExplicitlyMarked(placePath) || isShapeRefusalRedactedPlaceholder(valStr) || w.isPlaceMaskedByRPM(placePath, valStr) {
							owner.pairValMarked = true
						}
						if valOver {
							owner.pairValOver = true
							owner.pairVals = nil
						} else if valStr == "" {
							owner.pairHasEmptyVal = true
						} else if !owner.pairValOver {
							if len(owner.pairVals) >= w.maxValuesPerPlace {
								owner.pairValOver = true
								owner.pairVals = nil
							} else {
								owner.pairVals = append(owner.pairVals, valStr)
							}
						}
					}
				}
			} else {
				placePath = top.curPath
				keyName = top.curKey
				keyIsWHO = top.curKeyIsWHO
				parentWHO = top.parentIsWHO
				dotted = top.parentDotted || top.curDotted
				top.expectKey = true

				// Support {"field":"customer_id","value":"c-1"} and
				// {"field":"customer_id","value":["c-1","c-2"]} filter/kv objects
				// in either key order without emitting booleans as WHO.
				switch keyName {
				case "field", "name", "key":
					if !isNull && !isBool {
						if w.isExplicitlyMarked(placePath) || isShapeRefusalRedactedPlaceholder(valStr) || w.isPlaceMaskedByRPM(placePath, valStr) {
							top.pairFieldMarked = true
						}
						if !valOver && valStr != "" {
							lv := strings.ToLower(valStr)
							if strings.ContainsAny(lv, "*[]") {
								w.leftOut("invalid_filter_field")
								return
							}
							candPath := joinJSONWHOPath(top.basePath, lv)
							if mocknoise.IsWHOField(lv) || w.matchesPIIEntry(candPath) {
								if len(top.pairFields) >= defaultJSONWHOMaxPairFields {
									w.leftOut("filter_pair_fields_limit")
									return
								}
								top.pairFields = append(top.pairFields, lv)
							}
						}
					}
				case "value", "val":
					if isNull {
						top.pairSawNull = true
						if top.pairSawVal {
							w.leftOut("filter_null_conflict")
							return
						}
					} else if !isBool {
						if top.pairSawNull {
							w.leftOut("filter_null_conflict")
							return
						}
						if top.pairSawArray {
							w.leftOut("filter_mixed_scalar_array")
							return
						}
						top.pairSawScalar = true
						top.pairSawVal = true
						if w.isExplicitlyMarked(placePath) || isShapeRefusalRedactedPlaceholder(valStr) || w.isPlaceMaskedByRPM(placePath, valStr) {
							top.pairValMarked = true
						}
						if valOver {
							top.pairValOver = true
							top.pairVals = nil
						} else if valStr == "" {
							top.pairHasEmptyVal = true
						} else if !top.pairValOver {
							if len(top.pairVals) >= w.maxValuesPerPlace {
								top.pairValOver = true
								top.pairVals = nil
							} else {
								top.pairVals = append(top.pairVals, valStr)
							}
						}
					}
				}
			}

			if isNull {
				if !w.incomplete {
					w.placedValues++
				}
				continue
			}
			if placePath == "" {
				w.leftOut("empty_place_path")
				return
			}
			if valOver {
				if isInnerBodyKey {
					w.leftOut("oversized_raw_body")
					return
				}
				trimmedRest := skipLeadingASCIIWhitespace(rawOversz)
				if len(trimmedRest) > 0 && (trimmedRest[0] == '{' || trimmedRest[0] == '[') {
					w.leftOut("oversized_json_text")
					return
				}
				if w.isExplicitlyMarked(placePath) {
					w.addMark(placePath, dotted)
					if !w.incomplete {
						w.placedValues++
					}
					continue
				}
				headPrefix := trimmedRest[:min(len(trimmedRest), 64)]
				whoOver := keyIsWHO || (parentWHO && isJSONWHOChildLeaf(keyName)) ||
					w.matchesPIIEntry(placePath) ||
					mocknoise.IsWHOValuePrefix(headPrefix)
				if whoOver || w.opts.IncludePlainNonWHO || w.isPlaceMaskedByRPM(placePath, rawOversz) || isShapeRefusalRedactedPlaceholder(rawOversz) {
					w.leftOut("oversized_value")
					return
				}
				w.placedValues++
				continue
			}
			// Unwrap stringified inner JSON envelopes (e.g. SQS MessageBody,
			// Aerospike raw_body, Pulsar payloadData). Opaque non-JSON text
			// inside an inner body envelope cannot be verified, so it stays
			// unplaced (Complete=false) unless explicitly marked.
			if !isBool && isInnerBodyKey && len(valStr) > 0 {
				if len(valStr) >= 2 && (valStr[0] == '{' || valStr[0] == '[') {
					if innerDepth >= defaultJSONWHOMaxInnerWalkDepth {
						w.leftOut("inner_json_depth")
						return
					}
					innerCount, innerOK := countRawJSONValues([]byte(valStr), w.maxDepth, defaultJSONWHOMaxTokens)
					if !innerOK {
						w.leftOut("invalid_inner_json")
						return
					}
					w.countedValues += innerCount
					w.walkFragment([]byte(valStr), placePath, innerDepth+1)
					if !w.incomplete {
						w.placedValues++
					}
					continue
				}
				if !w.isExplicitlyMarked(placePath) {
					w.leftOut("non_json_inner_body")
					return
				}
			}
			w.recordPlace(placePath, keyName, valStr, keyIsWHO, parentWHO, isBool, dotted, true)
		}
	}
}

func (w *jsonWHOWalker) finish() JSONWHOExtractResult {
	complete := w.countedOK && !w.incomplete && w.countedValues == w.placedValues
	if !complete {
		return JSONWHOExtractResult{Complete: false}
	}
	keys := w.keys
	if (len(w.placeOverflow) > 0 || len(w.markedSet) > 0) && len(keys) > 0 {
		filtered := keys[:0]
		for _, k := range keys {
			if _, ov := w.placeOverflow[k.Field]; ov {
				continue
			}
			if _, mk := w.markedSet[k.Field]; mk {
				continue
			}
			filtered = append(filtered, k)
		}
		keys = filtered
	}
	var marked []string
	if len(w.markedSet) > 0 {
		marked = make([]string, 0, len(w.markedSet))
		for m := range w.markedSet {
			marked = append(marked, m)
		}
		sort.Strings(marked)
	}
	return JSONWHOExtractResult{
		Keys:         keys,
		MarkedFields: marked,
		Complete:     true,
	}
}

func normalizeJSONWHOPrefix(prefix string) string {
	p := strings.ToLower(strings.TrimSpace(prefix))
	p = strings.Trim(p, ".")
	return p
}

func joinJSONWHOPath(base, key string) string {
	if base == "" {
		return key
	}
	if key == "" {
		return base
	}
	return base + "." + key
}

func jsonWHOLeafBeforeBrackets(path string) string {
	s := strings.TrimRight(path, "[]")
	if idx := strings.LastIndexByte(s, '.'); idx >= 0 {
		return s[idx+1:]
	}
	return s
}

func isJSONWHOChildLeaf(name string) bool {
	switch name {
	case "id", "name", "slug", "key", "code", "email", "phone", "value", "val":
		return true
	}
	return false
}

func isShapeRefusalRedactedPlaceholder(val string) bool {
	s := strings.TrimSpace(val)
	if s == "" {
		return false
	}
	if authid.IsMasked(s) {
		return true
	}
	if strings.EqualFold(s, "REDACTED") || strings.EqualFold(s, "MASKED") {
		return true
	}
	if containsASCIIFold(s, "KEPLOY_REDACTED") ||
		containsASCIIFold(s, "KEPLOY-REDACTED") ||
		containsASCIIFold(s, "[REDACTED") ||
		containsASCIIFold(s, "<REDACTED") ||
		containsASCIIFold(s, "[MASKED]") ||
		containsASCIIFold(s, "<MASKED>") ||
		hasDelimitedFoldPrefix(s, "REDACTED_") ||
		hasDelimitedFoldPrefix(s, "REDACTED-") {
		return true
	}
	if len(s) >= 3 && (s[0] == '*' || s[0] == '#' || s[0] == 'X' || s[0] == 'x') {
		ch := s[0]
		alt := ch
		switch ch {
		case 'X':
			alt = 'x'
		case 'x':
			alt = 'X'
		}
		allSame := true
		for i := 1; i < len(s); i++ {
			if s[i] != ch && s[i] != alt {
				allSame = false
				break
			}
		}
		if allSame {
			return true
		}
	}
	return false
}

func containsASCIIFold(s, upperSub string) bool {
	n := len(upperSub)
	if n == 0 {
		return true
	}
	if len(s) < n {
		return false
	}
	first := upperSub[0]
	for i := 0; i <= len(s)-n; i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		if c != first {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			cj := s[i+j]
			if cj >= 'a' && cj <= 'z' {
				cj -= 'a' - 'A'
			}
			if cj != upperSub[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func hasDelimitedFoldPrefix(s, upperPrefix string) bool {
	n := len(upperPrefix)
	if len(s) < n {
		return false
	}
	first := upperPrefix[0]
	for i := 0; i <= len(s)-n; i++ {
		if i > 0 && !isRedactedTokenDelimiter(s[i-1]) {
			continue
		}
		c := s[i]
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		if c != first {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			cj := s[i+j]
			if cj >= 'a' && cj <= 'z' {
				cj -= 'a' - 'A'
			}
			if cj != upperPrefix[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func isRedactedTokenDelimiter(c byte) bool {
	switch c {
	case ' ', '\t', '=', ':', '/', '"', '\'', ',', ';', '(', '[', '{':
		return true
	}
	return false
}

var jsonWHOWholeBodyLabels = map[string]struct{}{
	"http": {}, "http1": {}, "http2": {}, "grpc": {}, "generic": {},
	"mysql": {}, "mongo": {}, "mongodb": {}, "postgres": {}, "postgresql": {}, "pg": {}, "postgresv2": {}, "postgresv3": {},
	"sqlserver": {}, "mssql": {},
	"redis": {}, "kafka": {}, "pulsar": {}, "sqs": {},
	"memcached": {}, "couchbase": {}, "aerospike": {}, "zk": {}, "zookeeper": {},
	"hbase": {}, "dns": {},
	"body": {}, "raw_body": {}, "meta.raw_body": {}, "messagebody": {}, "body.messagebody": {}, "payloaddata": {},
}

var jsonWHOGenericWholeBodyKinds = map[string]struct{}{
	"pii": {}, "custom": {}, "secret": {}, "sensitive": {},
	"redacted": {}, "masked": {}, "unknown": {}, "field": {},
	"any": {}, "value": {}, "data": {},
}

var jsonWHOProtocolWrappers = []string{
	"httpreq.", "http_req.", "http2req.", "http2_req.", "grpcreq.", "grpc_req.",
	"http.", "http1.", "http2.", "grpc.", "generic.",
	"mysql.", "mongo.", "mongodb.", "postgres.", "postgresql.", "pg.", "postgresv2.", "postgresv3.",
	"sqlserver.", "mssql.",
	"redis.", "kafka.", "pulsar.", "sqs.",
	"memcached.", "couchbase.", "aerospike.", "zk.", "zookeeper.",
	"hbase.", "dns.",
	"payloaddata.", "messagebody.", "meta.raw_body.", "raw_body.",
}

func isJSONWHOResponsePrefix(norm string) bool {
	for _, p := range []string{
		"response.", "resp.",
		"httpresp.", "http_resp.", "http2resp.", "http2_resp.", "grpcresp.", "grpc_resp.",
	} {
		if strings.HasPrefix(norm, p) {
			return true
		}
	}
	if norm == "cursor.firstbatch" ||
		strings.HasPrefix(norm, "cursor.firstbatch.") ||
		strings.HasPrefix(norm, "cursor.firstbatch[") {
		return true
	}
	return false
}

func isAllASCIIDigits(s string) bool {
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

func stripJSONWHOKafkaEnvelope(norm string) (rest string, wholeRecordBody bool) {
	// Strict Kafka produce/record envelope only: NEVER strip arbitrary
	// non-Kafka ".value." / ".key." paths like "body.meta.value.name".
	s := strings.TrimPrefix(norm, "body.")
	segs := strings.Split(s, ".")
	if len(segs) == 0 {
		return norm, false
	}
	matchStep := func(idx *int, name string) bool {
		if *idx >= len(segs) {
			return false
		}
		seg := segs[*idx]
		if seg == name || seg == name+"[]" {
			*idx++
			if seg == name && *idx < len(segs) && isAllASCIIDigits(segs[*idx]) {
				*idx++
			}
			return true
		}
		if strings.HasPrefix(seg, name+"[") && strings.HasSuffix(seg, "]") {
			inner := seg[len(name)+1 : len(seg)-1]
			if inner == "" || isAllASCIIDigits(inner) {
				*idx++
				return true
			}
		}
		return false
	}
	i := 0
	matched := false
	if matchStep(&i, "topics") && matchStep(&i, "partitions") && matchStep(&i, "recordbatches") && matchStep(&i, "records") {
		matched = true
	} else {
		i = 0
		if matchStep(&i, "records") {
			matched = true
		}
	}
	if !matched || i >= len(segs) {
		return norm, false
	}
	if segs[i] == "value" || segs[i] == "key" {
		i++
	} else if matchStep(&i, "headers") && i < len(segs) && segs[i] == "value" {
		i++
	} else {
		return norm, false
	}
	if i >= len(segs) {
		return "", true
	}
	return strings.Join(segs[i:], "."), false
}

func stripJSONWHOPositionalParamPrefix(norm string) string {
	// Strip leading positional SQL parameter wrappers such as "p1.email" -> "email".
	if len(norm) >= 3 && norm[0] == 'p' {
		dot := strings.IndexByte(norm, '.')
		if dot >= 2 && dot+1 < len(norm) && isAllASCIIDigits(norm[1:dot]) {
			return norm[dot+1:]
		}
	}
	return norm
}

func isJSONWHOTruncatedToken(lower string) bool {
	if lower == "and more" || lower == "..." || lower == "etc" || lower == "etc." ||
		strings.Contains(lower, "\u2026") || strings.Contains(lower, "...") || lower == "a field" {
		return true
	}
	if strings.HasPrefix(lower, "and ") && strings.HasSuffix(lower, " more") {
		return true
	}
	return false
}

func parseJSONWHOPIIFields(raw, extraKind string) (entries []string, hasWhole bool, truncated bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, false, false
	}
	parts := strings.Split(trimmed, ",")
	out := make([]string, 0, min(len(parts), defaultJSONWHOMaxPIIEntries))
	appendEntry := func(s string) bool {
		if len(out) >= defaultJSONWHOMaxPIIEntries {
			return false
		}
		if s != "" {
			out = append(out, s)
		}
		return true
	}
	for _, p := range parts {
		entry := strings.TrimSpace(p)
		if entry == "" {
			continue
		}
		lower := strings.ToLower(entry)
		if isJSONWHOTruncatedToken(lower) {
			return nil, false, true
		}
		pathPart := entry
		lhsKind := ""
		if lhs, rhs, hasColon := strings.Cut(entry, ":"); hasColon {
			lhsTrim := strings.TrimSpace(lhs)
			rhsTrim := strings.TrimSpace(rhs)
			if lhsTrim == "" || rhsTrim == "" {
				return nil, false, true
			}
			lhsLow := strings.ToLower(lhsTrim)
			rhsLow := strings.ToLower(rhsTrim)
			if isJSONWHOTruncatedToken(lhsLow) || isJSONWHOTruncatedToken(rhsLow) {
				return nil, false, true
			}
			// Handle both "email: body.email" and "memcached.mail: email" forms.
			if strings.ContainsAny(lhsTrim, ".[]") && !strings.ContainsAny(rhsTrim, ".[]") {
				pathPart = lhsTrim
				lhsKind = rhsLow
			} else {
				pathPart = rhsTrim
				lhsKind = lhsLow
			}
		}
		norm := strings.ToLower(strings.TrimSpace(pathPart))
		if norm == "" || strings.Contains(norm, "*") {
			return nil, false, true
		}
		if isJSONWHOResponsePrefix(norm) {
			continue
		}
		for {
			stripped := false
			if strings.HasPrefix(norm, "request.") {
				norm = strings.TrimPrefix(norm, "request.")
				stripped = true
			} else if strings.HasPrefix(norm, "req.") {
				norm = strings.TrimPrefix(norm, "req.")
				stripped = true
			} else if extraKind != "" && strings.HasPrefix(norm, extraKind+".") {
				norm = strings.TrimPrefix(norm, extraKind+".")
				stripped = true
			} else {
				for _, w := range jsonWHOProtocolWrappers {
					if strings.HasPrefix(norm, w) {
						norm = strings.TrimPrefix(norm, w)
						stripped = true
						break
					}
				}
			}
			if !stripped {
				break
			}
			if isJSONWHOResponsePrefix(norm) {
				norm = ""
				break
			}
		}
		if norm == "" {
			continue
		}
		norm = strings.Trim(norm, ".")
		if norm == "" || strings.Contains(norm, "*") {
			return nil, false, true
		}
		if isJSONWHOResponsePrefix(norm) {
			continue
		}
		// Whole-body labels require a specific (non-generic) kind on the LHS;
		// bare kindless "body"/"memcached" or generic catch-alls ("pii",
		// "custom", "secret") fail closed via leftOut so no masked leaf is dropped.
		_, wholeBody := jsonWHOWholeBodyLabels[norm]
		if !wholeBody && extraKind != "" && norm == extraKind {
			wholeBody = true
		}
		if !wholeBody {
			if kRest, kWhole := stripJSONWHOKafkaEnvelope(norm); kWhole {
				wholeBody = true
			} else if kRest != norm {
				norm = kRest
			}
		}
		if wholeBody {
			if lhsKind == "" {
				return nil, false, true
			}
			if _, generic := jsonWHOGenericWholeBodyKinds[lhsKind]; generic {
				return nil, false, true
			}
			hasWhole = true
			if !appendEntry(lhsKind) {
				return nil, false, true
			}
			continue
		}
		if !appendEntry(norm) {
			return nil, false, true
		}
		if stripped := stripJSONWHOPositionalParamPrefix(norm); stripped != norm {
			if !appendEntry(stripped) {
				return nil, false, true
			}
		}
	}
	return out, hasWhole, false
}
