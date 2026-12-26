package http

import (
	"context"
	"encoding/binary"
	"sort"
	"sync"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
)

type uniformKeyedSessionEntry struct {
	store       integrations.MockMemDb
	key         string
	outsideRev  uint64
	sessKindRev uint64
	winSig      <-chan struct{}
	uniform     bool
	sorted      []*models.Mock
	nextIdx     int
}

type uniformKeyedSessionCache struct {
	mu    sync.Mutex
	entry *uniformKeyedSessionEntry
}

func (c *uniformKeyedSessionCache) release(store integrations.MockMemDb) {
	c.mu.Lock()
	if c.entry != nil && (store == nil || c.entry.store == store) {
		c.entry = nil
	}
	c.mu.Unlock()
}

func (c *uniformKeyedSessionCache) noteCleanSessionUpdate(store integrations.MockMemDb, prevSessKindRev, nextSessKindRev uint64) {
	if store == nil || prevSessKindRev == nextSessKindRev {
		return
	}
	c.mu.Lock()
	if c.entry != nil && c.entry.store == store && c.entry.sessKindRev == prevSessKindRev {
		c.entry.sessKindRev = nextSessKindRev
	}
	c.mu.Unlock()
}

func (c *uniformKeyedSessionCache) lookup(store integrations.MockMemDb, key string, outsideRev, sessKindRev uint64, winSig <-chan struct{}) (*uniformKeyedSessionEntry, bool) {
	if !windowSigOpen(winSig) {
		return nil, false
	}
	c.mu.Lock()
	e := c.entry
	if e != nil && e.store == store && (e.outsideRev != outsideRev || e.sessKindRev != sessKindRev || e.winSig != winSig || !windowSigOpen(e.winSig)) {
		c.entry = nil
		e = nil
	}
	matched := e != nil && e.store == store && e.key == key && e.outsideRev == outsideRev && e.sessKindRev == sessKindRev && e.winSig == winSig
	c.mu.Unlock()
	if matched {
		return e, true
	}
	return nil, false
}

func (c *uniformKeyedSessionCache) pickNext(e *uniformKeyedSessionEntry, mockDb integrations.MockMemDb, statefulMocks bool, mockSpent func(string) bool, spent func(*models.Mock) bool) []*models.Mock {
	if len(e.sorted) == 0 {
		return nil
	}
	first := e.sorted[0]
	isSkipped := func(m *models.Mock) bool {
		return m == nil || mockSpent(m.Name) || spent(m) || integrations.InBackground(mockDb, m.Name)
	}
	if !statefulMocks || first.TestModeInfo.Consume != models.ConsumeCursorSaturate {
		for _, m := range e.sorted {
			if !isSkipped(m) {
				return []*models.Mock{m}
			}
		}
		return nil
	}
	cs, hasCursor := mockDb.(integrations.MockCursor)
	if !hasCursor {
		for _, m := range e.sorted {
			if !isSkipped(m) {
				return []*models.Mock{m}
			}
		}
		return nil
	}
	c.mu.Lock()
	idx := e.nextIdx
	if idx >= len(e.sorted) {
		idx = len(e.sorted) - 1
	}
	if idx > 0 && !isSkipped(first) && cs.MockCursorIndex(servedKeyFor(first, false), 2) == 0 {
		idx = 0
	}
	const maxUnservedWindow = 16
	picks := make([]*models.Mock, 0, maxUnservedWindow)
	firstIdx := -1
	for i := idx; i < len(e.sorted) && len(picks) < maxUnservedWindow; i++ {
		m := e.sorted[i]
		if isSkipped(m) {
			if firstIdx < 0 {
				idx = i + 1
			}
			continue
		}
		cur := cs.MockCursorIndex(servedKeyFor(m, false), 2)
		if cur <= 0 {
			if firstIdx < 0 {
				firstIdx = i
				idx = i
			}
			picks = append(picks, m)
			continue
		}
		if firstIdx < 0 {
			idx = i + 1
		}
	}
	if len(picks) == 0 {
		for j := len(e.sorted) - 1; j >= 0; j-- {
			if !isSkipped(e.sorted[j]) {
				picks = []*models.Mock{e.sorted[j]}
				idx = j
				break
			}
		}
	}
	e.nextIdx = idx
	c.mu.Unlock()
	if len(picks) == 0 {
		return nil
	}
	return picks
}

