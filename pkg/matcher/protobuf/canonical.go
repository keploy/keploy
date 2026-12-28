package protobuf

import (
	"encoding/hex"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/protocolbuffers/protoscope"
	"go.keploy.io/server/v3/pkg/models"
	"google.golang.org/protobuf/encoding/protowire"
)

// Hard guards to prevent pathological work on giant or adversarial inputs.
//
// They bound work, never the rules: each sits above what a recorded gRPC
// message can reach, so a real body is canonicalized whatever its size. A
// message keploy records is at most 5 MiB (larger ones are not recorded),
// protobuf's own decoders stop nesting at 100, and a block is at least a
// line of text. Below them the comparison used to fall back to whitespace-
// normalized text, so the same message failed only for being large: its
// fields' order suddenly mattered.
//
// maxPackedElements alone does bound a rule: a repeated scalar of more
// elements (a 5 MiB message can pack 5 million) is not written one element
// per line to be compared in any order with order ignored (mergePacked),
// but compared as written, on both sides (CanonicalizePair): its order then
// matters, as with order kept.
const (
	MaxCanonDepth     = 100       // protobuf's default recursion limit
	MaxCanonBytes     = 64 << 20  // 64 MiB per side
	maxBlocks         = 4_000_000 // more than a 64 MiB body can split into lines
	maxPackedElements = 1_000_000 // per list, written one per line
)

// canonicalizeTopLevelBlocks makes protoscope-like text order-insensitive at *all* levels by:
// - splitting into top-level field blocks
// - recursively canonicalizing the content of each "{...}" block
// - sorting blocks lexicographically
// - joining them back together
func CanonicalizeTopLevelBlocks(s string) string {
	return canonicalize(s, false)
}

// CanonicalizeKeepingRepeatedOrder is CanonicalizeTopLevelBlocks for a
// comparison that keeps order (test.ignoreOrdering off, or the proven
// switch): sibling blocks are ordered
// by field number alone, so different fields compare whatever order the wire
// put them in (protobuf gives that order no meaning), while the blocks of one
// field number — a repeated field's elements, or a map's entries — keep the
// order they came in. A reordered repeated field is then a difference.
//
// Protoscope text carries no schema, so a map field (whose entry order
// protobuf does not keep) cannot be told from a repeated message here: its
// entries are compared in order too, unless the caller names it
// (Order.Unordered, which a schema gives: WithUnorderedFields).
func CanonicalizeKeepingRepeatedOrder(s string) string {
	return canonicalize(s, true)
}

func canonicalize(s string, keepRepeatedOrder bool) string {
	return canonicalizeWith(s, keepRepeatedOrder, Order{})
}

// Order is what a schema tells canonicalization about order, by
// field-number path ("5", "2.4"); the zero value, none (no schema).
type Order struct {
	// Unordered: the repeated fields whose elements compare in any order
	// even when order is kept: a map's entries, which protobuf gives no
	// order.
	Unordered map[string]bool
	// Packed: the repeated scalar fields, each by its shape: a packed
	// record holds many elements in one field, so comparing blocks alone
	// compares how the list was packed. Every block of such a field
	// (packed records, or elements written one per line) is read as one
	// list and written one element per line, in order (mergePacked): with
	// order kept they compare in order, packed or not; with order ignored
	// the block sort then orders them, as a JSON array's elements.
	Packed map[string]models.GrpcFieldShape
	// asWritten: the packed paths left as written on both sides
	// (CanonicalizePair), as one side had to leave them.
	asWritten map[string]bool
	// leftAsWritten, when set, collects the packed paths a side left as
	// written (mergePacked).
	leftAsWritten map[string]bool
}

// CanonicalizePair is expected and actual canonicalized with ord, a packed
// list one side left as written (a block of it holding a noise mark, say)
// left as written on the other too: else one side's records stand against
// the other's elements, one per line, and a learner reads a value that
// changed as the list's length changing.
func CanonicalizePair(expected, actual string, keepRepeatedOrder bool, ord Order) (string, string) {
	if len(ord.Packed) == 0 {
		return canonicalizeWith(expected, keepRepeatedOrder, ord), canonicalizeWith(actual, keepRepeatedOrder, ord)
	}
	expLeft, actLeft := map[string]bool{}, map[string]bool{}
	eo, ao := ord, ord
	eo.leftAsWritten, ao.leftAsWritten = expLeft, actLeft
	e, a := canonicalizeWith(expected, keepRepeatedOrder, eo), canonicalizeWith(actual, keepRepeatedOrder, ao)
	if maps.Equal(expLeft, actLeft) {
		return e, a
	}
	both := maps.Clone(expLeft)
	maps.Copy(both, actLeft)
	ord.asWritten = both
	return canonicalizeWith(expected, keepRepeatedOrder, ord), canonicalizeWith(actual, keepRepeatedOrder, ord)
}

