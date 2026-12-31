package replayer

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

// mysqlLearnedMarkContext caches per-call inputs for enforcing shared
// learned-mark Rules 1 to 5 (integrations/learned_mark_precedence.go) on MySQL
// COM_QUERY and COM_STMT_EXECUTE learned Spec.ReqBodyNoise marks.
//
// It uses the EXACT SAME ClearIDEntry reader (extractMySQLClearEntriesFromMock)
// as MySQL's masked shape fallback (pickMySQLMaskedOwnFallbackExec /
// pickMySQLMaskedOwnFallbackQuery in masked_shape_fallback_mysql.go) so whole-
// shape statistics cached per (store, setGen, models.MySQL) stay consistent
// regardless of which path runs first.
type mysqlLearnedMarkOpenCacheSlot struct{}

type mysqlLearnedMarkOpenShapeIdx struct {
	mocks          []*models.Mock
	fieldsByMock   map[*models.Mock]map[string][]string
	maskedNCByMock map[*models.Mock]*util.NoiseChecker
	byFieldVal     map[string]map[string][]*models.Mock
}

type mysqlLearnedMarkOpenCacheKey struct {
	epoch           uint64
	setGen          uint64
	viewGen         uint64
	hasView         bool
	winStartNano    int64
	winEndNano      int64
	outside         bool
	beforeFirstTest bool
	fakes           *mocknoise.DeliveredFakes
}

type mysqlLearnedMarkOpenCache struct {
	mu      sync.RWMutex
	key     mysqlLearnedMarkOpenCacheKey
	armed   bool
	byShape map[string]*mysqlLearnedMarkOpenShapeIdx
}

type mysqlLearnedMarkContext struct {
	mockDb        integrations.MockMemDb
	req           mysql.Request
	decodeCtx     *wire.DecodeContext
	reqType       string
	liveSQL       string
	userBodyNoise map[string][]string

	liveByField         map[string][]string
	fakes               *mocknoise.DeliveredFakes
	rule5               *integrations.LearnedMarkRule5Lookup
	openIdx             *mysqlLearnedMarkOpenShapeIdx
	lastExtraMock       *models.Mock
	lastExtraFields     map[string][]string
	wholeSetExactLoaded bool
	wholeSetExactAny    bool
}

func mysqlMaskedNoiseChecker(m *models.Mock) *util.NoiseChecker {
	if m == nil || len(m.Noise) == 0 {
		return nil
	}
	if !mocknoise.HasMaskedRequestValues(m) {
		return nil
	}
	return util.NewNoiseChecker(m.Noise)
}

// mysqlRequestPlaceIsMaskedWithCol consults the shared
// mocknoise.RequestPlaceMatcher so both secret-only Noise recordings (no
// metadata) and real baseline PII-only recordings (keployPII/keployPIIFields
// such as "email: mysql.customer" with empty m.Noise) are recognized
// identically across open tests and pauses.
func mysqlRequestPlaceIsMaskedWithCol(m *models.Mock, field, colName, recVal string) bool {
	if m == nil {
		return false
	}
	rpm := mocknoise.NewRequestPlaceMatcher(m)
	if !rpm.HasRequestMask() {
		return false
	}
	if rpm.IsPlaceMasked(field, recVal) {
		return true
	}
	if colName != "" {
		if rpm.IsPlaceMasked("mysql."+colName, recVal) || rpm.IsPlaceMasked(colName, recVal) {
			return true
		}
	}
	var paramIdx, litIdx string
	switch {
	case strings.HasPrefix(field, "param."):
		paramIdx = strings.TrimPrefix(field, "param.")
	case strings.HasPrefix(field, "body.parameters."):
		rest := strings.TrimPrefix(field, "body.parameters.")
		if dot := strings.IndexByte(rest, '.'); dot > 0 {
			paramIdx = rest[:dot]
		} else {
			paramIdx = rest
		}
	case strings.HasPrefix(field, "lit."):
		litIdx = strings.TrimPrefix(field, "lit.")
	case strings.HasPrefix(field, "body.query.literals."):
		rest := strings.TrimPrefix(field, "body.query.literals.")
		if dot := strings.IndexByte(rest, '.'); dot > 0 {
			litIdx = rest[:dot]
		} else {
			litIdx = rest
		}
	}
	if paramIdx != "" {
		if rpm.IsPlaceMasked("body.parameters."+paramIdx+".value", recVal) ||
			rpm.IsPlaceMasked("parameters."+paramIdx+".value", recVal) {
			return true
		}
		if colName == "" {
			if n, err := strconv.Atoi(paramIdx); err == nil && n >= 0 {
				if sqlText := mysqlMockSQLText(m); sqlText != "" {
					fnames := extractSQLValueFieldNames(sqlText)
					if n < len(fnames.paramCols) && fnames.paramCols[n] != "" {
						col := fnames.paramCols[n]
						if rpm.IsPlaceMasked("mysql."+col, recVal) || rpm.IsPlaceMasked(col, recVal) {
							return true
						}
					}
				}
			}
		}
	} else if litIdx != "" {
		if rpm.IsPlaceMasked("body.query.literals."+litIdx, recVal) ||
			rpm.IsPlaceMasked("query.literals."+litIdx, recVal) {
			return true
		}
		if colName == "" {
			if n, err := strconv.Atoi(litIdx); err == nil && n >= 0 {
				if sqlText := mysqlMockSQLText(m); sqlText != "" {
					fnames := extractSQLValueFieldNames(sqlText)
					if n < len(fnames.litCols) && fnames.litCols[n] != "" {
						col := fnames.litCols[n]
						if rpm.IsPlaceMasked("mysql."+col, recVal) || rpm.IsPlaceMasked(col, recVal) {
							return true
						}
					}
				}
			}
		}
	}
	return false
}

