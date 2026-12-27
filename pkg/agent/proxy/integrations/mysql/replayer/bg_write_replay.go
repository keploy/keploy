package replayer

import (
	"context"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// mysqlWriteAnswersEqualIgnoringReceipt reports whether a and b both carry a
// single MySQL OKPacket receipt with LastInsertID == 0 whose non-receipt fields
// (Header, AffectedRows, LastInsertID, Info) are identical. The closed list of
// MySQL receipt fields ignored here is Warnings and StatusFlags.
func mysqlWriteAnswersEqualIgnoringReceipt(a, b *models.Mock) bool {
	if a == nil || b == nil {
		return false
	}
	okA, ok1 := mysqlPureOKReceipt(a)
	okB, ok2 := mysqlPureOKReceipt(b)
	if !ok1 || !ok2 {
		return false
	}
	return okA.Header == okB.Header &&
		okA.AffectedRows == okB.AffectedRows &&
		okA.LastInsertID == okB.LastInsertID &&
		okA.Info == okB.Info
}

func mysqlPureOKReceipt(m *models.Mock) (*mysql.OKPacket, bool) {
	if m == nil || len(m.Spec.MySQLResponses) != 1 {
		return nil, false
	}
	okp, ok := m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket)
	if !ok || okp == nil || okp.LastInsertID != 0 {
		return nil, false
	}
	return okp, true
}

func mysqlMockMatchesLiveWHO(mockDb integrations.MockMemDb, m *models.Mock, decodeCtx *wire.DecodeContext) bool {
	return !mysqlOwnAuthRefusalKnown(mockDb, m, decodeCtx)
}

type mysqlBgWriteShapeKey struct {
	reqType  string
	shape    string
	paramLen int
}

type mysqlBgWriteIndexSlot struct{}

type mysqlBgWriteBuildFlight struct {
	done chan struct{}
}

type mysqlBgWriteIndex struct {
	mu          sync.Mutex
	setKey      uint64
	built       bool
	inFlight    map[uint64]*mysqlBgWriteBuildFlight
	byShape     map[mysqlBgWriteShapeKey][]*models.Mock
	bgWordSkels map[mysqlBgWriteShapeKey]map[string]struct{}
	usedSeq     map[string]uint64
	nextSeq     uint64
}

func (idx *mysqlBgWriteIndex) resetLocked() {
	idx.built = false
	idx.byShape = nil
	idx.bgWordSkels = nil
	idx.usedSeq = nil
	idx.nextSeq = 0
	idx.setKey = 0
}

func (idx *mysqlBgWriteIndex) invalidateIfStale(target integrations.MockMemDb) bool {
	curKey := mysqlNoticeSetKey(target)
	idx.mu.Lock()
	if !idx.built {
		idx.mu.Unlock()
		return true
	}
	if curKey == 0 || !integrations.KeptGeneration(curKey) || curKey != idx.setKey {
		idx.resetLocked()
		idx.mu.Unlock()
		return true
	}
	idx.mu.Unlock()
	return false
}

func (idx *mysqlBgWriteIndex) armWhenRestaged(mockDb integrations.MockMemDb, _ uint64) {
	target := unwrapMySQLRootMockDb(mockDb)
	if target == nil {
		return
	}
	var inArm atomic.Bool
	inArm.Store(true)
	integrations.WhenRestaged(target, mysqlBgWriteIndexSlot{}, func() {
		if !idx.invalidateIfStale(target) && !inArm.Load() {
			idx.armWhenRestaged(target, 0)
		}
	})
	inArm.Store(false)
	idx.invalidateIfStale(target)
}

func getMySQLBgWriteIndex(mockDb integrations.MockMemDb) *mysqlBgWriteIndex {
	if mockDb == nil {
		return nil
	}
	target := unwrapMySQLRootMockDb(mockDb)
	if target == nil {
		return nil
	}
	v, ok := integrations.Keep(target, mysqlBgWriteIndexSlot{}, func() any {
		return &mysqlBgWriteIndex{}
	})
	if !ok {
		return nil
	}
	idx, _ := v.(*mysqlBgWriteIndex)
	return idx
}

