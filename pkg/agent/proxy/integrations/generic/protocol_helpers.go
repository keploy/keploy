package generic

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func init() {
	models.RegisterRequestKeys(models.GENERIC, genericRecordedRequestKeys)
}

func sha256HexKey(prefix string, b []byte) string {
	sum := sha256.Sum256(b)
	return prefix + hex.EncodeToString(sum[:16])
}

// normalizeAMQPSetupForColdCache normalizes AMQP 0-9-1 handshake/setup frames
// for ColdCacheReadPool by zeroing channel numbers and, on connection.start-ok
// (class 10 method 11), sorting client-properties and omitting connection_name
// (which varies per run in Spring AMQP) while keeping mechanism, credentials,
// and locale byte-exact so two-user auth isolation is strictly preserved.
func normalizeAMQPSetupForColdCache(raw []byte) ([]byte, bool) {
	frames, ok := parseAMQP091Frames(raw)
	if !ok || len(frames) == 0 {
		return nil, false
	}
	var out []byte
	for _, f := range frames {
		out = append(out, f.frameType, 0, 0)
		if f.frameType == 1 && len(f.payload) >= 8 {
			classID := binary.BigEndian.Uint16(f.payload[0:2])
			methodID := binary.BigEndian.Uint16(f.payload[2:4])
			if classID == 10 && methodID == 11 { // connection.start-ok
				tableLenU := binary.BigEndian.Uint32(f.payload[4:8])
				if tableLenU <= uint32(len(f.payload)-8) {
					tableLen := int(tableLenU)
					if tbl, keys, okTbl := parseAMQP091FieldTable(f.payload[8 : 8+tableLen]); okTbl {
						slices.Sort(keys)
						var tblBytes []byte
						for _, k := range keys {
							if strings.EqualFold(k, "connection_name") {
								continue
							}
							v := tbl[k]
							tblBytes = append(tblBytes, byte(len(k)))
							tblBytes = append(tblBytes, k...)
							tblBytes = append(tblBytes, v.kind)
							tblBytes = binary.BigEndian.AppendUint32(tblBytes, uint32(len(v.raw)))
							tblBytes = append(tblBytes, v.raw...)
						}
						var canon []byte
						canon = append(canon, f.payload[0:4]...)
						canon = binary.BigEndian.AppendUint32(canon, uint32(len(tblBytes)))
						canon = append(canon, tblBytes...)
						// Append mechanism, response (credentials), and locale verbatim.
						canon = append(canon, f.payload[8+tableLen:]...)
						out = binary.BigEndian.AppendUint32(out, uint32(len(canon)))
						out = append(out, canon...)
						out = append(out, 0xce)
						continue
					}
				}
			}
		}
		out = binary.BigEndian.AppendUint32(out, uint32(len(f.payload)))
		out = append(out, f.payload...)
		out = append(out, 0xce)
	}
	return out, true
}

// normalizeCQLForColdCache normalizes a CQL v3..v5 frame (bare or v5 segment)
// by zeroing the 2-byte stream ID and, when QUERY/EXECUTE carries the default
// client timestamp flag (0x20) with no higher trailing flags, returning and
// zeroing the trailing 8-byte timestamp so ColdCacheReadPool matches across
// tests while verifying the 8-byte diff is a real timestamp.
func normalizeCQLForColdCache(raw []byte) (norm []byte, tsBytes []byte, ok bool) {
	cql := raw
	if inner, okV5 := unwrapCassandraV5Frames(raw); okV5 {
		cql = inner
	}
	op, okOp := parseCassandraRequestOpcode(cql)
	if !okOp || len(cql) < 9 {
		return nil, nil, false
	}
	norm = make([]byte, len(cql))
	copy(norm, cql)
	norm[2], norm[3] = 0, 0
	// Do not inspect compressed (0x01) or custom-payload-prefixed (0x04) bodies.
	if norm[1]&0x05 != 0 {
		return norm, nil, true
	}
	ver := norm[0]
	var flagsPos int
	switch op {
	case 0x01: // STARTUP: canonicalize unordered string map by sorted keys
		if kv, keys, okMap := parseCQLStartupMap(norm); okMap {
			slices.Sort(keys)
			canon := make([]byte, 0, len(norm))
			canon = append(canon, norm[:9]...)
			canon = binary.BigEndian.AppendUint16(canon, uint16(len(keys)))
			for _, k := range keys {
				v := kv[k]
				canon = binary.BigEndian.AppendUint16(canon, uint16(len(k)))
				canon = append(canon, k...)
				canon = binary.BigEndian.AppendUint16(canon, uint16(len(v)))
				canon = append(canon, v...)
			}
			return canon, nil, true
		}
		return norm, nil, true
	case 0x07: // QUERY
		if len(norm) < 15 {
			return norm, nil, true
		}
		qLenU := binary.BigEndian.Uint32(norm[9:13])
		if qLenU > uint32(len(norm)-15) {
			return norm, nil, true
		}
		flagsPos = 13 + int(qLenU) + 2
	case 0x0a: // EXECUTE
		if len(norm) < 13 {
			return norm, nil, true
		}
		idLen := int(binary.BigEndian.Uint16(norm[9:11]))
		pos := 11 + idLen
		if ver == 0x05 {
			// CQL v5 EXECUTE carries <result_metadata_id: short bytes> before
			// <query_parameters> (<consistency(2)><flags(4)>).
			if pos+2 > len(norm) {
				return norm, nil, true
			}
			metaLen := int(binary.BigEndian.Uint16(norm[pos : pos+2]))
			pos += 2 + metaLen
		}
		if pos+2 > len(norm) {
			return norm, nil, true
		}
		flagsPos = pos + 2
	default:
		return norm, nil, true
	}
	var flags uint32
	if ver == 0x05 {
		if flagsPos+4 > len(norm) {
			return norm, nil, true
		}
		flags = binary.BigEndian.Uint32(norm[flagsPos : flagsPos+4])
		flagsPos += 4
	} else {
		if flagsPos+1 > len(norm) {
			return norm, nil, true
		}
		flags = uint32(norm[flagsPos])
		flagsPos++
	}
	if flags&0x20 != 0 && (flags&^0x3f) == 0 && len(norm) >= flagsPos+8 {
		tsBytes = append([]byte(nil), norm[len(norm)-8:]...)
		clear(norm[len(norm)-8:])
	}
	return norm, tsBytes, true
}

// genericColdCacheKeysFromRaw builds request keys for ColdCacheReadPool so a
// read or handshake recorded in another test is indexed in O(1) without ever
// keying mutating writes across users.
func genericColdCacheKeysFromRaw(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	keys := []string{sha256HexKey("g:eq:", raw)}
	// AMQP 0-9-1 handshake/setup frames (channel zeroed; start-ok sorted
	// without connection_name while preserving exact mechanism/credentials).
	if isGenericBinaryReadRequest(raw, nil) {
		if norm, ok := normalizeAMQPSetupForColdCache(raw); ok && !bytes.Equal(norm, raw) {
			keys = append(keys, sha256HexKey("g:amqp:", norm))
		}
	}
	// CQL bare/v5 read or handshake with stream ID (and default timestamp flag
	// 0x20) normalized.
	if norm, _, ok := normalizeCQLForColdCache(raw); ok {
		keys = append(keys, sha256HexKey("g:cql:", norm))
	}
	// LDAP Bind/Search/Compare BER message with message ID zeroed.
	if op, ok := parseLDAPBERRequestOp(raw); ok && (op == 0x60 || op == 0x63 || op == 0x6e) {
		if norm, okNorm := normalizeLDAPMessageID(raw); okNorm {
			keys = append(keys, sha256HexKey("g:ldap:", norm))
		}
	}
	// ClickHouse Native read Query / Hello / Ping with per-run client metadata
	// (query_id, addr:port, OS user, hostname) stripped.
	if norm, ok := normalizeClickHouseQueryForColdCache(raw); ok {
		keys = append(keys, sha256HexKey("g:ch:", norm))
	}
	// Neo4j Bolt PackStream RUN/BEGIN with driver bookmarks stripped.
	if norm, ok := normalizeBoltBookmarksForColdCache(raw); ok {
		keys = append(keys, sha256HexKey("g:bolt:", norm))
	}
	// SQL Server MS-TDS Login7 (0x10) with per-run client metadata blanked or
	// read-only SQL_BATCH (0x01) with connection-reset status bits cleared.
	if norm, ok := normalizeTDSForColdCache(raw); ok {
		keys = append(keys, sha256HexKey("g:tds:", norm))
	}
	if normNoPw, ok := normalizeTDSLogin7ForColdCacheOpts(raw, false); ok {
		keys = append(keys, sha256HexKey("g:tds7:", normNoPw))
	}
	// Binary memcached GET/GetQ/GetK/GetKQ (0x80) with 4-byte opaque counter
	// bytes 12..15 zeroed while keeping opcode, key, extras, and vbucket exact.
	if norm, ok := normalizeMemcachedBinaryReadForColdCache(raw); ok {
		keys = append(keys, sha256HexKey("g:mcbin:", norm))
	}
	return keys
}

// normalizeMemcachedBinaryReadForColdCache produces a canonical copy of a
// binary memcached Get (0x00), GetQ (0x09), GetK (0x0c), or GetKQ (0x0d)
// request packet with the 4-byte opaque counter (bytes 12..15) zeroed so
// cross-test and repeated reads with new opaque values match deterministically
// while different keys stay refused.
func normalizeMemcachedBinaryReadForColdCache(raw []byte) ([]byte, bool) {
	if len(raw) < 24 || raw[0] != 0x80 {
		return nil, false
	}
	switch raw[1] {
	case 0x00, 0x09, 0x0c, 0x0d:
	default:
		return nil, false
	}
	bodyLen := int(binary.BigEndian.Uint32(raw[8:12]))
	if bodyLen < 0 || 24+bodyLen != len(raw) {
		return nil, false
	}
	out := make([]byte, len(raw))
	copy(out, raw)
	clear(out[12:16])
	return out, true
}

// normalizeTDSForColdCache produces a canonical byte representation for:
//   - MS-TDS PreLogin (0x12): SPID/PacketID/Window and per-connection/per-run
//     THREADID (0x03), TRACEID (0x05), and NONCEOPT (0x07) option bytes blanked,
//   - MS-TDS Login7 (0x10): ClientPID, ClientTimeZone, ClientID (MAC),
//     HostName, and Extension offset blanked, or
//   - read-only MS-TDS SQL_BATCH (0x01) / RPC (0x03) / Transaction Manager
//     Request (0x0e): header status reset bits 0x08 (RESETCONNECTION) and
//     0x10 (RESETCONNECTIONSKIPTRAN) cleared while preserving packet type
//     raw[0] so reused-connection calls (0x09) match fresh ones (0x01).
func normalizeTDSForColdCache(raw []byte) ([]byte, bool) {
	if len(raw) >= 9 && raw[0] == 0x12 {
		return normalizeTDSPreloginForColdCache(raw)
	}
	if len(raw) < 16 {
		return nil, false
	}
	if raw[0] == 0x10 {
		return normalizeTDSLogin7ForColdCache(raw)
	}
	if raw[0] == 0x01 || raw[0] == 0x03 || raw[0] == 0x0e {
		return normalizeTDSBatchReadForColdCache(raw)
	}
	return nil, false
}

// normalizeTDSPreloginForColdCache canonicalizes an MS-TDS PreLogin (0x12)
// packet by blanking per-process/per-connection THREADID (0x03), TRACEID
// (0x05), and NONCEOPT (0x07) option bytes and SPID/PacketID/Window header
// bytes while preserving VERSION, ENCRYPTION, INSTOPT, MARS, and FEDAUTH.
func normalizeTDSPreloginForColdCache(raw []byte) ([]byte, bool) {
	if len(raw) < 9 || raw[0] != 0x12 || raw[4] != 0x00 || raw[5] != 0x00 || raw[7] != 0x00 || (raw[1]&^0x1b) != 0 {
		return nil, false
	}
	pktLen := int(binary.BigEndian.Uint16(raw[2:4]))
	if pktLen < 9 || pktLen != len(raw) {
		return nil, false
	}
	payload := raw[8:]
	out := make([]byte, 6+len(raw))
	copy(out[0:6], "TDSPL\x00")
	copy(out[6:], raw)
	// Clear PacketID (byte 6) so packet sequence differences do not break O(1) match.
	out[6+6] = 0
	pos := 0
	sawTerm := false
	for pos < len(payload) {
		tok := payload[pos]
		if tok == 0xff {
			sawTerm = true
			break
		}
		if pos+5 > len(payload) {
			return nil, false
		}
		optOff := int(binary.BigEndian.Uint16(payload[pos+1 : pos+3]))
		optLen := int(binary.BigEndian.Uint16(payload[pos+3 : pos+5]))
		if optOff+optLen > len(payload) {
			return nil, false
		}
		if tok == 0x03 || tok == 0x05 || tok == 0x07 {
			for i := 0; i < optLen; i++ {
				out[6+8+optOff+i] = 0
			}
		}
		pos += 5
	}
	if !sawTerm {
		return nil, false
	}
	return out, true
}

func normalizeTDSBatchReadForColdCache(raw []byte) ([]byte, bool) {
	if len(raw) < 16 || (raw[0] != 0x01 && raw[0] != 0x03 && raw[0] != 0x0e) ||
		raw[4] != 0x00 || raw[5] != 0x00 || raw[7] != 0x00 || (raw[1]&^0x1b) != 0 {
		return nil, false
	}
	pktLen := int(binary.BigEndian.Uint16(raw[2:4]))
	if pktLen < 16 || pktLen != len(raw) {
		return nil, false
	}
	if raw[0] != 0x0e && !isTDSSelectReadRequest(raw) {
		// Also normalize reset bits on sp_execute (ProcID 12) so cross-test
		// cold-cache lookups work when isKnownPreparedSelectExecute proves the
		// handle was prepared from a SELECT on the same recorded connection.
		if _, okExec := parseTDSExecuteHandleFromRequest(raw); !okExec {
			return nil, false
		}
	}
	out := make([]byte, 5+len(raw))
	copy(out[0:5], "TDS1\x00")
	copy(out[5:], raw)
	out[5+1] &^= 0x18 // clear RESETCONNECTION (0x08) and RESETCONNECTIONSKIPTRAN (0x10)
	return out, true
}

// normalizeTDSLogin7ForColdCache produces a canonical byte representation of
// an MS-TDS Login7 (0x10) packet with per-run ClientPID, ClientTimeZone,
// ClientID (MAC), HostName, and the absolute Extension offset blanked while
// preserving UserName, Password, AppName, ServerName, CltIntName, Language,
// Database, SSPI, AtchDBFile, and ChangePassword byte-for-byte.
func normalizeTDSLogin7ForColdCache(raw []byte) ([]byte, bool) {
	return normalizeTDSLogin7ForColdCacheOpts(raw, true)
}

func normalizeTDSLogin7ForColdCacheOpts(raw []byte, includePassword bool) ([]byte, bool) {
	if len(raw) < 8+86 || raw[0] != 0x10 || raw[4] != 0x00 || raw[5] != 0x00 || raw[7] != 0x00 || (raw[1]&^0x1b) != 0 {
		return nil, false
	}
	pktLen := int(binary.BigEndian.Uint16(raw[2:4]))
	if pktLen < 8+86 || pktLen > len(raw) || (raw[1]&0x01 != 0 && pktLen != len(raw)) {
		return nil, false
	}
	body := raw[8:pktLen]
	loginLen := int(binary.LittleEndian.Uint32(body[0:4]))
	if loginLen < 86 || loginLen > len(body) {
		return nil, false
	}
	var buf bytes.Buffer
	buf.Grow(loginLen + 32)
	buf.WriteString("TDS7\x00")
	// Fixed header fields except Length (0..4), ClientPID (16..20),
	// ClientTimeZone (28..32), and ClientID MAC (72..78).
	buf.Write(body[4:16])  // TDSVersion, PacketSize, ClientProgVer
	buf.Write(body[20:28]) // ConnectionID, OptionFlags1..3
	buf.Write(body[32:36]) // ClientLCID

	var tmp [binary.MaxVarintLen64]byte
	minNonZeroOff := loginLen
	appendSlot := func(tag byte, offPos int, byteUnits bool) bool {
		off := int(binary.LittleEndian.Uint16(body[offPos : offPos+2]))
		cnt := int(binary.LittleEndian.Uint16(body[offPos+2 : offPos+4]))
		nBytes := cnt
		if !byteUnits {
			nBytes = cnt * 2
		}
		if nBytes == 0 {
			buf.WriteByte(tag)
			buf.WriteByte(0)
			return true
		}
		if off < 86 || off+nBytes > loginLen {
			return false
		}
		if off < minNonZeroOff {
			minNonZeroOff = off
		}
		buf.WriteByte(tag)
		n := binary.PutUvarint(tmp[:], uint64(nBytes))
		buf.Write(tmp[:n])
		buf.Write(body[off : off+nBytes])
		return true
	}
	// Validate HostName (slot 36) and Extension pointer (slot 56) bounds
	// without writing them: HostName varies per container and the 4-byte
	// Extension slot holds an absolute offset that shifts with HostName length.
	for _, skip := range []struct {
		pos       int
		byteUnits bool
	}{{36, false}, {56, true}} {
		sOff := int(binary.LittleEndian.Uint16(body[skip.pos : skip.pos+2]))
		sCnt := int(binary.LittleEndian.Uint16(body[skip.pos+2 : skip.pos+4]))
		if !skip.byteUnits {
			sCnt *= 2
		}
		if sCnt > 0 {
			if sOff < 86 || sOff+sCnt > loginLen {
				return nil, false
			}
			if sOff < minNonZeroOff {
				minNonZeroOff = sOff
			}
		}
	}
	if !appendSlot('U', 40, false) || // UserName
		!appendSlot('A', 48, false) || // AppName
		!appendSlot('S', 52, false) || // ServerName
		!appendSlot('C', 60, false) || // CltIntName
		!appendSlot('L', 64, false) || // Language
		!appendSlot('D', 68, false) || // Database
		!appendSlot('I', 78, true) || // SSPI
		!appendSlot('F', 82, false) { // AtchDBFile
		return nil, false
	}
	if includePassword {
		if !appendSlot('P', 44, false) { // Password
			return nil, false
		}
	} else {
		pOff := int(binary.LittleEndian.Uint16(body[44:46]))
		pCnt := int(binary.LittleEndian.Uint16(body[46:48])) * 2
		if pCnt > 0 {
			if pOff < 86 || pOff+pCnt > loginLen {
				return nil, false
			}
			if pOff < minNonZeroOff {
				minNonZeroOff = pOff
			}
		}
	}
	if loginLen >= 94 && minNonZeroOff >= 94 {
		if includePassword {
			if !appendSlot('X', 86, false) { // ChangePassword
				return nil, false
			}
		} else {
			xOff := int(binary.LittleEndian.Uint16(body[86:88]))
			xCnt := int(binary.LittleEndian.Uint16(body[88:90])) * 2
			if xCnt > 0 && (xOff < 86 || xOff+xCnt > loginLen) {
				return nil, false
			}
		}
	}
	return buf.Bytes(), true
}

func normalizeLDAPMessageID(raw []byte) ([]byte, bool) {
	if len(raw) < 7 || raw[0] != 0x30 {
		return nil, false
	}
	_, pos, ok := parseBERLength(raw, 1)
	if !ok || pos >= len(raw) || raw[pos] != 0x02 {
		return nil, false
	}
	idLen, idStart, ok := parseBERLength(raw, pos+1)
	if !ok || idLen <= 0 || idLen > 4 || idStart+idLen >= len(raw) {
		return nil, false
	}
	out := make([]byte, 0, 1+len(raw)-(idStart+idLen))
	out = append(out, 0x30)
	out = append(out, raw[idStart+idLen:]...)
	return out, true
}

func genericRecordedRequestKeys(m *models.Mock) []string {
	if m == nil || m.Kind != models.GENERIC || len(m.Spec.GenericRequests) == 0 {
		return nil
	}
	raw, ok := recordedPayloadsBytes(m.Spec.GenericRequests, 64*1024)
	if !ok || len(raw) == 0 {
		return nil
	}
	return genericColdCacheKeysFromRaw(raw)
}

func noteGenericPagedBgLoan(logger *zap.Logger, db integrations.MockMemDb, mockName string) {
	st, _, _, _ := getGenericDynamicEcho(db)
	if st != nil {
		st.mu.Lock()
		already := st.setPagedBgNoticed
		if !already {
			st.setPagedBgNoticed = true
		}
		st.mu.Unlock()
		if already {
			return
		}
	}
	if logger != nil {
		logger.Info("Generic parser lent a paged background recording for this call (first notice for this test set)",
			zap.String("mock", mockName))
	}
}

// tryMatchColdCacheRead consults integrations.ColdCacheReadPool for a known
// read or handshake recorded in another test, start-up, or between tests.
// Enforces all four ColdCacheReadPool contract rules:
// 1. Caller gates strictly on known reads/handshakes (never writes).
// 2. Never consumes (no Delete/Update/MarkMockAsUsed) and never retains *Mock.
// 3. Strict auth/credential/user isolation: requires exact request bytes
// (or exact AMQP channel-normalized / CQL stream-normalized / LDAP
// messageID-normalized bytes with zero auth/credential/user diff).
// 4. Calls integrations.RecordColdCacheRead for report notice & keep-set.
func tryMatchColdCacheRead(
	ctx context.Context,
	logger *zap.Logger,
	reqBuff [][]byte,
	mockDb integrations.MockMemDb,
	baseOpts dynamicval.Options,
) (bool, []models.Payload) {
	if ctx != nil && ctx.Err() != nil {
		return false, nil
	}
	total := totalBytes(reqBuff)
	if total == 0 || total > 64*1024 {
		return false, nil
	}
	liveRaw := joinChunksBounded(reqBuff, total)
	// Never lend a lone cursor-bound Bolt PULL (0x3f) or DISCARD (0x2f) from
	// another test's query.
	if msgs, okBolt := parseBoltPackStreamMessages(liveRaw); okBolt && len(msgs) > 0 {
		allCursor := true
		for _, m := range msgs {
			if m.tag != 0x3f && m.tag != 0x2f {
				allCursor = false
				break
			}
		}
		if allCursor {
			return false, nil
		}
	}
	keys := genericColdCacheKeysFromRaw(liveRaw)
	if len(keys) == 0 {
		return false, nil
	}
	set, ok := integrations.ColdCacheReadPool(mockDb, models.GENERIC, keys)
	if !ok {
		return false, nil
	}
	liveAMQPNorm, hasLiveAMQPNorm := normalizeAMQPSetupForColdCache(liveRaw)
	liveCQLNorm, liveCQLTS, hasLiveCQLNorm := normalizeCQLForColdCache(liveRaw)
	var liveLDAPNorm []byte
	hasLiveLDAPNorm := false
	if op, okOp := parseLDAPBERRequestOp(liveRaw); okOp && (op == 0x60 || op == 0x63 || op == 0x6e) {
		liveLDAPNorm, hasLiveLDAPNorm = normalizeLDAPMessageID(liveRaw)
	}
	liveCHNorm, hasLiveCHNorm := normalizeClickHouseQueryForColdCache(liveRaw)
	liveBoltNorm, hasLiveBoltNorm := normalizeBoltBookmarksForColdCache(liveRaw)
	liveTDSNorm, hasLiveTDSNorm := normalizeTDSForColdCache(liveRaw)
	var hookLiveTDSLogin7Norm []byte
	hasHookLiveTDSLogin7Norm := false
	var liveTDSLogin7NoPwNorm []byte
	hasLiveTDSLogin7NoPwNorm := false
	if len(liveRaw) >= 8 && liveRaw[0] == 0x10 {
		if hookRaw, okHook := applyGenericPayloadHook(liveRaw); okHook {
			hookLiveTDSLogin7Norm, hasHookLiveTDSLogin7Norm = normalizeTDSLogin7ForColdCache(hookRaw)
		}
		liveTDSLogin7NoPwNorm, hasLiveTDSLogin7NoPwNorm = normalizeTDSLogin7ForColdCacheOpts(liveRaw, false)
	}
	liveMCBinNorm, hasLiveMCBinNorm := normalizeMemcachedBinaryReadForColdCache(liveRaw)

	var matchedResp []models.Payload
	var matchedName, matchedOwner string
	var matchedRecReq []models.Payload
	loadFailed := false
	set.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
		if ctx != nil && ctx.Err() != nil {
			return false
		}
		m, err := c.Load()
		if err != nil {
			// ColdCacheReadPool contract: fail closed on a Load error rather
			// than silently falling through to a lower-priority candidate.
			loadFailed = true
			return false
		}
		if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericResponses) == 0 {
			return true
		}
		if models.IsMessageDelivery(m) || hasGenericMorePagesMark(m.Spec.GenericResponses) {
			return true
		}
		// Masked/redacted login recordings do not cross tests via
		// ColdCacheReadPool unless verified via the payload hook or
		// password-only noise check on a TDS Login7 packet.
		if len(m.Noise) == 0 && genericMockHasRequestMask(m) {
			return true
		}
		recRaw, okRec := recordedPayloadsBytes(m.Spec.GenericRequests, 64*1024)
		if !okRec || len(recRaw) == 0 {
			return true
		}
		matched := false
		if len(m.Noise) > 0 {
			if len(liveRaw) < 8 || liveRaw[0] != 0x10 || len(recRaw) < 8 || recRaw[0] != 0x10 {
				return true
			}
			if hasPayloadHook() {
				if hasHookLiveTDSLogin7Norm {
					if recTDSNorm, okT := normalizeTDSLogin7ForColdCache(recRaw); okT {
						matched = bytes.Equal(recTDSNorm, hookLiveTDSLogin7Norm)
					}
				}
				piiMaskedPw := m.Spec.Metadata["keployPII"] != "" &&
					m.Spec.Metadata["keployRedaction"] == "" &&
					(m.Spec.Metadata["keployPIIFields"] == "" ||
						strings.Contains(strings.ToLower(m.Spec.Metadata["keployPIIFields"]), "password"))
				if !matched && (!hasHookLiveTDSLogin7Norm || piiMaskedPw) &&
					hasLiveTDSLogin7NoPwNorm && tdsLogin7OnlyPasswordNoisy(recRaw, m.Noise) {
					if recNoPw, okT := normalizeTDSLogin7ForColdCacheOpts(recRaw, false); okT {
						matched = bytes.Equal(recNoPw, liveTDSLogin7NoPwNorm)
					}
				}
			} else if hasLiveTDSLogin7NoPwNorm && tdsLogin7OnlyPasswordNoisy(recRaw, m.Noise) {
				if recNoPw, okT := normalizeTDSLogin7ForColdCacheOpts(recRaw, false); okT {
					matched = bytes.Equal(recNoPw, liveTDSLogin7NoPwNorm)
				}
			}
			if !matched {
				return true
			}
		} else {
			matched = bytes.Equal(recRaw, liveRaw)
		}
		if !matched && hasLiveAMQPNorm {
			if recAMQPNorm, okA := normalizeAMQPSetupForColdCache(recRaw); okA {
				matched = bytes.Equal(recAMQPNorm, liveAMQPNorm)
			}
		}
		if !matched && hasLiveCQLNorm {
			if recCQLNorm, recCQLTS, okC := normalizeCQLForColdCache(recRaw); okC && bytes.Equal(recCQLNorm, liveCQLNorm) {
				if len(recCQLTS) == 8 && len(liveCQLTS) == 8 && !bytes.Equal(recCQLTS, liveCQLTS) {
					tsOpts := baseOpts
					tsOpts.RecordedAt = m.Spec.ReqTimestampMock
					tsOpts = normalizeGenericClockOpts(tsOpts)
					_, _, matched = isBinaryEpochWindowValid(recCQLTS, liveCQLTS, true, tsOpts)
				} else {
					matched = len(recCQLTS) == len(liveCQLTS)
				}
			}
		}
		if !matched && hasLiveLDAPNorm {
			if recLDAPNorm, okL := normalizeLDAPMessageID(recRaw); okL {
				matched = bytes.Equal(recLDAPNorm, liveLDAPNorm)
			}
		}
		if !matched && hasLiveCHNorm && !baseOpts.MockReplay {
			if recCHNorm, okCH := normalizeClickHouseQueryForColdCache(recRaw); okCH {
				matched = bytes.Equal(recCHNorm, liveCHNorm)
			}
		}
		if !matched && hasLiveBoltNorm {
			if recBoltNorm, okB := normalizeBoltBookmarksForColdCache(recRaw); okB {
				matched = bytes.Equal(recBoltNorm, liveBoltNorm)
			}
		}
		if !matched && hasLiveTDSNorm {
			if recTDSNorm, okT := normalizeTDSForColdCache(recRaw); okT {
				matched = bytes.Equal(recTDSNorm, liveTDSNorm)
			}
		}
		if !matched && hasLiveMCBinNorm {
			if recMCBinNorm, okM := normalizeMemcachedBinaryReadForColdCache(recRaw); okM {
				matched = bytes.Equal(recMCBinNorm, liveMCBinNorm)
			}
		}
		if !matched {
			return true
		}
		// Copy response payloads out immediately; never retain *models.Mock.
		resp := make([]models.Payload, len(m.Spec.GenericResponses))
		copy(resp, m.Spec.GenericResponses)
		recReqCopy := make([]models.Payload, len(m.Spec.GenericRequests))
		if !genericFinalMayServe(mockDb, m, reqBuff, nil) {
			return true
		}
		copy(recReqCopy, m.Spec.GenericRequests)
		matchedResp = resp
		matchedRecReq = recReqCopy
		matchedName = c.Name
		matchedOwner = c.OwnerTest
		return false
	})
	if loadFailed || len(matchedResp) == 0 {
		return false, nil
	}
	matchedResp = rewriteAMQP091ResponseChannel(matchedRecReq, reqBuff, matchedResp)
	callShape := "generic read/handshake"
	if len(keys) > 0 {
		callShape = keys[0]
	}
	integrations.RecordColdCacheRead(mockDb, models.GENERIC, callShape, matchedOwner, matchedName)
	if logger != nil {
		logger.Debug("Generic cold-cache read answered",
			zap.String("mock", matchedName),
			zap.String("origin", integrations.FormatColdCacheReadMessage(matchedOwner)))
	}
	return true, matchedResp
}

// amqp091HeartbeatWire is the canonical 8-byte AMQP 0-9-1 heartbeat frame
// (type 8, channel 0, size 0, frame-end 0xCE).
var amqp091HeartbeatWire = []byte{0x08, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0xce}

