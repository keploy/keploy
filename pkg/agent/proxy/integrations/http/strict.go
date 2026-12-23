package http

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/agent/containerkey"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// Strict HTTP matching (design v14 row S1; §9's
// "every call keploy mocks is held"): a recorded request answers a live one
// only when it went to the same place.
//
// The place is the container the request reached, by its container key
// (containerkey: repository, container port and the container's own
// configuration), when the live call and the recording both reached a
// container: a container on a random published port (Testcontainers) is the
// same place across runs while its address is not, and a container of
// another version of the image is the same dependency. Behind one container
// the hostname the client sent must agree too (a gateway or LocalStack
// routing by virtual host), unless either side reached it by an IP literal
// or as localhost, which say nothing of where it routes.
//
// A container's key names no recording where it cannot tell containers
// apart: two containers configured the same, both used in one scope, live
// (containerkey.Withheld) or in the recording (RecordedAmbiguous); or a
// container whose configuration could not be read. Such a call matches no
// recording of a container, and such a recording answers no call, by key or
// by address: Docker can give a container this run the port another one had
// in the recording, so an address says nothing of which container it is.
// (A recording made without keys, which names no container, is compared by
// its authority, as every call to it is.)
//
// Otherwise (a recording made without keys, a destination that is no
// container) the place is the authority the client sent: the Host header,
// or the URL's host for a request without one, with its port, lowercased.
// Two upstreams behind one address are two places, and so are two services
// that share a path. "example.com" and "example.com:80", or a name with a
// trailing dot, are not one place: the same app and configuration send the
// same bytes in record and replay.

// destination is where an HTTP request went, as the strict matcher compares
// it.
type destination struct {
	// host is the authority, lowercased.
	host string
	// container: the request reached a container (live: the keyer named its
	// connection's destination; recorded: the mock carries its container's
	// instance). key is that container's key, "" when it names no
	// recording: withheld live, ambiguous or unreadable in the recording.
	container bool
	key       string
	// legacy is, live, the container's key of the legacy form
	// (containerkey.LegacyKeyFromContext), which a mock recorded before
	// secrets were left out of fingerprints names it by: compared with
	// (containerkey.SameKey), never shown.
	legacy string
	// legacyHostlessHTTP11 is true for pre-2025 HTTP/1.1 recordings that
	// omitted Host on path-only URLs (not container-keyed, not HTTP/1.0).
	// Such mocks resolve cleanly against a live HTTP/1.1 destination on load
	// without weakening cross-host strictness for any host-bearing mock.
	legacyHostlessHTTP11 bool
}

// liveDestKey carries, on a request's context, its destination as decode
// read it when the request came (withLiveDestination).
type liveDestKey struct{}

// withLiveDestination is ctx carrying d, the destination of the request it is
// matched for: every later reading of it (each recording compared, the
// variable pass, the miss report) sees the one read once, when the request
// came, in the scope open then.
func withLiveDestination(ctx context.Context, d destination) context.Context {
	return context.WithValue(ctx, liveDestKey{}, d)
}

// liveDestination is where the live request goes: the one decode read when
// the request came (withLiveDestination), or else the container key of its
// connection's destination (containerkey.StateFromContext: a use of the
// container in the scope open now) and the authority it sent.
func liveDestination(ctx context.Context, input *req) destination {
	if d, ok := ctx.Value(liveDestKey{}).(destination); ok {
		return d
	}
	d := destination{}
	switch key, st := containerkey.StateFromContext(ctx); st {
	case containerkey.Keyed:
		d.container, d.key, d.legacy = true, key, containerkey.LegacyKeyFromContext(ctx)
	case containerkey.Withheld:
		d.container = true
	}
	if input.header != nil {
		d.host = input.header.Get("Host")
	}
	if d.host == "" && input.url != nil {
		d.host = input.url.Host
	}
	d.host = strings.ToLower(d.host)
	return d
}

// recordedDestination is where a recorded request went: its container, by
// its key unless the recording's key is ambiguous (two containers configured
// the same answered one scope of it), and its recorded authority
// (models.Mock.RecordedDestination). A recording whose authority cannot be
// read (no Host, a path-only URL: an HTTP/1.0 call without one) is at "",
// which only a live call that sent none matches.
func recordedDestination(m *models.Mock) destination {
	d := destination{container: containerkey.RecordedContainer(m)}
	if d.container && !containerkey.Default.RecordedAmbiguous(m) {
		if key, ok := containerkey.Recorded(m); ok {
			if _, err := containerkey.Parse(key); err == nil {
				d.key = key
			}
		}
	}
	if host, ok := m.RecordedDestination(); ok {
		d.host = strings.ToLower(host)
	}
	if m != nil && m.Spec.HTTPReq != nil && !d.container && d.host == "" &&
		m.Spec.HTTPReq.ProtoMajor == 1 && m.Spec.HTTPReq.ProtoMinor == 1 {
		d.legacyHostlessHTTP11 = true
	}
	return d
}

// sameDestination reports whether a recorded request went where the live one
// goes: to the same container, under the same virtual host, when both
// reached a container; to the same authority when neither did, when only the
// recording did and it names its container by a key (a fixed-port
// dependency CI runs natively), or when only the live call did (a recording
// made without keys, which says nothing of containers). Legacy pre-2025
// HTTP/1.1 mocks that recorded no Host or URL host match a live request
// carrying a host, while every host-bearing mock and HTTP/1.0 mock stays
// strictly bound to its recorded authority. A recording whose container its
// key cannot name (ambiguous, or unreadable) answers no call: by address it
// could be any container Docker gave that address.
func sameDestination(live, rec destination) bool {
	switch {
	case rec.container && rec.key == "":
		return false
	case live.container && rec.container:
		return live.key != "" && containerkey.SameKey(rec.key, live.key, live.legacy) && sameVirtualHost(live.host, rec.host)
	case rec.legacyHostlessHTTP11 && live.host != "":
		return true
	}
	return live.host == rec.host
}