func (c *uniformKeyedSessionCache) store(e *uniformKeyedSessionEntry) {
	c.mu.Lock()
	c.entry = e
	c.mu.Unlock()
}

func isUniformPlainSlice(bucket []*models.Mock) bool {
	if len(bucket) <= 16 {
		return false
	}
	first := bucket[0]
	if first == nil || first.Spec.HTTPReq == nil || first.TestModeInfo.Lifetime != models.LifetimeSession ||
		(first.TestModeInfo.Consume != models.ConsumeReuse && first.TestModeInfo.Consume != models.ConsumeCursorSaturate) || models.IsMessageDelivery(first) ||
		len(first.Noise) > 0 || len(first.Spec.Clocks) > 0 || len(first.Spec.ReqBodyNoise) > 0 ||
		isOpenAtStop(first) || isExpectContinueRefused(first) || first.Spec.Metadata[models.BootEpochMetadataKey] != "" {
		return false
	}
	for _, m := range bucket[1:] {
		if m == nil || m.Spec.HTTPReq == nil || len(m.Noise) > 0 || len(m.Spec.Clocks) > 0 || len(m.Spec.ReqBodyNoise) > 0 ||
			(m.TestModeInfo.Consume != models.ConsumeReuse && m.TestModeInfo.Consume != models.ConsumeCursorSaturate) || models.IsMessageDelivery(m) ||
			isOpenAtStop(m) || isExpectContinueRefused(m) || m.Spec.Metadata[models.BootEpochMetadataKey] != "" ||
			m.TestModeInfo.Consume != first.TestModeInfo.Consume || m.TestModeInfo.Lifetime != first.TestModeInfo.Lifetime ||
			!sameRecordedHTTPPlainRequest(first, m) {
			return false
		}
	}
	return true
}

// strictKeyIndexes holds an index for each url noise a strict call read
// through (strictKeyIndexOf), by its patterns, at most noiseIndexesCap of
// them.
var strictKeyIndexes struct {
	mu sync.Mutex
	m  map[string]*integrations.MockIndex
}

// strictKeyIndexOf is the index that files each HTTP recording, under n's
// url noise, as a call under the proven switch with no exact view reads it
// (keyedStrictRead), and as buildStrictIndex files a staging generation:
//   - one that declares variables under strictVarsKey: the variable pass
//     reads every one of them;
//   - one that learned a place of its URL (learnsURL) under its method alone
//     (strictWildKey), since strictSieve lets a call of any path be it;
//   - any other under its method and its path with the url noise masked
//     (strictKey) as strictPathKey, and, by its body, under its print
//     (plainPrint: strictPrintKey), or under strictUnprintedKey where the
//     strict pass compares its body otherwise;
//   - each of the last two kinds under its method too (strictMethodKey).
//
// A recording of no request is filed under none of the last three: it is no
// call (strictSieve).
func strictKeyIndexOf(n strictNoise) *integrations.MockIndex {
	cfg := urlNoiseKey(n.url)
	strictKeyIndexes.mu.Lock()
	defer strictKeyIndexes.mu.Unlock()
	if ix := strictKeyIndexes.m[cfg]; ix != nil {
		return ix
	}
	if strictKeyIndexes.m == nil || len(strictKeyIndexes.m) >= noiseIndexesCap {
		strictKeyIndexes.m = map[string]*integrations.MockIndex{}
	}
	url := strictNoise{url: n.url}
	ix := &integrations.MockIndex{Keys: func(m *models.Mock) []string { return strictKeys(m, url) }}
	strictKeyIndexes.m[cfg] = ix
	return ix
}

