// The whole-request view of a MySQL miss report: the recorded command of the
// recording the report names, beside the live command, as the dashboard's
// side-by-side view and the CLI's request diff read them
// (models.MockMismatchReport.ClosestMockReq and ReceivedReq).

package replayer

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

// The bounds of the whole-request view, so a blob, a bulk INSERT or a
// multi-row statement cannot flood the report: the statement is cut at
// maxRenderedStatement bytes (the HTTP view's bound on a body), at most
// maxRenderedParams bound values are shown, each cut at maxRenderedValue
// bytes, and a query attribute's name is cut at maxRenderedName. A value is
// read no further than maxScannedValue bytes, so a large one is never copied
// or scanned whole.
const (
	maxRenderedStatement = 4096
	maxRenderedParams    = 64
	maxRenderedValue     = 256
	maxRenderedName      = 64
	maxScannedValue      = 4 * maxRenderedValue
)

// shownCommand is a MySQL command as the view takes it: its type, its
// statement, and its bound values (an EXECUTE's) or query attributes (a
// COM_QUERY's). A recorded command keeps no query attribute's value
// (keepParams): the view never shows one. unknown is what the view shows in
// place of the statement of an EXECUTE whose statement is not known: the
// live connection never prepared it here (a statement cached by the driver
// across a reconnect), or the recording lost its PREPARE.
type shownCommand struct {
	cmdType   string
	statement string
	unknown   string
	params    []mysql.Parameter
}

// pastCutMark ends the live statement line when the two statements differ
// only past the bytes the view shows of them. statementNotKnown is what
// either side shows of a statement that is not known: the same text, so two
// unknown statements do not read as a change.
const (
	pastCutMark       = " (differs past what is shown)"
	statementNotKnown = "(statement not known)"
)

// namedForView is the recording the view shows beside the live command, of
// those a miss names, and the statement the scan resolved for it: the
// partial match (partial, with query), else the first recording the strict
// gate rejected (rejected, with rejectedQuery), else the nearest recorded
// statement (nearest, with query). None when the gate rejected a recording
// other than the partial match: the report's field diffs are that
// recording's, and under a view of the partial match they would name fields
// of a recording the view does not show.
func namedForView(partial *models.Mock, query string, rejected *models.Mock, rejectedQuery string, nearest *models.Mock) (*models.Mock, string) {
	switch {
	case partial != nil && rejected != nil && rejected != partial:
		return nil, ""
	case partial != nil:
		return partial, query
	case rejected != nil:
		return rejected, rejectedQuery
	default:
		return nearest, query
	}
}

// wholeRequests is the pair the view shows: the recorded command of the
// recording the report names (closest) beside the live command req
// (received). It is rendered when the report is built, with the miss's
// places as they stand then, the places matchCommand widens for a restaged
// test set included, so the two sides are always redacted alike.
//
// received is "" for a command the view does not show (liveShown). closest
// is "" when the report names no recording, or none the view can show
// (namedForView, recordedShown, which matchCommand took it by), or when the
// two render alike: what differs is then something the view does not show
// (a value past what is shown of it, a query attribute, the window the call
// fell in), and the report's Diff and FieldDiffs name it.
func (m *mockMiss) wholeRequests(req mysql.Request, decodeCtx *wire.DecodeContext) (closest, received string) {
	live, ok := liveShown(req, decodeCtx)
	if !ok {
		return "", ""
	}
	recorded, recOK := m.closest, m.closestOK
	places := m.places
	if recOK && places.inStatement() && !places.statement {
		// liveStatement redacts every literal of a statement whose template
		// is not the recording's. When either side is one, both are shown
		// so: the literals left alone on the other side would read as
		// changed.
		if t := places.template; statementTemplate(live.statement) != t || statementTemplate(recorded.statement) != t {
			places.statement = true
		}
	}
	// A value bound to a column whose name marks a credential is redacted
	// on both sides when either side's statement binds it so, as it is in
	// every other field of the report (sensitiveFor).
	sensitive := m.sensitiveFor(req.Message, decodeCtx)
	cache := m.ensureSlotCache()
	liveSQL, liveWhole := places.statementLine(live, cache)
	if !recOK {
		return "", places.rendered(live, liveSQL, sensitive)
	}
	recSQL, recWhole := places.statementLine(recorded, cache)
	if liveSQL == recSQL && liveWhole != recWhole {
		liveSQL += pastCutMark
	}
	received = places.rendered(live, liveSQL, sensitive)
	closest = places.rendered(recorded, recSQL, sensitive)
	if closest == received {
		return "", received
	}
	return closest, received
}

// liveShown is the live command req as the view takes it: its statement (an
// EXECUTE's prepared one, by decodeCtx), and an EXECUTE's bound values or a
// COM_QUERY's query attributes. ok is false for a command with neither, such
// as a COM_STMT_SEND_LONG_DATA chunk.
func liveShown(req mysql.Request, decodeCtx *wire.DecodeContext) (shownCommand, bool) {
	var c shownCommand
	if req.Header != nil {
		c.cmdType = req.Header.Type
	}
	switch msg := req.Message.(type) {
	case *mysql.QueryPacket:
		if msg != nil {
			c.statement, c.params = msg.Query, msg.Parameters
		}
	case *mysql.StmtPreparePacket:
		if msg != nil {
			c.statement = msg.Query
		}
	case *mysql.StmtExecutePacket:
		if msg != nil {
			if decodeCtx != nil && decodeCtx.StmtIDToQuery != nil {
				c.statement = decodeCtx.StmtIDToQuery[msg.StatementID]
			}
			if c.statement == "" {
				c.unknown = statementNotKnown
			}
			c.params = msg.Parameters
		}
	}
	return c, c.statement != "" || len(c.params) > 0
}

// recordedShown is the command of mock the view shows beside a live command
// of type liveType: mock's one recorded command of that type, else its only
// command. statement is the one the scan resolved for it; when it resolved
// none, a QUERY's or a PREPARE's own text, or the one the recorder kept on an
// EXECUTE (StoredQuery), is shown. ok is false when mock is nil, shows
// nothing, or holds several commands of that type (or several of others and
// none of it): which of them the scan compared is not kept, and one's
// statement shown with another's values would be a command no one sent. It
// is false too for a recording an older keploy made of a query sending
// attributes (legacyRecordedMock): it holds an attribute's value glued to
// its statement, and the matcher compares it with the live query as that
// keploy read it, not as the view would show it.
func recordedShown(mock *models.Mock, statement, liveType string) (shownCommand, bool) {
	if mock == nil || legacyRecordedMock(mock) {
		return shownCommand{}, false
	}
	reqs := mock.Spec.MySQLRequests
	var req *mysql.Request
	for i := range reqs {
		if reqs[i].Header == nil || reqs[i].Header.Type != liveType {
			continue
		}
		if req != nil {
			return shownCommand{}, false
		}
		req = &reqs[i]
	}
	if req == nil {
		if len(reqs) != 1 {
			return shownCommand{}, false
		}
		req = &reqs[0]
	}
	var c shownCommand
	if req.Header != nil {
		c.cmdType = req.Header.Type
	}
	switch msg := req.Message.(type) {
	case *mysql.QueryPacket:
		if msg != nil {
			c.keepParams(msg.Parameters)
			if statement == "" {
				statement = msg.Query
			}
		}
	case *mysql.StmtPreparePacket:
		if msg != nil && statement == "" {
			statement = msg.Query
		}
	case *mysql.StmtExecutePacket:
		if msg != nil {
			c.keepParams(msg.Parameters)
		}
		if statement == "" {
			statement = req.StoredQuery()
		}
		if statement == "" {
			c.unknown = statementNotKnown
		}
	}
	c.statement = statement
	return c, c.statement != "" || len(c.params) > 0
}

// keepParams keeps a copy of the recorded values params on c, each query
// attribute's value masked: its name, not its value's shape, may be what
// makes it a secret (executeForLog), and a miss is printed in logs.
func (c *shownCommand) keepParams(params []mysql.Parameter) {
	c.params = make([]mysql.Parameter, len(params))
	copy(c.params, params)
	for i := range c.params {
		if c.params[i].Name != "" && c.params[i].Value != nil {
			c.params[i].Value = maskedAttributeValue
		}
	}
}

