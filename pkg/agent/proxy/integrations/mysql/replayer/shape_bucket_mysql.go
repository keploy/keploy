package replayer

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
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

var mysqlShapeBucketQueryCalls atomic.Int64

// MySQLShapeBucketQueryCallsForTest returns the total number of
// ShapeBucketIndex.Query calls executed by the MySQL adapter.
func MySQLShapeBucketQueryCallsForTest() int64 {
	return mysqlShapeBucketQueryCalls.Load()
}

// mysqlShapeBucketScope carries the pure view flags that influence whether a
// slot is safe to index for refusal (never any live value or pointer).
type mysqlShapeBucketScope struct {
	inOpenTest bool
	atAppStart bool
}

// mysqlShapeBucketKeyForLive builds the canonical, value-free, pointer-free
// shape key for a live MySQL COM_QUERY or COM_STMT_EXECUTE request.
func mysqlShapeBucketKeyForLive(
	req mysql.Request,
	liveSQL string,
	liveParams int,
	hasUserNoise bool,
	hasRedaction bool,
) (string, bool) {
	if req.Header == nil || hasUserNoise {
		return "", false
	}
	suffix := ""
	if hasRedaction {
		suffix = "|r1"
	}
	switch req.Header.Type {
	case comQuery:
		qp, _ := req.Message.(*mysql.QueryPacket)
		if qp == nil || len(qp.Parameters) > 0 {
			return "", false
		}
		sqlText := liveSQL
		if sqlText == "" {
			sqlText = qp.Query
		}
		if id := sqlStatementIdentity(sqlText); id != "" {
			sqlText = id
		}
		shape := extractQueryShape(sqlText)
		if shape == nil || !shape.ok {
			return "", false
		}
		return "q:" + foldKey(shape.template) + "#" + strconv.Itoa(len(shape.literals)) + suffix, true
	case comStmtExecute:
		ep, _ := req.Message.(*mysql.StmtExecutePacket)
		if ep == nil || liveSQL == "" {
			return "", false
		}
		paramCount := liveParams
		if paramCount < 0 {
			paramCount = len(ep.Parameters)
		}
		if paramCount > len(ep.Parameters) {
			return "", false
		}
		return "e:" + foldKey(fastSQLStatementIdentity(liveSQL)) + "#" + strconv.Itoa(paramCount) + suffix, true
	default:
		return "", false
	}
}

func mysqlShapeBucketLoginHash(dbName, userName string) uint64 {
	db := strings.ToLower(strings.TrimSpace(dbName))
	user := strings.TrimSpace(userName)
	if db == "" && user == "" {
		return 0
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(db))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(user))
	return h.Sum64()
}

func mysqlFormatRawBinary16UUID(b []byte) string {
	var buf [36]byte
	hex.Encode(buf[0:8], b[0:4])
	buf[8] = '-'
	hex.Encode(buf[9:13], b[4:6])
	buf[13] = '-'
	hex.Encode(buf[14:18], b[6:8])
	buf[18] = '-'
	hex.Encode(buf[19:23], b[8:10])
	buf[23] = '-'
	hex.Encode(buf[24:36], b[10:16])
	return string(buf[:])
}

func mysqlResponseEchoesValue(m *models.Mock, needle string) bool {
	if m == nil || needle == "" || len(needle) < 8 || m.HasSpilledResponse() {
		return false
	}
	needleFold := strings.ToLower(strings.TrimSpace(needle))
	if needleFold == "" {
		return false
	}
	containsFold := func(haystack string) bool {
		if len(haystack) < len(needleFold) {
			return false
		}
		return strings.Contains(strings.ToLower(haystack), needleFold)
	}
	for i := range m.Spec.MySQLResponses {
		resp := &m.Spec.MySQLResponses[i]
		if resp.Payload != "" && containsFold(resp.Payload) {
			return true
		}
		switch msg := resp.Message.(type) {
		case *mysql.OKPacket:
			if msg != nil && msg.Info != "" && containsFold(msg.Info) {
				return true
			}
		case mysql.OKPacket:
			if msg.Info != "" && containsFold(msg.Info) {
				return true
			}
		case *mysql.TextResultSet:
			if msg == nil {
				continue
			}
			for _, row := range msg.Rows {
				if row == nil {
					continue
				}
				for _, ce := range row.Values {
					if s, ok := ce.Value.(string); ok && containsFold(s) {
						return true
					}
					if b, ok := ce.Value.([]byte); ok && containsFold(string(b)) {
						return true
					}
				}
			}
		case *mysql.BinaryProtocolResultSet:
			if msg == nil {
				continue
			}
			for _, row := range msg.Rows {
				if row == nil {
					continue
				}
				for _, ce := range row.Values {
					if s, ok := ce.Value.(string); ok && containsFold(s) {
						return true
					}
					if b, ok := ce.Value.([]byte); ok && containsFold(string(b)) {
						return true
					}
				}
			}
		}
	}
	return false
}

func mysqlSlotValueIsListOrCompound(v string) bool {
	t := strings.TrimSpace(v)
	if len(t) < 2 {
		return false
	}
	if (t[0] == '{' && t[len(t)-1] == '}') || (t[0] == '[' && t[len(t)-1] == ']') {
		return true
	}
	return false
}

func mysqlLooksLikePrefixedSessionToken(v string) bool {
	t := strings.TrimSpace(v)
	if len(t) < 12 {
		return false
	}
	sep := strings.IndexAny(t, "_-:")
	if sep < 2 || sep > 12 || sep >= len(t)-8 {
		return false
	}
	prefix := strings.ToLower(t[:sep])
	switch prefix {
	case "sess", "session", "tok", "token", "req", "trace", "corr", "nonce", "csrf", "run", "job":
	default:
		return false
	}
	rest := t[sep+1:]
	if looksLikeMySQLUUID36(rest) || dynamicval.IsUUID(rest) || dynamicval.IsUUIDNoDash(rest) {
		return true
	}
	hasDigit := false
	hasAlpha := false
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if c >= '0' && c <= '9' {
			hasDigit = true
		} else if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			hasAlpha = true
		} else if c != '-' && c != '_' && c != ':' {
			return false
		}
	}
	return hasDigit && hasAlpha
}

func mysqlIsLikelyEpochDigits(s string) bool {
	t := strings.TrimSpace(s)
	n := len(t)
	if n != 10 && n != 13 && n != 16 && n != 19 {
		return false
	}
	for i := 0; i < n; i++ {
		if t[i] < '0' || t[i] > '9' {
			return false
		}
	}
	return (t[0] == '1' && t[1] >= '5') || (t[0] == '2' && t[1] == '0')
}

