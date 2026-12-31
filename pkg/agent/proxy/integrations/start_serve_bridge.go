package integrations

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

const maxStartServeArmRetries = 8

type startServeIndexSlot struct {
	kind models.Kind
}

type startServeIndexHolder struct {
	kind   models.Kind
	mu     sync.Mutex
	gen    appStartDiskGenKey
	idx    *mocknoise.StartServeIndex
	hooked bool
}

func (h *startServeIndexHolder) get(root MockMemDb) *mocknoise.StartServeIndex {
	h.mu.Lock()
	curGen, hasGen := appStartDiskSetGen(root)
	if h.idx == nil {
		h.idx = mocknoise.NewStartServeIndex()
		h.gen = curGen
	} else if !hasGen || curGen.gen == 0 || !KeptGeneration(curGen.gen) || curGen != h.gen {
		h.idx.Reset()
		h.gen = curGen
	}
	canArm := root != nil && !h.hooked && hasGen && curGen.gen != 0 && KeptGeneration(curGen.gen)
	if canArm {
		h.hooked = true
	}
	idx := h.idx
	h.mu.Unlock()

	if canArm {
		h.arm(root, idx)
	}
	return idx
}

func (h *startServeIndexHolder) arm(root MockMemDb, armIdx *mocknoise.StartServeIndex) {
	for attempt := 0; attempt < maxStartServeArmRetries; attempt++ {
		var inArm atomic.Bool
		var syncRearm atomic.Bool
		inArm.Store(true)
		armed := WhenRestaged(root, startServeIndexSlot{kind: h.kind}, func() {
			curGen, hasGen := appStartDiskSetGen(root)
			h.mu.Lock()
			prevGen := h.gen
			if h.idx != nil {
				h.idx.Reset()
			}
			h.gen = curGen
			// If WhenRestaged fired synchronously with an unchanged generation
			// (for example, a closed test fake invoking callbacks immediately
			// or a mid-epoch restage callback), stop re-arming without spinning;
			// only close h.idx when the store's generation is actually gone (0)
			// so a live store never loses its active StartServeIndex.
			syncSameGen := inArm.Load() && curGen == prevGen
			liveGen := hasGen && curGen.gen != 0 && KeptGeneration(curGen.gen)
			rearm := !syncSameGen && liveGen
			if !rearm {
				if !liveGen {
					h.hooked = false
					if h.idx != nil {
						h.idx.Close()
						h.idx = nil
					}
				} else if h.idx == armIdx {
					h.hooked = false
				}
			}
			nextIdx := h.idx
			h.mu.Unlock()
			if rearm {
				if inArm.Load() {
					syncRearm.Store(true)
				} else {
					h.arm(root, nextIdx)
				}
			}
		})
		inArm.Store(false)
		if !armed {
			h.mu.Lock()
			if h.idx == armIdx {
				h.hooked = false
			}
			h.mu.Unlock()
			return
		}

		// Post-arm generation recheck: catch a restage that raced with
		// WhenRestaged registration without clobbering a newer h.idx installed
		// by a concurrent get().
		curGen, hasGen := appStartDiskSetGen(root)
		h.mu.Lock()
		if h.idx == armIdx && h.idx != nil && (!hasGen || curGen.gen == 0 || !KeptGeneration(curGen.gen) || curGen != h.gen) {
			h.idx.Reset()
			h.gen = curGen
			if !hasGen || curGen.gen == 0 || !KeptGeneration(curGen.gen) {
				h.hooked = false
				h.idx.Close()
				h.idx = nil
			}
		}
		h.mu.Unlock()

		if !syncRearm.Load() {
			return
		}
	}
	h.mu.Lock()
	if h.idx == armIdx {
		h.hooked = false
	}
	h.mu.Unlock()
}

