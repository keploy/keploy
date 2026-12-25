package integrations

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/models"
)

const maxUncertainNoticeValueLen = 256

// UncertainAnswerRecorder is an optional MockMemDb capability implemented by
// MockManager (and forwarded through connection and round wrappers) for
// recording redacted uncertain-answer and date-choice notices at serve time.
type UncertainAnswerRecorder interface {
	RecordUncertainAnswer(notice models.UncertainAnswerNotice)
}

// SanitizeUncertainAnswerNotice redacts sensitive fields, positional/unnamed
// non-date values, and secret-shaped values on the UNCUT inputs before
// normalizing whitespace/control characters and truncating each text field to at
// most maxUncertainNoticeValueLen bytes.
func SanitizeUncertainAnswerNotice(n models.UncertainAnswerNotice) models.UncertainAnswerNotice {
	return SanitizeUncertainAnswerNoticeWithRedactors(n)
}

// SanitizeUncertainAnswerNoticeWithRedactors behaves like
// SanitizeUncertainAnswerNotice and additionally honors caller-supplied value
// redactors (such as a recording's redacted places or mock.Noise patterns).
//
// Recorded and Live values are printed ONLY when:
//   - the value is a verified unambiguous date, timestamp, or calendar period, OR
//   - the field has a real non-positional name, is not sensitive, and passes all
//     secret and recording redactors.
//
// Positional parameters (e.g. "?", "$1", "arg[0]", "cmd.args[1]", "param_1")
// and unnamed/generic payload fields (e.g. "", "payload", "body", "raw") print
// "(redacted)" for non-date values so plain passwords (such as MySQL
// "UPDATE users SET password=?" or Redis "AUTH hunter2") never leak raw.
func SanitizeUncertainAnswerNoticeWithRedactors(n models.UncertainAnswerNotice, extraRedactors ...func(string) bool) models.UncertainAnswerNotice {
	rawField := strings.TrimSpace(n.Field)
	sensitiveField := mismatch.IsSensitiveKey(rawField)
	namedField := hasRealUncertainFieldName(rawField)
	baseRedactor := mismatch.ValueRedactor(nil)

	field := rawField
	if field != "" {
		if baseRedactor(field) || anyRedactorMatches(field, extraRedactors) {
			field = mismatch.ValueRedacted
		} else {
			field = mismatch.ScrubSecretsInText(field)
		}
		field = truncateUncertainValue(cleanUncertainText(field), maxUncertainNoticeValueLen)
	}

	reason := strings.TrimSpace(n.Reason)
	if reason != "" {
		reason = mismatch.ScrubSecretsInText(reason)
		reason = truncateUncertainValue(cleanUncertainText(reason), maxUncertainNoticeValueLen)
	}

	return models.UncertainAnswerNotice{
		TestName: truncateUncertainValue(cleanUncertainText(strings.TrimSpace(n.TestName)), maxUncertainNoticeValueLen),
		Protocol: truncateUncertainValue(cleanUncertainText(strings.TrimSpace(n.Protocol)), maxUncertainNoticeValueLen),
		Kind:     truncateUncertainValue(cleanUncertainText(strings.TrimSpace(n.Kind)), maxUncertainNoticeValueLen),
		MockName: truncateUncertainValue(cleanUncertainText(strings.TrimSpace(n.MockName)), maxUncertainNoticeValueLen),
		Field:    field,
		Recorded: sanitizeUncertainValue(n.Recorded, namedField, sensitiveField, baseRedactor, extraRedactors),
		Live:     sanitizeUncertainValue(n.Live, namedField, sensitiveField, baseRedactor, extraRedactors),
		Reason:   reason,
	}
}

func anyRedactorMatches(raw string, redactors []func(string) bool) bool {
	for _, fn := range redactors {
		if fn != nil && fn(raw) {
			return true
		}
	}
	return false
}

func sanitizeUncertainValue(raw string, namedField, sensitiveField bool, baseRedactor func(string) bool, extraRedactors []func(string) bool) string {
	if raw == "" {
		return ""
	}
	// Always inspect the full uncut value before any truncation so secrets
	// appearing past byte 256 or spanning the truncation boundary are never
	// stored raw or half-truncated.
	if sensitiveField || (baseRedactor != nil && baseRedactor(raw)) || anyRedactorMatches(raw, extraRedactors) {
		return mismatch.ValueRedacted
	}
	// If the field has no real non-positional name, allow ONLY unambiguous
	// date/timestamp/period values; redact everything else (e.g. positional
	// SQL passwords or Redis AUTH tokens).
	if !namedField && !isSafeUncertainDateValue(raw) {
		return mismatch.ValueRedacted
	}
	scrubbed := mismatch.ScrubSecretsInText(raw)
	return truncateUncertainValue(cleanUncertainText(scrubbed), maxUncertainNoticeValueLen)
}

