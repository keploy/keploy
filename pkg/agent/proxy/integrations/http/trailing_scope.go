package http

import (
	"slices"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/variables"
)

// trailedLookup resolves variables for a recording m checked in table: table's
// running scope, except when m trails a test (mappings.yaml trails:, tr,
// integrations.TrailOf) whose scope is not the running one. Outside the
// trailed test's own window (in the gap after it ended, in a later test's
// window, or before it ran), non-run variables read only what the trailed
// test's ended scope bound at a recording in tr.Mocks or from its own given
// request (b.Given) via Table.LookupOf, never the running test's bindings. Run
// variables (models.RunVariable) always read from table. outside reports
// whether name belongs to a trailed test whose scope is not running: a
// trailing call binds none of its test's variables in another test's scope.
func trailedLookup(table *variables.Table, tr learn.Trail) (lookup func(string) (variables.Binding, bool), outside func(string) bool) {
	if table == nil {
		return func(string) (variables.Binding, bool) { return variables.Binding{}, false }, func(string) bool { return false }
	}
	if tr.Test == "" {
		return table.Lookup, func(string) bool { return false }
	}
	lookup = func(name string) (variables.Binding, bool) {
		if models.RunVariable(name) {
			return table.Lookup(name)
		}
		b, ended, ok := table.LookupOf(tr.Test, name)
		if !ended {
			return table.Lookup(name)
		}
		if !ok || (!b.Given && !slices.Contains(tr.Mocks, b.Mock)) {
			return variables.Binding{}, false
		}
		return b, true
	}
	outside = func(name string) bool {
		if models.RunVariable(name) {
			return false
		}
		_, ended, _ := table.LookupOf(tr.Test, name)
		return ended
	}
	return lookup, outside
}

// answeredAsRecorded reports whether a call answers name, a run variable it
// only receives, with its recorded value: in the running scope for a
// non-trailing recording, or in the trailed test's scope for a trailing one.
func answeredAsRecorded(table *variables.Table, tr learn.Trail, name string) bool {
	if table == nil {
		return false
	}
	if tr.Test == "" {
		return table.AnsweredAsRecorded(name)
	}
	return table.AnsweredAsRecordedOf(tr.Test, name)
}

// trailEarlier adjusts earlier exchanges for a recording trailing tr: when
// tr.Test == "", earlier is returned unchanged. When tr.Test != "", every
// exchange stays in earlier as fail-closed evidence so a value held only by
// another test (including the running test's case request) is refused naming
// that source rather than learned as noise, while out-of-scope exchanges
// (not StartUp and not in tr.Mocks) have Own, Run, and StartUp cleared so they
// never outrank tr.Test's own bindings.
func trailEarlier(earlier []learn.Earlier, tr learn.Trail) []learn.Earlier {
	if tr.Test == "" {
		return earlier
	}
	out := make([]learn.Earlier, 0, len(earlier))
	for _, e := range earlier {
		if !e.StartUp && !slices.Contains(tr.Mocks, e.Mock) {
			e.Own = false
			e.Run = false
			e.StartUp = false
		}
		out = append(out, e)
	}
	return out
}

// trailRecordedOf visits every recording of the test set recorded at or before
// paired.Spec.ReqTimestampMock (matching recordedBeforeOf's breadth) so both
// unserved recordings of the trailed test and recordings of other tests
// skipped in a partial run remain visible as fail-closed evidence (preventing
// values originating in another test from being learned as noise). Fails closed
// when mockDb does not implement integrations.RecordedBeforeReader.
func trailRecordedOf(mockDb integrations.MockMemDb, paired *models.Mock, tr learn.Trail) (func(visit func(*models.Mock) bool) error, string) {
	if tr.Test == "" {
		return nil, ""
	}
	rb, ok := mockDb.(integrations.RecordedBeforeReader)
	if !ok {
		return nil, "keploy cannot read the recordings of " + tr.Test + ", which " + paired.Name + " trails (this keploy reads only those it holds in memory), so it cannot tell whether " + tr.Test + " sent the value yet"
	}
	at := paired.Spec.ReqTimestampMock
	return func(visit func(*models.Mock) bool) error {
		return rb.RangeRecordedBefore(at, func(m *models.Mock) bool {
			if m == nil {
				return true
			}
			return visit(m)
		})
	}, ""
}

// givenBindingsFor returns the given bindings in scope for a recording: the
// running test's givens for a non-trailing recording (or a trailing one inside
// its own test's open window), or the trailed test's ended givens (EndedOf)
// when outside its scope so another test's givens never leak into a trail.
func givenBindingsFor(mockDb integrations.MockMemDb, tr learn.Trail) []variables.Binding {
	if tr.Test == "" {
		return givenBindings(mockDb)
	}
	table := variableTable(mockDb)
	if table == nil {
		return nil
	}
	if _, ended, _ := table.LookupOf(tr.Test, "\x00"); !ended {
		return givenBindings(mockDb)
	}
	var out []variables.Binding
	for _, b := range table.EndedOf(tr.Test) {
		if b.Given {
			out = append(out, b)
		}
	}
	return out
}

// changedURLToken reports whether rec and live differ in exactly one URL-safe
// token (variables.NextURLToken), with every byte before and after that token
// identical in both strings. Returns the token index n and both token texts.
func changedURLToken(rec, live string) (n int, recTok, liveTok string, ok bool) {
	type span struct{ lo, hi int }
	collect := func(s string) []span {
		var out []span
		for from := 0; from < len(s); {
			lo, hi, found := variables.NextURLToken(s, from, len(s))
			if !found {
				break
			}
			out = append(out, span{lo, hi})
			from = hi
		}
		return out
	}
	rs, ls := collect(rec), collect(live)
	if len(rs) == 0 || len(rs) != len(ls) {
		return 0, "", "", false
	}
	diff := -1
	for i := range rs {
		if rec[rs[i].lo:rs[i].hi] != live[ls[i].lo:ls[i].hi] {
			if diff >= 0 {
				return 0, "", "", false
			}
			diff = i
		}
	}
	if diff < 0 {
		return 0, "", "", false
	}
	rlo, rhi := rs[diff].lo, rs[diff].hi
	llo, lhi := ls[diff].lo, ls[diff].hi
	if rec[:rlo] != live[:llo] || rec[rhi:] != live[lhi:] {
		return 0, "", "", false
	}
	return diff, rec[rlo:rhi], live[llo:lhi], true
}