// StartServeIndexFor returns the per-(root store, kind) StartServeIndex kept
// on db, resetting automatically on restage (WhenRestaged) and releasing all
// cached state on Close.
func StartServeIndexFor(db MockMemDb, kind models.Kind) *mocknoise.StartServeIndex {
	if db == nil {
		return nil
	}
	root := unwrapRootMockMemDb(db)
	if root == nil {
		return nil
	}
	v, ok := Keep(root, startServeIndexSlot{kind: kind}, func() any {
		return &startServeIndexHolder{kind: kind}
	})
	if !ok {
		return nil
	}
	holder, ok := v.(*startServeIndexHolder)
	if !ok || holder == nil {
		return nil
	}
	return holder.get(root)
}

// RangeAppStartByKeysFunc returns a RangeByKey callback suitable for
// mocknoise.StartServeSpec.RangeByKey backed by RangeAppStartByKeys (working
// across every set size: resident pool, eager RAM, and windowed off-heap).
// ErrNotAtAppStart is translated to (false, nil) so StartServe falls back
// cleanly once the first test opens.
func RangeAppStartByKeysFunc(db MockMemDb, kind models.Kind) func(key string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return func(key string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
		if db == nil || key == "" {
			return false, nil
		}
		used, err := RangeAppStartByKeys(db, kind, []string{key}, visit)
		if errors.Is(err, ErrNotAtAppStart) {
			return false, nil
		}
		return used, err
	}
}