func mysqlWriteShapeOfMock(m *models.Mock, gate *strictGate) (mysqlBgWriteShapeKey, bool) {
	if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) != 1 || len(m.Spec.MySQLResponses) != 1 {
		return mysqlBgWriteShapeKey{}, false
	}
	req := m.Spec.MySQLRequests[0]
	if req.Header == nil {
		return mysqlBgWriteShapeKey{}, false
	}
	switch req.Header.Type {
	case comQuery:
		qp, ok := req.Message.(*mysql.QueryPacket)
		if !ok || qp == nil || qp.Query == "" {
			return mysqlBgWriteShapeKey{}, false
		}
		id := sqlStatementIdentity(qp.Query)
		if id == "" || sqlIsReadOnly(id) {
			return mysqlBgWriteShapeKey{}, false
		}
		sh := extractQueryShape(id)
		if sh == nil || !sh.ok || sh.template == "" {
			return mysqlBgWriteShapeKey{}, false
		}
		return mysqlBgWriteShapeKey{
			reqType: comQuery,
			shape:   sh.template,
		}, true

	case comStmtExecute:
		ep, ok := req.Message.(*mysql.StmtExecutePacket)
		if !ok || ep == nil {
			return mysqlBgWriteShapeKey{}, false
		}
		recSQL := ""
		if gate != nil {
			recSQL = gate.queries[m]
		}
		if recSQL == "" {
			if stored := req.StoredQuery(); stored != "" {
				recSQL = sqlStatementIdentity(stored)
			}
		}
		if recSQL == "" || sqlIsReadOnly(recSQL) {
			return mysqlBgWriteShapeKey{}, false
		}
		return mysqlBgWriteShapeKey{
			reqType:  comStmtExecute,
			shape:    foldKey(recSQL),
			paramLen: len(ep.Parameters),
		}, true
	default:
		return mysqlBgWriteShapeKey{}, false
	}
}

func mysqlWriteShapeOfLive(req mysql.Request, liveSQL string, liveStatementParams int) (mysqlBgWriteShapeKey, bool) {
	if req.Header == nil {
		return mysqlBgWriteShapeKey{}, false
	}
	if liveSQL == "" && req.Header.Type == comQuery {
		if qp, ok := req.Message.(*mysql.QueryPacket); ok && qp != nil && qp.Query != "" {
			liveSQL = sqlStatementIdentity(qp.Query)
		}
	}
	if liveSQL == "" || sqlIsReadOnly(liveSQL) {
		return mysqlBgWriteShapeKey{}, false
	}
	switch req.Header.Type {
	case comQuery:
		sh := extractQueryShape(liveSQL)
		if sh == nil || !sh.ok || sh.template == "" {
			return mysqlBgWriteShapeKey{}, false
		}
		return mysqlBgWriteShapeKey{
			reqType: comQuery,
			shape:   sh.template,
		}, true
	case comStmtExecute:
		ep, ok := req.Message.(*mysql.StmtExecutePacket)
		if !ok || ep == nil {
			return mysqlBgWriteShapeKey{}, false
		}
		liveParams := executeOwnParameters(ep, liveStatementParams)
		return mysqlBgWriteShapeKey{
			reqType:  comStmtExecute,
			shape:    foldKey(liveSQL),
			paramLen: len(liveParams),
		}, true
	default:
		return mysqlBgWriteShapeKey{}, false
	}
}