// classifyMySQLShapeBucketSlot classifies one MySQL SQL literal or prepared
// parameter into integrations.ShapeBucketSlot, matching MySQL outside-matching
// rules across reads, writes, dates, UUIDs, and data-carrying answers.
//
// In doubt, a slot is marked ShapeBucketSlotUnsafe so the index is never
// stricter than the real MySQL matcher.
func classifyMySQLShapeBucketSlot(
	sqlText string,
	isExec bool,
	slotIdx int,
	colName string,
	role mysqlOutsideSlotRole,
	hasRowKey bool,
	isWrite bool,
	isInsert bool,
	hasClockSlot bool,
	hasClockAnchor bool,
	hasUUIDSlot bool,
	isLive bool,
	answerHasData bool,
	answerEchoesSlot bool,
	markedNoise bool,
	isNull bool,
	isTimeType bool,
	rawVal string,
	scope mysqlShapeBucketScope,
) integrations.ShapeBucketSlot {
	slot := integrations.ShapeBucketSlot{
		FieldName:       colName,
		Value:           rawVal,
		Class:           integrations.ShapeBucketSlotPlain,
		IsNullOrAbsent:  isNull,
		CaseInsensitive: true,
		TrimBlank:       true,
	}
	if markedNoise {
		slot.Class = integrations.ShapeBucketSlotUnsafe
		return slot
	}
	if isNull {
		slot.Value = ""
		slot.Class = integrations.ShapeBucketSlotPlain
		return slot
	}
	trimmed := strings.TrimSpace(rawVal)
	if isAutoLearnRedactedPlaceholder(trimmed) {
		slot.Class = integrations.ShapeBucketSlotUnsafe
		return slot
	}
	if isTimeType || mysqlValueLooksLikeClockDateOrTime(trimmed) || mysqlIsLikelyEpochDigits(trimmed) {
		slot.Class = integrations.ShapeBucketSlotDate
		return slot
	}
	// JSON objects/arrays may match under list-order equivalence.
	if mysqlSlotValueIsListOrCompound(trimmed) {
		slot.Class = integrations.ShapeBucketSlotUnsafe
		return slot
	}
	// Non-equality WHERE filters (e.g. qty >= 5 beside WHERE id = 301) are
	// allowed to drift in MySQL's outside matcher when the row key fits.
	if role == mysqlSlotRoleFilter && hasRowKey {
		slot.Class = integrations.ShapeBucketSlotUnsafe
		return slot
	}
	// UUIDs (36-char string or 16-byte binary): always report
	// ShapeBucketSlotUUID so integrations.ShapeBucketIndex enforces view-level
	// UUID safety (reads/echoing/open-data safe; bare-OK/gap-data cursor) AND
	// hashes recorded UUIDs so a recorded UUID narrows to its own row first.
	if looksLikeMySQLUUID36(trimmed) || looksLikeMySQLRawBinary16(rawVal) {
		if scope.atAppStart && !isWrite {
			// App-start reads carrying a boot-generated UUID must never be
			// refused by ShapeBucketIndex (matches unindexed / 3.13.23).
			slot.Class = integrations.ShapeBucketSlotUnsafe
			return slot
		}
		if looksLikeMySQLRawBinary16(rawVal) {
			slot.Value = mysqlFormatRawBinary16UUID([]byte(rawVal))
		}
		slot.Class = integrations.ShapeBucketSlotUUID
		return slot
	}
	// Calendar-unit integers (YEAR/MONTH/DAY/QUARTER/WEEK predicates) may move
	// across days and must never refuse.
	if isMySQLPlainNonDateInt(trimmed) && mysqlPlainIntSlotMayBeCalendarUnit(sqlText, isExec, slotIdx, trimmed, trimmed) {
		slot.Class = integrations.ShapeBucketSlotUnsafe
		return slot
	}
	// Data-bearing writes (LastInsertID > 0) allow differing non-row-key
	// plain ints in outside_pause_guard; keep non-int scalars (such as 12-hex
	// identifiers) indexed so never-recorded data-bearing writes refuse in
	// O(log N) in both gap and open states. Only checked on recordings
	// (!isLive) so plain-OK writes remain SAFE on the live side.
	if !isLive && isWrite && answerHasData && isMySQLPlainNonDateInt(trimmed) &&
		((!scope.inOpenTest && (isInsert || role != mysqlSlotRoleRowKey)) ||
			(scope.inOpenTest && role != mysqlSlotRoleRowKey)) {
		slot.Class = integrations.ShapeBucketSlotUnsafe
		return slot
	}
	// Heartbeat counters beside a clock slot (UPDATE ... SET seen_at=..., seq=17
	// WHERE worker='w1' or INSERT heartbeat with a separate anchor slot) are
	// allowed to vary ONLY when the column explicitly names a counter/sequence,
	// no UUID slot is present (a 3rd changed number beside UUID+date is refused),
	// and it is not a row-key column.
	if isWrite && hasClockSlot && !hasUUIDSlot && isMySQLPlainNonDateInt(trimmed) &&
		role != mysqlSlotRoleRowKey && !isMySQLRowKeyColumnName(colName) &&
		isMySQLHeartbeatCounterColumnName(colName) &&
		((!isInsert && hasRowKey) || (isInsert && hasClockAnchor)) {
		slot.Class = integrations.ShapeBucketSlotUnsafe
		return slot
	}
	// App-start renamed-worker heartbeat UPDATE (WHERE worker = 'w2' beside a
	// clock slot) is allowed once at app start.
	if scope.atAppStart && !scope.inOpenTest && isWrite && !isInsert && hasRowKey && hasClockSlot && role == mysqlSlotRoleRowKey {
		slot.Class = integrations.ShapeBucketSlotUnsafe
		return slot
	}
	// Measured values, counters, structured app-minted tokens, and prefixed
	// session tokens on bare-OK writes are unsafe to split buckets on.
	if dynamicval.IsMeasuredEqualValue(colName, trimmed) ||
		dynamicval.IsULID(trimmed) || dynamicval.IsKSUID(trimmed) ||
		dynamicval.IsHighEntropyOpaqueToken(trimmed) || dynamicval.IsBase64Token(trimmed) {
		slot.Class = integrations.ShapeBucketSlotUnsafe
		return slot
	}
	if !answerEchoesSlot && mysqlLooksLikePrefixedSessionToken(trimmed) {
		slot.Class = integrations.ShapeBucketSlotUnsafe
		return slot
	}
	return slot
}

func mysqlExtractParamSlotRaw(v any) (raw string, isNull bool, isTime bool, ok bool) {
	if v == nil {
		return "", true, false, true
	}
	switch x := v.(type) {
	case time.Time:
		if x.IsZero() {
			return "", true, false, true
		}
		return x.Format(time.RFC3339Nano), false, true, true
	case *time.Time:
		if x == nil || x.IsZero() {
			return "", true, false, true
		}
		return x.Format(time.RFC3339Nano), false, true, true
	case []byte:
		if len(x) == 16 && looksLikeMySQLRawBinary16(string(x)) {
			return string(x), false, false, true
		}
		return string(x), false, false, true
	}
	s, ok := rawMySQLParamScalarText(v)
	if !ok {
		return "", false, false, false
	}
	return s, false, false, true
}

func mysqlSlotsHaveClock(rawVals []string, isTimes []bool) (hasClock bool, nonClockCount int, hasUUID bool) {
	for i, rv := range rawVals {
		if (i < len(isTimes) && isTimes[i]) || mysqlValueLooksLikeClockDateOrTime(rv) || mysqlIsLikelyEpochDigits(rv) {
			hasClock = true
		} else if looksLikeMySQLUUID36(rv) || looksLikeMySQLRawBinary16(rv) {
			hasUUID = true
		} else if rv != "" {
			nonClockCount++
		}
	}
	return hasClock, nonClockCount, hasUUID
}

