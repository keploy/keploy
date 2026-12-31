package models

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"math"
	"net/url"
	"strconv"
	"strings"

	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// MockCallKey builds a canonical, protocol-aware call key directly from a
// recorded mock's request payload (never falling back to bare protocol names,
// server addresses, or generic wire opcodes like COM_QUERY):
//   - HTTP/1.1, HTTP/2, gRPC: method + shaped path (plus operation label when present)
//   - SQS (over HTTP): operation + queue name
//   - MySQL, PostgreSQL: normalized SQL statement with literals removed (incl. prepared)
//   - MongoDB: command + collection (including legacy whole-message operation metadata)
//   - Redis: command + key
//   - Kafka, Pulsar: operation + topic
//
// Returns "" when no canonical call key can be extracted from the recording;
// callers treat "" as unclear (report notice only, never a test failure).
func MockCallKey(m *Mock) string {
	if m == nil {
		return ""
	}
	if d := m.onDisk; d != nil {
		return d.display(m, MockCallKey, "")
	}
	switch {
	case m.Spec.HTTPReq != nil:
		return httpOrSQSCallKey(m)
	case m.Spec.HTTP2Req != nil:
		return http2CallKey(m)
	case m.Spec.GRPCReq != nil:
		return grpcCallKey(m)
	case m.Kind == MySQL || len(m.Spec.MySQLRequests) > 0:
		return mysqlCallKey(m)
	case m.Kind == PostgresV3 || m.Kind == Postgres || m.Kind == PostgresV2 || m.Spec.PostgresV3 != nil || len(m.Spec.PostgresRequestsV2) > 0:
		return postgresCallKey(m)
	case m.Kind == Mongo || len(m.Spec.MongoRequests) > 0:
		return mongoRecordCallKey(m)
	case m.Kind == REDIS:
		return redisCallKey(m)
	case m.Kind == KAFKA:
		return kafkaCallKey(m)
	case strings.EqualFold(string(m.Kind), "pulsar"):
		return pulsarCallKey(m)
	}
	if m.Kind == GRPC_EXPORT {
		return grpcCallKey(m)
	}
	return ""
}

func httpHostLabel(rawURL string, headers map[string]string) string {
	if u, err := ParseRequestURL(strings.TrimSpace(rawURL)); err == nil && u.Host != "" {
		return strings.ToLower(strings.TrimSpace(u.Host))
	}
	for k, v := range headers {
		if strings.EqualFold(k, "Host") || strings.EqualFold(k, ":authority") {
			if h := strings.ToLower(strings.TrimSpace(v)); h != "" {
				return h
			}
		}
	}
	return ""
}

// jsonBodyOpLabel extracts an operation label from a JSON GraphQL
// (operationName + query) or JSON-RPC (jsonrpc + method) request body when no
// external HTTPOperationLabel reader is registered.
func jsonBodyOpLabel(body string) string {
	trimmed := strings.TrimSpace(body)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return ""
	}
	var env struct {
		OperationName string `json:"operationName"`
		Query         string `json:"query"`
		JSONRPC       string `json:"jsonrpc"`
		Method        string `json:"method"`
	}
	if json.Unmarshal([]byte(trimmed), &env) != nil {
		return ""
	}
	if op := strings.TrimSpace(env.OperationName); op != "" && strings.TrimSpace(env.Query) != "" {
		return "graphql:" + op
	}
	if m := strings.TrimSpace(env.Method); m != "" && strings.TrimSpace(env.JSONRPC) != "" {
		return "jsonrpc:" + m
	}
	return ""
}

func httpOrSQSCallKey(m *Mock) string {
	req := m.Spec.HTTPReq
	if req == nil {
		return ""
	}
	if sqsKey := sqsCallKeyFromHTTP(req); sqsKey != "" {
		return sqsKey
	}
	method := strings.ToUpper(strings.TrimSpace(string(req.Method)))
	if method == "" {
		return ""
	}
	pathShape := httpPathShape(req.URL, DeclaredPathPlaces(m))
	if pathShape == "" {
		return ""
	}
	host := httpHostLabel(req.URL, req.Header)
	key := "http|" + method + " " + pathShape
	if host != "" {
		key = "http|" + host + "|" + method + " " + pathShape
	}
	op := strings.TrimSpace(HTTPOperationLabel(req))
	if op == "" {
		op = headerOpLabel(req.Header)
	}
	if op == "" {
		op = jsonBodyOpLabel(req.Body)
	}
	if op != "" {
		key += "|" + strings.ToLower(op)
	}
	return key
}

func http2CallKey(m *Mock) string {
	req := m.Spec.HTTP2Req
	if req == nil {
		return ""
	}
	if sqsKey := sqsCallKeyFromParts(req.Headers, req.URL, req.Body); sqsKey != "" {
		return sqsKey
	}
	method := strings.ToUpper(strings.TrimSpace(string(req.Method)))
	if method == "" {
		return ""
	}
	pathShape := httpPathShape(req.URL, DeclaredPathPlaces(m))
	if pathShape == "" {
		return ""
	}
	host := strings.ToLower(strings.TrimSpace(req.Authority))
	if host == "" {
		host = httpHostLabel(req.URL, req.Headers)
	}
	key := "http2|" + method + " " + pathShape
	if host != "" {
		key = "http2|" + host + "|" + method + " " + pathShape
	}
	op := strings.TrimSpace(HTTPOperationLabel(&HTTPReq{
		Method: Method(req.Method),
		URL:    req.URL,
		Header: req.Headers,
		Body:   req.Body,
	}))
	if op == "" {
		op = headerOpLabel(req.Headers)
	}
	if op == "" {
		op = jsonBodyOpLabel(req.Body)
	}
	if op != "" {
		key += "|" + strings.ToLower(op)
	}
	return key
}

