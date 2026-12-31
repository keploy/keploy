package replayer

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

// preparedIndex, queryIndex and executeIndex file the mocks commands are
// matched against, so matchCommand finds them in the session tier through the
// store's index (integrations.SessionKeyReader) instead of walking the whole
// pool for every COM_STMT_PREPARE, COM_STMT_CLOSE and, while no test window is
// open, COM_QUERY and COM_STMT_EXECUTE. No window is open under exact serving
// (keploy mock replay), and in keploy test only before a set's first test: a
// test's window stays open until the next test is staged. In lax mode that
// tier holds every test's traffic, and a walk per command cost more with
// every test the set held.
//
// Each command reads one index, and a store builds an index on its first
// walk: preparedIndex files the PREPAREs, the CLOSEs and the PREPAREs
// recordedQuery looks up (as on main), queryIndex the COM_QUERYs and
// executeIndex the EXECUTEs that recorded their query. So the first command
// of a staging that reaches the session tier computes the keys of its own
// kind of command alone: a COM_QUERY computes no EXECUTE's or PREPARE's
// statement identity. When one index filed every key, that command built all
// of them, which cost twice main's whole call at 10,000 staged mocks.
//
// Under exact serving the per-test tier leads with every mock the open test
// owns, and matchCommand walks it whole before each keyed walk of the session
// tier (the keyed pass, and recordedQuery's look-up of a PREPARE after its
// look-up in that tier). So the test's own mocks are filed under no key
// (fileNone): a keyed walk reads the staged mocks alone, and a test view
// computes no statement identity of the mocks it owns. Keploy mock replay can
// have one test own a whole set, and the view's index of every key of every
// mock it owned cost the test's first EXECUTE two to four times main's whole
// call.
//
// The one key matchCommand reads before the per-test tier,
// keyExecuteUnnamed, is read through unnamedExecIndex, which computes no
// statement identity of any mock and files the open test's own mocks under no
// key either: an EXECUTE the test owns is read in the per-test tier, ahead of
// every staged one.
var (
	preparedIndex     = &integrations.MockIndex{Keys: preparedKeys, OwnedKeys: fileNone}
	queryIndex        = &integrations.MockIndex{Keys: queryKeys, OwnedKeys: fileNone}
	executeIndex      = &integrations.MockIndex{Keys: executeKeys, OwnedKeys: fileNone}
	executeParamIndex = &integrations.MockIndex{Keys: executeParamKeys, OwnedKeys: fileNone}
	unnamedExecIndex  = &integrations.MockIndex{Keys: unnamedExecKeys, OwnedKeys: fileNone}
)

const (
	// keyPrepare + a statement's identity (sqlStatementIdentity): a mock with a
	// COM_STMT_PREPARE request of that statement. A recorded PREPARE is an
	// exact match for a live one only when the two identities are equal.
	keyPrepare = "P\x00"
	// keyPrepEntry + connID + NUL + statement ID: a mock buildRecordedPrepIndex
	// takes as the PREPARE of that statement on that recorded connection.
	keyPrepEntry = "S\x00"
	// keyClose: a mock with a COM_STMT_CLOSE request, the only requests a
	// live CLOSE scores against.
	keyClose = "C"
	// keyQuery + a statement's identity (sqlStatementIdentity): a mock with a
	// COM_QUERY request of that statement. A recorded COM_QUERY is an exact
	// match for a live one only when the two identities are equal
	// (matchQueryLive).
	keyQuery = "Q\x00"
	// keyExecute + the case folding (foldKey) of the identity of the query a
	// COM_STMT_EXECUTE request recorded (mysql.PacketBundle.StoredQuery): a
	// mock with such a request. A recorded EXECUTE matches a live one on its
	// query, definitively or for the FIFO fallback, only when the two
	// identities are equal ignoring case (matchStmtExecutePacketQueryAware).
	keyExecute = "E\x00"
	// keyExecuteParam + foldKey(stmt) + NUL + execParamsHash: O(1) exact-param
	// bucket for COM_STMT_EXECUTE cohorts sharing one SQL statement.
	keyExecuteParam = "EP\x00"
	// keyExecuteParamSkip + foldKey(stmt): sentinel filed whenever any mock of
	// that statement carries noise, legacy parameters, query attributes, or an
	// unhashable parameter type, causing lookup to fall back to executeIndex.
	keyExecuteParamSkip = "ES\x00"
	// keyExecuteUnnamed: a mock with a COM_STMT_EXECUTE request that recorded
	// no query. Its statement is the one its PREPARE in the pool names, which
	// no key of its own can say, so a live EXECUTE is matched by the full scan
	// while the staged mocks of the session tier hold one. One the open test
	// owns is read in the per-test tier, ahead of every staged mock.
	keyExecuteUnnamed = "E?"
)

