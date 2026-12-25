package replayer

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

const mysqlOwnTestIndexMinMocks = 32

type mysqlOwnShapeBucket struct {
	mocks         []*models.Mock
	cursor        int
	noiseCheckers map[string]*util.NoiseChecker
	fnames        sqlFieldNames
	fnamesReady   bool
	authMultiDone bool
	multiUser     bool
	multiDB       bool
	minRankByAuth map[mysqlBucketAuthKey]int
	connChecked   bool
	singleConn    bool
	connID        string
}

func (b *mysqlOwnShapeBucket) allOnConnLocked(wantConnID string) bool {
	if wantConnID == "" {
		return false
	}
	if !b.connChecked {
		b.connChecked = true
		if len(b.mocks) > 0 {
			first := b.mocks[0].Spec.Metadata["connID"]
			if first != "" {
				same := true
				for _, m := range b.mocks[1:] {
					if m.Spec.Metadata["connID"] != first {
						same = false
						break
					}
				}
				if same {
					b.singleConn = true
					b.connID = first
				}
			}
		}
	}
	return b.singleConn && b.connID == wantConnID
}

type mysqlBucketAuthKey struct {
	db   string
	user string
}

type mysqlOwnTestIndex struct {
	mu                    sync.Mutex
	totalOwn              int
	exactByRecKey         map[[32]byte][]*models.Mock
	exactAuthMulti        map[[32]byte]mysqlExactBucketAuth
	queryByMasked         map[string]*mysqlOwnShapeBucket
	execByStmt            map[string]*mysqlOwnShapeBucket
	reorderedQueryBuilt   bool
	reorderedQueryByCanon map[string][]*mysqlOwnShapeBucket
	reorderedQueryExact   map[string][]*models.Mock
	reorderedExecBuilt    bool
	reorderedExecByCanon  map[string][]*mysqlOwnShapeBucket
	reorderedExecExact    map[string][]*models.Mock
	consumed              map[string]struct{}
	strictEngine          *mocknoise.Engine
	recJSONCache          *mysqlRecJSONCache
	multiCmdMocks         []*models.Mock
	hasUnnamedExec        bool
}

type mysqlExactBucketAuth struct {
	multiUser bool
	multiDB   bool
}

func (idx *mysqlOwnTestIndex) markConsumed(mockName string) {
	if idx == nil || mockName == "" {
		return
	}
	idx.mu.Lock()
	if idx.consumed == nil {
		idx.consumed = make(map[string]struct{})
	}
	idx.consumed[mockName] = struct{}{}
	idx.mu.Unlock()
}

func (idx *mysqlOwnTestIndex) isConsumedLocked(m *models.Mock, refused map[*models.Mock]struct{}) bool {
	if m == nil {
		return true
	}
	if _, no := refused[m]; no {
		return true
	}
	if m.Name != "" {
		if _, gone := idx.consumed[m.Name]; gone {
			return true
		}
	}
	return false
}

func (b *mysqlOwnShapeBucket) noiseCheckerLocked(noise []string) *util.NoiseChecker {
	if len(noise) == 0 {
		return nil
	}
	key := strings.Join(noise, "\x00")
	if b.noiseCheckers == nil {
		b.noiseCheckers = make(map[string]*util.NoiseChecker, 2)
	}
	if nc, ok := b.noiseCheckers[key]; ok {
		return nc
	}
	nc := util.NewNoiseChecker(noise)
	b.noiseCheckers[key] = nc
	return nc
}

func (b *mysqlOwnShapeBucket) fieldNamesLocked(sqlText string) sqlFieldNames {
	if !b.fnamesReady {
		b.fnames = extractSQLValueFieldNames(sqlText)
		b.fnamesReady = true
	}
	return b.fnames
}

func (b *mysqlOwnShapeBucket) authInfoLocked(mockDb integrations.MockMemDb, decodeCtx *wire.DecodeContext) (minRank int, multiUser, multiDB bool) {
	if decodeCtx == nil {
		return 0, false, false
	}
	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	if liveDB == "" && liveUser == "" {
		return 0, false, false
	}
	if !b.authMultiDone {
		var firstUser, firstDB string
		for _, m := range b.mocks {
			recDB, recUser := mysqlRecordedDBAndUserWithConn(mockDb, m, true)
			if recUser != "" {
				if firstUser == "" {
					firstUser = recUser
				} else if recUser != firstUser {
					b.multiUser = true
				}
			}
			if recDB != "" {
				if firstDB == "" {
					firstDB = recDB
				} else if recDB != firstDB {
					b.multiDB = true
				}
			}
			if b.multiUser && b.multiDB {
				break
			}
		}
		b.authMultiDone = true
	}
	key := mysqlBucketAuthKey{db: liveDB, user: liveUser}
	if mr, ok := b.minRankByAuth[key]; ok {
		return mr, b.multiUser, b.multiDB
	}
	minRank = 8
	for _, m := range b.mocks {
		if r := mysqlOwnAuthRankWithMulti(mockDb, m, decodeCtx, b.multiUser, b.multiDB); r < minRank {
			minRank = r
			if minRank == 0 {
				break
			}
		}
	}
	if len(b.mocks) == 0 {
		minRank = 0
	}
	if b.minRankByAuth == nil {
		b.minRankByAuth = make(map[mysqlBucketAuthKey]int, 4)
	}
	if len(b.minRankByAuth) < 32 {
		b.minRankByAuth[key] = minRank
	}
	return minRank, b.multiUser, b.multiDB
}

