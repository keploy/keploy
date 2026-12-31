package proxy

import (
	"bytes"
	"encoding"
	"encoding/gob"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sync"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/models"
)

// gobRecords encodes what a DiskMocks stores as one gob stream, and decodes
// it with decoders that live as long as the store.
//
// A new gob.Decoder compiles a decoding engine for every type it meets, and
// that compile was most of what a read cost while each record was a gob
// stream of its own with a decoder of its own. So the store writes every
// record with one gob.Encoder, which sends each type's definition once, in
// the first record that uses it, and keeps decoders that have read those
// definitions.
//
// A record that sends a definition is a lesson: it is kept as written, and
// the record stored is the value encoded again, now with every type it uses
// already sent, so it carries no definition. A definition can arrive either as
// a top-level gob type-definition message (opening with a negative type id) or
// nested inside an interface value's message when a previously unseen concrete
// type sits inside an interface value (such as a MySQL parameter's
// map[string]interface{} inside a packet).
//
// To avoid encoding every steady-state mock twice, encodeLocked tracks which
// concrete types have already been seen inside interface values (walking only
// struct/slice/map subtrees whose static type can reach an interface) and
// checks whether the encoded output opened with a top-level type-definition
// message. Steady-state records introduce no new interface concrete types and
// carry no top-level type definitions, so they encode exactly once. Only the
// rare records that introduce a new type perform a second encode to separate
// the lesson from the definition-free record.
//
// A kept decoder first reads the lessons in the order they were written,
// decoding their values and dropping them, and then reads any record. What
// it decodes is what a new decoder decodes from the record written alone,
// into a new value each time, so every read is a copy no other caller holds.
//
// A failed encode, or a lesson the store failed to keep, can leave the
// encoder having sent a definition no lesson holds, so from then on the store
// writes each record as a gob stream of its own, read by a new decoder, as
// before (freshFrom).
type gobRecords struct {
	// Writer side; the store's mu guards it.
	enc       *gob.Encoder
	encBuf    bytes.Buffer
	lessons   []lesson
	seenTypes map[reflect.Type]struct{}
	// freshFrom is the offset from which every record is a gob stream of its
	// own: math.MaxInt64 until an encode fails or Finalize releases the writer.
	freshFrom int64

	// Reader side.
	mu      sync.Mutex
	free    []*keptDecoder
	built   atomic.Int64 // gob decoders made (DecodersBuilt)
	encodes atomic.Int64 // gob record encodes performed (Encodes)
}

// lesson locates a record as first written: the type definitions it sent
// and its value. resp marks a spilled response's.
type lesson struct {
	off  int64
	n    int
	resp bool
}

// maxKeptDecoders bounds the idle kept decoders: one per reader in flight is
// enough, and a burst above it builds decoders that are then dropped.
const maxKeptDecoders = 32

// standaloneSpillGobMinBytes is the response-size floor above which spilled
// response blobs encode/decode as standalone gob streams so multi-megabyte
// answers never pin giant type lessons or grow pooled encoder/decoder buffers.
const standaloneSpillGobMinBytes = 256 * 1024

// maxPooledGobBufBytes caps retained encBuf and pooled keptDecoder buffers.
const maxPooledGobBufBytes = 1 << 20

// keptDecoder is a gob.Decoder kept across records, with how many of the
// store's lessons it has read.
type keptDecoder struct {
	dec  *gob.Decoder
	in   bytes.Reader
	read int
}

// errGobRecord reports a record a kept decoder did not read exactly.
var errGobRecord = errors.New("gob record: not read whole")

func newGobRecords() gobRecords { return gobRecords{freshFrom: math.MaxInt64} }

var (
	gobEncoderType      = reflect.TypeOf((*gob.GobEncoder)(nil)).Elem()
	binaryMarshalerType = reflect.TypeOf((*encoding.BinaryMarshaler)(nil)).Elem()

	typeHasIfaceCache sync.Map // reflect.Type -> bool
	ifaceFieldsCache  sync.Map // reflect.Type -> []int (exported struct fields that can reach an interface)
)

// implementsExternalGob reports whether gob encodes t via GobEncoder or
// BinaryMarshaler rather than descending into its fields. (encoding/gob does
// not treat encoding.TextMarshaler as an external gob encoder.)
func implementsExternalGob(t reflect.Type) bool {
	if t.Implements(gobEncoderType) || t.Implements(binaryMarshalerType) {
		return true
	}
	pt := reflect.PointerTo(t)
	return pt.Implements(gobEncoderType) || pt.Implements(binaryMarshalerType)
}