func mysqlRequestPlaceIsMasked(m *models.Mock, field, recVal string) bool {
	return mysqlRequestPlaceIsMaskedWithCol(m, field, "", recVal)
}

func newMySQLLearnedMarkContext(
	mockDb integrations.MockMemDb,
	req mysql.Request,
	liveStatement string,
	liveStmtQuery string,
	liveStatementParams int,
	decodeCtx *wire.DecodeContext,
	userBodyNoise map[string][]string,
) *mysqlLearnedMarkContext {
	if mockDb == nil || req.Header == nil || !mysqlExactMatching(mockDb) {
		return nil
	}
	reqType := req.Header.Type
	if reqType != comQuery && reqType != comStmtExecute {
		return nil
	}
	liveSQL := liveStatement
	var liveEntries []integrations.ClearIDEntry
	switch reqType {
	case comStmtExecute:
		liveSQL = liveStmtQuery
		if ep, _ := req.Message.(*mysql.StmtExecutePacket); ep != nil {
			liveEntries = extractMySQLExecClearEntries(ep, liveStatementParams)
		}
	case comQuery:
		if liveSQL == "" {
			if qp, _ := req.Message.(*mysql.QueryPacket); qp != nil {
				liveSQL = sqlStatementIdentity(qp.Query)
			}
		}
		if liveSQL != "" {
			liveEntries = extractMySQLQueryClearEntries(liveSQL)
		}
	}
	liveByField := mysqlClearEntriesByField(liveEntries)
	fakes := integrations.DeliveredPIIMaskedFakes(mockDb)
	openIdx := getOrBuildMySQLLearnedMarkOpenIdx(mockDb, reqType, liveSQL, fakes)
	rule5Db := mockDb
	if _, ok := rule5Db.(integrations.RecordedSetRanger); !ok {
		if rootDb := unwrapMySQLRootMockDb(mockDb); rootDb != nil {
			rule5Db = rootDb
		}
	}
	var fallbackMocks []*models.Mock
	if openIdx != nil && len(openIdx.mocks) > 0 {
		fallbackMocks = openIdx.mocks
	} else if _, hasGen := integrations.RecordedSetGenOf(rule5Db); !hasGen {
		if f, err := rule5Db.GetPerTestMocksInWindow(); err == nil {
			fallbackMocks = append(fallbackMocks, f...)
		}
		if st, err := rule5Db.GetStartupMocks(); err == nil {
			fallbackMocks = append(fallbackMocks, st...)
		}
		if ss, err := rule5Db.GetSessionScopedMocks(); err == nil {
			fallbackMocks = append(fallbackMocks, ss...)
		}
	}
	rule5 := integrations.NewLearnedMarkRule5Lookup(
		rule5Db, models.MySQL, fallbackMocks, extractMySQLClearEntriesFromMock, fakes, nil,
	)
	rule5.SetLiveEntries(liveEntries)
	return &mysqlLearnedMarkContext{
		mockDb:        mockDb,
		req:           req,
		decodeCtx:     decodeCtx,
		reqType:       reqType,
		liveSQL:       liveSQL,
		userBodyNoise: userBodyNoise,
		liveByField:   liveByField,
		fakes:         fakes,
		rule5:         rule5,
		openIdx:       openIdx,
	}
}

func (c *mysqlLearnedMarkContext) hasWholeSetExactMatch() bool {
	if c == nil || c.mockDb == nil || c.req.Header == nil {
		return false
	}
	if !c.wholeSetExactLoaded {
		c.wholeSetExactLoaded = true
		c.wholeSetExactAny, _ = mysqlSetExactRecordedMatchForDB(c.mockDb, c.req, c.decodeCtx)
	}
	return c.wholeSetExactAny
}

func buildMySQLLearnedMarkOpenShapeIdx(
	mockDb integrations.MockMemDb,
	reqType string,
	liveSQL string,
	_ *mocknoise.DeliveredFakes,
) *mysqlLearnedMarkOpenShapeIdx {
	allOpen := mysqlAllOpenTestRecordingsSameShape(mockDb, reqType, liveSQL)
	fieldsByMock := make(map[*models.Mock]map[string][]string, len(allOpen))
	maskedNCByMock := make(map[*models.Mock]*util.NoiseChecker, len(allOpen))
	byFieldVal := make(map[string]map[string][]*models.Mock, 8)
	for _, m := range allOpen {
		if m == nil {
			continue
		}
		f := mysqlClearEntriesByField(extractMySQLClearEntriesFromMock(m))
		fieldsByMock[m] = f
		if nc := mysqlMaskedNoiseChecker(m); nc != nil {
			maskedNCByMock[m] = nc
		}
		for field, vals := range f {
			vm := byFieldVal[field]
			if vm == nil {
				vm = make(map[string][]*models.Mock, len(allOpen))
				byFieldVal[field] = vm
			}
			if len(vals) == 1 {
				vm[vals[0]] = append(vm[vals[0]], m)
				continue
			}
			seenV := make(map[string]struct{}, len(vals))
			for _, v := range vals {
				if _, dup := seenV[v]; dup {
					continue
				}
				seenV[v] = struct{}{}
				vm[v] = append(vm[v], m)
			}
		}
	}
	return &mysqlLearnedMarkOpenShapeIdx{
		mocks:          allOpen,
		fieldsByMock:   fieldsByMock,
		maskedNCByMock: maskedNCByMock,
		byFieldVal:     byFieldVal,
	}
}

