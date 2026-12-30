package replayer

import (
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

const (
	maxMySQLGiantExactBuckets   = 64
	mysqlGiantExactChunkSize    = 64
	mysqlGiantExactCompactAfter = 256
)

var (
	mysqlGiantExactBypassForTest atomic.Bool
	mysqlGiantExactServedCount   atomic.Int64
	mysqlGiantExactStreamCalls   atomic.Int64
	mysqlGiantExactDecodedMocks  atomic.Int64
	mysqlGiantExactLastBail      atomic.Value
)

// SetMySQLGiantExactBypassForTest toggles the MySQL giant exact bucket fast
// path off/on for parity tests comparing fast-path vs full-walk results.
func SetMySQLGiantExactBypassForTest(bypass bool) {
	mysqlGiantExactBypassForTest.Store(bypass)
}

// MySQLGiantExactStatsForTest returns monotonic (served, streamCalls, decodedMocks, lastBail)
// counters for the MySQL giant exact bucket fast path.
func MySQLGiantExactStatsForTest() (served, streamCalls, decodedMocks int64, lastBail string) {
	v, _ := mysqlGiantExactLastBail.Load().(string)
	return mysqlGiantExactServedCount.Load(), mysqlGiantExactStreamCalls.Load(), mysqlGiantExactDecodedMocks.Load(), v
}

func recordMySQLGiantExactBail(reason string) {
	mysqlGiantExactLastBail.Store(reason)
}

type mysqlGiantExactSlot struct{}

type mysqlGiantWindowRewindReader interface {
	WindowRewinds() (uint64, time.Time)
}

type mysqlGiantExactEpoch struct {
	hasSetGen          bool
	setGen             uint64
	hasOutRev          bool
	outRev             uint64
	outside            bool
	exactServing       bool
	hasPause           bool
	curPause           int
	pastFirstTest      bool
	gapsKnown          bool
	outsideWindowIdx   int
	ownGap             int
	otherGap           int
	hasSeq             bool
	seqTest            string
	seqWorkerBand      bool
	cutoffNano         int64
	windowRewinds      uint64
	appStartUnusedOnly bool
}

type mysqlGiantExactKey struct {
	exactWinKey string
	cmdType     string
	rawQuery    string
	liveDB      string
	liveUser    string
	paramKey    string
	liveTxKnown bool
	liveInTx    bool
}

type mysqlGiantExactBucket struct {
	// loadMu serializes on-demand off-heap chunk refills so 200 concurrent
	// equal callers decode at most one copy per recording (never 1 per caller).
	// Store reads run under loadMu; WhenRestaged never does.
	loadMu sync.Mutex

	mu              sync.Mutex
	loaded          []*models.Mock
	loadedNames     map[string]struct{}
	servedNames     map[string]struct{}
	inFlight        map[string]struct{}
	lastPresentRead *models.Mock
	cursor          int
	exhausted       bool
	anyComplex      bool
	hasLastTs       bool
	lastTs          time.Time
}

type mysqlGiantExactStoreState struct {
	mu      sync.Mutex
	armed   bool
	epoch   mysqlGiantExactEpoch
	buckets map[mysqlGiantExactKey]*mysqlGiantExactBucket
}

func (b *mysqlGiantExactBucket) hasLoadedName(name string) bool {
	if b == nil || name == "" {
		return false
	}
	b.mu.Lock()
	_, ok := b.loadedNames[name]
	b.mu.Unlock()
	return ok
}

func (b *mysqlGiantExactBucket) isServedName(name string) bool {
	if b == nil || name == "" {
		return false
	}
	b.mu.Lock()
	_, ok := b.servedNames[name]
	b.mu.Unlock()
	return ok
}

func mysqlGiantExactEpochFor(
	mockDb integrations.MockMemDb,
	outside, exactServing, pastFirstTest, gapsKnown bool,
	outsideWindowIdx, ownGap, otherGap int,
	appStartUnusedOnly bool,
) (mysqlGiantExactEpoch, bool) {
	if mockDb == nil || integrations.CallViewMoved(mockDb) {
		return mysqlGiantExactEpoch{}, false
	}
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	var ep mysqlGiantExactEpoch
	ep.setGen, ep.hasSetGen = integrations.RecordedSetGenOf(rootDb)
	if ep.hasSetGen && (ep.setGen == 0 || !integrations.KeptGeneration(ep.setGen)) {
		return mysqlGiantExactEpoch{}, false
	}
	ep.outRev, ep.hasOutRev = integrations.OutsidePoolStructuralRevision(mockDb, models.MySQL)
	if ep.hasOutRev && (ep.outRev == 0 || !integrations.KeptGeneration(ep.outRev)) {
		return mysqlGiantExactEpoch{}, false
	}
	if !ep.hasSetGen && !ep.hasOutRev {
		return mysqlGiantExactEpoch{}, false
	}
	ep.outside = outside
	ep.exactServing = exactServing
	ep.pastFirstTest = pastFirstTest
	ep.gapsKnown = gapsKnown
	ep.outsideWindowIdx = outsideWindowIdx
	ep.ownGap = ownGap
	ep.otherGap = otherGap
	ep.appStartUnusedOnly = appStartUnusedOnly
	if curPause, _, hasSched := integrations.CurrentPauseIndex(mockDb); hasSched {
		ep.hasPause = true
		ep.curPause = curPause
	}
	if sv, hasSV := integrations.SequenceViewOf(mockDb); hasSV {
		ep.hasSeq = true
		ep.seqTest = sv.Test
		ep.seqWorkerBand = sv.WorkerBand
	}
	if cutoff := integrations.StartupCutoffOf(mockDb); !cutoff.IsZero() {
		ep.cutoffNano = cutoff.UnixNano()
	}
	if wr, ok := rootDb.(mysqlGiantWindowRewindReader); ok {
		ep.windowRewinds, _ = wr.WindowRewinds()
	} else if wr, ok := mockDb.(mysqlGiantWindowRewindReader); ok {
		ep.windowRewinds, _ = wr.WindowRewinds()
	}
	return ep, true
}

func getMySQLGiantExactBucket(
	mockDb integrations.MockMemDb,
	epoch mysqlGiantExactEpoch,
	bkey mysqlGiantExactKey,
) *mysqlGiantExactBucket {
	if mockDb == nil {
		return nil
	}
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	v, kept := integrations.Keep(rootDb, mysqlGiantExactSlot{}, func() any {
		return &mysqlGiantExactStoreState{}
	})
	if !kept {
		return nil
	}
	st, _ := v.(*mysqlGiantExactStoreState)
	if st == nil {
		return nil
	}

	shouldArm := false
	st.mu.Lock()
	if st.epoch != epoch || st.buckets == nil {
		st.epoch = epoch
		st.buckets = make(map[mysqlGiantExactKey]*mysqlGiantExactBucket, 4)
	}
	b := st.buckets[bkey]
	if b == nil {
		if len(st.buckets) >= maxMySQLGiantExactBuckets {
			st.buckets = make(map[mysqlGiantExactKey]*mysqlGiantExactBucket, 4)
		}
		b = &mysqlGiantExactBucket{
			loadedNames: make(map[string]struct{}, mysqlGiantExactChunkSize),
			servedNames: make(map[string]struct{}, mysqlGiantExactChunkSize),
			inFlight:    make(map[string]struct{}, 16),
		}
		st.buckets[bkey] = b
	}
	if !st.armed {
		st.armed = true
		shouldArm = true
	}
	st.mu.Unlock()

	if shouldArm {
		integrations.WhenRestaged(rootDb, mysqlGiantExactSlot{}, func() {
			st.mu.Lock()
			st.armed = false
			st.epoch = mysqlGiantExactEpoch{}
			st.buckets = nil
			st.mu.Unlock()
		})
	}
	return b
}

type mysqlGiantExactArgs struct {
	logger              *zap.Logger
	mockDb              integrations.MockMemDb
	origKeyReader       integrations.SessionKeyReader
	outsideSnap         *mysqlOutsideSnapshot
	outsideCache        *mysqlOutsideCache
	req                 mysql.Request
	decodeCtx           *wire.DecodeContext
	exactWinKey         string
	liveStatement       string
	liveStmtQuery       string
	liveExec            liveExecStatement
	liveExecParams      int
	liveStatementParams int
	liveMasked          string
	outside             bool
	exactServing        bool
	strictExact         bool
	sameStatementOnly   bool
	liveTxKnown         bool
	liveInTx            bool
	pastFirstTest       bool
	gapsKnown           bool
	outsideWindowIdx    int
	ownGap              int
	otherGap            int
	appStartUnusedOnly  bool
	refused             map[*models.Mock]struct{}
	perTestTier         []*models.Mock
	startupTier         []*models.Mock
	resSessionTier      []*models.Mock
	gate                *strictGate
	testsOwn            func(*models.Mock) bool
	isAhead             func(*models.Mock) bool
	txAgrees            func(*models.Mock) bool
	waitsForBound       func(*models.Mock) bool
	skippedAtCmdPhase   func(*models.Mock) bool
	outsideGapEffRank   func(*models.Mock) int
	exactReadPauseRank  func(*models.Mock) int
	compareQuery        func(*models.Mock, int, mysql.PacketBundle, func(mysql.PacketBundle) string) (bool, int, string)
}

func mysqlMockMatchesExactWinKey(m *models.Mock, cmdType, liveStatement, liveExecIdentity string) bool {
	if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) == 0 {
		return false
	}
	r := &m.Spec.MySQLRequests[0]
	if r.Header == nil || r.Header.Type != cmdType {
		return false
	}
	switch cmdType {
	case comQuery:
		qp, ok := r.Message.(*mysql.QueryPacket)
		if !ok || qp == nil {
			return false
		}
		return sqlStatementIdentity(qp.Query) == liveStatement
	case comStmtExecute:
		q := r.StoredQuery()
		if q == "" {
			// Unnamed EXEC requires PREPARE correlation; fail closed.
			return true
		}
		return strings.EqualFold(sqlStatementIdentity(q), liveExecIdentity)
	default:
		return false
	}
}

