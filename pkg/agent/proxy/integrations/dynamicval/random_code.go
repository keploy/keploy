package dynamicval

import "strings"

const (
	// MinRandomCodeColumnRecordings is the minimum number of distinct
	// recordings of the same call required before a column of equal-length,
	// same-alphabet unknown values (with digits) can be judged as a per-run
	// random code. Letters-only columns require at least 6 recordings.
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

	// minLettersOnlyRandomCodeRecordings is the stricter recording floor for
	// columns with zero digits across all recorded values so 3-5 same-length
	// status words ("open", "done", "paid") stay VerdictDifferent.
	minLettersOnlyRandomCodeRecordings = 6

	// minRecordingsForRandomCodeRepeats is the recording count at which at
	// least 90% distinct values (at most n/10 repeats) are required; below
	// this count every recorded value must be distinct.
	minRecordingsForRandomCodeRepeats = 20
)

func maxRandomCodeRepeats(n int) int {
	if n < minRecordingsForRandomCodeRepeats {
		return 0
	}
	return n / 10
}

type randomCodeAlphaMask uint8

const (
	randomCodeAlphaDigit       randomCodeAlphaMask = 1 << 0 // 0-9
	randomCodeAlphaLowerHex    randomCodeAlphaMask = 1 << 1 // a-f
	randomCodeAlphaLowerNonHex randomCodeAlphaMask = 1 << 2 // g-z
	randomCodeAlphaUpperHex    randomCodeAlphaMask = 1 << 3 // A-F
	randomCodeAlphaUpperNonHex randomCodeAlphaMask = 1 << 4 // G-Z

	randomCodeAlphaLower     = randomCodeAlphaLowerHex | randomCodeAlphaLowerNonHex
	randomCodeAlphaUpper     = randomCodeAlphaUpperHex | randomCodeAlphaUpperNonHex
	randomCodeAlphaAnyLetter = randomCodeAlphaLower | randomCodeAlphaUpper
	randomCodeAlphaNonHex    = randomCodeAlphaLowerNonHex | randomCodeAlphaUpperNonHex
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
		case c >= 'a' && c <= 'f':
			mask |= randomCodeAlphaLowerHex
		case c >= 'g' && c <= 'z':
			mask |= randomCodeAlphaLowerNonHex
		case c >= 'A' && c <= 'F':
			mask |= randomCodeAlphaUpperHex
		case c >= 'G' && c <= 'Z':
			mask |= randomCodeAlphaUpperNonHex
		default:
			return 0
		}
	}
	return mask
}

// allowedRandomCodeLiveMask derives the set of character classes permitted in
// the live value from the union mask observed across all recorded values:
//   - Letters-only columns (no digits) expand hex/non-hex letters within each
//     observed letter case so [a-z], [A-Z], and [A-Za-z] columns never narrow
//     accidentally to [a-f] or [A-F].
//   - Hex columns (digits + only [a-f] and/or [A-F], zero non-hex letters) keep
//     hex-only letters so non-hex words such as "active" or "ACTIVE" are refused
//     against hex codes.
//   - Alphanumeric columns with any non-hex letter expand every observed letter
//     case to full [a-z] / [A-Z] so small base36/base62 samples never narrow
//     one case to hex accidentally.
//   - Pure-digit columns stay digits-only (and require an allow-listed numeric
//     column/field name).
func allowedRandomCodeLiveMask(recUnion randomCodeAlphaMask) randomCodeAlphaMask {
	allowed := recUnion
	if recUnion&randomCodeAlphaDigit == 0 || recUnion&randomCodeAlphaNonHex != 0 {
		if recUnion&randomCodeAlphaLower != 0 {
			allowed |= randomCodeAlphaLower
		}
		if recUnion&randomCodeAlphaUpper != 0 {
			allowed |= randomCodeAlphaUpper
		}
	}
	return allowed
}