// typeHasInterface reports whether values of static type t can contain any
// interface value that encoding/gob inspects. Cached per reflect.Type.
func typeHasInterface(t reflect.Type) bool {
	if t == nil {
		return false
	}
	if v, ok := typeHasIfaceCache.Load(t); ok {
		return v.(bool)
	}
	res := computeTypeHasInterface(t, make(map[reflect.Type]bool))
	typeHasIfaceCache.Store(t, res)
	return res
}

func computeTypeHasInterface(t reflect.Type, visiting map[reflect.Type]bool) bool {
	if t == nil {
		return false
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() == reflect.Interface {
		return true
	}
	if implementsExternalGob(t) {
		return false
	}
	if visiting[t] {
		return false
	}
	visiting[t] = true
	switch t.Kind() {
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if f.IsExported() && computeTypeHasInterface(f.Type, visiting) {
				return true
			}
		}
		return false
	case reflect.Slice, reflect.Array:
		return computeTypeHasInterface(t.Elem(), visiting)
	case reflect.Map:
		return computeTypeHasInterface(t.Key(), visiting) || computeTypeHasInterface(t.Elem(), visiting)
	default:
		return false
	}
}

// ifaceStructFields returns the indices of exported fields on struct type t
// whose static type can reach an interface. Cached per reflect.Type.
func ifaceStructFields(t reflect.Type) []int {
	if v, ok := ifaceFieldsCache.Load(t); ok {
		return v.([]int)
	}
	var fields []int
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.IsExported() && typeHasInterface(f.Type) {
			fields = append(fields, i)
		}
	}
	ifaceFieldsCache.Store(t, fields)
	return fields
}

// walkInterfaces collects any concrete types held inside non-nil interface
// values reachable from rv that are not yet recorded in seen. Subtrees whose
// static type cannot contain an interface are skipped in O(1).
func walkInterfaces(rv reflect.Value, seen map[reflect.Type]struct{}, pending *[]reflect.Type) {
	if !rv.IsValid() {
		return
	}
	t := rv.Type()
	if t.Kind() == reflect.Interface {
		if rv.IsNil() {
			return
		}
		elem := rv.Elem()
		et := elem.Type()
		if _, ok := seen[et]; !ok {
			*pending = append(*pending, et)
		}
		if typeHasInterface(et) {
			walkInterfaces(elem, seen, pending)
		}
		return
	}
	if !typeHasInterface(t) {
		return
	}
	switch rv.Kind() {
	case reflect.Pointer:
		if !rv.IsNil() {
			walkInterfaces(rv.Elem(), seen, pending)
		}
	case reflect.Struct:
		for _, idx := range ifaceStructFields(t) {
			walkInterfaces(rv.Field(idx), seen, pending)
		}
	case reflect.Slice, reflect.Array:
		n := rv.Len()
		for i := 0; i < n; i++ {
			walkInterfaces(rv.Index(i), seen, pending)
		}
	case reflect.Map:
		if rv.Len() == 0 {
			return
		}
		keyHas := typeHasInterface(t.Key())
		valHas := typeHasInterface(t.Elem())
		iter := rv.MapRange()
		for iter.Next() {
			if keyHas {
				walkInterfaces(iter.Key(), seen, pending)
			}
			if valHas {
				walkInterfaces(iter.Value(), seen, pending)
			}
		}
	}
}

// hasTopLevelTypeDef reports whether b carries any top-level gob type
// definition message (or unexpected multi-message framing). A single value
// message starts with a positive gob signed type id (even encoded uint) and
// consumes all of b.
func hasTopLevelTypeDef(b []byte) bool {
	size, rest, ok := gobReadUint(b)
	if !ok || size == 0 || size != uint64(len(rest)) {
		return true
	}
	id, _, ok := gobReadUint(rest)
	if !ok {
		return true
	}
	// gob encodes signed ints as uints with the sign in bit 0 (odd = negative).
	return id&1 == 1
}

// gobReadUint reads one gob unsigned integer off the front of b.
func gobReadUint(b []byte) (uint64, []byte, bool) {
	if len(b) == 0 {
		return 0, nil, false
	}
	if b[0] < 0x80 {
		return uint64(b[0]), b[1:], true
	}
	n := -int(int8(b[0]))
	if n > 8 || len(b) < 1+n {
		return 0, nil, false
	}
	var x uint64
	for _, c := range b[1 : 1+n] {
		x = x<<8 | uint64(c)
	}
	return x, b[1+n:], true
}

