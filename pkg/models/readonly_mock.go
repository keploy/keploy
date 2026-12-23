package models

import (
	"encoding/base64"
	"strconv"
	"strings"

	"go.keploy.io/server/v3/pkg/models/mysql"
)

// IsReadOnlyDataMock reports, fail-closed, whether m is a proven read-only
// data-plane mock (never a write/mutating call, never an unknown/unclassified
// protocol, never a fault, protocol-phase, spilled, or error response).
//
// Used for:
//   - F1a: legacy mappingless sets' post-last-test (AtStop) read-only worker
//     ticks, which must not fail a set when fewer ticks fire on replay, while
//     unmade post-last-test writes continue to fail closed.
//   - F2d: redundant identical read checks (1 <= actual < recorded).
func IsReadOnlyDataMock(m *Mock) bool {
	if m == nil {
		return false
	}
	if m.onDisk != nil {
		return m.onDisk.readOnlyData
	}
	if m.IsUndelivered() || m.Kind == ConnectionFailure || m.Kind == RevokedTests || m.IsAsync() || m.TestModeInfo.IsAsyncLane || m.Spec.Fault != nil {
		return false
	}
	if m.RecordedAsState() {
		return false
	}
	if m.HasSpilledResponse() {
		return false
	}
	if cp := *m; cp.IsProtocolPhase() {
		return false
	}
	if _, isWrite := WriteKindOf(m); isWrite {
		return false
	}

	switch m.Kind {
	case HTTP:
		return isReadOnlyHTTPMock(m)
	case HTTP2:
		return isReadOnlyHTTP2Mock(m)
	case MySQL:
		return isReadOnlyMySQLMock(m)
	case PostgresV3:
		return isReadOnlyPostgresV3Mock(m)
	case Mongo:
		return isReadOnlyMongoMock(m)
	case REDIS:
		return isReadOnlyRedisMock(m)
	default:
		// Fail closed for unknown or unclassified kinds.
		return false
	}
}

func isReadOnlyHTTPMock(m *Mock) bool {
	if m.Spec.HTTPReq == nil || m.Spec.HTTPResp == nil {
		return false
	}
	req := m.Spec.HTTPReq
	if !isReadOnlyHTTPMethod(string(req.Method)) {
		return false
	}
	if !isCacheableHTTPStatus(m.Spec.HTTPResp.StatusCode) {
		return false
	}
	// Reject GET/HEAD with any request body (e.g. Elasticsearch search/action
	// payloads or non-standard mutating GET bodies) and any Upgrade request.
	if hasHTTPRequestBody(req) || httpHeadersHaveUpgrade(req.Header) {
		return false
	}
	_, ok := ReadThroughKey(m)
	return ok
}

func isReadOnlyHTTP2Mock(m *Mock) bool {
	if m.Spec.HTTP2Req == nil || m.Spec.HTTP2Resp == nil {
		return false
	}
	req := m.Spec.HTTP2Req
	if !isReadOnlyHTTPMethod(string(req.Method)) {
		return false
	}
	if !isCacheableHTTPStatus(m.Spec.HTTP2Resp.StatusCode) {
		return false
	}
	if strings.TrimSpace(req.Body) != "" || httpHeadersHaveUpgrade(req.Headers) {
		return false
	}
	return true
}

func isReadOnlyHTTPMethod(method string) bool {
	switch strings.ToUpper(strings.TrimSpace(method)) {
	case "GET", "HEAD":
		return true
	default:
		return false
	}
}

func hasHTTPRequestBody(req *HTTPReq) bool {
	if req == nil {
		return false
	}
	return strings.TrimSpace(req.Body) != "" ||
		len(req.BodyRaw) > 0 ||
		req.BodyUndecoded ||
		req.BodyRef != (BodyRef{}) ||
		len(req.Form) > 0 ||
		req.Binary != ""
}

func httpHeadersHaveUpgrade(headers map[string]string) bool {
	for k, v := range headers {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "upgrade" || (lk == ":protocol" && strings.TrimSpace(v) != "") {
			return true
		}
		if lk == "connection" {
			for _, tok := range strings.Split(v, ",") {
				if strings.EqualFold(strings.TrimSpace(tok), "upgrade") {
					return true
				}
			}
		}
	}
	return false
}