func getOrBuildMySQLLearnedMarkOpenIdx(
	mockDb integrations.MockMemDb,
	reqType string,
	liveSQL string,
	fakes *mocknoise.DeliveredFakes,
) *mysqlLearnedMarkOpenShapeIdx {
	viewDb := unwrapMySQLViewMockDb(mockDb)
	if viewDb != nil {
		if rev, ok := integrations.OutsidePoolRevision(viewDb, models.MySQL); ok && rev != 0 && !integrations.KeptGeneration(rev) {
			return buildMySQLLearnedMarkOpenShapeIdx(mockDb, reqType, liveSQL, fakes)
		}
	}
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	epoch, hasEpoch := integrations.StagingEpochOf(rootDb)
	setGen, hasGen := integrations.RecordedSetGenOf(rootDb)
	if (!hasEpoch && !hasGen) || liveSQL == "" {
		return buildMySQLLearnedMarkOpenShapeIdx(mockDb, reqType, liveSQL, fakes)
	}
	liveNorm := sqlStatementIdentity(liveSQL)
	shapeKey := ""
	switch reqType {
	case comStmtExecute:
		shapeKey = "E:" + foldKey(liveNorm)
	case comQuery:
		shapeKey = "Q:" + maskSQLLiteralsIgnoringNull(liveNorm)
	}
	if shapeKey == "" {
		return buildMySQLLearnedMarkOpenShapeIdx(mockDb, reqType, liveSQL, fakes)
	}
	// Key on the open-test view generation (OwnedRecordings changes on every
	// ServeExactTest even when stagingEpoch stays constant), window bounds
	// (for non-exact windowed tests), outside-test state, and delivered-fakes
	// pointer so each test builds its own open-test Rule 2 / Rule 5 index.
	var viewGen uint64
	var hasView bool
	if ol, ok := mockDb.(integrations.OwnedLister); ok && ol != nil {
		if vg, _, has := ol.OwnedRecordings(); has {
			viewGen, hasView = vg, true
		}
	}
	var winStartNano, winEndNano int64
	if !hasView {
		if wa, ok := mockDb.(interface{ CurrentTestWindow() (time.Time, time.Time) }); ok && wa != nil {
			ws, we := wa.CurrentTestWindow()
			if !ws.IsZero() {
				winStartNano = ws.UnixNano()
			}
			if !we.IsZero() {
				winEndNano = we.UnixNano()
			}
		}
	}
	outside := integrations.IsOutsideTest(mockDb)
	cacheKey := mysqlLearnedMarkOpenCacheKey{
		epoch:           epoch,
		setGen:          setGen,
		viewGen:         viewGen,
		hasView:         hasView,
		winStartNano:    winStartNano,
		winEndNano:      winEndNano,
		outside:         outside,
		beforeFirstTest: outside && isMySQLAtAppStart(mockDb),
		fakes:           fakes,
	}
	v, kept := integrations.Keep(rootDb, mysqlLearnedMarkOpenCacheSlot{}, func() any {
		return &mysqlLearnedMarkOpenCache{}
	})
	if !kept {
		return buildMySQLLearnedMarkOpenShapeIdx(mockDb, reqType, liveSQL, fakes)
	}
	cache, _ := v.(*mysqlLearnedMarkOpenCache)
	if cache == nil {
		return buildMySQLLearnedMarkOpenShapeIdx(mockDb, reqType, liveSQL, fakes)
	}
	cache.mu.RLock()
	if cache.key == cacheKey && cache.byShape != nil {
		if idx := cache.byShape[shapeKey]; idx != nil {
			cache.mu.RUnlock()
			return idx
		}
	}
	cache.mu.RUnlock()

	idx := buildMySQLLearnedMarkOpenShapeIdx(mockDb, reqType, liveSQL, fakes)
	cache.mu.Lock()
	if cache.key != cacheKey || cache.byShape == nil {
		cache.key = cacheKey
		cache.byShape = make(map[string]*mysqlLearnedMarkOpenShapeIdx, 8)
	}
	if len(cache.byShape) >= 256 {
		clear(cache.byShape)
	}
	cache.byShape[shapeKey] = idx
	shouldArm := !cache.armed
	if shouldArm {
		cache.armed = true
	}
	cache.mu.Unlock()
	if shouldArm {
		integrations.WhenRestaged(rootDb, mysqlLearnedMarkOpenCacheSlot{}, func() {
			cache.mu.Lock()
			cache.byShape = nil
			cache.key = mysqlLearnedMarkOpenCacheKey{}
			cache.armed = false
			cache.mu.Unlock()
		})
	}
	return idx
}

