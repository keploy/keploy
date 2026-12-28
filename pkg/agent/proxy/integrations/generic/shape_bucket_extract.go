package generic

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"hash/fnv"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

const (
	genericShapeBucketSubKind uint8 = 205
)

const (
	genericShapeBucketMaxDepth   = 6
	genericShapeBucketMaxLeaves  = 64
	genericShapeBucketMaxTextTok = 32
)

// GenericShapeBucketLive holds the extracted shape, read/write classification,
// and ordered slots for one live Generic or SQL Server (TDS) request.
type GenericShapeBucketLive struct {
	ShapeKey  string
	IsWrite   bool
	IsTDS     bool
	LoginHash uint64
	Slots     []integrations.ShapeBucketSlot
}

// ExtractGenericShapeBucketLive parses a live Generic or SQL Server (TDS)
// request into a canonical shape key and ordered ShapeBucketSlots. Returns
// (res, false) for login/handshake frames, opaque binary protocols, or
// malformed/oversized payloads so callers fall back to the normal matcher
// without ever falsely refusing.
func ExtractGenericShapeBucketLive(
	reqBuff [][]byte,
	raw []byte,
	livePrep *preparedGenericPayload,
	loginHash uint64,
) (GenericShapeBucketLive, bool) {
	if len(raw) == 0 {
		total := totalBytes(reqBuff)
		if total <= 0 || total > maxGenericDynamicValBytes {
			return GenericShapeBucketLive{}, false
		}
		raw = joinChunksBounded(reqBuff, total)
	}
	if len(raw) == 0 || len(raw) > maxGenericDynamicValBytes {
		return GenericShapeBucketLive{}, false
	}
	if isGenericOutsideHandshakeOrLogin(raw) {
		return GenericShapeBucketLive{}, false
	}

	// 1. SQL Server MS-TDS (0x01 SQL_BATCH, 0x03 RPC Request).
	if len(raw) >= 8 && (raw[0] == 0x01 || raw[0] == 0x03) {
		var tdsInfo *preparedTDSInfo
		if livePrep != nil && livePrep.isTDSPacket() {
			tdsInfo = livePrep.getTDS()
		}
		shape, isWrite, slots, ok := extractTDSShapeBucket(raw, tdsInfo, false, false)
		if !ok {
			return GenericShapeBucketLive{}, false
		}
		return GenericShapeBucketLive{
			ShapeKey:  shape,
			IsWrite:   isWrite,
			IsTDS:     true,
			LoginHash: loginHash,
			Slots:     slots,
		}, true
	}

	// 2. JSON Generic payloads (pure JSON object or static text prefix + JSON).
	if shape, isWrite, slots, ok := extractGenericJSONShapeBucket(reqBuff, raw); ok {
		return GenericShapeBucketLive{
			ShapeKey:  shape,
			IsWrite:   isWrite,
			LoginHash: loginHash,
			Slots:     slots,
		}, true
	}

	// 3. Single-line plain-text Generic commands (READ/WRITE/GET/SET/...).
	if shape, isWrite, slots, ok := extractGenericTextShapeBucket(reqBuff, raw); ok {
		return GenericShapeBucketLive{
			ShapeKey:  shape,
			IsWrite:   isWrite,
			LoginHash: loginHash,
			Slots:     slots,
		}, true
	}

	return GenericShapeBucketLive{}, false
}

// ExtractGenericShapeBucketMock extracts ShapeBucketExtracted from one recorded
// Generic or SQL Server (TDS) mock for indexing. Noisy mocks, opaque/unparsed
// frames, oversized payloads, and shape mismatches are marked Undecided=true
// (or excluded by matching shape) so the index never causes a false refusal.
func ExtractGenericShapeBucketMock(m *models.Mock, expectedShape string) integrations.ShapeBucketExtracted {
	shape, ext, parsedOK := extractGenericShapeBucketMockWithShape(m)
	if !parsedOK || (expectedShape != "" && shape != expectedShape) {
		ext.Slots = nil
		ext.Undecided = true
	}
	return ext
}

