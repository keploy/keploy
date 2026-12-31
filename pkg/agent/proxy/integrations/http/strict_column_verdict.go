package http

import (
	"context"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

const (
	maxHTTPWriteColMocks  = 10000
	maxHTTPWriteColValues = 4096
	maxHTTPWriteColDepth  = 4
	maxHTTPWriteColCached = 256
)

type httpSetWriteColsSlot struct{ scopeRev uint64 }

type httpWriteColKey struct {
	method    string
	path      string
	fieldPath string
}

type httpRandCodePrepKey struct {
	col    httpWriteColKey
	prefix string
}

type httpWriteColData struct {
	vals  []string
	minAt time.Time
}

type httpSetWriteColsBuildCall struct {
	done      chan struct{}
	builtKey  uint64
	cols      map[httpWriteColKey]*httpWriteColData
	truncated bool
	ok        bool
}

type httpSetWriteColsState struct {
	mu            sync.Mutex
	slotKey       httpSetWriteColsSlot
	built         bool
	builtKey      uint64
	truncated     bool
	cols          map[httpWriteColKey]*httpWriteColData
	inFlight      *httpSetWriteColsBuildCall
	setPhrase     map[httpWriteColKey]dynamicval.GeneratedPhraseColumn
	prepTestStamp uint64
	prepRand      map[httpRandCodePrepKey]dynamicval.RandomCodeColumn
	prepPhrase    map[httpWriteColKey]dynamicval.GeneratedPhraseColumn
}

func unwrapHTTPRootMockDb(db integrations.MockMemDb) integrations.MockMemDb {
	cur := db
	for i := 0; i < 8 && cur != nil; i++ {
		if b, ok := cur.(interface {
			BaseMockDb() integrations.MockMemDb
		}); ok {
			if next := b.BaseMockDb(); next != nil {
				cur = next
				continue
			}
		}
		u, ok := cur.(interface {
			RootMockMemDb() integrations.MockMemDb
		})
		if !ok {
			break
		}
		next := u.RootMockMemDb()
		if next == nil {
			break
		}
		cur = next
	}
	return cur
}

// unwrapHTTPCacheKeyDb unwraps per-call round views (such as *heldScope) that
// share the underlying store's OutsidePoolRevision, while stopping at any
// per-connection / per-worker view (such as *scopedMockDb) whose
// OutsidePoolRevision differs from its base so independent connections never
// collide on cache slots or cursors.
func unwrapHTTPCacheKeyDb(db integrations.MockMemDb) integrations.MockMemDb {
	cur := db
	for i := 0; i < 8 && cur != nil; i++ {
		var next integrations.MockMemDb
		if b, ok := cur.(interface {
			BaseMockDb() integrations.MockMemDb
		}); ok {
			next = b.BaseMockDb()
		} else if u, ok := cur.(interface {
			RootMockMemDb() integrations.MockMemDb
		}); ok {
			next = u.RootMockMemDb()
		}
		if next == nil {
			break
		}
		// Always unwrap per-call round holders (*heldScope implements
		// UnheldTeller and does not hold Keep state itself) so caches remain
		// attached to the underlying *MockManager or *scopedMockDb.
		if _, isRoundHolder := cur.(integrations.UnheldTeller); !isRoundHolder {
			curRev, curOK := integrations.OutsidePoolRevision(cur, models.HTTP)
			nextRev, nextOK := integrations.OutsidePoolRevision(next, models.HTTP)
			if curOK && nextOK && curRev != nextRev {
				break
			}
		}
		cur = next
	}
	return cur
}

// httpScopedKeepRev returns a non-zero scope revision when db (after
// unwrapping per-call round views) is a per-worker scoped view whose
// OutsidePoolRevision differs from the root store. Because *scopedMockDb
// forwards Keep to the underlying *MockManager, keying Keep slots by
// scopeRev prevents independent WorkerViews from sharing per-store caches
// or claim maps while keeping a single zero-overhead slot on unscoped runs.
func httpScopedKeepRev(db integrations.MockMemDb) uint64 {
	cacheDb := unwrapHTTPCacheKeyDb(db)
	rootDb := unwrapHTTPRootMockDb(db)
	if cacheDb == nil || rootDb == nil {
		return 0
	}
	cRev, cOK := integrations.OutsidePoolRevision(cacheDb, models.HTTP)
	rRev, rOK := integrations.OutsidePoolRevision(rootDb, models.HTTP)
	if cOK && rOK && cRev != rRev {
		return cRev
	}
	return 0
}

func httpKnownSetKey(db integrations.MockMemDb) (uint64, bool) {
	if gen, ok := integrations.RecordedSetGenOf(db); ok && gen != 0 {
		return gen, true
	}
	if ep, ok := integrations.StagingEpochOf(db); ok && ep != 0 {
		return ep, true
	}
	return integrations.StagingGenerationOf(db, "")
}

func (s *httpSetWriteColsState) invalidateIfStale(db integrations.MockMemDb) bool {
	curKey, ok := httpKnownSetKey(db)
	stale := !ok || curKey == 0 || !integrations.KeptGeneration(curKey)
	s.mu.Lock()
	if !s.built {
		s.mu.Unlock()
		return true
	}
	if stale || curKey != s.builtKey {
		s.built = false
		s.builtKey = 0
		s.cols = nil
		s.setPhrase = nil
		s.prepTestStamp = 0
		s.prepRand = nil
		s.prepPhrase = nil
		s.mu.Unlock()
		return true
	}
	s.mu.Unlock()
	return false
}

func (s *httpSetWriteColsState) armWhenRestaged(db integrations.MockMemDb) {
	target := unwrapHTTPRootMockDb(db)
	var inArm atomic.Bool
	inArm.Store(true)
	integrations.WhenRestaged(target, s.slotKey, func() {
		if !s.invalidateIfStale(target) && !inArm.Load() {
			s.armWhenRestaged(target)
		}
	})
	inArm.Store(false)
	s.invalidateIfStale(target)
}

func collectJSONWriteCols(cols map[httpWriteColKey]*httpWriteColData, method, path, prefix string, v interface{}, recAt time.Time, depth int) {
	if depth > maxHTTPWriteColDepth || v == nil {
		return
	}
	switch node := v.(type) {
	case map[string]interface{}:
		for k, child := range node {
			if k == "" {
				continue
			}
			fp := prefix + "." + k
			if isScalar(child) {
				if dynamicval.IsCredentialFieldName(fp) {
					continue
				}
				txt := scalarText(child)
				if txt == "" || len(txt) > dynamicval.MaxJWTLen {
					continue
				}
				appendHTTPWriteColVal(cols, httpWriteColKey{method: method, path: path, fieldPath: fp}, txt, recAt)
				continue
			}
			if sub, ok := child.(map[string]interface{}); ok {
				collectJSONWriteCols(cols, method, path, fp, sub, recAt, depth+1)
			}
		}
	}
}

func appendHTTPWriteColVal(cols map[httpWriteColKey]*httpWriteColData, key httpWriteColKey, val string, recAt time.Time) {
	d := cols[key]
	if d == nil {
		if len(cols) >= 1024 {
			return
		}
		d = &httpWriteColData{vals: make([]string, 0, 8)}
		cols[key] = d
	}
	if len(d.vals) < maxHTTPWriteColValues {
		d.vals = append(d.vals, val)
	}
	if !recAt.IsZero() && (d.minAt.IsZero() || recAt.Before(d.minAt)) {
		d.minAt = recAt
	}
}

func collectHTTPMockWriteCols(cols map[httpWriteColKey]*httpWriteColData, m *models.Mock) {
	if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
		return
	}
	method := string(m.Spec.HTTPReq.Method)
	if !isStrictHTTPWriteMethod(method) {
		return
	}
	path, _ := recordedStrictURL(m)
	recAt := recordedTimestampOf(m)
	if doc, ok := recordedJSONDoc(m.Spec.HTTPReq); ok {
		collectJSONWriteCols(cols, method, path, "body", doc, recAt, 0)
		return
	}
	ct := mediaTypeKey(headerValue(m.Spec.HTTPReq.Header, "Content-Type"))
	if ct == "application/x-www-form-urlencoded" && len(m.Spec.HTTPReq.Body) > 0 && len(m.Spec.HTTPReq.Body) <= 64<<10 {
		if form, err := url.ParseQuery(m.Spec.HTTPReq.Body); err == nil {
			for k, vs := range form {
				if len(vs) != 1 || k == "" {
					continue
				}
				fp := "body." + k
				if dynamicval.IsCredentialFieldName(fp) || vs[0] == "" || len(vs[0]) > dynamicval.MaxJWTLen {
					continue
				}
				appendHTTPWriteColVal(cols, httpWriteColKey{method: method, path: path, fieldPath: fp}, vs[0], recAt)
			}
		}
	}
}

