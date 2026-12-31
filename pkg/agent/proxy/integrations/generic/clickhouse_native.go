package generic

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// ClickHouse Native TCP Client packet parser and matcher.
// Protocol::Client packet types:
//   0x00 = Hello (or 1-byte Addendum coalesced ahead of the first Query/Ping)
//   0x01 = Query
//   0x02 = Data
//   0x04 = Ping (exact 1-byte packet)
//
// Reference wire layout (ClickHouse src/Core/Protocol.h, ClientInfo.cpp,
// ch-go/proto/query.go, clickhouse-go/v2, clickhouse-driver).

type clickHouseNativeHello struct {
	clientName string
	major      uint64
	minor      uint64
	rev        uint64
	defaultDB  string
	user       string
	password   string
}

type clickHouseNativeQuery struct {
	queryID        string
	initialUser    string
	initialQueryID string
	initialAddress string
	osUser         string
	clientHostname string
	clientName     string
	quotaKey       string
	stage          uint64
	compression    uint64
	sql            string
	truncatedSQL   bool
	settings       map[string]string
	params         map[string]string
	dataBlock      []byte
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

// stripClickHouseLeadingAddendum strips a single leading 0x00 Addendum byte
// that clickhouse-go / clickhouse-driver write immediately after Hello without
// a server reply, causing the recorder to coalesce it onto the first Query
// (0x01) or Ping (0x04).
func stripClickHouseLeadingAddendum(buf []byte) []byte {
	if len(buf) >= 2 && buf[0] == 0x00 {
		if buf[1] == 0x04 && len(buf) == 2 {
			return buf[1:]
		}
		if buf[1] == 0x01 && len(buf) >= 21 {
			return buf[1:]
		}
	}
	return buf
}

// parseClickHouseNativeHello parses a ClickHouse Native TCP Client::Hello
// packet (0x00 + client_name + major + minor + tcp_proto_rev + default_db +
// user + password).
func parseClickHouseNativeHello(buf []byte) (clickHouseNativeHello, bool) {
	var out clickHouseNativeHello
	if len(buf) < 10 || buf[0] != 0x00 {
		return out, false
	}
	clientName, pos, ok := readCHString(buf, 1, 128)
	if !ok || !isPrintableASCIIString(clientName) {
		return out, false
	}
	major, pos, ok := readCHVarint(buf, pos)
	if !ok || major > 100 {
		return out, false
	}
	minor, pos, ok := readCHVarint(buf, pos)
	if !ok || minor > 1000 {
		return out, false
	}
	rev, pos, ok := readCHVarint(buf, pos)
	if !ok || rev < 50000 || rev > 100000 {
		return out, false
	}
	db, pos, ok := readCHString(buf, pos, 256)
	if !ok {
		return out, false
	}
	user, pos, ok := readCHString(buf, pos, 256)
	if !ok {
		return out, false
	}
	pass, pos, ok := readCHString(buf, pos, 1024)
	if !ok || pos != len(buf) {
		return out, false
	}
	out.clientName = clientName
	out.major = major
	out.minor = minor
	out.rev = rev
	out.defaultDB = db
	out.user = user
	out.password = pass
	return out, true
}

func isClickHouseNativeHello(buf []byte) bool {
	_, ok := parseClickHouseNativeHello(buf)
	return ok
}

// parseCHParameters decodes ClickHouse Native TCP query parameters encoded in
// the Setting wire format (key, flags, value) terminated by an empty key (0x00),
// followed by either EOF or a Client::Data packet (0x02).
func parseCHParameters(buf []byte, start int) (map[string]string, int, bool) {
	if start >= len(buf) {
		return nil, start, false
	}
	p := start
	var params map[string]string
	const maxParams = 256
	for i := 0; i < maxParams; i++ {
		k, next, ok := readCHString(buf, p, 256)
		if !ok {
			return nil, start, false
		}
		p = next
		if k == "" {
			if p == len(buf) || buf[p] == 0x02 {
				return params, p, true
			}
			return nil, start, false
		}
		if !isPrintableASCIIString(k) {
			return nil, start, false
		}
		flags, next, ok := readCHVarint(buf, p)
		if !ok || flags > 0x0f {
			return nil, start, false
		}
		p = next
		v, next, ok := readCHString(buf, p, maxGenericDynamicValBytes)
		if !ok || !utf8.ValidString(v) {
			return nil, start, false
		}
		p = next
		if params == nil {
			params = make(map[string]string, 4)
		}
		params[k] = v
	}
	return nil, start, false
}

// parseClickHouseNativeQuery parses a ClickHouse Native TCP Client::Query
// packet (0x01, with optional coalesced leading 0x00 Addendum byte) produced
// by clickhouse-go / clickhouse-driver / clickhouse-client across protocol
// revisions 54032..54470+.
func parseClickHouseNativeQuery(raw []byte) (clickHouseNativeQuery, bool) {
	return parseClickHouseNativeQueryPrefix(raw, false)
}

// isClickHouseReadQueryPrefix reports whether raw (possibly truncated to the
// 64 KiB read-inspection buffer) is a ClickHouse read-only Client::Query.
// Truncated SQL bodies only accept unambiguous leading read verbs (never WITH).
func isClickHouseReadQueryPrefix(raw []byte) bool {
	q, ok := parseClickHouseNativeQueryPrefix(raw, true)
	if !ok {
		return false
	}
	if q.truncatedSQL {
		return isClickHouseLeadingReadVerb(q.sql)
	}
	return isClickHouseReadSQL(q.sql)
}

func parseClickHouseNativeQueryPrefix(raw []byte, allowTruncatedSQL bool) (clickHouseNativeQuery, bool) {
	var out clickHouseNativeQuery
	buf := stripClickHouseLeadingAddendum(raw)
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
		var quotaKey string
		if rev >= 54060 {
			if quotaKey, p, ok = readCHString(buf, p, 256); !ok {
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
		// Rev >= 54429 adds a flags varint before each string value.
		var settings map[string]string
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
				var val string
				if val, p, ok = readCHString(buf, p, 4096); !ok { // value
					return clickHouseNativeQuery{}, false
				}
				if settings == nil {
					settings = make(map[string]string, 4)
				}
				settings[k] = val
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
		sqlStr, nextPos, ok := readCHString(buf, p, maxGenericDynamicValBytes)
		truncatedSQL := false
		if !ok && allowTruncatedSQL {
			if sqlLen, sPos, okLen := readCHVarint(buf, p); okLen && sqlLen > uint64(len(buf)-sPos) && sqlLen <= 16*1024*1024 && sPos < len(buf) {
				avail := buf[sPos:]
				if len(avail) > 512 {
					avail = avail[:512]
				}
				trimmedPrefix := trimIncompleteUTF8Tail(avail, int(sqlLen))
				if len(trimmedPrefix) > 0 && utf8.Valid(trimmedPrefix) {
					sqlStr = string(trimmedPrefix)
					nextPos = len(buf)
					truncatedSQL = true
					ok = true
				}
			}
		}
		if !ok || len(strings.TrimSpace(sqlStr)) == 0 || !utf8.ValidString(sqlStr) {
			return clickHouseNativeQuery{}, false
		}
		p = nextPos

		var params map[string]string
		if !truncatedSQL && p < len(buf) {
			if parsedParams, afterParams, okP := parseCHParameters(buf, p); okP {
				params = parsedParams
				p = afterParams
			}
		}

		res := out
		res.osUser = osUser
		res.clientHostname = clientHost
		res.clientName = clientName
		res.quotaKey = quotaKey
		res.stage = stage
		res.compression = compression
		res.sql = sqlStr
		res.truncatedSQL = truncatedSQL
		res.settings = settings
		res.params = params
		if !truncatedSQL {
			res.dataBlock = buf[p:]
		}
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

// stripClickHouseSQLCommentsAndLiterals replaces SQL line comments (--...\n),
// block comments (/*...*/), and single/double/backtick-quoted literals with
// spaces so keyword scanning never mistakes quoted string values (e.g.
// action IN ('create','update','delete')) for mutating SQL commands.
func stripClickHouseSQLCommentsAndLiterals(sql string) string {
	var out strings.Builder
	out.Grow(len(sql))
	for i := 0; i < len(sql); {
		c := sql[i]
		if c == '-' && i+1 < len(sql) && sql[i+1] == '-' {
			out.WriteByte(' ')
			i += 2
			for i < len(sql) && sql[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < len(sql) && sql[i+1] == '*' {
			out.WriteByte(' ')
			i += 2
			for i+1 < len(sql) && (sql[i] != '*' || sql[i+1] != '/') {
				i++
			}
			if i+1 < len(sql) {
				i += 2
			} else {
				i = len(sql)
			}
			continue
		}
		if c == '\'' || c == '"' || c == '`' {
			quote := c
			out.WriteByte(' ')
			i++
			for i < len(sql) {
				if sql[i] == '\\' && i+1 < len(sql) {
					i += 2
					continue
				}
				if sql[i] == quote {
					if i+1 < len(sql) && sql[i+1] == quote {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			continue
		}
		out.WriteByte(c)
		i++
	}
	return out.String()
}

func isClickHouseLeadingReadVerb(sql string) bool {
	cleaned := strings.TrimSpace(stripClickHouseSQLCommentsAndLiterals(sql))
	if cleaned == "" {
		return false
	}
	tokens := strings.FieldsFunc(strings.ToUpper(cleaned), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	})
	if len(tokens) == 0 {
		return false
	}
	switch tokens[0] {
	case "SELECT", "SHOW", "DESCRIBE", "DESC", "EXISTS", "EXPLAIN", "SET", "USE":
		return true
	default:
		return false
	}
}

// isClickHouseReadSQL reports whether sql is a read-only ClickHouse statement
// eligible to repeat its own recorded answer (SELECT, SHOW, DESCRIBE, DESC,
// EXISTS, EXPLAIN, SET, USE, or WITH ... SELECT without mutating keywords).
func isClickHouseReadSQL(sql string) bool {
	cleaned := strings.TrimSpace(stripClickHouseSQLCommentsAndLiterals(sql))
	if cleaned == "" {
		return false
	}
	tokens := strings.FieldsFunc(strings.ToUpper(cleaned), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	})
	if len(tokens) == 0 {
		return false
	}
	switch tokens[0] {
	case "SELECT", "SHOW", "DESCRIBE", "DESC", "EXISTS", "EXPLAIN", "SET", "USE":
		return true
	case "WITH":
		hasSelect := false
		for _, tok := range tokens[1:] {
			switch tok {
			case "INSERT", "ALTER", "CREATE", "DROP", "TRUNCATE", "DELETE", "UPDATE", "ATTACH", "DETACH", "RENAME", "OPTIMIZE":
				return false
			case "SELECT":
				hasSelect = true
			}
		}
		return hasSelect
	default:
		return false
	}
}

func isClickHouseOrderOnlySetting(key string) bool {
	return key == "max_execution_time"
}

func appendSortedCHMap(dst *bytes.Buffer, tag byte, m map[string]string, skipKey func(string) bool) {
	dst.WriteByte(tag)
	if len(m) == 0 {
		dst.WriteByte(0)
		return
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		if skipKey != nil && skipKey(k) {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var tmp [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(tmp[:], uint64(len(keys)))
	dst.Write(tmp[:n])
	for _, k := range keys {
		v := m[k]
		n = binary.PutUvarint(tmp[:], uint64(len(k)))
		dst.Write(tmp[:n])
		dst.WriteString(k)
		n = binary.PutUvarint(tmp[:], uint64(len(v)))
		dst.Write(tmp[:n])
		dst.WriteString(v)
	}
}

// normalizeClickHouseQueryForColdCache returns a canonical identity key for a
// read-only ClickHouse Native Query, Client::Hello, or Client::Ping with client
// metadata (query_id, local address/port, OS user, hostname, client_name/
// version, trace IDs) and optional leading 0x00 addendum stripped while keeping
// SQL, quota_key, settings (except max_execution_time), query parameters, and
// data block intact.
func normalizeClickHouseQueryForColdCache(raw []byte) ([]byte, bool) {
	if stripped := stripClickHouseLeadingAddendum(raw); len(stripped) == 1 && stripped[0] == 0x04 {
		return []byte("CHP\x00"), true
	}
	if h, ok := parseClickHouseNativeHello(raw); ok {
		var buf bytes.Buffer
		buf.WriteString("CHH\x00")
		var tmp [binary.MaxVarintLen64]byte
		n := binary.PutUvarint(tmp[:], uint64(len(h.defaultDB)))
		buf.Write(tmp[:n])
		buf.WriteString(h.defaultDB)
		n = binary.PutUvarint(tmp[:], uint64(len(h.user)))
		buf.Write(tmp[:n])
		buf.WriteString(h.user)
		n = binary.PutUvarint(tmp[:], uint64(len(h.password)))
		buf.Write(tmp[:n])
		buf.WriteString(h.password)
		return buf.Bytes(), true
	}
	q, ok := parseClickHouseNativeQuery(raw)
	if !ok || !isClickHouseReadSQL(q.sql) {
		return nil, false
	}
	var buf bytes.Buffer
	buf.Grow(len(q.sql) + len(q.dataBlock) + 64)
	buf.WriteString("CHQ\x00")
	var tmp [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(tmp[:], q.stage)
	buf.Write(tmp[:n])
	n = binary.PutUvarint(tmp[:], q.compression)
	buf.Write(tmp[:n])
	n = binary.PutUvarint(tmp[:], uint64(len(q.quotaKey)))
	buf.Write(tmp[:n])
	buf.WriteString(q.quotaKey)
	n = binary.PutUvarint(tmp[:], uint64(len(q.sql)))
	buf.Write(tmp[:n])
	buf.WriteString(q.sql)
	appendSortedCHMap(&buf, 'S', q.settings, isClickHouseOrderOnlySetting)
	appendSortedCHMap(&buf, 'P', q.params, nil)
	buf.WriteByte('D')
	buf.Write(q.dataBlock)
	return buf.Bytes(), true
}

func stripCHQuotedPair(a, b string) (string, string) {
	if len(a) >= 2 && len(b) >= 2 && a[0] == '\'' && a[len(a)-1] == '\'' && b[0] == '\'' && b[len(b)-1] == '\'' {
		ia := a[1 : len(a)-1]
		ib := b[1 : len(b)-1]
		if !strings.ContainsRune(ia, '\'') && !strings.ContainsRune(ib, '\'') {
			return ia, ib
		}
	}
	return a, b
}

func markSoftCHMeta(sess *dynamicMatchSession, field, reason string) {
	sess.softCHClientMeta = true
	if sess.unclearField == "" {
		sess.unclearField = field
	}
	if sess.unclearReason == "" {
		sess.unclearReason = reason
	}
}

func compareCHKeyValues(sess *dynamicMatchSession, kind string, recMap, liveMap map[string]string, allowOrderOnly func(string) bool) genericMatchVerdict {
	if len(recMap) == 0 && len(liveMap) == 0 {
		return genericMatchVerdict{}
	}
	keySet := make(map[string]struct{}, len(recMap)+len(liveMap))
	for k := range recMap {
		keySet[k] = struct{}{}
	}
	for k := range liveMap {
		keySet[k] = struct{}{}
	}
	keys := make([]string, 0, len(keySet))
	for k := range keySet {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var verdict genericMatchVerdict
	for _, k := range keys {
		fieldName := kind + ":" + k
		rv, okR := recMap[k]
		lv, okL := liveMap[k]
		if okR != okL {
			if allowOrderOnly != nil && allowOrderOnly(k) {
				markSoftCHMeta(sess, fieldName, "clickhouse_order_only_setting")
				continue
			}
			return refuseGeneric(reasonItemCount, fieldName)
		}
		if rv == lv {
			sess.noteEqualLeaf(fieldName, lv)
			continue
		}
		if allowOrderOnly != nil && allowOrderOnly(k) {
			markSoftCHMeta(sess, fieldName, "clickhouse_order_only_setting")
			continue
		}
		rvCmp, lvCmp := stripCHQuotedPair(rv, lv)
		v := sess.matchDynamicValue(fieldName, rvCmp, lvCmp)
		if v.isRefused() {
			return v
		}
		if v.kind > verdict.kind {
			verdict = v
		}
	}
	return verdict
}

// matchClickHouseNativeHelloPayload compares two ClickHouse Native TCP
// Client::Hello packets. Equal database and user record equal leaves so a
// matching recording always wins first; changed database, user, password, or
// client metadata (e.g. CI rename analytics -> default, app_writer -> default,
// or macOS -> Linux) record softCHClientMeta with a notice without refusing.
func matchClickHouseNativeHelloPayload(sess *dynamicMatchSession, recRaw, liveRaw []byte) (bool, genericMatchVerdict) {
	if sess.opts.MockReplay || len(recRaw) < 10 || len(liveRaw) < 10 || recRaw[0] != 0x00 || liveRaw[0] != 0x00 {
		return false, genericMatchVerdict{}
	}
	recH, okR := parseClickHouseNativeHello(recRaw)
	if !okR {
		return false, genericMatchVerdict{}
	}
	liveH, okL := parseClickHouseNativeHello(liveRaw)
	if !okL {
		return false, genericMatchVerdict{}
	}
	var verdict genericMatchVerdict
	if recH.defaultDB != liveH.defaultDB {
		markSoftCHMeta(sess, "clickhouse_hello:default_db", "clickhouse_client_metadata")
	} else if recH.defaultDB != "" {
		sess.noteEqualLeaf("clickhouse_hello:default_db", liveH.defaultDB)
	}
	if recH.user != liveH.user {
		markSoftCHMeta(sess, "clickhouse_hello:user", "clickhouse_client_metadata")
	} else if recH.user != "" {
		sess.noteEqualLeaf("clickhouse_hello:user", liveH.user)
	}
	if recH.password != liveH.password {
		if isLoginSecretFromOpenTestRequest(sess, liveH.password) {
			return true, refuseGeneric(reasonDynamicVal, "clickhouse_hello:password")
		}
		markSoftCHMeta(sess, "clickhouse_hello:password", "clickhouse_client_metadata")
	} else if recH.password != "" {
		sess.noteEqualLeaf("clickhouse_hello:password", liveH.password)
	}
	if recH.clientName != liveH.clientName || recH.major != liveH.major || recH.minor != liveH.minor || recH.rev != liveH.rev {
		markSoftCHMeta(sess, "clickhouse_client_info", "clickhouse_client_metadata")
	}
	return true, verdict
}

// matchClickHouseNativeQueryPayload compares two ClickHouse Native TCP
// Client::Query packets. Stage, compression, quota_key, SQL text, settings,
// query parameters, and trailing data block are checked strictly; client
// metadata (user, address, OS user, host, client name, query ID) and
// max_execution_time record softCHClientMeta (notice without demoting the fit
// to an already-answered earlier query).
func matchClickHouseNativeQueryPayload(sess *dynamicMatchSession, recRaw, liveRaw []byte) (bool, genericMatchVerdict) {
	if sess.opts.MockReplay {
		return false, genericMatchVerdict{}
	}
	recStripped := stripClickHouseLeadingAddendum(recRaw)
	liveStripped := stripClickHouseLeadingAddendum(liveRaw)
	if len(recStripped) < 20 || len(liveStripped) < 20 || recStripped[0] != 0x01 || liveStripped[0] != 0x01 {
		return false, genericMatchVerdict{}
	}
	recQ, okR := parseClickHouseNativeQuery(recStripped)
	if !okR {
		return false, genericMatchVerdict{}
	}
	liveQ, okL := parseClickHouseNativeQuery(liveStripped)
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

	if recQ.quotaKey != liveQ.quotaKey {
		if recQ.quotaKey == "" || liveQ.quotaKey == "" {
			return true, refuseGeneric(reasonItemCount, "clickhouse_quota_key")
		}
		v := sess.matchDynamicValue("clickhouse_quota_key", recQ.quotaKey, liveQ.quotaKey)
		if v.isRefused() {
			return true, v
		}
		if v.kind > verdict.kind {
			verdict = v
		}
	} else if recQ.quotaKey != "" {
		sess.noteEqualLeaf("clickhouse_quota_key", liveQ.quotaKey)
	}

	if setV := compareCHKeyValues(sess, "clickhouse_setting", recQ.settings, liveQ.settings, isClickHouseOrderOnlySetting); setV.isRefused() {
		return true, setV
	} else if setV.kind > verdict.kind {
		verdict = setV
	}

	if paramV := compareCHKeyValues(sess, "clickhouse_param", recQ.params, liveQ.params, nil); paramV.isRefused() {
		return true, paramV
	} else if paramV.kind > verdict.kind {
		verdict = paramV
	}

	if len(recQ.dataBlock) > 0 || len(liveQ.dataBlock) > 0 {
		if !bytes.Equal(recQ.dataBlock, liveQ.dataBlock) {
			if len(recQ.dataBlock) == 0 || len(liveQ.dataBlock) == 0 {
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
		markSoftCHMeta(sess, "clickhouse_client_info", "clickhouse_client_metadata")
	}
	return true, verdict
}

// noteClickHouseNormalizedServe records the standard uncertain-answer notice
// when a ClickHouse Hello or read query was served through normalizedReadMatch
// with changed client metadata (e.g., CI OS user/hostname/client-name rename)
// or order-only settings (max_execution_time).
func noteClickHouseNormalizedServe(logger *zap.Logger, db integrations.MockMemDb, mockName string, recReqs []models.Payload, reqBuff [][]byte) {
	liveTotal := totalBytes(reqBuff)
	if liveTotal < 10 || liveTotal > 64*1024 {
		return
	}
	liveRaw := joinChunksBounded(reqBuff, liveTotal)
	recRaw, okB := recordedPayloadsBytes(recReqs, 64*1024)
	if !okB {
		return
	}
	if liveH, okLH := parseClickHouseNativeHello(liveRaw); okLH {
		if recH, okRH := parseClickHouseNativeHello(recRaw); okRH {
			if recH.defaultDB != liveH.defaultDB || recH.user != liveH.user || recH.password != liveH.password || recH.clientName != liveH.clientName || recH.major != liveH.major || recH.minor != liveH.minor || recH.rev != liveH.rev {
				noteGenericDynamicValServe(logger, db, mockName, genericDynamicMatchOutcome{
					unclear:       true,
					unclearField:  "clickhouse_client_info",
					unclearReason: "clickhouse_client_metadata",
				})
			}
		}
		return
	}
	liveQ, okL := parseClickHouseNativeQuery(liveRaw)
	if !okL {
		return
	}
	recQ, okR := parseClickHouseNativeQuery(recRaw)
	if !okR {
		return
	}
	if recQ.initialUser != liveQ.initialUser ||
		recQ.osUser != liveQ.osUser ||
		recQ.clientHostname != liveQ.clientHostname ||
		recQ.clientName != liveQ.clientName ||
		recQ.settings["max_execution_time"] != liveQ.settings["max_execution_time"] {
		noteGenericDynamicValServe(logger, db, mockName, genericDynamicMatchOutcome{
			unclear:       true,
			unclearField:  "clickhouse_client_info",
			unclearReason: "clickhouse_client_metadata",
		})
	}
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
