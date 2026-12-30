package generic

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"hash/fnv"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// tdsSQLTextHasDMLWrite reports whether text contains a real SQL DML/DDL write
// verb (INSERT/UPDATE/DELETE/MERGE/DROP/ALTER/CREATE/TRUNCATE), excluding
// locking reads such as SELECT... WITH (UPDLOCK, READPAST).
func tdsSQLTextHasDMLWrite(text string) bool {
	if text == "" {
		return false
	}
	cleaned := stripTDSSQLQuotedIdents(stripSQLCommentsPreserveQuotedIdents(text, true))
	upper := strings.ToUpper(cleaned)
	for _, tok := range strings.FieldsFunc(upper, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	}) {
		switch tok {
		case "INSERT", "UPDATE", "DELETE", "MERGE", "DROP", "ALTER", "CREATE", "TRUNCATE":
			return true
		}
	}
	return false
}

func isTDSOutsideWritePacket(buf []byte) bool {
	if len(buf) < 8 || (buf[0] != 0x01 && buf[0] != 0x03) {
		return false
	}
	pktType, payload, ok := reassembleTDSPacket(buf)
	if !ok {
		return false
	}
	if pktType == 0x01 {
		lSQL, okL := decodeUTF16LEString(skipTDSAllHeaders(payload))
		if !okL || !isPlausibleTDSSQLText(lSQL) {
			return false
		}
		if innerSQL, okInner := extractTDSExecSpExecuteSQLInnerSQL(lSQL); okInner {
			return tdsSQLTextHasDMLWrite(innerSQL)
		}
		return tdsSQLTextHasDMLWrite(lSQL)
	}
	if _, stmt, okStmt := extractTDSRPCStatementText(payload); okStmt && isPlausibleTDSSQLText(stmt) {
		return tdsSQLTextHasDMLWrite(stmt)
	}
	rpc, okR := parseTDSRPCRequest(payload)
	if !okR || len(rpc.params) == 0 {
		return false
	}
	for i := 0; i < len(rpc.params) && i < 3; i++ {
		s := strings.TrimSpace(rpc.params[i].val)
		if s == "" || !isPlausibleTDSSQLText(s) {
			continue
		}
		if tdsSQLTextHasDMLWrite(s) {
			return true
		}
	}
	return false
}

// zeroTDSPreparedHandleInResponse zeroes the 4-byte server-assigned integer
// prepared statement handle inside valid 0xAC RETURNVALUE tokens of a TDS 0x04
// response stream (sp_prepare / sp_prepexec) so rising handles on one
// connection are treated as receipt noise rather than application data.
func zeroTDSPreparedHandleInResponse(out []byte) {
	for pos := 0; pos < len(out); {
		if pos+8 > len(out) || out[pos] != 0x04 {
			return
		}
		pktLen := int(binary.BigEndian.Uint16(out[pos+2 : pos+4]))
		if pktLen < 8 || pos+pktLen > len(out) {
			return
		}
		body := out[pos+8 : pos+pktLen]
		for i := 0; i+12 <= len(body); i++ {
			if body[i] != 0xac {
				continue
			}
			hdrVal := int(binary.LittleEndian.Uint16(body[i+1 : i+3]))
			isTDS72 := hdrVal == 0
			isTDS71Len := hdrVal >= 10 && i+3+hdrVal <= len(body)
			if !isTDS72 && !isTDS71Len {
				continue
			}
			nameLen := int(body[i+3])
			if nameLen > 32 {
				continue
			}
			base := i + 4 + nameLen*2
			if base+1 >= len(body) {
				continue
			}
			if body[base] != 0x01 && body[base] != 0x02 {
				continue
			}
			metaLens := []int{5}
			if isTDS72 {
				metaLens = []int{7, 5}
			}
			for _, metaLen := range metaLens {
				tPos := base + metaLen
				if tPos >= len(body) {
					continue
				}
				var valStart, endPos int
				switch body[tPos] {
				case 0x38: // INT4TYPE
					if tPos+5 > len(body) {
						continue
					}
					valStart, endPos = tPos+1, tPos+5
				case 0x26: // INTNTYPE
					if tPos+7 > len(body) || body[tPos+1] != 0x04 || body[tPos+2] != 0x04 {
						continue
					}
					valStart, endPos = tPos+3, tPos+7
				default:
					continue
				}
				if isTDS71Len && !isTDS72 && endPos != i+3+hdrVal {
					continue
				}
				body[valStart] = 0
				body[valStart+1] = 0
				body[valStart+2] = 0
				body[valStart+3] = 0
				i = endPos - 1
				break
			}
		}
		pos += pktLen
	}
}

func isTDSPrepareOrPrepExecMock(m *models.Mock) bool {
	if m == nil || len(m.Spec.GenericRequests) == 0 {
		return false
	}
	raw, ok := recordedPayloadsBytes(m.Spec.GenericRequests, 64*1024)
	if !ok || len(raw) < 8 || raw[0] != 0x03 {
		return false
	}
	_, payload, okP := reassembleTDSPacket(raw)
	if !okP {
		return false
	}
	procID, _, okStmt := extractTDSRPCStatementText(payload)
	return okStmt && (procID == 11 || procID == 13)
}

// genericCanonicalAnswerBytesForPause extracts recorded GenericResponses bytes
// and zeroes transport/protocol server-generated receipt bytes that change per
// connection or write without carrying application data:
// - SQL Server TDS 0x04 tabular result packets: header bytes 4..7 (SPID,
// PacketID, Window) on every packet in the stream, plus 0xAC prepared
// handles for sp_prepare (11) / sp_prepexec (13).
// - MQTT 4-byte publish acks (PUBACK 0x40, PUBREC 0x50, PUBREL 0x62,
// PUBCOMP 0x70): bytes 2..3 (Packet Identifier).
// - AMQP 0-9-1 frames (ending with 0xCE): bytes 1..2 (channel) and, on
// Basic.Ack (class 60, method 80), bytes 11..18 (delivery-tag).
type genericReceiptOnlyShapeKey struct {
	shapeKey string
	n        int
	digest   uint64
	first    *models.Mock
	last     *models.Mock
}

func hashReceiptShapeCands(shapeCands []*models.Mock) uint64 {
	h := fnv.New64a()
	var sep [1]byte
	for _, c := range shapeCands {
		if c != nil {
			_, _ = h.Write([]byte(c.Name))
			_, _ = h.Write(sep[:])
			if sig, ok := genericSingleRespSig(c); ok {
				_, _ = h.Write([]byte(sig.typ))
				_, _ = h.Write(sep[:])
				_, _ = h.Write([]byte(sig.data))
			} else {
				_, _ = h.Write(genericCanonicalAnswerBytesForPause(c))
			}
		}
		_, _ = h.Write(sep[:])
	}
	return h.Sum64()
}

func genericMockIsBareReceipt(m *models.Mock) bool {
	if m == nil {
		return false
	}
	return integrations.IsSingleAnswerBytesReceiptOnly(
		integrations.OutsideAnswerKindGeneric,
		genericCanonicalAnswerBytesForPause(m),
	)
}

func isGenericOutsideBrokerProtocolWrite(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	if frames, ok := parseAMQP091Frames(raw); ok && len(frames) > 0 {
		return true
	}
	if _, _, ok := extractStrictWriteTarget(raw); ok {
		return true
	}
	if units, _, ok := splitMQTTPublishUnits(raw); ok && len(units) > 0 {
		return true
	}
	if units, ok := splitSTOMPSendUnits(raw); ok && len(units) > 0 {
		return true
	}
	if _, ok := parseLDAPBERRequestOp(raw); ok {
		return true
	}
	return false
}

func genericShapeIsReceiptOnly(echo *genericDynamicEchoState, echoEpoch uint64, shapeKey string, shapeCands []*models.Mock) bool {
	if len(shapeCands) == 0 {
		return false
	}
	var key genericReceiptOnlyShapeKey
	useCache := echo != nil && shapeKey != ""
	if useCache {
		key = genericReceiptOnlyShapeKey{
			shapeKey: shapeKey,
			n:        len(shapeCands),
			digest:   hashReceiptShapeCands(shapeCands),
			first:    shapeCands[0],
			last:     shapeCands[len(shapeCands)-1],
		}
		echo.mu.Lock()
		if echo.epoch == echoEpoch && echo.receiptOnlyShapes != nil {
			if v, ok := echo.receiptOnlyShapes[key]; ok {
				echo.mu.Unlock()
				return v
			}
		}
		echo.mu.Unlock()
	}
	firstBytes := genericCanonicalAnswerBytesForPause(shapeCands[0])
	res := integrations.IsSingleAnswerBytesReceiptOnly(integrations.OutsideAnswerKindGeneric, firstBytes)
	if res && len(shapeCands) > 1 {
		for _, c := range shapeCands[1:] {
			if !bytes.Equal(genericCanonicalAnswerBytesForPause(c), firstBytes) {
				res = false
				break
			}
		}
	}
	if useCache {
		echo.mu.Lock()
		if echo.epoch == echoEpoch {
			if echo.receiptOnlyShapes == nil {
				echo.receiptOnlyShapes = make(map[genericReceiptOnlyShapeKey]bool, 8)
			}
			if len(echo.receiptOnlyShapes) < 256 {
				echo.receiptOnlyShapes[key] = res
			}
		}
		echo.mu.Unlock()
	}
	return res
}

func genericCanonicalAnswerBytesForPause(m *models.Mock) []byte {
	if m == nil || len(m.Spec.GenericResponses) == 0 {
		return nil
	}
	var raw bytes.Buffer
	for _, p := range m.Spec.GenericResponses {
		for _, msg := range p.Message {
			if msg.Data == "" {
				continue
			}
			if strings.EqualFold(string(msg.Type), "base64") || strings.EqualFold(string(msg.Type), "binary") {
				if dec, err := base64.StdEncoding.DecodeString(msg.Data); err == nil {
					raw.Write(dec)
					continue
				}
			}
			raw.WriteString(msg.Data)
		}
	}
	b := raw.Bytes()
	if len(b) == 0 {
		return nil
	}
	out := make([]byte, len(b))
	copy(out, b)

	// 1. SQL Server TDS 0x04 tabular result stream: zero SPID (bytes 4..5),
	// PacketID (byte 6), and Window (byte 7) on each valid packet header.
	if len(out) >= 8 && out[0] == 0x04 {
		validTDS := true
		off := 0
		for off < len(out) {
			if off+8 > len(out) || out[off] != 0x04 {
				validTDS = false
				break
			}
			pktLen := int(binary.BigEndian.Uint16(out[off+2 : off+4]))
			if pktLen < 8 || off+pktLen > len(out) {
				validTDS = false
				break
			}
			off += pktLen
		}
		if validTDS && off == len(out) {
			canon := make([]byte, 0, len(out))
			for pos := 0; pos < len(out); {
				pktLen := int(binary.BigEndian.Uint16(out[pos+2 : pos+4]))
				pkt := out[pos : pos+pktLen]
				// Strip leading TDS ResetConnection ack ENVCHANGE
				// (0xE3 0x03 0x00 0x12 0x00 0x00) so pooled and fresh
				// connection receipts canonicalize identically.
				stripReset := pktLen >= 14 &&
					pkt[8] == 0xe3 && pkt[9] == 0x03 && pkt[10] == 0x00 &&
					pkt[11] == 0x12 && pkt[12] == 0x00 && pkt[13] == 0x00
				start := len(canon)
				if stripReset {
					newLen := pktLen - 6
					canon = append(canon, pkt[0], pkt[1], byte(newLen>>8), byte(newLen), 0, 0, 0, 0)
					canon = append(canon, pkt[14:]...)
				} else {
					canon = append(canon, pkt...)
					canon[start+4] = 0
					canon[start+5] = 0
					canon[start+6] = 0
					canon[start+7] = 0
				}
				pos += pktLen
			}
			if isTDSPrepareOrPrepExecMock(m) {
				zeroTDSPreparedHandleInResponse(canon)
			}
			return canon
		}
	}

	// 2. MQTT PINGRESP (0xD0 0x00) frames carry no payload data; strip them
	// so [PINGRESP] and empty responses compare equal as no-data replies.
	// MQTT publish acks (PUBACK/PUBREC/PUBREL/PUBCOMP) zero Packet ID (2..3).
	if len(out)%2 == 0 {
		allPingResp := true
		for i := 0; i < len(out); i += 2 {
			if out[i] != 0xd0 || out[i+1] != 0x00 {
				allPingResp = false
				break
			}
		}
		if allPingResp {
			return nil
		}
	}
	if len(out) >= 4 && int(out[1]) == len(out)-2 && out[1] >= 2 {
		switch out[0] {
		case 0x40, 0x50, 0x62, 0x70:
			out[2] = 0
			out[3] = 0
			return out
		}
	}

	// 3. AMQP 0-9-1 frame stream: strip heartbeat frames (type 8, len 0) so
	// [heartbeat] vs empty vs [hb, hb] compare equal as no-data replies, and
	// zero channel (bytes 1..2) plus Basic.Ack delivery-tag (bytes 11..18).
	if len(out) >= 8 && (out[0] == 1 || out[0] == 2 || out[0] == 3 || out[0] == 8) {
		validAMQP := true
		off := 0
		for off < len(out) {
			if off+8 > len(out) {
				validAMQP = false
				break
			}
			ft := out[off]
			if ft != 1 && ft != 2 && ft != 3 && ft != 8 {
				validAMQP = false
				break
			}
			sz := int(binary.BigEndian.Uint32(out[off+3 : off+7]))
			if sz < 0 || off+7+sz+1 > len(out) || out[off+7+sz] != 0xce {
				validAMQP = false
				break
			}
			off += 7 + sz + 1
		}
		if validAMQP && off == len(out) {
			filtered := make([]byte, 0, len(out))
			for pos := 0; pos < len(out); {
				ft := out[pos]
				sz := int(binary.BigEndian.Uint32(out[pos+3 : pos+7]))
				frameLen := 7 + sz + 1
				if ft == 8 && sz == 0 {
					pos += frameLen
					continue
				}
				start := len(filtered)
				filtered = append(filtered, out[pos:pos+frameLen]...)
				filtered[start+1] = 0
				filtered[start+2] = 0
				if ft == 1 && sz >= 13 {
					classID := binary.BigEndian.Uint16(filtered[start+7 : start+9])
					methodID := binary.BigEndian.Uint16(filtered[start+9 : start+11])
					if classID == 60 && methodID == 80 { // Basic.Ack
						for k := 11; k < 19; k++ {
							filtered[start+k] = 0
						}
					}
				}
				pos += frameLen
			}
			if len(filtered) == 0 {
				return nil
			}
			return filtered
		}
	}

	return out
}

func appendGenericOutsideWriteDiffs(dst []integrations.OutsideWriteDiff, res dynamicMatchResult, matchedViaNoise bool) []integrations.OutsideWriteDiff {
	hasDiff := func(target integrations.OutsideWriteDiff) bool {
		for _, d := range dst {
			if d == target {
				return true
			}
		}
		return false
	}
	add := func(d integrations.OutsideWriteDiff) {
		if !hasDiff(d) {
			dst = append(dst, d)
		}
	}
	if matchedViaNoise || res.maskedInlineCount > 0 {
		add(integrations.OutsideWriteDiff{MarkedOrMasked: true})
	}
	if res.usedArrayReorder || res.usedUnorderedList {
		add(integrations.OutsideWriteDiff{ListOrderOnly: true})
	}
	if res.dynCount > 0 {
		hasNonDate := res.nonDateAppMadeInt || res.nonTimestampAppMadeInt ||
			len(res.nonDateAppMadeStrHashes) > 0 || res.nonDateAppMadeOverflow
		hasDate := res.sameTemplateDiffDateCount > 0 || res.sameDistDateCount > 0 || res.diffBareDateCount > 0
		if hasNonDate {
			add(integrations.OutsideWriteDiff{
				Verdict: dynamicval.VerdictAppMinted,
				Kind:    dynamicval.KindUUID,
			})
		}
		if hasDate || !hasNonDate {
			add(integrations.OutsideWriteDiff{
				Verdict:      dynamicval.VerdictAppMinted,
				Kind:         dynamicval.KindTimestamp,
				DateZoneRank: res.dateZoneRank,
			})
		}
	}
	if res.unclearCount > 0 && res.echoAppMadeCount > 0 && res.echoAppMadeCount+res.maskedInlineCount == res.unclearCount && !res.usedUnnamedPlainNumber {
		add(integrations.OutsideWriteDiff{
			Verdict: dynamicval.VerdictAppMinted,
			Kind:    dynamicval.KindUUID,
		})
	} else if res.unclearCount > res.maskedInlineCount || res.usedUnnamedPlainNumber {
		add(integrations.OutsideWriteDiff{Verdict: dynamicval.VerdictUnclear})
	}
	return dst
}

func classifyGenericOutsideWriteDiffs(res dynamicMatchResult, matchedViaNoise bool) []integrations.OutsideWriteDiff {
	return appendGenericOutsideWriteDiffs(nil, res, matchedViaNoise)
}

