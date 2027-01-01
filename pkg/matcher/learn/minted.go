package learn

import (
	"slices"
	"strconv"
	"strings"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/variables"
)

// A source keploy.yml's mock.rules declares for a field of a call
// (Input.Source) settles what learning could not: a rule of kind minted
// says the application makes the field's whole value anew at the call (an
// id it mints). The field is decided whole, by the rule's checks below. A
// piece of its value (a word of it, or a text a step opens in it) that
// learning bound to an earlier place stays bound there beside it, so a
// minted "<copied>-<random>" still checks its copied part at every replay
// (an adapter that cannot follow that place leaves the piece to the rule);
// every other decision of a piece (refused, read as the clock, or made
// anew) leaves it to the rule, so a piece of a new id that stands, by
// chance, in an earlier place's text does not set the call aside.
// Learning's decision of the whole value comes first: where it bound the
// value to an earlier place, or read it as a clock, the rule does not act
// and the field is decided as learning decided it. For a multi-word value
// that learning split into words, an earlier in-scope place before the call
// holding the whole value in both runs likewise preserves learning's copied
// decision: binding the field whole at an earlier leaf that holds it whole in
// both runs, or keeping learning's word-level Value decisions when every
// changed word bound to an earlier place and an earlier in-scope place holds
// the value whole inside a longer text. Else the field is decided made anew
// whole, bound at the call, so long as:
//   - keploy read every earlier place (no refusal of the field, or of any
//     word of it, is unread), and could check the whole value (no refusal
//     of it is keploy's limit);
//   - the value is a string or a number read as written in both runs (no
//     step opens it);
//   - both runs' values keep the rule's form (models.MintedForm.Keeps:
//     Source.Minted, of every value the set's recordings hold at the
//     rule's places, with both runs' values: its prefix cut to what they
//     share, its lengths widened to theirs): else it is refused as of
//     another shape;
//   - no other earlier place holds the whole value (for example a cross-test
//     place, a single-run hold, or a post-call place): neither one the
//     recording gave the application before the call holding the recorded
//     value, nor one round F gave it holding round F's value, in the call's
//     scope or outside it. Such a value is copied rather than minted here:
//     refused, naming the places.
//
// Every refusal of a field a rule declares names the rule in its line's
// tail ("rule":"<id>").

// SourceKind is what a declared source says of a field's value.
type SourceKind uint8

// The kinds of source keploy reads.
const (
	// SourceMinted: the application makes the field's whole value anew at
	// the call (keploy.yml's kind: minted).
	SourceMinted SourceKind = iota + 1
	// SourceClock: the application reads the field's value from its clock
	// for the call, within Source.Clock of the call's span (keploy.yml's
	// kind: clock; see declaredClock).
	SourceClock
)

// Source is what keploy.yml's rules declare of a drifted field of the call
// (Input.Source): its Kind, the id of the rule that declares it (Rule),
// which every line it decides names, and, of a clock, the range its rule
// declares (Clock: Min, Max and Res; every other field unset), and, of a
// minted field, the form of the values the set's recordings hold at the
// rule's places (Minted).
type Source struct {
	Kind   SourceKind
	Rule   string
	Clock  models.ClockOffset
	Minted models.MintedForm
}

// Minted is what a minted rule decided of its field (Decision.Minted): the
// rule's id and the form its value keeps (models.MintedForm), which the
// replay checks at the bind place.
type Minted struct {
	Rule string
	Form models.MintedForm
}

// source is the source keploy.yml declares for the field at path, ok false
// where it declares none keploy knows.
func (dc *decider) source(path string) (Source, bool) {
	if dc.in.Source == nil {
		return Source{}, false
	}
	s, ok := dc.in.Source(path)
	if !ok || s.Kind != SourceMinted && s.Kind != SourceClock {
		return Source{}, false
	}
	return s, true
}

