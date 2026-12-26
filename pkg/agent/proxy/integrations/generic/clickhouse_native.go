package generic

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"strings"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/models"
)

// ClickHouse Native TCP Client packet parser and matcher.
// Protocol::Client packet types:
//   0x00 = Hello
//   0x01 = Query
//   0x04 = Ping (exact 1-byte packet)
//
// Reference wire layout (ClickHouse src/Core/Protocol.h, ClientInfo.cpp,
// clickhouse-go/v2, clickhouse-driver).

type clickHouseNativeQuery struct {
	queryID        string
	initialUser    string
	initialQueryID string
	initialAddress string
	osUser         string
	clientHostname string
	clientName     string
	stage          uint64
	compression    uint64
	sql            string
	tail           []byte
}

func readCHVarint(b []byte, pos int) (uint64, int, bool) {
	if pos >= len(b) {
		return 0, pos, false
	}
	v, n := binary.Uvarint(b[pos:])
	if n <= 0 {
		return 0, pos, false
	}
	return v, pos + n, true
}

func readCHString(b []byte, pos int, maxLen int) (string, int, bool) {
	l, next, ok := readCHVarint(b, pos)
	if !ok || l > uint64(maxLen) || int(l) > len(b)-next {
		return "", pos, false
	}
	end := next + int(l)
	return string(b[next:end]), end, true
}

