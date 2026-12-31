package mocknoise

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"html"
	"sort"
	"strings"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

const (
	// maxAnswerScanDepth caps recursive unpacking layers (nested JSON-in-JSON
	// strings, XML-escaped JSON, hex bytea, one extra base64 level, and gRPC
	// protobuf wire strings) at 3 per recorded answer.
	maxAnswerScanDepth = 3
	// maxAnswerScanExtraBase64 caps extra inner base64 decoding levels per branch
	// to 1 beyond outer GenericResponses transport framing.
	maxAnswerScanExtraBase64 = 1
	// defaultAnswerScanByteLimit caps total inspected bytes per recorded answer.
	// Exceeding it stops scanning and sets ScanAnswerResult.Incomplete = true.
	defaultAnswerScanByteLimit = 256 << 10
	// maxAnswerScanStructDepth bounds plain JSON/map/slice structural nesting
	// inside a single decoded document.
	maxAnswerScanStructDepth = 8
	// maxAnswerScanSliceElems bounds elements visited per array/slice cell.
	maxAnswerScanSliceElems = 64
)

// answerScanExecCount counts actual ScanMockResponseAnswer executions (exposed
// inside package tests to prove each recorded answer is scanned once per set).
var answerScanExecCount atomic.Uint64

// AnswerField is one logical field/column/header name + text value discovered
// while scanning a recorded response answer.
type AnswerField struct {
	Name  string
	Value string
}

// ScanAnswerResult is the single-pass result of ScanMockResponseAnswer.
// Incomplete is true whenever the byte limit, recursion depth cap, truncated
// HTTP gzip stream, or BodySkipped prevented reading the full recorded answer.
type ScanAnswerResult struct {
	Texts           []string
	Fields          []AnswerField
	BytesScanned    int
	Incomplete      bool
	HadBrokenBase64 bool
}

type answerScanner struct {
	byteLimit    int
	bytesScanned int
	res          ScanAnswerResult
}

// ScanMockResponseAnswer scans m's recorded response payload in ONE shared,
// bounded pass (recursive unpack depth <= 3, byte limit maxBytes or
// defaultAnswerScanByteLimit when maxBytes <= 0). It handles all recorder-masked
// non-plaintext forms: nested JSON-in-JSON strings, XML entity-escaped JSON,
// map/slice/raw/CopyOut/hex PostgresV3 cells, MySQL JSON objects/arrays, Mongo
// EJSON + $binary.base64, HTTP/HTTP2/gRPC headers/trailers/stream bodies, HTTP/1.1
// gzip bodies, gRPC protoscope wire blocks, and one extra inner base64 level.
// Opaque compressed GenericResponses blobs are scanned as raw bytes without decompression.
func ScanMockResponseAnswer(m *models.Mock, maxBytes int) ScanAnswerResult {
	if m == nil {
		return ScanAnswerResult{}
	}
	answerScanExecCount.Add(1)
	if maxBytes <= 0 {
		maxBytes = defaultAnswerScanByteLimit
	}
	sc := &answerScanner{byteLimit: maxBytes}
	sc.scanMock(m)
	sc.res.BytesScanned = sc.bytesScanned
	return sc.res
}

func (sc *answerScanner) remaining() int {
	if sc.bytesScanned >= sc.byteLimit {
		return 0
	}
	return sc.byteLimit - sc.bytesScanned
}

func (sc *answerScanner) takeText(raw string) (string, bool) {
	if raw == "" {
		return "", true
	}
	rem := sc.remaining()
	if rem <= 0 {
		sc.res.Incomplete = true
		return "", false
	}
	if len(raw) > rem {
		sc.bytesScanned = sc.byteLimit
		sc.res.Incomplete = true
		return raw[:rem], true
	}
	sc.bytesScanned += len(raw)
	return raw, true
}

func (sc *answerScanner) emitText(raw string) (string, bool) {
	s, ok := sc.takeText(raw)
	if !ok || s == "" {
		return "", ok
	}
	sc.res.Texts = append(sc.res.Texts, s)
	return s, true
}

func (sc *answerScanner) emitField(name, val string) {
	if val == "" {
		return
	}
	sc.res.Fields = append(sc.res.Fields, AnswerField{Name: name, Value: val})
}

