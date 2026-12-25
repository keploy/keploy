package replayer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	_ "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/vitesslog"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
	"vitess.io/vitess/go/vt/sqlparser"
)

// isSignedNumericLiteralStart reports whether sql[i] begins a numeric literal,
// including a unary leading minus (e.g. VALUES (-8123) or SET id = -8123) while
// never folding binary subtraction (e.g. a - 1, (a) - 1, 10 - 5, ? - 1,
// value - 1, offset - 1) into the literal.
func isSignedNumericLiteralStart(sql string, i int) bool {
	if isNumericLiteralStart(sql, i) {
		return true
	}
	if sql[i] != '-' || i+1 >= len(sql) || sql[i+1] < '0' || sql[i+1] > '9' {
		return false
	}
	p := i - 1
	for p >= 0 && (sql[p] == ' ' || sql[p] == '\t' || sql[p] == '\n' || sql[p] == '\r') {
		p--
	}
	if p < 0 {
		return true
	}
	switch sql[p] {
	case '(', ',', '=', '<', '>', '!', '+', '-', '*', '/', '%', '&', '|', '^', '~', ':', ';':
		return true
	case ')', '\'', '"', '`', '?':
		return false
	}
	if sql[p] >= '0' && sql[p] <= '9' {
		return false
	}
	if !isIdentByte(sql[p]) {
		return false
	}
	end := p + 1
	start := p
	for start > 0 && isIdentByte(sql[start-1]) {
		start--
	}
	switch strings.ToUpper(sql[start:end]) {
	case "VALUES", "SET", "WHERE", "AND", "OR", "XOR", "NOT", "IN",
		"BETWEEN", "CASE", "WHEN", "THEN", "ELSE", "HAVING", "SELECT",
		"LIMIT", "BY", "ON", "IS", "LIKE", "REGEXP", "RLIKE",
		"DIV", "MOD", "RETURN", "DEFAULT", "INTERVAL":
		return true
	}
	return false
}

// scanSignedNumericLiteral returns the index just past a numeric literal
// starting at sql[i] (which may start with a unary '-').
func scanSignedNumericLiteral(sql string, i int) int {
	if i < len(sql) && sql[i] == '-' {
		return scanNumericLiteral(sql, i+1)
	}
	return scanNumericLiteral(sql, i)
}

type signedLiteralDiff struct {
	litIdx  int
	recNeg  bool
	liveNeg bool
}

// extractSQLSignedLiteralDiffs parses two computeQueryShape templates (where
// literals are :kp_lit_1, :kp_lit_2, ...) and reports whether their ONLY AST
// difference is a unary minus immediately wrapping a :kp_lit_N placeholder on
// one side (e.g. VALUES (:kp_lit_1) vs VALUES (-:kp_lit_1)). Binary subtraction
// (a - :kp_lit_1 vs a + :kp_lit_1) and any structural difference return false.
func extractSQLSignedLiteralDiffs(recTpl, liveTpl string) (diffs []signedLiteralDiff, ok bool) {
	if recTpl == "" || liveTpl == "" || recTpl == liveTpl {
		return nil, false
	}
	if !strings.Contains(recTpl, "-:kp_lit_") && !strings.Contains(liveTpl, "-:kp_lit_") {
		return nil, false
	}
	defer func() {
		if r := recover(); r != nil {
			diffs, ok = nil, false
		}
	}()
	p := getReadOnlyParser()
	if p == nil {
		return nil, false
	}
	rStmt, err1 := p.Parse(recTpl)
	if err1 != nil {
		return nil, false
	}
	lStmt, err2 := p.Parse(liveTpl)
	if err2 != nil {
		return nil, false
	}
	stripUnaryKP := func(stmt sqlparser.Statement) (map[int]bool, string, bool) {
		neg := make(map[int]bool)
		out := sqlparser.Rewrite(stmt, func(cursor *sqlparser.Cursor) bool {
			if u, isU := cursor.Node().(*sqlparser.UnaryExpr); isU && u.Operator == sqlparser.UMinusOp {
				if arg, isArg := u.Expr.(*sqlparser.Argument); isArg {
					if rest, cut := strings.CutPrefix(arg.Name, "kp_lit_"); cut {
						if n, err := strconv.Atoi(rest); err == nil && n >= 1 {
							neg[n-1] = true
							cursor.Replace(arg)
							return false
						}
					}
				}
			}
			return true
		}, nil)
		rendered := sqlparser.String(out)
		if strings.Contains(rendered, "AST node missing") {
			return nil, "", false
		}
		return neg, rendered, true
	}
	rNeg, rNorm, rOK := stripUnaryKP(rStmt)
	lNeg, lNorm, lOK := stripUnaryKP(lStmt)
	if !rOK || !lOK || rNorm != lNorm {
		return nil, false
	}
	seen := make(map[int]struct{}, len(rNeg)+len(lNeg))
	for idx := range rNeg {
		seen[idx] = struct{}{}
	}
	for idx := range lNeg {
		seen[idx] = struct{}{}
	}
	for idx := range seen {
		if rNeg[idx] != lNeg[idx] {
			diffs = append(diffs, signedLiteralDiff{litIdx: idx, recNeg: rNeg[idx], liveNeg: lNeg[idx]})
		}
	}
	if len(diffs) == 0 {
		return nil, false
	}
	sort.Slice(diffs, func(i, j int) bool { return diffs[i].litIdx < diffs[j].litIdx })
	return diffs, true
}

// hasWhereAnd reports whether sql contains both WHERE and AND keywords
// (case-insensitive fast pre-filter for top-level WHERE AND reordering).
func hasWhereAnd(sql string) bool {
	low := strings.ToLower(sql)
	wi := strings.Index(low, "where")
	if wi < 0 {
		return false
	}
	return strings.Contains(low[wi+5:], "and")
}

// sqlCouldDifferInReorderedWriteCols is a fast, zero-parse pre-filter for
// UPDATE SET / explicit-column INSERT & REPLACE reordering AND top-level
// WHERE AND condition reordering across SELECT, UPDATE, DELETE, and CTE/UNION.
func sqlCouldDifferInReorderedWriteCols(recSQL, liveSQL string) bool {
	if recSQL == "" || liveSQL == "" || recSQL == liveSQL {
		return false
	}
	rv := firstASCIIWordUpper(recSQL)
	lv := firstASCIIWordUpper(liveSQL)
	if rv != lv {
		return false
	}
	switch rv {
	case "UPDATE", "SELECT", "DELETE", "INSERT", "REPLACE", "WITH":
	default:
		return false
	}
	recTbl := stripSQLTableName(firstSQLTableToken(recSQL))
	liveTbl := stripSQLTableName(firstSQLTableToken(liveSQL))
	if recTbl == "" || !strings.EqualFold(recTbl, liveTbl) {
		return false
	}
	switch rv {
	case "UPDATE":
		hasComma := strings.IndexByte(recSQL, ',') >= 0 && strings.IndexByte(liveSQL, ',') >= 0
		if !hasComma && (!hasWhereAnd(recSQL) || !hasWhereAnd(liveSQL)) {
			return false
		}
	case "SELECT", "DELETE", "WITH":
		if !hasWhereAnd(recSQL) || !hasWhereAnd(liveSQL) {
			return false
		}
	case "INSERT", "REPLACE":
		if strings.IndexByte(recSQL, ',') < 0 || strings.IndexByte(liveSQL, ',') < 0 {
			return false
		}
		if strings.IndexByte(recSQL, '(') < 0 || strings.IndexByte(liveSQL, '(') < 0 {
			return false
		}
	}
	return true
}

type canonicalWriteSQL struct {
	canonSQL      string
	canonTemplate string
	canonComments string
	literals      []string
	litIsStr      []bool
	litPerm       []int
	litCols       []string
	paramPerm     []int
	paramCols     []string
}

