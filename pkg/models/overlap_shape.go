package models

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/protocolbuffers/protoscope"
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
// file indexer computes compact overlap keys (24 bytes total: 8-byte shape,
// 8-byte exact, and 8-byte coarse template hashes) ONLY for recordings whose recorded timestamp lies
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

// OverlapKeys returns the compact overlap identity for m: an 8-byte structural
// shape hash (shapeHash), an 8-byte exact-request hash (exactHash), and the
// read-only classification (isRead). When m's payload was left on disk
// (LeavePayloadOnDiskForOverlap), it returns the precomputed hashes without
// re-reading the mock file. When m is held full in memory, it runs the exact
// same computeOverlapKeysFull function so full and slim entries always produce
// identical keys.
func (m *Mock) OverlapKeys() (shapeHash uint64, exactHash uint64, isRead bool, ok bool) {
	sh, ex, _, rd, ok := m.OverlapKeysWithCoarse()
	return sh, ex, rd, ok
}

// OverlapKeysWithCoarse returns the full 24-byte compact overlap identity for m:
//   - shapeHash: structural shape (normalizing UUIDs, ISO/epoch timestamps, BSON $oid)
//   - exactHash: verbatim request values (always wins before shape)
//   - coarseHash: value-free structural template (SQL statement, HTTP method+host+path,
//     Mongo $db+cmd+collection, gRPC :path, Redis command, Kafka apiKey+topic) used
//     strictly as a fallback grouping key when shapeHash is unique (e.g. duration_ms,
//     nanoid/ULID, or random inline values) so the overlap sweep-line plan and
//     component fallback still order candidates without changing the parser's
//     value judge.
func (m *Mock) OverlapKeysWithCoarse() (shapeHash uint64, exactHash uint64, coarseHash uint64, isRead bool, ok bool) {
	sh, ex, co, rd, _, ok := m.OverlapKeysWithClass()
	return sh, ex, co, rd, ok
}

// OverlapKeysWithClass returns the 24-byte compact overlap identity together
// with the read-only flag and OutsideCallClass (including OutsideCallCursor and
// OutsideCallWrite) computed once while the payload is in memory.
func (m *Mock) OverlapKeysWithClass() (shapeHash uint64, exactHash uint64, coarseHash uint64, isRead bool, cls OutsideCallClass, ok bool) {
	if m == nil {
		return 0, 0, 0, false, OutsideCallUnknown, false
	}
	if m.onDisk != nil {
		if ov := m.onDisk.overlap; ov != nil {
			return ov.shape, ov.exact, ov.coarse, ov.isRead, ov.class, true
		}
		return 0, 0, 0, false, OutsideCallUnknown, false
	}
	return computeOverlapKeysFull(m)
}

// OverlapInboundKeyHash hashes query and body for inbound exactRoute keys with
// zero placeholders (no <UUID> and no <TS>), because exactRoute compares
// recorded inbound requests against each other rather than against live replay.
// Only pure spelling rules normalize: query parameter order, JSON object key
// order, and canonical UUID spellings (hyphenated, braced, or 32-hex -> 32
// lowercase hex digits).
func OverlapInboundKeyHash(rawQuery, body string) uint64 {
	h := newOverlapHash64(14695981039346656037)
	writeExactInboundQuery(&h, rawQuery)
	h.writeByte('\x1f')
	writeExactInboundBody(&h, body)
	return h.h
}

// OverlapInboundGRPCKeyHash hashes a gRPC inbound protoscope body by decoding
// to raw wire fields with zero placeholders (no <UUID> and no <TS>) so plain
// text and protoscope-guessed nested-message renderings of the same UUID
// produce the same exactRoute while distinct UUIDs and timestamps stay separate.
func OverlapInboundGRPCKeyHash(decodedData string) uint64 {
	h := newOverlapHash64(14695981039346656037)
	writeExactInboundProtoscope(&h, decodedData)
	return h.h
}

// --- Zero-allocation triple 64-bit overlap key hasher (24 bytes total) ---
//
// Computes three 64-bit hashes in one pass over m's request payload:
//   - shape: replaces ONLY recorded app-made types (Postgres UUID/temporal
//     ParamOIDs, MySQL temporal Parameter.Type, Go time.Time), BSON $oid, and
//     explicit canonical UUID / ISO-8601 / near-recording Unix epoch formats --
//     NEVER by byte length or word heuristics (e.g. shop-item-q000001q stays
//     literal).
//   - exact: hashes EVERY request value verbatim (no UUID or timestamp
//     normalization), skipping only transport/session identifiers such as
//     MySQL statement_id/sequence_id/connection_id and non-key HTTP headers.
//   - coarse: value-free structural template (SQL statement, HTTP method+host+path,
//     Mongo $db+cmd+collection, gRPC :path, Redis command, Kafka apiKey+topic)
//     used strictly as a fallback when shape is unique.

type overlapHash64 struct {
	h          uint64
	refUnixSec int64
}

func newOverlapHash64(seed uint64) overlapHash64 {
	return overlapHash64{h: seed}
}

const overlapEpochWindowSec int64 = 86400 // +/-24 hours around recording timestamp

