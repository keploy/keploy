package integrations

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/models"
)

const (
	maxUncertainNoticeValueLen = 256

	// Canonical user-facing Kind values (never expose internal words like "unclear").
	UncertainKindDateChoice        = "date_choice"
	UncertainKindMarkedFieldDiff   = "marked_field_diff"
	UncertainKindUncomparedPayload = "uncompared_payload"
	UncertainKindChangedValue      = "changed_value"

	// Closed set of plain user-facing reason sentences, each naming a concrete
	// next step. No raw internal parser or matcher code may ever reach user
	// output (four sentences are emitted today; partial-marking moves to a
	// follow-up release).
	UncertainReasonDateChoice        = "Request date or time differed and matched another recording. Check this field; mark it as noise if it may change, or record again."
	UncertainReasonMarkedPartial     = "Field is marked as noise on only some recordings of this call. Check this field; mark it on all recordings if it may differ, or record again."
	UncertainReasonMarkedLongText    = "Long text field differed even though marked as noise. Check this field; keep the noise mark if it may vary, or record again."
	UncertainReasonUncomparedPayload = "Request payload could not be compared directly and served a fitting recording. Check this field; mark it as noise if it may differ, or record again."
	UncertainReasonChangingValue     = "Request value changed from the recording and matched a fitting recording. Check this field; mark it as noise if it may differ, or record again."

	// Aliases kept for callers referencing the marked-field reasons.
	MarkedFieldDiffReasonPartial  = UncertainReasonMarkedPartial
	MarkedFieldDiffReasonLongText = UncertainReasonMarkedLongText

	markedFieldLongTextWordThreshold = 5
	uncertainKeyPlaceholder          = "<key>"
	// maxUncertainDateWindow limits printed date/time values to dates within
	// 400 days of the recording or replay clock so historical/birth dates on
	// neutral or non-English fields never reach reports.
	maxUncertainDateWindow = 400 * 24 * time.Hour
)

// UncertainAnswerRecorder is an optional MockMemDb capability implemented by
// MockManager (and forwarded through connection and round wrappers) for
// recording redacted uncertain-answer and date-choice notices at serve time.
type UncertainAnswerRecorder interface {
	RecordUncertainAnswer(notice models.UncertainAnswerNotice)
}

// UncertainAnswerRecorderWithRefTimes is an optional extension of
// UncertainAnswerRecorder that preserves caller recording timestamps when the
// store performs defense-in-depth sanitization for the 400-day date guard.
type UncertainAnswerRecorderWithRefTimes interface {
	RecordUncertainAnswerWithRefTimes(notice models.UncertainAnswerNotice, refTimes []time.Time)
}

// SanitizeUncertainAnswerNotice sanitizes n so that:
//   - Recorded and Live are kept ONLY when the value is a verified pure date
//     or timestamp on a non-birth-date field within 400 days of the recording
//     or replay clock; in every other case both are omitted ("") so emails,
//     phone numbers, OTPs, PINs, person names, birth dates, secrets, and
//     internal placeholders never appear in YAML, text, terminal, or HTML.
//   - Map-key segments in Field that look like an email, phone number, long
//     number, UUID, or secret are replaced with "<key>".
//   - Kind and Reason are mapped onto the closed set of plain user sentences
//     so no internal matcher/parser token ever reaches a user.
func SanitizeUncertainAnswerNotice(n models.UncertainAnswerNotice) models.UncertainAnswerNotice {
	return SanitizeUncertainAnswerNoticeAt(n, nil)
}

// SanitizeUncertainAnswerNoticeWithRedactors behaves like
// SanitizeUncertainAnswerNotice and additionally replaces field segments
// matched by caller-supplied value redactors.
func SanitizeUncertainAnswerNoticeWithRedactors(n models.UncertainAnswerNotice, extraRedactors ...func(string) bool) models.UncertainAnswerNotice {
	return SanitizeUncertainAnswerNoticeAt(n, nil, extraRedactors...)
}