func updateExprSortKey(name *sqlparser.ColName) string {
	if name == nil {
		return ""
	}
	qual := ""
	if !name.Qualifier.IsEmpty() {
		qual = strings.ToLower(name.Qualifier.Name.String()) + "."
	}
	return qual + name.Name.Lowered()
}

func sortUpdateExprsSafe(exprs sqlparser.UpdateExprs) bool {
	if len(exprs) < 2 {
		return false
	}
	seenKeys := make(map[string]struct{}, len(exprs))
	lhsCols := make(map[string]struct{}, len(exprs))
	lhsQual := make(map[string]bool, len(exprs))
	dupBareCols := make(map[string]struct{})
	for _, e := range exprs {
		if e == nil || e.Name == nil {
			return false
		}
		k := updateExprSortKey(e.Name)
		if _, dup := seenKeys[k]; dup {
			return false
		}
		seenKeys[k] = struct{}{}
		low := e.Name.Name.Lowered()
		isQual := !e.Name.Qualifier.IsEmpty()
		if prevQual, seen := lhsQual[low]; seen {
			// Refuse SET t.a = 1, a = 2 (unqualified duplicate refers to the
			// same table column). Two-table JOIN SET o.updated_at=?, i.updated_at=?
			// is allowed only when both are table-qualified AND no RHS reads that name.
			if !prevQual || !isQual {
				return false
			}
			dupBareCols[low] = struct{}{}
		} else {
			lhsQual[low] = isQual
		}
		lhsCols[low] = struct{}{}
	}
	// MySQL evaluates UPDATE SET clauses left-to-right; refuse reordering when
	// any RHS expression references a DIFFERENT column assigned by the same SET
	// list (e.g. SET a = b, b = 1) or ANY bare column name assigned to multiple
	// joined tables (e.g. SET t1.a = t2.a, t2.a = 1). VALUES(col) reads the
	// inserted row (not the updated column) and single-table self-updates
	// (likes = likes + ?) depend only on themselves.
	for _, e := range exprs {
		ownCol := e.Name.Name.Lowered()
		dep := false
		_ = sqlparser.Walk(func(node sqlparser.SQLNode) (bool, error) {
			if _, isVals := node.(*sqlparser.ValuesFuncExpr); isVals {
				return false, nil
			}
			if col, ok := node.(*sqlparser.ColName); ok && col != nil {
				colLow := col.Name.Lowered()
				if _, isDupBare := dupBareCols[colLow]; isDupBare {
					dep = true
					return false, nil
				}
				if colLow != ownCol {
					if _, hit := lhsCols[colLow]; hit {
						dep = true
						return false, nil
					}
				}
			}
			return true, nil
		}, e.Expr)
		if dep {
			return false
		}
	}
	sort.Slice(exprs, func(i, j int) bool {
		return updateExprSortKey(exprs[i].Name) < updateExprSortKey(exprs[j].Name)
	})
	return true
}

func flattenAndExprs(e sqlparser.Expr) []sqlparser.Expr {
	if e == nil {
		return nil
	}
	if ae, ok := e.(*sqlparser.AndExpr); ok {
		return append(flattenAndExprs(ae.Left), flattenAndExprs(ae.Right)...)
	}
	return []sqlparser.Expr{e}
}

func stripKPArgIndex(s string) string {
	const prefix = ":__kp_arg_"
	if !strings.Contains(s, prefix) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if strings.HasPrefix(s[i:], prefix) {
			b.WriteString(":?")
			i += len(prefix)
			for i < len(s) && s[i] >= '0' && s[i] <= '9' {
				i++
			}
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

// sortWhereAndExprsSafe stably sorts top-level AND conjuncts of a WHERE clause
// by placeholder/literal-masked canonical SQL shape, breaking ties by the full
// placeholder-unnumbered SQL text so conditions with identical masked shapes
// (e.g. JSON_EXTRACT(attributes,'$.color') = ? AND JSON_EXTRACT(attributes,'$.size') = ?
// or repeated name LIKE ? predicates) sort deterministically while OR and
// ORDER BY remain untouched.
func sortWhereAndExprsSafe(where *sqlparser.Where) bool {
	if where == nil || where.Expr == nil {
		return false
	}
	conjuncts := flattenAndExprs(where.Expr)
	if len(conjuncts) < 2 {
		return false
	}
	type keyedConj struct {
		masked string
		raw    string
		expr   sqlparser.Expr
	}
	items := make([]keyedConj, len(conjuncts))
	for i, c := range conjuncts {
		raw := stripKPArgIndex(sqlparser.String(c))
		masked := maskSQLLiterals(raw)
		if masked == "" {
			return false
		}
		items[i] = keyedConj{masked: masked, raw: raw, expr: c}
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].masked != items[j].masked {
			return items[i].masked < items[j].masked
		}
		return items[i].raw < items[j].raw
	})
	tree := items[0].expr
	for _, it := range items[1:] {
		tree = &sqlparser.AndExpr{Left: tree, Right: it.expr}
	}
	where.Expr = tree
	return true
}

// sortAllWhereAndExprsSafe canonicalizes every WHERE clause inside node
// bottom-up (so nested subquery WHERE clauses are sorted before any enclosing
// WHERE builds its sort keys).
func sortAllWhereAndExprsSafe(node sqlparser.SQLNode) bool {
	var wheres []*sqlparser.Where
	_ = sqlparser.Walk(func(n sqlparser.SQLNode) (bool, error) {
		if w, ok := n.(*sqlparser.Where); ok && w != nil && w.Type == sqlparser.WhereClause {
			wheres = append(wheres, w)
		}
		return true, nil
	}, node)
	sortedAny := false
	for i := len(wheres) - 1; i >= 0; i-- {
		if sortWhereAndExprsSafe(wheres[i]) {
			sortedAny = true
		}
	}
	return sortedAny
}

type canonSQLCacheEntry struct {
	res canonicalWriteSQL
	ok  bool
}

const (
	maxCanonWriteSQLCacheEntries   = 4096
	maxCanonWriteSQLCacheBytes     = 4 << 20
	maxCanonWriteSQLCacheSingleSQL = 16 << 10
)

var (
	canonWriteSQLCacheMu    sync.RWMutex
	canonWriteSQLCache      = make(map[string]canonSQLCacheEntry, 256)
	canonWriteSQLCacheBytes int
)

func canonSQLCacheEntryBytes(sql string, res canonicalWriteSQL) int {
	n := len(sql) + len(res.canonSQL) + len(res.canonTemplate) + len(res.canonComments) + 256
	for _, s := range res.literals {
		n += len(s)
	}
	for _, s := range res.litCols {
		n += len(s)
	}
	for _, s := range res.paramCols {
		n += len(s)
	}
	return n
}

// canonicalizeReorderedWriteSQL parses an UPDATE, SELECT, DELETE, UNION, or
// explicit-column INSERT/REPLACE statement, sorts its SET assignments,
// (column, value) pairs, or WHERE AND conjuncts, preserves executable/optimizer
// hint comments, and returns both the canonical template and exact
// placeholder/literal index permutations. Results are cached in a small bounded
// read-only cache (capped by both entry count and total bytes) so repeated
// calls with the same SQL do not re-parse.
func canonicalizeReorderedWriteSQL(sql string) (res canonicalWriteSQL, ok bool) {
	if sql == "" {
		return canonicalWriteSQL{}, false
	}
	canonWriteSQLCacheMu.RLock()
	entry, hit := canonWriteSQLCache[sql]
	canonWriteSQLCacheMu.RUnlock()
	if hit {
		return entry.res, entry.ok
	}
	res, ok = computeCanonicalReorderedWriteSQL(sql)
	if len(sql) <= maxCanonWriteSQLCacheSingleSQL {
		entryBytes := canonSQLCacheEntryBytes(sql, res)
		if entryBytes <= maxCanonWriteSQLCacheSingleSQL*4 {
			canonWriteSQLCacheMu.Lock()
			if _, exists := canonWriteSQLCache[sql]; !exists {
				if len(canonWriteSQLCache) >= maxCanonWriteSQLCacheEntries || canonWriteSQLCacheBytes+entryBytes > maxCanonWriteSQLCacheBytes {
					canonWriteSQLCache = make(map[string]canonSQLCacheEntry, 256)
					canonWriteSQLCacheBytes = 0
				}
				canonWriteSQLCache[sql] = canonSQLCacheEntry{res: res, ok: ok}
				canonWriteSQLCacheBytes += entryBytes
			}
			canonWriteSQLCacheMu.Unlock()
		}
	}
	return res, ok
}

