package grpc

import (
	"fmt"
	"sort"
	"strings"

	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
)

// AddedFieldsOnly reports whether a gRPC answer that failed its comparison
// differs from its recording only by fields it added: the grpc-status, the
// message count and every custom header and trailer as recorded (result,
// the comparison's, has no difference standing there), and in each message
// every recorded field, the ones noise excuses aside, present at its place
// with its recorded value, at least one field more in some message. added
// names the fields the answer added, by message and field-number path.
//
// It cannot say whether a field is new: proto3 writes no field at its zero
// value, so a value that left zero (0 to 50, "" to "declined", a list gaining
// an element) reads as added too. The replay passes such an answer only when
// the proto the case was recorded with defines none of them (a field the
// build added since); see the replay's additive auto-pass.
//
// Repeated fields are compared as the comparison compares them: a map's
// entries (WithUnorderedFieldSet) in any order, a list -- a repeated
// scalar's elements too, however packed (WithPackedFieldSet) -- in any
// order when ignoreOrdering (as the proven switch leaves it), else in order.
func AddedFieldsOnly(tc *models.TestCase, actual *models.GrpcResp, noiseConfig map[string]map[string][]string, result *models.Result, ignoreOrdering bool, opts ...MatchOption) (added []AddedField, ok bool) {
	var mo matchOptions
	for _, o := range opts {
		o(&mo)
	}
	ignoreOrdering = matcher.ResponseIgnoreOrdering(ignoreOrdering)
	if result == nil || !result.StatusCode.Normal {
		return nil, false
	}
	for _, rows := range [][]models.HeaderResult{result.HeadersResult, result.TrailerResult} {
		for _, r := range rows {
			if !r.Normal {
				return nil, false
			}
		}
	}
	for _, b := range result.BodyResult {
		// A message's length follows its data (an added field makes it
		// longer); a compression flag does not. (The message count is
		// compared below.)
		if !b.Normal && b.Type == models.GrpcCompression {
			return nil, false
		}
	}
	bodyNoise := matcher.CloneNoiseMap(noiseConfig["body"])
	tcBody, _, _ := matcher.SplitNoise(tc.Noise, nil)
	for k, v := range tcBody {
		bodyNoise[k] = v
	}
	paths, _ := protoscopeNoisePaths(bodyNoise)
	expMsgs, actMsgs := tc.GrpcResp.AllMessages(), actual.AllMessages()
	if len(expMsgs) != len(actMsgs) {
		return nil, false
	}
	for i := range expMsgs {
		e, a := canonicalizePair(stripNoisyBlocks(expMsgs[i].DecodedData, paths, 0), stripNoisyBlocks(actMsgs[i].DecodedData, paths, 0), !ignoreOrdering, canonOrder{unordered: mo.unordered, packed: mo.packed})
		el, ok1 := fieldValues(e)
		al, ok2 := fieldValues(a)
		if !ok1 || !ok2 {
			return nil, false
		}
		for p, v := range el {
			if av, found := al[p]; !found || av != v {
				return nil, false
			}
		}
		for p := range al {
			if _, found := el[p]; !found {
				added = append(added, AddedField{Message: i, Path: p})
			}
		}
	}
	sort.Slice(added, func(a, b int) bool { return added[a].String() < added[b].String() })
	return added, len(added) > 0
}

// AddedField is a field an answer holds that its recording does not: in
// message Message, at Path, its field numbers with each one's occurrence
// ("3#0.2#1").
type AddedField struct {
	Message int
	Path    string
}

func (f AddedField) String() string { return fmt.Sprintf("message %d field %s", f.Message, f.Path) }

// fieldValues is each field of a protoscope message that is not a message,
// by its field-number path with the occurrence of each repeated field
// ("3#1.2#0"), and its value as a pattern reads it; a message field is
// listed too (its value ""), so a message the answer added is a field added.
func fieldValues(s string) (map[string]string, bool) {
	out := map[string]string{}
	return out, valuesOf(s, "", 0, out)
}

func valuesOf(s, prefix string, depth int, out map[string]string) bool {
	if depth > maxCanonDepth || len(s) > maxCanonBytes {
		return false
	}
	seen := map[int]int{}
	for _, block := range splitTopLevelBlocks(strings.TrimSpace(s)) {
		block = strings.TrimLeft(block, " \t")
		n := blockFieldNumber(block)
		if n < 0 {
			continue
		}
		path := fmt.Sprintf("%d#%d", n, seen[n])
		seen[n]++
		if prefix != "" {
			path = prefix + "." + path
		}
		if mark := strings.TrimSpace(block[strings.IndexByte(block, ':')+1:]); strings.HasPrefix(mark, noiseMark) {
			// A value its noise pattern allowed (stripNoisyBlocks): equal
			// only to the same mark, never to a value written 0.
			out[path] = mark
			continue
		}
		if inner, nested := nestedMessage(block); nested && allFields(inner) {
			out[path] = ""
			if !valuesOf(inner, path, depth+1, out) {
				return false
			}
			continue
		} else if nested {
			// Braces around what is no message of fields (bytes as hex, a
			// packed list): the field's value, compared whole.
			out[path] = normalizeWhitespace(inner)
			continue
		}
		out[path] = protoscopeValue(block)
	}
	return true
}

// allFields reports whether every block of a braced value is a field
// ("N: …"): a message, not bytes written as hex or a packed list.
func allFields(inner string) bool {
	for _, block := range splitTopLevelBlocks(strings.TrimSpace(inner)) {
		block = strings.TrimSpace(block)
		if block == "" || strings.HasPrefix(block, "#") {
			continue
		}
		if blockFieldNumber(block) < 0 {
			return false
		}
	}
	return true
}
