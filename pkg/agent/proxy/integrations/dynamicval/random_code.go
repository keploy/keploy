package dynamicval

import "time"

const (
	// MinRandomCodeColumnRecordings is the minimum number of distinct
	// recordings of the same call required before a column of equal-length,
	// same-alphabet unknown values can be judged as a per-run random code.
	MinRandomCodeColumnRecordings = 3

	// MinRandomCodeColumnLen is the minimum byte length of a per-run random
	// code in its own column.
	MinRandomCodeColumnLen = 4

	// MaxRandomCodeColumnLen bounds per-value scanning to avoid unbounded work
	// on long text or blob columns.
	MaxRandomCodeColumnLen = MaxOpaqueTokenLen

	// RandomCodeColumnReason is the non-empty notice reason returned alongside
	// VerdictUnclear when a write matches a random-code column.
	RandomCodeColumnReason = "random code column"
)

type randomCodeAlphaMask uint8

const (
	randomCodeAlphaDigit randomCodeAlphaMask = 1 << 0
	randomCodeAlphaLower randomCodeAlphaMask = 1 << 1
	randomCodeAlphaUpper randomCodeAlphaMask = 1 << 2
	randomCodeAlphaAnyLetter                 = randomCodeAlphaLower | randomCodeAlphaUpper
)

// randomCodeCharMask returns the ASCII alphanumeric character-class mask of s,
// or 0 if s is empty or contains any byte outside [0-9a-zA-Z].
func randomCodeCharMask(s string) randomCodeAlphaMask {
	if len(s) == 0 {
		return 0
	}
	var mask randomCodeAlphaMask
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			mask |= randomCodeAlphaDigit
		case c >= 'a' && c <= 'z':
			mask |= randomCodeAlphaLower
		case c >= 'A' && c <= 'Z':
			mask |= randomCodeAlphaUpper
		default:
			return 0
		}
	}
	return mask
}

func isInboundFieldVal(opts Options, v string) bool {
	return opts.FieldName != "" && opts.IsInboundFieldValue != nil && opts.IsInboundFieldValue(opts.FieldName, v)
}

func isDisqualifiedRecordedCode(opts Options, v string) bool {
	if isValidIBAN(v) {
		return true
	}
	if isKnownRec(opts, v) || isAnsweredBeforeRec(opts, v) || isInboundFieldVal(opts, v) {
		return true
	}
	return false
}

func isDisqualifiedLiveCode(opts Options, v string) bool {
	if isValidIBAN(v) {
		return true
	}
	if isKnownLive(opts, v) || isInboundFieldVal(opts, v) {
		return true
	}
	return false
}

// MatchRandomCodeColumnVerdict evaluates whether a differing value in its own
// column on a write call qualifies as a per-run random code (letters only, or
// digits and letters across the column) and therefore returns VerdictUnclear
// instead of VerdictDifferent.
//
// It returns (VerdictUnclear, RandomCodeColumnReason) ONLY when ALL of the
// following hold:
//  1. isWrite is true (reads always return VerdictDifferent).
//  2. The origin index is complete (!opts.IndexIncomplete) and opts.FieldName
//     is not a denied digest/hash/IBAN field name.
//  3. There are at least MinRandomCodeColumnRecordings (3) recorded values for
//     this column across recordings of this call.
//  4. Every recorded value is pairwise distinct (no repeated value in the
//     column across recordings).
//  5. None of the recorded values is known (opts.IsKnownValue,
//     opts.WasAnsweredBefore, opts.IsInboundFieldValue) or a valid IBAN, and
//     live is not known (opts.IsKnownValue, opts.IsKnownRecordedValue,
//     opts.SeenClear, opts.IsInboundFieldValue), not a valid IBAN, and not
//     equal to any recorded value.
//  6. Every recorded value AND live have the exact same length in
//     [MinRandomCodeColumnLen, MaxRandomCodeColumnLen] (4..256), consist
//     solely of ASCII letters and/or digits, include at least one letter across
//     the recorded column (pure-digit columns stay VerdictDifferent), and live
//     uses only character classes present in the recorded column's alphabet.
//
// Otherwise it returns (VerdictDifferent, "").
//
// For hot loops with many writes against the same call shape, prefer
// PrepareRandomCodeColumn once per call shape and RandomCodeColumn.MatchLive
// per live write.
func MatchRandomCodeColumnVerdict(isWrite bool, recordedValues []string, live string, opts Options) (Verdict, string) {
	if !isWrite || opts.IndexIncomplete || isDeniedDigestFieldName(opts.FieldName) {
		return VerdictDifferent, ""
	}
	if len(recordedValues) < MinRandomCodeColumnRecordings {
		return VerdictDifferent, ""
	}
	codeLen := len(live)
	if codeLen < MinRandomCodeColumnLen || codeLen > MaxRandomCodeColumnLen {
		return VerdictDifferent, ""
	}
	liveMask := randomCodeCharMask(live)
	if liveMask == 0 || isDisqualifiedLiveCode(opts, live) {
		return VerdictDifferent, ""
	}

	var recUnion randomCodeAlphaMask
	var seen map[string]struct{}
	if len(recordedValues) > 16 {
		seen = make(map[string]struct{}, len(recordedValues))
	}

	for i, r := range recordedValues {
		if len(r) != codeLen || r == live {
			return VerdictDifferent, ""
		}
		rMask := randomCodeCharMask(r)
		if rMask == 0 {
			return VerdictDifferent, ""
		}
		if seen != nil {
			if _, dup := seen[r]; dup {
				return VerdictDifferent, ""
			}
			seen[r] = struct{}{}
		} else {
			for j := 0; j < i; j++ {
				if recordedValues[j] == r {
					return VerdictDifferent, ""
				}
			}
		}
		if isDisqualifiedRecordedCode(opts, r) {
			return VerdictDifferent, ""
		}
		recUnion |= rMask
	}

	if recUnion&randomCodeAlphaAnyLetter == 0 {
		return VerdictDifferent, ""
	}
	if liveMask&^recUnion != 0 {
		return VerdictDifferent, ""
	}
	return VerdictUnclear, RandomCodeColumnReason
}