func (sc *answerScanner) scanMock(m *models.Mock) {
	s := &m.Spec
	if s.HTTPResp != nil {
		if s.HTTPResp.BodySkipped {
			sc.res.Incomplete = true
		}
		if s.HTTPResp.Body != "" {
			sc.scanHTTPPayload(s.HTTPResp.Body)
		}
		if len(s.HTTPResp.BodyRaw) > 0 {
			sc.scanHTTPPayload(string(s.HTTPResp.BodyRaw))
		}
		sc.scanHeaderMap(s.HTTPResp.Header)
		for i := range s.HTTPResp.StreamBody {
			for j := range s.HTTPResp.StreamBody[i].Data {
				f := s.HTTPResp.StreamBody[i].Data[j]
				sc.scanNamedString(f.Key, f.Value, 0, 0)
			}
		}
	}
	if s.HTTP2Resp != nil {
		if s.HTTP2Resp.Body != "" {
			sc.scanTextPayload(s.HTTP2Resp.Body, 0, 0)
		}
		sc.scanHeaderMap(s.HTTP2Resp.Headers)
		sc.scanHeaderMap(s.HTTP2Resp.Trailers)
	}
	if s.GRPCResp != nil {
		if s.GRPCResp.Body.DecodedData != "" {
			sc.scanGRPCProtoscope(s.GRPCResp.Body.DecodedData)
		}
		sc.scanHeaderMap(s.GRPCResp.Headers.OrdinaryHeaders)
		sc.scanHeaderMap(s.GRPCResp.Trailers.OrdinaryHeaders)
		for i := range s.GRPCResp.AdditionalMessages {
			if s.GRPCResp.AdditionalMessages[i].DecodedData != "" {
				sc.scanGRPCProtoscope(s.GRPCResp.AdditionalMessages[i].DecodedData)
			}
		}
	}
	for i := range s.MySQLResponses {
		resp := &s.MySQLResponses[i]
		if resp.Payload != "" {
			sc.scanTextPayload(resp.Payload, 0, 0)
		}
		switch msg := resp.Message.(type) {
		case *mysql.TextResultSet:
			if msg == nil {
				continue
			}
			for _, row := range msg.Rows {
				if row == nil {
					continue
				}
				for j := range row.Values {
					colName, orgName := "", ""
					if j < len(msg.Columns) && msg.Columns[j] != nil {
						colName = msg.Columns[j].Name
						orgName = msg.Columns[j].OrgName
					}
					sc.scanSQLScalar(colName, orgName, row.Values[j].Value)
				}
			}
		case *mysql.BinaryProtocolResultSet:
			if msg == nil {
				continue
			}
			for _, row := range msg.Rows {
				if row == nil {
					continue
				}
				for j := range row.Values {
					colName, orgName := "", ""
					if j < len(msg.Columns) && msg.Columns[j] != nil {
						colName = msg.Columns[j].Name
						orgName = msg.Columns[j].OrgName
					}
					sc.scanSQLScalar(colName, orgName, row.Values[j].Value)
				}
			}
		}
	}
	if s.PostgresV3 != nil {
		if s.PostgresV3.Query != nil && s.PostgresV3.Query.Response != nil {
			resp := s.PostgresV3.Query.Response
			for _, row := range resp.Rows {
				for j, cell := range row {
					colName := ""
					if j < len(resp.RowDescription) {
						colName = resp.RowDescription[j].Name
					}
					sc.scanStructuredCell(colName, cell.Value, 0, 0, 0)
				}
			}
			if resp.CopyOut != nil {
				for _, pkt := range resp.CopyOut.Data {
					if len(pkt) > 0 {
						sc.scanTextPayload(string(pkt), 0, 0)
					}
				}
			}
		}
		if s.PostgresV3.Data != nil {
			for _, row := range s.PostgresV3.Data.Rows {
				for j, cell := range row {
					colName := ""
					if j < len(s.PostgresV3.Data.Columns) {
						colName = s.PostgresV3.Data.Columns[j]
					}
					sc.scanStructuredCell(colName, cell.Value, 0, 0, 0)
				}
			}
		}
	}
	for i := range s.MongoResponses {
		switch msg := s.MongoResponses[i].Message.(type) {
		case *models.MongoOpMessage:
			if msg == nil {
				continue
			}
			for _, sec := range msg.Sections {
				sc.scanTextPayload(sec, 0, 0)
			}
		case *models.MongoOpReply:
			if msg == nil {
				continue
			}
			for _, doc := range msg.Documents {
				sc.scanTextPayload(doc, 0, 0)
			}
		}
	}
	for i := range s.GenericResponses {
		for j := range s.GenericResponses[i].Message {
			msg := s.GenericResponses[i].Message[j]
			if strings.EqualFold(msg.Type, "base64") || strings.EqualFold(msg.Type, "binary") {
				dec, ok := decodeBase64GenericPayload(msg.Data)
				if !ok {
					sc.res.HadBrokenBase64 = true
					continue
				}
				// Opaque compressed GenericResponses blobs (gzip/snappy/lz4/zstd) are
				// passed through without decompression.
				sc.scanTextPayload(string(dec), 0, 0)
				if bytes.IndexByte(dec, 0) >= 0 {
					if u0 := decodeUTF16LEText(dec); u0 != "" {
						sc.scanTextPayload(u0, 0, 0)
					}
					if len(dec) > 1 {
						if u1 := decodeUTF16LEText(dec[1:]); u1 != "" {
							sc.scanTextPayload(u1, 0, 0)
						}
					}
				}
				continue
			}
			// Non-binary/non-base64 messages stay plain text at top level; only
			// JSON/XML nested fields inside them may unpack one base64 level.
			sc.scanTextPayload(msg.Data, 0, 0)
		}
	}
}

