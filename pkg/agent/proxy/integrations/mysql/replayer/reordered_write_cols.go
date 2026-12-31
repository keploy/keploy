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
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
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
	litWriteCol   []bool
	paramPerm     []int
	paramCols     []string
	paramWriteCol []bool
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
	n += len(res.litWriteCol) + len(res.paramWriteCol)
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
		litWriteCol:   fnames.litWriteCol,
		paramPerm:     paramPerm,
		paramCols:     fnames.paramCols,
		paramWriteCol: fnames.paramWriteCol,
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
		for cand := low; cand != ""; {
			short := strings.TrimPrefix(cand, "body.")
			pats, ok := gate.userBodyNoise[short]
			if !ok {
				pats, ok = gate.userBodyNoise[cand]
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
			dot := strings.LastIndexByte(cand, '.')
			if dot <= 0 {
				break
			}
			cand = cand[:dot]
		}
	}
	effective := m
	if gate != nil && m != nil {
		effective = gate.mockWithShapeNoise(m)
	}
	if effective != nil && len(effective.Spec.ReqBodyNoise) > 0 {
		for cand := path; cand != ""; {
			if _, ok := effective.Spec.ReqBodyNoise[cand]; ok {
				return true
			}
			dot := strings.LastIndexByte(cand, '.')
			if dot <= 0 {
				break
			}
			cand = cand[:dot]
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
// so large uploads are never copied twice. Callers always verify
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
// literals with SHA-256).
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
// could plausibly be a calendar date/period/timestamp for SameClockDistance
// matching.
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
	return reorderedMockMatchesExactOrClock(nil, m, gate, reqType, liveSQL, liveCanon, actQuery, actExec, dynamicval.Options{}, false)
}

// reorderedMockMatchesExactOrClock reports whether m matches the live request
// in canonical column/condition order with every literal/parameter either
// strictly equal or (when allowClock is true) at the exact SameClockDistance
// relative to m.Spec.ReqTimestampMock and baseOpts.Now.
func reorderedMockMatchesExactOrClock(
	mockDb integrations.MockMemDb,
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
	matched, _ := reorderedMockMatchesExactOrClockDetail(mockDb, m, gate, reqType, liveSQL, liveCanon, actQuery, actExec, baseOpts, allowClock)
	return matched
}

func reorderedMockMatchesExactOrClockDetail(
	mockDb integrations.MockMemDb,
	m *models.Mock,
	gate *strictGate,
	reqType string,
	liveSQL string,
	liveCanon canonicalWriteSQL,
	actQuery *mysql.QueryPacket,
	actExec *mysql.StmtExecutePacket,
	baseOpts dynamicval.Options,
	allowClock bool,
) (matched bool, clockShifted bool) {
	if m == nil || len(m.Spec.MySQLRequests) == 0 || len(m.Spec.MySQLResponses) == 0 {
		return false, false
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
				return false, false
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
			return false, false
		}
	default:
		return false, false
	}
	if recSQL == "" || recSQL == liveSQL {
		return false, false
	}
	recCanon, recOK := canonicalizeReorderedWriteSQL(recSQL)
	if !recOK || recCanon.canonComments != liveCanon.canonComments {
		return false, false
	}
	canClock := allowClock && !baseOpts.Now.IsZero() && !m.Spec.ReqTimestampMock.IsZero()
	switch reqType {
	case comStmtPrepare:
		return recCanon.canonSQL == liveCanon.canonSQL, false
	case comQuery:
		if recCanon.canonTemplate != liveCanon.canonTemplate || len(recCanon.literals) != len(liveCanon.literals) {
			return false, false
		}
		fnames := extractSQLValueFieldNames(liveSQL)
		for k := range liveCanon.literals {
			if recCanon.litIsStr[k] != liveCanon.litIsStr[k] {
				return false, false
			}
			if recCanon.literals[k] == liveCanon.literals[k] {
				continue
			}
			if !canClock {
				return false, false
			}
			cOpts := baseOpts
			cOpts.RecordedAt = m.Spec.ReqTimestampMock
			if mysqlLiveValueKnownFromInbound(mockDb, cOpts, liveCanon.literals[k]) {
				return false, false
			}
			if k < len(liveCanon.litCols) {
				cOpts.FieldName = liveCanon.litCols[k]
			}
			if dynamicval.IsWeekdayCalendarPair(cOpts.FieldName, unquoteSQLLiteral(recCanon.literals[k]), unquoteSQLLiteral(liveCanon.literals[k])) {
				return false, false
			}
			isWriteCol := k < len(liveCanon.litPerm) && liveCanon.litPerm[k] >= 0 && liveCanon.litPerm[k] < len(fnames.litWriteCol) && fnames.litWriteCol[liveCanon.litPerm[k]]
			cOpts.ClockZonePinReadOnly = !isWriteCol
			if !mysqlValueStrictClockDistance(recCanon.literals[k], liveCanon.literals[k], cOpts) {
				return false, false
			}
			clockShifted = true
		}
		return true, clockShifted
	case comStmtExecute:
		if actExec == nil || recCanon.canonSQL != liveCanon.canonSQL || len(expExec.Parameters) != len(recCanon.paramPerm) || len(recCanon.paramPerm) != len(liveCanon.paramPerm) || len(actExec.Parameters) != len(liveCanon.paramPerm) {
			return false, false
		}
		for i := range expExec.Parameters {
			if expExec.Parameters[i].Name != "" || actExec.Parameters[i].Name != "" {
				return false, false
			}
		}
		fnames := extractSQLValueFieldNames(liveSQL)
		checkTypes := typesSentByBoth(expExec, actExec)
		for k := range liveCanon.paramPerm {
			rp := expExec.Parameters[recCanon.paramPerm[k]]
			lp := actExec.Parameters[liveCanon.paramPerm[k]]
			if checkTypes && (rp.Type != lp.Type || rp.Unsigned != lp.Unsigned) {
				return false, false
			}
			if sameMySQLParamExact(rp, lp, checkTypes) {
				continue
			}
			if !canClock || mysqlParamBroadKind(rp.Value) != mysqlParamBroadKind(lp.Value) {
				return false, false
			}
			rs, rOK := rawMySQLParamScalarText(rp.Value)
			ls, lOK := rawMySQLParamScalarText(lp.Value)
			if !rOK || !lOK {
				return false, false
			}
			cOpts := baseOpts
			cOpts.RecordedAt = m.Spec.ReqTimestampMock
			if mysqlLiveValueKnownFromInbound(mockDb, cOpts, ls) {
				return false, false
			}
			if k < len(liveCanon.paramCols) {
				cOpts.FieldName = liveCanon.paramCols[k]
			}
			if dynamicval.IsWeekdayCalendarPair(cOpts.FieldName, unquoteSQLLiteral(rs), unquoteSQLLiteral(ls)) {
				return false, false
			}
			li := liveCanon.paramPerm[k]
			isWriteCol := li >= 0 && li < len(fnames.paramWriteCol) && fnames.paramWriteCol[li]
			cOpts.ClockZonePinReadOnly = !isWriteCol
			if !mysqlValueStrictClockDistance(rs, ls, cOpts) {
				return false, false
			}
			clockShifted = true
		}
		return true, clockShifted
	default:
		return false, false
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
	return pickReorderedMySQLWriteMockWithStop(ctx, logger, mockDb, gate, cands, testsOwn, liveSQL, req, appMadeOrOrderOnly, probed, nil)
}

func pickReorderedMySQLWriteMockWithStop(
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
	canStopUnclear func(*models.Mock) bool,
) mysqlExcusedPick {
	if len(cands) == 0 || liveSQL == "" || req.Header == nil {
		return mysqlExcusedPick{}
	}
	liveCanon, ok := canonicalizeReorderedWriteSQL(liveSQL)
	if !ok {
		return mysqlExcusedPick{}
	}
	learnRound := isMySQLLearnRound(ctx)
	if !learnRound && integrations.MockReplaySession(mockDb) {
		return mysqlExcusedPick{}
	}
	var baseOpts dynamicval.Options
	if !learnRound {
		if probed {
			baseOpts = newMySQLDynamicValBaseOpts(nil, mockDb)
		} else {
			baseOpts = newMySQLDynamicValBaseOpts(logger, mockDb)
		}
		baseOpts.AppZone = mysqlAppZoneOf(ctx)
	}
	shape := sqlLogShape(liveSQL)
	reqType := req.Header.Type
	actExec, _ := req.Message.(*mysql.StmtExecutePacket)
	actQuery, _ := req.Message.(*mysql.QueryPacket)
	if reqType == comStmtExecute && (actExec == nil || len(actExec.Parameters) != len(liveCanon.paramPerm)) {
		return mysqlExcusedPick{}
	}

	lastEvalRank := mysqlCandRank{unclear: 1 << 30}
	lastEvalShortUnrecCode := false
	lastEvalOutsideKind := dynamicval.KindNone
	lastEvalLockField := ""
	isLockCall := integrations.ClassifyLockShape(liveSQL, "")
	var reordRCLookup func(canonSlot int, fieldName, liveVal string, opts dynamicval.Options) (dynamicval.Verdict, string)
	if !learnRound {
		reordRCLookup = newMySQLReorderedRandomCodeLookup(mockDb, req, liveSQL, liveCanon, cands)
	}
	liveDateSlots := countMySQLLiveDateSlots(req, liveSQL, -1)
	liveReqDateSlots := 0
	if liveDateSlots > 0 {
		liveReqDateSlots = countMySQLLiveReqDateSlots(mockDb, req, liveSQL, -1, baseOpts)
	}
	evalMock := func(m *models.Mock, orderIdx int, candPin *dynamicval.ClockZonePin) (fit bool, verdict dynamicval.Verdict, uPath, uReason string, usedMask bool, measuredOnly bool) {
		lastEvalRank = mysqlCandRank{unclear: 1 << 30}
		lastEvalShortUnrecCode = false
		lastEvalOutsideKind = dynamicval.KindNone
		lastEvalLockField = ""
		if m == nil || len(m.Spec.MySQLRequests) == 0 || len(m.Spec.MySQLResponses) == 0 {
			return false, dynamicval.VerdictDifferent, "", "", false, false
		}
		var tracker mysqlUnclearTracker
		eqNonDate := 0
		knownReqDateEq := 0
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

		nc := mysqlRequestNoiseChecker(m)
		opts := baseOpts
		opts.RecordedAt = m.Spec.ReqTimestampMock
		if candPin != nil {
			opts.ClockZonePin = candPin
		}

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
					if mysqlValueLooksLikeClockDateOrTime(lv) {
						if mysqlLiveValueKnownFromInbound(mockDb, opts, lv) {
							knownReqDateEq++
						}
					} else {
						colName := ""
						if k < len(liveCanon.litCols) {
							colName = liveCanon.litCols[k]
						}
						if !isMySQLMeasuredEqualLeaf(colName, lv) {
							eqNonDate++
						}
					}
					continue
				}
				noisyLit := k < len(recCanon.litPerm) && isMySQLBodyPathNoisy(m, gate, "body.query.literals."+strconv.Itoa(recCanon.litPerm[k]), rv, lv)
				if nc.IsNoisy(rv) {
					if !maskedMySQLValueMatch(rv, lv) {
						return false, dynamicval.VerdictDifferent, "", "", false, false
					}
					usedMask = true
					continue
				}
				if learnRound {
					if noisyLit {
						continue
					}
					return false, dynamicval.VerdictDifferent, "", "", false, false
				}
				colName := ""
				if k < len(liveCanon.litCols) {
					colName = liveCanon.litCols[k]
				}
				isWriteCol := k < len(liveCanon.litWriteCol) && liveCanon.litWriteCol[k]
				litPath := "body.query.literals." + strconv.Itoa(k)
				canonSlot := k
				leafEval := func(fp, rVal, lVal string) (dynamicval.Verdict, string) {
					fn := colName
					isTopScalar := true
					if key, cut := strings.CutPrefix(fp, "json:"); cut {
						fn = key
						isTopScalar = false
					} else if strings.HasPrefix(fp, "json_key:") {
						fn = ""
						isTopScalar = false
					}
					var rcCheck mysqlRandomCodeLeafCheck
					if isTopScalar && reordRCLookup != nil {
						rcCheck = func(f, lv string, callOpts dynamicval.Options) (dynamicval.Verdict, string) {
							return reordRCLookup(canonSlot, f, lv, callOpts)
						}
					}
					callOpts := opts
					if !isWriteCol {
						callOpts.ClockZonePinReadOnly = true
					}
					return evaluateMySQLCompoundOrIdentPairWithRandomCode(ctx, fn, rVal, lVal, callOpts, &tracker, rcCheck)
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
					if noisyLit {
						tracker.noteNonMeasured()
						fv, fr = dynamicval.VerdictUnclear, "noise_mark"
					} else {
						return false, dynamicval.VerdictDifferent, "", "", false, false
					}
				}
				if fv == dynamicval.VerdictUnclear {
					if fr != "noise_mark" && gate != nil && k < len(recCanon.litPerm) {
						recLitPath := "body.query.literals." + strconv.Itoa(recCanon.litPerm[k])
						if lctx := gate.getLearnedMarkCtx(); lctx != nil && lctx.blocksUnmarkedUnclearPath(m, recLitPath, rv, lv) {
							return false, dynamicval.VerdictDifferent, "", "", false, false
						}
					}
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
			u := 0
			if overall == dynamicval.VerdictUnclear {
				u = tracker.effectiveUnclear()
			}
			lastEvalShortUnrecCode = tracker.sawShortUnrecognizedCode
			lastEvalOutsideKind = tracker.outsideGuardKind()
			lastEvalLockField = tracker.unclearLockField
			lastEvalRank = mysqlCandRank{
				unclear:            u,
				diffLeaves:         tracker.diffLeaves,
				knownReqDateEqual:  knownReqDateEq,
				sameMonthDates:     tracker.sameMonthDates,
				strictClockDates:   tracker.strictClockDates,
				weekPeriodFallback: tracker.weekPeriodOnly(),
				equalNonDateLeaves: eqNonDate,
				served:             isMySQLMockServedInReplay(mockDb, m.Name),
				orderIdx:           orderIdx,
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
					if ls, ok := rawMySQLParamScalarText(lp.Value); ok && mysqlValueLooksLikeClockDateOrTime(ls) {
						if mysqlLiveValueKnownFromInbound(mockDb, opts, ls) {
							knownReqDateEq++
						}
					} else {
						colName := ""
						if k < len(liveCanon.paramCols) {
							colName = liveCanon.paramCols[k]
						}
						ls, _ := rawMySQLParamScalarText(lp.Value)
						if !isMySQLMeasuredEqualLeaf(colName, ls) {
							eqNonDate++
						}
					}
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
				noisyParam := isMySQLBodyPathNoisy(m, gate, "body.parameters."+strconv.Itoa(rIdx)+".value", rNoiseTxt, lNoiseTxt) ||
					isMySQLBodyPathNoisy(m, gate, "body.parameters."+strconv.Itoa(rIdx), rNoiseTxt, lNoiseTxt)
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
				if learnRound {
					if noisyParam && (rp.Value == nil) == (lp.Value == nil) && mysqlParamBroadKind(rp.Value) == mysqlParamBroadKind(lp.Value) {
						continue
					}
					return false, dynamicval.VerdictDifferent, "", "", false, false
				}
				if rp.Value == nil || lp.Value == nil {
					return false, dynamicval.VerdictDifferent, "", "", false, false
				}
				colName := ""
				if k < len(liveCanon.paramCols) {
					colName = liveCanon.paramCols[k]
				}
				isWriteCol := k < len(liveCanon.paramWriteCol) && liveCanon.paramWriteCol[k]
				paramPath := "body.parameters." + strconv.Itoa(k) + ".value"
				canonSlot := k
				leafEval := func(fp, rVal, lVal string) (dynamicval.Verdict, string) {
					fn := colName
					isTopScalar := true
					if key, cut := strings.CutPrefix(fp, "json:"); cut {
						fn = key
						isTopScalar = false
					} else if strings.HasPrefix(fp, "json_key:") {
						fn = ""
						isTopScalar = false
					}
					var rcCheck mysqlRandomCodeLeafCheck
					if isTopScalar && reordRCLookup != nil {
						rcCheck = func(f, lv string, callOpts dynamicval.Options) (dynamicval.Verdict, string) {
							return reordRCLookup(canonSlot, f, lv, callOpts)
						}
					}
					callOpts := opts
					if !isWriteCol {
						callOpts.ClockZonePinReadOnly = true
					}
					return evaluateMySQLCompoundOrIdentPairWithRandomCode(ctx, fn, rVal, lVal, callOpts, &tracker, rcCheck)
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
					if noisyParam && mysqlParamBroadKind(rp.Value) == mysqlParamBroadKind(lp.Value) {
						tracker.noteNonMeasured()
						fv, fr = dynamicval.VerdictUnclear, "noise_mark"
					} else {
						return false, dynamicval.VerdictDifferent, "", "", false, false
					}
				}
				if fv == dynamicval.VerdictUnclear {
					if fr != "noise_mark" && gate != nil && k < len(recCanon.paramPerm) {
						recParamPath := "body.parameters." + strconv.Itoa(recCanon.paramPerm[k]) + ".value"
						if rTxt, rOK := rawMySQLParamScalarText(rp.Value); rOK {
							if lTxt, lOK := rawMySQLParamScalarText(lp.Value); lOK {
								if lctx := gate.getLearnedMarkCtx(); lctx != nil && lctx.blocksUnmarkedUnclearPath(m, recParamPath, rTxt, lTxt) {
									return false, dynamicval.VerdictDifferent, "", "", false, false
								}
							}
						}
					}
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
			u := 0
			if overall == dynamicval.VerdictUnclear {
				u = tracker.effectiveUnclear()
			}
			lastEvalShortUnrecCode = tracker.sawShortUnrecognizedCode
			lastEvalOutsideKind = tracker.outsideGuardKind()
			lastEvalLockField = tracker.unclearLockField
			lastEvalRank = mysqlCandRank{
				unclear:            u,
				diffLeaves:         tracker.diffLeaves,
				knownReqDateEqual:  knownReqDateEq,
				sameMonthDates:     tracker.sameMonthDates,
				strictClockDates:   tracker.strictClockDates,
				weekPeriodFallback: tracker.weekPeriodOnly(),
				equalNonDateLeaves: eqNonDate,
				served:             isMySQLMockServedInReplay(mockDb, m.Name),
				orderIdx:           orderIdx,
			}
			return true, overall, uPath, uReason, usedMask, overall == dynamicval.VerdictUnclear && tracker.onlyMeasured()
		}
		return false, dynamicval.VerdictDifferent, "", "", false, false
	}

	isWrite := liveSQL != "" && !sqlIsReadOnly(liveSQL)
	isOutsideWrite := isWrite && integrations.IsOutsideTest(mockDb)
	var spentMemo mysqlSpentClockWriteMemo
	evalTier := func(wantOwn bool) (mysqlExcusedPick, bool) {
		// Pass 1: walk candidates in recorded order where every value is
		// strictly equal or (for non-inbound dates) at the exact clock
		// distance. The earliest unserved fitting recording wins (falling back
		// to the earliest already-served one only if no unserved recording
		// fits).
		seenExact := make(map[*models.Mock]struct{}, min(len(cands), 16))
		var firstServedPass1 *models.Mock
		var firstServedPass1Pin *dynamicval.ClockZonePin
		for i, m := range cands {
			if i&0xff == 0 && ctx != nil && ctx.Err() != nil {
				return mysqlExcusedPick{}, false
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
			if isOutsideWrite && (isMySQLOutsideUsedByEitherLedger(mockDb, m.Name) || mysqlOutsideWriteBelongsToAnyTest(mockDb, m)) {
				continue
			}
			if isWrite && !mysqlChangedWriteAllowedBySharedGuard(mockDb, m, true) {
				continue
			}
			candOpts := baseOpts
			candOpts.ClockZonePin = baseOpts.ClockZonePin.Clone()
			if matched, usedClock := reorderedMockMatchesExactOrClockDetail(mockDb, m, gate, reqType, liveSQL, liveCanon, actQuery, actExec, candOpts, !learnRound); matched {
				if !isMySQLMockServedInReplay(mockDb, m.Name) {
					if !probed {
						baseOpts.ClockZonePin.CommitFrom(candOpts.ClockZonePin)
					}
					return mysqlExcusedPick{mock: m, verdict: dynamicval.VerdictAppMinted, clockZonePin: candOpts.ClockZonePin}, !usedClock
				}
				if !isWrite && firstServedPass1 == nil {
					firstServedPass1 = m
					firstServedPass1Pin = candOpts.ClockZonePin
				}
			}
		}
		if firstServedPass1 != nil {
			if !probed {
				baseOpts.ClockZonePin.CommitFrom(firstServedPass1Pin)
			}
			return mysqlExcusedPick{mock: firstServedPass1, verdict: dynamicval.VerdictAppMinted, clockZonePin: firstServedPass1Pin}, false
		}

		var firstApp *models.Mock
		var firstUnclear *models.Mock
		var firstAppPin *dynamicval.ClockZonePin
		var firstUnclearPin *dynamicval.ClockZonePin
		unclearPath, unclearReason := "", ""
		firstAppMasked, firstUnclearMasked := false, false
		firstUnclearMeasuredOnly := false
		firstAppRank := mysqlCandRank{unclear: 1 << 30, diffLeaves: 1 << 30}
		firstUnclearRank := mysqlCandRank{unclear: 1 << 30, diffLeaves: 1 << 30}
		evaluated := 0
		tierCands := promoteMySQLLongTextCandsWithOpts(cands, req, liveSQL, -1, baseOpts, true)
		seenPtr := make(map[*models.Mock]struct{}, min(len(tierCands), 16))
		for _, m := range tierCands {
			if ctx != nil && ctx.Err() != nil {
				return mysqlExcusedPick{}, false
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
			isOutsideCand := integrations.IsOutsideTest(mockDb) || mysqlMockIsOutsideTest(mockDb, m, wantOwn)
			if isOutsideWrite {
				if isMySQLOutsideUsedByEitherLedger(mockDb, m.Name) || mysqlOutsideWriteBelongsToAnyTest(mockDb, m) {
					continue
				}
			} else if isWrite && mysqlMockIsOutsideTest(mockDb, m, wantOwn) && isMySQLMockServedInReplay(mockDb, m.Name) {
				continue
			}
			candOpts := baseOpts
			candOpts.ClockZonePin = baseOpts.ClockZonePin.Clone()
			if mysqlReorderedCandidateHasClockDistanceMismatch(mockDb, m, gate, reqType, liveSQL, liveCanon, req, candOpts, isWrite, appMadeOrOrderOnly, isOutsideCand, &spentMemo) {
				continue
			}
			evaluated++
			fit, v, up, ur, masked, measuredOnly := evalMock(m, evaluated, candOpts.ClockZonePin)
			if !fit {
				continue
			}
			if v == dynamicval.VerdictAppMinted {
				if isWrite && !mysqlChangedWriteAllowedBySharedGuard(mockDb, m, true) {
					continue
				}
				if lastEvalRank.diffLeaves > 0 && !mysqlOutsideChangedAllowed(mockDb, m, dynamicval.VerdictAppMinted, lastEvalOutsideKind, masked, isWrite) {
					continue
				}
				better := firstApp == nil || (firstAppMasked && !masked)
				if !better && firstAppMasked == masked {
					if isOutsideWrite {
						b, _ := lastEvalRank.outsideWriteBetter(firstAppRank)
						better = b
					} else {
						better = lastEvalRank.betterThan(firstAppRank)
					}
				}
				if better {
					firstApp = m
					firstAppPin = candOpts.ClockZonePin
					firstAppMasked = masked
					firstAppRank = lastEvalRank
					if !isOutsideWrite && !masked && !firstAppRank.served && firstAppRank.knownReqDateEqual >= liveReqDateSlots && firstUnclear == nil {
						break
					}
				}
			} else if (!appMadeOrOrderOnly || measuredOnly) && (!isWrite || !isOutsideCand || !lastEvalShortUnrecCode) {
				markedNoise := masked && ur == "noise_mark"
				effVerdict := v
				if lastEvalRank.unclear == 0 && lastEvalLockField == "" && (lastEvalRank.strictClockDates > 0 || lastEvalRank.sameMonthDates > 0) {
					effVerdict = dynamicval.VerdictAppMinted
				}
				if !mysqlOutsideChangedAllowed(mockDb, m, effVerdict, lastEvalOutsideKind, markedNoise, isWrite, integrations.LockNameRefusalPolicy(isLockCall, lastEvalLockField)) {
					continue
				}
				if !markedNoise && integrations.BorrowedByChangedCall(mockDb, m.Name, effVerdict) {
					continue
				}
				better := firstUnclear == nil || (firstUnclearMasked && !masked)
				if !better && firstUnclearMasked == masked {
					if isOutsideWrite {
						better, _ = lastEvalRank.outsideWriteBetter(firstUnclearRank)
					} else {
						better = lastEvalRank.betterThan(firstUnclearRank)
					}
				}
				if better {
					firstUnclear = m
					firstUnclearPin = candOpts.ClockZonePin
					unclearPath, unclearReason = up, ur
					firstUnclearMasked = masked
					firstUnclearMeasuredOnly = measuredOnly
					firstUnclearRank = lastEvalRank
					if !isOutsideWrite && !masked && !firstUnclearRank.served && firstUnclearRank.knownReqDateEqual >= liveReqDateSlots &&
						firstApp == nil && canStopUnclear != nil && canStopUnclear(m) {
						break
					}
				}
			}
		}
		if firstApp != nil {
			if firstUnclear != nil && (firstAppMasked && !firstUnclearMasked || (firstAppMasked == firstUnclearMasked && firstUnclearRank.betterThan(firstAppRank))) {
				if !probed {
					baseOpts.ClockZonePin.CommitFrom(firstUnclearPin)
				}
				if firstUnclearMasked && !probed {
					noteMySQLMaskedServe(logger, mockDb, firstUnclear.Name)
				}
				if !probed {
					noticeMySQLUnclearOnce(logger, mockDb, firstUnclear.Name, unclearPath, unclearReason, shape)
				}
				return mysqlExcusedPick{
					mock:          firstUnclear,
					verdict:       dynamicval.VerdictUnclear,
					masked:        firstUnclearMasked,
					measuredOnly:  firstUnclearMeasuredOnly,
					unclearPath:   unclearPath,
					unclearReason: unclearReason,
					clockZonePin:  firstUnclearPin,
				}, false
			}
			if !probed {
				baseOpts.ClockZonePin.CommitFrom(firstAppPin)
			}
			if firstAppMasked && !probed {
				noteMySQLMaskedServe(logger, mockDb, firstApp.Name)
			}
			return mysqlExcusedPick{mock: firstApp, verdict: dynamicval.VerdictAppMinted, masked: firstAppMasked, clockZonePin: firstAppPin}, !firstAppMasked && firstAppRank.diffLeaves == 0
		}
		if firstUnclear != nil {
			if !probed {
				baseOpts.ClockZonePin.CommitFrom(firstUnclearPin)
			}
			if firstUnclearMasked && !probed {
				noteMySQLMaskedServe(logger, mockDb, firstUnclear.Name)
			}
			if !probed {
				noticeMySQLUnclearOnce(logger, mockDb, firstUnclear.Name, unclearPath, unclearReason, shape)
			}
			return mysqlExcusedPick{
				mock:          firstUnclear,
				verdict:       dynamicval.VerdictUnclear,
				masked:        firstUnclearMasked,
				measuredOnly:  firstUnclearMeasuredOnly,
				unclearPath:   unclearPath,
				unclearReason: unclearReason,
				clockZonePin:  firstUnclearPin,
			}, false
		}
		return mysqlExcusedPick{}, false
	}

	if pick, _ := evalTier(true); pick.mock != nil {
		if !probed && pick.verdict == dynamicval.VerdictAppMinted && mysqlMockIsOutsideTest(mockDb, pick.mock, true) {
			noticeMySQLDynamicLookAlikeOnce(logger, mockDb, shape)
			pick.lookAlike = true
		}
		return pick
	}
	if appMadeOrOrderOnly {
		return mysqlExcusedPick{}
	}
	pick, exactOrderOnly := evalTier(false)
	if pick.mock != nil && isWrite && mysqlIsInOpenTest(mockDb) && !exactOrderOnly {
		outsidePureOK := 0
		for _, m := range cands {
			if m != nil && (testsOwn == nil || !testsOwn(m)) {
				if _, ok := mysqlPureOKReceipt(m); ok {
					outsidePureOK++
					if outsidePureOK >= 2 {
						break
					}
				}
			}
		}
		if outsidePureOK < 2 {
			return mysqlExcusedPick{}
		}
		if _, ok := mysqlPureOKReceipt(pick.mock); !ok {
			return mysqlExcusedPick{}
		}
	}
	if pick.mock != nil && !probed && pick.verdict == dynamicval.VerdictAppMinted {
		noticeMySQLDynamicLookAlikeOnce(logger, mockDb, shape)
		pick.lookAlike = true
	}
	return pick
}

// mysqlMockIsOutsideTest reports whether m is a non-own or outside-test
// (startup/worker/background) recording rather than the open test's own
// per-test recording. Never inspects Lifetime because legacy promotion may
// place per-test MySQL mocks in the session tier.
func mysqlMockIsOutsideTest(mockDb integrations.MockMemDb, m *models.Mock, wantOwn bool) bool {
	if !wantOwn {
		return true
	}
	if m == nil {
		return false
	}
	if m.Name != "" && integrations.InBackground(mockDb, m.Name) {
		return true
	}
	if scope := m.Spec.Metadata["scope"]; scope == "startup" || scope == "worker" {
		return true
	}
	return false
}

// mysqlIsInOpenTest reports whether mockDb currently has an open test
// (either an exact test view or an active recorded test window).
func mysqlIsInOpenTest(mockDb integrations.MockMemDb) bool {
	if mockDb == nil || integrations.IsOutsideTest(mockDb) {
		return false
	}
	if integrations.ExactServing(mockDb) {
		return true
	}
	ws, we := mockDb.CurrentTestWindow()
	return !ws.IsZero() && !we.IsZero()
}

// mysqlMockExplicitlyOutsideTest reports whether m is proven to belong to no
// test (by explicit background/startup/worker scope, by pool membership table,
// or by seeded recorded test windows placing it strictly outside all windows).
func mysqlMockExplicitlyOutsideTest(mockDb integrations.MockMemDb, m *models.Mock) bool {
	if mockDb == nil || m == nil {
		return false
	}
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	if scope := m.Spec.Metadata["scope"]; scope == "startup" || scope == "worker" {
		return true
	}
	if m.Name != "" && (integrations.InBackground(rootDb, m.Name) || integrations.IsWorkerScopeMock(rootDb, m.Name)) {
		return true
	}
	if inPool, known := integrations.InPool(rootDb, m); known {
		return inPool
	}
	if tw, ok := rootDb.(integrations.TestWindows); ok && tw != nil && !m.Spec.ReqTimestampMock.IsZero() {
		if inside, known := tw.InRecordedTestWindow(m.Spec.ReqTimestampMock); known {
			return !inside
		}
	}
	return false
}

// mysqlOutsideWriteBelongsToAnyTestSetWide reports whether m belongs to any
// test in the staged set without consulting transient open-test ownership.
func mysqlOutsideWriteBelongsToAnyTestSetWide(mockDb integrations.MockMemDb, m *models.Mock) bool {
	if mockDb == nil || m == nil {
		return false
	}
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	if scope := m.Spec.Metadata["scope"]; scope == "startup" || scope == "worker" {
		return false
	}
	if m.Name != "" && (integrations.InBackground(rootDb, m.Name) || integrations.IsWorkerScopeMock(rootDb, m.Name)) {
		return false
	}
	if inPool, known := integrations.InPool(rootDb, m); known {
		return !inPool
	}
	if tw, ok := rootDb.(integrations.TestWindows); ok && tw != nil {
		if !m.Spec.ReqTimestampMock.IsZero() {
			if inside, known := tw.InRecordedTestWindow(m.Spec.ReqTimestampMock); known {
				return inside
			}
		} else if !m.Spec.ResTimestampMock.IsZero() {
			if inside, known := tw.InRecordedTestWindow(m.Spec.ResTimestampMock); known {
				return inside
			}
		}
	}
	if m.Spec.Metadata != nil && m.Spec.Metadata[models.MetadataLifetimeKey] == models.MetadataLifetimePerTest {
		return true
	}
	if m.TestModeInfo.LifetimeDerived && m.TestModeInfo.Lifetime == models.LifetimePerTest {
		return true
	}
	if m.TestModeInfo.IsFiltered && (len(integrations.BackgroundRecordingsOf(rootDb, models.MySQL)) > 0 || integrations.WindowKindActive(rootDb, models.MySQL)) {
		return true
	}
	return false
}

// mysqlOutsideWriteBelongsToAnyTest reports whether m belongs to any recorded
// test (by open-test ownership, scope/pool membership, per-test lifetime, or
// seeded recorded test windows), so a changed WRITE outside a test refuses to
// steal a test's recording.
func mysqlOutsideWriteBelongsToAnyTest(mockDb integrations.MockMemDb, m *models.Mock) bool {
	if mockDb == nil || m == nil {
		return false
	}
	if integrations.OwnedByOpenTest(mockDb, m) {
		return true
	}
	return mysqlOutsideWriteBelongsToAnyTestSetWide(mockDb, m)
}

// pickMySQLOutsideChangedWriteMock selects a recording for a changed WRITE
// made outside every test under exact matching. All three conditions must hold:
//  1. the recording is UNUSED (neither store-marked used nor served in this set),
//  2. it belongs to NO test (neither by file/open-test ownership nor by any
//     recorded test window) and does not belong to another known database/user,
//  3. among eligible recordings of the same statement, the one with the fewest
//     differing values wins; ties break by earliest unused in recorded order.
func pickMySQLOutsideChangedWriteMock(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	cands []*models.Mock,
	liveSQL string,
	req mysql.Request,
	liveStatementParams int,
	decodeCtx *wire.DecodeContext,
) *models.Mock {
	return pickMySQLOutsideChangedWriteMockWithEval(ctx, mockDb, gate, cands, liveSQL, req, liveStatementParams, decodeCtx, nil)
}

func pickMySQLOutsideChangedWriteMockWithPause(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	cands []*models.Mock,
	liveSQL string,
	req mysql.Request,
	liveStatementParams int,
	decodeCtx *wire.DecodeContext,
	sharedEval **mysqlOutsideSecondLookEval,
) (*models.Mock, bool) {
	return pickMySQLOutsideChangedWriteMockWithPauseHint(ctx, mockDb, gate, cands, liveSQL, req, liveStatementParams, decodeCtx, sharedEval, false, nil)
}

func pickMySQLOutsideChangedWriteMockWithPauseHint(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	cands []*models.Mock,
	liveSQL string,
	req mysql.Request,
	liveStatementParams int,
	decodeCtx *wire.DecodeContext,
	sharedEval **mysqlOutsideSecondLookEval,
	wholeShapeHasData bool,
	wholeShapeSlotVaries []bool,
) (*models.Mock, bool) {
	m, outcome := decideMySQLOutsidePauseMockWithHint(ctx, mockDb, gate, cands, liveSQL, req, liveStatementParams, decodeCtx, true, false, sharedEval, wholeShapeHasData, wholeShapeSlotVaries)
	switch outcome {
	case mysqlOutsidePauseServed:
		return m, false
	case mysqlOutsidePauseRefused:
		return nil, true
	case mysqlOutsidePauseNoMatch:
		return nil, false
	case mysqlOutsidePauseAsToday, mysqlOutsidePauseFallbackReleased:
		return pickMySQLOutsideChangedWriteMockWithEval(ctx, mockDb, gate, cands, liveSQL, req, liveStatementParams, decodeCtx, sharedEval), false
	default:
		return nil, false
	}
}

func pickMySQLOutsideChangedWriteMockWithEval(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	cands []*models.Mock,
	liveSQL string,
	req mysql.Request,
	liveStatementParams int,
	decodeCtx *wire.DecodeContext,
	sharedEval **mysqlOutsideSecondLookEval,
) *models.Mock {
	if len(cands) == 0 || liveSQL == "" || req.Header == nil || integrations.MockReplaySession(mockDb) {
		return nil
	}
	reqType := req.Header.Type
	baseOpts := newMySQLDynamicValBaseOpts(nil, mockDb)
	baseOpts.AppZone = mysqlAppZoneOf(ctx)
	var userBodyNoise map[string][]string
	if gate != nil {
		userBodyNoise = gate.userBodyNoise
	}
	msGate := newMySQLMayServeGate(mockDb, req, liveSQL, liveStatementParams, userBodyNoise, cands)

	fnames := extractSQLValueFieldNames(liveSQL)
	var liveShape *queryShape
	var actQuery *mysql.QueryPacket
	var actExec *mysql.StmtExecutePacket
	var liveParams []mysql.Parameter
	var liveCanon canonicalWriteSQL
	var liveCanonOK bool
	switch reqType {
	case comQuery:
		actQuery, _ = req.Message.(*mysql.QueryPacket)
		if actQuery == nil {
			return nil
		}
		liveShape = extractQueryShape(liveSQL)
		liveCanon, liveCanonOK = canonicalizeReorderedWriteSQL(liveSQL)
	case comStmtExecute:
		actExec, _ = req.Message.(*mysql.StmtExecutePacket)
		if actExec == nil {
			return nil
		}
		liveParams = executeOwnParameters(actExec, liveStatementParams)
	default:
		return nil
	}

	countLeafDiffs := func(recVal, liveVal, colName string, isWriteCol bool, opts dynamicval.Options) (int, int) {
		if recVal == liveVal {
			return 0, 0
		}
		leafBaseOpts := opts
		if !isWriteCol {
			leafBaseOpts.ClockZonePinReadOnly = true
		}
		if isJSONContainerString(recVal) && isJSONContainerString(liveVal) {
			var jDiffs, jClock int
			leafEval := func(fp, rv, lv string) (dynamicval.Verdict, string) {
				if rv != lv {
					jDiffs++
					jOpts := leafBaseOpts
					if key, cut := strings.CutPrefix(fp, "json:"); cut {
						jOpts.FieldName = key
					} else if strings.HasPrefix(fp, "json_key:") {
						jOpts.FieldName = ""
					} else {
						jOpts.FieldName = colName
					}
					if !jOpts.Now.IsZero() && mysqlValueLooksLikeClockDateOrTime(rv) && mysqlValueLooksLikeClockDateOrTime(lv) && mysqlNearClockExactDistance(rv, lv, jOpts) {
						jClock++
					}
				}
				return dynamicval.VerdictAppMinted, ""
			}
			_, _ = sameJSONStringValueVerdict(ctx, recVal, liveVal, true, leafEval)
			if jDiffs > 0 {
				return jDiffs, jClock
			}
		}
		clockHit := 0
		leafBaseOpts.FieldName = colName
		if !leafBaseOpts.Now.IsZero() && mysqlValueLooksLikeClockDateOrTime(recVal) && mysqlValueLooksLikeClockDateOrTime(liveVal) && mysqlNearClockExactDistance(recVal, liveVal, leafBaseOpts) {
			clockHit = 1
		}
		return 1, clockHit
	}

	outsideDynamicTablePairsMatch := func(recSQL, liveSQL string, cOpts dynamicval.Options) (int, bool) {
		pairs, ok := extractSQLDifferingTablePairs(recSQL, liveSQL)
		if !ok || len(pairs) == 0 {
			return 0, false
		}
		for _, tp := range pairs {
			v, _ := evaluateMySQLCompoundOrIdentPair(ctx, "body.query.template", tp[0], tp[1], cOpts, true)
			if v != dynamicval.VerdictAppMinted {
				return 0, false
			}
		}
		return len(pairs), true
	}

	var slEval *mysqlOutsideSecondLookEval
	if sharedEval != nil && *sharedEval != nil && (*sharedEval).isWrite && (*sharedEval).liveSQL == liveSQL {
		slEval = *sharedEval
	} else {
		slEval = newMySQLOutsideSecondLookEval(mockDb, req, liveSQL, liveStatementParams, decodeCtx, true)
		if sharedEval != nil {
			*sharedEval = slEval
		}
	}

	for attempt := 0; attempt < len(cands); attempt++ {
		seenPtr := make(map[*models.Mock]struct{}, min(len(cands), 32))
		seenName := make(map[string]struct{}, min(len(cands), 32))
		var best *models.Mock
		var bestPin *dynamicval.ClockZonePin
		bestAuthRank := 1 << 30
		bestTableDiffs := 1 << 30
		bestDiffs := 1 << 30
		bestClock := -1

		for i, m := range cands {
			if i&0xff == 0 && ctx != nil && ctx.Err() != nil {
				return nil
			}
			if m == nil || len(m.Spec.MySQLRequests) == 0 || len(m.Spec.MySQLResponses) == 0 {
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
			if isMySQLOutsideUsedByEitherLedger(mockDb, m.Name) {
				continue
			}
			if mysqlOutsideWriteBelongsToAnyTest(mockDb, m) {
				continue
			}
			if mysqlOwnAuthRefusalKnown(mockDb, m, decodeCtx) {
				continue
			}
			if !slEval.allowed(ctx, m) {
				continue
			}
			authRank := mysqlOwnAuthRankWithMulti(mockDb, m, decodeCtx, true, true)
			cOpts := baseOpts
			cOpts.RecordedAt = m.Spec.ReqTimestampMock
			cOpts.ClockZonePin = baseOpts.ClockZonePin.Clone()

			tableDiffs := 0
			diffs := 0
			clockHits := 0
			matchedStmt := false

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
							nTbl, tblOK := outsideDynamicTablePairsMatch(recShape.template, liveShape.template, cOpts)
							if tblOK {
								tableDiffs = nTbl
								clockHits += nTbl
								sameTpl = true
							}
						}
						if sameTpl {
							if nc := mysqlRequestNoiseChecker(m); nc != nil {
								if fit, _ := queryMaskedLiteralsFit(recSQL, liveSQL, nc); !fit {
									continue
								}
							}
							knownBlocked := false
							for k := range liveShape.literals {
								if liveShape.literals[k] != recShape.literals[k] {
									if lv := unquoteSQLLiteral(liveShape.literals[k]); lv != "" && mysqlLiveValueKnownFromInbound(mockDb, cOpts, lv) {
										knownBlocked = true
										break
									}
								}
								colName := ""
								if k < len(fnames.litCols) {
									colName = fnames.litCols[k]
								}
								isWriteCol := k < len(fnames.litWriteCol) && fnames.litWriteCol[k]
								d, ch := countLeafDiffs(recShape.literals[k], liveShape.literals[k], colName, isWriteCol, cOpts)
								diffs += d
								clockHits += ch
							}
							if knownBlocked {
								continue
							}
							matchedStmt = diffs > 0 || tableDiffs > 0
						}
					}
				}
				if !matchedStmt && liveCanonOK {
					if recCanon, ok := canonicalizeReorderedWriteSQL(recSQL); ok &&
						recCanon.canonTemplate == liveCanon.canonTemplate && recCanon.canonComments == liveCanon.canonComments &&
						len(recCanon.literals) == len(liveCanon.literals) {
						for k := range liveCanon.literals {
							colName := ""
							if k < len(liveCanon.litCols) {
								colName = liveCanon.litCols[k]
							}
							isWriteCol := k < len(liveCanon.litWriteCol) && liveCanon.litWriteCol[k]
							d, ch := countLeafDiffs(recCanon.literals[k], liveCanon.literals[k], colName, isWriteCol, cOpts)
							diffs += d
							clockHits += ch
						}
						matchedStmt = diffs > 0
					}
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
				if expExec == nil {
					continue
				}
				if recSQL != "" && !strings.EqualFold(recSQL, liveSQL) {
					nTbl, tblOK := outsideDynamicTablePairsMatch(recSQL, liveSQL, cOpts)
					if !tblOK {
						continue
					}
					tableDiffs = nTbl
					clockHits += nTbl
				}
				recParams := expExec.Parameters[:recordedAttributesFrom(expExec, actExec, true, len(liveParams))]
				if len(recParams) != len(liveParams) {
					continue
				}
				checkTypes := typesSentByBoth(expExec, actExec)
				knownBlocked := false
				for k := range liveParams {
					rp, lp := recParams[k], liveParams[k]
					if sameMySQLParamExact(rp, lp, checkTypes) {
						continue
					}
					if ls, lOK := rawMySQLParamScalarText(lp.Value); lOK && ls != "" && mysqlLiveValueKnownFromInbound(mockDb, cOpts, ls) {
						knownBlocked = true
						break
					}
					if mysqlParamBroadKind(rp.Value) != mysqlParamBroadKind(lp.Value) {
						diffs++
						continue
					}
					rs, rOK := rawMySQLParamScalarText(rp.Value)
					ls, lOK := rawMySQLParamScalarText(lp.Value)
					if rOK && lOK {
						colName := ""
						if k < len(fnames.paramCols) {
							colName = fnames.paramCols[k]
						}
						isWriteCol := k < len(fnames.paramWriteCol) && fnames.paramWriteCol[k]
						d, ch := countLeafDiffs(rs, ls, colName, isWriteCol, cOpts)
						diffs += d
						clockHits += ch
					} else {
						diffs++
					}
				}
				if knownBlocked {
					continue
				}
				matchedStmt = diffs > 0 || tableDiffs > 0
			}

			if !matchedStmt {
				continue
			}
			if !msGate.Allow(m) {
				continue
			}
			if best == nil ||
				authRank < bestAuthRank ||
				(authRank == bestAuthRank && tableDiffs < bestTableDiffs) ||
				(authRank == bestAuthRank && tableDiffs == bestTableDiffs && diffs < bestDiffs) ||
				(authRank == bestAuthRank && tableDiffs == bestTableDiffs && diffs == bestDiffs && clockHits > bestClock) {
				best = m
				bestPin = cOpts.ClockZonePin
				bestAuthRank = authRank
				bestTableDiffs = tableDiffs
				bestDiffs = diffs
				bestClock = clockHits
			}
		}

		if best == nil {
			return nil
		}
		if claimMySQLOutsideChangedMock(mockDb, best.Name) {
			if !isProbeMockDb(mockDb) {
				baseOpts.ClockZonePin.CommitFrom(bestPin)
			}
			return best
		}
	}
	return nil
}

// parseMySQLCalendarDate parses a whole YYYY-MM-DD, YYYY/MM/DD, YYYYMMDD, or
// midnight timestamp into a UTC calendar date.
func parseMySQLCalendarDate(s string) (time.Time, bool) {
	switch len(s) {
	case 8:
		for i := 0; i < 8; i++ {
			if s[i] < '0' || s[i] > '9' {
				return time.Time{}, false
			}
		}
		y, _ := strconv.Atoi(s[0:4])
		m, _ := strconv.Atoi(s[4:6])
		d, _ := strconv.Atoi(s[6:8])
		if y < 1970 || y > 2100 || m < 1 || m > 12 || d < 1 || d > 31 {
			return time.Time{}, false
		}
		t := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
		if t.Year() != y || int(t.Month()) != m || t.Day() != d {
			return time.Time{}, false
		}
		return t, true
	case 10:
		if (s[4] != '-' && s[4] != '/') || s[7] != s[4] {
			return time.Time{}, false
		}
		y, err1 := strconv.Atoi(s[0:4])
		m, err2 := strconv.Atoi(s[5:7])
		d, err3 := strconv.Atoi(s[8:10])
		if err1 != nil || err2 != nil || err3 != nil || y < 1970 || y > 2100 || m < 1 || m > 12 || d < 1 || d > 31 {
			return time.Time{}, false
		}
		t := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
		if t.Year() != y || int(t.Month()) != m || t.Day() != d {
			return time.Time{}, false
		}
		return t, true
	default:
		if ts, ok := parseMySQLCalendarTimestamp(s); ok {
			u := ts.UTC()
			if u.Hour() == 0 && u.Minute() == 0 && u.Second() == 0 && u.Nanosecond() == 0 {
				return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC), true
			}
		}
		return time.Time{}, false
	}
}

// parseMySQLFastISODateTime parses standard ISO/SQL timestamps of the form
// YYYY-MM-DD[ T]HH:MM[:SS[.f...]][Z|(+|-)HH[:MM]|(+|-)HHMM] directly from
// ASCII bytes without invoking time.Parse (avoiding *time.ParseError heap
// allocations across multi-layout probes on hot bulk writes).
func parseMySQLFastISODateTime(s string) (t time.Time, hasTZ bool, hasSec bool, ok bool) {
	n := len(s)
	if n < 16 || n > 40 {
		return time.Time{}, false, false, false
	}
	if s[4] != '-' || s[7] != '-' || (s[10] != ' ' && s[10] != 'T') || s[13] != ':' {
		return time.Time{}, false, false, false
	}
	parse2 := func(i int) (int, bool) {
		a, b := s[i], s[i+1]
		if a < '0' || a > '9' || b < '0' || b > '9' {
			return 0, false
		}
		return int(a-'0')*10 + int(b-'0'), true
	}
	y1, ok1 := parse2(0)
	y2, ok2 := parse2(2)
	mo, ok3 := parse2(5)
	d, ok4 := parse2(8)
	hh, ok5 := parse2(11)
	mm, ok6 := parse2(14)
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 {
		return time.Time{}, false, false, false
	}
	year := y1*100 + y2
	if mo < 1 || mo > 12 || d < 1 || d > 31 || hh > 23 || mm > 59 {
		return time.Time{}, false, false, false
	}
	// Validate calendar day (handles Feb 29 leap years, 30-day months).
	if d > mysqlDaysInMonth(year, time.Month(mo)) {
		return time.Time{}, false, false, false
	}
	pos := 16
	ss := 0
	ns := 0
	if pos < n && s[pos] == ':' {
		if pos+3 > n {
			return time.Time{}, false, false, false
		}
		var okS bool
		ss, okS = parse2(pos + 1)
		if !okS || ss > 59 {
			return time.Time{}, false, false, false
		}
		hasSec = true
		pos += 3
		if pos < n && s[pos] == '.' {
			pos++
			fracStart := pos
			scale := 100_000_000
			for pos < n && s[pos] >= '0' && s[pos] <= '9' {
				if pos-fracStart >= 9 {
					return time.Time{}, false, false, false
				}
				ns += int(s[pos]-'0') * scale
				scale /= 10
				pos++
			}
			if pos == fracStart {
				return time.Time{}, false, false, false
			}
		}
	}
	loc := time.UTC
	if pos < n {
		switch s[pos] {
		case 'Z':
			if pos+1 != n {
				return time.Time{}, false, false, false
			}
			hasTZ = true
		case '+', '-':
			sign := 1
			if s[pos] == '-' {
				sign = -1
			}
			tz := s[pos+1:]
			var tzh, tzm int
			var okH, okM bool
			switch len(tz) {
			case 2:
				tzh, okH = parse2(pos + 1)
				okM = true
			case 4:
				tzh, okH = parse2(pos + 1)
				tzm, okM = parse2(pos + 3)
			case 5:
				if tz[2] != ':' {
					return time.Time{}, false, false, false
				}
				tzh, okH = parse2(pos + 1)
				tzm, okM = parse2(pos + 4)
			default:
				return time.Time{}, false, false, false
			}
			if !okH || !okM || tzh > 23 || tzm > 59 {
				return time.Time{}, false, false, false
			}
			off := sign * (tzh*3600 + tzm*60)
			if off != 0 {
				loc = time.FixedZone("", off)
			}
			hasTZ = true
		default:
			return time.Time{}, false, false, false
		}
	}
	return time.Date(year, time.Month(mo), d, hh, mm, ss, ns, loc), hasTZ, hasSec, true
}

func parseMySQLCalendarTimestamp(s string) (time.Time, bool) {
	if len(s) < 16 || len(s) > 35 {
		return time.Time{}, false
	}
	if t, _, _, ok := parseMySQLFastISODateTime(s); ok {
		return t, true
	}
	return time.Time{}, false
}

func parseMySQLYearMonth(s string) (int, int, bool) {
	if len(s) != 7 || s[4] != '-' {
		return 0, 0, false
	}
	y, err1 := strconv.Atoi(s[0:4])
	m, err2 := strconv.Atoi(s[5:7])
	if err1 != nil || err2 != nil || y < 1970 || y > 2100 || m < 1 || m > 12 {
		return 0, 0, false
	}
	return y, m, true
}

func isMySQLWholeCalendarValue(s string) bool {
	if s == "" || len(s) > 35 {
		return false
	}
	if _, ok := parseMySQLCalendarDate(s); ok {
		return true
	}
	if _, ok := parseMySQLCalendarTimestamp(s); ok {
		return true
	}
	if _, _, ok := parseMySQLYearMonth(s); ok {
		return true
	}
	return false
}

type mysqlDateSpan struct {
	start int
	end   int
}

func findMySQLEmbeddedDateSpans(s string) []mysqlDateSpan {
	isDigit := func(b byte) bool { return b >= '0' && b <= '9' }
	var spans []mysqlDateSpan
	n := len(s)
	for i := 0; i < n; {
		if !isDigit(s[i]) || (i > 0 && isDigit(s[i-1])) {
			i++
			continue
		}
		if i+10 <= n && (i+10 == n || !isDigit(s[i+10])) {
			if _, ok := parseMySQLCalendarDate(s[i : i+10]); ok {
				spans = append(spans, mysqlDateSpan{start: i, end: i + 10})
				i += 10
				continue
			}
		}
		if i+8 <= n && (i+8 == n || !isDigit(s[i+8])) {
			if _, ok := parseMySQLCalendarDate(s[i : i+8]); ok {
				spans = append(spans, mysqlDateSpan{start: i, end: i + 8})
				i += 8
				continue
			}
		}
		if i+7 <= n && (i+7 == n || !isDigit(s[i+7])) {
			if _, _, ok := parseMySQLYearMonth(s[i : i+7]); ok {
				spans = append(spans, mysqlDateSpan{start: i, end: i + 7})
				i += 7
				continue
			}
		}
		// Embedded 4-digit calendar year delimited by '-' or '/' (e.g. LIKE '2025-%')
		// or trailing '_' + 4-digit year in dated tables (e.g. archive_2025).
		if i+4 <= n && (i+4 == n || !isDigit(s[i+4])) {
			y, err := strconv.Atoi(s[i : i+4])
			hasYearDelim := (i+4 < n && (s[i+4] == '-' || s[i+4] == '/')) || (i > 0 && s[i-1] == '_' && i+4 == n)
			if err == nil && y >= 1970 && y <= 2100 && hasYearDelim {
				spans = append(spans, mysqlDateSpan{start: i, end: i + 4})
				i += 4
				continue
			}
		}
		for i < n && isDigit(s[i]) {
			i++
		}
	}
	return spans
}

func isMySQLUnixEpochPair(rec, live string) bool {
	if len(rec) != len(live) || (len(rec) != 10 && len(rec) != 13) {
		return false
	}
	r, err1 := strconv.ParseInt(rec, 10, 64)
	l, err2 := strconv.ParseInt(live, 10, 64)
	if err1 != nil || err2 != nil {
		return false
	}
	if len(rec) == 10 {
		// 2017..2039 in Unix seconds.
		if r < 1500000000 || r > 2200000000 || l < 1500000000 || l > 2200000000 {
			return false
		}
		diff := l - r
		if diff < 0 {
			diff = -diff
		}
		return diff <= 400*86400 || (r%3600 == 0 && l%3600 == 0)
	}
	// 2017..2039 in Unix milliseconds.
	if r < 1500000000000 || r > 2200000000000 || l < 1500000000000 || l > 2200000000000 {
		return false
	}
	diff := l - r
	if diff < 0 {
		diff = -diff
	}
	return diff <= 400*86400*1000 || (r%3600000 == 0 && l%3600000 == 0)
}

// isMySQLCalendarValuePair reports whether both rec and live represent calendar
// dates, timestamps, Unix epochs, periods, or strings/identifiers with
// identical surrounding text around embedded calendar dates/years (e.g. LIKE
// '2025-%', LIKE '2026-12-24%', events_20261223). Non-date business tokens such
// as mix-0, numeric ids, UUIDs, emails, and names always return false.
func isMySQLCalendarValuePair(rec, live string) bool {
	if rec == "" || live == "" {
		return false
	}
	if isMySQLWholeCalendarValue(rec) && isMySQLWholeCalendarValue(live) {
		return true
	}
	rU, lU := unquoteSQLLiteral(rec), unquoteSQLLiteral(live)
	if _, rH, rOK := dynamicval.ParseExtraDateForm(rU); rOK {
		if _, lH, lOK := dynamicval.ParseExtraDateForm(lU); lOK && rH == lH {
			return true
		}
	}
	if isMySQLUnixEpochPair(rec, live) {
		return true
	}
	if len(rec) > 256 || len(live) > 256 {
		return false
	}
	spR := findMySQLEmbeddedDateSpans(rec)
	if len(spR) == 0 {
		return false
	}
	spL := findMySQLEmbeddedDateSpans(live)
	if len(spR) != len(spL) {
		return false
	}
	prevR, prevL := 0, 0
	anyDiff := false
	for k := range spR {
		if rec[prevR:spR[k].start] != live[prevL:spL[k].start] {
			return false
		}
		if rec[spR[k].start:spR[k].end] != live[spL[k].start:spL[k].end] {
			anyDiff = true
		}
		prevR, prevL = spR[k].end, spL[k].end
	}
	if rec[prevR:] != live[prevL:] {
		return false
	}
	return anyDiff
}

// parseMySQLTimeOfDay parses an ISO or SQL timestamp carrying a non-midnight
// time of day. Plain dates and exact 00:00:00 midnights return ok=false so
// they continue through calendar-date SameClockDistance matching.
func parseMySQLTimeOfDay(s string) (t time.Time, hasTZ bool, isTopOfHour bool, ok bool) {
	if len(s) < 19 || len(s) > 64 {
		return time.Time{}, false, false, false
	}
	parsed, tz, hasSec, fastOK := parseMySQLFastISODateTime(s)
	if !fastOK || !hasSec {
		return time.Time{}, false, false, false
	}
	if parsed.Hour() == 0 && parsed.Minute() == 0 && parsed.Second() == 0 && parsed.Nanosecond() == 0 {
		return time.Time{}, false, false, false
	}
	return parsed, tz, parsed.Minute() == 0 && parsed.Second() == 0 && parsed.Nanosecond() == 0, true
}

func mysqlAppZoneOf(ctx context.Context) *time.Location {
	return integrations.AppZoneOf(ctx)
}

func mysqlClockOffsetDelta(rec, live string, recAt, now time.Time) (delta time.Duration, isFullTime bool, topOfHour bool, bothFuture bool, hasTZ bool, ok bool) {
	if recAt.IsZero() || now.IsZero() {
		return 0, false, false, false, false, false
	}
	rt, rTZ, rTop, rOK := parseMySQLTimeOfDay(rec)
	lt, lTZ, lTop, lOK := parseMySQLTimeOfDay(live)
	if !rOK || !lOK || rTZ != lTZ {
		return 0, false, false, false, false, false
	}
	const maxOff = 400 * 24 * time.Hour
	absDur := func(d time.Duration) time.Duration {
		if d < 0 {
			return -d
		}
		return d
	}
	if rTZ {
		rOff := rt.Sub(recAt)
		lOff := lt.Sub(now)
		if absDur(rOff) > maxOff || absDur(lOff) > maxOff {
			return 0, false, false, false, false, false
		}
		return absDur(lOff - rOff), true, rTop && lTop, rOff > 2*time.Hour && lOff > 2*time.Hour, true, true
	}
	best := time.Duration(-1)
	bestFuture := false
	checkLoc := func(loc *time.Location) {
		if loc == nil {
			return
		}
		rT := time.Date(rt.Year(), rt.Month(), rt.Day(), rt.Hour(), rt.Minute(), rt.Second(), rt.Nanosecond(), loc)
		lT := time.Date(lt.Year(), lt.Month(), lt.Day(), lt.Hour(), lt.Minute(), lt.Second(), lt.Nanosecond(), loc)
		rOff := rT.Sub(recAt)
		lOff := lT.Sub(now)
		if absDur(rOff) > maxOff || absDur(lOff) > maxOff {
			return
		}
		d := absDur(lOff - rOff)
		if best < 0 || d < best {
			best = d
			bestFuture = rOff > 2*time.Hour && lOff > 2*time.Hour
		}
	}
	checkLoc(time.UTC)
	if loc := now.Location(); loc != nil && loc != time.UTC {
		checkLoc(loc)
	}
	if best < 0 {
		return 0, false, false, false, false, false
	}
	return best, true, rTop && lTop, bestFuture, false, true
}

// mysqlPlainDateSameClockDistance compares two whole calendar dates against
// opts.RecordedAt and replay now in UTC and in now's own location (without
// scanning unrelated world timezones where a 06:50 UTC recording and an 08:39
// UTC replay could straddle a distant midnight and alias yesterday with today).
func mysqlPlainDateSameClockDistance(rec, live string, opts dynamicval.Options) bool {
	if opts.MockReplay {
		return false
	}
	rDate, rOK := parseMySQLCalendarDate(rec)
	lDate, lOK := parseMySQLCalendarDate(live)
	if !rOK || !lOK || opts.RecordedAt.IsZero() {
		return false
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	checkLocPair := func(rLoc, lLoc *time.Location) bool {
		if rLoc == nil {
			rLoc = time.UTC
		}
		if lLoc == nil {
			lLoc = time.UTC
		}
		recT := opts.RecordedAt.In(rLoc)
		liveT := now.In(lLoc)
		if recT.Year() == liveT.Year() && recT.YearDay() == liveT.YearDay() {
			return false
		}
		rClock := time.Date(recT.Year(), recT.Month(), recT.Day(), 0, 0, 0, 0, time.UTC)
		lClock := time.Date(liveT.Year(), liveT.Month(), liveT.Day(), 0, 0, 0, 0, time.UTC)
		rDays := int(rDate.Sub(rClock) / (24 * time.Hour))
		lDays := int(lDate.Sub(lClock) / (24 * time.Hour))
		if rDays == lDays && rDays >= -400 && rDays <= 400 {
			return true
		}
		if recT.Year() != liveT.Year() || recT.Month() != liveT.Month() {
			if rDate.Year() == recT.Year() && rDate.Month() == recT.Month() && rDate.Day() == 1 &&
				lDate.Year() == liveT.Year() && lDate.Month() == liveT.Month() && lDate.Day() == 1 {
				return true
			}
			rLast := time.Date(recT.Year(), recT.Month()+1, 0, 0, 0, 0, 0, time.UTC).Day()
			lLast := time.Date(liveT.Year(), liveT.Month()+1, 0, 0, 0, 0, 0, time.UTC).Day()
			if rDate.Year() == recT.Year() && rDate.Month() == recT.Month() && rDate.Day() == rLast &&
				lDate.Year() == liveT.Year() && lDate.Month() == liveT.Month() && lDate.Day() == lLast {
				return true
			}
		}
		return false
	}
	if checkLocPair(time.UTC, time.UTC) {
		return true
	}
	if loc := now.Location(); loc != nil && loc != time.UTC && checkLocPair(loc, loc) {
		return true
	}
	if opts.AppZone != nil && opts.AppZone != time.UTC && opts.AppZone != now.Location() && checkLocPair(opts.AppZone, opts.AppZone) {
		return true
	}
	if pz1, pz2, pinned := opts.ClockZonePin.Pair(); pinned {
		rLoc := time.FixedZone("", pz1*15*60)
		lLoc := time.FixedZone("", pz2*15*60)
		if checkLocPair(rLoc, lLoc) {
			return true
		}
	}
	return false
}

func parseMySQLRoundedBucketTime(s string) (t time.Time, hasTZ bool, isMidnight bool, ok bool) {
	if len(s) < 19 || len(s) > 64 {
		return time.Time{}, false, false, false
	}
	parsed, tz, hasSec, fastOK := parseMySQLFastISODateTime(s)
	if !fastOK || !hasSec {
		return time.Time{}, false, false, false
	}
	if parsed.Second() != 0 || parsed.Nanosecond() != 0 || (parsed.Minute() != 0 && parsed.Minute() != 30) {
		return time.Time{}, false, false, false
	}
	mid := parsed.Hour() == 0 && parsed.Minute() == 0
	return parsed, tz, mid, true
}

// mysqlRoundedSlotOffsetWithinStep reports whether rec and live are both whole
// hour (:00:00) or half-hour (:00:00 / :30:00) rounded slots whose clock
// offsets differ by strictly less than one step (30m if either is at :30, else
// 60m), returning the offset error |liveDelta - clockDelta|. Comparing
// (live - rec) against (now - recAt) needs no floor and no timezone, so it
// holds identically for UTC and non-UTC apps (e.g. IST UTC+05:30).
// Midnight-to-midnight pairs are left to calendar-day distance.
func mysqlRoundedSlotOffsetWithinStep(rec, live string, opts dynamicval.Options) (time.Duration, bool) {
	if opts.MockReplay || rec == "" || live == "" || rec == live || opts.RecordedAt.IsZero() {
		return 0, false
	}
	if (opts.IsKnownValue != nil && opts.IsKnownValue(live)) ||
		(opts.IsKnownDate != nil && opts.IsKnownDate(live)) {
		return 0, false
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	rt, rTZ, rMid, rOK := parseMySQLRoundedBucketTime(rec)
	lt, lTZ, lMid, lOK := parseMySQLRoundedBucketTime(live)
	if !rOK || !lOK || rTZ != lTZ || (rMid && lMid) {
		return 0, false
	}
	step := time.Hour
	if rt.Minute() == 30 || lt.Minute() == 30 {
		step = 30 * time.Minute
	}
	const maxOff = 400 * 24 * time.Hour
	absDur := func(d time.Duration) time.Duration {
		if d < 0 {
			return -d
		}
		return d
	}
	liveDelta := lt.Sub(rt)
	clockDelta := now.Sub(opts.RecordedAt)
	if absDur(liveDelta) > maxOff || absDur(clockDelta) > maxOff {
		return 0, false
	}
	candErr := absDur(liveDelta - clockDelta)
	return candErr, candErr < step
}

// mysqlValueExactClockDistance reports whether rec and live stand at the exact
// same distance from their respective clocks: symmetric +-10 s offset for full
// date-times (never allowing a -1 h recording to match live now), UTC/local
// day distance for plain calendar dates, delimited embedded dates, and
// dynamicval.SameClockDistance for other calendar units (stripping a shared
// trailing '%' for SQL LIKE date prefixes). Period-start boundary shifts
// (whole-week / whole-month offsets) are handled separately so exact clock
// distance always outranks a coincident weekday boundary.
func mysqlValueExactClockDistance(rec, live string, opts dynamicval.Options) bool {
	if rec == "" || live == "" || rec == live || opts.RecordedAt.IsZero() {
		return false
	}
	recClean := unquoteSQLLiteral(rec)
	liveClean := unquoteSQLLiteral(live)
	if recClean == "" || liveClean == "" || recClean == liveClean {
		return false
	}
	if strings.HasSuffix(recClean, "%") && strings.HasSuffix(liveClean, "%") {
		rTrim := strings.TrimSuffix(recClean, "%")
		lTrim := strings.TrimSuffix(liveClean, "%")
		if rTrim == "" || lTrim == "" || rTrim == lTrim {
			return false
		}
		return mysqlValueExactClockDistance(rTrim, lTrim, opts)
	}
	if (opts.IsKnownValue != nil && (opts.IsKnownValue(live) || opts.IsKnownValue(liveClean))) ||
		(opts.IsKnownDate != nil && (opts.IsKnownDate(live) || opts.IsKnownDate(liveClean))) {
		return false
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	if _, rHasHour, rOK := dynamicval.ParseExtraDateForm(recClean); rOK {
		if _, lHasHour, lOK := dynamicval.ParseExtraDateForm(liveClean); lOK && rHasHour == lHasHour {
			return dynamicval.SameClockDistanceAcrossZones(recClean, opts.RecordedAt, liveClean, now)
		}
	}
	if (mysqlCrossZoneOffsetsDiffer(opts.RecordedAt, now) || mysqlCanUseYearMonthClockHelper(recClean, liveClean, opts.RecordedAt, now)) &&
		mysqlCanUseCrossZoneClockHelper(recClean, liveClean, opts.FieldName) &&
		dynamicval.SameClockDistanceAcrossZones(recClean, opts.RecordedAt, liveClean, now) {
		return true
	}
	if delta, isFullTime, _, _, _, ok := mysqlClockOffsetDelta(recClean, liveClean, opts.RecordedAt, now); ok && isFullTime {
		return delta <= 10*time.Second
	}
	if _, rOK := parseMySQLCalendarDate(recClean); rOK {
		if _, lOK := parseMySQLCalendarDate(liveClean); lOK {
			return mysqlPlainDateSameClockDistance(recClean, liveClean, opts)
		}
	}
	if rp := parseMySQLDateInstant(recClean); rp.hasInstant && rp.isDayOrMidnight && rp.dayKey != "" {
		if lp := parseMySQLDateInstant(liveClean); lp.hasInstant && lp.isDayOrMidnight && lp.dayKey != "" {
			return mysqlPlainDateSameClockDistance(rp.dayKey, lp.dayKey, opts)
		}
	}
	if mysqlEmbeddedDatesSameClockDistance(recClean, liveClean, opts) {
		return true
	}
	return dynamicval.SameClockDistance(recClean, liveClean, opts)
}

// mysqlValueStrictClockDistance reports whether rec and live match at either
// the exact clock distance or a matching calendar/billing period boundary.
func mysqlValueStrictClockDistance(rec, live string, opts dynamicval.Options) bool {
	if mysqlValueExactClockDistance(rec, live, opts) {
		return true
	}
	if rec == "" || live == "" || rec == live || opts.RecordedAt.IsZero() {
		return false
	}
	if (opts.IsKnownValue != nil && opts.IsKnownValue(live)) ||
		(opts.IsKnownDate != nil && opts.IsKnownDate(live)) {
		return false
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	return mysqlIsSamePeriodStartDate(rec, live, opts.RecordedAt, now)
}

const (
	mysqlPeriodNone  uint8 = 0
	mysqlPeriodWeek  uint8 = 1
	mysqlPeriodMonth uint8 = 2
)

func mysqlFloorDiv64(a, b int64) int64 {
	q := a / b
	if a%b != 0 && a < 0 {
		q--
	}
	return q
}

func mysqlDaysInMonth(year int, month time.Month) int {
	return time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

func mysqlParsePeriodBoundaryDate(raw string) (year int, month time.Month, day int, todKey string, ok bool) {
	s := strings.TrimSpace(strings.TrimSuffix(raw, "%"))
	if len(s) < 8 || len(s) > 40 {
		return 0, 0, 0, "", false
	}
	if d, okD := parseMySQLCalendarDate(s); okD {
		return d.Year(), d.Month(), d.Day(), "date", true
	}
	if t, _, hasSec, fastOK := parseMySQLFastISODateTime(s); fastOK && hasSec {
		u := t.UTC()
		h, m, sec := u.Clock()
		ns := u.Nanosecond()
		if h == 0 && m == 0 && sec == 0 && ns == 0 {
			return u.Year(), u.Month(), u.Day(), "bod", true
		}
		if h == 23 && m == 59 && sec == 59 && (ns == 0 || ns == 999_000_000 || ns == 999_999_000 || ns == 999_999_999) {
			return u.Year(), u.Month(), u.Day(), "eod", true
		}
		return 0, 0, 0, "", false
	}
	return 0, 0, 0, "", false
}

// mysqlSamePeriodKind reports whether recVal and liveVal are distinct calendar
// or billing period boundary dates (month start day 1..28 / month end, or week
// start/end) at the exact same whole-month or whole-week offset relative to
// recAt and now in a single common timezone. Month boundaries return
// mysqlPeriodMonth; week-only boundaries return mysqlPeriodWeek.
func mysqlSamePeriodKind(recVal, liveVal string, recAt, now time.Time) uint8 {
	if recVal == liveVal || recAt.IsZero() || now.IsZero() {
		return mysqlPeriodNone
	}
	rY, rMo, rD, rKind, okR := mysqlParsePeriodBoundaryDate(recVal)
	if !okR {
		return mysqlPeriodNone
	}
	lY, lMo, lD, lKind, okL := mysqlParsePeriodBoundaryDate(liveVal)
	if !okL || rKind != lKind || (rY == lY && rMo == lMo && rD == lD) {
		return mysqlPeriodNone
	}
	rDate := time.Date(rY, rMo, rD, 0, 0, 0, 0, time.UTC)
	lDate := time.Date(lY, lMo, lD, 0, 0, 0, 0, time.UTC)
	rWD := rDate.Weekday()
	stdWeekBoundary := rWD == time.Monday || rWD == time.Sunday || rWD == time.Saturday
	sameWeekBoundary := rWD == lDate.Weekday() && int64(lDate.Sub(rDate)/(24*time.Hour))%7 == 0
	sameMonthStart := rD == lD && rD >= 1 && rD <= 28
	sameMonthEnd := rD == mysqlDaysInMonth(rY, rMo) && lD == mysqlDaysInMonth(lY, lMo)
	if !sameWeekBoundary && !sameMonthStart && !sameMonthEnd {
		return mysqlPeriodNone
	}
	rDayNum := mysqlFloorDiv64(rDate.Unix(), 86400)
	lDayNum := mysqlFloorDiv64(lDate.Unix(), 86400)
	absClockDiff := now.Sub(recAt)
	if absClockDiff < 0 {
		absClockDiff = -absClockDiff
	}
	checkLoc := func(loc *time.Location) uint8 {
		if loc == nil {
			loc = time.UTC
		}
		rNowT := recAt.In(loc)
		lNowT := now.In(loc)
		if sameMonthStart {
			anchor := rD
			rNowM := rNowT.Year()*12 + int(rNowT.Month()) - 1
			if rNowT.Day() < anchor {
				rNowM--
			}
			lNowM := lNowT.Year()*12 + int(lNowT.Month()) - 1
			if lNowT.Day() < anchor {
				lNowM--
			}
			if rNowM != lNowM {
				rM := rY*12 + int(rMo) - 1 - rNowM
				lM := lY*12 + int(lMo) - 1 - lNowM
				if rM == lM && rM >= -24 && rM <= 1 {
					return mysqlPeriodMonth
				}
			}
		}
		if sameMonthEnd {
			rNowM := rNowT.Year()*12 + int(rNowT.Month())
			lNowM := lNowT.Year()*12 + int(lNowT.Month())
			if rNowM != lNowM {
				rM := rY*12 + int(rMo) - rNowM
				lM := lY*12 + int(lMo) - lNowM
				if rM == lM && rM >= -24 && rM <= 1 {
					return mysqlPeriodMonth
				}
			}
		}
		if sameWeekBoundary && (stdWeekBoundary || (loc == time.UTC && absClockDiff >= 48*time.Hour)) {
			rNowDay := mysqlFloorDiv64(time.Date(rNowT.Year(), rNowT.Month(), rNowT.Day(), 0, 0, 0, 0, time.UTC).Unix(), 86400)
			lNowDay := mysqlFloorDiv64(time.Date(lNowT.Year(), lNowT.Month(), lNowT.Day(), 0, 0, 0, 0, time.UTC).Unix(), 86400)
			startShift := int64((4 - int(rWD) + 7) % 7)
			shifts := [2]int64{startShift}
			nShifts := 1
			if rWD == time.Saturday || rWD == time.Sunday {
				endShift := int64((4 - int((rWD+1)%7) + 7) % 7)
				if endShift != startShift {
					shifts[1] = endShift
					nShifts = 2
				}
			}
			for s := 0; s < nShifts; s++ {
				wShift := shifts[s]
				rNowW := mysqlFloorDiv64(rNowDay+wShift, 7)
				lNowW := mysqlFloorDiv64(lNowDay+wShift, 7)
				if rNowW != lNowW {
					rW := mysqlFloorDiv64(rDayNum+wShift, 7) - rNowW
					lW := mysqlFloorDiv64(lDayNum+wShift, 7) - lNowW
					if rW == lW && rW >= -16 && rW <= 1 {
						return mysqlPeriodWeek
					}
				}
			}
		}
		return mysqlPeriodNone
	}
	best := checkLoc(time.UTC)
	if best == mysqlPeriodMonth {
		return best
	}
	if loc := now.Location(); loc != nil && loc != time.UTC {
		if k := checkLoc(loc); k > best {
			best = k
		}
	}
	return best
}

// mysqlIsSamePeriodStartDate reports whether recVal and liveVal are distinct
// calendar or billing period boundary dates (week start/end or month start/end
// day 1..28 / last day of month) at the exact same whole-week or whole-month
// offset relative to recAt and now in a single common timezone.
func mysqlIsSamePeriodStartDate(recVal, liveVal string, recAt, now time.Time) bool {
	return mysqlSamePeriodKind(recVal, liveVal, recAt, now) != mysqlPeriodNone
}

// mysqlIsCalendarWeekStartToday reports whether recVal and liveVal are
// Monday/Sunday week-start calendar dates (or midnight timestamps) and liveVal
// equals today's calendar day in UTC or now.Location(). When both a week-start
// recording and a today recording fit the same live Monday/Sunday, earliest
// recorded order wins while leaving non-start days (such as Saturday sweeps)
// behind exact clock distance.
func mysqlIsCalendarWeekStartToday(recVal, liveVal string, now time.Time) bool {
	if now.IsZero() {
		now = time.Now()
	}
	parseDay := func(s string) (time.Time, bool) {
		if d, ok := parseMySQLCalendarDate(s); ok {
			return d, true
		}
		if p := parseMySQLDateInstant(s); p.hasInstant && p.isDayOrMidnight {
			if p.dayKey != "" {
				if d, ok := parseMySQLCalendarDate(p.dayKey); ok {
					return d, true
				}
			}
			u := time.Unix(p.unixSec, 0).UTC()
			return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC), true
		}
		return time.Time{}, false
	}
	rDate, rOK := parseDay(recVal)
	lDate, lOK := parseDay(liveVal)
	if !rOK || !lOK {
		return false
	}
	if rDate.Weekday() != time.Monday && rDate.Weekday() != time.Sunday {
		return false
	}
	sameDay := func(loc *time.Location) bool {
		if loc == nil {
			loc = time.UTC
		}
		n := now.In(loc)
		return lDate.Year() == n.Year() && lDate.Month() == n.Month() && lDate.Day() == n.Day()
	}
	if sameDay(time.UTC) {
		return true
	}
	if loc := now.Location(); loc != nil && loc != time.UTC && sameDay(loc) {
		return true
	}
	return false
}

// mysqlIsNearClockCalendarDate reports whether recVal and liveVal represent
// clock-nearby calendar dates or timestamps (within maxDays of recAt and now).
// Far fixed dates (e.g. schedules >31 days from the clock) still match when no
// exact-equal recording exists, but earn no same-clock-distance credit over an
// exact-equal unspent recording.
func mysqlIsNearClockCalendarDate(recVal, liveVal string, recAt, now time.Time, maxDays int) bool {
	if recAt.IsZero() || now.IsZero() {
		return false
	}
	limit := time.Duration(maxDays+1) * 24 * time.Hour
	absDur := func(d time.Duration) time.Duration {
		if d < 0 {
			return -d
		}
		return d
	}
	rp := parseMySQLDateInstant(recVal)
	lp := parseMySQLDateInstant(liveVal)
	if rp.hasInstant && lp.hasInstant {
		rT := time.Unix(rp.unixSec, 0).UTC()
		lT := time.Unix(lp.unixSec, 0).UTC()
		return absDur(rT.Sub(recAt.UTC())) <= limit && absDur(lT.Sub(now.UTC())) <= limit
	}
	spR := findMySQLDelimitedEmbeddedDateSpans(recVal)
	spL := findMySQLDelimitedEmbeddedDateSpans(liveVal)
	if len(spR) > 0 && len(spR) == len(spL) {
		for k := range spR {
			rD, rOK := parseMySQLCalendarDate(recVal[spR[k].start:spR[k].end])
			lD, lOK := parseMySQLCalendarDate(liveVal[spL[k].start:spL[k].end])
			if !rOK || !lOK {
				return false
			}
			if absDur(rD.UTC().Sub(recAt.UTC())) > limit || absDur(lD.UTC().Sub(now.UTC())) > limit {
				return false
			}
		}
		return true
	}
	return true
}

func mysqlNearClockExactDistance(rec, live string, opts dynamicval.Options) bool {
	return mysqlValueExactClockDistance(rec, live, opts) &&
		mysqlIsNearClockCalendarDate(rec, live, opts.RecordedAt, opts.Now, 31)
}

func mysqlNearClockStrictDistance(rec, live string, opts dynamicval.Options) bool {
	if mysqlNearClockExactDistance(rec, live, opts) {
		return true
	}
	return mysqlIsSamePeriodStartDate(rec, live, opts.RecordedAt, opts.Now)
}

// mysqlValueHasClockDistanceMismatch reports whether rec and live stand at
// incompatible clock distances on a repeated write or a write outside the open
// test (never refusing plain reads or first own-test writes, where clock
// distance stays strictly an ordering preference):
//   - Full non-midnight timestamps whose symmetric clock offset differs by
//     more than 60 s (or >= 59 m for non-future top-of-hour timestamps).
//   - Plain calendar dates that do not satisfy SameClockDistance and are not
//     known from the test's inbound request.
func mysqlValueHasClockDistanceMismatch(
	mockDb integrations.MockMemDb,
	rec, live string,
	opts dynamicval.Options,
	isWrite bool,
	writeRepeatOrOutside bool,
	skipFullDateTime bool,
) bool {
	if !isWrite || !writeRepeatOrOutside {
		return false
	}
	if opts.IsNoisedField != nil && opts.FieldName != "" && opts.IsNoisedField(opts.FieldName) {
		return false
	}
	if rec == "" || live == "" || rec == live || opts.RecordedAt.IsZero() {
		return false
	}
	if strings.HasSuffix(rec, "%") && strings.HasSuffix(live, "%") {
		rec = strings.TrimSuffix(rec, "%")
		live = strings.TrimSuffix(live, "%")
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	if (mysqlCrossZoneOffsetsDiffer(opts.RecordedAt, now) || mysqlCanUseYearMonthClockHelper(rec, live, opts.RecordedAt, now)) &&
		dynamicval.SameClockDistanceAcrossZones(rec, opts.RecordedAt, live, now) {
		return false
	}
	if _, rH, rOK := dynamicval.ParseExtraDateForm(rec); rOK {
		if _, lH, lOK := dynamicval.ParseExtraDateForm(live); lOK && rH == lH {
			if dynamicval.SameClockDistanceAcrossZones(rec, opts.RecordedAt, live, now) {
				return false
			}
			return !mysqlLiveValueKnownFromInbound(mockDb, opts, live)
		}
	}
	if isJSONContainerString(rec) && isJSONContainerString(live) {
		mismatch := false
		_, _ = sameJSONStringValueVerdict(context.Background(), rec, live, true, func(subPath, rv, lv string) (dynamicval.Verdict, string) {
			if opts.IsNoisedField != nil && subPath != "" &&
				(opts.IsNoisedField(subPath) || opts.IsNoisedField("body."+subPath)) {
				return dynamicval.VerdictAppMinted, ""
			}
			if rv != lv && mysqlValueHasClockDistanceMismatch(mockDb, rv, lv, opts, true, true, skipFullDateTime) {
				mismatch = true
				return dynamicval.VerdictDifferent, "clock_distance"
			}
			return dynamicval.VerdictAppMinted, ""
		})
		if mismatch {
			return true
		}
	}
	if !skipFullDateTime {
		delta, isFullTime, topOfHour, bothFuture, hasTZ, ok := mysqlClockOffsetDelta(rec, live, opts.RecordedAt, now)
		if ok && isFullTime {
			if topOfHour {
				if bothFuture {
					return false
				}
				if delta < 59*time.Minute {
					return false
				}
			} else if delta <= 60*time.Second {
				return false
			}
			if hasTZ {
				return true
			}
			if dynamicval.MatchNaivePinnedOrDSTClockDistance(unquoteSQLLiteral(rec), unquoteSQLLiteral(live), opts.RecordedAt, now, opts.ClockZonePin, 60*time.Second) {
				return false
			}
			return true
		}
	}
	_, rOK := parseMySQLCalendarDate(rec)
	_, lOK := parseMySQLCalendarDate(live)
	if rOK && lOK && !mysqlLiveValueKnownFromInbound(mockDb, opts, live) && !mysqlPlainDateSameClockDistance(rec, live, opts) {
		return true
	}
	return false
}

// mysqlCandidateHasStrictClockDistance reports whether every differing clock
// date or timestamp pair between m and req satisfies strict clock distance.
// Used by the own-test index fast path to bail out to the full walk when an
// earlier candidate sits at a different clock distance (keeping same-clock
// O(1) batches fast while letting the full walk prefer same-distance mocks or
// spent-read fallbacks).
func mysqlCandidateHasStrictClockDistance(
	mockDb integrations.MockMemDb,
	m *models.Mock,
	liveSQL string,
	req mysql.Request,
	baseOpts dynamicval.Options,
) bool {
	if m == nil || liveSQL == "" || req.Header == nil || m.Spec.ReqTimestampMock.IsZero() || baseOpts.IndexIncomplete {
		return true
	}
	cOpts := baseOpts
	cOpts.RecordedAt = m.Spec.ReqTimestampMock
	cOpts.ClockZonePin = baseOpts.ClockZonePin.Clone()
	switch req.Header.Type {
	case comQuery:
		liveShape := extractQueryShape(liveSQL)
		if liveShape == nil || !liveShape.ok || len(liveShape.literals) == 0 {
			return true
		}
		var expQuery *mysql.QueryPacket
		for j := range m.Spec.MySQLRequests {
			if qp, ok := m.Spec.MySQLRequests[j].Message.(*mysql.QueryPacket); ok && qp != nil && qp.Query != "" {
				expQuery = qp
				break
			}
		}
		if expQuery == nil {
			return true
		}
		recShape := extractQueryShape(sqlStatementIdentity(expQuery.Query))
		if recShape == nil || !recShape.ok || len(recShape.literals) != len(liveShape.literals) {
			return true
		}
		for k := range liveShape.literals {
			rl, ll := recShape.literals[k], liveShape.literals[k]
			if rl != ll && mysqlValueLooksLikeClockDateOrTime(ll) && mysqlValueLooksLikeClockDateOrTime(rl) &&
				!mysqlLiveValueKnownFromInbound(mockDb, cOpts, ll) &&
				!mysqlValueStrictClockDistance(rl, ll, cOpts) {
				return false
			}
		}
	case comStmtExecute:
		actExec, _ := req.Message.(*mysql.StmtExecutePacket)
		if actExec == nil {
			return true
		}
		liveParams := executeOwnParameters(actExec, -1)
		if len(liveParams) == 0 {
			return true
		}
		var expExec *mysql.StmtExecutePacket
		for j := range m.Spec.MySQLRequests {
			if ep, ok := m.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); ok && ep != nil {
				expExec = ep
				break
			}
		}
		if expExec == nil {
			return true
		}
		recParams := expExec.Parameters[:recordedAttributesFrom(expExec, actExec, true, len(liveParams))]
		if len(recParams) != len(liveParams) {
			return true
		}
		for k := range liveParams {
			rs, rOK := rawMySQLParamScalarText(recParams[k].Value)
			ls, lOK := rawMySQLParamScalarText(liveParams[k].Value)
			if rOK && lOK && rs != ls && mysqlValueLooksLikeClockDateOrTime(ls) && mysqlValueLooksLikeClockDateOrTime(rs) &&
				!mysqlLiveValueKnownFromInbound(mockDb, cOpts, ls) &&
				!mysqlValueStrictClockDistance(rs, ls, cOpts) {
				return false
			}
		}
	}
	return true
}

// mysqlHasSpentOwnClockWrite reports whether the open test has already
// consumed an own write of the same statement shape whose non-clock values
// equal req and whose clock timestamp(s) stand at strict clock distance
// (<= 10 s) to req. This catches repeated microsecond-timestamp writes
// (where consecutive now() calls differ by a few ms so exact-key lookup misses)
// without rejecting reads, first writes, swapped plain-date own writes
// (whose true repeats are already caught by exact liveAnswered), or slow LLM
// writes.
func mysqlHasSpentOwnClockWrite(
	mockDb integrations.MockMemDb,
	gate *strictGate,
	req mysql.Request,
	liveSQL string,
	baseOpts dynamicval.Options,
	includeOutsideWrites bool,
) bool {
	if mockDb == nil || req.Header == nil || liveSQL == "" || baseOpts.IndexIncomplete {
		return false
	}
	var ownConsumed []*models.Mock
	if !integrations.IsOutsideTest(mockDb) {
		if cr, ok := mockDb.(integrations.ExactConsumedReader); ok {
			ownConsumed = cr.ConsumedTestMocks()
		}
	}
	var outsideWrites []*models.Mock
	if includeOutsideWrites {
		outsideWrites = servedOutsideWriteMocks(mockDb)
	}
	if len(ownConsumed) == 0 && len(outsideWrites) == 0 {
		return false
	}
	checkList := func(list []*models.Mock, timeOfDayOnly bool) bool {
		if len(list) == 0 {
			return false
		}
		switch req.Header.Type {
		case comQuery:
			liveID := sqlStatementIdentity(liveSQL)
			liveShape := extractQueryShape(liveID)
			if liveShape == nil || !liveShape.ok || len(liveShape.literals) == 0 {
				return false
			}
			liveMasked := maskSQLLiterals(liveID)
			for _, m := range list {
				if m == nil || m.Kind != models.MySQL || m.Spec.ReqTimestampMock.IsZero() {
					continue
				}
				var expQuery *mysql.QueryPacket
				for j := range m.Spec.MySQLRequests {
					if qp, qOK := m.Spec.MySQLRequests[j].Message.(*mysql.QueryPacket); qOK && qp != nil && qp.Query != "" {
						expQuery = qp
						break
					}
				}
				if expQuery == nil {
					continue
				}
				recID := sqlStatementIdentity(expQuery.Query)
				if maskSQLLiterals(recID) != liveMasked {
					continue
				}
				recShape := extractQueryShape(recID)
				if recShape == nil || !recShape.ok || len(recShape.literals) != len(liveShape.literals) {
					continue
				}
				cOpts := baseOpts
				cOpts.RecordedAt = m.Spec.ReqTimestampMock
				cOpts.ClockZonePin = baseOpts.ClockZonePin.Clone()
				allMatch := true
				sawClock := false
				for k := range liveShape.literals {
					rl, ll := recShape.literals[k], liveShape.literals[k]
					if rl == ll {
						continue
					}
					if timeOfDayOnly {
						if _, _, _, isTS := parseMySQLTimeOfDay(ll); !isTS {
							allMatch = false
							break
						}
					}
					if mysqlValueLooksLikeClockDateOrTime(ll) && mysqlValueLooksLikeClockDateOrTime(rl) &&
						!mysqlLiveValueKnownFromInbound(mockDb, cOpts, ll) &&
						mysqlValueStrictClockDistance(rl, ll, cOpts) {
						sawClock = true
						continue
					}
					allMatch = false
					break
				}
				if allMatch && sawClock {
					return true
				}
			}
		case comStmtExecute:
			actExec, _ := req.Message.(*mysql.StmtExecutePacket)
			if actExec == nil {
				return false
			}
			liveParams := executeOwnParameters(actExec, -1)
			if len(liveParams) == 0 {
				return false
			}
			liveKey := foldKey(sqlStatementIdentity(liveSQL))
			for _, m := range list {
				if m == nil || m.Kind != models.MySQL || m.Spec.ReqTimestampMock.IsZero() {
					continue
				}
				var expExec *mysql.StmtExecutePacket
				var recStored string
				for j := range m.Spec.MySQLRequests {
					if ep, eOK := m.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); eOK && ep != nil {
						expExec = ep
						recStored = m.Spec.MySQLRequests[j].StoredQuery()
						break
					}
				}
				if expExec == nil {
					continue
				}
				if recStored == "" && gate != nil {
					recStored = gate.queries[m]
				}
				if recStored == "" || foldKey(sqlStatementIdentity(recStored)) != liveKey {
					continue
				}
				recParams := expExec.Parameters[:recordedAttributesFrom(expExec, actExec, true, len(liveParams))]
				if len(recParams) != len(liveParams) {
					continue
				}
				cOpts := baseOpts
				cOpts.RecordedAt = m.Spec.ReqTimestampMock
				cOpts.ClockZonePin = baseOpts.ClockZonePin.Clone()
				allMatch := true
				sawClock := false
				for k := range liveParams {
					rs, rOK := rawMySQLParamScalarText(recParams[k].Value)
					ls, lOK := rawMySQLParamScalarText(liveParams[k].Value)
					if rOK && lOK && rs == ls {
						continue
					}
					if !rOK && !lOK && paramValueEqual(recParams[k].Value, liveParams[k].Value, nil) {
						continue
					}
					if timeOfDayOnly {
						if !lOK {
							allMatch = false
							break
						}
						if _, _, _, isTS := parseMySQLTimeOfDay(ls); !isTS {
							allMatch = false
							break
						}
					}
					if rOK && lOK &&
						mysqlValueLooksLikeClockDateOrTime(ls) && mysqlValueLooksLikeClockDateOrTime(rs) &&
						!mysqlLiveValueKnownFromInbound(mockDb, cOpts, ls) &&
						mysqlValueStrictClockDistance(rs, ls, cOpts) {
						sawClock = true
						continue
					}
					allMatch = false
					break
				}
				if allMatch && sawClock {
					return true
				}
			}
		}
		return false
	}
	return checkList(ownConsumed, true) || checkList(outsideWrites, false)
}

// mysqlHasSpentOwnReorderedClockWrite checks whether the active test has
// already consumed a recording with the same canonical write SQL whose clock
// date/time literals or parameters match the live call's clock distance.
func mysqlHasSpentOwnReorderedClockWrite(
	mockDb integrations.MockMemDb,
	gate *strictGate,
	req mysql.Request,
	liveCanon canonicalWriteSQL,
	baseOpts dynamicval.Options,
	includeOutsideWrites bool,
) bool {
	if mockDb == nil || req.Header == nil || baseOpts.Now.IsZero() || baseOpts.IndexIncomplete {
		return false
	}
	var ownConsumed []*models.Mock
	if !integrations.IsOutsideTest(mockDb) {
		if cr, ok := mockDb.(integrations.ExactConsumedReader); ok {
			ownConsumed = cr.ConsumedTestMocks()
		}
	}
	var outsideWrites []*models.Mock
	if includeOutsideWrites {
		outsideWrites = servedOutsideWriteMocks(mockDb)
	}
	if len(ownConsumed) == 0 && len(outsideWrites) == 0 {
		return false
	}
	checkList := func(list []*models.Mock, timeOfDayOnly bool) bool {
		if len(list) == 0 {
			return false
		}
		switch req.Header.Type {
		case comQuery:
			if liveCanon.canonTemplate == "" || len(liveCanon.literals) == 0 {
				return false
			}
			for _, m := range list {
				if m == nil || m.Kind != models.MySQL || m.Spec.ReqTimestampMock.IsZero() {
					continue
				}
				var expQuery *mysql.QueryPacket
				for j := range m.Spec.MySQLRequests {
					if qp, qOK := m.Spec.MySQLRequests[j].Message.(*mysql.QueryPacket); qOK && qp != nil && qp.Query != "" {
						expQuery = qp
						break
					}
				}
				if expQuery == nil {
					continue
				}
				recCanon, rOK := canonicalizeReorderedWriteSQL(sqlStatementIdentity(expQuery.Query))
				if !rOK || recCanon.canonTemplate != liveCanon.canonTemplate || len(recCanon.literals) != len(liveCanon.literals) {
					continue
				}
				cOpts := baseOpts
				cOpts.RecordedAt = m.Spec.ReqTimestampMock
				cOpts.ClockZonePin = baseOpts.ClockZonePin.Clone()
				allMatch := true
				sawClock := false
				for k := range liveCanon.literals {
					rl, ll := recCanon.literals[k], liveCanon.literals[k]
					if rl == ll {
						continue
					}
					if timeOfDayOnly {
						if _, _, _, isTS := parseMySQLTimeOfDay(ll); !isTS {
							allMatch = false
							break
						}
					}
					if mysqlValueLooksLikeClockDateOrTime(ll) && mysqlValueLooksLikeClockDateOrTime(rl) &&
						!mysqlLiveValueKnownFromInbound(mockDb, cOpts, ll) &&
						mysqlValueStrictClockDistance(rl, ll, cOpts) {
						sawClock = true
						continue
					}
					allMatch = false
					break
				}
				if allMatch && sawClock {
					return true
				}
			}
		case comStmtExecute:
			actExec, _ := req.Message.(*mysql.StmtExecutePacket)
			if actExec == nil || liveCanon.canonSQL == "" {
				return false
			}
			liveParams := executeOwnParameters(actExec, -1)
			if len(liveParams) == 0 {
				return false
			}
			for _, m := range list {
				if m == nil || m.Kind != models.MySQL || m.Spec.ReqTimestampMock.IsZero() {
					continue
				}
				var expExec *mysql.StmtExecutePacket
				var recStored string
				for j := range m.Spec.MySQLRequests {
					if ep, eOK := m.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); eOK && ep != nil {
						expExec = ep
						recStored = m.Spec.MySQLRequests[j].StoredQuery()
						break
					}
				}
				if expExec == nil {
					continue
				}
				if recStored == "" && gate != nil {
					recStored = gate.queries[m]
				}
				if recStored == "" {
					continue
				}
				recCanon, rOK := canonicalizeReorderedWriteSQL(sqlStatementIdentity(recStored))
				if !rOK || recCanon.canonSQL != liveCanon.canonSQL {
					continue
				}
				recParams := expExec.Parameters[:recordedAttributesFrom(expExec, actExec, true, len(liveParams))]
				if len(recParams) != len(liveParams) || len(recCanon.paramPerm) != len(liveCanon.paramPerm) {
					continue
				}
				cOpts := baseOpts
				cOpts.RecordedAt = m.Spec.ReqTimestampMock
				cOpts.ClockZonePin = baseOpts.ClockZonePin.Clone()
				allMatch := true
				sawClock := false
				for k := range liveCanon.paramPerm {
					ri, li := recCanon.paramPerm[k], liveCanon.paramPerm[k]
					if ri < 0 || ri >= len(recParams) || li < 0 || li >= len(liveParams) {
						allMatch = false
						break
					}
					rs, rsOK := rawMySQLParamScalarText(recParams[ri].Value)
					ls, lsOK := rawMySQLParamScalarText(liveParams[li].Value)
					if rsOK && lsOK && rs == ls {
						continue
					}
					if !rsOK && !lsOK && paramValueEqual(recParams[ri].Value, liveParams[li].Value, nil) {
						continue
					}
					if timeOfDayOnly {
						if !lsOK {
							allMatch = false
							break
						}
						if _, _, _, isTS := parseMySQLTimeOfDay(ls); !isTS {
							allMatch = false
							break
						}
					}
					if rsOK && lsOK &&
						mysqlValueLooksLikeClockDateOrTime(ls) && mysqlValueLooksLikeClockDateOrTime(rs) &&
						!mysqlLiveValueKnownFromInbound(mockDb, cOpts, ls) &&
						mysqlValueStrictClockDistance(rs, ls, cOpts) {
						sawClock = true
						continue
					}
					allMatch = false
					break
				}
				if allMatch && sawClock {
					return true
				}
			}
		}
		return false
	}
	return checkList(ownConsumed, true) || checkList(outsideWrites, false)
}

// mysqlCandidateWithinSlowClockWindow reports whether every differing full
// timestamp between m and req stood near the recording clock (recorded offset
// in [-maxWindow, +10s]) and within maxWindow of the live clock offset. Used to
// distinguish a slow-LLM second step (e.g. -25s) from a -1h bucket recording
// when deciding whether to advance past checkSpentOwnClockRead.
func mysqlCandidateWithinSlowClockWindow(
	mockDb integrations.MockMemDb,
	m *models.Mock,
	gate *strictGate,
	liveSQL string,
	req mysql.Request,
	baseOpts dynamicval.Options,
	maxWindow time.Duration,
) bool {
	if m == nil || req.Header == nil || liveSQL == "" || m.Spec.ReqTimestampMock.IsZero() {
		return false
	}
	now := baseOpts.Now
	if now.IsZero() {
		now = time.Now()
	}
	recAt := m.Spec.ReqTimestampMock
	pairInWindow := func(recVal, liveVal string) bool {
		rt, rTZ, _, rOK := parseMySQLTimeOfDay(recVal)
		lt, lTZ, _, lOK := parseMySQLTimeOfDay(liveVal)
		if !rOK || !lOK || rTZ != lTZ {
			return false
		}
		absDur := func(d time.Duration) time.Duration {
			if d < 0 {
				return -d
			}
			return d
		}
		checkPair := func(rT, lT time.Time) bool {
			rOff := rT.Sub(recAt)
			lOff := lT.Sub(now)
			return rOff >= -maxWindow && rOff <= 10*time.Second && absDur(lOff-rOff) <= maxWindow
		}
		if rTZ {
			return checkPair(rt, lt)
		}
		if checkPair(time.Date(rt.Year(), rt.Month(), rt.Day(), rt.Hour(), rt.Minute(), rt.Second(), rt.Nanosecond(), time.UTC),
			time.Date(lt.Year(), lt.Month(), lt.Day(), lt.Hour(), lt.Minute(), lt.Second(), lt.Nanosecond(), time.UTC)) {
			return true
		}
		if loc := now.Location(); loc != nil && loc != time.UTC {
			if checkPair(time.Date(rt.Year(), rt.Month(), rt.Day(), rt.Hour(), rt.Minute(), rt.Second(), rt.Nanosecond(), loc),
				time.Date(lt.Year(), lt.Month(), lt.Day(), lt.Hour(), lt.Minute(), lt.Second(), lt.Nanosecond(), loc)) {
				return true
			}
			if checkPair(time.Date(rt.Year(), rt.Month(), rt.Day(), rt.Hour(), rt.Minute(), rt.Second(), rt.Nanosecond(), recAt.Location()),
				time.Date(lt.Year(), lt.Month(), lt.Day(), lt.Hour(), lt.Minute(), lt.Second(), lt.Nanosecond(), loc)) {
				return true
			}
		}
		if recLoc := recAt.Location(); recLoc != nil && recLoc != time.UTC {
			if checkPair(time.Date(rt.Year(), rt.Month(), rt.Day(), rt.Hour(), rt.Minute(), rt.Second(), rt.Nanosecond(), recLoc),
				time.Date(lt.Year(), lt.Month(), lt.Day(), lt.Hour(), lt.Minute(), lt.Second(), lt.Nanosecond(), time.UTC)) {
				return true
			}
		}
		return false
	}
	switch req.Header.Type {
	case comQuery:
		liveShape := extractQueryShape(sqlStatementIdentity(liveSQL))
		if liveShape == nil || !liveShape.ok {
			return false
		}
		var expQ *mysql.QueryPacket
		for j := range m.Spec.MySQLRequests {
			if qp, ok := m.Spec.MySQLRequests[j].Message.(*mysql.QueryPacket); ok && qp != nil && qp.Query != "" {
				expQ = qp
				break
			}
		}
		if expQ == nil {
			return false
		}
		recShape := extractQueryShape(sqlStatementIdentity(expQ.Query))
		if recShape == nil || !recShape.ok || len(recShape.literals) != len(liveShape.literals) {
			return false
		}
		sawTime := false
		for k := range liveShape.literals {
			rl, ll := recShape.literals[k], liveShape.literals[k]
			if rl == ll {
				continue
			}
			if _, _, _, isTS := parseMySQLTimeOfDay(ll); isTS {
				if !pairInWindow(rl, ll) {
					return false
				}
				sawTime = true
			} else if mysqlValueLooksLikeClockDateOrTime(ll) {
				return false
			}
		}
		return sawTime
	case comStmtExecute:
		actExec, _ := req.Message.(*mysql.StmtExecutePacket)
		if actExec == nil {
			return false
		}
		liveParams := executeOwnParameters(actExec, -1)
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
		recParams := expExec.Parameters[:recordedAttributesFrom(expExec, actExec, true, len(liveParams))]
		if len(recParams) != len(liveParams) {
			return false
		}
		sawTime := false
		for k := range liveParams {
			rs, rOK := rawMySQLParamScalarText(recParams[k].Value)
			ls, lOK := rawMySQLParamScalarText(liveParams[k].Value)
			if !rOK || !lOK || rs == ls {
				continue
			}
			if _, _, _, isTS := parseMySQLTimeOfDay(ls); isTS {
				if !pairInWindow(rs, ls) {
					return false
				}
				sawTime = true
			} else if mysqlValueLooksLikeClockDateOrTime(ls) {
				return false
			}
		}
		return sawTime
	}
	return false
}

// mysqlNoLaterExactInCands reports whether no candidate in rest carries an
// exact match for any differing non-date scalar slot between recMock and req,
// allowing the full walk to stop early on an Unclear ID fit without running
// hundreds of dynamicval judge calls.
func mysqlNoLaterExactInCands(
	allCands []*models.Mock,
	rest []*models.Mock,
	req mysql.Request,
	liveSQL string,
	recMock *models.Mock,
	baseOpts dynamicval.Options,
	isInTestWrite bool,
) bool {
	if len(rest) == 0 {
		return true
	}
	if req.Header == nil || recMock == nil {
		return false
	}
	liveVals, ok := extractMySQLLiveSlotScalars(req, liveSQL, -1)
	if !ok || len(liveVals) == 0 {
		return false
	}
	recVals, ok := extractMySQLMockSlotScalars(recMock, req.Header.Type, len(liveVals))
	if !ok || len(recVals) != len(liveVals) {
		return false
	}
	cOpts := baseOpts
	cOpts.RecordedAt = recMock.Spec.ReqTimestampMock
	cOpts.ClockZonePin = baseOpts.ClockZonePin.Clone()
	var diffSlots []int
	var diffHashes [][32]byte
	var diffRawOnly []bool
	for k := range liveVals {
		if recVals[k] == liveVals[k] {
			continue
		}
		if mysqlValueLooksLikeClockDateOrTime(liveVals[k]) {
			if !mysqlNearClockStrictDistance(recVals[k], liveVals[k], cOpts) {
				return false
			}
			continue
		}
		if isInTestWrite {
			liveClean := unquoteSQLLiteral(strings.TrimPrefix(liveVals[k], mysqlSlotBytesPrefix))
			if !mysqlLooksLikeJSONContainerText(liveClean) && dynamicval.IsMeasuredEqualValue("", liveClean) {
				recClean := unquoteSQLLiteral(strings.TrimPrefix(recVals[k], mysqlSlotBytesPrefix))
				if !mysqlLooksLikeJSONContainerText(recClean) {
					if _, knd, _ := dynamicval.MatchFieldValueVerdict("", recClean, liveClean, cOpts); knd == dynamicval.KindMeasured {
						continue
					}
				}
			}
		}
		sum, hOK := mysqlSlotValueHash(liveVals[k])
		if !hOK {
			return false
		}
		rawOnly := false
		if recSum, rOK := mysqlSlotValueHash(recVals[k]); rOK && recSum == sum {
			rawOnly = true
		}
		diffSlots = append(diffSlots, k)
		diffHashes = append(diffHashes, sum)
		diffRawOnly = append(diffRawOnly, rawOnly)
	}
	if len(diffSlots) == 0 {
		return true
	}
	for _, m := range rest {
		if m == nil {
			continue
		}
		vals, mOK := extractMySQLMockSlotScalars(m, req.Header.Type, len(liveVals))
		if !mOK {
			continue
		}
		for i, k := range diffSlots {
			if vals[k] == liveVals[k] {
				return false
			}
			if diffRawOnly[i] {
				continue
			}
			inner := strings.TrimPrefix(vals[k], mysqlSlotBytesPrefix)
			if mysqlLooksLikeJSONContainerText(inner) {
				if sum, hOK := mysqlSlotValueHash(vals[k]); !hOK || sum == diffHashes[i] {
					return false
				}
			}
		}
	}
	return true
}

func mysqlHasAnyOutsideNoise(m *models.Mock, gate *strictGate) bool {
	if mysqlMockHasRequestMaskOrNoise(m) {
		return true
	}
	return gate != nil && (len(gate.userBodyNoise) > 0 || len(gate.shapeNoise()) > 0)
}

func mysqlNoiseMapMatchesPath(noise map[string][]string, path string) bool {
	if len(noise) == 0 || path == "" {
		return false
	}
	for cand := path; cand != ""; {
		if _, ok := noise[cand]; ok {
			return true
		}
		dot := strings.LastIndexByte(cand, '.')
		if dot <= 0 {
			break
		}
		cand = cand[:dot]
	}
	low := strings.ToLower(path)
	if low != path {
		for cand := low; cand != ""; {
			if _, ok := noise[cand]; ok {
				return true
			}
			dot := strings.LastIndexByte(cand, '.')
			if dot <= 0 {
				break
			}
			cand = cand[:dot]
		}
	}
	return false
}

func mysqlOutsidePathNoised(m *models.Mock, gate *strictGate, path, recVal, liveVal string) bool {
	if path == "" {
		return false
	}
	if isMySQLBodyPathNoisy(m, gate, path, recVal, liveVal) {
		return true
	}
	if gate != nil && mysqlNoiseMapMatchesPath(gate.shapeNoise(), path) {
		return true
	}
	if m != nil && len(m.Noise) > 0 {
		trimmed := strings.TrimPrefix(path, "body.")
		withBody := "body." + trimmed
		for _, entry := range m.Noise {
			if strings.EqualFold(entry, path) || strings.EqualFold(entry, withBody) || strings.EqualFold(entry, trimmed) {
				return true
			}
		}
	}
	return false
}

func mysqlOutsideFieldNoisedFn(m *models.Mock, gate *strictGate, pathPrefix, colName, recVal, liveVal string) func(string) bool {
	if !mysqlHasAnyOutsideNoise(m, gate) {
		return nil
	}
	return func(fieldPath string) bool {
		if fieldPath == "" {
			return false
		}
		if mysqlOutsidePathNoised(m, gate, fieldPath, recVal, liveVal) {
			return true
		}
		trimmed := strings.TrimPrefix(fieldPath, "body.")
		if trimmed != fieldPath && mysqlOutsidePathNoised(m, gate, trimmed, recVal, liveVal) {
			return true
		}
		if pathPrefix != "" {
			if (fieldPath == pathPrefix || (colName != "" && fieldPath == colName)) &&
				mysqlOutsidePathNoised(m, gate, pathPrefix, recVal, liveVal) {
				return true
			}
			if !strings.HasPrefix(fieldPath, pathPrefix) && trimmed != "" {
				if mysqlOutsidePathNoised(m, gate, pathPrefix+"."+trimmed, recVal, liveVal) {
					return true
				}
			}
		}
		if colName != "" && (fieldPath == pathPrefix || fieldPath == colName) {
			if mysqlOutsidePathNoised(m, gate, colName, recVal, liveVal) ||
				mysqlOutsidePathNoised(m, gate, "body."+colName, recVal, liveVal) {
				return true
			}
		}
		return false
	}
}

// mysqlReorderedCandidateHasClockDistanceMismatch aligns columns by canonical
// permutation before checking mysqlValueHasClockDistanceMismatch and the
// outside-to-inside clock door so reordered INSERT/UPDATE/WHERE SQL compares
// each column against its own recorded column.
func mysqlReorderedCandidateHasClockDistanceMismatch(
	mockDb integrations.MockMemDb,
	m *models.Mock,
	gate *strictGate,
	reqType string,
	liveSQL string,
	liveCanon canonicalWriteSQL,
	req mysql.Request,
	baseOpts dynamicval.Options,
	isWrite bool,
	writeRepeatOrOutside bool,
	includeOutsideWrites bool,
	spentMemo *mysqlSpentClockWriteMemo,
) bool {
	outsideInTest := mysqlIsInOpenTest(mockDb) && includeOutsideWrites
	if !isWrite && !outsideInTest {
		return false
	}
	if m == nil || m.Spec.ReqTimestampMock.IsZero() || baseOpts.IndexIncomplete {
		return false
	}
	var recSQL string
	var expExec *mysql.StmtExecutePacket
	switch reqType {
	case comQuery:
		for j := range m.Spec.MySQLRequests {
			if qp, ok := m.Spec.MySQLRequests[j].Message.(*mysql.QueryPacket); ok && qp != nil && qp.Query != "" {
				recSQL = sqlStatementIdentity(qp.Query)
				break
			}
		}
	case comStmtExecute:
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
	default:
		return false
	}
	if recSQL == "" {
		return false
	}
	recCanon, recOK := canonicalizeReorderedWriteSQL(recSQL)
	if !recOK {
		return false
	}
	cOpts := baseOpts
	cOpts.RecordedAt = m.Spec.ReqTimestampMock
	now := baseOpts.Now
	if now.IsZero() {
		now = time.Now()
	}
	hasNoise := mysqlHasAnyOutsideNoise(m, gate)
	var fnames sqlFieldNames
	if (hasNoise || outsideInTest || isWrite) && liveSQL != "" {
		fnames = extractSQLValueFieldNames(liveSQL)
	}
	if outsideInTest && isWrite && cOpts.ClockZonePin != nil {
		if _, _, alreadyPinned := cOpts.ClockZonePin.Pair(); !alreadyPinned {
			if mysqlHasSpentOwnClockWrite(mockDb, gate, req, liveSQL, baseOpts, true) ||
				mysqlHasSpentOwnReorderedClockWrite(mockDb, gate, req, liveCanon, baseOpts, true) {
				cOpts.ClockZonePin = nil
			}
		}
	}
	isRepeatOrOutside := func() bool {
		if writeRepeatOrOutside || outsideInTest {
			return true
		}
		if !includeOutsideWrites && spentMemo != nil {
			if !spentMemo.checked {
				spentMemo.checked = true
				spentMemo.result = mysqlHasSpentOwnClockWrite(mockDb, gate, req, liveSQL, baseOpts, false)
			}
			if spentMemo.result {
				return true
			}
			if !spentMemo.reorderedChecked {
				spentMemo.reorderedChecked = true
				spentMemo.reorderedResult = mysqlHasSpentOwnReorderedClockWrite(mockDb, gate, req, liveCanon, baseOpts, false)
			}
			return spentMemo.reorderedResult
		}
		return mysqlHasSpentOwnClockWrite(mockDb, gate, req, liveSQL, baseOpts, includeOutsideWrites) ||
			mysqlHasSpentOwnReorderedClockWrite(mockDb, gate, req, liveCanon, baseOpts, includeOutsideWrites)
	}
	switch reqType {
	case comQuery:
		if recCanon.canonTemplate != liveCanon.canonTemplate || len(recCanon.literals) != len(liveCanon.literals) {
			return false
		}
		if outsideInTest && cOpts.ClockZonePin != nil && len(liveCanon.literals) > 1 {
			if _, _, pinned := cOpts.ClockZonePin.Pair(); !pinned {
				for k := range liveCanon.literals {
					if recCanon.literals[k] == liveCanon.literals[k] {
						continue
					}
					litIdx := k
					if k < len(recCanon.litPerm) && recCanon.litPerm[k] >= 0 {
						litIdx = recCanon.litPerm[k]
					}
					litPath := "body.query.literals." + strconv.Itoa(litIdx)
					colName := ""
					if k < len(liveCanon.litPerm) && liveCanon.litPerm[k] >= 0 && liveCanon.litPerm[k] < len(fnames.litCols) {
						colName = fnames.litCols[liveCanon.litPerm[k]]
					}
					recLit := unquoteSQLLiteral(recCanon.literals[k])
					liveLit := unquoteSQLLiteral(liveCanon.literals[k])
					litOpts := cOpts
					if colName != "" {
						litOpts.FieldName = colName
					} else {
						litOpts.FieldName = litPath
					}
					isWriteCol := k < len(liveCanon.litPerm) && liveCanon.litPerm[k] >= 0 && liveCanon.litPerm[k] < len(fnames.litWriteCol) && fnames.litWriteCol[liveCanon.litPerm[k]]
					litOpts.ClockZonePinReadOnly = !isWriteCol
					litOpts.IsNoisedField = mysqlOutsideFieldNoisedFn(m, gate, litPath, colName, recLit, liveLit)
					if dynamicval.TryPreScanNaiveClockZonePin(recLit, m.Spec.ReqTimestampMock, liveLit, now, litOpts) {
						break
					}
				}
			}
		}
		for k := range liveCanon.literals {
			if recCanon.literals[k] == liveCanon.literals[k] {
				continue
			}
			litIdx := k
			if k < len(recCanon.litPerm) && recCanon.litPerm[k] >= 0 {
				litIdx = recCanon.litPerm[k]
			}
			litPath := "body.query.literals." + strconv.Itoa(litIdx)
			colName := ""
			if k < len(liveCanon.litPerm) && liveCanon.litPerm[k] >= 0 && liveCanon.litPerm[k] < len(fnames.litCols) {
				colName = fnames.litCols[liveCanon.litPerm[k]]
			}
			recLit := unquoteSQLLiteral(recCanon.literals[k])
			liveLit := unquoteSQLLiteral(liveCanon.literals[k])
			litOpts := cOpts
			if colName != "" {
				litOpts.FieldName = colName
			} else {
				litOpts.FieldName = litPath
			}
			isWriteCol := k < len(liveCanon.litPerm) && liveCanon.litPerm[k] >= 0 && liveCanon.litPerm[k] < len(fnames.litWriteCol) && fnames.litWriteCol[liveCanon.litPerm[k]]
			litOpts.ClockZonePinReadOnly = !isWriteCol
			litOpts.IsNoisedField = mysqlOutsideFieldNoisedFn(m, gate, litPath, colName, recLit, liveLit)
			if isWrite && mysqlAdmitLockTableClockTick(m, liveSQL, colName, recLit, liveLit, litOpts) {
				continue
			}
			if outsideInTest && dynamicval.OutsideToInsideClockMismatchWithOptions(recLit, m.Spec.ReqTimestampMock, liveLit, now, litOpts) {
				return true
			}
			if isWrite && mysqlValueHasClockDistanceMismatch(mockDb, recCanon.literals[k], liveCanon.literals[k], litOpts, true, true, outsideInTest) &&
				isRepeatOrOutside() {
				return true
			}
		}
	case comStmtExecute:
		actExec, _ := req.Message.(*mysql.StmtExecutePacket)
		if actExec == nil || expExec == nil || recCanon.canonSQL != liveCanon.canonSQL {
			return false
		}
		liveParams := executeOwnParameters(actExec, -1)
		recParams := expExec.Parameters[:recordedAttributesFrom(expExec, actExec, true, len(liveParams))]
		if len(recParams) != len(liveParams) || len(recCanon.paramPerm) != len(liveCanon.paramPerm) {
			return false
		}
		if outsideInTest && cOpts.ClockZonePin != nil && len(liveCanon.paramPerm) > 1 {
			if _, _, pinned := cOpts.ClockZonePin.Pair(); !pinned {
				for k := range liveCanon.paramPerm {
					ri, li := recCanon.paramPerm[k], liveCanon.paramPerm[k]
					if ri < 0 || ri >= len(recParams) || li < 0 || li >= len(liveParams) {
						continue
					}
					rs, rOK := rawMySQLParamScalarText(recParams[ri].Value)
					ls, lOK := rawMySQLParamScalarText(liveParams[li].Value)
					if !rOK || !lOK || rs == ls {
						continue
					}
					paramPath := "body.parameters." + strconv.Itoa(ri) + ".value"
					colName := ""
					if li < len(fnames.paramCols) {
						colName = fnames.paramCols[li]
					}
					paramOpts := cOpts
					if colName != "" {
						paramOpts.FieldName = colName
					} else {
						paramOpts.FieldName = paramPath
					}
					paramOpts.ClockZonePinReadOnly = li >= len(fnames.paramWriteCol) || !fnames.paramWriteCol[li]
					paramOpts.IsNoisedField = mysqlOutsideFieldNoisedFn(m, gate, paramPath, colName, rs, ls)
					if dynamicval.TryPreScanNaiveClockZonePin(rs, m.Spec.ReqTimestampMock, ls, now, paramOpts) {
						break
					}
				}
			}
		}
		for k := range liveCanon.paramPerm {
			ri, li := recCanon.paramPerm[k], liveCanon.paramPerm[k]
			if ri < 0 || ri >= len(recParams) || li < 0 || li >= len(liveParams) {
				continue
			}
			rs, rOK := rawMySQLParamScalarText(recParams[ri].Value)
			ls, lOK := rawMySQLParamScalarText(liveParams[li].Value)
			if !rOK || !lOK || rs == ls {
				continue
			}
			paramPath := "body.parameters." + strconv.Itoa(ri) + ".value"
			colName := ""
			if li < len(fnames.paramCols) {
				colName = fnames.paramCols[li]
			}
			paramOpts := cOpts
			if colName != "" {
				paramOpts.FieldName = colName
			} else {
				paramOpts.FieldName = paramPath
			}
			paramOpts.ClockZonePinReadOnly = li >= len(fnames.paramWriteCol) || !fnames.paramWriteCol[li]
			paramOpts.IsNoisedField = mysqlOutsideFieldNoisedFn(m, gate, paramPath, colName, rs, ls)
			if isWrite && mysqlAdmitLockTableClockTick(m, liveSQL, colName, rs, ls, paramOpts) {
				continue
			}
			if outsideInTest && dynamicval.OutsideToInsideClockMismatchWithOptions(rs, m.Spec.ReqTimestampMock, ls, now, paramOpts) {
				return true
			}
			if isWrite && mysqlValueHasClockDistanceMismatch(mockDb, rs, ls, paramOpts, true, true, outsideInTest) &&
				isRepeatOrOutside() {
				return true
			}
		}
	}
	return false
}

func mysqlSlotIsExplicitNoise(gate *strictGate, m *models.Mock, reqType string, slot int) bool {
	if gate == nil && m == nil {
		return false
	}
	var keys []string
	idx := strconv.Itoa(slot)
	switch reqType {
	case comQuery:
		keys = []string{
			"body.query",
			"body.query.literals",
			"body.query.literals." + idx,
			"query",
			"query.literals",
			"query.literals." + idx,
		}
	case comStmtExecute:
		keys = []string{
			"body.parameters",
			"body.parameters." + idx,
			"body.parameters." + idx + ".value",
			"parameters",
			"parameters." + idx,
			"parameters." + idx + ".value",
		}
	default:
		return false
	}
	hasKey := func(mp map[string][]string) bool {
		if len(mp) == 0 {
			return false
		}
		for _, want := range keys {
			if _, ok := mp[want]; ok {
				return true
			}
		}
		for k := range mp {
			lk := strings.ToLower(strings.TrimSpace(k))
			for _, want := range keys {
				if lk == want {
					return true
				}
			}
		}
		return false
	}
	hasSliceKey := func(list []string) bool {
		for _, k := range list {
			lk := strings.ToLower(strings.TrimSpace(k))
			for _, want := range keys {
				if lk == want {
					return true
				}
			}
		}
		return false
	}
	if gate != nil && hasKey(gate.userBodyNoise) {
		return true
	}
	if m != nil {
		effNoise := m.Spec.ReqBodyNoise
		if gate != nil && len(effNoise) > 0 {
			if lctx := gate.getLearnedMarkCtx(); lctx != nil {
				effNoise = lctx.filterLearnedNoise(m, effNoise)
			}
		}
		if hasKey(effNoise) || hasSliceKey(m.Noise) {
			return true
		}
	}
	return false
}

func mysqlCandidateHasClockDistanceMismatch(
	mockDb integrations.MockMemDb,
	m *models.Mock,
	gate *strictGate,
	liveSQL string,
	req mysql.Request,
	baseOpts dynamicval.Options,
	isWrite bool,
	writeRepeatOrOutside bool,
	includeOutsideWrites bool,
	spentMemo *mysqlSpentClockWriteMemo,
) bool {
	outsideInTest := mysqlIsInOpenTest(mockDb) && includeOutsideWrites
	if !isWrite && !outsideInTest {
		return false
	}
	if m == nil || liveSQL == "" || req.Header == nil || m.Spec.ReqTimestampMock.IsZero() {
		return false
	}
	cOpts := baseOpts
	cOpts.RecordedAt = m.Spec.ReqTimestampMock
	now := baseOpts.Now
	if now.IsZero() {
		now = time.Now()
	}
	hasNoise := mysqlHasAnyOutsideNoise(m, gate)
	var fnames sqlFieldNames
	if hasNoise || outsideInTest || isWrite {
		fnames = extractSQLValueFieldNames(liveSQL)
	}
	if outsideInTest && isWrite && cOpts.ClockZonePin != nil {
		if _, _, alreadyPinned := cOpts.ClockZonePin.Pair(); !alreadyPinned {
			if mysqlHasSpentOwnClockWrite(mockDb, gate, req, liveSQL, baseOpts, true) {
				cOpts.ClockZonePin = nil
			}
		}
	}
	isRepeatOrOutside := func() bool {
		if writeRepeatOrOutside || outsideInTest {
			return true
		}
		if !includeOutsideWrites && spentMemo != nil {
			if !spentMemo.checked {
				spentMemo.checked = true
				spentMemo.result = mysqlHasSpentOwnClockWrite(mockDb, gate, req, liveSQL, baseOpts, false)
			}
			return spentMemo.result
		}
		return mysqlHasSpentOwnClockWrite(mockDb, gate, req, liveSQL, baseOpts, includeOutsideWrites)
	}
	switch req.Header.Type {
	case comQuery:
		var expQuery *mysql.QueryPacket
		for j := range m.Spec.MySQLRequests {
			if qp, ok := m.Spec.MySQLRequests[j].Message.(*mysql.QueryPacket); ok && qp != nil && qp.Query != "" {
				expQuery = qp
				break
			}
		}
		if expQuery == nil {
			return false
		}
		recSQL := sqlStatementIdentity(expQuery.Query)
		if outsideInTest && recSQL != "" && recSQL != liveSQL {
			if tps, ok := extractSQLDifferingTablePairs(recSQL, liveSQL); ok {
				for _, tp := range tps {
					tblOpts := cOpts
					tblOpts.FieldName = "body.query.template"
					tblOpts.IsNoisedField = mysqlOutsideFieldNoisedFn(m, gate, "body.query.template", "", tp[0], tp[1])
					if dynamicval.OutsideToInsideClockMismatchWithOptions(tp[0], m.Spec.ReqTimestampMock, tp[1], now, tblOpts) {
						return true
					}
				}
			}
		}
		liveShape := extractQueryShape(liveSQL)
		recShape := extractQueryShape(recSQL)
		if liveShape == nil || !liveShape.ok || recShape == nil || !recShape.ok || len(recShape.literals) != len(liveShape.literals) {
			if outsideInTest && recSQL != "" && recSQL != liveSQL {
				sqlOpts := cOpts
				sqlOpts.FieldName = "body.query"
				sqlOpts.IsNoisedField = mysqlOutsideFieldNoisedFn(m, gate, "body.query", "", recSQL, liveSQL)
				return dynamicval.OutsideToInsideClockMismatchWithOptions(recSQL, m.Spec.ReqTimestampMock, liveSQL, now, sqlOpts)
			}
			return false
		}
		if outsideInTest && cOpts.ClockZonePin != nil && len(liveShape.literals) > 1 {
			if _, _, pinned := cOpts.ClockZonePin.Pair(); !pinned {
				for k := range liveShape.literals {
					if recShape.literals[k] == liveShape.literals[k] {
						continue
					}
					litPath := "body.query.literals." + strconv.Itoa(k)
					colName := ""
					if k < len(fnames.litCols) {
						colName = fnames.litCols[k]
					}
					recLit := unquoteSQLLiteral(recShape.literals[k])
					liveLit := unquoteSQLLiteral(liveShape.literals[k])
					litOpts := cOpts
					if colName != "" {
						litOpts.FieldName = colName
					} else {
						litOpts.FieldName = litPath
					}
					litOpts.ClockZonePinReadOnly = k >= len(fnames.litWriteCol) || !fnames.litWriteCol[k]
					litOpts.IsNoisedField = mysqlOutsideFieldNoisedFn(m, gate, litPath, colName, recLit, liveLit)
					if dynamicval.TryPreScanNaiveClockZonePin(recLit, m.Spec.ReqTimestampMock, liveLit, now, litOpts) {
						break
					}
				}
			}
		}
		for k := range liveShape.literals {
			if recShape.literals[k] == liveShape.literals[k] {
				continue
			}
			if mysqlSlotIsExplicitNoise(gate, m, comQuery, k) {
				continue
			}
			litPath := "body.query.literals." + strconv.Itoa(k)
			colName := ""
			if k < len(fnames.litCols) {
				colName = fnames.litCols[k]
			}
			recLit := unquoteSQLLiteral(recShape.literals[k])
			liveLit := unquoteSQLLiteral(liveShape.literals[k])
			litOpts := cOpts
			if colName != "" {
				litOpts.FieldName = colName
			} else {
				litOpts.FieldName = litPath
			}
			litOpts.ClockZonePinReadOnly = k >= len(fnames.litWriteCol) || !fnames.litWriteCol[k]
			litOpts.IsNoisedField = mysqlOutsideFieldNoisedFn(m, gate, litPath, colName, recLit, liveLit)
			if isWrite && mysqlAdmitLockTableClockTick(m, liveSQL, colName, recLit, liveLit, litOpts) {
				continue
			}
			if outsideInTest && dynamicval.OutsideToInsideClockMismatchWithOptions(
				recLit,
				m.Spec.ReqTimestampMock,
				liveLit,
				now,
				litOpts,
			) {
				return true
			}
			if isWrite && mysqlValueHasClockDistanceMismatch(mockDb, recShape.literals[k], liveShape.literals[k], litOpts, true, true, outsideInTest) &&
				isRepeatOrOutside() {
				return true
			}
		}
	case comStmtExecute:
		actExec, _ := req.Message.(*mysql.StmtExecutePacket)
		if actExec == nil {
			return false
		}
		liveParams := executeOwnParameters(actExec, -1)
		var expExec *mysql.StmtExecutePacket
		var expStoredSQL string
		for j := range m.Spec.MySQLRequests {
			if ep, ok := m.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); ok && ep != nil {
				expExec = ep
				expStoredSQL = m.Spec.MySQLRequests[j].StoredQuery()
				break
			}
		}
		if expExec == nil {
			return false
		}
		if outsideInTest && expStoredSQL != "" {
			recSQL := sqlStatementIdentity(expStoredSQL)
			if recSQL != "" && recSQL != liveSQL {
				if tps, ok := extractSQLDifferingTablePairs(recSQL, liveSQL); ok {
					for _, tp := range tps {
						tblOpts := cOpts
						tblOpts.FieldName = "body.query.template"
						tblOpts.IsNoisedField = mysqlOutsideFieldNoisedFn(m, gate, "body.query.template", "", tp[0], tp[1])
						if dynamicval.OutsideToInsideClockMismatchWithOptions(tp[0], m.Spec.ReqTimestampMock, tp[1], now, tblOpts) {
							return true
						}
					}
				}
			}
		}
		if len(liveParams) == 0 {
			return false
		}
		recParams := expExec.Parameters[:recordedAttributesFrom(expExec, actExec, true, len(liveParams))]
		if len(recParams) != len(liveParams) {
			return false
		}
		if outsideInTest && cOpts.ClockZonePin != nil && len(liveParams) > 1 {
			if _, _, pinned := cOpts.ClockZonePin.Pair(); !pinned {
				for k := range liveParams {
					rs, rOK := rawMySQLParamScalarText(recParams[k].Value)
					ls, lOK := rawMySQLParamScalarText(liveParams[k].Value)
					if !rOK || !lOK || rs == ls {
						continue
					}
					paramPath := "body.parameters." + strconv.Itoa(k) + ".value"
					colName := ""
					if k < len(fnames.paramCols) {
						colName = fnames.paramCols[k]
					}
					paramOpts := cOpts
					if colName != "" {
						paramOpts.FieldName = colName
					} else {
						paramOpts.FieldName = paramPath
					}
					paramOpts.ClockZonePinReadOnly = k >= len(fnames.paramWriteCol) || !fnames.paramWriteCol[k]
					paramOpts.IsNoisedField = mysqlOutsideFieldNoisedFn(m, gate, paramPath, colName, rs, ls)
					if dynamicval.TryPreScanNaiveClockZonePin(rs, m.Spec.ReqTimestampMock, ls, now, paramOpts) {
						break
					}
				}
			}
		}
		for k := range liveParams {
			rs, rOK := rawMySQLParamScalarText(recParams[k].Value)
			ls, lOK := rawMySQLParamScalarText(liveParams[k].Value)
			if !rOK || !lOK || rs == ls {
				continue
			}
			if mysqlSlotIsExplicitNoise(gate, m, comStmtExecute, k) {
				continue
			}
			paramPath := "body.parameters." + strconv.Itoa(k) + ".value"
			colName := ""
			if k < len(fnames.paramCols) {
				colName = fnames.paramCols[k]
			}
			paramOpts := cOpts
			if colName != "" {
				paramOpts.FieldName = colName
			} else {
				paramOpts.FieldName = paramPath
			}
			paramOpts.ClockZonePinReadOnly = k >= len(fnames.paramWriteCol) || !fnames.paramWriteCol[k]
			paramOpts.IsNoisedField = mysqlOutsideFieldNoisedFn(m, gate, paramPath, colName, rs, ls)
			if isWrite && mysqlAdmitLockTableClockTick(m, liveSQL, colName, rs, ls, paramOpts) {
				continue
			}
			if outsideInTest && dynamicval.OutsideToInsideClockMismatchWithOptions(rs, m.Spec.ReqTimestampMock, ls, now, paramOpts) {
				return true
			}
			if isWrite && mysqlValueHasClockDistanceMismatch(mockDb, rs, ls, paramOpts, true, true, outsideInTest) &&
				isRepeatOrOutside() {
				return true
			}
		}
	}
	return false
}

const mysqlLongTextIndexMinBytes = 64

type mysqlLongTextKey struct {
	slot    int
	n       int
	sum     [32]byte
	hasDate bool
}

// mysqlBytesContainCalendarDate reports whether b contains an ASCII YYYY-MM-DD
// or YYYY/MM/DD calendar date token. Used to prevent raw-byte long-text
// promotion from letting a later moved-clock recording (e.g. tomorrow's night)
// overtake today's recording when the live clock moved.
func mysqlBytesContainCalendarDate(b []byte) bool {
	if len(b) < 10 {
		return false
	}
	for i := 0; i <= len(b)-10; i++ {
		if (b[i] != '1' && b[i] != '2') || (b[i] == '1' && b[i+1] != '9') || (b[i] == '2' && b[i+1] != '0') {
			continue
		}
		if b[i+2] < '0' || b[i+2] > '9' || b[i+3] < '0' || b[i+3] > '9' {
			continue
		}
		sep := b[i+4]
		if sep != '-' && sep != '/' {
			continue
		}
		if b[i+5] < '0' || b[i+5] > '1' || b[i+6] < '0' || b[i+6] > '9' {
			continue
		}
		month := (b[i+5]-'0')*10 + (b[i+6] - '0')
		if month < 1 || month > 12 {
			continue
		}
		if b[i+7] != sep {
			continue
		}
		if b[i+8] < '0' || b[i+8] > '3' || b[i+9] < '0' || b[i+9] > '9' {
			continue
		}
		day := (b[i+8]-'0')*10 + (b[i+9] - '0')
		if day < 1 || day > 31 {
			continue
		}
		if i > 0 && b[i-1] >= '0' && b[i-1] <= '9' {
			continue
		}
		if i+10 < len(b) && b[i+10] >= '0' && b[i+10] <= '9' {
			continue
		}
		return true
	}
	return false
}

func mysqlLongTextKeysHaveDate(keys []mysqlLongTextKey) bool {
	for _, k := range keys {
		if k.hasDate {
			return true
		}
	}
	return false
}

func filterMySQLLongTextKeysForClock(liveKeys []mysqlLongTextKey, cands []*models.Mock, baseOpts dynamicval.Options) []mysqlLongTextKey {
	if len(liveKeys) == 0 || !mysqlLongTextKeysHaveDate(liveKeys) || baseOpts.Now.IsZero() {
		return liveKeys
	}
	clockMoved := false
	checked := 0
	for _, m := range cands {
		if m == nil || m.Spec.ReqTimestampMock.IsZero() {
			continue
		}
		delta := baseOpts.Now.Sub(m.Spec.ReqTimestampMock)
		if delta < 0 {
			delta = -delta
		}
		if delta >= time.Hour {
			clockMoved = true
			break
		}
		checked++
		if checked >= 8 {
			break
		}
	}
	if !clockMoved {
		return liveKeys
	}
	out := make([]mysqlLongTextKey, 0, len(liveKeys))
	for _, k := range liveKeys {
		if !k.hasDate {
			out = append(out, k)
		}
	}
	return out
}

func mysqlLongTextValueBytes(v any) ([]byte, bool) {
	switch x := v.(type) {
	case string:
		if len(x) >= mysqlLongTextIndexMinBytes {
			return []byte(x), true
		}
		return nil, false
	case []byte:
		if len(x) >= mysqlLongTextIndexMinBytes {
			return x, true
		}
		return nil, false
	}
	if raw, ok := extractRawBinaryBytes(v); ok && len(raw) >= mysqlLongTextIndexMinBytes {
		return raw, true
	}
	return nil, false
}

func mysqlStringContainCalendarDate(s string) bool {
	if len(s) < 10 {
		return false
	}
	for i := 0; i <= len(s)-10; i++ {
		if (s[i] != '1' && s[i] != '2') || (s[i] == '1' && s[i+1] != '9') || (s[i] == '2' && s[i+1] != '0') {
			continue
		}
		if s[i+2] < '0' || s[i+2] > '9' || s[i+3] < '0' || s[i+3] > '9' {
			continue
		}
		sep := s[i+4]
		if sep != '-' && sep != '/' {
			continue
		}
		if s[i+5] < '0' || s[i+5] > '1' || s[i+6] < '0' || s[i+6] > '9' {
			continue
		}
		month := (s[i+5]-'0')*10 + (s[i+6] - '0')
		if month < 1 || month > 12 {
			continue
		}
		if s[i+7] != sep {
			continue
		}
		if s[i+8] < '0' || s[i+8] > '3' || s[i+9] < '0' || s[i+9] > '9' {
			continue
		}
		day := (s[i+8]-'0')*10 + (s[i+9] - '0')
		if day < 1 || day > 31 {
			continue
		}
		if i > 0 && s[i-1] >= '0' && s[i-1] <= '9' {
			continue
		}
		if i+10 < len(s) && s[i+10] >= '0' && s[i+10] <= '9' {
			continue
		}
		return true
	}
	return false
}

func extractMySQLLongTextKeys(req mysql.Request, liveSQL string, liveStatementParams int) []mysqlLongTextKey {
	if req.Header == nil {
		return nil
	}
	switch req.Header.Type {
	case comQuery:
		if len(liveSQL) < mysqlLongTextIndexMinBytes+2 {
			return nil
		}
		shape := extractQueryShape(liveSQL)
		if shape == nil || !shape.ok || len(shape.literals) == 0 {
			return nil
		}
		var out []mysqlLongTextKey
		for k, lit := range shape.literals {
			if len(lit) >= mysqlLongTextIndexMinBytes {
				out = append(out, mysqlLongTextKey{
					slot:    k,
					n:       len(lit),
					sum:     mysqlSHA256String(lit),
					hasDate: mysqlStringContainCalendarDate(lit),
				})
			}
		}
		return out
	case comStmtExecute:
		ep, _ := req.Message.(*mysql.StmtExecutePacket)
		if ep == nil {
			return nil
		}
		params := executeOwnParameters(ep, liveStatementParams)
		if len(params) == 0 {
			return nil
		}
		var out []mysqlLongTextKey
		for k, p := range params {
			if s, isStr := p.Value.(string); isStr {
				if len(s) >= mysqlLongTextIndexMinBytes {
					out = append(out, mysqlLongTextKey{
						slot:    k,
						n:       len(s),
						sum:     mysqlSHA256String(s),
						hasDate: mysqlStringContainCalendarDate(s),
					})
				}
				continue
			}
			if raw, ok := mysqlLongTextValueBytes(p.Value); ok {
				out = append(out, mysqlLongTextKey{
					slot:    k,
					n:       len(raw),
					sum:     sha256.Sum256(raw),
					hasDate: mysqlBytesContainCalendarDate(raw),
				})
			}
		}
		return out
	}
	return nil
}

func extractMockMySQLLongTextKeys(m *models.Mock) []mysqlLongTextKey {
	if m == nil || len(m.Spec.MySQLRequests) == 0 {
		return nil
	}
	req := m.Spec.MySQLRequests[0]
	if req.Header == nil {
		return nil
	}
	switch req.Header.Type {
	case comQuery:
		qp, _ := req.Message.(*mysql.QueryPacket)
		if qp == nil || len(qp.Query) < mysqlLongTextIndexMinBytes+2 {
			return nil
		}
		return extractMySQLLongTextKeys(req, sqlStatementIdentity(qp.Query), -1)
	case comStmtExecute:
		return extractMySQLLongTextKeys(req, "", -1)
	}
	return nil
}

// mysqlMockLongTextMatchMask returns a bitmask of which entries in want match
// candidate m. When ignoreSlot is true (reordered columns), a candidate matches
// want[i] if any >=64-byte literal/parameter in m has the same length and hash.
func mysqlMockLongTextMatchMask(m *models.Mock, want []mysqlLongTextKey, ignoreSlot bool) uint64 {
	if m == nil || len(want) == 0 || len(m.Spec.MySQLRequests) == 0 {
		return 0
	}
	req := m.Spec.MySQLRequests[0]
	if req.Header == nil {
		return 0
	}
	limit := min(len(want), 64)
	var mask uint64
	switch req.Header.Type {
	case comQuery:
		qp, _ := req.Message.(*mysql.QueryPacket)
		if qp == nil || len(qp.Query) < mysqlLongTextIndexMinBytes+2 {
			return 0
		}
		shape := extractQueryShape(sqlStatementIdentity(qp.Query))
		if shape == nil || !shape.ok {
			return 0
		}
		if !ignoreSlot {
			for i := 0; i < limit; i++ {
				wk := want[i]
				if wk.slot < 0 || wk.slot >= len(shape.literals) {
					continue
				}
				lit := shape.literals[wk.slot]
				if len(lit) == wk.n && sha256.Sum256([]byte(lit)) == wk.sum {
					mask |= 1 << uint(i)
				}
			}
		} else {
			for _, lit := range shape.literals {
				if len(lit) < mysqlLongTextIndexMinBytes {
					continue
				}
				var sum [32]byte
				hashed := false
				for i := 0; i < limit; i++ {
					if mask&(1<<uint(i)) != 0 || len(lit) != want[i].n {
						continue
					}
					if !hashed {
						sum = sha256.Sum256([]byte(lit))
						hashed = true
					}
					if sum == want[i].sum {
						mask |= 1 << uint(i)
					}
				}
			}
		}
	case comStmtExecute:
		ep, _ := req.Message.(*mysql.StmtExecutePacket)
		if ep == nil {
			return 0
		}
		params := ep.Parameters
		if !ignoreSlot {
			for i := 0; i < limit; i++ {
				wk := want[i]
				if wk.slot < 0 || wk.slot >= len(params) {
					continue
				}
				if s, isStr := params[wk.slot].Value.(string); isStr {
					if len(s) == wk.n && mysqlSHA256String(s) == wk.sum {
						mask |= 1 << uint(i)
					}
					continue
				}
				if raw, ok := mysqlLongTextValueBytes(params[wk.slot].Value); ok && len(raw) == wk.n && sha256.Sum256(raw) == wk.sum {
					mask |= 1 << uint(i)
				}
			}
		} else {
			for _, p := range params {
				raw, ok := mysqlLongTextValueBytes(p.Value)
				if !ok {
					continue
				}
				var sum [32]byte
				hashed := false
				for i := 0; i < limit; i++ {
					if mask&(1<<uint(i)) != 0 || len(raw) != want[i].n {
						continue
					}
					if !hashed {
						sum = sha256.Sum256(raw)
						hashed = true
					}
					if sum == want[i].sum {
						mask |= 1 << uint(i)
					}
				}
			}
		}
	}
	return mask
}

func mysqlMockMatchesLongTextKeys(m *models.Mock, want []mysqlLongTextKey, ignoreSlot bool) bool {
	return mysqlMockLongTextMatchMask(m, want, ignoreSlot) != 0
}

// promoteMySQLLongTextCandsWithOpts stably moves candidates matching the most
// discriminating equal >=64-byte literal or parameter (skipping constant
// columns shared by >=50% of candidates and moved-clock dated values) ahead of
// other candidates so large pools (> maxUniqueFitCandidates) evaluate the right
// long-text recording before any step cap.
func promoteMySQLLongTextCandsWithOpts(
	cands []*models.Mock,
	req mysql.Request,
	liveSQL string,
	liveStatementParams int,
	baseOpts dynamicval.Options,
	ignoreSlot bool,
) []*models.Mock {
	if len(cands) <= 1 {
		return cands
	}
	liveKeys := filterMySQLLongTextKeysForClock(extractMySQLLongTextKeys(req, liveSQL, liveStatementParams), cands, baseOpts)
	if len(liveKeys) == 0 {
		return cands
	}
	limit := min(len(liveKeys), 64)
	masks := make([]uint64, len(cands))
	freq := make([]int, limit)
	anyMatch := false
	for idx, m := range cands {
		mask := mysqlMockLongTextMatchMask(m, liveKeys[:limit], ignoreSlot)
		masks[idx] = mask
		if mask == 0 {
			continue
		}
		anyMatch = true
		for bit := 0; bit < limit; bit++ {
			if mask&(1<<uint(bit)) != 0 {
				freq[bit]++
			}
		}
	}
	if !anyMatch {
		return cands
	}
	var discrimMask uint64
	bestBit := -1
	bestFreq := len(cands) + 1
	for bit := 0; bit < limit; bit++ {
		if freq[bit] == 0 {
			continue
		}
		if len(cands) > 8 && freq[bit]*2 >= len(cands) {
			continue
		}
		discrimMask |= 1 << uint(bit)
		if freq[bit] < bestFreq {
			bestFreq = freq[bit]
			bestBit = bit
		}
	}
	if bestBit < 0 {
		return cands
	}
	bestBitMask := uint64(1) << uint(bestBit)
	var tierBest []*models.Mock
	var tierOther []*models.Mock
	var rest []*models.Mock
	for idx, m := range cands {
		dm := masks[idx] & discrimMask
		switch {
		case dm&bestBitMask != 0:
			tierBest = append(tierBest, m)
		case dm != 0:
			tierOther = append(tierOther, m)
		default:
			rest = append(rest, m)
		}
	}
	if len(tierBest) == 0 && len(tierOther) == 0 {
		return cands
	}
	out := make([]*models.Mock, 0, len(cands))
	out = append(out, tierBest...)
	out = append(out, tierOther...)
	out = append(out, rest...)
	return out
}

// orderMySQLCandsByBoundTx stably orders candidates inside an open live
// transaction so recordings on the bound recorded connection at or after bound
// come first, followed by other recordings on that same recorded connection,
// followed by all remaining candidates in their existing order. It is strictly
// an ordering preference and never drops or refuses any candidate.
func orderMySQLCandsByBoundTx(cands []*models.Mock, bound *models.Mock) []*models.Mock {
	if bound == nil || len(cands) <= 1 {
		return cands
	}
	boundConn := bound.Spec.Metadata["connID"]
	if boundConn == "" {
		return cands
	}
	var onTx, sameConn, other []*models.Mock
	for _, m := range cands {
		if m == nil {
			continue
		}
		if onBound(bound, m) {
			onTx = append(onTx, m)
		} else if m.Spec.Metadata["connID"] == boundConn {
			sameConn = append(sameConn, m)
		} else {
			other = append(other, m)
		}
	}
	if len(onTx) == 0 && len(sameConn) == 0 {
		return cands
	}
	out := make([]*models.Mock, 0, len(cands))
	out = append(out, onTx...)
	out = append(out, sameConn...)
	out = append(out, other...)
	return out
}

func isMySQLUUIDString(s string) bool {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return false
	}
	for i := 0; i < 36; i++ {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		b := s[i]
		if (b < '0' || b > '9') && (b < 'a' || b > 'f') && (b < 'A' || b > 'F') {
			return false
		}
	}
	return true
}

func isMySQLDateSpanDelim(b byte) bool {
	switch b {
	case ':', '_', '-', '/', '.', '|', '#', '@', '=', ',':
		return true
	}
	return false
}

// findMySQLDelimitedEmbeddedDateSpans returns calendar-date (YYYY-MM-DD,
// YYYY/MM/DD, YYYYMMDD) spans embedded inside a delimited text key such as
// "visits:2026-12-24", "stats:20261224", or "visits:user-7:2026-12-24".
// Whole calendar dates/timestamps, UUIDs, JSON payloads, and non-delimited
// substrings return nil.
func findMySQLDelimitedEmbeddedDateSpans(s string) []mysqlDateSpan {
	if len(s) < 9 || len(s) > 128 || isMySQLUUIDString(s) {
		return nil
	}
	if isMySQLWholeCalendarValue(s) || parseMySQLDateInstant(s).hasInstant {
		return nil
	}
	raw := findMySQLEmbeddedDateSpans(s)
	if len(raw) == 0 {
		return nil
	}
	var out []mysqlDateSpan
	for _, sp := range raw {
		spanLen := sp.end - sp.start
		if spanLen != 8 && spanLen != 10 {
			continue
		}
		if sp.start == 0 && sp.end == len(s) {
			continue
		}
		if sp.start > 0 && !isMySQLDateSpanDelim(s[sp.start-1]) {
			continue
		}
		if sp.end < len(s) && !isMySQLDateSpanDelim(s[sp.end]) {
			continue
		}
		if _, ok := parseMySQLCalendarDate(s[sp.start:sp.end]); !ok {
			continue
		}
		out = append(out, sp)
	}
	return out
}

func mysqlEmbeddedDatesSameClockDistance(rec, live string, opts dynamicval.Options) bool {
	spR := findMySQLDelimitedEmbeddedDateSpans(rec)
	if len(spR) == 0 {
		return false
	}
	spL := findMySQLDelimitedEmbeddedDateSpans(live)
	if len(spR) != len(spL) {
		return false
	}
	prevR, prevL := 0, 0
	anyClockDiff := false
	for k := range spR {
		if rec[prevR:spR[k].start] != live[prevL:spL[k].start] {
			return false
		}
		rSpan := rec[spR[k].start:spR[k].end]
		lSpan := live[spL[k].start:spL[k].end]
		if len(rSpan) != len(lSpan) {
			return false
		}
		if rSpan != lSpan {
			if opts.IsKnownDate != nil && opts.IsKnownDate(lSpan) {
				return false
			}
			if !mysqlPlainDateSameClockDistance(rSpan, lSpan, opts) {
				return false
			}
			anyClockDiff = true
		}
		prevR, prevL = spR[k].end, spL[k].end
	}
	if rec[prevR:] != live[prevL:] {
		return false
	}
	return anyClockDiff
}

func mysqlValueCalendarDayKey(val string) (string, bool) {
	s := strings.TrimSpace(strings.TrimSuffix(unquoteSQLLiteral(val), "%"))
	if len(s) < 8 || len(s) > 128 {
		return "", false
	}
	if d, hasHour, ok := dynamicval.ParseExtraDateForm(s); ok {
		if hasHour {
			return d.Format("2006-01-02T15"), true
		}
		return d.Format("2006-01-02"), true
	}
	if d, ok := parseMySQLCalendarDate(s); ok {
		return d.Format("2006-01-02"), true
	}
	if p := parseMySQLDateInstant(s); p.hasInstant {
		if p.dayKey != "" {
			return p.dayKey, true
		}
		return time.Unix(p.unixSec, 0).UTC().Format("2006-01-02"), true
	}
	if spans := findMySQLDelimitedEmbeddedDateSpans(s); len(spans) > 0 {
		var b strings.Builder
		for i, sp := range spans {
			d, ok := parseMySQLCalendarDate(s[sp.start:sp.end])
			if !ok {
				return "", false
			}
			if i > 0 {
				b.WriteByte('|')
			}
			b.WriteString(d.Format("2006-01-02"))
		}
		return b.String(), true
	}
	return "", false
}

func mysqlDateSlotParamText(v any) (string, bool) {
	if b, ok := v.([]byte); ok {
		return string(b), true
	}
	return rawMySQLParamScalarText(v)
}

func mysqlQueryDateSlotKey(sql string) (string, bool) {
	if sql == "" {
		return "", false
	}
	shape := extractQueryShape(sql)
	if shape == nil || !shape.ok || len(shape.literals) == 0 {
		return "", false
	}
	var b strings.Builder
	for k, lit := range shape.literals {
		dk, ok := mysqlValueCalendarDayKey(lit)
		if !ok {
			continue
		}
		b.WriteString(strconv.Itoa(k))
		b.WriteByte('=')
		b.WriteString(dk)
		b.WriteByte(';')
	}
	if b.Len() == 0 {
		return "", false
	}
	return b.String(), true
}

func mysqlExecDateSlotKey(ep *mysql.StmtExecutePacket) (string, bool) {
	if ep == nil {
		return "", false
	}
	params := executeOwnParameters(ep, -1)
	if len(params) == 0 {
		return "", false
	}
	var b strings.Builder
	for k, p := range params {
		s, ok := mysqlDateSlotParamText(p.Value)
		if !ok {
			continue
		}
		dk, ok := mysqlValueCalendarDayKey(s)
		if !ok {
			continue
		}
		b.WriteString(strconv.Itoa(k))
		b.WriteByte('=')
		b.WriteString(dk)
		b.WriteByte(';')
	}
	if b.Len() == 0 {
		return "", false
	}
	return b.String(), true
}

// mysqlLiveDateSlotKey returns a canonical per-slot calendar-day fingerprint
// for a live COM_QUERY or COM_STMT_EXECUTE request, covering whole dates,
// timestamps, and delimited embedded dates. It returns ("", false) when the
// request carries no calendar date.
func mysqlLiveDateSlotKey(req mysql.Request, liveSQL string) (string, bool) {
	if req.Header == nil {
		return "", false
	}
	switch req.Header.Type {
	case comQuery:
		if liveSQL == "" {
			if qp, _ := req.Message.(*mysql.QueryPacket); qp != nil {
				liveSQL = sqlStatementIdentity(qp.Query)
			}
		}
		return mysqlQueryDateSlotKey(liveSQL)
	case comStmtExecute:
		ep, _ := req.Message.(*mysql.StmtExecutePacket)
		return mysqlExecDateSlotKey(ep)
	}
	return "", false
}

// mysqlMockRecordedDateSlotKey returns the canonical per-slot calendar-day
// fingerprint from the mock's own recorded request as a fallback when no
// live-served date key was cached in mysqlLiveAnsweredState.
func mysqlMockRecordedDateSlotKey(m *models.Mock) (string, bool) {
	if m == nil || len(m.Spec.MySQLRequests) == 0 {
		return "", false
	}
	for i := range m.Spec.MySQLRequests {
		switch msg := m.Spec.MySQLRequests[i].Message.(type) {
		case *mysql.QueryPacket:
			if msg != nil && msg.Query != "" {
				return mysqlQueryDateSlotKey(sqlStatementIdentity(msg.Query))
			}
		case *mysql.StmtExecutePacket:
			if msg != nil {
				return mysqlExecDateSlotKey(msg)
			}
		}
	}
	return "", false
}

// mysqlCanUseCrossZoneClockHelper prevents bare 1-2 digit numbers (e.g.
// amount=14 -> 19) from matching as cross-zone bare hours unless the column
// name is a clock/hour/minute/slot field.
func mysqlCanUseCrossZoneClockHelper(rec, live, fieldName string) bool {
	if isMySQLPlainNumber(rec) && isMySQLPlainNumber(live) && len(rec) <= 2 && len(live) <= 2 {
		return isMySQLClockUnitFieldName(fieldName)
	}
	return true
}

func isMySQLClockUnitFieldName(fieldName string) bool {
	if fieldName == "" {
		return false
	}
	f := strings.ToLower(strings.TrimSpace(fieldName))
	if f == "h" || f == "hr" || f == "m" || f == "min" {
		return true
	}
	for _, kw := range []string{"hour", "minute", "slot", "bucket", "time", "clock", "tz"} {
		if strings.Contains(f, kw) {
			return true
		}
	}
	return false
}

func mysqlLooksLikeDateHourOrMinute(s string) bool {
	// HH:MM (5 chars)
	if len(s) == 5 && s[2] == ':' && s[0] >= '0' && s[0] <= '2' && s[1] >= '0' && s[1] <= '9' && s[3] >= '0' && s[3] <= '5' && s[4] >= '0' && s[4] <= '9' {
		return true
	}
	// YYYY-MM-DDTHH, YYYY-MM-DD HH, YYYY-MM-DDTHH:MM, YYYY-MM-DD HH:MM, YYYYMMDDHH
	if len(s) == 13 && (s[4] == '-' || s[4] == '/') && s[7] == s[4] && (s[10] == 'T' || s[10] == ' ' || s[10] == '_' || s[10] == '-') {
		if _, ok := parseMySQLCalendarDate(s[:10]); ok && s[11] >= '0' && s[11] <= '2' && s[12] >= '0' && s[12] <= '9' {
			return true
		}
	}
	if len(s) == 16 && (s[4] == '-' || s[4] == '/') && s[7] == s[4] && (s[10] == 'T' || s[10] == ' ') && s[13] == ':' {
		if _, ok := parseMySQLCalendarDate(s[:10]); ok {
			return true
		}
	}
	if len(s) == 10 {
		allDig := true
		for i := 0; i < 10; i++ {
			if s[i] < '0' || s[i] > '9' {
				allDig = false
				break
			}
		}
		if allDig {
			if _, ok := parseMySQLCalendarDate(s[:8]); ok {
				return true
			}
		}
	}
	return false
}

func parseMySQLYearMonthToken(val string) (year, month int, sep byte, ok bool) {
	s := strings.TrimSuffix(val, "%")
	if len(s) == 8 && s[7] == '*' {
		s = s[:7]
	}
	return dynamicval.ParseYearMonthToken(s)
}

func mysqlStringContainsYearMonth(s string) bool {
	if _, _, _, ok := parseMySQLYearMonthToken(s); ok {
		return true
	}
	n := len(s)
	if n == 6 {
		if y := int(s[0]-'0')*1000 + int(s[1]-'0')*100 + int(s[2]-'0')*10 + int(s[3]-'0'); s[0] >= '1' && s[0] <= '2' && y >= 1970 && y <= 2100 && s[4] >= '0' && s[4] <= '1' && s[5] >= '0' && s[5] <= '9' {
			mo := int(s[4]-'0')*10 + int(s[5]-'0')
			if mo >= 1 && mo <= 12 {
				return true
			}
		}
		return false
	}
	if n < 7 || n > 256 {
		return false
	}
	for i := 0; i <= n-7; i++ {
		if (s[i] != '1' && s[i] != '2') || (s[i] == '1' && s[i+1] != '9') || (s[i] == '2' && s[i+1] != '0') {
			continue
		}
		if i > 0 && s[i-1] >= '0' && s[i-1] <= '9' {
			continue
		}
		sep := s[i+4]
		if sep != '-' && sep != '/' && sep != '.' && sep != '_' {
			continue
		}
		if _, _, _, ok := dynamicval.ParseYearMonthToken(s[i : i+7]); !ok {
			continue
		}
		if i+7 < n && s[i+7] >= '0' && s[i+7] <= '9' {
			continue
		}
		// Never mistake a full YYYY-MM-DD date for a year-month token.
		if i+9 < n && s[i+7] == sep && s[i+8] >= '0' && s[i+8] <= '9' && s[i+9] >= '0' && s[i+9] <= '9' {
			continue
		}
		return true
	}
	return false
}

func mysqlCanUseYearMonthClockHelper(rec, live string, recAt, now time.Time) bool {
	if !dynamicval.ClockMonthMoved(recAt, now) {
		return false
	}
	return mysqlStringContainsYearMonth(rec) && mysqlStringContainsYearMonth(live)
}

func mysqlValueLooksLikeClockDateOrTime(val string) bool {
	s := strings.TrimSuffix(unquoteSQLLiteral(val), "%")
	if len(s) < 5 || len(s) > 128 {
		return false
	}
	if _, _, ok := dynamicval.ParseExtraDateForm(s); ok {
		return true
	}
	if mysqlLooksLikeDateHourOrMinute(s) {
		return true
	}
	if _, _, _, ok := parseMySQLYearMonthToken(s); ok {
		return true
	}
	if len(s) < 8 {
		return false
	}
	if _, ok := parseMySQLCalendarDate(s); ok {
		return true
	}
	if _, _, _, ok := parseMySQLTimeOfDay(s); ok {
		return true
	}
	if parseMySQLDateInstant(s).hasInstant {
		return true
	}
	return len(findMySQLDelimitedEmbeddedDateSpans(s)) > 0
}

func mysqlReqHasClockDateOrTime(req mysql.Request, liveSQL string) bool {
	if req.Header == nil || liveSQL == "" {
		return false
	}
	switch req.Header.Type {
	case comQuery:
		liveShape := extractQueryShape(liveSQL)
		if liveShape == nil || !liveShape.ok {
			return false
		}
		for _, lit := range liveShape.literals {
			if mysqlValueLooksLikeClockDateOrTime(lit) {
				return true
			}
		}
	case comStmtExecute:
		actExec, _ := req.Message.(*mysql.StmtExecutePacket)
		if actExec == nil {
			return false
		}
		for _, p := range executeOwnParameters(actExec, -1) {
			if s, ok := mysqlDateSlotParamText(p.Value); ok && mysqlValueLooksLikeClockDateOrTime(s) {
				return true
			}
		}
	}
	return false
}

func mysqlValueOrEmbeddedDateKnown(opts dynamicval.Options, val string) bool {
	if opts.IsKnownValue == nil && opts.IsKnownDate == nil && opts.WasAnsweredBefore == nil {
		return false
	}
	check := func(s string) bool {
		if s == "" {
			return false
		}
		if opts.IsKnownValue != nil && opts.IsKnownValue(s) {
			return true
		}
		if opts.IsKnownDate != nil && opts.IsKnownDate(s) {
			return true
		}
		if opts.WasAnsweredBefore != nil && !opts.RecordedAt.IsZero() && opts.WasAnsweredBefore(s, opts.RecordedAt) {
			return true
		}
		return false
	}
	if check(val) {
		return true
	}
	for _, sp := range findMySQLEmbeddedDateSpans(strings.TrimSuffix(val, "%")) {
		sub := val[sp.start:sp.end]
		if check(sub) {
			return true
		}
		if len(sub) == 8 {
			if check(sub[0:4] + "-" + sub[4:6] + "-" + sub[6:8]) {
				return true
			}
		} else if len(sub) == 10 && (sub[4] == '-' || sub[4] == '/') && (sub[7] == '-' || sub[7] == '/') {
			if check(sub[0:4] + sub[5:7] + sub[8:10]) {
				return true
			}
		}
	}
	return false
}

func mysqlLiveValueKnownFromInbound(mockDb integrations.MockMemDb, baseOpts dynamicval.Options, val string) bool {
	if baseOpts.HasInboundDay != nil && dynamicval.HasInboundLiveDate(val, baseOpts) {
		return true
	}
	var loc *time.Location
	if !baseOpts.Now.IsZero() {
		loc = baseOpts.Now.Location()
	}
	spellings := mysqlDateInstantSpellings(val, loc)
	checkInbound := func(s string) bool {
		if s == "" {
			return false
		}
		if mockDb != nil {
			if inbound, unread := integrations.InboundOriginOf(mockDb); !unread && inbound != nil && inbound.Contains(s) {
				return true
			}
		}
		return baseOpts.IsKnownDate != nil && baseOpts.IsKnownDate(s)
	}
	for _, sp := range spellings {
		if checkInbound(sp) {
			return true
		}
	}
	trimmed := strings.TrimSuffix(val, "%")
	for _, sp := range findMySQLEmbeddedDateSpans(trimmed) {
		sub := trimmed[sp.start:sp.end]
		if checkInbound(sub) {
			return true
		}
		if len(sub) == 8 && checkInbound(sub[0:4]+"-"+sub[4:6]+"-"+sub[6:8]) {
			return true
		}
		if len(sub) == 10 && (sub[4] == '-' || sub[4] == '/') && (sub[7] == '-' || sub[7] == '/') && checkInbound(sub[0:4]+sub[5:7]+sub[8:10]) {
			return true
		}
	}
	if spans := findMySQLDelimitedEmbeddedDateSpans(trimmed); len(spans) > 0 {
		s := strings.TrimSuffix(val, "%")
		allKnown := true
		for _, sp := range spans {
			if !mysqlLiveValueKnownFromInbound(mockDb, baseOpts, s[sp.start:sp.end]) {
				allKnown = false
				break
			}
		}
		if allKnown {
			return true
		}
	}
	return false
}

func mysqlEqualValueAtDifferentClockDistance(val string, recAt, now time.Time) bool {
	if recAt.IsZero() || now.IsZero() {
		return false
	}
	s := strings.TrimSuffix(unquoteSQLLiteral(val), "%")
	_, recOff := recAt.Zone()
	_, nowOff := now.Zone()
	if _, _, _, ok := parseMySQLTimeOfDay(s); ok {
		d := now.Sub(recAt)
		if d < 0 {
			d = -d
		}
		return d > 10*time.Second || recOff != nowOff
	}
	if mysqlLooksLikeDateHourOrMinute(s) {
		d := now.Sub(recAt)
		if d < 0 {
			d = -d
		}
		return d > 10*time.Second || recOff != nowOff
	}
	if _, _, _, ok := parseMySQLYearMonthToken(s); ok {
		return dynamicval.ClockMonthMoved(recAt, now)
	}
	_, isPlain := parseMySQLCalendarDate(s)
	if !isPlain {
		if _, hasHour, ok := dynamicval.ParseExtraDateForm(s); ok {
			if hasHour {
				d := now.Sub(recAt)
				if d < 0 {
					d = -d
				}
				return d > 10*time.Second || recOff != nowOff
			}
			isPlain = true
		}
	}
	if !isPlain {
		if p := parseMySQLDateInstant(s); p.hasInstant && p.isDayOrMidnight {
			isPlain = true
		} else if p.hasInstant {
			d := now.Sub(recAt)
			if d < 0 {
				d = -d
			}
			return d > 10*time.Second || recOff != nowOff
		}
	}
	if !isPlain && len(findMySQLDelimitedEmbeddedDateSpans(s)) > 0 {
		isPlain = true
	}
	if isPlain {
		if recAt.UTC().Format("2006-01-02") != now.UTC().Format("2006-01-02") {
			return true
		}
		if recOff != nowOff && recAt.Format("2006-01-02") != now.Format("2006-01-02") {
			return true
		}
		if loc := now.Location(); loc != nil && loc != time.UTC {
			if recAt.In(loc).Format("2006-01-02") != now.In(loc).Format("2006-01-02") {
				return true
			}
		}
		if loc := recAt.Location(); loc != nil && loc != time.UTC {
			if recAt.In(loc).Format("2006-01-02") != now.In(loc).Format("2006-01-02") {
				return true
			}
		}
		return false
	}
	return false
}

func mysqlEqualMockNeedsClockCheck(
	mockDb integrations.MockMemDb,
	req mysql.Request,
	liveSQL string,
	eqMock *models.Mock,
) bool {
	if eqMock == nil || eqMock.Spec.ReqTimestampMock.IsZero() || liveSQL == "" || req.Header == nil {
		return false
	}
	if !mysqlReqHasClockDateOrTime(req, liveSQL) {
		return false
	}
	baseOpts := newMySQLDynamicValBaseOpts(nil, mockDb)
	if baseOpts.IndexIncomplete {
		return false
	}
	if mockDb != nil {
		if _, unread := integrations.InboundOriginOf(mockDb); unread {
			return false
		}
	}
	now := baseOpts.Now
	if now.IsZero() {
		return false
	}
	recAt := eqMock.Spec.ReqTimestampMock
	switch req.Header.Type {
	case comQuery:
		liveShape := extractQueryShape(liveSQL)
		if liveShape == nil || !liveShape.ok {
			return false
		}
		var recShape *queryShape
		for j := range eqMock.Spec.MySQLRequests {
			if qp, ok := eqMock.Spec.MySQLRequests[j].Message.(*mysql.QueryPacket); ok && qp != nil && qp.Query != "" {
				recShape = extractQueryShape(sqlStatementIdentity(qp.Query))
				break
			}
		}
		if recShape == nil || !recShape.ok || len(recShape.literals) != len(liveShape.literals) {
			return false
		}
		eqOpts := baseOpts
		eqOpts.RecordedAt = recAt
		for k, lit := range liveShape.literals {
			if recShape.literals[k] == lit &&
				mysqlValueLooksLikeClockDateOrTime(lit) &&
				!mysqlLiveValueKnownFromInbound(mockDb, eqOpts, lit) &&
				mysqlEqualValueAtDifferentClockDistance(lit, recAt, now) {
				return true
			}
		}
	case comStmtExecute:
		actExec, _ := req.Message.(*mysql.StmtExecutePacket)
		if actExec == nil {
			return false
		}
		liveParams := executeOwnParameters(actExec, -1)
		var expExec *mysql.StmtExecutePacket
		for j := range eqMock.Spec.MySQLRequests {
			if ep, ok := eqMock.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); ok && ep != nil {
				expExec = ep
				break
			}
		}
		if expExec == nil {
			return false
		}
		recParams := expExec.Parameters[:recordedAttributesFrom(expExec, actExec, true, len(liveParams))]
		if len(recParams) != len(liveParams) {
			return false
		}
		eqOpts := baseOpts
		eqOpts.RecordedAt = recAt
		for k, p := range liveParams {
			ls, lOK := rawMySQLParamScalarText(p.Value)
			rs, rOK := rawMySQLParamScalarText(recParams[k].Value)
			if lOK && rOK && rs == ls &&
				mysqlValueLooksLikeClockDateOrTime(ls) &&
				!mysqlLiveValueKnownFromInbound(mockDb, eqOpts, ls) &&
				mysqlEqualValueAtDifferentClockDistance(ls, recAt, now) {
				return true
			}
		}
	}
	return false
}