// ExtractStartWHOFromJSON extracts a mocknoise.StartWHOSet from raw JSON bytes
// using the frozen shared ExtractJSONWHOPlaces extractor. Any unreadable input
// (invalid UTF-8, embedded NUL, corrupt/truncated JSON, duplicate object keys
// including case/whitespace-normalized and inner envelope duplicates, oversized
// >4096B WHO value, masked/redacted WHO, unclear PlaceMatcher, invalid
// PIIFieldsRaw, or extractor Complete==false) returns Complete=false so
// StartServe treats the WHO set as NOT agreed.
func ExtractStartWHOFromJSON(raw []byte, opts JSONWHOExtractOptions, extra ...mocknoise.StartWHOPlace) mocknoise.StartWHOSet {
	// Always validate PlaceMatcher, PIIFieldsRaw, and extra places before any
	// empty-body short-circuit so unclear metadata never yields Complete=true.
	if opts.PlaceMatcher != nil && opts.PlaceMatcher.IsWholeRequestUnclear() {
		return mocknoise.StartWHOSet{Complete: false}
	}
	extraKind := strings.ToLower(strings.TrimSpace(string(opts.MockKind)))
	if _, _, piiBad := parseJSONWHOPIIFields(opts.PIIFieldsRaw, extraKind); piiBad {
		return mocknoise.StartWHOSet{Complete: false}
	}
	if !validateStartWHOPlaces(extra) {
		return mocknoise.StartWHOSet{Complete: false}
	}
	if len(raw) == 0 {
		return mocknoise.StartWHOSet{Places: extra, Complete: true}
	}
	maxBodyBytes := opts.MaxBodyBytes
	if maxBodyBytes <= 0 || maxBodyBytes > defaultJSONWHOMaxBodyBytes {
		maxBodyBytes = defaultJSONWHOMaxBodyBytes
	}
	if len(raw) > maxBodyBytes || !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return mocknoise.StartWHOSet{Complete: false}
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return mocknoise.StartWHOSet{Places: extra, Complete: true}
	}
	maxDepth := opts.MaxDepth
	if maxDepth <= 0 || maxDepth > defaultJSONWHOMaxDepth {
		maxDepth = defaultJSONWHOMaxDepth
	}
	tokens := 0
	if jsonHasDuplicateObjectKey(raw, maxDepth, defaultJSONWHOMaxTokens, 0, &tokens) {
		return mocknoise.StartWHOSet{Complete: false}
	}

	// Enforce masked WHO -> MarkedFields and <=4096B per place so non-placeholder
	// masked WHO fakes and oversized scalars always fail closed.
	extractOpts := opts
	extractOpts.TreatPIIMaskedWHOAsMarked = true
	if extractOpts.MaxPlaceBytes <= 0 || extractOpts.MaxPlaceBytes > defaultJSONWHOMaxPlaceBytes {
		extractOpts.MaxPlaceBytes = defaultJSONWHOMaxPlaceBytes
	}
	extractOpts.MaxBodyBytes = maxBodyBytes
	extractOpts.MaxDepth = maxDepth
	extractOpts.PreserveArrayRepeats = true

	res := ExtractJSONWHOPlaces(raw, extractOpts)
	if !res.Complete {
		return mocknoise.StartWHOSet{Complete: false}
	}

	// If any field was marked, verify without opts.MarkedFields that:
	//   1. No place was independently redacted, masked, or overflowed, AND
	//   2. opts.MarkedFields did not suppress any WHO place (whether by parent
	//      WHO path like user.id, PIIFieldsRaw, value prefix, or wildcard).
	if len(res.MarkedFields) > 0 {
		if len(extractOpts.MarkedFields) == 0 {
			return mocknoise.StartWHOSet{Complete: false}
		}
		probeOpts := extractOpts
		probeOpts.MarkedFields = nil
		probeOpts.IncludePlainNonWHO = true
		probe := ExtractJSONWHOPlaces(raw, probeOpts)
		if !probe.Complete || len(probe.MarkedFields) > 0 {
			return mocknoise.StartWHOSet{Complete: false}
		}
		markedSet := make(map[string]struct{}, len(res.MarkedFields))
		for _, mf := range res.MarkedFields {
			markedSet[mf] = struct{}{}
		}
		for _, k := range probe.Keys {
			if !k.Who {
				continue
			}
			if _, suppressed := markedSet[k.Field]; suppressed {
				return mocknoise.StartWHOSet{Complete: false}
			}
		}
	}

	places := make([]mocknoise.StartWHOPlace, 0, len(res.Keys)+len(extra))
	var arrCounts map[string]int
	var rawJSONPaths map[string]struct{}
	for _, k := range res.Keys {
		if !k.Who {
			continue
		}
		path := k.Field
		if strings.Contains(path, "[]") {
			if arrCounts == nil {
				arrCounts = make(map[string]int, 4)
			}
			ord := arrCounts[path]
			arrCounts[path] = ord + 1
			if len(extra) > 0 {
				if rawJSONPaths == nil {
					rawJSONPaths = make(map[string]struct{}, 4)
				}
				rawJSONPaths[path] = struct{}{}
			}
			path = path + "#" + strconv.Itoa(ord)
		}
		places = append(places, mocknoise.StartWHOPlace{
			Path:  path,
			Value: k.Value,
		})
	}
	for _, ep := range extra {
		if rawJSONPaths != nil {
			if _, collides := rawJSONPaths[ep.Path]; collides {
				return mocknoise.StartWHOSet{Complete: false}
			}
		}
	}
	places = append(places, extra...)
	if !validateStartWHOPlaces(places) {
		return mocknoise.StartWHOSet{Complete: false}
	}
	return mocknoise.StartWHOSet{
		Places:   places,
		Complete: true,
	}
}

func validateStartWHOPlaces(places []mocknoise.StartWHOPlace) bool {
	n := len(places)
	if n == 0 {
		return true
	}
	for i := 0; i < n; i++ {
		p := places[i]
		if p.Path == "" || strings.IndexByte(p.Path, 0) >= 0 || !utf8.ValidString(p.Path) ||
			len(p.Value) > defaultJSONWHOMaxPlaceBytes ||
			strings.IndexByte(p.Value, 0) >= 0 || !utf8.ValidString(p.Value) {
			return false
		}
	}
	if n <= 8 {
		for i := 0; i < n; i++ {
			for j := i + 1; j < n; j++ {
				if places[i].Path == places[j].Path {
					return false
				}
			}
		}
		return true
	}
	seen := make(map[string]struct{}, n)
	for _, p := range places {
		if _, dup := seen[p.Path]; dup {
			return false
		}
		seen[p.Path] = struct{}{}
	}
	return true
}

