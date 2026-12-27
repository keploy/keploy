package http

import (
	"context"
	"encoding/binary"
	"hash/maphash"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// requestIndex files each HTTP recording under its request: its method, its
// recorded path and its body (requestKey). With the proven switch off, the
// exact-body pass of a call (keyedExactBody) reads the recordings filed under
// the call's own request, not the whole pool, so a call costs the same in a
// set of ten recordings or of ten thousand.
var requestIndex = &integrations.MockIndex{Keys: requestKeys}

// requestSeed seeds requestKey's body hash. Keys live as long as the process,
// as the stores' indexes do.
var requestSeed = maphash.MakeSeed()

// requestKeys is requestIndex's key of m: none for a mock that is not an HTTP
// recording, or whose URL does not parse, which no call's path matches
// (MatchURLPath).
func requestKeys(m *models.Mock) []string {
	if m == nil || m.Kind != models.Kind(models.HTTP) || m.Spec.HTTPReq == nil {
		return nil
	}
	path, ok := recordedURLPath(m.Spec.HTTPReq.URL)
	if !ok {
		return nil
	}
	return []string{requestKey(string(m.Spec.HTTPReq.Method), path, maphash.String(requestSeed, m.Spec.HTTPReq.EffectiveBody()))}
}

// requestKey is the key of a request by its method, its path and its body's
// hash. A method holds no space and the hash is the last 8 bytes, so no two
// requests that differ in any of the three share a key unless their bodies'
// hashes do; a reader compares the bodies themselves.
func requestKey(method, path string, body uint64) string {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], body)
	return method + " " + path + "\x00" + string(b[:])
}

// keyedHit is what a call's keyed exact-body pass (keyedExactBody) did.
type keyedHit struct {
	// ctx is the call's context from the pass on, and end, when not nil,
	// gives back the turn the pass took (admit).
	ctx context.Context
	end func()
	// found: a recording of the call's very request answers it. served is
	// what the claim served, nil when another call took the recording
	// first: the call then reads the store again.
	found  bool
	served *models.Mock
	// holdRearm: an open-at-stop recording of this same method and path
	// strictly outranks every answered recording on a differing non-noise
	// header, query parameter, or body, so primary matching must yield a miss
	// for decodeHTTP's open-at-stop fallback to hold the re-armed watch.
	holdRearm bool
}