// sameVirtualHost reports whether two authorities name the same host behind
// one container: their hostnames, without ports (the key names the port), are
// equal, or both are addresses (an IP literal or localhost), which name no
// virtual host: a container reached at another address or random port.
func sameVirtualHost(a, b string) bool {
	ha, hb := hostOnly(a), hostOnly(b)
	return ha == hb || (isAddress(ha) && isAddress(hb))
}

// isAddress reports whether a host is an address, not a name: empty, an IP
// literal, or localhost. A name under .localhost (api.localhost) is a name:
// a gateway on this host routes by it.
func isAddress(h string) bool {
	if h == "" || h == "localhost" {
		return true
	}
	_, err := netip.ParseAddr(h)
	return err == nil
}

// destinationDiff is the field difference a report shows when the closest
// recording went elsewhere, nil when it went to live: "container" when the
// recording's container is named by no key, or both reached a container and
// the keys differ (or the live one's names none); "host" when the authority
// (or, behind one container, the virtual host) does.
func destinationDiff(live destination, m *models.Mock) []models.MockFieldDiff {
	rec := recordedDestination(m)
	if sameDestination(live, rec) {
		return nil
	}
	diff := func(path, expected, actual string) []models.MockFieldDiff {
		return []models.MockFieldDiff{{Path: path, Kind: models.DiffKindValueChanged, Expected: expected, Actual: actual}}
	}
	// The container differs: the recording's names none by its key, or both
	// reached one and their keys differ (or the live one's names none).
	if rec.container && (rec.key == "" || live.container && !containerkey.SameKey(rec.key, live.key, live.legacy)) {
		expected, actual := rec.key, live.key
		if expected == "" {
			expected = "a container the recording does not name by its configuration (another configured the same answered its scope, or its configuration was not read)"
		}
		switch {
		case !live.container:
			actual = "no container: the call went to " + live.host
		case actual == "":
			actual = "a container keploy does not name by its configuration (another configured the same is in use, or its configuration was not read)"
		}
		return diff("container", expected, actual)
	}
	return diff("host", rec.host, live.host)
}

// sameDestinationMocks are the mocks recorded for live's destination.
func sameDestinationMocks(live destination, mocks []*models.Mock) []*models.Mock {
	var out []*models.Mock
	for _, m := range mocks {
		if m != nil && m.Spec.HTTPReq != nil && sameDestination(live, recordedDestination(m)) {
			out = append(out, m)
		}
	}
	return out
}

// strictServe answers the live request, with the
// first recording in pool that is this very call (strictDiff), in the pool's
// order: the test's own mocks first. A request recorded several times answers
// with each of its recordings in turn (strictCursorPick). There is no lenient
// pass, no closest match and no fuzzy fallback (design v14 row S1): a call
// no recording is answers nothing, and the miss names what differs from the
// closest recording (diag.closest, diag.differs). retry is true when another
// connection took the recording first; comparedPool is the set the miss
// report says was compared.
func (h *HTTP) strictServe(ctx context.Context, input *req, pool, comparedPool []*models.Mock, mockDb integrations.MockMemDb, n strictNoise, statefulMocks bool) (served *models.Mock, diag *matchDiag, retry bool, err error) {
	return h.strictServeMode(ctx, input, pool, comparedPool, mockDb, n, statefulMocks, false)
}

// strictServeWithDynamic is strictServe for normal replay misses in
// matchCascade: on zero exact fits, it consults dynamicValServe before
// diagnosing a strict miss. Exact-only callers (exactOnly after a failed
// variable binding, serveExactWorkerOnMovedRound) keep calling strictServe.
func (h *HTTP) strictServeWithDynamic(ctx context.Context, input *req, pool, comparedPool []*models.Mock, mockDb integrations.MockMemDb, n strictNoise, statefulMocks bool) (served *models.Mock, diag *matchDiag, retry bool, err error) {
	return h.strictServeMode(ctx, input, pool, comparedPool, mockDb, n, statefulMocks, true)
}

func (h *HTTP) strictServeMode(ctx context.Context, input *req, pool, comparedPool []*models.Mock, mockDb integrations.MockMemDb, n strictNoise, statefulMocks, allowDynamic bool) (served *models.Mock, diag *matchDiag, retry bool, err error) {
	live := liveDestination(ctx, input)
	pool = filterKeptForRepeats(mockDb, input.body, pool)
	fits, err := strictFits(ctx, input, live, pool, n, h.verifying())
	if err != nil {
		return nil, nil, false, err
	}
	if len(fits) == 0 {
		if allowDynamic {
			// Strictly on a normal replay miss, check if one recording differs
			// solely in closed-allowlist dynamic per-run values via the shared
			// dynamicval package, echoing matched IDs into the served response.
			dynServed, dynAns, dynRetry, dynErr := h.dynamicValServe(ctx, input, live, pool, ownedBy(ctx), mockDb, n, statefulMocks)
			if dynErr != nil {
				return nil, nil, false, dynErr
			}
			if dynRetry {
				return nil, nil, true, nil
			}
			if dynAns != nil {
				return nil, &matchDiag{phase: models.MatchPhaseExhausted, candidates: len(comparedPool), pool: comparedPool, live: &live, answered: dynAns}, false, nil
			}
			if dynServed != nil {
				return dynServed, nil, false, nil
			}
		}

		// A miss: find the closest recording in pool, matching strictCompare's
		// order and tie-breaking without comparing recordings that cannot beat
		// the closest already found.
		near, err := strictClosest(ctx, input, live, pool, n, h.verifying())
		if err != nil {
			return nil, nil, false, err
		}
		closest, closestDiffs, routeMatched := near.mock, near.diffs, near.route
		phase := models.MatchPhaseStrict
		if !routeMatched {
			phase = models.MatchPhaseSchema
		}
		// Each field refused for a reason of its own, once, with the
		// reason the miss's report gives it (fieldReasons): a field the
		// patterns refused at many places (an array's elements) is one line,
		// so the log stays small however many values miss.
		for _, r := range fieldReasons(closestDiffs) {
			if r.clock {
				// A read of the application's clock the closest recording
				// learned that this call does not hold: why, legibly.
				h.Logger.Warn("a learned read of the application's clock does not hold", zap.String("mock", closest.Name), zap.String("field", r.Field), zap.String("reason", r.Why))
				continue
			}
			// A field keploy.yml's noise lets vary only within patterns, a
			// side's values outside them.
			h.Logger.Warn("a keploy.yml noise pattern does not excuse a field", zap.String("mock", closest.Name), zap.String("field", r.Field), zap.String("reason", r.Why))
		}
		diag = &matchDiag{phase: phase, candidates: len(comparedPool), pool: comparedPool, live: &live, closest: closest, differs: closestDiffs}
		if closest != nil && routeMatched {
			diag.schemaMatched = []*models.Mock{closest}
		}
		return nil, diag, false, nil
	}
	served, answered, retry, err := h.strictServeFits(ctx, input, live, fits, ownedBy(ctx), mockDb, n, statefulMocks)
	if answered != nil {
		return nil, &matchDiag{phase: models.MatchPhaseExhausted, candidates: len(comparedPool), pool: comparedPool, live: &live, answered: answered}, false, nil
	}
	return served, nil, retry, err
}

