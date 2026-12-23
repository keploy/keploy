package http

import (
	"context"
	"encoding/binary"
	"sync"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
)

// strictKeyIndexes holds an index for each url noise a strict call read
// through (strictKeyIndexOf), by its patterns, at most noiseIndexesCap of
// them, along with each index's ReqBodyNoise mask registry.
var strictKeyIndexes struct {
	mu   sync.Mutex
	m    map[string]*integrations.MockIndex
	regs map[string]*strictMaskRegistry
}

type pathMaskSet struct {
	seen  map[string]struct{}
	masks []*bodyNoiseMask // copy-on-write so RLock snapshots never race
}

// strictMaskRegistry records the distinct bodyNoiseMask signatures filed under
// each strictKey path by one strictKeyIndex. Bounded at maxMasksPerBucket per
// path; any excess masks fall back to strictUnprintedKey (fail-closed).
type strictMaskRegistry struct {
	mu     sync.RWMutex
	byPath map[string]*pathMaskSet
}

func (r *strictMaskRegistry) record(pathKey string, mask *bodyNoiseMask) bool {
	if r == nil || mask == nil {
		return false
	}
	r.mu.RLock()
	ps := r.byPath[pathKey]
	if ps != nil {
		if _, ok := ps.seen[mask.sig]; ok {
			r.mu.RUnlock()
			return true
		}
		if len(ps.masks) >= maxMasksPerBucket {
			r.mu.RUnlock()
			return false
		}
	}
	r.mu.RUnlock()

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.byPath == nil {
		r.byPath = make(map[string]*pathMaskSet)
	}
	ps = r.byPath[pathKey]
	if ps == nil {
		ps = &pathMaskSet{seen: make(map[string]struct{})}
		r.byPath[pathKey] = ps
	}
	if _, ok := ps.seen[mask.sig]; ok {
		return true
	}
	if len(ps.masks) >= maxMasksPerBucket {
		return false
	}
	ps.seen[mask.sig] = struct{}{}
	next := make([]*bodyNoiseMask, len(ps.masks)+1)
	copy(next, ps.masks)
	next[len(ps.masks)] = mask
	ps.masks = next
	return true
}

func (r *strictMaskRegistry) masksFor(pathKey string) []*bodyNoiseMask {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	ps := r.byPath[pathKey]
	var out []*bodyNoiseMask
	if ps != nil {
		out = ps.masks
	}
	r.mu.RUnlock()
	return out
}

// strictKeyIndexOf is the index that files each HTTP recording, under n's
// url noise, as a call with no exact view reads it
// (keyedStrictRead), and as buildStrictIndex files a staging generation:
//   - one that declares variables under strictVarsKey: the variable pass
//     reads every one of them;
//   - one that learned a place of its URL (learnsURL) under its method alone
//     (strictWildKey), since strictSieve lets a call of any path be it;
//   - any other under its method and its path with the url noise masked
//     (strictKey) as strictPathKey, and, by its body, under its print
//     (plainPrint: strictPrintKey), its ReqBodyNoise-masked JSON print
//     (maskedPrint: strictMaskedPrintKey), or under strictUnprintedKey where
//     the strict pass compares its body otherwise;
//   - each of the last two kinds under its method too (strictMethodKey).
//
// A recording of no request is filed under none of the last three: it is no
// call (strictSieve).
func strictKeyIndexOf(n strictNoise) *integrations.MockIndex {
	ix, _ := strictKeyIndexEntryOf(n)
	return ix
}

func strictKeyIndexEntryOf(n strictNoise) (*integrations.MockIndex, *strictMaskRegistry) {
	cfg := urlNoiseKey(n.url)
	strictKeyIndexes.mu.Lock()
	defer strictKeyIndexes.mu.Unlock()
	if ix := strictKeyIndexes.m[cfg]; ix != nil {
		return ix, strictKeyIndexes.regs[cfg]
	}
	if strictKeyIndexes.m == nil || len(strictKeyIndexes.m) >= noiseIndexesCap {
		strictKeyIndexes.m = map[string]*integrations.MockIndex{}
		strictKeyIndexes.regs = map[string]*strictMaskRegistry{}
	}
	url := strictNoise{url: n.url}
	reg := &strictMaskRegistry{}
	ix := &integrations.MockIndex{Keys: func(m *models.Mock) []string { return strictKeysWithMasks(m, url, reg) }}
	strictKeyIndexes.m[cfg] = ix
	strictKeyIndexes.regs[cfg] = reg
	return ix, reg
}