var (
	comStmtPrepare = mysql.CommandStatusToString(mysql.COM_STMT_PREPARE)
	comStmtClose   = mysql.CommandStatusToString(mysql.COM_STMT_CLOSE)
	comQuery       = mysql.CommandStatusToString(mysql.COM_QUERY)
	comStmtExecute = mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE)
)

// appendKey appends key to keys unless keys holds it.
func appendKey(keys []string, key string) []string {
	if slices.Contains(keys, key) {
		return keys
	}
	return append(keys, key)
}

// foldKey is s case-folded so that foldKey(a) == foldKey(b) exactly when
// strings.EqualFold(a, b): each rune, an invalid byte read as
// utf8.RuneError as EqualFold reads it, becomes the smallest rune of its
// simple case folding orbit (unicode.SimpleFold). An ASCII letter's is its
// upper case.
func foldKey(s string) string {
	ascii, upper := true, true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= utf8.RuneSelf {
			ascii = false
			break
		}
		if 'a' <= c && c <= 'z' {
			upper = false
		}
	}
	if ascii {
		if upper {
			return s
		}
		b := []byte(s)
		for i, c := range b {
			if 'a' <= c && c <= 'z' {
				b[i] = c - ('a' - 'A')
			}
		}
		return string(b)
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f < least {
				least = f
			}
		}
		b.WriteRune(least)
	}
	return b.String()
}

func prepEntryKey(connID string, stmtID uint32) string {
	return keyPrepEntry + connID + "\x00" + strconv.FormatUint(uint64(stmtID), 10)
}

// preparedKeys is preparedIndex's Keys: a PREPARE's statement, a CLOSE, and
// the entry recordedQuery looks up. Each key, here and in queryKeys,
// executeKeys and unnamedExecKeys, depends only on the mock's recording and
// its Lifetime, which do not change while it is pooled.
func preparedKeys(m *models.Mock) []string {
	if m == nil || m.Kind != models.MySQL {
		return nil
	}
	var keys []string
	closeFiled := false
	for i := range m.Spec.MySQLRequests {
		r := &m.Spec.MySQLRequests[i]
		h := r.Header
		if h == nil {
			continue
		}
		switch h.Type {
		case comStmtPrepare:
			if sp, ok := r.Message.(*mysql.StmtPreparePacket); ok && sp != nil {
				keys = append(keys, keyPrepare+sqlStatementIdentity(sp.Query))
			}
		case comStmtClose:
			if !closeFiled {
				keys = append(keys, keyClose)
				closeFiled = true
			}
		}
	}
	if connID, e, ok := recordedPrepEntry(m); ok {
		keys = append(keys, prepEntryKey(connID, e.statementID))
	}
	return keys
}

const queryIndexKeyMaxRaw = 4096

// queryIndexKey computes the queryIndex bucket key for a statement identity.
// Short statements use the exact text directly; statements larger than 4 KiB
// use a 24-byte FNV-1a bucket hash over length + head/mid/tail slices so
// multi-MiB COM_QUERY payloads allocate 24 bytes instead of copying the full
// SQL string into map keys. Every bucket candidate still runs full exact
// matchQueryLive byte-for-byte comparison, preserving 1-byte soundness.
func queryIndexKey(stmt string) string {
	if len(stmt) <= queryIndexKeyMaxRaw {
		return keyQuery + stmt
	}
	const (
		offset64 = uint64(14695981039346656037)
		prime64  = uint64(1099511628211)
	)
	h := offset64
	mixByte := func(b byte) {
		h ^= uint64(b)
		h *= prime64
	}
	n := uint64(len(stmt))
	for shift := 0; shift < 64; shift += 8 {
		mixByte(byte(n >> shift))
	}
	mixSlice := func(s string) {
		for i := 0; i < len(s); i++ {
			mixByte(s[i])
		}
	}
	const sample = 64
	mid := len(stmt) / 2
	mixSlice(stmt[:sample])
	mixSlice(stmt[mid-sample/2 : mid+sample/2])
	mixSlice(stmt[len(stmt)-sample:])
	return keyQuery + "\x01" + strconv.FormatUint(h, 16)
}