// serveExactWorkerOnMovedRound answers an exact zero-drift request against the
// current view's worker-scope recordings when learnMatchIn refused solely due
// to a test boundary moving within the same staging epoch (e.g. a periodic
// background /status poll landing right as BeginTest/EndTest transitions).
// Invariants:
//   - Pinned to the exact same staging epoch (wcall.Staged == call.Staged) via
//     HoldToRound: never crosses into a newly staged test set.
//   - Refuses immediately if the newly opened test owns any recording of this
//     call (ownCall), or if any candidate is not sv.Worker(m): never serves an
//     earlier or current test's owned recording.
//   - Zero learned drift and zero variables (!hasVariables(m)), matched via
//     strictServe: another consumer, topic, query, header, or body cannot match.
//   - ConsumeOnce recordings are atomically spent via wdb so the same round is
//     never served twice; ConsumeCursorSaturate advances via strictCursorPick.
//   - States ServedMockLive on learn.Tracker so subsequent learn calls never
//     see the served worker mock as viewUnstated.
func (h *HTTP) serveExactWorkerOnMovedRound(
	ctx context.Context,
	input *req,
	mockDb integrations.MockMemDb,
	call integrations.CallRound,
	headerNoise, bodyNoise map[string][]string,
	urlNoise []string,
	statefulMocks bool,
) (*models.Mock, error) {
	if mockDb == nil {
		return nil, nil
	}
	wcall := integrations.MarkCallRound(mockDb)
	if wcall.Epoch() != call.Epoch() {
		return nil, nil
	}
	wdb, wrestaged := integrations.HoldToRound(mockDb, wcall)
	if wrestaged() {
		return nil, nil
	}
	sv, exact := integrations.SequenceViewOf(wdb)
	if !exact || sv.Worker == nil {
		return nil, nil
	}
	if h.ownCall(ctx, input, wdb, mockDb, headerNoise, bodyNoise, urlNoise) {
		return nil, nil
	}
	strict := h.newStrictNoiseFor(ctx, input, headerNoise, bodyNoise, urlNoise).withSources(wdb)
	notOwned := func(*models.Mock) bool { return false }
	matchCtx := context.WithValue(ctx, ownedKey{}, notOwned)
	matchCtx = context.WithValue(matchCtx, storeKey{}, wdb)
	for attempt := 0; attempt < 4; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if wrestaged() {
			return nil, nil
		}
		perTest, err := wdb.GetPerTestMocksInWindow()
		if err != nil {
			return nil, err
		}
		session, err := wdb.GetSessionMocks()
		if err != nil {
			return nil, err
		}
		combined := make([]*models.Mock, 0, len(perTest)+len(session))
		combined = append(combined, perTest...)
		combined = append(combined, session...)
		combined = integrations.WithoutSpent(wdb, combined)
		if shouldHoldOpenAtStopRearmFrom(input, combined, headerNoise) {
			return nil, nil
		}
		primary := filterHTTPPrimary(combined)
		workerPool := make([]*models.Mock, 0, len(primary))
		var nonWorkerPool []*models.Mock
		for _, m := range primary {
			if m == nil {
				continue
			}
			if sv.Worker(m) {
				if !hasVariables(m) {
					workerPool = append(workerPool, m)
				}
			} else {
				nonWorkerPool = append(nonWorkerPool, m)
			}
		}
		if len(workerPool) == 0 {
			return nil, nil
		}
		if len(nonWorkerPool) > 0 {
			ownFits, ferr := strictFits(matchCtx, input, liveDestination(matchCtx, input), nonWorkerPool, strict, h.verifying())
			if ferr != nil {
				return nil, ferr
			}
			if len(ownFits) > 0 {
				return nil, nil
			}
		}
		served, _, retry, err := h.strictServe(matchCtx, input, workerPool, workerPool, wdb, strict, statefulMocks)
		if err != nil {
			return nil, err
		}
		if served != nil {
			if t := learn.TrackerFrom(ctx); t != nil {
				view, key := servedLiveView(served, input)
				t.ServedMockLive(served, key, view)
			}
			return served, nil
		}
		if !retry {
			return nil, nil
		}
	}
	return nil, nil
}