func amqp091HeartbeatPayload() []models.Payload {
	return []models.Payload{{
		Origin: models.FromServer,
		Message: []models.OutputBinary{{
			Type: binaryPayload,
			Data: base64.StdEncoding.EncodeToString(amqp091HeartbeatWire),
		}},
	}}
}

// isAMQP091PureHeartbeat reports whether reqBuff is one or more valid AMQP
// 0-9-1 frames consisting exclusively of type-8 heartbeats. Such a call never
// needs a recorded exchange.
func isAMQP091PureHeartbeat(reqBuff [][]byte) bool {
	total := totalBytes(reqBuff)
	if total < 8 || total%8 != 0 || total > maxGenericDynamicValBytes {
		return false
	}
	raw := joinChunksBounded(reqBuff, total)
	frames, ok := parseAMQP091Frames(raw)
	if !ok || len(frames) == 0 {
		return false
	}
	for _, f := range frames {
		if f.frameType != 8 {
			return false
		}
	}
	return true
}

func stripAMQP091Heartbeats(frames []amqp091Frame) []amqp091Frame {
	hasHB := false
	for _, f := range frames {
		if f.frameType == 8 {
			hasHB = true
			break
		}
	}
	if !hasHB {
		return frames
	}
	out := make([]amqp091Frame, 0, len(frames))
	for _, f := range frames {
		if f.frameType != 8 {
			out = append(out, f)
		}
	}
	return out
}

func extractAMQP091NonZeroChannels(raw []byte) []uint16 {
	if len(raw) < 8 {
		return nil
	}
	frames, ok := parseAMQP091Frames(raw)
	if !ok {
		frames = parseLeadingAMQP091Frames(raw)
	}
	var out []uint16
	for _, f := range frames {
		if f.frameType != 8 && f.channel != 0 {
			out = append(out, f.channel)
		}
	}
	return out
}

func amqp091ChannelRewriteMap(recReq []models.Payload, liveReq [][]byte) map[uint16]uint16 {
	total := totalBytes(liveReq)
	if total < 8 || len(recReq) == 0 {
		return nil
	}
	var liveRaw []byte
	if total <= maxGenericDynamicValBytes {
		liveRaw = joinChunksBounded(liveReq, total)
	} else {
		liveRaw = joinChunksPrefix(liveReq, oversizedPrefixBytes)
	}
	liveChs := extractAMQP091NonZeroChannels(liveRaw)
	if len(liveChs) == 0 {
		return nil
	}
	recRaw, ok := recordedPayloadsBytes(recReq, maxGenericDynamicValBytes)
	if !ok {
		recRaw, _, ok = recordedPayloadsPrefix(recReq, oversizedPrefixBytes)
		if !ok {
			return nil
		}
	}
	recChs := extractAMQP091NonZeroChannels(recRaw)
	if len(recChs) == 0 {
		return nil
	}
	var chMap map[uint16]uint16
	n := len(recChs)
	if len(liveChs) < n {
		n = len(liveChs)
	}
	for i := 0; i < n; i++ {
		rc, lc := recChs[i], liveChs[i]
		if rc == 0 || lc == 0 || rc == lc {
			continue
		}
		if chMap == nil {
			chMap = make(map[uint16]uint16, 2)
		}
		if _, exists := chMap[rc]; !exists {
			chMap[rc] = lc
		}
	}
	return chMap
}

// rewriteAMQP091ResponseChannel maps each recorded request AMQP channel whose
// live channel number changed onto its live channel number, rewriting ONLY
// answer frames on that recorded channel and leaving frames belonging to any
// other channel (such as a consumer's basic.deliver on another channel) intact.
// Stored mocks are never mutated.
func rewriteAMQP091ResponseChannel(recReq []models.Payload, liveReq [][]byte, resp []models.Payload) []models.Payload {
	if len(resp) == 0 {
		return resp
	}
	chMap := amqp091ChannelRewriteMap(recReq, liveReq)
	if len(chMap) == 0 {
		return resp
	}
	var out []models.Payload
	for i, p := range resp {
		if len(p.Message) != 1 {
			continue
		}
		msg := p.Message[0]
		var raw []byte
		if msg.Type == models.String {
			raw = []byte(msg.Data)
		} else if msg.Type == binaryPayload {
			dec, err := util.DecodeBase64(msg.Data)
			if err != nil {
				continue
			}
			raw = dec
		} else {
			continue
		}
		rewritten, changed := rewriteAMQP091WireChannelMap(raw, chMap)
		if !changed {
			continue
		}
		if out == nil {
			out = make([]models.Payload, len(resp))
			copy(out, resp)
		}
		np := p
		np.Message = append([]models.OutputBinary(nil), p.Message...)
		if msg.Type == models.String {
			np.Message[0].Data = string(rewritten)
		} else {
			np.Message[0].Data = base64.StdEncoding.EncodeToString(rewritten)
		}
		out[i] = np
	}
	if out != nil {
		return out
	}
	return resp
}

func rewriteAMQP091WireChannelMap(raw []byte, chMap map[uint16]uint16) ([]byte, bool) {
	if len(raw) < 8 || len(chMap) == 0 {
		return raw, false
	}
	// Validate that raw is a clean sequence of AMQP 0-9-1 frames before
	// rewriting any channel bytes.
	pos := 0
	needsChange := false
	for pos < len(raw) {
		if len(raw)-pos < 8 {
			return raw, false
		}
		ft := raw[pos]
		if ft != 1 && ft != 2 && ft != 3 && ft != 8 {
			return raw, false
		}
		ch := binary.BigEndian.Uint16(raw[pos+1 : pos+3])
		szU32 := binary.BigEndian.Uint32(raw[pos+3 : pos+7])
		if szU32 > uint32(len(raw)-pos-8) {
			return raw, false
		}
		sz := int(szU32)
		if ft == 8 && sz != 0 {
			return raw, false
		}
		if raw[pos+7+sz] != 0xce {
			return raw, false
		}
		if ft != 8 && ch != 0 {
			if newCh, ok := chMap[ch]; ok && newCh != ch {
				needsChange = true
			}
		}
		pos += 8 + sz
	}
	if !needsChange {
		return raw, false
	}
	dup := make([]byte, len(raw))
	copy(dup, raw)
	pos = 0
	for pos < len(dup) {
		ft := dup[pos]
		ch := binary.BigEndian.Uint16(dup[pos+1 : pos+3])
		sz := int(binary.BigEndian.Uint32(dup[pos+3 : pos+7]))
		if ft != 8 && ch != 0 {
			if newCh, ok := chMap[ch]; ok && newCh != ch {
				binary.BigEndian.PutUint16(dup[pos+1:pos+3], newCh)
			}
		}
		pos += 8 + sz
	}
	return dup, true
}

// advanceAMQP091ConfirmedChannels inspects outgoing AMQP 0-9-1 frames on a
// connection and returns (effectiveForThisCall, nextForSubsequentCalls).
// Channels already confirmed (or confirmed by confirm.select in this read)
// stay confirmed in effectiveForThisCall even if a pipelined channel.close
// appears later in the same read; nextForSubsequentCalls drops closed channels.
func advanceAMQP091ConfirmedChannels(reqBuff [][]byte, confirmed map[uint16]bool) (effective, next map[uint16]bool) {
	effective = cloneConfirmedChannels(confirmed)
	next = cloneConfirmedChannels(confirmed)
	total := totalBytes(reqBuff)
	if total < 12 || total > maxGenericDynamicValBytes {
		return effective, next
	}
	raw := joinChunksBounded(reqBuff, total)
	frames, ok := parseAMQP091Frames(raw)
	if !ok {
		return effective, next
	}
	for _, f := range frames {
		if f.frameType != 1 || len(f.payload) < 4 {
			continue
		}
		method := binary.BigEndian.Uint32(f.payload[0:4])
		switch method {
		case (85 << 16) | 10: // confirm.select
			if effective == nil {
				effective = make(map[uint16]bool)
			}
			effective[f.channel] = true
			if next == nil {
				next = make(map[uint16]bool)
			}
			next[f.channel] = true
		case (20 << 16) | 40: // channel.close
			if next != nil {
				delete(next, f.channel)
			}
		}
	}
	return effective, next
}