// statementTemplate is the template of sql's statement, its literals taken
// out, as places compare it (redactedPlaces.template).
func statementTemplate(sql string) string {
	if sql == "" {
		return ""
	}
	return extractQueryShape(sqlStatementIdentity(sql)).template
}

// rendered is c as the view shows it, by p: its type and statement (its
// statementLine) on the first line, then each bound value or query attribute on a line of its own,
// "param N: value (TYPE)" and "attribute NAME: [masked] (TYPE)". The view
// lays the recorded command beside the live one line by line, so the clause
// or the value that differs is the one it marks, and the CLI reads the first
// line as a request line and the others as its fields (parseRenderedRequest).
// So no line break is kept: a statement's are its layout, shown as spaces; a
// value's are data, shown as \n. A value reads (redacted) when the recording
// redacted it, when it is bound to a column whose name marks a credential
// (sensitive, by position), or when it looks like one
// (mismatch.LooksLikeSecretValue); so does such a literal of the statement.
func (p redactedPlaces) rendered(c shownCommand, statement string, sensitive sensitiveValues) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(c.cmdType + " " + statement))
	shown := p.liveParams(c.params)
	for i, prm := range shown {
		if i == maxRenderedParams {
			fmt.Fprintf(&b, "\nparams not shown: %d", len(shown)-i)
			break
		}
		if (sensitive.allMarkers || sensitive.markers[i]) && prm.Name == "" && prm.Value != nil {
			prm.Value = valueRedacted
		}
		b.WriteString("\n" + paramLine(i, prm))
	}
	return b.String()
}

// statementLine is c's statement as the view shows it (shown), and as it
// reads uncut (whole), for telling two statements apart past the cut: its
// note when the statement is not known, else redacted by p, each literal
// bound to a column whose name marks a credential redacted, cut at
// maxRenderedStatement bytes, with any credential written into it redacted,
// on one line. cache shares per-statement slot analysis across a miss.
func (p redactedPlaces) statementLine(c shownCommand, cache *missSlotCache) (shown, whole string) {
	if c.statement == "" {
		return c.unknown, c.unknown
	}
	whole = redactSensitiveLiteralsWith(cache, p.liveStatement(sqlStatementIdentity(c.statement)))
	s := whole
	if len(s) > maxRenderedStatement+maxRenderedValue {
		// Scanned no further than a little past the cut, so a credential
		// that straddles the cut is still scanned whole.
		s = s[:maxRenderedStatement+maxRenderedValue]
	}
	return truncate(layoutBreaks.Replace(mismatch.ScrubSecretsInText(s)), maxRenderedStatement), whole
}

// layoutBreaks turns a statement's line breaks into spaces, valueBreaks a
// value's into the two characters that write them.
var (
	layoutBreaks = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ")
	valueBreaks  = strings.NewReplacer("\r", `\r`, "\n", `\n`)
)

// paramLine is the line of the view of the i-th bound value or query
// attribute prm.
func paramLine(i int, prm mysql.Parameter) string {
	if prm.Name != "" {
		v := "NULL"
		if prm.Value != nil {
			v = maskedAttributeValue
		}
		name := truncate(valueBreaks.Replace(prm.Name), maxRenderedName)
		return fmt.Sprintf("attribute %s: %s (%s)", name, v, paramTypeName(prm))
	}
	v, size := shownValue(prm.Value)
	kind := paramTypeName(prm)
	if size > 0 {
		kind += fmt.Sprintf(", %d bytes", size)
	}
	return fmt.Sprintf("param %d: %s (%s)", i+1, v, kind)
}

// shownValue is a bound value as the view shows it: NULL for none, (redacted)
// for one that looks like a credential or a truncated JSON document with a
// credential key, its line breaks written out, cut at maxRenderedValue bytes.
// Valid JSON documents within maxScannedValue bytes have credential-keyed
// values redacted in place. size is the value's length when it is cut, else 0.
// A value is read no further than maxScannedValue bytes.
func shownValue(v any) (shown string, size int) {
	if v == nil {
		return "NULL", 0
	}
	var s string
	switch v := v.(type) {
	case string:
		s, size = v, len(v)
	case []byte:
		size = len(v)
		s = string(v[:min(len(v), maxScannedValue)])
	default:
		s = fmt.Sprintf("%v", v)
		size = len(s)
	}
	truncated := size > maxScannedValue
	if len(s) > maxScannedValue {
		s = s[:maxScannedValue]
		truncated = true
	}
	if s != valueRedacted && mismatch.LooksLikeSecretValue(s) {
		return valueRedacted, 0
	}
	if s != valueRedacted {
		if redacted, changed := redactJSONValueIfSensitive(s, truncated); changed {
			if redacted == valueRedacted {
				return valueRedacted, 0
			}
			s = redacted
			if !truncated {
				size = len(s)
			}
		}
	}
	s = valueBreaks.Replace(s)
	if size <= maxRenderedValue && len(s) <= maxRenderedValue {
		return s, 0
	}
	return truncate(s, maxRenderedValue), size
}

// boundedParamText renders a parameter value as text bounded to
// maxScannedValue bytes so secret-shape scanning and formatting never copy a
// multi-megabyte blob whole, also reporting whether the value exceeded the
// scan bound.
func boundedParamText(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		if len(x) > maxScannedValue {
			return x[:maxScannedValue], true
		}
		return x, false
	case []byte:
		if len(x) > maxScannedValue {
			return string(x[:maxScannedValue]), true
		}
		return string(x), false
	default:
		s := fmt.Sprintf("%v", v)
		if len(s) > maxScannedValue {
			return s[:maxScannedValue], true
		}
		return s, false
	}
}

// paramTypeName is the MySQL type a value is bound as, and whether it is
// unsigned, as the view names it.
func paramTypeName(prm mysql.Parameter) string {
	name, ok := fieldTypeNames[mysql.FieldType(prm.Type&0xff)]
	if !ok {
		name = fmt.Sprintf("type %d", prm.Type&0xff)
	}
	if prm.Unsigned {
		name += " unsigned"
	}
	return name
}

// fieldTypeNames name the MySQL column types a value can be bound as.
var fieldTypeNames = map[mysql.FieldType]string{
	mysql.FieldTypeDecimal:    "DECIMAL",
	mysql.FieldTypeTiny:       "TINY",
	mysql.FieldTypeShort:      "SHORT",
	mysql.FieldTypeLong:       "LONG",
	mysql.FieldTypeFloat:      "FLOAT",
	mysql.FieldTypeDouble:     "DOUBLE",
	mysql.FieldTypeNULL:       "NULL",
	mysql.FieldTypeTimestamp:  "TIMESTAMP",
	mysql.FieldTypeLongLong:   "LONGLONG",
	mysql.FieldTypeInt24:      "INT24",
	mysql.FieldTypeDate:       "DATE",
	mysql.FieldTypeTime:       "TIME",
	mysql.FieldTypeDateTime:   "DATETIME",
	mysql.FieldTypeYear:       "YEAR",
	mysql.FieldTypeNewDate:    "NEWDATE",
	mysql.FieldTypeVarChar:    "VARCHAR",
	mysql.FieldTypeBit:        "BIT",
	mysql.FieldTypeVector:     "VECTOR",
	mysql.FieldTypeJSON:       "JSON",
	mysql.FieldTypeNewDecimal: "NEWDECIMAL",
	mysql.FieldTypeEnum:       "ENUM",
	mysql.FieldTypeSet:        "SET",
	mysql.FieldTypeTinyBLOB:   "TINY_BLOB",
	mysql.FieldTypeMediumBLOB: "MEDIUM_BLOB",
	mysql.FieldTypeLongBLOB:   "LONG_BLOB",
	mysql.FieldTypeBLOB:       "BLOB",
	mysql.FieldTypeVarString:  "VAR_STRING",
	mysql.FieldTypeString:     "STRING",
	mysql.FieldTypeGeometry:   "GEOMETRY",
}