// strictServeFits serves the live request with the first of fits, the
// recordings that are this very call in the pool's order, or with each in
// turn for a request recorded several times (strictCursorPick), own telling
// whose each is. answered is a stateful walk's miss (every recording of it
// has answered); retry is true when another connection took the recording
// first.
func (h *HTTP) strictServeFits(ctx context.Context, input *req, live destination, fits []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, n strictNoise, statefulMocks bool) (served *models.Mock, answered *answeredSequence, retry bool, err error) {
	fits, minRedactedSlots := preferFewerRedactedURLFits(input, fits, n.url)
	fits = preferLatestStartupBoot(fits, own, integrations.StartupCutoffOf(mockDb))
	if ambiguousRedactedURLFits(input, fits, n.url, minRedactedSlots) {
		return nil, nil, false, errAmbiguousRedactedURL
	}
	// A stateful walk is fixed by every recording the store stages that is
	// this very call, those spent included (servedWalk).
	member := func(m *models.Mock) bool {
		return !hasVariables(m) && string(m.Spec.HTTPReq.Method) == input.method && len(strictDiff(ctx, input, live, m, n)) == 0
	}
	picked, commit, answered := h.strictCursorPick(fits, own, mockDb, statefulMocks, member)
	if answered != nil {
		return nil, answered, false, nil
	}
	claimCtx := ctx
	if !integrations.ExactServing(mockDb) && picked.Spec.HTTPReq != nil && bytes.Equal(input.body, []byte(picked.Spec.HTTPReq.EffectiveBody())) {
		claimCtx = context.WithValue(ctx, keepForRepeatsKey{}, true)
	}
	served, claimed, err := h.claim(claimCtx, picked, mockDb)
	if err != nil {
		return nil, nil, false, err
	}
	if !claimed {
		return nil, nil, true, nil
	}
	recordStrictServedAbsentExcusals(ctx, picked, input, n)
	if commit != nil {
		commit()
	}
	return served, nil, false, nil
}

// recordStrictServedAbsentExcusals records absent-header audit evidence for a
// served mock whenever strictDiff excused absent recorded headers via
// AbsentPropagatedMatcher or AbsentNamesMatcher.
func recordStrictServedAbsentExcusals(ctx context.Context, picked *models.Mock, input *req, n strictNoise) {
	if n.absent != nil {
		if absentOK := n.absent.AbsentOK(picked); absentOK != nil {
			if keys := excusedAbsentHeadersForStrict(picked, input.header, n.header, n.headerPats, absentOK); len(keys) > 0 {
				n.absent.RecordServedAbsentExcused(picked, keys)
			}
		}
	}
	if n.absentNames != nil {
		if exc := excusedAbsentHeaderNamesForStrict(ctx, picked, input.header, liveHost(input), n.header, n.headerPats, n.absentVerdictFor(picked), n.absentNameOK(), n.effectiveAbsentBucket(ctx)); len(exc) > 0 {
			n.absentNames.RecordExcusedAbsentHeaderNames(picked, exc)
		}
	}
}

// nearest is a recording the strict comparison found closest to a call: the
// fields in which it differs, and whether it is of the call's route.
type nearest struct {
	mock  *models.Mock
	diffs []strictField
	route bool
}

// closerThan reports whether c is a closer recording than o: one of the same
// route (method, destination, path) first, then the one with the fewer
// differences. On a tie it is not, so the first one compared stays closest.
func (c nearest) closerThan(o nearest) bool {
	if o.mock == nil {
		return c.mock != nil
	}
	return c.mock != nil && ((c.route && !o.route) || (c.route == o.route && len(c.diffs) < len(o.diffs)))
}

// strictFits are the recordings of pool that are this very call (strictDiff),
// in pool's order: strictCompare's fits, with only the recordings that may be
// the call (strictSieve) compared, so a call that is one recording of a large
// pool compares that one, not the pool. In the exact view's verify mode
// (verify, the handler's: HTTP.verifying) every recording is compared too,
// and a difference panics.
func strictFits(ctx context.Context, input *req, live destination, pool []*models.Mock, n strictNoise, verify bool) ([]*models.Mock, error) {
	sieve := newStrictSieve(input, n)
	hasEnvRewrites := envrewrite.Active(ctx)
	strictVisits.Add(int64(len(pool)))
	var fits []*models.Mock
	for _, m := range pool {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		candidate := sieve.mayBe(m)
		if !candidate && hasEnvRewrites && m != nil && m.Spec.HTTPReq != nil {
			candidate = string(m.Spec.HTTPReq.Method) == sieve.method
		}
		if candidate && len(strictDiff(ctx, input, live, m, n)) == 0 {
			fits = append(fits, m)
		}
	}
	if verify {
		all, _, err := strictCompare(ctx, input, live, pool, n)
		if err != nil {
			return nil, err
		}
		if !slices.Equal(all, fits) {
			panic(fmt.Sprintf("exact view verify: strict fits of %s %s: sieved %v, compared %v", input.method, sieve.path, strictNames(fits), strictNames(all)))
		}
	}
	return fits, nil
}

// strictNames are the names of mocks, for a verify mode's panic.
func strictNames(mocks []*models.Mock) []string {
	out := make([]string, len(mocks))
	for i, m := range mocks {
		out[i] = m.Name
	}
	return out
}

// strictSieve tells, from a recording's method and path alone, that it is not
// the live call (mayBe false), where strictDiff would find its method or its
// path differ. It never says so of a recording in which strictDiff finds no
// difference.
type strictSieve struct {
	method, path string
	// masked is the live path, keploy.yml's url noise masked, as pathDiffs
	// splits it.
	masked string
	url    []*regexp.Regexp
}

func newStrictSieve(input *req, n strictNoise) strictSieve {
	s := strictSieve{method: input.method, url: n.url}
	if input.url != nil {
		s.path = input.url.Path
	}
	s.masked = strings.TrimPrefix(maskURLNoise(s.path, n.url), "/")
	return s
}