// extractGenericShapeBucketMockWithShape extracts shape and slots once so
// ShapeBucketConfig.IsHidden can skip provably-different shapes while keeping
// noisy, opaque, oversized, or unparsed mocks as Undecided=true.
func extractGenericShapeBucketMockWithShape(m *models.Mock) (string, integrations.ShapeBucketExtracted, bool) {
	if m == nil {
		return "", integrations.ShapeBucketExtracted{Undecided: true}, false
	}
	flags := genericShapeBucketBaseFlags(m)
	loginHash := GenericShapeBucketLoginHash(m.Spec.Metadata)
	canonResp := genericCanonicalAnswerBytesForPause(m)
	answerHasData := len(canonResp) > 0 && !integrations.IsSingleAnswerBytesReceiptOnly(integrations.OutsideAnswerKindGeneric, canonResp)

	if len(m.Noise) > 0 || mocknoise.HasProvenMasks(m) || len(m.Spec.GenericRequests) != 1 {
		return "", integrations.ShapeBucketExtracted{
			AnswerHasData: answerHasData,
			LoginHash:     loginHash,
			Flags:         flags,
			Undecided:     true,
		}, false
	}
	raw, okRaw := mockRecordedRawBounded(m)
	if !okRaw || len(raw) == 0 || len(raw) > maxGenericDynamicValBytes {
		return "", integrations.ShapeBucketExtracted{
			AnswerHasData: answerHasData,
			LoginHash:     loginHash,
			Flags:         flags,
			Undecided:     true,
		}, false
	}
	if isGenericOutsideHandshakeOrLogin(raw) {
		return "", integrations.ShapeBucketExtracted{
			AnswerHasData: answerHasData,
			LoginHash:     loginHash,
			Flags:         flags,
			Undecided:     true,
		}, false
	}

	var (
		shape string
		slots []integrations.ShapeBucketSlot
		ok    bool
	)
	if len(raw) >= 8 && (raw[0] == 0x01 || raw[0] == 0x03) {
		shape, _, slots, ok = extractTDSShapeBucket(raw, nil, true, answerHasData)
	} else {
		reqBuff := [][]byte{raw}
		shape, _, slots, ok = extractGenericJSONShapeBucket(reqBuff, raw)
		if !ok {
			shape, _, slots, ok = extractGenericTextShapeBucket(reqBuff, raw)
		}
	}
	if !ok {
		return "", integrations.ShapeBucketExtracted{
			AnswerHasData: answerHasData,
			LoginHash:     loginHash,
			Flags:         flags,
			Undecided:     true,
		}, false
	}

	if answerHasData && genericAnswerEchoesRequestID(canonResp, slots) {
		flags |= integrations.ShapeBucketRecEchoesID
	}

	return shape, integrations.ShapeBucketExtracted{
		Slots:         slots,
		AnswerHasData: answerHasData,
		LoginHash:     loginHash,
		Flags:         flags,
	}, true
}