func (sc *answerScanner) scanHTTPPayload(raw string) {
	if len(raw) >= 2 && raw[0] == 0x1f && raw[1] == 0x8b {
		rem := sc.remaining()
		if rem <= 0 {
			sc.res.Incomplete = true
			return
		}
		if unz, truncated, ok := gunzipBounded([]byte(raw), int64(rem)); ok {
			if truncated {
				sc.res.Incomplete = true
			}
			sc.scanTextPayload(string(unz), 0, 0)
			return
		}
	}
	sc.scanTextPayload(raw, 0, 0)
}

func (sc *answerScanner) scanHeaderMap(hdrs map[string]string) {
	if len(hdrs) == 0 {
		return
	}
	keys := make([]string, 0, len(hdrs))
	for k := range hdrs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		sc.scanNamedString(k, hdrs[k], 0, 0)
	}
}

func (sc *answerScanner) scanGRPCProtoscope(decoded string) {
	s, ok := sc.emitText(decoded)
	if !ok || s == "" {
		return
	}
	sc.unpackTextContent(s, 0, 0, false)
	// Reuse the gRPC protobuf wire reader as one of the shared forms.
	collectProtoscopeWireStrings(decoded, func(wireStr string) {
		if sc.remaining() <= 0 {
			sc.res.Incomplete = true
			return
		}
		ws, wok := sc.emitText(wireStr)
		if !wok || ws == "" {
			return
		}
		sc.emitField("", ws)
		sc.unpackTextContent(ws, 1, 0, true)
	})
}

func (sc *answerScanner) scanSQLScalar(colName, orgName string, rawVal any) {
	var sv string
	switch val := rawVal.(type) {
	case string:
		sv = val
	case []byte:
		if len(val) > 0 {
			sv = string(val)
		}
	default:
		return
	}
	if sv == "" {
		return
	}
	s, ok := sc.emitText(sv)
	if !ok || s == "" {
		return
	}
	if colName != "" {
		sc.emitField(colName, s)
	}
	if orgName != "" && orgName != colName {
		sc.emitField(orgName, s)
	}
	sc.unpackTextContent(s, 0, 0, true)
}

func (sc *answerScanner) scanNamedString(name, val string, unpackDepth, b64Depth int) {
	if val == "" {
		return
	}
	s, ok := sc.emitText(val)
	if !ok || s == "" {
		return
	}
	sc.emitField(name, s)
	sc.unpackTextContent(s, unpackDepth, b64Depth, true)
}