// jsonHasDuplicateObjectKey reports whether raw contains any JSON object with
// duplicate member keys (after case/whitespace normalization matching
// ExtractJSONWHOPlaces), malformed JSON syntax, token/depth overflow, or
// duplicate keys inside stringified inner JSON envelopes (messagebody,
// raw_body, payloaddata).
func jsonHasDuplicateObjectKey(raw []byte, maxDepth, maxTokens, innerDepth int, tokens *int) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var walk func(depth int, parentKey string) bool
	walk = func(depth int, parentKey string) bool {
		if depth > maxDepth {
			return true
		}
		tok, err := dec.Token()
		if err != nil {
			return true
		}
		*tokens++
		if *tokens > maxTokens {
			return true
		}
		switch tv := tok.(type) {
		case json.Delim:
			switch tv {
			case '{':
				var seen map[string]struct{}
				var firstKey string
				hasFirst := false
				for dec.More() {
					ktok, kerr := dec.Token()
					if kerr != nil {
						return true
					}
					*tokens++
					if *tokens > maxTokens {
						return true
					}
					k, okStr := ktok.(string)
					if !okStr {
						return true
					}
					normK := strings.ToLower(strings.TrimSpace(k))
					if !hasFirst {
						hasFirst = true
						firstKey = normK
					} else if seen == nil {
						if normK == firstKey {
							return true
						}
						seen = make(map[string]struct{}, 8)
						seen[firstKey] = struct{}{}
						seen[normK] = struct{}{}
					} else {
						if _, dup := seen[normK]; dup {
							return true
						}
						seen[normK] = struct{}{}
					}
					if walk(depth+1, normK) {
						return true
					}
				}
				end, err := dec.Token()
				if err != nil || end != json.Delim('}') {
					return true
				}
				*tokens++
				return *tokens > maxTokens
			case '[':
				for dec.More() {
					if walk(depth+1, "") {
						return true
					}
				}
				end, err := dec.Token()
				if err != nil || end != json.Delim(']') {
					return true
				}
				*tokens++
				return *tokens > maxTokens
			default:
				return true
			}
		case string:
			if parentKey == "messagebody" || parentKey == "raw_body" || parentKey == "payloaddata" {
				inner := bytes.TrimSpace([]byte(tv))
				if len(inner) >= 2 && (inner[0] == '{' || inner[0] == '[') {
					if innerDepth >= defaultJSONWHOMaxInnerWalkDepth {
						return true
					}
					if jsonHasDuplicateObjectKey(inner, maxDepth, maxTokens, innerDepth+1, tokens) {
						return true
					}
				}
			}
			return false
		default:
			return false
		}
	}
	if walk(0, "") {
		return true
	}
	// Reject trailing garbage after the root JSON value.
	_, err := dec.Token()
	return err != io.EOF
}

// JSONBodyStartEqualOptions configures JSONBodiesStartEqual.
// Equal means equal: every object key, array length, value type, and scalar
// value must match. Never admits arbitrary pure-digit counters ("100" vs
// "999999") or digit-skeleton patterns ("customer1" vs "customer2"), never
// uses field-name lists, and never evaluates timestamps with zero time.Time{}.
type JSONBodyStartEqualOptions struct {
	// AllowDynamicUUID, when true, allows two differing string leaves to match
	// only when both are valid high-entropy UUIDs (dynamicval.IsUUID) and
	// neither carries a WHO value prefix.
	AllowDynamicUUID bool
	// AllowDynamicTimestamp, when true AND both RecordedAt and Now are
	// non-zero, allows two differing string leaves to match only when the
	// shared dynamicval.MatchTimestamp rule accepts them.
	AllowDynamicTimestamp bool
	RecordedAt            time.Time
	Now                   time.Time
	AppZone               *time.Location
	// IgnorePaths optionally names dot-joined JSON paths skipped during
	// comparison. Never populated from any built-in field-name list.
	IgnorePaths map[string]struct{}
	// MaxBodyBytes caps each JSON body (defaults to 4 MiB).
	MaxBodyBytes int
	// MaxDepth caps JSON nesting depth (defaults to 64).
	MaxDepth int
}

