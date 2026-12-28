package replayer

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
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
	shapeNoise map[string][]string
}

func mysqlSlotNoiseKeyPrefixMatches(key, prefix string) bool {
	rest, ok := strings.CutPrefix(key, prefix)
	if !ok || rest == "" {
		return false
	}
	if dot := strings.IndexByte(rest, '.'); dot >= 0 {
		return dot > 0 && mysqlAllDigitsASCII(rest[:dot])
	}
	return mysqlAllDigitsASCII(rest)
}

func mysqlIsValidReqBodyNoiseSlotKey(key string, isExec bool) bool {
	if !isExec {
		return mysqlSlotNoiseKeyPrefixMatches(key, "body.query.literals.") ||
			mysqlSlotNoiseKeyPrefixMatches(key, "query.literals.")
	}
	if mysqlSlotNoiseKeyPrefixMatches(key, "body.params.") ||
		mysqlSlotNoiseKeyPrefixMatches(key, "params.") {
		return true
	}
	if rest, ok := strings.CutPrefix(key, "body.parameters."); ok {
		if dot := strings.IndexByte(rest, '.'); dot > 0 && mysqlAllDigitsASCII(rest[:dot]) {
			tail := rest[dot+1:]
			return tail == "value" || strings.HasPrefix(tail, "value.")
		}
	}
	if rest, ok := strings.CutPrefix(key, "parameters."); ok {
		if dot := strings.IndexByte(rest, '.'); dot > 0 && mysqlAllDigitsASCII(rest[:dot]) {
			tail := rest[dot+1:]
			return tail == "value" || strings.HasPrefix(tail, "value.")
		}
	}
	return false
}

func mysqlShapeNoiseHasWholeQueryKey(shapeNoise map[string][]string, isExec bool) bool {
	for k := range shapeNoise {
		if !mysqlIsValidReqBodyNoiseSlotKey(k, isExec) {
			return true
		}
	}
	return false
}

func mysqlShapeNoiseCoversSlot(shapeNoise map[string][]string, isQuery bool, slotIdx int) bool {
	if len(shapeNoise) == 0 || slotIdx < 0 {
		return false
	}
	idx := strconv.Itoa(slotIdx)
	if isQuery {
		p1 := "body.query.literals." + idx
		p2 := "query.literals." + idx
		for k := range shapeNoise {
			if k == p1 || strings.HasPrefix(k, p1+".") || k == p2 || strings.HasPrefix(k, p2+".") {
				return true
			}
		}
		return false
	}
	p1 := "body.params." + idx
	p2 := "params." + idx
	p3 := "body.parameters." + idx + ".value"
	p4 := "parameters." + idx + ".value"
	for k := range shapeNoise {
		if k == p1 || strings.HasPrefix(k, p1+".") ||
			k == p2 || strings.HasPrefix(k, p2+".") ||
			k == p3 || strings.HasPrefix(k, p3+".") ||
			k == p4 || strings.HasPrefix(k, p4+".") {
			return true
		}
	}
	return false
}

func mysqlMockHasNonDateReqNoise(m *models.Mock, isQuery bool, liveSlots []integrations.ShapeBucketSlot) bool {
	if m == nil {
		return false
	}
	if len(m.Spec.ReqBodyNoise) > 0 {
		if mysqlShapeNoiseHasWholeQueryKey(m.Spec.ReqBodyNoise, !isQuery) {
			return true
		}
		for p, sl := range liveSlots {
			if sl.Class == integrations.ShapeBucketSlotDate {
				continue
			}
			if mysqlShapeNoiseCoversSlot(m.Spec.ReqBodyNoise, isQuery, p) {
				return true
			}
		}
	}
	if len(m.Noise) > 0 {
		noiseMap := make(map[string][]string, len(m.Noise))
		for _, n := range m.Noise {
			ln := strings.ToLower(strings.TrimSpace(n))
			if ln == "" {
				continue
			}
			if ln == "body" || ln == "query" || ln == "body.query" || ln == "request.body" {
				return true
			}
			noiseMap[ln] = nil
		}
		for p, sl := range liveSlots {
			if sl.Class == integrations.ShapeBucketSlotDate {
				continue
			}
			if mysqlShapeNoiseCoversSlot(noiseMap, isQuery, p) {
				return true
			}
		}
	}
	return false
}

func mysqlMockBelongsToOtherTest(
	m *models.Mock,
	outside bool,
	sched *models.WindowSchedule,
	hasOpenWin bool,
	openWin models.TestWindow,
) bool {
	if m == nil || sched == nil {
		return false
	}
	if m.TestModeInfo.Lifetime == models.LifetimeSession || m.TestModeInfo.Lifetime == models.LifetimeConnection {
		return false
	}
	at := models.PlaceOf(m)
	if at.IsZero() || !sched.Contains(at) {
		return false
	}
	if outside {
		return true
	}
	if hasOpenWin {
		return at.Before(openWin.Start) || at.After(openWin.End)
	}
	return false
}