// mayBe reports whether m may be the live call. A recording of another method
// is not (strictDiff's "method"), nor one that recorded no request. Nor is
// one whose path, keploy.yml's url noise masked, is not the live one's, unless
// the mock learned a place of its URL (pathDiffs then lets a learned segment
// differ): pathDiffs compares the masked paths' segments, and two paths that
// split into the same segments are the same string.
func (s strictSieve) mayBe(m *models.Mock) bool {
	r := m.Spec.HTTPReq
	if r == nil || string(r.Method) != s.method {
		return false
	}
	path, _ := recordedStrictURL(m)
	if path == s.path || learnsURL(m) {
		return true
	}
	return strings.TrimPrefix(maskURLNoise(path, s.url), "/") == s.masked
}

// learnsURL reports whether m learned a place of its URL or a read of the
// clock at one: a key of its learned noise or of its clocks that names a URL
// place or a container of one (learnedAt), read wide: any key that begins
// with "url"; or whether a path segment of m was redacted into Mock.Noise
// (pathDiffs lets a redacted segment differ, so strictSieve and strictIndex
// must not prune m by exact recorded path).
func learnsURL(m *models.Mock) bool {
	for k := range m.Spec.ReqBodyNoise {
		if strings.HasPrefix(k, "url") {
			return true
		}
	}
	for k := range clocksOf(m) {
		if strings.HasPrefix(k, "url") {
			return true
		}
	}
	return pathHasRedactedSegment(m)
}

// strictDiffs counts strictDiff's comparisons: what the rows count to see
// that a call compares only the recordings that may be it.
var strictDiffs atomic.Int64

// strictCompare compares the live request with each recording of pool, in
// order (strictDiff): fits are those that are this very call, and near is
// the closest of the others (closerThan), its mock nil when there is none.
// A recording of another route is ranked and named by the walk's fields
// alone (walkOnly).
func strictCompare(ctx context.Context, input *req, live destination, pool []*models.Mock, n strictNoise) (fits []*models.Mock, near nearest, err error) {
	for _, m := range pool {
		if ctx.Err() != nil {
			return nil, nearest{}, ctx.Err()
		}
		d := strictDiff(ctx, input, live, m, n)
		if len(d) == 0 {
			fits = append(fits, m)
			continue
		}
		c := nearest{mock: m, diffs: d, route: routeMatches(d)}
		if !c.route {
			// A recording of another route (method, destination or path)
			// is not this call: a read of the clock it learned is no read
			// this call made, and checking it would blame the clock for a
			// call no recording is. It is compared by the walk alone, which
			// excuses a place learned as a read of the clock as it does one
			// learned as noise, and no field of it is refused for a reason
			// of its own.
			c.diffs = walkOnly(d)
		}
		if c.closerThan(near) {
			near = c
		}
	}
	return fits, near, nil
}

// strictClosest returns the closest recording of pool to a call no recording
// of pool fits (len(fits) == 0): strictCompare's near, without comparing
// recordings that cannot beat it.
//
// Because closerThan prefers any recording of the call's route over any of
// another, pass 1 compares only recordings strictSieve.mayBe passes (the only
// ones whose route can match): if any of those has route true, it wins over
// every recording of another route and pass 2 never runs; a route match with
// one difference cannot be beaten (every recording differs in at least one
// field) and stops pass 1 at once.
//
// Otherwise no recording is of the call's route, so pass 2 walks pool in its
// order comparing each recording only up to the closest's difference count
// (strictDiffOffRoute), stopping at once on a single-difference recording,
// which no later one can beat.
//
// In verify mode (verify) every recording is also compared by strictCompare
// and a difference panics.
func strictClosest(ctx context.Context, input *req, live destination, pool []*models.Mock, n strictNoise, verify bool) (nearest, error) {
	sieve := newStrictSieve(input, n)
	var near nearest
	// Pass 1: recordings that may be of the call's route. Only route-matching
	// recordings are kept here so off-route tie-breaking stays in pool order
	// in pass 2.
	for _, m := range pool {
		if ctx.Err() != nil {
			return nearest{}, ctx.Err()
		}
		if !sieve.mayBe(m) {
			continue
		}
		d := strictDiff(ctx, input, live, m, n)
		if len(d) == 0 || !routeMatches(d) {
			continue
		}
		c := nearest{mock: m, diffs: d, route: true}
		if c.closerThan(near) {
			near = c
			if len(near.diffs) == 1 {
				break
			}
		}
	}
	if !near.route {
		// Pass 2: no recording is of the call's route. Walk pool in order so
		// ties keep the earliest recording; a single difference cannot be
		// beaten because no recording in pool fits.
		livePath := ""
		var liveQuery url.Values
		if input.url != nil {
			livePath, liveQuery = input.url.Path, input.url.Query()
		}
		for _, m := range pool {
			if ctx.Err() != nil {
				return nearest{}, ctx.Err()
			}
			limit := len(near.diffs)
			if near.mock != nil && limit == 1 {
				break
			}
			diffs, closer := strictDiffOffRoute(ctx, input, live, livePath, liveQuery, m, n, limit)
			if !closer || len(diffs) == 0 {
				continue
			}
			near = nearest{mock: m, diffs: diffs, route: false}
		}
	}
	if verify {
		_, want, err := strictCompare(ctx, input, live, pool, n)
		if err != nil {
			return nearest{}, err
		}
		if near.mock != want.mock || near.route != want.route || !sameStrictFields(near.diffs, want.diffs) {
			var gotName, wantName string
			if near.mock != nil {
				gotName = near.mock.Name
			}
			if want.mock != nil {
				wantName = want.mock.Name
			}
			panic(fmt.Sprintf("exact view verify: strict closest of %s %s: pruned (%s, route=%v, %d diffs), compared (%s, route=%v, %d diffs)",
				input.method, sieve.path, gotName, near.route, len(near.diffs), wantName, want.route, len(want.diffs)))
		}
	}
	return near, nil
}