// CanonicalizeSame is CanonicalizePair(s, s, keepRepeatedOrder, ord)'s one
// side, read once: both sides are the same text, so each leaves the same
// packed lists as written (the maps CanonicalizePair compares are equal) and
// both canonicalize to this string.
func CanonicalizeSame(s string, keepRepeatedOrder bool, ord Order) string {
	if len(ord.Packed) == 0 {
		return canonicalizeWith(s, keepRepeatedOrder, ord)
	}
	ord.leftAsWritten = map[string]bool{}
	return canonicalizeWith(s, keepRepeatedOrder, ord)
}

// canonicalizeWith is canonicalize with what a schema tells of order (ord).
func canonicalizeWith(s string, keepRepeatedOrder bool, ord Order) string {
	if len(s) > MaxCanonBytes {
		// Too large to safely canonicalize – return normalized but otherwise unchanged.
		return NormalizeWhitespace(s)
	}
	return canonicalizeRecursive(s, 0, keepRepeatedOrder, ord, "")
}

func canonicalizeRecursive(s string, depth int, keepRepeatedOrder bool, ord Order, prefix string) string {
	if depth > MaxCanonDepth {
		return NormalizeWhitespace(s)
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return ""
	}

	blocks := SplitTopLevelBlocks(trimmed)
	if len(blocks) > maxBlocks {
		// Degenerate input: avoid n^2 sorts/work.
		return NormalizeWhitespace(s)
	}
	// A packed field's elements one per line, in order: with order kept, a
	// list packed on one side and written one element per line on the
	// other (both encodings a parser reads as the same list) compares
	// equal; with order ignored, the block sort then orders them.
	blocks = mergePacked(blocks, ord, prefix)
	// Recursively canonicalize inner bodies of each block
	for i := range blocks {
		blocks[i] = canonicalizeBlock(blocks[i], depth, keepRepeatedOrder, ord, prefix)
		blocks[i] = NormalizeWhitespace(blocks[i])
	}

	// Strip leading whitespace so sort order depends on content,
	// not position-dependent indentation assigned by protoscope.
	for i := range blocks {
		blocks[i] = strings.TrimLeft(blocks[i], " \t")
	}

	if keepRepeatedOrder {
		// Order-insensitive across fields, in order within one field.
		sort.SliceStable(blocks, func(i, j int) bool {
			return BlockFieldNumber(blocks[i]) < BlockFieldNumber(blocks[j])
		})
		// A field named unordered (a map) has its elements sorted, as when
		// order is ignored: protobuf keeps no order for them.
		for i := 0; i < len(blocks); {
			n := BlockFieldNumber(blocks[i])
			j := i + 1
			for j < len(blocks) && BlockFieldNumber(blocks[j]) == n {
				j++
			}
			if n >= 0 && ord.Unordered[FieldPath(prefix, n)] {
				sort.Strings(blocks[i:j])
			}
			i = j
		}
		return strings.Join(blocks, "\n")
	}
	// Order-insensitive among siblings
	sort.Strings(blocks)
	return strings.Join(blocks, "\n")
}

// BlockFieldNumber is the field number a block starts with ("3: {" is 3), or
// -1 for a block that starts with none (it keeps its place among those).
func BlockFieldNumber(block string) int {
	i := 0
	for i < len(block) && block[i] >= '0' && block[i] <= '9' {
		i++
	}
	if i == 0 || i >= len(block) || block[i] != ':' {
		return -1
	}
	n, err := strconv.Atoi(block[:i])
	if err != nil {
		return -1
	}
	return n
}

// SplitTopLevelBlocks groups lines into top-level "field blocks".
// A new block starts when depth==0 and the line matches ^\s*\d+:
// Bare tokens like "64", "ai64", etc. stay with the preceding block.
func SplitTopLevelBlocks(s string) []string {
	lines := strings.Split(s, "\n")
	var blocks []string
	var cur []string
	depth := 0

	isFieldLine := func(line string) bool {
		line = strings.TrimLeft(line, " \t")
		if line == "" {
			return false
		}
		i := 0
		for i < len(line) && line[i] >= '0' && line[i] <= '9' {
			i++
		}
		return i > 0 && i < len(line) && line[i] == ':'
	}

	flush := func() {
		if len(cur) == 0 {
			return
		}
		blk := strings.TrimRight(strings.Join(cur, "\n"), "\n")
		if blk != "" {
			blocks = append(blocks, blk)
		}
		cur = cur[:0]
	}

	for i, ln := range lines {
		// If we see a new top-level field start, flush previous block
		if depth == 0 && isFieldLine(ln) && len(cur) > 0 {
			flush()
		}
		cur = append(cur, ln)
		depth += braceDeltaIgnoringStrings(ln)
		if i == len(lines)-1 {
			flush()
		}
		if len(blocks) > maxBlocks {
			// Stop early; upstream will bail out.
			return blocks
		}
	}
	return blocks
}