func genericJSONShapeSuffix(obj map[string]any) string {
	if len(obj) == 0 {
		return ""
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var disc string
	for _, dk := range []string{"op", "action", "type", "kind", "cmd", "event", "method"} {
		if rawV, ok := obj[dk]; ok {
			if sv, okS := rawV.(string); okS && len(sv) > 0 && len(sv) <= 32 {
				disc = dk + "=" + sv + ":"
				break
			}
		}
	}
	return disc + strings.Join(keys, ",")
}

func asciiLowerByte(ch byte) byte {
	if ch >= 'A' && ch <= 'Z' {
		return ch + ('a' - 'A')
	}
	return ch
}

// isStaticTDSShapeDiscriminator reports whether s is a short, static
// identifier-like row/op discriminator (e.g. "beat", "beat1", "noted", "bare",
// "list", "num", "one") that should partition distinct SQL Server write shapes
// without splitting dynamic IDs, UUIDs, hex tokens, dates, or worker names.
func isStaticTDSShapeDiscriminator(s string) bool {
	if len(s) == 0 || len(s) > 24 {
		return false
	}
	c0 := s[0]
	isAlpha0 := (c0 >= 'a' && c0 <= 'z') || (c0 >= 'A' && c0 <= 'Z')
	if !isAlpha0 {
		return false
	}
	allHex := true
	hasDigit := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if !isLetter && !isDigit && c != '_' {
			return false
		}
		if isDigit {
			hasDigit = true
		}
		isHexAlpha := (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isDigit && !isHexAlpha {
			allHex = false
		}
	}
	if len(s) >= 8 && allHex && hasDigit {
		return false
	}
	return true
}

func isTDSShapeDiscriminatorColumn(col string) bool {
	switch strings.ToLower(strings.TrimSpace(col)) {
	case "kind", "op", "action", "type", "cmd", "event", "row", "tag", "mode", "row_kind", "kind_name":
		return true
	}
	return false
}

// normalizeTDSSQLForShapeKey normalizes a full SQL Server statement for
// ShapeKey hashing: preserves all [bracketed] and "quoted" identifiers,
// table/column names, and prefixes such as SET NOCOUNT ON;, while stripping
// SQL comments and replacing dynamic literal values with '?' (preserving short
// static identifier string literals such as 'beat'/'one' so distinct row kinds
// never share one pause shape).
func normalizeTDSSQLForShapeKey(sqlText string) string {
	cleaned := stripSQLCommentsPreserveQuotedIdents(sqlText, false)
	cleaned = ruleADateRe.ReplaceAllString(cleaned, "${1}<date>${2}")
	cleaned = ruleAYearMonthRe.ReplaceAllString(cleaned, "${1}<ym>${2}")
	var keepStrLit []bool
	if toks, okTok := tokenizeTDSSQL(cleaned); okTok {
		_, tokCols := extractTDSSQLParamColumnMap(toks)
		for idx, tk := range toks {
			if tk.kind == tdsSQLTokString {
				keepStrLit = append(keepStrLit, isTDSShapeDiscriminatorColumn(tokCols[idx]) && isStaticTDSShapeDiscriminator(tk.text))
			}
		}
	}
	var b strings.Builder
	b.Grow(len(cleaned))
	inBracket := false
	inDQuote := false
	lastSpace := true
	strLitIdx := 0
	n := len(cleaned)
	for i := 0; i < n; {
		ch := cleaned[i]
		if inBracket {
			b.WriteByte(asciiLowerByte(ch))
			if ch == ']' {
				if i+1 < n && cleaned[i+1] == ']' {
					b.WriteByte(']')
					i += 2
					continue
				}
				inBracket = false
			}
			lastSpace = false
			i++
			continue
		}
		if inDQuote {
			b.WriteByte(asciiLowerByte(ch))
			if ch == '"' {
				if i+1 < n && cleaned[i+1] == '"' {
					b.WriteByte('"')
					i += 2
					continue
				}
				inDQuote = false
			}
			lastSpace = false
			i++
			continue
		}
		if ch == '[' {
			inBracket = true
			b.WriteByte('[')
			lastSpace = false
			i++
			continue
		}
		if ch == '"' {
			inDQuote = true
			b.WriteByte('"')
			lastSpace = false
			i++
			continue
		}
		// Single-quoted SQL string literal (including N'...').
		if ch == '\'' || ((ch == 'N' || ch == 'n') && i+1 < n && cleaned[i+1] == '\'') {
			keepThisLit := strLitIdx < len(keepStrLit) && keepStrLit[strLitIdx]
			strLitIdx++
			if ch != '\'' {
				i++
			}
			i++ // skip opening quote
			litStart := i
			hasEscaped := false
			for i < n {
				if cleaned[i] == '\'' {
					if i+1 < n && cleaned[i+1] == '\'' {
						hasEscaped = true
						i += 2
						continue
					}
					litEnd := i
					i++
					if keepThisLit && !hasEscaped {
						lit := cleaned[litStart:litEnd]
						b.WriteByte('\'')
						for k := 0; k < len(lit); k++ {
							b.WriteByte(asciiLowerByte(lit[k]))
						}
						b.WriteByte('\'')
						lastSpace = false
						goto nextChar
					}
					break
				}
				i++
			}
			b.WriteByte('?')
			lastSpace = false
		nextChar:
			continue
		}
		// Hex literal 0x... or standalone numeric literal.
		if ch >= '0' && ch <= '9' && (i == 0 || (!unicode.IsLetter(rune(cleaned[i-1])) && cleaned[i-1] != '_' && cleaned[i-1] != '@')) {
			if ch == '0' && i+1 < n && (cleaned[i+1] == 'x' || cleaned[i+1] == 'X') {
				i += 2
				for i < n && ((cleaned[i] >= '0' && cleaned[i] <= '9') || (cleaned[i] >= 'a' && cleaned[i] <= 'f') || (cleaned[i] >= 'A' && cleaned[i] <= 'F')) {
					i++
				}
			} else {
				for i < n && ((cleaned[i] >= '0' && cleaned[i] <= '9') || cleaned[i] == '.') {
					i++
				}
			}
			b.WriteByte('?')
			lastSpace = false
			continue
		}
		if unicode.IsSpace(rune(ch)) {
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
			i++
			continue
		}
		b.WriteByte(asciiLowerByte(ch))
		lastSpace = false
		i++
	}
	return strings.TrimSpace(b.String())
}

func (p *preparedGenericPayload) outsidePauseShapeKey() string {
	if p == nil {
		return ""
	}
	p.pauseShapeOnce.Do(func() {
		p.pauseShapeKey = genericOutsidePauseShapeKey(p.raw, [][]byte{p.raw}, p)
	})
	return p.pauseShapeKey
}

func genericOutsidePauseShapeKey(liveRaw []byte, reqBuff [][]byte, livePrep *preparedGenericPayload) string {
	base := genericOutsideWriteShape(reqBuff)
	if base == "" {
		return ""
	}
	if _, target, ok := extractStrictWriteTarget(liveRaw); ok && target != "" {
		return "generic:" + base + ":" + target
	}
	// SQL Server TDS: always parse the FULL request (never truncated at 1024B)
	// and hash the complete normalized statement with [bracketed] identifiers
	// preserved. Return "" on unparseable packets rather than a colliding key.
	if len(liveRaw) >= 8 && (liveRaw[0] == 0x01 || liveRaw[0] == 0x03) && isTDSOutsideWritePacket(liveRaw) {
		pktType, payload, ok := reassembleTDSPacket(liveRaw)
		if !ok {
			return ""
		}
		var sqlText string
		var discSuffix string
		if pktType == 0x01 {
			if lSQL, okSQL := decodeUTF16LEString(skipTDSAllHeaders(payload)); okSQL && isPlausibleTDSSQLText(lSQL) {
				if innerSQL, okInner := extractTDSExecSpExecuteSQLInnerSQL(lSQL); okInner {
					sqlText = innerSQL
				} else {
					sqlText = lSQL
				}
			}
		} else if _, stmt, okStmt := extractTDSRPCStatementText(payload); okStmt && isPlausibleTDSSQLText(stmt) {
			sqlText = stmt
			if tdsMeta, okMeta := extractTDSOutsideReadMeta(liveRaw); okMeta {
				for _, sl := range tdsMeta.slots {
					if isTDSShapeDiscriminatorColumn(sl.field) && isStaticTDSShapeDiscriminator(sl.val) {
						discSuffix = "|" + strings.ToLower(strings.TrimSpace(sl.field)) + "=" + strings.ToLower(sl.val)
						break
					}
				}
			}
		}
		norm := normalizeTDSSQLForShapeKey(sqlText)
		if norm == "" {
			return ""
		}
		sum := sha256.Sum256([]byte(norm + discSuffix))
		return "generic:tds:" + hex.EncodeToString(sum[:12])
	}
	if livePrep != nil && livePrep.isJSON {
		if cv, ok := livePrep.jsonVal.(*compiledJSONObj); ok && cv != nil {
			if suffix := genericJSONShapeSuffix(cv.byKey); suffix != "" {
				return "generic:" + base + ":" + suffix
			}
		}
		// Top-level JSON arrays or primitives lack unique object schema keys.
		return ""
	}
	if pkt, okMQTT := parseMQTTPublishPacket(liveRaw); okMQTT && pkt.topic != "" {
		return "generic:mqtt:" + pkt.topic
	}
	if frame, okST := parseSTOMPSendFrame(liveRaw); okST && frame.destination != "" {
		return "generic:stomp:" + frame.destination
	}
	if idx := bytes.IndexByte(liveRaw, '{'); idx >= 0 && idx < len(liveRaw) {
		if decoded, ok := decodeJSONUseNumber(bytes.TrimSpace(liveRaw[idx:])); ok {
			if obj, okObj := decoded.(map[string]any); okObj {
				if suffix := genericJSONShapeSuffix(obj); suffix != "" {
					prefix := genericNormalizedTextShapePrefix(liveRaw[:idx])
					if prefix != "" && len(prefix) <= 128 {
						return "generic:" + base + ":" + prefix + ":" + suffix
					}
					return "generic:" + base + ":" + suffix
				}
			}
		}
	}
	// Coarse protocol/binary shapes without a unique endpoint/statement target
	// return "" so distinct operations never share cached hasData state.
	return ""
}

func isDynamicTextShapeID(s string) bool {
	if len(s) == 36 && s[8] == '-' && s[13] == '-' && s[18] == '-' && s[23] == '-' {
		for i := 0; i < 36; i++ {
			if i == 8 || i == 13 || i == 18 || i == 23 {
				continue
			}
			c := s[i]
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return false
			}
		}
		return true
	}
	if len(s) >= 16 {
		hasDigit := false
		for i := 0; i < len(s); i++ {
			c := s[i]
			if c >= '0' && c <= '9' {
				hasDigit = true
				continue
			}
			if c >= 'a' && c <= 'f' {
				continue
			}
			return false
		}
		return hasDigit
	}
	return false
}

// genericNormalizedTextShapePrefix preserves static command/topic words before
// a JSON body while folding dynamic per-call numbers, UUIDs, and hex IDs (e.g.
// "set sess:<uuid> 0 3600 88" -> "set sess:<id> <n> <n> <n>") so distinct
// topics stay isolated without splitting one command across per-call IDs.
func genericNormalizedTextShapePrefix(raw []byte) string {
	fields := strings.Fields(strings.ToLower(string(raw)))
	if len(fields) == 0 {
		return ""
	}
	norm := make([]string, 0, len(fields))
	for _, f := range fields {
		if isPlainNumericWord(f) {
			norm = append(norm, "<n>")
			continue
		}
		if isDynamicTextShapeID(f) {
			norm = append(norm, "<id>")
			continue
		}
		if isGenericSlotDate(f) {
			norm = append(norm, "<date>")
			continue
		}
		if colon := strings.LastIndexByte(f, ':'); colon > 0 && colon < len(f)-1 {
			tail := f[colon+1:]
			if isDynamicTextShapeID(tail) || isPlainNumericWord(tail) {
				norm = append(norm, f[:colon+1]+"<id>")
				continue
			}
		}
		norm = append(norm, f)
	}
	return strings.Join(norm, " ")
}

func isGenericNoReplyPublish(reqBuff [][]byte, amqpConfirmed map[uint16]bool) bool {
	if isAMQP091NoReplyLiveCall(reqBuff, amqpConfirmed) {
		return true
	}
	total := totalBytes(reqBuff)
	if total <= 0 || total > maxGenericDynamicValBytes {
		return false
	}
	raw := joinChunksBounded(reqBuff, total)
	if units, _, ok := splitMQTTPublishUnits(raw); ok && len(units) > 0 {
		allQoS0 := true
		for _, u := range units {
			if len(u) == 0 || (u[0]&0x06) != 0 {
				allQoS0 = false
				break
			}
		}
		if allQoS0 {
			return true
		}
	}
	if units, ok := splitSTOMPSendUnits(raw); ok && len(units) > 0 {
		allNoReceipt := true
		for _, u := range units {
			frame, okF := parseSTOMPSendFrame(u)
			if !okF {
				allNoReceipt = false
				break
			}
			for _, h := range frame.headers {
				if strings.EqualFold(h.name, "receipt") && strings.TrimSpace(h.val) != "" {
					allNoReceipt = false
					break
				}
			}
			if !allNoReceipt {
				break
			}
		}
		if allNoReceipt {
			return true
		}
	}
	return false
}

// matchOutsideChangedWrite routes non-exact outside-of-test Generic and SQL
// Server writes through integrations.DecideOutsideChangedCall so every path
// obeys the single shared present-pause and no-reuse rule.
//
// Return values:
// - matched: chosen recording (nil if refused or no shape candidate fit)
// - exhausted: true when serving a no-data/heartbeat repeat after all
// recordings were used (caller must serve without deleting/consuming)
// - refusePause: true when the shared pause guard explicitly refused the
// call (caller MUST refuse immediately without falling through to Rule A)
func matchOutsideChangedWrite(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	reqBuff [][]byte,
	candidates []*models.Mock,
	refused map[any]struct{},
	cache *genericOutsideCache,
	baseOpts dynamicval.Options,
) (matched *models.Mock, exhausted bool, refusePause bool, exactSwitchOK bool, bindings []genericDynamicBinding, outScope genericDynamicScopeKey, outHasScope bool) {
	return matchOutsideChangedWritePool(ctx, logger, mockDb, reqBuff, candidates, false, "direct", formatDirectPoolTag(candidates), refused, cache, baseOpts)
}

// genericOutsideWriteRefusesCandidate reports whether a non-TDS, non-broker
// Generic outside write must refuse candidate m: at app start ordinary writes
// follow v3.13.23 while never-recorded lock names stay refused; after app
// start bare-receipt writes obey the shared admit list exclusively, and
// data-bearing writes refuse when an unmasked unclear diff is echoed in the
// answer (e.g. wrote-<other>) or is not admitted by the shared admit list and
// carries a non-UUID, non-timestamp unclear pair.
func genericOutsideWriteRefusesCandidate(enforceBareReceiptAdmit, atAppStart bool, isBareReceipt bool, cand *models.Mock, res dynamicMatchResult) bool {
	// Any data-bearing write (including SQL Server INSERT... OUTPUT and
	// Generic wrote-<id>) whose recorded answer echoes a differing unmasked
	// unclear token must refuse rather than returning a foreign ID.
	if !isBareReceipt && (res.anyUnclear || res.unclearCount > 0) && res.unclearCount > res.maskedInlineCount &&
		cand != nil && len(res.unclearRecTokens) > 0 && genericReadMockEchoesUnclearRecToken(cand, res.unclearRecTokens) {
		return true
	}
	if atAppStart {
		// At app start (before the first test), ordinary bare-receipt writes
		// match v3.13.23; only a never-recorded lock name on a known lock table
		// (or an echoed foreign ID above) refuses.
		return isGenericLockNameWriteRefusal(cand, res)
	}
	if !enforceBareReceiptAdmit {
		return false
	}
	if isBareReceipt {
		return res.bareReceiptWriteRefused
	}
	if cand != nil {
		if recRaw, ok := mockRecordedRawBounded(cand); ok && isTDSOutsideWritePacket(recRaw) {
			if res.maskedInlineCount <= 0 || res.unclearCount <= res.maskedInlineCount || !res.bareReceiptWriteRefused {
				return false
			}
			if len(res.unclearRecTokens) == 0 {
				return true
			}
			// Fall through to the unclearRecTokens check below so non-UUID/
			// non-date diffs (e.g. never-recorded references) refuse while
			// UUID-shape/date trace tokens stay admitted.
		}
	}
	if !res.anyUnclear && res.unclearCount == 0 {
		return false
	}
	if res.unclearCount <= res.maskedInlineCount {
		return false
	}
	if !res.bareReceiptWriteRefused {
		return false
	}
	if len(res.unclearRecTokens) > 0 {
		for i, tok := range res.unclearRecTokens {
			tr := strings.TrimSpace(tok)
			if tr == "" {
				continue
			}
			tl := ""
			if i < len(res.unclearLiveTokens) {
				tl = strings.TrimSpace(res.unclearLiveTokens[i])
			}
			recOK := dynamicval.IsUUID(tr) || isUUIDShapeToken(tr) || isDateOrTimeLeaf(tr)
			liveOK := tl != "" && (dynamicval.IsUUID(tl) || isUUIDShapeToken(tl) || isDateOrTimeLeaf(tl))
			if !recOK || !liveOK {
				return true
			}
		}
	}
	return false
}

// isGenericLockNameWriteRefusal delegates to the shared two-tier lock
// classifier (integrations.ClassifyLockShape) and field-scoped refusal policy
// (integrations.LockNameRefusalPolicy) so ordinary business tables stay on the
// v3.13.23 path while never-recorded lock names refuse in every state.
func isGenericLockNameWriteRefusal(cand *models.Mock, res dynamicMatchResult) bool {
	if cand == nil || (!res.anyUnclear && res.unclearCount == 0) || res.unclearCount <= res.maskedInlineCount {
		return false
	}
	if !res.bareReceiptWriteRefused {
		return false
	}
	recRaw, ok := mockRecordedRawBounded(cand)
	if !ok || len(recRaw) == 0 {
		return false
	}
	payload := string(recRaw)
	target := extractGenericWriteTableContext(recRaw)
	if target == "" {
		target = payload
	}
	isLockShape := integrations.ClassifyLockShape(target, payload)
	if !isLockShape {
		return false
	}
	field := res.unclearField
	if !integrations.IsLockNameField(field) {
		// Positional lock key in plain-text write commands such as
		// "WRITE shedlock job1 lock_until=...": map word 2 to "name" when it
		// matches the differing unclear recorded token.
		f := strings.Fields(payload)
		if len(f) >= 3 && len(res.unclearRecTokens) > 0 && strings.TrimSpace(res.unclearRecTokens[0]) == f[2] {
			field = "name"
		}
	}
	if integrations.LockNameRefusalPolicy(isLockShape, field) != integrations.OutsideRecordingWriteRefuseLockName {
		return false
	}
	for i, tok := range res.unclearRecTokens {
		tr := strings.TrimSpace(tok)
		if tr == "" {
			continue
		}
		tl := ""
		if i < len(res.unclearLiveTokens) {
			tl = strings.TrimSpace(res.unclearLiveTokens[i])
		}
		recOK := dynamicval.IsUUID(tr) || isUUIDShapeToken(tr) || isDateOrTimeLeaf(tr)
		liveOK := tl != "" && (dynamicval.IsUUID(tl) || isUUIDShapeToken(tl) || isDateOrTimeLeaf(tl))
		if !recOK || !liveOK {
			return true
		}
	}
	return false
}

func isUUIDShapeToken(s string) bool {
	if len(s) == 36 {
		for i := 0; i < 36; i++ {
			switch i {
			case 8, 13, 18, 23:
				if s[i] != '-' {
					return false
				}
			default:
				c := s[i]
				if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
					return false
				}
			}
		}
		return true
	}
	if len(s) == 32 {
		for i := 0; i < 32; i++ {
			c := s[i]
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
				return false
			}
		}
		return true
	}
	return false
}

// confirmTDSOutsideListWrite confirms SQL Server outside list writes (e.g.
// INSERT ... OUTPUT INSERTED.no with new/repeated UUIDs) like v3.13.23 in both
// states with a notice, preferring unused present-pause candidates via atomic
// storeClaim before falling back to any unused or exhausted recording.
func confirmTDSOutsideListWrite(
	ctx context.Context, logger *zap.Logger, root integrations.MockMemDb, cands []*models.Mock,
	liveRaw []byte, liveShapeKey string, inOpenTest bool, refused map[any]struct{},
	isUsed func(*models.Mock) bool, allowed func(*models.Mock) bool,
) (*models.Mock, bool) {
	curPause, sched, hasSched := integrations.CurrentPauseIndex(root)
	storeClaim := genericShapeBucketStoreClaimOf(ctx)
	for _, pass := range []int{0, 1, 2} {
		for _, m := range cands {
			if m == nil || len(m.Spec.GenericResponses) == 0 || (allowed != nil && !allowed(m)) || isRefusedMock(refused, m) || genericRespEchoesForeignRecordedUUID(m, liveRaw) {
				continue
			}
			if rawResp := genericCanonicalAnswerBytesForPause(m); len(rawResp) < 8 || rawResp[0] != 0x04 {
				continue
			}
			if pass == 0 && (isUsed(m) || (hasSched && sched != nil && func() bool { p, ok := integrations.RecordingPauseIndex(sched, m); return !ok || p != curPause }())) {
				continue
			}
			if pass == 1 && isUsed(m) {
				continue
			}
			if pass < 2 && storeClaim != nil && storeClaim.claim != nil && storeClaim.claimed != m {
				if !storeClaim.claim(m) {
					continue
				}
				storeClaim.claimed = m
			}
			if logger != nil {
				logger.Warn("confirming SQL Server outside list write with new UUID to match baseline",
					zap.String("shape", liveShapeKey), zap.String("mock", m.Name), zap.Bool("openTest", inOpenTest))
			}
			return m, pass == 2
		}
	}
	return nil, false
}

