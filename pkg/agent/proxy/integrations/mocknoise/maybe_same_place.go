package mocknoise

import "strings"

// maybeSameEnvWords are leading envelope/protocol/wrapper words that may be cut
// at any leading depth.
var maybeSameEnvWords = map[string]struct{}{
	// Protocol & direction outer words
	"request": {}, "req": {}, "response": {}, "resp": {},
	"httpreq": {}, "http_req": {}, "http2req": {}, "http2_req": {}, "grpcreq": {}, "grpc_req": {},
	"httpresp": {}, "http_resp": {}, "http2resp": {}, "http2_resp": {}, "grpcresp": {}, "grpc_resp": {},
	"http": {}, "http1": {}, "http2": {}, "grpc": {}, "generic": {},
	"mysql": {}, "mongo": {}, "mongodb": {}, "postgres": {}, "postgresql": {}, "pg": {}, "postgresv2": {}, "postgresv3": {},
	"sqlserver": {}, "mssql": {},
	"redis": {}, "kafka": {}, "pulsar": {}, "sqs": {},
	"memcached": {}, "couchbase": {}, "aerospike": {}, "zk": {}, "zookeeper": {},
	"hbase": {}, "dns": {},
	// Envelope & inner wrapper words
	"body": {}, "form": {}, "header": {}, "headers": {}, "query": {}, "url": {}, "path": {}, "pertest": {},
	"payload": {}, "payloaddata": {}, "messagebody": {}, "raw_body": {}, "value": {}, "bins": {},
	"meta": {}, "data": {},
}

type maybeTok struct {
	text   string
	isList bool // number, "*", or empty "[]"
	isNum  bool // all-digits list index or protobuf field number
}

// maybeSeq stores one tokenized path sequence without copying per envelope cut:
// cutting k leading envelope words (0 <= k <= maxCut) slices words[k:] in O(1),
// sharing the same words, nums, and hasList.
type maybeSeq struct {
	words      []string
	nums       []string
	hasList    bool
	baseHadEnv bool
	maxCut     int
}

const maxPartialGlobMarkPieces = 256

type maybeParsed struct {
	raw    string
	pieces int
	seqs   []maybeSeq
}

// tokenizeMaybePath parses a path with no bracket-specific logic:
// "[x]" is read identically to ".x"; a number, "*", or empty "[]" is a list place.
func tokenizeMaybePath(s string) []maybeTok {
	var toks []maybeTok
	start := 0
	inBracket := false
	emit := func(end int) {
		if end <= start {
			return
		}
		part := s[start:end]
		if part == "*" {
			toks = append(toks, maybeTok{text: "*", isList: true})
			return
		}
		if isAllDigits(part) {
			toks = append(toks, maybeTok{text: part, isList: true, isNum: true})
			return
		}
		toks = append(toks, maybeTok{text: part})
	}
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '.':
			emit(i)
			start = i + 1
		case '[':
			emit(i)
			inBracket = true
			start = i + 1
		case ']':
			if inBracket && i == start {
				toks = append(toks, maybeTok{isList: true})
			} else {
				emit(i)
			}
			inBracket = false
			start = i + 1
		}
	}
	emit(len(s))
	return toks
}

func skipMaybeListToks(toks []maybeTok, i int) int {
	for i < len(toks) && toks[i].isList {
		i++
	}
	return i
}

// stripMaybeKafkaToks peels Kafka Produce wrapper chains
// (topics[].partitions[].recordBatches[].records[].[headers[].](value|key).*)
// when present at the front of toks.
func stripMaybeKafkaToks(toks []maybeTok) ([]maybeTok, bool) {
	if len(toks) == 0 || toks[0].isList {
		return toks, false
	}
	i := 0
	if toks[i].text == "topics" {
		i = skipMaybeListToks(toks, i+1)
		if i < len(toks) && !toks[i].isList && toks[i].text == "partitions" {
			i = skipMaybeListToks(toks, i+1)
			if i < len(toks) && !toks[i].isList && toks[i].text == "recordbatches" {
				i = skipMaybeListToks(toks, i+1)
			}
		} else {
			return toks, false
		}
	}
	if i < len(toks) && !toks[i].isList && toks[i].text == "records" {
		i = skipMaybeListToks(toks, i+1)
		if i < len(toks) && !toks[i].isList && toks[i].text == "headers" {
			i = skipMaybeListToks(toks, i+1)
		}
		if i < len(toks) && !toks[i].isList && (toks[i].text == "value" || toks[i].text == "key") {
			return toks[i+1:], true
		}
	}
	return toks, false
}