// GenericShapeBucketLoginHash hashes connection/login identity metadata so
// ShapeBucketIndex ranks same-login recordings ahead of cross-login ones
// before evaluating clock-date zone tiers.
func GenericShapeBucketLoginHash(meta map[string]string) uint64 {
	if len(meta) == 0 {
		return 0
	}
	keys := []string{"user", "auth_user", "username", "database", "db", "tenant", "connID"}
	var b strings.Builder
	for _, k := range keys {
		v := strings.TrimSpace(meta[k])
		if v == "" {
			continue
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(strings.ToLower(v))
		b.WriteByte(0)
	}
	if b.Len() == 0 {
		return 0
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(b.String()))
	return h.Sum64()
}

func genericShapeBucketBaseFlags(m *models.Mock) integrations.ShapeBucketRecFlags {
	if m == nil {
		return 0
	}
	var flags integrations.ShapeBucketRecFlags
	if m.Spec.Metadata["type"] == "config" {
		flags |= integrations.ShapeBucketRecConfig
	}
	if m.Spec.Metadata[models.MetadataLifetimeKey] == models.MetadataLifetimeSession ||
		!m.TestModeInfo.IsFiltered {
		flags |= integrations.ShapeBucketRecOutside
	}
	return flags
}

// extractTDSShapeBucket extracts shape, isWrite, and slots from an MS-TDS
// 0x01 (SQL Batch) or 0x03 (RPC Request) packet.
func extractTDSShapeBucket(
	raw []byte,
	preInfo *preparedTDSInfo,
	isRecording bool,
	answerHasData bool,
) (shape string, isWrite bool, slots []integrations.ShapeBucketSlot, ok bool) {
	info := preInfo
	if info == nil {
		info = buildPreparedTDSInfo(raw)
	}
	if info == nil || !info.ok {
		return "", false, nil, false
	}
	isWrite = isTDSOutsideWritePacket(raw)

	var (
		sqlText    string
		shapeParts strings.Builder
		rawSlots   []rawGenericSlot
	)

	switch info.pktType {
	case 0x01:
		if !info.batchSQLOK || info.batchSQL == "" || !info.batchToksOK {
			return "", false, nil, false
		}
		toks := info.batchToks
		_, tokCols := extractTDSSQLParamColumnMap(toks)
		sqlText = info.batchSQL
		argStart := 0
		isExecSp := false
		if innerSQL, stmtTokIdx, okInner := extractTDSExecSpExecuteSQLInnerSQLTokens(toks); okInner {
			isExecSp = true
			sqlText = innerSQL
			argStart = stmtTokIdx + 1
			if argStart < len(toks) && toks[argStart].kind == tdsSQLTokPunct && toks[argStart].text == "," {
				argStart++
				pIdx := argStart
				if pIdx+1 < len(toks) && toks[pIdx].kind == tdsSQLTokWord &&
					(strings.EqualFold(toks[pIdx].text, "@params") || strings.EqualFold(toks[pIdx].text, "@parameters")) &&
					toks[pIdx+1].kind == tdsSQLTokPunct && toks[pIdx+1].text == "=" {
					pIdx += 2
				}
				if pIdx < len(toks) && toks[pIdx].kind == tdsSQLTokString {
					argStart = pIdx + 1
					if argStart < len(toks) && toks[argStart].kind == tdsSQLTokPunct && toks[argStart].text == "," {
						argStart++
					}
				}
			}
			if innerToks, okIT := tokenizeTDSSQL(sqlText); okIT {
				_, innerCols := extractTDSSQLParamColumnMap(innerToks)
				rawSlots = appendTDSTokenValueSlots(rawSlots, innerToks, innerCols, 0, false)
			}
		}
		rawSlots = appendTDSTokenValueSlots(rawSlots, toks, tokCols, argStart, isExecSp)
		normSQL := normalizeTDSSQLForShapeKey(sqlText)
		if normSQL == "" {
			return "", false, nil, false
		}
		sum := sha256.Sum256([]byte(normSQL))
		shapeParts.WriteString("tds:batch:")
		shapeParts.WriteString(hex.EncodeToString(sum[:12]))

	case 0x03:
		if !info.rpcOK {
			return "", false, nil, false
		}
		rpc := info.rpc
		if rpc.procID == 15 { // sp_unprepare
			return "", false, nil, false
		}
		if info.stmtIdx >= 0 && info.stmtIdx < len(rpc.params) && !rpc.params[info.stmtIdx].isNull {
			sqlText = info.stmtSQL
			if inner, okInner := extractTDSExecSpExecuteSQLInnerSQL(sqlText); okInner {
				sqlText = inner
			}
			if stmtToks, okTok := tokenizeTDSSQL(sqlText); okTok {
				_, stmtCols := extractTDSSQLParamColumnMap(stmtToks)
				rawSlots = appendTDSTokenValueSlots(rawSlots, stmtToks, stmtCols, 0, false)
			}
		} else if rpc.procID != 12 && (rpc.procID != 0 || rpc.procName == "") {
			return "", false, nil, false
		}
		for i := info.boundStartIdx; i < len(rpc.params); i++ {
			p := rpc.params[i]
			field := resolveTDSBoundParamFieldName(info, i, p)
			rawSlots = append(rawSlots, rawGenericSlot{
				fieldName: field,
				val:       p.val,
				isNull:    p.isNull,
				isGUID:    p.isGUID,
			})
		}
		shapeParts.WriteString("tds:rpc:")
		shapeParts.WriteString(strconv.Itoa(int(rpc.procID)))
		if rpc.procID == 0 {
			shapeParts.WriteByte(':')
			shapeParts.WriteString(strings.ToLower(stripTDSSQLQuotes(rpc.procName)))
		}
		if info.declNorm != "" {
			shapeParts.WriteByte(':')
			declSum := sha256.Sum256([]byte(info.declNorm))
			shapeParts.WriteString(hex.EncodeToString(declSum[:6]))
		}
		if sqlText != "" {
			normSQL := normalizeTDSSQLForShapeKey(sqlText)
			if normSQL == "" {
				return "", false, nil, false
			}
			sum := sha256.Sum256([]byte(normSQL))
			shapeParts.WriteByte(':')
			shapeParts.WriteString(hex.EncodeToString(sum[:12]))
		}
		for _, rs := range rawSlots {
			if !rs.isNull && isTDSShapeDiscriminatorColumn(rs.fieldName) && isStaticTDSShapeDiscriminator(rs.val) {
				shapeParts.WriteByte('|')
				shapeParts.WriteString(strings.ToLower(strings.TrimSpace(rs.fieldName)))
				shapeParts.WriteByte('=')
				shapeParts.WriteString(strings.ToLower(strings.TrimSpace(rs.val)))
				break
			}
		}
	default:
		return "", false, nil, false
	}

	for _, rs := range rawSlots {
		if rs.isNull {
			continue
		}
		tv := strings.TrimSpace(rs.val)
		// Embedded JSON objects/arrays inside a TDS parameter (e.g.
		// INSERT INTO t(payload) VALUES ('{"worker":...,"amt":12.5}')) are
		// recursively parsed leaf-by-leaf by matchGenericDynamicPrepared;
		// never treat the whole JSON blob as one opaque SAFE scalar slot.
		if len(tv) >= 2 && ((tv[0] == '{' && tv[len(tv)-1] == '}') || (tv[0] == '[' && tv[len(tv)-1] == ']')) {
			return "", false, nil, false
		}
	}

	slots = classifyRawGenericSlots(rawSlots, true, isWrite, isRecording && !answerHasData)
	shapeParts.WriteString(":n=")
	shapeParts.WriteString(strconv.Itoa(len(slots)))
	return shapeParts.String(), isWrite, slots, true
}

type rawGenericSlot struct {
	fieldName       string
	val             string
	isNull          bool
	isGUID          bool
	caseInsensitive bool
	forceUnsafe     bool
}

func tdsTokPrecededByInequality(toks []tdsSQLTok, i int) bool {
	if i >= 2 && toks[i-2].kind == tdsSQLTokPunct && toks[i-1].kind == tdsSQLTokPunct {
		op := toks[i-2].text + toks[i-1].text
		if op == "<>" || op == "!=" {
			return true
		}
	}
	return false
}

func appendTDSTokenValueSlots(
	dst []rawGenericSlot,
	toks []tdsSQLTok,
	tokCols map[int]string,
	startIdx int,
	allowUnmappedNum bool,
) []rawGenericSlot {
	for i := startIdx; i < len(toks); i++ {
		tk := toks[i]
		if tk.kind == tdsSQLTokString {
			dst = append(dst, rawGenericSlot{
				fieldName: tokCols[i],
				val:       strings.TrimSpace(tk.text),
			})
			continue
		}
		if tk.kind == tdsSQLTokWord && isPlainNumericWord(tk.text) && (allowUnmappedNum || tokCols[i] != "") {
			val := tk.text
			opIdx := i
			if i > startIdx && toks[i-1].kind == tdsSQLTokPunct && toks[i-1].text == "-" {
				val = "-" + val
				opIdx = i - 1
			}
			dst = append(dst, rawGenericSlot{
				fieldName:   tokCols[i],
				val:         val,
				forceUnsafe: tdsTokPrecededByInequality(toks, opIdx),
			})
			continue
		}
		if tk.kind == tdsSQLTokWord && strings.EqualFold(tk.text, "NULL") && tokCols[i] != "" {
			dst = append(dst, rawGenericSlot{
				fieldName: tokCols[i],
				isNull:    true,
			})
		}
	}
	return dst
}

func resolveTDSBoundParamFieldName(info *preparedTDSInfo, idx int, p tdsRPCParam) string {
	var pName string
	if p.name != "" {
		pName = strings.TrimPrefix(strings.TrimSpace(p.name), "@")
	} else {
		rel := idx - info.boundStartIdx
		if rel >= 0 && rel < len(info.declParamNames) {
			pName = info.declParamNames[rel]
		}
	}
	if pName != "" && info.paramCols != nil {
		if col := info.paramCols[strings.ToLower(pName)]; col != "" {
			return col
		}
	}
	if pName != "" && !isTDSPositionalParamName(pName) {
		return pName
	}
	return "p" + strconv.Itoa(idx-info.boundStartIdx)
}

// extractGenericJSONShapeBucket parses either a pure JSON object or a short
// static text command prefix followed by a JSON object.
func extractGenericJSONShapeBucket(
	reqBuff [][]byte,
	raw []byte,
) (shape string, isWrite bool, slots []integrations.ShapeBucketSlot, ok bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 2 || !utf8.Valid(trimmed) {
		return "", false, nil, false
	}
	var (
		prefix   string
		jsonBody []byte
	)
	if trimmed[0] == '{' {
		jsonBody = trimmed
	} else if idx := bytes.IndexByte(trimmed, '{'); idx > 0 && idx < len(trimmed) {
		// Only accept single-line ASCII command prefixes before JSON (avoid
		// grabbing arbitrary multi-line binary/text frames).
		head := bytes.TrimSpace(trimmed[:idx])
		if bytes.ContainsAny(head, "\r\n\x00") || len(head) > 96 {
			return "", false, nil, false
		}
		prefix = genericNormalizedTextShapePrefix(head)
		if prefix == "" {
			return "", false, nil, false
		}
		jsonBody = bytes.TrimSpace(trimmed[idx:])
	} else {
		return "", false, nil, false
	}
	if len(jsonBody) < 2 || jsonBody[0] != '{' || jsonBody[len(jsonBody)-1] != '}' {
		return "", false, nil, false
	}
	decoded, okDec := decodeJSONUseNumber(jsonBody)
	if !okDec {
		return "", false, nil, false
	}
	obj, okObj := decoded.(map[string]any)
	if !okObj || len(obj) == 0 {
		return "", false, nil, false
	}

	var (
		discParts []string
		rawSlots  []rawGenericSlot
	)
	if !flattenGenericJSONObject("", obj, 0, &discParts, &rawSlots) {
		return "", false, nil, false
	}

	isWrite = !isGenericReadRequest(reqBuff)
	slots = classifyRawGenericSlots(rawSlots, false, isWrite, false)

	var sb strings.Builder
	sb.WriteString("json:")
	if prefix != "" {
		sb.WriteString(prefix)
		sb.WriteByte(':')
	}
	if len(discParts) > 0 {
		sb.WriteString(strings.Join(discParts, ","))
		sb.WriteByte(':')
	}
	for i, rs := range rawSlots {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(rs.fieldName)
	}
	return sb.String(), isWrite, slots, true
}

func flattenGenericJSONObject(
	pathPrefix string,
	obj map[string]any,
	depth int,
	discParts *[]string,
	out *[]rawGenericSlot,
) bool {
	if depth > genericShapeBucketMaxDepth {
		return false
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		fullKey := k
		if pathPrefix != "" {
			fullKey = pathPrefix + "." + k
		}
		v := obj[k]
		if depth == 0 && isGenericJSONShapeDiscriminatorKey(k) {
			if s, okStr := v.(string); okStr && isStaticGenericDiscriminatorVal(s) {
				*discParts = append(*discParts, strings.ToLower(k)+"="+strings.ToLower(strings.TrimSpace(s)))
				continue
			}
		}
		switch tv := v.(type) {
		case nil:
			*out = append(*out, rawGenericSlot{fieldName: fullKey, isNull: true})
		case bool:
			if tv {
				*out = append(*out, rawGenericSlot{fieldName: fullKey, val: "true"})
			} else {
				*out = append(*out, rawGenericSlot{fieldName: fullKey, val: "false"})
			}
		case json.Number:
			*out = append(*out, rawGenericSlot{fieldName: fullKey, val: tv.String()})
		case string:
			*out = append(*out, rawGenericSlot{fieldName: fullKey, val: tv})
		case map[string]any:
			if !flattenGenericJSONObject(fullKey, tv, depth+1, discParts, out) {
				return false
			}
		default:
			// Arrays or unknown compound values mark the request Undecided so
			// array-order semantics stay on the slow path.
			return false
		}
		if len(*out) > genericShapeBucketMaxLeaves {
			return false
		}
	}
	return true
}

func isGenericJSONShapeDiscriminatorKey(k string) bool {
	switch strings.ToLower(strings.TrimSpace(k)) {
	case "op", "action", "method", "cmd", "table", "collection", "topic", "entity", "resource", "type", "kind":
		return true
	}
	return false
}

func isStaticGenericDiscriminatorVal(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) == 0 || len(s) > 48 {
		return false
	}
	if dynamicval.IsUUID(s) || dynamicval.IsUUIDNoDash(s) || reqBytesContainDateCandidate([]byte(s)) {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			c == '_' || c == '-' || c == '.' || c == '/' || c == ':'
		if !ok {
			return false
		}
	}
	return true
}

