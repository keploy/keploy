package grpc

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
)

// TimeShapedNoise is the noise keploy writes for a recorded gRPC answer
// whose values read as times, as an HTTP answer's are written
// (testdb.addTimeShapedNoise): match-anything entries for every response
// header and trailer, and every body field, whose value is a time by its
// shape alone (pkg.IsTime: a date-formatted string, or a number within a day
// of now read as epoch nanoseconds), plus every google.protobuf.Timestamp-
// shaped message (a field 1 of seconds within a day of now, an optional
// field 2 of nanoseconds, nothing else).
//
// A body field is named by its field-number path ("body.3.1"), the key the
// matcher reads protoscope noise by (protoscopeNoisePaths); one path names
// the field in every message of a stream. A body the recorder kept as JSON
// is named by its JSON path, as an HTTP body is.
//
// The keys come sorted, so the file written is the same each time.
func TimeShapedNoise(resp models.GrpcResp) []string {
	keys := map[string]bool{}
	for _, side := range []map[string]string{resp.Headers.OrdinaryHeaders, resp.TrailersAsRead().OrdinaryHeaders} {
		for name, v := range side {
			if skippedMetadata[strings.ToLower(name)] {
				continue
			}
			if pkg.IsTime(v) {
				keys["header."+strings.ToLower(name)] = true
			}
		}
	}
	for _, m := range resp.AllMessages() {
		body := strings.TrimSpace(m.DecodedData)
		if body == "" {
			continue
		}
		if json.Valid([]byte(body)) {
			var doc interface{}
			if err := json.Unmarshal([]byte(body), &doc); err == nil {
				flat := map[string][]string{}
				flattenJSON(doc, "", flat)
				for _, rel := range matcher.CollapseIDKeyedPaths(doc, func(rel string) bool { return anyTime(flat[rel]) }) {
					keys["body."+rel] = true
				}
			}
			continue
		}
		timeFields(body, "", 0, keys)
	}
	out := make([]string, 0, len(keys))
	for k := range keys {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// timeFields adds the field-number path of every time-shaped field of a
// protoscope message to keys.
func timeFields(s, prefix string, depth int, keys map[string]bool) {
	if depth > maxCanonDepth || len(s) > maxCanonBytes {
		return
	}
	for _, block := range splitTopLevelBlocks(strings.TrimSpace(s)) {
		block = strings.TrimLeft(block, " \t")
		n := blockFieldNumber(block)
		if n < 0 {
			continue
		}
		path := fieldPath(prefix, n)
		inner, nested := nestedMessage(block)
		if !nested {
			if pkg.IsTime(protoscopeValue(block)) {
				keys["body."+path] = true
			}
			continue
		}
		if isTimestampMessage(inner) {
			keys["body."+path] = true
			continue
		}
		if text, ok := messageAsText(inner); ok && strings.TrimSpace(text) == text && pkg.IsTime(text) {
			// A time string protoscope read as a message (its digits
			// happened to parse as fields): a time by its text. A
			// message whose tag and length bytes are spaces (a 10-byte
			// date string in a wrapper, read as "\n\n2024-12-15") is not
			// one: its field is the time, found below.
			keys["body."+path] = true
			continue
		}
		timeFields(inner, path, depth+1, keys)
	}
}

// nestedMessage is the inside of a block's braces when they hold a message,
// not a string (protoscope writes a string as quoted pieces in braces).
func nestedMessage(block string) (string, bool) {
	open := indexFirstOpenBrace(block)
	if open < 0 {
		return "", false
	}
	closeIdx := findMatchingCloseBrace(block, open)
	if closeIdx <= open {
		return "", false
	}
	inner := block[open+1 : closeIdx]
	if _, isString := joinQuotedPieces(strings.TrimSpace(inner)); isString {
		return "", false
	}
	return inner, true
}

// isTimestampMessage reports whether a message reads as a
// google.protobuf.Timestamp of now: field 1, seconds since the epoch within a
// day of now, and at most a field 2 of nanoseconds beside it.
func isTimestampMessage(inner string) bool {
	var seconds, nanos *int64
	for _, block := range splitTopLevelBlocks(strings.TrimSpace(inner)) {
		block = strings.TrimLeft(block, " \t")
		v, err := strconv.ParseInt(protoscopeValue(block), 10, 64)
		if err != nil {
			return false
		}
		switch blockFieldNumber(block) {
		case 1:
			if seconds != nil {
				return false
			}
			seconds = &v
		case 2:
			if nanos != nil || v < 0 || v >= 1e9 {
				return false
			}
			nanos = &v
		default:
			return false
		}
	}
	if seconds == nil {
		return false
	}
	d := time.Since(time.Unix(*seconds, 0))
	return d < 24*time.Hour && d > -24*time.Hour
}

func anyTime(vals []string) bool {
	for _, v := range vals {
		if pkg.IsTime(v) {
			return true
		}
	}
	return false
}

// flattenJSON lists every scalar of a JSON document by its dotted path, the
// form body noise names it by.
func flattenJSON(v interface{}, prefix string, out map[string][]string) {
	switch t := v.(type) {
	case map[string]interface{}:
		for k, c := range t {
			p := k
			if prefix != "" {
				p = prefix + "." + k
			}
			flattenJSON(c, p, out)
		}
	case []interface{}:
		for _, c := range t {
			flattenJSON(c, prefix, out)
		}
	case nil:
	default:
		b, _ := json.Marshal(t)
		s := string(b)
		if str, ok := t.(string); ok {
			s = str
		}
		out[prefix] = append(out[prefix], s)
	}
}
