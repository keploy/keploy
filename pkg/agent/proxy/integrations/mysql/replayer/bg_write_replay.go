package replayer

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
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
	if m == nil {
		return nil, false
	}
	if m.HasSpilledResponse() {
		hm, err := ensureMySQLMockHydrated(m)
		if err != nil || hm == nil {
			return nil, false
		}
		m = hm
	}
	if len(m.Spec.MySQLResponses) != 1 {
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

type mysqlBareOKReceiptKey struct {
	affectedRows uint64
	info         string
}

const (
	mysqlBgShapeModeFull uint8 = iota + 1
	mysqlBgShapeModeSkel
	mysqlBgShapeModeHas
)

type mysqlBgWriteShapeMeta struct {
	count          int
	allEqualOK     bool
	allSameAuth    bool
	ref            *models.Mock
	refDB          string
	refUser        string
	refConn        string
	names          map[string]struct{}
	bareOKReceipts map[mysqlBareOKReceiptKey]struct{}
	firstVals      []string
	firstParams    []mysql.Parameter
	varies         []bool
	slotNoised     []bool
	haveFirst      bool
}

type mysqlBgWriteShapeFlightKey struct {
	setKey uint64
	shape  mysqlBgWriteShapeKey
	mode   uint8
}

type mysqlBgWriteIndex struct {
	mu            sync.Mutex
	setKey        uint64
	built         bool
	builtAll      bool
	builtShapes   map[mysqlBgWriteShapeKey]bool
	inFlight      map[uint64]*mysqlBgWriteBuildFlight
	shapeFlight   map[mysqlBgWriteShapeFlightKey]*mysqlBgWriteBuildFlight
	byShape       map[mysqlBgWriteShapeKey][]*models.Mock
	shapeMeta     map[mysqlBgWriteShapeKey]*mysqlBgWriteShapeMeta
	bgWordSkels   map[mysqlBgWriteShapeKey]map[string]struct{}
	shapeLoaded   map[mysqlBgWriteShapeKey]bool
	skelLoaded    map[mysqlBgWriteShapeKey]bool
	hasShapeCache map[mysqlBgWriteShapeKey]bool
	usedSeq       map[string]uint64
	nextSeq       uint64
}

func (idx *mysqlBgWriteIndex) resetLocked() {
	idx.built = false
	idx.builtAll = false
	idx.builtShapes = nil
	idx.byShape = nil
	idx.shapeMeta = nil
	idx.bgWordSkels = nil
	idx.shapeLoaded = nil
	idx.skelLoaded = nil
	idx.hasShapeCache = nil
	idx.usedSeq = nil
	idx.nextSeq = 0
	idx.setKey = 0
}

func (idx *mysqlBgWriteIndex) invalidateIfStale(target integrations.MockMemDb) bool {
	curKey := mysqlNoticeSetKey(target)
	idx.mu.Lock()
	if !idx.built && !idx.builtAll && len(idx.builtShapes) == 0 && len(idx.shapeLoaded) == 0 && len(idx.skelLoaded) == 0 && len(idx.hasShapeCache) == 0 {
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
	if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) != 1 || (len(m.Spec.MySQLResponses) != 1 && !m.HasSpilledResponse()) {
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

func mysqlBgShapeColdKeys(reqType, liveSQL string) []string {
	if liveSQL == "" {
		return nil
	}
	id := sqlStatementIdentity(liveSQL)
	if id == "" {
		return nil
	}
	var keys []string
	switch reqType {
	case comQuery:
		if masked := maskSQLLiterals(id); masked != "" {
			keys = append(keys, mysqlShapeQueryKeyPrefix+masked)
		}
	case comStmtExecute:
		if masked := maskSQLLiterals(id); masked != "" {
			keys = append(keys, mysqlShapeExecKeyPrefix+foldKey(masked))
		}
		stmtFold := foldKey(id)
		if stmtFold != "" {
			keys = append(keys, keyExecute+stmtFold)
		}
	}
	return keys
}

func updateMySQLBgWriteShapeMeta(meta *mysqlBgWriteShapeMeta, k mysqlBgWriteShapeKey, m *models.Mock) *mysqlBgWriteShapeMeta {
	if m == nil {
		return meta
	}
	if meta == nil {
		meta = &mysqlBgWriteShapeMeta{
			allSameAuth: true,
			names:       make(map[string]struct{}, 4),
		}
	}
	meta.count++
	if m.Name != "" {
		meta.names[m.Name] = struct{}{}
	}
	if okPkt, isOK := mysqlPureOKReceipt(m); isOK && okPkt != nil && okPkt.LastInsertID == 0 {
		if meta.bareOKReceipts == nil {
			meta.bareOKReceipts = make(map[mysqlBareOKReceiptKey]struct{}, 2)
		}
		meta.bareOKReceipts[mysqlBareOKReceiptKey{
			affectedRows: okPkt.AffectedRows,
			info:         okPkt.Info,
		}] = struct{}{}
	}
	if meta.ref == nil {
		meta.ref = m
		meta.refDB = m.Spec.Metadata["database"]
		meta.refUser = m.Spec.Metadata["user"]
		meta.refConn = m.Spec.Metadata["connID"]
		_, okRef := mysqlPureOKReceipt(m)
		meta.allEqualOK = okRef
	} else {
		prevRef := meta.ref
		if mysqlOutsideOrderLess(m, meta.ref) {
			meta.ref = m
		}
		if meta.allEqualOK && !mysqlWriteAnswersEqualIgnoringReceipt(prevRef, m) {
			meta.allEqualOK = false
		}
		sameConn := (meta.refDB != "" || meta.refUser != "") || m.Spec.Metadata["connID"] == meta.refConn
		if meta.allSameAuth && (m.Spec.Metadata["database"] != meta.refDB || m.Spec.Metadata["user"] != meta.refUser || !sameConn) {
			meta.allSameAuth = false
		}
	}
	switch k.reqType {
	case comQuery:
		rs := extractQueryShape(queryMockSQL(m))
		if rs != nil && rs.ok {
			if !meta.haveFirst {
				meta.firstVals = append([]string(nil), rs.literals...)
				meta.varies = make([]bool, len(rs.literals))
				meta.slotNoised = make([]bool, len(rs.literals))
				meta.haveFirst = true
			} else if len(rs.literals) == len(meta.firstVals) {
				for j := range meta.firstVals {
					if rs.literals[j] != meta.firstVals[j] {
						meta.varies[j] = true
					}
				}
			}
			if len(m.Spec.ReqBodyNoise) > 0 {
				for j := range meta.slotNoised {
					if !meta.slotNoised[j] && mysqlMockSlotMarkedNoise(m, true, j) {
						meta.slotNoised[j] = true
					}
				}
			}
		}
	case comStmtExecute:
		var expExec *mysql.StmtExecutePacket
		for j := range m.Spec.MySQLRequests {
			if ep, ok := m.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); ok && ep != nil {
				expExec = ep
				break
			}
		}
		if expExec != nil && len(expExec.Parameters) >= k.paramLen {
			rp := expExec.Parameters[:k.paramLen]
			if !meta.haveFirst {
				meta.firstParams = append([]mysql.Parameter(nil), rp...)
				meta.varies = make([]bool, len(rp))
				meta.slotNoised = make([]bool, len(rp))
				meta.haveFirst = true
			} else {
				for j := range meta.firstParams {
					if !sameMySQLParamExact(rp[j], meta.firstParams[j], false) {
						meta.varies[j] = true
					}
				}
			}
			if len(m.Spec.ReqBodyNoise) > 0 {
				for j := range meta.slotNoised {
					if !meta.slotNoised[j] && mysqlMockSlotMarkedNoise(m, false, j) {
						meta.slotNoised[j] = true
					}
				}
			}
		}
	}
	return meta
}

func mysqlBgMockIsOutside(rootDb integrations.MockMemDb, tw integrations.TestWindows, hasTW bool, m *models.Mock, explicitlyUnowned bool) bool {
	if m == nil || m.Kind != models.MySQL {
		return false
	}
	if mysqlOutsideWriteBelongsToAnyTestSetWide(rootDb, m) {
		return false
	}
	if !explicitlyUnowned {
		inScope := m.Spec.Metadata["scope"] == "startup" || m.Spec.Metadata["scope"] == "worker" ||
			integrations.IsWorkerScopeMock(rootDb, m.Name) || integrations.InBackground(rootDb, m.Name)
		if !inScope {
			if !hasTW || m.Spec.ReqTimestampMock.IsZero() {
				return false
			}
			inside, known := tw.InRecordedTestWindow(m.Spec.ReqTimestampMock)
			if !known || inside {
				return false
			}
		}
	}
	return true
}

// ensureShapeBuilt populates compact metadata and word skeletons for targetKey
// without retaining any []*models.Mock slices on idx. When the store supports
// RangeRecordedSetByKeys it streams ONLY the recordings matching targetKey's
// shape keys (skipping unrelated reads/shapes), falling back to a single
// streaming full-set pass when key lookup is unavailable.
func (idx *mysqlBgWriteIndex) ensureShapeBuilt(ctx context.Context, mockDb integrations.MockMemDb, gate *strictGate, targetKey mysqlBgWriteShapeKey, liveSQL string) (*mysqlBgWriteShapeMeta, map[string]struct{}) {
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	setKey := mysqlNoticeSetKey(rootDb)
	cacheable := setKey != 0 && integrations.KeptGeneration(setKey)
	coldKeys := mysqlBgShapeColdKeys(targetKey.reqType, liveSQL)

	if len(coldKeys) > 0 {
		sfKey := mysqlBgWriteShapeFlightKey{setKey: setKey, shape: targetKey}
		var myFlight *mysqlBgWriteBuildFlight
		for {
			idx.mu.Lock()
			sameSet := (setKey == 0 && idx.setKey == 0) || (cacheable && idx.setKey == setKey)
			if sameSet && (idx.builtAll || idx.builtShapes[targetKey]) {
				meta := idx.shapeMeta[targetKey]
				skels := idx.bgWordSkels[targetKey]
				idx.mu.Unlock()
				return meta, skels
			}
			if cacheable {
				if f, waiting := idx.shapeFlight[sfKey]; waiting {
					idx.mu.Unlock()
					if ctx == nil {
						<-f.done
					} else {
						select {
						case <-f.done:
						case <-ctx.Done():
							return nil, nil
						}
					}
					continue
				}
				if idx.shapeFlight == nil {
					idx.shapeFlight = make(map[mysqlBgWriteShapeFlightKey]*mysqlBgWriteBuildFlight, 4)
				}
				myFlight = &mysqlBgWriteBuildFlight{done: make(chan struct{})}
				idx.shapeFlight[sfKey] = myFlight
				idx.mu.Unlock()
				break
			}
			idx.mu.Unlock()
			break
		}
		if myFlight != nil {
			defer func(fk mysqlBgWriteShapeFlightKey, fl *mysqlBgWriteBuildFlight) {
				idx.mu.Lock()
				if cur, ok := idx.shapeFlight[fk]; ok && cur == fl {
					delete(idx.shapeFlight, fk)
				}
				close(fl.done)
				idx.mu.Unlock()
			}(sfKey, myFlight)
		}

		seenName := make(map[string]struct{}, 32)
		seenPtr := make(map[*models.Mock]struct{}, 32)
		tw, hasTW := rootDb.(integrations.TestWindows)
		var meta *mysqlBgWriteShapeMeta
		var skels map[string]struct{}
		expectedLen := -1
		if targetKey.reqType == comStmtExecute {
			expectedLen = targetKey.paramLen
		}
		addOne := func(m *models.Mock, explicitlyUnowned bool) {
			if m == nil || m.Kind != models.MySQL {
				return
			}
			if m.Name != "" {
				if _, dup := seenName[m.Name]; dup {
					return
				}
				seenName[m.Name] = struct{}{}
			} else {
				if _, dup := seenPtr[m]; dup {
					return
				}
				seenPtr[m] = struct{}{}
			}
			if !mysqlBgMockIsOutside(rootDb, tw, hasTW, m, explicitlyUnowned) {
				return
			}
			k, ok := mysqlWriteShapeOfMock(m, gate)
			if !ok || k != targetKey {
				return
			}
			meta = updateMySQLBgWriteShapeMeta(meta, k, m)
			if sk := mysqlWriteWordSkeletonMock(m, k.reqType, expectedLen); sk != "" {
				if skels == nil {
					skels = make(map[string]struct{}, 2)
				}
				skels[sk] = struct{}{}
			}
		}
		for _, rec := range integrations.BackgroundRecordingsOf(rootDb, models.MySQL) {
			addOne(rec.Mock, true)
		}
		for _, m := range integrations.Background(rootDb, models.MySQL) {
			addOne(m, true)
		}
		for _, m := range integrations.SpentBackground(rootDb, models.MySQL) {
			addOne(m, true)
		}
		usedIdx, keyErr := integrations.RangeRecordedSetByKeys(rootDb, models.MySQL, coldKeys, func(name string, load func() (*models.Mock, error)) bool {
			if ctx != nil && ctx.Err() != nil {
				return false
			}
			if name != "" {
				if _, dup := seenName[name]; dup {
					return true
				}
				if inPool, known := integrations.InPool(rootDb, &models.Mock{Name: name}); known && !inPool &&
					!integrations.InBackground(rootDb, name) && !integrations.IsWorkerScopeMock(rootDb, name) {
					return true
				}
			}
			if m, err := load(); err == nil && m != nil {
				addOne(m, false)
			}
			return true
		})
		if ctx != nil && ctx.Err() != nil {
			return nil, nil
		}
		if usedIdx && keyErr == nil {
			wrote := false
			idx.mu.Lock()
			if idx.canWriteSetLocked(rootDb, setKey, cacheable) {
				idx.prepareSetWriteLocked(setKey)
				if idx.builtShapes == nil {
					idx.builtShapes = make(map[mysqlBgWriteShapeKey]bool, 4)
				}
				if idx.shapeMeta == nil {
					idx.shapeMeta = make(map[mysqlBgWriteShapeKey]*mysqlBgWriteShapeMeta, 4)
				}
				if idx.bgWordSkels == nil {
					idx.bgWordSkels = make(map[mysqlBgWriteShapeKey]map[string]struct{}, 4)
				}
				idx.builtShapes[targetKey] = true
				if meta != nil {
					idx.shapeMeta[targetKey] = meta
				}
				if len(skels) > 0 {
					idx.bgWordSkels[targetKey] = skels
				}
				wrote = true
			}
			idx.mu.Unlock()
			if wrote && setKey != 0 {
				idx.armWhenRestaged(mockDb, setKey)
			}
			return meta, skels
		}
	}

	idx.ensureBuiltAll(ctx, mockDb, gate)
	idx.mu.Lock()
	meta := idx.shapeMeta[targetKey]
	skels := idx.bgWordSkels[targetKey]
	idx.mu.Unlock()
	return meta, skels
}

func (idx *mysqlBgWriteIndex) ensureBuiltAll(ctx context.Context, mockDb integrations.MockMemDb, gate *strictGate) {
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	setKey := mysqlNoticeSetKey(rootDb)
	cacheable := setKey != 0 && integrations.KeptGeneration(setKey)
	for {
		idx.mu.Lock()
		if idx.builtAll && ((setKey == 0 && idx.setKey == 0) || (cacheable && idx.setKey == setKey)) {
			idx.mu.Unlock()
			return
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
						return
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
	shapeMeta := make(map[mysqlBgWriteShapeKey]*mysqlBgWriteShapeMeta)
	bgWordSkels := make(map[mysqlBgWriteShapeKey]map[string]struct{})
	tw, hasTW := rootDb.(integrations.TestWindows)

	addOutside := func(m *models.Mock, explicitlyUnowned bool) {
		if m == nil || m.Kind != models.MySQL {
			return
		}
		if m.Name != "" {
			if _, dup := seenName[m.Name]; dup {
				return
			}
			seenName[m.Name] = struct{}{}
		} else {
			if _, dup := seenPtr[m]; dup {
				return
			}
			seenPtr[m] = struct{}{}
		}
		if !mysqlBgMockIsOutside(rootDb, tw, hasTW, m, explicitlyUnowned) {
			return
		}
		key, ok := mysqlWriteShapeOfMock(m, gate)
		if !ok {
			return
		}
		shapeMeta[key] = updateMySQLBgWriteShapeMeta(shapeMeta[key], key, m)
		expectedLen := -1
		if key.reqType == comStmtExecute {
			expectedLen = key.paramLen
		}
		if sk := mysqlWriteWordSkeletonMock(m, key.reqType, expectedLen); sk != "" {
			set := bgWordSkels[key]
			if set == nil {
				set = make(map[string]struct{}, 2)
				bgWordSkels[key] = set
			}
			set[sk] = struct{}{}
		}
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
	// Use compact in-memory metadata (ReqTsNano + BgScope) to skip in-window
	// non-background recordings BEFORE any disk read or gob decode while
	// keeping zero-timestamp, background, worker, and unknown-window entries
	// for full addOutside inspection.
	skipMeta := func(meta integrations.RecordedSetEntryMeta) bool {
		if meta.Name != "" {
			if _, dup := seenName[meta.Name]; dup {
				return true
			}
		}
		if meta.BgScope || integrations.IsWorkerScopeMock(rootDb, meta.Name) || integrations.InBackground(rootDb, meta.Name) {
			return false
		}
		if meta.Name != "" {
			if inPool, known := integrations.InPool(rootDb, &models.Mock{Name: meta.Name}); known && !inPool {
				return true
			}
		}
		if !hasTW || meta.ReqTsNano == 0 {
			return false
		}
		inside, known := tw.InRecordedTestWindow(time.Unix(0, meta.ReqTsNano))
		return !known || inside
	}
	var seenRangeNames map[string]struct{}
	whole, rangeErr := integrations.RangeRecordedSetFilteredRequestsOnly(rootDb, models.MySQL, skipMeta, func(name string, load func() (*models.Mock, error)) bool {
		if ctx != nil && ctx.Err() != nil {
			return false
		}
		if name != "" {
			if _, dup := seenName[name]; dup {
				return true
			}
			if inPool, known := integrations.InPool(rootDb, &models.Mock{Name: name}); known && !inPool &&
				!integrations.InBackground(rootDb, name) && !integrations.IsWorkerScopeMock(rootDb, name) {
				return true
			}
		}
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
	if rangeErr == nil && !whole {
		_, _ = integrations.RangeAllRecordedSetRequestsOnly(rootDb, func(name string, load func() (*models.Mock, error)) bool {
			if ctx != nil && ctx.Err() != nil {
				return false
			}
			if name != "" {
				if _, dup := seenName[name]; dup {
					return true
				}
				if seenRangeNames != nil {
					if _, already := seenRangeNames[name]; already {
						return true
					}
				}
				if inPool, known := integrations.InPool(rootDb, &models.Mock{Name: name}); known && !inPool &&
					!integrations.InBackground(rootDb, name) && !integrations.IsWorkerScopeMock(rootDb, name) {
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
		return
	}

	wrote := false
	idx.mu.Lock()
	if idx.canWriteSetLocked(rootDb, setKey, cacheable) {
		idx.prepareSetWriteLocked(setKey)
		idx.shapeMeta = shapeMeta
		idx.bgWordSkels = bgWordSkels
		idx.builtAll = true
		wrote = true
	}
	idx.mu.Unlock()
	if wrote && setKey != 0 {
		idx.armWhenRestaged(mockDb, setKey)
	}
}

func buildMySQLBgWriteShapeMeta(key mysqlBgWriteShapeKey, list []*models.Mock) *mysqlBgWriteShapeMeta {
	var meta *mysqlBgWriteShapeMeta
	for _, m := range list {
		meta = updateMySQLBgWriteShapeMeta(meta, key, m)
	}
	return meta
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
		if idx.built && idx.sameSetLocked(setKey, cacheable) {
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
	shapeMeta := make(map[mysqlBgWriteShapeKey]*mysqlBgWriteShapeMeta)
	bgWordSkels := make(map[mysqlBgWriteShapeKey]map[string]struct{})
	tw, hasTW := rootDb.(integrations.TestWindows)
	addOutside := func(m *models.Mock, explicitlyUnowned bool) {
		if m == nil || m.Kind != models.MySQL {
			return
		}
		if m.Name != "" {
			if _, dup := seenName[m.Name]; dup {
				return
			}
			seenName[m.Name] = struct{}{}
		} else {
			if _, dup := seenPtr[m]; dup {
				return
			}
			seenPtr[m] = struct{}{}
		}
		if !mysqlBgMockIsOutside(rootDb, tw, hasTW, m, explicitlyUnowned) {
			return
		}
		key, ok := mysqlWriteShapeOfMock(m, gate)
		if !ok {
			return
		}
		byShape[key] = append(byShape[key], m)
		shapeMeta[key] = updateMySQLBgWriteShapeMeta(shapeMeta[key], key, m)
		expectedLen := -1
		if key.reqType == comStmtExecute {
			expectedLen = key.paramLen
		}
		if sk := mysqlWriteWordSkeletonMock(m, key.reqType, expectedLen); sk != "" {
			set := bgWordSkels[key]
			if set == nil {
				set = make(map[string]struct{}, 2)
				bgWordSkels[key] = set
			}
			set[sk] = struct{}{}
		}
	}
	for _, rec := range integrations.BackgroundRecordingsOf(rootDb, models.MySQL) {
		addOutside(rec.Mock, true)
	}
	for _, m := range integrations.Background(rootDb, models.MySQL) {
		addOutside(m, true)
	}
	for _, m := range integrations.SpentBackground(rootDb, models.MySQL) {
		addOutside(m, true)
	}
	skipMeta := func(meta integrations.RecordedSetEntryMeta) bool {
		if meta.Name != "" {
			if _, dup := seenName[meta.Name]; dup {
				return true
			}
		}
		if meta.BgScope || integrations.IsWorkerScopeMock(rootDb, meta.Name) || integrations.InBackground(rootDb, meta.Name) {
			return false
		}
		if meta.Name != "" {
			if inPool, known := integrations.InPool(rootDb, &models.Mock{Name: meta.Name}); known && !inPool {
				return true
			}
		}
		if !hasTW || meta.ReqTsNano == 0 {
			return false
		}
		inside, known := tw.InRecordedTestWindow(time.Unix(0, meta.ReqTsNano))
		return !known || inside
	}
	var seenRangeNames map[string]struct{}
	whole, rangeErr := integrations.RangeRecordedSetFilteredRequestsOnly(rootDb, models.MySQL, skipMeta, func(name string, load func() (*models.Mock, error)) bool {
		if ctx != nil && ctx.Err() != nil {
			return false
		}
		if name != "" {
			if _, dup := seenName[name]; dup {
				return true
			}
			if inPool, known := integrations.InPool(rootDb, &models.Mock{Name: name}); known && !inPool &&
				!integrations.InBackground(rootDb, name) && !integrations.IsWorkerScopeMock(rootDb, name) {
				return true
			}
		}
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
	if rangeErr == nil && !whole {
		_, _ = integrations.RangeAllRecordedSetRequestsOnly(rootDb, func(name string, load func() (*models.Mock, error)) bool {
			if ctx != nil && ctx.Err() != nil {
				return false
			}
			if name != "" {
				if _, dup := seenName[name]; dup {
					return true
				}
				if seenRangeNames != nil {
					if _, already := seenRangeNames[name]; already {
						return true
					}
				}
				if inPool, known := integrations.InPool(rootDb, &models.Mock{Name: name}); known && !inPool &&
					!integrations.InBackground(rootDb, name) && !integrations.IsWorkerScopeMock(rootDb, name) {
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
	for k, list := range byShape {
		if len(list) > 1 {
			sort.SliceStable(list, func(i, j int) bool {
				return mysqlOutsideOrderLess(list[i], list[j])
			})
			byShape[k] = list
		}
	}
	wrote := false
	idx.mu.Lock()
	if idx.canWriteSetLocked(rootDb, setKey, cacheable) {
		idx.prepareSetWriteLocked(setKey)
		idx.byShape = byShape
		idx.shapeMeta = shapeMeta
		idx.bgWordSkels = bgWordSkels
		idx.shapeLoaded = nil
		idx.skelLoaded = nil
		idx.hasShapeCache = nil
		idx.built = true
		idx.builtAll = true
		wrote = true
	}
	idx.mu.Unlock()
	if wrote && setKey != 0 {
		idx.armWhenRestaged(mockDb, setKey)
	}
	return byShape
}

func mysqlBgWriteLookupKeys(key mysqlBgWriteShapeKey) ([]string, bool) {
	if key.shape == "" {
		return nil, false
	}
	switch key.reqType {
	case comQuery:
		return []string{keyQueryWriteShape + key.shape}, true
	case comStmtExecute:
		return []string{keyExecute + key.shape, keyExecute + "<unnamed>"}, true
	default:
		return nil, false
	}
}

// scanShapeOutside streams outside/background MySQL write recordings matching
// key via the keyed, metadata-filtered, requests-only recorded-set index
// (visiting only entries indexed under key's SQL write shape, skipping
// in-window non-background recordings in compact RAM metadata before any disk
// decode). Returns usedKeyed=false if the store lacks a complete key index or
// drifted, so the caller can fall back cleanly to ensureBuilt.
func (idx *mysqlBgWriteIndex) scanShapeOutside(
	ctx context.Context,
	rootDb integrations.MockMemDb,
	gate *strictGate,
	key mysqlBgWriteShapeKey,
	onMatch func(*models.Mock) bool,
) (usedKeyed bool, canceled bool) {
	lookupKeys, ok := mysqlBgWriteLookupKeys(key)
	if !ok {
		return false, false
	}
	seenName := make(map[string]struct{}, 16)
	seenPtr := make(map[*models.Mock]struct{}, 16)
	tw, hasTW := rootDb.(integrations.TestWindows)

	stopped := false
	acceptOutside := func(m *models.Mock, explicitlyUnowned bool) bool {
		if m == nil || m.Kind != models.MySQL {
			return true
		}
		if _, dup := seenPtr[m]; dup {
			return true
		}
		seenPtr[m] = struct{}{}
		if m.Name != "" {
			if _, dup := seenName[m.Name]; dup {
				return true
			}
			seenName[m.Name] = struct{}{}
		}
		if mysqlOutsideWriteBelongsToAnyTestSetWide(rootDb, m) {
			return true
		}
		if !explicitlyUnowned {
			inScope := m.Spec.Metadata["scope"] == "startup" || m.Spec.Metadata["scope"] == "worker" ||
				integrations.IsWorkerScopeMock(rootDb, m.Name) || integrations.InBackground(rootDb, m.Name)
			if !inScope {
				if !hasTW || m.Spec.ReqTimestampMock.IsZero() {
					return true
				}
				inside, known := tw.InRecordedTestWindow(m.Spec.ReqTimestampMock)
				if !known || inside {
					return true
				}
			}
		}
		mkKey, sok := mysqlWriteShapeOfMock(m, gate)
		if !sok || mkKey != key {
			return true
		}
		if !onMatch(m) {
			stopped = true
			return false
		}
		return true
	}

	// 1. Explicit store-owned background/startup/worker recordings.
	for _, rec := range integrations.BackgroundRecordingsOf(rootDb, models.MySQL) {
		if !acceptOutside(rec.Mock, true) {
			return true, false
		}
	}
	for _, m := range integrations.Background(rootDb, models.MySQL) {
		if !acceptOutside(m, true) {
			return true, false
		}
	}
	for _, m := range integrations.SpentBackground(rootDb, models.MySQL) {
		if !acceptOutside(m, true) {
			return true, false
		}
	}

	// 2. Keyed + metadata-filtered requests-only recorded-set lookup for key.
	skipMeta := func(meta integrations.RecordedSetEntryMeta) bool {
		if meta.Name != "" {
			if _, dup := seenName[meta.Name]; dup {
				return true
			}
		}
		if meta.BgScope || integrations.IsWorkerScopeMock(rootDb, meta.Name) || integrations.InBackground(rootDb, meta.Name) {
			return false
		}
		if meta.Name != "" {
			if inPool, known := integrations.InPool(rootDb, &models.Mock{Name: meta.Name}); known && !inPool {
				return true
			}
		}
		if !hasTW || meta.ReqTsNano == 0 {
			return false
		}
		inside, known := tw.InRecordedTestWindow(time.Unix(0, meta.ReqTsNano))
		return !known || inside
	}
	usedIdx, rangeErr := integrations.RangeAllRecordedSetByKeysFilteredRequestsOnly(rootDb, models.MySQL, lookupKeys, skipMeta, func(name string, load func() (*models.Mock, error)) bool {
		if ctx != nil && ctx.Err() != nil {
			return false
		}
		if name != "" {
			if _, dup := seenName[name]; dup {
				return true
			}
			if inPool, known := integrations.InPool(rootDb, &models.Mock{Name: name}); known && !inPool &&
				!integrations.InBackground(rootDb, name) && !integrations.IsWorkerScopeMock(rootDb, name) {
				return true
			}
		}
		if m, err := load(); err == nil && m != nil {
			return acceptOutside(m, false)
		}
		return true
	})
	if ctx != nil && ctx.Err() != nil {
		return false, true
	}
	if stopped {
		return true, false
	}
	if rangeErr != nil || !usedIdx {
		return false, false
	}
	return true, false
}

func (idx *mysqlBgWriteIndex) sameSetLocked(setKey uint64, cacheable bool) bool {
	return (setKey == 0 && idx.setKey == 0) || (cacheable && idx.setKey == setKey)
}

func (idx *mysqlBgWriteIndex) enterShapeFlight(ctx context.Context, setKey uint64, cacheable bool, key mysqlBgWriteShapeKey, mode uint8, checkReady func() bool) (done func(), ready bool, canceled bool) {
	fk := mysqlBgWriteShapeFlightKey{setKey: setKey, shape: key, mode: mode}
	for {
		idx.mu.Lock()
		if checkReady() {
			idx.mu.Unlock()
			return nil, true, false
		}
		if cacheable {
			if f, waiting := idx.shapeFlight[fk]; waiting {
				idx.mu.Unlock()
				if ctx == nil {
					<-f.done
				} else {
					select {
					case <-f.done:
					case <-ctx.Done():
						return nil, false, true
					}
				}
				continue
			}
			if idx.shapeFlight == nil {
				idx.shapeFlight = make(map[mysqlBgWriteShapeFlightKey]*mysqlBgWriteBuildFlight, 4)
			}
			f := &mysqlBgWriteBuildFlight{done: make(chan struct{})}
			idx.shapeFlight[fk] = f
			idx.mu.Unlock()
			return func() {
				idx.mu.Lock()
				if cur, ok := idx.shapeFlight[fk]; ok && cur == f {
					delete(idx.shapeFlight, fk)
				}
				close(f.done)
				idx.mu.Unlock()
			}, false, false
		}
		idx.mu.Unlock()
		return func() {}, false, false
	}
}

// canWriteSetLocked reports whether a background scan begun for setKey is still
// the active generation on rootDb, preventing a stale pre-restage scan from
// wiping a newer test set's usedSeq or cached shapes.
func (idx *mysqlBgWriteIndex) canWriteSetLocked(rootDb integrations.MockMemDb, setKey uint64, cacheable bool) bool {
	curKey := mysqlNoticeSetKey(rootDb)
	if setKey == 0 {
		return curKey == 0 && idx.setKey == 0
	}
	return cacheable && curKey == setKey && integrations.KeptGeneration(setKey)
}

func (idx *mysqlBgWriteIndex) prepareSetWriteLocked(setKey uint64) {
	if setKey != 0 && idx.setKey != 0 && idx.setKey != setKey {
		idx.resetLocked()
	}
	idx.setKey = setKey
	if idx.usedSeq == nil {
		idx.usedSeq = make(map[string]uint64, 16)
	}
}

func (idx *mysqlBgWriteIndex) shapeEntriesFor(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	key mysqlBgWriteShapeKey,
) ([]*models.Mock, *mysqlBgWriteShapeMeta) {
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	setKey := mysqlNoticeSetKey(rootDb)
	cacheable := setKey != 0 && integrations.KeptGeneration(setKey)

	var cachedList []*models.Mock
	var cachedMeta *mysqlBgWriteShapeMeta
	release, ready, canceled := idx.enterShapeFlight(ctx, setKey, cacheable, key, mysqlBgShapeModeFull, func() bool {
		if idx.sameSetLocked(setKey, cacheable) && (idx.built || idx.shapeLoaded[key]) {
			cachedList = idx.byShape[key]
			cachedMeta = idx.shapeMeta[key]
			return true
		}
		return false
	})
	if ready {
		return cachedList, cachedMeta
	}
	if canceled {
		return nil, nil
	}
	released := false
	releaseOnce := func() {
		if !released {
			released = true
			release()
		}
	}
	defer releaseOnce()
	var list []*models.Mock
	usedKeyed, scanCanceled := idx.scanShapeOutside(ctx, rootDb, gate, key, func(m *models.Mock) bool {
		list = append(list, m)
		return true
	})
	if scanCanceled {
		return nil, nil
	}
	if !usedKeyed {
		releaseOnce()
		byShape := idx.ensureBuilt(ctx, mockDb, gate)
		return byShape[key], idx.metaFor(key)
	}
	if len(list) > 1 {
		sort.SliceStable(list, func(i, j int) bool {
			return mysqlOutsideOrderLess(list[i], list[j])
		})
	}
	expectedLen := -1
	if key.reqType == comStmtExecute {
		expectedLen = key.paramLen
	}
	var skels map[string]struct{}
	for _, m := range list {
		sk := mysqlWriteWordSkeletonMock(m, key.reqType, expectedLen)
		if sk == "" {
			continue
		}
		if skels == nil {
			skels = make(map[string]struct{}, 2)
		}
		skels[sk] = struct{}{}
	}
	meta := buildMySQLBgWriteShapeMeta(key, list)
	wrote := false
	idx.mu.Lock()
	if idx.canWriteSetLocked(rootDb, setKey, cacheable) {
		idx.prepareSetWriteLocked(setKey)
		if idx.byShape == nil {
			idx.byShape = make(map[mysqlBgWriteShapeKey][]*models.Mock, 4)
		}
		if idx.shapeMeta == nil {
			idx.shapeMeta = make(map[mysqlBgWriteShapeKey]*mysqlBgWriteShapeMeta, 4)
		}
		if idx.bgWordSkels == nil {
			idx.bgWordSkels = make(map[mysqlBgWriteShapeKey]map[string]struct{}, 4)
		}
		if idx.shapeLoaded == nil {
			idx.shapeLoaded = make(map[mysqlBgWriteShapeKey]bool, 4)
		}
		if idx.skelLoaded == nil {
			idx.skelLoaded = make(map[mysqlBgWriteShapeKey]bool, 4)
		}
		if idx.hasShapeCache == nil {
			idx.hasShapeCache = make(map[mysqlBgWriteShapeKey]bool, 4)
		}
		idx.byShape[key] = list
		idx.shapeMeta[key] = meta
		idx.bgWordSkels[key] = skels
		idx.shapeLoaded[key] = true
		idx.skelLoaded[key] = true
		idx.hasShapeCache[key] = len(list) > 0
		wrote = true
	}
	idx.mu.Unlock()
	releaseOnce()
	if wrote && setKey != 0 {
		idx.armWhenRestaged(mockDb, setKey)
	}
	return list, meta
}

func (idx *mysqlBgWriteIndex) metaFor(key mysqlBgWriteShapeKey) *mysqlBgWriteShapeMeta {
	idx.mu.Lock()
	m := idx.shapeMeta[key]
	idx.mu.Unlock()
	return m
}

// pickOneOutsideMockForShape selects a single unused (or least-recently-used)
// outside recording of targetKey using metadata-only key scans, decoding at
// most one matching mock body instead of loading the entire cohort into RAM.
func (idx *mysqlBgWriteIndex) pickOneOutsideMockForShape(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	targetKey mysqlBgWriteShapeKey,
	liveSQL string,
	decodeCtx *wire.DecodeContext,
	testsOwn func(*models.Mock) bool,
	shapeNames map[string]struct{},
) (*models.Mock, bool) {
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	tw, hasTW := rootDb.(integrations.TestWindows)
	seenName := make(map[string]struct{}, 32)
	var lruMock *models.Mock
	var lruName string
	lruSeq := ^uint64(0)

	checkRAM := func(m *models.Mock, explicitlyUnowned bool) *models.Mock {
		if m == nil || m.Kind != models.MySQL {
			return nil
		}
		if m.Name != "" {
			if _, dup := seenName[m.Name]; dup {
				return nil
			}
			seenName[m.Name] = struct{}{}
		}
		if !mysqlBgMockIsOutside(rootDb, tw, hasTW, m, explicitlyUnowned) {
			return nil
		}
		if !mysqlMockMatchesLiveWHO(mockDb, m, decodeCtx) {
			return nil
		}
		if testsOwn != nil && testsOwn(m) {
			return nil
		}
		k, ok := mysqlWriteShapeOfMock(m, gate)
		if !ok || k != targetKey {
			return nil
		}
		idx.mu.Lock()
		seq, tracked := idx.usedSeq[m.Name]
		idx.mu.Unlock()
		used := tracked || isMySQLMockServedInReplay(mockDb, m.Name) || isMySQLOutsideUsedByEitherLedger(mockDb, m.Name)
		if !used {
			return m
		}
		if seq < lruSeq {
			lruSeq = seq
			lruMock = m
			lruName = ""
		}
		return nil
	}

	var picked *models.Mock
	for _, rec := range integrations.BackgroundRecordingsOf(rootDb, models.MySQL) {
		if m := checkRAM(rec.Mock, true); m != nil {
			picked = m
			break
		}
	}
	if picked == nil {
		for _, m := range integrations.Background(rootDb, models.MySQL) {
			if hit := checkRAM(m, true); hit != nil {
				picked = hit
				break
			}
		}
	}
	if picked == nil {
		for _, m := range integrations.SpentBackground(rootDb, models.MySQL) {
			if hit := checkRAM(m, true); hit != nil {
				picked = hit
				break
			}
		}
	}
	usedIdx := false
	if picked == nil {
		coldKeys := mysqlBgShapeColdKeys(targetKey.reqType, liveSQL)
		if len(coldKeys) > 0 {
			var keyErr error
			usedIdx, keyErr = integrations.RangeRecordedSetByKeys(rootDb, models.MySQL, coldKeys, func(name string, load func() (*models.Mock, error)) bool {
				if ctx != nil && ctx.Err() != nil {
					return false
				}
				if name == "" {
					return true
				}
				if len(shapeNames) > 0 {
					if _, inShape := shapeNames[name]; !inShape {
						return true
					}
				}
				if _, dup := seenName[name]; dup {
					return true
				}
				seenName[name] = struct{}{}
				if inPool, known := integrations.InPool(rootDb, &models.Mock{Name: name}); known && !inPool &&
					!integrations.InBackground(rootDb, name) && !integrations.IsWorkerScopeMock(rootDb, name) {
					return true
				}
				idx.mu.Lock()
				seq, tracked := idx.usedSeq[name]
				idx.mu.Unlock()
				used := tracked || isMySQLMockServedInReplay(mockDb, name) || isMySQLOutsideUsedByEitherLedger(mockDb, name)
				if used {
					if seq < lruSeq {
						lruSeq = seq
						lruName = name
						lruMock = nil
					}
					return true
				}
				m, err := load()
				if err != nil || m == nil || m.Kind != models.MySQL {
					return true
				}
				if !mysqlBgMockIsOutside(rootDb, tw, hasTW, m, false) || !mysqlMockMatchesLiveWHO(mockDb, m, decodeCtx) {
					return true
				}
				if testsOwn != nil && testsOwn(m) {
					return true
				}
				k, ok := mysqlWriteShapeOfMock(m, gate)
				if !ok || k != targetKey {
					return true
				}
				picked = m
				return false
			})
			if keyErr != nil {
				usedIdx = false
			}
		}
	}
	if picked == nil && usedIdx && lruName != "" {
		if m, supported, err := integrations.LoadWindowMockByName(rootDb, models.MySQL, lruName); err == nil && supported && m != nil {
			if mysqlBgMockIsOutside(rootDb, tw, hasTW, m, false) && mysqlMockMatchesLiveWHO(mockDb, m, decodeCtx) && (testsOwn == nil || !testsOwn(m)) {
				if k, ok := mysqlWriteShapeOfMock(m, gate); ok && k == targetKey {
					picked = m
				}
			}
		}
		if picked == nil {
			// Chosen lruName was not eligible after load; fall back to the
			// full shape path instead of falsely refusing.
			return nil, false
		}
	}
	if picked == nil && lruMock != nil {
		picked = lruMock
	}
	if picked == nil {
		return nil, false
	}
	idx.mu.Lock()
	if idx.usedSeq == nil {
		idx.usedSeq = make(map[string]uint64, 16)
	}
	idx.nextSeq++
	idx.usedSeq[picked.Name] = idx.nextSeq
	idx.mu.Unlock()
	return picked, true
}

// collectOutsideMocksForShape transiently loads outside recordings matching
// targetKey without caching []*models.Mock on idx.
func (idx *mysqlBgWriteIndex) collectOutsideMocksForShape(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	targetKey mysqlBgWriteShapeKey,
	liveSQL string,
) []*models.Mock {
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	seenName := make(map[string]struct{}, 32)
	seenPtr := make(map[*models.Mock]struct{}, 32)
	tw, hasTW := rootDb.(integrations.TestWindows)
	var out []*models.Mock
	addOne := func(m *models.Mock, explicitlyUnowned bool) {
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
		if !mysqlBgMockIsOutside(rootDb, tw, hasTW, m, explicitlyUnowned) {
			return
		}
		k, ok := mysqlWriteShapeOfMock(m, gate)
		if !ok || k != targetKey {
			return
		}
		out = append(out, m)
	}
	for _, rec := range integrations.BackgroundRecordingsOf(rootDb, models.MySQL) {
		addOne(rec.Mock, true)
	}
	for _, m := range integrations.Background(rootDb, models.MySQL) {
		addOne(m, true)
	}
	for _, m := range integrations.SpentBackground(rootDb, models.MySQL) {
		addOne(m, true)
	}
	coldKeys := mysqlBgShapeColdKeys(targetKey.reqType, liveSQL)
	usedIdx := false
	if len(coldKeys) > 0 {
		var keyErr error
		usedIdx, keyErr = integrations.RangeRecordedSetByKeys(rootDb, models.MySQL, coldKeys, func(name string, load func() (*models.Mock, error)) bool {
			if ctx != nil && ctx.Err() != nil {
				return false
			}
			if name != "" {
				if _, dup := seenName[name]; dup {
					return true
				}
				if inPool, known := integrations.InPool(rootDb, &models.Mock{Name: name}); known && !inPool &&
					!integrations.InBackground(rootDb, name) && !integrations.IsWorkerScopeMock(rootDb, name) {
					return true
				}
			}
			if m, err := load(); err == nil && m != nil {
				addOne(m, false)
			}
			return true
		})
		if keyErr != nil {
			usedIdx = false
		}
	}
	if !usedIdx {
		visitedSet := false
		var seenRangeNames map[string]struct{}
		whole, rangeErr := integrations.RangeRecordedSetRequestsOnly(rootDb, models.MySQL, func(name string, load func() (*models.Mock, error)) bool {
			if ctx != nil && ctx.Err() != nil {
				return false
			}
			visitedSet = true
			if name != "" {
				if _, dup := seenName[name]; dup {
					return true
				}
				if inPool, known := integrations.InPool(rootDb, &models.Mock{Name: name}); known && !inPool &&
					!integrations.InBackground(rootDb, name) && !integrations.IsWorkerScopeMock(rootDb, name) {
					return true
				}
			}
			if m, err := load(); err == nil && m != nil {
				if name != "" {
					if seenRangeNames == nil {
						seenRangeNames = make(map[string]struct{}, 16)
					}
					seenRangeNames[name] = struct{}{}
				}
				addOne(m, false)
			}
			return true
		})
		if !visitedSet || (rangeErr == nil && !whole) {
			_, _ = integrations.RangeAllRecordedSetRequestsOnly(rootDb, func(name string, load func() (*models.Mock, error)) bool {
				if ctx != nil && ctx.Err() != nil {
					return false
				}
				if name != "" {
					if _, dup := seenName[name]; dup {
						return true
					}
					if seenRangeNames != nil {
						if _, already := seenRangeNames[name]; already {
							return true
						}
					}
					if inPool, known := integrations.InPool(rootDb, &models.Mock{Name: name}); known && !inPool &&
						!integrations.InBackground(rootDb, name) && !integrations.IsWorkerScopeMock(rootDb, name) {
						return true
					}
				}
				if m, err := load(); err == nil && m != nil && m.Kind == models.MySQL {
					addOne(m, false)
				}
				return true
			})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return mysqlOutsideOrderLess(out[i], out[j])
	})
	return out
}

func (idx *mysqlBgWriteIndex) wordSkeletonsFor(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	key mysqlBgWriteShapeKey,
) map[string]struct{} {
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	setKey := mysqlNoticeSetKey(rootDb)
	cacheable := setKey != 0 && integrations.KeptGeneration(setKey)

	var cached map[string]struct{}
	release, ready, canceled := idx.enterShapeFlight(ctx, setKey, cacheable, key, mysqlBgShapeModeSkel, func() bool {
		if idx.sameSetLocked(setKey, cacheable) && (idx.built || idx.builtAll || idx.builtShapes[key] || idx.skelLoaded[key] || idx.shapeLoaded[key]) {
			cached = idx.bgWordSkels[key]
			return true
		}
		return false
	})
	if ready {
		return cached
	}
	if canceled {
		return nil
	}
	released := false
	releaseOnce := func() {
		if !released {
			released = true
			release()
		}
	}
	defer releaseOnce()
	expectedLen := -1
	if key.reqType == comStmtExecute {
		expectedLen = key.paramLen
	}
	var skels map[string]struct{}
	hasAny := false
	usedKeyed, scanCanceled := idx.scanShapeOutside(ctx, rootDb, gate, key, func(m *models.Mock) bool {
		hasAny = true
		sk := mysqlWriteWordSkeletonMock(m, key.reqType, expectedLen)
		if sk != "" {
			if skels == nil {
				skels = make(map[string]struct{}, 2)
			}
			skels[sk] = struct{}{}
		}
		return true
	})
	if scanCanceled {
		return nil
	}
	if !usedKeyed {
		releaseOnce()
		idx.ensureBuiltAll(ctx, mockDb, gate)
		idx.mu.Lock()
		out := idx.bgWordSkels[key]
		idx.mu.Unlock()
		return out
	}
	wrote := false
	idx.mu.Lock()
	if idx.canWriteSetLocked(rootDb, setKey, cacheable) {
		idx.prepareSetWriteLocked(setKey)
		if idx.bgWordSkels == nil {
			idx.bgWordSkels = make(map[mysqlBgWriteShapeKey]map[string]struct{}, 4)
		}
		if idx.skelLoaded == nil {
			idx.skelLoaded = make(map[mysqlBgWriteShapeKey]bool, 4)
		}
		if idx.hasShapeCache == nil {
			idx.hasShapeCache = make(map[mysqlBgWriteShapeKey]bool, 4)
		}
		idx.bgWordSkels[key] = skels
		idx.skelLoaded[key] = true
		idx.hasShapeCache[key] = hasAny
		if !hasAny {
			if idx.shapeLoaded == nil {
				idx.shapeLoaded = make(map[mysqlBgWriteShapeKey]bool, 4)
			}
			idx.shapeLoaded[key] = true
		}
		wrote = true
	}
	idx.mu.Unlock()
	releaseOnce()
	if wrote && setKey != 0 {
		idx.armWhenRestaged(mockDb, setKey)
	}
	return skels
}

func (idx *mysqlBgWriteIndex) hasShape(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	key mysqlBgWriteShapeKey,
) bool {
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	setKey := mysqlNoticeSetKey(rootDb)
	cacheable := setKey != 0 && integrations.KeptGeneration(setKey)

	var cached bool
	release, ready, canceled := idx.enterShapeFlight(ctx, setKey, cacheable, key, mysqlBgShapeModeHas, func() bool {
		if !idx.sameSetLocked(setKey, cacheable) {
			return false
		}
		if idx.built || idx.shapeLoaded[key] {
			cached = len(idx.byShape[key]) > 0
			return true
		}
		if idx.builtAll || idx.builtShapes[key] {
			m := idx.shapeMeta[key]
			cached = m != nil && m.count > 0
			return true
		}
		if v, ok := idx.hasShapeCache[key]; ok {
			cached = v
			return true
		}
		return false
	})
	if ready {
		return cached
	}
	if canceled {
		return false
	}
	released := false
	releaseOnce := func() {
		if !released {
			released = true
			release()
		}
	}
	defer releaseOnce()
	found := false
	usedKeyed, scanCanceled := idx.scanShapeOutside(ctx, rootDb, gate, key, func(*models.Mock) bool {
		found = true
		return false
	})
	if scanCanceled {
		return false
	}
	if !usedKeyed {
		releaseOnce()
		idx.ensureBuiltAll(ctx, mockDb, gate)
		idx.mu.Lock()
		m := idx.shapeMeta[key]
		idx.mu.Unlock()
		return m != nil && m.count > 0
	}
	wrote := false
	idx.mu.Lock()
	if idx.canWriteSetLocked(rootDb, setKey, cacheable) {
		idx.prepareSetWriteLocked(setKey)
		if idx.hasShapeCache == nil {
			idx.hasShapeCache = make(map[mysqlBgWriteShapeKey]bool, 4)
		}
		idx.hasShapeCache[key] = found
		if !found {
			if idx.shapeLoaded == nil {
				idx.shapeLoaded = make(map[mysqlBgWriteShapeKey]bool, 4)
			}
			if idx.skelLoaded == nil {
				idx.skelLoaded = make(map[mysqlBgWriteShapeKey]bool, 4)
			}
			idx.shapeLoaded[key] = true
			idx.skelLoaded[key] = true
		}
		wrote = true
	}
	idx.mu.Unlock()
	releaseOnce()
	if wrote && setKey != 0 {
		idx.armWhenRestaged(mockDb, setKey)
	}
	return found
}

func (idx *mysqlBgWriteIndex) hasBareOKReceipt(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	key mysqlBgWriteShapeKey,
	liveSQL string,
	affectedRows uint64,
	info string,
) bool {
	meta, _ := idx.ensureShapeBuilt(ctx, mockDb, nil, key, liveSQL)
	if meta == nil || len(meta.bareOKReceipts) == 0 {
		return false
	}
	_, ok := meta.bareOKReceipts[mysqlBareOKReceiptKey{affectedRows: affectedRows, info: info}]
	return ok
}

// mysqlBgWriteSlotDiffAllowed reports whether a differing literal or parameter
// slot in an in-test background write may be excused. A differing value is
// refused if it came from the open test's inbound request; a fixed slot may
// differ only as a moved clock; and a varying slot may differ only when it is
// a moved clock or app-made token allowed by the shared outside write policy,
// or a non-key payload value anchored by an equal fixed slot in the statement.
func mysqlBgWriteSlotDiffAllowed(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	ref *models.Mock,
	baseOpts dynamicval.Options,
	colName string,
	role mysqlOutsideSlotRole,
	hasEqualFixedAnchor bool,
	varies bool,
	slotNoised bool,
	recVal string,
	liveVal string,
) bool {
	if liveVal == recVal {
		return true
	}
	if mysqlLiveValueKnownFromInbound(mockDb, baseOpts, liveVal) {
		return false
	}
	if slotNoised {
		return true
	}
	cOpts := baseOpts
	if ref != nil {
		cOpts.RecordedAt = ref.Spec.ReqTimestampMock
	}
	cOpts.AppZone = mysqlAppZoneOf(ctx)
	cOpts.FieldName = colName
	cOpts.ClockZonePin = baseOpts.ClockZonePin.Clone()
	cOpts.ClockZonePinReadOnly = true
	bothClockForm := mysqlValueLooksLikeClockDateOrTime(recVal) && mysqlValueLooksLikeClockDateOrTime(liveVal)
	recPlainDigits := mysqlAllDigitsASCII(strings.TrimSpace(recVal))
	livePlainDigits := mysqlAllDigitsASCII(strings.TrimSpace(liveVal))
	validClockPair := bothClockForm && ((!recPlainDigits && !livePlainDigits) ||
		(integrations.IsOutsideOwnerClockValue(recVal, cOpts.RecordedAt) && integrations.IsOutsideOwnerClockValue(liveVal, cOpts.Now)))
	if validClockPair && !cOpts.Now.IsZero() && !cOpts.RecordedAt.IsZero() &&
		!mysqlAdmitLockTableClockTick(ref, "", colName, recVal, liveVal, cOpts) &&
		dynamicval.OutsideToInsideClockMismatchWithOptions(recVal, cOpts.RecordedAt, liveVal, cOpts.Now, cOpts) {
		return false
	}
	if !varies {
		if validClockPair {
			return true
		}
		if looksLikeMySQLUUID36(recVal) != looksLikeMySQLUUID36(liveVal) {
			return false
		}
		qField := mysqlQualifyTableCol(mysqlSQLPrimaryTableName(mysqlMockSQLText(ref)), colName)
		admitOpts := cOpts
		admitOpts.FieldName = qField
		if !integrations.IsLockNameField(colName) &&
			dynamicval.AdmitBareReceiptWriteDiffWithOptions(qField, recVal, liveVal, admitOpts) {
			return mysqlOutsideChangedAllowed(mockDb, ref, dynamicval.VerdictAppMinted, dynamicval.KindID, false, true, integrations.OutsideRecordingWriteRefuse)
		}
		return false
	}
	if validClockPair {
		return mysqlOutsideChangedAllowed(mockDb, ref, dynamicval.VerdictAppMinted, dynamicval.KindTimestamp, false, true, integrations.OutsideRecordingWriteRefuse)
	}
	verdict, kind, _ := dynamicval.MatchFieldValueVerdict(colName, recVal, liveVal, cOpts)
	if verdict == dynamicval.VerdictAppMinted {
		return mysqlOutsideChangedAllowed(mockDb, ref, verdict, kind, false, true, integrations.OutsideRecordingWriteRefuse)
	}
	qField := mysqlQualifyTableCol(mysqlSQLPrimaryTableName(mysqlMockSQLText(ref)), colName)
	admitOpts := cOpts
	admitOpts.FieldName = qField
	if dynamicval.AdmitBareReceiptWriteDiffWithOptions(qField, recVal, liveVal, admitOpts) {
		return mysqlOutsideChangedAllowed(mockDb, ref, dynamicval.VerdictAppMinted, dynamicval.KindID, false, true, integrations.OutsideRecordingWriteRefuse)
	}
	if role == mysqlSlotRolePayload && hasEqualFixedAnchor && !isMySQLRowKeyColumnName(colName) &&
		((isMySQLPlainNumber(recVal) && isMySQLPlainNumber(liveVal)) ||
			(looksLikeMySQLUUID36(recVal) && looksLikeMySQLUUID36(liveVal))) {
		return true
	}
	return false
}

// mysqlBgWriteFixedSlotsFitFromMeta checks fixed and varying slot rules against
// precomputed shape slot values so repeated calls on large sets stay O(slots).
func mysqlBgWriteFixedSlotsFitFromMeta(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	req mysql.Request,
	liveSQL string,
	liveStatementParams int,
	ref *models.Mock,
	firstVals []string,
	firstParams []mysql.Parameter,
	varies []bool,
	slotNoised []bool,
	slotMatchedAny []bool,
	fixedOnly bool,
	cands []*models.Mock,
	haveFirst bool,
	userBodyNoise map[string][]string,
) bool {
	if req.Header == nil || !haveFirst {
		return true
	}
	var shapeNoise map[string][]string
	switch req.Header.Type {
	case comQuery:
		if id := sqlStatementIdentity(liveSQL); id != "" {
			shapeNoise = lookupMySQLShapeReqBodyNoise(mockDb, comQuery, maskSQLLiterals(id), cands)
		}
	case comStmtExecute:
		if liveSQL != "" {
			shapeNoise = lookupMySQLShapeReqBodyNoise(mockDb, comStmtExecute, foldKey(liveSQL), cands)
		}
	}
	isSlotNoised := func(isQuery bool, k int) bool {
		if k < len(slotNoised) && slotNoised[k] {
			return true
		}
		if len(shapeNoise) > 0 {
			idx := strconv.Itoa(k)
			if isQuery {
				if _, ok := shapeNoise["body.query.literals."+idx]; ok {
					return true
				}
				if _, ok := shapeNoise["query.literals."+idx]; ok {
					return true
				}
			} else {
				if _, ok := shapeNoise["body.params."+idx]; ok {
					return true
				}
				if _, ok := shapeNoise["params."+idx]; ok {
					return true
				}
				if _, ok := shapeNoise["body.parameters."+idx+".value"]; ok {
					return true
				}
				if _, ok := shapeNoise["parameters."+idx+".value"]; ok {
					return true
				}
			}
		}
		for _, cm := range cands {
			if cm != nil && len(cm.Spec.ReqBodyNoise) > 0 && mysqlMockSlotMarkedNoise(cm, isQuery, k) {
				return true
			}
		}
		return false
	}
	var baseOpts dynamicval.Options
	baseOptsReady := false
	getBaseOpts := func() dynamicval.Options {
		if !baseOptsReady {
			baseOpts = newMySQLDynamicValBaseOpts(nil, mockDb)
			baseOptsReady = true
		}
		return baseOpts
	}
	_, hasOCP := mockDb.(integrations.DynamicValObservedChangingProvider)
	quickRejectPlainInt := func(colName string, role mysqlOutsideSlotRole, hasEqualFixedAnchor, slotVaries bool, rv, lv string) bool {
		if hasOCP || !slotVaries || hasEqualFixedAnchor {
			return false
		}
		if !isMySQLPlainNonDateInt(rv) || !isMySQLPlainNonDateInt(lv) {
			return false
		}
		if mysqlPlainIntPairMayBeCalendarUnit(rv, lv, colName) {
			return false
		}
		if mockDb != nil {
			if inbound, unread := integrations.InboundOriginOf(mockDb); unread || (inbound != nil && (inbound.FromOutside(lv) || len(inbound.LookupInboundRecHashes(lv)) > 0)) {
				return false
			}
		}
		_ = role
		return true
	}
	fnames := extractSQLValueFieldNames(liveSQL)
	switch req.Header.Type {
	case comQuery:
		liveShape := extractQueryShape(liveSQL)
		if liveShape == nil || !liveShape.ok || len(liveShape.literals) == 0 {
			return true
		}
		n := len(liveShape.literals)
		if len(firstVals) != n || len(varies) != n {
			return true
		}
		roles, _, rolesOK := classifyMySQLOutsideSlotRoles(liveSQL, false)
		hasEqualFixedAnchor := false
		for k := 0; k < n; k++ {
			if !varies[k] && liveShape.literals[k] == firstVals[k] {
				hasEqualFixedAnchor = true
				break
			}
		}
		for k := 0; k < n; k++ {
			lv := liveShape.literals[k]
			rv := firstVals[k]
			if lv == rv || (k < len(slotMatchedAny) && slotMatchedAny[k]) || (fixedOnly && varies[k]) {
				continue
			}
			colName := ""
			if k < len(fnames.litCols) {
				colName = fnames.litCols[k]
			}
			role := mysqlSlotRoleUnknown
			if rolesOK && k < len(roles) {
				role = roles[k]
			}
			urv, ulv := unquoteSQLLiteral(rv), unquoteSQLLiteral(lv)
			if quickRejectPlainInt(colName, role, hasEqualFixedAnchor, varies[k], urv, ulv) {
				return false
			}
			if !mysqlBgWriteSlotDiffAllowed(ctx, mockDb, ref, getBaseOpts(), colName, role, hasEqualFixedAnchor, varies[k], isSlotNoised(true, k) && !mysqlLearnedMarkBlocksOutsideSlot(mockDb, ref, true, k, urv, ulv, userBodyNoise), urv, ulv) {
				return false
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
		if n == 0 || len(firstParams) != n || len(varies) != n {
			return true
		}
		roles, _, rolesOK := classifyMySQLOutsideSlotRoles(liveSQL, true)
		hasEqualFixedAnchor := false
		for k := 0; k < n; k++ {
			if !varies[k] && sameMySQLParamExact(firstParams[k], liveParams[k], false) {
				hasEqualFixedAnchor = true
				break
			}
		}
		for k := 0; k < n; k++ {
			if sameMySQLParamExact(firstParams[k], liveParams[k], false) || (k < len(slotMatchedAny) && slotMatchedAny[k]) || (fixedOnly && varies[k]) {
				continue
			}
			ls, lOK := rawMySQLParamScalarText(liveParams[k].Value)
			rs, rOK := rawMySQLParamScalarText(firstParams[k].Value)
			if !lOK || !rOK {
				return false
			}
			colName := ""
			if k < len(fnames.paramCols) {
				colName = fnames.paramCols[k]
			}
			role := mysqlSlotRoleUnknown
			if rolesOK && k < len(roles) {
				role = roles[k]
			}
			if quickRejectPlainInt(colName, role, hasEqualFixedAnchor, varies[k], rs, ls) {
				return false
			}
			if !mysqlBgWriteSlotDiffAllowed(ctx, mockDb, ref, getBaseOpts(), colName, role, hasEqualFixedAnchor, varies[k], isSlotNoised(false, k) && !mysqlLearnedMarkBlocksOutsideSlot(mockDb, ref, false, k, rs, ls, userBodyNoise), rs, ls) {
				return false
			}
		}
		return true
	}
	return true
}

// mysqlBgWriteFixedSlotsFit verifies that:
//  1. Every literal/parameter slot that is constant across ALL outside
//     recordings of this shape either equals the live value OR is a dynamic
//     clock value (preventing e.g. WHERE tenant_id='system' from answering a
//     test's WHERE tenant_id='victim' write).
//  2. Every varying slot that differs is a moved clock or app-made token
//     approved by the shared outside write policy, or a non-key payload value
//     anchored by an equal fixed slot in the same statement.
//  3. No differing live value is known from the open test's inbound request
//     (preventing a test's own write from being swallowed as background).
func mysqlBgWriteFixedSlotsFit(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	req mysql.Request,
	liveSQL string,
	liveStatementParams int,
	outside []*models.Mock,
	cands []*models.Mock,
	userBodyNoise map[string][]string,
) bool {
	if len(outside) < 2 || req.Header == nil {
		return false
	}
	ref := outside[0]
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
		slotNoised := make([]bool, n)
		slotMatchedAny := make([]bool, n)
		haveFirst := false
		for _, m := range outside {
			rs := extractQueryShape(queryMockSQL(m))
			if rs == nil || !rs.ok || len(rs.literals) != n {
				continue
			}
			for k := 0; k < n; k++ {
				if rs.literals[k] == liveShape.literals[k] {
					slotMatchedAny[k] = true
				}
			}
			if !haveFirst {
				copy(firstVals, rs.literals)
				haveFirst = true
			} else {
				for k := 0; k < n; k++ {
					if rs.literals[k] != firstVals[k] {
						varies[k] = true
					}
				}
			}
			if len(m.Spec.ReqBodyNoise) > 0 {
				for k := 0; k < n; k++ {
					if !slotNoised[k] && mysqlMockSlotMarkedNoise(m, true, k) {
						slotNoised[k] = true
					}
				}
			}
		}
		return mysqlBgWriteFixedSlotsFitFromMeta(ctx, mockDb, req, liveSQL, liveStatementParams, ref, firstVals, nil, varies, slotNoised, slotMatchedAny, false, cands, haveFirst, userBodyNoise)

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
		slotNoised := make([]bool, n)
		slotMatchedAny := make([]bool, n)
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
			for k := 0; k < n; k++ {
				if sameMySQLParamExact(rp[k], liveParams[k], false) {
					slotMatchedAny[k] = true
				}
			}
			if !haveFirst {
				copy(firstParams, rp)
				haveFirst = true
			} else {
				for k := 0; k < n; k++ {
					if !sameMySQLParamExact(rp[k], firstParams[k], false) {
						varies[k] = true
					}
				}
			}
			if len(m.Spec.ReqBodyNoise) > 0 {
				for k := 0; k < n; k++ {
					if !slotNoised[k] && mysqlMockSlotMarkedNoise(m, false, k) {
						slotNoised[k] = true
					}
				}
			}
		}
		return mysqlBgWriteFixedSlotsFitFromMeta(ctx, mockDb, req, liveSQL, liveStatementParams, ref, nil, firstParams, varies, slotNoised, slotMatchedAny, false, cands, haveFirst, userBodyNoise)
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
	// Early O(1) refusal BEFORE ensureShapeBuilt / collectOutsideMocksForShape
	// when the open test has no unused own recording of this shape in cands
	// and ShapeBucketIndex's write-UUID-repeat metadata already refuses this
	// call. Avoids decoding thousands of outside mock bodies on open-test
	// refusals.
	var preOwnUnused []*models.Mock
	for _, m := range cands {
		if m == nil || (len(m.Spec.MySQLResponses) != 1 && !m.HasSpilledResponse()) {
			continue
		}
		if testsOwn == nil || !testsOwn(m) || isMySQLMockServedInReplay(mockDb, m.Name) {
			continue
		}
		if !mysqlMockMatchesLiveWHO(mockDb, m, decodeCtx) {
			continue
		}
		if candShape, cok := mysqlWriteShapeOfMock(m, gate); cok && candShape == shapeKey {
			preOwnUnused = append(preOwnUnused, m)
		}
	}
	var preWMeta *mysqlWriteUUIDRepeatMeta
	var preSBShapeKey string
	if sbShapeKey, okSB := mysqlShapeBucketKeyForLive(req, liveSQL, liveStatementParams, false, false); okSB && sbShapeKey != "" {
		preSBShapeKey = sbShapeKey
		preWMeta = lookupMySQLWriteUUIDRepeatMeta(mockDb, sbShapeKey, "open|disk")
		if preWMeta == nil {
			preWMeta = lookupMySQLWriteUUIDRepeatMeta(mockDb, sbShapeKey, "open|ram")
		}
		if len(preOwnUnused) == 0 && preWMeta != nil && preWMeta.hasAnyGuard() {
			scope := mysqlShapeBucketScope{inOpenTest: true}
			if liveSlots, _, okLive := extractMySQLShapeBucketLive(req, liveSQL, liveStatementParams, decodeCtx, true, scope); okLive &&
				mysqlWriteUUIDRepeatRefusesWithWholeLoosen(ctx, mockDb, req, liveSQL, decodeCtx, sbShapeKey, scope, preWMeta, nil, liveSlots, integrations.ShapeBucketQueryOpts{}) {
				return nil, false
			}
		}
	}

	shapeMeta, _ := idx.ensureShapeBuilt(ctx, mockDb, gate, shapeKey, liveSQL)

	// Fast O(1) rejection on large homogeneous outside shapes: when every
	// recording of this shape shares one DB/user and precomputed metadata
	// already proves either non-equal answers or disallowed slot diffs (e.g.
	// never-recorded numeric INSERTs), avoid walking thousands of mocks.
	fastPathMetaOK := false
	if shapeMeta != nil && shapeMeta.count >= 2 && shapeMeta.allSameAuth && (decodeCtx == nil || !decodeCtx.InTx) {
		extraOutside := false
		for _, m := range cands {
			if m == nil || (testsOwn != nil && testsOwn(m)) {
				continue
			}
			if m.Name != "" {
				if _, known := shapeMeta.names[m.Name]; known {
					continue
				}
			}
			if candShape, cok := mysqlWriteShapeOfMock(m, gate); cok && candShape == shapeKey {
				extraOutside = true
				break
			}
		}
		if !extraOutside {
			if !mysqlMockMatchesLiveWHO(mockDb, shapeMeta.ref, decodeCtx) || !shapeMeta.allEqualOK {
				return nil, false
			}
			var userBodyNoise map[string][]string
			if gate != nil {
				userBodyNoise = gate.userBodyNoise
			}
			if !mysqlBgWriteFixedSlotsFitFromMeta(ctx, mockDb, req, liveSQL, liveStatementParams, shapeMeta.ref, shapeMeta.firstVals, shapeMeta.firstParams, shapeMeta.varies, shapeMeta.slotNoised, nil, true, cands, shapeMeta.haveFirst, userBodyNoise) {
				return nil, false
			}
			if mysqlBgWriteFixedSlotsFitFromMeta(ctx, mockDb, req, liveSQL, liveStatementParams, shapeMeta.ref, shapeMeta.firstVals, shapeMeta.firstParams, shapeMeta.varies, shapeMeta.slotNoised, nil, false, cands, shapeMeta.haveFirst, userBodyNoise) {
				fastPathMetaOK = true
			}
		}
	}

	// Keys-only / single-body fast pick when shapeMeta + wMeta already proved
	// eligibility for a homogeneous outside shape: pick Order 1 ownUnused from
	// cands or at most 1 outside mock via pickOneOutsideMockForShape instead of
	// materializing thousands of outside mock bodies into RAM.
	if fastPathMetaOK && preWMeta != nil {
		var fastUserBodyNoise map[string][]string
		if gate != nil {
			fastUserBodyNoise = gate.userBodyNoise
		}
		fastGate := newMySQLMayServeGate(mockDb, req, liveSQL, liveStatementParams, fastUserBodyNoise, nil)
		liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
		noticeKey := shapeKey.reqType + ":" + shapeKey.shape + ":" + strconv.Itoa(shapeKey.paramLen) + ":" + liveDB + ":" + liveUser
		emitNotice := func(chosen *models.Mock) {
			field := mysqlFirstDifferingFieldForBgNotice(req, liveSQL, liveStatementParams, chosen)
			noticeMySQLBgWriteShapeOnce(logger, mockDb, noticeKey, field, sqlLogShape(liveSQL))
			mysqlNoticeIfRenamedServed(logger, mockDb, chosen, decodeCtx)
		}
		if len(preOwnUnused) > 0 {
			sort.SliceStable(preOwnUnused, func(i, j int) bool {
				return mysqlOutsideOrderLess(preOwnUnused[i], preOwnUnused[j])
			})
			for _, m := range preOwnUnused {
				if mysqlWriteAnswersEqualIgnoringReceipt(shapeMeta.ref, m) {
					hm, err := ensureMySQLMockHydrated(m)
					if err != nil || hm == nil || len(hm.Spec.MySQLResponses) == 0 {
						continue
					}
					if !fastGate.Allow(hm) {
						continue
					}
					emitNotice(hm)
					return hm, true
				}
			}
			if preWMeta.hasAnyGuard() {
				scope := mysqlShapeBucketScope{inOpenTest: true}
				if liveSlots, _, okLive := extractMySQLShapeBucketLive(req, liveSQL, liveStatementParams, decodeCtx, true, scope); okLive &&
					mysqlWriteUUIDRepeatRefusesWithWholeLoosen(ctx, mockDb, req, liveSQL, decodeCtx, preSBShapeKey, scope, preWMeta, nil, liveSlots, integrations.ShapeBucketQueryOpts{}) {
					return nil, false
				}
			}
		}
		if picked, usedIdx := idx.pickOneOutsideMockForShape(ctx, mockDb, gate, shapeKey, liveSQL, decodeCtx, testsOwn, shapeMeta.names); usedIdx {
			if picked == nil {
				return nil, false
			}
			hm, err := ensureMySQLMockHydrated(picked)
			if err != nil || hm == nil || len(hm.Spec.MySQLResponses) == 0 {
				return nil, false
			}
			if fastGate.Allow(hm) {
				emitNotice(hm)
				return hm, false
			}
		}
	}

	// Only load outside recordings for this single shape transiently when
	// fast-reject did not decline (never pinned on idx).
	var rawOutside []*models.Mock
	if shapeMeta != nil && shapeMeta.count > 0 {
		rawOutside = idx.collectOutsideMocksForShape(ctx, mockDb, gate, shapeKey, liveSQL)
	}

	// Also merge any explicitly outside recordings present in cands (defensive for
	// unit tests that stage mocks only in the session pool without RangeRecordedSet).
	curPause, sched, hasCurPause := integrations.CurrentPauseIndex(mockDb)
	isStrictlyLaterPause := func(m *models.Mock) bool {
		if !hasCurPause || sched == nil || m == nil {
			return false
		}
		pIdx, okP := integrations.RecordingPauseIndex(sched, m)
		return okP && pIdx > 0 && pIdx > curPause+1
	}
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
		if isStrictlyLaterPause(m) {
			continue
		}
		if m.Name != "" {
			seenOut[m.Name] = struct{}{}
		}
		outside = append(outside, m)
	}
	var ownUnused []*models.Mock
	var ownSameShape []*models.Mock
	for _, m := range cands {
		if m == nil || (len(m.Spec.MySQLResponses) != 1 && !m.HasSpilledResponse()) {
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
			ownSameShape = append(ownSameShape, m)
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
	var userBodyNoise map[string][]string
	if gate != nil {
		userBodyNoise = gate.userBodyNoise
	}

	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	noticeKey := shapeKey.reqType + ":" + shapeKey.shape + ":" + strconv.Itoa(shapeKey.paramLen) + ":" + liveDB + ":" + liveUser
	emitNotice := func(chosen *models.Mock) {
		field := mysqlFirstDifferingFieldForBgNotice(req, liveSQL, liveStatementParams, chosen)
		noticeMySQLBgWriteShapeOnce(logger, mockDb, noticeKey, field, sqlLogShape(liveSQL))
		mysqlNoticeIfRenamedServed(logger, mockDb, chosen, decodeCtx)
	}

	bgAllShape := make([]*models.Mock, 0, len(outside)+len(ownSameShape))
	bgAllShape = append(bgAllShape, outside...)
	bgAllShape = append(bgAllShape, ownSameShape...)
	msGate := newMySQLMayServeGate(mockDb, req, liveSQL, liveStatementParams, userBodyNoise, bgAllShape)

	// Filter outside candidates through the single Commit 6D MayServe gate
	// before slot checks or LRU tracking so every non-byte-equal outside
	// background candidate goes through MayServe and rejected candidates
	// consume nothing.
	allowedOutside := make([]*models.Mock, 0, len(outside))
	for _, m := range outside {
		if msGate.Allow(m) {
			allowedOutside = append(allowedOutside, m)
		}
	}
	if len(allowedOutside) == 0 && len(ownUnused) == 0 {
		return nil, false
	}
	if !mysqlBgWriteFixedSlotsFit(ctx, mockDb, req, liveSQL, liveStatementParams, outside, cands, userBodyNoise) {
		return nil, false
	}

	// Order 1: Open test's own unused recording of this shape (must also carry
	// the same receipt-equal answer). Always try own-test recordings before the
	// outside UUID repetition/in-list guard.
	if len(ownUnused) > 0 {
		sort.SliceStable(ownUnused, func(i, j int) bool {
			return mysqlOutsideOrderLess(ownUnused[i], ownUnused[j])
		})
		for _, m := range ownUnused {
			if mysqlWriteAnswersEqualIgnoringReceipt(ref, m) {
				hm, err := ensureMySQLMockHydrated(m)
				if err != nil || hm == nil || len(hm.Spec.MySQLResponses) == 0 {
					continue
				}
				if !msGate.Allow(hm) {
					continue
				}
				emitNotice(hm)
				return hm, true
			}
		}
	}

	// Defense-in-depth for small RAM shapes that reach pickMySQLInTestBackgroundWrite
	// without ShapeBucketIndex: refuse never-recorded UUIDs in repeating columns or
	// JSON lists on outside recordings.
	if sbShapeKey, okSB := mysqlShapeBucketKeyForLive(req, liveSQL, liveStatementParams, false, false); okSB && sbShapeKey != "" {
		wMeta := lookupMySQLWriteUUIDRepeatMeta(mockDb, sbShapeKey, "open|disk")
		if wMeta == nil {
			wMeta = lookupMySQLWriteUUIDRepeatMeta(mockDb, sbShapeKey, "open|ram")
		}
		scope := mysqlShapeBucketScope{inOpenTest: true}
		if wMeta != nil {
			if wMeta.hasAnyGuard() {
				if liveSlots, _, okLive := extractMySQLShapeBucketLive(req, liveSQL, liveStatementParams, decodeCtx, true, scope); okLive &&
					mysqlWriteUUIDRepeatRefusesWithWholeLoosen(ctx, mockDb, req, liveSQL, decodeCtx, sbShapeKey, scope, wMeta, nil, liveSlots, integrations.ShapeBucketQueryOpts{}) {
					return nil, false
				}
			}
		} else {
			combined := make([]*models.Mock, 0, len(outside)+len(ownSameShape))
			combined = append(combined, outside...)
			combined = append(combined, ownSameShape...)
			if liveSlots, _, okLive := extractMySQLShapeBucketLive(req, liveSQL, liveStatementParams, decodeCtx, true, scope); okLive &&
				mysqlWriteUUIDRepeatLocalAndWholeRefuse(ctx, mockDb, req, liveSQL, decodeCtx, sbShapeKey, scope, combined, liveSlots) {
				return nil, false
			}
		}
	}

	// Order 2 & 3: Unused recording of no test first (in recorded order), then
	// the used recording of no test that was used longest ago (LRU).
	if len(allowedOutside) == 0 {
		return nil, false
	}
	idx.mu.Lock()
	if idx.usedSeq == nil {
		idx.usedSeq = make(map[string]uint64, len(allowedOutside))
	}
	var unusedPick *models.Mock
	var lruPick *models.Mock
	lruSeq := ^uint64(0)
	for _, m := range allowedOutside {
		seq, tracked := idx.usedSeq[m.Name]
		used := tracked || isMySQLMockServedInReplay(mockDb, m.Name) || isMySQLOutsideUsedByEitherLedger(mockDb, m.Name)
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
	if unusedPick != nil {
		chosen = unusedPick
	} else if lruPick != nil {
		chosen = lruPick
	}
	if chosen != nil {
		idx.nextSeq++
		idx.usedSeq[chosen.Name] = idx.nextSeq
	}
	idx.mu.Unlock()

	if chosen == nil {
		return nil, false
	}
	hm, err := ensureMySQLMockHydrated(chosen)
	if err != nil || hm == nil || len(hm.Spec.MySQLResponses) == 0 {
		return nil, false
	}
	// Never consume or mark used an outside-every-test recording when an open
	// test borrows its receipt for a changed background write, so a later exact
	// between-tests call still finds its recording unspent.
	emitNotice(hm)
	return hm, false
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
	var cands []*models.Mock
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	var exactKeys []string
	switch req.Header.Type {
	case comQuery:
		if liveSQL != "" {
			if fk := foldKey(liveSQL); fk != "" {
				exactKeys = []string{keyQuery + fk}
			}
		}
	case comStmtExecute:
		if ep, _ := req.Message.(*mysql.StmtExecutePacket); ep != nil && liveSQL != "" {
			if stmtFold := foldKey(liveSQL); stmtFold != "" {
				if epk, okEP := executeParamKey(stmtFold, executeOwnParameters(ep, liveStatementParams)); okEP && epk != "" {
					exactKeys = append(exactKeys, epk, executeParamSkipKey(stmtFold))
				}
			}
		}
	}
	usedExactIdx := false
	if len(exactKeys) > 0 {
		seenExact := make(map[string]struct{}, 8)
		var keyErr error
		usedExactIdx, keyErr = integrations.RangeRecordedSetByKeys(rootDb, models.MySQL, exactKeys, func(name string, load func() (*models.Mock, error)) bool {
			if ctx != nil && ctx.Err() != nil {
				return false
			}
			if name != "" {
				if _, dup := seenExact[name]; dup {
					return true
				}
				seenExact[name] = struct{}{}
				changedUsed := isMySQLOutsideChangedUsed(mockDb, name)
				if !changedUsed && !ownConsumedByOtherConn {
					return true
				}
				if isMySQLOutsideMockUsedOpt(mockDb, name, changedUsed) {
					return true
				}
			}
			if m, err := load(); err == nil && m != nil {
				cands = append(cands, m)
			}
			return true
		})
		if keyErr != nil {
			usedExactIdx = false
			cands = nil
		}
	}
	if !usedExactIdx {
		idx := getMySQLBgWriteIndex(mockDb)
		if idx == nil {
			return nil, false
		}
		shapeMeta, _ := idx.ensureShapeBuilt(ctx, mockDb, nil, shapeKey, liveSQL)
		if shapeMeta == nil || shapeMeta.count == 0 {
			return nil, false
		}
		cands = idx.collectOutsideMocksForShape(ctx, mockDb, nil, shapeKey, liveSQL)
	}
	cands = orderMySQLCandsByOwnAuth(mockDb, cands, decodeCtx)
	for _, m := range cands {
		if m == nil || (len(m.Spec.MySQLResponses) == 0 && !m.HasSpilledResponse()) || m.Name == "" {
			continue
		}
		if !isConsumablePerTestMock(m) {
			continue
		}
		changedUsed := isMySQLOutsideChangedUsed(mockDb, m.Name)
		if !changedUsed && !ownConsumedByOtherConn {
			continue
		}
		if mysqlOutsideWriteBelongsToAnyTest(mockDb, m) {
			continue
		}
		if isMySQLOutsideMockUsedOpt(mockDb, m.Name, changedUsed) {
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
		hm, err := ensureMySQLMockHydrated(m)
		if err != nil || hm == nil || len(hm.Spec.MySQLResponses) == 0 {
			continue
		}
		if !claimMySQLOutsideMockOpt(mockDb, m.Name, changedUsed) {
			continue
		}
		if hm.Name != "" {
			if dbUsed := integrations.ServingIn(ctx, mockDb); dbUsed != nil {
				_ = dbUsed.MarkMockAsUsed(*hm)
			}
		}
		return bindPreparedStmtResponse(logger, logger != nil && logger.Core().Enabled(zap.DebugLevel), req, &hm.Spec.MySQLResponses[0], decodeCtx), true
	}
	return nil, false
}