// Which column a value is bound to is read off the statement before it, using
// hybrid SQL column matching (isSensitiveSQLColumn), within columnWindow bytes:
//   - comparedTo: `col = ?`, the other comparisons, LIKE and NOT LIKE, which
//     also reads SET col = ? of an UPDATE;
//   - comparedToCall: the values of a call compared so, `col = SHA2(?, 256)`;
//   - inList: the values of `col IN (?, ?, …)`;
//   - insertColumns: the column list of an INSERT or a REPLACE, whose VALUES
//     tuples bind their values to the columns by position.
const columnWindow = 256

var (
	comparedTo        = regexp.MustCompile("(?i)(?:`((?:[^`]|``)+)`|\\b([a-z_][a-z0-9_$]*))\\s*(?:<=>|!=|<>|<=|>=|=|<|>|\\b(?:not\\s+)?like)\\s*$")
	comparedToCall    = regexp.MustCompile("(?i)(?:`((?:[^`]|``)+)`|\\b([a-z_][a-z0-9_$]*))\\s*(?:<=>|!=|<>|<=|>=|=|<|>|\\b(?:not\\s+)?like)\\s*[a-z_][a-z0-9_.]*\\s*$")
	inList            = regexp.MustCompile("(?i)(?:`((?:[^`]|``)+)`|\\b([a-z_][a-z0-9_$]*))\\s+in\\s*$")
	insertColumns     = regexp.MustCompile(`(?is)^\s*(?:insert|replace)\b[^(]*\(([^()]*)\)\s*values?\s*`)
	prepareFromPrefix = regexp.MustCompile("(?i)^\\s*prepare\\s+(?:`(?:[^`]|``)+`|[a-z_][a-z0-9_$]*)\\s+from\\b\\s*")
)

// matchedIdent returns the SQL identifier captured by comparedTo,
// comparedToCall, or inList, unescaping doubled backticks when backtick-quoted.
func matchedIdent(m []string) string {
	if len(m) < 3 {
		return ""
	}
	if m[1] != "" {
		return strings.ReplaceAll(m[1], "``", "`")
	}
	return m[2]
}

// sensitiveSQLStems are unambiguous credential stems matched as case-insensitive
// substrings of the whole column name (catching compound, mixed-case, and
// digit-suffixed names such as PassWord, newpassword, userpassword,
// passwordhash, apitoken, and password2). None of these stems occur inside
// non-credential names such as author_id, keyword, monkey, or idempotency_key.
var sensitiveSQLStems = []string{
	"password",
	"passwd",
	"passphrase",
	"passcode",
	"passkey",
	"secret",
	"token",
	"credential",
	"authorization",
	"oauth",
	"bearer",
	"cookie",
	"signature",
	"apikey",
	"accesskey",
	"privatekey",
	"signingkey",
	"encryptionkey",
	"masterkey",
	"authkey",
	"clientkey",
	"sshkey",
	"sessionkey",
	"sessionid",
	"authheader",
}

// sensitiveSQLWords are short or ambiguous credential tokens matched only on
// word boundaries (after splitting on non-alphanumeric separators, letter/digit
// transitions, and camelCase transitions) so non-credential columns such as
// author_id, keyword, monkey and idempotency_key stay readable.
var sensitiveSQLWords = map[string]bool{
	"auth": true,
	"pwd":  true,
	"jwt":  true,
	"otp":  true,
	"pin":  true,
	"ssn":  true,
	"cvv":  true,
	"cvc":  true,
	"salt": true,
	"hash": true,
}

// sensitiveKeyQualifiers are words that make a compound *_key / key_* column
// name sensitive (api_key, access_key, private_key, …), while leaving
// non-credential key columns (idempotency_key, primary_key, cache_key, …) open.
var sensitiveKeyQualifiers = map[string]bool{
	"api":        true,
	"access":     true,
	"private":    true,
	"priv":       true,
	"secret":     true,
	"signing":    true,
	"sign":       true,
	"encryption": true,
	"encrypt":    true,
	"enc":        true,
	"decrypt":    true,
	"master":     true,
	"auth":       true,
	"client":     true,
	"ssh":        true,
	"session":    true,
	"webhook":    true,
	"consumer":   true,
	"license":    true,
	"pass":       true,
	"hmac":       true,
	"aes":        true,
	"rsa":        true,
	"gpg":        true,
	"pgp":        true,
	"tls":        true,
	"ssl":        true,
	"service":    true,
	"app":        true,
	"token":      true,
	"shared":     true,
	"symmetric":  true,
	"root":       true,
	"kms":        true,
	"vault":      true,
	"cipher":     true,
	"crypto":     true,
	"wallet":     true,
	"recovery":   true,
	"backup":     true,
	"refresh":    true,
}

// sensitiveSQLFunctions are SQL functions whose arguments carry credentials or
// cryptographic keys (for example AES_DECRYPT(col, ?)).
var sensitiveSQLFunctions = map[string]bool{
	"aes_encrypt":  true,
	"aes_decrypt":  true,
	"des_encrypt":  true,
	"des_decrypt":  true,
	"old_password": true,
	"password":     true,
}

// jsonSQLFunctions are MySQL JSON functions whose string literal arguments can
// name a sensitive JSON path or object key (for example JSON_SET(data, '$.password', ?)).
var jsonSQLFunctions = map[string]bool{
	"json_set":            true,
	"json_replace":        true,
	"json_insert":         true,
	"json_object":         true,
	"json_array_append":   true,
	"json_array_insert":   true,
	"json_merge":          true,
	"json_merge_patch":    true,
	"json_merge_preserve": true,
	"json_extract":        true,
	"json_contains":       true,
	"json_search":         true,
	"json_value":          true,
	"json_unquote":        true,
	"json_contains_path":  true,
}

// sqlClauseKeywords are SQL operator/clause keywords that cannot be a
// non-sensitive column name in a comparison pattern (so `password NOT LIKE ?`
// never mistakes `NOT` for a non-sensitive column).
var sqlClauseKeywords = map[string]bool{
	"not":      true,
	"and":      true,
	"or":       true,
	"xor":      true,
	"where":    true,
	"having":   true,
	"when":     true,
	"then":     true,
	"else":     true,
	"case":     true,
	"is":       true,
	"in":       true,
	"like":     true,
	"rlike":    true,
	"regexp":   true,
	"between":  true,
	"binary":   true,
	"all":      true,
	"any":      true,
	"some":     true,
	"distinct": true,
	"escape":   true,
	"select":   true,
	"from":     true,
	"set":      true,
	"on":       true,
	"by":       true,
	"as":       true,
	"sounds":   true,
	"collate":  true,
	"using":    true,
}

