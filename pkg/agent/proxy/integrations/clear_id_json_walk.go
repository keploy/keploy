package integrations

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// DefaultClearIDJSONMaxDepth is the default recursion depth limit for
// AppendJSONClearIDEntries and DecodeAndAppendJSONClearIDEntries when
// ClearIDJSONWalkOptions.MaxDepth == 0.
const DefaultClearIDJSONMaxDepth = 8

// maxClearIDJSONDecodeDepth matches encoding/json's maximum nesting depth so
// token streaming cannot stack-overflow on deeply nested payloads.
const maxClearIDJSONDecodeDepth = 10000

// ClearIDJSONWalkOptions configures deterministic JSON-to-ClearIDEntry walking.
//
// Zero values select safe defaults:
//   - MaxDepth == 0 uses DefaultClearIDJSONMaxDepth (8); set MaxDepth < 0 for
//     unlimited walk depth.
//   - MaxArrayItems <= 0, MaxNodes <= 0, and MaxEntries <= 0 impose no limit.
//   - OverflowOnDepth, OverflowOnArrayTruncate, and OverflowOnNodeCap default
//     to false (caps bound the walk without setting complete=false unless the
//     corresponding OverflowOn* flag is true). MaxEntries always sets
//     complete=false when a non-skipped entry would exceed len(out) >= MaxEntries.
//   - SkipEmptyKeys, SkipEmptyPath, CollapseNestedArraySuffix, TrimValues, and
//     IncludeNull default to false; SkipValue defaults to nil.
type ClearIDJSONWalkOptions struct {
	MaxDepth                  int
	MaxArrayItems             int
	MaxNodes                  int
	MaxEntries                int
	OverflowOnDepth           bool
	OverflowOnArrayTruncate   bool
	OverflowOnNodeCap         bool
	SkipEmptyKeys             bool
	SkipEmptyPath             bool
	CollapseNestedArraySuffix bool
	TrimValues                bool
	IncludeNull               bool
	SkipValue                 func(field, val string) bool
}

type clearIDJSONField struct {
	key string
	val any
}

type clearIDJSONObject []clearIDJSONField

// AppendJSONClearIDEntries walks a decoded JSON value (from encoding/json with
// or without UseNumber) in deterministic sorted map-key order and appends leaf
// ClearIDEntry items to out.
//
// It returns (out, complete), where complete is true unless MaxEntries is
// exceeded by a non-skipped leaf (measured against total len(out)) or a
// configured cap is reached with its corresponding OverflowOn* flag enabled.
// Sorting map[string]any keys guarantees stable slice ordering across rounds so
// order-sensitive caches and capped walks produce identical results on every
// call.
func AppendJSONClearIDEntries(
	out []ClearIDEntry,
	prefix string,
	v any,
	opts ClearIDJSONWalkOptions,
) ([]ClearIDEntry, bool) {
	maxDepth := opts.MaxDepth
	if maxDepth == 0 {
		maxDepth = DefaultClearIDJSONMaxDepth
	}
	w := clearIDJSONWalker{
		opts:     opts,
		maxDepth: maxDepth,
		budget:   opts.MaxNodes,
		complete: true,
		out:      out,
	}
	w.walk(prefix, v, 0)
	return w.out, w.complete
}

// DecodeAndAppendJSONClearIDEntries decodes raw JSON bytes using a streaming
// json.Decoder with UseNumber and walks the decoded value in deterministic
// sorted key order via AppendJSONClearIDEntries.
//
// It requires the entire trimmed input to be valid UTF-8 containing no embedded
// NUL bytes and exactly one JSON value followed by EOF; trailing tokens,
// concatenated JSON documents, and non-JSON suffixes return (out, false, true)
// without modifying out. Duplicate JSON object keys are preserved in
// deterministic order (sorted by key, then original document order) rather than
// silently overwritten by map[string]any.
//
// Because any single valid JSON value (including scalar roots) decodes cleanly,
// callers that only treat JSON objects or arrays as structured payloads should
// keep their leading '{' / '[' check before calling this helper.
func DecodeAndAppendJSONClearIDEntries(
	out []ClearIDEntry,
	prefix string,
	raw []byte,
	opts ClearIDJSONWalkOptions,
) ([]ClearIDEntry, bool, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !utf8.Valid(trimmed) || bytes.IndexByte(trimmed, 0) >= 0 {
		return out, false, true
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return out, false, true
	}
	parsed, ok := decodeOrderedJSONToken(dec, tok, 0)
	if !ok {
		return out, false, true
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return out, false, true
	}
	next, complete := AppendJSONClearIDEntries(out, prefix, parsed, opts)
	return next, true, complete
}

