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

type httpSetWriteColsSlot struct{}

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

type httpSetWriteColsState struct {
	mu            sync.Mutex
	built         bool
	builtKey      uint64
	cols          map[httpWriteColKey]*httpWriteColData
	setPhrase     map[httpWriteColKey]dynamicval.GeneratedPhraseColumn
	prepTestStamp uint64
	prepRand      map[httpRandCodePrepKey]dynamicval.RandomCodeColumn
	prepPhrase    map[httpWriteColKey]dynamicval.GeneratedPhraseColumn
}

func unwrapHTTPRootMockDb(db integrations.MockMemDb) integrations.MockMemDb {
	cur := db
	for i := 0; i < 8 && cur != nil; i++ {
		u, ok := cur.(interface {
			RootMockMemDb() integrations.MockMemDb
		})
		if !ok {
			break
		}
		next := u.RootMockMemDb()
		if next == nil || next == cur {
			break
		}
		cur = next
	}
	return cur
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
	integrations.WhenRestaged(target, httpSetWriteColsSlot{}, func() {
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

func collectHTTPSetWriteCols(mockDb integrations.MockMemDb, extraMocks []*models.Mock) (map[httpWriteColKey]*httpWriteColData, bool) {
	cols := make(map[httpWriteColKey]*httpWriteColData, 16)
	seen := make(map[string]struct{}, 64)
	count := 0
	cleanBuild := true
	visit := func(name string, load func() (*models.Mock, error)) bool {
		if count >= maxHTTPWriteColMocks {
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
		whole, err := integrations.RangeAllRecordedSet(mockDb, visit)
		if err != nil {
			cleanBuild = false
		}
		if whole {
			usedRange = true
		} else {
			if _, rErr := integrations.RangeRecordedSet(mockDb, models.HTTP, visit); rErr != nil {
				cleanBuild = false
			} else if count > 0 {
				usedRange = true
			}
		}
	}
	for _, m := range extraMocks {
		if m == nil || count >= maxHTTPWriteColMocks {
			continue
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
	return cols, cleanBuild
}

type httpWriteColMatcherKey struct{}

type httpWriteColMatcher struct {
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
	var st *httpSetWriteColsState
	if v, kept := integrations.Keep(m.mockDb, httpSetWriteColsSlot{}, func() any {
		return &httpSetWriteColsState{}
	}); kept {
		st, _ = v.(*httpSetWriteColsState)
	}
	curKey, curOK := httpKnownSetKey(m.mockDb)
	if st != nil {
		st.mu.Lock()
		if st.built && curOK && curKey != 0 && curKey == st.builtKey && integrations.KeptGeneration(curKey) {
			col := st.cols[key]
			st.mu.Unlock()
			return st, curKey, col
		}
		st.mu.Unlock()
	}

	cols, cleanBuild := collectHTTPSetWriteCols(m.mockDb, m.pool)
	col := cols[key]
	if st != nil {
		afterKey, afterOK := httpKnownSetKey(m.mockDb)
		shouldArm := false
		if cleanBuild && curOK && afterOK && curKey != 0 && afterKey == curKey && integrations.KeptGeneration(curKey) {
			st.mu.Lock()
			if !st.built || st.builtKey != curKey {
				st.cols = cols
				st.builtKey = curKey
				st.built = true
				st.setPhrase = nil
				st.prepTestStamp = 0
				st.prepRand = nil
				st.prepPhrase = nil
				shouldArm = true
			} else {
				col = st.cols[key]
			}
			st.mu.Unlock()
		}
		if shouldArm {
			st.armWhenRestaged(m.mockDb)
		}
		return st, curKey, col
	}
	return nil, 0, col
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
