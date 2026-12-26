package models

import (
	"net/url"
	"strings"
)

// A call's type names what kind of call it is, never a value it sent: the
// same string for a recorded mock (MockCallType) and for a call no mock
// answered (MissCallType) when both are the same call, so a served call and a
// missed one can be counted as one type. A miss's summary ("find on
// uiOrderItems") and a mock's ("MongoDB OP_MSG find shop.uiOrderItems")
// name the same call differently; their types are equal
// ("Mongo:find:uiOrderItems").
//
// The type is "<family>[:<operation>][:<target>]", an empty part left out:
//
//   - Http: the method and the URL's path in its shape (PathShape: an ID, a
//     number, a UUID is {}), no host and no query, followed by " {<label>}"
//     when an operation reader names the operation the body carries
//     (HTTPOperationOf, a GraphQL query's name): "Http:GET:/v1/jobs/{}",
//     "Http:POST:/graphql {query GetJobs}". HTTP and HTTP/2 are one family;
//     an HTTP/2 call carries no label.
//   - Mongo: the command and, for a command that runs on a collection, the
//     collection (schemaNameShape: a name with a digit or another character
//     is {}), never the database: "Mongo:find:uiOrderItems", "Mongo:ping".
//   - Postgres and MySQL: the statement's first keyword and, for SELECT and
//     DELETE (FROM), INSERT and REPLACE (INTO) and UPDATE, the table it
//     names, lower-cased, without its schema: "Postgres:SELECT:users". A
//     Postgres mock of the parsers before v3 keeps no statement keploy reads:
//     "Postgres".
//   - gRPC: the method's path: "gRPC:/pkg.v1.Jobs/List".
//   - Redis: the command: "Redis:GET".
//   - any other kind or protocol: its name alone ("Generic", "Kafka").
//
// "" for a DNS lookup and for a call of no kind.

// CallType is the type made of family, operation and target, each part
// already in its shape (above); "" when family is.
func CallType(family, operation, target string) string {
	if family == "" {
		return ""
	}
	out := family
	if operation != "" {
		out += ":" + operation
	}
	if target != "" {
		out += ":" + target
	}
	return out
}

// Call type families.
const (
	callFamilyHTTP     = "Http"
	callFamilyMongo    = "Mongo"
	callFamilyPostgres = "Postgres"
	callFamilyMySQL    = "MySQL"
	callFamilyGRPC     = "gRPC"
	callFamilyRedis    = "Redis"
)

// callFamilyOfKind is the family of a mock of kind k.
func callFamilyOfKind(k Kind) string {
	switch k {
	case HTTP, HTTP2:
		return callFamilyHTTP
	case Mongo:
		return callFamilyMongo
	case Postgres, PostgresV2, PostgresV3:
		return callFamilyPostgres
	case MySQL:
		return callFamilyMySQL
	case GRPC_EXPORT:
		return callFamilyGRPC
	case REDIS:
		return callFamilyRedis
	case DNS:
		return ""
	}
	return string(k)
}

// callFamilyOfProtocol is the family of a miss of protocol p, as its parser
// names it (UnmatchedCall.Protocol).
func callFamilyOfProtocol(p string) string {
	switch {
	case isHTTPProtocol(p):
		return callFamilyHTTP
	case isMongoCall(p):
		return callFamilyMongo
	case strings.EqualFold(p, "PostgreSQL"), strings.EqualFold(p, "Postgres"),
		strings.EqualFold(p, string(PostgresV2)), strings.EqualFold(p, string(PostgresV3)):
		return callFamilyPostgres
	case strings.EqualFold(p, "MySQL"):
		return callFamilyMySQL
	case strings.EqualFold(p, "gRPC"):
		return callFamilyGRPC
	case strings.EqualFold(p, "Redis"):
		return callFamilyRedis
	case strings.EqualFold(p, "DNS"):
		return ""
	}
	return p
}