// JSONBodiesStartEqual compares two JSON request bodies for StartServe's Same
// predicate using one shared, fail-closed structural comparison.
//
// Malformed JSON, duplicate object keys, invalid UTF-8, embedded NUL bytes,
// trailing garbage, oversized bodies, or excessive depth/token counts always
// return false.
func JSONBodiesStartEqual(recRaw, liveRaw []byte, opts JSONBodyStartEqualOptions) bool {
	maxBodyBytes := opts.MaxBodyBytes
	if maxBodyBytes <= 0 || maxBodyBytes > defaultJSONWHOMaxBodyBytes {
		maxBodyBytes = defaultJSONWHOMaxBodyBytes
	}
	maxDepth := opts.MaxDepth
	if maxDepth <= 0 || maxDepth > defaultJSONWHOMaxDepth {
		maxDepth = defaultJSONWHOMaxDepth
	}
	recVal, ok := decodeStrictStartJSONValue(recRaw, maxBodyBytes, maxDepth)
	if !ok {
		return false
	}
	liveVal, ok := decodeStrictStartJSONValue(liveRaw, maxBodyBytes, maxDepth)
	if !ok {
		return false
	}
	return jsonStartValuesEqual("", "", recVal, liveVal, opts, 0, maxDepth)
}

func decodeStrictStartJSONValue(raw []byte, maxBodyBytes, maxDepth int) (any, bool) {
	if len(raw) == 0 || len(raw) > maxBodyBytes || !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return nil, false
	}
	tokens := 0
	if jsonHasDuplicateObjectKey(raw, maxDepth, defaultJSONWHOMaxTokens, 0, &tokens) {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, false
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, false
	}
	return val, true
}