// preferMySQLClockDistanceOverEqual checks whether an exact-match recording
// eqMock stands at a different distance from the clock than live req (e.g.
// yesterday's live date literally equals today's recorded date one day later)
// while another eligible recording in the same ownership tier stands at the
// exact same clock distance. Live values known from the open test's inbound
// request always keep eqMock without consulting the clock.
func preferMySQLClockDistanceOverEqual(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	cands []*models.Mock,
	testsOwn func(*models.Mock) bool,
	liveSQL string,
	req mysql.Request,
	eqMock *models.Mock,
	stmtSQL func(*mysql.PacketBundle, string, uint32) (string, error),
	skipCand func(*models.Mock) bool,
	probed bool,
) *models.Mock {
	if eqMock == nil || len(cands) == 0 || !mysqlEqualMockNeedsClockCheck(mockDb, req, liveSQL, eqMock) {
		return nil
	}
	baseOpts := newMySQLDynamicValBaseOpts(nil, mockDb)
	baseOpts.AppZone = mysqlAppZoneOf(ctx)
	if baseOpts.Now.IsZero() || baseOpts.IndexIncomplete {
		return nil
	}
	if mockDb != nil {
		if _, unread := integrations.InboundOriginOf(mockDb); unread {
			return nil
		}
	}
	eqOwn := testsOwn != nil && testsOwn(eqMock)
	fnames := extractSQLValueFieldNames(liveSQL)
	var liveShape *queryShape
	var actQuery *mysql.QueryPacket
	var actExec *mysql.StmtExecutePacket
	var liveParams []mysql.Parameter
	reqType := req.Header.Type
	switch reqType {
	case comQuery:
		actQuery, _ = req.Message.(*mysql.QueryPacket)
		if actQuery == nil {
			return nil
		}
		liveShape = extractQueryShape(liveSQL)
		if liveShape == nil || !liveShape.ok || len(liveShape.literals) == 0 {
			return nil
		}
	case comStmtExecute:
		actExec, _ = req.Message.(*mysql.StmtExecutePacket)
		if actExec == nil {
			return nil
		}
		liveParams = executeOwnParameters(actExec, -1)
		if len(liveParams) == 0 {
			return nil
		}
	default:
		return nil
	}

	eqServed := isMySQLMockServedInReplay(mockDb, eqMock.Name) || isMySQLOutsideChangedUsed(mockDb, eqMock.Name)
	passedEq := false
	var firstUnservedPeriodAlt *models.Mock
	var firstUnservedPeriodAltPin *dynamicval.ClockZonePin
	var firstServedAlt *models.Mock
	var firstServedAltPin *dynamicval.ClockZonePin
	liveIsWrite := liveSQL != "" && !sqlIsReadOnly(liveSQL)

	for i, m := range cands {
		if i&0xff == 0 && ctx != nil && ctx.Err() != nil {
			return nil
		}
		if m == nil {
			continue
		}
		if m == eqMock {
			passedEq = true
			continue
		}
		if m.Kind != models.MySQL || len(m.Spec.MySQLRequests) == 0 || len(m.Spec.MySQLResponses) == 0 {
			continue
		}
		if skipCand != nil && skipCand(m) {
			continue
		}
		if testsOwn != nil && testsOwn(m) != eqOwn {
			continue
		}
		if liveIsWrite && !mysqlChangedWriteAllowedBySharedGuard(mockDb, m, true) {
			continue
		}
		if m.Spec.ReqTimestampMock.IsZero() {
			continue
		}
		candOpts := baseOpts
		candOpts.RecordedAt = m.Spec.ReqTimestampMock
		candOpts.ClockZonePin = baseOpts.ClockZonePin.Clone()
		matchedAlt := false
		exactAlt := true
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
			allOK, anyDiff := true, false
			for k := range liveShape.literals {
				if recShape.literals[k] == liveShape.literals[k] {
					continue
				}
				anyDiff = true
				cOpts := candOpts
				if mysqlLiveValueKnownFromInbound(mockDb, cOpts, liveShape.literals[k]) {
					allOK = false
					break
				}
				if k < len(fnames.litCols) {
					cOpts.FieldName = fnames.litCols[k]
				}
				cOpts.ClockZonePinReadOnly = k >= len(fnames.litWriteCol) || !fnames.litWriteCol[k]
				if passedEq && !eqServed {
					allOK = false
					break
				}
				if !mysqlNearClockExactDistance(recShape.literals[k], liveShape.literals[k], cOpts) {
					if mysqlIsSamePeriodStartDate(recShape.literals[k], liveShape.literals[k], cOpts.RecordedAt, baseOpts.Now) {
						exactAlt = false
						continue
					}
					candErr, stepOK := mysqlRoundedSlotOffsetWithinStep(recShape.literals[k], liveShape.literals[k], cOpts)
					eqErr := baseOpts.Now.Sub(eqMock.Spec.ReqTimestampMock)
					if eqErr < 0 {
						eqErr = -eqErr
					}
					if !stepOK || eqMock.Spec.ReqTimestampMock.IsZero() || candErr >= eqErr {
						allOK = false
						break
					}
				}
			}
			matchedAlt = allOK && anyDiff
		case comStmtExecute:
			var expExec *mysql.StmtExecutePacket
			var expBundle *mysql.PacketBundle
			recSQL := ""
			if gate != nil {
				recSQL = gate.queries[m]
			}
			for j := range m.Spec.MySQLRequests {
				if ep, ok := m.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); ok && ep != nil {
					expExec = ep
					expBundle = &m.Spec.MySQLRequests[j].PacketBundle
					if recSQL == "" {
						if stored := m.Spec.MySQLRequests[j].StoredQuery(); stored != "" {
							recSQL = sqlStatementIdentity(stored)
						}
					}
					break
				}
			}
			if expExec == nil {
				continue
			}
			if recSQL == "" && stmtSQL != nil && expBundle != nil {
				if resolved, err := stmtSQL(expBundle, m.Spec.Metadata["connID"], expExec.StatementID); err == nil && resolved != "" {
					recSQL = resolved
				}
			}
			if recSQL == "" || !strings.EqualFold(recSQL, liveSQL) {
				continue
			}
			recParams := expExec.Parameters[:recordedAttributesFrom(expExec, actExec, true, len(liveParams))]
			if len(recParams) != len(liveParams) {
				continue
			}
			checkTypes := typesSentByBoth(expExec, actExec)
			allOK, anyDiff := true, false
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
				cOpts := candOpts
				if !rOK || !lOK || mysqlLiveValueKnownFromInbound(mockDb, cOpts, ls) {
					allOK = false
					break
				}
				if k < len(fnames.paramCols) {
					cOpts.FieldName = fnames.paramCols[k]
				}
				cOpts.ClockZonePinReadOnly = k >= len(fnames.paramWriteCol) || !fnames.paramWriteCol[k]
				if passedEq && !eqServed {
					allOK = false
					break
				}
				if !mysqlNearClockExactDistance(rs, ls, cOpts) {
					if mysqlIsSamePeriodStartDate(rs, ls, cOpts.RecordedAt, baseOpts.Now) {
						exactAlt = false
						continue
					}
					candErr, stepOK := mysqlRoundedSlotOffsetWithinStep(rs, ls, cOpts)
					eqErr := baseOpts.Now.Sub(eqMock.Spec.ReqTimestampMock)
					if eqErr < 0 {
						eqErr = -eqErr
					}
					if !stepOK || eqMock.Spec.ReqTimestampMock.IsZero() || candErr >= eqErr {
						allOK = false
						break
					}
				}
			}
			matchedAlt = allOK && anyDiff
		}
		if !matchedAlt {
			continue
		}
		candUsed := isMySQLMockServedInReplay(mockDb, m.Name)
		if !mysqlIsInOpenTest(mockDb) || (testsOwn != nil && !testsOwn(m)) {
			candUsed = isMySQLOutsideUsedByEitherLedger(mockDb, m.Name)
		}
		if !candUsed {
			if exactAlt {
				if !probed {
					baseOpts.ClockZonePin.CommitFrom(candOpts.ClockZonePin)
					noticeMySQLClockDistanceOnce(logger, mockDb, sqlLogShape(liveSQL))
				}
				return m
			}
			if firstUnservedPeriodAlt == nil {
				firstUnservedPeriodAlt = m
				firstUnservedPeriodAltPin = candOpts.ClockZonePin
			}
			continue
		}
		if !passedEq && eqServed && (firstServedAlt == nil || !m.Spec.ReqTimestampMock.Before(firstServedAlt.Spec.ReqTimestampMock)) {
			firstServedAlt = m
			firstServedAltPin = candOpts.ClockZonePin
		}
	}
	if firstUnservedPeriodAlt != nil {
		if !probed {
			baseOpts.ClockZonePin.CommitFrom(firstUnservedPeriodAltPin)
			noticeMySQLClockDistanceOnce(logger, mockDb, sqlLogShape(liveSQL))
		}
		return firstUnservedPeriodAlt
	}
	if !eqServed {
		return nil
	}
	if firstServedAlt != nil {
		if !probed {
			baseOpts.ClockZonePin.CommitFrom(firstServedAltPin)
			noticeMySQLClockDistanceOnce(logger, mockDb, sqlLogShape(liveSQL))
		}
		return firstServedAlt
	}
	return nil
}

