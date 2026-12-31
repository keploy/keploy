package replayer

import (
	"bytes"
	"encoding/json"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	// vitesslog must load before any vitess code logs: see that package.
	_ "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/vitesslog"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"vitess.io/vitess/go/vt/sqlparser"
)

const (
	winKeyQueryExact  = "Q\x00"
	winKeyQueryMask   = "QM\x00"
	winKeyQueryStruct = "QS\x00"
	winKeyQueryCoarse = "QC\x00"
	winKeyQueryParam  = "QP\x00"
	winKeyExecExact   = "E\x00"
	winKeyExecMask    = "EM\x00"
	winKeyExecStruct  = "ES\x00"
	winKeyExecCoarse  = "EC\x00"
	winKeyExecParam   = "EP\x00"

	mysqlWindowMaxParamKeys    = 16
	mysqlWindowMinParamValLen  = 6
	mysqlWindowMaxParamValLen  = 128
	mysqlWindowMaxJSONParamLen = 16 << 10
)

const (
	maxMySQLWindowParsedEntries   = 4096
	maxMySQLWindowParsedBytes     = 2 << 20
	maxMySQLWindowParsedSingleSQL = 16 << 10
)

type mysqlWindowParsedKeys struct {
	structSig string
	coarseKey string
}

var (
	mysqlWindowParsedMu    sync.RWMutex
	mysqlWindowParsedCache = make(map[string]mysqlWindowParsedKeys, 256)
	mysqlWindowParsedBytes int
	mysqlWindowParseCount  atomic.Int64
)

func init() {
	integrations.RegisterWindowKeyExtractor(models.MySQL, extractMySQLWindowKeys)
	integrations.RegisterWindowIngestAccumulator(models.MySQL, func() integrations.WindowIngestAccumulator {
		return &mysqlPoolPlacesAccumulator{}
	})
}

type mysqlPoolPlacesAccumulator struct {
	sum placesSum
}

func (a *mysqlPoolPlacesAccumulator) Add(m *models.Mock) {
	a.sum.add(placesOf(m))
}

func (a *mysqlPoolPlacesAccumulator) Result() any {
	return a.sum.p
}

// extractMySQLWindowKeys classifies a MySQL mock for Pass-2 unfiltered disk
// windowing. Handshake, config, session, connection, PREPARE, CLOSE, RESET,
// utility commands, legacy-encoded packets, unnamed EXECUTEs, session-control
// statements, and @@var probes stay permanently pinned resident. Data COM_QUERY
// and named COM_STMT_EXECUTE mocks are indexed under {Q, QM, QS, QC} /
// {E, EM, ES, EC} matching matchQueryLive and matchStmtExecuteLive.
func extractMySQLWindowKeys(m *models.Mock) (windowKeys []string, pinned bool, protoFlags uint8) {
	if m == nil || len(m.Spec.MySQLRequests) == 0 {
		return nil, true, 0
	}
	if hasConfigTag(m) || m.TestModeInfo.Lifetime == models.LifetimeConnection {
		return nil, true, 0
	}
	if len(m.Spec.MySQLRequests) > 1 {
		return nil, true, 0
	}
	r := &m.Spec.MySQLRequests[0]
	if r.Header == nil {
		return nil, true, 0
	}
	switch r.Header.Type {
	case comQuery:
		qp, ok := r.Message.(*mysql.QueryPacket)
		if !ok || qp == nil {
			return nil, true, 0
		}
		if legacyRecordedQuery(qp) || isSessionControlStatement(qp.Query) || strings.Contains(qp.Query, "@@") {
			return nil, true, 0
		}
		if _, isSysVar := parseSingleSystemVarRead(qp.Query); isSysVar {
			return nil, true, 0
		}
		keys := mysqlQueryWindowKeys(qp.Query, true)
		if pkeys := mysqlQueryLiteralSubKeys(qp.Query); len(pkeys) > 0 {
			keys = append(keys, pkeys...)
		}
		return keys, false, 0

	case comStmtExecute:
		ep, ok := r.Message.(*mysql.StmtExecutePacket)
		if !ok || ep == nil || legacyRecorded(ep) {
			return nil, true, 0
		}
		q := r.StoredQuery()
		if q == "" {
			// Unnamed EXECUTE requires PREPARE correlation across pool; keep pinned.
			return nil, true, 0
		}
		keys := mysqlExecWindowKeys(q, true)
		if pkeys := mysqlExecParamSubKeys(q, ep.Parameters); len(pkeys) > 0 {
			keys = append(keys, pkeys...)
		}
		return keys, false, 0

	default:
		// Handshake, COM_STMT_PREPARE, COM_STMT_CLOSE, COM_STMT_RESET,
		// COM_RESET_CONNECTION, COM_INIT_DB, COM_PING, COM_STATISTICS,
		// COM_DEBUG, COM_STMT_SEND_LONG_DATA, etc. stay pinned resident.
		return nil, true, 0
	}
}

func mysqlQueryWindowKeys(query string, includeCoarse bool) []string {
	id := sqlStatementIdentity(query)
	if id == "" {
		return nil
	}
	keys := make([]string, 0, 4)
	keys = appendKey(keys, winKeyQueryExact+id)
	keys = appendKey(keys, winKeyQueryMask+maskSQLLiterals(id))
	isDML := isDMLIdentity(id)
	if isDML || includeCoarse {
		pk := mysqlWindowParsedKeysCached(id, isDML)
		if isDML && pk.structSig != "" {
			keys = appendKey(keys, winKeyQueryStruct+pk.structSig)
		}
		if includeCoarse && pk.coarseKey != "" {
			keys = appendKey(keys, winKeyQueryCoarse+pk.coarseKey)
		}
	}
	return keys
}

func mysqlExecWindowKeys(query string, includeCoarse bool) []string {
	id := sqlStatementIdentity(query)
	if id == "" {
		return nil
	}
	keys := make([]string, 0, 4)
	keys = appendKey(keys, winKeyExecExact+foldKey(id))
	keys = appendKey(keys, winKeyExecMask+foldKey(maskSQLLiterals(id)))
	isDML := isDMLIdentity(id)
	if isDML || includeCoarse {
		pk := mysqlWindowParsedKeysCached(id, isDML)
		if isDML && pk.structSig != "" {
			keys = appendKey(keys, winKeyExecStruct+pk.structSig)
		}
		if includeCoarse && pk.coarseKey != "" {
			keys = appendKey(keys, winKeyExecCoarse+pk.coarseKey)
		}
	}
	return keys
}

