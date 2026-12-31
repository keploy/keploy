package http

import (
	"context"
	"encoding/json"
	"hash/fnv"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

const (
	maxWordSkeletonBodyBytes = 64 << 10 // 64 KiB cap (matches clock-distance JSON body scan)
	maxWordSkeletonScanBytes = 2048     // cap per-field scan so large prose blobs stay O(1)
	maxWordSkeletonTokens    = 64       // cap kept words per field

	// Cardinality thresholds for deciding whether a route field's word skeleton
	// represents fixed templates (eligible to override recorded order) or
	// high-cardinality generated text (where accidental name/month/phrase
	// collisions must never overtake recorded order):
	//   - total < 8: small candidate pools always allow word-skeleton tie-break.
	//   - distinct <= 8: fixed-template routes (e.g. heartbeat vs order placed).
	//   - count >= 3 && count*10 >= total: a dominant repeated template (>= 10%
	//     of the pool, e.g. repeated heartbeats alongside random request lines).
	wordSkelMinPoolForHighCard = 8
	wordSkelMaxFixedTemplates  = 8
	wordSkelDominantMinCount   = 3
	wordSkelDominantPctDenom   = 10
)

var (
	// Used only on the narrow reclaim path to catch embedded fixed dates or
	// RFC3339 timestamps inside noise-marked text fields.
	wordMaskTimestampRE = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?\b`)
	wordMaskDateRE      = regexp.MustCompile(`\b(?:\d{4}[-/]\d{2}[-/]\d{2}|\d{2}[-/]\d{2}[-/]\d{4})\b`)
)

// maskTextNumbersCodesTimes extracts the sequence of real fixed words from s
// (ASCII letters only, length >= 4, not all hex) in a single pass with zero
// regular expressions. Any token containing digits, underscores, or hyphens
// (timestamps, UUIDs, dates, times, mixed-digit IDs, numbers) or composed
// solely of hex letters (a-f) is skipped, and scanning is bounded to the first
// maxWordSkeletonScanBytes / maxWordSkeletonTokens so large prose blobs stay
// O(1).
func maskTextNumbersCodesTimes(s string) string {
	if s == "" {
		return ""
	}
	var sb strings.Builder
	kept := 0
	i := 0
	n := len(s)
	for i < n && i < maxWordSkeletonScanBytes && kept < maxWordSkeletonTokens {
		if isWordTokenByte(s[i]) {
			start := i
			allLetters := true
			allHex := true
			for i < n && isWordTokenByte(s[i]) {
				c := s[i]
				isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
				if !isLetter {
					allLetters = false
				}
				isHex := (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
				if !isHex {
					allHex = false
				}
				i++
			}
			tokLen := i - start
			if allLetters && tokLen >= 4 && !allHex {
				if kept > 0 {
					sb.WriteByte(' ')
				}
				for j := start; j < i; j++ {
					sb.WriteByte(s[j] | 0x20)
				}
				kept++
			}
			continue
		}
		i++
	}
	return sb.String()
}

func isWordTokenByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
}

func hasRealWordSkeleton(s string) bool {
	return s != ""
}

func looksLikeFormBody(b []byte) bool {
	hasEq := false
	for _, c := range b {
		switch c {
		case ' ', '\t', '\r', '\n', '<', '{', '[':
			return false
		case '=':
			hasEq = true
		}
	}
	return hasEq
}

const (
	wordSkelKindNone uint8 = iota
	wordSkelKindJSON
	wordSkelKindForm
	wordSkelKindPlain
)

type wordSkeletonField struct {
	path string
	skel string
	hash uint64
}

type preparedWordSkeleton struct {
	kind   uint8
	fields []wordSkeletonField
	byPath map[string]string
}

type wordSkeletonScore struct {
	diffs    int
	compared int
	matches  int
}

func hashWordSkelField(kind uint8, path, skel string) uint64 {
	h := fnv.New64a()
	var k [2]byte
	k[0] = kind
	k[1] = 0
	_, _ = h.Write(k[:])
	_, _ = h.Write([]byte(path))
	_, _ = h.Write(k[1:])
	_, _ = h.Write([]byte(skel))
	return h.Sum64()
}

func (p *preparedWordSkeleton) addField(path, skel string) {
	if !hasRealWordSkeleton(skel) {
		return
	}
	if p.byPath == nil {
		p.byPath = make(map[string]string, 4)
	}
	p.byPath[path] = skel
	p.fields = append(p.fields, wordSkeletonField{
		path: path,
		skel: skel,
		hash: hashWordSkelField(p.kind, path, skel),
	})
}

func prepareWordSkeleton(body []byte) preparedWordSkeleton {
	if len(body) == 0 || len(body) > maxWordSkeletonBodyBytes {
		return preparedWordSkeleton{}
	}
	if pkg.IsJSON(body) {
		var v any
		if err := json.Unmarshal(body, &v); err != nil {
			return preparedWordSkeleton{}
		}
		out := preparedWordSkeleton{kind: wordSkelKindJSON}
		collectJSONWordSkeleton(v, "", 0, &out)
		return out
	}
	if looksLikeFormBody(body) {
		if q, err := url.ParseQuery(string(body)); err == nil && len(q) > 0 {
			out := preparedWordSkeleton{kind: wordSkelKindForm}
			for k, vs := range q {
				nStr := strconv.Itoa(len(vs))
				for i, v := range vs {
					m := maskTextNumbersCodesTimes(v)
					if !hasRealWordSkeleton(m) {
						continue
					}
					path := k + "\x00" + nStr + "\x00" + strconv.Itoa(i)
					out.addField(path, m)
				}
			}
			return out
		}
	}
	m := maskTextNumbersCodesTimes(string(body))
	if !hasRealWordSkeleton(m) {
		return preparedWordSkeleton{}
	}
	out := preparedWordSkeleton{kind: wordSkelKindPlain}
	out.addField("", m)
	return out
}

func collectJSONWordSkeleton(v any, prefix string, depth int, out *preparedWordSkeleton) {
	if depth > 32 {
		return
	}
	switch tv := v.(type) {
	case map[string]any:
		for k, child := range tv {
			next := k
			if prefix != "" {
				next = prefix + "\x00" + k
			}
			collectJSONWordSkeleton(child, next, depth+1, out)
		}
	case []any:
		for i, child := range tv {
			next := prefix + "\x00" + strconv.Itoa(i)
			collectJSONWordSkeleton(child, next, depth+1, out)
		}
	case string:
		m := maskTextNumbersCodesTimes(tv)
		if hasRealWordSkeleton(m) {
			out.addField(prefix, m)
		}
	}
}

func comparePreparedWordSkeleton(live, rec *preparedWordSkeleton) wordSkeletonScore {
	if live == nil || rec == nil || live.kind == wordSkelKindNone || live.kind != rec.kind || len(live.fields) == 0 || len(rec.byPath) == 0 {
		return wordSkeletonScore{}
	}
	var sc wordSkeletonScore
	for _, lf := range live.fields {
		rs, ok := rec.byPath[lf.path]
		if !ok {
			continue
		}
		sc.compared++
		if lf.skel != rs {
			sc.diffs++
		} else {
			sc.matches++
		}
	}
	return sc
}

func wordScoreForMock(live *preparedWordSkeleton, m *models.Mock, cache map[*models.Mock]wordSkeletonScore) wordSkeletonScore {
	if live == nil || live.kind == wordSkelKindNone || len(live.fields) == 0 || m == nil || m.Spec.HTTPReq == nil {
		return wordSkeletonScore{}
	}
	if cache != nil {
		if sc, ok := cache[m]; ok {
			return sc
		}
	}
	rs := prepareWordSkeleton(recordedBody(m.Spec.HTTPReq))
	sc := comparePreparedWordSkeleton(live, &rs)
	if cache != nil {
		cache[m] = sc
	}
	return sc
}

func wordSkelHashEligible(total, distinct, count int) bool {
	if total < wordSkelMinPoolForHighCard || distinct <= wordSkelMaxFixedTemplates {
		return true
	}
	return count >= wordSkelDominantMinCount && count*wordSkelDominantPctDenom >= total
}

type wordSkelPathKey struct {
	kind uint8
	path string
}

type wordSkelFieldStat struct {
	total  int
	counts map[uint64]int
}

type wordSkelStatsAcc struct {
	stats map[wordSkelPathKey]*wordSkelFieldStat
}

func (a *wordSkelStatsAcc) addBody(recBody []byte) {
	if len(recBody) == 0 || len(recBody) > maxWordSkeletonBodyBytes {
		return
	}
	ps := prepareWordSkeleton(recBody)
	if len(ps.fields) == 0 {
		return
	}
	if a.stats == nil {
		a.stats = make(map[wordSkelPathKey]*wordSkelFieldStat, 2)
	}
	for _, f := range ps.fields {
		pk := wordSkelPathKey{kind: ps.kind, path: f.path}
		fs := a.stats[pk]
		if fs == nil {
			fs = &wordSkelFieldStat{counts: make(map[uint64]int, 4)}
			a.stats[pk] = fs
		}
		fs.total++
		fs.counts[f.hash]++
	}
}

func (a *wordSkelStatsAcc) eligible() map[uint64]struct{} {
	if len(a.stats) == 0 {
		return nil
	}
	var eligible map[uint64]struct{}
	for _, fs := range a.stats {
		distinct := len(fs.counts)
		for h, cnt := range fs.counts {
			if wordSkelHashEligible(fs.total, distinct, cnt) {
				if eligible == nil {
					eligible = make(map[uint64]struct{}, 4)
				}
				eligible[h] = struct{}{}
			}
		}
	}
	return eligible
}

func buildWordSkelEligibleKeys(ctx context.Context, recs []*models.Mock) map[uint64]struct{} {
	if len(recs) == 0 {
		return nil
	}
	var acc wordSkelStatsAcc
	for i, m := range recs {
		if i&63 == 0 && ctx != nil && ctx.Err() != nil {
			return nil
		}
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		acc.addBody(recordedBody(m.Spec.HTTPReq))
	}
	return acc.eligible()
}

type wordSkelRouteSlot struct {
	scopeRev uint64
}

type wordSkelRouteEntry struct {
	elig  map[uint64]struct{}
	found bool
}

type wordSkelRouteSnap struct {
	gen      uint64
	allBuilt bool
	byRoute  map[string]wordSkelRouteEntry // "METHOD\x00/normalized/path" -> eligible skeleton hashes
}

type wordSkelRouteHolder struct {
	mu      sync.RWMutex
	buildMu sync.Mutex
	slotKey wordSkelRouteSlot
	snap    *wordSkelRouteSnap
	hooked  bool
}

func wordSkelCacheGen(mockDb integrations.MockMemDb) (uint64, bool) {
	if mockDb == nil {
		return 0, false
	}
	if recGen, ok := integrations.RecordedSetGenOf(mockDb); ok && recGen != 0 && integrations.KeptGeneration(recGen) {
		return recGen, true
	}
	if epoch, ok := integrations.StagingEpochOf(mockDb); ok && epoch != 0 && integrations.KeptGeneration(epoch) {
		return epoch, true
	}
	return 0, false
}

func (h *wordSkelRouteHolder) invalidateIfStale(base integrations.MockMemDb) bool {
	gen, ok := wordSkelCacheGen(base)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.snap == nil {
		h.hooked = false
		return true
	}
	if !ok || h.snap.gen != gen {
		h.snap = nil
		h.hooked = false
		return true
	}
	return false
}

func (h *wordSkelRouteHolder) armWhenRestaged(base integrations.MockMemDb) {
	for {
		var state atomic.Int32
		integrations.WhenRestaged(base, h.slotKey, func() {
			if !h.invalidateIfStale(base) {
				if state.CompareAndSwap(0, 2) {
					return
				}
				h.armWhenRestaged(base)
			}
		})
		if state.CompareAndSwap(0, 1) {
			h.invalidateIfStale(base)
			return
		}
		if h.invalidateIfStale(base) {
			return
		}
	}
}

// wordSkelURLPath extracts the recorded URL path directly without populating
// parsedRecordings (parsedOf), matching parseRecordedParts's path extraction.
func wordSkelURLPath(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	if path, ok := recordedURLPath(rawURL); ok {
		return path
	}
	return rawURL
}

// getWordSkelRouteEligible returns the route's eligible word-skeleton hashes
// for (method, rawPath), computed lazily per route via the key-projection
// HTTP word-skeleton reader (compactKeyIndex exact path key + pinned/resident
// HTTP mocks) without buffering 30k *models.Mock structs or populating
// parsedRecordings/kindCache. Falls back to streaming across all routes when
// mockDb lacks a key-projection reader.
//
// okSnap is true when mockDb's recorded set could be inspected and cached;
// found is true when at least one recording existed on the queried route.
func getWordSkelRouteEligible(ctx context.Context, mockDb integrations.MockMemDb, method, rawPath string) (elig map[uint64]struct{}, found bool, okSnap bool) {
	if mockDb == nil {
		return nil, false, false
	}
	base, ok := cacheKeyBase(mockDb)
	if !ok {
		return nil, false, false
	}
	gen, okGen := wordSkelCacheGen(mockDb)
	if !okGen {
		return nil, false, false
	}
	slot := wordSkelRouteSlot{scopeRev: httpScopedKeepRev(mockDb)}
	rawHolder, kept := integrations.Keep(base, slot, func() any {
		return &wordSkelRouteHolder{slotKey: slot}
	})
	if !kept {
		return nil, false, false
	}
	holder := rawHolder.(*wordSkelRouteHolder)
	normPath := normalizeExactPath(rawPath)
	rk := method + "\x00" + normPath

	holder.mu.RLock()
	if holder.snap != nil && holder.snap.gen == gen {
		if entry, hit := holder.snap.byRoute[rk]; hit {
			holder.mu.RUnlock()
			return entry.elig, entry.found, true
		}
		if holder.snap.allBuilt {
			holder.mu.RUnlock()
			return nil, false, true
		}
	}
	holder.mu.RUnlock()

	holder.buildMu.Lock()
	defer holder.buildMu.Unlock()

	holder.mu.RLock()
	if holder.snap != nil && holder.snap.gen == gen {
		if entry, hit := holder.snap.byRoute[rk]; hit {
			holder.mu.RUnlock()
			return entry.elig, entry.found, true
		}
		if holder.snap.allBuilt {
			holder.mu.RUnlock()
			return nil, false, true
		}
	}
	holder.mu.RUnlock()

	if curGen, okCur := wordSkelCacheGen(mockDb); !okCur || curGen != gen {
		return nil, false, false
	}

	// Fast path: key-indexed + gob key-projection reader scoped to this route
	// (plus pinned/resident HTTP mocks). Also query empty-path key when
	// normPath == "/" so URLs with u.Path == "" match normalizeExactPath.
	windowKeys := []string{httpWindowExactKey(method, normPath)}
	if normPath == "/" {
		windowKeys = append(windowKeys, httpWindowExactKey(method, ""))
	}
	var routeAcc wordSkelStatsAcc
	matchedRoute := false
	seenRoute := make(map[string]struct{}, 32)
	var projCount int
	projWhole, projErr := integrations.RangeRecordedHTTPWordSkel(mockDb, windowKeys, func(name, mMethod, rawURL string, body []byte) bool {
		if projCount&63 == 0 && ctx != nil && ctx.Err() != nil {
			return false
		}
		projCount++
		if name != "" {
			if _, dup := seenRoute[name]; dup {
				return true
			}
			seenRoute[name] = struct{}{}
		}
		if mMethod != method {
			return true
		}
		rp := wordSkelURLPath(rawURL)
		if rp == "" || normalizeExactPath(rp) != normPath {
			return true
		}
		matchedRoute = true
		routeAcc.addBody(body)
		return true
	})
	if ctx != nil && ctx.Err() != nil {
		return nil, false, false
	}
	if projWhole && projErr == nil {
		if againGen, okAgain := wordSkelCacheGen(mockDb); !okAgain || againGen != gen {
			return nil, false, false
		}
		entry := wordSkelRouteEntry{elig: routeAcc.eligible(), found: matchedRoute}
		holder.mu.Lock()
		needHook := !holder.hooked
		if holder.snap == nil || holder.snap.gen != gen {
			holder.snap = &wordSkelRouteSnap{
				gen:     gen,
				byRoute: make(map[string]wordSkelRouteEntry, 8),
			}
		}
		holder.snap.byRoute[rk] = entry
		if needHook {
			holder.hooked = true
		}
		holder.mu.Unlock()
		if needHook {
			holder.armWhenRestaged(base)
		}
		return entry.elig, entry.found, true
	}

	// Fallback path (non-disk / custom MockMemDb): stream directly into per-route
	// skeleton counters without buffering []*models.Mock or populating parsedOf.
	byRouteAcc := make(map[string]*wordSkelStatsAcc, 8)
	seen := make(map[string]struct{}, 64)
	addMock := func(m *models.Mock) {
		if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
			return
		}
		if m.Name != "" {
			if _, dup := seen[m.Name]; dup {
				return
			}
			seen[m.Name] = struct{}{}
		}
		rp := wordSkelURLPath(m.Spec.HTTPReq.URL)
		if rp == "" {
			return
		}
		mrk := string(m.Spec.HTTPReq.Method) + "\x00" + normalizeExactPath(rp)
		acc := byRouteAcc[mrk]
		if acc == nil {
			acc = &wordSkelStatsAcc{}
			byRouteAcc[mrk] = acc
		}
		acc.addBody(recordedBody(m.Spec.HTTPReq))
	}

	var rangeCount int
	visitWordOrder := func(_ string, load func() (*models.Mock, error)) bool {
		if rangeCount&63 == 0 && ctx != nil && ctx.Err() != nil {
			return false
		}
		rangeCount++
		m, err := load()
		if err != nil {
			return false
		}
		addMock(m)
		return true
	}
	var whole bool
	var rangeErr error
	if c, ok := mockDb.(integrations.BeforeFirstTestChecker); ok && c.BeforeFirstTest() {
		whole, rangeErr = integrations.RangeAllRecordedSetRequestsOnly(mockDb, visitWordOrder)
	} else {
		whole, rangeErr = integrations.RangeRecordedSetRequestsOnly(mockDb, models.HTTP, visitWordOrder)
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, false, false
	}
	if !whole || rangeErr != nil {
		wholeAll, allErr := integrations.RangeAllRecordedSetRequestsOnly(mockDb, visitWordOrder)
		if ctx != nil && ctx.Err() != nil {
			return nil, false, false
		}
		if !wholeAll || allErr != nil {
			for _, m := range stagedOf(mockDb) {
				addMock(m)
			}
		}
	}
	if len(byRouteAcc) == 0 {
		return nil, false, false
	}

	byRoute := make(map[string]wordSkelRouteEntry, len(byRouteAcc))
	for mrk, acc := range byRouteAcc {
		if ctx != nil && ctx.Err() != nil {
			return nil, false, false
		}
		byRoute[mrk] = wordSkelRouteEntry{elig: acc.eligible(), found: true}
	}

	if againGen, okAgain := wordSkelCacheGen(mockDb); !okAgain || againGen != gen {
		return nil, false, false
	}
	snap := &wordSkelRouteSnap{gen: gen, allBuilt: true, byRoute: byRoute}
	holder.mu.Lock()
	needHook := !holder.hooked
	holder.snap = snap
	if needHook {
		holder.hooked = true
	}
	holder.mu.Unlock()
	if needHook {
		holder.armWhenRestaged(base)
	}
	entry := byRoute[rk]
	return entry.elig, entry.found, true
}

// wordSkelEligibleForRoute returns the eligible word-skeleton hashes for
// input's route, computed once across the full immutable recorded set (spent +
// unspent, own + worker/session) so shrinking unspent tails and own-only
// buckets never distort route cardinality.
func wordSkelEligibleForRoute(ctx context.Context, mockDb integrations.MockMemDb, input *req, fallbackRecs []*models.Mock) map[uint64]struct{} {
	if mockDb != nil && input != nil && input.url != nil {
		if elig, _, okSnap := getWordSkelRouteEligible(ctx, mockDb, input.method, input.url.Path); okSnap {
			return elig
		}
	}
	return buildWordSkelEligibleKeys(ctx, fallbackRecs)
}

func filterLiveWordSkeletonEligible(live *preparedWordSkeleton, eligible map[uint64]struct{}) (*preparedWordSkeleton, bool) {
	if live == nil || live.kind == wordSkelKindNone || len(live.fields) == 0 || len(eligible) == 0 {
		return nil, false
	}
	keptCount := 0
	for _, lf := range live.fields {
		if _, ok := eligible[lf.hash]; ok {
			keptCount++
		}
	}
	if keptCount == 0 {
		return nil, false
	}
	if keptCount == len(live.fields) {
		return live, true
	}
	out := &preparedWordSkeleton{
		kind:   live.kind,
		fields: make([]wordSkeletonField, 0, keptCount),
		byPath: make(map[string]string, keptCount),
	}
	for _, lf := range live.fields {
		if _, ok := eligible[lf.hash]; ok {
			out.fields = append(out.fields, lf)
			out.byPath[lf.path] = lf.skel
		}
	}
	return out, false
}

// hasBetterWordSkeletonCandidate reports whether any eligible fixed-template
// recording on input's route shares a word skeleton with live on a field that
// cand does not match. Returns false in O(1) for high-cardinality generated-text
// routes so fast paths accept cand in recorded order.
func (b *equalLeafBucket) hasBetterWordSkeletonCandidate(ctx context.Context, mockDb integrations.MockMemDb, input *req, live *preparedWordSkeleton, cand *models.Mock, cache map[*models.Mock]wordSkeletonScore) bool {
	if b == nil || len(b.recs) <= 1 || live == nil || live.kind == wordSkelKindNone || len(live.fields) == 0 || cand == nil || cand.Spec.HTTPReq == nil {
		return false
	}
	var eligible map[uint64]struct{}
	if mockDb != nil && input != nil && input.url != nil {
		if elig, _, okSnap := getWordSkelRouteEligible(ctx, mockDb, input.method, input.url.Path); okSnap {
			eligible = elig
		} else {
			b.wordSkelEligOnce.Do(func() {
				b.wordSkelElig = buildWordSkelEligibleKeys(context.Background(), b.recs)
			})
			eligible = b.wordSkelElig
		}
	} else {
		b.wordSkelEligOnce.Do(func() {
			b.wordSkelElig = buildWordSkelEligibleKeys(context.Background(), b.recs)
		})
		eligible = b.wordSkelElig
	}
	effSkel, reuseCache := filterLiveWordSkeletonEligible(live, eligible)
	if effSkel == nil {
		return false
	}
	rs := prepareWordSkeleton(recordedBody(cand.Spec.HTTPReq))
	sc := comparePreparedWordSkeleton(effSkel, &rs)
	if cache != nil && reuseCache {
		cache[cand] = sc
	}
	return sc.compared > 0 && sc.diffs > 0
}

// wordLoginTier maps a candidate's login classification into an ordered 3-tier
// rank (loginSameKnown=2 > loginUnknown=1 > loginOtherKnown=0).
func wordLoginTier(input *req, m *models.Mock, n strictNoise) int {
	cls, _, _ := classifyLoginForMock(input, m, n)
	switch cls {
	case loginSameKnown:
		return 2
	case loginOtherKnown:
		return 0
	default:
		return 1
	}
}

// narrowFitsByWordSkeleton narrows ONLY the leading (sameHost, loginTier) tier
// of already host/login-ranked fits by dropping a candidate i only when
// compared[i] > 0 && diffs[i] > 0 and another candidate j in that same leading
// tier has compared[j] > 0 && matches[j] > matches[i] && diffs[j] < diffs[i].
// Lower host/login tiers remain untouched behind the narrowed leading tier so
// host and login policy never lose to word skeleton, and short/uncomparable
// values (compared == 0 or equal match count) never overtake earlier fits.
func narrowFitsByWordSkeleton(ctx context.Context, mockDb integrations.MockMemDb, input *req, live destination, n strictNoise, fits []*models.Mock, liveSkel *preparedWordSkeleton, scoreCache map[*models.Mock]wordSkeletonScore) []*models.Mock {
	if input == nil || len(fits) <= 1 || len(input.body) == 0 || len(input.body) > maxWordSkeletonBodyBytes {
		return fits
	}
	if ctx != nil && ctx.Err() != nil {
		return fits
	}
	if fits[0] == nil || fits[0].Spec.HTTPReq == nil {
		return fits
	}
	topHost := sameDestination(live, recordedDestination(fits[0]))
	topLogin := wordLoginTier(input, fits[0], n)
	tierEnd := 1
	for tierEnd < len(fits) {
		m := fits[tierEnd]
		if m == nil || m.Spec.HTTPReq == nil {
			break
		}
		if sameDestination(live, recordedDestination(m)) != topHost || wordLoginTier(input, m, n) != topLogin {
			break
		}
		tierEnd++
	}
	if tierEnd <= 1 {
		return fits
	}
	var localSkel preparedWordSkeleton
	if liveSkel == nil {
		localSkel = prepareWordSkeleton(input.body)
		liveSkel = &localSkel
	}
	if liveSkel.kind == wordSkelKindNone || len(liveSkel.fields) == 0 {
		return fits
	}
	eligible := wordSkelEligibleForRoute(ctx, mockDb, input, fits[:tierEnd])
	effSkel, reuseCache := filterLiveWordSkeletonEligible(liveSkel, eligible)
	if effSkel == nil {
		return fits
	}
	effCache := scoreCache
	if !reuseCache {
		effCache = nil
	}
	scores := make([]wordSkeletonScore, tierEnd)
	anyDiff := false
	for i := 0; i < tierEnd; i++ {
		if i&15 == 0 && ctx != nil && ctx.Err() != nil {
			return fits
		}
		sc := wordScoreForMock(effSkel, fits[i], effCache)
		scores[i] = sc
		if sc.compared > 0 && sc.diffs > 0 {
			anyDiff = true
		}
	}
	if !anyDiff {
		return fits
	}
	out := make([]*models.Mock, 0, len(fits))
	droppedAny := false
	for i := 0; i < tierEnd; i++ {
		si := scores[i]
		dom := false
		if si.compared > 0 && si.diffs > 0 {
			for j := 0; j < tierEnd; j++ {
				sj := scores[j]
				if sj.compared > 0 && sj.matches > si.matches && sj.diffs < si.diffs {
					dom = true
					break
				}
			}
		}
		if dom {
			droppedAny = true
			continue
		}
		out = append(out, fits[i])
	}
	if !droppedAny || len(out) == 0 {
		return fits
	}
	out = append(out, fits[tierEnd:]...)
	return out
}

// narrowDynamicCandsByWordSkeleton drops a candidate whose real fixed-word
// skeleton differs from liveBody ONLY when another candidate in the pool has
// strictly more matched real-word fields AND strictly fewer real-word
// differences AND is at least as good on host, login tier (sameKnown > unknown
// > otherKnown), clock match, and binding hits. Ranking only: host, login,
// clock distance, and bindings never lose to word skeleton.
func narrowDynamicCandsByWordSkeleton(ctx context.Context, mockDb integrations.MockMemDb, input *req, live destination, n strictNoise, appCands, unclearCands []dynamicMatchCandidate, liveSkel *preparedWordSkeleton, scoreCache map[*models.Mock]wordSkeletonScore) ([]dynamicMatchCandidate, []dynamicMatchCandidate) {
	if input == nil || len(appCands)+len(unclearCands) <= 1 || len(input.body) == 0 || len(input.body) > maxWordSkeletonBodyBytes {
		return appCands, unclearCands
	}
	if ctx != nil && ctx.Err() != nil {
		return appCands, unclearCands
	}
	var localSkel preparedWordSkeleton
	if liveSkel == nil {
		localSkel = prepareWordSkeleton(input.body)
		liveSkel = &localSkel
	}
	if liveSkel.kind == wordSkelKindNone || len(liveSkel.fields) == 0 {
		return appCands, unclearCands
	}
	var fallback []*models.Mock
	if mockDb == nil || input.url == nil {
		fallback = make([]*models.Mock, 0, len(appCands)+len(unclearCands))
		for _, c := range appCands {
			fallback = append(fallback, c.mock)
		}
		for _, c := range unclearCands {
			fallback = append(fallback, c.mock)
		}
	}
	eligible := wordSkelEligibleForRoute(ctx, mockDb, input, fallback)
	effSkel, reuseCache := filterLiveWordSkeletonEligible(liveSkel, eligible)
	if effSkel == nil {
		return appCands, unclearCands
	}
	effCache := scoreCache
	if !reuseCache {
		effCache = nil
	}
	type candMeta struct {
		diffs     int
		compared  int
		matches   int
		sameHost  bool
		loginTier int
		clockOK   bool
		boundHits int
	}
	evalMeta := func(c dynamicMatchCandidate) candMeta {
		if c.mock == nil || c.mock.Spec.HTTPReq == nil {
			return candMeta{diffs: 1 << 20}
		}
		sc := wordScoreForMock(effSkel, c.mock, effCache)
		return candMeta{
			diffs:     sc.diffs,
			compared:  sc.compared,
			matches:   sc.matches,
			sameHost:  sameDestination(live, recordedDestination(c.mock)),
			loginTier: wordLoginTier(input, c.mock, n),
			clockOK:   !c.hasClockMismatch,
			boundHits: c.boundHits,
		}
	}
	total := len(appCands) + len(unclearCands)
	all := make([]candMeta, 0, total)
	anyDiff := false
	for i, c := range appCands {
		if i&15 == 0 && ctx != nil && ctx.Err() != nil {
			return appCands, unclearCands
		}
		cm := evalMeta(c)
		if cm.compared > 0 && cm.diffs > 0 {
			anyDiff = true
		}
		all = append(all, cm)
	}
	for i, c := range unclearCands {
		if i&15 == 0 && ctx != nil && ctx.Err() != nil {
			return appCands, unclearCands
		}
		cm := evalMeta(c)
		if cm.compared > 0 && cm.diffs > 0 {
			anyDiff = true
		}
		all = append(all, cm)
	}
	if !anyDiff {
		return appCands, unclearCands
	}
	dominated := func(cm candMeta) bool {
		if cm.compared == 0 || cm.diffs == 0 {
			return false
		}
		for _, om := range all {
			if om.compared == 0 || om.matches <= cm.matches || om.diffs >= cm.diffs {
				continue
			}
			if cm.sameHost && !om.sameHost {
				continue
			}
			if om.loginTier < cm.loginTier {
				continue
			}
			if cm.clockOK && !om.clockOK {
				continue
			}
			if om.boundHits < cm.boundHits {
				continue
			}
			return true
		}
		return false
	}
	outApp := make([]dynamicMatchCandidate, 0, len(appCands))
	for i, c := range appCands {
		if !dominated(all[i]) {
			outApp = append(outApp, c)
		}
	}
	outUnc := make([]dynamicMatchCandidate, 0, len(unclearCands))
	for i, c := range unclearCands {
		if !dominated(all[len(appCands)+i]) {
			outUnc = append(outUnc, c)
		}
	}
	if len(outApp)+len(outUnc) == 0 {
		return appCands, unclearCands
	}
	return outApp, outUnc
}

func (tr *servedInReplayTracker) recordWordClaim(ctx context.Context, mockDb integrations.MockMemDb, input *req, m *models.Mock) {
	if tr == nil || input == nil || m == nil || m.Name == "" || m.Spec.HTTPReq == nil || len(input.body) == 0 || len(input.body) > maxWordSkeletonBodyBytes {
		return
	}
	liveSkel := prepareWordSkeleton(input.body)
	if liveSkel.kind == wordSkelKindNone || len(liveSkel.fields) == 0 {
		return
	}
	var (
		hasRouteElig bool
		routeElig    map[uint64]struct{}
	)
	if mockDb != nil && input.url != nil {
		if elig, found, okSnap := getWordSkelRouteEligible(ctx, mockDb, input.method, input.url.Path); okSnap && found {
			if len(elig) == 0 {
				return
			}
			hasRouteElig = true
			routeElig = elig
		}
	}
	recSkel := prepareWordSkeleton(recordedBody(m.Spec.HTTPReq))
	if recSkel.kind != liveSkel.kind || len(recSkel.fields) == 0 {
		return
	}
	hasDiff := false
	if hasRouteElig {
		recHashByPath := make(map[string]uint64, len(recSkel.fields))
		for _, rf := range recSkel.fields {
			recHashByPath[rf.path] = rf.hash
		}
		for _, lf := range liveSkel.fields {
			rs, ok := recSkel.byPath[lf.path]
			if !ok || lf.skel == rs {
				continue
			}
			_, liveOK := routeElig[lf.hash]
			_, recOK := routeElig[recHashByPath[lf.path]]
			if liveOK || recOK {
				hasDiff = true
				break
			}
		}
	} else {
		sc := comparePreparedWordSkeleton(&liveSkel, &recSkel)
		hasDiff = sc.compared > 0 && sc.diffs > 0
	}
	if !hasDiff {
		return
	}
	tr.mu.Lock()
	if tr.takenByOtherWords == nil {
		tr.takenByOtherWords = make(map[string]*models.Mock, 8)
	}
	if _, exists := tr.takenByOtherWords[m.Name]; !exists {
		tr.takenByOtherWords[m.Name] = m
	}
	tr.mu.Unlock()
}

func (tr *servedInReplayTracker) snapshotWordStolenCandidates() []*models.Mock {
	if tr == nil {
		return nil
	}
	tr.mu.RLock()
	if len(tr.takenByOtherWords) == 0 {
		tr.mu.RUnlock()
		return nil
	}
	out := make([]*models.Mock, 0, len(tr.takenByOtherWords))
	for name, m := range tr.takenByOtherWords {
		if m == nil || tr.reclaimedOnce[name] {
			continue
		}
		out = append(out, m)
	}
	tr.mu.RUnlock()
	return out
}

func (tr *servedInReplayTracker) claimReclaimOnce(name string) bool {
	if tr == nil || name == "" {
		return false
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.reclaimedOnce[name] {
		return false
	}
	if tr.reclaimedOnce == nil {
		tr.reclaimedOnce = make(map[string]bool, 8)
	}
	tr.reclaimedOnce[name] = true
	return true
}

// strictReclaimWordStolenMock is a narrow safety net when a call misses after
// its matching recording was already taken by another call with different
// fixed words. A consumed recording may be served once more ONLY when all
// four conditions hold:
//   - (a) the prior call that took it had different fixed words;
//   - (b) this call's fixed words equal the recording's (and all non-noise,
//     head, and clock checks hold -- never for another fixed date);
//   - (c) the recording belongs to the open test (never another test or pool
//     mock), with matching login/WHO headers and destination;
//   - (d) at most once per recording, with one Info notice per set.
func (h *HTTP) strictReclaimWordStolenMock(
	ctx context.Context,
	input *req,
	live destination,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	n strictNoise,
) *models.Mock {
	if input == nil || len(input.body) == 0 || len(input.body) > maxWordSkeletonBodyBytes || mockDb == nil || own == nil || n.noiseStrict {
		return nil
	}
	if gen, hasGen := integrations.StagingGenerationOf(mockDb, models.HTTP); hasGen && gen == integrations.RestagedGeneration {
		return nil
	}
	st := servedInReplayFor(mockDb)
	if st == nil {
		return nil
	}
	cands := st.snapshotWordStolenCandidates()
	if len(cands) == 0 {
		return nil
	}
	liveSkel := prepareWordSkeleton(input.body)
	if liveSkel.kind == wordSkelKindNone || len(liveSkel.fields) == 0 {
		return nil
	}
	unmaskedN := unmaskedStrictNoise(n)
	var matching []*models.Mock
	baseOpts, _, _ := httpDynamicValOptions(mockDb)
	for _, m := range cands {
		if m == nil || m.Spec.HTTPReq == nil || !hasHTTPResponseOrSpilled(m) || hasVariables(m) || models.IsMessageDelivery(m) {
			continue
		}
		if !own(m) {
			continue
		}
		if !sameDestination(live, recordedDestination(m)) {
			continue
		}
		if !wordReclaimWHOHeadersEqual(input, m, unmaskedN) {
			continue
		}
		if cls, _, _ := classifyLoginForMock(input, m, unmaskedN); cls == loginOtherKnown {
			continue
		}
		if len(strictHeadDiff(ctx, input, live, m, n)) > 0 {
			continue
		}
		k := newStrictKnown(m, n, nil)
		k.envCtx = ctx
		if len(k.clockDiffs(ctx, input, m)) > 0 {
			continue
		}
		unmaskedDiffs := strictDiff(ctx, input, live, m, unmaskedN)
		if len(unmaskedDiffs) > 0 {
			opts := baseOpts
			opts.RecordedAt = recordedTimestampOf(m)
			opts.ClockZonePin = baseOpts.ClockZonePin.Clone()
			livePath := ""
			liveRawQuery := ""
			var liveQuery url.Values
			if input.url != nil {
				livePath = input.url.Path
				liveRawQuery = input.url.RawQuery
				liveQuery = input.url.Query()
			}
			// Any clock mismatch (including fixed-date mismatches like fixm@1d
			// or fixm@31d) refuses reclaim even when fields carry noise marks.
			if cand, ok := evalCandidateDynamicDiffsWithMarks(ctx, input, livePath, liveRawQuery, liveQuery, m, unmaskedN, unmaskedDiffs, opts, dynamicBindingSnapshot{}, markedFieldChecker{}); ok && cand.hasClockMismatch {
				continue
			}
			// Build set of unmarked body diffs so we enforce stricter rules on
			// unmarked diffs while STILL rejecting sensitive/secret/fixed-date
			// diffs on noise-marked body fields.
			unmarkedSet := make(map[string]struct{})
			for _, bf := range k.bodyDiffs(m.Spec.HTTPReq, input) {
				unmarkedSet[bf.diff.Path] = struct{}{}
			}
			if !reclaimBodyDiffsAllowed(ctx, input, livePath, liveRawQuery, liveQuery, m, unmaskedN, unmaskedDiffs, unmarkedSet, opts) {
				continue
			}
		}
		sc := wordScoreForMock(&liveSkel, m, nil)
		if sc.compared == 0 || sc.diffs > 0 {
			continue
		}
		matching = append(matching, m)
	}
	if len(matching) == 0 {
		return nil
	}
	sort.SliceStable(matching, func(i, j int) bool {
		return recordedBefore(matching[i], matching[j])
	})
	for _, best := range matching {
		if !httpFinalMayServe(ctx, mockDb, input, best, matching) {
			continue
		}
		if !st.claimReclaimOnce(best.Name) {
			continue
		}
		if h.Logger != nil {
			pairs := h.headerPreferencePairsFor(mockDb)
			route := noticeRouteKey(input, best)
			if pairs != nil && pairs.EmitNoticeOnce("word_reclaim:"+route) {
				h.Logger.Info("http: served own recording once after an earlier call with different words claimed it",
					zap.String("route", route),
					zap.String("mock", best.Name))
			}
		}
		hydrated, respErr := withResponse(best)
		if respErr != nil || hydrated == nil {
			continue
		}
		return hydrated
	}
	return nil
}

func looksLikeReclaimJWT(s string) bool {
	return len(s) >= 20 && strings.HasPrefix(s, "eyJ") && strings.Count(s, ".") == 2
}

func reclaimBodyDiffsAllowed(
	ctx context.Context,
	input *req,
	livePath, liveRawQuery string,
	liveQuery url.Values,
	m *models.Mock,
	unmaskedN strictNoise,
	unmaskedDiffs []strictField,
	unmarkedSet map[string]struct{},
	opts dynamicval.Options,
) bool {
	for _, f := range unmaskedDiffs {
		if f.clock || f.pattern != nil || f.why != "" {
			return false
		}
		// Non-body diffs (already validated against n in strictHeadDiff above):
		// allow only non-WHO headers; never reclaim across path/query/method diffs.
		if !strings.HasPrefix(f.diff.Path, "body.") {
			if strings.HasPrefix(f.diff.Path, "header.") {
				hk := strings.ToLower(strings.TrimPrefix(f.diff.Path, "header."))
				if isWordReclaimWHOHeader(hk) || mismatch.IsSensitiveKey(hk) {
					return false
				}
				continue
			}
			return false
		}
		if f.diff.Kind != models.DiffKindValueChanged {
			return false
		}
		bare := strings.TrimPrefix(f.diff.Path, "body.")
		recVal := strings.Trim(strings.TrimSpace(f.diff.Expected), "\"")
		liveVal := strings.Trim(strings.TrimSpace(f.diff.Actual), "\"")
		if isOutsideWriteProtectedBodyKey(bare) || isOutsideWriteEnvOrServiceBodyKey(bare) || mismatch.IsSensitiveKey(bare) {
			return false
		}
		if mismatch.LooksLikeSecretValue(recVal) || mismatch.LooksLikeSecretValue(liveVal) ||
			looksLikeReclaimJWT(recVal) || looksLikeReclaimJWT(liveVal) {
			return false
		}
		// Fixed-date / timestamp mismatch must ALWAYS be rejected (even when
		// the field is noise-marked or paired with other differing fields).
		if isDateOrTimestampLikePair(recVal, liveVal) {
			cand, ok := evalCandidateDynamicDiffsWithMarks(ctx, input, livePath, liveRawQuery, liveQuery, m, unmaskedN, []strictField{f}, opts, dynamicBindingSnapshot{}, markedFieldChecker{})
			if !ok || cand.hasClockMismatch {
				return false
			}
			continue
		}
		// Check for embedded differing fixed timestamps or dates inside text fields.
		checkEmbeddedTokens := func(re *regexp.Regexp) bool {
			recToks := re.FindAllString(recVal, -1)
			liveToks := re.FindAllString(liveVal, -1)
			if len(recToks) == 0 && len(liveToks) == 0 {
				return true
			}
			if len(recToks) != len(liveToks) {
				return false
			}
			for i := range recToks {
				if recToks[i] != liveToks[i] {
					v, _, _ := dynamicval.MatchFieldValueVerdict(bare, recToks[i], liveToks[i], opts)
					if v != dynamicval.VerdictAppMinted {
						return false
					}
				}
			}
			return true
		}
		if !checkEmbeddedTokens(wordMaskTimestampRE) || !checkEmbeddedTokens(wordMaskDateRE) {
			return false
		}
		_, isUnmarked := unmarkedSet[f.diff.Path]
		lm := maskTextNumbersCodesTimes(liveVal)
		rm := maskTextNumbersCodesTimes(recVal)
		if hasRealWordSkeleton(lm) && hasRealWordSkeleton(rm) && lm == rm {
			if isUnmarked {
				v, _, _ := dynamicval.MatchFieldValueVerdict(bare, recVal, liveVal, opts)
				if v == dynamicval.VerdictDifferent {
					return false
				}
			}
			continue
		}
		if !isUnmarked {
			// Noise-marked non-word scalar (already cleared of secrets, JWTs,
			// protected/sensitive keys, and fixed-date mismatches above).
			continue
		}
		// Unmarked non-word leaf: must be recognized by dynamicval with the
		// real field name and without clearing opts.IndexIncomplete.
		v, _, _ := dynamicval.MatchFieldValueVerdict(bare, recVal, liveVal, opts)
		if v != dynamicval.VerdictAppMinted {
			return false
		}
	}
	return true
}

func isWordReclaimWHOHeader(lowerKey string) bool {
	return isOutsideWriteTenantOrUserHeader(lowerKey) || isOutsideWriteCredentialHeader(lowerKey)
}

func wordReclaimWHOHeadersEqual(input *req, m *models.Mock, n strictNoise) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	recHdr := make(map[string]string, len(m.Spec.HTTPReq.Header))
	for k, v := range m.Spec.HTTPReq.Header {
		lk := strings.ToLower(k)
		if !isWordReclaimWHOHeader(lk) {
			continue
		}
		if n.header[lk] && !isOutsideWriteCredentialHeader(lk) {
			continue
		}
		recHdr[lk] = strings.TrimSpace(v)
	}
	liveHdr := make(map[string]string, len(input.header))
	for k, vs := range input.header {
		lk := strings.ToLower(k)
		if !isWordReclaimWHOHeader(lk) {
			continue
		}
		if n.header[lk] && !isOutsideWriteCredentialHeader(lk) {
			continue
		}
		liveHdr[lk] = strings.TrimSpace(strings.Join(vs, ","))
	}
	if len(recHdr) != len(liveHdr) {
		return false
	}
	for k, rv := range recHdr {
		if lv, ok := liveHdr[k]; !ok || lv != rv {
			return false
		}
	}
	return true
}