func grpcCallKey(m *Mock) string {
	var path, method string
	if m.Spec.GRPCReq != nil {
		path = strings.TrimSpace(m.Spec.GRPCReq.Headers.PseudoHeaders[":path"])
		method = strings.ToUpper(strings.TrimSpace(m.Spec.GRPCReq.Headers.PseudoHeaders[":method"]))
	}
	if path == "" && m.Spec.Metadata != nil {
		if op := strings.TrimSpace(m.Spec.Metadata["operation"]); strings.HasPrefix(op, "/") {
			path = op
		}
	}
	if path == "" {
		return ""
	}
	if method == "" {
		method = "POST"
	}
	shaped := CallShape("gRPC", path)
	if shaped == "" {
		shaped = PathShape(path)
	}
	if shaped == "" {
		return ""
	}
	return "grpc|" + method + " " + shaped
}

func httpPathShape(rawURL string, declared []string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return ""
	}
	u, err := ParseRequestURL(rawURL)
	if err != nil {
		return ""
	}
	p := u.EscapedPath()
	if p == "" {
		p = "/"
	}
	relative := p[0] != '/'
	if relative {
		p = "/" + p
	}
	shape := holePathPlaces(PathShape(p), declared)
	if relative {
		shape = strings.TrimPrefix(shape, "/")
	}
	return shape
}

func headerOpLabel(headers map[string]string) string {
	for k, v := range headers {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "x-amz-target", "soapaction":
			if val := strings.Trim(strings.TrimSpace(v), `"`); val != "" {
				return val
			}
		}
	}
	return ""
}

func sqsCallKeyFromHTTP(req *HTTPReq) string {
	if req == nil {
		return ""
	}
	return sqsCallKeyFromParts(req.Header, req.URL, req.Body)
}

func sqsCallKeyFromParts(headers map[string]string, rawURL, body string) string {
	var op string
	for k, v := range headers {
		if strings.EqualFold(strings.TrimSpace(k), "x-amz-target") {
			val := strings.TrimSpace(v)
			if strings.HasPrefix(val, "AmazonSQS.") {
				op = strings.TrimPrefix(val, "AmazonSQS.")
				break
			}
		}
	}
	var queueURL string
	if op != "" {
		var bodyMap map[string]interface{}
		if json.Unmarshal([]byte(body), &bodyMap) == nil {
			if q, ok := bodyMap["QueueUrl"].(string); ok {
				queueURL = strings.TrimSpace(q)
			}
		}
	}
	if op == "" || queueURL == "" {
		// Check query/form parameters for legacy SQS Query protocol (Action=...&QueueUrl=...).
		var parsedPath string
		if u, err := ParseRequestURL(strings.TrimSpace(rawURL)); err == nil {
			q := u.Query()
			if op == "" {
				if a := strings.TrimSpace(q.Get("Action")); isSQSAction(a) {
					op = a
				}
			}
			if queueURL == "" {
				queueURL = strings.TrimSpace(q.Get("QueueUrl"))
			}
			if u.Path != "" && u.Path != "/" {
				parsedPath = u.Path
			}
		}
		if strings.Contains(body, "Action=") || strings.Contains(body, "QueueUrl=") {
			if vals, err := url.ParseQuery(body); err == nil {
				if op == "" {
					if a := strings.TrimSpace(vals.Get("Action")); isSQSAction(a) {
						op = a
					}
				}
				if queueURL == "" {
					queueURL = strings.TrimSpace(vals.Get("QueueUrl"))
				}
			}
		}
		if queueURL == "" && op != "" && parsedPath != "" {
			queueURL = parsedPath
		}
	}
	if op == "" {
		return ""
	}
	queue := sqsQueueName(queueURL)
	if queue == "" {
		return ""
	}
	return "sqs|" + strings.ToLower(op) + "|" + queue
}

// IsSQSAction reports whether a is a known AWS SQS operation name.
func IsSQSAction(a string) bool {
	return isSQSAction(a)
}

func isSQSAction(a string) bool {
	switch a {
	case "SendMessage", "SendMessageBatch", "ReceiveMessage", "DeleteMessage",
		"DeleteMessageBatch", "ChangeMessageVisibility", "ChangeMessageVisibilityBatch",
		"GetQueueAttributes", "SetQueueAttributes", "GetQueueUrl", "PurgeQueue":
		return true
	}
	return false
}

func sqsQueueName(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if u, err := url.Parse(raw); err == nil && u.Path != "" {
		raw = u.Path
	}
	raw = strings.Trim(raw, "/")
	if raw == "" {
		return ""
	}
	if idx := strings.LastIndexByte(raw, '/'); idx >= 0 {
		raw = raw[idx+1:]
	}
	return raw
}

