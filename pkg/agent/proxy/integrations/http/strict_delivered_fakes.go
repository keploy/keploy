package http

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

type httpDeliveredFakesKey struct{}

func withHTTPDeliveredFakes(ctx context.Context, df *mocknoise.DeliveredFakes) context.Context {
	if df == nil || !df.HasAny() {
		return ctx
	}
	return context.WithValue(ctx, httpDeliveredFakesKey{}, df)
}

func withoutHTTPDeliveredFakes(ctx context.Context) context.Context {
	if ctx == nil || httpDeliveredFakesFrom(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, httpDeliveredFakesKey{}, (*mocknoise.DeliveredFakes)(nil))
}

func httpDeliveredFakesFrom(ctx context.Context) *mocknoise.DeliveredFakes {
	if ctx == nil {
		return nil
	}
	df, _ := ctx.Value(httpDeliveredFakesKey{}).(*mocknoise.DeliveredFakes)
	if df == nil || !df.HasAny() {
		return nil
	}
	return df
}

// httpInputContainsDeliveredFake reports whether input's path, query, body, or
// headers contain at least one fake value delivered to this open test so
// MockReplay dynamic evaluation stays O(1)-closed on calls without fakes.
func httpInputContainsDeliveredFake(input *req, df *mocknoise.DeliveredFakes) bool {
	if input == nil || df == nil || !df.HasAny() {
		return false
	}
	if input.url != nil {
		if df.ContainsLiveFake(input.url.Path) || df.ContainsLiveFake(input.url.RawQuery) {
			return true
		}
		for _, vs := range input.url.Query() {
			for _, v := range vs {
				if df.ContainsLiveFake(v) {
					return true
				}
			}
		}
	}
	if len(input.body) > 0 && df.ContainsLiveFake(string(input.body)) {
		return true
	}
	for _, vs := range input.header {
		for _, v := range vs {
			if df.ContainsLiveFake(v) {
				return true
			}
		}
	}
	return false
}

// httpMaskedClearValIndex caches compact 16-byte hashes of recorded HTTP
// (method, pathSegCount, rootSeg, queryKeys, jsonKeys, field, value) entries
// once per staged set via singleflight so 200 concurrent callers never walk
// disk recordings or re-unmarshal JSON per call.
type httpMaskedClearValSlot struct{}

var maxHTTPMaskedClearValEntries = 250000

const maxHTTPMaskedJSONArrayItems = 512

type httpMaskedClearValState struct {
	mu        sync.Mutex
	built     bool
	builtKey  uint64
	failedKey uint64
	building  chan struct{}
	hashes    map[[16]byte]struct{}
	hooked    bool
}

func (st *httpMaskedClearValState) armWhenRestaged(mockDb integrations.MockMemDb) {
	st.mu.Lock()
	if st.hooked {
		st.mu.Unlock()
		return
	}
	st.hooked = true
	st.mu.Unlock()
	integrations.WhenRestaged(mockDb, httpMaskedClearValSlot{}, func() {
		st.mu.Lock()
		st.built = false
		st.builtKey = 0
		st.failedKey = 0
		st.hashes = nil
		st.hooked = false
		st.mu.Unlock()
	})
}

func httpMaskedClearValHash(shapeKey, field, val string) [16]byte {
	h := sha256.New()
	_, _ = h.Write([]byte(shapeKey))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(field))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(val))
	var full [32]byte
	h.Sum(full[:0])
	var out [16]byte
	copy(out[:], full[:16])
	return out
}

