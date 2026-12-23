package models

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"go.keploy.io/server/v3/pkg/models/mysql"
)

// ReadOnlyCallSignature returns a canonical deterministic signature covering
// BOTH request AND recorded response for m ONLY when IsReadOnlyDataMock(m) is
// true (strict fail-closed read-only check). Returns ("", false) for any
// write, mutating/unsure read, spilled/missing response, fault, or
// unclassified protocol. Including the response digest guarantees that an
// in-window test call with the same request as a background call but a
// DIFFERENT recorded answer never shares a signature with the background call.
func ReadOnlyCallSignature(m *Mock) (string, bool) {
	if m == nil {
		return "", false
	}
	if m.onDisk != nil {
		if !m.onDisk.readOnlyData || m.onDisk.readOnlyCallSig == "" {
			return "", false
		}
		return m.onDisk.readOnlyCallSig, true
	}
	if !IsReadOnlyDataMock(m) {
		return "", false
	}
	if m.HasSpilledResponse() {
		return "", false
	}
	switch m.Kind {
	case HTTP, MySQL, Mongo:
		reqKey, ok := ReadThroughKey(m)
		if !ok || reqKey == "" {
			return "", false
		}
		respDigest := ReadThroughResponseDigest(m)
		if respDigest == "" {
			return "", false
		}
		return hashReadThroughParts(string(m.Kind), reqKey, respDigest), true
	case HTTP2:
		if m.Spec.HTTP2Req == nil || m.Spec.HTTP2Resp == nil {
			return "", false
		}
		var ct, ce string
		for k, v := range m.Spec.HTTP2Resp.Headers {
			switch strings.ToLower(strings.TrimSpace(k)) {
			case "content-type":
				ct = strings.TrimSpace(v)
			case "content-encoding":
				ce = strings.TrimSpace(v)
			}
		}
		return hashReadThroughParts(
			string(HTTP2),
			strings.ToUpper(strings.TrimSpace(string(m.Spec.HTTP2Req.Method))),
			strings.ToLower(strings.TrimSpace(m.Spec.HTTP2Req.Scheme)),
			strings.ToLower(strings.TrimSpace(m.Spec.HTTP2Req.Authority)),
			strings.TrimSpace(m.Spec.HTTP2Req.URL),
			fmt.Sprintf("%d", m.Spec.HTTP2Resp.StatusCode),
			ct,
			ce,
			m.Spec.HTTP2Resp.Body,
		), true
	case PostgresV3:
		if m.Spec.PostgresV3 == nil || m.Spec.PostgresV3.Query == nil || m.Spec.PostgresV3.Query.Response == nil {
			return "", false
		}
		if m.Spec.PostgresV3.Query.Response.Error != nil || m.Spec.PostgresV3.Query.SideEffects != nil {
			return "", false
		}
		port := readThroughDestPort(m.Spec.Metadata)
		parts := []string{
			string(PostgresV3),
			port,
			strings.TrimSpace(m.Spec.PostgresV3.Query.SQLNormalized),
		}
		for _, oid := range m.Spec.PostgresV3.Query.ParamOIDs {
			parts = append(parts, fmt.Sprintf("oid:%d", oid))
		}
		for _, bv := range m.Spec.PostgresV3.Query.BindValues {
			parts = append(parts, fmt.Sprintf("v:%v", bv.Value))
		}
		for _, lit := range m.Spec.PostgresV3.Query.Literals {
			parts = append(parts, fmt.Sprintf("lit:%v", lit.Value))
		}
		respBytes, err := json.Marshal(m.Spec.PostgresV3.Query.Response)
		if err != nil || len(respBytes) == 0 {
			return "", false
		}
		parts = append(parts, "resp:"+string(respBytes))
		return hashReadThroughParts(parts...), true
	case REDIS:
		if len(m.Spec.GenericResponses) == 0 {
			return "", false
		}
		port := readThroughDestPort(m.Spec.Metadata)
		parts := []string{string(REDIS), port}
		for _, req := range m.Spec.GenericRequests {
			for _, msg := range req.Message {
				parts = append(parts, "req:"+decodeGenericMessage(msg))
			}
		}
		for _, resp := range m.Spec.GenericResponses {
			for _, msg := range resp.Message {
				parts = append(parts, "resp:"+decodeGenericMessage(msg))
			}
		}
		return hashReadThroughParts(parts...), true
	default:
		return "", false
	}
}