func mysqlFirstDifferingFieldForBgNotice(req mysql.Request, liveSQL string, liveStatementParams int, rec *models.Mock) string {
	if req.Header == nil || rec == nil || len(rec.Spec.MySQLRequests) == 0 {
		return "body.query"
	}
	switch req.Header.Type {
	case comQuery:
		liveShape := extractQueryShape(liveSQL)
		recSQL := queryMockSQL(rec)
		recShape := extractQueryShape(recSQL)
		if liveShape != nil && liveShape.ok && recShape != nil && recShape.ok && len(liveShape.literals) == len(recShape.literals) {
			for i := range liveShape.literals {
				if liveShape.literals[i] != recShape.literals[i] {
					return "body.query.literals." + strconv.Itoa(i)
				}
			}
		}
		return "body.query"
	case comStmtExecute:
		actExec, _ := req.Message.(*mysql.StmtExecutePacket)
		if actExec == nil {
			return "body.parameters"
		}
		liveParams := executeOwnParameters(actExec, liveStatementParams)
		for j := range rec.Spec.MySQLRequests {
			if expExec, ok := rec.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); ok && expExec != nil {
				recParams := expExec.Parameters[:recordedAttributesFrom(expExec, actExec, true, len(liveParams))]
				if len(recParams) == len(liveParams) {
					checkTypes := typesSentByBoth(expExec, actExec)
					for k := range liveParams {
						if !sameMySQLParamExact(recParams[k], liveParams[k], checkTypes) {
							return "body.parameters." + strconv.Itoa(k) + ".value"
						}
					}
				}
				break
			}
		}
		return "body.parameters"
	default:
		return "body.query"
	}
}

func noticeMySQLBgWriteShapeOnce(logger *zap.Logger, mockDb integrations.MockMemDb, shapeKey, field, sqlShape string) {
	if logger == nil || mockDb == nil || isProbeMockDb(mockDb) {
		return
	}
	if markMySQLDynamicNoticeOnce(logger, mockDb, "bgwrite:"+shapeKey) {
		logger.Info("mysql replay notice: background write shape served with changing value",
			zap.String("field", field),
			zap.String("statement", sqlShape))
	}
}