func getOrBuildHTTPMaskedClearValLookup(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	pool []*models.Mock,
	live destination,
	liveShape httpCallShapeSig,
	fakes *mocknoise.DeliveredFakes,
) func(field, val string) bool {
	shapeKey := liveShape.indexKey()
	curKey, curOK := httpKnownSetKey(mockDb)
	var st *httpMaskedClearValState
	if curOK && curKey != 0 && integrations.KeptGeneration(curKey) {
		if v, kept := integrations.Keep(mockDb, httpMaskedClearValSlot{}, func() any {
			return &httpMaskedClearValState{}
		}); kept {
			st, _ = v.(*httpMaskedClearValState)
		}
	}

	var setHashes map[[16]byte]struct{}
	failClosed := ctx != nil && ctx.Err() != nil
	if !failClosed && st != nil {
		for {
			curKey, curOK = httpKnownSetKey(mockDb)
			if !curOK || curKey == 0 || !integrations.KeptGeneration(curKey) {
				break
			}
			st.mu.Lock()
			if st.built && st.builtKey == curKey {
				setHashes = st.hashes
				st.mu.Unlock()
				break
			}
			if st.failedKey == curKey {
				failClosed = true
				st.mu.Unlock()
				break
			}
			if waitCh := st.building; waitCh != nil {
				st.mu.Unlock()
				if ctx != nil {
					select {
					case <-waitCh:
					case <-ctx.Done():
						failClosed = true
						break
					}
				} else {
					<-waitCh
				}
				if ctx != nil && ctx.Err() != nil {
					failClosed = true
					break
				}
				continue
			}
			ch := make(chan struct{})
			st.building = ch
			st.mu.Unlock()

			builtHashes, okBuilt := func() (map[[16]byte]struct{}, bool) {
				armRestage := false
				defer func() {
					st.mu.Lock()
					if st.building == ch {
						st.building = nil
					}
					st.mu.Unlock()
					close(ch)
					if armRestage {
						st.armWhenRestaged(mockDb)
					}
				}()
				hashes := make(map[[16]byte]struct{}, 128)
				cleanBuild := true
				addMock := func(m *models.Mock) {
					if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil || isOpenAtStop(m) || isExpectContinueRefused(m) {
						return
					}
					msig := httpShapeSignatureOfMock(m)
					mKey := msig.indexKey()
					vals, _ := extractHTTPClearValuesFromMockChecked(m)
					for _, e := range vals {
						if e.Field == "" || e.Value == "" {
							continue
						}
						if len(hashes) >= maxHTTPMaskedClearValEntries {
							cleanBuild = false
							return
						}
						hashes[httpMaskedClearValHash(mKey, e.Field, e.Value)] = struct{}{}
					}
				}
				visit := func(_ string, load func() (*models.Mock, error)) bool {
					if ctx != nil && ctx.Err() != nil {
						cleanBuild = false
						return false
					}
					m, err := load()
					if err != nil {
						cleanBuild = false
						return true
					}
					addMock(m)
					return cleanBuild
				}
				whole, err := integrations.RangeAllRecordedSetRequestsOnly(mockDb, visit)
				if err != nil {
					cleanBuild = false
				} else if !whole {
					w2, err2 := integrations.RangeRecordedSet(mockDb, models.HTTP, visit)
					if err2 != nil {
						cleanBuild = false
					} else if w2 {
						whole = true
					} else if mockDb != nil {
						// In-memory store without a disk RecordedSet: index all
						// staged per-test + session mocks once per set key so
						// another test's recorded clear-text IDs stay guarded.
						if filt, fErr := mockDb.GetPerTestMocksInWindow(); fErr == nil {
							for _, m := range filt {
								addMock(m)
								if !cleanBuild {
									break
								}
							}
						}
						if cleanBuild {
							if stMocks, sErr := mockDb.GetStartupMocks(); sErr == nil {
								for _, m := range stMocks {
									addMock(m)
									if !cleanBuild {
										break
									}
								}
							}
						}
						if cleanBuild {
							if sesMocks, sErr := mockDb.GetSessionScopedMocks(); sErr == nil {
								for _, m := range sesMocks {
									addMock(m)
									if !cleanBuild {
										break
									}
								}
							}
						}
						if cleanBuild {
							if ol, ok := mockDb.(integrations.OwnedLister); ok && ol != nil {
								if _, owned, has := ol.OwnedRecordings(); has {
									for _, m := range owned {
										addMock(m)
										if !cleanBuild {
											break
										}
									}
								}
							}
						}
						if cleanBuild {
							if consumed, ok := integrations.ConsumedInCallView(mockDb); ok {
								for _, m := range consumed {
									addMock(m)
									if !cleanBuild {
										break
									}
								}
							}
						}
						if cleanBuild {
							if rp, ok := mockDb.(integrations.RunPlacer); ok && rp != nil {
								for _, m := range rp.OpenTestRecordings() {
									addMock(m)
									if !cleanBuild {
										break
									}
								}
							}
						}
						whole = cleanBuild
					}
				}
				// Also include in-memory pool entries in case tests stage mocks
				// without wiring RecordedSet.
				if cleanBuild {
					for _, m := range pool {
						addMock(m)
						if !cleanBuild {
							break
						}
					}
				}
				ctxCanceled := ctx != nil && ctx.Err() != nil
				afterKey, afterOK := httpKnownSetKey(mockDb)
				sameGen := afterOK && afterKey == curKey && integrations.KeptGeneration(curKey)
				st.mu.Lock()
				if cleanBuild && whole && err == nil && !ctxCanceled && sameGen {
					st.hashes = hashes
					st.builtKey = curKey
					st.failedKey = 0
					st.built = true
					armRestage = true
				} else if !ctxCanceled && sameGen {
					st.failedKey = curKey
					armRestage = true
				}
				st.mu.Unlock()
				if cleanBuild && whole && err == nil && !ctxCanceled {
					return hashes, true
				}
				return nil, false
			}()
			if okBuilt {
				setHashes = builtHashes
			} else {
				failClosed = true
			}
			break
		}
	}

	if failClosed {
		return func(field, val string) bool {
			return field != "" && val != ""
		}
	}

	// Build a lightweight local map ONLY for the pool (and unfiltered store)
	// mocks matching this shape when the shared set index is unavailable (for
	// example minimal unit tests without RecordedSetGen).
	var poolSet map[integrations.ClearIDEntry]struct{}
	if setHashes == nil {
		poolSet = make(map[integrations.ClearIDEntry]struct{}, len(pool)*2)
		addPoolMock := func(m *models.Mock) {
			if m == nil || m.Spec.HTTPReq == nil || isOpenAtStop(m) || isExpectContinueRefused(m) {
				return
			}
			if !httpMockMatchesShape(mockDb, m, live, liveShape, fakes) {
				return
			}
			vals, _ := extractHTTPClearValuesFromMockChecked(m)
			for _, e := range vals {
				if e.Field != "" && e.Value != "" {
					poolSet[e] = struct{}{}
				}
			}
		}
		for _, m := range pool {
			addPoolMock(m)
		}
		if ol, ok := mockDb.(integrations.OwnedLister); ok && ol != nil {
			if _, owned, has := ol.OwnedRecordings(); has {
				for _, m := range owned {
					addPoolMock(m)
				}
			}
		}
		if consumed, ok := integrations.ConsumedInCallView(mockDb); ok {
			for _, m := range consumed {
				addPoolMock(m)
			}
		}
		if rp, ok := mockDb.(integrations.RunPlacer); ok && rp != nil {
			for _, m := range rp.OpenTestRecordings() {
				addPoolMock(m)
			}
		}
		if mockDb != nil {
			if stMocks, sErr := mockDb.GetStartupMocks(); sErr == nil {
				for _, m := range stMocks {
					addPoolMock(m)
				}
			}
			if sesMocks, sErr := mockDb.GetSessionScopedMocks(); sErr == nil {
				for _, m := range sesMocks {
					addPoolMock(m)
				}
			}
		}
	}

	return func(field, val string) bool {
		if field == "" || val == "" {
			return false
		}
		if failClosed {
			return true
		}
		if setHashes != nil {
			_, hit := setHashes[httpMaskedClearValHash(shapeKey, field, val)]
			return hit
		}
		_, hit := poolSet[integrations.ClearIDEntry{Field: field, Value: val}]
		return hit
	}
}

