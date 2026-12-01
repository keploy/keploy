// The whole-request view of a MySQL miss report: the recorded command of the
// recording the report names, beside the live command, as the dashboard's
// side-by-side view and the CLI's request diff read them
// (models.MockMismatchReport.ClosestMockReq and ReceivedReq).
//
// Fail-closed by construction: MySQL miss reports NEVER emit literal or
// parameter values on any surface (ReceivedReq, ClosestMockReq, Diff,
// ActualSummary, FieldDiffs, logs, or CLI). Instead they report:
//   - statement shape with every literal and comment masked;
//   - per-parameter / per-literal / per-attribute type, byte length, and
//     same-as-recorded vs differs-from-recorded status (computed via SHA-256
//     digests without retaining raw values);
//   - for JSON documents within the scan bound, key paths with all scalar
//     values masked and an equal/differs marker per path.

package replayer

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
	"unsafe"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

// The bounds of the whole-request view, so a blob, a bulk INSERT or a
// multi-row statement cannot flood the report: the masked statement shape is
// cut at maxRenderedStatement bytes, at most maxRenderedParams bound values
// and maxRenderedLiterals inline literals are listed individually, a query
// attribute or JSON key name is cut at maxRenderedName, and JSON key
// extraction only runs on documents up to maxJSONScanBytes.
const (
	maxRenderedStatement   = 4096
	maxRenderedParams      = 64
	maxRenderedLiterals    = 64
	maxRenderedName        = 64
	maxJSONScanBytes       = 4096
	maxJSONDepth           = 16
	maxJSONPaths           = 32
	maxRenderedJSONSummary = 512
	maxSummaryParams       = 16
)

// Standard markers used in MySQL miss reports.
const (
	pastCutMark         = " (differs past what is shown)"
	statementNotKnown   = "(statement not known)"
	maskedValueToken    = "<masked>"
	sameAsRecorded      = "same as recorded"
	differsFromRecorded = "differs from recorded"
	redactedInRecording = "redacted in the recording"
)

// layoutBreaks turns a statement's line breaks into spaces, valueBreaks a
// metadata name's into the two characters that write them.
var (
	layoutBreaks = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ")
	valueBreaks  = strings.NewReplacer("\r", `\r`, "\n", `\n`)
)

// shownCommand is a MySQL command captured for the miss report's whole-request
// view. It NEVER stores raw SQL text, raw literal values, or raw parameter
// values: only the masked statement shape, types, byte lengths, JSON key
// skeletons, and SHA-256 digests used for same-vs-differs comparison.
type shownCommand struct {
	cmdType       string
	statement     string
	hasStatement  bool
	statementCut  bool
	shapeHash     [32]byte
	rawSQLHash    [32]byte
	literals      []shownLiteral
	extraLiterals int
	extraLitHash  [32]byte
	literalsSafe  bool
	params        []shownParam
	extraParams   int
	extraPrmHash  [32]byte
}

// shownLiteral holds value-free metadata for a single inline SQL literal.
type shownLiteral struct {
	kind    string // "str", "num", "hex", "bit"
	byteLen int
	digest  [32]byte
	json    *maskedJSON
}

// shownParam holds value-free metadata for a bound parameter, query attribute,
// or COM_STMT_SEND_LONG_DATA chunk.
type shownParam struct {
	name       string // non-empty for query attributes
	typeCode   uint16
	unsigned   bool
	isNull     bool
	isLongData bool
	paramID    uint16 // used when isLongData is true
	byteLen    int
	digest     [32]byte
	json       *maskedJSON
}

// maskedJSON holds value-free structure metadata for a parsed JSON document:
// sorted key paths, scalar kinds, string byte lengths, and SHA-256 leaf
// digests (never scalar values).
type maskedJSON struct {
	rootKind       string // "obj" or "arr"
	entries        []maskedJSONEntry
	extraPaths     int
	extraPathsHash [32]byte
}

type maskedJSONEntry struct {
	path    string
	kind    string // "str", "num", "bool", "null", "obj", "arr", "nested"
	byteLen int    // >= 0 for "str", else -1
	digest  [32]byte
}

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

// renderRedaction identifies the places of a command that the recording
// obfuscated, so the whole-request view labels them "redacted in the
// recording" without a misleading same/differs marker.
type renderRedaction struct {
	whole      bool
	allLits    bool
	lits       map[int]bool
	everyParam bool
	params     map[int]bool
	data       bool
}

func (r renderRedaction) literalRedacted(i int) bool {
	return r.allLits || r.lits[i]
}

func (r renderRedaction) hasRedactedLitPast(limit int) bool {
	if r.allLits {
		return true
	}
	for idx := range r.lits {
		if idx >= limit {
			return true
		}
	}
	return false
}

func (r renderRedaction) paramRedacted(prm shownParam, posIdx int) bool {
	if prm.isLongData {
		return r.data
	}
	if prm.name != "" {
		return false
	}
	return r.everyParam || r.params[posIdx]
}

func (r renderRedaction) hasRedactedParamPast(limit int) bool {
	if r.everyParam {
		return true
	}
	for idx := range r.params {
		if idx >= limit {
			return true
		}
	}
	return false
}

func buildRenderRedaction(places redactedPlaces, req mysql.Request, live shownCommand) renderRedaction {
	r := renderRedaction{
		whole:      places.whole,
		allLits:    places.statement,
		everyParam: places.everyParam,
		params:     places.params,
		data:       places.data,
	}
	if r.whole || r.allLits || len(places.literals) == 0 {
		return r
	}
	var rawSQL string
	switch msg := req.Message.(type) {
	case *mysql.QueryPacket:
		if msg != nil {
			rawSQL = msg.Query
		}
	case *mysql.StmtPreparePacket:
		if msg != nil {
			rawSQL = msg.Query
		}
	}
	if rawSQL == "" {
		return r
	}
	id := sqlStatementIdentity(rawSQL)
	if extractQueryShape(id).template != places.template {
		r.allLits = true
		return r
	}
	lits, ok := readSQLLiterals(id)
	if !ok || !lits.matched {
		r.allLits = true
		return r
	}
	written := make([]sqlToken, 0, len(lits.parsed))
	for _, tok := range lits.tokens {
		if !tok.comment {
			written = append(written, tok)
		}
	}
	if len(written) != len(lits.parsed) || len(written) != len(live.literals)+live.extraLiterals {
		r.allLits = true
		return r
	}
	inOrder := true
	for i, tok := range written {
		if tok.val != lits.parsed[i] {
			inOrder = false
			break
		}
	}
	if inOrder {
		r.lits = places.literals
		return r
	}
	hidden := make(map[string]bool, len(places.literals))
	for i, v := range lits.parsed {
		if places.literals[i] {
			hidden[v] = true
		}
	}
	r.lits = make(map[int]bool, len(places.literals))
	for i, tok := range written {
		if hidden[tok.val] {
			r.lits[i] = true
		}
	}
	return r
}

