package dynamicval

import (
	"hash/fnv"
	"strings"
)

// SafeDifferentKeyClass identifies the closed positive-list value class under
// which SafeDifferentBucketKey proves that any two distinct keys under the
// same field name and class always receive VerdictDifferent from
// MatchFieldValueVerdict.
type SafeDifferentKeyClass uint8

const (
	// SafeDifferentClassNone indicates that the value or field name is not
	// guaranteed to produce VerdictDifferent against other values; callers
	// MUST treat the position as unsafe (never refuse on hash miss).
	SafeDifferentClassNone SafeDifferentKeyClass = iota

	// SafeDifferentClassNumber covers bounded plain numeric literals (<= 9
	// integer digits, non-calendar, non-epoch, non-measured, non-code/nonce,
	// non-PID/port/countdown/timezone) under a non-empty safe field name.
	SafeDifferentClassNumber

	// SafeDifferentClassWord covers strict plain words and short alpha phrases
	// (< 5 words, no digits, no weekday/month tokens, no host/timezone/token
	// field names, no hex/opaque/base64 lookalikes).
	SafeDifferentClassWord

	// SafeDifferentClassEmail covers strict plain-letter email addresses (zero
	// digits, no weekday/month alpha runs, non-token/credential field names).
	SafeDifferentClassEmail

	// SafeDifferentClassIBAN covers valid ISO 13616 IBAN strings without
	// embedded compact calendar dates.
	SafeDifferentClassIBAN
)

// SafeDifferentKeyOptions controls optional canonicalization in
// SafeDifferentBucketKeyWithOptions.
type SafeDifferentKeyOptions struct {
	// CaseInsensitive folds ASCII/Unicode case for word, email, and IBAN keys
	// so case variants share one bucket (widening candidates, never narrowing).
	CaseInsensitive bool

	// JSONRPCRootID marks the top-level "id" field of a JSON-RPC object, where
	// MatchFieldValueVerdict treats 1..19 digit numbers as VerdictUnclear.
	JSONRPCRootID bool
}

// SafeDifferentKey is the canonical positive-list bucket key returned by
// SafeDifferentBucketKey.
type SafeDifferentKey struct {
	Class SafeDifferentKeyClass
	Key   uint64
}

// GuaranteedDifferent reports whether k and other are guaranteed by the shared
// dynamicval judge to return VerdictDifferent (same valid class with distinct
// canonical keys, or either side is a valid IBAN with distinct keys).
func (k SafeDifferentKey) GuaranteedDifferent(other SafeDifferentKey) bool {
	if k.Class == SafeDifferentClassNone || other.Class == SafeDifferentClassNone {
		return false
	}
	if k.Key == other.Key && k.Class == other.Class {
		return false
	}
	if k.Class == other.Class {
		return true
	}
	return k.Class == SafeDifferentClassIBAN || other.Class == SafeDifferentClassIBAN
}

// IsSafeNumericFieldName reports whether fieldName is safe for plain-number
// inequality refusal by MatchFieldValueVerdict (i.e. non-empty and none of
// dynamicval's numeric-exception field rules can fire on it).
func IsSafeNumericFieldName(fieldName string) bool {
	if strings.TrimSpace(fieldName) == "" {
		return false
	}
	if isUnsafeGeneralFieldName(fieldName) {
		return false
	}
	if isTimeFieldName(fieldName) ||
		isTimeOrDateWordFieldName(fieldName) ||
		fieldNameHasClockUnitWord(fieldName, "hour", "hours") ||
		fieldNameHasClockUnitWord(fieldName, "minute", "minutes") ||
		isMinuteBucketFieldName(fieldName) {
		return false
	}
	// Check both integer and fractional probes so fields like bare "time" or
	// "DurationSeconds" (which become measured when either side has a decimal
	// or exponent) are always excluded regardless of the individual value.
	if isMeasuredNumberFieldName(fieldName, "1", "2") ||
		isMeasuredNumberFieldName(fieldName, "1.5", "2.5") {
		return false
	}
	if isProcessIDFieldName(fieldName) ||
		isClientPortFieldName(fieldName) ||
		isNumericCodeFieldName(fieldName) ||
		isNumericNonceFieldName(fieldName) ||
		isCountdownSecondsFieldName(fieldName) ||
		isTimezoneFieldName(fieldName) ||
		bareCalendarUnitFromFieldName(fieldName) != bareCalendarUnitNone ||
		clockRelativeDaysSign(fieldName) != 0 {
		return false
	}
	return true
}

