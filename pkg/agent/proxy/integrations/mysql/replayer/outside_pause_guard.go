package replayer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

type mysqlCanonicalOK struct {
	Kind         string `json:"k"`
	AffectedRows uint64 `json:"a"`
	LastInsertID uint64 `json:"id"`
	Info         string `json:"i,omitempty"`
}

type mysqlCanonicalErr struct {
	Kind    string `json:"k"`
	Code    uint16 `json:"c"`
	State   string `json:"s,omitempty"`
	Message string `json:"m,omitempty"`
}

type mysqlCanonicalRS struct {
	Kind string           `json:"k"`
	Cols []string         `json:"cols"`
	Rows []map[string]any `json:"rows"`
}

type mysqlCanonicalPrep struct {
	Kind   string `json:"k"`
	Cols   uint16 `json:"c"`
	Params uint16 `json:"p"`
}

type mysqlCanonicalOther struct {
	Kind string `json:"k"`
	Msg  any    `json:"m,omitempty"`
}

// mysqlCanonicalAnswerBytes returns canonical JSON bytes representing the
// semantic data of a MySQL mock's recorded responses while stripping wire
// packet receipts (SequenceID, PayloadLength, raw Payload, StatusFlags,
// Warnings, and server-assigned StatementID). Spilled responses return nil so
// AnswersEqualApartFromTimes fails safe as carrying data.
func mysqlCanonicalAnswerBytes(m *models.Mock) []byte {
	if m == nil || m.HasSpilledResponse() || len(m.Spec.MySQLResponses) == 0 {
		return nil
	}
	items := make([]any, 0, len(m.Spec.MySQLResponses))
	for i := range m.Spec.MySQLResponses {
		resp := &m.Spec.MySQLResponses[i]
		switch msg := resp.Message.(type) {
		case *mysql.OKPacket:
			if msg == nil {
				items = append(items, mysqlCanonicalOK{Kind: "ok"})
			} else {
				items = append(items, mysqlCanonicalOK{
					Kind:         "ok",
					AffectedRows: msg.AffectedRows,
					LastInsertID: msg.LastInsertID,
					Info:         msg.Info,
				})
			}
		case mysql.OKPacket:
			items = append(items, mysqlCanonicalOK{
				Kind:         "ok",
				AffectedRows: msg.AffectedRows,
				LastInsertID: msg.LastInsertID,
				Info:         msg.Info,
			})
		case *mysql.ERRPacket:
			if msg == nil {
				items = append(items, mysqlCanonicalErr{Kind: "err"})
			} else {
				items = append(items, mysqlCanonicalErr{
					Kind:    "err",
					Code:    msg.ErrorCode,
					State:   msg.SQLState,
					Message: msg.ErrorMessage,
				})
			}
		case mysql.ERRPacket:
			items = append(items, mysqlCanonicalErr{
				Kind:    "err",
				Code:    msg.ErrorCode,
				State:   msg.SQLState,
				Message: msg.ErrorMessage,
			})
		case *mysql.TextResultSet:
			if msg == nil {
				items = append(items, mysqlCanonicalRS{Kind: "rs"})
			} else {
				items = append(items, mysqlCanonicalTextRS(msg))
			}
		case *mysql.BinaryProtocolResultSet:
			if msg == nil {
				items = append(items, mysqlCanonicalRS{Kind: "rs"})
			} else {
				items = append(items, mysqlCanonicalBinaryRS(msg))
			}
		case *mysql.StmtPrepareOkPacket:
			if msg == nil {
				items = append(items, mysqlCanonicalPrep{Kind: "prep"})
			} else {
				items = append(items, mysqlCanonicalPrep{
					Kind:   "prep",
					Cols:   msg.NumColumns,
					Params: msg.NumParams,
				})
			}
		default:
			kind := ""
			if resp.Header != nil {
				kind = resp.Header.Type
			}
			items = append(items, mysqlCanonicalOther{Kind: kind, Msg: msg})
		}
	}
	b, err := json.Marshal(items)
	if err != nil {
		return nil
	}
	return b
}

func mysqlCanonicalColNames(cols []*mysql.ColumnDefinition41) []string {
	names := make([]string, len(cols))
	for i, c := range cols {
		if c != nil {
			names[i] = c.Name
		}
	}
	return names
}

func mysqlCanonicalRowValue(v any) any {
	switch tv := v.(type) {
	case nil, bool, string, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return tv
	case []byte:
		return string(tv)
	default:
		return fmt.Sprint(tv)
	}
}

func mysqlCanonicalTextRS(rs *mysql.TextResultSet) mysqlCanonicalRS {
	cols := mysqlCanonicalColNames(rs.Columns)
	rows := make([]map[string]any, 0, len(rs.Rows))
	for _, r := range rs.Rows {
		if r == nil {
			continue
		}
		row := make(map[string]any, len(r.Values))
		for j, cell := range r.Values {
			colName := cell.Name
			if colName == "" && j < len(cols) && cols[j] != "" {
				colName = cols[j]
			}
			if colName == "" {
				colName = "c" + strconv.Itoa(j)
			}
			row[colName] = mysqlCanonicalRowValue(cell.Value)
		}
		rows = append(rows, row)
	}
	return mysqlCanonicalRS{Kind: "rs", Cols: cols, Rows: rows}
}

func mysqlCanonicalBinaryRS(rs *mysql.BinaryProtocolResultSet) mysqlCanonicalRS {
	cols := mysqlCanonicalColNames(rs.Columns)
	rows := make([]map[string]any, 0, len(rs.Rows))
	for _, r := range rs.Rows {
		if r == nil {
			continue
		}
		row := make(map[string]any, len(r.Values))
		for j, cell := range r.Values {
			colName := cell.Name
			if colName == "" && j < len(cols) && cols[j] != "" {
				colName = cols[j]
			}
			if colName == "" {
				colName = "c" + strconv.Itoa(j)
			}
			row[colName] = mysqlCanonicalRowValue(cell.Value)
		}
		rows = append(rows, row)
	}
	return mysqlCanonicalRS{Kind: "rs", Cols: cols, Rows: rows}
}

// mysqlMockSlotMarkedNoiseWithVal reports whether slot slotIdx on mock m is
// marked as noise via either field-path ReqBodyNoise or value-regex Mock.Noise.
func mysqlMockSlotMarkedNoiseWithVal(m *models.Mock, isQuery bool, slotIdx int, recVal, _ string) bool {
	if m == nil {
		return false
	}
	if mysqlMockSlotMarkedNoise(m, isQuery, slotIdx) {
		return true
	}
	if len(m.Noise) > 0 && recVal != "" {
		if nc := util.NewNoiseChecker(m.Noise); nc != nil && nc.IsNoisy(recVal) {
			return true
		}
	}
	return false
}

// mysqlOutsideSlotIsListOrderOnly reports whether two differing MySQL slot
// values differ solely in JSON object key order or JSON array element order.
func mysqlOutsideSlotIsListOrderOnly(_ context.Context, rv, lv string) bool {
	if rv == lv || !isJSONContainerString(rv) || !isJSONContainerString(lv) {
		return false
	}
	return sameJSONStringValueUnordered(rv, lv)
}

type mysqlOutsidePauseCand struct {
	mock     *models.Mock
	pin      *dynamicval.ClockZonePin
	authRank int
	diffs    []integrations.OutsideWriteDiff
	fixedSig string
	fits     bool
}