// encodeLocked returns v encoded for the store with no type definition in
// it, or, once the stream cannot go on (freshFrom), as a gob stream of its
// own. offset is where the store writes next, and store keeps a lesson's
// bytes there. When freshFrom == math.MaxInt64, the returned slice may alias
// g.encBuf until the next encodeLocked or releaseWriterLocked call; callers
// must write or copy it before encoding another value. Caller holds the
// store's mu.
func (g *gobRecords) encodeLocked(v any, resp bool, offset int64, store func([]byte) (int64, int, error)) ([]byte, error) {
	if g.freshFrom == math.MaxInt64 {
		if g.enc == nil {
			g.enc = gob.NewEncoder(&g.encBuf)
			g.seenTypes = make(map[reflect.Type]struct{})
		}
		var pending []reflect.Type
		walkInterfaces(reflect.ValueOf(v), g.seenTypes, &pending)

		raw, err := g.encodeOnceRaw(v)
		if err == nil {
			if len(pending) == 0 && !hasTopLevelTypeDef(raw) {
				return raw, nil
			}
			first := bytes.Clone(raw)
			var second []byte
			second, err = g.encodeOnceRaw(v)
			if err == nil {
				for _, pt := range pending {
					g.seenTypes[pt] = struct{}{}
				}
				if len(first) == len(second) {
					return second, nil
				}
				off, n, storeErr := store(first)
				if storeErr != nil {
					g.freshFrom, g.enc, g.encBuf, g.seenTypes = offset, nil, bytes.Buffer{}, nil
					return nil, storeErr
				}
				g.lessons = append(g.lessons, lesson{off: off, n: n, resp: resp})
				return second, nil
			}
		}
		// The encoder may have sent a definition no lesson holds.
		g.freshFrom, g.enc, g.encBuf, g.seenTypes = offset, nil, bytes.Buffer{}, nil
	}
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// releaseWriterLocked drops the gob encoder, its scratch buffer, and its
// seen-type table once loading finishes. Records already written before
// offset keep decoding via lessons and kept decoders; any later Add writes
// standalone gob streams from offset onward. Caller holds the store's mu.
func (g *gobRecords) releaseWriterLocked(offset int64) {
	if g.enc != nil && g.freshFrom == math.MaxInt64 {
		g.freshFrom = offset
	}
	g.enc = nil
	g.encBuf = bytes.Buffer{}
	g.seenTypes = nil
}

// clearDecoders drops all idle pooled decoders.
func (g *gobRecords) clearDecoders() {
	g.mu.Lock()
	g.free = nil
	g.mu.Unlock()
}

// encodeStandalone encodes v as a self-contained gob stream using a throwaway
// encoder and buffer so large spilled responses never grow g.enc/g.encBuf or
// store multi-megabyte type lessons.
func (g *gobRecords) encodeStandalone(v any) ([]byte, error) {
	g.encodes.Add(1)
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// encodeOnceRaw returns v as the store's encoder writes it next. The returned
// slice aliases g.encBuf unless g.encBuf grew past maxPooledGobBufBytes, in
// which case it is detached and g.encBuf is dropped so a single oversized
// record cannot pin a multi-megabyte buffer.
func (g *gobRecords) encodeOnceRaw(v any) ([]byte, error) {
	g.encodes.Add(1)
	g.encBuf.Reset()
	if err := g.enc.Encode(v); err != nil {
		return nil, err
	}
	b := g.encBuf.Bytes()
	if g.encBuf.Cap() > maxPooledGobBufBytes {
		g.encBuf = bytes.Buffer{}
	}
	return b, nil
}

// decodeRecord decodes the record rec stored at off into a new T.
func decodeRecord[T any](d *DiskMocks, off int64, rec []byte) (*T, error) {
	v := new(T)
	if err := decodeRecordInto(d, off, rec, v); err != nil {
		return nil, err
	}
	return v, nil
}

// decodeRecordInto decodes the record rec stored at off into caller-supplied dst.
// When reusing dst across records, callers MUST zero *dst before calling because
// encoding/gob omits zero-valued fields on the wire.
func decodeRecordInto[T any](d *DiskMocks, off int64, rec []byte, dst *T) error {
	g := &d.records
	d.mu.Lock()
	lessons, freshFrom := g.lessons, g.freshFrom
	d.mu.Unlock()
	if off >= freshFrom {
		g.built.Add(1)
		return gob.NewDecoder(bytes.NewReader(rec)).Decode(dst)
	}
	k := g.get()
	if err := k.learn(d, lessons); err != nil {
		return err
	}
	if err := k.decode(rec, dst); err != nil {
		return err
	}
	if len(rec) <= maxPooledGobBufBytes {
		g.put(k)
	}
	return nil
}

// recordWalkDecoder holds one keptDecoder across a single sequential walk so
// projection or scan loops reuse the compiled gob decEngine without taking
// d.mu/g.mu per record. Always call close() via defer.
type recordWalkDecoder struct {
	d         *DiskMocks
	lessons   []lesson
	freshFrom int64
	k         *keptDecoder
	poisoned  bool
	oversized bool
}

func (d *DiskMocks) newRecordWalkDecoder() *recordWalkDecoder {
	d.mu.Lock()
	lessons, freshFrom := d.records.lessons, d.records.freshFrom
	d.mu.Unlock()
	return &recordWalkDecoder{
		d:         d,
		lessons:   lessons,
		freshFrom: freshFrom,
	}
}

func (w *recordWalkDecoder) decodeInto(off int64, rec []byte, dst any) error {
	if off >= w.freshFrom {
		w.d.records.built.Add(1)
		return gob.NewDecoder(bytes.NewReader(rec)).Decode(dst)
	}
	if w.k == nil {
		k := w.d.records.get()
		if err := k.learn(w.d, w.lessons); err != nil {
			return err
		}
		w.k = k
	}
	if len(rec) > maxPooledGobBufBytes {
		w.oversized = true
	}
	if err := w.k.decode(rec, dst); err != nil {
		w.poisoned = true
		w.k = nil
		return err
	}
	return nil
}

func (w *recordWalkDecoder) close() {
	if w == nil || w.k == nil {
		return
	}
	k := w.k
	w.k = nil
	if !w.poisoned && !w.oversized {
		w.d.records.put(k)
	}
}

// httpWordSkelReqProj, httpWordSkelSpecProj, and httpWordSkelMockProj are
// minimal gob projection structs matching models.Mock / models.MockSpec /
// models.HTTPReq field names so word-skeleton scans read ONLY (Name, Kind,
// Method, URL, Body, BodyRaw, BodyUndecoded) and let encoding/gob wire-skip
// Header, HTTPResp, Metadata, Noise, Variables, and URLParams with zero
// map/slice allocations.
type httpWordSkelReqProj struct {
	Method        models.Method
	URL           string
	Body          string
	BodyRaw       models.BinaryBytes
	BodyUndecoded bool
}

type httpWordSkelSpecProj struct {
	HTTPReq *httpWordSkelReqProj
}

type httpWordSkelMockProj struct {
	Name string
	Kind models.Kind
	Spec httpWordSkelSpecProj
}

func (g *gobRecords) get() *keptDecoder {
	g.mu.Lock()
	if n := len(g.free); n > 0 {
		k := g.free[n-1]
		g.free = g.free[:n-1]
		g.mu.Unlock()
		return k
	}
	g.mu.Unlock()
	g.built.Add(1)
	k := &keptDecoder{}
	k.dec = gob.NewDecoder(&k.in)
	return k
}

func (g *gobRecords) put(k *keptDecoder) {
	g.mu.Lock()
	if len(g.free) < maxKeptDecoders {
		g.free = append(g.free, k)
	}
	g.mu.Unlock()
}

// learn has the decoder read the lessons it has not read, in order.
func (k *keptDecoder) learn(d *DiskMocks, lessons []lesson) error {
	for ; k.read < len(lessons); k.read++ {
		l := lessons[k.read]
		b, err := d.bytesAt(l.off, l.n)
		if err != nil {
			return err
		}
		if l.resp {
			err = k.decode(b, new(spilledResponse))
		} else {
			err = k.decode(b, new(models.Mock))
		}
		if err != nil {
			return fmt.Errorf("gob record: read the type definitions at %d: %w", l.off, err)
		}
	}
	return nil
}

// decode decodes b, read whole, into v. On an error the caller drops k.
// k.in is reset to nil before returning so an idle keptDecoder never pins
// the last decoded record slice.
func (k *keptDecoder) decode(b []byte, v any) error {
	k.in.Reset(b)
	defer k.in.Reset(nil)
	if err := k.dec.Decode(v); err != nil {
		return err
	}
	if k.in.Len() != 0 {
		return errGobRecord
	}
	return nil
}
