package replayer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

const maxMySQLSoleWriteShortCodeLen = 8

// pickMySQLSoleUnusedOwnCall handles an in-test MySQL write (or read whose
// exact live call was NOT recorded anywhere in the staged set, i.e.
// !isKnownRecordedRead()) when exact, clock-distance, calendar-date, and
// app-made/measured matching all returned nil. It serves the open test's sole
// unused own recording of the same statement shape ONLY when:
//   - exactly one unused own recording of this statement shape remains;
//   - it differs in exactly one scalar literal or parameter slot;
//   - the differing column is not a principal/identity/credential field, and
//     the differing values do not change a slash/colon identity prefix;
//   - the differing values are neither JSON containers nor plain numbers, and
//     neither side originates from the inbound request or an earlier answer;
//   - either knownWrite is true (another test recorded the verbatim write) or
//     another recording of the exact same statement shape in the set differs
//     solely at this same slot;
//   - the differing pair is accepted by dynamicval (excluding only set-wide
//     recorded-request membership), or is a non-origin plain alphabetic /
//     interleaved alnum token pair (never short prefix-digit entity IDs).
//
// Callers must set skipAutoLearnNoise=true when this helper returns a mock so
// no noise mark is persisted onto the recording.
func pickMySQLSoleUnusedOwnCall(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	cands []*models.Mock,
	testsOwn func(*models.Mock) bool,
	isAhead func(*models.Mock) bool,
	txAgrees func(*models.Mock) bool,
	bound *models.Mock,
	liveSQL string,
	liveStatementParams int,
	req mysql.Request,
	decodeCtx *wire.DecodeContext,
	knownWrite bool,
	probed bool,
) *models.Mock {
	if len(cands) == 0 || gate == nil || testsOwn == nil || req.Header == nil {
		return nil
	}
	if integrations.IsOutsideTest(mockDb) || integrations.OutsideTestView(mockDb) || integrations.MockReplaySession(mockDb) {
		return nil
	}
	if isMySQLLearnRound(ctx) {
		return nil
	}
	if req.Header.Type != comQuery && req.Header.Type != comStmtExecute {
		return nil
	}
	isWrite := mysqlCommandIsWrite(req, decodeCtx)
	if !isWrite && knownWrite {
		return nil
	}

	var (
		liveShape  *queryShape
		actExec    *mysql.StmtExecutePacket
		liveParams []mysql.Parameter
	)
	switch req.Header.Type {
	case comQuery:
		if liveSQL == "" {
			if qp, _ := req.Message.(*mysql.QueryPacket); qp != nil {
				liveSQL = sqlStatementIdentity(qp.Query)
			}
		}
		if liveSQL == "" || readsQueryAttributes(liveSQL) {
			return nil
		}
		liveShape = extractQueryShape(liveSQL)
		if liveShape == nil || !liveShape.ok || len(liveShape.literals) == 0 {
			return nil
		}
	case comStmtExecute:
		if liveSQL == "" || readsQueryAttributes(liveSQL) {
			return nil
		}
		var ok bool
		actExec, ok = req.Message.(*mysql.StmtExecutePacket)
		if !ok || actExec == nil {
			return nil
		}
		liveParams = executeOwnParameters(actExec, liveStatementParams)
		if len(liveParams) == 0 {
			return nil
		}
	}

	var baseOpts dynamicval.Options
	baseOptsReady := false
	getBaseOpts := func() dynamicval.Options {
		if !baseOptsReady {
			if probed {
				baseOpts = newMySQLDynamicValBaseOpts(nil, mockDb)
			} else {
				baseOpts = newMySQLDynamicValBaseOpts(logger, mockDb)
			}
			baseOptsReady = true
		}
		return baseOpts
	}
	var spentMemo mysqlSpentClockWriteMemo

	liveStmtFold := foldKey(sqlStatementIdentity(liveSQL))
	seenPtr := make(map[*models.Mock]struct{}, len(cands))
	seenName := make(map[string]struct{}, len(cands))
	var ownUnused []*models.Mock
	for _, m := range cands {
		if m == nil || len(m.Spec.MySQLResponses) == 0 {
			continue
		}
		if _, dup := seenPtr[m]; dup {
			continue
		}
		seenPtr[m] = struct{}{}
		if m.Name != "" {
			if _, dup := seenName[m.Name]; dup {
				continue
			}
			seenName[m.Name] = struct{}{}
		}
		if !testsOwn(m) {
			continue
		}
		if isWrite && !mysqlChangedWriteAllowedBySharedGuard(mockDb, m, true) {
			continue
		}
		if isAhead != nil && isAhead(m) {
			continue
		}
		if isMySQLMockServedInReplay(mockDb, m.Name) {
			continue
		}
		if txAgrees != nil && !txAgrees(m) {
			continue
		}
		if bound != nil && bound.Spec.Metadata["connID"] != "" && !onBound(bound, m) {
			continue
		}
		if !mysqlMockHasSoleWriteShape(m, req.Header.Type, liveShape, liveStmtFold, actExec, liveParams) {
			continue
		}
		if authField, _, _ := mysqlOwnAuthRefusalDiffForCall(mockDb, m, decodeCtx, &req, liveSQL); authField != "" {
			continue
		}
		if isWrite && mysqlCandidateHasClockDistanceMismatch(mockDb, m, gate, liveSQL, req, getBaseOpts(), true, false, false, &spentMemo) {
			continue
		}
		ownUnused = append(ownUnused, m)
		if len(ownUnused) > 1 {
			return nil
		}
	}
	if len(ownUnused) != 1 {
		return nil
	}
	cand := ownUnused[0]

	diffIdx, recVal, liveVal, fieldPath, candSlots, ok := extractMySQLSoleWriteSingleDiff(cand, req.Header.Type, liveShape, actExec, liveParams)
	if !ok {
		return nil
	}

	fnames := extractSQLValueFieldNames(liveSQL)
	colName := ""
	allowUnnamedNum := false
	if req.Header.Type == comQuery {
		if diffIdx < len(fnames.litCols) {
			colName = fnames.litCols[diffIdx]
		}
		allowUnnamedNum = diffIdx < len(fnames.litUnnamedExpr) && fnames.litUnnamedExpr[diffIdx]
	} else {
		if diffIdx < len(fnames.paramCols) {
			colName = fnames.paramCols[diffIdx]
		}
		allowUnnamedNum = diffIdx < len(fnames.paramUnnamedExpr) && fnames.paramUnnamedExpr[diffIdx]
	}

	if isMySQLSoleWriteIdentityField(colName) {
		return nil
	}
	if isJSONContainerString(recVal) || isJSONContainerString(liveVal) {
		return nil
	}
	if isMySQLPlainNumber(recVal) || isMySQLPlainNumber(liveVal) {
		return nil
	}
	if isMySQLPrefixDigitEntityID(recVal) || isMySQLPrefixDigitEntityID(liveVal) {
		return nil
	}
	if mysqlSoleCallHasChangedIdentityPrefix(recVal, liveVal) {
		return nil
	}

	// When the live call itself was not recorded in another test (!knownWrite),
	// require another recording of this exact statement shape in the set that
	// agrees on every other slot and varies at diffIdx so single-recording
	// strict negative tests stay refused and auto-learn stays intact.
	if !knownWrite {
		var shapeKey mysqlWriteShapeKey
		if req.Header.Type == comQuery {
			shapeKey = mysqlWriteShapeKey{reqType: comQuery, shape: liveShape.template}
		} else {
			shapeKey = mysqlWriteShapeKey{reqType: comStmtExecute, shape: liveStmtFold}
		}
		if !mysqlSetHasPeerDiffOnlyAtSlot(mockDb, shapeKey, cand.Name, candSlots, diffIdx, recVal) {
			return nil
		}
	}

	// Keep inbound-request and recorded-answer origin checks (IsKnownValue,
	// WasAnsweredBefore, IsInboundFieldValue, etc.) active while clearing only
	// set-wide recorded-request membership, because knownWrite implies the live
	// value appeared in another test's recorded write request.
	evalOpts := getBaseOpts()
	evalOpts.RecordedAt = cand.Spec.ReqTimestampMock
	evalOpts.IsKnownRecordedValue = nil
	evalOpts.IsKnownRecordedPhrase = nil

	var tracker mysqlUnclearTracker
	v, _ := evaluateMySQLCompoundOrIdentPairWithMode(ctx, colName, recVal, liveVal, evalOpts, false, allowUnnamedNum, &tracker, nil)
	switch v {
	case dynamicval.VerdictAppMinted:
		if mysqlSoleWriteValueKnownFromOrigin(mockDb, evalOpts, colName, recVal, liveVal) {
			return nil
		}
	case dynamicval.VerdictUnclear:
		if mysqlSoleWriteValueKnownFromOrigin(mockDb, evalOpts, colName, recVal, liveVal) {
			return nil
		}
		isOpaqueShort := isMySQLSoleCallOpaqueShortAlnum(recVal) && isMySQLSoleCallOpaqueShortAlnum(liveVal)
		if !isOpaqueShort && (tracker.sawShortUnrecognizedCode ||
			(len(recVal) <= maxMySQLSoleWriteShortCodeLen && len(liveVal) <= maxMySQLSoleWriteShortCodeLen &&
				(!isMySQLHexToken8(recVal) || !isMySQLHexToken8(liveVal)))) {
			return nil
		}
	default:
		if !mysqlSoleWriteAllowsPlainAlphaDiff(mockDb, evalOpts, colName, recVal, liveVal) {
			return nil
		}
	}

	if !probed {
		noticeMySQLSoleUnusedOwnCallOnce(logger, mockDb, isWrite, sqlLogShape(liveSQL), fieldPath)
	}
	return cand
}

