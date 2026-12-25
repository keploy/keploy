package models

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/models/mysql"
)

// OverlapTimeRange is a merged [Start, End] UnixNano interval covering a
// connected component of >= 2 strictly overlapping recorded test windows.
type OverlapTimeRange struct {
	Start int64
	End   int64
}

type overlapRangesCtxKey struct{}

// WithOverlapRanges attaches overlap component intervals to ctx so the mock
// file indexer computes compact overlap keys (16 bytes total: 8-byte shape
// hash + 8-byte exact hash) ONLY for recordings whose recorded timestamp lies
// inside an overlap component, before their payloads are left on disk.
func WithOverlapRanges(ctx context.Context, ranges []OverlapTimeRange) context.Context {
	if len(ranges) == 0 {
		return ctx
	}
	return context.WithValue(ctx, overlapRangesCtxKey{}, ranges)
}

// OverlapRangesFromContext returns the overlap intervals attached by
// WithOverlapRanges, or nil when none are set.
func OverlapRangesFromContext(ctx context.Context) []OverlapTimeRange {
	if ctx == nil {
		return nil
	}
	r, _ := ctx.Value(overlapRangesCtxKey{}).([]OverlapTimeRange)
	return r
}

// OverlapRangesOf returns the disjoint sorted [Start, End] intervals of all
// connected components containing >= 2 strictly overlapping recorded test
// windows (A.Start < B.End && B.Start < A.End). Returns nil when no two test
// windows strictly overlap (zero overhead for non-overlapping test sets).
func OverlapRangesOf(testCases []*TestCase) []OverlapTimeRange {
	if len(testCases) < 2 {
		return nil
	}
	type win struct{ start, end int64 }
	wins := make([]win, 0, len(testCases))
	sorted := true
	for _, tc := range testCases {
		if tc == nil || tc.Name == "" {
			continue
		}
		w := RecordedWindow(tc)
		if w.Start.IsZero() || w.End.IsZero() || w.End.Before(w.Start) {
			continue
		}
		cur := win{start: w.Start.UnixNano(), end: w.End.UnixNano()}
		if sorted && len(wins) > 0 {
			prev := wins[len(wins)-1]
			if cur.start < prev.start || (cur.start == prev.start && cur.end < prev.end) {
				sorted = false
			}
		}
		wins = append(wins, cur)
	}
	if len(wins) < 2 {
		return nil
	}
	if !sorted {
		sort.Slice(wins, func(i, j int) bool {
			if wins[i].start != wins[j].start {
				return wins[i].start < wins[j].start
			}
			return wins[i].end < wins[j].end
		})
	}
	var out []OverlapTimeRange
	curStart := wins[0].start
	curEnd := wins[0].end
	curCount := 1
	for i := 1; i < len(wins); i++ {
		if wins[i].start < curEnd {
			curCount++
			if wins[i].end > curEnd {
				curEnd = wins[i].end
			}
		} else {
			if curCount >= 2 {
				out = append(out, OverlapTimeRange{Start: curStart, End: curEnd})
			}
			curStart = wins[i].start
			curEnd = wins[i].end
			curCount = 1
		}
	}
	if curCount >= 2 {
		out = append(out, OverlapTimeRange{Start: curStart, End: curEnd})
	}
	return out
}

// InOverlapRanges reports whether ts lies inside any disjoint sorted interval
// in ranges in O(log len(ranges)) time.
func InOverlapRanges(ranges []OverlapTimeRange, ts time.Time) bool {
	if len(ranges) == 0 || ts.IsZero() {
		return false
	}
	at := ts.UnixNano()
	idx := sort.Search(len(ranges), func(i int) bool { return ranges[i].End >= at })
	return idx < len(ranges) && ranges[idx].Start <= at
}

// OverlapKeys returns the compact 16-byte overlap identity for m: an 8-byte
// structural shape hash (shapeHash), an 8-byte exact-request hash (exactHash),
// and the read-only classification (isRead). When m's payload was left on disk
// (LeavePayloadOnDiskForOverlap), it returns the precomputed hashes without
// re-reading the mock file. When m is held full in memory, it runs the exact
// same computeOverlapKeys function so full and slim entries always produce
// identical keys.
func (m *Mock) OverlapKeys() (shapeHash uint64, exactHash uint64, isRead bool, ok bool) {
	if m == nil {
		return 0, 0, false, false
	}
	if m.onDisk != nil {
		return m.onDisk.overlapShape, m.onDisk.overlapExact, m.onDisk.overlapIsRead, m.onDisk.hasOverlapKeys
	}
	return computeOverlapKeys(m)
}

// --- Zero-allocation dual 64-bit overlap key hasher (16 bytes total) ---
//
// Computes two 64-bit hashes in one pass over m's request payload:
//   - shape: replaces ONLY recorded app-made types (Postgres UUID/temporal
//     ParamOIDs, MySQL temporal Parameter.Type, Go time.Time) and explicit
//     canonical UUID / ISO-8601 timestamp formats — NEVER by byte length
//     ("16 bytes") or word heuristics (e.g. shop-item-q000001q stays literal).
//   - exact: hashes EVERY request value verbatim (no UUID or timestamp
//     normalization), skipping only transport/session identifiers such as
//     MySQL statement_id/sequence_id/connection_id and non-key HTTP headers.