// MockCallType is the type of the call m recorded (above); of a mock whose
// payload is on disk, from its payload read back ("" when it cannot be).
func MockCallType(m *Mock) string {
	if m == nil {
		return ""
	}
	if m.onDisk != nil {
		return m.onDisk.display(&Mock{Name: m.Name, Kind: m.Kind}, MockCallType, "")
	}
	family := callFamilyOfKind(m.Kind)
	if family == "" {
		return ""
	}
	var op, target string
	switch m.Kind {
	case HTTP:
		if r := m.Spec.HTTPReq; r != nil {
			op, target = httpCallParts(string(r.Method), r.URL, HTTPOperationLabel(r))
		}
	case HTTP2:
		if r := m.Spec.HTTP2Req; r != nil {
			op, target = httpCallParts(string(r.Method), r.URL, "")
		}
	case Mongo:
		if s, ok := mongoRecordedSummary(m.Spec.MongoRequests); ok {
			op, target = mongoCallParts(s)
		} else if len(m.Spec.MongoRequests) > 0 {
			op = mongoOperationFromRequest(&m.Spec.MongoRequests[0])
		}
	case PostgresV3:
		if s := postgresV3Statements(m); len(s) > 0 {
			op, target = sqlCallParts(s[0])
		}
	case MySQL:
		if s := mysqlStatements(m); len(s) > 0 {
			op, target = sqlCallParts(s[0])
		}
	case GRPC_EXPORT:
		if r := m.Spec.GRPCReq; r != nil {
			target = grpcCallTarget(r.Headers.PseudoHeaders[":path"])
		}
	case REDIS:
		if cmds := redisCommands(m); len(cmds) > 0 && len(cmds[0]) > 0 {
			op = strings.ToUpper(CommandName(cmds[0][0]))
		}
	}
	return CallType(family, op, target)
}

// CallType is MockCallType of the mock, its payload read back.
func (v *OnDiskView) CallType() string {
	return v.d.display(v.skeleton(), MockCallType, "")
}

// MissCallType is the type of the call c, which no mock answered (above):
// its parser's protocol, summary, command and operation read as MockCallType
// reads a recording of the same call.
func MissCallType(c UnmatchedCall) string {
	family := callFamilyOfProtocol(c.Protocol)
	if family == "" {
		return ""
	}
	var op, target string
	switch family {
	case callFamilyHTTP:
		method, rest := splitMethod(c.ActualSummary)
		label := c.Operation
		if !strings.EqualFold(c.Protocol, "HTTP") && !strings.EqualFold(c.Protocol, "HTTPS") {
			// An HTTP/2 recording carries no label (MockCallType).
			label = ""
		}
		op, target = httpCallParts(method, rest, label)
	case callFamilyMongo:
		op, target = mongoCallParts(c.ActualSummary)
	case callFamilyPostgres, callFamilyMySQL:
		op, target = sqlCallParts(c.ActualSummary)
	case callFamilyGRPC:
		_, rest := splitMethod(c.ActualSummary)
		target = grpcCallTarget(rest)
	case callFamilyRedis:
		op = strings.ToUpper(CommandName(c.Command))
	}
	return CallType(family, op, target)
}

// splitMethod is summary's method, when its first word is one (isMethodWord:
// GET, gRPC), and what follows it; summary whole, with no method, otherwise.
func splitMethod(summary string) (method, rest string) {
	s := strings.TrimSpace(summary)
	word, after, found := strings.Cut(s, " ")
	if found && isMethodWord(word) {
		return word, strings.TrimSpace(after)
	}
	if isMethodWord(s) {
		return s, ""
	}
	return "", s
}

// httpCallParts is an HTTP call's operation (its method, upper-cased) and
// target: the path of rawTarget (a URL or a path; a host before it is left
// out) in its shape, no query, and " {label}" after it when label is not "".
func httpCallParts(method, rawTarget, label string) (op, target string) {
	op = strings.ToUpper(strings.TrimSpace(method))
	t := strings.TrimSpace(rawTarget)
	switch {
	case absoluteURL.MatchString(t):
		u, err := url.Parse(t)
		if err != nil {
			t = pathHole
		} else {
			t = u.EscapedPath()
		}
	case t != "" && !strings.HasPrefix(t, "/"):
		// A target that names its host first ("pay.internal/cards").
		if i := strings.IndexByte(t, '/'); i >= 0 {
			t = t[i:]
		} else {
			t = ""
		}
	}
	t, _, _ = strings.Cut(t, "?")
	t, _, _ = strings.Cut(t, "#")
	if t == "" {
		t = "/"
	}
	if t != pathHole {
		t = PathShape(t)
	}
	return op, WithHTTPOperation(t, label)
}