func (sc *answerScanner) scanTextPayload(raw string, unpackDepth, b64Depth int) {
	if raw == "" {
		return
	}
	s, ok := sc.emitText(raw)
	if !ok || s == "" {
		return
	}
	sc.unpackTextContent(s, unpackDepth, b64Depth, false)
}

func (sc *answerScanner) scanStructuredCell(colName string, v any, structDepth, unpackDepth, b64Depth int) {
	if v == nil || structDepth > maxAnswerScanStructDepth {
		return
	}
	if sc.remaining() <= 0 {
		sc.res.Incomplete = true
		return
	}
	switch x := v.(type) {
	case string:
		sc.scanNamedString(colName, x, unpackDepth, b64Depth)
	case []byte:
		if len(x) > 0 {
			sc.scanNamedString(colName, string(x), unpackDepth, b64Depth)
		}
	case models.PostgresV3CellRaw:
		if len(x.Bytes) > 0 {
			sc.scanNamedString(colName, string(x.Bytes), unpackDepth, b64Depth)
		}
	case *models.PostgresV3CellRaw:
		if x != nil && len(x.Bytes) > 0 {
			sc.scanNamedString(colName, string(x.Bytes), unpackDepth, b64Depth)
		}
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			sc.scanStructuredCell(k, x[k], structDepth+1, unpackDepth, b64Depth)
		}
	case []any:
		limit := len(x)
		if limit > maxAnswerScanSliceElems {
			limit = maxAnswerScanSliceElems
			sc.res.Incomplete = true
		}
		for i := 0; i < limit; i++ {
			sc.scanStructuredCell(colName, x[i], structDepth+1, unpackDepth, b64Depth)
		}
	}
}

func (sc *answerScanner) unpackTextContent(raw string, unpackDepth, b64Depth int, allowInnerB64 bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return
	}
	// 1. JSON object or array (counts as one unpack layer).
	if len(trimmed) >= 2 && (trimmed[0] == '{' || trimmed[0] == '[') {
		if unpackDepth >= maxAnswerScanDepth {
			sc.res.Incomplete = true
			return
		}
		var doc any
		if json.Unmarshal([]byte(trimmed), &doc) == nil {
			sc.walkJSONValue(doc, "", 0, unpackDepth+1, b64Depth)
			return
		}
	}
	// 2. XML entity-escaped JSON (e.g. SQS ReceiveMessage <Body>{&quot;...&quot;}</Body>).
	if strings.Contains(trimmed, "&quot;") || strings.Contains(trimmed, "&#34;") {
		if unpackDepth >= maxAnswerScanDepth {
			sc.res.Incomplete = true
			return
		}
		unesc := html.UnescapeString(trimmed)
		if unesc != trimmed {
			if s, ok := sc.emitText(unesc); ok && s != "" {
				sc.unpackTextContent(s, unpackDepth+1, b64Depth, allowInnerB64)
			}
			return
		}
	}
	// 3. Postgres \x hex bytea cell encoding.
	if strings.HasPrefix(trimmed, `\x`) && len(trimmed) >= 10 && (len(trimmed)-2)%2 == 0 {
		if unpackDepth >= maxAnswerScanDepth {
			sc.res.Incomplete = true
			return
		}
		if dec, err := hex.DecodeString(trimmed[2:]); err == nil && len(dec) > 0 && isPrintableUTF8WireString(dec) {
			if s, ok := sc.emitText(string(dec)); ok && s != "" {
				sc.unpackTextContent(s, unpackDepth+1, b64Depth, allowInnerB64)
			}
			return
		}
	}
	// 4. Embedded JSON payload(s) inside wire/RESP/XML framing (supports
	// multiple separate JSON objects within one frame).
	if strings.IndexByte(trimmed, '{') >= 0 {
		if unpackDepth >= maxAnswerScanDepth {
			sc.res.Incomplete = true
			return
		}
		if sc.scanEmbeddedJSONObjects(trimmed, unpackDepth, b64Depth) {
			return
		}
	}
	// 5. One extra base64 level for inner fields (Kafka records, Mongo $binary, Aerospike raw_body).
	if allowInnerB64 && looksLikeInnerBase64(trimmed) {
		if b64Depth >= maxAnswerScanExtraBase64 || unpackDepth >= maxAnswerScanDepth {
			sc.res.Incomplete = true
			return
		}
		if dec, ok := decodeInnerBase64Payload(trimmed); ok {
			if s, sok := sc.emitText(string(dec)); sok && s != "" {
				sc.emitField("", s)
				sc.unpackTextContent(s, unpackDepth+1, b64Depth+1, true)
			}
		}
	}
}