type overlapHash64 struct {
	h uint64
}

func newOverlapHash64(seed uint64) overlapHash64 {
	return overlapHash64{h: seed}
}

func (s *overlapHash64) writeByte(b byte) {
	s.h ^= uint64(b)
	s.h *= 1099511628211
}

func (s *overlapHash64) writeString(str string) {
	for i := 0; i < len(str); i++ {
		s.writeByte(str[i])
	}
}

func (s *overlapHash64) writeBytes(b []byte) {
	for _, c := range b {
		s.writeByte(c)
	}
}

func (s *overlapHash64) writeSep() {
	s.writeByte(0x1f)
}

func (s *overlapHash64) writeUint64(v uint64) {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], v)
	s.writeBytes(buf[:])
}

type overlapKeyHasher struct {
	shape overlapHash64
	exact overlapHash64
}

func newOverlapKeyHasher() overlapKeyHasher {
	return overlapKeyHasher{
		shape: newOverlapHash64(14695981039346656037),
		exact: newOverlapHash64(14695981039346656037 ^ 0x9e3779b97f4a7c15),
	}
}

func (k *overlapKeyHasher) writeBothString(s string) {
	k.shape.writeString(s)
	k.exact.writeString(s)
}

func (k *overlapKeyHasher) writeBothByte(b byte) {
	k.shape.writeByte(b)
	k.exact.writeByte(b)
}

func (k *overlapKeyHasher) writeBothSep() {
	k.shape.writeSep()
	k.exact.writeSep()
}

func (k *overlapKeyHasher) writeBothUint64(v uint64) {
	k.shape.writeUint64(v)
	k.exact.writeUint64(v)
}

func (k *overlapKeyHasher) writeBothBytes(b []byte) {
	k.shape.writeBytes(b)
	k.exact.writeBytes(b)
}

func computeOverlapKeys(mk *Mock) (uint64, uint64, bool, bool) {
	if mk == nil {
		return 0, 0, false, false
	}
	k := newOverlapKeyHasher()
	k.writeBothString(string(mk.Kind))
	k.writeBothSep()

	matched := false
	switch {
	case mk.Spec.PostgresV3 != nil:
		pg := mk.Spec.PostgresV3
		k.writeBothString("pgv3:")
		k.writeBothString(pg.Type)
		k.writeBothSep()
		if pg.Query != nil {
			q := pg.Query
			if q.SQLNormalized != "" {
				k.writeBothString(q.SQLNormalized)
			} else {
				k.writeBothString(q.SQLAstHash)
			}
			k.writeBothSep()
			for i, cell := range q.BindValues {
				var oid uint32
				if i < len(q.ParamOIDs) {
					oid = q.ParamOIDs[i]
				}
				writePGCellDual(&k, oid, cell.Value)
				k.writeBothSep()
			}
			k.writeBothSep()
			for _, cell := range q.Literals {
				writePGCellDual(&k, 0, cell.Value)
				k.writeBothSep()
			}
		}
		matched = true

	case mk.Spec.HTTPReq != nil:
		req := mk.Spec.HTTPReq
		k.writeBothString("http:")
		k.writeBothString(string(req.Method))
		k.writeBothSep()
		var hdrHost, hdrRange, hdrAmz, hdrContentRange, hdrContentType string
		isAWS := strings.Contains(strings.ToLower(req.URL), "amazonaws.com") ||
			strings.Contains(strings.ToLower(req.URL), "x-amz-")
		for hk, hv := range req.Header {
			switch {
			case strings.EqualFold(hk, "host"):
				hdrHost = hv
			case strings.EqualFold(hk, "range"):
				hdrRange = hv
			case strings.EqualFold(hk, "x-amz-target"):
				hdrAmz = hv
				isAWS = true
			case strings.EqualFold(hk, "content-range"):
				hdrContentRange = hv
			case strings.EqualFold(hk, "content-type"):
				hdrContentType = hv
			case strings.EqualFold(hk, "x-amz-date") || strings.EqualFold(hk, "x-amz-security-token"):
				isAWS = true
			case strings.EqualFold(hk, "authorization") && strings.HasPrefix(hv, "AWS4-"):
				isAWS = true
			}
		}
		if hdrHost == "" && mk.Spec.Metadata != nil {
			hdrHost = mk.Spec.Metadata["destAddr"]
		}
		if hdrHost != "" {
			k.writeBothString("host=")
			k.writeBothString(strings.ToLower(hdrHost))
			k.writeBothSep()
		}
		writeHTTPURLDual(&k, req.URL, isAWS)
		k.writeBothSep()
		if hdrRange != "" {
			k.writeBothString("range=")
			writeStringDual(&k, hdrRange)
			k.writeBothSep()
		}
		if hdrAmz != "" {
			k.writeBothString("x-amz-target=")
			writeStringDual(&k, hdrAmz)
			k.writeBothSep()
		}
		if hdrContentRange != "" {
			k.writeBothString("content-range=")
			writeStringDual(&k, hdrContentRange)
			k.writeBothSep()
		}
		writeHTTPBodyDual(&k, hdrContentType, req.Body, isAWS)
		matched = true

	case mk.Spec.HTTP2Req != nil:
		req := mk.Spec.HTTP2Req
		k.writeBothString("http2:")
		k.writeBothString(string(req.Method))
		k.writeBothSep()
		writeStringDual(&k, req.Authority)
		k.writeBothSep()
		isAWS := strings.Contains(strings.ToLower(req.Authority), "amazonaws.com") ||
			strings.Contains(strings.ToLower(req.URL), "x-amz-")
		writeHTTPURLDual(&k, req.URL, isAWS)
		k.writeBothSep()
		writeHTTPBodyDual(&k, "", req.Body, isAWS)
		matched = true

	case len(mk.Spec.MySQLRequests) > 0:
		k.writeBothString("mysql:")
		for _, req := range mk.Spec.MySQLRequests {
			if req.Header != nil {
				k.writeBothString(req.Header.Type)
			}
			k.writeBothSep()
			if q := req.Meta["query"]; q != "" {
				writeStringDual(&k, q)
			}
			k.writeBothSep()
			writeMySQLMessageDual(&k, req.Message)
			k.writeBothSep()
		}
		matched = true

	case len(mk.Spec.PostgresRequestsV2) > 0:
		k.writeBothString("pgv2:")
		for _, req := range mk.Spec.PostgresRequestsV2 {
			for _, pkt := range req.Packets {
				if pkt.Header != nil {
					k.writeBothString(pkt.Header.Type)
				}
				k.writeBothSep()
				writeAnyDual(&k, pkt.Message)
				k.writeBothSep()
			}
		}
		matched = true

	case len(mk.Spec.MongoRequests) > 0:
		k.writeBothString("mongo:")
		for _, req := range mk.Spec.MongoRequests {
			if req.Header != nil {
				k.writeBothUint64(uint64(req.Header.Opcode))
			}
			k.writeBothSep()
			writeMongoMessageDual(&k, req.Message)
			k.writeBothSep()
		}
		matched = true

	case mk.Spec.GRPCReq != nil:
		k.writeBothString("grpc:")
		if p := mk.Spec.GRPCReq.Headers.PseudoHeaders[":path"]; p != "" {
			writeStringDual(&k, p)
		}
		k.writeBothSep()
		writeStringDual(&k, mk.Spec.GRPCReq.Body.DecodedData)
		matched = true

	case len(mk.Spec.GenericRequests) > 0:
		k.writeBothString("generic:")
		for _, req := range mk.Spec.GenericRequests {
			for _, msg := range req.Message {
				writeGenericWirePayloadDual(&k, mk.Kind, msg)
				k.writeBothSep()
			}
		}
		matched = true
	}

	if !matched {
		return 0, 0, false, false
	}
	return k.shape.h, k.exact.h, ClassifyOutsideCall(mk) == OutsideCallRead, true
}