type mysqlOutsidePauseOutcome uint8

const (
	mysqlOutsidePauseNoMatch mysqlOutsidePauseOutcome = iota
	mysqlOutsidePauseServed
	mysqlOutsidePauseRefused
	mysqlOutsidePauseAsToday
	mysqlOutsidePauseFallbackReleased
)

func mysqlOutsidePauseShapeKey(reqType, liveDB, sqlNorm, fixedSig string) string {
	h := sha256.Sum256([]byte(reqType + "\x00" + strings.ToLower(liveDB) + "\x00" + strings.ToLower(sqlNorm) + "\x00" + fixedSig))
	return "mysql:" + reqType + ":" + hex.EncodeToString(h[:16])
}

func mysqlAllOpenTestOutsideDiffsAllowed(diffs []integrations.OutsideWriteDiff) bool {
	if len(diffs) == 0 {
		return false
	}
	for _, d := range diffs {
		if d.MarkedOrMasked || d.ListOrderOnly {
			continue
		}
		if d.Verdict == dynamicval.VerdictAppMinted && d.Kind == dynamicval.KindTimestamp {
			continue
		}
		return false
	}
	return true
}

func mysqlMockIsPlainOKNoData(m *models.Mock) bool {
	if m == nil || len(m.Spec.MySQLResponses) != 1 || m.HasSpilledResponse() {
		return false
	}
	var lastID uint64
	var info string
	switch okp := m.Spec.MySQLResponses[0].Message.(type) {
	case *mysql.OKPacket:
		if okp == nil {
			return false
		}
		lastID = okp.LastInsertID
		info = okp.Info
	case mysql.OKPacket:
		lastID = okp.LastInsertID
		info = okp.Info
	default:
		return false
	}
	return lastID == 0 && isMySQLPlainOKStatusInfo(info)
}