func matchOutsideChangedWritePool(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	reqBuff [][]byte,
	pool []*models.Mock,
	includeSpentBg bool,
	scopeTag string,
	extraTag string,
	refused map[any]struct{},
	cache *genericOutsideCache,
	baseOpts dynamicval.Options,
) (matched *models.Mock, exhausted bool, refusePause bool, exactSwitchOK bool, bindings []genericDynamicBinding, outScope genericDynamicScopeKey, outHasScope bool) {
	if (len(pool) == 0 && !includeSpentBg) || (ctx != nil && ctx.Err() != nil) {
		return nil, false, false, false, nil, genericDynamicScopeKey{}, false
	}
	if baseOpts.AppZone == nil {
		baseOpts.AppZone = integrations.AppZoneOf(ctx)
	}
	total := totalBytes(reqBuff)
	if total == 0 || total > maxGenericDynamicValBytes {
		return nil, false, false, false, nil, genericDynamicScopeKey{}, false
	}
	liveRaw := joinChunksBounded(reqBuff, total)
	livePrep := getOrPrepareLivePayload(ctx, liveRaw)
	if livePrep == nil {
		return nil, false, false, false, nil, genericDynamicScopeKey{}, false
	}
	liveShapeKey := livePrep.outsidePauseShapeKey()
	sentReq := newSentRequest(reqBuff)
	echo, echoEpoch, scopeKey, hasScope := getGenericDynamicEcho(mockDb)
	root := unwrapGenericBaseDB(mockDb)
	if root == nil {
		root = mockDb
	}

	claimEpoch := outsideWriteClaimEpoch(mockDb, echoEpoch)
	isGloballySpent := func(m *models.Mock) bool {
		if m == nil {
			return false
		}
		key := genericRefusedKey(m)
		if echo != nil && echo.isOutsideWriteClaimed(claimEpoch, key) {
			return true
		}
		if cache != nil && (cache.isDeleted(m.Name) || cache.isUsed(m.Name)) {
			return true
		}
		return integrations.IsRecordingUsed(mockDb, m) || integrations.OutsideUsedBetween(mockDb, m.Name) || integrations.IsOutsidePoolUsed(mockDb, m.Name) || isOutsideServedOnDB(mockDb, m) || wasBgMockServed(mockDb, m)
	}
	isUsed := func(m *models.Mock) bool {
		if m == nil {
			return false
		}
		if _, skip := refused[genericRefusedKey(m)]; skip {
			return true
		}
		return isGloballySpent(m)
	}

	// In non-exact mode (KEPLOY_PROVEN off), CloseActiveTestWindow leaves
	// OutsideTestView false while clearing IsTestWindowActive on the root
	// MockManager. Treat that closed window as between-tests so pause-scoped
	// outside writes still go through DecideOutsideChangedCall.
	inOpenTest := !integrations.OutsideTestView(mockDb) && !genericIsNonExactWindowClosed(mockDb)
	nonExact := genericIsNonExactRealStore(mockDb)

	exactRepeatSwitchAllowed := func(f outsideWriteScoredCand) bool {
		if f.byNoise {
			return true
		}
		res := f.res
		if !res.matched || res.unclearCount > 0 || res.anyUnclear || res.mostlyDiffTextCount > 0 ||
			res.usedArrayReorder || res.usedUnorderedList {
			return false
		}
		hasNonDate := res.nonDateAppMadeInt || res.nonTimestampAppMadeInt ||
			len(res.nonDateAppMadeStrHashes) > 0 || res.nonDateAppMadeOverflow
		return !hasNonDate
	}

	var fits []outsideWriteScoredCand
	var fitSet map[*models.Mock]bool
	var scoredByMock map[*models.Mock]outsideWriteScoredCand
	var allShape []*models.Mock
	var bindingsByMock map[*models.Mock][]genericDynamicBinding
	work := 0
	limitHit := false
	usedShared := false
	sharedAllShape := false
	hasSharedReceiptOnly := false
	sharedShapeReceiptOnly := false
	prunedPlainNumber := false
	sawRefusedPlainNumber := false
	sawRefusedBareReceipt := false
	sawRefusedTDSWhereKey := false
	sawNonWhereKeyCand := false
	isBrokerWrite := isGenericOutsideBrokerProtocolWrite(liveRaw)
	atAppStart := genericIsAtAppStart(mockDb, inOpenTest)
	enforceBareReceiptAdmit := !isBrokerWrite && !isGenericOutsideHandshakeOrLogin(liveRaw)
	isLockShape := isGenericOrTDSLockShape(liveRaw)
	var pauseRule5 *integrations.LearnedMarkRule5Lookup

	if sbeHandled, sbeMatched, sbeRefuse, sbeBindings := tryGenericShapeBucketOutsideWrite(
		ctx, mockDb, reqBuff, liveRaw, livePrep, pool, includeSpentBg,
		inOpenTest, atAppStart, scopeTag, extraTag,
		echo, echoEpoch, claimEpoch, scopeKey, hasScope, baseOpts, cache, refused, isGloballySpent,
	); sbeHandled {
		if sbeRefuse {
			return nil, false, true, false, nil, genericDynamicScopeKey{}, false
		}
		return sbeMatched, false, false, false, sbeBindings, scopeKey, hasScope
	}

	scanRes, _, attempted, scanErr := runSharedOutsideWriteShapeScan(
		ctx, logger, mockDb, pool, includeSpentBg,
		liveRaw, liveShapeKey, inOpenTest, nonExact, scopeTag, extraTag,
	)
	var evalSkippedOpt func(candDiffByMock map[*models.Mock][]integrations.OutsideWriteDiff) bool
	if attempted && scanErr == nil && scanRes.Complete {
		st := scanRes.Summary.state
		if st == nil || st.totalMocks == 0 {
			return nil, false, false, false, nil, genericDynamicScopeKey{}, false
		}
		st.ensureSorted()
		liveHasDate := reqBytesContainDateCandidate(liveRaw)
		if len(st.groups) == 1 && len(st.noisyMocks) == 0 && !st.groups[0].hasDateCand && !liveHasDate {
			return matchOutsideChangedWriteHomogeneousFast(
				ctx, logger, mockDb, root, reqBuff, liveRaw, livePrep, liveShapeKey,
				echo, echoEpoch, scopeKey, hasScope, inOpenTest, baseOpts, isUsed, st.groups[0],
			)
		}
		usedShared = true
		if len(st.noisyMocks) == 0 {
			sharedShapeReceiptOnly = st.isReceiptOnly(echo, echoEpoch, liveShapeKey)
			hasSharedReceiptOnly = true
			if liveShapeKey != "" {
				allShape = st.allSorted
				sharedAllShape = true
			}
			// O(1) shared-shape check before pairwise list
			// comparison across st.groups. On a distinct data-bearing write
			// shape with zero noisy mocks, any canonical UUID strictly INSIDE
			// a JSON list that appears in zero recordings of the shape (and is
			// neither inbound nor bound) cannot fit any recording without a
			// non-date list diff, so refuse immediately without scanning.
			if !atAppStart && !sharedShapeReceiptOnly && st.hasDistinctDataAnswers() &&
				(baseOpts.IsInboundPair == nil || baseOpts.LookupInboundRecHashes != nil) {
				var listAppMade *genericShapeAppMadeInfo
				if liveShapeKey != "" {
					listAppMade = getOrBuildGenericShapeAppMadeInfo(mockDb, liveShapeKey, st.allSorted, nil)
				}
				if listUUIDs := genericLiveJSONListUUIDsWithAppMade(liveRaw, listAppMade); len(listUUIDs) > 0 {
					recUUIDSet := st.recordedUUIDSet()
					for _, u := range listUUIDs {
						if _, okRec := recUUIDSet[u]; okRec {
							continue
						}
						if baseOpts.LookupInboundRecHashes != nil && len(baseOpts.LookupInboundRecHashes(u)) > 0 {
							continue
						}
						if echo != nil && echo.hasBoundLiveVal(scopeKey, hasScope, u) {
							continue
						}
						if livePrep.isTDSPacket() && isTDSOutsideWritePacket(liveRaw) && !isLockShape {
							allowOutside := func(m *models.Mock) bool {
								return genericOutsideMockBelongsToNoTest(mockDb, m) || (inOpenTest && integrations.InBackground(mockDb, m.Name))
							}
							if chosen, exhausted := confirmTDSOutsideListWrite(ctx, logger, root, st.allSorted, liveRaw, liveShapeKey, inOpenTest, refused, isUsed, allowOutside); chosen != nil {
								return chosen, exhausted, false, false, nil, scopeKey, hasScope
							}
						}
						return nil, false, true, false, nil, genericDynamicScopeKey{}, false
					}
				}
			}
		}
		fitSet = make(map[*models.Mock]bool, 4)
		scoredByMock = make(map[*models.Mock]outsideWriteScoredCand, 4)
		bindingsByMock = make(map[*models.Mock][]genericDynamicBinding, 4)
		var tdsHookRecLookup func(val string) bool
		if hasPayloadHook() && livePrep != nil && livePrep.isTDSPacket() {
			tdsHookRecLookup = newTDSHookRecordedLookup(ctx, mockDb, st.allSorted)
		}
		for _, m := range st.noisyMocks {
			if ctx != nil && ctx.Err() != nil {
				return nil, false, false, false, nil, genericDynamicScopeKey{}, false
			}
			if work >= genericDynamicTotalNodesLimit {
				limitHit = true
				break
			}
			candNoise := util.NewNoiseChecker(m.Noise)
			if sentReq.isRecorded(m.Spec.GenericRequests, candNoise, false) {
				if liveShapeKey != "" {
					allShape = append(allShape, m)
				}
				sc := outsideWriteScoredCand{m: m, byNoise: true}
				fitSet[m] = true
				scoredByMock[m] = sc
				fits = append(fits, sc)
				continue
			}
			recPrep := echo.getOrPrepareCandidate(m, echoEpoch)
			if recPrep == nil {
				continue
			}
			if liveShapeKey != "" {
				if recPrep.outsidePauseShapeKey() != liveShapeKey {
					continue
				}
				allShape = append(allShape, m)
			}
			opts := baseOpts
			opts.RecordedAt = m.Spec.ReqTimestampMock
			res := matchGenericDynamicPreparedWithLookupsModePIIHook(ctx, recPrep, livePrep, opts, echo, scopeKey, hasScope, true, candNoise, nil, nil, false, "", tdsHookRecLookup, &work, true)
			if res.aborted {
				if ctx != nil && ctx.Err() != nil {
					return nil, false, false, false, nil, genericDynamicScopeKey{}, false
				}
				limitHit = true
				break
			}
			candIsBareReceipt := genericMockIsBareReceipt(m)
			if !res.matched || res.opaqueBinaryDiff || res.unclearReason == "binary_frame_diff" || res.unclearReason == "token_count_unclear" {
				if res.usedUnnamedPlainNumber {
					sawRefusedPlainNumber = true
				}
				if res.verdict.refusedTDSWhereKey {
					sawRefusedTDSWhereKey = true
				} else {
					sawNonWhereKeyCand = true
				}
				if genericOutsideWriteRefusesCandidate(enforceBareReceiptAdmit, atAppStart, candIsBareReceipt, m, res) {
					sawRefusedBareReceipt = true
				}
				continue
			}
			if genericOutsideWriteRefusesCandidate(enforceBareReceiptAdmit, atAppStart, candIsBareReceipt, m, res) {
				sawRefusedBareReceipt = true
				continue
			}
			if len(res.bindings) > 0 {
				bindingsByMock[m] = res.bindings
			}
			sc := outsideWriteScoredCand{m: m, res: res}
			fitSet[m] = true
			scoredByMock[m] = sc
			fits = append(fits, sc)
		}
		liveWriteUUIDs := collectGenericRawUUIDs(liveRaw)
		curPauseLoop, schedLoop, hasSchedLoop := integrations.CurrentPauseIndex(root)
		optFitCount := 0
		curPauseOptFits := 0
		var optFitMocks []*models.Mock
		var skippedOptGroups []*outsideWritePreparedGroup
		allowOptSkipPool := len(st.groups) > 64
		inCurPauseMock := func(m *models.Mock) bool {
			if !hasSchedLoop || schedLoop == nil || curPauseLoop < 0 || m == nil {
				return true
			}
			pIdx, okP := integrations.RecordingPauseIndex(schedLoop, m)
			return okP && pIdx == curPauseLoop
		}
		evalGroup := func(g *outsideWritePreparedGroup, allowOptSkip bool) {
			if limitHit {
				return
			}
			if ctx != nil && ctx.Err() != nil {
				return
			}
			if work >= genericDynamicTotalNodesLimit {
				limitHit = true
				return
			}
			if allowOptSkip && liveShapeKey != "" && !sharedAllShape {
				allShape = append(allShape, g.mocks...)
			}
			// Once we already hold 2 optimal fallback fits (and 2 in the
			// present pause when applicable), skip differing-UUID groups in
			// nanoseconds instead of running full JSON/TDS dynamicval on
			// hundreds of differing-UUID recordings per caller.
			if allowOptSkip && allowOptSkipPool && len(liveWriteUUIDs) > 0 && optFitCount >= 16 && (curPauseOptFits >= 16 || !inCurPauseMock(g.rep)) {
				stillUnused := false
				for _, fm := range optFitMocks {
					if !isUsed(fm) {
						stillUnused = true
						break
					}
				}
				if !stillUnused {
					optFitMocks = optFitMocks[:0]
					optFitCount = 0
					curPauseOptFits = 0
				} else {
					var rawCheck []byte
					var okRC bool
					if g.repPrep != nil && len(g.repPrep.raw) > 0 {
						rawCheck, okRC = g.repPrep.raw, true
					} else {
						rawCheck, okRC = mockRecordedRawBounded(g.rep)
					}
					if okRC && !genericRawContainsAllUUIDs(rawCheck, liveWriteUUIDs) {
						skippedOptGroups = append(skippedOptGroups, g)
						return
					}
				}
			}
			if !g.hasDateCand && !liveHasDate {
				noteGenericCandidateVisitForTest()
				opts := baseOpts
				if g.rep != nil {
					opts.RecordedAt = g.rep.Spec.ReqTimestampMock
				}
				res := matchGenericDynamicPreparedWithLookupsModePIIHook(ctx, g.repPrep, livePrep, opts, echo, scopeKey, hasScope, true, nil, nil, nil, false, "", tdsHookRecLookup, &work, true)
				if res.aborted {
					if ctx != nil && ctx.Err() != nil {
						return
					}
					limitHit = true
					return
				}
				grpIsBareReceipt := (hasSharedReceiptOnly && sharedShapeReceiptOnly) || genericMockIsBareReceipt(g.rep)
				applyGenericPauseOrderNumberAdmit(
					ctx, mockDb, g.rep, g.repPrep, livePrep, liveRaw, pool, opts,
					echo, scopeKey, hasScope, nil, tdsHookRecLookup, &work,
					inOpenTest, atAppStart, liveHasDate, grpIsBareReceipt, &pauseRule5, &res,
				)
				if !res.matched || res.opaqueBinaryDiff || res.unclearReason == "binary_frame_diff" || res.unclearReason == "token_count_unclear" {
					if res.usedUnnamedPlainNumber {
						sawRefusedPlainNumber = true
					}
					if res.verdict.refusedTDSWhereKey {
						sawRefusedTDSWhereKey = true
					} else {
						sawNonWhereKeyCand = true
					}
					if genericOutsideWriteRefusesCandidate(enforceBareReceiptAdmit, atAppStart, grpIsBareReceipt, g.rep, res) {
						sawRefusedBareReceipt = true
					}
					return
				}
				if genericOutsideWriteRefusesCandidate(enforceBareReceiptAdmit, atAppStart, grpIsBareReceipt, g.rep, res) {
					sawRefusedBareReceipt = true
					return
				}
				if hasSharedReceiptOnly && res.usedUnnamedPlainNumber && (!sharedShapeReceiptOnly || !genericReleasedWouldAnswer(g.rep, reqBuff)) {
					prunedPlainNumber = true
					return
				}
				for _, m := range g.mocks {
					if len(res.bindings) > 0 {
						bindingsByMock[m] = res.bindings
					}
					sc := outsideWriteScoredCand{m: m, res: res}
					fitSet[m] = true
					scoredByMock[m] = sc
					fits = append(fits, sc)
					if !res.usedUnnamedPlainNumber && (!liveHasDate || res.sameDistDateCount > 0) && !isUsed(m) {
						optFitCount++
						optFitMocks = append(optFitMocks, m)
						if inCurPauseMock(m) {
							curPauseOptFits++
						}
					}
				}
				return
			}
			for j, m := range g.mocks {
				if j&63 == 0 && ctx != nil && ctx.Err() != nil {
					return
				}
				if work >= genericDynamicTotalNodesLimit {
					limitHit = true
					break
				}
				noteGenericCandidateVisitForTest()
				opts := baseOpts
				opts.RecordedAt = m.Spec.ReqTimestampMock
				res := matchGenericDynamicPreparedWithLookupsModePIIHook(ctx, g.repPrep, livePrep, opts, echo, scopeKey, hasScope, true, nil, nil, nil, false, "", tdsHookRecLookup, &work, true)
				if res.aborted {
					if ctx != nil && ctx.Err() != nil {
						return
					}
					limitHit = true
					break
				}
				candIsBareReceipt := genericMockIsBareReceipt(m)
				applyGenericPauseOrderNumberAdmit(
					ctx, mockDb, m, g.repPrep, livePrep, liveRaw, pool, opts,
					echo, scopeKey, hasScope, nil, tdsHookRecLookup, &work,
					inOpenTest, atAppStart, liveHasDate, candIsBareReceipt, &pauseRule5, &res,
				)
				if !res.matched || res.opaqueBinaryDiff || res.unclearReason == "binary_frame_diff" || res.unclearReason == "token_count_unclear" {
					if res.usedUnnamedPlainNumber {
						sawRefusedPlainNumber = true
					}
					if res.verdict.refusedTDSWhereKey {
						sawRefusedTDSWhereKey = true
					} else {
						sawNonWhereKeyCand = true
					}
					if genericOutsideWriteRefusesCandidate(enforceBareReceiptAdmit, atAppStart, candIsBareReceipt, m, res) {
						sawRefusedBareReceipt = true
					}
					continue
				}
				if genericOutsideWriteRefusesCandidate(enforceBareReceiptAdmit, atAppStart, candIsBareReceipt, m, res) {
					sawRefusedBareReceipt = true
					continue
				}
				if len(res.bindings) > 0 {
					bindingsByMock[m] = res.bindings
				}
				sc := outsideWriteScoredCand{m: m, res: res}
				fitSet[m] = true
				scoredByMock[m] = sc
				fits = append(fits, sc)
				if !res.usedUnnamedPlainNumber && (!liveHasDate || res.sameDistDateCount > 0) && !isUsed(m) {
					optFitCount++
					optFitMocks = append(optFitMocks, m)
					if inCurPauseMock(m) {
						curPauseOptFits++
					}
				}
			}
		}
		for _, g := range st.groups {
			if limitHit {
				break
			}
			if ctx != nil && ctx.Err() != nil {
				return nil, false, false, false, nil, genericDynamicScopeKey{}, false
			}
			evalGroup(g, true)
		}
		if len(skippedOptGroups) > 0 && !limitHit {
			evalSkippedOpt = func(candDiffByMock map[*models.Mock][]integrations.OutsideWriteDiff) bool {
				addedUnused := false
				for len(skippedOptGroups) > 0 && !limitHit {
					if ctx != nil && ctx.Err() != nil {
						return false
					}
					g := skippedOptGroups[0]
					skippedOptGroups = skippedOptGroups[1:]
					prevLen := len(fits)
					evalGroup(g, false)
					for k := prevLen; k < len(fits); k++ {
						f := fits[k]
						if candDiffByMock != nil && f.m != nil {
							candDiffByMock[f.m] = appendGenericOutsideWriteDiffs(nil, f.res, f.byNoise)
						}
						if !isUsed(f.m) {
							addedUnused = true
						}
					}
					if addedUnused {
						return true
					}
				}
				return addedUnused
			}
			hasUnusedFit := false
			for _, f := range fits {
				if !isUsed(f.m) {
					hasUnusedFit = true
					break
				}
			}
			if !hasUnusedFit {
				evalSkippedOpt(nil)
			}
		}
	}

	if !usedShared {
		candidates := pool
		if includeSpentBg {
			candidates = collectOpenTestBgWriteCandidates(mockDb, pool)
		}
		if len(candidates) == 0 {
			return nil, false, false, false, nil, genericDynamicScopeKey{}, false
		}
		if bRes := runOutsideWriteBatchedFallback(
			ctx, mockDb, root, reqBuff, liveRaw, livePrep, liveShapeKey, candidates,
			inOpenTest, atAppStart, nonExact, includeSpentBg, scopeTag, extraTag,
			echo, scopeKey, hasScope, baseOpts, isUsed, enforceBareReceiptAdmit, isLockShape,
		); bRes.handled {
			if sc := genericShapeBucketStoreClaimOf(ctx); sc != nil && sc.claimed != nil {
				preClaimed := sc.claimed
				prevIsUsed := isUsed
				isUsed = func(m *models.Mock) bool {
					if m == preClaimed {
						return false
					}
					return prevIsUsed(m)
				}
			}
			fits = bRes.fits
			allShape = bRes.allShape
			bindingsByMock = bRes.bindingsByMock
			if bindingsByMock == nil {
				bindingsByMock = make(map[*models.Mock][]genericDynamicBinding)
			}
			fitSet = make(map[*models.Mock]bool, len(fits))
			scoredByMock = make(map[*models.Mock]outsideWriteScoredCand, len(fits))
			for _, f := range fits {
				fitSet[f.m] = true
				scoredByMock[f.m] = f
			}
			sawRefusedPlainNumber = bRes.sawRefusedPlainNumber
			sawRefusedTDSWhereKey = bRes.sawRefusedTDSWhereKey
			sawNonWhereKeyCand = bRes.sawNonWhereKeyCand
			sawRefusedBareReceipt = bRes.sawRefusedBareReceipt
			limitHit = bRes.limitHit
		} else {
			genericOutsideWriteFallbackPasses.Add(1)
			fitSet = make(map[*models.Mock]bool, 4)
			scoredByMock = make(map[*models.Mock]outsideWriteScoredCand, 4)
			bindingsByMock = make(map[*models.Mock][]genericDynamicBinding, 4)
			var tdsHookRecLookup func(val string) bool
			if hasPayloadHook() && livePrep != nil && livePrep.isTDSPacket() {
				tdsHookRecLookup = newTDSHookRecordedLookup(ctx, mockDb, candidates)
			}
			for i, m := range candidates {
				if i&63 == 0 && ctx != nil && ctx.Err() != nil {
					return nil, false, false, false, nil, genericDynamicScopeKey{}, false
				}
				if work >= genericDynamicTotalNodesLimit {
					limitHit = true
					break
				}
				if m == nil || len(m.Spec.GenericRequests) == 0 {
					continue
				}
				if !genericOutsideMockBelongsToNoTest(mockDb, m) && (!inOpenTest || !integrations.InBackground(mockDb, m.Name)) {
					continue
				}
				var candNoise *util.NoiseChecker
				if genericMockHasRequestMask(m) && len(m.Noise) > 0 {
					candNoise = echo.getNoiseChecker(m.Noise)
					if sentReq.isRecorded(m.Spec.GenericRequests, candNoise, false) {
						if liveShapeKey != "" {
							allShape = append(allShape, m)
						}
						sc := outsideWriteScoredCand{m: m, byNoise: true}
						fitSet[m] = true
						scoredByMock[m] = sc
						fits = append(fits, sc)
						continue
					}
				}
				recPrep := echo.getOrPrepareCandidate(m, echoEpoch)
				if recPrep == nil {
					continue
				}
				if liveShapeKey != "" {
					candKey := recPrep.outsidePauseShapeKey()
					if candKey != liveShapeKey {
						continue
					}
					allShape = append(allShape, m)
				}
				opts := baseOpts
				opts.RecordedAt = m.Spec.ReqTimestampMock
				res := matchGenericDynamicPreparedWithLookupsModePIIHook(ctx, recPrep, livePrep, opts, echo, scopeKey, hasScope, true, candNoise, nil, nil, false, "", tdsHookRecLookup, &work, true)
				if res.aborted {
					if ctx != nil && ctx.Err() != nil {
						return nil, false, false, false, nil, genericDynamicScopeKey{}, false
					}
					limitHit = true
					break
				}
				candIsBareReceipt := genericMockIsBareReceipt(m)
				applyGenericPauseOrderNumberAdmit(
					ctx, mockDb, m, recPrep, livePrep, liveRaw, pool, opts,
					echo, scopeKey, hasScope, candNoise, tdsHookRecLookup, &work,
					inOpenTest, atAppStart, reqBytesContainDateCandidate(liveRaw), candIsBareReceipt, &pauseRule5, &res,
				)
				if !res.matched || res.opaqueBinaryDiff || res.unclearReason == "binary_frame_diff" || res.unclearReason == "token_count_unclear" {
					if res.usedUnnamedPlainNumber {
						sawRefusedPlainNumber = true
					}
					if res.verdict.refusedTDSWhereKey {
						sawRefusedTDSWhereKey = true
					} else {
						sawNonWhereKeyCand = true
					}
					if genericOutsideWriteRefusesCandidate(enforceBareReceiptAdmit, atAppStart, candIsBareReceipt, m, res) {
						sawRefusedBareReceipt = true
					}
					continue
				}
				if genericOutsideWriteRefusesCandidate(enforceBareReceiptAdmit, atAppStart, candIsBareReceipt, m, res) {
					sawRefusedBareReceipt = true
					continue
				}
				if len(res.bindings) > 0 {
					bindingsByMock[m] = res.bindings
				}
				sc := outsideWriteScoredCand{m: m, res: res}
				fitSet[m] = true
				scoredByMock[m] = sc
				fits = append(fits, sc)
			}
		}
	}
	if sawRefusedTDSWhereKey && !sawNonWhereKeyCand && len(fits) == 0 {
		return nil, false, true, false, nil, genericDynamicScopeKey{}, false
	}
	if enforceBareReceiptAdmit && sawRefusedBareReceipt && len(fits) == 0 {
		return nil, false, true, false, nil, genericDynamicScopeKey{}, false
	}
	if limitHit && len(fits) == 0 {
		return nil, false, false, false, nil, genericDynamicScopeKey{}, false
	}

	if hasPayloadHook() && len(fits) > 1 {
		hasHookMatch := false
		for _, f := range fits {
			if f.res.hookValueMatched && !f.res.hookValueMismatched {
				hasHookMatch = true
				break
			}
		}
		if hasHookMatch {
			kept := make([]outsideWriteScoredCand, 0, len(fits))
			for _, f := range fits {
				if f.res.hookValueMismatched {
					delete(fitSet, f.m)
					delete(scoredByMock, f.m)
					delete(bindingsByMock, f.m)
					continue
				}
				kept = append(kept, f)
			}
			if len(kept) > 0 {
				fits = kept
			}
		}
	}

	hasUnusedFit := false
	for _, f := range fits {
		if !isUsed(f.m) {
			hasUnusedFit = true
			break
		}
	}

	// Narrow fitting candidates only over unused fits when any unused fit
	// exists, so a better-fitting used recording can never hide unused
	// recordings of the same shape.
	bestUnusedFits := func() []outsideWriteScoredCand {
		var pool []outsideWriteScoredCand
		for _, f := range fits {
			if !isUsed(f.m) {
				pool = append(pool, f)
			}
		}
		if len(pool) <= 1 {
			return pool
		}
		hasNoConflict := false
		for _, f := range pool {
			if !f.res.echoConflict {
				hasNoConflict = true
				break
			}
		}
		if hasNoConflict {
			tmp := make([]outsideWriteScoredCand, 0, len(pool))
			for _, f := range pool {
				if !f.res.echoConflict {
					tmp = append(tmp, f)
				}
			}
			if len(tmp) > 0 {
				pool = tmp
			}
		}
		maxSameDist := 0
		for _, f := range pool {
			if f.res.sameDistDateCount > maxSameDist {
				maxSameDist = f.res.sameDistDateCount
			}
		}
		if maxSameDist > 0 && len(pool) > 1 {
			tmp := make([]outsideWriteScoredCand, 0, len(pool))
			for _, f := range pool {
				if f.res.sameDistDateCount == maxSameDist {
					tmp = append(tmp, f)
				}
			}
			if len(tmp) > 0 {
				pool = tmp
			}
		}
		if len(pool) > 1 {
			minZoneRank := pool[0].res.dateZoneRank
			for _, f := range pool[1:] {
				if f.res.dateZoneRank < minZoneRank {
					minZoneRank = f.res.dateZoneRank
				}
			}
			tmp := make([]outsideWriteScoredCand, 0, len(pool))
			for _, f := range pool {
				if f.res.dateZoneRank == minZoneRank {
					tmp = append(tmp, f)
				}
			}
			if len(tmp) > 0 {
				pool = tmp
			}
		}
		minDiffs := -1
		for _, f := range pool {
			d := 0
			if !f.byNoise {
				d = f.res.dynCount + f.res.unclearCount
			}
			if minDiffs < 0 || d < minDiffs {
				minDiffs = d
			}
		}
		if minDiffs >= 0 && len(pool) > 1 {
			tmp := make([]outsideWriteScoredCand, 0, len(pool))
			for _, f := range pool {
				d := 0
				if !f.byNoise {
					d = f.res.dynCount + f.res.unclearCount
				}
				if d == minDiffs {
					tmp = append(tmp, f)
				}
			}
			if len(tmp) > 0 {
				pool = tmp
			}
		}
		sort.SliceStable(pool, func(i, j int) bool {
			return earlierRecordedGeneric(pool[i].m, pool[j].m)
		})
		return pool
	}

	pickBestDiffs := func(pool []outsideWriteScoredCand) []integrations.OutsideWriteDiff {
		if len(pool) == 0 {
			return nil
		}
		bestIdx := 0
		for i, f := range pool {
			if f.byNoise || f.res.unclearCount == 0 {
				bestIdx = i
				break
			}
		}
		return appendGenericOutsideWriteDiffs(nil, pool[bestIdx].res, pool[bestIdx].byNoise)
	}

	var shapeReceiptOnly bool
	if hasSharedReceiptOnly {
		shapeReceiptOnly = sharedShapeReceiptOnly
	} else {
		shapeCheckCands := allShape
		if len(shapeCheckCands) == 0 && len(fits) > 0 {
			shapeCheckCands = make([]*models.Mock, len(fits))
			for i, f := range fits {
				shapeCheckCands[i] = f.m
			}
		}
		shapeReceiptOnly = len(shapeCheckCands) > 0 && genericShapeIsReceiptOnly(echo, echoEpoch, liveShapeKey, shapeCheckCands)
	}
	if len(fits) > 0 {
		keptFits := make([]outsideWriteScoredCand, 0, len(fits))
		for _, f := range fits {
			if !f.byNoise && f.res.usedUnnamedPlainNumber && (!shapeReceiptOnly || !genericReleasedWouldAnswer(f.m, reqBuff)) {
				prunedPlainNumber = true
				delete(fitSet, f.m)
				delete(scoredByMock, f.m)
				delete(bindingsByMock, f.m)
				continue
			}
			keptFits = append(keptFits, f)
		}
		fits = keptFits
	}
	if prunedPlainNumber && len(fits) == 0 {
		return nil, false, true, false, nil, genericDynamicScopeKey{}, false
	}
	// When a data-bearing write has an exact non-date match (every non-date
	// ID/list item equals the live request and only the clock/date moved),
	// restrict fits/fitSet to those exact-ID recordings so a recorded write
	// never gets matched to a different write's receipt in another pause.
	if !shapeReceiptOnly && len(fits) > 1 && genericLiveRawHasDroppedListDynamic(reqBuff, liveRaw, livePrep) {
		hasExactNonDate := false
		for _, f := range fits {
			if !f.byNoise && !genericLiveHasNonDateDynamicDiff(f.res) && !isUsed(f.m) {
				hasExactNonDate = true
				break
			}
		}
		if hasExactNonDate {
			exactFits := make([]outsideWriteScoredCand, 0, len(fits))
			for _, f := range fits {
				if f.byNoise || !genericLiveHasNonDateDynamicDiff(f.res) {
					exactFits = append(exactFits, f)
				} else {
					delete(fitSet, f.m)
				}
			}
			if len(exactFits) > 0 {
				fits = exactFits
			}
		}
	}

	var shapeCands []*models.Mock
	var preferredUnused []*models.Mock
	var diffs []integrations.OutsideWriteDiff
	var diffPool []outsideWriteScoredCand

	if liveShapeKey != "" && len(allShape) > 0 {
		// Pass all recordings of the shape (used and unused) in recorded order
		// to the shared pause guard with Fits set per recording, so a used
		// recording never hides remaining unused ones and a non-fitting sibling
		// is never served silently.
		if !sharedAllShape {
			sort.SliceStable(allShape, func(i, j int) bool {
				return earlierRecordedGeneric(allShape[i], allShape[j])
			})
		}
		shapeCands = allShape
		if hasUnusedFit {
			if best := bestUnusedFits(); len(best) > 0 {
				preferredUnused = make([]*models.Mock, len(best))
				for i, f := range best {
					preferredUnused[i] = f.m
				}
				diffPool = best
				diffs = pickBestDiffs(best)
			}
		}
		if len(diffPool) == 0 && len(fits) > 0 {
			diffPool = fits
			diffs = pickBestDiffs(fits)
		} else if len(diffPool) == 0 {
			diffs = []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}}
		}
	} else {
		if len(fits) == 0 {
			return nil, false, prunedPlainNumber || (enforceBareReceiptAdmit && sawRefusedBareReceipt), false, nil, genericDynamicScopeKey{}, false
		}
		sort.SliceStable(fits, func(i, j int) bool {
			return earlierRecordedGeneric(fits[i].m, fits[j].m)
		})
		shapeCands = make([]*models.Mock, len(fits))
		for i, f := range fits {
			shapeCands[i] = f.m
		}
		if hasUnusedFit {
			if best := bestUnusedFits(); len(best) > 0 {
				preferredUnused = make([]*models.Mock, len(best))
				for i, f := range best {
					preferredUnused[i] = f.m
				}
				diffPool = best
				diffs = pickBestDiffs(best)
			}
		}
		if len(diffPool) == 0 {
			diffPool = fits
			diffs = pickBestDiffs(fits)
		}
	}

	hasCleanFit := false
	for _, f := range diffPool {
		if f.byNoise || f.res.unclearCount == 0 {
			hasCleanFit = true
			break
		}
	}

	allFitsServedNonFitting := len(fits) > 0 && echo != nil
	if allFitsServedNonFitting {
		for _, f := range fits {
			if !isUsed(f.m) || !echo.isOutsideWriteServedNonFitting(genericRefusedKey(f.m)) {
				allFitsServedNonFitting = false
				break
			}
		}
	}

	// Between tests: run the non-fitting similarity and WHO block when NO
	// recording of this shape fits (len(fits) == 0) OR when every fitting
	// recording was already used as a non-fitting fallback (in which case the
	// shared guard ignores those fits and would otherwise serve an unrelated
	// tenant/user sibling). Whenever any other fitting recording exists, pass
	// isUsed unchanged so the shared guard returns FallbackReleased when a
	// present-pause sibling remains unused.
	reqIsUsed := isUsed
	var nonFitBlocked map[*models.Mock]bool
	if !inOpenTest && len(shapeCands) > 0 && (len(fits) == 0 || allFitsServedNonFitting) {
		for _, m := range shapeCands {
			if fitSet[m] || isUsed(m) {
				continue
			}
			blocked := !genericReleasedWouldAnswer(m, reqBuff)
			if !blocked {
				if recRaw, okR := mockRecordedRawBounded(m); okR &&
					(outsideRuleAViolatesChangedWHOGuard(recRaw, liveRaw, baseOpts) ||
						outsideNonFitViolatesKnownRecordedValue(recRaw, liveRaw, baseOpts)) {
					blocked = true
				}
			}
			if blocked {
				if nonFitBlocked == nil {
					nonFitBlocked = make(map[*models.Mock]bool, 4)
				}
				nonFitBlocked[m] = true
			}
		}
		if len(nonFitBlocked) > 0 {
			reqIsUsed = func(m *models.Mock) bool {
				return isUsed(m) || nonFitBlocked[m]
			}
		}
	}

	parserFits := func(m *models.Mock) bool {
		if !fitSet[m] {
			return false
		}
		if inOpenTest && hasCleanFit {
			sc := scoredByMock[m]
			return sc.byNoise || sc.res.unclearCount == 0
		}
		return true
	}

	// Early O(1) refusal for brand-new list-ID writes on distinct data-bearing
	// shapes before running the per-caller owner-field pass over all shapeCands:
	// when ALL fitting candidates have a non-date dynamic diff inside a digested
	// JSON list (no exact-ID fit exists) and the shape carries distinct data
	// answers, every candidate would be refused after DecideOutsideChangedCall.
	if !atAppStart && len(fits) > 0 &&
		genericLiveRawHasDroppedListDynamic(reqBuff, liveRaw, livePrep) &&
		genericShapeHasDistinctDataAnswers(shapeCands) {
		allNewListID := true
		for _, f := range fits {
			if f.byNoise || f.m == nil || !genericLiveHasNonDateDynamicDiff(f.res) || !genericWriteListHasNewNonDateID(f.m, liveRaw, baseOpts) {
				allNewListID = false
				break
			}
		}
		if allNewListID {
			if livePrep.isTDSPacket() && isTDSOutsideWritePacket(liveRaw) && !isLockShape {
				fitMocks := make([]*models.Mock, 0, len(fits))
				for _, f := range fits {
					fitMocks = append(fitMocks, f.m)
				}
				if chosen, exhausted := confirmTDSOutsideListWrite(ctx, logger, root, fitMocks, liveRaw, liveShapeKey, inOpenTest, refused, isUsed, nil); chosen != nil {
					return chosen, exhausted, false, false, bindingsByMock[chosen], scopeKey, hasScope
				}
			}
			return nil, false, true, false, nil, genericDynamicScopeKey{}, false
		}
	}

	// Shared exact-field-owner filter (integrations.FilterOutsideFieldOwners):
	// - When parser-fit candidates >= 2, pass ONLY parser-fitting recordings
	// and narrow Fits(c) = parserFits(c) && (!ownerDecided || ownerFit[c]).
	// - Between tests when len(fits) == 0 and >= 2 non-blocked shape
	// candidates exist (e.g. a moving counter prevented dynamic fit while
	// partition/tenant IDs distinguish workers), run the same filter so
	// worker A never swaps with worker B while keeping weak-field abstain
	// intact.
	var ownerDecided bool
	var ownerAllowed map[*models.Mock]bool
	var refreshOwnerAllowed func()
	liveOwnerFieldsOrig, liveOwnerFieldNames := livePrep.outsideOwnerFields()
	if len(shapeCands) >= 2 {
		curPause, sched, hasSched := integrations.CurrentPauseIndex(root)
		appStartCutoff := genericAppStartCutoff(mockDb)
		// Copy liveOwnerFields so omitted-field augmentation never mutates livePrep's cached map.
		liveOwnerFields := make(map[string]string, len(liveOwnerFieldsOrig)+2)
		for k, v := range liveOwnerFieldsOrig {
			liveOwnerFields[k] = v
		}
		fieldNames := make(map[string]string, len(liveOwnerFieldNames)+2)
		for k, v := range liveOwnerFieldNames {
			fieldNames[k] = v
		}
		fieldCache := make(map[*models.Mock]map[string]string, len(shapeCands))
		getCandFields := func(m *models.Mock) (map[string]string, map[string]string) {
			if m == nil {
				return nil, nil
			}
			if fm, ok := fieldCache[m]; ok {
				return fm, nil
			}
			var fm, fn map[string]string
			if recPrep := echo.getOrPrepareCandidate(m, echoEpoch); recPrep != nil {
				fm, fn = recPrep.outsideOwnerFields()
			} else if raw, okR := mockRecordedRawBounded(m); okR {
				fm, fn = extractGenericOutsideOwnerFields(raw)
			}
			fieldCache[m] = fm
			return fm, fn
		}
		// Any scalar key present in a candidate that the live call omitted
		// (e.g. JSON omitempty for partition=0 / flag=false / empty) is added
		// as a weak absent key ("") so live matches candidates that also omit
		// it instead of swapping onto partition=1 / flag=true.
		var absentOnLive map[string]bool
		augmentAbsent := func(pool []*models.Mock) {
			for _, m := range pool {
				fm, fn := getCandFields(m)
				for k := range fm {
					if _, present := liveOwnerFields[k]; present {
						continue
					}
					if absentOnLive == nil {
						absentOnLive = make(map[string]bool, 4)
					}
					absentOnLive[k] = true
					liveOwnerFields[k] = ""
					if fn != nil && fn[k] != "" {
						fieldNames[k] = fn[k]
					}
				}
			}
		}
		valueAt := func(m *models.Mock, path string) (string, bool) {
			fm, _ := getCandFields(m)
			if v, exists := fm[path]; exists {
				return v, true
			}
			if absentOnLive[path] {
				return "", true
			}
			return "", false
		}
		makeServable := func(pool []*models.Mock) func(*models.Mock) bool {
			hasPause0 := false
			if !inOpenTest && !appStartCutoff.IsZero() {
				for _, m := range pool {
					if m != nil && isBeforeAppStartCutoff(m, appStartCutoff) {
						hasPause0 = true
						break
					}
				}
			}
			return func(m *models.Mock) bool {
				if m == nil || isUsed(m) {
					return false
				}
				if inOpenTest {
					if !hasSched || sched == nil || curPause < 0 {
						return true
					}
					pIdx, okP := integrations.RecordingPauseIndex(sched, m)
					if okP && pIdx == curPause {
						return true
					}
					if okP && curPause < sched.Len() {
						win := sched.Window(curPause)
						at := models.PlaceOf(m)
						if !win.Start.IsZero() && !win.End.IsZero() && !at.Before(win.Start) && !at.After(win.End) {
							return true
						}
					}
					return false
				}
				if !appStartCutoff.IsZero() && hasPause0 {
					return isBeforeAppStartCutoff(m, appStartCutoff)
				}
				if hasSched && sched != nil && curPause >= 0 {
					pIdx, okP := integrations.RecordingPauseIndex(sched, m)
					return okP && pIdx == curPause
				}
				return true
			}
		}
		type candNoiseEntry struct {
			m  *models.Mock
			nc *util.NoiseChecker
		}
		var candNoises []candNoiseEntry
		for _, m := range shapeCands {
			if m != nil && genericMockHasRequestMask(m) && len(m.Noise) > 0 {
				var nc *util.NoiseChecker
				if echo != nil {
					nc = echo.getNoiseChecker(m.Noise)
				} else {
					nc = util.NewNoiseChecker(m.Noise)
				}
				candNoises = append(candNoises, candNoiseEntry{m: m, nc: nc})
			}
		}
		liveClockRef := baseOpts.Now
		if liveClockRef.IsZero() {
			liveClockRef = integrations.AppClockNow(mockDb, time.Now())
		}
		exempt := func(path string) bool {
			val := liveOwnerFields[path]
			if isGenericOutsideOwnerFieldExempt(path, fieldNames[path], val, liveClockRef) {
				return true
			}
			for _, cn := range candNoises {
				if recVal, okV := valueAt(cn.m, path); okV && recVal != "" && (cn.nc.IsNoisy(recVal) || cn.nc.IsNoisyWithin(recVal)) {
					return true
				}
			}
			return false
		}

		if len(fits) >= 2 {
			runOwnerFilter := func() {
				ownerCands := make([]*models.Mock, 0, len(fits))
				for _, m := range shapeCands {
					if parserFits(m) {
						ownerCands = append(ownerCands, m)
					}
				}
				if len(ownerCands) < 2 {
					return
				}
				augmentAbsent(ownerCands)
				if len(liveOwnerFields) == 0 {
					return
				}
				oFits, decided := integrations.FilterOutsideFieldOwners(ownerCands, valueAt, makeServable(ownerCands), liveOwnerFields, exempt)
				if !decided {
					return
				}
				ownerDecided = true
				ownerAllowed = make(map[*models.Mock]bool, len(ownerCands))
				for i, m := range ownerCands {
					ownerAllowed[m] = oFits[i]
				}
				if len(preferredUnused) > 0 {
					kept := preferredUnused[:0]
					for _, m := range preferredUnused {
						if ownerAllowed[m] {
							kept = append(kept, m)
						}
					}
					preferredUnused = kept
				}
			}
			runOwnerFilter()
			if ownerDecided {
				refreshOwnerAllowed = runOwnerFilter
			}
		} else if !inOpenTest && len(fits) == 0 {
			nonFitEligible := make([]*models.Mock, 0, len(shapeCands))
			for _, m := range shapeCands {
				if !nonFitBlocked[m] {
					nonFitEligible = append(nonFitEligible, m)
				}
			}
			if len(nonFitEligible) >= 2 {
				augmentAbsent(nonFitEligible)
				if len(liveOwnerFields) > 0 {
					oFits, decided := integrations.FilterOutsideFieldOwners(nonFitEligible, valueAt, makeServable(nonFitEligible), liveOwnerFields, exempt)
					if decided {
						for i, m := range nonFitEligible {
							if !oFits[i] {
								if nonFitBlocked == nil {
									nonFitBlocked = make(map[*models.Mock]bool, len(nonFitEligible))
								}
								nonFitBlocked[m] = true
							}
						}
					}
					// Isolate recordings matching the caller's exact identity
					// fields (WHO and worker-like keys only) across ALL eligible
					// candidates (used and unused, every pause). Paths are sorted
					// for determinism and isolation applies only when the
					// conjunction across all narrowing identity fields leaves at
					// least one candidate; on contradiction, abstain cleanly.
					idPaths := make([]string, 0, len(liveOwnerFields))
					for path, lv := range liveOwnerFields {
						lv = strings.TrimSpace(lv)
						if lv == "" || (lv[0] == '{' && lv[len(lv)-1] == '}') || exempt(path) ||
							!isOutsideNonFitIdentityField(path, fieldNames[path]) ||
							isNumericLikeGuardVal(lv) || isOutsideGuardIgnorableToken(lv) {
							continue
						}
						idPaths = append(idPaths, path)
					}
					sort.Strings(idPaths)
					var narrowing []string
					for _, path := range idPaths {
						lv := strings.TrimSpace(liveOwnerFields[path])
						hasMatch, hasDiff := false, false
						for _, m := range nonFitEligible {
							if nonFitBlocked[m] {
								continue
							}
							rv, okV := valueAt(m, path)
							if !okV {
								continue
							}
							if strings.TrimSpace(rv) == lv {
								hasMatch = true
							} else {
								hasDiff = true
							}
						}
						if hasMatch && hasDiff {
							narrowing = append(narrowing, path)
						}
					}
					if len(narrowing) > 0 {
						matchAll := make([]bool, len(nonFitEligible))
						kept := 0
						for i, m := range nonFitEligible {
							if nonFitBlocked[m] {
								continue
							}
							okAll := true
							for _, path := range narrowing {
								lv := strings.TrimSpace(liveOwnerFields[path])
								if rv, okV := valueAt(m, path); !okV || strings.TrimSpace(rv) != lv {
									okAll = false
									break
								}
							}
							if okAll {
								matchAll[i] = true
								kept++
							}
						}
						if kept > 0 {
							for i, m := range nonFitEligible {
								if !nonFitBlocked[m] && !matchAll[i] {
									if nonFitBlocked == nil {
										nonFitBlocked = make(map[*models.Mock]bool, len(nonFitEligible))
									}
									nonFitBlocked[m] = true
								}
							}
						}
					}
					if len(nonFitBlocked) > 0 {
						reqIsUsed = func(m *models.Mock) bool {
							return isUsed(m) || nonFitBlocked[m]
						}
					}
				}
			}
		}
	}
	fitAllowed := func(m *models.Mock) bool {
		return !ownerDecided || ownerAllowed[m]
	}

	candDiffByMock := make(map[*models.Mock][]integrations.OutsideWriteDiff, len(fits))
	for _, f := range fits {
		if f.m != nil {
			candDiffByMock[f.m] = appendGenericOutsideWriteDiffs(nil, f.res, f.byNoise)
		}
	}

	shapeKey := liveShapeKey
	req := integrations.OutsideChangedCallRequest[*models.Mock]{
		ShapeKey: shapeKey,
		Diffs:    diffs,
		MockOf:   func(m *models.Mock) *models.Mock { return m },
		IsUsed:   reqIsUsed,
		Fits: func(m *models.Mock) bool {
			return parserFits(m) && fitAllowed(m)
		},
		CandidateDiffs: func(m *models.Mock) []integrations.OutsideWriteDiff {
			if cd, ok := candDiffByMock[m]; ok {
				return cd
			}
			return diffs
		},
		AnswerBytes: genericCanonicalAnswerBytesForPause,
	}
	runDecide := func() integrations.OutsidePauseDecision[*models.Mock] {
		if inOpenTest {
			return integrations.DecideInOpenTestOutsideChangedCall(root, req, shapeCands)
		}
		return integrations.DecideOutsideChangedCall(root, req, shapeCands)
	}
	dec := runDecide()
	for dec.Action != integrations.OutsidePauseServe && evalSkippedOpt != nil {
		if !evalSkippedOpt(candDiffByMock) {
			break
		}
		if refreshOwnerAllowed != nil {
			refreshOwnerAllowed()
		}
		dec = runDecide()
	}
	noteLimit := func(m *models.Mock) {
		if !limitHit || m == nil {
			return
		}
		noteGenericOutsideWriteLimitServe(logger, mockDb, liveShapeKey, m.Name, len(fits))
	}
	if genericOutsideWriteNonClockDateRefused(ctx, liveRaw, reqBuff, livePrep, shapeCands, baseOpts) {
		return nil, false, true, false, nil, genericDynamicScopeKey{}, false
	}
	switch dec.Action {
	case integrations.OutsidePauseServe:
		if sawRefusedTDSWhereKey && !sawNonWhereKeyCand && len(fits) == 0 {
			return nil, false, true, false, nil, genericDynamicScopeKey{}, false
		}
		if sawRefusedPlainNumber && len(fits) == 0 && !dec.AnswersHasData && !shapeReceiptOnly {
			return nil, false, true, false, nil, genericDynamicScopeKey{}, false
		}
		if enforceBareReceiptAdmit && len(fits) == 0 && !dec.AnswersHasData && (sawRefusedBareReceipt || ((!atAppStart || isLockShape) && shapeReceiptOnly)) {
			return nil, false, true, false, nil, genericDynamicScopeKey{}, false
		}
		chosen := dec.Mock
		if len(preferredUnused) > 0 {
			curPause, sched, hasSched := integrations.CurrentPauseIndex(root)
			inPreferred := false
			for _, p := range preferredUnused {
				if p == chosen {
					inPreferred = true
					break
				}
			}
			if !inPreferred {
				for _, p := range preferredUnused {
					if isUsed(p) || !fitSet[p] || !fitAllowed(p) {
						continue
					}
					if hasSched && sched != nil && dec.CurrentPause >= 0 {
						pIdx, okP := integrations.RecordingPauseIndex(sched, p)
						if !okP || pIdx != curPause {
							continue
						}
					}
					chosen = p
					break
				}
			}
		}
		// between tests, never return an
		// unmarked data-bearing recording for a brand-new never-recorded UUID
		// when (1) there is no date and the answer echoes a foreign recorded
		// UUID (ASCII or UTF-16LE), OR (2) IDs live inside a digested JSON list
		// and recordings carry distinct server-minted receipts (e.g. res-N).
		if !atAppStart && dec.AnswersHasData && chosen != nil {
			if scCheck, okSC := scoredByMock[chosen]; okSC && !scCheck.byNoise && scCheck.res.dynCount > 0 {
				if !inOpenTest && !reqBytesContainDateCandidate(liveRaw) && genericRespEchoesForeignRecordedUUID(chosen, liveRaw) {
					return nil, false, true, false, nil, genericDynamicScopeKey{}, false
				}
				if !livePrep.isTDSPacket() && genericLiveHasNonDateDynamicDiff(scCheck.res) &&
					genericLiveRawHasDroppedListDynamic(reqBuff, liveRaw, livePrep) &&
					genericShapeHasDistinctDataAnswers(shapeCands) &&
					genericWriteListHasNewNonDateID(chosen, liveRaw, baseOpts) {
					return nil, false, true, false, nil, genericDynamicScopeKey{}, false
				}
			}
		}
		if !inOpenTest && !fitSet[chosen] && echo != nil {
			echo.markOutsideWriteServedNonFitting(genericRefusedKey(chosen))
		}
		if chosen != nil && len(pool) > genericShapeBucketBigShapeThreshold {
			if storeClaim := genericShapeBucketStoreClaimOf(ctx); storeClaim != nil && storeClaim.claim != nil {
				if storeClaim.claimed != chosen {
					if storeClaim.claim(chosen) {
						storeClaim.claimed = chosen
					} else if len(preferredUnused) > 1 {
						curP, schedP, hasP := integrations.CurrentPauseIndex(root)
						chosenPause, chosenPlaced := -1, false
						if hasP && schedP != nil {
							chosenPause, chosenPlaced = integrations.RecordingPauseIndex(schedP, chosen)
						}
						for _, alt := range preferredUnused {
							if alt == nil || alt == chosen || isUsed(alt) || !fitSet[alt] || !fitAllowed(alt) {
								continue
							}
							if dec.AnswersHasData && hasP && schedP != nil {
								altP, altPlaced := integrations.RecordingPauseIndex(schedP, alt)
								if chosenPlaced && (!altPlaced || altP != chosenPause) {
									continue
								}
								if !chosenPlaced && curP >= 0 && altPlaced && altP != curP {
									continue
								}
							}
							if storeClaim.claim(alt) {
								chosen = alt
								storeClaim.claimed = alt
								break
							}
						}
					}
				}
			}
		}
		noteLimit(chosen)
		sc, hasSC := scoredByMock[chosen]
		return chosen, false, false, hasSC && (!dec.AnswersHasData || exactRepeatSwitchAllowed(sc)), bindingsByMock[chosen], scopeKey, hasScope
	case integrations.OutsidePauseRefuse:
		if !atAppStart && livePrep.isTDSPacket() && isTDSOutsideWritePacket(liveRaw) && !isLockShape &&
			len(fits) > 0 && genericLiveRawHasDroppedListDynamic(reqBuff, liveRaw, livePrep) {
			fitMocks := make([]*models.Mock, 0, len(fits))
			for _, f := range fits {
				fitMocks = append(fitMocks, f.m)
			}
			if chosen, exhausted := confirmTDSOutsideListWrite(ctx, logger, root, fitMocks, liveRaw, liveShapeKey, inOpenTest, refused, isUsed, fitAllowed); chosen != nil {
				noteLimit(chosen)
				return chosen, exhausted, false, false, bindingsByMock[chosen], scopeKey, hasScope
			}
		}
		// If every fitting recording was previously used as a non-fitting
		// fallback and we masked an unused non-fitting sibling (e.g. another
		// tenant/user) to prevent cross-tenant leakage, repeat the caller's own
		// fitting recording without consuming anything.
		if !inOpenTest && allFitsServedNonFitting && len(nonFitBlocked) > 0 {
			curPause, sched, hasSched := integrations.CurrentPauseIndex(root)
			inCurPause := func(m *models.Mock) bool {
				if !hasSched || sched == nil || dec.CurrentPause < 0 {
					return true
				}
				pIdx, okP := integrations.RecordingPauseIndex(sched, m)
				return okP && pIdx == curPause
			}
			checked := make(map[*models.Mock]bool, len(fits))
			for i := len(fits) - 1; i >= 0; i-- {
				m := fits[i].m
				if fitAllowed(m) && inCurPause(m) && !checked[m] {
					checked[m] = true
					if genericReleasedWouldAnswer(m, reqBuff) {
						noteLimit(m)
						return m, true, false, false, bindingsByMock[m], scopeKey, hasScope
					}
				}
			}
			for i := len(fits) - 1; i >= 0; i-- {
				m := fits[i].m
				if fitAllowed(m) && !checked[m] {
					checked[m] = true
					if genericReleasedWouldAnswer(m, reqBuff) {
						noteLimit(m)
						return m, true, false, false, bindingsByMock[m], scopeKey, hasScope
					}
				}
			}
		}
		// Status-only receipt shapes (e.g. SQL Server INSERT without OUTPUT)
		// are kept for SQL Server and broker protocols; generic bare-receipt
		// writes require an admitted dynamic fit (bare UUID, clock-anchored
		// date, or distributed lock-owner renewal) before confirming.
		if (!enforceBareReceiptAdmit || (atAppStart && !isLockShape) || len(fits) > 0) && inOpenTest && !dec.AnswersHasData && len(shapeCands) > 0 && genericShapeIsReceiptOnly(echo, echoEpoch, shapeKey, shapeCands) {
			allowedReceipt := func(c *models.Mock) bool {
				if c == nil {
					return false
				}
				if enforceBareReceiptAdmit {
					if !fitSet[c] {
						return false
					}
				} else if !genericReleasedWouldAnswer(c, reqBuff) {
					return false
				}
				if recRaw, okR := mockRecordedRawBounded(c); okR {
					if outsideRuleAViolatesChangedWHOGuard(recRaw, liveRaw, baseOpts) ||
						outsideNonFitViolatesKnownRecordedValue(recRaw, liveRaw, baseOpts) {
						return false
					}
				}
				return true
			}
			for i := len(shapeCands) - 1; i >= 0; i-- {
				c := shapeCands[i]
				if fitAllowed(c) && !nonFitBlocked[c] && allowedReceipt(c) {
					noteLimit(c)
					return c, true, false, false, bindingsByMock[c], scopeKey, hasScope
				}
			}
			for i := len(shapeCands) - 1; i >= 0; i-- {
				c := shapeCands[i]
				if allowedReceipt(c) {
					noteLimit(c)
					return c, true, false, false, bindingsByMock[c], scopeKey, hasScope
				}
			}
		}
		// Status-only shapes with zero dynamic fits between tests (e.g.
		// business-field changes on receipt-only broker or TDS writes)
		// delegate to Rule A; generic bare-receipt writes with zero admitted
		// fits refuse directly so they cannot bypass the positive admit list.
		if enforceBareReceiptAdmit && len(fits) == 0 && !dec.AnswersHasData && (sawRefusedBareReceipt || ((!atAppStart || isLockShape) && shapeReceiptOnly)) {
			return nil, false, true, false, nil, genericDynamicScopeKey{}, false
		}
		if limitHit || ((!enforceBareReceiptAdmit || (atAppStart && !isLockShape)) && !dec.AnswersHasData && !inOpenTest && len(fits) == 0 && shapeReceiptOnly) {
			return nil, false, false, false, nil, genericDynamicScopeKey{}, false
		}
		return nil, false, true, false, nil, genericDynamicScopeKey{}, false
	case integrations.OutsidePauseAsToday:
		if sawRefusedTDSWhereKey && !sawNonWhereKeyCand && len(fits) == 0 {
			return nil, false, true, false, nil, genericDynamicScopeKey{}, false
		}
		if sawRefusedPlainNumber && len(fits) == 0 && !dec.AnswersHasData && !shapeReceiptOnly {
			return nil, false, true, false, nil, genericDynamicScopeKey{}, false
		}
		if enforceBareReceiptAdmit && len(fits) == 0 && !dec.AnswersHasData && (sawRefusedBareReceipt || ((!atAppStart || isLockShape) && shapeReceiptOnly)) {
			return nil, false, true, false, nil, genericDynamicScopeKey{}, false
		}
		for _, m := range preferredUnused {
			if !reqIsUsed(m) && fitSet[m] && fitAllowed(m) {
				if len(pool) > genericShapeBucketBigShapeThreshold {
					if storeClaim := genericShapeBucketStoreClaimOf(ctx); storeClaim != nil && storeClaim.claim != nil {
						if storeClaim.claimed != m {
							if !storeClaim.claim(m) {
								continue
							}
							storeClaim.claimed = m
						}
					}
				}
				noteLimit(m)
				sc := scoredByMock[m]
				return m, false, false, !dec.AnswersHasData || exactRepeatSwitchAllowed(sc), bindingsByMock[m], scopeKey, hasScope
			}
		}
		for _, m := range shapeCands {
			if !reqIsUsed(m) && fitSet[m] && fitAllowed(m) {
				noteLimit(m)
				sc := scoredByMock[m]
				return m, false, false, !dec.AnswersHasData || exactRepeatSwitchAllowed(sc), bindingsByMock[m], scopeKey, hasScope
			}
		}
		if len(fits) > 0 {
			for i := len(fits) - 1; i >= 0; i-- {
				last := fits[i].m
				if !fitAllowed(last) {
					continue
				}
				if isLockShape || genericReleasedWouldAnswer(last, reqBuff) {
					noteLimit(last)
					return last, true, false, false, bindingsByMock[last], scopeKey, hasScope
				}
			}
		}
		if (!enforceBareReceiptAdmit || (atAppStart && !isLockShape) || (isTDSOutsideWritePacket(liveRaw) && !shapeReceiptOnly)) && !dec.AnswersHasData {
			if !inOpenTest && integrations.OutsideTestView(mockDb) {
				return nil, false, false, false, nil, genericDynamicScopeKey{}, false
			}
			allowedReceipt := func(c *models.Mock) bool {
				if c == nil || !genericReleasedWouldAnswer(c, reqBuff) {
					return false
				}
				if recRaw, okR := mockRecordedRawBounded(c); okR {
					if outsideRuleAViolatesChangedWHOGuard(recRaw, liveRaw, baseOpts) ||
						outsideNonFitViolatesKnownRecordedValue(recRaw, liveRaw, baseOpts) {
						return false
					}
				}
				return true
			}
			for i := len(shapeCands) - 1; i >= 0; i-- {
				c := shapeCands[i]
				if fitAllowed(c) && !nonFitBlocked[c] && allowedReceipt(c) {
					noteLimit(c)
					return c, true, false, false, bindingsByMock[c], scopeKey, hasScope
				}
			}
			for i := len(shapeCands) - 1; i >= 0; i-- {
				c := shapeCands[i]
				if allowedReceipt(c) {
					noteLimit(c)
					return c, true, false, false, bindingsByMock[c], scopeKey, hasScope
				}
			}
		}
		if limitHit {
			return nil, false, false, false, nil, genericDynamicScopeKey{}, false
		}
		return nil, false, true, false, nil, genericDynamicScopeKey{}, false
	case integrations.OutsidePauseFallbackReleased:
		// Single-recording shape whose sole recorded answer is NOT proven to
		// be a status-only receipt (dec.SingleAnswerReceiptOnly == false):
		// enforce single-use and pause rules both while a test is open AND
		// between tests (across every protocol: SQL Server, plain-text, AMQP,
		// JSON, etc.) so a data-carrying answer never repeats outside app
		// start. Repeating remains allowed only for receipts and at app start.
		singleNonReceiptData := false
		if len(shapeCands) == 1 && !dec.AnswersHasData && !dec.SingleAnswerReceiptOnly && shapeCands[0] != nil {
			if inOpenTest || !atAppStart {
				singleNonReceiptData = true
			} else if ans := genericCanonicalAnswerBytesForPause(shapeCands[0]); len(ans) >= 8 && ans[0] == 0x04 {
				singleNonReceiptData = true
			}
		}
		if singleNonReceiptData {
			single := shapeCands[0]
			curPause, sched, hasSched := integrations.CurrentPauseIndex(root)
			inAllowedPause := func(m *models.Mock) bool {
				if !hasSched || sched == nil || dec.CurrentPause < 0 {
					return true
				}
				pIdx, okP := integrations.RecordingPauseIndex(sched, m)
				if okP && pIdx == curPause {
					return true
				}
				if inOpenTest && okP && curPause < sched.Len() {
					win := sched.Window(curPause)
					at := models.PlaceOf(m)
					if !win.Start.IsZero() && !win.End.IsZero() && !at.Before(win.Start) && !at.After(win.End) {
						return true
					}
				}
				return false
			}
			if isUsed(single) || !inAllowedPause(single) {
				if limitHit {
					return nil, false, false, false, nil, genericDynamicScopeKey{}, false
				}
				return nil, false, true, false, nil, genericDynamicScopeKey{}, false
			}
			if inOpenTest {
				if !fitSet[single] || !fitAllowed(single) {
					return nil, false, true, false, nil, genericDynamicScopeKey{}, false
				}
				for _, d := range diffs {
					if !d.MarkedOrMasked && !d.ListOrderOnly &&
						(d.Verdict != dynamicval.VerdictAppMinted || d.Kind != dynamicval.KindTimestamp) {
						return nil, false, true, false, nil, genericDynamicScopeKey{}, false
					}
				}
			} else if !fitSet[single] {
				if nonFitBlocked[single] {
					return nil, false, true, false, nil, genericDynamicScopeKey{}, false
				}
				if recRaw, okR := mockRecordedRawBounded(single); okR {
					if outsideRuleAViolatesChangedWHOGuard(recRaw, liveRaw, baseOpts) ||
						outsideNonFitViolatesKnownRecordedValue(recRaw, liveRaw, baseOpts) {
						return nil, false, true, false, nil, genericDynamicScopeKey{}, false
					}
				}
				if echo != nil {
					echo.markOutsideWriteServedNonFitting(genericRefusedKey(single))
				}
			} else if !fitAllowed(single) {
				return nil, false, true, false, nil, genericDynamicScopeKey{}, false
			}
			noteLimit(single)
			sc, hasSC := scoredByMock[single]
			return single, false, false, hasSC && exactRepeatSwitchAllowed(sc), bindingsByMock[single], scopeKey, hasScope
		}
		// When fitting recordings exist (used or unused), released selection
		// looks ONLY at those fitting recordings so another worker's recording
		// is never offered, claimed, or ticked off:
		// - Serve & consume an unused fit in the present pause (or when no
		// schedule exists).
		// - Otherwise answer with a fitting recording that passes released
		// similarity WITHOUT consuming it (exhausted=true), preferring
		// present-pause fits first, then unused fits in other pauses so
		// later pauses retain their own recordings, then the latest fit.
		// - If fitting recordings exist but none passes released similarity,
		// refuse instead of falling through to another worker's recording.
		// Only when len(fits) == 0 does released selection run over the whole
		// list via Rule A as today.
		if len(fits) > 0 {
			curPause, sched, hasSched := integrations.CurrentPauseIndex(root)
			inCurPause := func(m *models.Mock) bool {
				if !hasSched || sched == nil || dec.CurrentPause < 0 {
					return true
				}
				pIdx, okP := integrations.RecordingPauseIndex(sched, m)
				return okP && pIdx == curPause
			}
			for _, m := range preferredUnused {
				if !isUsed(m) && fitSet[m] && fitAllowed(m) && inCurPause(m) {
					noteLimit(m)
					sc := scoredByMock[m]
					return m, false, false, !dec.AnswersHasData || exactRepeatSwitchAllowed(sc), bindingsByMock[m], scopeKey, hasScope
				}
			}
			for _, m := range shapeCands {
				if !isUsed(m) && fitSet[m] && fitAllowed(m) && inCurPause(m) {
					noteLimit(m)
					sc := scoredByMock[m]
					return m, false, false, !dec.AnswersHasData || exactRepeatSwitchAllowed(sc), bindingsByMock[m], scopeKey, hasScope
				}
			}
			// Between tests and while a test is open, a data-carrying answer
			// is never repeated once unused recordings of the present pause
			// are exhausted; repeating is allowed only at app start or for
			// status-only receipts.
			allowDataRepeat := atAppStart || (!dec.AnswersHasData && (dec.SingleAnswerReceiptOnly || genericShapeIsReceiptOnly(echo, echoEpoch, shapeKey, shapeCands)))
			if !allowDataRepeat {
				if limitHit {
					return nil, false, false, false, nil, genericDynamicScopeKey{}, false
				}
				return nil, false, true, false, nil, genericDynamicScopeKey{}, false
			}
			checked := make(map[*models.Mock]bool, len(fits))
			for i := len(fits) - 1; i >= 0; i-- {
				m := fits[i].m
				if fitAllowed(m) && inCurPause(m) && !checked[m] {
					checked[m] = true
					if isLockShape || fits[i].res.hookValueMatched || genericReleasedWouldAnswer(m, reqBuff) {
						noteLimit(m)
						return m, true, false, false, bindingsByMock[m], scopeKey, hasScope
					}
				}
			}
			for _, m := range preferredUnused {
				if fitSet[m] && fitAllowed(m) && !checked[m] {
					checked[m] = true
					if isLockShape || scoredByMock[m].res.hookValueMatched || genericReleasedWouldAnswer(m, reqBuff) {
						noteLimit(m)
						return m, true, false, false, bindingsByMock[m], scopeKey, hasScope
					}
				}
			}
			for i := len(fits) - 1; i >= 0; i-- {
				m := fits[i].m
				if fitAllowed(m) && !checked[m] {
					checked[m] = true
					if isLockShape || fits[i].res.hookValueMatched || genericReleasedWouldAnswer(m, reqBuff) {
						noteLimit(m)
						return m, true, false, false, bindingsByMock[m], scopeKey, hasScope
					}
				}
			}
			if limitHit {
				return nil, false, false, false, nil, genericDynamicScopeKey{}, false
			}
			return nil, false, true, false, nil, genericDynamicScopeKey{}, false
		}
		return nil, false, prunedPlainNumber || (enforceBareReceiptAdmit && (sawRefusedBareReceipt || ((!atAppStart || isLockShape) && shapeReceiptOnly)) && !dec.AnswersHasData), false, nil, genericDynamicScopeKey{}, false
	default:
		return nil, false, false, false, nil, genericDynamicScopeKey{}, false
	}
}