// isSensitiveSQLColumn reports whether a SQL column or identifier name marks a
// credential using a hybrid rule: unambiguous stems (password, secret, token,
// credential, apikey, …) match anywhere in the lowercased name, while short or
// ambiguous tokens (auth, key, pin, otp, hash, salt, jwt, cvv, pwd, ssn) match
// on word boundaries after splitting on non-alphanumeric separators (_, -, .,
// $), letter/digit transitions, and camelCase transitions. This catches
// compound, mixed-case, digit-suffixed and hyphenated names (PassWord,
// newpassword, userpassword, passwordhash, apitoken, password2, api-key,
// userPwd) while keeping author_id, keyword, monkey and idempotency_key
// readable.
func isSensitiveSQLColumn(name string) bool {
	if name == "" {
		return false
	}
	lower := strings.ToLower(name)
	for _, stem := range sensitiveSQLStems {
		if strings.Contains(lower, stem) {
			return true
		}
	}
	var (
		hasKey          bool
		hasKeyQualifier bool
		hasSession      bool
		hasID           bool
		buf             [64]byte
	)
	n := len(name)
	i := 0
	for i < n {
		// Skip separators.
		for i < n && !isASCIIAlnum(name[i]) {
			i++
		}
		if i >= n {
			break
		}
		start := i
		i++
		for i < n && isASCIIAlnum(name[i]) {
			prev := name[i-1]
			cur := name[i]
			// Split on letter <-> digit boundaries (e.g. pwd2 -> pwd | 2).
			if isASCIIDigit(prev) != isASCIIDigit(cur) {
				break
			}
			// Split on camelCase transitions as an extra match path:
			// lower -> Upper, or Upper -> Upper followed by lower
			// (userOTPCode -> user | OTP | Code).
			if isASCIIUpper(cur) {
				if !isASCIIUpper(prev) || (i+1 < n && isASCIILower(name[i+1])) {
					break
				}
			}
			i++
		}
		var w string
		wlen := i - start
		if wlen <= len(buf) {
			for j := 0; j < wlen; j++ {
				c := name[start+j]
				if isASCIIUpper(c) {
					c += 'a' - 'A'
				}
				buf[j] = c
			}
			w = string(buf[:wlen])
		} else {
			w = strings.ToLower(name[start:i])
		}
		if sensitiveSQLWords[w] {
			return true
		}
		switch w {
		case "key", "keys":
			hasKey = true
		case "session":
			hasSession = true
			hasKeyQualifier = true
		case "id":
			hasID = true
		default:
			if sensitiveKeyQualifiers[w] {
				hasKeyQualifier = true
			}
		}
	}
	return (hasKey && hasKeyQualifier) || (hasSession && hasID)
}

func isASCIIUpper(c byte) bool { return 'A' <= c && c <= 'Z' }
func isASCIILower(c byte) bool { return 'a' <= c && c <= 'z' }
func isASCIIDigit(c byte) bool { return '0' <= c && c <= '9' }
func isASCIIAlnum(c byte) bool { return isASCIIUpper(c) || isASCIILower(c) || isASCIIDigit(c) }
func isIdentStart(c byte) bool { return isASCIIUpper(c) || isASCIILower(c) || c == '_' }
func isIdentCont(c byte) bool  { return isASCIIAlnum(c) || c == '_' || c == '$' }

func isSensitiveSQLFunction(name string) bool {
	return name != "" && sensitiveSQLFunctions[strings.ToLower(name)]
}

func isJSONFunction(name string) bool {
	return name != "" && jsonSQLFunctions[strings.ToLower(name)]
}

func isSQLClauseKeyword(word string) bool {
	return sqlClauseKeywords[strings.ToLower(word)]
}

func isJSONPathLiteral(val string) bool {
	return strings.HasPrefix(val, "$.") || strings.HasPrefix(val, "$[")
}

// jsonLiteralNamesSensitive reports whether a JSON path or key literal (such as
// "$.password" or "api_key") names a sensitive SQL column on any path segment.
func jsonLiteralNamesSensitive(val string) bool {
	if val == "" {
		return false
	}
	// Split on JSON path separators so segments are judged independently.
	start := 0
	for i := 0; i <= len(val); i++ {
		if i == len(val) || val[i] == '.' || val[i] == '[' || val[i] == ']' || val[i] == '"' || val[i] == '\'' || val[i] == '$' {
			if i > start && isSensitiveSQLColumn(val[start:i]) {
				return true
			}
			start = i + 1
		}
	}
	return false
}

// sqlTextNamesSensitive reports whether text names any sensitive SQL column
// identifier (reading backtick-quoted identifiers whole so names such as
// `api-key` and `x-api-key` are checked intact) or contains `IDENTIFIED BY`
// (case-insensitive).
func sqlTextNamesSensitive(text string) bool {
	var prev string
	n := len(text)
	for i := 0; i < n; {
		if text[i] == '`' {
			i++
			start := i
			hasEscaped := false
			for i < n {
				if text[i] == '`' {
					if i+1 < n && text[i+1] == '`' {
						hasEscaped = true
						i += 2
						continue
					}
					break
				}
				i++
			}
			ident := text[start:i]
			if hasEscaped {
				ident = strings.ReplaceAll(ident, "``", "`")
			}
			if i < n && text[i] == '`' {
				i++
			}
			if isSensitiveSQLColumn(ident) {
				return true
			}
			prev = ident
			continue
		}
		if !isIdentStart(text[i]) {
			if text[i] != ' ' && text[i] != '\t' && text[i] != '\n' && text[i] != '\r' {
				prev = ""
			}
			i++
			continue
		}
		start := i
		i++
		for i < n && isIdentCont(text[i]) {
			i++
		}
		ident := text[start:i]
		if isSensitiveSQLColumn(ident) {
			return true
		}
		if strings.EqualFold(prev, "identified") && strings.EqualFold(ident, "by") {
			return true
		}
		prev = ident
	}
	return false
}

// jsonTextHasSensitiveKey reports whether s (bounded to maxScan bytes) begins
// as a JSON object or array containing any object key that names a credential
// under isSensitiveSQLColumn. When the document is truncated or malformed, it
// scans quoted "<key>": pairs and fails closed if any key names a credential.
func jsonTextHasSensitiveKey(s string, maxScan int) bool {
	if s == "" {
		return false
	}
	truncated := false
	if maxScan > 0 && len(s) > maxScan {
		s = s[:maxScan]
		truncated = true
	}
	trimmed := strings.TrimLeft(s, " \t\r\n")
	if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return false
	}
	if !truncated {
		dec := json.NewDecoder(strings.NewReader(trimmed))
		dec.UseNumber()
		var doc any
		if err := dec.Decode(&doc); err == nil {
			if err2 := dec.Decode(&struct{}{}); err2 == io.EOF {
				return jsonDocHasSensitiveKey(doc)
			}
		}
	}
	return scanJSONSensitiveKey(trimmed)
}

func jsonDocHasSensitiveKey(v any) bool {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if isSensitiveSQLColumn(k) || jsonDocHasSensitiveKey(val) {
				return true
			}
		}
	case []any:
		for _, elem := range t {
			if jsonDocHasSensitiveKey(elem) {
				return true
			}
		}
	}
	return false
}

// redactJSONValueIfSensitive redacts any sensitive-keyed fields (or
// credential-shaped string scalars) inside a JSON object or array value s.
// When s is complete JSON within the scan bound and contains sensitive fields,
// it returns compact JSON with those values replaced by valueRedacted. When s
// is truncated or malformed JSON containing a quoted credential key followed
// by ':', it fails closed and returns valueRedacted.
func redactJSONValueIfSensitive(s string, truncated bool) (string, bool) {
	trimmed := strings.TrimLeft(s, " \t\r\n")
	if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return s, false
	}
	if !truncated {
		dec := json.NewDecoder(strings.NewReader(trimmed))
		dec.UseNumber()
		var doc any
		if err := dec.Decode(&doc); err == nil {
			if err2 := dec.Decode(&struct{}{}); err2 == io.EOF {
				if !redactJSONDoc(doc) {
					return s, false
				}
				var buf bytes.Buffer
				enc := json.NewEncoder(&buf)
				enc.SetEscapeHTML(false)
				if err := enc.Encode(doc); err != nil {
					return valueRedacted, true
				}
				return strings.TrimSuffix(buf.String(), "\n"), true
			}
		}
	}
	if scanJSONSensitiveKey(trimmed) {
		return valueRedacted, true
	}
	return s, false
}

func redactJSONDoc(v any) bool {
	changed := false
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if isSensitiveSQLColumn(k) {
				t[k] = valueRedacted
				changed = true
				continue
			}
			if sv, ok := val.(string); ok {
				if sv != valueRedacted && mismatch.LooksLikeSecretValue(sv) {
					t[k] = valueRedacted
					changed = true
				}
				continue
			}
			if redactJSONDoc(val) {
				changed = true
			}
		}
	case []any:
		for i, elem := range t {
			if sv, ok := elem.(string); ok {
				if sv != valueRedacted && mismatch.LooksLikeSecretValue(sv) {
					t[i] = valueRedacted
					changed = true
				}
				continue
			}
			if redactJSONDoc(elem) {
				changed = true
			}
		}
	}
	return changed
}