// hasRealUncertainFieldName reports whether field names a real structured
// field (such as "query.since", "body.created_at", "header.X-Trace-Id") rather
// than an empty, positional, or whole-payload placeholder.
func hasRealUncertainFieldName(field string) bool {
	s := strings.TrimSpace(field)
	if s == "" {
		return false
	}
	low := strings.ToLower(s)
	// Reject SQL/Redis/wire positional placeholders directly.
	if low == "?" || strings.HasPrefix(low, "$") || strings.HasPrefix(low, ":") || strings.HasPrefix(low, "@p") {
		return false
	}
	// Inspect the leaf segment after the last '.' (e.g. "cmd.args[1]" -> "args[1]").
	leaf := low
	if idx := strings.LastIndexByte(leaf, '.'); idx >= 0 {
		leaf = leaf[idx+1:]
	}
	if leaf == "" {
		return false
	}
	// Pure digits (e.g. "0", "args.1") are positional.
	if isUncertainAllDigits(leaf) {
		return false
	}
	// Strip trailing bracket index (e.g. "args[1]" -> "args") or numeric suffix
	// after '_' / '-' (e.g. "param_1" -> "param", "arg0" -> "arg").
	base := leaf
	hasIndex := false
	if br := strings.IndexByte(base, '['); br >= 0 && strings.HasSuffix(base, "]") {
		idxPart := base[br+1 : len(base)-1]
		if isUncertainAllDigits(idxPart) {
			hasIndex = true
			base = base[:br]
		}
	}
	// Check trailing digits with optional '_'/'-' separator.
	if !hasIndex {
		end := len(base)
		for end > 0 && base[end-1] >= '0' && base[end-1] <= '9' {
			end--
		}
		if end > 0 && end < len(base) {
			prefix := strings.TrimRight(base[:end], "_-")
			if isPositionalPlaceholderBase(prefix) {
				return false
			}
		}
	}
	if hasIndex && isPositionalPlaceholderBase(base) {
		return false
	}
	// Generic/whole-payload labels without a real field name (including
	// protocol-level whole-frame / binary / masked labels from Generic).
	switch base {
	case "", "?", "arg", "args", "param", "params", "bind", "binds",
		"col", "cols", "column", "columns", "field", "fields",
		"token", "tokens", "line", "lines", "part", "parts",
		"item", "items", "elem", "elems", "pos", "slot", "slots",
		"payload", "body", "raw", "cmd", "command", "query", "sql",
		"frame", "message", "msg", "value", "val", "data", "text",
		"request", "req", "input", "blob", "bytes", "whole",
		"cassandra_execute", "amqp_body", "binary_body",
		"masked_binary", "masked_piece":
		return false
	}
	if strings.HasPrefix(base, "masked_") ||
		strings.HasSuffix(base, "_body") ||
		strings.HasSuffix(base, "_binary") ||
		strings.HasSuffix(base, "_payload") ||
		strings.HasSuffix(base, "_execute") ||
		strings.HasSuffix(base, "_piece") ||
		strings.HasSuffix(base, "_frame") ||
		strings.HasSuffix(base, "_raw") ||
		strings.HasSuffix(base, "_blob") ||
		strings.HasSuffix(base, "_bytes") {
		return false
	}
	return true
}

func isPositionalPlaceholderBase(base string) bool {
	switch base {
	case "", "?", "p", "arg", "args", "param", "params", "bind", "binds",
		"col", "cols", "column", "columns", "field", "fields",
		"token", "tokens", "line", "lines", "part", "parts",
		"item", "items", "elem", "elems", "pos", "slot", "slots", "v", "val", "value":
		return true
	}
	return false
}

func isUncertainAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// isSafeUncertainDateValue reports whether raw is strictly a plain calendar
// date, ISO-8601/SQL date-time, delimited calendar period, or BSON $date
// literal — never free-form text or a bare password/secret.
func isSafeUncertainDateValue(raw string) bool {
	s := strings.TrimSpace(raw)
	n := len(s)
	if n < 7 || n > 64 {
		return false
	}
	// Plain ISO date: YYYY-MM-DD
	if n == 10 && s[4] == '-' && s[7] == '-' {
		_, err := time.Parse("2006-01-02", s)
		return err == nil
	}
	// Delimited calendar periods: YYYY-MM, YYYY-Qn, YYYY-Www
	if n == 7 && s[4] == '-' && isUncertainAllDigits(s[:4]) {
		if isUncertainAllDigits(s[5:]) {
			_, err := time.Parse("2006-01", s)
			return err == nil
		}
		if (s[5] == 'Q' || s[5] == 'q') && s[6] >= '1' && s[6] <= '4' {
			return true
		}
	}
	if n == 8 && s[4] == '-' && (s[5] == 'W' || s[5] == 'w') && isUncertainAllDigits(s[:4]) && isUncertainAllDigits(s[6:]) {
		week := int(s[6]-'0')*10 + int(s[7]-'0')
		return week >= 1 && week <= 53
	}
	// ISO-8601 / SQL date-times
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05Z07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
	} {
		if _, err := time.Parse(layout, s); err == nil {
			return true
		}
	}
	return false
}

