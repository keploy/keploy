package http

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"io"
	"maps"
	"math"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
)

// rootRelPath strips the kind-agnostic "body." prefix from a correlation path,
// yielding the dotted JSON path used to compare and capture within the body.
func rootRelPath(p string) string {
	return strings.TrimPrefix(p, "body.")
}

const (
	httpCorrJSONMaxDepth = 10000
	maxPooledFlatBytes   = 64 << 10
	flatCompactDeadMin   = 1024
)

type pooledFlatDec struct {
	buf     bytes.Buffer
	dec     *jsontext.Decoder
	keys    []string
	pathBuf []byte
	stack   []flatContainerFrame
}

var flatDecPool = sync.Pool{
	New: func() any {
		p := &pooledFlatDec{
			keys:    make([]string, 0, 16),
			pathBuf: make([]byte, 0, 128),
			stack:   make([]flatContainerFrame, 0, 16),
		}
		p.dec = jsontext.NewDecoder(
			&p.buf,
			jsontext.AllowInvalidUTF8(true),
			jsontext.AllowDuplicateNames(true),
		)
		return p
	},
}

type flatContainerFrame struct {
	isObject    bool
	openSeq     int
	deadInFrame int
}

type flatLiveRef struct {
	idx int
	seq int
}

type flatEntry struct {
	path      string
	value     string
	seq       int
	foldedIdx int32
	dead      bool
}

type flatRange struct {
	start int
	end   int
}

type jsonFlatWalker struct {
	body              []byte
	dec               *jsontext.Decoder
	keys              []string
	pathBuf           []byte
	stack             []flatContainerFrame
	seq               int
	entries           []flatEntry
	folded            [][]string
	liveByPath        map[string][]flatLiveRef
	collisionTracking bool
	hasArray          bool
}

// flattenJSONBytes streams a JSON body via encoding/json/jsontext into
// matcher.Flatten's path->values map without materializing an intermediate
// interface{} DOM or copying the input bytes. Consecutive array scalars are
// folded into slice-backed entries, and dotted/empty-key collision tracking is
// enabled lazily only when an empty or dotted object key is encountered.
func flattenJSONBytes(body []byte) map[string][]string {
	b := bytes.TrimSpace(body)
	if len(b) == 0 {
		return nil
	}

	var w jsonFlatWalker
	w.body = b

	if len(b) <= maxPooledFlatBytes {
		p := flatDecPool.Get().(*pooledFlatDec)
		p.buf = *bytes.NewBuffer(b)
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
			flatDecPool.Put(p)
		}()
	} else {
		w.dec = jsontext.NewDecoder(
			bytes.NewBuffer(b),
			jsontext.AllowInvalidUTF8(true),
			jsontext.AllowDuplicateNames(true),
		)
		w.keys = make([]string, 0, 16)
		w.pathBuf = make([]byte, 0, 128)
		w.stack = make([]flatContainerFrame, 0, 16)
	}

	if !w.walkValue(0) {
		return nil
	}
	if _, err := w.dec.ReadToken(); !errors.Is(err, io.EOF) {
		return nil
	}
	if len(w.entries) == 0 {
		return make(map[string][]string)
	}
	if !w.hasArray {
		out := make(map[string][]string, len(w.entries))
		slab := make([]string, len(w.entries))
		for i := range w.entries {
			slab[i] = w.entries[i].value
			out[w.entries[i].path] = slab[i : i+1 : i+1]
		}
		return out
	}
	if len(w.entries) <= 8 {
		out := make(map[string][]string, len(w.entries))
		for i := range w.entries {
			e := &w.entries[i]
			if e.foldedIdx > 0 {
				vs := w.folded[e.foldedIdx-1]
				w.folded[e.foldedIdx-1] = nil
				if out[e.path] == nil {
					out[e.path] = vs
				} else {
					out[e.path] = append(out[e.path], vs...)
				}
			} else {
				out[e.path] = append(out[e.path], e.value)
			}
		}
		return out
	}
	counts := make(map[string]int)
	for i := range w.entries {
		e := &w.entries[i]
		if e.foldedIdx > 0 {
			counts[e.path] += len(w.folded[e.foldedIdx-1])
		} else {
			counts[e.path]++
		}
	}
	singleCount := 0
	for _, c := range counts {
		if c == 1 {
			singleCount++
		}
	}
	var slab []string
	if singleCount > 0 {
		slab = make([]string, singleCount)
	}
	slabIdx := 0
	out := make(map[string][]string, len(counts))
	for i := range w.entries {
		e := &w.entries[i]
		if e.foldedIdx > 0 {
			vs := w.folded[e.foldedIdx-1]
			w.folded[e.foldedIdx-1] = nil
			if existing, ok := out[e.path]; !ok {
				if len(vs) == counts[e.path] {
					out[e.path] = vs
				} else {
					dst := make([]string, len(vs), counts[e.path])
					copy(dst, vs)
					out[e.path] = dst
				}
			} else {
				out[e.path] = append(existing, vs...)
			}
		} else {
			if counts[e.path] == 1 {
				slab[slabIdx] = e.value
				out[e.path] = slab[slabIdx : slabIdx+1 : slabIdx+1]
				slabIdx++
			} else if existing, ok := out[e.path]; !ok {
				dst := make([]string, 1, counts[e.path])
				dst[0] = e.value
				out[e.path] = dst
			} else {
				out[e.path] = append(existing, e.value)
			}
		}
	}
	return out
}