func isReadOnlyMySQLMock(m *Mock) bool {
	if _, ok := ReadThroughKey(m); !ok {
		return false
	}
	if len(m.Spec.MySQLRequests) != 1 {
		return false
	}
	var query string
	switch qp := m.Spec.MySQLRequests[0].Message.(type) {
	case *mysql.QueryPacket:
		if qp == nil {
			return false
		}
		query = qp.Query
	case mysql.QueryPacket:
		query = qp.Query
	default:
		return false
	}
	return isStrictReadOnlySQLSelect(query, true)
}

func isReadOnlyPostgresV3Mock(m *Mock) bool {
	if m.Spec.PostgresV3 == nil || m.Spec.PostgresV3.Type != PostgresV3TypeQuery || m.Spec.PostgresV3.Query == nil {
		return false
	}
	q := m.Spec.PostgresV3.Query
	if cls := strings.TrimSpace(q.Class); cls != "" && !strings.EqualFold(cls, "read") {
		return false
	}
	if tx := strings.TrimSpace(q.PrecedingTxState); tx != "" && !strings.EqualFold(tx, "I") && !strings.EqualFold(tx, "idle") {
		return false
	}
	if q.SideEffects != nil {
		return false
	}
	if q.Response == nil || q.Response.Error != nil || q.Response.CopyIn != nil || q.Response.CopyOut != nil {
		return false
	}
	return isStrictReadOnlySQLSelect(q.SQLNormalized, false)
}

func isReadOnlyMongoMock(m *Mock) bool {
	if _, ok := ReadThroughKey(m); !ok {
		return false
	}
	if len(m.Spec.MongoRequests) != 1 {
		return false
	}
	switch v := m.Spec.MongoRequests[0].Message.(type) {
	case *MongoOpMessage:
		if v == nil || len(v.Sections) != 1 {
			return false
		}
		raw, ok := extractMongoOpMsgSingleJSON(v.Sections[0])
		if !ok {
			return false
		}
		doc, ok := parseOrderedJSONObject(raw)
		if !ok || mongoValueHasDisallowedStage(doc) {
			return false
		}
	case MongoOpMessage:
		if len(v.Sections) != 1 {
			return false
		}
		raw, ok := extractMongoOpMsgSingleJSON(v.Sections[0])
		if !ok {
			return false
		}
		doc, ok := parseOrderedJSONObject(raw)
		if !ok || mongoValueHasDisallowedStage(doc) {
			return false
		}
	case *MongoOpQuery:
		if v == nil {
			return false
		}
		doc, ok := parseOrderedJSONObject(v.Query)
		if !ok || mongoValueHasDisallowedStage(doc) {
			return false
		}
	case MongoOpQuery:
		doc, ok := parseOrderedJSONObject(v.Query)
		if !ok || mongoValueHasDisallowedStage(doc) {
			return false
		}
	default:
		return false
	}
	return true
}

// mongoValueHasDisallowedStage recursively rejects $out, $merge, and
// $changeStream anywhere inside a MongoDB command document (including nested
// $unionWith or $facet sub-pipelines).
func mongoValueHasDisallowedStage(v any) bool {
	switch x := v.(type) {
	case *orderedJSONObj:
		if x == nil {
			return false
		}
		for _, f := range x.fields {
			if f.key == "$out" || f.key == "$merge" || f.key == "$changeStream" {
				return true
			}
			if mongoValueHasDisallowedStage(f.val) {
				return true
			}
		}
	case []any:
		for _, elem := range x {
			if mongoValueHasDisallowedStage(elem) {
				return true
			}
		}
	}
	return false
}

// sqlNonFuncKeywords are SQL keywords and built-in type names that legitimately
// precede '(' without invoking a function.
var sqlNonFuncKeywords = map[string]bool{
	"ALL": true, "AND": true, "ANY": true, "ARRAY": true, "AS": true,
	"BETWEEN": true, "BIGINT": true, "BIT": true, "BOOLEAN": true,
	"CASE": true, "CAST": true, "CHAR": true, "CHARACTER": true,
	"DATE": true, "DECIMAL": true, "DISTINCT": true, "DOUBLE": true,
	"ELSE": true, "EXCEPT": true, "EXISTS": true, "EXTRACT": true,
	"FETCH": true, "FILTER": true, "FLOAT": true, "FROM": true,
	"GROUP": true, "HAVING": true, "ILIKE": true, "IN": true, "INT": true,
	"INTEGER": true, "INTERSECT": true, "INTERVAL": true, "IS": true,
	"JOIN": true, "LIKE": true, "LIMIT": true,
	"NOT": true, "NUMERIC": true, "OFFSET": true, "ON": true, "OR": true,
	"ORDER": true, "OVER": true, "PARTITION": true, "PRECISION": true,
	"REAL": true, "ROW": true, "SELECT": true, "SMALLINT": true, "SOME": true,
	"THEN": true, "TIME": true, "TIMESTAMP": true,
	"TIMESTAMPTZ": true, "UNION": true, "USING": true,
	"VALUES": true, "VARCHAR": true, "VARYING": true, "WHEN": true,
	"WHERE": true, "WINDOW": true, "ZONE": true,
}

