package mocknoise

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
	"unsafe"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// CorrelationsFromMock detects request→response value echoes on an HTTP mock: a
// scalar value in the recorded REQUEST body that looks application-minted and
// random (a UUID, long hex token, or high-entropy nonce) AND appears verbatim
// in the recorded RESPONSE body. Each such value becomes a FieldCorrelation so
// replay can bind the live request value and render it into the response,
// instead of replaying the stale recorded value (a mismatch) or masking it as
// noise (which hides regressions).
//
// Detection is STATIC — it reads only the recording — because an echoed value
// breaks request matching on the first replay (the live value differs), so
// there is no matched candidate to diff against; the recording is the only
// reliable source. It is deliberately conservative (see appRandomClass): a
// false positive would wildcard a field that must match exactly and collapse
// distinct calls. Scope: JSON request and response BODIES of an HTTP mock,
// and the values a Mongo write's answer echoes (mongoCorrelations). An HTTP
// mock's headers, URL query and non-JSON bodies are not read: a value there
// is matched as recorded. logger takes the line a Mongo mock with too many
// places to read gives (mongoCorrelations).
func CorrelationsFromMock(logger *zap.Logger, m *models.Mock) []models.FieldCorrelation {
	if m == nil {
		return nil
	}
	if m.Kind == models.Mongo {
		return mongoCorrelations(logger, m)
	}
	if m.Spec.HTTPReq == nil || m.Spec.HTTPResp == nil {
		return nil
	}
	// An answer with no body (a 204) echoes nothing, so its request, however
	// large, is not parsed either.
	if strings.TrimSpace(m.Spec.HTTPResp.Body) == "" {
		return nil
	}

	// Stream the request body in O(depth) memory, retaining only string scalars
	// accepted by appRandomClass (with duplicate-key last-wins invalidation
	// inside each object frame, matching json.Unmarshal + matcher.Flatten).
	reqMatches, ok := streamJSONStrings(m.Spec.HTTPReq.Body, func(v string) bool {
		_, match := appRandomClass(v)
		return match
	})
	if !ok || len(reqMatches) == 0 {
		return nil
	}

	// The request is read first, and the answer only for the app-random values
	// the request writes. This runs for every HTTP mock at replay start: an
	// answer to a call that writes none, or whose raw text cannot hold one, is
	// never parsed, so a large answer costs a few raw scans, not a parse and a
	// flatten of the whole document.
	written := make(map[string]string, len(reqMatches)) // app-random request value -> its class
	for _, e := range reqMatches {
		if _, exists := written[e.value]; !exists {
			if class, match := appRandomClass(e.value); match {
				written[e.value] = class
			}
		}
	}
	if len(written) == 0 || !answerMayHold(m.Spec.HTTPResp.Body, written) {
		return nil
	}

	// Stream the answer body in O(depth) memory, retaining only string scalars
	// that appear in written.
	respMatches, ok := streamJSONStrings(m.Spec.HTTPResp.Body, func(v string) bool {
		_, exists := written[v]
		return exists
	})
	if !ok || len(respMatches) == 0 {
		return nil
	}

	respByValue := make(map[string][]string, len(written))
	for _, e := range respMatches {
		respByValue[e.value] = append(respByValue[e.value], "body."+e.path)
	}

	var out []models.FieldCorrelation
	seen := make(map[string]struct{}, len(reqMatches))
	for _, e := range reqMatches {
		respPaths, echoed := respByValue[e.value] // only written values are indexed
		if !echoed {
			continue
		}
		reqPath := "body." + e.path
		if _, dup := seen[reqPath]; dup {
			continue
		}
		seen[reqPath] = struct{}{}
		rp := make([]string, len(respPaths))
		for i, p := range respPaths {
			rp[i] = strings.Clone(p)
		}
		sort.Strings(rp)
		out = append(out, models.FieldCorrelation{
			RequestPath:   strings.Clone(reqPath),
			ResponsePaths: rp,
			RecordedValue: strings.Clone(e.value),
			ValueClass:    written[e.value],
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RequestPath < out[j].RequestPath })
	return out
}

const (
	corrJSONMaxDepth    = 10000
	maxPooledCorrBytes  = 64 << 10
	compactDeadMinCount = 1024
)

type pooledCorrDec struct {
	buf     bytes.Buffer
	dec     *jsontext.Decoder
	keys    []string
	pathBuf []byte
	stack   []corrContainerFrame
}

var corrDecPool = sync.Pool{
	New: func() any {
		p := &pooledCorrDec{
			keys:    make([]string, 0, 16),
			pathBuf: make([]byte, 0, 128),
			stack:   make([]corrContainerFrame, 0, 16),
		}
		p.dec = jsontext.NewDecoder(
			&p.buf,
			jsontext.AllowInvalidUTF8(true),
			jsontext.AllowDuplicateNames(true),
		)
		return p
	},
}

type corrContainerFrame struct {
	isObject    bool
	openSeq     int
	deadInFrame int
}

type corrLiveRef struct {
	idx int
	seq int
}

type jsonStringMatch struct {
	path  string
	value string
	seq   int
	dead  bool
}

type entryRange struct {
	start int
	end   int
}

type jsonMatchWalker struct {
	body       string
	dec        *jsontext.Decoder
	keep       func(string) bool
	keys       []string
	pathBuf    []byte
	stack      []corrContainerFrame
	seq        int
	entries    []jsonStringMatch
	liveByPath map[string][]corrLiveRef
}

// readOnlyBytes returns a read-only []byte view of s without copying.
// Callers must never mutate the returned slice.
func readOnlyBytes(s string) []byte {
	if len(s) == 0 {
		return nil
	}
	return unsafe.Slice(unsafe.StringData(s), len(s))
}

// streamJSONStrings walks a single JSON document in O(depth) memory using
// encoding/json/jsontext and returns every string scalar accepted by keep
// together with its matcher.Flatten path, preserving document/array order,
// json.Unmarshal's last-key-wins duplicate-object-key semantics, and
// matcher.Flatten's sibling-key overwrite semantics for colliding dotted paths.
// Any syntax error, nesting past 10000, float64 out-of-range number, or
// trailing token after the root value returns (nil, false), identical to
// json.Unmarshal.
func streamJSONStrings(body string, keep func(string) bool) ([]jsonStringMatch, bool) {
	b := strings.TrimSpace(body)
	if b == "" {
		return nil, false
	}

	var w jsonMatchWalker
	w.body = b
	w.keep = keep

	if len(b) <= maxPooledCorrBytes {
		p := corrDecPool.Get().(*pooledCorrDec)
		p.buf = *bytes.NewBuffer(readOnlyBytes(b))
		p.dec.Reset(
			&p.buf,
			jsontext.AllowInvalidUTF8(true),
			jsontext.AllowDuplicateNames(true),
		)
		w.dec = p.dec
		w.keys = p.keys[:0]
		w.pathBuf = p.pathBuf[:0]
		w.stack = p.stack[:0]
		defer func() {
			clear(w.keys[:cap(w.keys)])
			if cap(w.keys) <= 64 {
				p.keys = w.keys[:0]
			} else {
				clear(p.keys[:cap(p.keys)])
				p.keys = p.keys[:0]
			}
			if cap(w.pathBuf) <= 4<<10 {
				p.pathBuf = w.pathBuf[:0]
			}
			if cap(w.stack) <= 64 {
				p.stack = w.stack[:0]
			}
			p.buf = bytes.Buffer{}
			p.dec.Reset(&p.buf)
			corrDecPool.Put(p)
		}()
	} else {
		w.dec = jsontext.NewDecoder(
			bytes.NewBuffer(readOnlyBytes(b)),
			jsontext.AllowInvalidUTF8(true),
			jsontext.AllowDuplicateNames(true),
		)
		w.keys = make([]string, 0, 16)
		w.pathBuf = make([]byte, 0, 128)
		w.stack = make([]corrContainerFrame, 0, 16)
	}

	if !w.walkValue(0) {
		return nil, false
	}
	if _, err := w.dec.ReadToken(); !errors.Is(err, io.EOF) {
		return nil, false
	}
	return w.entries, true
}

func skipCorrJSONWS(body string, off int) int {
	for off < len(body) {
		switch body[off] {
		case ' ', '\t', '\r', '\n', ':', ',':
			off++
		default:
			return off
		}
	}
	return off
}

func (w *jsonMatchWalker) readString() (string, bool) {
	start := skipCorrJSONWS(w.body, int(w.dec.InputOffset()))
	tok, err := w.dec.ReadToken()
	if err != nil || tok.Kind() != '"' {
		return "", false
	}
	end := int(w.dec.InputOffset())
	if end-start >= 2 && end <= len(w.body) && w.body[start] == '"' && w.body[end-1] == '"' {
		inner := w.body[start+1 : end-1]
		if strings.IndexByte(inner, '\\') < 0 && utf8.ValidString(inner) {
			return inner, true
		}
	}
	return tok.String(), true
}

func (w *jsonMatchWalker) currentPath() string {
	keys := w.keys
	for len(keys) > 0 && keys[len(keys)-1] == "" {
		keys = keys[:len(keys)-1]
	}
	if len(keys) == 0 {
		return ""
	}
	if len(keys) == 1 {
		return keys[0]
	}
	w.pathBuf = w.pathBuf[:0]
	for i, k := range keys {
		if i > 0 {
			w.pathBuf = append(w.pathBuf, '.')
		}
		w.pathBuf = append(w.pathBuf, k...)
	}
	return string(w.pathBuf)
}

func (w *jsonMatchWalker) findLCADepth(seq int) int {
	lo, hi := 0, len(w.stack)
	for lo < hi {
		mid := lo + (hi-lo)/2
		if w.stack[mid].openSeq < seq {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo - 1
}

// killPathCollisions invalidates earlier live entries with the same flattened
// path whenever their lowest common ancestor with the current leaf is a JSON
// object (sibling keys overwrite in matcher.Flatten; array elements append).
func (w *jsonMatchWalker) killPathCollisions(path string) {
	refs := w.liveByPath[path]
	if len(refs) == 0 {
		return
	}
	for len(refs) > 0 {
		ref := refs[len(refs)-1]
		if w.entries[ref.idx].dead {
			refs = refs[:len(refs)-1]
			continue
		}
		d := w.findLCADepth(ref.seq)
		if d < 0 || !w.stack[d].isObject {
			break
		}
		w.entries[ref.idx].dead = true
		w.stack[d].deadInFrame++
		refs = refs[:len(refs)-1]
	}
	if len(refs) == 0 {
		delete(w.liveByPath, path)
	} else {
		w.liveByPath[path] = refs
	}
}

func (w *jsonMatchWalker) dropLiveFrom(start int) {
	for i := len(w.entries) - 1; i >= start; i-- {
		p := w.entries[i].path
		refs := w.liveByPath[p]
		for len(refs) > 0 && refs[len(refs)-1].idx >= start {
			refs = refs[:len(refs)-1]
		}
		if len(refs) == 0 {
			delete(w.liveByPath, p)
		} else {
			w.liveByPath[p] = refs
		}
	}
}

func (w *jsonMatchWalker) compactDead(frameStart int) {
	if len(w.liveByPath) > 0 {
		w.dropLiveFrom(frameStart)
	}
	dst := frameStart
	for i := frameStart; i < len(w.entries); i++ {
		if !w.entries[i].dead {
			w.entries[dst] = w.entries[i]
			if w.liveByPath != nil {
				p := w.entries[dst].path
				w.liveByPath[p] = append(w.liveByPath[p], corrLiveRef{idx: dst, seq: w.entries[dst].seq})
			}
			dst++
		}
	}
	clear(w.entries[dst:])
	w.entries = w.entries[:dst]
}

func (w *jsonMatchWalker) compactFrame(frameStart int, keyRanges map[string]entryRange) {
	if len(w.liveByPath) > 0 {
		w.dropLiveFrom(frameStart)
	}
	n := len(w.entries) - frameStart
	remap := make([]int, n+1)
	dst := frameStart
	for i := 0; i < n; i++ {
		remap[i] = dst
		if !w.entries[frameStart+i].dead {
			w.entries[dst] = w.entries[frameStart+i]
			if w.liveByPath != nil {
				p := w.entries[dst].path
				w.liveByPath[p] = append(w.liveByPath[p], corrLiveRef{idx: dst, seq: w.entries[dst].seq})
			}
			dst++
		}
	}
	remap[n] = dst
	clear(w.entries[dst:])
	w.entries = w.entries[:dst]
	for k, r := range keyRanges {
		ns, ne := remap[r.start-frameStart], remap[r.end-frameStart]
		if ns == ne {
			delete(keyRanges, k)
		} else {
			keyRanges[k] = entryRange{start: ns, end: ne}
		}
	}
}

func (w *jsonMatchWalker) walkValue(depth int) bool {
	switch w.dec.PeekKind() {
	case '{':
		if depth+1 > corrJSONMaxDepth {
			return false
		}
		if _, err := w.dec.ReadToken(); err != nil {
			return false
		}
		frameStart := len(w.entries)
		frameDepth := len(w.stack)
		w.stack = append(w.stack, corrContainerFrame{isObject: true, openSeq: w.seq})
		var keyRanges map[string]entryRange
		for w.dec.PeekKind() != '}' {
			if w.dec.PeekKind() != '"' {
				return false
			}
			key, ok := w.readString()
			if !ok {
				return false
			}
			if keyRanges != nil {
				if prev, dup := keyRanges[key]; dup {
					if prev.end == len(w.entries) {
						for i := prev.start; i < len(w.entries); i++ {
							if w.entries[i].dead {
								w.stack[frameDepth].deadInFrame--
							}
						}
						if len(w.liveByPath) > 0 {
							w.dropLiveFrom(prev.start)
						}
						clear(w.entries[prev.start:])
						w.entries = w.entries[:prev.start]
					} else {
						for i := prev.start; i < prev.end; i++ {
							if !w.entries[i].dead {
								w.entries[i].dead = true
								w.stack[frameDepth].deadInFrame++
							}
						}
					}
					delete(keyRanges, key)
					if w.stack[frameDepth].deadInFrame > compactDeadMinCount && w.stack[frameDepth].deadInFrame*2 >= len(w.entries)-frameStart {
						w.compactFrame(frameStart, keyRanges)
						w.stack[frameDepth].deadInFrame = 0
					}
				}
			}
			w.seq++
			keyStart := len(w.entries)
			w.keys = append(w.keys, key)
			ok = w.walkValue(depth + 1)
			w.keys = w.keys[:len(w.keys)-1]
			if !ok {
				return false
			}
			if len(w.entries) > keyStart {
				if keyRanges == nil {
					keyRanges = make(map[string]entryRange, 4)
				}
				keyRanges[key] = entryRange{start: keyStart, end: len(w.entries)}
			}
			if w.stack[frameDepth].deadInFrame > compactDeadMinCount && w.stack[frameDepth].deadInFrame*2 >= len(w.entries)-frameStart {
				w.compactFrame(frameStart, keyRanges)
				w.stack[frameDepth].deadInFrame = 0
			}
		}
		if _, err := w.dec.ReadToken(); err != nil {
			return false
		}
		if w.stack[frameDepth].deadInFrame > 0 {
			w.compactDead(frameStart)
		}
		w.stack = w.stack[:frameDepth]
		return true

	case '[':
		if depth+1 > corrJSONMaxDepth {
			return false
		}
		if _, err := w.dec.ReadToken(); err != nil {
			return false
		}
		frameDepth := len(w.stack)
		w.stack = append(w.stack, corrContainerFrame{isObject: false, openSeq: w.seq})
		for w.dec.PeekKind() != ']' {
			w.seq++
			if !w.walkValue(depth + 1) {
				return false
			}
		}
		if _, err := w.dec.ReadToken(); err != nil {
			return false
		}
		w.stack = w.stack[:frameDepth]
		return true

	case '"':
		v, ok := w.readString()
		if !ok {
			return false
		}
		keep := w.keep(v)
		if keep || len(w.liveByPath) > 0 {
			p := w.currentPath()
			if len(w.liveByPath) > 0 {
				w.killPathCollisions(p)
			}
			if keep {
				idx := len(w.entries)
				w.entries = append(w.entries, jsonStringMatch{
					path:  p,
					value: v,
					seq:   w.seq,
				})
				if w.liveByPath == nil {
					w.liveByPath = make(map[string][]corrLiveRef, 4)
				}
				w.liveByPath[p] = append(w.liveByPath[p], corrLiveRef{idx: idx, seq: w.seq})
			}
		}
		return true

	case '0':
		tok, err := w.dec.ReadToken()
		if err != nil {
			return false
		}
		if _, err := tok.Float(); err != nil {
			return false
		}
		if len(w.liveByPath) > 0 {
			w.killPathCollisions(w.currentPath())
		}
		return true

	case 't', 'f', 'n':
		if _, err := w.dec.ReadToken(); err != nil {
			return false
		}
		if len(w.liveByPath) > 0 {
			w.killPathCollisions(w.currentPath())
		}
		return true

	default:
		return false
	}
}

// answerMayHold reports, from a JSON answer's raw text and without parsing
// it, whether the answer can carry a string equal to one of the written
// values. False only when it cannot: a written value is a run of the
// characters [0-9A-Za-z_-] with at most whitespace around it (appRandomClass),
// and JSON writes each of those characters either as itself or as a \u
// escape. So an answer whose text holds no written run, and escapes none of
// those characters, holds no written value.
func answerMayHold(body string, written map[string]string) bool {
	for v := range written {
		if strings.Contains(body, strings.TrimSpace(v)) {
			return true
		}
	}
	return escapesAValueChar(body)
}

// escapesAValueChar reports whether body holds a \uXXXX escape of a character
// an app-random value is made of. Encoders write those characters as
// themselves, so this is rare; an escaped backslash before a u counts too,
// which only makes the answer be parsed.
func escapesAValueChar(body string) bool {
	for rest := body; ; {
		i := strings.Index(rest, `\u`)
		if i < 0 {
			return false
		}
		rest = rest[i+2:]
		if len(rest) < 4 {
			return false
		}
		// Not four hex digits reads as 0, which is not a value character.
		r, _ := strconv.ParseUint(rest[:4], 16, 16)
		if isValueChar(rune(r)) {
			return true
		}
	}
}

// isValueChar reports whether r is one of [0-9A-Za-z_-], the characters every
// value appRandomClass accepts is made of. answerMayHold is exact only while
// that holds and while JSON writes none of them with a short escape such as
// the one for '/'. A test parses the class regexes and fails when one can
// match any other character; two more put runes and pairs of characters into
// a value of each class and fail when appRandomClass then accepts any other.
func isValueChar(r rune) bool {
	return r == '-' || r == '_' || ('0' <= r && r <= '9') || ('A' <= r && r <= 'Z') || ('a' <= r && r <= 'z')
}

var (
	uuidRe  = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	hexRe   = regexp.MustCompile(`^[0-9a-fA-F]{16,}$`)
	nonceRe = regexp.MustCompile(`^[0-9A-Za-z_-]{20,}$`)
)

// appRandomClass reports whether v looks like a per-request application-minted
// random value and names its class. Conservative by design — it accepts only
// a UUID, a long hex token that actually contains hex letters (so a long
// decimal id or timestamp is NOT mistaken for random), or a long mixed
// letters+digits nonce; it rejects short strings, pure integers, and all-alpha
// words (names, enum labels). A false positive here would wrongly wildcard a
// field that must match exactly.
func appRandomClass(v string) (string, bool) {
	if len(v) < 16 {
		return "", false
	}
	s := strings.TrimSpace(v)
	if len(s) < 16 {
		return "", false
	}
	switch {
	case uuidRe.MatchString(s):
		return "uuid", true
	case hexRe.MatchString(s) && hasHexLetter(s):
		return "hex", true
	case nonceRe.MatchString(s) && hasMixedEntropy(s):
		return "nonce", true
	}
	return "", false
}

// hasHexLetter reports whether s contains at least one a-f/A-F hex letter, so a
// long run of decimal digits (an id or epoch) is not classified as a hex token.
func hasHexLetter(s string) bool {
	for _, r := range s {
		if (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F') {
			return true
		}
	}
	return false
}

// hasMixedEntropy requires both a letter and a digit, filtering out long
// all-alpha words and long all-digit values that are not high-entropy nonces.
func hasMixedEntropy(s string) bool {
	var hasAlpha, hasDigit bool
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			hasDigit = true
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
			hasAlpha = true
		}
	}
	return hasAlpha && hasDigit
}

// MaterializeCorrelations computes and stores request→response echo
// correlations on a mock at replay-ingest — once, before the mock enters the
// concurrent runtime pool — so the honor-on-replay matcher has them without a
// per-match recompute or a shared-pointer mutation race. No-op when the mock
// already carries correlations (a learn pass or disk already set them) or has
// none to find. Detection is static (reads only the recording), so this is the
// natural place to run it. It only populates an in-memory field; the replay
// gate controls whether honor acts on it.
//
// Under the proven switch nothing is detected: what a value looks like
// decides nothing there. The learn step writes an echo as a variable of its
// call instead (models.MockVariable.Echo), from what changed between the
// recording and its replay.
func MaterializeCorrelations(logger *zap.Logger, m *models.Mock) {
	if m == nil || len(m.Spec.Correlations) > 0 || provenswitch.On() {
		return
	}
	if c := CorrelationsFromMock(logger, m); len(c) > 0 {
		m.Spec.Correlations = c
	}
}