func collectHTTPSetWriteCols(ctx context.Context, mockDb integrations.MockMemDb, extraMocks []*models.Mock) (map[httpWriteColKey]*httpWriteColData, bool, bool) {
	cols := make(map[httpWriteColKey]*httpWriteColData, 16)
	seen := make(map[string]struct{}, 64)
	count := 0
	cleanBuild := true
	truncated := false
	visit := func(name string, load func() (*models.Mock, error)) bool {
		if ctx != nil && ctx.Err() != nil {
			cleanBuild = false
			return false
		}
		if count >= maxHTTPWriteColMocks {
			truncated = true
			return false
		}
		if name != "" {
			if _, dup := seen[name]; dup {
				return true
			}
		}
		m, err := load()
		if err != nil {
			cleanBuild = false
			return true
		}
		if m == nil {
			return true
		}
		if m.Name != "" {
			if _, dup := seen[m.Name]; dup {
				return true
			}
			seen[m.Name] = struct{}{}
		} else if name != "" {
			seen[name] = struct{}{}
		}
		if m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
			return true
		}
		count++
		collectHTTPMockWriteCols(cols, m)
		return true
	}

	usedRange := false
	if mockDb != nil {
		// Prefer per-kind HTTP requests-only ranging so non-HTTP mocks and
		// HTTP response bodies are never decoded from disk (RangeRecordedSetRequestsOnly
		// falls back to RangeRecordedSet automatically when unavailable).
		whole, rErr := integrations.RangeRecordedSetRequestsOnly(mockDb, models.HTTP, visit)
		if rErr != nil {
			cleanBuild = false
		}
		if whole || truncated || (rErr == nil && count > 0) {
			usedRange = true
		} else if rErr == nil && (ctx == nil || ctx.Err() == nil) {
			wholeAll, err := integrations.RangeAllRecordedSetRequestsOnly(mockDb, visit)
			if err != nil {
				cleanBuild = false
			}
			if wholeAll || truncated || (err == nil && count > 0) {
				usedRange = true
			}
		}
	}
	if ctx != nil && ctx.Err() != nil {
		cleanBuild = false
	}
	for _, m := range extraMocks {
		if m == nil {
			continue
		}
		if count >= maxHTTPWriteColMocks {
			truncated = true
			break
		}
		if m.Name != "" {
			if _, dup := seen[m.Name]; dup {
				continue
			}
			seen[m.Name] = struct{}{}
		}
		if m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
			continue
		}
		count++
		collectHTTPMockWriteCols(cols, m)
	}
	if !usedRange {
		cleanBuild = false
	}
	return cols, cleanBuild, truncated
}

