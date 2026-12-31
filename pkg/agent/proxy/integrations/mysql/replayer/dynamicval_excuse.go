package replayer

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	_ "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/vitesslog"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
	"vitess.io/vitess/go/vt/sqlparser"
)

type sqlFieldNames struct {
	paramCols        []string
	litCols          []string
	paramUnnamedExpr []bool
	litUnnamedExpr   []bool
	paramWriteCol    []bool
	litWriteCol      []bool
	paramInGroups    [][]int
	litInGroups      [][]int
	paramRowGroups   [][][]int
	litRowGroups     [][][]int
}

// mysqlRandomCodeLookup checks whether a differing value in a direct written
// SQL column qualifies as a per-run random code via dynamicval's shared helper.
type mysqlRandomCodeLookup func(slotIdx int, isLit bool, fieldName, liveVal string, opts dynamicval.Options) (dynamicval.Verdict, string)

type mysqlRandomCodeLeafCheck func(fieldName, liveVal string, opts dynamicval.Options) (dynamicval.Verdict, string)

// mysqlLeafEvaluator judges one differing value pair (recVal, liveVal) at
// fieldPath and returns a three-way dynamicval.Verdict and a non-secret reason.
type mysqlLeafEvaluator func(fieldPath, recVal, liveVal string) (dynamicval.Verdict, string)

// sqlFieldNamesCache caches pure SQL-text -> sqlFieldNames AST walks (bounded
// at 256 entries, <=4 KiB SQL only) so repeated prepared statements avoid
// re-parsing the same SQL template on every dynamic call.
var (
	sqlFieldNamesCacheMu sync.RWMutex
	sqlFieldNamesCache   = make(map[string]sqlFieldNames, 64)
)

// extractSQLValueFieldNames parses sql and maps positional '?' parameters and
// inline literals (in the same AST walk order as computeQueryShape) to their
// enclosing SQL column name when unambiguous (INSERT column list, UPDATE SET,
// or binary/IN/BETWEEN comparison). Unknown positions stay empty string. It
// also records positional index groups belonging to SQL IN / NOT IN value lists
// (length >= 2) for O(N) exact canonical-key stripping and order-insensitive
// list matching.
func extractSQLValueFieldNames(sqlText string) (res sqlFieldNames) {
	if sqlText == "" {
		return res
	}
	if len(sqlText) <= 4096 {
		sqlFieldNamesCacheMu.RLock()
		cached, ok := sqlFieldNamesCache[sqlText]
		sqlFieldNamesCacheMu.RUnlock()
		if ok {
			return cached
		}
	}
	defer func() {
		if r := recover(); r != nil {
			res = sqlFieldNames{}
			return
		}
		if len(sqlText) <= 4096 {
			sqlFieldNamesCacheMu.Lock()
			if len(sqlFieldNamesCache) >= 256 {
				sqlFieldNamesCache = make(map[string]sqlFieldNames, 64)
			}
			sqlFieldNamesCache[sqlText] = res
			sqlFieldNamesCacheMu.Unlock()
		}
	}()
	p := getReadOnlyParser()
	if p == nil {
		return res
	}
	stmt, err := p.Parse(sqlText)
	if err != nil {
		return res
	}

	// Build a node -> column-name lookup for expressions whose parent binds a
	// clear column name, plus IN / NOT IN tuple membership IDs. Only insert
	// hashable pointer nodes (*sqlparser.Literal and *sqlparser.Argument);
	// ValTuple is a slice type and panics as a map key.
	nodeCol := make(map[sqlparser.SQLNode]string)
	nodeUnnamedExpr := make(map[sqlparser.SQLNode]bool)
	nodeWriteCol := make(map[sqlparser.SQLNode]bool)
	nodeInGroup := make(map[sqlparser.SQLNode]int)
	nextInGroup := 1
	type insertRowCell struct {
		groupID int
		rowIdx  int
	}
	nodeRowCell := make(map[sqlparser.SQLNode]insertRowCell)
	nextRowGroup := 1
	rowGroupCounts := make(map[int]int)
	markDirectWriteCol := func(expr sqlparser.Expr) {
		switch e := expr.(type) {
		case *sqlparser.Literal, *sqlparser.Argument:
			nodeWriteCol[e] = true
		case *sqlparser.UnaryExpr:
			if e.Operator == sqlparser.UMinusOp {
				switch inner := e.Expr.(type) {
				case *sqlparser.Literal, *sqlparser.Argument:
					nodeWriteCol[inner] = true
				}
			}
		}
	}
	var markUnnamedExpr func(expr sqlparser.Expr)
	markUnnamedExpr = func(expr sqlparser.Expr) {
		if expr == nil {
			return
		}
		switch e := expr.(type) {
		case *sqlparser.Literal, *sqlparser.Argument:
			nodeUnnamedExpr[e] = true
		case *sqlparser.UnaryExpr:
			if e.Operator == sqlparser.UMinusOp {
				markUnnamedExpr(e.Expr)
			}
		case sqlparser.ValTuple:
			for _, elem := range e {
				markUnnamedExpr(elem)
			}
		}
	}
	isValueOnlyExpr := func(expr sqlparser.Expr) bool {
		switch e := expr.(type) {
		case *sqlparser.Literal, *sqlparser.Argument:
			return true
		case *sqlparser.UnaryExpr:
			if e.Operator == sqlparser.UMinusOp {
				switch e.Expr.(type) {
				case *sqlparser.Literal, *sqlparser.Argument:
					return true
				}
			}
		case sqlparser.ValTuple:
			if len(e) == 0 {
				return false
			}
			for _, elem := range e {
				switch elem.(type) {
				case *sqlparser.Literal, *sqlparser.Argument:
				default:
					return false
				}
			}
			return true
		}
		return false
	}
	var bindExpr func(expr sqlparser.Expr, col string)
	bindExpr = func(expr sqlparser.Expr, col string) {
		if expr == nil || col == "" {
			return
		}
		switch e := expr.(type) {
		case *sqlparser.Literal, *sqlparser.Argument:
			nodeCol[e] = col
		case *sqlparser.UnaryExpr:
			if e.Operator == sqlparser.UMinusOp {
				bindExpr(e.Expr, col)
			}
		case sqlparser.ValTuple:
			for _, elem := range e {
				bindExpr(elem, col)
			}
		case *sqlparser.BinaryExpr:
			bindExpr(e.Left, col)
			bindExpr(e.Right, col)
		case *sqlparser.FuncExpr:
			for _, a := range e.Exprs {
				bindExpr(a, col)
			}
		case *sqlparser.CaseExpr:
			bindExpr(e.Expr, col)
			for _, w := range e.Whens {
				if w != nil {
					bindExpr(w.Cond, col)
					bindExpr(w.Val, col)
				}
			}
			bindExpr(e.Else, col)
		case *sqlparser.ConvertExpr:
			bindExpr(e.Expr, col)
		case *sqlparser.JSONValueModifierExpr:
			bindExpr(e.JSONDoc, col)
			for _, p := range e.Params {
				if p == nil {
					continue
				}
				targetCol := col
				if lit, isLit := p.Key.(*sqlparser.Literal); isLit && lit.Type == sqlparser.StrVal {
					if key := lastJSONPathField(lit.Val); key != "" {
						targetCol = key
					}
				}
				bindExpr(p.Value, targetCol)
			}
		case *sqlparser.JSONObjectExpr:
			for _, p := range e.Params {
				if p == nil {
					continue
				}
				targetCol := col
				if lit, isLit := p.Key.(*sqlparser.Literal); isLit && lit.Type == sqlparser.StrVal {
					if key := lastJSONPathField(lit.Val); key != "" {
						targetCol = key
					}
				}
				bindExpr(p.Value, targetCol)
			}
		}
	}

	_ = sqlparser.Walk(func(node sqlparser.SQLNode) (bool, error) {
		switch n := node.(type) {
		case *sqlparser.Insert:
			if vals, ok := n.Rows.(sqlparser.Values); ok {
				if len(n.Columns) > 0 {
					for _, row := range vals {
						for i, expr := range row {
							if i < len(n.Columns) {
								bindExpr(expr, n.Columns[i].String())
								markDirectWriteCol(expr)
							}
						}
					}
				} else {
					// Positional-values trap: INSERT INTO t VALUES (...) without a column
					// list still writes to positional table columns; bind a
					// non-empty synthetic column name so changed amounts stay
					// refused rather than falling into the unnamed-number rule.
					for _, row := range vals {
						for i, expr := range row {
							bindExpr(expr, "col_"+strconv.Itoa(i))
							markDirectWriteCol(expr)
						}
					}
				}
				// Tag multi-row INSERT VALUES tuples (>=2 rows, uniform width >=1,
				// uniform cell kind per column, equal fixed cells such as NULL,
				// NOW(), TRUE, DEFAULT, or equal function shapes wrapping '?'
				// such as UUID_TO_BIN(?), and variable cells all literals or all
				// '?' arguments) as an unordered row group so swapped rows from
				// a Go map or Hibernate Set are served.
				if len(vals) >= 2 && len(vals[0]) >= 1 {
					const (
						colKindFixed   = 0
						colKindLit     = 1
						colKindArg     = 2
						colKindFuncArg = 3
					)
					exprArgShape := func(e sqlparser.Expr) (string, []*sqlparser.Argument, bool) {
						var args []*sqlparser.Argument
						hasNestedLit := false
						_ = sqlparser.Walk(func(sub sqlparser.SQLNode) (bool, error) {
							switch x := sub.(type) {
							case *sqlparser.Literal:
								hasNestedLit = true
							case *sqlparser.Argument:
								args = append(args, x)
							}
							return true, nil
						}, e)
						if len(args) == 0 {
							if hasNestedLit {
								return "", nil, false
							}
							return sqlparser.String(e), nil, true
						}
						// Replace positional bind-var names (:v1, :v2, ..., :v10) at
						// token boundaries so rows with the same function shape
						// (e.g. UUID_TO_BIN(?), UUID_TO_BIN(?, 1), COALESCE(?, 0))
						// compare equal across rows without :v1 colliding with :v10.
						s := sqlparser.String(e)
						for _, a := range args {
							tok := sqlparser.String(a)
							for off := 0; off+len(tok) <= len(s); {
								idx := strings.Index(s[off:], tok)
								if idx < 0 {
									break
								}
								pos := off + idx
								end := pos + len(tok)
								if end == len(s) || !isSQLIdentByte(s[end]) {
									s = s[:pos] + "?" + s[end:]
									break
								}
								off = pos + 1
							}
						}
						return s, args, true
					}
					cellKind := func(e sqlparser.Expr) (int, string, []*sqlparser.Argument, bool) {
						switch x := e.(type) {
						case *sqlparser.Literal:
							return colKindLit, "", nil, true
						case *sqlparser.Argument:
							return colKindArg, "", []*sqlparser.Argument{x}, true
						default:
							shape, args, ok := exprArgShape(e)
							if !ok {
								return colKindFixed, "", nil, false
							}
							if len(args) > 0 {
								return colKindFuncArg, shape, args, true
							}
							return colKindFixed, shape, nil, true
						}
					}
					width := len(vals[0])
					colKinds := make([]int, width)
					fixedText := make([]string, width)
					rowArgNodes := make([][][]*sqlparser.Argument, len(vals))
					hasLit, hasArg := false, false
					valid := true
					rowArgNodes[0] = make([][]*sqlparser.Argument, width)
					for c, expr := range vals[0] {
						k, shape, args, ok := cellKind(expr)
						if !ok {
							valid = false
							break
						}
						colKinds[c] = k
						switch k {
						case colKindLit:
							hasLit = true
						case colKindArg, colKindFuncArg:
							hasArg = true
							fixedText[c] = shape
							rowArgNodes[0][c] = args
						default:
							fixedText[c] = shape
						}
					}
					// Keep variable columns homogeneous (all literals OR all '?'
					// arguments) so row permutations cannot mis-pair literals with
					// parameters.
					if valid && (hasLit != hasArg) {
						for ri := 1; ri < len(vals); ri++ {
							row := vals[ri]
							if len(row) != width {
								valid = false
								break
							}
							rowArgNodes[ri] = make([][]*sqlparser.Argument, width)
							for c, expr := range row {
								k, shape, args, ok := cellKind(expr)
								if !ok || k != colKinds[c] {
									valid = false
									break
								}
								if (k == colKindFixed || k == colKindFuncArg) && shape != fixedText[c] {
									valid = false
									break
								}
								rowArgNodes[ri][c] = args
							}
							if !valid {
								break
							}
						}
						if valid {
							rgid := nextRowGroup
							nextRowGroup++
							rowGroupCounts[rgid] = len(vals)
							for ri, row := range vals {
								for c, expr := range row {
									switch colKinds[c] {
									case colKindFixed:
										continue
									case colKindFuncArg:
										for _, a := range rowArgNodes[ri][c] {
											nodeRowCell[a] = insertRowCell{groupID: rgid, rowIdx: ri}
										}
									default:
										nodeRowCell[expr] = insertRowCell{groupID: rgid, rowIdx: ri}
									}
								}
							}
						}
					}
				}
			}
		case *sqlparser.UpdateExpr:
			if n.Name != nil {
				bindExpr(n.Expr, n.Name.Name.String())
				markDirectWriteCol(n.Expr)
			}
		case *sqlparser.ComparisonExpr:
			if lh := exprFieldHint(n.Left); lh != "" {
				bindExpr(n.Right, lh)
			} else if rh := exprFieldHint(n.Right); rh != "" {
				bindExpr(n.Left, rh)
			} else if ah := arithmeticColHint(n.Left); ah != "" {
				bindExpr(n.Left, ah)
				bindExpr(n.Right, ah)
			} else if ah := arithmeticColHint(n.Right); ah != "" {
				bindExpr(n.Right, ah)
				bindExpr(n.Left, ah)
			} else if !isValueOnlyExpr(n.Left) && isValueOnlyExpr(n.Right) {
				markUnnamedExpr(n.Right)
			} else if !isValueOnlyExpr(n.Right) && isValueOnlyExpr(n.Left) {
				markUnnamedExpr(n.Left)
			}
			if (n.Operator == sqlparser.InOp || n.Operator == sqlparser.NotInOp) && n.Right != nil {
				if vt, ok := n.Right.(sqlparser.ValTuple); ok && len(vt) >= 2 {
					allSimple := true
					for _, elem := range vt {
						switch elem.(type) {
						case *sqlparser.Literal, *sqlparser.Argument:
						default:
							allSimple = false
						}
					}
					if allSimple {
						gid := nextInGroup
						nextInGroup++
						for _, elem := range vt {
							nodeInGroup[elem] = gid
						}
					} else {
						// Tuple IN list, e.g. (user_id, item_id) IN ((1,10),(2,20))
						// or ((?,?),(?,?)): give it one row group per IN list and
						// one row per tuple so swapped tuples serve while different
						// tuples or swapped cells inside a tuple stay refused.
						var leftCols []string
						if lt, ok := n.Left.(sqlparser.ValTuple); ok && len(lt) >= 2 {
							leftCols = make([]string, len(lt))
							for ci, le := range lt {
								if cn, ok := le.(*sqlparser.ColName); ok && cn != nil {
									leftCols[ci] = cn.Name.String()
								}
							}
						}
						width := -1
						allLit := true
						allArg := true
						validTuples := true
						tuples := make([]sqlparser.ValTuple, 0, len(vt))
						for _, elem := range vt {
							inner, ok := elem.(sqlparser.ValTuple)
							if !ok || len(inner) < 2 {
								validTuples = false
								break
							}
							if width < 0 {
								width = len(inner)
							} else if len(inner) != width {
								validTuples = false
								break
							}
							for _, cell := range inner {
								switch cell.(type) {
								case *sqlparser.Literal:
									allArg = false
								case *sqlparser.Argument:
									allLit = false
								default:
									validTuples = false
								}
							}
							if !validTuples {
								break
							}
							tuples = append(tuples, inner)
						}
						if validTuples && (allLit || allArg) && len(tuples) >= 2 && width >= 2 {
							rgid := nextRowGroup
							nextRowGroup++
							rowGroupCounts[rgid] = len(tuples)
							for ri, inner := range tuples {
								for ci, cell := range inner {
									if ci < len(leftCols) && leftCols[ci] != "" {
										bindExpr(cell, leftCols[ci])
									}
									nodeRowCell[cell] = insertRowCell{groupID: rgid, rowIdx: ri}
								}
							}
						}
					}
				}
			}
		case *sqlparser.BetweenExpr:
			if h := exprFieldHint(n.Left); h != "" {
				bindExpr(n.From, h)
				bindExpr(n.To, h)
			} else if ah := arithmeticColHint(n.Left); ah != "" {
				bindExpr(n.Left, ah)
				bindExpr(n.From, ah)
				bindExpr(n.To, ah)
			} else if !isValueOnlyExpr(n.Left) {
				markUnnamedExpr(n.From)
				markUnnamedExpr(n.To)
			}
		case *sqlparser.IntervalDateExpr:
			if n.Interval != nil {
				markUnnamedExpr(n.Interval)
			}
		case *sqlparser.FuncExpr:
			if strings.EqualFold(n.Name.String(), "rand") && len(n.Exprs) == 1 {
				markUnnamedExpr(n.Exprs[0])
			}
		case *sqlparser.Limit:
			if n.Rowcount != nil {
				bindExpr(n.Rowcount, "sql_limit")
			}
			if n.Offset != nil {
				bindExpr(n.Offset, "sql_offset")
			}
		case *sqlparser.Order:
			if n.Expr != nil {
				switch n.Expr.(type) {
				case *sqlparser.Literal, *sqlparser.Argument:
					bindExpr(n.Expr, "sql_order_by")
				}
			}
		case *sqlparser.Select:
			if n.GroupBy != nil {
				for _, ge := range n.GroupBy.Exprs {
					switch ge.(type) {
					case *sqlparser.Literal, *sqlparser.Argument:
						bindExpr(ge, "sql_group_by")
					}
				}
			}
		}
		return true, nil
	}, stmt)

	// Walk in deterministic order matching computeQueryShape (literals) and
	// positional '?' placeholders (arguments).
	var litGroupByID map[int][]int
	var paramGroupByID map[int][]int
	var litRowsByID map[int][][]int
	var paramRowsByID map[int][][]int
	_ = sqlparser.Walk(func(node sqlparser.SQLNode) (bool, error) {
		switch n := node.(type) {
		case *sqlparser.Literal:
			idx := len(res.litCols)
			res.litCols = append(res.litCols, nodeCol[n])
			res.litUnnamedExpr = append(res.litUnnamedExpr, nodeCol[n] == "" && nodeUnnamedExpr[n])
			res.litWriteCol = append(res.litWriteCol, nodeWriteCol[n])
			if gid := nodeInGroup[n]; gid > 0 {
				if litGroupByID == nil {
					litGroupByID = make(map[int][]int)
				}
				litGroupByID[gid] = append(litGroupByID[gid], idx)
			}
			if rc, ok := nodeRowCell[n]; ok && rc.groupID > 0 {
				if litRowsByID == nil {
					litRowsByID = make(map[int][][]int)
				}
				if litRowsByID[rc.groupID] == nil {
					litRowsByID[rc.groupID] = make([][]int, rowGroupCounts[rc.groupID])
				}
				litRowsByID[rc.groupID][rc.rowIdx] = append(litRowsByID[rc.groupID][rc.rowIdx], idx)
			}
		case *sqlparser.Argument:
			idx := len(res.paramCols)
			res.paramCols = append(res.paramCols, nodeCol[n])
			res.paramUnnamedExpr = append(res.paramUnnamedExpr, nodeCol[n] == "" && nodeUnnamedExpr[n])
			res.paramWriteCol = append(res.paramWriteCol, nodeWriteCol[n])
			if gid := nodeInGroup[n]; gid > 0 {
				if paramGroupByID == nil {
					paramGroupByID = make(map[int][]int)
				}
				paramGroupByID[gid] = append(paramGroupByID[gid], idx)
			}
			if rc, ok := nodeRowCell[n]; ok && rc.groupID > 0 {
				if paramRowsByID == nil {
					paramRowsByID = make(map[int][][]int)
				}
				if paramRowsByID[rc.groupID] == nil {
					paramRowsByID[rc.groupID] = make([][]int, rowGroupCounts[rc.groupID])
				}
				paramRowsByID[rc.groupID][rc.rowIdx] = append(paramRowsByID[rc.groupID][rc.rowIdx], idx)
			}
		}
		return true, nil
	}, stmt)

	for gid := 1; gid < nextInGroup; gid++ {
		if grp := litGroupByID[gid]; len(grp) >= 2 {
			res.litInGroups = append(res.litInGroups, grp)
		}
		if grp := paramGroupByID[gid]; len(grp) >= 2 {
			res.paramInGroups = append(res.paramInGroups, grp)
		}
	}
	for rgid := 1; rgid < nextRowGroup; rgid++ {
		if rows := litRowsByID[rgid]; len(rows) >= 2 && len(rows[0]) >= 1 {
			res.litRowGroups = append(res.litRowGroups, rows)
		}
		if rows := paramRowsByID[rgid]; len(rows) >= 2 && len(rows[0]) >= 1 {
			res.paramRowGroups = append(res.paramRowGroups, rows)
		}
	}

	return res
}