// extractGenericTextShapeBucket parses single-line plain-text Generic commands
// such as "READ own 1500000 2026-12-27\n", "WRITE log <uuid> 42.50\n", or
// "WRITE log id=<uuid> amount=50 date=2026-12-27\n".
func extractGenericTextShapeBucket(
	reqBuff [][]byte,
	raw []byte,
) (shape string, isWrite bool, slots []integrations.ShapeBucketSlot, ok bool) {
	if !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return "", false, nil, false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.ContainsAny(trimmed, "\r\n") {
		return "", false, nil, false
	}
	// Avoid misclassifying raw SQL, RESP arrays, or JSON as simple text tokens.
	if trimmed[0] == '{' || trimmed[0] == '[' || trimmed[0] == '*' {
		return "", false, nil, false
	}
	for _, b := range trimmed {
		if b < 0x20 && b != '\t' {
			return "", false, nil, false
		}
	}
	fields := strings.Fields(string(trimmed))
	if len(fields) < 2 || len(fields) > genericShapeBucketMaxTextTok {
		return "", false, nil, false
	}
	verb := strings.ToLower(fields[0])
	if !isStaticGenericTextVerb(verb) {
		return "", false, nil, false
	}

	valStart := 1
	target := ""
	if len(fields) >= 3 && isStaticGenericTextTargetToken(fields[1]) {
		target = strings.ToLower(fields[1])
		valStart = 2
	}

	rawSlots := make([]rawGenericSlot, 0, len(fields)-valStart)
	var keySig strings.Builder
	for i := valStart; i < len(fields); i++ {
		tok := fields[i]
		if k, v, isKV := splitGenericTextKVToken(tok); isKV {
			rawSlots = append(rawSlots, rawGenericSlot{
				fieldName: k,
				val:       v,
			})
			keySig.WriteByte(',')
			keySig.WriteString(k)
		} else {
			rawSlots = append(rawSlots, rawGenericSlot{
				fieldName: "arg" + strconv.Itoa(i-valStart),
				val:       tok,
			})
			keySig.WriteString(",#")
		}
	}

	isWrite = !isGenericReadRequest(reqBuff)
	slots = classifyRawGenericSlots(rawSlots, false, isWrite, false)

	var sb strings.Builder
	sb.WriteString("text:")
	sb.WriteString(verb)
	if target != "" {
		sb.WriteByte(':')
		sb.WriteString(target)
	}
	sb.WriteString(":n=")
	sb.WriteString(strconv.Itoa(len(slots)))
	sb.WriteString(keySig.String())
	return sb.String(), isWrite, slots, true
}

