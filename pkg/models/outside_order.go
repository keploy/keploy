package models

import (
	"encoding/json"
	"net/url"
	"strconv"
	"strings"

	"go.keploy.io/server/v3/pkg/models/mysql"
)

// OutsideCallClass classifies a start-up or worker recording for in-test
// reuse and spending rules.
type OutsideCallClass uint8

const (
	// OutsideCallUnknown means the store cannot tell whether the recording is
	// a read or a write (for example generic, unregistered gRPC, or an HTTP
	// POST search). Its last recording answers again with one notice and is
	// never refused.
	OutsideCallUnknown OutsideCallClass = iota
	// OutsideCallRead is a known read-only call. It answers again inside tests
	// without being spent and without a notice.
	OutsideCallRead
	// OutsideCallWrite is a known write or mutating call. Each equal recording
	// answers at most once per test (N recordings give at most N answers in one
	// test, and the next equal write is refused).
	OutsideCallWrite
	// OutsideCallCursor is a cursor continuation call (such as MongoDB getMore
	// or SQL FETCH). It is never refused inside a test and orders used
	// recordings oldest-last-used first so multi-page cursor chains drain
	// completely in recorded page order on every replay.
	OutsideCallCursor
)

// VisitOutsideOrder visits indices in [0, n) in the shared start-up/worker
// order inside a test window:
//
//  1. Recordings unused in the run first, in recorded order (0..n-1).
//  2. Once all unused recordings have been visited:
//     - For reads and unknown calls (!isWrite): visit the last recording (n-1)
//     so it repeats; never walk in falling order.
//     - For writes (isWrite): when startAtLastOnWrap is true (HTTP cursor
//     path), begin with the last recording (n-1) and continue in recorded
//     order (0..n-2); otherwise (list-ordered kinds) begin with the first
//     recording (0) and continue in recorded order (0..n-1). Never walk in
//     falling order.
//
// Visiting stops as soon as visit returns true.
func VisitOutsideOrder(n int, used func(i int) bool, isWrite, startAtLastOnWrap bool, visit func(i int) bool) {
	if n <= 0 || visit == nil {
		return
	}
	isUsed := func(i int) bool {
		return used != nil && used(i)
	}
	for i := 0; i < n; i++ {
		if !isUsed(i) {
			if visit(i) {
				return
			}
		}
	}
	if !isWrite {
		if isUsed(n - 1) {
			visit(n - 1)
		}
		return
	}
	if startAtLastOnWrap {
		if isUsed(n - 1) {
			if visit(n - 1) {
				return
			}
		}
		for i := 0; i < n-1; i++ {
			if isUsed(i) {
				if visit(i) {
					return
				}
			}
		}
		return
	}
	for i := 0; i < n; i++ {
		if isUsed(i) {
			if visit(i) {
				return
			}
		}
	}
}

// ClassifyOutsideCall reports whether a start-up or worker recording mk is a
// known read, a known write, or unknown (neither known read nor known write).
func ClassifyOutsideCall(mk *Mock) OutsideCallClass {
	if mk == nil || IsMessageDelivery(mk) {
		return OutsideCallWrite
	}
	if _, isWrite := WriteKindOf(mk); isWrite {
		return OutsideCallWrite
	}
	if isOutsideCursorCall(mk) {
		return OutsideCallCursor
	}
	if IsCuratedReadOnlyMock(mk) || ReadKindOf(mk) {
		return OutsideCallRead
	}
	switch mk.Kind {
	case HTTP:
		if mk.Spec.HTTPReq == nil {
			return OutsideCallUnknown
		}
		return classifyHTTPMethodURLBody(string(mk.Spec.HTTPReq.Method), mk.Spec.HTTPReq.URL, mk.Spec.HTTPReq.Body, mk.Spec.HTTPReq.Header, HTTPStoreReads(mk.Spec.HTTPReq))
	case HTTP2:
		if mk.Spec.HTTP2Req == nil {
			return OutsideCallUnknown
		}
		return classifyHTTPMethodURLBody(string(mk.Spec.HTTP2Req.Method), mk.Spec.HTTP2Req.URL, mk.Spec.HTTP2Req.Body, mk.Spec.HTTP2Req.Headers, false)
	case PostgresV3:
		return classifyPostgresV3Outside(mk)
	case MySQL:
		if _, ok := ReadThroughRequestKey(mk); ok {
			return OutsideCallRead
		}
		return classifyMySQLOutside(mk)
	case Mongo:
		if _, ok := ReadThroughRequestKey(mk); ok {
			return OutsideCallRead
		}
		return classifyMongoOutside(mk)
	case KAFKA:
		return classifyKafkaOutside(mk)
	case GRPC_EXPORT:
		return classifyGRPCOutside(mk)
	default:
		return OutsideCallUnknown
	}
}