func mysqlClearEntriesByField(entries []integrations.ClearIDEntry) map[string][]string {
	if len(entries) == 0 {
		return nil
	}
	out := make(map[string][]string, len(entries))
	for _, e := range entries {
		if e.Field == "" {
			continue
		}
		out[e.Field] = append(out[e.Field], e.Value)
	}
	return out
}

func (c *mysqlLearnedMarkContext) fieldsOf(m *models.Mock) map[string][]string {
	if m == nil {
		return nil
	}
	if c.openIdx != nil {
		if f, ok := c.openIdx.fieldsByMock[m]; ok {
			return f
		}
	}
	if c.lastExtraMock == m {
		return c.lastExtraFields
	}
	f := mysqlClearEntriesByField(extractMySQLClearEntriesFromMock(m))
	c.lastExtraMock = m
	c.lastExtraFields = f
	return f
}

// mysqlAllOpenTestRecordingsSameShape gathers all recordings of the open test
// (both unused and already spent) on the same MySQL statement shape so Rule 2
// always sees spent own recordings (for example A, A, extra-A, marked-B).
func mysqlAllOpenTestRecordingsSameShape(
	db integrations.MockMemDb,
	reqType string,
	liveSQL string,
) []*models.Mock {
	if db == nil {
		return nil
	}
	liveNorm := ""
	if liveSQL != "" {
		liveNorm = sqlStatementIdentity(liveSQL)
	}
	liveFold := ""
	liveQueryMask := ""
	switch reqType {
	case comStmtExecute:
		liveFold = foldKey(liveNorm)
	case comQuery:
		if liveNorm != "" {
			liveQueryMask = maskSQLLiteralsIgnoringNull(liveNorm)
		}
	}

	var out []*models.Mock
	seenPtr := make(map[*models.Mock]struct{}, 16)
	seenName := make(map[string]struct{}, 16)
	addSlice := func(ms []*models.Mock) {
		for _, m := range ms {
			if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) == 0 {
				continue
			}
			if _, dup := seenPtr[m]; dup {
				continue
			}
			if m.Name != "" {
				if _, dup := seenName[m.Name]; dup {
					continue
				}
			}
			r0 := &m.Spec.MySQLRequests[0]
			if r0.Header == nil || r0.Header.Type != reqType {
				continue
			}
			switch reqType {
			case comStmtExecute:
				if liveFold != "" {
					if q := r0.StoredQuery(); q != "" && foldKey(sqlStatementIdentity(q)) != liveFold {
						continue
					}
				}
			case comQuery:
				if liveQueryMask != "" {
					qp, _ := r0.Message.(*mysql.QueryPacket)
					if qp == nil || maskSQLLiteralsIgnoringNull(sqlStatementIdentity(qp.Query)) != liveQueryMask {
						continue
					}
				}
			}
			seenPtr[m] = struct{}{}
			if m.Name != "" {
				seenName[m.Name] = struct{}{}
			}
			out = append(out, m)
		}
	}
	if ol, ok := db.(integrations.OwnedLister); ok && ol != nil {
		if _, owned, has := ol.OwnedRecordings(); has && len(owned) > 0 {
			addSlice(owned)
		}
	}
	if consumed, ok := integrations.ConsumedInCallView(db); ok && len(consumed) > 0 {
		addSlice(consumed)
	}
	if rp, ok := db.(integrations.RunPlacer); ok && rp != nil {
		addSlice(rp.OpenTestRecordings())
	}
	return out
}

// mysqlNoiseKeyToClearField maps a MySQL ReqBodyNoise / userBodyNoise path to
// the canonical ClearIDEntry field name emitted by
// extractMySQLClearEntriesFromMock ("body.parameters.<N>.value" for
// COM_STMT_EXECUTE, "body.query.literals.<N>" for COM_QUERY).
func mysqlNoiseKeyToClearField(reqType, key string) (string, bool) {
	k := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(key)), "body.")
	switch reqType {
	case comStmtExecute:
		if !strings.HasPrefix(k, "parameters.") {
			return "", false
		}
		rest := strings.TrimPrefix(k, "parameters.")
		dot := strings.IndexByte(rest, '.')
		idxStr := rest
		tail := ""
		if dot >= 0 {
			idxStr = rest[:dot]
			tail = rest[dot+1:]
		}
		idx, err := strconv.Atoi(idxStr)
		if err != nil || idx < 0 {
			return "", false
		}
		if tail != "" && tail != "value" && !strings.HasPrefix(tail, "value.") {
			return "", false
		}
		return fmt.Sprintf("body.parameters.%d.value", idx), true
	case comQuery:
		if !strings.HasPrefix(k, "query.literals.") {
			return "", false
		}
		rest := strings.TrimPrefix(k, "query.literals.")
		idxStr := rest
		if dot := strings.IndexByte(rest, '.'); dot >= 0 {
			idxStr = rest[:dot]
		}
		idx, err := strconv.Atoi(idxStr)
		if err != nil || idx < 0 {
			return "", false
		}
		return fmt.Sprintf("body.query.literals.%d", idx), true
	default:
		return "", false
	}
}