// exprFieldHint extracts the SQL column name or calendar-unit function hint
// (MONTH, HOUR, MINUTE, WEEKDAY, DAYOFWEEK, EXTRACT(...)) from an expression
// so Point 37 value judgments always receive the real column or unit name.
func exprFieldHint(expr sqlparser.Expr) string {
	if expr == nil {
		return ""
	}
	switch e := expr.(type) {
	case *sqlparser.ColName:
		return e.Name.String()
	case *sqlparser.FuncExpr:
		switch strings.ToLower(e.Name.String()) {
		case "month", "monthname":
			return "month"
		case "weekday", "dayofweek", "dayname":
			return "weekday"
		case "hour":
			return "hour"
		case "minute":
			return "minute"
		case "day", "dayofmonth":
			return "day"
		case "week", "weekofyear":
			return "week"
		case "year":
			return "year"
		case "json_unquote":
			if len(e.Exprs) >= 1 {
				return exprFieldHint(e.Exprs[0])
			}
		case "json_extract", "json_value":
			if len(e.Exprs) >= 2 {
				if lit, isLit := e.Exprs[1].(*sqlparser.Literal); isLit && lit.Type == sqlparser.StrVal {
					if key := lastJSONPathField(lit.Val); key != "" {
						return key
					}
				}
			}
			if len(e.Exprs) >= 1 {
				return exprFieldHint(e.Exprs[0])
			}
		}
	}
	s := strings.TrimSpace(sqlparser.String(expr))
	low := strings.ToLower(s)
	if _, isExtract := expr.(*sqlparser.ExtractFuncExpr); isExtract && len(s) > 8 && strings.HasPrefix(low, "extract(") {
		rest := strings.TrimSpace(s[8:])
		if sp := strings.IndexAny(rest, " \t\r\n"); sp > 0 {
			switch strings.ToLower(rest[:sp]) {
			case "month":
				return "month"
			case "weekday", "dayofweek":
				return "weekday"
			case "hour":
				return "hour"
			case "minute":
				return "minute"
			case "day":
				return "day"
			case "week":
				return "week"
			case "year":
				return "year"
			}
		}
	}
	// Vitess parses JSON_EXTRACT / JSON_UNQUOTE / col->'$.key' / col->>'$.key'
	// into dedicated AST node types (not FuncExpr); extract the trailing JSON
	// path key (or base column) so numeric JSON comparisons keep a column name.
	if strings.HasPrefix(low, "json_extract(") || strings.HasPrefix(low, "json_unquote(") ||
		strings.HasPrefix(low, "json_value(") || strings.Contains(s, "->") {
		for _, marker := range []string{"'$.", `"$.`} {
			if idx := strings.Index(s, marker); idx >= 0 {
				q := marker[0]
				rest := s[idx+1:]
				if end := strings.IndexByte(rest, q); end > 0 {
					if key := lastJSONPathField(rest[:end]); key != "" {
						return key
					}
				}
			}
		}
		return "json_value"
	}
	return ""
}

// isCalendarSQLFuncName reports whether fnName is a calendar/date/time SQL
// function whose compound expressions (e.g. WEEKDAY(start) + 1 or
// EXTRACT(DAY FROM start) + 1) produce unnamed derived numbers.
func isCalendarSQLFuncName(fnName string) bool {
	switch strings.ToLower(fnName) {
	case "weekday", "dayofweek", "dayofmonth", "dayofyear", "month", "hour",
		"minute", "second", "day", "week", "weekofyear", "year", "quarter",
		"extract", "date_part", "timestampdiff", "datediff", "unix_timestamp",
		"to_days", "from_days", "time_to_sec", "sec_to_time":
		return true
	default:
		return false
	}
}

// arithmeticColHint extracts a column or aggregate name from a non-calendar
// comparison expression (e.g. "balance - 100", "ABS(balance)", "COALESCE(balance, 0)",
// "ROUND(price, 2)", "CAST(amount AS SIGNED)", or "COUNT(*)") while returning ""
// for compound calendar/time expressions such as "WEEKDAY(start) + 1" or
// "EXTRACT(DAY FROM start) + 1" so unnamed expression numbers become
// Unclear while real column arithmetic, scalar transforms, and aggregates stay
// named and refused.
func arithmeticColHint(expr sqlparser.Expr) string {
	if expr == nil {
		return ""
	}
	col := ""
	hasCalendarFunc := false
	hasAggregate := false
	_ = sqlparser.Walk(func(n sqlparser.SQLNode) (bool, error) {
		switch x := n.(type) {
		case *sqlparser.ExtractFuncExpr:
			hasCalendarFunc = true
			return false, nil
		case *sqlparser.FuncExpr:
			if x != nil {
				fn := strings.ToLower(x.Name.String())
				if isCalendarSQLFuncName(fn) {
					hasCalendarFunc = true
					return false, nil
				}
				switch fn {
				case "count", "sum", "avg", "min", "max":
					hasAggregate = true
				}
			}
		case *sqlparser.CountStar, *sqlparser.Count, *sqlparser.Sum, *sqlparser.Avg, *sqlparser.Min, *sqlparser.Max:
			hasAggregate = true
		case *sqlparser.ColName:
			if col == "" && x != nil {
				col = x.Name.String()
			}
		}
		return true, nil
	}, expr)
	if hasCalendarFunc {
		return ""
	}
	if col != "" {
		return col
	}
	if hasAggregate {
		return "sql_aggregate"
	}
	return ""
}

// lastJSONPathField extracts the trailing property name from a MySQL JSON path
// literal such as "$.price" or "$.meta.duration_ms".
func lastJSONPathField(path string) string {
	s := strings.TrimSpace(path)
	s = strings.TrimPrefix(s, "$")
	s = strings.TrimPrefix(s, ".")
	if s == "" {
		return ""
	}
	if idx := strings.LastIndexByte(s, '.'); idx >= 0 {
		s = s[idx+1:]
	}
	if b := strings.IndexByte(s, '['); b >= 0 {
		s = s[:b]
	}
	s = strings.Trim(s, `"'`+"` ")
	return s
}

func isMySQLPlainNumber(s string) bool {
	if s == "" {
		return false
	}
	i := 0
	if s[0] == '-' || s[0] == '+' {
		i = 1
	}
	if i >= len(s) {
		return false
	}
	digits := 0
	dots := 0
	for ; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			digits++
		} else if c == '.' && dots == 0 {
			dots++
		} else {
			return false
		}
	}
	return digits > 0
}

func mySQLNumberDigitCount(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			n++
		}
	}
	return n
}

func isMySQLKnown6DigitNumber(recVal, liveVal string, opts dynamicval.Options) bool {
	if opts.IsKnownValue != nil &&
		((mySQLNumberDigitCount(recVal) >= 6 && opts.IsKnownValue(recVal)) ||
			(mySQLNumberDigitCount(liveVal) >= 6 && opts.IsKnownValue(liveVal))) {
		return true
	}
	if opts.IsKnownRecordedValue != nil && mySQLNumberDigitCount(liveVal) >= 6 && opts.IsKnownRecordedValue(liveVal) {
		return true
	}
	if (opts.IndexIncomplete || opts.IndexBudgetCapped) && mySQLNumberDigitCount(liveVal) >= 6 {
		return true
	}
	if opts.SeenClear != nil &&
		((mySQLNumberDigitCount(recVal) >= 6 && opts.SeenClear(recVal)) ||
			(mySQLNumberDigitCount(liveVal) >= 6 && opts.SeenClear(liveVal))) {
		return true
	}
	return false
}

// resolveMySQLDynamicField also reports whether the drift path is an unnamed
// SQL comparison expression value (e.g. WEEKDAY(start) + 1 = 4 -> 5).
// JSON leaves, raw unparsed SQL, INSERT VALUES, LIMIT/OFFSET, ORDER/GROUP BY,
// and named column/aggregate expressions always return allowUnnamedNum=false.
func resolveMySQLDynamicField(fieldPath string, names sqlFieldNames, attrNames []string) (string, bool) {
	if key, isJSON := strings.CutPrefix(fieldPath, "json:"); isJSON {
		return key, false
	}
	if rest, ok := strings.CutPrefix(fieldPath, "body.query.literals."); ok {
		if idx, err := strconv.Atoi(rest); err == nil && idx >= 0 && idx < len(names.litCols) {
			unnamed := idx < len(names.litUnnamedExpr) && names.litUnnamedExpr[idx]
			return names.litCols[idx], unnamed
		}
		return "", false
	}
	if rest, ok := strings.CutPrefix(fieldPath, "body.parameters."); ok {
		dot := strings.IndexByte(rest, '.')
		if dot > 0 {
			if idx, err := strconv.Atoi(rest[:dot]); err == nil && idx >= 0 && idx < len(names.paramCols) {
				unnamed := idx < len(names.paramUnnamedExpr) && names.paramUnnamedExpr[idx]
				return names.paramCols[idx], unnamed
			}
		}
		return "", false
	}
	if rest, ok := strings.CutPrefix(fieldPath, "body.attributes."); ok {
		dot := strings.IndexByte(rest, '.')
		if dot > 0 {
			name := rest[:dot]
			if idx, err := strconv.Atoi(name); err == nil && idx >= 0 && idx < len(attrNames) {
				return attrNames[idx], false
			}
			return name, false
		}
		return "", false
	}
	return "", false
}

func extractLiveAttrNames(req mysql.Request) []string {
	if req.Header == nil {
		return nil
	}
	switch req.Header.Type {
	case comStmtExecute:
		ep, ok := req.Message.(*mysql.StmtExecutePacket)
		if !ok || ep == nil || len(ep.Parameters) == 0 {
			return nil
		}
		out := make([]string, len(ep.Parameters))
		for i, p := range ep.Parameters {
			out[i] = p.Name
		}
		return out
	case comQuery:
		qp, ok := req.Message.(*mysql.QueryPacket)
		if !ok || qp == nil || len(qp.Parameters) == 0 {
			return nil
		}
		out := make([]string, len(qp.Parameters))
		for i, p := range qp.Parameters {
			out[i] = p.Name
		}
		return out
	default:
		return nil
	}
}

type mysqlDynamicNoticeSlot struct{}

const maxMySQLNoticeKeysPerSet = 64

type mysqlReadHighWater struct {
	reqAt       time.Time
	mockName    string
	fromOutside bool
	resp        *mysql.Response
}

type mysqlExactReadKey struct {
	cmdKey   [32]byte
	viewRev  uint64
	outside  bool
	hasPause bool
	curPause int
	winIdx   int
}

type mysqlExactReadInFlightKey struct {
	viewRev uint64
	name    string
}

type mysqlDynamicNoticeState struct {
	mu                   sync.Mutex
	setKey               uint64
	outsideEpoch         uint64
	outsideSetGen        uint64
	scopeViewKey         uint64
	seen                 map[string]struct{}
	overflowNotified     bool
	served               map[string]struct{}
	servedByCtx          map[string]*wire.DecodeContext
	outsideServed        map[string]struct{}
	outsideChangedUsed   map[string]struct{}
	workerInTestServed   map[string]struct{}
	outsideLastRead      map[[32]byte]*mysql.Response
	outsideWriteTakers   map[[32]byte]*mysql.Response
	outsideWriteGapUsed  map[[32]byte]mysqlOutsideGapID
	readHighWater        map[[32]byte]mysqlReadHighWater
	exactReadInFlight    map[mysqlExactReadInFlightKey]int
	exactReadLastPresent map[mysqlExactReadKey]*models.Mock
	servedWrites         []*models.Mock
}

type mysqlOutsideGapID struct {
	epoch    uint64
	hasScope bool
	scope    uint64
	bounds   uint64
	reads    uint64
}

func currentMySQLOutsideGapID(mockDb integrations.MockMemDb) (mysqlOutsideGapID, bool) {
	if mockDb == nil {
		return mysqlOutsideGapID{}, false
	}
	round := integrations.MarkCallRound(mockDb)
	if !round.Read() || round.BeforeFirstTest() || round.Test() != "" {
		return mysqlOutsideGapID{}, false
	}
	at, hasRound := round.Round()
	if scope, hasScope := round.VariableScope(); hasScope && scope != 0 {
		return mysqlOutsideGapID{
			epoch:    at.Epoch,
			hasScope: true,
			scope:    scope,
		}, true
	}
	if hasRound {
		return mysqlOutsideGapID{
			epoch:  at.Epoch,
			bounds: at.Bounds,
			reads:  round.Reads(),
		}, true
	}
	return mysqlOutsideGapID{
		epoch: round.Epoch(),
		reads: round.Reads(),
	}, true
}