func collectHTTPTargetedWriteCol(ctx context.Context, mockDb integrations.MockMemDb, method, path string, key httpWriteColKey) *httpWriteColData {
	if mockDb == nil || !isStrictHTTPWriteMethod(method) {
		return nil
	}
	cols := make(map[httpWriteColKey]*httpWriteColData, 4)
	seen := make(map[string]struct{}, 32)
	keys := RequestKeysOf(method, path, "", false)
	visit := func(name string, load func() (*models.Mock, error)) bool {
		if ctx != nil && ctx.Err() != nil {
			return false
		}
		if d := cols[key]; d != nil && len(d.vals) >= maxHTTPWriteColValues {
			return false
		}
		if name != "" {
			if _, dup := seen[name]; dup {
				return true
			}
			seen[name] = struct{}{}
		}
		m, err := load()
		if err != nil || m == nil {
			return true
		}
		collectHTTPMockWriteCols(cols, m)
		return true
	}
	if used, err := integrations.RangeRecordedSetByKeys(mockDb, models.HTTP, keys, visit); err == nil && used {
		return cols[key]
	}
	return nil
}

type httpWriteColMatcherKey struct{}

type httpWriteColMatcher struct {
	ctx       context.Context
	mockDb    integrations.MockMemDb
	pool      []*models.Mock
	method    string
	path      string
	testStamp uint64
}

