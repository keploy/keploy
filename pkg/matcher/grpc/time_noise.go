package grpc

import (
	"bytes"
	"encoding/json"
	"slices"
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
// header and trailer (using ExactHeaderNoiseKey so "date" never substring-
// matches lookalike headers), and every body field whose values ALL read as
// times by shape alone (pkg.IsTime: a date-formatted string, or a number
// within a day of now read as epoch nanoseconds), plus every
// google.protobuf.Timestamp-shaped message (a field 1 of seconds within a day
// of now, an optional field 2 of nanoseconds, nothing else).
//
// A body field is named by its field-number path ("body.3.1"), the key the
// matcher reads protoscope noise by (protoscopeNoisePaths); one path names
// the field in every message of a stream. A body the recorder kept as JSON
// is named by its JSON path, as an HTTP body is.
//
// The keys come sorted, so the file written is the same each time.
func TimeShapedNoise(resp models.GrpcResp) []string {
	return TimeShapedNoiseAt(resp, time.Now())
}

// TimeShapedNoiseAt is TimeShapedNoise anchored at ref so historical gRPC
// recordings with epoch-nanosecond or google.protobuf.Timestamp fields near
// their recorded timestamp are also recognized at write/replay time (Case 37n).
func TimeShapedNoiseAt(resp models.GrpcResp, ref time.Time) []string {
	keys, _ := TimeShapedNoiseWithContextAt(resp, ref)
	return keys
}

// TimeShapedNoiseWithContextAt returns the sorted time-shaped noise keys for
// resp anchored at ref plus the non-time JSON body leaf paths (so write-time
// persistence can avoid global/substring leakage onto non-time fields in the
// same JSON body).
func TimeShapedNoiseWithContextAt(resp models.GrpcResp, ref time.Time) (out []string, nonTimeJSONPaths []string) {
	if ref.IsZero() {
		ref = time.Now()
	}
	keys := map[string]bool{}
	for _, side := range []map[string]string{resp.Headers.OrdinaryHeaders, resp.TrailersAsRead().OrdinaryHeaders} {
		for name, v := range side {
			if skippedMetadata[strings.ToLower(name)] || models.IsProtectedHeader(name) {
				continue
			}
			if pkg.IsTimeAt(v, ref) {
				keys[matcher.ExactHeaderNoiseKey(name)] = true
			}
		}
	}
	protoStats := map[string]*protoPathStat{}
	nonTimeSet := map[string]struct{}{}
	flatAll := map[string][]string{}
	var jsonDocs []interface{}
	for _, m := range resp.AllMessages() {
		body := strings.TrimSpace(m.DecodedData)
		if body == "" {
			continue
		}
		if json.Valid([]byte(body)) {
			dec := json.NewDecoder(bytes.NewBufferString(body))
			dec.UseNumber()
			var doc interface{}
			if err := dec.Decode(&doc); err == nil {
				jsonDocs = append(jsonDocs, doc)
				flattenJSON(doc, "", flatAll)
			}
			continue
		}
		collectProtoscopeTimeStats(body, "", 0, ref, false, protoStats, nil)
	}
	for rel, vals := range flatAll {
		if rel != "" && !allTimeAt(vals, ref) {
			nonTimeSet[rel] = struct{}{}
		}
	}
	if len(jsonDocs) > 0 {
		for _, rel := range matcher.CollapseIDKeyedPaths(jsonDocs, func(rel string) bool { return allTimeAt(flatAll[rel], ref) }) {
			keys["body."+rel] = true
		}
	}
	for path, st := range protoStats {
		if st.timeCount > 0 && st.nonTimeCount == 0 && !st.mixedKind {
			keys["body."+path] = true
		}
	}
	out = make([]string, 0, len(keys))
	for k := range keys {
		out = append(out, k)
	}
	sort.Strings(out)
	for p := range nonTimeSet {
		nonTimeJSONPaths = append(nonTimeJSONPaths, p)
	}
	sort.Strings(nonTimeJSONPaths)
	return out, nonTimeJSONPaths
}

func grpcExpRef(tc *models.TestCase) time.Time {
	expRef := tc.GrpcResp.Timestamp
	if expRef.IsZero() && tc.Created > 0 {
		expRef = time.Unix(tc.Created, 0)
	}
	if expRef.IsZero() {
		expRef = time.Now()
	}
	return expRef
}

// ProtoscopeNoiseCovers reports whether bodyNoise already carries any entry
// covering protoscope field path (equal, ancestor, descendant, or whole
// decoded_data), across exact/body./decoded_data. spellings (Case 37n).
func ProtoscopeNoiseCovers(bodyNoise map[string][]string, path string) bool {
	target := normalizeProtoscopeNoiseKey(path)
	if target == "" {
		return false
	}
	for k := range bodyNoise {
		norm := normalizeProtoscopeNoiseKey(k)
		if norm == "" {
			continue
		}
		if norm == "decoded_data" {
			return true
		}
		if norm == target || strings.HasPrefix(target, norm+".") || strings.HasPrefix(norm, target+".") {
			return true
		}
	}
	return false
}

func normalizeProtoscopeNoiseKey(k string) string {
	s := k
	if cut, ok := strings.CutPrefix(s, matcher.ExactKeyPrefix); ok {
		s = cut
	}
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimPrefix(s, "body.")
	if s == "decoded_data" {
		return "decoded_data"
	}
	s = strings.TrimPrefix(s, "decoded_data.")
	return s
}

// forgiveUnlearnedTimeMetadata forgives VALUE drift on gRPC response headers
// and trailers whose recorded and live values BOTH read as times when no
// explicit/learned noise pattern kept that path and the header is not in
// skippedMetadata (Case 37n). Applied directly on differences +
// result.HeadersResult/TrailerResult by exact block and key so headers never
// substring-match lookalikes and never cross-forgive missing headers against
// unexpected trailers.
func forgiveUnlearnedTimeMetadata(
	tc *models.TestCase,
	differences map[string]grpcDiff,
	keptPaths map[string]bool,
	headerRows, trailerRows map[string]int,
	result *models.Result,
) {
	if tc == nil || result == nil {
		return
	}
	expRef := grpcExpRef(tc)
	for path, diff := range differences {
		if !isMetadataDiffKey(path) || keptPaths[path] || diff.missing {
			continue
		}
		name, ok := grpcMetadataName(path)
		if !ok || skippedMetadata[strings.ToLower(name)] || models.IsProtectedHeader(name) {
			continue
		}
		row, inRow := headerRows[path]
		rows := result.HeadersResult
		if strings.HasPrefix(path, "trailers.") {
			row, inRow = trailerRows[path]
			rows = result.TrailerResult
		}
		if !inRow || rows[row].Expected.Value == nil || rows[row].Actual.Value == nil {
			continue
		}
		if pkg.IsTimeAt(diff.Expected, expRef) && pkg.IsTime(diff.Actual) {
			delete(differences, path)
			rows[row].Normal = true
		}
	}
}

// addUnlearnedMessageTimeNoise returns bodyNoise (cloned lazily) augmented for
// a SINGLE gRPC message pair (expBody, actBody) with unlearned time-shaped
// body fields whose recorded and live occurrences ALL read as times of the
// same wire/scalar kind and differ (Case 37n). Evaluated per message so a time
// field in stream message 0 never excuses a non-time corruption in stream
// message 1.
func addUnlearnedMessageTimeNoise(
	expBody, actBody string,
	expRef time.Time,
	bodyNoise map[string][]string,
	ignoreOrdering bool,
) map[string][]string {
	expTrim := strings.TrimSpace(expBody)
	actTrim := strings.TrimSpace(actBody)
	if expTrim == "" || actTrim == "" || expTrim == actTrim {
		return bodyNoise
	}
	if ProtoscopeNoiseCovers(bodyNoise, "decoded_data") {
		return bodyNoise
	}
	expJSON := json.Valid([]byte(expTrim))
	actJSON := json.Valid([]byte(actTrim))
	if expJSON && actJSON {
		return matcher.AddUnlearnedJSONTimeNoise(expTrim, actTrim, expRef, bodyNoise, ignoreOrdering)
	}
	if expJSON || actJSON {
		return bodyNoise
	}

	expStats := map[string]*protoPathStat{}
	actStats := map[string]*protoPathStat{}
	unsafe := map[string]bool{}
	collectProtoscopeTimeStats(expTrim, "", 0, expRef, ignoreOrdering, expStats, unsafe)
	collectProtoscopeTimeStats(actTrim, "", 0, time.Now(), ignoreOrdering, actStats, unsafe)
	if !ignoreOrdering {
		markOrderedProtoPresenceMismatch(expTrim, actTrim, "", 0, unsafe)
	}

	out := bodyNoise
	cloned := false
	for p, es := range expStats {
		if es.timeCount == 0 || es.nonTimeCount > 0 || es.mixedKind || unsafe[p] {
			continue
		}
		as := actStats[p]
		if as == nil || as.timeCount == 0 || as.nonTimeCount > 0 || as.mixedKind || as.timeCount != es.timeCount || as.kind != es.kind {
			continue
		}
		if slices.Equal(es.vals, as.vals) {
			continue
		}
		if ProtoscopeNoiseCovers(bodyNoise, p) {
			continue
		}
		if !cloned {
			out = matcher.CloneNoiseMap(bodyNoise)
			cloned = true
		}
		out[p] = []string{}
	}
	return out
}

const (
	protoKindString    uint8 = 1
	protoKindVarint    uint8 = 2
	protoKindI64       uint8 = 3
	protoKindI32       uint8 = 4
	protoKindZigZag    uint8 = 5
	protoKindTimestamp uint8 = 6
)

type protoPathStat struct {
	timeCount    int
	nonTimeCount int
	kind         uint8
	mixedKind    bool
	vals         []string
}

func (s *protoPathStat) recordKind(k uint8) {
	if s.kind == 0 {
		s.kind = k
	} else if s.kind != k {
		s.mixedKind = true
	}
}

func getProtoStat(stats map[string]*protoPathStat, path string) *protoPathStat {
	st := stats[path]
	if st == nil {
		st = &protoPathStat{}
		stats[path] = st
	}
	return st
}

func protoscopeScalarKind(block string) uint8 {
	v := strings.TrimSpace(block)
	if i := strings.Index(v, ":"); i >= 0 {
		v = strings.TrimSpace(v[i+1:])
	}
	v = strings.TrimSpace(stripProtoscopeComments(v))
	if strings.HasPrefix(v, "{") && strings.HasSuffix(v, "}") {
		if _, ok := joinQuotedPieces(strings.TrimSpace(v[1 : len(v)-1])); ok {
			return protoKindString
		}
	}
	switch {
	case strings.HasSuffix(v, "i64"):
		return protoKindI64
	case strings.HasSuffix(v, "i32"):
		return protoKindI32
	case strings.HasSuffix(v, "z"):
		return protoKindZigZag
	default:
		return protoKindVarint
	}
}

func collectProtoscopeTimeStats(s, prefix string, depth int, ref time.Time, ignoreOrdering bool, stats map[string]*protoPathStat, unsafe map[string]bool) map[string]int {
	var seen map[string]int
	if ignoreOrdering {
		seen = map[string]int{}
	}
	if depth > maxCanonDepth || len(s) > maxCanonBytes {
		return seen
	}
	type subMsgEntry struct {
		path  string
		inner string
	}
	subMsgsByField := map[int][]subMsgEntry{}
	for _, block := range splitTopLevelBlocks(strings.TrimSpace(s)) {
		block = strings.TrimLeft(block, " \t")
		n := blockFieldNumber(block)
		if n < 0 {
			continue
		}
		path := fieldPath(prefix, n)
		if ignoreOrdering {
			seen[path]++
		}
		inner, nested := nestedMessage(block)
		st := getProtoStat(stats, path)
		if !nested {
			val := protoscopeValue(block)
			if pkg.IsTimeAt(val, ref) {
				st.timeCount++
				st.recordKind(protoscopeScalarKind(block))
				st.vals = append(st.vals, val)
			} else {
				st.nonTimeCount++
			}
			continue
		}
		if isTimestampMessageAt(inner, ref) {
			st.timeCount++
			st.recordKind(protoKindTimestamp)
			st.vals = append(st.vals, strings.TrimSpace(inner))
			continue
		}
		if text, ok := messageAsText(inner); ok && strings.TrimSpace(text) == text && pkg.IsTimeAt(text, ref) {
			st.timeCount++
			st.recordKind(protoKindString)
			st.vals = append(st.vals, text)
			continue
		}
		st.nonTimeCount++
		subMsgsByField[n] = append(subMsgsByField[n], subMsgEntry{path: path, inner: inner})
	}
	for _, entries := range subMsgsByField {
		if !ignoreOrdering {
			for _, ent := range entries {
				collectProtoscopeTimeStats(ent.inner, ent.path, depth+1, ref, false, stats, unsafe)
			}
			continue
		}
		elemFreq := map[string]int{}
		firstCount := map[string]int{}
		countMismatch := map[string]bool{}
		for _, ent := range entries {
			childSeen := collectProtoscopeTimeStats(ent.inner, ent.path, depth+1, ref, true, stats, unsafe)
			for sp, cnt := range childSeen {
				seen[sp] += cnt
				elemFreq[sp]++
				if prev, ok := firstCount[sp]; !ok {
					firstCount[sp] = cnt
				} else if prev != cnt {
					countMismatch[sp] = true
				}
			}
		}
		if unsafe != nil && len(entries) > 1 {
			for sp, freq := range elemFreq {
				if freq < len(entries) || countMismatch[sp] {
					unsafe[sp] = true
				}
			}
		}
	}
	return seen
}

func markProtoSubtreeUnsafe(s, prefix string, depth int, unsafe map[string]bool) {
	if prefix != "" {
		unsafe[prefix] = true
	}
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
		unsafe[path] = true
		if inner, nested := nestedMessage(block); nested {
			markProtoSubtreeUnsafe(inner, path, depth+1, unsafe)
		}
	}
}