func buildMySQLOwnTestIndex(ownMocks []*models.Mock) *mysqlOwnTestIndex {
	idx := &mysqlOwnTestIndex{
		totalOwn:       len(ownMocks),
		exactByRecKey:  make(map[[32]byte][]*models.Mock, len(ownMocks)),
		exactAuthMulti: make(map[[32]byte]mysqlExactBucketAuth),
		queryByMasked:  make(map[string]*mysqlOwnShapeBucket),
		execByStmt:     make(map[string]*mysqlOwnShapeBucket),
		consumed:       make(map[string]struct{}),
		strictEngine:   mocknoise.New(mysqlNoiseAdapter{}, false, true),
		recJSONCache:   newMySQLRecJSONCache(),
	}
	for _, m := range ownMocks {
		if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLResponses) == 0 {
			continue
		}
		if len(m.Spec.MySQLRequests) != 1 {
			idx.multiCmdMocks = append(idx.multiCmdMocks, m)
			continue
		}
		if rk, ok := mysqlRecordedCallKey(m); ok {
			idx.exactByRecKey[rk] = append(idx.exactByRecKey[rk], m)
		}
		req := m.Spec.MySQLRequests[0]
		if req.Header == nil {
			continue
		}
		switch req.Header.Type {
		case comQuery:
			if qp, ok := req.Message.(*mysql.QueryPacket); ok && qp != nil {
				if id := sqlStatementIdentity(qp.Query); id != "" {
					mk := maskSQLLiterals(id)
					b := idx.queryByMasked[mk]
					if b == nil {
						b = &mysqlOwnShapeBucket{}
						idx.queryByMasked[mk] = b
					}
					b.mocks = append(b.mocks, m)
				}
			}
		case comStmtExecute:
			if ep, ok := req.Message.(*mysql.StmtExecutePacket); ok && ep != nil {
				recQ := req.StoredQuery()
				if recQ == "" {
					idx.hasUnnamedExec = true
					continue
				}
				if id := sqlStatementIdentity(recQ); id != "" {
					sk := foldKey(id)
					b := idx.execByStmt[sk]
					if b == nil {
						b = &mysqlOwnShapeBucket{}
						idx.execByStmt[sk] = b
					}
					b.mocks = append(b.mocks, m)
				}
			}
		}
	}
	return idx
}

// hasMySQLOwnTestIndex reports in O(1) (without touching the mock store)
// whether the active open test already built an own-test index. Keeping index
// construction lazy ensures exact sequential hits read only 1 mock per command
// via PerTestRanger while drifted/masked/noise batches pay O(N) once on call 0
// and O(1) on calls 1..N-1.
func hasMySQLOwnTestIndex(mockDb integrations.MockMemDb) bool {
	if mockDb == nil {
		return false
	}
	testKey, ok := activeMaskedPairTestKey(mockDb)
	if !ok {
		return false
	}
	st := getMySQLLiveAnsweredState(mockDb)
	if st == nil {
		return false
	}
	st.mu.Lock()
	ready := st.activeKey == testKey && st.ownIdxBuilt && st.ownIdx != nil
	st.mu.Unlock()
	return ready
}

// warmMySQLOwnTestIndex builds the per-test own-mock index once after a
// non-trivial (drifted, masked, noise-rule, or deep) own-test match so
// subsequent commands in the same test run in O(1).
func warmMySQLOwnTestIndex(mockDb integrations.MockMemDb) {
	_ = getOrBuildMySQLOwnTestIndex(mockDb)
}

func getOrBuildMySQLOwnTestIndex(mockDb integrations.MockMemDb) *mysqlOwnTestIndex {
	if mockDb == nil {
		return nil
	}
	testKey, ok := activeMaskedPairTestKey(mockDb)
	if !ok {
		return nil
	}
	st := getMySQLLiveAnsweredState(mockDb)
	if st == nil {
		return nil
	}
	st.mu.Lock()
	if st.activeKey == testKey {
		if st.ownIdxBuilt {
			idx := st.ownIdx
			st.mu.Unlock()
			return idx
		}
	}
	st.mu.Unlock()

	ownMocks, err := mockDb.GetPerTestMocksInWindow()
	if err != nil {
		return nil
	}
	var built *mysqlOwnTestIndex
	if len(ownMocks) >= mysqlOwnTestIndexMinMocks {
		built = buildMySQLOwnTestIndex(ownMocks)
	}

	var armRestage bool
	st.mu.Lock()
	var stale bool
	armRestage, stale = st.resetIfTestChangedLocked(testKey)
	var res *mysqlOwnTestIndex
	if !stale {
		if !st.ownIdxBuilt {
			st.ownIdx = built
			st.ownIdxBuilt = true
		}
		res = st.ownIdx
	}
	st.mu.Unlock()
	if armRestage {
		integrations.WhenRestaged(mockDb, mysqlLiveAnsweredSlot{}, func() {
			st.clear()
		})
		if curKey, curOK := activeMaskedPairTestKey(mockDb); !curOK || curKey != testKey {
			st.clearIf(testKey)
		}
	}
	return res
}

func markMySQLOwnTestIndexConsumed(mockDb integrations.MockMemDb, mockName string) {
	if mockDb == nil || mockName == "" {
		return
	}
	st := getMySQLLiveAnsweredState(mockDb)
	if st == nil {
		return
	}
	st.mu.Lock()
	idx := st.ownIdx
	st.mu.Unlock()
	if idx != nil {
		idx.markConsumed(mockName)
	}
}

func sessionHasExactCandidate(keyReader integrations.SessionKeyReader, req mysql.Request, liveStatement, liveExecIdentity, execParamKey, execFallbackKey string) bool {
	if keyReader == nil {
		return true
	}
	found := false
	switch req.Header.Type {
	case comQuery:
		if liveStatement == "" {
			return true
		}
		if err := keyReader.RangeSessionMocksWithKey(queryIndex, queryIndexKey(liveStatement), func(*models.Mock) bool {
			found = true
			return false
		}); err != nil {
			return true
		}
		return found
	case comStmtExecute:
		if liveExecIdentity == "" {
			return true
		}
		unnamed := false
		if err := keyReader.RangeSessionMocksWithKey(unnamedExecIndex, keyExecuteUnnamed, func(*models.Mock) bool {
			unnamed = true
			return false
		}); err != nil || unnamed {
			return true
		}
		if execParamKey != "" {
			if err := keyReader.RangeSessionMocksWithKey(executeParamIndex, execParamKey, func(*models.Mock) bool {
				found = true
				return false
			}); err != nil {
				return true
			}
			if found {
				return true
			}
			hasSkip := false
			if err := keyReader.RangeSessionMocksWithKey(executeParamIndex, executeParamSkipKey(foldKey(liveExecIdentity)), func(*models.Mock) bool {
				hasSkip = true
				return false
			}); err != nil || hasSkip {
				return true
			}
			return false
		}
		if execFallbackKey != "" {
			if err := keyReader.RangeSessionMocksWithKey(executeIndex, execFallbackKey, func(*models.Mock) bool {
				found = true
				return false
			}); err != nil {
				return true
			}
			return found
		}
		if err := keyReader.RangeSessionMocksWithKey(executeIndex, keyExecute+foldKey(liveExecIdentity), func(*models.Mock) bool {
			found = true
			return false
		}); err != nil {
			return true
		}
		return found
	}
	return true
}