func mysqlCrossZoneOffsetsDiffer(recAt, now time.Time) bool {
	if recAt.IsZero() {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	_, recOff := recAt.Zone()
	_, nowOff := now.Zone()
	return recOff != nowOff
}

// mysqlServedScopeKey returns the current (setKey, viewKey) pair used to scope
// replay-served tracking. viewKey changes on every ServeExactTest (including a
// retry of the same test), test close, or set restage while remaining constant
// across calls within the same open test or outside-test period.
func mysqlServedScopeKey(target integrations.MockMemDb) (uint64, uint64) {
	setKey := mysqlNoticeSetKey(target)
	if target == nil {
		return setKey, 0
	}
	if sr, ok := target.(integrations.SharedReads); ok {
		if view, _, hasOwned := sr.OwnedRecordings(); hasOwned && view != 0 {
			return setKey, (uint64(1) << 63) | view
		}
	}
	if gen, ok := integrations.StagingGenerationOf(target, models.MySQL); ok && gen != 0 && integrations.KeptGeneration(gen) {
		return setKey, gen
	}
	if gen, ok := integrations.StagingGenerationOf(target, ""); ok && gen != 0 && integrations.KeptGeneration(gen) {
		return setKey, gen
	}
	return setKey, setKey
}

const (
	maxMySQLReplayServedTracked = 65536
	maxMySQLOutsideWritesCached = 256
)

// mysqlSpentClockWriteMemo memoizes mysqlHasSpentOwnClockWrite and its
// reordered sibling once per live call (outside candidate loops) to avoid
// O(N^3) rescans on multi-row fixed-date writes.
type mysqlSpentClockWriteMemo struct {
	checked          bool
	result           bool
	reorderedChecked bool
	reorderedResult  bool
}

type mysqlNoticeMark uint8

const (
	mysqlNoticeSkip mysqlNoticeMark = iota
	mysqlNoticeEmit
	mysqlNoticeOverflow
)

func mysqlOutsideKeys(mockDb integrations.MockMemDb) (epoch, recGen uint64) {
	target := unwrapMySQLRootMockDb(mockDb)
	if target == nil {
		return 0, 0
	}
	if ep, ok := integrations.StagingEpochOf(target); ok && ep != 0 && integrations.KeptGeneration(ep) {
		epoch = ep
	}
	if gen, ok := integrations.RecordedSetGenOf(target); ok && gen != 0 && integrations.KeptGeneration(gen) {
		recGen = gen
	}
	return epoch, recGen
}

// outsideStaleLocked reports whether the staged set has genuinely moved on
// (a new test set or ResetForReplaySession), distinguishing that from mid-set
// SetFilteredMocks/SetUnFilteredMocks (bumps recGen only, keeps epoch) and
// unit-test SetMocksWithWindow after SetRecordedAll (bumps epoch only, keeps
// recGen).
func (s *mysqlDynamicNoticeState) outsideStaleLocked(curEpoch, curGen uint64) bool {
	epochMoved := curEpoch != 0 && s.outsideEpoch != 0 && curEpoch != s.outsideEpoch
	genMoved := curGen != 0 && s.outsideSetGen != 0 && curGen != s.outsideSetGen
	if s.outsideEpoch != 0 && s.outsideSetGen != 0 && curEpoch != 0 && curGen != 0 {
		return epochMoved && genMoved
	}
	return epochMoved || genMoved
}

func (s *mysqlDynamicNoticeState) clearOutsideLocked() {
	s.outsideServed = nil
	s.outsideChangedUsed = nil
	s.workerInTestServed = nil
	s.outsideLastRead = nil
	s.outsideWriteTakers = nil
	s.outsideWriteGapUsed = nil
	s.readHighWater = nil
	s.exactReadInFlight = nil
	s.exactReadLastPresent = nil
	s.outsideEpoch = 0
	s.outsideSetGen = 0
}

func (s *mysqlDynamicNoticeState) recordOutsideKeysLocked(curEpoch, curGen uint64) {
	if curEpoch != 0 && s.outsideEpoch == 0 {
		s.outsideEpoch = curEpoch
	}
	if curGen != 0 && s.outsideSetGen == 0 {
		s.outsideSetGen = curGen
	}
}

func mysqlNoticeSetKey(mockDb integrations.MockMemDb) uint64 {
	target := unwrapMySQLRootMockDb(mockDb)
	if target == nil {
		return 0
	}
	if gen, ok := integrations.RecordedSetGenOf(target); ok && gen != 0 && integrations.KeptGeneration(gen) {
		return gen
	}
	if epoch, ok := integrations.StagingEpochOf(target); ok && epoch != 0 {
		return epoch
	}
	return 0
}

func (s *mysqlDynamicNoticeState) markOnceForSet(setKey uint64, key string) mysqlNoticeMark {
	s.mu.Lock()
	defer s.mu.Unlock()
	if setKey != 0 && s.setKey != 0 && setKey != s.setKey {
		s.seen = nil
		s.overflowNotified = false
		s.served = nil
		s.servedWrites = nil
		s.scopeViewKey = 0
	}
	if setKey != 0 {
		s.setKey = setKey
	}
	if s.seen == nil {
		s.seen = make(map[string]struct{}, 8)
	}
	if _, ok := s.seen[key]; ok {
		return mysqlNoticeSkip
	}
	if len(s.seen) >= maxMySQLNoticeKeysPerSet {
		if s.overflowNotified {
			return mysqlNoticeSkip
		}
		s.overflowNotified = true
		return mysqlNoticeOverflow
	}
	s.seen[key] = struct{}{}
	return mysqlNoticeEmit
}

func (s *mysqlDynamicNoticeState) armWhenRestaged(mockDb integrations.MockMemDb, armedKey uint64) {
	target := unwrapMySQLRootMockDb(mockDb)
	if target == nil {
		return
	}
	var inArm atomic.Bool
	inArm.Store(true)
	integrations.WhenRestaged(target, mysqlDynamicNoticeSlot{}, func() {
		curKey := mysqlNoticeSetKey(target)
		curEpoch, curGen := mysqlOutsideKeys(target)
		s.mu.Lock()
		sameSet := curKey != 0 && s.setKey != 0 && curKey == s.setKey
		if !sameSet {
			s.seen = nil
			s.overflowNotified = false
			s.served = nil
			s.servedByCtx = nil
			s.servedWrites = nil
			s.setKey = 0
			s.scopeViewKey = 0
		}
		if s.outsideStaleLocked(curEpoch, curGen) {
			s.clearOutsideLocked()
		}
		keepArmed := sameSet || len(s.outsideServed) > 0 || len(s.outsideChangedUsed) > 0 || len(s.outsideLastRead) > 0 || len(s.outsideWriteTakers) > 0 || len(s.readHighWater) > 0 || len(s.exactReadInFlight) > 0 || len(s.exactReadLastPresent) > 0
		s.mu.Unlock()
		if keepArmed && !inArm.Load() {
			s.armWhenRestaged(target, curKey)
		}
	})
	inArm.Store(false)
	// Post-arm staleness check: if ResetForReplaySession or a new test set
	// fired between markOnceForSet and WhenRestaged registration, clear stale
	// prior-set entries immediately.
	if curKey := mysqlNoticeSetKey(target); armedKey != 0 && curKey != armedKey {
		curEpoch, curGen := mysqlOutsideKeys(target)
		s.mu.Lock()
		if s.setKey == armedKey {
			s.seen = nil
			s.overflowNotified = false
			s.served = nil
			s.servedByCtx = nil
			s.servedWrites = nil
			s.setKey = 0
			s.scopeViewKey = 0
		}
		if s.outsideStaleLocked(curEpoch, curGen) {
			s.clearOutsideLocked()
		}
		s.mu.Unlock()
	}
}

func isMySQLMockServedInReplay(mockDb integrations.MockMemDb, mockName string) bool {
	if mockDb == nil || mockName == "" {
		return false
	}
	target := unwrapMySQLRootMockDb(mockDb)
	if target == nil {
		return false
	}
	v, ok := integrations.Keep(target, mysqlDynamicNoticeSlot{}, func() any {
		return &mysqlDynamicNoticeState{}
	})
	if !ok {
		return false
	}
	state, ok := v.(*mysqlDynamicNoticeState)
	if !ok || state == nil {
		return false
	}
	curSet, curView := mysqlServedScopeKey(target)
	state.mu.Lock()
	defer state.mu.Unlock()
	if curSet != 0 && state.setKey != 0 && curSet != state.setKey {
		return false
	}
	if curView != 0 && state.scopeViewKey != 0 && curView != state.scopeViewKey {
		return false
	}
	_, served := state.served[mockName]
	return served
}

// mysqlStoreOutsideUsed reports whether name is marked used in the store-level
// outside-pool usage ledgers (which persist across test/gap transitions).
func mysqlStoreOutsideUsed(mockDb integrations.MockMemDb, name string) bool {
	if mockDb == nil || name == "" {
		return false
	}
	if integrations.IsOutsidePoolUsed(mockDb, name) || integrations.OutsideUsedBetween(mockDb, name) {
		return true
	}
	if root := unwrapMySQLRootMockDb(mockDb); root != nil {
		return integrations.IsOutsidePoolUsed(root, name) || integrations.OutsideUsedBetween(root, name)
	}
	return false
}

func mysqlStoreIsWorkerScope(mockDb integrations.MockMemDb, name string) bool {
	if mockDb == nil || name == "" {
		return false
	}
	if integrations.IsWorkerScopeMock(mockDb, name) {
		return true
	}
	if root := unwrapMySQLRootMockDb(mockDb); root != nil {
		return integrations.IsWorkerScopeMock(root, name)
	}
	return false
}

func isMySQLOutsideMockUsed(mockDb integrations.MockMemDb, mockName string) bool {
	return isMySQLOutsideMockUsedOpt(mockDb, mockName, false)
}

func isMySQLOutsideMockUsedOpt(mockDb integrations.MockMemDb, mockName string, ignoreStoreOutsideUsed bool) bool {
	if mockDb == nil || mockName == "" {
		return false
	}
	if !ignoreStoreOutsideUsed && mysqlStoreOutsideUsed(mockDb, mockName) {
		return true
	}
	// For ServeExactWorker recordings, the store's outside-pool markers plus
	// in-test worker serves in this set are authoritative; RestartExactKey
	// clears the store's outside markers without touching outside-only restarts.
	if mysqlStoreIsWorkerScope(mockDb, mockName) {
		target := unwrapMySQLRootMockDb(mockDb)
		if target == nil {
			return false
		}
		v, ok := integrations.Keep(target, mysqlDynamicNoticeSlot{}, func() any {
			return &mysqlDynamicNoticeState{}
		})
		if !ok {
			return false
		}
		state, ok := v.(*mysqlDynamicNoticeState)
		if !ok || state == nil {
			return false
		}
		curEpoch, curGen := mysqlOutsideKeys(target)
		state.mu.Lock()
		defer state.mu.Unlock()
		if state.outsideStaleLocked(curEpoch, curGen) {
			return false
		}
		_, inTest := state.workerInTestServed[mockName]
		return inTest
	}
	if isMySQLMockServedInReplay(mockDb, mockName) {
		return true
	}
	target := unwrapMySQLRootMockDb(mockDb)
	if target == nil {
		return false
	}
	v, ok := integrations.Keep(target, mysqlDynamicNoticeSlot{}, func() any {
		return &mysqlDynamicNoticeState{}
	})
	if !ok {
		return false
	}
	state, ok := v.(*mysqlDynamicNoticeState)
	if !ok || state == nil {
		return false
	}
	curEpoch, curGen := mysqlOutsideKeys(target)
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.outsideStaleLocked(curEpoch, curGen) {
		return false
	}
	_, used := state.outsideServed[mockName]
	return used
}

// claimMySQLOutsideMock atomically claims mockName for an outside-test changed
// write so two concurrent outside connections never serve the same recording.
func claimMySQLOutsideMock(mockDb integrations.MockMemDb, mockName string) bool {
	return claimMySQLOutsideMockOpt(mockDb, mockName, false)
}

func claimMySQLOutsideMockOpt(mockDb integrations.MockMemDb, mockName string, allowStoreOutsideUsed bool) bool {
	if mockDb == nil || mockName == "" || isProbeMockDb(mockDb) {
		return true
	}
	if !allowStoreOutsideUsed && mysqlStoreOutsideUsed(mockDb, mockName) {
		return false
	}
	target := unwrapMySQLRootMockDb(mockDb)
	if target == nil {
		return true
	}
	v, ok := integrations.Keep(target, mysqlDynamicNoticeSlot{}, func() any {
		return &mysqlDynamicNoticeState{}
	})
	if !ok {
		return true
	}
	state, ok := v.(*mysqlDynamicNoticeState)
	if !ok || state == nil {
		return true
	}
	setKey, viewKey := mysqlServedScopeKey(target)
	curEpoch, curGen := mysqlOutsideKeys(target)
	state.mu.Lock()
	if setKey != 0 && state.setKey != 0 && setKey != state.setKey {
		state.seen = nil
		state.overflowNotified = false
		state.served = nil
		state.servedByCtx = nil
		state.servedWrites = nil
		state.scopeViewKey = 0
	} else if viewKey != 0 && state.scopeViewKey != 0 && viewKey != state.scopeViewKey {
		state.served = nil
		state.servedByCtx = nil
		state.servedWrites = nil
	}
	if state.outsideStaleLocked(curEpoch, curGen) {
		state.clearOutsideLocked()
	}
	needArm := len(state.served) == 0 && len(state.seen) == 0 && len(state.outsideServed) == 0 && len(state.outsideChangedUsed) == 0 && len(state.outsideLastRead) == 0 && len(state.readHighWater) == 0
	if setKey != 0 {
		state.setKey = setKey
	}
	state.recordOutsideKeysLocked(curEpoch, curGen)
	if viewKey != 0 {
		state.scopeViewKey = viewKey
	}
	if _, already := state.outsideServed[mockName]; already {
		state.mu.Unlock()
		return false
	}
	if _, already := state.served[mockName]; already {
		state.mu.Unlock()
		return false
	}
	if state.outsideServed == nil {
		state.outsideServed = make(map[string]struct{}, 16)
	}
	if len(state.outsideServed) < maxMySQLReplayServedTracked {
		state.outsideServed[mockName] = struct{}{}
	}
	state.mu.Unlock()
	if needArm {
		state.armWhenRestaged(target, setKey)
	}
	tryClaimMySQLStartWriteInOpenTest(mockDb, mockName)
	return true
}

// isMySQLOutsideChangedUsed reports whether mockName has already been used by
// a changed call outside a test (second ledger). Equal calls and open tests
// ignore this ledger so a changed outside call never consumes a recording that
// belongs to an equal call or to a test.
func isMySQLOutsideChangedUsed(mockDb integrations.MockMemDb, mockName string) bool {
	if mockDb == nil || mockName == "" {
		return false
	}
	target := unwrapMySQLRootMockDb(mockDb)
	if target == nil {
		return false
	}
	v, ok := integrations.Keep(target, mysqlDynamicNoticeSlot{}, func() any {
		return &mysqlDynamicNoticeState{}
	})
	if !ok {
		return false
	}
	state, ok := v.(*mysqlDynamicNoticeState)
	if !ok || state == nil {
		return false
	}
	curEpoch, curGen := mysqlOutsideKeys(target)
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.outsideStaleLocked(curEpoch, curGen) {
		return false
	}
	_, used := state.outsideChangedUsed[mockName]
	return used
}

// isMySQLOutsideUsedByEitherLedger reports whether mockName is already taken
// in either the exact/consumed ledger or the changed-outside-call ledger.
func isMySQLOutsideUsedByEitherLedger(mockDb integrations.MockMemDb, mockName string) bool {
	return isMySQLOutsideMockUsed(mockDb, mockName) || isMySQLOutsideChangedUsed(mockDb, mockName)
}

// mysqlOutsideFilterChangedUsed partitions cands into recordings not yet in
// the second ledger (changed outside calls) and those already claimed there,
// preserving relative order under a single state lock with zero allocations
// when the changed-call ledger is empty.
func mysqlOutsideFilterChangedUsed(mockDb integrations.MockMemDb, cands []*models.Mock) (unused, changedUsed []*models.Mock) {
	if mockDb == nil || len(cands) == 0 {
		return cands, nil
	}
	target := unwrapMySQLRootMockDb(mockDb)
	if target == nil {
		return cands, nil
	}
	v, ok := integrations.Keep(target, mysqlDynamicNoticeSlot{}, func() any {
		return &mysqlDynamicNoticeState{}
	})
	if !ok {
		return cands, nil
	}
	state, ok := v.(*mysqlDynamicNoticeState)
	if !ok || state == nil {
		return cands, nil
	}
	curEpoch, curGen := mysqlOutsideKeys(target)
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.outsideStaleLocked(curEpoch, curGen) || len(state.outsideChangedUsed) == 0 {
		return cands, nil
	}
	for i, m := range cands {
		if m == nil {
			continue
		}
		if _, used := state.outsideChangedUsed[m.Name]; !used {
			continue
		}
		unused = make([]*models.Mock, i, len(cands)-1)
		copy(unused, cands[:i])
		changedUsed = append(changedUsed, m)
		for _, rest := range cands[i+1:] {
			if rest == nil {
				continue
			}
			if _, u := state.outsideChangedUsed[rest.Name]; u {
				changedUsed = append(changedUsed, rest)
			} else {
				unused = append(unused, rest)
			}
		}
		return unused, changedUsed
	}
	return cands, nil
}

// claimMySQLOutsideChangedMock atomically marks mockName in the second ledger
// (changed calls outside a test) ONLY when neither ledger holds it.
func claimMySQLOutsideChangedMock(mockDb integrations.MockMemDb, mockName string) bool {
	if mockDb == nil || mockName == "" || isProbeMockDb(mockDb) {
		return true
	}
	if mysqlStoreOutsideUsed(mockDb, mockName) {
		return false
	}
	target := unwrapMySQLRootMockDb(mockDb)
	if target == nil {
		return true
	}
	v, ok := integrations.Keep(target, mysqlDynamicNoticeSlot{}, func() any {
		return &mysqlDynamicNoticeState{}
	})
	if !ok {
		return true
	}
	state, ok := v.(*mysqlDynamicNoticeState)
	if !ok || state == nil {
		return true
	}
	setKey, viewKey := mysqlServedScopeKey(target)
	curEpoch, curGen := mysqlOutsideKeys(target)
	state.mu.Lock()
	if setKey != 0 && state.setKey != 0 && setKey != state.setKey {
		state.seen = nil
		state.overflowNotified = false
		state.served = nil
		state.servedByCtx = nil
		state.servedWrites = nil
		state.scopeViewKey = 0
	} else if viewKey != 0 && state.scopeViewKey != 0 && viewKey != state.scopeViewKey {
		state.served = nil
		state.servedByCtx = nil
		state.servedWrites = nil
	}
	if state.outsideStaleLocked(curEpoch, curGen) {
		state.clearOutsideLocked()
	}
	needArm := len(state.served) == 0 && len(state.seen) == 0 && len(state.outsideServed) == 0 && len(state.outsideChangedUsed) == 0 && len(state.outsideLastRead) == 0 && len(state.readHighWater) == 0
	if setKey != 0 {
		state.setKey = setKey
	}
	state.recordOutsideKeysLocked(curEpoch, curGen)
	if viewKey != 0 {
		state.scopeViewKey = viewKey
	}
	if _, already := state.outsideServed[mockName]; already {
		state.mu.Unlock()
		return false
	}
	if _, already := state.outsideChangedUsed[mockName]; already {
		state.mu.Unlock()
		return false
	}
	if _, already := state.served[mockName]; already {
		state.mu.Unlock()
		return false
	}
	if state.outsideChangedUsed == nil {
		state.outsideChangedUsed = make(map[string]struct{}, 16)
	}
	if len(state.outsideChangedUsed) < maxMySQLReplayServedTracked {
		state.outsideChangedUsed[mockName] = struct{}{}
	}
	state.mu.Unlock()
	if needArm {
		state.armWhenRestaged(target, setKey)
	}
	tryClaimMySQLStartWriteInOpenTest(mockDb, mockName)
	return true
}

// markMySQLOutsideChangedUsed records mockName in the second ledger without
// touching the store or the exact-call ledger.
func markMySQLOutsideChangedUsed(mockDb integrations.MockMemDb, mockName string) {
	if mockDb == nil || mockName == "" || isProbeMockDb(mockDb) {
		return
	}
	target := unwrapMySQLRootMockDb(mockDb)
	if target == nil {
		return
	}
	v, ok := integrations.Keep(target, mysqlDynamicNoticeSlot{}, func() any {
		return &mysqlDynamicNoticeState{}
	})
	if !ok {
		return
	}
	state, ok := v.(*mysqlDynamicNoticeState)
	if !ok || state == nil {
		return
	}
	setKey, _ := mysqlServedScopeKey(target)
	curEpoch, curGen := mysqlOutsideKeys(target)
	state.mu.Lock()
	if state.outsideStaleLocked(curEpoch, curGen) {
		state.clearOutsideLocked()
	}
	needArm := len(state.served) == 0 && len(state.seen) == 0 && len(state.outsideServed) == 0 && len(state.outsideChangedUsed) == 0 && len(state.outsideLastRead) == 0 && len(state.readHighWater) == 0
	if setKey != 0 {
		state.setKey = setKey
	}
	state.recordOutsideKeysLocked(curEpoch, curGen)
	if state.outsideChangedUsed == nil {
		state.outsideChangedUsed = make(map[string]struct{}, 16)
	}
	if len(state.outsideChangedUsed) < maxMySQLReplayServedTracked {
		state.outsideChangedUsed[mockName] = struct{}{}
	}
	state.mu.Unlock()
	if needArm {
		state.armWhenRestaged(target, setKey)
	}
	tryClaimMySQLStartWriteInOpenTest(mockDb, mockName)
}

func unclaimMySQLOutsideChangedMock(mockDb integrations.MockMemDb, mockName string) {
	if mockDb == nil || mockName == "" || isProbeMockDb(mockDb) {
		return
	}
	target := unwrapMySQLRootMockDb(mockDb)
	if target == nil {
		return
	}
	v, ok := integrations.Keep(target, mysqlDynamicNoticeSlot{}, func() any {
		return &mysqlDynamicNoticeState{}
	})
	if !ok {
		return
	}
	state, ok := v.(*mysqlDynamicNoticeState)
	if !ok || state == nil {
		return
	}
	state.mu.Lock()
	delete(state.outsideChangedUsed, mockName)
	state.mu.Unlock()
	releaseMySQLStartWriteInOpenTest(mockDb, mockName)
}

// noteMySQLOutsideLastRead remembers the last response served to an exact read
// outside every test so polling reads whose recordings are all spent repeat
// the last recorded answer instead of refusing.
func noteMySQLOutsideLastRead(mockDb integrations.MockMemDb, req mysql.Request, decodeCtx *wire.DecodeContext, resp *mysql.Response) {
	if mockDb == nil || resp == nil || req.Header == nil || isProbeMockDb(mockDb) || !integrations.ExactServing(mockDb) {
		return
	}
	if req.Header.Type != comQuery && req.Header.Type != comStmtExecute {
		return
	}
	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	key, keyOK := mysqlCommandKey(req, decodeCtx, liveDB, liveUser)
	if !keyOK {
		return
	}
	target := unwrapMySQLRootMockDb(mockDb)
	if target == nil {
		return
	}
	v, ok := integrations.Keep(target, mysqlDynamicNoticeSlot{}, func() any {
		return &mysqlDynamicNoticeState{}
	})
	if !ok {
		return
	}
	state, ok := v.(*mysqlDynamicNoticeState)
	if !ok || state == nil {
		return
	}
	cp := *resp
	setKey, _ := mysqlServedScopeKey(target)
	curEpoch, curGen := mysqlOutsideKeys(target)
	state.mu.Lock()
	if state.outsideStaleLocked(curEpoch, curGen) {
		state.clearOutsideLocked()
	}
	needArm := len(state.served) == 0 && len(state.seen) == 0 && len(state.outsideServed) == 0 && len(state.outsideChangedUsed) == 0 && len(state.outsideLastRead) == 0 && len(state.readHighWater) == 0
	if setKey != 0 {
		state.setKey = setKey
	}
	state.recordOutsideKeysLocked(curEpoch, curGen)
	if state.outsideLastRead == nil {
		state.outsideLastRead = make(map[[32]byte]*mysql.Response, 16)
	}
	if _, exists := state.outsideLastRead[key]; exists || len(state.outsideLastRead) < maxMySQLReplayServedTracked {
		state.outsideLastRead[key] = &cp
	}
	state.mu.Unlock()
	if needArm {
		state.armWhenRestaged(target, setKey)
	}
}

func lookupMySQLOutsideLastRead(mockDb integrations.MockMemDb, req mysql.Request, decodeCtx *wire.DecodeContext) *mysql.Response {
	if mockDb == nil || req.Header == nil || !integrations.ExactServing(mockDb) {
		return nil
	}
	if req.Header.Type != comQuery && req.Header.Type != comStmtExecute {
		return nil
	}
	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	key, keyOK := mysqlCommandKey(req, decodeCtx, liveDB, liveUser)
	if !keyOK {
		return nil
	}
	target := unwrapMySQLRootMockDb(mockDb)
	if target == nil {
		return nil
	}
	v, ok := integrations.Keep(target, mysqlDynamicNoticeSlot{}, func() any {
		return &mysqlDynamicNoticeState{}
	})
	if !ok {
		return nil
	}
	state, ok := v.(*mysqlDynamicNoticeState)
	if !ok || state == nil {
		return nil
	}
	curEpoch, curGen := mysqlOutsideKeys(target)
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.outsideStaleLocked(curEpoch, curGen) {
		return nil
	}
	resp := state.outsideLastRead[key]
	if resp == nil {
		return nil
	}
	cp := *resp
	return &cp
}

// noteMySQLOutsideWriteTaker records the last outside write response served
// for this live caller (clock-date/time slots normalized, non-clock values
// verbatim) so the same live caller may repeat its already-taken outside write
// at most once per gap between tests while a different caller stays refused.
func noteMySQLOutsideWriteTaker(mockDb integrations.MockMemDb, req mysql.Request, decodeCtx *wire.DecodeContext, resp *mysql.Response) {
	if mockDb == nil || resp == nil || req.Header == nil || isProbeMockDb(mockDb) {
		return
	}
	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	key, keyOK := mysqlOutsideWriteCallerKey(req, decodeCtx, liveDB, liveUser)
	if !keyOK {
		return
	}
	target := unwrapMySQLRootMockDb(mockDb)
	if target == nil {
		return
	}
	v, ok := integrations.Keep(target, mysqlDynamicNoticeSlot{}, func() any {
		return &mysqlDynamicNoticeState{}
	})
	if !ok {
		return
	}
	state, ok := v.(*mysqlDynamicNoticeState)
	if !ok || state == nil {
		return
	}
	cp := *resp
	setKey, _ := mysqlServedScopeKey(target)
	curEpoch, curGen := mysqlOutsideKeys(target)
	gapID, inGap := currentMySQLOutsideGapID(mockDb)
	state.mu.Lock()
	if state.outsideStaleLocked(curEpoch, curGen) {
		state.clearOutsideLocked()
	}
	needArm := len(state.served) == 0 && len(state.seen) == 0 && len(state.outsideServed) == 0 && len(state.outsideChangedUsed) == 0 && len(state.outsideLastRead) == 0 && len(state.outsideWriteTakers) == 0 && len(state.outsideWriteGapUsed) == 0 && len(state.readHighWater) == 0
	if setKey != 0 {
		state.setKey = setKey
	}
	state.recordOutsideKeysLocked(curEpoch, curGen)
	if state.outsideWriteTakers == nil {
		state.outsideWriteTakers = make(map[[32]byte]*mysql.Response, 16)
	}
	if _, exists := state.outsideWriteTakers[key]; exists || len(state.outsideWriteTakers) < maxMySQLReplayServedTracked {
		state.outsideWriteTakers[key] = &cp
		if inGap {
			if state.outsideWriteGapUsed == nil {
				state.outsideWriteGapUsed = make(map[[32]byte]mysqlOutsideGapID, 16)
			}
			state.outsideWriteGapUsed[key] = gapID
		}
	}
	state.mu.Unlock()
	if needArm {
		state.armWhenRestaged(target, setKey)
	}
}

// lookupMySQLOutsideWriteGapRepeat returns the previously served outside write
// response for this exact live caller at most once per gap after the first
// test (!isMySQLAtAppStart). It never answers at app start (before the first
// test), never answers a second time in the same gap, and never records or
// consumes gap state for a refused caller that did not take the write.
func lookupMySQLOutsideWriteGapRepeat(mockDb integrations.MockMemDb, req mysql.Request, decodeCtx *wire.DecodeContext) *mysql.Response {
	if mockDb == nil || req.Header == nil || !integrations.ExactServing(mockDb) || isMySQLAtAppStart(mockDb) || integrations.MockReplaySession(mockDb) {
		return nil
	}
	gapID, inGap := currentMySQLOutsideGapID(mockDb)
	if !inGap {
		return nil
	}
	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	key, keyOK := mysqlOutsideWriteCallerKey(req, decodeCtx, liveDB, liveUser)
	if !keyOK {
		return nil
	}
	target := unwrapMySQLRootMockDb(mockDb)
	if target == nil {
		return nil
	}
	v, ok := integrations.Keep(target, mysqlDynamicNoticeSlot{}, func() any {
		return &mysqlDynamicNoticeState{}
	})
	if !ok {
		return nil
	}
	state, ok := v.(*mysqlDynamicNoticeState)
	if !ok || state == nil {
		return nil
	}
	curEpoch, curGen := mysqlOutsideKeys(target)
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.outsideStaleLocked(curEpoch, curGen) {
		return nil
	}
	resp := state.outsideWriteTakers[key]
	if resp == nil {
		return nil
	}
	if !mysqlRespIsBareOKReceipt(resp) {
		if prevGap, used := state.outsideWriteGapUsed[key]; used && prevGap == gapID {
			return nil
		}
		if state.outsideWriteGapUsed == nil {
			state.outsideWriteGapUsed = make(map[[32]byte]mysqlOutsideGapID, 16)
		}
		state.outsideWriteGapUsed[key] = gapID
	}
	cp := *resp
	return &cp
}

// noteMySQLWorkerInTestServed records that a ServeExactWorker recording
// answered inside an open test so a following gap advances past it to the next
// unused worker recording.
func noteMySQLWorkerInTestServed(mockDb integrations.MockMemDb, mockName string) {
	if mockDb == nil || mockName == "" || isProbeMockDb(mockDb) {
		return
	}
	target := unwrapMySQLRootMockDb(mockDb)
	if target == nil {
		return
	}
	v, ok := integrations.Keep(target, mysqlDynamicNoticeSlot{}, func() any {
		return &mysqlDynamicNoticeState{}
	})
	if !ok {
		return
	}
	state, ok := v.(*mysqlDynamicNoticeState)
	if !ok || state == nil {
		return
	}
	setKey, _ := mysqlServedScopeKey(target)
	curEpoch, curGen := mysqlOutsideKeys(target)
	state.mu.Lock()
	if state.outsideStaleLocked(curEpoch, curGen) {
		state.clearOutsideLocked()
	}
	needArm := len(state.served) == 0 && len(state.seen) == 0 && len(state.outsideServed) == 0 && len(state.outsideChangedUsed) == 0 && len(state.outsideLastRead) == 0 && len(state.readHighWater) == 0 && len(state.workerInTestServed) == 0
	if setKey != 0 {
		state.setKey = setKey
	}
	state.recordOutsideKeysLocked(curEpoch, curGen)
	if state.workerInTestServed == nil {
		state.workerInTestServed = make(map[string]struct{}, 16)
	}
	if len(state.workerInTestServed) < maxMySQLReplayServedTracked {
		state.workerInTestServed[mockName] = struct{}{}
	}
	state.mu.Unlock()
	if needArm {
		state.armWhenRestaged(target, setKey)
	}
}

// noteMySQLReadHighWater records the newest recorded timestamp and response
// served for an exact repeatable read across the test set (both inside tests
// and between tests) so later outside-of-test polls never step backwards to
// an older recording, even an unused leftover from an earlier test or gap.
func noteMySQLReadHighWater(mockDb integrations.MockMemDb, req mysql.Request, decodeCtx *wire.DecodeContext, mock *models.Mock, resp *mysql.Response, fromOutside bool) {
	if mockDb == nil || mock == nil || resp == nil || req.Header == nil || isProbeMockDb(mockDb) || !integrations.ExactServing(mockDb) {
		return
	}
	if req.Header.Type != comQuery && req.Header.Type != comStmtExecute {
		return
	}
	reqAt := mock.Spec.ReqTimestampMock
	if reqAt.IsZero() {
		return
	}
	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	key, keyOK := mysqlCommandKey(req, decodeCtx, liveDB, liveUser)
	if !keyOK {
		return
	}
	target := unwrapMySQLRootMockDb(mockDb)
	if target == nil {
		return
	}
	v, ok := integrations.Keep(target, mysqlDynamicNoticeSlot{}, func() any {
		return &mysqlDynamicNoticeState{}
	})
	if !ok {
		return
	}
	state, ok := v.(*mysqlDynamicNoticeState)
	if !ok || state == nil {
		return
	}
	cp := *resp
	setKey, _ := mysqlServedScopeKey(target)
	curEpoch, curGen := mysqlOutsideKeys(target)
	state.mu.Lock()
	if state.outsideStaleLocked(curEpoch, curGen) {
		state.clearOutsideLocked()
	}
	needArm := len(state.served) == 0 && len(state.seen) == 0 && len(state.outsideServed) == 0 && len(state.outsideChangedUsed) == 0 && len(state.outsideLastRead) == 0 && len(state.readHighWater) == 0
	if setKey != 0 {
		state.setKey = setKey
	}
	state.recordOutsideKeysLocked(curEpoch, curGen)
	if state.readHighWater == nil {
		state.readHighWater = make(map[[32]byte]mysqlReadHighWater, 16)
	}
	prev, exists := state.readHighWater[key]
	entry := mysqlReadHighWater{
		reqAt:       reqAt,
		mockName:    mock.Name,
		fromOutside: fromOutside,
		resp:        &cp,
	}
	if !exists && len(state.readHighWater) < maxMySQLReplayServedTracked {
		state.readHighWater[key] = entry
	} else if exists && !reqAt.Before(prev.reqAt) {
		if reqAt.Equal(prev.reqAt) && prev.fromOutside {
			entry.fromOutside = true
		}
		state.readHighWater[key] = entry
	}
	state.mu.Unlock()
	if needArm {
		state.armWhenRestaged(target, setKey)
	}
}

func lookupMySQLReadHighWater(mockDb integrations.MockMemDb, req mysql.Request, decodeCtx *wire.DecodeContext) (time.Time, *mysql.Response, bool, bool) {
	if mockDb == nil || req.Header == nil || !integrations.ExactServing(mockDb) {
		return time.Time{}, nil, false, false
	}
	if req.Header.Type != comQuery && req.Header.Type != comStmtExecute {
		return time.Time{}, nil, false, false
	}
	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	key, keyOK := mysqlCommandKey(req, decodeCtx, liveDB, liveUser)
	if !keyOK {
		return time.Time{}, nil, false, false
	}
	target := unwrapMySQLRootMockDb(mockDb)
	if target == nil {
		return time.Time{}, nil, false, false
	}
	v, ok := integrations.Keep(target, mysqlDynamicNoticeSlot{}, func() any {
		return &mysqlDynamicNoticeState{}
	})
	if !ok {
		return time.Time{}, nil, false, false
	}
	state, ok := v.(*mysqlDynamicNoticeState)
	if !ok || state == nil {
		return time.Time{}, nil, false, false
	}
	curEpoch, curGen := mysqlOutsideKeys(target)
	state.mu.Lock()
	if state.outsideStaleLocked(curEpoch, curGen) {
		state.mu.Unlock()
		return time.Time{}, nil, false, false
	}
	entry, exists := state.readHighWater[key]
	if !exists || entry.reqAt.IsZero() {
		state.mu.Unlock()
		return time.Time{}, nil, false, false
	}
	var respCopy *mysql.Response
	if entry.resp != nil {
		cp := *entry.resp
		respCopy = &cp
	}
	state.mu.Unlock()
	// RestartExactKey resets the store's outside-pool usage markers without
	// restaging the set; drop stale pre-restart outside high-water entries.
	if entry.fromOutside && entry.mockName != "" &&
		integrations.OutsideTestView(mockDb) &&
		!mysqlStoreOutsideUsed(mockDb, entry.mockName) {
		return time.Time{}, nil, false, false
	}
	return entry.reqAt, respCopy, entry.fromOutside, true
}

func mysqlExactReadViewRev(mockDb integrations.MockMemDb) uint64 {
	if mockDb == nil {
		return 0
	}
	viewDb := unwrapMySQLViewMockDb(mockDb)
	if viewDb != nil {
		if rev, ok := integrations.OutsidePoolRevision(viewDb, models.MySQL); ok && rev != 0 && !integrations.KeptGeneration(rev) {
			return rev
		}
	}
	return 0
}

func mysqlExactReadKeyFor(
	mockDb integrations.MockMemDb,
	req mysql.Request,
	decodeCtx *wire.DecodeContext,
	outside bool,
	hasPause bool,
	curPause int,
	winIdx int,
) (mysqlExactReadKey, bool) {
	if req.Header == nil || (req.Header.Type != comQuery && req.Header.Type != comStmtExecute) {
		return mysqlExactReadKey{}, false
	}
	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	cmdKey, ok := mysqlCommandKey(req, decodeCtx, liveDB, liveUser)
	if !ok {
		return mysqlExactReadKey{}, false
	}
	return mysqlExactReadKey{
		cmdKey:   cmdKey,
		viewRev:  mysqlExactReadViewRev(mockDb),
		outside:  outside,
		hasPause: hasPause,
		curPause: curPause,
		winIdx:   winIdx,
	}, true
}

func (s *mysqlDynamicNoticeState) exactReadUsedLocked(mockDb integrations.MockMemDb, viewRev uint64, name string, outside bool, curSet, curView uint64) bool {
	if name == "" {
		return false
	}
	if s.exactReadInFlight[mysqlExactReadInFlightKey{viewRev: viewRev, name: name}] > 0 {
		return true
	}
	if outside {
		if mysqlStoreOutsideUsed(mockDb, name) {
			return true
		}
		if mysqlStoreIsWorkerScope(mockDb, name) {
			_, inTest := s.workerInTestServed[name]
			return inTest
		}
		sameView := (curSet == 0 || s.setKey == 0 || curSet == s.setKey) &&
			(curView == 0 || s.scopeViewKey == 0 || curView == s.scopeViewKey)
		if sameView {
			if _, ok := s.served[name]; ok {
				return true
			}
		}
		_, ok := s.outsideServed[name]
		return ok
	}
	if mysqlOutsideSnapshotUsed(mockDb, name) {
		return true
	}
	if _, inTest := s.workerInTestServed[name]; inTest {
		return true
	}
	if sg, hasSG := mockDb.(integrations.StagingGenerations); hasSG && sg.MockSpent(name) {
		return true
	}
	return false
}

func (s *mysqlDynamicNoticeState) exactReadLastPresentLocked(mockDb integrations.MockMemDb, ek mysqlExactReadKey, curSet, curView uint64) *models.Mock {
	m := s.exactReadLastPresent[ek]
	if m == nil {
		return nil
	}
	if m.Name != "" &&
		s.exactReadInFlight[mysqlExactReadInFlightKey{viewRev: ek.viewRev, name: m.Name}] == 0 &&
		integrations.OutsideTestView(mockDb) &&
		!mysqlStoreOutsideUsed(mockDb, m.Name) {
		spent := false
		if sg, hasSG := mockDb.(integrations.StagingGenerations); hasSG && sg.MockSpent(m.Name) {
			spent = true
		}
		if !spent && !s.exactReadUsedLocked(mockDb, ek.viewRev, m.Name, ek.outside, curSet, curView) {
			delete(s.exactReadLastPresent, ek)
			return nil
		}
	}
	return m
}

// tryClaimMySQLExactRead atomically claims an unused exact-read mock under the
// per-set notice state lock (the same lock used by resolveMySQLExactReadUnderLock)
// and records it as the last-used present-pause recording when isPresent is true.
// Returning claimed=false with alreadyUsed=true tells the caller another goroutine
// claimed or served this mock first so it can advance to the next unused copy or
// fall back to the last-used present-pause recording under the same lock.
func tryClaimMySQLExactRead(
	mockDb integrations.MockMemDb,
	req mysql.Request,
	decodeCtx *wire.DecodeContext,
	m *models.Mock,
	outside bool,
	hasPause bool,
	curPause int,
	winIdx int,
	isPresent bool,
) (claimed bool, alreadyUsed bool, release func(committed bool)) {
	if mockDb == nil || m == nil || m.Name == "" || isProbeMockDb(mockDb) {
		return false, false, nil
	}
	ek, okKey := mysqlExactReadKeyFor(mockDb, req, decodeCtx, outside, hasPause, curPause, winIdx)
	if !okKey {
		return false, false, nil
	}
	target := unwrapMySQLViewMockDb(mockDb)
	if target == nil {
		return false, false, nil
	}
	v, ok := integrations.Keep(target, mysqlDynamicNoticeSlot{}, func() any {
		return &mysqlDynamicNoticeState{}
	})
	if !ok {
		return false, false, nil
	}
	state, ok := v.(*mysqlDynamicNoticeState)
	if !ok || state == nil {
		return false, false, nil
	}
	setKey, viewKey := mysqlServedScopeKey(target)
	curEpoch, curGen := mysqlOutsideKeys(target)
	state.mu.Lock()
	if state.outsideStaleLocked(curEpoch, curGen) {
		state.clearOutsideLocked()
	}
	needArm := len(state.served) == 0 && len(state.seen) == 0 && len(state.outsideServed) == 0 &&
		len(state.outsideChangedUsed) == 0 && len(state.outsideLastRead) == 0 &&
		len(state.readHighWater) == 0 && len(state.workerInTestServed) == 0 &&
		len(state.exactReadInFlight) == 0 && len(state.exactReadLastPresent) == 0
	if setKey != 0 {
		state.setKey = setKey
	}
	state.recordOutsideKeysLocked(curEpoch, curGen)

	if state.exactReadUsedLocked(mockDb, ek.viewRev, m.Name, outside, setKey, viewKey) {
		if isPresent {
			if state.exactReadLastPresent == nil {
				state.exactReadLastPresent = make(map[mysqlExactReadKey]*models.Mock, 16)
			}
			prev := state.exactReadLastPresentLocked(mockDb, ek, setKey, viewKey)
			if prev == nil || !m.Spec.ReqTimestampMock.Before(prev.Spec.ReqTimestampMock) {
				if len(state.exactReadLastPresent) < maxMySQLReplayServedTracked || prev != nil {
					state.exactReadLastPresent[ek] = m
				}
			}
		}
		state.mu.Unlock()
		return false, true, nil
	}

	if state.exactReadInFlight == nil {
		state.exactReadInFlight = make(map[mysqlExactReadInFlightKey]int, 16)
	}
	flyKey := mysqlExactReadInFlightKey{viewRev: ek.viewRev, name: m.Name}
	state.exactReadInFlight[flyKey]++
	var prevLast *models.Mock
	if isPresent {
		if state.exactReadLastPresent == nil {
			state.exactReadLastPresent = make(map[mysqlExactReadKey]*models.Mock, 16)
		}
		prevLast = state.exactReadLastPresentLocked(mockDb, ek, setKey, viewKey)
		if prevLast == nil || !m.Spec.ReqTimestampMock.Before(prevLast.Spec.ReqTimestampMock) {
			if len(state.exactReadLastPresent) < maxMySQLReplayServedTracked || prevLast != nil {
				state.exactReadLastPresent[ek] = m
			}
		}
	}
	state.mu.Unlock()
	if needArm {
		state.armWhenRestaged(target, setKey)
	}
	mName := m.Name
	rel := func(committed bool) {
		state.mu.Lock()
		if n := state.exactReadInFlight[flyKey]; n <= 1 {
			delete(state.exactReadInFlight, flyKey)
		} else {
			state.exactReadInFlight[flyKey] = n - 1
		}
		if committed && outside && !mysqlStoreIsWorkerScope(mockDb, mName) {
			if state.outsideServed == nil {
				state.outsideServed = make(map[string]struct{}, 16)
			}
			if len(state.outsideServed) < maxMySQLReplayServedTracked {
				state.outsideServed[mName] = struct{}{}
			}
		} else if committed && !outside && mysqlStoreIsWorkerScope(mockDb, mName) {
			if state.workerInTestServed == nil {
				state.workerInTestServed = make(map[string]struct{}, 16)
			}
			if len(state.workerInTestServed) < maxMySQLReplayServedTracked {
				state.workerInTestServed[mName] = struct{}{}
			}
		}
		if !committed && isPresent && state.exactReadLastPresent[ek] == m {
			if prevLast != nil {
				state.exactReadLastPresent[ek] = prevLast
			} else {
				delete(state.exactReadLastPresent, ek)
			}
		}
		state.mu.Unlock()
	}
	return true, false, rel
}

// resolveMySQLExactReadUnderLock performs exact-read claim and fallback under
// ONE lock (state.mu) in strict order:
//
//  1. unused recording of the present pause
//  2. last used recording of the present pause (latest ReqTimestampMock)
//  3. unused recording of the newest older pause
//  4. last used recording of the newest older pause
func resolveMySQLExactReadUnderLock(
	mockDb integrations.MockMemDb,
	req mysql.Request,
	decodeCtx *wire.DecodeContext,
	cands []*models.Mock,
	outside bool,
	hasPause bool,
	curPause int,
	winIdx int,
	isPresentFn func(*models.Mock) bool,
	olderPauseRankFn func(*models.Mock) int,
	refused map[*models.Mock]struct{},
) (*models.Mock, bool, func(committed bool)) {
	if mockDb == nil || len(cands) == 0 || isProbeMockDb(mockDb) {
		return nil, false, nil
	}
	ek, okKey := mysqlExactReadKeyFor(mockDb, req, decodeCtx, outside, hasPause, curPause, winIdx)
	if !okKey {
		return nil, false, nil
	}
	target := unwrapMySQLViewMockDb(mockDb)
	if target == nil {
		return nil, false, nil
	}
	v, ok := integrations.Keep(target, mysqlDynamicNoticeSlot{}, func() any {
		return &mysqlDynamicNoticeState{}
	})
	if !ok {
		return nil, false, nil
	}
	state, ok := v.(*mysqlDynamicNoticeState)
	if !ok || state == nil {
		return nil, false, nil
	}
	isRefused := func(m *models.Mock) bool {
		if len(refused) == 0 || m == nil {
			return false
		}
		if _, hit := refused[m]; hit {
			return true
		}
		for rm := range refused {
			if rm != nil && rm.Name != "" && rm.Name == m.Name {
				return true
			}
		}
		return false
	}

	setKey, viewKey := mysqlServedScopeKey(target)
	curEpoch, curGen := mysqlOutsideKeys(target)
	state.mu.Lock()
	if state.outsideStaleLocked(curEpoch, curGen) {
		state.clearOutsideLocked()
	}
	needArm := len(state.served) == 0 && len(state.seen) == 0 && len(state.outsideServed) == 0 &&
		len(state.outsideChangedUsed) == 0 && len(state.outsideLastRead) == 0 &&
		len(state.readHighWater) == 0 && len(state.workerInTestServed) == 0 &&
		len(state.exactReadInFlight) == 0 && len(state.exactReadLastPresent) == 0
	if setKey != 0 {
		state.setKey = setKey
	}
	state.recordOutsideKeysLocked(curEpoch, curGen)

	var (
		unusedPresent     *models.Mock
		lastUsedPresent   *models.Mock
		unusedOlder       *models.Mock
		unusedOlderRank   int
		lastUsedOlder     *models.Mock
		lastUsedOlderRank int
	)
	for _, m := range cands {
		if m == nil || len(m.Spec.MySQLResponses) == 0 || isRefused(m) {
			continue
		}
		used := state.exactReadUsedLocked(mockDb, ek.viewRev, m.Name, outside, setKey, viewKey)
		if isPresentFn != nil && isPresentFn(m) {
			if !used {
				if unusedPresent == nil {
					unusedPresent = m
				}
			} else if lastUsedPresent == nil || !m.Spec.ReqTimestampMock.Before(lastUsedPresent.Spec.ReqTimestampMock) {
				lastUsedPresent = m
			}
			continue
		}
		rk := 0
		if olderPauseRankFn != nil {
			rk = olderPauseRankFn(m)
		}
		if !used {
			if unusedOlder == nil || rk < unusedOlderRank {
				unusedOlder = m
				unusedOlderRank = rk
			}
		} else {
			if lastUsedOlder == nil || rk < lastUsedOlderRank ||
				(rk == lastUsedOlderRank && !m.Spec.ReqTimestampMock.Before(lastUsedOlder.Spec.ReqTimestampMock)) {
				lastUsedOlder = m
				lastUsedOlderRank = rk
			}
		}
	}
	if stored := state.exactReadLastPresentLocked(mockDb, ek, setKey, viewKey); stored != nil && len(stored.Spec.MySQLResponses) > 0 && !isRefused(stored) {
		if lastUsedPresent == nil || !stored.Spec.ReqTimestampMock.Before(lastUsedPresent.Spec.ReqTimestampMock) {
			lastUsedPresent = stored
		}
	}

	claimLocked := func(pick *models.Mock, isPres bool) func(committed bool) {
		if state.exactReadInFlight == nil {
			state.exactReadInFlight = make(map[mysqlExactReadInFlightKey]int, 16)
		}
		flyKey := mysqlExactReadInFlightKey{viewRev: ek.viewRev, name: pick.Name}
		state.exactReadInFlight[flyKey]++
		var prevLast *models.Mock
		if isPres {
			if state.exactReadLastPresent == nil {
				state.exactReadLastPresent = make(map[mysqlExactReadKey]*models.Mock, 16)
			}
			prevLast = state.exactReadLastPresentLocked(mockDb, ek, setKey, viewKey)
			if prevLast == nil || !pick.Spec.ReqTimestampMock.Before(prevLast.Spec.ReqTimestampMock) {
				if len(state.exactReadLastPresent) < maxMySQLReplayServedTracked || prevLast != nil {
					state.exactReadLastPresent[ek] = pick
				}
			}
		}
		mName := pick.Name
		return func(committed bool) {
			state.mu.Lock()
			if n := state.exactReadInFlight[flyKey]; n <= 1 {
				delete(state.exactReadInFlight, flyKey)
			} else {
				state.exactReadInFlight[flyKey] = n - 1
			}
			if committed && outside && !mysqlStoreIsWorkerScope(mockDb, mName) {
				if state.outsideServed == nil {
					state.outsideServed = make(map[string]struct{}, 16)
				}
				if len(state.outsideServed) < maxMySQLReplayServedTracked {
					state.outsideServed[mName] = struct{}{}
				}
			} else if committed && !outside && mysqlStoreIsWorkerScope(mockDb, mName) {
				if state.workerInTestServed == nil {
					state.workerInTestServed = make(map[string]struct{}, 16)
				}
				if len(state.workerInTestServed) < maxMySQLReplayServedTracked {
					state.workerInTestServed[mName] = struct{}{}
				}
			}
			if !committed && isPres && state.exactReadLastPresent[ek] == pick {
				if prevLast != nil {
					state.exactReadLastPresent[ek] = prevLast
				} else {
					delete(state.exactReadLastPresent, ek)
				}
			}
			state.mu.Unlock()
		}
	}

	var pick *models.Mock
	var repeat bool
	var rel func(committed bool)
	switch {
	case unusedPresent != nil:
		pick = unusedPresent
		rel = claimLocked(pick, true)
	case lastUsedPresent != nil:
		pick = lastUsedPresent
		repeat = true
	case unusedOlder != nil:
		pick = unusedOlder
		rel = claimLocked(pick, false)
	case lastUsedOlder != nil:
		pick = lastUsedOlder
		repeat = true
	}
	state.mu.Unlock()
	if needArm && pick != nil {
		state.armWhenRestaged(target, setKey)
	}
	return pick, repeat, rel
}

func servedOutsideWriteMocks(mockDb integrations.MockMemDb) []*models.Mock {
	if mockDb == nil {
		return nil
	}
	target := unwrapMySQLRootMockDb(mockDb)
	if target == nil {
		return nil
	}
	v, ok := integrations.Keep(target, mysqlDynamicNoticeSlot{}, func() any {
		return &mysqlDynamicNoticeState{}
	})
	if !ok {
		return nil
	}
	state, ok := v.(*mysqlDynamicNoticeState)
	if !ok || state == nil {
		return nil
	}
	curSet, curView := mysqlServedScopeKey(target)
	state.mu.Lock()
	defer state.mu.Unlock()
	if curSet != 0 && state.setKey != 0 && curSet != state.setKey {
		return nil
	}
	if curView != 0 && state.scopeViewKey != 0 && curView != state.scopeViewKey {
		return nil
	}
	if len(state.servedWrites) == 0 {
		return nil
	}
	cp := make([]*models.Mock, len(state.servedWrites))
	copy(cp, state.servedWrites)
	return cp
}

func markMySQLMockServedInReplay(mockDb integrations.MockMemDb, m *models.Mock, isWrite, isOutside, outsideView bool) {
	if mockDb == nil || m == nil || m.Name == "" || isProbeMockDb(mockDb) {
		return
	}
	target := unwrapMySQLRootMockDb(mockDb)
	if target == nil {
		return
	}
	v, ok := integrations.Keep(target, mysqlDynamicNoticeSlot{}, func() any {
		return &mysqlDynamicNoticeState{}
	})
	if !ok {
		return
	}
	state, ok := v.(*mysqlDynamicNoticeState)
	if !ok || state == nil {
		return
	}
	setKey, viewKey := mysqlServedScopeKey(target)
	curEpoch, curGen := mysqlOutsideKeys(target)
	state.mu.Lock()
	if setKey != 0 && state.setKey != 0 && setKey != state.setKey {
		state.seen = nil
		state.overflowNotified = false
		state.served = nil
		state.servedByCtx = nil
		state.servedWrites = nil
		state.scopeViewKey = 0
	} else if viewKey != 0 && state.scopeViewKey != 0 && viewKey != state.scopeViewKey {
		state.served = nil
		state.servedByCtx = nil
		state.servedWrites = nil
	}
	if state.outsideStaleLocked(curEpoch, curGen) {
		state.clearOutsideLocked()
	}
	needArm := len(state.served) == 0 && len(state.seen) == 0 && len(state.outsideServed) == 0 && len(state.outsideChangedUsed) == 0 && len(state.outsideLastRead) == 0 && len(state.readHighWater) == 0
	if setKey != 0 {
		state.setKey = setKey
	}
	state.recordOutsideKeysLocked(curEpoch, curGen)
	if viewKey != 0 {
		state.scopeViewKey = viewKey
	}
	if state.served == nil {
		state.served = make(map[string]struct{}, 16)
	}
	_, already := state.served[m.Name]
	if len(state.served) < maxMySQLReplayServedTracked {
		state.served[m.Name] = struct{}{}
	}
	if outsideView {
		if state.outsideServed == nil {
			state.outsideServed = make(map[string]struct{}, 16)
		}
		if len(state.outsideServed) < maxMySQLReplayServedTracked {
			state.outsideServed[m.Name] = struct{}{}
		}
	}
	if isWrite && isOutside && !already && len(state.servedWrites) < maxMySQLOutsideWritesCached {
		state.servedWrites = append(state.servedWrites, m)
	}
	state.mu.Unlock()
	if needArm {
		state.armWhenRestaged(target, setKey)
	}
}

func (s *mysqlDynamicNoticeState) count() int {
	s.mu.Lock()
	n := len(s.seen)
	s.mu.Unlock()
	return n
}

func markMySQLMockServedByCtx(mockDb integrations.MockMemDb, mockName string, decodeCtx *wire.DecodeContext) {
	if mockDb == nil || mockName == "" || decodeCtx == nil || isProbeMockDb(mockDb) {
		return
	}
	target := unwrapMySQLRootMockDb(mockDb)
	if target == nil {
		return
	}
	v, ok := integrations.Keep(target, mysqlDynamicNoticeSlot{}, func() any {
		return &mysqlDynamicNoticeState{}
	})
	if !ok {
		return
	}
	state, ok := v.(*mysqlDynamicNoticeState)
	if !ok || state == nil {
		return
	}
	setKey, viewKey := mysqlServedScopeKey(target)
	state.mu.Lock()
	if (setKey == 0 || state.setKey == 0 || setKey == state.setKey) &&
		(viewKey == 0 || state.scopeViewKey == 0 || viewKey == state.scopeViewKey) {
		if state.servedByCtx == nil {
			state.servedByCtx = make(map[string]*wire.DecodeContext, 16)
		}
		if len(state.servedByCtx) < maxMySQLReplayServedTracked {
			state.servedByCtx[mockName] = decodeCtx
		}
	}
	state.mu.Unlock()
}

func wasMySQLMockServedByOtherConn(mockDb integrations.MockMemDb, mockName string, decodeCtx *wire.DecodeContext) bool {
	if mockDb == nil || mockName == "" || decodeCtx == nil {
		return false
	}
	target := unwrapMySQLRootMockDb(mockDb)
	if target == nil {
		return false
	}
	v, ok := integrations.Keep(target, mysqlDynamicNoticeSlot{}, func() any {
		return &mysqlDynamicNoticeState{}
	})
	if !ok {
		return false
	}
	state, ok := v.(*mysqlDynamicNoticeState)
	if !ok || state == nil {
		return false
	}
	setKey, viewKey := mysqlServedScopeKey(target)
	state.mu.Lock()
	defer state.mu.Unlock()
	if setKey != 0 && state.setKey != 0 && setKey != state.setKey {
		return false
	}
	if viewKey != 0 && state.scopeViewKey != 0 && viewKey != state.scopeViewKey {
		return false
	}
	prev := state.servedByCtx[mockName]
	return prev != nil && prev != decodeCtx
}

func (s *mysqlDynamicNoticeState) has(key string) bool {
	s.mu.Lock()
	_, ok := s.seen[key]
	s.mu.Unlock()
	return ok
}

func isProbeMockDb(mockDb integrations.MockMemDb) bool {
	if mockDb == nil {
		return false
	}
	p, ok := mockDb.(interface{ isProbeMockDb() bool })
	return ok && p.isProbeMockDb()
}

func hasMySQLDynamicNotice(mockDb integrations.MockMemDb, key string) bool {
	if mockDb == nil || isProbeMockDb(mockDb) {
		return false
	}
	v, ok := integrations.Keep(mockDb, mysqlDynamicNoticeSlot{}, func() any {
		return &mysqlDynamicNoticeState{}
	})
	if !ok {
		return false
	}
	st, ok := v.(*mysqlDynamicNoticeState)
	if !ok || st == nil {
		return false
	}
	return st.has(key)
}

func markMySQLDynamicNoticeOnce(logger *zap.Logger, mockDb integrations.MockMemDb, key string) bool {
	if isProbeMockDb(mockDb) {
		return false
	}
	if mockDb == nil {
		return true
	}
	v, ok := integrations.Keep(mockDb, mysqlDynamicNoticeSlot{}, func() any {
		return &mysqlDynamicNoticeState{}
	})
	if !ok {
		return true
	}
	st, ok := v.(*mysqlDynamicNoticeState)
	if !ok || st == nil {
		return true
	}
	curKey := mysqlNoticeSetKey(mockDb)
	mark := st.markOnceForSet(curKey, key)
	if mark == mysqlNoticeEmit {
		st.armWhenRestaged(mockDb, curKey)
		return true
	}
	if mark == mysqlNoticeOverflow {
		st.armWhenRestaged(mockDb, curKey)
		if logger != nil {
			logger.Info("mysql replay notice: more than 64 distinct MySQL replay notice shapes in this test set (and more)",
				zap.Int("limit", maxMySQLNoticeKeysPerSet))
		}
	}
	return false
}

// MySQLDynamicNoticeCount returns how many per-set dynamicval/unclear notices
// are currently retained for mockDb (read-only helper for per-set cache drop
// tests verifying WhenRestaged clears every per-set notice cache).
func MySQLDynamicNoticeCount(mockDb integrations.MockMemDb) int {
	if mockDb == nil {
		return 0
	}
	v, ok := integrations.Keep(mockDb, mysqlDynamicNoticeSlot{}, func() any {
		return &mysqlDynamicNoticeState{}
	})
	if !ok {
		return 0
	}
	st, ok := v.(*mysqlDynamicNoticeState)
	if !ok || st == nil {
		return 0
	}
	return st.count()
}

// newMySQLDynamicValBaseOpts builds dynamicval.Options ONCE per call on the
// held store (pinning Now and avoiding repeated store reads across candidates)
// and emits at most one per-set notice if the origin index is incomplete or
// skipped unreadable bodies.
func newMySQLDynamicValBaseOpts(logger *zap.Logger, mockDb integrations.MockMemDb) dynamicval.Options {
	srcDb := mockDb
	if u, ok := mockDb.(interface{ dynamicValSourceDb() integrations.MockMemDb }); ok && u.dynamicValSourceDb() != nil {
		srcDb = u.dynamicValSourceDb()
	}
	opts := integrations.DynamicValOptions(srcDb, time.Time{})
	if opts.IndexIncomplete || len(opts.SkippedBodies) > 0 {
		noticeMySQLDynamicOriginOnce(logger, mockDb, opts)
	}
	return opts
}

func noticeMySQLDynamicOriginOnce(logger *zap.Logger, mockDb integrations.MockMemDb, opts dynamicval.Options) {
	if logger == nil {
		return
	}
	key := "origin:incomplete"
	if !opts.IndexIncomplete {
		key = "origin:skipped"
	}
	if !markMySQLDynamicNoticeOnce(logger, mockDb, key) {
		return
	}
	logger.Info("mysql replay notice: origin index incomplete or skipped unreadable bodies (unknown dynamic values require unique fit; reported once per test set)",
		zap.Bool("indexIncomplete", opts.IndexIncomplete),
		zap.Strings("skippedBodies", opts.SkippedBodies))
}

func noticeMySQLUnclearOnce(logger *zap.Logger, mockDb integrations.MockMemDb, mockName, fieldPath, reason, sqlShape string) {
	if isProbeMockDb(mockDb) {
		return
	}
	field := fieldPath
	if field == "" {
		field = sqlShape
	}
	integrations.RecordUncertainAnswer(mockDb, models.UncertainAnswerNotice{
		Protocol: "mysql",
		Kind:     integrations.UncertainKindChangedValue,
		MockName: mockName,
		Field:    field,
		Reason:   integrations.UncertainReasonChangingValue,
	})
	if logger == nil {
		return
	}
	key := "unclear:" + sqlShape + ":" + fieldPath + ":" + reason
	if !markMySQLDynamicNoticeOnce(logger, mockDb, key) {
		return
	}
	logger.Info("mysql replay notice: served first fitting MySQL recording for unclear changing value (reported once per test set)",
		zap.String("field", fieldPath),
		zap.String("reason", reason),
		zap.String("statement", sqlShape))
}

func noticeMySQLSpentReadFallbackOnce(logger *zap.Logger, mockDb integrations.MockMemDb, mockName, sqlShape string) {
	if isProbeMockDb(mockDb) {
		return
	}
	field := sqlShape
	if field == "" {
		field = "query"
	}
	integrations.RecordUncertainAnswer(mockDb, models.UncertainAnswerNotice{
		Protocol: "mysql",
		Kind:     integrations.UncertainKindChangedValue,
		MockName: mockName,
		Field:    field,
		Reason:   integrations.UncertainReasonChangingValue,
	})
	if logger == nil {
		return
	}
	key := "spent_read:" + sqlShape
	if !markMySQLDynamicNoticeOnce(logger, mockDb, key) {
		return
	}
	logger.Info("mysql replay notice: served already-used MySQL recording for extra read with differing value (reported once per test set)",
		zap.String("statement", sqlShape))
}

func noticeMySQLAllNullParamsOnce(logger *zap.Logger, mockDb integrations.MockMemDb, sqlShape string) {
	if logger == nil || isProbeMockDb(mockDb) {
		return
	}
	if !markMySQLDynamicNoticeOnce(logger, mockDb, "all_null_params") {
		return
	}
	logger.Info("mysql replay notice: prepared statement recorded all parameters as NULL (known mysql-connector-python driver issue); serving each own recording once in order without repeating or lending; record again with a fixed version",
		zap.String("statement", sqlShape))
}

func noticeMySQLClockDistanceOnce(logger *zap.Logger, mockDb integrations.MockMemDb, sqlShape string) {
	if logger == nil || isProbeMockDb(mockDb) {
		return
	}
	if !markMySQLDynamicNoticeOnce(logger, mockDb, "clock_distance") {
		return
	}
	logger.Info("mysql replay notice: served MySQL recording at the same clock distance instead of an equal recording at another distance from the clock (reported once per test set)",
		zap.String("statement", sqlShape))
}

func noticeMySQLDynamicLookAlikeOnce(logger *zap.Logger, mockDb integrations.MockMemDb, sqlShape string) {
	if logger == nil {
		return
	}
	key := "lookalike:" + sqlShape
	if !markMySQLDynamicNoticeOnce(logger, mockDb, key) {
		return
	}
	logger.Info("mysql replay notice: served look-alike MySQL recordings in recorded order (reported once per test set)",
		zap.String("statement", sqlShape))
}

func noticeMySQLSchemaDiffOnce(logger *zap.Logger, mockDb integrations.MockMemDb, recDB, liveDB, sqlShape string) {
	if logger == nil {
		return
	}
	key := "schema:" + strings.ToLower(recDB) + "->" + strings.ToLower(liveDB)
	if !markMySQLDynamicNoticeOnce(logger, mockDb, key) {
		return
	}
	logger.Info("mysql replay notice: served MySQL recording whose recorded schema differs from live connection schema (reported once per test set)",
		zap.String("place", "connection.schema"),
		zap.String("recorded_schema", recDB),
		zap.String("live_schema", liveDB),
		zap.String("statement", sqlShape))
}

func noticeMySQLUserDiffOnce(logger *zap.Logger, mockDb integrations.MockMemDb, recUser, liveUser, sqlShape string) {
	if logger == nil {
		return
	}
	key := "user:" + recUser + "->" + liveUser
	if !markMySQLDynamicNoticeOnce(logger, mockDb, key) {
		return
	}
	logger.Info("mysql replay notice: served MySQL recording whose recorded login user differs from live connection user (reported once per test set)",
		zap.String("place", "connection.user"),
		zap.String("recorded_user", recUser),
		zap.String("live_user", liveUser),
		zap.String("statement", sqlShape))
}

// mysqlUnclearTracker tracks whether every VerdictUnclear leaf evaluated for a
// candidate came exclusively from dynamicval.KindMeasured fields, plus how
// many differing date/time leaves satisfied dynamicval.SameClockDistance, and
// whether any differing leaf matched a non-clock app-minted identifier kind.
type mysqlUnclearTracker struct {
	sawMeasured              bool
	sawNonMeasured           bool
	sawShortUnrecognizedCode bool
	sawClockAppMinted        bool
	sawCorrelationAppMinted  bool
	sawMaskedLeaf            bool
	sawNonClockAppMinted     bool
	nonClockAppMintedKind    dynamicval.Kind
	diffLeaves               int
	unclearLeaves            int
	markedNoiseUnclear       int
	sameClockDates           int
	strictClockDates         int
	samePeriodDates          int
	sameMonthDates           int
	sameWeekDates            int
	unclearLockField         string
}

func mysqlLeafFieldIsCorrelation(fieldName string) bool {
	if fieldName == "" {
		return false
	}
	leaf := fieldName
	if idx := strings.LastIndexAny(leaf, ".]"); idx >= 0 && idx+1 < len(leaf) {
		leaf = leaf[idx+1:]
	}
	return isMySQLUnsafeJSONUUIDKey(leaf)
}

func (t *mysqlUnclearTracker) noteAppMinted(kind dynamicval.Kind) {
	if t == nil {
		return
	}
	if kind == dynamicval.KindTimestamp {
		t.sawClockAppMinted = true
		return
	}
	t.sawNonClockAppMinted = true
	if t.nonClockAppMintedKind == dynamicval.KindNone {
		if kind != dynamicval.KindNone {
			t.nonClockAppMintedKind = kind
		} else {
			t.nonClockAppMintedKind = dynamicval.KindID
		}
	}
}

// outsideGuardKind returns the dynamicval.Kind to pass to
// integrations.AllowOutsideRecordingChangedValueWithKind: a non-clock
// app-minted identifier kind whenever any differing leaf was one (even if a
// timestamp also moved), dynamicval.KindTimestamp when differing app-minted
// leaves were proven clock/date/period/timezone timestamps, and
// dynamicval.KindNone otherwise.
func (t *mysqlUnclearTracker) outsideGuardKind() dynamicval.Kind {
	if t == nil {
		return dynamicval.KindNone
	}
	if t.sawNonClockAppMinted {
		if t.nonClockAppMintedKind != dynamicval.KindNone {
			return t.nonClockAppMintedKind
		}
		return dynamicval.KindID
	}
	if t.sawClockAppMinted || (t.unclearLeaves == 0 && (t.strictClockDates > 0 || t.sameMonthDates > 0 || t.sameWeekDates > 0)) {
		return dynamicval.KindTimestamp
	}
	return dynamicval.KindNone
}

func mysqlMockResponseCarriesRows(m *models.Mock) bool {
	if m == nil {
		return false
	}
	for i := range m.Spec.MySQLResponses {
		switch m.Spec.MySQLResponses[i].Message.(type) {
		case *mysql.TextResultSet, *mysql.BinaryProtocolResultSet:
			return true
		}
	}
	return false
}

// mysqlOutsideChangedAllowed gates a candidate recording with changed request
// values through integrations.AllowOutsideRecordingChangedValueWithKind and,
// for non-timestamp app-minted reads before the first test, through the
// unused-only rule of integrations.AllowSingleRecordedOutsideValue.
func mysqlOutsideChangedAllowed(
	mockDb integrations.MockMemDb,
	m *models.Mock,
	verdict dynamicval.Verdict,
	kind dynamicval.Kind,
	markedNoise bool,
	isWrite bool,
	writePolicy ...integrations.OutsideRecordingWritePolicy,
) bool {
	if isWrite && integrations.RefuseLaterPauseConcurrentChangedWrite(mockDb, m) {
		return false
	}
	effectiveWrite := isWrite && !mysqlMockResponseCarriesRows(m)
	if !integrations.AllowOutsideRecordingChangedValueWithKind(mockDb, m, verdict, kind, markedNoise, effectiveWrite, writePolicy...) {
		return false
	}
	if !effectiveWrite && !markedNoise && verdict == dynamicval.VerdictAppMinted &&
		kind != dynamicval.KindTimestamp && m != nil &&
		integrations.IsOutsideEveryTestRecording(mockDb, m) {
		if !integrations.AllowSingleRecordedOutsideValue(mockDb, m) ||
			isMySQLOutsideUsedByEitherLedger(mockDb, m.Name) ||
			isMySQLMockServedInReplay(mockDb, m.Name) {
			return false
		}
	}
	return true
}

// mysqlChangedWriteAllowedBySharedGuard reports whether a non-exact MySQL
// write candidate m may be considered inside an open test. It delegates
// directly to integrations.RefuseLaterPauseConcurrentChangedWrite so own-tier
// MySQL paths (match.go, reordered_write_cols.go, json_unique_fit.go,
// own_test_index.go, sole_own_write.go) skip later-pause ExactServing.Concurrent
// data-returning writes while keeping reads, equal calls, receipt-only writes,
// and own/same-window recordings untouched.
func mysqlChangedWriteAllowedBySharedGuard(
	mockDb integrations.MockMemDb,
	m *models.Mock,
	isWrite bool,
) bool {
	if !isWrite {
		return true
	}
	return !integrations.RefuseLaterPauseConcurrentChangedWrite(mockDb, m)
}

// isSingleUsedMySQLOutsideCand reports whether cands contains exactly one
// distinct recording (by non-empty Name) and that recording is already used.
func isSingleUsedMySQLOutsideCand(mockDb integrations.MockMemDb, cands []*models.Mock) bool {
	soleName := ""
	for _, m := range cands {
		if m == nil || m.Name == "" {
			return false
		}
		if soleName == "" {
			soleName = m.Name
		} else if m.Name != soleName {
			return false
		}
	}
	return soleName != "" && isMySQLOutsideMockUnavailable(mockDb, soleName)
}

func (t *mysqlUnclearTracker) note(v dynamicval.Verdict, kind dynamicval.Kind) {
	if t == nil || v != dynamicval.VerdictUnclear {
		return
	}
	if kind == dynamicval.KindMeasured {
		t.sawMeasured = true
		return
	}
	t.unclearLeaves++
	t.sawNonMeasured = true
}

func (t *mysqlUnclearTracker) noteSameClockDate() {
	if t != nil {
		t.sameClockDates++
		t.strictClockDates++
	}
}

func (t *mysqlUnclearTracker) noteSamePeriodDate(kind uint8) {
	if t != nil {
		t.sameClockDates++
		t.samePeriodDates++
		switch kind {
		case mysqlPeriodMonth:
			t.sameMonthDates++
		case mysqlPeriodWeek:
			t.sameWeekDates++
		}
	}
}

func (t *mysqlUnclearTracker) weekPeriodOnly() bool {
	return t != nil && t.sameWeekDates > 0 && t.strictClockDates == 0 && t.sameMonthDates == 0
}

func (t *mysqlUnclearTracker) noteNonMeasured() {
	if t != nil {
		t.sawNonMeasured = true
		t.unclearLeaves++
	}
}

// effectiveUnclear returns the number of unclear leaves excluding
// SameClockDistance-accepted calendar/time leaves and KindMeasured timing
// fields (0 when every unclear leaf was accepted at the same clock distance
// or came exclusively from KindMeasured fields such as duration_ms).
func (t *mysqlUnclearTracker) effectiveUnclear() int {
	if t == nil {
		return 1
	}
	if t.unclearLeaves > 0 {
		return t.unclearLeaves
	}
	if t.sameClockDates > 0 || t.onlyMeasured() {
		return 0
	}
	return 1
}

func (t *mysqlUnclearTracker) onlyMeasured() bool {
	return t != nil && t.sawMeasured && !t.sawNonMeasured
}

// isMySQLStructuralUnclearReason identifies internal MySQL structural/budget
// fallback reasons (non-measured) returned by JSON/binary/IN-list helpers.
// mysqlStringHasMalformedOrTrailingJSON reports whether s starts like a JSON
// container ('{' or '[') and carries a NUL byte or trailing concatenated JSON /
// garbage after a valid leading JSON container (for example NUL-joined JSON
// objects or concatenated `{...}{...}`). Such payloads must fail closed rather
// than falling through to VerdictUnclear.
func mysqlStringHasMalformedOrTrailingJSON(s string) bool {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) < 2 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return false
	}
	if strings.IndexByte(trimmed, 0) >= 0 {
		return true
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var first any
	if err := dec.Decode(&first); err != nil {
		return false
	}
	var extra any
	return dec.Decode(&extra) != io.EOF
}