// mysqlSoleCallHasChangedIdentityPrefix reports whether recVal and liveVal are
// slash- or colon-scoped values whose leading segment changes a principal or
// names a WHO/identity noun:
//   - "alice/db" vs "bob/db" or "carol/db" -> true (different leading word)
//   - "alice/db" vs "alice/cache" or "alice/new" -> false (same leading word)
//   - "user:alice" vs "user:bob" or "user:carol" -> true (WHO noun prefix)
//   - "report:weekly" vs "report:monthly" -> false (same non-WHO prefix)
func mysqlSoleCallHasChangedIdentityPrefix(recVal, liveVal string) bool {
	recVal = unquoteSQLLiteral(recVal)
	liveVal = unquoteSQLLiteral(liveVal)
	if recVal == "" || liveVal == "" || recVal == liveVal {
		return false
	}
	if strings.Contains(recVal, "://") || strings.Contains(liveVal, "://") {
		return false
	}
	if strings.ContainsAny(recVal, " \t\r\n") || strings.ContainsAny(liveVal, " \t\r\n") {
		return false
	}
	if rSlash, lSlash := strings.IndexByte(recVal, '/'), strings.IndexByte(liveVal, '/'); rSlash > 0 && lSlash > 0 {
		rHead, lHead := recVal[:rSlash], liveVal[:lSlash]
		if isMySQLPlainAlphaIdentSeg(rHead) && isMySQLPlainAlphaIdentSeg(lHead) &&
			!strings.EqualFold(rHead, lHead) &&
			(!isMySQLCalendarWordSeg(rHead) || !isMySQLCalendarWordSeg(lHead)) {
			return true
		}
	}
	if rColon, lColon := strings.IndexByte(recVal, ':'), strings.IndexByte(liveVal, ':'); rColon > 0 && lColon > 0 {
		rHead, lHead := recVal[:rColon], liveVal[:lColon]
		if isMySQLPlainAlphaIdentSeg(rHead) && isMySQLPlainAlphaIdentSeg(lHead) {
			if !strings.EqualFold(rHead, lHead) {
				if isMySQLCalendarWordSeg(rHead) && isMySQLCalendarWordSeg(lHead) {
					return false
				}
				return true
			}
			if isMySQLIdentityPrefixNoun(rHead) {
				rTail, lTail := recVal[rColon+1:], liveVal[lColon+1:]
				if isMySQLSoleCallOpaqueShortAlnum(rTail) && isMySQLSoleCallOpaqueShortAlnum(lTail) {
					return false
				}
				return true
			}
		}
	}
	return false
}