// strictMaskedOwnFallbackServe implements the bounded Tier (c) fallback after
// exact matching and delivered-fake diff matching miss:
//   - Only runs inside an open test after this test has already been served a
//     masked dependency answer (integrations.DeliveredPIIMaskedFakes != nil).
//   - Considers ONLY the open test's own not-yet-used recordings of the same
//     HTTP call shape (method, destination, path structure, meaning/tenant
//     headers, query key set, and JSON body key set), in recorded order,
//     claiming each at most once.
//   - Enforces the clear-text ID guard via a singleflight-shared per-store hash
//     index (O(1) per field, zero per-caller disk walks): if the live call
//     carries a clear-text value recorded at that field in this shape
//     (including inside JSON arrays or on another test's recording), only an
//     own unused recording carrying that exact value may match; else refuse.
func (h *HTTP) strictMaskedOwnFallbackServe(
	ctx context.Context,
	input *req,
	live destination,
	pool []*models.Mock,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	_ strictNoise,
) (served *models.Mock, retry bool, err error) {
	fakes := integrations.DeliveredPIIMaskedFakes(mockDb)
	if fakes == nil || !fakes.HasAny() || input == nil || isDryMatch(ctx) {
		return nil, false, nil
	}
	if integrations.IsOutsideTest(mockDb) {
		return nil, false, nil
	}

	liveShape := httpShapeSignatureOfInput(input, live)
	mockSpent := mockSpentOf(mockDb)
	spent := spentReaderOf(mockDb)

	var ownUnused []*models.Mock
	for _, m := range pool {
		if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) || isOpenAtStop(m) || isExpectContinueRefused(m) {
			continue
		}
		if own != nil && !own(m) {
			continue
		}
		if integrations.MappedToOtherTest(mockDb, m.Name) {
			continue
		}
		if mockSpent(m.Name) || spent(m) {
			continue
		}
		if !httpMockMatchesShape(mockDb, m, live, liveShape, fakes) {
			continue
		}
		if _, okVals := extractHTTPClearValuesFromMockChecked(m); !okVals {
			continue
		}
		ownUnused = append(ownUnused, m)
	}
	if len(ownUnused) == 0 {
		return nil, false, nil
	}

	liveIDs, liveIDsOK := extractHTTPClearValuesFromInputChecked(input)
	if !liveIDsOK {
		return nil, false, nil
	}
	lookupRecorded := getOrBuildHTTPMaskedClearValLookup(ctx, mockDb, pool, live, liveShape, fakes)
	picked, ok := integrations.SelectOwnMaskedShapeFallbackWithLookup(
		mockDb,
		liveIDs,
		ownUnused,
		lookupRecorded,
		extractHTTPClearValuesFromMock,
	)
	if !ok || picked == nil {
		return nil, false, nil
	}
	sv, claimed, cErr := h.claim(ctx, picked, mockDb, nil, nil)
	if cErr != nil {
		return nil, false, cErr
	}
	if !claimed {
		return nil, true, nil
	}
	integrations.RecordUncertainAnswer(mockDb, models.UncertainAnswerNotice{
		Protocol: "http",
		Kind:     integrations.UncertainKindChangedValue,
		MockName: sv.Name,
		Field:    liveShape.indexKey(),
		Reason:   integrations.UncertainReasonChangingValue,
	})
	if isReadOnlyHTTPInput(input) {
		if bindingStore, testStamp, _ := dynamicValBindingsFor(mockDb); bindingStore != nil && testStamp != 0 {
			bindingStore.recordLiveServedRead(testStamp, input, live, picked, sv, nil, false, integrations.AppClockNow(mockDb, time.Now().UTC()))
		}
	}
	return sv, false, nil
}