// maskSQLForWindowParse rewrites inline literals in a single lexical pass to
// parseable constant tokens (1 for numeric literals, empty single-quoted
// strings for string literals, x'00' for hex string literals, b'0' for bit
// string literals) so the resulting SQL can be parsed once per masked shape
// and cached safely. Backquoted identifiers and double-quoted tokens are
// copied verbatim so tokens like ?n/?s or ANSI_QUOTES identifiers are never
// altered.
func maskSQLForWindowParse(sql string) string {
	var b strings.Builder
	b.Grow(len(sql))
	var lastByte byte
	hasLast := false
	writeByte := func(c byte) {
		b.WriteByte(c)
		lastByte = c
		hasLast = true
	}
	writeString := func(s string) {
		if len(s) == 0 {
			return
		}
		b.WriteString(s)
		lastByte = s[len(s)-1]
		hasLast = true
	}

	for i := 0; i < len(sql); {
		c := sql[i]
		switch {
		case c == '`':
			j := scanQuoted(sql, i, '`')
			writeString(sql[i:j])
			i = j

		case c == '"':
			j := scanQuoted(sql, i, '"')
			if j >= i+2 && sql[j-1] == '"' && precededBySQLKeywordFold(sql[:i], "INFILE") {
				writeString("''")
				i = j
				continue
			}
			writeString(sql[i:j])
			i = j

		case (c == 'x' || c == 'X') && i+1 < len(sql) && sql[i+1] == '\'' && (i == 0 || !isIdentByte(sql[i-1])):
			i = scanQuoted(sql, i+1, '\'')
			writeString("x'00'")

		case (c == 'b' || c == 'B') && i+1 < len(sql) && sql[i+1] == '\'' && (i == 0 || !isIdentByte(sql[i-1])):
			i = scanQuoted(sql, i+1, '\'')
			writeString("b'0'")

		case c == '\'':
			i = scanQuoted(sql, i, c)
			writeString("''")

		case c == '/' && i+1 < len(sql) && sql[i+1] == '*':
			if closeAt := strings.Index(sql[i+2:], "*/"); closeAt >= 0 {
				end := i + 2 + closeAt + 2
				writeString(sql[i:end])
				i = end
				continue
			}
			writeString(sql[i:])
			i = len(sql)

		case isLineCommentAt(sql, i):
			if nl := strings.IndexByte(sql[i:], '\n'); nl >= 0 {
				writeString(sql[i : i+nl+1])
				i += nl + 1
			} else {
				writeString(sql[i:])
				i = len(sql)
			}

		case c == '-' && i+2 < len(sql) && sql[i+1] == '.' && sql[i+2] >= '0' && sql[i+2] <= '9' &&
			isSignedNumericLiteralStart(sql[max(0, i-16):i+1]+"0", i-max(0, i-16)):
			j := scanNumericLiteral(sql, i+2)
			if j < len(sql) && isIdentByte(sql[j]) {
				writeByte(c)
				i++
				continue
			}
			if hasLast && isIdentByte(lastByte) {
				writeByte(' ')
			}
			writeByte('1')
			i = j

		case c == '.' && i+1 < len(sql) && sql[i+1] >= '0' && sql[i+1] <= '9' &&
			(i == 0 || (!isIdentByte(sql[i-1]) && sql[i-1] != '`' && sql[i-1] != ')')):
			j := scanNumericLiteral(sql, i+1)
			if j < len(sql) && isIdentByte(sql[j]) {
				writeByte(c)
				i++
				continue
			}
			writeByte('1')
			i = j

		case isSignedNumericLiteralStart(sql, i):
			j := scanSignedNumericLiteral(sql, i)
			if j < len(sql) && isIdentByte(sql[j]) {
				writeByte(c)
				i++
				continue
			}
			if hasLast && isIdentByte(lastByte) {
				writeByte(' ')
			}
			writeByte('1')
			i = j

		default:
			writeByte(c)
			i++
		}
	}
	return b.String()
}

// mysqlWindowParsedKeysCached computes and caches both the DML window
// structure signature (QS/ES) and the order-insensitive, table-name-agnostic
// coarse window key (QC/EC) from a SINGLE SQL parse of the parseable-masked
// statement text. Parse errors are cached under the same masked key so
// unparseable statements are not re-parsed on every recording.
func mysqlWindowParsedKeysCached(id string, isDML bool) mysqlWindowParsedKeys {
	if id == "" {
		return mysqlWindowParsedKeys{}
	}
	switch firstASCIIWordUpper(id) {
	case "SELECT", "INSERT", "UPDATE", "DELETE", "REPLACE", "CREATE", "DROP", "TRUNCATE", "WITH":
	default:
		return mysqlWindowParsedKeys{}
	}
	masked := maskSQLForWindowParse(id)
	mysqlWindowParsedMu.RLock()
	if cached, hit := mysqlWindowParsedCache[masked]; hit {
		mysqlWindowParsedMu.RUnlock()
		return cached
	}
	mysqlWindowParsedMu.RUnlock()

	parsed := parseMySQLWindowKeys(masked, isDML)
	if len(masked) <= maxMySQLWindowParsedSingleSQL &&
		len(parsed.structSig) <= maxMySQLWindowParsedSingleSQL &&
		len(parsed.coarseKey) <= maxMySQLWindowParsedSingleSQL {
		entryBytes := len(masked) + len(parsed.structSig) + len(parsed.coarseKey) + 64
		mysqlWindowParsedMu.Lock()
		if _, exists := mysqlWindowParsedCache[masked]; !exists {
			if len(mysqlWindowParsedCache) >= maxMySQLWindowParsedEntries || mysqlWindowParsedBytes+entryBytes > maxMySQLWindowParsedBytes {
				mysqlWindowParsedCache = make(map[string]mysqlWindowParsedKeys, 256)
				mysqlWindowParsedBytes = 0
			}
			mysqlWindowParsedCache[masked] = parsed
			mysqlWindowParsedBytes += entryBytes
		}
		mysqlWindowParsedMu.Unlock()
	}
	return parsed
}

func parseMySQLWindowKeys(masked string, isDML bool) (res mysqlWindowParsedKeys) {
	defer func() {
		if r := recover(); r != nil {
			res = mysqlWindowParsedKeys{}
		}
	}()
	p := getReadOnlyParser()
	if p == nil {
		return mysqlWindowParsedKeys{}
	}
	mysqlWindowParseCount.Add(1)
	stmt, err := p.Parse(masked)
	if err != nil {
		return mysqlWindowParsedKeys{}
	}
	if isDML {
		res.structSig = windowASTStructureSig(stmt)
	}
	res.coarseKey = computeMySQLCoarseWindowKeyFromStmt(stmt)
	return res
}

func windowASTStructureSig(stmt sqlparser.Statement) string {
	var parts []string
	err := sqlparser.Walk(func(node sqlparser.SQLNode) (bool, error) {
		parts = append(parts, reflect.TypeOf(node).String())
		return true, nil
	}, stmt)
	if err != nil || len(parts) == 0 {
		return ""
	}
	return querySigOf(strings.Join(parts, "->"))
}