func isMySQLStructuralUnclearReason(reason string) bool {
	switch reason {
	case "json_over_limit",
		"invalid_recorded_json",
		"invalid_live_json",
		"json_depth_limit",
		"json_node_limit",
		"unordered_limit_exceeded",
		"json_array_unclear",
		"binary_blob_unclear",
		"binary_over_limit":
		return true
	default:
		return false
	}
}

// newMySQLDynamicValVerdictEvaluator builds a per-candidate three-way verdict
// evaluator from a pinned call-level baseOpts by copying baseOpts and setting
// RecordedAt from cand.
func newMySQLDynamicValVerdictEvaluator(ctx context.Context, baseOpts dynamicval.Options, cand *models.Mock, names sqlFieldNames, attrNames []string) mysqlLeafEvaluator {
	return newMySQLDynamicValVerdictEvaluatorWithTracker(ctx, baseOpts, cand, names, attrNames, nil)
}

func resolveMySQLWriteRandomCodeSlot(fieldPath string, names sqlFieldNames) (int, bool, bool) {
	if rest, ok := strings.CutPrefix(fieldPath, "body.query.literals."); ok {
		if idx, err := strconv.Atoi(rest); err == nil && idx >= 0 && idx < len(names.litWriteCol) && names.litWriteCol[idx] {
			return idx, true, true
		}
		return 0, false, false
	}
	if rest, ok := strings.CutPrefix(fieldPath, "body.parameters."); ok {
		dot := strings.IndexByte(rest, '.')
		if dot > 0 {
			if idx, err := strconv.Atoi(rest[:dot]); err == nil && idx >= 0 && idx < len(names.paramWriteCol) && names.paramWriteCol[idx] {
				return idx, false, true
			}
		}
		return 0, false, false
	}
	return 0, false, false
}