func (idx *mysqlBgWriteIndex) ensureBuilt(ctx context.Context, mockDb integrations.MockMemDb, gate *strictGate) map[mysqlBgWriteShapeKey][]*models.Mock {
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	setKey := mysqlNoticeSetKey(rootDb)
	cacheable := setKey != 0 && integrations.KeptGeneration(setKey)
	for {
		idx.mu.Lock()
		if idx.built && ((setKey == 0 && idx.setKey == 0) || (cacheable && idx.setKey == setKey)) {
			byShape := idx.byShape
			idx.mu.Unlock()
			return byShape
		}
		if cacheable {
			if f, waiting := idx.inFlight[setKey]; waiting {
				idx.mu.Unlock()
				if ctx == nil {
					<-f.done
				} else {
					select {
					case <-f.done:
					case <-ctx.Done():
						return nil
					}
				}
				continue
			}
			if idx.inFlight == nil {
				idx.inFlight = make(map[uint64]*mysqlBgWriteBuildFlight, 2)
			}
			f := &mysqlBgWriteBuildFlight{done: make(chan struct{})}
			idx.inFlight[setKey] = f
			idx.mu.Unlock()
			defer func(key uint64, fl *mysqlBgWriteBuildFlight) {
				idx.mu.Lock()
				if cur, ok := idx.inFlight[key]; ok && cur == fl {
					delete(idx.inFlight, key)
				}
				close(fl.done)
				idx.mu.Unlock()
			}(setKey, f)
			break
		}
		idx.mu.Unlock()
		break
	}
	seenName := make(map[string]struct{}, 32)
	seenPtr := make(map[*models.Mock]struct{}, 32)
	byShape := make(map[mysqlBgWriteShapeKey][]*models.Mock)
	tw, hasTW := rootDb.(integrations.TestWindows)

	addOutside := func(m *models.Mock, explicitlyUnowned bool) {
		if m == nil || m.Kind != models.MySQL {
			return
		}
		if _, dup := seenPtr[m]; dup {
			return
		}
		seenPtr[m] = struct{}{}
		if m.Name != "" {
			if _, dup := seenName[m.Name]; dup {
				return
			}
			seenName[m.Name] = struct{}{}
		}
		if mysqlOutsideWriteBelongsToAnyTestSetWide(rootDb, m) {
			return
		}
		if !explicitlyUnowned {
			// Require seeded recorded windows confirming the recording lies
			// strictly outside every recorded test window, OR an explicit
			// startup/worker scope marker.
			inScope := m.Spec.Metadata["scope"] == "startup" || m.Spec.Metadata["scope"] == "worker" ||
				integrations.IsWorkerScopeMock(rootDb, m.Name) || integrations.InBackground(rootDb, m.Name)
			if !inScope {
				if !hasTW || m.Spec.ReqTimestampMock.IsZero() {
					return
				}
				inside, known := tw.InRecordedTestWindow(m.Spec.ReqTimestampMock)
				if !known || inside {
					return
				}
			}
		}
		key, ok := mysqlWriteShapeOfMock(m, gate)
		if !ok {
			return
		}
		byShape[key] = append(byShape[key], m)
	}

	// 1. Explicit store-owned background/startup/worker recordings.
	for _, rec := range integrations.BackgroundRecordingsOf(rootDb, models.MySQL) {
		addOutside(rec.Mock, true)
	}
	for _, m := range integrations.Background(rootDb, models.MySQL) {
		addOutside(m, true)
	}
	for _, m := range integrations.SpentBackground(rootDb, models.MySQL) {
		addOutside(m, true)
	}
	// 2. Full recorded set filtered strictly to recordings outside all test windows.
	visitedSet := false
	var seenRangeNames map[string]struct{}
	whole, rangeErr := integrations.RangeRecordedSetRequestsOnly(rootDb, models.MySQL, func(name string, load func() (*models.Mock, error)) bool {
		if ctx != nil && ctx.Err() != nil {
			return false
		}
		visitedSet = true
		if m, err := load(); err == nil && m != nil {
			if name != "" {
				if seenRangeNames == nil {
					seenRangeNames = make(map[string]struct{}, 16)
				}
				seenRangeNames[name] = struct{}{}
			}
			addOutside(m, false)
		}
		return true
	})
	if !visitedSet || (rangeErr == nil && !whole) {
		_, _ = integrations.RangeAllRecordedSetRequestsOnly(rootDb, func(name string, load func() (*models.Mock, error)) bool {
			if ctx != nil && ctx.Err() != nil {
				return false
			}
			if name != "" && seenRangeNames != nil {
				if _, already := seenRangeNames[name]; already {
					return true
				}
			}
			if m, err := load(); err == nil && m != nil && m.Kind == models.MySQL {
				addOutside(m, false)
			}
			return true
		})
	}

	if ctx != nil && ctx.Err() != nil {
		return nil
	}

	bgWordSkels := make(map[mysqlBgWriteShapeKey]map[string]struct{}, len(byShape))
	for k := range byShape {
		list := byShape[k]
		sort.SliceStable(list, func(i, j int) bool {
			return mysqlOutsideOrderLess(list[i], list[j])
		})
		byShape[k] = list
		expectedLen := -1
		if k.reqType == comStmtExecute {
			expectedLen = k.paramLen
		}
		for _, m := range list {
			sk := mysqlWriteWordSkeletonMock(m, k.reqType, expectedLen)
			if sk == "" {
				continue
			}
			set := bgWordSkels[k]
			if set == nil {
				set = make(map[string]struct{}, 2)
				bgWordSkels[k] = set
			}
			set[sk] = struct{}{}
		}
	}

	idx.mu.Lock()
	if setKey != 0 && idx.setKey != 0 && idx.setKey != setKey {
		idx.usedSeq = nil
		idx.nextSeq = 0
	}
	idx.setKey = setKey
	idx.byShape = byShape
	idx.bgWordSkels = bgWordSkels
	idx.built = true
	if idx.usedSeq == nil {
		idx.usedSeq = make(map[string]uint64, 16)
	}
	idx.mu.Unlock()
	if setKey != 0 {
		idx.armWhenRestaged(mockDb, setKey)
	}
	return byShape
}