type httpCallShapeSig struct {
	destKey        string
	method         string
	pathSegs       []string
	queryKeys      []string
	query          url.Values
	hasBody        bool
	jsonKeys       []string
	isJSON         bool
	isJSONArray    bool
	meaningHeaders map[string]string
	tenantHeaders  map[string]string
}

func canonicalHTTPDestKey(d destination) string {
	host := strings.ToLower(strings.TrimSpace(d.host))
	if d.container && d.key != "" {
		return "c:" + d.key + ":" + host
	}
	return "h:" + host
}

func writeSortedHeaderMapKey(b *strings.Builder, m map[string]string) {
	if len(m) == 0 {
		return
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(m[k])
	}
}

func (s httpCallShapeSig) indexKey() string {
	var b strings.Builder
	b.WriteString(s.destKey)
	b.WriteByte('|')
	b.WriteString(s.method)
	b.WriteByte('|')
	fmt.Fprintf(&b, "%d|", len(s.pathSegs))
	for i, seg := range s.pathSegs {
		if i > 0 {
			b.WriteByte('/')
		}
		if httpPathSegmentIsDynamic(seg) || isClockDateOrTimeToken(seg) || normalizeDatedPathSegment(seg) != "" {
			b.WriteByte('*')
		} else {
			b.WriteString(seg)
		}
	}
	b.WriteByte('|')
	b.WriteString(strings.Join(s.queryKeys, ","))
	b.WriteByte('|')
	writeSortedHeaderMapKey(&b, s.meaningHeaders)
	b.WriteByte('|')
	writeSortedHeaderMapKey(&b, s.tenantHeaders)
	b.WriteByte('|')
	if s.isJSON {
		b.WriteString("<json>")
	} else if s.isJSONArray {
		b.WriteString("<json-array>")
	} else if s.hasBody {
		b.WriteString("<raw>")
	}
	return b.String()
}

func splitTrimmedPathSegs(p string) []string {
	trimmed := strings.Trim(p, "/")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "/")
}

