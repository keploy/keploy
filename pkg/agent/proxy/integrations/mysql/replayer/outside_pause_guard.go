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
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	mysqlutils "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/utils"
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
	mock             *models.Mock
	pin              *dynamicval.ClockZonePin
	authRank         int
	diffs            []integrations.OutsideWriteDiff
	slotVals         []string
	slotValid        []bool
	slotExempt       []bool
	slotUnclearDif   []bool
	slotRowKeyDif    []bool
	slotMode         uint8
	fits             bool
	rowKeyMismatch   bool
	knownValRejected bool
}

// rawMySQLParamOwnerText returns a lossless string representation of a
// prepared-statement parameter value for outside owner filtering, preserving
// raw 16-byte binary values (such as BINARY(16) UUIDs), SQL NULL (as ""),
// zero, false, and scalar text.
func rawMySQLParamOwnerText(v any) (string, bool) {
	if v == nil {
		return "", true
	}
	if b, ok := v.([]byte); ok {
		return string(b), true
	}
	if s, ok := rawMySQLParamScalarText(v); ok {
		return s, true
	}
	if arr, ok := v.([]any); ok && len(arr) > 0 && len(arr) <= 64 {
		buf := make([]byte, len(arr))
		for i, el := range arr {
			switch n := el.(type) {
			case int:
				if n < 0 || n > 255 {
					return "", false
				}
				buf[i] = byte(n)
			case int64:
				if n < 0 || n > 255 {
					return "", false
				}
				buf[i] = byte(n)
			case uint64:
				if n > 255 {
					return "", false
				}
				buf[i] = byte(n)
			case float64:
				if n < 0 || n > 255 || float64(byte(n)) != n {
					return "", false
				}
				buf[i] = byte(n)
			default:
				return "", false
			}
		}
		return string(buf), true
	}
	return "", false
}

func looksLikeMySQLRawBinary16(s string) bool {
	if len(s) != 16 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] >= 0x7f {
			return true
		}
	}
	return false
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

// mysqlAllOpenTestOutsideDiffsAllowed reports whether every diff in diffs is
// allowed for an outside write inside an open test (marked/masked noise,
// list-order-only, or app-minted timestamp/ID).
func mysqlAllOpenTestOutsideDiffsAllowed(diffs []integrations.OutsideWriteDiff) bool {
	if len(diffs) == 0 {
		return false
	}
	for _, d := range diffs {
		if d.MarkedOrMasked || d.ListOrderOnly {
			continue
		}
		if d.Verdict == dynamicval.VerdictAppMinted && (d.Kind == dynamicval.KindTimestamp || d.Kind == dynamicval.KindID) {
			continue
		}
		return false
	}
	return true
}