func (w *jsonFlatWalker) readString() (string, bool) {
	start := skipJSONWS(w.body, int(w.dec.InputOffset()))
	tok, err := w.dec.ReadToken()
	if err != nil || tok.Kind() != '"' {
		return "", false
	}
	end := int(w.dec.InputOffset())
	if end-start >= 2 && end <= len(w.body) && w.body[start] == '"' && w.body[end-1] == '"' {
		inner := w.body[start+1 : end-1]
		if bytes.IndexByte(inner, '\\') < 0 && utf8.Valid(inner) {
			return string(inner), true
		}
	}
	return tok.String(), true
}

func (w *jsonFlatWalker) currentPath() string {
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

func (w *jsonFlatWalker) findLCADepth(seq int) int {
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

func (w *jsonFlatWalker) releaseFolded(e *flatEntry) {
	if e.foldedIdx > 0 {
		w.folded[e.foldedIdx-1] = nil
		e.foldedIdx = 0
	}
}

func (w *jsonFlatWalker) enableCollisionTracking() {
	w.collisionTracking = true
	capHint := len(w.entries)
	if capHint < 8 {
		capHint = 8
	}
	w.liveByPath = make(map[string][]flatLiveRef, capHint)
	for i := range w.entries {
		if !w.entries[i].dead {
			p := w.entries[i].path
			w.liveByPath[p] = append(w.liveByPath[p], flatLiveRef{idx: i, seq: w.entries[i].seq})
		}
	}
}

// killPathCollisions invalidates earlier live entries with the same flattened
// path whenever their lowest common ancestor with the current leaf is a JSON
// object (sibling keys overwrite in matcher.Flatten; array elements append).
func (w *jsonFlatWalker) killPathCollisions(path string) {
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
		w.releaseFolded(&w.entries[ref.idx])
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

func (w *jsonFlatWalker) dropLiveFrom(start int) {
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

func (w *jsonFlatWalker) emitScalar(val string) {
	p := w.currentPath()
	// Fold consecutive scalar elements belonging to the same open array into
	// a single slice-backed entry instead of allocating one flatEntry per leaf.
	if n := len(w.entries); n > 0 && len(w.stack) > 0 {
		top := w.stack[len(w.stack)-1]
		if !top.isObject {
			last := &w.entries[n-1]
			if !last.dead && last.seq > top.openSeq && last.path == p {
				if last.foldedIdx == 0 {
					if len(w.folded) < math.MaxInt32 {
						w.folded = append(w.folded, []string{last.value, val})
						last.foldedIdx = int32(len(w.folded))
						last.value = ""
						return
					}
				} else {
					fi := last.foldedIdx - 1
					w.folded[fi] = append(w.folded[fi], val)
					return
				}
			}
		}
	}
	if w.collisionTracking {
		w.killPathCollisions(p)
	}
	idx := len(w.entries)
	w.entries = append(w.entries, flatEntry{path: p, value: val, seq: w.seq})
	if w.collisionTracking {
		w.liveByPath[p] = append(w.liveByPath[p], flatLiveRef{idx: idx, seq: w.seq})
	}
}

func (w *jsonFlatWalker) compactDead(frameStart int) {
	if w.collisionTracking {
		w.dropLiveFrom(frameStart)
	}
	dst := frameStart
	for i := frameStart; i < len(w.entries); i++ {
		if !w.entries[i].dead {
			w.entries[dst] = w.entries[i]
			if w.collisionTracking {
				p := w.entries[dst].path
				w.liveByPath[p] = append(w.liveByPath[p], flatLiveRef{idx: dst, seq: w.entries[dst].seq})
			}
			dst++
		}
	}
	clear(w.entries[dst:])
	w.entries = w.entries[:dst]
}

func (w *jsonFlatWalker) compactFrame(frameStart int, keyRanges map[string]flatRange) {
	if w.collisionTracking {
		w.dropLiveFrom(frameStart)
	}
	n := len(w.entries) - frameStart
	remap := make([]int, n+1)
	dst := frameStart
	for i := 0; i < n; i++ {
		remap[i] = dst
		if !w.entries[frameStart+i].dead {
			w.entries[dst] = w.entries[frameStart+i]
			if w.collisionTracking {
				p := w.entries[dst].path
				w.liveByPath[p] = append(w.liveByPath[p], flatLiveRef{idx: dst, seq: w.entries[dst].seq})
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
			keyRanges[k] = flatRange{start: ns, end: ne}
		}
	}
}

func (w *jsonFlatWalker) walkValue(depth int) bool {
	switch w.dec.PeekKind() {
	case '{':
		if depth+1 > httpCorrJSONMaxDepth {
			return false
		}
		if _, err := w.dec.ReadToken(); err != nil {
			return false
		}
		frameStart := len(w.entries)
		frameDepth := len(w.stack)
		w.stack = append(w.stack, flatContainerFrame{isObject: true, openSeq: w.seq})
		var keyRanges map[string]flatRange
		for w.dec.PeekKind() != '}' {
			if w.dec.PeekKind() != '"' {
				return false
			}
			key, ok := w.readString()
			if !ok {
				return false
			}
			if !w.collisionTracking && (key == "" || strings.IndexByte(key, '.') >= 0) {
				w.enableCollisionTracking()
			}
			if keyRanges != nil {
				if prev, dup := keyRanges[key]; dup {
					if prev.end == len(w.entries) {
						for i := prev.start; i < len(w.entries); i++ {
							if w.entries[i].dead {
								w.stack[frameDepth].deadInFrame--
							} else {
								w.releaseFolded(&w.entries[i])
							}
						}
						if w.collisionTracking {
							w.dropLiveFrom(prev.start)
						}
						clear(w.entries[prev.start:])
						w.entries = w.entries[:prev.start]
					} else {
						for i := prev.start; i < prev.end; i++ {
							if !w.entries[i].dead {
								w.releaseFolded(&w.entries[i])
								w.entries[i].dead = true
								w.stack[frameDepth].deadInFrame++
							}
						}
					}
					delete(keyRanges, key)
					if w.stack[frameDepth].deadInFrame > flatCompactDeadMin && w.stack[frameDepth].deadInFrame*2 >= len(w.entries)-frameStart {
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
					keyRanges = make(map[string]flatRange, 4)
				}
				keyRanges[key] = flatRange{start: keyStart, end: len(w.entries)}
			}
			if w.stack[frameDepth].deadInFrame > flatCompactDeadMin && w.stack[frameDepth].deadInFrame*2 >= len(w.entries)-frameStart {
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
		if depth+1 > httpCorrJSONMaxDepth {
			return false
		}
		if _, err := w.dec.ReadToken(); err != nil {
			return false
		}
		w.hasArray = true
		frameDepth := len(w.stack)
		w.stack = append(w.stack, flatContainerFrame{isObject: false, openSeq: w.seq})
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
		w.emitScalar(v)
		return true

	case '0':
		tok, err := w.dec.ReadToken()
		if err != nil {
			return false
		}
		f, err := tok.Float()
		if err != nil {
			return false
		}
		w.emitScalar(strconv.FormatFloat(f, 'E', -1, 64))
		return true

	case 't':
		if _, err := w.dec.ReadToken(); err != nil {
			return false
		}
		w.emitScalar("true")
		return true

	case 'f':
		if _, err := w.dec.ReadToken(); err != nil {
			return false
		}
		w.emitScalar("false")
		return true

	case 'n':
		if _, err := w.dec.ReadToken(); err != nil {
			return false
		}
		w.emitScalar("")
		return true

	default:
		return false
	}
}

// correlationMatch selects a mock whose request carries an app-random value the
// dependency echoes back (Spec.Correlations). On replay the app mints a NEW
// value, so the live request never byte-matches the recording — this compares
// every NON-correlated field exactly (treating each correlated RequestPath as
// ignorable) and, on a full match, captures the live value at each correlated
// path. It returns the matched mock and the bindings (RequestPath -> live
// value) the response render uses. JSON request bodies only (v1), matching the
type correlationHit struct {
	mock     *models.Mock
	bindings map[string]string
}

// detector's scope; non-JSON or non-correlated mocks fall through to the normal
// cascade.
func (h *HTTP) correlationMatch(liveBody []byte, schemaMatched []*models.Mock, enabled bool) (bool, *models.Mock, map[string]string) {
	hits := h.correlationMatches(liveBody, schemaMatched, enabled)
	if len(hits) == 0 {
		return false, nil, nil
	}
	return true, hits[0].mock, hits[0].bindings
}

// correlationMatches returns every mock in schemaMatched that matches liveBody
// on all non-correlated fields with complete scalar bindings, preserving order.
func (h *HTTP) correlationMatches(liveBody []byte, schemaMatched []*models.Mock, enabled bool) []correlationHit {
	if !enabled {
		return nil
	}
	hasCorrelated := false
	for _, m := range schemaMatched {
		if m != nil && len(m.Spec.Correlations) > 0 && m.Spec.HTTPReq != nil {
			hasCorrelated = true
			break
		}
	}
	if !hasCorrelated || !pkg.IsJSON(liveBody) {
		return nil
	}
	liveFlat := flattenJSONBytes(liveBody)
	if len(liveFlat) == 0 {
		return nil
	}
	var hits []correlationHit
	for _, m := range schemaMatched {
		if m == nil || len(m.Spec.Correlations) == 0 || m.Spec.HTTPReq == nil {
			continue
		}
		recFlat := flattenJSONBytes(readOnlyStringBytes(m.Spec.HTTPReq.Body))
		if len(recFlat) == 0 {
			continue
		}
		// The correlated paths are matched by EXACT equality (a map-key set), not
		// substring — a field named "id" must not swallow "userId"/"orderId".
		// A bare-scalar body flattens to the "" path; refuse to correlate it
		// (ignoring "" would exclude the whole body).
		correlated := make(map[string]bool, len(m.Spec.Correlations))
		bareScalar := false
		for _, c := range m.Spec.Correlations {
			p := rootRelPath(c.RequestPath)
			if p == "" {
				bareScalar = true
				break
			}
			correlated[p] = true
		}
		if bareScalar {
			continue
		}
		// Every NON-correlated field must match exactly, and the live body must
		// carry no extra (non-correlated) field the recording lacks — stricter
		// than the lenient key-schema path, so a correlated mock is never served
		// on a request that differs anywhere but the echoed value.
		if !nonCorrelatedFieldsMatch(recFlat, liveFlat, correlated) {
			continue
		}
		// Capture the live scalar value at each correlated path; all must be a
		// single present value (an absent or array-valued path is not a bind).
		bindings := make(map[string]string, len(m.Spec.Correlations))
		complete := true
		for _, c := range m.Spec.Correlations {
			lv, present := liveFlat[rootRelPath(c.RequestPath)]
			if !present || len(lv) != 1 {
				complete = false
				break
			}
			bindings[c.RequestPath] = lv[0]
		}
		if !complete {
			continue
		}
		hits = append(hits, correlationHit{mock: m, bindings: bindings})
	}
	return hits
}

// nonCorrelatedFieldsMatch reports whether recorded and live flattened JSON
// bodies are identical on every path EXCEPT the exact correlated paths: each
// recorded non-correlated path must be present in live with equal values, and
// live must carry no non-correlated path absent from the recording (additions
// are rejected — ChangedJSONFieldPaths does not report them, which would make a
// correlated mock match a strictly-larger request).
func nonCorrelatedFieldsMatch(rec, live map[string][]string, correlated map[string]bool) bool {
	for path, recVals := range rec {
		if correlated[path] {
			continue
		}
		if liveVals, ok := live[path]; !ok || !equalStrs(recVals, liveVals) {
			return false
		}
	}
	for path := range live {
		if correlated[path] {
			continue
		}
		if _, ok := rec[path]; !ok {
			return false
		}
	}
	return true
}

func equalStrs(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// renderCorrelations returns a serve-safe copy of served with each correlated
// RecordedValue replaced by the captured live value in the response body and
// headers. Value substitution (not a JSON path-set) is correct and robust here
// because correlated values are app-random and effectively unique (see
// appRandomClass): a mis-replacement elsewhere is astronomically unlikely, and
// it naturally covers echoes in arrays, headers (Location/ETag/Set-Cookie) and
// non-JSON response bodies. It copies HTTPResp and its Header before mutating so
// the pooled mock (which withResponse may return directly) is never touched.
func renderCorrelations(served *models.Mock, bindings map[string]string) *models.Mock {
	if served == nil || len(bindings) == 0 || len(served.Spec.Correlations) == 0 || served.Spec.HTTPResp == nil {
		return served
	}
	out := served.ShallowCopy()
	rc := *out.Spec.HTTPResp
	rc.Header = maps.Clone(rc.Header)
	changed := false
	for _, c := range out.Spec.Correlations {
		live, ok := bindings[c.RequestPath]
		if !ok || c.RecordedValue == "" || live == "" || live == c.RecordedValue {
			continue
		}
		rc.Body = strings.ReplaceAll(rc.Body, c.RecordedValue, live)
		for k, v := range rc.Header {
			rc.Header[k] = strings.ReplaceAll(v, c.RecordedValue, live)
		}
		changed = true
	}
	if !changed {
		return served
	}
	out.Spec.HTTPResp = &rc
	return out
}