func extractShapeHeadersFromHTTPHeader(hdr map[string][]string) (meaning, tenant map[string]string) {
	for k, vs := range hdr {
		val := ""
		if len(vs) > 0 {
			val = strings.TrimSpace(vs[0])
		}
		if val == "" {
			continue
		}
		lk := strings.ToLower(strings.TrimSpace(k))
		if models.IsRequestMeaningHeader(lk) {
			if meaning == nil {
				meaning = make(map[string]string, 2)
			}
			if lk == "content-type" {
				meaning[lk] = models.ContentTypeMediaType(val)
			} else {
				meaning[lk] = val
			}
		}
		if models.IsTenantWallHeader(lk) {
			if tenant == nil {
				tenant = make(map[string]string, 2)
			}
			tenant[lk] = val
		}
	}
	return meaning, tenant
}

func extractShapeHeadersFromMap(hdr map[string]string) (meaning, tenant map[string]string) {
	for k, v := range hdr {
		val := strings.TrimSpace(v)
		if val == "" {
			continue
		}
		lk := strings.ToLower(strings.TrimSpace(k))
		if models.IsRequestMeaningHeader(lk) {
			if meaning == nil {
				meaning = make(map[string]string, 2)
			}
			if lk == "content-type" {
				meaning[lk] = models.ContentTypeMediaType(val)
			} else {
				meaning[lk] = val
			}
		}
		if models.IsTenantWallHeader(lk) {
			if tenant == nil {
				tenant = make(map[string]string, 2)
			}
			tenant[lk] = val
		}
	}
	return meaning, tenant
}

func shapeHeaderMapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		if vb, ok := b[k]; !ok || va != vb {
			return false
		}
	}
	return true
}

func httpShapeSignatureOfInput(input *req, live destination) httpCallShapeSig {
	sig := httpCallShapeSig{
		destKey: canonicalHTTPDestKey(live),
		method:  input.method,
		hasBody: len(strings.TrimSpace(string(input.body))) > 0,
	}
	if input.url != nil {
		sig.pathSegs = splitTrimmedPathSegs(input.url.Path)
		q := input.url.Query()
		if len(q) > 0 {
			sig.query = q
			sig.queryKeys = make([]string, 0, len(q))
			for k := range q {
				sig.queryKeys = append(sig.queryKeys, k)
			}
			sort.Strings(sig.queryKeys)
		}
	}
	trimmedBody := strings.TrimSpace(string(input.body))
	sig.hasBody = len(trimmedBody) > 0
	if sig.hasBody {
		if keys, ok := topLevelJSONKeys([]byte(trimmedBody)); ok {
			sig.isJSON = true
			sig.jsonKeys = keys
		} else if strings.HasPrefix(trimmedBody, "[") {
			sig.isJSONArray = true
		}
	}
	sig.meaningHeaders, sig.tenantHeaders = extractShapeHeadersFromHTTPHeader(input.header)
	return sig
}

func httpShapeSignatureOfMock(m *models.Mock) httpCallShapeSig {
	sig := httpCallShapeSig{
		destKey: canonicalHTTPDestKey(recordedDestination(m)),
		method:  string(m.Spec.HTTPReq.Method),
	}
	rp, rq := recordedStrictURL(m)
	sig.pathSegs = splitTrimmedPathSegs(rp)
	if len(rq) > 0 {
		sig.query = rq
		sig.queryKeys = make([]string, 0, len(rq))
		for k := range rq {
			sig.queryKeys = append(sig.queryKeys, k)
		}
		sort.Strings(sig.queryKeys)
	}
	recBody := strings.TrimSpace(m.Spec.HTTPReq.Body)
	sig.hasBody = len(recBody) > 0
	if sig.hasBody {
		if keys, ok := topLevelJSONKeys([]byte(recBody)); ok {
			sig.isJSON = true
			sig.jsonKeys = keys
		} else if strings.HasPrefix(recBody, "[") {
			sig.isJSONArray = true
		}
	}
	sig.meaningHeaders, sig.tenantHeaders = extractShapeHeadersFromMap(m.Spec.HTTPReq.Header)
	return sig
}