func cloneConfirmedChannels(src map[uint16]bool) map[uint16]bool {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[uint16]bool, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

type amqp091NoReplyUnit struct {
	channel    uint16
	isPublish  bool
	exchange   string
	routingKey string
	raw        []byte
}

func parseAMQP091PublishExchRK(methodPayload []byte) (exchange, routingKey string, ok bool) {
	// basic.publish payload: [class=60(2)][method=40(2)][reserved(2)][exchange shortstr][routingKey shortstr][flags(1)]
	if len(methodPayload) < 8 {
		return "", "", false
	}
	ex, next, ok1 := readAMQPShortStr(methodPayload, 6)
	if !ok1 {
		return "", "", false
	}
	rk, _, ok2 := readAMQPShortStr(methodPayload, next)
	if !ok2 {
		return "", "", false
	}
	return ex, rk, true
}

func encodeAMQP091FramesWire(frames []amqp091Frame) []byte {
	total := 0
	for _, f := range frames {
		total += 8 + len(f.payload)
	}
	out := make([]byte, 0, total)
	var hdr [7]byte
	for _, f := range frames {
		hdr[0] = f.frameType
		binary.BigEndian.PutUint16(hdr[1:3], f.channel)
		binary.BigEndian.PutUint32(hdr[3:7], uint32(len(f.payload)))
		out = append(out, hdr[:]...)
		out = append(out, f.payload...)
		out = append(out, 0xce)
	}
	return out
}

// extractAMQP091NoReplyUnits decomposes an AMQP 0-9-1 wire payload into
// individual client-to-broker no-reply units (basic.publish without confirms,
// basic.ack, basic.nack, basic.reject), ignoring type-8 heartbeats.
// allNoReply is true iff raw is valid AMQP 0-9-1 and every non-heartbeat frame
// belongs to a no-reply unit.
func extractAMQP091NoReplyUnits(raw []byte, confirmed map[uint16]bool) (units []amqp091NoReplyUnit, hasHeartbeat bool, allNoReply bool) {
	frames, ok := parseAMQP091Frames(raw)
	if !ok || len(frames) == 0 {
		return nil, false, false
	}
	i := 0
	for i < len(frames) {
		f := frames[i]
		if f.frameType == 8 {
			hasHeartbeat = true
			i++
			continue
		}
		if f.frameType != 1 || len(f.payload) < 4 {
			return nil, hasHeartbeat, false
		}
		method := binary.BigEndian.Uint32(f.payload[0:4])
		switch method {
		case (60 << 16) | 40: // basic.publish
			if confirmed[f.channel] {
				return nil, hasHeartbeat, false
			}
			start := i
			ch := f.channel
			i++
			// Consume content header (type 2) and its content body frames (type 3)
			// on the same channel, skipping any interleaved type-8 heartbeats.
			for i < len(frames) && frames[i].frameType == 8 {
				hasHeartbeat = true
				i++
			}
			if i >= len(frames) || frames[i].frameType != 2 || frames[i].channel != ch || len(frames[i].payload) < 12 {
				return nil, hasHeartbeat, false
			}
			bodySize := binary.BigEndian.Uint64(frames[i].payload[4:12])
			unitFrames := []amqp091Frame{frames[start], frames[i]}
			i++
			var gotBody uint64
			for i < len(frames) {
				if frames[i].frameType == 8 {
					hasHeartbeat = true
					i++
					continue
				}
				if frames[i].frameType == 3 && frames[i].channel == ch && gotBody < bodySize {
					unitFrames = append(unitFrames, frames[i])
					gotBody += uint64(len(frames[i].payload))
					i++
					continue
				}
				break
			}
			if gotBody != bodySize {
				return nil, hasHeartbeat, false
			}
			ex, rk, _ := parseAMQP091PublishExchRK(frames[start].payload)
			units = append(units, amqp091NoReplyUnit{
				channel:    ch,
				isPublish:  true,
				exchange:   ex,
				routingKey: rk,
				raw:        encodeAMQP091FramesWire(unitFrames),
			})
		case (60 << 16) | 80, // basic.ack
			(60 << 16) | 90,  // basic.reject
			(60 << 16) | 120: // basic.nack
			units = append(units, amqp091NoReplyUnit{
				channel: f.channel,
				raw:     encodeAMQP091FramesWire([]amqp091Frame{f}),
			})
			i++
		default:
			return nil, hasHeartbeat, false
		}
	}
	return units, hasHeartbeat, len(units) > 0
}

// isAMQPResponseHeartbeatOrEmpty reports whether a recorded response carries
// no broker reply (empty or only AMQP 0-9-1 type-8 heartbeat frames).
func isAMQPResponseHeartbeatOrEmpty(resps []models.Payload) bool {
	if len(resps) == 0 {
		return true
	}
	for _, p := range resps {
		if len(p.Message) == 0 {
			continue
		}
		if len(p.Message) != 1 {
			return false
		}
		msg := p.Message[0]
		var raw []byte
		switch msg.Type {
		case models.String:
			raw = []byte(msg.Data)
		case binaryPayload:
			dec, err := util.DecodeBase64(msg.Data)
			if err != nil {
				return false
			}
			raw = dec
		default:
			return false
		}
		if len(raw) == 0 {
			continue
		}
		frames, ok := parseAMQP091Frames(raw)
		if !ok {
			return false
		}
		for _, f := range frames {
			if f.frameType != 8 {
				return false
			}
		}
	}
	return true
}

type amqpNoReplyOutcome uint8

const (
	amqpNoReplyNotApplicable amqpNoReplyOutcome = iota
	amqpNoReplyMatched
	amqpNoReplyRefused
	amqpNoReplyExhausted
)

type amqpPartialCandidate struct {
	mock  *models.Mock
	inBg  bool
	units []amqp091NoReplyUnit
}

// isAMQP091NoReplyLiveCall reports whether reqBuff is exclusively made of
// unconfirmed AMQP no-reply frames (+ optional heartbeats).
func isAMQP091NoReplyLiveCall(reqBuff [][]byte, confirmed map[uint16]bool) bool {
	total := totalBytes(reqBuff)
	if total < 8 || total > maxGenericDynamicValBytes {
		return false
	}
	_, _, allNoReply := extractAMQP091NoReplyUnits(joinChunksBounded(reqBuff, total), confirmed)
	return allNoReply
}

// tryMatchAMQP091NoReply handles RabbitMQ publishes without confirms (and
// basic.ack/nack/reject) when a live call is made exclusively of no-reply AMQP
// frames (+ optional heartbeats). A live [P1] may match any unconsumed part of
// a recorded [P1,hb], [hb,P1], or [P1,P2,P3] whose recorded answer is empty or
// heartbeat-only — each recorded publish at most once, channel ignored for
// matching and preferred for order (own completely before background). When no
// unit fits, refuse only when an unused own publish of the same exchange and
// routing key really differs; otherwise emit one notice per test set and keep
// the connection open.
func tryMatchAMQP091NoReply(
	ctx context.Context,
	logger *zap.Logger,
	reqBuff [][]byte,
	reqKey uint64,
	serving, mockDb integrations.MockMemDb,
	ownMocks, bgMocks []*models.Mock,
	baseOpts dynamicval.Options,
	confirmed map[uint16]bool,
	useOutsidePool, outside bool,
) (amqpNoReplyOutcome, []models.Payload, *models.Mock) {
	total := totalBytes(reqBuff)
	if total < 8 || total > maxGenericDynamicValBytes {
		return amqpNoReplyNotApplicable, nil, nil
	}
	liveRaw := joinChunksBounded(reqBuff, total)
	liveUnits, liveHasHB, allNoReply := extractAMQP091NoReplyUnits(liveRaw, confirmed)
	if !allNoReply || len(liveUnits) == 0 {
		return amqpNoReplyNotApplicable, nil, nil
	}
	echo, echoEpoch, scopeKey, hasScope := getGenericDynamicEcho(mockDb)

	// Collect available recordings whose recorded request decomposes into AMQP
	// no-reply units and whose recorded answer is empty or heartbeat-only.
	// Own recordings always precede background recordings in recorded order.
	var cands []amqpPartialCandidate
	hasUnusedOwnSameRoutePublishWithResp := false
	addMocks := func(list []*models.Mock, inBg bool) {
		for _, m := range list {
			if m == nil || len(m.Spec.GenericRequests) == 0 {
				continue
			}
			recPrep := echo.getOrPrepareCandidate(m, echoEpoch)
			if recPrep == nil || len(recPrep.raw) < 8 {
				continue
			}
			recUnits, _, ok := extractAMQP091NoReplyUnits(recPrep.raw, nil)
			if !ok || len(recUnits) == 0 {
				continue
			}
			if !isAMQPResponseHeartbeatOrEmpty(m.Spec.GenericResponses) {
				if !inBg && !hasUnusedOwnSameRoutePublishWithResp {
					for _, ru := range recUnits {
						if ru.isPublish {
							hasUnusedOwnSameRoutePublishWithResp = true
							break
						}
					}
				}
				continue
			}
			cands = append(cands, amqpPartialCandidate{mock: m, inBg: inBg, units: recUnits})
		}
	}
	addMocks(ownMocks, false)
	addMocks(bgMocks, true)

	// Retry up to 4 times if a concurrent goroutine claims our chosen unit
	// between snapshot and atomic commit (prevents TOCTOU double-consumption).
	for claimAttempt := 0; claimAttempt < 4; claimAttempt++ {
		totalUnconsumed := 0
		usedSnapshots := make([][]bool, len(cands))
		for ci, c := range cands {
			used := echo.getAMQPUnitUsed(echoEpoch, scopeKey, hasScope, genericUnitMockKey("", c.mock), c.inBg, len(c.units))
			usedSnapshots[ci] = used
			for _, u := range used {
				if !u {
					totalUnconsumed++
				}
			}
		}
		if totalUnconsumed == 0 {
			if hasUnusedOwnSameRoutePublishWithResp {
				return amqpNoReplyNotApplicable, nil, nil
			}
			noteGenericAMQPNoReplyExhausted(logger, mockDb)
			if liveHasHB {
				return amqpNoReplyExhausted, amqp091HeartbeatPayload(), nil
			}
			return amqpNoReplyExhausted, nil, nil
		}

		type chosenUnit struct {
			candIdx int
			unitIdx int
		}
		tentativeUsed := make([][]bool, len(cands))
		for ci := range cands {
			tentativeUsed[ci] = append([]bool(nil), usedSnapshots[ci]...)
		}
		chosen := make([]chosenUnit, 0, len(liveUnits))
		var chosenBindings []genericDynamicBinding
		var firstMatchedMock *models.Mock
		anyExhausted := false
		for _, lu := range liveUnits {
			if ctx != nil && ctx.Err() != nil {
				return amqpNoReplyNotApplicable, nil, nil
			}
			bestCI, bestUI := -1, -1
			bestUnclear := true
			bestUnclearCount := 0
			bestSameCh := false
			var bestBindings []genericDynamicBinding
			// Search own candidates completely BEFORE background candidates so a
			// background unit on the same channel never steals from unused own.
			// Within each group, app-made always beats unclear, fewer unclear
			// leaves wins, then same channel, then recorded order.
			for _, wantBg := range []bool{false, true} {
				for ci, c := range cands {
					if c.inBg != wantBg {
						continue
					}
					for ui, ru := range c.units {
						if tentativeUsed[ci][ui] {
							continue
						}
						opts := baseOpts
						opts.RecordedAt = c.mock.Spec.ReqTimestampMock
						sess := newDynamicMatchSession(ctx, opts, echo, scopeKey, hasScope)
						handled, v := matchAMQP091Frames(sess, ru.raw, lu.raw)
						if sess.aborted {
							return amqpNoReplyNotApplicable, nil, nil
						}
						if !handled || v.isRefused() {
							continue
						}
						if !genericFinalMayServe(mockDb, c.mock, [][]byte{lu.raw}, nil) {
							continue
						}
						sameCh := ru.channel == lu.channel
						better := bestCI == -1 ||
							(bestUnclear && !sess.anyUnclear) ||
							(bestUnclear == sess.anyUnclear && sess.unclearCount < bestUnclearCount) ||
							(bestUnclear == sess.anyUnclear && sess.unclearCount == bestUnclearCount && !bestSameCh && sameCh)
						if better {
							bestCI = ci
							bestUI = ui
							bestUnclear = sess.anyUnclear
							bestUnclearCount = sess.unclearCount
							bestSameCh = sameCh
							bestBindings = sess.bindings
							if !bestUnclear && bestSameCh {
								break
							}
						}
					}
					if bestCI != -1 && !bestUnclear && bestSameCh {
						break
					}
				}
				if bestCI != -1 {
					break
				}
			}
			if bestCI == -1 {
				// Refuse ONLY when an unused OWN publish unit of the same
				// exchange and routing key really differs on the closed list;
				// leftover unrelated routing keys, acks, or background units
				// keep the connection open with one notice.
				hasSameRouteOwn := false
				if lu.isPublish {
					for ci, c := range cands {
						if c.inBg {
							continue
						}
						for ui, ru := range c.units {
							if tentativeUsed[ci][ui] || !ru.isPublish {
								continue
							}
							if ru.exchange == lu.exchange && ru.routingKey == lu.routingKey {
								hasSameRouteOwn = true
								break
							}
						}
						if hasSameRouteOwn {
							break
						}
					}
				}
				if hasSameRouteOwn {
					return amqpNoReplyRefused, nil, nil
				}
				anyExhausted = true
				continue
			}
			tentativeUsed[bestCI][bestUI] = true
			chosen = append(chosen, chosenUnit{candIdx: bestCI, unitIdx: bestUI})
			chosenBindings = append(chosenBindings, bestBindings...)
			if firstMatchedMock == nil {
				firstMatchedMock = cands[bestCI].mock
			}
		}

		// Atomically claim all chosen units under echo.mu so concurrent calls
		// can never double-consume the same recorded publish unit.
		if len(chosen) > 0 {
			claims := make([]amqpUnitClaim, len(chosen))
			for i, ch := range chosen {
				c := cands[ch.candIdx]
				claims[i] = amqpUnitClaim{
					key:     amqpUnitMapKey(scopeKey, hasScope, genericUnitMockKey("", c.mock), c.inBg),
					total:   len(c.units),
					unitIdx: ch.unitIdx,
				}
			}
			if !echo.claimAMQPUnitsAtomic(echoEpoch, claims) {
				continue
			}
			touchedCands := make(map[int]bool, len(chosen))
			for _, ch := range chosen {
				touchedCands[ch.candIdx] = true
			}
			for ci := range touchedCands {
				c := cands[ci]
				if !echo.allAMQPUnitsUsed(echoEpoch, scopeKey, hasScope, genericUnitMockKey("", c.mock), c.inBg, len(c.units)) {
					continue
				}
				updatedMock := *c.mock
				updatedMock.TestModeInfo.IsFiltered = false
				updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
				if c.inBg {
					_ = consumeGenericMock(serving, mockDb, c.mock, &updatedMock, useOutsidePool, false)
					noteGenericBgServed(logger, mockDb, c.mock)
				} else {
					_ = consumeOwnAndRecordLive(serving, mockDb, c.mock, &updatedMock, useOutsidePool, outside, reqBuff, reqKey)
				}
				invalidateGenericStagedSnapshotForDB(mockDb)
			}
			if len(chosenBindings) > 0 {
				recordGenericDynamicBindings(mockDb, genericDynamicMatchOutcome{
					bindings:  chosenBindings,
					echoEpoch: echoEpoch,
					scopeKey:  scopeKey,
					hasScope:  hasScope,
				})
			}
			if firstMatchedMock != nil {
				stateServed(ctx, firstMatchedMock, reqBuff)
			}
		}

		if anyExhausted {
			noteGenericAMQPNoReplyExhausted(logger, mockDb)
		}
		var resp []models.Payload
		if firstMatchedMock != nil && len(firstMatchedMock.Spec.GenericResponses) > 0 {
			resp = make([]models.Payload, len(firstMatchedMock.Spec.GenericResponses))
			copy(resp, firstMatchedMock.Spec.GenericResponses)
		} else if liveHasHB {
			resp = amqp091HeartbeatPayload()
		}
		if anyExhausted && len(chosen) == 0 {
			return amqpNoReplyExhausted, resp, nil
		}
		return amqpNoReplyMatched, resp, firstMatchedMock
	}
	noteGenericAMQPNoReplyExhausted(logger, mockDb)
	if liveHasHB {
		return amqpNoReplyExhausted, amqp091HeartbeatPayload(), nil
	}
	return amqpNoReplyExhausted, nil, nil
}

func noteGenericAMQPNoReplyExhausted(logger *zap.Logger, db integrations.MockMemDb) {
	if logger == nil {
		return
	}
	st, _, _, hasScope := getGenericDynamicEcho(db)
	first := st == nil || !hasScope
	if st != nil && hasScope {
		st.mu.Lock()
		if !st.setAMQPNoReplyNoticed {
			st.setAMQPNoReplyNoticed = true
			first = true
		}
		st.mu.Unlock()
	}
	if first {
		logger.Info("generic: AMQP no-confirm publish/ack had no remaining recorded publish; kept connection open (one notice per test set)",
			zap.String("protocol", "amqp091"))
		return
	}
	logger.Debug("generic: AMQP no-confirm publish/ack had no remaining recorded publish; kept connection open",
		zap.String("protocol", "amqp091"))
}

// splitMQTTPublishUnits decomposes a coalesced MQTT stream (e.g.
// [P1, P2,..., PINGREQ] or [P1, P2]) into individual valid PUBLISH packet
// slices while noting any interleaved/trailing PINGREQ (0xC0 0x00) frames.
func splitMQTTPublishUnits(raw []byte) ([][]byte, bool, bool) {
	if len(raw) < 5 {
		return nil, false, false
	}
	pos := 0
	hasPingReq := false
	var units [][]byte
	for pos < len(raw) {
		if len(raw)-pos >= 2 && raw[pos] == 0xc0 && raw[pos+1] == 0x00 {
			hasPingReq = true
			pos += 2
			continue
		}
		span, ok := decodeMQTTPublishSpan(raw[pos:])
		if !ok {
			return nil, false, false
		}
		units = append(units, raw[pos:pos+span])
		pos += span
	}
	return units, hasPingReq, len(units) > 0
}

// splitMQTTPubAckResponses decomposes a recorded binary response made strictly
// of MQTT PUBACK (0x40 0x02 <id_hi> <id_lo>) packets into one slice per ack.
func splitMQTTPubAckResponses(resps []models.Payload) ([][]byte, bool) {
	raw, ok := recordedPayloadsBytes(resps, maxGenericDynamicValBytes)
	if !ok || len(raw) < 4 || len(raw)%4 != 0 {
		return nil, false
	}
	acks := make([][]byte, 0, len(raw)/4)
	for pos := 0; pos < len(raw); pos += 4 {
		if raw[pos] != 0x40 || raw[pos+1] != 0x02 {
			return nil, false
		}
		acks = append(acks, raw[pos:pos+4])
	}
	return acks, len(acks) > 0
}

// splitSTOMPSendUnits decomposes a coalesced STOMP write ([S1, S2,...]) into
// individual valid SEND frame byte slices.
func splitSTOMPSendUnits(raw []byte) ([][]byte, bool) {
	pos := 0
	var units [][]byte
	for pos < len(raw) {
		for pos < len(raw) && (raw[pos] == '\n' || raw[pos] == '\r') {
			pos++
		}
		if pos >= len(raw) {
			break
		}
		rem := raw[pos:]
		var hdrStart int
		switch {
		case bytes.HasPrefix(rem, []byte("SEND\n")):
			hdrStart = 5
		case bytes.HasPrefix(rem, []byte("SEND\r\n")):
			hdrStart = 6
		default:
			return nil, false
		}
		hdrBytes, afterSep, sepOK := splitSTOMPHeaderBody(rem[hdrStart:])
		if !sepOK {
			return nil, false
		}
		sepOff := len(rem) - len(afterSep)
		contentLen := -1
		for scan := hdrBytes; len(scan) > 0; {
			var line []byte
			if nl := bytes.IndexByte(scan, '\n'); nl >= 0 {
				line = scan[:nl]
				scan = scan[nl+1:]
			} else {
				line = scan
				scan = nil
			}
			if len(line) > 0 && line[len(line)-1] == '\r' {
				line = line[:len(line)-1]
			}
			if colon := bytes.IndexByte(line, ':'); colon > 0 {
				name := string(line[:colon])
				val := strings.TrimSpace(string(line[colon+1:]))
				if strings.EqualFold(name, "content-length") && isPlainNumericWord(val) {
					if n, err := strconv.Atoi(val); err == nil && n >= 0 {
						contentLen = n
					}
				}
			}
		}
		var frameEnd int
		if contentLen >= 0 {
			if contentLen >= len(afterSep) || afterSep[contentLen] != 0x00 {
				return nil, false
			}
			frameEnd = sepOff + contentLen + 1
		} else {
			nul := bytes.IndexByte(afterSep, 0x00)
			if nul < 0 {
				return nil, false
			}
			frameEnd = sepOff + nul + 1
		}
		unit := rem[:frameEnd]
		if _, ok := parseSTOMPSendFrame(unit); !ok {
			return nil, false
		}
		units = append(units, unit)
		pos += frameEnd
	}
	return units, len(units) > 0
}

func isMQTTResponsePingRespOrEmpty(resps []models.Payload) bool {
	if len(resps) == 0 {
		return true
	}
	raw, ok := recordedPayloadsBytes(resps, 64)
	if !ok || len(raw) == 0 {
		return true
	}
	if len(raw)%2 != 0 {
		return false
	}
	for i := 0; i < len(raw); i += 2 {
		if raw[i] != 0xd0 || raw[i+1] != 0x00 {
			return false
		}
	}
	return true
}

func bytesPayload(b []byte) []models.Payload {
	if len(b) == 0 {
		return nil
	}
	return []models.Payload{{
		Origin: models.FromServer,
		Message: []models.OutputBinary{{
			Type: "binary",
			Data: base64.StdEncoding.EncodeToString(b),
		}},
	}}
}

func noteGenericMQTTNoReplyExhausted(logger *zap.Logger, db integrations.MockMemDb, proto string) {
	if logger == nil {
		return
	}
	st, _, _, hasScope := getGenericDynamicEcho(db)
	first := st == nil || !hasScope
	if st != nil && hasScope {
		st.mu.Lock()
		if !st.setMQTTNoReplyNoticed {
			st.setMQTTNoReplyNoticed = true
			first = true
		}
		st.mu.Unlock()
	}
	if first {
		logger.Info("generic: joined broker publish had no remaining recorded publish; kept connection open (one notice per test set)",
			zap.String("protocol", proto))
		return
	}
	logger.Debug("generic: joined broker publish had no remaining recorded publish; kept connection open",
		zap.String("protocol", proto))
}

// tryMatchMQTTOrSTOMPJoinedPublish matches single or coalesced live MQTT
// PUBLISH / STOMP SEND writes against unclaimed units inside joined
// multi-publish recordings ([P1, P2,..., PINGREQ] -> PINGRESP,
// [P1, P2] -> [A1, A2], or [S1, S2]), strictly enforcing the closed-list
// publish judge on each unit and claiming each recorded unit at most once.
func tryMatchMQTTOrSTOMPJoinedPublish(
	ctx context.Context,
	logger *zap.Logger,
	reqBuff [][]byte,
	reqKey uint64,
	serving, mockDb integrations.MockMemDb,
	ownMocks, bgMocks []*models.Mock,
	baseOpts dynamicval.Options,
	useOutsidePool, outside bool,
) (amqpNoReplyOutcome, []models.Payload) {
	total := totalBytes(reqBuff)
	if total < 5 || total > maxGenericDynamicValBytes {
		return amqpNoReplyNotApplicable, nil
	}
	liveRaw := joinChunksBounded(reqBuff, total)
	protoKind := 0 // 1=MQTT, 2=STOMP
	var liveUnits [][]byte
	liveHasPingReq := false
	if u, hasPing, ok := splitMQTTPublishUnits(liveRaw); ok {
		protoKind = 1
		liveUnits = u
		liveHasPingReq = hasPing
	} else if u, ok := splitSTOMPSendUnits(liveRaw); ok {
		protoKind = 2
		liveUnits = u
	}
	if protoKind == 0 || len(liveUnits) == 0 {
		return amqpNoReplyNotApplicable, nil
	}

	allLiveNoReply := true
	if protoKind == 1 {
		for _, lu := range liveUnits {
			if pkt, ok := parseMQTTPublishPacket(lu); !ok || pkt.qos > 0 {
				allLiveNoReply = false
				break
			}
		}
	} else {
		for _, lu := range liveUnits {
			f, ok := parseSTOMPSendFrame(lu)
			if !ok {
				allLiveNoReply = false
				break
			}
			for _, h := range f.headers {
				if strings.EqualFold(h.name, "receipt") {
					allLiveNoReply = false
					break
				}
			}
			if !allLiveNoReply {
				break
			}
		}
	}

	type joinedCand struct {
		mock       *models.Mock
		inBg       bool
		crossTest  bool
		units      [][]byte
		unitAcks   [][]byte
		emptyReply bool
	}
	echo, echoEpoch, scopeKey, hasScope := getGenericDynamicEcho(mockDb)
	var cands []joinedCand
	seenNames := make(map[string]struct{}, 16)
	addCand := func(m *models.Mock, inBg, crossTest bool) {
		if m == nil || len(m.Spec.GenericRequests) == 0 {
			return
		}
		if m.Name != "" {
			if _, dup := seenNames[m.Name]; dup {
				return
			}
			seenNames[m.Name] = struct{}{}
		}
		rp := echo.getOrPrepareCandidate(m, echoEpoch)
		if rp == nil || len(rp.raw) < 5 {
			return
		}
		var recUnits [][]byte
		var ok bool
		if protoKind == 1 {
			recUnits, _, ok = splitMQTTPublishUnits(rp.raw)
		} else {
			recUnits, ok = splitSTOMPSendUnits(rp.raw)
		}
		minUnits := 2
		isNoReplyBg := inBg && allLiveNoReply &&
			((protoKind == 1 && isMQTTResponsePingRespOrEmpty(m.Spec.GenericResponses)) ||
				(protoKind == 2 && isMQTTResponsePingRespOrEmpty(m.Spec.GenericResponses)))
		if !crossTest && (len(liveUnits) >= 2 || isNoReplyBg) {
			// Reverse gluing: singly-recorded own/bg publishes ([P1], [P2] or
			// [S1], [S2]) arriving coalesced ([P1, P2] or [S1, S2]) at replay,
			// or single-unit background no-reply QoS 0 / STOMP publishes.
			minUnits = 1
		}
		if !ok || len(recUnits) < minUnits {
			return
		}
		if crossTest {
			// Cross-test lookup is ONLY for joined QoS 0 / no-reply recordings
			// where multiple tests' publishes were batched before one broker
			// PINGRESP in test 1's recording.
			if !allLiveNoReply {
				return
			}
			if protoKind == 1 && !isMQTTResponsePingRespOrEmpty(m.Spec.GenericResponses) {
				return
			}
			if protoKind == 2 && len(m.Spec.GenericResponses) > 0 {
				return
			}
		}
		var acks [][]byte
		emptyReply := false
		if protoKind == 1 {
			if a, okA := splitMQTTPubAckResponses(m.Spec.GenericResponses); okA && len(a) == len(recUnits) {
				acks = a
			} else if isMQTTResponsePingRespOrEmpty(m.Spec.GenericResponses) {
				emptyReply = true
			}
		} else if len(m.Spec.GenericResponses) == 0 {
			emptyReply = true
		}
		cands = append(cands, joinedCand{
			mock:       m,
			inBg:       inBg,
			crossTest:  crossTest,
			units:      recUnits,
			unitAcks:   acks,
			emptyReply: emptyReply,
		})
	}
	prefix := "mqtt:"
	protoLabel := "mqtt"
	if protoKind == 2 {
		prefix = "stomp:"
		protoLabel = "stomp"
	}

	// hasUnusedOwnPublish checks ALL unused ownMocks (including 1-unit
	// publishes not eligible for joined splitting): when targetFilter is
	// non-empty, checks whether any unused own unit targets targetFilter; when
	// targetFilter is empty, checks whether ANY unused own MQTT/STOMP publish
	// exists at all (so an exhausted or cross-test joined mock elsewhere in the
	// set never swallows a changed topic/destination or business regression on
	// an unused own publish).
	hasUnusedOwnPublish := func(targetFilter string) bool {
		for _, m := range ownMocks {
			if m == nil || len(m.Spec.GenericRequests) == 0 {
				continue
			}
			rp := echo.getOrPrepareCandidate(m, echoEpoch)
			if rp == nil || len(rp.raw) < 5 {
				continue
			}
			var recUnits [][]byte
			var ok bool
			if protoKind == 1 {
				recUnits, _, ok = splitMQTTPublishUnits(rp.raw)
			} else {
				recUnits, ok = splitSTOMPSendUnits(rp.raw)
			}
			if !ok || len(recUnits) == 0 {
				continue
			}
			var used []bool
			if len(recUnits) >= 2 {
				shared := allLiveNoReply && ((protoKind == 1 && isMQTTResponsePingRespOrEmpty(m.Spec.GenericResponses)) ||
					(protoKind == 2 && len(m.Spec.GenericResponses) == 0))
				used = echo.getAMQPUnitUsed(echoEpoch, scopeKey, hasScope, genericUnitMockKey(prefix, m), shared, len(recUnits))
			}
			for ui, ru := range recUnits {
				if ui < len(used) && used[ui] {
					continue
				}
				if targetFilter == "" {
					return true
				}
				if _, rt, okT := extractStrictWriteTarget(ru); okT && rt == targetFilter {
					return true
				}
			}
		}
		return false
	}

	for _, m := range ownMocks {
		addCand(m, false, false)
	}
	for _, m := range bgMocks {
		addCand(m, true, false)
	}
	if allLiveNoReply && mockDb != nil && !hasUnusedOwnPublish("") {
		root := unwrapGenericBaseDB(mockDb)
		for _, m := range echo.getCrossTestNoReplyPublishes(echoEpoch, root) {
			if m == nil || (m.Name != "" && echo.isWholeOwnConsumed(echoEpoch, m.Name)) {
				continue
			}
			addCand(m, false, true)
			if len(cands) >= 128 {
				break
			}
		}
	}
	if len(cands) == 0 {
		return amqpNoReplyNotApplicable, nil
	}

	candShared := func(c joinedCand) bool {
		// Joined no-reply MQTT/STOMP recordings may span multiple tests in one
		// batched recording ([P1,P2,P3,PINGREQ] -> PINGRESP), so share their
		// claim bitmap across the staged set so Test 1's claim is visible to
		// Tests 2 and 3 (each recorded publish claimed at most once). Single-
		// unit own mocks stay scoped to the open test.
		return c.inBg || c.crossTest || (c.emptyReply && len(c.units) >= 2)
	}
	candUnitKey := func(c joinedCand) string {
		return amqpUnitMapKey(scopeKey, hasScope, genericUnitMockKey(prefix, c.mock), candShared(c))
	}
	candUsed := func(c joinedCand) []bool {
		return echo.getAMQPUnitUsed(echoEpoch, scopeKey, hasScope, genericUnitMockKey(prefix, c.mock), candShared(c), len(c.units))
	}

	// anyCandHasTarget reports whether any joined candidate unit (consumed or
	// unconsumed) carried liveTarget so an unrelated joined mock elsewhere in
	// the set can never swallow a changed topic/destination as exhausted.
	anyCandHasTarget := func(liveTarget string) bool {
		if liveTarget == "" {
			return false
		}
		for _, c := range cands {
			for _, ru := range c.units {
				if _, rt, okT := extractStrictWriteTarget(ru); okT && rt == liveTarget {
					return true
				}
			}
		}
		return false
	}

	allLiveTargetsInCands := func() bool {
		for _, lu := range liveUnits {
			_, lt, okT := extractStrictWriteTarget(lu)
			if !okT || !anyCandHasTarget(lt) {
				return false
			}
		}
		return true
	}

	// allLiveUnitsMatchAnyCandUnit verifies that every live unit's full payload
	// (not just its topic/destination) matches at least one recorded candidate
	// unit under strict write matching so an exhausted joined recording never
	// silently swallows a changed tenant/status payload on the same topic.
	allLiveUnitsMatchAnyCandUnit := func() bool {
		for _, lu := range liveUnits {
			if ctx != nil && ctx.Err() != nil {
				return false
			}
			livePrep := getOrPrepareLivePayload(ctx, lu)
			if livePrep == nil {
				return false
			}
			unitMatched := false
			for _, c := range cands {
				for _, ru := range c.units {
					opts := baseOpts
					opts.RecordedAt = c.mock.Spec.ReqTimestampMock
					sess := newDynamicMatchSession(ctx, opts, echo, scopeKey, hasScope)
					if len(c.mock.Noise) > 0 {
						sess.noiseChecker = util.NewNoiseChecker(c.mock.Noise)
					}
					recPrep := prepareGenericPayload(ru, false)
					var handled bool
					var v genericMatchVerdict
					if protoKind == 1 {
						handled, v = matchMQTTPublishPayloadsWithPrep(sess, recPrep, livePrep)
					} else {
						handled, v = matchSTOMPSendPayloadsWithPrep(sess, recPrep, livePrep)
					}
					if sess.aborted {
						return false
					}
					if handled && !v.isRefused() {
						unitMatched = true
						break
					}
				}
				if unitMatched {
					break
				}
			}
			if !unitMatched {
				return false
			}
		}
		return true
	}

	for claimAttempt := 0; claimAttempt < 4; claimAttempt++ {
		totalUnconsumed := 0
		usedSnaps := make([][]bool, len(cands))
		for ci, c := range cands {
			u := candUsed(c)
			usedSnaps[ci] = u
			for _, used := range u {
				if !used {
					totalUnconsumed++
				}
			}
		}
		if totalUnconsumed == 0 {
			if allLiveNoReply && !hasUnusedOwnPublish("") && allLiveTargetsInCands() {
				if !allLiveUnitsMatchAnyCandUnit() {
					return amqpNoReplyRefused, nil
				}
				noteGenericMQTTNoReplyExhausted(logger, mockDb, protoLabel)
				if protoKind == 1 && liveHasPingReq {
					return amqpNoReplyExhausted, bytesPayload([]byte{0xd0, 0x00})
				}
				return amqpNoReplyExhausted, nil
			}
			return amqpNoReplyNotApplicable, nil
		}

		type chosenUnit struct {
			candIdx int
			unitIdx int
		}
		tentative := make([][]bool, len(cands))
		for ci := range cands {
			tentative[ci] = append([]bool(nil), usedSnaps[ci]...)
		}
		chosen := make([]chosenUnit, 0, len(liveUnits))
		var chosenBindings []genericDynamicBinding
		var combinedAckBytes []byte
		anyRefusedOwnTarget := false

		for _, lu := range liveUnits {
			if ctx != nil && ctx.Err() != nil {
				return amqpNoReplyNotApplicable, nil
			}
			livePrep := getOrPrepareLivePayload(ctx, lu)
			_, liveTarget, _ := extractStrictWriteTarget(lu)
			bestCI, bestUI := -1, -1
			bestUnclear := true
			bestUnclearCount := 0
			var bestBindings []genericDynamicBinding
			// Tier order: own -> bg -> cross-test QoS 0.
			for tier := 0; tier < 3; tier++ {
				for ci, c := range cands {
					cTier := 0
					if c.crossTest {
						cTier = 2
					} else if c.inBg {
						cTier = 1
					}
					if cTier != tier {
						continue
					}
					for ui, ru := range c.units {
						if tentative[ci][ui] {
							continue
						}
						opts := baseOpts
						opts.RecordedAt = c.mock.Spec.ReqTimestampMock
						sess := newDynamicMatchSession(ctx, opts, echo, scopeKey, hasScope)
						if len(c.mock.Noise) > 0 {
							sess.noiseChecker = util.NewNoiseChecker(c.mock.Noise)
						}
						recPrep := prepareGenericPayload(ru, false)
						var handled bool
						var v genericMatchVerdict
						if protoKind == 1 {
							handled, v = matchMQTTPublishPayloadsWithPrep(sess, recPrep, livePrep)
						} else {
							handled, v = matchSTOMPSendPayloadsWithPrep(sess, recPrep, livePrep)
						}
						if sess.aborted {
							return amqpNoReplyNotApplicable, nil
						}
						if !handled || v.isRefused() {
							continue
						}
						if !genericFinalMayServe(mockDb, c.mock, [][]byte{lu}, nil) {
							continue
						}
						better := bestCI == -1 ||
							(bestUnclear && !sess.anyUnclear) ||
							(bestUnclear == sess.anyUnclear && sess.unclearCount < bestUnclearCount)
						if better {
							bestCI = ci
							bestUI = ui
							bestUnclear = sess.anyUnclear
							bestUnclearCount = sess.unclearCount
							bestBindings = sess.bindings
							if !bestUnclear {
								break
							}
						}
					}
					if bestCI != -1 && !bestUnclear {
						break
					}
				}
				if bestCI != -1 {
					break
				}
			}
			if bestCI == -1 {
				// If no joined candidate even targets liveTarget and this is a
				// single live unit, let normal matching / refused-prose cursor
				// handle it rather than swallowing or short-circuiting.
				targetInCands := anyCandHasTarget(liveTarget)
				if !targetInCands && len(liveUnits) == 1 {
					return amqpNoReplyNotApplicable, nil
				}
				// Multi-unit coalesced writes MUST match atomically (never
				// partially consume unit 1 while silently dropping unit 2).
				if len(liveUnits) >= 2 || !targetInCands || !allLiveNoReply || hasUnusedOwnPublish("") {
					return amqpNoReplyRefused, nil
				}
				// Check whether any remaining unused OWN or cross-test unit on
				// the same target really differed (so PAID -> REFUNDED is
				// refused instead of silently ignored).
				for ci, c := range cands {
					if c.inBg {
						continue
					}
					for ui, ru := range c.units {
						if tentative[ci][ui] {
							continue
						}
						if _, rt, okT := extractStrictWriteTarget(ru); okT && rt == liveTarget {
							anyRefusedOwnTarget = true
							break
						}
					}
					if anyRefusedOwnTarget {
						break
					}
				}
				if anyRefusedOwnTarget && !allLiveUnitsMatchAnyCandUnit() {
					return amqpNoReplyRefused, nil
				}
				continue
			}
			tentative[bestCI][bestUI] = true
			chosen = append(chosen, chosenUnit{candIdx: bestCI, unitIdx: bestUI})
			chosenBindings = append(chosenBindings, bestBindings...)
			if c := cands[bestCI]; len(c.unitAcks) == len(c.units) {
				combinedAckBytes = append(combinedAckBytes, c.unitAcks[bestUI]...)
			} else if len(c.units) == 1 && !c.emptyReply && len(c.mock.Spec.GenericResponses) > 0 {
				if rawResp, okResp := recordedPayloadsBytes(c.mock.Spec.GenericResponses, maxGenericDynamicValBytes); okResp && len(rawResp) > 0 {
					combinedAckBytes = append(combinedAckBytes, rawResp...)
				}
			}
		}

		if len(chosen) == 0 {
			allLiveTargetsHaveBgNoReply := len(liveUnits) > 0
			for _, lu := range liveUnits {
				_, lt, okLT := extractStrictWriteTarget(lu)
				if !okLT || lt == "" {
					allLiveTargetsHaveBgNoReply = false
					break
				}
				found := false
				for _, c := range cands {
					if !c.inBg || !c.emptyReply {
						continue
					}
					for _, ru := range c.units {
						if _, rt, okRT := extractStrictWriteTarget(ru); okRT && rt == lt {
							found = true
							break
						}
					}
					if found {
						break
					}
				}
				if !found {
					allLiveTargetsHaveBgNoReply = false
					break
				}
			}
			if allLiveNoReply && !hasUnusedOwnPublish("") && allLiveTargetsInCands() && (allLiveUnitsMatchAnyCandUnit() || allLiveTargetsHaveBgNoReply) {
				noteGenericMQTTNoReplyExhausted(logger, mockDb, protoLabel)
				if protoKind == 1 && liveHasPingReq {
					return amqpNoReplyExhausted, bytesPayload([]byte{0xd0, 0x00})
				}
				return amqpNoReplyExhausted, nil
			}
			return amqpNoReplyRefused, nil
		}

		claims := make([]amqpUnitClaim, len(chosen))
		for i, ch := range chosen {
			c := cands[ch.candIdx]
			claims[i] = amqpUnitClaim{
				key:     candUnitKey(c),
				total:   len(c.units),
				unitIdx: ch.unitIdx,
			}
		}
		if !echo.claimAMQPUnitsAtomic(echoEpoch, claims) {
			continue
		}
		touched := make(map[int]bool, len(chosen))
		for _, ch := range chosen {
			touched[ch.candIdx] = true
		}
		for ci := range touched {
			c := cands[ci]
			if c.crossTest {
				continue
			}
			if !echo.allAMQPUnitsUsed(echoEpoch, scopeKey, hasScope, genericUnitMockKey(prefix, c.mock), candShared(c), len(c.units)) {
				continue
			}
			updatedMock := *c.mock
			updatedMock.TestModeInfo.IsFiltered = false
			updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
			if c.inBg {
				_ = consumeGenericMock(serving, mockDb, c.mock, &updatedMock, useOutsidePool, false)
				noteGenericBgServed(logger, mockDb, c.mock)
			} else {
				_ = consumeOwnAndRecordLive(serving, mockDb, c.mock, &updatedMock, useOutsidePool, outside, reqBuff, reqKey)
			}
			invalidateGenericStagedSnapshotForDB(mockDb)
		}
		if len(chosenBindings) > 0 {
			recordGenericDynamicBindings(mockDb, genericDynamicMatchOutcome{
				bindings:  chosenBindings,
				echoEpoch: echoEpoch,
				scopeKey:  scopeKey,
				hasScope:  hasScope,
			})
		}
		first := cands[chosen[0].candIdx]
		stateServed(ctx, first.mock, reqBuff)
		if protoKind == 1 && liveHasPingReq {
			combinedAckBytes = append(combinedAckBytes, 0xd0, 0x00)
		}
		if len(combinedAckBytes) > 0 {
			return amqpNoReplyMatched, bytesPayload(combinedAckBytes)
		}
		if first.emptyReply {
			return amqpNoReplyMatched, nil
		}
		resp := make([]models.Payload, len(first.mock.Spec.GenericResponses))
		copy(resp, first.mock.Spec.GenericResponses)
		return amqpNoReplyMatched, resp
	}
	return amqpNoReplyNotApplicable, nil
}

func noteGenericLastDoorServe(logger *zap.Logger, db integrations.MockMemDb, mockName string) {
	if logger == nil {
		return
	}
	st, _, _, hasScope := getGenericDynamicEcho(db)
	first := st == nil || !hasScope
	if st != nil && hasScope {
		st.mu.Lock()
		if !st.setLastDoorNoticed {
			st.setLastDoorNoticed = true
			first = true
		}
		st.mu.Unlock()
	}
	if first {
		logger.Info("generic: served via last-door fallback (no closed-list refusal against released candidate; one notice per test set)",
			zap.String("mock", mockName),
			zap.String("protocol", "generic"))
		return
	}
	logger.Debug("generic: served via last-door fallback",
		zap.String("mock", mockName),
		zap.String("protocol", "generic"))
}

func noteGenericSpentBgRepeat(logger *zap.Logger, db integrations.MockMemDb, mockName string) {
	if logger == nil {
		return
	}
	st, _, _, hasScope := getGenericDynamicEcho(db)
	first := st == nil || !hasScope
	if st != nil && hasScope {
		st.mu.Lock()
		if !st.setSpentBgNoticed {
			st.setSpentBgNoticed = true
			first = true
		}
		st.mu.Unlock()
	}
	if first {
		logger.Info("generic: repeated last start-up/background recording (one notice per test set)",
			zap.String("mock", mockName),
			zap.String("protocol", "generic"))
		return
	}
	logger.Debug("generic: repeated last start-up/background recording",
		zap.String("mock", mockName),
		zap.String("protocol", "generic"))
}

// unwrapCassandraV5Frames detects one or more uncompressed Cassandra native
// protocol v5 framed segments (6-byte header: 17-bit length + 1-bit
// is_self_contained + 24-bit CRC24, payload, 4-byte CRC32) whose payloads are
// valid CQL v5 frames (version byte 0x05), and returns the concatenated inner
// CQL v5 frame bytes.
func unwrapCassandraV5Frames(raw []byte) ([]byte, bool) {
	if len(raw) < 19 { // 6 hdr + >=9 CQL frame + 4 crc32
		return nil, false
	}
	pos := 0
	var inner []byte
	segs := 0
	for pos < len(raw) {
		if len(raw)-pos < 19 {
			return nil, false
		}
		hdr24 := uint32(raw[pos]) | uint32(raw[pos+1])<<8 | uint32(raw[pos+2])<<16
		// Bits 18..23 must be zero padding per Cassandra native protocol v5 spec.
		if hdr24>>18 != 0 {
			return nil, false
		}
		payloadLen := int(hdr24 & 0x1ffff)
		if payloadLen < 9 || pos+6+payloadLen+4 > len(raw) {
			return nil, false
		}
		payload := raw[pos+6 : pos+6+payloadLen]
		// Validate payload consists of 1+ structurally valid CQL v5 request envelopes.
		if !isConcatenatedCQLV5Envelopes(payload) {
			return nil, false
		}
		inner = append(inner, payload...)
		pos += 6 + payloadLen + 4
		segs++
	}
	return inner, segs > 0 && len(inner) >= 9
}

func isConcatenatedCQLV5Envelopes(b []byte) bool {
	pos := 0
	count := 0
	for pos < len(b) {
		if len(b)-pos < 9 {
			return false
		}
		if b[pos] != 0x05 {
			return false
		}
		if b[pos+1]&^0x0f != 0 {
			return false
		}
		op := b[pos+4]
		switch op {
		case 0x01, 0x05, 0x07, 0x09, 0x0a, 0x0b, 0x0d, 0x0f:
		default:
			return false
		}
		bodyLen := binary.BigEndian.Uint32(b[pos+5 : pos+9])
		if uint64(bodyLen)+9 > uint64(len(b)-pos) {
			return false
		}
		pos += 9 + int(bodyLen)
		count++
	}
	return count > 0
}

// parseCQLStartupMap parses a Cassandra native protocol v3..v5 STARTUP frame
// (opcode 0x01, bare or unwrapped v5 segment) into its string map.
func parseCQLStartupMap(raw []byte) (map[string]string, []string, bool) {
	cql := raw
	if inner, ok := unwrapCassandraV5Frames(raw); ok {
		cql = inner
	}
	op, ok := parseCassandraRequestOpcode(cql)
	if !ok || op != 0x01 || len(cql) < 11 {
		return nil, nil, false
	}
	body := cql[9:]
	count := int(binary.BigEndian.Uint16(body[0:2]))
	pos := 2
	out := make(map[string]string, count)
	order := make([]string, 0, count)
	for i := 0; i < count; i++ {
		if len(body)-pos < 2 {
			return nil, nil, false
		}
		kLen := int(binary.BigEndian.Uint16(body[pos : pos+2]))
		pos += 2
		if len(body)-pos < kLen+2 {
			return nil, nil, false
		}
		k := string(body[pos : pos+kLen])
		pos += kLen
		vLen := int(binary.BigEndian.Uint16(body[pos : pos+2]))
		pos += 2
		if len(body)-pos < vLen {
			return nil, nil, false
		}
		v := string(body[pos : pos+vLen])
		pos += vLen
		out[k] = v
		order = append(order, k)
	}
	if pos != len(body) {
		return nil, nil, false
	}
	return out, order, true
}

// matchCQLStartupMap compares two Cassandra STARTUP frames ignoring string-map
// entry order (gocql iterates Go maps in random order).
func matchCQLStartupMap(sess *dynamicMatchSession, recRaw, liveRaw []byte) (bool, genericMatchVerdict) {
	rMap, rOrder, rOK := parseCQLStartupMap(recRaw)
	if !rOK {
		return false, genericMatchVerdict{}
	}
	lMap, lOrder, lOK := parseCQLStartupMap(liveRaw)
	if !lOK {
		return false, genericMatchVerdict{}
	}
	if len(rMap) != len(lMap) {
		return true, refuseGeneric(reasonKeyMismatch, "cql_startup_map")
	}
	probe := sess.clone()
	sortedKeys := make([]string, 0, len(rMap))
	for k := range rMap {
		sortedKeys = append(sortedKeys, k)
	}
	slices.Sort(sortedKeys)
	for _, k := range sortedKeys {
		rv := rMap[k]
		lv, exists := lMap[k]
		if !exists {
			return true, refuseGeneric(reasonKeyMismatch, k)
		}
		if rv == lv {
			continue
		}
		if v := probe.matchDynamicValue(k, rv, lv); v.isRefused() {
			return true, v
		}
	}
	reordered := false
	for i := range rOrder {
		if rOrder[i] != lOrder[i] {
			reordered = true
			break
		}
	}
	if reordered {
		probe.usedArrayReorder = true
	}
	sess.adopt(probe)
	if probe.anyUnclear {
		return true, unclearVerdict(probe.unclearField)
	}
	return true, appMadeVerdict()
}

// extractCassandraStreamID returns the 16-bit stream ID from a bare CQL v3..v5
// frame or the first frame inside a Cassandra v5 segment for tie-breaking.
func extractCassandraStreamID(raw []byte) (int16, bool) {
	cql := raw
	if inner, ok := unwrapCassandraV5Frames(raw); ok {
		cql = inner
	}
	if _, ok := parseCassandraRequestOpcode(cql); !ok {
		return 0, false
	}
	return int16(binary.BigEndian.Uint16(cql[2:4])), true
}

// extractLDAPMessageID extracts the BER INTEGER messageID from an RFC 4511
// LDAPv3 request envelope for tie-breaking among equal fits.
func extractLDAPMessageID(raw []byte) (int, bool) {
	if _, ok := parseLDAPBERRequestOp(raw); !ok {
		return 0, false
	}
	_, pos, ok := parseBERLength(raw, 1)
	if !ok || pos >= len(raw) || raw[pos] != 0x02 {
		return 0, false
	}
	idLen, idStart, ok := parseBERLength(raw, pos+1)
	if !ok || idLen < 1 || idLen > 4 || idStart+idLen > len(raw) {
		return 0, false
	}
	val := 0
	for i := 0; i < idLen; i++ {
		val = (val << 8) | int(raw[idStart+i])
	}
	return val, true
}

// extractAMQP091TieBreakIDs extracts the primary channel, delivery tag (if
// basic.ack/nack/reject), and correlation_id (if basic content header) from an
// AMQP 0-9-1 frame sequence for tie-breaking among equal fits.
func extractAMQP091TieBreakIDs(raw []byte) (ch uint16, hasCh bool, delivTag uint64, hasTag bool, corrID string) {
	frames, ok := parseAMQP091Frames(raw)
	if !ok {
		frames = parseLeadingAMQP091Frames(raw)
	}
	for _, f := range frames {
		if f.frameType == 8 {
			continue
		}
		if !hasCh && f.channel != 0 {
			ch = f.channel
			hasCh = true
		}
		if f.frameType == 1 && !hasTag && len(f.payload) >= 12 {
			method := binary.BigEndian.Uint32(f.payload[0:4])
			if method == (60<<16)|80 || method == (60<<16)|90 || method == (60<<16)|120 {
				delivTag = binary.BigEndian.Uint64(f.payload[4:12])
				hasTag = true
			}
		}
		if f.frameType == 2 && corrID == "" && len(f.payload) >= 14 {
			if binary.BigEndian.Uint16(f.payload[0:2]) == 60 {
				corrID = extractAMQP091CorrelationID(f.payload[12:])
			}
		}
	}
	return ch, hasCh, delivTag, hasTag, corrID
}

func extractAMQP091CorrelationID(props []byte) string {
	if len(props) < 2 {
		return ""
	}
	flags := binary.BigEndian.Uint16(props[0:2])
	if flags&(1<<10) == 0 {
		return ""
	}
	pos := 2
	skipShortStr := func() bool {
		if pos >= len(props) {
			return false
		}
		n := int(props[pos])
		pos++
		if pos+n > len(props) {
			return false
		}
		pos += n
		return true
	}
	if flags&(1<<15) != 0 && !skipShortStr() { // content-type
		return ""
	}
	if flags&(1<<14) != 0 && !skipShortStr() { // content-encoding
		return ""
	}
	if flags&(1<<13) != 0 { // headers table
		if pos+4 > len(props) {
			return ""
		}
		n := int(binary.BigEndian.Uint32(props[pos : pos+4]))
		pos += 4
		if pos+n > len(props) {
			return ""
		}
		pos += n
	}
	if flags&(1<<12) != 0 { // delivery-mode
		pos++
	}
	if flags&(1<<11) != 0 { // priority
		pos++
	}
	if pos >= len(props) {
		return ""
	}
	n := int(props[pos])
	pos++
	if pos+n > len(props) {
		return ""
	}
	return string(props[pos : pos+n])
}

// fitIDMatchScore computes a non-negative tie-breaking score for
// preferring a recording that shares the live call's protocol-level tie-back
// ID (AMQP channel / correlation_id / delivery_tag, Cassandra stream ID, or
// LDAP message ID) among otherwise equal fits.
func fitIDMatchScore(recRaw, liveRaw []byte) int {
	if len(recRaw) < 7 || len(liveRaw) < 7 {
		return 0
	}
	score := 0
	if rCh, rHasCh, rTag, rHasTag, rCorr := extractAMQP091TieBreakIDs(recRaw); rHasCh || rHasTag || rCorr != "" {
		lCh, lHasCh, lTag, lHasTag, lCorr := extractAMQP091TieBreakIDs(liveRaw)
		if rHasCh && lHasCh && rCh == lCh {
			score += 4
		}
		if rCorr != "" && lCorr != "" && rCorr == lCorr {
			score += 2
		}
		if rHasTag && lHasTag && rTag == lTag {
			score += 2
		}
		return score
	}
	if rStream, rOK := extractCassandraStreamID(recRaw); rOK {
		if lStream, lOK := extractCassandraStreamID(liveRaw); lOK && rStream == lStream {
			return 4
		}
		return 0
	}
	if rMsgID, rOK := extractLDAPMessageID(recRaw); rOK {
		if lMsgID, lOK := extractLDAPMessageID(liveRaw); lOK && rMsgID == lMsgID {
			return 4
		}
	}
	return 0
}

// isGenericBinaryReadRequest recognizes read-only binary protocol exchanges,
// connection handshakes, and keep-alives so Door (b) repeats their last answer
// instead of refusing:
// - LDAP BindRequest (0x60) & SearchRequest (0x63)
// - Cassandra CQL STARTUP (0x01), OPTIONS (0x05), PREPARE (0x09), REGISTER
// (0x0b), AUTH_RESPONSE (0x0f), and QUERY (0x07) SELECT (bare or v5)
// - Memcached binary protocol GET/GETQ/GETK/GETKQ (magic 0x80)
// - Neo4j Bolt magic handshake, HELLO (0x01), LOGON (0x6a), RESET (0x0f),
// PULL (0x3f), ROUTE (0x66), and read-only MATCH RUN (0x10)
// - SQL Server TDS PreLogin (0x12), Login7 (0x10), Attention (0x06), and
// SQL_BATCH/RPC UTF-16LE SELECT
// - AMQP 0-9-1 protocol header and connection/channel/queue setup
func isGenericBinaryReadRequest(buf []byte, reqBuff [][]byte) bool {
	// ClickHouse Native TCP Client::Ping is a single 0x04 byte (optionally
	// preceded by a coalesced 0x00 Addendum byte after Hello).
	chBuf := stripClickHouseLeadingAddendum(buf)
	if len(chBuf) == 1 && chBuf[0] == 0x04 {
		return true
	}
	// MQTT PINGREQ (2-byte fixed header 0xC0 0x00) is an idempotent keep-alive.
	if len(buf) == 2 && buf[0] == 0xc0 && buf[1] == 0x00 {
		return true
	}
	if len(buf) < 4 {
		return false
	}
	// ClickHouse Native TCP Client::Hello (0x00) and read-only Client::Query (0x01).
	if buf[0] == 0x00 && isClickHouseNativeHello(buf) {
		return true
	}
	if len(chBuf) >= 20 && chBuf[0] == 0x01 {
		if isClickHouseReadQueryPrefix(chBuf) {
			return true
		}
	}
	// 0. Neo4j Bolt handshake magic preamble (0x60 0x60 0xb0 0x17).
	if bytes.HasPrefix(buf, []byte{0x60, 0x60, 0xb0, 0x17}) {
		return true
	}
	// 0b. AMQP 0-9-1 protocol header or idempotent connection/channel/queue setup.
	// Note: pure AMQP heartbeats are NOT marked as repeatable reads here so
	// a recorded heartbeat+delivery is served once and subsequent heartbeats
	// fall back to the 8-byte synthetic heartbeat reply.
	if bytes.HasPrefix(buf, []byte("AMQP\x00")) {
		return true
	}
	if frames, ok := parseAMQP091Frames(buf); ok && len(frames) > 0 {
		allReadOrSetup := true
		sawMethod := false
		for _, f := range frames {
			if f.frameType == 8 {
				continue
			}
			if f.frameType != 1 || len(f.payload) < 4 {
				allReadOrSetup = false
				break
			}
			sawMethod = true
			classID := binary.BigEndian.Uint16(f.payload[0:2])
			methodID := binary.BigEndian.Uint16(f.payload[2:4])
			switch (uint32(classID) << 16) | uint32(methodID) {
			case (10 << 16) | 11, // connection.start-ok
				(10 << 16) | 31, // connection.tune-ok
				(10 << 16) | 40, // connection.open
				(20 << 16) | 10, // channel.open
				(40 << 16) | 10, // exchange.declare
				(40 << 16) | 30, // exchange.bind
				(50 << 16) | 10, // queue.declare
				(50 << 16) | 20, // queue.bind
				(60 << 16) | 10, // basic.qos
				(85 << 16) | 10, // confirm.select
				(90 << 16) | 10: // tx.select
			default:
				allReadOrSetup = false
			}
			if !allReadOrSetup {
				break
			}
		}
		if sawMethod && allReadOrSetup {
			return true
		}
	}
	// 1. LDAP BindRequest (0x60), SearchRequest (0x63), & CompareRequest (0x6e).
	if len(buf) >= 7 {
		if op, ok := parseLDAPBERRequestOp(buf); ok && (op == 0x60 || op == 0x63 || op == 0x6e) {
			return true
		}
	}
	// 2. Cassandra CQL (bare v3..v5 or v5 framed segment).
	cql := buf
	if inner, ok := unwrapCassandraV5Frames(buf); ok {
		cql = inner
	}
	if op, ok := parseCassandraRequestOpcode(cql); ok {
		switch op {
		case 0x01, 0x05, 0x09, 0x0b, 0x0f: // STARTUP, OPTIONS, PREPARE, REGISTER, AUTH_RESPONSE
			return true
		case 0x07: // QUERY: [int32 queryLen][queryUTF8]...
			if len(cql) >= 13 {
				qLen := int(binary.BigEndian.Uint32(cql[9:13]))
				if qLen > 0 && 13+qLen <= len(cql) {
					if isCQLSelectOrUseQuery(string(cql[13 : 13+qLen])) {
						return true
					}
				}
			}
		}
	}
	// 3. Memcached binary protocol get opcodes (24-byte request header, magic 0x80).
	if len(buf) >= 24 && buf[0] == 0x80 {
		switch buf[1] {
		case 0x00, // Get
			0x09, // GetQ
			0x0c, // GetK
			0x0d: // GetKQ
			return true
		}
	}
	// 4. Neo4j Bolt PackStream handshakes/keep-alives/read transactions
	// (HELLO/LOGON/RESET/PULL/DISCARD/ROUTE/TELEMETRY, read-only BEGIN,
	// COMMIT/ROLLBACK, and read-only MATCH/RETURN RUN). A repeated write
	// transaction is still refused at its write RUN.
	if msgs, ok := parseBoltPackStreamMessages(buf); ok && len(msgs) > 0 {
		if areBoltMessagesAllReads(msgs) {
			return true
		}
	} else if len(reqBuff) > 0 && totalBytes(reqBuff) > len(buf) {
		// Multi-chunk >64 KiB Bolt frame: walk EVERY Bolt message's chunk
		// headers across all of reqBuff so a write RUN after a 70 KB read RUN
		// is never misclassified as a read.
		if isLargeBoltAllReads(reqBuff) {
			return true
		}
	}
	// 5. SQL Server TDS PreLogin (0x12), Login7 (0x10), Attention (0x06),
	// Transaction Manager Request (0x0e: begin/commit/rollback tx), and
	// SQL_BATCH (0x01) / RPC (0x03) with UTF-16LE SELECT or SET/USE/tx-control.
	// Require MS-TDS header invariants (client SPID=0x0000, Window=0x00,
	// valid status flags, and exact length when EOM is set) so unrelated
	// binary/protobuf writes starting with 0x10/0x12/0x06/0x0e are never
	// misclassified as repeatable TDS handshakes.
	if len(buf) >= 8 && (buf[0] == 0x12 || buf[0] == 0x10 || buf[0] == 0x06 || buf[0] == 0x0e) &&
		buf[4] == 0x00 && buf[5] == 0x00 && buf[7] == 0x00 && (buf[1]&^0x1b) == 0 {
		pktLen := int(binary.BigEndian.Uint16(buf[2:4]))
		if pktLen >= 8 && pktLen <= len(buf) && (buf[1]&0x01 == 0 || pktLen == len(buf)) {
			return true
		}
	}
	if isTDSSelectReadRequest(buf) {
		return true
	}
	if len(buf) >= 16 && (buf[0] == 0x01 || buf[0] == 0x03) && len(reqBuff) > 0 && totalBytes(reqBuff) > len(buf) {
		if isTDSSelectReadRequest(joinChunksPrefix(reqBuff, 4<<20)) {
			return true
		}
	}
	return false
}

// looksLikeCQLRequestPrefix performs a zero-allocation 7-byte stack peek to
// distinguish bare CQL v3..v5 requests for targetOp or Cassandra v5 framed
// segments from all other protocols before copying any request bytes.
func looksLikeCQLRequestPrefix(reqBuff [][]byte, targetOp byte) (bare, v5Framed bool) {
	var hdr [7]byte
	n := 0
	for _, c := range reqBuff {
		if len(c) == 0 {
			continue
		}
		copied := copy(hdr[n:], c)
		n += copied
		if n == len(hdr) {
			break
		}
	}
	if n >= 5 && hdr[0] >= 0x03 && hdr[0] <= 0x05 && (hdr[1]&^0x0f) == 0 && hdr[4] == targetOp {
		bare = true
	}
	if n == 7 && (hdr[2]&0xfc) == 0 && hdr[6] == 0x05 {
		v5Framed = true
	}
	return bare, v5Framed
}

func extractCQLPreparedSelectIDFromRaw(reqRaw []byte, resps []models.Payload) (string, bool) {
	if len(reqRaw) < 13 || len(resps) == 0 {
		return "", false
	}
	if inner, ok := unwrapCassandraV5Frames(reqRaw); ok {
		reqRaw = inner
	}
	op, ok := parseCassandraRequestOpcode(reqRaw)
	if !ok {
		return "", false
	}
	if op == 0x0a { // EXECUTE whose recorded answer is RESULT:ROWS (kind 0x0002)
		prepID, okID := parseCassandraExecutePrepID(reqRaw)
		if !okID || len(prepID) == 0 {
			return "", false
		}
		if hasCQLResultRowsHeader(resps) {
			return string(prepID), true
		}
		return "", false
	}
	if op != 0x09 || len(reqRaw) < 13 {
		return "", false
	}
	qLen := int(binary.BigEndian.Uint32(reqRaw[9:13]))
	if qLen <= 0 || 13+qLen > len(reqRaw) || !isCQLSelectQuery(string(reqRaw[13:13+qLen])) {
		return "", false
	}
	respRaw, okResp := recordedPayloadsBytes(resps, 4096)
	if !okResp || len(respRaw) < 15 {
		return "", false
	}
	if inner, okV5 := unwrapCassandraV5Frames(respRaw); okV5 {
		respRaw = inner
	}
	if len(respRaw) < 15 {
		return "", false
	}
	ver := respRaw[0]
	if ver != 0x83 && ver != 0x84 && ver != 0x85 {
		return "", false
	}
	if respRaw[4] != 0x08 { // RESULT
		return "", false
	}
	flags := respRaw[1]
	if flags&(0x01|0x04|0x08) != 0 {
		return "", false
	}
	pos := 9
	if flags&0x02 != 0 { // TRACING
		pos += 16
	}
	if pos+6 > len(respRaw) {
		return "", false
	}
	kind := binary.BigEndian.Uint32(respRaw[pos : pos+4])
	if kind != 4 { // PREPARED
		return "", false
	}
	idLen := int(binary.BigEndian.Uint16(respRaw[pos+4 : pos+6]))
	if idLen <= 0 || pos+6+idLen > len(respRaw) {
		return "", false
	}
	return string(respRaw[pos+6 : pos+6+idLen]), true
}

// hasCQLResultRowsHeader inspects only a bounded 128-byte header prefix of resps
// (bare CQL v3..v5 or Cassandra v5 6-byte segment header) so arbitrarily large
// multi-row RESULT:ROWS answers (>4 KiB) are recognized without copying the body,
// while excluding LWT conditional writes (`INSERT/UPDATE... IF...`) whose
// RESULT:ROWS column metadata starts with `[applied]`.
func hasCQLResultRowsHeader(resps []models.Payload) bool {
	if len(resps) == 0 {
		return false
	}
	var raw []byte
	for _, p := range resps {
		if len(p.Message) != 1 {
			continue
		}
		msg := p.Message[0]
		switch msg.Type {
		case models.String:
			need := 128 - len(raw)
			if need <= 0 {
				break
			}
			if len(msg.Data) > need {
				raw = append(raw, msg.Data[:need]...)
			} else {
				raw = append(raw, msg.Data...)
			}
		case binaryPayload:
			need := 128 - len(raw)
			if need <= 0 {
				break
			}
			prefix := msg.Data
			if len(prefix) > 192 {
				prefix = prefix[:192]
			}
			var clean [192]byte
			nClean := 0
			for i := 0; i < len(prefix) && nClean < len(clean); i++ {
				c := prefix[i]
				if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
					continue
				}
				clean[nClean] = c
				nClean++
			}
			nClean = (nClean / 4) * 4
			if nClean > 0 {
				if dec, err := base64.StdEncoding.DecodeString(string(clean[:nClean])); err == nil {
					if len(dec) > need {
						dec = dec[:need]
					}
					raw = append(raw, dec...)
				} else if dec, err := util.DecodeBase64(msg.Data); err == nil {
					if len(dec) > need {
						dec = dec[:need]
					}
					raw = append(raw, dec...)
				}
			}
		}
		if len(raw) >= 128 {
			break
		}
	}
	if len(raw) < 13 {
		return false
	}
	cql := raw
	if inner, ok := unwrapCassandraV5Frames(raw); ok {
		cql = inner
	} else if len(raw) >= 19 && (raw[2]&0xfc) == 0 && raw[6] == 0x85 {
		cql = raw[6:]
	}
	if len(cql) < 13 {
		return false
	}
	ver := cql[0]
	if (ver != 0x83 && ver != 0x84 && ver != 0x85) || cql[4] != 0x08 {
		return false
	}
	flags := cql[1]
	if flags&(0x01|0x04|0x08) != 0 {
		return false
	}
	pos := 9
	if flags&0x02 != 0 { // TRACING
		pos += 16
	}
	if pos+4 > len(cql) || binary.BigEndian.Uint32(cql[pos:pos+4]) != 0x0002 {
		return false
	}
	// Exclude LWT conditional writes (`IF NOT EXISTS` / `IF...`), whose
	// RESULT:ROWS metadata names its first column `[applied]`.
	if bytes.Contains(cql[pos+4:], []byte("[applied]")) {
		return false
	}
	return true
}

