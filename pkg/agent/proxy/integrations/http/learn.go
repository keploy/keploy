package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"mime/multipart"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/variables"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// The learn step for HTTP (design v14 §7.2; package matcher/learn).
//
// An HTTP request's operation key is its method, its destination and the
// number of its path segments. The destination is the Host the client sent
// (lowercased, with its port), as the replay matcher compares it under the
// switch (S1): an HTTP mock does not record its scheme, and a port other
// than the scheme's is in the Host. Container keys are not compared yet:
// their first-use numbering can swap two containers of one image used at
// once, and learning across a swapped key would pair the wrong recording. The learnable leaves are the path
// segments (url.path.<i>), the query values (url.query.<name>, a repeated
// parameter's values in any order), the header values (header.<name>) and
// the body's scalars (body.<path>, or body.<key> of a form). What must be
// equal and is never learned: the media type, which headers are sent, and a
// body that is neither JSON nor a form. Host, Content-Type and Content-Length
// are not leaves: the first is in the key, the second is compared by its
// media type, and the third follows the body.

// credentialHeaders leave the static noise list in the learn step (design
// §7.2 step 8): a token minted earlier in the test becomes a variable, one
// that drifts at F becomes noise, and any other is compared.
var credentialHeaders = map[string]bool{
	"authorization":     true,
	"idempotency-key":   true,
	"x-idempotency-key": true,
	"x-csrf-token":      true,
	"x-xsrf-token":      true,
}

// learnNoise is the noise keploy.yml declares, as the learn step reads it.
type learnNoise struct {
	// declaredRules are what keploy mock replay's scope table declares of
	// each recording (declaredIn): its clock rules are checked as reads of
	// the clock (clocksWith, declaredClocksOf). The zero value declares
	// none.
	declaredRules
	// headers are the header names never compared: keploy.yml's, and the
	// presence-safe static list's (models.FlakyPresenceExcusedHeaderNoise +
	// models.ProvenOnlyFlakyHeaders).
	headers map[string]bool
	// valueOnlyHeaders are the static signature/credential headers whose
	// presence must match between recorded and live calls while their rotated
	// values are ignored (models.ProvenFlakyValueOnlyHeaderNoise).
	valueOnlyHeaders map[string]bool
	// headerPats are keploy.yml's header entries with patterns, by
	// lowercased name: such a header is compared unless its recorded and
	// its live value each match one (headerCovers).
	headerPats map[string][]*regexp.Regexp
	// ownHeaders are the names keploy's own header lists hold while they
	// are on (models.FlakyHeaders but the credentials, and the proven
	// switch's models.ProvenOnlyFlakyHeaders), whatever keploy.yml says of
	// them. keploy.yml naming one declares nothing keploy follows
	// (Declares): with no patterns it stays keploy's own noise (never a
	// leaf, an earlier place: withExcused); with patterns it is a leaf they
	// bound, as the strict matcher reads it, and a value they hold on both
	// sides is excused, never followed. A call whose trace or request id
	// drifts is then exact, as before, and never read against every
	// earlier exchange.
	ownHeaders map[string]bool
	// body is keploy.yml's request-body noise, read by matcher.NoiseLookup:
	// a path names whole fields, as the strict matcher reads it.
	body matcher.NoiseLookup
	// url is keploy.yml's url noise: what a pattern matches in a path or a
	// query value is not compared.
	url []*regexp.Regexp
	// hold is how another parser's call may have each leaf learned
	// (LearnMatch), by its name in the noise dialect; nil: as an HTTP
	// call's. A leaf held LearnNever is a fixed part of the shape too
	// (shape), so a recording that holds another value there is no
	// candidate; one held LearnEchoOnly is learned only as an echo
	// (heldLearned).
	hold func(leaf string) LearnHold
	// Outgoing-only absent request-header excusal state (mirrors strictNoise):
	// absentBucket is parsed from opts.NoiseConfig["requestheader"]; absent,
	// absentVerdict, and absentNames come from the MockMemDb via withSources.
	absentBucket  models.RequestHeaderAbsentNoise
	absent        integrations.AbsentPropagatedMatcher
	absentVerdict integrations.AbsentVerdictMatcher
	absentNames   integrations.AbsentNamesMatcher
	// liveHost and liveQuery hold the current live HTTP call's host and query
	// parameters (populated by withCall) for absent-header host matching and
	// AWS SigV4 presigned query parameter comparison in httpKnown.ExcusedPair.
	liveHost  string
	liveQuery map[string][]string
}

// withSources is n reading what db's scope table declares of each
// recording (declaredIn), plus any absent-header matchers db implements.
func (n learnNoise) withSources(db integrations.MockMemDb) learnNoise {
	n.declaredRules = declaredIn(db)
	return n.withAbsentSources(db)
}

// withAbsentSources wires db's absent-header matchers onto n without touching
// declaredRules (which callers or tests may have pre-populated on n).
func (n learnNoise) withAbsentSources(db integrations.MockMemDb) learnNoise {
	if ap, ok := db.(integrations.AbsentPropagatedMatcher); ok {
		n.absent = ap
	}
	if av, ok := db.(integrations.AbsentVerdictMatcher); ok {
		n.absentVerdict = av
	}
	if an, ok := db.(integrations.AbsentNamesMatcher); ok {
		n.absentNames = an
	}
	return n
}

func (n learnNoise) withCall(ctx context.Context, live httpParts) learnNoise {
	n.liveHost = live.host
	n.liveQuery = live.query
	if n.absentBucket.Empty() {
		if cb := absentHeaderBucketFrom(ctx); !cb.Empty() {
			n.absentBucket = cb
		}
	}
	return n
}

func (n learnNoise) absentVerdictFor(mock *models.Mock) func(key, recVal string) integrations.AbsentHeaderVerdict {
	if n.absentVerdict != nil {
		return n.absentVerdict.AbsentVerdict(mock)
	}
	if n.absent == nil {
		return nil
	}
	fn := n.absent.AbsentOK(mock)
	if fn == nil {
		return nil
	}
	return func(key, recVal string) integrations.AbsentHeaderVerdict {
		if fn(key, recVal) {
			return integrations.AbsentVerdictExcused
		}
		return integrations.AbsentVerdictNotGoverned
	}
}

func (n learnNoise) absentNameOK() func(key string) bool {
	if n.absentNames == nil || !n.absentNames.HasAbsentNames() {
		return nil
	}
	return n.absentNames.AbsentNameOK
}

func (n learnNoise) effectiveAbsentBucket(ctx context.Context) models.RequestHeaderAbsentNoise {
	if !n.absentBucket.Empty() {
		return n.absentBucket
	}
	return absentHeaderBucketFrom(ctx)
}

func (n learnNoise) recordExcusedAbsentHeaders(ctx context.Context, m *models.Mock, input *req) {
	if n.absentNames == nil || m == nil || input == nil {
		return
	}
	bucket := n.effectiveAbsentBucket(ctx)
	if !n.absentNames.HasAbsentNames() && bucket.Empty() {
		return
	}
	if exc := excusedAbsentHeaderNamesForStrict(ctx, m, input.header, liveHost(input), n.headers, n.headerPats, n.absentVerdictFor(m), n.absentNameOK(), bucket); len(exc) > 0 {
		n.absentNames.RecordExcusedAbsentHeaderNames(m, exc)
	}
}

func (h *HTTP) newLearnNoise(opts models.OutgoingOptions, bodyNoise map[string][]string, urlNoise []string) learnNoise {
	n := learnNoise{
		body:         matcher.NewNoiseLookup(bodyNoise),
		url:          compileURLNoise(h.Logger, urlNoise),
		absentBucket: models.ParseRequestHeaderNoise(opts.NoiseConfig),
	}
	n.headers, n.headerPats = splitHeaderNoise(h.Logger, opts.NoiseConfig["header"])
	if n.headers == nil {
		n.headers = map[string]bool{}
	}
	n.ownHeaders = map[string]bool{}
	n.valueOnlyHeaders = map[string]bool{}
	if !opts.DisableAutoHeaderNoise {
		// keploy.yml's own entry on a name the static lists hold wins, as
		// NewRequestNoise keeps it for the strict matcher: a pattern the user
		// gave such a header still holds both its values.
		for k := range models.FlakyPresenceExcusedHeaderNoise() {
			if credentialHeaders[k] {
				continue
			}
			n.ownHeaders[k] = true
			if _, user := n.headerPats[k]; !user {
				n.headers[k] = true
			}
		}
		for _, k := range models.ProvenOnlyFlakyHeaders {
			n.ownHeaders[k] = true
			if _, user := n.headerPats[k]; !user {
				n.headers[k] = true
			}
		}
		for k := range models.ProvenFlakyValueOnlyHeaderNoise() {
			if credentialHeaders[k] {
				continue
			}
			n.ownHeaders[k] = true
			if _, userPat := n.headerPats[k]; !userPat && !n.headers[k] {
				n.valueOnlyHeaders[k] = true
			}
		}
	}
	return n
}

// httpParts are the parts of an HTTP request the learn step reads.
type httpParts struct {
	method    string
	host      string // the Host, lowercased
	path      string
	query     map[string][]string
	header    map[string]string // by lowercased name, a repeated header's values joined as recorded
	mediaType string
	body      []byte
	// dest is where the request went, as the strict matcher reads it (S1).
	dest destination
	// legacyHostlessHTTP11 is true for pre-2025 HTTP/1.1 recordings that
	// omitted the Host header, had a path-only URL, and carried no container
	// key. Only the learn/migration pass pairs them so Host can be backfilled
	// onto disk; strict replay (!Learn) keeps sameDestination fail-closed.
	legacyHostlessHTTP11 bool
}

// isLegacyHostlessHTTP11 reports whether m is a pre-2025 HTTP/1.1 recording
// that carries no destination anywhere (no Host header, path-only URL, no
// container key). HTTP/1.0 calls without Host are excluded.
func isLegacyHostlessHTTP11(m *models.Mock) bool {
	if m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	r := m.Spec.HTTPReq
	if r.ProtoMajor != 1 || r.ProtoMinor != 1 {
		return false
	}
	d := recordedDestination(m)
	return !d.container && d.host == ""
}

// legacyBackfillHost returns the live destination host to backfill onto a
// pre-2025 host-less HTTP/1.1 mock during automatic migration, preferring the
// live Host header and falling back to the live connection's destination host.
func legacyBackfillHost(ctx context.Context, in *req) string {
	if in != nil && in.header != nil {
		if lh := strings.TrimSpace(in.header.Get("Host")); lh != "" {
			return lh
		}
	}
	d := liveDestination(ctx, in)
	if d.host != "" {
		return d.host
	}
	return ""
}

// maybeBackfillLegacyHost populates plan.backfillHost when m is a pre-2025
// host-less HTTP/1.1 recording and the live request carries a real destination
// host, logging the backfill once per matched mock.
func (h *HTTP) maybeBackfillLegacyHost(ctx context.Context, in *req, m *models.Mock, plan *pairing) {
	if !isLegacyHostlessHTTP11(m) {
		return
	}
	if lh := legacyBackfillHost(ctx, in); lh != "" {
		plan.backfillHost = lh
		h.Logger.Info("migrating legacy pre-Host HTTP/1.1 mock: backfilling missing Host header from live destination",
			zap.String("mock", m.Name), zap.String("host", lh))
	}
}

func liveParts(ctx context.Context, in *req) httpParts {
	p := httpParts{method: in.method, path: in.url.Path, query: in.url.Query(), header: make(map[string]string, len(in.header)), body: in.body,
		dest: liveDestination(ctx, in)}
	for k, v := range in.header {
		p.header[strings.ToLower(k)] = strings.Join(v, ",")
	}
	p.host = strings.ToLower(p.header["host"])
	p.mediaType = mediaTypeOf(p.header["content-type"])
	return p
}

// parseRecordedParts parses a recorded request into its parts, the
// recording's side of the learn step's comparison. Read through
// recordedParts, which parses each recording once and keeps the parts but
// the body as long as the recording: the body is the recorded body's own
// bytes, not a copy (a copy kept beside each recording doubled what a set's
// request bodies hold), so it is read only, as the parts are.
func parseRecordedParts(m *models.Mock) httpParts {
	r := m.Spec.HTTPReq
	p := httpParts{method: string(r.Method), path: r.URL, header: make(map[string]string, len(r.Header)), body: recordedBody(r),
		dest: recordedDestination(m)}
	u, err := parseRecordedURL(r.URL)
	if err == nil {
		p.path = u.Path
	}
	// The recorded URL's own query first: URLParams joins a repeated
	// parameter's values with ", ", which cannot be told apart from one value
	// holding ", ".
	switch {
	case err == nil && u.RawQuery != "":
		p.query = u.Query()
	case len(r.URLParams) > 0:
		p.query = make(map[string][]string, len(r.URLParams))
		for k, v := range r.URLParams {
			p.query[k] = strings.Split(v, ", ")
		}
	}
	for k, v := range r.Header {
		p.header[strings.ToLower(k)] = v
	}
	p.host = strings.ToLower(p.header["host"])
	p.mediaType = mediaTypeOf(p.header["content-type"])
	p.legacyHostlessHTTP11 = r.ProtoMajor == 1 && r.ProtoMinor == 1 && !p.dest.container && p.dest.host == ""
	return p
}

// mediaTypeOf is a Content-Type's media types, lowercased and sorted, without
// their parameters (a multipart boundary or a charset).
func mediaTypeOf(ct string) string {
	mts := parseMediaTypes(ct)
	for i := range mts {
		mts[i] = strings.ToLower(mts[i])
	}
	sort.Strings(mts)
	return strings.Join(mts, ",")
}

// sameDest is the destination in the operation key of the live request, and
// of every recorded request to the same destination.
const sameDest = "="

// destOf is the destination in a recorded request's operation key, for the
// live request live: the same one as the strict matcher's (sameDestination,
// S1), else the recording's own (its container's key, or its authority).
// Host-bearing mocks stay strictly bound to their recorded host, while legacy
// pre-2025 host-less HTTP/1.1 mocks resolve cleanly via sameDestination.
func destOf(live, rec httpParts) string {
	if sameDestination(live.dest, rec.dest) {
		return sameDest
	}
	if rec.dest.container {
		return "container " + rec.dest.key
	}
	return rec.dest.host
}

// destOfLearn is destOf for the learn/migration pass only: pre-2025 HTTP/1.1
// recordings that omitted Host on path-only URLs may pair with a live HTTP/1.1
// call carrying a real destination host (including keyed/container calls) so
// maybeBackfillLegacyHost backfills Host onto the mock. Strict replay never
// calls destOfLearn.
func destOfLearn(live, rec httpParts) string {
	if sameDestination(live.dest, rec.dest) {
		return sameDest
	}
	if rec.legacyHostlessHTTP11 && live.dest.host != "" {
		return sameDest
	}
	if rec.dest.container {
		return "container " + rec.dest.key
	}
	return rec.dest.host
}

// segments is a path's segments, with what url noise matches masked.
func (n learnNoise) segments(path string) []string {
	return strings.Split(n.maskedPath(path), "/")
}

// maskedPath is a path as segments splits it: what url noise matches masked,
// without its leading slash.
func (n learnNoise) maskedPath(path string) string {
	return strings.TrimPrefix(maskURLNoise(path, n.url), "/")
}

// segmentCount is len(strings.Split(masked, "/")), without the split.
func segmentCount(masked string) int {
	return strings.Count(masked, "/") + 1
}

func operationKey(method, dest string, segments int) string {
	return method + " " + dest + " /" + strconv.Itoa(segments)
}

// shape is p as the learn step compares it, its destination named d.
func (n learnNoise) shape(p httpParts, d string) learn.Shape {
	segs := n.segments(p.path)
	s := learn.Shape{Key: operationKey(p.method, d, len(segs)), Fixed: map[string]string{"media type": p.mediaType}, Leaves: map[string]learn.Leaf{}}
	add := func(name, value string, unnamed bool) {
		s.Leaves[name] = learn.Leaf{Path: name, Noise: name, Type: learn.String, Value: value, Unnamed: unnamed}
	}
	for i, seg := range segs {
		add("url.path."+strconv.Itoa(i), seg, false)
	}
	for k, vs := range p.query {
		if strings.HasPrefix(strings.ToLower(k), "keploy") {
			continue
		}
		masked := make([]string, len(vs))
		for i, v := range vs {
			masked[i] = maskURLNoise(v, n.url)
		}
		if len(masked) > 1 {
			// A repeated parameter's values come in any order, so no one of
			// them has a place a learned entry could name: compared whole.
			sort.Strings(masked)
			s.Fixed["url.query."+k] = strings.Join(masked, "\x00")
			continue
		}
		add("url.query."+k, masked[0], strings.ContainsAny(k, ".[]"))
	}
	for k, v := range p.header {
		switch {
		case k == "host" || k == "content-length" || k == "content-type" || strings.HasPrefix(k, "keploy"):
			continue
		case n.headers[k] && n.ownHeaders[k]:
			// keploy's own noise: never read. keploy.yml's is a leaf its
			// noise excuses (httpKnown), which the learn step still reads
			// for a variable's use (learn.Declarer).
			continue
		case n.valueOnlyHeaders[k] && n.ownHeaders[k]:
			// Presence must still match on both sides, while rotated values
			// are ignored and never learned.
			s.Fixed["header_present."+k] = ""
			continue
		}
		add("header."+k, v, false)
	}
	switch {
	case len(p.body) == 0:
		s.Fixed["body"] = ""
	case p.mediaType == "application/x-www-form-urlencoded" && !variables.IsJSONDoc(string(p.body)):
		form, err := url.ParseQuery(string(p.body))
		if err != nil {
			s.Fixed["body"] = "text " + string(p.body)
			break
		}
		s.Fixed["body"] = "form"
		for k, vs := range form {
			add("body."+k, formValue(vs), strings.ContainsAny(k, ".[]"))
		}
	case p.mediaType == "multipart/form-data":
		if !multipartLeaves(p, s.Leaves, s.Fixed) {
			s.Fixed["body"] = "text " + string(p.body)
			break
		}
		s.Fixed["body"] = "multipart"
	default:
		v, ok := learn.DecodeJSON(p.body)
		if !ok {
			s.Fixed["body"] = "text " + string(p.body)
			break
		}
		s.Fixed["body"] = "json"
		s.Body = v
		learn.JSONLeaves("body", v, s.Leaves)
	}
	if n.hold != nil {
		for path, l := range s.Leaves {
			// A leaf the caller holds as the call's identity is a fixed part
			// as well, under its own path: a recording that holds another
			// value there is no candidate, so nothing is learned there, and
			// a miss names it ("body.QueueUrl differs"). It stays a leaf, so
			// a view of the exchange still shows it. keploy.yml's noise
			// still excuses it.
			if n.hold(l.Noise) == LearnNever && !n.declared(l) {
				s.Fixed[path] = l.Value
			}
		}
	}
	return s
}

// declared reports whether keploy.yml's noise may excuse the leaf l as one
// side holds it: an entry with no patterns, or one with a pattern l's value
// matches. httpKnown.ExcusedPair holds such a pattern to both sides' values.
func (n learnNoise) declared(l learn.Leaf) bool {
	switch {
	case strings.HasPrefix(l.Noise, "body."):
		return n.body.Covers(strings.TrimPrefix(l.Noise, "body."), noiseText(l), scalarLeaf(l))
	case strings.HasPrefix(l.Noise, "header."):
		name := strings.TrimPrefix(l.Noise, "header.")
		return n.headers[name] || matchesAny(n.headerPats[name], l.Value)
	}
	return false
}

// userPatterns are the patterns of keploy.yml's entry with patterns that
// names the leaf noise (its name in the noise dialect), and whether one does:
// a body path's entry as the strict comparison reads it, a header's by its
// lowercased name. Such a leaf may vary only within them: the learn step
// never learns it (patternWhy), and no learned noise excuses it.
func (n learnNoise) userPatterns(noise string) ([]string, bool) {
	switch {
	case strings.HasPrefix(noise, "body."):
		pats, ok := n.body.Patterns(strings.TrimPrefix(noise, "body."))
		return pats, ok && len(pats) > 0
	case strings.HasPrefix(noise, "header."):
		pats, ok := n.headerPats[strings.TrimPrefix(noise, "header.")]
		return patternStrings(pats), ok
	}
	return nil, false
}

// patternWhy is why the learn step learns nothing of a call paired with a
// recording it drifted from (drift, as learn.Pair names the leaves) at a leaf
// keploy.yml's entry with patterns names: a value there outside them is a
// change the user declared, never noise to learn. It names the field, the
// patterns and the side outside them (the live one first), giving that
// value's kind and length only. "" where no drifted leaf is such a leaf.
func (n learnNoise) patternWhy(drift []string, live, rec learn.Shape) string {
	for _, p := range drift {
		r, l := rec.Leaves[p], live.Leaves[p]
		pats, ok := n.userPatterns(r.Noise)
		if !ok {
			continue
		}
		side, v := "live", l
		if n.declared(l) {
			side, v = "recorded", r
		}
		return matcher.PatternWhy(models.FieldShape(r.Path), pats, side, leafShape(v)) + ", and keploy learns nothing from this call"
	}
	return ""
}

// leafShape names a leaf's value by its kind and length, as valueShape
// names a JSON value: never its text. A string, a header's value and a
// form's are text.
func leafShape(l learn.Leaf) string {
	switch l.Type {
	case learn.Number:
		return valueShape(json.Number(l.Value), true)
	case learn.Bool:
		return valueShape(true, true)
	case learn.Null:
		return valueShape(nil, true)
	case learn.EmptyObj:
		return valueShape(map[string]interface{}{}, true)
	case learn.EmptyArray:
		return valueShape([]interface{}{}, true)
	}
	return valueShape(l.Value, true)
}

// heldLearned is why the learn step refuses what it learned of another
// parser's call, by the leaves the caller holds (learnNoise.hold): a leaf
// held LearnEchoOnly learned as anything but a value the answer carries
// back. "" where it refuses nothing.
func (n learnNoise) heldLearned(learned []learn.Learned) string {
	if n.hold == nil {
		return ""
	}
	for _, l := range learned {
		if l.Kind != learn.KindEcho && n.hold(l.Recorded.Noise) == LearnEchoOnly {
			return l.Recorded.Path + " changed, and keploy learns it only as a value the answer carries back, which the answer does not"
		}
	}
	return ""
}