// isMySQLPlainOKStatusInfo reports whether info is empty or a standard MySQL
// DML OK_Packet counter summary (e.g. "Rows matched: 1  Changed: 1  Warnings: 0"
// or "Records: 2  Duplicates: 0  Warnings: 0"), carrying only row-count status
// and never application row data.
func isMySQLPlainOKStatusInfo(info string) bool {
	if info == "" {
		return true
	}
	s := strings.TrimSpace(info)
	if !strings.HasPrefix(s, "Rows matched:") && !strings.HasPrefix(s, "Records:") {
		return false
	}
	prefixes := [...]string{
		"Rows matched:",
		"Changed:",
		"Warnings:",
		"Records:",
		"Duplicates:",
		"Deleted:",
		"Skipped:",
	}
	pairs := 0
	for len(s) > 0 {
		matched := false
		for _, p := range prefixes {
			if strings.HasPrefix(s, p) {
				s = strings.TrimLeft(s[len(p):], " ")
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
		digits := 0
		for digits < len(s) && s[digits] >= '0' && s[digits] <= '9' {
			digits++
		}
		if digits == 0 {
			return false
		}
		s = strings.TrimLeft(s[digits:], " ")
		pairs++
	}
	return pairs >= 2
}

func mysqlClassifyOutsideSlotDiff(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	m *models.Mock,
	isQuery bool,
	slotIdx int,
	colName string,
	slotRole mysqlOutsideSlotRole,
	hasRowKey bool,
	isWrite bool,
	atAppStart bool,
	obsChanging bool,
	rv, lv string,
	cOpts dynamicval.Options,
	allowSingle bool,
	singleSlot func() bool,
	slotVaries func() bool,
) (integrations.OutsideWriteDiff, bool) {
	if mysqlMockSlotMarkedNoiseWithVal(m, isQuery, slotIdx, rv, lv) {
		return integrations.OutsideWriteDiff{MarkedOrMasked: true}, true
	}
	if mysqlOutsideSlotIsListOrderOnly(ctx, rv, lv) {
		return integrations.OutsideWriteDiff{ListOrderOnly: true}, true
	}
	if !isWrite && slotRole == mysqlSlotRoleFilter && hasRowKey {
		return integrations.OutsideWriteDiff{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}, true
	}
	if isMySQLPlainNonDateInt(rv) && isMySQLPlainNonDateInt(lv) && !obsChanging {
		if cOpts.IsInboundPair != nil && cOpts.IsInboundPair(rv, lv) {
			return integrations.OutsideWriteDiff{}, false
		}
		if isWrite && slotRole == mysqlSlotRolePayload && atAppStart &&
			singleSlot != nil && !singleSlot() && slotVaries != nil && slotVaries() {
			return integrations.OutsideWriteDiff{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindID}, true
		}
		if allowSingle && singleSlot != nil && singleSlot() {
			return integrations.OutsideWriteDiff{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindID}, true
		}
		return integrations.OutsideWriteDiff{}, false
	}
	if looksLikeMySQLUUID36(rv) && looksLikeMySQLUUID36(lv) {
		if !isWrite && !integrations.AllowSingleRecordedOutsideValue(mockDb, m) {
			return integrations.OutsideWriteDiff{}, false
		}
		return integrations.OutsideWriteDiff{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindUUID}, true
	}
	cOpts.FieldName = colName
	if !cOpts.Now.IsZero() && mysqlValueLooksLikeClockDateOrTime(rv) && mysqlValueLooksLikeClockDateOrTime(lv) {
		if isWrite && !cOpts.RecordedAt.IsZero() &&
			dynamicval.OutsideToInsideClockMismatchWithOptions(rv, cOpts.RecordedAt, lv, cOpts.Now, cOpts) {
			return integrations.OutsideWriteDiff{}, false
		}
		if mysqlNearClockExactDistance(rv, lv, cOpts) ||
			!mysqlValueHasClockDistanceMismatch(mockDb, rv, lv, cOpts, isWrite, true, false) {
			return integrations.OutsideWriteDiff{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}, true
		}
		return integrations.OutsideWriteDiff{}, false
	}
	var tr mysqlUnclearTracker
	v, _ := evaluateMySQLCompoundOrIdentPairWithMode(ctx, colName, rv, lv, cOpts, false, false, &tr, nil)
	if v == dynamicval.VerdictAppMinted {
		knd := tr.outsideGuardKind()
		if !isWrite && knd != dynamicval.KindTimestamp && !integrations.AllowSingleRecordedOutsideValue(mockDb, m) {
			return integrations.OutsideWriteDiff{}, false
		}
		return integrations.OutsideWriteDiff{Verdict: v, Kind: knd}, true
	}
	if isWrite && v == dynamicval.VerdictUnclear {
		return integrations.OutsideWriteDiff{Verdict: v, Kind: tr.outsideGuardKind()}, true
	}
	if allowSingle && singleSlot != nil && singleSlot() {
		return integrations.OutsideWriteDiff{Verdict: dynamicval.VerdictUnclear, Kind: tr.outsideGuardKind()}, true
	}
	return integrations.OutsideWriteDiff{}, false
}

// decideMySQLOutsidePauseMock routes a non-exact outside-of-test (or late
// pause-n arriving inside an open test) MySQL call through the shared
// integrations.DecideOutsideChangedCall pause guard.
//
// Callers MUST pass ALL recorded outside-of-test candidates of the shape (both
// used and unused) so the shared guard accurately classifies whether recorded
// answers carry data and enforces present-pause-only + no-reuse semantics.
func decideMySQLOutsidePauseMock(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	cands []*models.Mock,
	liveSQL string,
	req mysql.Request,
	liveStatementParams int,
	decodeCtx *wire.DecodeContext,
	isWrite bool,
	inOpenTest bool,
	sharedEval **mysqlOutsideSecondLookEval,
) (*models.Mock, mysqlOutsidePauseOutcome) {
	if len(cands) == 0 || liveSQL == "" || req.Header == nil || integrations.MockReplaySession(mockDb) {
		return nil, mysqlOutsidePauseNoMatch
	}
	if !inOpenTest && isMySQLScopedMockReplayWithoutExactView(mockDb) {
		return nil, mysqlOutsidePauseFallbackReleased
	}
	reqType := req.Header.Type
	if reqType != comQuery && reqType != comStmtExecute {
		return nil, mysqlOutsidePauseNoMatch
	}

	var slEval *mysqlOutsideSecondLookEval
	if sharedEval != nil && *sharedEval != nil && (*sharedEval).isWrite == isWrite && (*sharedEval).liveSQL == liveSQL {
		slEval = *sharedEval
	} else {
		slEval = newMySQLOutsideSecondLookEval(mockDb, req, liveSQL, liveStatementParams, decodeCtx, isWrite)
		if sharedEval != nil {
			*sharedEval = slEval
		}
	}

	var baseOpts dynamicval.Options
	baseOptsReady := false
	getBaseOpts := func() dynamicval.Options {
		if !baseOptsReady {
			baseOpts = newMySQLDynamicValBaseOpts(nil, mockDb)
			baseOpts.AppZone = mysqlAppZoneOf(ctx)
			baseOptsReady = true
		}
		return baseOpts
	}
	liveDB, _ := mysqlLiveDBAndUser(decodeCtx)
	liveNorm := slEval.liveSQLNorm
	fnames := slEval.fnames
	liveShape := slEval.liveShape
	var liveCanon canonicalWriteSQL
	var liveCanonOK bool
	var liveCanonReady bool
	getLiveCanon := func() (canonicalWriteSQL, bool) {
		if !liveCanonReady {
			liveCanon, liveCanonOK = canonicalizeReorderedWriteSQL(liveSQL)
			liveCanonReady = true
		}
		return liveCanon, liveCanonOK
	}
	actExec := slEval.actExec
	liveParams := slEval.liveParams
	switch reqType {
	case comQuery:
		qp, _ := req.Message.(*mysql.QueryPacket)
		if qp == nil {
			return nil, mysqlOutsidePauseNoMatch
		}
	case comStmtExecute:
		if actExec == nil {
			return nil, mysqlOutsidePauseNoMatch
		}
	}

	roles, hasRowKey, rolesOK := slEval.roles, slEval.hasRowKey, slEval.rolesOK
	var slotVariesCache map[int]bool
	slotVariesFn := func(slotIdx int) bool {
		if v, ok := slotVariesCache[slotIdx]; ok {
			return v
		}
		firstVal := ""
		haveFirst := false
		varies := false
		for _, cm := range cands {
			if cm == nil || len(cm.Spec.MySQLRequests) == 0 || mysqlOutsideWriteBelongsToAnyTest(mockDb, cm) {
				continue
			}
			var val string
			var okVal bool
			switch reqType {
			case comQuery:
				if rs := extractQueryShape(queryMockSQL(cm)); rs != nil && rs.ok && liveShape != nil && liveShape.ok &&
					rs.template == liveShape.template && slotIdx < len(rs.literals) {
					val = unquoteSQLLiteral(rs.literals[slotIdx])
					okVal = true
				}
			case comStmtExecute:
				for j := range cm.Spec.MySQLRequests {
					if ep, ok := cm.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); ok && ep != nil && slotIdx < len(ep.Parameters) {
						if s, sOK := rawMySQLParamScalarText(ep.Parameters[slotIdx].Value); sOK {
							val = s
							okVal = true
						}
						break
					}
				}
			}
			if !okVal {
				continue
			}
			if !haveFirst {
				firstVal = val
				haveFirst = true
			} else if val != firstVal {
				varies = true
				break
			}
		}
		if slotVariesCache == nil {
			slotVariesCache = make(map[int]bool, 4)
		}
		slotVariesCache[slotIdx] = varies
		return varies
	}

	outsideDynamicTableDiffs := func(recSQL, liveText string, cOpts dynamicval.Options) ([]integrations.OutsideWriteDiff, bool) {
		pairs, ok := extractSQLDifferingTablePairs(recSQL, liveText)
		if !ok || len(pairs) == 0 {
			return nil, false
		}
		var out []integrations.OutsideWriteDiff
		for _, tp := range pairs {
			var tr mysqlUnclearTracker
			v, _ := evaluateMySQLCompoundOrIdentPairWithMode(ctx, "body.query.template", tp[0], tp[1], cOpts, true, false, &tr, nil)
			if v != dynamicval.VerdictAppMinted {
				return nil, false
			}
			out = append(out, integrations.OutsideWriteDiff{Verdict: v, Kind: tr.outsideGuardKind()})
		}
		return out, true
	}

	atAppStart := isMySQLAtAppStart(mockDb)
	var knownInboundCache map[string]bool
	liveKnownFromInbound := func(bOpts dynamicval.Options, lv string) bool {
		if lv == "" {
			return false
		}
		if v, ok := knownInboundCache[lv]; ok {
			return v
		}
		v := mysqlLiveValueKnownFromInbound(mockDb, bOpts, lv)
		if knownInboundCache == nil {
			knownInboundCache = make(map[string]bool, 4)
		}
		knownInboundCache[lv] = v
		return v
	}
	var obsChangingCache map[string]bool
	colObservedChanging := func(bOpts dynamicval.Options, colName string) bool {
		if bOpts.ObservedChanging {
			return true
		}
		if bOpts.IsObservedChanging == nil || colName == "" {
			return false
		}
		if v, ok := obsChangingCache[colName]; ok {
			return v
		}
		v := bOpts.IsObservedChanging(colName)
		if obsChangingCache == nil {
			obsChangingCache = make(map[string]bool, 4)
		}
		obsChangingCache[colName] = v
		return v
	}

	var seenPtr map[*models.Mock]struct{}
	var seenName map[string]struct{}
	var matched []mysqlOutsidePauseCand
	var nonFitCands []mysqlOutsidePauseCand
	plainIntNonFitCount := 0

	for i, m := range cands {
		if i&0xff == 0 && ctx != nil && ctx.Err() != nil {
			return nil, mysqlOutsidePauseNoMatch
		}
		if m == nil || len(m.Spec.MySQLRequests) == 0 || len(m.Spec.MySQLResponses) == 0 {
			continue
		}
		if slEval != nil && slEval.quickRejectPlainIntMismatch(m) {
			if !mysqlOutsideWriteBelongsToAnyTest(mockDb, m) && !mysqlOwnAuthRefusalKnown(mockDb, m, decodeCtx) {
				if seenPtr == nil {
					seenPtr = make(map[*models.Mock]struct{}, len(cands))
				}
				if _, dup := seenPtr[m]; !dup {
					seenPtr[m] = struct{}{}
					if m.Name != "" {
						if seenName == nil {
							seenName = make(map[string]struct{}, len(cands))
						}
						if _, dupName := seenName[m.Name]; dupName {
							continue
						}
						seenName[m.Name] = struct{}{}
					}
					plainIntNonFitCount++
					nonFitCands = append(nonFitCands, mysqlOutsidePauseCand{mock: m, fits: false})
				}
			}
			continue
		}
		// Cheap statement pre-check for prepared statements before dedup maps,
		// test-window lookups, and ClockZonePin cloning.
		var expExecPre *mysql.StmtExecutePacket
		var recSQLPre string
		if reqType == comStmtExecute {
			if gate != nil {
				recSQLPre = gate.queries[m]
			}
			for j := range m.Spec.MySQLRequests {
				if ep, ok := m.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); ok && ep != nil {
					expExecPre = ep
					if recSQLPre == "" {
						if stored := m.Spec.MySQLRequests[j].StoredQuery(); stored != "" {
							recSQLPre = fastSQLStatementIdentity(stored)
						}
					}
					break
				}
			}
			if expExecPre == nil {
				continue
			}
			if recordedAttributesFrom(expExecPre, actExec, true, len(liveParams)) != len(liveParams) {
				continue
			}
			if recSQLPre != "" && !strings.EqualFold(recSQLPre, liveNorm) && !sqlCouldDifferInDynamicTable(recSQLPre, liveNorm) {
				continue
			}
		}
		if seenPtr == nil {
			seenPtr = make(map[*models.Mock]struct{}, min(len(cands), 32))
		}
		if _, dup := seenPtr[m]; dup {
			continue
		}
		seenPtr[m] = struct{}{}
		if m.Name != "" {
			if seenName == nil {
				seenName = make(map[string]struct{}, min(len(cands), 32))
			}
			if _, dup := seenName[m.Name]; dup {
				continue
			}
			seenName[m.Name] = struct{}{}
		}
		if mysqlOutsideWriteBelongsToAnyTest(mockDb, m) {
			continue
		}
		if mysqlOwnAuthRefusalKnown(mockDb, m, decodeCtx) {
			continue
		}

		bOpts := getBaseOpts()
		cOpts := bOpts
		cOpts.RecordedAt = m.Spec.ReqTimestampMock
		cOpts.ClockZonePin = bOpts.ClockZonePin.Clone()

		var diffs []integrations.OutsideWriteDiff
		var fixedBuf strings.Builder
		candOK := false
		sameSQLShape := false
		failedPlainInt := false

		switch reqType {
		case comQuery:
			recSQL := queryMockSQL(m)
			if recSQL == "" {
				continue
			}
			if liveShape != nil && liveShape.ok {
				if recShape := extractQueryShape(recSQL); recShape != nil && recShape.ok &&
					recShape.comments == liveShape.comments &&
					len(recShape.literals) == len(liveShape.literals) {
					sameTpl := recShape.template == liveShape.template
					if !sameTpl {
						tDiffs, tOK := outsideDynamicTableDiffs(recShape.template, liveShape.template, cOpts)
						if tOK {
							diffs = append(diffs, tDiffs...)
							sameTpl = true
						}
					}
					if sameTpl {
						sameSQLShape = true
						if cOpts.ClockZonePin != nil && !cOpts.Now.IsZero() && !cOpts.RecordedAt.IsZero() && len(liveShape.literals) > 1 {
							if _, _, pinned := cOpts.ClockZonePin.Pair(); !pinned {
								for k := range liveShape.literals {
									if liveShape.literals[k] == recShape.literals[k] {
										continue
									}
									preOpts := cOpts
									if k < len(fnames.litCols) && fnames.litCols[k] != "" {
										preOpts.FieldName = fnames.litCols[k]
									}
									preOpts.ClockZonePinReadOnly = k >= len(fnames.litWriteCol) || !fnames.litWriteCol[k]
									if dynamicval.TryPreScanNaiveClockZonePin(unquoteSQLLiteral(recShape.literals[k]), cOpts.RecordedAt, unquoteSQLLiteral(liveShape.literals[k]), cOpts.Now, preOpts) {
										break
									}
								}
							}
						}
						equalCount := 0
						for j := range liveShape.literals {
							if liveShape.literals[j] == recShape.literals[j] {
								equalCount++
							}
						}
						okSlots := true
						for k := range liveShape.literals {
							lv := unquoteSQLLiteral(liveShape.literals[k])
							rv := unquoteSQLLiteral(recShape.literals[k])
							if liveShape.literals[k] == recShape.literals[k] {
								fixedBuf.WriteString(strconv.Itoa(k))
								fixedBuf.WriteByte('=')
								fixedBuf.WriteString(lv)
								fixedBuf.WriteByte('\x1f')
								continue
							}
							if liveKnownFromInbound(bOpts, lv) {
								okSlots = false
								break
							}
							colName := ""
							if k < len(fnames.litCols) {
								colName = fnames.litCols[k]
							}
							role := mysqlSlotRoleUnknown
							if rolesOK && k < len(roles) {
								role = roles[k]
							}
							allowSingle := !isWrite || !isMySQLPlainNumber(rv) || !isMySQLPlainNumber(lv) ||
								(atAppStart && equalCount > 0 && len(rv) >= 9 && len(lv) >= 9)
							d, ok := mysqlClassifyOutsideSlotDiff(ctx, mockDb, m, true, k, colName, role, hasRowKey, isWrite, atAppStart, colObservedChanging(bOpts, colName), rv, lv, cOpts, allowSingle, func() bool {
								return slEval.singleRecordedSlot(m, k)
							}, func() bool {
								return slotVariesFn(k)
							})
							if !ok {
								if isMySQLPlainNonDateInt(rv) && isMySQLPlainNonDateInt(lv) {
									failedPlainInt = true
								}
								okSlots = false
								break
							}
							diffs = append(diffs, d)
						}
						if okSlots && len(diffs) > 0 {
							candOK = true
						}
					}
				}
			}
			if !candOK {
				if lc, lcOK := getLiveCanon(); lcOK {
					if recCanon, ok := canonicalizeReorderedWriteSQL(recSQL); ok &&
						recCanon.canonTemplate == lc.canonTemplate &&
						recCanon.canonComments == lc.canonComments &&
						len(recCanon.literals) == len(lc.literals) {
						okSlots := true
						var cDiffs []integrations.OutsideWriteDiff
						fixedBuf.Reset()
						for k := range lc.literals {
							lv := unquoteSQLLiteral(lc.literals[k])
							rv := unquoteSQLLiteral(recCanon.literals[k])
							if lc.literals[k] == recCanon.literals[k] {
								fixedBuf.WriteString(strconv.Itoa(k))
								fixedBuf.WriteByte('=')
								fixedBuf.WriteString(lv)
								fixedBuf.WriteByte('\x1f')
								continue
							}
							if lv != "" && mysqlLiveValueKnownFromInbound(mockDb, cOpts, lv) {
								okSlots = false
								break
							}
							colName := ""
							if k < len(lc.litCols) {
								colName = lc.litCols[k]
							}
							d, ok := mysqlClassifyOutsideSlotDiff(ctx, mockDb, m, true, k, colName, mysqlSlotRolePayload, false, isWrite, atAppStart, colObservedChanging(bOpts, colName), rv, lv, cOpts, false, nil, nil)
							if !ok {
								if isMySQLPlainNonDateInt(rv) && isMySQLPlainNonDateInt(lv) {
									failedPlainInt = true
								}
								okSlots = false
								break
							}
							cDiffs = append(cDiffs, d)
						}
						if okSlots {
							if len(cDiffs) == 0 {
								cDiffs = append(cDiffs, integrations.OutsideWriteDiff{ListOrderOnly: true})
							}
							diffs = cDiffs
							candOK = true
						}
					}
				}
			}

		case comStmtExecute:
			expExec := expExecPre
			recSQL := recSQLPre
			if recSQL != "" && !strings.EqualFold(recSQL, liveNorm) {
				tDiffs, tOK := outsideDynamicTableDiffs(recSQL, liveNorm, cOpts)
				if !tOK {
					continue
				}
				diffs = append(diffs, tDiffs...)
			}
			recParams := expExec.Parameters[:recordedAttributesFrom(expExec, actExec, true, len(liveParams))]
			if len(recParams) != len(liveParams) {
				continue
			}
			sameSQLShape = true
			checkTypes := typesSentByBoth(expExec, actExec)
			if cOpts.ClockZonePin != nil && !cOpts.Now.IsZero() && !cOpts.RecordedAt.IsZero() && len(liveParams) > 1 {
				if _, _, pinned := cOpts.ClockZonePin.Pair(); !pinned {
					for k := range liveParams {
						if sameMySQLParamExact(recParams[k], liveParams[k], checkTypes) {
							continue
						}
						rs, rOK := rawMySQLParamScalarText(recParams[k].Value)
						ls, lOK := rawMySQLParamScalarText(liveParams[k].Value)
						if !rOK || !lOK {
							continue
						}
						preOpts := cOpts
						if k < len(fnames.paramCols) && fnames.paramCols[k] != "" {
							preOpts.FieldName = fnames.paramCols[k]
						}
						preOpts.ClockZonePinReadOnly = k >= len(fnames.paramWriteCol) || !fnames.paramWriteCol[k]
						if dynamicval.TryPreScanNaiveClockZonePin(rs, cOpts.RecordedAt, ls, cOpts.Now, preOpts) {
							break
						}
					}
				}
			}
			equalCount := 0
			for j := range liveParams {
				if sameMySQLParamExact(recParams[j], liveParams[j], checkTypes) {
					equalCount++
				}
			}
			okSlots := true
			for k := range liveParams {
				rp, lp := recParams[k], liveParams[k]
				if sameMySQLParamExact(rp, lp, checkTypes) {
					if ls, lOK := rawMySQLParamScalarText(lp.Value); lOK {
						fixedBuf.WriteString(strconv.Itoa(k))
						fixedBuf.WriteByte('=')
						fixedBuf.WriteString(ls)
						fixedBuf.WriteByte('\x1f')
					}
					continue
				}
				rs, rOK := rawMySQLParamScalarText(rp.Value)
				ls, lOK := rawMySQLParamScalarText(lp.Value)
				if !rOK || !lOK {
					okSlots = false
					break
				}
				if liveKnownFromInbound(bOpts, ls) {
					okSlots = false
					break
				}
				colName := ""
				if k < len(fnames.paramCols) {
					colName = fnames.paramCols[k]
				}
				role := mysqlSlotRoleUnknown
				if rolesOK && k < len(roles) {
					role = roles[k]
				}
				allowSingle := !isWrite || !isMySQLPlainNumber(rs) || !isMySQLPlainNumber(ls) ||
					(atAppStart && equalCount > 0 && len(rs) >= 9 && len(ls) >= 9)
				d, ok := mysqlClassifyOutsideSlotDiff(ctx, mockDb, m, false, k, colName, role, hasRowKey, isWrite, atAppStart, colObservedChanging(bOpts, colName), rs, ls, cOpts, allowSingle, func() bool {
					return slEval.singleRecordedSlot(m, k)
				}, func() bool {
					return slotVariesFn(k)
				})
				if !ok {
					if isMySQLPlainNonDateInt(rs) && isMySQLPlainNonDateInt(ls) {
						failedPlainInt = true
					}
					okSlots = false
					break
				}
				diffs = append(diffs, d)
			}
			if okSlots && len(diffs) > 0 {
				candOK = true
			}
		}

		if !candOK {
			if sameSQLShape {
				if failedPlainInt {
					plainIntNonFitCount++
				}
				nonFitCands = append(nonFitCands, mysqlOutsidePauseCand{mock: m, fits: false})
			}
			continue
		}
		if gate != nil && gate.engine != nil && gate.engine.StrictEnabled() {
			if !gate.allows(m) && !gate.allowsOutsideIdentityJSONAppMinted(ctx, mockDb, m) {
				onlyExempt := true
				for _, d := range diffs {
					if !d.MarkedOrMasked && !d.ListOrderOnly {
						onlyExempt = false
						break
					}
				}
				if !onlyExempt {
					if sameSQLShape {
						nonFitCands = append(nonFitCands, mysqlOutsidePauseCand{mock: m, fits: false})
					}
					continue
				}
			}
		}
		matched = append(matched, mysqlOutsidePauseCand{
			mock:     m,
			pin:      cOpts.ClockZonePin,
			authRank: mysqlOwnAuthRankWithMulti(mockDb, m, decodeCtx, true, true),
			diffs:    diffs,
			fixedSig: fixedBuf.String(),
			fits:     true,
		})
	}

	if len(matched) == 0 {
		if inOpenTest && len(nonFitCands) > 0 {
			shapeKey := mysqlOutsidePauseShapeKey(reqType, liveDB, liveNorm, "")
			pauseReq := integrations.OutsideChangedCallRequest[mysqlOutsidePauseCand]{
				ShapeKey: shapeKey,
				Diffs:    []integrations.OutsideWriteDiff{{MarkedOrMasked: true}},
				MockOf:   func(c mysqlOutsidePauseCand) *models.Mock { return c.mock },
				IsUsed: func(c mysqlOutsidePauseCand) bool {
					return c.mock == nil || isMySQLOutsideUsedByEitherLedger(mockDb, c.mock.Name)
				},
				Fits: func(c mysqlOutsidePauseCand) bool { return c.fits },
				AnswerBytes: func(c mysqlOutsidePauseCand) []byte {
					return mysqlCanonicalAnswerBytes(c.mock)
				},
			}
			dec := integrations.DecideInOpenTestOutsideChangedCall(mockDb, pauseReq, nonFitCands)
			if dec.Action == integrations.OutsidePauseRefuse {
				return nil, mysqlOutsidePauseRefused
			}
		}
		if !inOpenTest && plainIntNonFitCount >= 2 && isWrite {
			return nil, mysqlOutsidePauseRefused
		}
		return nil, mysqlOutsidePauseNoMatch
	}

	// Select the best matching authRank + most-specific fixedSig cohort so
	// per-pause workers (such as worker="api" vs "billing") stay isolated in
	// their own shape classification and pause accounting regardless of
	// candidate order.
	bestAuth := matched[0].authRank
	for i := 1; i < len(matched); i++ {
		if matched[i].authRank < bestAuth {
			bestAuth = matched[i].authRank
		}
	}
	bestFixed := ""
	haveBestFixed := false
	for i := range matched {
		if matched[i].authRank != bestAuth {
			continue
		}
		if !haveBestFixed || len(matched[i].fixedSig) > len(bestFixed) {
			bestFixed = matched[i].fixedSig
			haveBestFixed = true
		}
	}
	group := make([]mysqlOutsidePauseCand, 0, len(matched)+len(nonFitCands))
	for i := range matched {
		if matched[i].authRank == bestAuth && matched[i].fixedSig == bestFixed {
			group = append(group, matched[i])
		} else {
			nonFitCands = append(nonFitCands, mysqlOutsidePauseCand{mock: matched[i].mock, fits: false})
		}
	}
	if len(group) == 0 {
		return nil, mysqlOutsidePauseNoMatch
	}

	// Merge observed diffs across the fitting group (preferring the strictest
	// diff set so any non-exempt diff keeps non-exempt semantics).
	repDiffs := group[0].diffs
	for i := 1; i < len(group); i++ {
		if len(group[i].diffs) > len(repDiffs) {
			repDiffs = group[i].diffs
		}
	}

	// Pass the full SQL shape (fitting recordings with fits=true plus
	// non-fitting siblings with fits=false) to the shared pause guard under
	// the whole-shape key (without splitting per worker) both between tests
	// and inside open tests, with the real observed diffs.
	fittingGroup := group
	if len(nonFitCands) > 0 {
		group = append(append([]mysqlOutsidePauseCand(nil), group...), nonFitCands...)
	}

	shapeKey := mysqlOutsidePauseShapeKey(reqType, liveDB, liveNorm, "")
	pauseReq := integrations.OutsideChangedCallRequest[mysqlOutsidePauseCand]{
		ShapeKey: shapeKey,
		Diffs:    repDiffs,
		MockOf:   func(c mysqlOutsidePauseCand) *models.Mock { return c.mock },
		IsUsed: func(c mysqlOutsidePauseCand) bool {
			return c.mock == nil || isMySQLOutsideUsedByEitherLedger(mockDb, c.mock.Name)
		},
		Fits: func(c mysqlOutsidePauseCand) bool { return c.fits },
		AnswerBytes: func(c mysqlOutsidePauseCand) []byte {
			return mysqlCanonicalAnswerBytes(c.mock)
		},
	}

	// Bounded atomic claim-and-retry loop: if a concurrent goroutine claims
	// dec.Mock.Name first, re-run the shared pause guard so two equal-shaped
	// calls at the exact same moment never receive the same recording.
	for attempt := 0; attempt < len(group); attempt++ {
		var dec integrations.OutsidePauseDecision[mysqlOutsidePauseCand]
		if inOpenTest {
			dec = integrations.DecideInOpenTestOutsideChangedCall(mockDb, pauseReq, group)
		} else {
			dec = integrations.DecideOutsideChangedCall(mockDb, pauseReq, group)
		}
		switch dec.Action {
		case integrations.OutsidePauseAsToday:
			// No-data shape (such as heartbeats and status-only plain-OK
			// writes whose answers are identical apart from timestamps and
			// wire receipts): between tests (and in open tests for allowed
			// time-only/marked/list-order diffs), serve unused fitting
			// recordings first in recorded order, then repeat the latest
			// fitting recording so N+1 calls keep answering with the worker's
			// own OK without ever stealing another worker's recording.
			if !dec.AnswersHasData && (!inOpenTest || mysqlAllOpenTestOutsideDiffsAllowed(repDiffs)) && mysqlAllSameCanonicalNoDataAnswer(group) {
				if picked := pickMySQLNoDataOutsideRepeatMock(mockDb, fittingGroup, getBaseOpts().ClockZonePin); picked != nil {
					return picked, mysqlOutsidePauseServed
				}
			}
			if !inOpenTest && isWrite && len(fittingGroup) > 0 {
				fittingOnly := make([]*models.Mock, 0, len(fittingGroup))
				for i := range fittingGroup {
					if fittingGroup[i].mock != nil {
						fittingOnly = append(fittingOnly, fittingGroup[i].mock)
					}
				}
				if pm := pickMySQLOutsideChangedWriteMockWithEval(ctx, mockDb, gate, fittingOnly, liveSQL, req, liveStatementParams, decodeCtx, sharedEval); pm != nil {
					return pm, mysqlOutsidePauseServed
				}
				if len(nonFitCands) > 0 {
					return nil, mysqlOutsidePauseRefused
				}
			}
			return nil, mysqlOutsidePauseAsToday
		case integrations.OutsidePauseFallbackReleased:
			// Single-recording plain-OK write (LastInsertID==0, no rows/Info)
			// whose only diff is time-only, marked, or list-order (e.g. oneok
			// per-pause worker): repeat OK within its own pause so N+1 calls
			// answer ok without stealing another pause.
			if len(fittingGroup) == 1 && len(group) == 1 && isWrite && mysqlMockIsPlainOKNoData(fittingGroup[0].mock) && mysqlAllOpenTestOutsideDiffsAllowed(repDiffs) {
				allowSingleOK := true
				if curPause, sched, hasSched := integrations.CurrentPauseIndex(mockDb); hasSched {
					recPause, okPause := integrations.RecordingPauseIndex(sched, fittingGroup[0].mock)
					allowSingleOK = okPause && recPause == curPause
				}
				if allowSingleOK {
					if picked := pickMySQLNoDataOutsideRepeatMock(mockDb, fittingGroup, getBaseOpts().ClockZonePin); picked != nil {
						return picked, mysqlOutsidePauseServed
					}
				}
			}
			// FallbackReleased with fitting recordings present: released choice
			// looks ONLY at fitting recordings eligible in the current pause
			// (never offering, claiming, or ticking off another worker's
			// non-fitting recording and never stealing another pause's
			// recording in a multi-recording shape). When non-fitting sibling
			// recordings exist in the shape and none of the eligible fitting
			// recordings can answer, refuse rather than falling through to
			// Pass 2 over the whole pool.
			if !inOpenTest && isWrite && len(fittingGroup) > 0 {
				curPause, sched, hasSched := integrations.CurrentPauseIndex(mockDb)
				enforcePause := hasSched && len(group) >= 2
				fittingOnly := make([]*models.Mock, 0, len(fittingGroup))
				for i := range fittingGroup {
					fm := fittingGroup[i].mock
					if fm == nil {
						continue
					}
					if enforcePause {
						recPause, okPause := integrations.RecordingPauseIndex(sched, fm)
						if !okPause || recPause != curPause {
							continue
						}
					}
					fittingOnly = append(fittingOnly, fm)
				}
				if pm := pickMySQLOutsideChangedWriteMockWithEval(ctx, mockDb, gate, fittingOnly, liveSQL, req, liveStatementParams, decodeCtx, sharedEval); pm != nil {
					return pm, mysqlOutsidePauseServed
				}
				if len(nonFitCands) > 0 {
					return nil, mysqlOutsidePauseRefused
				}
			}
			return nil, mysqlOutsidePauseFallbackReleased
		case integrations.OutsidePauseRefuse:
			return nil, mysqlOutsidePauseRefused
		case integrations.OutsidePauseServe:
			if dec.Mock == nil || !dec.Candidate.fits {
				return nil, mysqlOutsidePauseFallbackReleased
			}
			if claimMySQLOutsideChangedMock(mockDb, dec.Mock.Name) {
				if !isProbeMockDb(mockDb) {
					getBaseOpts().ClockZonePin.CommitFrom(dec.Candidate.pin)
				}
				return dec.Mock, mysqlOutsidePauseServed
			}
		}
	}
	return nil, mysqlOutsidePauseRefused
}

