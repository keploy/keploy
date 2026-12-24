package replayer

import (
	"strconv"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"vitess.io/vitess/go/vt/sqlparser"
)

type sqlFieldNames struct {
	paramCols []string
	litCols   []string
}

// extractSQLValueFieldNames parses sql and maps positional '?' parameters and
// inline literals (in the same AST walk order as computeQueryShape) to their
// enclosing SQL column name when unambiguous (INSERT column list, UPDATE SET,
// or binary/IN/BETWEEN comparison). Unknown positions stay empty string.
func extractSQLValueFieldNames(sqlText string) (res sqlFieldNames) {
	if sqlText == "" {
		return res
	}
	defer func() {
		if r := recover(); r != nil {
			res = sqlFieldNames{}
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
	// clear column name.
	nodeCol := make(map[sqlparser.SQLNode]string)
	bindExpr := func(expr sqlparser.Expr, col string) {
		if expr == nil || col == "" {
			return
		}
		nodeCol[expr] = col
		if vt, ok := expr.(sqlparser.ValTuple); ok {
			for _, elem := range vt {
				nodeCol[elem] = col
			}
		}
	}

	_ = sqlparser.Walk(func(node sqlparser.SQLNode) (bool, error) {
		switch n := node.(type) {
		case *sqlparser.Insert:
			if len(n.Columns) > 0 {
				if vals, ok := n.Rows.(sqlparser.Values); ok {
					for _, row := range vals {
						for i, expr := range row {
							if i < len(n.Columns) {
								bindExpr(expr, n.Columns[i].String())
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
			if cn, ok := n.Left.(*sqlparser.ColName); ok {
				bindExpr(n.Right, cn.Name.String())
			} else if cn, ok := n.Right.(*sqlparser.ColName); ok {
				bindExpr(n.Left, cn.Name.String())
			}
		case *sqlparser.BetweenExpr:
			if cn, ok := n.Left.(*sqlparser.ColName); ok {
				bindExpr(n.From, cn.Name.String())
				bindExpr(n.To, cn.Name.String())
			}
		}
		return true, nil
	}, stmt)

	// Walk in deterministic order matching computeQueryShape (literals) and
	// positional '?' placeholders (arguments).
	_ = sqlparser.Walk(func(node sqlparser.SQLNode) (bool, error) {
		switch n := node.(type) {
		case *sqlparser.Literal:
			res.litCols = append(res.litCols, nodeCol[n])
		case *sqlparser.Argument:
			res.paramCols = append(res.paramCols, nodeCol[n])
		}
		return true, nil
	}, stmt)

	return res
}

// resolveMySQLDynamicFieldName maps a strictGate drift path (or JSON interior
// key prefixed with "json:") to the best field name for dynamicval.MatchFieldValue.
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
			if idx, err := strconv.Atoi(rest[:dot]); err == nil && idx >= 0 && idx < len(attrNames) {
				return attrNames[idx]
			}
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

// newMySQLDynamicValExcuse builds a per-candidate excusal predicate backed by
// integrations.DynamicValOptions and dynamicval.MatchFieldValue.
func newMySQLDynamicValExcuse(mockDb integrations.MockMemDb, cand *models.Mock, names sqlFieldNames, attrNames []string) func(fieldPath, recVal, liveVal string) bool {
	if cand == nil {
		return nil
	}
	opts := integrations.DynamicValOptions(mockDb, cand.Spec.ReqTimestampMock)
	return func(fieldPath, recVal, liveVal string) bool {
		fieldName := resolveMySQLDynamicFieldName(fieldPath, names, attrNames)
		_, ok := dynamicval.MatchFieldValue(fieldName, recVal, liveVal, opts)
		return ok
	}
}