// MySQLPreparedStmtInfo extracts prepared-statement identity from a recorded
// MySQL COM_STMT_PREPARE or COM_STMT_EXECUTE mock so callers can resolve real
// COM_STMT_EXECUTE mocks (which record only StatementID + connID) against their
// matching COM_STMT_PREPARE query.
func MySQLPreparedStmtInfo(m *Mock) (connID string, stmtID uint32, prepareSQL string, isPrepare, isExecute bool) {
	if m == nil || m.Kind != MySQL {
		return "", 0, "", false, false
	}
	if m.Spec.Metadata != nil {
		connID = strings.TrimSpace(m.Spec.Metadata["connID"])
	}
	for _, req := range m.Spec.MySQLRequests {
		switch pkt := req.Message.(type) {
		case *mysql.StmtPreparePacket:
			if pkt != nil && strings.TrimSpace(pkt.Query) != "" {
				isPrepare = true
				prepareSQL = strings.TrimSpace(pkt.Query)
			}
		case mysql.StmtPreparePacket:
			if strings.TrimSpace(pkt.Query) != "" {
				isPrepare = true
				prepareSQL = strings.TrimSpace(pkt.Query)
			}
		case *mysql.StmtExecutePacket:
			if pkt != nil && pkt.StatementID != 0 {
				return connID, pkt.StatementID, "", false, true
			}
		case mysql.StmtExecutePacket:
			if pkt.StatementID != 0 {
				return connID, pkt.StatementID, "", false, true
			}
		}
	}
	if isPrepare {
		for _, resp := range m.Spec.MySQLResponses {
			switch pkt := resp.Message.(type) {
			case *mysql.StmtPrepareOkPacket:
				if pkt != nil && pkt.StatementID != 0 {
					return connID, pkt.StatementID, prepareSQL, true, false
				}
			case mysql.StmtPrepareOkPacket:
				if pkt.StatementID != 0 {
					return connID, pkt.StatementID, prepareSQL, true, false
				}
			}
		}
	}
	return connID, 0, "", false, false
}

// MySQLStmtExecuteKey formats the canonical call key for a resolved MySQL
// prepared statement execute query.
func MySQLStmtExecuteKey(query string) string {
	if s := sqlShapeForKey(query, false); s != "" {
		return "mysql|EXECUTE " + s
	}
	return ""
}

func mysqlCallKey(m *Mock) string {
	for _, req := range m.Spec.MySQLRequests {
		switch pkt := req.Message.(type) {
		case *mysql.QueryPacket:
			if pkt != nil {
				if q := firstNonEmpty(pkt.Query, pkt.LegacyQuery); q != "" {
					if s := sqlShapeForKey(q, false); s != "" {
						return "mysql|" + s
					}
				}
			}
		case mysql.QueryPacket:
			if q := firstNonEmpty(pkt.Query, pkt.LegacyQuery); q != "" {
				if s := sqlShapeForKey(q, false); s != "" {
					return "mysql|" + s
				}
			}
		case *mysql.StmtPreparePacket:
			if pkt != nil {
				if s := sqlShapeForKey(pkt.Query, false); s != "" {
					return "mysql|PREPARE " + s
				}
			}
		case mysql.StmtPreparePacket:
			if s := sqlShapeForKey(pkt.Query, false); s != "" {
				return "mysql|PREPARE " + s
			}
		case *mysql.StmtExecutePacket, mysql.StmtExecutePacket:
			if q := mysqlMetaSQL(req.Meta, m.Spec.Metadata); q != "" {
				if s := sqlShapeForKey(q, false); s != "" {
					return "mysql|EXECUTE " + s
				}
			}
			return ""
		case map[string]interface{}:
			if q, ok := pkt["query"].(string); ok && strings.TrimSpace(q) != "" {
				if s := sqlShapeForKey(q, false); s != "" {
					return "mysql|" + s
				}
			}
		}
		if q := mysqlMetaSQL(req.Meta, nil); q != "" {
			if s := sqlShapeForKey(q, false); s != "" {
				return "mysql|" + s
			}
		}
	}
	if q := mysqlMetaSQL(nil, m.Spec.Metadata); q != "" {
		if s := sqlShapeForKey(q, false); s != "" {
			return "mysql|" + s
		}
	}
	return ""
}

func mysqlMetaSQL(reqMeta, specMeta map[string]string) string {
	for _, md := range []map[string]string{reqMeta, specMeta} {
		if md == nil {
			continue
		}
		for _, k := range []string{"query", "sql", "statement", "preparedQuery", "prepared_query"} {
			if v := strings.TrimSpace(md[k]); v != "" {
				return v
			}
		}
	}
	return ""
}

func sqlShapeForKey(q string, postgres bool) string {
	return normalizeSQLForKey(q, postgres)
}

// normalizeSQLForKey canonicalizes a SQL statement into a deterministic call
// key without aborting on backslash escapes, inline comments/hints, or
// Postgres double-quoted identifiers:
//   - strips /* ... */ block comments (including MySQL /*+ ... */ / /*! ... */
//     hints), inline -- line comments, and (MySQL) # line comments outside quotes;
//   - collapses single-quoted literals (handling both ” and \' escapes),
//     Postgres $tag$...$tag$ literals, MySQL double-quoted literals, signed and
//     unsigned numeric literals, parameter placeholders ($1, ?), and standalone
//     TRUE/FALSE/NULL literals to '?';
//   - preserves Postgres double-quoted identifiers ("invoices" vs "audit_log")
//     and MySQL backtick identifiers verbatim, and uppercases unquoted SQL
//     keywords/identifiers consistently.
//
// Returns "" on empty input or unclosed quotes/block comments (fail-closed).
func isUnarySignAfterSQLKeyword(word string) bool {
	switch word {
	case "SELECT", "WHERE", "AND", "OR", "NOT", "BETWEEN", "THEN", "ELSE", "WHEN",
		"CASE", "IN", "VALUES", "SET", "LIMIT", "OFFSET", "HAVING", "RETURN",
		"DEFAULT", "LIKE", "ILIKE", "IS", "ON", "FROM", "ORDER", "BY", "GROUP",
		"AS", "INTO":
		return true
	}
	return false
}