// strictKeys are the keys strictKeyIndexOf files m under, url noise n.
func strictKeys(m *models.Mock, n strictNoise) []string {
	return strictKeysWithMasks(m, n, nil)
}

func strictKeysWithMasks(m *models.Mock, n strictNoise, reg *strictMaskRegistry) []string {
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
	if sum, ok := plainPrint(m); ok {
		return []string{strictMethodKey(method), strictPathKey(k), strictPrintKey(k, sum)}
	}
	if reg != nil {
		if mask, sum, ok := maskedPrint(m); ok {
			if mask == nil {
				return []string{strictMethodKey(method), strictPathKey(k), strictPrintKey(k, sum)}
			}
			if reg.record(k, mask) {
				return []string{
					strictMethodKey(method),
					strictPathKey(k),
					strictMaskedPrintKey(k, mask.sigHash, sum),
					strictMaskedAnyKey(k),
					strictMaskedMaskKey(k, mask.sigHash),
				}
			}
		}
	}
	return []string{strictMethodKey(method), strictPathKey(k), strictUnprintedKey(k)}
}

// The keys of strictKeyIndexOf: each kind begins with a letter of its own,
// and a method holds no space, so no two kinds, methods or paths share one.
const strictVarsKey = "v"

func strictWildKey(method string) string {
	switch method {
	case "GET":
		return "wGET"
	case "POST":
		return "wPOST"
	case "PUT":
		return "wPUT"
	case "DELETE":
		return "wDELETE"
	case "PATCH":
		return "wPATCH"
	case "HEAD":
		return "wHEAD"
	case "OPTIONS":
		return "wOPTIONS"
	default:
		return "w" + method
	}
}

func strictMethodKey(method string) string {
	switch method {
	case "GET":
		return "mGET"
	case "POST":
		return "mPOST"
	case "PUT":
		return "mPUT"
	case "DELETE":
		return "mDELETE"
	case "PATCH":
		return "mPATCH"
	case "HEAD":
		return "mHEAD"
	case "OPTIONS":
		return "mOPTIONS"
	default:
		return "m" + method
	}
}

// strictPathKey is the key of the recordings of the strict key k (strictKey:
// a method and a masked path).
func strictPathKey(k string) string { return "s" + k }

// strictUnprintedKey is the key of the recordings of the strict key k whose
// body the strict pass compares otherwise than by its print (plainPrint /
// maskedPrint).
func strictUnprintedKey(k string) string { return "u" + k }

// strictPrintKey is the key of the recordings of the strict key k whose body
// has the print sum. The print is its last 8 bytes, so two keys are one only
// where both k and sum are.
func strictPrintKey(k string, sum uint64) string {
	buf := make([]byte, 1+len(k)+8)
	buf[0] = 'b'
	copy(buf[1:], k)
	binary.LittleEndian.PutUint64(buf[1+len(k):], sum)
	return string(buf)
}

// strictMaskedPrintKey is the key of recordings of strict key k whose JSON
// body under mask sigHash has masked print sum.
func strictMaskedPrintKey(k string, sigHash, sum uint64) string {
	buf := make([]byte, 1+len(k)+16)
	buf[0] = 'n'
	copy(buf[1:], k)
	binary.LittleEndian.PutUint64(buf[1+len(k):], sigHash)
	binary.LittleEndian.PutUint64(buf[1+len(k)+8:], sum)
	return string(buf)
}

// strictMaskedAnyKey marks that at least one recording of strict key k is
// filed under a masked print key, enabling O(1) skip for plain-only paths.
func strictMaskedAnyKey(k string) string { return "a" + k }

// strictMaskedMaskKey marks that at least one recording of strict key k in
// this store uses mask sigHash, avoiding hashing live bodies against masks
// seen only in other stores.
func strictMaskedMaskKey(k string, sigHash uint64) string {
	buf := make([]byte, 1+len(k)+8)
	buf[0] = 'p'
	copy(buf[1:], k)
	binary.LittleEndian.PutUint64(buf[1+len(k):], sigHash)
	return string(buf)
}