// PostgreSQL standard parameter OIDs for UUID and temporal types (used BEFORE
// value inspection so pgx binary-encoded uuid and timestamp/timestamptz/date
// payloads normalize identically in shapeHash while exactHash hashes the raw
// value verbatim). Never normalizes by "16 bytes" or word appearance.
func writePGCellDual(k *overlapKeyHasher, oid uint32, val any) {
	if val == nil {
		k.writeBothString("<NULL>")
		return
	}
	// Exact hash ALWAYS records the verbatim value (never normalized).
	writeExactPGCell(&k.exact, val)

	// Shape hash checks recorded Postgres parameter OIDs first.
	switch oid {
	case 2950: // uuid
		k.shape.writeString("<UUID>")
		return
	case 2951: // uuid[]
		k.shape.writeString("<UUID[]>")
		return
	case 1082, 1083, 1114, 1184, 1266: // date, time, timestamp, timestamptz, timetz
		k.shape.writeString("<TS>")
		return
	case 1182, 1183, 1115, 1185, 1270: // date[], time[], timestamp[], timestamptz[], timetz[]
		k.shape.writeString("<TS[]>")
		return
	}
	if raw, ok := val.(PostgresV3CellRaw); ok {
		k.shape.writeUint64(uint64(raw.Format))
		k.shape.writeSep()
		if raw.Format == 0 {
			writeShapeString(&k.shape, string(raw.Bytes))
		} else {
			k.shape.writeBytes(raw.Bytes)
		}
		return
	}
	if raw, ok := val.(*PostgresV3CellRaw); ok && raw != nil {
		k.shape.writeUint64(uint64(raw.Format))
		k.shape.writeSep()
		if raw.Format == 0 {
			writeShapeString(&k.shape, string(raw.Bytes))
		} else {
			k.shape.writeBytes(raw.Bytes)
		}
		return
	}
	writeShapeAny(&k.shape, val)
}

func writeExactPGCell(h *overlapHash64, val any) {
	switch raw := val.(type) {
	case PostgresV3CellRaw:
		h.writeUint64(uint64(raw.Format))
		h.writeSep()
		h.writeBytes(raw.Bytes)
	case *PostgresV3CellRaw:
		if raw == nil {
			h.writeString("<NULL>")
			return
		}
		h.writeUint64(uint64(raw.Format))
		h.writeSep()
		h.writeBytes(raw.Bytes)
	default:
		writeExactAny(h, val)
	}
}

// MySQL enum_field_types for temporal parameters (low byte of Parameter.Type).
func isMySQLTemporalFieldType(ft uint16) bool {
	switch ft & 0xff {
	case 7, 10, 11, 12, 14, 17, 18, 19:
		// MYSQL_TYPE_TIMESTAMP(7), DATE(10), TIME(11), DATETIME(12),
		// NEWDATE(14), TIMESTAMP2(17), DATETIME2(18), TIME2(19).
		return true
	}
	return false
}