func isStrictTitleCaseWord(s string) bool {
	if len(s) < 2 || s[0] < 'A' || s[0] > 'Z' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < 'a' || s[i] > 'z' {
			return false
		}
	}
	return true
}

// lastIdentifierWord returns the final word of s using the same word
// boundaries as splitIdentifierWords, with zero heap allocations.
func lastIdentifierWord(s string) string {
	lastStart, lastEnd := 0, 0
	curStart := -1
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '_' || c == '-' || c == '.' || c == ':' || c == '/' || c == ' ':
			if curStart >= 0 {
				lastStart, lastEnd = curStart, i
				curStart = -1
			}
		case c >= 'A' && c <= 'Z':
			if curStart >= 0 {
				prev := s[i-1]
				nextLower := i+1 < len(s) && s[i+1] >= 'a' && s[i+1] <= 'z'
				if (prev >= 'a' && prev <= 'z') || (prev >= '0' && prev <= '9') || (prev >= 'A' && prev <= 'Z' && nextLower) {
					lastStart, lastEnd = curStart, i
					curStart = i
				}
			} else {
				curStart = i
			}
		case (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9'):
			if curStart < 0 {
				curStart = i
			}
		default:
			if curStart >= 0 {
				lastStart, lastEnd = curStart, i
				curStart = -1
			}
		}
	}
	if curStart >= 0 {
		lastStart, lastEnd = curStart, len(s)
	}
	return s[lastStart:lastEnd]
}

// unquoteSimpleIdent strips one matching pair of SQL identifier quotes
// (`...`, "...", or [...]) without heap allocation when there are no doubled
// inner quotes.
func unquoteSimpleIdent(s string) (string, bool) {
	if len(s) < 3 {
		return s, false
	}
	var closeCh byte
	switch s[0] {
	case '`':
		closeCh = '`'
	case '"':
		closeCh = '"'
	case '[':
		closeCh = ']'
	default:
		return s, false
	}
	if s[len(s)-1] != closeCh {
		return s, false
	}
	inner := s[1 : len(s)-1]
	if strings.IndexByte(inner, closeCh) >= 0 {
		return unquoteSQLIdent(s)
	}
	return inner, true
}

func isASCIIAllDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// extractNumericCodeLeaf extracts the leaf identifier segment of fieldName
// without heap allocations, supporting SQL quotes (`...`, "...", [...]),
// dotted/slashed/colon paths, numeric array indices (order_no[0],
// items[0].device_serial), and bracketed form fields (order[order_no],
// items[0][order_no]). Malformed/unbalanced brackets or path delimiters inside
// brackets return ("", false).
func extractNumericCodeLeaf(s string) (string, bool) {
	depth := 0
	lastDelim := -1
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '[':
			depth++
		case ']':
			depth--
			if depth < 0 {
				return "", false
			}
		case '.', '/', ':':
			if depth == 0 {
				lastDelim = i
			}
		}
	}
	if depth != 0 {
		return "", false
	}

	leaf := s
	if lastDelim >= 0 {
		if lastDelim+1 >= len(s) {
			return "", false
		}
		leaf = strings.TrimSpace(s[lastDelim+1:])
	}
	if leaf == "" {
		return "", false
	}

	if unq, ok := unquoteSimpleIdent(leaf); ok {
		if strings.ContainsAny(unq, "./:[]") {
			return "", false
		}
		return strings.TrimSpace(unq), true
	}

	// Handle trailing bracket segments: strip numeric or empty array indices
	// such as order_no[0] / order_no[], or unwrap bracketed form keys such as
	// order[order_no] / items[0][order_no].
	for len(leaf) > 0 && leaf[len(leaf)-1] == ']' {
		openIdx := strings.LastIndexByte(leaf, '[')
		if openIdx <= 0 {
			return "", false
		}
		rawInner := leaf[openIdx+1 : len(leaf)-1]
		if rawInner == "" {
			leaf = strings.TrimSpace(leaf[:openIdx])
			continue
		}
		inner := strings.TrimSpace(rawInner)
		if inner == "" || strings.ContainsAny(inner, "./:[]") {
			return "", false
		}
		if isASCIIAllDigits(inner) {
			leaf = strings.TrimSpace(leaf[:openIdx])
			continue
		}
		return inner, true
	}
	if strings.IndexByte(leaf, '[') >= 0 || strings.IndexByte(leaf, ']') >= 0 {
		return "", false
	}
	return leaf, true
}