// extractMySQLShapeBucketRec extracts ShapeBucketExtracted for one recorded
// MySQL mock (COM_QUERY or COM_STMT_EXECUTE) for integrations.ShapeBucketIndex.
func extractMySQLShapeBucketRec(m *models.Mock, scope mysqlShapeBucketScope) integrations.ShapeBucketExtracted {
	if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) == 0 || m.HasSpilledResponse() {
		return integrations.ShapeBucketExtracted{Undecided: true}
	}
	if placesOf(m).redactsAny() || mocknoise.HasProvenMasks(m) {
		return integrations.ShapeBucketExtracted{Undecided: true}
	}
	req := m.Spec.MySQLRequests[0]
	if req.Header == nil {
		return integrations.ShapeBucketExtracted{Undecided: true}
	}
	isWrite := models.ClassifyOutsideCall(m) == models.OutsideCallWrite
	answerHasData := !isWrite || !mysqlMockIsPlainOKNoData(m)
	recDB, recUser := mysqlRecordedDBAndUser(m)
	loginHash := mysqlShapeBucketLoginHash(recDB, recUser)

	var flags integrations.ShapeBucketRecFlags
	if answerHasData {
		flags |= integrations.ShapeBucketRecHasData
	}
	if m.TestModeInfo.Lifetime == models.LifetimeSession || m.Spec.Metadata["type"] == "config" {
		flags |= integrations.ShapeBucketRecConfig
	}
	if !m.TestModeInfo.IsFiltered {
		flags |= integrations.ShapeBucketRecOutside
	}

	// Whole-query noise disables safe slot bucketing for this recording.
	for _, n := range m.Noise {
		ln := strings.ToLower(strings.TrimSpace(n))
		if ln == "body" || ln == "query" || ln == "body.query" || ln == "request.body" {
			return integrations.ShapeBucketExtracted{
				AnswerHasData: answerHasData,
				LoginHash:     loginHash,
				Flags:         flags,
				Undecided:     true,
			}
		}
	}

	switch req.Header.Type {
	case comQuery:
		qp, _ := req.Message.(*mysql.QueryPacket)
		if qp == nil || len(qp.Parameters) > 0 {
			return integrations.ShapeBucketExtracted{AnswerHasData: answerHasData, LoginHash: loginHash, Flags: flags, Undecided: true}
		}
		sqlText := qp.Query
		if id := sqlStatementIdentity(sqlText); id != "" {
			sqlText = id
		}
		shape := extractQueryShape(sqlText)
		if shape == nil || !shape.ok {
			return integrations.ShapeBucketExtracted{AnswerHasData: answerHasData, LoginHash: loginHash, Flags: flags, Undecided: true}
		}
		fnames := extractSQLValueFieldNames(sqlText)
		roles, hasRowKey, rolesOK := classifyMySQLOutsideSlotRoles(sqlText, false)
		trimmedSQL := strings.TrimSpace(sqlText)
		isInsert := hasLeadingKeywordFold(trimmedSQL, "INSERT") || hasLeadingKeywordFold(trimmedSQL, "REPLACE")

		rawVals := make([]string, len(shape.literals))
		isNulls := make([]bool, len(shape.literals))
		for k, lit := range shape.literals {
			if strings.EqualFold(strings.TrimSpace(lit), "NULL") {
				isNulls[k] = true
				continue
			}
			rawVals[k] = unquoteSQLLiteral(lit)
		}
		hasClock, nonClockCount, hasUUID := mysqlSlotsHaveClock(rawVals, nil)
		hasAnchor := nonClockCount >= 2
		slots := make([]integrations.ShapeBucketSlot, len(shape.literals))
		for k := range shape.literals {
			colName := ""
			if k < len(fnames.litCols) {
				colName = fnames.litCols[k]
			}
			role := mysqlSlotRoleUnknown
			if rolesOK && k < len(roles) {
				role = roles[k]
			}
			rv := rawVals[k]
			marked := mysqlMockSlotMarkedNoiseWithVal(m, true, k, rv, rv)
			echoes := false
			if isWrite && !isNulls[k] && (looksLikeMySQLUUID36(rv) || looksLikeMySQLRawBinary16(rv)) {
				needle := rv
				if looksLikeMySQLRawBinary16(rv) {
					needle = mysqlFormatRawBinary16UUID([]byte(rv))
				}
				echoes = mysqlResponseEchoesValue(m, needle)
				if echoes {
					answerHasData = true
					flags |= integrations.ShapeBucketRecHasData | integrations.ShapeBucketRecEchoesID
				}
			}
			slots[k] = classifyMySQLShapeBucketSlot(
				sqlText, false, k, colName, role, hasRowKey,
				isWrite, isInsert, hasClock, hasAnchor, hasUUID,
				false, answerHasData, echoes, marked, isNulls[k], false, rv, scope,
			)
		}
		return integrations.ShapeBucketExtracted{
			Slots:         slots,
			AnswerHasData: answerHasData,
			LoginHash:     loginHash,
			Flags:         flags,
		}

	case comStmtExecute:
		ep, _ := req.Message.(*mysql.StmtExecutePacket)
		if ep == nil {
			return integrations.ShapeBucketExtracted{AnswerHasData: answerHasData, LoginHash: loginHash, Flags: flags, Undecided: true}
		}
		sqlText := req.StoredQuery()
		if sqlText == "" {
			return integrations.ShapeBucketExtracted{AnswerHasData: answerHasData, LoginHash: loginHash, Flags: flags, Undecided: true}
		}
		fnames := extractSQLValueFieldNames(sqlText)
		roles, hasRowKey, rolesOK := classifyMySQLOutsideSlotRoles(sqlText, true)
		trimmedSQL := strings.TrimSpace(sqlText)
		isInsert := hasLeadingKeywordFold(trimmedSQL, "INSERT") || hasLeadingKeywordFold(trimmedSQL, "REPLACE")

		rawVals := make([]string, len(ep.Parameters))
		isNulls := make([]bool, len(ep.Parameters))
		isTimes := make([]bool, len(ep.Parameters))
		for k, p := range ep.Parameters {
			rv, isN, isT, ok := mysqlExtractParamSlotRaw(p.Value)
			if !ok {
				return integrations.ShapeBucketExtracted{AnswerHasData: answerHasData, LoginHash: loginHash, Flags: flags, Undecided: true}
			}
			rawVals[k] = rv
			isNulls[k] = isN
			isTimes[k] = isT
		}
		hasClock, nonClockCount, hasUUID := mysqlSlotsHaveClock(rawVals, isTimes)
		hasAnchor := nonClockCount >= 2
		slots := make([]integrations.ShapeBucketSlot, len(ep.Parameters))
		for k := range ep.Parameters {
			colName := ""
			if k < len(fnames.paramCols) {
				colName = fnames.paramCols[k]
			}
			role := mysqlSlotRoleUnknown
			if rolesOK && k < len(roles) {
				role = roles[k]
			}
			rv := rawVals[k]
			marked := mysqlMockSlotMarkedNoiseWithVal(m, false, k, rv, rv)
			echoes := false
			if isWrite && !isNulls[k] && (looksLikeMySQLUUID36(rv) || looksLikeMySQLRawBinary16(rv)) {
				needle := rv
				if looksLikeMySQLRawBinary16(rv) {
					needle = mysqlFormatRawBinary16UUID([]byte(rv))
				}
				echoes = mysqlResponseEchoesValue(m, needle)
				if echoes {
					answerHasData = true
					flags |= integrations.ShapeBucketRecHasData | integrations.ShapeBucketRecEchoesID
				}
			}
			slots[k] = classifyMySQLShapeBucketSlot(
				sqlText, true, k, colName, role, hasRowKey,
				isWrite, isInsert, hasClock, hasAnchor, hasUUID,
				false, answerHasData, echoes, marked, isNulls[k], isTimes[k], rv, scope,
			)
		}
		return integrations.ShapeBucketExtracted{
			Slots:         slots,
			AnswerHasData: answerHasData,
			LoginHash:     loginHash,
			Flags:         flags,
		}

	default:
		return integrations.ShapeBucketExtracted{AnswerHasData: answerHasData, LoginHash: loginHash, Flags: flags, Undecided: true}
	}
}