func newMySQLDynamicValVerdictEvaluatorWithTracker(ctx context.Context, baseOpts dynamicval.Options, cand *models.Mock, names sqlFieldNames, attrNames []string, tracker *mysqlUnclearTracker) mysqlLeafEvaluator {
	return newMySQLDynamicValVerdictEvaluatorWithRandomCode(ctx, baseOpts, cand, names, attrNames, tracker, nil)
}

type mysqlMaskedLeafMatcher func(fieldName, recVal, liveVal string) bool

func newMySQLMaskedLeafMatcher(m *models.Mock) mysqlMaskedLeafMatcher {
	if !mysqlMockHasRequestMaskOrNoise(m) {
		return nil
	}
	nc := mysqlRequestNoiseChecker(m)
	mm := mocknoise.NewMaskedValueMatcher(m)
	if nc == nil && mm == nil {
		return nil
	}
	return func(fieldName, rv, lv string) bool {
		if rv == "" || lv == "" || rv == lv {
			return false
		}
		if nc != nil && nc.IsNoisy(rv) {
			return maskedMySQLValueMatch(rv, lv)
		}
		if mm != nil && mm.Match(fieldName, rv, lv).Matched {
			return true
		}
		return false
	}
}

func newMySQLDynamicValVerdictEvaluatorWithRandomCode(ctx context.Context, baseOpts dynamicval.Options, cand *models.Mock, names sqlFieldNames, attrNames []string, tracker *mysqlUnclearTracker, rcLookup mysqlRandomCodeLookup) mysqlLeafEvaluator {
	if cand == nil {
		return nil
	}
	opts := baseOpts
	opts.RecordedAt = cand.Spec.ReqTimestampMock
	maskedLeaf := newMySQLMaskedLeafMatcher(cand)
	return func(fieldPath, recVal, liveVal string) (dynamicval.Verdict, string) {
		if fieldPath == "body.query.template" {
			return evaluateMySQLCompoundOrIdentPairWithMode(ctx, "table_name", recVal, liveVal, opts, true, false, tracker, nil)
		}
		fieldName, allowUnnamedNum := resolveMySQLDynamicField(fieldPath, names, attrNames)
		slotIdx, isLit, isWriteSlot := resolveMySQLWriteRandomCodeSlot(fieldPath, names)
		var rcCheck mysqlRandomCodeLeafCheck
		if rcLookup != nil && isWriteSlot {
			rcCheck = func(fn, lv string, callOpts dynamicval.Options) (dynamicval.Verdict, string) {
				return rcLookup(slotIdx, isLit, fn, lv, callOpts)
			}
		}
		callOpts := opts
		callOpts.ClockZonePinReadOnly = !isWriteSlot
		return evaluateMySQLCompoundOrIdentPairWithMask(ctx, fieldName, recVal, liveVal, callOpts, false, allowUnnamedNum, tracker, rcCheck, maskedLeaf)
	}
}