// sameStrictFields compares two strictField slices by value (including the
// optional PatternMiss pointer added on pattern/id-key refusals).
func sameStrictFields(a, b []strictField) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].diff != b[i].diff || a[i].shape != b[i].shape || a[i].why != b[i].why || a[i].clock != b[i].clock {
			return false
		}
		if (a[i].pattern == nil) != (b[i].pattern == nil) {
			return false
		}
		if a[i].pattern != nil && !reflect.DeepEqual(a[i].pattern, b[i].pattern) {
			return false
		}
	}
	return true
}

// walkOnly are the fields of fields the walk found differing, not the
// refused reads of the clock (strictField.clock), each with only its name
// and how it differs (diff, shape): no reason of any kind a field may carry,
// nor what kind it is.
func walkOnly(fields []strictField) []strictField {
	out := make([]strictField, 0, len(fields))
	for _, f := range fields {
		if !f.clock {
			out = append(out, strictField{diff: f.diff, shape: f.shape})
		}
	}
	return out
}

// routeMatches reports whether a recording that differs by diffs is of the
// live request's route: the same method, destination (host or container)
// and path. A refused read of the application's clock (strictField.clock)
// is no part of the route, though one in a path segment is named "path":
// the walk excused that segment, so it is of the call's route, and its
// refusal keeps its reason.
func routeMatches(diffs []strictField) bool {
	for _, d := range diffs {
		if d.clock {
			continue
		}
		switch d.diff.Path {
		case "method", "host", "container", "path":
			return false
		}
	}
	return true
}

// strictCursorPick chooses, among the recordings that are this call (fits, in
// the pool's order), the one that answers: the first, or, when it is a
// stateful recording (ConsumeCursorSaturate), the first of the stateful
// recordings that are this call, in record order, not served yet, and the
// last once all were (servedPick, the variable pass's rule). Each recording
// carries its own served mark, so another caller's calls (other credentials:
// other recordings) never move it, and a call whose set of recordings grows
// carries on. Under the background rules the open test's own recordings
// (own) and the set's background are two bands (statefulBand). Under exact
// serving the walk is servedWalk's, over the recordings the store stages
// that member says are this call too (spent ones: stagedGroup); answered,
// non-nil, is then the call's miss. commit marks the answer served once the
// answer is; nil when no mark applies.
func (h *HTTP) strictCursorPick(fits []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, statefulMocks bool, member func(*models.Mock) bool) (*models.Mock, func(), *answeredSequence) {
	first := fits[0]
	if !statefulMocks || first.TestModeInfo.Consume != models.ConsumeCursorSaturate {
		return first, nil, nil
	}
	_, exact := integrations.SequenceViewOf(mockDb)
	cs, ok := mockDb.(integrations.MockCursor)
	if !ok && !exact {
		return first, nil, nil
	}
	group := make([]*models.Mock, 0, len(fits))
	for _, m := range fits {
		if m.TestModeInfo.Consume == models.ConsumeCursorSaturate {
			group = append(group, m)
		}
	}
	group, cs, bg, ofBand := statefulBand(first, group, own, mockDb, cs)
	sort.SliceStable(group, func(i, j int) bool { return recordedBefore(group[i], group[j]) })
	ownPerTest := !bg && own != nil && own(first) && first.TestModeInfo.Lifetime == models.LifetimePerTest
	i, commit, answered := bandPickWith(group, cs, bg, ownPerTest, mockDb, statefulMember(member, ofBand))
	if answered != nil {
		return nil, nil, answered
	}
	return group[i], commit, nil
}

// statefulMember is, for stagedGroup, a stateful recording member says is
// the call's, of the band (ofBand); nil when member is.
func statefulMember(member, ofBand func(*models.Mock) bool) func(*models.Mock) bool {
	if member == nil {
		return nil
	}
	return func(m *models.Mock) bool {
		return !isOpenAtStop(m) && !isExpectContinueRefused(m) && m.TestModeInfo.Consume == models.ConsumeCursorSaturate && ofBand(m) && member(m)
	}
}

// bandPick is servedPick over a band (statefulBand) in record order, with
// cs; under exact serving it is bandWalk's, over one view. answered is
// servedWalk's miss.
func bandPick(group []*models.Mock, cs integrations.MockCursor, bg bool, mockDb integrations.MockMemDb, member func(*models.Mock) bool) (int, func(), *answeredSequence) {
	return bandPickWith(group, cs, bg, false, mockDb, member)
}

func bandPickWith(group []*models.Mock, cs integrations.MockCursor, bg, ownPerTest bool, mockDb integrations.MockMemDb, member func(*models.Mock) bool) (int, func(), *answeredSequence) {
	if sv, exact := integrations.SequenceViewOf(mockDb); exact {
		return bandWalk(group, cs, bg, sv, mockDb, member)
	}
	if ownPerTest {
		i, commit := servedPickKeyed(group, cs, perTestServedKey)
		return i, commit, nil
	}
	i, commit := servedPick(group, cs)
	return i, commit, nil
}

// filterKeptForRepeats drops mocks kept for a test's byte-identical repeats
// (integrations.RepeatKeeper) when the live request body is not byte-equal to
// the mock's recorded body.
func filterKeptForRepeats(mockDb integrations.MockMemDb, liveBody []byte, mocks []*models.Mock) []*models.Mock {
	rk, ok := mockDb.(integrations.RepeatKeeper)
	if !ok {
		return mocks
	}
	kept := rk.KeptForRepeats()
	if kept == nil {
		return mocks
	}
	out := make([]*models.Mock, 0, len(mocks))
	for _, m := range mocks {
		if m != nil && kept(m.Name) && (m.Spec.HTTPReq == nil || !bytes.Equal(liveBody, []byte(m.Spec.HTTPReq.EffectiveBody()))) {
			continue
		}
		out = append(out, m)
	}
	return out
}