func writeMySQLParamDual(k *overlapKeyHasher, fieldType uint16, val any) {
	if val == nil {
		k.writeBothString("<NULL>")
		return
	}
	writeExactAny(&k.exact, val)
	if isMySQLTemporalFieldType(fieldType) {
		k.shape.writeString("<TS>")
		return
	}
	writeShapeAny(&k.shape, val)
}

func writeMySQLMessageDual(k *overlapKeyHasher, msg any) {
	switch m := msg.(type) {
	case nil:
		k.writeBothString("nil")
	case *mysql.QueryPacket:
		if m != nil {
			writeStringDual(k, m.Query)
		}
	case mysql.QueryPacket:
		writeStringDual(k, m.Query)
	case *mysql.StmtPreparePacket:
		if m != nil {
			writeStringDual(k, m.Query)
		}
	case mysql.StmtPreparePacket:
		writeStringDual(k, m.Query)
	case *mysql.StmtExecutePacket:
		if m != nil {
			for _, p := range m.Parameters {
				writeMySQLParamDual(k, p.Type, p.Value)
				k.writeBothSep()
			}
		}
	case mysql.StmtExecutePacket:
		for _, p := range m.Parameters {
			writeMySQLParamDual(k, p.Type, p.Value)
			k.writeBothSep()
		}
	case map[string]any:
		// YAML-decoded COM_STMT_EXECUTE carries "parameters" as a slice of
		// {"type": <uint>, "value": <any>}. Check parameter types before values.
		if params, ok := m["parameters"].([]any); ok {
			for _, rawP := range params {
				if pm, ok := rawP.(map[string]any); ok {
					writeMySQLParamDual(k, mysqlFieldTypeFromAny(pm["type"]), pm["value"])
				} else {
					writeAnyDual(k, rawP)
				}
				k.writeBothSep()
			}
			return
		}
		writeMapDualSkipping(k, m, "statement_id", "sequence_id", "connection_id")
	default:
		writeAnyDual(k, msg)
	}
}

func mysqlFieldTypeFromAny(v any) uint16 {
	switch x := v.(type) {
	case int:
		return uint16(x)
	case int64:
		return uint16(x)
	case uint64:
		return uint16(x)
	case uint16:
		return x
	case float64:
		return uint16(x)
	}
	return 0
}

// isVolatileAWSQueryParam reports whether a query or form-urlencoded parameter
// is an AWS/SQS per-request signature or signing timestamp omitted by the
// parser's exact comparison. Non-AWS-prefixed names (signature, timestamp,
// expires) are stripped ONLY when isAWS is true so non-AWS APIs keep them.
func isVolatileAWSQueryParam(name string, isAWS bool) bool {
	switch strings.ToLower(name) {
	case "x-amz-signature", "x-amz-date", "x-amz-credential",
		"x-amz-security-token", "x-amz-signedheaders", "x-amz-algorithm",
		"x-amz-expires":
		return true
	case "signature", "timestamp", "expires":
		return isAWS
	}
	return false
}

func writeHTTPURLDual(k *overlapKeyHasher, rawURL string, isAWS bool) {
	qIdx := strings.IndexByte(rawURL, '?')
	if qIdx < 0 {
		writeStringDual(k, rawURL)
		return
	}
	writeStringDual(k, rawURL[:qIdx])
	k.writeBothByte('?')
	writeCanonicalQueryDual(k, rawURL[qIdx+1:], isAWS)
}

func writeHTTPBodyDual(k *overlapKeyHasher, contentType, body string, isAWS bool) {
	if body == "" {
		return
	}
	if strings.Contains(strings.ToLower(contentType), "application/x-www-form-urlencoded") ||
		(isAWS && strings.Contains(body, "Action=") && (strings.Contains(body, "Signature=") || strings.Contains(body, "Timestamp="))) {
		writeCanonicalQueryDual(k, body, isAWS)
		return
	}
	writeStringDual(k, body)
}

func writeCanonicalQueryDual(k *overlapKeyHasher, rawQuery string, isAWS bool) {
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		writeStringDual(k, rawQuery)
		return
	}
	keys := make([]string, 0, len(vals))
	for qk := range vals {
		if isVolatileAWSQueryParam(qk, isAWS) {
			continue
		}
		keys = append(keys, qk)
	}
	sort.Strings(keys)
	for _, qk := range keys {
		vs := vals[qk]
		for _, v := range vs {
			k.writeBothString(qk)
			k.writeBothByte('=')
			writeStringDual(k, v)
			k.writeBothSep()
		}
	}
}