func computeMySQLCoarseWindowKeyFromStmt(stmt sqlparser.Statement) (key string) {
	if c, isCommented := stmt.(sqlparser.Commented); isCommented {
		c.SetComments(nil)
	}

	// Normalize table names to positional sentinels (supporting SELECT, DML,
	// and CREATE/DROP/TRUNCATE DDL) so app-minted dated or UUID table names
	// share one coarse key.
	tableCount := 0
	origTableToSentinel := make(map[string]string, 4)
	normTableName := func(tn sqlparser.TableName) sqlparser.TableName {
		if tn.Name.IsEmpty() {
			return tn
		}
		origLow := strings.ToLower(tn.Name.String())
		sentinel, seen := origTableToSentinel[origLow]
		if !seen {
			sentinel = "__keploy_dyn_tbl_" + strconv.Itoa(tableCount)
			origTableToSentinel[origLow] = sentinel
			tableCount++
		}
		repl := tn
		if !repl.Qualifier.IsEmpty() {
			repl.Qualifier = sqlparser.NewIdentifierCS(strings.ToLower(repl.Qualifier.String()))
		}
		repl.Name = sqlparser.NewIdentifierCS(sentinel)
		return repl
	}

	// Handle DDL nodes with slice/field TableNames directly so every variant
	// of CREATE/DROP/TRUNCATE normalizes reliably.
	switch d := stmt.(type) {
	case *sqlparser.CreateTable:
		d.Table = normTableName(d.Table)
	case *sqlparser.DropTable:
		for i := range d.FromTables {
			d.FromTables[i] = normTableName(d.FromTables[i])
		}
	case *sqlparser.TruncateTable:
		d.Table = normTableName(d.Table)
	}

	// Rewrite remaining table names, mask inline literals and positional
	// placeholders uniformly (skipping DDL ColumnType length/scale literals),
	// and collapse unary minus around masked placeholders.
	rewritten := sqlparser.Rewrite(stmt, func(cursor *sqlparser.Cursor) bool {
		switch n := cursor.Node().(type) {
		case *sqlparser.ColumnType:
			return false
		case sqlparser.TableName:
			if !n.Name.IsEmpty() && !strings.HasPrefix(n.Name.String(), "__keploy_dyn_tbl_") {
				cursor.Replace(normTableName(n))
			}
		case *sqlparser.TableName:
			if n != nil && !n.Name.IsEmpty() && !strings.HasPrefix(n.Name.String(), "__keploy_dyn_tbl_") {
				repl := normTableName(*n)
				cursor.Replace(&repl)
			}
		case *sqlparser.Literal:
			cursor.Replace(sqlparser.NewArgument("kp"))
			return false
		case *sqlparser.Argument:
			cursor.Replace(sqlparser.NewArgument("kp"))
			return false
		}
		return true
	}, func(cursor *sqlparser.Cursor) bool {
		if u, ok := cursor.Node().(*sqlparser.UnaryExpr); ok && u.Operator == sqlparser.UMinusOp {
			if arg, isArg := u.Expr.(*sqlparser.Argument); isArg && arg.Name == "kp" {
				cursor.Replace(arg)
			}
		}
		return true
	})

	if len(origTableToSentinel) > 0 {
		_ = sqlparser.Walk(func(node sqlparser.SQLNode) (bool, error) {
			if col, ok := node.(*sqlparser.ColName); ok && col != nil && !col.Qualifier.Name.IsEmpty() {
				if sentinel, found := origTableToSentinel[strings.ToLower(col.Qualifier.Name.String())]; found {
					col.Qualifier.Name = sqlparser.NewIdentifierCS(sentinel)
				}
			}
			return true, nil
		}, rewritten)
	}

	// Canonicalize order-insensitive clauses (WHERE AND conjuncts, UPDATE SET
	// assignments, and explicit-column INSERT/REPLACE column/value lists).
	sortAllWhereAndExprsSafe(rewritten)
	_ = sqlparser.Walk(func(node sqlparser.SQLNode) (bool, error) {
		switch n := node.(type) {
		case *sqlparser.Update:
			sortUpdateExprsSafe(n.Exprs)
		case *sqlparser.Insert:
			sortInsertColumnsAndRowsForCoarseKey(n)
		}
		return true, nil
	}, rewritten)

	rendered := sqlparser.String(rewritten)
	if rendered == "" || strings.Contains(rendered, "AST node missing") {
		return ""
	}
	return foldKey(rendered)
}

func sortInsertColumnsAndRowsForCoarseKey(ins *sqlparser.Insert) {
	if ins == nil || len(ins.Columns) < 2 {
		return
	}
	n := len(ins.Columns)
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool {
		return ins.Columns[order[i]].Lowered() < ins.Columns[order[j]].Lowered()
	})
	sortedCols := make(sqlparser.Columns, n)
	for i, origIdx := range order {
		sortedCols[i] = ins.Columns[origIdx]
	}
	ins.Columns = sortedCols

	rows, ok := ins.Rows.(sqlparser.Values)
	if !ok {
		return
	}
	for rIdx, row := range rows {
		if len(row) != n {
			continue
		}
		sortedRow := make(sqlparser.ValTuple, n)
		for i, origIdx := range order {
			sortedRow[i] = row[origIdx]
		}
		rows[rIdx] = sortedRow
	}
}

// liveMySQLWindowKeys computes the primary window backstop keys ({Q, QM, QS}
// or {E, EM, ES}) for a live MySQL command. Non-data commands and pinned
// classes return nil because their matching recordings are permanently
// resident. Text queries carrying named query attributes (where readsLegacy is
// true) still compute their normal keys because non-legacy recordings are
// indexed on disk while true legacy recordings remain pinned in memory.
func liveMySQLWindowKeys(req mysql.Request, decodeCtx *wire.DecodeContext) []string {
	if req.Header == nil {
		return nil
	}
	switch req.Header.Type {
	case comQuery:
		qp, ok := req.Message.(*mysql.QueryPacket)
		if !ok || qp == nil || isSessionControlStatement(qp.Query) || strings.Contains(qp.Query, "@@") {
			return nil
		}
		if _, isSysVar := parseSingleSystemVarRead(qp.Query); isSysVar {
			return nil
		}
		return mysqlQueryWindowKeys(qp.Query, false)

	case comStmtExecute:
		ep, ok := req.Message.(*mysql.StmtExecutePacket)
		if !ok || ep == nil || decodeCtx == nil || decodeCtx.StmtIDToQuery == nil {
			return nil
		}
		q := strings.TrimSpace(decodeCtx.StmtIDToQuery[ep.StatementID])
		if q == "" {
			return nil
		}
		return mysqlExecWindowKeys(q, false)
	}
	return nil
}

var mysqlNarrowProbeDisabled atomic.Bool

func mysqlWindowIsDateLike(v string) bool {
	if len(v) == 10 && v[4] == '-' && v[7] == '-' {
		for _, i := range []int{0, 1, 2, 3, 5, 6, 8, 9} {
			if v[i] < '0' || v[i] > '9' {
				return false
			}
		}
		return true
	}
	if len(v) >= 19 && v[4] == '-' && v[7] == '-' && (v[10] == 'T' || v[10] == 't' || v[10] == ' ') && v[13] == ':' && v[16] == ':' {
		for _, i := range []int{0, 1, 2, 3, 5, 6, 8, 9, 11, 12, 14, 15, 17, 18} {
			if v[i] < '0' || v[i] > '9' {
				return false
			}
		}
		return true
	}
	return false
}