// SanitizeUncertainAnswerNoticeAt behaves like
// SanitizeUncertainAnswerNoticeWithRedactors and checks date/time values
// against both the replay clock and any recording reference times in refTimes
// (keeping a date only when it lies within 400 days of at least one).
func SanitizeUncertainAnswerNoticeAt(n models.UncertainAnswerNotice, refTimes []time.Time, extraRedactors ...func(string) bool) models.UncertainAnswerNotice {
	rawField := strings.TrimSpace(n.Field)
	birthField := isBirthDateField(rawField)
	baseRedactor := mismatch.ValueRedactor(nil)

	field := sanitizeUncertainFieldPath(n.Protocol, rawField, baseRedactor, extraRedactors)
	kind := normalizeUncertainKind(n.Kind, n.Reason)
	reason := plainUncertainReason(kind, n.Kind, n.Reason)

	rec := sanitizeUncertainDateOnlyValue(n.Recorded, birthField, refTimes, baseRedactor, extraRedactors)
	live := sanitizeUncertainDateOnlyValue(n.Live, birthField, refTimes, baseRedactor, extraRedactors)

	count := n.Count
	if count <= 0 {
		count = 1
	}

	return models.UncertainAnswerNotice{
		TestName: truncateUncertainValue(cleanUncertainText(strings.TrimSpace(n.TestName)), maxUncertainNoticeValueLen),
		Protocol: truncateUncertainValue(cleanUncertainText(strings.TrimSpace(n.Protocol)), maxUncertainNoticeValueLen),
		Kind:     kind,
		MockName: truncateUncertainValue(cleanUncertainText(strings.TrimSpace(n.MockName)), maxUncertainNoticeValueLen),
		Field:    field,
		Recorded: rec,
		Live:     live,
		Reason:   reason,
		Count:    count,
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

// sanitizeUncertainDateOnlyValue keeps ONLY verified pure calendar dates,
// timestamps, or calendar periods on non-birth-date fields that lie within
// 400 days of the replay or recording clock. Every other value (emails,
// phones, OTPs, PINs, person names, birth/historical dates, secrets, or
// internal placeholders like "unclear"/"presigned"/"reordered") is stripped to "".
func sanitizeUncertainDateOnlyValue(raw string, birthField bool, refTimes []time.Time, baseRedactor func(string) bool, extraRedactors []func(string) bool) string {
	s := strings.TrimSpace(raw)
	if s == "" || birthField {
		return ""
	}
	parsed, ok := parseSafeUncertainDateValue(s)
	if !ok || !isUncertainDateNearRef(parsed, refTimes) {
		return ""
	}
	if (baseRedactor != nil && baseRedactor(s)) || anyRedactorMatches(s, extraRedactors) {
		return ""
	}
	return truncateUncertainValue(cleanUncertainText(s), maxUncertainNoticeValueLen)
}

func isUncertainDateNearRef(t time.Time, refTimes []time.Time) bool {
	tu := t.UTC()
	check := func(ref time.Time) bool {
		if ref.IsZero() {
			return false
		}
		ru := ref.UTC()
		return !tu.Before(ru.Add(-maxUncertainDateWindow)) && !tu.After(ru.Add(maxUncertainDateWindow))
	}
	if check(time.Now().UTC()) {
		return true
	}
	for _, ref := range refTimes {
		if check(ref) {
			return true
		}
	}
	return false
}

// isBirthDateField reports whether field names a birth-date attribute whose
// date value is personal data and must never be printed. Checks both lowercased
// delimiter tokens (catching DoB, doB, patientDoB) and camelCase tokens
// (catching patientDob, customerDOB, dobYear).
func isBirthDateField(field string) bool {
	trimmed := strings.TrimSpace(field)
	if trimmed == "" {
		return false
	}
	low := strings.ToLower(trimmed)
	if strings.Contains(low, "birth") || strings.Contains(low, "bday") ||
		strings.Contains(low, "geburt") || strings.Contains(low, "nacimiento") ||
		strings.Contains(low, "naissance") || strings.Contains(low, "d.o.b") {
		return true
	}
	matchBirthTok := func(tok string) bool {
		switch tok {
		case "dob", "dateofbirth", "born", "bday", "birthdate", "birthday":
			return true
		}
		if strings.HasSuffix(tok, "dob") && len(tok) > 3 {
			return true
		}
		if strings.HasPrefix(tok, "dob") && len(tok) > 3 && isUncertainAllDigits(tok[3:]) {
			return true
		}
		return false
	}
	for _, tok := range strings.FieldsFunc(low, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if matchBirthTok(tok) {
			return true
		}
	}
	for _, tok := range splitUncertainCamelWords(trimmed) {
		if matchBirthTok(tok) {
			return true
		}
	}
	return false
}

// splitUncertainCamelWords splits a field path into lowercase tokens across
// non-alphanumeric delimiters and camelCase boundaries (e.g. "body.patientDob"
// -> ["body", "patient", "dob"], "customerDOB" -> ["customer", "dob"]).
func splitUncertainCamelWords(s string) []string {
	var out []string
	var cur []rune
	runes := []rune(s)
	flush := func() {
		if len(cur) > 0 {
			out = append(out, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if len(cur) > 0 && unicode.IsUpper(r) {
			prev := cur[len(cur)-1]
			nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower) {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return out
}

// normalizeUncertainKind maps raw internal kinds onto the closed user-facing
// kind vocabulary (never leaking "unclear" or internal tokens). Only an
// explicit clock-distance date choice maps to UncertainKindDateChoice; every
// other date/time difference maps to UncertainKindChangedValue.
func normalizeUncertainKind(rawKind, rawReason string) string {
	k := strings.ToLower(strings.TrimSpace(rawKind))
	r := strings.ToLower(strings.TrimSpace(rawReason))
	switch {
	case k == UncertainKindMarkedFieldDiff:
		return UncertainKindMarkedFieldDiff
	case k == UncertainKindDateChoice:
		return UncertainKindDateChoice
	case k == UncertainKindUncomparedPayload ||
		strings.Contains(r, "could not be compared") ||
		strings.Contains(r, "binary") ||
		strings.Contains(r, "masked") ||
		strings.Contains(r, "fallback") ||
		strings.Contains(r, "oversized"):
		return UncertainKindUncomparedPayload
	default:
		return UncertainKindChangedValue
	}
}

// plainUncertainReason maps any internal kind/reason onto the closed set of
// plain user sentences with a concrete next step.
func plainUncertainReason(normKind, rawKind, rawReason string) string {
	_ = rawKind
	_ = rawReason
	switch normKind {
	case UncertainKindDateChoice:
		return UncertainReasonDateChoice
	case UncertainKindMarkedFieldDiff:
		return UncertainReasonMarkedLongText
	case UncertainKindUncomparedPayload:
		return UncertainReasonUncomparedPayload
	default:
		return UncertainReasonChangingValue
	}
}

// sanitizeUncertainFieldPath scrubs sensitive or user-data map-key segments
// (such as emails "jane.doe@acme.com", phone numbers "+1-555-019-2834", long
// numbers, UUIDs, or redacted values) in a dotted/slash field path to "<key>".
func sanitizeUncertainFieldPath(protocol, rawField string, baseRedactor func(string) bool, extraRedactors []func(string) bool) string {
	s := strings.TrimSpace(rawField)
	if s == "" {
		return ""
	}
	if (baseRedactor != nil && baseRedactor(s)) || anyRedactorMatches(s, extraRedactors) {
		return uncertainKeyPlaceholder
	}
	// Allow spaced person-name map-key scrubbing on all non-SQL fields (including
	// bare JSON keys like "Jane Doe" and top-level array paths "body[0].users.Jane Doe"),
	// while skipping it on raw SQL statements (mysql/postgres without a structured prefix).
	protoLow := strings.ToLower(strings.TrimSpace(protocol))
	isSQLProto := protoLow == "mysql" || protoLow == "postgres" || protoLow == "postgresql"
	allowSpacedKey := !isSQLProto || hasStructuredPathPrefix(s)
	s = sanitizeBracketedPathKeys(s, allowSpacedKey, baseRedactor, extraRedactors)

	// Split by '/' first (URL paths), then by '.' (object paths).
	slashParts := strings.Split(s, "/")
	for si, sp := range slashParts {
		if sp == "" {
			continue
		}
		slashParts[si] = sanitizeDottedSegments(sp, allowSpacedKey, baseRedactor, extraRedactors)
	}
	out := strings.Join(slashParts, "/")
	out = mismatch.ScrubSecretsInText(out)
	return truncateUncertainValue(cleanUncertainText(out), maxUncertainNoticeValueLen)
}

func hasStructuredPathPrefix(s string) bool {
	low := strings.ToLower(s)
	return strings.HasPrefix(low, "body.") || strings.HasPrefix(low, "query.") || strings.HasPrefix(low, "header.")
}

func sanitizeBracketedPathKeys(s string, allowSpacedKey bool, baseRedactor func(string) bool, extraRedactors []func(string) bool) string {
	if !strings.Contains(s, "[") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		open := strings.IndexByte(s[i:], '[')
		if open < 0 {
			b.WriteString(s[i:])
			break
		}
		b.WriteString(s[i : i+open])
		start := i + open + 1
		closeRel := strings.IndexByte(s[start:], ']')
		if closeRel < 0 {
			b.WriteString(s[i+open:])
			break
		}
		inner := s[start : start+closeRel]
		unquoted := strings.Trim(strings.TrimSpace(inner), `"'`)
		if unquoted != "" && !isShortNumericIndex(unquoted) && looksLikeUserDataPathSegment(unquoted, allowSpacedKey, baseRedactor, extraRedactors) {
			b.WriteString("[" + uncertainKeyPlaceholder + "]")
		} else {
			b.WriteString(s[i+open : start+closeRel+1])
		}
		i = start + closeRel + 1
	}
	return b.String()
}

func isShortNumericIndex(s string) bool {
	return len(s) > 0 && len(s) <= 5 && isUncertainAllDigits(s)
}

func sanitizeDottedSegments(sp string, allowSpacedKey bool, baseRedactor func(string) bool, extraRedactors []func(string) bool) string {
	segs := strings.Split(sp, ".")
	if len(segs) == 1 {
		if looksLikeUserDataPathSegment(segs[0], allowSpacedKey, baseRedactor, extraRedactors) {
			return uncertainKeyPlaceholder
		}
		return segs[0]
	}

	out := make([]string, 0, len(segs))
	for i := 0; i < len(segs); i++ {
		seg := segs[i]
		// Detect email keys that span multiple dot-separated segments, e.g.
		// body.recipients.jane.doe@acme.com.ref or jane@mail.acme.com.ref
		// -> body.recipients.<key>.ref.
		if isEmailSegment(seg) {
			// Absorb preceding local-part segment if present (e.g. "jane" before "doe@acme")
			// when it is not a structural container name.
			if len(out) >= 2 && isLikelyEmailLocalPartPrefix(out[len(out)-1]) {
				out = out[:len(out)-1]
			}
			// Absorb trailing domain/subdomain + TLD labels up to the last
			// domain-suffix label within the next 4 labels (e.g. "acme.com", "co.uk").
			endIdx := i
			limit := i + 4
			if limit >= len(segs) {
				limit = len(segs) - 1
			}
			for j := i + 1; j <= limit; j++ {
				if !isEmailDomainLabel(segs[j]) {
					break
				}
				if isEmailDomainSuffixLabel(segs[j]) {
					endIdx = j
				}
			}
			i = endIdx
			out = append(out, uncertainKeyPlaceholder)
			continue
		}
		// Detect IPv4 map keys split across 4 dot-separated numeric octets
		// (e.g. body.clients.192.168.1.5.ref -> body.clients.<key>.ref).
		if i+3 < len(segs) && isIPv4Octet(segs[i]) && isIPv4Octet(segs[i+1]) && isIPv4Octet(segs[i+2]) && isIPv4Octet(segs[i+3]) {
			i += 3
			out = append(out, uncertainKeyPlaceholder)
			continue
		}
		// Detect dot-separated phone numbers split across 3-4 numeric segments
		// totaling >= 10 digits (e.g. body.phones.555.019.2834.ref -> body.phones.<key>.ref).
		if endIdx, ok := matchDotSeparatedPhone(segs, i); ok {
			i = endIdx
			out = append(out, uncertainKeyPlaceholder)
			continue
		}
		if looksLikeUserDataPathSegment(seg, allowSpacedKey, baseRedactor, extraRedactors) {
			out = append(out, uncertainKeyPlaceholder)
			continue
		}
		out = append(out, seg)
	}
	return strings.Join(out, ".")
}

func isEmailDomainLabel(seg string) bool {
	if seg == "" || len(seg) > 63 {
		return false
	}
	for _, r := range seg {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' {
			return false
		}
	}
	return true
}

func isIPv4Octet(seg string) bool {
	if len(seg) == 0 || len(seg) > 3 || !isUncertainAllDigits(seg) {
		return false
	}
	v := 0
	for i := 0; i < len(seg); i++ {
		v = v*10 + int(seg[i]-'0')
	}
	return v <= 255
}

func matchDotSeparatedPhone(segs []string, start int) (int, bool) {
	digits := 0
	end := start
	for j := start; j < len(segs) && j < start+4; j++ {
		s := segs[j]
		if j == start && strings.HasPrefix(s, "+") {
			s = s[1:]
		}
		if len(s) == 0 || len(s) > 4 || !isUncertainAllDigits(s) {
			break
		}
		digits += len(s)
		end = j
		if end-start >= 2 && digits >= 10 {
			return end, true
		}
	}
	return start, false
}

func isEmailSegment(s string) bool {
	at := strings.IndexByte(s, '@')
	if at <= 0 || at >= len(s)-1 {
		return false
	}
	// Reject SQL assignments like "SET @rank := ?" where '@' is preceded by whitespace.
	return !unicode.IsSpace(rune(s[at-1])) && !unicode.IsSpace(rune(s[at+1]))
}

func isLikelyEmailLocalPartPrefix(seg string) bool {
	low := strings.ToLower(strings.TrimSpace(seg))
	if low == "" || low == uncertainKeyPlaceholder || strings.ContainsAny(low, "[]()") {
		return false
	}
	switch low {
	case "body", "query", "header", "headers", "path", "url", "param", "params",
		"data", "meta", "metadata", "recipients", "recipient", "users", "user",
		"accounts", "account", "contacts", "contact", "members", "member",
		"emails", "email", "to", "from", "cc", "bcc", "items", "entries", "map", "by_email":
		return false
	}
	// A plain single-token identifier (letters/digits/_/-) right before local@domain.
	for _, r := range low {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-' && r != '+' {
			return false
		}
	}
	return true
}

func isEmailDomainSuffixLabel(seg string) bool {
	low := strings.ToLower(strings.TrimSpace(seg))
	switch low {
	case "com", "net", "org", "io", "co", "edu", "gov", "ai", "dev", "app",
		"uk", "de", "in", "fr", "ca", "au", "jp", "cn", "me", "info", "biz",
		"xyz", "us", "eu", "gg", "tv", "cc", "cloud", "tech", "online", "local", "internal", "test", "example":
		return true
	}
	return false
}

func looksLikeUserDataPathSegment(seg string, allowSpacedKey bool, baseRedactor func(string) bool, extraRedactors []func(string) bool) bool {
	s := strings.TrimSpace(seg)
	if s == "" || s == uncertainKeyPlaceholder {
		return false
	}
	if (baseRedactor != nil && baseRedactor(s)) || anyRedactorMatches(s, extraRedactors) {
		return true
	}
	// Email address in a single segment (local@domain; ignore SQL user variables like "@rank").
	if isEmailSegment(s) {
		return true
	}
	// Long pure number (>= 6 digits: account IDs, phone numbers, SSNs, order numbers, OTPs).
	if len(s) >= 6 && isUncertainAllDigits(s) {
		return true
	}
	// Phone-number-shaped segment (only digits and phone separators + - ( ) space, >= 7 digits).
	digits := 0
	onlyPhoneChars := true
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			digits++
		case r == '+' || r == '-' || r == '(' || r == ')' || r == ' ' || r == '.':
		default:
			onlyPhoneChars = false
		}
	}
	if onlyPhoneChars && digits >= 7 {
		return true
	}
	// UUID or long hex token (>= 8 hex chars with at least one digit).
	if looksLikeHexOrUUID(s) {
		return true
	}
	// Spaced person-name or multi-word user map key (e.g. "body.users.Jane Doe.ref"),
	// skipped on raw SQL statements (mysql/postgres without a structured prefix)
	// so statements like "SELECT name FROM users" keep their query shape intact.
	if allowSpacedKey && strings.ContainsRune(s, ' ') {
		words := strings.Fields(s)
		if len(words) >= 2 {
			allLetters := true
			for _, w := range words {
				for _, r := range w {
					if !unicode.IsLetter(r) && r != '-' && r != '\'' {
						allLetters = false
						break
					}
				}
				if !allLetters {
					break
				}
			}
			if allLetters {
				return true
			}
		}
	}
	return false
}

func looksLikeHexOrUUID(s string) bool {
	hexChars := 0
	digits := 0
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			hexChars++
			digits++
		case (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F'):
			hexChars++
		case r == '-':
		default:
			return false
		}
	}
	return hexChars >= 8 && digits > 0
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

// parseSafeUncertainDateValue reports whether raw is strictly a plain calendar
// date, ISO-8601/SQL date-time, or delimited calendar period — never free-form
// text, an email, phone number, OTP, PIN, or secret — and returns its
// representative UTC timestamp for the 400-day proximity guard.
func parseSafeUncertainDateValue(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	n := len(s)
	if n < 7 || n > 64 {
		return time.Time{}, false
	}
	// Plain ISO date: YYYY-MM-DD
	if n == 10 && s[4] == '-' && s[7] == '-' {
		t, err := time.Parse("2006-01-02", s)
		return t.UTC(), err == nil
	}
	// Delimited calendar periods: YYYY-MM, YYYY-Qn, YYYY-Www
	if n == 7 && s[4] == '-' && isUncertainAllDigits(s[:4]) {
		if isUncertainAllDigits(s[5:]) {
			t, err := time.Parse("2006-01", s)
			if err != nil {
				return time.Time{}, false
			}
			return t.UTC().AddDate(0, 0, 14), true
		}
		if (s[5] == 'Q' || s[5] == 'q') && s[6] >= '1' && s[6] <= '4' {
			yr, err := time.Parse("2006", s[:4])
			if err != nil {
				return time.Time{}, false
			}
			q := int(s[6] - '1')
			return time.Date(yr.Year(), time.Month(q*3+2), 15, 0, 0, 0, 0, time.UTC), true
		}
	}
	if n == 8 && s[4] == '-' && (s[5] == 'W' || s[5] == 'w') && isUncertainAllDigits(s[:4]) && isUncertainAllDigits(s[6:]) {
		week := int(s[6]-'0')*10 + int(s[7]-'0')
		if week < 1 || week > 53 {
			return time.Time{}, false
		}
		yr, err := time.Parse("2006", s[:4])
		if err != nil {
			return time.Time{}, false
		}
		return time.Date(yr.Year(), time.January, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, (week-1)*7+3), true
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
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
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
// additional value redactors and records it on db when db implements
// UncertainAnswerRecorder.
func RecordUncertainAnswerWithRedactors(db MockMemDb, notice models.UncertainAnswerNotice, extraRedactors ...func(string) bool) {
	RecordUncertainAnswerWithRefTimes(db, notice, nil, extraRedactors...)
}

// RecordUncertainAnswerWithRefTimes sanitizes notice using recording reference
// times (for the 400-day date proximity check) and caller-supplied value
// redactors, then records it on db when db implements UncertainAnswerRecorder.
func RecordUncertainAnswerWithRefTimes(db MockMemDb, notice models.UncertainAnswerNotice, refTimes []time.Time, extraRedactors ...func(string) bool) {
	if db == nil {
		return
	}
	clean := SanitizeUncertainAnswerNoticeAt(notice, refTimes, extraRedactors...)
	if clean.Field == "" && clean.Reason == "" && clean.Kind == "" && clean.Recorded == "" && clean.Live == "" {
		return
	}
	if recRef, ok := db.(UncertainAnswerRecorderWithRefTimes); ok {
		recRef.RecordUncertainAnswerWithRefTimes(clean, refTimes)
		return
	}
	if rec, ok := db.(UncertainAnswerRecorder); ok {
		rec.RecordUncertainAnswer(clean)
	}
}

// ShouldEmitMarkedFieldDiffNotice reports whether a served call with a
// differing user-noise-marked field must emit a report notice (shared across
// all protocols):
//   - true ONLY when either recordedVal or liveVal contains at least 5 words
//     (e.g. a long prompt or text body that differed despite being marked);
//   - false (quiet) for short marked values (such as per-run IDs, tokens, or
//     timestamps), where a mark is the user's explicit choice.
func ShouldEmitMarkedFieldDiffNotice(markedCount, totalMarkedOfKind int, recordedVal, liveVal string) (emit bool, reason string) {
	_, _ = markedCount, totalMarkedOfKind
	if hasAtLeastNWords(recordedVal, markedFieldLongTextWordThreshold) ||
		hasAtLeastNWords(liveVal, markedFieldLongTextWordThreshold) {
		return true, UncertainReasonMarkedLongText
	}
	return false, ""
}

// RecordMarkedFieldDiffNotice is the single shared helper across all protocols
// for emitting ONE grouped uncertain-answer notice when a call is served on a
// differing noise-marked field (field name only; non-date values are never
// stored). Returns true when a notice was recorded.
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