// writeGenericWirePayloadDual hashes wire payloads carried in GenericRequests
// (Redis RESP, Kafka JSON/binary frames, or generic text/binary) without
// wire-format frame lengths, sequence counters, or connection/correlation IDs.
func writeGenericWirePayloadDual(k *overlapKeyHasher, kind Kind, msg OutputBinary) {
	raw := decodeOutputBinaryBytes(msg)
	if len(raw) == 0 {
		return
	}
	// 1. Redis RESP array frames (*<N>\r\n$<len>\r\n<arg>\r\n...): hash only
	// the decoded argument tokens so RESP $<len> bulk lengths never split a
	// shape group when a dynamic value (e.g. timestamp with/without subseconds)
	// changes length.
	if raw[0] == '*' {
		if cmds := parseRESPCommands(string(raw)); len(cmds) > 0 {
			k.writeBothString("resp:")
			for _, cmd := range cmds {
				k.writeBothUint64(uint64(len(cmd)))
				k.writeBothSep()
				for _, arg := range cmd {
					writeStringDual(k, arg)
					k.writeBothSep()
				}
			}
			return
		}
	}
	// 2. Kafka binary wire frame: [4B length][2B apiKey][2B apiVersion]
	// [4B correlationId][2B clientIdLen][clientId][body...]. Strip frame
	// length, correlationId, and clientId from both exact and shape keys.
	if kind == KAFKA && len(raw) >= 14 {
		frameLen := binary.BigEndian.Uint32(raw[:4])
		if int(frameLen) == len(raw)-4 {
			k.writeBothString("kafkagin:")
			k.writeBothBytes(raw[4:8]) // apiKey + apiVersion
			k.writeBothSep()
			pos := 12 // skip 4B correlationId
			cidLen := int(int16(binary.BigEndian.Uint16(raw[pos : pos+2])))
			pos += 2
			if cidLen > 0 && pos+cidLen <= len(raw) {
				pos += cidLen
			}
			if pos <= len(raw) {
				writeStringDual(k, string(raw[pos:]))
			}
			return
		}
	}
	// 3. JSON-encoded Kafka / structured generic frame: strip wire envelope
	// fields (correlationId, correlation_id, clientId, client_id, frameLength).
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 1 && trimmed[0] == '{' {
		if obj, ok := parseOrderedJSONObject(string(trimmed)); ok {
			k.writeBothString("gjson:")
			writeGenericJSONObjDual(k, obj)
			return
		}
	}
	writeStringDual(k, string(raw))
}

func isGenericWireEnvelopeKey(key string) bool {
	switch key {
	case "correlationId", "correlation_id", "clientId", "client_id", "frameLength", "frame_length":
		return true
	}
	return false
}

func writeGenericJSONObjDual(k *overlapKeyHasher, obj *orderedJSONObj) {
	if obj == nil {
		k.writeBothString("<NULL>")
		return
	}
	k.writeBothByte('{')
	for _, f := range obj.fields {
		if isGenericWireEnvelopeKey(f.key) {
			continue
		}
		k.writeBothString(f.key)
		k.writeBothByte('=')
		writeGenericJSONValDual(k, f.val)
		k.writeBothSep()
	}
	k.writeBothByte('}')
}

func writeGenericJSONValDual(k *overlapKeyHasher, v any) {
	switch x := v.(type) {
	case nil:
		k.writeBothString("<NULL>")
	case bool:
		if x {
			k.writeBothString("true")
		} else {
			k.writeBothString("false")
		}
	case json.Number:
		k.writeBothString(x.String())
	case string:
		writeStringDual(k, x)
	case []any:
		k.writeBothByte('[')
		for _, elem := range x {
			writeGenericJSONValDual(k, elem)
			k.writeBothSep()
		}
		k.writeBothByte(']')
	case *orderedJSONObj:
		writeGenericJSONObjDual(k, x)
	default:
		writeAnyDual(k, v)
	}
}

// writeMongoMessageDual hashes MongoDB OP_MSG / OP_QUERY requests while
// stripping per-session / per-connection driver envelope fields (lsid,
// $clusterTime, $readPreference, $client, maxTimeMS, txnNumber,
// readConcern.afterClusterTime) so identical overlapping MongoDB commands sent
// over different driver sessions share one exact+shape group instead of
// fragmenting by session ID.
func writeMongoMessageDual(k *overlapKeyHasher, msg any) {
	switch m := msg.(type) {
	case nil:
		k.writeBothString("nil")
	case *MongoOpMessage:
		if m == nil {
			k.writeBothString("nil")
			return
		}
		writeMongoSectionsDual(k, m.Sections)
	case MongoOpMessage:
		writeMongoSectionsDual(k, m.Sections)
	case *MongoOpQuery:
		if m == nil {
			k.writeBothString("nil")
			return
		}
		writeMongoOpQueryDual(k, *m)
	case MongoOpQuery:
		writeMongoOpQueryDual(k, m)
	case map[string]any:
		if rawSecs, ok := m["sections"].([]any); ok {
			secs := make([]string, 0, len(rawSecs))
			for _, rs := range rawSecs {
				if s, ok := rs.(string); ok {
					secs = append(secs, s)
				}
			}
			writeMongoSectionsDual(k, secs)
			return
		}
		writeAnyDual(k, m)
	default:
		writeAnyDual(k, msg)
	}
}

func writeMongoOpQueryDual(k *overlapKeyHasher, q MongoOpQuery) {
	k.writeBothString("opquery:")
	k.writeBothString(q.FullCollectionName)
	k.writeBothSep()
	k.writeBothUint64(uint64(q.NumberToSkip))
	k.writeBothSep()
	k.writeBothUint64(uint64(q.NumberToReturn))
	k.writeBothSep()
	if obj, ok := parseOrderedJSONObject(q.Query); ok {
		writeMongoTopDocDual(k, obj)
	} else {
		writeStringDual(k, q.Query)
	}
	k.writeBothSep()
	if q.ReturnFieldsSelector != "" {
		if obj, ok := parseOrderedJSONObject(q.ReturnFieldsSelector); ok {
			writeMongoOrderedObjDual(k, obj)
		} else {
			writeStringDual(k, q.ReturnFieldsSelector)
		}
	}
}