// extractMySQLShapeBucketLive extracts the live-call slot list and login hash
// matching extractMySQLShapeBucketRec for integrations.ShapeBucketIndex.Query.
func extractMySQLShapeBucketLive(
	req mysql.Request,
	liveSQL string,
	liveParams int,
	decodeCtx *wire.DecodeContext,
	isWrite bool,
	scope mysqlShapeBucketScope,
) ([]integrations.ShapeBucketSlot, uint64, bool) {
	if req.Header == nil {
		return nil, 0, false
	}
	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	loginHash := mysqlShapeBucketLoginHash(liveDB, liveUser)

	switch req.Header.Type {
	case comQuery:
		qp, _ := req.Message.(*mysql.QueryPacket)
		if qp == nil || len(qp.Parameters) > 0 {
			return nil, 0, false
		}
		sqlText := liveSQL
		if sqlText == "" {
			sqlText = qp.Query
		}
		if id := sqlStatementIdentity(sqlText); id != "" {
			sqlText = id
		}
		shape := extractQueryShape(sqlText)
		if shape == nil || !shape.ok {
			return nil, 0, false
		}
		fnames := extractSQLValueFieldNames(sqlText)
		roles, hasRowKey, rolesOK := classifyMySQLOutsideSlotRoles(sqlText, false)
		trimmedSQL := strings.TrimSpace(sqlText)
		isInsert := hasLeadingKeywordFold(trimmedSQL, "INSERT") || hasLeadingKeywordFold(trimmedSQL, "REPLACE")

		rawVals := make([]string, len(shape.literals))
		isNulls := make([]bool, len(shape.literals))
		for k, lit := range shape.literals {
			if strings.EqualFold(strings.TrimSpace(lit), "NULL") {
				isNulls[k] = true
				continue
			}
			rawVals[k] = unquoteSQLLiteral(lit)
		}
		hasClock, nonClockCount, hasUUID := mysqlSlotsHaveClock(rawVals, nil)
		hasAnchor := nonClockCount >= 2
		slots := make([]integrations.ShapeBucketSlot, len(shape.literals))
		for k := range shape.literals {
			colName := ""
			if k < len(fnames.litCols) {
				colName = fnames.litCols[k]
			}
			role := mysqlSlotRoleUnknown
			if rolesOK && k < len(roles) {
				role = roles[k]
			}
			// On the live side (isLive=true), we don't yet know whether recorded
			// answers carry data; keep UUID as ShapeBucketSlotUUID and plain
			// integers as ShapeBucketSlotPlain so idx.posUnsafe (built from the
			// recordings) decides safety per position.
			slots[k] = classifyMySQLShapeBucketSlot(
				sqlText, false, k, colName, role, hasRowKey,
				isWrite, isInsert, hasClock, hasAnchor, hasUUID,
				true, false, false, false, isNulls[k], false, rawVals[k], scope,
			)
		}
		return slots, loginHash, true

	case comStmtExecute:
		ep, _ := req.Message.(*mysql.StmtExecutePacket)
		if ep == nil || liveSQL == "" {
			return nil, 0, false
		}
		n := liveParams
		if n < 0 {
			n = len(ep.Parameters)
		}
		if n > len(ep.Parameters) {
			return nil, 0, false
		}
		fnames := extractSQLValueFieldNames(liveSQL)
		roles, hasRowKey, rolesOK := classifyMySQLOutsideSlotRoles(liveSQL, true)
		trimmedSQL := strings.TrimSpace(liveSQL)
		isInsert := hasLeadingKeywordFold(trimmedSQL, "INSERT") || hasLeadingKeywordFold(trimmedSQL, "REPLACE")

		rawVals := make([]string, n)
		isNulls := make([]bool, n)
		isTimes := make([]bool, n)
		for k := 0; k < n; k++ {
			rv, isN, isT, ok := mysqlExtractParamSlotRaw(ep.Parameters[k].Value)
			if !ok {
				return nil, 0, false
			}
			rawVals[k] = rv
			isNulls[k] = isN
			isTimes[k] = isT
		}
		hasClock, nonClockCount, hasUUID := mysqlSlotsHaveClock(rawVals, isTimes)
		hasAnchor := nonClockCount >= 2
		slots := make([]integrations.ShapeBucketSlot, n)
		for k := 0; k < n; k++ {
			colName := ""
			if k < len(fnames.paramCols) {
				colName = fnames.paramCols[k]
			}
			role := mysqlSlotRoleUnknown
			if rolesOK && k < len(roles) {
				role = roles[k]
			}
			slots[k] = classifyMySQLShapeBucketSlot(
				liveSQL, true, k, colName, role, hasRowKey,
				isWrite, isInsert, hasClock, hasAnchor, hasUUID,
				true, false, false, false, isNulls[k], isTimes[k], rawVals[k], scope,
			)
		}
		return slots, loginHash, true

	default:
		return nil, 0, false
	}
}

// Keep fmt imported only if needed by future diagnostics.
var _ = fmt.Sprintf

// mysqlShapeBucketMinRAMBucket is the minimum resident candidate bucket size
// before RAM paths build a ShapeBucketIndex (overridable in tests).
var mysqlShapeBucketMinRAMBucket atomic.Int32

func init() {
	mysqlShapeBucketMinRAMBucket.Store(16)
}

var errShapeBucketWriteRefused = errors.New("mysql shape bucket write refused")

type mysqlShapeBucketOutcome uint8

const (
	mysqlShapeBucketSlowPath mysqlShapeBucketOutcome = iota
	mysqlShapeBucketNeverRecorded
	mysqlShapeBucketNarrowed
	mysqlShapeBucketServed
	mysqlShapeBucketRefused
)

type mysqlShapeBucketResult struct {
	outcome    mysqlShapeBucketOutcome
	candidates []*models.Mock
	served     *models.Mock
}

func mysqlShapeBucketWinKeysTag(keys []string) string {
	if len(keys) == 0 {
		return ""
	}
	h := fnv.New64a()
	wrote := false
	for _, k := range keys {
		// Q\x00 carries the exact live SQL literal text (different per caller)
		// and must NEVER enter viewTag. Only hash value-free template, shape,
		// and coarse keys (QM, QS, QC, E, EM, ES, EC).
		if strings.HasPrefix(k, "Q\x00") {
			continue
		}
		_, _ = h.Write([]byte(k))
		_, _ = h.Write([]byte{0})
		wrote = true
	}
	if !wrote {
		return ""
	}
	return "|k=" + strconv.FormatUint(h.Sum64(), 16)
}

func mysqlShapeBucketKeyForRec(m *models.Mock, hasRedaction bool) (string, bool) {
	if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) == 0 {
		return "", false
	}
	r := m.Spec.MySQLRequests[0]
	if r.Header == nil {
		return "", false
	}
	suffix := ""
	if hasRedaction {
		suffix = "|r1"
	}
	switch r.Header.Type {
	case comQuery:
		qp, _ := r.Message.(*mysql.QueryPacket)
		if qp == nil || len(qp.Parameters) > 0 {
			return "", false
		}
		sqlText := qp.Query
		if id := sqlStatementIdentity(sqlText); id != "" {
			sqlText = id
		}
		shape := extractQueryShape(sqlText)
		if shape == nil || !shape.ok {
			return "", false
		}
		return "q:" + foldKey(shape.template) + "#" + strconv.Itoa(len(shape.literals)) + suffix, true
	case comStmtExecute:
		ep, _ := r.Message.(*mysql.StmtExecutePacket)
		if ep == nil {
			return "", false
		}
		q := r.StoredQuery()
		if q == "" {
			return "", false
		}
		return "e:" + foldKey(fastSQLStatementIdentity(q)) + "#" + strconv.Itoa(len(ep.Parameters)) + suffix, true
	default:
		return "", false
	}
}