// queryKeys is queryIndex's Keys: each COM_QUERY's statement.
func queryKeys(m *models.Mock) []string {
	if m == nil || m.Kind != models.MySQL {
		return nil
	}
	var keys []string
	for i := range m.Spec.MySQLRequests {
		r := &m.Spec.MySQLRequests[i]
		if r.Header == nil || r.Header.Type != comQuery {
			continue
		}
		if qp, ok := r.Message.(*mysql.QueryPacket); ok && qp != nil {
			keys = appendKey(keys, queryIndexKey(sqlStatementIdentity(qp.Query)))
		}
	}
	return keys
}

// executeKeys is executeIndex's Keys: the query each COM_STMT_EXECUTE
// recorded, case-folded. An EXECUTE that recorded none is unnamedExecKeys'.
func executeKeys(m *models.Mock) []string {
	if m == nil || m.Kind != models.MySQL {
		return nil
	}
	var keys []string
	for i := range m.Spec.MySQLRequests {
		r := &m.Spec.MySQLRequests[i]
		if r.Header == nil || r.Header.Type != comStmtExecute {
			continue
		}
		if ep, ok := r.Message.(*mysql.StmtExecutePacket); ok && ep != nil {
			if q := r.StoredQuery(); q != "" {
				keys = appendKey(keys, keyExecute+foldKey(sqlStatementIdentity(q)))
			}
		}
	}
	return keys
}

// execParamsHash computes an order- and type-compatible 64-bit FNV-1a bucket
// fingerprint over COM_STMT_EXECUTE parameter values. All numeric types map
// through float32 bits so cross-type matches permitted by paramValueEqual
// (e.g. int64 vs float64 or float32 vs float64 after YAML round-trip) always
// land in the same bucket. Large strings/bytes (>256 B) sample head/mid/tail
// 64-byte windows in O(1); every bucket candidate still runs full exact
// matchStmtExecuteLive verification.
func execParamsHash(params []mysql.Parameter) (uint64, bool) {
	const (
		offset64 = uint64(14695981039346656037)
		prime64  = uint64(1099511628211)
	)
	h := offset64
	mixByte := func(b byte) {
		h ^= uint64(b)
		h *= prime64
	}
	mixU64 := func(v uint64) {
		for shift := 0; shift < 64; shift += 8 {
			mixByte(byte(v >> shift))
		}
	}
	mixStringSample := func(s string) {
		mixU64(uint64(len(s)))
		if len(s) <= 256 {
			for i := 0; i < len(s); i++ {
				mixByte(s[i])
			}
			return
		}
		const sample = 64
		mid := len(s) / 2
		for i := 0; i < sample; i++ {
			mixByte(s[i])
		}
		for i := mid - sample/2; i < mid+sample/2; i++ {
			mixByte(s[i])
		}
		for i := len(s) - sample; i < len(s); i++ {
			mixByte(s[i])
		}
	}
	mixBytesSample := func(b []byte) {
		mixU64(uint64(len(b)))
		if len(b) <= 256 {
			for _, c := range b {
				mixByte(c)
			}
			return
		}
		const sample = 64
		mid := len(b) / 2
		for _, c := range b[:sample] {
			mixByte(c)
		}
		for _, c := range b[mid-sample/2 : mid+sample/2] {
			mixByte(c)
		}
		for _, c := range b[len(b)-sample:] {
			mixByte(c)
		}
	}
	mixNum := func(f float32) bool {
		if math.IsNaN(float64(f)) {
			return false
		}
		if f == 0 {
			f = 0 // canonicalize -0.0 and +0.0
		}
		mixByte(4)
		mixU64(uint64(math.Float32bits(f)))
		return true
	}

	mixU64(uint64(len(params)))
	for i := range params {
		switch v := params[i].Value.(type) {
		case nil:
			mixByte(0)
		case string:
			mixByte(1)
			mixStringSample(v)
		case []byte:
			mixByte(2)
			mixBytesSample(v)
		case bool:
			mixByte(3)
			if v {
				mixByte(1)
			} else {
				mixByte(0)
			}
		case int:
			f32 := float32(v)
			if f32 != float32(float64(v)) || !mixNum(f32) {
				return 0, false
			}
		case int32:
			if !mixNum(float32(v)) {
				return 0, false
			}
		case int64:
			f32 := float32(v)
			if f32 != float32(float64(v)) || !mixNum(f32) {
				return 0, false
			}
		case uint32:
			if !mixNum(float32(v)) {
				return 0, false
			}
		case uint64:
			f32 := float32(v)
			if f32 != float32(float64(v)) || !mixNum(f32) {
				return 0, false
			}
		case float32:
			if !mixNum(v) {
				return 0, false
			}
		case float64:
			if !mixNum(float32(v)) {
				return 0, false
			}
		default:
			return 0, false
		}
	}
	return h, true
}