// extractCQLPreparedSelectIDFromMock extracts a prepared SELECT statement ID
// from a recorded generic mock without allocating on non-CQL mocks.
func extractCQLPreparedSelectIDFromMock(m *models.Mock) (string, bool) {
	if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericResponses) == 0 {
		return "", false
	}
	reqRaw, ok := recordedPayloadsBytes(m.Spec.GenericRequests, 64*1024)
	if !ok || len(reqRaw) < 13 {
		return "", false
	}
	barePrep, v5Framed := looksLikeCQLRequestPrefix([][]byte{reqRaw}, 0x09)
	bareExec, _ := looksLikeCQLRequestPrefix([][]byte{reqRaw}, 0x0a)
	if !barePrep && !bareExec && !v5Framed {
		return "", false
	}
	return extractCQLPreparedSelectIDFromRaw(reqRaw, m.Spec.GenericResponses)
}

// extractCQLPreparedSelectResponseID inspects a CQL PREPARE (0x09) ->
// RESULT:PREPARED (for SELECT) or EXECUTE (0x0a) -> RESULT:ROWS exchange and
// returns the prepared query ID bytes as a map key.
func extractCQLPreparedSelectResponseID(reqBuff [][]byte, resps []models.Payload) (string, bool) {
	if len(reqBuff) == 0 || len(resps) == 0 {
		return "", false
	}
	barePrep, v5Framed := looksLikeCQLRequestPrefix(reqBuff, 0x09)
	bareExec, _ := looksLikeCQLRequestPrefix(reqBuff, 0x0a)
	if !barePrep && !bareExec && !v5Framed {
		return "", false
	}
	reqRaw := joinChunksPrefix(reqBuff, 64*1024)
	if v5Framed {
		if inner, ok := unwrapCassandraV5Frames(reqRaw); ok {
			reqRaw = inner
		} else if !barePrep && !bareExec {
			return "", false
		}
	}
	return extractCQLPreparedSelectIDFromRaw(reqRaw, resps)
}

func isQueryCommandVerb(tok string) bool {
	switch strings.ToUpper(strings.TrimSpace(tok)) {
	case "SELECT", "INSERT", "UPDATE", "DELETE", "CREATE", "DROP", "ALTER",
		"BATCH", "TRUNCATE", "USE", "MATCH", "MERGE", "DETACH", "RETURN", "CALL":
		return true
	default:
		return false
	}
}

func extractCypherClauseVerbs(cypher string) []string {
	var out []string
	inSingle, inDouble := false, false
	start := -1
	flush := func(end int) {
		if start < 0 || end <= start {
			start = -1
			return
		}
		w := strings.ToUpper(cypher[start:end])
		start = -1
		switch w {
		case "MATCH", "RETURN", "DELETE", "DETACH", "CREATE", "MERGE", "SET", "REMOVE", "DROP", "CALL":
			out = append(out, w)
		}
	}
	for i := 0; i < len(cypher); i++ {
		c := cypher[i]
		if c == '\'' && !inDouble {
			flush(i)
			inSingle = !inSingle
			continue
		}
		if c == '"' && !inSingle {
			flush(i)
			inDouble = !inDouble
			continue
		}
		if inSingle || inDouble {
			continue
		}
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_' {
			if start < 0 {
				start = i
			}
		} else {
			flush(i)
		}
	}
	flush(len(cypher))
	return out
}

func tokenizeCypher(cypher string) []string {
	var toks []string
	i, n := 0, len(cypher)
	for i < n {
		c := cypher[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		if c == '\'' || c == '"' {
			q := c
			start := i
			i++
			for i < n && cypher[i] != q {
				if cypher[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				i++
			}
			if i < n {
				i++
			}
			toks = append(toks, cypher[start:i])
			continue
		}
		switch c {
		case '(', ')', '[', ']', '{', '}', ',', ';', ':', '=':
			toks = append(toks, cypher[i:i+1])
			i++
			continue
		}
		start := i
		for i < n {
			ch := cypher[i]
			if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' ||
				ch == '\'' || ch == '"' ||
				ch == '(' || ch == ')' || ch == '[' || ch == ']' ||
				ch == '{' || ch == '}' || ch == ',' || ch == ';' || ch == ':' || ch == '=' {
				break
			}
			i++
		}
		toks = append(toks, cypher[start:i])
	}
	return toks
}

func matchCypherStatement(sess *dynamicMatchSession, rCypher, lCypher string) genericMatchVerdict {
	if rCypher == lCypher {
		return sameVerdict()
	}
	rVerbs := extractCypherClauseVerbs(rCypher)
	lVerbs := extractCypherClauseVerbs(lCypher)
	if len(rVerbs) != len(lVerbs) {
		return refuseGeneric(reasonCommand, "cypher_clause")
	}
	for i := range rVerbs {
		if rVerbs[i] != lVerbs[i] {
			return refuseGeneric(reasonCommand, "cypher_clause")
		}
	}
	rToks := tokenizeCypher(rCypher)
	lToks := tokenizeCypher(lCypher)
	if len(rToks) != len(lToks) {
		return sess.markUnclear("cypher", "cypher_token_count")
	}
	for i := range rToks {
		if sess.canceled() {
			return genericMatchVerdict{}
		}
		if rToks[i] == lToks[i] {
			continue
		}
		hint := ""
		if i >= 2 && (rToks[i-1] == ":" || rToks[i-1] == "=") {
			hint = rToks[i-2]
			if dot := strings.LastIndexByte(hint, '.'); dot >= 0 && dot+1 < len(hint) {
				hint = hint[dot+1:]
			}
		}
		if v := matchSingleStructuredToken(sess, hint, rToks[i], lToks[i], false); v.isRefused() {
			return v
		}
	}
	if sess.anyUnclear {
		return unclearVerdict(sess.unclearField)
	}
	return appMadeVerdict()
}

func skipTDSAllHeaders(body []byte) []byte {
	if len(body) >= 22 {
		totalLen := int(binary.LittleEndian.Uint32(body[0:4]))
		hdrLen := int(binary.LittleEndian.Uint32(body[4:8]))
		hdrType := binary.LittleEndian.Uint16(body[8:10])
		if totalLen >= 22 && totalLen < len(body) && hdrLen >= 4 && 4+hdrLen <= totalLen && hdrType >= 1 && hdrType <= 3 {
			return body[totalLen:]
		}
	}
	return body
}

// parseTDSRPCProcAndParams parses an MS-TDS RPC Request (0x03) packet header
// and returns the well-known procedure ID (10=sp_executesql, 11=sp_prepare,
// 12=sp_execute, 13=sp_prepexec) and the parameter stream slice following
// OptionFlags.
func parseTDSRPCProcAndParams(raw []byte) (procID uint16, params []byte, ok bool) {
	if len(raw) < 16 || raw[0] != 0x03 || raw[4] != 0x00 || raw[5] != 0x00 || raw[7] != 0x00 || (raw[1]&^0x1b) != 0 {
		return 0, nil, false
	}
	pktLen := int(binary.BigEndian.Uint16(raw[2:4]))
	if pktLen < 16 || pktLen > len(raw) || (raw[1]&0x01 != 0 && pktLen != len(raw)) {
		return 0, nil, false
	}
	rpcBody := skipTDSAllHeaders(raw[8:pktLen])
	if len(rpcBody) < 6 {
		return 0, nil, false
	}
	nameLen := binary.LittleEndian.Uint16(rpcBody[0:2])
	if nameLen == 0xffff {
		return binary.LittleEndian.Uint16(rpcBody[2:4]), rpcBody[6:], true
	}
	if nameLen == 0 || nameLen > 64 {
		return 0, nil, false
	}
	endName := 2 + int(nameLen)*2
	if endName+2 > len(rpcBody) {
		return 0, nil, false
	}
	var sb strings.Builder
	sb.Grow(int(nameLen))
	for i := 2; i < endName; i += 2 {
		if rpcBody[i+1] != 0 || rpcBody[i] < 0x20 || rpcBody[i] > 0x7e {
			return 0, nil, false
		}
		sb.WriteByte(rpcBody[i])
	}
	switch strings.ToLower(sb.String()) {
	case "sp_executesql":
		return 10, rpcBody[endName+2:], true
	case "sp_prepare":
		return 11, rpcBody[endName+2:], true
	case "sp_execute":
		return 12, rpcBody[endName+2:], true
	case "sp_prepexec":
		return 13, rpcBody[endName+2:], true
	case "sp_unprepare":
		return 15, rpcBody[endName+2:], true
	}
	return 0, rpcBody[endName+2:], true
}

func parseTDSExecuteHandleFromRequest(raw []byte) (int32, bool) {
	procID, params, ok := parseTDSRPCProcAndParams(raw)
	if !ok || procID != 12 || len(params) < 6 {
		return 0, false
	}
	pNameLen := int(params[0])
	pos := 1 + pNameLen*2
	if pos+2 >= len(params) {
		return 0, false
	}
	pos++ // StatusFlags
	typeID := params[pos]
	pos++
	switch typeID {
	case 0x38: // INT4TYPE
		if pos+4 > len(params) {
			return 0, false
		}
		return int32(binary.LittleEndian.Uint32(params[pos : pos+4])), true
	case 0x26: // INTNTYPE
		if pos+2 > len(params) {
			return 0, false
		}
		actLen := int(params[pos+1])
		if actLen != 4 || pos+2+4 > len(params) {
			return 0, false
		}
		return int32(binary.LittleEndian.Uint32(params[pos+2 : pos+6])), true
	}
	return 0, false
}

// parseTDSPreparedHandleFromResponse extracts the output integer statement
// handle from the RETURNVALUE (0xAC) token of a TDS Tabular Result (0x04)
// response to sp_prepare or sp_prepexec.
func parseTDSPreparedHandleFromResponse(resps []models.Payload) (int32, bool) {
	raw, ok := recordedPayloadsBytes(resps, 64*1024)
	if !ok || len(raw) < 20 || raw[0] != 0x04 {
		return 0, false
	}
	pktLen := int(binary.BigEndian.Uint16(raw[2:4]))
	if pktLen < 20 || pktLen > len(raw) {
		pktLen = len(raw)
	}
	body := raw[8:pktLen]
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
		// Status byte: 0x01 = OUTPUT parameter.
		if body[base] != 0x01 && body[base] != 0x02 {
			continue
		}
		// TDS 7.2+ puts ParamOrdinal (0x0000) after 0xAC with 4-byte UserType +
		// 2-byte Flags (metaLen 7), while TDS 7.1 puts TokenLength after 0xAC
		// with 2-byte UserType + 2-byte Flags (metaLen 5) whose value ends at
		// exact i+3+hdrVal.
		metaLens := []int{5}
		if isTDS72 {
			metaLens = []int{7, 5}
		}
		for _, metaLen := range metaLens {
			tPos := base + metaLen
			if tPos >= len(body) {
				continue
			}
			var val int32
			var endPos int
			switch body[tPos] {
			case 0x38: // INT4TYPE
				if tPos+5 > len(body) {
					continue
				}
				val = int32(binary.LittleEndian.Uint32(body[tPos+1 : tPos+5]))
				endPos = tPos + 5
			case 0x26: // INTNTYPE
				if tPos+7 > len(body) || body[tPos+1] != 0x04 || body[tPos+2] != 0x04 {
					continue
				}
				val = int32(binary.LittleEndian.Uint32(body[tPos+3 : tPos+7]))
				endPos = tPos + 7
			default:
				continue
			}
			if isTDS71Len && !isTDS72 && endPos != i+3+hdrVal {
				continue
			}
			return val, true
		}
	}
	return 0, false
}

func extractTDSUTF16ASCIITextAtOffset(body []byte, off int) string {
	var sb strings.Builder
	for i := off; i+1 < len(body); i += 2 {
		lo, hi := body[i], body[i+1]
		if hi == 0 && (lo == '\t' || lo == '\r' || lo == '\n' || (lo >= 0x20 && lo <= 0x7e)) {
			sb.WriteByte(lo)
		} else if sb.Len() > 0 {
			sb.WriteByte(' ')
		}
	}
	return stripLeadingSQLComments(sb.String())
}

func stripTDSSQLQuotedIdents(sql string) string {
	var b strings.Builder
	b.Grow(len(sql))
	for i := 0; i < len(sql); i++ {
		switch sql[i] {
		case '[':
			b.WriteByte(' ')
			i++
			for i < len(sql) {
				if sql[i] == ']' {
					if i+1 < len(sql) && sql[i+1] == ']' {
						i += 2
						continue
					}
					break
				}
				i++
			}
		case '"':
			b.WriteByte(' ')
			i++
			for i < len(sql) {
				if sql[i] == '"' {
					if i+1 < len(sql) && sql[i+1] == '"' {
						i += 2
						continue
					}
					break
				}
				i++
			}
		default:
			b.WriteByte(sql[i])
		}
	}
	return b.String()
}

func extractTDSRPCStatementText(payload []byte) (procID uint16, stmt string, ok bool) {
	rpc, okRPC := parseTDSRPCRequest(payload)
	if !okRPC {
		return 0, "", false
	}
	switch rpc.procID {
	case 10: // sp_executesql: @stmt is named or param 0.
		for _, p := range rpc.params {
			if !p.isNull && (strings.EqualFold(p.name, "@stmt") || strings.EqualFold(p.name, "@statement")) {
				return rpc.procID, p.val, true
			}
		}
		if len(rpc.params) > 0 && !rpc.params[0].isNull {
			return rpc.procID, rpc.params[0].val, true
		}
	case 11, 13: // sp_prepare, sp_prepexec: @stmt is named or param 2.
		for _, p := range rpc.params {
			if !p.isNull && (strings.EqualFold(p.name, "@stmt") || strings.EqualFold(p.name, "@statement")) {
				return rpc.procID, p.val, true
			}
		}
		if len(rpc.params) >= 3 && !rpc.params[2].isNull {
			return rpc.procID, rpc.params[2].val, true
		}
	}
	return rpc.procID, "", false
}

func tdsSQLTextHasSelectAndNoWrites(text string) (hasSelect, hasWrite bool) {
	if text == "" {
		return false, false
	}
	// Strip SQL comments, single-quoted string literals, and bracket/double-
	// quoted identifiers before keyword scanning so SELECT [delete]... WHERE
	// action = 'DELETE' stays a read.
	cleaned := stripTDSSQLQuotedIdents(stripSQLCommentsPreserveQuotedIdents(text, true))
	upper := strings.ToUpper(cleaned)
	for _, pat := range []string{"SELECT ", "SELECT\t", "SELECT\n", "SELECT\r"} {
		if strings.Contains(upper, pat) {
			hasSelect = true
			break
		}
	}
	for _, tok := range strings.FieldsFunc(upper, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	}) {
		switch tok {
		case "INSERT", "UPDATE", "DELETE", "MERGE", "DROP", "ALTER", "CREATE", "TRUNCATE", "INTO", "UPDLOCK", "READPAST":
			hasWrite = true
		}
	}
	return hasSelect, hasWrite
}

