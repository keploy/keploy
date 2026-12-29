package models

import (
	"encoding/json"
	"encoding/xml"
	"net/url"
	"strings"

	"go.keploy.io/server/v3/pkg/models/mysql"
)

// RegisterMessageDelivery declares, for mocks of kind, which per-test mocks
// carry a broker message delivery to an application consumer (for example an
// SQS ReceiveMessage response carrying Messages, or a Kafka Fetch response
// carrying records). A delivery consumed before the first test fires is spent
// once and must never be re-armed by the readiness-gate re-arm or re-staged
// into a test window.
//
// Predicates for one kind are OR-ed alongside the built-in SQS and Kafka
// detectors; a nil predicate is ignored. The returned function removes this
// registration; production code ignores it, tests use it to leave the registry
// as they found it.
func RegisterMessageDelivery(kind Kind, isDelivery func(*Mock) bool) (unregister func()) {
	return messageDeliveryHooks.add(kind, isDelivery)
}

var messageDeliveryHooks mockPredicates

const (
	deliveryUnknown uint8 = iota
	deliveryNo
	deliveryYes
)

// cacheMessageDeliveryState computes and caches the built-in broker message
// delivery classification once at ingest (DeriveLifetime) for kinds whose
// detection parses payloads (Kafka frames, SQS ReceiveMessage bodies, and
// MySQL SKIP LOCKED queries/responses) so hot consume paths never re-parse
// large payloads and empty polls stay deliveryNo before payloads can leave
// memory.
func (m *Mock) cacheMessageDeliveryState() {
	if m == nil || WindowBound(m.Kind) || m.TestModeInfo.Lifetime != LifetimePerTest || m.IsUndelivered() || m.IsProtocolPhase() {
		return
	}
	if m.onDisk != nil {
		if m.onDisk.messageDelivery {
			m.TestModeInfo.messageDeliveryState = deliveryYes
		}
		return
	}
	switch m.Kind {
	case HTTP:
		if m.Spec.HTTPReq == nil || m.Spec.HTTPResp == nil {
			return
		}
		if !isSQSReceiveMessageRequest(m.Spec.HTTPReq.URL, m.Spec.HTTPReq.Header, m.Spec.HTTPReq.Body) {
			m.TestModeInfo.messageDeliveryState = deliveryNo
			return
		}
	case HTTP2:
		if m.Spec.HTTP2Req == nil || m.Spec.HTTP2Resp == nil {
			return
		}
		if !isSQSReceiveMessageRequest(m.Spec.HTTP2Req.URL, m.Spec.HTTP2Req.Headers, m.Spec.HTTP2Req.Body) {
			m.TestModeInfo.messageDeliveryState = deliveryNo
			return
		}
	case KAFKA, MySQL:
		// Always cache Kafka and MySQL mocks (both deliveryYes and deliveryNo)
		// so hot consume paths never re-scan SQL/JSON payloads and empty polls
		// stay deliveryNo even if payloads later leave memory.
	default:
		// Non-SQS/Kafka/MySQL kinds have no built-in message-delivery detector
		// (only RegisterMessageDelivery hooks, which IsMessageDelivery still
		// evaluates before checking deliveryNo).
		m.TestModeInfo.messageDeliveryState = deliveryNo
		return
	}
	isDeliv, cacheable := isBuiltInMessageDelivery(m)
	if isDeliv {
		m.TestModeInfo.messageDeliveryState = deliveryYes
	} else if cacheable {
		m.TestModeInfo.messageDeliveryState = deliveryNo
	}
}

// IsMessageDelivery reports whether m is a per-test mock carrying a delivered
// message to a consumer (SQS ReceiveMessage with Messages, Kafka Fetch with
// records, or a mock accepted by RegisterMessageDelivery). The mock's lifetime
// must already be derived.
//
// Empty/idle polls, error responses, non-delivery actions (SendMessage,
// DeleteMessage, Kafka Produce/Metadata), window-bound mocks, undelivered
// calls, protocol-phase exchanges, and non-per-test mocks return false.
func IsMessageDelivery(m *Mock) bool {
	if m == nil || WindowBound(m.Kind) || m.TestModeInfo.Lifetime != LifetimePerTest {
		return false
	}
	if m.IsUndelivered() || m.IsProtocolPhase() {
		return false
	}
	if m.TestModeInfo.messageDeliveryState == deliveryYes {
		return true
	}
	if messageDeliveryHooks.match(m) {
		return true
	}
	if m.TestModeInfo.messageDeliveryState == deliveryNo {
		return false
	}
	if m.onDisk != nil {
		return m.onDisk.messageDelivery
	}
	isDeliv, _ := isBuiltInMessageDelivery(m)
	return isDeliv
}