func withHTTPWriteColMatcher(ctx context.Context, mockDb integrations.MockMemDb, pool []*models.Mock, method, path string, testStamp uint64) context.Context {
	if ctx == nil || mockDb == nil || !isStrictHTTPWriteMethod(method) {
		return ctx
	}
	return context.WithValue(ctx, httpWriteColMatcherKey{}, &httpWriteColMatcher{
		ctx:       ctx,
		mockDb:    mockDb,
		pool:      pool,
		method:    method,
		path:      path,
		testStamp: testStamp,
	})
}

func httpWriteColMatcherFrom(ctx context.Context) *httpWriteColMatcher {
	if ctx == nil {
		return nil
	}
	m, _ := ctx.Value(httpWriteColMatcherKey{}).(*httpWriteColMatcher)
	return m
}

func (m *httpWriteColMatcher) getStateAndCol(key httpWriteColKey) (*httpSetWriteColsState, uint64, *httpWriteColData) {
	if m == nil || m.mockDb == nil {
		return nil, 0, nil
	}
	keepBase, okBase := cacheKeyBase(m.mockDb)
	if !okBase {
		keepBase = unwrapHTTPRootMockDb(m.mockDb)
	}
	var st *httpSetWriteColsState
	if keepBase != nil {
		slot := httpSetWriteColsSlot{scopeRev: httpScopedKeepRev(m.mockDb)}
		if v, kept := integrations.Keep(keepBase, slot, func() any {
			return &httpSetWriteColsState{slotKey: slot}
		}); kept {
			st, _ = v.(*httpSetWriteColsState)
		}
	}
	curKey, curOK := httpKnownSetKey(m.mockDb)
	if st == nil || !curOK || curKey == 0 || !integrations.KeptGeneration(curKey) {
		cols, _, _ := collectHTTPSetWriteCols(m.ctx, m.mockDb, m.pool)
		return nil, 0, cols[key]
	}

	// Singleflight per recorded set without performing any disk I/O under
	// st.mu. A failed or cancelled leader hands ok=false to waiters so the
	// next healthy caller builds fresh instead of inheriting an error.
	for {
		if m.ctx != nil && m.ctx.Err() != nil {
			return nil, 0, nil
		}
		st.mu.Lock()
		if st.built && curKey == st.builtKey {
			col := st.cols[key]
			st.mu.Unlock()
			return st, curKey, col
		}
		if inFlight := st.inFlight; inFlight != nil && inFlight.builtKey == curKey {
			st.mu.Unlock()
			if m.ctx != nil {
				select {
				case <-inFlight.done:
				case <-m.ctx.Done():
					return nil, 0, nil
				}
			} else {
				<-inFlight.done
			}
			if inFlight.ok {
				return st, curKey, inFlight.cols[key]
			}
			// Leader failed or was cancelled: retry so a healthy caller builds.
			continue
		}
		call := &httpSetWriteColsBuildCall{
			done:     make(chan struct{}),
			builtKey: curKey,
		}
		st.inFlight = call
		st.mu.Unlock()

		var (
			cols       map[httpWriteColKey]*httpWriteColData
			cleanBuild bool
			truncated  bool
			shouldArm  bool
		)
		func() {
			defer func() {
				st.mu.Lock()
				if st.inFlight == call {
					st.inFlight = nil
				}
				st.mu.Unlock()
				close(call.done)
			}()
			cols, cleanBuild, truncated = collectHTTPSetWriteCols(m.ctx, m.mockDb, m.pool)
			afterKey, afterOK := httpKnownSetKey(m.mockDb)
			valid := cleanBuild && afterOK && afterKey == curKey && (m.ctx == nil || m.ctx.Err() == nil)
			if valid {
				st.mu.Lock()
				if !st.built || st.builtKey != curKey {
					st.cols = cols
					st.builtKey = curKey
					st.truncated = truncated
					st.built = true
					st.setPhrase = nil
					st.prepTestStamp = 0
					st.prepRand = nil
					st.prepPhrase = nil
					shouldArm = true
				} else {
					cols = st.cols
					truncated = st.truncated
				}
				call.cols = cols
				call.truncated = truncated
				call.ok = true
				st.mu.Unlock()
			}
		}()
		if shouldArm {
			st.armWhenRestaged(keepBase)
		}
		return st, curKey, cols[key]
	}
}