func isUnsafeGeneralFieldName(fieldName string) bool {
	if fieldName == "" {
		return false
	}
	return IsCorrelationHeader(fieldName) ||
		IsCredentialHeader(fieldName) ||
		IsOpaqueTokenFieldName(fieldName) ||
		IsCredentialFieldName(fieldName) ||
		isCredentialScopeFieldName(fieldName) ||
		isThreadWorkerFieldName(fieldName) ||
		isHostIdentityFieldName(fieldName)
}

// SafeDifferentBucketKey computes a positive-list bucket key for (fieldName,
// value). It returns ok=false for every value or field name that the shared
// judge might accept as VerdictAppMinted or VerdictUnclear.
//
// Invariant (enforced by FuzzSafeDifferentBucketKey):
//
//	If k1, ok1 := SafeDifferentBucketKey(field, a) and
//	   k2, ok2 := SafeDifferentBucketKey(field, b) satisfy
//	   ok1 && ok2 && k1.GuaranteedDifferent(k2),
//	then MatchFieldValueVerdict(field, a, b, opts) == VerdictDifferent
//	for every clock (RecordedAt, Now, AppZone), IndexIncomplete (false/true),
//	ObservedChanging (false/true), and KnownSet (without inbound-pair,
//	credential-rotation, or JSON-RPC root-ID overrides).
func SafeDifferentBucketKey(fieldName, value string) (SafeDifferentKey, bool) {
	return SafeDifferentBucketKeyWithOptions(fieldName, value, SafeDifferentKeyOptions{})
}

// SafeDifferentBucketKeyWithOptions behaves like SafeDifferentBucketKey with
// explicit options (CaseInsensitive folding and JSONRPCRootID guard).
func SafeDifferentBucketKeyWithOptions(fieldName, value string, opts SafeDifferentKeyOptions) (SafeDifferentKey, bool) {
	if value == "" || len(value) > 128 {
		return SafeDifferentKey{}, false
	}
	// MatchFieldValueVerdict does not trim surrounding whitespace; leading or
	// trailing blanks break isPlainNumber/isStrictPlainWords/isValidIBAN.
	if value[0] <= ' ' || value[len(value)-1] <= ' ' || strings.TrimSpace(value) != value {
		return SafeDifferentKey{}, false
	}

	// 1. Valid ISO 13616 IBANs (Step 5 of matchValueVerdictDepth): always
	// VerdictDifferent against any distinct value (unless embedded compact
	// dates could trigger Step 1c template matching).
	if isValidIBAN(value) && !hasEmbeddedCompactDateDigits(value) && !isUnsafeGeneralFieldName(fieldName) {
		norm := value
		if opts.CaseInsensitive {
			norm = strings.ToLower(norm)
		}
		return SafeDifferentKey{
			Class: SafeDifferentClassIBAN,
			Key:   fnv64SafeKey('I', norm),
		}, true
	}

	// 2. Plain numbers (Step 7 of matchValueVerdictDepth): require a known
	// safe non-empty field name, bounded length (<= 9 integer digits), and no
	// calendar-period / compact-date / epoch / JSON-RPC ambiguity.
	if isPlainNumber(value) {
		if opts.JSONRPCRootID || !IsSafeNumericFieldName(fieldName) {
			return SafeDifferentKey{}, false
		}
		if !isSafePlainNumberValue(fieldName, value) {
			return SafeDifferentKey{}, false
		}
		norm, ok := canonicalSafeNumericText(value)
		if !ok {
			return SafeDifferentKey{}, false
		}
		return SafeDifferentKey{
			Class: SafeDifferentClassNumber,
			Key:   fnv64SafeKey('#', norm),
		}, true
	}

	if isUnsafeGeneralFieldName(fieldName) || isTimezoneFieldName(fieldName) {
		return SafeDifferentKey{}, false
	}

	// 3. Strict plain-word emails (Step 8: isStrictPlainWordEmailPair).
	if strings.IndexByte(value, '@') >= 0 {
		if !isStrictPlainWordEmailSingle(value) || hasClockWeekdayOrMonthAlphaRun(value) {
			return SafeDifferentKey{}, false
		}
		norm := value
		if opts.CaseInsensitive {
			norm = strings.ToLower(norm)
		}
		return SafeDifferentKey{
			Class: SafeDifferentClassEmail,
			Key:   fnv64SafeKey('E', norm),
		}, true
	}

	// 4. Strict plain words / short alpha phrases (Step 8: isStrictPlainWords).
	if isSafePlainWordValue(value) {
		norm := value
		if opts.CaseInsensitive {
			norm = strings.ToLower(norm)
		}
		return SafeDifferentKey{
			Class: SafeDifferentClassWord,
			Key:   fnv64SafeKey('W', norm),
		}, true
	}

	// Positive-list default: everything else is unknown -> ok=false.
	return SafeDifferentKey{}, false
}