// scanJSONSensitiveKey scans a (possibly truncated or malformed) JSON document
// for any double-quoted key followed by optional whitespace and ':' whose name
// satisfies isSensitiveSQLColumn.
func scanJSONSensitiveKey(s string) bool {
	n := len(s)
	for i := 0; i < n; {
		if s[i] != '"' {
			i++
			continue
		}
		start := i
		i++
		hasEscape := false
		closed := false
		for i < n {
			if s[i] == '\\' {
				hasEscape = true
				if i+1 >= n {
					i = n
					break
				}
				i += 2
				continue
			}
			if s[i] == '"' {
				i++
				closed = true
				break
			}
			i++
		}
		if !closed {
			return false
		}
		end := i
		j := i
		for j < n && (s[j] == ' ' || s[j] == '\t' || s[j] == '\r' || s[j] == '\n') {
			j++
		}
		if j < n && s[j] == ':' {
			var key string
			if !hasEscape {
				key = s[start+1 : end-1]
			} else if err := json.Unmarshal([]byte(s[start:end]), &key); err != nil {
				key = s[start+1 : end-1]
			}
			if isSensitiveSQLColumn(key) {
				return true
			}
			i = j + 1
		}
	}
	return false
}

// looksLikeSecretOrSensitiveJSON reports whether raw is credential-shaped or a
// JSON document (complete or truncated within maxScannedValue) containing a
// credential-named key.
func looksLikeSecretOrSensitiveJSON(raw string) bool {
	if raw == "" {
		return false
	}
	return mismatch.LooksLikeSecretValue(raw) || jsonTextHasSensitiveKey(raw, maxScannedValue)
}

// sqlRawLiteralsHaveSensitiveJSON reports whether any quoted string literal in
// an unparseable SQL statement contains a JSON document with a sensitive key.
func sqlRawLiteralsHaveSensitiveJSON(sql string) bool {
	if !strings.ContainsAny(sql, "{[") {
		return false
	}
	for _, s := range scanRawSQLSlots(sql) {
		if s.marker >= 0 || s.end-s.start < 4 {
			continue
		}
		raw := sql[s.start:s.end]
		quote := raw[0]
		if quote != '\'' && quote != '"' {
			continue
		}
		inner := raw[1:]
		if len(inner) > 0 && inner[len(inner)-1] == quote {
			inner = inner[:len(inner)-1]
		}
		inner = unescapeRawSQLString(inner, quote)
		if jsonTextHasSensitiveKey(inner, maxRenderedStatement+maxRenderedValue) {
			return true
		}
	}
	return false
}

// unescapeRawSQLString unescapes backslash-escaped quotes/backslashes and
// doubled quotes inside a raw SQL string literal so JSON scanning sees clean
// JSON keys.
func unescapeRawSQLString(s string, quote byte) string {
	if !strings.ContainsAny(s, `'"\`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	n := len(s)
	for i := 0; i < n; i++ {
		if s[i] == '\\' && i+1 < n {
			b.WriteByte(s[i+1])
			i++
			continue
		}
		if s[i] == quote && i+1 < n && s[i+1] == quote {
			b.WriteByte(quote)
			i++
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// sqlTextHasSensitiveFunction reports whether text invokes a sensitive crypto
// or JSON function.
func sqlTextHasSensitiveFunction(text string) bool {
	for i := 0; i < len(text); {
		if !isIdentStart(text[i]) {
			i++
			continue
		}
		start := i
		i++
		for i < len(text) && isIdentCont(text[i]) {
			i++
		}
		ident := text[start:i]
		if isSensitiveSQLFunction(ident) || isJSONFunction(ident) {
			return true
		}
	}
	return false
}

// endsWithComparisonOp is a fast O(1) pre-check for comparedTo: it skips the
// regex unless the last non-whitespace byte before pos can end =, <, >, or LIKE.
func endsWithComparisonOp(s string, pos int) bool {
	j := pos - 1
	for j >= 0 && (s[j] == ' ' || s[j] == '\t' || s[j] == '\n' || s[j] == '\r') {
		j--
	}
	if j < 0 {
		return false
	}
	switch s[j] {
	case '=', '<', '>', 'e', 'E':
		return true
	}
	return false
}

// endsWithIn is a fast O(1) pre-check for inList before running its regex.
func endsWithIn(s string, pos int) bool {
	j := pos - 1
	for j >= 0 && (s[j] == ' ' || s[j] == '\t' || s[j] == '\n' || s[j] == '\r') {
		j--
	}
	return j >= 1 && (s[j] == 'n' || s[j] == 'N') && (s[j-1] == 'i' || s[j-1] == 'I')
}

// funcNameBefore returns the SQL function identifier immediately preceding an
// opening '(' at pos in blank, or "" if none.
func funcNameBefore(blank string, pos int) string {
	j := pos - 1
	for j >= 0 && (blank[j] == ' ' || blank[j] == '\t' || blank[j] == '\n' || blank[j] == '\r') {
		j--
	}
	end := j + 1
	for j >= 0 && isIdentCont(blank[j]) {
		j--
	}
	start := j + 1
	if start >= end || !isIdentStart(blank[start]) {
		return ""
	}
	return blank[start:end]
}

// matchingCloseParen returns the index of the ')' matching '(' at openPos in
// blank, or len(blank) if unmatched.
func matchingCloseParen(blank string, openPos int) int {
	depth := 0
	for i := openPos; i < len(blank); i++ {
		switch blank[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return len(blank)
}

// boundSlot is a place of a statement a value is bound to: a ? marker, the
// marker'th of the statement, or a literal written there (marker -1).
type boundSlot struct {
	start, end int
	marker     int
	litIdx     int    // 0-based non-comment literal index when marker < 0, else -1
	val        string // parsed/unescaped literal value from tokenizer when available
}

// statementSlots is the cached per-statement result of sensitive slot analysis.
type statementSlots struct {
	slots       []boundSlot
	allMarkers  bool         // fail-closed: redact every bound parameter
	allLiterals bool         // fail-closed: redact every body.query.literals.N
	literalIdxs map[int]bool // 0-based indices into body.query.literals.N
	literalVals []string     // parsed and raw literal values for pre-cut FieldDiffs redaction
	unparseable bool         // readSQLLiterals failed on a sensitive statement
}

// boundSlots are the ? markers and the literals of sql, in order, and the
// text the columns before them are read from: sql with its literals and
// comments blanked out, so a marker or a name written inside one is never
// read. ok is false when sql cannot be read (readSQLLiterals).
func boundSlots(sql string) (slots []boundSlot, blank string, lits sqlLiterals, ok bool) {
	lits, ok = readSQLLiterals(sql)
	if !ok {
		return nil, "", sqlLiterals{}, false
	}
	b := []byte(sql)
	literals := make([]boundSlot, 0, len(lits.tokens))
	litIdx := 0
	for _, t := range lits.tokens {
		for i := t.start; i < t.end; i++ {
			b[i] = ' '
		}
		if !t.comment {
			literals = append(literals, boundSlot{start: t.start, end: t.end, marker: -1, litIdx: litIdx, val: t.val})
			litIdx++
		}
	}
	blank = string(b)
	slots = make([]boundSlot, 0, len(literals))
	marker := 0
	for i := 0; i < len(blank); i++ {
		for len(literals) > 0 && literals[0].start <= i {
			slots = append(slots, literals[0])
			literals = literals[1:]
		}
		if blank[i] == '?' {
			slots = append(slots, boundSlot{start: i, end: i + 1, marker: marker, litIdx: -1})
			marker++
		}
	}
	return append(slots, literals...), blank, lits, true
}

// scanRawSQLSlots scans an unparseable sensitive SQL statement directly for
// every literal (single/double-quoted strings, hex/bit literals, standalone
// numbers) and ? marker so fail-closed redaction hides every literal even when
// the SQL parser cannot parse the statement.
func scanRawSQLSlots(sql string) []boundSlot {
	var (
		slots  []boundSlot
		marker int
	)
	n := len(sql)
	for i := 0; i < n; {
		c := sql[i]
		// Backtick-quoted identifier: skip whole.
		if c == '`' {
			i++
			for i < n {
				if sql[i] == '`' {
					i++
					if i < n && sql[i] == '`' {
						i++
						continue
					}
					break
				}
				i++
			}
			continue
		}
		// Line comments: -- ... or #...
		if c == '#' || (c == '-' && i+1 < n && sql[i+1] == '-' && (i+2 == n || sql[i+2] == ' ' || sql[i+2] == '\t' || sql[i+2] == '\r' || sql[i+2] == '\n')) {
			for i < n && sql[i] != '\n' {
				i++
			}
			continue
		}
		// Block comment: /* ... */
		if c == '/' && i+1 < n && sql[i+1] == '*' {
			i += 2
			for i+1 < n && (sql[i] != '*' || sql[i+1] != '/') {
				i++
			}
			if i+1 < n {
				i += 2
			} else {
				i = n
			}
			continue
		}
		// Prefixed string/hex/bit literal: x'...', X'...', b'...', B'...', n'...', N'...'
		if (c == 'x' || c == 'X' || c == 'b' || c == 'B' || c == 'n' || c == 'N') &&
			i+1 < n && sql[i+1] == '\'' && (i == 0 || !isIdentCont(sql[i-1])) {
			start := i
			i = scanQuotedEnd(sql, i+1, '\'')
			slots = append(slots, boundSlot{start: start, end: i, marker: -1, litIdx: -1})
			continue
		}
		// Single- or double-quoted string literal.
		if c == '\'' || c == '"' {
			start := i
			i = scanQuotedEnd(sql, i, c)
			slots = append(slots, boundSlot{start: start, end: i, marker: -1, litIdx: -1})
			continue
		}
		// Parameter marker.
		if c == '?' {
			slots = append(slots, boundSlot{start: i, end: i + 1, marker: marker, litIdx: -1})
			marker++
			i++
			continue
		}
		// Hex (0x...) or bit (0b...) or standalone numeric literal.
		if isASCIIDigit(c) && (i == 0 || !isIdentCont(sql[i-1])) {
			start := i
			if c == '0' && i+1 < n && (sql[i+1] == 'x' || sql[i+1] == 'X' || sql[i+1] == 'b' || sql[i+1] == 'B') {
				i += 2
				for i < n && isASCIIAlnum(sql[i]) {
					i++
				}
			} else {
				for i < n && isASCIIDigit(sql[i]) {
					i++
				}
				if i < n && sql[i] == '.' && i+1 < n && isASCIIDigit(sql[i+1]) {
					i++
					for i < n && isASCIIDigit(sql[i]) {
						i++
					}
				}
			}
			if i == n || !isIdentCont(sql[i]) {
				slots = append(slots, boundSlot{start: start, end: i, marker: -1, litIdx: -1})
				continue
			}
			// Part of an identifier (e.g. 1e2foo): advance past it.
			for i < n && isIdentCont(sql[i]) {
				i++
			}
			continue
		}
		i++
	}
	return slots
}