func (sc *answerScanner) walkJSONValue(v any, parentKey string, structDepth, unpackDepth, b64Depth int) {
	if v == nil || structDepth > maxAnswerScanStructDepth {
		return
	}
	if sc.remaining() <= 0 {
		sc.res.Incomplete = true
		return
	}
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			val := x[k]
			if str, ok := val.(string); ok {
				sc.emitField(k, str)
				if sc.needsRecursiveUnpack(str) {
					sc.unpackTextContent(str, unpackDepth, b64Depth, true)
				}
				continue
			}
			sc.walkJSONValue(val, k, structDepth+1, unpackDepth, b64Depth)
		}
	case []any:
		limit := len(x)
		if limit > maxAnswerScanSliceElems {
			limit = maxAnswerScanSliceElems
			sc.res.Incomplete = true
		}
		for i := 0; i < limit; i++ {
			if str, ok := x[i].(string); ok {
				sc.emitField(parentKey, str)
				if sc.needsRecursiveUnpack(str) {
					sc.unpackTextContent(str, unpackDepth, b64Depth, true)
				}
				continue
			}
			sc.walkJSONValue(x[i], parentKey, structDepth+1, unpackDepth, b64Depth)
		}
	}
}

func (sc *answerScanner) needsRecursiveUnpack(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < 2 {
		return false
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		return true
	}
	if strings.Contains(trimmed, "&quot;") || strings.Contains(trimmed, "&#34;") {
		return true
	}
	if strings.HasPrefix(trimmed, `\x`) && len(trimmed) >= 10 {
		return true
	}
	return looksLikeInnerBase64(trimmed)
}

func looksLikeInnerBase64(s string) bool {
	if len(s) < 12 || len(s) > 65536 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlphaNum := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '+' && c != '/' && c != '=' && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

func decodeInnerBase64Payload(s string) ([]byte, bool) {
	var dec []byte
	var err error
	if strings.ContainsAny(s, "-_") {
		dec, err = base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
	} else if len(s)%4 == 0 {
		dec, err = base64.StdEncoding.DecodeString(s)
	} else {
		dec, err = base64.RawStdEncoding.DecodeString(s)
	}
	if err != nil || len(dec) < 6 || !isPrintableUTF8WireString(dec) {
		return nil, false
	}
	trimmed := bytes.TrimSpace(dec)
	if len(trimmed) == 0 {
		return nil, false
	}
	if trimmed[0] == '{' || trimmed[0] == '[' || trimmed[0] == '<' {
		return dec, true
	}
	if bytes.ContainsAny(trimmed, "@+:=,") {
		return dec, true
	}
	return nil, false
}

// scanEmbeddedJSONObjects scans one or more embedded JSON objects within a
// single wire/RESP/XML frame (bounded to 16 objects per frame).
func (sc *answerScanner) scanEmbeddedJSONObjects(trimmed string, unpackDepth, b64Depth int) bool {
	const maxEmbeddedObjects = 16
	found := false
	pos := 0
	for objs := 0; objs < maxEmbeddedObjects && pos < len(trimmed); {
		rel := strings.IndexByte(trimmed[pos:], '{')
		if rel < 0 {
			break
		}
		start := pos + rel
		dec := json.NewDecoder(strings.NewReader(trimmed[start:]))
		var doc any
		if err := dec.Decode(&doc); err == nil && doc != nil {
			sc.walkJSONValue(doc, "", 0, unpackDepth+1, b64Depth)
			found = true
			objs++
			consumed := int(dec.InputOffset())
			if consumed <= 0 {
				pos = start + 1
			} else {
				pos = start + consumed
			}
			continue
		}
		pos = start + 1
	}
	return found
}