func httpMockMatchesShape(mockDb integrations.MockMemDb, m *models.Mock, live destination, sig httpCallShapeSig, fakes *mocknoise.DeliveredFakes) bool {
	if m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	if string(m.Spec.HTTPReq.Method) != sig.method {
		return false
	}
	if !sameDestination(live, recordedDestination(m)) {
		return false
	}
	rp, rq := recordedStrictURL(m)
	recSegs := splitTrimmedPathSegs(rp)
	if len(recSegs) != len(sig.pathSegs) {
		return false
	}
	// Require exact static path structure: zero static route words may differ
	// at any segment position (including the first segment). A path segment
	// may differ only when it is a dated folder run, holds a delivered,
	// recorded, or derived fake, is a single-segment date token, or is an
	// app-minted dynamic value (UUID/ULID/ObjectID/KSUID/etc.).
	var dvOpts dynamicval.Options
	dvOptsInit := false
	for i := 0; i < len(recSegs); i++ {
		if runLen, _, _, _, ok := matchDatedFolderRun(recSegs, sig.pathSegs, i); ok {
			i += runLen - 1
			continue
		}
		if recSegs[i] == sig.pathSegs[i] {
			continue
		}
		isFakeSeg := (fakes != nil && (fakes.ContainsLiveFake(sig.pathSegs[i]) || fakes.IsDerivedFromLiveFake(sig.pathSegs[i]) || fakes.MatchDiff(recSegs[i], sig.pathSegs[i], m))) ||
			mocknoise.MockMatchesRecordedFake(m, recSegs[i]) ||
			(mockMayHaveMaskedURL(m) && httpMaskedURLSlotProven(m, fakes, true, nil, URLRedactionSite{Kind: URLRedactionPathSegment}, i, "", recSegs[i], sig.pathSegs[i]))
		if isFakeSeg {
			continue
		}
		isDateSeg := (isClockDateOrTimeToken(recSegs[i]) || normalizeDatedPathSegment(recSegs[i]) != "") &&
			(isClockDateOrTimeToken(sig.pathSegs[i]) || normalizeDatedPathSegment(sig.pathSegs[i]) != "")
		if isDateSeg {
			continue
		}
		// Pure numeric entity ID path segments after the leading resource segment
		// (e.g. /users/1001/profile vs /users/2002/profile) are never static route
		// words; SelectOwnMaskedShapeFallbackWithLookup still guards against
		// reusing any recorded clear-text ID belonging to another customer.
		if i > 0 && isAllASCIIDigits(recSegs[i]) && isAllASCIIDigits(sig.pathSegs[i]) {
			continue
		}
		if !dvOptsInit {
			dvOpts = integrations.DynamicValOptions(mockDb, recordedTimestampOf(m))
			if dvOpts.Now.IsZero() {
				dvOpts.Now = integrations.AppClockNow(mockDb, time.Now())
			}
			dvOptsInit = true
		}
		v, _, _ := dynamicval.MatchValueVerdict(recSegs[i], sig.pathSegs[i], dvOpts)
		if v == dynamicval.VerdictAppMinted {
			continue
		}
		// Shape-similarity check only: when the origin index is unavailable,
		// allow structured ID segments to pass shape grouping because
		// SelectOwnMaskedShapeFallbackWithLookup independently enforces the
		// full recorded-set clear-text ID check (failing closed on overflow).
		if v == dynamicval.VerdictUnclear && dvOpts.IndexIncomplete &&
			(dynamicval.IsUUID(recSegs[i]) || dynamicval.IsUUIDNoDash(recSegs[i]) || dynamicval.IsULID(recSegs[i]) || dynamicval.IsObjectID(recSegs[i]) || dynamicval.IsKSUID(recSegs[i])) &&
			(dynamicval.IsUUID(sig.pathSegs[i]) || dynamicval.IsUUIDNoDash(sig.pathSegs[i]) || dynamicval.IsULID(sig.pathSegs[i]) || dynamicval.IsObjectID(sig.pathSegs[i]) || dynamicval.IsKSUID(sig.pathSegs[i])) {
			continue
		}
		return false
	}
	if len(rq) != len(sig.queryKeys) {
		return false
	}
	if len(rq) > 0 {
		mKeys := make([]string, 0, len(rq))
		for k := range rq {
			mKeys = append(mKeys, k)
		}
		sort.Strings(mKeys)
		if !slices.Equal(mKeys, sig.queryKeys) {
			return false
		}
		// Enforce the same per-slot rule on query parameter values as on path
		// segments: a differing query value is allowed only when it holds a
		// delivered/recorded/derived fake, a proven-masked query slot, a date
		// token, or an app-minted dynamic value (never a clear-text stranger
		// customer ID).
		if len(sig.query) > 0 {
			for _, k := range mKeys {
				rv := rq[k]
				lv := sig.query[k]
				if sameMembers(rv, lv) {
					continue
				}
				if len(rv) != 1 || len(lv) != 1 {
					return false
				}
				recVal, liveVal := rv[0], lv[0]
				isFakeVal := (fakes != nil && (fakes.ContainsLiveFake(liveVal) || fakes.IsDerivedFromLiveFake(liveVal) || fakes.MatchDiff(recVal, liveVal, m))) ||
					mocknoise.MockMatchesRecordedFake(m, recVal) ||
					(mockMayHaveMaskedURL(m) && httpMaskedURLSlotProven(m, fakes, true, nil, URLRedactionSite{Kind: URLRedactionQueryParam, Name: k}, -1, k, recVal, liveVal))
				if isFakeVal {
					continue
				}
				isDateVal := (isClockDateOrTimeToken(recVal) || normalizeDatedPathSegment(recVal) != "") &&
					(isClockDateOrTimeToken(liveVal) || normalizeDatedPathSegment(liveVal) != "")
				if isDateVal {
					continue
				}
				if !dvOptsInit {
					dvOpts = integrations.DynamicValOptions(mockDb, recordedTimestampOf(m))
					if dvOpts.Now.IsZero() {
						dvOpts.Now = integrations.AppClockNow(mockDb, time.Now())
					}
					dvOptsInit = true
				}
				v, _, _ := dynamicval.MatchValueVerdict(recVal, liveVal, dvOpts)
				if v == dynamicval.VerdictAppMinted {
					continue
				}
				if v == dynamicval.VerdictUnclear && dvOpts.IndexIncomplete &&
					(dynamicval.IsUUID(recVal) || dynamicval.IsUUIDNoDash(recVal) || dynamicval.IsULID(recVal) || dynamicval.IsObjectID(recVal) || dynamicval.IsKSUID(recVal)) &&
					(dynamicval.IsUUID(liveVal) || dynamicval.IsUUIDNoDash(liveVal) || dynamicval.IsULID(liveVal) || dynamicval.IsObjectID(liveVal) || dynamicval.IsKSUID(liveVal)) {
					continue
				}
				return false
			}
		}
	}
	recMeaning, recTenant := extractShapeHeadersFromMap(m.Spec.HTTPReq.Header)
	if !shapeHeaderMapsEqual(recMeaning, sig.meaningHeaders) || !shapeHeaderMapsEqual(recTenant, sig.tenantHeaders) {
		return false
	}
	recBody := strings.TrimSpace(m.Spec.HTTPReq.Body)
	if (len(recBody) > 0) != sig.hasBody {
		return false
	}
	if sig.isJSON {
		mJSONKeys, ok := topLevelJSONKeys([]byte(recBody))
		if !ok {
			return false
		}
		// Accept calls where the app omitted or cleared recorded fields after
		// reading a masked answer (e.g. capture_mode, daemonset_enabled): every
		// top-level key present in the live JSON object must exist in the
		// recorded JSON object (subset match), so missing/cleared fields are
		// allowed while unrelated payloads on the same route stay distinct.
		if !isSortedSubset(sig.jsonKeys, mJSONKeys) {
			return false
		}
	} else if sig.isJSONArray != strings.HasPrefix(recBody, "[") {
		return false
	}
	return true
}