func computeCanonicalReorderedWriteSQL(sql string) (res canonicalWriteSQL, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			res, ok = canonicalWriteSQL{}, false
		}
	}()
	p := getReadOnlyParser()
	if p == nil {
		return canonicalWriteSQL{}, false
	}
	stmt, err := p.Parse(sql)
	if err != nil {
		return canonicalWriteSQL{}, false
	}
	var comments string
	if c, isCommented := stmt.(sqlparser.Commented); isCommented {
		if pc := c.GetParsedComments(); pc != nil {
			comments = strings.TrimSpace(strings.Join(pc.GetComments(), " "))
		}
		c.SetComments(nil)
	}

	// Tag original '?' placeholder positions using Vitess's 1-based SQL-text
	// positional bind name ("v1".."vN") rather than AST walk order (Vitess
	// visits Select.From before Select.SelectExprs, which otherwise swaps wire
	// parameter indices when '?' appears in both SelectExprs and From).
	// Also tag original inline literal positions in AST walk order (matching
	// computeQueryShape's body.query.literals.N numbering).
	origArgCount := 0
	badArg := false
	seenArgIdx := make(map[int]struct{})
	origLitIndex := make(map[sqlparser.SQLNode]int)
	origLitCount := 0
	tagged := sqlparser.Rewrite(stmt, func(cursor *sqlparser.Cursor) bool {
		switch n := cursor.Node().(type) {
		case *sqlparser.Argument:
			rest, isPos := strings.CutPrefix(n.Name, "v")
			idx, err := strconv.Atoi(rest)
			if !isPos || err != nil || idx < 1 {
				badArg = true
				return false
			}
			zeroIdx := idx - 1
			if _, dup := seenArgIdx[zeroIdx]; dup {
				badArg = true
				return false
			}
			seenArgIdx[zeroIdx] = struct{}{}
			cursor.Replace(sqlparser.NewArgument("__kp_arg_" + strconv.Itoa(zeroIdx)))
			origArgCount++
			return false
		case *sqlparser.UnaryExpr:
			if n.Operator == sqlparser.UMinusOp {
				if lit, isLit := n.Expr.(*sqlparser.Literal); isLit &&
					(lit.Type == sqlparser.IntVal || lit.Type == sqlparser.FloatVal || lit.Type == sqlparser.DecimalVal) {
					origLitIndex[n] = origLitCount
					origLitCount++
					return false
				}
			}
		case *sqlparser.Literal:
			origLitIndex[n] = origLitCount
			origLitCount++
			return false
		}
		return true
	}, nil)
	if badArg {
		return canonicalWriteSQL{}, false
	}
	for i := 0; i < origArgCount; i++ {
		if _, exists := seenArgIdx[i]; !exists {
			return canonicalWriteSQL{}, false
		}
	}
	stmt, ok = tagged.(sqlparser.Statement)
	if !ok {
		return canonicalWriteSQL{}, false
	}

	switch s := stmt.(type) {
	case *sqlparser.Select:
		if !sortAllWhereAndExprsSafe(s) {
			return canonicalWriteSQL{}, false
		}
	case *sqlparser.Union:
		if !sortAllWhereAndExprsSafe(s) {
			return canonicalWriteSQL{}, false
		}
	case *sqlparser.Delete:
		if !sortAllWhereAndExprsSafe(s) {
			return canonicalWriteSQL{}, false
		}
	case *sqlparser.Update:
		sortedSet := len(s.Exprs) >= 2 && sortUpdateExprsSafe(s.Exprs)
		sortedWhere := sortAllWhereAndExprsSafe(s)
		if !sortedSet && !sortedWhere {
			return canonicalWriteSQL{}, false
		}
	case *sqlparser.Insert:
		if len(s.Columns) < 2 {
			return canonicalWriteSQL{}, false
		}
		vals, isVals := s.Rows.(sqlparser.Values)
		if !isVals || len(vals) == 0 {
			return canonicalWriteSQL{}, false
		}
		seenCols := make(map[string]struct{}, len(s.Columns))
		for _, c := range s.Columns {
			low := c.Lowered()
			if low == "" {
				return canonicalWriteSQL{}, false
			}
			if _, dup := seenCols[low]; dup {
				return canonicalWriteSQL{}, false
			}
			seenCols[low] = struct{}{}
		}
		for _, row := range vals {
			if len(row) != len(s.Columns) {
				return canonicalWriteSQL{}, false
			}
		}
		order := make([]int, len(s.Columns))
		for i := range order {
			order[i] = i
		}
		sort.Slice(order, func(i, j int) bool {
			return s.Columns[order[i]].Lowered() < s.Columns[order[j]].Lowered()
		})
		newCols := make(sqlparser.Columns, len(s.Columns))
		for i, origIdx := range order {
			newCols[i] = s.Columns[origIdx]
		}
		s.Columns = newCols
		for ri, row := range vals {
			newRow := make(sqlparser.ValTuple, len(row))
			for i, origIdx := range order {
				newRow[i] = row[origIdx]
			}
			vals[ri] = newRow
		}
		if len(s.OnDup) >= 2 {
			if !sortUpdateExprsSafe(sqlparser.UpdateExprs(s.OnDup)) {
				return canonicalWriteSQL{}, false
			}
		}
	default:
		return canonicalWriteSQL{}, false
	}

	// Collect canonical placeholder permutation and restore deterministic :v1..:vN.
	var paramPerm []int
	canonArgStmt := sqlparser.Rewrite(stmt, func(cursor *sqlparser.Cursor) bool {
		if arg, isArg := cursor.Node().(*sqlparser.Argument); isArg {
			if rest, cut := strings.CutPrefix(arg.Name, "__kp_arg_"); cut {
				if origIdx, err := strconv.Atoi(rest); err == nil {
					paramPerm = append(paramPerm, origIdx)
					cursor.Replace(sqlparser.NewArgument("v" + strconv.Itoa(len(paramPerm))))
					return false
				}
			}
		}
		return true
	}, nil)
	if len(paramPerm) != origArgCount {
		return canonicalWriteSQL{}, false
	}
	canonSQL := sqlparser.String(canonArgStmt)
	if strings.Contains(canonSQL, "AST node missing") {
		return canonicalWriteSQL{}, false
	}

	// Extract column names in canonical order.
	fnames := extractSQLValueFieldNames(canonSQL)

	// Extract canonical literals (including unary -num) and template.
	var literals []string
	var litIsStr []bool
	var litPerm []int
	tplNode := sqlparser.Rewrite(canonArgStmt, func(cursor *sqlparser.Cursor) bool {
		switch n := cursor.Node().(type) {
		case *sqlparser.UnaryExpr:
			if n.Operator == sqlparser.UMinusOp {
				if lit, isLit := n.Expr.(*sqlparser.Literal); isLit &&
					(lit.Type == sqlparser.IntVal || lit.Type == sqlparser.FloatVal || lit.Type == sqlparser.DecimalVal) {
					literals = append(literals, "-"+lit.Val)
					litIsStr = append(litIsStr, false)
					litPerm = append(litPerm, origLitIndex[n])
					cursor.Replace(sqlparser.NewArgument("kp_lit_" + strconv.Itoa(len(literals))))
					return false
				}
			}
		case *sqlparser.Literal:
			literals = append(literals, n.Val)
			litIsStr = append(litIsStr, n.Type == sqlparser.StrVal)
			litPerm = append(litPerm, origLitIndex[n])
			cursor.Replace(sqlparser.NewArgument("kp_lit_" + strconv.Itoa(len(literals))))
			return false
		}
		return true
	}, nil)
	canonTemplate := sqlparser.String(tplNode)
	if strings.Contains(canonTemplate, "AST node missing") {
		return canonicalWriteSQL{}, false
	}

	return canonicalWriteSQL{
		canonSQL:      canonSQL,
		canonTemplate: canonTemplate,
		canonComments: comments,
		literals:      literals,
		litIsStr:      litIsStr,
		litPerm:       litPerm,
		litCols:       fnames.litCols,
		paramPerm:     paramPerm,
		paramCols:     fnames.paramCols,
	}, true
}