func isMySQLCalendarWordSeg(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday",
		"mon", "tue", "tues", "wed", "thu", "thur", "thurs", "fri", "sat", "sun",
		"january", "february", "march", "april", "may", "june", "july", "august",
		"september", "october", "november", "december",
		"jan", "feb", "mar", "apr", "jun", "jul", "aug", "sep", "sept", "oct", "nov", "dec":
		return true
	}
	return false
}

func isMySQLPlainAlphaIdentSeg(s string) bool {
	if len(s) == 0 || len(s) > 48 {
		return false
	}
	hasAlpha := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			hasAlpha = true
			continue
		}
		if (c == '_' || c == '-') && i > 0 && i+1 < len(s) {
			continue
		}
		return false
	}
	return hasAlpha
}

func isMySQLIdentityPrefixNoun(head string) bool {
	s := strings.ToLower(strings.TrimSpace(head))
	s = strings.ReplaceAll(s, "-", "_")
	switch s {
	case "user", "users", "customer", "customers", "tenant", "tenants",
		"account", "accounts", "owner", "owners", "org", "orgs",
		"organization", "organizations", "client", "clients",
		"member", "members", "actor", "actors", "role", "roles",
		"email", "emails", "subject", "subjects", "payer", "payee",
		"sender", "receiver", "recipient", "principal", "author",
		"creator", "assignee", "login", "person", "profile":
		return true
	}
	return false
}

type mysqlSolePeerSlot struct{}

type mysqlSoleSlotRow struct {
	mockName string
	slots    []string
}

type mysqlSolePeerState struct {
	mu       sync.Mutex
	built    bool
	builtKey uint64
	byShape  map[mysqlWriteShapeKey][]mysqlSoleSlotRow
}

func (s *mysqlSolePeerState) invalidateIfStale(db integrations.MockMemDb) bool {
	cur, ok := mysqlKnownSetKey(db)
	s.mu.Lock()
	if !s.built {
		s.mu.Unlock()
		return true
	}
	if !ok || cur == 0 || !integrations.KeptGeneration(cur) || cur != s.builtKey {
		s.built = false
		s.builtKey = 0
		s.byShape = nil
		s.mu.Unlock()
		return true
	}
	s.mu.Unlock()
	return false
}

func (s *mysqlSolePeerState) armWhenRestaged(db integrations.MockMemDb) {
	target := unwrapMySQLRootMockDb(db)
	if target == nil {
		return
	}
	var inArm atomic.Bool
	inArm.Store(true)
	integrations.WhenRestaged(target, mysqlSolePeerSlot{}, func() {
		if !s.invalidateIfStale(target) && !inArm.Load() {
			s.armWhenRestaged(target)
		}
	})
	inArm.Store(false)
	s.invalidateIfStale(target)
}

