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
	"time"

	"go.keploy.io/server/v3/pkg/agent/containerkey"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/authid"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/pkg/variables"
	"go.uber.org/zap"
)

// Strict HTTP matching under the proven switch (design v14 row S1; §9's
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
	return d
}

// sameDestination reports whether a recorded request went where the live one
// goes: to the same container, under the same virtual host, when both
// reached a container; to the same authority when neither did, when only the
// recording did and it names its container by a key (a fixed-port
// dependency CI runs natively), or when only the live call did (a recording
// made without keys, which says nothing of containers). A recording whose
// container its key cannot name (ambiguous, or unreadable) answers no call:
// by address it could be any container Docker gave that address.
func sameDestination(live, rec destination) bool {
	switch {
	case rec.container && rec.key == "":
		return false
	case live.container && rec.container:
		return live.key != "" && containerkey.SameKey(rec.key, live.key, live.legacy) && sameVirtualHost(live.host, rec.host)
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

// strictServe answers the live request, under the proven switch, with the
// first recording in pool that is this very call (strictDiff), in the pool's
// order: the test's own mocks first. A request recorded several times answers
// with each of its recordings in turn (strictCursorPick). There is no lenient
// pass, no closest match and no fuzzy fallback (design v14 row S1): a call
// no recording is answers nothing, and the miss names what differs from the
// closest recording (diag.closest, diag.differs). retry is true when another
// connection took the recording first; comparedPool is the set the miss
// report says was compared.
func (h *HTTP) strictServe(ctx context.Context, input *req, pool, comparedPool []*models.Mock, mockDb integrations.MockMemDb, n strictNoise, statefulMocks bool) (served *models.Mock, diag *matchDiag, retry bool, err error) {
	return h.strictServeKnown(ctx, input, pool, comparedPool, mockDb, n, statefulMocks, false, false, false)
}

func (h *HTTP) strictServeKnown(ctx context.Context, input *req, pool, comparedPool []*models.Mock, mockDb integrations.MockMemDb, n strictNoise, statefulMocks, knownNoFits, knownNoConsumed, allowDynamic bool) (served *models.Mock, diag *matchDiag, retry bool, err error) {
	live := liveDestination(ctx, input)
	mockReplay := integrations.MockReplaySession(mockDb)
	if !provenswitch.On() && !mockReplay && !isDryMatch(ctx) {
		if own := ownedBy(ctx); own != nil {
			if tr := h.oneLoginCITrackerFor(mockDb); tr != nil {
				if extra := tr.matchingKeptForOwnLogin(input, live, own); len(extra) > 0 {
					pool = appendUniqueMocksByName(pool, extra)
					knownNoFits = false
				}
			}
		}
	}
	var (
		fits        []*models.Mock
		near        nearest
		cachedDiffs map[*models.Mock][]strictField
	)
	var (
		dynIx        *dynamicPoolBucketIndex
		uniformPlain bool
	)
	if !knownNoFits || h.verifying() {
		if !h.verifying() && allowDynamic && (len(pool) > 16 || (!testDisableLargeBodyFastPaths.Load() && len(input.body) >= 32<<10)) {
			if !isDryMatch(ctx) {
				dynIx = h.dynPoolIx.get(mockDb, pool, n)
			}
			if dynIx != nil && !envrewrite.Active(ctx) && n.absent == nil && n.absentNames == nil && input != nil && input.url != nil && len(dynIx.wildBucket(input.method)) == 0 {
				pk, _ := dynIx.exactPathBucket(input.method, input.url.Path, n)
				if sortedBucket, ok := dynIx.uniformPlainBucket(pk); ok && uniformBucketSameOwner(sortedBucket, ownedBy(ctx)) {
					if strictFitsMock(ctx, input, live, sortedBucket[0], n) {
						fits = sortedBucket
						uniformPlain = true
					}
				} else {
					fits, err = strictFitsFast(ctx, input, live, pool, mockDb, n, dynIx)
				}
			} else {
				fits, err = strictFitsFast(ctx, input, live, pool, mockDb, n, dynIx)
			}
			if len(fits) == 0 && err == nil {
				cachedDiffs = make(map[*models.Mock][]strictField)
			}
		} else {
			fits, near, cachedDiffs, err = strictFitsAndNear(ctx, input, live, pool, n, h.verifying(), allowDynamic)
		}
		if err != nil {
			return nil, nil, false, err
		}
	}
	if len(fits) > 0 && n.noiseEngine != nil && !hasExactHostAndLoginFit(fits, input, live, n) {
		if ndFits, ndErr := strictNoiseDetectFits(ctx, input, live, pool, mockDb, n); ndErr != nil {
			return nil, nil, false, ndErr
		} else if better := betterNoiseDetectCandidatesForWeakStrictFits(fits, ndFits, input, live, n); len(better) > 0 {
			own := ownedBy(ctx)
			betterMocks := make([]*models.Mock, 0, len(better))
			for _, bc := range better {
				if bc.mock != nil {
					betterMocks = append(betterMocks, bc.mock)
				}
			}
			if h.shouldEnforceHTTPOutsidePauseInStrict(mockDb, input, own, betterMocks, pool) {
				if pAct, pPicked, handled := h.decideHTTPOutsidePauseForStrict(ctx, input, live, pool, own, mockDb, n, betterMocks); handled {
					if pAct == integrations.OutsidePauseRefuse {
						return nil, &matchDiag{phase: models.MatchPhaseStrict, candidates: len(comparedPool), pool: comparedPool, live: &live, outsidePauseRefused: true}, false, nil
					}
					if pAct == integrations.OutsidePauseServe && pPicked != nil {
						wasUsedBeforeClaim := integrations.IsRecordingUsed(mockDb, pPicked)
						isReadCall := isReadOnlyHTTPInput(input)
						sv, claimed, cErr := h.claim(ctx, pPicked, mockDb, nil, nil)
						if cErr != nil {
							if !isReadCall {
								outsidePauseClaimsFor(mockDb).unreserve(pPicked.Name)
							}
							return nil, nil, false, cErr
						}
						if !claimed {
							if !isReadCall {
								outsidePauseClaimsFor(mockDb).unreserve(pPicked.Name)
								if wasUsedBeforeClaim {
									return nil, &matchDiag{phase: models.MatchPhaseStrict, candidates: len(comparedPool), pool: comparedPool, live: &live, outsidePauseRefused: true}, false, nil
								}
							}
							return nil, nil, true, nil
						}
						if st := servedInReplayFor(mockDb); st != nil {
							st.recordServedByLookalikeWithDateSig(pPicked.Name, liveReadDateSignature(input))
						}
						return sv, nil, false, nil
					}
				}
			}
			served, answered, retry, err := h.strictServeNoiseDetectFits(ctx, input, live, better, own, mockDb, n, statefulMocks, nil)
			if answered != nil {
				return nil, &matchDiag{phase: models.MatchPhaseExhausted, candidates: len(comparedPool), pool: comparedPool, live: &live, answered: answered}, false, nil
			}
			return served, nil, retry, err
		}
	}
	var markedExactFits []*models.Mock
	hadMarkedNonExactPoolFit := false
	hasOwnMarkedPoolFit := false
	if len(fits) > 0 && !isDryMatch(ctx) && !n.noiseStrict && !envrewrite.Active(ctx) {
		hasMarkedFit := false
		for _, fm := range fits {
			if hasAnyNoiseMarks(fm, n) {
				hasMarkedFit = true
				break
			}
		}
		if hasMarkedFit {
			unmaskedN := unmaskedStrictNoise(n)
			trueExact := make([]*models.Mock, 0, len(fits))
			for _, fm := range fits {
				if !hasAnyNoiseMarks(fm, n) || strictFitsMock(ctx, input, live, fm, unmaskedN) {
					trueExact = append(trueExact, fm)
				}
			}
			var ownMarkedFits []*models.Mock
			if len(trueExact) > 0 {
				if own := ownedBy(ctx); own != nil {
					hasOwnExact := false
					for _, te := range trueExact {
						if own(te) {
							hasOwnExact = true
							break
						}
					}
					if !hasOwnExact {
						for _, fm := range fits {
							if own(fm) && !fm.TestModeInfo.Concurrent &&
								(len(fm.Spec.ReqBodyNoise) == 0 || strictFitsMock(ctx, input, live, mockWithoutReqBodyNoise(fm), n)) {
								ownMarkedFits = append(ownMarkedFits, fm)
							}
						}
					}
				}
			}
			if len(ownMarkedFits) > 0 {
				// User-marked own unused recordings take precedence over a
				// non-own recording from another test or session.
				fits = ownMarkedFits
			} else if len(trueExact) == 0 {
				hadMarkedNonExactPoolFit = true
				if own := ownedBy(ctx); own != nil {
					for _, fm := range fits {
						if own(fm) && !fm.TestModeInfo.Concurrent {
							hasOwnMarkedPoolFit = true
							break
						}
					}
				}
				if hasURLRedaction() {
					rFits, minSlots := preferFewerRedactedURLFits(input, fits, n.url)
					rFits = preferLatestStartupBoot(rFits, ownedBy(ctx), integrations.StartupCutoffOf(mockDb))
					if minSlots > 0 && ambiguousRedactedURLFits(input, rFits, n.url, minSlots) {
						return nil, nil, false, errAmbiguousRedactedURL
					}
				}
				if !isReadOnlyOrLookupHTTPInput(input) {
					kept := make([]*models.Mock, 0, len(fits))
					for _, fm := range fits {
						if skipLaterPauseConcurrentHTTPWrite(mockDb, input, fm) {
							continue
						}
						kept = append(kept, fm)
					}
					fits = kept
				}
				if allowDynamic {
					// All Exact Door fits relied on noise marks; send the pool
					// through ONE-DOOR ranking in strictDynamicValServe. Preserve
					// non-own ExactServing fits (background/worker recordings
					// matched via kept learned noise) as a fallback if dynamicval
					// does not handle them, subject to learned-mark Rules 1 to 5.
					if integrations.ExactServing(mockDb) {
						own := ownedBy(ctx)
						servedTracker := servedInReplayFor(mockDb)
						var nonOwnMarked []*models.Mock
						for _, fm := range fits {
							if own == nil || !own(fm) {
								// A used write recording never answers a write with
								// another value through a noise mark.
								if !isReadOnlyHTTPMock(fm) && (integrations.OutsideUsedBetween(mockDb, fm.Name) ||
									(servedTracker != nil && servedTracker.wasServedInReplay(fm.Name))) {
									continue
								}
								nonOwnMarked = append(nonOwnMarked, fm)
							}
						}
						markedExactFits = h.filterStrictFitsByLearnedMarkRules(ctx, input, live, nonOwnMarked, pool, mockDb, n)
					}
					fits = nil
					uniformPlain = false
					cachedDiffs = make(map[*models.Mock][]strictField)
				} else if len(fits) > 0 && !mockReplay && !integrations.LearnEnded(mockDb) {
					fits = h.filterStrictFitsByLearnedMarkRules(ctx, input, live, fits, pool, mockDb, n)
					if len(fits) > 0 {
						r139Served, r139RefuseUnstarted, r139Err := h.tryServeExactLiteralFromSet(ctx, input, live, mockDb, n, ownedBy(ctx), false, hasOwnMarkedPoolFit)
						if r139Err != nil {
							return nil, nil, false, r139Err
						}
						if r139Served != nil {
							return r139Served, nil, false, nil
						}
						if r139RefuseUnstarted {
							return nil, &matchDiag{phase: models.MatchPhaseStrict, candidates: len(comparedPool), pool: comparedPool, live: &live}, false, nil
						}
					}
				} else if len(fits) > 0 {
					fits = h.filterStrictFitsByLearnedMarkRules(ctx, input, live, fits, pool, mockDb, n)
				}
			} else {
				fits = trueExact
			}
		}
	}
	if len(fits) == 0 {
		// Dry matches on answeredOnly (ownCall / extraCallOf) test exact
		// equality only: an exactly equal background/start-up recording always
		// wins over an own look-alike, and an answered recording of one ID
		// never counts as an extra call for another ID.
		if isDryMatch(ctx) {
			return nil, &matchDiag{phase: models.MatchPhaseStrict, candidates: len(comparedPool), pool: comparedPool, live: &live}, false, nil
		}
		// Row 139 first-pass exact-literal-including-marked lookup across the
		// whole recorded set (never from an unstarted future test) BEFORE any
		// marked or dynamic/changed fit can shift answers onto another call.
		if !isBucketRepeatableRead(ctx) && !mockReplay && !n.noiseStrict && !envrewrite.Active(ctx) && !integrations.LearnEnded(mockDb) {
			r139Served, r139RefuseUnstarted, r139Err := h.tryServeExactLiteralFromSet(ctx, input, live, mockDb, n, ownedBy(ctx), hadMarkedNonExactPoolFit && len(markedExactFits) == 0, hasOwnMarkedPoolFit)
			if r139Err != nil {
				return nil, nil, false, r139Err
			}
			if r139Served != nil {
				return r139Served, nil, false, nil
			}
			if r139RefuseUnstarted {
				return nil, &matchDiag{phase: models.MatchPhaseStrict, candidates: len(comparedPool), pool: comparedPool, live: &live}, false, nil
			}
		}
		if dynIx == nil {
			dynIx = h.dynPoolIx.get(mockDb, pool, n)
		}
		// Recordings differing only in JSON array element order represent the
		// same request (list-order rule). Owned reordered recordings run before
		// the repeat door so a second write recorded with two element orders
		// claims the remaining unused own recording instead of being refused.
		var deferredAOFits []*models.Mock
		var deferredAOField string
		exactElsewhereChecked := false
		exactElsewhere := false
		exactN := n
		if !n.noiseStrict {
			exactN = unmaskedStrictNoise(n)
		}
		isKnownElsewhere := func() bool {
			if !exactElsewhereChecked {
				exactElsewhereChecked = true
				exactElsewhere = h.hasExactCallElsewhereInSet(ctx, input, live, mockDb, exactN)
			}
			return exactElsewhere
		}
		if !mockReplay && (dynIx == nil || dynIx.hasArrayBody) {
			aoFits, aoField, aoOK, aoErr := strictArrayOrderUniqueFits(ctx, input, live, pool, ownedBy(ctx), exactN, mockDb)
			if aoErr != nil {
				return nil, nil, false, aoErr
			}
			if !aoOK && !n.noiseStrict {
				hasPoolNoiseMarks := hasGlobalNoiseMarkings(n)
				if !hasPoolNoiseMarks {
					for _, pm := range pool {
						if pm != nil && (len(pm.Spec.ReqBodyNoise) > 0 || httpMockHasRequestNoise(pm)) {
							hasPoolNoiseMarks = true
							break
						}
					}
				}
				if hasPoolNoiseMarks {
					if markedAO, markedField, markedOK, markedErr := strictArrayOrderUniqueFits(ctx, input, live, pool, ownedBy(ctx), n, mockDb); markedErr != nil {
						return nil, nil, false, markedErr
					} else if markedOK && len(markedAO) == 1 {
						aoFits, aoField, aoOK = markedAO, markedField, true
					}
				}
			}
			if aoOK && !isKnownElsewhere() {
				own := ownedBy(ctx)
				if h.shouldEnforceHTTPOutsidePauseInStrict(mockDb, input, own, aoFits, pool) {
					deferredAOFits, deferredAOField = aoFits, aoField
				} else if own == nil || own(aoFits[0]) {
					served, answered, retry, err := h.strictServeArrayOrderFits(ctx, input, live, aoFits, aoField, own, mockDb, n, statefulMocks)
					if answered != nil {
						return nil, &matchDiag{phase: models.MatchPhaseExhausted, candidates: len(comparedPool), pool: comparedPool, live: &live, answered: answered}, false, nil
					}
					return served, nil, retry, err
				} else {
					deferredAOFits, deferredAOField = aoFits, aoField
				}
			}
		}
		sieve := newStrictSieve(input, n)
		hasEnv := envrewrite.Active(ctx)
		// Door order: before any non-exact look-alike stage (binary,
		// masked-path, noise-detect, dynamicval), check whether this exact LIVE
		// call was already answered earlier in the open test:
		//  - answers served via look-alike matching are filed under their live
		//    request values (never under their recorded values), so a recording
		//    claimed by a look-alike is used and not treated as an earlier
		//    answer for a different live call that happens to equal its
		//    recorded values;
		//  - GET/HEAD repeats get their own last answer;
		//  - repeated writes first try an unused own app-made recording and
		//    otherwise refuse while unclear recordings stay unspent.
		if handled, repServed, repDiag, repRetry, repErr := h.strictTryRepeat(
			ctx, input, live, pool, comparedPool, mockDb, sieve, exactN, n,
			statefulMocks, knownNoConsumed, allowDynamic, mockReplay, markedExactFits, cachedDiffs,
		); handled {
			return repServed, repDiag, repRetry, repErr
		}
		// Door order: at app start (before the first test), check the shared
		// exact disk store before any similarity or changed-value pass runs.
		// An error means "unknown" and falls through without closing the conn.
		if !mockReplay && !isDryMatch(ctx) && h.isHTTPOutsideTestAnyMode(mockDb, baseStoreOf(ctx, mockDb)) {
			diskHit, diskErr := h.tryFindExactAppStartDiskMock(ctx, mockDb, input, live, nil)
			if diskErr != nil {
				if h.Logger != nil {
					h.Logger.Debug("app-start exact disk lookup fell through on error", zap.Error(diskErr))
				}
			} else if diskHit != nil {
				return diskHit, nil, false, nil
			}
		}
		// Door order: an exact background/start-up recording (when not already
		// included in pool) also beats look-alike stages; return miss so
		// tryExactBackground serves the equal background recording.
		if !mockReplay && !integrations.ExactServing(mockDb) && integrations.S12Background(mockDb) {
			for _, bm := range integrations.Background(mockDb, models.HTTP) {
				if bm == nil || bm.Spec.HTTPReq == nil || hasVariables(bm) {
					continue
				}
				if string(bm.Spec.HTTPReq.Method) != input.method {
					continue
				}
				if !hasEnv && !sieve.mayBe(bm) {
					continue
				}
				if strictFitsMock(ctx, input, live, bm, n) {
					return nil, &matchDiag{phase: models.MatchPhaseStrict, candidates: len(comparedPool), pool: comparedPool, live: &live}, false, nil
				}
			}
		}
		if len(deferredAOFits) > 0 && !isKnownElsewhere() {
			own := ownedBy(ctx)
			if h.shouldEnforceHTTPOutsidePauseInStrict(mockDb, input, own, deferredAOFits, pool) {
				if pAct, pPicked, handled := h.decideHTTPOutsidePauseForStrict(ctx, input, live, pool, own, mockDb, n, deferredAOFits); handled {
					if pAct == integrations.OutsidePauseRefuse {
						return nil, &matchDiag{phase: models.MatchPhaseStrict, candidates: len(comparedPool), pool: comparedPool, live: &live, outsidePauseRefused: true}, false, nil
					}
					if pAct == integrations.OutsidePauseServe && pPicked != nil {
						wasUsedBeforeClaim := integrations.IsRecordingUsed(mockDb, pPicked)
						isReadCall := isReadOnlyHTTPInput(input)
						sv, claimed, cErr := h.claim(ctx, pPicked, mockDb, nil, nil)
						if cErr != nil {
							if !isReadCall {
								outsidePauseClaimsFor(mockDb).unreserve(pPicked.Name)
							}
							return nil, nil, false, cErr
						}
						if !claimed {
							if !isReadCall {
								outsidePauseClaimsFor(mockDb).unreserve(pPicked.Name)
								if wasUsedBeforeClaim {
									return nil, &matchDiag{phase: models.MatchPhaseStrict, candidates: len(comparedPool), pool: comparedPool, live: &live, outsidePauseRefused: true}, false, nil
								}
							}
							return nil, nil, true, nil
						}
						if st := servedInReplayFor(mockDb); st != nil {
							st.recordServedByLookalikeWithDateSig(pPicked.Name, liveReadDateSignature(input))
						}
						h.emitArrayOrderNoticeOnce(mockDb, input, sv, deferredAOField)
						return sv, nil, false, nil
					}
				}
			}
			served, answered, retry, err := h.strictServeArrayOrderFits(ctx, input, live, deferredAOFits, deferredAOField, own, mockDb, n, statefulMocks)
			if answered != nil {
				return nil, &matchDiag{phase: models.MatchPhaseExhausted, candidates: len(comparedPool), pool: comparedPool, live: &live, answered: answered}, false, nil
			}
			return served, nil, retry, err
		}
		if !mockReplay {
			if binFits, binErr := strictBinaryBodyFitsIndexed(ctx, input, live, pool, ownedBy(ctx), mockDb, n, dynIx); binErr != nil {
				return nil, nil, false, binErr
			} else if len(binFits) > 0 && !isKnownElsewhere() {
				served, answered, retry, err := h.strictServeBinaryBodyFits(ctx, input, live, binFits, ownedBy(ctx), mockDb, n, statefulMocks)
				if answered != nil {
					return nil, &matchDiag{phase: models.MatchPhaseExhausted, candidates: len(comparedPool), pool: comparedPool, live: &live, answered: answered}, false, nil
				}
				return served, nil, retry, err
			}
		}
		if !mockReplay && (dynIx == nil || dynIx.hasPIIMasked) {
			if mpFits, mpZeroDiff, mpOK, mpErr := strictMaskedPathUniqueFitsWithZero(ctx, input, live, pool, ownedBy(ctx), mockDb, n); mpErr != nil {
				return nil, nil, false, mpErr
			} else if mpOK && !isKnownElsewhere() && (!mpZeroDiff || !allowDynamic || n.noiseStrict) {
				served, answered, retry, err := h.strictServeMaskedPathFits(ctx, input, live, mpFits, ownedBy(ctx), mockDb, n, statefulMocks)
				if answered != nil {
					return nil, &matchDiag{phase: models.MatchPhaseExhausted, candidates: len(comparedPool), pool: comparedPool, live: &live, answered: answered}, false, nil
				}
				return served, nil, retry, err
			}
		}
		if n.noiseEngine != nil {
			if ndFits, ndErr := strictNoiseDetectFits(ctx, input, live, pool, mockDb, n); ndErr != nil {
				return nil, nil, false, ndErr
			} else if len(ndFits) > 0 && !isKnownElsewhere() {
				own := ownedBy(ctx)
				ndMocks := make([]*models.Mock, 0, len(ndFits))
				for _, nc := range ndFits {
					if nc.mock != nil {
						ndMocks = append(ndMocks, nc.mock)
					}
				}
				if h.shouldEnforceHTTPOutsidePauseInStrict(mockDb, input, own, ndMocks, pool) {
					if pAct, pPicked, handled := h.decideHTTPOutsidePauseForStrict(ctx, input, live, pool, own, mockDb, n, ndMocks); handled {
						if pAct == integrations.OutsidePauseRefuse {
							return nil, &matchDiag{phase: models.MatchPhaseStrict, candidates: len(comparedPool), pool: comparedPool, live: &live, outsidePauseRefused: true}, false, nil
						}
						if pAct == integrations.OutsidePauseServe && pPicked != nil {
							wasUsedBeforeClaim := integrations.IsRecordingUsed(mockDb, pPicked)
							isReadCall := isReadOnlyHTTPInput(input)
							sv, claimed, cErr := h.claim(ctx, pPicked, mockDb, nil, nil)
							if cErr != nil {
								if !isReadCall {
									outsidePauseClaimsFor(mockDb).unreserve(pPicked.Name)
								}
								return nil, nil, false, cErr
							}
							if !claimed {
								if !isReadCall {
									outsidePauseClaimsFor(mockDb).unreserve(pPicked.Name)
									if wasUsedBeforeClaim {
										return nil, &matchDiag{phase: models.MatchPhaseStrict, candidates: len(comparedPool), pool: comparedPool, live: &live, outsidePauseRefused: true}, false, nil
									}
								}
								return nil, nil, true, nil
							}
							if st := servedInReplayFor(mockDb); st != nil {
								st.recordServedByLookalikeWithDateSig(pPicked.Name, liveReadDateSignature(input))
							}
							return sv, nil, false, nil
						}
					}
				}
				served, answered, retry, err := h.strictServeNoiseDetectFits(ctx, input, live, ndFits, own, mockDb, n, statefulMocks, nil)
				if answered != nil {
					return nil, &matchDiag{phase: models.MatchPhaseExhausted, candidates: len(comparedPool), pool: comparedPool, live: &live, answered: answered}, false, nil
				}
				return served, nil, retry, err
			}
		}
		var dynClockRefused bool
		if allowDynamic && !n.noiseStrict {
			var dynOut dynamicValOutcome
			served, answered, retry, err := h.strictDynamicValServeMode(ctx, input, live, pool, ownedBy(ctx), mockDb, n, statefulMocks, &near, cachedDiffs, false, &dynOut)
			if err != nil {
				return nil, nil, false, err
			}
			if answered != nil {
				return nil, &matchDiag{phase: models.MatchPhaseExhausted, candidates: len(comparedPool), pool: comparedPool, live: &live, answered: answered}, false, nil
			}
			if served != nil || retry {
				return served, nil, retry, nil
			}
			if dynOut.outsidePauseRefused {
				return nil, &matchDiag{phase: models.MatchPhaseStrict, candidates: len(comparedPool), pool: comparedPool, live: &live, outsidePauseRefused: true}, false, nil
			}
			dynClockRefused = dynOut.clockRefused
			if !dynOut.clockRefused && !dynOut.exactElsewhere && !isDryMatch(ctx) && !isKnownElsewhere() {
				if !mockReplay && !h.verifying() {
					if ldServed, ldRetry, ldErr := h.strictLastDoorServe(ctx, input, live, pool, ownedBy(ctx), mockDb, n, statefulMocks, dynOut.judged, cachedDiffs); ldErr != nil {
						return nil, nil, false, ldErr
					} else if ldRetry {
						return nil, nil, true, nil
					} else if ldServed != nil {
						return ldServed, nil, false, nil
					}
				}
				if n.noiseEngine != nil && n.noiseEngine.DetectionEnabled() && !n.noiseEngine.StrictEnabled() {
					if valFits, valMatchFn, valErr := h.strictNoiseDetectValueFits(ctx, input, live, pool, ownedBy(ctx), mockDb, n, statefulMocks); valErr != nil {
						return nil, nil, false, valErr
					} else if len(valFits) > 0 {
						served, answered, retry, err := h.strictServeNoiseDetectFits(ctx, input, live, valFits, ownedBy(ctx), mockDb, n, statefulMocks, valMatchFn)
						if answered != nil {
							return nil, &matchDiag{phase: models.MatchPhaseExhausted, candidates: len(comparedPool), pool: comparedPool, live: &live, answered: answered}, false, nil
						}
						return served, nil, retry, err
					}
				}
			}
		}
		if len(markedExactFits) > 0 {
			served, answered, retry, err := h.strictServeFits(ctx, input, live, markedExactFits, ownedBy(ctx), mockDb, n, statefulMocks)
			if answered != nil {
				return nil, &matchDiag{phase: models.MatchPhaseExhausted, candidates: len(comparedPool), pool: comparedPool, live: &live, answered: answered}, false, nil
			}
			if served != nil || retry || err != nil {
				return served, nil, retry, err
			}
		}
		if !mockReplay && !isDryMatch(ctx) && !n.noiseStrict {
			if reclaimed := h.strictReclaimWordStolenMock(ctx, input, live, ownedBy(ctx), mockDb, n); reclaimed != nil {
				return reclaimed, nil, false, nil
			}
		}
		if !mockReplay && !isDryMatch(ctx) && !n.noiseStrict && !dynClockRefused {
			served, answered, retry, err := h.trySoleOwnWrite(ctx, input, live, pool, ownedBy(ctx), mockDb, n, statefulMocks)
			if err != nil {
				return nil, nil, false, err
			}
			if answered != nil {
				return nil, &matchDiag{phase: models.MatchPhaseExhausted, candidates: len(comparedPool), pool: comparedPool, live: &live, answered: answered}, false, nil
			}
			if served != nil || retry {
				return served, nil, retry, nil
			}
		}
		if !isDryMatch(ctx) && !n.noiseStrict && !dynClockRefused {
			if fbServed, fbRetry, fbErr := h.strictMaskedOwnFallbackServe(ctx, input, live, pool, ownedBy(ctx), mockDb, n); fbErr != nil {
				return nil, nil, false, fbErr
			} else if fbRetry {
				return nil, nil, true, nil
			} else if fbServed != nil {
				return fbServed, nil, false, nil
			}
		}
		// A miss: if strictFitsAndNear already found a route-matching nearest
		// recording, reuse it instead of running strictDiff a second time over
		// every route candidate; otherwise run strictClosest (which stops at
		// the first single-difference route recording).
		if !near.route {
			near, err = strictClosestWithCache(ctx, input, live, pool, n, h.verifying(), cachedDiffs)
			if err != nil {
				return nil, nil, false, err
			}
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
	origFits := fits
	fits = filterOutsideToInsideClockFits(ctx, input, fits, ownedBy(ctx), mockDb, n)
	if len(fits) == 0 {
		diag := &matchDiag{
			phase:         models.MatchPhaseStrict,
			candidates:    len(comparedPool),
			pool:          comparedPool,
			live:          &live,
			closest:       origFits[0],
			schemaMatched: []*models.Mock{origFits[0]},
		}
		return nil, diag, false, nil
	}
	fits, wallHeaders, _ := h.filterLoginWallFits(ctx, input, live, fits, ownedBy(ctx), mockDb, n)
	if len(fits) == 0 {
		var wallDiffs []strictField
		if len(wallHeaders) > 0 {
			reason := models.FormatLoginWallRefusalReason(wallHeaders)
			wallDiffs = make([]strictField, 0, len(wallHeaders))
			for _, hdr := range wallHeaders {
				wallDiffs = append(wallDiffs, strictField{
					diff: models.MockFieldDiff{
						Path: "header." + hdr,
						Kind: models.DiffKindValueChanged,
					},
					why: reason,
				})
			}
		}
		diag := &matchDiag{
			phase:         models.MatchPhaseStrict,
			candidates:    len(comparedPool),
			pool:          comparedPool,
			live:          &live,
			closest:       origFits[0],
			differs:       wallDiffs,
			schemaMatched: []*models.Mock{origFits[0]},
		}
		return nil, diag, false, nil
	}
	if !mockReplay && allowDynamic && !isDryMatch(ctx) && !n.noiseStrict && requestHasClockDateOrTime(input) && clockMovedFromFits(fits, mockDb) {
		clkServed, clkAnswered, clkRetry, clkErr := h.strictClockDistanceOverrideFits(ctx, input, live, fits, pool, ownedBy(ctx), mockDb, n, statefulMocks, cachedDiffs)
		if clkErr != nil {
			return nil, nil, false, clkErr
		}
		if clkRetry {
			return nil, nil, true, nil
		}
		if clkAnswered != nil {
			return nil, &matchDiag{phase: models.MatchPhaseExhausted, candidates: len(comparedPool), pool: comparedPool, live: &live, answered: clkAnswered}, false, nil
		}
		if clkServed != nil {
			return clkServed, nil, false, nil
		}
	}
	served, answered, retry, err := h.strictServeFitsMode(ctx, input, live, fits, ownedBy(ctx), mockDb, n, statefulMocks, uniformPlain)
	if answered != nil {
		return nil, &matchDiag{phase: models.MatchPhaseExhausted, candidates: len(comparedPool), pool: comparedPool, live: &live, answered: answered}, false, nil
	}
	return served, nil, retry, err
}

// strictServeFits serves the live request with the first of fits, the
// recordings that are this very call in the pool's order, or with each in
// turn for a request recorded several times (strictCursorPick), own telling
// whose each is. answered is a stateful walk's miss (every recording of it
// has answered); retry is true when another connection took the recording
// first.
func (h *HTTP) strictServeFits(ctx context.Context, input *req, live destination, fits []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, n strictNoise, statefulMocks bool) (served *models.Mock, answered *answeredSequence, retry bool, err error) {
	return h.strictServeFitsMode(ctx, input, live, fits, own, mockDb, n, statefulMocks, false)
}

func (h *HTTP) strictServeFitsMode(ctx context.Context, input *req, live destination, fits []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, n strictNoise, statefulMocks bool, uniformPlain bool) (served *models.Mock, answered *answeredSequence, retry bool, err error) {
	var allFitsBeforeOwn []*models.Mock
	if !uniformPlain {
		var minRedactedSlots int
		fits, minRedactedSlots = preferFewerRedactedURLFits(input, fits, n.url)
		fits = preferLatestStartupBoot(fits, own, integrations.StartupCutoffOf(mockDb))
		if ambiguousRedactedURLFits(input, fits, n.url, minRedactedSlots) {
			return nil, nil, false, errAmbiguousRedactedURL
		}
		if own != nil {
			if len(fits) > 1 {
				var ownFits []*models.Mock
				for _, m := range fits {
					if own(m) {
						ownFits = append(ownFits, m)
					}
				}
				if len(ownFits) > 0 {
					allFitsBeforeOwn = fits
					fits = ownFits
				}
			}
		}
	}
	fits, outsidePins := filterOutsideToInsideClockFitsWithPins(ctx, input, fits, own, mockDb, n)
	if len(fits) == 0 {
		return nil, nil, false, nil
	}
	fits, _, loginTier := h.filterLoginWallFits(ctx, input, live, fits, own, mockDb, n)
	if len(fits) == 0 && len(allFitsBeforeOwn) > 0 {
		if nonOwnSame := h.filterSameLoginNonOwnFits(ctx, input, live, allFitsBeforeOwn, own, mockDb, n); len(nonOwnSame) > 0 {
			nonOwnSame = filterOutsideToInsideClockFits(ctx, input, nonOwnSame, own, mockDb, n)
			if len(nonOwnSame) > 0 {
				fits, _, loginTier = h.filterLoginWallFits(ctx, input, live, nonOwnSame, own, mockDb, n)
			}
		}
	}
	if len(fits) == 0 {
		return nil, nil, false, nil
	}
	var rollbackHeader func()
	var emitHeaderNotice func(*models.Mock)
	if uniformPlain && len(fits) > 1 {
		_, rollbackHeader, emitHeaderNotice = h.rankHeaderFits(input, live, fits[:1], own, mockDb, n)
	} else {
		fits, rollbackHeader, emitHeaderNotice = h.rankFitsWithLoginPolicy(input, live, fits, own, mockDb, n)
	}
	if !uniformPlain && !n.noiseStrict && len(fits) > 1 && len(input.body) > 0 {
		fits = narrowFitsByWordSkeleton(ctx, mockDb, input, live, n, fits, nil, nil)
	}
	if len(fits) == 0 {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, nil, false, nil
	}
	// Exact-before-marked ordering and recorded-elsewhere guard:
	//  1. Unmasked exact fits across ALL visible pauses ALWAYS beat marked fits
	//     in the present pause (even when n.noiseStrict is set or marked rows
	//     appear alongside exact rows).
	//  2. When ONLY marked non-exact fits remain, step aside if another
	//     recording of the same shape (any pause, inside a test, or on disk)
	//     fits this call without needing a mark (dates by the clock rule).
	//  3. Within the winning tier (exact, or marked when zero exact fits exist),
	//     prefer the present pause first, then recorded order.
	if !isDryMatch(ctx) && len(fits) > 0 && (own == nil || !own(fits[0])) {
		if !uniformPlain {
			hasMarked := false
			for _, fm := range fits {
				if hasAnyNoiseMarks(fm, n) {
					hasMarked = true
					break
				}
			}
			if hasMarked {
				unmaskedN := unmaskedStrictNoise(n)
				unmaskedN.noiseStrict = false
				checkHdrLiteral := hasUserMarkedHeaderNoise(n)
				exactFits := make([]*models.Mock, 0, len(fits))
				for _, fm := range fits {
					if !hasAnyNoiseMarks(fm, n) ||
						(strictFitsMock(ctx, input, live, fm, unmaskedN) && (!checkHdrLiteral || mockMatchesUserMarkedHeadersLiterally(input, fm, n))) {
						exactFits = append(exactFits, fm)
					}
				}
				if len(exactFits) > 0 {
					fits = exactFits
				} else if !integrations.MockReplaySession(mockDb) && !isBucketNarrowed(ctx) {
					excl := make(map[string]struct{}, len(fits))
					for _, fm := range fits {
						if fm != nil && fm.Name != "" {
							excl[fm.Name] = struct{}{}
						}
					}
					if h.hasOtherUnmarkedSameShapeFitInSet(ctx, input, live, mockDb, n, excl) {
						if rollbackHeader != nil {
							rollbackHeader()
						}
						return nil, nil, false, nil
					}
				}
			}
		}
		if len(fits) > 0 {
			isReadLookup := isReadOnlyOrLookupHTTPInput(input)
			if isReadLookup || fits[0].TestModeInfo.Consume == models.ConsumeCursorSaturate {
				cur := fits
				if len(fits) > 1 {
					cur = preferHTTPPresentPauseExactReads(mockDb, fits, !isReadLookup)
				}
				if isReadLookup && len(cur) == len(fits) {
					if curP, schedP, hasP := integrations.CurrentPauseIndex(mockDb); hasP && schedP != nil && curP > 0 {
						hasCur := false
						for _, fm := range fits {
							if rp, placed := integrations.RecordingPauseIndex(schedP, fm); !placed || rp == curP {
								hasCur = true
								break
							}
						}
						if !hasCur {
							if lastSpent := findLastSpentPresentPauseExactRead(ctx, mockDb, input, live, n); lastSpent != nil {
								cur = []*models.Mock{lastSpent}
								statefulMocks = false
								ctx = context.WithValue(ctx, bucketRepeatableReadKey{}, true)
							}
						}
					}
				}
				fits = cur
			}
		}
	}
	// Own-test repeat BEFORE startup band, cross-host, or another known login:
	// when every remaining unused fit belongs to another host, another known
	// login (NOT an approved in-test/sequential renewal), or the non-owned
	// startup/session band (own != nil && !own(fits[0])), never steal it for a
	// repeated READ (GET/HEAD) in default strict mode when this test already
	// answered an exact non-message-delivery recording of this login and host.
	if len(fits) > 0 && (input.method == http.MethodGet || input.method == http.MethodHead) {
		fitsSameHost := sameDestination(live, recordedDestination(fits[0]))
		fitsOwned := own == nil || own(fits[0])
		fitsLoginCls, _, _ := classifyLoginForMock(input, fits[0], n)
		fitsOtherLogin := (fitsLoginCls == loginOtherKnown || (fitsLoginCls != loginSameKnown && !hasExactLoginMatch(input, fits[0]))) && loginTier != models.LoginReadTierOwnRenewal
		if !fitsSameHost || fitsOtherLogin || ((!provenswitch.On() || integrations.MockReplaySession(mockDb)) && !fitsOwned) {
			if h.hasConsumedExactMatch(ctx, input, live, mockDb, newStrictSieve(input, n), n, func(cm *models.Mock) bool {
				if !hasHTTPResponseOrSpilled(cm) || models.IsMessageDelivery(cm) {
					return false
				}
				cmSameHost := sameDestination(live, recordedDestination(cm))
				if fitsSameHost && !cmSameHost {
					return false
				}
				if !fitsSameHost && fitsOwned && !cmSameHost {
					return false
				}
				if fitsOtherLogin {
					if cmCls, _, _ := classifyLoginForMock(input, cm, n); cmCls == loginOtherKnown || (fitsLoginCls != loginOtherKnown && !hasExactLoginMatch(input, cm)) {
						return false
					}
				}
				return true
			}) {
				if rollbackHeader != nil {
					rollbackHeader()
				}
				return nil, nil, false, nil
			}
		}
	}
	var (
		picked *models.Mock
		commit func()
	)
	maskedBodySignIn := h.isMaskedBodySignInIndistinguishable(input, fits)
	exactPathStaged := !envrewrite.Active(ctx)
	if maskedBodySignIn {
		// When a masked recording hides the sign-in body token so the
		// recording cannot tell who is who, narrow to recordings sharing the
		// earliest candidate's recorded body. Multiple equal-body recordings
		// (e.g. a 503->200 retry under deterministic masking) still walk the
		// stateful cursor; distinct masked bodies stay pinned to the earliest
		// recording without advancing onto another user.
		ordered := earliestRecordedSameDest(live, fits)
		earliest := ordered[0]
		sameBody := filterSameRecordedBody(ordered, earliest)
		if len(sameBody) > 1 && statefulMocks && earliest.TestModeInfo.Consume == models.ConsumeCursorSaturate {
			targetBody := recordedBody(earliest.Spec.HTTPReq)
			member := func(m *models.Mock) bool {
				return m != nil && m.Spec.HTTPReq != nil && !hasVariables(m) &&
					string(m.Spec.HTTPReq.Method) == input.method &&
					bytes.Equal(recordedBody(m.Spec.HTTPReq), targetBody) &&
					strictFitsMock(ctx, input, live, m, n)
			}
			picked, commit, answered = h.strictCursorPickExactPathURL(sameBody, own, mockDb, statefulMocks, n.url, exactPathStaged, false, member)
			maskedBodySignIn = false
		} else {
			picked = earliest
		}
	} else if statefulMocks && fits[0].TestModeInfo.Consume == models.ConsumeCursorSaturate {
		if uniformPlain {
			member := func(m *models.Mock) bool {
				return !hasVariables(m) && string(m.Spec.HTTPReq.Method) == input.method && strictFitsMock(ctx, input, live, m, n)
			}
			picked, commit, answered = h.strictCursorPickExactPathURL(fits, own, mockDb, statefulMocks, n.url, exactPathStaged, true, member)
		} else {
			_, exactSeq := integrations.SequenceViewOf(mockDb)
			cs, hasCursor := mockDb.(integrations.MockCursor)
			isRead := input.method == http.MethodGet || input.method == http.MethodHead
			// Try the highest-ranked login-header preference group first; if its
			// stateful recordings are already used up, fall through to remaining
			// ranked candidates so login-token pairing stays a preference, never a
			// wall (saturating on the last in recorded order when all are served).
			remaining := fits
			pickedFromGroup := false
			for len(remaining) > 0 {
				chosenRef := remaining[0]
				chosenDest := recordedDestination(chosenRef)
				chosenPerson := h.cachedMockPerson(chosenRef)
				chosenCls, _, _ := classifyLoginForMock(input, chosenRef, n)
				sameGroup := make([]*models.Mock, 0, len(remaining))
				var otherGroup []*models.Mock
				for _, m := range remaining {
					if sameDestination(recordedDestination(m), chosenDest) &&
						sameLoginHeaderValues(m, chosenRef, n) &&
						h.cachedMockPerson(m) == chosenPerson {
						sameGroup = append(sameGroup, m)
					} else {
						otherGroup = append(otherGroup, m)
					}
				}
				if !exactSeq && hasCursor && len(otherGroup) > 0 {
					hasUnserved := false
					for _, m := range sameGroup {
						if m.TestModeInfo.Consume != models.ConsumeCursorSaturate || cs.MockCursorIndex(servedKeyFor(m, own != nil && own(m)), 2) == 0 {
							hasUnserved = true
							break
						}
					}
					if !hasUnserved {
						// Never skip an exhausted same-host recording to serve an
						// unused recording of ANOTHER host (same host always comes
						// first, including for repeated reads). Only advance across
						// login-token groups within the SAME destination, and never
						// cross from an exhausted exact-login write (or known-login
						// group) into another user's recording.
						liveH := buildLiveHeaderLower(input.header)
						chosenExactLogin := anyFitHasExactLogin([]*models.Mock{chosenRef}, liveH)
						var sameDestOther []*models.Mock
						otherHasUnserved := false
						for _, m := range otherGroup {
							if !sameDestination(recordedDestination(m), chosenDest) {
								continue
							}
							if cp := h.cachedMockPerson(m); chosenPerson != "" {
								if cp != "" && cp != chosenPerson {
									continue
								}
							} else if cp != "" {
								continue
							}
							if chosenCls == loginSameKnown {
								if cls, _, _ := classifyLoginForMock(input, m, n); cls == loginOtherKnown {
									continue
								}
							}
							if !isRead && chosenExactLogin {
								continue
							}
							sameDestOther = append(sameDestOther, m)
							if m.TestModeInfo.Consume != models.ConsumeCursorSaturate || cs.MockCursorIndex(servedKeyFor(m, own != nil && own(m)), 2) == 0 {
								otherHasUnserved = true
							}
						}
						if otherHasUnserved {
							remaining = sameDestOther
							continue
						}
						// All eligible groups on chosenDest are already served
						// (saturation). When the live call's login header is NOT an
						// exact match to chosenRef (a renewed/fresh token that
						// walked across recorded tokens on the same destination),
						// saturate on the last eligible recording for chosenDest in
						// recorded order (never merging another known login for reads).
						if !hasExactLoginMatch(input, chosenRef) && len(sameDestOther) > 0 {
							sameDest := make([]*models.Mock, 0, len(sameGroup)+len(sameDestOther))
							sameDest = append(sameDest, sameGroup...)
							sameDest = append(sameDest, sameDestOther...)
							sort.SliceStable(sameDest, func(i, j int) bool {
								ti, tj := sameDest[i].Spec.ReqTimestampMock, sameDest[j].Spec.ReqTimestampMock
								if !ti.Equal(tj) {
									return ti.Before(tj)
								}
								return sameDest[i].Name < sameDest[j].Name
							})
							picked = sameDest[len(sameDest)-1]
							pickedFromGroup = true
							break
						}
					}
				}
				if len(sameGroup) > 1 && hasBodyNoiseMarksInFits(sameGroup, n) {
					sameGroup = preferHigherTextOverlapInTopTier(ctx, mockDb, input, live, sameGroup, own, n)
				}
				member := func(m *models.Mock) bool {
					if h.cachedMockPerson(m) != chosenPerson {
						return false
					}
					return !hasVariables(m) && string(m.Spec.HTTPReq.Method) == input.method && sameDestination(recordedDestination(m), chosenDest) && sameLoginHeaderValues(m, chosenRef, n) && strictFitsMock(ctx, input, live, m, n)
				}
				picked, commit, answered = h.strictCursorPickExactPathURL(sameGroup, own, mockDb, statefulMocks, n.url, exactPathStaged, false, member)
				if answered == nil {
					pickedFromGroup = true
					break
				}
				// Under exact serving, a repeated call of a known or exact-login
				// write must never fall through to another user's recordings.
				if !isRead && anyFitHasExactLogin([]*models.Mock{chosenRef}, buildLiveHeaderLower(input.header)) {
					remaining = nil
				} else if chosenPerson != "" {
					var filteredOther []*models.Mock
					for _, m := range otherGroup {
						if cp := h.cachedMockPerson(m); cp == "" || cp == chosenPerson {
							filteredOther = append(filteredOther, m)
						}
					}
					remaining = filteredOther
				} else if chosenCls == loginSameKnown {
					var filteredOther []*models.Mock
					for _, m := range otherGroup {
						if cls, _, _ := classifyLoginForMock(input, m, n); cls != loginOtherKnown {
							filteredOther = append(filteredOther, m)
						}
					}
					remaining = filteredOther
				} else {
					remaining = otherGroup
				}
			}
			if !pickedFromGroup && !exactSeq {
				member := func(m *models.Mock) bool {
					return !hasVariables(m) && string(m.Spec.HTTPReq.Method) == input.method && strictFitsMock(ctx, input, live, m, n)
				}
				picked, commit, answered = h.strictCursorPickExactPathURL(fits, own, mockDb, statefulMocks, n.url, exactPathStaged, false, member)
			}
		}
	} else {
		if !uniformPlain && len(fits) > 1 && hasBodyNoiseMarksInFits(fits, n) {
			fits = preferHigherTextOverlapInTopTier(ctx, mockDb, input, live, fits, own, n)
		}
		member := func(m *models.Mock) bool {
			return !hasVariables(m) && string(m.Spec.HTTPReq.Method) == input.method && strictFitsMock(ctx, input, live, m, n)
		}
		picked, commit, answered = h.strictCursorPickExactPathURL(fits, own, mockDb, statefulMocks, n.url, exactPathStaged, false, member)
		if answered == nil && picked != nil && len(fits) > 1 &&
			picked.TestModeInfo.Consume == models.ConsumeReuse && requestHasClockDateOrTime(input) {
			if st := servedInReplayFor(mockDb); st != nil && st.wasServedInReplay(picked.Name) {
				pickedDest := recordedDestination(picked)
				for _, f := range fits {
					if f == nil || f == picked || st.wasServedInReplay(f.Name) {
						continue
					}
					if sameDestination(recordedDestination(f), pickedDest) && sameLoginHeaderValues(f, picked, n) {
						picked = f
						commit = nil
						break
					}
				}
			}
		}
		// Legacy unstated-lifetime outside recordings are promoted to
		// LifetimeSession + ConsumeCursorSaturate (so they remain in the pool
		// across ServeExactPool view rotations after a test closes). When the
		// view's fresh cursor restarts at fits[0] in a post-test gap even
		// though fits[0] was already served earlier in this replay, advance
		// past already-served recordings and saturate on the last matching one.
		if answered == nil && picked != nil && len(fits) > 1 &&
			integrations.OutsideTestView(mockDb) &&
			picked.TestModeInfo.Lifetime == models.LifetimeSession &&
			picked.TestModeInfo.Consume == models.ConsumeCursorSaturate {
			if st := servedInReplayFor(mockDb); st != nil && st.wasServedInReplay(picked.Name) {
				pickedDest := recordedDestination(picked)
				var firstUnserved, lastSame *models.Mock
				for _, f := range fits {
					if f == nil || f.TestModeInfo.Consume != models.ConsumeCursorSaturate {
						continue
					}
					if !sameDestination(recordedDestination(f), pickedDest) || !sameLoginHeaderValues(f, picked, n) {
						continue
					}
					lastSame = f
					if firstUnserved == nil && !st.wasServedInReplay(f.Name) {
						firstUnserved = f
					}
				}
				if firstUnserved != nil {
					picked = firstUnserved
					commit = nil
				} else if lastSame != nil {
					picked = lastSame
					commit = nil
				}
			}
		}
	}
	if answered != nil {
		if !provenswitch.On() && answered.lastMock != nil &&
			isReadOnlyOrLookupHTTPInput(input) &&
			(own == nil || !own(answered.lastMock)) &&
			integrations.IsOutsideEveryTestRecording(mockDb, answered.lastMock) &&
			!integrations.OwnRepeat(mockDb) &&
			!integrations.RefusesAnswer(mockDb, answered.lastMock) &&
			(answered.lastMock.TestModeInfo.Consume == models.ConsumeCursorSaturate || answered.lastMock.TestModeInfo.Lifetime == models.LifetimeSession) {
			picked = answered.lastMock
			commit = nil
			answered = nil
			ctx = context.WithValue(ctx, bucketRepeatableReadKey{}, true)
		} else {
			if rollbackHeader != nil {
				rollbackHeader()
			}
			return nil, answered, false, nil
		}
	}
	if ledgerKey, isCrossUnseen := h.oneLoginCICrossServeKey(ctx, input, live, picked, own, mockDb, n); isCrossUnseen {
		if !httpFinalMayServe(ctx, mockDb, input, picked, fits) {
			if rollbackHeader != nil {
				rollbackHeader()
			}
			return nil, nil, false, nil
		}
		if tr := h.oneLoginCITrackerFor(mockDb); tr != nil {
			if !tr.tryClaimForLiveLogin(ledgerKey, picked.Name, isReadOnlyHTTPMock(picked)) {
				if rollbackHeader != nil {
					rollbackHeader()
				}
				return nil, nil, true, nil
			}
			tr.keepForOwnLogin(picked)
		}
		if dbUsed := integrations.ServingIn(ctx, mockDb); dbUsed != nil {
			_ = dbUsed.MarkMockAsUsed(*picked)
		}
		served, respErr := withResponse(picked)
		if respErr != nil {
			if rollbackHeader != nil {
				rollbackHeader()
			}
			return nil, nil, false, respErr
		}
		if emitHeaderNotice != nil {
			emitHeaderNotice(served)
		} else {
			emitOneLoginCINoticeOnce(h.Logger, h.headerPreferencePairsFor(mockDb), input, served, n)
		}
		return served, nil, false, nil
	}
	claimCtx := ctx
	if !provenswitch.On() && !integrations.ExactServing(mockDb) &&
		(maskedBodySignIn || (isReadOnlyHTTPMock(picked) && !mockHasDifferingLoginHeader(input, picked, n))) {
		// Restore exact-only repeat for per-test stateful READ recordings
		// (GET/HEAD and known read-only POSTs such as GraphQL queries,
		// Elasticsearch _search/_count, and DynamoDB GetItem/Query/Scan --
		// never writes or message deliveries), and for masked indistinguishable
		// body-token sign-ins where the recording cannot tell users apart
		// (matching 3.13.23 earliest-first), while keeping strict-proven
		// MissExtraCall semantics intact.
		claimCtx = context.WithValue(ctx, keepForRepeatsKey{}, true)
	}
	var claimed bool
	if tr := h.oneLoginCITrackerFor(mockDb); tr != nil && tr.consumeKeptForOwnLogin(picked.Name) {
		served, claimed, err = h.claim(claimCtx, picked, mockDb, nil, nil)
		if err == nil && !claimed {
			served, err = withResponse(picked)
			claimed = err == nil && served != nil
		}
	} else {
		served, claimed, err = h.claim(claimCtx, picked, mockDb, nil, nil)
	}
	if err != nil {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, nil, false, err
	}
	if !claimed {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, nil, true, nil
	}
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
	if commit != nil {
		commit()
	}
	commitOutsideClockPinForServed(mockDb, outsidePins, picked)
	if picked != nil && picked.TestModeInfo.Lifetime == models.LifetimePerTest && picked.TestModeInfo.Consume == models.ConsumeCursorSaturate {
		if cs, hasCursor := mockDb.(integrations.MockCursor); hasCursor {
			mk := "http-login-served:" + picked.Name
			if cs.MockCursorIndex(mk, 2) == 0 {
				cs.AdvanceMockCursor(mk, 0, 2)
			}
		}
	}
	if st := servedInReplayFor(mockDb); st != nil {
		st.recordServedWithDateSig(picked.Name, liveReadDateSignature(input))
		st.recordServedOwnExact(picked.Name)
		st.recordWordClaim(ctx, mockDb, input, picked)
	}
	if tr := h.oneLoginCITrackerFor(mockDb); tr != nil {
		if isOutsideLoginBodyRoute(input) {
			if liveP := extractLoginBodyPrincipal(input.body); liveP != "" {
				tr.noteBodyLoginPrincipal(loginBodyRouteKey(input), liveP)
			}
		}
		if !mockHasDifferingLoginHeader(input, picked, n) {
			host := live.host
			if host == "" {
				host = liveHost(input)
			}
			tr.recordServedOwnLogin(host, picked, func(lk string) bool {
				return n.header[lk] || len(n.headerPats[lk]) > 0
			})
		}
	}
	if served != nil && input.method != http.MethodGet && input.method != http.MethodHead && requestHasClockDateOrTime(input) {
		if bindingStore, testStamp, _ := dynamicValBindingsFor(mockDb); bindingStore != nil && testStamp != 0 {
			lk, hasLK := liveCallRepeatKey(input, live)
			bindingStore.recordExactWrite(testStamp, lk, hasLK, picked)
		}
	}
	if !uniformPlain && served != nil && (input.method == http.MethodGet || input.method == http.MethodHead) &&
		input.url != nil && (input.url.RawQuery != "" || len(input.body) > 0) {
		if bindingStore, testStamp, _ := dynamicValBindingsFor(mockDb); bindingStore != nil && testStamp != 0 {
			bindingStore.recordLiveServedRead(testStamp, input, live, picked, served, nil, true, integrations.AppClockNow(mockDb, time.Now().UTC()))
		}
	}
	if emitHeaderNotice != nil {
		emitHeaderNotice(served)
	} else if cls, recLbl, liveLbl := classifyLoginForMock(input, served, n); cls == loginOtherKnown {
		emitCrossLoginNoticeOnce(h.Logger, h.headerPreferencePairsFor(mockDb), input, served, recLbl, liveLbl)
	}
	recordHTTPMarkedBodyFieldDiffs(mockDb, input, served, n)
	return served, nil, false, nil
}

// strictTryRepeat checks whether this exact live call was already answered
// earlier in the open test (look-alike answer, app-made live read repeat, or
// consumed exact match / exact write) BEFORE any non-exact changed-value pass
// runs. Shared by both strictServeKnown and matchGiantStrict so giant routes
// enforce the exact same d1, d1, d2 repeat semantics (1, 1, 2 for reads;
// repeat write refused without stealing d2).
func (h *HTTP) strictTryRepeat(
	ctx context.Context,
	input *req,
	live destination,
	pool, comparedPool []*models.Mock,
	mockDb integrations.MockMemDb,
	sieve strictSieve,
	exactN, n strictNoise,
	statefulMocks, knownNoConsumed, allowDynamic, mockReplay bool,
	markedExactFits []*models.Mock,
	cachedDiffs map[*models.Mock][]strictField,
) (handled bool, served *models.Mock, diag *matchDiag, retry bool, err error) {
	bindingStore, testStamp, _ := dynamicValBindingsFor(mockDb)
	liveKey, hasLiveKey := liveCallRepeatKey(input, live)
	if prevEntry, hit := bindingStore.lookupLiveAnswer(testStamp, liveKey, hasLiveKey); hit {
		own := ownedBy(ctx)
		var savedDynAnswered *answeredSequence
		if input.method != "GET" && input.method != "HEAD" && allowDynamic && !n.noiseStrict {
			dynServed, dynAnswered, dynRetry, dynErr := h.strictDynamicValServeModeWithPrev(ctx, input, live, pool, own, mockDb, n, statefulMocks, nil, cachedDiffs, true, prevEntry.rec, nil)
			if dynErr != nil {
				return true, nil, nil, false, dynErr
			}
			if dynRetry {
				return true, nil, nil, true, nil
			}
			if dynServed != nil {
				return true, dynServed, nil, false, nil
			}
			savedDynAnswered = dynAnswered
		}
		nextUnused := selectNextUnusedLiveRepeatMock(prevEntry.rec, pool, own, mockDb)
		if nextUnused == nil && savedDynAnswered != nil {
			return true, nil, &matchDiag{phase: models.MatchPhaseExhausted, candidates: len(comparedPool), pool: comparedPool, live: &live, answered: savedDynAnswered}, false, nil
		}
		if nextUnused != nil {
			claimCtx := ctx
			if !provenswitch.On() && !integrations.ExactServing(mockDb) && (input.method == "GET" || input.method == "HEAD") {
				claimCtx = context.WithValue(ctx, keepForRepeatsKey{}, true)
			}
			servedNext, claimed, claimErr := h.claim(claimCtx, nextUnused, mockDb, nil, nil)
			if claimErr != nil {
				return true, nil, nil, false, claimErr
			}
			if !claimed {
				return true, nil, nil, true, nil
			}
			if servedNext != nil && len(prevEntry.pairs) > 0 {
				servedNext, _ = applyDynamicEchoes(h.Logger, servedNext, prevEntry.pairs)
			}
			if servedNext != nil {
				if cs, hasCursor := mockDb.(integrations.MockCursor); hasCursor {
					if prevEntry.rec != nil && (prevEntry.rec.TestModeInfo.Consume == models.ConsumeCursorSaturate || prevEntry.rec.TestModeInfo.Consume == models.ConsumeReuse) {
						pk := servedKeyFor(prevEntry.rec, own != nil && own(prevEntry.rec))
						if cs.MockCursorIndex(pk, 2) == 0 {
							cs.AdvanceMockCursor(pk, 0, 2)
						}
					}
					if nextUnused.TestModeInfo.Consume == models.ConsumeCursorSaturate || nextUnused.TestModeInfo.Consume == models.ConsumeReuse {
						nk := servedKeyFor(nextUnused, own != nil && own(nextUnused))
						if cs.MockCursorIndex(nk, 2) == 0 {
							cs.AdvanceMockCursor(nk, 0, 2)
						}
					}
				}
				bindingStore.recordLookalikeAnswer(testStamp, nextUnused.Name, liveKey, hasLiveKey, nextUnused, servedNext, prevEntry.pairs)
			}
			recordHTTPMarkedBodyFieldDiffs(mockDb, input, servedNext, n)
			return true, servedNext, nil, false, nil
		}
		isReusableStartup := prevEntry.rec != nil && (own == nil || !own(prevEntry.rec)) &&
			prevEntry.rec.TestModeInfo.Lifetime == models.LifetimeSession &&
			(prevEntry.rec.TestModeInfo.Consume == models.ConsumeReuse || prevEntry.rec.TestModeInfo.Consume == models.ConsumeCursorSaturate) &&
			models.ClassifyOutsideCall(prevEntry.rec) != models.OutsideCallWrite &&
			!models.IsMessageDelivery(prevEntry.rec) && !models.IsMessageDelivery(prevEntry.answered)
		isReusableBareClockWrite := prevEntry.rec != nil && prevEntry.answered != nil &&
			!isReadOnlyHTTPInput(input) &&
			(httpInputIsLockRenewal(input) || requestHasClockDateOrTime(input)) &&
			isHTTPDataFreeWrite(input, prevEntry.rec) &&
			!models.IsMessageDelivery(prevEntry.rec) && !models.IsMessageDelivery(prevEntry.answered)
		if (((input.method == "GET" || input.method == "HEAD") && !models.IsMessageDelivery(prevEntry.rec) && !models.IsMessageDelivery(prevEntry.answered)) || isReusableStartup || isReusableBareClockWrite) &&
			(prevEntry.rec == nil || httpFinalMayServe(ctx, mockDb, input, prevEntry.rec, pool)) {
			hydrated, err := withResponse(prevEntry.answered)
			if err != nil {
				return true, nil, nil, false, err
			}
			return true, hydrated, nil, false, nil
		}
		if allowDynamic && !n.noiseStrict {
			dynServed, dynAnswered, dynRetry, dynErr := h.strictDynamicValServeModeWithPrev(ctx, input, live, pool, own, mockDb, n, statefulMocks, nil, cachedDiffs, true, prevEntry.rec, nil)
			if dynErr != nil {
				return true, nil, nil, false, dynErr
			}
			if dynRetry {
				return true, nil, nil, true, nil
			}
			if dynAnswered != nil {
				return true, nil, &matchDiag{phase: models.MatchPhaseExhausted, candidates: len(comparedPool), pool: comparedPool, live: &live, answered: dynAnswered}, false, nil
			}
			if dynServed != nil {
				return true, dynServed, nil, false, nil
			}
		}
		return true, nil, &matchDiag{phase: models.MatchPhaseExhausted, candidates: len(comparedPool), pool: comparedPool, live: &live}, false, nil
	}
	if !mockReplay && allowDynamic && !n.noiseStrict && (input.method == "GET" || input.method == "HEAD") {
		if prevRead, hit := h.lookupAppMadeLiveReadRepeat(ctx, input, live, mockDb, n); hit {
			own := ownedBy(ctx)
			nextUnused := h.selectNextUnusedAppMadeRepeatMock(ctx, prevRead.rec, pool, own, mockDb, n)
			if nextUnused != nil {
				baseOpts, _, _ := httpDynamicValOptions(mockDb)
				baseOpts.AppZone = httpAppZoneOf(ctx)
				evalOpts := baseOpts
				evalOpts.RecordedAt = recordedTimestampOf(nextUnused)
				evalOpts.ClockZonePin = baseOpts.ClockZonePin.Clone()
				bindings := bindingStore.snapshot(testStamp)
				var livePath, liveRawQuery string
				var liveQuery url.Values
				if input.url != nil {
					livePath = input.url.Path
					liveRawQuery = input.url.RawQuery
					liveQuery = input.url.Query()
				}
				diffNext := nextUnused
				if len(nextUnused.Spec.ReqBodyNoise) > 0 {
					lctx := h.newHTTPLearnedMarkContext(ctx, input, live, mockDb, pool, nil)
					effNoise := h.filterLearnedNoiseMapForCandidate(nextUnused, nextUnused.Spec.ReqBodyNoise, n, lctx)
					diffNext = mockWithEffectiveReqBodyNoise(nextUnused, effNoise)
				}
				nextDiffs := strictDiff(ctx, input, live, diffNext, n)
				nextCtx := withLazyHTTPRule5ForStore(ctx, mockDb, pool, input)
				nextCand, nextOK := evalCandidateDynamicDiffs(nextCtx, input, livePath, liveRawQuery, liveQuery, diffNext, n, nextDiffs, evalOpts, bindings)
				if nextOK {
					claimCtx := ctx
					if !provenswitch.On() && !integrations.ExactServing(mockDb) {
						claimCtx = context.WithValue(ctx, keepForRepeatsKey{}, true)
					}
					servedNext, claimed, claimErr := h.claim(claimCtx, nextUnused, mockDb, nil, nil)
					if claimErr != nil {
						return true, nil, nil, false, claimErr
					}
					if !claimed {
						return true, nil, nil, true, nil
					}
					if servedNext != nil {
						baseOpts.ClockZonePin.CommitFrom(evalOpts.ClockZonePin)
						if cs, hasCursor := mockDb.(integrations.MockCursor); hasCursor {
							if prevRead.rec != nil && (prevRead.rec.TestModeInfo.Consume == models.ConsumeCursorSaturate || prevRead.rec.TestModeInfo.Consume == models.ConsumeReuse) {
								pk := servedKeyFor(prevRead.rec, own != nil && own(prevRead.rec))
								if cs.MockCursorIndex(pk, 2) == 0 {
									cs.AdvanceMockCursor(pk, 0, 2)
								}
							}
							if nextUnused.TestModeInfo.Consume == models.ConsumeCursorSaturate || nextUnused.TestModeInfo.Consume == models.ConsumeReuse {
								nk := servedKeyFor(nextUnused, own != nil && own(nextUnused))
								if cs.MockCursorIndex(nk, 2) == 0 {
									cs.AdvanceMockCursor(nk, 0, 2)
								}
							}
						}
						if st := servedInReplayFor(mockDb); st != nil {
							st.recordServedWithDateSig(nextUnused.Name, liveReadDateSignature(input))
						}
						if bindingStore != nil && len(nextCand.pairs) > 0 {
							bindingStore.record(testStamp, nextCand.pairs)
						}
						if len(nextCand.pairs) > 0 {
							servedNext, _ = applyDynamicEchoes(h.Logger, servedNext, nextCand.pairs)
						}
						bindingStore.recordLookalikeAnswer(testStamp, nextUnused.Name, liveKey, hasLiveKey, nextUnused, servedNext, nextCand.pairs)
						bindingStore.recordLiveServedRead(testStamp, input, live, nextUnused, servedNext, nextCand.pairs, false, integrations.AppClockNow(mockDb, time.Now().UTC()))
						if nextCand.anyUnclear {
							recordHTTPUncertainAnswer(mockDb, servedNext.Name, nextCand, "", "")
						}
						recordHTTPMarkedBodyFieldDiffs(mockDb, input, servedNext, n)
					}
					return true, servedNext, nil, false, nil
				}
				// nextUnused exists in pool but failed dynamicval/binding
				// evaluation (e.g. a binding conflict on its recorded ID):
				// never bypass the conflict by returning prevRead.answered.
			} else if prevRead.rec == nil || httpFinalMayServe(ctx, mockDb, input, prevRead.rec, pool) {
				hydrated, err := withResponse(prevRead.answered)
				if err != nil {
					return true, nil, nil, false, err
				}
				return true, hydrated, nil, false, nil
			}
		}
	}
	var consumedEq *models.Mock
	if !knownNoConsumed {
		consumedEq = h.findConsumedExactMatch(ctx, input, live, mockDb, sieve, exactN, func(cm *models.Mock) bool {
			return hasHTTPResponseOrSpilled(cm) && !bindingStore.wasLookalikeClaim(testStamp, cm.Name)
		})
	}
	if consumedEq == nil && input.method != "GET" && input.method != "HEAD" && hasLiveKey && requestHasClockDateOrTime(input) {
		consumedEq = bindingStore.lookupExactWrite(testStamp, liveKey, hasLiveKey)
	}
	if consumedEq != nil {
		if input.method != "GET" && input.method != "HEAD" && allowDynamic && !n.noiseStrict {
			dynServed, dynAnswered, dynRetry, dynErr := h.strictDynamicValServeModeWithPrev(ctx, input, live, pool, ownedBy(ctx), mockDb, n, statefulMocks, nil, cachedDiffs, true, consumedEq, nil)
			if dynErr != nil {
				return true, nil, nil, false, dynErr
			}
			if dynRetry {
				return true, nil, nil, true, nil
			}
			if dynAnswered != nil {
				return true, nil, &matchDiag{phase: models.MatchPhaseExhausted, candidates: len(comparedPool), pool: comparedPool, live: &live, answered: dynAnswered}, false, nil
			}
			if dynServed != nil {
				return true, dynServed, nil, false, nil
			}
		}
		if len(markedExactFits) > 0 {
			var nonConflicting []*models.Mock
			for _, m := range markedExactFits {
				if !prevRepeatDateConflicts(consumedEq, m) {
					nonConflicting = append(nonConflicting, m)
				}
			}
			if len(nonConflicting) > 0 {
				served, answered, retry, err := h.strictServeFits(ctx, input, live, nonConflicting, ownedBy(ctx), mockDb, n, statefulMocks)
				if answered != nil {
					return true, nil, &matchDiag{phase: models.MatchPhaseExhausted, candidates: len(comparedPool), pool: comparedPool, live: &live, answered: answered}, false, nil
				}
				if served != nil || retry || err != nil {
					return true, served, nil, retry, err
				}
			}
			if !mockReplay && !isDryMatch(ctx) && !n.noiseStrict {
				if reclaimed := h.strictReclaimWordStolenMock(ctx, input, live, ownedBy(ctx), mockDb, n); reclaimed != nil {
					return true, reclaimed, nil, false, nil
				}
			}
		}
		if !models.IsMessageDelivery(consumedEq) && !integrations.RefusesAnswer(mockDb, consumedEq) &&
			isHTTPDataFreeWrite(input, consumedEq) &&
			httpFinalMayServe(ctx, mockDb, input, consumedEq, pool) {
			if hydrated, hErr := withResponse(consumedEq); hErr == nil && hydrated != nil {
				return true, hydrated, nil, false, nil
			}
		}
		return true, nil, &matchDiag{phase: models.MatchPhaseExhausted, candidates: len(comparedPool), pool: comparedPool, live: &live}, false, nil
	}
	return false, nil, nil, false, nil
}

// headerPreferencePairsFor returns the set-scoped HeaderPreferencePairs table
// for mockDb, or nil when mockDb does not implement HeaderPreferencePairStore
// (or returns nil on a moved heldScope / dry-match wrapper), preventing any
// cross-set pair leaks.
func (h *HTTP) headerPreferencePairsFor(mockDb integrations.MockMemDb) *models.HeaderPreferencePairs {
	return integrations.HeaderPreferencePairsFor(mockDb)
}

// hasExactLoginMatch reports whether every recorded login header on m matches
// input's corresponding header value verbatim (returning true if m carries no
// login headers).
func hasExactLoginMatch(input *req, m *models.Mock) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return true
	}
	liveH := buildLiveHeaderLower(input.header)
	recH := make(map[string]string, len(m.Spec.HTTPReq.Header))
	for hk, rv := range m.Spec.HTTPReq.Header {
		lk := strings.ToLower(hk)
		if !models.IsLoginWallHeader(lk) {
			continue
		}
		recH[lk] = rv
	}
	if len(recH) == 0 {
		return true
	}
	return models.SameLoginHeaders(liveH, recH, nil, nil)
}

// hasVariableAtHeader reports whether m declares a Spec.Variables bind or use
// at request header lowerName (including pkg/variables step and word places
// such as "header.Authorization|jwt.sub", "header.Authorization#1", and
// scheme-step forms like "header.Authorization|bearer").
func hasVariableAtHeader(m *models.Mock, lowerName string) bool {
	if m == nil || len(m.Spec.Variables) == 0 {
		return false
	}
	matchPlace := func(p string) bool {
		if a, err := variables.ParseAddress(p); err == nil && a.Place.Part == variables.PartHeader {
			name := a.Place.Name
			if idx := strings.IndexAny(name, "|#."); idx >= 0 {
				name = name[:idx]
			}
			return strings.EqualFold(name, lowerName)
		}
		return false
	}
	for _, v := range m.Spec.Variables {
		if v.Bind != "" && matchPlace(v.Bind) {
			return true
		}
		for _, u := range v.Use {
			if matchPlace(u) {
				return true
			}
		}
	}
	return false
}

// isLoginHeaderExempt reports whether login header name on m is already
// governed by another mechanism (static/user header noise, pattern guard,
// Spec.Variables, SigV4 Authorization, learned header noise, learned JWT
// claims, or obfuscator-redacted placeholder) and therefore must NOT
// participate in login-header fixed-pair discrimination or cursor splitting.
func isLoginHeaderExempt(m *models.Mock, k strictKnown, name, rv string, n strictNoise) bool {
	if n.header[name] || len(n.headerPats[name]) > 0 {
		return true
	}
	if hasVariableAtHeader(m, name) {
		return true
	}
	if name == "authorization" {
		if _, recSigV4 := parseSigV4Authorization(rv); recSigV4 {
			return true
		}
	}
	path := "header." + name
	if k.learnedAt(path, "") || k.redacted(rv) || (k.values != nil && k.values.IsNoisyWithin(rv)) || len(k.claimsAt(path)) > 0 {
		return true
	}
	if strings.Contains(rv, "[REDACTED]") || authid.IsMasked(rv) {
		return true
	}
	return false
}

// loginHeaderDiffsFor returns the sorted list of explicit login headers
// (models.RequestLoginHeaders) present on both m and input whose value changed
// (excluding exempt headers via isLoginHeaderExempt).
func loginHeaderDiffsFor(input *req, m *models.Mock, n strictNoise) []models.HeaderLoginDiff {
	if input == nil || m == nil || m.Spec.HTTPReq == nil || len(m.Spec.HTTPReq.Header) == 0 || len(input.header) == 0 {
		return nil
	}
	k := newStrictKnown(m, n, nil)
	recH := make(map[string]string)
	for _, hk := range sortedStringKeys(m.Spec.HTTPReq.Header) {
		v := m.Spec.HTTPReq.Header[hk]
		lk := strings.ToLower(hk)
		if _, seen := recH[lk]; seen {
			continue
		}
		if !models.IsRequestLoginHeader(lk) || isLoginHeaderExempt(m, k, lk, v, n) {
			continue
		}
		recH[lk] = v
	}
	if len(recH) == 0 {
		return nil
	}
	liveH := make(map[string][]string)
	for _, hk := range sortedHeaderKeys(input.header) {
		lk := strings.ToLower(hk)
		if _, ok := recH[lk]; ok {
			liveH[lk] = append(liveH[lk], input.header[hk]...)
		}
	}
	if len(liveH) == 0 {
		return nil
	}
	var diffs []models.HeaderLoginDiff
	for _, name := range models.RequestLoginHeaders {
		rv, inRec := recH[name]
		if !inRec {
			continue
		}
		lvs, inLive := liveH[name]
		if !inLive {
			continue
		}
		if sameHeaderValue(name, rv, lvs) {
			continue
		}
		diffs = append(diffs, models.HeaderLoginDiff{
			Header:   name,
			Recorded: rv,
			Live:     strings.Join(lvs, ","),
		})
	}
	return diffs
}

// exactLoginHeadersFor returns the non-exempt explicit login headers present on
// both m and input with identical values (for RecordExact reservation).
func exactLoginHeadersFor(input *req, m *models.Mock, n strictNoise) []models.HeaderLoginDiff {
	if input == nil || m == nil || m.Spec.HTTPReq == nil || len(m.Spec.HTTPReq.Header) == 0 || len(input.header) == 0 {
		return nil
	}
	k := newStrictKnown(m, n, nil)
	recH := make(map[string]string)
	for _, hk := range sortedStringKeys(m.Spec.HTTPReq.Header) {
		v := m.Spec.HTTPReq.Header[hk]
		lk := strings.ToLower(hk)
		if _, seen := recH[lk]; seen {
			continue
		}
		if !models.IsRequestLoginHeader(lk) || isLoginHeaderExempt(m, k, lk, v, n) {
			continue
		}
		recH[lk] = v
	}
	if len(recH) == 0 {
		return nil
	}
	liveKeys := sortedHeaderKeys(input.header)
	var exact []models.HeaderLoginDiff
	for _, name := range models.RequestLoginHeaders {
		rv, inRec := recH[name]
		if !inRec {
			continue
		}
		var lvs []string
		for _, hk := range liveKeys {
			if strings.ToLower(hk) == name {
				lvs = append(lvs, input.header[hk]...)
			}
		}
		if len(lvs) == 0 {
			continue
		}
		if sameHeaderValue(name, rv, lvs) {
			exact = append(exact, models.HeaderLoginDiff{
				Header:   name,
				Recorded: rv,
				Live:     rv,
			})
		}
	}
	return exact
}

func isLoginHeaderTakenByOther(input *req, live destination, m *models.Mock, pairs *models.HeaderPreferencePairs, n strictNoise) bool {
	if pairs == nil {
		return false
	}
	diffs := loginHeaderDiffsFor(input, m, n)
	if len(diffs) == 0 {
		return false
	}
	scope := live.host
	if scope == "" {
		scope = liveHost(input)
	}
	for _, d := range diffs {
		if pairs.IsRecordedTakenByOther(scope, d.Header, d.Recorded, d.Live) {
			return true
		}
	}
	return false
}

func sortedHeaderKeys(h http.Header) []string {
	out := make([]string, 0, len(h))
	for k := range h {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// sameLoginHeaderValues reports whether a and b recorded identical values for
// every non-exempt explicit login header (skipping SigV4, Spec.Variables,
// learned noise, learned JWT claims, redacted values, and header noise/pattern
// guards).
func sameLoginHeaderValues(a, b *models.Mock, n strictNoise) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil || a.Spec.HTTPReq == nil || b.Spec.HTTPReq == nil {
		return false
	}
	ka := newStrictKnown(a, n, nil)
	kb := newStrictKnown(b, n, nil)
	recA := make(map[string]string, 4)
	for hk, rv := range a.Spec.HTTPReq.Header {
		lk := strings.ToLower(hk)
		if !models.IsLoginWallHeader(lk) || n.header[lk] || len(n.headerPats[lk]) > 0 {
			continue
		}
		if isLoginHeaderExempt(a, ka, lk, rv, n) {
			continue
		}
		recA[lk] = rv
	}
	recB := make(map[string]string, 4)
	for hk, rv := range b.Spec.HTTPReq.Header {
		lk := strings.ToLower(hk)
		if !models.IsLoginWallHeader(lk) || n.header[lk] || len(n.headerPats[lk]) > 0 {
			continue
		}
		if isLoginHeaderExempt(b, kb, lk, rv, n) {
			continue
		}
		recB[lk] = rv
	}
	if len(recA) == 0 && len(recB) == 0 {
		return true
	}
	return models.SameLoginHeaders(recA, recB, nil, nil)
}

// rankLoginHeaderFits delegates to the shared pkg/models header-ranking rule
// (open test first -> equal headers & host -> paired login preference, never a
// wall -> recorded order) and returns a one-per-set notice emitter taking the
// actually served mock and naming only changed header names (never values).
func (h *HTTP) rankLoginHeaderFits(input *req, live destination, fits []*models.Mock, mockDb integrations.MockMemDb, n strictNoise) ([]*models.Mock, func(), func(*models.Mock)) {
	return h.rankHeaderFits(input, live, fits, nil, mockDb, n)
}

// rankLoginHeaderVarHits delegates to the shared pkg/models header-ranking
// rule for variable-pass hits (open test first, preference only, never
// narrowing into a wall), returning a notice emitter taking the served mock.
func (h *HTTP) rankLoginHeaderVarHits(ctx context.Context, input *req, live destination, hits []*varHit, mockDb integrations.MockMemDb, n strictNoise) ([]*varHit, func(), func(*models.Mock)) {
	return h.rankHeaderVarHits(input, live, hits, ownedBy(ctx), mockDb, n)
}

// pickRankedVarHit selects the next variable-pass hit in ranked
// (destination, login-header) preference group order so each host/caller keeps
// its own stateful cursor while falling through cleanly when a group is
// exhausted and another group still has unserved recordings.
func (h *HTTP) pickRankedVarHit(hits []*varHit, own func(*models.Mock) bool, mockDb integrations.MockMemDb, statefulMocks bool, n strictNoise, baseMember func(*models.Mock) bool) (*varHit, func(), *answeredSequence) {
	if len(hits) <= 1 {
		return h.pickHit(hits, own, mockDb, statefulMocks, baseMember)
	}
	_, exactSeq := integrations.SequenceViewOf(mockDb)
	cs, hasCursor := mockDb.(integrations.MockCursor)
	remaining := hits
	for len(remaining) > 0 {
		chosenRef := remaining[0].mock
		chosenDest := recordedDestination(chosenRef)
		sameGroup := make([]*varHit, 0, len(remaining))
		var otherGroup []*varHit
		for _, hit := range remaining {
			if sameDestination(recordedDestination(hit.mock), chosenDest) && sameLoginHeaderValues(hit.mock, chosenRef, n) {
				sameGroup = append(sameGroup, hit)
			} else {
				otherGroup = append(otherGroup, hit)
			}
		}
		if !exactSeq && hasCursor && len(otherGroup) > 0 {
			hasUnserved := false
			for _, hit := range sameGroup {
				if hit.mock.TestModeInfo.Consume != models.ConsumeCursorSaturate || cs.MockCursorIndex(servedKeyFor(hit.mock, own != nil && own(hit.mock)), 2) == 0 {
					hasUnserved = true
					break
				}
			}
			if !hasUnserved {
				var sameDestOther []*varHit
				otherHasUnserved := false
				for _, hit := range otherGroup {
					if !sameDestination(recordedDestination(hit.mock), chosenDest) {
						continue
					}
					sameDestOther = append(sameDestOther, hit)
					if hit.mock.TestModeInfo.Consume != models.ConsumeCursorSaturate || cs.MockCursorIndex(servedKeyFor(hit.mock, own != nil && own(hit.mock)), 2) == 0 {
						otherHasUnserved = true
					}
				}
				if otherHasUnserved {
					remaining = sameDestOther
					continue
				}
			}
		}
		member := func(m *models.Mock) bool {
			return sameDestination(recordedDestination(m), chosenDest) && sameLoginHeaderValues(m, chosenRef, n) && baseMember(m)
		}
		hit, commit, answered := h.pickHit(sameGroup, own, mockDb, statefulMocks, member)
		if answered == nil {
			return hit, commit, nil
		}
		remaining = otherGroup
	}
	return h.pickHit(hits, own, mockDb, statefulMocks, baseMember)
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
		if !candidate {
			continue
		}
		if strictFitsMock(ctx, input, live, m, n) {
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

// strictFitsFast returns exact strictFits over a large pool (>16) using a
// single livePrint + per-mock plainPrint pre-screen before calling
// strictFitsMock, avoiding O(N) full JSON DOM unmarshaling of input.body on
// every non-matching candidate when dynamic-value fallback will handle misses.
func strictFitsFast(ctx context.Context, input *req, live destination, pool []*models.Mock, db integrations.MockMemDb, n strictNoise, dynIx *dynamicPoolBucketIndex) ([]*models.Mock, error) {
	sieve := newStrictSieve(input, n)
	hasEnv := envrewrite.Active(ctx)
	if !hasEnv && dynIx != nil && input != nil && input.url != nil {
		if cands, ok := dynIx.exactPrintCandidates(input, input.method, input.url.Path, input.body, n, db); ok {
			strictVisits.Add(int64(len(cands)))
			var fits []*models.Mock
			for _, m := range cands {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if m == nil || m.Spec.HTTPReq == nil {
					continue
				}
				if !sieve.mayBe(m) {
					continue
				}
				if strictFitsMock(ctx, input, live, m, n) {
					fits = append(fits, m)
				}
			}
			return fits, nil
		}
	}
	strictVisits.Add(int64(len(pool)))
	var (
		liveSum     uint64
		livePrinted bool
		userMask    *bodyNoiseMask
		maskKey     string
		bareKeys    []string
	)
	if !hasEnv && len(input.body) > 0 && !integrations.DeclaresSources(db) {
		if n.body.Empty() {
			liveSum, livePrinted = input.cachedPlainBodyPrint()
		} else if m, mk, bks, ok := buildUserBodyNoiseMask(n); ok && m != nil && jsonBodyFlatExactKeys(input.body, bks) {
			if sum, ok := input.cachedMaskedBodyPrint(m); ok {
				liveSum, livePrinted = sum, true
				userMask, maskKey, bareKeys = m, mk, bks
			}
		}
	}
	var fits []*models.Mock
	for _, m := range pool {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		if !sieve.mayBe(m) {
			if !hasEnv || string(m.Spec.HTTPReq.Method) != sieve.method {
				continue
			}
		}
		if livePrinted && !bytes.Equal(recordedBody(m.Spec.HTTPReq), input.body) {
			var rSum uint64
			var rOK bool
			if userMask == nil {
				rSum, rOK = recordedPlainPrint(m)
				if !rOK && !testDisableLargeBodyFastPaths.Load() {
					if mMask, mSum, mOK := recordedStrictMaskedPrint(m); mOK {
						if mMask == nil {
							rSum, rOK = mSum, true
						} else if lMSum, lMOK := input.cachedMaskedBodyPrint(mMask); lMOK && mSum != lMSum {
							continue
						}
					}
				}
			} else {
				rSum, rOK = recordedMaskedPrint(m, userMask, maskKey, bareKeys)
			}
			if rOK && rSum != liveSum {
				continue
			}
		}
		if strictFitsMock(ctx, input, live, m, n) {
			fits = append(fits, m)
		}
	}
	return fits, nil
}

// strictFitsAndNear is strictFits while also retaining the closest
// route-matching recording (strictClosest pass 1) when len(fits) == 0,
// avoiding a duplicate strictDiff pass over route-matching candidates on a
// miss.
func strictFitsAndNear(ctx context.Context, input *req, live destination, pool []*models.Mock, n strictNoise, verify, keepDiffs bool) ([]*models.Mock, nearest, map[*models.Mock][]strictField, error) {
	sieve := newStrictSieve(input, n)
	hasEnvRewrites := envrewrite.Active(ctx)
	strictVisits.Add(int64(len(pool)))
	var fits []*models.Mock
	var near nearest
	var cachedDiffs map[*models.Mock][]strictField
	for _, m := range pool {
		if ctx.Err() != nil {
			return nil, nearest{}, nil, ctx.Err()
		}
		sieveMayBe := sieve.mayBe(m)
		candidate := sieveMayBe
		if !candidate && hasEnvRewrites && m != nil && m.Spec.HTTPReq != nil {
			candidate = string(m.Spec.HTTPReq.Method) == sieve.method
		}
		if !candidate {
			continue
		}
		if len(fits) > 0 {
			if strictFitsMock(ctx, input, live, m, n) {
				fits = append(fits, m)
			}
			continue
		}
		d := strictDiff(ctx, input, live, m, n)
		if len(d) == 0 {
			fits = append(fits, m)
			cachedDiffs = nil
			continue
		}
		if keepDiffs && len(fits) == 0 {
			if cachedDiffs == nil {
				cachedDiffs = make(map[*models.Mock][]strictField, 8)
			}
			cachedDiffs[m] = d
		}
		if candidate && routeMatches(d) {
			c := nearest{mock: m, diffs: d, route: true}
			if c.closerThan(near) {
				near = c
			}
		}
	}
	if verify {
		all, wantNear, err := strictCompare(ctx, input, live, pool, n)
		if err != nil {
			return nil, nearest{}, nil, err
		}
		if !slices.Equal(all, fits) {
			panic(fmt.Sprintf("exact view verify: strict fits of %s %s: sieved %v, compared %v", input.method, sieve.path, strictNames(fits), strictNames(all)))
		}
		if len(fits) == 0 && near.route {
			if near.mock != wantNear.mock || !wantNear.route || !sameStrictFields(near.diffs, wantNear.diffs) {
				var gotName, wantName string
				if near.mock != nil {
					gotName = near.mock.Name
				}
				if wantNear.mock != nil {
					wantName = wantNear.mock.Name
				}
				panic(fmt.Sprintf("exact view verify: strict closest of %s %s: single-pass (%s, route=%v, %d diffs), compared (%s, route=%v, %d diffs)",
					input.method, sieve.path, gotName, near.route, len(near.diffs), wantName, wantNear.route, len(wantNear.diffs)))
			}
		}
	}
	return fits, near, cachedDiffs, nil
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

// learnsURLPath reports whether m has URL-path-level learned noise or clocks
// (excluding query-only "url.query.*" keys that leave the HTTP path static).
func learnsURLPath(m *models.Mock) bool {
	isPathURLKey := func(k string) bool {
		return strings.HasPrefix(k, "url") && !strings.HasPrefix(k, "url.query.") && k != "url.query"
	}
	for k := range m.Spec.ReqBodyNoise {
		if isPathURLKey(k) {
			return true
		}
	}
	for k := range clocksOf(m) {
		if isPathURLKey(k) {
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
	return strictClosestWithCache(ctx, input, live, pool, n, verify, nil)
}

func strictClosestWithCache(ctx context.Context, input *req, live destination, pool []*models.Mock, n strictNoise, verify bool, cachedDiffs map[*models.Mock][]strictField) (nearest, error) {
	sieve := newStrictSieve(input, n)
	var near nearest
	// Pass 1: recordings that may be of the call's route. Compare every
	// route-matching recording (own and background alike) so ClosestMock
	// stays identical to strictCompare and never alters miss attribution;
	// strictDiffRouteLimited stops early once a candidate cannot beat near.
	// Deduplicate identical *models.Mock pointers (when per-test and session
	// views overlap) since a repeated pointer can never beat an earlier tie.
	var seen map[*models.Mock]struct{}
	if len(pool) > 32 {
		seen = make(map[*models.Mock]struct{}, len(pool))
	}
	for _, m := range pool {
		if ctx.Err() != nil {
			return nearest{}, ctx.Err()
		}
		if seen != nil {
			if _, dup := seen[m]; dup {
				continue
			}
			seen[m] = struct{}{}
		}
		if !sieve.mayBe(m) {
			continue
		}
		limit := 0
		if near.route {
			limit = len(near.diffs)
			if limit == 1 {
				break
			}
		}
		var (
			d      []strictField
			closer bool
		)
		if cached, ok := cachedDiffs[m]; ok {
			if len(cached) > 0 && routeMatches(cached) && (limit == 0 || len(cached) < limit) {
				d, closer = cached, true
			}
		} else {
			d, closer = strictDiffRouteLimited(ctx, input, live, m, n, limit)
		}
		if !closer || len(d) == 0 {
			continue
		}
		near = nearest{mock: m, diffs: d, route: true}
		if len(near.diffs) == 1 {
			break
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
	return h.strictCursorPickExactPathURL(fits, own, mockDb, statefulMocks, nil, false, false, member)
}

func isESReadOnlyPath(rawPath string) bool {
	p := rawPath
	if q := strings.IndexByte(p, '?'); q >= 0 {
		p = p[:q]
	}
	p = strings.TrimRight(strings.TrimSpace(p), "/")
	if p == "" {
		return false
	}
	last := p
	if idx := strings.LastIndexByte(p, '/'); idx >= 0 {
		last = p[idx+1:]
	}
	switch strings.ToLower(last) {
	case "_search", "_msearch", "_count":
		return true
	}
	return false
}

// isReadOnlyHTTPMock reports whether m is a read-only HTTP recording eligible
// for exact-equality repeat in default strict mode (GET/HEAD, or a POST proven
// read-only by ClassifyOutsideCall or an Elasticsearch _search/_msearch/_count
// endpoint; never a write, mutation, or message delivery).
func isReadOnlyHTTPMock(m *models.Mock) bool {
	if m == nil || m.Spec.HTTPReq == nil || models.IsMessageDelivery(m) {
		return false
	}
	switch string(m.Spec.HTTPReq.Method) {
	case http.MethodGet, http.MethodHead:
		return true
	case http.MethodPost:
		if isESReadOnlyPath(m.Spec.HTTPReq.URL) {
			return true
		}
		return models.ClassifyOutsideCall(m) == models.OutsideCallRead
	default:
		return false
	}
}

// isReadOnlyHTTPInput reports whether an incoming HTTP request is a read-only
// call eligible for exact-equality repeat in default strict mode.
func isReadOnlyHTTPInput(input *req) bool {
	if input == nil {
		return false
	}
	switch input.readOnlyState {
	case 1:
		return false
	case 2:
		return true
	}
	res := computeIsReadOnlyHTTPInput(input)
	if res {
		input.readOnlyState = 2
	} else {
		input.readOnlyState = 1
	}
	return res
}

func computeIsReadOnlyHTTPInput(input *req) bool {
	switch input.method {
	case http.MethodGet, http.MethodHead:
		return true
	case http.MethodPost:
		rawURL := ""
		if input.url != nil {
			if isESReadOnlyPath(input.url.Path) {
				return true
			}
			rawURL = input.url.RequestURI()
		}
		var hdr map[string]string
		if target := input.header.Get("X-Amz-Target"); target != "" {
			hdr = map[string]string{"X-Amz-Target": target}
		}
		probe := models.Mock{
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method(input.method),
					URL:    rawURL,
					Header: hdr,
					Body:   string(input.body),
				},
			},
		}
		return models.ClassifyOutsideCall(&probe) == models.OutsideCallRead
	default:
		return false
	}
}

func (h *HTTP) strictCursorPickURL(fits []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, statefulMocks bool, urlNoise []*regexp.Regexp, member func(*models.Mock) bool) (*models.Mock, func(), *answeredSequence) {
	return h.strictCursorPickExactPathURL(fits, own, mockDb, statefulMocks, urlNoise, false, false, member)
}

func (h *HTTP) strictCursorPickExactPathURL(fits []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, statefulMocks bool, urlNoise []*regexp.Regexp, exactPathStaged, preSorted bool, member func(*models.Mock) bool) (*models.Mock, func(), *answeredSequence) {
	first := fits[0]
	if !statefulMocks || first.TestModeInfo.Consume != models.ConsumeCursorSaturate {
		return first, nil, nil
	}
	_, exact := integrations.SequenceViewOf(mockDb)
	cs, ok := mockDb.(integrations.MockCursor)
	if !ok && !exact {
		return first, nil, nil
	}
	var group []*models.Mock
	if preSorted {
		group = fits
	} else {
		group = make([]*models.Mock, 0, len(fits))
		for _, m := range fits {
			if m.TestModeInfo.Consume == models.ConsumeCursorSaturate {
				group = append(group, m)
			}
		}
	}
	group, cs, bg, ofBand := statefulBand(first, group, own, mockDb, cs)
	if !preSorted {
		sort.SliceStable(group, func(i, j int) bool { return recordedBefore(group[i], group[j]) })
	}
	i, commit, answered := bandPickURL(group, cs, bg, own, mockDb, urlNoise, exactPathStaged, statefulMember(member, ofBand))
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
		return m.TestModeInfo.Consume == models.ConsumeCursorSaturate && ofBand(m) && member(m)
	}
}

// bandPick is servedPick over a band (statefulBand) in record order, with
// cs; under exact serving it is bandWalk's, over one view. answered is
// servedWalk's miss.
func bandPick(group []*models.Mock, cs integrations.MockCursor, bg bool, own func(*models.Mock) bool, mockDb integrations.MockMemDb, member func(*models.Mock) bool) (int, func(), *answeredSequence) {
	return bandPickURL(group, cs, bg, own, mockDb, nil, false, member)
}

func bandPickURL(group []*models.Mock, cs integrations.MockCursor, bg bool, own func(*models.Mock) bool, mockDb integrations.MockMemDb, urlNoise []*regexp.Regexp, exactPathStaged bool, member func(*models.Mock) bool) (int, func(), *answeredSequence) {
	if sv, exact := integrations.SequenceViewOf(mockDb); exact {
		return bandWalkStagedURL(group, cs, bg, sv, mockDb, nil, urlNoise, exactPathStaged, member)
	}
	i, commit := servedPickFor(group, cs, own)
	return i, commit, nil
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
func bandWalkStaged(group []*models.Mock, cs integrations.MockCursor, bg bool, sv integrations.SequenceView, mockDb integrations.MockMemDb, stagedOverride []*models.Mock, member func(*models.Mock) bool) (int, func(), *answeredSequence) {
	return bandWalkStagedURL(group, cs, bg, sv, mockDb, stagedOverride, nil, false, member)
}

func bandWalkStagedURL(group []*models.Mock, cs integrations.MockCursor, bg bool, sv integrations.SequenceView, mockDb integrations.MockMemDb, stagedOverride []*models.Mock, urlNoise []*regexp.Regexp, exactPathStaged bool, member func(*models.Mock) bool) (int, func(), *answeredSequence) {
	if member != nil {
		member = declaredMember(group, sv, member)
	}
	switch {
	case bg:
		sv = integrations.SequenceView{Cursor: cs, WorkerBand: sv.Test != ""}
	case sv.Worker != nil && allOf(group, sv.Worker):
		worker := sv.Worker
		sv = integrations.SequenceView{Cursor: sv.Between, WorkerBand: true}
		if member != nil {
			of := member
			member = func(m *models.Mock) bool { return worker(m) && of(m) }
		}
	}
	if stagedOverride != nil {
		return servedWalk(group, stagedGroupFrom(stagedOverride, group, member), sv)
	}
	return servedWalk(group, stagedGroupURL(mockDb, group, urlNoise, exactPathStaged, member), sv)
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
func strictMismatchReport(request *http.Request, liveBody []byte, dest string, diag *matchDiag, comparedDests []string, phase string, candidateCount int, places redactedPlaces, liveNow time.Time) *models.MockMismatchReport {
	closest := diag.closest
	diffs := fieldDiffs(diag.differs)
	differs := differsOf(diag.differs)
	redactFieldDiffs(diffs, places, request.URL.EscapedPath())
	b := mismatch.NewReport(mismatch.ProtocolHTTP, places.summary(request.Method, request.URL.EscapedPath())).
		WithDestination(dest).
		WithComparedDestinations(comparedDests).
		WithPhase(phase, candidateCount).
		WithClosest(closest.Name, diffs).
		WithPatternMisses(patternMisses(diag.differs)...).
		WithoutNoise(payloadHashPaths()...).
		WithRenderedRequests(
			renderMockRequest(closest.Spec.HTTPReq, closest.Noise),
			renderLiveRequest(request, liveBody, places),
		)
	if allFieldDiffsAreClockTimeOnly(diffs, recordedTimestampOf(closest), liveNow) {
		paths := make([]string, 0, len(diffs))
		for _, d := range diffs {
			if d.Path != "" {
				paths = append(paths, d.Path)
			}
		}
		b = b.WithNextSteps(fmt.Sprintf(
			"The recording holds this call and only its time moved (%s). Check the clock distance or declare the time field as noise in keploy.yml; no new recording is needed.",
			strings.Join(paths, ", "),
		))
	}
	r := b.Build()
	if r != nil {
		r.Differs = differs
		r.FieldReasons = reasonsOf(diag.differs)
		if hint := strictQueryMarkHint(r, phase, request, closest, diag.differs); hint != "" && !strings.Contains(r.NextSteps, "url.query.") {
			r.NextSteps = strings.TrimSpace(r.NextSteps + " " + hint)
		}
	}
	return r
}

const maxQueryHintPaths = 5

func isSensitiveQueryHintParam(param string) bool {
	lp := strings.ToLower(strings.TrimSpace(param))
	if lp == "" {
		return true
	}
	if strings.HasPrefix(lp, "x-amz-") || strings.HasPrefix(lp, "x-goog-") {
		return true
	}
	switch lp {
	case "sig", "signature", "hmac", "skoid", "sktid", "token", "access_token", "refresh_token",
		"id_token", "auth", "authorization", "api_key", "apikey", "secret", "client_secret",
		"password", "passwd", "pwd", "key", "session", "session_id", "sessionid", "jwt":
		return true
	}
	return mismatch.IsSensitiveKey(lp) || strings.Contains(lp, "secret") || strings.Contains(lp, "password") || strings.Contains(lp, "passwd") || strings.Contains(lp, "api_key") || strings.Contains(lp, "apikey")
}

func strictQueryMarkHint(r *models.MockMismatchReport, phase string, request *http.Request, closest *models.Mock, fields []strictField) string {
	if r == nil || r.DestinationScope == models.DestinationScopeNotInComparedSet || phase == models.MatchPhaseSchema || len(fields) == 0 {
		return ""
	}
	if request != nil && closest != nil && hasBlockedAuthOrIdentityHeaderDiffRaw(request.Header, closest) {
		return ""
	}
	var liveQ, recQ url.Values
	if request != nil && request.URL != nil {
		liveQ = request.URL.Query()
	}
	if closest != nil && closest.Spec.HTTPReq != nil {
		if _, rq := recordedStrictURL(closest); rq != nil {
			recQ = rq
		}
	}
	var qPaths []string
	seen := make(map[string]struct{}, len(fields))
	for _, f := range fields {
		if f.clock || f.pattern != nil {
			return ""
		}
		if f.diff.Kind != models.DiffKindValueChanged || !strings.HasPrefix(f.diff.Path, "query.") {
			return ""
		}
		param := strings.TrimPrefix(f.diff.Path, "query.")
		if isSensitiveQueryHintParam(param) {
			return ""
		}
		// strict_compare.go only honors url.query.<name> on single-valued params.
		if len(liveQ[param]) > 1 || len(recQ[param]) > 1 {
			return ""
		}
		markPath := "url." + f.diff.Path
		if _, dup := seen[markPath]; !dup {
			seen[markPath] = struct{}{}
			qPaths = append(qPaths, markPath)
		}
	}
	if len(qPaths) == 0 {
		return ""
	}
	sort.Strings(qPaths)
	if len(qPaths) > maxQueryHintPaths {
		qPaths = append(qPaths[:maxQueryHintPaths], "...")
	}
	return "To mark dynamic query fields as noise on this recording, add them under noise.req in mocks.yaml (e.g. noise: {req: [" + strings.Join(qPaths, ", ") + "]})."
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
// keploy.yml noise for. Under strict comparison each payload-hash header is
// verified against the body the client sent (sigv4.SamePayloadHash); declaring
// it noise would skip that comparison for every recording. One keploy.yml
// serves both modes, so neither offers it.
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