func rawMySQLParamScalarText(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case json.Number:
		return string(x), true
	case bool:
		return strconv.FormatBool(x), true
	case int:
		return strconv.Itoa(x), true
	case int8:
		return strconv.FormatInt(int64(x), 10), true
	case int16:
		return strconv.FormatInt(int64(x), 10), true
	case int32:
		return strconv.FormatInt(int64(x), 10), true
	case int64:
		return strconv.FormatInt(x, 10), true
	case uint:
		return strconv.FormatUint(uint64(x), 10), true
	case uint8:
		return strconv.FormatUint(uint64(x), 10), true
	case uint16:
		return strconv.FormatUint(uint64(x), 10), true
	case uint32:
		return strconv.FormatUint(uint64(x), 10), true
	case uint64:
		return strconv.FormatUint(x, 10), true
	case float32:
		return strconv.FormatFloat(float64(x), 'g', -1, 32), true
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64), true
	case time.Time:
		return x.Format(time.RFC3339Nano), true
	default:
		return "", false
	}
}

func mysqlParamBroadKind(v any) int {
	if v == nil {
		return 0
	}
	if _, isBin := extractRawBinaryBytes(v); isBin {
		return 1
	}
	switch v.(type) {
	case string:
		return 2
	case bool:
		return 3
	case time.Time:
		return 4
	default:
		if _, ok := rawMySQLParamScalarText(v); ok {
			return 5
		}
		return 6
	}
}

func sameMySQLParamExact(rp, lp mysql.Parameter, checkTypes bool) bool {
	if checkTypes && (rp.Type != lp.Type || rp.Unsigned != lp.Unsigned) {
		return false
	}
	if rp.Value == nil && lp.Value == nil {
		return true
	}
	if rp.Value == nil || lp.Value == nil {
		return false
	}
	if rRaw, rBin := extractRawBinaryBytes(rp.Value); rBin {
		if lRaw, lBin := extractRawBinaryBytes(lp.Value); lBin {
			return string(rRaw) == string(lRaw)
		}
		return false
	}
	if reflect.DeepEqual(rp.Value, lp.Value) {
		return true
	}
	if mysqlParamBroadKind(rp.Value) != mysqlParamBroadKind(lp.Value) {
		return false
	}
	if rTxt, rOK := rawMySQLParamScalarText(rp.Value); rOK {
		if lTxt, lOK := rawMySQLParamScalarText(lp.Value); lOK && rTxt == lTxt {
			return true
		}
	}
	return false
}

func isMySQLBodyPathNoisy(m *models.Mock, gate *strictGate, path, recVal, liveVal string) bool {
	if gate != nil && len(gate.userBodyNoise) > 0 {
		low := strings.ToLower(path)
		short := strings.TrimPrefix(low, "body.")
		pats, ok := gate.userBodyNoise[short]
		if !ok {
			pats, ok = gate.userBodyNoise[low]
		}
		if ok {
			if len(pats) == 0 {
				return true
			}
			for _, pat := range pats {
				nc := util.NewNoiseChecker([]string{pat})
				if nc != nil && nc.IsNoisy(recVal) && nc.IsNoisy(liveVal) {
					return true
				}
			}
			return false
		}
	}
	if m != nil && len(m.Spec.ReqBodyNoise) > 0 {
		if _, ok := m.Spec.ReqBodyNoise[path]; ok {
			return true
		}
	}
	return false
}

const maxReorderedExactInlineVal = 4096

func writeReorderedExactBytes(b *strings.Builder, tag string, raw []byte) {
	b.WriteString(tag)
	b.WriteString(strconv.Itoa(len(raw)))
	b.WriteByte(':')
	if len(raw) > maxReorderedExactInlineVal {
		sum := sha256.Sum256(raw)
		b.WriteString("h:")
		b.WriteString(hex.EncodeToString(sum[:]))
		return
	}
	b.Write(raw)
}

func writeReorderedExactStr(b *strings.Builder, tag, s string) {
	b.WriteString(tag)
	b.WriteString(strconv.Itoa(len(s)))
	b.WriteByte(':')
	if len(s) > maxReorderedExactInlineVal {
		sum := sha256.Sum256([]byte(s))
		b.WriteString("h:")
		b.WriteString(hex.EncodeToString(sum[:]))
		return
	}
	b.WriteString(s)
}

// reorderedExecExactIndexKey builds a deterministic O(1) lookup key for a
// COM_STMT_EXECUTE request in canonical column/condition order so the index
// fast path finds an equal reordered recording even behind >64 UNCLEAR mocks
// without scanning O(N). Values longer than 4 KiB are hashed with SHA-256
// (Point 39) so large uploads are never copied twice. Callers always verify
// exactness via reorderedMockMatchesExact on a hit.
func reorderedExecExactIndexKey(canon canonicalWriteSQL, ep *mysql.StmtExecutePacket) (string, bool) {
	if ep == nil || canon.canonSQL == "" || len(ep.Parameters) != len(canon.paramPerm) {
		return "", false
	}
	for i := range ep.Parameters {
		if ep.Parameters[i].Name != "" {
			return "", false
		}
	}
	var b strings.Builder
	b.Grow(len(canon.canonSQL) + len(canon.canonComments) + len(canon.paramPerm)*16 + 8)
	b.WriteString(canon.canonSQL)
	b.WriteByte(0)
	b.WriteString(canon.canonComments)
	for _, idx := range canon.paramPerm {
		b.WriteByte(0)
		p := ep.Parameters[idx]
		if p.Value == nil {
			b.WriteString("N")
			continue
		}
		if raw, isBin := extractRawBinaryBytes(p.Value); isBin {
			writeReorderedExactBytes(&b, "B:", raw)
			continue
		}
		if s, ok := rawMySQLParamScalarText(p.Value); ok {
			writeReorderedExactStr(&b, "S:", s)
			continue
		}
		return "", false
	}
	return b.String(), true
}

// reorderedQueryExactIndexKey builds a deterministic O(1) lookup key for a
// COM_QUERY request in canonical column/condition order (hashing >4 KiB
// literals with SHA-256 per Point 39).
func reorderedQueryExactIndexKey(canon canonicalWriteSQL, qp *mysql.QueryPacket) (string, bool) {
	if qp == nil || canon.canonTemplate == "" || len(qp.Parameters) > 0 {
		return "", false
	}
	var b strings.Builder
	b.Grow(len(canon.canonTemplate) + len(canon.canonComments) + len(canon.literals)*16 + 8)
	b.WriteString(canon.canonTemplate)
	b.WriteByte(0)
	b.WriteString(canon.canonComments)
	for k, lit := range canon.literals {
		b.WriteByte(0)
		tag := "n"
		if canon.litIsStr[k] {
			tag = "s"
		}
		writeReorderedExactStr(&b, tag, lit)
	}
	return b.String(), true
}