func mysqlNoiseKeyIsWholeContainer(reqType, key string) bool {
	k := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(key)), "body.")
	switch reqType {
	case comStmtExecute:
		return k == "parameters"
	case comQuery:
		return k == "query" || k == "query.literals"
	default:
		return false
	}
}

func mysqlUserNoiseCoversKey(userBodyNoise map[string][]string, key string) bool {
	if len(userBodyNoise) == 0 || key == "" {
		return false
	}
	low := strings.ToLower(strings.TrimSpace(key))
	bare := strings.TrimPrefix(low, "body.")
	if _, ok := userBodyNoise[low]; ok {
		return true
	}
	if _, ok := userBodyNoise[bare]; ok {
		return true
	}
	if _, ok := userBodyNoise["body."+bare]; ok {
		return true
	}
	return false
}

func mysqlUserNoiseCoversClearField(userBodyNoise map[string][]string, reqType, clearField string) bool {
	if len(userBodyNoise) == 0 || clearField == "" {
		return false
	}
	if reqType == comStmtExecute {
		var idx string
		switch {
		case strings.HasPrefix(clearField, "param."):
			idx = strings.TrimPrefix(clearField, "param.")
		case strings.HasPrefix(clearField, "body.parameters."):
			rest := strings.TrimPrefix(clearField, "body.parameters.")
			if dot := strings.IndexByte(rest, '.'); dot > 0 {
				idx = rest[:dot]
			} else {
				idx = rest
			}
		}
		if idx != "" {
			return mysqlUserNoiseCoversKey(userBodyNoise, "parameters."+idx+".value") ||
				mysqlUserNoiseCoversKey(userBodyNoise, "parameters."+idx)
		}
	}
	if reqType == comQuery {
		var idx string
		switch {
		case strings.HasPrefix(clearField, "lit."):
			idx = strings.TrimPrefix(clearField, "lit.")
		case strings.HasPrefix(clearField, "body.query.literals."):
			rest := strings.TrimPrefix(clearField, "body.query.literals.")
			if dot := strings.IndexByte(rest, '.'); dot > 0 {
				idx = rest[:dot]
			} else {
				idx = rest
			}
		}
		if idx != "" {
			return mysqlUserNoiseCoversKey(userBodyNoise, "query.literals."+idx) ||
				mysqlUserNoiseCoversKey(userBodyNoise, "query")
		}
	}
	return false
}

func mysqlStringSliceEqualBag(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	if len(a) == 1 {
		return a[0] == b[0]
	}
	counts := make(map[string]int, len(a))
	for _, s := range a {
		counts[s]++
	}
	for _, s := range b {
		n := counts[s]
		if n == 0 {
			return false
		}
		if n == 1 {
			delete(counts, s)
		} else {
			counts[s] = n - 1
		}
	}
	return len(counts) == 0
}

func mysqlValsMaskedOrObfuscated(vals []string, fakes *mocknoise.DeliveredFakes, mockNC *util.NoiseChecker) bool {
	if len(vals) == 0 {
		return false
	}
	if (fakes == nil || !fakes.HasAny()) && mockNC == nil {
		return false
	}
	for _, v := range vals {
		if v == "" {
			continue
		}
		covered := false
		if fakes != nil && fakes.HasAny() && (fakes.ContainsLiveFake(v) || fakes.IsDerivedFromLiveFake(v)) {
			covered = true
		}
		if !covered && mockNC != nil && mockNC.IsNoisy(v) {
			covered = true
		}
		if !covered {
			return false
		}
	}
	return true
}

func mysqlRecValsPlaceMasked(m *models.Mock, field string, recVals []string) bool {
	if m == nil || len(recVals) == 0 {
		return false
	}
	saw := false
	for _, rv := range recVals {
		if rv == "" {
			continue
		}
		saw = true
		if !mysqlRequestPlaceIsMasked(m, field, rv) {
			return false
		}
	}
	return saw
}

func mysqlDiffClearFields(
	m *models.Mock,
	liveByField map[string][]string,
	recByField map[string][]string,
	fakes *mocknoise.DeliveredFakes,
	reqType string,
	userBodyNoise map[string][]string,
	mockNC *util.NoiseChecker,
) []string {
	var diffs []string
	for field, liveVals := range liveByField {
		recVals := recByField[field]
		if mysqlStringSliceEqualBag(liveVals, recVals) {
			continue
		}
		if mysqlUserNoiseCoversClearField(userBodyNoise, reqType, field) {
			continue
		}
		if mysqlValsMaskedOrObfuscated(liveVals, fakes, mockNC) {
			continue
		}
		if mysqlValsMaskedOrObfuscated(recVals, nil, mockNC) || mysqlRecValsPlaceMasked(m, field, recVals) {
			continue
		}
		diffs = append(diffs, field)
	}
	for field, recVals := range recByField {
		if _, present := liveByField[field]; present {
			continue
		}
		if len(recVals) == 0 {
			continue
		}
		if mysqlUserNoiseCoversClearField(userBodyNoise, reqType, field) {
			continue
		}
		if mysqlValsMaskedOrObfuscated(recVals, nil, mockNC) || mysqlRecValsPlaceMasked(m, field, recVals) {
			continue
		}
		diffs = append(diffs, field)
	}
	sort.Strings(diffs)
	return diffs
}