func cleanUncertainText(s string) string {
	if s == "" {
		return ""
	}
	s = strings.ToValidUTF8(s, "")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '\r', '\n', '\t':
			b.WriteByte(' ')
		default:
			if unicode.IsControl(r) {
				continue
			}
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

func truncateUncertainValue(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	const ellipsis = "..."
	if maxBytes <= len(ellipsis) {
		return s[:maxBytes]
	}
	cut := maxBytes - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + ellipsis
}

// RecordUncertainAnswer sanitizes notice and records it on db when db
// implements UncertainAnswerRecorder.
func RecordUncertainAnswer(db MockMemDb, notice models.UncertainAnswerNotice) {
	RecordUncertainAnswerWithRedactors(db, notice)
}

// RecordUncertainAnswerWithRedactors sanitizes notice using the caller's
// additional value redactors (such as the recording's redacted places or
// mock.Noise patterns) and records it on db when db implements
// UncertainAnswerRecorder.
func RecordUncertainAnswerWithRedactors(db MockMemDb, notice models.UncertainAnswerNotice, extraRedactors ...func(string) bool) {
	if db == nil {
		return
	}
	rec, ok := db.(UncertainAnswerRecorder)
	if !ok {
		return
	}
	clean := SanitizeUncertainAnswerNoticeWithRedactors(notice, extraRedactors...)
	if clean.Field == "" && clean.Reason == "" && clean.Kind == "" && clean.Recorded == "" && clean.Live == "" {
		return
	}
	rec.RecordUncertainAnswer(clean)
}

const (
	// UncertainKindMarkedFieldDiff is the canonical Kind for calls served
	// when a noise-marked field differed under partial marking or >=5-word text.
	UncertainKindMarkedFieldDiff = "marked_field_diff"

	// MarkedFieldDiffReasonPartial is the shared wording when a served call
	// differs on a field marked on only part of the marked recordings of its kind.
	MarkedFieldDiffReasonPartial = "served recording with differing noise-marked field (marked on part of recordings for this call)"

	// MarkedFieldDiffReasonLongText is the shared wording when a served call
	// differs on a noise-marked text of 5 or more words.
	MarkedFieldDiffReasonLongText = "served recording with differing noise-marked text (5 or more words)"

	markedFieldLongTextWordThreshold = 5
)

// ShouldEmitMarkedFieldDiffNotice reports whether a served call with a
// differing noise-marked field must emit a report notice (shared across all
// protocols):
//   - true when the field is marked on only PART of the marked recordings of
//     its call kind (markedCount < totalMarkedOfKind, totalMarkedOfKind > 0);
//   - true when either recordedVal or liveVal contains at least 5 words
//     (e.g. a long LLM prompt/body marked on every recording);
//   - false (quiet) when the field is marked on ALL marked recordings of its
//     kind and neither side is a >=5-word text (such as per-run IDs/times).
func ShouldEmitMarkedFieldDiffNotice(markedCount, totalMarkedOfKind int, recordedVal, liveVal string) (emit bool, reason string) {
	if totalMarkedOfKind > 0 && markedCount < totalMarkedOfKind {
		return true, MarkedFieldDiffReasonPartial
	}
	if hasAtLeastNWords(recordedVal, markedFieldLongTextWordThreshold) ||
		hasAtLeastNWords(liveVal, markedFieldLongTextWordThreshold) {
		return true, MarkedFieldDiffReasonLongText
	}
	return false, ""
}

// RecordMarkedFieldDiffNotice is the single shared helper across all protocols
// for emitting ONE redacted uncertain-answer notice when a call is served on a
// differing noise-marked field. Returns true when a notice was recorded.
func RecordMarkedFieldDiffNotice(
	db MockMemDb,
	protocol, mockName, field, recordedVal, liveVal string,
	markedCount, totalMarkedOfKind int,
	extraRedactors ...func(string) bool,
) bool {
	emit, reason := ShouldEmitMarkedFieldDiffNotice(markedCount, totalMarkedOfKind, recordedVal, liveVal)
	if !emit {
		return false
	}
	RecordUncertainAnswerWithRedactors(db, models.UncertainAnswerNotice{
		Protocol: protocol,
		Kind:     UncertainKindMarkedFieldDiff,
		MockName: mockName,
		Field:    field,
		Recorded: recordedVal,
		Live:     liveVal,
		Reason:   reason,
	}, extraRedactors...)
	return true
}

// hasAtLeastNWords counts whitespace-separated tokens containing at least one
// Unicode letter, so UUIDs, pure numbers, and ISO/RFC1123 timestamps never
// trigger the 5-word long-text notice rule.
func hasAtLeastNWords(s string, minWords int) bool {
	if minWords <= 0 || len(s) < minWords {
		return false
	}
	words := 0
	inTok := false
	hasLetter := false
	for _, r := range s {
		if unicode.IsSpace(r) {
			if inTok && hasLetter {
				words++
				if words >= minWords {
					return true
				}
			}
			inTok = false
			hasLetter = false
			continue
		}
		inTok = true
		if unicode.IsLetter(r) {
			hasLetter = true
		}
	}
	if inTok && hasLetter {
		words++
	}
	return words >= minWords
}