// IsDateOrEpochLikePlainNumber reports whether (fieldName, value) is a plain
// numeric literal on a safe numeric field that SafeDifferentBucketKeyWithOptions
// rejected solely because it looks like a calendar date (8-digit YYYYMMDD),
// calendar period/year (6-digit YYYYMM/YYYYWW or 4-digit year on a calendar-
// eligible field), or >=10-digit epoch / compact-datetime / long numeric ID
// (such as 10-digit US phone numbers starting with 201..220).
//
// shortNumeric is true when the integer part has <= 9 digits (4-digit year,
// 6-digit YYYYMM/YYYYWW, 8-digit YYYYMMDD): a safe numeric column keeps its
// SafeDifferentClassNumber refusal for non-date live numbers and skips refusal
// only when the live value is also date-like. When shortNumeric is false
// (>= 10 integer digits), callers retain hashes under posUnsafe +
// posUnclearRefusable instead of dropping the column.
func IsDateOrEpochLikePlainNumber(fieldName, value string, opts SafeDifferentKeyOptions) (dateLike bool, shortNumeric bool) {
	if value == "" || len(value) > 128 {
		return false, false
	}
	if value[0] <= ' ' || value[len(value)-1] <= ' ' || strings.TrimSpace(value) != value {
		return false, false
	}
	if opts.JSONRPCRootID || !isPlainNumber(value) || !IsSafeNumericFieldName(fieldName) {
		return false, false
	}
	if isSafePlainNumberValue(fieldName, value) {
		return false, false
	}
	if _, ok := canonicalSafeNumericText(value); !ok {
		return false, false
	}
	u := value
	if u[0] == '+' || u[0] == '-' {
		u = u[1:]
	}
	if dotIdx := strings.IndexByte(u, '.'); dotIdx >= 0 {
		intPart := u[:dotIdx]
		return true, len(intPart) > 0 && len(intPart) <= 9
	}
	return true, len(u) <= 9
}

func isSafePlainNumberValue(fieldName, value string) bool {
	u := value
	if u[0] == '+' || u[0] == '-' {
		u = u[1:]
	}
	if u == "" {
		return false
	}
	dotIdx := strings.IndexByte(u, '.')
	if dotIdx < 0 {
		// Reject >= 10 digits: rules out 10-digit YYYYMMDDHH, Liquibase
		// DEPLOYMENT_ID, 10/13/16/19-digit Unix epochs, 11..14-digit compact
		// date-hour-minute and date-prefixed counters, and 15+ digit IDs.
		if len(u) >= 10 {
			return false
		}
		// Reject 8-digit compact calendar dates (YYYYMMDD).
		if len(u) == 8 {
			if _, ok := parseCompactCalendarDate(u); ok {
				return false
			}
		}
		// Reject 6-digit YYYYMM / YYYYWW and 4-digit calendar years unless
		// fieldName is explicitly non-calendar.
		if !isNonCalendarFieldName(fieldName) {
			if len(u) == 6 {
				if _, _, ok := parseCompactYearMonth(u); ok {
					return false
				}
				if _, _, ok := parseCompactYearWeek(u); ok {
					return false
				}
			}
			if len(u) == 4 {
				if _, ok := parseCalendarYear(u); ok {
					return false
				}
			}
		}
		return true
	}
	// Decimal number: reject >= 10 integer digits (fractional Unix epochs)
	// and overly long decimals.
	intPart := u[:dotIdx]
	fracPart := u[dotIdx+1:]
	if len(intPart) >= 10 || len(u) > 16 {
		return false
	}
	// Also guard bare ".5" or "5." forms if ambiguous; require digits on both
	// sides of the decimal point or simple leading-zero decimal.
	if len(intPart) == 0 || len(fracPart) == 0 {
		return false
	}
	return true
}