func stmtFoldHash128(stmtFold string) string {
	sum := sha256.Sum256([]byte(stmtFold))
	return hex.EncodeToString(sum[:16])
}

func executeParamSkipKey(stmtFold string) string {
	return keyExecuteParamSkip + stmtFoldHash128(stmtFold)
}

func executeParamKey(stmtFold string, params []mysql.Parameter) (string, bool) {
	h, ok := execParamsHash(params)
	if !ok {
		return "", false
	}
	return keyExecuteParam + stmtFoldHash128(stmtFold) + "\x00" + strconv.FormatUint(h, 16), true
}

// executeParamKeys is executeParamIndex's Keys: files each non-noisy,
// non-legacy COM_STMT_EXECUTE with a stored query under its (statement-hash,
// parameter-hash) bucket, or under executeParamSkipKey(stmtFold) when m.Noise,
// legacy format, query attribute (named or unnamed), or custom value requires
// scanning executeIndex in full. Learned ReqBodyNoise, Clocks, and Variables
// never alter exact parameter equality and are omitted from the key so runtime
// noise updates do not trigger index rebuilds.
func executeParamKeys(m *models.Mock) []string {
	if m == nil || m.Kind != models.MySQL {
		return nil
	}
	hasNoise := mocknoise.HasMaskedRequestValues(m)
	var keys []string
	for i := range m.Spec.MySQLRequests {
		r := &m.Spec.MySQLRequests[i]
		if r.Header == nil || r.Header.Type != comStmtExecute {
			continue
		}
		ep, ok := r.Message.(*mysql.StmtExecutePacket)
		if !ok || ep == nil {
			continue
		}
		q := r.StoredQuery()
		if q == "" {
			continue
		}
		stmtID := sqlStatementIdentity(q)
		stmtFold := foldKey(stmtID)
		if hasNoise || legacyRecorded(ep) || readsQueryAttributes(q) ||
			(ep.NewParamsBindFlag == 1 && (executeAttributesFrom(ep, -1) != len(ep.Parameters) || len(ep.Parameters) > countSQLPlaceholders(stmtID))) {
			keys = appendKey(keys, executeParamSkipKey(stmtFold))
			continue
		}
		if k, ok := executeParamKey(stmtFold, ep.Parameters); ok {
			keys = appendKey(keys, k)
		} else {
			keys = appendKey(keys, executeParamSkipKey(stmtFold))
		}
	}
	return keys
}

// countSQLPlaceholders counts unquoted '?' parameter placeholders in sql,
// skipping single-quoted strings, double-quoted strings/identifiers,
// backticked identifiers, and '#' line comments. If a block/executable
// comment ('/*'), double-dash ('--', which MySQL treats as a line comment when
// followed by any whitespace or control byte including \v, \f, and 0x7f), or
// backslash ('\') appears outside quotes, it conservatively returns 0 so
// parameterized executes route to keyExecuteParamSkip instead of overcounting.
func countSQLPlaceholders(sql string) int {
	if strings.Contains(sql, "\\") {
		return 0
	}
	n := 0
	for i := 0; i < len(sql); {
		c := sql[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			i = scanQuoted(sql, i, c)
		case c == '/' && i+1 < len(sql) && sql[i+1] == '*':
			return 0
		case c == '-' && i+1 < len(sql) && sql[i+1] == '-':
			return 0
		case c == '#':
			for i < len(sql) && sql[i] != '\n' {
				i++
			}
		case c == '?':
			n++
			i++
		default:
			i++
		}
	}
	return n
}