func isBuiltInMessageDelivery(m *Mock) (isDelivery bool, cacheable bool) {
	if m == nil {
		return false, true
	}
	switch m.Kind {
	case HTTP:
		if m.Spec.HTTPReq == nil || m.Spec.HTTPResp == nil {
			return false, true
		}
		return isSQSReceiveMessageDelivery(
			m.Spec.HTTPReq.URL,
			m.Spec.HTTPReq.Header,
			m.Spec.HTTPReq.Body,
			m.Spec.HTTPResp.StatusCode,
			m.Spec.HTTPResp.Body,
		), true
	case HTTP2:
		if m.Spec.HTTP2Req == nil || m.Spec.HTTP2Resp == nil {
			return false, true
		}
		return isSQSReceiveMessageDelivery(
			m.Spec.HTTP2Req.URL,
			m.Spec.HTTP2Req.Headers,
			m.Spec.HTTP2Req.Body,
			m.Spec.HTTP2Resp.StatusCode,
			m.Spec.HTTP2Resp.Body,
		), true
	case KAFKA:
		return isKafkaFetchDelivery(m)
	case MySQL:
		return isMySQLSkipLockedDelivery(m), true
	default:
		return false, true
	}
}

// isMySQLSkipLockedDelivery reports whether m is a recorded MySQL query or
// prepared-statement execution carrying a SKIP LOCKED row-locking clause
// (e.g. SELECT ... FOR UPDATE SKIP LOCKED, FOR SHARE SKIP LOCKED, WITH ...
// (SELECT ... FOR UPDATE SKIP LOCKED) ..., or MariaDB LOCK IN SHARE MODE
// SKIP LOCKED) whose recorded response actually delivered at least one row
// (or affected at least one row for UPDATE/DELETE ... SKIP LOCKED).
// Empty/idle polls (0 rows, AffectedRows == 0, ERR, or missing response),
// plain FOR UPDATE / FOR SHARE / NOWAIT, and COM_STMT_PREPARE return false.
func isMySQLSkipLockedDelivery(m *Mock) bool {
	if m == nil || m.Kind != MySQL || len(m.Spec.MySQLRequests) == 0 || !hasMySQLDeliveryPayload(m.Spec.MySQLResponses) {
		return false
	}
	for i := range m.Spec.MySQLRequests {
		req := &m.Spec.MySQLRequests[i]
		var query string
		switch qp := req.Message.(type) {
		case *mysql.QueryPacket:
			if qp == nil {
				continue
			}
			query = qp.Query
			if query == "" {
				query = qp.LegacyQuery
			}
		case mysql.QueryPacket:
			query = qp.Query
			if query == "" {
				query = qp.LegacyQuery
			}
		case *mysql.StmtExecutePacket:
			if qp == nil {
				continue
			}
			query = req.StoredQuery()
		case mysql.StmtExecutePacket:
			query = req.StoredQuery()
		default:
			continue
		}
		if mysqlSQLHasSkipLocked(query) {
			return true
		}
	}
	return false
}