func groupBlocksByField(s string) map[int][]string {
	out := map[int][]string{}
	for _, block := range splitTopLevelBlocks(strings.TrimSpace(s)) {
		block = strings.TrimLeft(block, " \t")
		n := blockFieldNumber(block)
		if n < 0 {
			continue
		}
		out[n] = append(out[n], block)
	}
	return out
}

func markOrderedProtoPresenceMismatch(expS, actS, prefix string, depth int, unsafe map[string]bool) {
	if depth > maxCanonDepth || len(expS) > maxCanonBytes || len(actS) > maxCanonBytes {
		return
	}
	expByField := groupBlocksByField(expS)
	actByField := groupBlocksByField(actS)
	seenField := map[int]bool{}
	for n := range expByField {
		seenField[n] = true
	}
	for n := range actByField {
		seenField[n] = true
	}
	for n := range seenField {
		path := fieldPath(prefix, n)
		eb := expByField[n]
		ab := actByField[n]
		if len(eb) != len(ab) {
			unsafe[path] = true
			for _, b := range eb {
				if inner, nested := nestedMessage(b); nested {
					markProtoSubtreeUnsafe(inner, path, depth+1, unsafe)
				}
			}
			for _, b := range ab {
				if inner, nested := nestedMessage(b); nested {
					markProtoSubtreeUnsafe(inner, path, depth+1, unsafe)
				}
			}
			continue
		}
		for i := range eb {
			eInner, eNested := nestedMessage(eb[i])
			aInner, aNested := nestedMessage(ab[i])
			if eNested && aNested {
				markOrderedProtoPresenceMismatch(eInner, aInner, path, depth+1, unsafe)
			} else if eNested != aNested {
				unsafe[path] = true
				if eNested {
					markProtoSubtreeUnsafe(eInner, path, depth+1, unsafe)
				}
				if aNested {
					markProtoSubtreeUnsafe(aInner, path, depth+1, unsafe)
				}
			}
		}
	}
}