func mysqlPerTestMayMatchLive(m *models.Mock, cmdType, liveStatement, liveMasked, liveExecIdentity string) bool {
	if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) == 0 {
		return false
	}
	for i := range m.Spec.MySQLRequests {
		r := &m.Spec.MySQLRequests[i]
		if r.Header == nil || r.Header.Type != cmdType {
			continue
		}
		switch cmdType {
		case comQuery:
			qp, ok := r.Message.(*mysql.QueryPacket)
			if !ok || qp == nil {
				return true
			}
			id := sqlStatementIdentity(qp.Query)
			if id == liveStatement {
				return true
			}
			if mysqlMockHasRequestMaskOrNoise(m) && liveMasked != "" && maskSQLLiterals(id) == liveMasked {
				return true
			}
		case comStmtExecute:
			q := r.StoredQuery()
			if q == "" || strings.EqualFold(sqlStatementIdentity(q), liveExecIdentity) {
				return true
			}
			if mysqlMockHasRequestMaskOrNoise(m) {
				return true
			}
		}
	}
	return false
}

// tryMySQLGiantExactPick serves an exact COM_QUERY or COM_STMT_EXECUTE match
// from a deferred giant off-heap cohort (>4,096 equal recordings) using a
// single-flight shared chunk bucket (chunkSize=64) on the exact window key
// alone. Across 200 concurrent equal callers, each off-heap recording is
// decoded at most once (total <= 1 pass) with bounded heap.
//
// Fail-closed: on any resident unused match, per-test own candidate, noise,
// auth mismatch, out-of-order timestamp, non-best outside gap rank, or
// exhausted unused cohort, returns picked=false so the caller runs the
// full walk unchanged.
func tryMySQLGiantExactPick(a mysqlGiantExactArgs) (pickMock *models.Mock, pickResp *mysql.Response, release func(committed bool), picked bool) {
	if mysqlGiantExactBypassForTest.Load() || a.mockDb == nil || a.exactWinKey == "" {
		return nil, nil, nil, false
	}
	cmdType := a.req.Header.Type
	var execParamKey string
	var liveSQL string
	var rawQuery string
	switch cmdType {
	case comQuery:
		qp, ok := a.req.Message.(*mysql.QueryPacket)
		if !ok || qp == nil || readsLegacy(qp) || a.liveStatement == "" {
			return nil, nil, nil, false
		}
		liveSQL = a.liveStatement
		rawQuery = qp.Query
	case comStmtExecute:
		ep, ok := a.req.Message.(*mysql.StmtExecutePacket)
		if !ok || ep == nil || legacyRecorded(ep) || a.liveExec.identity == "" || mysqlExecAllRecordedParamsNull(ep) {
			return nil, nil, nil, false
		}
		stmtFold := foldKey(a.liveExec.identity)
		pk, pkOK := executeParamKey(stmtFold, executeOwnParameters(ep, a.liveExecParams))
		if !pkOK || pk == "" {
			return nil, nil, nil, false
		}
		execParamKey = pk
		liveSQL = a.liveStmtQuery
		rawQuery = a.liveStmtQuery
	default:
		return nil, nil, nil, false
	}

	if sv, hasSV := integrations.SequenceViewOf(a.mockDb); hasSV && sv.WorkerBand {
		return nil, nil, nil, false
	}
	isReadCmd := !mysqlCommandIsWrite(a.req, a.decodeCtx)

	epoch, okEp := mysqlGiantExactEpochFor(
		a.mockDb,
		a.outside,
		a.exactServing,
		a.pastFirstTest,
		a.gapsKnown,
		a.outsideWindowIdx,
		a.ownGap,
		a.otherGap,
		a.appStartUnusedOnly,
	)
	if !okEp {
		return nil, nil, nil, false
	}

	liveDB, liveUser := mysqlLiveDBAndUser(a.decodeCtx)
	bkey := mysqlGiantExactKey{
		exactWinKey: a.exactWinKey,
		cmdType:     cmdType,
		rawQuery:    rawQuery,
		liveDB:      strings.ToLower(strings.TrimSpace(liveDB)),
		liveUser:    strings.ToLower(strings.TrimSpace(liveUser)),
		paramKey:    execParamKey,
		liveTxKnown: a.liveTxKnown,
		liveInTx:    a.liveInTx,
	}
	b := getMySQLGiantExactBucket(a.mockDb, epoch, bkey)
	if b == nil {
		return nil, nil, nil, false
	}

	sg, hasSG := a.mockDb.(integrations.StagingGenerations)
	sr, hasSR := a.mockDb.(integrations.SpentReader)
	isUsedName := func(name string) bool {
		if name == "" {
			return false
		}
		if hasSG && sg.MockSpent(name) {
			return true
		}
		if a.outside {
			if isMySQLOutsideUsedByEitherLedger(a.mockDb, name) {
				return true
			}
			if a.appStartUnusedOnly && (isMySQLMockServedInReplay(a.mockDb, name) || mysqlStoreOutsideUsed(a.mockDb, name)) {
				return true
			}
			return false
		}
		return mysqlOutsideSnapshotUsed(a.mockDb, name) || isMySQLOutsideMockUsed(a.mockDb, name)
	}
	isUsedMock := func(m *models.Mock) bool {
		if m == nil {
			return true
		}
		if hasSR && sr.Spent(m) {
			return true
		}
		return isUsedName(m.Name)
	}

	isRefused := func(m *models.Mock) bool {
		if len(a.refused) == 0 || m == nil {
			return false
		}
		if _, hit := a.refused[m]; hit {
			return true
		}
		if m.Name != "" {
			for rm := range a.refused {
				if rm != nil && rm.Name == m.Name {
					return true
				}
			}
		}
		return false
	}

	// Never bypass an unused resident exact match in startupTier or resSessionTier.
	// Mocks already loaded by this bucket (inFlight or served) or marked used/spent
	// were admitted by AdmitWindowMock and are ignored.
	checkResidentUnusedExact := func(mk *models.Mock) bool {
		if mk == nil || a.skippedAtCmdPhase(mk) {
			return false
		}
		if isUsedMock(mk) || b.hasLoadedName(mk.Name) || b.isServedName(mk.Name) {
			return false
		}
		return mysqlMockMatchesExactWinKey(mk, cmdType, a.liveStatement, a.liveExec.identity)
	}

	// Never bypass an open test's own recording (exact or noise-masked).
	for _, mk := range a.perTestTier {
		if mk == nil || a.skippedAtCmdPhase(mk) {
			continue
		}
		if a.testsOwn(mk) {
			if mysqlPerTestMayMatchLive(mk, cmdType, a.liveStatement, a.liveMasked, a.liveExec.identity) {
				recordMySQLGiantExactBail("perTestTier:own:" + mk.Name)
				return nil, nil, nil, false
			}
		} else if checkResidentUnusedExact(mk) {
			recordMySQLGiantExactBail("perTestTier:unowned:" + mk.Name)
			return nil, nil, nil, false
		}
	}
	for _, mk := range a.startupTier {
		if checkResidentUnusedExact(mk) {
			recordMySQLGiantExactBail("startupTier:" + mk.Name)
			return nil, nil, nil, false
		}
	}
	if len(a.resSessionTier) <= 512 {
		for _, mk := range a.resSessionTier {
			if checkResidentUnusedExact(mk) {
				recordMySQLGiantExactBail("resSessionTier:" + mk.Name)
				return nil, nil, nil, false
			}
		}
	} else if a.outside && a.outsideSnap != nil {
		idxKind, idxKey := mysqlOutsideIdxQuery, a.liveStatement
		if cmdType == comStmtExecute {
			idxKind, idxKey = mysqlOutsideIdxExecute, keyExecute+foldKey(a.liveExec.identity)
		}
		singleMock, bucket := a.outsideSnap.lookup(idxKind, idxKey, a.outsideCache)
		if checkResidentUnusedExact(singleMock) {
			recordMySQLGiantExactBail("outsideSnapSingle:" + singleMock.Name)
			return nil, nil, nil, false
		}
		for _, mk := range bucket {
			if checkResidentUnusedExact(mk) {
				recordMySQLGiantExactBail("outsideSnapBucket:" + mk.Name)
				return nil, nil, nil, false
			}
		}
	} else if a.origKeyReader != nil {
		idx, key := queryIndex, queryIndexKey(a.liveStatement)
		if cmdType == comStmtExecute {
			idx, key = executeIndex, keyExecute+foldKey(a.liveExec.identity)
		}
		foundUnused := false
		if err := a.origKeyReader.RangeSessionMocksWithKey(idx, key, func(mk *models.Mock) bool {
			if checkResidentUnusedExact(mk) {
				foundUnused = true
				return false
			}
			return true
		}); err != nil || foundUnused {
			recordMySQLGiantExactBail("origKeyReader")
			return nil, nil, nil, false
		}
	} else {
		recordMySQLGiantExactBail("resSessionTooLarge")
		return nil, nil, nil, false
	}

	checkCandidateEligible := func(m *models.Mock) bool {
		if m == nil || m.Name == "" || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) != 1 || len(m.Spec.MySQLResponses) == 0 {
			return false
		}
		if a.skippedAtCmdPhase(m) || a.isAhead(m) || a.waitsForBound(m) || !a.txAgrees(m) {
			return false
		}
		if a.exactServing && !a.testsOwn(m) && mysqlResponseHasIncompleteExchange(m) {
			return false
		}
		if mysqlMockHasRequestMaskOrNoise(m) {
			return false
		}
		if mysqlExactMatching(a.mockDb) {
			var authField string
			if (!a.outside && a.testsOwn(m)) || (a.outside && !mysqlOutsideWriteBelongsToAnyTest(a.mockDb, m)) {
				authField, _, _ = mysqlOwnAuthRefusalDiffForCall(a.mockDb, m, a.decodeCtx, &a.req, liveSQL)
			} else {
				authField, _, _ = mysqlOtherAuthDiff(a.mockDb, m, a.decodeCtx)
			}
			if authField != "" {
				return false
			}
			if a.outside && mysqlOutsideAuthDiffers(a.mockDb, m, a.decodeCtx) {
				return false
			}
			if mysqlOwnAuthRankForCall(a.mockDb, m, a.req, a.decodeCtx) != 0 {
				return false
			}
		}
		if a.outside {
			rank := a.outsideGapEffRank(m)
			if a.pastFirstTest && a.gapsKnown {
				// Only unused rank 0 (present pause) cannot be outranked by
				// recordings in another pause.
				if rank > 0 {
					return false
				}
			} else if a.gapsKnown {
				if rank > 0 {
					return false
				}
			} else if rank > 2 {
				return false
			}
		} else {
			if a.testsOwn(m) || mysqlOutsideSnapshotUsed(a.mockDb, m.Name) {
				return false
			}
			if a.exactServing && a.exactReadPauseRank != nil && a.exactReadPauseRank(m) != 0 {
				return false
			}
		}

		mockReq := &m.Spec.MySQLRequests[0]
		if mockReq.PacketBundle.Header == nil || mockReq.PacketBundle.Header.Type != cmdType {
			return false
		}
		switch cmdType {
		case comQuery:
			ok, _, _ := a.compareQuery(m, 0, mockReq.PacketBundle, queryPacketText)
			if !ok {
				return false
			}
		case comStmtExecute:
			expMsg, eOk := mockReq.PacketBundle.Message.(*mysql.StmtExecutePacket)
			if !eOk || expMsg == nil || legacyRecorded(expMsg) || mysqlMockAllRecordedParamsNull(m) {
				return false
			}
			expectedQuery := mockReq.StoredQuery()
			if expectedQuery == "" {
				return false
			}
			ok, _, _ := matchStmtExecuteLive(a.logger, mockReq.PacketBundle, a.req.PacketBundle, expectedQuery, a.liveExec, a.liveStatementParams, m.Name, util.NewNoiseChecker(m.Noise))
			if !ok {
				return false
			}
		}
		if !a.gate.allows(m) {
			return false
		}
		if a.strictExact || a.sameStatementOnly {
			if mysqlEqualMockNeedsClockCheck(a.mockDb, a.req, liveSQL, m) {
				return false
			}
		}
		return true
	}

	tryClaimLoaded := func() (*models.Mock, int, bool, bool) {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.anyComplex {
			return nil, -1, false, false
		}
		for b.cursor < len(b.loaded) {
			m := b.loaded[b.cursor]
			if m == nil {
				b.cursor++
				continue
			}
			if _, served := b.servedNames[m.Name]; served {
				if isReadCmd && (b.lastPresentRead == nil || !m.Spec.ReqTimestampMock.Before(b.lastPresentRead.Spec.ReqTimestampMock)) {
					b.lastPresentRead = m
				}
				b.loaded[b.cursor] = nil
				b.cursor++
				continue
			}
			break
		}
		if b.cursor >= mysqlGiantExactCompactAfter && len(b.inFlight) == 0 {
			remaining := len(b.loaded) - b.cursor
			compacted := make([]*models.Mock, remaining)
			copy(compacted, b.loaded[b.cursor:])
			b.loaded = compacted
			b.cursor = 0
		}
		for i := b.cursor; i < len(b.loaded); i++ {
			m := b.loaded[i]
			if m == nil {
				continue
			}
			if _, busy := b.inFlight[m.Name]; busy {
				continue
			}
			if _, served := b.servedNames[m.Name]; served {
				if isReadCmd && (b.lastPresentRead == nil || !m.Spec.ReqTimestampMock.Before(b.lastPresentRead.Spec.ReqTimestampMock)) {
					b.lastPresentRead = m
				}
				b.loaded[i] = nil
				continue
			}
			if isRefused(m) {
				continue
			}
			if isUsedMock(m) {
				if isReadCmd && (b.lastPresentRead == nil || !m.Spec.ReqTimestampMock.Before(b.lastPresentRead.Spec.ReqTimestampMock)) {
					b.lastPresentRead = m
				}
				b.servedNames[m.Name] = struct{}{}
				b.loaded[i] = nil
				continue
			}
			if !a.txAgrees(m) {
				continue
			}
			b.inFlight[m.Name] = struct{}{}
			if isReadCmd && (b.lastPresentRead == nil || !m.Spec.ReqTimestampMock.Before(b.lastPresentRead.Spec.ReqTimestampMock)) {
				b.lastPresentRead = m
			}
			return m, i, false, true
		}
		// Claim and fallback under ONE lock (b.mu): once all present-pause
		// recordings in the bucket are claimed/spent (b.exhausted), repeat
		// the last used present-pause read directly instead of falling back
		// to older pauses.
		if isReadCmd && b.exhausted && b.lastPresentRead != nil && !isRefused(b.lastPresentRead) && a.txAgrees(b.lastPresentRead) {
			return b.lastPresentRead, -1, true, true
		}
		return nil, -1, false, false
	}

	loadOneChunk := func() bool {
		b.loadMu.Lock()
		defer b.loadMu.Unlock()

		b.mu.Lock()
		if b.exhausted || b.anyComplex {
			b.mu.Unlock()
			return false
		}
		for i := b.cursor; i < len(b.loaded); i++ {
			m := b.loaded[i]
			if m == nil {
				continue
			}
			if _, busy := b.inFlight[m.Name]; busy {
				continue
			}
			if _, served := b.servedNames[m.Name]; served {
				continue
			}
			if isRefused(m) {
				continue
			}
			b.mu.Unlock()
			return true
		}
		b.mu.Unlock()

		deferLoadName := func(name string) bool {
			if name == "" {
				return false
			}
			if b.hasLoadedName(name) {
				return true
			}
			return isUsedName(name)
		}

		fresh := make([]*models.Mock, 0, mysqlGiantExactChunkSize)
		seenBatch := make(map[string]struct{}, mysqlGiantExactChunkSize)
		stoppedEarly := false
		mysqlGiantExactStreamCalls.Add(1)
		sErr := integrations.StreamWindowOffHeapCohortPartitioned(
			a.mockDb,
			models.MySQL,
			[]string{a.exactWinKey},
			mysqlGiantExactChunkSize,
			deferLoadName,
			func(chunk []*models.Mock) bool {
				mysqlGiantExactDecodedMocks.Add(int64(len(chunk)))
				for _, m := range chunk {
					if m == nil || m.Name == "" {
						continue
					}
					if b.hasLoadedName(m.Name) {
						continue
					}
					if _, dup := seenBatch[m.Name]; dup {
						continue
					}
					if isUsedMock(m) {
						continue
					}
					seenBatch[m.Name] = struct{}{}
					fresh = append(fresh, m)
					if len(fresh) >= mysqlGiantExactChunkSize {
						stoppedEarly = true
						return false
					}
				}
				return true
			},
			func() bool {
				// Stop before phase 2 (deferred/used mocks); reuse falls back cleanly.
				return false
			},
			nil,
		)
		if sErr != nil {
			return false
		}

		if len(fresh) == 0 {
			b.mu.Lock()
			if !stoppedEarly {
				b.exhausted = true
			}
			b.mu.Unlock()
			return false
		}

		// Validate every decoded candidate outside b.mu.
		complexFound := false
		var prevTs time.Time
		hasPrevTs := false
		b.mu.Lock()
		prevTs = b.lastTs
		hasPrevTs = b.hasLastTs
		b.mu.Unlock()
		for _, m := range fresh {
			if !checkCandidateEligible(m) {
				complexFound = true
				break
			}
			if a.outside && !m.Spec.ReqTimestampMock.IsZero() {
				if hasPrevTs && m.Spec.ReqTimestampMock.Before(prevTs) {
					complexFound = true
					break
				}
				prevTs = m.Spec.ReqTimestampMock
				hasPrevTs = true
			}
		}

		b.mu.Lock()
		if complexFound {
			b.anyComplex = true
			b.mu.Unlock()
			recordMySQLGiantExactBail("complexChunk")
			return false
		}
		for _, m := range fresh {
			b.loadedNames[m.Name] = struct{}{}
			b.loaded = append(b.loaded, m)
		}
		if hasPrevTs {
			b.lastTs = prevTs
			b.hasLastTs = true
		}
		if !stoppedEarly {
			b.exhausted = true
		}
		b.mu.Unlock()
		return true
	}

	if cmdType == comStmtExecute && execParamKey != "" {
		stmtFold := foldKey(a.liveExec.identity)
		rootDb := unwrapMySQLRootMockDb(a.mockDb)
		if rootDb == nil {
			rootDb = a.mockDb
		}
		probeKeys := []string{execParamKey, executeParamSkipKey(stmtFold), keyExecute + "<unnamed>"}
		exactNames := make([]string, 0, 8)
		seenNames := make(map[string]struct{}, 8)
		capped := false
		usedIdx, rerr := integrations.RangeAllRecordedSetByKeys(rootDb, models.MySQL, probeKeys, func(name string, _ func() (*models.Mock, error)) bool {
			if name == "" {
				return true
			}
			if _, dup := seenNames[name]; dup {
				return true
			}
			seenNames[name] = struct{}{}
			if len(exactNames) >= mysqlGiantExactChunkSize {
				capped = true
				return false
			}
			exactNames = append(exactNames, name)
			return true
		})
		if rerr == nil && usedIdx && !capped {
			if len(exactNames) == 0 {
				return nil, nil, nil, false
			}
			allSupported := true
			for _, name := range exactNames {
				if isUsedName(name) || b.isServedName(name) {
					continue
				}
				m, supported, herr := integrations.LoadWindowMockByName(a.mockDb, models.MySQL, name)
				if !supported || herr != nil {
					allSupported = false
					break
				}
				if m == nil || isRefused(m) || isUsedMock(m) || !checkCandidateEligible(m) {
					continue
				}
				mName := m.Name
				b.mu.Lock()
				if _, busy := b.inFlight[mName]; busy {
					b.mu.Unlock()
					continue
				}
				if _, served := b.servedNames[mName]; served {
					b.mu.Unlock()
					continue
				}
				b.inFlight[mName] = struct{}{}
				b.mu.Unlock()
				mysqlGiantExactServedCount.Add(1)
				rel := func(committed bool) {
					b.mu.Lock()
					delete(b.inFlight, mName)
					if committed || isUsedName(mName) {
						b.servedNames[mName] = struct{}{}
					}
					b.mu.Unlock()
				}
				return m, &m.Spec.MySQLResponses[0], rel, true
			}
			if allSupported {
				if isReadCmd {
					var lastUsedRead *models.Mock
					for _, name := range exactNames {
						m, supported, herr := integrations.LoadWindowMockByName(a.mockDb, models.MySQL, name)
						if !supported || herr != nil || m == nil || isRefused(m) || !checkCandidateEligible(m) {
							continue
						}
						if lastUsedRead == nil || !m.Spec.ReqTimestampMock.Before(lastUsedRead.Spec.ReqTimestampMock) {
							lastUsedRead = m
						}
					}
					if lastUsedRead != nil {
						mysqlGiantExactServedCount.Add(1)
						return lastUsedRead, &lastUsedRead.Spec.MySQLResponses[0], nil, true
					}
				}
				return nil, nil, nil, false
			}
		}
	}

	for attempt := 0; attempt < 16; attempt++ {
		if m, _, repeat, ok := tryClaimLoaded(); ok {
			mysqlGiantExactServedCount.Add(1)
			if repeat {
				return m, &m.Spec.MySQLResponses[0], nil, true
			}
			mName := m.Name
			rel := func(committed bool) {
				b.mu.Lock()
				delete(b.inFlight, mName)
				if committed || isUsedName(mName) {
					b.servedNames[mName] = struct{}{}
				}
				b.mu.Unlock()
			}
			return m, &m.Spec.MySQLResponses[0], rel, true
		}
		if !loadOneChunk() {
			if m, _, repeat, ok := tryClaimLoaded(); ok && repeat {
				mysqlGiantExactServedCount.Add(1)
				return m, &m.Spec.MySQLResponses[0], nil, true
			}
			return nil, nil, nil, false
		}
	}
	return nil, nil, nil, false
}