func writeMongoSectionsDual(k *overlapKeyHasher, sections []string) {
	k.writeBothString("opmsg:")
	for _, sec := range sections {
		if raw, ok := extractMongoOpMsgSingleJSON(sec); ok {
			if obj, ok := parseOrderedJSONObject(raw); ok {
				k.writeBothString("S:")
				writeMongoTopDocDual(k, obj)
				k.writeBothSep()
				continue
			}
		}
		if id, docsRaw, ok := extractMongoOpMsgSequence(sec); ok {
			k.writeBothString("Q:")
			k.writeBothString(id)
			k.writeBothSep()
			dec := json.NewDecoder(strings.NewReader(docsRaw))
			dec.UseNumber()
			if val, err := decodeOrderedJSON(dec); err == nil {
				writeMongoOrderedValDual(k, val)
				k.writeBothSep()
				continue
			}
		}
		writeStringDual(k, sec)
		k.writeBothSep()
	}
}

func extractMongoOpMsgSequence(section string) (identifier, arrayJSON string, ok bool) {
	s := strings.TrimSpace(section)
	var rest string
	switch {
	case strings.HasPrefix(s, "{ SectionSequence identifier:"):
		rest = s[len("{ SectionSequence identifier:"):]
	case strings.HasPrefix(s, "{ SectionSingle identifier:"):
		rest = s[len("{ SectionSingle identifier:"):]
	default:
		return "", "", false
	}
	msgsIdx := strings.Index(rest, ", msgs:")
	if msgsIdx < 0 {
		return "", "", false
	}
	id := strings.TrimSpace(rest[:msgsIdx])
	after := strings.TrimSpace(rest[msgsIdx+len(", msgs:"):])
	start := strings.IndexByte(after, '[')
	end := strings.LastIndexByte(after, ']')
	if start < 0 || end <= start {
		return "", "", false
	}
	return id, after[start : end+1], true
}

func isMongoOverlapEnvelopeKey(key string) bool {
	if _, volatile := mongoVolatileMetaKeys[key]; volatile {
		return true
	}
	switch key {
	case "txnNumber", "recoveryToken", "signature":
		return true
	}
	return false
}

func writeMongoTopDocDual(k *overlapKeyHasher, doc *orderedJSONObj) {
	if doc == nil || len(doc.fields) == 0 {
		k.writeBothString("{}")
		return
	}
	filtered := make([]orderedJSONField, 0, len(doc.fields))
	for _, f := range doc.fields {
		if isMongoOverlapEnvelopeKey(f.key) {
			continue
		}
		if f.key == "readConcern" {
			cleaned, keep := stripReadConcernAfterClusterTime(f.val)
			if !keep {
				continue
			}
			f.val = cleaned
		}
		filtered = append(filtered, f)
	}
	if len(filtered) > 1 {
		// Sort top-level command keys canonically while keeping the primary
		// command field first when it is a non-$-prefixed field.
		start := 0
		if !strings.HasPrefix(filtered[0].key, "$") {
			start = 1
		}
		rest := filtered[start:]
		sort.Slice(rest, func(i, j int) bool { return rest[i].key < rest[j].key })
	}
	k.writeBothByte('{')
	for _, f := range filtered {
		k.writeBothString(f.key)
		k.writeBothByte('=')
		writeMongoOrderedValDual(k, f.val)
		k.writeBothSep()
	}
	k.writeBothByte('}')
}

func writeMongoOrderedObjDual(k *overlapKeyHasher, obj *orderedJSONObj) {
	if obj == nil {
		k.writeBothString("<NULL>")
		return
	}
	// Check Extended JSON typed values for shapeHash (recorded BSON types):
	// {"$date": ...} -> <TS>, {"$oid": ...} -> <OID>,
	// {"$binary": {..., "subType": "04"}} -> <UUID>.
	// exactHash ALWAYS hashes every field verbatim.
	if len(obj.fields) == 1 {
		switch obj.fields[0].key {
		case "$date":
			k.shape.writeString("<TS>")
			writeMongoOrderedObjExact(&k.exact, obj)
			return
		case "$oid":
			k.shape.writeString("<OID>")
			writeMongoOrderedObjExact(&k.exact, obj)
			return
		case "$binary":
			if binObj, ok := obj.fields[0].val.(*orderedJSONObj); ok && isMongoUUIDBinary(binObj) {
				k.shape.writeString("<UUID>")
				writeMongoOrderedObjExact(&k.exact, obj)
				return
			}
		}
	}
	k.writeBothByte('{')
	for _, f := range obj.fields {
		k.writeBothString(f.key)
		k.writeBothByte('=')
		writeMongoOrderedValDual(k, f.val)
		k.writeBothSep()
	}
	k.writeBothByte('}')
}

func isMongoUUIDBinary(binObj *orderedJSONObj) bool {
	for _, f := range binObj.fields {
		if f.key == "subType" {
			if s, ok := f.val.(string); ok && (s == "04" || s == "4" || s == "03" || s == "3") {
				return true
			}
		}
	}
	return false
}