// isTimestampMessageAt reports whether a message reads as a
// google.protobuf.Timestamp near ref: field 1, seconds since the epoch within a
// day of ref, and at most a field 2 of nanoseconds beside it.
func isTimestampMessageAt(inner string, ref time.Time) bool {
	var seconds, nanos *int64
	for _, block := range splitTopLevelBlocks(strings.TrimSpace(inner)) {
		block = strings.TrimLeft(block, " \t")
		if protoscopeScalarKind(block) != protoKindVarint {
			return false
		}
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
	if ref.IsZero() {
		ref = time.Now()
	}
	d := ref.Sub(time.Unix(*seconds, 0))
	return d < 24*time.Hour && d > -24*time.Hour
}

func allTimeAt(vals []string, ref time.Time) bool {
	if len(vals) == 0 {
		return false
	}
	for _, v := range vals {
		if !pkg.IsTimeAt(v, ref) {
			return false
		}
	}
	return true
}

// flattenJSON lists every scalar of a JSON document by its dotted path, the
// form body noise names it by.
func flattenJSON(v interface{}, prefix string, out map[string][]string) {
	switch t := v.(type) {
	case map[string]interface{}:
		if len(t) == 0 && prefix != "" {
			out[prefix] = append(out[prefix], "")
			return
		}
		for k, c := range t {
			p := k
			if prefix != "" {
				p = prefix + "." + k
			}
			flattenJSON(c, p, out)
		}
	case []interface{}:
		if len(t) == 0 && prefix != "" {
			out[prefix] = append(out[prefix], "")
			return
		}
		for _, c := range t {
			flattenJSON(c, prefix, out)
		}
	case string:
		out[prefix] = append(out[prefix], t)
	case json.Number:
		out[prefix] = append(out[prefix], t.String())
	case float64:
		out[prefix] = append(out[prefix], strconv.FormatFloat(t, 'f', -1, 64))
	default:
		if prefix != "" {
			out[prefix] = append(out[prefix], "")
		}
	}
}