func (p *preparedGenericPayload) outsideOwnerFields() (map[string]string, map[string]string) {
	if p == nil {
		return nil, nil
	}
	p.ownerFieldsOnce.Do(func() {
		p.ownerFields, p.ownerFieldNames = extractGenericOutsideOwnerFields(p.raw)
	})
	return p.ownerFields, p.ownerFieldNames
}

func extractGenericOutsideOwnerFields(raw []byte) (map[string]string, map[string]string) {
	if len(raw) == 0 {
		return nil, nil
	}
	if tds, ok := extractTDSOutsideReadMeta(raw); ok && len(tds.slots) > 0 {
		vals := make(map[string]string, len(tds.slots))
		names := make(map[string]string, len(tds.slots))
		for _, sl := range tds.slots {
			if sl.key == "" {
				continue
			}
			vals[sl.key] = sl.val
			if sl.field != "" {
				names[sl.key] = sl.field
			}
			trimmed := strings.TrimSpace(sl.val)
			if len(trimmed) >= 2 && len(trimmed) <= 64*1024 && trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}' {
				dec := json.NewDecoder(strings.NewReader(trimmed))
				dec.UseNumber()
				var obj map[string]any
				if dec.Decode(&obj) == nil && len(obj) > 0 && len(obj) <= 64 {
					for k, v := range obj {
						switch strings.ToLower(k) {
						case "op", "action", "method", "cmd", "table", "collection", "key", "path", "topic", "index", "entity", "resource":
							continue
						}
						var sv string
						switch tv := v.(type) {
						case string:
							sv = strings.TrimSpace(tv)
						case json.Number:
							sv = strings.TrimSpace(tv.String())
						case bool:
							sv = strconv.FormatBool(tv)
						case nil:
							sv = "null"
						default:
							continue
						}
						pk := "tdsjson:" + sl.key + ":" + k
						vals[pk] = sv
						names[pk] = k
					}
				}
			}
		}
		if len(vals) > 0 {
			return vals, names
		}
	}
	if utf8.Valid(raw) {
		trimmed := bytes.TrimSpace(raw)
		jsonBody := trimmed
		if len(jsonBody) > 0 && jsonBody[0] != '{' {
			if idx := bytes.IndexByte(jsonBody, '{'); idx > 0 {
				jsonBody = bytes.TrimSpace(jsonBody[idx:])
			}
		}
		if len(jsonBody) >= 2 && jsonBody[0] == '{' && jsonBody[len(jsonBody)-1] == '}' {
			dec := json.NewDecoder(bytes.NewReader(jsonBody))
			dec.UseNumber()
			var obj map[string]any
			if dec.Decode(&obj) == nil && len(obj) > 0 {
				vals := make(map[string]string, len(obj))
				names := make(map[string]string, len(obj))
				for k, v := range obj {
					switch strings.ToLower(k) {
					case "op", "action", "method", "cmd", "table", "collection", "key", "path", "topic", "index", "entity", "resource":
						continue
					}
					var sv string
					switch tv := v.(type) {
					case string:
						sv = strings.TrimSpace(tv)
					case json.Number:
						sv = strings.TrimSpace(tv.String())
					case bool:
						sv = strconv.FormatBool(tv)
					case nil:
						sv = "null"
					default:
						continue
					}
					pk := "json:" + k
					vals[pk] = sv
					names[pk] = k
				}
				if len(vals) > 0 {
					return vals, names
				}
			}
		}
	}
	slots := extractOutsideReadFilterSlots(raw)
	if len(slots) == 0 {
		return nil, nil
	}
	vals := make(map[string]string, len(slots))
	names := make(map[string]string, len(slots))
	for _, sl := range slots {
		if sl.key == "" {
			continue
		}
		vals[sl.key] = sl.val
		if sl.field != "" {
			names[sl.key] = sl.field
		}
	}
	return vals, names
}