// hasMySQLDeliveryPayload reports whether at least one MySQL response packet
// delivered rows (TextResultSet/BinaryProtocolResultSet with len(Rows) > 0)
// or modified rows (OKPacket with AffectedRows > 0). Empty result sets,
// AffectedRows == 0, ERR packets, and missing responses return false.
func hasMySQLDeliveryPayload(resps []mysql.Response) bool {
	for i := range resps {
		switch msg := resps[i].Message.(type) {
		case *mysql.TextResultSet:
			if msg != nil && len(msg.Rows) > 0 {
				return true
			}
		case mysql.TextResultSet:
			if len(msg.Rows) > 0 {
				return true
			}
		case *mysql.BinaryProtocolResultSet:
			if msg != nil && len(msg.Rows) > 0 {
				return true
			}
		case mysql.BinaryProtocolResultSet:
			if len(msg.Rows) > 0 {
				return true
			}
		case *mysql.OKPacket:
			if msg != nil && msg.AffectedRows > 0 {
				return true
			}
		case mysql.OKPacket:
			if msg.AffectedRows > 0 {
				return true
			}
		}
	}
	return false
}

// mysqlSQLHasSkipLocked scans a MySQL SQL statement for a SKIP LOCKED locking
// clause (FOR {UPDATE|SHARE} [OF tbl [, tbl]...] SKIP LOCKED or MariaDB
// LOCK IN SHARE MODE SKIP LOCKED), ignoring string literals, quoted
// identifiers, and comments while unwrapping MySQL /*! ... */ executable
// comments. Single-pass O(N) with zero allocations.
func mysqlSQLHasSkipLocked(sql string) bool {
	if !containsASCIIFold(sql, "skip") {
		return false
	}
	const (
		tokEOF uint8 = iota
		tokWord
		tokIdent
		tokString
		tokPunct
	)
	const (
		stNone uint8 = iota
		stFor
		stForMode
		stOfExpectTbl
		stOfAfterTbl
		stOfExpectQual
		stOfAfterQual
		stLock
		stLockIn
		stLockInShare
		stLockInShareMode
		stSkip
	)

	n := len(sql)
	i := 0
	nextTok := func() (kind uint8, word string, punct byte) {
		for i < n {
			ch := sql[i]
			if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' || ch == '\f' || ch == '\v' {
				i++
				continue
			}
			// Hash line comment: # ... \n
			if ch == '#' {
				if nl := strings.IndexByte(sql[i+1:], '\n'); nl < 0 {
					i = n
				} else {
					i += nl + 2
				}
				continue
			}
			// MySQL dash line comment: -- followed by whitespace/control or EOF.
			if ch == '-' && i+1 < n && sql[i+1] == '-' && (i+2 >= n || isMySQLDashCommentDelim(sql[i+2])) {
				if nl := strings.IndexByte(sql[i+2:], '\n'); nl < 0 {
					i = n
				} else {
					i += nl + 3
				}
				continue
			}
			// Block comment /* ... */ or MySQL executable comment /*!80001 ... */.
			if ch == '/' && i+1 < n && sql[i+1] == '*' {
				if i+2 < n && sql[i+2] == '!' {
					i += 3
					for i < n && sql[i] >= '0' && sql[i] <= '9' {
						i++
					}
					continue
				}
				end := strings.Index(sql[i+2:], "*/")
				if end < 0 {
					i = n
					return tokEOF, "", 0
				}
				i += end + 4
				continue
			}
			// Closing delimiter of an unwrapped MySQL executable comment.
			if ch == '*' && i+1 < n && sql[i+1] == '/' {
				i += 2
				continue
			}
			// Single-quoted string literal.
			if ch == '\'' {
				i++
				for i < n {
					if sql[i] == '\\' && i+1 < n {
						i += 2
						continue
					}
					if sql[i] == '\'' {
						if i+1 < n && sql[i+1] == '\'' {
							i += 2
							continue
						}
						i++
						break
					}
					i++
				}
				return tokString, "", 0
			}
			// Double-quoted string literal or ANSI identifier.
			if ch == '"' {
				i++
				for i < n {
					if sql[i] == '\\' && i+1 < n {
						i += 2
						continue
					}
					if sql[i] == '"' {
						if i+1 < n && sql[i+1] == '"' {
							i += 2
							continue
						}
						i++
						break
					}
					i++
				}
				return tokIdent, "", 0
			}
			// Backtick-quoted identifier.
			if ch == '`' {
				i++
				for i < n {
					if sql[i] == '`' {
						if i+1 < n && sql[i+1] == '`' {
							i += 2
							continue
						}
						i++
						break
					}
					i++
				}
				return tokIdent, "", 0
			}
			// Unquoted keyword or identifier.
			if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_' {
				start := i
				i++
				for i < n {
					c := sql[i]
					if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '$' {
						i++
						continue
					}
					break
				}
				return tokWord, sql[start:i], 0
			}
			i++
			return tokPunct, "", ch
		}
		return tokEOF, "", 0
	}

	restart := func(kind uint8, word string) uint8 {
		if kind == tokWord {
			if strings.EqualFold(word, "FOR") {
				return stFor
			}
			if strings.EqualFold(word, "LOCK") {
				return stLock
			}
		}
		return stNone
	}

	state := stNone
	for {
		kind, word, punct := nextTok()
		if kind == tokEOF {
			return false
		}
		switch state {
		case stNone:
			state = restart(kind, word)
		case stFor:
			if kind == tokWord && (strings.EqualFold(word, "UPDATE") || strings.EqualFold(word, "SHARE")) {
				state = stForMode
			} else {
				state = restart(kind, word)
			}
		case stForMode:
			if kind == tokWord && strings.EqualFold(word, "SKIP") {
				state = stSkip
			} else if kind == tokWord && strings.EqualFold(word, "OF") {
				state = stOfExpectTbl
			} else {
				state = restart(kind, word)
			}
		case stOfExpectTbl:
			if kind == tokWord || kind == tokIdent {
				state = stOfAfterTbl
			} else {
				state = restart(kind, word)
			}
		case stOfAfterTbl:
			if kind == tokPunct && punct == '.' {
				state = stOfExpectQual
			} else if kind == tokPunct && punct == ',' {
				state = stOfExpectTbl
			} else if kind == tokWord && strings.EqualFold(word, "SKIP") {
				state = stSkip
			} else {
				state = restart(kind, word)
			}
		case stOfExpectQual:
			if kind == tokWord || kind == tokIdent {
				state = stOfAfterQual
			} else {
				state = restart(kind, word)
			}
		case stOfAfterQual:
			if kind == tokPunct && punct == ',' {
				state = stOfExpectTbl
			} else if kind == tokWord && strings.EqualFold(word, "SKIP") {
				state = stSkip
			} else {
				state = restart(kind, word)
			}
		case stLock:
			if kind == tokWord && strings.EqualFold(word, "IN") {
				state = stLockIn
			} else {
				state = restart(kind, word)
			}
		case stLockIn:
			if kind == tokWord && strings.EqualFold(word, "SHARE") {
				state = stLockInShare
			} else {
				state = restart(kind, word)
			}
		case stLockInShare:
			if kind == tokWord && strings.EqualFold(word, "MODE") {
				state = stLockInShareMode
			} else {
				state = restart(kind, word)
			}
		case stLockInShareMode:
			if kind == tokWord && strings.EqualFold(word, "SKIP") {
				state = stSkip
			} else {
				state = restart(kind, word)
			}
		case stSkip:
			if kind == tokWord && strings.EqualFold(word, "LOCKED") {
				return true
			}
			state = restart(kind, word)
		}
	}
}

