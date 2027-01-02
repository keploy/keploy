package report

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"go.keploy.io/server/v3/pkg/models"
)

// GenerateTableDiff creates a human-readable key-value diff for two JSON strings.
// (JSON-only, compact "Path / Old / New" style.)
func GenerateTableDiff(expected, actual string) (string, error) {
	exp, err1 := parseJSONLoose(expected)
	act, err2 := parseJSONLoose(actual)
	if err1 != nil || err2 != nil {
		return "", fmt.Errorf("cannot parse JSON (expectedErr=%v, actualErr=%v)", err1, err2)
	}

	aMap := map[string]string{}
	bMap := map[string]string{}
	aFilled := map[string]string{}
	bFilled := map[string]string{}
	flattenToMap(exp, "", aMap, aFilled)
	flattenToMap(act, "", bMap, bFilled)

	keysSet := map[string]struct{}{}
	for k := range aMap {
		keysSet[k] = struct{}{}
	}
	for k := range bMap {
		keysSet[k] = struct{}{}
	}

	keys := make([]string, 0, len(keysSet))
	for k := range keysSet {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var sb strings.Builder

	hasDiffs := false
	for _, k := range keys {
		av, aok := aMap[k]
		bv, bok := bMap[k]

		// Only report on differences
		if aok && bok && av == bv {
			continue
		}
		// An empty container that the other side filled, or the reverse: the
		// rows of the elements it gained or lost say so.
		if aok && !bok && bFilled[k] == av || !aok && bok && aFilled[k] == bv {
			continue
		}

		hasDiffs = true
		path := unescapePathKey(strings.TrimPrefix(k, "$."))

		sb.WriteString(fmt.Sprintf("Path: %s\n", path))
		if aok && bok { // Modified
			sb.WriteString(fmt.Sprintf("  Expected: %s\n", av))
			sb.WriteString(fmt.Sprintf("  Actual: %s\n\n", bv))
		} else if aok { // Removed
			sb.WriteString(fmt.Sprintf("  Expected: %s\n", av))
			sb.WriteString("  Actual: <removed>\n\n")
		} else { // Added
			sb.WriteString("  Expected: <added>\n")
			sb.WriteString(fmt.Sprintf("  Actual: %s\n\n", bv))
		}
	}

	if !hasDiffs {
		return "No differences found in JSON body after flattening.", nil
	}

	return strings.TrimSpace(sb.String()), nil
}

// parseJSONLoose parses a JSON string into an interface{}, using UseNumber to preserve number precision.
// If it isn't valid JSON, return the original string so callers can still diff safely.
func parseJSONLoose(s string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v any
	err := dec.Decode(&v)
	if err != nil {
		return s, nil
	}

	// Check if there's any trailing content that would make it invalid JSON
	var trailing any
	if dec.Decode(&trailing) == nil {
		// There was trailing content, so return the original string
		return s, nil
	}

	return v, nil
}

// flattenToMap recursively flattens a JSON-like structure into a map of path -> value strings.
// An empty container is a value of its own, "{}" or "[]". A container that holds
// something has no value; filled gets its path and what it would be if empty.
func flattenToMap(v any, base string, out, filled map[string]string) {
	switch x := v.(type) {
	case map[string]any:
		if len(x) == 0 {
			putEmpty(out, base, "{}")
			return
		}
		filled[pathWithDollar(base)] = "{}"
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			// A key's own "." or "[" is escaped: a key named "a.b" is no
			// child of a key named "a", and its value no child's value.
			next := escapePathKey(k)
			if base != "" {
				next = base + "." + escapePathKey(k)
			}
			flattenToMap(x[k], next, out, filled)
		}
	case []any:
		if len(x) == 0 {
			putEmpty(out, base, "[]")
			return
		}
		filled[pathWithDollar(base)] = "[]"
		for i, it := range x {
			next := fmt.Sprintf("%s[%d]", base, i)
			if base == "" {
				// Handle root-level arrays
				next = fmt.Sprintf("$[%d]", i)
			}
			flattenToMap(it, next, out, filled)
		}
	default:
		js, err := json.Marshal(x)
		if err != nil {
			js = []byte(fmt.Sprintf("%v", x))
		}
		out[pathWithDollar(base)] = string(js)
	}
}

// putEmpty records an empty container, unless its path has a value already: the
// key "a.b" has the path of a "b" inside "a", and an empty container there must
// not hide a change to that value.
func putEmpty(out map[string]string, base, container string) {
	path := pathWithDollar(base)
	if _, taken := out[path]; !taken {
		out[path] = container
	}
}

// escapePathKey escapes the path syntax a JSON key may carry: its own "." and
// "[" are written "\\." and "\\[", and a "\\" it holds is doubled, so the key
// stays one path segment. A key named "a.b" then flattens to the path
// "$.a\\.b" and a member "b" of an object "a" to "$.a.b": the two are different
// fields, and a document holding one of them against a document holding the
// other is a difference, not the same value written two ways. unescapePathKey
// writes the path back for the report.
func escapePathKey(k string) string {
	if !strings.ContainsAny(k, ".[\\") {
		return k
	}
	return pathKeyEscaper.Replace(k)
}

var pathKeyEscaper = strings.NewReplacer(`\`, `\\`, `.`, `\.`, `[`, `\[`)

// unescapePathKey is escapePathKey's reverse: a path as the report prints it.
func unescapePathKey(p string) string {
	if strings.IndexByte(p, '\\') < 0 {
		return p
	}
	var b strings.Builder
	b.Grow(len(p))
	for i := 0; i < len(p); i++ {
		if p[i] == '\\' && i+1 < len(p) {
			switch p[i+1] {
			case '\\', '.', '[':
				b.WriteByte(p[i+1])
				i++
				continue
			}
		}
		b.WriteByte(p[i])
	}
	return b.String()
}

// pathWithDollar ensures the path starts with a '$' for consistency.
func pathWithDollar(base string) string {
	if base == "" {
		return "$"
	}
	if strings.HasPrefix(base, "$") {
		return base
	}
	return "$." + base
}

// -------------------- Non-JSON (gRPC) compact diff --------------------

// GeneratePlainOldNewDiff emits the old compact "Path / Expected / Actual" diff for non-JSON bodies.
// For large payloads it prints short previews around the first difference, plus lengths,
// so we avoid spewing megabytes while keeping the exact original lines/labels.
func GeneratePlainOldNewDiff(expected, actual string, bodyType models.BodyType) string {
	if expected == actual {
		return "No differences found in body."
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Path: %s\n", bodyType))
	sb.WriteString(fmt.Sprintf("  Expected: %s\n", escapeOneLine(expected)))
	sb.WriteString(fmt.Sprintf("  Actual: %s\n", escapeOneLine(actual)))
	return strings.TrimSpace(sb.String())
}

// escapeOneLine keeps output single-line and safe for terminals.
func escapeOneLine(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if c >= 32 && c < 127 {
				b.WriteByte(c)
			} else {
				fmt.Fprintf(&b, "\\x%02X", c)
			}
		}
	}
	return b.String()
}