func sameMySQLQueryParamsSlice(a, b []mysql.Parameter) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name || !sameMySQLParamExact(a[i], b[i], true) {
			return false
		}
	}
	return true
}

// reorderedLiveMayHaveClockDate reports whether any live literal or parameter
// could plausibly be a calendar date/period/timestamp for Point 19
// SameClockDistance matching.
func reorderedLiveMayHaveClockDate(
	reqType string,
	liveCanon canonicalWriteSQL,
	actQuery *mysql.QueryPacket,
	actExec *mysql.StmtExecutePacket,
) bool {
	looksClockToken := func(s string) bool {
		n := len(s)
		if n < 1 || n > 40 {
			return false
		}
		for i := 0; i < n; i++ {
			c := s[i]
			if c == '-' || c == '/' || c == ':' || c == '.' || (c >= '0' && c <= '9') {
				return true
			}
		}
		// English weekday/month names (e.g. "Monday", "Dec", "December").
		return n >= 3 && n <= 9
	}
	switch reqType {
	case comQuery:
		if actQuery == nil {
			return false
		}
		for _, lit := range liveCanon.literals {
			if looksClockToken(lit) {
				return true
			}
		}
	case comStmtExecute:
		if actExec == nil {
			return false
		}
		for _, idx := range liveCanon.paramPerm {
			if idx < 0 || idx >= len(actExec.Parameters) {
				continue
			}
			if s, ok := rawMySQLParamScalarText(actExec.Parameters[idx].Value); ok && looksClockToken(s) {
				return true
			}
		}
	}
	return false
}

// reorderedMockMatchesExact reports whether m equals the live request in
// canonical column/condition order with every literal/parameter strictly equal
// (zero dynamicval judge calls, zero noise/masking).
func reorderedMockMatchesExact(
	m *models.Mock,
	gate *strictGate,
	reqType string,
	liveSQL string,
	liveCanon canonicalWriteSQL,
	actQuery *mysql.QueryPacket,
	actExec *mysql.StmtExecutePacket,
) bool {
	return reorderedMockMatchesExactOrClock(m, gate, reqType, liveSQL, liveCanon, actQuery, actExec, dynamicval.Options{}, false)
}