func isSafePlainWordValue(value string) bool {
	if !isStrictPlainWords(value) {
		return false
	}
	// Never allow sort/filter/comparison punctuation (Step 7c) or multi-word
	// free-text length (Step 3d triggers at >= 5 words).
	if strings.ContainsAny(value, ",|:<>=") {
		return false
	}
	if strings.ContainsRune(value, ' ') {
		if len(strings.Fields(value)) >= 5 {
			return false
		}
	}
	// Reject English weekday and month names anywhere in the word/phrase
	// (Steps 1d and 7b).
	if hasClockWeekdayOrMonthAlphaRun(value) {
		return false
	}
	// Guard against ObservedChanging=true in MatchIDOrToken:
	// - 16..32 pure-hex alpha-only strings (e.g. "abcdefabcdefabcd") can match
	//   KindHexID;
	// - >= 15-char mixed-case or high-entropy alpha strings can match Base64
	//   or NanoID (Step 8/9 of MatchIDOrToken).
	if len(value) >= 15 {
		if isHexToken(value, 15, 128) {
			return false
		}
		if isNamedRandomOpaqueToken(value) || IsHighEntropyOpaqueToken(value) || IsBase64Token(value) {
			return false
		}
		if hasMixedCaseBeyondTitle(value) && !isWordPhrase(value) {
			return false
		}
	}
	return true
}

func hasMixedCaseBeyondTitle(s string) bool {
	hasUpper, hasLower := false, false
	upperAfterFirst := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			hasUpper = true
			if i > 0 {
				upperAfterFirst = true
			}
		} else if c >= 'a' && c <= 'z' {
			hasLower = true
		}
	}
	return hasUpper && hasLower && upperAfterFirst
}

func isStrictPlainWordEmailSingle(s string) bool {
	if len(s) > 128 || strings.ContainsAny(s, " \t\r\n") || strings.Count(s, "@") != 1 {
		return false
	}
	local, domain, ok := strings.Cut(s, "@")
	if !ok || local == "" || !strings.ContainsRune(domain, '.') {
		return false
	}
	localParts := strings.FieldsFunc(local, func(r rune) bool { return r == '.' || r == '_' || r == '-' })
	if len(localParts) == 0 {
		return false
	}
	for _, p := range localParts {
		if !isPlainAlphaWord(p) {
			return false
		}
	}
	domParts := strings.Split(domain, ".")
	if len(domParts) < 2 {
		return false
	}
	for _, p := range domParts {
		if !isStrictPlainWords(p) {
			return false
		}
	}
	return true
}

func hasClockWeekdayOrMonthAlphaRun(s string) bool {
	n := len(s)
	i := 0
	for i < n {
		for i < n && !isASCIIAlpha(s[i]) {
			i++
		}
		if i >= n {
			break
		}
		start := i
		for i < n && isASCIIAlpha(s[i]) {
			i++
		}
		run := s[start:i]
		if len(run) >= 3 && len(run) <= 9 {
			if _, _, _, ok := parseEnglishWeekdayName(run); ok {
				return true
			}
			if _, _, _, ok := parseEnglishMonthName(run); ok {
				return true
			}
		}
	}
	return false
}

func hasEmbeddedCompactDateDigits(s string) bool {
	n := len(s)
	for i := 0; i+8 <= n; i++ {
		allDig := true
		for j := 0; j < 8; j++ {
			if s[i+j] < '0' || s[i+j] > '9' {
				allDig = false
				break
			}
		}
		if allDig {
			if _, ok := parseCompactCalendarDate(s[i : i+8]); ok {
				return true
			}
		}
	}
	return false
}

// IsWrappedOrBareStructuredID reports whether value is a bare structured
// dynamic ID (UUID, dashless UUID, ULID, KSUID, ObjectID, or 16..32-char hex
// ID) OR contains one wrapped in common key/path delimiters (such as
// "sess:<uuid>", "/orders/<uuid>", "order:<uuid>", "idem:<uuid>", "{<uuid>}",
// or "wrote-<uuid>").
func IsWrappedOrBareStructuredID(value string) bool {
	s := strings.TrimSpace(value)
	if len(s) < 16 || len(s) > MaxJWTLen {
		return false
	}
	if isBareStructuredDynamicID(s) {
		return true
	}
	// Check segments split by non-UUID delimiters (keeping '-' intact so dashed
	// UUIDs stay whole).
	start := 0
	for i := 0; i <= len(s); i++ {
		if i == len(s) || isStructuredWrapperDelim(s[i]) {
			seg := s[start:i]
			if len(seg) >= 16 {
				if isBareStructuredDynamicID(seg) || hasPrefixedOrSuffixedUUID(seg) {
					return true
				}
			}
			start = i + 1
		}
	}
	return false
}