func writeMongoOrderedObjExact(h *overlapHash64, obj *orderedJSONObj) {
	h.writeByte('{')
	for _, f := range obj.fields {
		h.writeString(f.key)
		h.writeByte('=')
		writeMongoOrderedValExact(h, f.val)
		h.writeSep()
	}
	h.writeByte('}')
}

func writeMongoOrderedValDual(k *overlapKeyHasher, v any) {
	switch x := v.(type) {
	case nil:
		k.writeBothString("<NULL>")
	case bool:
		if x {
			k.writeBothString("true")
		} else {
			k.writeBothString("false")
		}
	case json.Number:
		k.writeBothString(x.String())
	case string:
		writeStringDual(k, x)
	case []any:
		k.writeBothByte('[')
		for _, elem := range x {
			writeMongoOrderedValDual(k, elem)
			k.writeBothSep()
		}
		k.writeBothByte(']')
	case *orderedJSONObj:
		writeMongoOrderedObjDual(k, x)
	default:
		writeAnyDual(k, v)
	}
}

func writeMongoOrderedValExact(h *overlapHash64, v any) {
	switch x := v.(type) {
	case nil:
		h.writeString("<NULL>")
	case bool:
		if x {
			h.writeString("true")
		} else {
			h.writeString("false")
		}
	case json.Number:
		h.writeString(x.String())
	case string:
		h.writeByte('s')
		h.writeUint64(uint64(len(x)))
		h.writeString(x)
	case []any:
		h.writeByte('[')
		for _, elem := range x {
			writeMongoOrderedValExact(h, elem)
			h.writeSep()
		}
		h.writeByte(']')
	case *orderedJSONObj:
		writeMongoOrderedObjExact(h, x)
	default:
		writeExactAny(h, v)
	}
}

func writeMapDualSkipping(k *overlapKeyHasher, m map[string]any, skip ...string) {
	keys := make([]string, 0, len(m))
	for mk := range m {
		if overlapContainsStr(skip, mk) {
			continue
		}
		keys = append(keys, mk)
	}
	sort.Strings(keys)
	for _, mk := range keys {
		k.writeBothString(mk)
		k.writeBothByte('=')
		writeAnyDual(k, m[mk])
		k.writeBothSep()
	}
}