// scanQuotedEnd returns the index immediately after the closing quote for a
// SQL string literal starting at start, honoring backslash and doubled-quote
// escapes. If unclosed, returns len(sql) so redaction fails closed.
func scanQuotedEnd(sql string, start int, quote byte) int {
	n := len(sql)
	i := start + 1
	for i < n {
		if sql[i] == '\\' && i+1 < n {
			i += 2
			continue
		}
		if sql[i] == quote {
			i++
			if i < n && sql[i] == quote {
				i++
				continue
			}
			return i
		}
		i++
	}
	return n
}

const maxPrepareDepth = 4

// innerSQLNeedsRedaction reports whether the SQL text inside a PREPARE ... FROM
// literal carries or names any credential, or cannot be parsed cleanly (fail closed).
func innerSQLNeedsRedaction(inner string, depth int) bool {
	if inner == "" {
		return false
	}
	if depth >= maxPrepareDepth {
		return true
	}
	if mismatch.LooksLikeSecretValue(inner) {
		return true
	}
	_, innerBlank, _, ok := boundSlots(inner)
	if !ok {
		return true
	}
	if sqlTextNamesSensitive(innerBlank) || sqlTextHasSensitiveFunction(innerBlank) {
		return true
	}
	st := analyzeSensitiveSlotsDepth(inner, depth)
	return len(st.slots) > 0 || st.allMarkers || st.allLiterals || st.unparseable
}

// analyzeSensitiveSlots finds all sensitive parameter markers and literals of
// sql, failing closed when sql cannot be parsed, when a PREPARE ... FROM
// literal names a credential or cannot be parsed, or when a statement naming a
// sensitive identifier contains slots not positively attributed to a
// non-sensitive column.
func analyzeSensitiveSlots(sql string) statementSlots {
	return analyzeSensitiveSlotsDepth(sql, 0)
}