// isAllowedNumericRandomCodeFieldName reports whether fieldName authorizes a
// digits-only random-code column (digits on both recorded and live sides):
// either the column/field name is exact "id" (unqualified, optional SQL
// quotes) OR its final identifier word is one of:
// no, nr, num, number, ref, reference, code, otp, pin, serial.
//
// Composite *_id names (e.g. customer_id, customerId, customer.id, order[id],
// _id), quantities/amounts (total, amount, price, qty, count, balance, status),
// and empty/unknown names always return false.
func isAllowedNumericRandomCodeFieldName(fieldName string) bool {
	s := strings.TrimSpace(fieldName)
	if s == "" {
		return false
	}
	if unq, _ := unquoteSimpleIdent(s); strings.EqualFold(unq, "id") {
		return true
	}

	leaf, ok := extractNumericCodeLeaf(s)
	if !ok || leaf == "" {
		return false
	}

	last := lastIdentifierWord(leaf)
	if last == "" {
		return false
	}
	switch {
	case strings.EqualFold(last, "no"),
		strings.EqualFold(last, "nr"),
		strings.EqualFold(last, "num"),
		strings.EqualFold(last, "number"),
		strings.EqualFold(last, "ref"),
		strings.EqualFold(last, "reference"),
		strings.EqualFold(last, "code"),
		strings.EqualFold(last, "otp"),
		strings.EqualFold(last, "pin"),
		strings.EqualFold(last, "serial"):
		return true
	default:
		return false
	}
}

func isDeniedRandomCodeFieldName(fieldName string) bool {
	if fieldName == "" {
		return false
	}
	if isDeniedDigestFieldName(fieldName) {
		return true
	}
	if strings.IndexByte(fieldName, '[') >= 0 {
		if leaf, ok := extractNumericCodeLeaf(strings.TrimSpace(fieldName)); ok && leaf != "" && isDeniedDigestFieldName(leaf) {
			return true
		}
	}
	return false
}

func isInboundFieldVal(opts Options, v string) bool {
	return opts.FieldName != "" && opts.IsInboundFieldValue != nil && opts.IsInboundFieldValue(opts.FieldName, v)
}