// evaluateMySQLCompoundOrIdentPair classifies a differing SQL identifier or
// value pair. For SQL table identifiers (isIdent=true), it delegates directly
// to dynamicval.MatchTableNameVerdict (rounded time buckets and app-minted
// tokens return VerdictAppMinted; 5+ digit non-calendar temp-table numbers
// and >=8 alphanumeric hex parts return VerdictUnclear; words/short numbers/
// static calendar stamps stay VerdictDifferent). For ordinary values
// (isIdent=false), dynamicval's three-way verdict is propagated verbatim
// without pre- or post-dynamicval known-value filters so dynamicval owns every
// known-value, list-order, and date/time decision in one place.
func evaluateMySQLCompoundOrIdentPair(ctx context.Context, fieldName, recVal, liveVal string, opts dynamicval.Options, isIdent bool) (dynamicval.Verdict, string) {
	return evaluateMySQLCompoundOrIdentPairWithMode(ctx, fieldName, recVal, liveVal, opts, isIdent, false, nil, nil)
}

func evaluateMySQLCompoundOrIdentPairWithRandomCode(ctx context.Context, fieldName, recVal, liveVal string, opts dynamicval.Options, tracker *mysqlUnclearTracker, rcCheck mysqlRandomCodeLeafCheck) (dynamicval.Verdict, string) {
	return evaluateMySQLCompoundOrIdentPairWithMode(ctx, fieldName, recVal, liveVal, opts, false, false, tracker, rcCheck)
}

func mysqlDifferingEmbeddedDateIsKnown(opts dynamicval.Options, recVal, liveVal string) bool {
	if recVal == liveVal || (opts.IsKnownValue == nil && opts.WasAnsweredBefore == nil) {
		return false
	}
	trimmed := strings.TrimSuffix(liveVal, "%")
	spans := findMySQLEmbeddedDateSpans(trimmed)
	if len(spans) == 0 {
		return false
	}
	check := func(s string) bool {
		if s == "" {
			return false
		}
		if opts.IsKnownValue != nil && opts.IsKnownValue(s) {
			return true
		}
		if opts.WasAnsweredBefore != nil && !opts.RecordedAt.IsZero() && opts.WasAnsweredBefore(s, opts.RecordedAt) {
			return true
		}
		return false
	}
	for _, sp := range spans {
		// Bare dates are handled directly by dynamicval; only guard embedded
		// dates inside compound values or table names (e.g. report:2026-12-26, events_20261226).
		if sp.start == 0 && sp.end == len(trimmed) {
			continue
		}
		sub := trimmed[sp.start:sp.end]
		if strings.Contains(recVal, sub) {
			continue
		}
		if check(sub) {
			return true
		}
		if len(sub) == 8 && check(sub[0:4]+"-"+sub[4:6]+"-"+sub[6:8]) {
			return true
		}
		if len(sub) == 10 && (sub[4] == '-' || sub[4] == '/') && (sub[7] == '-' || sub[7] == '/') && check(sub[0:4]+sub[5:7]+sub[8:10]) {
			return true
		}
	}
	return false
}

func mysqlDatedIdentOnlyDateChanged(recVal, liveVal string) bool {
	rs := findMySQLEmbeddedDateSpans(recVal)
	ls := findMySQLEmbeddedDateSpans(liveVal)
	if len(rs) == 0 || len(rs) != len(ls) {
		return false
	}
	var rb, lb strings.Builder
	rPos, lPos := 0, 0
	for i := range rs {
		rb.WriteString(recVal[rPos:rs[i].start])
		rb.WriteByte(0)
		rPos = rs[i].end
		lb.WriteString(liveVal[lPos:ls[i].start])
		lb.WriteByte(0)
		lPos = ls[i].end
	}
	rb.WriteString(recVal[rPos:])
	lb.WriteString(liveVal[lPos:])
	return rb.String() == lb.String()
}

func evaluateMySQLCompoundOrIdentPairWithMode(ctx context.Context, fieldName, recVal, liveVal string, opts dynamicval.Options, isIdent bool, allowUnnamedNum bool, tracker *mysqlUnclearTracker, rcCheck mysqlRandomCodeLeafCheck) (dynamicval.Verdict, string) {
	return evaluateMySQLCompoundOrIdentPairWithMask(ctx, fieldName, recVal, liveVal, opts, isIdent, allowUnnamedNum, tracker, rcCheck, nil)
}

func evaluateMySQLCompoundOrIdentPairWithMask(ctx context.Context, fieldName, recVal, liveVal string, opts dynamicval.Options, isIdent bool, allowUnnamedNum bool, tracker *mysqlUnclearTracker, rcCheck mysqlRandomCodeLeafCheck, maskedLeaf mysqlMaskedLeafMatcher) (dynamicval.Verdict, string) {
	var v dynamicval.Verdict
	var r string
	if !isIdent {
		if recVal == liveVal {
			return dynamicval.VerdictAppMinted, ""
		}
		if _, eq, _, _ := resolveMySQLWireStringPair(recVal, liveVal); eq {
			return dynamicval.VerdictAppMinted, ""
		}
		if opts.MockReplay {
			return dynamicval.VerdictDifferent, "mock_replay_diff"
		}
		if maskedLeaf != nil && maskedLeaf(fieldName, recVal, liveVal) {
			if tracker != nil {
				tracker.diffLeaves++
				tracker.sawMaskedLeaf = true
				tracker.sawCorrelationAppMinted = true
			}
			return dynamicval.VerdictAppMinted, ""
		}
		type readingOutcome struct {
			v  dynamicval.Verdict
			tr mysqlUnclearTracker
		}
		var outcomes [3]readingOutcome
		nOutcomes := 0
		var baseTr mysqlUnclearTracker
		if tracker != nil {
			baseTr = *tracker
		}
		v, r = dynamicval.EvaluateWireBase64UTF8Pair(recVal, liveVal, func(rv, lv string) (dynamicval.Verdict, string) {
			var subTr *mysqlUnclearTracker
			var localTr mysqlUnclearTracker
			if tracker != nil {
				localTr = baseTr
				subTr = &localTr
			}
			ov, or := evaluateMySQLCompoundOrIdentPairWithModeImpl(ctx, fieldName, rv, lv, opts, false, allowUnnamedNum, subTr, rcCheck, maskedLeaf)
			if tracker != nil && nOutcomes < len(outcomes) {
				outcomes[nOutcomes] = readingOutcome{v: ov, tr: localTr}
				nOutcomes++
			}
			return ov, or
		})
		if tracker != nil && nOutcomes > 0 {
			chosenIdx := nOutcomes - 1
			for i := 0; i < nOutcomes; i++ {
				if outcomes[i].v == v {
					chosenIdx = i
					break
				}
			}
			chosen := outcomes[chosenIdx].tr
			if v == dynamicval.VerdictUnclear {
				for i := 0; i < nOutcomes; i++ {
					if i == chosenIdx || outcomes[i].v != dynamicval.VerdictUnclear {
						continue
					}
					other := outcomes[i].tr
					if other.sawShortUnrecognizedCode {
						chosen.sawShortUnrecognizedCode = true
					}
					if other.sawNonMeasured {
						chosen.sawNonMeasured = true
					}
					if chosen.unclearLockField == "" && other.unclearLockField != "" {
						chosen.unclearLockField = other.unclearLockField
					}
				}
			}
			*tracker = chosen
		}
	} else {
		v, r = evaluateMySQLCompoundOrIdentPairWithModeImpl(ctx, fieldName, recVal, liveVal, opts, true, allowUnnamedNum, tracker, rcCheck, maskedLeaf)
	}
	if v == dynamicval.VerdictUnclear && tracker != nil && tracker.unclearLockField == "" && integrations.IsLockNameField(fieldName) {
		tracker.unclearLockField = fieldName
	}
	return v, r
}

func evaluateMySQLCompoundOrIdentPairWithModeImpl(ctx context.Context, fieldName, recVal, liveVal string, opts dynamicval.Options, isIdent bool, allowUnnamedNum bool, tracker *mysqlUnclearTracker, rcCheck mysqlRandomCodeLeafCheck, maskedLeaf mysqlMaskedLeafMatcher) (dynamicval.Verdict, string) {
	if recVal == liveVal {
		return dynamicval.VerdictAppMinted, ""
	}
	if opts.MockReplay {
		return dynamicval.VerdictDifferent, "mock_replay_diff"
	}

	// Structural JSON check for non-identifier values: malformed/NUL-joined/
	// concatenated JSON is refused fail-closed; JSON container vs plain text is
	// always refused; two valid JSON containers are compared structurally with
	// scalar leaves delegated verbatim to dynamicval.
	if !isIdent {
		if mysqlStringHasMalformedOrTrailingJSON(recVal) || mysqlStringHasMalformedOrTrailingJSON(liveVal) {
			return dynamicval.VerdictDifferent, "malformed_or_trailing_json"
		}
		rJSON := isJSONContainerString(recVal)
		lJSON := isJSONContainerString(liveVal)
		if rJSON && lJSON {
			if tracker != nil {
				ordTr := *tracker
				ordLeafEval := func(fp, rv, lv string) (dynamicval.Verdict, string) {
					return evaluateMySQLCompoundOrIdentPairWithMask(ctx, strings.TrimPrefix(fp, "json:"), rv, lv, opts, false, false, &ordTr, nil, maskedLeaf)
				}
				ordV, ordR := sameJSONStringValueVerdict(ctx, recVal, liveVal, false, ordLeafEval)
				if ordV == dynamicval.VerdictAppMinted {
					*tracker = ordTr
					return ordV, ordR
				}
				if ordV == dynamicval.VerdictUnclear {
					probeLeafEval := func(fp, rv, lv string) (dynamicval.Verdict, string) {
						return evaluateMySQLCompoundOrIdentPairWithMask(ctx, strings.TrimPrefix(fp, "json:"), rv, lv, opts, false, false, nil, nil, maskedLeaf)
					}
					if uv, _ := sameJSONStringValueVerdict(ctx, recVal, liveVal, true, probeLeafEval); uv != dynamicval.VerdictAppMinted {
						*tracker = ordTr
						if isMySQLStructuralUnclearReason(ordR) {
							tracker.noteNonMeasured()
						}
						return ordV, ordR
					}
				}
			}
			leafEval := func(fp, rv, lv string) (dynamicval.Verdict, string) {
				return evaluateMySQLCompoundOrIdentPairWithMask(ctx, strings.TrimPrefix(fp, "json:"), rv, lv, opts, false, false, tracker, nil, maskedLeaf)
			}
			jv, jr := sameJSONStringValueVerdict(ctx, recVal, liveVal, true, leafEval)
			if jv == dynamicval.VerdictUnclear && isMySQLStructuralUnclearReason(jr) {
				tracker.noteNonMeasured()
			}
			return jv, jr
		}
		if rJSON != lJSON {
			if rJSON {
				if _, ok := decodeStrictJSONContainer(recVal); ok {
					return dynamicval.VerdictDifferent, "json_vs_plain_text"
				}
			} else {
				if _, ok := decodeStrictJSONContainer(liveVal); ok {
					return dynamicval.VerdictDifferent, "json_vs_plain_text"
				}
			}
		}
	}

	// SQL table/identifier names delegate directly to the shared dynamicval
	// helper (shared with PostgreSQL so both SQL parsers apply identical rules).
	if tracker != nil {
		tracker.diffLeaves++
	}
	if !isIdent && maskedLeaf != nil && maskedLeaf(fieldName, recVal, liveVal) {
		if tracker != nil {
			tracker.sawMaskedLeaf = true
			tracker.sawCorrelationAppMinted = true
		}
		return dynamicval.VerdictAppMinted, ""
	}
	allowCrossZone := func(v dynamicval.Verdict, reason string) bool {
		if v == dynamicval.VerdictAppMinted || opts.RecordedAt.IsZero() || opts.IndexIncomplete {
			return false
		}
		if v == dynamicval.VerdictDifferent && (strings.Contains(reason, "known") || strings.Contains(reason, "answered") || strings.Contains(reason, "inbound")) {
			return false
		}
		if !mysqlCrossZoneOffsetsDiffer(opts.RecordedAt, opts.Now) &&
			!mysqlCanUseYearMonthClockHelper(recVal, liveVal, opts.RecordedAt, opts.Now) {
			return false
		}
		if mysqlValueOrEmbeddedDateKnown(opts, liveVal) || mysqlValueOrEmbeddedDateKnown(opts, recVal) {
			return false
		}
		return true
	}
	if isIdent {
		sqlOpts := opts
		sqlOpts.SQLName = true
		v, reason := dynamicval.MatchTableNameVerdict(recVal, liveVal, sqlOpts)
		if v != dynamicval.VerdictDifferent && mysqlDifferingEmbeddedDateIsKnown(opts, recVal, liveVal) {
			tracker.note(dynamicval.VerdictDifferent, dynamicval.KindNone)
			return dynamicval.VerdictDifferent, "known_value"
		}
		if allowCrossZone(v, reason) &&
			dynamicval.SameClockDistanceAcrossZones(recVal, opts.RecordedAt, liveVal, opts.Now) {
			tracker.noteSameClockDate()
			return dynamicval.VerdictAppMinted, ""
		}
		if v == dynamicval.VerdictAppMinted {
			if reason == "rounded_time_bucket" {
				tracker.noteSameClockDate()
			} else if len(findMySQLEmbeddedDateSpans(recVal)) > 0 && len(findMySQLEmbeddedDateSpans(liveVal)) > 0 {
				tracker.noteAppMinted(dynamicval.KindTimestamp)
			} else {
				tracker.noteAppMinted(dynamicval.KindID)
			}
			return v, reason
		}
		if v == dynamicval.VerdictUnclear && reason == "incomplete_origin_index" &&
			mysqlDatedIdentOnlyDateChanged(recVal, liveVal) {
			if tracker != nil {
				tracker.noteSameClockDate()
				tracker.noteAppMinted(dynamicval.KindTimestamp)
				tracker.sawNonMeasured = true
			}
			return v, reason
		}
		tracker.note(v, dynamicval.KindNone)
		return v, reason
	}

	v, kind, reason := dynamicval.MatchFieldValueVerdict(fieldName, recVal, liveVal, opts)
	if v != dynamicval.VerdictDifferent && mysqlDifferingEmbeddedDateIsKnown(opts, recVal, liveVal) {
		tracker.note(dynamicval.VerdictDifferent, dynamicval.KindNone)
		return dynamicval.VerdictDifferent, "known_value"
	}
	if allowCrossZone(v, reason) &&
		mysqlCanUseCrossZoneClockHelper(recVal, liveVal, fieldName) &&
		dynamicval.SameClockDistanceAcrossZones(recVal, opts.RecordedAt, liveVal, opts.Now) {
		tracker.noteSameClockDate()
		return dynamicval.VerdictAppMinted, ""
	}
	if v == dynamicval.VerdictDifferent && allowUnnamedNum && fieldName == "" &&
		isMySQLPlainNumber(recVal) && isMySQLPlainNumber(liveVal) &&
		!isMySQLKnown6DigitNumber(recVal, liveVal, opts) {
		tracker.noteNonMeasured()
		return dynamicval.VerdictUnclear, "unnamed_number"
	}
	if v == dynamicval.VerdictDifferent && rcCheck != nil {
		if rv, rr := rcCheck(fieldName, liveVal, opts); rv == dynamicval.VerdictUnclear {
			tracker.noteNonMeasured()
			return rv, rr
		}
	}
	if v == dynamicval.VerdictAppMinted {
		if mysqlValueLooksLikeClockDateOrTime(recVal) && mysqlValueLooksLikeClockDateOrTime(liveVal) {
			tracker.noteAppMinted(dynamicval.KindTimestamp)
			if mysqlNearClockExactDistance(recVal, liveVal, opts) {
				tracker.noteSameClockDate()
			} else if pk := mysqlSamePeriodKind(recVal, liveVal, opts.RecordedAt, opts.Now); pk != mysqlPeriodNone {
				if pk == mysqlPeriodWeek && mysqlIsCalendarWeekStartToday(recVal, liveVal, opts.Now) {
					pk = mysqlPeriodMonth
				}
				tracker.noteSamePeriodDate(pk)
			} else if _, ok := mysqlRoundedSlotOffsetWithinStep(recVal, liveVal, opts); ok {
				tracker.noteSameClockDate()
			} else if tracker != nil {
				tracker.unclearLeaves++
			}
		} else if kind == dynamicval.KindTimestamp {
			tracker.noteAppMinted(dynamicval.KindTimestamp)
			tracker.noteSameClockDate()
		} else if mysqlLeafFieldIsCorrelation(fieldName) {
			if tracker != nil {
				tracker.sawCorrelationAppMinted = true
			}
		} else {
			tracker.noteAppMinted(kind)
		}
		return v, reason
	}
	if v == dynamicval.VerdictDifferent {
		return v, reason
	}

	// Calendar/time leaves accepted at the exact clock distance or within one
	// rounded hour/half-hour slot step do not count as unclear leaves in
	// candidate ranking (Step 1 & Step 2), while keeping VerdictUnclear so
	// notices and repeat-write refusals remain intact.
	if !isIdent && mysqlValueLooksLikeClockDateOrTime(recVal) && mysqlValueLooksLikeClockDateOrTime(liveVal) {
		if mysqlNearClockExactDistance(recVal, liveVal, opts) {
			tracker.noteSameClockDate()
			return v, reason
		}
		if pk := mysqlSamePeriodKind(recVal, liveVal, opts.RecordedAt, opts.Now); pk != mysqlPeriodNone {
			if pk == mysqlPeriodWeek && mysqlIsCalendarWeekStartToday(recVal, liveVal, opts.Now) {
				pk = mysqlPeriodMonth
			}
			tracker.noteSamePeriodDate(pk)
			return dynamicval.VerdictAppMinted, ""
		}
		if _, ok := mysqlRoundedSlotOffsetWithinStep(recVal, liveVal, opts); ok {
			tracker.noteSameClockDate()
			return v, reason
		}
	}

	// Ordinary values where dynamicval returned VerdictUnclear: upgrade ONLY
	// proven rounded time buckets inside a delimited compound key (e.g.
	// "counter:tenantA:2026-12-23" -> "counter:tenantA:2026-12-24") to
	// VerdictAppMinted; NEVER override dynamicval's VerdictUnclear into a
	// refusal.
	if dynamicval.MatchDelimitedRoundedTimeBucket(recVal, liveVal, opts, false) {
		tracker.noteSameClockDate()
		return dynamicval.VerdictAppMinted, ""
	}
	// Values where at least one side exceeds 4096 bytes and shares a long
	// prefix must judge the differing tail directly (or fail closed when one
	// side is a strict prefix extension) so cut/oversized plain-word or
	// known suffixes never silently pass as VerdictUnclear.
	if !isIdent && v == dynamicval.VerdictUnclear && reason == "unrecognized changing value" &&
		(len(recVal) > 4096 || len(liveVal) > 4096) {
		cp := 0
		for cp < len(recVal) && cp < len(liveVal) && recVal[cp] == liveVal[cp] {
			cp++
		}
		if cp >= 4096 || cp == len(recVal) || cp == len(liveVal) {
			recTail, liveTail := recVal[cp:], liveVal[cp:]
			if recTail == "" || liveTail == "" {
				return dynamicval.VerdictDifferent, "oversized_prefix_extension"
			}
			if tv, _, tr := dynamicval.MatchFieldValueVerdict(fieldName, recTail, liveTail, opts); tv == dynamicval.VerdictDifferent {
				return dynamicval.VerdictDifferent, tr
			}
		}
	}
	const maxShortCodeLen = 8
	if tracker != nil && reason == "unrecognized changing value" &&
		len(recVal) > 0 && len(liveVal) > 0 && len(recVal) <= maxShortCodeLen && len(liveVal) <= maxShortCodeLen &&
		(!isMySQLHexToken8(recVal) || !isMySQLHexToken8(liveVal)) {
		tracker.sawShortUnrecognizedCode = true
	}
	tracker.note(v, kind)
	return v, reason
}