func isSQSReceiveMessageDelivery(rawURL string, headers map[string]string, reqBody string, statusCode int, respBody string) bool {
	if !isSQSReceiveMessageRequest(rawURL, headers, reqBody) {
		return false
	}
	return hasSQSReceiveMessages(statusCode, respBody)
}

func isSQSReceiveMessageRequest(rawURL string, headers map[string]string, reqBody string) bool {
	var contentType string
	for k, v := range headers {
		switch {
		case strings.EqualFold(k, "X-Amz-Target"):
			if strings.TrimSpace(v) == "AmazonSQS.ReceiveMessage" {
				return true
			}
		case strings.EqualFold(k, "Content-Type"):
			contentType = v
		}
	}
	if strings.Contains(rawURL, "Action=") {
		if u, err := url.Parse(rawURL); err == nil && u.Query().Get("Action") == "ReceiveMessage" {
			return true
		}
	}
	if reqBody != "" && (strings.Contains(strings.ToLower(contentType), "application/x-www-form-urlencoded") ||
		(contentType == "" && strings.Contains(reqBody, "Action=ReceiveMessage"))) {
		if vals, err := url.ParseQuery(reqBody); err == nil && vals.Get("Action") == "ReceiveMessage" {
			return true
		}
	}
	return false
}

func hasSQSReceiveMessages(statusCode int, respBody string) bool {
	if statusCode < 200 || statusCode >= 300 {
		return false
	}
	trimmed := strings.TrimSpace(respBody)
	if trimmed == "" {
		return false
	}
	if trimmed[0] == '<' {
		var xmlResp struct {
			Result struct {
				Messages []struct{} `xml:"Message"`
			} `xml:"ReceiveMessageResult"`
		}
		return xml.Unmarshal([]byte(trimmed), &xmlResp) == nil && len(xmlResp.Result.Messages) > 0
	}
	var jsonResp struct {
		Messages []json.RawMessage `json:"Messages"`
	}
	return json.Unmarshal([]byte(trimmed), &jsonResp) == nil && len(jsonResp.Messages) > 0
}