func mysqlStrictSortedSubset(a, b []string) bool {
	if len(a) >= len(b) {
		return false
	}
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] == b[j]:
			i++
			j++
		case a[i] > b[j]:
			j++
		default:
			return false
		}
	}
	return i == len(a)
}

// filterLearnedNoise strips from learned (m.Spec.ReqBodyNoise merged with
// sibling shape noise) any learned-mark key forbidden by Rules 1, 2, or 5 on
// candidate m for this live call. User-configured noise in userBodyNoise is
// never altered.
func (c *mysqlLearnedMarkContext) filterLearnedNoise(m *models.Mock, learned map[string][]string) map[string][]string {
	if c == nil || m == nil || len(learned) == 0 {
		return learned
	}
	recByField := c.fieldsOf(m)
	if len(recByField) == 0 && len(c.liveByField) == 0 {
		return learned
	}

	mockNC := mysqlMaskedNoiseChecker(m)

	var candDiffFields []string
	candDiffReady := false
	getCandDiffs := func() []string {
		if !candDiffReady {
			candDiffReady = true
			candDiffFields = mysqlDiffClearFields(m, c.liveByField, recByField, c.fakes, c.reqType, c.userBodyNoise, mockNC)
		}
		return candDiffFields
	}

	fieldBlocked := func(field, key string) bool {
		liveVals := c.liveByField[field]
		recVals := recByField[field]
		rule5Field := field
		if sub := mysqlJSONLeafSubpath(key); sub != "" {
			rule5Field = key
			liveVals = extractMySQLJSONLeafStrings(liveVals, sub)
			recVals = extractMySQLJSONLeafStrings(recVals, sub)
		}
		if mysqlStringSliceEqualBag(liveVals, recVals) {
			return false
		}
		// User-configured noise in keploy.yml / console is never restricted.
		if mysqlUserNoiseCoversClearField(c.userBodyNoise, c.reqType, field) {
			return false
		}
		// Rule 3: delivered/derived fakes, secret-only masked places, and
		// PII-masked places (via shared RequestPlaceMatcher) stay untouched
		// across both open tests and pauses.
		if mysqlValsMaskedOrObfuscated(liveVals, c.fakes, nil) {
			return false
		}
		if mysqlValsMaskedOrObfuscated(liveVals, nil, mockNC) ||
			mysqlValsMaskedOrObfuscated(recVals, nil, mockNC) {
			return false
		}
		for _, rv := range recVals {
			if mysqlRequestPlaceIsMasked(m, field, rv) {
				return false
			}
		}

		recSample := ""
		if len(recVals) > 0 {
			recSample = recVals[0]
		}
		// Rule 5 & Rule 6 (and shared open-test origin/value rules): decided
		// centrally inside shared rule5.RefusesField. openIdx pre-warms rule5's
		// maps before publication so direct calls here are O(1) and race-free
		// with 100% parity against an uncached lookup.
		for _, lv := range liveVals {
			if recSample != "" && lv == recSample {
				continue
			}
			if c.rule5.RefusesField(m, rule5Field, recSample, lv) {
				return true
			}
			// Step 1 short-word inbound check on the resolved SQL column name:
			// LearnedMarkRule5Lookup receives positional field keys
			// ("body.parameters.<N>.value" / "body.query.literals.<N>"), so
			// short inbound tokens (<6 chars) indexed under the SQL column name
			// (e.g. region="ap") are checked here as well so Step 1 stays
			// active even on stamped auto-learned marks.
			if !integrations.IsOutsideTest(c.mockDb) && c.liveSQL != "" {
				if inKS, unread := integrations.InboundOriginOf(c.mockDb); unread {
					return true
				} else if inKS != nil {
					fnames := extractSQLValueFieldNames(c.liveSQL)
					if colName, _ := resolveMySQLDynamicField(field, fnames, nil); colName != "" {
						if inKS.HasInboundFieldValue(colName, lv) || (recSample != "" && inKS.HasInboundFieldValue(colName, recSample)) {
							return true
						}
					}
				}
			}
		}
		if len(liveVals) == 0 && recSample != "" {
			if c.rule5.RefusesField(m, rule5Field, recSample, "") {
				return true
			}
		}

		// Rule 1 & Rule 2: if ANY recording of the open test (unused or spent)
		// equals live without relying on a learned mark (len(otherDiffs)==0),
		// OR matches live literally on a non-exempt field with a strict subset
		// of m's differing clear fields, m may not use a learned mark on field.
		// Recordings belonging to other tests never block the open test's own
		// marked recording.
		var candidates []*models.Mock
		if c.openIdx != nil {
			if len(liveVals) > 0 {
				if vm := c.openIdx.byFieldVal[field]; vm != nil {
					candidates = vm[liveVals[0]]
				}
			} else {
				candidates = c.openIdx.mocks
			}
		}
		fieldExempt := true
		for _, lv := range liveVals {
			if recSample != "" && lv == recSample {
				continue
			}
			if !integrations.IsLearnedMarkRule5Exempt(
				field, recSample, lv, c.fakes, nil, m.Spec.ReqTimestampMock,
				integrations.AppClockNow(c.mockDb, time.Now()),
				integrations.MockReplaySession(c.mockDb), nil,
			) {
				fieldExempt = false
				break
			}
		}
		if len(liveVals) == 0 && recSample != "" {
			fieldExempt = false
		}
		if !fieldExempt && c.hasWholeSetExactMatch() {
			return true
		}
		if len(candidates) == 0 {
			return false
		}
		mDiffs := getCandDiffs()
		for _, other := range candidates {
			if other == nil || other == m {
				continue
			}
			otherFields := c.fieldsOf(other)
			if !mysqlStringSliceEqualBag(liveVals, otherFields[field]) {
				continue
			}
			var otherNC *util.NoiseChecker
			if c.openIdx != nil {
				otherNC = c.openIdx.maskedNCByMock[other]
			} else {
				otherNC = mysqlMaskedNoiseChecker(other)
			}
			otherDiffs := mysqlDiffClearFields(other, c.liveByField, otherFields, c.fakes, c.reqType, c.userBodyNoise, otherNC)
			if len(otherDiffs) == 0 {
				return true
			}
			if !fieldExempt && mysqlStrictSortedSubset(otherDiffs, mDiffs) {
				return true
			}
		}
		return false
	}

	var out map[string][]string
	droppedAny := false
	for key := range learned {
		if mysqlUserNoiseCoversKey(c.userBodyNoise, key) {
			continue
		}
		blocked := false
		if field, ok := mysqlNoiseKeyToClearField(c.reqType, key); ok {
			blocked = fieldBlocked(field, key)
		} else if mysqlNoiseKeyIsWholeContainer(c.reqType, key) {
			for _, df := range getCandDiffs() {
				if fieldBlocked(df, key) {
					blocked = true
					break
				}
			}
		}

		if blocked {
			if !droppedAny {
				droppedAny = true
				out = make(map[string][]string, len(learned)-1)
				for k2, v2 := range learned {
					if k2 != key {
						out[k2] = v2
					}
				}
			} else {
				delete(out, key)
			}
		}
	}
	if !droppedAny {
		return learned
	}
	return out
}