// executeParamsMatchExact confirms that an exact-fingerprint COM_STMT_EXECUTE
// candidate matches req on typesSentByBoth and paramValueEqual, preventing
// numeric cross-type collisions while allowing int <-> float64 equivalence.
func executeParamsMatchExact(m *models.Mock, req mysql.Request, liveStatementParams int) bool {
	if req.Header == nil || req.Header.Type != comStmtExecute {
		return true
	}
	if m == nil || len(m.Spec.MySQLRequests) != 1 {
		return false
	}
	expMsg, ok1 := m.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket)
	actMsg, ok2 := req.Message.(*mysql.StmtExecutePacket)
	if !ok1 || !ok2 || expMsg == nil || actMsg == nil {
		return false
	}
	expParams := expMsg.Parameters[:recordedAttributesFrom(expMsg, actMsg, true, liveStatementParams)]
	actParams := executeOwnParameters(actMsg, liveStatementParams)
	if len(expParams) != len(actParams) {
		return false
	}
	typesSent := typesSentByBoth(expMsg, actMsg)
	for i := range expParams {
		ep, ap := expParams[i], actParams[i]
		if typesSent && (ep.Type != ap.Type || ep.Name != ap.Name || ep.Unsigned != ap.Unsigned) {
			return false
		}
		if !paramValueEqual(ep.Value, ap.Value, nil) {
			return false
		}
	}
	return true
}

func liveMaskedValuesForCheck(req mysql.Request, liveSQL string, liveStatementParams int) []string {
	switch req.Header.Type {
	case comQuery:
		lits, ok := readSQLLiterals(liveSQL)
		if !ok || len(lits.parsed) == 0 {
			if liveSQL != "" {
				return []string{liveSQL}
			}
			return nil
		}
		return lits.parsed
	case comStmtExecute:
		ep, ok := req.Message.(*mysql.StmtExecutePacket)
		if !ok || ep == nil {
			return nil
		}
		params := executeOwnParameters(ep, liveStatementParams)
		vals := make([]string, 0, len(params))
		for _, p := range params {
			if s, sOK := maskedParamToString(p.Value); sOK && s != "" {
				vals = append(vals, s)
			}
		}
		return vals
	}
	return nil
}

type mysqlFastPathResult struct {
	matched    bool
	exact      bool
	usedMask   bool
	mock       *models.Mock
	resp       *mysql.Response
	repeatResp *mysql.Response
}