func analyzeSensitiveSlotsDepth(sql string, depth int) statementSlots {
	if sql == "" {
		return statementSlots{}
	}
	slots, blank, lits, ok := boundSlots(sql)
	if !ok {
		if sqlTextNamesSensitive(sql) || sqlTextHasSensitiveFunction(sql) || sqlRawLiteralsHaveSensitiveJSON(sql) || prepareFromPrefix.MatchString(sql) {
			return statementSlots{
				slots:       scanRawSQLSlots(sql),
				allMarkers:  true,
				allLiterals: true,
				unparseable: true,
			}
		}
		return statementSlots{}
	}
	if len(slots) == 0 {
		return statementSlots{}
	}

	var st statementSlots
	recordLiteral := func(s boundSlot) {
		if s.val != "" {
			st.literalVals = append(st.literalVals, s.val)
		}
		raw := sql[s.start:s.end]
		st.literalVals = append(st.literalVals, raw, strings.Trim(raw, `'"`))
		if !lits.matched {
			st.allLiterals = true
			return
		}
		if st.literalIdxs == nil {
			st.literalIdxs = make(map[int]bool)
		}
		if s.litIdx >= 0 && s.litIdx < len(lits.parsed) && lits.parsed[s.litIdx] == s.val {
			st.literalIdxs[s.litIdx] = true
			return
		}
		for idx, pv := range lits.parsed {
			if pv == s.val {
				st.literalIdxs[idx] = true
			}
		}
	}

	// PREPARE <stmt> FROM <expr>: analyze a literal expression's inner SQL and
	// fail closed when the inner SQL names a credential, cannot be read, or the
	// FROM expression is dynamic/non-literal.
	if m := prepareFromPrefix.FindStringIndex(blank); m != nil {
		rest := strings.TrimRight(blank[m[1]:], " \t\r\n;")
		allLit := true
		for _, s := range slots {
			if s.marker >= 0 {
				allLit = false
				break
			}
		}
		redactAll := false
		if rest == "" && allLit {
			var inner string
			if len(slots) == 1 {
				inner = slots[0].val
			} else {
				var b strings.Builder
				for _, s := range slots {
					b.WriteString(s.val)
				}
				inner = b.String()
			}
			redactAll = innerSQLNeedsRedaction(inner, depth+1)
		} else {
			redactAll = true
		}
		if redactAll {
			for _, s := range slots {
				st.slots = append(st.slots, s)
				if s.marker >= 0 {
					st.allMarkers = true
				} else {
					recordLiteral(s)
				}
			}
			if !lits.matched {
				st.allLiterals = true
			}
		}
		return st
	}

	hasSensitive := sqlTextNamesSensitive(blank)
	if !hasSensitive {
		for _, s := range slots {
			if s.marker < 0 && isJSONPathLiteral(s.val) && jsonLiteralNamesSensitive(s.val) {
				hasSensitive = true
				break
			}
		}
	}
	hasJSONDocSecret := false
	for _, s := range slots {
		if s.marker < 0 && jsonTextHasSensitiveKey(s.val, maxRenderedStatement+maxRenderedValue) {
			hasJSONDocSecret = true
			break
		}
	}
	if !hasSensitive && !sqlTextHasSensitiveFunction(blank) && !hasJSONDocSecret {
		return statementSlots{}
	}

	var (
		columns      []string
		colSensitive []bool
		valuesAt     = -1
	)
	if m := insertColumns.FindStringSubmatchIndex(blank); m != nil {
		for _, c := range strings.Split(blank[m[2]:m[3]], ",") {
			col := strings.Trim(strings.TrimSpace(c), "`")
			columns = append(columns, col)
			colSensitive = append(colSensitive, isSensitiveSQLColumn(col))
		}
		valuesAt = m[1]
	}
	type frame struct {
		column    string // positively attributed column, if known
		sensitive bool   // positively sensitive (column, crypto func, or JSON func with sensitive path/key)
		tuple     bool   // a tuple of an INSERT's VALUES: pos says the column
		pos       int
		// call is set for the arguments of a call: a number written there is an
		// argument of the call (SHA2(?, 256)), not the value.
		call     bool
		jsonCall bool // inside a JSON_* function call
	}
	var (
		stack []frame
		next  int
	)
	window := func(i int) string { return blank[max(0, i-columnWindow):i] }
	for i := 0; i < len(blank) && next < len(slots); i++ {
		if s := slots[next]; s.start == i {
			next++
			var attributed, isSens bool
			if endsWithComparisonOp(blank, i) {
				if m := comparedTo.FindStringSubmatch(window(i)); m != nil {
					if col := matchedIdent(m); col != "" && !isSQLClauseKeyword(col) {
						attributed = true
						isSens = isSensitiveSQLColumn(col)
					}
				}
			}
			if !attributed {
				if n := len(stack); n > 0 {
					top := stack[n-1]
					switch {
					case top.tuple:
						if top.pos < len(columns) {
							attributed = true
							isSens = colSensitive[top.pos]
						}
					case top.call && s.marker < 0 && numberAt(sql, s.start):
						// Call option argument (e.g. 256 in SHA2(?, 256)).
						attributed = true
						isSens = false
					case top.jsonCall && s.marker < 0 && isJSONPathLiteral(s.val):
						// JSON path literal itself (e.g. '$.password'), not the bound secret value.
						attributed = true
						isSens = false
					case top.sensitive:
						attributed = true
						isSens = true
					case top.column != "":
						attributed = true
						isSens = isSensitiveSQLColumn(top.column)
					}
				}
			}
			isJSONDoc := hasJSONDocSecret && s.marker < 0 && jsonTextHasSensitiveKey(s.val, maxRenderedStatement+maxRenderedValue)
			// Fail closed: in a statement that names a sensitive column anywhere,
			// any slot not positively attributed to a non-sensitive column is redacted.
			if (attributed && isSens) || (!attributed && hasSensitive) || isJSONDoc {
				st.slots = append(st.slots, s)
				if s.marker < 0 {
					recordLiteral(s)
				}
			}
			continue
		}
		switch blank[i] {
		case '(':
			var f frame
			n := len(stack)
			fn := funcNameBefore(blank, i)
			switch {
			case valuesAt >= 0 && i >= valuesAt && n == 0:
				f.tuple = true
			case isSensitiveSQLFunction(fn):
				f.sensitive, f.call = true, true
			case isJSONFunction(fn):
				f.jsonCall, f.call = true, true
				closeIdx := matchingCloseParen(blank, i)
				for k := next; k < len(slots) && slots[k].start < closeIdx; k++ {
					if slots[k].marker < 0 && jsonLiteralNamesSensitive(slots[k].val) {
						f.sensitive = true
						break
					}
				}
				if !f.sensitive {
					if n > 0 && stack[n-1].tuple {
						if p := stack[n-1].pos; p < len(columns) {
							f.column, f.sensitive = columns[p], colSensitive[p]
						}
					} else if m := comparedToCall.FindStringSubmatch(window(i)); m != nil {
						if col := matchedIdent(m); col != "" && !isSQLClauseKeyword(col) {
							f.column, f.sensitive = col, isSensitiveSQLColumn(col)
						}
					} else if n > 0 {
						f.column, f.sensitive = stack[n-1].column, stack[n-1].sensitive
					}
				}
			case n > 0 && stack[n-1].tuple:
				if p := stack[n-1].pos; p < len(columns) {
					f.column, f.sensitive, f.call = columns[p], colSensitive[p], true
				}
			default:
				if endsWithIn(blank, i) {
					if m := inList.FindStringSubmatch(window(i)); m != nil {
						if col := matchedIdent(m); col != "" && !isSQLClauseKeyword(col) {
							f.column, f.sensitive = col, isSensitiveSQLColumn(col)
						}
					}
				}
				if f.column == "" && fn != "" {
					if m := comparedToCall.FindStringSubmatch(window(i)); m != nil {
						if col := matchedIdent(m); col != "" && !isSQLClauseKeyword(col) {
							f.column, f.sensitive, f.call = col, isSensitiveSQLColumn(col), true
						}
					}
				}
				if f.column == "" && n > 0 {
					f.column, f.sensitive, f.call = stack[n-1].column, stack[n-1].sensitive, stack[n-1].column != "" || stack[n-1].sensitive
				}
			}
			stack = append(stack, f)
		case ')':
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		case ',':
			if n := len(stack); n > 0 && stack[n-1].tuple {
				stack[n-1].pos++
			}
		}
	}
	if !lits.matched && hasSensitive {
		st.allLiterals = true
	}
	return st
}

// missSlotCache caches per-statement sensitive slot analysis for one miss so
// each unique statement is parsed and scanned at most once.
type missSlotCache struct {
	entries map[string]statementSlots
}

func newMissSlotCache() *missSlotCache {
	return &missSlotCache{entries: make(map[string]statementSlots)}
}

// slotsFor returns the sensitive slot analysis of sql, using cache when non-nil.
func slotsFor(cache *missSlotCache, sql string) statementSlots {
	if sql == "" {
		return statementSlots{}
	}
	if cache != nil {
		if st, ok := cache.entries[sql]; ok {
			return st
		}
	}
	st := analyzeSensitiveSlots(sql)
	if cache != nil {
		if cache.entries == nil {
			cache.entries = make(map[string]statementSlots)
		}
		cache.entries[sql] = st
	}
	return st
}

func (m *mockMiss) ensureSlotCache() *missSlotCache {
	if m.slotCache == nil {
		m.slotCache = newMissSlotCache()
	}
	return m.slotCache
}

// numberAt reports whether the literal of sql at start is a number.
func numberAt(sql string, start int) bool {
	return start < len(sql) && strings.IndexByte("0123456789.-+", sql[start]) >= 0
}

// sensitiveValues are what a miss's report hides because the column they
// are bound to marks a credential (analyzeSensitiveSlots), read off the live
// statement and the statements of the recording the miss names: the
// positions of bound values (markers), the literal positions (literalIdxs),
// and the literals written there (literals, parsed, as written and unquoted).
// Every field of the report hides them: the whole-request view, Diff and
// ActualSummary (liveCommand), and FieldDiffs.
type sensitiveValues struct {
	markers     map[int]bool
	allMarkers  bool
	literalIdxs map[int]bool
	allLiterals bool
	literals    map[string]bool
	slotCache   *missSlotCache
}

// sensitiveFor is m's sensitiveValues for the live command msg, read once a
// miss, sharing m's per-miss slotCache.
func (m *mockMiss) sensitiveFor(msg any, decodeCtx *wire.DecodeContext) sensitiveValues {
	if m.sensitive != nil {
		return *m.sensitive
	}
	cache := m.ensureSlotCache()
	sv := sensitiveValues{
		markers:     map[int]bool{},
		literalIdxs: map[int]bool{},
		literals:    map[string]bool{},
		slotCache:   cache,
	}
	read := map[string]bool{"": true}
	for _, raw := range []string{liveSQLOf(msg, decodeCtx), m.closest.statement, m.closestQuery} {
		sql := sqlStatementIdentity(raw)
		if read[sql] {
			continue
		}
		read[sql] = true
		st := slotsFor(cache, sql)
		if st.allMarkers {
			sv.allMarkers = true
		}
		if st.allLiterals {
			sv.allLiterals = true
		}
		for idx := range st.literalIdxs {
			sv.literalIdxs[idx] = true
		}
		for _, v := range st.literalVals {
			sv.literals[v] = true
		}
		for _, slot := range st.slots {
			if slot.marker >= 0 {
				sv.markers[slot.marker] = true
				continue
			}
			lit := sql[slot.start:slot.end]
			sv.literals[lit] = true
			sv.literals[strings.Trim(lit, `'"`)] = true
		}
	}
	m.sensitive = &sv
	return sv
}

