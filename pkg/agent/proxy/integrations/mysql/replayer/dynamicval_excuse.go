package replayer

import (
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
	paramCols []string
	litCols   []string
}

// mysqlLeafEvaluator judges one differing value pair (recVal, liveVal) at
// fieldPath and returns a three-way dynamicval.Verdict and a non-secret reason.
type mysqlLeafEvaluator func(fieldPath, recVal, liveVal string) (dynamicval.Verdict, string)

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
	mu   sync.Mutex
	seen map[string]struct{}
}

func (s *mysqlDynamicNoticeState) markOnce(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen == nil {
		s.seen = make(map[string]struct{}, 8)
	}
	if _, ok := s.seen[key]; ok {
		return false
	}
	if len(s.seen) >= maxMySQLNoticeKeysPerSet {
		return false
	}
	s.seen[key] = struct{}{}
	return true
}

func (s *mysqlDynamicNoticeState) clear() {
	s.mu.Lock()
	s.seen = nil
	s.mu.Unlock()
}

func (s *mysqlDynamicNoticeState) count() int {
	s.mu.Lock()
	n := len(s.seen)
	s.mu.Unlock()
	return n
}

func markMySQLDynamicNoticeOnce(mockDb integrations.MockMemDb, key string) bool {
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
	first := st.markOnce(key)
	if first {
		integrations.WhenRestaged(mockDb, mysqlDynamicNoticeSlot{}, func() {
			st.clear()
		})
	}
	return first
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
	opts := integrations.DynamicValOptions(mockDb, time.Time{})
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
	if !markMySQLDynamicNoticeOnce(mockDb, key) {
		return
	}
	logger.Info("mysql replay notice: origin index incomplete or skipped unreadable bodies (unknown dynamic values require unique fit; reported once per test set)",
		zap.Bool("indexIncomplete", opts.IndexIncomplete),
		zap.Strings("skippedBodies", opts.SkippedBodies))
}

func noticeMySQLUnclearOnce(logger *zap.Logger, mockDb integrations.MockMemDb, fieldPath, reason, sqlShape string) {
	if logger == nil {
		return
	}
	key := "unclear:" + fieldPath + ":" + reason
	if !markMySQLDynamicNoticeOnce(mockDb, key) {
		return
	}
	logger.Info("mysql replay notice: served unique MySQL recording for unclear changing value (reported once per test set)",
		zap.String("field", fieldPath),
		zap.String("reason", reason),
		zap.String("statement", sqlShape))
}

func noticeMySQLDynamicLookAlikeOnce(logger *zap.Logger, mockDb integrations.MockMemDb, sqlShape string) {
	if logger == nil {
		return
	}
	key := "lookalike:" + sqlShape
	if !markMySQLDynamicNoticeOnce(mockDb, key) {
		return
	}
	logger.Info("mysql replay notice: served look-alike MySQL recordings differing only in app-minted values in recorded order (reported once per test set)",
		zap.String("statement", sqlShape))
}

// newMySQLDynamicValVerdictEvaluator builds a per-candidate three-way verdict
// evaluator from a pinned call-level baseOpts by copying baseOpts and setting
// RecordedAt from cand.
func newMySQLDynamicValVerdictEvaluator(baseOpts dynamicval.Options, cand *models.Mock, names sqlFieldNames, attrNames []string) mysqlLeafEvaluator {
	if cand == nil {
		return nil
	}
	opts := baseOpts
	opts.RecordedAt = cand.Spec.ReqTimestampMock
	return func(fieldPath, recVal, liveVal string) (dynamicval.Verdict, string) {
		fieldName := resolveMySQLDynamicFieldName(fieldPath, names, attrNames)
		v, _, reason := dynamicval.MatchFieldValueVerdict(fieldName, recVal, liveVal, opts)
		return v, reason
	}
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