// isTDSRPCPreparedSelectSQL inspects an MS-TDS sp_prepare (11) or sp_prepexec
// (13) RPC request packet (reassembling multi-packet >4 KiB RPC frames),
// judging only the parsed SQL statement parameter when available so write words
// inside bound values never turn a read into a write.
func isTDSRPCPreparedSelectSQL(raw []byte) (isPrepareOrPrepExec bool, isSelect bool) {
	procID, _, ok := parseTDSRPCProcAndParams(raw)
	if !ok || (procID != 11 && procID != 13) {
		return false, false
	}
	pktLen := int(binary.BigEndian.Uint16(raw[2:4]))
	payload := raw[8:pktLen]
	if _, fullPayload, okFull := reassembleTDSPacket(raw); okFull && len(fullPayload) > 0 {
		payload = fullPayload
	}
	if pID, stmt, okStmt := extractTDSRPCStatementText(payload); okStmt && (pID == 11 || pID == 13) {
		if innerSQL, okInner := extractTDSExecSpExecuteSQLInnerSQL(stmt); okInner {
			sel, wr := tdsSQLTextHasSelectAndNoWrites(innerSQL)
			return true, sel && !wr
		}
		sel, wr := tdsSQLTextHasSelectAndNoWrites(stmt)
		return true, sel && !wr
	}
	body := skipTDSAllHeaders(payload)
	sel0, wr0 := tdsSQLTextHasSelectAndNoWrites(extractTDSUTF16ASCIITextAtOffset(body, 0))
	sel1, wr1 := tdsSQLTextHasSelectAndNoWrites(extractTDSUTF16ASCIITextAtOffset(body, 1))
	return true, (sel0 || sel1) && !wr0 && !wr1
}

func isTDSSelectReadRequest(buf []byte) bool {
	if len(buf) < 16 {
		return false
	}
	pktType := buf[0]
	if pktType != 0x01 && pktType != 0x03 {
		return false
	}
	pktLen := int(binary.BigEndian.Uint16(buf[2:4]))
	if pktLen < 16 || pktLen > len(buf) {
		return false
	}
	payload := buf[8:pktLen]
	if _, fullPayload, okFull := reassembleTDSPacket(buf); okFull && len(fullPayload) > 0 {
		payload = fullPayload
	}
	// Skip TDS 7.2+ ALL_HEADERS prefix when valid so header bytes never
	// pollute UTF-16LE SQL extraction.
	body := skipTDSAllHeaders(payload)
	if pktType == 0x03 {
		if procID, _, okRPC := parseTDSRPCProcAndParams(buf); okRPC {
			switch procID {
			case 11, 15: // sp_prepare, sp_unprepare: preparing/releasing a handle changes nothing.
				return true
			case 12: // sp_execute: handle-only; judged connection-scoped in isKnownPreparedSelectExecute / isGenericReadForRepeat.
				return false
			}
		}
		if pID, stmt, okStmt := extractTDSRPCStatementText(payload); okStmt && (pID == 10 || pID == 13) {
			if innerSQL, okInner := extractTDSExecSpExecuteSQLInnerSQL(stmt); okInner {
				hasSel, hasWrite := tdsSQLTextHasSelectAndNoWrites(innerSQL)
				return hasSel && !hasWrite
			}
			hasSel, hasWrite := tdsSQLTextHasSelectAndNoWrites(stmt)
			return hasSel && !hasWrite
		}
		// Fallback when RPC param parsing fails: scan BOTH offset 0 and offset 1
		// because a 5- or 9-byte @handle parameter aligns UTF-16LE on an odd byte.
		sel0, wr0 := tdsSQLTextHasSelectAndNoWrites(extractTDSUTF16ASCIITextAtOffset(body, 0))
		sel1, wr1 := tdsSQLTextHasSelectAndNoWrites(extractTDSUTF16ASCIITextAtOffset(body, 1))
		return (sel0 || sel1) && !wr0 && !wr1
	}
	text := extractTDSUTF16ASCIITextAtOffset(body, 0)
	if text == "" {
		return false
	}
	if innerSQL, okInner := extractTDSExecSpExecuteSQLInnerSQL(text); okInner {
		hasSel, hasWrite := tdsSQLTextHasSelectAndNoWrites(innerSQL)
		return hasSel && !hasWrite
	}
	hasSel, hasWrite := tdsSQLTextHasSelectAndNoWrites(text)
	if hasSel {
		return !hasWrite
	}
	// Connection settings and pure transaction-control SQL_BATCH (e.g.
	// tedious/mssql/pymssql/jTDS "set textsize...", "USE db", "BEGIN TRAN",
	// "COMMIT TRAN", "ROLLBACK TRAN", "IF @@TRANCOUNT > 0 COMMIT TRAN") with
	// valid MS-TDS client header invariants: allow ONLY when every statement
	// is SET/USE/tx-control and zero write, DDL, or EXEC keywords appear.
	if buf[4] == 0x00 && buf[5] == 0x00 && buf[7] == 0x00 &&
		(buf[1]&^0x1b) == 0 && (buf[1]&0x01 == 0 || pktLen == len(buf)) {
		return isTDSSetOrUseOnlyBatch(text)
	}
	return false
}

func isTDSSetOrUseOnlyBatch(text string) bool {
	cleaned := stripSQLCommentsPreserveQuotedIdents(text, true)
	upper := strings.ToUpper(cleaned)
	for _, tok := range strings.FieldsFunc(upper, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	}) {
		switch tok {
		case "INSERT", "UPDATE", "DELETE", "MERGE", "DROP", "ALTER", "CREATE", "TRUNCATE", "INTO",
			"EXEC", "EXECUTE", "SAVE",
			"GRANT", "REVOKE", "DENY", "BACKUP", "RESTORE", "BULK", "KILL", "SHUTDOWN", "DBCC",
			"WAITFOR", "RAISERROR", "THROW", "CALL", "DECLARE", "PRINT", "OUTPUT",
			"WRITETEXT", "UPDATETEXT", "READTEXT", "OPEN", "FETCH", "DEALLOCATE",
			"ENABLE", "DISABLE", "RECONFIGURE", "CHECKPOINT", "UPDLOCK", "READPAST", "GO":
			return false
		}
	}
	seenStmt := false
	for _, stmt := range strings.Split(upper, ";") {
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		toks := strings.FieldsFunc(stmt, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
		})
		if len(toks) == 0 {
			continue
		}
		switch toks[0] {
		case "SET", "USE":
		case "BEGIN":
			if len(toks) < 2 || (toks[1] != "TRAN" && toks[1] != "TRANSACTION") {
				return false
			}
		case "COMMIT", "ROLLBACK":
			if len(toks) > 1 && toks[1] != "TRAN" && toks[1] != "TRANSACTION" && toks[1] != "WORK" {
				return false
			}
		case "IF":
			if !strings.Contains(stmt, "@@TRANCOUNT") || len(toks) < 4 ||
				toks[1] != "TRANCOUNT" || toks[2] != "0" ||
				(toks[3] != "COMMIT" && toks[3] != "ROLLBACK") ||
				(len(toks) > 4 && toks[4] != "TRAN" && toks[4] != "TRANSACTION" && toks[4] != "WORK") {
				return false
			}
		default:
			return false
		}
		seenStmt = true
	}
	return seenStmt
}

func isCQLSelectQuery(q string) bool {
	s := stripLeadingSQLComments(q)
	fields := strings.Fields(s)
	return len(fields) > 0 && strings.EqualFold(fields[0], "SELECT")
}

func isCQLSelectOrUseQuery(q string) bool {
	s := stripLeadingSQLComments(q)
	fields := strings.Fields(s)
	return len(fields) > 0 && (strings.EqualFold(fields[0], "SELECT") || strings.EqualFold(fields[0], "USE"))
}

type normalizedLiveReadProbe struct {
	raw          []byte
	amqpNorm     []byte
	hasAMQPNorm  bool
	cqlNorm      []byte
	cqlTS        []byte
	hasCQLNorm   bool
	ldapNorm     []byte
	hasLDAPNorm  bool
	boltNorm     []byte
	hasBoltNorm  bool
	chNorm       []byte
	hasCHNorm    bool
	tdsNorm      []byte
	hasTDSNorm   bool
	mcBinNorm    []byte
	hasMCBinNorm bool
}

func prepareNormalizedLiveReadProbe(reqBuff [][]byte) (normalizedLiveReadProbe, bool) {
	total := totalBytes(reqBuff)
	if total == 0 || total > 64*1024 {
		return normalizedLiveReadProbe{}, false
	}
	liveRaw := joinChunksBounded(reqBuff, total)
	p := normalizedLiveReadProbe{raw: liveRaw}
	p.amqpNorm, p.hasAMQPNorm = normalizeAMQPSetupForColdCache(liveRaw)
	p.cqlNorm, p.cqlTS, p.hasCQLNorm = normalizeCQLForColdCache(liveRaw)
	if op, okOp := parseLDAPBERRequestOp(liveRaw); okOp && (op == 0x60 || op == 0x63 || op == 0x6e) {
		p.ldapNorm, p.hasLDAPNorm = normalizeLDAPMessageID(liveRaw)
	}
	p.boltNorm, p.hasBoltNorm = normalizeBoltBookmarksForColdCache(liveRaw)
	p.chNorm, p.hasCHNorm = normalizeClickHouseQueryForColdCache(liveRaw)
	p.tdsNorm, p.hasTDSNorm = normalizeTDSForColdCache(liveRaw)
	p.mcBinNorm, p.hasMCBinNorm = normalizeMemcachedBinaryReadForColdCache(liveRaw)
	return p, true
}

func (p *normalizedLiveReadProbe) matchesRaw(recRaw []byte, recAt time.Time, baseOpts dynamicval.Options) bool {
	if len(recRaw) == 0 {
		return false
	}
	if bytes.Equal(recRaw, p.raw) {
		return true
	}
	if p.hasAMQPNorm {
		if recAMQPNorm, okA := normalizeAMQPSetupForColdCache(recRaw); okA && bytes.Equal(recAMQPNorm, p.amqpNorm) {
			return true
		}
	}
	if p.hasCQLNorm {
		if recCQLNorm, recCQLTS, okC := normalizeCQLForColdCache(recRaw); okC && bytes.Equal(recCQLNorm, p.cqlNorm) {
			if len(recCQLTS) == 8 && len(p.cqlTS) == 8 && !bytes.Equal(recCQLTS, p.cqlTS) {
				tsOpts := baseOpts
				tsOpts.RecordedAt = recAt
				tsOpts = normalizeGenericClockOpts(tsOpts)
				_, _, okTS := isBinaryEpochWindowValid(recCQLTS, p.cqlTS, true, tsOpts)
				return okTS
			}
			return len(recCQLTS) == len(p.cqlTS)
		}
	}
	if p.hasLDAPNorm {
		if recLDAPNorm, okL := normalizeLDAPMessageID(recRaw); okL && bytes.Equal(recLDAPNorm, p.ldapNorm) {
			return true
		}
	}
	if p.hasBoltNorm {
		if recBoltNorm, okB := normalizeBoltBookmarksForColdCache(recRaw); okB && bytes.Equal(recBoltNorm, p.boltNorm) {
			return true
		}
	}
	if p.hasCHNorm && !baseOpts.MockReplay {
		if recCHNorm, okCH := normalizeClickHouseQueryForColdCache(recRaw); okCH && bytes.Equal(recCHNorm, p.chNorm) {
			return true
		}
	}
	if p.hasTDSNorm {
		if recTDSNorm, okT := normalizeTDSForColdCache(recRaw); okT && bytes.Equal(recTDSNorm, p.tdsNorm) {
			return true
		}
	}
	if p.hasMCBinNorm {
		if recMCBinNorm, okM := normalizeMemcachedBinaryReadForColdCache(recRaw); okM && bytes.Equal(recMCBinNorm, p.mcBinNorm) {
			return true
		}
	}
	return false
}

// findNormalizedReadMatch searches cands in recorded order for the first
// unconsumed recording equal to reqBuff under protocol framing normalization
// (exact bytes, AMQP setup without channel/connection_name, CQL without stream
// ID & verified client timestamp, LDAP without message ID, Bolt without
// RUN/BEGIN extra-map bookmarks, ClickHouse read Query without client metadata).
// Used for Door (a) own reads and Door (c) background reads BEFORE
// spent-background or cross-test lookups so a test's own unused recording
// always wins.
func findNormalizedReadMatch(cands []*models.Mock, reqBuff [][]byte, baseOpts dynamicval.Options, skipFn func(*models.Mock) bool) (*models.Mock, bool) {
	return findNormalizedReadMatchWithDB(context.Background(), nil, cands, reqBuff, baseOpts, skipFn)
}

func findNormalizedReadMatchWithDB(ctx context.Context, db integrations.MockMemDb, cands []*models.Mock, reqBuff [][]byte, baseOpts dynamicval.Options, skipFn func(*models.Mock) bool) (*models.Mock, bool) {
	chosen, _, _ := findNormalizedBgReadPollWithDB(ctx, db, cands, reqBuff, baseOpts, nil, skipFn, false)
	return chosen, chosen != nil
}

// findNormalizedBgReadPollWithDB finds a protocol-normalized read match in
// cands. When allowPoll is true and multiple normalized matches for the same
// live request carry differing recorded responses (e.g. SQL Server TDS poll
// reads with varying packet headers), it serves unused recordings in recorded
// order and repeats the last answer once all are served.
func findNormalizedBgReadPollWithDB(
	ctx context.Context,
	db integrations.MockMemDb,
	cands []*models.Mock,
	reqBuff [][]byte,
	baseOpts dynamicval.Options,
	refused map[any]struct{},
	skipFn func(*models.Mock) bool,
	allowPoll bool,
) (chosen *models.Mock, answersDiffer bool, newlyClaimed bool) {
	if len(cands) == 0 {
		return nil, false, false
	}
	probe, ok := prepareNormalizedLiveReadProbe(reqBuff)
	if !ok {
		return nil, false, false
	}
	// Only needed when protocol framing normalization applies (exact byte
	// equality was already checked in Pass 1).
	if !probe.hasAMQPNorm && !probe.hasCQLNorm && !probe.hasLDAPNorm && !probe.hasBoltNorm && !probe.hasCHNorm && !probe.hasTDSNorm && !probe.hasMCBinNorm {
		return nil, false, false
	}
	// Only apply differing-answer poll stepping for TDS normalized reads so
	// CQL stream affinity and Bolt bookmark ordering keep exact semantics.
	if allowPoll && !probe.hasTDSNorm {
		allowPoll = false
	}
	pickPollOrFirst := func(allMatches []*models.Mock) (*models.Mock, bool, bool) {
		if allowPoll && db != nil {
			// Include SpentBackground recordings so once all present-pause
			// LifetimePerTest poll rows are marked used on MockManager,
			// subsequent calls repeat the present pause instead of falling
			// back to an earlier pause.
			if spentBg := integrations.SpentBackground(db, models.GENERIC); len(spentBg) > 0 {
				var seen map[string]struct{}
				for _, m := range spentBg {
					if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericResponses) == 0 {
						continue
					}
					if isRefusedMock(refused, m) || genericMockHasRequestMask(m) || models.IsMessageDelivery(m) {
						continue
					}
					recRaw, okRec := recordedPayloadsBytes(m.Spec.GenericRequests, 64*1024)
					if !okRec || !probe.matchesRaw(recRaw, m.Spec.ReqTimestampMock, baseOpts) {
						continue
					}
					if seen == nil {
						seen = make(map[string]struct{}, len(allMatches))
						for _, em := range allMatches {
							if em != nil && em.Name != "" {
								seen[em.Name] = struct{}{}
							}
						}
					}
					if m.Name != "" {
						if _, dup := seen[m.Name]; dup {
							continue
						}
						seen[m.Name] = struct{}{}
					}
					allMatches = append(allMatches, m)
				}
			}
		}
		if len(allMatches) == 0 {
			return nil, false, false
		}
		if allowPoll && len(allMatches) >= 2 && db != nil {
			firstResp := allMatches[0].Spec.GenericResponses
			diff := false
			for i := 1; i < len(allMatches); i++ {
				if !sameGenericResponses(firstResp, allMatches[i].Spec.GenericResponses) {
					diff = true
					break
				}
			}
			if diff {
				won, claimed := pickGenericPollReadCandidate(db, allMatches, nil)
				return won, true, claimed
			}
		}
		for _, m := range allMatches {
			if skipFn != nil && skipFn(m) {
				continue
			}
			return m, false, false
		}
		return nil, false, false
	}
	// Fast shared singleflight lookup for TDS normalized reads across large pools.
	if db != nil && !outsideRuleABypassFastPathForTest.Load() && len(cands) >= 16 &&
		probe.hasTDSNorm && !probe.hasAMQPNorm && !probe.hasCQLNorm && !probe.hasLDAPNorm && !probe.hasBoltNorm && !probe.hasCHNorm && !probe.hasMCBinNorm {
		if echo, echoEp, _, _ := getGenericDynamicEcho(db); echo != nil {
			if idx := echo.getOrBuildSharedBgFastIndex(ctx, db, echoEp, cands); idx != nil {
				digest := sha256.Sum256(probe.tdsNorm)
				var matches []*models.Mock
				checkIdx := func(i int) bool {
					m := cands[i]
					if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericResponses) == 0 {
						return false
					}
					if isRefusedMock(refused, m) {
						return false
					}
					if !allowPoll && skipFn != nil && skipFn(m) {
						return false
					}
					if genericMockHasRequestMask(m) || models.IsMessageDelivery(m) {
						return false
					}
					recRaw, okRec := recordedPayloadsBytes(m.Spec.GenericRequests, 64*1024)
					if okRec && probe.matchesRaw(recRaw, m.Spec.ReqTimestampMock, baseOpts) {
						matches = append(matches, m)
						return !allowPoll
					}
					return false
				}
				for _, i := range idx.tdsNormByDigest[digest] {
					if checkIdx(i) {
						return matches[0], false, false
					}
				}
				for _, i := range idx.tdsNormFallbackIdxs {
					if checkIdx(i) {
						return matches[0], false, false
					}
				}
				return pickPollOrFirst(matches)
			}
		}
	}
	useDedup := !outsideRuleABypassFastPathForTest.Load() && len(cands) >= 8
	type normMissKey struct {
		sig       genericReqPayloadSig
		recAtUnix int64
	}
	var rejected map[normMissKey]struct{}
	if useDedup {
		rejected = make(map[normMissKey]struct{}, 16)
	}
	var firstMatch *models.Mock
	var allMatches []*models.Mock
	for _, m := range cands {
		if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericResponses) == 0 {
			continue
		}
		if isRefusedMock(refused, m) {
			continue
		}
		if !allowPoll && skipFn != nil && skipFn(m) {
			continue
		}
		if genericMockHasRequestMask(m) || models.IsMessageDelivery(m) {
			continue
		}
		var mk normMissKey
		hasKey := false
		if useDedup {
			if rSig, okSig := genericSingleReqSig(m); okSig {
				mk.sig = rSig
				if probe.hasCQLNorm {
					mk.recAtUnix = m.Spec.ReqTimestampMock.UnixNano()
				}
				hasKey = true
				if _, miss := rejected[mk]; miss {
					continue
				}
			}
		}
		recRaw, okRec := recordedPayloadsBytes(m.Spec.GenericRequests, 64*1024)
		if !okRec {
			if hasKey {
				rejected[mk] = struct{}{}
			}
			continue
		}
		if probe.matchesRaw(recRaw, m.Spec.ReqTimestampMock, baseOpts) {
			if !allowPoll {
				if !probe.hasCQLNorm || fitIDMatchScore(recRaw, probe.raw) == 4 {
					return m, false, false
				}
				if firstMatch == nil {
					firstMatch = m
				}
			} else {
				allMatches = append(allMatches, m)
			}
		} else if hasKey {
			rejected[mk] = struct{}{}
		}
	}
	if allowPoll {
		return pickPollOrFirst(allMatches)
	}
	if firstMatch != nil {
		return firstMatch, false, false
	}
	return nil, false, false
}

type genericSpentBgCacheSlot struct{}

type genericSpentBgCacheKey struct {
	rev         uint64
	revKind     uint64
	outRev      uint64
	stageGen    uint64
	stageKind   uint64
	isOutside   bool
	outsideView bool
}

type genericSpentBgCache struct {
	mu       sync.Mutex
	valid    bool
	key      genericSpentBgCacheKey
	mocks    []*models.Mock
	building map[genericSpentBgCacheKey]chan struct{}
}

type genericSpentBgRevReader interface {
	Revision() uint64
	RevisionByKind(models.Kind) uint64
	OutsidePoolRevision(models.Kind) uint64
}

func sampleGenericSpentBgCacheKey(mockDb integrations.MockMemDb) (genericSpentBgCacheKey, bool) {
	if mockDb == nil || !integrations.ExactServing(mockDb) {
		return genericSpentBgCacheKey{}, false
	}
	rr, okR := mockDb.(genericSpentBgRevReader)
	sg, okS := mockDb.(integrations.StagingGenerations)
	if !okR || !okS {
		return genericSpentBgCacheKey{}, false
	}
	rev := rr.Revision()
	revKind := rr.RevisionByKind(models.GENERIC)
	outRev := rr.OutsidePoolRevision(models.GENERIC)
	stageGen := sg.StagingGeneration()
	stageKind := sg.StagingGenerationByKind(models.GENERIC)
	if !integrations.KeptGeneration(rev) || !integrations.KeptGeneration(revKind) ||
		!integrations.KeptGeneration(outRev) || !integrations.KeptGeneration(stageGen) ||
		!integrations.KeptGeneration(stageKind) {
		return genericSpentBgCacheKey{}, false
	}
	return genericSpentBgCacheKey{
		rev:         rev,
		revKind:     revKind,
		outRev:      outRev,
		stageGen:    stageGen,
		stageKind:   stageKind,
		isOutside:   integrations.IsOutsideTest(mockDb),
		outsideView: integrations.OutsideTestView(mockDb),
	}, true
}

// genericSpentBackgroundCached returns integrations.SpentBackground(mockDb,
// models.GENERIC) cached across calls while exact-mode revision and staging
// generations remain unchanged, preventing repeated O(N) scans over 30k-mock
// stores when no background mock has been consumed.
func genericSpentBackgroundCached(mockDb integrations.MockMemDb) []*models.Mock {
	key, okKey := sampleGenericSpentBgCacheKey(mockDb)
	if !okKey {
		return integrations.SpentBackground(mockDb, models.GENERIC)
	}
	keepDb := genericKeepDB(mockDb)
	if keepDb == nil {
		return integrations.SpentBackground(mockDb, models.GENERIC)
	}
	v, kept := integrations.Keep(keepDb, genericSpentBgCacheSlot{}, func() any {
		return &genericSpentBgCache{}
	})
	if !kept {
		return integrations.SpentBackground(mockDb, models.GENERIC)
	}
	cache, _ := v.(*genericSpentBgCache)
	if cache == nil {
		return integrations.SpentBackground(mockDb, models.GENERIC)
	}
	var buildCh chan struct{}
	for {
		hit, waitCh, gotHit := func() ([]*models.Mock, chan struct{}, bool) {
			cache.mu.Lock()
			defer cache.mu.Unlock()
			if cache.valid && cache.key == key {
				return cache.mocks, nil, true
			}
			if cache.building != nil {
				if ch, busy := cache.building[key]; busy {
					return nil, ch, false
				}
			} else {
				cache.building = make(map[genericSpentBgCacheKey]chan struct{}, 2)
			}
			buildCh = make(chan struct{})
			cache.building[key] = buildCh
			return nil, nil, false
		}()
		if gotHit {
			return hit
		}
		if waitCh != nil {
			<-waitCh
			if k2, ok2 := sampleGenericSpentBgCacheKey(mockDb); !ok2 || k2 != key {
				return integrations.SpentBackground(mockDb, models.GENERIC)
			}
			continue
		}
		break
	}
	defer func() {
		if buildCh != nil {
			func() {
				cache.mu.Lock()
				defer cache.mu.Unlock()
				delete(cache.building, key)
			}()
			close(buildCh)
		}
	}()
	spent := integrations.SpentBackground(mockDb, models.GENERIC)
	if keyAfter, okAfter := sampleGenericSpentBgCacheKey(mockDb); okAfter && keyAfter == key {
		func() {
			cache.mu.Lock()
			defer cache.mu.Unlock()
			cache.key = key
			cache.mocks = spent
			cache.valid = true
		}()
	}
	return spent
}

// findExactSpentBackgroundRead checks SpentBackground (latest first, skipping
// deliveries, paged answers, per-test mocks, and refused mocks) for an exact or
// protocol-framing-normalized match to reqBuff BEFORE Door (d) runs, so a known
// read recorded outside a test always repeats its own answer instead of being
// matched as a look-alike to another unused recording.
func findExactSpentBackgroundRead(mockDb integrations.MockMemDb, reqBuff [][]byte, baseOpts dynamicval.Options, refused map[any]struct{}) (*models.Mock, bool) {
	spentBg := genericSpentBackgroundCached(mockDb)
	if len(spentBg) == 0 {
		return nil, false
	}
	probe, ok := prepareNormalizedLiveReadProbe(reqBuff)
	if !ok {
		return nil, false
	}
	useDedup := !outsideRuleABypassFastPathForTest.Load() && len(spentBg) >= 8
	type spentMissKey struct {
		sig       genericReqPayloadSig
		recAtUnix int64
	}
	var rejected map[spentMissKey]struct{}
	if useDedup {
		rejected = make(map[spentMissKey]struct{}, 16)
	}
	for i := len(spentBg) - 1; i >= 0; i-- {
		m := spentBg[i]
		if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericResponses) == 0 {
			continue
		}
		if models.IsMessageDelivery(m) || hasGenericMorePagesMark(m.Spec.GenericResponses) {
			continue
		}
		if isRefusedMock(refused, m) || genericMockHasRequestMask(m) {
			continue
		}
		var mk spentMissKey
		hasKey := false
		if useDedup {
			if rSig, okSig := genericSingleReqSig(m); okSig {
				mk.sig = rSig
				if probe.hasCQLNorm {
					mk.recAtUnix = m.Spec.ReqTimestampMock.UnixNano()
				}
				hasKey = true
				if _, miss := rejected[mk]; miss {
					continue
				}
			}
		}
		recRaw, okRec := recordedPayloadsBytes(m.Spec.GenericRequests, 64*1024)
		if !okRec {
			if hasKey {
				rejected[mk] = struct{}{}
			}
			continue
		}
		if probe.matchesRaw(recRaw, m.Spec.ReqTimestampMock, baseOpts) {
			return m, true
		}
		if hasKey {
			rejected[mk] = struct{}{}
		}
	}
	return nil, false
}

// findNextUnusedSameRecordedCall searches unused own recordings in recorded
// order for the next unconsumed mock whose recorded request equals answered's
// recorded request (literally, or up to AMQP setup channel/connection_name,
// CQL stream ID and default timestamp, or LDAP message ID), ensuring repeated
// reads advance through all recorded answers in order (e.g. NEW -> PAID ->
// PAID, PENDING -> ACTIVE -> ACTIVE) before repeating the latest one.
func findNextUnusedSameRecordedCall(answered *models.Mock, unusedOwn []*models.Mock, skipFn func(*models.Mock) bool) *models.Mock {
	if answered == nil || len(answered.Spec.GenericRequests) == 0 || len(unusedOwn) == 0 {
		return nil
	}
	ansRaw, okAns := recordedPayloadsBytes(answered.Spec.GenericRequests, 64*1024)
	if !okAns || len(ansRaw) == 0 {
		return nil
	}
	ansAMQPNorm, hasAnsAMQP := normalizeAMQPSetupForColdCache(ansRaw)
	ansCQLNorm, ansCQLTS, hasAnsCQL := normalizeCQLForColdCache(ansRaw)
	var ansLDAPNorm []byte
	var hasAnsLDAP bool
	if op, okOp := parseLDAPBERRequestOp(ansRaw); okOp && (op == 0x60 || op == 0x63 || op == 0x6e) {
		ansLDAPNorm, hasAnsLDAP = normalizeLDAPMessageID(ansRaw)
	}
	ansCHNorm, hasAnsCH := normalizeClickHouseQueryForColdCache(ansRaw)
	ansBoltNorm, hasAnsBolt := normalizeBoltBookmarksForColdCache(ansRaw)
	ansTDSNorm, hasAnsTDS := normalizeTDSForColdCache(ansRaw)
	ansMCBinNorm, hasAnsMCBin := normalizeMemcachedBinaryReadForColdCache(ansRaw)
	for _, cand := range unusedOwn {
		if cand == nil || cand == answered || len(cand.Spec.GenericRequests) == 0 || len(cand.Spec.GenericResponses) == 0 {
			continue
		}
		if skipFn != nil && skipFn(cand) {
			continue
		}
		if models.IsMessageDelivery(cand) {
			continue
		}
		candRaw, okCand := recordedPayloadsBytes(cand.Spec.GenericRequests, 64*1024)
		if !okCand || len(candRaw) == 0 {
			continue
		}
		if bytes.Equal(ansRaw, candRaw) {
			return cand
		}
		if hasAnsAMQP {
			if candAMQPNorm, okA := normalizeAMQPSetupForColdCache(candRaw); okA && bytes.Equal(ansAMQPNorm, candAMQPNorm) {
				return cand
			}
		}
		if hasAnsCQL {
			if candCQLNorm, candCQLTS, okC := normalizeCQLForColdCache(candRaw); okC &&
				len(candCQLTS) == len(ansCQLTS) && bytes.Equal(ansCQLNorm, candCQLNorm) {
				return cand
			}
		}
		if hasAnsLDAP {
			if candLDAPNorm, okL := normalizeLDAPMessageID(candRaw); okL && bytes.Equal(ansLDAPNorm, candLDAPNorm) {
				return cand
			}
		}
		if hasAnsCH {
			if candCHNorm, okCH := normalizeClickHouseQueryForColdCache(candRaw); okCH && bytes.Equal(ansCHNorm, candCHNorm) {
				return cand
			}
		}
		if hasAnsBolt {
			if candBoltNorm, okB := normalizeBoltBookmarksForColdCache(candRaw); okB && bytes.Equal(ansBoltNorm, candBoltNorm) {
				return cand
			}
		}
		if hasAnsTDS {
			if candTDSNorm, okT := normalizeTDSForColdCache(candRaw); okT && bytes.Equal(ansTDSNorm, candTDSNorm) {
				return cand
			}
		}
		if hasAnsMCBin {
			if candMCBinNorm, okM := normalizeMemcachedBinaryReadForColdCache(candRaw); okM && bytes.Equal(ansMCBinNorm, candMCBinNorm) {
				return cand
			}
		}
	}
	return nil
}

