// The whole-request view of a MySQL miss report: the recorded command of the
// recording the report names, beside the live command, as the dashboard's
// side-by-side view and the CLI's request diff read them
// (models.MockMismatchReport.ClosestMockReq and ReceivedReq).

package replayer

import (
	"fmt"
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
	sensitive := m.sensitiveFor(req.Message, decodeCtx).markers
	liveSQL, liveWhole := places.statementLine(live)
	if !recOK {
		return "", places.rendered(live, liveSQL, sensitive)
	}
	recSQL, recWhole := places.statementLine(recorded)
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
func (p redactedPlaces) rendered(c shownCommand, statement string, sensitive map[int]bool) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(c.cmdType + " " + statement))
	shown := p.liveParams(c.params)
	for i, prm := range shown {
		if i == maxRenderedParams {
			fmt.Fprintf(&b, "\nparams not shown: %d", len(shown)-i)
			break
		}
		if sensitive[i] && prm.Name == "" && prm.Value != nil {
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
// on one line.
func (p redactedPlaces) statementLine(c shownCommand) (shown, whole string) {
	if c.statement == "" {
		return c.unknown, c.unknown
	}
	whole = redactSensitiveLiterals(p.liveStatement(sqlStatementIdentity(c.statement)))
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
// for one that looks like a credential, its line breaks written out, cut at
// maxRenderedValue bytes. size is the value's length when it is cut, else 0.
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
	if len(s) > maxScannedValue {
		s = s[:maxScannedValue]
	}
	if s != valueRedacted && mismatch.LooksLikeSecretValue(s) {
		return valueRedacted, 0
	}
	s = valueBreaks.Replace(s)
	if size <= maxRenderedValue && len(s) <= maxRenderedValue {
		return s, 0
	}
	return truncate(s, maxRenderedValue), size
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

// Which column a value is bound to is read off the statement before it, the
// way the HTTP view reads a key name (mismatch.IsSensitiveKey), within
// columnWindow bytes:
//   - comparedTo: `col = ?`, the other comparisons and LIKE, which also reads
//     SET col = ? of an UPDATE;
//   - comparedToCall: the values of a call compared so, `col = SHA2(?, 256)`;
//   - inList: the values of `col IN (?, ?, …)`;
//   - insertColumns: the column list of an INSERT or a REPLACE, whose VALUES
//     tuples bind their values to the columns by position.
const columnWindow = 256

var (
	comparedTo     = regexp.MustCompile("(?i)`?([a-z_][a-z0-9_$]*)`?\\s*(?:<=>|!=|<>|<=|>=|=|<|>|\\blike)\\s*$")
	comparedToCall = regexp.MustCompile("(?i)`?([a-z_][a-z0-9_$]*)`?\\s*(?:<=>|!=|<>|<=|>=|=|<|>|\\blike)\\s*[a-z_][a-z0-9_.]*\\s*$")
	inList         = regexp.MustCompile("(?i)`?([a-z_][a-z0-9_$]*)`?\\s+in\\s*$")
	insertColumns  = regexp.MustCompile(`(?is)^\s*(?:insert|replace)\b[^(]*\(([^()]*)\)\s*values?\s*`)
)

// boundSlot is a place of a statement a value is bound to: a ? marker, the
// marker'th of the statement, or a literal written there (marker -1).
type boundSlot struct {
	start, end int
	marker     int
}

// boundSlots are the ? markers and the literals of sql, in order, and the
// text the columns before them are read from: sql with its literals and
// comments blanked out, so a marker or a name written inside one is never
// read. ok is false when sql cannot be read (readSQLLiterals).
func boundSlots(sql string) (slots []boundSlot, blank string, ok bool) {
	lits, ok := readSQLLiterals(sql)
	if !ok {
		return nil, "", false
	}
	b := []byte(sql)
	var literals []boundSlot
	for _, t := range lits.tokens {
		for i := t.start; i < t.end; i++ {
			b[i] = ' '
		}
		if !t.comment {
			literals = append(literals, boundSlot{start: t.start, end: t.end, marker: -1})
		}
	}
	blank = string(b)
	marker := 0
	for i := 0; i < len(blank); i++ {
		for len(literals) > 0 && literals[0].start <= i {
			slots = append(slots, literals[0])
			literals = literals[1:]
		}
		if blank[i] == '?' {
			slots = append(slots, boundSlot{start: i, end: i + 1, marker: marker})
			marker++
		}
	}
	return append(slots, literals...), blank, true
}

// The slots of a statement sensitiveSlots reads: every ? marker (MySQL binds
// at most 65535 values), and the literals of its first maxSensitiveLiteralAt
// bytes, which hold every literal a report shows (the view's statement line,
// Diff, ActualSummary) and those of any sane statement's field diffs.
const maxSensitiveLiteralAt = 64 << 10

// sensitiveSlots are the slots of sql bound to a column whose name marks a
// credential, of those it reads. sql is read once, left to right,
// keeping which column each open parenthesis binds its values to: an
// INSERT's VALUES tuple, by position; an IN list, or a call compared with a
// column, that column; a call within one, the column of the one around it.
func sensitiveSlots(sql string) []boundSlot {
	slots, blank, ok := boundSlots(sql)
	if !ok || len(slots) == 0 {
		return nil
	}
	var columns []string
	valuesAt := -1
	if m := insertColumns.FindStringSubmatchIndex(blank); m != nil {
		for _, c := range strings.Split(blank[m[2]:m[3]], ",") {
			columns = append(columns, strings.Trim(strings.TrimSpace(c), "`"))
		}
		valuesAt = m[1]
	}
	type frame struct {
		column string // the column the values within bind to, if known
		tuple  bool   // a tuple of an INSERT's VALUES: pos says the column
		pos    int
		// call is set for the arguments of a call bound to column: a number
		// written there is an argument of the call (SHA2(?, 256)), not the
		// value.
		call bool
	}
	var (
		stack []frame
		out   []boundSlot
		next  int
	)
	window := func(i int) string { return blank[max(0, i-columnWindow):i] }
	for i := 0; i < len(blank) && next < len(slots); i++ {
		if s := slots[next]; s.start == i {
			next++
			if s.marker < 0 && s.start > maxSensitiveLiteralAt {
				continue
			}
			col := ""
			if m := comparedTo.FindStringSubmatch(window(i)); m != nil {
				col = m[1]
			} else if n := len(stack); n > 0 {
				top := stack[n-1]
				switch {
				case top.tuple:
					if top.pos < len(columns) {
						col = columns[top.pos]
					}
				case top.call && s.marker < 0 && numberAt(sql, s.start):
				default:
					col = top.column
				}
			}
			if col != "" && mismatch.IsSensitiveKey(col) {
				out = append(out, s)
			}
			continue
		}
		switch blank[i] {
		case '(':
			var f frame
			n := len(stack)
			switch {
			case valuesAt >= 0 && i >= valuesAt && n == 0:
				f.tuple = true
			case n > 0 && stack[n-1].tuple:
				if p := stack[n-1].pos; p < len(columns) {
					f.column, f.call = columns[p], true
				}
			default:
				if m := inList.FindStringSubmatch(window(i)); m != nil {
					f.column = m[1]
				} else if m := comparedToCall.FindStringSubmatch(window(i)); m != nil {
					f.column, f.call = m[1], true
				} else if n > 0 {
					f.column, f.call = stack[n-1].column, stack[n-1].column != ""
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
	return out
}

// numberAt reports whether the literal of sql at start is a number.
func numberAt(sql string, start int) bool {
	return start < len(sql) && strings.IndexByte("0123456789.-+", sql[start]) >= 0
}

// sensitiveValues are what a miss's report hides because the column they
// are bound to marks a credential (sensitiveSlots), read off the live
// statement and the statements of the recording the miss names: the
// positions of bound values (markers), and the literals written there
// (literals, as written and unquoted). Every field of the report hides them:
// the whole-request view, Diff and ActualSummary (liveCommand), and
// FieldDiffs.
type sensitiveValues struct {
	markers  map[int]bool
	literals map[string]bool
}

// sensitiveFor is m's sensitiveValues for the live command msg, read once a
// miss.
func (m *mockMiss) sensitiveFor(msg any, decodeCtx *wire.DecodeContext) sensitiveValues {
	if m.sensitive != nil {
		return *m.sensitive
	}
	sv := sensitiveValues{markers: map[int]bool{}, literals: map[string]bool{}}
	read := map[string]bool{"": true}
	for _, sql := range []string{liveSQLOf(msg, decodeCtx), m.closest.statement, m.closestQuery} {
		if read[sql] {
			continue
		}
		read[sql] = true
		for _, slot := range sensitiveSlots(sql) {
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

// params is params with each value at a sensitive marker redacted: a copy
// when any is.
func (sv sensitiveValues) params(params []mysql.Parameter) []mysql.Parameter {
	var out []mysql.Parameter
	for i := range params {
		if !sv.markers[i] || params[i].Name != "" || params[i].Value == nil {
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
// sensitive value: a bound value's at a sensitive marker
// (body.parameters.N.value), a literal's that is a sensitive literal
// (body.query.literals.N), and each sensitive literal of a whole statement
// (body.query).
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
			d.Expected, d.Actual = redactSensitiveLiterals(d.Expected), redactSensitiveLiterals(d.Actual)
		case strings.HasPrefix(d.Path, "body.query.literals."):
			if sv.literals[d.Expected] || sv.literals[d.Actual] {
				redactBoth(d)
			}
		case strings.HasPrefix(d.Path, "body.parameters."):
			idx, field, _ := strings.Cut(strings.TrimPrefix(d.Path, "body.parameters."), ".")
			if n, err := strconv.Atoi(idx); err == nil && field == "value" && sv.markers[n] {
				redactBoth(d)
			}
		}
	}
	return diffs
}

// redactSensitiveLiterals is sql with each literal bound to a column whose
// name marks a credential redacted.
func redactSensitiveLiterals(sql string) string {
	var b strings.Builder
	last := 0
	for _, s := range sensitiveSlots(sql) {
		if s.marker >= 0 {
			continue
		}
		b.WriteString(sql[last:s.start] + "'" + valueRedacted + "'")
		last = s.end
	}
	if last == 0 {
		return sql
	}
	b.WriteString(sql[last:])
	return b.String()
}
