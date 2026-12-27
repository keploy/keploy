package replayer

import (
	"sort"
	"strconv"
	"strings"
	"sync"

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
	winKeyExecExact   = "E\x00"
	winKeyExecMask    = "EM\x00"
	winKeyExecStruct  = "ES\x00"
	winKeyExecCoarse  = "EC\x00"
)

const (
	maxMySQLCoarseWinKeyEntries   = 4096
	maxMySQLCoarseWinKeyBytes     = 2 << 20
	maxMySQLCoarseWinKeySingleSQL = 16 << 10
)

var (
	mysqlCoarseWinKeyMu    sync.RWMutex
	mysqlCoarseWinKeyCache = make(map[string]string, 256)
	mysqlCoarseWinKeyBytes int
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
		return mysqlQueryWindowKeys(qp.Query, true), false, 0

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
		return mysqlExecWindowKeys(q, true), false, 0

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
	if sqlparser.IsDML(id) {
		if sig, err := getQueryStructureCached(id); err == nil && sig != "" {
			keys = appendKey(keys, winKeyQueryStruct+sig)
		}
	}
	if includeCoarse {
		if coarse := mysqlCoarseWindowKeyCached(id); coarse != "" {
			keys = appendKey(keys, winKeyQueryCoarse+coarse)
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
	if sqlparser.IsDML(id) {
		if sig, err := getQueryStructureCached(id); err == nil && sig != "" {
			keys = appendKey(keys, winKeyExecStruct+sig)
		}
	}
	if includeCoarse {
		if coarse := mysqlCoarseWindowKeyCached(id); coarse != "" {
			keys = appendKey(keys, winKeyExecCoarse+coarse)
		}
	}
	return keys
}

// mysqlCoarseWindowKeyCached returns an order-insensitive, table-name-agnostic,
// literal-masked window key for SELECT, DML, and DDL (CREATE/DROP/TRUNCATE)
// statements. Used on disk ingest alongside exact/masked keys, and queried on
// live calls only as a fallback when the primary exact/masked keys miss.
func mysqlCoarseWindowKeyCached(id string) string {
	if id == "" {
		return ""
	}
	switch firstASCIIWordUpper(id) {
	case "SELECT", "INSERT", "UPDATE", "DELETE", "REPLACE", "CREATE", "DROP", "TRUNCATE", "WITH":
	default:
		return ""
	}
	mysqlCoarseWinKeyMu.RLock()
	if cached, hit := mysqlCoarseWinKeyCache[id]; hit {
		mysqlCoarseWinKeyMu.RUnlock()
		return cached
	}
	mysqlCoarseWinKeyMu.RUnlock()

	coarse := computeMySQLCoarseWindowKey(id)
	if len(id) <= maxMySQLCoarseWinKeySingleSQL && len(coarse) <= maxMySQLCoarseWinKeySingleSQL {
		entryBytes := len(id) + len(coarse) + 64
		mysqlCoarseWinKeyMu.Lock()
		if _, exists := mysqlCoarseWinKeyCache[id]; !exists {
			if len(mysqlCoarseWinKeyCache) >= maxMySQLCoarseWinKeyEntries || mysqlCoarseWinKeyBytes+entryBytes > maxMySQLCoarseWinKeyBytes {
				mysqlCoarseWinKeyCache = make(map[string]string, 256)
				mysqlCoarseWinKeyBytes = 0
			}
			mysqlCoarseWinKeyCache[id] = coarse
			mysqlCoarseWinKeyBytes += entryBytes
		}
		mysqlCoarseWinKeyMu.Unlock()
	}
	return coarse
}

func computeMySQLCoarseWindowKey(id string) (key string) {
	defer func() {
		if r := recover(); r != nil {
			key = ""
		}
	}()
	p := getReadOnlyParser()
	if p == nil {
		return ""
	}
	stmt, err := p.Parse(id)
	if err != nil {
		return ""
	}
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
		if coarse := mysqlCoarseWindowKeyCached(id); coarse != "" {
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
		if coarse := mysqlCoarseWindowKeyCached(id); coarse != "" {
			return winKeyExecCoarse + coarse
		}
	}
	return ""
}