func isPrintableASCIIString(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// isClickHouseNativeHello checks for a structurally valid ClickHouse Native
// TCP Client::Hello packet (0x00 + client_name + major + minor + tcp_proto_rev
// + default_db + user + password).
func isClickHouseNativeHello(buf []byte) bool {
	if len(buf) < 10 || buf[0] != 0x00 {
		return false
	}
	clientName, pos, ok := readCHString(buf, 1, 128)
	if !ok || !isPrintableASCIIString(clientName) {
		return false
	}
	major, pos, ok := readCHVarint(buf, pos)
	if !ok || major > 100 {
		return false
	}
	minor, pos, ok := readCHVarint(buf, pos)
	if !ok || minor > 1000 {
		return false
	}
	rev, pos, ok := readCHVarint(buf, pos)
	if !ok || rev < 50000 || rev > 100000 {
		return false
	}
	if _, pos, ok = readCHString(buf, pos, 256); !ok { // default_database
		return false
	}
	if _, pos, ok = readCHString(buf, pos, 256); !ok { // user
		return false
	}
	if _, pos, ok = readCHString(buf, pos, 1024); !ok { // password
		return false
	}
	return pos == len(buf)
}

// parseClickHouseNativeQuery parses a ClickHouse Native TCP Client::Query
// packet (0x01) produced by clickhouse-go / clickhouse-driver / clickhouse-client
// across protocol revisions 54032..54470+.
func parseClickHouseNativeQuery(buf []byte) (clickHouseNativeQuery, bool) {
	var out clickHouseNativeQuery
	if len(buf) < 20 || buf[0] != 0x01 {
		return out, false
	}
	queryID, pos, ok := readCHString(buf, 1, 256)
	if !ok {
		return out, false
	}
	out.queryID = queryID
	if pos >= len(buf) {
		return out, false
	}
	queryKind := buf[pos]
	if queryKind != 0x01 && queryKind != 0x02 {
		return out, false
	}
	pos++
	var initialUser, initialQueryID, initialAddress string
	if initialUser, pos, ok = readCHString(buf, pos, 256); !ok {
		return out, false
	}
	if initialQueryID, pos, ok = readCHString(buf, pos, 256); !ok {
		return out, false
	}
	if initialAddress, pos, ok = readCHString(buf, pos, 256); !ok {
		return out, false
	}
	out.initialUser = initialUser
	out.initialQueryID = initialQueryID
	out.initialAddress = initialAddress

	// Try both with and without the 8-byte initial_query_start_time_microseconds
	// field added at protocol revision 54449.
	tryAfterAddr := func(startPos int, hasStartTime bool) (clickHouseNativeQuery, bool) {
		p := startPos
		if hasStartTime {
			if len(buf)-p < 8 {
				return clickHouseNativeQuery{}, false
			}
			p += 8
		}
		if p >= len(buf) || buf[p] != 0x01 { // interface == TCP (1)
			return clickHouseNativeQuery{}, false
		}
		p++
		osUser, p, ok := readCHString(buf, p, 256)
		if !ok {
			return clickHouseNativeQuery{}, false
		}
		clientHost, p, ok := readCHString(buf, p, 256)
		if !ok {
			return clickHouseNativeQuery{}, false
		}
		clientName, p, ok := readCHString(buf, p, 256)
		if !ok || !isPrintableASCIIString(clientName) {
			return clickHouseNativeQuery{}, false
		}
		major, p, ok := readCHVarint(buf, p)
		if !ok || major > 100 {
			return clickHouseNativeQuery{}, false
		}
		minor, p, ok := readCHVarint(buf, p)
		if !ok || minor > 1000 {
			return clickHouseNativeQuery{}, false
		}
		rev, p, ok := readCHVarint(buf, p)
		if !ok || rev < 54032 || rev > 100000 {
			return clickHouseNativeQuery{}, false
		}
		if rev >= 54060 {
			if _, p, ok = readCHString(buf, p, 256); !ok { // quota_key
				return clickHouseNativeQuery{}, false
			}
		}
		if rev >= 54448 {
			if _, p, ok = readCHVarint(buf, p); !ok { // distributed_depth
				return clickHouseNativeQuery{}, false
			}
		}
		if rev >= 54401 {
			if _, p, ok = readCHVarint(buf, p); !ok { // version_patch
				return clickHouseNativeQuery{}, false
			}
		}
		if rev >= 54442 {
			if p >= len(buf) {
				return clickHouseNativeQuery{}, false
			}
			otel := buf[p]
			p++
			if otel == 1 {
				if len(buf)-p < 24 {
					return clickHouseNativeQuery{}, false
				}
				p += 24                                         // 16-byte trace_id + 8-byte span_id
				if _, p, ok = readCHString(buf, p, 1024); !ok { // tracestate
					return clickHouseNativeQuery{}, false
				}
				if p >= len(buf) {
					return clickHouseNativeQuery{}, false
				}
				p++ // trace_flags
			} else if otel != 0 {
				return clickHouseNativeQuery{}, false
			}
		}
		if rev >= 54453 {
			if _, p, ok = readCHVarint(buf, p); !ok { // collaborate_with_initiator
				return clickHouseNativeQuery{}, false
			}
			if _, p, ok = readCHVarint(buf, p); !ok { // count_participating_replicas
				return clickHouseNativeQuery{}, false
			}
			if _, p, ok = readCHVarint(buf, p); !ok { // number_of_current_replica
				return clickHouseNativeQuery{}, false
			}
		}

		// Settings: sequence of key/value pairs terminated by empty key (0x00).
		// Rev >= 54429 adds a 1-byte flags varint before each string value.
		const maxSettings = 256
		for i := 0; i < maxSettings; i++ {
			k, next, ok := readCHString(buf, p, 256)
			if !ok {
				return clickHouseNativeQuery{}, false
			}
			p = next
			if k == "" {
				break
			}
			if rev >= 54429 {
				if _, p, ok = readCHVarint(buf, p); !ok { // flags
					return clickHouseNativeQuery{}, false
				}
				if _, p, ok = readCHString(buf, p, 4096); !ok { // value
					return clickHouseNativeQuery{}, false
				}
			} else {
				// Pre-54429 settings used typed values; abort cleanly if non-empty.
				return clickHouseNativeQuery{}, false
			}
		}

		if rev >= 54441 {
			if _, p, ok = readCHString(buf, p, 256); !ok { // interserver_secret
				return clickHouseNativeQuery{}, false
			}
		}
		stage, p, ok := readCHVarint(buf, p)
		if !ok || stage > 2 {
			return clickHouseNativeQuery{}, false
		}
		compression, p, ok := readCHVarint(buf, p)
		if !ok || compression > 1 {
			return clickHouseNativeQuery{}, false
		}
		sqlStr, p, ok := readCHString(buf, p, maxGenericDynamicValBytes)
		if !ok || len(strings.TrimSpace(sqlStr)) == 0 || !utf8.ValidString(sqlStr) {
			return clickHouseNativeQuery{}, false
		}
		// Rev >= 54459 optionally encodes query parameters before trailing Data block.
		res := out
		res.osUser = osUser
		res.clientHostname = clientHost
		res.clientName = clientName
		res.stage = stage
		res.compression = compression
		res.sql = sqlStr
		res.tail = buf[p:]
		return res, true
	}

	// Prefer the revision-54449+ layout first, then pre-54449 layout.
	if q, ok := tryAfterAddr(pos, true); ok {
		return q, true
	}
	if q, ok := tryAfterAddr(pos, false); ok {
		return q, true
	}
	return clickHouseNativeQuery{}, false
}

// isClickHouseReadSQL reports whether sql is a read-only ClickHouse statement
// eligible to repeat its own recorded answer (SELECT, SHOW, DESCRIBE, DESC,
// EXISTS, or WITH ... SELECT without mutating keywords).
func isClickHouseReadSQL(sql string) bool {
	trimmed := strings.TrimSpace(stripLeadingSQLComments(sql))
	if trimmed == "" {
		return false
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return false
	}
	first := strings.ToUpper(strings.TrimLeft(fields[0], "("))
	switch first {
	case "SELECT", "SHOW", "DESCRIBE", "DESC", "EXISTS":
		return true
	case "WITH":
		upper := strings.ToUpper(trimmed)
		for _, mut := range []string{"INSERT ", "ALTER ", "CREATE ", "DROP ", "TRUNCATE ", "DELETE ", "UPDATE ", "ATTACH ", "DETACH ", "RENAME ", "OPTIMIZE "} {
			if strings.Contains(upper, mut) {
				return false
			}
		}
		return strings.Contains(upper, "SELECT")
	default:
		return false
	}
}

// matchClickHouseNativeQueryPayload compares two ClickHouse Native TCP
// Client::Query packets. Stage, compression, SQL text, and trailing data block
// are checked strictly; client metadata (user, address, OS user, host, client
// name, query ID) only orders candidates (verdictUnclear with one notice).
func matchClickHouseNativeQueryPayload(sess *dynamicMatchSession, recRaw, liveRaw []byte) (bool, genericMatchVerdict) {
	if sess.opts.MockReplay || len(recRaw) < 20 || len(liveRaw) < 20 || recRaw[0] != 0x01 || liveRaw[0] != 0x01 {
		return false, genericMatchVerdict{}
	}
	recQ, okR := parseClickHouseNativeQuery(recRaw)
	if !okR {
		return false, genericMatchVerdict{}
	}
	liveQ, okL := parseClickHouseNativeQuery(liveRaw)
	if !okL {
		return false, genericMatchVerdict{}
	}
	if recQ.stage != liveQ.stage || recQ.compression != liveQ.compression {
		return true, refuseGeneric(reasonCommand, "clickhouse_query_stage")
	}
	sqlV := matchBinaryTextRun(sess, []byte(recQ.sql), []byte(liveQ.sql))
	if sqlV.isRefused() {
		return true, sqlV
	}
	verdict := sqlV
	if len(recQ.tail) > 0 || len(liveQ.tail) > 0 {
		if !bytes.Equal(recQ.tail, liveQ.tail) {
			if len(recQ.tail) == 0 || len(liveQ.tail) == 0 {
				return true, refuseGeneric(reasonItemCount, "clickhouse_data_block")
			}
			v := sess.markUnclear("clickhouse_data_block", "binary_frame_diff")
			if v.kind > verdict.kind {
				verdict = v
			}
		}
	}
	metaPairs := [][2]string{
		{recQ.initialUser, liveQ.initialUser},
		{recQ.initialAddress, liveQ.initialAddress},
		{recQ.osUser, liveQ.osUser},
		{recQ.clientHostname, liveQ.clientHostname},
		{recQ.clientName, liveQ.clientName},
		{recQ.queryID, liveQ.queryID},
		{recQ.initialQueryID, liveQ.initialQueryID},
	}
	metaChanged := false
	for _, pair := range metaPairs {
		if pair[0] == pair[1] {
			if pair[0] != "" {
				sess.equalLeafCount++
			}
			continue
		}
		metaChanged = true
	}
	if metaChanged {
		v := sess.markUnclear("clickhouse_client_info", "clickhouse_client_metadata")
		if v.kind > verdict.kind {
			verdict = v
		}
	}
	return true, verdict
}

// mockRequestBytesEqual checks whether a recorded Generic mock's request
// payload bytes equal live byte-for-byte without allocating AST/node work.
func mockRequestBytesEqual(reqs []models.Payload, live []byte) bool {
	if len(reqs) == 0 || len(live) == 0 {
		return false
	}
	pos := 0
	for i := range reqs {
		for j := range reqs[i].Message {
			m := reqs[i].Message[j]
			if m.Type == models.String {
				if pos+len(m.Data) > len(live) || string(live[pos:pos+len(m.Data)]) != m.Data {
					return false
				}
				pos += len(m.Data)
			} else {
				dec, err := base64.StdEncoding.DecodeString(m.Data)
				if err != nil || pos+len(dec) > len(live) || !bytes.Equal(live[pos:pos+len(dec)], dec) {
					return false
				}
				pos += len(dec)
			}
		}
	}
	return pos == len(live)
}