// mongoCallParts is a MongoDB call's command and collection, from its
// summary as its parser writes one ("<command>" or "<command> on
// <collection>", a recorder's "OP_MSG <command> <db>.<collection>" too): the
// collection, without a database, only for a command whose value names one
// (mongoNamesCollection) and is not a cursor id or a document (getMore,
// explain), in its shape (schemaNameShape).
func mongoCallParts(summary string) (op, target string) {
	f := strings.Fields(summary)
	if len(f) > 0 && isMongoWireOpCode(f[0]) {
		f = f[1:]
	}
	if len(f) == 0 {
		return "", ""
	}
	op = f[0]
	if CommandName(op) == "" && !isValidMongoOpName(op) {
		return "", ""
	}
	var ns string
	switch {
	case len(f) >= 3 && f[1] == "on":
		ns = f[2]
	case len(f) == 2 && f[1] != "on" && f[1] != "filter":
		// The recorder's "<command> <db>.<collection>".
		if db, coll, dotted := strings.Cut(f[1], "."); dotted && db != "" {
			ns = coll
		} else {
			ns = f[1]
		}
	}
	lower := strings.ToLower(op)
	if ns == "" || ns == "$cmd" || strings.HasSuffix(ns, ".$cmd") || !mongoNamesCollection(op) || lower == "getmore" || lower == "explain" {
		return op, ""
	}
	return op, schemaNameShape(ns)
}

// schemaNameShape is a collection's or a table's name as a type keeps it: a
// name of letters and '_' alone (uiOrderItems, order_items), at most 64
// bytes, whole, as a developer names a schema; any other in its shape
// (KeyShape: tenant_42, an id, is {}).
func schemaNameShape(name string) string {
	if name == "" || len(name) > pathMaxSegment {
		return KeyShape(name)
	}
	for i := 0; i < len(name); i++ {
		if !isASCIILetter(name[i]) && name[i] != '_' {
			return KeyShape(name)
		}
	}
	return name
}

// sqlCallParts is a SQL statement's first keyword, upper-cased, and the
// table it names, lower-cased, without its schema, in its shape
// (schemaNameShape):
// after FROM for SELECT and DELETE, after INTO for INSERT and REPLACE, after
// the keyword (and ONLY, LOW_PRIORITY, IGNORE) for UPDATE; "" for any other
// statement, and where the next word is no table (a subquery). A MySQL
// summary's packet type before it ("COM_QUERY") is left out. Only the
// statement's own words are read: no literal, no parameter.
func sqlCallParts(stmt string) (op, target string) {
	f := strings.Fields(stmt)
	for len(f) > 0 && (strings.HasPrefix(f[0], "COM_") || f[0] == "(") {
		f = f[1:]
	}
	if len(f) == 0 {
		return "", ""
	}
	first := strings.TrimLeft(f[0], "(")
	word := first
	for i := 0; i < len(word); i++ {
		if !isASCIILetter(word[i]) && word[i] != '_' {
			word = word[:i]
			break
		}
	}
	if word == "" {
		return "", ""
	}
	op = strings.ToUpper(word)
	after := func(i int) string {
		if i >= len(f) {
			return ""
		}
		return sqlTableName(f[i])
	}
	switch op {
	case "SELECT", "DELETE":
		for i := 1; i < len(f); i++ {
			if strings.EqualFold(f[i], "FROM") {
				return op, after(i + 1)
			}
		}
	case "INSERT", "REPLACE":
		for i := 1; i < len(f); i++ {
			if strings.EqualFold(f[i], "INTO") {
				return op, after(i + 1)
			}
		}
	case "UPDATE":
		i := 1
		for i < len(f) && (strings.EqualFold(f[i], "ONLY") || strings.EqualFold(f[i], "LOW_PRIORITY") || strings.EqualFold(f[i], "IGNORE")) {
			i++
		}
		return op, after(i)
	}
	return op, ""
}

// sqlTableName is the table a statement's word w names, lower-cased and
// without its schema, quotes and the punctuation after it, in its shape
// (schemaNameShape); "" for a word that opens a subquery or names nothing.
func sqlTableName(w string) string {
	if strings.HasPrefix(w, "(") {
		return ""
	}
	if i := strings.IndexAny(w, "(),;"); i >= 0 {
		w = w[:i]
	}
	w = strings.NewReplacer(`"`, "", "`", "", "[", "", "]", "").Replace(w)
	if i := strings.LastIndexByte(w, '.'); i >= 0 {
		w = w[i+1:]
	}
	if w == "" {
		return ""
	}
	return schemaNameShape(strings.ToLower(w))
}

// grpcCallTarget is a gRPC call's :path, any query cut off, in its shape.
func grpcCallTarget(path string) string {
	p, _, _ := strings.Cut(strings.TrimSpace(path), "?")
	if p == "" {
		return ""
	}
	return PathShape(p)
}