func mysqlShapeBucketCommonEligible(
	mockDb integrations.MockMemDb,
	req mysql.Request,
	liveReadsAttributes bool,
	noiseEngine *mocknoise.Engine,
	userBodyNoise map[string][]string,
	opts matchOptions,
) bool {
	if mockDb == nil || !mysqlExactMatching(mockDb) || integrations.MockReplaySession(mockDb) || integrations.OwnRepeat(mockDb) {
		return false
	}
	if opts.fullScan || opts.wholeWalk || opts.probed != nil || opts.examined != nil || opts.exactOnly {
		return false
	}
	if liveReadsAttributes || len(userBodyNoise) > 0 || (noiseEngine != nil && noiseEngine.DetectionEnabled()) {
		return false
	}
	if isMySQLOutsideStrictBypassed(mockDb) || mysqlGiantExactBypassForTest.Load() {
		return false
	}
	if _, hasOCP := mockDb.(integrations.DynamicValObservedChangingProvider); hasOCP {
		return false
	}
	if req.Header == nil || (req.Header.Type != comQuery && req.Header.Type != comStmtExecute) {
		return false
	}
	return true
}

func mysqlRunShapeBucketQuery(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	req mysql.Request,
	liveSQL string,
	liveParams int,
	decodeCtx *wire.DecodeContext,
	isWrite bool,
	outside bool,
	outsideSecondLook bool,
	outsideSecondLookEval **mysqlOutsideSecondLookEval,
	subKind uint8,
	viewTag string,
	streamFn func(ctx context.Context, shapeKey string, hasRedaction bool, visit func(m *models.Mock) bool) error,
	streamResidentFn func(ctx context.Context, shapeKey string, hasRedaction bool, visit func(m *models.Mock) bool) error,
	hydrateOne func(name string) *models.Mock,
) mysqlShapeBucketResult {
	hasRedaction := false
	shapeKey, ok := mysqlShapeBucketKeyForLive(req, liveSQL, liveParams, false, hasRedaction)
	if !ok || shapeKey == "" {
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	// Check per-shape learned request-body noise using the exact same keys
	// used by match.go / outside_notice.go.
	if req.Header.Type == comQuery {
		if id := sqlStatementIdentity(liveSQL); id != "" {
			if len(lookupMySQLShapeReqBodyNoise(mockDb, comQuery, maskSQLLiterals(id), nil)) > 0 {
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
			}
		}
	} else if liveSQL != "" {
		if len(lookupMySQLShapeReqBodyNoise(mockDb, comStmtExecute, foldKey(liveSQL), nil)) > 0 {
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
		}
	}

	atAppStart := outside && isMySQLAtAppStart(mockDb)
	scope := mysqlShapeBucketScope{
		inOpenTest: !outside,
		atAppStart: atAppStart,
	}
	liveSlots, loginHash, liveOK := extractMySQLShapeBucketLive(req, liveSQL, liveParams, decodeCtx, isWrite, scope)
	if !liveOK || len(liveSlots) == 0 {
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	if !outside {
		if inbound, unread := integrations.InboundOriginOf(mockDb); unread {
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
		} else if inbound != nil {
			for _, sl := range liveSlots {
				if sl.IsNullOrAbsent || sl.Value == "" {
					continue
				}
				if inbound.FromOutside(sl.Value) || len(inbound.LookupInboundRecHashes(sl.Value)) > 0 {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
				}
			}
		}
	}
	tag := viewTag
	if atAppStart {
		tag += "|start"
	}
	var residentStream func(bctx context.Context, visit func(m *models.Mock) bool) error
	if streamResidentFn != nil {
		residentStream = func(bctx context.Context, visit func(m *models.Mock) bool) error {
			return streamResidentFn(bctx, shapeKey, hasRedaction, visit)
		}
	}
	idx, _, err := integrations.GetOrBuildShapeBucketIndex(ctx, mockDb, integrations.ShapeBucketConfig{
		Kind:    models.MySQL,
		SubKind: subKind,
		IsWrite: isWrite,
		Shape:   shapeKey,
		ViewTag: tag,
		Stream: func(bctx context.Context, visit func(m *models.Mock) bool) error {
			return streamFn(bctx, shapeKey, hasRedaction, visit)
		},
		StreamResident: residentStream,
		Extract: func(m *models.Mock) integrations.ShapeBucketExtracted {
			return extractMySQLShapeBucketRec(m, scope)
		},
	})
	if err != nil || idx == nil || !idx.Complete || idx.Truncated {
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	if idx.NumRecs <= 1 {
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}

	now := integrations.AppClockNow(mockDb, time.Now())
	curPause, _, hasCurPause := integrations.CurrentPauseIndex(mockDb)
	appZone := integrations.AppZoneOf(ctx)
	baseOpts := dynamicval.Options{
		Now:     now,
		AppZone: appZone,
	}

	refuseUnclearMode := integrations.ShapeBucketRefuseUnclearAlways
	if atAppStart && isWrite {
		refuseUnclearMode = integrations.ShapeBucketRefuseUnclearOnlyWithChangedDate
	}
	qOpts := integrations.ShapeBucketQueryOpts{
		Now:               now,
		AppZone:           appZone,
		LoginHash:         loginHash,
		CurPause:          curPause,
		HasCurPause:       hasCurPause,
		ExcludeOutside:    false,
		RefuseUnclear:     refuseUnclearMode,
		RefuseUnknownUUID: isWrite && !outside,
		BaseDynamicOpts:   baseOpts,
	}
	res := idx.Query(liveSlots, qOpts)
	qCalls := mysqlShapeBucketQueryCalls.Add(1)
	if logger != nil && (qCalls == 1 || qCalls == 10 || qCalls == 100 || qCalls == 200 || qCalls%500 == 0) {
		outcome := "narrowed"
		if res.UseSlowPath {
			outcome = "slow_path"
		} else if res.NeverRecorded {
			outcome = "never_recorded"
		} else if res.GiantBucket {
			outcome = "giant_bucket"
		}
		logger.Info("mysql shape_bucket_index Query calls",
			zap.Int64("query_calls", qCalls),
			zap.String("view", tag),
			zap.String("outcome", outcome),
			zap.Int("recs", idx.NumRecs),
			zap.Bool("write", isWrite),
		)
	}
	const mysqlBigShapeNoWalkMin = 256
	bigShapeNoWalk := !atAppStart && idx.NumRecs > mysqlBigShapeNoWalkMin && hydrateOne != nil
	if res.UseSlowPath {
		if bigShapeNoWalk {
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
		}
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	if res.NeverRecorded {
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketNeverRecorded}
	}
	if hydrateOne == nil {
		// Probe-only mode (NeverRecorded pre-check): do not hydrate or claim.
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	if !res.GiantBucket && len(res.Candidates) > 0 {
		if isWrite {
			sg, hasSG := mockDb.(integrations.StagingGenerations)
			isSpent := func(name string) bool {
				if name == "" {
					return false
				}
				return isMySQLOutsideUsedByEitherLedger(mockDb, name) ||
					isMySQLMockServedInReplay(mockDb, name) ||
					mysqlStoreOutsideUsed(mockDb, name) ||
					(hasSG && sg.MockSpent(name))
			}
			liveID := ""
			if req.Header != nil && req.Header.Type == comQuery {
				liveID = sqlStatementIdentity(liveSQL)
				if liveID == "" {
					if qp, okQ := req.Message.(*mysql.QueryPacket); okQ && qp != nil {
						liveID = sqlStatementIdentity(qp.Query)
					}
				}
			}
			isExactWrite := func(m *models.Mock) bool {
				if m == nil || len(m.Spec.MySQLRequests) == 0 || req.Header == nil {
					return false
				}
				recReq := m.Spec.MySQLRequests[0]
				if req.Header.Type == comQuery {
					qp, okQ := recReq.Message.(*mysql.QueryPacket)
					return okQ && qp != nil && liveID != "" && sqlStatementIdentity(qp.Query) == liveID
				}
				if req.Header.Type == comStmtExecute {
					lep, okL := req.Message.(*mysql.StmtExecutePacket)
					rep, okR := recReq.Message.(*mysql.StmtExecutePacket)
					if !okL || !okR || lep == nil || rep == nil || len(lep.Parameters) != len(rep.Parameters) {
						return false
					}
					for i := range lep.Parameters {
						lv, lNull, _, lOK := mysqlExtractParamSlotRaw(lep.Parameters[i].Value)
						rv, rNull, _, rOK := mysqlExtractParamSlotRaw(rep.Parameters[i].Value)
						if !lOK || !rOK || lNull != rNull || lv != rv {
							return false
						}
					}
					return true
				}
				return false
			}
			unspentNoMatch := 0
			skippedLaterPause := 0
			hydratedEligible := 0
			for _, recIdx := range res.Candidates {
				meta, okMeta := idx.RecMeta(recIdx)
				if hasCurPause && okMeta && meta.PauseIdx >= 0 {
					if outside && int(meta.PauseIdx) != curPause {
						continue
					}
					if !outside && int(meta.PauseIdx) > curPause+1 {
						skippedLaterPause++
						continue
					}
				}
				name := idx.RecName(recIdx)
				if name == "" {
					continue
				}
				// Bare-OK writes (!AllAnswersHaveData) stay repeatable via
				// OutsidePauseAsToday even when the single matching row was
				// already served; data-bearing writes skip spent candidates.
				if idx.AllAnswersHaveData && isSpent(name) {
					continue
				}
				m := hydrateOne(name)
				if m == nil {
					continue
				}
				hydratedEligible++
				if outside && mysqlOutsideWriteBelongsToAnyTest(mockDb, m) {
					continue
				}
				if isExactWrite(m) {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketNarrowed, candidates: []*models.Mock{m}}
				}
				cands := []*models.Mock{m}
				if idx.NumRecs >= 2 {
					for offset := 1; offset < idx.NumRecs && len(cands) < 2; offset++ {
						peerIdx := uint32((int(recIdx) + offset) % idx.NumRecs)
						if pMeta, okP := idx.RecMeta(peerIdx); okP {
							if okMeta && pMeta.LoginHash != meta.LoginHash {
								continue
							}
							if hasCurPause && pMeta.PauseIdx >= 0 {
								if outside && int(pMeta.PauseIdx) != curPause {
									continue
								}
								if !outside && int(pMeta.PauseIdx) > curPause+1 {
									continue
								}
							}
						}
						if peer := hydrateOne(idx.RecName(peerIdx)); peer != nil {
							cands = append(cands, peer)
						}
					}
				}
				var pm *models.Mock
				var pauseRef bool
				if outside {
					pm, pauseRef = pickMySQLOutsideChangedWriteMockWithPause(
						ctx, mockDb, gate, cands, liveSQL, req, liveParams, decodeCtx, outsideSecondLookEval,
					)
				} else {
					var outcome mysqlOutsidePauseOutcome
					pm, outcome = decideMySQLOutsidePauseMock(
						ctx, mockDb, gate, cands, liveSQL, req, liveParams, decodeCtx, true, true, outsideSecondLookEval,
					)
					pauseRef = outcome == mysqlOutsidePauseRefused
				}
				if pm != nil {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketServed, served: pm}
				}
				if !idx.AllAnswersHaveData || !isSpent(name) {
					if pauseRef {
						return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
					}
					unspentNoMatch++
					if unspentNoMatch >= 2 {
						return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
					}
				}
			}
			if !outside && hasCurPause && skippedLaterPause > 0 && hydratedEligible == 0 {
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
			}
			if unspentNoMatch > 0 || bigShapeNoWalk {
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
			}
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
		}
		out := make([]*models.Mock, 0, len(res.Candidates))
		for _, recIdx := range res.Candidates {
			name := idx.RecName(recIdx)
			if name == "" {
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
			}
			m := hydrateOne(name)
			if m == nil {
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
			}
			out = append(out, m)
		}
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketNarrowed, candidates: out}
	}
	if res.GiantBucket {
		sg, hasSG := mockDb.(integrations.StagingGenerations)
		isSpent := func(name string) bool {
			if name == "" {
				return false
			}
			return isMySQLOutsideUsedByEitherLedger(mockDb, name) ||
				isMySQLMockServedInReplay(mockDb, name) ||
				mysqlStoreOutsideUsed(mockDb, name) ||
				(hasSG && sg.MockSpent(name))
		}
		var picked *models.Mock
		var served *models.Mock
		unspentNoMatch := 0
		skippedLaterPause := 0
		hydratedEligible := 0
		tryGiant := func(recIdx uint32, name string, meta integrations.ShapeBucketRecMeta) (integrations.ShapeBucketClaimStatus, error) {
			if hasCurPause && meta.PauseIdx >= 0 {
				if outside && int(meta.PauseIdx) != curPause {
					return integrations.ShapeBucketClaimSkipCaller, nil
				}
				// Inside an open test, recordings in T_cur's own window
				// can share PauseIdx == curPause+1 with the immediately
				// following pause; skip strictly later pauses (> curPause+1)
				// without hydration and let decideMySQLOutsidePauseMock
				// check openWin vs later-pause on PauseIdx == curPause+1.
				if !outside && int(meta.PauseIdx) > curPause+1 {
					skippedLaterPause++
					return integrations.ShapeBucketClaimSkipCaller, nil
				}
			}
			m := hydrateOne(name)
			if m == nil {
				return integrations.ShapeBucketClaimSkipCaller, nil
			}
			hydratedEligible++
			if !isWrite {
				picked = m
				return integrations.ShapeBucketClaimWonKeepUnspent, nil
			}
			if outside && mysqlOutsideWriteBelongsToAnyTest(mockDb, m) {
				return integrations.ShapeBucketClaimSkipCaller, nil
			}
			// Judge with MySQL's own matcher AND win the authoritative store
			// claim BEFORE returning ShapeBucketClaimWon. Always supply a
			// same-login witness peer when idx.NumRecs >= 2 so
			// DecideOutsideChangedCall / DecideInOpenTestOutsideChangedCall
			// evaluates the real multi-recording pause & no-data rules rather
			// than returning OutsidePauseFallbackReleased on a singleton slice.
			cands := []*models.Mock{m}
			if idx.NumRecs >= 2 {
				for offset := 1; offset < idx.NumRecs && len(cands) < 2; offset++ {
					peerIdx := uint32((int(recIdx) + offset) % idx.NumRecs)
					if pMeta, okP := idx.RecMeta(peerIdx); okP {
						if pMeta.LoginHash != meta.LoginHash {
							continue
						}
						if hasCurPause && pMeta.PauseIdx >= 0 {
							if outside && int(pMeta.PauseIdx) != curPause {
								continue
							}
							if !outside && int(pMeta.PauseIdx) > curPause+1 {
								continue
							}
						}
					}
					if peer := hydrateOne(idx.RecName(peerIdx)); peer != nil {
						cands = append(cands, peer)
					}
				}
			}
			var pm *models.Mock
			var pauseRef bool
			if outside {
				pm, pauseRef = pickMySQLOutsideChangedWriteMockWithPause(
					ctx, mockDb, gate, cands, liveSQL, req, liveParams, decodeCtx, outsideSecondLookEval,
				)
			} else {
				var outcome mysqlOutsidePauseOutcome
				pm, outcome = decideMySQLOutsidePauseMock(
					ctx, mockDb, gate, cands, liveSQL, req, liveParams, decodeCtx, true, true, outsideSecondLookEval,
				)
				pauseRef = outcome == mysqlOutsidePauseRefused
			}
			if pm != nil {
				served = pm
				return integrations.ShapeBucketClaimWon, nil
			}
			// Only treat as a deterministic refusal when the candidate was
			// NOT claimed by a concurrent caller during our check. Cap
			// unspent non-matches so an Unclear/non-fitting write never
			// hydrates the entire giant bucket per caller.
			if !isSpent(name) {
				if pauseRef {
					return integrations.ShapeBucketClaimSkipCaller, errShapeBucketWriteRefused
				}
				unspentNoMatch++
				if unspentNoMatch >= 2 {
					return integrations.ShapeBucketClaimSkipCaller, errShapeBucketWriteRefused
				}
			}
			return integrations.ShapeBucketClaimSkipCaller, nil
		}
		won, _, claimErr := idx.ClaimNextOrdered(
			ctx,
			res.BucketSig,
			liveSlots,
			qOpts,
			isSpent,
			tryGiant,
		)
		if !isWrite && !won && claimErr == nil && picked == nil {
			won, _, claimErr = idx.ClaimNextOrdered(
				ctx,
				res.BucketSig,
				liveSlots,
				qOpts,
				func(string) bool { return false },
				tryGiant,
			)
		}
		if errors.Is(claimErr, errShapeBucketWriteRefused) {
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
		}
		if claimErr != nil {
			if bigShapeNoWalk {
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
			}
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
		}
		if isWrite && won && served != nil {
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketServed, served: served}
		}
		if !isWrite && (won || picked != nil) && picked != nil {
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketNarrowed, candidates: []*models.Mock{picked}}
		}
		if isWrite && !outside && hasCurPause && skippedLaterPause > 0 && hydratedEligible == 0 && !won {
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
		}
		if bigShapeNoWalk {
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
		}
		// Small shapes (<= 256) and app start fall back cleanly to the slow
		// path so every candidate is judged as today.
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	if bigShapeNoWalk {
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
	}
	return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
}