func (m *httpWriteColMatcher) matchWriteColumn(fieldPath, liveVal string, opts dynamicval.Options) (dynamicval.Verdict, string) {
	if m == nil || m.mockDb == nil || opts.IndexIncomplete || !strings.HasPrefix(fieldPath, "body.") {
		return dynamicval.VerdictDifferent, ""
	}
	if liveVal == "" || len(liveVal) > dynamicval.MaxJWTLen || dynamicval.IsCredentialFieldName(fieldPath) {
		return dynamicval.VerdictDifferent, ""
	}
	key := httpWriteColKey{method: m.method, path: m.path, fieldPath: fieldPath}
	st, curKey, col := m.getStateAndCol(key)
	if st != nil && (col == nil || len(col.vals) < dynamicval.MinRandomCodeColumnRecordings) {
		st.mu.Lock()
		isTrunc := st.built && st.builtKey == curKey && st.truncated
		st.mu.Unlock()
		if isTrunc {
			// Cut-off set scan (truncated=true) NEVER hides a column sitting
			// beyond maxHTTPWriteColMocks: fetch targeted (method, path) mocks
			// via RangeRecordedSetByKeys (bounded by maxHTTPWriteColValues).
			if targeted := collectHTTPTargetedWriteCol(m.ctx, m.mockDb, m.method, m.path, key); targeted != nil &&
				(col == nil || len(targeted.vals) > len(col.vals)) {
				col = targeted
				st = nil // targeted fallback is per-call, not cached in st.prepRand
			}
		}
	}
	if col == nil || len(col.vals) < dynamicval.MinRandomCodeColumnRecordings {
		return dynamicval.VerdictDifferent, ""
	}

	fieldName := strings.TrimPrefix(fieldPath, "body.")
	// Refresh time-aware phrase/origin options against this recording's
	// timestamp so HasOutsideWordOrPhraseAt checks only answers delivered at
	// or before opts.RecordedAt rather than failing closed on zero RecordedAt.
	colOpts := opts
	if !opts.RecordedAt.IsZero() {
		colOpts = integrations.DynamicValOptions(m.mockDb, opts.RecordedAt)
		if opts.RecClearCount != nil {
			colOpts.RecClearCount = opts.RecClearCount
		}
		if opts.LiveClearCount != nil {
			colOpts.LiveClearCount = opts.LiveClearCount
		}
	}
	colOpts.FieldName = fieldName
	if colOpts.IndexIncomplete {
		return dynamicval.VerdictDifferent, ""
	}

	// 1. Direct random-code column (order numbers, control codes, hex/alnum codes).
	if v, reason := m.matchRandomCode(st, curKey, key, "", col.vals, liveVal, colOpts); v == dynamicval.VerdictUnclear {
		return v, reason
	}

	// 2. Constant-prefix random-code column (e.g. "ORD-8F3K2A", "ord_a3f90c12"):
	// enforce Rule 1 on full unstripped live value before stripping prefix.
	knownFull := (colOpts.IsKnownValue != nil && colOpts.IsKnownValue(liveVal)) ||
		(colOpts.IsKnownRecordedValue != nil && colOpts.IsKnownRecordedValue(liveVal)) ||
		(colOpts.IsInboundFieldValue != nil && colOpts.IsInboundFieldValue(fieldName, liveVal))
	if !knownFull {
		if sepIdx := strings.IndexAny(liveVal, "-_:"); sepIdx > 0 && sepIdx+1 < len(liveVal) {
			prefix := liveVal[:sepIdx+1]
			suffix := liveVal[len(prefix):]
			if v, reason := m.matchPrefixedRandomCode(st, curKey, key, prefix, col.vals, suffix, colOpts); v == dynamicval.VerdictUnclear {
				return v, reason
			}
		}
	}

	// 3. Generated 2-to-4-word phrase column (e.g. bulkphrase40).
	if len(col.vals) >= dynamicval.MinGeneratedPhraseColumnRecordings {
		if v, reason := m.matchGeneratedPhrase(st, curKey, key, col, liveVal, colOpts); v == dynamicval.VerdictUnclear {
			return v, reason
		}
	}

	return dynamicval.VerdictDifferent, ""
}

