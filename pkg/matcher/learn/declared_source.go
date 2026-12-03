package learn

import (
	"cmp"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/variables"
)

// DeclaredSources is Input.Source of sources, the sources keploy.yml's
// rules declare for one recording's fields (models.MockEntry.Sources, as
// keploy mock replay's scope table hands the agent), by the place placeOf
// names a drifted field's path at (the adapter's PlaceOf of its request
// leaf). nil where sources declare none, where placeOf is nil, and where
// they are no sources this keploy can decide fields by
// (models.CheckSources; the agent refuses a table that holds such): the
// learn step then reads no source, as today. A path placeOf cannot name,
// or names a place no source does, has none.
// ParseClockClaimField parses field as a declared clock target naming a single
// top-level JWT claim inside a body leaf ("body.<leaf>|jwt.<claim>"). It shares
// models.ParseDeclaredJWTClaimField with models.DeclaredSource.Check so load,
// judge, learn, and replay agree on every accepted and rejected shape.
func ParseClockClaimField(field string) (leafPlace, claim string, ok bool) {
	parent, wantClaim, ok := models.ParseDeclaredJWTClaimField(field)
	if !ok {
		return "", "", false
	}
	a, err := variables.ParseAddress(field)
	if err != nil || a.Place.Part != variables.PartBody || a.Word >= 0 || len(a.Steps) != 1 {
		return "", "", false
	}
	c, isJWT := strings.CutPrefix(string(a.Steps[0]), string(variables.JWTClaim("")))
	canonParent := a.Place.String()
	if !isJWT || c != wantClaim {
		return "", "", false
	}
	if canonParent != parent {
		if _, _, okCanon := models.ParseDeclaredJWTClaimField(canonParent + "|jwt." + c); !okCanon {
			return "", "", false
		}
	}
	return canonParent, c, true
}

// splitClaimClockPath splits a ClaimClockKey ("<leaf>|jwt.<claim>") into its
// leaf path and claim name. ok is false for any other path.
func splitClaimClockPath(path string) (leaf, claim string, ok bool) {
	i := strings.Index(path, "|"+string(variables.JWTClaim("")))
	if i <= 0 {
		return "", "", false
	}
	leaf = path[:i]
	claim = path[i+1+len(variables.JWTClaim("")):]
	if claim == "" || strings.Contains(leaf, "|") || strings.ContainsAny(claim, "|#\\") {
		return "", "", false
	}
	return leaf, claim, true
}

func DeclaredSources(sources []models.DeclaredSource, placeOf func(path string) (string, bool)) func(path string) (Source, bool) {
	if len(sources) == 0 || placeOf == nil || models.CheckSources(sources) != nil {
		return nil
	}
	by := make(map[string]Source, len(sources))
	for _, s := range sources {
		// CheckSources held: a clock source has its range, a minted one
		// its form.
		if s.Kind == models.DeclaredSourceClock {
			key := s.Field
			if leafPlace, claim, isClaim := ParseClockClaimField(s.Field); isClaim {
				key = ClaimClockKey(leafPlace, claim)
			} else if strings.Contains(s.Field, "|") {
				return nil
			}
			by[key] = Source{Kind: SourceClock, Rule: s.Rule, Clock: *cmp.Or(s.Clock, &models.ClockOffset{})}
		} else {
			if strings.Contains(s.Field, "|") {
				return nil
			}
			by[s.Field] = Source{Kind: SourceMinted, Rule: s.Rule, Minted: *cmp.Or(s.Minted, &models.MintedForm{})}
		}
	}
	return func(path string) (Source, bool) {
		if leaf, claim, isClaim := splitClaimClockPath(path); isClaim {
			place, ok := placeOf(leaf)
			if !ok {
				return Source{}, false
			}
			src, ok := by[ClaimClockKey(place, claim)]
			return src, ok
		}
		place, ok := placeOf(path)
		if !ok {
			return Source{}, false
		}
		src, ok := by[place]
		return src, ok
	}
}

// RangeNeverChecked reports whether a replay never checks o, a clock rule's
// range (models.DeclaredSource.Clock), at a recording no learning read: a
// range all on one side of zero (an offset from the call's moment, as a
// cut-off a few seconds before it) whose unit is a second or finer
// (models.ClockOffset.Unit). models.ClockOffset.Holds holds no such offset
// (an application that cuts its value to that unit makes an offset changed
// by one look the same), so the check would refuse every value. ReplayClocks
// leaves such a field out where it does not check it by its form: it
// compares as a field no rule names. A range around zero (a plain read of
// the clock) is checked, and so is one whose unit is a minute or coarser.
func RangeNeverChecked(o models.ClockOffset) bool {
	off, _ := declaredOffset(o) // a range it refuses is empty: Plain
	return !off.Plain() && off.Unit() <= time.Second
}