type mysqlShapeBucketPrepWantedSlot struct{}

type mysqlShapeBucketPrepWanted struct {
	mu   sync.RWMutex
	keys map[string]struct{}
}

func mysqlShapeBucketPrepWantedFor(mockDb integrations.MockMemDb) *mysqlShapeBucketPrepWanted {
	if mockDb == nil {
		return nil
	}
	v, ok := integrations.Keep(mockDb, mysqlShapeBucketPrepWantedSlot{}, func() any {
		return &mysqlShapeBucketPrepWanted{keys: make(map[string]struct{}, 4)}
	})
	if !ok {
		return nil
	}
	s, _ := v.(*mysqlShapeBucketPrepWanted)
	if s == nil {
		return nil
	}
	integrations.WhenRestaged(mockDb, mysqlShapeBucketPrepWantedSlot{}, func() {
		s.mu.Lock()
		clear(s.keys)
		s.mu.Unlock()
	})
	return s
}

func mysqlMarkShapeBucketPrepWanted(mockDb integrations.MockMemDb, shapeKey string) {
	if mockDb == nil || shapeKey == "" {
		return
	}
	s := mysqlShapeBucketPrepWantedFor(mockDb)
	if s == nil {
		return
	}
	s.mu.RLock()
	_, ok := s.keys[shapeKey]
	s.mu.RUnlock()
	if ok {
		return
	}
	s.mu.Lock()
	s.keys[shapeKey] = struct{}{}
	s.mu.Unlock()
}