// isMySQLHexToken8 reports whether s is an 8-character pure hexadecimal ID
// (e.g. Python uuid4().hex[:8] worker IDs), which must not be refused as a
// short business code in background writes.
func isMySQLHexToken8(s string) bool {
	if len(s) != 8 {
		return false
	}
	for i := 0; i < 8; i++ {
		c := s[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

// mysqlCandRank orders fitting candidates per the strict date-order rule:
//  1. Fewer unclear leaves (a date or time leaf that fits - equal or at the
//     same clock distance - is never unclear)
//  2. Live date or time stood in the open test's own request (compared as an
//     instant): the equal recording wins
//  3. More equal leaves, NOT counting date and time leaves that fit
//  4. Earliest unserved recording in recorded order wins
type mysqlCandRank struct {
	unclear            int
	diffLeaves         int
	knownReqDateEqual  int
	sameMonthDates     int
	strictClockDates   int
	weekPeriodFallback bool
	equalNonDateLeaves int
	sameFieldOverlap   int
	overlapScorable    bool
	served             bool
	orderIdx           int
}

func (a mysqlCandRank) betterThan(b mysqlCandRank) bool {
	if a.unclear != b.unclear {
		return a.unclear < b.unclear
	}
	if a.knownReqDateEqual != b.knownReqDateEqual {
		return a.knownReqDateEqual > b.knownReqDateEqual
	}
	if a.equalNonDateLeaves != b.equalNonDateLeaves {
		return a.equalNonDateLeaves > b.equalNonDateLeaves
	}
	if a.strictClockDates > 0 && b.weekPeriodFallback {
		return true
	}
	if b.strictClockDates > 0 && a.weekPeriodFallback {
		return false
	}
	if a.served != b.served {
		return !a.served
	}
	if a.sameFieldOverlap != b.sameFieldOverlap {
		return a.sameFieldOverlap > b.sameFieldOverlap
	}
	return a.orderIdx < b.orderIdx
}

// outsideWriteBetter compares two unused, test-unowned outside-test write
// candidates strictly by fewest differing values (after fewer unclear leaves),
// reporting tied=true when neither is strictly clearer.
func (a mysqlCandRank) outsideWriteBetter(b mysqlCandRank) (better bool, tied bool) {
	if a.unclear != b.unclear {
		return a.unclear < b.unclear, false
	}
	if a.diffLeaves != b.diffLeaves {
		return a.diffLeaves < b.diffLeaves, false
	}
	if a.knownReqDateEqual != b.knownReqDateEqual {
		return a.knownReqDateEqual > b.knownReqDateEqual, false
	}
	if a.equalNonDateLeaves != b.equalNonDateLeaves {
		return a.equalNonDateLeaves > b.equalNonDateLeaves, false
	}
	if a.strictClockDates > 0 && b.weekPeriodFallback {
		return true, false
	}
	if b.strictClockDates > 0 && a.weekPeriodFallback {
		return false, false
	}
	if a.strictClockDates != b.strictClockDates {
		return a.strictClockDates > b.strictClockDates, false
	}
	return false, true
}

func countMySQLLiveDateSlots(req mysql.Request, liveSQL string, liveStatementParams int) int {
	if req.Header == nil {
		return 0
	}
	n := 0
	switch req.Header.Type {
	case comQuery:
		if liveSQL == "" {
			if qp, _ := req.Message.(*mysql.QueryPacket); qp != nil {
				liveSQL = sqlStatementIdentity(qp.Query)
			}
		}
		shape := extractQueryShape(liveSQL)
		if shape == nil || !shape.ok {
			return 0
		}
		for _, lit := range shape.literals {
			if mysqlValueLooksLikeClockDateOrTime(lit) {
				n++
			}
		}
	case comStmtExecute:
		ep, _ := req.Message.(*mysql.StmtExecutePacket)
		if ep == nil {
			return 0
		}
		for _, p := range executeOwnParameters(ep, liveStatementParams) {
			if ls, ok := rawMySQLParamScalarText(p.Value); ok && mysqlValueLooksLikeClockDateOrTime(ls) {
				n++
			}
		}
	}
	return n
}

func countMySQLLiveReqDateSlots(
	mockDb integrations.MockMemDb,
	req mysql.Request,
	liveSQL string,
	liveStatementParams int,
	baseOpts dynamicval.Options,
) int {
	if req.Header == nil || mockDb == nil {
		return 0
	}
	n := 0
	switch req.Header.Type {
	case comQuery:
		if liveSQL == "" {
			if qp, _ := req.Message.(*mysql.QueryPacket); qp != nil {
				liveSQL = sqlStatementIdentity(qp.Query)
			}
		}
		shape := extractQueryShape(liveSQL)
		if shape == nil || !shape.ok {
			return 0
		}
		for _, lit := range shape.literals {
			if mysqlValueLooksLikeClockDateOrTime(lit) && mysqlLiveValueKnownFromInbound(mockDb, baseOpts, lit) {
				n++
			}
		}
	case comStmtExecute:
		ep, _ := req.Message.(*mysql.StmtExecutePacket)
		if ep == nil {
			return 0
		}
		for _, p := range executeOwnParameters(ep, liveStatementParams) {
			if ls, ok := rawMySQLParamScalarText(p.Value); ok && mysqlValueLooksLikeClockDateOrTime(ls) && mysqlLiveValueKnownFromInbound(mockDb, baseOpts, ls) {
				n++
			}
		}
	}
	return n
}

type mysqlParsedDateInstant struct {
	unixSec         int64
	hasInstant      bool
	dayKey          string
	isDayOrMidnight bool
}

func parseMySQLDateInstant(raw string) mysqlParsedDateInstant {
	s := strings.TrimSpace(strings.TrimSuffix(raw, "%"))
	if len(s) < 8 || len(s) > 40 {
		return mysqlParsedDateInstant{}
	}
	if d, ok := parseMySQLCalendarDate(s); ok {
		du := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.UTC)
		return mysqlParsedDateInstant{
			unixSec:         du.Unix(),
			hasInstant:      true,
			dayKey:          du.Format("2006-01-02"),
			isDayOrMidnight: true,
		}
	}
	if t, _, hasSec, ok := parseMySQLFastISODateTime(s); ok && hasSec {
		u := t.UTC()
		mid := u.Hour() == 0 && u.Minute() == 0 && u.Second() == 0 && u.Nanosecond() == 0
		dk := ""
		if mid {
			dk = u.Format("2006-01-02")
		}
		return mysqlParsedDateInstant{
			unixSec:         u.Unix(),
			hasInstant:      true,
			dayKey:          dk,
			isDayOrMidnight: mid,
		}
	}
	return mysqlParsedDateInstant{}
}

func mysqlDateInstantSpellings(val string, loc *time.Location) []string {
	trimmed := strings.TrimSpace(strings.TrimSuffix(val, "%"))
	out := make([]string, 0, 14)
	add := func(s string) {
		if s == "" {
			return
		}
		for _, prev := range out {
			if prev == s {
				return
			}
		}
		out = append(out, s)
	}
	add(val)
	add(trimmed)
	p := parseMySQLDateInstant(trimmed)
	if !p.hasInstant {
		return out
	}
	u := time.Unix(p.unixSec, 0).UTC()
	add(u.Format(time.RFC3339))
	add(u.Format("2006-01-02T15:04:05+00:00"))
	add(u.Format("2006-01-02 15:04:05"))
	add(u.Format("2006-01-02 15:04:05+00"))
	add(u.Format("2006-01-02 15:04:05+00:00"))
	add(u.Format("2006-01-02 15:04:05.000000"))
	add(u.Format("2006-01-02T15:04:05"))
	add(u.Format("2006-01-02T15:04:05.000Z"))
	add(u.Format("2006-01-02T15:04:05.000000Z"))
	if loc != nil && loc != time.UTC {
		lt := u.In(loc)
		add(lt.Format(time.RFC3339))
		add(lt.Format("2006-01-02 15:04:05-07:00"))
		add(lt.Format("2006-01-02 15:04:05"))
	}
	if p.isDayOrMidnight && p.dayKey != "" {
		add(p.dayKey)
	}
	return out
}

// isMySQLMeasuredEqualLeaf reports whether an equal non-date column leaf is a
// measured runtime value (e.g. duration_ms, latency_ms, elapsed_ns, or
// measured count/size prose). Measured columns fluctuate from run to run and
// must not break ranking ties in favor of a later recording whose measurement
// coincidentally equals the live value.
func isMySQLMeasuredEqualLeaf(colName, val string) bool {
	if val == "" {
		return false
	}
	return dynamicval.IsMeasuredEqualValue(colName, val)
}

func mysqlCandidateEqualAndDateStats(
	mockDb integrations.MockMemDb,
	req mysql.Request,
	m *models.Mock,
	liveSQL string,
	liveStatementParams int,
	baseOpts dynamicval.Options,
	computeOverlap bool,
) (knownReqDateEqual int, equalNonDateLeaves int, sameFieldOverlap int, overlapScorable bool) {
	if m == nil || req.Header == nil || len(m.Spec.MySQLRequests) == 0 {
		return 0, 0, 0, false
	}
	cOpts := baseOpts
	cOpts.RecordedAt = m.Spec.ReqTimestampMock
	fakes := integrations.DeliveredPIIMaskedFakes(mockDb)
	mockNC := mysqlMaskedNoiseChecker(m)
	slotMaskedOrDerived := func(field, colName, recVal, liveVal string) bool {
		if fakes != nil && fakes.HasAny() && liveVal != "" &&
			(fakes.ContainsLiveFake(liveVal) || fakes.IsDerivedFromLiveFake(liveVal)) {
			return true
		}
		if mockNC != nil {
			if recVal != "" && (mockNC.IsNoisy(recVal) || mockNC.IsNoisyWithin(recVal)) {
				return true
			}
			if liveVal != "" && (mockNC.IsNoisy(liveVal) || mockNC.IsNoisyWithin(liveVal)) {
				return true
			}
		}
		return mysqlRequestPlaceIsMaskedWithCol(m, field, colName, recVal)
	}
	switch req.Header.Type {
	case comQuery:
		if liveSQL == "" {
			if qp, _ := req.Message.(*mysql.QueryPacket); qp != nil {
				liveSQL = sqlStatementIdentity(qp.Query)
			}
		}
		liveShape := extractQueryShape(liveSQL)
		if liveShape == nil || !liveShape.ok {
			return 0, 0, 0, false
		}
		var expQ *mysql.QueryPacket
		for j := range m.Spec.MySQLRequests {
			if qp, ok := m.Spec.MySQLRequests[j].Message.(*mysql.QueryPacket); ok && qp != nil && qp.Query != "" {
				expQ = qp
				break
			}
		}
		if expQ == nil {
			return 0, 0, 0, false
		}
		recShape := extractQueryShape(sqlStatementIdentity(expQ.Query))
		if recShape == nil || !recShape.ok || len(recShape.literals) != len(liveShape.literals) {
			return 0, 0, 0, false
		}
		fnames := extractSQLValueFieldNames(liveSQL)
		for k := range liveShape.literals {
			colName := ""
			if k < len(fnames.litCols) {
				colName = fnames.litCols[k]
			}
			recLit := unquoteSQLLiteral(recShape.literals[k])
			liveLit := unquoteSQLLiteral(liveShape.literals[k])
			if slotMaskedOrDerived(fmt.Sprintf("lit.%d", k), colName, recLit, liveLit) {
				continue
			}
			if recShape.literals[k] == liveShape.literals[k] {
				if mysqlValueLooksLikeClockDateOrTime(liveShape.literals[k]) {
					if mysqlLiveValueKnownFromInbound(mockDb, cOpts, liveShape.literals[k]) {
						knownReqDateEqual++
					}
				} else {
					if !isMySQLMeasuredEqualLeaf(colName, liveShape.literals[k]) {
						equalNonDateLeaves++
					}
				}
			} else {
				jsonEq := false
				if mysqlLooksLikeJSONContainerText(recLit) &&
					mysqlLooksLikeJSONContainerText(liveLit) {
					if rh, rOK := mysqlSlotValueHash(recLit); rOK {
						if lh, lOK := mysqlSlotValueHash(liveLit); lOK && rh == lh {
							equalNonDateLeaves++
							jsonEq = true
						}
					}
				}
				if computeOverlap && !jsonEq && !integrations.IsOutsideTest(mockDb) && len(recLit) <= 65536 && len(liveLit) <= 65536 &&
					(!isAutoLearnUUID36(strings.TrimSpace(recLit)) || !isAutoLearnUUID36(strings.TrimSpace(liveLit))) &&
					!mysqlValueLooksLikeClockDateOrTime(liveLit) && !mysqlValueLooksLikeClockDateOrTime(recLit) &&
					!isMySQLMeasuredEqualLeaf(colName, liveLit) && !isMySQLMeasuredEqualLeaf(colName, recLit) {
					if autoLearnHasWordDelimiter(strings.TrimSpace(recLit)) || autoLearnHasWordDelimiter(strings.TrimSpace(liveLit)) {
						overlapScorable = true
					}
					sameFieldOverlap += autoLearnPairOverlapScore(recLit, liveLit)
				}
			}
		}
	case comStmtExecute:
		actExec, _ := req.Message.(*mysql.StmtExecutePacket)
		if actExec == nil {
			return 0, 0, 0, false
		}
		liveParams := executeOwnParameters(actExec, liveStatementParams)
		var expExec *mysql.StmtExecutePacket
		for j := range m.Spec.MySQLRequests {
			if ep, ok := m.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); ok && ep != nil {
				expExec = ep
				break
			}
		}
		if expExec == nil {
			return 0, 0, 0, false
		}
		recParams := expExec.Parameters[:recordedAttributesFrom(expExec, actExec, true, len(liveParams))]
		if len(recParams) != len(liveParams) {
			return 0, 0, 0, false
		}
		fnames := extractSQLValueFieldNames(liveSQL)
		for k := range liveParams {
			rs, rOK := rawMySQLParamScalarText(recParams[k].Value)
			ls, lOK := rawMySQLParamScalarText(liveParams[k].Value)
			colName := ""
			if k < len(fnames.paramCols) {
				colName = fnames.paramCols[k]
			}
			if rOK && lOK {
				if slotMaskedOrDerived(fmt.Sprintf("param.%d", k), colName, rs, ls) {
					continue
				}
				if rs == ls {
					if mysqlValueLooksLikeClockDateOrTime(ls) {
						if mysqlLiveValueKnownFromInbound(mockDb, cOpts, ls) {
							knownReqDateEqual++
						}
					} else if !isMySQLMeasuredEqualLeaf(colName, ls) {
						equalNonDateLeaves++
					}
				} else {
					jsonEq := false
					if mysqlLooksLikeJSONContainerText(rs) && mysqlLooksLikeJSONContainerText(ls) {
						if rh, rOK := mysqlSlotValueHash(rs); rOK {
							if lh, lOK := mysqlSlotValueHash(ls); lOK && rh == lh {
								equalNonDateLeaves++
								jsonEq = true
							}
						}
					}
					if computeOverlap && !jsonEq && !integrations.IsOutsideTest(mockDb) && len(rs) <= 65536 && len(ls) <= 65536 &&
						(!isAutoLearnUUID36(rs) || !isAutoLearnUUID36(ls)) &&
						!mysqlValueLooksLikeClockDateOrTime(ls) && !mysqlValueLooksLikeClockDateOrTime(rs) &&
						!isMySQLMeasuredEqualLeaf(colName, ls) && !isMySQLMeasuredEqualLeaf(colName, rs) {
						rsDec := dynamicval.WireBase64UTF8Display(rs)
						lsDec := dynamicval.WireBase64UTF8Display(ls)
						if autoLearnHasWordDelimiter(strings.TrimSpace(rsDec)) || autoLearnHasWordDelimiter(strings.TrimSpace(lsDec)) {
							overlapScorable = true
						}
						sameFieldOverlap += autoLearnPairOverlapScore(rsDec, lsDec)
					}
				}
			} else if !rOK && !lOK && paramValueEqual(recParams[k].Value, liveParams[k].Value, nil) {
				equalNonDateLeaves++
			}
		}
	}
	return knownReqDateEqual, equalNonDateLeaves, sameFieldOverlap, overlapScorable
}

func mysqlCandsHaveReqBodyNoise(cands []*models.Mock) bool {
	for _, m := range cands {
		if m != nil && len(m.Spec.ReqBodyNoise) > 0 {
			return true
		}
	}
	return false
}

// mysqlCallShouldComputeFieldOverlap decides once per call whether
// sameFieldOverlap should break ranking ties symmetrically across all
// candidates of a statement. Unmarked statements in default replay keep
// sameFieldOverlap disabled so recorded order is never overridden by
// coincidental word overlap, while --mock-noise-detection and statements
// carrying learned or user body-noise marks use non-measured word/JSON
// overlap to avoid swapping customers in reversed order.
func mysqlCallShouldComputeFieldOverlap(gate *strictGate, anyReqBodyNoise bool) bool {
	if anyReqBodyNoise {
		return true
	}
	if gate != nil && gate.engine != nil && gate.engine.DetectionEnabled() {
		return true
	}
	if gate != nil && (len(gate.userBodyNoise) > 0 || len(gate.shapeNoise()) > 0) {
		return true
	}
	return false
}

func mysqlBuildCandRank(
	mockDb integrations.MockMemDb,
	req mysql.Request,
	m *models.Mock,
	liveSQL string,
	liveStatementParams int,
	baseOpts dynamicval.Options,
	v dynamicval.Verdict,
	tracker *mysqlUnclearTracker,
	orderIdx int,
	computeOverlap bool,
) mysqlCandRank {
	u := 0
	if v == dynamicval.VerdictUnclear {
		u = tracker.effectiveUnclear()
	} else if tracker != nil && tracker.unclearLeaves > 0 {
		u = tracker.unclearLeaves
	}
	sameMonth := 0
	strictClock := 0
	diffLeaves := 0
	weekOnly := false
	if tracker != nil {
		sameMonth = tracker.sameMonthDates
		strictClock = tracker.strictClockDates
		diffLeaves = tracker.diffLeaves
		weekOnly = tracker.weekPeriodOnly()
	}
	if diffLeaves == 0 {
		diffLeaves = mysqlCountDifferingSlots(req, m, liveSQL, liveStatementParams)
	}
	knownReqDateEq, eqNonDate, sfOverlap, scorable := mysqlCandidateEqualAndDateStats(mockDb, req, m, liveSQL, liveStatementParams, baseOpts, computeOverlap)
	alreadyServed := m != nil && isMySQLMockServedInReplay(mockDb, m.Name)
	return mysqlCandRank{
		unclear:            u,
		diffLeaves:         diffLeaves,
		knownReqDateEqual:  knownReqDateEq,
		sameMonthDates:     sameMonth,
		strictClockDates:   strictClock,
		weekPeriodFallback: weekOnly,
		equalNonDateLeaves: eqNonDate,
		sameFieldOverlap:   sfOverlap,
		overlapScorable:    scorable,
		served:             alreadyServed,
		orderIdx:           orderIdx,
	}
}

func mysqlCountDifferingSlots(req mysql.Request, m *models.Mock, liveSQL string, liveStatementParams int) int {
	const fallbackDiff = 1 << 18
	if m == nil || req.Header == nil || len(m.Spec.MySQLRequests) == 0 {
		return fallbackDiff
	}
	switch req.Header.Type {
	case comQuery:
		if liveSQL == "" {
			if qp, _ := req.Message.(*mysql.QueryPacket); qp != nil {
				liveSQL = sqlStatementIdentity(qp.Query)
			}
		}
		liveShape := extractQueryShape(liveSQL)
		if liveShape == nil || !liveShape.ok {
			return fallbackDiff
		}
		var expQ *mysql.QueryPacket
		for j := range m.Spec.MySQLRequests {
			if qp, ok := m.Spec.MySQLRequests[j].Message.(*mysql.QueryPacket); ok && qp != nil && qp.Query != "" {
				expQ = qp
				break
			}
		}
		if expQ == nil {
			return fallbackDiff
		}
		recShape := extractQueryShape(sqlStatementIdentity(expQ.Query))
		if recShape == nil || !recShape.ok || len(recShape.literals) != len(liveShape.literals) {
			return fallbackDiff
		}
		fnames := extractSQLValueFieldNames(liveSQL)
		diffs := 0
		for k := range liveShape.literals {
			colName := ""
			if k < len(fnames.litCols) {
				colName = fnames.litCols[k]
			}
			if recShape.literals[k] != liveShape.literals[k] || isMySQLMeasuredEqualLeaf(colName, liveShape.literals[k]) {
				diffs++
			}
		}
		return diffs
	case comStmtExecute:
		actExec, _ := req.Message.(*mysql.StmtExecutePacket)
		if actExec == nil {
			return fallbackDiff
		}
		liveParams := executeOwnParameters(actExec, liveStatementParams)
		var expExec *mysql.StmtExecutePacket
		for j := range m.Spec.MySQLRequests {
			if ep, ok := m.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); ok && ep != nil {
				expExec = ep
				break
			}
		}
		if expExec == nil {
			return fallbackDiff
		}
		recParams := expExec.Parameters[:recordedAttributesFrom(expExec, actExec, true, len(liveParams))]
		if len(recParams) != len(liveParams) {
			return fallbackDiff
		}
		fnames := extractSQLValueFieldNames(liveSQL)
		checkTypes := typesSentByBoth(expExec, actExec)
		diffs := 0
		for k := range liveParams {
			colName := ""
			if k < len(fnames.paramCols) {
				colName = fnames.paramCols[k]
			}
			if !sameMySQLParamExact(recParams[k], liveParams[k], checkTypes) {
				diffs++
			} else if ls, lOK := rawMySQLParamScalarText(liveParams[k].Value); lOK && isMySQLMeasuredEqualLeaf(colName, ls) {
				diffs++
			}
		}
		return diffs
	}
	return fallbackDiff
}

// mysqlBuildNoiseAdmittedRank ranks a noise-admitted candidate whose differing
// non-dynamicval fields are outside dynamicval acceptance using the same rank
// dimensions as unmarked candidates: fewest differing values first, then most
// known-request dates, most equal non-date leaves, unused before served, and
// recorded order.
func mysqlBuildNoiseAdmittedRank(
	mockDb integrations.MockMemDb,
	req mysql.Request,
	m *models.Mock,
	liveSQL string,
	liveStatementParams int,
	baseOpts dynamicval.Options,
	orderIdx int,
) mysqlCandRank {
	diffs := mysqlCountDifferingSlots(req, m, liveSQL, liveStatementParams)
	knownReqDateEq, eqNonDate, sfOverlap, scorable := mysqlCandidateEqualAndDateStats(mockDb, req, m, liveSQL, liveStatementParams, baseOpts, true)
	alreadyServed := m != nil && isMySQLMockServedInReplay(mockDb, m.Name)
	return mysqlCandRank{
		unclear:            (1 << 19) + diffs,
		diffLeaves:         diffs,
		knownReqDateEqual:  knownReqDateEq,
		equalNonDateLeaves: eqNonDate,
		sameFieldOverlap:   sfOverlap,
		overlapScorable:    scorable,
		served:             alreadyServed,
		orderIdx:           orderIdx,
	}
}

type mysqlTablePairSlot struct{}

type mysqlScopedTablePairState struct {
	mu     sync.Mutex
	byKey  map[mysqlMaskedTestKey]*dynamicval.TableNamePairMemory
	shared *dynamicval.TableNamePairMemory
}