func (m *httpWriteColMatcher) matchRandomCode(
	st *httpSetWriteColsState,
	curKey uint64,
	key httpWriteColKey,
	prefix string,
	recVals []string,
	liveVal string,
	colOpts dynamicval.Options,
) (dynamicval.Verdict, string) {
	prepKey := httpRandCodePrepKey{col: key, prefix: prefix}
	if st != nil && curKey != 0 && m.testStamp != 0 {
		st.mu.Lock()
		if st.built && st.builtKey == curKey && st.prepTestStamp == m.testStamp {
			if prepared, ok := st.prepRand[prepKey]; ok {
				st.mu.Unlock()
				return prepared.MatchLive(true, liveVal, colOpts)
			}
		}
		st.mu.Unlock()
	}

	prepared := dynamicval.PrepareRandomCodeColumn(recVals, colOpts)
	if st != nil && curKey != 0 && m.testStamp != 0 {
		st.mu.Lock()
		if st.built && st.builtKey == curKey {
			if st.prepTestStamp != m.testStamp {
				st.prepTestStamp = m.testStamp
				st.prepRand = make(map[httpRandCodePrepKey]dynamicval.RandomCodeColumn, 8)
				st.prepPhrase = make(map[httpWriteColKey]dynamicval.GeneratedPhraseColumn, 8)
			}
			if st.prepRand == nil {
				st.prepRand = make(map[httpRandCodePrepKey]dynamicval.RandomCodeColumn, 8)
			}
			if len(st.prepRand) < maxHTTPWriteColCached {
				st.prepRand[prepKey] = prepared
			}
		}
		st.mu.Unlock()
	}
	return prepared.MatchLive(true, liveVal, colOpts)
}