// canonicalizeBlock finds the outermost "{...}" of this block (if any),
// recursively canonicalizes the inside, and reassembles the block.
// If there is no brace, returns the block as-is (after whitespace normalize by caller).
func canonicalizeBlock(block string, depth int, keepRepeatedOrder bool, ord Order, prefix string) string {
	// Find first '{' outside strings/backticks.
	open := IndexFirstOpenBrace(block)
	if open < 0 {
		return block
	}

	// Find its matching '}' (depth-aware, strings-safe).
	closeIdx := FindMatchingCloseBrace(block, open)
	if closeIdx < 0 {
		// Unbalanced; fallback to original to avoid mangling.
		return block
	}

	inner := block[open+1 : closeIdx]
	path := FieldPath(prefix, BlockFieldNumber(strings.TrimLeft(block, " \t")))
	innerCanon := canonicalizeRecursive(inner, depth+1, keepRepeatedOrder, ord, path)

	// Reassemble: keep exactly the same outer text, replace inner with canonical form.
	// A closing brace never follows a comment on its line: the comment would
	// take it in, and the text would no longer read back (protoscope.Scanner)
	// as the bytes it was written from.
	if last := innerCanon[strings.LastIndex(innerCanon, "\n")+1:]; strings.TrimSpace(StripComments(last)) != strings.TrimSpace(last) {
		innerCanon += "\n"
	}
	return block[:open+1] + innerCanon + block[closeIdx:]
}

// mergePacked is blocks with every block of a packed field (ord.packed) --
// packed records, or elements written one per line, which a parser reads
// into one list -- written as the list's elements, in order, one per line
// as written unpacked, each in its own encoding (unpackedElements): a list
// then compares as its elements however it was split into records, packed
// or not, and protoscope wrote it -- its packing ignored, each element's
// own bytes compared; in order with order kept, and, sorted with the other
// blocks, in any order with order ignored; a list of another length holds
// another number of occurrences, as a JSON array would. A field any of
// whose blocks is no whole elements of its shape (packedBlock: a noise
// mark, a group, a scalar of another wire class), or named in
// ord.asWritten, or of more than maxPackedElements elements, is left as
// written, its records compared as protoscope wrote them; so is every
// list, when their elements would be more blocks than canonicalization
// takes (maxBlocks). A list left as written is named in ord.leftAsWritten.
func mergePacked(blocks []string, ord Order, prefix string) []string {
	if len(ord.Packed) == 0 {
		return blocks
	}
	type list struct {
		first, blocks int
		raw           []byte
		ok            bool
	}
	lists := map[int]*list{}
	for i, b := range blocks {
		n := BlockFieldNumber(strings.TrimLeft(b, " \t"))
		if n < 0 {
			continue
		}
		path := FieldPath(prefix, n)
		shape, packed := ord.Packed[path]
		if !packed || ord.asWritten[path] {
			continue
		}
		l := lists[n]
		if l == nil {
			l = &list{first: i, ok: true}
			lists[n] = l
		}
		l.blocks++
		if !l.ok {
			continue
		}
		raw, ok := packedBlock(b, shape)
		if !ok {
			l.ok = false
			continue
		}
		l.raw = append(l.raw, raw...)
	}
	count := len(blocks)
	for n, l := range lists {
		if !l.ok {
			continue
		}
		if e := elementCount(l.raw, ord.Packed[FieldPath(prefix, n)]); e > maxPackedElements {
			l.ok = false
		} else {
			count += e - l.blocks
		}
	}
	if count > maxBlocks {
		for _, l := range lists {
			l.ok = false
		}
	}
	for n, l := range lists {
		if !l.ok && ord.leftAsWritten != nil {
			ord.leftAsWritten[FieldPath(prefix, n)] = true
		}
	}
	if count > maxBlocks {
		return blocks
	}
	out := make([]string, 0, count)
	for i, b := range blocks {
		n := BlockFieldNumber(strings.TrimLeft(b, " \t"))
		l := lists[n]
		if n < 0 || l == nil || !l.ok {
			out = append(out, b)
			continue
		}
		if i == l.first {
			for _, e := range unpackedElements(l.raw, ord.Packed[FieldPath(prefix, n)]) {
				out = append(out, strconv.Itoa(n)+": "+e)
			}
		}
	}
	return out
}