// isOwnSameClockDistanceDateFit reports whether an unused own recording differs
// from reqBuff solely in ISO YYYY-MM-DD calendar date(s) shifted by the same
// day distance as liveClock - recordedAt (e.g. D-1 -> D on a +1 day replay).
// Such an own fit stands at the same door as an equal recording and must not be
// preempted by another test's equal recording in ColdCacheReadPool.
func isOwnSameClockDistanceDateFit(matched *models.Mock, reqBuff [][]byte, baseOpts dynamicval.Options) bool {
	if matched == nil || len(matched.Spec.GenericRequests) == 0 || matched.Spec.ReqTimestampMock.IsZero() {
		return false
	}
	total := totalBytes(reqBuff)
	if total < 10 || total > 64*1024 {
		return false
	}
	recRaw, ok := recordedPayloadsBytes(matched.Spec.GenericRequests, 64*1024)
	if !ok || len(recRaw) != total {
		return false
	}
	liveRaw := joinChunksBounded(reqBuff, total)
	if bytes.Equal(recRaw, liveRaw) {
		return false
	}
	liveNow := time.Now()
	if !baseOpts.Now.IsZero() {
		liveNow = baseOpts.Now
	}
	recAt := matched.Spec.ReqTimestampMock
	if !dynamicval.ClockDayMoved(recAt, liveNow) {
		return false
	}
	checkOpts := baseOpts
	checkOpts.RecordedAt = recAt
	checkOpts.Now = liveNow
	sawDateShift := false
	i := 0
	for i < total {
		if recRaw[i] == liveRaw[i] {
			i++
			continue
		}
		// Locate a 10-byte YYYY-MM-DD token covering offset i (handles
		// prefixes ending in '-' or digits such as "report-2026-11-30").
		foundDateEnd := -1
		lo := i - 9
		if lo < 0 {
			lo = 0
		}
		hi := i
		if hi > total-10 {
			hi = total - 10
		}
		for s := lo; s <= hi; s++ {
			if recRaw[s+4] != '-' || recRaw[s+7] != '-' || liveRaw[s+4] != '-' || liveRaw[s+7] != '-' {
				continue
			}
			recTok := string(recRaw[s : s+10])
			liveTok := string(liveRaw[s : s+10])
			_, rSep, rOK := parseCalendarDateToken(recTok)
			_, lSep, lOK := parseCalendarDateToken(liveTok)
			if !rOK || !lOK || rSep != '-' || lSep != '-' {
				continue
			}
			if !dynamicval.SameClockDateInKnownZones(recTok, liveTok, checkOpts) {
				continue
			}
			foundDateEnd = s + 10
			break
		}
		if foundDateEnd < 0 {
			return false
		}
		sawDateShift = true
		i = foundDateEnd
	}
	return sawDateShift
}

func stripLeadingSQLComments(s string) string {
	for {
		s = strings.TrimSpace(s)
		if strings.HasPrefix(s, "--") {
			if nl := strings.IndexByte(s, '\n'); nl >= 0 {
				s = s[nl+1:]
				continue
			}
			return ""
		}
		if strings.HasPrefix(s, "/*") {
			if end := strings.Index(s[2:], "*/"); end >= 0 {
				s = s[end+4:]
				continue
			}
			return ""
		}
		return s
	}
}

// hasGenericMorePagesMark reports whether a recorded generic response carries
// a protocol-level "more pages / open cursor" continuation marker (a loaned
// answer from background/start-up must be whole). Currently detects
// Cassandra native protocol v3..v5 RESULT:ROWS (opcode 0x08, kind 0x0002) with
// Has_more_pages flag (bit 0x0002) set (bare or inside a v5 segment).
func hasGenericMorePagesMark(resps []models.Payload) bool {
	if len(resps) == 0 {
		return false
	}
	var raw []byte
	for _, p := range resps {
		if len(p.Message) != 1 {
			continue
		}
		msg := p.Message[0]
		switch msg.Type {
		case models.String:
			s := msg.Data
			if len(s) > 64-len(raw) {
				s = s[:64-len(raw)]
			}
			raw = append(raw, s...)
		case binaryPayload:
			// Decode ONLY a bounded prefix (up to 96 base64 chars = 72 bytes)
			// so multi-MiB responses (e.g. 8x16 MiB) never allocate megabytes
			// just to inspect the 25-byte CQL RESULT:ROWS header.
			b64 := msg.Data
			if len(b64) > 96 {
				b64 = b64[:96]
			}
			b64 = strings.TrimRight(b64, " \t\r\n")
			if rem := len(b64) % 4; rem != 0 {
				b64 = b64[:len(b64)-rem]
			}
			if len(b64) == 0 {
				continue
			}
			dec, err := base64.StdEncoding.DecodeString(b64)
			if err != nil {
				return false
			}
			raw = append(raw, dec...)
		}
		if len(raw) >= 64 {
			break
		}
	}
	if len(raw) < 17 {
		return false
	}
	// Check bare CQL v3..v5 response frame (version 0x83..0x85) or v5 segment.
	cql := raw
	if len(raw) >= 23 && (raw[2]&0xfc) == 0 {
		hdr24 := uint32(raw[0]) | uint32(raw[1])<<8 | uint32(raw[2])<<16
		payloadLen := int(hdr24 & 0x1ffff)
		if payloadLen >= 17 && len(raw) >= 6+17 && raw[6] == 0x85 {
			cql = raw[6:]
		}
	}
	if len(cql) < 17 {
		return false
	}
	ver := cql[0]
	flagsByte := cql[1]
	if ver < 0x83 || ver > 0x85 || flagsByte&^0x0f != 0 || cql[4] != 0x08 {
		return false
	}
	// If COMPRESS (0x01), CUSTOM_PAYLOAD (0x04), or WARNING (0x08) is set,
	// the body layout is compressed or carries variable-length preambles; lend
	// when in doubt rather than misreading kind/flags.
	if flagsByte&(0x01|0x04|0x08) != 0 {
		return false
	}
	bodyOff := 9
	// TRACING flag (0x02) prepends a 16-byte tracing UUID before the RESULT body.
	if flagsByte&0x02 != 0 {
		bodyOff += 16
	}
	if len(cql) < bodyOff+8 {
		return false
	}
	kind := binary.BigEndian.Uint32(cql[bodyOff : bodyOff+4])
	if kind != 0x0002 { // ROWS
		return false
	}
	flags := binary.BigEndian.Uint32(cql[bodyOff+4 : bodyOff+8])
	return flags&0x0002 != 0 // Has_more_pages
}

func isBoltReadOnlyMatch(cypher string) bool {
	// Tokenize into uppercase identifier words (stripping string literals),
	// distinguishing Cypher CALL {... } / CALL (...) subqueries (still scanned
	// for write clauses) from procedure calls `CALL proc.name` (not a read).
	var words []string
	var cur strings.Builder
	inSingle, inDouble, inBacktick := false, false, false
	hasUnknownProcCall := false
	hasReadOnlyProcCall := false
	flushAt := func(endIdx int) {
		if cur.Len() == 0 {
			return
		}
		w := strings.ToUpper(cur.String())
		cur.Reset()
		if w == "CALL" {
			j := endIdx
			for j < len(cypher) && (cypher[j] == ' ' || cypher[j] == '\t' || cypher[j] == '\r' || cypher[j] == '\n') {
				j++
			}
			if j >= len(cypher) || (cypher[j] != '{' && cypher[j] != '(') {
				k := j
				for k < len(cypher) && (unicode.IsLetter(rune(cypher[k])) || unicode.IsDigit(rune(cypher[k])) || cypher[k] == '_' || cypher[k] == '.') {
					k++
				}
				proc := strings.ToLower(cypher[j:k])
				switch proc {
				case "db.index.fulltext.querynodes", "db.index.fulltext.queryrelationships",
					"db.labels", "db.relationshiptypes", "db.propertykeys",
					"dbms.components", "db.schema.visualization",
					"db.schema.nodetypeproperties", "db.schema.reltypeproperties":
					hasReadOnlyProcCall = true
				default:
					hasUnknownProcCall = true
				}
			}
		}
		words = append(words, w)
	}
	for i := 0; i < len(cypher); i++ {
		c := cypher[i]
		if inSingle {
			if c == '\\' && i+1 < len(cypher) {
				i++
			} else if c == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			if c == '\\' && i+1 < len(cypher) {
				i++
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inBacktick {
			if c == '`' {
				inBacktick = false
			}
			continue
		}
		switch c {
		case '\'':
			flushAt(i)
			inSingle = true
		case '"':
			flushAt(i)
			inDouble = true
		case '`':
			flushAt(i)
			inBacktick = true
		default:
			if unicode.IsLetter(rune(c)) || c == '_' {
				cur.WriteByte(c)
			} else {
				flushAt(i)
			}
		}
	}
	flushAt(len(cypher))
	if len(words) == 0 || hasUnknownProcCall {
		return false
	}
	startsRead := words[0] == "MATCH" || words[0] == "RETURN" ||
		words[0] == "UNWIND" || words[0] == "WITH" ||
		(words[0] == "CALL" && hasReadOnlyProcCall) ||
		(len(words) >= 2 && words[0] == "OPTIONAL" && words[1] == "MATCH")
	if !startsRead {
		return false
	}
	for _, w := range words {
		switch w {
		case "CREATE", "MERGE", "SET", "DELETE", "DETACH", "REMOVE", "DROP":
			return false
		}
	}
	return true
}

// splitAMQP091RequestUnits decomposes an AMQP 0-9-1 wire buffer into discrete
// client request units (each basic.publish + its content header + body frames
// is one unit; each other method frame is one unit; type-8 heartbeats are
// skipped). Returns nil when raw is not valid AMQP 0-9-1 or has fewer than 2
// units.
func splitAMQP091RequestUnits(raw []byte) (units [][]byte, hasHeartbeat bool) {
	return splitAMQP091RequestUnitsMin(raw, 2)
}

func splitAMQP091RequestUnitsMin(raw []byte, minUnits int) (units [][]byte, hasHeartbeat bool) {
	frames, ok := parseAMQP091Frames(raw)
	if !ok || len(frames) == 0 {
		return nil, false
	}
	i := 0
	for i < len(frames) {
		f := frames[i]
		if f.frameType == 8 {
			hasHeartbeat = true
			i++
			continue
		}
		if f.frameType != 1 || len(f.payload) < 4 {
			return nil, hasHeartbeat
		}
		method := binary.BigEndian.Uint32(f.payload[0:4])
		if method == (60<<16)|40 { // basic.publish
			start := i
			ch := f.channel
			i++
			for i < len(frames) && frames[i].frameType == 8 {
				hasHeartbeat = true
				i++
			}
			if i >= len(frames) || frames[i].frameType != 2 || frames[i].channel != ch || len(frames[i].payload) < 12 {
				return nil, hasHeartbeat
			}
			bodySize := binary.BigEndian.Uint64(frames[i].payload[4:12])
			unitFrames := []amqp091Frame{frames[start], frames[i]}
			i++
			var gotBody uint64
			for i < len(frames) {
				if frames[i].frameType == 8 {
					hasHeartbeat = true
					i++
					continue
				}
				if frames[i].frameType == 3 && frames[i].channel == ch && gotBody < bodySize {
					unitFrames = append(unitFrames, frames[i])
					gotBody += uint64(len(frames[i].payload))
					i++
					continue
				}
				break
			}
			if gotBody != bodySize {
				return nil, hasHeartbeat
			}
			units = append(units, encodeAMQP091FramesWire(unitFrames))
			continue
		}
		units = append(units, encodeAMQP091FramesWire([]amqp091Frame{f}))
		i++
	}
	if len(units) < minUnits {
		return nil, hasHeartbeat
	}
	return units, hasHeartbeat
}

// tryMatchGluedAMQP091Units handles two or more AMQP 0-9-1 request units
// coalesced into one TCP read (e.g. two correlated confirmed publishes sent
// within the 10 ms quiet window, or an answered publish glued with a
// no-confirm publish). Each unit is matched independently against unused own
// then unused background recordings (or unconfirmed no-reply units), consumed
// at most once, and responses are concatenated in live unit order with
// per-unit channel rewriting.
func tryMatchGluedAMQP091Units(
	ctx context.Context,
	logger *zap.Logger,
	reqBuff [][]byte,
	serving, mockDb integrations.MockMemDb,
	ownMocks, bgMocks []*models.Mock,
	baseOpts dynamicval.Options,
	confirmed map[uint16]bool,
	useOutsidePool, outside bool,
) (bool, []models.Payload) {
	total := totalBytes(reqBuff)
	if total < 16 || total > maxGenericDynamicValBytes {
		return false, nil
	}
	liveRaw := joinChunksBounded(reqBuff, total)
	units, hasHB := splitAMQP091RequestUnits(liveRaw)
	if len(units) < 2 {
		return false, nil
	}

	usedMock := make(map[*models.Mock]bool, len(units))
	filterUnused := func(list []*models.Mock) []*models.Mock {
		if len(list) == 0 {
			return nil
		}
		out := make([]*models.Mock, 0, len(list))
		for _, m := range list {
			if m != nil && !usedMock[m] {
				out = append(out, m)
			}
		}
		return out
	}

	type gluedStep struct {
		unitRaw []byte
		matched *models.Mock
		inBg    bool
		dynOut  genericDynamicMatchOutcome
		noReply bool
	}
	steps := make([]gluedStep, 0, len(units))
	for _, u := range units {
		if ctx != nil && ctx.Err() != nil {
			return false, nil
		}
		uBuff := [][]byte{u}
		uOwn := filterUnused(ownMocks)
		uBg := filterUnused(bgMocks)

		var matched *models.Mock
		dynOut := genericDynamicMatchOutcome{index: -1}
		inBg := false

		// 1. Exact literal match (own then bg).
		if idx := findLiteralExactMatch(uOwn, uBuff); idx != -1 {
			matched = uOwn[idx]
		} else if idx := findLiteralExactMatch(uBg, uBuff); idx != -1 {
			matched = uBg[idx]
			inBg = true
		}
		// 2. Dynamic match (own then bg).
		if matched == nil && len(uOwn) > 0 {
			dynOut = findDynamicValMatchOutcomeWithOpts(ctx, uOwn, uBuff, mockDb, baseOpts, logger)
			if dynOut.index != -1 {
				matched = uOwn[dynOut.index]
			}
		}
		if matched == nil && len(uBg) > 0 {
			dynOut = findDynamicValMatchOutcomeWithOpts(ctx, uBg, uBuff, mockDb, baseOpts, logger)
			if dynOut.index != -1 {
				matched = uBg[dynOut.index]
				inBg = true
			}
		}
		if matched != nil {
			usedMock[matched] = true
			steps = append(steps, gluedStep{
				unitRaw: u,
				matched: matched,
				inBg:    inBg,
				dynOut:  dynOut,
			})
			continue
		}
		// 3. Unconfirmed no-reply unit fallback (handles mixed [P1->deliver, P2->hb]).
		if isAMQP091NoReplyLiveCall(uBuff, confirmed) {
			steps = append(steps, gluedStep{
				unitRaw: u,
				noReply: true,
			})
			continue
		}
		return false, nil
	}

	// If every glued unit fell back to noReply (no answered mock matched),
	// defer the entire call to tryMatchAMQP091NoReply so all units are claimed
	// atomically in one transaction with zero partial leaks.
	matchedAnyAnswered := false
	for _, st := range steps {
		if !st.noReply {
			matchedAnyAnswered = true
			break
		}
	}
	if !matchedAnyAnswered {
		return false, nil
	}

	// Pre-validate every noReply step BEFORE consuming any answered mock so a
	// refused later unit (same exchange + routing_key with changed body against
	// an unused own publish) never leaks an earlier step's consumption. Track
	// tentative per-mock unit claims across multiple noReply steps in the same
	// glued call so two steps cannot double-claim one recorded publish.
	remOwn := filterUnused(ownMocks)
	if len(remOwn) > 0 {
		echo, echoEpoch, scopeKey, hasScope := getGenericDynamicEcho(mockDb)
		tentativeUsed := make(map[string][]bool)
		for _, st := range steps {
			if !st.noReply {
				continue
			}
			luList, _, ok := extractAMQP091NoReplyUnits(st.unitRaw, confirmed)
			if !ok || len(luList) == 0 {
				return false, nil
			}
			for _, lu := range luList {
				if !lu.isPublish {
					continue
				}
				matchedUnit := false
				hasSameRouteOwn := false
				for _, m := range remOwn {
					if m == nil || !isAMQPResponseHeartbeatOrEmpty(m.Spec.GenericResponses) {
						continue
					}
					recPrep := echo.getOrPrepareCandidate(m, echoEpoch)
					if recPrep == nil || len(recPrep.raw) < 8 {
						continue
					}
					rUnits, _, rOK := extractAMQP091NoReplyUnits(recPrep.raw, nil)
					if !rOK {
						continue
					}
					used, okCached := tentativeUsed[m.Name]
					if !okCached || len(used) != len(rUnits) {
						used = echo.getAMQPUnitUsed(echoEpoch, scopeKey, hasScope, genericUnitMockKey("", m), false, len(rUnits))
						tentativeUsed[m.Name] = used
					}
					for ui, ru := range rUnits {
						if used[ui] || !ru.isPublish {
							continue
						}
						if ru.exchange == lu.exchange && ru.routingKey == lu.routingKey {
							hasSameRouteOwn = true
						}
						opts := baseOpts
						opts.RecordedAt = m.Spec.ReqTimestampMock
						sess := newDynamicMatchSession(ctx, opts, echo, scopeKey, hasScope)
						if h, v := matchAMQP091Frames(sess, ru.raw, lu.raw); h && !v.isRefused() {
							used[ui] = true
							matchedUnit = true
							break
						}
					}
					if matchedUnit {
						break
					}
				}
				if !matchedUnit && hasSameRouteOwn {
					return false, nil
				}
			}
		}
	}

	// Commit every step in live order and join responses.
	var joined []models.Payload
	for _, st := range steps {
		uBuff := [][]byte{st.unitRaw}
		if st.noReply {
			uOwn := filterUnused(ownMocks)
			uBg := filterUnused(bgMocks)
			out, resp, _ := tryMatchAMQP091NoReply(
				ctx, logger, uBuff, sentKey(uBuff), serving, mockDb,
				uOwn, uBg, baseOpts, confirmed, useOutsidePool, outside,
			)
			if out == amqpNoReplyRefused || out == amqpNoReplyNotApplicable {
				return false, nil
			}
			joined = append(joined, resp...)
			continue
		}
		resp := make([]models.Payload, len(st.matched.Spec.GenericResponses))
		copy(resp, st.matched.Spec.GenericResponses)
		resp = rewriteAMQP091ResponseChannel(st.matched.Spec.GenericRequests, uBuff, resp)
		updatedMock := *st.matched
		updatedMock.TestModeInfo.IsFiltered = false
		updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
		if !genericFinalMayServe(mockDb, st.matched, uBuff, nil) {
			return false, nil
		}
		var ok bool
		if st.inBg {
			ok = consumeGenericMock(serving, mockDb, st.matched, &updatedMock, useOutsidePool, false)
		} else {
			ok = consumeOwnAndRecordLive(serving, mockDb, st.matched, &updatedMock, useOutsidePool, outside, uBuff, sentKey(uBuff))
		}
		if !ok {
			return false, nil
		}
		invalidateGenericStagedSnapshotForDB(mockDb)
		if st.inBg {
			noteGenericBgServed(logger, mockDb, st.matched)
		}
		stateServed(ctx, st.matched, uBuff)
		if len(st.dynOut.bindings) > 0 {
			recordGenericDynamicBindings(mockDb, st.dynOut)
		}
		if st.dynOut.index != -1 {
			noteGenericDynamicValServe(logger, mockDb, updatedMock.Name, st.dynOut)
		}
		joined = append(joined, resp...)
	}
	if len(joined) == 0 && hasHB {
		joined = amqp091HeartbeatPayload()
	}
	return true, joined
}

// splitLDAPMessages splits a buffer containing two or more concatenated RFC
// 4511 BER SEQUENCE (0x30) LDAP messages into individual message slices.
func splitLDAPMessages(raw []byte) [][]byte {
	return splitLDAPMessagesMin(raw, 2)
}

func splitLDAPMessagesMin(raw []byte, minMsgs int) [][]byte {
	if len(raw) < 7 || raw[0] != 0x30 {
		return nil
	}
	var msgs [][]byte
	pos := 0
	for pos < len(raw) {
		if raw[pos] != 0x30 || pos+2 > len(raw) {
			return nil
		}
		lenByte := raw[pos+1]
		var hdrLen, bodyLen int
		if lenByte < 0x80 {
			hdrLen = 2
			bodyLen = int(lenByte)
		} else {
			nBytes := int(lenByte & 0x7f)
			if nBytes == 0 || nBytes > 4 || pos+2+nBytes > len(raw) {
				return nil
			}
			for i := 0; i < nBytes; i++ {
				bodyLen = (bodyLen << 8) | int(raw[pos+2+i])
			}
			hdrLen = 2 + nBytes
		}
		msgEnd := pos + hdrLen + bodyLen
		if bodyLen < 5 || msgEnd > len(raw) {
			return nil
		}
		msg := raw[pos:msgEnd]
		if _, ok := parseLDAPBERRequestOp(msg); !ok {
			return nil
		}
		msgs = append(msgs, msg)
		pos = msgEnd
	}
	if len(msgs) < minMsgs {
		return nil
	}
	return msgs
}

// filterAMQPNonLastSplitResponse strips basic.deliver (60,60) + its content
// header/body frames and channel.close-ok (20,41) from non-last units of a
// split AMQP recording so consumer deliveries and close-ok are sent ONLY once
// on the final unit.
func filterAMQPNonLastSplitResponse(resps []models.Payload) []models.Payload {
	raw, ok := recordedPayloadsBytes(resps, maxGenericDynamicValBytes)
	if !ok || len(raw) < 8 {
		return resps
	}
	frames, ok := parseAMQP091Frames(raw)
	if !ok || len(frames) == 0 {
		return resps
	}
	var kept []byte
	changed := false
	skipContent := false
	for _, f := range frames {
		if f.frameType == 1 && len(f.payload) >= 4 {
			classID := binary.BigEndian.Uint16(f.payload[0:2])
			methodID := binary.BigEndian.Uint16(f.payload[2:4])
			if classID == 60 && methodID == 60 { // basic.deliver
				skipContent = true
				changed = true
				continue
			}
			skipContent = false
			if classID == 20 && methodID == 41 { // channel.close-ok
				changed = true
				continue
			}
		} else if skipContent && (f.frameType == 2 || f.frameType == 3) {
			changed = true
			continue
		} else {
			skipContent = false
		}
		kept = append(kept, f.frameType)
		kept = binary.BigEndian.AppendUint16(kept, f.channel)
		kept = binary.BigEndian.AppendUint32(kept, uint32(len(f.payload)))
		kept = append(kept, f.payload...)
		kept = append(kept, 0xce)
	}
	if !changed {
		return resps
	}
	if len(kept) == 0 {
		return nil
	}
	return []models.Payload{{
		Origin: models.FromServer,
		Message: []models.OutputBinary{{
			Type: binaryPayload,
			Data: base64.StdEncoding.EncodeToString(kept),
		}},
	}}
}

// tryMatchAMQP091MultiUnitRecording handles the reverse of gluing: when the
// recorder coalesced multiple AMQP units into one recording before a server
// answer (e.g. [P1, P2] -> [ack 2, multiple]) and live replay sends [P1] then
// [P2] separately. Each live unit claims its matching recorded unit via
// amqpUnitUsed, receives the recording's response (channel-rewritten), and
// consumes the recording once all its units are claimed.
func tryMatchAMQP091MultiUnitRecording(
	ctx context.Context,
	logger *zap.Logger,
	reqBuff [][]byte,
	serving, mockDb integrations.MockMemDb,
	ownMocks, bgMocks []*models.Mock,
	baseOpts dynamicval.Options,
	useOutsidePool, outside bool,
) (bool, []models.Payload) {
	if ctx != nil && ctx.Err() != nil {
		return false, nil
	}
	total := totalBytes(reqBuff)
	if total < 8 || total > maxGenericDynamicValBytes {
		return false, nil
	}
	liveRaw := joinChunksBounded(reqBuff, total)
	lUnits, _ := splitAMQP091RequestUnitsMin(liveRaw, 1)
	if len(lUnits) < 1 {
		return false, nil
	}
	echo, echoEpoch, scopeKey, hasScope := getGenericDynamicEcho(mockDb)
	if echo == nil {
		return false, nil
	}

	trySlice := func(cands []*models.Mock, inBg bool) (bool, []models.Payload) {
		type amqpSplitFit struct {
			mock          *models.Mock
			rUnitsLen     int
			claims        []amqpUnitClaim
			learned       []genericDynamicBinding
			matchedRecRaw []byte
			anyUnclear    bool
			unclearCount  int
		}
		for attempt := 0; attempt < 4; attempt++ {
			var best *amqpSplitFit
			for _, m := range cands {
				if ctx != nil && ctx.Err() != nil {
					return false, nil
				}
				if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericResponses) == 0 {
					continue
				}
				if isAMQPResponseHeartbeatOrEmpty(m.Spec.GenericResponses) {
					continue
				}
				recPrep := echo.getOrPrepareCandidate(m, echoEpoch)
				if recPrep == nil || len(recPrep.raw) < 8 {
					continue
				}
				rUnits, _ := splitAMQP091RequestUnitsMin(recPrep.raw, 2)
				if len(rUnits) <= len(lUnits) {
					continue
				}
				mockUnitKey := genericUnitMockKey("", m)
				used := echo.getAMQPUnitUsed(echoEpoch, scopeKey, hasScope, mockUnitKey, inBg, len(rUnits))
				var claims []amqpUnitClaim
				var learned []genericDynamicBinding
				matchedAll := true
				var matchedRecRaw []byte
				candUnclear := false
				candUnclearCount := 0
				for _, lu := range lUnits {
					if ctx != nil && ctx.Err() != nil {
						return false, nil
					}
					foundIdx := -1
					foundUnclear := true
					foundUnclearCount := 0
					var foundRecRaw []byte
					var foundBindings []genericDynamicBinding
					for ui, ru := range rUnits {
						if used[ui] {
							continue
						}
						opts := baseOpts
						opts.RecordedAt = m.Spec.ReqTimestampMock
						sess := newDynamicMatchSession(ctx, opts, echo, scopeKey, hasScope)
						h, v := matchAMQP091Frames(sess, ru, lu)
						if sess.aborted {
							return false, nil
						}
						if !h || v.isRefused() {
							continue
						}
						if foundIdx < 0 || (foundUnclear && !sess.anyUnclear) || (foundUnclear == sess.anyUnclear && sess.unclearCount < foundUnclearCount) {
							foundIdx = ui
							foundUnclear = sess.anyUnclear
							foundUnclearCount = sess.unclearCount
							foundRecRaw = ru
							foundBindings = sess.bindings
							if !foundUnclear {
								break
							}
						}
					}
					if foundIdx < 0 {
						matchedAll = false
						break
					}
					used[foundIdx] = true
					matchedRecRaw = foundRecRaw
					learned = append(learned, foundBindings...)
					if foundUnclear {
						candUnclear = true
						candUnclearCount += foundUnclearCount
					}
					claims = append(claims, amqpUnitClaim{
						key:     amqpUnitMapKey(scopeKey, hasScope, mockUnitKey, inBg),
						total:   len(rUnits),
						unitIdx: foundIdx,
					})
				}
				if !matchedAll || len(claims) == 0 {
					continue
				}
				if !genericFinalMayServe(mockDb, m, reqBuff, nil) {
					continue
				}
				if best == nil || (best.anyUnclear && !candUnclear) || (best.anyUnclear == candUnclear && candUnclearCount < best.unclearCount) {
					best = &amqpSplitFit{
						mock:          m,
						rUnitsLen:     len(rUnits),
						claims:        claims,
						learned:       learned,
						matchedRecRaw: matchedRecRaw,
						anyUnclear:    candUnclear,
						unclearCount:  candUnclearCount,
					}
					if !best.anyUnclear {
						break
					}
				}
			}
			if best == nil {
				return false, nil
			}
			if ctx != nil && ctx.Err() != nil {
				return false, nil
			}
			if !echo.claimAMQPUnitsAtomic(echoEpoch, best.claims) {
				continue
			}
			m := best.mock
			allUsed := echo.allAMQPUnitsUsed(echoEpoch, scopeKey, hasScope, genericUnitMockKey("", m), inBg, best.rUnitsLen)
			if allUsed {
				updated := *m
				updated.TestModeInfo.IsFiltered = false
				updated.TestModeInfo.SortOrder = pkg.GetNextSortNum()
				_ = consumeGenericMock(serving, mockDb, m, &updated, useOutsidePool, false)
				if inBg {
					noteGenericBgServed(logger, mockDb, m)
				}
				invalidateGenericStagedSnapshotForDB(mockDb)
			}
			out := genericDynamicMatchOutcome{
				index:     0,
				bindings:  best.learned,
				echoEpoch: echoEpoch,
				scopeKey:  scopeKey,
				hasScope:  hasScope,
			}
			recordGenericDynamicBindings(mockDb, out)
			stateServed(ctx, m, reqBuff)
			resp := make([]models.Payload, len(m.Spec.GenericResponses))
			copy(resp, m.Spec.GenericResponses)
			if !allUsed {
				resp = filterAMQPNonLastSplitResponse(resp)
			}
			if len(resp) > 0 {
				recPayload := []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: binaryPayload, Data: base64.StdEncoding.EncodeToString(best.matchedRecRaw)}}}}
				resp = rewriteAMQP091ResponseChannel(recPayload, reqBuff, resp)
			}
			if len(best.learned) > 0 {
				noteGenericDynamicValServe(logger, mockDb, m.Name, out)
			}
			return true, resp
		}
		return false, nil
	}
	if okOwn, resp := trySlice(ownMocks, false); okOwn {
		return true, resp
	}
	return trySlice(bgMocks, true)
}