// mysqlOpenTestHasLearnedMarkOnShape reports whether any recording of the
// currently open test on the same MySQL statement shape carries a learned
// ReqBodyNoise mark.
func mysqlOpenTestHasLearnedMarkOnShape(
	mockDb integrations.MockMemDb,
	reqType string,
	liveSQL string,
) bool {
	for _, m := range mysqlAllOpenTestRecordingsSameShape(mockDb, reqType, liveSQL) {
		if m != nil && len(m.Spec.ReqBodyNoise) > 0 {
			return true
		}
	}
	return false
}

// blocksMarkedPath reports whether path (e.g. "body.parameters.0.value" or
// "body.query.literals.0") carries a learned ReqBodyNoise mark on m (or its
// sibling shape noise) that Rules 1, 2, 5, or 6 explicitly refused for this
// live call, so VerdictUnclear unique-fit cannot bypass the learned-mark rule.
func (c *mysqlLearnedMarkContext) blocksMarkedPath(
	m *models.Mock,
	shapeNoise map[string][]string,
	path string,
) bool {
	if c == nil || m == nil || path == "" {
		return false
	}
	if mysqlUserNoiseCoversKey(c.userBodyNoise, path) {
		return false
	}
	field, ok := mysqlNoiseKeyToClearField(c.reqType, path)
	if !ok {
		return false
	}
	if mysqlUserNoiseCoversClearField(c.userBodyNoise, c.reqType, field) {
		return false
	}
	matchedKey := ""
	findKey := func(nm map[string][]string) {
		if _, okExact := nm[path]; okExact && !mysqlUserNoiseCoversKey(c.userBodyNoise, path) {
			matchedKey = path
			return
		}
		for k := range nm {
			if mysqlUserNoiseCoversKey(c.userBodyNoise, k) {
				continue
			}
			if kf, kOK := mysqlNoiseKeyToClearField(c.reqType, k); kOK && kf == field {
				matchedKey = k
				return
			}
			if mysqlNoiseKeyIsWholeContainer(c.reqType, k) {
				matchedKey = k
				return
			}
		}
	}
	findKey(m.Spec.ReqBodyNoise)
	if matchedKey == "" && len(shapeNoise) > 0 {
		findKey(shapeNoise)
	}
	if matchedKey == "" {
		return false
	}
	single := map[string][]string{matchedKey: nil}
	filtered := c.filterLearnedNoise(m, single)
	return len(filtered) == 0
}

