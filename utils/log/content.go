package log

import (
	"fmt"
	"os"
	"strings"

	"go.uber.org/zap"
)

// ContentEnv is the environment variable that opts in to including raw
// application/dependency payload content in logs and mismatch reports.
// By default (unset or false), raw payloads are redacted/summarized so
// customer data does not leak into logs or reports.
const ContentEnv = "KEPLOY_LOG_CONTENT"

// ContentEnabled reports whether raw payload content logging/reporting is
// explicitly enabled via KEPLOY_LOG_CONTENT. Defaults to false.
func ContentEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(ContentEnv))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// SummarizeContent returns a compact, content-free summary of a non-empty
// payload string without exposing any customer bytes. Empty strings stay empty.
func SummarizeContent(s string) string {
	if s == "" {
		return ""
	}
	return fmt.Sprintf("(redacted; %d bytes; set %s=1 to include)", len(s), ContentEnv)
}

// RedactContent returns s unchanged when KEPLOY_LOG_CONTENT is enabled, and
// a content-free summary otherwise.
func RedactContent(s string) string {
	if ContentEnabled() {
		return s
	}
	return SummarizeContent(s)
}

// ContentField returns a zap.Field carrying value only when KEPLOY_LOG_CONTENT
// is enabled; otherwise it logs a byte-count summary.
func ContentField(key, value string) zap.Field {
	return zap.String(key, RedactContent(value))
}

// ContentBytesField returns a zap.Field carrying value only when
// KEPLOY_LOG_CONTENT is enabled; otherwise it logs a byte-count summary.
func ContentBytesField(key string, value []byte) zap.Field {
	if len(value) == 0 {
		return zap.String(key, "")
	}
	if ContentEnabled() {
		return zap.ByteString(key, value)
	}
	return zap.String(key, fmt.Sprintf("(redacted; %d bytes; set %s=1 to include)", len(value), ContentEnv))
}