// IsBareStructuredID reports whether value (after trimming surrounding blanks)
// is a bare structured dynamic ID (UUID, dashless UUID, ULID, KSUID, ObjectID,
// or 16..32-char hex ID) with no surrounding wrapper/prefix/path.
func IsBareStructuredID(value string) bool {
	s := strings.TrimSpace(value)
	if len(s) < 16 || len(s) > MaxJWTLen {
		return false
	}
	return isBareStructuredDynamicID(s)
}

func isBareStructuredDynamicID(s string) bool {
	return IsUUID(s) || IsUUIDNoDash(s) || IsULID(s) || IsKSUID(s) || IsObjectID(s) || IsHexID(s)
}

func isStructuredWrapperDelim(c byte) bool {
	switch c {
	case '/', ':', ';', ',', '|', '{', '}', '(', ')', '[', ']', '=', '?', '&', ' ', '\t', '\r', '\n', '\'', '"', '#':
		return true
	}
	return false
}

// hasPrefixedOrSuffixedUUID detects a 36-char dashed UUID or 24/26/27/32-char
// structured ID attached via '_' or '-' (e.g. "wrote-<uuid>", "item_<ulid>").
func hasPrefixedOrSuffixedUUID(seg string) bool {
	_, ok := stripPrefixedOrSuffixedStructuredID(seg)
	return ok
}

func stripPrefixedOrSuffixedStructuredID(seg string) (string, bool) {
	rest, _, _, _, ok := extractPrefixedOrSuffixedStructuredID(seg)
	if !ok {
		return seg, false
	}
	for rest != "" {
		if len(rest) >= 16 && isBareStructuredDynamicID(rest) {
			return "", true
		}
		next, _, _, _, more := extractPrefixedOrSuffixedStructuredID(rest)
		if !more {
			break
		}
		rest = next
	}
	return rest, true
}

func extractPrefixedOrSuffixedStructuredID(seg string) (rest, id string, idStart, idEnd int, ok bool) {
	n := len(seg)
	if n < 17 {
		return seg, "", 0, 0, false
	}
	for i := 0; i < n; i++ {
		if seg[i] != '_' && seg[i] != '-' {
			continue
		}
		tail := seg[i+1:]
		if len(tail) >= 16 && isBareStructuredDynamicID(tail) {
			return seg[:i], tail, i + 1, n, true
		}
		head := seg[:i]
		if len(head) >= 16 && isBareStructuredDynamicID(head) {
			return seg[i+1:], head, 0, i, true
		}
	}
	return seg, "", 0, 0, false
}

func isEmbeddedIDInnerDelim(c byte) bool {
	return c == '-' || c == '_' || c == '.'
}

// countEmbeddedStructuredIDsInSegment scans a wrapper-delimited segment and
// counts every bare structured dynamic ID separated by '-', '_', or '.'.
// Returns count >= 2 as soon as a second ID is seen.
func countEmbeddedStructuredIDsInSegment(seg string) (count, relStart, relEnd int) {
	n := len(seg)
	if n < 16 {
		return 0, 0, 0
	}
	if isBareStructuredDynamicID(seg) {
		return 1, 0, n
	}
	for pos := 0; pos < n; {
		if isEmbeddedIDInnerDelim(seg[pos]) {
			pos++
			continue
		}
		// Dashed UUID spans contain internal '-', so check 36-char UUID on
		// delimiter boundaries before splitting at the next internal delimiter.
		if pos+36 <= n && (pos+36 == n || isEmbeddedIDInnerDelim(seg[pos+36])) && IsUUID(seg[pos:pos+36]) {
			count++
			if count > 1 {
				return count, 0, 0
			}
			relStart, relEnd = pos, pos+36
			pos += 36
			continue
		}
		end := pos
		for end < n && !isEmbeddedIDInnerDelim(seg[end]) {
			end++
		}
		if end-pos >= 16 && isBareStructuredDynamicID(seg[pos:end]) {
			count++
			if count > 1 {
				return count, 0, 0
			}
			relStart, relEnd = pos, end
		}
		pos = end
	}
	return count, relStart, relEnd
}