func jsonStartValuesEqual(path, leafName string, recVal, liveVal any, opts JSONBodyStartEqualOptions, depth, maxDepth int) bool {
	if depth > maxDepth {
		return false
	}
	if path != "" && opts.IgnorePaths != nil {
		if _, skip := opts.IgnorePaths[path]; skip {
			return true
		}
	}
	if recVal == nil || liveVal == nil {
		return recVal == nil && liveVal == nil
	}
	switch r := recVal.(type) {
	case map[string]any:
		l, ok := liveVal.(map[string]any)
		if !ok || len(r) != len(l) {
			return false
		}
		for k, rv := range r {
			lv, exists := l[k]
			if !exists {
				return false
			}
			childPath := k
			if path != "" {
				childPath = path + "." + k
			}
			if !jsonStartValuesEqual(childPath, k, rv, lv, opts, depth+1, maxDepth) {
				return false
			}
		}
		return true
	case []any:
		l, ok := liveVal.([]any)
		if !ok || len(r) != len(l) {
			return false
		}
		for i := range r {
			childPath := strconv.Itoa(i)
			if path != "" {
				childPath = path + "." + childPath
			}
			if !jsonStartValuesEqual(childPath, leafName, r[i], l[i], opts, depth+1, maxDepth) {
				return false
			}
		}
		return true
	case bool:
		l, ok := liveVal.(bool)
		return ok && r == l
	case json.Number:
		l, ok := liveVal.(json.Number)
		return ok && jsonStartNumbersEqual(r, l)
	case string:
		l, ok := liveVal.(string)
		if !ok {
			return false
		}
		if r == l {
			return true
		}
		if r == "" || l == "" || mocknoise.IsWHOValuePrefix(r) || mocknoise.IsWHOValuePrefix(l) {
			return false
		}
		if opts.AllowDynamicUUID && dynamicval.IsUUID(r) && dynamicval.IsUUID(l) {
			return true
		}
		if opts.AllowDynamicTimestamp && !opts.RecordedAt.IsZero() && !opts.Now.IsZero() {
			if dynamicval.MatchTimestamp(r, l, dynamicval.Options{
				RecordedAt: opts.RecordedAt,
				Now:        opts.Now,
				AppZone:    opts.AppZone,
				FieldName:  leafName,
			}) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

const maxJSONStartNumericEvalLen = 40

type canonicalJSONDec struct {
	neg bool
	sig string
	exp int64
}

// canonicalJSONDecimal normalizes a valid JSON number (<= 40 bytes) into a
// canonical decimal form (sign, trimmed significant digits, base-10 exponent)
// in O(len) time and O(1) memory without big.Rat or float64 conversion.
func canonicalJSONDecimal(s string) (canonicalJSONDec, bool) {
	if len(s) == 0 || len(s) > maxJSONStartNumericEvalLen {
		return canonicalJSONDec{}, false
	}
	i := 0
	neg := false
	if s[i] == '-' {
		neg = true
		i++
		if i >= len(s) {
			return canonicalJSONDec{}, false
		}
	}
	intStart := i
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	intPart := s[intStart:i]
	if len(intPart) == 0 {
		return canonicalJSONDec{}, false
	}
	var fracPart string
	if i < len(s) && s[i] == '.' {
		i++
		fracStart := i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		fracPart = s[fracStart:i]
		if len(fracPart) == 0 {
			return canonicalJSONDec{}, false
		}
	}
	var expVal int64
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i >= len(s) {
			return canonicalJSONDec{}, false
		}
		expStr := s[i:]
		parsed, err := strconv.ParseInt(expStr, 10, 64)
		if err != nil {
			return canonicalJSONDec{}, false
		}
		expVal = parsed
		i = len(s)
	}
	if i != len(s) {
		return canonicalJSONDec{}, false
	}

	var buf [maxJSONStartNumericEvalLen]byte
	n := copy(buf[:], intPart)
	n += copy(buf[n:], fracPart)
	digits := buf[:n]

	// Strip leading zeros.
	lead := 0
	for lead < len(digits) && digits[lead] == '0' {
		lead++
	}
	if lead == len(digits) {
		// All zero (-0, 0.0, 0e1000000) canonicalizes identically.
		return canonicalJSONDec{neg: false, sig: "0", exp: 0}, true
	}
	digits = digits[lead:]

	// Strip trailing zeros and adjust exponent safely without int64 wrap.
	trail := 0
	for len(digits) > 0 && digits[len(digits)-1] == '0' {
		digits = digits[:len(digits)-1]
		trail++
	}
	delta := int64(trail) - int64(len(fracPart))
	if delta > 0 && expVal > math.MaxInt64-delta {
		return canonicalJSONDec{}, false
	}
	if delta < 0 && expVal < math.MinInt64-delta {
		return canonicalJSONDec{}, false
	}
	expVal += delta
	return canonicalJSONDec{
		neg: neg,
		sig: string(digits),
		exp: expVal,
	}, true
}

func jsonStartNumbersEqual(a, b json.Number) bool {
	sa, sb := string(a), string(b)
	if sa == sb {
		return true
	}
	// Numbers over 40 characters are compared strictly as text, never calculated.
	if len(sa) > maxJSONStartNumericEvalLen || len(sb) > maxJSONStartNumericEvalLen {
		return false
	}
	if ia, errA := strconv.ParseInt(sa, 10, 64); errA == nil {
		if ib, errB := strconv.ParseInt(sb, 10, 64); errB == nil {
			return ia == ib
		}
	}
	if ua, errA := strconv.ParseUint(sa, 10, 64); errA == nil {
		if ub, errB := strconv.ParseUint(sb, 10, 64); errB == nil {
			return ua == ub
		}
	}
	ca, okA := canonicalJSONDecimal(sa)
	cb, okB := canonicalJSONDecimal(sb)
	return okA && okB && ca == cb
}
