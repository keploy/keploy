package replayer

import (
	"context"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	_ "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/vitesslog"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
	"vitess.io/vitess/go/vt/sqlparser"
)

type sqlFieldNames struct {
	paramCols      []string
	litCols        []string
	paramInGroups  [][]int
	litInGroups    [][]int
	paramRowGroups [][][]int
	litRowGroups   [][][]int
}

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
	nodeInGroup := make(map[sqlparser.SQLNode]int)
	nextInGroup := 1
	type insertRowCell struct {
		groupID int
		rowIdx  int
	}
	nodeRowCell := make(map[sqlparser.SQLNode]insertRowCell)
	nextRowGroup := 1
	rowGroupCounts := make(map[int]int)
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
							}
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
			}
		case *sqlparser.ComparisonExpr:
			if lh := exprFieldHint(n.Left); lh != "" {
				bindExpr(n.Right, lh)
			} else if rh := exprFieldHint(n.Right); rh != "" {
				bindExpr(n.Left, rh)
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
		}
	}
	s := strings.TrimSpace(sqlparser.String(expr))
	if len(s) > 8 && strings.EqualFold(s[:8], "extract(") {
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
	return ""
}

// resolveMySQLDynamicFieldName maps a strictGate drift path (or JSON interior
// key prefixed with "json:") to the best field name for
// dynamicval.MatchFieldValueVerdict.
func resolveMySQLDynamicFieldName(fieldPath string, names sqlFieldNames, attrNames []string) string {
	if key, isJSON := strings.CutPrefix(fieldPath, "json:"); isJSON {
		return key
	}
	if rest, ok := strings.CutPrefix(fieldPath, "body.query.literals."); ok {
		if idx, err := strconv.Atoi(rest); err == nil && idx >= 0 && idx < len(names.litCols) {
			return names.litCols[idx]
		}
		return ""
	}
	if rest, ok := strings.CutPrefix(fieldPath, "body.parameters."); ok {
		dot := strings.IndexByte(rest, '.')
		if dot > 0 {
			if idx, err := strconv.Atoi(rest[:dot]); err == nil && idx >= 0 && idx < len(names.paramCols) {
				return names.paramCols[idx]
			}
		}
		return ""
	}
	if rest, ok := strings.CutPrefix(fieldPath, "body.attributes."); ok {
		dot := strings.IndexByte(rest, '.')
		if dot > 0 {
			name := rest[:dot]
			if idx, err := strconv.Atoi(name); err == nil && idx >= 0 && idx < len(attrNames) {
				return attrNames[idx]
			}
			return name
		}
		return ""
	}
	return ""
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

type mysqlDynamicNoticeState struct {
	mu               sync.Mutex
	seen             map[string]struct{}
	overflowNotified bool
}

type mysqlNoticeMark uint8

const (
	mysqlNoticeSkip mysqlNoticeMark = iota
	mysqlNoticeEmit
	mysqlNoticeOverflow
)

func (s *mysqlDynamicNoticeState) markOnce(key string) mysqlNoticeMark {
	s.mu.Lock()
	defer s.mu.Unlock()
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

func (s *mysqlDynamicNoticeState) clear() {
	s.mu.Lock()
	s.seen = nil
	s.overflowNotified = false
	s.mu.Unlock()
}

func (s *mysqlDynamicNoticeState) count() int {
	s.mu.Lock()
	n := len(s.seen)
	s.mu.Unlock()
	return n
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
	mark := st.markOnce(key)
	if mark == mysqlNoticeEmit {
		integrations.WhenRestaged(mockDb, mysqlDynamicNoticeSlot{}, func() {
			st.clear()
		})
		return true
	}
	if mark == mysqlNoticeOverflow {
		integrations.WhenRestaged(mockDb, mysqlDynamicNoticeSlot{}, func() {
			st.clear()
		})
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

// newMySQLDynamicValVerdictEvaluator builds a per-candidate three-way verdict
// evaluator from a pinned call-level baseOpts by copying baseOpts and setting
// RecordedAt from cand.
func newMySQLDynamicValVerdictEvaluator(ctx context.Context, baseOpts dynamicval.Options, cand *models.Mock, names sqlFieldNames, attrNames []string) mysqlLeafEvaluator {
	if cand == nil {
		return nil
	}
	opts := baseOpts
	opts.RecordedAt = cand.Spec.ReqTimestampMock
	return func(fieldPath, recVal, liveVal string) (dynamicval.Verdict, string) {
		if fieldPath == "body.query.template" {
			return evaluateMySQLCompoundOrIdentPair(ctx, "table_name", recVal, liveVal, opts, true)
		}
		fieldName := resolveMySQLDynamicFieldName(fieldPath, names, attrNames)
		return evaluateMySQLCompoundOrIdentPair(ctx, fieldName, recVal, liveVal, opts, false)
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
	if recVal == liveVal {
		return dynamicval.VerdictAppMinted, ""
	}

	// Structural JSON check for non-identifier values: JSON container vs plain
	// text is always refused; two JSON containers are compared structurally
	// with scalar leaves delegated verbatim to dynamicval.
	if !isIdent {
		rJSON := isJSONContainerString(recVal)
		lJSON := isJSONContainerString(liveVal)
		if rJSON && lJSON {
			leafEval := func(fp, rv, lv string) (dynamicval.Verdict, string) {
				return evaluateMySQLCompoundOrIdentPair(ctx, strings.TrimPrefix(fp, "json:"), rv, lv, opts, false)
			}
			return sameJSONStringValueVerdict(ctx, recVal, liveVal, true, leafEval)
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
	if isIdent {
		return dynamicval.MatchTableNameVerdict(recVal, liveVal, opts)
	}

	v, _, reason := dynamicval.MatchFieldValueVerdict(fieldName, recVal, liveVal, opts)
	if v == dynamicval.VerdictAppMinted || v == dynamicval.VerdictDifferent {
		return v, reason
	}

	// Ordinary values where dynamicval returned VerdictUnclear: upgrade ONLY
	// proven rounded time buckets inside a delimited compound key (e.g.
	// "counter:tenantA:2026-12-23" -> "counter:tenantA:2026-12-24") to
	// VerdictAppMinted; NEVER override dynamicval's VerdictUnclear into a
	// refusal.
	if dynamicval.MatchDelimitedRoundedTimeBucket(recVal, liveVal, opts, false) {
		return dynamicval.VerdictAppMinted, ""
	}
	return v, reason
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
	v, _ := dynamicval.MatchTableNameVerdict(recTbl, liveTbl, dynamicval.Options{})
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

// extractSQLDifferingTablePairs parses recSQL and liveSQL with Vitess and
// returns the ordered differing (recordedTableName, liveTableName) pairs ONLY
// when both statements have the exact same AST structure (same database
// qualifiers, columns, joins, clauses, and literal placeholders) once differing
// table names are normalized to positional sentinels.
func extractSQLDifferingTablePairs(recSQL, liveSQL string) (pairs [][2]string, ok bool) {
	if !sqlCouldDifferInDynamicTable(recSQL, liveSQL) {
		return nil, false
	}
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