// minted decides the drifted leaf at path, which src declares minted, from
// ds, its words as learning decided them (see above): the field whole,
// then each piece learning bound to an earlier place.
func (dc *decider) minted(path string, src Source, ds []Decision) []Decision {
	rec, live := dc.in.Rec.Leaves[path], dc.in.Live.Leaves[path]
	var bound []Decision
	for _, d := range ds {
		switch {
		case d.Refusal != nil && d.Refusal.Kind == RefusalUnread:
			return ds
		case d.Recorded != rec.Value:
			// A piece of the value (a word of it, or a text a step opens
			// in it): one bound to an earlier place stays its check; the
			// rule decides the rest with the value whole.
			if d.Outcome == OutcomeValue {
				bound = append(bound, d)
			}
		case d.Outcome == OutcomeValue || d.Outcome == OutcomeClock || d.Refusal != nil && d.Refusal.Kind == RefusalCannotCheck:
			return ds
		}
	}
	at := dc.in.AddressOf(rec, false)
	r, f := rec.Value, live.Value
	why := "keploy.yml's rule " + src.Rule + " declares it minted"
	if rec.Type != live.Type || rec.Type != String && rec.Type != Number || len(at.Steps) > 0 {
		return []Decision{dc.refuse(path, at, -1, r, f, RefusalNotMinted,
			why+", and keploy reads a minted value as one string or number in each run, as written: this one is not", nil, dc.fieldNoise(path))}
	}
	// A multi-word value (such as a UUID on an upsert or rename call that
	// shares its wire shape with the create call) is split into words by
	// learning, so learning's Value decisions hold pieces rather than the
	// field whole. Where an earlier in-scope place before the call holds the
	// whole value in both runs, the application copied it rather than minting
	// it here: bind it whole at an earlier leaf that holds it whole in both
	// runs (even when one group coincides between runs), or keep learning's
	// word-level Value decisions when it sits inside a longer in-scope text.
	var wholeSrc []evPlace
	for _, p := range dc.ps {
		if p.state == stateBefore && (dc.allScope || !p.otherTest) && p.rec == r && p.live == f {
			wholeSrc = append(wholeSrc, p)
		}
	}
	if len(wholeSrc) > 0 {
		return []Decision{dc.bound(path, at, -1, changedInstant{r: r, l: f, rec: r}, wholeSrc, ", the earliest place before the call that holds it whole in both runs")}
	}
	if len(ds) > 0 && len(bound) == len(ds) && slices.ContainsFunc(dc.ps, func(p evPlace) bool {
		return p.state == stateBefore && (dc.allScope || !p.otherTest) && holdsWhole(p.t.rec, r) && holdsWhole(p.t.live, f)
	}) {
		return ds
	}
	form := src.Minted.With(r, f)
	if form.Check() != nil || !form.Keeps(r) || !form.Keeps(f) {
		return []Decision{dc.refuse(path, at, -1, r, f, RefusalChangedShape,
			why+", and a run's value does not keep the rule's form ("+form.Where()+"): minted value of another shape", nil, dc.fieldNoise(path))}
	}
	if held := dc.mintedHeld(r, f); len(held) > 0 {
		return []Decision{dc.refuse(path, at, -1, r, f, RefusalNotMinted,
			why+", yet an earlier place holds its whole value in a run: the application copied it from there, so it is a variable's use, not a value made at this call", held, dc.fieldNoise(path))}
	}
	echo, unnamed := dc.wholeEchoes(path, at, r)
	if ref, refused := dc.unanswerable(path, at, r, f, echo, unnamed); refused {
		return []Decision{ref}
	}
	d := dc.learned(path, at, -1, r, f, OutcomeFresh, why+": no earlier place holds its whole value in either run; bound at its first call, and a replay checks it is new and keeps its shape"+answeredAt(echo, r), nil)
	d.Minted = &Minted{Rule: src.Rule, Form: form}
	d.Echo = echo
	d.AnsweredAfter = dc.answeredAfter(r)
	return append([]Decision{d}, bound...)
}