// wholeRequests renders the recorded command of the recording the report names
// (closest) beside the live command req (received), without printing any SQL
// literal or parameter value.
//
// received is "" for a command the view does not show (liveShown). closest is
// "" when the report names no recording, or none the view can show, or when
// both sides render identically.
func (m *mockMiss) wholeRequests(req mysql.Request, decodeCtx *wire.DecodeContext) (closest, received string) {
	live, ok := liveShown(req, decodeCtx)
	if !ok {
		return "", ""
	}
	red := buildRenderRedaction(m.places, req, live)
	if !m.closestOK {
		return "", renderShownCommand(live, nil, true, red)
	}
	rec := m.closest
	received = renderShownCommand(live, &rec, true, red)
	closest = renderShownCommand(rec, &live, false, red)
	if closest == received {
		return "", received
	}
	return closest, received
}

// liveShown captures the live command req into a value-free shownCommand.
func liveShown(req mysql.Request, decodeCtx *wire.DecodeContext) (shownCommand, bool) {
	var c shownCommand
	if req.Header != nil {
		c.cmdType = req.Header.Type
	}
	switch msg := req.Message.(type) {
	case *mysql.QueryPacket:
		if msg != nil {
			c.captureStatement(msg.Query, true)
			c.captureParams(msg.Parameters)
		}
	case *mysql.StmtPreparePacket:
		if msg != nil {
			c.captureStatement(msg.Query, true)
		}
	case *mysql.StmtExecutePacket:
		if msg != nil {
			stmt := ""
			if decodeCtx != nil && decodeCtx.StmtIDToQuery != nil {
				stmt = decodeCtx.StmtIDToQuery[msg.StatementID]
			}
			if stmt != "" {
				c.captureStatement(stmt, false)
			} else {
				c.statement = statementNotKnown
			}
			c.captureParams(msg.Parameters)
		}
	case *mysql.StmtSendLongDataPacket:
		if msg != nil {
			c.params = []shownParam{makeLongDataParam(msg.ParameterID, msg.Data)}
		}
	}
	return c, c.hasStatement || len(c.params) > 0 || c.extraParams > 0
}

// recordedShown captures the recorded command of mock paired with liveType
// into a value-free shownCommand. ok is false when mock is nil, shows nothing,
// holds several commands of liveType, or is a legacy recording that glued a
// query attribute value onto the SQL text.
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
			if statement == "" {
				statement = msg.Query
			}
			c.captureStatement(statement, true)
			c.captureParams(msg.Parameters)
		}
	case *mysql.StmtPreparePacket:
		if msg != nil {
			if statement == "" {
				statement = msg.Query
			}
			c.captureStatement(statement, true)
		}
	case *mysql.StmtExecutePacket:
		if msg != nil {
			c.captureParams(msg.Parameters)
		}
		if statement == "" {
			statement = req.StoredQuery()
		}
		if statement != "" {
			c.captureStatement(statement, false)
		} else {
			c.statement = statementNotKnown
		}
	case *mysql.StmtSendLongDataPacket:
		if msg != nil {
			c.params = []shownParam{makeLongDataParam(msg.ParameterID, msg.Data)}
		}
	}
	return c, c.hasStatement || len(c.params) > 0 || c.extraParams > 0
}

func (c *shownCommand) captureStatement(raw string, extractLits bool) {
	if raw == "" {
		return
	}
	id := sqlStatementIdentity(raw)
	c.hasStatement = true
	c.statement, c.statementCut, c.shapeHash = maskSQLShape(id, maxRenderedStatement)
	c.rawSQLHash = sha256String(id)
	if extractLits {
		c.literals, c.extraLiterals, c.extraLitHash, c.literalsSafe = extractShownLiterals(id)
	}
}

func (c *shownCommand) captureParams(params []mysql.Parameter) {
	if len(params) == 0 {
		return
	}
	limit := min(len(params), maxRenderedParams)
	c.params = make([]shownParam, 0, limit)
	for i := 0; i < limit; i++ {
		c.params = append(c.params, makeShownParam(params[i]))
	}
	if len(params) > limit {
		c.extraParams = len(params) - limit
		h := sha256.New()
		var hdr [8]byte
		for i := limit; i < len(params); i++ {
			sp := makeShownParam(params[i])
			binary.BigEndian.PutUint16(hdr[0:2], sp.typeCode)
			if sp.unsigned {
				hdr[2] = 1
			} else {
				hdr[2] = 0
			}
			if sp.isNull {
				hdr[3] = 1
			} else {
				hdr[3] = 0
			}
			binary.BigEndian.PutUint32(hdr[4:8], uint32(len(sp.name)))
			_, _ = h.Write(hdr[:])
			_, _ = io.WriteString(h, sp.name)
			_, _ = h.Write(sp.digest[:])
		}
		copy(c.extraPrmHash[:], h.Sum(nil))
	}
}

func makeShownParam(p mysql.Parameter) shownParam {
	sp := shownParam{
		name:     sanitizeMetaName(p.Name),
		typeCode: p.Type,
		unsigned: p.Unsigned,
		isNull:   p.Value == nil,
		byteLen:  paramByteLen(p.Value),
		digest:   hashParamValue(p.Value),
	}
	if !sp.isNull {
		if raw, ok := paramTextForJSON(p.Value); ok {
			sp.json = parseMaskedJSON(raw)
		}
	}
	return sp
}