// elementCount is how many elements raw (whole elements of shape) holds.
func elementCount(raw []byte, shape models.GrpcFieldShape) int {
	if shape.Width > 0 {
		return len(raw) / shape.Width
	}
	n := 0
	for _, b := range raw {
		if b&0x80 == 0 {
			n++
		}
	}
	return n
}

// packedBlock is the bytes of a block of a repeated scalar field of shape:
// the inside of its braces (a packed record, however protoscope wrote it; a
// remark after them, a float's bits, is no part of it), or the scalar
// written after its field number (one element written unpacked), of the
// shape's wire class. ok is false for a block holding a noise mark (the
// value it stands for is unknown), a group, a record of no whole elements,
// or a scalar of another wire class.
func packedBlock(block string, shape models.GrpcFieldShape) ([]byte, bool) {
	if strings.Contains(block, NoiseMark) {
		return nil, false
	}
	_, value, found := strings.Cut(block, ":")
	if !found {
		return nil, false
	}
	value = strings.TrimSpace(value)
	text := value
	if strings.HasPrefix(value, "{") {
		closeIdx := FindMatchingCloseBrace(value, 0)
		if closeIdx < 0 {
			return nil, false
		}
		// Only a remark (a float's bits) may follow the braces: bytes
		// protoscope could not read, written on the next line, are no
		// part of the list and must not vanish with it.
		if rest := strings.TrimSpace(value[closeIdx+1:]); rest != "" && (!strings.HasPrefix(rest, "#") || strings.Contains(rest, "\n")) {
			return nil, false
		}
		text = value[1:closeIdx]
	} else {
		kind, ok := scalarKind(value)
		want := kindVarint
		switch shape.Width {
		case 4:
			want = kindI32
		case 8:
			want = kindI64
		}
		// One line: bytes protoscope could not read, written on the
		// next, are no element of the list.
		if !ok || kind != want || strings.Contains(value, "\n") {
			return nil, false
		}
	}
	raw, err := protoscope.NewScanner(text).Exec()
	if err != nil {
		return nil, false
	}
	if _, ok := packedElements(string(raw), shape); !ok {
		return nil, false
	}
	return raw, true
}

// unpackedElements are a list's elements (raw: whole elements of shape), each
// written as protoscope writes an element written unpacked, in the encoding
// it came in: a varint as its number (a varint written in more bytes than
// it needs as "long-form:<extra> <number>"), a fixed-width element as its
// bits in hex ("0x3fc00000i32"). Read back, each is the element's bytes.
func unpackedElements(raw []byte, shape models.GrpcFieldShape) []string {
	var out []string
	for rest := raw; len(rest) > 0; {
		if shape.Width > 0 {
			out = append(out, "0x"+hex.EncodeToString(reversed(rest[:shape.Width]))+"i"+strconv.Itoa(shape.Width*8))
			rest = rest[shape.Width:]
			continue
		}
		v, n := protowire.ConsumeVarint(rest)
		e := strconv.FormatUint(v, 10)
		if extra := n - protowire.SizeVarint(v); extra > 0 {
			e = "long-form:" + strconv.Itoa(extra) + " " + e
		}
		out = append(out, e)
		rest = rest[n:]
	}
	return out
}

// reversed is b's bytes in reverse order: a little-endian fixed-width value
// as the hex of its number.
func reversed(b []byte) []byte {
	out := slices.Clone(b)
	slices.Reverse(out)
	return out
}

// IndexFirstOpenBrace returns the index of the first '{' not inside quotes/backticks.
func IndexFirstOpenBrace(s string) int {
	inDq := false // "
	inBt := false // `
	esc := false

	for i := 0; i < len(s); i++ {
		ch := s[i]

		if inBt {
			if ch == '`' {
				inBt = false
			}
			continue
		}
		if inDq {
			if esc {
				esc = false
				continue
			}
			if ch == '\\' {
				esc = true
				continue
			}
			if ch == '"' {
				inDq = false
			}
			continue
		}

		// Not in string
		if ch == '`' {
			inBt = true
			continue
		}
		if ch == '"' {
			inDq = true
			continue
		}
		if ch == '{' {
			return i
		}
	}
	return -1
}