// strictReadOnlySQLFunctions is a short allowlist of pure, side-effect-free
// standard SQL scalar and aggregate functions. Any function not on this list
// (nextval, setval, pg_advisory_lock, lo_*, dblink, user-defined functions,
// schema-qualified calls, quoted function names) is rejected fail-closed.
var strictReadOnlySQLFunctions = map[string]bool{
	"ABS": true, "ARRAY_AGG": true, "AVG": true,
	"BOOL_AND": true, "BOOL_OR": true,
	"CEIL": true, "CEILING": true, "CHAR_LENGTH": true, "COALESCE": true,
	"CONCAT": true, "CONCAT_WS": true, "COUNT": true,
	"CURRENT_DATE": true, "CURRENT_TIME": true, "CURRENT_TIMESTAMP": true,
	"DATE_PART": true, "DATE_TRUNC": true,
	"FLOOR": true, "GREATEST": true,
	"IF": true, "IFNULL": true, "IIF": true,
	"JSON_AGG": true, "JSON_EXTRACT": true, "JSON_UNQUOTE": true, "JSON_VALUE": true,
	"JSONB_AGG": true, "JSONB_EXTRACT_PATH": true, "JSONB_EXTRACT_PATH_TEXT": true,
	"LEAST": true, "LEFT": true, "LENGTH": true, "LOWER": true, "LTRIM": true,
	"MAX": true, "MIN": true, "MOD": true,
	"NOW": true, "NULLIF": true, "NVL": true,
	"OCTET_LENGTH": true, "POSITION": true, "POWER": true,
	"REPLACE": true, "RIGHT": true, "ROUND": true, "RTRIM": true,
	"SQRT": true, "STRING_AGG": true, "STRPOS": true, "SUBSTR": true, "SUBSTRING": true, "SUM": true,
	"TO_CHAR": true, "TO_DATE": true, "TO_TIMESTAMP": true, "TRIM": true, "TRUNC": true,
	"UPPER": true,
}

// isStrictReadOnlySQLSelect enforces isReadOnlySQLSelect (single SELECT ...
// FROM, no locking clauses, no SELECT INTO, no CALL/EXPLAIN/WITH/DML/DDL, no
// TVF/LATERAL in FROM/JOIN) PLUS a strict allowlist on every function call
// anywhere in the statement.
func isStrictReadOnlySQLSelect(sql string, allowBackticks bool) bool {
	if sqlHasRawLexerHazard(sql, allowBackticks) {
		return false
	}
	if !isReadOnlySQLSelect(sql) {
		return false
	}
	norm, ok := normalizeSQLForReadCheck(sql)
	if !ok || norm == "" {
		return false
	}
	if sqlHasDollarQuoteOrSubqueryLockOutsideStrings(norm) {
		return false
	}
	return sqlCallsOnlyAllowlistedPureFunctions(norm)
}

