package replayer

import (
	"context"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func init() {
	models.RegisterRequestKeys(models.MySQL, mysqlColdCacheRequestKeysOfMock)
}

const (
	mysqlConnHSKey           = "conn:hs"
	mysqlConnInitDBKey       = "conn:initdb"
	mysqlConnChUserKey       = "conn:chuser"
	mysqlConnPrepKey         = "conn:prep"
	mysqlReqBodyNoiseKey     = "meta:reqbodynoise"
	mysqlWholeMockNoiseKey   = "meta:mocknoise"
	mysqlShapeQueryKeyPrefix = "qshape:"
	mysqlShapeExecKeyPrefix  = "eshape:"
	mysqlPrepExactKeyPrefix  = "prep:"
	mysqlCoarseKeyPrefix     = "coarse:"
	keyQueryWriteShape       = "QWS\x00"
)

const (
	maxMySQLWriteShapeKeyEntries = 4096
	maxMySQLWriteShapeKeyBytes   = 2 << 20
	maxMySQLWriteShapeSingleSQL  = 16 << 10
)

var (
	mysqlWriteShapeKeyMu    sync.RWMutex
	mysqlWriteShapeKeyCache = make(map[string]string, 256)
	mysqlWriteShapeKeyBytes int
)

func canUseFastWriteShapeMask(id string) bool {
	switch firstASCIIWordUpper(id) {
	case "INSERT", "UPDATE", "DELETE", "REPLACE":
	default:
		return false
	}
	if strings.Contains(id, "/*") || strings.Contains(id, "--") || strings.ContainsRune(id, '#') {
		return false
	}
	up := strings.ToUpper(id)
	for _, kw := range []string{"CAST", "CONVERT", "CHAR(", "BINARY(", "CREATE", "ALTER", "RETURNING", "JSON_TABLE", "OUTFILE", "DUMPFILE", "OVER", "WEIGHT_STRING"} {
		if strings.Contains(up, kw) {
			return false
		}
	}
	return true
}

func isMySQLCurTimeFspFunc(ident string) bool {
	switch len(ident) {
	case 3:
		return strings.EqualFold(ident, "NOW")
	case 7:
		return strings.EqualFold(ident, "SYSDATE") || strings.EqualFold(ident, "CURTIME")
	case 8:
		return strings.EqualFold(ident, "UTC_TIME")
	case 9:
		return strings.EqualFold(ident, "LOCALTIME")
	case 12:
		return strings.EqualFold(ident, "CURRENT_TIME")
	case 13:
		return strings.EqualFold(ident, "UTC_TIMESTAMP")
	case 14:
		return strings.EqualFold(ident, "LOCALTIMESTAMP")
	case 17:
		return strings.EqualFold(ident, "CURRENT_TIMESTAMP")
	default:
		return false
	}
}

// matchMySQLCurTimeFspCall returns the end index after an optional "( <digits> )"
// fractional-seconds precision argument following sql[endIdent:] so vitess's
// CurTimeFuncExpr.Fsp stays identical to extractQueryShape.
func matchMySQLCurTimeFspCall(sql string, pos int) (int, bool) {
	j := pos
	for j < len(sql) && (sql[j] == ' ' || sql[j] == '\t' || sql[j] == '\n' || sql[j] == '\r') {
		j++
	}
	if j >= len(sql) || sql[j] != '(' {
		return 0, false
	}
	j++
	for j < len(sql) && (sql[j] == ' ' || sql[j] == '\t' || sql[j] == '\n' || sql[j] == '\r') {
		j++
	}
	dStart := j
	for j < len(sql) && sql[j] >= '0' && sql[j] <= '9' {
		j++
	}
	if j == dStart {
		return 0, false
	}
	for j < len(sql) && (sql[j] == ' ' || sql[j] == '\t' || sql[j] == '\n' || sql[j] == '\r') {
		j++
	}
	if j >= len(sql) || sql[j] != ')' {
		return 0, false
	}
	return j + 1, true
}

// maskSQLForWriteShapeKey replaces single-quoted strings, hex/bit literals,
// and unsigned numeric literals (preserving any preceding +/- sign so
// vitess's UnaryExpr vs Literal AST structure never changes, and preserving
// fractional-seconds precision digits in MySQL CurTimeFuncExpr calls such as
// NOW(6) or CURRENT_TIMESTAMP(3)) with canonical parseable literals so 30,000
// writes of one SQL shape share a single cached vitess template parse.
func maskSQLForWriteShapeKey(sql string) string {
	var b strings.Builder
	b.Grow(len(sql))
	for i := 0; i < len(sql); {
		c := sql[i]
		switch {
		case c == '`':
			j := scanQuoted(sql, i, '`')
			b.WriteString(sql[i:j])
			i = j
		case c == '"':
			j := scanQuoted(sql, i, '"')
			b.WriteString(sql[i:j])
			i = j
		case (c == 'x' || c == 'X') && i+1 < len(sql) && sql[i+1] == '\'' && (i == 0 || !isIdentByte(sql[i-1])):
			i = scanQuoted(sql, i+1, '\'')
			b.WriteString("x'00'")
		case (c == 'b' || c == 'B') && i+1 < len(sql) && sql[i+1] == '\'' && (i == 0 || !isIdentByte(sql[i-1])):
			i = scanQuoted(sql, i+1, '\'')
			b.WriteString("b'0'")
		case c == '\'':
			i = scanQuoted(sql, i, '\'')
			b.WriteString("''")
		case ((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_') && (i == 0 || !isIdentByte(sql[i-1])):
			j := i + 1
			for j < len(sql) && isIdentByte(sql[j]) {
				j++
			}
			if isMySQLCurTimeFspFunc(sql[i:j]) {
				if endCall, ok := matchMySQLCurTimeFspCall(sql, j); ok {
					b.WriteString(sql[i:endCall])
					i = endCall
					continue
				}
			}
			b.WriteString(sql[i:j])
			i = j
		case c == '.' && i+1 < len(sql) && sql[i+1] >= '0' && sql[i+1] <= '9' &&
			(i == 0 || (!isIdentByte(sql[i-1]) && sql[i-1] != '`' && sql[i-1] != ')')):
			j := scanNumericLiteral(sql, i+1)
			if j < len(sql) && isIdentByte(sql[j]) {
				b.WriteByte(c)
				i++
				continue
			}
			b.WriteByte('1')
			i = j
		case isNumericLiteralStart(sql, i):
			j := scanNumericLiteral(sql, i)
			if j < len(sql) && isIdentByte(sql[j]) {
				b.WriteString(sql[i:j])
				i = j
				continue
			}
			b.WriteByte('1')
			i = j
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

// mysqlQueryWriteShapeTemplateFast returns the exact same template string as
// extractQueryShape(id).template for a non-read-only COM_QUERY statement,
// using a literal-masked cache so ingesting tens of thousands of writes of the
// same shape performs only one vitess SQL parse.
func mysqlQueryWriteShapeTemplateFast(id string) string {
	if id == "" || sqlIsReadOnly(id) {
		return ""
	}
	if !canUseFastWriteShapeMask(id) {
		sh := extractQueryShape(id)
		if sh == nil || !sh.ok {
			return ""
		}
		return sh.template
	}
	masked := maskSQLForWriteShapeKey(id)
	mysqlWriteShapeKeyMu.RLock()
	if tmpl, hit := mysqlWriteShapeKeyCache[masked]; hit {
		mysqlWriteShapeKeyMu.RUnlock()
		return tmpl
	}
	mysqlWriteShapeKeyMu.RUnlock()

	sh := computeQueryShape(masked)
	tmpl := ""
	if sh != nil && sh.ok {
		tmpl = sh.template
	}
	if len(masked) <= maxMySQLWriteShapeSingleSQL && len(tmpl) <= maxMySQLWriteShapeSingleSQL {
		entryBytes := len(masked) + len(tmpl) + 48
		mysqlWriteShapeKeyMu.Lock()
		if _, exists := mysqlWriteShapeKeyCache[masked]; !exists {
			if len(mysqlWriteShapeKeyCache) >= maxMySQLWriteShapeKeyEntries || mysqlWriteShapeKeyBytes+entryBytes > maxMySQLWriteShapeKeyBytes {
				mysqlWriteShapeKeyCache = make(map[string]string, 256)
				mysqlWriteShapeKeyBytes = 0
			}
			mysqlWriteShapeKeyCache[masked] = tmpl
			mysqlWriteShapeKeyBytes += entryBytes
		}
		mysqlWriteShapeKeyMu.Unlock()
	}
	return tmpl
}

func isMySQLUseDBQuery(q string) bool {
	s := strings.TrimSpace(q)
	if len(s) < 4 {
		return false
	}
	if !strings.EqualFold(s[:3], "USE") {
		return false
	}
	c := s[3]
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '`'
}

var (
	mysqlConnIndexKeys = []string{mysqlConnHSKey, mysqlConnInitDBKey, mysqlConnChUserKey, mysqlConnPrepKey}
	mysqlAuthIndexKeys = []string{mysqlConnHSKey, mysqlConnInitDBKey, mysqlConnChUserKey}
)

// mysqlColdCacheRequestKeysOfMock registers the request keys under which
// DiskMocks.RangeKeys indexes MySQL recordings for request-keyed
// ColdCacheReadPool, app-start disk lookup, and connection metadata lookups
// (matching mysqlColdCacheRequestKeys).
func mysqlColdCacheRequestKeysOfMock(m *models.Mock) []string {
	if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) == 0 {
		return nil
	}
	var keys []string
	if len(m.Spec.MySQLRequests) == 1 {
		r := &m.Spec.MySQLRequests[0]
		keys, _ = mysqlColdCacheRequestKeys(*r, nil)
		if r.Header != nil && r.Header.Type == comQuery {
			if qp, ok := r.Message.(*mysql.QueryPacket); ok && qp != nil && qp.Query != "" {
				if id := sqlStatementIdentity(qp.Query); id != "" {
					if masked := maskSQLLiterals(id); masked != "" {
						keys = appendKey(keys, mysqlShapeQueryKeyPrefix+masked)
					}
					if !sqlIsReadOnly(id) {
						if tmpl := mysqlQueryWriteShapeTemplateFast(id); tmpl != "" {
							keys = appendKey(keys, keyQueryWriteShape+tmpl)
						}
					}
					if isDMLIdentity(id) {
						if pk := mysqlWindowParsedKeysCached(id, true); pk.coarseKey != "" {
							keys = appendKey(keys, mysqlCoarseKeyPrefix+"q:"+pk.coarseKey)
						}
					}
				}
			}
		}
		if r.Header != nil && r.Header.Type == comStmtExecute {
			if ep, ok := r.Message.(*mysql.StmtExecutePacket); ok && ep != nil {
				if q := r.StoredQuery(); q != "" {
					if id := sqlStatementIdentity(q); id != "" {
						stmtFold := foldKey(id)
						if masked := maskSQLLiterals(id); masked != "" {
							keys = appendKey(keys, mysqlShapeExecKeyPrefix+foldKey(masked))
						}
						if isDMLIdentity(id) {
							if pk := mysqlWindowParsedKeysCached(id, true); pk.coarseKey != "" {
								keys = appendKey(keys, mysqlCoarseKeyPrefix+"e:"+pk.coarseKey)
							}
						}
						extraBind := ep.NewParamsBindFlag == 1 && (executeAttributesFrom(ep, -1) != len(ep.Parameters) || len(ep.Parameters) > countSQLPlaceholders(id))
						canParamKey := !legacyRecorded(ep) && !readsQueryAttributes(q) && !extraBind
						if !canParamKey {
							keys = appendKey(keys, executeParamSkipKey(stmtFold))
						} else if pk, ok := executeParamKey(stmtFold, ep.Parameters); ok {
							keys = appendKey(keys, pk)
						} else {
							keys = appendKey(keys, executeParamSkipKey(stmtFold))
						}
					}
				}
			}
		}
	}
	var hasHS, hasInitDB, hasChUser, hasPrep bool
	for i := range m.Spec.MySQLRequests {
		switch pkt := m.Spec.MySQLRequests[i].Message.(type) {
		case *mysql.HandshakeResponse41Packet, mysql.HandshakeResponse41Packet:
			hasHS = true
		case *mysql.InitDBPacket, mysql.InitDBPacket:
			hasInitDB = true
		case *mysql.ChangeUserPacket, mysql.ChangeUserPacket:
			hasChUser = true
		case *mysql.StmtPreparePacket:
			hasPrep = true
			if pkt != nil {
				if id := sqlStatementIdentity(pkt.Query); id != "" {
					keys = appendKey(keys, mysqlPrepExactKeyPrefix+id)
				}
			}
		case mysql.StmtPreparePacket:
			hasPrep = true
			if id := sqlStatementIdentity(pkt.Query); id != "" {
				keys = appendKey(keys, mysqlPrepExactKeyPrefix+id)
			}
		case *mysql.QueryPacket:
			if pkt != nil && isMySQLUseDBQuery(pkt.Query) {
				hasInitDB = true
			}
		case mysql.QueryPacket:
			if isMySQLUseDBQuery(pkt.Query) {
				hasInitDB = true
			}
		}
	}
	if hasHS {
		keys = append(keys, mysqlConnHSKey)
	}
	if hasInitDB {
		keys = append(keys, mysqlConnInitDBKey)
	}
	if hasChUser {
		keys = append(keys, mysqlConnChUserKey)
	}
	if hasPrep {
		keys = append(keys, mysqlConnPrepKey)
	}
	if len(m.Spec.ReqBodyNoise) > 0 {
		keys = append(keys, mysqlReqBodyNoiseKey)
	}
	if mysqlMockHasRequestMaskOrNoise(m) {
		keys = append(keys, mysqlWholeMockNoiseKey)
	}
	return keys
}

// mysqlColdCacheRequestKeys builds request keys and a non-secret call shape
// for integrations.ColdCacheReadPool from a live read-only MySQL command.
func mysqlColdCacheRequestKeys(req mysql.Request, decodeCtx *wire.DecodeContext) (keys []string, callShape string) {
	if req.Header == nil {
		return nil, ""
	}
	switch req.Header.Type {
	case comQuery:
		qp, ok := req.Message.(*mysql.QueryPacket)
		if !ok || qp == nil {
			return nil, ""
		}
		id := sqlStatementIdentity(qp.Query)
		if id == "" {
			return nil, ""
		}
		return []string{queryIndexKey(id)}, sqlLogShape(qp.Query)
	case comStmtExecute:
		ep, ok := req.Message.(*mysql.StmtExecutePacket)
		if !ok || ep == nil {
			return nil, ""
		}
		var q string
		if decodeCtx != nil {
			q = decodeCtx.StmtIDToQuery[ep.StatementID]
		}
		if q == "" {
			q = req.StoredQuery()
		}
		id := sqlStatementIdentity(q)
		if id == "" {
			// Legacy recordings (v3.6.x) did not persist the prepared query text
			// on COM_STMT_EXECUTE packets; index and look them up under a
			// dedicated unnamed bucket so keyed lookup never falls back to an
			// unkeyed walk.
			return []string{keyExecute + "<unnamed>"}, ""
		}
		if decodeCtx != nil {
			return []string{keyExecute + foldKey(id), keyExecute + "<unnamed>"}, sqlLogShape(q)
		}
		return []string{keyExecute + foldKey(id)}, sqlLogShape(q)
	case mysql.CommandStatusToString(mysql.COM_INIT_DB):
		return []string{mysqlConnInitDBKey}, "COM_INIT_DB"
	case comStmtPrepare:
		if sp, ok := req.Message.(*mysql.StmtPreparePacket); ok && sp != nil {
			if id := sqlStatementIdentity(sp.Query); id != "" {
				return []string{mysqlPrepExactKeyPrefix + id}, sqlLogShape(sp.Query)
			}
		}
		return []string{mysqlConnPrepKey}, "COM_STMT_PREPARE"
	default:
		return nil, ""
	}
}

// mysqlShapeRecordedSetKeys returns the models.RequestKeys bucket keys that
// hold every recording of req's SQL shape across the whole staged set.
func mysqlShapeRecordedSetKeys(req mysql.Request, liveSQL string, decodeCtx *wire.DecodeContext) []string {
	if req.Header == nil {
		return nil
	}
	switch req.Header.Type {
	case comQuery:
		q := liveSQL
		if q == "" {
			if qp, ok := req.Message.(*mysql.QueryPacket); ok && qp != nil {
				q = qp.Query
			}
		}
		id := sqlStatementIdentity(q)
		if id == "" {
			return nil
		}
		masked := maskSQLLiterals(id)
		if masked == "" {
			return nil
		}
		return []string{mysqlShapeQueryKeyPrefix + masked}
	case comStmtExecute:
		q := liveSQL
		if q == "" {
			if ep, ok := req.Message.(*mysql.StmtExecutePacket); ok && ep != nil && decodeCtx != nil {
				q = decodeCtx.StmtIDToQuery[ep.StatementID]
			}
			if q == "" {
				q = req.StoredQuery()
			}
		}
		id := sqlStatementIdentity(q)
		if id == "" {
			return []string{keyExecute + "<unnamed>"}
		}
		keys := make([]string, 0, 3)
		if masked := maskSQLLiterals(id); masked != "" {
			keys = appendKey(keys, mysqlShapeExecKeyPrefix+foldKey(masked))
		}
		keys = appendKey(keys, keyExecute+foldKey(id))
		keys = appendKey(keys, keyExecute+"<unnamed>")
		return keys
	default:
		return nil
	}
}

// mysqlColdCacheExactExecKeys builds parameter-narrowed request keys for exact
// COM_STMT_EXECUTE disk lookups (app-start, cold-cache read, and exact-set
// existence checks). Every single-request COM_STMT_EXECUTE mock is indexed
// under its parameter-hash bucket, its per-statement skip bucket, or the
// unnamed bucket, so exact lookup decodes only matching-parameter recordings.
func mysqlColdCacheExactExecKeys(req mysql.Request, decodeCtx *wire.DecodeContext) (keys []string, callShape string, paramKeyed bool) {
	if req.Header == nil || req.Header.Type != comStmtExecute {
		k, s := mysqlColdCacheRequestKeys(req, decodeCtx)
		return k, s, false
	}
	ep, ok := req.Message.(*mysql.StmtExecutePacket)
	if !ok || ep == nil {
		return nil, "", false
	}
	var q string
	liveStmtParams := -1
	if decodeCtx != nil {
		q = decodeCtx.StmtIDToQuery[ep.StatementID]
		if prep := decodeCtx.PreparedStatements[ep.StatementID]; prep != nil {
			liveStmtParams = int(prep.NumParams)
		}
	}
	if q == "" {
		q = req.StoredQuery()
	}
	id := sqlStatementIdentity(q)
	if id == "" {
		return []string{keyExecute + "<unnamed>"}, "", false
	}
	if !readsQueryAttributes(q) {
		stmtFold := foldKey(id)
		liveParams := executeOwnParameters(ep, liveStmtParams)
		if pk, ok := executeParamKey(stmtFold, liveParams); ok {
			return []string{pk, executeParamSkipKey(stmtFold), keyExecute + "<unnamed>"}, sqlLogShape(q), true
		}
	}
	k, s := mysqlColdCacheRequestKeys(req, decodeCtx)
	return k, s, false
}

// mysqlSetHasNoExactExecParamKey checks in O(1) (0 disk loads) whether the
// recorded set's key index has zero entries for this COM_STMT_EXECUTE's
// parameter-hash, skip, and unnamed buckets. When true, tryMySQLGiantExactPick
// cannot possibly find an exact match and callers skip straight to
// ShapeBucketIndex without decoding per-caller chunks.
func mysqlSetHasNoExactExecParamKey(mockDb integrations.MockMemDb, req mysql.Request, decodeCtx *wire.DecodeContext) bool {
	if mockDb == nil || req.Header == nil || req.Header.Type != comStmtExecute {
		return false
	}
	keys, _, paramKeyed := mysqlColdCacheExactExecKeys(req, decodeCtx)
	if !paramKeyed || len(keys) == 0 {
		return false
	}
	anyCand := false
	usedIdx, err := integrations.RangeAllRecordedSetByKeys(mockDb, models.MySQL, keys, func(_ string, _ func() (*models.Mock, error)) bool {
		anyCand = true
		return false
	})
	return err == nil && usedIdx && !anyCand
}

// mysqlSetHasNoExactQueryKey checks in O(1) (0 disk loads) whether the
// recorded set's key index has zero entries for this COM_QUERY's exact SQL
// statement identity. When true, no byte-equal COM_QUERY recording exists
// anywhere in the recorded set.
func mysqlSetHasNoExactQueryKey(mockDb integrations.MockMemDb, req mysql.Request, liveSQL string) bool {
	if mockDb == nil || req.Header == nil || req.Header.Type != comQuery {
		return false
	}
	q := liveSQL
	if q == "" {
		if qp, ok := req.Message.(*mysql.QueryPacket); ok && qp != nil {
			q = qp.Query
		}
	}
	id := sqlStatementIdentity(q)
	if id == "" {
		return false
	}
	anyCand := false
	usedIdx, err := integrations.RangeAllRecordedSetByKeys(mockDb, models.MySQL, []string{queryIndexKey(id)}, func(_ string, _ func() (*models.Mock, error)) bool {
		anyCand = true
		return false
	})
	return err == nil && usedIdx && !anyCand
}

// isMaskedLoginUser reports whether a recorded login username was replaced by
// secret masking (redaction placeholder or matching the recording's noise
// patterns). A masked login user is not a literal value to compare.
func isMaskedLoginUser(u string, noise []string) bool {
	u = strings.TrimSpace(u)
	if u == "" {
		return false
	}
	if u == "[REDACTED]" || u == "***" {
		return true
	}
	if len(noise) > 0 {
		if nc := util.NewNoiseChecker(noise); nc != nil && nc.IsNoisy(u) {
			return true
		}
	}
	return false
}

type mysqlConnUserSlot struct{}

type mysqlConnUserFlight struct {
	done chan struct{}
}

type mysqlConnStmtKey struct {
	connID string
	stmtID uint32
}

type mysqlConnUserIndex struct {
	mu        sync.Mutex
	built     bool
	rev       uint64
	bySetGen  bool
	inFlight  map[uint64]*mysqlConnUserFlight
	users     map[string]string           // connID -> authenticated HandshakeResponse41.Username
	masked    map[string]bool             // connID -> HandshakeResponse41.Username was masked by secret masking
	changed   map[string]bool             // connID -> COM_CHANGE_USER or conflicting users seen (fail closed)
	dbs       map[string]string           // connID -> HandshakeResponse41.Database / COM_INIT_DB schema
	dbChanged map[string]bool             // connID -> conflicting schemas seen on connection
	prepSQL   map[mysqlConnStmtKey]string // (connID, stmtID) -> COM_STMT_PREPARE query text
}

func mysqlConnUserCacheKey(mockDb integrations.MockMemDb) (key uint64, bySetGen bool, ok bool) {
	if mockDb == nil {
		return 0, false, false
	}
	rev, hasRev := integrations.OutsidePoolRevision(mockDb, models.MySQL)
	if !hasRev || rev == 0 {
		// Scoped views that hide OutsidePoolRevision or return rev=0 never
		// share a kept connID->user map on MockManager.
		return 0, false, false
	}
	if gen, hasGen := integrations.RecordedSetGenOf(mockDb); hasGen && gen != 0 && integrations.KeptGeneration(gen) {
		// Border views (heldScope with h.elsewhere() returning
		// ElsewhereGeneration) under exact serving see the same recorded set
		// as MockManager; key on RecordedSetGen so test borders never trigger
		// per-call full-set rescans. Multi-process mock-replay views
		// (MockReplaySession or non-exact scopedMockDb with non-kept rev)
		// never share a RecordedSetGen map across processes.
		if integrations.KeptGeneration(rev) || rev == integrations.RestagedGeneration ||
			(integrations.ExactServing(mockDb) && !integrations.MockReplaySession(mockDb)) {
			return gen, true, true
		}
	}
	if integrations.KeptGeneration(rev) {
		return rev, false, true
	}
	return 0, false, false
}

func (idx *mysqlConnUserIndex) invalidateIfStale(mockDb integrations.MockMemDb) bool {
	curKey, curByGen, ok := mysqlConnUserCacheKey(mockDb)
	idx.mu.Lock()
	if !idx.built {
		idx.mu.Unlock()
		return true
	}
	if !ok || curKey != idx.rev || curByGen != idx.bySetGen {
		idx.built = false
		idx.rev = 0
		idx.bySetGen = false
		idx.users = nil
		idx.masked = nil
		idx.changed = nil
		idx.dbs = nil
		idx.dbChanged = nil
		idx.prepSQL = nil
		idx.mu.Unlock()
		return true
	}
	idx.mu.Unlock()
	return false
}

func (idx *mysqlConnUserIndex) armWhenRestaged(mockDb integrations.MockMemDb) {
	target := unwrapMySQLRootMockDb(mockDb)
	if target == nil {
		target = mockDb
	}
	var inArm atomic.Bool
	inArm.Store(true)
	integrations.WhenRestaged(target, mysqlConnUserSlot{}, func() {
		if !idx.invalidateIfStale(target) && !inArm.Load() {
			idx.armWhenRestaged(target)
		}
	})
	inArm.Store(false)
	idx.invalidateIfStale(target)
}

type mysqlConnScanResult struct {
	users     map[string]string
	masked    map[string]bool
	changed   map[string]bool
	dbs       map[string]string
	dbChanged map[string]bool
	prepSQL   map[mysqlConnStmtKey]string
}

func scanMySQLConnUsers(mockDb integrations.MockMemDb, useRecordedSet bool) mysqlConnScanResult {
	res := mysqlConnScanResult{
		users:     make(map[string]string),
		masked:    make(map[string]bool),
		changed:   make(map[string]bool),
		dbs:       make(map[string]string),
		dbChanged: make(map[string]bool),
		prepSQL:   make(map[mysqlConnStmtKey]string),
	}
	recordUser := func(cid, u string, noise []string) {
		u = strings.TrimSpace(u)
		if u == "" {
			return
		}
		if isMaskedLoginUser(u, noise) {
			res.masked[cid] = true
			return
		}
		if prev, exists := res.users[cid]; exists && prev != u {
			res.changed[cid] = true
		} else {
			res.users[cid] = u
		}
	}
	recordDB := func(cid, db string) {
		db = strings.TrimSpace(db)
		if db == "" {
			return
		}
		if prev, exists := res.dbs[cid]; exists && !strings.EqualFold(prev, db) {
			res.dbChanged[cid] = true
		} else {
			res.dbs[cid] = db
		}
	}
	scanOne := func(m *models.Mock) {
		if m == nil || m.Kind != models.MySQL {
			return
		}
		cid := strings.TrimSpace(m.Spec.Metadata["connID"])
		if cid == "" {
			return
		}
		for _, mr := range m.Spec.MySQLRequests {
			switch pkt := mr.Message.(type) {
			case *mysql.HandshakeResponse41Packet:
				if pkt != nil {
					recordUser(cid, pkt.Username, m.Noise)
					recordDB(cid, pkt.Database)
				}
			case mysql.HandshakeResponse41Packet:
				recordUser(cid, pkt.Username, m.Noise)
				recordDB(cid, pkt.Database)
			case *mysql.InitDBPacket:
				if pkt != nil {
					recordDB(cid, pkt.Schema)
				}
			case mysql.InitDBPacket:
				recordDB(cid, pkt.Schema)
			case *mysql.ChangeUserPacket, mysql.ChangeUserPacket:
				res.changed[cid] = true
			case *mysql.StmtPreparePacket:
				if pkt != nil && pkt.Query != "" {
					for _, resp := range m.Spec.MySQLResponses {
						if okp, ok := resp.Message.(*mysql.StmtPrepareOkPacket); ok && okp != nil && okp.StatementID != 0 {
							res.prepSQL[mysqlConnStmtKey{connID: cid, stmtID: okp.StatementID}] = pkt.Query
							break
						}
					}
				}
			}
		}
	}
	scan := func(mocks []*models.Mock) {
		for _, m := range mocks {
			scanOne(m)
		}
	}
	visitedRange := false
	if useRecordedSet {
		usedIdx, keyErr := integrations.RangeRecordedSetByKeys(mockDb, models.MySQL, mysqlConnIndexKeys, func(_ string, load func() (*models.Mock, error)) bool {
			if m, err := load(); err == nil && m != nil {
				scanOne(m)
			}
			return true
		})
		if usedIdx && keyErr == nil {
			visitedRange = true
		} else if pinnedOK, pErr := integrations.RangeRecordedSetPinned(mockDb, models.MySQL, func(_ string, load func() (*models.Mock, error)) bool {
			visitedRange = true
			if m, err := load(); err == nil && m != nil {
				scanOne(m)
			}
			return true
		}); pErr == nil && pinnedOK {
			visitedRange = true
		} else if _, err := integrations.RangeRecordedSet(mockDb, models.MySQL, func(_ string, load func() (*models.Mock, error)) bool {
			visitedRange = true
			if m, err := load(); err == nil && m != nil {
				scanOne(m)
			}
			return true
		}); err != nil {
			visitedRange = false
		}
	}
	if !visitedRange {
		if mocks, err := mockDb.GetPerTestMocksInWindow(); err == nil {
			scan(mocks)
		}
		if mocks, err := mockDb.GetStartupMocks(); err == nil {
			scan(mocks)
		}
		if mocks, err := mockDb.GetSessionScopedMocks(); err == nil {
			scan(mocks)
		}
	}
	return res
}

func loadMySQLConnIndex(mockDb integrations.MockMemDb) (*mysqlConnUserIndex, *mysqlConnScanResult) {
	if mockDb == nil {
		return nil, nil
	}
	rev, bySetGen, canCache := mysqlConnUserCacheKey(mockDb)
	if !canCache {
		// Multi-process scoped views (KeptGeneration == false) or non-revisioned
		// stores never share a kept connID->user map across processes.
		res := scanMySQLConnUsers(mockDb, false)
		return nil, &res
	}
	keepDb := unwrapMySQLRootMockDb(mockDb)
	if keepDb == nil {
		keepDb = mockDb
	}
	v, ok := integrations.Keep(keepDb, mysqlConnUserSlot{}, func() any {
		return &mysqlConnUserIndex{}
	})
	if !ok {
		res := scanMySQLConnUsers(mockDb, false)
		return nil, &res
	}
	idx, ok := v.(*mysqlConnUserIndex)
	if !ok || idx == nil {
		return nil, nil
	}
	for {
		idx.mu.Lock()
		if idx.built && idx.rev == rev && idx.bySetGen == bySetGen {
			idx.mu.Unlock()
			return idx, nil
		}
		if f, waiting := idx.inFlight[rev]; waiting {
			idx.mu.Unlock()
			<-f.done
			continue
		}
		if idx.inFlight == nil {
			idx.inFlight = make(map[uint64]*mysqlConnUserFlight, 2)
		}
		f := &mysqlConnUserFlight{done: make(chan struct{})}
		idx.inFlight[rev] = f
		idx.mu.Unlock()
		defer func(k uint64, fl *mysqlConnUserFlight) {
			idx.mu.Lock()
			if cur, ok := idx.inFlight[k]; ok && cur == fl {
				delete(idx.inFlight, k)
			}
			close(fl.done)
			idx.mu.Unlock()
		}(rev, f)
		break
	}

	// Scan store outside idx.mu to avoid holding the index lock over store calls.
	scanDb := mockDb
	if bySetGen {
		scanDb = keepDb
	}
	res := scanMySQLConnUsers(scanDb, bySetGen)
	postRev, postByGen, postOK := mysqlConnUserCacheKey(mockDb)
	if postOK && postRev == rev && postByGen == bySetGen {
		idx.mu.Lock()
		idx.users = res.users
		idx.masked = res.masked
		idx.changed = res.changed
		idx.dbs = res.dbs
		idx.dbChanged = res.dbChanged
		idx.prepSQL = res.prepSQL
		idx.rev = postRev
		idx.bySetGen = postByGen
		idx.built = true
		idx.mu.Unlock()
		idx.armWhenRestaged(mockDb)
		return idx, nil
	}
	return nil, &res
}

func recordedLoginUserForMock(mockDb integrations.MockMemDb, cand *models.Mock) (string, bool, bool) {
	if cand == nil {
		return "", false, false
	}
	if u := strings.TrimSpace(cand.Spec.Metadata["user"]); u != "" {
		if isMaskedLoginUser(u, cand.Noise) {
			return "", true, false
		}
		return u, false, false
	}
	if u := strings.TrimSpace(cand.Spec.Metadata["username"]); u != "" {
		if isMaskedLoginUser(u, cand.Noise) {
			return "", true, false
		}
		return u, false, false
	}
	cid := strings.TrimSpace(cand.Spec.Metadata["connID"])
	if cid == "" || mockDb == nil {
		return "", false, false
	}
	idx, scan := loadMySQLConnIndex(mockDb)
	if scan != nil {
		if scan.changed[cid] {
			return "", false, true
		}
		return scan.users[cid], scan.masked[cid], false
	}
	if idx == nil {
		return "", false, false
	}
	idx.mu.Lock()
	ambig := idx.changed[cid]
	u := idx.users[cid]
	m := idx.masked[cid]
	idx.mu.Unlock()
	if ambig {
		return "", false, true
	}
	return u, m, false
}

func recordedConnDBForMock(mockDb integrations.MockMemDb, cand *models.Mock) string {
	if cand == nil || mockDb == nil {
		return ""
	}
	cid := strings.TrimSpace(cand.Spec.Metadata["connID"])
	if cid == "" {
		return ""
	}
	idx, scan := loadMySQLConnIndex(mockDb)
	if scan != nil {
		if scan.dbChanged[cid] {
			return ""
		}
		return scan.dbs[cid]
	}
	if idx == nil {
		return ""
	}
	idx.mu.Lock()
	ambig := idx.dbChanged[cid]
	db := idx.dbs[cid]
	idx.mu.Unlock()
	if ambig {
		return ""
	}
	return db
}

func recordedPreparedQueryForMock(mockDb integrations.MockMemDb, cand *models.Mock, stmtID uint32) string {
	if cand == nil || mockDb == nil || stmtID == 0 {
		return ""
	}
	cid := strings.TrimSpace(cand.Spec.Metadata["connID"])
	if cid == "" {
		return ""
	}
	key := mysqlConnStmtKey{connID: cid, stmtID: stmtID}
	idx, scan := loadMySQLConnIndex(mockDb)
	if scan != nil {
		return scan.prepSQL[key]
	}
	if idx == nil {
		return ""
	}
	idx.mu.Lock()
	q := idx.prepSQL[key]
	idx.mu.Unlock()
	return q
}

// mysqlColdCacheIdentityMatches enforces strict tenant/database/user isolation
// for cold-cache READ fallback (Contract Rule 3):
//   - If decodeCtx reports DatabaseUnknown or UsernameUnknown, fail closed.
//   - If either side names a database, both must match case-insensitively.
//   - Login user comes from the connection's HandshakeResponse41 (mapped via
//     connID for recorded candidates, falling back to Metadata user/username
//     when present); if either side names a user, both must match exactly.
func mysqlColdCacheIdentityMatches(
	mockDb integrations.MockMemDb,
	decodeCtx *wire.DecodeContext,
	cand *models.Mock,
	req *mysql.Request,
	liveSQL string,
) bool {
	if cand == nil {
		return false
	}
	// Reject candidate recordings taken inside an unknown database. Plain READs
	// recorded inside a transaction (e.g. autocommit=0 SQLAlchemy / Spring
	// @Transactional) are allowed because tryMySQLColdCacheRead already
	// excludes every WRITE and locking SELECT (FOR UPDATE / FOR SHARE).
	if strings.EqualFold(strings.TrimSpace(cand.Spec.Metadata["databaseUnknown"]), "true") {
		return false
	}
	// Never cross-serve a recording carrying secret/regex or body noise masks
	// across tests (prevents masked auth/tenant confusion).
	if mysqlMockHasRequestMaskOrNoise(cand) {
		return false
	}
	liveDB := ""
	liveUser := ""
	if decodeCtx != nil {
		if decodeCtx.DatabaseUnknown || decodeCtx.UsernameUnknown {
			return false
		}
		liveDB = strings.TrimSpace(decodeCtx.Database)
		liveUser = strings.TrimSpace(decodeCtx.Username)
	}
	candDB := strings.TrimSpace(cand.Spec.Metadata["database"])
	if candDB == "" && liveDB != "" {
		candDB, _ = mysqlRecordedDBAndUserWithConn(mockDb, cand, false)
	}
	if candDB == "" && mockDb != nil {
		candDB = recordedConnDBForMock(mockDb, cand)
	}
	if candDB != "" || liveDB != "" {
		if !strings.EqualFold(liveDB, candDB) {
			if mockDb == nil {
				return false
			}
			// Legacy recordings (pre-v3.8) omit database metadata; accept them
			// when the set does not mix multiple distinct databases. Queries
			// whose referenced tables are all explicitly schema-qualified are
			// independent of the connection's current default database.
			if candDB == "" {
				if mysqlSetHasMultipleRecordedDBs(mockDb) && !mysqlSQLAllTablesSchemaQualified(mysqlMockSQLText(cand)) {
					return false
				}
			} else if (liveDB == "" || mysqlSetHasRecordedDB(mockDb, liveDB)) && !mysqlSQLAllTablesSchemaQualified(mysqlMockSQLText(cand)) {
				return false
			}
		}
	}
	candPort := strings.TrimSpace(cand.Spec.Metadata["destPort"])
	livePort := ""
	if decodeCtx != nil {
		livePort = strings.TrimSpace(decodeCtx.DestPort)
	}
	if candPort != "" && livePort != "" && candPort != livePort {
		return false
	}
	candUser, candMasked, candAmbig := recordedLoginUserForMock(mockDb, cand)
	if candAmbig {
		return false
	}
	liveMasked := isMaskedLoginUser(liveUser, nil)
	if liveUser == "" && decodeCtx != nil && decodeCtx.Bound != nil {
		boundUser, boundMasked, boundAmbig := recordedLoginUserForMock(mockDb, decodeCtx.Bound)
		if boundAmbig {
			return false
		}
		liveUser = boundUser
		liveMasked = liveMasked || boundMasked
	}
	// A login user masked by secret masking on either side is not a literal
	// value to compare: never refuse when a single masked login fits.
	if !candMasked && !liveMasked && (candUser != "" || liveUser != "") {
		if liveUser == "" || candUser == "" {
			if mockDb == nil {
				return false
			}
		} else if liveUser != candUser {
			if mockDb == nil {
				return false
			}
			if mysqlSetIsLiveUser(mockDb, candUser) &&
				mysqlUsersSeeDifferentDataOn(mockDb, req, decodeCtx, liveSQL, cand, liveUser, candUser) {
				return false
			}
		}
	}
	return true
}

// tryMySQLColdCacheRead attempts an exact-match, non-consuming cold-cache READ
// fallback via integrations.ColdCacheReadPool strictly AFTER primary matching
// and OwnRepeat checks. Enforces all four mandatory parser contract rules:
//  1. READ-only: strictly gated on !mysqlCommandIsWrite (plain READs inside a
//     transaction / autocommit=0 are allowed; writes and FOR UPDATE/SHARE never).
//  2. Non-consuming & no mock retention across calls.
//  3. Database/user/tenant isolation (fail closed on mismatch or unknown DB/user).
//  4. Records hits via integrations.RecordColdCacheRead (notice + prune keep).
func tryMySQLColdCacheRead(
	ctx context.Context,
	logger *zap.Logger,
	req mysql.Request,
	mockDb integrations.MockMemDb,
	decodeCtx *wire.DecodeContext,
	noiseEngine *mocknoise.Engine,
	userBodyNoise map[string][]string,
	restaged func() bool,
) (*mysql.Response, bool) {
	if mockDb == nil || !mysqlExactMatching(mockDb) || integrations.IsOutsideTest(mockDb) {
		return nil, false
	}
	if restaged != nil && restaged() {
		return nil, false
	}
	if decodeCtx != nil && (decodeCtx.DatabaseUnknown || decodeCtx.UsernameUnknown) {
		return nil, false
	}
	if mysqlCommandIsWrite(req, decodeCtx) {
		return nil, false
	}
	var keys []string
	var callShape string
	if req.Header != nil && req.Header.Type == comStmtExecute {
		keys, callShape, _ = mysqlColdCacheExactExecKeys(req, decodeCtx)
	} else {
		keys, callShape = mysqlColdCacheRequestKeys(req, decodeCtx)
	}
	if len(keys) == 0 {
		return nil, false
	}
	set, ok := integrations.ColdCacheReadPool(mockDb, models.MySQL, keys)
	if !ok || len(set.Candidates) == 0 {
		return nil, false
	}
	return matchMySQLColdCacheSet(ctx, logger, req, mockDb, decodeCtx, noiseEngine, userBodyNoise, set, callShape, restaged)
}

// matchMySQLColdCacheSet walks set in priority order (set.ForEachOrdered),
// loading each candidate lazily, enforcing READ-only + tenant/DB/user isolation
// + exact request equality, failing closed on any Load() error or restage, never
// consuming or retaining the loaded *models.Mock, and recording hits via
// integrations.RecordColdCacheRead.
func matchMySQLColdCacheSet(
	ctx context.Context,
	logger *zap.Logger,
	req mysql.Request,
	mockDb integrations.MockMemDb,
	decodeCtx *wire.DecodeContext,
	noiseEngine *mocknoise.Engine,
	userBodyNoise map[string][]string,
	set integrations.ColdCacheSet,
	callShape string,
	restaged func() bool,
) (*mysql.Response, bool) {
	if decodeCtx != nil && (decodeCtx.DatabaseUnknown || decodeCtx.UsernameUnknown) {
		return nil, false
	}
	if mysqlCommandIsWrite(req, decodeCtx) {
		return nil, false
	}
	if req.Header == nil || len(set.Candidates) == 0 {
		return nil, false
	}

	var liveQueryObj liveQuery
	var liveExecObj liveExecStatement
	liveStatementParams := -1
	liveStmtQuery := ""
	switch req.Header.Type {
	case comQuery:
		qp, _ := req.Message.(*mysql.QueryPacket)
		if qp == nil {
			return nil, false
		}
		liveQueryObj = liveQuery{identity: sqlStatementIdentity(qp.Query)}
	case comStmtExecute:
		ep, _ := req.Message.(*mysql.StmtExecutePacket)
		if ep == nil {
			return nil, false
		}
		if decodeCtx != nil {
			if prep := decodeCtx.PreparedStatements[ep.StatementID]; prep != nil {
				liveStatementParams = int(prep.NumParams)
			}
			liveStmtQuery = strings.TrimSpace(decodeCtx.StmtIDToQuery[ep.StatementID])
		}
		if liveStmtQuery == "" {
			liveStmtQuery = strings.TrimSpace(req.StoredQuery())
		}
		liveExecObj = newLiveExecStatement(liveStmtQuery)
		if liveExecObj.identity == "" {
			return nil, false
		}
	default:
		return nil, false
	}

	// Cold-cache READ requires exact unmasked equality: do not pass user body
	// noise that could excuse tenant/auth predicates across tests.
	gate := newStrictGate(nil, logger, req.Header.Type, &req.PacketBundle, liveStatementParams, liveStmtQuery, nil)

	var (
		matchedResp *mysql.Response
		winner      integrations.ColdCacheCandidate
		found       bool
		loadFailed  bool
	)

	set.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
		if (ctx != nil && ctx.Err() != nil) || (restaged != nil && restaged()) {
			return false
		}
		m, err := c.Load()
		if err != nil {
			// Contract rule: fail closed on Load() error; never fall through
			// to a lower-priority candidate.
			loadFailed = true
			return false
		}
		if restaged != nil && restaged() {
			return false
		}
		if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) != 1 || len(m.Spec.MySQLResponses) == 0 {
			return true
		}
		if skippedAtCommandPhase(m) || mysqlResponseHasIncompleteExchange(m) {
			return true
		}
		if !mysqlColdCacheIdentityMatches(mockDb, decodeCtx, m, &req, liveStmtQuery) {
			return true
		}
		rec := m.Spec.MySQLRequests[0]
		if rec.Header == nil || rec.Header.Type != req.Header.Type {
			return true
		}
		if !gate.allows(m) {
			return true
		}
		switch req.Header.Type {
		case comQuery:
			exact, _, _ := matchQueryLive(logger, rec.PacketBundle, req.PacketBundle, &liveQueryObj, func(b mysql.PacketBundle) string {
				if qp, ok := b.Message.(*mysql.QueryPacket); ok && qp != nil {
					return qp.Query
				}
				return ""
			})
			if !exact {
				return true
			}
			if !gate.allowsLiterals(m) {
				return true
			}
		case comStmtExecute:
			recQuery := strings.TrimSpace(rec.StoredQuery())
			if recQuery == "" && mockDb != nil {
				if ep, ok := rec.Message.(*mysql.StmtExecutePacket); ok && ep != nil {
					recQuery = strings.TrimSpace(recordedPreparedQueryForMock(mockDb, m, ep.StatementID))
				}
			}
			if recQuery == "" {
				return true
			}
			exact, _, _ := matchStmtExecuteLive(logger, rec.PacketBundle, req.PacketBundle, recQuery, liveExecObj, liveStatementParams, m.Name, nil)
			if !exact {
				return true
			}
		default:
			return true
		}
		// Copy response value; NEVER retain *models.Mock across calls and
		// NEVER consume m through any delete/update/used door.
		respCopy := m.Spec.MySQLResponses[0]
		matchedResp = &respCopy
		winner = c
		found = true
		return false
	})

	if loadFailed || !found || matchedResp == nil || (restaged != nil && restaged()) {
		return nil, false
	}
	if first := integrations.RecordColdCacheRead(mockDb, models.MySQL, callShape, winner.OwnerTest, winner.Name); first && logger != nil {
		logger.Info("mysql replay notice: cold-cache READ "+integrations.FormatColdCacheReadMessage(winner.OwnerTest),
			zap.String("statement", callShape),
			zap.String("mockName", winner.Name),
			zap.String("ownerTest", winner.OwnerTest))
	}
	return matchedResp, true
}

// tryMySQLWholeSetExactBareReceiptWrite confirms a byte-equal write whose
// recorded answer is a bare OK receipt (LastInsertID == 0, empty Info and
// Payload) after normal unused-recording matching finds no own match:
//   - If all matching bare-OK recordings share the same AffectedRows count,
//     confirm without consuming any recording.
//   - If AffectedRows counts differ (e.g. a batch cleanup loop returning
//     3, 2, 0 or 1000, 1000, 0), the present pause / open test consumes its own
//     recordings first in recorded order; once spent, repeat the last recorded
//     receipt of that row (typically 0). When borrowed from another pause (own
//     pause has none), return that pause's last recorded receipt without
//     consuming any of its recordings.
func tryMySQLWholeSetExactBareReceiptWrite(
	ctx context.Context,
	logger *zap.Logger,
	req mysql.Request,
	mockDb integrations.MockMemDb,
	decodeCtx *wire.DecodeContext,
	outside bool,
	restaged func() bool,
) (*mysql.Response, bool) {
	resp, ok := resolveMySQLWholeSetExactBareReceiptWrite(ctx, logger, req, mockDb, decodeCtx, outside, nil, restaged)
	if !ok || resp == nil {
		return nil, false
	}
	return bindPreparedStmtResponse(logger, logger != nil && logger.Core().Enabled(zap.DebugLevel), req, resp, decodeCtx), true
}

func resolveMySQLWholeSetExactBareReceiptWrite(
	ctx context.Context,
	logger *zap.Logger,
	req mysql.Request,
	mockDb integrations.MockMemDb,
	decodeCtx *wire.DecodeContext,
	outside bool,
	matchedOther *models.Mock,
	restaged func() bool,
) (*mysql.Response, bool) {
	_, resp, ok := resolveMySQLWholeSetExactBareReceiptWriteMock(ctx, logger, req, mockDb, decodeCtx, outside, matchedOther, restaged)
	return resp, ok
}

func resolveMySQLWholeSetExactBareReceiptWriteMock(
	ctx context.Context,
	logger *zap.Logger,
	req mysql.Request,
	mockDb integrations.MockMemDb,
	decodeCtx *wire.DecodeContext,
	outside bool,
	matchedOther *models.Mock,
	restaged func() bool,
) (*models.Mock, *mysql.Response, bool) {
	if mockDb == nil || !mysqlExactMatching(mockDb) || integrations.MockReplaySession(mockDb) {
		return nil, nil, false
	}
	if restaged != nil && restaged() {
		return nil, nil, false
	}
	if decodeCtx != nil && (decodeCtx.DatabaseUnknown || decodeCtx.UsernameUnknown) {
		return nil, nil, false
	}
	if req.Header == nil || (req.Header.Type != comQuery && req.Header.Type != comStmtExecute) {
		return nil, nil, false
	}
	if !mysqlCommandIsWrite(req, decodeCtx) {
		return nil, nil, false
	}

	var keys []string
	var liveQueryObj liveQuery
	var liveExecObj liveExecStatement
	liveStatementParams := -1
	liveStmtQuery := ""
	switch req.Header.Type {
	case comQuery:
		qp, _ := req.Message.(*mysql.QueryPacket)
		if qp == nil {
			return nil, nil, false
		}
		liveStmtQuery = strings.TrimSpace(qp.Query)
		liveQueryObj = liveQuery{identity: sqlStatementIdentity(qp.Query)}
		keys, _ = mysqlColdCacheRequestKeys(req, decodeCtx)
	case comStmtExecute:
		ep, _ := req.Message.(*mysql.StmtExecutePacket)
		if ep == nil {
			return nil, nil, false
		}
		if decodeCtx != nil {
			if prep := decodeCtx.PreparedStatements[ep.StatementID]; prep != nil {
				liveStatementParams = int(prep.NumParams)
			}
			liveStmtQuery = strings.TrimSpace(decodeCtx.StmtIDToQuery[ep.StatementID])
		}
		if liveStmtQuery == "" {
			liveStmtQuery = strings.TrimSpace(req.StoredQuery())
		}
		liveExecObj = newLiveExecStatement(liveStmtQuery)
		if liveExecObj.identity == "" {
			return nil, nil, false
		}
		keys, _, _ = mysqlColdCacheExactExecKeys(req, decodeCtx)
	default:
		return nil, nil, false
	}

	hasMarkedSibling := false
	if !outside {
		hasMarkedSibling = mysqlOpenTestHasLearnedMarkOnShape(mockDb, req.Header.Type, liveStmtQuery)
	}

	curPause, sched, hasSched := integrations.CurrentPauseIndex(mockDb)
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}

	type bareReceiptCand struct {
		mock     *models.Mock
		resp     mysql.Response
		aff      uint64
		pause    int
		hasPause bool
		own      bool
	}
	var cands []bareReceiptCand
	seenPtr := make(map[*models.Mock]struct{}, 8)
	seenName := make(map[string]struct{}, 8)
	loadFailed := false

	visit := func(m *models.Mock) bool {
		if (ctx != nil && ctx.Err() != nil) || (restaged != nil && restaged()) {
			return false
		}
		if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) != 1 || len(m.Spec.MySQLResponses) == 0 {
			return true
		}
		if _, dup := seenPtr[m]; dup {
			return true
		}
		if m.Name != "" {
			if _, dup := seenName[m.Name]; dup {
				return true
			}
		}
		if skippedAtCommandPhase(m) || mysqlResponseHasIncompleteExchange(m) {
			return true
		}
		aff, okAff := mysqlBareOKReceiptAffectedRows(&m.Spec.MySQLResponses[0])
		if !okAff {
			return true
		}
		var isOwn bool
		var recPause int
		var okRP bool
		if outside {
			if mysqlOutsideWriteBelongsToAnyTest(mockDb, m) {
				return true
			}
			if !hasSched || sched == nil {
				return true
			}
			recPause, okRP = integrations.RecordingPauseIndex(sched, m)
			if !okRP {
				return true
			}
			isOwn = recPause == curPause
		} else {
			isOwn = integrations.OwnedByOpenTest(mockDb, m)
			if !isOwn {
				if !hasMarkedSibling || !mysqlOutsideWriteBelongsToAnyTestSetWide(mockDb, m) {
					return true
				}
			}
		}
		if !mysqlColdCacheIdentityMatches(mockDb, decodeCtx, m, &req, liveStmtQuery) {
			return true
		}
		rec := m.Spec.MySQLRequests[0]
		if rec.Header == nil || rec.Header.Type != req.Header.Type {
			return true
		}
		switch req.Header.Type {
		case comQuery:
			exact, _, _ := matchQueryLive(logger, rec.PacketBundle, req.PacketBundle, &liveQueryObj, func(b mysql.PacketBundle) string {
				if qp, ok := b.Message.(*mysql.QueryPacket); ok && qp != nil {
					return qp.Query
				}
				return ""
			})
			if !exact {
				return true
			}
		case comStmtExecute:
			recQuery := strings.TrimSpace(rec.StoredQuery())
			if recQuery == "" && mockDb != nil {
				if ep, ok := rec.Message.(*mysql.StmtExecutePacket); ok && ep != nil {
					recQuery = strings.TrimSpace(recordedPreparedQueryForMock(mockDb, m, ep.StatementID))
				}
			}
			if recQuery == "" {
				return true
			}
			exact, _, _ := matchStmtExecuteLive(logger, rec.PacketBundle, req.PacketBundle, recQuery, liveExecObj, liveStatementParams, m.Name, nil)
			if !exact {
				return true
			}
		default:
			return true
		}
		seenPtr[m] = struct{}{}
		if m.Name != "" {
			seenName[m.Name] = struct{}{}
		}
		cands = append(cands, bareReceiptCand{
			mock:     m,
			resp:     m.Spec.MySQLResponses[0],
			aff:      aff,
			pause:    recPause,
			hasPause: okRP,
			own:      isOwn,
		})
		return true
	}

	usedIdx := false
	if len(keys) > 0 {
		u, err := integrations.RangeAllRecordedSetByKeys(rootDb, models.MySQL, keys, func(_ string, load func() (*models.Mock, error)) bool {
			m, lErr := load()
			if lErr != nil {
				loadFailed = true
				return false
			}
			return visit(m)
		})
		if err != nil {
			loadFailed = true
		}
		usedIdx = u
	}
	if !usedIdx && !loadFailed {
		ranged, err := integrations.RangeAllRecordedSet(rootDb, func(_ string, load func() (*models.Mock, error)) bool {
			m, lErr := load()
			if lErr != nil {
				loadFailed = true
				return false
			}
			return visit(m)
		})
		if err != nil {
			loadFailed = true
		}
		if !ranged && !loadFailed {
			if f, err := rootDb.GetPerTestMocksInWindow(); err == nil {
				for _, m := range f {
					if !visit(m) {
						break
					}
				}
			}
			if st, err := rootDb.GetStartupMocks(); err == nil {
				for _, m := range st {
					if !visit(m) {
						break
					}
				}
			}
			if ss, err := rootDb.GetSessionScopedMocks(); err == nil {
				for _, m := range ss {
					if !visit(m) {
						break
					}
				}
			}
		}
	}
	if matchedOther != nil && !loadFailed {
		_ = visit(matchedOther)
	}
	if loadFailed || len(cands) == 0 || (restaged != nil && restaged()) {
		return nil, nil, false
	}

	sort.SliceStable(cands, func(i, j int) bool {
		a, b := cands[i].mock, cands[j].mock
		if a.TestModeInfo.SortOrder > 0 && b.TestModeInfo.SortOrder > 0 && a.TestModeInfo.SortOrder != b.TestModeInfo.SortOrder {
			return a.TestModeInfo.SortOrder < b.TestModeInfo.SortOrder
		}
		if !a.Spec.ReqTimestampMock.Equal(b.Spec.ReqTimestampMock) {
			return a.Spec.ReqTimestampMock.Before(b.Spec.ReqTimestampMock)
		}
		return a.Name < b.Name
	})

	allSame := true
	for i := 1; i < len(cands); i++ {
		if cands[i].aff != cands[0].aff {
			allSame = false
			break
		}
	}

	var ownCands []bareReceiptCand
	var otherCands []bareReceiptCand
	for _, c := range cands {
		if c.own {
			ownCands = append(ownCands, c)
		} else {
			otherCands = append(otherCands, c)
		}
	}

	var chosen *bareReceiptCand
	if outside {
		if allSame {
			if len(ownCands) > 0 {
				chosen = &ownCands[0]
			} else if matchedOther != nil {
				for i := range otherCands {
					if otherCands[i].mock == matchedOther || (matchedOther.Name != "" && otherCands[i].mock.Name == matchedOther.Name) {
						chosen = &otherCands[i]
						break
					}
				}
				if chosen == nil && len(otherCands) > 0 {
					chosen = &otherCands[0]
				}
			} else if len(otherCands) > 0 {
				chosen = &otherCands[0]
			}
		} else if len(ownCands) > 0 {
			// Receipts differ and present pause's own recordings are used up:
			// repeat the last recorded receipt of the present pause (e.g. 0).
			chosen = &ownCands[len(ownCands)-1]
		} else if len(otherCands) > 0 {
			// Borrowed from another pause (present pause has none): return that
			// pause's last recorded receipt without consuming its recordings.
			targetPause := otherCands[0].pause
			if matchedOther != nil && hasSched && sched != nil {
				if rp, okRP := integrations.RecordingPauseIndex(sched, matchedOther); okRP {
					targetPause = rp
				}
			}
			for i := len(otherCands) - 1; i >= 0; i-- {
				if otherCands[i].pause == targetPause {
					chosen = &otherCands[i]
					break
				}
			}
			if chosen == nil {
				chosen = &otherCands[len(otherCands)-1]
			}
		}
	} else {
		if len(ownCands) > 0 {
			ownDiff := false
			for i := 1; i < len(ownCands); i++ {
				if ownCands[i].aff != ownCands[0].aff {
					ownDiff = true
					break
				}
			}
			if ownDiff {
				chosen = &ownCands[len(ownCands)-1]
			} else if hasMarkedSibling {
				chosen = &ownCands[0]
			}
		} else if hasMarkedSibling && len(otherCands) > 0 {
			if allSame {
				chosen = &otherCands[0]
			} else {
				chosen = &otherCands[len(otherCands)-1]
			}
		}
	}
	if chosen == nil {
		return nil, nil, false
	}
	if chosen.mock != nil && chosen.mock.Name != "" {
		_ = integrations.RecordColdCacheRead(mockDb, models.MySQL, "", "", chosen.mock.Name)
	}
	respCopy := chosen.resp
	return chosen.mock, &respCopy, true
}