// blocksUnmarkedUnclearPath asks the shared open-test rule (RefusesField) on
// an unmarked VerdictUnclear value inside an open test (never outside a test
// and never overriding userBodyNoise or masked/derived-fake places).
func (c *mysqlLearnedMarkContext) blocksUnmarkedUnclearPath(
	m *models.Mock,
	path string,
	recVal, liveVal string,
) bool {
	if c == nil || m == nil || path == "" || recVal == liveVal || c.rule5 == nil {
		return false
	}
	if integrations.IsOutsideTest(c.mockDb) {
		return false
	}
	if mysqlUserNoiseCoversKey(c.userBodyNoise, path) {
		return false
	}
	field, ok := mysqlNoiseKeyToClearField(c.reqType, path)
	if !ok {
		return false
	}
	if mysqlUserNoiseCoversClearField(c.userBodyNoise, c.reqType, field) {
		return false
	}
	if mysqlValsMaskedOrObfuscated([]string{liveVal}, c.fakes, nil) {
		return false
	}
	mockNC := mysqlMaskedNoiseChecker(m)
	if mysqlValsMaskedOrObfuscated([]string{liveVal}, nil, mockNC) ||
		(mockNC != nil && recVal != "" && (mockNC.IsNoisy(recVal) || mockNC.IsNoisyWithin(recVal))) ||
		mysqlRequestPlaceIsMasked(m, field, recVal) {
		return false
	}
	if isMySQLWHOPrefixedIDValue(recVal) || isMySQLWHOPrefixedIDValue(liveVal) {
		return true
	}
	return c.rule5.RefusesField(m, field, recVal, liveVal)
}

// mysqlLearnedMarkBlocksOutsideSlot reports whether a learned ReqBodyNoise mark
// at slotIdx on outside/pause recording m is refused by Rule 5 (repeating
// multi-distinct non-exempt field across the whole set) when not covered by
// userBodyNoise or request-side masking / delivered fakes. Uses the exact same
// shared ClearIDEntry reader (extractMySQLClearEntriesFromMock) as
// masked_shape_fallback_mysql.go and newMySQLLearnedMarkContext.
func mysqlLearnedMarkBlocksOutsideSlot(
	mockDb integrations.MockMemDb,
	m *models.Mock,
	isQuery bool,
	slotIdx int,
	recVal, liveVal string,
	userBodyNoise map[string][]string,
) bool {
	if mockDb == nil || m == nil || slotIdx < 0 || recVal == liveVal || !mysqlExactMatching(mockDb) {
		return false
	}
	reqType := comStmtExecute
	field := fmt.Sprintf("body.parameters.%d.value", slotIdx)
	if isQuery {
		reqType = comQuery
		field = fmt.Sprintf("body.query.literals.%d", slotIdx)
	}
	if mysqlUserNoiseCoversClearField(userBodyNoise, reqType, field) {
		return false
	}
	fakes := integrations.DeliveredPIIMaskedFakes(mockDb)
	mockNC := mysqlMaskedNoiseChecker(m)
	if mysqlValsMaskedOrObfuscated([]string{liveVal}, fakes, mockNC) {
		return false
	}
	if mockNC != nil && recVal != "" && (mockNC.IsNoisy(recVal) || mockNC.IsNoisyWithin(recVal)) {
		return false
	}
	if mysqlRequestPlaceIsMasked(m, field, recVal) {
		return false
	}
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	var fallbackMocks []*models.Mock
	if _, hasGen := integrations.RecordedSetGenOf(rootDb); !hasGen {
		if f, err := rootDb.GetPerTestMocksInWindow(); err == nil {
			fallbackMocks = append(fallbackMocks, f...)
		}
		if st, err := rootDb.GetStartupMocks(); err == nil {
			fallbackMocks = append(fallbackMocks, st...)
		}
		if ss, err := rootDb.GetSessionScopedMocks(); err == nil {
			fallbackMocks = append(fallbackMocks, ss...)
		}
	}
	rpm := mocknoise.NewRequestPlaceMatcher(m)
	var isMaskedPlace func(string) bool
	if rpm != nil && rpm.HasRequestMask() {
		isMaskedPlace = func(f string) bool {
			return mysqlRequestPlaceIsMasked(m, f, recVal)
		}
	}
	rule5 := integrations.NewLearnedMarkRule5Lookup(
		rootDb, models.MySQL, fallbackMocks, extractMySQLClearEntriesFromMock, fakes, isMaskedPlace,
	)
	if liveVal != "" {
		rule5.SetLiveEntries([]integrations.ClearIDEntry{{Field: field, Value: liveVal}})
	}
	return rule5.RefusesField(m, field, recVal, liveVal)
}

// mysqlOutsideSlotMarkedAllowed reports whether slotIdx on outside/pause
// recording m may be excused by user noise, request-side masking, or a learned
// ReqBodyNoise mark that Rule 5 does not refuse.
func mysqlOutsideSlotMarkedAllowed(
	mockDb integrations.MockMemDb,
	m *models.Mock,
	isQuery bool,
	slotIdx int,
	recVal, liveVal string,
	userBodyNoise map[string][]string,
) bool {
	reqType := comStmtExecute
	field := fmt.Sprintf("body.parameters.%d.value", slotIdx)
	if isQuery {
		reqType = comQuery
		field = fmt.Sprintf("body.query.literals.%d", slotIdx)
	}
	if mysqlUserNoiseCoversClearField(userBodyNoise, reqType, field) {
		return true
	}
	if !mysqlMockSlotMarkedNoiseWithVal(m, isQuery, slotIdx, recVal, liveVal) {
		return false
	}
	return !mysqlLearnedMarkBlocksOutsideSlot(mockDb, m, isQuery, slotIdx, recVal, liveVal, userBodyNoise)
}