func isGenericOutsideOwnerFieldExempt(path, fieldName, val string, refTime time.Time) bool {
	if val != "" && integrations.IsOutsideOwnerClockValue(val, refTime) {
		return true
	}
	name := strings.ToLower(strings.TrimSpace(fieldName))
	if name == "" {
		if _, after, ok := strings.Cut(path, ":"); ok {
			name = strings.ToLower(strings.TrimSpace(after))
		}
	}
	norm := strings.NewReplacer("_", "", "-", "").Replace(name)
	switch norm {
	case "ts", "timestamp", "time", "createdat", "updatedat", "sentat", "date", "now", "when",
		"etag", "receipt", "nonce", "msgid", "messageid", "requestid", "traceid", "traceparent", "correlationid":
		return true
	}
	return false
}

func genericAllowChangedValue(
	db integrations.MockMemDb,
	mk *models.Mock,
	verdict dynamicval.Verdict,
	kind dynamicval.Kind,
	markedNoise bool,
	isWrite bool,
) bool {
	if integrations.AllowOutsideRecordingChangedValueWithKind(
		db, mk, verdict, kind, markedNoise, isWrite, integrations.OutsideRecordingWriteAllow,
	) {
		return true
	}
	if db != nil && mk != nil && isWrite && (verdict == dynamicval.VerdictAppMinted || markedNoise) &&
		genericIsNonExactWindowClosed(db) && isNonExactClosedWindowOwnCandidate(db, mk) {
		return true
	}
	if db == nil || mk == nil || (verdict != dynamicval.VerdictUnclear && verdict != dynamicval.VerdictAppMinted) {
		return false
	}
	// Session/connection recordings (!IsFiltered, !InBackground) recorded
	// inside the currently open test's window (for example a single-exchange
	// TCP connection in a set with no mappings.yaml, where DeriveWindowMappings
	// maps only per-test recordings) have OwnedByOpenTest == false and
	// IsOutsideEveryTestRecording == false, yet belong to the open test itself
	// rather than another test. Allow them while unused, matching own reads.
	if mk.TestModeInfo.IsFiltered || integrations.InBackground(db, mk.Name) {
		return false
	}
	sv, exact := integrations.SequenceViewOf(db)
	if !exact || sv.Test == "" {
		return false
	}
	sched := integrations.RecordedWindowScheduleOf(db)
	if !mockInOpenTestWindowWithSched(sv, exact, sched, mk) && !isGenericOpenTestOwnSessionMock(db, sv, exact, sched, mk) {
		return false
	}
	if integrations.IsRecordingUsed(db, mk) {
		return false
	}
	if echo, ep, _, _ := getGenericDynamicEcho(db); echo != nil && echo.isWholeOwnConsumed(ep, mk.Name) {
		return false
	}
	return true
}