// strictKeys are the keys strictKeyIndexOf files m under, url noise n.
func strictKeys(m *models.Mock, n strictNoise) []string {
	if m == nil || m.Kind != models.Kind(models.HTTP) {
		return nil
	}
	if hasVariables(m) {
		return []string{strictVarsKey}
	}
	r := m.Spec.HTTPReq
	if r == nil {
		return nil
	}
	method := string(r.Method)
	if learnsURL(m) {
		return []string{strictMethodKey(method), strictWildKey(method)}
	}
	k := strictKey(m, n)
	body := strictUnprintedKey(k)
	if int64(len(recordedBody(r))) <= heavyCallBytes {
		if sum, ok := plainPrint(m); ok {
			body = strictPrintKey(k, sum)
		}
	}
	return []string{strictMethodKey(method), strictPathKey(k), body}
}

// The keys of strictKeyIndexOf: each kind begins with a letter of its own,
// and a method holds no space, so no two kinds, methods or paths share one.
const strictVarsKey = "v"

func strictWildKey(method string) string   { return "w" + method }
func strictMethodKey(method string) string { return "m" + method }

// strictPathKey is the key of the recordings of the strict key k (strictKey:
// a method and a masked path).
func strictPathKey(k string) string { return "s" + k }

// strictUnprintedKey is the key of the recordings of the strict key k whose
// body the strict pass compares otherwise than by its print (plainPrint).
func strictUnprintedKey(k string) string { return "u" + k }

// strictPrintKey is the key of the recordings of the strict key k whose body
// has the print sum. The print is its last 8 bytes, so two keys are one only
// where both k and sum are.
func strictPrintKey(k string, sum uint64) string {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], sum)
	return "b" + k + string(b[:])
}

// keyedStrictRead answers a call under the proven switch with no exact view,
// through the stores' key indexes (strictKeyIndexOf), as matchCascade's read
// of the whole pool answers it, the recordings that declare variables
// through the variable pass, then the rest through the strict pass:
//   - the variable pass reads every recording that declares variables, the
//     per-test ones, then the session ones, less what is spent, as
//     splitVariableMocks orders them out of the read's pool, so it finds the
//     hits it finds there and serves the one it serves there;
//   - the strict pass reads, of each tier, the recordings strictSieve lets
//     be the call: of the call's method and masked path, and of those, where
//     the call's body has a print (livePrint), only the ones of that print
//     and those whose body it compares otherwise (bodyBucket.of),
//     and those of its method that learned a place of their URL. Each list
//     is in the tier's order, and fits are compared on each recording alone,
//     so the fits of one list are the read's fits of that tier in order;
//     where two lists of a tier hold fits, they are put in the order of the
//     tier's list of the call's method, which holds both (strictFitsInOrder).
//
// Its one caller, matchCascade, calls it under the switch alone. served nil
// and retry false is no answer here, and the call reads the whole pool: an
// exact view or a stateful sequence view is in force, the store reads no
// key, or any outcome but an answer (a miss, a recording with variables that
// fits the call but whose variables do not hold, an answered stateful walk),
// which the read decides and reports. So each call is answered, missed and
// reported as the whole read does it.
// retry is true when another connection took the recording first, or a
// variable's bind met another's, as the read retries then.
func (h *HTTP) keyedStrictRead(ctx context.Context, input *req, mockDb integrations.MockMemDb, scope varScope, n strictNoise, headerNoise, userBodyNoise map[string][]string, urlNoise []string, statefulMocks bool) (served *models.Mock, retry bool, err error) {
	_, served, retry, err = h.keyedStrictReadAdmit(ctx, input, mockDb, mockDb, scope, n, headerNoise, userBodyNoise, urlNoise, statefulMocks, false, nil)
	return served, retry, err
}