// mysqlAllSameCanonicalNoDataAnswer reports whether every candidate in group
// has a readable canonical answer (non-nil) and all answers are identical
// (carrying no per-call data). This guards the no-data repeat path even when
// the shared pause guard was bypassed (e.g. strictMockWindow opt-out).
func mysqlAllSameCanonicalNoDataAnswer(group []mysqlOutsidePauseCand) bool {
	if len(group) == 0 {
		return false
	}
	first := mysqlCanonicalAnswerBytes(group[0].mock)
	if first == nil {
		return false
	}
	for i := 1; i < len(group); i++ {
		cur := mysqlCanonicalAnswerBytes(group[i].mock)
		if cur == nil || !bytes.Equal(first, cur) {
			return false
		}
	}
	return true
}

// isMySQLScopedMockReplayWithoutExactView reports whether mockDb is running
// SDK-scoped mock replay (SetScopedSuite / SetScopeMocks without an exact
// sequence view or advancing RunPlace). Such sessions have no live pause
// schedule and must fall through to released v3.13.23 behavior rather than
// refusing on a stale pause index.
func isMySQLScopedMockReplayWithoutExactView(mockDb integrations.MockMemDb) bool {
	if mockDb == nil {
		return false
	}
	if _, hasExactView := integrations.SequenceViewOf(mockDb); hasExactView {
		return false
	}
	return integrations.IsOutsideTest(mockDb)
}

