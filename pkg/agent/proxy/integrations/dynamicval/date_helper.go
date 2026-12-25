package dynamicval

import (
	"encoding/binary"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// pgEpochUnixSec is 2000-01-01 00:00:00 UTC in Unix seconds.
	pgEpochUnixSec int64 = 946684800

	// maxBSONDateLen caps BSON extended JSON $date strings so malformed large
	// blobs fail in O(1) without scanning.
	maxBSONDateLen = 128

	// maxDateKeyLen caps text-key scanning in DiffersOnlyInDates and
	// SelectDateCandidate.
	maxDateKeyLen = 512

	// maxMovingTimeDays caps whole-day distance in EvaluateMovingTime.
	maxMovingTimeDays int64 = 400

	// DefaultSecondRoundDateMemoryCap caps total remembered entries in a
	// SecondRoundDateMemory so memory stays strictly bounded per test set.
	DefaultSecondRoundDateMemoryCap = 4096

	// PostgreSQL OIDs for timestamp without time zone and timestamp with time zone.
	pgOIDTimestamp   uint32 = 1114
	pgOIDTimestamptz uint32 = 1184
)

// DateValueType identifies the protocol-supplied type of a value when parsing
// or comparing dates and timestamps. Untyped bare numbers (such as 8-byte
// Postgres bigint IDs or 10-digit order numbers) are NEVER guessed as dates
// unless the caller supplies an explicit date/epoch type or a time-named field.
// Zone-less types (MySQL DATETIME, PostgreSQL timestamp without time zone)
// never compare equal or confirmed against zoned values.
type DateValueType uint8

const (
	// DateTypeUntyped accepts only unambiguous date/datetime text spellings
	// (ISO-8601/SQL timestamps, plain delimited dates, BSON $date, explicit
	// pgbin:/pgts: prefixes, RFC1123/AmzDate). Bare numbers are rejected unless
	// a time-named FieldName is supplied.
	DateTypeUntyped DateValueType = iota
	// DateTypeTimeNamed indicates the value belongs to a time/date-named field,
	// allowing Unix epoch numbers (10/13/16 digits) and compact YYYYMMDD dates.
	DateTypeTimeNamed
	// DateTypeEpochSeconds indicates a typed Unix epoch in seconds (zoned UTC).
	DateTypeEpochSeconds
	// DateTypeEpochMillis indicates a typed Unix epoch in milliseconds (zoned UTC).
	DateTypeEpochMillis
	// DateTypeEpochMicros indicates a typed Unix epoch in microseconds (zoned UTC).
	DateTypeEpochMicros
	// DateTypePGBinaryTimestamp indicates PostgreSQL OID 1114 (timestamp
	// without time zone): zone-less.
	DateTypePGBinaryTimestamp
	// DateTypePGBinaryTimestamptz indicates PostgreSQL OID 1184 (timestamp
	// with time zone): zoned UTC.
	DateTypePGBinaryTimestamptz
	// DateTypeMySQLDatetime indicates MySQL DATETIME: zone-less.
	DateTypeMySQLDatetime
	// DateTypeMySQLTimestamp indicates MySQL TIMESTAMP: zoned UTC.
	DateTypeMySQLTimestamp
	// DateTypeBSONDate indicates a MongoDB BSON Date / extended JSON $date: zoned UTC.
	DateTypeBSONDate
	// DateTypeDateOnly indicates a plain calendar date without time-of-day.
	DateTypeDateOnly
)

// IsTimeNamedField reports whether fieldName clearly names a date, time, or
// clock field (allowing Unix epoch numbers and compact YYYYMMDD dates). Fields
// naming IDs, order numbers, amounts, counts, or unnamed fields return false.
func IsTimeNamedField(fieldName string) bool {
	if fieldName == "" {
		return false
	}
	// Strip outer container prefixes like "query.", "body.", "header.".
	leaf := fieldName
	if idx := strings.LastIndexByte(leaf, '.'); idx >= 0 {
		leaf = leaf[idx+1:]
	}
	if leaf == "" {
		return false
	}
	words := splitDateFieldWords(leaf)
	if len(words) == 0 {
		return false
	}
	// Check explicit non-date/ID endings first unless overridden by explicit
	// date/time suffix (e.g. "order_date" is a date; "order_id" is not).
	last := words[len(words)-1]
	if isExplicitDateTimeWord(last) {
		return true
	}
	for _, w := range words {
		switch w {
		case "id", "ids", "order", "orders", "amount", "price", "total", "cost",
			"fee", "balance", "count", "qty", "quantity", "port", "pid",
			"code", "num", "number", "seq", "sequence", "index", "offset",
			"limit", "size", "len", "length", "version", "ver", "hash",
			"checksum", "nonce", "token", "phone", "zip", "postal", "ssn",
			"sku", "ref", "reference", "item", "account", "user", "customer":
			return false
		}
	}
	for _, w := range words {
		if isExplicitDateTimeWord(w) {
			return true
		}
	}
	// Accept common single-word or range-qualifier clock params (e.g.
	// created[gte], since, until, exp, iat, nbf). Deliberately exclude generic
	// words like "from", "to", "start", "end" so 10-digit phone numbers on
	// "from"/"to" are never treated as Unix epochs; "start_time"/"from_date"
	// still match via isExplicitDateTimeWord above.
	first := words[0]
	switch first {
	case "created", "updated", "modified", "deleted", "expires", "expired",
		"issued", "occurred", "recorded", "sent", "received", "started", "ended",
		"since", "until", "after", "before",
		"exp", "iat", "nbf", "clock", "now", "when", "today", "yesterday", "tomorrow":
		return true
	}
	return false
}