// mintedUses makes every other place of the call that holds a value a
// minted rule decided made anew (Decision.Minted), whole or a word of it, a
// use of the minted field, so a replay holds the place to the value the
// rule binds there: never a value of its own that no replay compares, and
// never noise. The field's words are not decided apart (minted), so each
// copy names the minted field as its source:
//   - a field whose recorded value is the minted value whole is one use of
//     it whole, however many words learning split it into;
//   - a word that is the minted value whole is a use of it there;
//   - a word that is one word of a minted value of several words (a
//     UUID's) is a use of that word of the minted field, read there in the
//     value the rule binds.
//
// Where round F sent another value there than the minted field's, the call
// sent two values apart: refused, as oneValue refuses one. A word of a
// minted value is a copy's evidence only where the field shows the value:
// a text of the field (its recorded value, or a text a step
// opens in it) holds the value whole, or a run of its consecutive words
// whose words made anew carry chanceBits (wordBits) or more between them.
// A shorter piece of the value (a base64url id's one-letter word, a UUID's
// 4-hex group) stands at other places by chance, so a field that holds
// only such pieces keeps learning's decisions. A word that holds the minted
// value, or a word of it, inside a longer word (or a text learning decided
// whole) is no place a use can name, and keeps learning's decision too, as
// it has with no rule. Only a word made anew is re-decided here: one
// learning bound to an earlier place, read as the clock, or refused keeps
// its decision.
func (dc *decider) mintedUses(out []Decision, fields []string) ([]Decision, []string) {
	var ms []mintedValue
	minted := map[string]bool{}
	for i, d := range out {
		if d.Minted != nil {
			ms = append(ms, mintedValue{field: fields[i], at: d.At, rule: d.Minted.Rule, rec: d.Recorded, live: d.Full, rw: wordTexts(d.Recorded), lw: wordTexts(d.Full)})
			minted[fields[i]] = true
		}
	}
	if len(ms) == 0 {
		return out, fields
	}
	name := func(m mintedValue, word int) string {
		if word >= 0 {
			return dc.in.Mock + " " + m.field + " word " + strconv.Itoa(word)
		}
		return dc.in.Mock + " " + m.field
	}
	use := func(path string, at variables.Address, n int, r, f string, m mintedValue, word int) Decision {
		from := m.at
		from.Word = word
		what := "the value bound at " + name(m, -1)
		if word >= 0 {
			what = "word " + strconv.Itoa(word) + " of the value bound at " + name(m, -1)
		}
		d := dc.learned(path, at, n, r, f, OutcomeValue,
			"used "+what+", which keploy.yml's rule "+m.rule+" declares minted, sent at both places in both runs: a replay holds this place to the value the rule binds there", []string{name(m, word)})
		d.From = Place{Mock: dc.in.Mock, Side: Request, Path: m.field, Live: f, Whole: word < 0}
		d.FromAt = from
		d.AnsweredAfter = dc.answeredAfter(r)
		return d
	}
	twoValues := func(path string, at variables.Address, n int, r, f string, m mintedValue, word int) Decision {
		there := m.live
		if word >= 0 {
			there = m.lw[word]
		}
		return ruledBy(dc.refuse(path, at, n, r, f, RefusalTwoSources,
			"the recorded value stands at "+name(m, word)+", which keploy.yml's rule "+m.rule+" declares minted, and here, and round F sent "+strconv.Quote(f)+" here and "+strconv.Quote(there)+" there: two values, and keploy cannot tell which one the recording's is",
			[]string{name(m, word)}, dc.fieldNoise(path)), m.rule)
	}
	var res []Decision
	var resFields []string
	for i := 0; i < len(out); {
		j := i
		for j < len(out) && fields[j] == fields[i] {
			j++
		}
		path, group := fields[i], out[i:j]
		i = j
		if minted[path] {
			res = append(res, group...)
			for range group {
				resFields = append(resFields, path)
			}
			continue
		}
		rec, live := dc.in.Rec.Leaves[path], dc.in.Live.Leaves[path]
		at := dc.in.AddressOf(rec, false)
		whole := slices.IndexFunc(ms, func(m mintedValue) bool { return rec.Value == m.rec })
		if whole >= 0 && !slices.ContainsFunc(group, func(d Decision) bool {
			return d.Outcome != OutcomeFresh && d.Outcome != OutcomeValue
		}) {
			// The field is the minted value whole, as written: one use of
			// it there (no step opens it), or two values where round F
			// sent another one here. A word of it learning refused keeps
			// the field as learning decided it (above).
			m := ms[whole]
			at.Steps = nil
			if live.Value == m.live {
				res = append(res, use(path, at, -1, m.rec, m.live, m, -1))
			} else {
				res = append(res, twoValues(path, at, -1, m.rec, live.Value, m, -1))
			}
			resFields = append(resFields, path)
			continue
		}
		var texts []string // copyTexts, read at the first word that asks
		if m, steps, ok := mintedUUIDCopy(ms, group, at, rec.Value, live.Value); ok {
			// A minted UUID copied into a longer text, its runs sharing a
			// hex group: one use of the minted field at the UUID step, not
			// one per changed word, which leaves the shared group literal.
			uat := at
			uat.Steps = append(slices.Clip(at.Steps), steps...)
			res = append(res, use(path, uat, -1, m.rec, m.live, m, -1))
			resFields = append(resFields, path)
			continue
		}
		for _, d := range group {
			if d.Outcome == OutcomeFresh {
				d = mintedCopy(d, ms, func(m mintedValue) bool {
					if texts == nil {
						texts = copyTexts(rec.Value, group)
					}
					return slices.ContainsFunc(texts, m.shownIn)
				}, func(m mintedValue, word int) Decision {
					if word < 0 && m.live == d.Full || word >= 0 && m.lw[word] == d.Full {
						return use(path, d.At, d.At.Word, d.Recorded, d.Full, m, word)
					}
					return twoValues(path, d.At, d.At.Word, d.Recorded, d.Full, m, word)
				})
			}
			res = append(res, d)
			resFields = append(resFields, path)
		}
	}
	return res, resFields
}