func isDisqualifiedRecordedCode(opts Options, v string) bool {
	if isValidIBAN(v) {
		return true
	}
	if isKnownRec(opts, v) || isInboundFieldVal(opts, v) {
		return true
	}
	if opts.RecClearCount != nil && opts.RecClearCount(v) > 1 {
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
	if opts.LiveClearCount != nil && opts.LiveClearCount(v) > 1 {
		return true
	}
	return false
}

type foldDistinctCounter struct {
	count int
	vals  [minLettersOnlyRandomCodeRecordings]string
}

func (f *foldDistinctCounter) add(v string) {
	if f.count >= len(f.vals) {
		return
	}
	for i := 0; i < f.count; i++ {
		if strings.EqualFold(f.vals[i], v) {
			return
		}
	}
	f.vals[f.count] = v
	f.count++
}

// MatchRandomCodeColumnVerdict evaluates whether a differing value in its own
// column on a write call qualifies as a per-run random code and therefore
// returns VerdictUnclear instead of VerdictDifferent.
//
// It returns (VerdictUnclear, RandomCodeColumnReason) ONLY when ALL of the
// following hold:
//  1. isWrite is true (reads always return VerdictDifferent).
//  2. The origin index is complete (!opts.IndexIncomplete) and opts.FieldName
//     is not a denied digest/hash/IBAN field name.
//  3. There are at least 3 recordings of this call for columns containing
//     digits, or at least 6 recordings for letters-only columns (zero digits in
//     every recording).
//  4. Below 20 recordings every recorded value is pairwise distinct; from 20
//     recordings on, at least 90% of the recorded values must be distinct (at
//     most len/10 repeated values). In all cases at least the minimum
//     recording count (3 or 6) must be case-folded distinct so case-variant
//     duplicates of status words stay refused.
//  5. None of the recorded values is known (opts.IsKnownValue,
//     opts.IsInboundFieldValue) or a valid IBAN, and live is not known
//     (opts.IsKnownValue, opts.IsKnownRecordedValue, opts.SeenClear,
//     opts.IsInboundFieldValue), not a valid IBAN, and not equal to any
//     recorded value.
//  6. Every recorded value AND live have the exact same length in
//     [MinRandomCodeColumnLen, MaxRandomCodeColumnLen] (4..256), consist
//     solely of ASCII letters and/or digits, and share the same alphabet
//     (letters only, hex, alphanumeric with digits and letters across the
//     column, or pure digits on both sides ONLY when opts.FieldName is exact
//     "id" or ends in word no/nr/num/number/ref/reference/code/otp/pin/serial).
//  7. The recorded column is not uniformly a TitleCase word column
//     (^[A-Z][a-z]+$) or a static-entity class (tenantA/B, fiscal quarters,
//     version tokens).
//
// Otherwise it returns (VerdictDifferent, "").
//
// For hot loops with many writes against the same call shape within one open
// test, prefer PrepareRandomCodeColumn once per (test, call shape, column) and
// RandomCodeColumn.MatchLive per live write.
func MatchRandomCodeColumnVerdict(isWrite bool, recordedValues []string, live string, opts Options) (Verdict, string) {
	if !isWrite || opts.MockReplay || opts.IndexIncomplete || isDeniedRandomCodeFieldName(opts.FieldName) {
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
	maxRepeats := maxRandomCodeRepeats(len(recordedValues))
	repeats := 0
	var fold foldDistinctCounter
	allTitleCase := true
	allSingleUpperSuffix := true
	allFiscalQuarter := true
	allVersionToken := true

	for i, r := range recordedValues {
		if len(r) != codeLen || r == live {
			return VerdictDifferent, ""
		}
		if seen != nil {
			if _, dup := seen[r]; dup {
				repeats++
				if repeats > maxRepeats {
					return VerdictDifferent, ""
				}
				continue
			}
			rMask := randomCodeCharMask(r)
			if rMask == 0 {
				return VerdictDifferent, ""
			}
			if isDisqualifiedRecordedCode(opts, r) {
				return VerdictDifferent, ""
			}
			seen[r] = struct{}{}
			recUnion |= rMask
		} else {
			rMask := randomCodeCharMask(r)
			if rMask == 0 {
				return VerdictDifferent, ""
			}
			for j := 0; j < i; j++ {
				if recordedValues[j] == r {
					return VerdictDifferent, ""
				}
			}
			if isDisqualifiedRecordedCode(opts, r) {
				return VerdictDifferent, ""
			}
			recUnion |= rMask
		}
		fold.add(r)
		if allTitleCase && !isStrictTitleCaseWord(r) {
			allTitleCase = false
		}
		if allSingleUpperSuffix && !isWordWithSingleUpperSuffix(r) {
			allSingleUpperSuffix = false
		}
		if allFiscalQuarter && !isFiscalQuarter(r) {
			allFiscalQuarter = false
		}
		if allVersionToken && !isVersionToken(r) {
			allVersionToken = false
		}
	}

	minRecs := MinRandomCodeColumnRecordings
	if recUnion&randomCodeAlphaDigit == 0 {
		minRecs = minLettersOnlyRandomCodeRecordings
	}
	if len(recordedValues) < minRecs || fold.count < minRecs {
		return VerdictDifferent, ""
	}
	if allTitleCase || allSingleUpperSuffix || allFiscalQuarter || allVersionToken {
		return VerdictDifferent, ""
	}
	if recUnion == randomCodeAlphaDigit && !isAllowedNumericRandomCodeFieldName(opts.FieldName) {
		return VerdictDifferent, ""
	}
	if liveMask&^allowedRandomCodeLiveMask(recUnion) != 0 {
		return VerdictDifferent, ""
	}
	return VerdictUnclear, RandomCodeColumnReason
}

// RandomCodeColumn is an immutable, pre-validated summary of a single column's
// recorded values across all recordings of one call within one open test.
// Building it once via PrepareRandomCodeColumn lets callers judge each live
// write via MatchLive in O(1) time with zero allocations in MatchLive itself
// (caller-supplied Options callbacks and case-folding of uppercase live strings
// in callKnownFn may still allocate) and safe concurrent access across
// goroutines.
type RandomCodeColumn struct {
	valid                bool
	codeLen              int
	recUnion             randomCodeAlphaMask
	allowedLive          randomCodeAlphaMask
	recorded             map[string]struct{}
	checkedKnown         bool
	checkedInboundField  bool
	checkedRecClearCount bool
	prepFieldName        string
}

// PrepareRandomCodeColumn validates recordedValues once against all
// recorded-side rules of MatchRandomCodeColumnVerdict and returns an immutable
// RandomCodeColumn for O(1) MatchLive calls within the same open test.
//
// Pass the column/field name in opts.FieldName (required for digits-only
// columns such as order_no or id, and to reject denied digest/IBAN fields up
// front) together with the open test's opts.IsKnownValue and
// opts.IsInboundFieldValue. Omitting opts.IsKnownValue at prepare time and
// supplying it only at MatchLive degrades MatchLive from O(1) to O(N) because
// MatchLive must verify recordedValues on each call. Build one RandomCodeColumn
// per (open test, call shape, column) and do not reuse a column prepared for
// one test across another test with a different inbound request.
func PrepareRandomCodeColumn(recordedValues []string, opts Options) RandomCodeColumn {
	if opts.MockReplay || opts.IndexIncomplete || isDeniedRandomCodeFieldName(opts.FieldName) {
		return RandomCodeColumn{}
	}
	if len(recordedValues) < MinRandomCodeColumnRecordings {
		return RandomCodeColumn{}
	}
	codeLen := len(recordedValues[0])
	if codeLen < MinRandomCodeColumnLen || codeLen > MaxRandomCodeColumnLen {
		return RandomCodeColumn{}
	}
	if len(recordedValues[1]) != codeLen || randomCodeCharMask(recordedValues[0]) == 0 {
		return RandomCodeColumn{}
	}

	seen := make(map[string]struct{}, len(recordedValues))
	maxRepeats := maxRandomCodeRepeats(len(recordedValues))
	repeats := 0
	var recUnion randomCodeAlphaMask
	var fold foldDistinctCounter
	allTitleCase := true
	allSingleUpperSuffix := true
	allFiscalQuarter := true
	allVersionToken := true

	for _, r := range recordedValues {
		if len(r) != codeLen {
			return RandomCodeColumn{}
		}
		if _, dup := seen[r]; dup {
			repeats++
			if repeats > maxRepeats {
				return RandomCodeColumn{}
			}
			continue
		}
		rMask := randomCodeCharMask(r)
		if rMask == 0 {
			return RandomCodeColumn{}
		}
		if isDisqualifiedRecordedCode(opts, r) {
			return RandomCodeColumn{}
		}
		seen[r] = struct{}{}
		recUnion |= rMask
		fold.add(r)
		if allTitleCase && !isStrictTitleCaseWord(r) {
			allTitleCase = false
		}
		if allSingleUpperSuffix && !isWordWithSingleUpperSuffix(r) {
			allSingleUpperSuffix = false
		}
		if allFiscalQuarter && !isFiscalQuarter(r) {
			allFiscalQuarter = false
		}
		if allVersionToken && !isVersionToken(r) {
			allVersionToken = false
		}
	}

	minRecs := MinRandomCodeColumnRecordings
	if recUnion&randomCodeAlphaDigit == 0 {
		minRecs = minLettersOnlyRandomCodeRecordings
	}
	if len(recordedValues) < minRecs || fold.count < minRecs {
		return RandomCodeColumn{}
	}
	if allTitleCase || allSingleUpperSuffix || allFiscalQuarter || allVersionToken {
		return RandomCodeColumn{}
	}
	if recUnion == randomCodeAlphaDigit && !isAllowedNumericRandomCodeFieldName(opts.FieldName) {
		return RandomCodeColumn{}
	}

	return RandomCodeColumn{
		valid:                true,
		codeLen:              codeLen,
		recUnion:             recUnion,
		allowedLive:          allowedRandomCodeLiveMask(recUnion),
		recorded:             seen,
		checkedKnown:         opts.IsKnownValue != nil,
		checkedInboundField:  opts.FieldName != "" && opts.IsInboundFieldValue != nil,
		checkedRecClearCount: opts.RecClearCount != nil,
		prepFieldName:        opts.FieldName,
	}
}

// Valid reports whether the recorded column satisfied all recorded-side
// preconditions for random-code matching.
func (c RandomCodeColumn) Valid() bool {
	return c.valid
}

// MatchLive checks a single live value against a prepared RandomCodeColumn.
// It enforces identical semantics to MatchRandomCodeColumnVerdict for the open
// test opts it was prepared with, and is safe for concurrent use from multiple
// goroutines.
func (c RandomCodeColumn) MatchLive(isWrite bool, live string, opts Options) (Verdict, string) {
	if !c.valid || !isWrite || opts.MockReplay || opts.IndexIncomplete {
		return VerdictDifferent, ""
	}
	if opts.FieldName != c.prepFieldName {
		if opts.FieldName != "" && isDeniedRandomCodeFieldName(opts.FieldName) {
			return VerdictDifferent, ""
		}
		if c.recUnion == randomCodeAlphaDigit && !isAllowedNumericRandomCodeFieldName(opts.FieldName) {
			return VerdictDifferent, ""
		}
	}
	if len(live) != c.codeLen {
		return VerdictDifferent, ""
	}
	liveMask := randomCodeCharMask(live)
	if liveMask == 0 || liveMask&^c.allowedLive != 0 {
		return VerdictDifferent, ""
	}
	if _, inRecorded := c.recorded[live]; inRecorded {
		return VerdictDifferent, ""
	}
	if isDisqualifiedLiveCode(opts, live) {
		return VerdictDifferent, ""
	}

	// Defensive fallback: if PrepareRandomCodeColumn was called without one of
	// the recorded-side hooks (or with a different FieldName) and MatchLive
	// supplies it, verify c.recorded rather than silently skipping the check.
	needKnown := !c.checkedKnown && opts.IsKnownValue != nil
	needInboundField := opts.FieldName != "" && opts.IsInboundFieldValue != nil &&
		(!c.checkedInboundField || opts.FieldName != c.prepFieldName)
	needRecClear := !c.checkedRecClearCount && opts.RecClearCount != nil
	if needKnown || needInboundField || needRecClear {
		for r := range c.recorded {
			if needKnown && isKnownRec(opts, r) {
				return VerdictDifferent, ""
			}
			if needInboundField && isInboundFieldVal(opts, r) {
				return VerdictDifferent, ""
			}
			if needRecClear && opts.RecClearCount(r) > 1 {
				return VerdictDifferent, ""
			}
		}
	}

	return VerdictUnclear, RandomCodeColumnReason
}