func buildMaybeSeq(toks []maybeTok, baseHadEnv bool) maybeSeq {
	maxCut := 0
	for maxCut < len(toks) {
		t := toks[maxCut]
		if t.isList {
			break
		}
		if _, isEnv := maybeSameEnvWords[t.text]; !isEnv {
			break
		}
		// Keep a bare trailing "meta" or "data" (e.g. body.meta, body.data) as
		// a field name unless another segment follows (e.g. body.data.email,
		// aerospike.meta.raw_body).
		if (t.text == "meta" || t.text == "data") && maxCut+1 == len(toks) {
			break
		}
		maxCut++
	}

	seq := maybeSeq{
		words:      make([]string, 0, len(toks)),
		baseHadEnv: baseHadEnv,
		maxCut:     maxCut,
	}
	for _, t := range toks {
		if t.isList {
			seq.hasList = true
			if t.isNum {
				seq.nums = append(seq.nums, t.text)
			}
			continue
		}
		seq.words = append(seq.words, t.text)
	}
	return seq
}

func parseMaybePlace(raw string) maybeParsed {
	trim := strings.ToLower(strings.TrimSpace(raw))
	trim = strings.TrimRight(trim, ".")
	if trim == "" {
		return maybeParsed{}
	}
	if trim == "*" {
		return maybeParsed{raw: "*"}
	}

	toks := tokenizeMaybePath(trim)
	if len(toks) == 0 {
		return maybeParsed{}
	}

	seqs := make([]maybeSeq, 0, 2)
	seqs = append(seqs, buildMaybeSeq(toks, false))

	// Also strip Kafka Produce wrapper chains starting after any leading
	// envelope words (e.g. kafka.body.topics[]...records[].value.items[0].v).
	for i := 0; i < len(toks); i++ {
		if rest, ok := stripMaybeKafkaToks(toks[i:]); ok {
			seqs = append(seqs, buildMaybeSeq(rest, true))
			break
		}
		if toks[i].isList {
			break
		}
		if _, isEnv := maybeSameEnvWords[toks[i].text]; !isEnv {
			break
		}
	}

	return maybeParsed{
		raw:    trim,
		pieces: len(toks),
		seqs:   seqs,
	}
}

func isSubseqStrings(small, big []string) bool {
	if len(small) > len(big) {
		return false
	}
	j := 0
	for i := 0; i < len(big) && j < len(small); i++ {
		if big[i] == small[j] {
			j++
		}
	}
	return j == len(small)
}

func numsCompatible(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return true
	}
	return isSubseqStrings(a, b) || isSubseqStrings(b, a)
}

func wordMatch(markWord, placeWord string) bool {
	if strings.Contains(markWord, "*") {
		return matchScopedWildcard(markWord, placeWord)
	}
	return markWord == placeWord
}

func wordsPrefixMatch(prefix, full []string) bool {
	n := len(prefix)
	if n > len(full) {
		return false
	}
	if n == 0 {
		return true
	}
	// Check both ends first for O(1) rejection on shared leading prefixes.
	if !wordMatch(prefix[0], full[0]) {
		return false
	}
	if n > 1 && !wordMatch(prefix[n-1], full[n-1]) {
		return false
	}
	for i := 1; i < n-1; i++ {
		if !wordMatch(prefix[i], full[i]) {
			return false
		}
	}
	return true
}

func hasGlobWord(words []string) bool {
	for _, w := range words {
		if strings.Contains(w, "*") {
			return true
		}
	}
	return false
}

// kmpLPS computes the Knuth-Morris-Pratt longest-proper-prefix-suffix table
// for pat in O(len(pat)) time and space.
func kmpLPS(pat []string) []int {
	lps := make([]int, len(pat))
	length := 0
	for i := 1; i < len(pat); {
		if pat[i] == pat[length] {
			length++
			lps[i] = length
			i++
		} else if length > 0 {
			length = lps[length-1]
		} else {
			lps[i] = 0
			i++
		}
	}
	return lps
}

// wordsContiguousMatch reports whether sub appears as a contiguous subslice of
// full. For exact-word patterns (no partial '*' glob), it runs KMP in
// guaranteed O(len(sub) + len(full)) time.
func wordsContiguousMatch(sub, full []string) bool {
	n := len(sub)
	if n > len(full) {
		return false
	}
	if n == 0 {
		return true
	}
	if !hasGlobWord(sub) {
		lps := kmpLPS(sub)
		j := 0
		for i := 0; i < len(full); i++ {
			for j > 0 && full[i] != sub[j] {
				j = lps[j-1]
			}
			if full[i] == sub[j] {
				j++
				if j == n {
					return true
				}
			}
		}
		return false
	}
	for start := 0; start <= len(full)-n; start++ {
		if wordsPrefixMatch(sub, full[start:]) {
			return true
		}
	}
	return false
}

// suffixPrefixMatchInRange reports whether there exists i in [startI..maxI]
// such that mWords[i:] matches the prefix of pTail of the same length.
// For exact-word patterns, it runs KMP in guaranteed O(len(mWords) + len(pTail)) time.
func suffixPrefixMatchInRange(mWords []string, startI, maxI int, pTail []string) bool {
	if startI > maxI || len(pTail) == 0 {
		return false
	}
	text := mWords[startI:]
	maxL := len(text)
	if maxL > len(pTail) {
		maxL = len(pTail)
	}
	if maxL == 0 {
		return false
	}
	if !hasGlobWord(text) {
		pat := pTail[:maxL]
		lps := kmpLPS(pat)
		q := 0
		for _, w := range text {
			for q > 0 && (q == len(pat) || pat[q] != w) {
				q = lps[q-1]
			}
			if pat[q] == w {
				q++
			}
		}
		for q > 0 {
			i := len(mWords) - q
			if i >= startI && i <= maxI {
				return true
			}
			q = lps[q-1]
		}
		return false
	}
	for i := startI; i <= maxI; i++ {
		if wordsPrefixMatch(mWords[i:], pTail) {
			return true
		}
	}
	return false
}