func makeLongDataParam(paramID uint16, data []byte) shownParam {
	sp := shownParam{
		isLongData: true,
		paramID:    paramID,
		byteLen:    len(data),
		digest:     sha256Bytes(data),
	}
	if len(data) > 0 && len(data) <= maxJSONScanBytes {
		sp.json = parseMaskedJSON(string(data))
	}
	return sp
}

// sanitizeMetaName cleans a query attribute or JSON key name: replaces line
// breaks, scrubs any secret-shaped token, and bounds to maxRenderedName bytes.
func sanitizeMetaName(name string) string {
	if name == "" {
		return ""
	}
	if mismatch.LooksLikeSecretValue(name) {
		return valueRedacted
	}
	cleaned := mismatch.ScrubSecretsInText(valueBreaks.Replace(name))
	return truncate(cleaned, maxRenderedName)
}

// renderShownCommand formats cmd as the multi-line whole-request view text.
// When other is non-nil, each parameter, attribute, and aligned literal is
// annotated with same-as-recorded / differs-from-recorded (and JSON documents
// carry per-path same/differs markers). Unchanged fields render identically on
// both sides so CLI printCommandDiff omits them; changed fields carry the
// differs marker on the live side so they always appear in the diff even when
// type and byte length match.
func renderShownCommand(cmd shownCommand, other *shownCommand, isLive bool, red renderRedaction) string {
	if red.whole {
		return strings.TrimSpace(cmd.cmdType + " " + valueRedacted)
	}
	var b strings.Builder
	stmt := cmd.statement
	if isLive && other != nil && cmd.hasStatement && other.hasStatement &&
		stmt == other.statement && (cmd.statementCut || other.statementCut) && cmd.shapeHash != other.shapeHash {
		stmt += pastCutMark
	}
	b.WriteString(strings.TrimSpace(cmd.cmdType + " " + stmt))

	// Render inline literals for COM_QUERY / COM_STMT_PREPARE.
	if cmd.hasStatement && (len(cmd.literals) > 0 || cmd.extraLiterals > 0 || !cmd.literalsSafe) {
		aligned := other != nil && cmd.literalsSafe && other.literalsSafe && cmd.shapeHash == other.shapeHash
		for i, lit := range cmd.literals {
			var otherLit *shownLiteral
			if aligned && i < len(other.literals) {
				otherLit = &other.literals[i]
			}
			b.WriteByte('\n')
			b.WriteString(formatLiteralLine(i, lit, otherLit, aligned, isLive, red.literalRedacted(i)))
		}
		if cmd.extraLiterals > 0 {
			b.WriteByte('\n')
			switch {
			case red.hasRedactedLitPast(len(cmd.literals)):
				fmt.Fprintf(&b, "literals not shown: %d (%s)", cmd.extraLiterals, redactedInRecording)
			case aligned && other.extraLiterals == cmd.extraLiterals && cmd.extraLitHash == other.extraLitHash:
				fmt.Fprintf(&b, "literals not shown: %d (%s)", cmd.extraLiterals, sameAsRecorded)
			case isLive && aligned:
				fmt.Fprintf(&b, "literals not shown: %d (%s)", cmd.extraLiterals, differsFromRecorded)
			default:
				fmt.Fprintf(&b, "literals not shown: %d", cmd.extraLiterals)
			}
		}
		if !cmd.literalsSafe && other != nil && cmd.shapeHash == other.shapeHash && cmd.rawSQLHash != other.rawSQLHash {
			b.WriteByte('\n')
			switch {
			case red.allLits:
				fmt.Fprintf(&b, "literals: %s (%s)", maskedValueToken, redactedInRecording)
			case isLive:
				fmt.Fprintf(&b, "literals: %s (%s)", maskedValueToken, differsFromRecorded)
			default:
				fmt.Fprintf(&b, "literals: %s", maskedValueToken)
			}
		}
	}

	// Pair positional params and named query attributes against other.
	var otherPos []shownParam
	var otherAttrs map[string][]shownParam
	if other != nil {
		otherPos = make([]shownParam, 0, len(other.params))
		for _, op := range other.params {
			if op.name != "" {
				if otherAttrs == nil {
					otherAttrs = make(map[string][]shownParam)
				}
				otherAttrs[op.name] = append(otherAttrs[op.name], op)
			} else {
				otherPos = append(otherPos, op)
			}
		}
	}
	posIdx := 0
	attrSeen := map[string]int{}
	for _, prm := range cmd.params {
		var op *shownParam
		var label string
		prmRedacted := false
		if prm.name != "" {
			occ := attrSeen[prm.name]
			attrSeen[prm.name] = occ + 1
			label = "attribute " + prm.name
			if list := otherAttrs[prm.name]; occ < len(list) {
				op = &list[occ]
			}
		} else {
			prmRedacted = red.paramRedacted(prm, posIdx)
			if prm.isLongData {
				label = fmt.Sprintf("param %d", int(prm.paramID)+1)
				if other != nil {
					for j := range otherPos {
						if otherPos[j].isLongData && otherPos[j].paramID == prm.paramID {
							op = &otherPos[j]
							break
						}
					}
				}
			} else {
				label = fmt.Sprintf("param %d", posIdx+1)
				if posIdx < len(otherPos) && !otherPos[posIdx].isLongData {
					op = &otherPos[posIdx]
				}
			}
			posIdx++
		}
		b.WriteByte('\n')
		b.WriteString(formatParamLine(label, prm, op, other != nil, isLive, prmRedacted))
	}
	if cmd.extraParams > 0 {
		b.WriteByte('\n')
		switch {
		case red.hasRedactedParamPast(posIdx):
			fmt.Fprintf(&b, "params not shown: %d (%s)", cmd.extraParams, redactedInRecording)
		case other != nil && other.extraParams == cmd.extraParams && cmd.extraPrmHash == other.extraPrmHash:
			fmt.Fprintf(&b, "params not shown: %d (%s)", cmd.extraParams, sameAsRecorded)
		case isLive && other != nil:
			fmt.Fprintf(&b, "params not shown: %d (%s)", cmd.extraParams, differsFromRecorded)
		default:
			fmt.Fprintf(&b, "params not shown: %d", cmd.extraParams)
		}
	}
	return b.String()
}