// sqlHasRawLexerHazard runs BEFORE normalizeSQLForReadCheck to reject raw SQL
// constructs whose comment, quote, or operator semantics diverge between
// PostgreSQL and MySQL/MariaDB:
//   - '`' outside quotes when !allowBackticks (PostgreSQL operator char),
//   - '#' outside quotes (PostgreSQL operator vs MySQL line comment),
//   - ':=' outside quotes (MySQL session user-variable assignment),
//   - '--' outside quotes not followed by whitespace/EOF, or containing bare
//     '\r' not followed by '\n' (PostgreSQL CR comment termination vs MySQL),
//   - '/*!', '/*M!', '/*m!' executable comments, or nested/unclosed '/*', and
//   - backslashes or unclosed quotes inside '...', "...", or `...`.
func sqlHasRawLexerHazard(sql string, allowBackticks bool) bool {
	n := len(sql)
	for i := 0; i < n; {
		ch := sql[i]
		if ch == '`' && !allowBackticks {
			return true
		}
		if ch == '$' && allowBackticks {
			// MySQL/MariaDB have no $1 positional parameters; '$' outside quotes
			// can form unquoted UDF names such as 1$1(...) or $1(...).
			return true
		}
		if ch == '\'' || ch == '"' || ch == '`' {
			quote := ch
			i++
			closed := false
			for i < n {
				if sql[i] == '\\' {
					return true
				}
				if sql[i] == quote {
					if i+1 < n && sql[i+1] == quote {
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return true
			}
			continue
		}
		if ch == '#' {
			return true
		}
		if ch == ':' && i+1 < n && sql[i+1] == '=' {
			return true
		}
		if ch == '-' && i+1 < n && sql[i+1] == '-' {
			if i+2 < n {
				next := sql[i+2]
				if next != ' ' && next != '\t' && next != '\n' && !(next == '\r' && i+3 < n && sql[i+3] == '\n') {
					return true
				}
			}
			i += 2
			for i < n && sql[i] != '\n' {
				if sql[i] == '\r' && (i+1 >= n || sql[i+1] != '\n') {
					return true
				}
				i++
			}
			continue
		}
		if ch == '/' && i+1 < n && sql[i+1] == '*' {
			if i+2 < n && sql[i+2] == '!' {
				return true
			}
			if i+3 < n && (sql[i+2] == 'M' || sql[i+2] == 'm') && sql[i+3] == '!' {
				return true
			}
			i += 2
			closed := false
			for i+1 < n {
				if sql[i] == '/' && sql[i+1] == '*' {
					// Reject nested block comment opener fail-closed.
					return true
				}
				if sql[i] == '*' && sql[i+1] == '/' {
					i += 2
					closed = true
					break
				}
				i++
			}
			if !closed {
				return true
			}
			continue
		}
		i++
	}
	return false
}

// sqlHasDollarQuoteOrSubqueryLockOutsideStrings fails closed on:
//   - any backslash inside a single-quoted literal (Postgres
//     standard_conforming_strings=on vs MySQL \' desync),
//   - any '$' outside quotes that is not a pure positional parameter $[1-9][0-9]*
//     (rejecting $$, $tag$, non-ASCII $é$, etc.), and
//   - locking clauses (FOR UPDATE/SHARE/NO KEY UPDATE/KEY SHARE, LOCK IN SHARE
//     MODE) even when followed by ')' or ';' in a subquery.
//
// Double-quoted and backtick-quoted identifiers are skipped cleanly so a "'"
// inside an identifier name cannot swallow trailing locking clauses.
func sqlHasDollarQuoteOrSubqueryLockOutsideStrings(norm string) bool {
	n := len(norm)
	var words []string
	for i := 0; i < n; {
		ch := norm[i]
		if ch == '\'' {
			i++
			closed := false
			for i < n {
				if norm[i] == '\\' {
					// Fail closed on backslash in single-quoted literal to prevent
					// Postgres vs MySQL quote-escape desync.
					return true
				}
				if norm[i] == '\'' {
					if i+1 < n && norm[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return true
			}
			words = append(words, "")
			continue
		}
		if ch == '"' || ch == '`' {
			quote := ch
			i++
			closed := false
			for i < n {
				if norm[i] == '\\' {
					return true
				}
				if norm[i] == quote {
					if i+1 < n && norm[i+1] == quote {
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return true
			}
			words = append(words, "")
			continue
		}
		if ch == '$' {
			// Allow only standalone ASCII positional parameters $[1-9][0-9]*;
			// fail closed on $$, $tag$, non-ASCII $é$, digit/ident-prefixed
			// 1$1, or any $1(...) call-like form.
			if i > 0 && (isSQLIdentPart(norm[i-1]) || norm[i-1] >= 0x80) {
				return true
			}
			j := i + 1
			if j >= n || norm[j] < '1' || norm[j] > '9' {
				return true
			}
			for j < n && norm[j] >= '0' && norm[j] <= '9' {
				j++
			}
			if j < n && (isSQLIdentPart(norm[j]) || norm[j] >= 0x80 || norm[j] == '$') {
				return true
			}
			k := j
			for k < n && norm[k] == ' ' {
				k++
			}
			if k < n && norm[k] == '(' {
				return true
			}
			words = append(words, "")
			i = j
			continue
		}
		if (ch >= '0' && ch <= '9') || ch == '$' {
			for i < n && ((norm[i] >= '0' && norm[i] <= '9') || norm[i] == '$') {
				i++
			}
			j := i
			for j < n && norm[j] == ' ' {
				j++
			}
			if j < n && norm[j] == '(' {
				return false
			}
			continue
		}
		if isSQLIdentStart(ch) {
			start := i
			for i < n && (isSQLIdentStart(norm[i]) || (norm[i] >= '0' && norm[i] <= '9')) {
				i++
			}
			words = append(words, strings.ToUpper(norm[start:i]))
			continue
		}
		if ch != ' ' {
			words = append(words, string(ch))
		}
		i++
	}
	for i := 0; i < len(words); i++ {
		if words[i] == "INTO" || words[i] == "UESCAPE" {
			return true
		}
		if words[i] == "FOR" {
			if i+1 < len(words) && (words[i+1] == "UPDATE" || words[i+1] == "SHARE") {
				return true
			}
			if i+3 < len(words) && words[i+1] == "NO" && words[i+2] == "KEY" && words[i+3] == "UPDATE" {
				return true
			}
			if i+2 < len(words) && words[i+1] == "KEY" && words[i+2] == "SHARE" {
				return true
			}
		}
		if words[i] == "LOCK" && i+3 < len(words) && words[i+1] == "IN" && words[i+2] == "SHARE" && words[i+3] == "MODE" {
			return true
		}
	}
	return false
}

func sqlCallsOnlyAllowlistedPureFunctions(norm string) bool {
	n := len(norm)
	for i := 0; i < n; {
		ch := norm[i]
		// Skip single-quoted string literals, but fail closed if immediately
		// followed by '(' (e.g. Postgres U&"fn" UESCAPE '!' (...)).
		if ch == '\'' {
			i++
			for i < n {
				if norm[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if norm[i] == '\'' {
					if i+1 < n && norm[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			j := i
			for j < n && norm[j] == ' ' {
				j++
			}
			if j < n && norm[j] == '(' {
				return false
			}
			continue
		}
		// Reject any double-quoted or backtick-quoted identifier invoked as a
		// function (e.g. "nextval"(...) or `my_fn`(...)).
		if ch == '"' || ch == '`' {
			quote := ch
			i++
			for i < n {
				if norm[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if norm[i] == quote {
					if i+1 < n && norm[i+1] == quote {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			j := i
			for j < n && norm[j] == ' ' {
				j++
			}
			if j < n && norm[j] == '(' {
				return false
			}
			continue
		}
		if (ch >= '0' && ch <= '9') || ch == '$' {
			for i < n && ((norm[i] >= '0' && norm[i] <= '9') || norm[i] == '$') {
				i++
			}
			j := i
			for j < n && norm[j] == ' ' {
				j++
			}
			if j < n && norm[j] == '(' {
				return false
			}
			continue
		}
		if isSQLIdentStart(ch) {
			start := i
			hasDot := false
			hasNonASCII := false
			for i < n && (isSQLIdentPart(norm[i]) || norm[i] == '.') {
				if norm[i] == '.' {
					hasDot = true
				}
				if norm[i] >= 0x80 {
					hasNonASCII = true
				}
				i++
			}
			ident := norm[start:i]
			j := i
			for j < n && norm[j] == ' ' {
				j++
			}
			if j < n && norm[j] == '(' {
				// Reject schema-qualified calls (including spaced "public . count(...)"),
				// non-ASCII function identifiers (prevents Unicode ToUpper spoofing like
				// U+017F "ſum" -> "SUM"), and digit-prefixed MySQL identifiers ("1count(...)").
				if hasDot || hasNonASCII {
					return false
				}
				if start > 0 && norm[start-1] >= '0' && norm[start-1] <= '9' {
					return false
				}
				k := start - 1
				for k >= 0 && norm[k] == ' ' {
					k--
				}
				if k >= 0 && norm[k] == '.' {
					return false
				}
				upper := strings.ToUpper(ident)
				if !sqlNonFuncKeywords[upper] && !strictReadOnlySQLFunctions[upper] {
					return false
				}
			}
			continue
		}
		i++
	}
	return true
}

func isSQLIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' || b >= 0x80
}

func isSQLIdentPart(b byte) bool {
	return isSQLIdentStart(b) || (b >= '0' && b <= '9') || b == '$'
}

// readOnlyRedisCommands is the strict allowlist of single-shot read-only Redis
// commands. Mutating or stateful commands (GETDEL, GETEX, GETSET, SPOP, BLPOP,
// BRPOP, XREADGROUP, EVAL, EVALSHA, FCALL, SCAN/HSCAN/SSCAN/ZSCAN, SET, DEL,
// MULTI, EXEC, etc.) are excluded fail-closed.
var readOnlyRedisCommands = map[string]bool{
	"GET":       true,
	"MGET":      true,
	"HGET":      true,
	"HMGET":     true,
	"HGETALL":   true,
	"HKEYS":     true,
	"HVALS":     true,
	"HLEN":      true,
	"HEXISTS":   true,
	"EXISTS":    true,
	"TTL":       true,
	"PTTL":      true,
	"TYPE":      true,
	"STRLEN":    true,
	"GETRANGE":  true,
	"LRANGE":    true,
	"LLEN":      true,
	"LINDEX":    true,
	"SMEMBERS":  true,
	"SISMEMBER": true,
	"SCARD":     true,
	"ZRANGE":    true,
	"ZSCORE":    true,
	"ZCARD":     true,
	"ZCOUNT":    true,
	"PING":      true,
}

func isReadOnlyRedisMock(m *Mock) bool {
	if len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericResponses) == 0 {
		return false
	}
	foundResp := false
	for _, resp := range m.Spec.GenericResponses {
		for _, msg := range resp.Message {
			raw := decodeGenericMessage(msg)
			if raw == "" || strings.HasPrefix(raw, "-") {
				// Reject empty or Redis error (-ERR, -WRONGTYPE, -MOVED, ...) responses.
				return false
			}
			foundResp = true
		}
	}
	if !foundResp {
		return false
	}
	foundReq := false
	for _, req := range m.Spec.GenericRequests {
		for _, msg := range req.Message {
			raw := decodeGenericMessage(msg)
			cmd, ok := parseStrictSingleRESPCommand(raw)
			if !ok || !readOnlyRedisCommands[cmd] {
				return false
			}
			foundReq = true
		}
	}
	return foundReq
}

func decodeGenericMessage(msg OutputBinary) string {
	if strings.EqualFold(strings.TrimSpace(msg.Type), "base64") {
		b, err := base64.StdEncoding.DecodeString(msg.Data)
		if err != nil {
			return ""
		}
		return string(b)
	}
	return msg.Data
}

// parseStrictSingleRESPCommand extracts the uppercased Redis command name from
// a single complete RESP array (*N\r\n$len\r\n...\r\n) with zero trailing
// bytes, or a single-line inline command. Rejects pipelined frames, malformed
// lengths, or trailing data so a GET+SET pipeline can never be misclassified.
func parseStrictSingleRESPCommand(raw string) (string, bool) {
	if raw == "" {
		return "", false
	}
	if raw[0] == '*' {
		nl := strings.Index(raw, "\r\n")
		if nl < 2 {
			return "", false
		}
		argc, err := strconv.Atoi(raw[1:nl])
		if err != nil || argc < 1 || argc > 1024 {
			return "", false
		}
		pos := nl + 2
		var firstArg string
		for i := 0; i < argc; i++ {
			if pos >= len(raw) || raw[pos] != '$' {
				return "", false
			}
			lenEnd := strings.Index(raw[pos:], "\r\n")
			if lenEnd < 2 {
				return "", false
			}
			argLen, err := strconv.Atoi(raw[pos+1 : pos+lenEnd])
			if err != nil || argLen < 0 {
				return "", false
			}
			dataStart := pos + lenEnd + 2
			dataEnd := dataStart + argLen
			if dataEnd+2 > len(raw) || raw[dataEnd] != '\r' || raw[dataEnd+1] != '\n' {
				return "", false
			}
			if i == 0 {
				firstArg = strings.ToUpper(strings.TrimSpace(raw[dataStart:dataEnd]))
			}
			pos = dataEnd + 2
		}
		if pos != len(raw) || firstArg == "" {
			return "", false
		}
		return firstArg, true
	}
	// Single-line inline command: allow at most one trailing \r\n or \n.
	s := strings.TrimSuffix(raw, "\r\n")
	s = strings.TrimSuffix(s, "\n")
	if strings.ContainsAny(s, "\r\n") {
		return "", false
	}
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return "", false
	}
	return strings.ToUpper(fields[0]), true
}