func (h *HTTP) keyedStrictReadAdmit(ctx context.Context, input *req, mockDb, base integrations.MockMemDb, scope varScope, n strictNoise, headerNoise, userBodyNoise map[string][]string, urlNoise []string, statefulMocks, reread bool, endTurn *func()) (outCtx context.Context, served *models.Mock, retry bool, err error) {
	outCtx = ctx
	if integrations.ExactServing(mockDb) {
		return outCtx, nil, false, nil
	}
	if _, exact := integrations.SequenceViewOf(mockDb); exact {
		return outCtx, nil, false, nil
	}
	pr, ok := mockDb.(integrations.PerTestKeyRanger)
	if !ok {
		return outCtx, nil, false, nil
	}
	sr, ok := mockDb.(integrations.SessionKeyReader)
	if !ok {
		return outCtx, nil, false, nil
	}
	ix := strictKeyIndexOf(n)
	// read is, of each tier, the recordings ix files under key, in its
	// order, less what is spent.
	read := func(key string) (tiers [2][]*models.Mock, ok bool) {
		var keyed []*models.Mock
		add := func(mk *models.Mock) bool {
			keyed = append(keyed, mk)
			return true
		}
		if err := pr.RangePerTestMocksWithKey(ix, key, add); err != nil {
			utils.LogError(h.Logger, err, "failed to get per-test mocks")
			return tiers, false
		}
		split := len(keyed)
		if err := sr.RangeSessionMocksWithKey(ix, key, add); err != nil {
			utils.LogError(h.Logger, err, "failed to get session mocks")
			return tiers, false
		}
		tiers[0] = filterHTTPPrimary(integrations.WithoutSpent(mockDb, keyed[:split:split]))
		tiers[1] = filterHTTPPrimary(integrations.WithoutSpent(mockDb, keyed[split:]))
		return tiers, true
	}
	sieve := newStrictSieve(input, n)
	key := sieve.method + " " + sieve.masked
	// Fast path for large homogeneous session-only buckets (e.g., 20,000
	// identical startup GETs): keyed by (OutsidePoolRevision,
	// SessionRevisionByKind, live WindowChanged channel) so any restage,
	// window change, or external UpdateUnFilteredMock/DeleteUnFilteredMock
	// invalidates immediately, while clean in-band session serves advance the
	// expected SessionRevisionByKind without O(N) re-scans.
	var (
		ukBase       integrations.MockMemDb
		ukSR         sessionRevisionByKindReader
		ukOutsideRev uint64
		ukSessRev    uint64
		ukWinSig     <-chan struct{}
		ukCanUse     bool
	)
	if !reread && !h.verifying() && !envrewrite.Active(ctx) && len(input.body) == 0 && base != nil &&
		!integrations.S12Background(mockDb) {
		if srKind, isMgr := base.(sessionRevisionByKindReader); isMgr {
			if rev, okRev := integrations.OutsidePoolRevision(base, models.HTTP); okRev && integrations.KeptGeneration(rev) {
				if winSig, okWin := liveWindowSig(base); okWin {
					ukBase, ukSR, ukOutsideRev, ukSessRev, ukWinSig, ukCanUse = base, srKind, rev, srKind.SessionRevisionByKind(models.HTTP), winSig, true
					if cached, hit := h.uniformKeyed.lookup(ukBase, key, ukOutsideRev, ukSessRev, ukWinSig); hit && cached.uniform && len(cached.sorted) > 16 {
						hasPT := false
						checkPT := func(k string) bool {
							var found bool
							if err := pr.RangePerTestMocksWithKey(ix, k, func(mk *models.Mock) bool {
								if mk != nil && mk.Kind == models.HTTP && !isOpenAtStop(mk) && !isExpectContinueRefused(mk) {
									found = true
									return false
								}
								return true
							}); err != nil {
								return true
							}
							return found
						}
						if checkPT(strictVarsKey) || checkPT(strictPathKey(key)) || checkPT(strictWildKey(sieve.method)) {
							hasPT = true
						}
						if !hasPT {
							if curRev, curOK := integrations.OutsidePoolRevision(ukBase, models.HTTP); curOK && curRev == ukOutsideRev && ukSR.SessionRevisionByKind(models.HTTP) == ukSessRev && windowSigOpen(ukWinSig) {
								live := liveDestination(ctx, input)
								nNoAbsent := n
								nNoAbsent.absent = nil
								nNoAbsent.absentVerdict = nil
								nNoAbsent.absentNames = nil
								nNoAbsent.absentBucket = models.RequestHeaderAbsentNoise{}
								if strictFitsMock(ctx, input, live, cached.sorted[0], nNoAbsent) &&
									(n.noiseEngine == nil || hasExactHostAndLoginFit(cached.sorted[:1], input, live, n)) {
									if pick := h.uniformKeyed.pickNext(cached, mockDb, statefulMocks, mockSpentOf(mockDb), spentReaderOf(mockDb)); len(pick) > 0 {
										own := openTestOwner(mockDb, nil)
										ctx = context.WithValue(context.WithValue(ctx, ownedKey{}, own), storeKey{}, mockDb)
										beforeKindRev := ukSR.SessionRevisionByKind(models.HTTP)
										served, _, retry, err = h.strictServeFitsMode(ctx, input, live, pick, own, mockDb, n, statefulMocks, true)
										if retry {
											h.uniformKeyed.release(ukBase)
										} else if served != nil {
											h.uniformKeyed.noteCleanSessionUpdate(ukBase, beforeKindRev, ukSR.SessionRevisionByKind(models.HTTP))
										}
										return outCtx, served, retry, err
									}
								}
							}
						}
					}
				}
			}
		}
	}
	keys := []string{strictPathKey(key)}
	if !envrewrite.Active(ctx) && int64(len(input.body)) <= heavyCallBytes {
		if sum, printed := livePrint(mockDb, n, input.body); printed {
			keys = []string{strictPrintKey(key, sum), strictUnprintedKey(key)}
		}
	}
	keys = append(keys, strictWildKey(sieve.method))
	vars, ok := read(strictVarsKey)
	if !ok {
		return outCtx, nil, false, nil
	}
	perTest := vars[0]
	lists := make([][2][]*models.Mock, 0, len(keys))
	hasCands := len(vars[0]) > 0 || len(vars[1]) > 0
	for _, k := range keys {
		l, ok := read(k)
		if !ok {
			return outCtx, nil, false, nil
		}
		if len(l[0]) > 0 || len(l[1]) > 0 {
			hasCands = true
		}
		lists = append(lists, l)
		perTest = append(perTest[:len(perTest):len(perTest)], l[0]...)
	}
	if !hasCands {
		return outCtx, nil, false, nil
	}
	if endTurn != nil && *endTurn == nil && int64(len(input.body)) > heavyCallBytes {
		turn, end, aErr := admit(ctx, input.client, int64(len(input.body)))
		if aErr != nil {
			return outCtx, nil, false, aErr
		}
		*endTurn = end
		ctx, outCtx = turn, turn
	}
	own := openTestOwner(mockDb, perTest)
	ctx = context.WithValue(context.WithValue(ctx, ownedKey{}, own), storeKey{}, mockDb)

	if withVars, _ := splitVariableMocks(append(vars[0][:len(vars[0]):len(vars[0])], vars[1]...)); len(withVars) > 0 {
		// A recording that fits the call but whose variables do not hold
		// leaves the call to the strict pass alone, as exactOnly does after a
		// read: the keyed strict pass below is that comparison, and a miss
		// falls back to the whole read which reports the variable problem.
		hits, _, err := h.variablePass(ctx, input, withVars, scope, headerNoise, userBodyNoise, urlNoise)
		if err != nil {
			return outCtx, nil, false, err
		}
		if len(hits) > 0 {
			if hasURLRedaction() {
				var varMinSlots int
				hits, _, varMinSlots = filterVariableHitsByRedactedURL(input, hits, n.url)
				if varMinSlots > 0 {
					// Fall back to whole-pool variableStage so lower-slot plain
					// mocks can preempt and ambiguous redacted hits fail closed.
					return outCtx, nil, false, nil
				}
			}
			liveDest := liveDestination(ctx, input)
			hits, rollbackLogin, emitLoginNotice := h.rankLoginHeaderVarHits(ctx, input, liveDest, hits, mockDb, n)
			baseMember := h.variableMember(ctx, input, scope, headerNoise, userBodyNoise, urlNoise)
			hit, commitCursor, answered := h.pickRankedVarHit(hits, own, mockDb, statefulMocks, n, baseMember)
			if answered != nil {
				if rollbackLogin != nil {
					rollbackLogin()
				}
				return outCtx, nil, false, nil
			}
			// The keyed read read no pool: the debug line of a bind reads
			// the store's (storePlaces).
			served, problem, retry, err := h.serveVariables(ctx, hit, mockDb, func() redactedPlaces {
				return storePlaces(mockDb, hit.mock, input.url.EscapedPath())
			})
			if err != nil || retry || problem != nil {
				if rollbackLogin != nil {
					rollbackLogin()
				}
				return outCtx, nil, retry, err
			}
			if commitCursor != nil {
				commitCursor()
			}
			if emitLoginNotice != nil {
				emitLoginNotice(served)
			}
			return outCtx, served, false, nil
		}
	}

	live := liveDestination(ctx, input)
	if ukCanUse && len(perTest) == 0 && len(vars[1]) == 0 && len(lists) >= 2 && len(lists[0][1]) > 16 {
		otherNonEmpty := false
		for _, l := range lists[1:] {
			if len(l[0]) > 0 || len(l[1]) > 0 {
				otherNonEmpty = true
				break
			}
		}
		if !otherNonEmpty {
			if _, already := h.uniformKeyed.lookup(ukBase, key, ukOutsideRev, ukSessRev, ukWinSig); !already {
				bucket := lists[0][1]
				uniform := isUniformPlainSlice(bucket)
				var sorted []*models.Mock
				if uniform {
					sorted = make([]*models.Mock, len(bucket))
					copy(sorted, bucket)
					sort.SliceStable(sorted, func(i, j int) bool { return recordedBefore(sorted[i], sorted[j]) })
				}
				if curRev, curOK := integrations.OutsidePoolRevision(ukBase, models.HTTP); curOK && curRev == ukOutsideRev && ukSR.SessionRevisionByKind(models.HTTP) == ukSessRev && windowSigOpen(ukWinSig) {
					h.uniformKeyed.store(&uniformKeyedSessionEntry{
						store:       ukBase,
						key:         key,
						outsideRev:  ukOutsideRev,
						sessKindRev: ukSessRev,
						winSig:      ukWinSig,
						uniform:     uniform,
						sorted:      sorted,
					})
					if againRev, againOK := integrations.OutsidePoolRevision(ukBase, models.HTTP); !againOK || againRev != ukOutsideRev || ukSR.SessionRevisionByKind(models.HTTP) != ukSessRev || !windowSigOpen(ukWinSig) {
						h.uniformKeyed.release(ukBase)
					}
				}
				if uniform {
					nNoAbsent := n
					nNoAbsent.absent = nil
					nNoAbsent.absentVerdict = nil
					nNoAbsent.absentNames = nil
					nNoAbsent.absentBucket = models.RequestHeaderAbsentNoise{}
					if strictFitsMock(ctx, input, live, sorted[0], nNoAbsent) &&
						(n.noiseEngine == nil || hasExactHostAndLoginFit(sorted[:1], input, live, n)) {
						var pick []*models.Mock
						if cur, ok := h.uniformKeyed.lookup(ukBase, key, ukOutsideRev, ukSessRev, ukWinSig); ok {
							pick = h.uniformKeyed.pickNext(cur, mockDb, statefulMocks, mockSpentOf(mockDb), spentReaderOf(mockDb))
						} else {
							pick = h.uniformKeyed.pickNext(&uniformKeyedSessionEntry{sorted: sorted}, mockDb, statefulMocks, mockSpentOf(mockDb), spentReaderOf(mockDb))
						}
						if len(pick) > 0 {
							beforeKindRev := ukSR.SessionRevisionByKind(models.HTTP)
							served, _, retry, err = h.strictServeFitsMode(ctx, input, live, pick, own, mockDb, n, statefulMocks, true)
							if retry {
								h.uniformKeyed.release(ukBase)
							} else if served != nil {
								h.uniformKeyed.noteCleanSessionUpdate(ukBase, beforeKindRev, ukSR.SessionRevisionByKind(models.HTTP))
							}
							return outCtx, served, retry, err
						}
					}
				}
			}
		}
	}
	var fits []*models.Mock
	for t := range 2 {
		var of [][]*models.Mock
		for _, l := range lists {
			f, err := strictFits(ctx, input, live, l[t], n, h.verifying())
			if err != nil {
				return outCtx, nil, false, err
			}
			if len(f) > 0 {
				of = append(of, f)
			}
		}
		switch len(of) {
		case 0:
		case 1:
			fits = append(fits, of[0]...)
		default:
			ordered, ok := strictFitsInOrder(pr, sr, ix, t, sieve.method, of)
			if !ok {
				return outCtx, nil, false, nil
			}
			fits = append(fits, ordered...)
		}
	}
	if len(fits) == 0 {
		return outCtx, nil, false, nil
	}
	if !isDryMatch(ctx) && !n.noiseStrict && !envrewrite.Active(ctx) {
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
			if len(trueExact) > 0 && own != nil {
				hasOwnExact := false
				for _, te := range trueExact {
					if own(te) {
						hasOwnExact = true
						break
					}
				}
				if !hasOwnExact {
					for _, fm := range fits {
						if own(fm) && !fm.TestModeInfo.Concurrent {
							ownMarkedFits = append(ownMarkedFits, fm)
						}
					}
				}
			}
			if len(ownMarkedFits) > 0 {
				fits = ownMarkedFits
			} else if len(trueExact) == 0 {
				if len(fits) != 1 || fits[0] == nil || fits[0].TestModeInfo.Concurrent || len(fits[0].Spec.ReqBodyNoise) > 0 || len(fits[0].Noise) > 0 {
					return outCtx, nil, false, nil
				}
			} else {
				fits = trueExact
			}
		}
	}
	if !isDryMatch(ctx) && !n.noiseStrict && requestHasClockDateOrTime(input) && clockMovedFromFits(fits, mockDb) && requestHasNearNowClockToken(input, mockDb) {
		return outCtx, nil, false, nil
	}
	// When answered != nil, strictServeFits returns (nil, answered, false, nil),
	// so returning (served, retry, err) falls back to the whole read.
	served, _, retry, err = h.strictServeFits(ctx, input, live, fits, own, mockDb, n, statefulMocks)
	return outCtx, served, retry, err
}

// strictFitsInOrder are the fits of, found in several lists of tier t (0
// the per-test tier, 1 the session one), in the tier's order: that of the
// tier's list of method (strictMethodKey), which files every recording of
// those lists. ok is false where that list cannot be read, or no longer holds
// every one of them (the store changed since): the call reads the whole pool.
func strictFitsInOrder(pr integrations.PerTestKeyRanger, sr integrations.SessionKeyReader, ix *integrations.MockIndex, t int, method string, of [][]*models.Mock) ([]*models.Mock, bool) {
	want := map[*models.Mock]bool{}
	for _, f := range of {
		for _, m := range f {
			want[m] = true
		}
	}
	need := len(want)
	out := make([]*models.Mock, 0, need)
	keep := func(mk *models.Mock) bool {
		if want[mk] {
			delete(want, mk)
			out = append(out, mk)
		}
		return len(out) < need
	}
	var err error
	if t == 0 {
		err = pr.RangePerTestMocksWithKey(ix, strictMethodKey(method), keep)
	} else {
		err = sr.RangeSessionMocksWithKey(ix, strictMethodKey(method), keep)
	}
	return out, err == nil && len(out) == need
}