func (idx *mysqlBgWriteIndex) wordSkeletonsFor(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	key mysqlBgWriteShapeKey,
) map[string]struct{} {
	idx.ensureBuilt(ctx, mockDb, gate)
	idx.mu.Lock()
	skels := idx.bgWordSkels[key]
	idx.mu.Unlock()
	return skels
}

func (idx *mysqlBgWriteIndex) hasShape(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	key mysqlBgWriteShapeKey,
) bool {
	byShape := idx.ensureBuilt(ctx, mockDb, gate)
	return len(byShape[key]) > 0
}

// mysqlBgWriteFixedSlotsFit verifies that:
//  1. Every literal/parameter slot that is constant across ALL outside
//     recordings of this shape either equals the live value OR is a dynamic
//     clock/app-minted value (preventing e.g. WHERE tenant_id='system' from
//     answering a test's WHERE tenant_id='victim' write).
//  2. No differing live value is known from the open test's inbound request
//     (preventing a test's own write from being swallowed as background).
func mysqlBgWriteFixedSlotsFit(
	mockDb integrations.MockMemDb,
	req mysql.Request,
	liveSQL string,
	liveStatementParams int,
	outside []*models.Mock,
) bool {
	if len(outside) < 2 || req.Header == nil {
		return false
	}
	baseOpts := newMySQLDynamicValBaseOpts(nil, mockDb)
	switch req.Header.Type {
	case comQuery:
		liveShape := extractQueryShape(liveSQL)
		if liveShape == nil || !liveShape.ok {
			return true
		}
		n := len(liveShape.literals)
		if n == 0 {
			return true
		}
		firstVals := make([]string, n)
		varies := make([]bool, n)
		haveFirst := false
		for _, m := range outside {
			rs := extractQueryShape(queryMockSQL(m))
			if rs == nil || !rs.ok || len(rs.literals) != n {
				continue
			}
			if !haveFirst {
				copy(firstVals, rs.literals)
				haveFirst = true
				continue
			}
			for k := 0; k < n; k++ {
				if rs.literals[k] != firstVals[k] {
					varies[k] = true
				}
			}
		}
		if !haveFirst {
			return true
		}
		for k := 0; k < n; k++ {
			lv := liveShape.literals[k]
			if lv != firstVals[k] && mysqlLiveValueKnownFromInbound(mockDb, baseOpts, lv) {
				return false
			}
			if !varies[k] && lv != firstVals[k] {
				if !mysqlValueLooksLikeClockDateOrTime(firstVals[k]) || !mysqlValueLooksLikeClockDateOrTime(lv) {
					return false
				}
			}
		}
		return true

	case comStmtExecute:
		actExec, _ := req.Message.(*mysql.StmtExecutePacket)
		if actExec == nil {
			return true
		}
		liveParams := executeOwnParameters(actExec, liveStatementParams)
		n := len(liveParams)
		if n == 0 {
			return true
		}
		firstParams := make([]mysql.Parameter, n)
		varies := make([]bool, n)
		haveFirst := false
		for _, m := range outside {
			var expExec *mysql.StmtExecutePacket
			for j := range m.Spec.MySQLRequests {
				if ep, ok := m.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); ok && ep != nil {
					expExec = ep
					break
				}
			}
			if expExec == nil {
				continue
			}
			rp := expExec.Parameters[:recordedAttributesFrom(expExec, actExec, true, n)]
			if len(rp) != n {
				continue
			}
			if !haveFirst {
				copy(firstParams, rp)
				haveFirst = true
				continue
			}
			for k := 0; k < n; k++ {
				if !sameMySQLParamExact(rp[k], firstParams[k], false) {
					varies[k] = true
				}
			}
		}
		if !haveFirst {
			return true
		}
		for k := 0; k < n; k++ {
			if sameMySQLParamExact(firstParams[k], liveParams[k], false) {
				continue
			}
			ls, lOK := rawMySQLParamScalarText(liveParams[k].Value)
			if lOK && mysqlLiveValueKnownFromInbound(mockDb, baseOpts, ls) {
				return false
			}
			if !varies[k] {
				rs, rOK := rawMySQLParamScalarText(firstParams[k].Value)
				if !rOK || !lOK || !mysqlValueLooksLikeClockDateOrTime(rs) || !mysqlValueLooksLikeClockDateOrTime(ls) {
					return false
				}
			}
		}
		return true
	}
	return true
}