// pickMySQLClockDistanceMockProbed selects the first unused own recording whose
// differing literals/parameters ALL satisfy strict clock-distance matching
// without running generic Unclear matching.
func pickMySQLClockDistanceMockProbed(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	cands []*models.Mock,
	testsOwn func(*models.Mock) bool,
	liveSQL string,
	req mysql.Request,
	reordered bool,
	probed bool,
) *models.Mock {
	return pickMySQLClockDistanceMockWithOutsideProbed(ctx, mockDb, gate, cands, testsOwn, liveSQL, req, reordered, false, probed)
}

func pickMySQLClockDistanceMockWithOutside(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	cands []*models.Mock,
	testsOwn func(*models.Mock) bool,
	liveSQL string,
	req mysql.Request,
	reordered bool,
	allowOutside bool,
) *models.Mock {
	return pickMySQLClockDistanceMockWithOutsideProbed(ctx, mockDb, gate, cands, testsOwn, liveSQL, req, reordered, allowOutside, false)
}

func pickMySQLClockDistanceMockWithOutsideProbed(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	cands []*models.Mock,
	testsOwn func(*models.Mock) bool,
	liveSQL string,
	req mysql.Request,
	reordered bool,
	allowOutside bool,
	probed bool,
) *models.Mock {
	return pickMySQLClockDistanceMockWithOutsideCore(ctx, mockDb, gate, cands, testsOwn, liveSQL, req, reordered, allowOutside, probed, false)
}