func loadMySQLSolePeerRows(mockDb integrations.MockMemDb) map[mysqlWriteShapeKey][]mysqlSoleSlotRow {
	if mockDb == nil {
		return nil
	}
	target := unwrapMySQLRootMockDb(mockDb)
	curKey, curOK := mysqlKnownSetKey(mockDb)
	var st *mysqlSolePeerState
	if target != nil && curOK && curKey != 0 && integrations.KeptGeneration(curKey) {
		if v, ok := integrations.Keep(target, mysqlSolePeerSlot{}, func() any {
			return &mysqlSolePeerState{}
		}); ok {
			st, _ = v.(*mysqlSolePeerState)
		}
	}
	if st != nil {
		st.mu.Lock()
		if st.built && st.builtKey == curKey {
			rows := st.byShape
			st.mu.Unlock()
			return rows
		}
		st.mu.Unlock()
	}

	byShape := make(map[mysqlWriteShapeKey][]mysqlSoleSlotRow, 16)
	seenNames := make(map[string]struct{}, 64)
	addMock := func(m *models.Mock) {
		if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) != 1 {
			return
		}
		if m.Name != "" {
			if _, dup := seenNames[m.Name]; dup {
				return
			}
			seenNames[m.Name] = struct{}{}
		}
		r := m.Spec.MySQLRequests[0]
		if r.Header == nil {
			return
		}
		switch r.Header.Type {
		case comQuery:
			qp, ok := r.Message.(*mysql.QueryPacket)
			if !ok || qp == nil || qp.Query == "" {
				return
			}
			id := sqlStatementIdentity(qp.Query)
			if id == "" || readsQueryAttributes(id) {
				return
			}
			sh := extractQueryShape(id)
			if sh == nil || !sh.ok || len(sh.literals) == 0 {
				return
			}
			slots := make([]string, len(sh.literals))
			for i, lit := range sh.literals {
				slots[i] = unquoteSQLLiteral(lit)
			}
			key := mysqlWriteShapeKey{reqType: comQuery, shape: sh.template}
			byShape[key] = append(byShape[key], mysqlSoleSlotRow{mockName: m.Name, slots: slots})
		case comStmtExecute:
			ep, ok := r.Message.(*mysql.StmtExecutePacket)
			if !ok || ep == nil || len(ep.Parameters) == 0 || mysqlExecAllRecordedParamsNull(ep) {
				return
			}
			q := r.StoredQuery()
			if q == "" {
				return
			}
			id := sqlStatementIdentity(q)
			if id == "" || readsQueryAttributes(id) {
				return
			}
			nParams := len(ep.Parameters)
			if ep.ParameterCount > 0 && ep.ParameterCount < nParams {
				nParams = ep.ParameterCount
			}
			slots := make([]string, nParams)
			for i := 0; i < nParams; i++ {
				txt, sOK := rawMySQLParamScalarText(ep.Parameters[i].Value)
				if !sOK {
					return
				}
				slots[i] = txt
			}
			key := mysqlWriteShapeKey{reqType: comStmtExecute, shape: foldKey(id)}
			byShape[key] = append(byShape[key], mysqlSoleSlotRow{mockName: m.Name, slots: slots})
		}
	}

	visitedRange := false
	loadErr := false
	var seenRangeNames map[string]struct{}
	rangeOK, rangeErr := integrations.RangeRecordedSetRequestsOnly(mockDb, models.MySQL, func(name string, load func() (*models.Mock, error)) bool {
		visitedRange = true
		m, err := load()
		if err != nil {
			loadErr = true
			return true
		}
		if m != nil {
			if name != "" {
				if seenRangeNames == nil {
					seenRangeNames = make(map[string]struct{}, 16)
				}
				seenRangeNames[name] = struct{}{}
			}
			addMock(m)
		}
		return true
	})
	if !visitedRange || (rangeErr == nil && !rangeOK) {
		_, allErr := integrations.RangeAllRecordedSetRequestsOnly(mockDb, func(name string, load func() (*models.Mock, error)) bool {
			if name != "" && seenRangeNames != nil {
				if _, already := seenRangeNames[name]; already {
					return true
				}
			}
			m, err := load()
			if err != nil {
				loadErr = true
				return true
			}
			if m != nil && m.Kind == models.MySQL {
				addMock(m)
			}
			return true
		})
		if rangeErr == nil {
			rangeErr = allErr
		}
	}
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

	if st != nil {
		afterKey, afterOK := mysqlKnownSetKey(mockDb)
		shouldArm := false
		if rangeErr == nil && !loadErr && curOK && afterOK && curKey != 0 && afterKey == curKey && integrations.KeptGeneration(curKey) {
			st.mu.Lock()
			if !st.built || st.builtKey != curKey {
				st.byShape = byShape
				st.builtKey = curKey
				st.built = true
				shouldArm = true
			} else {
				byShape = st.byShape
			}
			st.mu.Unlock()
		}
		if shouldArm {
			st.armWhenRestaged(mockDb)
		}
	}
	return byShape
}

const maxMySQLSolePeerShapeCacheEntries = 1024

type mysqlSolePeerShapeCacheSlot struct{}

type mysqlSolePeerShapeCache struct {
	mu       sync.Mutex
	armed    bool
	builtKey uint64
	byShape  map[mysqlWriteShapeKey][]mysqlSoleSlotRow
}

const (
	maxMySQLSoleSlotCachedLen = 4096
	mysqlSoleHashedPrefix     = "\x00h:"
)

func compactMySQLSoleSlotValue(txt string) string {
	if len(txt) <= maxMySQLSoleSlotCachedLen {
		return txt
	}
	sum := sha256.Sum256([]byte(txt))
	jsonFlag := "0"
	if isJSONContainerString(txt) {
		jsonFlag = "1"
	}
	prefix := txt
	if len(prefix) > 64 {
		prefix = prefix[:64]
	}
	return mysqlSoleHashedPrefix + hex.EncodeToString(sum[:]) + ":" + strconv.Itoa(len(txt)) + ":" + jsonFlag + ":" + prefix
}

func unpackMySQLSoleSlotValue(v string) (raw string, isHashed bool, isJSON bool) {
	if !strings.HasPrefix(v, mysqlSoleHashedPrefix) {
		return v, false, false
	}
	rest := v[len(mysqlSoleHashedPrefix):]
	// format: <64-hex-sha256>:<len>:<0|1>:<prefix64>
	p1 := strings.IndexByte(rest, ':')
	if p1 < 0 {
		return "", true, false
	}
	rest2 := rest[p1+1:]
	p2 := strings.IndexByte(rest2, ':')
	if p2 < 0 {
		return "", true, false
	}
	rest3 := rest2[p2+1:]
	p3 := strings.IndexByte(rest3, ':')
	if p3 < 0 {
		return "", true, false
	}
	return rest3[p3+1:], true, rest3[:p3] == "1"
}

