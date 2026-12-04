package http

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/pkg/variables"
	"go.uber.org/zap"
)

// The strict comparison of S1 (design v14 §9, rows S1 and §7.2 item 8): under
// the proven switch a recorded HTTP request answers a live one only when the
// live one IS the recording, outside known noise. Every part is compared by
// value: the method, the destination (strict.go), the path, every query value,
// every header value, and the body, field by field and array element by
// array element. What may differ is only what is known:
//
//   - keploy.yml's noise: header names (test.globalNoise header), url
//     patterns (url) and request-body paths (requestbody: each names whole
//     fields, never part of a field's name, matcher.NoiseLookup);
//   - the static header list, minus the credentials and the payload hash
//     (models.ProvenFlakyHeaderNoise);
//   - what was learned onto the mock (MockSpec.ReqBodyNoise): by the learn
//     step, which names a field by its exact place (body.items[0].id,
//     header.<name>, url.query.<name>, url.path.<i>), or by the request-body
//     learner it replaces (body.items[].id). A learned field's value may
//     change; its type and its presence may not;
//   - a recorded value the obfuscator redacted (Mock.Noise).
//
// A place the learn step learned as a read of the application's clock
// (MockSpec.Clocks) is no noise: its value may change, and is checked apart,
// against the call's window on the application's clock (clockDiffs), and no
// learned noise excuses it; keploy.yml's noise still does.
//
// The User-Agent is compared by its first product token's name, so an SDK's
// version bump is not a different caller while another client is. The
// credentials (Authorization, the idempotency keys, the CSRF tokens) are
// compared: a token minted in the test is a variable (A2), one from the
// environment binds, one that drifts at record's F is learned as noise, and
// anything else must be the recorded one. An AWS SigV4 Authorization is
// compared by its parts, its signature not at all (strict_sigv4.go). No
// score, no closest match: the recording either is the call or does not
// answer it.

// strictNoise is the noise of the run's configuration the strict comparison
// reads; each mock adds its own learned noise and obfuscated values.
type strictNoise struct {
	// header holds the lowercased header names never compared: keploy.yml's
	// entries with no patterns and the static list's.
	header map[string]bool
	// userHeader holds the lowercased header names explicitly declared with no
	// patterns in keploy.yml test.globalNoise.header. When non-nil, only headers
	// present here bypass rotating-credential validation on marked mocks; when
	// nil (callers passing a headerNoise map directly), headers absent from
	// provenFlakyHeaderSet are treated as user-declared.
	userHeader map[string]bool
	// headerPats are keploy.yml's header entries with patterns, by
	// lowercased name: such a header is compared unless its recorded and
	// its live value each match one.
	headerPats map[string][]*regexp.Regexp
	// body is keploy.yml's request-body noise.
	body matcher.NoiseLookup
	// url is keploy.yml's url noise: what a pattern matches in the path or
	// a query value is not compared.
	url []*regexp.Regexp
	// declaredRules are what keploy mock replay's scope table declares of
	// each recording (declaredIn): its clock rules are checked as reads of
	// the clock (clocksWith). The zero value declares none.
	declaredRules
	// absent is the store's optional AbsentPropagatedMatcher capability for
	// deterministic absent-propagated-header excusal.
	absent integrations.AbsentPropagatedMatcher
}

type userHeaderNoiseKey struct{}

func withUserHeaderNoise(ctx context.Context, user map[string]bool) context.Context {
	return context.WithValue(ctx, userHeaderNoiseKey{}, user)
}

func userHeaderNoiseOf(ctx context.Context) map[string]bool {
	if ctx == nil {
		return nil
	}
	u, _ := ctx.Value(userHeaderNoiseKey{}).(map[string]bool)
	return u
}

// provenFlakyHeaderSet holds the lowercased auto-injected flaky header names
// from models.ProvenFlakyHeaderNoise(), initialized once so strict header
// comparison distinguishes auto-injected flaky headers from explicit user noise
// with zero per-call allocations.
var provenFlakyHeaderSet = func() map[string]bool {
	src := models.ProvenFlakyHeaderNoise()
	out := make(map[string]bool, len(src))
	for k := range src {
		out[strings.ToLower(k)] = true
	}
	return out
}()

func (n strictNoise) withUserHeaders(ctx context.Context) strictNoise {
	if u := userHeaderNoiseOf(ctx); u != nil {
		n.userHeader = u
	}
	return n
}

func (n strictNoise) isUserHeader(name string) bool {
	if n.userHeader != nil {
		return n.userHeader[name]
	}
	return !provenFlakyHeaderSet[name]
}

// guardsPlace reports whether keploy.yml's entry with patterns names the
// place p of a call: a body leaf, by its name as the strict comparison reads
// it (keys dot-joined, an array "[]"), or a header, by its lowercased name.
// Those patterns decide its value, and noise learned there does not.
func (n strictNoise) guardsPlace(p variables.Place) bool {
	switch p.Part {
	case variables.PartBody:
		var risk strings.Builder
		for _, s := range p.Path {
			switch {
			case s.IsIndex:
				risk.WriteString("[]")
			case risk.Len() > 0:
				risk.WriteString("." + s.Key)
			default:
				risk.WriteString(s.Key)
			}
		}
		pats, ok := n.body.Patterns(risk.String())
		return ok && len(pats) > 0
	case variables.PartHeader:
		_, ok := n.headerPats[strings.ToLower(p.Name)]
		return ok
	}
	return false
}

func (h *HTTP) newStrictNoise(headerNoise, bodyNoise map[string][]string, urlNoise []string) strictNoise {
	n := strictNoise{body: matcher.NewNoiseLookup(bodyNoise), url: compileURLNoise(h.Logger, urlNoise)}
	n.header, n.headerPats = splitHeaderNoise(h.Logger, headerNoise)
	return n
}

// withSources is n reading what db's scope table declares of each
// recording (declaredIn).
func (n strictNoise) withSources(db integrations.MockMemDb) strictNoise {
	n.declaredRules = declaredIn(db)
	if ap, ok := db.(integrations.AbsentPropagatedMatcher); ok {
		n.absent = ap
	}
	return n
}

// declaredRules are what keploy mock replay's scope table declares of a
// store's recordings, as a replay reads their clock rules (clocksWith).
type declaredRules struct {
	// sources is the declared sources the table gives a recording, by name
	// (sourcesIn). nil reads none.
	sources func(mock string) []models.DeclaredSource
	// background reports whether a recording is one the background serves
	// with no learn step deciding it for the open test
	// (integrations.DeclaredBackground), onto which no test's drift is
	// learned; nil: none is.
	background func(m *models.Mock) bool
	// timeForm is whether the replay turned the time default on
	// (integrations.TimeFormOf).
	timeForm bool
}

// declaredIn is what db's scope table declares of its recordings: their
// sources (sourcesIn), which of them the background serves, and whether
// the time default is on; none of it from a store that cannot tell.
func declaredIn(db integrations.MockMemDb) declaredRules {
	return declaredRules{
		sources:    sourcesIn(db),
		background: func(m *models.Mock) bool { return integrations.DeclaredBackground(db, m) },
		timeForm:   integrations.TimeFormOf(db),
	}
}

// sourcesIn is, by recording name, the declared sources db's scope table
// gives it (integrations.SourcesOf): the rules of keploy.yml keploy mock
// replay hands the agent; none from a store that cannot tell.
func sourcesIn(db integrations.MockMemDb) func(mock string) []models.DeclaredSource {
	return func(mock string) []models.DeclaredSource { return integrations.SourcesOf(db, mock) }
}

// splitHeaderNoise reads keploy.yml's header noise (name -> patterns) by
// lowercased name: whole holds the names an entry with no patterns names,
// never compared; pats the patterns of the others, whose header may vary only
// within them. A pattern that does not compile matches nothing, so its entry
// excuses no value; an entry naming a header in any case with no patterns
// wins.
func splitHeaderNoise(logger *zap.Logger, noise map[string][]string) (whole map[string]bool, pats map[string][]*regexp.Regexp) {
	whole = make(map[string]bool, len(noise))
	for k, v := range noise {
		if len(v) == 0 {
			whole[strings.ToLower(k)] = true
		}
	}
	for k, v := range noise {
		lk := strings.ToLower(k)
		if whole[lk] {
			continue
		}
		if pats == nil {
			pats = map[string][]*regexp.Regexp{}
		}
		res := pats[lk]
		for _, p := range v {
			re, err := regexp.Compile(p)
			if err != nil {
				logger.Warn("keploy.yml's header noise pattern does not compile; it excuses no value", zap.String("header", lk), zap.String("pattern", p), zap.Error(err))
				continue
			}
			res = append(res, re)
		}
		pats[lk] = res
	}
	return whole, pats
}