// keyedExactBody is matchCascade's first answer with the proven switch off,
// its exact-body pass, read through requestIndex instead of the whole pool:
// the per-test recordings, then the session ones, that the store files under
// the call's method, path and body hash, in the pool's order, less what is
// spent, through the same schema match. That pass serves the pool's first
// schema-matched recording whose body is the call's, byte for byte; such a
// recording has the call's method, path and body and so its key, and the
// schema match keeps or drops each recording on its own, so it is the first
// of these too. The stateful cursor's group (cursorGroup) is the recordings of
// that one method, URL and body, all filed under the key, in the same order,
// so the cursor serves the same one of them. The claim is the pass's.
//
// found is false, and the cascade reads the whole pool as before, when no
// recording filed under the key is byte-equal to the call; when the call's
// url noise lets another path match; under exact serving, which reads by the
// test's mapping; or when the store reads no key. So each call is answered as
// the whole read answers it. The pass takes a turn (admit) only when the
// recordings it reads weigh over the bound, which the whole read then also
// does; mayAdmit is false once the call holds one.
func (h *HTTP) keyedExactBody(ctx context.Context, input *req, mockDb integrations.MockMemDb, headerNoise map[string][]string, urlNoise []string, statefulMocks, mayAdmit bool) (keyedHit, error) {
	hit := keyedHit{ctx: ctx}
	if exactMatchingForCtx(ctx, mockDb) || len(urlNoise) > 0 || integrations.ExactServing(mockDb) {
		return hit, nil
	}
	if _, exact := integrations.SequenceViewOf(mockDb); exact {
		return hit, nil
	}
	pr, ok := mockDb.(integrations.PerTestKeyRanger)
	if !ok {
		return hit, nil
	}
	sr, ok := mockDb.(integrations.SessionKeyReader)
	if !ok {
		return hit, nil
	}
	// If a URL redaction callback is registered and any unspent recording for
	// this method and segment count carries a secret-redacted URL path segment,
	// defer to matchCascade/keyedLaxRead so redacted-path tiering, ambiguity
	// checks, and open-at-stop rearm all observe it consistently.
	if httpSetMayHaveRedactedURL(mockDb) {
		redKey := redactedPathKey(input.method, strings.Count(input.url.EscapedPath(), "/"))
		var redactedKeyed []*models.Mock
		addRedacted := func(mk *models.Mock) bool {
			redactedKeyed = append(redactedKeyed, mk)
			return true
		}
		if err := pr.RangePerTestMocksWithKey(pathIndex, redKey, addRedacted); err != nil {
			return hit, nil
		}
		if err := sr.RangeSessionMocksWithKey(pathIndex, redKey, addRedacted); err != nil {
			return hit, nil
		}
		if len(integrations.WithoutSpent(mockDb, redactedKeyed)) > 0 {
			return hit, nil
		}
	}
	key := requestKey(input.method, input.url.Path, maphash.Bytes(requestSeed, input.body))
	var keyed []*models.Mock
	add := func(mk *models.Mock) bool {
		keyed = append(keyed, mk)
		return true
	}
	// A read that fails is the whole read's to report.
	if err := pr.RangePerTestMocksWithKey(requestIndex, key, add); err != nil {
		return hit, nil
	}
	perTest := keyed[:len(keyed):len(keyed)]
	if err := sr.RangeSessionMocksWithKey(requestIndex, key, add); err != nil {
		return hit, nil
	}
	liveKeyed := integrations.WithoutSpent(mockDb, keyed)
	if shouldHoldOpenAtStopRearmFor(input, liveKeyed, headerNoise, exactMatchingForCtx(ctx, mockDb)) {
		hit.holdRearm = true
		return hit, nil
	}
	pool := filterHTTPPrimary(liveKeyed)
	if len(pool) == 0 {
		return hit, nil
	}
	own := openTestOwner(mockDb, perTest)
	ctx = context.WithValue(ctx, ownedKey{}, own)
	ctx = context.WithValue(ctx, storeKey{}, mockDb)
	if weight := int64(len(input.body)) + recordedBytes(pool, models.Method(input.method)); mayAdmit && weight > heavyCallBytes {
		turn, end, err := admit(ctx, input.client, weight)
		if err != nil {
			return hit, err
		}
		ctx, hit.ctx, hit.end = turn, turn, end
	}
	schemaMatched, err := h.SchemaMatch(ctx, input, pool, headerNoise, nil, false)
	if err != nil {
		return hit, err
	}
	schemaMatched = preferLatestStartupBoot(schemaMatched, own, integrations.StartupCutoffOf(mockDb))
	sortByRedactedURLSlots(input, schemaMatched, nil)
	byteEq := h.byteEqualBodyMatches(input.body, schemaMatched)
	if len(byteEq) == 0 {
		return hit, nil
	}
	if len(byteEq) > 1 {
		if personCands, personMatched := h.filterMocksByRequestPerson(input, byteEq); personMatched && len(personCands) > 0 {
			byteEq = personCands
		}
		liveH := buildLiveHeaderLower(input.header)
		if len(byteEq) > 1 && anyFitHasExactLogin(byteEq, liveH) {
			sameLoginCands := make([]*models.Mock, 0, len(byteEq))
			for _, m := range byteEq {
				if anyFitHasExactLogin([]*models.Mock{m}, liveH) {
					sameLoginCands = append(sameLoginCands, m)
				}
			}
			if len(sameLoginCands) > 0 {
				byteEq = sameLoginCands
			}
		}
	}
	best := byteEq[0]
	if len(byteEq) < len(schemaMatched) {
		schemaMatched = byteEq
	}
	if httpSetMayHaveRedactedURL(mockDb) {
		// If the best byte-equal hit still relies on URL redaction (>0 slots),
		// defer to keyedLaxRead/laxPasses so any 0-slot literal-URL mock on the
		// same (method, path) matching via ReqBodyNoise/userBodyNoise/Correlations/
		// Mock.Noise/canonical JSON can preempt it and ambiguity is checked over
		// the full pool.
		if httpURLRedactedSlots(input, best, nil) > 0 {
			return hit, nil
		}
		if len(schemaMatched) > 1 {
			zeroTier := make([]*models.Mock, 0, len(schemaMatched))
			for _, m := range schemaMatched {
				if httpURLRedactedSlots(input, m, nil) == 0 {
					zeroTier = append(zeroTier, m)
				}
			}
			if len(zeroTier) > 0 {
				schemaMatched = zeroTier
			}
		}
	}
	best, commitCursor, answered := h.cursorPick(best, schemaMatched, own, mockDb, statefulMocks)
	if answered != nil {
		return hit, nil
	}
	if ce := h.Logger.Check(zap.DebugLevel, "exact body match found"); ce != nil {
		ce.Write(zap.String("mock name", best.Name))
	}
	served, claimed, err := h.claim(context.WithValue(ctx, keepForRepeatsKey{}, true), best, mockDb, nil, nil)
	if err != nil {
		return hit, err
	}
	hit.found = true
	if !claimed {
		return hit, nil
	}
	recordServedAbsentExcusedForHTTP(ctx, mockDb, best, input, headerNoise, false)
	if commitCursor != nil {
		commitCursor()
	}
	hit.served = served
	return hit, nil
}