// pickMySQLNoDataOutsideRepeatMock serves the earliest unused recording of a
// no-data shape first (claiming it atomically), and once every recording of
// that shape has been used repeats the latest recording in recorded order
// ("1 2 3 3 3") so N+1 heartbeats keep answering.
func pickMySQLNoDataOutsideRepeatMock(
	mockDb integrations.MockMemDb,
	group []mysqlOutsidePauseCand,
	dstPin *dynamicval.ClockZonePin,
) *models.Mock {
	if len(group) == 0 {
		return nil
	}
	for attempt := 0; attempt < len(group); attempt++ {
		bestIdx := -1
		for i := range group {
			m := group[i].mock
			if m == nil || isMySQLOutsideUsedByEitherLedger(mockDb, m.Name) {
				continue
			}
			if bestIdx < 0 || m.Spec.ReqTimestampMock.Before(group[bestIdx].mock.Spec.ReqTimestampMock) ||
				(m.Spec.ReqTimestampMock.Equal(group[bestIdx].mock.Spec.ReqTimestampMock) && m.Name < group[bestIdx].mock.Name) {
				bestIdx = i
			}
		}
		if bestIdx < 0 {
			break
		}
		if claimMySQLOutsideChangedMock(mockDb, group[bestIdx].mock.Name) {
			if !isProbeMockDb(mockDb) {
				dstPin.CommitFrom(group[bestIdx].pin)
			}
			return group[bestIdx].mock
		}
	}
	// All recordings of this no-data shape are used: repeat the newest one.
	lastIdx := 0
	for i := 1; i < len(group); i++ {
		if group[i].mock == nil {
			continue
		}
		if group[lastIdx].mock == nil || !group[i].mock.Spec.ReqTimestampMock.Before(group[lastIdx].mock.Spec.ReqTimestampMock) {
			lastIdx = i
		}
	}
	if group[lastIdx].mock != nil && !isProbeMockDb(mockDb) {
		dstPin.CommitFrom(group[lastIdx].pin)
	}
	return group[lastIdx].mock
}