// DeclaredBodySources is DeclaredSources of sources for a recording's
// leaves read by their exact leaf path (Leaf.Path): a rule names a field of
// the body by its place, which a replay reads at its leaf path
// (DeclaredClocks: placeLeafPath), so the learn step reads it there too. A
// rule of another part, or a place keploy does not parse, names no leaf. nil
// where none of sources names a body leaf, or as DeclaredSources.
func DeclaredBodySources(sources []models.DeclaredSource) func(path string) (Source, bool) {
	fields := map[string]string{}
	for _, s := range sources {
		raw := s.Field
		if s.Kind == models.DeclaredSourceClock {
			if leafPlace, _, isClaim := ParseClockClaimField(s.Field); isClaim {
				raw = leafPlace
			} else if strings.Contains(s.Field, "|") {
				continue
			}
		} else if strings.Contains(s.Field, "|") {
			continue
		}
		p, err := variables.Parse(raw)
		if err != nil || p.Part != variables.PartBody {
			continue
		}
		if leaf, ok := placeLeafPath(p); ok {
			fields[leaf] = raw
		}
	}
	if len(fields) == 0 {
		return nil
	}
	return DeclaredSources(sources, func(path string) (string, bool) {
		f, ok := fields[path]
		return f, ok
	})
}

// DeclaredClocks is learned, a recording's clocks as the learn step stored
// them (models.MockSpec.Clocks, by leaf path), with the check each clock
// rule of sources makes at its field: the rule's range as learning stores a
// clock read (declaredOffset), keyed by the field's leaf path (LeafPath). A
// clock rule names a read of the application's clock wherever its field
// stands, so a replay checks it as one in a recording no learning read: a
// worker: series a judge placed, whose call the app makes only inside a
// test, where the background answers a call exactly and nothing is learned
// onto it. What the learn step learned at a place stays: learning read the
// call there. Only a field in the body counts (an index keyed by a URL or a
// header reads no declared source; such a field compares as recorded, which
// refuses a changed value). learned itself where sources declare no clock
// this keploy checks (models.CheckSources refuses them all, or none is a
// clock in the body the learn step learned nothing at); otherwise a new map.
func DeclaredClocks(sources []models.DeclaredSource, learned map[string]models.ClockOffset) map[string]models.ClockOffset {
	if models.CheckSources(sources) != nil {
		return learned
	}
	var out map[string]models.ClockOffset
	for _, s := range sources {
		if s.Kind != models.DeclaredSourceClock {
			continue
		}
		raw, claim := s.Field, ""
		if leafPlace, c, isClaim := ParseClockClaimField(s.Field); isClaim {
			raw, claim = leafPlace, c
		} else if strings.Contains(s.Field, "|") {
			continue
		}
		p, err := variables.Parse(raw)
		if err != nil || p.Part != variables.PartBody {
			continue
		}
		leaf, _ := placeLeafPath(p) // every body place has one
		key := leaf
		if claim != "" {
			key = ClaimClockKey(leaf, claim)
		}
		if _, has := learned[key]; has {
			continue
		}
		// CheckSources held each clock source's range: a cut above zero,
		// its min at most its max (models.DeclaredSource.Check).
		off, _ := declaredOffset(*s.Clock)
		if claim != "" {
			off.Claim = claim
			off.Declared = true
		}
		if out == nil {
			out = make(map[string]models.ClockOffset, len(learned)+1)
			for k, v := range learned {
				out[k] = v
			}
		}
		out[key] = off
	}
	if out == nil {
		return learned
	}
	return out
}

