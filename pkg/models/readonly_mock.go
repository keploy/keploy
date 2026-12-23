package models

import (
	"encoding/base64"
	"strings"
)

// IsReadOnlyDataMock reports, fail-closed, whether m is a proven read-only
// data-plane mock (never a write/mutating call, never an unknown/unclassified
// protocol, never a fault or protocol-phase frame).
//
// Used for:
//   - F1a: legacy mappingless sets' post-last-test (AtStop) read-only worker
//     ticks, which must not fail a set when fewer ticks fire on replay, while
//     unmade post-last-test writes continue to fail closed.
//   - F2d: redundant identical read checks.
func IsReadOnlyDataMock(m *Mock) bool {
	if m == nil {
		return false
	}
	if m.IsUndelivered() || m.Kind == ConnectionFailure || m.Kind == RevokedTests || m.IsAsync() || m.TestModeInfo.IsAsyncLane || m.Spec.Fault != nil {
		return false
	}
	if m.RecordedAsState() {
		return false
	}
	if cp := *m; cp.IsProtocolPhase() {
		return false
	}
	if _, isWrite := WriteKindOf(m); isWrite {
		return false
	}

	switch m.Kind {
	case HTTP, MySQL, Mongo:
		_, ok := ReadThroughKey(m)
		return ok
	case HTTP2:
		if m.Spec.HTTP2Req == nil || m.Spec.HTTP2Resp == nil {
			return false
		}
		if m.Spec.HTTP2Resp.StatusCode < 200 || m.Spec.HTTP2Resp.StatusCode >= 400 {
			return false
		}
		switch strings.ToUpper(strings.TrimSpace(string(m.Spec.HTTP2Req.Method))) {
		case "GET", "HEAD", "OPTIONS":
			return true
		default:
			return false
		}
	case PostgresV3:
		if m.Spec.PostgresV3 == nil || m.Spec.PostgresV3.Type != PostgresV3TypeQuery || m.Spec.PostgresV3.Query == nil {
			return false
		}
		return isReadOnlySQLSelect(m.Spec.PostgresV3.Query.SQLNormalized)
	case REDIS:
		return isReadOnlyRedisMock(m)
	default:
		// Fail closed for unknown or unclassified kinds.
		return false
	}
}

var readOnlyRedisCommands = map[string]bool{
	"GET":       true,
	"MGET":      true,
	"HGET":      true,
	"HMGET":     true,
	"HGETALL":   true,
	"HKEYS":     true,
	"HVALS":     true,
	"HLEN":      true,
	"HEXISTS":   true,
	"EXISTS":    true,
	"TTL":       true,
	"PTTL":      true,
	"TYPE":      true,
	"STRLEN":    true,
	"GETRANGE":  true,
	"LRANGE":    true,
	"LLEN":      true,
	"LINDEX":    true,
	"SMEMBERS":  true,
	"SISMEMBER": true,
	"SCARD":     true,
	"ZRANGE":    true,
	"ZSCORE":    true,
	"ZCARD":     true,
	"ZCOUNT":    true,
	"PING":      true,
}

func isReadOnlyRedisMock(m *Mock) bool {
	if len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericResponses) == 0 {
		return false
	}
	foundFrame := false
	for _, req := range m.Spec.GenericRequests {
		for _, msg := range req.Message {
			raw := decodeGenericMessage(msg)
			cmd, ok := parseRESPCommandName(raw)
			if !ok || !readOnlyRedisCommands[cmd] {
				return false
			}
			foundFrame = true
		}
	}
	return foundFrame
}

func decodeGenericMessage(msg OutputBinary) string {
	if strings.EqualFold(strings.TrimSpace(msg.Type), "base64") {
		if b, err := base64.StdEncoding.DecodeString(msg.Data); err == nil {
			return string(b)
		}
	}
	return msg.Data
}

// parseRESPCommandName extracts the uppercased Redis command name from a
// single RESP array (*N\r\n$len\r\nCMD\r\n...) or inline command. Rejects
// multi-command pipelines where any command is not parsed cleanly.
func parseRESPCommandName(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	if strings.HasPrefix(s, "*") {
		lines := strings.Split(s, "\r\n")
		if len(lines) < 3 || !strings.HasPrefix(lines[1], "$") {
			return "", false
		}
		// Reject pipelined frames containing more than one RESP command so a
		// GET+SET pipeline can never be misclassified as read-only.
		cmdCount := 0
		for _, ln := range lines {
			if strings.HasPrefix(ln, "*") {
				cmdCount++
			}
		}
		if cmdCount != 1 {
			return "", false
		}
		cmd := strings.ToUpper(strings.TrimSpace(lines[2]))
		return cmd, cmd != ""
	}
	if strings.Contains(s, "\n") {
		return "", false
	}
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return "", false
	}
	return strings.ToUpper(fields[0]), true
}