func mysqlMockBelongsToOtherTestForDB(mockDb integrations.MockMemDb, m *models.Mock, outside bool) bool {
	if mockDb == nil || m == nil {
		return false
	}
	curPause, sched, hasCurPause := integrations.CurrentPauseIndex(mockDb)
	if sched == nil {
		return false
	}
	var openWin models.TestWindow
	hasOpenWin := !outside && hasCurPause && curPause >= 0 && curPause < sched.Len()
	if hasOpenWin {
		openWin = sched.Window(curPause)
	}
	return mysqlMockBelongsToOtherTest(m, outside, sched, hasOpenWin, openWin)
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
		id := sqlStatementIdentity(liveSQL)
		if id == "" {
			id = fastSQLStatementIdentity(liveSQL)
		}
		if maskSQLLiterals(id) != id {
			shape := extractQueryShape(id)
			if shape == nil || !shape.ok {
				return "", false
			}
			return "e:" + foldKey(shape.template) + "#" + strconv.Itoa(paramCount) + ":" + strconv.Itoa(len(shape.literals)) + suffix, true
		}
		return "e:" + foldKey(id) + "#" + strconv.Itoa(paramCount) + suffix, true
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
	// Calendar-unit integers (YEAR/MONTH/DAY/QUARTER/WEEK/weekday predicates)
	// stay ShapeBucketSlotPlain so ShapeBucketIndex marks them posUnsafe via
	// SafeDifferentBucketKey while keeping posPreferNumber hashes on reads
	// (exact value tried first) and posExactOnly hashes on writes (absent
	// weekday writes refused in O(1) via ProbeSlotValuePresence).
	// English weekday names on reads stay Unsafe; writes stay Plain.
	if !isWrite && isMySQLWeekdayName(trimmed) {
		slot.Class = integrations.ShapeBucketSlotUnsafe
		return slot
	}
	// Data-bearing writes (LastInsertID > 0) allow differing non-row-key
	// plain ints in outside_pause_guard (e.g. qty/counter/code/id); keep
	// 12-char hex identifiers, order-N IDs, and non-int scalars indexed so
	// never-recorded data-bearing ID writes refuse in O(log N) in both gap
	// and open states. Only checked on recordings (!isLive) so plain-OK writes
	// remain SAFE on the live side.
	if !isLive && isWrite && answerHasData && isMySQLPlainNonDateInt(trimmed) &&
		len(trimmed) < 12 &&
		((!scope.inOpenTest && (isInsert || role != mysqlSlotRoleRowKey)) ||
			(scope.inOpenTest && role != mysqlSlotRoleRowKey)) {
		slot.Class = integrations.ShapeBucketSlotUnsafe
		return slot
	}
	// Bare-OK heartbeat / lock-renewal writes whose non-row-key column is
	// admitted by the shared lock-owner admit list (e.g. SET locked_by=...)
	// must stay Unsafe so the index does not fast-reject a new pod/container
	// name before the sliding window checks the admit list on the real pair.
	if isWrite && !answerHasData && !hasUUIDSlot && colName != "" && role != mysqlSlotRoleRowKey {
		tbl := mysqlSQLPrimaryTableName(sqlText)
		qField := mysqlQualifyTableCol(tbl, colName)
		if dynamicval.AdmitBareReceiptWriteDiffWithOptions(qField, "pod-5c8d7f9b4-m7n2p", "pod-7d9f6c5b8-x2k4q", dynamicval.Options{FieldName: qField}) {
			slot.Class = integrations.ShapeBucketSlotUnsafe
			return slot
		}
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
	// clock slot) is allowed once at app start. Never apply to lock/job
	// identity columns (e.g. shedlock WHERE name = 'job9'): another lock name
	// must be refused in every state including app start.
	if scope.atAppStart && !scope.inOpenTest && isWrite && !isInsert && hasRowKey && hasClockSlot && role == mysqlSlotRoleRowKey &&
		isMySQLWorkerIdentityColName(colName) {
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

	// For reads, any individual recording carrying request-body or request-slot
	// noise stays Undecided in ShapeBucketIndex so a few noise-marked reads
	// cost only those few extra looks without disabling the index or creating
	// variable arity for the remaining unmarked cohort.
	if !isWrite && len(m.Spec.ReqBodyNoise) > 0 {
		return integrations.ShapeBucketExtracted{
			AnswerHasData: answerHasData,
			LoginHash:     loginHash,
			Flags:         flags,
			Undecided:     true,
		}
	}

	// Whole-query noise (and request-slot noise on reads) disables safe slot
	// bucketing for this individual recording only.
	for _, n := range m.Noise {
		ln := strings.ToLower(strings.TrimSpace(n))
		if ln == "body" || ln == "query" || ln == "body.query" || ln == "request.body" ||
			(!isWrite && (strings.HasPrefix(ln, "body.query.") || strings.HasPrefix(ln, "query.literals.") ||
				strings.HasPrefix(ln, "body.params.") || strings.HasPrefix(ln, "params.") ||
				strings.HasPrefix(ln, "body.parameters.") || strings.HasPrefix(ln, "parameters."))) {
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
		markedArr := make([]bool, len(shape.literals))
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
			ownMarked := mysqlMockSlotMarkedNoiseWithVal(m, true, k, rv, rv)
			if ownMarked && (!isWrite || mysqlSlotValueIsListOrCompound(rv) || looksLikeMySQLUUID36(strings.TrimSpace(rv)) || looksLikeMySQLRawBinary16(rv)) {
				return integrations.ShapeBucketExtracted{AnswerHasData: answerHasData, LoginHash: loginHash, Flags: flags, Undecided: true}
			}
			marked := ownMarked ||
				(!integrations.IsLockNameField(colName) && !looksLikeMySQLUUID36(strings.TrimSpace(rv)) && !looksLikeMySQLRawBinary16(rv) && mysqlShapeNoiseCoversSlot(scope.shapeNoise, true, k))
			markedArr[k] = ownMarked
			echoes := false
			if isWrite && !isNulls[k] && mysqlSlotCanEchoID(rv) {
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
		slots = appendMySQLCompoundJSONUUIDSlots(slots, rawVals, isNulls, markedArr, m, isWrite, false, scope, &answerHasData, &flags)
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

		var litShape *queryShape
		var litRoles []mysqlOutsideSlotRole
		litHasRowKey, litRolesOK := false, false
		if id := sqlStatementIdentity(sqlText); id != "" && maskSQLLiterals(id) != id {
			if sh := extractQueryShape(id); sh != nil && sh.ok && len(sh.literals) > 0 {
				litShape = sh
				litRoles, litHasRowKey, litRolesOK = classifyMySQLOutsideSlotRoles(id, false)
			}
		}
		litN := 0
		if litShape != nil {
			litN = len(litShape.literals)
		}
		totalN := len(ep.Parameters) + litN
		rawVals := make([]string, totalN)
		isNulls := make([]bool, totalN)
		isTimes := make([]bool, totalN)
		for k, p := range ep.Parameters {
			rv, isN, isT, ok := mysqlExtractParamSlotRaw(p.Value)
			if !ok {
				return integrations.ShapeBucketExtracted{AnswerHasData: answerHasData, LoginHash: loginHash, Flags: flags, Undecided: true}
			}
			rawVals[k] = rv
			isNulls[k] = isN
			isTimes[k] = isT
		}
		for k := 0; k < litN; k++ {
			lit := litShape.literals[k]
			if strings.EqualFold(strings.TrimSpace(lit), "NULL") {
				isNulls[len(ep.Parameters)+k] = true
				continue
			}
			rawVals[len(ep.Parameters)+k] = unquoteSQLLiteral(lit)
		}
		hasClock, nonClockCount, hasUUID := mysqlSlotsHaveClock(rawVals, isTimes)
		hasAnchor := nonClockCount >= 2
		slots := make([]integrations.ShapeBucketSlot, totalN)
		markedArr := make([]bool, totalN)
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
			ownMarked := mysqlMockSlotMarkedNoiseWithVal(m, false, k, rv, rv)
			if ownMarked && (!isWrite || mysqlSlotValueIsListOrCompound(rv) || looksLikeMySQLUUID36(strings.TrimSpace(rv)) || looksLikeMySQLRawBinary16(rv)) {
				return integrations.ShapeBucketExtracted{AnswerHasData: answerHasData, LoginHash: loginHash, Flags: flags, Undecided: true}
			}
			marked := ownMarked ||
				(!integrations.IsLockNameField(colName) && !looksLikeMySQLUUID36(strings.TrimSpace(rv)) && !looksLikeMySQLRawBinary16(rv) && mysqlShapeNoiseCoversSlot(scope.shapeNoise, false, k))
			markedArr[k] = ownMarked
			echoes := false
			if isWrite && !isNulls[k] && mysqlSlotCanEchoID(rv) {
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
		for k := 0; k < litN; k++ {
			colName := ""
			if k < len(fnames.litCols) {
				colName = fnames.litCols[k]
			}
			role := mysqlSlotRoleUnknown
			if litRolesOK && k < len(litRoles) {
				role = litRoles[k]
			}
			idxPos := len(ep.Parameters) + k
			rv := rawVals[idxPos]
			ownMarked := mysqlMockSlotMarkedNoiseWithVal(m, true, k, rv, rv)
			if ownMarked && (!isWrite || mysqlSlotValueIsListOrCompound(rv) || looksLikeMySQLUUID36(strings.TrimSpace(rv)) || looksLikeMySQLRawBinary16(rv)) {
				return integrations.ShapeBucketExtracted{AnswerHasData: answerHasData, LoginHash: loginHash, Flags: flags, Undecided: true}
			}
			marked := ownMarked ||
				(!integrations.IsLockNameField(colName) && !looksLikeMySQLUUID36(strings.TrimSpace(rv)) && !looksLikeMySQLRawBinary16(rv) && mysqlShapeNoiseCoversSlot(scope.shapeNoise, true, k))
			markedArr[idxPos] = ownMarked
			slots[idxPos] = classifyMySQLShapeBucketSlot(
				sqlText, false, k, colName, role, litHasRowKey,
				isWrite, isInsert, hasClock, hasAnchor, hasUUID,
				false, answerHasData, false, marked, isNulls[idxPos], false, rv, scope,
			)
		}
		slots = appendMySQLCompoundJSONUUIDSlots(slots, rawVals, isNulls, markedArr, m, isWrite, false, scope, &answerHasData, &flags)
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
			marked := !integrations.IsLockNameField(colName) && !looksLikeMySQLUUID36(strings.TrimSpace(rawVals[k])) && !looksLikeMySQLRawBinary16(rawVals[k]) && mysqlShapeNoiseCoversSlot(scope.shapeNoise, true, k)
			// On the live side (isLive=true), we don't yet know whether recorded
			// answers carry data; keep UUID as ShapeBucketSlotUUID and plain
			// integers as ShapeBucketSlotPlain so idx.posUnsafe (built from the
			// recordings) decides safety per position.
			slots[k] = classifyMySQLShapeBucketSlot(
				sqlText, false, k, colName, role, hasRowKey,
				isWrite, isInsert, hasClock, hasAnchor, hasUUID,
				true, false, false, marked, isNulls[k], false, rawVals[k], scope,
			)
		}
		slots = appendMySQLCompoundJSONUUIDSlots(slots, rawVals, isNulls, nil, nil, isWrite, true, scope, nil, nil)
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

		var litShape *queryShape
		var litRoles []mysqlOutsideSlotRole
		litHasRowKey, litRolesOK := false, false
		if id := sqlStatementIdentity(liveSQL); id != "" && maskSQLLiterals(id) != id {
			if sh := extractQueryShape(id); sh != nil && sh.ok && len(sh.literals) > 0 {
				litShape = sh
				litRoles, litHasRowKey, litRolesOK = classifyMySQLOutsideSlotRoles(id, false)
			}
		}
		litN := 0
		if litShape != nil {
			litN = len(litShape.literals)
		}
		totalN := n + litN
		rawVals := make([]string, totalN)
		isNulls := make([]bool, totalN)
		isTimes := make([]bool, totalN)
		for k := 0; k < n; k++ {
			rv, isN, isT, ok := mysqlExtractParamSlotRaw(ep.Parameters[k].Value)
			if !ok {
				return nil, 0, false
			}
			rawVals[k] = rv
			isNulls[k] = isN
			isTimes[k] = isT
		}
		for k := 0; k < litN; k++ {
			lit := litShape.literals[k]
			if strings.EqualFold(strings.TrimSpace(lit), "NULL") {
				isNulls[n+k] = true
				continue
			}
			rawVals[n+k] = unquoteSQLLiteral(lit)
		}
		hasClock, nonClockCount, hasUUID := mysqlSlotsHaveClock(rawVals, isTimes)
		hasAnchor := nonClockCount >= 2
		slots := make([]integrations.ShapeBucketSlot, totalN)
		for k := 0; k < n; k++ {
			colName := ""
			if k < len(fnames.paramCols) {
				colName = fnames.paramCols[k]
			}
			role := mysqlSlotRoleUnknown
			if rolesOK && k < len(roles) {
				role = roles[k]
			}
			marked := !integrations.IsLockNameField(colName) && !looksLikeMySQLUUID36(strings.TrimSpace(rawVals[k])) && !looksLikeMySQLRawBinary16(rawVals[k]) && mysqlShapeNoiseCoversSlot(scope.shapeNoise, false, k)
			slots[k] = classifyMySQLShapeBucketSlot(
				liveSQL, true, k, colName, role, hasRowKey,
				isWrite, isInsert, hasClock, hasAnchor, hasUUID,
				true, false, false, marked, isNulls[k], isTimes[k], rawVals[k], scope,
			)
		}
		for k := 0; k < litN; k++ {
			colName := ""
			if k < len(fnames.litCols) {
				colName = fnames.litCols[k]
			}
			role := mysqlSlotRoleUnknown
			if litRolesOK && k < len(litRoles) {
				role = litRoles[k]
			}
			idxPos := n + k
			marked := !integrations.IsLockNameField(colName) && !looksLikeMySQLUUID36(strings.TrimSpace(rawVals[idxPos])) && !looksLikeMySQLRawBinary16(rawVals[idxPos]) && mysqlShapeNoiseCoversSlot(scope.shapeNoise, true, k)
			slots[idxPos] = classifyMySQLShapeBucketSlot(
				liveSQL, false, k, colName, role, litHasRowKey,
				isWrite, isInsert, hasClock, hasAnchor, hasUUID,
				true, false, false, marked, isNulls[idxPos], false, rawVals[idxPos], scope,
			)
		}
		slots = appendMySQLCompoundJSONUUIDSlots(slots, rawVals, isNulls, nil, nil, isWrite, true, scope, nil, nil)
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

func loadMySQLShapeBucketIndex(ctx context.Context, db integrations.MockMemDb, cfg integrations.ShapeBucketConfig) (*integrations.ShapeBucketIndex, bool) {
	if db == nil || !integrations.ExactMatching(db) || integrations.MockReplaySession(db) || integrations.OwnRepeat(db) {
		return nil, false
	}
	idx, _, err := integrations.GetOrBuildShapeBucketIndex(ctx, db, cfg)
	if err != nil || idx == nil || !idx.Complete || idx.Truncated || idx.NumRecs <= 256 {
		return nil, false
	}
	return idx, true
}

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
		id := sqlStatementIdentity(q)
		if id == "" {
			id = fastSQLStatementIdentity(q)
		}
		if maskSQLLiterals(id) != id {
			shape := extractQueryShape(id)
			if shape == nil || !shape.ok {
				return "", false
			}
			return "e:" + foldKey(shape.template) + "#" + strconv.Itoa(len(ep.Parameters)) + ":" + strconv.Itoa(len(shape.literals)) + suffix, true
		}
		return "e:" + foldKey(id) + "#" + strconv.Itoa(len(ep.Parameters)) + suffix, true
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
	openTestName string,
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
	// Check per-shape learned request-body noise for writes. For reads, any
	// individual noise-marked recording is kept as Undecided inside
	// ShapeBucketIndex so a few noise-marked reads cost only those few extra
	// looks instead of forcing every caller onto the slow path.
	var shapeNoise map[string][]string
	if isWrite {
		if req.Header.Type == comQuery {
			if id := sqlStatementIdentity(liveSQL); id != "" {
				shapeNoise = lookupMySQLShapeReqBodyNoise(mockDb, comQuery, maskSQLLiterals(id), nil)
				if len(shapeNoise) > 0 && mysqlShapeNoiseHasWholeQueryKey(shapeNoise, false) {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
				}
			}
		} else if liveSQL != "" {
			shapeNoise = lookupMySQLShapeReqBodyNoise(mockDb, comStmtExecute, foldKey(liveSQL), nil)
			if len(shapeNoise) > 0 && mysqlShapeNoiseHasWholeQueryKey(shapeNoise, true) {
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
			}
		}
	}

	atAppStart := (outside && isMySQLAtAppStart(mockDb)) ||
		isMySQLBeforeFirstTest(mockDb, openTestName)
	scope := mysqlShapeBucketScope{
		inOpenTest: !outside,
		atAppStart: atAppStart,
		shapeNoise: shapeNoise,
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
	var isHidden func(m *models.Mock) bool
	if outside && !atAppStart {
		rootDb := unwrapMySQLRootMockDb(mockDb)
		if rootDb == nil {
			rootDb = mockDb
		}
		sched := integrations.RecordedWindowScheduleOf(rootDb)
		isHidden = func(m *models.Mock) bool {
			if m == nil {
				return true
			}
			if m.TestModeInfo.Lifetime == models.LifetimeSession || m.TestModeInfo.Lifetime == models.LifetimeConnection {
				return false
			}
			at := models.PlaceOf(m)
			return (sched != nil && !at.IsZero() && sched.Contains(at)) ||
				(sched == nil && m.TestModeInfo.Lifetime == models.LifetimePerTest)
		}
	}
	idx, okIdx := loadMySQLShapeBucketIndex(ctx, mockDb, integrations.ShapeBucketConfig{
		Kind:           models.MySQL,
		SubKind:        subKind,
		IsWrite:        isWrite,
		UUIDSafeInView: !atAppStart,
		Shape:          shapeKey,
		ViewTag:        tag,
		Stream: func(bctx context.Context, visit func(m *models.Mock) bool) error {
			return streamFn(bctx, shapeKey, hasRedaction, visit)
		},
		StreamResident: residentStream,
		IsHidden:       isHidden,
		Extract: func(m *models.Mock) integrations.ShapeBucketExtracted {
			return extractMySQLShapeBucketRec(m, scope)
		},
	})
	if !okIdx {
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}

	now := integrations.AppClockNow(mockDb, time.Now())
	curPause, sched, hasCurPause := integrations.CurrentPauseIndex(mockDb)
	var openWin models.TestWindow
	hasOpenWin := !outside && hasCurPause && sched != nil && curPause >= 0 && curPause < sched.Len()
	if hasOpenWin {
		openWin = sched.Window(curPause)
	}
	appZone := integrations.AppZoneOf(ctx)
	baseOpts := dynamicval.Options{
		Now:     now,
		AppZone: appZone,
	}

	isLockTable := isMySQLLockTableSQL(liveSQL)
	refuseUnclearMode := integrations.ShapeBucketRefuseUnclearAlways
	if atAppStart && (!isWrite || !isLockTable) {
		refuseUnclearMode = integrations.ShapeBucketRefuseUnclearOnlyWithChangedDate
	} else if atAppStart && isWrite {
		// Allow renamed-worker heartbeats at app start, but keep strict refusal
		// on non-worker lock identity updates (e.g. shedlock WHERE name = 'job9').
		hasWorkerRowKey := false
		if liveSQL != "" {
			lf := extractSQLValueFieldNames(liveSQL)
			lroles, _, lrolesOK := classifyMySQLOutsideSlotRoles(liveSQL, req.Header != nil && req.Header.Type == comStmtExecute)
			cols := lf.litCols
			if req.Header != nil && req.Header.Type == comStmtExecute {
				cols = lf.paramCols
			}
			if lrolesOK {
				for idx, r := range lroles {
					if r == mysqlSlotRoleRowKey && idx < len(cols) && isMySQLWorkerIdentityColName(cols[idx]) {
						hasWorkerRowKey = true
						break
					}
				}
			}
		}
		if hasWorkerRowKey {
			refuseUnclearMode = integrations.ShapeBucketRefuseUnclearOnlyWithChangedDate
		}
	}
	qOpts := integrations.ShapeBucketQueryOpts{
		Now:               now,
		AppZone:           appZone,
		LoginHash:         loginHash,
		CurPause:          curPause,
		HasCurPause:       hasCurPause,
		ExcludeOutside:    false,
		BeforeFirstTest:   atAppStart,
		RefuseUnclear:     refuseUnclearMode,
		RefuseUnknownUUID: isWrite && !outside,
		BaseDynamicOpts:   baseOpts,
	}
	res := idx.Query(liveSlots, qOpts)
	if res.NeverRecorded && !isWrite && mysqlLiveHasCalendarSlot(req, liveSQL, liveParams, liveSlots) {
		// Calendar-unit integers (day_of_week/month/hour) stay Plain so exact
		// values narrow on Look 1, but a moved-clock value absent from the
		// recordings (e.g. day_of_week 7 -> 1) must not be refused by
		// RefuseUnclear before tryGiant checks clock-fit. Update qOpts itself
		// so giant-bucket ClaimNextOrderedDetailed uses the same mode.
		qOpts.RefuseUnclear = integrations.ShapeBucketRefuseUnclearOff
		res = idx.Query(liveSlots, qOpts)
	}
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
	const mysqlBigShapeWindowCap = 64
	bigShapeNoWalk := !atAppStart && idx.NumRecs > mysqlBigShapeNoWalkMin && hydrateOne != nil
	if res.UseSlowPath {
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	if res.NeverRecorded {
		if atAppStart && (!isWrite || !isLockTable) {
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
		}
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketNeverRecorded}
	}
	if hydrateOne == nil {
		// Probe-only mode (NeverRecorded pre-check): do not hydrate or claim.
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	if !res.GiantBucket && len(res.Candidates) > 0 {
		isQueryReq := req.Header != nil && req.Header.Type == comQuery
		if isWrite {
			// Partition unmarked exact-slot matches from non-date noise-marked
			// undecided candidates so a marked recording never hijacks a write
			// whose ID is recorded elsewhere in the set, and never lets a
			// marked recording of another test answer while a test is open.
			candList := make([]uint32, 0, len(res.Candidates))
			unmarkedWriteCands := make([]uint32, 0, len(res.Candidates))
			hasMarkedWriteCand := false
			for _, recIdx := range res.Candidates {
				name := idx.RecName(recIdx)
				if name == "" {
					continue
				}
				m := hydrateOne(name)
				if m == nil {
					continue
				}
				if (len(m.Spec.ReqBodyNoise) > 0 || len(m.Noise) > 0) &&
					mysqlMockBelongsToOtherTest(m, outside, sched, hasOpenWin, openWin) {
					continue
				}
				candList = append(candList, recIdx)
				if mysqlMockHasNonDateReqNoise(m, isQueryReq, liveSlots) {
					hasMarkedWriteCand = true
				} else {
					unmarkedWriteCands = append(unmarkedWriteCands, recIdx)
				}
			}
			if len(candList) == 0 {
				if !atAppStart {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
				}
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
			}
			if hasMarkedWriteCand && len(unmarkedWriteCands) > 0 {
				candList = unmarkedWriteCands
			}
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
					if liveSQL != "" {
						recID := sqlStatementIdentity(recReq.StoredQuery())
						if recID == "" || recID != sqlStatementIdentity(liveSQL) {
							return false
						}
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
			skippedLaterPause := 0
			sawCandidate := false
			var otherPauseExact []uint32
			for _, recIdx := range candList {
				meta, okMeta := idx.RecMeta(recIdx)
				if hasCurPause && okMeta && meta.PauseIdx >= 0 {
					if outside && int(meta.PauseIdx) != curPause {
						if len(otherPauseExact) < mysqlBigShapeWindowCap {
							otherPauseExact = append(otherPauseExact, recIdx)
						}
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
				sawCandidate = true
				if outside && mysqlOutsideWriteBelongsToAnyTest(mockDb, m) {
					continue
				}
				if isExactWrite(m) {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketNarrowed, candidates: []*models.Mock{m}}
				}
				cands := []*models.Mock{m}
				if idx.NumRecs >= 2 {
					maxPeerProbe := idx.NumRecs
					if maxPeerProbe > mysqlBigShapeWindowCap {
						maxPeerProbe = mysqlBigShapeWindowCap
					}
					for offset := 1; offset < maxPeerProbe && len(cands) < 2; offset++ {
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
						if peer := hydrateOne(idx.RecName(peerIdx)); peer != nil && !(outside && mysqlOutsideWriteBelongsToAnyTest(mockDb, peer)) {
							cands = append(cands, peer)
						}
					}
				}
				var pm *models.Mock
				if outside {
					pm, _ = pickMySQLOutsideChangedWriteMockWithPause(
						ctx, mockDb, gate, cands, liveSQL, req, liveParams, decodeCtx, outsideSecondLookEval,
					)
				} else {
					pm, _ = decideMySQLOutsidePauseMock(
						ctx, mockDb, gate, cands, liveSQL, req, liveParams, decodeCtx, true, true, outsideSecondLookEval,
					)
				}
				if pm != nil {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketServed, served: pm}
				}
			}
			for _, recIdx := range otherPauseExact {
				name := idx.RecName(recIdx)
				if name == "" || (idx.AllAnswersHaveData && isSpent(name)) {
					continue
				}
				m := hydrateOne(name)
				if m == nil || (outside && mysqlOutsideWriteBelongsToAnyTest(mockDb, m)) {
					continue
				}
				if isExactWrite(m) {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketNarrowed, candidates: []*models.Mock{m}}
				}
			}
			if !outside && hasCurPause && skippedLaterPause > 0 && !sawCandidate {
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
			}
			if !atAppStart && (sawCandidate || bigShapeNoWalk) {
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
			}
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
		}
		out := make([]*models.Mock, 0, len(res.Candidates))
		var unmarkedOut []*models.Mock
		hasMarkedNonDate := false
		for _, recIdx := range res.Candidates {
			name := idx.RecName(recIdx)
			if name == "" {
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
			}
			m := hydrateOne(name)
			if m == nil {
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
			}
			// With a test open (or outside), a noise-marked recording belonging
			// to another test window never answers anything.
			if (len(m.Spec.ReqBodyNoise) > 0 || len(m.Noise) > 0) &&
				mysqlMockBelongsToOtherTest(m, outside, sched, hasOpenWin, openWin) {
				continue
			}
			out = append(out, m)
			if mysqlMockHasNonDateReqNoise(m, isQueryReq, liveSlots) {
				hasMarkedNonDate = true
			} else {
				unmarkedOut = append(unmarkedOut, m)
			}
		}
		if len(out) == 0 {
			if !atAppStart {
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
			}
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
		}
		// A noise mark on a non-date/ID slot lets a marked recording answer a
		// never-recorded ID, never an ID recorded elsewhere in the set. When
		// exact-slot unmarked candidates exist, drop non-date-marked peers so
		// the recorded ID gets its own row or is refused as without marks.
		if hasMarkedNonDate && len(unmarkedOut) > 0 {
			out = unmarkedOut
		}
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketNarrowed, candidates: out}
	}
	if res.GiantBucket {
		var calReadSlots []int
		var compoundSlots []int
		hasCalWeekdayNameSlot := false
		for p, sl := range liveSlots {
			if idx.PosDroppedForSize(p) {
				if !isWrite {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
				}
				continue
			}
			if sl.Class == integrations.ShapeBucketSlotUnsafe || idx.PosUnsafe(p) {
				if mysqlSlotValueIsListOrCompound(strings.TrimSpace(sl.Value)) {
					compoundSlots = append(compoundSlots, p)
					continue
				}
				if !isWrite {
					if !mysqlGiantReadSlotIsCalendarOrBootUUID(req, liveSQL, liveParams, p, sl, atAppStart) {
						return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
					}
					if mysqlGiantReadSlotIsCalendar(req, liveSQL, liveParams, p, sl) {
						calReadSlots = append(calReadSlots, p)
						if isMySQLWeekdayName(strings.TrimSpace(sl.Value)) {
							hasCalWeekdayNameSlot = true
						}
					}
				}
			}
		}
		if !isWrite && len(compoundSlots) > 0 {
			if atAppStart || !bigShapeNoWalk || !idx.Complete || idx.Truncated || streamFn == nil {
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
			}
			return mysqlRunCompoundJSONBatchedFallback(
				ctx, mockDb, idx, shapeKey, tag, now, appZone, false, outside,
				scope, liveSlots, compoundSlots, streamFn, isHidden, hasRedaction, hydrateOne,
			)
		}
		if isWrite && idx.AllAnswersHaveData && len(compoundSlots) > 0 && !atAppStart && bigShapeNoWalk && idx.Complete && !idx.Truncated && streamFn != nil {
			bfRes := mysqlRunCompoundJSONBatchedFallback(
				ctx, mockDb, idx, shapeKey, tag, now, appZone, true, outside,
				scope, liveSlots, compoundSlots, streamFn, isHidden, hasRedaction, hydrateOne,
			)
			switch bfRes.outcome {
			case mysqlShapeBucketNarrowed, mysqlShapeBucketSlowPath:
				return bfRes
			case mysqlShapeBucketRefused:
				if !outside || idx.AllEchoID {
					return bfRes
				}
			}
		}
		if isWrite && !atAppStart && bigShapeNoWalk {
			// Writes with a new weekday (number or English weekday name,
			// fitting or misfitting) are always refused by dynamicval. Check
			// ProbeSlotValuePresence in O(1) before scanning the giant bucket.
			if pres := idx.ProbeSlotValuePresence(liveSlots, qOpts); pres.Usable {
				for p, st := range pres.States {
					if st == integrations.ShapeBucketSlotPresenceAbsent && p < len(liveSlots) &&
						mysqlWriteSlotIsHardRefusalWeekday(liveSlots[p]) {
						return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
					}
				}
			}
		}
		if isWrite && !atAppStart && !now.IsZero() && bigShapeNoWalk {
			// When a live write carries a calendar-only date more than 400 days
			// from now (far outside any clock shift or fixed-offset date window)
			// and the complete index proves zero recordings exist within +/-1 day,
			// refuse directly without loading recordings.
			const farCalendarCutoff = 400 * 24 * time.Hour
			for slotPos, sl := range liveSlots {
				if sl.IsNullOrAbsent || sl.Class != integrations.ShapeBucketSlotDate {
					continue
				}
				lt, okDate := parseMySQLCalendarDate(sl.Value)
				if !okDate {
					continue
				}
				dNow := lt.Sub(now)
				if dNow < 0 {
					dNow = -dNow
				}
				if dNow <= farCalendarCutoff {
					continue
				}
				lDay := int32(lt.UTC().Unix() / 86400)
				if hits, complete := idx.ProbeDateDayRangeComplete(slotPos, lDay-1, lDay+1); complete && len(hits) == 0 {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
				}
			}
		}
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
		var seenCalWeekdayNames map[string]struct{}
		skippedLaterPause := 0
		sawCandidate := false
		allowAnyPause := false
		maxLooks := 0
		if bigShapeNoWalk {
			maxLooks = mysqlBigShapeWindowCap
		}
		tryGiant := func(recIdx uint32, name string, meta integrations.ShapeBucketRecMeta) (integrations.ShapeBucketClaimStatus, error) {
			if !allowAnyPause && hasCurPause && meta.PauseIdx >= 0 {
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
			if !allowAnyPause && !outside && hasCurPause && int(meta.PauseIdx) == curPause+1 {
				at := models.PlaceOf(m)
				if !hasOpenWin || openWin.Start.IsZero() || openWin.End.IsZero() || at.IsZero() || at.Before(openWin.Start) || at.After(openWin.End) {
					skippedLaterPause++
					return integrations.ShapeBucketClaimSkipCaller, nil
				}
			}
			sawCandidate = true
			if !isWrite {
				if len(calReadSlots) > 0 {
					recEx := extractMySQLShapeBucketRec(m, scope)
					if !mysqlGiantReadCalendarSlotsFit(recEx.Slots, liveSlots, calReadSlots, m, baseOpts, &seenCalWeekdayNames) {
						return integrations.ShapeBucketClaimSkipCaller, nil
					}
				}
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
				maxPeerProbe := idx.NumRecs
				if maxPeerProbe > mysqlBigShapeWindowCap {
					maxPeerProbe = mysqlBigShapeWindowCap
				}
				for offset := 1; offset < maxPeerProbe && len(cands) < 2; offset++ {
					peerIdx := uint32((int(recIdx) + offset) % idx.NumRecs)
					if pMeta, okP := idx.RecMeta(peerIdx); okP {
						if pMeta.LoginHash != meta.LoginHash {
							continue
						}
						if !allowAnyPause && hasCurPause && pMeta.PauseIdx >= 0 {
							if outside && int(pMeta.PauseIdx) != curPause {
								continue
							}
							if !outside && int(pMeta.PauseIdx) > curPause+1 {
								continue
							}
						}
					}
					if peer := hydrateOne(idx.RecName(peerIdx)); peer != nil && !(outside && mysqlOutsideWriteBelongsToAnyTest(mockDb, peer)) {
						cands = append(cands, peer)
					}
				}
			}
			var pm *models.Mock
			if outside {
				pm, _ = pickMySQLOutsideChangedWriteMockWithPause(
					ctx, mockDb, gate, cands, liveSQL, req, liveParams, decodeCtx, outsideSecondLookEval,
				)
			} else {
				pm, _ = decideMySQLOutsidePauseMock(
					ctx, mockDb, gate, cands, liveSQL, req, liveParams, decodeCtx, true, true, outsideSecondLookEval,
				)
			}
			if pm != nil {
				served = pm
				return integrations.ShapeBucketClaimWon, nil
			}
			return integrations.ShapeBucketClaimSkipCaller, nil
		}
		firstQOpts := qOpts
		if outside && hasCurPause {
			firstQOpts.PresentPauseOnly = true
		}
		wrapQOpts := qOpts
		wrapQOpts.PresentPauseOnly = false
		var (
			claimRes integrations.ShapeBucketClaimResult
			claimErr error
		)
		if !isWrite {
			claimRes, claimErr = idx.ClaimNextOrderedDetailed(
				ctx,
				res.BucketSig,
				liveSlots,
				firstQOpts,
				integrations.ShapeBucketClaimOpts{RepeatableRead: true, MaxLooks: maxLooks},
				isSpent,
				tryGiant,
			)
			if !claimRes.Won && claimErr == nil && picked == nil &&
				(claimRes.Outcome == integrations.ShapeBucketClaimOutcomeAllSpent ||
					claimRes.Outcome == integrations.ShapeBucketClaimOutcomeNoCandidates ||
					claimRes.Outcome == integrations.ShapeBucketClaimOutcomeSkippedAll ||
					(outside && hasCurPause && len(calReadSlots) > 0 && claimRes.Outcome == integrations.ShapeBucketClaimOutcomeWindowEnded)) {
				// Present pause has no unspent matching read left: wrap once to
				// the front in recorded order as a repeatable read.
				allowAnyPause = true
				claimRes, claimErr = idx.ClaimNextOrderedDetailed(
					ctx,
					res.BucketSig,
					liveSlots,
					wrapQOpts,
					integrations.ShapeBucketClaimOpts{RepeatableRead: true, MaxLooks: maxLooks},
					nil,
					tryGiant,
				)
			}
		} else {
			claimRes, claimErr = idx.ClaimNextOrderedDetailed(
				ctx,
				res.BucketSig,
				liveSlots,
				firstQOpts,
				integrations.ShapeBucketClaimOpts{MaxLooks: maxLooks},
				isSpent,
				tryGiant,
			)
			if !idx.AllAnswersHaveData && !claimRes.Won && claimErr == nil && served == nil &&
				(claimRes.Outcome == integrations.ShapeBucketClaimOutcomeAllSpent ||
					claimRes.Outcome == integrations.ShapeBucketClaimOutcomeNoCandidates ||
					claimRes.Outcome == integrations.ShapeBucketClaimOutcomeSkippedAll ||
					(!outside && claimRes.Outcome == integrations.ShapeBucketClaimOutcomeWindowEnded && !sawCandidate && skippedLaterPause > 0)) {
				// Present pause (or pauses <= curPause+1 in an open test) has no
				// unspent matching bare-OK writes left: wrap once to the front
				// in recorded order via non-consuming repeatable lookup so lock
				// renewals keep answering past the recorded count. In an open
				// test keep allowAnyPause=false so strictly later pauses
				// (> curPause+1) are never served.
				allowAnyPause = outside
				skippedLaterPause = 0
				claimRes, claimErr = idx.ClaimNextOrderedDetailed(
					ctx,
					res.BucketSig,
					liveSlots,
					wrapQOpts,
					integrations.ShapeBucketClaimOpts{RepeatableRead: true, MaxLooks: maxLooks},
					nil,
					tryGiant,
				)
			}
		}
		if claimErr != nil {
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
		}
		if isWrite && claimRes.Won && served != nil {
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketServed, served: served}
		}
		if !isWrite && (claimRes.Won || picked != nil) && picked != nil {
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketNarrowed, candidates: []*models.Mock{picked}}
		}
		if claimRes.Outcome == integrations.ShapeBucketClaimOutcomeWindowEnded {
			// A write whose ID lives only inside a list or JSON text must
			// never be refused at look 64: continue via the shared batched
			// fallback pass and refuse only if that pass finds nothing.
			if isWrite && len(compoundSlots) > 0 {
				if atAppStart || !bigShapeNoWalk || !idx.Complete || idx.Truncated || streamFn == nil {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
				}
				return mysqlRunCompoundJSONBatchedFallback(
					ctx, mockDb, idx, shapeKey, tag, now, appZone, true, outside,
					scope, liveSlots, compoundSlots, streamFn, isHidden, hasRedaction, hydrateOne,
				)
			}
			// For mixed English weekday names (not indexed by posPreferNumber),
			// fall back to the slow path if multiple distinct weekday names were
			// observed in the window so a later weekday block is never missed.
			if !isWrite && hasCalWeekdayNameSlot && len(seenCalWeekdayNames) >= 2 {
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
			}
			// WindowEnded is never NeverRecorded: decide immediately as 3.13.23
			// without walking the rest of the big shape.
			if bigShapeNoWalk {
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
			}
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
		}
		if isWrite && !outside && hasCurPause && skippedLaterPause > 0 && !sawCandidate && !claimRes.Won {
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

func isMySQLBeforeFirstTest(mockDb integrations.MockMemDb, openTestName string) bool {
	if mockDb == nil || openTestName != "" {
		return false
	}
	if cr := integrations.MarkCallRound(mockDb); cr.Read() {
		if cr.BeforeFirstTest() {
			return true
		}
		if cr.InTest() || cr.Test() != "" {
			return false
		}
	}
	if b, ok := mockDb.(integrations.BeforeFirstTestChecker); ok && b.BeforeFirstTest() {
		return true
	}
	if root := unwrapMySQLRootMockDb(mockDb); root != nil && root != mockDb {
		if b, ok := root.(integrations.BeforeFirstTestChecker); ok && b.BeforeFirstTest() {
			return true
		}
	}
	if !mockDb.IsTestWindowActive() {
		placer, ok := mockDb.(integrations.RunPlacer)
		if (!ok || placer == nil) && unwrapMySQLRootMockDb(mockDb) != nil {
			placer, ok = unwrapMySQLRootMockDb(mockDb).(integrations.RunPlacer)
		}
		if ok && placer != nil && placer.RunPlace().Reached == 0 {
			return true
		}
	}
	return false
}

func isMySQLWeekdayName(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday",
		"mon", "tue", "wed", "thu", "fri", "sat", "sun":
		return true
	}
	return false
}

func mysqlSlotCanEchoID(rv string) bool {
	if looksLikeMySQLUUID36(rv) || looksLikeMySQLRawBinary16(rv) {
		return true
	}
	t := strings.TrimSpace(rv)
	return len(t) >= 4 && !mysqlValueLooksLikeClockDateOrTime(t)
}

// mysqlStreamWholeRecordedSetForShape streams every non-private recording of
// shapeKey across the entire staged set using RangeAllRecordedSetByKeys (with
// RangeAllRecordedSet fallback when the key index is unavailable). Returns
// usedWhole=true when the store answered via the whole staged set. Any context
// cancellation or per-recording load error aborts the stream and is returned
// so GetOrBuildShapeBucketIndex never publishes a partial index.
func mysqlStreamWholeRecordedSetForShape(
	bctx context.Context,
	mockDb integrations.MockMemDb,
	shapeKeys []string,
	shapeKey string,
	hasRedaction bool,
	visit func(m *models.Mock) bool,
) (usedWhole bool, err error) {
	if mockDb == nil || shapeKey == "" {
		return false, nil
	}
	if bctx != nil && bctx.Err() != nil {
		return false, bctx.Err()
	}
	seen := make(map[string]struct{}, 64)
	var loadErr error
	accept := func(name string, load func() (*models.Mock, error)) bool {
		if bctx != nil && bctx.Err() != nil {
			loadErr = bctx.Err()
			return false
		}
		if name != "" {
			if _, dup := seen[name]; dup {
				return true
			}
			seen[name] = struct{}{}
		}
		m, lerr := load()
		if lerr != nil {
			loadErr = lerr
			return false
		}
		if m == nil || m.Kind != models.MySQL {
			return true
		}
		if m.TestModeInfo.Lifetime == models.LifetimePerTest &&
			!integrations.InBackground(mockDb, m.Name) &&
			!integrations.IsWorkerScopeMock(mockDb, m.Name) &&
			!integrations.IsOutsideEveryTestRecording(mockDb, m) {
			return true
		}
		if rk, ok := mysqlShapeBucketKeyForRec(m, hasRedaction); ok && rk == shapeKey {
			return visit(m)
		}
		return true
	}
	if len(shapeKeys) > 0 {
		usedIdx, rerr := integrations.RangeAllRecordedSetByKeys(mockDb, models.MySQL, shapeKeys, accept)
		if loadErr != nil {
			return false, loadErr
		}
		if rerr != nil {
			return false, rerr
		}
		if bctx != nil && bctx.Err() != nil {
			return false, bctx.Err()
		}
		if usedIdx {
			return true, nil
		}
	}
	whole, rerr := integrations.RangeAllRecordedSet(mockDb, accept)
	if loadErr != nil {
		return false, loadErr
	}
	if rerr != nil {
		return false, rerr
	}
	if bctx != nil && bctx.Err() != nil {
		return false, bctx.Err()
	}
	return whole, nil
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
	viewTag := "out|disk"
	if !outside {
		subKind = 1
		viewTag = "open|disk"
	}
	shapeKeys := mysqlShapeRecordedSetKeys(req, liveSQL, decodeCtx)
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
	streamResidentFn := func(bctx context.Context, sk string, hasRedaction bool, visit func(m *models.Mock) bool) error {
		seen := make(map[string]struct{}, len(resByName))
		for _, m := range startupTier {
			if bctx != nil && bctx.Err() != nil {
				return bctx.Err()
			}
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
			if bctx != nil && bctx.Err() != nil {
				return bctx.Err()
			}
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
		usedWhole, rerr := mysqlStreamWholeRecordedSetForShape(bctx, mockDb, shapeKeys, sk, hasRedaction, visit)
		if rerr != nil {
			return rerr
		}
		if usedWhole {
			return nil
		}
		return streamResidentFn(bctx, sk, hasRedaction, visit)
	}
	sbRes := mysqlRunShapeBucketQuery(ctx, logger, mockDb, nil, req, liveSQL, liveParams, decodeCtx, isWrite, outside, opts.openTestName, opts.outsideSecondLook, opts.outsideSecondLookEval, subKind, viewTag, streamFn, streamResidentFn, nil)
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
	viewTag := "out|disk"
	if !outside {
		subKind = 1
		viewTag = "open|disk"
	}
	shapeKeys := mysqlShapeRecordedSetKeys(req, liveSQL, decodeCtx)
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
	streamResidentFn := func(bctx context.Context, shapeKey string, hasRedaction bool, visit func(m *models.Mock) bool) error {
		seen := make(map[string]struct{}, len(resByName))
		for _, m := range startupTier {
			if bctx != nil && bctx.Err() != nil {
				return bctx.Err()
			}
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
			if bctx != nil && bctx.Err() != nil {
				return bctx.Err()
			}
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
		usedWhole, rerr := mysqlStreamWholeRecordedSetForShape(bctx, mockDb, shapeKeys, shapeKey, hasRedaction, visit)
		if rerr != nil {
			return rerr
		}
		if usedWhole {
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
	return mysqlRunShapeBucketQuery(ctx, logger, mockDb, gate, req, liveSQL, liveParams, decodeCtx, isWrite, outside, opts.openTestName, opts.outsideSecondLook, opts.outsideSecondLookEval, subKind, viewTag, streamFn, streamResidentFn, hydrateOne)
}

func mysqlGiantReadSlotIsCalendar(
	req mysql.Request,
	liveSQL string,
	liveParams int,
	slotIdx int,
	sl integrations.ShapeBucketSlot,
) bool {
	v := strings.TrimSpace(sl.Value)
	if v == "" {
		return false
	}
	if isMySQLWeekdayName(v) {
		return true
	}
	if !isMySQLPlainNonDateInt(v) {
		return false
	}
	isExec := req.Header != nil && req.Header.Type == comStmtExecute
	if !isExec {
		return mysqlPlainIntSlotMayBeCalendarUnit(liveSQL, false, slotIdx, v, v)
	}
	nParams := liveParams
	if ep, ok := req.Message.(*mysql.StmtExecutePacket); ok && ep != nil {
		if nParams < 0 || nParams > len(ep.Parameters) {
			nParams = len(ep.Parameters)
		}
	}
	if nParams >= 0 && slotIdx < nParams {
		return mysqlPlainIntSlotMayBeCalendarUnit(liveSQL, true, slotIdx, v, v)
	}
	if nParams >= 0 {
		return mysqlPlainIntSlotMayBeCalendarUnit(liveSQL, false, slotIdx-nParams, v, v)
	}
	return false
}

func mysqlGiantReadSlotIsCalendarOrBootUUID(
	req mysql.Request,
	liveSQL string,
	liveParams int,
	slotIdx int,
	sl integrations.ShapeBucketSlot,
	atAppStart bool,
) bool {
	v := strings.TrimSpace(sl.Value)
	if v == "" {
		return false
	}
	if atAppStart && (looksLikeMySQLUUID36(v) || looksLikeMySQLRawBinary16(v)) {
		return true
	}
	return mysqlGiantReadSlotIsCalendar(req, liveSQL, liveParams, slotIdx, sl)
}

func mysqlLiveHasCalendarSlot(
	req mysql.Request,
	liveSQL string,
	liveParams int,
	liveSlots []integrations.ShapeBucketSlot,
) bool {
	for p, sl := range liveSlots {
		if sl.IsNullOrAbsent || sl.Class == integrations.ShapeBucketSlotDate || sl.Class == integrations.ShapeBucketSlotUUID {
			continue
		}
		if mysqlGiantReadSlotIsCalendar(req, liveSQL, liveParams, p, sl) {
			return true
		}
	}
	return false
}

func mysqlGiantReadCalendarSlotsFit(
	recSlots []integrations.ShapeBucketSlot,
	liveSlots []integrations.ShapeBucketSlot,
	calReadSlots []int,
	m *models.Mock,
	baseOpts dynamicval.Options,
	seenWeekdayNames *map[string]struct{},
) bool {
	if len(recSlots) != len(liveSlots) {
		return false
	}
	for _, p := range calReadSlots {
		if p < 0 || p >= len(liveSlots) {
			continue
		}
		rv := strings.TrimSpace(recSlots[p].Value)
		lv := strings.TrimSpace(liveSlots[p].Value)
		if isMySQLWeekdayName(lv) && rv != "" {
			if *seenWeekdayNames == nil {
				*seenWeekdayNames = make(map[string]struct{}, 7)
			}
			(*seenWeekdayNames)[strings.ToLower(rv)] = struct{}{}
		}
		if strings.EqualFold(rv, lv) {
			continue
		}
		if rv == "" || lv == "" {
			return false
		}
		recAt := models.PlaceOf(m)
		if recAt.IsZero() || baseOpts.Now.IsZero() {
			return false
		}
		cOpts := baseOpts
		cOpts.RecordedAt = recAt
		cOpts.FieldName = liveSlots[p].FieldName
		cOpts.ClockZonePinReadOnly = true
		v, _, _ := dynamicval.MatchFieldValueVerdict(cOpts.FieldName, rv, lv, cOpts)
		if v == dynamicval.VerdictDifferent {
			return false
		}
	}
	return true
}

func mysqlWriteSlotIsHardRefusalWeekday(sl integrations.ShapeBucketSlot) bool {
	if sl.IsNullOrAbsent {
		return false
	}
	v := strings.TrimSpace(sl.Value)
	if v == "" {
		return false
	}
	if isMySQLWeekdayName(v) {
		return true
	}
	if !isMySQLPlainNonDateInt(v) || len(v) > 2 {
		return false
	}
	return mysqlColNameIsWeekday(sl.FieldName)
}

func mysqlExtractCompoundSlotString(m *models.Mock, slotIdx int) (string, bool) {
	if m == nil || slotIdx < 0 || len(m.Spec.MySQLRequests) == 0 {
		return "", false
	}
	req := m.Spec.MySQLRequests[0]
	if req.Header == nil {
		return "", false
	}
	switch req.Header.Type {
	case comQuery:
		qp, _ := req.Message.(*mysql.QueryPacket)
		if qp == nil || qp.Query == "" {
			return "", false
		}
		ls := extractQueryShape(qp.Query)
		if ls == nil || !ls.ok || slotIdx >= len(ls.literals) {
			return "", false
		}
		return strings.TrimSpace(unquoteSQLLiteral(ls.literals[slotIdx])), true
	case comStmtExecute:
		ep, _ := req.Message.(*mysql.StmtExecutePacket)
		if ep == nil {
			return "", false
		}
		params := executeOwnParameters(ep, -1)
		if slotIdx < len(params) {
			raw, isNull, _, ok := mysqlExtractParamSlotRaw(params[slotIdx])
			if !ok || isNull {
				return "", false
			}
			return strings.TrimSpace(raw), true
		}
		recSQL := strings.TrimSpace(req.StoredQuery())
		if recSQL != "" {
			if ls := extractQueryShape(recSQL); ls != nil && ls.ok {
				litIdx := slotIdx - len(params)
				if litIdx >= 0 && litIdx < len(ls.literals) {
					return strings.TrimSpace(unquoteSQLLiteral(ls.literals[litIdx])), true
				}
			}
		}
	}
	return "", false
}

func mysqlRunCompoundJSONBatchedFallback(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	idx *integrations.ShapeBucketIndex,
	shapeKey string,
	viewTag string,
	now time.Time,
	appZone *time.Location,
	isWrite bool,
	outside bool,
	scope mysqlShapeBucketScope,
	liveSlots []integrations.ShapeBucketSlot,
	compoundSlots []int,
	streamFn func(bctx context.Context, shapeKey string, hasRedaction bool, visit func(m *models.Mock) bool) error,
	isHidden func(m *models.Mock) bool,
	hasRedaction bool,
	hydrateOne func(name string) *models.Mock,
) mysqlShapeBucketResult {
	_ = idx
	_ = scope
	type liveJSONUUIDReq struct {
		slotIdx int
		key     string
		uuid    string
	}
	var liveReqs []liveJSONUUIDReq
	for _, p := range compoundSlots {
		if p < 0 || p >= len(liveSlots) {
			continue
		}
		for _, kv := range mysqlExtractAllJSONTopLevelIdentityUUIDs(strings.TrimSpace(liveSlots[p].Value)) {
			liveReqs = append(liveReqs, liveJSONUUIDReq{slotIdx: p, key: kv[0], uuid: kv[1]})
		}
	}
	if len(liveReqs) == 0 {
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}

	batchedStream := func(bctx context.Context, visit func(m *models.Mock) bool) error {
		return streamFn(bctx, shapeKey, hasRedaction, visit)
	}

	// Each caller's matchFn is invoked sequentially by the single leader
	// goroutine for every streamed recording. Enforce isHidden, check EVERY
	// top-level non-unsafe UUID key (so shared tenant_id + unique order_id
	// narrows cleanly), track per-key multi-UUID evidence for single-UUID
	// read cohorts, and fall back to SlowPath instead of truncating if >64
	// match. Login/rename checks remain enforced authoritatively by match.go
	// on the narrowed candidates so renamed or omitted user metadata is never
	// falsely refused here.
	matchedCount := 0
	capHit := false
	const capCandidates = 64
	firstMismatchName := make([]string, len(liveReqs))
	firstMismatchUUID := make([]string, len(liveReqs))
	sawMultiUUID := make([]bool, len(liveReqs))
	curPause, sched, hasCurPause := integrations.CurrentPauseIndex(mockDb)
	var openWin models.TestWindow
	hasOpenWin := !outside && hasCurPause && sched != nil && curPause >= 0 && curPause < sched.Len()
	if hasOpenWin {
		openWin = sched.Window(curPause)
	}
	matchFn := func(m *models.Mock) bool {
		if m == nil {
			return false
		}
		if isHidden != nil && isHidden(m) {
			return false
		}
		if isWrite && outside && mysqlOutsideWriteBelongsToAnyTest(mockDb, m) {
			return false
		}
		if len(m.Noise) > 0 || len(m.Spec.ReqBodyNoise) > 0 {
			if mysqlMockBelongsToOtherTest(m, outside, sched, hasOpenWin, openWin) {
				return false
			}
			if matchedCount >= capCandidates {
				capHit = true
				return false
			}
			matchedCount++
			return true
		}
		var cachedSlotIdx = -1
		var cachedSlotRaw string
		var cachedSlotOK bool
		anyConflict := false
		for i, lr := range liveReqs {
			if cachedSlotIdx != lr.slotIdx {
				cachedSlotIdx = lr.slotIdx
				cachedSlotRaw, cachedSlotOK = mysqlExtractCompoundSlotString(m, lr.slotIdx)
			}
			if !cachedSlotOK {
				continue
			}
			var recU string
			var okU, matchedU bool
			if strings.HasSuffix(lr.key, "[]") {
				matchedU, recU, okU = mysqlMatchJSONArrayIdentityUUIDForKey(cachedSlotRaw, lr.key, lr.uuid)
			} else {
				_, recU, okU = mysqlExtractJSONTopLevelIdentityUUIDForKey(cachedSlotRaw, lr.key)
				matchedU = okU && strings.EqualFold(recU, lr.uuid)
			}
			if !okU || recU == "" {
				continue
			}
			if !matchedU {
				anyConflict = true
				if firstMismatchUUID[i] == "" {
					firstMismatchUUID[i] = recU
					firstMismatchName[i] = m.Name
				} else if !strings.EqualFold(recU, firstMismatchUUID[i]) {
					sawMultiUUID[i] = true
				}
			}
		}
		if anyConflict {
			return false
		}
		if matchedCount >= capCandidates {
			capHit = true
			return false
		}
		matchedCount++
		return true
	}

	batchTag := viewTag + ":jsonread"
	if isWrite {
		batchTag = viewTag + ":jsonwrite"
	}
	batchRes, err := integrations.RunShapeBucketBatchedFallback(
		ctx, mockDb, models.MySQL, shapeKey, batchTag,
		[32]byte{}, now, appZone, nil, batchedStream, matchFn,
	)
	if err != nil || capHit {
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	if batchRes.NothingThere {
		if !isWrite {
			anyMultiConflict := false
			singleName := ""
			for i := range liveReqs {
				if sawMultiUUID[i] {
					anyMultiConflict = true
				}
				if singleName == "" && firstMismatchName[i] != "" {
					singleName = firstMismatchName[i]
				}
			}
			if !anyMultiConflict && singleName != "" && hydrateOne != nil {
				if m := hydrateOne(singleName); m != nil {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketNarrowed, candidates: []*models.Mock{m}}
				}
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
			}
		}
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
	}
	if len(batchRes.CandidateNames) == 0 || hydrateOne == nil {
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	out := make([]*models.Mock, 0, len(batchRes.CandidateNames))
	for _, name := range batchRes.CandidateNames {
		if name == "" {
			continue
		}
		m := hydrateOne(name)
		if m == nil {
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
		}
		out = append(out, m)
	}
	if len(out) == 0 {
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	return mysqlShapeBucketResult{outcome: mysqlShapeBucketNarrowed, candidates: out}
}

func isMySQLUnsafeJSONUUIDKey(key string) bool {
	if key == "" {
		return true
	}
	if dynamicval.IsCorrelationHeader(key) ||
		dynamicval.IsOpaqueTokenFieldName(key) ||
		dynamicval.IsCredentialFieldName(key) ||
		dynamicval.IsDeniedDigestFieldName(key) {
		return true
	}
	low := strings.ToLower(strings.TrimSpace(key))
	switch low {
	case "nonce", "trace", "trace_id", "traceid", "span", "span_id", "spanid",
		"request_id", "requestid", "req_id", "reqid",
		"correlation_id", "correlationid", "idempotency_key", "idempotencykey",
		"session_id", "sessionid", "sid", "token":
		return true
	}
	return false
}

// appendMySQLCompoundJSONUUIDSlots appends a fixed-arity group of 3 virtual
// slots (key-schema guard, uuid0, uuid1) for every non-null compound JSON slot
// so mixed payloads (0, 1, 2 UUID keys or multi-element arrays on the same
// table) never vary slot arity and never disable indexing of sibling columns.
// Single/dual top-level scalar or single-element array UUIDs (e.g.
// '{"id":"<uuid>","items":[...]}' or '{"ids":["<uuid>"]}') populate
// ShapeBucketSlotUUID; 0-UUID, >2-UUID, or multi-element UUID array payloads
// populate ShapeBucketSlotUnsafe so multi-element arrays route cleanly to
// mysqlRunCompoundJSONBatchedFallback with order-insensitive set matching.
func appendMySQLCompoundJSONUUIDSlots(
	slots []integrations.ShapeBucketSlot,
	rawVals []string,
	isNulls []bool,
	markedNoise []bool,
	m *models.Mock,
	isWrite bool,
	isLive bool,
	scope mysqlShapeBucketScope,
	answerHasData *bool,
	flags *integrations.ShapeBucketRecFlags,
) []integrations.ShapeBucketSlot {
	unsafeVirtual := integrations.ShapeBucketSlot{Class: integrations.ShapeBucketSlotUnsafe}
	absentVirtual := integrations.ShapeBucketSlot{IsNullOrAbsent: true, Class: integrations.ShapeBucketSlotPlain}
	for k := 0; k < len(rawVals); k++ {
		if k < len(isNulls) && isNulls[k] {
			continue
		}
		trimmed := strings.TrimSpace(rawVals[k])
		if !mysqlSlotValueIsListOrCompound(trimmed) {
			continue
		}
		if k < len(markedNoise) && markedNoise[k] {
			slots = append(slots, unsafeVirtual, unsafeVirtual, unsafeVirtual)
			continue
		}
		pairs, multiArr := mysqlExtractCanonicalJSONIdentityUUIDs(trimmed)
		if multiArr || len(pairs) == 0 || len(pairs) > 2 {
			slots = append(slots, unsafeVirtual, unsafeVirtual, unsafeVirtual)
			continue
		}
		if len(pairs) > 1 {
			sort.Slice(pairs, func(i, j int) bool {
				return pairs[i][0] < pairs[j][0]
			})
		}
		var sigB strings.Builder
		sigB.WriteString("jkey:")
		sigB.WriteString(strconv.Itoa(k))
		sigB.WriteByte(':')
		for i, kv := range pairs {
			if i > 0 {
				sigB.WriteByte(',')
			}
			sigB.WriteString(kv[0])
		}
		slots = append(slots, integrations.ShapeBucketSlot{
			Value:           sigB.String(),
			Class:           integrations.ShapeBucketSlotPlain,
			CaseInsensitive: false,
			TrimBlank:       false,
		})
		for _, kv := range pairs {
			keyName := strings.TrimSuffix(kv[0], "[]")
			uuidVal := kv[1]
			if !isLive && isWrite && m != nil && answerHasData != nil && flags != nil {
				if mysqlResponseEchoesValue(m, uuidVal) {
					*answerHasData = true
					*flags |= integrations.ShapeBucketRecHasData | integrations.ShapeBucketRecEchoesID
				}
			}
			cls := integrations.ShapeBucketSlotUUID
			if scope.atAppStart && !isWrite {
				cls = integrations.ShapeBucketSlotUnsafe
			}
			slots = append(slots, integrations.ShapeBucketSlot{
				FieldName:       keyName,
				Value:           uuidVal,
				Class:           cls,
				CaseInsensitive: true,
				TrimBlank:       true,
			})
		}
		if len(pairs) == 1 {
			slots = append(slots, absentVirtual)
		}
	}
	return slots
}

// mysqlExtractCanonicalJSONIdentityUUIDs returns every top-level non-unsafe
// identity UUID ("key":"uuid", "key":["uuid"], or bare ["uuid"]) suitable for
// deterministic ShapeBucketIndex virtual slots. If any array contains >=2
// UUID elements (requiring order-insensitive set matching), multiArr is true.
func mysqlExtractCanonicalJSONIdentityUUIDs(s string) (pairs [][2]string, multiArr bool) {
	seenKey := make(map[string]int, 4)
	mysqlWalkJSONTopLevelIdentityUUIDs(s, "", func(k, v string) bool {
		if idx, exists := seenKey[k]; exists {
			_ = idx
			multiArr = true
			return false
		}
		seenKey[k] = len(pairs)
		pairs = append(pairs, [2]string{k, v})
		return len(pairs) < 8
	})
	if multiArr {
		return nil, true
	}
	return pairs, false
}

// mysqlExtractAllJSONTopLevelIdentityUUIDs scans top-level "key":"value" pairs,
// "key":["uuid",...] arrays, and bare ["uuid",...] arrays without allocating a
// map/slice tree, returning every non-unsafe identity UUID.
func mysqlExtractAllJSONTopLevelIdentityUUIDs(s string) [][2]string {
	var out [][2]string
	mysqlWalkJSONTopLevelIdentityUUIDs(s, "", func(k, v string) bool {
		out = append(out, [2]string{k, v})
		return len(out) < 16
	})
	return out
}

func mysqlExtractJSONTopLevelIdentityUUIDForKey(s, wantKey string) (string, string, bool) {
	var foundK, foundV string
	found := false
	mysqlWalkJSONTopLevelIdentityUUIDs(s, wantKey, func(k, v string) bool {
		foundK, foundV, found = k, v, true
		return false
	})
	return foundK, foundV, found
}

// mysqlMatchJSONArrayIdentityUUIDForKey reports whether the JSON array at
// wantKey (e.g. "ids[]" or "[]") contains wantUUID (case-insensitive), plus
// a representative recorded UUID when at least one UUID was present.
func mysqlMatchJSONArrayIdentityUUIDForKey(s, wantKey, wantUUID string) (matched bool, firstRec string, ok bool) {
	mysqlWalkJSONTopLevelIdentityUUIDs(s, wantKey, func(_, v string) bool {
		ok = true
		if firstRec == "" {
			firstRec = v
		}
		if strings.EqualFold(v, wantUUID) {
			matched = true
			return false
		}
		return true
	})
	return matched, firstRec, ok
}

func mysqlWalkJSONTopLevelIdentityUUIDs(s, wantKey string, yield func(k, v string) bool) {
	n := len(s)
	if n < 40 {
		return
	}
	isObj := s[0] == '{' && s[n-1] == '}'
	isArr := s[0] == '[' && s[n-1] == ']'
	if !isObj && !isArr {
		return
	}
	skipWS := func(i int) int {
		for i < n && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
			i++
		}
		return i
	}
	readStr := func(i int) (string, int, bool) {
		if i >= n || s[i] != '"' {
			return "", i, false
		}
		start := i + 1
		i++
		for i < n {
			c := s[i]
			if c == '\\' {
				i += 2
				continue
			}
			if c == '"' {
				return s[start:i], i + 1, true
			}
			i++
		}
		return "", i, false
	}
	skipVal := func(i int) (int, bool) {
		i = skipWS(i)
		if i >= n {
			return i, false
		}
		switch s[i] {
		case '"':
			_, next, ok := readStr(i)
			return next, ok
		case '{', '[':
			depth := 0
			inStr := false
			for i < n {
				c := s[i]
				if inStr {
					if c == '\\' {
						i += 2
						continue
					}
					if c == '"' {
						inStr = false
					}
					i++
					continue
				}
				switch c {
				case '"':
					inStr = true
				case '{', '[':
					depth++
				case '}', ']':
					depth--
					if depth == 0 {
						return i + 1, true
					}
				}
				i++
			}
			return i, false
		default:
			for i < n && s[i] != ',' && s[i] != '}' && s[i] != ']' && s[i] != ' ' && s[i] != '\t' && s[i] != '\r' && s[i] != '\n' {
				i++
			}
			return i, true
		}
	}
	scanUUIDArray := func(i int, arrKey string) (int, bool, bool) {
		if i >= n || s[i] != '[' {
			return i, false, false
		}
		i++
		for i < n {
			i = skipWS(i)
			if i >= n {
				return i, false, false
			}
			if s[i] == ']' {
				return i + 1, true, true
			}
			if s[i] == ',' {
				i++
				continue
			}
			if s[i] == '"' {
				v, afterV, okV := readStr(i)
				if !okV {
					return afterV, false, false
				}
				if (wantKey == "" || wantKey == arrKey) && looksLikeMySQLUUID36(v) {
					if !yield(arrKey, v) {
						return afterV, true, false
					}
				}
				i = afterV
				continue
			}
			afterV, okV := skipVal(i)
			if !okV {
				return afterV, false, false
			}
			i = afterV
		}
		return i, false, false
	}

	if isArr {
		if wantKey == "" || wantKey == "[]" {
			_, _, _ = scanUUIDArray(0, "[]")
		}
		return
	}

	i := 1
	for i < n {
		i = skipWS(i)
		if i >= n || s[i] == '}' {
			return
		}
		if s[i] == ',' {
			i++
			continue
		}
		k, next, ok := readStr(i)
		if !ok {
			return
		}
		i = skipWS(next)
		if i >= n || s[i] != ':' {
			return
		}
		i = skipWS(i + 1)
		if i < n && s[i] == '"' {
			v, afterV, okV := readStr(i)
			if !okV {
				return
			}
			if (wantKey == "" || k == wantKey) && !isMySQLUnsafeJSONUUIDKey(k) && looksLikeMySQLUUID36(v) {
				if !yield(k, v) {
					return
				}
			}
			i = afterV
			continue
		}
		if i < n && s[i] == '[' {
			arrKey := k + "[]"
			if (wantKey == "" || wantKey == arrKey) && !isMySQLUnsafeJSONUUIDKey(k) {
				afterV, okV, cont := scanUUIDArray(i, arrKey)
				if !okV || !cont {
					return
				}
				i = afterV
				continue
			}
		}
		afterV, okV := skipVal(i)
		if !okV {
			return
		}
		i = afterV
	}
}

func mysqlColNameIsWeekday(col string) bool {
	if col == "" {
		return false
	}
	low := strings.ToLower(strings.TrimSpace(col))
	if idx := strings.LastIndexAny(low, ".` "); idx >= 0 && idx+1 < len(low) {
		low = low[idx+1:]
	}
	low = strings.Trim(low, "`\"'")
	if low == "day_of_week" || low == "dayofweek" || low == "weekday" ||
		low == "dow" || low == "isodow" || low == "wday" ||
		low == "day_of_week_iso" || low == "weekday_iso" || low == "dow_iso" {
		return true
	}
	// Check whole-word tokens for prefixed weekday columns (e.g. run_dow, event_weekday).
	var words []string
	n := len(col)
	for i := 0; i < n; {
		for i < n && (col[i] < 'a' || col[i] > 'z') && (col[i] < 'A' || col[i] > 'Z') {
			i++
		}
		if i >= n {
			break
		}
		j := i + 1
		for j < n && (col[j] >= 'a' && col[j] <= 'z') {
			j++
		}
		if j == i+1 && col[i] >= 'A' && col[i] <= 'Z' {
			for j < n && (col[j] >= 'A' && col[j] <= 'Z') {
				if j+1 < n && col[j+1] >= 'a' && col[j+1] <= 'z' {
					break
				}
				j++
			}
		}
		words = append(words, strings.ToLower(col[i:j]))
		i = j
	}
	for k, w := range words {
		switch w {
		case "weekday", "dayofweek", "dow", "isodow", "wday":
			return true
		case "day":
			if k+2 < len(words) && words[k+1] == "of" && words[k+2] == "week" {
				return true
			}
		}
	}
	return false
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
	if !integrations.WindowKindActive(mockDb, models.MySQL) && len(ramBucket) < int(mysqlShapeBucketMinRAMBucket.Load()) {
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
		viewTag = "open|ram"
	}
	shapeKeys := mysqlShapeRecordedSetKeys(req, liveSQL, decodeCtx)
	winKeys := liveMySQLWindowKeys(req, decodeCtx)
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
	streamFn := func(bctx context.Context, shapeKey string, hasRedaction bool, visit func(m *models.Mock) bool) error {
		usedWhole, rerr := mysqlStreamWholeRecordedSetForShape(bctx, mockDb, shapeKeys, shapeKey, hasRedaction, visit)
		if rerr != nil {
			return rerr
		}
		if usedWhole {
			return nil
		}
		// On stores without SetRecordedAll, an inline-literal COM_STMT_EXECUTE
		// ramBucket holds only one exact SQL text rather than the full template
		// shape; fall back to SlowPath so sibling literal variants are never
		// cached under a partial shape index.
		if req.Header != nil && req.Header.Type == comStmtExecute {
			if id := sqlStatementIdentity(liveSQL); id != "" && maskSQLLiterals(id) != id {
				return errMySQLShapeIncompleteRAM
			}
		}
		for _, m := range ramBucket {
			if bctx != nil && bctx.Err() != nil {
				return bctx.Err()
			}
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
		if m := ensureByName()[name]; m != nil {
			return m
		}
		if len(winKeys) > 0 {
			if m, err := integrations.HydrateWindowMockByName(mockDb, models.MySQL, winKeys, name); err == nil && m != nil {
				return m
			}
		}
		return nil
	}
	return mysqlRunShapeBucketQuery(ctx, logger, mockDb, gate, req, liveSQL, liveParams, decodeCtx, isWrite, outside, opts.openTestName, opts.outsideSecondLook, opts.outsideSecondLookEval, subKind, viewTag, streamFn, nil, hydrateOne)
}

var errMySQLShapeIncompleteRAM = errors.New("mysql shape bucket whole recorded set unavailable")

type mysqlGiantStructNoMatchSlot struct{}

type mysqlGiantStructNoMatchCache struct {
	mu       sync.Mutex
	armed    bool
	gen      uint64
	entries  map[string]bool
	inFlight map[string]chan struct{}
}

// mysqlGiantStructOnlyNoCandidate reports whether a giant off-heap cohort
// matched ONLY on an AST structure / coarse window key (zero giant cohort on
// exact or masked SQL) holds zero recordings whose SQL can match liveSQL via
// masked literals, dynamic table rename, or reordered write columns. Checked
// at most once per (staging generation, command, liveSQL) across all callers,
// scanning the whole staged cohort (never caller-view filtered) without
// holding cache.mu across store calls.
func mysqlGiantStructOnlyNoCandidate(
	mockDb integrations.MockMemDb,
	req mysql.Request,
	liveSQL string,
	decodeCtx *wire.DecodeContext,
	mysqlWinKeys []string,
	userBodyNoise map[string][]string,
) bool {
	if mockDb == nil || req.Header == nil || liveSQL == "" || len(userBodyNoise) > 0 || len(mysqlWinKeys) < 3 {
		return false
	}
	cmdType := req.Header.Type
	if cmdType != comQuery && cmdType != comStmtExecute {
		return false
	}
	// Only apply when neither exact (index 0) nor masked (index 1) has a giant
	// off-heap cohort; exact/masked cohorts belong to ShapeBucketIndex.
	if integrations.HasDeferredGiantCohort(mockDb, models.MySQL, mysqlWinKeys[0], mysqlWinKeys[1]) {
		return false
	}
	hasWholeNoise, noiseOK := mysqlSetHasWholeMockNoise(mockDb)
	if !noiseOK || hasWholeNoise {
		return false
	}
	liveID := sqlStatementIdentity(liveSQL)
	if liveID == "" {
		return false
	}
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	cacheKey := cmdType + "\x00" + foldKey(liveID)
	genBefore, hasGen := integrations.RecordedSetGenOf(rootDb)
	var cache *mysqlGiantStructNoMatchCache
	if v, ok := integrations.Keep(rootDb, mysqlGiantStructNoMatchSlot{}, func() any {
		return &mysqlGiantStructNoMatchCache{
			entries:  make(map[string]bool, 16),
			inFlight: make(map[string]chan struct{}, 4),
		}
	}); ok {
		if c, okC := v.(*mysqlGiantStructNoMatchCache); okC && c != nil {
			needArm := false
			c.mu.Lock()
			if !c.armed {
				c.armed = true
				needArm = true
			}
			c.mu.Unlock()
			if needArm {
				integrations.WhenRestaged(rootDb, mysqlGiantStructNoMatchSlot{}, func() {
					c.mu.Lock()
					clear(c.entries)
					c.gen = 0
					c.armed = false
					c.mu.Unlock()
				})
			}
			cache = c
		}
	}
	var doneCh chan struct{}
	if cache != nil {
		for {
			cache.mu.Lock()
			if hasGen && genBefore != 0 && cache.gen == genBefore {
				if noMatch, hit := cache.entries[cacheKey]; hit {
					cache.mu.Unlock()
					return noMatch
				}
			}
			if waitCh, busy := cache.inFlight[cacheKey]; busy {
				cache.mu.Unlock()
				<-waitCh
				continue
			}
			doneCh = make(chan struct{})
			cache.inFlight[cacheKey] = doneCh
			cache.mu.Unlock()
			break
		}
		defer func() {
			cache.mu.Lock()
			delete(cache.inFlight, cacheKey)
			cache.mu.Unlock()
			close(doneCh)
		}()
	}

	canCache := cache != nil && hasGen && genBefore != 0 && integrations.KeptGeneration(genBefore) && !integrations.CallViewMoved(mockDb)
	publish := func(noMatch bool) {
		if !canCache || integrations.CallViewMoved(mockDb) {
			return
		}
		if genAfter, okAfter := integrations.RecordedSetGenOf(rootDb); !okAfter || genAfter != genBefore {
			return
		}
		cache.mu.Lock()
		if cache.gen != genBefore {
			clear(cache.entries)
			cache.gen = genBefore
		} else if len(cache.entries) >= 256 {
			clear(cache.entries)
		}
		cache.entries[cacheKey] = noMatch
		cache.mu.Unlock()
	}

	// Fast 0-load check: if neither the shape bucket nor the normalized coarse
	// bucket (which already accounts for dynamic table names and reordered DML
	// columns) has any recording in the recorded set, no recording can match.
	probeKeys := mysqlShapeRecordedSetKeys(req, liveSQL, decodeCtx)
	if isDMLIdentity(liveID) {
		if pk := mysqlWindowParsedKeysCached(liveID, true); pk.coarseKey != "" {
			prefix := mysqlCoarseKeyPrefix + "q:"
			if cmdType == comStmtExecute {
				prefix = mysqlCoarseKeyPrefix + "e:"
			}
			probeKeys = appendKey(probeKeys, prefix+pk.coarseKey)
		}
	}
	if len(probeKeys) > 0 {
		anyKeyHit := false
		usedIdx, rerr := integrations.RangeAllRecordedSetByKeys(rootDb, models.MySQL, probeKeys, func(_ string, _ func() (*models.Mock, error)) bool {
			anyKeyHit = true
			return false
		})
		if rerr == nil && usedIdx && !anyKeyHit {
			publish(true)
			return true
		}
	}

	// Same column names on a different static table can still share coarseKey;
	// do ONE shared scan over the whole staged structural off-heap cohort
	// (ignoring caller view filters) checking distinct SQL.
	liveMasked := maskSQLLiterals(liveID)
	liveFold := foldKey(liveID)
	seenSQL := make(map[string]struct{}, 16)
	foundPossible := false
	sErr := integrations.StreamWindowOffHeapCohortStaged(
		rootDb,
		models.MySQL,
		mysqlWinKeys[2:],
		256,
		func(chunk []*models.Mock) bool {
			for _, m := range chunk {
				if m == nil || len(m.Spec.MySQLRequests) == 0 {
					continue
				}
				if len(m.Noise) > 0 || len(m.Spec.ReqBodyNoise) > 0 {
					foundPossible = true
					return false
				}
				r := &m.Spec.MySQLRequests[0]
				if r.Header == nil || r.Header.Type != cmdType {
					continue
				}
				var recQ string
				if cmdType == comQuery {
					if qp, _ := r.Message.(*mysql.QueryPacket); qp != nil {
						recQ = qp.Query
					}
				} else {
					recQ = r.StoredQuery()
				}
				if recQ == "" {
					foundPossible = true
					return false
				}
				recID := sqlStatementIdentity(recQ)
				if recID == "" {
					continue
				}
				if _, seen := seenSQL[recID]; seen {
					continue
				}
				seenSQL[recID] = struct{}{}
				if (liveMasked != "" && maskSQLLiterals(recID) == liveMasked) ||
					sqlCouldDifferInDynamicTable(recID, liveID) ||
					sqlCouldDifferInReorderedWriteCols(recID, liveID) ||
					foldKey(recID) == liveFold {
					foundPossible = true
					return false
				}
			}
			return true
		},
	)
	noMatch := sErr == nil && !foundPossible
	if sErr == nil {
		publish(noMatch)
	}
	return noMatch
}