func normalizeSQLForKey(q string, postgres bool) string {
	s := strings.TrimSpace(q)
	if s == "" {
		return ""
	}
	buf := make([]byte, 0, len(s))
	n := len(s)
	lastSpace := true
	prevTok := byte(0) // last non-space token class: 'w' word/ident, 'q' ?, 'p' punct
	lastWord := ""

	emitSpace := func() {
		if !lastSpace && len(buf) > 0 {
			buf = append(buf, ' ')
			lastSpace = true
		}
	}
	emitPlaceholder := func() {
		if prevTok == 'w' || prevTok == 'q' {
			emitSpace()
		}
		buf = append(buf, '?')
		lastSpace = false
		prevTok = 'q'
		lastWord = ""
	}

	isIdentStart := func(c byte) bool {
		return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c >= 0x80
	}
	isIdentCont := func(c byte) bool {
		return isIdentStart(c) || (c >= '0' && c <= '9') || c == '$'
	}
	isDigit := func(c byte) bool { return c >= '0' && c <= '9' }
	isHex := func(c byte) bool {
		return isDigit(c) || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
	}

	for i := 0; i < n; {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v' {
			emitSpace()
			i++
			continue
		}
		// Block comment /* ... */ (including MySQL hints /*+ ... */ and /*! ... */)
		if c == '/' && i+1 < n && s[i+1] == '*' {
			end := strings.Index(s[i+2:], "*/")
			if end < 0 {
				return ""
			}
			emitSpace()
			i += 2 + end + 2
			continue
		}
		// Line comment -- ...
		if c == '-' && i+1 < n && s[i+1] == '-' {
			emitSpace()
			nl := strings.IndexByte(s[i+2:], '\n')
			if nl < 0 {
				break
			}
			i += 2 + nl + 1
			continue
		}
		// MySQL # line comment
		if !postgres && c == '#' {
			emitSpace()
			nl := strings.IndexByte(s[i+1:], '\n')
			if nl < 0 {
				break
			}
			i += 1 + nl + 1
			continue
		}
		// Postgres E'...' / e'...' (escape string) or B'...' / X'...' / N'...' literal prefix
		allowBackslash := !postgres
		if (c == 'E' || c == 'e') && i+1 < n && s[i+1] == '\'' {
			allowBackslash = true
			i++
			c = '\''
		} else if (c == 'B' || c == 'b' || c == 'X' || c == 'x' || c == 'N' || c == 'n') && i+1 < n && s[i+1] == '\'' {
			i++
			c = '\''
		}
		// Single-quoted string literal (Postgres standard '...' treats \ literally unless E'...')
		if c == '\'' {
			j := i + 1
			closed := false
			for j < n {
				if allowBackslash && s[j] == '\\' && j+1 < n {
					j += 2
					continue
				}
				if s[j] == '\'' {
					if j+1 < n && s[j+1] == '\'' {
						j += 2
						continue
					}
					j++
					closed = true
					break
				}
				j++
			}
			if !closed {
				return ""
			}
			emitPlaceholder()
			i = j
			continue
		}
		// Double-quoted identifier (Postgres) or string literal (MySQL)
		if c == '"' {
			if postgres {
				j := i + 1
				closed := false
				for j < n {
					if s[j] == '"' {
						if j+1 < n && s[j+1] == '"' {
							j += 2
							continue
						}
						j++
						closed = true
						break
					}
					j++
				}
				if !closed {
					return ""
				}
				if prevTok == 'w' || prevTok == 'q' {
					emitSpace()
				}
				buf = append(buf, s[i:j]...)
				lastSpace = false
				prevTok = 'w'
				lastWord = ""
				i = j
				continue
			}
			j := i + 1
			closed := false
			for j < n {
				if s[j] == '\\' && j+1 < n {
					j += 2
					continue
				}
				if s[j] == '"' {
					if j+1 < n && s[j+1] == '"' {
						j += 2
						continue
					}
					j++
					closed = true
					break
				}
				j++
			}
			if !closed {
				return ""
			}
			emitPlaceholder()
			i = j
			continue
		}
		// Backtick identifier (MySQL)
		if c == '`' {
			j := i + 1
			closed := false
			for j < n {
				if s[j] == '`' {
					if j+1 < n && s[j+1] == '`' {
						j += 2
						continue
					}
					j++
					closed = true
					break
				}
				j++
			}
			if !closed {
				return ""
			}
			if prevTok == 'w' || prevTok == 'q' {
				emitSpace()
			}
			buf = append(buf, s[i:j]...)
			lastSpace = false
			prevTok = 'w'
			lastWord = ""
			i = j
			continue
		}
		// Postgres dollar-quoted string $tag$...$tag$ or positional parameter $1
		if c == '$' {
			if i+1 < n && isDigit(s[i+1]) {
				j := i + 1
				for j < n && isDigit(s[j]) {
					j++
				}
				emitPlaceholder()
				i = j
				continue
			}
			if postgres {
				j := i + 1
				for j < n && (isIdentStart(s[j]) || isDigit(s[j])) {
					j++
				}
				if j < n && s[j] == '$' {
					tag := s[i : j+1]
					end := strings.Index(s[j+1:], tag)
					if end < 0 {
						return ""
					}
					emitPlaceholder()
					i = j + 1 + end + len(tag)
					continue
				}
			}
		}
		// Placeholder ?
		if c == '?' {
			emitPlaceholder()
			i++
			continue
		}
		// Signed or unsigned numeric literal
		unaryAllowed := prevTok != 'q' && (prevTok != 'w' || isUnarySignAfterSQLKeyword(lastWord))
		if isDigit(c) || ((c == '-' || c == '+') && i+1 < n && isDigit(s[i+1]) && unaryAllowed) {
			j := i
			if c == '-' || c == '+' {
				j++
			}
			if j+1 < n && s[j] == '0' && (s[j+1] == 'x' || s[j+1] == 'X') {
				j += 2
				for j < n && isHex(s[j]) {
					j++
				}
			} else {
				for j < n && isDigit(s[j]) {
					j++
				}
				if j < n && s[j] == '.' && j+1 < n && isDigit(s[j+1]) {
					j++
					for j < n && isDigit(s[j]) {
						j++
					}
				}
				if j < n && (s[j] == 'e' || s[j] == 'E') {
					k := j + 1
					if k < n && (s[k] == '+' || s[k] == '-') {
						k++
					}
					if k < n && isDigit(s[k]) {
						j = k
						for j < n && isDigit(s[j]) {
							j++
						}
					}
				}
			}
			emitPlaceholder()
			i = j
			continue
		}
		// Unquoted keyword or identifier
		if isIdentStart(c) {
			j := i + 1
			for j < n && isIdentCont(s[j]) {
				j++
			}
			word := strings.ToUpper(s[i:j])
			if word == "TRUE" || word == "FALSE" || word == "NULL" {
				emitPlaceholder()
			} else {
				if prevTok == 'w' || prevTok == 'q' {
					emitSpace()
				}
				buf = append(buf, word...)
				lastSpace = false
				prevTok = 'w'
				lastWord = word
			}
			i = j
			continue
		}
		// Punctuation / operators
		if c == ';' {
			if strings.TrimSpace(s[i+1:]) == "" {
				break
			}
		}
		if c == ',' || c == ')' || c == '.' {
			if lastSpace && len(buf) > 0 && buf[len(buf)-1] == ' ' {
				buf = buf[:len(buf)-1]
			}
			buf = append(buf, c)
			if c == ',' {
				buf = append(buf, ' ')
				lastSpace = true
			} else {
				lastSpace = false
			}
			prevTok = 'p'
			lastWord = ""
			i++
			continue
		}
		if c == '(' {
			buf = append(buf, '(')
			lastSpace = true
			prevTok = 'p'
			lastWord = ""
			i++
			continue
		}
		buf = append(buf, c)
		lastSpace = false
		prevTok = 'p'
		lastWord = ""
		i++
	}
	out := strings.TrimSpace(string(buf))
	if out == "" || out == "…" || out == "..." {
		return ""
	}
	return out
}