func loadMySQLSolePeerRowsForShape(mockDb integrations.MockMemDb, shapeKey mysqlWriteShapeKey) ([]mysqlSoleSlotRow, bool) {
	if mockDb == nil || shapeKey.reqType != comStmtExecute || shapeKey.shape == "" {
		return nil, false
	}
	setKey, hasSet := mysqlKnownSetKey(mockDb)
	cacheable := hasSet && setKey != 0 && integrations.KeptGeneration(setKey)
	var st *mysqlSolePeerShapeCache
	if cacheable {
		if v, kept := integrations.Keep(mockDb, mysqlSolePeerShapeCacheSlot{}, func() any {
			return &mysqlSolePeerShapeCache{}
		}); kept {
			st, _ = v.(*mysqlSolePeerShapeCache)
			if st != nil {
				st.mu.Lock()
				if st.builtKey == setKey && st.byShape != nil {
					if cached, hit := st.byShape[shapeKey]; hit {
						st.mu.Unlock()
						return cached, true
					}
				}
				st.mu.Unlock()
			}
		}
	}
	keys := []string{keyExecute + shapeKey.shape, keyExecute + "<unnamed>", integrations.KeylessRequestKey}
	var rows []mysqlSoleSlotRow
	seen := make(map[string]struct{}, 16)
	addMock := func(m *models.Mock) {
		if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) == 0 {
			return
		}
		if m.Name != "" {
			if _, dup := seen[m.Name]; dup {
				return
			}
			seen[m.Name] = struct{}{}
		}
		r0 := m.Spec.MySQLRequests[0]
		if r0.Header == nil || r0.Header.Type != comStmtExecute {
			return
		}
		ep, ok := r0.Message.(*mysql.StmtExecutePacket)
		if !ok || ep == nil || len(ep.Parameters) == 0 || mysqlExecAllRecordedParamsNull(ep) {
			return
		}
		q := r0.StoredQuery()
		if q == "" {
			return
		}
		id := sqlStatementIdentity(q)
		if id == "" || readsQueryAttributes(id) || foldKey(id) != shapeKey.shape {
			return
		}
		nParams := len(ep.Parameters)
		if ep.ParameterCount > 0 && ep.ParameterCount < nParams {
			nParams = ep.ParameterCount
		}
		slots := make([]string, nParams)
		for i := 0; i < nParams; i++ {
			txt, sOK := rawMySQLParamScalarText(ep.Parameters[i].Value)
			if !sOK {
				return
			}
			slots[i] = compactMySQLSoleSlotValue(txt)
		}
		rows = append(rows, mysqlSoleSlotRow{mockName: m.Name, slots: slots})
	}
	loadErr := false
	usedIdx, err := integrations.RangeRecordedSetByKeys(mockDb, models.MySQL, keys, func(_ string, load func() (*models.Mock, error)) bool {
		m, lerr := load()
		if lerr != nil {
			loadErr = true
			return true
		}
		if m != nil {
			addMock(m)
		}
		return true
	})
	if !usedIdx || err != nil {
		return nil, false
	}
	if st != nil && cacheable && !loadErr {
		if afterKey, afterOK := mysqlKnownSetKey(mockDb); afterOK && afterKey == setKey {
			shouldArm := false
			st.mu.Lock()
			if st.builtKey != setKey {
				st.builtKey = setKey
				st.byShape = make(map[mysqlWriteShapeKey][]mysqlSoleSlotRow, 16)
			}
			if st.byShape == nil {
				st.byShape = make(map[mysqlWriteShapeKey][]mysqlSoleSlotRow, 16)
			}
			if len(st.byShape) < maxMySQLSolePeerShapeCacheEntries {
				st.byShape[shapeKey] = rows
			}
			if !st.armed {
				st.armed = true
				shouldArm = true
			}
			st.mu.Unlock()
			if shouldArm {
				integrations.WhenRestaged(mockDb, mysqlSolePeerShapeCacheSlot{}, func() {
					st.mu.Lock()
					st.armed = false
					st.builtKey = 0
					st.byShape = nil
					st.mu.Unlock()
				})
			}
		}
	}
	return rows, true
}

func mysqlSetHasPeerDiffOnlyAtSlot(
	mockDb integrations.MockMemDb,
	shapeKey mysqlWriteShapeKey,
	candName string,
	candSlots []string,
	diffIdx int,
	recVal string,
) bool {
	if mockDb == nil || len(candSlots) == 0 || diffIdx < 0 || diffIdx >= len(candSlots) {
		return false
	}
	rows, keyedOK := loadMySQLSolePeerRowsForShape(mockDb, shapeKey)
	if !keyedOK {
		byShape := loadMySQLSolePeerRows(mockDb)
		rows = byShape[shapeKey]
	}
	compactCand := make([]string, len(candSlots))
	for k, v := range candSlots {
		compactCand[k] = compactMySQLSoleSlotValue(v)
	}
	compactRec := compactMySQLSoleSlotValue(recVal)
	for i := range rows {
		row := &rows[i]
		if row.mockName != "" && row.mockName == candName {
			continue
		}
		if len(row.slots) != len(candSlots) {
			continue
		}
		sameOthers := true
		for k := range candSlots {
			if k == diffIdx {
				continue
			}
			if row.slots[k] != compactCand[k] {
				sameOthers = false
				break
			}
		}
		if !sameOthers {
			continue
		}
		otherVal := row.slots[diffIdx]
		if otherVal == "" || otherVal == compactRec {
			continue
		}
		if otherPrefix, isHashed, isJSON := unpackMySQLSoleSlotValue(otherVal); isHashed {
			if isJSON {
				continue
			}
			if mysqlSoleCallHasChangedIdentityPrefix(recVal, otherPrefix) {
				continue
			}
			return true
		}
		if isJSONContainerString(otherVal) || isMySQLPlainNumber(otherVal) {
			continue
		}
		if mysqlSoleCallHasChangedIdentityPrefix(recVal, otherVal) {
			continue
		}
		return true
	}
	return false
}