func (s *overlapHash64) isNearRecordingEpochInt64(v int64) bool {
	ref := s.refUnixSec
	if ref < 946684800 || v <= 0 { // require >= 2000-01-01 UTC
		return false
	}
	// Seconds (10 digits).
	if v >= ref-overlapEpochWindowSec && v <= ref+overlapEpochWindowSec {
		return true
	}
	// Milliseconds (13 digits).
	const maxSecMs = (math.MaxInt64 / 1000) - overlapEpochWindowSec
	if ref <= maxSecMs {
		lo := (ref - overlapEpochWindowSec) * 1000
		hi := (ref + overlapEpochWindowSec) * 1000
		if v >= lo && v <= hi {
			return true
		}
	}
	// Microseconds (16 digits).
	const maxSecUs = (math.MaxInt64 / 1000000) - overlapEpochWindowSec
	if ref <= maxSecUs {
		lo := (ref - overlapEpochWindowSec) * 1000000
		hi := (ref + overlapEpochWindowSec) * 1000000
		if v >= lo && v <= hi {
			return true
		}
	}
	// Nanoseconds (19 digits).
	const maxSecNs = (math.MaxInt64 / 1000000000) - overlapEpochWindowSec
	if ref <= maxSecNs {
		lo := (ref - overlapEpochWindowSec) * 1000000000
		hi := (ref + overlapEpochWindowSec) * 1000000000
		if v >= lo && v <= hi {
			return true
		}
	}
	return false
}