// mysqlAllNoDataOutsideDiffsAllowed reports whether every differing slot in
// diffs is permitted to answer a no-data (plain-OK) write: marked/masked noise,
// list-order only, or an app-minted UUID, measured clock timestamp, or verified
// heartbeat/counter ID. Never-recorded plain words, names, text, or unverified
// plain numbers are refused.
func mysqlAllNoDataOutsideDiffsAllowed(diffs []integrations.OutsideWriteDiff) bool {
	if len(diffs) == 0 {
		return false
	}
	for _, d := range diffs {
		if d.MarkedOrMasked || d.ListOrderOnly {
			continue
		}
		if d.Verdict == dynamicval.VerdictAppMinted {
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
	if raw, isNull, n, err := mysqlutils.ReadLengthEncodedString([]byte(info)); err == nil && !isNull {
		if n == len(info) || (n+1 == len(info) && info[n] == 0x00) {
			if len(raw) == 0 {
				return true
			}
			s = strings.TrimSpace(string(raw))
		}
	}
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

type mysqlOpenTestStartWriteSlot struct{}

type mysqlOpenTestStartWriteState struct {
	mu      sync.Mutex
	testKey mysqlMaskedTestKey
	claimed map[string]struct{}
	armed   bool
}

// tryClaimMySQLStartWriteInOpenTest tracks per-open-test claims for
// app-start (pause 0) write recordings brought back fresh at each test.
// Used-at-start or used-in-an-earlier-test never counts against a start
// recording in a later test, while within a single open test each start
// recording answers at most once.
func tryClaimMySQLStartWriteInOpenTest(mockDb integrations.MockMemDb, mockName string) bool {
	if mockDb == nil || mockName == "" || isProbeMockDb(mockDb) {
		return true
	}
	testKey, okKey := activeMaskedPairTestKey(mockDb)
	if !okKey {
		return false
	}
	root := unwrapMySQLRootMockDb(mockDb)
	if root == nil {
		return false
	}
	v, ok := integrations.Keep(root, mysqlOpenTestStartWriteSlot{}, func() any {
		return &mysqlOpenTestStartWriteState{}
	})
	if !ok {
		return false
	}
	st, ok := v.(*mysqlOpenTestStartWriteState)
	if !ok || st == nil {
		return false
	}
	st.mu.Lock()
	if st.testKey != testKey {
		st.testKey = testKey
		st.claimed = make(map[string]struct{}, 4)
	}
	if _, already := st.claimed[mockName]; already {
		st.mu.Unlock()
		return false
	}
	st.claimed[mockName] = struct{}{}
	shouldArm := !st.armed
	if shouldArm {
		st.armed = true
	}
	st.mu.Unlock()
	if shouldArm {
		integrations.WhenRestaged(root, mysqlOpenTestStartWriteSlot{}, func() {
			st.mu.Lock()
			st.testKey = mysqlMaskedTestKey{}
			st.claimed = nil
			st.armed = false
			st.mu.Unlock()
		})
	}
	return true
}

func releaseMySQLStartWriteInOpenTest(mockDb integrations.MockMemDb, mockName string) {
	if mockDb == nil || mockName == "" || isProbeMockDb(mockDb) {
		return
	}
	root := unwrapMySQLRootMockDb(mockDb)
	if root == nil {
		return
	}
	v, ok := integrations.Keep(root, mysqlOpenTestStartWriteSlot{}, func() any {
		return &mysqlOpenTestStartWriteState{}
	})
	if !ok {
		return
	}
	st, ok := v.(*mysqlOpenTestStartWriteState)
	if !ok || st == nil {
		return
	}
	st.mu.Lock()
	delete(st.claimed, mockName)
	st.mu.Unlock()
}

func isMySQLStartPhaseRecording(mockDb integrations.MockMemDb, sched *models.WindowSchedule, hasSched bool, fm *models.Mock, totalInGroup int) bool {
	if fm == nil {
		return false
	}
	if hasSched {
		rp, okP := integrations.RecordingPauseIndex(sched, fm)
		return okP && rp == 0
	}
	if mockDb == nil || integrations.OwnedByOpenTest(mockDb, fm) {
		return false
	}
	if firstStart := mockDb.FirstTestWindowStart(); !firstStart.IsZero() {
		return !fm.Spec.ReqTimestampMock.IsZero() && fm.Spec.ReqTimestampMock.Before(firstStart)
	}
	return totalInGroup == 1 && integrations.IsOutsideEveryTestRecording(mockDb, fm)
}

// isMySQLOutsideMockUnavailable reports whether mockName has already been
// claimed or spent in either outside ledger, replay served map, or store
// outside-used ledger (matching claimMySQLOutsideChangedMock so retry loops
// never spin on store-spent mocks).
func isMySQLOutsideMockUnavailable(mockDb integrations.MockMemDb, mockName string) bool {
	if mockName == "" {
		return true
	}
	return isMySQLOutsideUsedByEitherLedger(mockDb, mockName) ||
		isMySQLMockServedInReplay(mockDb, mockName) ||
		mysqlStoreOutsideUsed(mockDb, mockName)
}

func mysqlAllDigitsASCII(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// isMySQLHeartbeatCounterColumnName reports whether colName explicitly names a
// heartbeat/sequence/counter column (never a business value like amount, price,
// total, qty, balance, or row key).
func isMySQLHeartbeatCounterColumnName(colName string) bool {
	c := strings.ToLower(strings.TrimSpace(colName))
	if idx := strings.LastIndexByte(c, '.'); idx >= 0 {
		c = c[idx+1:]
	}
	c = strings.Trim(c, "`\"[]")
	if c == "" {
		return false
	}
	switch c {
	case "seq", "seq_no", "seq_num", "sequence",
		"counter", "count", "cnt",
		"tick", "ticks", "beat", "beats", "heartbeat", "hb_seq",
		"version", "ver", "rev", "revision",
		"epoch", "attempt", "attempts", "retries", "retry_count",
		"generation", "gen", "step", "nonce":
		return true
	}
	for _, suf := range []string{
		"_seq", "_count", "_counter", "_tick", "_ticks",
		"_beat", "_beats", "_version", "_rev",
		"_attempt", "_attempts", "_retries", "_epoch", "_nonce",
	} {
		if strings.HasSuffix(c, suf) {
			return true
		}
	}
	return false
}

// mysqlOutsideWriteDateFarFromClock reports whether a between-tests write
// replaced a recorded clock-near date/timestamp with a live date/timestamp far
// from the replay clock (e.g., a never-recorded historical date like 2019-01-15)
// that also fails clock-distance matching. Nearby drifted test timestamps
// within +-72h of Now remain allowed for between-tests heartbeats and writes.
func mysqlOutsideWriteDateFarFromClock(mockDb integrations.MockMemDb, rv, lv string, cOpts dynamicval.Options) bool {
	if cOpts.Now.IsZero() || cOpts.RecordedAt.IsZero() || rv == lv {
		return false
	}
	const maxGapClockDrift = 72 * time.Hour
	parseClock := func(s string) (time.Time, bool) {
		if t, ok := parseMySQLCalendarDate(s); ok {
			return t, true
		}
		if t, _, _, ok := parseMySQLFastISODateTime(s); ok {
			return t, true
		}
		return time.Time{}, false
	}
	lt, lOK := parseClock(lv)
	if !lOK {
		return false
	}
	dNow := lt.Sub(cOpts.Now)
	if dNow < 0 {
		dNow = -dNow
	}
	if dNow <= maxGapClockDrift {
		return false
	}
	return mysqlValueHasClockDistanceMismatch(mockDb, rv, lv, cOpts, true, true, false)
}

// mysqlSQLPrimaryTableName extracts the target table name from a DML statement
// (INSERT/REPLACE INTO tbl, UPDATE tbl, DELETE FROM tbl) so shared dynamicval
// helpers receive a table-qualified field name ("table.column").
func mysqlSQLPrimaryTableName(sqlText string) string {
	s := strings.TrimSpace(sqlText)
	if s == "" {
		return ""
	}
	fields := strings.Fields(s)
	if len(fields) < 2 {
		return ""
	}
	verb := strings.ToUpper(fields[0])
	idx := 1
	switch verb {
	case "INSERT", "REPLACE":
		for idx < len(fields) {
			w := strings.ToUpper(fields[idx])
			if w == "LOW_PRIORITY" || w == "DELAYED" || w == "HIGH_PRIORITY" || w == "IGNORE" || w == "INTO" {
				idx++
				continue
			}
			break
		}
	case "UPDATE":
		for idx < len(fields) {
			w := strings.ToUpper(fields[idx])
			if w == "LOW_PRIORITY" || w == "IGNORE" {
				idx++
				continue
			}
			break
		}
	case "DELETE":
		for idx < len(fields) {
			w := strings.ToUpper(fields[idx])
			if w == "LOW_PRIORITY" || w == "QUICK" || w == "IGNORE" || w == "FROM" {
				idx++
				continue
			}
			break
		}
	default:
		return ""
	}
	if idx >= len(fields) {
		return ""
	}
	tbl := fields[idx]
	if cut := strings.IndexByte(tbl, '('); cut >= 0 {
		tbl = tbl[:cut]
	}
	tbl = strings.Trim(tbl, "`\"[],;")
	if dot := strings.LastIndexByte(tbl, '.'); dot >= 0 {
		tbl = strings.Trim(tbl[dot+1:], "`\"[]")
	}
	return strings.ToLower(tbl)
}

func mysqlLooksLike12HexID(s string) bool {
	t := strings.TrimSpace(s)
	if len(t) != 12 {
		return false
	}
	hasHexLetter := false
	for i := 0; i < len(t); i++ {
		c := t[i]
		if c >= '0' && c <= '9' {
			continue
		}
		if (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			hasHexLetter = true
			continue
		}
		return false
	}
	return hasHexLetter
}

func mysqlLooksLikeOrderNID(s string) bool {
	t := strings.TrimSpace(s)
	dash := strings.IndexAny(t, "-_")
	if dash <= 1 || dash >= len(t)-1 {
		return false
	}
	prefix := strings.ToLower(t[:dash])
	suffix := t[dash+1:]
	if len(suffix) == 0 || !mysqlAllDigitsASCII(suffix) {
		return false
	}
	switch prefix {
	case "order", "ord", "item", "txn", "tx", "inv", "invoice",
		"doc", "rec", "ticket", "case", "acct", "account",
		"cust", "customer", "user", "usr", "prod", "product",
		"sku", "ref", "code", "batch", "shipment", "payment", "pay":
		return true
	}
	return false
}

func mysqlLooksLikeStrictWriteID(s string) bool {
	return mysqlLooksLike12HexID(s) || mysqlLooksLikeOrderNID(s)
}

func isMySQLLockTableSQL(sqlText string) bool {
	tbl := mysqlSQLPrimaryTableName(sqlText)
	if tbl == "" {
		return false
	}
	if dot := strings.LastIndexByte(tbl, '.'); dot >= 0 {
		tbl = tbl[dot+1:]
	}
	tbl = strings.Trim(tbl, "`\" ")
	switch tbl {
	case "shedlock", "qrtz_locks", "quartz_locks",
		"distributed_lock", "distributed_locks",
		"app_lock", "app_locks", "job_lock", "job_locks",
		"cron_lock", "cron_locks", "lock", "locks", "lease", "leases":
		return true
	}
	for _, part := range strings.Split(tbl, "_") {
		if part == "shedlock" || part == "lock" || part == "locks" || part == "lease" || part == "leases" {
			return true
		}
	}
	return false
}

func isMySQLWorkerIdentityColName(col string) bool {
	c := strings.ToLower(strings.Trim(col, "`\" "))
	switch c {
	case "worker", "worker_id", "node", "node_id", "instance", "instance_id",
		"host", "hostname", "pod", "pod_name", "agent", "agent_id":
		return true
	}
	return false
}

// mysqlFrozenClockWriteTick reports whether rv and lv are full date-time
// timestamps with seconds belonging to a frozen-clock replay near the
// recorded wall time (within 15m of rv and with rv within 72h of recAt).
// Calendar-only dates (such as '2019-01-15') never match because they lack
// seconds.
func mysqlFrozenClockWriteTick(rv, lv string, recAt time.Time) bool {
	rs := strings.TrimSpace(unquoteSQLLiteral(rv))
	ls := strings.TrimSpace(unquoteSQLLiteral(lv))
	if rs == "" || ls == "" {
		return false
	}
	rt, _, rHasSec, rOK := parseMySQLFastISODateTime(rs)
	lt, _, lHasSec, lOK := parseMySQLFastISODateTime(ls)
	if !rOK || !lOK || !rHasSec || !lHasSec {
		return false
	}
	const maxFrozenTickDiff = 15 * time.Minute
	dRec := lt.Sub(rt)
	if dRec < 0 {
		dRec = -dRec
	}
	if dRec > maxFrozenTickDiff {
		return false
	}
	if !recAt.IsZero() {
		const maxRecordedClockDrift = 72 * time.Hour
		dRecAt := rt.Sub(recAt)
		if dRecAt < 0 {
			dRecAt = -dRecAt
		}
		if dRecAt > maxRecordedClockDrift {
			return false
		}
	}
	return true
}

func mysqlQualifyTableCol(tableName, colName string) string {
	c := strings.TrimSpace(colName)
	if tableName == "" || c == "" || strings.Contains(c, ".") {
		return c
	}
	return tableName + "." + c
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
	isInsert bool,
	inOpenTest bool,
	atAppStart bool,
	obsChanging bool,
	rv, lv string,
	cOpts dynamicval.Options,
	allowSingle bool,
	allowOpenPlainInt bool,
	hasClockSlot bool,
	hasClockAnchor bool,
	hasSingleNonClockDiff bool,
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
		if isWrite {
			if slotRole == mysqlSlotRoleRowKey && (!isInsert || inOpenTest) {
				return integrations.OutsideWriteDiff{}, false
			}
			if mysqlMockIsPlainOKNoData(m) {
				// No-data plain-OK write (LastInsertID == 0): only allow a
				// differing plain integer when it is an explicitly named
				// non-row-key heartbeat counter, NOTHING else non-clock
				// changed, and a clock timestamp moved alongside a fixed
				// non-clock anchor. Business amounts and 3rd changed values
				// beside UUID+date are always refused.
				heartbeatCounter := hasClockSlot &&
					hasSingleNonClockDiff &&
					slotRole != mysqlSlotRoleRowKey && !isMySQLRowKeyColumnName(colName) &&
					isMySQLHeartbeatCounterColumnName(colName) &&
					((!isInsert && hasRowKey) || (isInsert && hasClockAnchor))
				if !heartbeatCounter {
					return integrations.OutsideWriteDiff{}, false
				}
				return integrations.OutsideWriteDiff{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindID}, true
			}
			if inOpenTest && (!allowOpenPlainInt || slotVaries == nil || !slotVaries()) {
				return integrations.OutsideWriteDiff{}, false
			}
			return integrations.OutsideWriteDiff{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindID}, true
		}
		if allowSingle && singleSlot != nil && singleSlot() {
			return integrations.OutsideWriteDiff{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindID}, true
		}
		return integrations.OutsideWriteDiff{}, false
	}
	if (looksLikeMySQLUUID36(rv) && looksLikeMySQLUUID36(lv)) ||
		(isWrite && looksLikeMySQLRawBinary16(rv) && looksLikeMySQLRawBinary16(lv)) {
		if !isWrite && !integrations.AllowSingleRecordedOutsideValue(mockDb, m) {
			return integrations.OutsideWriteDiff{}, false
		}
		return integrations.OutsideWriteDiff{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindUUID}, true
	}
	cOpts.FieldName = colName
	recIsPlainDigits := mysqlAllDigitsASCII(strings.TrimSpace(rv))
	liveIsPlainDigits := mysqlAllDigitsASCII(strings.TrimSpace(lv))
	bothClockForm := (mysqlValueLooksLikeClockDateOrTime(rv) && mysqlValueLooksLikeClockDateOrTime(lv)) ||
		(recIsPlainDigits && liveIsPlainDigits &&
			integrations.IsOutsideOwnerClockValue(rv, cOpts.RecordedAt) &&
			integrations.IsOutsideOwnerClockValue(lv, cOpts.Now))
	if bothClockForm && ((!recIsPlainDigits && !liveIsPlainDigits) || (integrations.IsOutsideOwnerClockValue(rv, cOpts.RecordedAt) && integrations.IsOutsideOwnerClockValue(lv, cOpts.Now))) {
		if isWrite && (!inOpenTest || cOpts.Now.IsZero()) {
			if !cOpts.Now.IsZero() && !cOpts.RecordedAt.IsZero() &&
				mysqlOutsideWriteDateFarFromClock(mockDb, rv, lv, cOpts) {
				return integrations.OutsideWriteDiff{}, false
			}
			return integrations.OutsideWriteDiff{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}, true
		}
		if isWrite && inOpenTest && mysqlFrozenClockWriteTick(rv, lv, cOpts.RecordedAt) {
			return integrations.OutsideWriteDiff{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}, true
		}
		if isWrite && !cOpts.Now.IsZero() && !cOpts.RecordedAt.IsZero() &&
			dynamicval.OutsideToInsideClockMismatchWithOptions(rv, cOpts.RecordedAt, lv, cOpts.Now, cOpts) {
			return integrations.OutsideWriteDiff{}, false
		}
		if !cOpts.Now.IsZero() && (mysqlNearClockExactDistance(rv, lv, cOpts) ||
			!mysqlValueHasClockDistanceMismatch(mockDb, rv, lv, cOpts, isWrite, true, false)) {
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
	if isWrite && (v == dynamicval.VerdictUnclear || (v == dynamicval.VerdictDifferent && mysqlMockIsPlainOKNoData(m))) {
		if v == dynamicval.VerdictUnclear &&
			!mysqlMockIsPlainOKNoData(m) &&
			!mysqlLooksLikeStrictWriteID(rv) && !mysqlLooksLikeStrictWriteID(lv) {
			return integrations.OutsideWriteDiff{Verdict: v, Kind: tr.outsideGuardKind()}, true
		}
		// Delegate unclear or plain-OK write differences to the single shared
		// positive admit list (dynamicval.AdmitBareReceiptWriteDiffWithOptions)
		// with table-qualified field name, RecordedAt, Now, and AppZone.
		tbl := ""
		if m != nil && len(m.Spec.MySQLRequests) > 0 {
			if qp, okQ := m.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket); okQ && qp != nil {
				tbl = mysqlSQLPrimaryTableName(qp.Query)
			} else if sq := m.Spec.MySQLRequests[0].StoredQuery(); sq != "" {
				tbl = mysqlSQLPrimaryTableName(sq)
			}
		}
		qField := mysqlQualifyTableCol(tbl, colName)
		admitOpts := cOpts
		admitOpts.FieldName = qField
		if dynamicval.AdmitBareReceiptWriteDiffWithOptions(qField, rv, lv, admitOpts) {
			return integrations.OutsideWriteDiff{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindID}, true
		}
	}
	blockNonWorkerRowKeySingle := isWrite && !isInsert && slotRole == mysqlSlotRoleRowKey && !isMySQLWorkerIdentityColName(colName) &&
		(!atAppStart || isMySQLLockTableSQL(mysqlMockSQLText(m)))
	if allowSingle && singleSlot != nil && !blockNonWorkerRowKeySingle && singleSlot() {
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
	strictBypassed := isMySQLOutsideStrictBypassed(mockDb)
	refusedOutcome := mysqlOutsidePauseRefused
	if strictBypassed {
		refusedOutcome = mysqlOutsidePauseFallbackReleased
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
	type rejectedPlainOKKey struct {
		sig      string
		recAtSec int64
	}
	var rejectedPlainOKSig map[rejectedPlainOKKey]struct{}
	liveHasClock := mysqlReqHasClockDateOrTime(req, liveSQL)
	var matched []mysqlOutsidePauseCand
	var nonFitCands []mysqlOutsidePauseCand
	strictHexReject := false
	clockDateReject := false
	liveKnownFromOther := func(bOpts dynamicval.Options, lv string) bool {
		if lv == "" {
			return false
		}
		if liveKnownFromInbound(bOpts, lv) {
			return true
		}
		return bOpts.IsKnownValue != nil && bOpts.IsKnownValue(lv)
	}
	trimmedLiveSQL := skipLeadingSQLSpaceAndComments(liveSQL)
	isInsertSQL := hasLeadingKeywordFold(trimmedLiveSQL, "INSERT") || hasLeadingKeywordFold(trimmedLiveSQL, "REPLACE")
	isLockTable := isMySQLLockTableSQL(liveSQL)
	liveHasWorkerRowKeyCol := false
	if rolesOK && hasRowKey {
		colSlice := fnames.litCols
		if reqType == comStmtExecute {
			colSlice = fnames.paramCols
		}
		for k, r := range roles {
			if r == mysqlSlotRoleRowKey && k < len(colSlice) && isMySQLWorkerIdentityColName(colSlice[k]) {
				liveHasWorkerRowKeyCol = true
				break
			}
		}
	}

	for i, m := range cands {
		if i&0xff == 0 && ctx != nil && ctx.Err() != nil {
			return nil, mysqlOutsidePauseNoMatch
		}
		if m == nil || len(m.Spec.MySQLRequests) == 0 || len(m.Spec.MySQLResponses) == 0 {
			continue
		}
		if !isWrite && slEval != nil && slEval.quickRejectPlainIntMismatch(m) {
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
		var candSlotVals []string
		var candSlotValid []bool
		var candSlotExempt []bool
		var candSlotUnclearDif []bool
		var candSlotRowKeyDif []bool
		var candSlotMode uint8
		candOK := false
		sameSQLShape := false
		inboundRejected := false
		rowKeyMismatch := false
		candKnownValRejected := false

		switch reqType {
		case comQuery:
			recSQL := queryMockSQL(m)
			if recSQL == "" {
				continue
			}
			candNoDataDedup := isWrite && !inOpenTest && !liveHasClock && len(m.Noise) == 0 && len(m.Spec.ReqBodyNoise) == 0 && mysqlMockIsPlainOKNoData(m)
			candNoDataKey := rejectedPlainOKKey{sig: recSQL, recAtSec: m.Spec.ReqTimestampMock.Unix()}
			if candNoDataDedup && rejectedPlainOKSig != nil {
				if _, dupRej := rejectedPlainOKSig[candNoDataKey]; dupRej {
					continue
				}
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
						nSlots := len(liveShape.literals)
						candSlotVals = make([]string, nSlots)
						candSlotValid = make([]bool, nSlots)
						candSlotExempt = make([]bool, nSlots)
						candSlotUnclearDif = make([]bool, nSlots)
						candSlotRowKeyDif = make([]bool, nSlots)
						candSlotMode = 0
						hasClockSlot := false
						hasMovedClockSlot := false
						nonClockEqualCount := 0
						nonClockDiffCount := 0
						for k := range liveShape.literals {
							lv := unquoteSQLLiteral(liveShape.literals[k])
							rv := unquoteSQLLiteral(recShape.literals[k])
							candSlotVals[k] = rv
							candSlotValid[k] = true
							isClk := integrations.IsOutsideOwnerClockValue(lv, cOpts.Now) && integrations.IsOutsideOwnerClockValue(rv, cOpts.RecordedAt)
							if !isClk && !mysqlAllDigitsASCII(strings.TrimSpace(rv)) && !mysqlAllDigitsASCII(strings.TrimSpace(lv)) &&
								mysqlValueLooksLikeClockDateOrTime(rv) && mysqlValueLooksLikeClockDateOrTime(lv) {
								isClk = true
							}
							if isClk {
								hasClockSlot = true
								if liveShape.literals[k] != recShape.literals[k] {
									hasMovedClockSlot = true
								}
							} else if liveShape.literals[k] == recShape.literals[k] {
								nonClockEqualCount++
							} else if !mysqlMockSlotMarkedNoiseWithVal(m, true, k, rv, lv) {
								nonClockDiffCount++
							}
							if mysqlMockSlotMarkedNoiseWithVal(m, true, k, rv, lv) ||
								(integrations.IsOutsideOwnerClockValue(lv, cOpts.Now) && integrations.IsOutsideOwnerClockValue(rv, cOpts.RecordedAt)) {
								candSlotExempt[k] = true
							}
						}
						hasAnchorOrClock := equalCount > 0 || (!isInsertSQL && hasRowKey) || hasClockSlot
						if !hasAnchorOrClock {
							for j := range liveShape.literals {
								if candSlotExempt[j] {
									hasAnchorOrClock = true
									break
								}
							}
						}
						okSlots := true
						for k := range liveShape.literals {
							lv := unquoteSQLLiteral(liveShape.literals[k])
							rv := candSlotVals[k]
							if liveShape.literals[k] == recShape.literals[k] {
								continue
							}
							if liveKnownFromInbound(bOpts, lv) {
								inboundRejected = true
								candKnownValRejected = true
								okSlots = false
								break
							}
							if lv != "" && !mysqlValueLooksLikeClockDateOrTime(lv) && bOpts.IsKnownValue != nil && bOpts.IsKnownValue(lv) {
								candKnownValRejected = true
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
							d, ok := mysqlClassifyOutsideSlotDiff(ctx, mockDb, m, true, k, colName, role, hasRowKey, isWrite, isInsertSQL, inOpenTest, atAppStart, colObservedChanging(bOpts, colName), rv, lv, cOpts, allowSingle, hasAnchorOrClock, hasMovedClockSlot, nonClockEqualCount > 0, nonClockDiffCount == 1, func() bool {
								return slEval.singleRecordedSlot(m, k)
							}, func() bool {
								return slotVariesFn(k)
							})
							if !ok {
								if isWrite && role == mysqlSlotRoleRowKey && !isInsertSQL {
									rowKeyMismatch = true
								}
								if isWrite && isInsertSQL && (mysqlLooksLikeStrictWriteID(rv) || mysqlLooksLikeStrictWriteID(lv)) {
									rowKeyMismatch = true
									strictHexReject = true
								}
								if isWrite && mysqlValueLooksLikeClockDateOrTime(rv) && mysqlValueLooksLikeClockDateOrTime(lv) {
									clockDateReject = true
								}
								okSlots = false
								if isWrite && !isInsertSQL && !rowKeyMismatch && rolesOK {
									for j := k + 1; j < len(liveShape.literals); j++ {
										if j < len(roles) && roles[j] == mysqlSlotRoleRowKey && liveShape.literals[j] != recShape.literals[j] {
											jlv := unquoteSQLLiteral(liveShape.literals[j])
											jrv := candSlotVals[j]
											jCol := ""
											if j < len(fnames.litCols) {
												jCol = fnames.litCols[j]
											}
											if _, jOK := mysqlClassifyOutsideSlotDiff(ctx, mockDb, m, true, j, jCol, mysqlSlotRoleRowKey, hasRowKey, isWrite, isInsertSQL, inOpenTest, atAppStart, colObservedChanging(bOpts, jCol), jrv, jlv, cOpts, false, hasAnchorOrClock, hasMovedClockSlot, nonClockEqualCount > 0, nonClockDiffCount == 1, nil, nil); !jOK {
												rowKeyMismatch = true
												break
											}
										}
									}
								}
								break
							}
							if d.MarkedOrMasked || d.ListOrderOnly ||
								(d.Kind == dynamicval.KindTimestamp && integrations.IsOutsideOwnerClockValue(rv, cOpts.RecordedAt) && integrations.IsOutsideOwnerClockValue(lv, cOpts.Now)) {
								candSlotExempt[k] = true
							} else if d.Verdict == dynamicval.VerdictUnclear {
								candSlotUnclearDif[k] = true
							} else if role == mysqlSlotRoleRowKey && isMySQLPlainNonDateInt(rv) && isMySQLPlainNonDateInt(lv) {
								candSlotRowKeyDif[k] = true
							}
							diffs = append(diffs, d)
						}
						if okSlots && len(diffs) > 0 {
							candOK = true
						}
					}
				}
			}
			if !candOK && !sameSQLShape {
				if lc, lcOK := getLiveCanon(); lcOK {
					if recCanon, ok := canonicalizeReorderedWriteSQL(recSQL); ok &&
						recCanon.canonTemplate == lc.canonTemplate &&
						recCanon.canonComments == lc.canonComments &&
						len(recCanon.literals) == len(lc.literals) {
						sameSQLShape = true
						okSlots := true
						var cDiffs []integrations.OutsideWriteDiff
						nSlots := len(lc.literals)
						candSlotVals = make([]string, nSlots)
						candSlotValid = make([]bool, nSlots)
						candSlotExempt = make([]bool, nSlots)
						candSlotUnclearDif = make([]bool, nSlots)
						candSlotRowKeyDif = make([]bool, nSlots)
						candSlotMode = 1
						canonHasMovedClock := false
						canonNonClockEqualCount := 0
						canonNonClockDiffCount := 0
						for k := range lc.literals {
							lv := unquoteSQLLiteral(lc.literals[k])
							rv := unquoteSQLLiteral(recCanon.literals[k])
							candSlotVals[k] = rv
							candSlotValid[k] = true
							isClk := (integrations.IsOutsideOwnerClockValue(lv, cOpts.Now) && integrations.IsOutsideOwnerClockValue(rv, cOpts.RecordedAt)) ||
								(!mysqlAllDigitsASCII(strings.TrimSpace(rv)) && !mysqlAllDigitsASCII(strings.TrimSpace(lv)) &&
									mysqlValueLooksLikeClockDateOrTime(rv) && mysqlValueLooksLikeClockDateOrTime(lv))
							if isClk {
								if lc.literals[k] != recCanon.literals[k] {
									canonHasMovedClock = true
								}
							} else if lc.literals[k] == recCanon.literals[k] {
								canonNonClockEqualCount++
							} else if !mysqlMockSlotMarkedNoiseWithVal(m, true, k, rv, lv) {
								canonNonClockDiffCount++
							}
							if mysqlMockSlotMarkedNoiseWithVal(m, true, k, rv, lv) ||
								(integrations.IsOutsideOwnerClockValue(lv, cOpts.Now) && integrations.IsOutsideOwnerClockValue(rv, cOpts.RecordedAt)) {
								candSlotExempt[k] = true
							}
						}
						canonRoles, _, canonRolesOK := classifyMySQLOutsideSlotRoles(lc.canonTemplate, true)
						for k := range lc.literals {
							lv := unquoteSQLLiteral(lc.literals[k])
							rv := candSlotVals[k]
							if lc.literals[k] == recCanon.literals[k] {
								continue
							}
							if lv != "" && mysqlLiveValueKnownFromInbound(mockDb, cOpts, lv) {
								inboundRejected = true
								candKnownValRejected = true
								okSlots = false
								break
							}
							if lv != "" && !mysqlValueLooksLikeClockDateOrTime(lv) && bOpts.IsKnownValue != nil && bOpts.IsKnownValue(lv) {
								candKnownValRejected = true
							}
							colName := ""
							if k < len(lc.litCols) {
								colName = lc.litCols[k]
							}
							role := mysqlSlotRolePayload
							if canonRolesOK && k < len(canonRoles) {
								role = canonRoles[k]
							}
							d, ok := mysqlClassifyOutsideSlotDiff(ctx, mockDb, m, true, k, colName, role, false, isWrite, isInsertSQL, inOpenTest, atAppStart, colObservedChanging(bOpts, colName), rv, lv, cOpts, false, false, canonHasMovedClock, canonNonClockEqualCount > 0, canonNonClockDiffCount == 1, nil, nil)
							if !ok {
								if isWrite && role == mysqlSlotRoleRowKey && !isInsertSQL {
									rowKeyMismatch = true
								}
								if isWrite && isInsertSQL && (mysqlLooksLikeStrictWriteID(rv) || mysqlLooksLikeStrictWriteID(lv)) {
									rowKeyMismatch = true
									strictHexReject = true
								}
								if isWrite && mysqlValueLooksLikeClockDateOrTime(rv) && mysqlValueLooksLikeClockDateOrTime(lv) {
									clockDateReject = true
								}
								okSlots = false
								if isWrite && !isInsertSQL && !rowKeyMismatch && canonRolesOK {
									for j := k + 1; j < len(lc.literals); j++ {
										if j < len(canonRoles) && canonRoles[j] == mysqlSlotRoleRowKey && lc.literals[j] != recCanon.literals[j] {
											jlv := unquoteSQLLiteral(lc.literals[j])
											jrv := candSlotVals[j]
											jCol := ""
											if j < len(lc.litCols) {
												jCol = lc.litCols[j]
											}
											if _, jOK := mysqlClassifyOutsideSlotDiff(ctx, mockDb, m, true, j, jCol, mysqlSlotRoleRowKey, false, isWrite, isInsertSQL, inOpenTest, atAppStart, colObservedChanging(bOpts, jCol), jrv, jlv, cOpts, false, false, canonHasMovedClock, canonNonClockEqualCount > 0, canonNonClockDiffCount == 1, nil, nil); !jOK {
												rowKeyMismatch = true
												break
											}
										}
									}
								}
								break
							}
							if d.MarkedOrMasked || d.ListOrderOnly ||
								(d.Kind == dynamicval.KindTimestamp && integrations.IsOutsideOwnerClockValue(rv, cOpts.RecordedAt) && integrations.IsOutsideOwnerClockValue(lv, cOpts.Now)) {
								candSlotExempt[k] = true
							} else if d.Verdict == dynamicval.VerdictUnclear {
								candSlotUnclearDif[k] = true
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
			if !candOK && candNoDataDedup && !rowKeyMismatch {
				if rejectedPlainOKSig == nil {
					rejectedPlainOKSig = make(map[rejectedPlainOKKey]struct{}, 8)
				}
				rejectedPlainOKSig[candNoDataKey] = struct{}{}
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
			var candExecDedupKey rejectedPlainOKKey
			hasCandExecDedup := false
			if isWrite && !inOpenTest && !liveHasClock && len(m.Noise) == 0 && len(m.Spec.ReqBodyNoise) == 0 && len(recParams) <= 4 && mysqlMockIsPlainOKNoData(m) {
				var kb strings.Builder
				kb.WriteString(recSQL)
				allScalar := true
				for k := range recParams {
					rs, rOK := rawMySQLParamOwnerText(recParams[k].Value)
					if !rOK {
						allScalar = false
						break
					}
					kb.WriteByte('\x00')
					kb.WriteString(rs)
				}
				if allScalar {
					candExecDedupKey = rejectedPlainOKKey{sig: kb.String(), recAtSec: m.Spec.ReqTimestampMock.Unix()}
					hasCandExecDedup = true
					if rejectedPlainOKSig != nil {
						if _, dupRej := rejectedPlainOKSig[candExecDedupKey]; dupRej {
							continue
						}
					}
				}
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
			nSlots := len(liveParams)
			candSlotVals = make([]string, nSlots)
			candSlotValid = make([]bool, nSlots)
			candSlotExempt = make([]bool, nSlots)
			candSlotUnclearDif = make([]bool, nSlots)
			candSlotRowKeyDif = make([]bool, nSlots)
			candSlotMode = 0
			hasClockSlot := false
			hasMovedClockSlot := false
			nonClockEqualCount := 0
			nonClockDiffCount := 0
			for k := range liveParams {
				rs, rOK := rawMySQLParamOwnerText(recParams[k].Value)
				ls, lOK := rawMySQLParamOwnerText(liveParams[k].Value)
				if rOK {
					candSlotVals[k] = rs
					candSlotValid[k] = true
				}
				isClk := rOK && lOK && integrations.IsOutsideOwnerClockValue(ls, cOpts.Now) && integrations.IsOutsideOwnerClockValue(rs, cOpts.RecordedAt)
				if !isClk && rOK && lOK && !mysqlAllDigitsASCII(strings.TrimSpace(rs)) && !mysqlAllDigitsASCII(strings.TrimSpace(ls)) &&
					mysqlValueLooksLikeClockDateOrTime(rs) && mysqlValueLooksLikeClockDateOrTime(ls) {
					isClk = true
				}
				if isClk {
					hasClockSlot = true
					if !sameMySQLParamExact(recParams[k], liveParams[k], checkTypes) {
						hasMovedClockSlot = true
					}
				} else if sameMySQLParamExact(recParams[k], liveParams[k], checkTypes) {
					nonClockEqualCount++
				} else if !(rOK && lOK && mysqlMockSlotMarkedNoiseWithVal(m, false, k, rs, ls)) {
					nonClockDiffCount++
				}
				if (rOK && lOK && mysqlMockSlotMarkedNoiseWithVal(m, false, k, rs, ls)) ||
					(rOK && lOK && integrations.IsOutsideOwnerClockValue(ls, cOpts.Now) && integrations.IsOutsideOwnerClockValue(rs, cOpts.RecordedAt)) {
					candSlotExempt[k] = true
				}
			}
			hasAnchorOrClock := equalCount > 0 || (!isInsertSQL && hasRowKey) || hasClockSlot
			if !hasAnchorOrClock {
				for j := range liveParams {
					if candSlotExempt[j] {
						hasAnchorOrClock = true
						break
					}
				}
			}
			okSlots := true
			for k := range liveParams {
				rp, lp := recParams[k], liveParams[k]
				rs, rOK := candSlotVals[k], candSlotValid[k]
				ls, lOK := rawMySQLParamOwnerText(lp.Value)
				if sameMySQLParamExact(rp, lp, checkTypes) {
					continue
				}
				if !rOK || !lOK {
					okSlots = false
					break
				}
				if !looksLikeMySQLRawBinary16(ls) && liveKnownFromInbound(bOpts, ls) {
					inboundRejected = true
					candKnownValRejected = true
					okSlots = false
					break
				}
				if !looksLikeMySQLRawBinary16(ls) && !mysqlValueLooksLikeClockDateOrTime(ls) && liveKnownFromOther(bOpts, ls) {
					candKnownValRejected = true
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
				d, ok := mysqlClassifyOutsideSlotDiff(ctx, mockDb, m, false, k, colName, role, hasRowKey, isWrite, isInsertSQL, inOpenTest, atAppStart, colObservedChanging(bOpts, colName), rs, ls, cOpts, allowSingle, hasAnchorOrClock, hasMovedClockSlot, nonClockEqualCount > 0, nonClockDiffCount == 1, func() bool {
					return slEval.singleRecordedSlot(m, k)
				}, func() bool {
					return slotVariesFn(k)
				})
				if !ok {
					if isWrite && role == mysqlSlotRoleRowKey && !isInsertSQL {
						rowKeyMismatch = true
					}
					if isWrite && isInsertSQL && (mysqlLooksLikeStrictWriteID(rs) || mysqlLooksLikeStrictWriteID(ls)) {
						rowKeyMismatch = true
						strictHexReject = true
					}
					if isWrite && mysqlValueLooksLikeClockDateOrTime(rs) && mysqlValueLooksLikeClockDateOrTime(ls) {
						clockDateReject = true
					}
					okSlots = false
					if isWrite && !isInsertSQL && !rowKeyMismatch && rolesOK {
						for j := k + 1; j < len(liveParams); j++ {
							if j < len(roles) && roles[j] == mysqlSlotRoleRowKey && !sameMySQLParamExact(recParams[j], liveParams[j], checkTypes) {
								jrs, jrOK := candSlotVals[j], candSlotValid[j]
								jls, jlOK := rawMySQLParamOwnerText(liveParams[j].Value)
								if !jrOK || !jlOK {
									rowKeyMismatch = true
									break
								}
								jCol := ""
								if j < len(fnames.paramCols) {
									jCol = fnames.paramCols[j]
								}
								if _, jOK := mysqlClassifyOutsideSlotDiff(ctx, mockDb, m, false, j, jCol, mysqlSlotRoleRowKey, hasRowKey, isWrite, isInsertSQL, inOpenTest, atAppStart, colObservedChanging(bOpts, jCol), jrs, jls, cOpts, false, hasAnchorOrClock, hasMovedClockSlot, nonClockEqualCount > 0, nonClockDiffCount == 1, nil, nil); !jOK {
									rowKeyMismatch = true
									break
								}
							}
						}
					}
					break
				}
				if d.MarkedOrMasked || d.ListOrderOnly ||
					(d.Kind == dynamicval.KindTimestamp && integrations.IsOutsideOwnerClockValue(rs, cOpts.RecordedAt) && integrations.IsOutsideOwnerClockValue(ls, cOpts.Now)) {
					candSlotExempt[k] = true
				} else if d.Verdict == dynamicval.VerdictUnclear {
					candSlotUnclearDif[k] = true
				} else if role == mysqlSlotRoleRowKey && isMySQLPlainNonDateInt(rs) && isMySQLPlainNonDateInt(ls) {
					candSlotRowKeyDif[k] = true
				}
				diffs = append(diffs, d)
			}
			if okSlots && len(diffs) > 0 {
				candOK = true
			}
			if !candOK && hasCandExecDedup && !rowKeyMismatch {
				if rejectedPlainOKSig == nil {
					rejectedPlainOKSig = make(map[rejectedPlainOKKey]struct{}, 8)
				}
				rejectedPlainOKSig[candExecDedupKey] = struct{}{}
			}
		}

		if !candOK {
			if sameSQLShape {
				nonFitCands = append(nonFitCands, mysqlOutsidePauseCand{
					mock:             m,
					pin:              cOpts.ClockZonePin,
					authRank:         mysqlOwnAuthRankWithMulti(mockDb, m, decodeCtx, true, true),
					slotVals:         candSlotVals,
					slotValid:        candSlotValid,
					slotExempt:       candSlotExempt,
					slotMode:         candSlotMode,
					fits:             false,
					rowKeyMismatch:   rowKeyMismatch,
					knownValRejected: candKnownValRejected || inboundRejected,
				})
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
			mock:           m,
			pin:            cOpts.ClockZonePin,
			authRank:       mysqlOwnAuthRankWithMulti(mockDb, m, decodeCtx, true, true),
			diffs:          diffs,
			slotVals:       candSlotVals,
			slotValid:      candSlotValid,
			slotExempt:     candSlotExempt,
			slotUnclearDif: candSlotUnclearDif,
			slotRowKeyDif:  candSlotRowKeyDif,
			slotMode:       candSlotMode,
			fits:           true,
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
					return c.mock == nil || isMySQLOutsideMockUnavailable(mockDb, c.mock.Name)
				},
				Fits: func(c mysqlOutsidePauseCand) bool { return c.fits },
				AnswerBytes: func(c mysqlOutsidePauseCand) []byte {
					return mysqlCanonicalAnswerBytes(c.mock)
				},
			}
			dec := integrations.DecideInOpenTestOutsideChangedCall(mockDb, pauseReq, nonFitCands)
			if dec.Action == integrations.OutsidePauseRefuse {
				return nil, refusedOutcome
			}
			if isWrite && !atAppStart && clockDateReject {
				return nil, refusedOutcome
			}
		}
		if !inOpenTest && isWrite && len(nonFitCands) > 0 {
			if isLockTable && !isInsertSQL && !liveHasWorkerRowKeyCol {
				hasRowKeyRej := false
				hasOtherNonFit := false
				for i := range nonFitCands {
					if nonFitCands[i].rowKeyMismatch {
						hasRowKeyRej = true
					} else {
						hasOtherNonFit = true
						break
					}
				}
				if hasRowKeyRej && !hasOtherNonFit {
					return nil, refusedOutcome
				}
			} else if atAppStart && !isLockTable {
				// Before the first test, ordinary tables with a never-recorded
				// key match v3.13.23 behavior (each recording used once).
				return nil, mysqlOutsidePauseFallbackReleased
			}
		}
		if !inOpenTest && isWrite && len(nonFitCands) > 0 && (gate == nil || gate.engine == nil || !gate.engine.StrictEnabled()) {
			eligible := make([]mysqlOutsidePauseCand, 0, len(nonFitCands))
			for i := range nonFitCands {
				if !nonFitCands[i].rowKeyMismatch && !mysqlMockIsPlainOKNoData(nonFitCands[i].mock) {
					eligible = append(eligible, nonFitCands[i])
				}
			}
			if len(eligible) == 0 && (strictHexReject || (!atAppStart && clockDateReject)) {
				return nil, refusedOutcome
			}
			if len(eligible) > 0 {
				bestRank := eligible[0].authRank
				for i := 1; i < len(eligible); i++ {
					if eligible[i].authRank < bestRank {
						bestRank = eligible[i].authRank
					}
				}
				authElig := make([]mysqlOutsidePauseCand, 0, len(eligible))
				for i := range eligible {
					if eligible[i].authRank == bestRank {
						authElig = append(authElig, eligible[i])
					}
				}
				if len(authElig) > 0 {
					nfMode := authElig[0].slotMode
					var nfLiveVals []string
					var nfLiveValid []bool
					switch reqType {
					case comQuery:
						if nfMode == 0 && liveShape != nil && liveShape.ok {
							nfLiveVals = make([]string, len(liveShape.literals))
							nfLiveValid = make([]bool, len(liveShape.literals))
							for k := range liveShape.literals {
								nfLiveVals[k] = unquoteSQLLiteral(liveShape.literals[k])
								nfLiveValid[k] = true
							}
						} else if nfMode == 1 {
							if lc, lcOK := getLiveCanon(); lcOK {
								nfLiveVals = make([]string, len(lc.literals))
								nfLiveValid = make([]bool, len(lc.literals))
								for k := range lc.literals {
									nfLiveVals[k] = unquoteSQLLiteral(lc.literals[k])
									nfLiveValid[k] = true
								}
							}
						}
					case comStmtExecute:
						nfLiveVals = make([]string, len(liveParams))
						nfLiveValid = make([]bool, len(liveParams))
						for k := range liveParams {
							if s, ok := rawMySQLParamOwnerText(liveParams[k].Value); ok {
								nfLiveVals[k] = s
								nfLiveValid[k] = true
							}
						}
					}
					nfExempt := make([]bool, len(nfLiveVals))
					for k := range nfExempt {
						allEx := true
						for i := range authElig {
							if authElig[i].slotMode != nfMode || k >= len(authElig[i].slotExempt) || !authElig[i].slotExempt[k] {
								allEx = false
								break
							}
						}
						nfExempt[k] = allEx
					}
					nfLiveFields := make(map[string]string, len(nfLiveVals))
					nfPathToSlot := make(map[string]int, len(nfLiveVals))
					for k := range nfLiveVals {
						if !nfLiveValid[k] {
							continue
						}
						p := strconv.Itoa(k)
						nfLiveFields[p] = nfLiveVals[k]
						nfPathToSlot[p] = k
					}
					nfValueAt := func(c mysqlOutsidePauseCand, path string) (string, bool) {
						if c.slotMode != nfMode {
							return "", false
						}
						idx, ok := nfPathToSlot[path]
						if !ok || idx < 0 || idx >= len(c.slotVals) || !c.slotValid[idx] {
							return "", false
						}
						return c.slotVals[idx], true
					}
					nfExemptPath := func(path string) bool {
						idx, ok := nfPathToSlot[path]
						if !ok || idx < 0 || idx >= len(nfExempt) {
							return false
						}
						return nfExempt[idx]
					}
					shapeKey := mysqlOutsidePauseShapeKey(reqType, liveDB, liveNorm, "")
					var nfFailed map[string]struct{}
					maxNF := len(authElig) + 1
					for attempt := 0; attempt < maxNF; attempt++ {
						curPause, sched, hasSched := integrations.CurrentPauseIndex(mockDb)
						usedByName := make(map[string]bool, len(authElig))
						isUsedSnap := func(m *models.Mock) bool {
							if m == nil {
								return true
							}
							if u, ok := usedByName[m.Name]; ok {
								return u
							}
							u := false
							if _, failed := nfFailed[m.Name]; failed {
								u = true
							} else {
								u = isMySQLOutsideMockUnavailable(mockDb, m.Name)
							}
							usedByName[m.Name] = u
							return u
						}
						for i := range authElig {
							isUsedSnap(authElig[i].mock)
						}
						presentAny := func(c mysqlOutsidePauseCand) bool {
							if !hasSched {
								return true
							}
							recPause, okPause := integrations.RecordingPauseIndex(sched, c.mock)
							return okPause && recPause == curPause
						}
						hasUnusedPresent := func(group []mysqlOutsidePauseCand) bool {
							for i := range group {
								c := group[i]
								if c.mock == nil || c.knownValRejected || isUsedSnap(c.mock) || !presentAny(c) {
									continue
								}
								return true
							}
							return false
						}
						narrowGroup := func(base []mysqlOutsidePauseCand, fits []bool, allowEmptyPresent bool) []mysqlOutsidePauseCand {
							narrowed := make([]mysqlOutsidePauseCand, 0, len(base))
							for i := range base {
								if i < len(fits) && fits[i] {
									narrowed = append(narrowed, base[i])
								}
							}
							if !allowEmptyPresent && hasUnusedPresent(base) && !hasUnusedPresent(narrowed) {
								return base
							}
							return narrowed
						}
						nfGroup := authElig
						presentOwnerDecided := false
						if len(nfLiveFields) > 0 {
							ownerFits, ownerDecided := integrations.FilterOutsideFieldOwners(authElig, nfValueAt, presentAny, nfLiveFields, nfExemptPath)
							if ownerDecided {
								presentOwnerDecided = true
								nfGroup = narrowGroup(authElig, ownerFits, true)
								if len(nfGroup) == 0 {
									return nil, refusedOutcome
								}
							} else if ownerFitsAll, ownerDecidedAll := integrations.FilterOutsideFieldOwners(authElig, nfValueAt, func(mysqlOutsidePauseCand) bool { return true }, nfLiveFields, nfExemptPath); ownerDecidedAll {
								nfGroup = narrowGroup(authElig, ownerFitsAll, false)
							}
						}
						hasAllowedCand := false
						for i := range nfGroup {
							if !nfGroup[i].knownValRejected {
								hasAllowedCand = true
								break
							}
						}
						if !hasAllowedCand {
							return nil, refusedOutcome
						}
						pauseReq := integrations.OutsideChangedCallRequest[mysqlOutsidePauseCand]{
							ShapeKey: shapeKey,
							// Use equal-like pause selection so between-tests changed data
							// writes answer from the present pause's own unused recordings
							// even when earlier pauses left unused recordings behind, while
							// still refusing once the present pause is spent and never
							// stealing from earlier or later pauses.
							Diffs:  []integrations.OutsideWriteDiff{{MarkedOrMasked: true}},
							MockOf: func(c mysqlOutsidePauseCand) *models.Mock { return c.mock },
							IsUsed: func(c mysqlOutsidePauseCand) bool { return isUsedSnap(c.mock) || c.knownValRejected },
							Fits:   func(mysqlOutsidePauseCand) bool { return false },
							AnswerBytes: func(c mysqlOutsidePauseCand) []byte {
								return mysqlCanonicalAnswerBytes(c.mock)
							},
						}
						dec := integrations.DecideOutsideChangedCall(mockDb, pauseReq, nfGroup)
						switch dec.Action {
						case integrations.OutsidePauseServe:
							if dec.Mock == nil {
								return nil, mysqlOutsidePauseNoMatch
							}
							if dec.Candidate.knownValRejected {
								return nil, refusedOutcome
							}
							if claimMySQLOutsideChangedMock(mockDb, dec.Mock.Name) {
								if !isProbeMockDb(mockDb) {
									getBaseOpts().ClockZonePin.CommitFrom(dec.Candidate.pin)
								}
								return dec.Mock, mysqlOutsidePauseServed
							}
							if nfFailed == nil {
								nfFailed = make(map[string]struct{}, 4)
							}
							nfFailed[dec.Mock.Name] = struct{}{}
						case integrations.OutsidePauseFallbackReleased, integrations.OutsidePauseAsToday:
							// Single remaining owner recording (len < 2 -> FallbackReleased)
							// or identical-ID upsert (AsToday): serve and claim the oldest
							// unused recording of nfGroup in the present pause. When none is
							// left and no known other owner was proven in this pause, return
							// no-match so once-per-gap caller repeat (match.go:1058) can run.
							var bestIdx = -1
							var bestAt time.Time
							for i := range nfGroup {
								c := nfGroup[i]
								if c.mock == nil || c.knownValRejected || isUsedSnap(c.mock) {
									continue
								}
								if hasSched {
									recPause, okPause := integrations.RecordingPauseIndex(sched, c.mock)
									if !okPause || recPause != curPause {
										continue
									}
								}
								at := models.PlaceOf(c.mock)
								if bestIdx < 0 || at.Before(bestAt) || (at.Equal(bestAt) && c.mock.Name < nfGroup[bestIdx].mock.Name) {
									bestIdx = i
									bestAt = at
								}
							}
							if bestIdx < 0 {
								if presentOwnerDecided {
									return nil, refusedOutcome
								}
								return nil, mysqlOutsidePauseNoMatch
							}
							cand := nfGroup[bestIdx]
							if claimMySQLOutsideChangedMock(mockDb, cand.mock.Name) {
								if !isProbeMockDb(mockDb) {
									getBaseOpts().ClockZonePin.CommitFrom(cand.pin)
								}
								return cand.mock, mysqlOutsidePauseServed
							}
							if nfFailed == nil {
								nfFailed = make(map[string]struct{}, 4)
							}
							nfFailed[cand.mock.Name] = struct{}{}
						case integrations.OutsidePauseRefuse:
							return nil, refusedOutcome
						default:
							return nil, mysqlOutsidePauseNoMatch
						}
					}
					return nil, refusedOutcome
				}
			}
		}
		return nil, mysqlOutsidePauseNoMatch
	}

	// Keep the best matching authRank cohort as the parser-fit pool; move
	// lower-rank auth siblings to baseNonFit.
	bestAuth := matched[0].authRank
	for i := 1; i < len(matched); i++ {
		if matched[i].authRank < bestAuth {
			bestAuth = matched[i].authRank
		}
	}
	authRaw := make([]mysqlOutsidePauseCand, 0, len(matched))
	baseNonFit := make([]mysqlOutsidePauseCand, 0, len(nonFitCands)+len(matched))
	baseNonFit = append(baseNonFit, nonFitCands...)
	for i := range matched {
		if matched[i].authRank == bestAuth {
			authRaw = append(authRaw, matched[i])
		} else {
			baseNonFit = append(baseNonFit, mysqlOutsidePauseCand{mock: matched[i].mock, fits: false})
		}
	}
	if len(authRaw) == 0 {
		return nil, mysqlOutsidePauseNoMatch
	}

	// Build live slot values for the dominant slotMode so every candidate in
	// authGroup shares one consistent slot index space.
	domMode := authRaw[0].slotMode
	var liveSlotVals []string
	var liveSlotValid []bool
	switch reqType {
	case comQuery:
		if domMode == 0 && liveShape != nil && liveShape.ok {
			liveSlotVals = make([]string, len(liveShape.literals))
			liveSlotValid = make([]bool, len(liveShape.literals))
			for k := range liveShape.literals {
				liveSlotVals[k] = unquoteSQLLiteral(liveShape.literals[k])
				liveSlotValid[k] = true
			}
		} else if domMode == 1 {
			if lc, lcOK := getLiveCanon(); lcOK {
				liveSlotVals = make([]string, len(lc.literals))
				liveSlotValid = make([]bool, len(lc.literals))
				for k := range lc.literals {
					liveSlotVals[k] = unquoteSQLLiteral(lc.literals[k])
					liveSlotValid[k] = true
				}
			}
		}
	case comStmtExecute:
		liveSlotVals = make([]string, len(liveParams))
		liveSlotValid = make([]bool, len(liveParams))
		for k := range liveParams {
			if s, ok := rawMySQLParamOwnerText(liveParams[k].Value); ok {
				liveSlotVals[k] = s
				liveSlotValid[k] = true
			}
		}
	}

	// Prepare shared owner-filter exempt flags first so fixed-owner isolation
	// never confuses a genuine call clock with an owner/account-id slot.
	liveClockNow := getBaseOpts().Now
	slotExemptAll := make([]bool, len(liveSlotVals))
	for k := range liveSlotVals {
		if liveSlotValid[k] && integrations.IsOutsideOwnerClockValue(liveSlotVals[k], liveClockNow) {
			slotExemptAll[k] = true
		}
		if !isWrite && rolesOK && k < len(roles) && roles[k] == mysqlSlotRoleFilter && hasRowKey {
			slotExemptAll[k] = true
		}
	}
	for i := range authRaw {
		if authRaw[i].slotMode != domMode {
			continue
		}
		for k := 0; k < len(slotExemptAll) && k < len(authRaw[i].slotExempt); k++ {
			if authRaw[i].slotExempt[k] {
				slotExemptAll[k] = true
			}
		}
	}

	// Enforce parser-level fixed worker isolation before FilterOutsideFieldOwners:
	// for VerdictUnclear / WHERE row-key diffs (e.g. worker="api" vs "billing"
	// or WHERE id=1 vs 2), any exact-matching candidate excludes mismatched ones,
	// ONLY when at least one candidate survives (crossed unclear columns never
	// wipe the pool). All STRONG and WEAK owner-field isolation is then enforced
	// strictly by integrations.FilterOutsideFieldOwners inside the retry loop.
	slotHasExact := make([]bool, len(liveSlotVals))
	for i := range authRaw {
		c := &authRaw[i]
		if c.slotMode != domMode {
			continue
		}
		for k := 0; k < len(liveSlotVals) && k < len(c.slotVals); k++ {
			if liveSlotValid[k] && c.slotValid[k] && c.slotVals[k] == liveSlotVals[k] {
				slotHasExact[k] = true
			}
		}
	}
	keptFixed := make([]mysqlOutsidePauseCand, 0, len(authRaw))
	droppedFixed := make([]mysqlOutsidePauseCand, 0, len(authRaw))
	for i := range authRaw {
		c := authRaw[i]
		rejectFixedWorker := false
		if c.slotMode == domMode {
			for k := 0; k < len(slotHasExact); k++ {
				if slotExemptAll[k] || !slotHasExact[k] {
					continue
				}
				if (k < len(c.slotUnclearDif) && c.slotUnclearDif[k]) || (k < len(c.slotRowKeyDif) && c.slotRowKeyDif[k]) {
					rejectFixedWorker = true
					break
				}
			}
		}
		if rejectFixedWorker {
			droppedFixed = append(droppedFixed, mysqlOutsidePauseCand{mock: c.mock, fits: false})
		} else {
			keptFixed = append(keptFixed, c)
		}
	}
	authGroup := authRaw
	if len(keptFixed) > 0 && len(droppedFixed) > 0 {
		authGroup = keptFixed
		baseNonFit = append(baseNonFit, droppedFixed...)
	}

	liveFields := make(map[string]string, len(liveSlotVals))
	pathToSlot := make(map[string]int, len(liveSlotVals))
	for k := range liveSlotVals {
		if !liveSlotValid[k] {
			continue
		}
		p := strconv.Itoa(k)
		liveFields[p] = liveSlotVals[k]
		pathToSlot[p] = k
	}
	valueAt := func(c mysqlOutsidePauseCand, path string) (string, bool) {
		if c.slotMode != domMode {
			return "", false
		}
		idx, ok := pathToSlot[path]
		if !ok || idx < 0 || idx >= len(c.slotVals) || !c.slotValid[idx] {
			return "", false
		}
		return c.slotVals[idx], true
	}
	exemptPath := func(path string) bool {
		idx, ok := pathToSlot[path]
		if !ok || idx < 0 || idx >= len(slotExemptAll) {
			return false
		}
		return slotExemptAll[idx]
	}

	shapeKey := mysqlOutsidePauseShapeKey(reqType, liveDB, liveNorm, "")
	maxAttempts := len(authGroup) + len(baseNonFit) + 1
	var failedClaims map[string]struct{}

	// Bounded atomic claim-and-retry loop: compute FilterOutsideFieldOwners
	// fresh on every attempt with live servable (unused AND in present pause;
	// at app start, start's own pause 0). If a concurrent caller wins the
	// claim first (or the store already spent it), mark it unavailable in
	// failedClaims and restart with a fresh FilterOutsideFieldOwners + group.
	for attempt := 0; attempt < maxAttempts; attempt++ {
		curPause, sched, hasSched := integrations.CurrentPauseIndex(mockDb)
		// Snapshot used/unavailable state once per attempt so owner filtering,
		// diff-count narrowing, and DecideOutsideChangedCall all see one
		// consistent view; if another goroutine claims the chosen mock first,
		// claimMySQLOutsideChangedMock fails and the next attempt re-snapshots.
		usedByName := make(map[string]bool, len(authGroup)+len(baseNonFit))
		isUsedSnap := func(m *models.Mock) bool {
			if m == nil {
				return true
			}
			if u, ok := usedByName[m.Name]; ok {
				return u
			}
			u := false
			if _, failed := failedClaims[m.Name]; failed {
				u = true
			} else {
				u = isMySQLOutsideMockUnavailable(mockDb, m.Name)
			}
			usedByName[m.Name] = u
			return u
		}
		for i := range authGroup {
			isUsedSnap(authGroup[i].mock)
		}
		for i := range baseNonFit {
			isUsedSnap(baseNonFit[i].mock)
		}
		servable := func(c mysqlOutsidePauseCand) bool {
			if isUsedSnap(c.mock) {
				return false
			}
			if !hasSched {
				return true
			}
			recPause, okPause := integrations.RecordingPauseIndex(sched, c.mock)
			return okPause && recPause == curPause
		}
		ownerFits, ownerDecided := integrations.FilterOutsideFieldOwners(authGroup, valueAt, servable, liveFields, exemptPath)

		fittingGroup := make([]mysqlOutsidePauseCand, 0, len(authGroup))
		group := make([]mysqlOutsidePauseCand, 0, len(authGroup)+len(baseNonFit))
		hasNonFit := len(baseNonFit) > 0
		for i := range authGroup {
			fit := !ownerDecided || (i < len(ownerFits) && ownerFits[i])
			cand := authGroup[i]
			cand.fits = fit
			if fit {
				fittingGroup = append(fittingGroup, cand)
				group = append(group, cand)
			} else {
				hasNonFit = true
				group = append(group, mysqlOutsidePauseCand{mock: cand.mock, fits: false})
			}
		}
		if len(baseNonFit) > 0 {
			group = append(group, baseNonFit...)
		}
		if len(fittingGroup) == 0 {
			if ownerDecided || hasNonFit {
				return nil, refusedOutcome
			}
			return nil, mysqlOutsidePauseNoMatch
		}

		// When multiple unused fitting candidates exist in the present pause
		// and one has strictly fewer total differing slots than another (for
		// example, matching a live timestamp or fixed column exactly while an
		// earlier sibling drifted on both), prefer the strictly closer cohort
		// so fewest-differing-values wins without dropping used/other-pause
		// siblings from the shape decision.
		if !inOpenTest && isWrite && len(fittingGroup) > 1 {
			minDiffs := -1
			for i := range fittingGroup {
				if !servable(fittingGroup[i]) {
					continue
				}
				dc := mysqlCandSlotDiffCount(fittingGroup[i], domMode, liveSlotVals, liveSlotValid)
				if minDiffs < 0 || dc < minDiffs {
					minDiffs = dc
				}
			}
			if minDiffs >= 0 {
				hasWorse := false
				for i := range fittingGroup {
					if servable(fittingGroup[i]) && mysqlCandSlotDiffCount(fittingGroup[i], domMode, liveSlotVals, liveSlotValid) > minDiffs {
						hasWorse = true
						break
					}
				}
				if hasWorse {
					for i := range group {
						if !group[i].fits || !servable(group[i]) {
							continue
						}
						if mysqlCandSlotDiffCount(group[i], domMode, liveSlotVals, liveSlotValid) > minDiffs {
							group[i].fits = false
						}
					}
				}
			}
		}

		// Merge observed diffs across the fitting group (preferring the
		// strictest diff set so any non-exempt diff keeps non-exempt semantics).
		repDiffs := fittingGroup[0].diffs
		for i := 1; i < len(fittingGroup); i++ {
			if len(fittingGroup[i].diffs) > len(repDiffs) {
				repDiffs = fittingGroup[i].diffs
			}
		}

		pauseReq := integrations.OutsideChangedCallRequest[mysqlOutsidePauseCand]{
			ShapeKey: shapeKey,
			Diffs:    repDiffs,
			MockOf:   func(c mysqlOutsidePauseCand) *models.Mock { return c.mock },
			IsUsed: func(c mysqlOutsidePauseCand) bool {
				return isUsedSnap(c.mock)
			},
			Fits: func(c mysqlOutsidePauseCand) bool { return c.fits },
			AnswerBytes: func(c mysqlOutsidePauseCand) []byte {
				return mysqlCanonicalAnswerBytes(c.mock)
			},
		}

		var dec integrations.OutsidePauseDecision[mysqlOutsidePauseCand]
		if inOpenTest {
			dec = integrations.DecideInOpenTestOutsideChangedCall(mockDb, pauseReq, group)
		} else {
			dec = integrations.DecideOutsideChangedCall(mockDb, pauseReq, group)
		}
		switch dec.Action {
		case integrations.OutsidePauseAsToday:
			// Inside an open test, a write with a new app-minted ID/UUID (not
			// pure clock/date drift) recorded only in a later pause (neither
			// in <= curPause nor inside the open test's own window) must stay
			// refused before any no-data repeat can answer it. Pure clock-only
			// no-data writes (equal-ID dated writes, two-worker heartbeats)
			// remain repeatable across pauses.
			hasNonClockDiff := false
			for _, d := range repDiffs {
				if !d.MarkedOrMasked && !d.ListOrderOnly && d.Kind != dynamicval.KindTimestamp {
					hasNonClockDiff = true
					break
				}
			}
			if inOpenTest && isWrite && hasNonClockDiff && hasSched && len(fittingGroup) > 0 {
				hasPresentOrEarlier := false
				var openWin models.TestWindow
				hasOpenWin := curPause >= 0 && curPause < sched.Len()
				if hasOpenWin {
					openWin = sched.Window(curPause)
				}
				for i := range fittingGroup {
					fm := fittingGroup[i].mock
					if rp, okP := integrations.RecordingPauseIndex(sched, fm); okP {
						if rp <= curPause {
							hasPresentOrEarlier = true
							break
						}
						if hasOpenWin && !openWin.Start.IsZero() && !openWin.End.IsZero() {
							at := models.PlaceOf(fm)
							if !at.Before(openWin.Start) && !at.After(openWin.End) {
								hasPresentOrEarlier = true
								break
							}
						}
					}
				}
				if !hasPresentOrEarlier {
					return nil, refusedOutcome
				}
			}
			// No-data shape (such as heartbeats and status-only plain-OK
			// writes whose answers are identical apart from timestamps and
			// wire receipts): allow repeating ONLY when every differing slot
			// is an app-minted UUID/clock/heartbeat/counter, marked noise, or
			// list-order change (never unverified numbers, names, or text).
			if !dec.AnswersHasData {
				repeatAllowed := mysqlAllNoDataOutsideDiffsAllowed(repDiffs)
				if inOpenTest && !isWrite {
					repeatAllowed = mysqlAllOpenTestOutsideDiffsAllowed(repDiffs)
				}
				if repeatAllowed && mysqlAllSameCanonicalNoDataAnswer(group) {
					if picked := pickMySQLNoDataOutsideRepeatMock(mockDb, fittingGroup, domMode, liveSlotVals, liveSlotValid, getBaseOpts().ClockZonePin); picked != nil {
						return picked, mysqlOutsidePauseServed
					}
				}
				startupRowKeyUpdate := !inOpenTest && atAppStart && !isInsertSQL && (liveHasWorkerRowKeyCol || (hasRowKey && !isLockTable))
				if isWrite && !mysqlAllNoDataOutsideDiffsAllowed(repDiffs) && !startupRowKeyUpdate {
					return nil, refusedOutcome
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
				if hasNonFit {
					return nil, refusedOutcome
				}
			}
			return nil, mysqlOutsidePauseAsToday
		case integrations.OutsidePauseFallbackReleased:
			// A start recording (pause 0, recorded before test 1, or single
			// unowned start recording without mappings.yaml) belongs to every
			// test again when only an allowed open-test diff changed: used at
			// start or in an earlier test never blocks it in a later test, and
			// within a single open test each start recording answers at most once.
			if inOpenTest && isWrite && mysqlAllOpenTestOutsideDiffsAllowed(repDiffs) && len(fittingGroup) > 0 {
				hasStartFit := false
				for i := range fittingGroup {
					fm := fittingGroup[i].mock
					if isMySQLStartPhaseRecording(mockDb, sched, hasSched, fm, len(group)) && isMySQLOutsideMockUnavailable(mockDb, fm.Name) {
						hasStartFit = true
						if !isMySQLMockServedInReplay(mockDb, fm.Name) && tryClaimMySQLStartWriteInOpenTest(mockDb, fm.Name) {
							if !isProbeMockDb(mockDb) {
								getBaseOpts().ClockZonePin.CommitFrom(fittingGroup[i].pin)
							}
							return fm, mysqlOutsidePauseServed
						}
					}
				}
				if hasStartFit {
					return nil, refusedOutcome
				}
			}
			// Single-recording plain-OK write (LastInsertID==0, no rows/Info)
			// whose only diff is app-minted UUID/time/heartbeat, marked, or
			// list-order: repeat OK within its own pause (or across pauses for
			// an app-start heartbeat recorded once at pause 0) so N+1 calls
			// answer ok without stealing another pause.
			singleOKAllowed := mysqlAllNoDataOutsideDiffsAllowed(repDiffs)
			if inOpenTest {
				singleOKAllowed = mysqlAllOpenTestOutsideDiffsAllowed(repDiffs)
			}
			if len(fittingGroup) == 1 && len(group) == 1 && isWrite && mysqlMockIsPlainOKNoData(fittingGroup[0].mock) && singleOKAllowed {
				allowSingleOK := true
				if hasSched {
					recPause, okPause := integrations.RecordingPauseIndex(sched, fittingGroup[0].mock)
					allowSingleOK = okPause && (recPause == curPause || (recPause == 0 && !inOpenTest && mysqlAllOpenTestOutsideDiffsAllowed(repDiffs)))
				}
				if allowSingleOK {
					if picked := pickMySQLNoDataOutsideRepeatMock(mockDb, fittingGroup, domMode, liveSlotVals, liveSlotValid, getBaseOpts().ClockZonePin); picked != nil {
						return picked, mysqlOutsidePauseServed
					}
				}
			}
			startupRowKeyUpdate := !inOpenTest && atAppStart && !isInsertSQL && (liveHasWorkerRowKeyCol || (hasRowKey && !isLockTable))
			if !inOpenTest && isWrite && len(fittingGroup) > 0 && mysqlMockIsPlainOKNoData(fittingGroup[0].mock) && !singleOKAllowed && !startupRowKeyUpdate {
				return nil, refusedOutcome
			}
			// FallbackReleased with fitting recordings present: released choice
			// looks ONLY at fitting recordings eligible in the current pause
			// (never offering, claiming, or ticking off another worker's
			// non-fitting recording and never stealing another pause's
			// recording in a multi-recording shape). When non-fitting sibling
			// recordings exist in the shape and none of the eligible fitting
			// recordings can answer, refuse rather than falling through to
			// Pass 2 over the whole pool (unless strict matching is bypassed,
			// in which case owner filtering only orders and never refuses).
			if !inOpenTest && isWrite && len(fittingGroup) > 0 {
				enforcePause := hasSched && len(group) >= 2 && !strictBypassed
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
				if !hasNonFit && mysqlMockIsPlainOKNoData(fittingGroup[0].mock) &&
					mysqlAllNoDataOutsideDiffsAllowed(repDiffs) && mysqlAllSameCanonicalNoDataAnswer(group) {
					if picked := pickMySQLNoDataOutsideRepeatMock(mockDb, fittingGroup, domMode, liveSlotVals, liveSlotValid, getBaseOpts().ClockZonePin); picked != nil {
						return picked, mysqlOutsidePauseServed
					}
				}
				if hasNonFit {
					return nil, refusedOutcome
				}
			}
			if inOpenTest && isWrite && !dec.AnswersHasData && mysqlAllOpenTestOutsideDiffsAllowed(repDiffs) &&
				len(fittingGroup) > 0 && mysqlMockIsPlainOKNoData(fittingGroup[0].mock) &&
				mysqlAllSameCanonicalNoDataAnswer(group) {
				hasPresentOrEarlier := !hasSched
				if hasSched {
					for i := range fittingGroup {
						if rp, okP := integrations.RecordingPauseIndex(sched, fittingGroup[i].mock); okP && rp <= curPause {
							hasPresentOrEarlier = true
							break
						}
					}
				}
				if hasPresentOrEarlier {
					if picked := pickMySQLNoDataOutsideRepeatMock(mockDb, fittingGroup, domMode, liveSlotVals, liveSlotValid, getBaseOpts().ClockZonePin); picked != nil {
						return picked, mysqlOutsidePauseServed
					}
				}
			}
			return nil, mysqlOutsidePauseFallbackReleased
		case integrations.OutsidePauseRefuse:
			if inOpenTest && isWrite && mysqlAllOpenTestOutsideDiffsAllowed(repDiffs) && len(fittingGroup) > 0 &&
				(dec.Reason == integrations.OutsidePauseRefuseAllUsed || dec.Reason == integrations.OutsidePauseRefuseNoPresentPause) {
				for i := range fittingGroup {
					fm := fittingGroup[i].mock
					if isMySQLStartPhaseRecording(mockDb, sched, hasSched, fm, len(group)) && isMySQLOutsideMockUnavailable(mockDb, fm.Name) {
						if !isMySQLMockServedInReplay(mockDb, fm.Name) && tryClaimMySQLStartWriteInOpenTest(mockDb, fm.Name) {
							if !isProbeMockDb(mockDb) {
								getBaseOpts().ClockZonePin.CommitFrom(fittingGroup[i].pin)
							}
							return fm, mysqlOutsidePauseServed
						}
					}
				}
			}
			if inOpenTest && isWrite && !dec.AnswersHasData && !hasNonFit &&
				len(fittingGroup) >= 2 && mysqlAllSameCanonicalNoDataAnswer(group) &&
				(gate == nil || gate.engine == nil || !gate.engine.StrictEnabled()) {
				hasPresentOrEarlier := !hasSched
				if hasSched {
					for i := range fittingGroup {
						if rp, okP := integrations.RecordingPauseIndex(sched, fittingGroup[i].mock); okP && rp <= curPause {
							hasPresentOrEarlier = true
							break
						}
					}
				}
				if hasPresentOrEarlier {
					if mysqlAllOpenTestOutsideDiffsAllowed(repDiffs) && mysqlMockIsPlainOKNoData(fittingGroup[0].mock) {
						if picked := pickMySQLNoDataOutsideRepeatMock(mockDb, fittingGroup, domMode, liveSlotVals, liveSlotValid, getBaseOpts().ClockZonePin); picked != nil {
							return picked, mysqlOutsidePauseServed
						}
					}
					return nil, mysqlOutsidePauseAsToday
				}
			}
			return nil, refusedOutcome
		case integrations.OutsidePauseServe:
			if dec.Mock == nil || !dec.Candidate.fits {
				return nil, mysqlOutsidePauseFallbackReleased
			}
			if claimMySQLOutsideChangedMock(mockDb, dec.Mock.Name) {
				if inOpenTest && isWrite && hasSched {
					if rp, okP := integrations.RecordingPauseIndex(sched, dec.Mock); okP && rp == 0 {
						tryClaimMySQLStartWriteInOpenTest(mockDb, dec.Mock.Name)
					}
				}
				if !isProbeMockDb(mockDb) {
					getBaseOpts().ClockZonePin.CommitFrom(dec.Candidate.pin)
				}
				return dec.Mock, mysqlOutsidePauseServed
			}
			if failedClaims == nil {
				failedClaims = make(map[string]struct{}, 4)
			}
			failedClaims[dec.Mock.Name] = struct{}{}
		}
	}
	return nil, refusedOutcome
}

// isMySQLOutsideStrictBypassed reports whether strict mock-window containment
// is switched off or relaxed after a masked answer, so outside owner filtering
// only orders candidates and never refuses a call.
func isMySQLOutsideStrictBypassed(db integrations.MockMemDb) bool {
	if db == nil {
		return false
	}
	if c, ok := db.(integrations.StrictMockWindowOptOutChecker); ok && c.StrictMockWindowOptedOut() {
		return true
	}
	if sup, ok := db.(integrations.ExactMatchingSuppressedReader); ok && sup.ExactMatchingSuppressed() {
		return true
	}
	return false
}

func isMySQLStrictBypassStrongVal(v string) bool {
	if looksLikeMySQLUUID36(v) || looksLikeMySQLRawBinary16(v) {
		return true
	}
	if len(v) < 16 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

// pickMySQLStrictBypassWriteCand selects the best same-shape candidate when
// strict mock-window containment is opted out or relaxed after a masked answer
// and all recordings are already spent, preserving owner-field ordering
// (matching strong/weak slots and outside ownership before falling back).
func pickMySQLStrictBypassWriteCand(
	mockDb integrations.MockMemDb,
	cands []*models.Mock,
	liveSQL string,
	req mysql.Request,
	liveStatementParams int,
) *models.Mock {
	if len(cands) == 0 || req.Header == nil {
		return nil
	}
	reqType := req.Header.Type
	var liveVals []string
	var liveValid []bool
	switch reqType {
	case comQuery:
		if ls := extractQueryShape(liveSQL); ls != nil && ls.ok {
			liveVals = make([]string, len(ls.literals))
			liveValid = make([]bool, len(ls.literals))
			for k := range ls.literals {
				liveVals[k] = unquoteSQLLiteral(ls.literals[k])
				liveValid[k] = true
			}
		}
	case comStmtExecute:
		if actExec, _ := req.Message.(*mysql.StmtExecutePacket); actExec != nil {
			lps := executeOwnParameters(actExec, liveStatementParams)
			liveVals = make([]string, len(lps))
			liveValid = make([]bool, len(lps))
			for k := range lps {
				if s, ok := rawMySQLParamOwnerText(lps[k].Value); ok {
					liveVals[k] = s
					liveValid[k] = true
				}
			}
		}
	}
	var best *models.Mock
	bestBelongsToTest := true
	bestStrongMatches := -1
	bestTotalMatches := -1
	for _, m := range cands {
		if m == nil || len(m.Spec.MySQLResponses) == 0 {
			continue
		}
		belongsToTest := mysqlOutsideWriteBelongsToAnyTest(mockDb, m)
		strongMatches := 0
		totalMatches := 0
		if len(liveVals) > 0 {
			switch reqType {
			case comQuery:
				if rs := extractQueryShape(queryMockSQL(m)); rs != nil && rs.ok && len(rs.literals) == len(liveVals) {
					for k := range liveVals {
						if !liveValid[k] {
							continue
						}
						if unquoteSQLLiteral(rs.literals[k]) == liveVals[k] {
							totalMatches++
							if isMySQLStrictBypassStrongVal(liveVals[k]) {
								strongMatches++
							}
						}
					}
				}
			case comStmtExecute:
				for j := range m.Spec.MySQLRequests {
					if ep, ok := m.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); ok && ep != nil && len(ep.Parameters) >= len(liveVals) {
						for k := range liveVals {
							if !liveValid[k] {
								continue
							}
							if rv, rOK := rawMySQLParamOwnerText(ep.Parameters[k].Value); rOK && rv == liveVals[k] {
								totalMatches++
								if isMySQLStrictBypassStrongVal(liveVals[k]) {
									strongMatches++
								}
							}
						}
						break
					}
				}
			}
		}
		if best == nil ||
			(!belongsToTest && bestBelongsToTest) ||
			(belongsToTest == bestBelongsToTest && strongMatches > bestStrongMatches) ||
			(belongsToTest == bestBelongsToTest && strongMatches == bestStrongMatches && totalMatches > bestTotalMatches) {
			best = m
			bestBelongsToTest = belongsToTest
			bestStrongMatches = strongMatches
			bestTotalMatches = totalMatches
		}
	}
	return best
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
//
// Default-mode keploy test (not an SDK-scoped mock replay suite, with a
// recorded window schedule or closed test window) is NOT scoped mock replay
// and must enforce the shared outside-pause guard.
func isMySQLScopedMockReplayWithoutExactView(mockDb integrations.MockMemDb) bool {
	if mockDb == nil {
		return false
	}
	if _, hasExactView := integrations.SequenceViewOf(mockDb); hasExactView {
		return false
	}
	if !integrations.IsOutsideTest(mockDb) {
		return false
	}
	if !integrations.IsScopedSuite(mockDb) {
		if _, _, hasSched := integrations.CurrentPauseIndex(mockDb); hasSched {
			return false
		}
		if mockDb.HasFirstTestFired() {
			return false
		}
	}
	return true
}

func mysqlCandSlotDiffCount(c mysqlOutsidePauseCand, slotMode uint8, liveVals []string, liveValid []bool) int {
	if len(liveVals) == 0 {
		return len(c.diffs)
	}
	if c.slotMode != slotMode {
		return len(liveVals) + 1
	}
	diffs := 0
	for k := 0; k < len(liveVals) && k < len(c.slotVals); k++ {
		if !liveValid[k] || !c.slotValid[k] {
			continue
		}
		if c.slotVals[k] != liveVals[k] {
			diffs++
		}
	}
	return diffs
}

// pickMySQLNoDataOutsideRepeatMock serves the earliest unused recording of a
// no-data shape first (preferring fewest differing slots, then earliest
// timestamp, claiming it atomically), and once every recording of that shape
// has been used repeats the latest recording in recorded order ("1 2 3 3 3")
// so N+1 heartbeats keep answering.
func pickMySQLNoDataOutsideRepeatMock(
	mockDb integrations.MockMemDb,
	group []mysqlOutsidePauseCand,
	slotMode uint8,
	liveVals []string,
	liveValid []bool,
	dstPin *dynamicval.ClockZonePin,
) *models.Mock {
	if len(group) == 0 {
		return nil
	}
	var failedClaims map[string]struct{}
	for attempt := 0; attempt < len(group); attempt++ {
		bestIdx := -1
		bestDiffs := 0
		for i := range group {
			m := group[i].mock
			if m == nil || isMySQLOutsideMockUnavailable(mockDb, m.Name) {
				continue
			}
			if _, failed := failedClaims[m.Name]; failed {
				continue
			}
			dc := mysqlCandSlotDiffCount(group[i], slotMode, liveVals, liveValid)
			if bestIdx < 0 || dc < bestDiffs ||
				(dc == bestDiffs && (m.Spec.ReqTimestampMock.Before(group[bestIdx].mock.Spec.ReqTimestampMock) ||
					(m.Spec.ReqTimestampMock.Equal(group[bestIdx].mock.Spec.ReqTimestampMock) && m.Name < group[bestIdx].mock.Name))) {
				bestIdx = i
				bestDiffs = dc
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
		if failedClaims == nil {
			failedClaims = make(map[string]struct{}, 4)
		}
		failedClaims[group[bestIdx].mock.Name] = struct{}{}
	}
	// All recordings of this no-data shape are used: repeat the closest one
	// (fewest differing slots first, then newest in recorded order).
	lastIdx := -1
	lastDiffs := 0
	for i := range group {
		if group[i].mock == nil {
			continue
		}
		dc := mysqlCandSlotDiffCount(group[i], slotMode, liveVals, liveValid)
		if lastIdx < 0 || dc < lastDiffs ||
			(dc == lastDiffs && !group[i].mock.Spec.ReqTimestampMock.Before(group[lastIdx].mock.Spec.ReqTimestampMock)) {
			lastIdx = i
			lastDiffs = dc
		}
	}
	if lastIdx < 0 {
		return nil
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