// unwrittenWhy is why the learn step refuses the recording m for another
// parser's call whose parser cannot write an answer from it (req.written).
func unwrittenWhy(m *models.Mock) string {
	return "the call's parser cannot write an answer from " + m.Name + "'s recorded answer for this request"
}

// formValue is a form key's values as the learn step reads them, one leaf:
// sorted, then joined by ", ", so that a repeated key's values in any order
// are one value. A key of one value is that value.
func formValue(vs []string) string {
	vs = append([]string(nil), vs...)
	sort.Strings(vs)
	return strings.Join(vs, ", ")
}

// multipartLeaves reads a multipart/form-data body by its own boundary: each
// field part is a leaf (body.<name>), each file part a fixed part (its file
// name and bytes), so a boundary minted per request is no difference. It
// reports false for a body it cannot read.
func multipartLeaves(p httpParts, leaves map[string]learn.Leaf, fixed map[string]string) bool {
	_, params, err := mime.ParseMediaType(p.header["content-type"])
	if err != nil || params["boundary"] == "" {
		return false
	}
	mr := multipart.NewReader(bytes.NewReader(p.body), params["boundary"])
	seen := map[string]bool{}
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			return true
		}
		if err != nil {
			return false
		}
		data, err := io.ReadAll(part)
		if err != nil {
			return false
		}
		name := part.FormName()
		if seen[name] {
			// A repeated part name has no place of its own.
			return false
		}
		seen[name] = true
		if part.FileName() != "" {
			fixed["body."+name] = "file " + part.FileName() + "\x00" + string(data)
			continue
		}
		path := "body." + name
		leaves[path] = learn.Leaf{Path: path, Noise: path, Type: learn.String, Value: string(data), Unnamed: strings.ContainsAny(name, ".[]")}
	}
}

// known is what a comparison with the recorded mock m excuses: keploy.yml's
// noise, the noise learned onto m, and m's obfuscated values (Mock.Noise).
func (n learnNoise) known(m *models.Mock) learn.Known {
	return httpKnown{n: n, mock: m, learned: m.Spec.ReqBodyNoise, values: util.NewNoiseChecker(m.Noise), mockNoise: m.Noise, clocks: clocksWith(m, n.declaredRules), declared: declaredClockFields(m, n.declaredRules)}
}

// declaredClocksOf is learned, the drifted leaves of a call paired with m,
// each one a clock rule keploy.yml declares at its body field (the sources
// the scope table gives m, read at each leaf's path as a replay reads them:
// learn.DeclaredBodySources) decided by that rule
// (learn.DeclaredClockLearned): in w, the call's window, and under the time
// default where timeForm is set. learned as it is where no rule declares a
// body field of m, and, with the time default off, at a leaf whose recorded
// value answered holds (the call's recorded answer: learn.Echoes), whose
// recorded moment a replay would serve, as Mongo's learning refuses it.
func declaredClocksOf(learned []learn.Learned, sources func(mock string) []models.DeclaredSource, m *models.Mock, w *learn.Window, timeForm bool, drifts *learn.DriftCache, answered []learn.Leaf) []learn.Learned {
	if sources == nil {
		return learned
	}
	src := learn.DeclaredBodySources(sources(m.Name))
	if src == nil {
		return learned
	}
	for i, l := range learned {
		s, ok := src(l.Recorded.Path)
		if !ok {
			continue
		}
		if timeForm || len(learn.Echoes(drifts, l.Recorded, answered)) == 0 {
			learned[i] = learn.DeclaredClockLearned(l, s, w, timeForm)
		} else {
			learned[i] = learn.DeclaredClockStrictEchoRefusal(l, s, w)
		}
	}
	return learned
}

// boundTimesOf is learned, the drifted leaves of a call paired with m, each
// variable bound whole whose field is a time given its time default's check
// by form (learn.BoundTimeLearned: declared where a clock rule keploy.yml
// declares names its body field, as declaredClocksOf reads the rules), in w,
// the call's window, under the time default where timeForm is set. learnPlan
// takes that check where round F's call does not carry the bound place's
// value.
func boundTimesOf(learned []learn.Learned, sources func(mock string) []models.DeclaredSource, m *models.Mock, w *learn.Window, timeForm bool) []learn.Learned {
	var src func(path string) (learn.Source, bool)
	if sources != nil {
		src = learn.DeclaredBodySources(sources(m.Name))
	}
	for i, l := range learned {
		declared := false
		if src != nil {
			s, ok := src(l.Recorded.Path)
			declared = ok && s.Kind == learn.SourceClock
		}
		learned[i] = learn.BoundTimeLearned(l, declared, w, timeForm)
	}
	return learned
}

// claimTimesOf is learned, the drifted leaves of a call, with each JWT at a
// header or a body field whose claims that changed are all times learned as
// those times, each checked by its form alone at its claim
// (learn.ClaimTimesLearned: under the time default where timeForm is set,
// in w, the call's window); a replay checks the rest of the token as
// recorded (strictKnown.claimsHeld). Every other leaf as it is.
func claimTimesOf(learned []learn.Learned, w *learn.Window, timeForm bool) []learn.Learned {
	if !timeForm {
		return learned
	}
	out := make([]learn.Learned, 0, len(learned))
	for _, l := range learned {
		if claims, ok := learn.ClaimTimesLearned(l, w, timeForm); ok {
			out = append(out, claims...)
			continue
		}
		out = append(out, l)
	}
	return out
}

// knownAsRecorded is known without the noise learned onto m: the recording
// as the learn step first compared it, for a spent mock (learn.Candidate).
func (n learnNoise) knownAsRecorded(m *models.Mock) learn.Known {
	return httpKnown{n: n, mock: m, values: util.NewNoiseChecker(m.Noise), mockNoise: m.Noise}
}

type httpKnown struct {
	n         learnNoise
	mock      *models.Mock
	learned   map[string][]string
	values    *util.NoiseChecker
	mockNoise []string
	// clocks are the places an earlier learning learned as reads of the
	// application's clock (clocksOf): no learned noise excuses them, so the
	// learn step reads each again, in this call's window.
	clocks map[string]models.ClockOffset
	// declared are the body fields a clock rule names in the mock
	// (declaredClockFields): no learned noise excuses one, so the learn
	// step reads it again and the rule decides it (declaredClocksOf).
	declared map[string]models.ClockOffset
}

// Excused implements learn.Known: ExcusedPair of one value.
func (k httpKnown) Excused(l learn.Leaf) (bool, bool) {
	return k.ExcusedPair(l, l, true, true)
}

// ExcusedPair implements learn.PairKnown. Learned noise keeps its type;
// keploy.yml's noise and obfuscated values excuse type and presence. A leaf
// keploy.yml's entry with patterns names is decided by those patterns, never
// by learned noise.
// What the learn step learned names a leaf by its exact path, an array
// position included; noise learned before it (by the request-body learner
// it replaces) names it in the request matcher's dialect. A place learned as
// a read of the application's clock (clocks) is no learned noise's to excuse.
// keploy.yml's entry with patterns excuses a leaf only when the recorded and
// the live value each match one: a live value outside them is a change, and
// so is a leaf one side lacks. An obfuscated value is the recorded one.
func (k httpKnown) ExcusedPair(rec, live learn.Leaf, inRec, inLive bool) (bool, bool) {
	ref := rec
	if !inRec {
		ref = live
	}
	// keploy.yml's entry with patterns is the user's word on the leaf: no
	// noise learned there excuses a value its patterns refuse.
	_, guarded := k.n.userPatterns(ref.Noise)
	// AWS SigV4 Authorization is read by its parts before learned noise
	// (founder decision 25, matching strict_compare.go): a call re-signed
	// with the same region, service, terminator and signed headers is exact
	// (no drift to learn as noise, and never a tie or false elsewhere match
	// against another test's SigV4 call), while a call whose credential scope,
	// signed headers or scheme changed is never excused by learned noise.
	if inRec && inLive && !guarded && ref.Noise == "header.authorization" && !k.n.headers["authorization"] && (k.values == nil || !k.values.IsNoisy(rec.Value)) {
		if _, recSigV4 := parseSigV4Authorization(rec.Value); recSigV4 {
			diffs, ok := sigV4AuthorizationDiffs(rec.Value, live.Value)
			return ok && len(diffs) == 0, false
		}
	}
	// AWS SigV4 presigned URL query parameters (founder decision 25, matching
	// strict_compare.go and sigV4PartsHold): a presigned URL re-signed with
	// the same credential scope (region, service, terminator) is exact on its
	// grammar-owned query parameters (X-Amz-Credential, X-Amz-Date,
	// X-Amz-Signature, X-Amz-Security-Token) so none of them drifts into
	// learned noise or a cross-call variable (e.g. X-Amz-Date colliding with
	// an earlier PutObject header.X-Amz-Date in the same second), while a
	// changed scope is never excused by learned noise.
	if !guarded && strings.HasPrefix(ref.Noise, "url.query.") && (!inRec || k.values == nil || !k.values.IsNoisy(rec.Value)) {
		if k.mock != nil && k.mock.Spec.HTTPReq != nil && (strings.Contains(k.mock.Spec.HTTPReq.URL, "X-Amz-Signature") || k.mock.Spec.HTTPReq.URLParams["X-Amz-Signature"] != "") {
			qname := strings.TrimPrefix(ref.Noise, "url.query.")
			rq := recordedParts(k.mock).query
			if _, recPresigned := parsePresignedSigV4(url.Values(rq)); recPresigned {
				if byGrammar, diffs := presignedDiffs(url.Values(rq), url.Values(k.n.liveQuery)); byGrammar[qname] {
					return len(diffs) == 0, false
				}
			}
		}
	}
	_, clock := k.clocks[ref.Path]
	_, declared := k.declared[ref.Path]
	if !guarded && !clock && !declared && (learnedCovers(k.learned, ref.Path) || ref.Noise != ref.Path && hasKey(k.learned, ref.Noise)) {
		return true, true
	}
	both := inRec && inLive
	switch {
	case strings.HasPrefix(ref.Noise, "body."):
		path := strings.TrimPrefix(ref.Noise, "body.")
		// A leaf only the live request has is excused by an entry that does
		// not name id keys (CoversAdded).
		if inRec && !inLive && k.n.body.Covers(path, "", false) ||
			!inRec && k.n.body.CoversAdded(path) ||
			both && k.n.body.Covers(path, noiseText(rec), scalarLeaf(rec)) && k.n.body.Covers(path, noiseText(live), scalarLeaf(live)) {
			return true, false
		}
	case strings.HasPrefix(ref.Noise, "header."):
		name := strings.TrimPrefix(ref.Noise, "header.")
		if k.n.headerCovers(name, rec.Value, live.Value, both) {
			return true, false
		}
		// Outgoing-only absent request-header excusal: applies ONLY when
		// recorded holds the header and live omits it (inRec && !inLive),
		// honoring AbsentVerdict (Rule 1 / never-excuse), per-test
		// AbsentNamesFor, and the global/host requestheader bucket (matching
		// strict_compare.go:1577-1600). Present headers are still compared
		// strictly.
		if inRec && !inLive && !guarded {
			verdict := integrations.AbsentVerdictNotGoverned
			if fn := k.n.absentVerdictFor(k.mock); fn != nil {
				verdict = fn(name, rec.Value)
			}
			if verdict == integrations.AbsentVerdictExcused {
				return true, false
			}
			if verdict != integrations.AbsentVerdictRefused {
				if (k.n.absentNames != nil && k.n.absentNames.AbsentNameOK(name)) || k.n.absentBucket.Excuses(name, k.n.liveHost) {
					return true, false
				}
			}
		}
	}
	if scalarLeaf(ref) {
		if strings.HasPrefix(ref.Path, "url.") {
			// URL leaves (url.path.N, url.query.K) honor only exact quoted-literal
			// redactions from Mock.Noise verified through SetURLRedaction, and
			// require a non-empty live value.
			if inRec && inLive {
				var site URLRedactionSite
				if strings.HasPrefix(ref.Path, "url.path.") {
					site = URLRedactionSite{Kind: URLRedactionPathSegment}
				} else if qName, ok := strings.CutPrefix(ref.Path, "url.query."); ok {
					site = URLRedactionSite{Kind: URLRedactionQueryParam, Name: qName}
				}
				if site.Kind != 0 && rec.Value != live.Value && hasURLRedaction() && redactedURLValueMatches(k.mockNoise, site, rec.Value, live.Value) {
					return !guarded || k.n.declared(live), false
				}
			}
			return false, false
		}
		if k.values != nil && k.values.IsNoisy(ref.Value) {
			// A value the obfuscator redacted is not compared; where
			// keploy.yml's patterns guard the leaf, the live value alone is
			// held to them.
			return !guarded || both && k.n.declared(live), false
		}
	}
	return false, false
}

// scalarLeaf reports whether l holds a scalar, which a pattern may match.
func scalarLeaf(l learn.Leaf) bool {
	return l.Type != 0 && l.Type != learn.EmptyObj && l.Type != learn.EmptyArray
}

// noiseText is a leaf's value as keploy.yml's patterns read it: a JSON null
// as "null", as the strict comparison reads it (scalarText).
func noiseText(l learn.Leaf) string {
	if l.Type == learn.Null {
		return "null"
	}
	return l.Value
}

// headerCovers reports whether keploy.yml's header noise excuses the header
// name: an entry with no patterns whatever its values, one with patterns
// only when both sides hold it (both) and its recorded and live values each
// match one.
func (n learnNoise) headerCovers(name, rec, live string, both bool) bool {
	if n.headers[name] {
		return true
	}
	pats := n.headerPats[name]
	return both && matchesAny(pats, rec) && matchesAny(pats, live)
}

// Declares implements learn.Declarer: keploy.yml's request-body and header
// noise, as declared reads it. An entry with patterns declares a value one
// of them matches; the learn step asks of the recorded value and the live
// one alike, so a pattern constrains both. A header on keploy's own lists
// (ownHeaders) is no noise keploy.yml declares, its entry with patterns or
// without, and neither is a value the recording's own noise excuses (an
// obfuscated one, values): keploy.yml's entry still stops the comparison
// there, but keploy never follows such a value as a variable's use or an
// echo, so the answer is served as recorded and never carries the live
// value, a secret's included.
func (k httpKnown) Declares(l learn.Leaf) bool {
	if name, ok := strings.CutPrefix(l.Noise, "header."); ok && k.n.ownHeaders[name] {
		return false
	}
	return !k.values.IsNoisy(l.Value) && k.n.declared(l)
}

func hasKey(m map[string][]string, k string) bool {
	_, ok := m[k]
	return ok
}

// learnedCovers reports whether learned noise names the leaf at path: the
// leaf itself, or a container holding it. Unlike keploy.yml's noise, a
// learned entry names exactly the field that drifted, never a field whose
// name it happens to contain, nor another element of its array.
func learnedCovers(learned map[string][]string, path string) bool {
	if _, ok := learned[path]; ok {
		return true
	}
	for p := range learned {
		if strings.HasPrefix(path, p+".") || strings.HasPrefix(path, p+"[") {
			return true
		}
	}
	return false
}