func pickMySQLInTestBackgroundWrite(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	req mysql.Request,
	liveSQL string,
	liveStatementParams int,
	decodeCtx *wire.DecodeContext,
	cands []*models.Mock,
	testsOwn func(*models.Mock) bool,
	writeRepeatRefused bool,
) (picked *models.Mock, consume bool) {
	if ctx != nil && ctx.Err() != nil {
		return nil, false
	}
	if writeRepeatRefused || mockDb == nil || integrations.IsOutsideTest(mockDb) || isMySQLLearnRound(ctx) || integrations.MockReplaySession(mockDb) {
		return nil, false
	}
	shapeKey, ok := mysqlWriteShapeOfLive(req, liveSQL, liveStatementParams)
	if !ok {
		return nil, false
	}
	idx := getMySQLBgWriteIndex(mockDb)
	if idx == nil {
		return nil, false
	}
	byShape := idx.ensureBuilt(ctx, mockDb, gate)
	rawOutside := byShape[shapeKey]

	// Also merge any explicitly outside recordings present in cands (defensive for
	// unit tests that stage mocks only in the session pool without RangeRecordedSet).
	inCands := make(map[string]*models.Mock, len(cands))
	seenOut := make(map[string]struct{}, len(rawOutside))
	var outside []*models.Mock
	for _, m := range rawOutside {
		if m == nil || !mysqlMockMatchesLiveWHO(mockDb, m, decodeCtx) {
			continue
		}
		if decodeCtx != nil && decodeCtx.InTx {
			if status, known := answeredStatus(m); known && status != 0 && status&serverStatusInTrans == 0 {
				continue
			}
		}
		if testsOwn != nil && testsOwn(m) {
			continue
		}
		if m.Name != "" {
			seenOut[m.Name] = struct{}{}
		}
		outside = append(outside, m)
	}
	var ownUnused []*models.Mock
	for _, m := range cands {
		if m == nil || len(m.Spec.MySQLResponses) != 1 {
			continue
		}
		if m.Name != "" {
			inCands[m.Name] = m
		}
		if !mysqlMockMatchesLiveWHO(mockDb, m, decodeCtx) {
			continue
		}
		candShape, cok := mysqlWriteShapeOfMock(m, gate)
		if !cok || candShape != shapeKey {
			continue
		}
		if testsOwn != nil && testsOwn(m) {
			if !isMySQLMockServedInReplay(mockDb, m.Name) {
				ownUnused = append(ownUnused, m)
			}
			continue
		}
		if m.Name != "" {
			if _, dup := seenOut[m.Name]; dup {
				continue
			}
		}
		if mysqlMockExplicitlyOutsideTest(mockDb, m) && !mysqlOutsideWriteBelongsToAnyTest(mockDb, m) {
			if m.Name != "" {
				seenOut[m.Name] = struct{}{}
			}
			outside = append(outside, m)
		}
	}

	// Strictly require at least TWO recordings belonging to NO test, ALL with
	// equal MySQL OK receipt answers (LastInsertID == 0, ignoring only Warnings
	// and StatusFlags).
	if len(outside) < 2 {
		return nil, false
	}
	outside = orderMySQLCandsByOwnAuth(mockDb, outside, decodeCtx)
	ref := outside[0]
	if _, okRef := mysqlPureOKReceipt(ref); !okRef {
		return nil, false
	}
	for i := 1; i < len(outside); i++ {
		if !mysqlWriteAnswersEqualIgnoringReceipt(ref, outside[i]) {
			return nil, false
		}
	}
	if !mysqlBgWriteFixedSlotsFit(mockDb, req, liveSQL, liveStatementParams, outside) {
		return nil, false
	}

	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	noticeKey := shapeKey.reqType + ":" + shapeKey.shape + ":" + strconv.Itoa(shapeKey.paramLen) + ":" + liveDB + ":" + liveUser
	emitNotice := func(chosen *models.Mock) {
		field := mysqlFirstDifferingFieldForBgNotice(req, liveSQL, liveStatementParams, chosen)
		noticeMySQLBgWriteShapeOnce(logger, mockDb, noticeKey, field, sqlLogShape(liveSQL))
		mysqlNoticeIfRenamedServed(logger, mockDb, chosen, decodeCtx)
	}

	// Order 1: Open test's own unused recording of this shape (must also carry
	// the same receipt-equal answer).
	if len(ownUnused) > 0 {
		sort.SliceStable(ownUnused, func(i, j int) bool {
			return mysqlOutsideOrderLess(ownUnused[i], ownUnused[j])
		})
		for _, m := range ownUnused {
			if mysqlWriteAnswersEqualIgnoringReceipt(ref, m) {
				emitNotice(m)
				return m, true
			}
		}
	}

	// Order 2 & 3: Unused recording of no test first (in recorded order), then
	// the used recording of no test that was used longest ago (LRU).
	idx.mu.Lock()
	if idx.usedSeq == nil {
		idx.usedSeq = make(map[string]uint64, len(outside))
	}
	var unusedPick *models.Mock
	var lruPick *models.Mock
	lruSeq := ^uint64(0)
	for _, m := range outside {
		seq, tracked := idx.usedSeq[m.Name]
		used := tracked || isMySQLMockServedInReplay(mockDb, m.Name) || isMySQLOutsideMockUsed(mockDb, m.Name)
		if !used {
			if unusedPick == nil {
				unusedPick = m
			}
			continue
		}
		if seq < lruSeq {
			lruSeq = seq
			lruPick = m
		}
	}
	var chosen *models.Mock
	var shouldConsume bool
	if unusedPick != nil {
		chosen = unusedPick
		idx.nextSeq++
		idx.usedSeq[chosen.Name] = idx.nextSeq
		if cand, ok := inCands[chosen.Name]; ok && cand != nil {
			chosen = cand
			shouldConsume = true
		}
	} else if lruPick != nil {
		chosen = lruPick
		idx.nextSeq++
		idx.usedSeq[chosen.Name] = idx.nextSeq
		shouldConsume = false
	}
	idx.mu.Unlock()

	if chosen == nil {
		return nil, false
	}
	if !shouldConsume {
		markMySQLMockServedInReplay(mockDb, chosen, true, true, false)
	}
	emitNotice(chosen)
	return chosen, shouldConsume
}