func classifyGRPCOutside(mk *Mock) OutsideCallClass {
	if mk == nil || mk.Spec.GRPCReq == nil || mk.Spec.GRPCReq.Headers.PseudoHeaders == nil {
		return OutsideCallUnknown
	}
	if isRPCWriteMethodPath(mk.Spec.GRPCReq.Headers.PseudoHeaders[":path"]) {
		return OutsideCallWrite
	}
	return OutsideCallUnknown
}

func classifyHTTPMethodURLBody(method, rawURL, body string, headers map[string]string, storeRead bool) OutsideCallClass {
	m := strings.ToUpper(strings.TrimSpace(method))
	switch m {
	case "GET", "HEAD", "OPTIONS":
		return OutsideCallRead
	case "PUT", "DELETE", "PATCH":
		return OutsideCallWrite
	}
	if storeRead {
		return OutsideCallRead
	}
	if m == "POST" {
		if cls, ok := classifyHTTPPostActionHeader(rawURL, body, headers); ok {
			return cls
		}
		switch classifyGraphQLBody(body) {
		case gqlClassQuery:
			return OutsideCallRead
		case gqlClassWrite:
			return OutsideCallWrite
		case gqlClassUnknown:
			return OutsideCallUnknown
		}
		if isRPCWriteMethodPath(rawURL) {
			return OutsideCallWrite
		}
		if cls, ok := classifyHTTPPostSQL(rawURL, body); ok {
			return cls
		}
		return OutsideCallUnknown
	}
	return OutsideCallUnknown
}

func classifyHTTPPostActionHeader(rawURL, body string, headers map[string]string) (OutsideCallClass, bool) {
	var op string
	for k, v := range headers {
		if strings.EqualFold(k, "X-Amz-Target") {
			s := strings.TrimSpace(v)
			if dot := strings.LastIndexByte(s, '.'); dot >= 0 {
				s = s[dot+1:]
			}
			if s != "" {
				op = s
				break
			}
		}
	}
	if op == "" {
		if idx := strings.IndexByte(rawURL, '?'); idx >= 0 {
			if vals, err := url.ParseQuery(rawURL[idx+1:]); err == nil {
				op = strings.TrimSpace(vals.Get("Action"))
			}
		}
	}
	if op == "" && strings.Contains(body, "Action=") {
		if vals, err := url.ParseQuery(strings.TrimSpace(body)); err == nil {
			op = strings.TrimSpace(vals.Get("Action"))
		}
	}
	if op == "" {
		return OutsideCallUnknown, false
	}
	if isReadActionVerb(op) {
		return OutsideCallRead, true
	}
	if isWriteActionVerb(op) {
		return OutsideCallWrite, true
	}
	return OutsideCallUnknown, true
}

func isReadActionVerb(op string) bool {
	if op == "" {
		return false
	}
	for _, prefix := range []string{"Get", "List", "Describe", "Decrypt", "BatchGet", "Lookup", "AdminGet", "AdminList", "TransactGet"} {
		if strings.HasPrefix(op, prefix) {
			return true
		}
	}
	return op == "Query" || op == "Scan"
}