func (s *overlapHash64) isNearRecordingEpochDigits(digits string) bool {
	if s.refUnixSec < 946684800 {
		return false
	}
	switch len(digits) {
	case 10, 13, 16, 19:
	default:
		return false
	}
	v, err := strconv.ParseInt(digits, 10, 64)
	if err != nil {
		return false
	}
	return s.isNearRecordingEpochInt64(v)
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

func (s *overlapHash64) writeLowerASCII(str string) {
	for i := 0; i < len(str); i++ {
		c := str[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		s.writeByte(c)
	}
}

func containsFoldASCII(s, lowerNeedle string) bool {
	nl := len(lowerNeedle)
	if nl == 0 || len(s) < nl {
		return false
	}
	first := lowerNeedle[0]
	limit := len(s) - nl
	for i := 0; i <= limit; i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != first {
			continue
		}
		match := true
		for j := 1; j < nl; j++ {
			cj := s[i+j]
			if cj >= 'A' && cj <= 'Z' {
				cj += 'a' - 'A'
			}
			if cj != lowerNeedle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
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
	shape  overlapHash64
	exact  overlapHash64
	coarse overlapHash64
}

func newOverlapKeyHasherFor(mk *Mock) overlapKeyHasher {
	k := overlapKeyHasher{
		shape:  newOverlapHash64(14695981039346656037),
		exact:  newOverlapHash64(14695981039346656037 ^ 0x9e3779b97f4a7c15),
		coarse: newOverlapHash64(14695981039346656037 ^ 0x517cc1b727220a95),
	}
	if mk != nil {
		refTime := mk.Spec.ReqTimestampMock
		if refTime.IsZero() {
			refTime = mk.Spec.ResTimestampMock
		}
		if refTime.Year() >= 2000 {
			k.shape.refUnixSec = refTime.Unix()
			k.coarse.refUnixSec = refTime.Unix()
		}
	}
	return k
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

func computeOverlapKeysFull(mk *Mock) (uint64, uint64, uint64, bool, OutsideCallClass, bool) {
	if mk == nil {
		return 0, 0, 0, false, OutsideCallUnknown, false
	}
	k := newOverlapKeyHasherFor(mk)
	k.writeBothString(string(mk.Kind))
	k.writeBothSep()
	k.coarse.writeString(string(mk.Kind))
	k.coarse.writeSep()

	matched := false
	switch {
	case mk.Spec.PostgresV3 != nil:
		pg := mk.Spec.PostgresV3
		k.writeBothString("pgv3:")
		k.writeBothString(pg.Type)
		k.writeBothSep()
		k.coarse.writeString("pgv3:")
		k.coarse.writeString(pg.Type)
		k.coarse.writeSep()
		if pg.Query != nil {
			q := pg.Query
			if q.SQLNormalized != "" {
				k.writeBothString(q.SQLNormalized)
				k.coarse.writeString(q.SQLNormalized)
			} else {
				k.writeBothString(q.SQLAstHash)
				k.coarse.writeString(q.SQLAstHash)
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
		k.coarse.writeString("http:")
		k.coarse.writeString(string(req.Method))
		k.coarse.writeSep()
		var hdrHost, hdrRange, hdrAmz, hdrContentRange, hdrContentType string
		isAWS := containsFoldASCII(req.URL, "amazonaws.com") ||
			containsFoldASCII(req.URL, "x-amz-")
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
			k.shape.writeLowerASCII(hdrHost)
			k.exact.writeLowerASCII(hdrHost)
			k.writeBothSep()
			k.coarse.writeString("host=")
			k.coarse.writeLowerASCII(hdrHost)
			k.coarse.writeSep()
		}
		writeHTTPURLDual(&k, req.URL, isAWS)
		writeHTTPCoarsePath(&k.coarse, req.URL)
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
			k.coarse.writeString("x-amz-target=")
			writeShapeString(&k.coarse, hdrAmz)
			k.coarse.writeSep()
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
		k.coarse.writeString("http2:")
		k.coarse.writeString(string(req.Method))
		k.coarse.writeSep()
		writeStringDual(&k, req.Authority)
		writeShapeString(&k.coarse, req.Authority)
		k.writeBothSep()
		k.coarse.writeSep()
		var hdrRange, hdrAmz, hdrContentRange, hdrContentType string
		isAWS := containsFoldASCII(req.Authority, "amazonaws.com") ||
			containsFoldASCII(req.URL, "amazonaws.com") ||
			containsFoldASCII(req.URL, "x-amz-")
		for hk, hv := range req.Headers {
			switch {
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
		writeHTTPURLDual(&k, req.URL, isAWS)
		writeHTTPCoarsePath(&k.coarse, req.URL)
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
			k.coarse.writeString("x-amz-target=")
			writeShapeString(&k.coarse, hdrAmz)
			k.coarse.writeSep()
		}
		if hdrContentRange != "" {
			k.writeBothString("content-range=")
			writeStringDual(&k, hdrContentRange)
			k.writeBothSep()
		}
		writeHTTPBodyDual(&k, hdrContentType, req.Body, isAWS)
		matched = true

	case len(mk.Spec.MySQLRequests) > 0:
		k.writeBothString("mysql:")
		k.coarse.writeString("mysql:")
		for _, req := range mk.Spec.MySQLRequests {
			if req.Header != nil {
				k.writeBothString(req.Header.Type)
				k.coarse.writeString(req.Header.Type)
			}
			k.writeBothSep()
			k.coarse.writeSep()
			if q := req.Meta["query"]; q != "" {
				writeStringDual(&k, q)
				writeSQLCoarseTemplate(&k.coarse, q)
			} else if q := extractMySQLQueryText(req.Message); q != "" {
				writeSQLCoarseTemplate(&k.coarse, q)
			}
			k.writeBothSep()
			k.coarse.writeSep()
			writeMySQLMessageDual(&k, req.Message)
			k.writeBothSep()
		}
		matched = true

	case len(mk.Spec.PostgresRequestsV2) > 0:
		k.writeBothString("pgv2:")
		k.coarse.writeString("pgv2:")
		for _, req := range mk.Spec.PostgresRequestsV2 {
			for _, pkt := range req.Packets {
				if pkt.Header != nil {
					k.writeBothString(pkt.Header.Type)
					k.coarse.writeString(pkt.Header.Type)
				}
				k.writeBothSep()
				k.coarse.writeSep()
				writeAnyDual(&k, pkt.Message)
				k.writeBothSep()
			}
		}
		matched = true

	case len(mk.Spec.MongoRequests) > 0:
		k.writeBothString("mongo:")
		k.coarse.writeString("mongo:")
		for _, req := range mk.Spec.MongoRequests {
			if req.Header != nil {
				k.writeBothUint64(uint64(req.Header.Opcode))
				k.coarse.writeUint64(uint64(req.Header.Opcode))
			}
			k.writeBothSep()
			k.coarse.writeSep()
			writeMongoMessageDual(&k, req.Message)
			writeMongoCoarse(&k.coarse, req.Message)
			k.writeBothSep()
			k.coarse.writeSep()
		}
		matched = true

	case mk.Spec.GRPCReq != nil:
		k.writeBothString("grpc:")
		k.coarse.writeString("grpc:")
		if p := mk.Spec.GRPCReq.Headers.PseudoHeaders[":path"]; p != "" {
			writeStringDual(&k, p)
			writeShapeString(&k.coarse, p)
		}
		k.writeBothSep()
		k.exact.writeString(mk.Spec.GRPCReq.Body.DecodedData)
		writeShapeProtoscope(&k.shape, mk.Spec.GRPCReq.Body.DecodedData)
		matched = true

	case len(mk.Spec.GenericRequests) > 0:
		k.writeBothString("generic:")
		k.coarse.writeString("generic:")
		for _, req := range mk.Spec.GenericRequests {
			for _, msg := range req.Message {
				writeGenericWirePayloadDual(&k, mk.Kind, msg)
				k.writeBothSep()
			}
		}
		matched = true
	}

	if !matched {
		return 0, 0, 0, false, OutsideCallUnknown, false
	}
	cls := ClassifyOutsideCall(mk)
	if cls == OutsideCallUnknown && isOverlapWriteShape(mk) {
		cls = OutsideCallWrite
	}
	if cls != OutsideCallWrite && !IsMessageDelivery(mk) && isOverlapPostgresPortalPage(mk) {
		cls = OutsideCallCursor
	}
	isRead := cls == OutsideCallRead || (cls == OutsideCallUnknown && isOverlapReadShape(mk))
	return k.shape.h, k.exact.h, k.coarse.h, isRead, cls, true
}

// isOverlapPostgresPortalPage reports whether mk is a multi-row PostgreSQL
// PORTAL_SUSPENDED page (2+ rows) for overlap candidate ordering only.
// Single-row PORTAL_SUSPENDED responses (e.g. asyncpg fetchrow/fetchval) and
// writes (e.g. INSERT ... RETURNING) are never treated as cursor pages, and
// outside-of-test store ordering is left unchanged.
func isOverlapPostgresPortalPage(mk *Mock) bool {
	if mk == nil || mk.Kind != PostgresV3 || mk.Spec.PostgresV3 == nil ||
		mk.Spec.PostgresV3.Type != PostgresV3TypeQuery || mk.Spec.PostgresV3.Query == nil {
		return false
	}
	resp := mk.Spec.PostgresV3.Query.Response
	if resp == nil || len(resp.Rows) < 2 {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(resp.CommandComplete), "PORTAL_SUSPENDED")
}

// isOverlapWriteShape recognizes mutating calls among OutsideCallUnknown mocks
// strictly for overlap candidate ordering (Redis mutating RESP commands and
// MySQL prepared write statements). Never classifies HTTP POST polls,
// SELECT ... FOR UPDATE, read-only WITH queries, or sequence nextval calls.
func isOverlapWriteShape(mk *Mock) bool {
	if mk == nil {
		return false
	}
	if len(mk.Spec.MySQLRequests) > 0 {
		for _, req := range mk.Spec.MySQLRequests {
			q := strings.TrimSpace(req.Meta["query"])
			if q == "" {
				q = strings.TrimSpace(extractMySQLQueryText(req.Message))
			}
			if classifySQLOutside(q) == OutsideCallWrite {
				return true
			}
		}
		return false
	}
	if len(mk.Spec.GenericRequests) > 0 {
		for _, req := range mk.Spec.GenericRequests {
			for _, msg := range req.Message {
				raw := decodeOutputBinaryBytes(msg)
				if len(raw) == 0 || raw[0] != '*' || len(raw) > 1<<20 {
					return false
				}
				cmds := parseRESPCommands(string(raw))
				for _, cmd := range cmds {
					if len(cmd) > 0 && isOverlapWriteRESPCommand(cmd[0]) {
						return true
					}
				}
			}
		}
	}
	return false
}

func isOverlapWriteRESPCommand(cmd string) bool {
	switch strings.ToUpper(strings.TrimSpace(cmd)) {
	case "SET", "SETEX", "PSETEX", "SETNX", "MSET", "MSETNX", "DEL", "UNLINK",
		"INCR", "INCRBY", "INCRBYFLOAT", "DECR", "DECRBY", "APPEND", "GETSET", "GETDEL", "SETRANGE",
		"HSET", "HMSET", "HSETNX", "HDEL", "HINCRBY", "HINCRBYFLOAT",
		"LPUSH", "LPUSHX", "RPUSH", "RPUSHX", "LPOP", "RPOP", "RPOPLPUSH", "LMOVE", "LSET", "LREM", "LTRIM", "LINSERT",
		"SADD", "SREM", "SPOP", "SMOVE",
		"ZADD", "ZREM", "ZINCRBY", "ZPOPMIN", "ZPOPMAX", "ZREMRANGEBYRANK", "ZREMRANGEBYSCORE",
		"EXPIRE", "PEXPIRE", "EXPIREAT", "PEXPIREAT", "PERSIST", "RENAME", "RENAMENX",
		"XADD", "XDEL", "XACK", "XTRIM", "PUBLISH",
		"SETBIT", "PFADD", "PFMERGE",
		"JSON.SET", "JSON.DEL", "JSON.NUMINCRBY", "JSON.ARRAPPEND":
		return true
	default:
		return false
	}
}

// isOverlapReadShape recognizes read-only calls among OutsideCallUnknown mocks
// strictly for overlap candidate ordering (MySQL prepared SELECT via
// isReadOnlySQLSelect and read-named gRPC RPCs excluding mutating verbs).
// Never overrides OutsideCallWrite/Cursor/Delivery or affects parser judges.
func isOverlapReadShape(mk *Mock) bool {
	if mk == nil {
		return false
	}
	if mk.Spec.PostgresV3 != nil && mk.Spec.PostgresV3.Query != nil {
		return isReadOnlySQLSelect(mk.Spec.PostgresV3.Query.SQLNormalized)
	}
	if len(mk.Spec.MySQLRequests) > 0 {
		for _, req := range mk.Spec.MySQLRequests {
			q := strings.TrimSpace(req.Meta["query"])
			if q == "" {
				q = strings.TrimSpace(extractMySQLQueryText(req.Message))
			}
			if !isReadOnlySQLSelect(q) {
				return false
			}
		}
		return true
	}
	if mk.Spec.GRPCReq != nil {
		p := mk.Spec.GRPCReq.Headers.PseudoHeaders[":path"]
		if idx := strings.LastIndexByte(p, '/'); idx >= 0 && idx+1 < len(p) {
			m := strings.ToLower(p[idx+1:])
			for _, bad := range []string{"checkout", "delete", "update", "create", "write", "remove", "insert", "mutate", "put", "set", "commit"} {
				if strings.Contains(m, bad) {
					return false
				}
			}
			for _, prefix := range []string{"get", "list", "find", "read", "fetch", "search", "query", "describe", "check", "lookup"} {
				if strings.HasPrefix(m, prefix) {
					return true
				}
			}
		}
	}
	if len(mk.Spec.GenericRequests) > 0 {
		sawCmd := false
		for _, req := range mk.Spec.GenericRequests {
			for _, msg := range req.Message {
				raw := decodeOutputBinaryBytes(msg)
				if len(raw) == 0 || raw[0] != '*' || len(raw) > 1<<20 {
					return false
				}
				cmds := parseRESPCommands(string(raw))
				if len(cmds) == 0 {
					return false
				}
				for _, cmd := range cmds {
					if len(cmd) == 0 || !isOverlapReadRESPCommand(cmd[0]) {
						return false
					}
					sawCmd = true
				}
			}
		}
		if sawCmd {
			return true
		}
	}
	return false
}

func isOverlapReadRESPCommand(cmd string) bool {
	switch strings.ToUpper(strings.TrimSpace(cmd)) {
	case "GET", "MGET", "GETRANGE", "STRLEN", "EXISTS", "TTL", "PTTL", "TYPE",
		"HGET", "HMGET", "HGETALL", "HKEYS", "HVALS", "HLEN", "HEXISTS",
		"LRANGE", "LINDEX", "LLEN",
		"SMEMBERS", "SISMEMBER", "SCARD",
		"ZRANGE", "ZREVRANGE", "ZSCORE", "ZCARD", "ZRANGEBYSCORE",
		"BITCOUNT", "GETBIT", "JSON.GET", "PING":
		return true
	default:
		return false
	}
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
			k.coarse.writeString("resp:")
			for _, cmd := range cmds {
				k.writeBothUint64(uint64(len(cmd)))
				k.writeBothSep()
				if len(cmd) > 0 {
					k.coarse.writeString(strings.ToUpper(cmd[0]))
					k.coarse.writeSep()
				}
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
			k.coarse.writeString("kafkagin:")
			k.coarse.writeBytes(raw[4:8])
			k.coarse.writeSep()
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
			writeGenericJSONCoarse(&k.coarse, obj)
			return
		}
	}
	writeStringDual(k, string(raw))
	writeShapeString(&k.coarse, string(raw))
}

func writeHTTPCoarsePath(h *overlapHash64, rawURL string) {
	path := rawURL
	if qIdx := strings.IndexByte(path, '?'); qIdx >= 0 {
		path = path[:qIdx]
	}
	if fIdx := strings.IndexByte(path, '#'); fIdx >= 0 {
		path = path[:fIdx]
	}
	writeShapeString(h, path)
	h.writeSep()
}

func extractMySQLQueryText(msg any) string {
	switch m := msg.(type) {
	case *mysql.QueryPacket:
		if m != nil {
			return m.Query
		}
	case mysql.QueryPacket:
		return m.Query
	case *mysql.StmtPreparePacket:
		if m != nil {
			return m.Query
		}
	case mysql.StmtPreparePacket:
		return m.Query
	case map[string]any:
		if q, ok := m["query"].(string); ok {
			return q
		}
	}
	return ""
}

// writeSQLCoarseTemplate hashes a SQL statement without literal values
// (single/double-quoted strings and standalone numeric/hex literals replaced
// by '?'; whitespace collapsed; ASCII lowercased). Zero allocations.
func writeSQLCoarseTemplate(h *overlapHash64, sql string) {
	n := len(sql)
	prevSpace := true
	for i := 0; i < n; {
		c := sql[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			if !prevSpace {
				h.writeByte(' ')
				prevSpace = true
			}
			i++
			continue
		}
		if c == '\'' || c == '"' {
			quote := c
			i++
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
					break
				}
				i++
			}
			h.writeByte('?')
			prevSpace = false
			continue
		}
		if isShapeDigitByte(c) && (i == 0 || !isSQLIdentChar(sql[i-1])) {
			j := i + 1
			if c == '0' && j < n && (sql[j] == 'x' || sql[j] == 'X') {
				j++
				for j < n && isShapeHexByte(sql[j]) {
					j++
				}
			} else {
				for j < n && isShapeDigitByte(sql[j]) {
					j++
				}
				if j+1 < n && sql[j] == '.' && isShapeDigitByte(sql[j+1]) {
					j++
					for j < n && isShapeDigitByte(sql[j]) {
						j++
					}
				}
			}
			if j == n || !isSQLIdentChar(sql[j]) {
				h.writeByte('?')
				prevSpace = false
				i = j
				continue
			}
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		h.writeByte(c)
		prevSpace = false
		i++
	}
}

func isSQLIdentChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

func writeMongoCoarse(h *overlapHash64, msg any) {
	writeTopDoc := func(obj *orderedJSONObj) {
		if obj == nil {
			return
		}
		var db, cmd, coll string
		for _, f := range obj.fields {
			if f.key == "$db" {
				if s, ok := f.val.(string); ok {
					db = s
				}
				continue
			}
			if cmd == "" && !strings.HasPrefix(f.key, "$") && !isMongoOverlapEnvelopeKey(f.key) {
				cmd = f.key
				if s, ok := f.val.(string); ok {
					coll = s
				}
			}
		}
		h.writeString(db)
		h.writeSep()
		h.writeString(cmd)
		h.writeSep()
		h.writeString(coll)
		h.writeSep()
	}
	writeSecs := func(sections []string) {
		for _, sec := range sections {
			if raw, ok := extractMongoOpMsgSingleJSON(sec); ok {
				if obj, ok := parseOrderedJSONObject(raw); ok {
					writeTopDoc(obj)
					return
				}
			}
		}
	}
	switch m := msg.(type) {
	case *MongoOpMessage:
		if m != nil {
			writeSecs(m.Sections)
		}
	case MongoOpMessage:
		writeSecs(m.Sections)
	case *MongoOpQuery:
		if m != nil {
			h.writeString(m.FullCollectionName)
			h.writeSep()
		}
	case MongoOpQuery:
		h.writeString(m.FullCollectionName)
		h.writeSep()
	case map[string]any:
		if rawSecs, ok := m["sections"].([]any); ok {
			secs := make([]string, 0, len(rawSecs))
			for _, rs := range rawSecs {
				if s, ok := rs.(string); ok {
					secs = append(secs, s)
				}
			}
			writeSecs(secs)
		}
	}
}

func writeGenericJSONCoarse(h *overlapHash64, obj *orderedJSONObj) {
	h.writeString("gjson:")
	if obj == nil {
		return
	}
	for _, f := range obj.fields {
		switch f.key {
		case "header":
			if hdr, ok := f.val.(*orderedJSONObj); ok {
				for _, hf := range hdr.fields {
					if hf.key == "apiKey" || hf.key == "apiVersion" {
						h.writeString(hf.key)
						h.writeByte('=')
						h.writeString(fmt.Sprint(hf.val))
						h.writeSep()
					}
				}
			}
		case "body":
			if body, ok := f.val.(*orderedJSONObj); ok {
				for _, bf := range body.fields {
					if bf.key == "topic" || bf.key == "action" || bf.key == "op" {
						h.writeString(bf.key)
						h.writeByte('=')
						h.writeString(fmt.Sprint(bf.val))
						h.writeSep()
					}
				}
			}
		case "topic", "action", "op", "method":
			h.writeString(f.key)
			h.writeByte('=')
			h.writeString(fmt.Sprint(f.val))
			h.writeSep()
		}
	}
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
		s := x.String()
		writeShapeNumberString(&k.shape, s)
		k.exact.writeString(s)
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
		s := x.String()
		writeShapeNumberString(&k.shape, s)
		k.exact.writeString(s)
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

func writeExactInboundProtoscope(h *overlapHash64, text string) {
	raw, err := protoscope.NewScanner(text).Exec()
	if err != nil || !isProtoWire(raw) {
		writeExactInboundString(h, text)
		return
	}
	writeExactInboundProtoFields(h, raw, 0)
}

func writeExactInboundProtoFields(h *overlapHash64, b []byte, depth int) {
	h.writeByte('{')
	for len(b) > 0 {
		tag, val, rest, ok := nextProtoField(b)
		if !ok {
			break
		}
		h.writeUint64(tag)
		switch {
		case tag&7 != 2:
			h.writeBytes(val)
		case isProtoText(val):
			h.writeByte('"')
			writeExactInboundString(h, string(val))
		case depth < 16 && isProtoWire(val):
			writeExactInboundProtoFields(h, val, depth+1)
		default:
			h.writeByte('b')
			h.writeBytes(val)
		}
		h.writeSep()
		b = rest
	}
	h.writeByte('}')
}

// writeExactInboundQuery canonicalizes query parameter order (pure spelling
// rule, zero placeholders) before hashing values via writeExactInboundString.
func writeExactInboundQuery(h *overlapHash64, rawQuery string) {
	if rawQuery == "" {
		return
	}
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		writeExactInboundString(h, rawQuery)
		return
	}
	keys := make([]string, 0, len(vals))
	for k := range vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		h.writeString(k)
		h.writeByte('=')
		vs := vals[k]
		if len(vs) > 1 {
			sorted := make([]string, len(vs))
			copy(sorted, vs)
			sort.Strings(sorted)
			vs = sorted
		}
		for _, v := range vs {
			writeExactInboundString(h, v)
			h.writeByte('\x1e')
		}
		h.writeSep()
	}
}

// writeExactInboundBody canonicalizes JSON object key order (pure spelling
// rule, zero placeholders) when body is a single valid JSON value, preserving
// numbers verbatim via json.Number and normalizing only canonical UUID strings.
func writeExactInboundBody(h *overlapHash64, body string) {
	trimmed := strings.TrimSpace(body)
	if len(trimmed) >= 2 && (trimmed[0] == '{' || trimmed[0] == '[') {
		dec := json.NewDecoder(strings.NewReader(trimmed))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err == nil {
			var extra any
			if errors.Is(dec.Decode(&extra), io.EOF) {
				writeExactInboundJSON(h, v)
				return
			}
		}
	}
	writeExactInboundString(h, body)
}

func writeExactInboundJSON(h *overlapHash64, v any) {
	switch x := v.(type) {
	case nil:
		h.writeString("null")
	case bool:
		if x {
			h.writeString("true")
		} else {
			h.writeString("false")
		}
	case json.Number:
		h.writeByte('n')
		h.writeString(x.String())
	case string:
		h.writeByte('s')
		writeExactInboundString(h, x)
	case []any:
		h.writeByte('[')
		for _, elem := range x {
			writeExactInboundJSON(h, elem)
			h.writeSep()
		}
		h.writeByte(']')
	case map[string]any:
		h.writeByte('{')
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			h.writeString(k)
			h.writeByte('=')
			writeExactInboundJSON(h, x[k])
			h.writeSep()
		}
		h.writeByte('}')
	default:
		writeExactInboundString(h, fmt.Sprint(x))
	}
}

// writeExactInboundString hashes s verbatim with zero placeholders, normalizing
// only canonical UUID spellings (hyphenated 8-4-4-4-12, braced {8-4-4-4-12},
// or bounded 32-hex) to 32 lowercase hex digits.
func writeExactInboundString(h *overlapHash64, s string) {
	n := len(s)
	writeLowerHexNoDash := func(u string) {
		for k := 0; k < len(u); k++ {
			b := u[k]
			if b == '-' {
				continue
			}
			if b >= 'A' && b <= 'F' {
				b += 'a' - 'A'
			}
			h.writeByte(b)
		}
	}
	for i := 0; i < n; {
		c := s[i]
		if c == '{' && i+38 <= n && s[i+37] == '}' && isCanonicalUUIDStr(s[i+1:i+37]) {
			writeLowerHexNoDash(s[i+1 : i+37])
			i += 38
			continue
		}
		if isShapeHexByte(c) && (i == 0 || !isShapeTokenChar(s[i-1])) {
			if i+36 <= n && isCanonicalUUIDStr(s[i:i+36]) && (i+36 == n || !isShapeTokenChar(s[i+36])) {
				writeLowerHexNoDash(s[i : i+36])
				i += 36
				continue
			}
			if i+32 <= n && (i+32 == n || !isShapeTokenChar(s[i+32])) {
				allHex := true
				for k := i; k < i+32; k++ {
					if !isShapeHexByte(s[k]) {
						allHex = false
						break
					}
				}
				if allHex {
					writeLowerHexNoDash(s[i : i+32])
					i += 32
					continue
				}
			}
		}
		h.writeByte(c)
		i++
	}
}

// writeShapeProtoscope hashes a protobuf message recorded as protoscope text by
// its wire fields. protoscope guesses per value whether a length-delimited
// field is text or a nested message, so about 3 in 100 new UUIDs are written as
// a nested message; hashing the text would give those calls another shape.
func writeShapeProtoscope(h *overlapHash64, text string) {
	raw, err := protoscope.NewScanner(text).Exec()
	if err != nil || !isProtoWire(raw) {
		writeShapeString(h, text)
		return
	}
	writeShapeProtoFields(h, raw, 0)
}

func writeShapeProtoFields(h *overlapHash64, b []byte, depth int) {
	h.writeByte('{')
	for len(b) > 0 {
		tag, val, rest, ok := nextProtoField(b)
		if !ok {
			break // not reached: isProtoWire was true
		}
		h.writeUint64(tag)
		switch {
		case tag&7 == 0:
			if v, n := binary.Uvarint(val); n > 0 && v <= math.MaxInt64 && h.isNearRecordingEpochInt64(int64(v)) {
				h.writeString("<TS>")
			} else {
				h.writeBytes(val)
			}
		case tag&7 != 2:
			h.writeBytes(val)
		case isProtoText(val):
			h.writeByte('"')
			writeShapeString(h, string(val))
		case depth < 16 && isProtoWire(val):
			if isProtoTimestampMsg(h, val) {
				h.writeString("<TS>")
			} else {
				writeShapeProtoFields(h, val, depth+1)
			}
		default:
			h.writeByte('b')
			h.writeBytes(val)
		}
		h.writeSep()
		b = rest
	}
	h.writeByte('}')
}

// isProtoTimestampMsg reports whether b is a wire-encoded
// google.protobuf.Timestamp (only field 1 varint seconds near recording time
// and optional field 2 varint nanos in [0, 1e9)).
func isProtoTimestampMsg(h *overlapHash64, b []byte) bool {
	if h.refUnixSec < 946684800 || len(b) == 0 {
		return false
	}
	hasSec := false
	for len(b) > 0 {
		tag, val, rest, ok := nextProtoField(b)
		if !ok || tag&7 != 0 {
			return false
		}
		v, n := binary.Uvarint(val)
		if n <= 0 || v > math.MaxInt64 {
			return false
		}
		switch tag >> 3 {
		case 1:
			if !h.isNearRecordingEpochInt64(int64(v)) {
				return false
			}
			hasSec = true
		case 2:
			if v >= 1000000000 {
				return false
			}
		default:
			return false
		}
		b = rest
	}
	return hasSec
}

// nextProtoField splits the first field off b: its tag, its value without the
// length, and what follows. Groups are not supported (ok is false).
func nextProtoField(b []byte) (tag uint64, val, rest []byte, ok bool) {
	tag, n := binary.Uvarint(b)
	if n <= 0 || tag>>3 == 0 || tag>>3 > 1<<29-1 {
		return 0, nil, nil, false
	}
	b = b[n:]
	size := 0
	switch tag & 7 {
	case 0:
		if _, size = binary.Uvarint(b); size <= 0 {
			return 0, nil, nil, false
		}
	case 1:
		size = 8
	case 5:
		size = 4
	case 2:
		l, n := binary.Uvarint(b)
		if n <= 0 || l > uint64(len(b)-n) {
			return 0, nil, nil, false
		}
		b, size = b[n:], int(l)
	default:
		return 0, nil, nil, false
	}
	if size > len(b) {
		return 0, nil, nil, false
	}
	return tag, b[:size], b[size:], true
}

func isProtoWire(b []byte) bool {
	for len(b) > 0 {
		_, _, rest, ok := nextProtoField(b)
		if !ok {
			return false
		}
		b = rest
	}
	return true
}

// isProtoText reports whether a length-delimited value is text: valid UTF-8
// without control characters (tab and line breaks are allowed, except a line
// break at the start, which is also the tag of field 1).
func isProtoText(b []byte) bool {
	if len(b) == 0 || b[0] == '\n' || !utf8.Valid(b) {
		return len(b) == 0
	}
	for _, c := range b {
		if (c < 0x20 && c != '\t' && c != '\n' && c != '\r') || c == 0x7f {
			return false
		}
	}
	return true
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
	case json.Number:
		h.writeString(x.String())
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
		if h.isNearRecordingEpochInt64(int64(x)) {
			h.writeString("<TS>")
		} else {
			h.writeByte('i')
			h.writeUint64(uint64(int64(x)))
		}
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
		if h.isNearRecordingEpochInt64(x) {
			h.writeString("<TS>")
		} else {
			h.writeByte('i')
			h.writeUint64(uint64(x))
		}
	case uint:
		if x <= math.MaxInt64 && h.isNearRecordingEpochInt64(int64(x)) {
			h.writeString("<TS>")
		} else {
			h.writeByte('u')
			h.writeUint64(uint64(x))
		}
	case uint16:
		h.writeByte('u')
		h.writeUint64(uint64(x))
	case uint32:
		h.writeByte('u')
		h.writeUint64(uint64(x))
	case uint64:
		if x <= math.MaxInt64 && h.isNearRecordingEpochInt64(int64(x)) {
			h.writeString("<TS>")
		} else {
			h.writeByte('u')
			h.writeUint64(x)
		}
	case json.Number:
		writeShapeNumberString(h, x.String())
	case float32:
		h.writeString(strconv.FormatFloat(float64(x), 'g', -1, 32))
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) && x >= 946684800 && x < float64(math.MaxInt64) && h.isNearRecordingEpochInt64(int64(math.Trunc(x))) {
			h.writeString("<TS>")
		} else {
			h.writeString(strconv.FormatFloat(x, 'g', -1, 64))
		}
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

// writeShapeNumberString writes a numeric literal into the shape hash,
// collapsing epoch timestamps (s/ms/us/ns or fractional epoch seconds) near
// the recording's own timestamp to "<TS>".
func writeShapeNumberString(h *overlapHash64, s string) {
	if h.refUnixSec >= 946684800 && len(s) >= 10 {
		intPart := s
		hasDot := false
		if dot := strings.IndexByte(s, '.'); dot >= 0 {
			intPart = s[:dot]
			hasDot = true
		}
		if (!hasDot || len(intPart) == 10) && h.isNearRecordingEpochDigits(intPart) {
			allDigits := true
			if hasDot {
				frac := s[len(intPart)+1:]
				if len(frac) == 0 || len(frac) > 9 {
					allDigits = false
				}
				for i := 0; i < len(frac) && allDigits; i++ {
					if !isShapeDigitByte(frac[i]) {
						allDigits = false
					}
				}
			}
			if allDigits {
				h.writeString("<TS>")
				return
			}
		}
	}
	h.writeString(s)
}

// writeShapeString replaces ONLY canonical RFC-4122 UUIDs (8-4-4-4-12 hex),
// ISO-8601 datetimes (YYYY-MM-DD[T ]HH:MM:SS...), and Unix epoch timestamps
// (s/ms/us/ns within +/-24h of the recording's own timestamp). Every other token
// -- including 16-byte strings, hex strings, or keys like "shop-item-q000001q"
// -- is hashed verbatim (never guessed from byte length or word appearance).
func writeShapeString(h *overlapHash64, s string) {
	n := len(s)
	for i := 0; i < n; {
		c := s[i]
		if isShapeHexByte(c) && (i == 0 || !isShapeTokenChar(s[i-1])) {
			if i+36 <= n && isCanonicalUUIDStr(s[i:i+36]) && (i+36 == n || !isShapeTokenChar(s[i+36])) {
				h.writeString("<UUID>")
				i += 36
				continue
			}
			if isShapeDigitByte(c) {
				if i+19 <= n {
					if end := scanShapeISODateTime(s, i); end > i && (end == n || !isShapeTokenChar(s[end])) {
						h.writeString("<TS>")
						i = end
						continue
					}
				}
				if h.refUnixSec >= 946684800 {
					j := i + 1
					for j < n && isShapeDigitByte(s[j]) {
						j++
					}
					dLen := j - i
					if dLen == 10 || dLen == 13 || dLen == 16 || dLen == 19 {
						end := j
						if dLen == 10 && j+1 < n && s[j] == '.' && isShapeDigitByte(s[j+1]) {
							k := j + 1
							for k < n && isShapeDigitByte(s[k]) {
								k++
							}
							if k-(j+1) <= 9 {
								end = k
							}
						}
						if (end == n || !isShapeTokenChar(s[end])) && h.isNearRecordingEpochDigits(s[i:j]) {
							h.writeString("<TS>")
							i = end
							continue
						}
					}
				}
			}
		}
		h.writeByte(c)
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