// executeUnnamed reports whether r is a COM_STMT_EXECUTE request that recorded
// no query: unnamedExecKeys files its mock under keyExecuteUnnamed.
func executeUnnamed(r *mysql.Request) bool {
	if r.Header == nil || r.Header.Type != comStmtExecute {
		return false
	}
	ep, ok := r.Message.(*mysql.StmtExecutePacket)
	return ok && ep != nil && r.StoredQuery() == ""
}

// unnamedExecKeys is unnamedExecIndex's Keys: keyExecuteUnnamed for a mock
// that holds an EXECUTE recorded without its query, no key otherwise. It
// reads each request's type, and the stored query of an EXECUTE alone.
func unnamedExecKeys(m *models.Mock) []string {
	if m == nil || m.Kind != models.MySQL {
		return nil
	}
	for i := range m.Spec.MySQLRequests {
		if executeUnnamed(&m.Spec.MySQLRequests[i]) {
			return []string{keyExecuteUnnamed}
		}
	}
	return nil
}

// fileNone is the OwnedKeys of every index here: it files no mock under any
// key.
func fileNone(*models.Mock) []string { return nil }

// recordedPrepEntry reports the entry buildRecordedPrepIndex makes of m, and
// the recorded connection it files it under, if it makes one: a MySQL mock
// that is not a session or config one, whose first request is a
// COM_STMT_PREPARE of a non-empty query and whose first response is its
// COM_STMT_PREPARE_OK.
func recordedPrepEntry(m *models.Mock) (string, prepEntry, bool) {
	if m == nil || m.Kind != models.MySQL {
		return "", prepEntry{}, false
	}
	if len(m.Spec.MySQLResponses) == 0 || len(m.Spec.MySQLRequests) == 0 {
		return "", prepEntry{}, false
	}
	// The statement ID is the first response's, if it is a StmtPrepareOkPacket.
	spok, ok := m.Spec.MySQLResponses[0].Message.(*mysql.StmtPrepareOkPacket)
	if !ok || spok == nil {
		return "", prepEntry{}, false
	}
	// The query is the first request's, if it is a StmtPreparePacket.
	sp, ok := m.Spec.MySQLRequests[0].Message.(*mysql.StmtPreparePacket)
	if !ok || sp == nil {
		return "", prepEntry{}, false
	}
	prepQuery := strings.TrimSpace(sp.Query)
	if prepQuery == "" {
		return "", prepEntry{}, false
	}
	// MySQL matcher now reads the typed Lifetime with a defensive
	// fallback to the raw metadata tag. This handles both the
	// fully-migrated path (DeriveLifetime has run, Lifetime is
	// set) and the edge case where a mock reached the pool
	// without DeriveLifetime having set Lifetime — the raw tag
	// still says config so we skip it correctly. It is checked last:
	// the tag is a map lookup, and only a PREPARE mock needs it. Every
	// check here is a condition the entry needs, so their order does
	// not change which mocks make one.
	if m.TestModeInfo.Lifetime == models.LifetimeSession ||
		(m.TestModeInfo.Lifetime == models.LifetimePerTest && hasConfigTag(m)) {
		return "", prepEntry{}, false
	}
	connID := ""
	if m.Spec.Metadata != nil {
		connID = m.Spec.Metadata["connID"]
	}
	return connID, prepEntry{statementID: spok.StatementID, query: prepQuery, mockName: m.Name}, true
}

// prepKey names a recorded statement: the connection its mock recorded and its
// statement ID.
type prepKey struct {
	connID string
	stmtID uint32
}

// firstPrepEntries maps each recorded statement to the query of its first entry
// in mocks, in order.
func firstPrepEntries(mocks []*models.Mock) map[prepKey]string {
	out := map[prepKey]string{}
	for _, m := range mocks {
		if connID, e, ok := recordedPrepEntry(m); ok {
			k := prepKey{connID, e.statementID}
			if _, seen := out[k]; !seen {
				out[k] = e.query
			}
		}
	}
	return out
}