// ExtractSingleEmbeddedStructuredID reports whether value (after trimming
// surrounding whitespace) wraps exactly ONE non-pod structured dynamic ID
// (UUID, dashless UUID, ULID, KSUID, ObjectID, or 16..32-char hex ID) inside
// a non-empty prefix and/or suffix (such as "own-<uuid>", "/orders/<uuid>/items",
// or "Bearer <uuid>"). Bare IDs, values with zero non-pod IDs, Kubernetes pod
// suffixes, and values containing two or more structured IDs return ok=false.
func ExtractSingleEmbeddedStructuredID(value string) (prefix, id, suffix string, ok bool) {
	s := strings.TrimSpace(value)
	if len(s) < 17 || len(s) > MaxJWTLen || isBareStructuredDynamicID(s) {
		return "", "", "", false
	}
	nonPodCount := 0
	idStart, idEnd := 0, 0
	i := 0
	for i < len(s) {
		if isStructuredWrapperDelim(s[i]) {
			i++
			continue
		}
		start := i
		for i < len(s) && !isStructuredWrapperDelim(s[i]) {
			i++
		}
		seg := s[start:i]
		cnt, relStart, relEnd := countEmbeddedStructuredIDsInSegment(seg)
		if cnt > 0 {
			nonPodCount += cnt
			if nonPodCount > 1 {
				return "", "", "", false
			}
			idStart, idEnd = start+relStart, start+relEnd
		}
	}
	if nonPodCount != 1 || (idStart == 0 && idEnd == len(s)) {
		return "", "", "", false
	}
	return s[:idStart], s[idStart:idEnd], s[idEnd:], true
}

// isK8sPodHashChar reports whether b belongs to Kubernetes' SafeEncodeString /
// DNS-1123 pod hash alphabet: bcdfghjklmnpqrstvwxz2456789 (lowercase
// alphanumerics excluding vowels and 0, 1, 3).
func isK8sPodHashChar(b byte) bool {
	switch b {
	case 'b', 'c', 'd', 'f', 'g', 'h', 'j', 'k', 'l', 'm', 'n', 'p', 'q', 'r', 's', 't', 'v', 'w', 'x', 'z',
		'2', '4', '5', '6', '7', '8', '9':
		return true
	default:
		return false
	}
}

func isK8sPodAlphabet(s string, requireLetterAndDigit bool) bool {
	if s == "" {
		return false
	}
	hasLetter := false
	hasDigit := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !isK8sPodHashChar(c) {
			return false
		}
		if c >= '0' && c <= '9' {
			hasDigit = true
		} else {
			hasLetter = true
		}
	}
	if requireLetterAndDigit {
		return hasLetter && hasDigit
	}
	return true
}

// stripK8sPodSuffix strips a trailing Kubernetes Deployment/ReplicaSet pod
// suffix "-HASH-SUFFIX" from seg ONLY for StripStructuredIDs (learned marks;
// never used by unmarked classifiers), where:
//   - HASH is 8..10 chars from bcdfghjklmnpqrstvwxz2456789 with at least one
//     letter AND at least one digit;
//   - SUFFIX is exact 5 chars from bcdfghjklmnpqrstvwxz2456789.
//
// Single "-SUFFIX" forms are intentionally never stripped so short customer or
// request codes (e.g. cust-24567, cust-xk4f7, req-99999) are never excused.
func stripK8sPodSuffix(seg string) (string, bool) {
	n := len(seg)
	if n < 16 || seg[0] == '-' || seg[n-6] != '-' {
		return seg, false
	}
	suffix := seg[n-5:]
	if !isK8sPodAlphabet(suffix, false) {
		return seg, false
	}
	prefixBeforeSuffix := seg[:n-6]
	dash := strings.LastIndexByte(prefixBeforeSuffix, '-')
	if dash <= 0 || prefixBeforeSuffix[dash-1] == '-' {
		return seg, false
	}
	hash := prefixBeforeSuffix[dash+1:]
	if len(hash) < 8 || len(hash) > 10 || !isK8sPodAlphabet(hash, true) {
		return seg, false
	}
	return prefixBeforeSuffix[:dash], true
}

// StripStructuredIDs removes pieces whose format proves a structured dynamic
// request ID (UUID, dashless UUID, ULID, KSUID, ObjectID, 16..32-char hex ID
// via the shared isBareStructuredDynamicID classifier, or a trailing
// Kubernetes Deployment pod suffix -HASH-SUFFIX for learned marks only) and
// returns the remaining text (rest) plus whether at least one piece was
// stripped. When value contains none, returns (value, false). When removing
// structured IDs leaves only delimiters/whitespace, returns ("", true).
func StripStructuredIDs(value string) (rest string, hadID bool) {
	rest, hadID, _ = StripStructuredIDsClassified(value)
	return rest, hadID
}

