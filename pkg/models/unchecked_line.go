package models

import (
	"fmt"
	"sort"
	"strings"
)

// UncheckedLine is the report's line for test's background writes answered by
// their kind (AnswerByKind): how many, where (inside its window,
// or in the gap before it), and of which write kinds, in the order they were
// first answered; "" when answers holds none. keploy test prints it as each
// set ends, and keploy report under the test's status, from the test's
// TestResult.Answers.
//
//	post-url-1: 1 background write answered inside its window, unchecked (Mongo insert keploy.events)
func UncheckedLine(test string, answers []UnmatchedCall) string {
	type where struct {
		n     int
		kinds []string
		count map[string]int
	}
	inside, gap := &where{count: map[string]int{}}, &where{count: map[string]int{}}
	for _, a := range answers {
		if a.Answer != AnswerByKind {
			continue
		}
		w := inside
		if a.Kind == MissOutsideTest {
			w = gap
		}
		kind := a.WriteKind
		if kind == "" {
			kind = a.Protocol
		}
		w.n++
		if w.count[kind] == 0 {
			w.kinds = append(w.kinds, kind)
		}
		w.count[kind]++
	}
	var parts []string
	for _, w := range []struct {
		*where
		place string
	}{{inside, "inside its window"}, {gap, "in the gap before it"}} {
		if w.n == 0 {
			continue
		}
		kinds := make([]string, 0, len(w.kinds))
		for _, k := range w.kinds {
			if c := w.count[k]; c > 1 {
				k = fmt.Sprintf("%s x%d", k, c)
			}
			kinds = append(kinds, k)
		}
		noun := "writes"
		if w.n == 1 {
			noun = "write"
		}
		parts = append(parts, fmt.Sprintf("%d background %s answered %s, unchecked (%s)", w.n, noun, w.place, strings.Join(kinds, ", ")))
	}
	if len(parts) == 0 {
		return ""
	}
	return test + ": " + strings.Join(parts, "; ")
}

// BeforeWriteLines are the report's lines for test's reads answered from
// before a write the replay had not made yet (AnswerBeforeUnmadeWrite), one
// per read, in the order they were answered: the call, then the agent's
// sentence naming the write and the recording that answered (NextSteps);
// nil when answers holds none. keploy test prints them as each set ends,
// and keploy report under the test's status, from the test's
// TestResult.Answers.
//
//	post-url-1: MongoDB find oauth.blocklist: an extra read before mock-7, answered from mock-3
func BeforeWriteLines(test string, answers []UnmatchedCall) []string {
	var out []string
	for _, a := range answers {
		if a.Answer != AnswerBeforeUnmadeWrite {
			continue
		}
		why := a.NextSteps
		if why == "" {
			from := a.ClosestMock
			if from == "" {
				from = "a recording made before it"
			}
			why = "an extra read before a write the replay had not made yet, answered from " + from
		}
		line := test + ": "
		if call := strings.TrimSpace(a.Protocol + " " + a.ActualSummary); call != "" {
			line += call + ": "
		}
		out = append(out, line+why)
	}
	return out
}