func decodeOrderedJSONToken(dec *json.Decoder, tok json.Token, depth int) (any, bool) {
	delim, isDelim := tok.(json.Delim)
	if !isDelim {
		return tok, true
	}
	if depth >= maxClearIDJSONDecodeDepth {
		return nil, false
	}
	switch delim {
	case '{':
		var fields clearIDJSONObject
		for dec.More() {
			kTok, err := dec.Token()
			if err != nil {
				return nil, false
			}
			key, ok := kTok.(string)
			if !ok {
				return nil, false
			}
			vTok, err := dec.Token()
			if err != nil {
				return nil, false
			}
			val, ok := decodeOrderedJSONToken(dec, vTok, depth+1)
			if !ok {
				return nil, false
			}
			fields = append(fields, clearIDJSONField{key: key, val: val})
		}
		endTok, err := dec.Token()
		if err != nil {
			return nil, false
		}
		if endDelim, ok := endTok.(json.Delim); !ok || endDelim != '}' {
			return nil, false
		}
		return fields, true
	case '[':
		var items []any
		for dec.More() {
			vTok, err := dec.Token()
			if err != nil {
				return nil, false
			}
			val, ok := decodeOrderedJSONToken(dec, vTok, depth+1)
			if !ok {
				return nil, false
			}
			items = append(items, val)
		}
		endTok, err := dec.Token()
		if err != nil {
			return nil, false
		}
		if endDelim, ok := endTok.(json.Delim); !ok || endDelim != ']' {
			return nil, false
		}
		return items, true
	default:
		return nil, false
	}
}

type clearIDJSONWalker struct {
	opts     ClearIDJSONWalkOptions
	maxDepth int
	budget   int
	stopped  bool
	complete bool
	out      []ClearIDEntry
}

func (w *clearIDJSONWalker) walk(prefix string, v any, depth int) {
	if w.stopped {
		return
	}
	if w.opts.MaxNodes > 0 {
		if w.budget <= 0 {
			if w.opts.OverflowOnNodeCap {
				w.complete = false
			}
			w.stopped = true
			return
		}
		w.budget--
	}
	if w.maxDepth > 0 && depth > w.maxDepth {
		if w.opts.OverflowOnDepth {
			w.complete = false
			w.stopped = true
		}
		return
	}
	if v == nil {
		if w.opts.IncludeNull {
			w.emit(prefix, "null")
		}
		return
	}

	switch x := v.(type) {
	case clearIDJSONObject:
		if len(x) == 0 {
			return
		}
		fields := x
		if w.opts.SkipEmptyKeys {
			filtered := make([]clearIDJSONField, 0, len(x))
			for _, f := range x {
				if f.key == "" {
					continue
				}
				filtered = append(filtered, f)
			}
			fields = filtered
		} else if len(x) > 1 {
			copied := make([]clearIDJSONField, len(x))
			copy(copied, x)
			fields = copied
		}
		if len(fields) > 1 {
			sort.SliceStable(fields, func(i, j int) bool {
				return fields[i].key < fields[j].key
			})
		}
		for _, f := range fields {
			next := f.key
			if prefix != "" {
				next = prefix + "." + f.key
			}
			w.walk(next, f.val, depth+1)
			if w.stopped {
				return
			}
		}
	case map[string]any:
		if len(x) == 0 {
			return
		}
		keys := make([]string, 0, len(x))
		for k := range x {
			if w.opts.SkipEmptyKeys && k == "" {
				continue
			}
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			next := k
			if prefix != "" {
				next = prefix + "." + k
			}
			w.walk(next, x[k], depth+1)
			if w.stopped {
				return
			}
		}
	case []any:
		limit := len(x)
		if w.opts.MaxArrayItems > 0 && limit > w.opts.MaxArrayItems {
			limit = w.opts.MaxArrayItems
			if w.opts.OverflowOnArrayTruncate {
				w.complete = false
			}
		}
		arrPath := prefix
		if w.opts.CollapseNestedArraySuffix {
			if arrPath != "" && !strings.HasSuffix(arrPath, "[]") {
				arrPath += "[]"
			}
		} else {
			arrPath = prefix + "[]"
		}
		for i := 0; i < limit; i++ {
			w.walk(arrPath, x[i], depth+1)
			if w.stopped {
				return
			}
		}
	case string:
		w.emit(prefix, x)
	case json.Number:
		w.emit(prefix, x.String())
	case float64:
		w.emit(prefix, strconv.FormatFloat(x, 'g', -1, 64))
	case bool:
		if x {
			w.emit(prefix, "true")
		} else {
			w.emit(prefix, "false")
		}
	}
}

func (w *clearIDJSONWalker) emit(field, val string) {
	if w.stopped {
		return
	}
	if w.opts.SkipEmptyPath && field == "" {
		return
	}
	if w.opts.TrimValues {
		val = strings.TrimSpace(val)
	}
	if val == "" {
		return
	}
	if w.opts.SkipValue != nil && w.opts.SkipValue(field, val) {
		return
	}
	if w.opts.MaxEntries > 0 && len(w.out) >= w.opts.MaxEntries {
		w.complete = false
		w.stopped = true
		return
	}
	w.out = append(w.out, ClearIDEntry{Field: field, Value: val})
}