// mysqlOutsideNonTimeReadHasMultipleDistinctRecordedValues reports whether
// cands contains at least two outside-of-test recordings of the same SQL shape
// matching every fixed (equal-to-live) slot while differing in the remaining
// slot values (e.g. a multi-row lookup table keyed by UUID at app start).
// Single-recording startup lookups (1 recorded value for that shape) return
// false so they remain served before the first test.
func mysqlOutsideNonTimeReadHasMultipleDistinctRecordedValues(cands []*models.Mock, req mysql.Request, sqlText string) bool {
	if len(cands) < 2 || req.Header == nil || sqlText == "" {
		return false
	}
	switch req.Header.Type {
	case comQuery:
		ls := extractQueryShape(sqlText)
		if ls == nil || !ls.ok || len(ls.literals) == 0 {
			return false
		}
		firstSig := ""
		haveFirst := false
		for _, m := range cands {
			if m == nil || len(m.Spec.MySQLRequests) == 0 {
				continue
			}
			rs := extractQueryShape(queryMockSQL(m))
			if rs == nil || !rs.ok || rs.template != ls.template || len(rs.literals) != len(ls.literals) {
				continue
			}
			// Require every non-UUID literal that matches live to agree, so
			// distinct fixed filters (e.g. kind='click-0' vs 'click-1') stay
			// isolated in their own cohort.
			sameFixed := true
			var sb strings.Builder
			for k := range ls.literals {
				lv := unquoteSQLLiteral(ls.literals[k])
				rv := unquoteSQLLiteral(rs.literals[k])
				if !looksLikeMySQLUUID36(lv) && !looksLikeMySQLUUID36(rv) && lv != rv {
					sameFixed = false
					break
				}
				sb.WriteString(rv)
				sb.WriteByte('\x1f')
			}
			if !sameFixed {
				continue
			}
			sig := sb.String()
			if !haveFirst {
				firstSig = sig
				haveFirst = true
			} else if sig != firstSig {
				return true
			}
		}
	case comStmtExecute:
		ae, ok := req.Message.(*mysql.StmtExecutePacket)
		if !ok || ae == nil {
			return false
		}
		lps := executeOwnParameters(ae, -1)
		liveNorm := fastSQLStatementIdentity(sqlText)
		if len(lps) == 0 || liveNorm == "" {
			return false
		}
		firstSig := ""
		haveFirst := false
		for _, m := range cands {
			if m == nil || len(m.Spec.MySQLRequests) == 0 {
				continue
			}
			var expExec *mysql.StmtExecutePacket
			recSQL := ""
			for j := range m.Spec.MySQLRequests {
				if ep, ok2 := m.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); ok2 && ep != nil {
					expExec = ep
					recSQL = m.Spec.MySQLRequests[j].StoredQuery()
					break
				}
			}
			if expExec == nil || len(expExec.Parameters) != len(lps) {
				continue
			}
			if recSQL != "" && !strings.EqualFold(fastSQLStatementIdentity(recSQL), liveNorm) {
				continue
			}
			sameFixed := true
			var sb strings.Builder
			for k := range lps {
				lv, lOK := rawMySQLParamScalarText(lps[k].Value)
				rv, rOK := rawMySQLParamScalarText(expExec.Parameters[k].Value)
				if !lOK || !rOK {
					sameFixed = false
					break
				}
				if !looksLikeMySQLUUID36(lv) && !looksLikeMySQLUUID36(rv) && lv != rv {
					sameFixed = false
					break
				}
				sb.WriteString(rv)
				sb.WriteByte('\x1f')
			}
			if !sameFixed {
				continue
			}
			sig := sb.String()
			if !haveFirst {
				firstSig = sig
				haveFirst = true
			} else if sig != firstSig {
				return true
			}
		}
	}
	return false
}