// HeaderExcusedLines are the report's lines for test's outgoing calls answered
// with one or more deterministically excused request headers or fields
// (AnswerHeaderExcused), one per call, in the order they were answered: the
// call, the matched recording (when named), and the excusal summary (Diff, or
// FieldReasons / Differs when Diff is empty — names/rules only, never raw
// values); nil when answers holds none.
func HeaderExcusedLines(test string, answers []UnmatchedCall) []string {
	var out []string
	for _, a := range answers {
		if a.Answer != AnswerHeaderExcused {
			continue
		}
		hasNonHeader := false
		for _, f := range a.Differs {
			if f != "" && !strings.HasPrefix(f, "header.") {
				hasNonHeader = true
				break
			}
		}
		if !hasNonHeader {
			for _, fr := range a.FieldReasons {
				if fr.Field != "" && !strings.HasPrefix(fr.Field, "header.") {
					hasNonHeader = true
					break
				}
			}
		}
		detail := a.Diff
		if detail == "" && len(a.FieldReasons) > 0 {
			parts := make([]string, 0, len(a.FieldReasons))
			for _, fr := range a.FieldReasons {
				if fr.Field == "" {
					continue
				}
				if fr.Why != "" {
					parts = append(parts, fr.Field+" ("+fr.Why+")")
				} else {
					parts = append(parts, fr.Field)
				}
			}
			detail = strings.Join(parts, "; ")
		}
		if detail == "" && len(a.Differs) > 0 {
			detail = strings.Join(a.Differs, ", ")
		}
		if detail == "" {
			if hasNonHeader {
				detail = "field difference excused"
			} else {
				detail = "header difference excused"
			}
		}
		label := "excused headers"
		if hasNonHeader {
			label = "excused fields"
		}
		line := test + ": "
		if call := strings.TrimSpace(a.Protocol + " " + a.ActualSummary); call != "" {
			line += call + ": "
		}
		if a.ClosestMock != "" {
			line += "matched " + a.ClosestMock + " with " + label + ": " + detail
		} else {
			line += label + ": " + detail
		}
		out = append(out, line)
	}
	return out
}

// ResponseEnvExcusedLine is the report's line for a test's response fields
// whose recorded-vs-actual differences were explained strictly by
// admission-rewritten environment variables (Result.EnvNoise): test case,
// field names, and env variable names only — never raw values; "" when
// envNoise holds no valid entries. keploy test prints it as each set ends,
// and keploy report under the test's status, from TestResult.Result.EnvNoise.
//
//	post-url-1: response fields excused by env rewrite: body (CLUSTER_NAME), header.x-served-by (HOSTNAME)
func ResponseEnvExcusedLine(test string, envNoise []EnvNoiseHit) string {
	if len(envNoise) == 0 {
		return ""
	}
	type entry struct {
		field  string
		envKey string
	}
	seen := make(map[entry]struct{}, len(envNoise))
	entries := make([]entry, 0, len(envNoise))
	for _, hit := range envNoise {
		f := strings.TrimSpace(hit.Field)
		if f == "" {
			continue
		}
		e := entry{field: f, envKey: strings.TrimSpace(hit.EnvKey)}
		if _, dup := seen[e]; dup {
			continue
		}
		seen[e] = struct{}{}
		entries = append(entries, e)
	}
	if len(entries) == 0 {
		return ""
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].field != entries[j].field {
			return entries[i].field < entries[j].field
		}
		return entries[i].envKey < entries[j].envKey
	})
	parts := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.envKey != "" {
			parts = append(parts, e.field+" ("+e.envKey+")")
		} else {
			parts = append(parts, e.field)
		}
	}
	prefix := ""
	if test != "" {
		prefix = test + ": "
	}
	return prefix + "response fields excused by env rewrite: " + strings.Join(parts, ", ")
}

// MatchNoticesLine renders the deduplicated non-failing match notices recorded
// on a test result (for example, a re-signed JWT notice) as a single value-free
// line, or "" when none are present.
func MatchNoticesLine(test string, notices []string) string {
	if len(notices) == 0 {
		return ""
	}
	seen := make(map[string]struct{}, len(notices))
	cleaned := make([]string, 0, len(notices))
	for _, raw := range notices {
		n := strings.TrimSpace(raw)
		if n == "" {
			continue
		}
		if _, dup := seen[n]; dup {
			continue
		}
		seen[n] = struct{}{}
		cleaned = append(cleaned, n)
	}
	if len(cleaned) == 0 {
		return ""
	}
	sort.Strings(cleaned)
	prefix := ""
	if test != "" {
		prefix = test + ": "
	}
	return prefix + "match notice: " + strings.Join(cleaned, "; ")
}