func isWriteActionVerb(op string) bool {
	if op == "" {
		return false
	}
	for _, prefix := range []string{
		"Put", "Create", "Update", "Delete", "Remove", "Send", "Publish", "Write",
		"Stop", "Terminate", "Cancel", "Abort", "Set", "Modify",
		"Add", "Attach", "Detach", "Associate", "Disassociate", "Register", "Deregister",
		"Tag", "Untag", "Enable", "Disable", "Reset", "Revoke", "Rotate", "Schedule",
		"Import", "Export", "Copy", "Restore", "Reboot",
		"BatchWrite", "TransactWrite", "AdminCreate", "AdminDelete", "AdminUpdate",
		"AdminSet", "AdminAdd", "AdminRemove", "AdminReset", "AdminDisable", "AdminEnable",
		"AdminConfirm", "Change", "Insert", "Upsert", "Replace",
		"Drop", "Purge", "Commit", "Rollback",
	} {
		if strings.HasPrefix(op, prefix) {
			return true
		}
	}
	return false
}

func classifyHTTPPostSQL(rawURL, body string) (OutsideCallClass, bool) {
	if idx := strings.IndexByte(rawURL, '?'); idx >= 0 {
		if vals, err := url.ParseQuery(rawURL[idx+1:]); err == nil {
			if q := strings.TrimSpace(vals.Get("query")); q != "" && looksLikeSQLStatement(q) {
				return classifySQLOutside(q), true
			}
		}
	}
	s := strings.TrimSpace(body)
	if looksLikeSQLStatement(s) {
		return classifySQLOutside(s), true
	}
	return OutsideCallUnknown, false
}

func looksLikeSQLStatement(s string) bool {
	if s == "" || s[0] == '{' || s[0] == '[' || s[0] == '<' {
		return false
	}
	clean, ok := normalizeSQLForReadCheck(s)
	if !ok || clean == "" {
		return false
	}
	first := clean
	if sp := strings.IndexAny(first, " \t\r\n("); sp >= 0 {
		first = first[:sp]
	}
	switch strings.ToUpper(first) {
	case "SELECT", "WITH", "SHOW", "DESCRIBE", "DESC", "EXPLAIN", "FETCH", "MOVE",
		"INSERT", "UPDATE", "DELETE", "REPLACE", "CREATE", "ALTER", "DROP",
		"TRUNCATE", "MERGE", "LOAD", "RENAME", "COPY", "GRANT", "REVOKE", "CALL", "DO":
		return true
	}
	return false
}

// isRPCWriteMethodPath reports whether the last path segment of an HTTP RPC
// or gRPC path names a known write method starting with Create, Update,
// Delete, Insert, Send, Publish, or Charge (exact or CamelCase/delimited).
func isRPCWriteMethodPath(rawURL string) bool {
	if rawURL == "" {
		return false
	}
	path := rawURL
	if u, err := url.Parse(rawURL); err == nil && u.Path != "" {
		path = u.Path
	} else if idx := strings.IndexByte(path, '?'); idx >= 0 {
		path = path[:idx]
	}
	path = strings.TrimRight(path, "/")
	slash := strings.LastIndexByte(path, '/')
	if slash < 0 || slash+1 >= len(path) {
		return false
	}
	last := path[slash+1:]
	for _, prefix := range []string{"Create", "Update", "Delete", "Insert", "Send", "Publish", "Charge"} {
		if !strings.HasPrefix(last, prefix) {
			continue
		}
		if len(last) == len(prefix) {
			return true
		}
		next := last[len(prefix)]
		if (next >= 'A' && next <= 'Z') || (next >= '0' && next <= '9') || next == '_' {
			return true
		}
	}
	return false
}

func isOutsideCursorCall(mk *Mock) bool {
	switch mk.Kind {
	case Mongo:
		return classifyMongoOutside(mk) == OutsideCallCursor
	case PostgresV3:
		return classifyPostgresV3Outside(mk) == OutsideCallCursor
	case MySQL:
		return classifyMySQLOutside(mk) == OutsideCallCursor
	default:
		return false
	}
}