func mysqlIsShapeBucketPrepWanted(mockDb integrations.MockMemDb, shapeKey string) bool {
	if mockDb == nil || shapeKey == "" {
		return false
	}
	s := mysqlShapeBucketPrepWantedFor(mockDb)
	if s == nil {
		return false
	}
	s.mu.RLock()
	_, ok := s.keys[shapeKey]
	s.mu.RUnlock()
	return ok
}

// tryMySQLShapeBucketGiantPreparedNeverRecorded checks whether a prepared
// COM_STMT_EXECUTE shape that has already missed tryMySQLGiantExactPick once
// is proven NeverRecorded by ShapeBucketIndex, so concurrent never-recorded
// callers skip tryMySQLGiantExactPick's 64-mock chunk stream (0 disk loads)
// while equal-calls COM_STMT_EXECUTE never build or pay for ShapeBucketIndex.
func tryMySQLShapeBucketGiantPreparedNeverRecorded(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	req mysql.Request,
	liveSQL string,
	liveParams int,
	liveReadsAttributes bool,
	decodeCtx *wire.DecodeContext,
	noiseEngine *mocknoise.Engine,
	userBodyNoise map[string][]string,
	opts matchOptions,
	outside bool,
	startupTier []*models.Mock,
	resSessionTier []*models.Mock,
	mysqlWinKeys []string,
) bool {
	if req.Header == nil || req.Header.Type != comStmtExecute {
		return false
	}
	shapeKey, ok := mysqlShapeBucketKeyForLive(req, liveSQL, liveParams, false, false)
	if !ok || !mysqlIsShapeBucketPrepWanted(mockDb, shapeKey) {
		return false
	}
	if !mysqlShapeBucketCommonEligible(mockDb, req, liveReadsAttributes, noiseEngine, userBodyNoise, opts) || len(mysqlWinKeys) == 0 {
		return false
	}
	isWrite := mysqlCommandIsWrite(req, decodeCtx)
	subKind := uint8(0)
	viewTag := "out|disk" + mysqlShapeBucketWinKeysTag(mysqlWinKeys)
	if !outside {
		subKind = 1
		viewTag = "open|disk" + mysqlShapeBucketWinKeysTag(mysqlWinKeys)
	}
	resByName := make(map[string]*models.Mock, len(startupTier)+len(resSessionTier))
	for _, m := range startupTier {
		if m != nil && m.Name != "" {
			resByName[m.Name] = m
		}
	}
	for _, m := range resSessionTier {
		if m != nil && m.Name != "" {
			if _, exists := resByName[m.Name]; !exists {
				resByName[m.Name] = m
			}
		}
	}
	streamResidentFn := func(_ context.Context, sk string, hasRedaction bool, visit func(m *models.Mock) bool) error {
		seen := make(map[string]struct{}, len(resByName))
		for _, m := range startupTier {
			if m == nil {
				continue
			}
			if m.Name != "" {
				seen[m.Name] = struct{}{}
			}
			if rk, ok := mysqlShapeBucketKeyForRec(m, hasRedaction); ok && rk == sk {
				if !visit(m) {
					return nil
				}
			}
		}
		for _, m := range resSessionTier {
			if m == nil {
				continue
			}
			if m.Name != "" {
				if _, dup := seen[m.Name]; dup {
					continue
				}
				seen[m.Name] = struct{}{}
			}
			if rk, ok := mysqlShapeBucketKeyForRec(m, hasRedaction); ok && rk == sk {
				if !visit(m) {
					return nil
				}
			}
		}
		return nil
	}
	streamFn := func(bctx context.Context, sk string, hasRedaction bool, visit func(m *models.Mock) bool) error {
		stopped := false
		if err := integrations.StreamWindowOffHeapCohort(mockDb, models.MySQL, mysqlWinKeys, 512, func(chunk []*models.Mock) bool {
			for _, m := range chunk {
				if m == nil {
					continue
				}
				if rk, ok := mysqlShapeBucketKeyForRec(m, hasRedaction); ok && rk == sk {
					if !visit(m) {
						stopped = true
						return false
					}
				}
			}
			return true
		}); err != nil {
			return err
		}
		if stopped {
			return nil
		}
		return streamResidentFn(bctx, sk, hasRedaction, visit)
	}
	sbRes := mysqlRunShapeBucketQuery(ctx, logger, mockDb, nil, req, liveSQL, liveParams, decodeCtx, isWrite, outside, opts.outsideSecondLook, opts.outsideSecondLookEval, subKind, viewTag, streamFn, streamResidentFn, nil)
	return sbRes.outcome == mysqlShapeBucketNeverRecorded
}