func mockInOpenTestWindowWithSched(sv integrations.SequenceView, exact bool, sched *models.WindowSchedule, mk *models.Mock) bool {
	if !exact || sv.Test == "" || sched == nil || mk == nil {
		return false
	}
	place := models.PlaceOf(mk)
	if place.IsZero() {
		return false
	}
	if idx, _, owned := sched.OwnerOf(place, models.MockWindowEdgeSkew); owned && idx >= 0 && idx < sched.Len() {
		return sched.Window(idx).TestCase == sv.Test
	}
	if next := sched.CurrentIndex(place) + 1; next >= 0 && next < sched.Len() &&
		sched.InFlightInto(mk.Spec.ReqTimestampMock, mk.Spec.ResTimestampMock, sched.Window(next).Start) {
		return sched.Window(next).TestCase == sv.Test
	}
	return false
}

type genericBaseUnwrapper interface {
	BaseMockDb() integrations.MockMemDb
}

// unwrapGenericCacheView unwraps ONLY per-call held/round wrappers (such as
// *heldScope implementing integrations.RoundScope, or lightweight base
// wrappers without their own OutsidePoolRevision) and STOPS at any view that
// owns its own OutsidePoolRevision (such as *scopedMockDb),
// , so two per-connection / per-worker views never share one cursor
// or index.
func unwrapGenericCacheView(db integrations.MockMemDb) integrations.MockMemDb {
	cur := db
	for i := 0; i < 8 && cur != nil; i++ {
		_, isHeld := cur.(integrations.RoundScope)
		if !isHeld {
			if _, hasOwnRev := cur.(integrations.OutsidePoolRevisionReader); hasOwnRev {
				break
			}
		}
		if u, ok := cur.(genericRootUnwrapper); ok {
			if next := u.RootMockMemDb(); next != nil && !genericDBSame(next, cur) {
				cur = next
				continue
			}
		}
		if u, ok := cur.(genericBaseUnwrapper); ok {
			if next := u.BaseMockDb(); next != nil && !genericDBSame(next, cur) {
				cur = next
				continue
			}
		}
		break
	}
	return cur
}

// unwrapGenericBaseDB unwraps both RootMockMemDb() and BaseMockDb() wrappers
// (such as heldScope and scopedMockDb) down to the root MockManager.
func unwrapGenericBaseDB(db integrations.MockMemDb) integrations.MockMemDb {
	base, _ := unwrapGenericBaseDBWithFlag(db)
	return base
}

func unwrapGenericBaseDBWithFlag(db integrations.MockMemDb) (integrations.MockMemDb, bool) {
	cur := db
	unwrapped := false
	for i := 0; i < 8 && cur != nil; i++ {
		if u, ok := cur.(genericRootUnwrapper); ok {
			if next := u.RootMockMemDb(); next != nil {
				if !genericDBSame(next, cur) {
					cur = next
					unwrapped = true
					continue
				}
			}
		}
		if u, ok := cur.(genericBaseUnwrapper); ok {
			if next := u.BaseMockDb(); next != nil {
				if !genericDBSame(next, cur) {
					cur = next
					unwrapped = true
					continue
				}
			}
		}
		break
	}
	return cur, unwrapped
}

func genericDBSame(a, b integrations.MockMemDb) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	if ta != tb {
		return false
	}
	if !ta.Comparable() {
		return false
	}
	return a == b
}

// genericIsNonExactRealStore reports whether db is a real store (implements
// ParserKeep on its unwrapped root) running in non-exact mode (KEPLOY_PROVEN
// off). In that mode MockManager.InBackground always returns false (scopeOpen
// is false), so outside-of-test pause recordings land in ownAll/ownUnfiltered
// regardless of whether a test window is open or closed.
func genericIsNonExactRealStore(db integrations.MockMemDb) bool {
	if db == nil || integrations.ExactServing(db) {
		return false
	}
	root := unwrapGenericBaseDB(db)
	if root == nil {
		root = db
	}
	_, ok := root.(integrations.ParserKeep)
	return ok
}

// genericIsNonExactWindowClosed reports whether db is a real store in
// non-exact mode (KEPLOY_PROVEN off) whose active test window is closed
// (for example after CloseActiveTestWindow between tests or at set end).
func genericIsNonExactWindowClosed(db integrations.MockMemDb) bool {
	if !genericIsNonExactRealStore(db) {
		return false
	}
	root := unwrapGenericBaseDB(db)
	if root == nil {
		root = db
	}
	return !root.IsTestWindowActive()
}

// splitNonExactOutsideWrites separates true in-test recordings from
// outside-of-test recordings when ExactServing is off and InBackground is
// always false, so outside pause writes never bypass matchOutsideChangedWrite.
func splitNonExactOutsideWrites(db integrations.MockMemDb, cands []*models.Mock) (ownInTest, outsideWrites []*models.Mock) {
	if len(cands) == 0 {
		return nil, nil
	}
	for _, m := range cands {
		if m != nil && genericOutsideMockBelongsToNoTest(db, m) {
			outsideWrites = append(outsideWrites, m)
		} else {
			ownInTest = append(ownInTest, m)
		}
	}
	return ownInTest, outsideWrites
}

func collectOpenTestBgWriteCandidates(mockDb integrations.MockMemDb, bgUnf []*models.Mock) []*models.Mock {
	spentBg := integrations.SpentBackground(mockDb, models.GENERIC)
	if len(bgUnf) == 0 && len(spentBg) == 0 {
		return nil
	}
	out := make([]*models.Mock, 0, len(bgUnf)+len(spentBg))
	seen := make(map[*models.Mock]struct{}, len(bgUnf)+len(spentBg))
	for _, m := range bgUnf {
		if m != nil {
			out = append(out, m)
			seen[m] = struct{}{}
		}
	}
	for _, m := range spentBg {
		if m != nil {
			if _, dup := seen[m]; !dup {
				out = append(out, m)
				seen[m] = struct{}{}
			}
		}
	}
	return out
}

// isNonExactClosedWindowOwnCandidate reports whether m is an unused test-owned
// recording belonging to the test that just ended (in default mode after
// CloseActiveTestWindow), so a late async write from the finished test still
// gets its own recording before the pause guard runs without reusing a used
// recording or stealing from a later test.
func isNonExactClosedWindowOwnCandidate(db integrations.MockMemDb, m *models.Mock) bool {
	if m == nil || genericOutsideMockBelongsToNoTest(db, m) {
		return false
	}
	if integrations.IsRecordingUsed(db, m) || isOutsideServedOnDB(db, m) {
		return false
	}
	root := unwrapGenericBaseDB(db)
	if root == nil {
		root = db
	}
	curPause, sched, hasSched := integrations.CurrentPauseIndex(root)
	if !hasSched || sched == nil {
		return true
	}
	if curPause <= 0 {
		return false
	}
	endedIdx := curPause - 1
	if endedIdx >= sched.Len() {
		endedIdx = sched.Len() - 1
	}
	place := models.PlaceOf(m)
	if place.IsZero() {
		return false
	}
	if idx, _, owned := sched.OwnerOf(place, models.MockWindowEdgeSkew); owned {
		return idx == endedIdx
	}
	win := sched.Window(endedIdx)
	return !win.Start.IsZero() && !win.End.IsZero() && !place.Before(win.Start) && !place.After(win.End)
}

func isNumericLikeGuardVal(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	if s[0] == '-' || s[0] == '+' {
		s = s[1:]
		if s == "" {
			return false
		}
	}
	digits := 0
	dots := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			digits++
			continue
		}
		if c == '.' {
			dots++
			if dots > 1 {
				return false
			}
			continue
		}
		return false
	}
	return digits > 0
}

// isOutsideNonFitIdentityField reports whether a field extracted from an
// outside write is a WHO or worker/caller identity key (never a free-form
// status/state/note field). Used to scope both non-fit owner isolation and
// the non-fit known-recorded-value guard so non-identity text changes never
// refuse or cross-route a worker's write.
func isOutsideNonFitIdentityField(path, fieldName string) bool {
	name := strings.TrimSpace(fieldName)
	if name == "" {
		if idx := strings.LastIndexByte(path, ':'); idx >= 0 && idx+1 < len(path) {
			name = strings.TrimSpace(path[idx+1:])
		}
	}
	if name == "" {
		return false
	}
	if isOutsideWHOKey(name) {
		return true
	}
	switch normalizeOutsideWHOKey(name) {
	case "worker", "workerid", "workername",
		"service", "servicename",
		"job", "jobname",
		"client", "clientid", "clientname",
		"consumer", "consumerid",
		"producer", "producerid",
		"agent", "agentid",
		"sender", "senderid",
		"source", "partition", "shard",
		"node", "pod", "instance", "host", "hostname":
		return true
	}
	return false
}

// outsideNonFitViolatesKnownRecordedValue blocks a non-fitting outside write
// candidate when a differing WHO or worker-like identity value in the live
// request is known from another recording (IsKnownRecordedValue), enforcing
// that a foreign identity stays refused without refusing non-identity text
// changes (e.g. state or note).
func outsideNonFitViolatesKnownRecordedValue(recRaw, liveRaw []byte, baseOpts dynamicval.Options) bool {
	if baseOpts.IsKnownRecordedValue == nil || isGenericOutsideHandshakeOrLogin(liveRaw) {
		return false
	}
	recFields, _ := extractGenericOutsideOwnerFields(recRaw)
	liveFields, liveNames := extractGenericOutsideOwnerFields(liveRaw)
	if len(liveFields) == 0 {
		return false
	}
	refTime := baseOpts.Now
	for path, lv := range liveFields {
		lv = strings.TrimSpace(lv)
		if lv == "" || (lv[0] == '{' && lv[len(lv)-1] == '}') {
			continue
		}
		if rv, ok := recFields[path]; ok && strings.TrimSpace(rv) == lv {
			continue
		}
		if !isOutsideNonFitIdentityField(path, liveNames[path]) ||
			isNumericLikeGuardVal(lv) || isOutsideGuardIgnorableToken(lv) ||
			isGenericOutsideOwnerFieldExempt(path, liveNames[path], lv, refTime) {
			continue
		}
		if baseOpts.IsKnownRecordedValue(lv) {
			return true
		}
	}
	return false
}

// isTDSReadPacketBuf is an O(1) cheap guard that skips candidate collection
// for non-TDS protocols on the open-test hot path.
func isTDSReadPacketBuf(reqBuff [][]byte) bool {
	for _, p := range reqBuff {
		if len(p) > 0 {
			return p[0] == 0x01 || p[0] == 0x03
		}
	}
	return false
}

// hasOpenTestPresentPauseSchedule is an O(1) guard before candidate collection
// on the present-pause-only stage so SpentBackground is never allocated when
// no window schedule is active.
func hasOpenTestPresentPauseSchedule(mockDb integrations.MockMemDb) bool {
	if mockDb == nil {
		return false
	}
	root := unwrapGenericBaseDB(mockDb)
	if root == nil {
		root = mockDb
	}
	curPause, sched, hasSched := integrations.CurrentPauseIndex(root)
	return hasSched && sched != nil && curPause >= 0
}

// collectOpenTestOutsideReadCandidates collects outside-every-test Generic/TDS
// recordings eligible to answer an outside read that arrived after the next
// test opened (covering both mapped background pools and no-mappings suites
// where outside-every-test recordings stay in ownUnf).
func collectOpenTestOutsideReadCandidates(mockDb integrations.MockMemDb, bgUnf []*models.Mock, ownUnf []*models.Mock) []*models.Mock {
	spentBg := integrations.SpentBackground(mockDb, models.GENERIC)
	totalCap := len(bgUnf) + len(spentBg) + len(ownUnf)
	if totalCap == 0 {
		return nil
	}
	out := make([]*models.Mock, 0, totalCap)
	seen := make(map[*models.Mock]struct{}, totalCap)
	addList := func(list []*models.Mock) {
		for _, m := range list {
			if m == nil || m.Kind != models.GENERIC || len(m.Spec.GenericRequests) == 0 {
				continue
			}
			if _, dup := seen[m]; dup {
				continue
			}
			if outsideMockOwnedByTest(mockDb, m) || !integrations.IsOutsideEveryTestRecording(mockDb, m) {
				continue
			}
			seen[m] = struct{}{}
			out = append(out, m)
		}
	}
	addList(bgUnf)
	addList(spentBg)
	addList(ownUnf)
	return out
}

