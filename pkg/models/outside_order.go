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
	default:
		return OutsideCallUnknown
	}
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
		if isHTTPPostReadHeaderOrAction(rawURL, body, headers) {
			return OutsideCallRead
		}
		switch classifyGraphQLBody(body) {
		case gqlClassQuery:
			return OutsideCallRead
		case gqlClassWrite:
			return OutsideCallWrite
		case gqlClassUnknown:
			return OutsideCallUnknown
		}
		if isHTTPPostReadMethodPath(rawURL) {
			return OutsideCallRead
		}
		if isHTTPPostUnknownURL(rawURL) {
			return OutsideCallUnknown
		}
		return OutsideCallWrite
	}
	return OutsideCallUnknown
}

func isHTTPPostReadHeaderOrAction(rawURL, body string, headers map[string]string) bool {
	for k, v := range headers {
		if strings.EqualFold(k, "X-Amz-Target") {
			op := strings.TrimSpace(v)
			if dot := strings.LastIndexByte(op, '.'); dot >= 0 {
				op = op[dot+1:]
			}
			if isReadActionVerb(op) {
				return true
			}
		}
	}
	if idx := strings.IndexByte(rawURL, '?'); idx >= 0 {
		if vals, err := url.ParseQuery(rawURL[idx+1:]); err == nil {
			if isReadActionVerb(vals.Get("Action")) {
				return true
			}
		}
	}
	if strings.Contains(body, "Action=") {
		if vals, err := url.ParseQuery(strings.TrimSpace(body)); err == nil {
			if isReadActionVerb(vals.Get("Action")) {
				return true
			}
		}
	}
	return false
}

func isReadActionVerb(op string) bool {
	if op == "" {
		return false
	}
	for _, prefix := range []string{"Get", "List", "Describe", "Decrypt", "BatchGet", "Lookup"} {
		if strings.HasPrefix(op, prefix) {
			return true
		}
	}
	return op == "Query" || op == "Scan"
}

func isHTTPPostReadMethodPath(rawURL string) bool {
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
	// Connect/Twirp read-only RPC method names (e.g. /pkg.Svc/GetUser,
	// /twirp/pkg.Svc/ListItems): require camelCase upper after Get/List so
	// unrelated lowercase words do not match.
	for _, prefix := range []string{"Get", "List"} {
		if len(last) > len(prefix) && strings.HasPrefix(last, prefix) {
			next := last[len(prefix)]
			if next >= 'A' && next <= 'Z' {
				return true
			}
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

func isHTTPPostUnknownURL(rawURL string) bool {
	if rawURL == "" {
		return false
	}
	path := rawURL
	if u, err := url.Parse(rawURL); err == nil && u.Path != "" {
		path = u.Path
	} else if idx := strings.IndexByte(path, '?'); idx >= 0 {
		path = path[:idx]
	}
	if strings.HasSuffix(strings.ToLower(path), ":runquery") {
		return true
	}
	for _, seg := range strings.Split(path, "/") {
		switch strings.ToLower(strings.TrimSpace(seg)) {
		case "search", "_search", "msearch", "_msearch", "multi_search", "_mget",
			"_count", "count", "query", "queries", "query_range", "find", "lookup",
			"graphql", "gql", "embeddings", "embedding", "embed", "rerank",
			"tokenize", "siteverify", "completions", "introspect", "verify",
			"predict", "classify", "infer", "inference", "explain", "sql", "jsonrpc":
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
	default:
		// Prepared statement execution (COM_STMT_EXECUTE) or other binary
		// packets without a parser registration stay unknown until the parser
		// registers them via RegisterReadKind / RegisterWriteKind.
		return OutsideCallUnknown
	}
	return classifySQLOutside(query)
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
	case "FETCH":
		return OutsideCallCursor
	case "INSERT", "UPDATE", "DELETE", "REPLACE", "CREATE", "ALTER", "DROP", "TRUNCATE", "MERGE", "LOAD", "RENAME", "COPY", "GRANT", "REVOKE", "CALL", "DO":
		return OutsideCallWrite
	case "WITH":
		padded := " " + strings.NewReplacer("(", " ", ")", " ").Replace(strings.ToUpper(clean)) + " "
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