func tryMySQLShapeBucketGiant(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	req mysql.Request,
	liveSQL string,
	liveParams int,
	liveReadsAttributes bool,
	decodeCtx *wire.DecodeContext,
	noiseEngine *mocknoise.Engine,
	userBodyNoise map[string][]string,
	opts matchOptions,
	outside bool,
	startupTier []*models.Mock,
	resSessionTier []*models.Mock,
	mysqlWinKeys []string,
) mysqlShapeBucketResult {
	if !mysqlShapeBucketCommonEligible(mockDb, req, liveReadsAttributes, noiseEngine, userBodyNoise, opts) {
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	if len(mysqlWinKeys) == 0 {
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	isWrite := mysqlCommandIsWrite(req, decodeCtx)
	subKind := uint8(0)
	viewTag := "out|disk" + mysqlShapeBucketWinKeysTag(mysqlWinKeys)
	if !outside {
		subKind = 1
		viewTag = "open|disk" + mysqlShapeBucketWinKeysTag(mysqlWinKeys)
	}
	resByName := make(map[string]*models.Mock, len(startupTier)+len(resSessionTier))
	for _, m := range startupTier {
		if m != nil && m.Name != "" {
			resByName[m.Name] = m
		}
	}
	for _, m := range resSessionTier {
		if m != nil && m.Name != "" {
			if _, exists := resByName[m.Name]; !exists {
				resByName[m.Name] = m
			}
		}
	}
	streamResidentFn := func(_ context.Context, shapeKey string, hasRedaction bool, visit func(m *models.Mock) bool) error {
		seen := make(map[string]struct{}, len(resByName))
		for _, m := range startupTier {
			if m == nil {
				continue
			}
			if m.Name != "" {
				seen[m.Name] = struct{}{}
			}
			if rk, ok := mysqlShapeBucketKeyForRec(m, hasRedaction); ok && rk == shapeKey {
				if !visit(m) {
					return nil
				}
			}
		}
		for _, m := range resSessionTier {
			if m == nil {
				continue
			}
			if m.Name != "" {
				if _, dup := seen[m.Name]; dup {
					continue
				}
				seen[m.Name] = struct{}{}
			}
			if rk, ok := mysqlShapeBucketKeyForRec(m, hasRedaction); ok && rk == shapeKey {
				if !visit(m) {
					return nil
				}
			}
		}
		return nil
	}
	streamFn := func(bctx context.Context, shapeKey string, hasRedaction bool, visit func(m *models.Mock) bool) error {
		stopped := false
		if err := integrations.StreamWindowOffHeapCohort(mockDb, models.MySQL, mysqlWinKeys, 512, func(chunk []*models.Mock) bool {
			for _, m := range chunk {
				if m == nil {
					continue
				}
				if rk, ok := mysqlShapeBucketKeyForRec(m, hasRedaction); ok && rk == shapeKey {
					if !visit(m) {
						stopped = true
						return false
					}
				}
			}
			return true
		}); err != nil {
			return err
		}
		if stopped {
			return nil
		}
		return streamResidentFn(bctx, shapeKey, hasRedaction, visit)
	}
	hydrateOne := func(name string) *models.Mock {
		if m, ok := resByName[name]; ok {
			return m
		}
		m, err := integrations.HydrateWindowMockByName(mockDb, models.MySQL, mysqlWinKeys, name)
		if err != nil {
			return nil
		}
		return m
	}
	return mysqlRunShapeBucketQuery(ctx, logger, mockDb, gate, req, liveSQL, liveParams, decodeCtx, isWrite, outside, opts.outsideSecondLook, opts.outsideSecondLookEval, subKind, viewTag, streamFn, streamResidentFn, hydrateOne)
}

func tryMySQLShapeBucketRAM(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	req mysql.Request,
	liveSQL string,
	liveParams int,
	liveReadsAttributes bool,
	decodeCtx *wire.DecodeContext,
	noiseEngine *mocknoise.Engine,
	userBodyNoise map[string][]string,
	opts matchOptions,
	outside bool,
	ramBucket []*models.Mock,
) mysqlShapeBucketResult {
	if len(ramBucket) < int(mysqlShapeBucketMinRAMBucket.Load()) {
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	if !mysqlShapeBucketCommonEligible(mockDb, req, liveReadsAttributes, noiseEngine, userBodyNoise, opts) {
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	isWrite := mysqlCommandIsWrite(req, decodeCtx)
	subKind := uint8(2)
	viewTag := "out|ram"
	if !outside {
		subKind = 3
		if opts.openTestName != "" {
			viewTag = "open|ram|t=" + opts.openTestName
		} else {
			viewTag = "open|ram"
		}
	} else if outRev, okRev := integrations.OutsidePoolRevision(mockDb, models.MySQL); okRev {
		viewTag = fmt.Sprintf("out|ram|r=%d", outRev)
	}
	var byName map[string]*models.Mock
	ensureByName := func() map[string]*models.Mock {
		if byName != nil {
			return byName
		}
		byName = make(map[string]*models.Mock, len(ramBucket))
		for _, m := range ramBucket {
			if m != nil && m.Name != "" {
				if _, exists := byName[m.Name]; !exists {
					byName[m.Name] = m
				}
			}
		}
		return byName
	}
	streamFn := func(_ context.Context, shapeKey string, hasRedaction bool, visit func(m *models.Mock) bool) error {
		for _, m := range ramBucket {
			if m == nil {
				continue
			}
			if rk, ok := mysqlShapeBucketKeyForRec(m, hasRedaction); ok && rk == shapeKey {
				if !visit(m) {
					return nil
				}
			}
		}
		return nil
	}
	hydrateOne := func(name string) *models.Mock {
		return ensureByName()[name]
	}
	return mysqlRunShapeBucketQuery(ctx, logger, mockDb, gate, req, liveSQL, liveParams, decodeCtx, isWrite, outside, opts.outsideSecondLook, opts.outsideSecondLookEval, subKind, viewTag, streamFn, nil, hydrateOne)
}