func tryMySQLOwnTestIndexFastPath(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	keyReader integrations.SessionKeyReader,
	req mysql.Request,
	decodeCtx *wire.DecodeContext,
	gate *strictGate,
	liveQueryState *liveQuery,
	liveExec liveExecStatement,
	liveStatementParams int,
	liveStatement string,
	liveStmtQuery string,
	execParamKey string,
	execFallbackKey string,
	userBodyNoise map[string][]string,
	noiseEngine *mocknoise.Engine,
	txAgrees func(*models.Mock) bool,
	isAhead func(*models.Mock) bool,
	refused map[*models.Mock]struct{},
	bound *models.Mock,
) mysqlFastPathResult {
	idx := getOrBuildMySQLOwnTestIndex(mockDb)
	if idx == nil {
		return mysqlFastPathResult{}
	}
	if req.Header.Type == comStmtExecute && (idx.hasUnnamedExec || liveExec.identity == "") {
		return mysqlFastPathResult{}
	}
	if req.Header.Type == comQuery {
		qp, ok := req.Message.(*mysql.QueryPacket)
		if !ok || qp == nil || readsLegacy(qp) || readsQueryAttributes(qp.Query) {
			return mysqlFastPathResult{}
		}
		if !liveQueryState.ready {
			liveQueryState.fill(qp.Query)
		}
		if liveQueryState.identity == "" {
			return mysqlFastPathResult{}
		}
	} else if readsQueryAttributes(liveStmtQuery) {
		return mysqlFastPathResult{}
	}

	// If remembered dynamic table-name pairs exist in this test, let the full
	// walk handle table-pair affinity cleanly.
	if tableMem := getMySQLTablePairMemory(mockDb); tableMem != nil && tableMem.HasAny() {
		return mysqlFastPathResult{}
	}

	// Classify any multi-command mocks in the owned set (O(#multi-cmd mocks),
	// 0 in normal sets); if any is a non-config multi-command mock, let the
	// full walk evaluate it.
	for _, bm := range idx.multiCmdMocks {
		if !skippedAtCommandPhase(bm) {
			return mysqlFastPathResult{}
		}
	}

	// Step 1: O(1) exact own match by recorded fingerprint.
	// Compute multiUser/multiDB ONLY over this exact key's bucket (cached)
	// and stop immediately at the first rank-0 hit.
	if liveRecKey, ok := mysqlCommandKey(req, decodeCtx, "", ""); ok {
		var bestExact *models.Mock
		bestRank := 9
		hasTxMismatchExact := false
		liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
		idx.mu.Lock()
		cands := idx.exactByRecKey[liveRecKey]
		var multiUser, multiDB bool
		if len(cands) > 1 && (liveDB != "" || liveUser != "") {
			ea, cached := idx.exactAuthMulti[liveRecKey]
			if !cached {
				var firstUser, firstDB string
				for _, cm := range cands {
					rDB, rUser := mysqlRecordedDBAndUserWithConn(mockDb, cm, true)
					if rUser != "" {
						if firstUser == "" {
							firstUser = rUser
						} else if rUser != firstUser {
							ea.multiUser = true
						}
					}
					if rDB != "" {
						if firstDB == "" {
							firstDB = rDB
						} else if rDB != firstDB {
							ea.multiDB = true
						}
					}
					if ea.multiUser && ea.multiDB {
						break
					}
				}
				idx.exactAuthMulti[liveRecKey] = ea
			}
			multiUser, multiDB = ea.multiUser, ea.multiDB
		}
		if bound != nil {
			boundConn := bound.Spec.Metadata["connID"]
			for _, m := range cands {
				if m != nil && m.Spec.Metadata["connID"] != boundConn {
					idx.mu.Unlock()
					return mysqlFastPathResult{}
				}
			}
		}
		hasOffBoundExact := false
		for _, m := range cands {
			if idx.isConsumedLocked(m, refused) {
				continue
			}
			if bound != nil && !onBound(bound, m) {
				if !isAhead(m) && (req.Header.Type != comStmtExecute || executeParamsMatchExact(m, req, liveStatementParams)) {
					hasOffBoundExact = true
				}
				continue
			}
			if isAhead(m) {
				continue
			}
			if req.Header.Type == comStmtExecute && !executeParamsMatchExact(m, req, liveStatementParams) {
				continue
			}
			if !txAgrees(m) {
				hasTxMismatchExact = true
				continue
			}
			r := mysqlOwnAuthRankWithMulti(mockDb, m, decodeCtx, multiUser, multiDB)
			if r == 0 {
				bestExact = m
				break
			}
			if r < bestRank {
				bestExact = m
				bestRank = r
			}
		}
		idx.mu.Unlock()
		if bestExact == nil && (hasTxMismatchExact || hasOffBoundExact) {
			// Tx-bound priority: an unused exact own recording (even with
			// different tx state or earlier than bound) still beats any
			// excused look-alike; defer to the full walk.
			return mysqlFastPathResult{}
		}
		// Step 1b: for a READ, if the only unused own exact match
		// belongs to ANOTHER known login or database and this live login/DB
		// already received an own answer from a DIFFERENT known login/DB (or from
		// Unknown when two known logins/DBs exist for this call), return the own
		// repeat BEFORE serving another login's recording.
		if bestExact != nil {
			if mysqlOwnAuthIsOtherKnown(mockDb, bestExact, decodeCtx) && !mysqlCommandIsWrite(req, decodeCtx) {
				if entry, seen := lookupMySQLLiveAnsweredEntry(ctx, mockDb, req, decodeCtx); seen && entry.resp != nil {
					candDB, candUser := mysqlRecordedDBAndUserWithConn(mockDb, bestExact, liveUser != "")
					diffDB := liveDB != "" && candDB != "" && candDB != liveDB && ((entry.recDB != "" && entry.recDB != candDB) || (entry.recDB == "" && multiDB))
					diffUser := liveUser != "" && candUser != "" && candUser != liveUser && ((entry.recUser != "" && entry.recUser != candUser) || (entry.recUser == "" && multiUser))
					if diffDB || diffUser {
						return mysqlFastPathResult{matched: true, repeatResp: entry.resp}
					}
				}
			}
			if !gate.allows(bestExact) {
				return mysqlFastPathResult{}
			}
			return mysqlFastPathResult{
				matched: true,
				exact:   true,
				mock:    bestExact,
				resp:    &bestExact.Spec.MySQLResponses[0],
			}
		}
	}

	// Step 2 (Door a-paired & Door b): O(1) live repeat / paired unused own twin.
	writeRepeatRefused := false
	if entry, seen := lookupMySQLLiveAnsweredEntry(ctx, mockDb, req, decodeCtx); seen && entry.resp != nil {
		if entry.hasRec {
			hasTxMismatchPaired := false
			hasOffBoundPaired := false
			idx.mu.Lock()
			raw := idx.exactByRecKey[entry.recKey]
			var unused []*models.Mock
			for _, m := range raw {
				if idx.isConsumedLocked(m, refused) || isAhead(m) {
					continue
				}
				if bound != nil {
					if m.Spec.Metadata["connID"] != bound.Spec.Metadata["connID"] {
						idx.mu.Unlock()
						return mysqlFastPathResult{}
					}
					if !onBound(bound, m) {
						hasOffBoundPaired = true
						continue
					}
				}
				if !txAgrees(m) {
					hasTxMismatchPaired = true
					continue
				}
				unused = append(unused, m)
			}
			idx.mu.Unlock()
			if len(unused) > 0 {
				if paired := findPairedUnusedOwnMock(mockDb, orderMySQLCandsByOwnAuth(mockDb, unused, decodeCtx), nil, entry); paired != nil {
					return mysqlFastPathResult{
						matched: true,
						exact:   true,
						mock:    paired,
						resp:    &paired.Spec.MySQLResponses[0],
					}
				}
			}
			if hasTxMismatchPaired || hasOffBoundPaired {
				return mysqlFastPathResult{}
			}
		}
		if !mysqlCommandIsWrite(req, decodeCtx) {
			return mysqlFastPathResult{matched: true, repeatResp: entry.resp}
		}
		writeRepeatRefused = true
	}

	// Step 3 (Door c): if any session/startup mock exists for this statement,
	// let the regular walk check Door (c) ahead of Door (d).
	if sessionHasExactCandidate(keyReader, req, liveStatement, liveExec.identity, execParamKey, execFallbackKey) {
		return mysqlFastPathResult{}
	}

	// Step 4: O(1) amortized cursor lookup in the statement shape bucket,
	// stopping at the FIRST fit in recorded order across all 3 modes (no rules,
	// statement noise rules, and secret masking on).
	// Known-recorded-call guard: when an exact matching recording for req exists
	// anywhere in the staged set (used, unused, outside a test, or in another
	// test), the live value is known, never app-made.
	// - READ or WRITE not yet sent by this test: defer to the full walk so
	//   calendar clock-distance twins (moved dates/months/weeks/hours/LIKE/
	//   daily tables) still match while non-date known values stay protected.
	// - Repeated WRITE already sent by this test: keep writeRepeatRefused so
	//   same-day repeats are refused.
	if mysqlSetHasExactRecordedCall(mockDb, req, decodeCtx) {
		if !mysqlCommandIsWrite(req, decodeCtx) || !writeRepeatRefused {
			return mysqlFastPathResult{}
		}
		writeRepeatRefused = true
	}
	var bucket *mysqlOwnShapeBucket
	var sqlText string
	var leftOut []string
	var verdicts *map[*models.Mock]gateVerdict
	if req.Header.Type == comQuery {
		sqlText = liveQueryState.identity
		bucket = idx.queryByMasked[liveQueryState.maskedLiterals()]
		leftOut = literalsLeftOut
		verdicts = &gate.literalVerdicts
	} else {
		sqlText = liveStmtQuery
		bucket = idx.execByStmt[foldKey(liveExec.identity)]
		verdicts = &gate.driftVerdicts
	}
	if bucket == nil {
		// Reordered SQL column / WHERE fast-path: lazily index the distinct
		// statement templates in this test by canonical template so 2,000
		// reordered writes/queries hit O(1) amortized cursor lookup instead of
		// falling back to an O(N^2) full-pool walk.
		return tryMySQLOwnTestReorderedFastPath(
			ctx, logger, mockDb, idx, req, decodeCtx, gate, sqlText,
			writeRepeatRefused, isAhead, txAgrees, refused, bound,
		)
	}

	// If masked pairs exist in this test, remember so any masked candidate
	// falls back to Point 43 known-pair / conflict-avoidance ranking.
	testKey, hasTestKey := activeMaskedPairTestKey(mockDb)
	maskedState := getMySQLMaskedPairState(mockDb)
	hasAnyMaskedPairs := hasTestKey && maskedState != nil && maskedState.hasAnyForTest(testKey)
	if hasAnyMaskedPairs && maskedState.hasAnyLiveValue(testKey, liveMaskedValuesForCheck(req, sqlText, liveStatementParams)) {
		return mysqlFastPathResult{}
	}

	// Advance cursor past already-consumed mocks in amortized O(1).
	idx.mu.Lock()
	if bound != nil && !bucket.allOnConnLocked(bound.Spec.Metadata["connID"]) {
		idx.mu.Unlock()
		return mysqlFastPathResult{}
	}
	for bucket.cursor < len(bucket.mocks) && idx.isConsumedLocked(bucket.mocks[bucket.cursor], refused) {
		bucket.cursor++
	}
	startIdx := bucket.cursor
	if startIdx >= len(bucket.mocks) {
		idx.mu.Unlock()
		return mysqlFastPathResult{}
	}
	fnames := bucket.fieldNamesLocked(sqlText)
	minAuthRank, bucketMultiUser, bucketMultiDB := bucket.authInfoLocked(mockDb, decodeCtx)
	sharedStrict := idx.strictEngine
	idx.mu.Unlock()

	if gate.driftEngine == nil && sharedStrict != nil {
		gate.driftEngine = sharedStrict
	}
	if gate.recJSONCache == nil && idx.recJSONCache != nil {
		gate.recJSONCache = idx.recJSONCache
	}

	// Lazy dynamicval options — built once per call ONLY if needed.
	var baseOpts dynamicval.Options
	var attrNames []string
	baseOptsReady := false
	ensureBaseOpts := func() {
		if !baseOptsReady {
			baseOpts = newMySQLDynamicValBaseOpts(logger, mockDb)
			attrNames = extractLiveAttrNames(req)
			baseOptsReady = true
		}
	}

	var bestFallback *models.Mock
	bestFallbackRank := 9
	bestFallbackMask := false
	bestFallbackNoiseRule := false
	bestFallbackPos := -1
	bestFallbackVerdict := dynamicval.VerdictDifferent
	bestFallbackUPath, bestFallbackUReason := "", ""

	nextMockAlsoFits := func(pos int, evalBase func(*models.Mock) bool) bool {
		idx.mu.Lock()
		var next *models.Mock
		for j := pos + 1; j < len(bucket.mocks); j++ {
			if !idx.isConsumedLocked(bucket.mocks[j], refused) && (bound == nil || onBound(bound, bucket.mocks[j])) {
				next = bucket.mocks[j]
				break
			}
		}
		idx.mu.Unlock()
		if next == nil || isAhead(next) || !txAgrees(next) {
			return false
		}
		return evalBase(next)
	}

	for pos := startIdx; pos < len(bucket.mocks); pos++ {
		if pos&0xff == 0 && ctx != nil && ctx.Err() != nil {
			return mysqlFastPathResult{}
		}
		idx.mu.Lock()
		m := bucket.mocks[pos]
		consumed := idx.isConsumedLocked(m, refused)
		idx.mu.Unlock()
		if consumed || isAhead(m) || !txAgrees(m) || (bound != nil && !onBound(bound, m)) {
			continue
		}

		// Auth rank check (Point 21e): if this mock has a worse auth rank than
		// the test's minimum, remember the best fallback and keep scanning for
		// a rank <= minAuthRank match in the bucket.
		authRank := mysqlOwnAuthRankWithMulti(mockDb, m, decodeCtx, bucketMultiUser, bucketMultiDB)
		if authRank > minAuthRank && authRank >= bestFallbackRank {
			continue
		}

		// Mode 1: Secret masking (mock.Noise) -- cached NoiseChecker per statement shape.
		// Known-pair live values were already routed to the full walk above; fresh
		// masked calls stay in O(1) Mode 1 here.
		if len(m.Noise) > 0 {
			idx.mu.Lock()
			nc := bucket.noiseCheckerLocked(m.Noise)
			idx.mu.Unlock()
			maskFit := false
			rejectedMask := false
			if req.Header.Type == comQuery {
				if qp, ok := m.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket); ok && qp != nil {
					fit, used := queryMaskedLiteralsFit(sqlStatementIdentity(qp.Query), sqlText, nc)
					if !fit {
						rejectedMask = true
					}
					maskFit = fit && used
				}
			} else {
				expQ := m.Spec.MySQLRequests[0].StoredQuery()
				ok, _, _, used, rej := matchStmtExecuteLiveWithMask(logger, m.Spec.MySQLRequests[0].PacketBundle, req.PacketBundle, expQ, liveExec, liveStatementParams, m.Name, nc, true, false)
				rejectedMask = rej
				maskFit = ok && used
			}
			// Never let Mode 2 (noise rules) or Mode 3 (dynamicval) serve an
			// empty live value for a masked secret slot.
			if rejectedMask {
				continue
			}
			if maskFit && !writeRepeatRefused {
				gateOK := gate.allows(m)
				if gateOK && req.Header.Type == comQuery {
					gateOK = gate.allowsLiterals(m)
				}
				if gateOK {
					if authRank <= minAuthRank {
						return mysqlFastPathResult{
							matched:  true,
							usedMask: true,
							mock:     m,
							resp:     &m.Spec.MySQLResponses[0],
						}
					}
					bestFallback, bestFallbackRank, bestFallbackMask, bestFallbackNoiseRule = m, authRank, true, false
					bestFallbackPos = pos
					bestFallbackVerdict = dynamicval.VerdictAppMinted
					continue
				}
			}
		}

		// Mode 2: Noise rules (ReqBodyNoise, userBodyNoise, or strict noise engine).
		if !writeRepeatRefused && (len(m.Spec.ReqBodyNoise) > 0 || len(userBodyNoise) > 0 || (noiseEngine != nil && noiseEngine.StrictEnabled())) {
			noiseAllowed := false
			if req.Header.Type == comQuery {
				noiseAllowed = gate.allowsLiterals(m) && gate.allows(m)
			} else {
				noiseAllowed = gate.allowsDrift(m)
			}
			if noiseAllowed {
				if authRank <= minAuthRank {
					return mysqlFastPathResult{
						matched: true,
						mock:    m,
						resp:    &m.Spec.MySQLResponses[0],
					}
				}
				bestFallback, bestFallbackRank, bestFallbackMask, bestFallbackNoiseRule = m, authRank, false, true
				bestFallbackPos = pos
				bestFallbackVerdict = dynamicval.VerdictAppMinted
				continue
			}
		}

		// Mode 3: Excused dynamic drift via dynamicval — stops at FIRST fit in recorded order.
		if isMySQLLearnRound(ctx) {
			return mysqlFastPathResult{}
		}
		if hasAnyMaskedPairs && len(m.Noise) > 0 {
			return mysqlFastPathResult{}
		}
		if req.Header.Type == comQuery && len(m.Noise) > 0 {
			// Guard against matching an empty live literal to a masked slot.
			if qp, ok := m.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket); ok && qp != nil {
				idx.mu.Lock()
				nc := bucket.noiseCheckerLocked(m.Noise)
				idx.mu.Unlock()
				if fit, _ := queryMaskedLiteralsFit(sqlStatementIdentity(qp.Query), sqlText, nc); !fit {
					continue
				}
			}
		}
		ensureBaseOpts()
		var tracker mysqlUnclearTracker
		eval := newMySQLDynamicValVerdictEvaluatorWithTracker(ctx, baseOpts, m, fnames, attrNames, &tracker)
		fit, v, uPath, uReason := gate.allowsExcusedDriftVerdict(ctx, m, verdicts, leftOut, true, true, &fnames, eval, &tracker)
		if !fit {
			continue
		}
		measuredOnly := v == dynamicval.VerdictUnclear && tracker.onlyMeasured()
		if writeRepeatRefused && v != dynamicval.VerdictAppMinted && !measuredOnly {
			continue
		}
		if authRank <= minAuthRank {
			shape := sqlLogShape(sqlText)
			if v == dynamicval.VerdictUnclear {
				noticeMySQLUnclearOnce(logger, mockDb, uPath, uReason, shape)
			} else if writeRepeatRefused {
				noticeMySQLDynamicLookAlikeOnce(logger, mockDb, shape)
			} else if !hasMySQLDynamicNotice(mockDb, "lookalike:"+shape) {
				if nextMockAlsoFits(pos, func(nm *models.Mock) bool {
					ne := newMySQLDynamicValVerdictEvaluator(ctx, baseOpts, nm, fnames, attrNames)
					nfit, nv, _, _ := gate.allowsExcusedDriftVerdict(ctx, nm, verdicts, leftOut, true, true, &fnames, ne, nil)
					return nfit && nv == dynamicval.VerdictAppMinted
				}) {
					noticeMySQLDynamicLookAlikeOnce(logger, mockDb, shape)
				}
			}
			return mysqlFastPathResult{
				matched: true,
				mock:    m,
				resp:    &m.Spec.MySQLResponses[0],
			}
		}
		bestFallback, bestFallbackRank, bestFallbackMask, bestFallbackNoiseRule = m, authRank, false, false
		bestFallbackPos = pos
		bestFallbackVerdict, bestFallbackUPath, bestFallbackUReason = v, uPath, uReason
	}

	if bestFallback != nil {
		if !bestFallbackMask && !bestFallbackNoiseRule {
			shape := sqlLogShape(sqlText)
			if bestFallbackVerdict == dynamicval.VerdictUnclear {
				noticeMySQLUnclearOnce(logger, mockDb, bestFallbackUPath, bestFallbackUReason, shape)
			} else if writeRepeatRefused {
				noticeMySQLDynamicLookAlikeOnce(logger, mockDb, shape)
			} else if !hasMySQLDynamicNotice(mockDb, "lookalike:"+shape) && bestFallbackPos >= 0 {
				if nextMockAlsoFits(bestFallbackPos, func(nm *models.Mock) bool {
					ne := newMySQLDynamicValVerdictEvaluator(ctx, baseOpts, nm, fnames, attrNames)
					nfit, nv, _, _ := gate.allowsExcusedDriftVerdict(ctx, nm, verdicts, leftOut, true, true, &fnames, ne, nil)
					return nfit && nv == dynamicval.VerdictAppMinted
				}) {
					noticeMySQLDynamicLookAlikeOnce(logger, mockDb, shape)
				}
			}
		}
		return mysqlFastPathResult{
			matched:  true,
			usedMask: bestFallbackMask,
			mock:     bestFallback,
			resp:     &bestFallback.Spec.MySQLResponses[0],
		}
	}
	return mysqlFastPathResult{}
}