// tryMatchLDAPMultiUnitRecording handles the reverse of LDAP gluing: when the
// recorder coalesced multiple LDAP BER messages into one recording and live
// replay sends them individually.
func tryMatchLDAPMultiUnitRecording(
	ctx context.Context,
	logger *zap.Logger,
	reqBuff [][]byte,
	serving, mockDb integrations.MockMemDb,
	ownMocks, bgMocks []*models.Mock,
	baseOpts dynamicval.Options,
	useOutsidePool, outside bool,
) (bool, []models.Payload) {
	if ctx != nil && ctx.Err() != nil {
		return false, nil
	}
	total := totalBytes(reqBuff)
	if total < 7 || total > maxGenericDynamicValBytes {
		return false, nil
	}
	liveRaw := joinChunksBounded(reqBuff, total)
	lMsgs := splitLDAPMessagesMin(liveRaw, 1)
	if len(lMsgs) < 1 {
		return false, nil
	}
	echo, echoEpoch, scopeKey, hasScope := getGenericDynamicEcho(mockDb)
	if echo == nil {
		return false, nil
	}
	trySlice := func(cands []*models.Mock, inBg bool) (bool, []models.Payload) {
		type ldapSplitFit struct {
			mock         *models.Mock
			rMsgsLen     int
			claims       []amqpUnitClaim
			learned      []genericDynamicBinding
			anyUnclear   bool
			unclearCount int
		}
		for attempt := 0; attempt < 4; attempt++ {
			var best *ldapSplitFit
			for _, m := range cands {
				if ctx != nil && ctx.Err() != nil {
					return false, nil
				}
				if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericResponses) == 0 {
					continue
				}
				recPrep := echo.getOrPrepareCandidate(m, echoEpoch)
				if recPrep == nil || len(recPrep.raw) < 7 {
					continue
				}
				rMsgs := splitLDAPMessagesMin(recPrep.raw, 2)
				if len(rMsgs) <= len(lMsgs) {
					continue
				}
				mockUnitKey := genericUnitMockKey("ldap:", m)
				used := echo.getAMQPUnitUsed(echoEpoch, scopeKey, hasScope, mockUnitKey, inBg, len(rMsgs))
				var claims []amqpUnitClaim
				var learned []genericDynamicBinding
				matchedAll := true
				candUnclear := false
				candUnclearCount := 0
				for _, lm := range lMsgs {
					if ctx != nil && ctx.Err() != nil {
						return false, nil
					}
					foundIdx := -1
					foundUnclear := true
					foundUnclearCount := 0
					var foundBindings []genericDynamicBinding
					for ui, rm := range rMsgs {
						if used[ui] {
							continue
						}
						opts := baseOpts
						opts.RecordedAt = m.Spec.ReqTimestampMock
						res := matchGenericDynamicPreparedWithArraysNoise(ctx, prepareGenericPayload(rm, false), prepareGenericPayload(lm, true), opts, echo, scopeKey, hasScope, true, nil, nil)
						if res.aborted {
							return false, nil
						}
						if !res.matched {
							continue
						}
						if foundIdx < 0 || (foundUnclear && !res.anyUnclear) || (foundUnclear == res.anyUnclear && res.unclearCount < foundUnclearCount) {
							foundIdx = ui
							foundUnclear = res.anyUnclear
							foundUnclearCount = res.unclearCount
							foundBindings = res.bindings
							if !foundUnclear {
								break
							}
						}
					}
					if foundIdx < 0 {
						matchedAll = false
						break
					}
					used[foundIdx] = true
					learned = append(learned, foundBindings...)
					if foundUnclear {
						candUnclear = true
						candUnclearCount += foundUnclearCount
					}
					claims = append(claims, amqpUnitClaim{
						key:     amqpUnitMapKey(scopeKey, hasScope, mockUnitKey, inBg),
						total:   len(rMsgs),
						unitIdx: foundIdx,
					})
				}
				if !matchedAll || len(claims) == 0 {
					continue
				}
				if !genericFinalMayServe(mockDb, m, reqBuff, nil) {
					continue
				}
				if best == nil || (best.anyUnclear && !candUnclear) || (best.anyUnclear == candUnclear && candUnclearCount < best.unclearCount) {
					best = &ldapSplitFit{
						mock:         m,
						rMsgsLen:     len(rMsgs),
						claims:       claims,
						learned:      learned,
						anyUnclear:   candUnclear,
						unclearCount: candUnclearCount,
					}
					if !best.anyUnclear {
						break
					}
				}
			}
			if best == nil {
				return false, nil
			}
			if ctx != nil && ctx.Err() != nil {
				return false, nil
			}
			if !echo.claimAMQPUnitsAtomic(echoEpoch, best.claims) {
				continue
			}
			m := best.mock
			if echo.allAMQPUnitsUsed(echoEpoch, scopeKey, hasScope, genericUnitMockKey("ldap:", m), inBg, best.rMsgsLen) {
				updated := *m
				updated.TestModeInfo.IsFiltered = false
				updated.TestModeInfo.SortOrder = pkg.GetNextSortNum()
				_ = consumeGenericMock(serving, mockDb, m, &updated, useOutsidePool, false)
				if inBg {
					noteGenericBgServed(logger, mockDb, m)
				}
				invalidateGenericStagedSnapshotForDB(mockDb)
			}
			out := genericDynamicMatchOutcome{
				index:     0,
				bindings:  best.learned,
				echoEpoch: echoEpoch,
				scopeKey:  scopeKey,
				hasScope:  hasScope,
			}
			recordGenericDynamicBindings(mockDb, out)
			stateServed(ctx, m, reqBuff)
			resp := make([]models.Payload, len(m.Spec.GenericResponses))
			copy(resp, m.Spec.GenericResponses)
			if len(best.learned) > 0 {
				noteGenericDynamicValServe(logger, mockDb, m.Name, out)
			}
			return true, resp
		}
		return false, nil
	}
	if okOwn, resp := trySlice(ownMocks, false); okOwn {
		return true, resp
	}
	return trySlice(bgMocks, true)
}

// tryMatchGluedLDAPMessages matches two or more LDAP requests coalesced into a
// single TCP read by matching each BER message independently and joining their
// responses in live order.
func tryMatchGluedLDAPMessages(
	ctx context.Context,
	logger *zap.Logger,
	reqBuff [][]byte,
	serving, mockDb integrations.MockMemDb,
	ownMocks, bgMocks []*models.Mock,
	baseOpts dynamicval.Options,
	useOutsidePool, outside bool,
) (bool, []models.Payload) {
	total := totalBytes(reqBuff)
	if total < 12 || total > maxGenericDynamicValBytes {
		return false, nil
	}
	msgs := splitLDAPMessages(joinChunksBounded(reqBuff, total))
	if len(msgs) < 2 {
		return false, nil
	}
	usedMock := make(map[*models.Mock]bool, len(msgs))
	filterUnused := func(list []*models.Mock) []*models.Mock {
		if len(list) == 0 {
			return nil
		}
		out := make([]*models.Mock, 0, len(list))
		for _, m := range list {
			if m != nil && !usedMock[m] {
				out = append(out, m)
			}
		}
		return out
	}
	type step struct {
		msg     []byte
		matched *models.Mock
		inBg    bool
		dynOut  genericDynamicMatchOutcome
	}
	steps := make([]step, 0, len(msgs))
	for _, msg := range msgs {
		if ctx != nil && ctx.Err() != nil {
			return false, nil
		}
		uBuff := [][]byte{msg}
		uOwn := filterUnused(ownMocks)
		uBg := filterUnused(bgMocks)
		var matched *models.Mock
		dynOut := genericDynamicMatchOutcome{index: -1}
		inBg := false
		if idx := findLiteralExactMatch(uOwn, uBuff); idx != -1 {
			matched = uOwn[idx]
		} else if idx := findLiteralExactMatch(uBg, uBuff); idx != -1 {
			matched = uBg[idx]
			inBg = true
		}
		if matched == nil && len(uOwn) > 0 {
			dynOut = findDynamicValMatchOutcomeWithOpts(ctx, uOwn, uBuff, mockDb, baseOpts, logger)
			if dynOut.index != -1 {
				matched = uOwn[dynOut.index]
			}
		}
		if matched == nil && len(uBg) > 0 {
			dynOut = findDynamicValMatchOutcomeWithOpts(ctx, uBg, uBuff, mockDb, baseOpts, logger)
			if dynOut.index != -1 {
				matched = uBg[dynOut.index]
				inBg = true
			}
		}
		if matched == nil {
			return false, nil
		}
		usedMock[matched] = true
		steps = append(steps, step{msg: msg, matched: matched, inBg: inBg, dynOut: dynOut})
	}
	var joined []models.Payload
	for _, st := range steps {
		uBuff := [][]byte{st.msg}
		resp := make([]models.Payload, len(st.matched.Spec.GenericResponses))
		copy(resp, st.matched.Spec.GenericResponses)
		updatedMock := *st.matched
		updatedMock.TestModeInfo.IsFiltered = false
		updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
		if !genericFinalMayServe(mockDb, st.matched, uBuff, nil) {
			return false, nil
		}
		var ok bool
		if st.inBg {
			ok = consumeGenericMock(serving, mockDb, st.matched, &updatedMock, useOutsidePool, false)
		} else {
			ok = consumeOwnAndRecordLive(serving, mockDb, st.matched, &updatedMock, useOutsidePool, outside, uBuff, sentKey(uBuff))
		}
		if !ok {
			return false, nil
		}
		invalidateGenericStagedSnapshotForDB(mockDb)
		if st.inBg {
			noteGenericBgServed(logger, mockDb, st.matched)
		}
		stateServed(ctx, st.matched, uBuff)
		if len(st.dynOut.bindings) > 0 {
			recordGenericDynamicBindings(mockDb, st.dynOut)
		}
		if st.dynOut.index != -1 {
			noteGenericDynamicValServe(logger, mockDb, updatedMock.Name, st.dynOut)
		}
		joined = append(joined, resp...)
	}
	return true, joined
}

// Neo4j Bolt PackStream structured comparison: unchunks Bolt messages and
// compares PackStream structs/maps ignoring map entry order (neo4j-go-driver
// iterates Go maps in random order for RUN parameters and LOGON/HELLO maps).

type packStreamStruct struct {
	tag    byte
	fields []any
}

type packStreamMap struct {
	entries map[string]any
	order   []string
}

type packStreamBytes []byte

func unchunkBoltMessages(raw []byte) ([][]byte, bool) {
	if len(raw) < 4 {
		return nil, false
	}
	var msgs [][]byte
	var cur []byte
	pos := 0
	for pos < len(raw) {
		if pos+2 > len(raw) {
			return nil, false
		}
		cl := int(binary.BigEndian.Uint16(raw[pos : pos+2]))
		pos += 2
		if cl == 0 {
			if len(cur) < 2 || (cur[0]&0xf0) != 0xb0 {
				return nil, false
			}
			msgs = append(msgs, cur)
			cur = nil
			continue
		}
		if pos+cl > len(raw) {
			return nil, false
		}
		cur = append(cur, raw[pos:pos+cl]...)
		pos += cl
	}
	if len(cur) != 0 || len(msgs) == 0 {
		return nil, false
	}
	return msgs, true
}

func decodePackStreamValue(b []byte, pos int, depth int) (any, int, bool) {
	if depth > 16 || pos >= len(b) {
		return nil, pos, false
	}
	marker := b[pos]
	pos++
	switch {
	case marker <= 0x7f: // positive tiny int
		return int64(marker), pos, true
	case marker >= 0xf0: // negative tiny int
		return int64(int8(marker)), pos, true
	case marker >= 0x80 && marker <= 0x8f: // tiny string
		n := int(marker & 0x0f)
		if pos+n > len(b) {
			return nil, pos, false
		}
		return string(b[pos : pos+n]), pos + n, true
	case marker >= 0x90 && marker <= 0x9f: // tiny list
		return decodePackStreamList(b, pos, int(marker&0x0f), depth+1)
	case marker >= 0xa0 && marker <= 0xaf: // tiny map
		return decodePackStreamMap(b, pos, int(marker&0x0f), depth+1)
	case marker >= 0xb0 && marker <= 0xbf: // struct
		n := int(marker & 0x0f)
		if pos >= len(b) {
			return nil, pos, false
		}
		tag := b[pos]
		pos++
		fields := make([]any, n)
		for i := 0; i < n; i++ {
			v, next, ok := decodePackStreamValue(b, pos, depth+1)
			if !ok {
				return nil, pos, false
			}
			fields[i] = v
			pos = next
		}
		return packStreamStruct{tag: tag, fields: fields}, pos, true
	case marker == 0xc0: // null
		return nil, pos, true
	case marker == 0xc1: // float64
		if pos+8 > len(b) {
			return nil, pos, false
		}
		return math.Float64frombits(binary.BigEndian.Uint64(b[pos : pos+8])), pos + 8, true
	case marker == 0xc2: // false
		return false, pos, true
	case marker == 0xc3: // true
		return true, pos, true
	case marker == 0xc8: // int8
		if pos+1 > len(b) {
			return nil, pos, false
		}
		return int64(int8(b[pos])), pos + 1, true
	case marker == 0xc9: // int16
		if pos+2 > len(b) {
			return nil, pos, false
		}
		return int64(int16(binary.BigEndian.Uint16(b[pos : pos+2]))), pos + 2, true
	case marker == 0xca: // int32
		if pos+4 > len(b) {
			return nil, pos, false
		}
		return int64(int32(binary.BigEndian.Uint32(b[pos : pos+4]))), pos + 4, true
	case marker == 0xcb: // int64
		if pos+8 > len(b) {
			return nil, pos, false
		}
		return int64(binary.BigEndian.Uint64(b[pos : pos+8])), pos + 8, true
	case marker == 0xcc: // bytes8
		if pos+1 > len(b) {
			return nil, pos, false
		}
		n := int(b[pos])
		pos++
		if pos+n > len(b) {
			return nil, pos, false
		}
		return packStreamBytes(b[pos : pos+n]), pos + n, true
	case marker == 0xcd: // bytes16
		if pos+2 > len(b) {
			return nil, pos, false
		}
		n := int(binary.BigEndian.Uint16(b[pos : pos+2]))
		pos += 2
		if pos+n > len(b) {
			return nil, pos, false
		}
		return packStreamBytes(b[pos : pos+n]), pos + n, true
	case marker == 0xce: // bytes32
		if pos+4 > len(b) {
			return nil, pos, false
		}
		n := int(binary.BigEndian.Uint32(b[pos : pos+4]))
		pos += 4
		if n < 0 || pos+n > len(b) {
			return nil, pos, false
		}
		return packStreamBytes(b[pos : pos+n]), pos + n, true
	case marker == 0xd0: // string8
		if pos+1 > len(b) {
			return nil, pos, false
		}
		n := int(b[pos])
		pos++
		if pos+n > len(b) {
			return nil, pos, false
		}
		return string(b[pos : pos+n]), pos + n, true
	case marker == 0xd1: // string16
		if pos+2 > len(b) {
			return nil, pos, false
		}
		n := int(binary.BigEndian.Uint16(b[pos : pos+2]))
		pos += 2
		if pos+n > len(b) {
			return nil, pos, false
		}
		return string(b[pos : pos+n]), pos + n, true
	case marker == 0xd2: // string32
		if pos+4 > len(b) {
			return nil, pos, false
		}
		n := int(binary.BigEndian.Uint32(b[pos : pos+4]))
		pos += 4
		if n < 0 || pos+n > len(b) {
			return nil, pos, false
		}
		return string(b[pos : pos+n]), pos + n, true
	case marker == 0xd4: // list8
		if pos+1 > len(b) {
			return nil, pos, false
		}
		return decodePackStreamList(b, pos+1, int(b[pos]), depth+1)
	case marker == 0xd5: // list16
		if pos+2 > len(b) {
			return nil, pos, false
		}
		return decodePackStreamList(b, pos+2, int(binary.BigEndian.Uint16(b[pos:pos+2])), depth+1)
	case marker == 0xd8: // map8
		if pos+1 > len(b) {
			return nil, pos, false
		}
		return decodePackStreamMap(b, pos+1, int(b[pos]), depth+1)
	case marker == 0xd9: // map16
		if pos+2 > len(b) {
			return nil, pos, false
		}
		return decodePackStreamMap(b, pos+2, int(binary.BigEndian.Uint16(b[pos:pos+2])), depth+1)
	default:
		return nil, pos, false
	}
}

func decodePackStreamList(b []byte, pos int, n int, depth int) ([]any, int, bool) {
	if n > 2048 {
		return nil, pos, false
	}
	out := make([]any, n)
	for i := 0; i < n; i++ {
		v, next, ok := decodePackStreamValue(b, pos, depth)
		if !ok {
			return nil, pos, false
		}
		out[i] = v
		pos = next
	}
	return out, pos, true
}

func decodePackStreamMap(b []byte, pos int, n int, depth int) (packStreamMap, int, bool) {
	if n > 1024 {
		return packStreamMap{}, pos, false
	}
	entries := make(map[string]any, n)
	order := make([]string, 0, n)
	for i := 0; i < n; i++ {
		kv, next, ok := decodePackStreamValue(b, pos, depth)
		if !ok {
			return packStreamMap{}, pos, false
		}
		k, isStr := kv.(string)
		if !isStr {
			return packStreamMap{}, pos, false
		}
		v, next2, ok := decodePackStreamValue(b, next, depth)
		if !ok {
			return packStreamMap{}, pos, false
		}
		entries[k] = v
		order = append(order, k)
		pos = next2
	}
	return packStreamMap{entries: entries, order: order}, pos, true
}

func parseBoltPackStreamMessages(raw []byte) ([]packStreamStruct, bool) {
	chunks, ok := unchunkBoltMessages(raw)
	if !ok {
		return nil, false
	}
	out := make([]packStreamStruct, 0, len(chunks))
	for _, msg := range chunks {
		v, end, ok := decodePackStreamValue(msg, 0, 0)
		if !ok || end != len(msg) {
			return nil, false
		}
		st, isSt := v.(packStreamStruct)
		if !isSt {
			return nil, false
		}
		out = append(out, st)
	}
	return out, len(out) > 0
}

func packStreamScalarText(v any) (string, bool) {
	switch tv := v.(type) {
	case nil:
		return "null", true
	case bool:
		if tv {
			return "true", true
		}
		return "false", true
	case int64:
		return formatInt64(tv), true
	case float64:
		return strconv.FormatFloat(tv, 'g', -1, 64), true
	case string:
		return tv, true
	default:
		return "", false
	}
}