// StripStructuredIDsClassified behaves like StripStructuredIDs and also
// reports hadNonPodID=true when at least one non-pod structured ID (UUID,
// dashless UUID, ULID, KSUID, ObjectID, or 16..32-char hex ID) was stripped.
// When only a Kubernetes Deployment -HASH-SUFFIX pod suffix was stripped,
// hadID is true and hadNonPodID is false.
func StripStructuredIDsClassified(value string) (rest string, hadID bool, hadNonPodID bool) {
	s := strings.TrimSpace(value)
	if len(s) < 16 || len(s) > MaxJWTLen {
		return value, false, false
	}
	if isBareStructuredDynamicID(s) {
		return "", true, true
	}

	type tok struct {
		text       string
		isDelim    bool
		wasRemoved bool
	}
	var toks []tok
	i := 0
	for i < len(s) {
		if isStructuredWrapperDelim(s[i]) {
			start := i
			for i < len(s) && isStructuredWrapperDelim(s[i]) {
				i++
			}
			toks = append(toks, tok{text: s[start:i], isDelim: true})
			continue
		}
		start := i
		for i < len(s) && !isStructuredWrapperDelim(s[i]) {
			i++
		}
		seg := s[start:i]
		if len(seg) >= 16 && isBareStructuredDynamicID(seg) {
			hadID = true
			hadNonPodID = true
			toks = append(toks, tok{wasRemoved: true})
			continue
		}
		if len(seg) >= 17 {
			if stripped, ok := stripPrefixedOrSuffixedStructuredID(seg); ok {
				hadID = true
				hadNonPodID = true
				if stripped == "" {
					toks = append(toks, tok{wasRemoved: true})
				} else {
					toks = append(toks, tok{text: stripped})
				}
				continue
			}
		}
		if len(seg) >= 16 {
			if stripped, ok := stripK8sPodSuffix(seg); ok {
				hadID = true
				toks = append(toks, tok{text: stripped})
				continue
			}
		}
		toks = append(toks, tok{text: seg})
	}
	if !hadID {
		return value, false, false
	}

	// Find first and last surviving non-delimiter token.
	firstKeep, lastKeep := -1, -1
	for idx, tk := range toks {
		if !tk.isDelim && !tk.wasRemoved && tk.text != "" {
			if firstKeep < 0 {
				firstKeep = idx
			}
			lastKeep = idx
		}
	}
	if firstKeep < 0 {
		return "", true, hadNonPodID
	}

	// Preserve non-stripped outer delimiters (if no ID was removed before/after),
	// drop delimiters adjacent to edge-removed IDs, and keep internal delimiters
	// between surviving segments so "cart:<uuid>:cust-a" stays distinct from
	// "cart:cust-a:<uuid>" and "cart:<uuid>:cust-b".
	startIdx := 0
	for idx := 0; idx < firstKeep; idx++ {
		if toks[idx].wasRemoved {
			startIdx = firstKeep
			break
		}
	}
	endIdx := len(toks) - 1
	for idx := len(toks) - 1; idx > lastKeep; idx-- {
		if toks[idx].wasRemoved {
			endIdx = lastKeep
			break
		}
	}

	var b strings.Builder
	b.Grow(len(s))
	for idx := startIdx; idx <= endIdx; idx++ {
		if toks[idx].wasRemoved {
			continue
		}
		b.WriteString(toks[idx].text)
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		return "", true, hadNonPodID
	}
	return out, true, hadNonPodID
}

func canonicalSafeNumericText(s string) (string, bool) {
	if len(s) == 0 {
		return "", false
	}
	i := 0
	neg := false
	if s[i] == '+' || s[i] == '-' {
		neg = s[i] == '-'
		i++
		if i == len(s) {
			return "", false
		}
	}
	intStart := i
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	intEnd := i
	fracStart, fracEnd := i, i
	if i < len(s) && s[i] == '.' {
		i++
		fracStart = i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		fracEnd = i
	}
	if i != len(s) || (intStart == intEnd && fracStart == fracEnd) {
		return "", false
	}
	intPart := s[intStart:intEnd]
	fracPart := s[fracStart:fracEnd]
	// Strip leading zeros on integer part and trailing zeros on fractional part.
	for len(intPart) > 0 && intPart[0] == '0' {
		intPart = intPart[1:]
	}
	for len(fracPart) > 0 && fracPart[len(fracPart)-1] == '0' {
		fracPart = fracPart[:len(fracPart)-1]
	}
	if len(intPart) == 0 && len(fracPart) == 0 {
		return "0", true
	}
	var b strings.Builder
	b.Grow(len(intPart) + len(fracPart) + 3)
	if neg {
		b.WriteByte('-')
	}
	if len(intPart) == 0 {
		b.WriteByte('0')
	} else {
		b.WriteString(intPart)
	}
	if len(fracPart) > 0 {
		b.WriteByte('.')
		b.WriteString(fracPart)
	}
	return b.String(), true
}