// mysqlReadOnlyDiffersInFilterWithRowKey reports whether live READ req and
// recorded mock m match on SQL shape and differ solely in inequality filter
// slots (mysqlSlotRoleFilter, e.g. <>, !=, <, <=, >, >=) alongside at least
// one equality row-key predicate (hasRowKey, e.g. WHERE n=1 AND cnt<>?).
func mysqlReadOnlyDiffersInFilterWithRowKey(req mysql.Request, m *models.Mock, liveSQL string) bool {
	if m == nil || req.Header == nil || liveSQL == "" || len(m.Spec.MySQLRequests) == 0 {
		return false
	}
	reqType := req.Header.Type
	if reqType != comQuery && reqType != comStmtExecute {
		return false
	}
	roles, hasRowKey, rolesOK := classifyMySQLOutsideSlotRoles(liveSQL, reqType == comStmtExecute)
	if !rolesOK || !hasRowKey {
		return false
	}
	switch reqType {
	case comQuery:
		liveShape := extractQueryShape(liveSQL)
		if liveShape == nil || !liveShape.ok {
			return false
		}
		recSQL := queryMockSQL(m)
		if recSQL == "" {
			return false
		}
		recShape := extractQueryShape(recSQL)
		if recShape == nil || !recShape.ok || recShape.template != liveShape.template ||
			recShape.comments != liveShape.comments || len(recShape.literals) != len(liveShape.literals) {
			return false
		}
		sawDiff := false
		for k := range liveShape.literals {
			if liveShape.literals[k] == recShape.literals[k] {
				continue
			}
			if k >= len(roles) || roles[k] != mysqlSlotRoleFilter {
				return false
			}
			sawDiff = true
		}
		return sawDiff
	case comStmtExecute:
		actExec, _ := req.Message.(*mysql.StmtExecutePacket)
		if actExec == nil || len(actExec.Parameters) == 0 {
			return false
		}
		liveNorm := fastSQLStatementIdentity(liveSQL)
		var expExec *mysql.StmtExecutePacket
		recSQL := ""
		for j := range m.Spec.MySQLRequests {
			if ep, ok := m.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); ok && ep != nil {
				expExec = ep
				recSQL = m.Spec.MySQLRequests[j].StoredQuery()
				break
			}
		}
		if expExec == nil {
			return false
		}
		if recSQL != "" && !strings.EqualFold(fastSQLStatementIdentity(recSQL), liveNorm) {
			return false
		}
		nParams := len(actExec.Parameters)
		if recordedAttributesFrom(expExec, actExec, true, nParams) != nParams {
			return false
		}
		recParams := expExec.Parameters[:nParams]
		checkTypes := typesSentByBoth(expExec, actExec)
		sawDiff := false
		for k := 0; k < nParams; k++ {
			if sameMySQLParamExact(recParams[k], actExec.Parameters[k], checkTypes) {
				continue
			}
			if k >= len(roles) || roles[k] != mysqlSlotRoleFilter {
				return false
			}
			sawDiff = true
		}
		return sawDiff
	}
	return false
}