// KeyedStrictRead answers a call with no exact view, through the stores' key
// indexes (strictKeyIndexOf), as matchCascade's read of the whole pool answers
// it, the recordings that declare variables through the variable pass, then
// the rest through the strict pass:
//   - The variable pass reads every recording that declares variables, the
//
// Per-test ones, then the session ones, less what is spent, as
// splitVariableMocks orders them out of the read's pool, so it finds the hits
// it finds there and serves the one it serves there;
//   - The strict pass reads, of each tier, the recordings strictSieve lets
//
// Be the call: of the call's method and masked path, and of those, where the
// call's body has a print (livePrint), only the ones of that print and those
// whose body it compares otherwise (bodyBucket.of), and those of its method
// that learned a place of their URL. Each list is in the tier's order, and
// fits are compared on each recording alone, so the fits of one list are the
// read's fits of that tier in order; where two lists of a tier hold fits, they
// are put in the order of the tier's list of the call's method, which holds
// both (strictFitsInOrder).
//
// Its one caller, matchCascade, calls it alone. served nil and retry false is
// no answer here, and the call reads the whole pool: an exact view or a
// stateful sequence view is in force, the store reads no key, or any outcome
// but an answer (a miss, a recording with variables that fits the call but
// whose variables do not hold, an answered stateful walk), which the read
// decides and reports. So each call is answered, missed and reported as the
// whole read does it. retry is true when another connection took the recording
// first, or a variable's bind met another's, as the read retries then.
func (h *HTTP) keyedStrictRead(ctx context.Context, input *req, mockDb integrations.MockMemDb, scope varScope, n strictNoise, headerNoise, userBodyNoise map[string][]string, urlNoise []string, statefulMocks bool) (served *models.Mock, retry bool, err error) {
	if integrations.ExactServing(mockDb) {
		return nil, false, nil
	}
	if _, exact := integrations.SequenceViewOf(mockDb); exact {
		return nil, false, nil
	}
	pr, ok := mockDb.(integrations.PerTestKeyRanger)
	if !ok {
		return nil, false, nil
	}
	sr, ok := mockDb.(integrations.SessionKeyReader)
	if !ok {
		return nil, false, nil
	}
	ix, reg := strictKeyIndexEntryOf(n)
	// Reuse one backing buffer and one visitor closure across all keyed reads
	// in this call so empty keys allocate nothing.
	var keyed []*models.Mock
	add := func(mk *models.Mock) bool {
		keyed = append(keyed, mk)
		return true
	}
	read := func(key string) (tiers [2][]*models.Mock, ok bool) {
		start := len(keyed)
		if err := pr.RangePerTestMocksWithKey(ix, key, add); err != nil {
			utils.LogError(h.Logger, err, "failed to get per-test mocks")
			return tiers, false
		}
		split := len(keyed)
		if err := sr.RangeSessionMocksWithKey(ix, key, add); err != nil {
			utils.LogError(h.Logger, err, "failed to get session mocks")
			return tiers, false
		}
		end := len(keyed)
		if split > start {
			tiers[0] = filterHTTPPrimary(integrations.WithoutSpent(mockDb, keyed[start:split:split]))
		}
		if end > split {
			tiers[1] = filterHTTPPrimary(integrations.WithoutSpent(mockDb, keyed[split:end:end]))
		}
		return tiers, true
	}
	var foundAny bool
	stopFirst := func(*models.Mock) bool {
		foundAny = true
		return false
	}
	hasKey := func(key string) (present bool, ok bool) {
		foundAny = false
		if err := pr.RangePerTestMocksWithKey(ix, key, stopFirst); err != nil {
			utils.LogError(h.Logger, err, "failed to get per-test mocks")
			return false, false
		}
		if foundAny {
			return true, true
		}
		if err := sr.RangeSessionMocksWithKey(ix, key, stopFirst); err != nil {
			utils.LogError(h.Logger, err, "failed to get session mocks")
			return false, false
		}
		return foundAny, true
	}

	// Read strictVarsKey FIRST so both trees build their keyIndex (and populate
	// reg with any masked body signatures) before we probe masked keys.
	vars, ok := read(strictVarsKey)
	if !ok {
		return nil, false, nil
	}
	sieve := newStrictSieve(input, n)
	key := sieve.method + " " + sieve.masked
	perTest := vars[0]
	var listsBuf [6][2][]*models.Mock
	lists := listsBuf[:0]
	appendList := func(k string) bool {
		l, ok := read(k)
		if !ok {
			return false
		}
		if len(l[0]) > 0 || len(l[1]) > 0 {
			lists = append(lists, l)
			if len(l[0]) > 0 {
				perTest = append(perTest[:len(perTest):len(perTest)], l[0]...)
			}
		}
		return true
	}
	if sum, printed := livePrintFor(ctx, mockDb, n, input.body); printed {
		if !appendList(strictPrintKey(key, sum)) {
			return nil, false, nil
		}
		hasMasked, ok := hasKey(strictMaskedAnyKey(key))
		if !ok {
			return nil, false, nil
		}
		fallbackToPath := false
		if hasMasked {
			isJSONObjOrArr := isJSONObjectOrArrayTrimmed(input.body)
			masks := reg.masksFor(key)
			readMasks := func(ms []*bodyNoiseMask, total int) bool {
				if !isJSONObjOrArr {
					return true
				}
				for _, mask := range ms {
					if total > 1 {
						hasThis, ok := hasKey(strictMaskedMaskKey(key, mask.sigHash))
						if !ok {
							return false
						}
						if !hasThis {
							continue
						}
					}
					msum, mok := maskedLiveBodyPrint(input.body, mask)
					if !mok {
						fallbackToPath = true
						return true
					}
					if !appendList(strictMaskedPrintKey(key, mask.sigHash, msum)) {
						return false
					}
				}
				return true
			}
			if !readMasks(masks, len(masks)) {
				return nil, false, nil
			}
			if fallbackToPath {
				lists = lists[:0]
				perTest = vars[0]
				if !appendList(strictPathKey(key)) {
					return nil, false, nil
				}
			} else {
				if !appendList(strictUnprintedKey(key)) {
					return nil, false, nil
				}
				// Re-check registry in case a concurrent insert added a new
				// mask while we were reading.
				if after := reg.masksFor(key); len(after) > len(masks) {
					if !readMasks(after[len(masks):], len(after)) {
						return nil, false, nil
					}
					if fallbackToPath {
						lists = lists[:0]
						perTest = vars[0]
						if !appendList(strictPathKey(key)) {
							return nil, false, nil
						}
					}
				}
			}
		} else {
			if !appendList(strictUnprintedKey(key)) {
				return nil, false, nil
			}
		}
		if !appendList(strictWildKey(sieve.method)) {
			return nil, false, nil
		}
	} else {
		if !appendList(strictPathKey(key)) || !appendList(strictWildKey(sieve.method)) {
			return nil, false, nil
		}
	}

	own := openTestOwner(mockDb, perTest)
	ctx = context.WithValue(context.WithValue(ctx, ownedKey{}, own), storeKey{}, mockDb)

	if len(vars[0]) > 0 || len(vars[1]) > 0 {
		if withVars, _ := splitVariableMocks(append(vars[0][:len(vars[0]):len(vars[0])], vars[1]...)); len(withVars) > 0 {
			// A recording that fits the call but whose variables do not hold
			// leaves the call to the strict pass alone, as exactOnly does after a
			// read: the keyed strict pass below is that comparison, and a miss
			// falls back to the whole read which reports the variable problem.
			hits, _, err := h.variablePass(ctx, input, withVars, scope, headerNoise, userBodyNoise, urlNoise)
			if err != nil {
				return nil, false, err
			}
			if len(hits) > 0 {
				if hasURLRedaction() {
					var varMinSlots int
					hits, _, varMinSlots = filterVariableHitsByRedactedURL(input, hits, n.url)
					if varMinSlots > 0 {
						// Fall back to whole-pool variableStage so lower-slot plain
						// mocks can preempt and ambiguous redacted hits fail closed.
						return nil, false, nil
					}
				}
				hit, commitCursor, answered := h.pickHit(hits, own, mockDb, statefulMocks, h.variableMember(ctx, input, scope, headerNoise, userBodyNoise, urlNoise))
				if answered != nil {
					return nil, false, nil
				}
				// The keyed read read no pool: the debug line of a bind reads
				// the store's (storePlaces).
				served, problem, retry, err := h.serveVariables(ctx, hit, mockDb, func() redactedPlaces {
					return storePlaces(mockDb, hit.mock, input.url.EscapedPath())
				})
				if err != nil || retry || problem != nil {
					return nil, retry, err
				}
				if commitCursor != nil {
					commitCursor()
				}
				return served, false, nil
			}
		}
	}

	live := liveDestination(ctx, input)
	var fits []*models.Mock
	for t := range 2 {
		var of [][]*models.Mock
		for _, l := range lists {
			if len(l[t]) == 0 {
				continue
			}
			f, err := strictFits(ctx, input, live, l[t], n, h.verifying())
			if err != nil {
				return nil, false, err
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
				return nil, false, nil
			}
			fits = append(fits, ordered...)
		}
	}
	fits = filterKeptForRepeats(mockDb, input.body, fits)
	if len(fits) == 0 {
		return nil, false, nil
	}
	// When answered != nil, strictServeFits returns (nil, answered, false, nil),
	// so returning (served, retry, err) falls back to the whole read.
	served, _, retry, err = h.strictServeFits(ctx, input, live, fits, own, mockDb, n, statefulMocks)
	return served, retry, err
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
