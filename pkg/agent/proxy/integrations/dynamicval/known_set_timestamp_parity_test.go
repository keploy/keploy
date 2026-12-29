package dynamicval

import (
	"math/rand"
	"strings"
	"testing"
	"time"
)

// referenceIsTimestampOrDateToken is the pre-optimization full-path decision
// logic (no digit-less fast-reject and standard strings.ToLower), used to prove
// bit-for-bit parity against isTimestampOrDateToken across adversarial and
// random inputs (Q17 fast == full).
func referenceIsTimestampOrDateToken(tok string) bool {
	if isKnownSetSkippedDate(tok) {
		return true
	}
	if _, _, _, ok := parseYearMonth(tok); ok {
		return true
	}
	if _, _, _, _, ok := parseYearQuarter(tok); ok {
		return true
	}
	if _, _, _, _, ok := parseYearISOWeek(tok); ok {
		return true
	}
	refMonth := func(s string) bool {
		if len(s) < 3 || len(s) > 9 {
			return false
		}
		switch strings.ToLower(s) {
		case "jan", "feb", "mar", "apr", "may", "jun",
			"jul", "aug", "sep", "oct", "nov", "dec",
			"january", "february", "march", "april", "june", "july",
			"august", "september", "october", "november", "december":
			return true
		default:
			return false
		}
	}
	refWeekday := func(s string) bool {
		if len(s) < 3 || len(s) > 9 {
			return false
		}
		switch strings.ToLower(s) {
		case "sun", "mon", "tue", "wed", "thu", "fri", "sat",
			"sunday", "monday", "tuesday", "wednesday", "thursday", "friday", "saturday":
			return true
		default:
			return false
		}
	}
	if refMonth(tok) || refWeekday(tok) || isBareCalendarYear(tok) {
		return true
	}
	_, fmtKind := parseTimestamp(tok, time.UTC)
	return fmtKind != tsFormatNone && fmtKind != tsFormatUnixNano
}

// TestIsTimestampOrDateToken_FastMatchesFullOn10kRandomAndAdversarialTokens
// verifies that the digit-less fast-reject and stack ASCII lowercase in
// isTimestampOrDateToken return the exact same boolean as the full parser path
// on 10,000 deterministic random and edge-case tokens.
func TestIsTimestampOrDateToken_FastMatchesFullOn10kRandomAndAdversarialTokens(t *testing.T) {
	corpus := []string{
		"", "a", "ab", "jan", "JAN", "Jan", "January", "JANUARY", "september", "WEDNESDAY",
		"sun", "SUN", "sat", "thursday", "septemberx", "mar\u00e9", "m\u00e4rz", "J\u0130N",
		"\u015eubat", "Aral\u0131k", "\u0130stanbul", "May\u0131s", "Fr\u0130day", "Apr\u0130l",
		"2026", "2026-12", "2026-Q4", "2026-W52", "2026-12-27", "2026/12/27",
		"2026-12-27T10:00:00Z", "Sun, 27 Dec 2026 10:00:00 GMT", "1798368070",
		"find", "filter", "_id", "$numberInt", "singleBatch", "shop.own", "firstBatch",
		"cursor", "lsid", "uuid-abcdef-ghijkl", "now", "today", "yesterday", "tomorrow",
		"Q1", "W1", "UTC", "GMT", "IST", "T", "Z", "---", "///", ":::",
		"   jan   ", "jan.", "jan-feb", "Mon,", "december ",
	}
	for _, tok := range corpus {
		got := isTimestampOrDateToken(tok)
		want := referenceIsTimestampOrDateToken(tok)
		if got != want {
			t.Fatalf("corpus token %q: isTimestampOrDateToken=%v, reference=%v", tok, got, want)
		}
	}
	// Verify bytes >= 0x80 fall back to strings.ToLower verbatim (Turkish words).
	for _, trWord := range []string{"\u015eubat", "Aral\u0131k", "\u0130stanbul"} {
		var buf [9]byte
		got, ok := asciiLowerShort(trWord, &buf)
		want := strings.ToLower(trWord)
		if !ok || got != want {
			t.Fatalf("asciiLowerShort(%q) = (%q, %v), want (%q, true)", trWord, got, ok, want)
		}
	}

	rng := rand.New(rand.NewSource(20261227))
	alphaNoDigit := "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ-_/.:$ @#[]{},+()~"
	alphaWithDigit := alphaNoDigit + "0123456789"
	unicodeSamples := []rune{'a', 'A', 'z', 'Z', '0', '9', '-', '/', ':', '.', ' ', '\u00df', '\u0130', '\u0131', '\u00e9', '\u03c3', '\u2603'}

	for i := 0; i < 10000; i++ {
		var tok string
		switch i % 4 {
		case 0: // purely digit-less ASCII (length 0..14)
			n := rng.Intn(15)
			buf := make([]byte, n)
			for j := range buf {
				buf[j] = alphaNoDigit[rng.Intn(len(alphaNoDigit))]
			}
			tok = string(buf)
		case 1: // mixed ASCII with digits (length 1..28)
			n := 1 + rng.Intn(28)
			buf := make([]byte, n)
			for j := range buf {
				buf[j] = alphaWithDigit[rng.Intn(len(alphaWithDigit))]
			}
			tok = string(buf)
		case 2: // mixed-case mutations of month/weekday prefixes
			base := corpus[rng.Intn(len(corpus))]
			b := []byte(base)
			if len(b) > 0 {
				idx := rng.Intn(len(b))
				if rng.Intn(2) == 0 {
					b[idx] ^= 0x20
				} else {
					b[idx] = alphaWithDigit[rng.Intn(len(alphaWithDigit))]
				}
			}
			tok = string(b)
		default: // Unicode / non-ASCII edge cases
			n := 1 + rng.Intn(12)
			rs := make([]rune, n)
			for j := range rs {
				rs[j] = unicodeSamples[rng.Intn(len(unicodeSamples))]
			}
			tok = string(rs)
		}
		got := isTimestampOrDateToken(tok)
		want := referenceIsTimestampOrDateToken(tok)
		if got != want {
			t.Fatalf("random[%d] token %q: isTimestampOrDateToken=%v, reference=%v", i, tok, got, want)
		}
	}
}