func postgresCallKey(m *Mock) string {
	if m.Spec.PostgresV3 != nil {
		if m.Spec.PostgresV3.Query != nil {
			// Prefer SQLAstHash when present: it preserves double-quoted table
			// and column identifiers (Prisma, TypeORM, Hibernate, GORM) while
			// ignoring literals and SQL comments, with no truncation.
			if h := strings.TrimSpace(m.Spec.PostgresV3.Query.SQLAstHash); h != "" {
				return "postgres|ast:" + h
			}
			if q := strings.TrimSpace(m.Spec.PostgresV3.Query.SQLNormalized); q != "" {
				if s := sqlShapeForKey(q, true); s != "" {
					return "postgres|" + s
				}
			}
		}
		return ""
	}
	for _, req := range m.Spec.PostgresRequestsV2 {
		for _, pkt := range req.Packets {
			if q := extractPostgresPacketSQL(pkt.Message, pkt.Meta); q != "" {
				if s := sqlShapeForKey(q, true); s != "" {
					return "postgres|" + s
				}
			}
		}
	}
	if q := mysqlMetaSQL(nil, m.Spec.Metadata); q != "" {
		if s := sqlShapeForKey(q, true); s != "" {
			return "postgres|" + s
		}
	}
	return ""
}

func extractPostgresPacketSQL(msg interface{}, meta map[string]string) string {
	if q := mysqlMetaSQL(meta, nil); q != "" {
		return q
	}
	switch v := msg.(type) {
	case map[string]interface{}:
		for _, k := range []string{"query", "Query", "sql", "SQL", "string", "String"} {
			if s, ok := v[k].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	case string:
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func mongoRecordCallKey(m *Mock) string {
	for i := range m.Spec.MongoRequests {
		if cmd, coll := mongoCommandAndCollectionFromRequest(&m.Spec.MongoRequests[i]); cmd != "" {
			return formatMongoCallKey(cmd, coll)
		}
	}
	if m.Spec.Metadata != nil {
		if op := strings.TrimSpace(m.Spec.Metadata["operation"]); op != "" {
			if cmd, coll := mongoCommandAndCollectionFromOperation(op); cmd != "" {
				return formatMongoCallKey(cmd, coll)
			}
		}
	}
	return ""
}

func mongoQualifyCollection(db, coll string) string {
	db = strings.TrimSpace(db)
	coll = strings.TrimSpace(coll)
	if db != "" && coll != "" && !strings.Contains(coll, ".") {
		return db + "." + coll
	}
	return coll
}

func mongoIsCmdNS(ns string) bool {
	return ns == "$cmd" || strings.HasSuffix(ns, ".$cmd")
}

func formatMongoCallKey(cmd, coll string) string {
	cmd = strings.TrimSpace(cmd)
	coll = strings.TrimSpace(coll)
	if cmd == "" {
		return ""
	}
	// Preserve full <db>.<collection> whenever present so different databases
	// with the same collection name (db1.orders vs db2.orders) never collide.
	if coll != "" && strings.Contains(coll, ".") {
		dbPart, collPart, _ := strings.Cut(coll, ".")
		dbPart = strings.ToLower(strings.TrimSpace(dbPart))
		collShape := mongoNameShape(collPart)
		if dbPart == "" || collShape == "" {
			return ""
		}
		return "mongo|" + strings.ToLower(cmd) + " on " + dbPart + "." + collShape
	}
	raw := cmd
	if coll != "" {
		raw = cmd + " on " + coll
	}
	shaped := mongoShape(raw)
	if shaped == "" {
		return ""
	}
	return "mongo|" + shaped
}

func mongoCommandAndCollectionFromRequest(req *MongoRequest) (cmd, coll string) {
	if req == nil || req.Message == nil {
		return "", ""
	}
	var sections []string
	switch msg := req.Message.(type) {
	case *MongoOpMessage:
		if msg == nil || len(msg.Sections) == 0 {
			return "", ""
		}
		sections = msg.Sections
	case MongoOpMessage:
		if len(msg.Sections) == 0 {
			return "", ""
		}
		sections = msg.Sections
	case *MongoOpQuery:
		if msg == nil {
			return "", ""
		}
		if msg.FullCollectionName != "" && !mongoIsCmdNS(msg.FullCollectionName) {
			return "query", msg.FullCollectionName
		}
		return mongoCmdCollFromDoc(msg.Query)
	case MongoOpQuery:
		if msg.FullCollectionName != "" && !mongoIsCmdNS(msg.FullCollectionName) {
			return "query", msg.FullCollectionName
		}
		return mongoCmdCollFromDoc(msg.Query)
	case *MongoOpInsert:
		if msg == nil || msg.FullCollectionName == "" {
			return "", ""
		}
		return "insert", msg.FullCollectionName
	case MongoOpInsert:
		if msg.FullCollectionName == "" {
			return "", ""
		}
		return "insert", msg.FullCollectionName
	case *MongoOpUpdate:
		if msg == nil || msg.FullCollectionName == "" {
			return "", ""
		}
		return "update", msg.FullCollectionName
	case MongoOpUpdate:
		if msg.FullCollectionName == "" {
			return "", ""
		}
		return "update", msg.FullCollectionName
	case *MongoOpDelete:
		if msg == nil || msg.FullCollectionName == "" {
			return "", ""
		}
		return "delete", msg.FullCollectionName
	case MongoOpDelete:
		if msg.FullCollectionName == "" {
			return "", ""
		}
		return "delete", msg.FullCollectionName
	case *MongoOpGetMore:
		if msg == nil || msg.FullCollectionName == "" {
			return "", ""
		}
		return "getmore", msg.FullCollectionName
	case MongoOpGetMore:
		if msg.FullCollectionName == "" {
			return "", ""
		}
		return "getmore", msg.FullCollectionName
	default:
		return "", ""
	}
	if op, ok := parseMongoOpMsgSections(sections); ok && op.command != "" {
		return op.command, mongoQualifyCollection(op.db, op.collection)
	}
	for _, sec := range sections {
		trimmed := strings.TrimSpace(sec)
		if strings.HasPrefix(trimmed, mongoSectionIdentifierPrefix) {
			continue
		}
		if rawDoc, ok := extractMongoOpMsgSingleJSON(trimmed); ok {
			if op, ok := parseMongoCommandJSON(rawDoc); ok && op.command != "" {
				return op.command, mongoQualifyCollection(op.db, op.collection)
			}
			if c, col := mongoCmdCollFromDoc(rawDoc); c != "" {
				return c, col
			}
		}
		if c, col := mongoCmdCollFromDoc(trimmed); c != "" {
			return c, col
		}
	}
	return "", ""
}

// mongoCommandAndCollectionFromOperation extracts (command, collection) from
// modern short operation strings ("OP_MSG insert app.orders", "insert on orders")
// and legacy pre-14-Nov-2026 whole-message operation strings, including
// OpMsg.String() ("{ OpMsg flags: 0, sections: [{ SectionSingle msg: ... }] }"),
// WireOperation JSON ({"flag_bits":0,"sections":["{ SectionSingle msg: ... }"]}),
// and raw extended-JSON documents.
func mongoCommandAndCollectionFromOperation(op string) (cmd, coll string) {
	op = strings.TrimSpace(op)
	if op == "" {
		return "", ""
	}
	// WireOperation.String() JSON shape: {"flag_bits":0,"sections":["{ SectionSingle msg: ... }"]}.
	if strings.HasPrefix(op, "{") && strings.Contains(op, `"sections"`) {
		var wireOp struct {
			Sections []string `json:"sections"`
		}
		if json.Unmarshal([]byte(op), &wireOp) == nil && len(wireOp.Sections) > 0 {
			if parsed, ok := parseMongoOpMsgSections(wireOp.Sections); ok && parsed.command != "" {
				return parsed.command, mongoQualifyCollection(parsed.db, parsed.collection)
			}
			return "", ""
		}
	}
	// Legacy OpMsg.String() shape containing "{ SectionSingle msg: <doc> }".
	if idx := strings.Index(op, mongoSectionMsgPrefix); idx >= 0 {
		if rawDoc, ok := extractMongoOpMsgSingleJSON(op[idx:]); ok {
			if parsed, ok := parseMongoCommandJSON(rawDoc); ok && parsed.command != "" {
				return parsed.command, mongoQualifyCollection(parsed.db, parsed.collection)
			}
			if c, col := mongoCmdCollFromDoc(rawDoc); c != "" {
				return c, col
			}
		}
		return "", ""
	}
	// Legacy whole-message operation containing a raw JSON/extended-JSON document.
	if idx := strings.IndexByte(op, '{'); idx >= 0 {
		if c, col := mongoCmdCollFromDoc(op[idx:]); c != "" && c != "flag_bits" && c != "OpMsg" {
			return c, col
		}
	}
	f := strings.Fields(op)
	if len(f) == 0 {
		return "", ""
	}
	if isMongoWireOpCode(f[0]) && len(f) >= 2 {
		f = f[1:]
	}
	if len(f) == 0 || strings.HasPrefix(f[0], "{") || strings.HasPrefix(f[0], "[") {
		return "", ""
	}
	cmd = f[0]
	if len(f) >= 3 && f[1] == "on" && !strings.HasPrefix(f[2], "{") {
		return cmd, f[2]
	}
	if len(f) >= 2 && f[1] != "on" && f[1] != "filter" && !strings.HasPrefix(f[1], "{") && !strings.HasPrefix(f[1], "[") {
		return cmd, f[1]
	}
	return cmd, ""
}

// mongoCmdCollFromDoc extracts the first non-$ command field name and its
// string collection value (if any) from a raw BSON document, JSON object, or
// relaxed Mongo shell/extended-JSON object string.
func mongoCmdCollFromDoc(doc string) (cmd, coll string) {
	doc = strings.TrimSpace(doc)
	if doc == "" {
		return "", ""
	}
	// 1. Raw BSON document.
	if len(doc) >= 8 {
		size := binary.LittleEndian.Uint32([]byte(doc[:4]))
		if size <= math.MaxInt32 && uint64(len(doc)) == uint64(size) && doc[len(doc)-1] == 0 {
			raw := bson.Raw(doc)
			if raw.Validate() == nil {
				elems, err := raw.Elements()
				if err == nil {
					for _, el := range elems {
						k := el.Key()
						if k == "" || strings.HasPrefix(k, "$") {
							continue
						}
						if el.Value().Type == bson.TypeString {
							return k, el.Value().StringValue()
						}
						return k, ""
					}
				}
			}
		}
	}
	// 2. JSON or relaxed Mongo extended-JSON object: find the first non-$ key
	//    and, if its value is a string literal, extract it as the collection.
	if !strings.HasPrefix(doc, "{") {
		return "", ""
	}
	i := 1
	for i < len(doc) {
		for i < len(doc) && (doc[i] == ' ' || doc[i] == '\t' || doc[i] == '\r' || doc[i] == '\n' || doc[i] == ',') {
			i++
		}
		if i >= len(doc) || doc[i] == '}' {
			break
		}
		var key string
		if doc[i] == '"' {
			end := scanJSONStringEnd(doc, i)
			if end < 0 {
				break
			}
			var err error
			key, err = strconv.Unquote(doc[i : end+1])
			if err != nil {
				key = doc[i+1 : end]
			}
			i = end + 1
		} else {
			start := i
			for i < len(doc) && doc[i] != ':' && doc[i] != ' ' && doc[i] != '\t' && doc[i] != '}' {
				i++
			}
			key = strings.TrimSpace(doc[start:i])
		}
		for i < len(doc) && (doc[i] == ' ' || doc[i] == '\t' || doc[i] == '\r' || doc[i] == '\n') {
			i++
		}
		if i >= len(doc) || doc[i] != ':' {
			break
		}
		i++
		for i < len(doc) && (doc[i] == ' ' || doc[i] == '\t' || doc[i] == '\r' || doc[i] == '\n') {
			i++
		}
		if key != "" && !strings.HasPrefix(key, "$") {
			if i < len(doc) && doc[i] == '"' {
				end := scanJSONStringEnd(doc, i)
				if end > i {
					if val, err := strconv.Unquote(doc[i : end+1]); err == nil {
						return key, val
					}
					return key, doc[i+1 : end]
				}
			}
			return key, ""
		}
		// Skip value for $-prefixed keys ($db, $clusterTime, etc.).
		i = skipJSONValue(doc, i)
	}
	return "", ""
}

func scanJSONStringEnd(s string, openQuote int) int {
	for i := openQuote + 1; i < len(s); i++ {
		if s[i] == '\\' {
			i++
			continue
		}
		if s[i] == '"' {
			return i
		}
	}
	return -1
}

func skipJSONValue(s string, i int) int {
	if i >= len(s) {
		return len(s)
	}
	switch s[i] {
	case '"':
		if end := scanJSONStringEnd(s, i); end >= 0 {
			return end + 1
		}
		return len(s)
	case '{', '[':
		depth := 0
		for j := i; j < len(s); j++ {
			switch s[j] {
			case '"':
				if end := scanJSONStringEnd(s, j); end >= 0 {
					j = end
				} else {
					return len(s)
				}
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return j + 1
				}
			}
		}
		return len(s)
	default:
		for i < len(s) && s[i] != ',' && s[i] != '}' {
			i++
		}
		return i
	}
}

func redisCallKey(m *Mock) string {
	for _, p := range m.Spec.GenericRequests {
		for _, msg := range p.Message {
			raw := decodeOutputBinaryBytes(msg)
			if len(raw) == 0 {
				continue
			}
			if args := parseRESPCommand(raw); len(args) > 0 {
				cmd := strings.ToUpper(strings.TrimSpace(args[0]))
				if cmd == "" {
					continue
				}
				if len(args) >= 2 && strings.TrimSpace(args[1]) != "" {
					return "redis|" + cmd + " " + strings.TrimSpace(args[1])
				}
				return "redis|" + cmd
			}
		}
	}
	if m.Spec.Metadata != nil {
		cmd := strings.ToUpper(strings.TrimSpace(firstNonEmpty(m.Spec.Metadata["command"], m.Spec.Metadata["cmd"])))
		key := strings.TrimSpace(m.Spec.Metadata["key"])
		if cmd != "" {
			if key != "" {
				return "redis|" + cmd + " " + key
			}
			return "redis|" + cmd
		}
	}
	return ""
}

func decodeOutputBinaryBytes(msg OutputBinary) []byte {
	if msg.Data == "" {
		return nil
	}
	if strings.EqualFold(msg.Type, "binary") || strings.EqualFold(msg.Type, "base64") || strings.EqualFold(msg.Type, "b64") {
		b, err := base64.StdEncoding.DecodeString(msg.Data)
		if err != nil {
			return nil
		}
		return b
	}
	return []byte(msg.Data)
}

func isValidInlineRedisCmd(cmd string) bool {
	if len(cmd) < 2 || len(cmd) > 24 {
		return false
	}
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return false
		}
	}
	return true
}