func overlapContainsStr(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func writeStringDual(k *overlapKeyHasher, s string) {
	writeShapeString(&k.shape, s)
	k.exact.writeString(s)
}

func writeAnyDual(k *overlapKeyHasher, v any) {
	writeShapeAny(&k.shape, v)
	writeExactAny(&k.exact, v)
}

func writeExactAny(h *overlapHash64, v any) {
	switch x := v.(type) {
	case nil:
		h.writeString("<NULL>")
	case bool:
		if x {
			h.writeString("true")
		} else {
			h.writeString("false")
		}
	case int:
		h.writeByte('i')
		h.writeUint64(uint64(int64(x)))
	case int8:
		h.writeByte('i')
		h.writeUint64(uint64(int64(x)))
	case int16:
		h.writeByte('i')
		h.writeUint64(uint64(int64(x)))
	case int32:
		h.writeByte('i')
		h.writeUint64(uint64(int64(x)))
	case int64:
		h.writeByte('i')
		h.writeUint64(uint64(x))
	case uint:
		h.writeByte('u')
		h.writeUint64(uint64(x))
	case uint16:
		h.writeByte('u')
		h.writeUint64(uint64(x))
	case uint32:
		h.writeByte('u')
		h.writeUint64(uint64(x))
	case uint64:
		h.writeByte('u')
		h.writeUint64(x)
	case float32:
		h.writeString(strconv.FormatFloat(float64(x), 'g', -1, 32))
	case float64:
		h.writeString(strconv.FormatFloat(x, 'g', -1, 64))
	case time.Time:
		h.writeByte('t')
		h.writeUint64(uint64(x.UnixNano()))
	case *time.Time:
		if x == nil {
			h.writeString("<NULL>")
		} else {
			h.writeByte('t')
			h.writeUint64(uint64(x.UnixNano()))
		}
	case []byte:
		h.writeByte('b')
		h.writeUint64(uint64(len(x)))
		h.writeBytes(x)
	case string:
		h.writeByte('s')
		h.writeUint64(uint64(len(x)))
		h.writeString(x)
	case []any:
		h.writeByte('[')
		for _, elem := range x {
			writeExactAny(h, elem)
			h.writeSep()
		}
		h.writeByte(']')
	case map[string]any:
		h.writeByte('{')
		keys := make([]string, 0, len(x))
		for mk := range x {
			keys = append(keys, mk)
		}
		sort.Strings(keys)
		for _, mk := range keys {
			h.writeString(mk)
			h.writeByte('=')
			writeExactAny(h, x[mk])
			h.writeSep()
		}
		h.writeByte('}')
	default:
		h.writeString(fmt.Sprint(x))
	}
}

func writeShapeAny(h *overlapHash64, v any) {
	switch x := v.(type) {
	case nil:
		h.writeString("<NULL>")
	case bool:
		if x {
			h.writeString("true")
		} else {
			h.writeString("false")
		}
	case int:
		h.writeByte('i')
		h.writeUint64(uint64(int64(x)))
	case int8:
		h.writeByte('i')
		h.writeUint64(uint64(int64(x)))
	case int16:
		h.writeByte('i')
		h.writeUint64(uint64(int64(x)))
	case int32:
		h.writeByte('i')
		h.writeUint64(uint64(int64(x)))
	case int64:
		h.writeByte('i')
		h.writeUint64(uint64(x))
	case uint:
		h.writeByte('u')
		h.writeUint64(uint64(x))
	case uint16:
		h.writeByte('u')
		h.writeUint64(uint64(x))
	case uint32:
		h.writeByte('u')
		h.writeUint64(uint64(x))
	case uint64:
		h.writeByte('u')
		h.writeUint64(x)
	case float32:
		h.writeString(strconv.FormatFloat(float64(x), 'g', -1, 32))
	case float64:
		h.writeString(strconv.FormatFloat(x, 'g', -1, 64))
	case time.Time:
		h.writeString("<TS>")
	case *time.Time:
		if x == nil {
			h.writeString("<NULL>")
		} else {
			h.writeString("<TS>")
		}
	case []byte:
		// Never treat arbitrary 16-byte slices as UUID; hash raw bytes verbatim.
		h.writeByte('b')
		h.writeUint64(uint64(len(x)))
		h.writeBytes(x)
	case string:
		writeShapeString(h, x)
	case []any:
		h.writeByte('[')
		for _, elem := range x {
			writeShapeAny(h, elem)
			h.writeSep()
		}
		h.writeByte(']')
	case map[string]any:
		h.writeByte('{')
		keys := make([]string, 0, len(x))
		for mk := range x {
			keys = append(keys, mk)
		}
		sort.Strings(keys)
		for _, mk := range keys {
			h.writeString(mk)
			h.writeByte('=')
			writeShapeAny(h, x[mk])
			h.writeSep()
		}
		h.writeByte('}')
	default:
		writeShapeString(h, fmt.Sprint(x))
	}
}

// writeShapeString replaces ONLY canonical RFC-4122 UUIDs (8-4-4-4-12 hex) and
// ISO-8601 datetimes (YYYY-MM-DD[T ]HH:MM:SS...). Every other token — including
// 16-byte strings, hex strings, or keys like "shop-item-q000001q" — is hashed
// verbatim (never guessed from byte length or word appearance).
func writeShapeString(h *overlapHash64, s string) {
	n := len(s)
	for i := 0; i < n; {
		if i+36 <= n && (i == 0 || !isShapeTokenChar(s[i-1])) && isCanonicalUUIDStr(s[i:i+36]) && (i+36 == n || !isShapeTokenChar(s[i+36])) {
			h.writeString("<UUID>")
			i += 36
			continue
		}
		if i+19 <= n && (i == 0 || !isShapeTokenChar(s[i-1])) {
			if end := scanShapeISODateTime(s, i); end > i && (end == n || !isShapeTokenChar(s[end])) {
				h.writeString("<TS>")
				i = end
				continue
			}
		}
		h.writeByte(s[i])
		i++
	}
}

func isShapeTokenChar(c byte) bool {
	return (c >= '0' && c <= '9') ||
		(c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z') ||
		c == '-' || c == '_'
}

func isShapeHexByte(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func isShapeDigitByte(c byte) bool { return c >= '0' && c <= '9' }

func isCanonicalUUIDStr(s string) bool {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return false
	}
	for i := 0; i < 36; i++ {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		if !isShapeHexByte(s[i]) {
			return false
		}
	}
	return true
}

func scanShapeISODateTime(s string, i int) int {
	n := len(s)
	if i+19 > n {
		return i
	}
	if !isShapeDigitByte(s[i]) || !isShapeDigitByte(s[i+1]) || !isShapeDigitByte(s[i+2]) || !isShapeDigitByte(s[i+3]) ||
		s[i+4] != '-' || !isShapeDigitByte(s[i+5]) || !isShapeDigitByte(s[i+6]) ||
		s[i+7] != '-' || !isShapeDigitByte(s[i+8]) || !isShapeDigitByte(s[i+9]) ||
		(s[i+10] != 'T' && s[i+10] != 't' && s[i+10] != ' ') ||
		!isShapeDigitByte(s[i+11]) || !isShapeDigitByte(s[i+12]) || s[i+13] != ':' ||
		!isShapeDigitByte(s[i+14]) || !isShapeDigitByte(s[i+15]) || s[i+16] != ':' ||
		!isShapeDigitByte(s[i+17]) || !isShapeDigitByte(s[i+18]) {
		return i
	}
	end := i + 19
	if end < n && s[end] == '.' {
		j := end + 1
		for j < n && isShapeDigitByte(s[j]) {
			j++
		}
		if j > end+1 {
			end = j
		}
	}
	if end < n && (s[end] == 'Z' || s[end] == 'z') {
		end++
	} else if end+5 <= n && (s[end] == '+' || s[end] == '-') && isShapeDigitByte(s[end+1]) && isShapeDigitByte(s[end+2]) {
		if end+6 <= n && s[end+3] == ':' && isShapeDigitByte(s[end+4]) && isShapeDigitByte(s[end+5]) {
			end += 6
		} else if isShapeDigitByte(s[end+3]) && isShapeDigitByte(s[end+4]) {
			end += 5
		}
	}
	return end
}