// IsRecentTimeRangeEpochPair reports whether fieldName is a generic range-bound
// parameter ("from", "to", "start", "end") carrying 10- or 13-digit Unix epochs
// within MaxRelativeTimeOffset (400 days) of recAt and now. This supports
// metrics/range APIs (e.g. Datadog from/to ms epochs, Prometheus start/end)
// without mistaking 10-digit phone numbers on from/to for timestamps.
func IsRecentTimeRangeEpochPair(fieldName, recVal, liveVal string, recAt, now time.Time) bool {
	if !isGenericTimeRangeFieldName(fieldName) || recAt.IsZero() {
		return false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	rt, rok := parseRecentRangeEpoch10Or13(recVal, recAt)
	if !rok {
		return false
	}
	lt, lok := parseRecentRangeEpoch10Or13(liveVal, now)
	if !lok {
		return false
	}
	_ = rt
	_ = lt
	return true
}

func isGenericTimeRangeFieldName(fieldName string) bool {
	if fieldName == "" {
		return false
	}
	leaf := fieldName
	if idx := strings.LastIndexByte(leaf, '.'); idx >= 0 {
		leaf = leaf[idx+1:]
	}
	words := splitDateFieldWords(leaf)
	if len(words) == 0 {
		return false
	}
	for _, w := range words {
		switch w {
		case "id", "ids", "phone", "number", "num", "email", "address", "name", "user", "account":
			return false
		}
	}
	switch words[0] {
	case "from", "to", "start", "end":
		return true
	}
	return false
}

func parseRecentRangeEpoch10Or13(s string, ref time.Time) (time.Time, bool) {
	n := len(s)
	if (n != 10 && n != 13) || !isAllDigits(s) {
		return time.Time{}, false
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	var t time.Time
	if n == 10 {
		t = time.Unix(v, 0).UTC()
	} else {
		t = time.UnixMilli(v).UTC()
	}
	if exceedsDuration(t.Sub(ref.UTC()), MaxRelativeTimeOffset) {
		return time.Time{}, false
	}
	return t, true
}

func parseCompactYYYYMMDDHH(s string) parsedInstant {
	if len(s) != 10 || !isAllDigits(s) {
		return parsedInstant{}
	}
	y := int(s[0]-'0')*1000 + int(s[1]-'0')*100 + int(s[2]-'0')*10 + int(s[3]-'0')
	m := int(s[4]-'0')*10 + int(s[5]-'0')
	d := int(s[6]-'0')*10 + int(s[7]-'0')
	h := int(s[8]-'0')*10 + int(s[9]-'0')
	if y < 2000 || y > 2100 || m < 1 || m > 12 || d < 1 || d > 31 || h < 0 || h > 23 {
		return parsedInstant{}
	}
	t := time.Date(y, time.Month(m), d, h, 0, 0, 0, time.UTC)
	if t.Year() != y || int(t.Month()) != m || t.Day() != d {
		return parsedInstant{}
	}
	return parsedInstant{t: t, hasTime: true, hasExplicit: false, ok: true}
}

func isExplicitDateTimeWord(w string) bool {
	switch w {
	case "date", "dates", "time", "times", "timestamp", "timestamps", "datetime",
		"ts", "epoch", "utc", "at", "day", "month", "year", "week", "quarter",
		"hour", "dob", "birthday", "birthdate", "deadline", "scheduled", "ttl":
		return true
	}
	return false
}

func splitDateFieldWords(s string) []string {
	var words []string
	start := -1
	flush := func(end int) {
		if start >= 0 && end > start {
			words = append(words, strings.ToLower(s[start:end]))
		}
		start = -1
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if !isLetter && !isDigit {
			flush(i)
			continue
		}
		if start >= 0 && c >= 'A' && c <= 'Z' && i > start && s[i-1] >= 'a' && s[i-1] <= 'z' {
			flush(i)
		}
		if start < 0 {
			start = i
		}
	}
	flush(len(s))
	return words
}

// movingTimeSteps lists the supported rounded steps from coarsest to finest.
var movingTimeSteps = [7]time.Duration{
	24 * time.Hour,
	60 * time.Minute,
	30 * time.Minute,
	15 * time.Minute,
	10 * time.Minute,
	5 * time.Minute,
	1 * time.Minute,
}

// fixedOffsetLocations caches *time.Location by offset seconds for all
// standard IANA UTC offsets so parsing explicit offsets allocates zero memory.
var fixedOffsetLocations = func() map[int]*time.Location {
	m := make(map[int]*time.Location, len(commonUTCOffsets))
	ref := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, loc := range commonUTCOffsets {
		_, off := ref.In(loc).Zone()
		m[off] = loc
	}
	return m
}()

func fixedOffsetLoc(offSec int) *time.Location {
	if offSec == 0 {
		return time.UTC
	}
	if loc, ok := fixedOffsetLocations[offSec]; ok {
		return loc
	}
	return time.FixedZone("", offSec)
}

// ParsePGBinaryTimestampOID decodes a PostgreSQL 8-byte binary timestamp /
// timestamptz value ONLY when oid is 1114 (timestamp without time zone,
// zoned=false) or 1184 (timestamp with time zone, zoned=true). Any other OID
// (including OID 20 int8/bigint or OID 0 untyped) returns ok=false so 8-byte
// binary integers are never mistaken for dates.
func ParsePGBinaryTimestampOID(b []byte, oid uint32) (t time.Time, zoned bool, ok bool) {
	switch oid {
	case pgOIDTimestamp:
		ts, ok := ParsePGBinaryTimestamp(b)
		return ts, false, ok
	case pgOIDTimestamptz:
		ts, ok := ParsePGBinaryTimestamp(b)
		return ts, true, ok
	default:
		return time.Time{}, false, false
	}
}

// ParsePGBinaryTimestamp decodes a PostgreSQL 8-byte binary timestamp /
// timestamptz value (big-endian signed int64 microseconds since
// 2000-01-01 00:00:00 UTC) into a UTC time.Time. Callers MUST verify the
// column OID is 1114 or 1184 (or use ParsePGBinaryTimestampOID) so 8-byte
// binary integers (e.g. int8/bigint IDs) are never decoded as timestamps.
func ParsePGBinaryTimestamp(b []byte) (time.Time, bool) {
	if len(b) != 8 {
		return time.Time{}, false
	}
	us := int64(binary.BigEndian.Uint64(b))
	if us == math.MaxInt64 || us == math.MinInt64 {
		return time.Time{}, false
	}
	sec := us / 1_000_000
	remUs := us % 1_000_000
	if remUs < 0 {
		sec--
		remUs += 1_000_000
	}
	t := time.Unix(pgEpochUnixSec+sec, remUs*1000).UTC()
	y := t.Year()
	if y < 1900 || y > 2150 {
		return time.Time{}, false
	}
	return t, true
}

// FormatPGBinaryTimestamp encodes t as a PostgreSQL 8-byte binary timestamp
// (big-endian int64 microseconds since 2000-01-01 00:00:00 UTC).
func FormatPGBinaryTimestamp(t time.Time) [8]byte {
	u := t.UTC()
	sec := u.Unix() - pgEpochUnixSec
	us := sec*1_000_000 + int64(u.Nanosecond()/1000)
	var out [8]byte
	binary.BigEndian.PutUint64(out[:], uint64(us))
	return out
}

// FormatPGBinaryTimestampHex formats t as the canonical prefixed hex string
// accepted by ParseUTCInstant ("pgbin:<16-lowercase-hex>").
func FormatPGBinaryTimestampHex(t time.Time) string {
	raw := FormatPGBinaryTimestamp(t)
	const hexChars = "0123456789abcdef"
	var buf [6 + 16]byte
	copy(buf[:6], "pgbin:")
	for i := 0; i < 8; i++ {
		buf[6+i*2] = hexChars[raw[i]>>4]
		buf[6+i*2+1] = hexChars[raw[i]&0x0f]
	}
	return string(buf[:])
}

type parsedInstant struct {
	t           time.Time
	hasTime     bool
	hasExplicit bool // explicit timezone offset or Z present in input
	zoneOffSec  int
	ok          bool
}

// ParseUTCInstant parses raw when it has an unambiguous date or timestamp
// spelling: ISO-8601 (with optional offset), SQL timestamps, explicit
// PostgreSQL binary timestamp strings ("pgbin:"/"pgts:"), BSON extended JSON
// $date forms, and delimited/named plain calendar dates. Bare untyped numbers
// (10/13/16-digit integers, 8-digit numbers, bare \x hex) return ok=false so
// numeric IDs and order numbers are never guessed as dates; callers with a
// known column type or time-named field use ParseUTCInstantTyped.
func ParseUTCInstant(raw string) (t time.Time, hasTime bool, ok bool) {
	p := parseInstantTyped(raw, DateTypeUntyped, "")
	if !p.ok {
		return time.Time{}, false, false
	}
	return p.t.UTC(), p.hasTime, true
}

// ParseUTCInstantTyped parses raw using the caller-supplied DateValueType
// and/or fieldName. Returns zoned=true when raw has an explicit timezone
// offset/Z or typed UTC wire type (PG timestamptz, MySQL TIMESTAMP, BSON
// $date, typed Unix epoch), and zoned=false for zone-less values (MySQL
// DATETIME, PG timestamp without time zone, naive SQL datetimes, plain dates).
func ParseUTCInstantTyped(raw string, typ DateValueType, fieldName string) (t time.Time, hasTime bool, zoned bool, ok bool) {
	p := parseInstantTyped(raw, typ, fieldName)
	if !p.ok {
		return time.Time{}, false, false, false
	}
	return p.t.UTC(), p.hasTime, p.hasExplicit, true
}

// SameUTCInstant reports whether a and b represent the same UTC instant across
// unambiguous spellings. A zone-less datetime never matches a zoned datetime,
// and untyped bare numbers never match as dates.
func SameUTCInstant(a, b string) bool {
	return SameUTCInstantTyped(a, DateTypeUntyped, b, DateTypeUntyped, "")
}

// SameUTCInstantTyped reports whether a (of typA) and b (of typB) represent
// the same UTC instant. A zone-less datetime (e.g. MySQL DATETIME or PG
// timestamp without time zone) compared with a zoned datetime (e.g. ISO
// +05:30 or Z) always returns false.
func SameUTCInstantTyped(a string, typA DateValueType, b string, typB DateValueType, fieldName string) bool {
	pa := parseInstantTyped(a, typA, fieldName)
	if !pa.ok {
		return false
	}
	pb := parseInstantTyped(b, typB, fieldName)
	if !pb.ok {
		return false
	}
	if pa.hasTime && pb.hasTime {
		// Zone-less datetime vs zoned datetime is NEVER equal.
		if pa.hasExplicit != pb.hasExplicit {
			return false
		}
		if !pa.hasExplicit && !pb.hasExplicit {
			// Both zone-less: compare wall-clock timestamps directly.
			return pa.t.UTC().Equal(pb.t.UTC())
		}
		return pa.t.UTC().Equal(pb.t.UTC())
	}
	ta := pa.t.UTC()
	tb := pb.t.UTC()
	if pa.hasTime == pb.hasTime {
		return ta.Equal(tb)
	}
	if pa.hasTime {
		return pa.hasExplicit && isMidnightTime(ta) && ta.Equal(tb)
	}
	return pb.hasExplicit && isMidnightTime(tb) && ta.Equal(tb)
}

func parseInstantWithZone(raw string) parsedInstant {
	return parseInstantTyped(raw, DateTypeUntyped, "")
}

func parseInstantTyped(raw string, typ DateValueType, fieldName string) parsedInstant {
	s := trimASCIIWhitespace(raw)
	n := len(s)
	if n < 8 || n > maxBSONDateLen {
		return parsedInstant{}
	}

	// Explicit protocol-typed fast paths.
	switch typ {
	case DateTypeEpochSeconds:
		return parseTypedUnixEpoch(s, 10)
	case DateTypeEpochMillis:
		return parseTypedUnixEpoch(s, 13)
	case DateTypeEpochMicros:
		return parseTypedUnixEpoch(s, 16)
	case DateTypePGBinaryTimestamp:
		if p, handled := parsePGBinaryHexStringTyped(s, true); handled {
			if p.ok {
				p.hasExplicit = false
			}
			return p
		}
		if p := parseFastISOOrSQLDateTime(s); p.ok {
			p.hasExplicit = false
			return p
		}
		return parsedInstant{}
	case DateTypePGBinaryTimestamptz:
		if p, handled := parsePGBinaryHexStringTyped(s, true); handled {
			if p.ok {
				p.hasExplicit = true
			}
			return p
		}
		if p := parseFastISOOrSQLDateTime(s); p.ok {
			p.hasExplicit = true
			return p
		}
		return parsedInstant{}
	case DateTypeMySQLDatetime:
		if p := parseFastISOOrSQLDateTime(s); p.ok {
			// MySQL DATETIME carries no timezone.
			p.hasExplicit = false
			p.zoneOffSec = 0
			return p
		}
		return parsedInstant{}
	case DateTypeMySQLTimestamp:
		if p := parseFastISOOrSQLDateTime(s); p.ok {
			p.hasExplicit = true
			return p
		}
		return parsedInstant{}
	case DateTypeBSONDate:
		if s[0] == '{' && s[n-1] == '}' {
			return parseBSONDate(s)
		}
		if p := parseFastISOOrSQLDateTime(s); p.ok {
			p.hasExplicit = true
			return p
		}
		return parseTypedUnixEpoch(s, 13)
	case DateTypeDateOnly:
		if n == 10 && s[4] == '-' && s[7] == '-' {
			if dt, ok := parseFastISODate(s); ok {
				return parsedInstant{t: dt, hasTime: false, ok: true}
			}
		}
		if n == 8 && isAllDigits(s) {
			if dt, ok := parseCompactCalendarDate(s); ok && dt.Year() >= 2000 && dt.Year() <= 2100 {
				return parsedInstant{t: dt, hasTime: false, ok: true}
			}
		}
		if n <= 11 {
			if dk := plainDateKind(s); dk != plainDateNone {
				if dt, err := time.Parse(dk.layout(), s); err == nil {
					return parsedInstant{t: dt.UTC(), hasTime: false, ok: true}
				}
			}
		}
		return parsedInstant{}
	}

	allowNumericEpoch := typ == DateTypeTimeNamed || (typ == DateTypeUntyped && IsTimeNamedField(fieldName))

	// 1. BSON extended JSON $date: {"$date":"..."} or {"$date":{"$numberLong":"..."}}
	//    or {"$date":1798020000000}.
	if s[0] == '{' && s[n-1] == '}' {
		return parseBSONDate(s)
	}

	// 2. Explicit prefixed PostgreSQL binary timestamp strings ("pgbin:"/"pgts:").
	//    Bare \x / 0x hex is NEVER guessed when untyped.
	if p, handled := parsePGBinaryHexStringTyped(s, false); handled {
		return p
	}

	// 3. Fast path for ISO-8601 / SQL date-times and ISO plain dates starting
	//    with YYYY-MM-DD.
	if n >= 10 && s[4] == '-' && s[7] == '-' && isASCIIDigitByte(s[0]) {
		if n == 10 {
			if dt, ok := parseFastISODate(s); ok {
				return parsedInstant{t: dt, hasTime: false, ok: true}
			}
			return parsedInstant{}
		}
		if p := parseFastISOOrSQLDateTime(s); p.ok {
			return p
		}
	}

	// 4. Compact 8-digit plain date YYYYMMDD: ONLY when time-named and not a
	//    non-calendar field (never guessed from bare 8-digit IDs).
	if allowNumericEpoch && n == 8 && isAllDigits(s) && !isNonCalendarFieldName(fieldName) {
		if dt, ok := parseCompactCalendarDate(s); ok && dt.Year() >= 2000 && dt.Year() <= 2100 {
			return parsedInstant{t: dt, hasTime: false, ok: true}
		}
		return parsedInstant{}
	}

	// 4b. Compact 10-digit YYYYMMDDHH (e.g. 2026122509 -> 2026-12-25 09:00):
	//     check BEFORE 10-digit Unix epoch so compact hourly buckets are never
	//     misread as year-2034 Unix timestamps.
	if allowNumericEpoch && n == 10 && isAllDigits(s) && !isNonCalendarFieldName(fieldName) {
		if p := parseCompactYYYYMMDDHH(s); p.ok {
			return p
		}
	}

	// 5. Bare Unix epochs (10-digit s, 13-digit ms, 16-digit us) and fractional
	//    Unix epochs: ONLY when caller passed DateTypeTimeNamed or a time-named
	//    fieldName. Untyped bare numbers (order IDs, bigint IDs) are rejected.
	if allowNumericEpoch {
		if p := parseFastUnixEpoch(s); p.ok {
			return p
		}
	}

	// 6. Other delimited/named plain dates (DMY, dot YMD/DMY, named-month).
	//    Exclude plainDateCompact here so bare 8-digit numbers stay guarded by step 4.
	if n <= 11 {
		if dk := plainDateKind(s); dk != plainDateNone && dk != plainDateCompact {
			if dt, err := time.Parse(dk.layout(), s); err == nil {
				return parsedInstant{t: dt.UTC(), hasTime: false, ok: true}
			}
		}
	}

	// 7. Fallback to existing dynamicval timestamp parser for unambiguous
	//    non-numeric formats (RFC1123, AWS SigV4, Java ZonedDateTime, etc.).
	//    Reject bare digit-only timestamps (Unix/compact) when not time-named.
	if n <= maxTimestampLen {
		if tt, fmtKind := parseTimestamp(s, time.UTC); fmtKind != tsFormatNone && fmtKind != tsFormatUnixNano {
			isBareNumericFmt := fmtKind == tsFormatUnixSec || fmtKind == tsFormatUnixMilli ||
				fmtKind == tsFormatUnixMicro || fmtKind == tsFormatCompactDateTime
			if isBareNumericFmt && !allowNumericEpoch {
				return parsedInstant{}
			}
			_, off := tt.Zone()
			explicit := fmtKind == tsFormatRFC3339 || fmtKind == tsFormatSQLWithTZ ||
				fmtKind == tsFormatHTTPDate || fmtKind == tsFormatUnixDate ||
				fmtKind == tsFormatRubyDate || fmtKind == tsFormatAmzDate ||
				fmtKind == tsFormatUnixSec || fmtKind == tsFormatUnixMilli ||
				fmtKind == tsFormatUnixMicro
			return parsedInstant{
				t:           tt,
				hasTime:     true,
				hasExplicit: explicit,
				zoneOffSec:  off,
				ok:          true,
			}
		}
	}

	return parsedInstant{}
}

func parseTypedUnixEpoch(s string, expectedDigits int) parsedInstant {
	p := parseFastUnixEpoch(s)
	if !p.ok {
		return parsedInstant{}
	}
	// Verify digit width matches requested epoch precision (or fractional with same integer width).
	intLen := len(s)
	if dot := strings.IndexByte(s, '.'); dot >= 0 {
		intLen = dot
	}
	if intLen != expectedDigits {
		return parsedInstant{}
	}
	return p
}

func parse2Digits(s string, off int) (int, bool) {
	a, b := s[off], s[off+1]
	if a < '0' || a > '9' || b < '0' || b > '9' {
		return 0, false
	}
	return int(a-'0')*10 + int(b-'0'), true
}

func parse4Digits(s string, off int) (int, bool) {
	hi, ok1 := parse2Digits(s, off)
	lo, ok2 := parse2Digits(s, off+2)
	if !ok1 || !ok2 {
		return 0, false
	}
	return hi*100 + lo, true
}

func parseFastISODate(s string) (time.Time, bool) {
	if len(s) != 10 || s[4] != '-' || s[7] != '-' {
		return time.Time{}, false
	}
	y, ok1 := parse4Digits(s, 0)
	m, ok2 := parse2Digits(s, 5)
	d, ok3 := parse2Digits(s, 8)
	if !ok1 || !ok2 || !ok3 || !isValidCalendarYMD(y, m, d) {
		return time.Time{}, false
	}
	return time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC), true
}

func parseFastISOOrSQLDateTime(s string) parsedInstant {
	n := len(s)
	if n < 16 {
		return parsedInstant{}
	}
	sep := s[10]
	if sep != 'T' && sep != 't' && sep != ' ' {
		return parsedInstant{}
	}
	y, okY := parse4Digits(s, 0)
	mo, okMo := parse2Digits(s, 5)
	d, okD := parse2Digits(s, 8)
	if !okY || !okMo || !okD || !isValidCalendarYMD(y, mo, d) {
		return parsedInstant{}
	}
	if s[13] != ':' {
		return parsedInstant{}
	}
	hr, okH := parse2Digits(s, 11)
	mn, okM := parse2Digits(s, 14)
	if !okH || !okM || hr > 23 || mn > 59 {
		return parsedInstant{}
	}
	pos := 16
	sec := 0
	nsec := 0
	if pos < n && s[pos] == ':' {
		if pos+3 > n {
			return parsedInstant{}
		}
		var okS bool
		sec, okS = parse2Digits(s, pos+1)
		if !okS || sec > 59 {
			return parsedInstant{}
		}
		pos += 3
		if pos < n && s[pos] == '.' {
			pos++
			fracStart := pos
			scale := 100_000_000
			for pos < n && s[pos] >= '0' && s[pos] <= '9' {
				if scale > 0 {
					nsec += int(s[pos]-'0') * scale
					scale /= 10
				}
				pos++
			}
			if pos == fracStart {
				return parsedInstant{}
			}
		}
	}

	// Optional space before SQL timezone offset ("2026-12-23 10:00:00 +0000").
	if pos < n && s[pos] == ' ' && sep == ' ' {
		pos++
		if pos == n {
			return parsedInstant{}
		}
	}

	// Naive datetime (no timezone suffix).
	if pos == n {
		t := time.Date(y, time.Month(mo), d, hr, mn, sec, nsec, time.UTC)
		return parsedInstant{t: t, hasTime: true, hasExplicit: false, zoneOffSec: 0, ok: true}
	}

	// Strip optional Java ZonedDateTime "[Zone/Name]" suffix.
	tail := s[pos:]
	if br := strings.IndexByte(tail, '['); br > 0 && strings.HasSuffix(tail, "]") {
		tail = tail[:br]
	}

	if tail == "Z" || tail == "z" || tail == "UTC" {
		t := time.Date(y, time.Month(mo), d, hr, mn, sec, nsec, time.UTC)
		return parsedInstant{t: t, hasTime: true, hasExplicit: true, zoneOffSec: 0, ok: true}
	}

	if tail[0] == '+' || tail[0] == '-' {
		sign := 1
		if tail[0] == '-' {
			sign = -1
		}
		offStr := tail[1:]
		var offH, offM int
		switch len(offStr) {
		case 2: // +00
			h, ok := parse2Digits(offStr, 0)
			if !ok {
				return parsedInstant{}
			}
			offH = h
		case 4: // +0530
			h, ok1 := parse2Digits(offStr, 0)
			m, ok2 := parse2Digits(offStr, 2)
			if !ok1 || !ok2 {
				return parsedInstant{}
			}
			offH, offM = h, m
		case 5: // +05:30
			if offStr[2] != ':' {
				return parsedInstant{}
			}
			h, ok1 := parse2Digits(offStr, 0)
			m, ok2 := parse2Digits(offStr, 3)
			if !ok1 || !ok2 {
				return parsedInstant{}
			}
			offH, offM = h, m
		default:
			return parsedInstant{}
		}
		if offH > 14 || offM > 59 {
			return parsedInstant{}
		}
		offSec := sign * (offH*3600 + offM*60)
		loc := fixedOffsetLoc(offSec)
		t := time.Date(y, time.Month(mo), d, hr, mn, sec, nsec, loc)
		return parsedInstant{t: t, hasTime: true, hasExplicit: true, zoneOffSec: offSec, ok: true}
	}

	return parsedInstant{}
}

func parseHexByte(hi, lo byte) (byte, bool) {
	hv, ok1 := hexNibble(hi)
	lv, ok2 := hexNibble(lo)
	if !ok1 || !ok2 {
		return 0, false
	}
	return (hv << 4) | lv, true
}

func hexNibble(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

func parsePGBinaryHexStringTyped(s string, allowBareHex bool) (parsedInstant, bool) {
	var hexPart string
	strictRange := false
	switch {
	case len(s) == 22 && (strings.EqualFold(s[:6], "pgbin:")):
		hexPart = s[6:]
	case len(s) == 21 && (strings.EqualFold(s[:5], "pgts:")):
		hexPart = s[5:]
	case allowBareHex && len(s) == 18 && s[0] == '\\' && (s[1] == 'x' || s[1] == 'X'):
		hexPart = s[2:]
		strictRange = true
	case allowBareHex && len(s) == 18 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X'):
		hexPart = s[2:]
		strictRange = true
	case allowBareHex && len(s) == 16:
		hexPart = s
		strictRange = true
	default:
		return parsedInstant{}, false
	}
	var raw [8]byte
	for i := 0; i < 8; i++ {
		b, ok := parseHexByte(hexPart[i*2], hexPart[i*2+1])
		if !ok {
			return parsedInstant{}, true
		}
		raw[i] = b
	}
	t, ok := ParsePGBinaryTimestamp(raw[:])
	if !ok {
		return parsedInstant{}, true
	}
	if strictRange && (t.Year() < 1970 || t.Year() > 2150) {
		return parsedInstant{}, true
	}
	return parsedInstant{t: t, hasTime: true, hasExplicit: true, zoneOffSec: 0, ok: true}, true
}

func parseFastUnixEpoch(s string) parsedInstant {
	n := len(s)
	if n == 10 || n == 13 || n == 16 {
		if !isAllDigits(s) {
			return parsedInstant{}
		}
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return parsedInstant{}
		}
		switch n {
		case 10:
			if v >= 946684800 && v <= 4102444800 {
				return parsedInstant{t: time.Unix(v, 0).UTC(), hasTime: true, hasExplicit: true, ok: true}
			}
		case 13:
			if v >= 946684800000 && v <= 4102444800000 {
				return parsedInstant{t: time.UnixMilli(v).UTC(), hasTime: true, hasExplicit: true, ok: true}
			}
		case 16:
			if v >= 946684800000000 && v <= 4102444800000000 {
				return parsedInstant{t: time.UnixMicro(v).UTC(), hasTime: true, hasExplicit: true, ok: true}
			}
		}
		return parsedInstant{}
	}
	// Fractional Unix seconds (10.<frac>) or milliseconds (13.<frac>).
	if dot := strings.IndexByte(s, '.'); (dot == 10 || dot == 13) && n > dot+1 && n <= 30 {
		intPart, fracPart := s[:dot], s[dot+1:]
		if !isAllDigits(intPart) || !isAllDigits(fracPart) {
			return parsedInstant{}
		}
		if dot == 10 {
			sec, err := strconv.ParseInt(intPart, 10, 64)
			if err != nil || sec < 946684800 || sec > 4102444800 {
				return parsedInstant{}
			}
			var nsec int64
			scale := int64(100_000_000)
			for i := 0; i < len(fracPart) && scale > 0; i++ {
				nsec += int64(fracPart[i]-'0') * scale
				scale /= 10
			}
			return parsedInstant{t: time.Unix(sec, nsec).UTC(), hasTime: true, hasExplicit: true, ok: true}
		}
		ms, err := strconv.ParseInt(intPart, 10, 64)
		if err != nil || ms < 946684800000 || ms > 4102444800000 {
			return parsedInstant{}
		}
		var subMsNs int64
		scale := int64(100_000)
		for i := 0; i < len(fracPart) && scale > 0; i++ {
			subMsNs += int64(fracPart[i]-'0') * scale
			scale /= 10
		}
		return parsedInstant{t: time.Unix(ms/1000, (ms%1000)*1e6+subMsNs).UTC(), hasTime: true, hasExplicit: true, ok: true}
	}
	return parsedInstant{}
}

func parseBSONDate(s string) parsedInstant {
	inner := trimASCIIWhitespace(s[1 : len(s)-1])
	if !strings.HasPrefix(inner, `"$date"`) {
		return parsedInstant{}
	}
	rest := trimASCIIWhitespace(inner[len(`"$date"`):])
	if len(rest) < 2 || rest[0] != ':' {
		return parsedInstant{}
	}
	val := trimASCIIWhitespace(rest[1:])
	if len(val) == 0 {
		return parsedInstant{}
	}
	// Form 1: {"$date":"2026-12-23T10:00:00Z"}
	if val[0] == '"' && val[len(val)-1] == '"' && len(val) >= 10 {
		innerVal := val[1 : len(val)-1]
		if strings.IndexByte(innerVal, '"') >= 0 {
			return parsedInstant{}
		}
		return parseInstantWithZone(innerVal)
	}
	// Form 2: {"$date":{"$numberLong":"1798020000000"}}
	if val[0] == '{' && val[len(val)-1] == '}' {
		nlInner := trimASCIIWhitespace(val[1 : len(val)-1])
		if !strings.HasPrefix(nlInner, `"$numberLong"`) {
			return parsedInstant{}
		}
		nlRest := trimASCIIWhitespace(nlInner[len(`"$numberLong"`):])
		if len(nlRest) < 2 || nlRest[0] != ':' {
			return parsedInstant{}
		}
		nlVal := trimASCIIWhitespace(nlRest[1:])
		if len(nlVal) >= 3 && nlVal[0] == '"' && nlVal[len(nlVal)-1] == '"' {
			nlVal = nlVal[1 : len(nlVal)-1]
		}
		ms, err := strconv.ParseInt(nlVal, 10, 64)
		if err != nil {
			return parsedInstant{}
		}
		t := time.UnixMilli(ms).UTC()
		if t.Year() < 1900 || t.Year() > 2150 {
			return parsedInstant{}
		}
		return parsedInstant{t: t, hasTime: true, hasExplicit: true, ok: true}
	}
	// Form 3: {"$date":1798020000000}
	ms, err := strconv.ParseInt(val, 10, 64)
	if err != nil {
		return parsedInstant{}
	}
	t := time.UnixMilli(ms).UTC()
	if t.Year() < 1900 || t.Year() > 2150 {
		return parsedInstant{}
	}
	return parsedInstant{t: t, hasTime: true, hasExplicit: true, ok: true}
}

// MovingTimeVerdict classifies the result of EvaluateMovingTime.
type MovingTimeVerdict uint8

const (
	// MovingTimeUnclear means the pair was not confirmed by exact 10s distance
	// or whole-step rounding. Recorded order decides; wider tolerances never
	// promote a pair to confirmed.
	MovingTimeUnclear MovingTimeVerdict = iota
	// MovingTimeConfirmed means the pair is confirmed at the same clock
	// distance (Rule 1 within 10s, or Rule 2 whole-step distance, or Rule 3
	// common-timezone calendar distance).
	MovingTimeConfirmed
)

// String returns the canonical lowercase label for v.
func (v MovingTimeVerdict) String() string {
	switch v {
	case MovingTimeConfirmed:
		return "confirmed"
	default:
		return "unclear"
	}
}

// MovingTimeResult holds the outcome of EvaluateMovingTime.
type MovingTimeResult struct {
	Verdict      MovingTimeVerdict
	Confirmed    bool
	MatchedStep  time.Duration
	StepDistance int64
	Reason       string
}

// EvaluateMovingTime evaluates whether recorded (at recAt) and live (at now)
// represent the same moving-time clock distance under strict Rules 1-4:
//
//   - Rule 1: A date-time fits at the same clock distance ONLY within 10 s:
//     |(live - now) - (recorded - recAt)| <= 10s (tightened if opts.ClockWindow
//     is in (0, 10s), never widened).
//   - Rule 2: When BOTH recorded and live are rounded to the same step
//     (1m, 5m, 10m, 15m, 30m, 60m, or 24h), compare whole steps before each
//     clock: floor(recAt, step) - recorded vs floor(now, step) - live.
//   - Rule 3: Calendar-day movement is checked in ONE common timezone across
//     all values (explicit offset when present, else commonUTCOffsets).
//   - Rule 4: Everything else stays MovingTimeUnclear; no wider minute
//     tolerance ever marks a pair confirmed.
func EvaluateMovingTime(recorded, live string, recAt, now time.Time, opts Options) MovingTimeResult {
	typ := DateTypeUntyped
	if IsTimeNamedField(opts.FieldName) {
		typ = DateTypeTimeNamed
	}
	return evaluateMovingTimeTypedInternal(recorded, typ, live, typ, recAt, now, 0, opts, true)
}

// EvaluateMovingTimeAtStep behaves like EvaluateMovingTime but constrains Rule
// 2 rounded-step evaluation to the given step (e.g. 30*time.Minute when a
// candidate set lies on a 30-minute grid).
func EvaluateMovingTimeAtStep(recorded, live string, recAt, now time.Time, step time.Duration, opts Options) MovingTimeResult {
	typ := DateTypeUntyped
	if IsTimeNamedField(opts.FieldName) {
		typ = DateTypeTimeNamed
	}
	return evaluateMovingTimeTypedInternal(recorded, typ, live, typ, recAt, now, step, opts, true)
}

// EvaluateMovingTimeTyped evaluates whether recorded (of recType) and live (of
// liveType) stand at the same moving-time clock distance under strict Rules
// 1-4. Untyped bare numbers return MovingTimeUnclear unless typed or
// time-named; a zone-less value compared with a zoned value always returns
// MovingTimeUnclear.
func EvaluateMovingTimeTyped(recorded string, recType DateValueType, live string, liveType DateValueType, recAt, now time.Time, opts Options) MovingTimeResult {
	return evaluateMovingTimeTypedInternal(recorded, recType, live, liveType, recAt, now, 0, opts, true)
}

// EvaluateMovingTimeTypedAtStep behaves like EvaluateMovingTimeTyped with a
// constrained Rule 2 step.
func EvaluateMovingTimeTypedAtStep(recorded string, recType DateValueType, live string, liveType DateValueType, recAt, now time.Time, step time.Duration, opts Options) MovingTimeResult {
	return evaluateMovingTimeTypedInternal(recorded, recType, live, liveType, recAt, now, step, opts, true)
}

func evaluateMovingTimeInternal(recorded, live string, recAt, now time.Time, forcedStep time.Duration, opts Options) MovingTimeResult {
	typ := DateTypeUntyped
	if IsTimeNamedField(opts.FieldName) {
		typ = DateTypeTimeNamed
	}
	return evaluateMovingTimeTypedInternal(recorded, typ, live, typ, recAt, now, forcedStep, opts, true)
}

func evaluateMovingTimeTypedInternal(recorded string, recType DateValueType, live string, liveType DateValueType, recAt, now time.Time, forcedStep time.Duration, opts Options, allowPeriodFallback bool) MovingTimeResult {
	if recorded == "" || live == "" || recAt.IsZero() {
		return MovingTimeResult{Verdict: MovingTimeUnclear, Reason: "missing value or recording clock"}
	}
	if len(recorded) > maxBSONDateLen || len(live) > maxBSONDateLen {
		return MovingTimeResult{Verdict: MovingTimeUnclear, Reason: "value exceeds timestamp length limit"}
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if (opts.IsKnownValue != nil && opts.IsKnownValue(live)) ||
		(opts.IsKnownDate != nil && opts.IsKnownDate(live)) ||
		(opts.WasAnsweredBefore != nil && opts.WasAnsweredBefore(live, recAt)) {
		return MovingTimeResult{Verdict: MovingTimeUnclear, Reason: "live value is known"}
	}

	pr := parseInstantTyped(recorded, recType, opts.FieldName)
	pl := parseInstantTyped(live, liveType, opts.FieldName)
	if !pr.ok || !pl.ok {
		// Non-instant calendar periods (YYYY-MM, YYYY-Www, YYYY-Qn, month/weekday
		// names, etc.): delegate to SameClockDistance when distinct.
		if allowPeriodFallback && !pr.ok && !pl.ok && recorded != live {
			scdOpts := opts
			scdOpts.RecordedAt = recAt
			scdOpts.Now = now
			if SameClockDistance(recorded, live, scdOpts) {
				return MovingTimeResult{
					Verdict:   MovingTimeConfirmed,
					Confirmed: true,
					Reason:    "same calendar period distance",
				}
			}
		}
		return MovingTimeResult{Verdict: MovingTimeUnclear, Reason: "not a comparable date or time pair"}
	}

	// Plain calendar dates (or plain date paired with midnight UTC): Rule 2
	// 24h whole-day step + Rule 3 one common timezone.
	if !pr.hasTime || !pl.hasTime {
		if pr.hasTime && (!pr.hasExplicit || !isMidnightTime(pr.t.UTC())) {
			return MovingTimeResult{Verdict: MovingTimeUnclear, Reason: "mixed date and non-midnight or zone-less datetime"}
		}
		if pl.hasTime && (!pl.hasExplicit || !isMidnightTime(pl.t.UTC())) {
			return MovingTimeResult{Verdict: MovingTimeUnclear, Reason: "mixed date and non-midnight or zone-less datetime"}
		}
		if dist, ok := matchPlainDateDayStep(pr.t.UTC(), pl.t.UTC(), recAt, now); ok {
			return MovingTimeResult{
				Verdict:      MovingTimeConfirmed,
				Confirmed:    true,
				MatchedStep:  24 * time.Hour,
				StepDistance: dist,
				Reason:       "same calendar day step distance",
			}
		}
		return MovingTimeResult{Verdict: MovingTimeUnclear, Reason: "calendar day distance does not match"}
	}

	// Both are date-times.
	// Zone-less vs zoned is ALWAYS Unclear (never assume UTC for a zone-less
	// MySQL DATETIME or PostgreSQL timestamp without time zone).
	if pr.hasExplicit != pl.hasExplicit {
		return MovingTimeResult{
			Verdict: MovingTimeUnclear,
			Reason:  "zone-less datetime compared with zoned datetime",
		}
	}

	// Rule 1: exact clock distance within 10s (never widened).
	tol := DefaultOffsetTolerance
	if opts.ClockWindow > 0 && opts.ClockWindow < tol {
		tol = opts.ClockWindow
	}
	recUTC := pr.t.UTC()
	liveUTC := pl.t.UTC()
	if pr.hasExplicit && pl.hasExplicit {
		if confirmed, ok := checkRule1Distance(recUTC, liveUTC, recAt, now, tol); ok && confirmed {
			return MovingTimeResult{
				Verdict:   MovingTimeConfirmed,
				Confirmed: true,
				Reason:    "within 10s clock distance",
			}
		}
	} else {
		// Both sides are zone-less: evaluate Rule 1 symmetrically across one
		// common timezone.
		if matchNaiveRule1(pr, pl, recAt, now, tol) {
			return MovingTimeResult{
				Verdict:   MovingTimeConfirmed,
				Confirmed: true,
				Reason:    "within 10s clock distance",
			}
		}
	}

	// Rule 2: both rounded to the same step (1m, 5m, 10m, 15m, 30m, 60m, 24h)
	// with equal whole-step count before each own clock (including start-of-day
	// / end-of-day 24h boundaries and month/year boundary dates).
	if step, dist, ok := matchRoundedStep(pr, pl, recAt, now, forcedStep); ok {
		return MovingTimeResult{
			Verdict:      MovingTimeConfirmed,
			Confirmed:    true,
			MatchedStep:  step,
			StepDistance: dist,
			Reason:       "same rounded step distance",
		}
	}

	// Rule 4: everything else stays unclear.
	return MovingTimeResult{
		Verdict: MovingTimeUnclear,
		Reason:  "clock distance outside 10s and not matching rounded step",
	}
}

func checkRule1Distance(recTime, liveTime, recAt, now time.Time, tol time.Duration) (confirmed bool, inBounds bool) {
	recOff := recTime.Sub(recAt)
	liveOff := liveTime.Sub(now)
	if exceedsDuration(recOff, MaxRelativeTimeOffset) || exceedsDuration(liveOff, MaxRelativeTimeOffset) {
		return false, false
	}
	return withinDuration(liveOff-recOff, tol), true
}

func matchNaiveRule1(pr, pl parsedInstant, recAt, now time.Time, tol time.Duration) bool {
	checkLoc := func(loc *time.Location) bool {
		rt := pr.t
		if !pr.hasExplicit {
			rt = time.Date(rt.Year(), rt.Month(), rt.Day(), rt.Hour(), rt.Minute(), rt.Second(), rt.Nanosecond(), loc)
		}
		lt := pl.t
		if !pl.hasExplicit {
			lt = time.Date(lt.Year(), lt.Month(), lt.Day(), lt.Hour(), lt.Minute(), lt.Second(), lt.Nanosecond(), loc)
		}
		ok, _ := checkRule1Distance(rt.UTC(), lt.UTC(), recAt, now, tol)
		return ok
	}
	if checkLoc(time.UTC) {
		return true
	}
	if rl := recAt.Location(); rl != nil && rl != time.UTC && checkLoc(rl) {
		return true
	}
	if nl := now.Location(); nl != nil && nl != time.UTC && nl != recAt.Location() && checkLoc(nl) {
		return true
	}
	for _, loc := range commonUTCOffsets {
		if loc != time.UTC && checkLoc(loc) {
			return true
		}
	}
	return false
}

func matchPlainDateDayStep(recDate, liveDate, recAt, now time.Time) (int64, bool) {
	recDateUTC := time.Date(recDate.Year(), recDate.Month(), recDate.Day(), 0, 0, 0, 0, time.UTC)
	liveDateUTC := time.Date(liveDate.Year(), liveDate.Month(), liveDate.Day(), 0, 0, 0, 0, time.UTC)
	recDay := calendarEpochDay(recDateUTC)
	liveDay := calendarEpochDay(liveDateUTC)
	checkLoc := func(loc *time.Location) (int64, bool) {
		rClock := recAt.In(loc)
		lClock := now.In(loc)
		rClockDay := calendarEpochDay(rClock)
		lClockDay := calendarEpochDay(lClock)
		if recDay != liveDay && rClockDay == lClockDay {
			return 0, false
		}
		rSteps := int64(rClockDay - recDay)
		lSteps := int64(lClockDay - liveDay)
		if rSteps == lSteps && rSteps >= -maxMovingTimeDays && rSteps <= maxMovingTimeDays {
			return rSteps, true
		}
		if sameCalendarDayDistanceInClock(recDateUTC, liveDateUTC, rClock, lClock, int(maxMovingTimeDays)) {
			return rSteps, true
		}
		return 0, false
	}
	if rl := recAt.Location(); rl != nil && rl != time.UTC {
		if dist, ok := checkLoc(rl); ok {
			return dist, true
		}
	}
	if nl := now.Location(); nl != nil && nl != time.UTC && nl != recAt.Location() {
		if dist, ok := checkLoc(nl); ok {
			return dist, true
		}
	}
	if dist, ok := checkLoc(time.UTC); ok {
		return dist, true
	}
	for _, loc := range commonUTCOffsets {
		if loc == time.UTC {
			continue
		}
		if dist, ok := checkLoc(loc); ok {
			return dist, true
		}
	}
	return 0, false
}

func isAlignedToStepInLoc(t time.Time, step time.Duration) bool {
	if t.Second() != 0 || t.Nanosecond() != 0 {
		return false
	}
	if step == 24*time.Hour {
		return t.Hour() == 0 && t.Minute() == 0
	}
	stepMin := int(step / time.Minute)
	if stepMin <= 0 {
		return false
	}
	return (t.Hour()*60+t.Minute())%stepMin == 0
}

func floorToStepInLoc(t time.Time, step time.Duration) time.Time {
	if step == 24*time.Hour {
		return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
	}
	stepMin := int(step / time.Minute)
	totalMin := (t.Hour()*60 + t.Minute()) / stepMin * stepMin
	return time.Date(t.Year(), t.Month(), t.Day(), totalMin/60, totalMin%60, 0, 0, t.Location())
}

func largestCommonStepInLoc(rt, lt time.Time, forcedStep time.Duration) time.Duration {
	if forcedStep > 0 {
		if isAlignedToStepInLoc(rt, forcedStep) && isAlignedToStepInLoc(lt, forcedStep) {
			return forcedStep
		}
		return 0
	}
	for _, step := range movingTimeSteps {
		if isAlignedToStepInLoc(rt, step) && isAlignedToStepInLoc(lt, step) {
			return step
		}
	}
	return 0
}

func isEndOfDayInLoc(t time.Time) bool {
	if t.Hour() != 23 || t.Minute() != 59 || t.Second() != 59 {
		return false
	}
	ns := t.Nanosecond()
	return ns == 0 || ns == 999_000_000 || ns == 999_999_000 || ns == 999_999_999
}

func isDayBoundaryPairInLoc(rt, lt time.Time) bool {
	return (isMidnightTime(rt) && isMidnightTime(lt)) || (isEndOfDayInLoc(rt) && isEndOfDayInLoc(lt))
}

func matchDayBoundaryDistance(rt, lt, rClock, lClock time.Time) (int64, bool) {
	rDay := calendarEpochDay(rt)
	lDay := calendarEpochDay(lt)
	rClockDay := calendarEpochDay(rClock)
	lClockDay := calendarEpochDay(lClock)
	rSteps := int64(rClockDay - rDay)
	lSteps := int64(lClockDay - lDay)
	if rSteps == lSteps && rSteps >= -maxMovingTimeDays && rSteps <= maxMovingTimeDays {
		if rDay != lDay && rClockDay == lClockDay {
			return 0, false
		}
		return rSteps, true
	}
	recDate := time.Date(rt.Year(), rt.Month(), rt.Day(), 0, 0, 0, 0, time.UTC)
	liveDate := time.Date(lt.Year(), lt.Month(), lt.Day(), 0, 0, 0, 0, time.UTC)
	if sameCalendarDayDistanceInClock(recDate, liveDate, rClock, lClock, int(maxMovingTimeDays)) {
		return rSteps, true
	}
	return 0, false
}

func matchStepAtLoc(rt, lt, recAt, now time.Time, loc *time.Location, forcedStep time.Duration) (time.Duration, int64, bool) {
	rIn := rt.In(loc)
	lIn := lt.In(loc)
	if (forcedStep == 0 || forcedStep == 24*time.Hour) && isDayBoundaryPairInLoc(rIn, lIn) {
		if dist, ok := matchDayBoundaryDistance(rIn, lIn, recAt.In(loc), now.In(loc)); ok {
			return 24 * time.Hour, dist, true
		}
		if forcedStep == 24*time.Hour {
			return 0, 0, false
		}
	}
	step := largestCommonStepInLoc(rIn, lIn, forcedStep)
	if step == 0 {
		return 0, 0, false
	}
	if step == 24*time.Hour {
		if dist, ok := matchDayBoundaryDistance(rIn, lIn, recAt.In(loc), now.In(loc)); ok {
			return step, dist, true
		}
		return 0, 0, false
	}
	rFloor := floorToStepInLoc(recAt.In(loc), step)
	lFloor := floorToStepInLoc(now.In(loc), step)
	rDiff := rFloor.Sub(rIn)
	lDiff := lFloor.Sub(lIn)
	if exceedsDuration(rDiff, MaxRelativeTimeOffset) || exceedsDuration(lDiff, MaxRelativeTimeOffset) {
		return 0, 0, false
	}
	if rDiff%step != 0 || lDiff%step != 0 {
		return 0, 0, false
	}
	rSteps := int64(rDiff / step)
	lSteps := int64(lDiff / step)
	if rSteps != lSteps {
		return 0, 0, false
	}
	return step, rSteps, true
}

func matchRoundedStep(pr, pl parsedInstant, recAt, now time.Time, forcedStep time.Duration) (time.Duration, int64, bool) {
	// Case 1: Both carry explicit non-UTC offsets (same offset or <= 1h DST shift).
	if pr.hasExplicit && pl.hasExplicit && (pr.zoneOffSec != 0 || pl.zoneOffSec != 0) {
		offDiff := pr.zoneOffSec - pl.zoneOffSec
		if offDiff < 0 {
			offDiff = -offDiff
		}
		if offDiff > 3600 {
			return 0, 0, false
		}
		rLoc := pr.t.Location()
		lLoc := pl.t.Location()
		if (forcedStep == 0 || forcedStep == 24*time.Hour) && isDayBoundaryPairInLoc(pr.t, pl.t) {
			if dist, ok := matchDayBoundaryDistance(pr.t, pl.t, recAt.In(rLoc), now.In(lLoc)); ok {
				return 24 * time.Hour, dist, true
			}
			if forcedStep == 24*time.Hour {
				return 0, 0, false
			}
		}
		step := largestCommonStepInLoc(pr.t, pl.t, forcedStep)
		if step == 0 {
			return 0, 0, false
		}
		if step == 24*time.Hour {
			if dist, ok := matchDayBoundaryDistance(pr.t, pl.t, recAt.In(rLoc), now.In(lLoc)); ok {
				return step, dist, true
			}
			return 0, 0, false
		}
		rFloor := floorToStepInLoc(recAt.In(rLoc), step)
		lFloor := floorToStepInLoc(now.In(lLoc), step)
		rDiff := rFloor.Sub(pr.t)
		lDiff := lFloor.Sub(pl.t)
		if exceedsDuration(rDiff, MaxRelativeTimeOffset) || exceedsDuration(lDiff, MaxRelativeTimeOffset) {
			return 0, 0, false
		}
		if rDiff%step != 0 || lDiff%step != 0 {
			return 0, 0, false
		}
		rSteps := int64(rDiff / step)
		lSteps := int64(lDiff / step)
		if rSteps != lSteps {
			return 0, 0, false
		}
		return step, rSteps, true
	}

	// Case 2: Both explicit UTC.
	if pr.hasExplicit && pl.hasExplicit {
		if step, dist, ok := matchStepAtLoc(pr.t, pl.t, recAt, now, time.UTC, forcedStep); ok {
			return step, dist, true
		}
		// Midnight/EOD UTC values emitted by a local-zone app (Rule 3): check
		// one common UTC offset across commonUTCOffsets.
		if (forcedStep == 0 || forcedStep == 24*time.Hour) && isDayBoundaryPairInLoc(pr.t.UTC(), pl.t.UTC()) {
			if dist, ok := matchPlainDateDayStep(pr.t.UTC(), pl.t.UTC(), recAt, now); ok {
				return 24 * time.Hour, dist, true
			}
		}
		return 0, 0, false
	}

	// Case 3: Both zone-less date-times: check one common zone symmetrically.
	if pr.hasExplicit || pl.hasExplicit {
		return 0, 0, false
	}
	checkNaive := func(loc *time.Location) (time.Duration, int64, bool) {
		rt := time.Date(pr.t.Year(), pr.t.Month(), pr.t.Day(), pr.t.Hour(), pr.t.Minute(), pr.t.Second(), pr.t.Nanosecond(), loc)
		lt := time.Date(pl.t.Year(), pl.t.Month(), pl.t.Day(), pl.t.Hour(), pl.t.Minute(), pl.t.Second(), pl.t.Nanosecond(), loc)
		return matchStepAtLoc(rt, lt, recAt, now, loc, forcedStep)
	}
	if step, dist, ok := checkNaive(time.UTC); ok {
		return step, dist, true
	}
	if rl := recAt.Location(); rl != nil && rl != time.UTC {
		if step, dist, ok := checkNaive(rl); ok {
			return step, dist, true
		}
	}
	if nl := now.Location(); nl != nil && nl != time.UTC && nl != recAt.Location() {
		if step, dist, ok := checkNaive(nl); ok {
			return step, dist, true
		}
	}
	for _, loc := range commonUTCOffsets {
		if loc == time.UTC {
			continue
		}
		if step, dist, ok := checkNaive(loc); ok {
			return step, dist, true
		}
	}
	return 0, 0, false
}

// DayMovedInCommonZone reports whether the calendar day moved between recAt
// and now under ONE common timezone consistent with all provided values
// (preferring an explicit offset on the values or clocks, else searching
// commonUTCOffsets, never UTC-only).
func DayMovedInCommonZone(recAt, now time.Time, values ...string) bool {
	_, _, moved := ResolveCommonDayZone(recAt, now, values...)
	return moved
}

// ResolveCommonDayZone resolves the single common timezone across recAt, now,
// and values, returning the chosen location, the calendar day delta
// (liveDay - recDay), and whether the day moved (dayDelta != 0).
func ResolveCommonDayZone(recAt, now time.Time, values ...string) (loc *time.Location, dayDelta int, moved bool) {
	if recAt.IsZero() || now.IsZero() {
		return nil, 0, false
	}

	// Inspect parsed values for explicit timezone offsets and plain/midnight dates.
	var (
		hasExplicitNonUTC bool
		explicitOffSec    int
		explicitConflict  bool
		hasExplicitUTC    bool
		allUTCMidnight    = true
		parsedDays        [16]int
		nParsedDays       int
	)
	for _, v := range values {
		p := parseInstantWithZone(v)
		if !p.ok {
			continue
		}
		if p.hasExplicit && p.zoneOffSec != 0 {
			if !hasExplicitNonUTC {
				hasExplicitNonUTC = true
				explicitOffSec = p.zoneOffSec
			} else {
				diff := p.zoneOffSec - explicitOffSec
				if diff < 0 {
					diff = -diff
				}
				if diff > 3600 {
					explicitConflict = true
				}
			}
			allUTCMidnight = false
		} else if p.hasExplicit && p.zoneOffSec == 0 {
			hasExplicitUTC = true
			if p.hasTime && !isMidnightTime(p.t.UTC()) {
				allUTCMidnight = false
			}
		}
		if nParsedDays < len(parsedDays) {
			if p.hasExplicit && p.zoneOffSec != 0 {
				parsedDays[nParsedDays] = calendarEpochDay(p.t)
			} else {
				parsedDays[nParsedDays] = calendarEpochDay(p.t.UTC())
			}
			nParsedDays++
		}
	}

	// 1. Explicit non-UTC offset on the values: check that single offset only.
	if hasExplicitNonUTC && !explicitConflict {
		z := fixedOffsetLoc(explicitOffSec)
		delta := calendarEpochDay(now.In(z)) - calendarEpochDay(recAt.In(z))
		return z, delta, delta != 0
	}

	// 2. Explicit non-midnight UTC values: UTC is the explicit zone.
	if hasExplicitUTC && !allUTCMidnight {
		delta := calendarEpochDay(now.UTC()) - calendarEpochDay(recAt.UTC())
		return time.UTC, delta, delta != 0
	}

	// Check whether values contain (recorded, live) date pairs that constrain
	// the expected dayDelta across all pairs in ONE common zone.
	hasPairs := nParsedDays >= 2 && nParsedDays%2 == 0 && len(values) == nParsedDays
	pairShift := 0
	pairShiftConsistent := false
	if hasPairs {
		pairShift = parsedDays[1] - parsedDays[0]
		pairShiftConsistent = true
		for i := 2; i < nParsedDays; i += 2 {
			if parsedDays[i+1]-parsedDays[i] != pairShift {
				pairShiftConsistent = false
				break
			}
		}
	}

	checkZone := func(z *time.Location) (int, bool) {
		rDay := calendarEpochDay(recAt.In(z))
		lDay := calendarEpochDay(now.In(z))
		delta := lDay - rDay
		if delta == 0 {
			return 0, false
		}
		if hasPairs && pairShiftConsistent {
			if pairShift != delta {
				return delta, false
			}
			for i := 0; i < nParsedDays; i += 2 {
				rDist := int64(rDay - parsedDays[i])
				lDist := int64(lDay - parsedDays[i+1])
				if rDist != lDist || rDist < -maxMovingTimeDays || rDist > maxMovingTimeDays {
					return delta, false
				}
			}
			return delta, true
		}
		if nParsedDays > 0 {
			for i := 0; i < nParsedDays; i++ {
				rDist := int64(rDay - parsedDays[i])
				lDist := int64(lDay - parsedDays[i])
				if (rDist < -maxMovingTimeDays || rDist > maxMovingTimeDays) &&
					(lDist < -maxMovingTimeDays || lDist > maxMovingTimeDays) {
					return delta, false
				}
			}
		}
		return delta, true
	}

	// 3. Explicit non-UTC clock locations on recAt / now (e.g. America/New_York).
	if rl := recAt.Location(); rl != nil && rl != time.UTC {
		if delta, ok := checkZone(rl); ok {
			return rl, delta, true
		}
		if len(values) == 0 && now.Location() == rl {
			delta := calendarEpochDay(now.In(rl)) - calendarEpochDay(recAt.In(rl))
			return rl, delta, delta != 0
		}
	}
	if nl := now.Location(); nl != nil && nl != time.UTC && nl != recAt.Location() {
		if delta, ok := checkZone(nl); ok {
			return nl, delta, true
		}
	}

	// 4. UTC first, then all standard IANA UTC offsets (-12:00..+14:00).
	if delta, ok := checkZone(time.UTC); ok {
		return time.UTC, delta, true
	}
	for _, z := range commonUTCOffsets {
		if z == time.UTC {
			continue
		}
		if delta, ok := checkZone(z); ok {
			return z, delta, true
		}
	}
	return time.UTC, calendarEpochDay(now.UTC()) - calendarEpochDay(recAt.UTC()), false
}

// ---------------------------------------------------------------------------
// Date-only diffing (standalone values and dates embedded inside text keys)
// ---------------------------------------------------------------------------

func isDateSpanBoundary(s string, pos int) bool {
	if pos <= 0 || pos >= len(s) {
		return true
	}
	return !isASCIIAlnumByte(s[pos])
}

func isDateSpanStartBoundary(s string, pos int) bool {
	if pos <= 0 {
		return true
	}
	return !isASCIIAlnumByte(s[pos-1])
}

type dateSpan struct {
	start int
	end   int
}

func scanDateSpanAt(s string, pos int) int {
	n := len(s)
	if pos >= n || !isDateSpanStartBoundary(s, pos) {
		return -1
	}
	rem := s[pos:]
	c := rem[0]

	// Explicit prefixed PG binary hex: pgbin:<16-hex>, pgts:<16-hex>.
	// Bare \x / 0x hex is NEVER guessed inside untyped text keys.
	if (c == 'p' || c == 'P') && len(rem) >= 21 {
		if len(rem) >= 22 && strings.EqualFold(rem[:6], "pgbin:") && isDateSpanBoundary(s, pos+22) {
			if p, handled := parsePGBinaryHexStringTyped(rem[:22], false); handled && p.ok {
				return pos + 22
			}
		}
		if strings.EqualFold(rem[:5], "pgts:") && isDateSpanBoundary(s, pos+21) {
			if p, handled := parsePGBinaryHexStringTyped(rem[:21], false); handled && p.ok {
				return pos + 21
			}
		}
	}

	// Digit-starting date/time/period forms.
	if c >= '0' && c <= '9' {
		// 1. ISO-8601 / SQL date-time starting with YYYY-MM-DD[T|t| ]HH:MM
		if len(rem) >= 16 && rem[4] == '-' && rem[7] == '-' && (rem[10] == 'T' || rem[10] == 't' || rem[10] == ' ') && rem[13] == ':' {
			end := 16
			if end+3 <= len(rem) && rem[end] == ':' && isASCIIDigitByte(rem[end+1]) && isASCIIDigitByte(rem[end+2]) {
				end += 3
				if end < len(rem) && rem[end] == '.' {
					fEnd := end + 1
					for fEnd < len(rem) && isASCIIDigitByte(rem[fEnd]) {
						fEnd++
					}
					if fEnd > end+1 {
						end = fEnd
					}
				}
			}
			// Optional timezone suffix: Z / z / +HH:MM / +HHMM / +HH
			if end < len(rem) {
				if rem[end] == 'Z' || rem[end] == 'z' {
					end++
				} else if rem[end] == '+' || rem[end] == '-' {
					if end+6 <= len(rem) && rem[end+3] == ':' && isAllDigits(rem[end+1:end+3]) && isAllDigits(rem[end+4:end+6]) {
						end += 6
					} else if end+5 <= len(rem) && isAllDigits(rem[end+1:end+5]) {
						end += 5
					} else if end+3 <= len(rem) && isAllDigits(rem[end+1:end+3]) {
						end += 3
					}
				}
			}
			if isDateSpanBoundary(s, pos+end) {
				if p := parseFastISOOrSQLDateTime(rem[:end]); p.ok {
					return pos + end
				}
			}
		}

		// 2. AWS SigV4 timestamp: YYYYMMDDTHHMMSSZ (16 chars)
		if len(rem) >= 16 && rem[8] == 'T' && rem[15] == 'Z' && isDateSpanBoundary(s, pos+16) {
			if _, fmtKind := parseTimestamp(rem[:16], time.UTC); fmtKind == tsFormatAmzDate {
				return pos + 16
			}
		}

		// 3. Plain 11-char named-month date: DD-Mon-YYYY / YYYY-Mon-DD
		if len(rem) >= 11 && isDateSpanBoundary(s, pos+11) {
			if plainDateKind(rem[:11]) != plainDateNone {
				return pos + 11
			}
		}

		// 4. Plain 10-char date: YYYY-MM-DD / DD/MM/YYYY / YYYY.MM.DD / DD.MM.YYYY
		if len(rem) >= 10 && isDateSpanBoundary(s, pos+10) {
			if plainDateKind(rem[:10]) != plainDateNone {
				return pos + 10
			}
		}

		// 5. Year-week: YYYY-Www (8 chars) or YYYYWww (7 chars)
		if len(rem) >= 8 && isDateSpanBoundary(s, pos+8) {
			if _, _, _, _, ok := parseYearISOWeek(rem[:8]); ok {
				return pos + 8
			}
		}
		if len(rem) >= 7 && isDateSpanBoundary(s, pos+7) {
			if _, _, _, _, ok := parseYearISOWeek(rem[:7]); ok {
				return pos + 7
			}
		}

		// 6. Year-quarter: YYYY-Qn (7 chars) or YYYYQn (6 chars)
		if len(rem) >= 7 && isDateSpanBoundary(s, pos+7) {
			if _, _, _, _, ok := parseYearQuarter(rem[:7]); ok {
				return pos + 7
			}
		}
		if len(rem) >= 6 && isDateSpanBoundary(s, pos+6) {
			if _, _, _, _, ok := parseYearQuarter(rem[:6]); ok {
				return pos + 6
			}
		}

		// 7. Delimited year-month: YYYY-MM / YYYY/MM / YYYY.MM (7 chars)
		if len(rem) >= 7 && isDateSpanBoundary(s, pos+7) {
			if _, _, _, ok := parseYearMonth(rem[:7]); ok {
				return pos + 7
			}
		}
		// Bare digit-only runs (6/8/10/13/16 digits) are NOT matched inside
		// untyped text keys so order numbers and bigint IDs are never treated
		// as dates.
	}

	return -1
}

func extractDateSpans(s string, dst []dateSpan) []dateSpan {
	n := len(s)
	for i := 0; i < n; {
		if end := scanDateSpanAt(s, i); end > i {
			dst = append(dst, dateSpan{start: i, end: end})
			i = end
			continue
		}
		i++
	}
	return dst
}

func isStandaloneCalendarPeriod(s string) bool {
	if _, _, _, ok := parseYearMonth(s); ok {
		return true
	}
	if _, _, _, _, ok := parseYearQuarter(s); ok {
		return true
	}
	if _, _, _, _, ok := parseYearISOWeek(s); ok {
		return true
	}
	if y, _, ok := parseCompactYearMonth(s); ok && y >= 2000 && y <= 2100 {
		return true
	}
	if y, _, ok := parseCompactYearWeek(s); ok && y >= 2000 && y <= 2100 {
		return true
	}
	if y, ok := parseCalendarYear(s); ok && y >= 2000 && y <= 2100 {
		return true
	}
	return false
}

// DiffersOnlyInDates reports whether recorded and live are distinct strings
// that are identical everywhere outside unambiguous date, time, or delimited
// calendar-period spans. Plain words, untyped bare numbers (order numbers,
// bigint IDs), and UUIDs always return false.
func DiffersOnlyInDates(recorded, live string) bool {
	return DiffersOnlyInDatesTyped(recorded, DateTypeUntyped, live, DateTypeUntyped, "")
}

// DiffersOnlyInDatesTyped behaves like DiffersOnlyInDates with caller-supplied
// DateValueTypes and fieldName (allowing typed epochs and compact YYYYMMDD on
// time-named fields while still rejecting untyped bare numbers).
func DiffersOnlyInDatesTyped(recorded string, recType DateValueType, live string, liveType DateValueType, fieldName string) bool {
	if recorded == "" || live == "" || recorded == live {
		return false
	}
	if len(recorded) > maxDateKeyLen || len(live) > maxDateKeyLen {
		return false
	}

	// 1. Standalone parsed instants / plain dates.
	pr := parseInstantTyped(recorded, recType, fieldName)
	pl := parseInstantTyped(live, liveType, fieldName)
	if pr.ok && pl.ok {
		return !SameUTCInstantTyped(recorded, recType, live, liveType, fieldName)
	}

	// 2. Standalone calendar periods (delimited YYYY-MM, YYYY-Www, YYYY-Qn;
	//    bare 4/6-digit periods only when time-named or explicitly typed).
	if isStandaloneCalendarPeriodTyped(recorded, recType, fieldName) &&
		isStandaloneCalendarPeriodTyped(live, liveType, fieldName) {
		return true
	}

	// 3. Standalone same-category English month or weekday names.
	if _, _, _, ok1 := parseEnglishMonthName(recorded); ok1 {
		if _, _, _, ok2 := parseEnglishMonthName(live); ok2 {
			return true
		}
		return false
	}
	if _, _, _, ok1 := parseEnglishWeekdayName(recorded); ok1 {
		if _, _, _, ok2 := parseEnglishWeekdayName(live); ok2 {
			return true
		}
		return false
	}

	// 4. Text keys containing embedded date/time/period spans: verify every
	//    non-date literal segment is byte-for-byte equal and at least one date
	//    span differs.
	var rBuf [8]dateSpan
	var lBuf [8]dateSpan
	rSpans := extractDateSpans(recorded, rBuf[:0])
	if len(rSpans) == 0 {
		return false
	}
	lSpans := extractDateSpans(live, lBuf[:0])
	if len(rSpans) != len(lSpans) {
		return false
	}
	rPrev, lPrev := 0, 0
	anyDiff := false
	for i := range rSpans {
		if recorded[rPrev:rSpans[i].start] != live[lPrev:lSpans[i].start] {
			return false
		}
		rs := recorded[rSpans[i].start:rSpans[i].end]
		ls := live[lSpans[i].start:lSpans[i].end]
		if rs != ls && !SameUTCInstant(rs, ls) {
			anyDiff = true
		}
		rPrev = rSpans[i].end
		lPrev = lSpans[i].end
	}
	if recorded[rPrev:] != live[lPrev:] {
		return false
	}
	return anyDiff
}

func isStandaloneCalendarPeriodTyped(s string, typ DateValueType, fieldName string) bool {
	if _, _, _, ok := parseYearMonth(s); ok {
		return true
	}
	if _, _, _, _, ok := parseYearQuarter(s); ok {
		return true
	}
	if _, _, _, _, ok := parseYearISOWeek(s); ok {
		return true
	}
	if typ == DateTypeTimeNamed || IsTimeNamedField(fieldName) {
		if y, _, ok := parseCompactYearMonth(s); ok && y >= 2000 && y <= 2100 {
			return true
		}
		if y, _, ok := parseCompactYearWeek(s); ok && y >= 2000 && y <= 2100 {
			return true
		}
		if y, ok := parseCalendarYear(s); ok && y >= 2000 && y <= 2100 {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Second-Round Date Memory (concurrency-safe, size-capped, per call kind)
// ---------------------------------------------------------------------------

type secondRoundMemKey struct {
	kind string
	key  string
}

// SecondRoundDateMemory remembers which recording served each exact live date
// tuple for a call kind during round 1 so round 2 calls with the exact same
// live date leaves serve the exact same recording when repeats are allowed.
// Entries are strictly capped (DefaultSecondRoundDateMemoryCap) with FIFO
// eviction and cleared via Reset at each new test set.
type SecondRoundDateMemory struct {
	mu      sync.RWMutex
	maxCap  int
	byKind  map[string]map[string]string
	order   []secondRoundMemKey
	entries int
}

// NewSecondRoundDateMemory creates an empty concurrency-safe
// SecondRoundDateMemory with DefaultSecondRoundDateMemoryCap.
func NewSecondRoundDateMemory() *SecondRoundDateMemory {
	return NewSecondRoundDateMemoryWithCap(DefaultSecondRoundDateMemoryCap)
}

// NewSecondRoundDateMemoryWithCap creates an empty concurrency-safe
// SecondRoundDateMemory capped at maxEntries (values <= 0 use default).
func NewSecondRoundDateMemoryWithCap(maxEntries int) *SecondRoundDateMemory {
	if maxEntries <= 0 {
		maxEntries = DefaultSecondRoundDateMemoryCap
	}
	return &SecondRoundDateMemory{
		maxCap: maxEntries,
		byKind: make(map[string]map[string]string),
	}
}

func canonicalLiveDateKey(liveValues []string) string {
	if len(liveValues) == 0 {
		return ""
	}
	if len(liveValues) == 1 {
		return canonicalSingleDateLeaf(liveValues[0])
	}
	var b strings.Builder
	for i, v := range liveValues {
		if i > 0 {
			b.WriteByte(0x1f)
		}
		b.WriteString(canonicalSingleDateLeaf(v))
	}
	return b.String()
}

func canonicalSingleDateLeaf(v string) string {
	p := parseInstantTyped(v, DateTypeUntyped, "")
	if !p.ok {
		return trimASCIIWhitespace(v)
	}
	if p.hasTime && !p.hasExplicit {
		return "n:" + p.t.Format("2006-01-02T15:04:05.999999999")
	}
	u := p.t.UTC()
	if !p.hasTime || isMidnightTime(u) {
		return "d:" + strconv.Itoa(calendarEpochDay(u))
	}
	return "t:" + strconv.FormatInt(u.UnixNano(), 10)
}

// Record stores liveValues -> mockName for callKind if not already recorded,
// evicting the oldest entry if the memory cap is reached.
func (m *SecondRoundDateMemory) Record(callKind string, liveValues []string, mockName string) {
	if m == nil || callKind == "" || mockName == "" || len(liveValues) == 0 {
		return
	}
	key := canonicalLiveDateKey(liveValues)
	m.mu.Lock()
	if m.byKind == nil {
		m.byKind = make(map[string]map[string]string)
	}
	capLimit := m.maxCap
	if capLimit <= 0 {
		capLimit = DefaultSecondRoundDateMemoryCap
	}
	km := m.byKind[callKind]
	if km == nil {
		km = make(map[string]string)
		m.byKind[callKind] = km
	}
	if _, exists := km[key]; !exists {
		for m.entries >= capLimit && len(m.order) > 0 {
			oldest := m.order[0]
			m.order = m.order[1:]
			if okm := m.byKind[oldest.kind]; okm != nil {
				if _, stillThere := okm[oldest.key]; stillThere {
					delete(okm, oldest.key)
					if len(okm) == 0 {
						delete(m.byKind, oldest.kind)
					}
					m.entries--
				}
			}
		}
		km = m.byKind[callKind]
		if km == nil {
			km = make(map[string]string)
			m.byKind[callKind] = km
		}
		km[key] = mockName
		m.order = append(m.order, secondRoundMemKey{kind: callKind, key: key})
		m.entries++
	}
	m.mu.Unlock()
}

// Lookup returns the recording name previously served for (callKind, liveValues).
func (m *SecondRoundDateMemory) Lookup(callKind string, liveValues []string) (string, bool) {
	if m == nil || callKind == "" || len(liveValues) == 0 {
		return "", false
	}
	key := canonicalLiveDateKey(liveValues)
	m.mu.RLock()
	var name string
	var ok bool
	if km := m.byKind[callKind]; km != nil {
		name, ok = km[key]
	}
	m.mu.RUnlock()
	return name, ok
}

// Reset clears all stored second-round entries (call at each new test set).
func (m *SecondRoundDateMemory) Reset() {
	if m == nil {
		return
	}
	m.mu.Lock()
	clear(m.byKind)
	m.order = nil
	m.entries = 0
	m.mu.Unlock()
}

// ResetKind clears all stored second-round entries for callKind.
func (m *SecondRoundDateMemory) ResetKind(callKind string) {
	if m == nil || callKind == "" {
		return
	}
	m.mu.Lock()
	if km := m.byKind[callKind]; km != nil {
		m.entries -= len(km)
		delete(m.byKind, callKind)
		if len(m.order) > 0 {
			kept := m.order[:0]
			for _, item := range m.order {
				if item.kind != callKind {
					kept = append(kept, item)
				}
			}
			m.order = kept
		}
	}
	m.mu.Unlock()
}

// Len returns the total number of remembered (callKind, liveDateKey) entries.
func (m *SecondRoundDateMemory) Len() int {
	if m == nil {
		return 0
	}
	m.mu.RLock()
	n := m.entries
	m.mu.RUnlock()
	return n
}

// ---------------------------------------------------------------------------
// Candidate Selection (Steps 1-4)
// ---------------------------------------------------------------------------

// DateSelectReason classifies which selection step chose (or refused) a
// recording in SelectDateCandidate.
type DateSelectReason string

const (
	DateSelectRefused           DateSelectReason = "refused"
	DateSelectInboundEqual      DateSelectReason = "inbound_equal"
	DateSelectEqual             DateSelectReason = "equal"
	DateSelectSameClockDistance DateSelectReason = "same_clock_distance"
	DateSelectUnusedDateOnly    DateSelectReason = "unused_date_only_fallback"
	DateSelectSecondRoundMemory DateSelectReason = "second_round_memory"
)

// DateNotice is a structured non-silent diagnostic emitted when candidate
// selection resolves an equal-vs-clock ambiguity or uses an unused own
// date-only fallback recording.
type DateNotice struct {
	Field    string
	Recorded string
	Live     string
	Reason   string
}

// DateCandidate describes a recorded candidate call passed to
// SelectDateCandidate.
type DateCandidate struct {
	Name             string
	RecordedOrder    int
	RecordedAt       time.Time
	Values           []string
	ValueTypes       []DateValueType
	NonDateMismatch  bool
	Own              bool
	Served           bool
	ServedLiveValues []string
}

// DateSelectRequest supplies the live call context for SelectDateCandidate.
//
// AllowRepeatServed controls whether an already-served recording may be
// repeated when no unserved matching recording remains. Callers MUST set
// AllowRepeatServed to the exact same repeat policy they apply when dates are
// equal (for example true for reads and for Generic writes that repeat used
// recordings, false where equal-date repeated writes are refused). A write
// differing only in dates therefore always receives the same verdict as the
// identical write with equal dates.
type DateSelectRequest struct {
	CallKind          string
	FieldName         string
	LiveValues        []string
	LiveValueTypes    []DateValueType
	Now               time.Time
	AllowRepeatServed bool
	InboundValues     []string
	IsInboundDate     func(live string) bool
	Options           Options
	Memory            *SecondRoundDateMemory
}

// DateSelectResult is returned by SelectDateCandidate.
type DateSelectResult struct {
	Matched               bool
	CandidateIndex        int
	CandidateName         string
	Reason                DateSelectReason
	AmbiguousEqualVsClock bool
	Notice                *DateNotice
}

// SelectDateCandidate selects the best matching recording among cands for req
// following the four-step date order:
//
//   - Step 1: Inbound request date (compared as UTC instant) -> equal wins
//     over same-clock-distance; if the equal recording was already served and
//     another date's recording is unused, the equal recording repeats (when
//     AllowRepeatServed is true) instead of stealing the other date's recording.
//   - Step 2: Equal OR SameClockDistance fits; earliest unserved fitting
//     recording in recorded order wins. When BOTH an unserved equal recording
//     and an unserved same-clock-distance recording exist, AmbiguousEqualVsClock
//     is set true with a non-silent Notice.
//   - Step 3: When an equal recording was already served to a different live
//     value differing only in dates/times (including embedded text-key dates),
//     OR when only own unserved recordings differing only in dates/times remain
//     (and this live value was not already served to another own recording),
//     serve the earliest unused own recording differing only in dates/times WITH
//     a non-silent Notice before repeating an already-served equal recording and
//     before a foreign test's recording may refuse it. Applies to dates/times
//     only (words, untyped numbers, and UUIDs stay untouched).
//   - Step 4: SecondRoundDateMemory (or exact equal repeat when
//     AllowRepeatServed is true). Writes differing only in dates receive the
//     exact same verdict as equal-date writes. Unknown round-2 dates stay
//     refused.
func SelectDateCandidate(cands []DateCandidate, req DateSelectRequest) DateSelectResult {
	refused := DateSelectResult{
		Matched:        false,
		CandidateIndex: -1,
		Reason:         DateSelectRefused,
	}
	if len(cands) == 0 || len(req.LiveValues) == 0 {
		return refused
	}

	now := req.Now
	if now.IsZero() {
		now = req.Options.Now
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	fieldName := req.FieldName
	if fieldName == "" {
		fieldName = req.Options.FieldName
	}
	evalOpts := req.Options
	evalOpts.FieldName = fieldName
	evalOpts.Now = now

	// Check whether any candidate belongs to the open test (Own == true).
	hasAnyOwn := false
	for i := range cands {
		if cands[i].Own {
			hasAnyOwn = true
			break
		}
	}

	// Detect candidate-set rounded grid step per leaf (e.g. 30m for four
	// half-hour slots where some candidates are at :00 and others at :30).
	var gridStepBuf [8]time.Duration
	var gridSteps []time.Duration
	if len(req.LiveValues) <= len(gridStepBuf) {
		gridSteps = gridStepBuf[:len(req.LiveValues)]
	} else {
		gridSteps = make([]time.Duration, len(req.LiveValues))
	}
	detectCandidateGridSteps(cands, len(req.LiveValues), fieldName, gridSteps)

	// Helper to compare recorded order (lower RecordedOrder wins, then earlier slice index).
	isEarlier := func(aIdx, bIdx int) bool {
		if bIdx < 0 {
			return true
		}
		ao, bo := cands[aIdx].RecordedOrder, cands[bIdx].RecordedOrder
		if ao != bo {
			return ao < bo
		}
		return aIdx < bIdx
	}

	remember := func(res DateSelectResult) DateSelectResult {
		if res.Matched && req.Memory != nil {
			req.Memory.Record(req.CallKind, req.LiveValues, res.CandidateName)
		}
		return res
	}

	// Step 1: Inbound request date (compared as UTC instant) -> equal wins.
	if hasInboundDateMatch(req, fieldName) {
		bestOwn := -1
		bestAny := -1
		bestServedOwn := -1
		bestServedAny := -1
		for i := range cands {
			c := &cands[i]
			if c.NonDateMismatch || len(c.Values) != len(req.LiveValues) {
				continue
			}
			if !valuesEqualAsDateOrInstantTyped(c.Values, c.ValueTypes, req.LiveValues, req.LiveValueTypes, fieldName) {
				continue
			}
			if !c.Served {
				if c.Own {
					if isEarlier(i, bestOwn) {
						bestOwn = i
					}
				} else if !hasAnyOwn && isEarlier(i, bestAny) {
					bestAny = i
				}
			} else {
				if c.Own {
					if isEarlier(i, bestServedOwn) {
						bestServedOwn = i
					}
				} else if !hasAnyOwn && isEarlier(i, bestServedAny) {
					bestServedAny = i
				}
			}
		}
		chosen := bestOwn
		if chosen < 0 {
			chosen = bestAny
		}
		if chosen >= 0 {
			return remember(DateSelectResult{
				Matched:        true,
				CandidateIndex: chosen,
				CandidateName:  cands[chosen].Name,
				Reason:         DateSelectInboundEqual,
			})
		}
		// Inbound date has no unserved equal recording: NEVER steal a different
		// date's unused recording; repeat the equal recording if repeats are
		// allowed (first via SecondRoundDateMemory, else the served equal match).
		if res := selectFromSecondRoundMemory(cands, req, refused); res.Matched {
			return res
		}
		if req.AllowRepeatServed {
			repeatIdx := bestServedOwn
			if repeatIdx < 0 {
				repeatIdx = bestServedAny
			}
			if repeatIdx >= 0 {
				return DateSelectResult{
					Matched:        true,
					CandidateIndex: repeatIdx,
					CandidateName:  cands[repeatIdx].Name,
					Reason:         DateSelectInboundEqual,
				}
			}
		}
		return refused
	}

	// Step 2: Equal OR SameClockDistance fits among unserved eligible
	// recordings (own recordings take precedence over foreign ones).
	firstOwnEqual := -1
	firstOwnClock := -1
	firstForeignEqual := -1
	firstForeignClock := -1
	equalServedToDifferentDate := false
	sameLiveAlreadyServedToOwn := false

	for i := range cands {
		c := &cands[i]
		if c.NonDateMismatch || len(c.Values) != len(req.LiveValues) {
			continue
		}
		eq := valuesEqualAsDateOrInstantTyped(c.Values, c.ValueTypes, req.LiveValues, req.LiveValueTypes, fieldName)
		if c.Served {
			if c.Own && len(c.ServedLiveValues) == len(req.LiveValues) {
				if valuesEqualAsDateOrInstantTyped(c.ServedLiveValues, req.LiveValueTypes, req.LiveValues, req.LiveValueTypes, fieldName) {
					sameLiveAlreadyServedToOwn = true
				} else if eq && valuesDifferOnlyInDatesTyped(c.ServedLiveValues, req.LiveValueTypes, req.LiveValues, req.LiveValueTypes, fieldName) {
					equalServedToDifferentDate = true
				}
			}
			continue
		}

		// Candidate is unserved.
		clk := false
		if !c.RecordedAt.IsZero() {
			clk = valuesMatchMovingClockTyped(c.Values, c.ValueTypes, req.LiveValues, req.LiveValueTypes, c.RecordedAt, now, gridSteps, evalOpts)
		}

		if c.Own {
			if eq && isEarlier(i, firstOwnEqual) {
				firstOwnEqual = i
			}
			if clk && isEarlier(i, firstOwnClock) {
				firstOwnClock = i
			}
		} else {
			if eq && isEarlier(i, firstForeignEqual) {
				firstForeignEqual = i
			}
			if clk && isEarlier(i, firstForeignClock) {
				firstForeignClock = i
			}
		}
	}

	// Also check SecondRoundDateMemory when a caller tracked round-1 serves
	// via req.Memory + c.Served without populating c.ServedLiveValues, so a
	// repeated round-1 live date never steals an unused sibling in Step 3.
	if !sameLiveAlreadyServedToOwn && req.Memory != nil {
		if prevName, ok := req.Memory.Lookup(req.CallKind, req.LiveValues); ok && prevName != "" {
			for i := range cands {
				if cands[i].Own && cands[i].Served && cands[i].Name == prevName {
					sameLiveAlreadyServedToOwn = true
					break
				}
			}
		}
	}

	// Step 2 resolution on own recordings (or non-own only when no own
	// candidates exist in the pool).
	eqIdx := firstOwnEqual
	clkIdx := firstOwnClock
	if !hasAnyOwn {
		eqIdx = firstForeignEqual
		clkIdx = firstForeignClock
	}
	if eqIdx >= 0 || clkIdx >= 0 {
		ambiguous := eqIdx >= 0 && clkIdx >= 0 && eqIdx != clkIdx
		chosen := eqIdx
		reason := DateSelectEqual
		if clkIdx >= 0 && (chosen < 0 || isEarlier(clkIdx, chosen)) {
			chosen = clkIdx
			reason = DateSelectSameClockDistance
		}
		res := DateSelectResult{
			Matched:               true,
			CandidateIndex:        chosen,
			CandidateName:         cands[chosen].Name,
			Reason:                reason,
			AmbiguousEqualVsClock: ambiguous,
		}
		if ambiguous {
			res.Notice = &DateNotice{
				Field:    fieldName,
				Recorded: joinValuesPreview(cands[chosen].Values),
				Live:     joinValuesPreview(req.LiveValues),
				Reason:   "ambiguous match: both an unserved equal recording and an unserved same-clock-distance recording exist; selected earliest in recorded order",
			}
		}
		return remember(res)
	}

	// Step 3: Unused own recording differing ONLY in dates/times.
	// Fires BEFORE repeating an already-served equal recording and BEFORE a
	// foreign test's recording may refuse/hijack it. Applies to dates/times
	// ONLY (words, untyped bare numbers, and UUIDs stay untouched because
	// DiffersOnlyInDatesTyped rejects them). Never let a repeated live date
	// steal an unused sibling recording with a different recorded date.
	if hasAnyOwn && !sameLiveAlreadyServedToOwn {
		bestUnusedDateOnly := -1
		for i := range cands {
			c := &cands[i]
			if !c.Own || c.Served || c.NonDateMismatch || len(c.Values) != len(req.LiveValues) {
				continue
			}
			if valuesDifferOnlyInDatesTyped(c.Values, c.ValueTypes, req.LiveValues, req.LiveValueTypes, fieldName) {
				if isEarlier(i, bestUnusedDateOnly) {
					bestUnusedDateOnly = i
				}
			}
		}
		if bestUnusedDateOnly >= 0 {
			noticeReason := "served earliest unused own recording differing only in dates/times"
			if equalServedToDifferentDate {
				noticeReason = "equal recording already served to a different date/time; served earliest unused own recording differing only in dates/times"
			}
			chosen := bestUnusedDateOnly
			return remember(DateSelectResult{
				Matched:        true,
				CandidateIndex: chosen,
				CandidateName:  cands[chosen].Name,
				Reason:         DateSelectUnusedDateOnly,
				Notice: &DateNotice{
					Field:    fieldName,
					Recorded: joinValuesPreview(cands[chosen].Values),
					Live:     joinValuesPreview(req.LiveValues),
					Reason:   noticeReason,
				},
			})
		}
	}

	// Step 4: SecondRoundDateMemory (or same-clock/date-only repeat of a served
	// recording when AllowRepeatServed is true — identical verdict for reads and
	// writes matching the caller's equal-date repeat rule).
	if res := selectFromSecondRoundMemory(cands, req, refused); res.Matched {
		return res
	}
	if req.AllowRepeatServed {
		// When a single recording was already served in round 1 with a moved
		// date (e.g. Generic Redis SET last_run <now1> followed by SET
		// last_run <now2>), give the moved-date repeat the same verdict as an
		// equal-date repeat: match an already-served own candidate at the same
		// clock distance (or differing only in dates when only one served
		// candidate exists).
		bestServedClock := -1
		servedDateOnlyCount := 0
		bestServedDateOnly := -1
		for i := range cands {
			c := &cands[i]
			if c.NonDateMismatch || !c.Served || len(c.Values) != len(req.LiveValues) {
				continue
			}
			if hasAnyOwn && !c.Own {
				continue
			}
			if valuesEqualAsDateOrInstantTyped(c.Values, c.ValueTypes, req.LiveValues, req.LiveValueTypes, fieldName) {
				if isEarlier(i, bestServedClock) {
					bestServedClock = i
				}
				continue
			}
			if !c.RecordedAt.IsZero() && valuesMatchMovingClockTyped(c.Values, c.ValueTypes, req.LiveValues, req.LiveValueTypes, c.RecordedAt, now, gridSteps, evalOpts) {
				if isEarlier(i, bestServedClock) {
					bestServedClock = i
				}
				continue
			}
			if valuesDifferOnlyInDatesTyped(c.Values, c.ValueTypes, req.LiveValues, req.LiveValueTypes, fieldName) {
				servedDateOnlyCount++
				if isEarlier(i, bestServedDateOnly) {
					bestServedDateOnly = i
				}
			}
		}
		if bestServedClock >= 0 {
			return DateSelectResult{
				Matched:        true,
				CandidateIndex: bestServedClock,
				CandidateName:  cands[bestServedClock].Name,
				Reason:         DateSelectSameClockDistance,
			}
		}
		if servedDateOnlyCount == 1 && bestServedDateOnly >= 0 && len(cands) == 1 {
			return DateSelectResult{
				Matched:        true,
				CandidateIndex: bestServedDateOnly,
				CandidateName:  cands[bestServedDateOnly].Name,
				Reason:         DateSelectUnusedDateOnly,
				Notice: &DateNotice{
					Field:    fieldName,
					Recorded: joinValuesPreview(cands[bestServedDateOnly].Values),
					Live:     joinValuesPreview(req.LiveValues),
					Reason:   "repeated single recording differing only in dates/times under repeat-allowed policy",
				},
			}
		}
	}
	return refused
}

func selectFromSecondRoundMemory(cands []DateCandidate, req DateSelectRequest, refused DateSelectResult) DateSelectResult {
	if !req.AllowRepeatServed || req.Memory == nil {
		return refused
	}
	mockName, ok := req.Memory.Lookup(req.CallKind, req.LiveValues)
	if !ok || mockName == "" {
		return refused
	}
	for i := range cands {
		if !cands[i].NonDateMismatch && cands[i].Name == mockName {
			return DateSelectResult{
				Matched:        true,
				CandidateIndex: i,
				CandidateName:  mockName,
				Reason:         DateSelectSecondRoundMemory,
			}
		}
	}
	return refused
}

func typeAt(types []DateValueType, i int) DateValueType {
	if i >= 0 && i < len(types) {
		return types[i]
	}
	return DateTypeUntyped
}

func hasInboundDateMatch(req DateSelectRequest, fieldName string) bool {
	if req.IsInboundDate == nil && len(req.InboundValues) == 0 {
		return false
	}
	for idx, lv := range req.LiveValues {
		lt := typeAt(req.LiveValueTypes, idx)
		if req.IsInboundDate != nil && req.IsInboundDate(lv) {
			return true
		}
		for _, inb := range req.InboundValues {
			if lv == inb || SameUTCInstantTyped(lv, lt, inb, DateTypeUntyped, fieldName) {
				return true
			}
		}
		// Check embedded date spans inside text keys against inbound values.
		var spanBuf [4]dateSpan
		spans := extractDateSpans(lv, spanBuf[:0])
		for _, sp := range spans {
			sub := lv[sp.start:sp.end]
			if req.IsInboundDate != nil && req.IsInboundDate(sub) {
				return true
			}
			for _, inb := range req.InboundValues {
				if sub == inb || SameUTCInstant(sub, inb) {
					return true
				}
			}
		}
	}
	return false
}

func valuesEqualAsDateOrInstantTyped(a []string, aTypes []DateValueType, b []string, bTypes []DateValueType, fieldName string) bool {
	if len(a) != len(b) || len(a) == 0 {
		return false
	}
	for i := range a {
		if a[i] == b[i] {
			continue
		}
		if SameUTCInstantTyped(a[i], typeAt(aTypes, i), b[i], typeAt(bTypes, i), fieldName) {
			continue
		}
		return false
	}
	return true
}

func valuesDifferOnlyInDatesTyped(a []string, aTypes []DateValueType, b []string, bTypes []DateValueType, fieldName string) bool {
	if len(a) != len(b) || len(a) == 0 {
		return false
	}
	anyDiff := false
	for i := range a {
		at := typeAt(aTypes, i)
		bt := typeAt(bTypes, i)
		if a[i] == b[i] || SameUTCInstantTyped(a[i], at, b[i], bt, fieldName) {
			continue
		}
		if !DiffersOnlyInDatesTyped(a[i], at, b[i], bt, fieldName) {
			return false
		}
		anyDiff = true
	}
	return anyDiff
}

func valuesMatchMovingClockTyped(recVals []string, recTypes []DateValueType, liveVals []string, liveTypes []DateValueType, recAt, now time.Time, gridSteps []time.Duration, opts Options) bool {
	if len(recVals) != len(liveVals) || len(recVals) == 0 {
		return false
	}
	for i := range recVals {
		var step time.Duration
		if i < len(gridSteps) {
			step = gridSteps[i]
		}
		res := evaluateMovingTimeTypedInternal(recVals[i], typeAt(recTypes, i), liveVals[i], typeAt(liveTypes, i), recAt, now, step, opts, true)
		if res.Confirmed {
			continue
		}
		// Support embedded date/time/period spans inside text keys (e.g.
		// "visits:2026-12-24" vs "visits:2026-12-25").
		if textKeyMatchesMovingClock(recVals[i], liveVals[i], recAt, now, step, opts) {
			continue
		}
		return false
	}
	return true
}

func textKeyMatchesMovingClock(recorded, live string, recAt, now time.Time, forcedStep time.Duration, opts Options) bool {
	if recorded == "" || live == "" || len(recorded) > maxDateKeyLen || len(live) > maxDateKeyLen {
		return false
	}
	var rBuf [8]dateSpan
	var lBuf [8]dateSpan
	rSpans := extractDateSpans(recorded, rBuf[:0])
	if len(rSpans) == 0 {
		return false
	}
	lSpans := extractDateSpans(live, lBuf[:0])
	if len(rSpans) != len(lSpans) {
		return false
	}
	rPrev, lPrev := 0, 0
	for i := range rSpans {
		if recorded[rPrev:rSpans[i].start] != live[lPrev:lSpans[i].start] {
			return false
		}
		rs := recorded[rSpans[i].start:rSpans[i].end]
		ls := live[lSpans[i].start:lSpans[i].end]
		res := evaluateMovingTimeInternal(rs, ls, recAt, now, forcedStep, opts)
		if !res.Confirmed {
			return false
		}
		rPrev = rSpans[i].end
		lPrev = lSpans[i].end
	}
	return recorded[rPrev:] == live[lPrev:]
}

func detectCandidateGridSteps(cands []DateCandidate, nVals int, fieldName string, out []time.Duration) {
	if len(cands) < 2 {
		return
	}
	for vi := 0; vi < nVals; vi++ {
		var commonStep time.Duration
		allRoundedDateTime := true
		distinctCount := 0
		firstVal := ""
		for ci := range cands {
			if cands[ci].NonDateMismatch || len(cands[ci].Values) <= vi {
				continue
			}
			v := cands[ci].Values[vi]
			p := parseInstantTyped(v, typeAt(cands[ci].ValueTypes, vi), fieldName)
			if !p.ok || !p.hasTime {
				allRoundedDateTime = false
				break
			}
			if firstVal == "" {
				firstVal = v
				distinctCount = 1
			} else if v != firstVal {
				distinctCount++
			}
			loc := time.UTC
			if p.hasExplicit && p.zoneOffSec != 0 {
				loc = p.t.Location()
			}
			tIn := p.t.In(loc)
			if commonStep == 0 {
				for _, s := range movingTimeSteps {
					if isAlignedToStepInLoc(tIn, s) {
						commonStep = s
						break
					}
				}
				if commonStep == 0 {
					allRoundedDateTime = false
					break
				}
			} else {
				// Narrow commonStep to the coarsest step <= commonStep that
				// also divides tIn.
				narrowed := time.Duration(0)
				for _, s := range movingTimeSteps {
					if s > commonStep {
						continue
					}
					if isAlignedToStepInLoc(tIn, s) {
						narrowed = s
						break
					}
				}
				if narrowed == 0 {
					allRoundedDateTime = false
					break
				}
				commonStep = narrowed
			}
		}
		if allRoundedDateTime && distinctCount >= 2 && commonStep > 0 && commonStep < 24*time.Hour {
			out[vi] = commonStep
		}
	}
}

func joinValuesPreview(vals []string) string {
	if len(vals) == 0 {
		return ""
	}
	if len(vals) == 1 {
		return previewValue(vals[0])
	}
	return previewValue(strings.Join(vals, ", "))
}