func parseRESPCommand(raw []byte) []string {
	s := string(raw)
	if strings.HasPrefix(s, "*") {
		cmds := parseRESPCommands(s)
		if len(cmds) == 0 || len(cmds[0]) == 0 {
			return nil
		}
		if len(cmds[0]) > 2 {
			return cmds[0][:2]
		}
		return cmds[0]
	}
	// Inline Redis command fallback ("GET mykey\r\n"); fail closed on non-ASCII
	// or non-command tokens so arbitrary binary/base64 payloads never hash as commands.
	if nl := strings.IndexAny(s, "\r\n"); nl >= 0 {
		s = s[:nl]
	}
	fields := strings.Fields(s)
	if len(fields) == 0 || !isValidInlineRedisCmd(fields[0]) {
		return nil
	}
	if len(fields) > 2 {
		return fields[:2]
	}
	return fields
}

func kafkaCallKey(m *Mock) string {
	var op, topic string
	if m.Spec.Metadata != nil {
		op = strings.TrimSpace(firstNonEmpty(m.Spec.Metadata["kafka_api_name"], m.Spec.Metadata["operation"]))
		topic = strings.TrimSpace(firstNonEmpty(m.Spec.Metadata["topic"], m.Spec.Metadata["topics"], m.Spec.Metadata["kafka_topic"]))
		// Real Kafka mocks may pack "Produce order-events" into Metadata["operation"].
		if topic == "" {
			if parts := strings.Fields(strings.TrimSpace(m.Spec.Metadata["operation"])); len(parts) >= 2 {
				if op == "" || op == strings.TrimSpace(m.Spec.Metadata["operation"]) {
					op = parts[0]
				}
				topic = parts[1]
			}
		}
	}
	if op == "" || topic == "" {
		for _, p := range m.Spec.GenericRequests {
			for _, msg := range p.Message {
				raw := bytes.TrimSpace(decodeOutputBinaryBytes(msg))
				if len(raw) == 0 || raw[0] != '{' {
					continue
				}
				var frame struct {
					APIKeyName string `json:"apiKeyName"`
					Body       struct {
						Topic  string `json:"topic"`
						Topics []struct {
							Topic string `json:"topic"`
							Name  string `json:"name"`
						} `json:"topics"`
					} `json:"body"`
				}
				if json.Unmarshal(raw, &frame) != nil {
					continue
				}
				if op == "" && strings.TrimSpace(frame.APIKeyName) != "" {
					op = strings.TrimSpace(frame.APIKeyName)
				}
				if topic == "" {
					if strings.TrimSpace(frame.Body.Topic) != "" {
						topic = strings.TrimSpace(frame.Body.Topic)
					} else if len(frame.Body.Topics) > 0 {
						topic = strings.TrimSpace(firstNonEmpty(frame.Body.Topics[0].Topic, frame.Body.Topics[0].Name))
					}
				}
				if op != "" && topic != "" {
					break
				}
			}
			if op != "" && topic != "" {
				break
			}
		}
	}
	if op == "" || topic == "" {
		return ""
	}
	return "kafka|" + strings.ToLower(op) + "|" + topic
}