// mintedValue is a value a minted rule decided made anew at field
// (Decision.Minted), as mintedUses reads it: its address and rule, its
// recorded value (rec) and round F's (live), and the words of each.
type mintedValue struct {
	field     string
	at        variables.Address
	rule      string
	rec, live string
	rw, lw    []string
}

// mintedCopy is d, a word made anew, as mintedUses decides it against the
// minted values ms: decided(m, -1) where it is m whole; decided(m, w) where
// it is word w of m, a value whose words pair in round F, and d's field
// shows m (shows(m): a text of the field shows it, shownIn; w is the first
// such word round F's value pairs with, else the first); else d itself, as
// learning decided it.
func mintedCopy(d Decision, ms []mintedValue, shows func(m mintedValue) bool, decided func(m mintedValue, word int) Decision) Decision {
	for _, m := range ms {
		if d.Recorded == m.rec {
			return decided(m, -1)
		}
		if len(m.rw) != len(m.lw) || !slices.Contains(m.rw, d.Recorded) || !shows(m) {
			continue
		}
		first := -1
		for w, t := range m.rw {
			if t != d.Recorded {
				continue
			}
			if m.lw[w] == d.Full {
				return decided(m, w)
			}
			if first < 0 {
				first = w
			}
		}
		return decided(m, first)
	}
	return d
}

// mintedUUIDCopy is the minted value whose UUID group, a copy field's words
// learning split, holds whole in a longer text, and the steps to it there, at:
// the first m in ms that is a UUID whose runs share a hex group
// (uuidSharedGroup), where the field's recorded text holds m.rec and round F's
// holds m.live at one uuid or token step, and group is exactly m's changed
// words, in order, each made anew at at's own text. A copy of such a UUID
// decided word by word leaves the shared group literal, which a later run's
// UUID changes: it is one use of the minted field whole instead.
func mintedUUIDCopy(ms []mintedValue, group []Decision, at variables.Address, rec, live string) (mintedValue, []variables.Step, bool) {
	base, rok := at.WordOf(rec)
	baseLive, lok := at.WordOf(live)
	if !rok || !lok {
		return mintedValue{}, nil, false
	}
	for _, m := range ms {
		if !uuidSharedGroup(m.rec, m.live) || !mintedWords(m, group, at) {
			continue
		}
		if steps, ok := uuidStepAt(base, baseLive, m.rec, m.live); ok {
			return m, steps, true
		}
		if steps, ok := tokenStepAt(base, baseLive, m.rec, m.live); ok {
			return m, steps, true
		}
	}
	return mintedValue{}, nil, false
}

// mintedWords reports whether group is exactly m's changed words, in order,
// each made anew at a word of at's text.
func mintedWords(m mintedValue, group []Decision, at variables.Address) bool {
	var changed []string
	for i := range m.rw {
		if i < len(m.lw) && m.rw[i] != m.lw[i] {
			changed = append(changed, m.rw[i])
		}
	}
	if len(changed) == 0 || len(group) != len(changed) {
		return false
	}
	for i, d := range group {
		if d.Outcome != OutcomeFresh || d.At.Word < 0 || d.Recorded != changed[i] || !slices.Equal(d.At.Steps, at.Steps) {
			return false
		}
	}
	return true
}