// IsReadOnlyDataMock reports, fail-closed, whether m is a proven read-only
// data-plane mock (never a write/mutating call, never an unknown/unclassified
// protocol, never a fault or protocol-phase frame).
//
// Used for:
//   - F1a: legacy mappingless sets' post-last-test (AtStop) read-only worker
//     ticks, which must not fail a set when fewer ticks fire on replay, while
//     unmade post-last-test writes continue to fail closed.
//   - F2d: redundant identical read checks.
//
// When unsure, returns false (fail closed).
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
	if cp := *m; cp.IsProtocolPhase() {
		return false
	}
	if _, isWrite := WriteKindOf(m); isWrite {
		return false
	}

	switch m.Kind {
	case HTTP:
		if m.Spec.HTTPReq == nil || m.Spec.HTTPResp == nil {
			return false
		}
		if len(m.Spec.HTTPReq.Body) > 0 || hasHTTPUpgradeHeader(m.Spec.HTTPReq.Header) {
			return false
		}
		_, ok := ReadThroughKey(m)
		return ok
	case HTTP2:
		if m.Spec.HTTP2Req == nil || m.Spec.HTTP2Resp == nil {
			return false
		}
		if m.Spec.HTTP2Resp.StatusCode < 200 || m.Spec.HTTP2Resp.StatusCode >= 400 {
			return false
		}
		if len(m.Spec.HTTP2Req.Body) > 0 || hasHTTPUpgradeHeader(m.Spec.HTTP2Req.Headers) {
			return false
		}
		switch strings.ToUpper(strings.TrimSpace(string(m.Spec.HTTP2Req.Method))) {
		case "GET", "HEAD":
			return true
		default:
			return false
		}
	case MySQL:
		if _, ok := ReadThroughKey(m); !ok {
			return false
		}
		q, ok := mysqlQueryText(m)
		return ok && isReadOnlySQLSelectStrict(q)
	case PostgresV3:
		if m.Spec.PostgresV3 == nil || m.Spec.PostgresV3.Type != PostgresV3TypeQuery || m.Spec.PostgresV3.Query == nil {
			return false
		}
		return isReadOnlySQLSelectStrict(m.Spec.PostgresV3.Query.SQLNormalized)
	case Mongo:
		if _, ok := ReadThroughKey(m); !ok {
			return false
		}
		return !mongoMockHasNestedWriteStage(m)
	case REDIS:
		return isReadOnlyRedisMock(m)
	default:
		// Fail closed for unknown or unclassified kinds.
		return false
	}
}