// matchesAny reports whether a pattern of pats matches s.
func matchesAny(pats []*regexp.Regexp, s string) bool {
	for _, re := range pats {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

// patternStrings are pats as written.
func patternStrings(pats []*regexp.Regexp) []string {
	out := make([]string, len(pats))
	for i, re := range pats {
		out[i] = re.String()
	}
	return out
}

// valueShape names a value by its kind and length, never its text: a value
// a noise pattern guards may be a secret. ok false: the side lacks it.
func valueShape(v interface{}, ok bool) string {
	if !ok {
		return "absent"
	}
	switch t := v.(type) {
	case nil:
		return "null"
	case string:
		return matcher.StringShape(len(t))
	case json.Number:
		return matcher.NumberShape(len(t))
	case bool:
		return "a boolean"
	case map[string]interface{}:
		return "an object"
	case []interface{}:
		return "an array"
	}
	return "a value"
}

// strictKnown is what a comparison with one mock excuses.
type strictKnown struct {
	n       strictNoise
	learned map[string][]string
	values  *util.NoiseChecker
	// clocks are the places the learn step learned as reads of the
	// application's clock (clocksOf): the walk lets their value change, and
	// clockDiffs checks it.
	clocks map[string]models.ClockOffset
	// declared are the body fields a clock rule names in m
	// (declaredClockFields): no noise learned on one, or on a container
	// holding it, excuses its value (noiseBarred).
	declared map[string]models.ClockOffset
	// mock is the recording's name, for lazy clock-rule lookup on refusal
	// (clockBarredWhy).
	mock string
	// but holds exact leaf places excused for one background-miss check
	// (background_mark.go), read as learned noise is (never bypassing
	// type/shape, pattern guards, or declared clock rules); nil otherwise.
	but map[string]bool
	// envCtx carries the connection context's auto-replay admission env
	// rewrites (nil outside auto-replay).
	envCtx context.Context
	// mockMeta carries the candidate mock's Spec.Metadata for deterministic
	// outgoing header excusal checks (nil when absent).
	mockMeta map[string]string
	// redactedMarks is the immutable O(1) lookup view over m.Redacted built
	// once per candidate mock; nil on unmarked mocks so main's exact comparison
	// path runs with zero allocations and zero hook calls.
	redactedMarks *models.RedactedLookup
	// noise is m.Noise, passed to optional HTTPRedactionHooks.
	noise []string
	// hooks is the loaded HTTPRedactionHooks for a marked mock when hooks are
	// enabled for this comparison; nil for unmarked mocks or exact-preference
	// probes.
	hooks HTTPRedactionHooks
	// bodyMatcher is the optional per-comparison strict body redaction helper
	// created by HTTPRedactionHooks.NewStrictBodyMatcher; nil unless the
	// candidate carries a body redaction mark and hooks are active.
	bodyMatcher StrictBodyMatcher
	// redactionUsed, when non-nil, records whether a strict match relied on an
	// exact redaction match or on a rotating-credential excuse so strict fit
	// ranking can stably prefer Tier 0 (exact literal) > Tier 1 (exact
	// redacted) > Tier 2 (rotating excuse). Nil on the normal hot path.
	redactionUsed *strictRedactionUsed
}

// strictRedactionUsed records which redaction tiers a strict comparison used.
type strictRedactionUsed struct {
	redacted bool
	rotating bool
}

const (
	strictTierExact    = 0
	strictTierRedacted = 1
	strictTierRotating = 2
)

func (u strictRedactionUsed) tier() int {
	if u.rotating {
		return strictTierRotating
	}
	if u.redacted {
		return strictTierRedacted
	}
	return strictTierExact
}

func (k strictKnown) noteRedacted() {
	if k.redactionUsed != nil {
		k.redactionUsed.redacted = true
	}
}

func (k strictKnown) noteRotating() {
	if k.redactionUsed != nil {
		k.redactionUsed.rotating = true
	}
}

// clocksOf is what the learn step learned of m as reads of the
// application's clock (MockSpec.Clocks), under the proven switch; none
// without it, which compares as before it.
func clocksOf(m *models.Mock) map[string]models.ClockOffset {
	if m == nil || !provenswitch.On() {
		return nil
	}
	return m.Spec.Clocks
}

// clocksWith is clocksOf(m) with the check each clock rule d's sources
// give m declares at a body field the learn step learned no clock at, in a
// recording the background serves (learn.ReplayClocks): a worker: call, or
// a once series a judge placed there, whose call the background answers
// exactly with no test's drift learned onto it. Under the time default
// such a field is checked by the form m's recorded value writes there
// (where that value names a moment, an epoch near m's own call), never by
// the rule's range; a test's own recording keeps what its learning decided
// at each declared field (declaredClocksOf). clocksOf(m) alone without the
// proven switch, sources or a reader of the background.
func clocksWith(m *models.Mock, d declaredRules) map[string]models.ClockOffset {
	clocks := clocksOf(m)
	if m == nil || d.sources == nil || d.background == nil || !provenswitch.On() {
		return clocks
	}
	var leaves map[string]learn.Leaf
	recorded := func(leaf string) (learn.Leaf, bool) {
		if leaves == nil {
			leaves = learnNoise{}.shape(recordedParts(m), "").Leaves
		}
		l, ok := leaves[leaf]
		return l, ok
	}
	return learn.ReplayClocks(d.sources(m.Name), clocks, d.background(m), d.timeForm, recorded, learn.Span{From: m.Spec.ReqTimestampMock, To: m.Spec.ResTimestampMock})
}

// declaredClockFields are the body fields, by leaf path, a clock rule d's
// sources give m names (learn.DeclaredClocks of no learned clock), under
// the proven switch; none without it or sources. A clock rule names a time
// keploy.yml declares, which the rule decides wherever no learning decided
// it as a read of the clock: noise learned there, before the rule or by an
// older learner, excuses nothing, so the learn step reads the field again
// and a replay compares it as recorded until it does.
func declaredClockFields(m *models.Mock, d declaredRules) map[string]models.ClockOffset {
	if m == nil || d.sources == nil || !provenswitch.On() {
		return nil
	}
	return learn.DeclaredClocks(d.sources(m.Name), nil)
}

// noiseBarred reports whether exact is a field a clock rule names
// (k.declared) at which nothing was learned as a read of the clock
// (k.clocks): no learned noise excuses its value.
func (k strictKnown) noiseBarred(exact string) bool {
	_, declared := k.declared[exact]
	_, clock := k.clocks[exact]
	return declared && !clock
}

// clockBarredWhy is, for a field at exact (named shape) that keploy.yml's
// clock rule bars learned noise and claim checks from excusing
// (noiseBarred: a clock rule names it and no clock check applies on this
// recording), the reason it is compared as recorded, naming the rule; ""
// otherwise. Computed lazily on refusal so passing diffs do not re-parse
// declared sources.
func (k strictKnown) clockBarredWhy(exact, shape string) string {
	if !k.noiseBarred(exact) || k.n.sources == nil {
		return ""
	}
	if src := learn.DeclaredBodySources(k.n.sources(k.mock)); src != nil {
		if s, ok := src(exact); ok {
			return shape + " is named by keploy.yml's clock rule " + s.Rule + " with no clock check on this recording, so it is compared as recorded"
		}
	}
	return ""
}

// refuseField sets f's refusal reason from keploy.yml's noise pattern
// refusal where one refused it, else from keploy.yml's clock rule where
// one bars learned noise and claim checks at exact (clockBarredWhy).
func (k strictKnown) refuseField(f *strictField, refusal *patternRefusal, exact, shape string) {
	refusal.refuse(f, shape)
	if f.why == "" {
		f.why = k.clockBarredWhy(exact, shape)
	}
}

// learnedAt reports whether the mock learned the field at exact (the learn
// step's dialect: that field or a container of it) or at legacy (the
// request-body learner's dialect, by its exact key), or learned a read of the
// application's clock at exact, whose value clockDiffs checks.
func (k strictKnown) learnedAt(exact, legacy string) bool {
	if _, clock := k.clocks[exact]; clock {
		return true
	}
	if k.noiseBarred(exact) {
		return false
	}
	return k.learnedNoiseAt(exact, legacy)
}

// learnedNoiseAt is learnedAt of the learned noise alone, not the learned
// reads of the clock, including any exact leaf places temporarily excused
// via k.but for a background-miss check (background_mark.go).
func (k strictKnown) learnedNoiseAt(exact, legacy string) bool {
	if k.but[exact] {
		return true
	}
	if len(k.learned) == 0 {
		return false
	}
	if _, ok := k.learned[exact]; ok {
		return true
	}
	if legacy != "" && legacy != exact {
		if _, ok := k.learned[legacy]; ok {
			return true
		}
	}
	for p := range k.learned {
		if strings.HasPrefix(exact, p+".") || strings.HasPrefix(exact, p+"[") {
			return true
		}
	}
	return false
}

// claimsAt are the times the learn step learned in claims of the JWT the
// field at exact holds (k.clocks, keyed learn.ClaimClockKey), by claim;
// none where it learned none.
func (k strictKnown) claimsAt(exact string) []models.ClockOffset {
	var out []models.ClockOffset
	for p, o := range k.clocks {
		if field, ok := learn.ClaimClockField(p, o); ok && field == exact {
			out = append(out, o)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Claim < out[j].Claim })
	return out
}

// claimsHeld is, of the field at exact whose recorded value rec and whose
// call's value live differ, whether the learn step learned times in claims
// of the JWT it holds (claimsAt), and then whether live holds that check
// (learn.HoldsClaimsByForm, under the time default the store says the
// replay turned on) and why not: each such claim a time of its learned
// form, the token's header and every other claim as recorded, its
// signature of the recorded one's form. A field a clock rule bars
// (noiseBarred) is decided by that rule alone, never by claim times.
func (k strictKnown) claimsHeld(exact, rec, live string) (learned, held bool, why string) {
	if k.noiseBarred(exact) {
		return false, false, ""
	}
	cs := k.claimsAt(exact)
	if len(cs) == 0 {
		return false, false, ""
	}
	held, why = learn.HoldsClaimsByForm(cs, rec, live, k.n.timeForm)
	return true, held, why
}

// redacted reports whether a recorded value is one the obfuscator redacted.
func (k strictKnown) redacted(recorded string) bool {
	return recorded != "" && k.values != nil && k.values.IsNoisy(recorded)
}

// strictField is a compared field in which a call differs from a recording:
// its diff, as the miss report shows it, and its name with no part that may
// be a value (an object key the app sent: an ID, an email address), as the
// reason for a failed test names it.
type strictField struct {
	diff  models.MockFieldDiff
	shape string
	// why is, of a read of the application's clock a replay refused
	// (clockDiffs), the reason learn.CheckClockRead gives; of a field
	// keploy.yml's noise guards with patterns a side is outside of, that
	// (matcher.PatternWhy).
	why string
	// pattern is, of a field keploy.yml's noise guards with patterns a
	// side is outside of, the patterns, that side and its value's shape,
	// for the miss's hint to name (patternRefusal); nil for every other.
	pattern *mismatch.PatternMiss
	// clock: the field is a read of the application's clock a replay
	// refused (clockDiffs), not a part the walk found differing. It says
	// nothing of the call's route (routeMatches): the walk excuses a place
	// the learn step learned as a read of the clock, a path segment too, so
	// its recording is of the call's route whatever the read's check says.
	// A recording of another route drops it (walkOnly).
	clock bool
}

// patternRefusal is why keploy.yml's noise, which lets a field vary only
// within patterns, refused it: the values of each side outside them, by
// their shapes (valueShape), live and recorded, at least one of them.
type patternRefusal struct {
	// entry names keploy.yml's entry that holds patterns by the run of the
	// field's path it matches (matcher.NoiseLookup.Entry), "" where it is
	// the field's own name (a header's).
	entry          string
	patterns       []string
	live, recorded mismatch.ValueShapes
	// container: a side's value is an array or an object, which no pattern
	// matches.
	container bool
}

// bodyRefusal is the patternRefusal of keploy.yml's request-body entry that
// names the field at risk, whose values live and recorded outside its
// patterns are of those shapes; nil where no entry names it.
func (k strictKnown) bodyRefusal(risk string, live, recorded mismatch.ValueShapes) *patternRefusal {
	entry, pats, ok := k.n.body.Entry(risk)
	if !ok {
		return nil
	}
	return &patternRefusal{entry: entry, patterns: pats, live: live, recorded: recorded}
}

// refuse gives f the facts of its refusal the miss's hint names, and the
// reason it is compared, naming the field as name and the values outside
// the patterns of each side that has some, by their few shapes
// (mismatch.PatternMiss.Why); a nil p, no refusal by patterns, leaves f as
// it is.
func (p *patternRefusal) refuse(f *strictField, name string) {
	if p == nil {
		return
	}
	f.pattern = &mismatch.PatternMiss{Path: f.diff.Path, Entry: p.entry, Patterns: p.patterns, Live: p.live, Recorded: p.recorded, Container: p.container}
	f.why = f.pattern.Why(name)
}

// outside is a value of shape when out, none otherwise: one side's value a
// pattern refused.
func outside(out bool, shape string) mismatch.ValueShapes {
	if !out {
		return mismatch.ValueShapes{}
	}
	return mismatch.ShapesOf(shape)
}

// field is a strictField whose name holds no value (a fixed part, a header).
func field(d models.MockFieldDiff) strictField { return strictField{diff: d, shape: d.Path} }

// shaped is a strictField named path in the report and shape in the reason.
func shaped(path, shape string, kind models.MockFieldDiffKind, expected, actual string) strictField {
	return strictField{diff: models.MockFieldDiff{Path: path, Kind: kind, Expected: expected, Actual: actual}, shape: shape}
}

// shapeKey is an object key, a form key or a query name as a reason names
// it: {} when it may be a value the app sent, by the rule a call's path
// segments follow (models.KeyShape).
func shapeKey(k string) string {
	return models.KeyShape(k)
}

// fieldDiffs are the fields' diffs, for the report.
func fieldDiffs(fields []strictField) []models.MockFieldDiff {
	out := make([]models.MockFieldDiff, len(fields))
	for i, f := range fields {
		out[i] = f.diff
	}
	return out
}

// newStrictKnown constructs the strictKnown comparison state for m under n,
// with optional exact leaf places in but excused as learned noise.
func newStrictKnown(m *models.Mock, n strictNoise, but map[string]bool) strictKnown {
	return strictKnown{
		n:             n,
		learned:       m.Spec.ReqBodyNoise,
		values:        mockLegacyNoiseChecker(m),
		redactedMarks: models.NewRedactedLookup(m),
		noise:         mockLegacyNoise(m),
		clocks:        clocksWith(m, n.declaredRules),
		declared:      declaredClockFields(m, n.declaredRules),
		mock:          m.Name,
		but:           but,
		mockMeta:      m.Spec.Metadata,
	}
}

func (k strictKnown) marked() bool {
	return k.redactedMarks.HasMarks()
}

func (k strictKnown) redactionHooks() HTTPRedactionHooks {
	if !k.redactedMarks.HasMarks() {
		return nil
	}
	return loadHTTPRedactionHooks()
}

// strictDiff returns the compared fields in which the live request differs
// from m's recording outside known noise, nil when m's recording is this
// call. live is where the live request went; ctx is its connection's, whose
// learn tracker tells the call's window on the application's clock.
func strictDiff(ctx context.Context, input *req, live destination, m *models.Mock, n strictNoise) []strictField {
	return strictDiffOpts(ctx, input, live, m, n, nil, nil, nil)
}

// strictDiffTracking is strictDiff while recording in used whether redaction
// or rotating-credential hooks excused any difference.
func strictDiffTracking(ctx context.Context, input *req, live destination, m *models.Mock, n strictNoise, used *strictRedactionUsed) []strictField {
	return strictDiffOpts(ctx, input, live, m, n, nil, nil, used)
}

// strictHeadDiff compares only the request head (method, destination, path,
// query, and headers) without inspecting the request body. Used during the
// pre-100-continue probe to check whether an earlier accepted recording matches
// the incoming Expect: 100-continue request head before its body is read.
func strictHeadDiff(ctx context.Context, input *req, live destination, m *models.Mock, n strictNoise) []strictField {
	r := m.Spec.HTTPReq
	if r == nil {
		return []strictField{field(models.MockFieldDiff{Path: "method", Kind: models.DiffKindMissingInMock, Actual: input.method})}
	}
	k := newStrictKnown(m, n, nil)
	k.envCtx = ctx
	var out []strictField
	if string(r.Method) != input.method {
		out = append(out, field(valueDiff("method", string(r.Method), input.method)))
	}
	for _, d := range destinationDiff(live, m) {
		out = append(out, field(d))
	}
	recPath, recQuery := recordedStrictURL(m)
	livePath := ""
	var liveQuery url.Values
	if input.url != nil {
		livePath, liveQuery = input.url.Path, input.url.Query()
	}
	out = append(out, k.pathDiffs(recPath, livePath)...)
	out = append(out, k.queryDiffs(recQuery, liveQuery)...)
	var absentOK func(key, recVal string) bool
	if k.n.absent != nil {
		absentOK = k.n.absent.AbsentOK(m)
	}
	out = append(out, k.headerDiffs(r.Header, input.header, input.sentBody(), absentOK)...)
	return out
}

// strictDiffWith is strictDiff with exact leaf places in but excused (as
// learned noise is, never bypassing type, presence, pattern guards, or
// declared clock rules) and, when bgSpans is non-nil, learned clock reads
// checked against bgSpans (learn.CallSpansOf, bounded by the set's begin,
// never by a serve) instead of learn.ClockSpanOf.
func strictDiffWith(ctx context.Context, input *req, live destination, m *models.Mock, n strictNoise, but map[string]bool, bgSpans []learn.Span) []strictField {
	return strictDiffOpts(ctx, input, live, m, n, but, bgSpans, nil)
}

func strictDiffOpts(ctx context.Context, input *req, live destination, m *models.Mock, n strictNoise, but map[string]bool, bgSpans []learn.Span, used *strictRedactionUsed) []strictField {
	r := m.Spec.HTTPReq
	if r == nil {
		return []strictField{field(models.MockFieldDiff{Path: "method", Kind: models.DiffKindMissingInMock, Actual: input.method})}
	}
	strictDiffs.Add(1)
	k := newStrictKnown(m, n, but)
	k.envCtx = ctx
	k.redactionUsed = used
	var out []strictField
	if string(r.Method) != input.method {
		out = append(out, field(valueDiff("method", string(r.Method), input.method)))
	}
	for _, d := range destinationDiff(live, m) {
		out = append(out, field(d))
	}
	recURL := recordedStrictURLMeta(m)
	livePath, liveRawQuery := "", ""
	var liveQuery url.Values
	if input.url != nil {
		livePath, liveRawQuery, liveQuery = input.url.Path, input.url.RawQuery, input.url.Query()
	}
	out = append(out, k.pathDiffsWithURL(recURL.path, recURL.escapedPath, livePath, input.url)...)
	out = append(out, k.queryDiffsWithRaw(recURL.rawQuery, recURL.malformedQuery, liveRawQuery, recURL.query, liveQuery)...)
	var absentOK func(key, recVal string) bool
	if k.n.absent != nil {
		absentOK = k.n.absent.AbsentOK(m)
	}
	out = append(out, k.headerDiffs(r.Header, input.header, input.sentBody(), absentOK)...)
	out = append(out, k.bodyDiffs(r, input)...)
	if bgSpans != nil {
		return append(out, k.clockDiffsIn(ctx, input, m, bgSpans)...)
	}
	return append(out, k.clockDiffs(ctx, input, m)...)
}

// strictDiffOffRoute compares an off-route recording m against input for
// strictClosest's pass 2, returning walkOnly(diffs) and true only when m has
// strictly fewer than limit differences (or any differences when limit == 0).
// Because pass 2 runs only when no recording in the pool is of the call's
// route, clockDiffs (which walkOnly drops for off-route recordings) cannot
// affect the result, and comparison stops as soon as the accumulated non-clock
// differences reach limit.
func strictDiffOffRoute(ctx context.Context, input *req, live destination, livePath string, liveQuery url.Values, m *models.Mock, n strictNoise, limit int) ([]strictField, bool) {
	r := m.Spec.HTTPReq
	if r == nil {
		if limit > 0 && 1 >= limit {
			return nil, false
		}
		return []strictField{field(models.MockFieldDiff{Path: "method", Kind: models.DiffKindMissingInMock, Actual: input.method})}, true
	}
	strictDiffs.Add(1)
	var out []strictField
	if string(r.Method) != input.method {
		out = append(out, field(valueDiff("method", string(r.Method), input.method)))
	}
	for _, d := range destinationDiff(live, m) {
		out = append(out, field(d))
	}
	if limit > 0 && len(out) >= limit {
		return nil, false
	}
	k := newStrictKnown(m, n, nil)
	k.envCtx = ctx
	recURL := recordedStrictURLMeta(m)
	out = append(out, k.pathDiffsWithURL(recURL.path, recURL.escapedPath, livePath, input.url)...)
	if limit > 0 && len(out) >= limit {
		return nil, false
	}
	liveRawQuery := ""
	if input.url != nil {
		liveRawQuery = input.url.RawQuery
	}
	out = append(out, k.queryDiffsWithRaw(recURL.rawQuery, recURL.malformedQuery, liveRawQuery, recURL.query, liveQuery)...)
	if limit > 0 && len(out) >= limit {
		return nil, false
	}
	var absentOK func(key, recVal string) bool
	if k.n.absent != nil {
		absentOK = k.n.absent.AbsentOK(m)
	}
	out = append(out, k.headerDiffs(r.Header, input.header, input.sentBody(), absentOK)...)
	if limit > 0 && len(out) >= limit {
		return nil, false
	}
	out = append(out, k.bodyDiffs(r, input)...)
	if limit > 0 && len(out) >= limit {
		return nil, false
	}
	return walkOnly(out), true
}

// clockDiffs are the places the learn step learned as reads of the
// application's clock (k.clocks) at which the call carries no such read made
// in its own window on the application's clock (learn.ClockSpanOf for the
// recording m it is checked against, learn.CheckClockReadForm), each with the
// reason it gives. A place learned by its form passes by that form where the
// store says the replay turned the time default on (k.n.timeForm); otherwise
// the form is set aside, which fails closed. None where keploy.yml's noise
// reaches the place, which
// the user declared not compared. A url place is read as the learn step
// read it (clockReads): a path segment in the path that url noise masked
// whole, and a url pattern excuses only the read it covers. Every place is
// checked, whatever the walk found: a value equal to its recording is a
// read of this run's clock only where the application's clock showed it in
// the call's window, and a place the call does not carry, or keploy cannot
// read, is refused. So is every place where keploy cannot tell the
// application's clock at the call.
func (k strictKnown) clockDiffs(ctx context.Context, input *req, m *models.Mock) []strictField {
	if len(k.clocks) == 0 {
		return nil
	}
	span, known := learn.ClockSpanOf(ctx, input.arrived, m)
	return k.clockDiffsBy(ctx, input, m, func(shape string, o models.ClockOffset, live learn.Leaf) (bool, string) {
		return learn.CheckClockReadForm(shape, o, live, span, known, k.n.timeForm)
	})
}

// clockDiffsIn is clockDiffs checked against spans (learn.CallSpansOf, the
// background call's spans bounded by the set's begin, never by a serve): a
// clock read holds if it holds in any span of spans; when spans is empty,
// check is called with known=false (which fails closed for range-checked
// reads and still honours form-only reads under the time default).
func (k strictKnown) clockDiffsIn(ctx context.Context, input *req, m *models.Mock, spans []learn.Span) []strictField {
	if len(k.clocks) == 0 {
		return nil
	}
	return k.clockDiffsBy(ctx, input, m, func(shape string, o models.ClockOffset, live learn.Leaf) (bool, string) {
		if len(spans) == 0 {
			return learn.CheckClockReadForm(shape, o, live, learn.Span{}, false, k.n.timeForm)
		}
		var lastWhy string
		for _, s := range spans {
			ok, why := learn.CheckClockReadForm(shape, o, live, s, true, k.n.timeForm)
			if ok {
				return true, ""
			}
			lastWhy = why
		}
		return false, lastWhy
	})
}

// clockDiffsBy checks every non-claim learned/declared clock place in
// k.clocks by calling check on each carried, unexcused read of the place.
func (k strictKnown) clockDiffsBy(ctx context.Context, input *req, m *models.Mock, check func(shape string, o models.ClockOffset, live learn.Leaf) (bool, string)) []strictField {
	var leaves map[string]learn.Leaf
	var livePath urlPath
	if input.url != nil {
		leaves = learnNoise{}.shape(liveParts(ctx, input), "").Leaves
		livePath = k.urlPathOf(input.url.Path)
	}
	recLeaves := learnNoise{}.shape(recordedParts(m), "").Leaves
	recPath, _ := recordedStrictURL(m)
	rec := k.urlPathOf(recPath)
	read := k.pathReadings(rec)
	places := make([]string, 0, len(k.clocks))
	for p, o := range k.clocks {
		if _, claim := learn.ClaimClockField(p, o); claim {
			// A time in a claim of a JWT: the walk checks its token
			// (claimsHeld), no leaf here.
			continue
		}
		places = append(places, p)
	}
	sort.Strings(places)
	var out []strictField
	for _, p := range places {
		// The reason names the field as a failed test's reason does (its
		// shape), never a value an object key of it may be.
		f := clockField(p)
		for _, r := range k.clockReads(p, leaves, recLeaves, livePath, rec, read) {
			if r.excused {
				continue
			}
			if !r.carried {
				// The call carries nothing at the place: no value is checked.
				f.why, f.clock = learn.ClockReadAbsent(f.shape, k.clocks[p]), true
				break
			}
			if ok, why := check(f.shape, k.clocks[p], r.live); !ok {
				f.why, f.clock = why, true
				break
			}
		}
		if f.clock {
			out = append(out, f)
		}
	}
	return out
}

// clockRead is a value of the call clockDiffs checks at a place the learn
// step learned as a read of the application's clock: live, as the learn step
// read the place; carried, whether the call has a value there; excused,
// whether keploy.yml's noise reaches the read, which is then not checked.
type clockRead struct {
	live             learn.Leaf
	carried, excused bool
}

// clockReads are the values of the call clockDiffs checks at place p,
// learned as k.clocks[p], each as the recording's (recLeaves, recPath) and
// the call's (leaves, livePath) values there say: a query value and a path
// segment in the reading clockReadAt gives, a path segment at the learn
// step's url.path.<i> (urlPath.at); other places as the learn step shapes
// them, which keploy.yml's noise reaches as userNoiseAt says. Where a
// pattern that crosses "/" joined the recorded path's segments, the masked
// path's segment i (the learn step's place under that pattern) and the
// path's own segment i (urlPath.ownAt, its place before the pattern was
// added) may be other segments, and a mock records no url noise with its
// places: the segment is the one the recording says the learn step read
// (read, pathReadings), and where it does not say, both, the own segment
// where it holds a value of the learned read's form that noise does not
// excuse, so a learned instant is never left unchecked; elsewhere the own
// segment is the one at reads, checked again.
func (k strictKnown) clockReads(p string, leaves, recLeaves map[string]learn.Leaf, livePath, rec urlPath, read pathReadings) []clockRead {
	o := k.clocks[p]
	if i, segment := pathPlace(p); segment {
		if read.of(i) == readOwn {
			l, carried := livePath.ownAt(i)
			r, _ := rec.ownAt(i)
			text, excused := clockReadAt(o, r, l)
			return []clockRead{{segmentLeaf(p, text), carried, excused}}
		}
		l, carried := livePath.at(i)
		r, _ := rec.at(i)
		text, excused := clockReadAt(o, r, l)
		reads := []clockRead{{segmentLeaf(p, text), carried, excused}}
		if read.of(i) == readMasked {
			return reads
		}
		if l, ok := livePath.ownAt(i); ok {
			r, _ := rec.ownAt(i)
			text, excused := clockReadAt(o, r, l)
			if own := segmentLeaf(p, text); !excused && learn.ReadsAsClockRead(o, own) {
				reads = append(reads, clockRead{own, true, false})
			}
		}
		return reads
	}
	live, carried := leaves[p]
	if strings.HasPrefix(p, "url.query.") {
		var excused bool
		live.Value, excused = clockReadAt(o, k.urlValueOf(recLeaves[p].Value), k.urlValueOf(live.Value))
		return []clockRead{{live, carried, excused}}
	}
	return []clockRead{{live, carried, k.userNoiseAt(p, recLeaves[p], live)}}
}

// pathReading is the segment of a recorded path clockReads reads a place
// url.path.<i> the learn step learned as a read of the application's clock
// at, where a pattern that crosses "/" joined the path's segments
// (urlPath.joined): the masked path's segment i (urlPath.at), the path's
// own segment i (urlPath.ownAt), or both, where the recording does not say
// which.
type pathReading uint8

const (
	readMasked pathReading = 1 << iota
	readOwn
	readBoth = readMasked | readOwn
)

// pathReadings are what a recorded path says of the segments its mock's
// places url.path.<i> were read at (pathReadings.of): held, the readings
// each place's recorded segments hold the learned read in, and every, those
// every place's do.
type pathReadings struct {
	every pathReading
	held  map[int]pathReading
}

// of is the reading of the place url.path.<i>: the one every place allows
// where there is one; else the path's own segment where the place's
// recorded own segment alone holds the read; else both. Both, not the
// masked segment alone, where its recorded masked segment alone holds it:
// the own segment is then checked only where the call holds a value of the
// read's form there (clockReads), which the recording does not.
func (r pathReadings) of(i int) pathReading {
	if r.every == readMasked || r.every == readOwn {
		return r.every
	}
	if r.held[i] == readOwn {
		return readOwn
	}
	return readBoth
}

// pathReadings are the readings of the places url.path.<i> the mock learned
// as reads of the application's clock (k.clocks) in rec, its recorded
// path: both where no pattern that crosses "/" joined rec's segments. The
// learn step learned a place from the recorded value it read there, so a
// place is read only at a segment whose recorded value holds the learned
// read (maskedHolds, learn.ReadsAsClockRead): where every place's recorded segments hold it in
// one path alone, masked or as sent, the place is read in that path (the
// time range /users/123/events/<from>/<to> under /users/[0-9]+ is read in
// the masked path, whose segment 2 alone holds <from>); else as
// pathReadings.of says, both where the recording does not tell (fail
// closed).
func (k strictKnown) pathReadings(rec urlPath) pathReadings {
	if !rec.joined() {
		return pathReadings{}
	}
	r := pathReadings{every: readBoth, held: map[int]pathReading{}}
	for p, o := range k.clocks {
		i, ok := pathPlace(p)
		if !ok {
			continue
		}
		var h pathReading
		if i < len(rec.segs) && maskedHolds(o, rec.segs[i], marksAt(rec.mask, i)) {
			h |= readMasked
		}
		if v, ok := rec.ownAt(i); ok && learn.ReadsAsClockRead(o, segmentLeaf(p, v.sent)) {
			h |= readOwn
		}
		r.held[i] = h
		r.every &= h
	}
	return r
}

// maskedHolds reports whether text, a recorded masked path segment with its
// mask's marks (urlPath.mask), holds the learned read o: a value of its
// form (learn.ReadsAsClockRead), or one url noise covers the read in
// (readCovered), a mask that may hide the value the learn step read before
// its pattern was added. The path's own segment is the recorded text
// itself: it holds the read only where it is of the read's form.
func maskedHolds(o models.ClockOffset, text string, marks []bool) bool {
	return learn.ReadsAsClockRead(o, learn.Leaf{Type: learn.String, Value: text}) || readCovered(o, text, marks)
}

// userNoiseAt reports whether keploy.yml's noise reaches place, in the learn
// step's dialect, as the recording (rec) and the call (live) hold it: its
// header names and its request-body paths. A pattern reaches it only when it
// matches both values, as the walk excuses a field (jsonDiffs, headerDiffs).
// A url place is read in clockReadAt, where a url pattern excuses only the
// read it covers.
func (k strictKnown) userNoiseAt(place string, rec, live learn.Leaf) bool {
	switch {
	case strings.HasPrefix(place, "header."):
		name := strings.TrimPrefix(place, "header.")
		pats := k.n.headerPats[name]
		return k.n.header[name] || matchesAny(pats, rec.Value) && matchesAny(pats, live.Value)
	case strings.HasPrefix(place, "body."):
		path := riskOf(strings.TrimPrefix(place, "body."))
		return k.n.body.Covers(path, noiseText(rec), true) && k.n.body.Covers(path, noiseText(live), true)
	}
	return false
}

// urlValue is a url value (a query parameter's value, a path segment) in
// the two forms the learn step may have read it in: as sent, with taken[j]
// whether a url pattern's match took byte j; and masked, as keploy.yml's url
// noise masks it now (maskURL), with mask[j] whether byte j is a mask's.
// nil marks mark no byte.
type urlValue struct {
	sent   string
	taken  []bool
	masked string
	mask   []bool
}

// urlValueOf is s, a query parameter's value, as keploy.yml's url noise
// reads it, matched in s alone as the walk and the learn step match it.
func (k strictKnown) urlValueOf(s string) urlValue {
	masked, mask, taken := maskURL(s, k.n.url)
	return urlValue{sent: s, taken: taken, masked: masked, mask: mask}
}

// clockReadAt is a url value of the call (live) at a place the learn step
// learned as o, a read of the application's clock, as clockDiffs checks it,
// with rec, the recording's value there: the text the read is checked in,
// and whether keploy.yml's url noise excuses the read. The value is read in
// the masked form where a pattern masked some of the recording's value and
// its masked value is still of the read's form (learn.ReadsAsClockRead): a
// word read (o.Word) the learn step read under the url noise keploy.yml has
// now. Otherwise it is read as sent: the learn step read it before a
// pattern was added, no pattern matches in the recording's value, or the
// read is of the value whole, which a mask in it leaves no instant. Noise
// excuses the read only where a pattern's matches cover all of the read's
// own bytes, its word or its whole value, in both (readCovered): a pattern
// excuses only the words it matches, so a learned read in the same value or
// joined segment that it does not cover, or covers in part, is still
// checked.
func clockReadAt(o models.ClockOffset, rec, live urlValue) (text string, excused bool) {
	r, rn, l, ln := rec.sent, rec.taken, live.sent, live.taken
	if rec.masked != rec.sent && learn.ReadsAsClockRead(o, learn.Leaf{Type: learn.String, Value: rec.masked}) {
		r, rn, l, ln = rec.masked, rec.mask, live.masked, live.mask
	}
	return l, readCovered(o, r, rn) && readCovered(o, l, ln)
}

// readCovered reports whether marks (a url value's, urlValue) mark every
// byte of the read o names in text: its word (o.Word, where text holds the
// recorded text on both sides of it) or text whole.
func readCovered(o models.ClockOffset, text string, marks []bool) bool {
	if marks == nil {
		return false
	}
	start, end := 0, len(text)
	if !o.Word.IsZero() {
		if !o.Word.Valid() {
			return false
		}
		if _, changed := o.Word.WordOf(text); changed != "" {
			return false
		}
		start, end = o.Word.Start, len(text)-o.Word.After
	}
	return start < end && !slices.Contains(marks[start:end], false)
}

// arrayIndex is an array position in the learn step's dialect ([0]), which
// the request matcher's writes [].
var arrayIndex = regexp.MustCompile(`\[[0-9]+\]`)

// parseRecordedURL parses a recorded request's URL (models.ParseRequestURL):
// "//v1/charge" is a path, not a host, so its segments are counted as the
// call's are.
func parseRecordedURL(raw string) (*url.URL, error) {
	return models.ParseRequestURL(raw)
}

// riskOf is a body path in the learn step's dialect (items[0].at) in the
// request matcher's, which keploy.yml's noise is written in (items[].at).
func riskOf(exact string) string {
	return arrayIndex.ReplaceAllString(exact, "[]")
}

// clockField is the field a refused read of the application's clock at
// place (the learn step's dialect) is, named as the walk names that field.
func clockField(place string) strictField {
	switch {
	case strings.HasPrefix(place, "url.path."):
		return field(models.MockFieldDiff{Path: "path", Kind: models.DiffKindValueChanged})
	case strings.HasPrefix(place, "url.query."):
		name := strings.TrimPrefix(place, "url.query.")
		return shaped("query."+name, "query."+shapeKey(name), models.DiffKindValueChanged, "", "")
	case strings.HasPrefix(place, "body."):
		risk := riskOf(strings.TrimPrefix(place, "body."))
		keys := strings.Split(risk, ".")
		for i, key := range keys {
			base := strings.TrimRight(key, "[]")
			keys[i] = shapeKey(base) + key[len(base):]
		}
		return shaped("body."+risk, "body."+strings.Join(keys, "."), models.DiffKindValueChanged, "", "")
	}
	return field(models.MockFieldDiff{Path: place, Kind: models.DiffKindValueChanged})
}

func valueDiff(path, expected, actual string) models.MockFieldDiff {
	return models.MockFieldDiff{Path: path, Kind: models.DiffKindValueChanged, Expected: expected, Actual: actual}
}

// recordedURL is a recorded request's path and query: the recorded URL's own
// query, or, for a recording that kept it only there, URLParams (which joins
// a repeated parameter's values with ", "). The path is decoded, as the
// request matcher, the learn step and keploy.yml's url noise read it: a
// percent-encoded slash ("a%2Fb") reads as two segments.
func recordedURL(r *models.HTTPReq) (string, url.Values) {
	path, _, _, q := recordedURLWithEscaped(r)
	return path, q
}

func recordedURLWithEscaped(r *models.HTTPReq) (string, string, string, url.Values) {
	u, err := parseRecordedURL(r.URL)
	if err != nil {
		return r.URL, r.URL, "", nil
	}
	switch {
	case u.RawQuery != "":
		return u.Path, u.EscapedPath(), u.RawQuery, u.Query()
	case len(r.URLParams) > 0:
		q := make(url.Values, len(r.URLParams))
		for key, v := range r.URLParams {
			q[key] = strings.Split(v, ", ")
		}
		return u.Path, u.EscapedPath(), "", q
	}
	return u.Path, u.EscapedPath(), "", nil
}

// pathDiffs compares two paths segment by segment, after keploy.yml's url
// noise is masked in both (urlPath); a segment the mock learned
// (url.path.<i>) may differ (segmentMayDiffer). When a URLPathRedaction hook
// is registered and redacts live, the redacted path is also compared against
// rec.
func (k strictKnown) pathDiffs(rec, live string) []strictField {
	diffs, _ := k.pathDiffsInternal(rec, escapedPathForHook(rec), live, escapedPathForHook(live), nil, false)
	return diffs
}

func (k strictKnown) pathDiffsWithExcusals(rec, live string) ([]strictField, []envrewrite.FieldExcusal) {
	return k.pathDiffsInternal(rec, escapedPathForHook(rec), live, escapedPathForHook(live), nil, true)
}

func (k strictKnown) pathDiffsWithURL(rec, recEscaped, live string, liveURL *url.URL) []strictField {
	diffs, _ := k.pathDiffsInternal(rec, recEscaped, live, "", liveURL, false)
	return diffs
}

func (k strictKnown) pathDiffsInternal(rec, recEscaped, live, liveEscaped string, liveURL *url.URL, collect bool) ([]strictField, []envrewrite.FieldExcusal) {
	if rec == live {
		return nil, nil
	}
	excusal := func(keys []string, excused bool) []envrewrite.FieldExcusal {
		if !collect || !excused {
			return nil
		}
		return []envrewrite.FieldExcusal{envrewrite.SubstitutedFieldExcusal("path", keys)}
	}
	if k.redactedMarks.HasRedactedURLPath() {
		liveEsc := liveEscaped
		if liveURL != nil {
			liveEsc = liveEscapedPath(liveURL)
		}
		if redEsc, ok := redactedLivePath(liveEsc); ok {
			if redEsc == recEscaped {
				k.noteRedacted()
				return nil, nil
			}
			redDec := unescapePathOrRaw(redEsc)
			if redDec == rec {
				k.noteRedacted()
				return nil, nil
			}
			if same, keys, excused := k.pathsEqual(rec, redDec); same {
				k.noteRedacted()
				return nil, excusal(keys, excused)
			}
		}
	}
	if same, keys, excused := k.pathsEqual(rec, live); same {
		return nil, excusal(keys, excused)
	}
	f := field(valueDiff("path", rec, live))
	if k.redactedMarks.HasRedactedURLPath() {
		f.why = `redacted URL path differed; if this path varies across runs, add a value-matching pattern under keploy.yml test.globalNoise.global.url (e.g. url: {"<pattern>": []})`
	}
	return []strictField{f}, nil
}

// pathsEqual reports whether rec and live are the same path segment by segment
// (segmentMayDiffer), a segment an admission env rewrite explains excused; keys
// are those rewrites' env names.
func (k strictKnown) pathsEqual(rec, live string) (same bool, keys []string, excused bool) {
	r, l := k.urlPathOf(rec), k.urlPathOf(live)
	if len(r.segs) != len(l.segs) {
		return false, nil, false
	}
	read := k.pathReadings(r)
	for i := range r.segs {
		if r.segs[i] != l.segs[i] && !k.segmentMayDiffer(i, r, l, read) {
			envKeys, ok := envrewrite.MatchValue(k.envCtx, r.segs[i], l.segs[i])
			if !ok {
				return false, nil, false
			}
			excused = true
			keys = append(keys, envKeys...)
		}
	}
	return true, keys, excused
}

// segmentMayDiffer reports whether the path segment at i may differ from its
// recording's: the mock learned it as noise, or as a read of the
// application's clock and, in the reading clockDiffs checks (rec and live
// are the two paths, urlPath.at, clockReadAt), keploy.yml's url noise
// covers the read in both, where clockDiffs checks none, or the call's
// segment is a value of that read's form (learn.ReadsAsClockRead), whose
// instant clockDiffs checks. A segment of no such form ("me" where an
// instant was) is no read of any clock: it differs as one with nothing
// learned does, and its recording is of another route. Where the recording
// says the learn step read the place at the path's own segment i (read,
// pathReadings), or i is no learned place, the masked segment i is another
// segment than the place's: it may differ only where it is, whole, the own
// segment of a place read as sent, which clockDiffs checks (ownClockAt).
func (k strictKnown) segmentMayDiffer(i int, rec, live urlPath, read pathReadings) bool {
	place := "url.path." + strconv.Itoa(i)
	if k.learnedNoiseAt(place, "") {
		return true
	}
	o, clock := k.clocks[place]
	if !clock || read.of(i) == readOwn {
		return k.ownClockAt(i, rec, live, read)
	}
	r, _ := rec.at(i)
	l, _ := live.at(i)
	text, excused := clockReadAt(o, r, l)
	return excused || learn.ReadsAsClockRead(o, segmentLeaf(place, text))
}

// ownClockAt reports whether the masked segment i of a path a pattern that
// crosses "/" joined is, in both paths (rec and live), the path's own
// segment j whole (urlPath.ownIndexOf), j a place the learn step learned as
// a read of the application's clock and the recording says it read as sent
// (read, pathReadings), and the call's segment a value of the read's form
// (learn.ReadsAsClockRead): clockDiffs checks its instant at url.path.<j>,
// which no url noise excuses there (no pattern took a byte of it), so it
// may differ. A segment the call's path joins otherwise is of another
// route.
func (k strictKnown) ownClockAt(i int, rec, live urlPath, read pathReadings) bool {
	j := rec.ownIndexOf(i)
	if j < 0 || live.ownIndexOf(i) != j {
		return false
	}
	place := "url.path." + strconv.Itoa(j)
	o, clock := k.clocks[place]
	if !clock || read.of(j) != readOwn {
		return false
	}
	return learn.ReadsAsClockRead(o, segmentLeaf(place, live.own[j]))
}

// segmentLeaf is a path segment's leaf at place, as the learn step shapes it
// (learnNoise.shape).
func segmentLeaf(place, seg string) learn.Leaf {
	return learn.Leaf{Path: place, Noise: place, Type: learn.String, Value: seg}
}

// pathPlace is the segment a place of the learn step's dialect names
// (url.path.<i>, as it writes one), if it names one. A place it never
// writes (url.path.-1, url.path.01), a file's edit, names none: the call
// carries nothing there.
func pathPlace(place string) (int, bool) {
	n, ok := strings.CutPrefix(place, "url.path.")
	if !ok {
		return 0, false
	}
	// Atoi's i on an error is 0 or a bound, whose decimal is never n.
	i, _ := strconv.Atoi(n)
	return i, i >= 0 && strconv.Itoa(i) == n
}

// urlPath is a path as keploy.yml's url noise reads it, in the walk
// (pathDiffs) and the clock check (clockDiffs) alike: each pattern's matches
// masked in the whole path in turn, as maskURLNoise masks them, so a pattern
// that crosses "/" or anchors the whole path masks what it matches there,
// whatever it matches in one segment alone.
type urlPath struct {
	// segs are the masked path's segments, its leading "/" dropped, as the
	// learn step splits it (learnNoise.segments) and names its places
	// (url.path.<i>); mask[i][j] says whether byte j of segs[i] is a
	// mask's.
	segs []string
	mask [][]bool
	// own are the path's own segments, and taken[i][j] says whether a
	// pattern's match took byte j of own[i].
	own   []string
	taken [][]bool
}

// urlPathOf is path as keploy.yml's url noise (k.n.url) reads it. Where no
// pattern matches in it, its masked segments are its own, and nothing is
// marked: the path is split once, as with no url noise.
func (k strictKnown) urlPathOf(path string) urlPath {
	start := 0
	if strings.HasPrefix(path, "/") {
		start = 1
	}
	text, mask, taken := maskURL(path, k.n.url)
	if mask == nil {
		segs := strings.Split(path[start:], "/")
		return urlPath{segs: segs, own: segs}
	}
	if strings.HasPrefix(text, "/") {
		text, mask = text[1:], mask[1:]
	}
	var u urlPath
	u.segs, u.mask = splitMarked(text, mask)
	u.own, u.taken = splitMarked(path[start:], taken[start:])
	return u
}

// splitMarked is text split at each "/", as strings.Split splits it, each
// segment with its bytes' marks (marks[j] of text[j]).
func splitMarked(text string, marks []bool) (segs []string, segMarks [][]bool) {
	at := 0
	for _, seg := range strings.Split(text, "/") {
		segs, segMarks = append(segs, seg), append(segMarks, marks[at:at+len(seg)])
		at += len(seg) + 1
	}
	return segs, segMarks
}

// maskURL is s as keploy.yml's url noise (pats) masks it, each pattern's
// matches replaced in turn as maskURLNoise replaces them, with mask[j]
// whether byte j of masked is a mask's and taken[j] whether a pattern's
// match took s[j]; both nil where no pattern matches in s.
func maskURL(s string, pats []*regexp.Regexp) (masked string, mask, taken []bool) {
	// from[j] is the byte of s that masked[j] is, or -1 for a byte of a
	// mask; nil while no pattern has matched.
	masked = s
	var from []int
	for i, re := range pats {
		locs := re.FindAllStringIndex(masked, -1)
		if len(locs) == 0 {
			continue
		}
		if from == nil {
			from = make([]int, len(s))
			for j := range from {
				from[j] = j
			}
		}
		placeholder := urlNoisePlaceholderOf(i)
		var b strings.Builder
		next := make([]int, 0, len(from)+len(locs)*len(placeholder))
		last := 0
		for _, loc := range locs {
			b.WriteString(masked[last:loc[0]])
			next = append(next, from[last:loc[0]]...)
			b.WriteString(placeholder)
			for range len(placeholder) {
				next = append(next, -1)
			}
			last = loc[1]
		}
		b.WriteString(masked[last:])
		masked, from = b.String(), append(next, from[last:]...)
	}
	if from == nil {
		return s, nil, nil
	}
	mask, taken = make([]bool, len(masked)), make([]bool, len(s))
	for j := range taken {
		taken[j] = true
	}
	for j, f := range from {
		if f < 0 {
			mask[j] = true
		} else {
			taken[f] = false
		}
	}
	return masked, mask, taken
}

// at is the path's segment at the learn step's place url.path.<i>: the
// masked path's segment i, read as the application sent it too where no
// pattern crossed "/" (the masked path's segments are then the path's own,
// one for one); or, past the masked path's segments, where a pattern that
// crosses "/" joined the path's segments since the learn step read it, the
// path's own segment i (ownAt). ok is false where neither has a segment i.
func (u urlPath) at(i int) (v urlValue, ok bool) {
	switch {
	case i < len(u.segs) && !u.joined():
		return urlValue{sent: u.own[i], taken: marksAt(u.taken, i), masked: u.segs[i], mask: marksAt(u.mask, i)}, true
	case i < len(u.segs):
		m := marksAt(u.mask, i)
		return urlValue{sent: u.segs[i], taken: m, masked: u.segs[i], mask: m}, true
	}
	return u.ownAt(i)
}

// ownAt is the path's own segment i, as the learn step read url.path.<i>
// before a pattern that crosses "/" was added, read as sent in both forms.
func (u urlPath) ownAt(i int) (v urlValue, ok bool) {
	if i >= len(u.own) {
		return urlValue{}, false
	}
	t := marksAt(u.taken, i)
	return urlValue{sent: u.own[i], taken: t, masked: u.own[i], mask: t}, true
}

// joined reports whether a pattern that crosses "/" joined the path's
// segments, so the masked path's segment i may be another than its own.
func (u urlPath) joined() bool { return len(u.segs) != len(u.own) }

// ownIndexOf is the path's own segment its masked segment i is, whole,
// where a pattern that crosses "/" joined the path's segments (joined); -1
// where it is none. A masked segment that holds no mask's byte is one own
// segment, every byte of it: a pattern's match leaves a mask where it took
// a byte, and a "/" no match took ends a segment in both. It is the own
// segment whose first byte is the first no match took after those the
// masked segments before i hold ("/"s aside). An empty segment holds no
// byte to place it by: none.
func (u urlPath) ownIndexOf(i int) int {
	if !u.joined() || u.segs[i] == "" || slices.Contains(u.mask[i], true) {
		return -1
	}
	before := 0
	for _, m := range u.mask[:i] {
		before += unmarked(m)
	}
	for j, t := range u.taken {
		kept := unmarked(t)
		if before == 0 && kept > 0 {
			return j
		}
		before -= kept
	}
	return -1
}

// unmarked is the number of bytes marks leaves unmarked.
func unmarked(marks []bool) int {
	n := 0
	for _, m := range marks {
		if !m {
			n++
		}
	}
	return n
}

// marksAt is marks[i], none where nothing is marked.
func marksAt(marks [][]bool, i int) []bool {
	if marks == nil {
		return nil
	}
	return marks[i]
}

// queryDiffs compares two queries: the same parameters, each with the same
// values (keploy.yml's url noise masked in both), a repeated parameter's in
// any order, as the request matcher and the learn step read them (an app may
// build them from a set); one value the mock learned (url.query.<name>) may
// differ. Parameters keploy itself adds (keploy*) are not compared. A SigV4
// presigned URL's signing parameters are read by their grammar
// (presignedDiffs).
func (k strictKnown) queryDiffsWithRaw(recRaw string, recMalformed bool, liveRaw string, rec, live url.Values) []strictField {
	if k.redactedMarks.HasRedactedRawQuery() {
		if hooks := k.redactionHooks(); hooks != nil && (recMalformed || isMalformedRawQuery(liveRaw)) {
			if hooks.MalformedRawQueryMatches(recRaw, liveRaw, live, k.noise) {
				k.noteRedacted()
				return nil
			}
			f := field(valueDiff("query", recRaw, liveRaw))
			f.why = `redacted URL query differed; if this query varies across runs, add a value-matching pattern under keploy.yml test.globalNoise.global.url (e.g. url: {"<pattern>": []})`
			return []strictField{f}
		}
	}
	return k.queryDiffs(rec, live)
}

func (k strictKnown) queryDiffs(rec, live url.Values) []strictField {
	diffs, _ := k.queryDiffsInternal(rec, live, false)
	return diffs
}

func (k strictKnown) queryDiffsWithExcusals(rec, live url.Values) ([]strictField, []envrewrite.FieldExcusal) {
	return k.queryDiffsInternal(rec, live, true)
}

func (k strictKnown) queryDiffsInternal(rec, live url.Values, collect bool) ([]strictField, []envrewrite.FieldExcusal) {
	byGrammar, signing := presignedDiffs(rec, live)
	names := map[string]bool{}
	for name := range rec {
		names[name] = true
	}
	for name := range live {
		names[name] = true
	}
	var out []strictField
	var excusals []envrewrite.FieldExcusal
	var hooks HTTPRedactionHooks
	if k.redactedMarks.HasAnyRedactedQuery() {
		hooks = k.redactionHooks()
	}
	for _, name := range sortedNames(names) {
		if strings.HasPrefix(strings.ToLower(name), "keploy") {
			continue
		}
		if byGrammar[name] {
			if name == amzCredential {
				out = append(out, signing...)
			}
			continue
		}
		rv, inRec := rec[name]
		lv, inLive := live[name]
		path, shape := "query."+name, "query."+shapeKey(name)
		switch {
		case !inLive:
			if len(rv) == 1 {
				if keys, ok := envrewrite.MatchEmptied(k.envCtx, rv[0]); ok {
					if collect {
						excusals = append(excusals, envrewrite.EmptiedFieldExcusal(path, keys))
					}
					continue
				}
			}
			out = append(out, shaped(path, shape, models.DiffKindMissingInLive, strings.Join(rv, ", "), ""))
			continue
		case !inRec:
			out = append(out, shaped(path, shape, models.DiffKindMissingInMock, "", strings.Join(lv, ", ")))
			continue
		}
		if sameMembers(maskValues(rv, k.n.url), maskValues(lv, k.n.url)) {
			continue
		}
		if len(rv) == 1 && len(lv) == 1 {
			if keys, ok := envrewrite.MatchValue(k.envCtx, rv[0], lv[0]); ok {
				if collect {
					excusals = append(excusals, envrewrite.SubstitutedFieldExcusal(path, keys))
				}
				continue
			}
		}
		if hooks != nil && len(rv) == len(lv) && k.redactedMarks.HasRedactedQuery(name) {
			allowValRedact := k.redactedMarks.HasExactQuery(name)
			if len(rv) == 1 {
				if hooks.QueryParamMatches(live, name, rv[0], lv[0], k.noise, allowValRedact) {
					k.noteRedacted()
					continue
				}
			} else {
				var mask func(string) string
				if len(k.n.url) > 0 {
					mask = func(s string) string { return maskURLNoise(s, k.n.url) }
				}
				if hooks.QueryValuesMatch(live, name, rv, lv, mask, k.noise, allowValRedact) {
					k.noteRedacted()
					continue
				}
			}
		}
		if len(rv) == 1 && len(lv) == 1 && k.learnedAt("url.query."+name, "") {
			continue
		}
		f := shaped(path, shape, models.DiffKindValueChanged, strings.Join(rv, ", "), strings.Join(lv, ", "))
		if k.redactedMarks.HasRedactedQuery(name) {
			f.why = fmt.Sprintf(`redacted query parameter %q differed; if this value varies across runs, add a value-matching pattern under keploy.yml test.globalNoise.global.url (e.g. url: {"<pattern>": []})`, name)
		}
		out = append(out, f)
	}
	return out, excusals
}

// headerDiffs compares two header sets: the same headers, each with the same
// value. Not compared: Host (the destination is, strict.go), Content-Length
// (the body is), keploy's own headers, and the headers known noise names. A
// header the mock learned (header.<name>) or whose recorded value the
// obfuscator redacted may change its value, not go away. Content-Type is
// compared by its media types, so a boundary minted per request is no
// difference; User-Agent by its first product token's name; Authorization by
// its SigV4 parts, and x-amz-content-sha256 with sent, the body the client
// sent (strict_sigv4.go).
func (k strictKnown) headerDiffs(rec map[string]string, live http.Header, sent []byte, absentOK func(key, recVal string) bool) []strictField {
	diffs, _ := k.headerDiffsWithExcusals(rec, live, sent, absentOK)
	return diffs
}

func (k strictKnown) headerDiffsWithExcusals(rec map[string]string, live http.Header, sent []byte, absentOK func(key, recVal string) bool) ([]strictField, []envrewrite.HeaderExcusal) {
	recH := make(map[string]string, len(rec))
	for _, name := range sortedStringKeys(rec) {
		ln := strings.ToLower(name)
		if _, dup := recH[ln]; !dup {
			recH[ln] = rec[name]
		}
	}
	liveH := make(map[string][]string, len(live))
	for name, vs := range live {
		ln := strings.ToLower(name)
		liveH[ln] = append(liveH[ln], vs...)
	}
	names := map[string]bool{}
	for n := range recH {
		names[n] = true
	}
	for n := range liveH {
		names[n] = true
	}
	var out []strictField
	var excusals []envrewrite.HeaderExcusal
	markedMock := k.marked()
	var hooks HTTPRedactionHooks
	if markedMock && k.redactedMarks.HasAnyRedactedHeader() {
		hooks = k.redactionHooks()
	}
	for _, name := range sortedNames(names) {
		if name == "host" || name == "content-length" || strings.HasPrefix(name, "keploy") ||
			(k.n.header[name] && (k.n.isUserHeader(name) || !k.redactedMarks.HasRotatingHeader(name))) {
			continue
		}
		if name == "transfer-encoding" && expectContinueRefusedOnly(k.envCtx) {
			continue
		}
		rv, inRec := recH[name]
		lvs, inLive := liveH[name]
		path := "header." + name
		// A header keploy.yml's noise guards with patterns is compared
		// unless its recorded and its live value each match one; why says
		// which side is outside them, by its length.
		pats, guarded := k.n.headerPats[name]
		refuse := func(f *strictField, live, recorded mismatch.ValueShapes) {
			if guarded {
				(&patternRefusal{patterns: patternStrings(pats), live: live, recorded: recorded}).refuse(f, path)
			}
		}
		switch {
		case !inLive:
			// Explicit keploy.yml pattern guards take precedence over all
			// automatic excusals (agent_headers and env_rewrite), matching the
			// !inRec, value-diff, learned-noise, and JWT-claim branches.
			if !guarded {
				if absentOK != nil && absentOK(name, rv) {
					continue
				}
				if ex, ok := envrewrite.MatchOutgoingHeader(k.envCtx, name, rv, "", true, false, k.mockMeta); ok {
					excusals = append(excusals, ex)
					continue
				}
			}
			f := field(models.MockFieldDiff{Path: path, Kind: models.DiffKindMissingInLive, Expected: rv})
			refuse(&f, mismatch.ShapesOf(valueShape(nil, false)), mismatch.ValueShapes{})
			out = append(out, f)
			continue
		case !inRec:
			lv := strings.Join(lvs, ",")
			if !guarded {
				if ex, ok := envrewrite.MatchOutgoingHeader(k.envCtx, name, "", lv, false, true, k.mockMeta); ok {
					excusals = append(excusals, ex)
					continue
				}
			}
			f := field(models.MockFieldDiff{Path: path, Kind: models.DiffKindMissingInMock, Actual: lv})
			refuse(&f, mismatch.ValueShapes{}, mismatch.ShapesOf(valueShape(nil, false)))
			out = append(out, f)
			continue
		}
		lv := strings.Join(lvs, ",")
		recOK, liveOK := guarded && matchesAny(pats, rv), guarded && matchesAny(pats, lv)
		if recOK && liveOK {
			continue
		}
		headerMarked := markedMock && k.redactedMarks.HasRedactedHeader(name)
		// Each side outside the patterns is named: widened to match one
		// alone, they would leave the call a miss. A recorded value the
		// obfuscator redacted is not held to them.
		recRedacted := (!markedMock && k.redacted(rv)) || headerMarked
		patternField := func(f strictField) strictField {
			refuse(&f, outside(!liveOK, valueShape(lv, true)), outside(!recOK && !recRedacted, valueShape(rv, true)))
			return f
		}
		// A SigV4 Authorization is read by its parts before learned noise:
		// its signature differs on every run, so a learner that reads the
		// header whole (L, at record's full round) learns it, and that must
		// not excuse its credential scope or signed headers (founder
		// decision 25). On unmarked legacy recordings an obfuscated value is
		// excused below; on marked recordings SigV4 is always compared
		// natively when parseSigV4Authorization succeeds.
		if name == "authorization" && (markedMock || !k.redacted(rv)) {
			if _, recSigV4 := parseSigV4Authorization(rv); recSigV4 {
				parts, ok := sigV4AuthorizationDiffs(rv, lv)
				if !ok {
					// The live one is no SigV4 (another scheme, SigV4A, a
					// second line): noise learned on a SigV4 recording was
					// learned for its signature, and excuses nothing else.
					parts = []strictField{field(valueDiff(path, rv, lv))}
				}
				for i := range parts {
					parts[i] = patternField(parts[i])
				}
				out = append(out, parts...)
				continue
			}
		}
		// keploy.yml's patterns decide a header they guard: no noise
		// learned on it excuses a value they refuse, and on unmarked legacy
		// recordings where the obfuscator redacted the recorded value, the
		// live one alone is held to them.
		if !guarded && (k.learnedAt(path, "") || (!markedMock && k.redacted(rv))) {
			continue
		}
		if !markedMock && k.redacted(rv) {
			if liveOK {
				continue
			}
			out = append(out, patternField(field(valueDiff(path, rv, lv))))
			continue
		}
		// A JWT whose claims hold times the learn step learned is held to
		// that check: its times by form, the rest of it as recorded. One
		// keploy.yml's patterns guard is decided by them alone.
		if claims, held, why := k.claimsHeld(path, rv, lv); claims && !guarded && rv != lv {
			if held {
				continue
			}
			f := field(valueDiff(path, rv, lv))
			f.why = path + " " + why
			out = append(out, f)
			continue
		}
		switch name {
		case "x-amz-content-sha256":
			if expectContinueRefusedOnly(k.envCtx) {
				if strings.EqualFold(strings.TrimSpace(rv), strings.TrimSpace(strings.Join(lvs, ","))) {
					continue
				}
			} else if samePayloadHash(rv, lvs, sent) {
				continue
			}
		default:
			if sameHeaderValue(name, rv, lvs) {
				continue
			}
			if !guarded {
				if ex, ok := envrewrite.MatchOutgoingHeader(k.envCtx, name, rv, lv, true, true, k.mockMeta); ok {
					excusals = append(excusals, ex)
					continue
				}
			}
		}
		if headerMarked {
			if guarded {
				if liveOK {
					continue
				}
				out = append(out, patternField(field(valueDiff(path, rv, lv))))
				continue
			}
			if hooks != nil && hooks.HeaderValueMatches(name, rv, lv, true) {
				k.noteRedacted()
				continue
			}
			if k.redactedMarks.HasRotatingHeader(name) && hooks != nil && hooks.IsRotatingValue(path, lv) {
				k.noteRotating()
				continue
			}
			f := patternField(field(valueDiff(path, rv, lv)))
			if f.why == "" {
				f.why = fmt.Sprintf("redacted header %q differed; if this credential varies across runs, declare header: {%s: []} under keploy.yml test.globalNoise.global.header", name, name)
			}
			out = append(out, f)
			continue
		}
		out = append(out, patternField(field(valueDiff(path, rv, lv))))
	}
	return out, excusals
}

// excusedAbsentHeadersForStrict returns the lowercased names of recorded
// headers absent from live that absentOK excused under strict comparison
// (skipping host, content-length, keploy*, patternless header noise, and
// pattern-guarded headerPats entries).
func excusedAbsentHeadersForStrict(mock *models.Mock, live http.Header, strictHeaderNoise map[string]bool, strictHeaderPats map[string][]*regexp.Regexp, absentOK func(key, recVal string) bool) []string {
	if absentOK == nil || mock == nil || mock.Spec.HTTPReq == nil || len(mock.Spec.HTTPReq.Header) == 0 {
		return nil
	}
	liveKeys := make(map[string]struct{}, len(live))
	for k := range live {
		liveKeys[strings.ToLower(k)] = struct{}{}
	}
	var excused []string
	seen := make(map[string]struct{})
	for _, k := range sortedStringKeys(mock.Spec.HTTPReq.Header) {
		lk := strings.ToLower(k)
		if _, dup := seen[lk]; dup {
			continue
		}
		seen[lk] = struct{}{}
		if lk == "host" || lk == "content-length" || strings.HasPrefix(lk, "keploy") || strictHeaderNoise[lk] {
			continue
		}
		if _, guarded := strictHeaderPats[lk]; guarded {
			continue
		}
		if _, inLive := liveKeys[lk]; inLive {
			continue
		}
		if absentOK(lk, mock.Spec.HTTPReq.Header[k]) {
			excused = append(excused, lk)
		}
	}
	return excused
}

// sameHeaderValue reports whether a header's recorded value (its lines joined
// with ",", as the recorder writes them) and its live lines are the same, in
// the same order: the order of a repeated header's lines is significant (RFC
// 9110 §5.3).
func sameHeaderValue(name, rec string, live []string) bool {
	switch name {
	case "content-type":
		return mediaTypeKey(rec) == mediaTypeKey(strings.Join(live, ","))
	case "user-agent":
		return productName(rec) == productName(strings.Join(live, ","))
	}
	return rec == strings.Join(live, ",")
}

// mediaTypeKey is a Content-Type's media types, lowercased and sorted, without
// their parameters.
func mediaTypeKey(ct string) string {
	mts := parseMediaTypes(ct)
	for i := range mts {
		mts[i] = strings.ToLower(mts[i])
	}
	sort.Strings(mts)
	return strings.Join(mts, ",")
}

// productName is a User-Agent's first product token without its version
// (RFC 9110 §10.1.5: product = token ["/" product-version]): what names the
// client, whose version an upgrade changes.
func productName(ua string) string {
	first := strings.TrimSpace(ua)
	if i := strings.IndexAny(first, " \t"); i >= 0 {
		first = first[:i]
	}
	name, _, _ := strings.Cut(first, "/")
	return name
}

// sameMembers reports whether a and b hold the same values, in any order.
func sameMembers(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	as, bs := slices.Clone(a), slices.Clone(b)
	sort.Strings(as)
	sort.Strings(bs)
	return slices.Equal(as, bs)
}

// maskValues are vals with keploy.yml's url noise masked, in their order.
func maskValues(vals []string, noise []*regexp.Regexp) []string {
	out := make([]string, len(vals))
	for i, v := range vals {
		out[i] = maskURLNoise(v, noise)
	}
	return out
}

// bodyEnvTracker collects value-free env-rewrite keys that excused request
// body differences on a winning mock (nil during candidate evaluation so the
// hot path allocates nothing).
type bodyEnvTracker struct {
	subKeys []string
	empKeys []string
}

func (t *bodyEnvTracker) addSub(keys []string) {
	if t != nil {
		t.subKeys = append(t.subKeys, keys...)
	}
}

func (t *bodyEnvTracker) addEmp(keys []string) {
	if t != nil {
		t.empKeys = append(t.empKeys, keys...)
	}
}

func (t *bodyEnvTracker) empty() bool {
	return t == nil || (len(t.subKeys) == 0 && len(t.empKeys) == 0)
}

func (t *bodyEnvTracker) excusals() []envrewrite.FieldExcusal {
	if t.empty() {
		return nil
	}
	switch {
	case len(t.subKeys) > 0 && len(t.empKeys) > 0:
		sub := envrewrite.SubstitutedFieldExcusal("body", t.subKeys)
		emp := envrewrite.EmptiedFieldExcusal("body", t.empKeys)
		return []envrewrite.FieldExcusal{{
			Field:  "body",
			Rule:   "pod_identity_value",
			Reason: sub.Reason + "; " + emp.Reason,
		}}
	case len(t.subKeys) > 0:
		return []envrewrite.FieldExcusal{envrewrite.SubstitutedFieldExcusal("body", t.subKeys)}
	default:
		return []envrewrite.FieldExcusal{envrewrite.EmptiedFieldExcusal("body", t.empKeys)}
	}
}

// bodyDiffs compares two bodies, by the recording's media type: a form or a
// multipart form field by field, JSON field by field and element by element,
// anything else byte for byte.
func (k strictKnown) bodyDiffs(r *models.HTTPReq, input *req) []strictField {
	return k.bodyDiffsTracked(r, input, nil)
}

func (k strictKnown) bodyDiffsWithExcusals(r *models.HTTPReq, input *req) ([]strictField, []envrewrite.FieldExcusal) {
	var track bodyEnvTracker
	diffs := k.bodyDiffsTracked(r, input, &track)
	return diffs, track.excusals()
}

func (k strictKnown) bodyDiffsTracked(r *models.HTTPReq, input *req, track *bodyEnvTracker) []strictField {
	if r.BodyUndecoded {
		if bytes.Equal(r.BodyRaw, input.body) {
			return nil
		}
		return []strictField{bodyChanged()}
	}
	rec, live := []byte(r.Body), input.body
	if bytes.Equal(rec, live) {
		return nil
	}
	recCT := headerValue(r.Header, "Content-Type")
	liveCT := input.header.Get("Content-Type")
	form := mediaTypeKey(recCT) == "application/x-www-form-urlencoded" && !variables.IsJSONDoc(string(rec)) && !variables.IsJSONDoc(string(live))
	markedMock := k.marked()
	if markedMock && k.redactedMarks.HasRedactedBody() {
		if hooks := k.redactionHooks(); hooks != nil {
			k.hooks = hooks
			k.bodyMatcher = hooks.NewStrictBodyMatcher(recCT, liveCT, rec, live, k.noise, !k.redactedMarks.HasWholeBodyMark(), k.redactedMarks.HasBodyPropagated())
			if k.bodyMatcher != nil && k.n.body.Empty() && k.bodyMatcher.WholeBodyMatches() {
				k.noteRedacted()
				return nil
			}
		}
	}
	// A whole recorded body the obfuscator's patterns match is one value it
	// redacted on unmarked legacy recordings, but for a form of one key whose
	// value it redacted by its key (oneKeyRedacted): that form is read key by
	// key, as any other, so keploy.yml's patterns on the key still hold the
	// live value.
	if !markedMock && k.redacted(r.Body) && (!form || !k.oneKeyRedacted(r.Body)) {
		return nil // the whole recorded body is a redacted value
	}
	switch {
	case form:
		return k.formDiffsTracked(r.Body, string(live), track)
	case mediaTypeKey(recCT) == "multipart/form-data":
		return k.multipartDiffs(recCT, r.Body, liveCT, live)
	}
	rv, rok := decodeJSONDoc(rec)
	lv, lok := decodeJSONDoc(live)
	if rok && lok {
		var out []strictField
		var path []JSONPathStep
		if k.bodyMatcher != nil {
			path = make([]JSONPathStep, 0, 8)
		}
		k.jsonDiffsTracked(rv, lv, path, "body", "", "body", false, &out, track)
		return out
	}
	if k.bodyMatcher != nil && k.bodyMatcher.WholeBodyMatches() {
		k.noteRedacted()
		return nil
	}
	if keys, ok := envrewrite.MatchValue(k.envCtx, string(rec), string(live)); ok {
		track.addSub(keys)
		return nil
	}
	f := bodyChanged()
	if markedMock && k.redactedMarks.HasRedactedBody() {
		f.why = `redacted body differed; if this value varies across runs, re-record or declare dynamic fields under keploy.yml test.globalNoise.global.requestbody`
	}
	return []strictField{f}
}

// bodyChanged is the field of a body that differs as a whole.
func bodyChanged() strictField {
	return field(models.MockFieldDiff{Path: "body", Kind: models.DiffKindValueChanged})
}

// formDiffs compares two form bodies key by key: the same keys, each with the
// same values, a repeated key's in any order, as the learn step reads them.
func (k strictKnown) formDiffs(rec, live string) []strictField {
	return k.formDiffsTracked(rec, live, nil)
}

func (k strictKnown) formDiffsTracked(rec, live string, track *bodyEnvTracker) []strictField {
	rf, rerr := url.ParseQuery(rec)
	lf, lerr := url.ParseQuery(live)
	if rerr != nil || lerr != nil {
		return []strictField{bodyChanged()}
	}
	redacted := k.redactedFormKeys(rec)
	names := map[string]bool{}
	for key := range rf {
		names[key] = true
	}
	for key := range lf {
		names[key] = true
	}
	var out []strictField
	for _, key := range sortedNames(names) {
		path, shape := "body."+key, "body."+shapeKey(key)
		rv, inRec := rf[key]
		lv, inLive := lf[key]
		// A key only the live body has is excused by an entry that does not
		// name id keys (CoversAdded); one that does speaks for the recorded
		// keys.
		if inRec && k.n.body.Covers(key, "", false) || !inRec && k.n.body.CoversAdded(key) {
			continue
		}
		switch {
		case !inLive:
			if len(rv) == 1 && !k.guards(key) {
				if keys, ok := envrewrite.MatchEmptied(k.envCtx, rv[0]); ok {
					track.addEmp(keys)
					continue
				}
			}
			out = append(out, k.oneSided(key, shape, models.DiffKindMissingInLive, "live", nil))
			continue
		case !inRec:
			out = append(out, k.oneSided(key, shape, models.DiffKindMissingInMock, "recorded", nil))
			continue
		}
		// keploy.yml's patterns decide a key they guard (fieldCovers): no
		// noise learned on it or redaction hook excuses a value they refuse.
		guarded := k.guards(key)
		markedMock := k.marked()
		formMarked := markedMock && k.redactedMarks.HasRedactedFormKey(key)
		if sameMembers(rv, lv) || (!guarded && (k.learnedAt(path, "") || (!markedMock && redacted[key]))) {
			continue
		}
		if !guarded && len(rv) == 1 && len(lv) == 1 {
			if keys, ok := envrewrite.MatchValue(k.envCtx, rv[0], lv[0]); ok {
				track.addSub(keys)
				continue
			}
		}
		if formMarked {
			liveOK := true
			if guarded {
				for _, v := range lv {
					if !k.n.body.Covers(key, v, true) {
						liveOK = false
						break
					}
				}
			}
			if liveOK {
				if k.bodyMatcher != nil && k.bodyMatcher.FormFieldMatches(key, rv, lv) {
					k.noteRedacted()
					continue
				}
				if k.redactedMarks.HasRotatingFormKey(key) && k.hooks != nil && len(lv) == 1 && k.hooks.IsRotatingValue("body.form."+key, lv[0]) {
					k.noteRotating()
					continue
				}
			}
		}
		// A JWT whose claims hold times the learn step learned is held to
		// that check (claimsHeld), of the key's values as the learn step
		// read them (formValue): a key of more than one value holds no one
		// token, and is refused. keploy.yml's patterns and a clock rule
		// decide a field they name alone.
		if !guarded {
			if claims, ok, claimWhy := k.claimsHeld(path, formValue(rv), formValue(lv)); claims {
				if ok {
					continue
				}
				f := shaped(path, shape, models.DiffKindValueChanged, "", "")
				if len(lv) != 1 {
					f.why = shape + " holds " + strconv.Itoa(len(lv)) + " values where one token was recorded"
				} else {
					f.why = shape + " " + claimWhy
				}
				out = append(out, f)
				continue
			}
		}
		// A recorded value the obfuscator redacted is not held to the
		// patterns; the key's other recorded values and the live ones are.
		recHeld := rv
		if formMarked {
			recHeld = nil
		} else if !markedMock {
			recHeld = k.unredacted(rv)
		}
		covered, refusal := k.fieldCovers(key, recHeld, lv)
		if covered {
			continue
		}
		f := shaped(path, shape, models.DiffKindValueChanged, "", "")
		k.refuseField(&f, refusal, path, shape)
		if f.why == "" && formMarked {
			f.why = fmt.Sprintf("redacted form field %q differed; if this value varies across runs, declare requestbody: {%s: []} under keploy.yml test.globalNoise.global.requestbody", path, key)
		}
		out = append(out, f)
	}
	return out
}

// fieldCovers reports whether keploy.yml's noise excuses the form or
// multipart field key, which both bodies hold, with the values rec and live:
// an entry with patterns does only when each value of each side matches one
// (an entry with none is read before). refusal is, where such an entry does
// not, why it is compared: the values of each side outside them, by shape (mismatch.ValueShapes).
func (k strictKnown) fieldCovers(key string, rec, live []string) (covered bool, refusal *patternRefusal) {
	if _, _, ok := k.n.body.Entry(key); !ok {
		return false, nil
	}
	refused := func(values []string) mismatch.ValueShapes {
		var out mismatch.ValueShapes
		for _, v := range values {
			if !k.n.body.Covers(key, v, true) {
				out.Add(valueShape(v, true))
			}
		}
		return out
	}
	liveOut, recOut := refused(live), refused(rec)
	if liveOut.Len() == 0 && recOut.Len() == 0 {
		return true, nil
	}
	return false, k.bodyRefusal(key, liveOut, recOut)
}

// guards reports whether keploy.yml's request-body entry with patterns names
// the form or multipart field key: those patterns decide its values.
func (k strictKnown) guards(key string) bool {
	pats, ok := k.n.body.Patterns(key)
	return ok && len(pats) > 0
}

// redactedFormKeys are the keys of a recorded form one of whose "key=value"
// segments, as written, the obfuscator redacted (its patterns are anchored on
// the segment).
func (k strictKnown) redactedFormKeys(rec string) map[string]bool {
	out := map[string]bool{}
	if k.values == nil {
		return out
	}
	for _, seg := range strings.Split(rec, "&") {
		if seg == "" || !k.values.IsNoisy(seg) {
			continue
		}
		raw, _, _ := strings.Cut(seg, "=")
		if key, err := url.QueryUnescape(raw); err == nil {
			out[key] = true
		}
	}
	return out
}

// oneKeyRedacted reports whether a recorded form body is one key=value
// segment whose value the obfuscator redacted by its key: it writes a pattern
// for the value as well as one for the key's segment, so the value matches
// one alone. A value it redacted whole (no key=value, or base64 padding read
// as one) leaves no such value.
func (k strictKnown) oneKeyRedacted(rec string) bool {
	_, raw, _ := strings.Cut(rec, "=")
	v, _ := url.QueryUnescape(raw) // "" when raw does not unescape: not redacted
	return k.redacted(v)
}

// unredacted are the values of vals the obfuscator did not redact, in their
// order: each value it redacts in a form matches a pattern of its own.
func (k strictKnown) unredacted(vals []string) []string {
	var out []string
	for _, v := range vals {
		if !k.redacted(v) {
			out = append(out, v)
		}
	}
	return out
}

// formPart is one part of a multipart form.
type formPart struct {
	name, file string
	data       []byte
}

// multipartDiffs compares two multipart forms part by part, each read by its
// own boundary: the same parts in the same order, each field with the same
// value and each file with the same name and bytes.
func (k strictKnown) multipartDiffs(recCT, rec, liveCT string, live []byte) []strictField {
	rp, rok := multipartParts(recCT, []byte(rec))
	lp, lok := multipartParts(liveCT, live)
	if !rok || !lok || len(rp) != len(lp) {
		return []strictField{bodyChanged()}
	}
	markedMock := k.marked()
	var out []strictField
	for i := range rp {
		path, shape := "body."+rp[i].name, "body."+shapeKey(rp[i].name)
		var refusal *patternRefusal
		var why string
		partMarked := markedMock && k.redactedMarks.HasRedactedMultipartPart(rp[i].name)
		guarded := k.guards(rp[i].name)
		livePatternOK := !guarded || k.n.body.Covers(rp[i].name, string(lp[i].data), true)
		switch {
		case rp[i].name != lp[i].name || rp[i].file != lp[i].file:
			return append(out, bodyChanged())
		case bytes.Equal(rp[i].data, lp[i].data):
			continue
		case partMarked && livePatternOK && k.bodyMatcher != nil && k.bodyMatcher.MultipartPartMatches(i, rp[i].name, rp[i].file, rp[i].data, lp[i].data):
			k.noteRedacted()
			continue
		case rp[i].file == "" && (k.n.body.Covers(rp[i].name, "", false) || !guarded && (k.learnedAt(path, "") || (!markedMock && k.redacted(string(rp[i].data))))):
			continue
		case rp[i].file == "":
			// A JWT whose claims hold times the learn step learned is held
			// to that check (claimsHeld). keploy.yml's patterns and a clock
			// rule decide a field they name alone.
			if !guarded {
				if claims, ok, claimWhy := k.claimsHeld(path, string(rp[i].data), string(lp[i].data)); claims {
					if ok {
						continue
					}
					why = shape + " " + claimWhy
					break
				}
			}
			// A recorded value the obfuscator redacted is not held to the
			// patterns; the live one is.
			held := []string{string(rp[i].data)}
			if partMarked || (!markedMock && k.redacted(held[0])) {
				held = nil
			}
			var covered bool
			if covered, refusal = k.fieldCovers(rp[i].name, held, []string{string(lp[i].data)}); covered {
				continue
			}
		}
		f := shaped(path, shape, models.DiffKindValueChanged, "", "")
		k.refuseField(&f, refusal, path, shape)
		if why != "" {
			f.why = why
		} else if f.why == "" && partMarked {
			f.why = fmt.Sprintf("redacted multipart field %q differed; if this value varies across runs, declare requestbody: {%s: []} under keploy.yml test.globalNoise.global.requestbody", path, rp[i].name)
		}
		out = append(out, f)
	}
	return out
}

func multipartParts(ct string, body []byte) ([]formPart, bool) {
	_, params, err := mime.ParseMediaType(ct)
	if err != nil || params["boundary"] == "" {
		return nil, false
	}
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	var out []formPart
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			return out, true
		}
		if err != nil {
			return nil, false
		}
		data, err := io.ReadAll(p)
		if err != nil {
			return nil, false
		}
		out = append(out, formPart{name: p.FormName(), file: p.FileName(), data: data})
	}
}