// ReplayClocks is the clocks a replay checks in a recording at its body
// fields: learned, as the learn step stored them (models.MockSpec.Clocks,
// by leaf path), and, in a recording the background serves (background: a
// worker: call, or a once series a judge placed there, onto which no
// test's drift is learned), the check each clock rule of sources makes at
// its field (DeclaredClocks). A test's own recording keeps what its
// learning decided: the learn step read it and decided each declared field
// of it by its rule there (DeclaredClockLearned, Input.Source), and a
// rule's range at a field learning decided otherwise (a copy of a stored
// time a variable binds, a zero stamp) would refuse the very value it
// learned.
//
// A declared field whose recorded value (recorded, by leaf path) names no
// moment (a zero stamp, a time of day) compares as recorded: the rule does
// not describe that recording, and its range would refuse the very value
// recorded.
//
// Under the time default (timeForm), a declared field of the background's
// recording is checked by its form alone, as the learn step learns a
// declared field under it: the form of the recording's leaf there
// (TimeForm), so a call passes with any value of that type and form,
// whatever the rule's range, a range a replay never holds
// (RangeNeverChecked) included. Only a leaf that names a moment, and, for
// an epoch number, one near the recording's own call (span: its request
// and response times, within epochNear), as the learn step requires of a
// recorded value; the call's value is checked by its form alone
// (CheckClockRead). An epoch number far from its call, and a field
// recorded cannot read, keep the rule's range: the default never passes
// more than its form says. With the time default off (keploy.yml's
// mock.times: strict) the rule's range decides. A range a replay never
// holds is left out wherever no form checks its field: the field compares
// as one no rule names. learned itself where nothing is added; otherwise a
// new map.
func ReplayClocks(sources []models.DeclaredSource, learned map[string]models.ClockOffset, background, timeForm bool, recorded func(leaf string) (Leaf, bool), span Span) map[string]models.ClockOffset {
	if len(sources) == 0 || models.CheckSources(sources) != nil {
		return learned
	}
	declared := DeclaredClocks(sources, nil)
	if len(declared) == 0 {
		return learned
	}
	if span.To.IsZero() {
		span.To = span.From
	}
	ruleOf := make(map[string]string, len(declared))
	for _, s := range sources {
		if s.Kind != models.DeclaredSourceClock {
			continue
		}
		raw, claim := s.Field, ""
		if leafPlace, c, isClaim := ParseClockClaimField(s.Field); isClaim {
			raw, claim = leafPlace, c
		} else if strings.Contains(s.Field, "|") {
			continue
		}
		p, err := variables.Parse(raw)
		if err != nil || p.Part != variables.PartBody {
			continue
		}
		leaf, _ := placeLeafPath(p)
		key := leaf
		if claim != "" {
			key = ClaimClockKey(leaf, claim)
		}
		ruleOf[key] = s.Rule
	}

	var out map[string]models.ClockOffset
	ensureOut := func() {
		if out == nil {
			out = make(map[string]models.ClockOffset, len(learned)+len(declared))
			for k, v := range learned {
				out[k] = v
			}
		}
	}

	for k, off := range declared {
		if off.Claim != "" {
			leafPath, okF := ClaimClockField(k, off)
			failClosed := func(why string) {
				ensureOut()
				out[k] = models.ClockOffset{
					Claim:    off.Claim,
					Declared: true,
					Layout:   models.LayoutApart,
					Why:      "keploy.yml's clock rule " + ruleOf[k] + " declares " + k + ", " + why,
				}
			}
			if !okF {
				continue
			}
			if recorded == nil {
				if background {
					failClosed("and keploy cannot read the recorded JWT")
				}
				continue
			}
			parent, okP := recorded(leafPath)
			var rec Leaf
			okC := false
			if okP && parent.Type == String {
				rec, okC = claimLeafOf(parent.Value, off.Claim)
			}
			if !okP || parent.Type != String || !okC || !isInstant(rec) {
				// Fail closed on both background and own recordings: a declared
				// freshness rule whose recorded JWT fails JOSE/claim validation
				// must never fall back to verbatim stale comparison.
				failClosed("but the recorded value is not a signed JWT with a valid JOSE header and readable " + off.Claim + " instant claim")
				continue
			}
			if existing, has := learned[k]; has {
				if !existing.Declared {
					ensureOut()
					existing.Declared = true
					out[k] = existing
				}
				continue
			}
			if !background {
				continue
			}
			switch {
			case timeForm && (!strings.HasPrefix(leafLayout(rec), "epoch-") || nearSpan(rec, span, &off)):
				ensureOut()
				out[k] = models.ClockOffset{Claim: off.Claim, Declared: true, Form: TimeForm(rec)}
			case RangeNeverChecked(off):
				// Under strict times, an uncheckable one-sided range is left out,
				// matching whole-leaf declared clocks.
			default:
				ensureOut()
				off.Layout = leafLayout(rec)
				off.Declared = true
				out[k] = off
			}
			continue
		}
		if !background {
			continue
		}
		if _, has := learned[k]; has {
			continue
		}
		var rec Leaf
		ok := false
		if recorded != nil {
			rec, ok = recorded(k)
		}
		switch {
		case ok && !isInstant(rec):
			// compares as recorded
		case timeForm && ok && (!strings.HasPrefix(leafLayout(rec), "epoch-") || nearSpan(rec, span, nil)):
			ensureOut()
			out[k] = models.ClockOffset{Form: TimeForm(rec)} // an instant has a form
		case RangeNeverChecked(off):
			// compares as recorded
		default:
			ensureOut()
			out[k] = off
		}
	}
	if out == nil {
		return learned
	}
	return out
}