func pickMySQLSpentOwnClockWithNoise(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	cands []*models.Mock,
	liveSQL string,
	req mysql.Request,
) *models.Mock {
	return pickMySQLClockDistanceMockWithOutsideCore(ctx, mockDb, nil, cands, nil, liveSQL, req, false, false, false, true)
}

func pickMySQLClockDistanceMockWithOutsideCore(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	cands []*models.Mock,
	testsOwn func(*models.Mock) bool,
	liveSQL string,
	req mysql.Request,
	reordered bool,
	allowOutside bool,
	probed bool,
	allowNoiseSlots bool,
) *models.Mock {
	if len(cands) == 0 || liveSQL == "" || req.Header == nil || isMySQLLearnRound(ctx) || integrations.MockReplaySession(mockDb) {
		return nil
	}
	// Fast exit before newMySQLDynamicValBaseOpts (which triggers a set-wide
	// origin-index build on disk): when every live literal or parameter is a
	// plain non-date integer outside calendar-unit columns, no candidate can
	// match by clock distance or period boundary.
	if !reordered && !allowNoiseSlots {
		allNonClockPlainInt := false
		switch req.Header.Type {
		case comQuery:
			if ls := extractQueryShape(liveSQL); ls != nil && ls.ok && len(ls.literals) > 0 {
				allNonClockPlainInt = true
				for k := range ls.literals {
					lv := unquoteSQLLiteral(ls.literals[k])
					if !isMySQLPlainNonDateInt(lv) || mysqlPlainIntSlotMayBeCalendarUnit(liveSQL, false, k, lv, lv) {
						allNonClockPlainInt = false
						break
					}
				}
			}
		case comStmtExecute:
			if ae, ok := req.Message.(*mysql.StmtExecutePacket); ok && ae != nil {
				lps := executeOwnParameters(ae, -1)
				if len(lps) > 0 {
					allNonClockPlainInt = true
					for k := range lps {
						lv, lOK := rawMySQLParamScalarText(lps[k].Value)
						if !lOK || !isMySQLPlainNonDateInt(lv) || mysqlPlainIntSlotMayBeCalendarUnit(liveSQL, true, k, lv, lv) {
							allNonClockPlainInt = false
							break
						}
					}
				}
			}
		}
		if allNonClockPlainInt {
			return nil
		}
	}
	dryProbe := probed || isProbeMockDb(mockDb)
	baseOpts := newMySQLDynamicValBaseOpts(nil, mockDb)
	baseOpts.AppZone = mysqlAppZoneOf(ctx)
	if baseOpts.MockReplay || baseOpts.Now.IsZero() || baseOpts.IndexIncomplete {
		return nil
	}
	if mockDb != nil {
		if _, unread := integrations.InboundOriginOf(mockDb); unread {
			return nil
		}
	}
	isWrite := liveSQL != "" && !sqlIsReadOnly(liveSQL)
	if isWrite && mysqlHasSpentOwnClockWrite(mockDb, gate, req, liveSQL, baseOpts, allowOutside || integrations.IsOutsideTest(mockDb)) {
		return nil
	}
	if isWrite && !integrations.IsOutsideTest(mockDb) && len(cands) >= 5 {
		if liveVals, ok := extractMySQLLiveSlotScalars(req, liveSQL, -1); ok {
			if rec0Vals, rOK := extractMySQLMockSlotScalars(cands[0], req.Header.Type, len(liveVals)); rOK && len(rec0Vals) == len(liveVals) {
				c0Opts := baseOpts
				c0Opts.RecordedAt = cands[0].Spec.ReqTimestampMock
				c0Opts.ClockZonePin = baseOpts.ClockZonePin.Clone()
				for k := range liveVals {
					liveClean := unquoteSQLLiteral(strings.TrimPrefix(liveVals[k], mysqlSlotBytesPrefix))
					if mysqlLooksLikeJSONContainerText(liveClean) || !dynamicval.IsMeasuredEqualValue("", liveClean) {
						continue
					}
					rec0Clean := unquoteSQLLiteral(strings.TrimPrefix(rec0Vals[k], mysqlSlotBytesPrefix))
					if mysqlLooksLikeJSONContainerText(rec0Clean) {
						continue
					}
					if rec0Clean == liveClean {
						return nil
					}
					if _, knd, _ := dynamicval.MatchFieldValueVerdict("", rec0Clean, liveClean, c0Opts); knd == dynamicval.KindMeasured {
						return nil
					}
				}
			}
		}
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

	isOutsideWrite := isWrite && integrations.IsOutsideTest(mockDb)
	scanTier := func(wantOwn bool) *models.Mock {
		if reordered {
			liveCanon, ok := canonicalizeReorderedWriteSQL(liveSQL)
			if !ok || !reorderedLiveMayHaveClockDate(reqType, liveCanon, actQuery, actExec) {
				return nil
			}
			var firstServed *models.Mock
			var firstServedPin *dynamicval.ClockZonePin
			for i, m := range cands {
				if i&0xff == 0 && ctx != nil && ctx.Err() != nil {
					return nil
				}
				if m == nil || (testsOwn != nil && testsOwn(m) != wantOwn) {
					continue
				}
				if isWrite && (isOutsideWrite || mysqlMockIsOutsideTest(mockDb, m, wantOwn)) && isMySQLOutsideUsedByEitherLedger(mockDb, m.Name) {
					continue
				}
				if isOutsideWrite && mysqlOutsideWriteBelongsToAnyTest(mockDb, m) {
					continue
				}
				if isWrite && !mysqlChangedWriteAllowedBySharedGuard(mockDb, m, true) {
					continue
				}
				candOpts := baseOpts
				candOpts.ClockZonePin = baseOpts.ClockZonePin.Clone()
				if reorderedMockMatchesExactOrClock(mockDb, m, gate, reqType, liveSQL, liveCanon, actQuery, actExec, candOpts, true) {
					if !isMySQLMockServedInReplay(mockDb, m.Name) {
						if !dryProbe {
							baseOpts.ClockZonePin.CommitFrom(candOpts.ClockZonePin)
						}
						return m
					}
					if !isWrite && firstServed == nil {
						firstServed = m
						firstServedPin = candOpts.ClockZonePin
					}
				}
			}
			if firstServed != nil && !dryProbe {
				baseOpts.ClockZonePin.CommitFrom(firstServedPin)
			}
			return firstServed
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

		var firstUnservedPeriod *models.Mock
		var firstUnservedPeriodPin *dynamicval.ClockZonePin
		var lastServedExact *models.Mock
		var lastServedExactPin *dynamicval.ClockZonePin
		var lastServedPeriod *models.Mock
		var lastServedPeriodPin *dynamicval.ClockZonePin
		isClockCandUsed := func(m *models.Mock) bool {
			if allowOutside && (!wantOwn || testsOwn == nil) {
				return isMySQLOutsideUsedByEitherLedger(mockDb, m.Name)
			}
			return isMySQLMockServedInReplay(mockDb, m.Name)
		}
		for i, m := range cands {
			if i&0xff == 0 && ctx != nil && ctx.Err() != nil {
				return nil
			}
			if m == nil || len(m.Spec.MySQLRequests) == 0 || len(m.Spec.MySQLResponses) == 0 {
				continue
			}
			if testsOwn != nil && testsOwn(m) != wantOwn {
				continue
			}
			if isOutsideWrite && (isMySQLOutsideUsedByEitherLedger(mockDb, m.Name) || mysqlOutsideWriteBelongsToAnyTest(mockDb, m)) {
				continue
			}
			if isWrite && !mysqlChangedWriteAllowedBySharedGuard(mockDb, m, true) {
				continue
			}
			candOpts := baseOpts
			candOpts.AppZone = mysqlAppZoneOf(ctx)
			candOpts.ClockZonePin = baseOpts.ClockZonePin.Clone()
			if isWrite && !wantOwn && mysqlIsInOpenTest(mockDb) {
				if isMySQLOutsideUsedByEitherLedger(mockDb, m.Name) || isMySQLMockServedInReplay(mockDb, m.Name) {
					continue
				}
				if mysqlCandidateHasClockDistanceMismatch(mockDb, m, gate, liveSQL, req, candOpts, true, true, true, nil) {
					continue
				}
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
				allExact := true
				anyDiff := false
				for k := range liveShape.literals {
					if recShape.literals[k] == liveShape.literals[k] {
						continue
					}
					if allowNoiseSlots && mysqlMockSlotMarkedNoise(m, true, k) {
						continue
					}
					anyDiff = true
					cOpts := candOpts
					cOpts.RecordedAt = m.Spec.ReqTimestampMock
					if mysqlLiveValueKnownFromInbound(mockDb, cOpts, liveShape.literals[k]) {
						allOK = false
						break
					}
					if k < len(fnames.litCols) {
						cOpts.FieldName = fnames.litCols[k]
					}
					if isWrite && dynamicval.IsWeekdayCalendarPair(cOpts.FieldName, unquoteSQLLiteral(recShape.literals[k]), unquoteSQLLiteral(liveShape.literals[k])) {
						allOK = false
						break
					}
					cOpts.ClockZonePinReadOnly = k >= len(fnames.litWriteCol) || !fnames.litWriteCol[k]
					if !mysqlValueExactClockDistance(recShape.literals[k], liveShape.literals[k], cOpts) {
						pk := mysqlSamePeriodKind(recShape.literals[k], liveShape.literals[k], cOpts.RecordedAt, baseOpts.Now)
						if pk == mysqlPeriodNone {
							allOK = false
							break
						}
						if pk == mysqlPeriodWeek && !mysqlIsCalendarWeekStartToday(recShape.literals[k], liveShape.literals[k], baseOpts.Now) {
							allExact = false
						}
					}
				}
				if allOK && anyDiff {
					if allExact {
						if !isClockCandUsed(m) {
							if !dryProbe {
								baseOpts.ClockZonePin.CommitFrom(candOpts.ClockZonePin)
							}
							return m
						}
						if !isWrite && (lastServedExact == nil || !m.Spec.ReqTimestampMock.Before(lastServedExact.Spec.ReqTimestampMock)) {
							lastServedExact = m
							lastServedExactPin = candOpts.ClockZonePin
						}
					} else {
						if !isClockCandUsed(m) {
							if firstUnservedPeriod == nil {
								firstUnservedPeriod = m
								firstUnservedPeriodPin = candOpts.ClockZonePin
							}
						} else if !isWrite && (lastServedPeriod == nil || !m.Spec.ReqTimestampMock.Before(lastServedPeriod.Spec.ReqTimestampMock)) {
							lastServedPeriod = m
							lastServedPeriodPin = candOpts.ClockZonePin
						}
					}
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
				if expExec == nil || recSQL == "" || !strings.EqualFold(recSQL, sqlStatementIdentity(liveSQL)) {
					continue
				}
				recParams := expExec.Parameters[:recordedAttributesFrom(expExec, actExec, true, len(liveParams))]
				if len(recParams) != len(liveParams) {
					continue
				}
				checkTypes := typesSentByBoth(expExec, actExec)
				allOK := true
				allExact := true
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
					if allowNoiseSlots && mysqlMockSlotMarkedNoise(m, false, k) {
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
					cOpts := candOpts
					cOpts.RecordedAt = m.Spec.ReqTimestampMock
					if mysqlLiveValueKnownFromInbound(mockDb, cOpts, ls) {
						allOK = false
						break
					}
					if k < len(fnames.paramCols) {
						cOpts.FieldName = fnames.paramCols[k]
					}
					if isWrite && dynamicval.IsWeekdayCalendarPair(cOpts.FieldName, unquoteSQLLiteral(rs), unquoteSQLLiteral(ls)) {
						allOK = false
						break
					}
					cOpts.ClockZonePinReadOnly = k >= len(fnames.paramWriteCol) || !fnames.paramWriteCol[k]
					if !mysqlValueExactClockDistance(rs, ls, cOpts) {
						pk := mysqlSamePeriodKind(rs, ls, cOpts.RecordedAt, baseOpts.Now)
						if pk == mysqlPeriodNone {
							allOK = false
							break
						}
						if pk == mysqlPeriodWeek && !mysqlIsCalendarWeekStartToday(rs, ls, baseOpts.Now) {
							allExact = false
						}
					}
				}
				if allOK && anyDiff {
					if allExact {
						if !isClockCandUsed(m) {
							if !dryProbe {
								baseOpts.ClockZonePin.CommitFrom(candOpts.ClockZonePin)
							}
							return m
						}
						if !isWrite && (lastServedExact == nil || !m.Spec.ReqTimestampMock.Before(lastServedExact.Spec.ReqTimestampMock)) {
							lastServedExact = m
							lastServedExactPin = candOpts.ClockZonePin
						}
					} else {
						if !isClockCandUsed(m) {
							if firstUnservedPeriod == nil {
								firstUnservedPeriod = m
								firstUnservedPeriodPin = candOpts.ClockZonePin
							}
						} else if !isWrite && (lastServedPeriod == nil || !m.Spec.ReqTimestampMock.Before(lastServedPeriod.Spec.ReqTimestampMock)) {
							lastServedPeriod = m
							lastServedPeriodPin = candOpts.ClockZonePin
						}
					}
				}
			}
		}
		if firstUnservedPeriod != nil {
			if !dryProbe {
				baseOpts.ClockZonePin.CommitFrom(firstUnservedPeriodPin)
			}
			return firstUnservedPeriod
		}
		if lastServedExact != nil {
			if !dryProbe {
				baseOpts.ClockZonePin.CommitFrom(lastServedExactPin)
			}
			return lastServedExact
		}
		if lastServedPeriod != nil && !dryProbe {
			baseOpts.ClockZonePin.CommitFrom(lastServedPeriodPin)
		}
		return lastServedPeriod
	}

	if m := scanTier(true); m != nil {
		return m
	}
	if allowOutside && testsOwn != nil {
		return scanTier(false)
	}
	return nil
}

// mysqlMockUsedPeriodBoundary reports whether mock matched live req via a
// calendar/billing period boundary (month or week boundary) rather than exact
// clock distance on at least one differing date/time literal or parameter.
func mysqlMockUsedPeriodBoundary(mockDb integrations.MockMemDb, m *models.Mock, req mysql.Request) bool {
	if mockDb == nil || m == nil || len(m.Spec.MySQLRequests) == 0 || m.Spec.ReqTimestampMock.IsZero() || req.Header == nil {
		return false
	}
	baseOpts := newMySQLDynamicValBaseOpts(nil, mockDb)
	if baseOpts.Now.IsZero() || baseOpts.IndexIncomplete {
		return false
	}
	cOpts := baseOpts
	cOpts.RecordedAt = m.Spec.ReqTimestampMock
	cOpts.ClockZonePin = baseOpts.ClockZonePin.Clone()
	switch req.Header.Type {
	case comQuery:
		actQuery, _ := req.Message.(*mysql.QueryPacket)
		if actQuery == nil || actQuery.Query == "" {
			return false
		}
		liveShape := extractQueryShape(sqlStatementIdentity(actQuery.Query))
		if liveShape == nil || !liveShape.ok || len(liveShape.literals) == 0 {
			return false
		}
		var expQuery *mysql.QueryPacket
		for j := range m.Spec.MySQLRequests {
			if qp, ok := m.Spec.MySQLRequests[j].Message.(*mysql.QueryPacket); ok && qp != nil && qp.Query != "" {
				expQuery = qp
				break
			}
		}
		if expQuery == nil {
			return false
		}
		recShape := extractQueryShape(sqlStatementIdentity(expQuery.Query))
		if recShape == nil || !recShape.ok || len(recShape.literals) != len(liveShape.literals) {
			return false
		}
		for k := range liveShape.literals {
			if recShape.literals[k] == liveShape.literals[k] {
				continue
			}
			if mysqlSamePeriodKind(recShape.literals[k], liveShape.literals[k], cOpts.RecordedAt, baseOpts.Now) != mysqlPeriodNone {
				return true
			}
		}
	case comStmtExecute:
		actExec, _ := req.Message.(*mysql.StmtExecutePacket)
		if actExec == nil {
			return false
		}
		liveParams := executeOwnParameters(actExec, -1)
		if len(liveParams) == 0 {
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
		recParams := expExec.Parameters[:recordedAttributesFrom(expExec, actExec, true, len(liveParams))]
		if len(recParams) != len(liveParams) {
			return false
		}
		for k := range liveParams {
			rs, rOK := rawMySQLParamScalarText(recParams[k].Value)
			ls, lOK := rawMySQLParamScalarText(liveParams[k].Value)
			if !rOK || !lOK || rs == ls {
				continue
			}
			if mysqlSamePeriodKind(rs, ls, cOpts.RecordedAt, baseOpts.Now) != mysqlPeriodNone {
				return true
			}
		}
	}
	return false
}

// pickMySQLUnusedOwnMovedDateMock checks whether an UNUSED own recording of
// the same statement fits req when every differing value is a calendar date or
// timestamp at exact clock distance or same calendar/billing period, returning
// the earliest such unused recording in recorded order (preserving Saturday
// exact-beats-week priority). When requirePeriod is true (the prior answer for
// this live date came from an exact-clock-distance recording), only an unused
// period-boundary match is returned so timezone-straddling same-day repeats
// (clockonce) still repeat their first answer instead of stealing a neighbour
// day's exact-distance recording.
func pickMySQLUnusedOwnMovedDateMock(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	cands []*models.Mock,
	testsOwn func(*models.Mock) bool,
	liveSQL string,
	req mysql.Request,
	requirePeriod bool,
) *models.Mock {
	if len(cands) == 0 || liveSQL == "" || req.Header == nil || isMySQLLearnRound(ctx) {
		return nil
	}
	baseOpts := newMySQLDynamicValBaseOpts(nil, mockDb)
	if baseOpts.Now.IsZero() {
		return nil
	}
	if mockDb != nil {
		if _, unread := integrations.InboundOriginOf(mockDb); unread {
			return nil
		}
	}
	isWrite := liveSQL != "" && !sqlIsReadOnly(liveSQL)
	var unusedOwn []*models.Mock
	for _, m := range cands {
		if m == nil || len(m.Spec.MySQLRequests) == 0 || len(m.Spec.MySQLResponses) == 0 || m.Spec.ReqTimestampMock.IsZero() {
			continue
		}
		if testsOwn != nil && !testsOwn(m) {
			continue
		}
		if isMySQLMockServedInReplay(mockDb, m.Name) {
			continue
		}
		if isWrite && !mysqlChangedWriteAllowedBySharedGuard(mockDb, m, true) {
			continue
		}
		unusedOwn = append(unusedOwn, m)
	}
	if len(unusedOwn) == 0 {
		return nil
	}
	reqType := req.Header.Type
	fnames := extractSQLValueFieldNames(liveSQL)
	var actQuery *mysql.QueryPacket
	var actExec *mysql.StmtExecutePacket
	var liveShape *queryShape
	var liveParams []mysql.Parameter
	switch reqType {
	case comQuery:
		actQuery, _ = req.Message.(*mysql.QueryPacket)
		if actQuery == nil {
			return nil
		}
		liveShape = extractQueryShape(liveSQL)
		if liveShape == nil || !liveShape.ok || len(liveShape.literals) == 0 {
			return nil
		}
	case comStmtExecute:
		actExec, _ = req.Message.(*mysql.StmtExecutePacket)
		if actExec == nil {
			return nil
		}
		liveParams = executeOwnParameters(actExec, -1)
		if len(liveParams) == 0 {
			return nil
		}
	default:
		return nil
	}
	var firstPeriod *models.Mock
	var firstPeriodPin *dynamicval.ClockZonePin
	for i, m := range unusedOwn {
		if i&0xff == 0 && ctx != nil && ctx.Err() != nil {
			return nil
		}
		candOpts := baseOpts
		candOpts.AppZone = mysqlAppZoneOf(ctx)
		candOpts.ClockZonePin = baseOpts.ClockZonePin.Clone()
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
			allOK, allExact, anyDiff, anyPeriod, anyFullTime := true, true, false, false, false
			for k := range liveShape.literals {
				if recShape.literals[k] == liveShape.literals[k] {
					continue
				}
				anyDiff = true
				cOpts := candOpts
				cOpts.RecordedAt = m.Spec.ReqTimestampMock
				if mysqlLiveValueKnownFromInbound(mockDb, cOpts, liveShape.literals[k]) {
					allOK = false
					break
				}
				if k < len(fnames.litCols) {
					cOpts.FieldName = fnames.litCols[k]
				}
				if isWrite && dynamicval.IsWeekdayCalendarPair(cOpts.FieldName, unquoteSQLLiteral(recShape.literals[k]), unquoteSQLLiteral(liveShape.literals[k])) {
					allOK = false
					break
				}
				cOpts.ClockZonePinReadOnly = k >= len(fnames.litWriteCol) || !fnames.litWriteCol[k]
				if delta, isFull, _, _, _, okFull := mysqlClockOffsetDelta(recShape.literals[k], liveShape.literals[k], cOpts.RecordedAt, baseOpts.Now); okFull && isFull && delta <= 10*time.Second {
					anyFullTime = true
				}
				pk := mysqlSamePeriodKind(recShape.literals[k], liveShape.literals[k], cOpts.RecordedAt, baseOpts.Now)
				if pk != mysqlPeriodNone {
					anyPeriod = true
				}
				if !mysqlValueExactClockDistance(recShape.literals[k], liveShape.literals[k], cOpts) {
					if pk == mysqlPeriodNone {
						allOK = false
						break
					}
					if pk == mysqlPeriodWeek && !mysqlIsCalendarWeekStartToday(recShape.literals[k], liveShape.literals[k], baseOpts.Now) {
						allExact = false
					}
				}
			}
			if allOK && anyDiff && (!requirePeriod || anyPeriod || (allExact && anyFullTime)) {
				if allExact {
					if !isProbeMockDb(mockDb) {
						baseOpts.ClockZonePin.CommitFrom(candOpts.ClockZonePin)
					}
					return m
				}
				if firstPeriod == nil {
					firstPeriod = m
					firstPeriodPin = candOpts.ClockZonePin
				}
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
			allOK, allExact, anyDiff, anyPeriod, anyFullTime := true, true, false, false, false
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
				cOpts := candOpts
				cOpts.RecordedAt = m.Spec.ReqTimestampMock
				if mysqlLiveValueKnownFromInbound(mockDb, cOpts, ls) {
					allOK = false
					break
				}
				if k < len(fnames.paramCols) {
					cOpts.FieldName = fnames.paramCols[k]
				}
				if isWrite && dynamicval.IsWeekdayCalendarPair(cOpts.FieldName, unquoteSQLLiteral(rs), unquoteSQLLiteral(ls)) {
					allOK = false
					break
				}
				cOpts.ClockZonePinReadOnly = k >= len(fnames.paramWriteCol) || !fnames.paramWriteCol[k]
				if delta, isFull, _, _, _, okFull := mysqlClockOffsetDelta(rs, ls, cOpts.RecordedAt, baseOpts.Now); okFull && isFull && delta <= 10*time.Second {
					anyFullTime = true
				}
				pk := mysqlSamePeriodKind(rs, ls, cOpts.RecordedAt, baseOpts.Now)
				if pk != mysqlPeriodNone {
					anyPeriod = true
				}
				if !mysqlValueExactClockDistance(rs, ls, cOpts) {
					if pk == mysqlPeriodNone {
						allOK = false
						break
					}
					if pk == mysqlPeriodWeek && !mysqlIsCalendarWeekStartToday(rs, ls, baseOpts.Now) {
						allExact = false
					}
				}
			}
			if allOK && anyDiff && (!requirePeriod || anyPeriod || (allExact && anyFullTime)) {
				if allExact {
					if !isProbeMockDb(mockDb) {
						baseOpts.ClockZonePin.CommitFrom(candOpts.ClockZonePin)
					}
					return m
				}
				if firstPeriod == nil {
					firstPeriod = m
					firstPeriodPin = candOpts.ClockZonePin
				}
			}
		}
	}
	if firstPeriod != nil && !isProbeMockDb(mockDb) {
		baseOpts.ClockZonePin.CommitFrom(firstPeriodPin)
	}
	return firstPeriod
}

// filterOwnCalendarDateCands returns the subset of unused OWN candidates whose
// differing values (literals, parameters, and/or dated table names) are ALL
// calendar dates, times, or periods on both sides. Dates never count as known
// business values, so these own candidates continue to the normal judged pick
// even when another recording in the set shares the live date/period.
func filterOwnCalendarDateCands(
	ctx context.Context,
	gate *strictGate,
	cands []*models.Mock,
	testsOwn func(*models.Mock) bool,
	liveSQL string,
	req mysql.Request,
	reordered bool,
	dynTable bool,
) []*models.Mock {
	if len(cands) == 0 || liveSQL == "" || req.Header == nil {
		return nil
	}
	reqType := req.Header.Type
	var actQuery *mysql.QueryPacket
	var actExec *mysql.StmtExecutePacket
	var liveShape *queryShape
	var liveParams []mysql.Parameter
	var liveCanon canonicalWriteSQL
	liveCmp := liveSQL

	switch reqType {
	case comQuery:
		actQuery, _ = req.Message.(*mysql.QueryPacket)
		if actQuery == nil {
			return nil
		}
		if reordered {
			var ok bool
			liveCanon, ok = canonicalizeReorderedWriteSQL(liveSQL)
			if !ok {
				return nil
			}
		} else {
			liveShape = extractQueryShape(liveSQL)
			if liveShape != nil && liveShape.ok && liveShape.template != "" {
				liveCmp = liveShape.template
			}
		}
	case comStmtExecute:
		actExec, _ = req.Message.(*mysql.StmtExecutePacket)
		if actExec == nil {
			return nil
		}
		if reordered {
			var ok bool
			liveCanon, ok = canonicalizeReorderedWriteSQL(liveSQL)
			if !ok {
				return nil
			}
		}
		liveParams = executeOwnParameters(actExec, -1)
	default:
		return nil
	}

	fnames := extractSQLValueFieldNames(liveSQL)
	var out []*models.Mock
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
			recID := sqlStatementIdentity(expQuery.Query)
			if reordered {
				recCanon, ok := canonicalizeReorderedWriteSQL(recID)
				if !ok || recCanon.canonTemplate != liveCanon.canonTemplate || recCanon.canonComments != liveCanon.canonComments || len(recCanon.literals) != len(liveCanon.literals) {
					continue
				}
				allOK, anyDiff := true, false
				for k := range liveCanon.literals {
					if recCanon.litIsStr[k] != liveCanon.litIsStr[k] {
						allOK = false
						break
					}
					if recCanon.literals[k] == liveCanon.literals[k] {
						continue
					}
					anyDiff = true
					if !isMySQLCalendarValuePair(recCanon.literals[k], liveCanon.literals[k]) {
						allOK = false
						break
					}
				}
				if allOK && anyDiff {
					out = append(out, m)
				}
				continue
			}
			recShape := extractQueryShape(recID)
			if dynTable {
				recCmp := recID
				if recShape != nil && recShape.ok && recShape.template != "" {
					recCmp = recShape.template
				}
				tps, ok := extractSQLDifferingTablePairs(recCmp, liveCmp)
				if !ok || len(tps) == 0 {
					continue
				}
				allOK := true
				for _, tp := range tps {
					if !isMySQLCalendarValuePair(tp[0], tp[1]) {
						allOK = false
						break
					}
				}
				if !allOK {
					continue
				}
				if liveShape != nil && liveShape.ok && recShape != nil && recShape.ok {
					if recShape.comments != liveShape.comments || len(recShape.literals) != len(liveShape.literals) {
						continue
					}
					for k := range liveShape.literals {
						if recShape.literals[k] != liveShape.literals[k] && !isMySQLCalendarValuePair(recShape.literals[k], liveShape.literals[k]) {
							allOK = false
							break
						}
					}
				}
				if allOK {
					out = append(out, m)
				}
				continue
			}
			if liveShape == nil || !liveShape.ok || recShape == nil || !recShape.ok || recShape.template != liveShape.template || recShape.comments != liveShape.comments || len(recShape.literals) != len(liveShape.literals) {
				continue
			}
			allOK, anyDiff := true, false
			for k := range liveShape.literals {
				if recShape.literals[k] == liveShape.literals[k] {
					continue
				}
				anyDiff = true
				unnamedNum := k < len(fnames.litUnnamedExpr) && fnames.litUnnamedExpr[k] &&
					isMySQLPlainNumber(recShape.literals[k]) && isMySQLPlainNumber(liveShape.literals[k])
				if !unnamedNum && !isMySQLCalendarValuePair(recShape.literals[k], liveShape.literals[k]) {
					allOK = false
					break
				}
			}
			if allOK && anyDiff {
				out = append(out, m)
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
			if expExec == nil || recSQL == "" {
				continue
			}
			if reordered {
				recCanon, ok := canonicalizeReorderedWriteSQL(recSQL)
				if !ok || recCanon.canonSQL != liveCanon.canonSQL || recCanon.canonComments != liveCanon.canonComments ||
					len(expExec.Parameters) != len(recCanon.paramPerm) || len(recCanon.paramPerm) != len(liveCanon.paramPerm) || len(actExec.Parameters) != len(liveCanon.paramPerm) {
					continue
				}
				checkTypes := typesSentByBoth(expExec, actExec)
				allOK, anyDiff := true, false
				for k := range liveCanon.paramPerm {
					rp := expExec.Parameters[recCanon.paramPerm[k]]
					lp := actExec.Parameters[liveCanon.paramPerm[k]]
					if rp.Name != "" || lp.Name != "" || (checkTypes && (rp.Type != lp.Type || rp.Unsigned != lp.Unsigned)) {
						allOK = false
						break
					}
					if sameMySQLParamExact(rp, lp, checkTypes) {
						continue
					}
					anyDiff = true
					rs, rOK := rawMySQLParamScalarText(rp.Value)
					ls, lOK := rawMySQLParamScalarText(lp.Value)
					if !rOK || !lOK || mysqlParamBroadKind(rp.Value) != mysqlParamBroadKind(lp.Value) || !isMySQLCalendarValuePair(rs, ls) {
						allOK = false
						break
					}
				}
				if allOK && anyDiff {
					out = append(out, m)
				}
				continue
			}
			if dynTable {
				tps, ok := extractSQLDifferingTablePairs(recSQL, liveSQL)
				if !ok || len(tps) == 0 {
					continue
				}
				tablesOK := true
				for _, tp := range tps {
					if !isMySQLCalendarValuePair(tp[0], tp[1]) {
						tablesOK = false
						break
					}
				}
				if !tablesOK {
					continue
				}
			} else if !strings.EqualFold(recSQL, liveSQL) {
				continue
			}
			recParams := expExec.Parameters[:recordedAttributesFrom(expExec, actExec, true, len(liveParams))]
			if len(recParams) != len(liveParams) {
				continue
			}
			checkTypes := typesSentByBoth(expExec, actExec)
			allOK, anyDiff := true, dynTable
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
				rs, rOK := rawMySQLParamScalarText(rp.Value)
				ls, lOK := rawMySQLParamScalarText(lp.Value)
				unnamedNum := k < len(fnames.paramUnnamedExpr) && fnames.paramUnnamedExpr[k] &&
					isMySQLPlainNumber(rs) && isMySQLPlainNumber(ls)
				if !rOK || !lOK || mysqlParamBroadKind(rp.Value) != mysqlParamBroadKind(lp.Value) || (!unnamedNum && !isMySQLCalendarValuePair(rs, ls)) {
					allOK = false
					break
				}
			}
			if allOK && anyDiff {
				out = append(out, m)
			}
		}
	}
	return out
}

// pickMySQLOrderOnlyOwnMock selects the first unused OWN recording that equals
// req purely under value-order equivalence (SQL IN-list order, INSERT row
// order, or JSON key/array order) with zero value drift (eval == nil). Used so
// a known read whose IN list arrived in another order still takes its own
// recording rather than missing or borrowing another test's row.
func pickMySQLOrderOnlyOwnMock(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	verdicts *map[*models.Mock]gateVerdict,
	leftOut []string,
	cands []*models.Mock,
	testsOwn func(*models.Mock) bool,
	liveSQL string,
	req mysql.Request,
) *models.Mock {
	if len(cands) == 0 || gate == nil || liveSQL == "" {
		return nil
	}
	isWrite := !sqlIsReadOnly(liveSQL)
	mayHaveJSON := mysqlRequestMayHaveJSON(req, liveSQL)
	mayHaveInList := hasSQLInKeyword(liveSQL)
	mayHaveRowGroups := hasSQLValuesKeyword(liveSQL)
	if !mayHaveJSON && !mayHaveInList && !mayHaveRowGroups {
		return nil
	}
	var inPtr *sqlFieldNames
	if mayHaveInList || mayHaveRowGroups {
		fn := extractSQLValueFieldNames(liveSQL)
		if len(fn.paramInGroups) > 0 || len(fn.litInGroups) > 0 || len(fn.paramRowGroups) > 0 || len(fn.litRowGroups) > 0 {
			inPtr = &fn
		}
	}
	if !mayHaveJSON && inPtr == nil {
		return nil
	}
	for i, m := range cands {
		if i&0xff == 0 && ctx != nil && ctx.Err() != nil {
			return nil
		}
		if m == nil || (testsOwn != nil && !testsOwn(m)) {
			continue
		}
		if isWrite && !mysqlChangedWriteAllowedBySharedGuard(mockDb, m, true) {
			continue
		}
		fit, v, _, _ := gate.allowsExcusedDriftVerdict(ctx, m, verdicts, leftOut, mayHaveJSON, true, inPtr, nil, nil)
		if fit && v == dynamicval.VerdictAppMinted {
			return m
		}
	}
	return nil
}