func mysqlMockHasSoleWriteShape(
	m *models.Mock,
	reqType string,
	liveShape *queryShape,
	liveStmtFold string,
	actExec *mysql.StmtExecutePacket,
	liveParams []mysql.Parameter,
) bool {
	if m == nil || len(m.Spec.MySQLRequests) == 0 {
		return false
	}
	switch reqType {
	case comQuery:
		for i := range m.Spec.MySQLRequests {
			if qp, ok := m.Spec.MySQLRequests[i].Message.(*mysql.QueryPacket); ok && qp != nil && qp.Query != "" {
				recShape := extractQueryShape(sqlStatementIdentity(qp.Query))
				return recShape != nil && recShape.ok &&
					recShape.template == liveShape.template &&
					len(recShape.literals) == len(liveShape.literals)
			}
		}
		return false
	case comStmtExecute:
		for i := range m.Spec.MySQLRequests {
			if ep, ok := m.Spec.MySQLRequests[i].Message.(*mysql.StmtExecutePacket); ok && ep != nil {
				if q := m.Spec.MySQLRequests[i].StoredQuery(); q != "" {
					if foldKey(sqlStatementIdentity(q)) != liveStmtFold {
						return false
					}
				}
				recParams := ep.Parameters[:recordedAttributesFrom(ep, actExec, true, len(liveParams))]
				return len(recParams) == len(liveParams)
			}
		}
		return false
	default:
		return false
	}
}

func extractMySQLSoleWriteSingleDiff(
	cand *models.Mock,
	reqType string,
	liveShape *queryShape,
	actExec *mysql.StmtExecutePacket,
	liveParams []mysql.Parameter,
) (diffIdx int, recVal, liveVal, fieldPath string, candSlots []string, ok bool) {
	if cand == nil || len(cand.Spec.MySQLRequests) == 0 {
		return 0, "", "", "", nil, false
	}
	switch reqType {
	case comQuery:
		var expQ *mysql.QueryPacket
		for i := range cand.Spec.MySQLRequests {
			if qp, qOK := cand.Spec.MySQLRequests[i].Message.(*mysql.QueryPacket); qOK && qp != nil && qp.Query != "" {
				expQ = qp
				break
			}
		}
		if expQ == nil {
			return 0, "", "", "", nil, false
		}
		recShape := extractQueryShape(sqlStatementIdentity(expQ.Query))
		if recShape == nil || !recShape.ok || recShape.template != liveShape.template || len(recShape.literals) != len(liveShape.literals) {
			return 0, "", "", "", nil, false
		}
		diffIdx = -1
		candSlots = make([]string, len(recShape.literals))
		for k := range liveShape.literals {
			candSlots[k] = unquoteSQLLiteral(recShape.literals[k])
			if recShape.literals[k] != liveShape.literals[k] {
				if diffIdx >= 0 {
					return 0, "", "", "", nil, false
				}
				diffIdx = k
			}
		}
		if diffIdx < 0 {
			return 0, "", "", "", nil, false
		}
		recVal = candSlots[diffIdx]
		liveVal = unquoteSQLLiteral(liveShape.literals[diffIdx])
		if recVal == "" || liveVal == "" || recVal == liveVal {
			return 0, "", "", "", nil, false
		}
		return diffIdx, recVal, liveVal, "body.query.literals." + strconv.Itoa(diffIdx), candSlots, true

	case comStmtExecute:
		var expExec *mysql.StmtExecutePacket
		for i := range cand.Spec.MySQLRequests {
			if ep, eOK := cand.Spec.MySQLRequests[i].Message.(*mysql.StmtExecutePacket); eOK && ep != nil {
				expExec = ep
				break
			}
		}
		if expExec == nil {
			return 0, "", "", "", nil, false
		}
		recParams := expExec.Parameters[:recordedAttributesFrom(expExec, actExec, true, len(liveParams))]
		if len(recParams) != len(liveParams) {
			return 0, "", "", "", nil, false
		}
		checkTypes := typesSentByBoth(expExec, actExec)
		diffIdx = -1
		candSlots = make([]string, len(recParams))
		for k := range liveParams {
			if txt, sOK := rawMySQLParamScalarText(recParams[k].Value); sOK {
				candSlots[k] = txt
			}
			if !sameMySQLParamExact(recParams[k], liveParams[k], checkTypes) {
				if diffIdx >= 0 {
					return 0, "", "", "", nil, false
				}
				diffIdx = k
			}
		}
		if diffIdx < 0 {
			return 0, "", "", "", nil, false
		}
		if mysqlParamBroadKind(recParams[diffIdx].Value) != mysqlParamBroadKind(liveParams[diffIdx].Value) {
			return 0, "", "", "", nil, false
		}
		var rOK, lOK bool
		recVal, rOK = rawMySQLParamScalarText(recParams[diffIdx].Value)
		liveVal, lOK = rawMySQLParamScalarText(liveParams[diffIdx].Value)
		if !rOK || !lOK || recVal == "" || liveVal == "" || recVal == liveVal {
			return 0, "", "", "", nil, false
		}
		return diffIdx, recVal, liveVal, "body.parameters." + strconv.Itoa(diffIdx) + ".value", candSlots, true
	default:
		return 0, "", "", "", nil, false
	}
}