func (s *mysqlScopedTablePairState) clear() {
	s.mu.Lock()
	for _, mem := range s.byKey {
		mem.Clear()
	}
	s.byKey = nil
	if s.shared != nil {
		s.shared.Clear()
		s.shared = nil
	}
	s.mu.Unlock()
}

func (s *mysqlScopedTablePairState) forKey(key mysqlMaskedTestKey, hasKey bool) (*dynamicval.TableNamePairMemory, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !hasKey {
		if s.shared == nil {
			s.shared = &dynamicval.TableNamePairMemory{}
			return s.shared, true
		}
		return s.shared, false
	}
	if s.byKey == nil {
		s.byKey = make(map[mysqlMaskedTestKey]*dynamicval.TableNamePairMemory, 4)
	}
	if mem, ok := s.byKey[key]; ok {
		return mem, false
	}
	if len(s.byKey) >= 64 {
		// Evict all older entries when bounded map fills so memory stays bounded.
		s.byKey = make(map[mysqlMaskedTestKey]*dynamicval.TableNamePairMemory, 4)
	}
	mem := &dynamicval.TableNamePairMemory{}
	s.byKey[key] = mem
	return mem, true
}

func getMySQLTablePairMemory(mockDb integrations.MockMemDb) *dynamicval.TableNamePairMemory {
	if mockDb == nil {
		return nil
	}
	key, hasKey := activeMaskedPairTestKey(mockDb)
	if !hasKey {
		rev, hasRev := integrations.OutsidePoolRevision(mockDb, models.MySQL)
		if !hasRev || rev == 0 || !integrations.KeptGeneration(rev) {
			return nil
		}
	}
	v, ok := integrations.Keep(mockDb, mysqlTablePairSlot{}, func() any {
		return &mysqlScopedTablePairState{}
	})
	if !ok {
		return nil
	}
	st, _ := v.(*mysqlScopedTablePairState)
	if st == nil {
		return nil
	}
	mem, created := st.forKey(key, hasKey)
	if created {
		integrations.WhenRestaged(mockDb, mysqlTablePairSlot{}, func() {
			st.clear()
		})
	}
	return mem
}

func firstASCIIWordUpper(s string) string {
	s = skipLeadingSQLSpaceAndComments(s)
	if s == "" {
		return ""
	}
	end := 0
	for end < len(s) && ((s[end] >= 'a' && s[end] <= 'z') || (s[end] >= 'A' && s[end] <= 'Z')) {
		end++
	}
	if end == 0 {
		return ""
	}
	return strings.ToUpper(s[:end])
}

// firstSQLTableToken scans sql in O(len(sql)) with zero allocations for the
// first table identifier following FROM, INTO, UPDATE, or TABLE (skipping
// common DML modifiers such as IGNORE, LOW_PRIORITY, QUICK, ONLY). Returns ""
// when none is found cleanly.
func firstSQLTableToken(sql string) string {
	n := len(sql)
	isWord := func(c byte) bool {
		return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '$'
	}
	nextTok := func(pos int) (tok string, next int) {
		for pos < n {
			c := sql[pos]
			if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == ',' || c == '(' || c == ')' {
				pos++
				continue
			}
			if c == '\'' || c == '"' {
				q := c
				pos++
				for pos < n {
					if sql[pos] == '\\' && pos+1 < n {
						pos += 2
						continue
					}
					if sql[pos] == q {
						pos++
						if pos < n && sql[pos] == q {
							pos++
							continue
						}
						break
					}
					pos++
				}
				continue
			}
			if c == '`' {
				pos++
				start := pos
				for pos < n && sql[pos] != '`' {
					pos++
				}
				tok = sql[start:pos]
				if pos < n {
					pos++
				}
				return tok, pos
			}
			if isWord(c) {
				start := pos
				for pos < n && isWord(sql[pos]) {
					pos++
				}
				return sql[start:pos], pos
			}
			pos++
		}
		return "", n
	}
	for pos := 0; pos < n; {
		tok, next := nextTok(pos)
		pos = next
		if tok == "" {
			break
		}
		switch strings.ToUpper(tok) {
		case "FROM", "INTO", "UPDATE", "TABLE":
			for pos < n {
				t2, next2 := nextTok(pos)
				pos = next2
				if t2 == "" {
					return ""
				}
				u2 := strings.ToUpper(t2)
				if u2 == "IGNORE" || u2 == "LOW_PRIORITY" || u2 == "QUICK" || u2 == "ONLY" || u2 == "IF" || u2 == "NOT" || u2 == "EXISTS" || u2 == "TEMPORARY" {
					continue
				}
				// Skip schema qualifier (`db`.`tbl` -> return `tbl`).
				if pos < n && sql[pos] == '.' {
					pos++
					if t3, _ := nextTok(pos); t3 != "" {
						return t3
					}
				}
				return t2
			}
		}
	}
	return ""
}

func isSQLIdentByte(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_' || b == '$'
}

func indexWholeSQLWord(upper, word string) int {
	wl := len(word)
	for off := 0; off+wl <= len(upper); {
		idx := strings.Index(upper[off:], word)
		if idx < 0 {
			return -1
		}
		pos := off + idx
		leftOK := pos == 0 || !isSQLIdentByte(upper[pos-1])
		rightOK := pos+wl == len(upper) || !isSQLIdentByte(upper[pos+wl])
		if leftOK && rightOK {
			return pos
		}
		off = pos + 1
	}
	return -1
}

func countWholeSQLWord(upper, word string) int {
	wl := len(word)
	cnt := 0
	for off := 0; off+wl <= len(upper); {
		idx := strings.Index(upper[off:], word)
		if idx < 0 {
			break
		}
		pos := off + idx
		leftOK := pos == 0 || !isSQLIdentByte(upper[pos-1])
		rightOK := pos+wl == len(upper) || !isSQLIdentByte(upper[pos+wl])
		if leftOK && rightOK {
			cnt++
			off = pos + wl
		} else {
			off = pos + 1
		}
	}
	return cnt
}

// sqlHasMultiTableKeyword is a fast zero-parse check reporting whether sql
// may reference more than one table (JOIN, subquery SELECT/FROM, INSERT...SELECT,
// multi-table UPDATE/DELETE comma joins, or comma-separated tables after FROM).
func sqlHasMultiTableKeyword(sql, verb string) bool {
	upper := strings.ToUpper(sql)
	if verb == "UPDATE" {
		head := upper
		if si := indexWholeSQLWord(upper, "SET"); si >= 0 {
			head = upper[:si]
		}
		if strings.ContainsRune(head, ',') {
			return true
		}
	} else if verb == "DELETE" && strings.ContainsRune(sql, ',') {
		return true
	}
	if indexWholeSQLWord(upper, "JOIN") >= 0 || indexWholeSQLWord(upper, "STRAIGHT_JOIN") >= 0 {
		return true
	}
	if countWholeSQLWord(upper, "SELECT") >= 2 || countWholeSQLWord(upper, "FROM") >= 2 {
		return true
	}
	if (verb == "INSERT" || verb == "REPLACE" || verb == "UPDATE" || verb == "DELETE" || verb == "CREATE") && indexWholeSQLWord(upper, "SELECT") >= 0 {
		return true
	}
	if fi := indexWholeSQLWord(upper, "FROM"); fi >= 0 {
		rest := upper[fi+4:]
		for _, stop := range []string{"WHERE", "GROUP", "ORDER", "LIMIT", "HAVING", "SET", "VALUES", "VALUE"} {
			if si := indexWholeSQLWord(rest, stop); si >= 0 {
				rest = rest[:si]
			}
		}
		if strings.ContainsRune(rest, ',') {
			return true
		}
	}
	return false
}

func hasASCIIDigitStr(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			return true
		}
	}
	return false
}

func tablePairCouldBeDynamic(recTbl, liveTbl string) bool {
	// Date/calendar-named tables (e.g. events_2026_11 -> events_2026_12,
	// daily_counter_20261223 -> daily_counter_20261224) need RecordedAt/Now,
	// so whenever both table names contain an ASCII digit, defer to the full
	// judge which has the clock. Otherwise reject unrelated static tables
	// (e.g. users vs orders) immediately via MatchTableNameVerdict.
	if hasASCIIDigitStr(recTbl) && hasASCIIDigitStr(liveTbl) {
		return true
	}
	v, _ := dynamicval.MatchTableNameVerdict(recTbl, liveTbl, dynamicval.Options{SQLName: true})
	return v != dynamicval.VerdictDifferent
}

func stripSQLTableName(tok string) string {
	tok = strings.Trim(tok, "`\" ")
	if dot := strings.LastIndexByte(tok, '.'); dot >= 0 && dot+1 < len(tok) {
		tok = strings.Trim(tok[dot+1:], "`\" ")
	}
	return tok
}

// sqlCouldDifferInDynamicTable decides whether two non-matching SQL statements
// could be the same statement with an app-made dynamic table name (e.g.
// events_20261223 vs events_20261224, tmp_work_<uuid>, digit-less NanoID
// tables, or a second table in a JOIN/subquery/comma-join/INSERT...SELECT).
// Rejects unrelated static tables and single-table same-table queries without
// invoking Vitess.
func sqlCouldDifferInDynamicTable(recSQL, liveSQL string) (could bool) {
	if recSQL == "" || liveSQL == "" || recSQL == liveSQL {
		return false
	}
	rv := firstASCIIWordUpper(recSQL)
	lv := firstASCIIWordUpper(liveSQL)
	if rv == "" || rv != lv {
		return false
	}
	switch rv {
	case "SELECT", "INSERT", "UPDATE", "DELETE", "REPLACE", "CREATE", "DROP", "TRUNCATE":
	default:
		return false
	}
	recTbl := stripSQLTableName(firstSQLTableToken(recSQL))
	liveTbl := stripSQLTableName(firstSQLTableToken(liveSQL))
	if recTbl != "" && liveTbl != "" && !strings.EqualFold(recTbl, liveTbl) {
		return tablePairCouldBeDynamic(recTbl, liveTbl)
	}
	// Same primary table: fast-exit without parsing unless both queries can
	// plausibly reference a second table (JOIN, subquery, INSERT...SELECT,
	// or comma-join).
	if !sqlHasMultiTableKeyword(recSQL, rv) || !sqlHasMultiTableKeyword(liveSQL, lv) {
		return false
	}
	defer func() {
		if r := recover(); r != nil {
			could = false
		}
	}()
	p := getReadOnlyParser()
	if p == nil {
		return false
	}
	recStmt, err1 := p.Parse(recSQL)
	if err1 != nil {
		return false
	}
	liveStmt, err2 := p.Parse(liveSQL)
	if err2 != nil {
		return false
	}
	var recT, liveT []string
	collectTables := func(stmt sqlparser.Statement, out *[]string) {
		_ = sqlparser.Walk(func(node sqlparser.SQLNode) (bool, error) {
			switch tn := node.(type) {
			case sqlparser.TableName:
				if !tn.Name.IsEmpty() {
					*out = append(*out, tn.Name.String())
				}
			case *sqlparser.TableName:
				if tn != nil && !tn.Name.IsEmpty() {
					*out = append(*out, tn.Name.String())
				}
			}
			return true, nil
		}, stmt)
	}
	collectTables(recStmt, &recT)
	collectTables(liveStmt, &liveT)
	if len(recT) == 0 || len(recT) != len(liveT) {
		return false
	}
	for i := range recT {
		if !strings.EqualFold(recT[i], liveT[i]) {
			if tablePairCouldBeDynamic(recT[i], liveT[i]) {
				return true
			}
		}
	}
	return false
}

type mysqlTablePairsCacheKey struct {
	recSQL  string
	liveSQL string
}

type mysqlTablePairsCacheVal struct {
	pairs [][2]string
	ok    bool
}

var (
	mysqlTablePairsCacheMu sync.RWMutex
	mysqlTablePairsCache   map[mysqlTablePairsCacheKey]mysqlTablePairsCacheVal
)

const mysqlTablePairsCacheMax = 512

// extractSQLDifferingTablePairs parses recSQL and liveSQL with Vitess and
// returns the ordered differing (recordedTableName, liveTableName) pairs ONLY
// when both statements have the exact same AST structure (same database
// qualifiers, columns, joins, clauses, and literal placeholders) once differing
// table names are normalized to positional sentinels.
func extractSQLDifferingTablePairs(recSQL, liveSQL string) (pairs [][2]string, ok bool) {
	if !sqlCouldDifferInDynamicTable(recSQL, liveSQL) {
		return nil, false
	}
	cacheable := len(recSQL) <= 2048 && len(liveSQL) <= 2048
	if cacheable {
		ck := mysqlTablePairsCacheKey{recSQL: recSQL, liveSQL: liveSQL}
		mysqlTablePairsCacheMu.RLock()
		v, hit := mysqlTablePairsCache[ck]
		mysqlTablePairsCacheMu.RUnlock()
		if hit {
			return v.pairs, v.ok
		}
	}
	pairs, ok = extractSQLDifferingTablePairsUncached(recSQL, liveSQL)
	if cacheable {
		ck := mysqlTablePairsCacheKey{recSQL: recSQL, liveSQL: liveSQL}
		mysqlTablePairsCacheMu.Lock()
		if mysqlTablePairsCache == nil || len(mysqlTablePairsCache) >= mysqlTablePairsCacheMax {
			mysqlTablePairsCache = make(map[mysqlTablePairsCacheKey]mysqlTablePairsCacheVal, 64)
		}
		mysqlTablePairsCache[ck] = mysqlTablePairsCacheVal{pairs: pairs, ok: ok}
		mysqlTablePairsCacheMu.Unlock()
	}
	return pairs, ok
}

func extractSQLDifferingTablePairsUncached(recSQL, liveSQL string) (pairs [][2]string, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			pairs, ok = nil, false
		}
	}()
	p := getReadOnlyParser()
	if p == nil {
		return nil, false
	}
	recStmt, err1 := p.Parse(recSQL)
	if err1 != nil {
		return nil, false
	}
	liveStmt, err2 := p.Parse(liveSQL)
	if err2 != nil {
		return nil, false
	}
	collectAndNormalize := func(stmt sqlparser.Statement) ([]sqlparser.TableName, sqlparser.SQLNode) {
		var out []sqlparser.TableName
		rewritten := sqlparser.Rewrite(stmt, func(cursor *sqlparser.Cursor) bool {
			switch tn := cursor.Node().(type) {
			case sqlparser.TableName:
				if !tn.Name.IsEmpty() {
					out = append(out, tn)
					repl := tn
					repl.Name = sqlparser.NewIdentifierCS("__keploy_dyn_tbl_" + strconv.Itoa(len(out)-1))
					cursor.Replace(repl)
				}
			case *sqlparser.TableName:
				if tn != nil && !tn.Name.IsEmpty() {
					out = append(out, *tn)
					repl := *tn
					repl.Name = sqlparser.NewIdentifierCS("__keploy_dyn_tbl_" + strconv.Itoa(len(out)-1))
					cursor.Replace(&repl)
				}
			}
			return true
		}, nil)
		return out, rewritten
	}
	recTables, recOut := collectAndNormalize(recStmt)
	liveTables, liveOut := collectAndNormalize(liveStmt)
	if len(recTables) == 0 || len(recTables) != len(liveTables) {
		return nil, false
	}
	seenMap := make(map[string]string, len(recTables))
	for i := range recTables {
		// Database qualifiers must match identically (never cross databases).
		if !strings.EqualFold(recTables[i].Qualifier.String(), liveTables[i].Qualifier.String()) {
			return nil, false
		}
		rn := recTables[i].Name.String()
		ln := liveTables[i].Name.String()
		rKey := strings.ToLower(rn)
		lKey := strings.ToLower(ln)
		if prev, ok := seenMap[rKey]; ok && prev != lKey {
			// Self-join consistency: one repeated recorded table name must map
			// to the same live table name everywhere in the statement.
			return nil, false
		}
		seenMap[rKey] = lKey
		if strings.EqualFold(rn, ln) {
			continue
		}
		pairs = append(pairs, [2]string{rn, ln})
	}
	if len(pairs) == 0 {
		return nil, false
	}
	recNorm := sqlparser.String(recOut)
	liveNorm := sqlparser.String(liveOut)
	if recNorm != liveNorm {
		return nil, false
	}
	return pairs, true
}

// formatBinaryUUID16IfRFC4122 formats a 16-byte raw binary value (such as a
// MySQL BINARY(16) / UUID_TO_BIN column) as canonical lowercase RFC 4122 UUID
// string ONLY when it carries the RFC 4122 variant (10xx) and a dynamic UUID
// version (v1, v4, v6, or v7). Deterministic hashes (v3, v5), zero/counting
// sequences, and arbitrary binary BLOBs return ("", false) so non-UUID binary
// bytes stay strictly exact.
func formatBinaryUUID16IfRFC4122(raw []byte) (string, bool) {
	if len(raw) != 16 {
		return "", false
	}
	// RFC 4122 variant bits: 10xxxxxx in byte 8.
	if raw[8]&0xc0 != 0x80 {
		return "", false
	}
	ver := raw[6] >> 4
	if ver != 1 && ver != 4 && ver != 6 && ver != 7 {
		return "", false
	}
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16]), true
}

// decodeBase64Exact16 decodes a 24-character standard base64 string (with "=="
// padding) into exactly 16 raw bytes, matching how MySQL prepared-statement
// decoding serializes non-ASCII BINARY(16) parameters.
func decodeBase64Exact16(s string) ([]byte, bool) {
	if len(s) != 24 || !strings.HasSuffix(s, "==") {
		return nil, false
	}
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(raw) != 16 {
		return nil, false
	}
	return raw, true
}

func mysqlRespIsPlainOKNoData(resp *mysql.Response) bool {
	if resp == nil {
		return false
	}
	okp, ok := resp.Message.(*mysql.OKPacket)
	return ok && okp != nil && okp.LastInsertID == 0
}

// mysqlRespIsBareOKReceipt reports whether resp is a pure bare-OK write receipt
// carrying no generated ID, no OK info string, and no response payload.
func mysqlRespIsBareOKReceipt(resp *mysql.Response) bool {
	if resp == nil || resp.Payload != "" {
		return false
	}
	okp, ok := resp.Message.(*mysql.OKPacket)
	return ok && okp != nil && okp.LastInsertID == 0 && okp.Info == ""
}

// mysqlBareOKReceiptAffectedRows reports whether resp is a pure bare-OK write
// receipt and returns its AffectedRows count.
func mysqlBareOKReceiptAffectedRows(resp *mysql.Response) (uint64, bool) {
	if !mysqlRespIsBareOKReceipt(resp) {
		return 0, false
	}
	okp, _ := resp.Message.(*mysql.OKPacket)
	return okp.AffectedRows, true
}

// mysqlHasRule2MarkedBareOKSibling reports whether resp is a pure bare-OK write
// receipt and cands contains a same-shape learned-marked sibling (Rule 2: a
// spent byte-equal bare receipt confirms instead of stealing the marked sibling
// or refusing).
func mysqlHasRule2MarkedBareOKSibling(cands []*models.Mock, resp *mysql.Response) bool {
	if !mysqlRespIsBareOKReceipt(resp) {
		return false
	}
	for _, cm := range cands {
		if cm != nil && len(cm.Spec.ReqBodyNoise) > 0 {
			return true
		}
	}
	return false
}

// mysqlHasSameBareOKForRepeat reports whether cands (counting both unspent
// own-test recordings and outside recordings) or the staging's outside
// background write index contains a recording returning the exact same bare-OK
// receipt as resp (same AffectedRows and Info, LastInsertID == 0). This allows
// repeated identical datetime-with-seconds bare-OK renewals/heartbeats within
// an open test while keeping own-test-only single-recording writes and writes
// with distinct receipt info strings refused.
func mysqlHasSameBareOKForRepeat(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	req mysql.Request,
	liveSQL string,
	cands []*models.Mock,
	testsOwn func(*models.Mock) bool,
	resp *mysql.Response,
) bool {
	if resp == nil {
		return false
	}
	okRef, ok := resp.Message.(*mysql.OKPacket)
	if !ok || okRef == nil || okRef.LastInsertID != 0 {
		return false
	}
	sameBareOK := func(cm *models.Mock) bool {
		if cm == nil {
			return false
		}
		okC, isOK := mysqlPureOKReceipt(cm)
		return isOK && okC != nil &&
			okC.LastInsertID == 0 && okC.AffectedRows == okRef.AffectedRows && okC.Info == okRef.Info
	}
	sg, hasSG := mockDb.(integrations.StagingGenerations)
	for _, cm := range cands {
		if cm == nil {
			continue
		}
		if testsOwn != nil && testsOwn(cm) {
			if hasSG && cm.Name != "" && sg.MockSpent(cm.Name) {
				continue
			}
		}
		if sameBareOK(cm) {
			return true
		}
	}
	if mockDb != nil {
		if shapeKey, okShape := mysqlWriteShapeOfLive(req, liveSQL, -1); okShape {
			if idx := getMySQLBgWriteIndex(mockDb); idx != nil {
				if idx.hasBareOKReceipt(ctx, mockDb, shapeKey, liveSQL, okRef.AffectedRows, okRef.Info) {
					return true
				}
			}
		}
	}
	return false
}

// mysqlReqHasDateTimeWithSeconds reports whether req carries a full date-time
// timestamp literal or parameter including seconds (such as a lock renewal or
// heartbeat DATETIME(3)), as opposed to a calendar-only YYYY-MM-DD date.
func mysqlReqHasDateTimeWithSeconds(req mysql.Request, liveSQL string) bool {
	if req.Header == nil {
		return false
	}
	switch req.Header.Type {
	case comQuery:
		q := liveSQL
		if q == "" {
			if qp, ok := req.Message.(*mysql.QueryPacket); ok && qp != nil {
				q = qp.Query
			}
		}
		if shape := extractQueryShape(q); shape != nil && shape.ok {
			for _, lit := range shape.literals {
				if _, _, hasSec, ok := parseMySQLFastISODateTime(unquoteSQLLiteral(lit)); ok && hasSec {
					return true
				}
			}
		}
	case comStmtExecute:
		if ep, ok := req.Message.(*mysql.StmtExecutePacket); ok && ep != nil {
			for _, param := range ep.Parameters {
				if s, okS := rawMySQLParamOwnerText(param.Value); okS {
					if _, _, hasSec, okP := parseMySQLFastISODateTime(s); okP && hasSec {
						return true
					}
				}
			}
		}
	}
	return false
}