func formatInt64(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	var uv uint64
	if neg {
		uv = uint64(-(v + 1)) + 1
	} else {
		uv = uint64(v)
	}
	var buf [24]byte
	i := len(buf)
	for uv > 0 {
		i--
		buf[i] = byte('0' + uv%10)
		uv /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func boltTemporalCategory(tag byte) int {
	switch tag {
	case 'D': // Date [days]
		return 1
	case 'T': // Time [ns, tz_offset]
		return 2
	case 't': // LocalTime [ns]
		return 3
	case 'd': // LocalDateTime [sec, ns]
		return 4
	case 'F', 'I': // DateTime (offset, legacy v4 / UTC v5+)
		return 5
	case 'f', 'i': // DateTimeZoneId (legacy v4 / UTC v5+)
		return 6
	case 'E': // Duration [months, days, sec, ns]
		return 7
	default:
		return 0
	}
}

func formatBoltTemporalStruct(st packStreamStruct, anchor time.Time) (string, bool) {
	if anchor.IsZero() {
		anchor = time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	switch st.tag {
	case 'D':
		if len(st.fields) != 1 {
			return "", false
		}
		days, ok := st.fields[0].(int64)
		if !ok || days < -1000000 || days > 1000000 {
			return "", false
		}
		return time.Unix(days*86400, 0).UTC().Format("2006-01-02"), true
	case 'T':
		if len(st.fields) != 2 {
			return "", false
		}
		ns, ok1 := st.fields[0].(int64)
		tzOff, ok2 := st.fields[1].(int64)
		if !ok1 || !ok2 || ns < 0 || ns >= 86400*1e9 || tzOff < -64800 || tzOff > 64800 {
			return "", false
		}
		loc := time.FixedZone("", int(tzOff))
		a := anchor.In(loc)
		t := time.Date(a.Year(), a.Month(), a.Day(), 0, 0, 0, 0, loc).Add(time.Duration(ns))
		return t.Format(time.RFC3339Nano), true
	case 't':
		if len(st.fields) != 1 {
			return "", false
		}
		ns, ok := st.fields[0].(int64)
		if !ok || ns < 0 || ns >= 86400*1e9 {
			return "", false
		}
		a := anchor.UTC()
		t := time.Date(a.Year(), a.Month(), a.Day(), 0, 0, 0, 0, time.UTC).Add(time.Duration(ns))
		return t.Format("2006-01-02T15:04:05.999999999"), true
	case 'd':
		if len(st.fields) != 2 {
			return "", false
		}
		sec, ok1 := st.fields[0].(int64)
		ns, ok2 := st.fields[1].(int64)
		if !ok1 || !ok2 || ns < 0 || ns >= 1e9 {
			return "", false
		}
		return time.Unix(sec, ns).UTC().Format("2006-01-02T15:04:05.999999999"), true
	case 'F', 'I':
		if len(st.fields) != 3 {
			return "", false
		}
		sec, ok1 := st.fields[0].(int64)
		ns, ok2 := st.fields[1].(int64)
		tzOff, ok3 := st.fields[2].(int64)
		if !ok1 || !ok2 || !ok3 || ns < 0 || ns >= 1e9 || tzOff < -64800 || tzOff > 64800 {
			return "", false
		}
		utcSec := sec
		if st.tag == 'F' {
			utcSec = sec - tzOff
		}
		loc := time.FixedZone("", int(tzOff))
		return time.Unix(utcSec, ns).In(loc).Format(time.RFC3339Nano), true
	case 'f', 'i':
		if len(st.fields) != 3 {
			return "", false
		}
		sec, ok1 := st.fields[0].(int64)
		ns, ok2 := st.fields[1].(int64)
		tzID, ok3 := st.fields[2].(string)
		if !ok1 || !ok2 || !ok3 || ns < 0 || ns >= 1e9 {
			return "", false
		}
		loc, err := time.LoadLocation(tzID)
		if err != nil {
			loc = time.UTC
		}
		var t time.Time
		if st.tag == 'i' {
			t = time.Unix(sec, ns).In(loc)
		} else {
			base := time.Unix(sec, ns).UTC()
			t = time.Date(base.Year(), base.Month(), base.Day(), base.Hour(), base.Minute(), base.Second(), base.Nanosecond(), loc)
		}
		return t.Format(time.RFC3339Nano), true
	case 'E':
		if len(st.fields) != 4 {
			return "", false
		}
		mo, ok1 := st.fields[0].(int64)
		dy, ok2 := st.fields[1].(int64)
		sec, ok3 := st.fields[2].(int64)
		ns, ok4 := st.fields[3].(int64)
		if !ok1 || !ok2 || !ok3 || !ok4 {
			return "", false
		}
		return "P" + strconv.FormatInt(mo, 10) + "M" + strconv.FormatInt(dy, 10) + "DT" + strconv.FormatInt(sec, 10) + "." + strconv.FormatInt(ns, 10) + "S", true
	default:
		return "", false
	}
}

func canonicalPackStreamKey(v any, depth int) string {
	if depth > 16 {
		return "?"
	}
	switch x := v.(type) {
	case nil:
		return "n"
	case bool:
		if x {
			return "bt"
		}
		return "bf"
	case int64:
		return "i:" + strconv.FormatInt(x, 10)
	case float64:
		return "f:" + strconv.FormatUint(math.Float64bits(x), 16)
	case string:
		return "s:" + strconv.Itoa(len(x)) + ":" + x
	case packStreamBytes:
		return "y:" + strconv.Itoa(len(x)) + ":" + string(x)
	case []any:
		var b strings.Builder
		b.WriteByte('[')
		for i, c := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(canonicalPackStreamKey(c, depth+1))
		}
		b.WriteByte(']')
		return b.String()
	case packStreamMap:
		keys := make([]string, 0, len(x.entries))
		for k := range x.entries {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		var b strings.Builder
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(strconv.Itoa(len(k)))
			b.WriteByte(':')
			b.WriteString(k)
			b.WriteByte('=')
			b.WriteString(canonicalPackStreamKey(x.entries[k], depth+1))
		}
		b.WriteByte('}')
		return b.String()
	case packStreamStruct:
		var b strings.Builder
		b.WriteString("S(")
		b.WriteString(strconv.Itoa(int(x.tag)))
		b.WriteByte(')')
		for _, f := range x.fields {
			b.WriteByte(',')
			b.WriteString(canonicalPackStreamKey(f, depth+1))
		}
		return b.String()
	default:
		return "?"
	}
}

func matchPackStreamValues(sess *dynamicMatchSession, fieldName string, rv, lv any, depth int) genericMatchVerdict {
	if sess.canceled() {
		return genericMatchVerdict{}
	}
	if !sess.consumeNode() {
		return sess.markUnclear(fieldName, "node_limit_exceeded")
	}
	if depth > 16 {
		return sess.markUnclear(fieldName, "depth_limit_exceeded")
	}
	switch r := rv.(type) {
	case packStreamStruct:
		l, ok := lv.(packStreamStruct)
		if !ok {
			return refuseGeneric(reasonCommand, fieldName)
		}
		// Neo4j Bolt PackStream temporal structs (Date 'D', Time 'T', LocalTime 't',
		// LocalDateTime 'd', DateTime 'F'/'I', DateTimeZoneId 'f'/'i', Duration 'E'):
		// only valid below top-level message structs (depth > 0), since top-level
		// ROUTE (0x66 = 'f') and TELEMETRY (0x54 = 'T') share tag bytes.
		if depth > 0 {
			if rCat := boltTemporalCategory(r.tag); rCat != 0 {
				if boltTemporalCategory(l.tag) != rCat {
					return refuseGeneric(reasonCommand, fieldName)
				}
				if r.tag == l.tag && canonicalPackStreamKey(r, depth) == canonicalPackStreamKey(l, depth) {
					return sameVerdict()
				}
				if rCat == 7 { // Duration 'E'
					return sess.markUnclear(fieldName, "bolt_duration_diff")
				}
				recAnchor := sess.opts.RecordedAt
				liveAnchor := sess.opts.Now
				if liveAnchor.IsZero() {
					liveAnchor = time.Now().UTC()
				}
				rISO, rOK := formatBoltTemporalStruct(r, recAnchor)
				lISO, lOK := formatBoltTemporalStruct(l, liveAnchor)
				if rOK && lOK {
					if rISO == lISO {
						return sameVerdict()
					}
					return sess.matchDynamicValue(fieldName, rISO, lISO)
				}
				return sess.markUnclear(fieldName, "bolt_temporal_unparsed")
			}
		}
		if r.tag != l.tag {
			return refuseGeneric(reasonCommand, fieldName)
		}
		if len(r.fields) != len(l.fields) {
			return refuseGeneric(reasonItemCount, fieldName)
		}
		for i := range r.fields {
			// Bolt RUN (0x10) field 0 is the Cypher statement string: compare
			// word-by-word and verify Cypher clause verbs rather than judging
			// the entire query string as one opaque value.
			if r.tag == 0x10 && i == 0 {
				if rCypher, ok1 := r.fields[0].(string); ok1 {
					if lCypher, ok2 := l.fields[0].(string); ok2 {
						v := matchCypherStatement(sess, rCypher, lCypher)
						if sess.aborted {
							return genericMatchVerdict{}
						}
						if v.isRefused() {
							return v
						}
						continue
					}
				}
			}
			childField := fieldName
			if (r.tag == 0x10 && i == 2) || (r.tag == 0x11 && i == 0) || (r.tag == 0x66 && i == 2) {
				childField = "bolt_extra"
			} else if (r.tag == 0x01 || r.tag == 0x6a) && i == 0 {
				childField = "bolt_auth"
			}
			v := matchPackStreamValues(sess, childField, r.fields[i], l.fields[i], depth+1)
			if sess.aborted {
				return genericMatchVerdict{}
			}
			if v.isRefused() {
				return v
			}
		}
		return appMadeVerdict()
	case packStreamMap:
		l, ok := lv.(packStreamMap)
		if !ok {
			return refuseGeneric(reasonKeyMismatch, fieldName)
		}
		// Neo4j Bolt driver bookmarks (marks carried from earlier server
		// answers) in RUN/BEGIN extra maps only (never user parameters) may
		// appear on one side or carry updated bookmark tokens on repeated
		// execute_query reads. Record as a soft notice (like softDateUnclear)
		// without incrementing unclearCount so repeated reads and leaf-index
		// early-stop still succeed.
		isBoltExtra := fieldName == "bolt_extra"
		isBoltAuth := fieldName == "bolt_auth"
		rBM, rHasBM := r.entries["bookmarks"]
		lBM, lHasBM := l.entries["bookmarks"]
		skipBM := false
		if isBoltExtra && (rHasBM || lHasBM) {
			if rHasBM != lHasBM || canonicalPackStreamKey(rBM, 0) != canonicalPackStreamKey(lBM, 0) {
				skipBM = true
				sess.softBoltBookmarks = true
				if sess.unclearField == "" {
					sess.unclearField = "bookmarks"
				}
				if sess.unclearReason == "" {
					sess.unclearReason = "bolt_bookmarks_presence"
				}
			}
		}
		rEffLen := len(r.entries)
		lEffLen := len(l.entries)
		if skipBM {
			if rHasBM {
				rEffLen--
			}
			if lHasBM {
				lEffLen--
			}
		}
		if rEffLen != lEffLen {
			return refuseGeneric(reasonKeyMismatch, fieldName)
		}
		keys := make([]string, 0, rEffLen)
		for k := range r.entries {
			if skipBM && k == "bookmarks" {
				continue
			}
			keys = append(keys, k)
		}
		slices.Sort(keys)
		var recOnly []string
		for _, k := range keys {
			lVal, exists := l.entries[k]
			if !exists {
				recOnly = append(recOnly, k)
				continue
			}
			// Neo4j Bolt RUN/BEGIN/ROUTE options map "db" may be renamed in CI
			// (e.g. orders -> orderstest); equal db records an equal leaf so
			// exact db wins first when multiple DBs are recorded, while a
			// renamed db serves with one notice.
			if isBoltExtra && k == "db" {
				if canonicalPackStreamKey(r.entries[k], 0) == canonicalPackStreamKey(lVal, 0) {
					if rs, rOK := packStreamScalarText(r.entries[k]); rOK {
						sess.noteEqualLeaf(k, rs)
					} else {
						sess.equalLeafCount++
					}
				} else {
					sess.markUnclear(k, "bolt_database_rename")
				}
				continue
			}
			// Neo4j Bolt HELLO (v3/v4) and LOGON (v5+) principal/credentials
			// may differ in CI (e.g. password -> testpassword, neo4j -> appuser);
			// equal values record equal leaves so exact logins win first, while
			// changed credentials serve with a notice rather than refusing.
			if isBoltAuth && (k == "principal" || k == "credentials") {
				if canonicalPackStreamKey(r.entries[k], 0) == canonicalPackStreamKey(lVal, 0) {
					if rs, rOK := packStreamScalarText(r.entries[k]); rOK {
						sess.noteEqualLeaf(k, rs)
					} else {
						sess.equalLeafCount++
					}
				} else {
					if k == "credentials" {
						if ls, lOK := packStreamScalarText(lVal); lOK && isLoginSecretFromOpenTestRequest(sess, ls) {
							return refuseGeneric(reasonDynamicVal, "credentials")
						}
					}
					sess.markUnclear(k, "bolt_auth_credentials")
				}
				continue
			}
			v := matchPackStreamValues(sess, k, r.entries[k], lVal, depth+1)
			if sess.aborted {
				return genericMatchVerdict{}
			}
			if v.isRefused() {
				return v
			}
		}
		if len(recOnly) > 0 {
			sess.usedDynamicKeyRename = true
			liveOnly := make([]string, 0, len(recOnly))
			for k := range l.entries {
				if skipBM && k == "bookmarks" {
					continue
				}
				if _, exists := r.entries[k]; !exists {
					liveOnly = append(liveOnly, k)
				}
			}
			if len(liveOnly) != len(recOnly) {
				return refuseGeneric(reasonKeyMismatch, fieldName)
			}
			slices.Sort(liveOnly)
			if len(recOnly) > maxGenericDynamicArrayOrder {
				return sess.markUnclear(fieldName, "map_key_order_limit_exceeded")
			}
			work := sess.clone()
			var firstRefusal genericMatchVerdict
			edges, _, st := matchBipartiteOutcomes(
				len(recOnly), len(liveOnly),
				func(ri, lj int) genericBipartiteOutcome {
					probe := work.clone()
					prevDyn := probe.dynCount
					prevUncCount := probe.unclearCount
					prevEx := probe.usedExistingBinding
					vk := matchTokenOrSegmented(probe, fieldName, recOnly[ri], liveOnly[lj])
					if probe.aborted {
						work.aborted = true
						return genericBipartiteOutcome{}
					}
					if vk.isRefused() {
						if !firstRefusal.isRefused() {
							firstRefusal = vk
						}
						return genericBipartiteOutcome{}
					}
					vv := matchPackStreamValues(probe, recOnly[ri], r.entries[recOnly[ri]], l.entries[liveOnly[lj]], depth+1)
					if probe.aborted {
						work.aborted = true
						return genericBipartiteOutcome{}
					}
					if vv.isRefused() {
						if !firstRefusal.isRefused() {
							firstRefusal = vv
						}
						return genericBipartiteOutcome{}
					}
					remHits := 0
					if probe.usedExistingBinding && !prevEx {
						remHits = 1
					}
					return genericBipartiteOutcome{
						matched:        true,
						rememberedHits: remHits,
						anyUnclear:     probe.unclearCount > prevUncCount,
						dynDiffs:       probe.dynCount - prevDyn,
					}
				},
				func() bool { return work.canceled() },
				func() bool { return work.budgetExceeded() },
			)
			switch st {
			case bipartiteCanceled:
				sess.aborted = true
				return genericMatchVerdict{}
			case bipartiteBudget:
				return sess.markUnclear(fieldName, "work_limit_exceeded")
			case bipartiteNoMatch:
				if firstRefusal.isRefused() {
					return firstRefusal
				}
				return refuseGeneric(reasonKeyMismatch, recOnly[0])
			}
			for ri, e := range edges {
				rk, lk := recOnly[ri], liveOnly[e.lIdx]
				if vk := matchTokenOrSegmented(work, fieldName, rk, lk); work.aborted {
					sess.aborted = true
					return genericMatchVerdict{}
				} else if vk.isRefused() {
					return vk
				}
				if vv := matchPackStreamValues(work, rk, r.entries[rk], l.entries[lk], depth+1); work.aborted {
					sess.aborted = true
					return genericMatchVerdict{}
				} else if vv.isRefused() {
					return vv
				}
			}
			sess.adopt(work)
		}
		if len(r.order) == len(l.order) {
			for i := range r.order {
				if r.order[i] != l.order[i] {
					sess.usedArrayReorder = true
					sess.usedUnorderedList = true
					break
				}
			}
		}
		return appMadeVerdict()
	case []any:
		l, ok := lv.([]any)
		if !ok {
			return refuseGeneric(reasonItemCount, fieldName)
		}
		if len(r) != len(l) {
			if fieldName == "bookmarks" {
				return sess.markUnclear("bookmarks", "bolt_bookmarks_count")
			}
			return refuseGeneric(reasonItemCount, fieldName)
		}
		if len(r) == 0 {
			return sameVerdict()
		}
		ordered := sess.clone()
		orderedOK := true
		var orderedVerdict genericMatchVerdict
		largeUnordered := len(r) > maxGenericDynamicArrayOrder && sess.allowUnorderedArrays
		var unmatchedPos []int
		for i := range r {
			prevBindLen := len(ordered.bindings)
			prevUsedDyn := ordered.usedDyn
			prevUsedEx := ordered.usedExistingBinding
			prevEchoConf := ordered.echoConflict
			prevDynCount := ordered.dynCount
			prevAnyUnclear := ordered.anyUnclear
			prevSoftDateUnclear := ordered.softDateUnclear
			prevSoftBoltBM := ordered.softBoltBookmarks
			prevUnclearCount := ordered.unclearCount
			prevSameDist := ordered.sameDistDateCount
			prevDiffBareDate := ordered.diffBareDateCount
			prevInboundDate := ordered.inboundKnownDateCount
			prevMissedInboundDate := ordered.missedInboundDate
			prevEqualLeaf := ordered.equalLeafCount
			prevReorder := ordered.usedArrayReorder
			prevUnclearField := ordered.unclearField
			prevUnclearReason := ordered.unclearReason
			prevOpaqueBin := ordered.opaqueBinaryDiff
			prevCassExec := ordered.cassExecDiff
			prevFramedText := ordered.framedTextDiff
			v := matchPackStreamValues(ordered, fieldName, r[i], l[i], depth+1)
			if ordered.aborted {
				sess.aborted = true
				return genericMatchVerdict{}
			}
			if v.isRefused() {
				// Roll back any bindings/flags added by earlier keys inside this
				// refusing row so subsequent rows and bipartite pairing never
				// see poisoned state (O(1) rollback, zero per-row cloning).
				for _, b := range ordered.bindings[prevBindLen:] {
					delete(ordered.local, b.rec)
					delete(ordered.localRev, b.live)
				}
				ordered.bindings = ordered.bindings[:prevBindLen]
				ordered.usedDyn = prevUsedDyn
				ordered.usedExistingBinding = prevUsedEx
				ordered.echoConflict = prevEchoConf
				ordered.dynCount = prevDynCount
				ordered.anyUnclear = prevAnyUnclear
				ordered.softDateUnclear = prevSoftDateUnclear
				ordered.softBoltBookmarks = prevSoftBoltBM
				ordered.unclearCount = prevUnclearCount
				ordered.sameDistDateCount = prevSameDist
				ordered.diffBareDateCount = prevDiffBareDate
				ordered.inboundKnownDateCount = prevInboundDate
				ordered.missedInboundDate = prevMissedInboundDate
				ordered.equalLeafCount = prevEqualLeaf
				ordered.usedArrayReorder = prevReorder
				ordered.unclearField = prevUnclearField
				ordered.unclearReason = prevUnclearReason
				ordered.opaqueBinaryDiff = prevOpaqueBin
				ordered.cassExecDiff = prevCassExec
				ordered.framedTextDiff = prevFramedText
				if orderedOK {
					orderedOK = false
					orderedVerdict = v
				}
				if largeUnordered {
					unmatchedPos = append(unmatchedPos, i)
					if len(unmatchedPos) > maxGenericDynamicArrayOrder {
						break
					}
					continue
				}
				break
			}
		}
		if orderedOK && ordered.unclearCount == sess.unclearCount {
			sess.adopt(ordered)
			return appMadeVerdict()
		}
		if !sess.allowUnorderedArrays {
			if orderedOK {
				sess.adopt(ordered)
				return appMadeVerdict()
			}
			return orderedVerdict
		}
		// For >64-item lists where every item except 1..64 matched positionally
		// (e.g. 70 same-order rows with all new UUIDs and 1 or 2 changed stocks,
		// or a small partial swap), refuse 1 changed item immediately and run
		// bipartite pairing over only the 2..64 unmatched positions so 2+ real
		// changed values are refused while small swaps serve cleanly.
		if !orderedOK && largeUnordered && len(unmatchedPos) == 1 {
			return orderedVerdict
		}
		if !orderedOK && largeUnordered && len(unmatchedPos) >= 2 && len(unmatchedPos) <= maxGenericDynamicArrayOrder {
			subWork := ordered.clone()
			var subFirstRefusal genericMatchVerdict
			subEdges, _, subSt := matchBipartiteOutcomes(
				len(unmatchedPos), len(unmatchedPos),
				func(u, v int) genericBipartiteOutcome {
					probe := subWork.clone()
					prevDyn := probe.dynCount
					prevUncCount := probe.unclearCount
					prevEx := probe.usedExistingBinding
					ver := matchPackStreamValues(probe, fieldName, r[unmatchedPos[u]], l[unmatchedPos[v]], depth+1)
					if probe.aborted {
						subWork.aborted = true
						return genericBipartiteOutcome{}
					}
					if ver.isRefused() {
						if !subFirstRefusal.isRefused() {
							subFirstRefusal = ver
						}
						return genericBipartiteOutcome{}
					}
					remHits := 0
					if probe.usedExistingBinding && !prevEx {
						remHits = 1
					}
					return genericBipartiteOutcome{
						matched:        true,
						rememberedHits: remHits,
						anyUnclear:     probe.unclearCount > prevUncCount,
						dynDiffs:       probe.dynCount - prevDyn,
					}
				},
				func() bool { return subWork.canceled() },
				func() bool { return subWork.budgetExceeded() },
			)
			switch subSt {
			case bipartiteCanceled:
				sess.aborted = true
				return genericMatchVerdict{}
			case bipartiteBudget:
				return sess.markUnclear(fieldName, "work_limit_exceeded")
			case bipartiteNoMatch:
				if subFirstRefusal.isRefused() {
					return subFirstRefusal
				}
				return orderedVerdict
			}
			for u, e := range subEdges {
				v := matchPackStreamValues(subWork, fieldName, r[unmatchedPos[u]], l[unmatchedPos[e.lIdx]], depth+1)
				if subWork.aborted {
					sess.aborted = true
					return genericMatchVerdict{}
				}
				if v.isRefused() {
					return v
				}
			}
			subWork.usedArrayReorder = true
			subWork.usedUnorderedList = true
			sess.adopt(subWork)
			return appMadeVerdict()
		}
		// Unordered PackStream list match: first strip ALL equal items in O(N)
		// with NO 64-item cap, then pair up to 64 remaining items via full
		// bipartite matching (more than 64 non-equal items left -> UNCLEAR,
		// never refused on size limit).
		liveBuckets := make(map[string][]int, len(l))
		for li := range l {
			k := canonicalPackStreamKey(l[li], depth+1)
			liveBuckets[k] = append(liveBuckets[k], li)
		}
		used := make([]bool, len(l))
		remRec := make([]int, 0, len(r))
		for ri := range r {
			if sess.canceled() {
				return genericMatchVerdict{}
			}
			k := canonicalPackStreamKey(r[ri], depth+1)
			matchedEq := false
			if cands := liveBuckets[k]; len(cands) > 0 {
				for idx, li := range cands {
					if used[li] {
						continue
					}
					probe := sess.clone()
					v := matchPackStreamValues(probe, fieldName, r[ri], l[li], depth+1)
					if probe.aborted {
						sess.aborted = true
						return genericMatchVerdict{}
					}
					if !v.isRefused() && probe.dynCount == sess.dynCount && probe.unclearCount == sess.unclearCount && probe.usedDyn == sess.usedDyn && probe.anyUnclear == sess.anyUnclear {
						used[li] = true
						liveBuckets[k] = cands[idx+1:]
						matchedEq = true
						break
					}
				}
			}
			if !matchedEq {
				remRec = append(remRec, ri)
			}
		}
		remLive := make([]int, 0, len(remRec))
		for li := range l {
			if !used[li] {
				remLive = append(remLive, li)
			}
		}
		if len(remRec) != len(remLive) {
			if orderedOK {
				sess.adopt(ordered)
				return appMadeVerdict()
			}
			return orderedVerdict
		}
		if len(remRec) == 0 {
			sess.usedArrayReorder = true
			sess.usedUnorderedList = true
			return appMadeVerdict()
		}
		if len(remRec) == 1 {
			probe := sess.clone()
			v := matchPackStreamValues(probe, fieldName, r[remRec[0]], l[remLive[0]], depth+1)
			if probe.aborted {
				sess.aborted = true
				return genericMatchVerdict{}
			}
			if v.isRefused() {
				if orderedOK {
					sess.adopt(ordered)
					return appMadeVerdict()
				}
				return v
			}
			if orderedOK && probe.unclearCount >= ordered.unclearCount {
				sess.adopt(ordered)
				return appMadeVerdict()
			}
			probe.usedArrayReorder = true
			probe.usedUnorderedList = true
			sess.adopt(probe)
			return appMadeVerdict()
		}
		if len(remRec) > maxGenericDynamicArrayOrder {
			if orderedOK {
				sess.adopt(ordered)
				return appMadeVerdict()
			}
			return sess.markUnclear(fieldName, "array_order_limit_exceeded")
		}
		work := sess.clone()
		var firstRefusal genericMatchVerdict
		edges, _, st := matchBipartiteOutcomes(
			len(remRec), len(remLive),
			func(u, v int) genericBipartiteOutcome {
				probe := work.clone()
				prevDyn := probe.dynCount
				prevUncCount := probe.unclearCount
				prevEx := probe.usedExistingBinding
				ver := matchPackStreamValues(probe, fieldName, r[remRec[u]], l[remLive[v]], depth+1)
				if probe.aborted {
					work.aborted = true
					return genericBipartiteOutcome{}
				}
				if ver.isRefused() {
					if !firstRefusal.isRefused() {
						firstRefusal = ver
					}
					return genericBipartiteOutcome{}
				}
				remHits := 0
				if probe.usedExistingBinding && !prevEx {
					remHits = 1
				}
				return genericBipartiteOutcome{
					matched:        true,
					rememberedHits: remHits,
					anyUnclear:     probe.unclearCount > prevUncCount,
					dynDiffs:       probe.dynCount - prevDyn,
				}
			},
			func() bool { return work.canceled() },
			func() bool { return work.budgetExceeded() },
		)
		switch st {
		case bipartiteCanceled:
			sess.aborted = true
			return genericMatchVerdict{}
		case bipartiteBudget:
			if orderedOK {
				sess.adopt(ordered)
				return appMadeVerdict()
			}
			return sess.markUnclear(fieldName, "work_limit_exceeded")
		case bipartiteNoMatch:
			if orderedOK {
				sess.adopt(ordered)
				return appMadeVerdict()
			}
			if firstRefusal.isRefused() {
				return firstRefusal
			}
			return orderedVerdict
		}
		for u, e := range edges {
			ver := matchPackStreamValues(work, fieldName, r[remRec[u]], l[remLive[e.lIdx]], depth+1)
			if work.aborted {
				sess.aborted = true
				return genericMatchVerdict{}
			}
			if ver.isRefused() {
				if orderedOK {
					sess.adopt(ordered)
					return appMadeVerdict()
				}
				return ver
			}
		}
		if orderedOK && work.unclearCount >= ordered.unclearCount {
			sess.adopt(ordered)
			return appMadeVerdict()
		}
		work.usedArrayReorder = true
		work.usedUnorderedList = true
		sess.adopt(work)
		return appMadeVerdict()
	case packStreamBytes:
		l, ok := lv.(packStreamBytes)
		if !ok {
			return refuseGeneric(reasonKeyMismatch, fieldName)
		}
		if bytes.Equal(r, l) {
			sess.equalLeafCount++
			return sameVerdict()
		}
		return sess.markUnclear(fieldName, "bolt_bytes_diff")
	default:
		rs, rOK := packStreamScalarText(rv)
		ls, lOK := packStreamScalarText(lv)
		if rOK && lOK {
			if rs == ls {
				sess.noteEqualLeaf(fieldName, rs)
				return sameVerdict()
			}
			return matchTokenOrSegmented(sess, fieldName, rs, ls)
		}
		return refuseGeneric(reasonKeyMismatch, fieldName)
	}
}

// matchProtobufStringMapPayload parses Go protobuf wire-encoded
// map<string,string> sequences (repeated <tag><entryLen><0x0a><kLen><k><0x12><vLen><v>)
// and compares entries by key ignoring random Go map iteration order, refusing
// missing/extra keys or changed static values.
func matchProtobufStringMapPayload(sess *dynamicMatchSession, recRaw, liveRaw []byte) (bool, genericMatchVerdict) {
	rTag, rMap, rOrder, rOK := parseProtobufStringMapEntries(recRaw)
	if !rOK {
		return false, genericMatchVerdict{}
	}
	lTag, lMap, lOrder, lOK := parseProtobufStringMapEntries(liveRaw)
	if !lOK || rTag != lTag {
		return false, genericMatchVerdict{}
	}
	if len(rMap) != len(lMap) {
		return false, genericMatchVerdict{}
	}
	keys := make([]string, 0, len(rMap))
	for k := range rMap {
		if _, exists := lMap[k]; !exists {
			// A repeated {1: string, 2: string} protobuf batch with new IDs
			// per run looks wire-identical to map<string,string>. When key
			// sets differ, decline rather than refusing as a missing map key
			// so the general binary/text matcher can judge the changing IDs.
			return false, genericMatchVerdict{}
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)
	probe := sess.clone()
	for _, k := range keys {
		lv := lMap[k]
		rv := rMap[k]
		if rv == lv {
			continue
		}
		if v := matchTokenOrSegmented(probe, k, rv, lv); v.isRefused() {
			return true, v
		}
	}
	if len(rOrder) == len(lOrder) {
		for i := range rOrder {
			if rOrder[i] != lOrder[i] {
				probe.usedArrayReorder = true
				probe.usedUnorderedList = true
				break
			}
		}
	}
	sess.adopt(probe)
	if probe.anyUnclear {
		return true, unclearVerdict(probe.unclearField)
	}
	return true, appMadeVerdict()
}

func readProtoVarint(b []byte, pos int) (uint64, int, bool) {
	var v uint64
	var shift uint
	for i := 0; i < 10 && pos < len(b); i++ {
		c := b[pos]
		pos++
		v |= uint64(c&0x7f) << shift
		if c < 0x80 {
			return v, pos, true
		}
		shift += 7
	}
	return 0, pos, false
}

func parseProtobufStringMapEntries(raw []byte) (tag uint64, entries map[string]string, order []string, ok bool) {
	if len(raw) < 8 {
		return 0, nil, nil, false
	}
	entries = make(map[string]string, 4)
	pos := 0
	for pos < len(raw) {
		t, next, valid := readProtoVarint(raw, pos)
		if !valid || (t&0x07) != 2 { // wire type 2 = length-delimited
			return 0, nil, nil, false
		}
		if len(entries) == 0 {
			tag = t
		} else if t != tag {
			return 0, nil, nil, false
		}
		entryLen, next2, valid := readProtoVarint(raw, next)
		if !valid || entryLen < 2 || entryLen > uint64(len(raw)-next2) {
			return 0, nil, nil, false
		}
		entry := raw[next2 : next2+int(entryLen)]
		pos = next2 + int(entryLen)
		// Parse map entry message: field 1 (0x0a) = key string, field 2 (0x12) = value string.
		ep := 0
		var k, v string
		var gotK, gotV bool
		for ep < len(entry) {
			ft, eNext, valid := readProtoVarint(entry, ep)
			if !valid || (ft&0x07) != 2 {
				return 0, nil, nil, false
			}
			sLen, eNext2, valid := readProtoVarint(entry, eNext)
			if !valid || sLen > uint64(len(entry)-eNext2) {
				return 0, nil, nil, false
			}
			sBytes := entry[eNext2 : eNext2+int(sLen)]
			if !isUTF8TextPayload(sBytes) {
				return 0, nil, nil, false
			}
			switch ft >> 3 {
			case 1:
				k = string(sBytes)
				gotK = true
			case 2:
				v = string(sBytes)
				gotV = true
			default:
				return 0, nil, nil, false
			}
			ep = eNext2 + int(sLen)
		}
		if !gotK || !gotV {
			return 0, nil, nil, false
		}
		if _, dup := entries[k]; dup {
			return 0, nil, nil, false
		}
		entries[k] = v
		order = append(order, k)
	}
	if len(entries) < 2 {
		return 0, nil, nil, false
	}
	return tag, entries, order, true
}

// matchUnorderedBinaryTextRuns handles binary frames where adjacent
// (key, value) text-run pairs (e.g. an embedded map written in random Go map
// iteration order) share the exact same key set (>=2 distinct keys). Flat
// unkeyed permutations (such as Transfer{from:"alice", to:"bob"} vs
// {from:"bob", to:"alice"}) are NEVER accepted. Changed static values refuse.
func matchUnorderedBinaryTextRuns(sess *dynamicMatchSession, recRuns, liveRuns []binaryTextRun) (bool, genericMatchVerdict) {
	if len(recRuns) < 4 || len(recRuns) != len(liveRuns) {
		return false, genericMatchVerdict{}
	}
	prefix := 0
	for prefix < len(recRuns) && bytes.Equal(recRuns[prefix].data, liveRuns[prefix].data) {
		prefix++
	}
	rem := len(recRuns) - prefix
	if rem < 4 || rem%2 != 0 {
		return false, genericMatchVerdict{}
	}
	rKV := make(map[string][]byte, rem/2)
	lKV := make(map[string][]byte, rem/2)
	for i := prefix; i < len(recRuns); i += 2 {
		rk := string(recRuns[i].data)
		lk := string(liveRuns[i].data)
		if _, dup := rKV[rk]; dup {
			return false, genericMatchVerdict{}
		}
		if _, dup := lKV[lk]; dup {
			return false, genericMatchVerdict{}
		}
		rKV[rk] = recRuns[i+1].data
		lKV[lk] = liveRuns[i+1].data
	}
	if len(rKV) < 2 || len(rKV) != len(lKV) {
		return false, genericMatchVerdict{}
	}
	keys := make([]string, 0, len(rKV))
	for k := range rKV {
		if _, ok := lKV[k]; !ok {
			return false, genericMatchVerdict{}
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)
	probe := sess.clone()
	for _, k := range keys {
		rv, lv := rKV[k], lKV[k]
		if bytes.Equal(rv, lv) {
			continue
		}
		if v := matchTokenOrSegmented(probe, k, string(rv), string(lv)); v.isRefused() {
			return true, v
		}
	}
	probe.usedDyn = true
	probe.usedArrayReorder = true
	sess.adopt(probe)
	if probe.anyUnclear {
		return true, unclearVerdict(probe.unclearField)
	}
	return true, appMadeVerdict()
}

func areBoltMessagesAllReads(msgs []packStreamStruct) bool {
	if len(msgs) == 0 {
		return false
	}
	for _, m := range msgs {
		switch m.tag {
		case 0x01, // HELLO
			0x0f, // RESET
			0x12, // COMMIT
			0x13, // ROLLBACK
			0x2f, // DISCARD
			0x3f, // PULL
			0x54, // TELEMETRY
			0x66, // ROUTE
			0x6a: // LOGON
		case 0x11: // BEGIN (read-only when extra map has mode="r")
			readTx := false
			if len(m.fields) >= 1 {
				if extra, okMap := m.fields[0].(packStreamMap); okMap {
					if modeVal, okMode := extra.entries["mode"].(string); okMode && strings.EqualFold(strings.TrimSpace(modeVal), "r") {
						readTx = true
					}
				}
			}
			if !readTx {
				return false
			}
		case 0x10: // RUN
			if len(m.fields) == 0 {
				return false
			}
			if cypher, okStr := m.fields[0].(string); !okStr || !isBoltReadOnlyMatch(cypher) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// isLargeBoltAllReads streams Bolt 2-byte chunk headers across all of reqBuff
// without copying >64 KiB payloads, checking EVERY Bolt message in the frame
// (so a write RUN after a 70 KiB read RUN is never misclassified as a read).
func isLargeBoltAllReads(reqBuff [][]byte) bool {
	total := totalBytes(reqBuff)
	if total < 4 {
		return false
	}
	ci, co := 0, 0
	rem := total
	readExact := func(dst []byte) bool {
		if len(dst) > rem {
			return false
		}
		got := 0
		for got < len(dst) {
			for ci < len(reqBuff) && co >= len(reqBuff[ci]) {
				ci++
				co = 0
			}
			if ci >= len(reqBuff) {
				return false
			}
			n := copy(dst[got:], reqBuff[ci][co:])
			got += n
			co += n
			rem -= n
		}
		return true
	}
	skipExact := func(n int) bool {
		if n > rem {
			return false
		}
		for n > 0 {
			for ci < len(reqBuff) && co >= len(reqBuff[ci]) {
				ci++
				co = 0
			}
			if ci >= len(reqBuff) {
				return false
			}
			avail := len(reqBuff[ci]) - co
			if avail > n {
				avail = n
			}
			co += avail
			rem -= avail
			n -= avail
		}
		return true
	}

	const maxMsgHead = 8192
	var hdr [2]byte
	msgCount := 0
	for rem > 0 {
		var head []byte
		msgBytes := 0
		gotEnd := false
		for rem > 0 {
			if !readExact(hdr[:]) {
				return false
			}
			cLen := int(binary.BigEndian.Uint16(hdr[:]))
			if cLen == 0 {
				gotEnd = true
				break
			}
			if cLen > rem {
				return false
			}
			msgBytes += cLen
			if len(head) < maxMsgHead {
				want := maxMsgHead - len(head)
				if want > cLen {
					want = cLen
				}
				buf := make([]byte, want)
				if !readExact(buf) {
					return false
				}
				head = append(head, buf...)
				if cLen > want && !skipExact(cLen-want) {
					return false
				}
			} else if !skipExact(cLen) {
				return false
			}
		}
		if !gotEnd || msgBytes < 2 || len(head) < 2 {
			return false
		}
		if (head[0] & 0xf0) != 0xb0 {
			return false
		}
		tag := head[1]
		msgCount++
		switch tag {
		case 0x01, 0x0f, 0x12, 0x13, 0x2f, 0x3f, 0x54, 0x66, 0x6a:
		case 0x11: // BEGIN: must have mode="r" in extra map
			if len(head) != msgBytes {
				return false
			}
			v, _, ok := decodePackStreamValue(head, 0, 0)
			if !ok {
				return false
			}
			st, ok := v.(packStreamStruct)
			if !ok || !areBoltMessagesAllReads([]packStreamStruct{st}) {
				return false
			}
		case 0x10: // RUN: decode leading Cypher string
			cypherVal, _, ok := decodePackStreamValue(head, 2, 0)
			if !ok {
				return false
			}
			cypher, okStr := cypherVal.(string)
			if !okStr || !isBoltReadOnlyMatch(cypher) {
				return false
			}
		default:
			return false
		}
	}
	return msgCount > 0
}

// normalizeBoltBookmarksForColdCache produces a canonical byte representation
// of a Bolt PackStream frame with "bookmarks" removed from RUN (0x10 field 2)
// and BEGIN (0x11 field 0) extra maps so repeated reads up to 64 KiB whose only
// difference is driver-attached bookmarks match deterministically.
func normalizeBoltBookmarksForColdCache(raw []byte) ([]byte, bool) {
	msgs, ok := parseBoltPackStreamMessages(raw)
	if !ok || len(msgs) == 0 {
		return nil, false
	}
	hasExtraMap := false
	var b strings.Builder
	b.Grow(len(raw) + 32)
	for _, m := range msgs {
		b.WriteString("S:")
		b.WriteString(strconv.Itoa(int(m.tag)))
		b.WriteByte('[')
		for i, f := range m.fields {
			if i > 0 {
				b.WriteByte(',')
			}
			if (m.tag == 0x10 && i == 2) || (m.tag == 0x11 && i == 0) {
				if mp, okMap := f.(packStreamMap); okMap {
					hasExtraMap = true
					keys := make([]string, 0, len(mp.entries))
					for k := range mp.entries {
						if k == "bookmarks" {
							continue
						}
						keys = append(keys, k)
					}
					slices.Sort(keys)
					b.WriteString("M{")
					for ki, k := range keys {
						if ki > 0 {
							b.WriteByte(',')
						}
						b.WriteString(strconv.Quote(k))
						b.WriteByte('=')
						b.WriteString(canonicalPackStreamKey(mp.entries[k], 0))
					}
					b.WriteByte('}')
					continue
				}
			}
			b.WriteString(canonicalPackStreamKey(f, 0))
		}
		b.WriteString("];")
	}
	if !hasExtraMap {
		return nil, false
	}
	return []byte(b.String()), true
}

// matchBoltPackStreamMessageWithPrep compares two Neo4j Bolt PackStream message
// sequences using cached parsed structs on preparedGenericPayload.
func matchBoltPackStreamMessageWithPrep(sess *dynamicMatchSession, recPrep, livePrep *preparedGenericPayload) (bool, genericMatchVerdict) {
	if recPrep == nil || livePrep == nil {
		return false, genericMatchVerdict{}
	}
	rMsgs, rOK := recPrep.getBoltMessages()
	if !rOK {
		return false, genericMatchVerdict{}
	}
	lMsgs, lOK := livePrep.getBoltMessages()
	if !lOK {
		return false, genericMatchVerdict{}
	}
	if len(rMsgs) != len(lMsgs) {
		return false, genericMatchVerdict{}
	}
	probe := sess.clone()
	for i := range rMsgs {
		if v := matchPackStreamValues(probe, "bolt_message", rMsgs[i], lMsgs[i], 0); v.isRefused() {
			return true, v
		}
	}
	sess.adopt(probe)
	if probe.anyUnclear {
		return true, unclearVerdict(probe.unclearField)
	}
	return true, appMadeVerdict()
}