func mysqlDecodeJSONObject(raw []byte) (map[string]any, bool) {
	if len(raw) < 2 || len(raw) > mysqlWindowMaxJSONParamLen {
		return nil, false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil || len(doc) == 0 {
		return nil, false
	}
	return doc, true
}

func appendMySQLJSONSubKeysTracked(out []string, prefix string, doc map[string]any) ([]string, map[string]string, map[string]struct{}) {
	if len(out) >= mysqlWindowMaxParamKeys || len(doc) == 0 {
		return out, nil, nil
	}
	var keyToPath map[string]string
	var covered map[string]struct{}
	var walk func(path string, obj map[string]any, depth int)
	walk = func(path string, obj map[string]any, depth int) {
		if depth > 2 || len(out) >= mysqlWindowMaxParamKeys {
			return
		}
		keys := make([]string, 0, len(obj))
		for k := range obj {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if len(out) >= mysqlWindowMaxParamKeys {
				return
			}
			full := k
			if path != "" {
				full = path + "." + k
			}
			switch v := obj[k].(type) {
			case string:
				sv := strings.TrimSpace(v)
				if len(sv) >= mysqlWindowMinParamValLen && len(sv) <= mysqlWindowMaxParamValLen {
					fk := prefix + full + "\x00" + sv
					out = append(out, fk)
					if covered == nil {
						covered = make(map[string]struct{}, 4)
						keyToPath = make(map[string]string, 4)
					}
					covered[full] = struct{}{}
					keyToPath[fk] = full
				}
			case json.Number:
				sv := v.String()
				if len(sv) >= mysqlWindowMinParamValLen && len(sv) <= mysqlWindowMaxParamValLen {
					fk := prefix + full + "\x00" + sv
					out = append(out, fk)
					if covered == nil {
						covered = make(map[string]struct{}, 4)
						keyToPath = make(map[string]string, 4)
					}
					covered[full] = struct{}{}
					keyToPath[fk] = full
				}
			case map[string]any:
				if depth < 2 {
					walk(full, v, depth+1)
				}
			}
		}
	}
	walk("", doc, 1)
	return out, keyToPath, covered
}

func appendMySQLJSONSubKeys(out []string, prefix string, raw []byte) []string {
	if len(out) >= mysqlWindowMaxParamKeys {
		return out
	}
	doc, ok := mysqlDecodeJSONObject(raw)
	if !ok {
		return out
	}
	out, _, _ = appendMySQLJSONSubKeysTracked(out, prefix, doc)
	return out
}

func mysqlParamScalarString(v any) (string, uint8, bool) {
	// kind: 1 = string/bytes, 2 = integer
	switch tv := v.(type) {
	case string:
		return tv, 1, true
	case []byte:
		return string(tv), 1, true
	case int64:
		return strconv.FormatInt(tv, 10), 2, true
	case uint64:
		return strconv.FormatUint(tv, 10), 2, true
	case int:
		return strconv.Itoa(tv), 2, true
	default:
		return "", 0, false
	}
}

func mysqlExecParamSubKeys(query string, params []mysql.Parameter) []string {
	if len(params) == 0 {
		return nil
	}
	id := sqlStatementIdentity(query)
	if id == "" {
		return nil
	}
	base := winKeyExecParam + foldKey(id) + "\x00p"
	var out []string
	for i, p := range params {
		if len(out) >= mysqlWindowMaxParamKeys {
			break
		}
		s, _, ok := mysqlParamScalarString(p.Value)
		if !ok {
			continue
		}
		sv := strings.TrimSpace(s)
		if sv == "" {
			continue
		}
		pPrefix := base + strconv.Itoa(i)
		if sv[0] == '{' {
			out = appendMySQLJSONSubKeys(out, pPrefix+".", []byte(sv))
			continue
		}
		if len(sv) >= mysqlWindowMinParamValLen && len(sv) <= mysqlWindowMaxParamValLen {
			out = append(out, pPrefix+"\x00"+sv)
		}
	}
	return out
}

// mysqlQueryLiteralSegments splits query into alternating non-literal SQL
// skeleton segments (len = len(lits)+1) and unescaped single-quoted string
// literals, matching the exact lexical scan used by mysqlQueryLiteralSubKeys.
// Returns ok=false on an unterminated quote.
func mysqlQueryLiteralSegments(query string) (segs []string, lits []string, ok bool) {
	segStart := 0
	for i := 0; i < len(query); i++ {
		if query[i] != '\'' {
			continue
		}
		segs = append(segs, query[segStart:i])
		start := i + 1
		var buf strings.Builder
		closed := false
		for j := start; j < len(query); j++ {
			if query[j] == '\\' && j+1 < len(query) {
				buf.WriteByte(query[j+1])
				j++
				continue
			}
			if query[j] == '\'' {
				if j+1 < len(query) && query[j+1] == '\'' {
					buf.WriteByte('\'')
					j++
					continue
				}
				i = j
				closed = true
				break
			}
			buf.WriteByte(query[j])
		}
		if !closed {
			return nil, nil, false
		}
		lits = append(lits, buf.String())
		segStart = i + 1
	}
	segs = append(segs, query[segStart:])
	return segs, lits, true
}

func mysqlQueryLiteralSubKeys(query string) []string {
	id := sqlStatementIdentity(query)
	if id == "" {
		return nil
	}
	base := winKeyQueryParam + maskSQLLiterals(id) + "\x00"
	var out []string
	for i := 0; i < len(query) && len(out) < mysqlWindowMaxParamKeys; i++ {
		if query[i] != '\'' {
			continue
		}
		start := i + 1
		var buf strings.Builder
		closed := false
		for j := start; j < len(query); j++ {
			if query[j] == '\\' && j+1 < len(query) {
				buf.WriteByte(query[j+1])
				j++
				continue
			}
			if query[j] == '\'' {
				if j+1 < len(query) && query[j+1] == '\'' {
					buf.WriteByte('\'')
					j++
					continue
				}
				i = j
				closed = true
				break
			}
			buf.WriteByte(query[j])
		}
		if !closed {
			break
		}
		sv := strings.TrimSpace(buf.String())
		if sv == "" {
			continue
		}
		if sv[0] == '{' {
			out = appendMySQLJSONSubKeys(out, base, []byte(sv))
			continue
		}
		if len(sv) >= mysqlWindowMinParamValLen && len(sv) <= mysqlWindowMaxParamValLen {
			out = append(out, base+sv)
		}
	}
	return out
}

func mysqlJSONValueEqual(a, b any) bool {
	switch av := a.(type) {
	case nil:
		return b == nil
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	case string:
		bv, ok := b.(string)
		return ok && av == bv
	case json.Number:
		bv, ok := b.(json.Number)
		return ok && av.String() == bv.String()
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !mysqlJSONValueEqual(av[i], bv[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for k, v := range av {
			rv, exists := bv[k]
			if !exists || !mysqlJSONValueEqual(v, rv) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func mysqlJSONUncoveredEqual(prefix string, liveMap, recMap map[string]any, covered, present map[string]struct{}) bool {
	if len(liveMap) != len(recMap) {
		return false
	}
	for k, lv := range liveMap {
		rv, exists := recMap[k]
		if !exists {
			return false
		}
		full := k
		if prefix != "" {
			full = prefix + "." + k
		}
		if _, isCovered := covered[full]; isCovered {
			if _, isPresent := present[full]; isPresent {
				if !mysqlJSONValueEqual(lv, rv) {
					return false
				}
				continue
			}
			switch lvT := lv.(type) {
			case string:
				rvT, ok := rv.(string)
				if !ok {
					return false
				}
				rsv := strings.TrimSpace(rvT)
				if len(rsv) < mysqlWindowMinParamValLen || len(rsv) > mysqlWindowMaxParamValLen {
					return false
				}
				if mysqlWindowIsDateLike(strings.TrimSpace(lvT)) != mysqlWindowIsDateLike(rsv) {
					return false
				}
			case json.Number:
				rvN, ok := rv.(json.Number)
				if !ok {
					return false
				}
				rsv := rvN.String()
				if len(rsv) < mysqlWindowMinParamValLen || len(rsv) > mysqlWindowMaxParamValLen {
					return false
				}
			default:
				return false
			}
			continue
		}
		if lm, okL := lv.(map[string]any); okL {
			rm, okR := rv.(map[string]any)
			if !okR || !mysqlJSONUncoveredEqual(full, lm, rm, covered, present) {
				return false
			}
			continue
		}
		if !mysqlJSONValueEqual(lv, rv) {
			return false
		}
	}
	return true
}

func mysqlParamValueEqual(a, b mysql.Parameter) bool {
	if a.Type != b.Type || a.Unsigned != b.Unsigned || a.Name != b.Name {
		return false
	}
	if a.Value == nil && b.Value == nil {
		return true
	}
	if a.Value == nil || b.Value == nil {
		return false
	}
	switch av := a.Value.(type) {
	case []byte:
		switch bv := b.Value.(type) {
		case []byte:
			return bytes.Equal(av, bv)
		case string:
			return string(av) == bv
		default:
			return false
		}
	case string:
		switch bv := b.Value.(type) {
		case string:
			return av == bv
		case []byte:
			return av == string(bv)
		default:
			return false
		}
	default:
		return reflect.DeepEqual(a.Value, b.Value)
	}
}

type mysqlNarrowPlan struct {
	cmdType         string
	cohortKey       string
	narrowKey       string
	narrowKeys      []string
	narrowKeyToVal  map[string]string
	narrowTotal     int
	presentLiveKeys map[string]struct{}
	wideKeys        map[string]struct{}

	// COM_STMT_EXECUTE state
	stmtFold             string
	liveParams           []mysql.Parameter
	coveredParam         []bool
	coveredParamKind     []uint8
	presentParam         []bool
	wideParam            []bool
	liveParamJSON        []map[string]any
	liveParamJSONCovered []map[string]struct{}
	liveParamJSONPresent []map[string]struct{}
	liveParamJSONWide    []map[string]struct{}

	// COM_QUERY state
	maskedQuery        string
	liveSegs           []string
	liveLits           []string
	coveredLit         []bool
	presentLit         []bool
	wideLit            []bool
	liveLitJSON        []map[string]any
	liveLitJSONCovered []map[string]struct{}
	liveLitJSONPresent []map[string]struct{}
	liveLitJSONWide    []map[string]struct{}
}

// mysqlBuildNarrowPlan probes ALL extracted live MySQL parameter/literal
// sub-keys against compactKeyIndex (zero disk reads), records every live
// sub-key with >=1 indexed entry (even when >64), and picks the narrowest key
// in [1, 64]. Fails closed (nil) when disabled, unsupported, legacy/attributed,
// no key qualifies, or the index overflowed.
func mysqlBuildNarrowPlan(mockDb integrations.MockMemDb, req mysql.Request, decodeCtx *wire.DecodeContext) *mysqlNarrowPlan {
	if mysqlNarrowProbeDisabled.Load() || req.Header == nil {
		return nil
	}
	const maxNarrow = 64
	switch req.Header.Type {
	case comStmtExecute:
		ep, ok := req.Message.(*mysql.StmtExecutePacket)
		if !ok || ep == nil || legacyRecorded(ep) || decodeCtx == nil || decodeCtx.StmtIDToQuery == nil {
			return nil
		}
		q := strings.TrimSpace(decodeCtx.StmtIDToQuery[ep.StatementID])
		if readsQueryAttributes(q) {
			return nil
		}
		id := sqlStatementIdentity(q)
		if id == "" {
			return nil
		}
		params := ep.Parameters
		if decodeCtx.PreparedStatements != nil {
			if prep := decodeCtx.PreparedStatements[ep.StatementID]; prep != nil && int(prep.NumParams) >= 0 && int(prep.NumParams) < len(params) {
				params = params[:prep.NumParams]
			}
		}
		if len(params) == 0 {
			return nil
		}
		stmtFold := foldKey(id)
		base := winKeyExecParam + stmtFold + "\x00p"
		n := len(params)
		plan := &mysqlNarrowPlan{
			cmdType:              comStmtExecute,
			cohortKey:            winKeyExecExact + stmtFold,
			stmtFold:             stmtFold,
			liveParams:           params,
			coveredParam:         make([]bool, n),
			coveredParamKind:     make([]uint8, n),
			presentParam:         make([]bool, n),
			wideParam:            make([]bool, n),
			liveParamJSON:        make([]map[string]any, n),
			liveParamJSONCovered: make([]map[string]struct{}, n),
			liveParamJSONPresent: make([]map[string]struct{}, n),
			liveParamJSONWide:    make([]map[string]struct{}, n),
		}
		type keyRef struct {
			idx      int
			jsonPath string
		}
		var subKeys []string
		keyRefs := make(map[string][]keyRef, mysqlWindowMaxParamKeys)
		for i, p := range params {
			if len(subKeys) >= mysqlWindowMaxParamKeys {
				break
			}
			s, kind, okS := mysqlParamScalarString(p.Value)
			if !okS {
				continue
			}
			sv := strings.TrimSpace(s)
			if sv == "" {
				continue
			}
			pPrefix := base + strconv.Itoa(i)
			if sv[0] == '{' {
				if doc, okJ := mysqlDecodeJSONObject([]byte(sv)); okJ {
					nextKeys, k2p, cov := appendMySQLJSONSubKeysTracked(subKeys, pPrefix+".", doc)
					subKeys = nextKeys
					plan.liveParamJSON[i] = doc
					plan.liveParamJSONCovered[i] = cov
					for fk, jp := range k2p {
						keyRefs[fk] = append(keyRefs[fk], keyRef{idx: i, jsonPath: jp})
					}
				}
				continue
			}
			if len(sv) >= mysqlWindowMinParamValLen && len(sv) <= mysqlWindowMaxParamValLen {
				fk := pPrefix + "\x00" + sv
				subKeys = append(subKeys, fk)
				plan.coveredParam[i] = true
				plan.coveredParamKind[i] = kind
				keyRefs[fk] = append(keyRefs[fk], keyRef{idx: i})
			}
		}
		if len(subKeys) == 0 {
			return nil
		}
		bestKey, present, okSel := integrations.SelectNarrowWindowKeys(mockDb, models.MySQL, subKeys, maxNarrow)
		if !okSel {
			return nil
		}
		seenKey := make(map[string]struct{}, len(subKeys))
		for _, k := range subKeys {
			if _, isPres := present[k]; !isPres {
				continue
			}
			if _, dup := seenKey[k]; dup {
				continue
			}
			seenKey[k] = struct{}{}
			for _, ref := range keyRefs[k] {
				if ref.jsonPath != "" {
					if plan.liveParamJSONPresent[ref.idx] == nil {
						plan.liveParamJSONPresent[ref.idx] = make(map[string]struct{}, 4)
					}
					plan.liveParamJSONPresent[ref.idx][ref.jsonPath] = struct{}{}
				} else {
					plan.presentParam[ref.idx] = true
				}
			}
			cnt, okCnt := integrations.WindowKeyIndexCount(mockDb, models.MySQL, k)
			if okCnt && cnt >= 1 && cnt <= maxNarrow {
				plan.narrowKeys = append(plan.narrowKeys, k)
				plan.narrowTotal += cnt
				if plan.narrowKeyToVal == nil {
					plan.narrowKeyToVal = make(map[string]string, 4)
				}
				if idx := strings.LastIndexByte(k, 0); idx >= 0 && idx+1 < len(k) {
					plan.narrowKeyToVal[k] = k[idx+1:]
				}
			} else {
				if plan.wideKeys == nil {
					plan.wideKeys = make(map[string]struct{}, 4)
				}
				plan.wideKeys[k] = struct{}{}
				for _, ref := range keyRefs[k] {
					if ref.jsonPath != "" {
						if plan.liveParamJSONWide[ref.idx] == nil {
							plan.liveParamJSONWide[ref.idx] = make(map[string]struct{}, 4)
						}
						plan.liveParamJSONWide[ref.idx][ref.jsonPath] = struct{}{}
					} else {
						plan.wideParam[ref.idx] = true
					}
				}
			}
		}
		plan.narrowKey = bestKey
		plan.presentLiveKeys = present
		return plan

	case comQuery:
		qp, ok := req.Message.(*mysql.QueryPacket)
		if !ok || qp == nil || legacyRecordedQuery(qp) || readsLegacy(qp) || readsQueryAttributes(qp.Query) || isSessionControlStatement(qp.Query) || strings.Contains(qp.Query, "@@") {
			return nil
		}
		if _, isSysVar := parseSingleSystemVarRead(qp.Query); isSysVar {
			return nil
		}
		id := sqlStatementIdentity(qp.Query)
		if id == "" {
			return nil
		}
		segs, lits, okSeg := mysqlQueryLiteralSegments(qp.Query)
		if !okSeg || len(lits) == 0 {
			return nil
		}
		masked := maskSQLLiterals(id)
		base := winKeyQueryParam + masked + "\x00"
		n := len(lits)
		plan := &mysqlNarrowPlan{
			cmdType:            comQuery,
			cohortKey:          winKeyQueryMask + masked,
			maskedQuery:        masked,
			liveSegs:           segs,
			liveLits:           lits,
			coveredLit:         make([]bool, n),
			presentLit:         make([]bool, n),
			wideLit:            make([]bool, n),
			liveLitJSON:        make([]map[string]any, n),
			liveLitJSONCovered: make([]map[string]struct{}, n),
			liveLitJSONPresent: make([]map[string]struct{}, n),
			liveLitJSONWide:    make([]map[string]struct{}, n),
		}
		type keyRef struct {
			idx      int
			jsonPath string
		}
		var subKeys []string
		keyRefs := make(map[string][]keyRef, mysqlWindowMaxParamKeys)
		for i, lit := range lits {
			if len(subKeys) >= mysqlWindowMaxParamKeys {
				break
			}
			sv := strings.TrimSpace(lit)
			if sv == "" {
				continue
			}
			if sv[0] == '{' {
				if doc, okJ := mysqlDecodeJSONObject([]byte(sv)); okJ {
					nextKeys, k2p, cov := appendMySQLJSONSubKeysTracked(subKeys, base, doc)
					subKeys = nextKeys
					plan.liveLitJSON[i] = doc
					plan.liveLitJSONCovered[i] = cov
					for fk, jp := range k2p {
						keyRefs[fk] = append(keyRefs[fk], keyRef{idx: i, jsonPath: jp})
					}
				}
				continue
			}
			if len(sv) >= mysqlWindowMinParamValLen && len(sv) <= mysqlWindowMaxParamValLen {
				fk := base + sv
				subKeys = append(subKeys, fk)
				plan.coveredLit[i] = true
				keyRefs[fk] = append(keyRefs[fk], keyRef{idx: i})
			}
		}
		if len(subKeys) == 0 {
			return nil
		}
		bestKey, present, okSel := integrations.SelectNarrowWindowKeys(mockDb, models.MySQL, subKeys, maxNarrow)
		if !okSel {
			return nil
		}
		seenKey := make(map[string]struct{}, len(subKeys))
		for _, k := range subKeys {
			if _, isPres := present[k]; !isPres {
				continue
			}
			if _, dup := seenKey[k]; dup {
				continue
			}
			seenKey[k] = struct{}{}
			for _, ref := range keyRefs[k] {
				if ref.jsonPath != "" {
					if plan.liveLitJSONPresent[ref.idx] == nil {
						plan.liveLitJSONPresent[ref.idx] = make(map[string]struct{}, 4)
					}
					plan.liveLitJSONPresent[ref.idx][ref.jsonPath] = struct{}{}
				} else {
					plan.presentLit[ref.idx] = true
				}
			}
			cnt, okCnt := integrations.WindowKeyIndexCount(mockDb, models.MySQL, k)
			if okCnt && cnt >= 1 && cnt <= maxNarrow {
				plan.narrowKeys = append(plan.narrowKeys, k)
				plan.narrowTotal += cnt
				if plan.narrowKeyToVal == nil {
					plan.narrowKeyToVal = make(map[string]string, 4)
				}
				if idx := strings.LastIndexByte(k, 0); idx >= 0 && idx+1 < len(k) {
					plan.narrowKeyToVal[k] = k[idx+1:]
				}
			} else {
				if plan.wideKeys == nil {
					plan.wideKeys = make(map[string]struct{}, 4)
				}
				plan.wideKeys[k] = struct{}{}
				for _, ref := range keyRefs[k] {
					if ref.jsonPath != "" {
						if plan.liveLitJSONWide[ref.idx] == nil {
							plan.liveLitJSONWide[ref.idx] = make(map[string]struct{}, 4)
						}
						plan.liveLitJSONWide[ref.idx][ref.jsonPath] = struct{}{}
					} else {
						plan.wideLit[ref.idx] = true
					}
				}
			}
		}
		plan.narrowKey = bestKey
		plan.presentLiveKeys = present
		return plan
	}
	return nil
}

func (p *mysqlNarrowPlan) matchesWithScope(mk *models.Mock, reqKeys map[string]struct{}, reqParam []bool, reqParamJSON []map[string]struct{}, reqLit []bool, reqLitJSON []map[string]struct{}) bool {
	if p == nil || mk == nil || len(mk.Spec.MySQLRequests) != 1 {
		return false
	}
	r := &mk.Spec.MySQLRequests[0]
	if r.Header == nil || r.Header.Type != p.cmdType {
		return false
	}
	switch p.cmdType {
	case comStmtExecute:
		rep, ok := r.Message.(*mysql.StmtExecutePacket)
		if !ok || rep == nil || legacyRecorded(rep) {
			return false
		}
		recQ := r.StoredQuery()
		if readsQueryAttributes(recQ) || foldKey(sqlStatementIdentity(recQ)) != p.stmtFold {
			return false
		}
		if len(rep.Parameters) != len(p.liveParams) {
			return false
		}
		if len(reqKeys) > 0 {
			recKeys := mysqlExecParamSubKeys(recQ, rep.Parameters)
			if len(recKeys) < len(reqKeys) {
				return false
			}
			recSet := make(map[string]struct{}, len(recKeys))
			for _, rk := range recKeys {
				recSet[rk] = struct{}{}
			}
			for lk := range reqKeys {
				if _, has := recSet[lk]; !has {
					return false
				}
			}
		}
		for i, lp := range p.liveParams {
			rp := rep.Parameters[i]
			if p.liveParamJSON[i] != nil {
				if lp.Type != rp.Type || lp.Unsigned != rp.Unsigned || lp.Name != rp.Name {
					return false
				}
				rs, rKind, okS := mysqlParamScalarString(rp.Value)
				if !okS || rKind != 1 {
					return false
				}
				recDoc, okJ := mysqlDecodeJSONObject([]byte(rs))
				if !okJ {
					return false
				}
				if !mysqlJSONUncoveredEqual("", p.liveParamJSON[i], recDoc, p.liveParamJSONCovered[i], reqParamJSON[i]) {
					return false
				}
				continue
			}
			if p.coveredParam[i] && !reqParam[i] {
				if lp.Type != rp.Type || lp.Unsigned != rp.Unsigned || lp.Name != rp.Name {
					return false
				}
				ls, _, _ := mysqlParamScalarString(lp.Value)
				rs, rKind, okS := mysqlParamScalarString(rp.Value)
				if !okS || rKind != p.coveredParamKind[i] {
					return false
				}
				rsv := strings.TrimSpace(rs)
				if len(rsv) < mysqlWindowMinParamValLen || len(rsv) > mysqlWindowMaxParamValLen || rsv[0] == '{' {
					return false
				}
				if rKind == 1 && mysqlWindowIsDateLike(strings.TrimSpace(ls)) != mysqlWindowIsDateLike(rsv) {
					return false
				}
				continue
			}
			if !mysqlParamValueEqual(lp, rp) {
				return false
			}
		}
		return true

	case comQuery:
		rqp, ok := r.Message.(*mysql.QueryPacket)
		if !ok || rqp == nil || legacyRecordedQuery(rqp) || readsLegacy(rqp) || readsQueryAttributes(rqp.Query) {
			return false
		}
		recID := sqlStatementIdentity(rqp.Query)
		if recID == "" || maskSQLLiterals(recID) != p.maskedQuery {
			return false
		}
		recSegs, recLits, okSeg := mysqlQueryLiteralSegments(rqp.Query)
		if !okSeg || len(recSegs) != len(p.liveSegs) || len(recLits) != len(p.liveLits) {
			return false
		}
		for i := range p.liveSegs {
			if recSegs[i] != p.liveSegs[i] {
				return false
			}
		}
		if len(reqKeys) > 0 {
			recKeys := mysqlQueryLiteralSubKeys(rqp.Query)
			if len(recKeys) < len(reqKeys) {
				return false
			}
			recSet := make(map[string]struct{}, len(recKeys))
			for _, rk := range recKeys {
				recSet[rk] = struct{}{}
			}
			for lk := range reqKeys {
				if _, has := recSet[lk]; !has {
					return false
				}
			}
		}
		for i, ll := range p.liveLits {
			rl := recLits[i]
			if p.liveLitJSON[i] != nil {
				recDoc, okJ := mysqlDecodeJSONObject([]byte(rl))
				if !okJ {
					return false
				}
				if !mysqlJSONUncoveredEqual("", p.liveLitJSON[i], recDoc, p.liveLitJSONCovered[i], reqLitJSON[i]) {
					return false
				}
				continue
			}
			if p.coveredLit[i] && !reqLit[i] {
				rsv := strings.TrimSpace(rl)
				if len(rsv) < mysqlWindowMinParamValLen || len(rsv) > mysqlWindowMaxParamValLen || rsv[0] == '{' {
					return false
				}
				if mysqlWindowIsDateLike(strings.TrimSpace(ll)) != mysqlWindowIsDateLike(rsv) {
					return false
				}
				continue
			}
			if ll != rl {
				return false
			}
		}
		return true
	}
	return false
}

// matches verifies BEFORE yielding/claiming that mk holds EVERY live sub-key
// value present in the index AND differs in no uncovered parameter, SQL
// skeleton segment, literal, or uncovered JSON field. Otherwise the narrow pass
// skips mk and falls through to the full path.
func (p *mysqlNarrowPlan) matches(mk *models.Mock, _ *wire.DecodeContext) bool {
	return p.matchesWithScope(mk, p.presentLiveKeys, p.presentParam, p.liveParamJSONPresent, p.presentLit, p.liveLitJSONPresent)
}

// matchesUnion verifies that mk holds EVERY wide (>64) live sub-key and differs
// in no uncovered parameter, SQL skeleton segment, literal, or uncovered JSON
// field, allowing differences only on colliding narrow sub-keys (<=64) and
// absent covered fields (with matching type, date-likeness, and length bounds).
func (p *mysqlNarrowPlan) matchesUnion(mk *models.Mock, _ *wire.DecodeContext) bool {
	return p.matchesWithScope(mk, p.wideKeys, p.wideParam, p.liveParamJSONWide, p.wideLit, p.liveLitJSONWide)
}

func (p *mysqlNarrowPlan) recSubKeys(mk *models.Mock) []string {
	if !p.inSameCohort(mk) {
		return nil
	}
	r := &mk.Spec.MySQLRequests[0]
	switch p.cmdType {
	case comStmtExecute:
		rep, ok := r.Message.(*mysql.StmtExecutePacket)
		if !ok || rep == nil || legacyRecorded(rep) {
			return nil
		}
		return mysqlExecParamSubKeys(r.StoredQuery(), rep.Parameters)
	case comQuery:
		rqp, ok := r.Message.(*mysql.QueryPacket)
		if !ok || rqp == nil || legacyRecordedQuery(rqp) || readsLegacy(rqp) {
			return nil
		}
		return mysqlQueryLiteralSubKeys(rqp.Query)
	}
	return nil
}

func (p *mysqlNarrowPlan) hasAnyNarrowKey(mk *models.Mock) bool {
	recKeys := p.recSubKeys(mk)
	for _, rk := range recKeys {
		for _, nk := range p.narrowKeys {
			if rk == nk {
				return true
			}
		}
	}
	return false
}

func (p *mysqlNarrowPlan) holdsAllKeys(mk *models.Mock, reqKeys []string) bool {
	if len(reqKeys) == 0 {
		return true
	}
	recKeys := p.recSubKeys(mk)
	if len(recKeys) < len(reqKeys) {
		return false
	}
	recSet := make(map[string]struct{}, len(recKeys))
	for _, rk := range recKeys {
		recSet[rk] = struct{}{}
	}
	for _, rk := range reqKeys {
		if _, has := recSet[rk]; !has {
			return false
		}
	}
	return true
}

func (p *mysqlNarrowPlan) inSameCohort(mk *models.Mock) bool {
	if p == nil || mk == nil || mk.Kind != models.MySQL || len(mk.Spec.MySQLRequests) != 1 {
		return false
	}
	r := &mk.Spec.MySQLRequests[0]
	if r.Header == nil || r.Header.Type != p.cmdType {
		return false
	}
	switch p.cmdType {
	case comStmtExecute:
		return foldKey(sqlStatementIdentity(r.StoredQuery())) == p.stmtFold
	case comQuery:
		rqp, ok := r.Message.(*mysql.QueryPacket)
		if !ok || rqp == nil {
			return false
		}
		recID := sqlStatementIdentity(rqp.Query)
		return recID != "" && maskSQLLiterals(recID) == p.maskedQuery
	}
	return false
}

func (p *mysqlNarrowPlan) hasNarrowKey(mk *models.Mock) bool {
	if !p.inSameCohort(mk) {
		return false
	}
	r := &mk.Spec.MySQLRequests[0]
	switch p.cmdType {
	case comStmtExecute:
		rep, ok := r.Message.(*mysql.StmtExecutePacket)
		if !ok || rep == nil || legacyRecorded(rep) {
			return false
		}
		for _, k := range mysqlExecParamSubKeys(r.StoredQuery(), rep.Parameters) {
			if k == p.narrowKey {
				return true
			}
		}
	case comQuery:
		rqp, ok := r.Message.(*mysql.QueryPacket)
		if !ok || rqp == nil || legacyRecordedQuery(rqp) || readsLegacy(rqp) {
			return false
		}
		for _, k := range mysqlQueryLiteralSubKeys(rqp.Query) {
			if k == p.narrowKey {
				return true
			}
		}
	}
	return false
}

// loadVerified streams p.narrowKey ONCE and verifies p.matches on EVERY
// candidate belonging to p.narrowKey (both off-heap and resident). When a
// single-key check fails only because two or more narrow keys (<=64 total)
// collide across different recordings (e.g. a weak call_no/request_id counter
// colliding while a strong customer UUID identifies the recording), it streams
// the union of all narrow keys once and accepts ONLY when every union member
// satisfies p.matchesUnion (all wide keys + uncovered fields match) and at
// least one unused candidate holds every strong narrow owner key. Otherwise it
// returns (nil, nil, false, false) so the caller executes the exact unmodified
// full/ShapeBucketIndex/GiantExactPick path.
func (p *mysqlNarrowPlan) loadVerified(
	mockDb integrations.MockMemDb,
	decodeCtx *wire.DecodeContext,
	startupTier []*models.Mock,
	resSessionTier []*models.Mock,
	isUsedName func(string) bool,
) (unused, used []*models.Mock, usedUnion bool, ok bool) {
	if p == nil || p.narrowKey == "" {
		return nil, nil, false, false
	}
	trySingle := func() ([]*models.Mock, []*models.Mock, bool) {
		seenResident := make(map[string]struct{}, len(startupTier)+len(resSessionTier))
		for _, mk := range startupTier {
			if mk == nil {
				continue
			}
			if mk.Name != "" {
				seenResident[mk.Name] = struct{}{}
			}
			if p.hasNarrowKey(mk) && !p.matches(mk, decodeCtx) {
				return nil, nil, false
			}
		}
		for _, mk := range resSessionTier {
			if mk == nil {
				continue
			}
			if mk.Name != "" {
				seenResident[mk.Name] = struct{}{}
			}
			if p.hasNarrowKey(mk) && !p.matches(mk, decodeCtx) {
				return nil, nil, false
			}
		}
		var u, d []*models.Mock
		allMatch := true
		err := integrations.StreamWindowOffHeapCohortPartitioned(
			mockDb,
			models.MySQL,
			[]string{p.narrowKey},
			64,
			isUsedName,
			func(chunk []*models.Mock) bool {
				for _, om := range chunk {
					if om == nil {
						continue
					}
					if om.Name != "" {
						if _, dup := seenResident[om.Name]; dup {
							continue
						}
					}
					if !p.matches(om, decodeCtx) {
						allMatch = false
						return false
					}
					u = append(u, om)
				}
				return true
			},
			nil,
			func(chunk []*models.Mock) bool {
				if !allMatch {
					return false
				}
				for _, om := range chunk {
					if om == nil {
						continue
					}
					if om.Name != "" {
						if _, dup := seenResident[om.Name]; dup {
							continue
						}
					}
					if !p.matches(om, decodeCtx) {
						allMatch = false
						return false
					}
					d = append(d, om)
				}
				return true
			},
		)
		if err != nil || !allMatch || (len(u) == 0 && len(d) == 0) {
			return nil, nil, false
		}
		return u, d, true
	}
	if u, d, okS := trySingle(); okS {
		return u, d, false, true
	}
	if len(p.narrowKeys) < 2 || p.narrowTotal > 64 {
		return nil, nil, false, false
	}
	if p.cohortKey != "" {
		if maxBoot, known := integrations.MaxStartupBootEpochOf(mockDb, integrations.StartupCutoffOf(mockDb), models.MySQL, p.cohortKey); !known || maxBoot > 0 {
			return nil, nil, false, false
		}
	}
	var strongNarrowKeys []string
	for _, nk := range p.narrowKeys {
		if integrations.IsStrongOutsideFieldValue(p.narrowKeyToVal[nk]) {
			strongNarrowKeys = append(strongNarrowKeys, nk)
		}
	}
	if len(strongNarrowKeys) == 0 {
		return nil, nil, false, false
	}
	seenResident := make(map[string]struct{}, len(startupTier)+len(resSessionTier))
	hasUnusedStrong := false
	checkResident := func(list []*models.Mock) bool {
		for _, mk := range list {
			if mk == nil {
				continue
			}
			if mk.Name != "" {
				seenResident[mk.Name] = struct{}{}
			}
			if !p.hasAnyNarrowKey(mk) {
				continue
			}
			if !p.matchesUnion(mk, decodeCtx) {
				return false
			}
			if !hasUnusedStrong && (isUsedName == nil || !isUsedName(mk.Name)) && p.holdsAllKeys(mk, strongNarrowKeys) {
				hasUnusedStrong = true
			}
		}
		return true
	}
	if !checkResident(startupTier) || !checkResident(resSessionTier) {
		return nil, nil, false, false
	}
	seenOffHeap := make(map[string]struct{}, p.narrowTotal)
	allMatch := true
	err := integrations.StreamWindowOffHeapCohortPartitioned(
		mockDb,
		models.MySQL,
		p.narrowKeys,
		64,
		isUsedName,
		func(chunk []*models.Mock) bool {
			for _, om := range chunk {
				if om == nil {
					continue
				}
				if om.Name != "" {
					if _, dup := seenResident[om.Name]; dup {
						continue
					}
					if _, dup := seenOffHeap[om.Name]; dup {
						continue
					}
					seenOffHeap[om.Name] = struct{}{}
				}
				if !p.matchesUnion(om, decodeCtx) {
					allMatch = false
					return false
				}
				if !hasUnusedStrong && p.holdsAllKeys(om, strongNarrowKeys) {
					hasUnusedStrong = true
				}
				unused = append(unused, om)
			}
			return true
		},
		nil,
		func(chunk []*models.Mock) bool {
			if !allMatch {
				return false
			}
			for _, om := range chunk {
				if om == nil {
					continue
				}
				if om.Name != "" {
					if _, dup := seenResident[om.Name]; dup {
						continue
					}
					if _, dup := seenOffHeap[om.Name]; dup {
						continue
					}
					seenOffHeap[om.Name] = struct{}{}
				}
				if !p.matchesUnion(om, decodeCtx) {
					allMatch = false
					return false
				}
				used = append(used, om)
			}
			return true
		},
	)
	if err != nil || !allMatch || !hasUnusedStrong || (len(unused) == 0 && len(used) == 0) {
		return nil, nil, false, false
	}
	return unused, used, true, true
}

// liveMySQLCoarseWindowKey returns the single coarse fallback key (QC or EC)
// for a live COM_QUERY or COM_STMT_EXECUTE, consulted only after the primary
// exact/masked keys did not match a recording.
func liveMySQLCoarseWindowKey(req mysql.Request, decodeCtx *wire.DecodeContext) string {
	if req.Header == nil {
		return ""
	}
	switch req.Header.Type {
	case comQuery:
		qp, ok := req.Message.(*mysql.QueryPacket)
		if !ok || qp == nil || isSessionControlStatement(qp.Query) || strings.Contains(qp.Query, "@@") {
			return ""
		}
		if _, isSysVar := parseSingleSystemVarRead(qp.Query); isSysVar {
			return ""
		}
		id := sqlStatementIdentity(qp.Query)
		if coarse := mysqlWindowParsedKeysCached(id, isDMLIdentity(id)).coarseKey; coarse != "" {
			return winKeyQueryCoarse + coarse
		}
	case comStmtExecute:
		ep, ok := req.Message.(*mysql.StmtExecutePacket)
		if !ok || ep == nil || decodeCtx == nil || decodeCtx.StmtIDToQuery == nil {
			return ""
		}
		q := strings.TrimSpace(decodeCtx.StmtIDToQuery[ep.StatementID])
		if q == "" {
			return ""
		}
		id := sqlStatementIdentity(q)
		if coarse := mysqlWindowParsedKeysCached(id, isDMLIdentity(id)).coarseKey; coarse != "" {
			return winKeyExecCoarse + coarse
		}
	}
	return ""
}