func tryMySQLOwnTestReorderedFastPath(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	idx *mysqlOwnTestIndex,
	req mysql.Request,
	decodeCtx *wire.DecodeContext,
	gate *strictGate,
	sqlText string,
	writeRepeatRefused bool,
	isAhead func(*models.Mock) bool,
	txAgrees func(*models.Mock) bool,
	refused map[*models.Mock]struct{},
	bound *models.Mock,
) mysqlFastPathResult {
	if sqlText == "" || req.Header == nil || isMySQLLearnRound(ctx) {
		return mysqlFastPathResult{}
	}
	liveCanon, ok := canonicalizeReorderedWriteSQL(sqlText)
	if !ok || liveCanon.canonTemplate == "" {
		return mysqlFastPathResult{}
	}

	isExec := req.Header.Type == comStmtExecute
	var actExec *mysql.StmtExecutePacket
	var actQuery *mysql.QueryPacket
	var liveExactKey string
	var hasLiveExactKey bool
	if isExec {
		actExec, _ = req.Message.(*mysql.StmtExecutePacket)
		liveExactKey, hasLiveExactKey = reorderedExecExactIndexKey(liveCanon, actExec)
	} else if req.Header.Type == comQuery {
		actQuery, _ = req.Message.(*mysql.QueryPacket)
		liveExactKey, hasLiveExactKey = reorderedQueryExactIndexKey(liveCanon, actQuery)
	}

	idx.mu.Lock()
	var buckets []*mysqlOwnShapeBucket
	var exactCands []*models.Mock
	if isExec {
		if !idx.reorderedExecBuilt {
			idx.reorderedExecBuilt = true
			if len(idx.execByStmt) > 0 {
				idx.reorderedExecByCanon = make(map[string][]*mysqlOwnShapeBucket, len(idx.execByStmt))
				idx.reorderedExecExact = make(map[string][]*models.Mock, idx.totalOwn)
				for _, b := range idx.execByStmt {
					if len(b.mocks) == 0 || len(b.mocks[0].Spec.MySQLRequests) == 0 {
						continue
					}
					if recQ := b.mocks[0].Spec.MySQLRequests[0].StoredQuery(); recQ != "" {
						if rc, rcOK := canonicalizeReorderedWriteSQL(sqlStatementIdentity(recQ)); rcOK && rc.canonSQL != "" {
							idx.reorderedExecByCanon[rc.canonSQL] = append(idx.reorderedExecByCanon[rc.canonSQL], b)
							for _, m := range b.mocks {
								if m == nil || len(m.Spec.MySQLRequests) == 0 {
									continue
								}
								if ep, isEP := m.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket); isEP && ep != nil {
									if ek, ekOK := reorderedExecExactIndexKey(rc, ep); ekOK {
										idx.reorderedExecExact[ek] = append(idx.reorderedExecExact[ek], m)
									}
								}
							}
						}
					}
				}
			}
		}
		buckets = idx.reorderedExecByCanon[liveCanon.canonSQL]
		if hasLiveExactKey {
			exactCands = idx.reorderedExecExact[liveExactKey]
		}
	} else {
		if !idx.reorderedQueryBuilt {
			idx.reorderedQueryBuilt = true
			if len(idx.queryByMasked) > 0 {
				idx.reorderedQueryByCanon = make(map[string][]*mysqlOwnShapeBucket, len(idx.queryByMasked))
				idx.reorderedQueryExact = make(map[string][]*models.Mock, idx.totalOwn)
				for _, b := range idx.queryByMasked {
					if len(b.mocks) == 0 || len(b.mocks[0].Spec.MySQLRequests) == 0 {
						continue
					}
					if qp0, qOK := b.mocks[0].Spec.MySQLRequests[0].Message.(*mysql.QueryPacket); qOK && qp0 != nil {
						if rc0, rcOK := canonicalizeReorderedWriteSQL(sqlStatementIdentity(qp0.Query)); rcOK && rc0.canonTemplate != "" {
							idx.reorderedQueryByCanon[rc0.canonTemplate] = append(idx.reorderedQueryByCanon[rc0.canonTemplate], b)
							for _, m := range b.mocks {
								if m == nil || len(m.Spec.MySQLRequests) == 0 {
									continue
								}
								if qp, isQP := m.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket); isQP && qp != nil && qp.Query != "" {
									if rc, mOK := canonicalizeReorderedWriteSQL(sqlStatementIdentity(qp.Query)); mOK && rc.canonTemplate == rc0.canonTemplate {
										if ek, ekOK := reorderedQueryExactIndexKey(rc, qp); ekOK {
											idx.reorderedQueryExact[ek] = append(idx.reorderedQueryExact[ek], m)
										}
									}
								}
							}
						}
					}
				}
			}
		}
		buckets = idx.reorderedQueryByCanon[liveCanon.canonTemplate]
		if hasLiveExactKey {
			exactCands = idx.reorderedQueryExact[liveExactKey]
		}
	}
	if len(buckets) != 1 {
		idx.mu.Unlock()
		return mysqlFastPathResult{}
	}
	b := buckets[0]
	if bound != nil && !b.allOnConnLocked(bound.Spec.Metadata["connID"]) {
		idx.mu.Unlock()
		return mysqlFastPathResult{}
	}
	_, bMultiUser, bMultiDB := b.authInfoLocked(mockDb, decodeCtx)
	if bMultiUser || bMultiDB {
		idx.mu.Unlock()
		return mysqlFastPathResult{}
	}

	// Step 0: O(1) exact reordered match across the entire bucket (even behind
	// >64 UNCLEAR recordings) before the 64-cand first-fit loop. When the
	// replay clock moved and the live call carries a date/time value, check
	// earlier unused bucket entries before exactHit for a calendar clock-
	// distance twin so moved dates/months/weeks never swap periods.
	if len(exactCands) > 0 {
		var exactHit *models.Mock
		hasBlockedExact := false
		for _, m := range exactCands {
			if idx.isConsumedLocked(m, refused) || isAhead(m) {
				continue
			}
			if !reorderedMockMatchesExact(m, gate, req.Header.Type, sqlText, liveCanon, actQuery, actExec) {
				continue
			}
			if !txAgrees(m) || (bound != nil && !onBound(bound, m)) {
				hasBlockedExact = true
				continue
			}
			exactHit = m
			break
		}
		if exactHit != nil && len(exactHit.Spec.MySQLResponses) > 0 {
			var earlier []*models.Mock
			appNow := integrations.AppClockNow(mockDb, time.Now())
			// Truncate to 15 minutes so fractional UTC offsets (+05:30, +05:45,
			// +09:30, -03:30) crossing midnight/hour boundaries still check
			// earlier SameClockDistance candidates.
			clockMoved := exactHit.Spec.ReqTimestampMock.IsZero() ||
				exactHit.Spec.ReqTimestampMock.UTC().Truncate(15*time.Minute) != appNow.UTC().Truncate(15*time.Minute)
			if clockMoved && reorderedLiveMayHaveClockDate(req.Header.Type, liveCanon, actQuery, actExec) {
				for pos := b.cursor; pos < len(b.mocks); pos++ {
					m := b.mocks[pos]
					if m == exactHit {
						break
					}
					if idx.isConsumedLocked(m, refused) {
						continue
					}
					earlier = append(earlier, m)
				}
			}
			idx.mu.Unlock()
			if len(earlier) > 0 {
				baseOpts := newMySQLDynamicValBaseOpts(nil, mockDb)
				for _, m := range earlier {
					if isAhead(m) || !txAgrees(m) || (bound != nil && !onBound(bound, m)) {
						continue
					}
					if len(m.Spec.MySQLResponses) > 0 &&
						reorderedMockMatchesExactOrClock(m, gate, req.Header.Type, sqlText, liveCanon, actQuery, actExec, baseOpts, true) {
						return mysqlFastPathResult{
							matched: true,
							exact:   true,
							mock:    m,
							resp:    &m.Spec.MySQLResponses[0],
						}
					}
				}
			}
			return mysqlFastPathResult{
				matched: true,
				exact:   true,
				mock:    exactHit,
				resp:    &exactHit.Spec.MySQLResponses[0],
			}
		}
		if hasBlockedExact {
			idx.mu.Unlock()
			return mysqlFastPathResult{}
		}
	}
	for b.cursor < len(b.mocks) && idx.isConsumedLocked(b.mocks[b.cursor], refused) {
		b.cursor++
	}
	const maxFastReorderedBatch = 64
	cands := make([]*models.Mock, 0, min(len(b.mocks)-b.cursor, maxFastReorderedBatch))
	for pos := b.cursor; pos < len(b.mocks) && len(cands) < maxFastReorderedBatch; pos++ {
		m := b.mocks[pos]
		if idx.isConsumedLocked(m, refused) {
			continue
		}
		cands = append(cands, m)
	}
	idx.mu.Unlock()

	if len(cands) == 0 {
		return mysqlFastPathResult{}
	}
	eligible := cands[:0]
	for _, m := range cands {
		if isAhead(m) || !txAgrees(m) || (bound != nil && !onBound(bound, m)) {
			continue
		}
		eligible = append(eligible, m)
	}
	if len(eligible) == 0 {
		return mysqlFastPathResult{}
	}

	pick := pickReorderedMySQLWriteMock(ctx, logger, mockDb, gate, eligible, nil, sqlText, req, writeRepeatRefused, true)
	if pick.mock == nil || len(pick.mock.Spec.MySQLResponses) == 0 {
		return mysqlFastPathResult{}
	}
	usedMask := pick.masked
	shape := sqlLogShape(sqlText)
	if pick.verdict == dynamicval.VerdictUnclear {
		noticeMySQLUnclearOnce(logger, mockDb, pick.unclearPath, pick.unclearReason, shape)
	} else if !usedMask && pick.lookAlike {
		noticeMySQLDynamicLookAlikeOnce(logger, mockDb, shape)
	}
	return mysqlFastPathResult{
		matched:  true,
		usedMask: usedMask,
		mock:     pick.mock,
		resp:     &pick.mock.Spec.MySQLResponses[0],
	}
}