// mysqlFilterReadHasInboundKnownLiveVal reports whether any differing
// inequality-filter slot in live req carries a value already known from an
// inbound request (which must never be silently matched to an outside
// recording inside an open test).
func mysqlFilterReadHasInboundKnownLiveVal(
	mockDb integrations.MockMemDb,
	req mysql.Request,
	m *models.Mock,
	liveSQL string,
	baseOpts dynamicval.Options,
) bool {
	if mockDb == nil || m == nil || req.Header == nil || liveSQL == "" || len(m.Spec.MySQLRequests) == 0 {
		return false
	}
	inbound, unread := integrations.InboundOriginOf(mockDb)
	knownLive := func(lv string) bool {
		if lv == "" {
			return false
		}
		if !unread && inbound != nil && (inbound.Contains(lv) || inbound.FromOutside(lv)) {
			return true
		}
		return mysqlLiveValueKnownFromInbound(mockDb, baseOpts, lv)
	}
	switch req.Header.Type {
	case comQuery:
		liveShape := extractQueryShape(liveSQL)
		if liveShape == nil || !liveShape.ok {
			return false
		}
		recSQL := queryMockSQL(m)
		recShape := extractQueryShape(recSQL)
		if recShape == nil || !recShape.ok || len(recShape.literals) != len(liveShape.literals) {
			return false
		}
		for k := range liveShape.literals {
			if liveShape.literals[k] == recShape.literals[k] {
				continue
			}
			if knownLive(unquoteSQLLiteral(liveShape.literals[k])) {
				return true
			}
		}
	case comStmtExecute:
		actExec, _ := req.Message.(*mysql.StmtExecutePacket)
		if actExec == nil || len(actExec.Parameters) == 0 {
			return false
		}
		var expExec *mysql.StmtExecutePacket
		for j := range m.Spec.MySQLRequests {
			if ep, ok := m.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); ok && ep != nil {
				expExec = ep
				break
			}
		}
		if expExec == nil {
			return false
		}
		nParams := len(actExec.Parameters)
		if recordedAttributesFrom(expExec, actExec, true, nParams) != nParams {
			return false
		}
		recParams := expExec.Parameters[:nParams]
		checkTypes := typesSentByBoth(expExec, actExec)
		for k := 0; k < nParams; k++ {
			if sameMySQLParamExact(recParams[k], actExec.Parameters[k], checkTypes) {
				continue
			}
			if ls, ok := rawMySQLParamScalarText(actExec.Parameters[k].Value); ok && knownLive(ls) {
				return true
			}
		}
	}
	return false
}

// pickMySQLOutsideFilterRead selects an outside-every-test recorded READ whose
// SQL shape matches liveSQL and whose only differing slots are inequality
// filters alongside an equality row-key (WHERE n=1 AND uid<>? / cnt<>?).
// Equality-key reads (WHERE id=? or WHERE uid=?), changed row-key predicates,
// and filter values known from inbound requests always return nil so they stay
// strictly refused.
func pickMySQLOutsideFilterRead(
	mockDb integrations.MockMemDb,
	cands []*models.Mock,
	liveSQL string,
	req mysql.Request,
	decodeCtx *wire.DecodeContext,
) *models.Mock {
	if len(cands) == 0 || liveSQL == "" || req.Header == nil || mysqlCommandIsWrite(req, decodeCtx) {
		return nil
	}
	reqType := req.Header.Type
	if reqType != comQuery && reqType != comStmtExecute {
		return nil
	}
	roles, hasRowKey, rolesOK := classifyMySQLOutsideSlotRoles(liveSQL, reqType == comStmtExecute)
	if !rolesOK || !hasRowKey || len(roles) == 0 {
		return nil
	}
	baseOpts := newMySQLDynamicValBaseOpts(nil, mockDb)
	var best *models.Mock
	bestRank := 1 << 30
	for _, m := range cands {
		if m == nil || len(m.Spec.MySQLRequests) == 0 || len(m.Spec.MySQLResponses) == 0 {
			continue
		}
		if mysqlOutsideWriteBelongsToAnyTest(mockDb, m) || mysqlOwnAuthRefusalKnown(mockDb, m, decodeCtx) {
			continue
		}
		if !mysqlReadOnlyDiffersInFilterWithRowKey(req, m, liveSQL) {
			continue
		}
		if mysqlFilterReadHasInboundKnownLiveVal(mockDb, req, m, liveSQL, baseOpts) {
			continue
		}
		rank := mysqlOwnAuthRankWithMulti(mockDb, m, decodeCtx, true, true)
		if best == nil || rank < bestRank {
			best = m
			bestRank = rank
			if bestRank == 0 {
				break
			}
		}
	}
	return best
}