// isMySQLSoleWriteIdentityField reports whether colName identifies a principal,
// tenant, account, login, session, role, or credential column that must never
// be bridged across differing values by the sole-own-call fallback.
func isMySQLSoleWriteIdentityField(colName string) bool {
	if colName == "" {
		return false
	}
	if isMySQLIdentityFieldName(colName) || dynamicval.IsCredentialFieldName(colName) {
		return true
	}
	s := strings.ToLower(strings.TrimSpace(colName))
	if dot := strings.LastIndexByte(s, '.'); dot >= 0 && dot+1 < len(s) {
		s = s[dot+1:]
	}
	s = strings.Trim(s, "`\"[]")
	s = strings.ReplaceAll(s, "-", "_")
	switch s {
	case "login", "login_id", "login_name", "user_login",
		"session", "session_token", "session_key", "jwt",
		"credential", "credentials", "identity", "identity_id",
		"caller", "caller_id", "who", "who_id",
		"tenant_name", "customer_name", "account_name", "org_name", "owner_name",
		"access_key", "secret_key", "passcode", "pin":
		return true
	}
	return false
}

func mysqlSoleWriteAllowsPlainAlphaDiff(
	mockDb integrations.MockMemDb,
	evalOpts dynamicval.Options,
	colName, recVal, liveVal string,
) bool {
	if evalOpts.IndexIncomplete || evalOpts.MockReplay {
		return false
	}
	if isMySQLSoleWriteAmountOrNumericCol(colName) || isMySQLSoleWriteEnumOrStatusCol(colName) {
		return false
	}
	if mysqlSoleCallHasChangedIdentityPrefix(recVal, liveVal) {
		return false
	}
	rCmp, lCmp := recVal, liveVal
	if rColon, lColon := strings.IndexByte(recVal, ':'), strings.IndexByte(liveVal, ':'); rColon > 0 && lColon > 0 {
		rHead, lHead := recVal[:rColon], liveVal[:lColon]
		if !isMySQLPlainAlphaIdentSeg(rHead) || !isMySQLPlainAlphaIdentSeg(lHead) ||
			!strings.EqualFold(rHead, lHead) || isMySQLIdentityPrefixNoun(rHead) {
			return false
		}
		rCmp = recVal[rColon+1:]
		lCmp = liveVal[lColon+1:]
	}
	plainOK := isMySQLSoleWritePlainAlphaText(rCmp) && isMySQLSoleWritePlainAlphaText(lCmp)
	alnumOK := isMySQLSoleCallOpaqueShortAlnum(rCmp) && isMySQLSoleCallOpaqueShortAlnum(lCmp)
	if !plainOK && !alnumOK {
		return false
	}
	return !mysqlSoleWriteValueKnownFromOrigin(mockDb, evalOpts, colName, recVal, liveVal)
}

func isMySQLSoleWritePlainAlphaText(s string) bool {
	const (
		minPlainAlphaLen = 4
		maxPlainAlphaLen = 64
	)
	if len(s) < minPlainAlphaLen || len(s) > maxPlainAlphaLen {
		return false
	}
	isAlpha := func(c byte) bool {
		return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
	}
	if !isAlpha(s[0]) || !isAlpha(s[len(s)-1]) {
		return false
	}
	prevSep := false
	hasLower := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			hasLower = true
			prevSep = false
			continue
		}
		if c >= 'A' && c <= 'Z' {
			prevSep = false
			continue
		}
		if (c == '_' || c == '-') && !prevSep {
			prevSep = true
			continue
		}
		return false
	}
	// Refuse ALL-CAPS enum words (e.g. PAID, FAILED, SHIPPED, OPEN, CLOSED,
	// PENDING, CANCELLED) so changed status/enum values never silently match.
	return hasLower
}

// isMySQLSoleCallOpaqueShortAlnum reports whether s is a non-entity opaque
// alphanumeric token (len >= 4, pure ASCII letters and digits with zero
// separators, both letters and digits present, and at least 2 letter<->digit
// transitions such as "x7f3", "k9d2", "m5t1"). Prefix-digit entity IDs like
// "mix-0", "c-17", "order_42", "cart:1001", "same0", and "item1" return false.
func isMySQLSoleCallOpaqueShortAlnum(s string) bool {
	const (
		minAlnumLen = 4
		maxAlnumLen = 32
	)
	if len(s) < minAlnumLen || len(s) > maxAlnumLen {
		return false
	}
	hasAlpha := false
	hasDigit := false
	prevKind := 0 // 1 = alpha, 2 = digit
	transitions := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		kind := 0
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			hasAlpha = true
			kind = 1
		} else if c >= '0' && c <= '9' {
			hasDigit = true
			kind = 2
		} else {
			return false
		}
		if prevKind != 0 && kind != prevKind {
			transitions++
		}
		prevKind = kind
	}
	return hasAlpha && hasDigit && transitions >= 2
}