const kafkaFetchAPIKey = 1

func isKafkaFetchDelivery(m *Mock) (bool, bool) {
	if len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericResponses) == 0 {
		return false, true
	}
	if !isKafkaFetchRequest(m.Spec.GenericRequests) {
		return false, true
	}
	if IsIdleAnswer(m) {
		return false, true
	}
	return hasKafkaFetchRecords(m.Spec.GenericResponses)
}

func isKafkaFetchRequest(reqs []Payload) bool {
	for _, p := range reqs {
		for _, msg := range p.Message {
			data := strings.TrimSpace(msg.Data)
			if data == "" {
				continue
			}
			var frame struct {
				Header struct {
					APIKey *int `json:"apiKey"`
				} `json:"header"`
			}
			if err := json.Unmarshal([]byte(data), &frame); err != nil {
				return false
			}
			return frame.Header.APIKey != nil && *frame.Header.APIKey == kafkaFetchAPIKey
		}
	}
	return false
}

func hasKafkaFetchRecords(resps []Payload) (bool, bool) {
	kafkaIdleRegistered := idleHooks.hasKind(KAFKA)
	sawOpaqueWithoutIdleHook := false
	for _, p := range resps {
		for _, msg := range p.Message {
			data := strings.TrimSpace(msg.Data)
			if data == "" {
				continue
			}
			var frame struct {
				Body json.RawMessage `json:"body"`
			}
			if err := json.Unmarshal([]byte(data), &frame); err != nil {
				continue
			}
			raw := strings.TrimSpace(string(frame.Body))
			if raw == "" || raw == "null" {
				continue
			}
			if raw[0] == '"' {
				var opaque string
				if err := json.Unmarshal(frame.Body, &opaque); err == nil && strings.TrimSpace(opaque) != "" {
					if kafkaIdleRegistered {
						return true, true
					}
					sawOpaqueWithoutIdleHook = true
				}
				continue
			}
			if raw[0] != '{' {
				continue
			}
			var body struct {
				ErrorCode  int16  `json:"errorCode"`
				RawBodyB64 string `json:"rawBodyB64"`
				Topics     []struct {
					Partitions []struct {
						ErrorCode     int16  `json:"errorCode"`
						RawRecords    string `json:"rawRecords"`
						RecordBatches []struct {
							Records []json.RawMessage `json:"records"`
						} `json:"recordBatches"`
					} `json:"partitions"`
				} `json:"topics"`
			}
			if err := json.Unmarshal(frame.Body, &body); err != nil {
				continue
			}
			if strings.TrimSpace(body.RawBodyB64) != "" {
				if kafkaIdleRegistered {
					return true, true
				}
				sawOpaqueWithoutIdleHook = true
			}
			if body.ErrorCode != 0 {
				continue
			}
			for _, topic := range body.Topics {
				for _, part := range topic.Partitions {
					if part.ErrorCode != 0 {
						continue
					}
					if strings.TrimSpace(part.RawRecords) != "" {
						return true, true
					}
					for _, batch := range part.RecordBatches {
						if len(batch.Records) > 0 {
							return true, true
						}
					}
				}
			}
		}
	}
	return false, !sawOpaqueWithoutIdleHook
}