// bandWalk is servedWalk over a band (statefulBand) under exact serving,
// fixed by the recordings the store stages that member says are the band's
// call too (stagedGroup), spent ones included: the open test's band over
// sv, from the test's recorded window on; the background's (bg) on the
// background's cursor (cs) over every one of them, its sequence one wherever
// its calls land and whichever test is open. So once the background's last
// recording can answer no more (a worker scope's answers once in the
// staging) the call is a miss, never an earlier recording again. In a test,
// a band of the set's worker scope (sv.Worker: every recording of it) is
// walked the same way: on the windows' cursor (sv.Between), which the calls
// between tests never advance, over every reached recording of it the store
// stages, by placement, with no window. A worker-scope recording belongs to
// no test: record files one in the worker scope when no test's window was
// open as it was recorded, at its place in the gap it was made in, and an
// idle answer wherever it was recorded; so its call is answered the same in
// whichever test's window it lands, and how many calls landed between tests
// before it moves nothing a window is answered. A test's own recordings are
// never walked here (a test view serves them ConsumeReuse, each once), so
// under today's rules a band in a test is the worker scope's or a declared
// session call's; one that is not all the worker scope's keeps the test's
// window, a declared session call's too (below). Each worker-scope
// recording is spent in the windows as it answers, so in a band of the
// worker scope alone the cursor's served marks only restate the spends: what
// the band changes is the window. A declared recording is never spent, so
// its served mark is what moves a walk on from it.
//
// A band that holds a recording a keploy.yaml sessionCalls entry serves every
// test (sv.Declared: made outside every test, of the view's pool slice) is
// fixed by the recordings the view offers alone (sv.Offers: those it holds,
// the protocol phase, the reached worker scope, the pool slice or the
// declared calls, under the background rules the pool; declaredMember),
// spent or not, on the cursor and window it is walked with otherwise (the
// test's, the pool view's, or the background's). A recording the view never
// offers (another test's; another pool slice's, but in a test under the
// background rules, which offers it the whole pool) is never served by it:
// held in the walk, one could fix where the sequence stands (one in the
// test's window, or the last before it, or the last of all where no window
// applies), and the call the declaration serves would miss. Every recording
// the view offers stays in it, spent or not. A walk with no declared
// recording live is left as it is (declaredMember).
func bandWalk(group []*models.Mock, cs integrations.MockCursor, bg bool, sv integrations.SequenceView, mockDb integrations.MockMemDb, member func(*models.Mock) bool) (int, func(), *answeredSequence) {
	if member != nil {
		member = declaredMember(group, sv, member)
	}
	switch {
	case bg:
		if member != nil && sv.Offers != nil {
			of, offers := member, sv.Offers
			member = func(m *models.Mock) bool { return of(m) && offers(m) }
		}
		sv = integrations.SequenceView{Cursor: cs}
	case sv.Worker != nil && allOf(group, sv.Worker):
		worker := sv.Worker
		sv = integrations.SequenceView{Cursor: sv.Between}
		if member != nil {
			of := member
			member = func(m *models.Mock) bool { return worker(m) && of(m) }
		}
	}
	return servedWalk(group, stagedGroup(mockDb, group, member), sv)
}

// declaredMember is member (non-nil) narrowed, for a band (group) that holds
// a declared session call's recording (sv.Declared), to the recordings the
// view offers (sv.Offers); member as given for any other band (bandWalk).
// The trigger scopes the narrowing to declared calls' walks; the worker
// scope's band is narrowed to the worker scope already (bandWalk).
func declaredMember(group []*models.Mock, sv integrations.SequenceView, member func(*models.Mock) bool) func(*models.Mock) bool {
	declared, offers := sv.Declared, sv.Offers
	if declared == nil || offers == nil || !anyOf(group, declared) {
		return member
	}
	return func(m *models.Mock) bool { return member(m) && offers(m) }
}

// anyOf reports whether is holds for a recording of group.
func anyOf(group []*models.Mock, is func(*models.Mock) bool) bool {
	for _, m := range group {
		if is(m) {
			return true
		}
	}
	return false
}

// allOf reports whether is holds for every recording of group, and group has
// one.
func allOf(group []*models.Mock, is func(*models.Mock) bool) bool {
	for _, m := range group {
		if !is(m) {
			return false
		}
	}
	return len(group) > 0
}

// statefulBand is, of group (the stateful recordings that are a call, first
// among them, the one the pool's order puts first), those of first's band, the
// cursor their served marks are kept in, and whether a recording is of the
// band (ofBand). Under the background rules
// (integrations.BackgroundCursorOf) the open test's own recordings (own) and
// the set's background are two bands, never one sequence: when
// first is the test's own, only its own answer, with cs as before (each
// answers once, in recorded order), so no
// background recording recorded earlier answers the test's own call; else
// only the background's, with the background's cursor, the one its calls
// between tests advance, so its sequence is one wherever its calls land (bg
// true). Under today's rules, and with no owner known, group and cs are as
// given, and every recording is of the band.
func statefulBand(first *models.Mock, group []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, cs integrations.MockCursor) ([]*models.Mock, integrations.MockCursor, bool, func(*models.Mock) bool) {
	epochOK := startupBootEpochFilter(first, group, own, integrations.StartupCutoffOf(mockDb))
	bg, s12 := integrations.BackgroundCursorOf(mockDb)
	if !s12 || own == nil {
		if own != nil && first.TestModeInfo.Lifetime == models.LifetimePerTest && first.StatesLifetime() {
			firstOwn := own(first)
			ofBand := func(m *models.Mock) bool {
				if firstOwn {
					return own(m)
				}
				return !own(m) && epochOK(m)
			}
			band := make([]*models.Mock, 0, len(group))
			for _, m := range group {
				if ofBand(m) {
					band = append(band, m)
				}
			}
			return band, cs, false, ofBand
		}
		ofBand := func(m *models.Mock) bool {
			return (own != nil && own(m)) || epochOK(m)
		}
		band := make([]*models.Mock, 0, len(group))
		for _, m := range group {
			if ofBand(m) {
				band = append(band, m)
			}
		}
		return band, cs, false, ofBand
	}
	firstOwn := own(first)
	ofBand := func(m *models.Mock) bool {
		if firstOwn {
			return own(m)
		}
		return !own(m) && epochOK(m)
	}
	band := make([]*models.Mock, 0, len(group))
	for _, m := range group {
		if ofBand(m) {
			band = append(band, m)
		}
	}
	if firstOwn {
		return band, cs, false, ofBand
	}
	return band, bg, true, ofBand
}