// tryMySQLInTestExactGapWrite resolves the race where an overlapping gap write
// runs slightly late into the next open test's window and consumes that test's
// own exact write mock, leaving the test's own identical write facing an empty
// per-test pool while the gap's unused exact outside-of-test write recording
// remains free on Ledger 1. It requires:
//   - exact serving inside an open test (never mock replay or learn round);
//   - an exact own write mock for this exact command was already spent in this
//     open test (len(spentOwn) > 0);
//   - an unused outside-of-test recording belonging to NO test matches the
//     exact command fingerprint (SQL + parameters) and live DB/user;
//   - one-shot atomic Ledger-1 claim via claimMySQLOutsideMock so the gap
//     recording can never be served a second time (neither in-test nor outside).
func tryMySQLInTestExactGapWrite(
	ctx context.Context,
	logger *zap.Logger,
	req mysql.Request,
	mockDb integrations.MockMemDb,
	decodeCtx *wire.DecodeContext,
	noiseEngine *mocknoise.Engine,
	userBodyNoise map[string][]string,
	own []*models.Mock,
) (*mysql.Response, bool) {
	if ctx != nil && ctx.Err() != nil {
		return nil, false
	}
	if mockDb == nil || req.Header == nil || !integrations.ExactServing(mockDb) || !mysqlExactMatching(mockDb) ||
		integrations.IsOutsideTest(mockDb) || integrations.OutsideTestView(mockDb) ||
		integrations.MockReplaySession(mockDb) || isMySQLLearnRound(ctx) ||
		(noiseEngine != nil && noiseEngine.StrictEnabled()) {
		return nil, false
	}
	if req.Header.Type != comQuery && req.Header.Type != comStmtExecute {
		return nil, false
	}
	if !mysqlCommandIsWrite(req, decodeCtx) {
		return nil, false
	}
	repeats := ownRepeats(ctx, req, mockDb, own, decodeCtx, noiseEngine, userBodyNoise, 0)
	if len(repeats) == 0 {
		return nil, false
	}
	ownConsumedByOtherConn := false
	for _, r := range repeats {
		if r != nil && wasMySQLMockServedByOtherConn(mockDb, r.Name, decodeCtx) {
			ownConsumedByOtherConn = true
			break
		}
	}
	liveKey, keyOK := mysqlCommandKey(req, decodeCtx, "", "")
	if !keyOK {
		return nil, false
	}
	var liveSQL string
	liveStatementParams := -1
	switch req.Header.Type {
	case comQuery:
		if qp, _ := req.Message.(*mysql.QueryPacket); qp != nil {
			liveSQL = sqlStatementIdentity(qp.Query)
		}
	case comStmtExecute:
		if ep, _ := req.Message.(*mysql.StmtExecutePacket); ep != nil && decodeCtx != nil {
			if q := decodeCtx.StmtIDToQuery[ep.StatementID]; q != "" {
				liveSQL = sqlStatementIdentity(q)
			}
			if ps := decodeCtx.PreparedStatements[ep.StatementID]; ps != nil {
				liveStatementParams = int(ps.NumParams)
			}
		}
	}
	shapeKey, shapeOK := mysqlWriteShapeOfLive(req, liveSQL, liveStatementParams)
	if !shapeOK {
		return nil, false
	}
	idx := getMySQLBgWriteIndex(mockDb)
	if idx == nil {
		return nil, false
	}
	byShape := idx.ensureBuilt(ctx, mockDb, nil)
	cands := orderMySQLCandsByOwnAuth(mockDb, byShape[shapeKey], decodeCtx)
	for _, m := range cands {
		if m == nil || len(m.Spec.MySQLResponses) == 0 || m.Name == "" {
			continue
		}
		if !isConsumablePerTestMock(m) {
			continue
		}
		if !isMySQLOutsideChangedUsed(mockDb, m.Name) && !ownConsumedByOtherConn {
			continue
		}
		if mysqlOutsideWriteBelongsToAnyTest(mockDb, m) {
			continue
		}
		if isMySQLOutsideMockUsed(mockDb, m.Name) {
			continue
		}
		if !mysqlMockMatchesLiveWHO(mockDb, m, decodeCtx) {
			continue
		}
		if authField, _, _ := mysqlOwnAuthRefusalDiffForCall(mockDb, m, decodeCtx, &req, liveSQL); authField != "" {
			continue
		}
		rk, rOK := mysqlRecordedCallKey(m)
		if !rOK || rk != liveKey {
			continue
		}
		if !claimMySQLOutsideMock(mockDb, m.Name) {
			continue
		}
		return bindPreparedStmtResponse(logger, logger != nil && logger.Core().Enabled(zap.DebugLevel), req, &m.Spec.MySQLResponses[0], decodeCtx), true
	}
	return nil, false
}