// liveSQLOf is the statement of the live command msg: a QUERY's or a
// PREPARE's own, an EXECUTE's prepared one (by decodeCtx); "" when not known.
func liveSQLOf(msg any, decodeCtx *wire.DecodeContext) string {
	switch msg := msg.(type) {
	case *mysql.QueryPacket:
		if msg != nil {
			return msg.Query
		}
	case *mysql.StmtPreparePacket:
		if msg != nil {
			return msg.Query
		}
	case *mysql.StmtExecutePacket:
		if msg != nil && decodeCtx != nil && decodeCtx.StmtIDToQuery != nil {
			return decodeCtx.StmtIDToQuery[msg.StatementID]
		}
	}
	return ""
}

// recordedStatementOf returns the SQL text of a recorded single-request mock
// (falling back to resolved when the packet carries no SQL of its own).
func recordedStatementOf(mock *models.Mock, resolved string) string {
	if resolved != "" {
		return resolved
	}
	if mock == nil || len(mock.Spec.MySQLRequests) != 1 {
		return ""
	}
	req := &mock.Spec.MySQLRequests[0]
	switch msg := req.Message.(type) {
	case *mysql.QueryPacket:
		if msg != nil {
			return msg.Query
		}
	case *mysql.StmtPreparePacket:
		if msg != nil {
			return msg.Query
		}
	case *mysql.StmtExecutePacket:
		return req.StoredQuery()
	}
	return ""
}

// sensitiveDiffValueRedactor builds the pre-cut scalar redaction predicate for
// matcher.JSONFieldDiffsWithTypeStrictRedacted: it redacts credential-shaped
// values, uncut sensitive SQL literals (including >96-byte and escaped
// literals), and unparseable sensitive SQL texts BEFORE 96-byte truncation.
func sensitiveDiffValueRedactor(liveRaw, recRaw string, cache *missSlotCache) func(string) bool {
	var (
		sensitiveLits      map[string]bool
		unparseableQueries map[string]bool
	)
	for _, raw := range []string{liveRaw, recRaw} {
		if raw == "" {
			continue
		}
		id := sqlStatementIdentity(raw)
		st := slotsFor(cache, id)
		if st.unparseable {
			if unparseableQueries == nil {
				unparseableQueries = make(map[string]bool, 4)
			}
			unparseableQueries[raw] = true
			unparseableQueries[id] = true
		}
		if len(st.literalVals) > 0 {
			if sensitiveLits == nil {
				sensitiveLits = make(map[string]bool, len(st.literalVals))
			}
			for _, v := range st.literalVals {
				if v != "" {
					sensitiveLits[v] = true
				}
			}
		}
	}
	if len(sensitiveLits) == 0 && len(unparseableQueries) == 0 {
		return looksLikeSecretOrSensitiveJSON
	}
	return func(raw string) bool {
		if raw == "" {
			return false
		}
		if looksLikeSecretOrSensitiveJSON(raw) {
			return true
		}
		if unparseableQueries[raw] {
			return true
		}
		return sensitiveLits[raw]
	}
}

// params is params with each value at a sensitive marker redacted: a copy
// when any is.
func (sv sensitiveValues) params(params []mysql.Parameter) []mysql.Parameter {
	var out []mysql.Parameter
	for i := range params {
		if (!sv.allMarkers && !sv.markers[i]) || params[i].Name != "" || params[i].Value == nil {
			continue
		}
		if out == nil {
			out = make([]mysql.Parameter, len(params))
			copy(out, params)
		}
		out[i].Value = valueRedacted
	}
	if out == nil {
		return params
	}
	return out
}

// fieldDiffs redacts, in place, both values of each of diffs that holds a
// sensitive value: a bound value's at a sensitive marker (any field under
// body.parameters.N other than name/type/unsigned, including $bin/$ts
// envelopes), a literal's at a sensitive literal position or matching a
// sensitive literal (body.query.literals.N), a whole statement (body.query),
// and any credential-shaped value as a backstop.
func (sv sensitiveValues) fieldDiffs(diffs []models.MockFieldDiff) []models.MockFieldDiff {
	redactBoth := func(d *models.MockFieldDiff) {
		if d.Expected != "" {
			d.Expected = valueRedacted
		}
		if d.Actual != "" {
			d.Actual = valueRedacted
		}
	}
	for i := range diffs {
		d := &diffs[i]
		switch {
		case d.Path == "body.query":
			if d.Expected != "" && d.Expected != valueRedacted {
				d.Expected = mismatch.ScrubSecretsInText(redactSensitiveLiteralsWith(sv.slotCache, d.Expected))
			}
			if d.Actual != "" && d.Actual != valueRedacted {
				d.Actual = mismatch.ScrubSecretsInText(redactSensitiveLiteralsWith(sv.slotCache, d.Actual))
			}
		case d.Path == "body.query.template":
			if sv.allLiterals {
				redactBoth(d)
			}
		case strings.HasPrefix(d.Path, "body.query.literals."):
			idx, err := strconv.Atoi(strings.TrimPrefix(d.Path, "body.query.literals."))
			if sv.allLiterals || (err == nil && sv.literalIdxs[idx]) || sv.literals[d.Expected] || sv.literals[d.Actual] {
				redactBoth(d)
			}
		case d.Path == "body.query.comments":
			if d.Expected != "" {
				d.Expected = mismatch.ScrubSecretsInText(d.Expected)
			}
			if d.Actual != "" {
				d.Actual = mismatch.ScrubSecretsInText(d.Actual)
			}
		case strings.HasPrefix(d.Path, "body.parameters."):
			idx, field, _ := strings.Cut(strings.TrimPrefix(d.Path, "body.parameters."), ".")
			// Everything under the parameter other than its name, type and
			// unsigned flag is its value, an enveloped one ($bin, $ts) included.
			if n, err := strconv.Atoi(idx); err == nil && field != "name" && field != "type" && field != "unsigned" && (sv.allMarkers || sv.markers[n]) {
				redactBoth(d)
			}
		}
		// Value-shape and JSON-key backstop (also applied pre-cut via JSONFieldDiffsWithTypeStrictRedacted).
		isTypeChanged := d.Kind == models.DiffKindTypeChanged
		d.Expected = mismatch.RedactDiffValue(d.Expected, isTypeChanged, false, looksLikeSecretOrSensitiveJSON)
		d.Actual = mismatch.RedactDiffValue(d.Actual, isTypeChanged, false, looksLikeSecretOrSensitiveJSON)
	}
	return diffs
}

// redactSensitiveLiterals is sql with each sensitive literal redacted using
// m's per-miss slot cache.
func (m *mockMiss) redactSensitiveLiterals(sql string) string {
	return redactSensitiveLiteralsWith(m.ensureSlotCache(), sql)
}

// redactSensitiveLiteralsWith is redactSensitiveLiterals backed by cache.
func redactSensitiveLiteralsWith(cache *missSlotCache, sql string) string {
	st := slotsFor(cache, sql)
	if len(st.slots) == 0 {
		return sql
	}
	var b strings.Builder
	last := 0
	for _, s := range st.slots {
		if s.marker >= 0 {
			continue
		}
		if last == 0 {
			b.Grow(len(sql))
		}
		b.WriteString(sql[last:s.start])
		b.WriteByte('\'')
		b.WriteString(valueRedacted)
		b.WriteByte('\'')
		last = s.end
	}
	if last == 0 {
		return sql
	}
	b.WriteString(sql[last:])
	return b.String()
}