func isSortedSubset(sub, sup []string) bool {
	if len(sub) > len(sup) {
		return false
	}
	i, j := 0, 0
	for i < len(sub) && j < len(sup) {
		if sub[i] == sup[j] {
			i++
			j++
		} else if sub[i] > sup[j] {
			j++
		} else {
			return false
		}
	}
	return i == len(sub)
}

func topLevelJSONKeys(raw []byte) ([]string, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(trimmed, "{") {
		return nil, false
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		return nil, false
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys, true
}

func extractHTTPClearValuesFromInputChecked(input *req) ([]integrations.ClearIDEntry, bool) {
	var out []integrations.ClearIDEntry
	if input == nil {
		return out, true
	}
	if input.url != nil {
		out = addPathClearValues(out, input.url.Path)
		out = addQueryClearValues(out, input.url.Query())
	}
	return addJSONClearValuesChecked(out, input.body)
}

func extractHTTPClearValuesFromInput(input *req) []integrations.ClearIDEntry {
	out, _ := extractHTTPClearValuesFromInputChecked(input)
	return out
}

func extractHTTPClearValuesFromMockChecked(m *models.Mock) ([]integrations.ClearIDEntry, bool) {
	var out []integrations.ClearIDEntry
	if m == nil || m.Spec.HTTPReq == nil {
		return out, true
	}
	rp, rq := recordedStrictURL(m)
	out = addPathClearValues(out, rp)
	out = addQueryClearValues(out, rq)
	return addJSONClearValuesChecked(out, []byte(m.Spec.HTTPReq.Body))
}

func extractHTTPClearValuesFromMock(m *models.Mock) []integrations.ClearIDEntry {
	out, _ := extractHTTPClearValuesFromMockChecked(m)
	return out
}

func addPathClearValues(out []integrations.ClearIDEntry, p string) []integrations.ClearIDEntry {
	trimmed := strings.Trim(p, "/")
	if trimmed == "" {
		return out
	}
	for i, seg := range strings.Split(trimmed, "/") {
		if seg != "" {
			out = append(out, integrations.ClearIDEntry{Field: fmt.Sprintf("path.%d", i), Value: seg})
		}
	}
	return out
}

func addQueryClearValues(out []integrations.ClearIDEntry, q url.Values) []integrations.ClearIDEntry {
	for k, vs := range q {
		for _, v := range vs {
			if v != "" {
				out = append(out, integrations.ClearIDEntry{Field: "query." + k, Value: v})
			}
		}
	}
	return out
}

func addJSONClearValuesChecked(out []integrations.ClearIDEntry, raw []byte) ([]integrations.ClearIDEntry, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "[") {
		return addFormLikeClearValues(out, raw), true
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return out, true
	}
	return collectJSONClearValuesChecked(out, "body", doc, 0)
}

