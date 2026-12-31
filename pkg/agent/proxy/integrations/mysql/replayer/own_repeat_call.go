package replayer

import (
	"strings"
	"sync"

	_ "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/vitesslog"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"vitess.io/vitess/go/vt/sqlparser"
)

var (
	readOnlyParserOnce sync.Once
	readOnlyParser     *sqlparser.Parser
	readOnlyCacheMu    sync.RWMutex
	readOnlyCache      = make(map[string]bool, 256)
)

const (
	sqlReadOnlyCacheMaxEntries = 4096
	sqlReadOnlyCacheMaxLen     = 1024
)

func getReadOnlyParser() *sqlparser.Parser {
	readOnlyParserOnce.Do(func() {
		p, err := sqlparser.New(sqlparser.Options{})
		if err == nil {
			readOnlyParser = p
		}
	})
	return readOnlyParser
}

// mysqlCommandIsWrite classifies a MySQL command for integrations.OwnRepeatCall.
// Pure read statements (single read-only SELECT without locking/INTO clauses,
// UNION of read-only SELECTs, or SHOW) return false so an equal start-up pool
// recording may answer a repeated read inside a test (while worker-scope
// recordings stay hidden). Every write, DDL, transaction/session control,
// locking SELECT, multi-statement, or unknown/unparseable command returns true
// (fail closed).
func mysqlCommandIsWrite(req mysql.Request, decodeCtx *wire.DecodeContext) bool {
	if req.Header == nil {
		return true
	}
	var sqlText string
	switch req.Header.Type {
	case comQuery:
		qp, ok := req.Message.(*mysql.QueryPacket)
		if !ok || qp == nil {
			return true
		}
		sqlText = qp.Query
	case comStmtPrepare:
		sp, ok := req.Message.(*mysql.StmtPreparePacket)
		if !ok || sp == nil {
			return true
		}
		sqlText = sp.Query
	case comStmtExecute:
		ep, ok := req.Message.(*mysql.StmtExecutePacket)
		if !ok || ep == nil {
			return true
		}
		if decodeCtx != nil {
			sqlText = decodeCtx.StmtIDToQuery[ep.StatementID]
		}
		if sqlText == "" {
			sqlText = req.StoredQuery()
		}
	default:
		return true
	}
	return !sqlIsReadOnly(sqlText)
}

func sqlIsReadOnly(sqlText string) (readOnly bool) {
	trimmed := skipLeadingSQLSpaceAndComments(sqlText)
	if trimmed == "" {
		return false
	}
	// Fast-path keyword check: anything not starting with SELECT, SHOW, WITH,
	// DESC, DESCRIBE, EXPLAIN, or '(' (parenthesized SELECT/UNION) is
	// immediately treated as a write (CALL stays a write).
	isDescOrExplain := hasLeadingKeywordFold(trimmed, "DESC") ||
		hasLeadingKeywordFold(trimmed, "DESCRIBE") ||
		hasLeadingKeywordFold(trimmed, "EXPLAIN")
	if !hasLeadingKeywordFold(trimmed, "SELECT") &&
		!hasLeadingKeywordFold(trimmed, "SHOW") &&
		!hasLeadingKeywordFold(trimmed, "WITH") &&
		!isDescOrExplain &&
		trimmed[0] != '(' {
		return false
	}

	cacheable := len(trimmed) <= sqlReadOnlyCacheMaxLen
	if cacheable {
		readOnlyCacheMu.RLock()
		cached, hit := readOnlyCache[trimmed]
		readOnlyCacheMu.RUnlock()
		if hit {
			return cached
		}
	}

	defer func() {
		if r := recover(); r != nil {
			readOnly = false
		}
	}()

	p := getReadOnlyParser()
	if p == nil {
		return false
	}
	stmt, err := p.Parse(trimmed)
	if err != nil {
		if cacheable {
			readOnlyCacheMu.Lock()
			if len(readOnlyCache) < sqlReadOnlyCacheMaxEntries {
				readOnlyCache[trimmed] = false
			}
			readOnlyCacheMu.Unlock()
		}
		return false
	}
	res := sqlStmtIsReadOnly(stmt, trimmed)
	if cacheable {
		readOnlyCacheMu.Lock()
		if len(readOnlyCache) < sqlReadOnlyCacheMaxEntries {
			readOnlyCache[trimmed] = res
		}
		readOnlyCacheMu.Unlock()
	}
	return res
}

func sqlStmtIsReadOnly(stmt sqlparser.Statement, trimmed string) bool {
	switch st := stmt.(type) {
	case *sqlparser.Show, *sqlparser.ExplainTab:
		return true
	case *sqlparser.ExplainStmt:
		if st == nil || st.Statement == nil {
			return false
		}
		return sqlStmtIsReadOnly(st.Statement, trimmed)
	case *sqlparser.Select:
		return st.Lock == sqlparser.NoLock && !selectHasLockOrOutfileClause(trimmed)
	case *sqlparser.Union:
		return st.Lock == sqlparser.NoLock && !selectHasLockOrOutfileClause(trimmed)
	default:
		return false
	}
}

func skipLeadingSQLSpaceAndComments(s string) string {
	for len(s) > 0 {
		// Skip whitespace.
		i := 0
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
			i++
		}
		s = s[i:]
		if len(s) == 0 {
			return ""
		}
		// Block comment /* ... */ (skip executable /*! ... */ conservatively as non-comment).
		if strings.HasPrefix(s, "/*") && !strings.HasPrefix(s, "/*!") {
			end := strings.Index(s[2:], "*/")
			if end < 0 {
				return ""
			}
			s = s[2+end+2:]
			continue
		}
		// Line comment -- ... or # ...
		if strings.HasPrefix(s, "--") && (len(s) == 2 || s[2] == ' ' || s[2] == '\t' || s[2] == '\n' || s[2] == '\r') {
			nl := strings.IndexByte(s, '\n')
			if nl < 0 {
				return ""
			}
			s = s[nl+1:]
			continue
		}
		if s[0] == '#' {
			nl := strings.IndexByte(s, '\n')
			if nl < 0 {
				return ""
			}
			s = s[nl+1:]
			continue
		}
		break
	}
	return s
}

func hasLeadingKeywordFold(s, kw string) bool {
	if len(s) < len(kw) {
		return false
	}
	if !strings.EqualFold(s[:len(kw)], kw) {
		return false
	}
	if len(s) == len(kw) {
		return true
	}
	c := s[len(kw)]
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '(' || c == '/'
}

// stripSQLQuotedLiterals blanks single- and double-quoted SQL string literals
// so keyword checks (INTO OUTFILE / FOR UPDATE / FOR SHARE) never false-fire on
// ordinary string data such as SELECT 'FOR UPDATE'.
func stripSQLQuotedLiterals(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if c == quote {
				if i+1 < len(s) && s[i+1] == quote {
					i++
					continue
				}
				quote = 0
			}
			b.WriteByte(' ')
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			b.WriteByte(' ')
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func selectHasLockOrOutfileClause(s string) bool {
	up := strings.ToUpper(stripSQLQuotedLiterals(s))
	return strings.Contains(up, "INTO OUTFILE") ||
		strings.Contains(up, "INTO DUMPFILE") ||
		strings.Contains(up, "FOR UPDATE") ||
		strings.Contains(up, "LOCK IN SHARE") ||
		strings.Contains(up, "FOR SHARE")
}