// FindMatchingCloseBrace finds the matching '}' for the '{' at openIdx,
// counting only braces that are outside quotes/backticks.
func FindMatchingCloseBrace(s string, openIdx int) int {
	inDq := false
	inBt := false
	esc := false
	depth := 0

	for i := openIdx; i < len(s); i++ {
		ch := s[i]

		if inBt {
			if ch == '`' {
				inBt = false
			}
			continue
		}
		if inDq {
			if esc {
				esc = false
				continue
			}
			if ch == '\\' {
				esc = true
				continue
			}
			if ch == '"' {
				inDq = false
			}
			continue
		}

		switch ch {
		case '`':
			inBt = true
		case '"':
			inDq = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// braceDeltaIgnoringStrings returns net brace count change for the line,
// ignoring any braces that appear inside quotes/backticks.
func braceDeltaIgnoringStrings(line string) int {
	inDq := false
	inBt := false
	esc := false
	delta := 0

	for i := 0; i < len(line); i++ {
		ch := line[i]

		if inBt {
			if ch == '`' {
				inBt = false
			}
			continue
		}
		if inDq {
			if esc {
				esc = false
				continue
			}
			if ch == '\\' {
				esc = true
				continue
			}
			if ch == '"' {
				inDq = false
			}
			continue
		}

		switch ch {
		case '`':
			inBt = true
		case '"':
			inDq = true
		case '{':
			delta++
		case '}':
			delta--
		}
	}
	return delta
}

// NormalizeWhitespace drops trailing spaces and runs of blank lines, and
// sets the spaces before a line's remark to two: protoscope lines up the
// remarks of adjacent lines in one column, so a remark's padding depends on
// how long its neighbours are, and a neighbour taken out as noise (or a value
// of another length) would leave an equal line padded otherwise.
func NormalizeWhitespace(s string) string {
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	prevBlank := false
	for _, ln := range lines {
		ln = strings.TrimRight(ln, " \t")
		if i := remarkStart(ln); i > 0 {
			if code := strings.TrimRight(ln[:i], " \t"); code != "" {
				ln = code + "  " + ln[i:]
			}
		}
		blank := strings.TrimSpace(ln) == ""
		if blank && prevBlank {
			continue
		}
		out = append(out, ln)
		prevBlank = blank
	}
	return strings.Join(out, "\n")
}

// StripNoise removes from protoscope text every field a body noise
// key names by its field-number path: "8.2.1" is field 1 of field 2 of field
// 8, and names it in every element of a repeated field on the way. A key with
// patterns removes the field only where its value matches one of them; a key
// with none removes it always. Keys that are not field-number paths (a JSON
// path, which the decoded comparison applies) are left to that comparison.
//
// A key whose patterns do not all compile removes nothing: a typo must never
// widen noise to "always". Those keys are returned, for the caller to say so.
func StripNoise(s string, bodyNoise map[string][]string) (string, []string) {
	paths, invalid := ParseNoise(bodyNoise)
	if len(paths) == 0 {
		return s, invalid
	}
	return StripNoisyBlocks(s, paths, 0), invalid
}

type noisePath struct {
	fields   []int
	patterns []*regexp.Regexp
}

func ParseNoise(bodyNoise map[string][]string) (out []noisePath, invalid []string) {
	for key, pats := range bodyNoise {
		trimmed := strings.TrimPrefix(strings.TrimPrefix(key, "body."), "decoded_data.")
		parts := strings.Split(trimmed, ".")
		fields := make([]int, 0, len(parts))
		for _, p := range parts {
			n, err := strconv.Atoi(p)
			if err != nil || n <= 0 {
				fields = nil
				break
			}
			fields = append(fields, n)
		}
		if len(fields) == 0 {
			continue
		}
		np := noisePath{fields: fields}
		bad := false
		for _, p := range pats {
			if p == "" {
				continue
			}
			re, err := regexp.Compile(p)
			if err != nil {
				bad = true
				break
			}
			np.patterns = append(np.patterns, re)
		}
		if bad {
			invalid = append(invalid, key)
			continue
		}
		out = append(out, np)
	}
	sort.Strings(invalid)
	return out, invalid
}

// NoiseGuards are the fields body noise holds to value patterns, by
// field-number path ("5.9"), each with its entry as written ("body.5.9"):
// every entry with patterns that names a field by its field-number path (one
// whose patterns do not compile too: it removes nothing, and was still
// written to hold the field to a value), then named, the ones the replay read
// from field names (WithNoiseGuards), which name the field as its author did.
// nil for none.
//
// A field an entry with no patterns also names (spelled the other way) is
// ignored outright, never compared: no guard. Of two spellings with
// patterns, the one sorting first is named.
func NoiseGuards(bodyNoise, caseNoise map[string][]string, named map[string]models.NoiseGuard) map[string]models.NoiseGuard {
	written := writtenBodyKeys(caseNoise)
	ignored := map[string]bool{}
	keys := make([]string, 0, len(bodyNoise))
	for key, pats := range bodyNoise {
		keys = append(keys, key)
		if !hasPattern(pats) {
			ignored[strings.TrimPrefix(strings.TrimPrefix(key, "body."), "decoded_data.")] = true
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(keys)))
	var out map[string]models.NoiseGuard
	put := func(path string, g models.NoiseGuard) {
		if ignored[path] {
			return
		}
		if out == nil {
			out = map[string]models.NoiseGuard{}
		}
		out[path] = g
	}
	for _, key := range keys {
		path := strings.TrimPrefix(strings.TrimPrefix(key, "body."), "decoded_data.")
		if hasPattern(bodyNoise[key]) && isFieldNumberPath(path) {
			entry, ok := written[key]
			if !ok {
				entry = "body." + key
			}
			put(path, models.NoiseGuard{Entry: entry})
		}
	}
	for path, g := range named {
		put(path, g)
	}
	return out
}

// UnplacedNoise are the test case's own body noise entries with patterns
// that name a field by name, not by field-number path ("body.createdAt"), as
// written, sorted; nil for none. Only the test case's: the run's and the
// test set's noise is written for every test of the run, HTTP ones too, and
// names fields a gRPC message may not have at all.
// writtenBodyKeys maps each body key of a test case's noise as the matcher
// reads it (case-folded, with no "body." prefix: SplitNoise) to the key as
// written. A run's or test set's key is read as written.
func writtenBodyKeys(caseNoise map[string][]string) map[string]string {
	out := make(map[string]string, len(caseNoise))
	for k := range caseNoise {
		if rest, ok := strings.CutPrefix(strings.ToLower(k), "body."); ok {
			if prev, seen := out[rest]; !seen || k < prev { // SplitNoise keeps the smallest
				out[rest] = k
			}
		}
	}
	return out
}

func UnplacedNoise(caseNoise map[string][]string) []string {
	var out []string
	for key, pats := range caseNoise {
		rest, ok := strings.CutPrefix(strings.ToLower(key), "body.")
		if !ok || !hasPattern(pats) {
			continue
		}
		path := strings.TrimPrefix(rest, "decoded_data.")
		if path == "decoded_data" || isFieldNumberPath(path) {
			continue
		}
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

func hasPattern(pats []string) bool {
	for _, p := range pats {
		if p != "" {
			return true
		}
	}
	return false
}

// isFieldNumberPath reports whether path is a field-number path: positive
// field numbers joined by dots ("5.9").
func isFieldNumberPath(path string) bool {
	for _, p := range strings.Split(path, ".") {
		if n, err := strconv.Atoi(p); err != nil || n <= 0 {
			return false
		}
	}
	return path != ""
}

func StripNoisyBlocks(s string, paths []noisePath, depth int) string {
	if depth > MaxCanonDepth || len(s) > MaxCanonBytes {
		return s
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return s
	}
	blocks := SplitTopLevelBlocks(trimmed)
	kept := blocks[:0]
	for _, block := range blocks {
		n := BlockFieldNumber(strings.TrimLeft(block, " \t"))
		if n < 0 {
			kept = append(kept, block)
			continue
		}
		var deeper []noisePath
		drop, matched := false, false
		for _, p := range paths {
			if p.fields[0] != n {
				continue
			}
			if len(p.fields) == 1 {
				if noiseMatches(p.patterns, block) {
					if len(p.patterns) == 0 {
						drop = true
						break
					}
					matched = true
				}
				continue
			}
			deeper = append(deeper, noisePath{fields: p.fields[1:], patterns: p.patterns})
		}
		if drop {
			continue
		}
		if matched {
			// A value its pattern allows is excused, not its presence: the
			// field stays, as a mark that compares equal only to the same
			// mark, so the other side lacking the field (or holding a value
			// the pattern does not allow) still differs.
			kept = append(kept, strconv.Itoa(n)+": "+NoiseMark+markWire(block))
			continue
		}
		if len(deeper) > 0 {
			if open := IndexFirstOpenBrace(block); open >= 0 {
				if closeIdx := FindMatchingCloseBrace(block, open); closeIdx > open {
					// A remark after the closing brace is the inside's: it
					// goes in with it, and out with the field it describes.
					tail, remark := foldedRemark(block[closeIdx:])
					inner := StripNoisyBlocks(block[open+1:closeIdx]+remark, deeper, depth+1)
					block = block[:open+1] + "\n" + inner + "\n" + tail
				}
			}
		}
		kept = append(kept, block)
	}
	return strings.Join(kept, "\n")
}

// foldedRemark splits a remark off the line of a block's closing brace
// (tail, which starts at that brace): tail without it, and the remark with
// the spaces before it ("" when the line has none). protoscope folds a block
// whose inside is one line onto the block's own line, and that line's remark
// (the bits of a float it wrote, "# 0x35353a34i32") then follows the closing
// brace: it is the inside's, not the block's. protoscope folds a block only
// when its inside is one line (HeightToFoldAt), and keploy writes protoscope
// with no schema (WriterOptions{}), so the block's own line carries no remark
// of its own (a field-name remark would need PrintFieldNames): a remark after
// the brace is always the one line inside's.
func foldedRemark(tail string) (string, string) {
	line, rest, more := strings.Cut(tail, "\n")
	after := line[1:]
	if !strings.HasPrefix(strings.TrimSpace(after), "#") {
		return tail, ""
	}
	if more {
		return "}\n" + rest, after
	}
	return "}", after
}

// NoiseMark stands for a field's value a noise pattern allowed
// (StripNoisyBlocks): protoscope text (a varint and a comment) that the
// writer never produces, so it equals only itself. The mark ends with the
// field's wire class (markWire), so a field the pattern guards still
// differs from one of another wire type: NoiseMark+": len" equals only
// itself.
const NoiseMark = "0  # keploy: a value its noise pattern allows"

// markWire is the ": <wire class>" a noise mark for block ends with
// (wireClass of the field the block holds), read from what protoscope wrote
// after the field number; "" for what protoscope writes for no field.
func markWire(block string) string {
	rest := strings.TrimSpace(block[strings.IndexByte(block, ':')+1:])
	switch {
	case strings.HasPrefix(rest, "!{"):
		return ": " + KindGroup
	case strings.HasPrefix(rest, "{"):
		return ": " + wireClass(KindBytes)
	}
	if kind, ok := scalarKind(rest); ok {
		return ": " + kind
	}
	return ""
}

// noiseMatches reports whether a field's block is noise: always with no
// patterns, else when its value matches one of them. The value is read as a
// user writes a pattern for it (FieldValue).
func noiseMatches(patterns []*regexp.Regexp, block string) bool {
	if len(patterns) == 0 {
		return true
	}
	value := FieldValue(block)
	for _, re := range patterns {
		if re.MatchString(value) {
			return true
		}
	}
	// A string protoscope read as a message ("54:55" reads as a fixed32
	// field 6) is matched as the text it is too: the pattern sees the
	// field's bytes, whatever they happened to parse as, when they are text
	// (printable, or spaces: a tab, a newline). Wider than messageText,
	// which decides a field is a string by its bytes alone and so takes
	// only graphic text; here the user's pattern decides.
	if !strings.HasPrefix(value, "{") || !strings.HasSuffix(value, "}") {
		return false
	}
	text, ok := MessageAsText(value[1 : len(value)-1])
	if !ok {
		return false
	}
	for _, re := range patterns {
		if re.MatchString(text) {
			return true
		}
	}
	return false
}

// MessageAsText is the text a field protoscope read as a message (inner:
// the inside of its braces) holds, when its bytes are text: valid UTF-8,
// every rune printable or a space; ok is false otherwise.
func MessageAsText(inner string) (string, bool) {
	raw, err := protoscope.NewScanner(inner).Exec()
	if err != nil || len(raw) == 0 || !utf8.Valid(raw) {
		return "", false
	}
	text := string(raw)
	for _, r := range text {
		if !unicode.IsPrint(r) && !unicode.IsSpace(r) {
			return "", false
		}
	}
	return text, true
}

// FieldValue is the value of a "N: value" block as a pattern sees it:
// comments ("# 0x0i64") dropped; a string -- which protoscope writes as one
// or more quoted pieces in braces, splitting a long one across lines -- as
// the joined unquoted text; a number without protoscope's width suffix
// ("1.5i32" is 1.5). Anything else (a nested message) is its text.
func FieldValue(block string) string {
	v := strings.TrimSpace(block)
	if i := strings.Index(v, ":"); i >= 0 {
		v = strings.TrimSpace(v[i+1:])
	}
	v = strings.TrimSpace(StripComments(v))
	if strings.HasPrefix(v, "{") && strings.HasSuffix(v, "}") {
		if joined, ok := JoinQuotedPieces(strings.TrimSpace(v[1 : len(v)-1])); ok {
			return joined
		}
	}
	if !strings.ContainsAny(v, " \t\n{") {
		for _, suf := range []string{"i64", "i32", "z"} {
			if t := strings.TrimSuffix(v, suf); t != v && t != "" && strings.IndexFunc(t, func(r rune) bool {
				return (r < '0' || r > '9') && r != '.' && r != '-' && r != '+' && r != 'e' && r != 'E'
			}) < 0 {
				return t
			}
		}
	}
	return v
}

// remarkStart is the index of the "#" that starts line's remark, outside
// quotes, or -1: where StripComments cuts the line. (protoscope's
// `hex` strings hold no "#" or quote.)
func remarkStart(line string) int {
	inDq, esc := false, false
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case inDq:
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inDq = false
			}
		case c == '"':
			inDq = true
		case c == '#':
			return i
		}
	}
	return -1
}

// StripComments drops "#" to the end of each line, outside quotes.
func StripComments(s string) string {
	var b strings.Builder
	inDq, esc := false, false
	skipping := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if skipping {
			if c == '\n' {
				skipping = false
				b.WriteByte(c)
			}
			continue
		}
		if inDq {
			b.WriteByte(c)
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inDq = false
			}
			continue
		}
		switch c {
		case '"':
			inDq = true
			b.WriteByte(c)
		case '#':
			skipping = true
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// JoinQuotedPieces reads s as only quoted strings separated by whitespace
// and returns them unquoted and joined; ok is false for anything else.
func JoinQuotedPieces(s string) (string, bool) {
	var out strings.Builder
	rest := strings.TrimSpace(s)
	if rest == "" {
		return "", false
	}
	for rest != "" {
		if rest[0] != '"' {
			return "", false
		}
		end := -1
		for i := 1; i < len(rest); i++ {
			if rest[i] == '\\' {
				i++
				continue
			}
			if rest[i] == '"' {
				end = i
				break
			}
		}
		if end < 0 {
			return "", false
		}
		piece, err := strconv.Unquote(rest[:end+1])
		if err != nil {
			return "", false
		}
		out.WriteString(piece)
		rest = strings.TrimSpace(rest[end+1:])
	}
	return out.String(), true
}

// FieldPath is the field-number path of field n under prefix ("" at the top).
func FieldPath(prefix string, n int) string {
	if prefix == "" {
		return strconv.Itoa(n)
	}
	return prefix + "." + strconv.Itoa(n)
}

// NestedMessage is the inside of a block's braces when they hold a message,
// not a string (protoscope writes a string as quoted pieces in braces).
func NestedMessage(block string) (string, bool) {
	open := IndexFirstOpenBrace(block)
	if open < 0 {
		return "", false
	}
	closeIdx := FindMatchingCloseBrace(block, open)
	if closeIdx <= open {
		return "", false
	}
	inner := block[open+1 : closeIdx]
	if _, isString := JoinQuotedPieces(strings.TrimSpace(inner)); isString {
		return "", false
	}
	return inner, true
}

// Indent is protoscope text with each field of a nested message on a line of its
// own, two spaces in from the field that holds it: canonicalizing leaves the
// first one on its parent's line, and none of them indented.
func Indent(s string) string { return indentBlocks(s, "", 0) }

func indentBlocks(s, by string, depth int) string {
	blocks := SplitTopLevelBlocks(strings.TrimSpace(s))
	if depth > MaxCanonDepth || len(blocks) > maxBlocks {
		return s
	}
	for i, block := range blocks {
		block = strings.TrimSpace(block)
		if inner, ok := NestedMessage(block); ok && strings.TrimSpace(inner) != "" && AllFields(inner) {
			open := IndexFirstOpenBrace(block)
			block = block[:open+1] + "\n" + indentBlocks(inner, by+"  ", depth+1) + "\n" + by + block[open+1+len(inner):]
		}
		blocks[i] = by + block
	}
	return strings.Join(blocks, "\n")
}

// AllFields reports whether every block of a braced value is a field
// ("N: …"): a message, not bytes written as hex or a packed list.
func AllFields(inner string) bool {
	for _, block := range SplitTopLevelBlocks(strings.TrimSpace(inner)) {
		block = strings.TrimSpace(block)
		if block == "" || strings.HasPrefix(block, "#") {
			continue
		}
		if BlockFieldNumber(block) < 0 {
			return false
		}
	}
	return true
}