// uuidSharedGroup reports whether rec and live are UUIDs that differ, with at
// least one of their 5 hex groups equal. That group's word has no decision
// (its text changed in neither run), so bound word by word it stays literal,
// and a replay of a later run's UUID, where it changed, fails there.
func uuidSharedGroup(rec, live string) bool {
	if rec == live || !uuidForm(rec) || !uuidForm(live) {
		return false
	}
	for _, g := range [][2]int{{0, 8}, {9, 13}, {14, 18}, {19, 23}, {24, 36}} {
		if rec[g[0]:g[1]] == live[g[0]:g[1]] {
			return true
		}
	}
	return false
}

// copyTexts are the recorded texts of a field, whose value is leaf, that
// hold the changed words learning decided as group: leaf opened by each
// word's steps, each text once. A text no step decodes holds nothing.
func copyTexts(leaf string, group []Decision) []string {
	var out []string
	var read [][]variables.Step
	for _, g := range group {
		if slices.ContainsFunc(read, func(s []variables.Step) bool { return slices.Equal(s, g.At.Steps) }) {
			continue
		}
		read = append(read, g.At.Steps)
		t, _ := variables.Address{Steps: g.At.Steps, Word: -1}.WordOf(leaf)
		out = append(out, t)
	}
	return out
}

// shownIn reports whether t, a recorded text, shows m: it holds m's
// recorded value whole, or a run of m's consecutive words, as m writes
// them, whose words made anew (round F's word there differs) carry
// chanceBits or more between them. No chance puts either there, so t holds
// a copy of m, and its words that are words of m are pieces of that copy.
// A word of m that round F kept (a tenant's) adds no bits: the call may
// hold it beside other values by design. One word of chanceBits is the
// shortest such run. m's words pair in round F (mintedCopy asks only then).
func (m mintedValue) shownIn(t string) bool {
	if strings.Contains(t, m.rec) {
		return true
	}
	ws := variables.Words(m.rec)
	for a := range ws {
		bits := 0.0
		for b := a; b < len(ws); b++ {
			if m.rw[b] != m.lw[b] {
				bits += wordBits(m.rw[b])
			}
			if bits >= chanceBits {
				if strings.Contains(t, m.rec[ws[a][0]:ws[b][1]]) {
					return true
				}
				break // every longer run from a holds this one
			}
		}
	}
	return false
}

// ruledBy is d, a refusal, naming rule in its line's tail
// (Refusal.Rule): the rule whose minted field the refused place copies.
func ruledBy(d Decision, rule string) Decision {
	rf := *d.Refusal
	rf.Rule = rule
	d.Refusal, d.Line = &rf, RefusalLine(rf)
	return d
}

// wordTexts is s's words (variables.Words), as texts.
func wordTexts(s string) []string {
	ws := variables.Words(s)
	out := make([]string, len(ws))
	for i, w := range ws {
		out[i] = s[w[0]:w[1]]
	}
	return out
}

// mintedHeld names the earlier places that hold a minted field's whole
// value: the recorded value r at a place the recording gave the
// application before the call (not answered or asked after it: placedFor),
// round F's value f at one round F gave it before the call reached keploy,
// in its view of it or in any of the views it served. A place round F
// served with no view stated (fMay) may hold it, and is named (fail
// closed).
func (dc *decider) mintedHeld(r, f string) []string {
	var out []string
	for _, p := range dc.ps {
		inR := !placedFor(p, r).recAfter && holdsWhole(p.t.rec, r)
		inF := p.fGave && (p.fMay || holdsWhole(p.t.live, f) || slices.ContainsFunc(p.t.views, func(t *readerText) bool { return holdsWhole(t, f) }))
		if inR || inF {
			out = append(out, p.name)
		}
	}
	return out
}

// holdsWhole reports whether t holds v anywhere, as written or in a form
// keploy reads it in (holdsWord). A text keploy could not read holds
// nothing here: the call's index is then unread, and decide refuses every
// word of the call (fail closed).
func holdsWhole(t *readerText, v string) bool {
	if held, _ := t.contains(v); held {
		return true
	}
	held, _ := t.holdsWord(v)
	return held
}

// ruled names the rule that declares each refused field's source in its
// refusal (Refusal.Rule), however it was refused; fields[i] is the field of
// out[i] wherever out[i] is refused.
func (dc *decider) ruled(out []Decision, fields []string) {
	for i, d := range out {
		if src, ok := dc.source(fields[i]); ok && d.Refusal != nil {
			rf := *d.Refusal
			rf.Rule = src.Rule
			out[i].Refusal, out[i].Line = &rf, RefusalLine(rf)
		}
	}
}