// strictMismatchReport is the miss report of a call the strict comparison
// answered with nothing: diffed against its closest recording with the fields
// strictServe found differ, and Differs naming them without their values,
// which is what keploy's reason for the failed test names ("(body.amount
// differs)"). Only the fields the strict comparison found differ are named:
// a field it excused, or found equal, is not.
//
// places are those the report is redacted by: the pool's (poolPlaces).
func strictMismatchReport(request *http.Request, liveBody []byte, dest string, diag *matchDiag, comparedDests []string, phase string, candidateCount int, places redactedPlaces) *models.MockMismatchReport {
	closest := diag.closest
	diffs := fieldDiffs(diag.differs)
	differs := differsOf(diag.differs)
	redactFieldDiffs(diffs, places, request.URL.EscapedPath())
	r := mismatch.NewReport(mismatch.ProtocolHTTP, places.summary(request.Method, request.URL.EscapedPath())).
		WithDestination(dest).
		WithComparedDestinations(comparedDests).
		WithPhase(phase, candidateCount).
		WithClosest(closest.Name, diffs).
		WithPatternMisses(patternMisses(diag.differs)...).
		WithoutNoise(payloadHashPaths()...).
		WithRenderedRequests(
			renderMockRequest(closest.Spec.HTTPReq, closest.Noise),
			renderLiveRequest(request, liveBody, places),
		).Build()
	if r != nil {
		r.Differs = differs
		r.FieldReasons = reasonsOf(diag.differs)
	}
	return r
}

// patternMisses are, of fields, those keploy.yml's noise guards with
// patterns that a side's value is outside of, each with those patterns and
// that side (strictField.pattern), for the miss's hint to name.
func patternMisses(fields []strictField) []mismatch.PatternMiss {
	var out []mismatch.PatternMiss
	for _, f := range fields {
		if f.pattern != nil {
			out = append(out, *f.pattern)
		}
	}
	return out
}

// payloadHashPaths are the report paths of the headers that carry a hash of
// the request's body (models.PayloadHashHeaders), for the hint to offer no
// keploy.yml noise for. each is compared with the body
// the client sent (samePayloadHash); declaring it noise would stop that
// comparison for every recording. One keploy.yml serves both modes, so
// neither offers it.
func payloadHashPaths() []string {
	out := make([]string, len(models.PayloadHashHeaders))
	for i, h := range models.PayloadHashHeaders {
		out[i] = "header." + h
	}
	return out
}

// reasonsOf are, of fields, those refused for a reason of their own (a
// learned read of the application's clock the call does not carry:
// clockDiffs; a value outside the patterns keploy.yml's noise guards a
// field with: strictField.pattern), each named by its shape, with that
// reason, once (fieldReasons).
func reasonsOf(fields []strictField) []models.FieldReason {
	var out []models.FieldReason
	for _, r := range fieldReasons(fields) {
		out = append(out, r.FieldReason)
	}
	return out
}

// fieldReason is a field's reason, and whether it is of a learned read of
// the application's clock (strictField.clock).
type fieldReason struct {
	models.FieldReason
	clock bool
}

// fieldReasons are, of fields, those refused for a reason of their own,
// each named by its shape, with that reason, once. A field the patterns
// refused at many places (an array's elements share its shape) has one
// reason, of the values of every one of them (mismatch.PatternMiss.Fold),
// which names a few shapes a side and counts the rest: a field's reason
// stays small however many values miss.
func fieldReasons(fields []strictField) []fieldReason {
	var out []fieldReason
	// facts[i] is the refusal by patterns out[i] says, folded over each
	// place of its field; nil for a reason of another kind.
	var facts []*mismatch.PatternMiss
	at := map[string]int{} // a field's shape and patterns: its index in out
	for _, f := range fields {
		switch {
		case f.shape == "" || f.why == "":
		case f.pattern == nil:
			r := fieldReason{FieldReason: models.FieldReason{Field: f.shape, Why: f.why}, clock: f.clock}
			if !slices.Contains(out, r) {
				out, facts = append(out, r), append(facts, nil)
			}
		default:
			key := strings.Join(append([]string{f.shape}, f.pattern.Patterns...), "\x00")
			if i, seen := at[key]; seen {
				facts[i].Fold(*f.pattern)
				continue
			}
			p := *f.pattern
			at[key] = len(out)
			out, facts = append(out, fieldReason{FieldReason: models.FieldReason{Field: f.shape}}), append(facts, &p)
		}
	}
	for i, p := range facts {
		if p != nil {
			out[i].Why = p.Why(out[i].Field)
		}
	}
	return out
}

// differsOf is the names of the fields that differ, as a reason names them
// (each strictField's shape: no part that may be a value), in the strict
// comparison's order, each once.
func differsOf(fields []strictField) []string {
	seen := map[string]bool{}
	var out []string
	for _, f := range fields {
		if f.shape != "" && !seen[f.shape] {
			seen[f.shape] = true
			out = append(out, f.shape)
		}
	}
	return out
}