func (m *httpWriteColMatcher) matchPrefixedRandomCode(
	st *httpSetWriteColsState,
	curKey uint64,
	key httpWriteColKey,
	prefix string,
	recVals []string,
	liveSuffix string,
	colOpts dynamicval.Options,
) (dynamicval.Verdict, string) {
	prepKey := httpRandCodePrepKey{col: key, prefix: prefix}
	if st != nil && curKey != 0 && m.testStamp != 0 {
		st.mu.Lock()
		if st.built && st.builtKey == curKey && st.prepTestStamp == m.testStamp {
			if prepared, ok := st.prepRand[prepKey]; ok {
				st.mu.Unlock()
				return prepared.MatchLive(true, liveSuffix, colOpts)
			}
		}
		st.mu.Unlock()
	}

	stripped := make([]string, 0, len(recVals))
	for _, rv := range recVals {
		if colOpts.IsKnownValue != nil && colOpts.IsKnownValue(rv) {
			continue
		}
		if rest, has := strings.CutPrefix(rv, prefix); has && len(rest) > 0 {
			stripped = append(stripped, rest)
		}
	}
	if len(stripped) < dynamicval.MinRandomCodeColumnRecordings {
		return dynamicval.VerdictDifferent, ""
	}
	return m.matchRandomCode(st, curKey, key, prefix, stripped, liveSuffix, colOpts)
}

func (m *httpWriteColMatcher) matchGeneratedPhrase(
	st *httpSetWriteColsState,
	curKey uint64,
	key httpWriteColKey,
	col *httpWriteColData,
	liveVal string,
	colOpts dynamicval.Options,
) (dynamicval.Verdict, string) {
	if st != nil && curKey != 0 && m.testStamp != 0 {
		st.mu.Lock()
		if st.built && st.builtKey == curKey && st.prepTestStamp == m.testStamp {
			if testCol, ok := st.prepPhrase[key]; ok {
				st.mu.Unlock()
				return testCol.MatchLive(true, liveVal, colOpts)
			}
		}
		st.mu.Unlock()
	}

	var setCol dynamicval.GeneratedPhraseColumn
	hasSetCol := false
	if st != nil && curKey != 0 {
		st.mu.Lock()
		if st.built && st.builtKey == curKey {
			setCol, hasSetCol = st.setPhrase[key]
		}
		st.mu.Unlock()
	}
	if !hasSetCol {
		setOpts := integrations.DynamicValSetPhraseOptions(m.mockDb, colOpts.FieldName, col.minAt)
		setCol = dynamicval.PrepareGeneratedPhraseColumn(col.vals, setOpts)
		if st != nil && curKey != 0 {
			st.mu.Lock()
			if st.built && st.builtKey == curKey {
				if st.setPhrase == nil {
					st.setPhrase = make(map[httpWriteColKey]dynamicval.GeneratedPhraseColumn, 8)
				}
				if len(st.setPhrase) < maxHTTPWriteColCached {
					st.setPhrase[key] = setCol
				}
			}
			st.mu.Unlock()
		}
	}
	if !setCol.Valid() {
		return dynamicval.VerdictDifferent, ""
	}

	testCol := setCol.ForTest(colOpts)
	if st != nil && curKey != 0 && m.testStamp != 0 {
		st.mu.Lock()
		if st.built && st.builtKey == curKey {
			if st.prepTestStamp != m.testStamp {
				st.prepTestStamp = m.testStamp
				st.prepRand = make(map[httpRandCodePrepKey]dynamicval.RandomCodeColumn, 8)
				st.prepPhrase = make(map[httpWriteColKey]dynamicval.GeneratedPhraseColumn, 8)
			}
			if st.prepPhrase == nil {
				st.prepPhrase = make(map[httpWriteColKey]dynamicval.GeneratedPhraseColumn, 8)
			}
			if len(st.prepPhrase) < maxHTTPWriteColCached {
				st.prepPhrase[key] = testCol
			}
		}
		st.mu.Unlock()
	}
	return testCol.MatchLive(true, liveVal, colOpts)
}