func formatLiteralLine(i int, lit shownLiteral, other *shownLiteral, aligned bool, isLive bool, redacted bool) string {
	if redacted {
		return fmt.Sprintf("literal %d: <%s> (%s)", i+1, lit.kind, redactedInRecording)
	}
	same := aligned && other != nil && lit.kind == other.kind && lit.digest == other.digest
	var valTok string
	if lit.json != nil {
		var otherJSON *maskedJSON
		if other != nil {
			otherJSON = other.json
		}
		valTok = renderMaskedJSON(lit.json, otherJSON, aligned && isLive, same)
	} else {
		valTok = "<" + lit.kind + ">"
	}
	meta := fmt.Sprintf("%d bytes", lit.byteLen)
	if aligned {
		if same {
			meta += ", " + sameAsRecorded
		} else if isLive {
			meta += ", " + differsFromRecorded
		}
	}
	return fmt.Sprintf("literal %d: %s (%s)", i+1, valTok, meta)
}

func formatParamLine(label string, prm shownParam, other *shownParam, hasOther bool, isLive bool, redacted bool) string {
	kind := paramKindLabel(prm)
	if redacted {
		if prm.isNull {
			return fmt.Sprintf("%s: NULL (%s, %s)", label, kind, redactedInRecording)
		}
		return fmt.Sprintf("%s: %s (%s, %s)", label, maskedValueToken, kind, redactedInRecording)
	}
	same := hasOther && other != nil && paramsMatch(prm, *other)
	var valTok string
	var meta string
	if prm.isNull {
		valTok = "NULL"
		meta = kind
	} else {
		if prm.json != nil {
			var otherJSON *maskedJSON
			if other != nil {
				otherJSON = other.json
			}
			valTok = renderMaskedJSON(prm.json, otherJSON, hasOther && isLive, same)
		} else {
			valTok = maskedValueToken
		}
		meta = fmt.Sprintf("%s, %d bytes", kind, prm.byteLen)
	}
	if hasOther {
		if same {
			meta += ", " + sameAsRecorded
		} else if isLive {
			meta += ", " + differsFromRecorded
		}
	}
	return fmt.Sprintf("%s: %s (%s)", label, valTok, meta)
}

func paramsMatch(a, b shownParam) bool {
	if a.isNull != b.isNull || a.isLongData != b.isLongData {
		return false
	}
	if a.isNull {
		return a.typeCode == b.typeCode && a.unsigned == b.unsigned
	}
	if a.isLongData {
		return a.paramID == b.paramID && a.byteLen == b.byteLen && a.digest == b.digest
	}
	return a.typeCode == b.typeCode && a.unsigned == b.unsigned && a.byteLen == b.byteLen && a.digest == b.digest
}