// RandomCodeColumn is an immutable, pre-validated summary of a single column's
// recorded values across all recordings of one call. Building it once via
// PrepareRandomCodeColumn lets callers judge each live write via MatchLive in
// O(1) time with zero heap allocations and safe concurrent access.
type RandomCodeColumn struct {
	valid                 bool
	codeLen               int
	recUnion              randomCodeAlphaMask
	recorded              map[string]struct{}
	checkedKnown          bool
	checkedAnsweredBefore bool
	prepRecordedAt        time.Time
	checkedInboundField   bool
	prepFieldName         string
}

// PrepareRandomCodeColumn validates recordedValues once against all
// recorded-side rules of MatchRandomCodeColumnVerdict and returns an immutable
// RandomCodeColumn for fast repeated MatchLive calls.
//
// Because opts.IsKnownValue is evaluated on recordedValues during preparation,
// a RandomCodeColumn prepared with a non-nil opts.IsKnownValue is scoped to
// that origin index (re-prepare when the open test's inbound request changes,
// or prepare with nil opts.IsKnownValue and supply opts to MatchLive).
func PrepareRandomCodeColumn(recordedValues []string, opts Options) RandomCodeColumn {
	if opts.IndexIncomplete || isDeniedDigestFieldName(opts.FieldName) {
		return RandomCodeColumn{}
	}
	if len(recordedValues) < MinRandomCodeColumnRecordings {
		return RandomCodeColumn{}
	}
	codeLen := len(recordedValues[0])
	if codeLen < MinRandomCodeColumnLen || codeLen > MaxRandomCodeColumnLen {
		return RandomCodeColumn{}
	}

	seen := make(map[string]struct{}, len(recordedValues))
	var recUnion randomCodeAlphaMask
	for _, r := range recordedValues {
		if len(r) != codeLen {
			return RandomCodeColumn{}
		}
		rMask := randomCodeCharMask(r)
		if rMask == 0 {
			return RandomCodeColumn{}
		}
		if _, dup := seen[r]; dup {
			return RandomCodeColumn{}
		}
		if isDisqualifiedRecordedCode(opts, r) {
			return RandomCodeColumn{}
		}
		seen[r] = struct{}{}
		recUnion |= rMask
	}
	if recUnion&randomCodeAlphaAnyLetter == 0 {
		return RandomCodeColumn{}
	}

	return RandomCodeColumn{
		valid:                 true,
		codeLen:               codeLen,
		recUnion:              recUnion,
		recorded:              seen,
		checkedKnown:          opts.IsKnownValue != nil,
		checkedAnsweredBefore: opts.WasAnsweredBefore != nil && !opts.RecordedAt.IsZero(),
		prepRecordedAt:        opts.RecordedAt,
		checkedInboundField:   opts.FieldName != "" && opts.IsInboundFieldValue != nil,
		prepFieldName:         opts.FieldName,
	}
}

// Valid reports whether the recorded column satisfied all recorded-side
// preconditions for random-code matching.
func (c RandomCodeColumn) Valid() bool {
	return c.valid
}

// MatchLive checks a single live value against a prepared RandomCodeColumn.
// It enforces identical semantics to MatchRandomCodeColumnVerdict and is safe
// for concurrent use from multiple goroutines.
func (c RandomCodeColumn) MatchLive(isWrite bool, live string, opts Options) (Verdict, string) {
	if !c.valid || !isWrite || opts.IndexIncomplete || isDeniedDigestFieldName(opts.FieldName) {
		return VerdictDifferent, ""
	}
	if len(live) != c.codeLen {
		return VerdictDifferent, ""
	}
	liveMask := randomCodeCharMask(live)
	if liveMask == 0 || liveMask&^c.recUnion != 0 {
		return VerdictDifferent, ""
	}
	if _, inRecorded := c.recorded[live]; inRecorded {
		return VerdictDifferent, ""
	}
	if isDisqualifiedLiveCode(opts, live) {
		return VerdictDifferent, ""
	}

	// If PrepareRandomCodeColumn was called without one of the recorded-side
	// origin hooks (e.g. shape-only preparation cached before the test's
	// KnownSet was available, or a later RecordedAt / different FieldName),
	// verify the missing hook against c.recorded rather than silently skipping
	// the "no known recorded value" precondition.
	needKnown := !c.checkedKnown && opts.IsKnownValue != nil
	needAnsweredBefore := opts.WasAnsweredBefore != nil && !opts.RecordedAt.IsZero() &&
		(!c.checkedAnsweredBefore || opts.RecordedAt.After(c.prepRecordedAt))
	needInboundField := opts.FieldName != "" && opts.IsInboundFieldValue != nil &&
		(!c.checkedInboundField || opts.FieldName != c.prepFieldName)
	if needKnown || needAnsweredBefore || needInboundField {
		for r := range c.recorded {
			if needKnown && isKnownRec(opts, r) {
				return VerdictDifferent, ""
			}
			if needAnsweredBefore && isAnsweredBeforeRec(opts, r) {
				return VerdictDifferent, ""
			}
			if needInboundField && isInboundFieldVal(opts, r) {
				return VerdictDifferent, ""
			}
		}
	}

	return VerdictUnclear, RandomCodeColumnReason
}