func maybeSliceFits(mWords []string, mHadEnv bool, m maybeSeq, pWords []string, p maybeSeq) bool {
	if len(mWords) == 0 && len(pWords) == 0 {
		return true
	}
	if len(mWords) == 0 {
		if len(m.nums) == 0 {
			return true
		}
		return p.hasList || len(p.nums) > 0
	}
	if len(pWords) == 0 {
		return false
	}
	if wordsPrefixMatch(mWords, pWords) {
		return true
	}
	if !mHadEnv && wordsContiguousMatch(mWords, pWords) {
		return true
	}
	return false
}

// maybeSeqFits checks whether any cut m.words[i:] (0 <= i <= m.maxCut) fits
// any cut p.words[j:] (0 <= j <= p.maxCut) in guaranteed O(|m| + |p|) time
// (for exact-word paths) and O(|m| + |p|) memory without copying paths.
// By induction on non-empty prefixes: if prefix(m[i:], p[j:]) holds with
// len(m[i:]) > 1 and j < p.maxCut, stepping (i+1, j+1) preserves non-empty
// prefix(m[i+1:], p[j+1:]) until either i reaches maxI (m.maxCut if non-empty,
// else m.maxCut-1) or j reaches p.maxCut. Checking the empty-m base case
// (i == m.maxCut when len(mTail) == 0), Boundary 1 (i == maxI via KMP),
// Boundary 2 (j == p.maxCut via KMP suffix-prefix), and the uncut contiguous
// match (i == 0 when !m.baseHadEnv via KMP) is exact.
func maybeSeqFits(m, p maybeSeq) bool {
	if !numsCompatible(m.nums, p.nums) {
		return false
	}
	if !m.baseHadEnv && maybeSliceFits(m.words, false, m, p.words, p) {
		return true
	}

	// Boundary 1: i == m.maxCut (plus i == m.maxCut-1 when mTail is empty so
	// non-empty single-word envelope prefix matches are never skipped when
	// len(m.nums) > 0 && !p.hasList).
	mTail := m.words[m.maxCut:]
	mHadEnv := m.baseHadEnv || m.maxCut > 0
	if len(mTail) == 0 {
		if maybeSliceFits(nil, mHadEnv, m, p.words[p.maxCut:], p) {
			return true
		}
		if len(m.words) > 0 {
			lastW := m.words[m.maxCut-1]
			limit := p.maxCut
			if limit >= len(p.words) {
				limit = len(p.words) - 1
			}
			for j := 0; j <= limit; j++ {
				if wordMatch(lastW, p.words[j]) {
					return true
				}
			}
		}
	} else {
		end := p.maxCut + len(mTail)
		if end > len(p.words) {
			end = len(p.words)
		}
		if wordsContiguousMatch(mTail, p.words[:end]) {
			return true
		}
	}

	// Boundary 2: j == p.maxCut across i in [startI..maxI] (non-empty m[i:]).
	pTail := p.words[p.maxCut:]
	if len(pTail) > 0 && len(m.words) > 0 {
		maxI := m.maxCut
		if maxI >= len(m.words) {
			maxI = len(m.words) - 1
		}
		startI := len(m.words) - len(pTail)
		if startI < 0 {
			startI = 0
		}
		if suffixPrefixMatchInRange(m.words, startI, maxI, pTail) {
			return true
		}
	}
	return false
}

// MaybeSamePlace reports whether mark and place may refer to the same field
// (in doubt, returns true: masked/not learned, unknown/not refused).
// Bracket syntax carries no special meaning ([x] is read as .x); a number, "*",
// or empty "[]" is a list place; all leading envelope words may be cut at any
// depth by position without copying the path.
func MaybeSamePlace(mark, place string) bool {
	m := parseMaybePlace(mark)
	p := parseMaybePlace(place)
	if m.raw == "" || p.raw == "" {
		return false
	}
	if m.raw == "*" || p.raw == "*" {
		return true
	}
	// (L1): a mark with '*' inside a word and >256 pieces
	// returns "may be the same place" (true) in O(|mark|) time without
	// falling back to quadratic glob scanning.
	if m.pieces > maxPartialGlobMarkPieces {
		for _, ms := range m.seqs {
			if hasGlobWord(ms.words) {
				return true
			}
		}
	}
	for _, ms := range m.seqs {
		for _, ps := range p.seqs {
			if maybeSeqFits(ms, ps) {
				return true
			}
		}
	}
	return false
}