func paramKindLabel(prm shownParam) string {
	if prm.isLongData {
		return "LONG_DATA"
	}
	return paramTypeName(mysql.Parameter{Type: prm.typeCode, Unsigned: prm.unsigned})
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

// maskSQLShape renders sql's lexical shape on a single line with every literal
// replaced by a value-free kind token (<str>, <num>, <hex>, <bit>, distinct
// from prepared-statement ? placeholders) and every comment (including
// executable comments /*! ... */, /*M! ... */, /*T! ... */) masked, bounded to
// maxLen bytes. It never calls a SQL parser, so unparseable, multi-statement,
// DDL, PREPARE ... FROM, CALL, and adversarial SQL all fail closed in
// O(len(sql)) time with zero literal leakage.
func maskSQLShape(sql string, maxLen int) (shown string, cut bool, shapeHash [32]byte) {
	if sql == "" {
		return "", false, sha256String("")
	}
	var b strings.Builder
	if maxLen > 0 {
		b.Grow(min(len(sql), maxLen+16))
	} else {
		b.Grow(len(sql))
	}
	h := sha256.New()
	dropped := false
	write := func(s string) {
		_, _ = io.WriteString(h, s)
		if maxLen <= 0 || b.Len() <= maxLen+64 {
			b.WriteString(s)
		} else {
			dropped = true
		}
	}

	n := len(sql)
	for i := 0; i < n; {
		c := sql[i]
		switch {
		// Backquoted identifier: a name, not a value. If never closed, fail closed.
		case c == '`':
			end, closed := scanBacktick(sql, i)
			if !closed {
				write("`?")
				i = n
				continue
			}
			write(layoutBreaks.Replace(sql[i:end]))
			i = end

		// Prefixed string/hex/bit literal: x'...', X'...', b'...', B'...', n'...', N'...
		case (c == 'x' || c == 'X' || c == 'b' || c == 'B' || c == 'n' || c == 'N') &&
			i+1 < n && sql[i+1] == '\'' && (i == 0 || !isIdentByte(sql[i-1])):
			end, hasBSQuote, closed := scanQuotedDetailed(sql, i+1, '\'')
			tok := "<str>"
			switch c {
			case 'x', 'X':
				tok = "<hex>"
			case 'b', 'B':
				tok = "<bit>"
			}
			write(tok)
			if hasBSQuote || !closed {
				if hasBSQuote {
					write("...")
				}
				i = n
				continue
			}
			i = end

		// Single- or double-quoted literal. Under default sql_mode both are
		// string literals; masking both fails closed regardless of ANSI_QUOTES.
		case c == '\'' || c == '"':
			end, hasBSQuote, closed := scanQuotedDetailed(sql, i, c)
			write("<str>")
			if hasBSQuote || !closed {
				// Backslash before quote is ambiguous across NO_BACKSLASH_ESCAPES:
				// fail closed and withhold the rest of the statement.
				if hasBSQuote {
					write("...")
				}
				i = n
				continue
			}
			i = end

		// Block comment /* ... */, including executable comments (/*! ... */,
		// /*M! ... */, /*T! ... */) and /*+ ... */ hints. Executable comments
		// are parsed by MySQL/MariaDB/TiDB and may hold string literals
		// containing "*/", so fail closed immediately rather than trusting
		// strings.Index("*/").
		case c == '/' && i+1 < n && sql[i+1] == '*':
			if isExecutableSQLCommentAt(sql, i) {
				write("/*?*/...")
				i = n
				continue
			}
			if closeAt := strings.Index(sql[i+2:], "*/"); closeAt >= 0 {
				i += 2 + closeAt + 2
			} else {
				i = n
			}
			write("/*?*/")

		// Line comment: #... or MySQL-exact --<ws|ctrl|eof>...
		case isLineCommentAt(sql, i):
			if end := strings.IndexByte(sql[i:], '\n'); end >= 0 {
				i += end
			} else {
				i = n
			}

		// Numeric, hex (0x...), or bit (0b...) literal.
		case isNumericLiteralStart(sql, i):
			j := scanNumericOrPrefixed(sql, i)
			tok := "<num>"
			if sql[i] == '0' && i+1 < n {
				switch sql[i+1] {
				case 'x', 'X':
					tok = "<hex>"
				case 'b', 'B':
					tok = "<bit>"
				}
			}
			write(tok)
			i = j

		// Leading-dot decimal literal (.5).
		case c == '.' && i+1 < n && sql[i+1] >= '0' && sql[i+1] <= '9' && (i == 0 || !isIdentByte(sql[i-1])):
			j := scanNumericLiteral(sql, i+1)
			for j < n && isIdentByte(sql[j]) {
				j++
			}
			write("<num>")
			i = j

		// Collapse layout line breaks into a single space.
		case c == '\r' && i+1 < n && sql[i+1] == '\n':
			write(" ")
			i += 2
		case c == '\n' || c == '\r':
			write(" ")
			i++

		default:
			step := 1
			if c >= utf8.RuneSelf {
				_, step = utf8.DecodeRuneInString(sql[i:])
			}
			write(sql[i : i+step])
			i += step
		}
	}

	copy(shapeHash[:], h.Sum(nil))
	out := strings.TrimSpace(mismatch.ScrubSecretsInText(b.String()))
	if maxLen > 0 && (len(out) > maxLen || dropped) {
		if len(out) > maxLen {
			return truncate(out, maxLen), true, shapeHash
		}
		if !strings.HasSuffix(out, "...") {
			out = truncate(out+"...", maxLen)
		}
		return out, true, shapeHash
	}
	return out, false, shapeHash
}

// maskSQLForReport returns the single-line masked SQL shape of sql bounded to
// maxLen bytes.
func maskSQLForReport(sql string, maxLen int) string {
	shown, _, _ := maskSQLShape(sql, maxLen)
	return shown
}

// scanBacktick scans a backtick-quoted identifier starting at sql[i], handling
// doubled backticks. closed is false when no terminating backtick is found.
func scanBacktick(sql string, i int) (end int, closed bool) {
	j := i + 1
	n := len(sql)
	for j < n {
		if sql[j] == '`' {
			if j+1 < n && sql[j+1] == '`' {
				j += 2
				continue
			}
			return j + 1, true
		}
		j++
	}
	return n, false
}

// scanQuotedDetailed scans a single- or double-quoted SQL literal starting at
// sql[i], reporting whether a backslash immediately preceded quote q (ambiguous
// across NO_BACKSLASH_ESCAPES) and whether the literal closed before EOF.
func scanQuotedDetailed(sql string, i int, q byte) (end int, hasBackslashQuote bool, closed bool) {
	j := i + 1
	n := len(sql)
	for j < n {
		if sql[j] == '\\' {
			if j+1 < n {
				if sql[j+1] == q {
					hasBackslashQuote = true
				}
				j += 2
				continue
			}
			return n, hasBackslashQuote, false
		}
		if sql[j] == q {
			if j+1 < n && sql[j+1] == q {
				j += 2
				continue
			}
			return j + 1, hasBackslashQuote, true
		}
		j++
	}
	return n, hasBackslashQuote, false
}

// scanNumericOrPrefixed scans a numeric, 0x... hex, or 0b... bit literal
// starting at sql[i], consuming any trailing identifier bytes so malformed
// tokens like 7secret are masked whole.
func scanNumericOrPrefixed(sql string, i int) int {
	n := len(sql)
	if sql[i] == '0' && i+1 < n && (sql[i+1] == 'x' || sql[i+1] == 'X' || sql[i+1] == 'b' || sql[i+1] == 'B') {
		j := i + 2
		for j < n && isIdentByte(sql[j]) {
			j++
		}
		return j
	}
	j := scanNumericLiteral(sql, i)
	for j < n && isIdentByte(sql[j]) {
		j++
	}
	return j
}

// extractShownLiterals lexically extracts inline literal metadata (kind,
// byteLen, SHA-256 digest, and optional JSON key skeleton) from sql without
// retaining any raw literal values. safe is false if scanning stopped early
// due to an executable comment (/*! ... */), unclosed quote/backtick, or
// backslash-quote ambiguity.
func extractShownLiterals(sql string) (lits []shownLiteral, extra int, extraHash [32]byte, safe bool) {
	safe = true
	var eh = sha256.New()
	addLit := func(kind, val string, tryJSON bool) {
		d := sha256Tagged(kind, val)
		if len(lits) < maxRenderedLiterals {
			sl := shownLiteral{
				kind:    kind,
				byteLen: len(val),
				digest:  d,
			}
			if tryJSON && len(val) <= maxJSONScanBytes {
				sl.json = parseMaskedJSON(val)
			}
			lits = append(lits, sl)
			return
		}
		extra++
		_, _ = io.WriteString(eh, kind)
		_, _ = eh.Write(d[:])
	}

	n := len(sql)
	for i := 0; i < n; {
		c := sql[i]
		switch {
		case c == '`':
			end, closed := scanBacktick(sql, i)
			if !closed {
				safe = false
				i = n
				continue
			}
			i = end

		case (c == 'x' || c == 'X' || c == 'b' || c == 'B' || c == 'n' || c == 'N') &&
			i+1 < n && sql[i+1] == '\'' && (i == 0 || !isIdentByte(sql[i-1])):
			end, hasBSQuote, closed := scanQuotedDetailed(sql, i+1, '\'')
			if hasBSQuote || !closed {
				safe = false
				i = n
				continue
			}
			kind := "str"
			switch c {
			case 'x', 'X':
				kind = "hex"
			case 'b', 'B':
				kind = "bit"
			}
			inner := unescapeSQLString(sql[i+2:end-1], '\'')
			addLit(kind, inner, kind == "str")
			i = end

		case c == '\'' || c == '"':
			end, hasBSQuote, closed := scanQuotedDetailed(sql, i, c)
			if hasBSQuote || !closed {
				safe = false
				i = n
				continue
			}
			inner := unescapeSQLString(sql[i+1:end-1], c)
			addLit("str", inner, true)
			i = end

		case c == '/' && i+1 < n && sql[i+1] == '*':
			if isExecutableSQLCommentAt(sql, i) {
				// Executable comment may contain literals: stop positional
				// extraction so indices never misalign.
				safe = false
				i = n
				continue
			}
			if closeAt := strings.Index(sql[i+2:], "*/"); closeAt >= 0 {
				i += 2 + closeAt + 2
			} else {
				safe = false
				i = n
			}

		case isLineCommentAt(sql, i):
			if end := strings.IndexByte(sql[i:], '\n'); end >= 0 {
				i += end
			} else {
				i = n
			}

		case isNumericLiteralStart(sql, i):
			j := scanNumericOrPrefixed(sql, i)
			kind := "num"
			if sql[i] == '0' && i+1 < n {
				switch sql[i+1] {
				case 'x', 'X':
					kind = "hex"
				case 'b', 'B':
					kind = "bit"
				}
			}
			addLit(kind, sql[i:j], false)
			i = j

		case c == '.' && i+1 < n && sql[i+1] >= '0' && sql[i+1] <= '9' && (i == 0 || !isIdentByte(sql[i-1])):
			j := scanNumericLiteral(sql, i+1)
			for j < n && isIdentByte(sql[j]) {
				j++
			}
			addLit("num", sql[i:j], false)
			i = j

		default:
			i++
		}
	}
	if extra > 0 {
		copy(extraHash[:], eh.Sum(nil))
	}
	return lits, extra, extraHash, safe
}

// unescapeSQLString unescapes doubled quotes and backslash escapes inside a
// SQL string literal strictly for in-memory hashing and JSON key parsing. Its
// return value is never stored or emitted.
func unescapeSQLString(s string, quote byte) string {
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

// parseMaskedJSON parses raw when it is a valid standalone JSON object or
// array within maxJSONScanBytes and returns a value-free maskedJSON skeleton
// containing only sanitized key paths, scalar kinds, string byte lengths, and
// leaf digests. Scalar values (including string values containing escaped JSON)
// are never retained or printed.
func parseMaskedJSON(raw string) *maskedJSON {
	if len(raw) == 0 || len(raw) > maxJSONScanBytes {
		return nil
	}
	trimmed := strings.TrimLeft(raw, " \t\r\n")
	if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil
	}
	mj := &maskedJSON{}
	if trimmed[0] == '[' {
		mj.rootKind = "arr"
	} else {
		mj.rootKind = "obj"
	}
	eh := sha256.New()
	var walk func(prefix string, v any, depth int)
	addEntry := func(e maskedJSONEntry) {
		if len(mj.entries) < maxJSONPaths {
			mj.entries = append(mj.entries, e)
			return
		}
		mj.extraPaths++
		_, _ = io.WriteString(eh, e.path)
		_, _ = io.WriteString(eh, ":")
		_, _ = io.WriteString(eh, e.kind)
		_, _ = eh.Write(e.digest[:])
	}
	walk = func(prefix string, v any, depth int) {
		switch t := v.(type) {
		case map[string]any:
			if len(t) == 0 {
				if prefix != "" {
					addEntry(maskedJSONEntry{path: prefix, kind: "obj", byteLen: -1, digest: sha256Tagged("obj", "{}")})
				}
				return
			}
			if depth >= maxJSONDepth {
				rawSub, _ := json.Marshal(t)
				addEntry(maskedJSONEntry{path: prefix, kind: "nested", byteLen: -1, digest: sha256Bytes(rawSub)})
				return
			}
			keys := make([]string, 0, len(t))
			for k := range t {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			for _, k := range keys {
				safeKey := sanitizeMetaName(k)
				if safeKey == "" {
					safeKey = `""`
				}
				child := safeKey
				if prefix != "" {
					child = prefix + "." + safeKey
				}
				walk(child, t[k], depth+1)
			}
		case []any:
			if len(t) == 0 {
				if prefix != "" {
					addEntry(maskedJSONEntry{path: prefix, kind: "arr", byteLen: -1, digest: sha256Tagged("arr", "[]")})
				}
				return
			}
			if depth >= maxJSONDepth {
				rawSub, _ := json.Marshal(t)
				addEntry(maskedJSONEntry{path: prefix, kind: "nested", byteLen: -1, digest: sha256Bytes(rawSub)})
				return
			}
			for idx, elem := range t {
				child := fmt.Sprintf("%s[%d]", prefix, idx)
				walk(child, elem, depth+1)
			}
		case string:
			addEntry(maskedJSONEntry{path: prefix, kind: "str", byteLen: len(t), digest: sha256Tagged("str", t)})
		case json.Number:
			addEntry(maskedJSONEntry{path: prefix, kind: "num", byteLen: -1, digest: sha256Tagged("num", t.String())})
		case bool:
			bv := "false"
			if t {
				bv = "true"
			}
			addEntry(maskedJSONEntry{path: prefix, kind: "bool", byteLen: -1, digest: sha256Tagged("bool", bv)})
		case nil:
			addEntry(maskedJSONEntry{path: prefix, kind: "null", byteLen: -1, digest: sha256Tagged("null", "null")})
		}
	}
	walk("", doc, 0)
	if mj.extraPaths > 0 {
		copy(mj.extraPathsHash[:], eh.Sum(nil))
	}
	return mj
}

// renderMaskedJSON renders mj as a compact single-line key skeleton with all
// scalar values masked and per-path same/differs markers when comparing
// against rec.
func renderMaskedJSON(mj, rec *maskedJSON, compareToRec bool, allSame bool) string {
	if len(mj.entries) == 0 && mj.extraPaths == 0 {
		if mj.rootKind == "arr" {
			return "json[]"
		}
		return "json{}"
	}
	var recByPath map[string]maskedJSONEntry
	if compareToRec && !allSame && rec != nil {
		recByPath = make(map[string]maskedJSONEntry, len(rec.entries))
		for _, re := range rec.entries {
			recByPath[re.path] = re
		}
	}
	var b strings.Builder
	b.WriteString("json{")
	shown := 0
	for i, e := range mj.entries {
		var item strings.Builder
		if i > 0 {
			item.WriteString(", ")
		}
		item.WriteString(e.path)
		item.WriteString(": <")
		if e.kind == "str" {
			fmt.Fprintf(&item, "str len=%d", e.byteLen)
		} else {
			item.WriteString(e.kind)
		}
		if allSame {
			item.WriteString(", same")
		} else if compareToRec {
			if recByPath != nil {
				if re, ok := recByPath[e.path]; ok && re.kind == e.kind && re.digest == e.digest {
					item.WriteString(", same")
				} else {
					item.WriteString(", differs")
				}
			} else {
				item.WriteString(", differs")
			}
		}
		item.WriteByte('>')
		if shown > 0 && b.Len()+item.Len()+24 > maxRenderedJSONSummary {
			break
		}
		b.WriteString(item.String())
		shown++
	}
	rem := (len(mj.entries) - shown) + mj.extraPaths
	if rem > 0 {
		fmt.Fprintf(&b, ", ... +%d more", rem)
		if compareToRec && !allSame {
			remDiffers := rec == nil || rec.extraPaths != mj.extraPaths || rec.extraPathsHash != mj.extraPathsHash
			if !remDiffers {
				for _, e := range mj.entries[shown:] {
					if re, ok := recByPath[e.path]; !ok || re.kind != e.kind || re.digest != e.digest {
						remDiffers = true
						break
					}
				}
			}
			if remDiffers {
				b.WriteString(" (differs)")
			}
		}
	}
	b.WriteByte('}')
	return b.String()
}

// paramTextForJSON returns v as a string if v is string or []byte within
// maxJSONScanBytes and starts with JSON object/array punctuation.
func paramTextForJSON(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		if len(x) == 0 || len(x) > maxJSONScanBytes {
			return "", false
		}
		return x, true
	case []byte:
		if len(x) == 0 || len(x) > maxJSONScanBytes {
			return "", false
		}
		return string(x), true
	default:
		return "", false
	}
}

// paramByteLen returns the byte size of v without allocating or copying large
// string/byte values.
func paramByteLen(v any) int {
	switch x := v.(type) {
	case nil:
		return 0
	case string:
		return len(x)
	case []byte:
		return len(x)
	case bool, int8, uint8:
		return 1
	case int16, uint16:
		return 2
	case int32, uint32, float32:
		return 4
	case int64, uint64, int, uint, float64:
		return 8
	case time.Time:
		return len(x.UTC().Format(time.RFC3339Nano))
	default:
		return len(fmt.Sprint(v))
	}
}

// hashParamValue computes a canonical SHA-256 digest of v without copying
// large string/byte values.
func hashParamValue(v any) [32]byte {
	h := sha256.New()
	var buf [8]byte
	writeInt64 := func(n int64) {
		_, _ = h.Write([]byte{'I'})
		binary.BigEndian.PutUint64(buf[:], uint64(n))
		_, _ = h.Write(buf[:])
	}
	switch x := v.(type) {
	case nil:
		_, _ = h.Write([]byte{'N'})
	case string:
		_, _ = h.Write([]byte{'S'})
		binary.BigEndian.PutUint64(buf[:], uint64(len(x)))
		_, _ = h.Write(buf[:])
		if len(x) > 0 {
			_, _ = h.Write(unsafe.Slice(unsafe.StringData(x), len(x)))
		}
	case []byte:
		_, _ = h.Write([]byte{'B'})
		binary.BigEndian.PutUint64(buf[:], uint64(len(x)))
		_, _ = h.Write(buf[:])
		_, _ = h.Write(x)
	case bool:
		if x {
			_, _ = h.Write([]byte{'b', 1})
		} else {
			_, _ = h.Write([]byte{'b', 0})
		}
	case int:
		writeInt64(int64(x))
	case int8:
		writeInt64(int64(x))
	case int16:
		writeInt64(int64(x))
	case int32:
		writeInt64(int64(x))
	case int64:
		writeInt64(x)
	case uint:
		if uint64(x) <= math.MaxInt64 {
			writeInt64(int64(x))
		} else {
			_, _ = h.Write([]byte{'U'})
			binary.BigEndian.PutUint64(buf[:], uint64(x))
			_, _ = h.Write(buf[:])
		}
	case uint8:
		writeInt64(int64(x))
	case uint16:
		writeInt64(int64(x))
	case uint32:
		writeInt64(int64(x))
	case uint64:
		if x <= math.MaxInt64 {
			writeInt64(int64(x))
		} else {
			_, _ = h.Write([]byte{'U'})
			binary.BigEndian.PutUint64(buf[:], x)
			_, _ = h.Write(buf[:])
		}
	case float32:
		f := float64(x)
		if f == 0 {
			f = 0
		}
		_, _ = h.Write([]byte{'F'})
		binary.BigEndian.PutUint64(buf[:], math.Float64bits(f))
		_, _ = h.Write(buf[:])
	case float64:
		f := x
		if f == 0 {
			f = 0
		}
		_, _ = h.Write([]byte{'F'})
		binary.BigEndian.PutUint64(buf[:], math.Float64bits(f))
		_, _ = h.Write(buf[:])
	case time.Time:
		_, _ = h.Write([]byte{'T'})
		_, _ = io.WriteString(h, x.UTC().Format(time.RFC3339Nano))
	default:
		_, _ = h.Write([]byte{'?'})
		_, _ = fmt.Fprintf(h, "%T:%v", v, v)
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func sha256String(s string) [32]byte {
	if len(s) == 0 {
		return sha256.Sum256(nil)
	}
	return sha256.Sum256(unsafe.Slice(unsafe.StringData(s), len(s)))
}

func sha256Bytes(b []byte) [32]byte {
	return sha256.Sum256(b)
}

func sha256Tagged(tag, val string) [32]byte {
	h := sha256.New()
	_, _ = io.WriteString(h, tag)
	_, _ = h.Write([]byte{0})
	if len(val) > 0 {
		_, _ = h.Write(unsafe.Slice(unsafe.StringData(val), len(val)))
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// maskMySQLFieldDiffs enforces the fail-closed no-values policy on every
// MySQL FieldDiffs entry by allowlist: only parameter/attribute metadata
// (type, unsigned, sanitized name) and masked SQL templates/shapes may keep
// non-redacted text. Every literal, comment, parameter value, query attribute
// value, streamed chunk, and unknown field has its non-empty Expected/Actual
// values masked (preserving only JSON type names on type_changed diffs and
// keeping missing sides empty).
func maskMySQLFieldDiffs(diffs []models.MockFieldDiff) []models.MockFieldDiff {
	if len(diffs) == 0 {
		return diffs
	}
	out := make([]models.MockFieldDiff, len(diffs))
	copy(out, diffs)
	for i := range out {
		d := &out[i]
		d.Path = sanitizeFieldDiffPath(d.Path)
		p := d.Path
		switch {
		case p == "body.query" || p == "body.query.template":
			if d.Expected != "" && d.Expected != valueRedacted {
				d.Expected = maskSQLForReport(d.Expected, 96)
			}
			if d.Actual != "" && d.Actual != valueRedacted {
				d.Actual = maskSQLForReport(d.Actual, 96)
			}

		case isParamMetaPath(p):
			// body.parameters.<N>.type / .unsigned / .name
			if strings.HasSuffix(p, ".name") {
				if d.Expected != "" {
					d.Expected = sanitizeMetaName(d.Expected)
				}
				if d.Actual != "" {
					d.Actual = sanitizeMetaName(d.Actual)
				}
			}

		case isAttributeMetaPath(p, d.Kind):
			// body.attributes.<name>.type / .unsigned on value_changed

		default:
			// Every value field (body.query.literals.*, body.query.comments,
			// body.parameters.<N>.value*, body.attributes.*, body.data*, and
			// any unknown path) is masked by construction.
			maskToken := valueRedacted
			if d.Expected == maskedAttributeValue || d.Actual == maskedAttributeValue {
				maskToken = maskedAttributeValue
			}
			if d.Kind != models.DiffKindMissingInMock && d.Expected != "" {
				d.Expected = maskDiffSide(d.Expected, d.Kind == models.DiffKindTypeChanged, maskToken)
			}
			if d.Kind != models.DiffKindMissingInLive && d.Actual != "" {
				d.Actual = maskDiffSide(d.Actual, d.Kind == models.DiffKindTypeChanged, maskToken)
			}
		}
	}
	return out
}

func isParamMetaPath(p string) bool {
	rest, ok := strings.CutPrefix(p, "body.parameters.")
	if !ok {
		return false
	}
	idx, field, hasField := strings.Cut(rest, ".")
	if !hasField {
		return false
	}
	if _, err := strconv.Atoi(idx); err != nil {
		return false
	}
	return field == "type" || field == "unsigned" || field == "name"
}

func isAttributeMetaPath(p string, kind models.MockFieldDiffKind) bool {
	if kind != models.DiffKindValueChanged {
		return false
	}
	if !strings.HasPrefix(p, "body.attributes.") {
		return false
	}
	lastDot := strings.LastIndexByte(p, '.')
	if lastDot < 0 {
		return false
	}
	field := p[lastDot+1:]
	return field == "type" || field == "unsigned"
}

// maskDiffSide replaces a scalar diff side with maskToken, preserving only the
// leading JSON type label on type_changed diffs (e.g. "number: (redacted)",
// "string: (redacted)", or pure container labels "object"/"array"/"null").
func maskDiffSide(val string, isTypeChanged bool, maskToken string) string {
	if val == "" {
		return ""
	}
	if val == valueRedacted || val == maskedAttributeValue {
		return val
	}
	if isTypeChanged {
		switch val {
		case "object", "array", "null", "string", "number", "boolean":
			return val
		}
		if typ, _, ok := strings.Cut(val, ": "); ok {
			switch typ {
			case "string", "number", "boolean", "null", "object", "array":
				return typ + ": " + maskToken
			}
		}
	}
	return maskToken
}

// sanitizeFieldDiffPath scrubs secret-shaped key segments in JSON/attribute
// FieldDiffs paths (body.data.<key>, body.parameters.<N>.value.<key>,
// body.attributes.<name>) while keeping fixed path prefixes and array indices
// intact.
func sanitizeFieldDiffPath(path string) string {
	var prefix, rest string
	switch {
	case strings.HasPrefix(path, "body.data."):
		prefix = "body.data."
		rest = path[len(prefix):]
	case strings.HasPrefix(path, "body.attributes."):
		prefix = "body.attributes."
		rest = path[len(prefix):]
	case strings.HasPrefix(path, "body.parameters."):
		after := path[len("body.parameters."):]
		idx, tail, ok := strings.Cut(after, ".value.")
		if !ok {
			return path
		}
		if _, err := strconv.Atoi(idx); err != nil {
			return path
		}
		prefix = "body.parameters." + idx + ".value."
		rest = tail
	default:
		return path
	}
	parts := strings.Split(rest, ".")
	changed := false
	for i, part := range parts {
		if part == "$bin" || part == "$ts" || (prefix == "body.attributes." && i == len(parts)-1 && (part == "type" || part == "unsigned" || part == "value")) {
			continue
		}
		key, bracket, hasBracket := strings.Cut(part, "[")
		if key == "" {
			continue
		}
		clean := sanitizeMetaName(key)
		if clean != key {
			if hasBracket {
				parts[i] = clean + "[" + bracket
			} else {
				parts[i] = clean
			}
			changed = true
		}
	}
	if !changed {
		return path
	}
	return prefix + strings.Join(parts, ".")
}