func isStaticGenericTextVerb(v string) bool {
	if len(v) == 0 || len(v) > 24 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if (c < 'a' || c > 'z') && c != '_' && c != '-' {
			return false
		}
	}
	// Exclude SQL keywords so raw SQL statements stay on SQL/TDS extractors.
	switch v {
	case "select", "insert", "update", "delete", "merge", "create", "alter", "drop", "with", "exec", "execute":
		return false
	}
	return true
}

func isStaticGenericTextTargetToken(tok string) bool {
	if len(tok) == 0 || len(tok) > 32 || strings.ContainsAny(tok, "=@:/\\") {
		return false
	}
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

func splitGenericTextKVToken(tok string) (key, val string, ok bool) {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 || eq >= len(tok)-1 || eq > 32 {
		return "", "", false
	}
	k := strings.ToLower(tok[:eq])
	for i := 0; i < len(k); i++ {
		c := k[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' && c != '.' && c != '-' {
			return "", "", false
		}
	}
	if k[0] < 'a' || k[0] > 'z' {
		return "", "", false
	}
	return k, tok[eq+1:], true
}

// classifyRawGenericSlots maps extracted raw slots onto ShapeBucketSlot with
// strict SAFE / DATE / UUID / UNSAFE classification.
func classifyRawGenericSlots(
	rawSlots []rawGenericSlot,
	isTDS bool,
	isWrite bool,
	isTDSBareReceiptRec bool,
) []integrations.ShapeBucketSlot {
	hasUUIDSlot := false
	hasDateSlot := false
	for _, rs := range rawSlots {
		if rs.isNull {
			continue
		}
		t := strings.TrimSpace(rs.val)
		if rs.isGUID || isTDSValueUUIDCandidate(t) || dynamicval.IsUUID(t) || dynamicval.IsUUIDNoDash(t) || genericContainsEmbeddedUUID(t) {
			hasUUIDSlot = true
		} else if isGenericSlotDate(t) {
			hasDateSlot = true
		}
	}

	out := make([]integrations.ShapeBucketSlot, len(rawSlots))
	for i, rs := range rawSlots {
		trimmed := strings.TrimSpace(rs.val)
		sl := integrations.ShapeBucketSlot{
			FieldName:       rs.fieldName,
			Value:           rs.val,
			IsNullOrAbsent:  rs.isNull,
			CaseInsensitive: rs.caseInsensitive,
			TrimBlank:       true,
		}
		if rs.isNull {
			sl.Class = integrations.ShapeBucketSlotPlain
			out[i] = sl
			continue
		}
		// Check bare UUIDs and embedded/prefixed UUIDs (e.g. "sess:<uuid>")
		// BEFORE calendar dates so a random UUID containing an accidental
		// 8-digit YYYYMMDD run is never misclassified as ShapeBucketSlotDate.
		// Embedded/prefixed UUIDs classify directly as ShapeBucketSlotUnsafe so
		// non-UUID prefixes are never skipped or treated as bare UUIDs.
		if rs.isGUID || isTDSValueUUIDCandidate(trimmed) || dynamicval.IsUUID(trimmed) || dynamicval.IsUUIDNoDash(trimmed) {
			sl.Class = integrations.ShapeBucketSlotUUID
			out[i] = sl
			continue
		}
		if genericContainsEmbeddedUUID(trimmed) {
			sl.Class = integrations.ShapeBucketSlotUnsafe
			out[i] = sl
			continue
		}
		if isGenericSlotDate(trimmed) {
			sl.Class = integrations.ShapeBucketSlotDate
			out[i] = sl
			continue
		}
		// Positive-list default is enforced by ShapeBucketIndex's shared
		// classifier (SafeDifferentBucketKeyWithOptions); pass non-date,
		// non-UUID, non-unsafe-field scalars as ShapeBucketSlotPlain so the
		// shared index can hash them for preference and opt-in RefuseUnclear.
		if rs.forceUnsafe || isGenericUnsafeFieldName(rs.fieldName) ||
			isTDSWeekdayFieldName(rs.fieldName) ||
			(isTDS && !isWrite && hasDateSlot && isTDSUnnamedOrPositionalField(rs.fieldName) && isSingleDigitWeekdayVal(trimmed)) ||
			dynamicval.IsMeasuredEqualValue(rs.fieldName, trimmed) ||
			(isTDS && isWrite && isTDSBareReceiptRec && !hasUUIDSlot && isTDSBareReceiptIDSlot(rs.fieldName, trimmed)) {
			sl.Class = integrations.ShapeBucketSlotUnsafe
			out[i] = sl
			continue
		}
		sl.Class = integrations.ShapeBucketSlotPlain
		out[i] = sl
	}
	return out
}

func isGenericSlotDate(trimmed string) bool {
	if trimmed == "" {
		return false
	}
	// Reject pure 10/13/16/19-digit Unix epochs here so they route to UNSAFE
	// rather than calendar-date parsing.
	if isGenericEpochDigits(trimmed) {
		return false
	}
	pd := integrations.ParseShapeBucketDate(trimmed, 0)
	if pd.Kind == 1 || pd.Kind == 2 { // day or datetime
		return true
	}
	return reqBytesContainDateCandidate([]byte(trimmed))
}

func isGenericEpochDigits(s string) bool {
	n := len(s)
	if n != 10 && n != 13 && n != 16 && n != 19 {
		return false
	}
	for i := 0; i < n; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	p2 := int(s[0]-'0')*10 + int(s[1]-'0')
	return p2 >= 15 && p2 <= 22
}

// genericContainsEmbeddedUUID catches prefixed/delimited UUID tokens such as
// "sess:<uuid>" or "req-<uuid>" so they are never misclassified as plain IDs.
func genericContainsEmbeddedUUID(s string) bool {
	if len(s) <= 36 {
		return false
	}
	for i := 0; i+36 <= len(s); i++ {
		if s[i+8] == '-' && s[i+13] == '-' && s[i+18] == '-' && s[i+23] == '-' {
			sub := s[i : i+36]
			if isTDSValueUUIDCandidate(sub) || dynamicval.IsUUID(sub) {
				return true
			}
		}
	}
	return false
}

func isGenericUnsafeFieldName(fieldName string) bool {
	low := strings.ToLower(strings.TrimSpace(fieldName))
	if idx := strings.LastIndexAny(low, "./:"); idx >= 0 && idx+1 < len(low) {
		low = low[idx+1:]
	}
	switch low {
	case "count", "cnt", "attempt", "attempts", "retry", "retries", "step", "tick",
		"duration", "duration_ms", "durationms", "latency", "latency_ms", "latencyms",
		"elapsed", "elapsed_ms", "elapsedms", "took", "took_ms", "tookms",
		"response_ms", "responsems", "ms", "ns", "us",
		"cpu", "cpu_pct", "memory", "mem_mb", "rss", "rss_mb",
		"day_of_week", "dayofweek", "weekday", "dow", "hour", "minute", "second", "month", "day_of_year",
		"pid", "proc_id", "process_id", "tid", "thread_id", "thread", "worker", "host", "hostname",
		"locked_by", "lockedby", "lock_owner", "owner", "instance", "instance_id", "pod", "node",
		"port", "client_port", "src_port", "source_port", "ephemeral_port",
		"expires_in", "expiresin", "ttl", "max_age", "maxage", "countdown",
		"otp", "code", "pin", "verification_code", "verify_code", "totp",
		"tz", "timezone", "time_zone", "offset", "utc_offset", "ts", "timestamp",
		"deployment_id", "deploymentid",
		"seq", "sequence", "seq_id", "seqid",
		"nonce", "msg_random", "random",
		"trace", "trace_id", "traceid", "span", "span_id", "spanid",
		"request_id", "requestid", "req_id", "reqid",
		"correlation_id", "correlationid", "idempotency_key", "idempotencykey",
		"etag", "version", "generation":
		return true
	}
	return false
}

func isTDSBareReceiptIDSlot(fieldName, trimmed string) bool {
	low := strings.ToLower(strings.TrimSpace(fieldName))
	if idx := strings.LastIndexAny(low, "./:"); idx >= 0 && idx+1 < len(low) {
		low = low[idx+1:]
	}
	// Business columns are always SAFE even on SQL Server bare-receipt writes.
	switch low {
	case "amount", "price", "total", "cost", "fee", "balance", "qty", "quantity",
		"email", "mail", "customer", "customer_id", "user", "user_id", "username",
		"tenant", "tenant_id", "account", "account_id", "name", "status", "state",
		"currency", "country", "region", "product", "sku", "title", "note", "notes",
		"description", "message", "body", "payload", "text", "value", "kind", "type":
		return false
	}
	switch low {
	case "id", "log_id", "audit_id", "event_id", "row_id", "record_id", "entry_id", "pk", "n":
		return true
	}
	// Positional/unnamed single numeric or prefix-digit ID (e.g. "log-1600000").
	if isPlainNumericWord(trimmed) {
		return strings.HasPrefix(low, "p") && len(low) <= 3
	}
	return false
}

// genericAnswerEchoesRequestID reports whether the canonical answer echoes any
// request UUID or non-trivial ID slot value (ASCII/UTF-8 or UTF-16LE for TDS),
// e.g. "wrote-<uuid>", "row-<uuid>", or "{\"id\":\"<uuid>\"}".
func genericAnswerEchoesRequestID(canonResp []byte, slots []integrations.ShapeBucketSlot) bool {
	if len(canonResp) == 0 || len(slots) == 0 {
		return false
	}
	lowResp := bytes.ToLower(canonResp)
	for _, sl := range slots {
		if sl.IsNullOrAbsent || sl.Class == integrations.ShapeBucketSlotDate {
			continue
		}
		v := strings.TrimSpace(sl.Value)
		if len(v) < 6 {
			continue
		}
		lowVal := strings.ToLower(v)
		if bytes.Contains(lowResp, []byte(lowVal)) {
			return true
		}
		if sl.Class == integrations.ShapeBucketSlotUUID {
			nodash := strings.ReplaceAll(lowVal, "-", "")
			if len(nodash) == 32 && bytes.Contains(lowResp, []byte(nodash)) {
				return true
			}
		}
		// Check UTF-16LE encoding for SQL Server TDS nvarchar result rows.
		if len(canonResp) >= 8 && canonResp[0] == 0x04 {
			if utf16ContainsCI(canonResp, lowVal) {
				return true
			}
		}
	}
	return false
}

func utf16ContainsCI(haystack []byte, lowASCII string) bool {
	u16 := utf16.Encode([]rune(lowASCII))
	if len(u16) == 0 || len(haystack) < len(u16)*2 {
		return false
	}
	needle := make([]byte, len(u16)*2)
	for i, w := range u16 {
		needle[2*i] = byte(w)
		needle[2*i+1] = byte(w >> 8)
	}
	// Lowercase ASCII code units in haystack copy for case-insensitive match.
	lowered := make([]byte, len(haystack))
	copy(lowered, haystack)
	for i := 0; i+1 < len(lowered); i += 2 {
		if lowered[i+1] == 0 && lowered[i] >= 'A' && lowered[i] <= 'Z' {
			lowered[i] += 'a' - 'A'
		}
	}
	if bytes.Contains(lowered, needle) {
		return true
	}
	// Also check odd byte offset alignment inside TDS token streams.
	if len(lowered) > 1 {
		copy(lowered, haystack)
		for i := 1; i+1 < len(lowered); i += 2 {
			if lowered[i+1] == 0 && lowered[i] >= 'A' && lowered[i] <= 'Z' {
				lowered[i] += 'a' - 'A'
			}
		}
		return bytes.Contains(lowered, needle)
	}
	return false
}