type mysqlSetExactReadsSlot struct{}

type mysqlSetExactReadsState struct {
	mu       sync.Mutex
	built    bool
	builtKey uint64
	keys     map[[32]byte]struct{}
}

func mysqlKnownSetKey(db integrations.MockMemDb) (uint64, bool) {
	if gen, ok := integrations.RecordedSetGenOf(db); ok && gen != 0 {
		return gen, true
	}
	if ep, ok := integrations.StagingEpochOf(db); ok && ep != 0 {
		return ep, true
	}
	return integrations.StagingGenerationOf(db, "")
}

func unwrapMySQLRootMockDb(db integrations.MockMemDb) integrations.MockMemDb {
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

func (s *mysqlSetExactReadsState) invalidateIfStale(db integrations.MockMemDb) bool {
	cur, ok := mysqlKnownSetKey(db)
	s.mu.Lock()
	if !s.built {
		s.mu.Unlock()
		return true
	}
	if !ok || cur == 0 || !integrations.KeptGeneration(cur) || cur != s.builtKey {
		s.built = false
		s.builtKey = 0
		s.keys = nil
		s.mu.Unlock()
		return true
	}
	s.mu.Unlock()
	return false
}

func (s *mysqlSetExactReadsState) armWhenRestaged(db integrations.MockMemDb) {
	target := unwrapMySQLRootMockDb(db)
	var inArm atomic.Bool
	inArm.Store(true)
	integrations.WhenRestaged(target, mysqlSetExactReadsSlot{}, func() {
		if !s.invalidateIfStale(target) && !inArm.Load() {
			s.armWhenRestaged(target)
		}
	})
	inArm.Store(false)
	s.invalidateIfStale(target)
}

// mysqlSetHasExactRecordedCall reports whether an exact matching MySQL
// recording for req exists ANYWHERE in the staged test set (used, unused,
// outside a test, or in another test). Recordings whose prepared statement
// parameters are all NULL have unknown values and are excluded. Cache entries
// are keyed by RecordedSetGenOf/StagingEpochOf and re-armed across restagings
// so multi-set runs never read stale keys from an earlier test set.
func mysqlSetHasExactRecordedCall(mockDb integrations.MockMemDb, req mysql.Request, decodeCtx *wire.DecodeContext) bool {
	if mockDb == nil || req.Header == nil {
		return false
	}
	if req.Header.Type == comStmtExecute {
		if ep, ok := req.Message.(*mysql.StmtExecutePacket); ok && mysqlExecAllRecordedParamsNull(ep) {
			return false
		}
	}
	liveKey, ok := mysqlCommandKey(req, decodeCtx, "", "")
	if !ok {
		return false
	}
	v, kept := integrations.Keep(mockDb, mysqlSetExactReadsSlot{}, func() any {
		return &mysqlSetExactReadsState{}
	})
	if !kept {
		return false
	}
	st, _ := v.(*mysqlSetExactReadsState)
	if st == nil {
		return false
	}

	curKey, curOK := mysqlKnownSetKey(mockDb)
	st.mu.Lock()
	if st.built && curOK && curKey != 0 && curKey == st.builtKey && integrations.KeptGeneration(curKey) {
		_, hit := st.keys[liveKey]
		st.mu.Unlock()
		return hit
	}
	st.mu.Unlock()

	keys := make(map[[32]byte]struct{}, 64)
	addMock := func(m *models.Mock) {
		if m == nil || m.Kind != models.MySQL || mysqlMockAllRecordedParamsNull(m) {
			return
		}
		if rk, rOK := mysqlRecordedCallKey(m); rOK {
			keys[rk] = struct{}{}
		}
	}
	loadErr := false
	_, rangeErr := integrations.RangeRecordedSet(mockDb, models.MySQL, func(_ string, load func() (*models.Mock, error)) bool {
		m, err := load()
		if err != nil {
			loadErr = true
			return true
		}
		if m != nil {
			addMock(m)
		}
		return true
	})
	if sr, ok := mockDb.(integrations.StagedReader); ok {
		for _, m := range sr.StagedMocks() {
			addMock(m)
		}
	}
	if cr, ok := mockDb.(integrations.ExactConsumedReader); ok {
		for _, m := range cr.ConsumedTestMocks() {
			addMock(m)
		}
	}
	if list, err := mockDb.GetPerTestMocksInWindow(); err == nil {
		for _, m := range list {
			addMock(m)
		}
	}
	if list, err := mockDb.GetStartupMocks(); err == nil {
		for _, m := range list {
			addMock(m)
		}
	}
	if ssr, ok := mockDb.(interface {
		GetSessionScopedMocks() ([]*models.Mock, error)
	}); ok {
		if list, err := ssr.GetSessionScopedMocks(); err == nil {
			for _, m := range list {
				addMock(m)
			}
		}
	}

	_, hit := keys[liveKey]
	afterKey, afterOK := mysqlKnownSetKey(mockDb)
	shouldArm := false
	if rangeErr == nil && !loadErr && curOK && afterOK && curKey != 0 && afterKey == curKey && integrations.KeptGeneration(curKey) {
		st.mu.Lock()
		if !st.built || st.builtKey != curKey {
			st.keys = keys
			st.builtKey = curKey
			st.built = true
			shouldArm = true
		} else {
			_, hit = st.keys[liveKey]
		}
		st.mu.Unlock()
	}
	if shouldArm {
		st.armWhenRestaged(mockDb)
	}
	return hit
}