func hasHTTPUpgradeHeader(headers map[string]string) bool {
	for k, v := range headers {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "upgrade" || lk == ":protocol" {
			if strings.TrimSpace(v) != "" {
				return true
			}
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

func mysqlQueryText(m *Mock) (string, bool) {
	if m == nil || len(m.Spec.MySQLRequests) != 1 {
		return "", false
	}
	switch qp := m.Spec.MySQLRequests[0].Message.(type) {
	case *mysql.QueryPacket:
		if qp == nil {
			return "", false
		}
		return qp.Query, true
	case mysql.QueryPacket:
		return qp.Query, true
	default:
		return "", false
	}
}

// allowedSQLCallTokens is the short, closed allowlist of SQL syntax keywords,
// pure scalar/aggregate functions, and SQL cast type names permitted before
// '(' in a proven read-only SELECT. Every other function call (nextval,
// setval, pg_advisory_lock, lo_*, dblink, user functions, schema-qualified
// calls, etc.) fails closed.
var allowedSQLCallTokens = map[string]bool{
	// SQL clause / operator keywords that can precede '('
	"SELECT": true, "FROM": true, "WHERE": true, "AND": true, "OR": true,
	"NOT": true, "IN": true, "EXISTS": true, "ON": true, "USING": true,
	"VALUES": true, "CASE": true, "WHEN": true, "THEN": true, "ELSE": true,
	"AS": true, "OVER": true, "BY": true, "HAVING": true, "JOIN": true,
	"LEFT": true, "RIGHT": true, "INNER": true, "OUTER": true, "CROSS": true,
	"UNION": true, "INTERSECT": true, "EXCEPT": true, "ANY": true, "ALL": true,
	"SOME": true, "BETWEEN": true, "IS": true, "LIKE": true, "ILIKE": true,
	"SIMILAR": true, "FILTER": true, "DISTINCT": true, "CAST": true,
	"CONVERT": true, "EXTRACT": true, "TRIM": true, "SUBSTRING": true,
	"OVERLAY": true, "POSITION": true, "TREAT": true, "PARTITION": true,
	"ORDER": true, "GROUP": true,
	// Pure side-effect-free SQL scalar & aggregate functions
	"COUNT": true, "SUM": true, "AVG": true, "MIN": true, "MAX": true,
	"COALESCE": true, "NULLIF": true, "IFNULL": true, "ISNULL": true,
	"GREATEST": true, "LEAST": true,
	"LOWER": true, "UPPER": true, "LENGTH": true, "CHAR_LENGTH": true,
	"OCTET_LENGTH": true, "LTRIM": true, "RTRIM": true, "BTRIM": true,
	"SUBSTR": true, "CONCAT": true, "CONCAT_WS": true, "REPLACE": true,
	"ROUND": true, "FLOOR": true, "CEIL": true, "CEILING": true,
	"ABS": true, "MOD": true, "POWER": true, "SQRT": true,
	"NOW": true, "CURRENT_TIMESTAMP": true, "CURRENT_DATE": true, "CURRENT_TIME": true,
	"DATE": true, "DATE_TRUNC": true, "TO_CHAR": true, "TO_DATE": true, "TO_TIMESTAMP": true,
	"ROW_NUMBER": true, "RANK": true, "DENSE_RANK": true,
	"ARRAY_AGG": true, "STRING_AGG": true, "BOOL_AND": true, "BOOL_OR": true,
	"JSON_EXTRACT": true, "JSONB_EXTRACT_PATH": true, "JSONB_EXTRACT_PATH_TEXT": true,
	// SQL type names used inside CAST(... AS TYPE(n))
	"VARCHAR": true, "CHAR": true, "CHARACTER": true, "NUMERIC": true,
	"DECIMAL": true, "INT": true, "INTEGER": true, "BIGINT": true,
	"SMALLINT": true, "FLOAT": true, "DOUBLE": true, "TIMESTAMP": true,
	"TIMESTAMPTZ": true, "TIME": true, "INTERVAL": true, "BIT": true,
	"VARBIT": true, "BINARY": true, "VARBINARY": true,
}

// isReadOnlySQLSelectStrict enforces isReadOnlySQLSelect (no comments tricks,
// no multi-statement, SELECT ... FROM ..., no FOR UPDATE/SHARE, no INTO, no
// DML/DDL, no CALL, no EXPLAIN, no WITH, no TVFs) PLUS a strict allowlist on
// every identifier preceding '('. Any unknown, schema-qualified, or quoted
// function call fails closed.
func isReadOnlySQLSelectStrict(sql string) bool {
	if !isReadOnlySQLSelect(sql) {
		return false
	}
	norm, ok := normalizeSQLForReadCheck(sql)
	if !ok || norm == "" {
		return false
	}
	upper := strings.ToUpper(norm)
	return sqlCallsAllAllowlisted(upper)
}

func sqlCallsAllAllowlisted(upper string) bool {
	inSingle, inDouble, inBacktick := false, false, false
	// Track the last non-space token before '(' so "fn (" and "schema.fn("
	// are both inspected accurately.
	lastTok := ""
	lastWasQuoted := false
	lastHadDot := false

	i := 0
	for i < len(upper) {
		ch := upper[i]
		if inSingle {
			if ch == '\\' && i+1 < len(upper) {
				i += 2
				continue
			}
			if ch == '\'' {
				if i+1 < len(upper) && upper[i+1] == '\'' {
					i += 2
					continue
				}
				inSingle = false
			}
			i++
			continue
		}
		if inDouble {
			if ch == '\\' && i+1 < len(upper) {
				i += 2
				continue
			}
			if ch == '"' {
				if i+1 < len(upper) && upper[i+1] == '"' {
					i += 2
					continue
				}
				inDouble = false
			}
			i++
			continue
		}
		if inBacktick {
			if ch == '`' {
				if i+1 < len(upper) && upper[i+1] == '`' {
					i += 2
					continue
				}
				inBacktick = false
			}
			i++
			continue
		}

		switch {
		case ch == '\'':
			inSingle = true
			lastTok = ""
			lastWasQuoted = false
			lastHadDot = false
			i++
		case ch == '"':
			inDouble = true
			lastTok = ""
			lastWasQuoted = true
			i++
		case ch == '`':
			inBacktick = true
			lastTok = ""
			lastWasQuoted = true
			i++
		case ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r':
			i++
		case ch == '(':
			if lastWasQuoted || lastHadDot {
				return false
			}
			if lastTok != "" && !allowedSQLCallTokens[lastTok] {
				return false
			}
			lastTok = ""
			lastWasQuoted = false
			lastHadDot = false
			i++
		case isSQLIdentStart(ch):
			start := i
			i++
			for i < len(upper) && isSQLIdentPart(upper[i]) {
				i++
			}
			tok := upper[start:i]
			if lastTok == "." {
				lastHadDot = true
			} else {
				lastHadDot = false
			}
			lastTok = tok
			lastWasQuoted = false
		case ch == '.':
			lastTok = "."
			lastWasQuoted = false
			lastHadDot = true
			i++
		default:
			lastTok = ""
			lastWasQuoted = false
			lastHadDot = false
			i++
		}
	}
	return true
}

func isSQLIdentStart(b byte) bool {
	return (b >= 'A' && b <= 'Z') || b == '_' || b == '$'
}

func isSQLIdentPart(b byte) bool {
	return isSQLIdentStart(b) || (b >= '0' && b <= '9')
}

// mongoMockHasNestedWriteStage recursively checks Mongo aggregate pipelines
// (including nested $lookup / $unionWith sub-pipelines) for $out, $merge, or
// $changeStream stages.
func mongoMockHasNestedWriteStage(m *Mock) bool {
	if m == nil {
		return true
	}
	for _, req := range m.Spec.MongoRequests {
		var sections []string
		switch v := req.Message.(type) {
		case *MongoOpMessage:
			if v != nil {
				sections = v.Sections
			}
		case MongoOpMessage:
			sections = v.Sections
		case *MongoOpQuery:
			if v != nil && v.Query != "" {
				if doc, ok := parseOrderedJSONObject(v.Query); !ok || orderedJSONHasMongoWriteStage(doc) {
					return true
				}
			}
		case MongoOpQuery:
			if v.Query != "" {
				if doc, ok := parseOrderedJSONObject(v.Query); !ok || orderedJSONHasMongoWriteStage(doc) {
					return true
				}
			}
		}
		for _, sec := range sections {
			raw, ok := extractMongoOpMsgSingleJSON(sec)
			if !ok {
				return true
			}
			doc, ok := parseOrderedJSONObject(raw)
			if !ok || orderedJSONHasMongoWriteStage(doc) {
				return true
			}
		}
	}
	return false
}

func orderedJSONHasMongoWriteStage(v any) bool {
	switch x := v.(type) {
	case *orderedJSONObj:
		if x == nil {
			return false
		}
		for _, f := range x.fields {
			if f.key == "$out" || f.key == "$merge" || f.key == "$changeStream" {
				return true
			}
			if orderedJSONHasMongoWriteStage(f.val) {
				return true
			}
		}
	case []any:
		for _, elem := range x {
			if orderedJSONHasMongoWriteStage(elem) {
				return true
			}
		}
	}
	return false
}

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
	foundFrame := false
	for _, req := range m.Spec.GenericRequests {
		for _, msg := range req.Message {
			raw := decodeGenericMessage(msg)
			cmd, ok := parseRESPCommandName(raw)
			if !ok || !readOnlyRedisCommands[cmd] {
				return false
			}
			foundFrame = true
		}
	}
	return foundFrame
}

func decodeGenericMessage(msg OutputBinary) string {
	if strings.EqualFold(strings.TrimSpace(msg.Type), "base64") {
		if b, err := base64.StdEncoding.DecodeString(msg.Data); err == nil {
			return string(b)
		}
	}
	return msg.Data
}

// parseRESPCommandName extracts the uppercased Redis command name from a
// single RESP array (*N\r\n$len\r\nCMD\r\n...) or inline command. Rejects
// multi-command pipelines where any command is not parsed cleanly.
func parseRESPCommandName(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	if strings.HasPrefix(s, "*") {
		lines := strings.Split(s, "\r\n")
		if len(lines) < 3 || !strings.HasPrefix(lines[1], "$") {
			return "", false
		}
		// Reject pipelined frames containing more than one RESP command so a
		// GET+SET pipeline can never be misclassified as read-only.
		cmdCount := 0
		for _, ln := range lines {
			if strings.HasPrefix(ln, "*") {
				cmdCount++
			}
		}
		if cmdCount != 1 {
			return "", false
		}
		cmd := strings.ToUpper(strings.TrimSpace(lines[2]))
		return cmd, cmd != ""
	}
	if strings.Contains(s, "\n") {
		return "", false
	}
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return "", false
	}
	return strings.ToUpper(fields[0]), true
}