// MayBeOutsideCursor is a zero-allocation pre-check for OutsideCallCursor:
// it returns false whenever mk cannot classify as OutsideCallCursor, letting
// hot ordering passes skip JSON/SQL parsing on non-cursor recordings.
func MayBeOutsideCursor(mk *Mock) bool {
	if mk == nil {
		return false
	}
	switch mk.Kind {
	case Mongo:
		if len(mk.Spec.MongoRequests) != 1 {
			return false
		}
		var sections []string
		switch v := mk.Spec.MongoRequests[0].Message.(type) {
		case *MongoOpMessage:
			if v != nil {
				sections = v.Sections
			}
		case MongoOpMessage:
			sections = v.Sections
		default:
			return false
		}
		for _, sec := range sections {
			if strings.Contains(sec, "getMore") || strings.Contains(sec, "getmore") || strings.Contains(sec, `\u`) {
				return true
			}
		}
		return false
	case HTTP:
		if mk.Spec.HTTPReq == nil {
			return false
		}
		return mayBeHTTPPostCursor(string(mk.Spec.HTTPReq.Method), mk.Spec.HTTPReq.URL, mk.Spec.HTTPReq.Body)
	case HTTP2:
		if mk.Spec.HTTP2Req == nil {
			return false
		}
		return mayBeHTTPPostCursor(string(mk.Spec.HTTP2Req.Method), mk.Spec.HTTP2Req.URL, mk.Spec.HTTP2Req.Body)
	case PostgresV3:
		if mk.Spec.PostgresV3 == nil || mk.Spec.PostgresV3.Type != PostgresV3TypeQuery || mk.Spec.PostgresV3.Query == nil {
			return false
		}
		q := mk.Spec.PostgresV3.Query
		if q.Response != nil && strings.EqualFold(strings.TrimSpace(q.Response.CommandComplete), "PORTAL_SUSPENDED") {
			return true
		}
		return containsASCIIFold(q.SQLNormalized, "fetch") || containsASCIIFold(q.SQLNormalized, "move")
	case MySQL:
		if len(mk.Spec.MySQLRequests) != 1 {
			return false
		}
		var query string
		switch qp := mk.Spec.MySQLRequests[0].Message.(type) {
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
		return containsASCIIFold(query, "fetch") || containsASCIIFold(query, "move")
	default:
		return false
	}
}

func mayBeHTTPPostCursor(method, rawURL, body string) bool {
	if !strings.EqualFold(strings.TrimSpace(method), "POST") {
		return false
	}
	if containsASCIIFold(body, "fetch") || containsASCIIFold(rawURL, "fetch") ||
		containsASCIIFold(body, "move") || containsASCIIFold(rawURL, "move") {
		return true
	}
	if q := strings.IndexByte(rawURL, '?'); q >= 0 && strings.IndexByte(rawURL[q+1:], '%') >= 0 {
		return true
	}
	return false
}

func containsASCIIFold(s, lowerNeedle string) bool {
	n := len(lowerNeedle)
	if n == 0 || len(s) < n {
		return false
	}
	first := lowerNeedle[0]
	for i := 0; i <= len(s)-n; i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != first {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			b := s[i+j]
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if b != lowerNeedle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func hasJSONIntField(data, key string, want int) bool {
	prefix := `"` + key + `":`
	wantStr := strconv.Itoa(want)
	for off := 0; off < len(data); {
		idx := strings.Index(data[off:], prefix)
		if idx < 0 {
			return false
		}
		p := off + idx + len(prefix)
		for p < len(data) && (data[p] == ' ' || data[p] == '\t') {
			p++
		}
		if strings.HasPrefix(data[p:], wantStr) {
			end := p + len(wantStr)
			if end == len(data) || data[end] < '0' || data[end] > '9' {
				return true
			}
		}
		off = p
	}
	return false
}

func classifyKafkaOutside(mk *Mock) OutsideCallClass {
	for _, req := range mk.Spec.GenericRequests {
		for _, msg := range req.Message {
			data := msg.Data
			if hasJSONIntField(data, "apiKey", 0) || hasJSONIntField(data, "apiKey", 8) {
				return OutsideCallWrite
			}
		}
	}
	return OutsideCallUnknown
}

func classifyPostgresV3Outside(mk *Mock) OutsideCallClass {
	if mk.Spec.PostgresV3 == nil || mk.Spec.PostgresV3.Type != PostgresV3TypeQuery || mk.Spec.PostgresV3.Query == nil {
		return OutsideCallUnknown
	}
	q := mk.Spec.PostgresV3.Query
	if q.Response != nil && strings.EqualFold(strings.TrimSpace(q.Response.CommandComplete), "PORTAL_SUSPENDED") {
		return OutsideCallCursor
	}
	if classifySQLOutside(q.SQLNormalized) == OutsideCallCursor {
		return OutsideCallCursor
	}
	switch strings.ToLower(strings.TrimSpace(q.Class)) {
	case "read", "catalog", "validation":
		return OutsideCallRead
	case "write", "ddl":
		return OutsideCallWrite
	case "tx", "session", "lock", "listen":
		return OutsideCallUnknown
	}
	return classifySQLOutside(q.SQLNormalized)
}

func classifyMySQLOutside(mk *Mock) OutsideCallClass {
	if len(mk.Spec.MySQLRequests) != 1 {
		return OutsideCallUnknown
	}
	var query string
	switch qp := mk.Spec.MySQLRequests[0].Message.(type) {
	case *mysql.QueryPacket:
		if qp == nil {
			return OutsideCallUnknown
		}
		query = qp.Query
	case mysql.QueryPacket:
		query = qp.Query
	case *mysql.StmtExecutePacket:
		if qp == nil {
			return OutsideCallUnknown
		}
		query = mk.Spec.MySQLRequests[0].StoredQuery()
	case mysql.StmtExecutePacket:
		query = mk.Spec.MySQLRequests[0].StoredQuery()
	default:
		return OutsideCallUnknown
	}
	return classifySQLOutside(query)
}

func stripSQLQuotesForOutside(sql string) string {
	var b strings.Builder
	b.Grow(len(sql))
	inSingle, inDouble, inBacktick := false, false, false
	for i := 0; i < len(sql); {
		ch := sql[i]
		if inSingle {
			if ch == '\\' && i+1 < len(sql) {
				i += 2
				continue
			}
			if ch == '\'' {
				if i+1 < len(sql) && sql[i+1] == '\'' {
					i += 2
					continue
				}
				inSingle = false
			}
			i++
			continue
		}
		if inDouble {
			if ch == '\\' && i+1 < len(sql) {
				i += 2
				continue
			}
			if ch == '"' {
				if i+1 < len(sql) && sql[i+1] == '"' {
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
				if i+1 < len(sql) && sql[i+1] == '`' {
					i += 2
					continue
				}
				inBacktick = false
			}
			i++
			continue
		}
		switch ch {
		case '\'':
			inSingle = true
			b.WriteByte(' ')
		case '"':
			inDouble = true
			b.WriteByte(' ')
		case '`':
			inBacktick = true
			b.WriteByte(' ')
		default:
			b.WriteByte(ch)
		}
		i++
	}
	return b.String()
}

func classifySQLOutside(query string) OutsideCallClass {
	if strings.TrimSpace(query) == "" {
		return OutsideCallUnknown
	}
	if isReadOnlySQLSelect(query) {
		return OutsideCallRead
	}
	clean, ok := normalizeSQLForReadCheck(query)
	if !ok || clean == "" {
		return OutsideCallUnknown
	}
	first := clean
	if sp := strings.IndexAny(first, " \t\r\n("); sp >= 0 {
		first = first[:sp]
	}
	switch strings.ToUpper(first) {
	case "FETCH", "MOVE":
		return OutsideCallCursor
	case "INSERT", "UPDATE", "DELETE", "REPLACE", "CREATE", "ALTER", "DROP", "TRUNCATE", "MERGE", "LOAD", "RENAME", "COPY", "GRANT", "REVOKE":
		return OutsideCallWrite
	case "WITH":
		unquoted := stripSQLQuotesForOutside(clean)
		padded := " " + strings.NewReplacer("(", " ", ")", " ").Replace(strings.ToUpper(unquoted)) + " "
		// Locking clauses (FOR UPDATE / FOR NO KEY UPDATE) are never writes:
		// a CTE poll such as WITH pending AS (SELECT ... FOR UPDATE SKIP LOCKED)
		// SELECT * FROM pending stays OutsideCallUnknown.
		padded = strings.ReplaceAll(padded, " FOR UPDATE ", " ")
		padded = strings.ReplaceAll(padded, " FOR NO KEY UPDATE ", " ")
		for _, kw := range []string{" INSERT ", " UPDATE ", " DELETE ", " MERGE "} {
			if strings.Contains(padded, kw) {
				return OutsideCallWrite
			}
		}
		return OutsideCallUnknown
	default:
		return OutsideCallUnknown
	}
}

func classifyMongoOutside(mk *Mock) OutsideCallClass {
	if len(mk.Spec.MongoRequests) != 1 {
		return OutsideCallUnknown
	}
	msg := mk.Spec.MongoRequests[0].Message
	var sections []string
	switch v := msg.(type) {
	case *MongoOpMessage:
		if v != nil {
			sections = v.Sections
		}
	case MongoOpMessage:
		sections = v.Sections
	default:
		return OutsideCallUnknown
	}
	for _, sec := range sections {
		cmd := mongoFirstCommandKey(sec)
		if cmd == "" {
			continue
		}
		switch cmd {
		case "getMore", "getmore":
			return OutsideCallCursor
		case "insert", "update", "delete", "findAndModify", "findandmodify", "bulkWrite",
			"create", "drop", "createIndexes", "dropIndexes", "renameCollection", "collMod":
			return OutsideCallWrite
		}
	}
	return OutsideCallUnknown
}

func mongoFirstCommandKey(section string) string {
	s := strings.TrimSpace(section)
	if strings.HasPrefix(s, "{ SectionSequence") {
		return "insert"
	}
	rawDoc, ok := extractMongoOpMsgSingleJSON(s)
	if !ok {
		return ""
	}
	obj, ok := parseOrderedJSONObject(rawDoc)
	if !ok || len(obj.fields) == 0 {
		return ""
	}
	return obj.fields[0].key
}

type gqlBodyClass uint8

const (
	gqlClassNone gqlBodyClass = iota
	gqlClassQuery
	gqlClassWrite
	gqlClassUnknown
)

// IsGraphQLReadBody reports whether an HTTP POST body is a GraphQL query
// document (single query or batched array of queries, with no mutation,
// subscription, persisted query, or unrecognized operation).
func IsGraphQLReadBody(body string) bool {
	return classifyGraphQLBody(body) == gqlClassQuery
}

func classifyGraphQLBody(body string) gqlBodyClass {
	trimmed := strings.TrimSpace(body)
	if len(trimmed) < 2 {
		return gqlClassNone
	}
	if trimmed[0] == '[' {
		var batch []json.RawMessage
		if err := json.Unmarshal([]byte(trimmed), &batch); err != nil || len(batch) == 0 {
			return gqlClassNone
		}
		allQuery := true
		sawGQL := false
		for _, item := range batch {
			switch classifySingleGraphQLObject(string(item)) {
			case gqlClassWrite:
				return gqlClassWrite
			case gqlClassQuery:
				sawGQL = true
			case gqlClassUnknown:
				sawGQL = true
				allQuery = false
			default:
				return gqlClassNone
			}
		}
		if !sawGQL {
			return gqlClassNone
		}
		if allQuery {
			return gqlClassQuery
		}
		return gqlClassUnknown
	}
	return classifySingleGraphQLObject(trimmed)
}

func classifySingleGraphQLObject(trimmed string) gqlBodyClass {
	trimmed = strings.TrimSpace(trimmed)
	if len(trimmed) < 10 || trimmed[0] != '{' {
		return gqlClassNone
	}
	hasQuery := strings.Contains(trimmed, `"query"`)
	hasPersisted := strings.Contains(trimmed, `"persistedQuery"`)
	if !hasQuery && !hasPersisted {
		return gqlClassNone
	}
	var payload struct {
		Query         string `json:"query"`
		OperationName string `json:"operationName"`
		Extensions    struct {
			PersistedQuery json.RawMessage `json:"persistedQuery"`
		} `json:"extensions"`
	}
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
		return gqlClassNone
	}
	if strings.TrimSpace(payload.Query) == "" {
		if len(payload.Extensions.PersistedQuery) > 0 {
			return gqlClassUnknown
		}
		return gqlClassNone
	}
	cls := classifyGraphQLDocument(payload.Query, strings.TrimSpace(payload.OperationName))
	if cls == gqlClassNone {
		// The payload carried a GraphQL "query" document whose operation type
		// could not be proved (e.g. mixed operations without operationName or
		// unrecognized syntax). Treat as unknown rather than refusing.
		return gqlClassUnknown
	}
	return cls
}

func classifyGraphQLDocument(q, opName string) gqlBodyClass {
	i, n := 0, len(q)
	skipIgnored := func() {
		for i < n {
			c := q[i]
			if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ',' {
				i++
				continue
			}
			if c == '#' {
				for i < n && q[i] != '\n' && q[i] != '\r' {
					i++
				}
				continue
			}
			break
		}
	}
	skipString := func() bool {
		if i+2 < n && q[i] == '"' && q[i+1] == '"' && q[i+2] == '"' {
			i += 3
			for i+2 < n {
				if q[i] == '\\' && i+3 < n && q[i+1] == '"' && q[i+2] == '"' && q[i+3] == '"' {
					i += 4
					continue
				}
				if q[i] == '"' && q[i+1] == '"' && q[i+2] == '"' {
					i += 3
					return true
				}
				i++
			}
			return false
		}
		i++
		for i < n {
			if q[i] == '\\' {
				i += 2
				continue
			}
			if q[i] == '"' {
				i++
				return true
			}
			i++
		}
		return false
	}
	skipBalanced := func(open, closeCh byte) bool {
		if i >= n || q[i] != open {
			return false
		}
		depth := 0
		for i < n {
			switch q[i] {
			case '#':
				for i < n && q[i] != '\n' && q[i] != '\r' {
					i++
				}
			case '"':
				if !skipString() {
					return false
				}
			case open:
				depth++
				i++
			case closeCh:
				depth--
				i++
				if depth == 0 {
					return true
				}
			default:
				i++
			}
		}
		return false
	}
	readIdent := func() string {
		start := i
		for i < n {
			c := q[i]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
				i++
				continue
			}
			break
		}
		return q[start:i]
	}

	var sawQuery, sawNonRead, matchedQuery, matchedNonRead bool
	for {
		skipIgnored()
		if i >= n {
			break
		}
		if q[i] == '{' {
			if opName != "" {
				return gqlClassNone
			}
			if !skipBalanced('{', '}') {
				return gqlClassNone
			}
			sawQuery = true
			continue
		}
		kw := readIdent()
		switch kw {
		case "fragment":
			for i < n && q[i] != '{' {
				skipIgnored()
				if i < n && q[i] == '"' {
					if !skipString() {
						return gqlClassNone
					}
				} else if i < n && q[i] != '{' {
					i++
				}
			}
			if !skipBalanced('{', '}') {
				return gqlClassNone
			}
		case "query", "mutation", "subscription":
			skipIgnored()
			name := ""
			if i < n && q[i] != '(' && q[i] != '{' && q[i] != '@' {
				name = readIdent()
			}
			for i < n && q[i] != '{' {
				skipIgnored()
				if i >= n {
					return gqlClassNone
				}
				switch q[i] {
				case '(':
					if !skipBalanced('(', ')') {
						return gqlClassNone
					}
				case '"':
					if !skipString() {
						return gqlClassNone
					}
				case '{':
				default:
					i++
				}
			}
			if !skipBalanced('{', '}') {
				return gqlClassNone
			}
			isQuery := kw == "query"
			if isQuery {
				sawQuery = true
				if opName != "" && name == opName {
					matchedQuery = true
				}
			} else {
				sawNonRead = true
				if opName != "" && name == opName {
					matchedNonRead = true
				}
			}
		default:
			return gqlClassNone
		}
	}
	if opName != "" {
		if matchedQuery && !matchedNonRead {
			return gqlClassQuery
		}
		if matchedNonRead && !matchedQuery {
			return gqlClassWrite
		}
		return gqlClassUnknown
	}
	if sawQuery && !sawNonRead {
		return gqlClassQuery
	}
	if sawNonRead && !sawQuery {
		return gqlClassWrite
	}
	return gqlClassUnknown
}