// respLeaves are the leaves of a mock's recorded answer an echo can
// echo into: its header values (but Content-Length) and its body's scalars,
// or its whole body when that is not JSON.
func respLeaves(r *models.HTTPResp) []learn.Leaf {
	if r == nil {
		return nil
	}
	var out []learn.Leaf
	names := make([]string, 0, len(r.Header))
	for k, v := range r.Header {
		lk := strings.ToLower(k)
		names = append(names, lk)
		if lk == "content-length" {
			continue
		}
		out = append(out, learn.Leaf{Path: "header." + lk, Noise: "header." + lk, Type: learn.String, Value: v})
	}
	// Its header names: an id an answer names a header by
	// ("x-amz-meta-<id>") is a place too.
	if len(names) > 0 {
		sort.Strings(names)
		out = append(out, learn.Leaf{Path: "header{names}", Type: learn.Keys, Value: strings.Join(names, "\n"), Unnamed: true})
	}
	if v, ok := learn.DecodeJSON([]byte(r.Body)); ok {
		body := map[string]learn.Leaf{}
		learn.JSONLeaves("body", v, body)
		for _, l := range body {
			out = append(out, l)
		}
		// Its object keys: an id an answer is keyed by is a place too.
		if k, ok := learn.KeysLeaf("body", v); ok {
			out = append(out, k)
		}
	} else if r.Body != "" {
		out = append(out, learn.Leaf{Path: "body", Noise: "body", Type: learn.String, Value: r.Body})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// classifiedAnswer is m's recorded answer as the classifier reads it for
// the drift of m's own call (learn.ClassifyIn's resp): its leaves
// (respLeaves), without its Date header where that is the answer's own clock
// stamp (learn.AnswerStamp: within the span the exchange was recorded in).
// The server read its clock as it answered the call, so no word of the
// call's request came back there: a word of a drifted value that the Date
// holds by coincidence is no echo.
func classifiedAnswer(m *models.Mock) []learn.Leaf {
	leaves := respLeaves(m.Spec.HTTPResp)
	out := leaves[:0:0]
	for _, l := range leaves {
		if l.Path == "header.date" && learn.AnswerStamp(l.Value, m.Spec.ReqTimestampMock, m.Spec.ResTimestampMock) {
			continue
		}
		out = append(out, l)
	}
	return out
}

// learnMiss is a request the learn step left unanswered.
type learnMiss struct {
	res     learn.Result
	closest *models.Mock
	pool    []*models.Mock
	// moved: the replay moved the round under the call before the learn
	// step could decide it (learnRound.movedFrom), and res.Why says where
	// the call's first pass read it and what the replay did since. It has
	// no reason: nothing of the request was compared.
	moved bool
	// steps, where set, is the miss's next step, in place of the mismatch
	// report's default, which speaks of a request that changed since it was
	// recorded.
	steps string
	// answered, where set, is a stateful walk's miss (answeredSequence):
	// the report says so.
	answered *answeredSequence
}

// learnRound is the round a call's first pass of the learn step read: the
// learn tracker's test (learn.Placed.Test, the number every Begin,
// BeginAwaiting and NewSet moves on) and whether a test was open
// (learn.Placed.Open), and, from a store that reads its round in one
// snapshot (snap: integrations.RoundReader), the store's view read with it:
// the staging (epoch), the view in force (the generation it was installed
// at, viewGen, and its test, view: "" for a pool view), and whether the
// store and the tracker agreed on where the round was (agrees: in the
// view's test, or between tests). read is false before the first pass.
//
// Every later pass is held to it (movedFrom): the call was made in that
// round, and is decided in it or in none, as the Mongo and Postgres learn
// steps' calls are. A pass read again once the replay moved the round under
// the call (the store installed another view, staged again, or the tracker
// moved to another test) would pair the call with another round's
// recordings, and learn what differs onto them as noise: a call of a test
// answered from the pool, or from the next test's own, as the scheduler fell.
type learnRound struct {
	read, open bool
	test       uint64
	snap       bool
	agrees     bool
	epoch      uint64
	viewGen    uint64
	view       string
	// noOne says why the round read is no one test's, "" where it is one's
	// (integrations.RoundSnapshot.NoOneRound): the store ended the test
	// the tracker still has open. A call is never decided in one, on any
	// pass (learnMatchIn).
	noOne string
	// ahead: the tracker had begun a test whose view the store had not
	// installed (integrations.RoundSnapshot.TrackerAhead). On the store's
	// pool view (pools) the call is the pool's, decided at once in the
	// round between tests. On the view of the test before (waits) it
	// decides nothing until the store opens the tracker's test (then in
	// that test's round: movedFrom's catch-up) or the test's window closes
	// (the moved miss), and waits for either (learnMatchIn).
	ahead bool
	// alone says why the round read is no one round to learn in, "" where
	// it is one (integrations.RoundSnapshot.ViewAlone): the store shows a
	// test's view and the tracker has no test open. The call is answered
	// only by a recording it matches exactly, and learns nothing, on any
	// pass (learnMatchIn).
	alone string
}

// pools reports whether c read the pool's call: the tracker ahead of the
// store's pool view (integrations.RoundSnapshot.PoolsCall), keploy test's
// begin of a test before its view's install, which waits for the call.
func (c learnRound) pools() bool { return c.ahead && c.view == "" }

// waits reports whether c read a call that waits for the store: the tracker
// ahead of a store still showing the view of the test before.
func (c learnRound) waits() bool { return c.ahead && c.view != "" }

// movedFrom says, of a later pass (now), what the replay moved since the
// call's first pass (c): "" when the call is still in the round it was made
// in. The store moves the round by staging again or by installing another
// view (a test's end installs the pool's, a test's begin its own, a pool
// view the next); the tracker by another test (Begin, BeginAwaiting, NewSet)
// or by ending the one the first pass found open (End moves no test
// number). A call that waited for its test case's request
// (learn.Tracker.AwaitRequest) whose test's window closed without it is
// such a call: keploy never read that request, so every changed value of the
// call may have come from it (learn.Tracker.OnUnreadClose).
//
// Two moves are not the round's: where the first pass found the store and
// the tracker apart (a test's begin that reached one of them first), the one
// that lagged catching up with the other, which did not move, so that the
// two agree on the one test the first pass read. The call was made after the
// side that led moved, in that test. A first pass that found the store's
// end of the tracker's open test read a round of no one test
// (learnRound.noOne): the call is decided in none, on that pass, so no
// catch-up follows it, and its verdict never rests on whether a boundary
// lands under a take. A first pass that found the tracker ahead of the
// store's pool view (it began a test whose view the store had not installed:
// learnRound.pools) read the pool's call, decided in the round between
// tests: any move of that round is a move, the store opening the tracker's
// test among them (keploy test's flow installs it only once the call is
// answered). One that found the tracker ahead of the view of the test before
// (learnRound.waits) waits for the store, and every pass still so on the
// tracker's same test is no move. The two catch-ups:
//   - the tracker catching up with the store's same test view, on a retake
//     (a pass read again because a take of the pass before was refused): it
//     began the test whose view the store shows, where it had no test open
//     at the first pass. The recordings the view offers, and whose own each
//     is, are the ones the call was made among
//     (TestALearnStepReadsAgainATakeALearnBoundaryRefused), and it is
//     answered only by one it matches exactly, learning nothing, as on the
//     first pass (learnRound.alone): only an exact take's refusal makes
//     the retake there. A first pass
//     with a test of the tracker's open is checked all the same: one of the
//     store's pool view is a move (it lands between tests, not in the test
//     the call was read in), as is any other (TestMovedFromCatchesUpOnlyWithTheFirstPassesTest).
//     A pass after a wait is no retake: a window that closed unread is a
//     round that moved, whatever the store shows
//     (TestMovedFromAPassAfterAWaitIsNoCatchUp). That the first pass found
//     the two apart is implied: on one view, a store that binds each test's
//     view to the tracker's test it opened under agrees with one test of
//     the tracker only;
//   - the store installing the view of the test the tracker has open, its
//     number and openness unchanged since the first pass, which found the
//     tracker ahead of the view of the test before (learnRound.waits), and
//     that waited for it. The call was made in that test, as the tracker
//     began it, while the store still served the view before
//     (TestALearnStepReadsTheRoundOnceMoreAfterAnInstall). The tracker's
//     number is its set's too (a new set moves it), so the test is of the
//     same set; a view of any other test is a move
//     (TestMovedFromCatchesUpOnlyWithTheFirstPassesTest), as is a test view
//     the tracker does not have open: a store that opened a test before the
//     tracker began it, then the next over it, moved on
//     (TestALearnStepDecidesNothingOfACallOnceTheStoreMovedItsViewAlone).
//     A store that installed its pool view while the tracker had no test
//     open moved on:
//     the tracker may never have begun the test the store showed
//     (TestALearnStepDecidesNothingOfACallOnceTheStoreEndedATestTheTrackerNeverBegan).
//     Read from a store that binds views, the two never agreed on the view
//     before (a test's view installed under the test the tracker has open is
//     bound to none); the first pass's disagreement is checked all the same,
//     for a store that does not bind them.
//
// An accepted catch-up is the call's round from then on (the caller holds
// the later passes to now). Any other move, of either side, is the replay
// moving the round under the call: a call of an agreed round (a test both
// had open, between tests on both) is decided in it or in none.
func (c learnRound) movedFrom(now learnRound, retake bool) (moved string, caughtUp bool) {
	if !c.read {
		return "", false
	}
	if now.snap != c.snap || c.snap && now.epoch != c.epoch {
		return movedRestaged, false
	}
	sameView := now.viewGen == c.viewGen && now.view == c.view
	sameTest := now.test == c.test && now.open == c.open
	switch {
	case sameView && sameTest:
		return "", false
	case c.waits() && now.ahead && sameTest:
		// The store is still behind the tracker's test, the call's own:
		// whatever view it installed meanwhile (its pool view after the
		// test before, another), the call still waits for that test's
		// (learnMatchIn), held to the first pass.
		return "", false
	case retake && sameView && now.agrees && now.view != "" && !c.open:
		// learnMatchIn waits only for an open test's request, so a
		// first pass with no test open is never followed by a pass
		// after a wait, and !c.open implies the retake there. It is
		// checked all the same: movedFrom's rule does not rest on its
		// caller (TestMovedFromAPassAfterAWaitIsNoCatchUp).
		return "", true
	case c.waits() && now.agrees && sameTest && now.view != "":
		return "", true
	case c.pools() && now.view != "":
		// The pool's call (integrations.RoundSnapshot.PoolsCall): the
		// store opening the tracker's test is no catch-up of it, but the
		// round between tests moving on.
		return "began a test", false
	case c.pools() && !sameView:
		return "served another view of its recordings between tests", false
	case c.pools():
		return "moved on to another test or test set", false
	case c.open || c.view != "" && !sameView:
		return "ended that test", false
	case now.open || now.view != "":
		return "began a test", false
	case !sameView:
		return "served another view of its recordings between tests", false
	}
	return "moved on to another test or test set", false
}

// movedRestaged is what movedFrom says of a pass read after the replay
// staged a test set again.
const movedRestaged = "staged a test set again"

// markMovedWhy is why learnMatchIn decides nothing of a call its caller
// marked in a round (mark) its first pass no longer reads: at the round at,
// where that read is a snapshot of the round (snap; CallRound.MovedSince).
func markMovedWhy(mark integrations.CallRound, snap bool, at integrations.RoundAt) string {
	where := "in the round between tests"
	switch {
	case mark.Staging():
		where = "while the replay staged a test set"
	case mark.InTest():
		where = "in the test then running"
	}
	was, known := mark.Round()
	switch {
	case !known || !snap:
		return "keploy record's full round marked this request " + where + " in a store that keeps no count of its round's moves, so keploy cannot tell that the replay did not move that round before its learn step read it"
	case was.Epoch != at.Epoch:
		return "keploy record's full round marked this request " + where + ", and the replay " + movedRestaged + " before keploy's learn step read it"
	}
	return "keploy record's full round marked this request " + where + ", and the replay ended or began a test, or served another view of its recordings, before keploy's learn step read it"
}

// where is the round c was read in, as a miss says it: in the test open (by
// its view's name where the store and the tracker agreed on it, or as the
// test then running), while the store showed a test's view the tracker had
// no test open beside (before the tracker began it, or after it ended it),
// or in the round between tests (the start-up among them).
func (c learnRound) where() string {
	switch {
	case c.open && c.agrees && c.view != "":
		return "in " + c.view
	case c.pools():
		return "in the round between tests, as keploy's learn tracker began the next test"
	case c.open:
		return "in the test then running"
	case c.view != "":
		return "while keploy's store showed " + c.view + "'s view, with no test open on its learn tracker"
	}
	return "in the round between tests"
}

// scope is what a request's scope offers: the HTTP candidates learn.Pair
// takes (the test's own first, in recorded order, then the pool's; a pool
// mock is pairable only with pool), and every mock of any kind the scope
// shows, for the earlier places of the test's recording.
type scope struct {
	cands   []learn.Candidate
	mocks   []*models.Mock // the candidates' mocks
	own     []bool         // whether each candidate is one of the test's own
	http    []*models.Mock // every HTTP mock offered
	visible []*models.Mock // every mock offered, of any kind
}

// owner says whether a mock of the scope is one of the test's own, for the
// stateful cursor (cursorPick): a test's own sequence starts over with each
// test, the pool's does not.
func (sc scope) owner() func(*models.Mock) bool {
	own := make(map[*models.Mock]bool, len(sc.mocks))
	for i, m := range sc.mocks {
		if sc.own[i] {
			own[m] = true
		}
	}
	return func(m *models.Mock) bool { return own[m] }
}

// learnScope reads the scope of a request. A mock is the test's own only
// while a test is open (tracker): outside every test a request belongs to
// the pool, and in a view that scopes the pool to a test
// (integrations.TestOwnership), only the mocks it says are the test's.
func (h *HTTP) learnScope(mockDb integrations.MockMemDb, tracker *learn.Tracker, live httpParts, liveShape learn.Shape, n learnNoise, pool bool) (scope, error) {
	r, err := h.learnReads(mockDb, tracker)
	if err != nil {
		return scope{}, err
	}
	r.allowLegacyHostless = true
	return r.scope(live, liveShape, n, pool), nil
}

// learnReads are the store's reads learnScope builds a request's scope from.
func (h *HTTP) learnReads(mockDb integrations.MockMemDb, tracker *learn.Tracker) (scopeReads, error) {
	perTest, err := mockDb.GetPerTestMocksInWindow()
	if err != nil {
		utils.LogError(h.Logger, err, "failed to get per-test mocks")
		return scopeReads{}, errors.New("error while matching the request with the mocks")
	}
	session, err := mockDb.GetSessionMocks()
	if err != nil {
		utils.LogError(h.Logger, err, "failed to get session mocks")
		return scopeReads{}, errors.New("error while matching the request with the mocks")
	}
	r := h.learnRules(mockDb, tracker)
	r.perTest = integrations.WithoutSpent(mockDb, perTest)
	r.session = integrations.WithoutSpent(mockDb, session)
	return r, nil
}

// learnRules is learnReads without the store's reads: how the store tells
// whose a recording is, whether a test is open, and which of its own
// answered.
func (h *HTTP) learnRules(mockDb integrations.MockMemDb, tracker *learn.Tracker) scopeReads {
	r := scopeReads{open: tracker.Open(), answered: tracker.Answered, answeredMocks: tracker.AnsweredMocks, verify: h.verifying()}
	r.owner, _ = mockDb.(integrations.TestOwnership)
	if integrations.ExactServing(mockDb) {
		// Under exact serving the store alone says what the open test owns:
		// what its per-test tier shows, as on the bare manager. A worker's
		// view made before exact serving began passes straight through, and
		// its allowlist is the scope it was made for, not the open test's.
		r.owner = nil
	}
	r.windows, _ = mockDb.(integrations.TestWindows)
	r.inFlight, _ = mockDb.(integrations.InFlightOwner)
	r.pools, _ = mockDb.(integrations.PoolMembership)
	// Under the background rules a test learns from its own recordings
	// only (own exact, own learn, then background exact): with
	// a test open the background (the worker scope and the pool the view
	// shows in it) answers a call exactly or not at all, and no drift of the
	// test's is learned onto a background recording. The pool is learned
	// from between tests only.
	r.exactBackground = r.open && integrations.S12Background(mockDb)
	// With a test open, the background the view shows it (under the
	// background rules the pool and the worker scope, under any rules the
	// worker scope the run reached) never answers a call one more than the
	// test recorded (learn.Candidate.Background).
	if r.open {
		r.background = func(name string) bool { return integrations.InBackground(mockDb, name) }
	}
	return r
}

// learnScopeIn is learnScope read from one snapshot of the store's round
// (integrations.RoundSnapshot): the view, whose each recording is, whether a
// test is open, and what the test's own answered, all of one instant. A test
// is open only where the store shows its view and the learn tracker has it
// open (RoundInTest): at a boundary between the two no recording is a test's
// own, and where the store shows a test's view the background answers
// exactly or not at all (RoundSnapshot.ExactBackground). What the open
// test's own answered is every account of it: what the tracker took for a
// call (Answer), what the view says answered (a pool view's ahead answers
// carried into the test among them), and the recordings the view holds (its
// test's own, in flight, or shared) that the round answered as a call in
// flight of a test that did not open next (voided): each answered a call of
// the round, and answers none again.
func (h *HTTP) learnScopeIn(snap integrations.RoundSnapshot, live httpParts, liveShape learn.Shape, n learnNoise, pool bool) scope {
	answered := map[string]*models.Mock{}
	var order []*models.Mock
	add := func(m *models.Mock) {
		if m != nil && answered[m.Name] == nil {
			answered[m.Name] = m
			order = append(order, m)
		}
	}
	for _, m := range snap.Learn.Answered {
		add(m)
	}
	for _, m := range snap.TakenInView() {
		add(m)
	}
	for _, m := range snap.Voided() {
		// Whoever's the view holds it as: the test's own, in flight, or
		// shared with the tests recorded beside it.
		if snap.Open && snap.Owner(m) != integrations.OwnerNone {
			add(m)
		}
	}
	r := scopeReads{
		perTest: snap.PerTest, session: snap.Session, open: snap.Open,
		windows: snap, inFlight: snap, pools: snap,
		exactBackground:     snap.ExactBackground(),
		background:          snap.InBackground,
		answered:            func(name string) bool { return answered[name] != nil },
		answeredMocks:       func() []*models.Mock { return order },
		allowLegacyHostless: true,
	}
	return r.scope(live, liveShape, n, pool)
}

// scopeReads is what a request's scope is built from (scopeReads.scope):
// the store's per-test and session reads, whether a test is open, how the
// store tells whose a recording is, and which of the test's own answered.
type scopeReads struct {
	perTest, session []*models.Mock
	open             bool
	owner            integrations.TestOwnership
	windows          integrations.TestWindows
	inFlight         integrations.InFlightOwner
	pools            integrations.PoolMembership
	exactBackground  bool
	// background reports whether a recording, by name, is the background
	// the view shows the open test (integrations.BackgroundMember); nil
	// names none.
	background func(name string) bool
	// answered reports whether one of the test's own answered a request of
	// it; answeredMocks are those, as recorded, read after the scope's
	// mocks.
	answered      func(name string) bool
	answeredMocks func() []*models.Mock
	// sieve, when set, shapes only the candidates that may match the live
	// request exactly and may answer it (learnSieve): the scope is then
	// exactGroup's and owner's, not learn.Pair's.
	sieve *learnSieve
	// verify is the handler's verify mode (HTTP.verifying), for
	// learnedGroup.
	verify bool
	// allowLegacyHostless enables pre-2025 host-less HTTP/1.1 pairing during
	// learn/migration passes only; strict replay (learnedMatchOf /
	// learnedGroup) keeps this false so host-less mocks stay fail-closed.
	allowLegacyHostless bool
}

func (r scopeReads) dest(live, rec httpParts) string {
	if r.allowLegacyHostless {
		return destOfLearn(live, rec)
	}
	return destOf(live, rec)
}

// scope is the scope r reads.
func (r scopeReads) scope(live httpParts, liveShape learn.Shape, n learnNoise, pool bool) scope {
	var sc scope
	perTest, session, open := r.perTest, r.session, r.open
	sc.visible = append(append(make([]*models.Mock, 0, len(perTest)+len(session)), perTest...), session...)
	httpPerTest, httpSession := inRecordedOrder(filterHTTPPrimary(perTest)), inRecordedOrder(filterHTTPPrimary(session))
	sc.http = append(append(make([]*models.Mock, 0, len(httpPerTest)+len(httpSession)), httpPerTest...), httpSession...)

	inScope := map[string]bool{}
	var poolCands []learn.Candidate
	var poolMocks []*models.Mock
	for i, m := range sc.http {
		// A recording that declares variables is the variable pass's
		// (variables.go): it is served only where its variables hold, and
		// the learn step neither serves it nor learns onto it.
		if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) {
			continue
		}
		learnVisits.Add(1)
		rp := recordedParts(m)
		d := r.dest(live, rp)
		masked := n.maskedPath(rp.path)
		// The key first: a body is decoded only for a candidate.
		if operationKey(rp.method, d, segmentCount(masked)) != liveShape.Key {
			continue
		}
		c, own := r.candidateOf(m, i < len(httpPerTest), rp, d, masked, n, pool)
		inScope[m.Name] = true
		if own {
			sc.cands, sc.mocks, sc.own = append(sc.cands, c), append(sc.mocks, m), append(sc.own, true)
		} else {
			poolCands, poolMocks = append(poolCands, c), append(poolMocks, m)
		}
	}
	// An own mock that answered and that the store let go since (a per-test
	// mock is deleted when consumed) is still spent, and still competes.
	if open {
		var gone []*models.Mock
		for _, m := range r.answeredMocks() {
			if !inScope[m.Name] && m.Spec.HTTPReq != nil && !isOpenAtStop(m) && !isExpectContinueRefused(m) {
				gone = append(gone, m)
			}
		}
		for _, m := range inRecordedOrder(gone) {
			rp := recordedParts(m)
			d := r.dest(live, rp)
			masked := n.maskedPath(rp.path)
			if operationKey(rp.method, d, segmentCount(masked)) != liveShape.Key {
				continue
			}
			c := learn.Candidate{Known: n.knownAsRecorded(m), Spent: true}
			if r.sieve.shapes(m, masked, true) {
				c.Shape = n.shape(rp, d)
			}
			sc.cands = append(sc.cands, c)
			sc.mocks, sc.own = append(sc.mocks, m), append(sc.own, true)
		}
	}
	sc.cands, sc.mocks = append(sc.cands, poolCands...), append(sc.mocks, poolMocks...)
	for range poolCands {
		sc.own = append(sc.own, false)
	}
	return sc
}

// candidateOf is m's candidate in r's scope, its parts rp, its destination d
// and its path masked as the learn step reads them, and whether it is the
// open test's own; perTestTier says the per-test read holds it.
func (r scopeReads) candidateOf(m *models.Mock, perTestTier bool, rp httpParts, d, masked string, n learnNoise, pool bool) (learn.Candidate, bool) {
	own, poolsOwn := ownership(m, perTestTier, r.owner, r.windows, r.inFlight, r.pools)
	// A protocol-phase mock (a handshake, a token fetch) is never a
	// test's own: the pool's, answering any number of the test's
	// requests (design §5.2), and never paired.
	own = own && r.open && !m.IsProtocolPhase()
	spent := own && r.answered(m.Name)
	c := learn.Candidate{
		Known:    n.known(m),
		Pairable: !m.IsProtocolPhase() && (own || pool && poolsOwn && !r.exactBackground),
		// The background's data-plane recordings (integrations.InBackground)
		// never answer a call one more than the open test recorded
		// (learn.Candidate.Background).
		Background: !own && r.open && !m.IsProtocolPhase() && r.background != nil && r.background(m.Name),
	}
	if r.sieve.shapes(m, masked, spent) {
		c.Shape = n.shape(rp, d)
	}
	if spent {
		// Each of the test's own mocks answers one request of it
		// (design §5.2), whatever lifetime the store gives it: one
		// that answered is spent. It still competes, as the recording
		// it is: compared without the noise this round learned onto it
		// (the pool's copy carries it), so the next recording of the
		// same call is paired, not hidden behind it, and a call it
		// still matches exactly is one more than recorded.
		c.Known, c.Pairable, c.Spent = n.knownAsRecorded(m), false, true
	}
	return c, own
}

// ownership says whether a recorded mock is the open test's own and whether
// it is the pool's, from what the store can tell. A test's own mock is
// pairable while its test is open; the pool's only in a full record; another
// test's never (it still counts as the closest, which makes the request a
// miss). The store's tiers alone cannot tell them apart: a reusable HTTP mock
// of any test is in the session tier.
//
//   - A view that scopes the pool to a test (owner) says: the mocks its
//     mapping names are the test's, every other mock it shows is the pool's;
//     with no test open in it, none is paired.
//   - Otherwise a mock recorded outside every recorded test's window (the
//     start-up, between tests) is the pool's, but for one in flight when the
//     open test began (inFlight: sent in the gap before its window, answered
//     inside it), which the store serves as the test's own and is. The open
//     test's own are, of
//     the rest, its per-test tier, the session mocks its mapping names
//     (IsFiltered, set from the test's mapping when the replay stages it),
//     and the session mocks recorded inside its window. With no recorded
//     windows any other session mock is no one's to pair.
//   - A replay that sends no recorded windows (keploy mock replay) sends its
//     scope table instead (pools): a mock one of its pool slices names was
//     recorded while no test was open, and is the pool's as one recorded
//     outside every window is.
func ownership(m *models.Mock, perTestTier bool, owner integrations.TestOwnership, windows integrations.TestWindows, inFlight integrations.InFlightOwner, pools integrations.PoolMembership) (own, pool bool) {
	if owner != nil {
		// A view with no test open in it cannot say whose a mock is: none
		// is paired.
		owned, known := owner.OwnedByTest(m)
		return known && owned, known && !owned
	}
	at := m.Spec.ReqTimestampMock
	placed := false
	if windows != nil {
		// Recorded outside every recorded test's window (the start-up,
		// between tests): the pool's, whatever tier or mapping holds it (a
		// replay arms the start-up's names with every test's mapping).
		inside, known := windows.InRecordedTestWindow(at)
		placed = known
		if known && !inside {
			if inFlight != nil && inFlight.InFlightIntoOpenTest(m) {
				return true, false
			}
			return false, true
		}
	}
	if !placed && pools != nil {
		// No recorded windows: the scope table's pool slices name the mocks
		// recorded while no test was open.
		if inPool, known := pools.InPool(m); known && inPool {
			if inFlight != nil && inFlight.InFlightIntoOpenTest(m) {
				return true, false
			}
			return false, true
		}
	}
	if perTestTier || m.TestModeInfo.IsFiltered || windows != nil && windows.InTestWindow(at) {
		return true, false
	}
	return false, false
}

// exactGroup are the candidates that match live exactly, modulo what is
// known, and that may answer it (none spent): what a request recorded
// several times answers from, in turn (cursorPick), and nothing else. With
// poolOnly, only the pool's.
func exactGroup(live learn.Shape, sc scope, poolOnly bool) []*models.Mock {
	var out []*models.Mock
	for i, c := range sc.cands {
		if c.Shape.Key != live.Key || c.Spent || poolOnly && sc.own[i] {
			continue
		}
		if d := learn.Compare(live, c.Shape, c.Known); d.Structural == "" && len(d.Drift) == 0 && len(d.Reordered) == 0 {
			out = append(out, sc.mocks[i])
		}
	}
	return out
}

// learnSieve tells, from a recording's path alone, that the learn step's
// comparison (learn.Compare) cannot find the recording the live request
// exactly, so its shape need not be built for exactGroup. It never says so of
// a recording Compare finds the request exactly, modulo what is known.
type learnSieve struct {
	// masked is the live path as the learn step reads it (maskedPath).
	masked string
}

// learnSieveOf is the sieve for the live request live.
func (n learnNoise) learnSieveOf(live httpParts) *learnSieve {
	return &learnSieve{masked: n.maskedPath(live.path)}
}

// shapes reports whether the scope builds the shape of the candidate m, its
// path masked as masked; spent says it may not answer. With no sieve, every
// candidate is shaped (learn.Pair compares them all). With one, a spent
// candidate is not (exactGroup never takes it), nor one whose masked path is
// not the live one's, unless a segment of it may be excused: a learned place
// of its URL or a read of the clock at one (learnsURL, read wide), or a value
// the recording's obfuscation noise (Mock.Noise) matches. Each segment is a
// leaf (url.path.<i>) of both shapes: a segment that differs and is not
// excused is a drift, and two masked paths that split into the same segments
// are the same string.
func (s *learnSieve) shapes(m *models.Mock, masked string, spent bool) bool {
	if s == nil {
		learnShapes.Add(1)
		return true
	}
	if spent || masked != s.masked && !learnsURL(m) && len(m.Noise) == 0 {
		return false
	}
	learnShapes.Add(1)
	return true
}

// learnShapes counts the candidates the learn step's scope shaped: what the
// rows count to see that a served call shapes only the recordings that may be
// it.
var learnShapes atomic.Int64

// learnedGroup is exactGroup over r's scope for the live request and that
// scope's owner, for learnedMatch, with only the candidates sieve passes
// shaped (learnSieve). In the exact view's verify mode (r.verify) every
// candidate is shaped too, and a different group panics.
func (r scopeReads) learnedGroup(live httpParts, liveShape learn.Shape, n learnNoise, sieve *learnSieve) ([]*models.Mock, func(*models.Mock) bool) {
	verify := r.verify
	if verify {
		// Both scopes read one account of what the test's own answered.
		r = r.answersOnce()
	}
	r.sieve = sieve
	sc := r.scope(live, liveShape, n, true)
	group := exactGroup(liveShape, sc, false)
	if verify {
		r.sieve = nil
		all := exactGroup(liveShape, r.scope(live, liveShape, n, true), false)
		if !slices.Equal(all, group) {
			panic(fmt.Sprintf("exact view verify: learned group of %s %s: sieved %v, compared %v", live.method, live.path, strictNames(group), strictNames(all)))
		}
	}
	return group, sc.owner()
}

// answersOnce is r reading what the test's own answered once: each name's
// first answer and the first list of them, whatever the tracker says later.
func (r scopeReads) answersOnce() scopeReads {
	answered, read := r.answered, map[string]bool{}
	r.answered = func(name string) bool {
		if a, ok := read[name]; ok {
			return a
		}
		read[name] = answered(name)
		return read[name]
	}
	mocks, list, listed := r.answeredMocks, []*models.Mock(nil), false
	r.answeredMocks = func() []*models.Mock {
		if !listed {
			list, listed = mocks(), true
		}
		return list
	}
	return r
}

// earlierThan are the exchanges F served earlier in the test but those of
// the paired mock itself (a reusable mock served before is not an earlier
// place of its own values).
func earlierThan(earlier []learn.Earlier, paired *models.Mock) []learn.Earlier {
	out := make([]learn.Earlier, 0, len(earlier))
	for _, e := range earlier {
		if e.Mock != paired.Name {
			out = append(out, e)
		}
	}
	return out
}

// ofPairedTest are those of mocks (served before the running test began, or
// shown by the scope) that may be earlier places of the paired mock's
// recorded test: the pool's (recorded outside every recorded test's window:
// the start-up, between tests) and those recorded in paired's own recorded
// test. Another recorded test's mock is not: a late call of the previous
// test finds its earlier places in its own test, and a call of this test is
// not refused for a coincidence with another test's rows (in the same
// second, a clock read of each). That is only so of the open test's own
// mock (own) that the store places inside a recorded test's window. Any
// other paired mock (the pool's, recorded at the start-up, between tests or
// wherever a view says it is the pool's; a test's own in flight when it
// began, outside every window) may carry a value from any mock recorded
// before it, a test's too: every one is kept, as with no recorded windows
// (it errs to refusing; earlierRaw reads those recorded before it).
func ofPairedTest(mocks []*models.Mock, paired *models.Mock, windows integrations.TestWindows, own bool) []*models.Mock {
	if windows == nil || !own {
		return mocks
	}
	if inside, known := windows.InRecordedTestWindow(paired.Spec.ReqTimestampMock); !known || !inside {
		return mocks
	}
	out := mocks[:0:0]
	for _, b := range mocks {
		if b == nil {
			continue
		}
		at := b.Spec.ReqTimestampMock
		if inside, known := windows.InRecordedTestWindow(at); !known || !inside {
			out = append(out, b)
			continue
		}
		if same, known := windows.SameRecordedTestWindow(at, paired.Spec.ReqTimestampMock); !known || same {
			out = append(out, b)
		}
	}
	return out
}

// recordedBeforeOf visits, of a paired mock whose earlier places are every
// recording made before it (ofPairedTest: the pool's, a test's own outside
// every window, or one the store cannot place), every recording of the set
// made before it, wherever the store keeps it
// (integrations.RecordedBeforeReader), one at a time: such a value may have
// flowed from any of them, a test's own too, which the store keeps on disk
// until that test opens. nil for the open test's own mock (own) inside a
// recorded test's window, whose earlier places are its own test's, and for a
// store with no such reader.
func recordedBeforeOf(mockDb integrations.MockMemDb, paired *models.Mock, windows integrations.TestWindows, own bool) func(visit func(*models.Mock) bool) error {
	at := paired.Spec.ReqTimestampMock
	if own && windows != nil {
		if inside, known := windows.InRecordedTestWindow(at); known && inside {
			return nil
		}
	}
	rb, ok := mockDb.(integrations.RecordedBeforeReader)
	if !ok {
		return nil
	}
	return func(visit func(*models.Mock) bool) error { return rb.RangeRecordedBefore(at, visit) }
}

// recordedUnread is the store's failure to read the recordings before a pool
// mock (recordedBeforeOf): what they held cannot be told.
type recordedUnread struct{ err error }

func (e recordedUnread) Error() string {
	return "read the recordings before the call: " + e.err.Error()
}
func (e recordedUnread) Unwrap() error { return e.err }

// stagedOf is every mock the store stages, served or not and whatever its
// view shows (integrations.StagedReader); none for a store that keeps none.
func stagedOf(mockDb integrations.MockMemDb) []*models.Mock {
	if sr, ok := mockDb.(integrations.StagedReader); ok {
		return sr.StagedMocks()
	}
	return nil
}

// earlierRaw are the mocks of the test's recording that came before a
// request recorded at at, as Classify reads them when no leaf names their
// values: every mock any parser served earlier in the test that was
// recorded before it (served), every one F served before the test began
// that is an earlier place of the call's own test and was recorded before
// it (given: in the previous test, at the start-up, between tests;
// ofPairedTest), and every mock recorded before it
// that the scope shows or that the store stages, served or not (visible: a
// start-up call a kept-alive app never makes again in F is one). Recorded
// before it here counts one recorded at the call's own instant too, whether
// F served it or not (recordedByCall): read as one recorded a moment before
// the call, the fail-closed side. Each is read once. The paired mock is not one, and neither is an exchange the
// learn step served (earlier): its leaves and fixed parts, with what F saw
// at each, are read instead (earlierOf); where F served the paired mock
// before the call, givenEarlier reads it for the offset rule alone. A mock
// F served, in the test or before it, is read as F served it
// (learn.Raw.ServedIn): at the first and the last of its serves in the one
// order F served the set's mocks in,
// across its start-up, its tests and the gaps between them (order, as the
// read of the places saw it; 0, an order keploy cannot tell, which the
// offset rule fails closed on). Every other mock F served in the set
// (another test's, or one recorded after the call, served in the test or
// before it) is read by the offset rule and, for the words and the
// instants of its answer, by the word rule and the echo (givenEarlier): a
// value built on it, or copied word for word from what it answered, is
// refused naming it, never learned as noise. The paired mock has a
// recorded time here: the learn step learns nothing from one with none, as
// without it every mock F served would read as recorded after the call.
// Each is a lazy Raw (lazyRaw): its payload, with its answer, is read only
// where a rule reads it and kept in the set's bounded store, so what a call
// holds of the recordings before it does not grow with them. One whose
// answer cannot be read back is an unread place naming it, refused where a
// rule reads it. err is the store's failure to hand over the recordings
// before the call (recordedUnread): no mock is then returned, since what
// they held cannot be told.
func earlierRaw(dc *learn.DriftCache, paired *models.Mock, served, given, visible []*models.Mock, order learn.Order, recorded func(visit func(*models.Mock) bool) error, earlier []learn.Earlier, prev *learn.PreviousCall) (out []learn.Raw, err error) {
	at := paired.Spec.ReqTimestampMock
	// A mock recorded at the call's own instant (a fixture's whole second:
	// record may have made it before the call) is an earlier place, as one
	// recorded a moment before the call is, whether F served it before the
	// call or not: the fail-closed side, which every learn rule reads the
	// equal instant by (learn.Raw). Read as what F gave alone
	// (givenEarlier), a value it holds whole would pass as noise.
	recordedByCall := func(m *models.Mock) bool {
		return !m.Spec.ReqTimestampMock.After(at)
	}
	leafed := make(map[string]bool, len(earlier)+1)
	leafed[paired.Name] = true
	for _, e := range earlier {
		leafed[e.Mock] = true
	}
	read := map[string]bool{}
	once := func(m *models.Mock) bool {
		id := rawID(m)
		if read[id] {
			return false
		}
		read[id] = true
		return true
	}
	// A mock F served is read with the view its adapters stated of its
	// serves (learn.Order.ServedView): as recorded where every serve of it
	// was told so; otherwise a view no adapter stated, refused where it may
	// have given a word (fail closed).
	add := func(m *models.Mock, servedByF bool, span [2]int) {
		r := lazyRaw(dc, m, servedByF)
		if servedByF {
			r = order.ServedView(m, r.ServedIn(span[0], span[1]))
		}
		out = append(out, r)
	}
	for _, m := range served {
		prev.See(m)
	}
	for _, list := range [][]*models.Mock{served, given} {
		spans := order.Spans(list)
		for k, m := range list {
			// What F served, in the test or before it, is an earlier
			// place where it was recorded before the call or at its own
			// instant (recordedByCall). One recorded after it gave the
			// recorded application nothing before the call, wherever F
			// served it this run (at the start-up, in an earlier test, or
			// in this test before the call): the offset rule, the word
			// rule and the echo read it as what F gave this run alone
			// (givenEarlier), so a value copied from what F gave is
			// refused naming it, and a word the value was recorded with
			// that only it holds decides nothing.
			if m == nil || leafed[m.Name] || !recordedByCall(m) || !once(m) {
				continue
			}
			add(m, true, spans[k])
		}
	}
	for _, m := range visible {
		if m != nil && !leafed[m.Name] && recordedByCall(m) && once(m) {
			add(m, false, [2]int{})
		}
	}
	if recorded == nil {
		return out, nil
	}
	// Streamed, one at a time: each lazy Raw keeps the recording the store
	// decoded for the visit, its answer left parked, until the call ends.
	if err := recorded(func(m *models.Mock) bool {
		prev.See(m)
		if m == nil || leafed[m.Name] || !recordedByCall(m) || !once(m) {
			return true
		}
		out = append(out, lazyRaw(dc, m, false))
		return true
	}); err != nil {
		return nil, recordedUnread{err}
	}
	return out, nil
}

// lazyRaw is m as Classify reads it, served as served, with its answer: a
// lazy Raw (learn's DriftCache.LazyRawOf) whose payload is built, its answer
// the agent parked on disk read back first (withResponse), only where a rule
// first reads it, and kept in the set's bounded store of payloads by the
// recording. A set's later tests read it again from there, and the set's
// payloads are never all in memory at once. It holds m, whose answer stays
// parked, until the call ends: a recording's request is the part that still
// grows with the count of recordings read before the call (a stated limit).
// One whose answer cannot be read back is an unread place naming it and why,
// which a rule that reads it refuses (never learns from).
func lazyRaw(dc *learn.DriftCache, m *models.Mock, served bool) learn.Raw {
	return dc.LazyRawOf(m, served, func() (*models.Mock, error) { return withResponse(m) })
}

// rawID is a recording's identity as earlierRaw reads each once.
func rawID(m *models.Mock) string {
	return m.Name + "\x00" + string(m.Kind) + "\x00" + m.Spec.ReqTimestampMock.String()
}

// givenEarlier is the learn step's learn.GivenEarlier for the call paired
// with paired: every mock of set (those F served in the running set before
// the call, as the read of the places saw it) that earlierRaw reads no place
// of (read: those it read as F served them, the test's served and its given
// recorded before the call or at its own instant), each as F served it, by
// order: a mock F served
// in the test before the call but recorded after it is read here, as one F
// served before the test is, never as an earlier place. The paired mock
// is one where F served it before the call (in the set: a pool's reusable
// recording F gave the application at the start-up, or earlier in the
// test), which earlierRaw never reads: recorded at the call's own instant,
// it is a place F gave the application alone, never one the recording did.
// Each is read once for the set, its places alone kept, its text not held
// (learn.Order.GivenPlaces), a parked answer read back from disk only the
// first time. The exchanges the learn step served leaf by leaf (earlier:
// their payloads are read there) are not read again. An answer it cannot
// read back is an error naming it.
func givenEarlier(paired *models.Mock, set, served, given []*models.Mock, earlier []learn.Earlier, order learn.Order) learn.GivenEarlier {
	return func() ([]learn.GivenPlaces, error) {
		skip := make(map[string]bool, len(earlier))
		for _, e := range earlier {
			skip[e.Mock] = true
		}
		read := map[string]bool{}
		for _, list := range [][]*models.Mock{served, given} {
			for _, m := range list {
				if m != nil && m.Name != paired.Name && !m.Spec.ReqTimestampMock.After(paired.Spec.ReqTimestampMock) {
					read[rawID(m)] = true
				}
			}
		}
		out := make([]learn.GivenPlaces, 0, len(set))
		for _, m := range set {
			if m == nil || skip[m.Name] || read[rawID(m)] {
				continue
			}
			read[rawID(m)] = true
			g, err := order.GivenPlaces(m)
			if err != nil {
				return nil, fmt.Errorf("read back the recorded answer of %q: %w", m.Name, err)
			}
			out = append(out, g)
		}
		return out, nil
	}
}

// orderMiss is the order rule's reading, outside
// record's full round, of a request no mock answered: when the recorded call
// it most resembles holds an array it sent with the recorded elements in
// another order, the miss is unstable_order in any round (design §7.3), and
// names that call. nil otherwise: the matcher's own report stands. It learns
// nothing and serves nothing.
func (h *HTTP) orderMiss(ctx context.Context, input *req, mockDb integrations.MockMemDb, n learnNoise) *learnMiss {
	live := liveParts(ctx, input)
	liveShape := n.shape(live, sameDest)
	sc, err := h.learnScope(mockDb, nil, live, liveShape, n, true)
	if err != nil {
		return nil
	}
	res := learn.Pair(liveShape, sc.cands)
	if res.Outcome != learn.Miss || res.Reason != models.MissUnstableOrder || res.Index < 0 {
		return nil
	}
	return &learnMiss{res: res, closest: sc.mocks[res.Index], pool: sc.http}
}

// learnMatch decides a request of record's full round (opts.Learn, under the
// exact serving) with the learn step (design §7.2): the first mock that
// matches it exactly, modulo what is known, is served; otherwise the unique
// closest unconsumed mock it drifted from is served, and what drifted is
// learned onto that mock (noise or a variable, an echo included: learnPlan);
// otherwise it is a miss with its reason. It returns the mock to serve, or
// the miss.
func (h *HTTP) learnMatch(ctx context.Context, input *req, mockDb integrations.MockMemDb, n learnNoise, opts models.OutgoingOptions) (*models.Mock, *learnMiss, error) {
	return h.learnMatchIn(ctx, input, mockDb, n, opts, integrations.CallRound{}, nil)
}

// learnMatchIn is learnMatch, telling call, when set, where the call's first
// read of the round found it made (integrations.CallRound): its first
// pass's. A miss's lookup of a recording made elsewhere is asked of that
// round (notOwnedRecording).
//
// mark, where it is of a read (CallRound.Read), is where the caller marked
// the call before any read of the learn step (LearnMatch: another parser's
// decoder marks its call, then reads the store held to that mark): the
// first pass must read the round mark is of. One the replay moved since
// (CallRound.MovedSince: a staging, a test's end or begin on the store or
// the tracker) is the moved miss, learning nothing: decided in the round
// the first pass shows, a late call of one test would be paired with the
// next test's recording, and what it differs in learned onto it as noise.
// The zero CallRound (the HTTP parser's own call, whose first pass is its
// mark, or a store that marks no round) holds the first pass to nothing.
func (h *HTTP) learnMatchIn(ctx context.Context, input *req, mockDb integrations.MockMemDb, n learnNoise, opts models.OutgoingOptions, mark integrations.CallRound, call *integrations.CallRound) (*models.Mock, *learnMiss, error) {
	tracker := learn.TrackerFrom(ctx)
	live := liveParts(ctx, input)
	n = n.withAbsentSources(mockDb).withCall(ctx, live)
	liveShape := n.shape(live, sameDest)
	// unclaimed are the mocks this call's claim failed on, each with the
	// store's revision read before the pass that failed read its scope. A
	// claim fails when another call took the mock first, or when the store
	// moved on between the scope and the claim (a test's begin closed the
	// view the scope was read from): either changes the store, and the call
	// looks again. One the store still shows, with no change at all since
	// that pass read its scope, would fail the same way, and looking again
	// would find it, and fail, forever (a session-lifetime mock in the
	// per-test tier, whose claim updates the session tier): the call
	// misses instead. Read from one snapshot of the round, the pass is also
	// the round's staging, generation and take log's length: a claim the
	// round moved under (another view, the tracker's next test), refused
	// only once the round moved, is never stuck: the call reads the round
	// again, and misses unless it is still the round the first pass read,
	// or the one the side that lagged caught up with (learnRound.movedFrom).
	unclaimed := map[*models.Mock]learnPass{}
	stuck := func(m *models.Mock, now learnPass) bool {
		at, ok := unclaimed[m]
		return ok && at == now
	}
	refused := func(m *models.Mock, res learn.Result, sc scope) (*models.Mock, *learnMiss, error) {
		h.Logger.Warn("keploy's mock store would not hand out the recording the learn step chose for this call; learning nothing from it",
			zap.String("mock", m.Name))
		res.Outcome, res.Reason, res.Why = learn.Miss, "", "keploy's mock store would not hand out "+m.Name+", which it still shows, so keploy cannot answer from it"
		return nil, &learnMiss{res: res, closest: m, pool: sc.http}, nil
	}
	st := &learnLoopState{
		unclaimed: unclaimed,
	}
	resolveMadePool := func() []*models.Mock {
		if st.madePool == nil && st.madePoolFn != nil {
			st.madePool = st.madePoolFn()
			st.madePoolFn = nil
		}
		return st.madePool
	}
	for {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		// Fast path: resolve unspent non-background exact matches in O(1)
		// amortised via RoundMeta + learnIx without copying every recording
		// of the view. Any drift, miss, declared-noise rewrite, store
		// read-back, or boundary diagnostic falls through to readLearnPass
		// below.
		if res, err := h.tryExactLearnMatch(ctx, input, mockDb, tracker, live, liveShape, n, opts, mark, call != nil, st); err != nil {
			return nil, nil, err
		} else {
			if res.setCall && call != nil {
				*call = res.callRound
			}
			switch res.step {
			case fullRoundServed:
				return res.out, nil, nil
			case fullRoundMiss:
				return nil, res.miss, nil
			case fullRoundRetake:
				st.retake = true
				continue
			}
		}
		first := call != nil && !st.marked
		read, err := h.readLearnPass(mockDb, tracker, live, liveShape, n, opts.LearnPool)
		if err != nil {
			return nil, nil, err
		}
		if !st.made.read && mark.MovedSince(read.at.round) {
			// The caller marked the call in a round its first pass no
			// longer reads (a read that is no snapshot of the round keeps
			// no instant of it, and is moved: nothing tells it did not).
			res := learn.Result{Outcome: learn.Miss, Index: -1, Why: markMovedWhy(mark, read.round.snap, read.at.round)}
			return nil, &learnMiss{res: res, moved: true}, nil
		}
		if first {
			*call, st.marked = read.call, true
		}
		moved, caughtUp := st.made.movedFrom(read.round, st.retake)
		if caughtUp && call != nil {
			// The call's round is the one caught up with from now on, and
			// so is its mark: the recordings that round's view holds as its
			// own are the call's (a test the store opened after the call's
			// first pass found the tracker ahead holds its own), so a miss
			// names none of them made elsewhere.
			*call = read.call
		}
		if moved != "" {
			// The replay moved the round the call was made in before the
			// learn step decided it (another view installed, a staging,
			// the tracker's next test or its end of the call's test,
			// while the call waited for its test case's request or while
			// a take of it was refused): what it would learn now is of a
			// round it was not made in, against another round's places
			// and recordings, and the next test's own, or the pool's, are
			// not its own. A wait for a request that never came ends so:
			// the window closed unread.
			res := learn.Result{Outcome: learn.Miss, Index: -1, Why: "keploy record's full round read this request " + st.made.where() + ", and the replay " + moved + " before keploy could answer it"}
			return nil, &learnMiss{res: res, pool: resolveMadePool(), moved: true}, nil
		}
		if why := read.round.noOne; why != "" {
			// The store and the tracker are apart on which test is open
			// (integrations.RoundSnapshot.NoOneRound): the call is one
			// test's late call or the other's early one, and nothing tells
			// which. Read as either, a call that is exactly one test's own
			// recording was paired with another round's, and what it
			// differs in learned onto it as noise: a false green. It is of
			// no one round, and decided in none, on its first pass or any
			// later one (a pass after its wait for its test case's
			// request, the store still not showing that test), whatever
			// the replay does next: the verdict never rests on whether a
			// boundary lands before a take.
			res := learn.Result{Outcome: learn.Miss, Index: -1, Why: "keploy record's full round read this request " + why}
			return nil, &learnMiss{res: res, pool: read.sc.http, moved: true}, nil
		}
		if !st.made.read {
			st.alone = read.round.alone
		}
		if !st.made.read || caughtUp {
			// The first pass, or the round the side that lagged caught up
			// with (learnRound.movedFrom): every later pass is held to it.
			st.made, st.madePool, st.madePoolFn = read.round, read.sc.http, nil
		}
		if st.made.waits() && read.round.ahead {
			// The tracker began a test whose view the store has not
			// installed while the store still shows the view of the test
			// before (integrations.RoundSnapshot.TrackerAhead), which
			// keploy test's flow never leaves in force. The call is of the
			// tracker's test, and decides nothing until the store opens
			// it, waiting for the round to move through no clock: the
			// store opening the test is the catch-up
			// (learnRound.movedFrom), and the call is decided in that
			// test's round, its mark read again there (its own recordings
			// held); the window closing (End, the next Begin, NewSet) or a
			// staging is the moved miss. The call and the install give
			// one verdict whichever way the scheduler orders them, but for
			// a waiter the install woke that runs only once the store has
			// ended that test too: it reads the round moved on and gets
			// the moved miss, accepted as fail-closed
			// (MockManager.AwaitRoundMove's doc). A store that
			// cannot tell the move fails closed: the call is decided in no
			// round. The tracker ahead of the store's pool view is no
			// wait: that call is the pool's
			// (integrations.RoundSnapshot.PoolsCall), decided in the round
			// between tests, since keploy test installs the test's view
			// only once every call made before it is answered, this one
			// among them: a wait for the install would wait for itself.
			moved, err := integrations.AwaitRoundMove(ctx, mockDb, read.at.round)
			if err != nil {
				return nil, nil, err
			}
			if !moved {
				res := learn.Result{Outcome: learn.Miss, Index: -1, Why: "keploy record's full round read this request after keploy's learn tracker began a test its store had not opened, and the store cannot tell when it opens it, so the call is of no round keploy can decide it in"}
				return nil, &learnMiss{res: res, pool: resolveMadePool(), moved: true}, nil
			}
			continue
		}
		st.retake = false
		alone := st.alone
		sc, windows, claimDb := read.sc, read.windows, read.claimDb
		test, earlier, served, before, set := read.test, read.earlier, read.served, read.before, read.set
		// F's serves the read saw made after the call reached keploy are
		// none F made before it (learn.Order.ArrivedAt): a sibling served
		// while the call waited for this read leaves the verdict as it was.
		order := read.order.ArrivedAt(input.arrived)
		if read.awaiting {
			// The call came after the test's window opened and before the
			// filter that opens it brought its test case's request: it
			// learns from nothing until the request came
			// (learn.Tracker.AwaitRequest), then reads the round again,
			// learned from as a call made after it, whichever way the two
			// fell. The wait ends too as the test's window closes without
			// the request (End, the next Begin, NewSet), though the next
			// test awaits its own: the next pass reads a round that moved
			// (learnRound.movedFrom), and decides nothing. The pool's call
			// read as a test opens (integrations.RoundSnapshot.PoolsCall)
			// waits so too: the agent gives the request before it settles
			// the calls made before (OpenTestCase), so the wait never holds
			// the test's install, and the call reads the request either way.
			if err := tracker.AwaitRequest(ctx); err != nil {
				return nil, nil, err
			}
			continue
		}

		readEarlier := earlier
		// classify reads what drift, leaves of the call that drifted from m
		// (c, its candidate; own, the test's own), carry, as a paired call's
		// are read (learn.ClassifyGiven): m with its answer read back, and the
		// earlier places in serve order. why says what keploy's own store
		// could not read ("" when it could): nothing is learned then.
		classify := func(m *models.Mock, c learn.Candidate, own bool, drift []string) ([]learn.Learned, *models.Mock, []learn.Earlier, string) {
			earlier := earlierThan(readEarlier, m)
			// The paired mock with its answer: one the agent parked on disk
			// (diskmocks.go) holds none until it is read back, and an echo
			// in an answer read as empty would be learned as noise, never
			// compared again. One that cannot be read back is learned
			// nothing from.
			answered, err := withResponse(m)
			if err != nil {
				// keploy's own store failed, not the request: no reason
				// of the learn step's.
				h.Logger.Warn("the learn step cannot read back a recorded answer the agent parked on disk; learning nothing from this call",
					zap.String("mock", m.Name), zap.Error(err))
				return nil, nil, nil, "keploy cannot read back the recorded answer of " + m.Name + ", so it cannot tell whether the answer echoes what changed"
			}
			staged := stagedOf(mockDb)
			prev := learn.NewPreviousCall(m)
			for _, s := range staged {
				prev.See(s)
			}
			given := ofPairedTest(before, m, windows, own)
			raw, err := earlierRaw(tracker.DriftsOf(ctx), m, served, given, append(ofPairedTest(sc.visible, m, windows, own), ofPairedTest(staged, m, windows, own)...), order, recordedBeforeOf(mockDb, m, windows, own), earlier, prev)
			if err != nil {
				h.Logger.Warn("the learn step cannot read the recordings made before a pool call; learning nothing from this call",
					zap.String("mock", m.Name), zap.Error(err))
				return nil, nil, nil, "keploy cannot read the recordings of the test set made before " + m.Name + ", so it cannot tell whether what changed came from there"
			}
			// The exchanges served leaf by leaf, each as the n-th mock F
			// served, as the payloads among raw are.
			earlier = learn.InServeOrder(earlier, append(append([]*models.Mock(nil), served...), before...), order)
			// A pool mock's call need not run on the clock F set for a
			// test (at the start-up and between tests none is set, and a
			// call made in a test was recorded in none): its clock reads
			// are read in its own window (learn.Tracker.CallWindowFrom),
			// as well as by the lead. Its previous recorded call is found
			// among every recording of the set, those on disk too, as the
			// earlier places streamed them. In keploy mock's client tests
			// every call's are, a test's own too: there the lead shows no
			// read of the application's clock (learn.DriftCache.ClientTests).
			// A test's own call in keploy record's server tests is read in
			// its own window too (learn.OwnCall), from the test's own and
			// the start-up's calls, as a replay checks its reads: by the
			// lead alone, a read made a second later in record's full round
			// than recorded would be a word an earlier answer of the same
			// minute holds.
			var w *learn.Window
			if !own || tracker.ClientTests() {
				w = tracker.CallWindowFrom(prev.At(), m, input.arrived)
			} else {
				oc := tracker.NewOwnCall(m, nil, windows)
				for _, s := range staged {
					oc.See(s)
				}
				w = oc.Window(input.arrived)
			}
			// A client test's request that reached the application before
			// the call in both runs is a place of it (learn.ClassifyArrivedSources),
			// where its test case binds a value the call carries whole. Where a
			// declared clock rule holds both runs at a body field and its check
			// is one the replay compares (plain read or offset-comparing window),
			// incoming client requests are dropped before classifying that field
			// so in-scope DB and earlier answers stay eligible, matching Decide.
			answer := classifiedAnswer(answered)
			timeForm := integrations.TimeFormOf(mockDb)
			var bodySources func(path string) (learn.Source, bool)
			if n.sources != nil {
				bodySources = learn.DeclaredBodySources(n.sources(m.Name))
			}
			learned := learn.ClassifyArrivedSources(tracker.DriftsOf(ctx), drift, liveShape, c.Shape, m.Spec.ReqTimestampMock, input.arrived, earlier, raw, answer, w, givenEarlier(m, set, served, given, earlier, order), bodySources, timeForm)
			// A time the offset rule refused that learning read as the
			// clock since its test began stays refused under mock.times:
			// strict (learn.OffsetReadUnder).
			for i, l := range learned {
				learned[i] = learn.OffsetReadUnder(l, timeForm)
			}
			learned = declaredClocksOf(learned, n.sources, m, w, timeForm, tracker.DriftsOf(ctx), answer)
			learned = boundTimesOf(learned, n.sources, m, w, timeForm)
			return claimTimesOf(learned, w, timeForm), answered, earlier, ""
		}
		res := learn.Pair(liveShape, sc.cands)
		switch res.Outcome {
		case learn.Exact:
			m := sc.mocks[res.Index]
			rec := sc.cands[res.Index].Shape
			own := sc.own[res.Index]
			// The test's own recordings answer in recorded order, each one
			// request (design §5.2): Pair's is the first one not spent. A
			// pool request recorded several times answers with each
			// recorded answer in turn (cursorPick), among the pool's
			// recordings it matches exactly, as outside the learn step.
			picked, commit := m, func() {}
			if !own {
				var c func()
				var answered *answeredSequence
				picked, c, answered = h.cursorPick(m, exactGroup(liveShape, sc, true), sc.owner(), mockDb, !opts.DisableStatefulMocks)
				if answered != nil {
					res.Outcome, res.Reason, res.Why = learn.Miss, "", answered.why()
					return nil, &learnMiss{res: res, closest: m, pool: sc.http, answered: answered}, nil
				}
				if c != nil {
					commit = c
				}
			}
			if picked != m {
				rp := recordedParts(picked)
				rec = n.shape(rp, destOfLearn(live, rp))
			}
			if stuck(picked, read.at) {
				return refused(picked, res, sc)
			}
			if own && (models.HTTPStoreReads(picked.Spec.HTTPReq) || (putReads(picked) && hasMatchingPut(tracker, picked))) {
				// A read of a record the test wrote (a store's API:
				// readBackPlan) is answered with what this run wrote, though
				// its request is exactly the recorded one (a Scan of a
				// table).
				answered, err := withResponse(picked)
				if err != nil {
					return nil, nil, err
				}
				plan := h.readBackPlan(tracker, test, answered, n.unmaskedShape(live), served, earlierThan(earlier, picked), givenBindings(mockDb), newPairing())
				if len(plan.vars) > 0 {
					if !tracker.Answer(test, picked) {
						st.retake = true
						continue
					}
					h.maybeBackfillLegacyHost(ctx, input, picked, &plan)
					out, claimed, why, err := h.claimLearned(ctx, picked, claimDb, plan, sc.owner(), input.written)
					if err != nil || why != "" || !claimed {
						tracker.Unanswer(test, picked.Name)
					}
					if err != nil {
						return nil, nil, err
					}
					if why != "" {
						res.Outcome, res.Reason, res.Why = learn.Miss, models.MissRequestChanged, why
						return nil, &learnMiss{res: res, closest: picked, pool: sc.http}, nil
					}
					if !claimed {
						unclaimed[picked] = read.at
						st.retake = true
						continue
					}
					if e, ok := n.servedExchange(tracker.Drifts(), picked, answered, rec, recordedParts(picked), liveShape, input, live, out, own, h.learnedView(picked, plan)); ok {
						tracker.Served(test, learn.Named(e, plan.vars, plan.clocks))
					}
					n.recordExcusedAbsentHeaders(ctx, out, input)
					return out, nil, nil
				}
			}
			if input.written != nil {
				// Asked before the take: an answer the caller cannot
				// write is no answer, and nothing is taken or told.
				ans, err := withResponse(picked)
				if err != nil {
					return nil, nil, err
				}
				if input.written(ans) == nil {
					res.Outcome, res.Reason, res.Why = learn.Miss, models.MissRequestChanged, unwrittenWhy(picked)
					return nil, &learnMiss{res: res, closest: picked, pool: sc.http}, nil
				}
			}
			// keploy.yml's noise stops the comparison, never the answer
			// rewrite: a field it declares that drifted (Diff.Declared) is
			// read as a paired call's drift is, and only a variable's use
			// or an echo is kept, so the answer holds this run's value. A
			// declared field that carries neither, or one keploy cannot
			// follow, learns nothing, and the call is served as recorded.
			// The drift is read on the recording that answers: the cursor
			// may answer with another recording of the request than the
			// one Pair found (cursorPick), its own answer and earlier calls.
			var plan pairing
			var answered *models.Mock
			if declared := learn.Compare(liveShape, rec, n.known(picked)).Declared; len(declared) > 0 {
				learned, withAnswer, earlier, why := classify(picked, learn.Candidate{Shape: rec}, own, declared)
				plan, answered = h.declaredPlan(tracker, test, picked, rec, own, mockDb, n, learned, withAnswer, earlier, why)
			}
			if own && !tracker.Answer(test, picked) {
				// Read again, held to the call's round: a test's own is
				// offered only where the store and the tracker agreed on
				// the test, and from an agreed round no move is a
				// catch-up (learnRound.movedFrom), so the next pass is
				// this round again or the moved miss.
				st.retake = true
				continue
			}
			// The claim reads the scope's owners (ownedKey), as the
			// matcher's does: a stated recording no open test owns is a
			// reusable one, kept and served in turn (cursorPick), never
			// used up.
			h.maybeBackfillLegacyHost(ctx, input, picked, &plan)
			var out *models.Mock
			var claimed bool
			var err error
			if len(plan.vars) > 0 || len(plan.binds) > 0 || plan.backfillHost != "" {
				var why string
				if out, claimed, why, err = h.claimLearned(ctx, picked, claimDb, plan, sc.owner(), input.written); why != "" {
					plan, answered = pairing{}, nil
				}
			}
			if len(plan.vars) == 0 && len(plan.binds) == 0 && plan.backfillHost == "" {
				out, claimed, err = h.claim(context.WithValue(ctx, ownedKey{}, sc.owner()), picked, claimDb)
			}
			if err != nil || !claimed {
				if own {
					tracker.Unanswer(test, picked.Name)
				}
				if err != nil {
					return nil, nil, err
				}
				unclaimed[picked] = read.at
				st.retake = true
				continue
			}
			commit()
			if e, ok := n.servedExchange(tracker.Drifts(), picked, answered, rec, recordedParts(picked), liveShape, input, live, out, own, h.learnedView(picked, plan)); ok {
				tracker.Served(test, learn.Named(e, plan.vars, plan.clocks))
			}
			n.recordExcusedAbsentHeaders(ctx, out, input)
			return out, nil, nil

		case learn.Paired:
			m, c, own := sc.mocks[res.Index], sc.cands[res.Index], sc.own[res.Index]
			if m.TestModeInfo.Concurrent {
				// Never learn drift against a recording shared between tests
				// recorded concurrently: what changed may belong to another
				// overlapping test's call. Shared candidates must match exact.
				res.Outcome, res.Reason, res.Why = learn.Miss, models.MissConcurrentAmbiguous, "keploy does not learn drift against a recording shared between tests recorded concurrently"
				return nil, &learnMiss{res: res, closest: m, pool: sc.http}, nil
			}
			if alone != "" {
				// The store showed a test's view the tracker had no test
				// open beside (integrations.RoundSnapshot.ViewAlone): the
				// call is the view's test's or the round between tests',
				// and nothing tells which. Paired with the pool's, a call
				// that is exactly one of the view's own recordings would
				// learn what it differs in onto them as noise. Decided at
				// once, never waiting for the tracker: what keploy test or
				// keploy mock would wait on may itself wait for the call.
				res := learn.Result{Outcome: learn.Miss, Index: -1, Why: "keploy record's full round read this request " + alone}
				return nil, &learnMiss{res: res, pool: sc.http, moved: true}, nil
			}
			// A call that is exactly a recording the scope does not offer
			// (the test before's own, read between tests after that test
			// ended; another test's) is that recording's call, made where
			// it was not recorded, never a drift of m: paired with m, what
			// it differs from m in was learned onto m as noise, a false
			// green. It learns nothing, and its miss goes on to the steps
			// that answer or name a recording made elsewhere (the
			// pairing, the miss's lookup), or names it here.
			var place *unreadPlace
			if x, err := exactlyElsewhere(input, mockDb, sc, live, liveShape, n, elsewhereCounts(own, read.windows)); errors.As(err, &place) {
				if _, warned := h.placeWarned.LoadOrStore(placeWarning{epoch: read.round.epoch, mock: place.mock}, true); !warned {
					h.Logger.Warn("a recording of the test set declares a variable at a place keploy cannot read, so the learn step cannot tell whether a call of its operation is exactly that recording: it learns nothing from such a call, which misses. Correct or remove the variable in the test set's mocks.yaml, or record again, then run again",
						zap.String("recording", place.mock), zap.String("variable", place.variable), zap.String("place", models.FieldShape(place.place)))
				}
				res = learn.Result{Outcome: learn.Miss, Index: -1, Why: "keploy cannot read where the recording " + place.mock + " declares its variable " + place.variable + " (" + strconv.Quote(place.place) + "), so it cannot tell whether this request is exactly " + place.mock + " rather than a changed call of " + m.Name + ", and learns nothing from it"}
				return nil, &learnMiss{res: res, closest: m, pool: sc.http, steps: placeSteps}, nil
			} else if err != nil {
				h.Logger.Warn("keploy cannot read every recording of the test set, so its learn step cannot tell whether this call is exactly one of them: it learns nothing from the call, which misses. Fix what the error names, then run again",
					zap.String("mock", m.Name), zap.Error(utils.WithholdInput(err)))
				res = learn.Result{Outcome: learn.Miss, Index: -1, Why: "keploy cannot read every recording of the test set (" + err.Error() + "), so it cannot tell whether this request is exactly one of them rather than a changed call of " + m.Name + ", and learns nothing from it"}
				return nil, &learnMiss{res: res, closest: m, pool: sc.http, steps: unreadSteps}, nil
			} else if x != nil {
				res = learn.Result{Outcome: learn.Miss, Index: -1, Why: elsewhereWhy(x, m, read.round.where(), read.windows)}
				return nil, &learnMiss{res: res, closest: x, pool: sc.http, steps: elsewhereSteps}, nil
			}
			if stuck(m, read.at) {
				return refused(m, res, sc)
			}
			if why := n.patternWhy(res.Diff.Drift, liveShape, c.Shape); why != "" {
				res.Outcome, res.Reason, res.Why = learn.Miss, models.MissRequestChanged, why
				return nil, &learnMiss{res: res, closest: m, pool: sc.http}, nil
			}
			if why := n.sigV4Why(res.Diff.Drift, recordedParts(m), live, m); why != "" {
				res.Outcome, res.Reason, res.Why = learn.Miss, models.MissRequestChanged, why
				return nil, &learnMiss{res: res, closest: m, pool: sc.http}, nil
			}
			if m.Spec.ReqTimestampMock.IsZero() {
				// A mock's earlier places are the recordings made before
				// it (a pool mock's, every one; the test's own, those of
				// its test, and what F served in it recorded before it):
				// of one with no recorded time, none can be told, so
				// where its value came from cannot be either.
				res.Outcome, res.Reason, res.Why = learn.Miss, models.MissRequestChanged, "keploy cannot tell which recordings of the test set came before "+m.Name+", which has no recorded time, so it cannot tell whether what changed came from one"
				return nil, &learnMiss{res: res, closest: m, pool: sc.http}, nil
			}
			learned, answered, earlier, why := classify(m, c, own, res.Diff.Drift)
			if why != "" {
				res.Outcome, res.Reason, res.Why = learn.Miss, "", why
				return nil, &learnMiss{res: res, closest: m, pool: sc.http}, nil
			}
			if why := n.heldLearned(learned); why != "" {
				res.Outcome, res.Reason, res.Why = learn.Miss, models.MissRequestChanged, why
				return nil, &learnMiss{res: res, closest: m, pool: sc.http}, nil
			}
			givenVars := givenBindings(mockDb)
			var plan pairing
			if len(res.Tied) > 0 {
				_, why = learnPlanWith(tracker, test, answered, c.Shape, own, learned, earlier, givenVars, true)
				if why == "" {
					plan, why = learnPlan(tracker, test, answered, c.Shape, own, learned, earlier, givenVars)
				}
			} else {
				plan, why = learnPlan(tracker, test, answered, c.Shape, own, learned, earlier, givenVars)
			}
			if why != "" && len(res.Tied) > 0 {
				// Multiple unconsumed recordings drifted in the exact same
				// places (for example, reads of two newly minted IDs whose
				// sorted listing order flipped between record and round F,
				// possibly repeated across multiple list passes in the test).
				// Adopt a tied candidate only when uniquely one distinct
				// variable-binding signature holds across the tied pool
				// (picking its earliest unconsumed recording in recorded order,
				// never falling back to noise or colliding distinct sources).
				type tiedHit struct {
					idx      int
					diff     learn.Diff
					sig      string
					m        *models.Mock
					c        learn.Candidate
					own      bool
					learned  []learn.Learned
					answered *models.Mock
					earlier  []learn.Earlier
				}
				var chosen *tiedHit
				ambiguous := false
				for _, idx := range res.Tied {
					tm, tc, town := sc.mocks[idx], sc.cands[idx], sc.own[idx]
					if stuck(tm, read.at) || tm.Spec.ReqTimestampMock.IsZero() {
						continue
					}
					tdiff := learn.Compare(liveShape, tc.Shape, tc.Known)
					if n.patternWhy(tdiff.Drift, liveShape, tc.Shape) != "" || n.sigV4Why(tdiff.Drift, recordedParts(tm), live, tm) != "" {
						continue
					}
					tLearned, tAnswered, tEarlier, tWhy := classify(tm, tc, town, tdiff.Drift)
					if tWhy != "" || n.heldLearned(tLearned) != "" {
						continue
					}
					tPlan, tPlanWhy := learnPlanWith(tracker, test, tAnswered, tc.Shape, town, tLearned, tEarlier, givenVars, true)
					if tPlanWhy != "" || !hasBoundVarUse(tPlan) {
						continue
					}
					sig := boundVarUseSignature(tPlan)
					if chosen == nil {
						chosen = &tiedHit{
							idx: idx, diff: tdiff, sig: sig, m: tm, c: tc, own: town,
							learned: tLearned, answered: tAnswered, earlier: tEarlier,
						}
					} else if sig != chosen.sig {
						ambiguous = true
						break
					}
				}
				if chosen != nil && !ambiguous {
					chosenPlan, chosenWhy := learnPlan(tracker, test, chosen.answered, chosen.c.Shape, chosen.own, chosen.learned, chosen.earlier, givenVars)
					if chosenWhy == "" {
						res.Index, res.Diff = chosen.idx, chosen.diff
						m, c, own = chosen.m, chosen.c, chosen.own
						learned, answered, earlier, plan, why = chosen.learned, chosen.answered, chosen.earlier, chosenPlan, ""
					}
				}
			}
			if why != "" {
				res.Outcome, res.Reason, res.Why = learn.Miss, models.MissRequestChanged, why
				return nil, &learnMiss{res: res, closest: m, pool: sc.http}, nil
			}
			if own && (models.HTTPStoreReads(answered.Spec.HTTPReq) || (putReads(answered) && hasMatchingPut(tracker, answered))) {
				plan = h.readBackPlan(tracker, test, answered, n.unmaskedShape(live), served, earlier, givenVars, plan)
			}
			if own && !tracker.Answer(test, m) {
				st.retake = true
				continue
			}
			h.maybeBackfillLegacyHost(ctx, input, m, &plan)
			out, claimed, why, err := h.claimLearned(ctx, m, claimDb, plan, sc.owner(), input.written)
			if own && (err != nil || why != "" || !claimed) {
				tracker.Unanswer(test, m.Name)
			}
			if err != nil {
				return nil, nil, err
			}
			if why != "" {
				res.Outcome, res.Reason, res.Why = learn.Miss, models.MissRequestChanged, why
				return nil, &learnMiss{res: res, closest: m, pool: sc.http}, nil
			}
			if !claimed {
				// Read again as an exact claim is. movedFrom's retake
				// catch-up follows only a first pass where the store
				// showed a test's view the tracker had no test open
				// beside, where nothing is paired (alone): a paired
				// claim's retake reads its own round again, or the moved
				// miss.
				unclaimed[m] = read.at
				st.retake = true
				continue
			}
			for _, l := range learned {
				// A variable names the earlier call it was sent in, and
				// whether that call was the set's (an earlier test's or the
				// start-up's): its evidence, never its value.
				h.Logger.Info("learned a field that changed between record and replay",
					zap.String("mock", m.Name), zap.String("field", models.FieldShape(l.Recorded.Path)), zap.String("as", string(l.Kind)),
					zap.String("type", string(l.Recorded.Type)), zap.String("fromMock", l.From.Mock), zap.String("fromField", models.FieldShape(l.From.Path)), zap.Bool("fromSet", l.From.Run))
			}
			if e, ok := n.servedExchange(tracker.Drifts(), m, answered, c.Shape, recordedParts(m), liveShape, input, live, out, own, h.learnedView(m, plan)); ok {
				tracker.Served(test, learn.Named(e, plan.vars, plan.clocks))
			}
			n.recordExcusedAbsentHeaders(ctx, out, input)
			return out, nil, nil
		}
		miss := &learnMiss{res: res, pool: sc.http}
		if res.Index >= 0 {
			miss.closest = sc.mocks[res.Index]
		}
		return nil, miss, nil
	}
}

// exactlyElsewhere is a recording of the staged test set that live is
// exactly, modulo what is known (as Pair's Exact), that the scope sc does not
// offer, and that counts reads: the test before's own, read between tests
// once that test ended, or another test's, which the view in force does not
// show. Such a call is read as that recording's, made outside where it was
// recorded, and is never paired with another recording. A recording that
// declares variables is compared with its variables' request places excused
// (variablePlaces): a call of it differs there on every run. An authored
// mock (models.Mock.IsAuthored) is no recording of a call and is not read.
//
// The store visits its recordings of the call's request keys
// (integrations.StagedRecordingReader), those it keeps on disk too; a store
// with no such reader, its staged mocks (integrations.StagedReader). err is
// why the store could not read them all, or an *unreadPlace: a variable place
// keploy cannot read, of a recording of the call's operation. A limit: an agent that could not create its disk store keeps its
// mocks resident (agent.go), and a test's own recordings are then staged
// only as that test opens, so a call exactly a later test's is not seen.
func exactlyElsewhere(input *req, mockDb integrations.MockMemDb, sc scope, live httpParts, liveShape learn.Shape, n learnNoise, counts func(*models.Mock) bool) (*models.Mock, error) {
	offered := make(map[string]bool, len(sc.http)+len(sc.mocks))
	for _, list := range [][]*models.Mock{sc.http, sc.mocks} {
		for _, m := range list {
			if m != nil {
				offered[m.Name] = true
			}
		}
	}
	var found *models.Mock
	var placeErr error
	try := func(m *models.Mock) bool {
		// An authored mock (keploy mock derive or generate) was written,
		// never recorded: no evidence of where the application made a call.
		// A derived one is its source's request byte for byte, so the
		// source test's own call is always exactly it.
		if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil || m.IsAuthored() || offered[m.Name] || !counts(m) {
			return true
		}
		rp := recordedParts(m)
		d := destOfLearn(live, rp)
		if operationKey(rp.method, d, len(n.segments(rp.path))) != liveShape.Key {
			return true
		}
		known := n.known(m)
		if hasVariables(m) {
			at, err := variablePlaces(m)
			if err != nil {
				placeErr = err
				return false
			}
			known = excusedAt{Known: known, at: at}
		}
		if diff := learn.Compare(liveShape, n.shape(rp, d), known); diff.Structural == "" && len(diff.Drift) == 0 && len(diff.Reordered) == 0 {
			found = m
			return false
		}
		return true
	}
	var err error
	if r, ok := mockDb.(integrations.StagedRecordingReader); ok {
		path := ""
		if input.url != nil {
			path = input.url.Path
		}
		target := strings.Join(input.header.Values(amzTargetHeader), ",")
		_, targetPats := n.headerPats[strings.ToLower(amzTargetHeader)]
		loose := len(n.url) > 0 || n.headers[strings.ToLower(amzTargetHeader)] || targetPats
		err = r.RangeStagedRecordings(models.HTTP, RequestKeysOf(input.method, path, target, loose), try)
	} else {
		for _, m := range stagedOf(mockDb) {
			if !try(m) {
				break
			}
		}
	}
	if placeErr != nil {
		return nil, placeErr
	}
	return found, err
}

// elsewhereCounts is which recordings exactlyElsewhere reads for a call the
// learn step would pair with a recording, the open test's own or not. Paired
// with the pool's (between tests, or in a test), every one. Paired with the
// open test's own, those recorded before the test's recorded window began
// (an earlier test's, the test before's late call): keploy test sends a
// test's request only once the test before's view ended, so a call in a test
// that is exactly a later test's recording is as likely a value that drifted
// onto it (an off-by-one counter) as an early call, and keeps its pairing
// with the test's own. Where the window is not known (no recorded windows, a
// store that does not tell), every one: it fails closed. This holds in
// recorded order only: keploy replay's mock-consistency retry cycles
// (RetryPassing) run test-1 again after test-N, where a late call of test-N
// read in test-1 would keep its pairing with test-1's own, so the learn step
// ends for those cycles (integrations.LearnEnded) and decides none of their
// requests. So it does for the deferred streaming pass of a set whose
// streaming test case was recorded before a test case that ran ahead of it.
func elsewhereCounts(own bool, windows integrations.TestWindows) func(*models.Mock) bool {
	every := func(*models.Mock) bool { return true }
	o, ok := windows.(integrations.RecordedTests)
	if !own || !ok {
		return every
	}
	return func(x *models.Mock) bool {
		before, known := o.BeforeTestWindow(x.Spec.ReqTimestampMock)
		return before || !known
	}
}

// variablePlaces is the leaf paths (learn.VariableLeafPath) of m's
// variables' request places, each bind and use (models.MockVariable): where
// a call of m holds a value the application makes anew each run. A word of a
// field names the field's leaf, the whole of which is then excused. err
// names a place keploy cannot read.
func variablePlaces(m *models.Mock) (map[string]bool, error) {
	names := make([]string, 0, len(m.Spec.Variables))
	for name := range m.Spec.Variables {
		names = append(names, name)
	}
	sort.Strings(names)
	at := map[string]bool{}
	for _, name := range names {
		v := m.Spec.Variables[name]
		places := append(make([]string, 0, 1+len(v.Use)), v.Use...)
		if v.Bind != "" {
			places = append(places, v.Bind)
		}
		for _, p := range places {
			path, ok := learn.VariableLeafPath(m, p)
			if !ok {
				return nil, &unreadPlace{mock: m.Name, variable: name, place: p}
			}
			at[path] = true
		}
	}
	return at, nil
}

// unreadPlace is a variable's request place keploy cannot read
// (variablePlaces): the recording, the variable, the place as written.
type unreadPlace struct{ mock, variable, place string }

func (e *unreadPlace) Error() string {
	return fmt.Sprintf("the recording %s declares its variable %s at %q, a place keploy cannot read", e.mock, e.variable, e.place)
}

// placeWarning is a recording, of the staging epoch, whose unreadable
// variable place (unreadPlace) the learn step warned of: once per recording
// and staging, however many calls of its operation miss on it. Mock names
// repeat across test sets, hence the staging.
type placeWarning struct {
	epoch uint64
	mock  string
}

// excusedAt excuses what Known does and, at the leaf paths at, any value,
// type or presence.
type excusedAt struct {
	learn.Known
	at map[string]bool
}

func (k excusedAt) Excused(l learn.Leaf) (bool, bool) {
	return k.ExcusedPair(l, l, true, true)
}

// ExcusedPair implements learn.PairKnown, as Known reads the pair.
func (k excusedAt) ExcusedPair(rec, live learn.Leaf, inRec, inLive bool) (bool, bool) {
	ref := rec
	if !inRec {
		ref = live
	}
	if k.at[ref.Path] {
		return true, false
	}
	return learn.ExcusedLeaf(k.Known, rec, live, inRec, inLive)
}

// elsewhereWhy is what the learn step says of a call that is exactly x, a
// recording its scope did not offer (exactlyElsewhere), where it would have
// paired the call with m: read where (learnRound.where), and the recorded
// test whose window x lies in, where the store tells it
// (integrations.RecordedTests).
func elsewhereWhy(x, m *models.Mock, where string, windows integrations.TestWindows) string {
	made := "a recording of the test set that is not offered where this call was made"
	if w, ok := windows.(integrations.RecordedTests); ok {
		if test := w.RecordedTestAt(x.Spec.ReqTimestampMock); test != "" {
			made = "which keploy recorded in " + test + "'s window"
		}
	}
	exactly := x.Name
	if hasVariables(x) {
		exactly += " (but for its variables: values the application makes anew each run)"
	}
	return "keploy record's full round read this request " + where + ", and it is exactly " + exactly + ", " + made +
		": keploy reads it as that recording's call made outside where it was recorded (a test's late or early call), not as a changed call of " + m.Name +
		", so it learns nothing onto " + m.Name + " from it"
}

// elsewhereSteps, unreadSteps and placeSteps are the next steps of a call
// exactly a recording made elsewhere, of one keploy could not tell for a
// recording it cannot read back, and for one whose variable place it cannot
// read (in place of the mismatch report's default, which speaks of a request
// that changed).
const (
	elsewhereSteps = "If the application makes this call after its test's response or before the next test's request, make the test, or the application's readiness, wait for it, then record again; if a value only happens to equal that recording's, record again so keploy sees it change."
	unreadSteps    = "This is keploy failing to read its own recordings, not a change of the request: fix what the agent's log names, then run again."
	placeSteps     = "This is a recording keploy cannot read, not a change of the request: correct or remove the variable named above in the test set's mocks.yaml, or record again, then run again."
)

// learnPass is the instant a pass of the learn step read the store at: the
// store's revision, and, read from one snapshot of the round, the round's
// staging, generation and take log's length.
type learnPass struct {
	rev   uint64
	round integrations.RoundAt
}

// learnRead is what a pass of the learn step reads (readLearnPass): the
// request's scope, the learn tracker's test (its number, its earlier places,
// what was served in it and before it), where the store places a recording
// among the recorded tests (windows), and the store a claim of this pass
// takes from (claimDb): one checked against the snapshot the pass read.
type learnRead struct {
	sc             scope
	test           uint64
	earlier        []learn.Earlier
	served, before []*models.Mock
	// set and order are F's serving of the running set as the read saw it
	// (learn.Placed): the places of the offset rule alone (givenEarlier).
	set   []*models.Mock
	order learn.Order
	// open: a test was open (learn.Placed.Open), read with test.
	open bool
	// round is the round the pass read (learnRound): what a call's later
	// passes are held to.
	round learnRound
	// awaiting: the running test still awaits its test case's request
	// (learn.Tracker.Places), and the pass learns nothing from its places.
	awaiting bool
	windows  integrations.TestWindows
	claimDb  integrations.MockMemDb
	at       learnPass
	// call is where the call was made, as this pass read it: the
	// snapshot's round (RoundSnapshot.CallRound), the call's mark from its
	// first pass on, and from a pass it caught up with (learnMatchIn). A
	// store that reads no round in one snapshot gives none (the zero
	// CallRound), and its misses name no recording made elsewhere.
	call integrations.CallRound
}

// readLearnPass reads a pass of the learn step. From a store that reads its
// round in one snapshot (integrations.RoundReader, under exact serving), it
// is that one read: the scope, whose each recording is, the tracker's test
// and what the test's own answered, of one instant, and a claim is taken
// only while the round is still at it (integrations.WithinRound). From any
// other store, the reads one after another: the scope first, then the
// tracker. Those two reads are not one instant: a store tells the tracker of
// a consume once it went through (MockManager.observeServed), so a mock a
// concurrent call is consuming as they run can be in neither. The agent
// serves every proven replay under exact serving, from before it stages a
// mock, so no replay reads this way. From a snapshot it reads the pass's mark
// too (learnRead.call): the call's, of its first pass and of a pass whose
// round the call caught up with (learnMatchIn).
func (h *HTTP) readLearnPass(mockDb integrations.MockMemDb, tracker *learn.Tracker, live httpParts, liveShape learn.Shape, n learnNoise, pool bool) (learnRead, error) {
	rev := storeRevision(mockDb)
	if snap, ok := integrations.SnapshotRound(mockDb, integrations.RoundQuery{Tracker: tracker}); ok {
		r := learnRead{
			sc:       h.learnScopeIn(snap, live, liveShape, n, pool),
			test:     snap.Learn.Number,
			earlier:  snap.Learn.Earlier,
			served:   snap.Learn.Served,
			before:   snap.Learn.Before,
			set:      snap.Learn.Set,
			order:    snap.Learn.Order,
			awaiting: snap.Learn.Awaiting,
			open:     snap.Learn.Open,
			windows:  snap,
			claimDb:  integrations.WithinRound(mockDb, snap.At),
			at:       learnPass{rev: rev, round: snap.At},
		}
		r.round = learnRound{read: true, open: r.open, test: r.test, snap: true,
			agrees:  snap.Phase == integrations.RoundInTest || snap.Phase == integrations.RoundBetween,
			epoch:   snap.At.Epoch,
			viewGen: snap.ViewGen(),
			view:    snap.Test,
			noOne:   snap.NoOneRound(),
			ahead:   snap.TrackerAhead(),
			alone:   snap.ViewAlone(),
		}
		r.call = snap.CallRound()
		return r, nil
	}
	sc, err := h.learnScope(mockDb, tracker, live, liveShape, n, pool)
	if err != nil {
		return learnRead{}, err
	}
	r := learnRead{sc: sc, claimDb: mockDb, at: learnPass{rev: rev}}
	p := tracker.Placed()
	r.test, r.earlier, r.served, r.before, r.awaiting, r.set, r.order = p.Test, p.Earlier, p.Served, p.Before, p.Awaiting, p.Set, p.Order
	r.open = p.Open
	r.round = learnRound{read: true, open: r.open, test: r.test}
	r.windows, _ = mockDb.(integrations.TestWindows)
	return r, nil
}

// storeRevision is the mock store's revision (MockManager.Revision: it moves
// with every change a parser can see, a consume, a staging, a view's open),
// zero for a store that keeps none.
func storeRevision(mockDb integrations.MockMemDb) uint64 {
	if r, ok := mockDb.(interface{ Revision() uint64 }); ok {
		return r.Revision()
	}
	return 0
}

// pairing is what the learn step learned on a paired mock: its noise, its
// variables (an echo included), the variables of the test bound at an earlier
// mock that it uses (binds, by that mock), and each variable's value in this
// call, for its answer.
type pairing struct {
	noise map[string][]string
	// clocks are the places learned as a read of the app's clock, plain or
	// plus a constant offset (learn.Learned.Clock): still compared, at a
	// replay, against the call's window on the app's clock, so never noise.
	clocks       map[string]models.ClockOffset
	vars         models.MockVariables
	binds        map[string]models.MockVariables
	values       map[string]variables.Binding
	backfillHost string
}

// newPairing is a pairing that learned nothing yet.
func newPairing() pairing {
	return pairing{noise: map[string][]string{}, vars: models.MockVariables{}, binds: map[string]models.MockVariables{}, values: map[string]variables.Binding{}}
}

// learnPlan turns what Classify learned about mock m (paired as rec; own: one
// of the test's own mocks) into what is written onto the recording, or says
// why the request cannot be answered (request_changed). A value never
// becomes noise when it flowed from an earlier place of the test (a
// variable) or comes back in the answer (an echo): when keploy cannot follow
// it as a variable, the request is refused instead.
//
//   - A variable is bound at its earlier place, a request place of one of
//     the test's own HTTP mocks F served, which held the value whole, and is
//     used here: it holds when the live value here is the one F saw there.
//     A client test's request (learn.Place.Client) is such a place: the
//     bind is its test case's ("test case <name>" in binds), which record's
//     full round writes on the test's mappings entry, and each replay binds
//     from the request that pairs with the test case.
//   - An echo is a variable of this call alone (echo: true), bound here and
//     answered where the recorded answer holds the value whole. Leaves of
//     this call that drifted from the same recorded value are one variable.
//   - A value the test case's request gave (given: its template keys, which
//     keploy test binds for the test, #4789), or the test gave keploy (a
//     given, models.GivenPrefix), is that key's variable, used here under the
//     key's name with no bind, whatever else Classify found: the test case is
//     earlier than any call it makes. Its name is the key's alone in the
//     test: no other variable takes it. A given's says why (learn.GivenWhy).
func learnPlan(tracker *learn.Tracker, test uint64, m *models.Mock, rec learn.Shape, own bool, learned []learn.Learned, earlier []learn.Earlier, given []variables.Binding) (pairing, string) {
	return learnPlanWith(tracker, test, m, rec, own, learned, earlier, given, false)
}

func learnPlanWith(tracker *learn.Tracker, test uint64, m *models.Mock, rec learn.Shape, own bool, learned []learn.Learned, earlier []learn.Earlier, given []variables.Binding, dryRun bool) (pairing, string) {
	p := newPairing()
	jsonReq := rec.Fixed["body"] == "json"
	reserved := make(map[string]bool, len(given))
	for _, g := range given {
		reserved[g.Name] = true
	}
	var dryNames map[string]string
	var dryTaken map[string]bool
	if dryRun {
		dryNames = map[string]string{}
		dryTaken = map[string]bool{}
	}
	namePlace := func(named learn.Place) (string, bool) {
		if !dryRun {
			return tracker.PlaceName(test, named, reserved)
		}
		key := "t\x00" + named.Mock + "\x00" + named.Var
		if named.Run {
			key = "r\x00" + named.Mock + "\x00" + named.Var
		}
		if name, ok := dryNames[key]; ok {
			return name, true
		}
		name, ok := tracker.PeekPlaceName(test, named, reserved, dryTaken)
		if !ok {
			return "", false
		}
		dryNames[key], dryTaken[name] = name, true
		return name, true
	}
	nameOwn := func(mockName, place string) (string, bool) {
		if !dryRun {
			return tracker.Name(test, mockName, place, reserved)
		}
		key := "t\x00" + mockName + "\x00" + place
		if name, ok := dryNames[key]; ok {
			return name, true
		}
		name, ok := tracker.PeekName(test, mockName, place, reserved, dryTaken)
		if !ok {
			return "", false
		}
		dryNames[key], dryTaken[name] = name, true
		return name, true
	}
	answers := func(l learn.Learned, from []learn.Leaf) []string {
		var out []string
		for _, a := range from {
			if !learn.WholeEcho(l.Recorded, a) {
				continue
			}
			if place, ok := learn.VarPlace(a, true); ok {
				out = append(out, place)
			}
		}
		return out
	}
	echoed := map[string]string{} // recorded value -> its echo variable
	for _, l := range learned {
		r := l.Recorded
		if g, ok := givenFor(r, l.Live, given); ok {
			// The test case gave this value: a use of its key, no bind.
			place, placeable := learn.VarPlace(r, jsonReq)
			switch {
			case !placeable:
				return p, r.Path + " carries " + learn.GivenNamed(g.Name) + " at a place keploy cannot follow a variable to (a form or multipart field)"
			case !own:
				return p, r.Path + " carries " + learn.GivenNamed(g.Name) + ", and only a test's own calls carry its variables"
			}
			v := p.vars[g.Name]
			v.Recorded, v.Use = g.Recorded, appendNew(v.Use, place)
			v.Answer = appendNew(v.Answer, answers(l, respLeavesOf(m))...)
			if models.IsGivenVariable(g.Name) {
				// A value the test gave says where, and how to undo it.
				v.Why = learn.GivenWhy(g.Name, g.Place, g.Recorded, g.Value)
			}
			p.vars[g.Name] = v
			p.values[g.Name] = g
			continue
		}
		if o, ok := l.Clock(); ok {
			// A read of the app's clock (a noise leaf that is one whole, or
			// one plus a constant offset) stays compared: a replay checks it
			// is a read made in its call's window (learn.CheckClockRead).
			if p.clocks == nil {
				p.clocks = map[string]models.ClockOffset{}
			}
			p.clocks[r.Path] = o
			continue
		}
		switch l.Kind {
		case learn.KindNoise:
			p.noise[r.Path] = []string{}

		case learn.KindVariable:
			from := l.From
			// A place that held the value whole binds at its variable
			// place; one that held it inside a JWT claim, at the claim's
			// word (learn.Place.Claim), and its live value is that word.
			bindAt, bindLive, bindable := from.BindAt()
			switch {
			case from.Given && from.Gave:
				// A value made from one the test gave keploy
				// (learn.Earlier.Gave): keploy follows a given only whole.
				// One that was the given whole when recorded, but not
				// what the test gave in record's full round (givenFor), is
				// a given the application did not pass on there.
				why := learn.GivenDerivedWhy(r.Path, from.Path, givenSource(given, from.Path))
				if from.Whole {
					why = learn.GivenNotPassedOnWhy(r.Path, from.Path, givenSource(given, from.Path))
				}
				if l.Why != "" {
					why += "; " + l.Why
				}
				return p, why
			case from.Given && !from.Client:
				// The request keploy test sent (learn.Earlier.Given): what
				// the application was given, which no variable binds at.
				// A client test's request (from.Client) is the test's own
				// first place: its test case binds the variable there,
				// below, as an earlier call of the test does.
				why := r.Path + " carries a value the test case's own request holds (" + from.Mock + " at " + from.Path + "), which keploy cannot follow into a call yet"
				if l.Why != "" {
					why += "; " + l.Why
				}
				return p, why
			case from.Side == "" && from.SetAside:
				// The search found the recorded value there, and F gave the
				// application nothing there that holds the value the call
				// carries now: no source, and no binding gap. l.Why says
				// keploy cannot name the source.
				return p, r.Path + " carries a value keploy cannot name a source of: " + l.Why
			case from.Side == "":
				why := r.Path + " carries a value the test's recording holds earlier (in " + from.Mock + "), where keploy cannot bind it yet: a call of another protocol, or inside its payload"
				if l.Why != "" {
					why += "; " + l.Why
				}
				return p, why
			case from.Side != learn.Request:
				why := r.Path + " carries a value " + from.Mock + " answered earlier in the test at " + from.Path + ", which keploy cannot follow from an answer"
				if l.Why != "" {
					why += "; " + l.Why
				}
				return p, why
			case !bindable:
				why := r.Path + " carries a value " + from.Mock + " sent " + learn.SentWhere(from) + " at " + from.Path + ", inside a longer value or at a place keploy cannot bind it"
				// Inside a JWT claim, the refusal names the claim, and why
				// it is no place: a call's request, or a client test's whose
				// token in this run holds the value at no place of it.
				if claim := learn.ClaimRefused(from.Mock, from.Path, sentText(earlier, from.Mock, from.Path), from.Live, r.Value, from.Client); claim != "" {
					why = r.Path + " carries a value " + from.Mock + " sent " + learn.SentWhere(from) + " " + strings.TrimPrefix(claim, from.Mock+" sent this value ")
				} else if from.UnbindableWhy != "" {
					why = r.Path + " carries a value " + from.Mock + " sent " + learn.SentWhere(from) + " at " + from.Path + ", which keploy cannot bind (" + from.UnbindableWhy + ")"
				}
				if l.Why != "" {
					why += "; " + l.Why
				}
				return p, why
			case !own || !from.Client && !from.CallBinds():
				// A value the run made, sent by the set's start-up or an
				// earlier test's own call (from.Run), is the run's variable:
				// bound there, used here, ; without
				// it only a test's own calls carry its variables.
				return p, r.Path + " carries a value " + from.Mock + " sent " + learn.SentWhere(from) + ", and only a test's own calls carry its variables"
			}
			use, ok := learn.VarPlace(r, jsonReq)
			if !ok {
				return p, r.Path + " carries a value " + from.Mock + " sent " + learn.SentWhere(from) + ", at a place keploy cannot follow a variable to (a form or multipart field)"
			}
			// u is what the variable is at r, recorded and as F saw it: r
			// whole, a token inside r located by from.UseSteps (every
			// surrounding byte identical), or, bound at a word of a client
			// test's request (learn.Place.Word), r's one changed word
			// (learn.ChangedWord), used at that word where r is longer than
			// it. A replay reads a token or word only of a string.
			u, uLive := r, l.Live.Value
			if from.UseSteps != "" {
				if r.Type != learn.String {
					return p, r.Path + " carries a token " + from.Mock + " sent " + learn.SentWhere(from) + " at " + bindAt + ", inside a value that is no string, which a replay reads no token of"
				}
				at, err := variables.ParseAddress(use + from.UseSteps)
				if err != nil {
					return p, r.Path + " carries a token " + from.Mock + " sent " + learn.SentWhere(from) + " at " + bindAt + ", at a place keploy cannot follow a variable to"
				}
				var okRec, okLive bool
				u.Value, okRec = at.WordOf(r.Value)
				uLive, okLive = at.WordOf(l.Live.Value)
				if !okRec || !okLive {
					return p, r.Path + " carries a token " + from.Mock + " sent " + learn.SentWhere(from) + " at " + bindAt + ", which keploy cannot read back at " + at.String()
				}
				use = at.String()
			} else if from.Word != "" {
				pl, _ := variables.Parse(use)
				k, _ := learn.ChangedWord(r.Value, l.Live.Value)
				at := variables.Address{Place: pl, Word: k}
				u.Value, _ = at.WordOf(r.Value)
				uLive, _ = at.WordOf(l.Live.Value)
				if u.Value != r.Value {
					if r.Type != learn.String {
						return p, r.Path + " carries a word " + from.Mock + " sent " + learn.SentWhere(from) + " at " + bindAt + ", inside a value that is no string, which a replay reads no word of"
					}
					use = at.String()
				}
			}
			if !variables.SameValue(bindLive, uLive, u.Type == learn.Number) {
				// The run's place (from.Run) is an earlier test's call or
				// the set's start-up's, never this test's: the refusal
				// names whose it is.
				held := r.Path + " does not hold the value the test sent at " + bindAt + " of " + from.Mock + ", which it held when recorded"
				if from.Run {
					held = r.Path + " does not hold the value " + from.Mock + ", " + learn.RunCallWhose(from) + ", sent at " + bindAt + ", which it held when recorded"
				}
				if l.ByForm != nil {
					// A time whose bind does not hold in round F: two reads
					// of the clock that fell in one second when recorded,
					// no copy. The time default checks it by its form alone
					// (learn.BoundTimeLearned).
					o := *l.ByForm
					o.Why += ": " + held
					if p.clocks == nil {
						p.clocks = map[string]models.ClockOffset{}
					}
					p.clocks[r.Path] = o
					continue
				}
				return p, held
			}
			// A claim's word, or a word of a client test's request, is its
			// own variable: named by the place it binds at, never as the
			// leaf whole.
			named := from
			named.Var = bindAt
			name, ok := namePlace(named)
			if !ok {
				return p, "the test ended before " + r.Path + " was learned"
			}
			v := p.vars[name]
			lu := l
			lu.Recorded = u
			v.Recorded, v.Use = u.Value, appendNew(v.Use, use)
			v.Answer = appendNew(v.Answer, answers(lu, respLeavesOf(m))...)
			if l.ByForm != nil && !learn.AnsweredWhole(earlier, from.Mock, r) {
				// A time the application stamped, whose bind holds in round
				// F: a replay checks the bind, and where it does not hold
				// (two reads of the clock that fell in one second here, in
				// two there) the time default checks it by its form alone
				// (models.MockVariable.ByForm). One the bound call answered
				// whole, at any leaf, may be a copy of that answer: checked
				// exactly (learn.AnsweredWhole).
				if v.ByForm == nil {
					v.ByForm = map[string]models.ClockOffset{}
				}
				v.ByForm[use] = *l.ByForm
			}
			p.vars[name] = v
			b := p.binds[from.Mock]
			if b == nil {
				b = models.MockVariables{}
				p.binds[from.Mock] = b
			}
			bv := b[name]
			bv.Recorded, bv.Bind = u.Value, bindAt
			// F's clock evidence, read where the variable is bound: a clock
			// read that moved by the lead there may share its live value with
			// another one read in the same second in a replay
			// (models.MockVariable.Clock). None in keploy mock's client
			// tests, where the lead shows no read of the app's clock
			// (learn.DriftCache.ClockReads).
			bv.Clock = tracker.Drifts().ClockReads(u.Value, bindLive)
			bv.Answer = appendNew(bv.Answer, earlierAnswers(earlier, from.Mock, u)...)
			b[name] = bv
			p.values[name] = variables.Binding{Name: name, Value: bindLive, Recorded: u.Value, Mock: from.Mock, Place: bindAt}

		case learn.KindUnaccounted:
			return p, r.Path + " changed, and " + l.Why

		case learn.KindEcho:
			place, ok := learn.VarPlace(r, jsonReq)
			if !ok {
				return p, r.Path + " is echoed in the answer, at a place keploy cannot bind it (a form or multipart field)"
			}
			at := answers(l, l.Echo)
			if len(at) == 0 {
				// Echoes names every place the answer holds it; none is
				// one keploy can answer with this run's value.
				if e := l.Echo[0]; e.Type != learn.Keys && (learn.WholeEcho(r, e) || e.Unnamed && e.Value == r.Value) {
					return p, r.Path + " is echoed in the answer whole only at " + l.Echo[0].Path + ", a place keploy cannot answer with this run's value"
				}
				return p, r.Path + " is echoed in the answer only inside a longer value, in another form or at a key (" + l.Echo[0].Path + "), which keploy cannot answer with this run's value"
			}
			if name, ok := echoed[r.Value]; ok {
				// One recorded value is one variable only while the call
				// sends one value for it.
				if !variables.SameValue(p.values[name].Value, l.Live.Value, r.Type == learn.Number) {
					return p, r.Path + " and " + p.values[name].Place + " held one value when recorded and two now, so they are not one value the answer echoes"
				}
				v := p.vars[name]
				v.Use = appendNew(v.Use, place)
				if v.Why == "" && l.Why != "" {
					v.Why = l.Why
				}
				p.vars[name] = v
				continue
			}
			name, ok := nameOwn(m.Name, place)
			if !ok {
				return p, "the test ended before " + r.Path + " was learned"
			}
			echoed[r.Value] = name
			p.vars[name] = models.MockVariable{Recorded: r.Value, Bind: place, Answer: at, Echo: true, Why: l.Why}
			p.values[name] = variables.Binding{Name: name, Value: l.Live.Value, Recorded: r.Value, Mock: m.Name, Place: place}

		default:
			// A kind this replay does not carry (a read of the clock
			// with no read beside it) is refused, never left out of the
			// noise and compared by luck.
			why := l.Why
			if why == "" {
				why = "keploy learned it as " + string(l.Kind) + ", which this replay cannot check"
			}
			return p, r.Path + " changed, and " + why
		}
	}
	return p, ""
}

// hasBoundVarUse reports whether p uses at least one variable bound at an
// earlier place (rather than learning pure noise or echo-only binds).
func hasBoundVarUse(p pairing) bool {
	for _, v := range p.vars {
		if !v.Echo && len(v.Use) > 0 {
			return true
		}
	}
	return false
}

// boundVarUseSignature canonically identifies which earlier source(s) and
// recorded value(s) p binds at its use places. Repeated recordings of the same
// entity across multiple passes produce the same signature so the earliest
// unconsumed recording in recorded order is chosen deterministically, whereas
// two tied candidates binding to different sources produce different signatures
// and fail closed.
func boundVarUseSignature(p pairing) string {
	var parts []string
	for name, v := range p.vars {
		if v.Echo || len(v.Use) == 0 {
			continue
		}
		b := p.values[name]
		uses := slices.Clone(v.Use)
		sort.Strings(uses)
		var sb strings.Builder
		for i, u := range uses {
			if i > 0 {
				sb.WriteByte('\x00')
			}
			sb.WriteString(strconv.Quote(u))
		}
		sb.WriteByte('\x00')
		sb.WriteString(strconv.Quote(b.Mock))
		sb.WriteByte('\x00')
		sb.WriteString(strconv.Quote(b.Place))
		sb.WriteByte('\x00')
		sb.WriteString(strconv.Quote(b.Recorded))
		sb.WriteByte('\x00')
		if b.Given {
			sb.WriteByte('1')
		} else {
			sb.WriteByte('0')
		}
		parts = append(parts, sb.String())
	}
	sort.Strings(parts)
	return strings.Join(parts, "\x01")
}

// givenBindings are the values the running test case's request gave
// (variables.Binding.Given), as keploy test bound them for the test: none
// for a store that keeps no variables.
func givenBindings(mockDb integrations.MockMemDb) []variables.Binding {
	table := variableTable(mockDb)
	if table == nil {
		return nil
	}
	var out []variables.Binding
	for _, b := range table.Snapshot() {
		if b.Given {
			out = append(out, b)
		}
	}
	return out
}

// givenSource is where the test gave the given named name (its binding's
// Place, file:line), "" when the table holds none of that name.
func givenSource(given []variables.Binding, name string) string {
	for _, g := range given {
		if g.Name == name {
			return g.Place
		}
	}
	return ""
}

// givenFor is the given value the drifted leaf carries: the key's value
// when recorded (r) and in this run (live). An equal recorded value alone is
// not the key's (two counters both at 1 when recorded are two values).
func givenFor(r, live learn.Leaf, given []variables.Binding) (variables.Binding, bool) {
	number := r.Type == learn.Number
	for _, g := range given {
		if r.Value != "" && variables.SameValue(g.Recorded, r.Value, number) && variables.SameValue(g.Value, live.Value, number) {
			return g, true
		}
	}
	return variables.Binding{}, false
}

// respLeavesOf are the leaves of m's recorded answer.
func respLeavesOf(m *models.Mock) []learn.Leaf { return respLeaves(m.Spec.HTTPResp) }

// sentText is the text mock's request was sent with at path, as recorded:
// "" where earlier holds no such leaf.
func sentText(earlier []learn.Earlier, mock, path string) string {
	for _, e := range earlier {
		if e.Mock != mock {
			continue
		}
		for _, s := range e.Seen {
			if s.Side == learn.Request && s.Leaf.Path == path {
				return s.Leaf.Value
			}
		}
	}
	return ""
}

// earlierAnswers are the answer places of the earlier mock that hold r's
// recorded value whole: where a variable bound in its request is answered.
func earlierAnswers(earlier []learn.Earlier, mock string, r learn.Leaf) []string {
	var out []string
	for _, e := range earlier {
		if e.Mock != mock {
			continue
		}
		for _, s := range e.Seen {
			if s.Side == learn.Response && s.Place != "" && learn.WholeEcho(r, s.Leaf) {
				out = appendNew(out, s.Place)
			}
		}
	}
	return out
}

// mergeVariables and mergeBinds merge two learned blocks (models).
var (
	mergeVariables = models.MergeVariables
	mergeBinds     = models.MergeBinds
)

// appendNew appends to list each of vs it does not hold yet.
func appendNew(list []string, vs ...string) []string {
	for _, v := range vs {
		dup := false
		for _, have := range list {
			if have == v {
				dup = true
				break
			}
		}
		if !dup {
			list = append(list, v)
		}
	}
	return list
}

// declaredPlan is what a call served exactly as m (rec; own: the test's own)
// learns where keploy.yml's noise excused a field that drifted, read by
// classify (learned, m with its answer read back, the earlier places, and
// why keploy's store could not tell): a variable's use and an echo alone,
// as learnPlan writes them, with m's answer read back for the serve's view.
// Nothing is learned where classify or learnPlan cannot follow one, nor
// where the caller holds a leaf learned so (learnNoise.heldLearned), nor
// noise at a declared field ever: the user's noise excuses it already.
func (h *HTTP) declaredPlan(tracker *learn.Tracker, test uint64, m *models.Mock, rec learn.Shape, own bool, mockDb integrations.MockMemDb, n learnNoise, learned []learn.Learned, answered *models.Mock, earlier []learn.Earlier, why string) (pairing, *models.Mock) {
	if why != "" {
		return pairing{}, nil
	}
	var kept []learn.Learned
	var fields []string
	for _, l := range learned {
		if l.Kind == learn.KindVariable || l.Kind == learn.KindEcho {
			// Its evidence (Learned.Why) ends in the remedy for a field
			// keploy.yml does not declare ("declare it noise in
			// keploy.yml"): this one is declared, so a refusal names
			// why it was refused alone.
			l.Why = ""
			kept = append(kept, l)
			fields = append(fields, l.Recorded.Path)
		}
	}
	if len(kept) == 0 {
		return pairing{}, nil
	}
	refuse := func(why string) (pairing, *models.Mock) {
		h.Logger.Debug("keploy.yml declares these fields noise, so keploy does not compare them, but it cannot follow the value one carries into the answer; the call is served as recorded",
			zap.String("mock", m.Name), zap.Strings("declared", fields), zap.String("why", why))
		return pairing{}, nil
	}
	if why := n.heldLearned(kept); why != "" {
		return refuse(why)
	}
	plan, why := learnPlan(tracker, test, answered, rec, own, kept, earlier, givenBindings(mockDb))
	if why != "" {
		return refuse(why)
	}
	for _, l := range kept {
		h.Logger.Info("learned a field that changed between record and replay",
			zap.String("mock", m.Name), zap.String("field", models.FieldShape(l.Recorded.Path)), zap.String("as", string(l.Kind)),
			zap.String("type", string(l.Recorded.Type)), zap.String("fromMock", l.From.Mock), zap.String("fromField", models.FieldShape(l.From.Path)), zap.Bool("fromSet", l.From.Run))
	}
	return plan, answered
}

// claimLearned serves mock m the learn step paired: its answer holds each of
// the variables it learned with this run's value (renderAnswers), and the
// mock is consumed with what was learned on its state (the noise, its
// variables, and the variables it uses that are bound at earlier mocks), as
// detected noise rides. why says why the answer cannot hold a variable's
// value (nothing is consumed then); claimed is false when another connection
// took m first. owner says which of the scope's mocks are the open test's
// own: one no open test owns (a stated stateful recording of the pool) is
// kept reusable, as the matcher keeps it (ownedKey).
func (h *HTTP) claimLearned(ctx context.Context, m *models.Mock, mockDb integrations.MockMemDb, p pairing, owner func(*models.Mock) bool, written func(*models.Mock) *models.Mock) (served *models.Mock, claimed bool, why string, err error) {
	served, err = withResponse(m)
	if err != nil {
		return nil, false, "", err
	}
	if served, why = h.renderLearned(served, m.Name, p); why != "" {
		return nil, false, why, nil
	}
	if written != nil && written(served) == nil {
		// Asked of the answer rendered, before the take (req.written).
		return nil, false, unwrittenWhy(m), nil
	}
	claimed = h.consumeWith(context.WithValue(ctx, ownedKey{}, owner), m, mockDb, func(spec *models.MockSpec) {
		if len(p.noise) > 0 {
			spec.ReqBodyNoise = mergeReqBodyNoise(spec.ReqBodyNoise, p.noise)
		}
		if len(p.clocks) > 0 {
			spec.Clocks = models.MergeClocks(spec.Clocks, p.clocks)
		}
		// What was learned rides out on the consumed mock's state, never on
		// what the pool serves next: a reused mock stays the recording the
		// learn step pairs again (not one the variable pass alone serves).
		// A reused mock paired again in the round keeps what it learned
		// before too.
		if len(p.vars) > 0 || len(p.binds) > 0 {
			spec.SetLearned(mergeVariables(spec.Learned(), p.vars), mergeBinds(spec.LearnedBinds(), p.binds))
		}
		if p.backfillHost != "" {
			spec.SetLearnedHost(p.backfillHost)
		}
	})
	return served, claimed, "", nil
}

// renderLearned is rec, the recording named name with its answer read back,
// with the answer F serves where the learn step paired it with p: each
// variable p learned holds this call's value (renderAnswers); rec itself
// where p learned none. why says why the answer cannot hold a value. The
// same p renders the same answer from the same recording, so the view of
// the serve (learnedView) is rendered again from them where a rule reads it,
// and keeps none of the answer's text.
func (h *HTTP) renderLearned(rec *models.Mock, name string, p pairing) (*models.Mock, string) {
	if len(p.vars) == 0 {
		return rec, ""
	}
	decls, problem := readDecls(&models.Mock{Name: name, Spec: models.MockSpec{Variables: p.vars}})
	if problem != "" {
		return nil, problem
	}
	// local holds every variable this call answers; the empty table
	// guards renderAnswers' table lookup all the same.
	rendered, vp := h.renderAnswers(rec, &varHit{mock: rec, decls: decls, local: p.values}, &variables.Table{})
	if vp != nil {
		return nil, vp.why
	}
	return rendered, ""
}

// learnedView is how F answered m where the learn step paired it with p
// (renderLearned): the answer as rendered from m's recorded one, read back
// where a rule reads it; none where p rendered none, whose serve gave the
// recorded answer whole.
func (h *HTTP) learnedView(m *models.Mock, p pairing) answerView {
	if len(p.vars) == 0 {
		return answerView{}
	}
	return answerView{
		render: func(rec *models.Mock) (*models.Mock, error) {
			out, why := h.renderLearned(rec, m.Name, p)
			if why != "" {
				return nil, fmt.Errorf("http: render the answer of mock %q as F served it: %s", m.Name, why)
			}
			return out, nil
		},
	}
}

// inRecordedOrder is mocks in the order they were recorded.
func inRecordedOrder(mocks []*models.Mock) []*models.Mock {
	out := append([]*models.Mock(nil), mocks...)
	sort.SliceStable(out, func(i, j int) bool { return recordedFirst(out[i], out[j]) })
	return out
}

// recordedFirst is inRecordedOrder's order: a before b when a was recorded
// first, or at the same instant with the lower number mockdb gave it as it
// wrote it (models.CompareRecordedNumbers), or a name that sorts first.
func recordedFirst(a, b *models.Mock) bool {
	ta, tb := a.Spec.ReqTimestampMock, b.Spec.ReqTimestampMock
	if !ta.Equal(tb) {
		return ta.Before(tb)
	}
	if c := models.CompareRecordedNumbers(a.Name, b.Name); c != 0 {
		return c < 0
	}
	return a.Name < b.Name
}

// servedExchange is the exchange F served from m (paired as rec, recorded
// as rp; the live request live, read as liveShape) as a later request of the
// test reads it: earlierOf, with the header values the comparison excuses
// (withExcused). Its path and query are read without keploy.yml's url noise:
// what a pattern masks is still a value the app sent there, and a later call
// that carries it carries a value that flowed.
//
// recorded is m with its recorded answer (one the agent parked on disk read
// back), or nil to read it back here: read as empty, the values it held would
// be no earlier place of the test. ok is false when it cannot be read back:
// the exchange is then not kept leaf by leaf, and a later request reads m as
// a raw mock (earlierRaw), which learns nothing when it cannot read it
// either. Its payload is m's lazy Raw in dc (earlierOf).
//
// Where F gave the application m's recorded answer whole (answerAsRecorded),
// or the answer av renders from it (a variable the learn step learned, with
// this call's value: learnedView), keploy knows F's view of the exchange: m
// as the application sent in and F answered it (servedView,
// learn.Earlier.View), the view a later call of the set reads m with where
// the request or the answer was not the recorded one (learn.Order.ServedView).
// An answer F gave otherwise states no view: a later call refuses a word a
// value holds now that may stand there (fail closed). A nil in states none.
//
// Of another parser's call (LearnMatch) the answer is the one that parser
// writes for served (req.written), which may differ from it (SQS sets a
// send's digests over the message sent): the exchange holds the answer the
// application read, at its leaves and in its view, never the one the learn
// step handed over.
func (n learnNoise) servedExchange(dc *learn.DriftCache, m, recorded *models.Mock, rec learn.Shape, rp httpParts, liveShape learn.Shape, in *req, live httpParts, served *models.Mock, own bool, av answerView) (learn.Earlier, bool) {
	if recorded == nil {
		var err error
		if recorded, err = withResponse(m); err != nil {
			return learn.Earlier{}, false
		}
	}
	if len(n.url) > 0 {
		unmasked := n
		unmasked.url = nil
		rec, liveShape = unmasked.shape(rp, destOfLearn(live, rp)), unmasked.shape(live, sameDest)
	}
	if in != nil && in.written != nil && served != nil {
		served, av = in.written(served), writtenView(av, in.written)
	}
	e := withExcused(earlierOf(dc, m, recorded, rec, liveShape, served, own), n, live, rp)
	switch {
	case in == nil || served == nil:
	case answerAsRecorded(recorded.Spec.HTTPResp, served.Spec.HTTPResp):
		e.View, e.ViewKey = servedLiveView(m, in)
	case av.render != nil:
		e.View, e.ViewKey = servedView(m, in, av, served.Spec.HTTPResp)
	}
	return e, true
}

// unmaskedShape is live as an exchange served keeps it (servedExchange):
// with no url noise masked, so its URL leaves read as an earlier exchange's.
func (n learnNoise) unmaskedShape(live httpParts) learn.Shape {
	n.url = nil
	return n.shape(live, sameDest)
}

// earlierOf is the exchange F just served from m (own: one of the test's own
// mocks), as a later request of the test reads it: each recorded leaf of its
// request with the live value, and each recorded leaf of its answer with the
// value served, each with its variable place; and m's payload
// (learn.Earlier.Payload), whose answer's places the learn step's offset rule
// reads against another recording's of the call. m is the recording as the
// store keeps it, recorded the same with its answer read back (m itself when
// the agent parked none): the payload is m's lazy Raw in dc (lazyRaw), read
// back where a rule reads it and kept in the set's bounded store, so the
// exchanges a test and its start-up keep do not hold every answer's text.
func earlierOf(dc *learn.DriftCache, m, recorded *models.Mock, rec, live learn.Shape, served *models.Mock, own bool) learn.Earlier {
	e := learn.Earlier{Mock: m.Name, At: m.Spec.ReqTimestampMock, Own: own, Payload: lazyRaw(dc, m, true)}
	m = recorded
	jsonReq := rec.Fixed["body"] == "json"
	for p, r := range rec.Leaves {
		place, _ := learn.VarPlace(r, jsonReq)
		e.Seen = append(e.Seen, learn.Seen{Side: learn.Request, Leaf: r, Live: live.Leaves[p].Value, Place: place})
	}
	// The parts of the request compared whole (a text or XML body, a
	// repeated query parameter, a file part), and its JSON body's object
	// keys, are no leaves, and no place a variable binds at: a later value
	// holding a word of one is accounted against it all the same.
	if k, ok := learn.KeysLeaf("body", rec.Body); ok {
		lk, _ := learn.KeysLeaf("body", live.Body)
		e.Seen = append(e.Seen, learn.Seen{Side: learn.Request, Leaf: k, Live: lk.Value})
	}
	// And the names of its parameters: query parameters, headers, form and
	// multipart fields ("qty[<id>]=1" of a Rails or PHP form).
	if names := paramNames(rec); names != "" {
		e.Seen = append(e.Seen, learn.Seen{Side: learn.Request, Leaf: learn.Leaf{Path: "request{names}", Type: learn.Keys, Value: names, Unnamed: true}, Live: paramNames(live)})
	}
	for _, name := range sortedFixed(rec.Fixed) {
		if r, ok := fixedText(name, rec.Fixed[name]); ok {
			lv, _ := fixedText(name, live.Fixed[name])
			e.Seen = append(e.Seen, learn.Seen{Side: learn.Request, Leaf: learn.Leaf{Path: name, Noise: name, Type: learn.String, Value: r}, Live: lv})
		}
	}
	sent := map[string]string{}
	if served != nil {
		for _, l := range respLeaves(served.Spec.HTTPResp) {
			sent[l.Path] = l.Value
		}
	}
	for _, r := range respLeaves(m.Spec.HTTPResp) {
		// respLeaves names body scalars only of a JSON answer.
		place, _ := learn.VarPlace(r, true)
		// Its Date header, within the span the exchange was recorded in and
		// served as recorded, is its server's clock read as it answered: no
		// value came from it (learn.AnswerStamp).
		stamp := r.Path == "header.date" && sent[r.Path] == r.Value && learn.AnswerStamp(r.Value, m.Spec.ReqTimestampMock, m.Spec.ResTimestampMock)
		e.Seen = append(e.Seen, learn.Seen{Side: learn.Response, Leaf: r, Live: sent[r.Path], Place: place, Stamp: stamp})
	}
	sort.Slice(e.Seen, func(i, j int) bool {
		if e.Seen[i].Side != e.Seen[j].Side {
			return e.Seen[i].Side == learn.Request
		}
		return e.Seen[i].Leaf.Path < e.Seen[j].Leaf.Path
	})
	// F served it as recorded where the application sent the recorded
	// request, every part the learn step reads of it (requestAsRecorded; the
	// headers the comparison excuses are Seen too: withExcused), and F gave
	// it the recorded answer whole (answerAsRecorded): the view a later call of
	// the set reads the recording with (learn.Earlier.AsRecorded,
	// learn.Order.ServedView). Anything else is a view keploy does not
	// state, and fails closed there.
	e.AsRecorded = served != nil && requestAsRecorded(rec, live) && answerAsRecorded(m.Spec.HTTPResp, served.Spec.HTTPResp)
	return e
}

// requestAsRecorded reports whether a request read as live is the one
// recorded as rec, every part its shape reads: its operation key, the parts
// compared whole and each leaf, by path, type and value.
func requestAsRecorded(rec, live learn.Shape) bool {
	if rec.Key != live.Key || !maps.Equal(rec.Fixed, live.Fixed) || len(rec.Leaves) != len(live.Leaves) {
		return false
	}
	for p, r := range rec.Leaves {
		l, ok := live.Leaves[p]
		if !ok || l.Type != r.Type || l.Value != r.Value {
			return false
		}
	}
	return true
}

// answerAsRecorded reports whether the answer F served is the recorded one,
// byte for byte where the application reads it: its status, protocol,
// headers and body, streamed or not. false where either is missing.
func answerAsRecorded(rec, served *models.HTTPResp) bool {
	if rec == nil || served == nil {
		return false
	}
	return rec.StatusCode == served.StatusCode && rec.StatusMessage == served.StatusMessage &&
		rec.ProtoMajor == served.ProtoMajor && rec.ProtoMinor == served.ProtoMinor &&
		maps.Equal(rec.Header, served.Header) && rec.Body == served.Body &&
		rec.BodyUndecoded == served.BodyUndecoded && bytes.Equal(rec.BodyRaw, served.BodyRaw) && rec.Binary == served.Binary &&
		rec.BodySkipped == served.BodySkipped && rec.BodySize == served.BodySize &&
		reflect.DeepEqual(rec.StreamBody, served.StreamBody)
}

// paramNames are the names of a request's parameters, as its shape reads
// them, one per line in order: its query parameters, its headers (those it
// compares), and its form or multipart fields and file parts.
func paramNames(s learn.Shape) string {
	names := map[string]bool{}
	body := s.Fixed["body"] == "form" || s.Fixed["body"] == "multipart"
	add := func(path string) {
		if n, ok := strings.CutPrefix(path, "url.query."); ok {
			names[n] = true
		} else if n, ok := strings.CutPrefix(path, "header."); ok {
			names[n] = true
		} else if n, ok := strings.CutPrefix(path, "body."); ok && body {
			names[n] = true
		}
	}
	for p := range s.Leaves {
		add(p)
	}
	for p := range s.Fixed {
		add(p)
	}
	list := make([]string, 0, len(names))
	for n := range names {
		list = append(list, n)
	}
	sort.Strings(list)
	return strings.Join(list, "\n")
}

// sortedFixed are the names of a shape's fixed parts, in order.
func sortedFixed(fixed map[string]string) []string {
	out := make([]string, 0, len(fixed))
	for k := range fixed {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// fixedText is the text a fixed part of a request's shape (shape) carries,
// and whether it carries one the app may have made: a body read as text, a
// repeated query parameter's values, a file part's name and bytes; not the
// media type or how the body was read.
func fixedText(name, v string) (string, bool) {
	switch {
	case name == "body":
		if t, ok := strings.CutPrefix(v, "text "); ok {
			return t, true
		}
		return "", false
	case strings.HasPrefix(name, "url.query."):
		return strings.ReplaceAll(v, "\x00", "\n"), true
	case strings.HasPrefix(name, "body."):
		if t, ok := strings.CutPrefix(v, "file "); ok {
			return strings.Replace(t, "\x00", "\n", 1), true
		}
	}
	return "", false
}

// withExcused adds to an exchange F served the header values its comparison
// excuses (the static list, keploy.yml's header noise): never compared, they
// are still places a value the app made can be sent first (a request id it
// mints and carries on), and a later call that carries it uses it.
func withExcused(e learn.Earlier, n learnNoise, live, rec httpParts) learn.Earlier {
	for k, v := range rec.header {
		if !n.headers[k] || !n.ownHeaders[k] {
			// Not excused, or keploy.yml's: the shape reads that header
			// as a leaf (earlierOf), and a place is named once.
			continue
		}
		lv, ok := live.header[k]
		if !ok {
			continue
		}
		path := "header." + k
		place, _ := learn.VarPlace(learn.Leaf{Path: path}, false)
		e.Seen = append(e.Seen, learn.Seen{Side: learn.Request, Leaf: learn.Leaf{Path: path, Noise: path, Type: learn.String, Value: v}, Live: lv, Place: place})
	}
	// The request's places first, as earlierOf orders them.
	sort.SliceStable(e.Seen, func(i, j int) bool {
		if e.Seen[i].Side != e.Seen[j].Side {
			return e.Seen[i].Side == learn.Request
		}
		return e.Seen[i].Leaf.Path < e.Seen[j].Leaf.Path
	})
	return e
}

// learnedMatch serves, outside record's full round, a
// request whose first exact match, modulo what is known, carries noise the
// learn step learned: the replays after F honour what F learned, in every
// part of the request (its path, query, headers and body). The test's own
// mocks come first, in recorded order, as in F; a request recorded several
// times answers with each recorded answer in turn (cursorPick). A request
// whose first exact match learned nothing, or that matches none, goes on to
// the matcher as before, and so does every recording that declares
// variables: the matcher's variable pass serves it (variables.go).
func (h *HTTP) learnedMatch(ctx context.Context, input *req, mockDb integrations.MockMemDb, n learnNoise, opts models.OutgoingOptions) (*models.Mock, error) {
	return h.learnedMatchOf(ctx, input, mockDb, mockDb, n, opts)
}

// learnedMatchOf is learnedMatch reading mockDb, held to the call from base
// (integrations.HoldToRound), or base itself: the learn step's index of a
// staging generation is kept for base, which every call's held store shares
// the reads of while its staging is the call's (learnIndexes.of).
func (h *HTTP) learnedMatchOf(ctx context.Context, input *req, mockDb, base integrations.MockMemDb, n learnNoise, opts models.OutgoingOptions) (*models.Mock, error) {
	live := liveParts(ctx, input)
	n = n.withAbsentSources(mockDb).withCall(ctx, live)
	var liveShape learn.Shape
	var liveShapeComputed bool
	liveShapeFn := func() learn.Shape {
		if !liveShapeComputed {
			liveShape = n.shape(live, sameDest)
			liveShapeComputed = true
		}
		return liveShape
	}
	// reread: a claim of the pass before failed (another call took the
	// recording first): the call reads the store itself from then on, so a
	// recording the index still lists and the store no longer hands out is
	// never chosen again.
	reread := false
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		group, owner, err := h.learnedGroupOfLazy(ctx, base, mockDb, learn.TrackerFrom(ctx), live, liveShapeFn, n, reread)
		if err != nil {
			return nil, nil
		}
		if len(group) == 0 {
			return nil, nil
		}
		if hasURLRedaction() {
			// Enforce raw %2F segment boundaries (liveParts/recordedParts use
			// decoded Path), literal-over-redacted specificity tiering, and
			// fail-closed ambiguity before serving any learned recording.
			liveEscaped := input.url.EscapedPath()
			if hasEncodedSlash(liveEscaped) || slices.ContainsFunc(group, func(m *models.Mock) bool {
				return m != nil && m.Spec.HTTPReq != nil && hasEncodedSlash(rawURLPathOnly(m.Spec.HTTPReq.URL))
			}) {
				filtered := group[:0:0]
				for _, m := range group {
					if m == nil || m.Spec.HTTPReq == nil {
						continue
					}
					recRaw := rawURLPathOnly(m.Spec.HTTPReq.URL)
					if (hasEncodedSlash(liveEscaped) || hasEncodedSlash(recRaw)) && recRaw != liveEscaped {
						_, rDec, rOK := decodedURLPathSegments(recRaw)
						_, lDec, lOK := decodedURLPathSegments(liveEscaped)
						if !rOK || !lOK || len(rDec) != len(lDec) {
							continue
						}
						segOffset := 0
						if len(rDec) > 0 && rDec[0] == "" {
							segOffset = 1
						}
						ok := true
						for i := range rDec {
							if rDec[i] == lDec[i] {
								continue
							}
							if len(n.url) > 0 && maskURLNoise(rDec[i], n.url) == maskURLNoise(lDec[i], n.url) {
								continue
							}
							if redactedURLValueMatches(m.Noise, URLRedactionSite{Kind: URLRedactionPathSegment}, rDec[i], lDec[i]) {
								continue
							}
							if i >= segOffset && len(m.Spec.ReqBodyNoise) > 0 {
								if _, noisy := m.Spec.ReqBodyNoise["url.path."+strconv.Itoa(i-segOffset)]; noisy {
									continue
								}
							}
							ok = false
							break
						}
						if !ok {
							continue
						}
					}
					filtered = append(filtered, m)
				}
				group = filtered
				if len(group) == 0 {
					return nil, nil
				}
			}
			var minSlots int
			group, minSlots = preferFewerRedactedURLFits(input, group, n.url)
			if minSlots > 0 {
				// If an unspent variable-declaring mock (excluded from
				// learnedGroupOf) has strictly fewer redacted URL slots, yield
				// to matchServing so variableStage decides the call before
				// failing closed on ambiguity among higher-slot learned mocks.
				var varPool []*models.Mock
				if pt, pErr := mockDb.GetPerTestMocksInWindow(); pErr == nil {
					varPool = append(varPool, pt...)
				}
				//nolint:staticcheck // SA1019: union of startup + session is the intended reusable pool.
				if sess, sErr := mockDb.GetSessionMocks(); sErr == nil {
					varPool = append(varPool, sess...)
				}
				for _, vm := range integrations.WithoutSpent(mockDb, filterHTTPPrimary(varPool)) {
					if hasVariables(vm) && vm.Spec.HTTPReq != nil && string(vm.Spec.HTTPReq.Method) == input.method && httpURLRedactedSlots(input, vm, n.url) < minSlots {
						return nil, nil
					}
				}
				if ambiguousRedactedURLFits(input, group, n.url, minSlots) {
					return nil, errAmbiguousRedactedURL
				}
			}
		}
		hit := group[0]
		if len(hit.Spec.ReqBodyNoise) == 0 {
			return nil, nil
		}
		var picked *models.Mock
		var commit func()
		var answered *answeredSequence
		if _, exact := integrations.SequenceViewOf(mockDb); exact {
			picked, commit, answered = h.cursorPick(hit, group, owner, mockDb, !opts.DisableStatefulMocks)
		} else {
			if learn.TrackerFrom(ctx) == nil {
				if o, ok := mockDb.(integrations.TestOwner); ok {
					owner = o.OwnedByOpenTest
				}
			}
			picked, commit, answered = h.strictCursorPick(group, owner, mockDb, !opts.DisableStatefulMocks, nil)
		}
		if answered != nil {
			// Each recording the walk holds has answered: the strict pass
			// decides the call, and misses it the same way.
			return nil, nil
		}
		if !sigV4PartsHold(recordedParts(picked), live) {
			// Noise learned on a SigV4 Authorization is its signature's:
			// the strict matcher compares the rest by its parts (founder
			// decision 25), so this call is its to decide.
			return nil, nil
		}
		served, claimed, err := h.claim(context.WithValue(ctx, ownedKey{}, owner), picked, mockDb)
		if err != nil {
			return nil, err
		}
		if claimed {
			if commit != nil {
				commit()
			}
			n.recordExcusedAbsentHeaders(ctx, served, input)
			return served, nil
		}
		reread = true
	}
}

// sigV4Why is why the learn step refuses to learn noise onto a recorded AWS
// SigV4 Authorization header whose credential scope, signed headers, or scheme
// changed in record's full round (founder decision 25).
func (n learnNoise) sigV4Why(drift []string, rec, live httpParts, m *models.Mock) string {
	if !n.headers["authorization"] && slices.Contains(drift, "header.authorization") {
		if _, guarded := n.userPatterns("header.authorization"); !guarded {
			rv := rec.header["authorization"]
			if rv != "" && !util.NewNoiseChecker(m.Noise).IsNoisy(rv) {
				if _, recSigV4 := parseSigV4Authorization(rv); recSigV4 {
					diffs, ok := sigV4AuthorizationDiffs(rv, live.header["authorization"])
					if !ok {
						return "header.authorization is not AWS SigV4 as recorded, and keploy does not learn that as noise"
					}
					if len(diffs) > 0 {
						part := strings.TrimPrefix(diffs[0].diff.Path, "header.authorization.")
						return "header.authorization changed its AWS SigV4 " + part + ", and keploy does not learn that as noise"
					}
				}
			}
		}
	}
	if _, recPresigned := parsePresignedSigV4(url.Values(rec.query)); recPresigned {
		byGrammar, diffs := presignedDiffs(url.Values(rec.query), url.Values(live.query))
		for _, path := range drift {
			qname, ok := strings.CutPrefix(path, "url.query.")
			if !ok {
				continue
			}
			if _, guarded := n.userPatterns(path); guarded {
				continue
			}
			if byGrammar == nil {
				if qname == "X-Amz-Credential" || qname == "X-Amz-Date" || qname == "X-Amz-Signature" || qname == "X-Amz-Security-Token" {
					return path + " is not an AWS SigV4 presigned URL as recorded, and keploy does not learn that as noise"
				}
				continue
			}
			if byGrammar[qname] && len(diffs) > 0 {
				part := strings.TrimPrefix(diffs[0].diff.Path, "query.X-Amz-Credential.")
				return path + " changed its AWS SigV4 " + part + ", and keploy does not learn that as noise"
			}
		}
	}
	return ""
}

// sigV4PartsHold reports whether a live request holds the AWS SigV4 parts of
// the recorded one the strict matcher compares before learned noise
// (founder decision 25, as ruled on SF-3): of a SigV4 Authorization
// (sigV4AuthorizationDiffs: its region, service, terminator and signed
// headers; never its access key id, its date or its signature), and of a
// presigned URL's
// X-Amz-Credential (presignedDiffs). A request recorded with neither holds.
// Noise learned at either place is its signature's and signing time's, and
// excuses none of these.
func sigV4PartsHold(rec, live httpParts) bool {
	if rv, ok := rec.header["authorization"]; ok {
		if _, sigV4 := parseSigV4Authorization(rv); sigV4 {
			diffs, ok := sigV4AuthorizationDiffs(rv, live.header["authorization"])
			if !ok || len(diffs) > 0 {
				return false
			}
		}
	}
	if _, presigned := parsePresignedSigV4(url.Values(rec.query)); presigned {
		byGrammar, diffs := presignedDiffs(url.Values(rec.query), url.Values(live.query))
		if byGrammar == nil || len(diffs) > 0 {
			return false
		}
	}
	return true
}

// diag is the miss as the mismatch report reads a matcher's: the candidates
// the learn step compared, and the one it refused or found closest.
func (m *learnMiss) diag() *matchDiag {
	d := &matchDiag{phase: models.MatchPhaseExhausted, candidates: len(m.pool), pool: m.pool}
	if len(m.pool) == 0 {
		d.phase = models.MatchPhaseNoMocks
	}
	if m.closest != nil {
		d.schemaMatched = []*models.Mock{m.closest}
	}
	d.answered = m.answered
	return d
}

// explain writes the learn step's reason onto the miss's report: its code,
// for judging, and what differed, for the person who reads it. Neither holds
// a value. Of a call whose view went before its miss was diagnosed (viewGone:
// integrations.CallViewGoneWhy told, the report viewless), it writes no
// reason: the code is judging's class of a call it compared with the view's
// recordings (one made elsewhere would be taken for an unmocked call, with a
// next step to record again), and the text names what the learn step read
// of that view. Its caller gives such a miss models.MissViewReplaced, with
// the line that says why (integrations.CallViewGoneWhy).
func (m *learnMiss) explain(r *models.MockMismatchReport, viewGone bool) {
	if r == nil || m.answered != nil {
		return // a stateful walk's miss: the report says so (answeredSequence)
	}
	if m.moved {
		// The replay moved the round under the call: say where it was
		// read and what moved, as the Mongo and Postgres learn steps'
		// misses do. No reason: nothing of the request was compared.
		why := m.res.Why + ": keploy learns nothing of a call in a round it was not made in, and pairs it with none of that round's recordings. " +
			"If the application makes this call at a test's start or end, make the test, or the application's readiness, wait for it, then record again."
		r.NextSteps = strings.TrimSpace(why + " " + r.NextSteps)
		return
	}
	if viewGone {
		return
	}
	r.Reason = m.res.Reason
	why, steps := "keploy's learn step: "+m.res.Why+".", m.steps
	switch m.res.Reason {
	case models.MissUnstableOrder:
		why += " The app sent the array in another order than it was recorded in (unstable_order)."
	case models.MissRequestChanged:
		why += " The request changed since it was recorded in a way keploy does not learn (request_changed)."
	}
	if steps != "" {
		r.NextSteps = why + " " + steps
		return
	}
	if r.NextSteps == "" {
		r.NextSteps = why
		return
	}
	r.NextSteps = why + " " + r.NextSteps
}