// openTestTDSOutsideReadAllowed checks that an outside-every-test MS-TDS read
// arriving while a test window is open only differs from cand in safe
// per-replay values (UUID, plain numeric counter with identical non-error
// answers across matching recordings, marked noise, or matching clock
// distance), returning the real per-slot diffs observed. Non-TDS protocols,
// text entity IDs (e.g. U7 -> U11), known recorded values, and distinct-answer
// entity lookups across all pauses stay refused.
func openTestHasAnsweredOwnTDSReadShape(mockDb integrations.MockMemDb, liveRaw []byte) bool {
	if mockDb == nil || len(liveRaw) < 8 || (liveRaw[0] != 0x01 && liveRaw[0] != 0x03) {
		return false
	}
	echo, _, scopeKey, hasScope := getGenericDynamicEcho(mockDb)
	if echo == nil || !hasScope {
		return false
	}
	answered := echo.answeredOwnMocksSnapshot(scopeKey, hasScope)
	if len(answered) == 0 && echo.inFlightLiveTakes.Load() > 0 {
		echo.waitInFlightLiveTakes(50 * time.Millisecond)
		answered = echo.answeredOwnMocksSnapshot(scopeKey, hasScope)
	}
	if len(answered) == 0 {
		return false
	}
	liveTmpl := extractOutsideReadSQLTemplateMaskedComparedNumbers(liveRaw)
	if liveTmpl == "" {
		return false
	}
	for _, own := range answered {
		if own == nil || own.Kind != models.GENERIC {
			continue
		}
		ownRaw, ok := mockRecordedRawBounded(own)
		if !ok || len(ownRaw) < 8 || (ownRaw[0] != 0x01 && ownRaw[0] != 0x03) {
			continue
		}
		if extractOutsideReadSQLTemplateMaskedComparedNumbers(ownRaw) == liveTmpl {
			return true
		}
	}
	return false
}

func openTestTDSOutsideReadAllowed(
	mockDb integrations.MockMemDb,
	cand *models.Mock,
	sentReq *sentRequest,
	liveRaw []byte,
	liveSlots []outsideReadFilterSlot,
	allCands []*models.Mock,
	poolCache **outsideRuleAPoolMetaCache,
	baseOpts dynamicval.Options,
) (bool, []integrations.OutsideWriteDiff) {
	return openTestTDSOutsideReadAllowedWithHook(mockDb, cand, sentReq, liveRaw, liveSlots, allCands, poolCache, baseOpts, false, nil, false)
}

func openTestTDSOutsideReadAllowedWithHook(
	mockDb integrations.MockMemDb,
	cand *models.Mock,
	sentReq *sentRequest,
	liveRaw []byte,
	liveSlots []outsideReadFilterSlot,
	allCands []*models.Mock,
	poolCache **outsideRuleAPoolMetaCache,
	baseOpts dynamicval.Options,
	hasHookResult bool,
	hookRaw []byte,
	okHook bool,
) (bool, []integrations.OutsideWriteDiff) {
	if cand == nil || len(liveRaw) == 0 {
		return false, nil
	}
	recRaw, okRec := mockRecordedRawBounded(cand)
	if !okRec || len(recRaw) == 0 {
		return false, nil
	}
	reqMasked := genericMockHasRequestMask(cand)
	if reqMasked && !hasHookResult && hasPayloadHook() && len(liveRaw) >= 8 && (liveRaw[0] == 0x01 || liveRaw[0] == 0x03 || liveRaw[0] == 0x10) {
		hookRaw, okHook = applyGenericPayloadHook(liveRaw)
		hasHookResult = true
	}
	if reqMasked && okHook && len(hookRaw) > 0 && (liveRaw[0] == 0x01 || liveRaw[0] == 0x03) &&
		!tdsHookedFieldsMatchRecorded(recRaw, liveRaw, hookRaw) {
		return false, nil
	}
	var nc *util.NoiseChecker
	if reqMasked && len(cand.Noise) > 0 {
		if genericMarkedRowBlockedByRecordedElsewhere(context.Background(), mockDb, cand, nil, liveRaw, baseOpts) ||
			!genericLearnedMarkAllowsCandidate(context.Background(), mockDb, nil, liveRaw, cand, allCands, baseOpts) {
			return false, nil
		}
		nc = util.NewNoiseChecker(cand.Noise)
		if sentReq != nil && (sentReq.isRecorded(cand.Spec.GenericRequests, nc, false) || sentReq.isRecordedMasked(cand.Spec.GenericRequests, nc)) {
			return true, []integrations.OutsideWriteDiff{{
				Verdict:        dynamicval.VerdictAppMinted,
				MarkedOrMasked: true,
			}}
		}
	}
	compareRaw := liveRaw
	compareSlots := liveSlots
	if reqMasked && okHook && len(hookRaw) > 0 {
		compareRaw = hookRaw
		compareSlots = extractOutsideReadFilterSlots(hookRaw)
	}
	if !outsideRuleACandidateAllowedWithHook(mockDb, cand, sentReq, liveRaw, allCands, poolCache, baseOpts, true, true, hasHookResult, hookRaw, okHook) {
		if nc == nil || outsideRuleAViolatesSameThingGuard(recRaw, compareRaw, baseOpts, true) {
			return false, nil
		}
		// Allow an open-test TDS read whose ONLY differing slot values are
		// explicitly marked as noise in cand.Noise (e.g. inline UTF-16LE slot
		// value noise that raw-byte sentReq matching cannot inspect directly).
		recSlots := extractOutsideReadFilterSlots(recRaw)
		if len(recSlots) != len(compareSlots) || len(recSlots) == 0 {
			return false, nil
		}
		var noiseDiffs []integrations.OutsideWriteDiff
		for i := range compareSlots {
			if recSlots[i].key != compareSlots[i].key {
				return false, nil
			}
			if recSlots[i].val == compareSlots[i].val {
				continue
			}
			if !strings.HasPrefix(compareSlots[i].key, "tds_") || looksLikeJSONContainerStr(recSlots[i].val) || !nc.IsNoisy(recSlots[i].val) {
				return false, nil
			}
			noiseDiffs = append(noiseDiffs, integrations.OutsideWriteDiff{
				Verdict:        dynamicval.VerdictAppMinted,
				MarkedOrMasked: true,
			})
		}
		return len(noiseDiffs) > 0, noiseDiffs
	}
	if bytes.Equal(recRaw, liveRaw) {
		return true, nil
	}
	recSlots := extractOutsideReadFilterSlots(recRaw)
	if len(recSlots) != len(liveSlots) || len(recSlots) == 0 {
		return false, nil
	}
	var tdsInEqual map[string]bool
	tdsInChecked := false
	var appMade *genericShapeAppMadeInfo
	appMadeLoaded := false
	getAppMade := func() *genericShapeAppMadeInfo {
		if !appMadeLoaded {
			appMadeLoaded = true
			if ls, okL := ExtractGenericShapeBucketLive(nil, liveRaw, nil, genericLiveLoginHash(mockDb)); okL && ls.ShapeKey != "" {
				appMade = getOrBuildGenericShapeAppMadeInfo(mockDb, ls.ShapeKey, allCands, nil)
			}
		}
		return appMade
	}
	equalClear := 0
	diffAppMade := 0
	var diffs []integrations.OutsideWriteDiff
	for i := range liveSlots {
		if recSlots[i].key != liveSlots[i].key {
			return false, nil
		}
		if recSlots[i].val == liveSlots[i].val {
			equalClear++
			if isTDSWeekdayFieldName(liveSlots[i].field) && !baseOpts.Now.IsZero() {
				recCallDate, liveCallDate, hasCallDate := extractOutsideReadSlotCalendarDates(recSlots, liveSlots)
				recAt := cand.Spec.ReqTimestampMock
				recFitted := (hasCallDate && tdsWeekdayPairFitsDates("", time.Time{}, recSlots[i].val, recCallDate, time.UTC)) ||
					(!recAt.IsZero() && tdsWeekdayPairFitsDates("", time.Time{}, recSlots[i].val, recAt, baseOpts.AppZone))
				liveFitted := (hasCallDate && tdsWeekdayPairFitsDates("", time.Time{}, liveSlots[i].val, liveCallDate, time.UTC)) ||
					tdsWeekdayPairFitsDates("", time.Time{}, liveSlots[i].val, baseOpts.Now, baseOpts.AppZone)
				if recFitted && !liveFitted {
					return false, nil
				}
			}
			continue
		}
		if !strings.HasPrefix(liveSlots[i].key, "tds_") {
			return false, nil
		}
		isJSONSlotPair := looksLikeJSONContainerStr(recSlots[i].val) && looksLikeJSONContainerStr(liveSlots[i].val)
		if isJSONSlotPair && nc != nil && (nc.IsNoisy(recSlots[i].val) || nc.IsNoisyWithin(recSlots[i].val)) {
			sdOpts := baseOpts
			if !cand.Spec.ReqTimestampMock.IsZero() {
				sdOpts.RecordedAt = cand.Spec.ReqTimestampMock
			}
			if jsonContainerOnlyClockMeasuredOrRequestIDOrNoisyDiff(recSlots[i].val, liveSlots[i].val, sdOpts, getAppMade(), nc) {
				diffs = append(diffs, integrations.OutsideWriteDiff{
					Verdict:        dynamicval.VerdictAppMinted,
					MarkedOrMasked: true,
				})
				continue
			}
			return false, nil
		}
		if !isJSONSlotPair && nc != nil && (nc.IsNoisy(recSlots[i].val) || nc.IsNoisyWithin(recSlots[i].val)) {
			diffs = append(diffs, integrations.OutsideWriteDiff{
				Verdict:        dynamicval.VerdictAppMinted,
				MarkedOrMasked: true,
			})
			continue
		}
		if isTDSWeekdayFieldName(liveSlots[i].field) ||
			(isSingleDigitWeekdayVal(recSlots[i].val) && isSingleDigitWeekdayVal(liveSlots[i].val) &&
				isUnnamedOrPositionalGenericField(true, liveSlots[i].field) &&
				genericSlotProvenUnnamedWeekdayForRaw(mockDb, liveRaw, i, len(liveSlots), liveSlots[i].field, liveSlots[i].val, allCands)) {
			recCallDate, liveCallDate, hasCallDate := extractOutsideReadSlotCalendarDates(recSlots, liveSlots)
			recAt := cand.Spec.ReqTimestampMock
			fits := (hasCallDate && tdsWeekdayPairFitsDates(recSlots[i].val, recCallDate, liveSlots[i].val, liveCallDate, time.UTC)) ||
				(!baseOpts.Now.IsZero() && tdsWeekdayPairFitsDates(recSlots[i].val, recAt, liveSlots[i].val, baseOpts.Now, baseOpts.AppZone))
			if !fits {
				return false, nil
			}
			diffs = append(diffs, integrations.OutsideWriteDiff{
				Verdict: dynamicval.VerdictAppMinted,
				Kind:    dynamicval.KindTimestamp,
			})
			continue
		}
		if isPlainNumericWord(recSlots[i].val) && isPlainNumericWord(liveSlots[i].val) {
			if reqMasked {
				return false, nil
			}
			if baseOpts.IsKnownRecordedValue != nil && baseOpts.IsKnownRecordedValue(liveSlots[i].val) {
				return false, nil
			}
			diffs = append(diffs, integrations.OutsideWriteDiff{
				Verdict: dynamicval.VerdictAppMinted,
				Kind:    dynamicval.KindNone,
			})
			continue
		}
		v, k, _ := dynamicval.MatchFieldValueVerdict(liveSlots[i].field, recSlots[i].val, liveSlots[i].val, baseOpts)
		if isTDSReadUUIDPair(k, recSlots[i].val, liveSlots[i].val) {
			if am := getAppMade(); am.hasField(liveSlots[i].field) &&
				(baseOpts.IsKnownRecordedValue == nil || !baseOpts.IsKnownRecordedValue(liveSlots[i].val)) {
				diffAppMade++
				diffs = append(diffs, integrations.OutsideWriteDiff{
					Verdict: dynamicval.VerdictAppMinted,
					Kind:    dynamicval.KindUUID,
				})
				continue
			}
			if !tdsInChecked {
				tdsInChecked = true
				tdsInEqual = outsideTDSInListEqualKeys(recRaw, liveRaw)
			}
			if tdsInEqual[liveSlots[i].key] {
				diffs = append(diffs, integrations.OutsideWriteDiff{
					Verdict:       dynamicval.VerdictAppMinted,
					ListOrderOnly: true,
				})
				continue
			}
			// a mark on another field (e.g. date) frees ONLY
			// its own field; an unmarked differing UUID must be refused.
			if reqMasked {
				return false, nil
			}
			// When the open test already owns spent recordings of this SQL
			// Server read shape, an unmarked outside recording with a differing
			// UUID must never answer a brand-new unrecorded UUID (refuse instead
			// of leaking a foreign pause row; marked outside rows and exact
			// recorded outside UUIDs still match above).
			if openTestHasAnsweredOwnTDSReadShape(mockDb, liveRaw) {
				return false, nil
			}
			if outsideTDSUUIDSlotConflict(mockDb, cand, recSlots[i].val, liveSlots[i].val, baseOpts) {
				return false, nil
			}
			diffs = append(diffs, integrations.OutsideWriteDiff{
				Verdict: dynamicval.VerdictAppMinted,
				Kind:    dynamicval.KindUUID,
			})
			continue
		}
		sdOpts := baseOpts
		sdOpts.FieldName = liveSlots[i].field
		if !cand.Spec.ReqTimestampMock.IsZero() {
			sdOpts.RecordedAt = cand.Spec.ReqTimestampMock
		}
		if v == dynamicval.VerdictAppMinted && k == dynamicval.KindTimestamp {
			diffs = append(diffs, integrations.OutsideWriteDiff{
				Verdict:      dynamicval.VerdictAppMinted,
				Kind:         dynamicval.KindTimestamp,
				DateZoneRank: dynamicval.ClockDateZoneRank(recSlots[i].val, liveSlots[i].val, sdOpts),
			})
			continue
		}
		if dynamicval.SameClockDistance(recSlots[i].val, liveSlots[i].val, sdOpts) {
			diffs = append(diffs, integrations.OutsideWriteDiff{
				Verdict:      dynamicval.VerdictAppMinted,
				Kind:         dynamicval.KindTimestamp,
				DateZoneRank: dynamicval.ClockDateZoneRank(recSlots[i].val, liveSlots[i].val, sdOpts),
			})
			continue
		}
		if looksLikeJSONContainerStr(recSlots[i].val) && looksLikeJSONContainerStr(liveSlots[i].val) &&
			jsonContainerOnlyClockMeasuredOrRequestIDDiff(recSlots[i].val, liveSlots[i].val, sdOpts, getAppMade()) {
			diffs = append(diffs, integrations.OutsideWriteDiff{
				Verdict: dynamicval.VerdictAppMinted,
				Kind:    dynamicval.KindTimestamp,
			})
			continue
		}
		return false, nil
	}
	if diffAppMade > 0 && !getAppMade().allowsCandidate(diffAppMade, equalClear) {
		return false, nil
	}
	return true, diffs
}

// tryClaimOutsideServedOnDB atomically claims m in the per-DB outside-served
// set so concurrent callers on the consuming open-test read path never
// double-serve the same LifetimeSession recording.
func tryClaimOutsideServedOnDB(db integrations.MockMemDb, m *models.Mock) bool {
	if db == nil || m == nil || m.Name == "" {
		return true
	}
	kdb := genericKeepDB(db)
	kept, ok := integrations.Keep(kdb, genericOutsideCacheSlot{}, func() any {
		return &genericOutsideCache{}
	})
	if !ok {
		return true
	}
	c := kept.(*genericOutsideCache)
	ep := outsideNoticeEpoch(db)
	key := outsideServedKey(db, m.Name)
	c.mu.Lock()
	if !c.armed {
		c.armed = true
		c.mu.Unlock()
		c.armWhenRestaged(kdb)
		c.mu.Lock()
	}
	if c.stagingEpoch != 0 && ep != c.stagingEpoch {
		c.servedNames = nil
		c.stagingEpoch = ep
	} else if c.stagingEpoch == 0 {
		c.stagingEpoch = ep
	}
	if c.servedNames == nil {
		c.servedNames = make(map[string]struct{})
	}
	if _, already := c.servedNames[key]; already {
		c.mu.Unlock()
		return false
	}
	if len(c.servedNames) < 4096 {
		c.servedNames[key] = struct{}{}
	}
	c.mu.Unlock()
	return true
}

func unclaimOutsideServedOnDB(db integrations.MockMemDb, m *models.Mock) {
	if db == nil || m == nil || m.Name == "" {
		return
	}
	kept, ok := integrations.Keep(genericKeepDB(db), genericOutsideCacheSlot{}, func() any {
		return &genericOutsideCache{}
	})
	if !ok {
		return
	}
	c := kept.(*genericOutsideCache)
	key := outsideServedKey(db, m.Name)
	c.mu.Lock()
	delete(c.servedNames, key)
	c.mu.Unlock()
}

// finalizeOpenTestOutsideReadServe records learn tracking, connection state,
// and the one-per-shape second-look notice after a candidate has been selected
// (and consumed, when shouldConsume is true).
func finalizeOpenTestOutsideReadServe(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	reqBuff [][]byte,
	chosen *models.Mock,
	shapeKey string,
	markSecondLook bool,
) {
	if chosen == nil {
		return
	}
	if markSecondLook {
		if echo, echoEp, _, _ := getGenericDynamicEcho(mockDb); echo != nil {
			echo.markSecondLookAnswered(echoEp, chosen)
		}
	}
	if t := learn.TrackerFrom(ctx); t != nil {
		if in := integrations.InFlightOf(ctx); in != nil {
			t.ServedMockIn(chosen, in)
		} else {
			t.ServedMock(chosen)
		}
	}
	isFutureTDSRead := len(reqBuff) > 0 && len(reqBuff[0]) >= 8 &&
		(reqBuff[0][0] == 0x01 || reqBuff[0][0] == 0x03) &&
		genericMockInFuturePause(mockDb, chosen)
	if !isFutureTDSRead {
		markGenericAnswerUsedOnStore(integrations.ServingIn(ctx, mockDb), mockDb, chosen)
	}
	stateServed(ctx, chosen, reqBuff)
	noteGenericOutsideSecondLookServe(logger, mockDb, shapeKey, chosen.Name)
}

// markGenericAnswerUsedOnStore records chosen as used on the real store
// (serving -> mockDb -> unwrapped root store) so GetConsumedMocks always lists
// every answered recording and --remove-unused-mocks never deletes it.
func markGenericAnswerUsedOnStore(serving, mockDb integrations.MockMemDb, chosen *models.Mock) {
	if chosen == nil || chosen.Name == "" {
		return
	}
	if serving != nil && serving.MarkMockAsUsed(*chosen) {
		return
	}
	if mockDb != nil && mockDb != serving && mockDb.MarkMockAsUsed(*chosen) {
		return
	}
	if root := unwrapGenericRootDB(mockDb); root != nil && root != mockDb && root != serving {
		root.MarkMockAsUsed(*chosen)
	}
}

// matchOpenTestOutsideChangedRead answers an outside-of-test MS-TDS read that
// arrives while a test window is open (e.g., an unheld pause call after test
// n+1 has already opened). Rule A pool metadata is ALWAYS built across all
// candidates (never narrowed to a single pause) so cross-pause distinct-answer
// entity IDs stay refused. Present-pause unused recordings are consumed in
// recorded order (advancing r1 -> r2 -> r3 -> r3); fallback recordings rotate
// via secondLookOrder / markSecondLookAnswered (r1 -> r2 -> r3 -> r3).
func matchOpenTestOutsideChangedRead(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	reqBuff [][]byte,
	bgUnf []*models.Mock,
	ownUnf []*models.Mock,
	refused map[any]struct{},
	baseOpts dynamicval.Options,
	presentOnly bool,
) (resp []models.Payload, chosen *models.Mock, shapeKey string, shouldConsume bool, markSecondLook bool, ok bool) {
	return matchOpenTestOutsideChangedReadWithRefuse(ctx, logger, mockDb, reqBuff, bgUnf, ownUnf, refused, baseOpts, presentOnly, nil)
}

