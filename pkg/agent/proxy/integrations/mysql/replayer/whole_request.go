// The whole-request view of a MySQL miss report: the recorded command of the
// recording the report names, beside the live command, as the dashboard's
// side-by-side view and the CLI's request diff read them
// (models.MockMismatchReport.ClosestMockReq and ReceivedReq).

package replayer

import (
	"fmt"
	"hash/maphash"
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
// bytes, and a query attribute's name is cut at maxRenderedName.
const (
	maxRenderedStatement = 4096
	maxRenderedParams    = 64
	maxRenderedValue     = 256
	maxRenderedName      = 64
)

// differsMark ends the live line of a value that differs from the
// recording's where the view does not show the difference (hiddenDiffs).
const differsMark = " (differs from the recording)"

// shownCommand is a MySQL command as the view takes it: its type, its
// statement, and its bound values (an EXECUTE's) or query attributes (a
// COM_QUERY's). A recorded command keeps no query attribute's value
// (recordedShown): attrSums holds, by position, the fingerprint of each one
// that is not NULL.
type shownCommand struct {
	cmdType   string
	statement string
	params    []mysql.Parameter
	attrSums  map[int]uint64
}

// sameValue reports whether v is c's i-th value: by its fingerprint for a
// query attribute, whose value c does not keep.
func (c shownCommand) sameValue(i int, v any) bool {
	if sum, ok := c.attrSums[i]; ok {
		return v != nil && sum == attrSum(v)
	}
	return valueText(c.params[i].Value) == valueText(v)
}

// attrSeed keys the fingerprints of recorded query attributes' values. A
// miss never keeps such a value, as its name may be what makes it a secret
// (executeForLog), and its fingerprint cannot be read back without the seed,
// which this process alone holds and never writes.
var attrSeed = maphash.MakeSeed()

// attrSum is the fingerprint of a query attribute's value v.
func attrSum(v any) uint64 { return maphash.String(attrSeed, valueText(v)) }

// wholeRequests is the pair the view shows: the recorded command of the
// recording the report names (closest) beside the live command req
// (received). It is rendered when the report is built, with the miss's
// places as they stand then, the places matchCommand widens for a restaged
// test set included, so the two sides are always redacted alike.
//
// received is "" for a command the view does not show (liveShown). closest
// is "" when the report names no recording, or none the view can show
// (recordedShown, which matchCommand took it by), or when the two render
// alike: what differs is then
// something the view does not show (the window the call fell in, the test
// that owns the recording), and the report's Diff and FieldDiffs name it.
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
	if !recOK {
		return "", places.rendered(live, hiddenDiff{})
	}
	received = places.rendered(live, hiddenDiffs(places, recorded, live.params))
	closest = places.rendered(recorded, hiddenDiff{})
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
// statement shown with another's values would be a command no one sent.
func recordedShown(mock *models.Mock, statement, liveType string) (shownCommand, bool) {
	if mock == nil {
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
	}
	c.statement = statement
	return c, c.statement != "" || len(c.params) > 0
}

// keepParams keeps a copy of the recorded values params on c, each query
// attribute's value masked and fingerprinted (attrSums).
func (c *shownCommand) keepParams(params []mysql.Parameter) {
	c.params = make([]mysql.Parameter, len(params))
	copy(c.params, params)
	for i := range c.params {
		if c.params[i].Name == "" || c.params[i].Value == nil {
			continue
		}
		if c.attrSums == nil {
			c.attrSums = make(map[int]uint64)
		}
		c.attrSums[i] = attrSum(c.params[i].Value)
		c.params[i].Value = maskedAttributeValue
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

// rendered is c as the view shows it, by p: its type and statement on the
// first line, then each bound value or query attribute on a line of its own,
// "param N: value (TYPE)" and "attribute NAME: [masked] (TYPE)". The view
// lays the recorded command beside the live one line by line, so the clause
// or the value that differs is the one it marks, and the CLI reads the first
// line as a request line and the others as its fields (parseRenderedRequest).
// So no line break is kept: a statement's are its layout, shown as spaces; a
// value's are data, shown as \n. A value the recording redacted, or one that
// looks like a credential (mismatch.LooksLikeSecretValue), reads (redacted),
// and so does a credential written into the statement. hidden marks the
// values that differ from the recording's where the view does not show it.
func (p redactedPlaces) rendered(c shownCommand, hidden hiddenDiff) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(c.cmdType + " " + p.shownSQL(c.statement)))
	shown := p.liveParams(c.params)
	for i, prm := range shown {
		if i == maxRenderedParams {
			fmt.Fprintf(&b, "\nparams not shown: %d", len(shown)-i)
			if hidden.beyond {
				b.WriteString(differsMark)
			}
			break
		}
		b.WriteString("\n" + paramLine(i, prm))
		if hidden.at[i] {
			b.WriteString(differsMark)
		}
	}
	return b.String()
}

// shownSQL is the statement sql as the view shows it: redacted by p, with
// any credential written into it redacted, on one line, and cut at
// maxRenderedStatement bytes.
func (p redactedPlaces) shownSQL(sql string) string {
	s := mismatch.ScrubSecretsInText(p.liveStatement(sqlStatementIdentity(sql)))
	return truncate(layoutBreaks.Replace(s), maxRenderedStatement)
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
		// A query attribute: its name, not its value's shape, may be what
		// makes it a secret (executeForLog), so its value is never shown.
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
func shownValue(v any) (shown string, size int) {
	if v == nil {
		return "NULL", 0
	}
	s := fmt.Sprintf("%v", v)
	if s != valueRedacted && mismatch.LooksLikeSecretValue(s) {
		return valueRedacted, 0
	}
	s = valueBreaks.Replace(s)
	if len(s) > maxRenderedValue {
		return truncate(s, maxRenderedValue), len(s)
	}
	return s, 0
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

// hiddenDiff marks the live values that differ from the recording's where
// the view does not show the difference: at, by position, a query
// attribute's value (shown masked) or a value differing past the bytes shown
// of it; beyond, one past the values shown.
type hiddenDiff struct {
	at     map[int]bool
	beyond bool
}

// hiddenDiffs is the hiddenDiff of the live values against the recorded
// command's, by p. A place the recording redacted is never marked: the live
// value there always differs from the placeholder the recording holds, and
// is no difference.
func hiddenDiffs(p redactedPlaces, recorded shownCommand, live []mysql.Parameter) hiddenDiff {
	var h hiddenDiff
	for i := 0; i < len(recorded.params) && i < len(live); i++ {
		if p.everyParam || p.params[i] {
			continue
		}
		r, l := recorded.params[i], live[i]
		if recorded.sameValue(i, l.Value) {
			continue
		}
		if i >= maxRenderedParams {
			h.beyond = true
			continue
		}
		if paramLine(i, r) != paramLine(i, l) {
			continue // the view shows this difference
		}
		if h.at == nil {
			h.at = make(map[int]bool)
		}
		h.at[i] = true
	}
	return h
}

// valueText is a bound value whole, as two of them are compared.
func valueText(v any) string {
	if v == nil {
		return "NULL"
	}
	return fmt.Sprintf("%v", v)
}