func fnv64SafeKey(domain byte, s string) uint64 {
	h := fnv.New64a()
	var d [2]byte
	d[0] = domain
	d[1] = ':'
	_, _ = h.Write(d[:])
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}

// IsAppMintedOrRuntimeBucketValue reports whether (fieldName, value) is an
// AppMinted, clock, or runtime-measured value (JWT, structured ID, opaque
// token, process ID, client port, TTL/countdown, OTP/nonce, measured runtime
// metric, clock/hour/minute/timezone/thread field, 14-digit compact datetime,
// 12-digit compact datetime on a time/date field, or fractional Unix epoch).
// Even explicit AllowUnclearRefusal views MUST keep these values unsafe so
// RefuseUnclear refuses only VerdictUnclear and never VerdictAppMinted.
func IsAppMintedOrRuntimeBucketValue(fieldName, value string) bool {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return false
	}
	if IsCorrelationHeader(fieldName) ||
		IsCredentialHeader(fieldName) ||
		IsOpaqueTokenFieldName(fieldName) ||
		IsCredentialFieldName(fieldName) ||
		isCredentialScopeFieldName(fieldName) ||
		isThreadWorkerFieldName(fieldName) ||
		isTimezoneFieldName(fieldName) {
		return true
	}
	if IsJWT(trimmed) || IsHighEntropyOpaqueToken(trimmed) || IsWrappedOrBareStructuredID(trimmed) {
		return true
	}
	if isCompactDateTimeDigits(fieldName, trimmed) || isFractionalEpochDigits(trimmed) {
		return true
	}
	if isPlainNumber(trimmed) {
		if isProcessIDFieldName(fieldName) ||
			isClientPortFieldName(fieldName) ||
			isCountdownSecondsFieldName(fieldName) ||
			isNumericCodeFieldName(fieldName) ||
			isNumericNonceFieldName(fieldName) ||
			isTimeFieldName(fieldName) ||
			isMinuteBucketFieldName(fieldName) ||
			fieldNameHasClockUnitWord(fieldName, "hour", "hours") ||
			fieldNameHasClockUnitWord(fieldName, "minute", "minutes") ||
			clockRelativeDaysSign(fieldName) != 0 ||
			isMeasuredNumberFieldName(fieldName, trimmed, trimmed) {
			return true
		}
	}
	return false
}

func isCompactDateTimeDigits(fieldName, s string) bool {
	if !isAllDigits(s) {
		return false
	}
	switch len(s) {
	case 14:
		// YYYYMMDDHHMMSS compact timestamp.
		if _, ok := parseCompactCalendarDate(s[:8]); !ok {
			return false
		}
		if _, ok := parseTwoDigits(s[8], s[9], 23); !ok {
			return false
		}
		if _, ok := parseTwoDigits(s[10], s[11], 59); !ok {
			return false
		}
		_, ok := parseTwoDigits(s[12], s[13], 59)
		return ok
	case 12:
		// YYYYMMDDHHMM on explicit time/date fields (leave batch/lot numbers
		// such as batch_no="202612270001" refusable when AllowUnclearRefusal is on).
		if !isTimeFieldName(fieldName) && !isTimeOrDateWordFieldName(fieldName) {
			return false
		}
		_, _, _, _, _, ok := parseCompactDateHourMinute(s)
		return ok
	default:
		return false
	}
}

func isFractionalEpochDigits(s string) bool {
	dot := strings.IndexByte(s, '.')
	if dot != 10 && dot != 13 {
		return false
	}
	intPart := s[:dot]
	fracPart := s[dot+1:]
	if len(fracPart) == 0 || !isAllDigits(intPart) || !isAllDigits(fracPart) {
		return false
	}
	return true
}