func pulsarCallKey(m *Mock) string {
	var op, topic string
	if m.Spec.Metadata != nil {
		op = strings.TrimSpace(firstNonEmpty(m.Spec.Metadata["commandType"], m.Spec.Metadata["operation"]))
		topic = strings.TrimSpace(m.Spec.Metadata["topic"])
		if topic == "" {
			for _, raw := range []string{op, strings.TrimSpace(m.Spec.Metadata["operation"])} {
				if parts := strings.Fields(raw); len(parts) >= 2 {
					if op == "" {
						op = parts[0]
					}
					topic = parts[1]
					break
				}
			}
		}
		if parts := strings.Fields(op); len(parts) >= 2 {
			op = parts[0]
		}
	}
	if op == "" || topic == "" {
		for _, p := range m.Spec.GenericRequests {
			for _, msg := range p.Message {
				raw := bytes.TrimSpace(decodeOutputBinaryBytes(msg))
				if len(raw) == 0 || raw[0] != '{' {
					continue
				}
				var frame struct {
					CommandType string `json:"commandType"`
					Topic       string `json:"topic"`
					Body        struct {
						Topic string `json:"topic"`
					} `json:"body"`
				}
				if json.Unmarshal(raw, &frame) != nil {
					continue
				}
				if op == "" && strings.TrimSpace(frame.CommandType) != "" {
					op = strings.TrimSpace(frame.CommandType)
				}
				if topic == "" {
					topic = strings.TrimSpace(firstNonEmpty(frame.Topic, frame.Body.Topic))
				}
				if op != "" && topic != "" {
					break
				}
			}
			if op != "" && topic != "" {
				break
			}
		}
	}
	if op == "" || topic == "" {
		return ""
	}
	return "pulsar|" + strings.ToLower(op) + "|" + topic
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