func addFormLikeClearValues(out []integrations.ClearIDEntry, raw []byte) []integrations.ClearIDEntry {
	if len(raw) == 0 || len(raw) > 64*1024 || !utf8.Valid(raw) {
		return out
	}
	s := strings.TrimSpace(string(raw))
	if s == "" || !strings.Contains(s, "=") || strings.ContainsAny(s, "\r\n\x00") {
		return out
	}
	parts := strings.Split(s, "&")
	keys := make([]string, 0, len(parts))
	byKey := make(map[string][]string, len(parts))
	for _, part := range parts {
		if part == "" {
			continue
		}
		eq := strings.IndexByte(part, '=')
		if eq <= 0 {
			return out
		}
		k, errK := url.QueryUnescape(part[:eq])
		v, errV := url.QueryUnescape(part[eq+1:])
		if errK != nil || errV != nil || k == "" || strings.ContainsAny(k, " \t\r\n") {
			return out
		}
		if _, seen := byKey[k]; !seen {
			keys = append(keys, k)
		}
		if v != "" {
			byKey[k] = append(byKey[k], v)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, v := range byKey[k] {
			out = append(out, integrations.ClearIDEntry{Field: "body." + k, Value: v})
		}
	}
	return out
}

func collectJSONClearValuesChecked(out []integrations.ClearIDEntry, prefix string, v any, depth int) ([]integrations.ClearIDEntry, bool) {
	if depth > 4 || v == nil {
		return out, true
	}
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			var ok bool
			out, ok = collectJSONClearValuesChecked(out, prefix+"."+k, val, depth+1)
			if !ok {
				return out, false
			}
		}
	case []any:
		truncated := len(x) > maxHTTPMaskedJSONArrayItems
		limit := len(x)
		if truncated {
			limit = maxHTTPMaskedJSONArrayItems
		}
		allOK := !truncated
		for i := 0; i < limit; i++ {
			var ok bool
			out, ok = collectJSONClearValuesChecked(out, prefix+"[]", x[i], depth+1)
			if !ok {
				allOK = false
			}
		}
		return out, allOK
	case string:
		if x != "" {
			out = append(out, integrations.ClearIDEntry{Field: prefix, Value: x})
		}
	case json.Number:
		if s := x.String(); s != "" {
			out = append(out, integrations.ClearIDEntry{Field: prefix, Value: s})
		}
	case float64:
		out = append(out, integrations.ClearIDEntry{Field: prefix, Value: fmt.Sprintf("%g", x)})
	case bool:
		if x {
			out = append(out, integrations.ClearIDEntry{Field: prefix, Value: "true"})
		} else {
			out = append(out, integrations.ClearIDEntry{Field: prefix, Value: "false"})
		}
	}
	return out, true
}