func matchOpenTestOutsideChangedReadWithRefuse(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	reqBuff [][]byte,
	bgUnf []*models.Mock,
	ownUnf []*models.Mock,
	refused map[any]struct{},
	baseOpts dynamicval.Options,
	presentOnly bool,
	fastRefused *bool,
) (resp []models.Payload, chosen *models.Mock, shapeKey string, shouldConsume bool, markSecondLook bool, ok bool) {
	if ctx != nil && ctx.Err() != nil {
		return nil, nil, "", false, false, false
	}
	if len(reqBuff) == 0 || mockDb == nil {
		return nil, nil, "", false, false, false
	}
	if integrations.OutsideTestView(mockDb) || (integrations.MockReplaySession(mockDb) && integrations.ExactServing(mockDb)) {
		return nil, nil, "", false, false, false
	}
	root := unwrapGenericBaseDB(mockDb)
	if root == nil {
		root = mockDb
	}
	curPause, sched, hasSched := integrations.CurrentPauseIndex(root)
	if presentOnly && (!hasSched || sched == nil || curPause < 0) {
		return nil, nil, "", false, false, false
	}
	total := totalBytes(reqBuff)
	if total == 0 || total > maxGenericDynamicValBytes {
		return nil, nil, "", false, false, false
	}
	liveRaw := joinChunksBounded(reqBuff, total)
	if _, okTDS := extractTDSOutsideReadMeta(liveRaw); !okTDS {
		return nil, nil, "", false, false, false
	}
	if baseOpts.Now.IsZero() {
		baseOpts.Now = integrations.AppClockNow(mockDb, time.Now())
	}
	if baseOpts.AppZone == nil {
		baseOpts.AppZone = integrations.AppZoneOf(ctx)
	}

	liveT, hasLiveT := extractOutsideTarget(liveRaw)
	liveTmplNumMasked := extractOutsideReadSQLTemplateMaskedComparedNumbers(liveRaw)
	liveSlots := extractOutsideReadFilterSlots(liveRaw)
	if len(liveSlots) == 0 {
		return nil, nil, "", false, false, false
	}
	liveHasDateOrEpoch := false
	for _, sl := range liveSlots {
		if isTDSValueDateOrEpochCandidate(sl.val) {
			liveHasDateOrEpoch = true
			break
		}
	}
	sentReq := newSentRequest(reqBuff)

	useShared := !outsideRuleABypassFastPathForTest.Load()
	if useShared && len(bgUnf) > 0 {
		bkHandled, bkResp, bkChosen, bkShape, bkDefer, bkRefusedFast := tryGenericBodyKeyOpenTDSRead(ctx, logger, mockDb, reqBuff, liveRaw, liveSlots, bgUnf, ownUnf, refused, baseOpts, presentOnly, curPause, sched, hasSched)
		if bkDefer || bkRefusedFast {
			return nil, nil, "", false, false, false
		}
		if bkHandled {
			if bkChosen == nil {
				return nil, nil, "", false, false, false
			}
			return bkResp, bkChosen, bkShape, false, false, true
		}
	}
	if useShared {
		if sbeHandled, sbeResp, sbeChosen, sbeShape := tryGenericShapeBucketOpenRead(ctx, mockDb, reqBuff, liveRaw, bgUnf, ownUnf, refused, baseOpts, presentOnly); sbeHandled {
			if sbeChosen == nil {
				return nil, nil, "", false, false, false
			}
			// Repeatable reads never consume or exhaust the pool.
			return sbeResp, sbeChosen, sbeShape, false, false, true
		}
	}
	var sharedIdx *sharedOutsideReadIndex
	var candidates []*models.Mock
	if useShared {
		sharedIdx = getOrBuildSharedOutsideReadIndex(ctx, root, mockDb, bgUnf, ownUnf, curPause, sched, hasSched)
		if sharedIdx == nil || len(sharedIdx.candidates) == 0 {
			return nil, nil, "", false, false, false
		}
		candidates = sharedIdx.candidates
	} else {
		candidates = collectOpenTestOutsideReadCandidates(mockDb, bgUnf, ownUnf)
		if len(candidates) == 0 {
			return nil, nil, "", false, false, false
		}
	}

	var sharedBucket *sharedOutsideReadBucket
	if useShared && hasLiveT && liveTmplNumMasked != "" {
		bKey := outsideRuleAPoolBucketKey{
			kind:      liveT.kind,
			verb:      liveT.verb,
			tmpl:      liveTmplNumMasked,
			slotCount: len(liveSlots),
		}
		sharedBucket = sharedIdx.buckets[bKey]
		if sharedBucket == nil && len(sharedIdx.unindexed) == 0 {
			return nil, nil, "", false, false, false
		}
		if len(sharedIdx.unindexed) == 0 {
			if refused, jsonRefused := sharedOutsideReadBucketCanFastRefuseKind(sharedBucket, liveRaw, liveT, liveSlots, baseOpts); refused {
				allowAppMadeJSON := false
				if jsonRefused {
					if ls, okL := ExtractGenericShapeBucketLive(reqBuff, liveRaw, nil, genericLiveLoginHash(mockDb)); okL && ls.ShapeKey != "" {
						if am := getOrBuildGenericShapeAppMadeInfo(mockDb, ls.ShapeKey, bgUnf, nil); am != nil && len(am.fields) > 0 {
							allowAppMadeJSON = true
						}
					}
				}
				if !allowAppMadeJSON {
					if jsonRefused && fastRefused != nil {
						*fastRefused = true
					}
					return nil, nil, "", false, false, false
				}
			}
		}
	}

	isPresentPause := func(m *models.Mock) bool {
		return isMockInPresentPause(m, curPause, sched, hasSched)
	}

	spentReader, hasSpentReader := mockDb.(interface{ MockSpent(string) bool })
	if !hasSpentReader && root != nil {
		spentReader, hasSpentReader = root.(interface{ MockSpent(string) bool })
	}
	var spentBgNames map[string]struct{}
	if spentBg := integrations.SpentBackground(mockDb, models.GENERIC); len(spentBg) > 0 {
		spentBgNames = make(map[string]struct{}, len(spentBg))
		for _, sm := range spentBg {
			if sm != nil && sm.Name != "" {
				spentBgNames[sm.Name] = struct{}{}
			}
		}
	}
	isUsed := func(m *models.Mock) bool {
		if m == nil {
			return false
		}
		if _, skip := refused[genericRefusedKey(m)]; skip {
			return true
		}
		if m.Name != "" {
			if _, spent := spentBgNames[m.Name]; spent {
				return true
			}
			if hasSpentReader && spentReader.MockSpent(m.Name) {
				return true
			}
		}
		return wasBgMockServed(mockDb, m) ||
			integrations.OutsideUsedBetween(mockDb, m.Name) ||
			integrations.IsOutsidePoolUsed(mockDb, m.Name) ||
			isOutsideServedOnDB(mockDb, m) ||
			integrations.IsRecordingUsed(mockDb, m)
	}

	// Build Rule A pool metadata LAZILY (once a non-empty pool is filtered),
	// ALWAYS over ALL outside-every-test candidates so cross-pause distinct
	// answers (e.g. id 1000001 at Pause 0 vs id 1000002 at Pause 1) stay
	// visible to the guard and refused while avoiding wasted parsing when no
	// present-pause recordings exist.
	var poolCache *outsideRuleAPoolMetaCache
	var poolMeta *outsideRuleAPoolMetaCache
	var candEntryIdx map[*models.Mock]int
	if sharedIdx != nil {
		poolCache = sharedIdx.poolMeta
		poolMeta = sharedIdx.poolMeta
		candEntryIdx = sharedIdx.candEntryIdx
	}
	ensurePoolMeta := func() {
		if poolMeta != nil {
			return
		}
		poolMeta = getOutsideRuleAPoolMeta(candidates, &poolCache)
		candEntryIdx = make(map[*models.Mock]int, len(candidates))
		entryCursor := 0
		for _, m := range candidates {
			if _, okR := mockRecordedRawBounded(m); okR {
				if entryCursor < len(poolMeta.entries) {
					candEntryIdx[m] = entryCursor
					entryCursor++
				}
			}
		}
	}

	type vettedReadCand struct {
		m                *models.Mock
		diffs            []integrations.OutsideWriteDiff
		canonAnswerBytes []byte
		hasCanonAnswer   bool
	}
	filterAllowed := func(pool []*models.Mock) []vettedReadCand {
		if len(pool) == 0 {
			return nil
		}
		usePreFilter := !outsideRuleABypassFastPathForTest.Load()
		if usePreFilter {
			ensurePoolMeta()
		}
		out := make([]vettedReadCand, 0, len(pool))
		for _, m := range pool {
			if m == nil {
				continue
			}
			// O(1) pre-filter via pre-parsed pool metadata (using number-masked
			// SQL templates so inline-number SQL batches match while differing
			// targets/templates/slot counts skip Jaccard similarity).
			if usePreFilter {
				if idx, hasIdx := candEntryIdx[m]; hasIdx {
					e := &poolMeta.entries[idx]
					if hasLiveT && (!e.hasTgt || e.target.kind != liveT.kind || e.target.verb != liveT.verb) {
						continue
					}
					if liveTmplNumMasked != "" && e.tmplNumMasked != liveTmplNumMasked {
						continue
					}
					if len(e.slots) != len(liveSlots) {
						continue
					}
				}
			}
			if !genericReleasedWouldAnswer(m, reqBuff) {
				continue
			}
			candOpts := baseOpts
			candOpts.RecordedAt = m.Spec.ReqTimestampMock
			allowedOK, diffs := openTestTDSOutsideReadAllowed(mockDb, m, sentReq, liveRaw, liveSlots, candidates, &poolCache, candOpts)
			if !allowedOK {
				continue
			}
			out = append(out, vettedReadCand{m: m, diffs: diffs})
		}
		return out
	}

	filterAllowedGroups := func(groups []*sharedOutsideReadGroup, extra []*models.Mock) []vettedReadCand {
		if len(groups) == 0 && len(extra) == 0 {
			return nil
		}
		out := make([]vettedReadCand, 0, len(groups))
		for _, g := range groups {
			if g == nil || g.rep == nil {
				continue
			}
			if !genericReleasedWouldAnswer(g.rep, reqBuff) {
				continue
			}
			if g.hasDistinctRecAt && (liveHasDateOrEpoch || g.hasDateOrEpoch) {
				for _, m := range g.mocks {
					candOpts := baseOpts
					candOpts.RecordedAt = m.Spec.ReqTimestampMock
					allowedOK, diffs := openTestTDSOutsideReadAllowed(mockDb, m, sentReq, liveRaw, liveSlots, candidates, &poolCache, candOpts)
					if allowedOK {
						out = append(out, vettedReadCand{m: m, diffs: diffs, canonAnswerBytes: g.canonAnswerBytes, hasCanonAnswer: true})
					}
				}
				continue
			}
			candOpts := baseOpts
			candOpts.RecordedAt = g.rep.Spec.ReqTimestampMock
			allowedOK, diffs := openTestTDSOutsideReadAllowed(mockDb, g.rep, sentReq, liveRaw, liveSlots, candidates, &poolCache, candOpts)
			if !allowedOK {
				continue
			}
			// All mocks in g share identical request and canonical response
			// bytes in recorded order: pass at most [firstUnused, last] so
			// repetitive 6,000-copy pools never trigger 6,000 per-caller
			// isUsed/AnswerBytes scans in DecideInOpenTestOutsideChangedCall.
			if len(g.mocks) > 2 {
				var firstUnused *models.Mock
				for _, m := range g.mocks {
					if !isUsed(m) {
						firstUnused = m
						break
					}
				}
				last := g.mocks[len(g.mocks)-1]
				if firstUnused != nil {
					out = append(out, vettedReadCand{m: firstUnused, diffs: diffs, canonAnswerBytes: g.canonAnswerBytes, hasCanonAnswer: true})
				}
				if last != firstUnused {
					out = append(out, vettedReadCand{m: last, diffs: diffs, canonAnswerBytes: g.canonAnswerBytes, hasCanonAnswer: true})
				}
			} else {
				for _, m := range g.mocks {
					out = append(out, vettedReadCand{m: m, diffs: diffs, canonAnswerBytes: g.canonAnswerBytes, hasCanonAnswer: true})
				}
			}
		}
		if len(extra) > 0 {
			out = append(out, filterAllowed(extra)...)
		}
		return out
	}

	shapeKey = outsideRuleANoticeShape(liveRaw, reqBuff)
	buildResp := func(m *models.Mock) []models.Payload {
		r := make([]models.Payload, len(m.Spec.GenericResponses))
		copy(r, m.Spec.GenericResponses)
		return rewriteAMQP091ResponseChannel(m.Spec.GenericRequests, reqBuff, r)
	}

	pickRealDiffs := func(vetted []vettedReadCand) []integrations.OutsideWriteDiff {
		for _, v := range vetted {
			if !isUsed(v.m) && len(v.diffs) > 0 {
				return v.diffs
			}
		}
		for _, v := range vetted {
			if len(v.diffs) > 0 {
				return v.diffs
			}
		}
		return nil
	}

	// 1. Present pause n always wins first when recordings exist in curPause,
	// advancing unused recordings in recorded order (r1 -> r2 -> r3 -> r3).
	if hasSched && sched != nil && curPause >= 0 {
		var vetted []vettedReadCand
		if useShared && hasLiveT && liveTmplNumMasked != "" {
			var pGroups []*sharedOutsideReadGroup
			if sharedBucket != nil {
				pGroups = sharedBucket.presentGroups
			}
			vetted = filterAllowedGroups(pGroups, sharedIdx.presentUnidx)
		} else {
			var presentPool []*models.Mock
			for _, m := range candidates {
				if isPresentPause(m) {
					presentPool = append(presentPool, m)
				}
			}
			if len(presentPool) > 0 {
				vetted = filterAllowed(presentPool)
			}
		}
		if len(vetted) > 0 {
			sort.SliceStable(vetted, func(i, j int) bool {
				return earlierRecordedGeneric(vetted[i].m, vetted[j].m)
			})
			allowed := make([]*models.Mock, len(vetted))
			canonByMock := make(map[*models.Mock][]byte, len(vetted))
			vettedDiffs := make(map[*models.Mock][]integrations.OutsideWriteDiff, len(vetted))
			for i, v := range vetted {
				allowed[i] = v.m
				vettedDiffs[v.m] = v.diffs
				if v.hasCanonAnswer {
					canonByMock[v.m] = v.canonAnswerBytes
				}
			}
			answerBytesFn := func(m *models.Mock) []byte {
				if b, okB := canonByMock[m]; okB {
					return b
				}
				return genericCanonicalAnswerBytesForPause(m)
			}
			diffs := pickRealDiffs(vetted)
			req := integrations.OutsideChangedCallRequest[*models.Mock]{
				ShapeKey: shapeKey,
				Diffs:    diffs,
				MockOf:   func(m *models.Mock) *models.Mock { return m },
				IsUsed:   isUsed,
				Fits:     func(*models.Mock) bool { return true },
				CandidateDiffs: func(m *models.Mock) []integrations.OutsideWriteDiff {
					if cd, ok := vettedDiffs[m]; ok {
						return cd
					}
					return diffs
				},
				AnswerBytes: answerBytesFn,
			}
			dec := integrations.DecideInOpenTestOutsideChangedCall(root, req, allowed)
			var pick *models.Mock
			consumePick := false
			switch dec.Action {
			case integrations.OutsidePauseServe:
				pick = dec.Mock
				consumePick = true
			case integrations.OutsidePauseRefuse:
				switch dec.Reason {
				case integrations.OutsidePauseRefuseAllUsed:
					// All present-pause recordings were used: repeat the last one (r1, r2, r3, r3).
					pick = allowed[len(allowed)-1]
					consumePick = false
				case integrations.OutsidePauseRefuseInOpenTestDisallowed:
					// Data-bearing vetted UUID read (openTestTDSOutsideReadAllowed
					// already verified UUID + Rule A guards): serve oldest unused
					// in present pause, or repeat the last once all are used.
					for _, m := range allowed {
						if !isUsed(m) {
							pick = m
							consumePick = true
							break
						}
					}
					if pick == nil {
						pick = allowed[len(allowed)-1]
						consumePick = false
					}
				}
			case integrations.OutsidePauseFallbackReleased, integrations.OutsidePauseAsToday:
				for _, m := range allowed {
					if !isUsed(m) {
						pick = m
						consumePick = true
						break
					}
				}
				if pick == nil {
					pick = allowed[len(allowed)-1]
					consumePick = false
				}
			}
			if pick != nil {
				return buildResp(pick), pick, shapeKey, consumePick, false, true
			}
		}
	}
	if presentOnly {
		return nil, nil, "", false, false, false
	}

	// 2. Non-consuming fallback when present pause n has no fitting recording
	// (e.g., Pause-0 rdu1/rdu6/rdc1/rdc6 asked while test 1..N is open):
	// rotate via secondLookOrder / markSecondLookAnswered (r1 -> r2 -> r3 -> r3).
	var vetted []vettedReadCand
	if useShared && hasLiveT && liveTmplNumMasked != "" {
		var aGroups []*sharedOutsideReadGroup
		if sharedBucket != nil {
			aGroups = sharedBucket.allGroups
		}
		vetted = filterAllowedGroups(aGroups, sharedIdx.unindexed)
	} else {
		vetted = filterAllowed(candidates)
	}
	if len(vetted) == 0 {
		return nil, nil, "", false, false, false
	}
	sort.SliceStable(vetted, func(i, j int) bool {
		return earlierRecordedGeneric(vetted[i].m, vetted[j].m)
	})
	allowed := make([]*models.Mock, len(vetted))
	canonByMock := make(map[*models.Mock][]byte, len(vetted))
	vettedDiffs := make(map[*models.Mock][]integrations.OutsideWriteDiff, len(vetted))
	for i, v := range vetted {
		allowed[i] = v.m
		vettedDiffs[v.m] = v.diffs
		if v.hasCanonAnswer {
			canonByMock[v.m] = v.canonAnswerBytes
		}
	}
	answerBytesFn := func(m *models.Mock) []byte {
		if b, okB := canonByMock[m]; okB {
			return b
		}
		return genericCanonicalAnswerBytesForPause(m)
	}
	echo, echoEp, _, _ := getGenericDynamicEcho(mockDb)
	ordered := allowed
	if echo != nil {
		ordered = echo.secondLookOrder(echoEp, allowed)
	}
	// Prefer unused recordings before already-used ones while preserving
	// secondLookOrder within each partition.
	unusedOrd := make([]*models.Mock, 0, len(ordered))
	usedOrd := make([]*models.Mock, 0, len(ordered))
	for _, m := range ordered {
		if !isUsed(m) {
			unusedOrd = append(unusedOrd, m)
		} else {
			usedOrd = append(usedOrd, m)
		}
	}
	ordered = append(unusedOrd, usedOrd...)
	diffs := pickRealDiffs(vetted)
	req := integrations.OutsideChangedCallRequest[*models.Mock]{
		ShapeKey: shapeKey,
		Diffs:    diffs,
		MockOf:   func(m *models.Mock) *models.Mock { return m },
		IsUsed:   isUsed,
		Fits:     func(*models.Mock) bool { return true },
		CandidateDiffs: func(m *models.Mock) []integrations.OutsideWriteDiff {
			if cd, ok := vettedDiffs[m]; ok {
				return cd
			}
			return diffs
		},
		AnswerBytes: answerBytesFn,
	}
	if len(allowed) >= 2 && isTDSReadPacketBuf(reqBuff) {
		firstResp := allowed[0].Spec.GenericResponses
		diff := false
		for i := 1; i < len(allowed); i++ {
			if sameGenericPollReadRequests(allowed[0].Spec.GenericRequests, allowed[i].Spec.GenericRequests) &&
				!sameGenericResponses(firstResp, allowed[i].Spec.GenericResponses) {
				diff = true
				break
			}
		}
		if diff {
			if won, claimed := pickGenericPollReadCandidate(mockDb, allowed, isUsed); won != nil {
				return buildResp(won), won, shapeKey, false, !claimed, true
			}
		}
	}
	dec := integrations.DecideInOpenTestOutsideChangedCall(root, req, allowed)
	var pick *models.Mock
	switch dec.Action {
	case integrations.OutsidePauseServe:
		pick = dec.Mock
	case integrations.OutsidePauseRefuse:
		if dec.Reason == integrations.OutsidePauseRefuseNoPresentPause ||
			dec.Reason == integrations.OutsidePauseRefuseAllUsed ||
			dec.Reason == integrations.OutsidePauseRefuseInOpenTestDisallowed {
			if idx, _ := findExactMatchOutcome(ordered, reqBuff, false); idx != -1 {
				pick = ordered[idx]
			} else {
				pick = ordered[0]
			}
		}
	case integrations.OutsidePauseFallbackReleased, integrations.OutsidePauseAsToday:
		if idx, _ := findExactMatchOutcome(ordered, reqBuff, false); idx != -1 {
			pick = ordered[idx]
		} else {
			pick = ordered[0]
		}
	}
	if pick == nil {
		return nil, nil, "", false, false, false
	}
	return buildResp(pick), pick, shapeKey, false, true, true
}

// genericReleasedWouldAnswer reports whether released v3.13.23 similarity
// selection (Guard 0: 0.9 filtered / 0.4 unfiltered; config-typed outside
// recordings use 0.4 just as v3.13.23 staged them in unfiltered) would answer
// reqBuff with m, ensuring exhausted heartbeat/as-today repeats never answer a
// call that v3.13.23 itself refuses.
func genericReleasedWouldAnswer(m *models.Mock, reqBuff [][]byte) bool {
	if m == nil {
		return false
	}
	single := []*models.Mock{m}
	if idx, _ := findExactMatchOutcome(single, reqBuff, false); idx != -1 {
		return true
	}
	threshold := 0.4
	if m.TestModeInfo.IsFiltered && m.Spec.Metadata["type"] != "config" {
		threshold = 0.9
	}
	if findBinaryMatch(single, reqBuff, threshold) != -1 {
		return true
	}
	// Hand-authored string-typed generic mocks (Type == models.String) carry
	// raw UTF-8 text rather than base64; compare them with the same Jaccard
	// threshold so v3.13.23 similarity semantics hold for both encodings.
	if len(m.Spec.GenericRequests) > 0 && len(m.Spec.GenericRequests[0].Message) > 0 &&
		m.Spec.GenericRequests[0].Message[0].Type == models.String {
		var recBytes []byte
		for _, p := range m.Spec.GenericRequests {
			for _, msg := range p.Message {
				recBytes = append(recBytes, msg.Data...)
			}
		}
		if len(recBytes) > 0 {
			req := newSentRequest(reqBuff)
			sim := exactJaccardStreams(len(recBytes), func(emit func([]byte) bool) { emit(recBytes) }, req.total, chunksByteStream(req.pieces), threshold)
			return sim > threshold
		}
	}
	return false
}