// reorderedMockMatchesExactOrClock reports whether m matches the live request
// in canonical column/condition order with every literal/parameter either
// strictly equal or (when allowClock is true) at the exact SameClockDistance
// (Point 19) relative to m.Spec.ReqTimestampMock and baseOpts.Now.
func reorderedMockMatchesExactOrClock(
	m *models.Mock,
	gate *strictGate,
	reqType string,
	liveSQL string,
	liveCanon canonicalWriteSQL,
	actQuery *mysql.QueryPacket,
	actExec *mysql.StmtExecutePacket,
	baseOpts dynamicval.Options,
	allowClock bool,
) bool {
	if m == nil || len(m.Spec.MySQLRequests) == 0 || len(m.Spec.MySQLResponses) == 0 {
		return false
	}
	var recSQL string
	var expExec *mysql.StmtExecutePacket
	var expQuery *mysql.QueryPacket
	switch reqType {
	case comQuery:
		for i := range m.Spec.MySQLRequests {
			if qp, isQP := m.Spec.MySQLRequests[i].Message.(*mysql.QueryPacket); isQP && qp != nil && qp.Query != "" {
				expQuery = qp
				recSQL = sqlStatementIdentity(qp.Query)
				break
			}
		}
		if actQuery != nil && expQuery != nil && (len(expQuery.Parameters) > 0 || len(actQuery.Parameters) > 0) {
			if !sameMySQLQueryParamsSlice(expQuery.Parameters, actQuery.Parameters) {
				return false
			}
		}
	case comStmtPrepare:
		for i := range m.Spec.MySQLRequests {
			if sp, isSP := m.Spec.MySQLRequests[i].Message.(*mysql.StmtPreparePacket); isSP && sp != nil && sp.Query != "" {
				recSQL = sqlStatementIdentity(sp.Query)
				break
			}
		}
	case comStmtExecute:
		if gate != nil {
			recSQL = gate.queries[m]
		}
		for i := range m.Spec.MySQLRequests {
			if ep, isEP := m.Spec.MySQLRequests[i].Message.(*mysql.StmtExecutePacket); isEP && ep != nil {
				expExec = ep
				if recSQL == "" {
					if stored := m.Spec.MySQLRequests[i].StoredQuery(); stored != "" {
						recSQL = sqlStatementIdentity(stored)
					}
				}
				break
			}
		}
		if expExec == nil {
			return false
		}
	default:
		return false
	}
	if recSQL == "" || recSQL == liveSQL {
		return false
	}
	recCanon, recOK := canonicalizeReorderedWriteSQL(recSQL)
	if !recOK || recCanon.canonComments != liveCanon.canonComments {
		return false
	}
	canClock := allowClock && !baseOpts.Now.IsZero() && !m.Spec.ReqTimestampMock.IsZero()
	switch reqType {
	case comStmtPrepare:
		return recCanon.canonSQL == liveCanon.canonSQL
	case comQuery:
		if recCanon.canonTemplate != liveCanon.canonTemplate || len(recCanon.literals) != len(liveCanon.literals) {
			return false
		}
		for k := range liveCanon.literals {
			if recCanon.litIsStr[k] != liveCanon.litIsStr[k] {
				return false
			}
			if recCanon.literals[k] == liveCanon.literals[k] {
				continue
			}
			if !canClock {
				return false
			}
			cOpts := baseOpts
			cOpts.RecordedAt = m.Spec.ReqTimestampMock
			if k < len(liveCanon.litCols) {
				cOpts.FieldName = liveCanon.litCols[k]
			}
			if !dynamicval.SameClockDistance(recCanon.literals[k], liveCanon.literals[k], cOpts) {
				return false
			}
		}
		return true
	case comStmtExecute:
		if actExec == nil || recCanon.canonSQL != liveCanon.canonSQL || len(expExec.Parameters) != len(recCanon.paramPerm) || len(recCanon.paramPerm) != len(liveCanon.paramPerm) || len(actExec.Parameters) != len(liveCanon.paramPerm) {
			return false
		}
		for i := range expExec.Parameters {
			if expExec.Parameters[i].Name != "" || actExec.Parameters[i].Name != "" {
				return false
			}
		}
		checkTypes := typesSentByBoth(expExec, actExec)
		for k := range liveCanon.paramPerm {
			rp := expExec.Parameters[recCanon.paramPerm[k]]
			lp := actExec.Parameters[liveCanon.paramPerm[k]]
			if checkTypes && (rp.Type != lp.Type || rp.Unsigned != lp.Unsigned) {
				return false
			}
			if sameMySQLParamExact(rp, lp, checkTypes) {
				continue
			}
			if !canClock || mysqlParamBroadKind(rp.Value) != mysqlParamBroadKind(lp.Value) {
				return false
			}
			rs, rOK := rawMySQLParamScalarText(rp.Value)
			ls, lOK := rawMySQLParamScalarText(lp.Value)
			if !rOK || !lOK {
				return false
			}
			cOpts := baseOpts
			cOpts.RecordedAt = m.Spec.ReqTimestampMock
			if k < len(liveCanon.paramCols) {
				cOpts.FieldName = liveCanon.paramCols[k]
			}
			if !dynamicval.SameClockDistance(rs, ls, cOpts) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// pickReorderedMySQLWriteMock is a miss-path last door for COM_QUERY,
// COM_STMT_PREPARE, and COM_STMT_EXECUTE whose UPDATE SET assignments or
// explicit INSERT column list arrived in a different column order (e.g. Go map
// iteration order). Columns and values are compared in canonical column order;
// any differing value is judged under its real column name by dynamicval, and
// any real business value change, wire type/signedness change, or SQL literal
// kind mismatch is refused.
func pickReorderedMySQLWriteMock(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	cands []*models.Mock,
	testsOwn func(*models.Mock) bool,
	liveSQL string,
	req mysql.Request,
	appMadeOrOrderOnly bool,
	probed bool,
) mysqlExcusedPick {
	if len(cands) == 0 || liveSQL == "" || req.Header == nil {
		return mysqlExcusedPick{}
	}
	liveCanon, ok := canonicalizeReorderedWriteSQL(liveSQL)
	if !ok {
		return mysqlExcusedPick{}
	}
	learnRound := isMySQLLearnRound(ctx)
	var baseOpts dynamicval.Options
	if !learnRound {
		if probed {
			baseOpts = newMySQLDynamicValBaseOpts(nil, mockDb)
		} else {
			baseOpts = newMySQLDynamicValBaseOpts(logger, mockDb)
		}
	}
	shape := sqlLogShape(liveSQL)
	reqType := req.Header.Type
	actExec, _ := req.Message.(*mysql.StmtExecutePacket)
	actQuery, _ := req.Message.(*mysql.QueryPacket)
	if reqType == comStmtExecute && (actExec == nil || len(actExec.Parameters) != len(liveCanon.paramPerm)) {
		return mysqlExcusedPick{}
	}

	evalMock := func(m *models.Mock) (fit bool, verdict dynamicval.Verdict, uPath, uReason string, usedMask bool, measuredOnly bool) {
		if m == nil || len(m.Spec.MySQLRequests) == 0 || len(m.Spec.MySQLResponses) == 0 {
			return false, dynamicval.VerdictDifferent, "", "", false, false
		}
		var tracker mysqlUnclearTracker
		var recSQL string
		var expExec *mysql.StmtExecutePacket
		var expQuery *mysql.QueryPacket
		switch reqType {
		case comQuery:
			for i := range m.Spec.MySQLRequests {
				if qp, isQP := m.Spec.MySQLRequests[i].Message.(*mysql.QueryPacket); isQP && qp != nil && qp.Query != "" {
					expQuery = qp
					recSQL = sqlStatementIdentity(qp.Query)
					break
				}
			}
			if actQuery != nil && expQuery != nil && (len(expQuery.Parameters) > 0 || len(actQuery.Parameters) > 0) {
				if !sameMySQLQueryParamsSlice(expQuery.Parameters, actQuery.Parameters) {
					return false, dynamicval.VerdictDifferent, "", "", false, false
				}
			}
		case comStmtPrepare:
			for i := range m.Spec.MySQLRequests {
				if sp, isSP := m.Spec.MySQLRequests[i].Message.(*mysql.StmtPreparePacket); isSP && sp != nil && sp.Query != "" {
					recSQL = sqlStatementIdentity(sp.Query)
					break
				}
			}
		case comStmtExecute:
			if gate != nil {
				recSQL = gate.queries[m]
			}
			for i := range m.Spec.MySQLRequests {
				if ep, isEP := m.Spec.MySQLRequests[i].Message.(*mysql.StmtExecutePacket); isEP && ep != nil {
					expExec = ep
					if recSQL == "" {
						if stored := m.Spec.MySQLRequests[i].StoredQuery(); stored != "" {
							recSQL = sqlStatementIdentity(stored)
						}
					}
					break
				}
			}
			if expExec == nil {
				return false, dynamicval.VerdictDifferent, "", "", false, false
			}
		default:
			return false, dynamicval.VerdictDifferent, "", "", false, false
		}
		if recSQL == "" || recSQL == liveSQL {
			return false, dynamicval.VerdictDifferent, "", "", false, false
		}
		recCanon, recOK := canonicalizeReorderedWriteSQL(recSQL)
		if !recOK || recCanon.canonComments != liveCanon.canonComments {
			return false, dynamicval.VerdictDifferent, "", "", false, false
		}

		nc := util.NewNoiseChecker(m.Noise)
		opts := baseOpts
		opts.RecordedAt = m.Spec.ReqTimestampMock

		switch reqType {
		case comStmtPrepare:
			if recCanon.canonSQL != liveCanon.canonSQL {
				return false, dynamicval.VerdictDifferent, "", "", false, false
			}
			return true, dynamicval.VerdictAppMinted, "", "", false, false

		case comQuery:
			if recCanon.canonTemplate != liveCanon.canonTemplate || len(recCanon.literals) != len(liveCanon.literals) {
				return false, dynamicval.VerdictDifferent, "", "", false, false
			}
			overall := dynamicval.VerdictAppMinted
			for k := range liveCanon.literals {
				// SQL string (?s) vs numeric (?n) literal kind must always agree.
				if recCanon.litIsStr[k] != liveCanon.litIsStr[k] {
					return false, dynamicval.VerdictDifferent, "", "", false, false
				}
				rv, lv := recCanon.literals[k], liveCanon.literals[k]
				if rv == lv {
					continue
				}
				if k < len(recCanon.litPerm) && isMySQLBodyPathNoisy(m, gate, "body.query.literals."+strconv.Itoa(recCanon.litPerm[k]), rv, lv) {
					continue
				}
				if nc.IsNoisy(rv) {
					if !maskedMySQLValueMatch(rv, lv) {
						return false, dynamicval.VerdictDifferent, "", "", false, false
					}
					usedMask = true
					continue
				}
				if learnRound {
					return false, dynamicval.VerdictDifferent, "", "", false, false
				}
				colName := ""
				if k < len(liveCanon.litCols) {
					colName = liveCanon.litCols[k]
				}
				litPath := "body.query.literals." + strconv.Itoa(k)
				leafEval := func(fp, rVal, lVal string) (dynamicval.Verdict, string) {
					fn := colName
					if key, cut := strings.CutPrefix(fp, "json:"); cut {
						fn = key
					} else if strings.HasPrefix(fp, "json_key:") {
						fn = ""
					}
					return evaluateMySQLCompoundOrIdentPairWithTracker(ctx, fn, rVal, lVal, opts, false, &tracker)
				}
				var fv dynamicval.Verdict
				var fr string
				if recCanon.litIsStr[k] && liveCanon.litIsStr[k] {
					fv, fr = evaluateUTF8StringPair(ctx, litPath, rv, lv, true, true, leafEval)
				} else {
					rs, ls := normalizeEpochNumberPair(rv, lv)
					fv, fr = leafEval(litPath, rs, ls)
				}
				if fv == dynamicval.VerdictDifferent {
					return false, dynamicval.VerdictDifferent, "", "", false, false
				}
				if fv == dynamicval.VerdictUnclear {
					if isMySQLStructuralUnclearReason(fr) {
						tracker.noteNonMeasured()
					}
					if overall != dynamicval.VerdictUnclear {
						overall = dynamicval.VerdictUnclear
						uPath = litPath
						uReason = fr
					}
				}
			}
			return true, overall, uPath, uReason, usedMask, overall == dynamicval.VerdictUnclear && tracker.onlyMeasured()

		case comStmtExecute:
			if recCanon.canonSQL != liveCanon.canonSQL || len(expExec.Parameters) != len(recCanon.paramPerm) || len(recCanon.paramPerm) != len(liveCanon.paramPerm) {
				return false, dynamicval.VerdictDifferent, "", "", false, false
			}
			for i := range expExec.Parameters {
				if expExec.Parameters[i].Name != "" || actExec.Parameters[i].Name != "" {
					return false, dynamicval.VerdictDifferent, "", "", false, false
				}
			}
			checkTypes := typesSentByBoth(expExec, actExec)
			overall := dynamicval.VerdictAppMinted
			for k := range liveCanon.paramPerm {
				rIdx := recCanon.paramPerm[k]
				lIdx := liveCanon.paramPerm[k]
				rp := expExec.Parameters[rIdx]
				lp := actExec.Parameters[lIdx]
				if checkTypes && (rp.Type != lp.Type || rp.Unsigned != lp.Unsigned) {
					return false, dynamicval.VerdictDifferent, "", "", false, false
				}
				if sameMySQLParamExact(rp, lp, checkTypes) {
					continue
				}
				rNoiseTxt, rNoiseOK := rawMySQLParamScalarText(rp.Value)
				if !rNoiseOK {
					if rb, ok := extractRawBinaryBytes(rp.Value); ok {
						rNoiseTxt = string(rb)
					}
				}
				lNoiseTxt, lNoiseOK := rawMySQLParamScalarText(lp.Value)
				if !lNoiseOK {
					if lb, ok := extractRawBinaryBytes(lp.Value); ok {
						lNoiseTxt = string(lb)
					}
				}
				if isMySQLBodyPathNoisy(m, gate, "body.parameters."+strconv.Itoa(rIdx)+".value", rNoiseTxt, lNoiseTxt) ||
					isMySQLBodyPathNoisy(m, gate, "body.parameters."+strconv.Itoa(rIdx), rNoiseTxt, lNoiseTxt) {
					if (rp.Value == nil) != (lp.Value == nil) || mysqlParamBroadKind(rp.Value) != mysqlParamBroadKind(lp.Value) {
						return false, dynamicval.VerdictDifferent, "", "", false, false
					}
					continue
				}
				rBin, rIsBin := extractRawBinaryBytes(rp.Value)
				recNoisy := false
				if rIsBin {
					recNoisy = nc.IsNoisy(string(rBin))
				} else if rTxt, rOK := rawMySQLParamScalarText(rp.Value); rOK {
					recNoisy = nc.IsNoisy(rTxt)
				}
				if recNoisy {
					rvForMask := rp.Value
					if rIsBin {
						rvForMask = rBin
					}
					lvForMask := lp.Value
					if lBin, lIsBin := extractRawBinaryBytes(lp.Value); lIsBin {
						lvForMask = lBin
					}
					if !maskedMySQLParamMatch(rvForMask, lvForMask) {
						return false, dynamicval.VerdictDifferent, "", "", false, false
					}
					usedMask = true
					continue
				}
				if learnRound || rp.Value == nil || lp.Value == nil {
					return false, dynamicval.VerdictDifferent, "", "", false, false
				}
				colName := ""
				if k < len(liveCanon.paramCols) {
					colName = liveCanon.paramCols[k]
				}
				paramPath := "body.parameters." + strconv.Itoa(k) + ".value"
				leafEval := func(fp, rVal, lVal string) (dynamicval.Verdict, string) {
					fn := colName
					if key, cut := strings.CutPrefix(fp, "json:"); cut {
						fn = key
					} else if strings.HasPrefix(fp, "json_key:") {
						fn = ""
					}
					return evaluateMySQLCompoundOrIdentPairWithTracker(ctx, fn, rVal, lVal, opts, false, &tracker)
				}
				var fv dynamicval.Verdict
				var fr string
				if rBin, rIsBin := extractRawBinaryBytes(rp.Value); rIsBin {
					if lBin, lIsBin := extractRawBinaryBytes(lp.Value); lIsBin {
						fv, fr = evaluateBinaryBytesPair(ctx, paramPath, rBin, lBin, true, true, leafEval)
					} else {
						return false, dynamicval.VerdictDifferent, "", "", false, false
					}
				} else if rStr, rIsStr := rp.Value.(string); rIsStr {
					if lStr, lIsStr := lp.Value.(string); lIsStr {
						if !utf8.ValidString(rStr) || !utf8.ValidString(lStr) {
							fv, fr = evaluateBinaryBytesPair(ctx, paramPath, []byte(rStr), []byte(lStr), false, false, leafEval)
						} else {
							fv, fr = evaluateUTF8StringPair(ctx, paramPath, rStr, lStr, true, true, leafEval)
						}
					} else {
						return false, dynamicval.VerdictDifferent, "", "", false, false
					}
				} else if rTxt, rOK := rawMySQLParamScalarText(rp.Value); rOK {
					if mysqlParamBroadKind(rp.Value) != mysqlParamBroadKind(lp.Value) {
						return false, dynamicval.VerdictDifferent, "", "", false, false
					}
					if lTxt, lOK := rawMySQLParamScalarText(lp.Value); lOK && rTxt != lTxt {
						rs, ls := normalizeEpochNumberPair(rTxt, lTxt)
						fv, fr = leafEval(paramPath, rs, ls)
					} else {
						return false, dynamicval.VerdictDifferent, "", "", false, false
					}
				} else {
					return false, dynamicval.VerdictDifferent, "", "", false, false
				}
				if fv == dynamicval.VerdictDifferent {
					return false, dynamicval.VerdictDifferent, "", "", false, false
				}
				if fv == dynamicval.VerdictUnclear {
					if isMySQLStructuralUnclearReason(fr) {
						tracker.noteNonMeasured()
					}
					if overall != dynamicval.VerdictUnclear {
						overall = dynamicval.VerdictUnclear
						uPath = paramPath
						uReason = fr
					}
				}
			}
			return true, overall, uPath, uReason, usedMask, overall == dynamicval.VerdictUnclear && tracker.onlyMeasured()
		}
		return false, dynamicval.VerdictDifferent, "", "", false, false
	}

	evalTier := func(wantOwn bool) mysqlExcusedPick {
		// Pass 1 (Points 13 & 19): walk unused candidates in recorded order and
		// take the first where every value is strictly equal or at the exact
		// SameClockDistance from RecordedAt before any dynamicval/Unclear fit
		// so equal reordered recordings beat earlier UNCLEAR ones while moved
		// dates on a later day keep their clock-distance pairing.
		seenExact := make(map[*models.Mock]struct{}, min(len(cands), 16))
		for i, m := range cands {
			if i&0xff == 0 && ctx != nil && ctx.Err() != nil {
				return mysqlExcusedPick{}
			}
			if m == nil {
				continue
			}
			if _, dup := seenExact[m]; dup {
				continue
			}
			seenExact[m] = struct{}{}
			if testsOwn != nil && testsOwn(m) != wantOwn {
				continue
			}
			if reorderedMockMatchesExactOrClock(m, gate, reqType, liveSQL, liveCanon, actQuery, actExec, baseOpts, !learnRound) {
				return mysqlExcusedPick{mock: m, verdict: dynamicval.VerdictAppMinted}
			}
		}

		var firstApp *models.Mock
		var firstUnclear *models.Mock
		unclearPath, unclearReason := "", ""
		firstAppMasked, firstUnclearMasked := false, false
		firstUnclearMeasuredOnly := false
		evaluated := 0
		seenPtr := make(map[*models.Mock]struct{}, min(len(cands), 16))
		for _, m := range cands {
			if ctx != nil && ctx.Err() != nil {
				return mysqlExcusedPick{}
			}
			if m == nil {
				continue
			}
			if _, dup := seenPtr[m]; dup {
				continue
			}
			seenPtr[m] = struct{}{}
			if testsOwn != nil && testsOwn(m) != wantOwn {
				continue
			}
			if evaluated >= maxUniqueFitCandidates {
				break
			}
			evaluated++
			fit, v, up, ur, masked, measuredOnly := evalMock(m)
			if !fit {
				continue
			}
			if v == dynamicval.VerdictAppMinted {
				if firstApp == nil || (firstAppMasked && !masked) {
					firstApp = m
					firstAppMasked = masked
					if !masked {
						break
					}
				}
			} else if (!appMadeOrOrderOnly || measuredOnly) && (firstUnclear == nil || (firstUnclearMasked && !masked)) {
				firstUnclear = m
				unclearPath, unclearReason = up, ur
				firstUnclearMasked = masked
				firstUnclearMeasuredOnly = measuredOnly
				// Stop at the first fit in recorded order (Point 25 / 28 / M2),
				// also when Unclear, unless masked (keep scanning for an unmasked fit).
				if !masked && firstApp == nil {
					break
				}
			}
		}
		if firstApp != nil {
			if firstAppMasked && !probed {
				noteMySQLMaskedServe(logger, mockDb, firstApp.Name)
			}
			return mysqlExcusedPick{mock: firstApp, verdict: dynamicval.VerdictAppMinted, masked: firstAppMasked}
		}
		if firstUnclear != nil {
			if firstUnclearMasked && !probed {
				noteMySQLMaskedServe(logger, mockDb, firstUnclear.Name)
			}
			if !probed {
				noticeMySQLUnclearOnce(logger, mockDb, unclearPath, unclearReason, shape)
			}
			return mysqlExcusedPick{
				mock:          firstUnclear,
				verdict:       dynamicval.VerdictUnclear,
				masked:        firstUnclearMasked,
				measuredOnly:  firstUnclearMeasuredOnly,
				unclearPath:   unclearPath,
				unclearReason: unclearReason,
			}
		}
		return mysqlExcusedPick{}
	}

	if pick := evalTier(true); pick.mock != nil {
		return pick
	}
	if appMadeOrOrderOnly {
		return mysqlExcusedPick{}
	}
	return evalTier(false)
}

// pickMySQLClockDistanceReadMock selects the first unused own recording whose
// differing literals/parameters ALL satisfy dynamicval.SameClockDistance
// (Point 19 moved dates across days) without running Door (d) Unclear or
// non-clock AppMinted matching. Used for a READ whose exact request exists
// elsewhere in the staged set (e.g. Test 1 recorded D-1, Test 2 recorded D,
// and on D+1 Test 1 asks D).
func pickMySQLClockDistanceReadMock(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	cands []*models.Mock,
	testsOwn func(*models.Mock) bool,
	liveSQL string,
	req mysql.Request,
	reordered bool,
) *models.Mock {
	if len(cands) == 0 || liveSQL == "" || req.Header == nil || isMySQLLearnRound(ctx) {
		return nil
	}
	baseOpts := newMySQLDynamicValBaseOpts(nil, mockDb)
	if baseOpts.Now.IsZero() {
		return nil
	}
	reqType := req.Header.Type
	var actQuery *mysql.QueryPacket
	var actExec *mysql.StmtExecutePacket
	switch reqType {
	case comQuery:
		actQuery, _ = req.Message.(*mysql.QueryPacket)
		if actQuery == nil {
			return nil
		}
	case comStmtExecute:
		actExec, _ = req.Message.(*mysql.StmtExecutePacket)
		if actExec == nil {
			return nil
		}
	default:
		return nil
	}

	if reordered {
		liveCanon, ok := canonicalizeReorderedWriteSQL(liveSQL)
		if !ok || !reorderedLiveMayHaveClockDate(reqType, liveCanon, actQuery, actExec) {
			return nil
		}
		for i, m := range cands {
			if i&0xff == 0 && ctx != nil && ctx.Err() != nil {
				return nil
			}
			if m == nil || (testsOwn != nil && !testsOwn(m)) {
				continue
			}
			if reorderedMockMatchesExactOrClock(m, gate, reqType, liveSQL, liveCanon, actQuery, actExec, baseOpts, true) {
				return m
			}
		}
		return nil
	}

	fnames := extractSQLValueFieldNames(liveSQL)
	var liveShape *queryShape
	var liveParams []mysql.Parameter
	if reqType == comQuery {
		liveShape = extractQueryShape(liveSQL)
		if liveShape == nil || !liveShape.ok || len(liveShape.literals) == 0 {
			return nil
		}
	} else {
		liveParams = executeOwnParameters(actExec, -1)
		if len(liveParams) == 0 {
			return nil
		}
	}

	for i, m := range cands {
		if i&0xff == 0 && ctx != nil && ctx.Err() != nil {
			return nil
		}
		if m == nil || len(m.Spec.MySQLRequests) == 0 || len(m.Spec.MySQLResponses) == 0 {
			continue
		}
		if testsOwn != nil && !testsOwn(m) {
			continue
		}
		if m.Spec.ReqTimestampMock.IsZero() {
			continue
		}
		switch reqType {
		case comQuery:
			var expQuery *mysql.QueryPacket
			for j := range m.Spec.MySQLRequests {
				if qp, ok := m.Spec.MySQLRequests[j].Message.(*mysql.QueryPacket); ok && qp != nil && qp.Query != "" {
					expQuery = qp
					break
				}
			}
			if expQuery == nil {
				continue
			}
			if (len(expQuery.Parameters) > 0 || len(actQuery.Parameters) > 0) && !sameMySQLQueryParamsSlice(expQuery.Parameters, actQuery.Parameters) {
				continue
			}
			recShape := extractQueryShape(sqlStatementIdentity(expQuery.Query))
			if recShape == nil || !recShape.ok || recShape.template != liveShape.template || recShape.comments != liveShape.comments || len(recShape.literals) != len(liveShape.literals) {
				continue
			}
			allOK := true
			anyDiff := false
			for k := range liveShape.literals {
				if recShape.literals[k] == liveShape.literals[k] {
					continue
				}
				anyDiff = true
				cOpts := baseOpts
				cOpts.RecordedAt = m.Spec.ReqTimestampMock
				if k < len(fnames.litCols) {
					cOpts.FieldName = fnames.litCols[k]
				}
				if !dynamicval.SameClockDistance(recShape.literals[k], liveShape.literals[k], cOpts) {
					allOK = false
					break
				}
			}
			if allOK && anyDiff {
				return m
			}
		case comStmtExecute:
			var expExec *mysql.StmtExecutePacket
			recSQL := ""
			if gate != nil {
				recSQL = gate.queries[m]
			}
			for j := range m.Spec.MySQLRequests {
				if ep, ok := m.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); ok && ep != nil {
					expExec = ep
					if recSQL == "" {
						if stored := m.Spec.MySQLRequests[j].StoredQuery(); stored != "" {
							recSQL = sqlStatementIdentity(stored)
						}
					}
					break
				}
			}
			if expExec == nil || recSQL == "" || !strings.EqualFold(recSQL, liveSQL) {
				continue
			}
			recParams := expExec.Parameters[:recordedAttributesFrom(expExec, actExec, true, len(liveParams))]
			if len(recParams) != len(liveParams) {
				continue
			}
			checkTypes := typesSentByBoth(expExec, actExec)
			allOK := true
			anyDiff := false
			for k := range liveParams {
				rp, lp := recParams[k], liveParams[k]
				if checkTypes && (rp.Type != lp.Type || rp.Unsigned != lp.Unsigned || rp.Name != lp.Name) {
					allOK = false
					break
				}
				if sameMySQLParamExact(rp, lp, checkTypes) {
					continue
				}
				anyDiff = true
				if mysqlParamBroadKind(rp.Value) != mysqlParamBroadKind(lp.Value) {
					allOK = false
					break
				}
				rs, rOK := rawMySQLParamScalarText(rp.Value)
				ls, lOK := rawMySQLParamScalarText(lp.Value)
				if !rOK || !lOK {
					allOK = false
					break
				}
				cOpts := baseOpts
				cOpts.RecordedAt = m.Spec.ReqTimestampMock
				if k < len(fnames.paramCols) {
					cOpts.FieldName = fnames.paramCols[k]
				}
				if !dynamicval.SameClockDistance(rs, ls, cOpts) {
					allOK = false
					break
				}
			}
			if allOK && anyDiff {
				return m
			}
		}
	}
	return nil
}