// isMySQLPrefixDigitEntityID reports whether s has the shape
// "<alpha-prefix><sep><digits>" where sep is ':', '_', or '-' (e.g.
// "mix-0", "c-17", "order_42", "cart:1001").
func isMySQLPrefixDigitEntityID(s string) bool {
	if len(s) < 3 || len(s) > 64 {
		return false
	}
	sep := strings.LastIndexAny(s, ":-_")
	if sep <= 0 || sep+1 >= len(s) {
		return false
	}
	head := s[:sep]
	tail := s[sep+1:]
	if !isMySQLPlainAlphaIdentSeg(head) {
		return false
	}
	for i := 0; i < len(tail); i++ {
		if tail[i] < '0' || tail[i] > '9' {
			return false
		}
	}
	return true
}

func isMySQLSoleWriteAmountOrNumericCol(colName string) bool {
	if colName == "" {
		return false
	}
	s := strings.ToLower(strings.TrimSpace(colName))
	if dot := strings.LastIndexByte(s, '.'); dot >= 0 && dot+1 < len(s) {
		s = s[dot+1:]
	}
	s = strings.Trim(s, "`\"[]")
	s = strings.ReplaceAll(s, "-", "_")
	switch s {
	case "amount", "balance", "price", "total", "subtotal", "cost", "fee", "tax",
		"rate", "qty", "quantity", "count", "limit", "offset", "page", "size",
		"score", "weight", "currency", "currency_code", "delta",
		"order_no", "order_number", "invoice_no", "invoice_number":
		return true
	}
	return false
}

func isMySQLSoleWriteEnumOrStatusCol(colName string) bool {
	if colName == "" {
		return false
	}
	s := strings.ToLower(strings.TrimSpace(colName))
	if dot := strings.LastIndexByte(s, '.'); dot >= 0 && dot+1 < len(s) {
		s = s[dot+1:]
	}
	s = strings.Trim(s, "`\"[]")
	s = strings.ReplaceAll(s, "-", "_")
	switch s {
	case "status", "state", "stage", "type", "kind", "role", "tier", "level",
		"mode", "phase", "action", "event", "result", "outcome", "priority",
		"severity", "category", "scope", "env", "environment", "channel",
		"method", "op", "operation", "code", "reason", "flag", "visibility",
		"access":
		return true
	}
	for _, suf := range []string{"status", "state", "stage", "type", "_kind", "_role", "_mode", "_code"} {
		if strings.HasSuffix(s, suf) {
			return true
		}
	}
	return false
}

func mysqlSoleWriteValueKnownFromOrigin(
	mockDb integrations.MockMemDb,
	evalOpts dynamicval.Options,
	colName, recVal, liveVal string,
) bool {
	if mockDb != nil {
		inbound, unread := integrations.InboundOriginOf(mockDb)
		if unread {
			return true
		}
		if inbound != nil {
			checkInbound := func(v string) bool {
				if v == "" {
					return false
				}
				if inbound.FromOutside(v) || inbound.HasOutsideWordOrPhrase(v) ||
					inbound.Contains(v) {
					return true
				}
				if colName != "" && inbound.HasInboundFieldValue(colName, v) {
					return true
				}
				if low := strings.ToLower(v); low != v {
					if inbound.FromOutside(low) || inbound.HasOutsideWordOrPhrase(low) ||
						inbound.Contains(low) {
						return true
					}
					if colName != "" && inbound.HasInboundFieldValue(colName, low) {
						return true
					}
				}
				return false
			}
			if checkInbound(recVal) || checkInbound(liveVal) {
				return true
			}
		}
	}
	checkOpts := func(v string) bool {
		if v == "" {
			return false
		}
		if evalOpts.IsKnownValue != nil && evalOpts.IsKnownValue(v) {
			return true
		}
		if evalOpts.IsInboundFieldValue != nil && colName != "" && evalOpts.IsInboundFieldValue(colName, v) {
			return true
		}
		if evalOpts.WasAnsweredBefore != nil && !evalOpts.RecordedAt.IsZero() && evalOpts.WasAnsweredBefore(v, evalOpts.RecordedAt) {
			return true
		}
		if evalOpts.SeenClear != nil && evalOpts.SeenClear(v) {
			return true
		}
		if low := strings.ToLower(v); low != v {
			if evalOpts.IsKnownValue != nil && evalOpts.IsKnownValue(low) {
				return true
			}
		}
		return false
	}
	if checkOpts(recVal) || checkOpts(liveVal) {
		return true
	}
	if evalOpts.RecClearCount != nil && evalOpts.RecClearCount(recVal) > 1 {
		return true
	}
	if evalOpts.LiveClearCount != nil && evalOpts.LiveClearCount(liveVal) > 1 {
		return true
	}
	return false
}

func noticeMySQLSoleUnusedOwnCallOnce(logger *zap.Logger, mockDb integrations.MockMemDb, isWrite bool, sqlShape, fieldPath string) {
	if logger == nil || isProbeMockDb(mockDb) {
		return
	}
	kind := "sole_own_read"
	msg := "mysql replay notice: served sole unused own read whose differing field matched another recording (reported once per test set)"
	if isWrite {
		kind = "sole_own_write"
		msg = "mysql replay notice: served sole unused own write whose differing field matched another recording (reported once per test set)"
	}
	key := kind + ":" + sqlShape + ":" + fieldPath
	if !markMySQLDynamicNoticeOnce(logger, mockDb, key) {
		return
	}
	logger.Info(msg,
		zap.String("statement", sqlShape),
		zap.String("field", fieldPath))
}