// decodeJSONDoc decodes one JSON document, its numbers as json.Number so a
// large integer keeps every digit.
func decodeJSONDoc(b []byte) (interface{}, bool) {
	if len(bytes.TrimSpace(b)) == 0 {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v interface{}
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	return v, true
}

// jsonDiffs walks a recorded and a live JSON value at exact (the learn step's
// dialect: body.items[0].id) and risk (the request matcher's, relative to the
// body: items[].id), adding each difference to out under risk's name, which
// is what keploy.yml's noise is written in, and under shape, risk's name with
// each key that may be a value written {}. Every object member, every array
// element by its position (an array in another order differs), and every
// scalar by value. learned: a container the mock learned holds this value, so
// only its type is compared.
func (k strictKnown) jsonDiffs(r, l interface{}, exact, risk, shape string, learned bool, out *[]strictField) {
	k.jsonDiffsTracked(r, l, nil, exact, risk, shape, learned, out, nil)
}

func (k strictKnown) jsonDiffsTracked(r, l interface{}, jsonPath []JSONPathStep, exact, risk, shape string, learned bool, out *[]strictField, track *bodyEnvTracker) {
	name := "body"
	dotPath := ""
	if exact != "body" {
		dotPath = strings.TrimPrefix(strings.TrimPrefix(exact, "body"), ".")
	}
	markedMock := k.marked()
	leafMarked := markedMock && k.redactedMarks.HasRedactedBodyPath(dotPath)
	// refusal is, where keploy.yml's noise guards this field with patterns
	// one side's value is outside of, why it is compared.
	var refusal *patternRefusal
	guarded, liveOK := false, false
	if risk != "" {
		name = "body." + risk
		var recOK bool
		recOK, liveOK = k.n.body.Covers(risk, scalarText(r), isScalar(r)), k.n.body.Covers(risk, scalarText(l), isScalar(l))
		if recOK && liveOK {
			return
		}
		// Not both covered: an entry that names the field has patterns.
		// Each side outside them is named, but a recorded value the
		// obfuscator redacted, which is not held to them.
		recRedacted := (!markedMock && k.redacted(scalarText(r))) || leafMarked
		recHeld := !isScalar(r) || !recRedacted
		if refusal = k.bodyRefusal(risk, outside(!liveOK, valueShape(l, true)), outside(!recOK && recHeld, valueShape(r, true))); refusal != nil {
			guarded = true
			// A difference of the field itself is a type change unless
			// both sides are of one kind, so the live side says.
			refusal.container = !isScalar(l)
		}
	}
	// On unmarked legacy recordings, a recorded value the obfuscator redacted
	// is not compared; under keploy.yml's patterns the live value alone is
	// held to them.
	if !markedMock && isScalar(r) && k.redacted(scalarText(r)) && (!guarded || liveOK) {
		return
	}
	// On marked recordings, enforce keploy.yml patterns (guarded => liveOK)
	// BEFORE accepting any redacted or rotating body value.
	if leafMarked && isScalar(r) && isScalar(l) && (!guarded || liveOK) && (jsonKind(r) != jsonKind(l) || !sameScalar(r, l)) {
		if k.bodyMatcher != nil && k.bodyMatcher.JSONLeafMatches(jsonPath, r, l) {
			k.noteRedacted()
			return
		}
		if k.redactedMarks.HasRotatingBodyPath(dotPath) && k.hooks != nil && k.hooks.IsRotatingValue("body."+dotPath, scalarText(l)) {
			k.noteRotating()
			return
		}
	}
	// keploy.yml's patterns decide a field they guard: no noise learned on
	// it, or on a container holding it, excuses a value they refuse.
	// Nor does any at a field a clock rule names (noiseBarred).
	learned = !guarded && !k.noiseBarred(exact) && (learned || k.learnedAt(exact, name))
	if jsonKind(r) != jsonKind(l) {
		if !guarded && !k.noiseBarred(exact) && l == nil {
			if rs, okR := r.(string); okR {
				if keys, ok := envrewrite.MatchEmptied(k.envCtx, rs); ok {
					track.addEmp(keys)
					return
				}
			}
		}
		f := shaped(name, shape, models.DiffKindTypeChanged, jsonKind(r), jsonKind(l))
		refusal.refuse(&f, shape)
		if f.why == "" {
			if _, declared := k.declared[exact]; declared {
				f.why = shape + " type changed (recorded " + jsonKind(r) + ", live " + jsonKind(l) + ")"
			}
		}
		*out = append(*out, f)
		return
	}
	switch rv := r.(type) {
	case map[string]interface{}:
		lv := l.(map[string]interface{})
		keys := map[string]bool{}
		for key := range rv {
			keys[key] = true
		}
		for key := range lv {
			keys[key] = true
		}
		for _, key := range sortedNames(keys) {
			childRisk := key
			if risk != "" {
				childRisk = risk + "." + key
			}
			childShape := shape + "." + shapeKey(key)
			rc, inRec := rv[key]
			lc, inLive := lv[key]
			switch {
			case inRec && inLive:
				childPath := jsonPath
				if k.bodyMatcher != nil {
					childPath = append(jsonPath, JSONPathStep{Key: key, Index: -1})
				}
				k.jsonDiffsTracked(rc, lc, childPath, exact+"."+key, childRisk, childShape, learned, out, track)
			// A member only the live body has is excused by an entry that
			// does not name id keys (CoversAdded): one that does speaks for
			// the recorded members, and a new id is none of them.
			case inRec && (k.n.body.Covers(childRisk, scalarText(rc), false) || !markedMock && isScalar(rc) && k.redacted(scalarText(rc)) && !k.guards(childRisk)),
				!inRec && k.n.body.CoversAdded(childRisk):
			case !inLive:
				if !k.guards(childRisk) {
					if rs, okR := rc.(string); okR {
						if empKeys, ok := envrewrite.MatchEmptied(k.envCtx, rs); ok {
							track.addEmp(empKeys)
							continue
						}
					}
				}
				*out = append(*out, k.oneSided(childRisk, childShape, models.DiffKindMissingInLive, "live", rc))
			default:
				*out = append(*out, k.oneSided(childRisk, childShape, models.DiffKindMissingInMock, "recorded", lc))
			}
		}
	case []interface{}:
		lv := l.([]interface{})
		if len(rv) != len(lv) {
			f := shaped(name, shape, models.DiffKindValueChanged, strconv.Itoa(len(rv))+" elements", strconv.Itoa(len(lv))+" elements")
			refusal.refuse(&f, shape)
			*out = append(*out, f)
			return
		}
		for i := range rv {
			childPath := jsonPath
			if k.bodyMatcher != nil {
				childPath = append(jsonPath, JSONPathStep{Index: i})
			}
			k.jsonDiffsTracked(rv[i], lv[i], childPath, exact+"["+strconv.Itoa(i)+"]", risk+"[]", shape+"[]", learned, out, track)
		}
	default:
		if learned || sameScalar(r, l) {
			return
		}
		rs, okR := r.(string)
		ls, okL := l.(string)
		if okR && okL && !guarded && !k.noiseBarred(exact) {
			if subKeys, ok := envrewrite.MatchValue(k.envCtx, rs, ls); ok {
				track.addSub(subKeys)
				return
			}
		}
		// A JWT whose claims hold times the learn step learned is held to
		// that check (claimsHeld); keploy.yml's patterns and a clock rule
		// decide a field they name alone.
		claims, held, claimWhy := false, false, ""
		if okR && okL && !guarded {
			claims, held, claimWhy = k.claimsHeld(exact, rs, ls)
		}
		if held {
			return
		}
		if guarded && liveOK && (leafMarked || (!markedMock && k.redacted(scalarText(r)))) {
			return
		}
		f := shaped(name, shape, models.DiffKindValueChanged, scalarText(r), scalarText(l))
		k.refuseField(&f, refusal, exact, shape)
		if claims {
			f.why = shape + " " + claimWhy
		} else if f.why == "" && leafMarked {
			f.why = fmt.Sprintf("redacted field %q differed; if this value varies across runs, declare requestbody: {%s: []} under keploy.yml test.globalNoise.global.requestbody", name, risk)
		}
		if strings.Contains(risk, "[]") {
			// Elements of an array share one name, so the values would not
			// say which element changed: the field alone.
			f.diff.Expected, f.diff.Actual = "", ""
		}
		*out = append(*out, f)
	}
}

// oneSided is the field at risk one side lacks (absent names it), the
// other holding held: with the reason, where keploy.yml's noise guards it
// with patterns, that a pattern excuses no absent value.
func (k strictKnown) oneSided(risk, shape string, kind models.MockFieldDiffKind, absent string, held interface{}) strictField {
	f := shaped("body."+risk, shape, kind, "", "")
	// Reached only when no entry with no patterns names the field.
	missing := mismatch.ShapesOf(valueShape(held, false))
	if absent == "live" {
		k.bodyRefusal(risk, missing, mismatch.ValueShapes{}).refuse(&f, shape)
	} else {
		k.bodyRefusal(risk, mismatch.ValueShapes{}, missing).refuse(&f, shape)
	}
	return f
}

func isScalar(v interface{}) bool {
	switch v.(type) {
	case map[string]interface{}, []interface{}:
		return false
	}
	return true
}

func jsonKind(v interface{}) string {
	switch v.(type) {
	case map[string]interface{}:
		return "object"
	case []interface{}:
		return "array"
	case string:
		return "string"
	case json.Number:
		return "number"
	case bool:
		return "boolean"
	case nil:
		return "null"
	}
	return "unknown"
}

func scalarText(v interface{}) string {
	switch t := v.(type) {
	case string:
		return t
	case json.Number:
		return t.String()
	case bool:
		return strconv.FormatBool(t)
	case nil:
		return "null"
	}
	return ""
}

// sameScalar compares two JSON scalars of one kind; numbers by their value
// (1.50 is 1.5), exactly.
func sameScalar(r, l interface{}) bool {
	rn, rok := r.(json.Number)
	ln, lok := l.(json.Number)
	if rok && lok {
		if rn == ln {
			return true
		}
		x, okX := new(big.Rat).SetString(rn.String())
		y, okY := new(big.Rat).SetString(ln.String())
		return okX && okY && x.Cmp(y) == 0
	}
	return r == l
}

func sortedNames(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedStringKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
