package grpc

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/protocolbuffers/protoscope"
	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
)

// Grading a protoscope body difference without a schema.
//
// A replay with no proto files (an in-cluster auto-replay always) compares
// the protoscope text keploy records: field numbers and the wire's own
// encoding, no names. That text is no JSON, so it cannot be graded as a JSON
// difference is; graded as a whole it read as a broken schema, the HIGH risk
// no auto-replay learns noise for, even when the only difference was a fresh
// id in one string field. Read field by field, by number and wire type, it
// tells a changed value from a changed schema as the JSON grading does.

// protoscopeField is one field occurrence of a protoscope message: its wire
// shape (the kind* constants) and, for a field that is no message, its value.
type protoscopeField struct {
	kind  string
	value string
	// inner is a message's text inside its braces: read back into bytes
	// when the field is a string or bytes after all (reconcileTextMessages).
	inner string
}

// The wire shapes a protoscope field reads as. A length-delimited field is
// read as protoscope read it: a message when its bytes parse as fields, else
// a string or bytes (its value the bytes themselves, however protoscope
// wrote them: quoted or hex). Empty, it could be either.
//
// A packed repeated scalar is one length-delimited field whose bytes rarely
// parse as fields (its first byte would have to be a valid tag): it reads
// as bytes, and the same field sent unpacked is another wire type. With no
// schema its elements and their count are not told apart (a change is a
// changed value); with the recorded schema, which says the field is a
// repeated scalar, a change of count is one (packedCount).
const (
	kindVarint  = "varint"
	kindI32     = "i32"
	kindI64     = "i64"
	kindGroup   = "group"
	kindMessage = "message"
	kindBytes   = "bytes" // a string, or bytes written as hex
	kindEmpty   = "empty" // a length-delimited field of no bytes: "{}"
	kindNoise   = "noise" // a value a noise pattern allowed; value: its wire class
)

// wireClass is the wire type a kind of field is sent as: "len" for every
// length-delimited reading (a message, bytes, an empty field), else the
// kind itself.
func wireClass(kind string) string {
	switch kind {
	case kindMessage, kindBytes, kindEmpty:
		return "len"
	}
	return kind
}

// The outcomes of protoscopeFieldsOf.
const (
	walkOK      = iota
	walkInvalid // not wholly fields: no valid message
	walkLimit   // too large or deep to walk
)

// lenValue is the bytes a length-delimited value that is no message holds
// (text, protoscope's text inside its braces: quoted strings or hex), so one
// written quoted and one written as hex compare as the bytes they are.
func lenValue(text string) string {
	raw, err := protoscope.NewScanner(text).Exec()
	if err != nil {
		return "\x00" + normalizeWhitespace(text) // read as written; never equal to bytes read
	}
	return string(raw)
}

// protoscopeFields is each field occurrence of a protoscope message by its
// field-number path with each field's occurrence ("5#0.9#0"). ok is false for
// text that is not wholly fields (a body protoscope could not read as a
// message, bytes it wrote after one, a tag in long form) or that is too
// large or deep to walk: such a body has no field-by-field reading.
func protoscopeFields(s string) (map[string]protoscopeField, bool) {
	out := map[string]protoscopeField{}
	return out, protoscopeFieldsOf(s, "", 0, out) == walkOK
}

// allFields reports whether every non-comment top-level block in inner begins
// with a field number.
func allFields(inner string) bool {
	for _, block := range splitTopLevelBlocks(strings.TrimSpace(inner)) {
		block = strings.TrimSpace(block)
		if block == "" || strings.HasPrefix(block, "#") {
			continue
		}
		if blockFieldNumber(block) < 0 {
			return false
		}
	}
	return true
}

// protoscopeFieldsOf walks s's fields into out: walkOK, walkInvalid (s is
// not wholly fields) or walkLimit (s is too large or deep to walk, which no
// reading of a field as bytes may hide).
func protoscopeFieldsOf(s, prefix string, depth int, out map[string]protoscopeField) int {
	if depth > maxCanonDepth || len(s) > maxCanonBytes {
		return walkLimit
	}
	seen := map[int]int{}
	for _, block := range splitTopLevelBlocks(strings.TrimSpace(s)) {
		block = strings.TrimSpace(block)
		if block == "" || strings.HasPrefix(block, "#") {
			continue
		}
		n := blockFieldNumber(block)
		if n < 0 {
			return walkInvalid
		}
		path := fieldPath(prefix, n) + "#" + strconv.Itoa(seen[n])
		seen[n]++
		rest := strings.TrimSpace(block[strings.Index(block, ":")+1:])
		if strings.HasPrefix(rest, "!{") || strings.HasPrefix(rest, "{") {
			// Nothing but a comment may follow the closing brace: protoscope
			// writes bytes it could not read as fields after the last field
			// it could, and they would be dropped unseen.
			open := indexFirstOpenBrace(block)
			closeIdx := findMatchingCloseBrace(block, open)
			if closeIdx <= open || strings.TrimSpace(stripProtoscopeComments(block[closeIdx+1:])) != "" {
				return walkInvalid
			}
		}
		switch {
		case strings.HasPrefix(rest, "!{"):
			out[path] = protoscopeField{kind: kindGroup}
			inner, ok := nestedMessage(block)
			if !ok {
				return walkInvalid
			}
			if w := protoscopeFieldsOf(inner, path, depth+1, out); w != walkOK {
				return w
			}
		case strings.HasPrefix(rest, "{"):
			inner, nested := nestedMessage(block)
			switch {
			case nested && strings.TrimSpace(stripProtoscopeComments(inner)) == "":
				out[path] = protoscopeField{kind: kindEmpty}
			case nested && allFields(inner):
				out[path] = protoscopeField{kind: kindMessage, inner: inner}
				// Walked into a map of their own, kept only when they walk:
				// fields that do not ("6:EGROUP") are no valid message, the
				// field is bytes, or the body has no field-by-field reading.
				fields := map[string]protoscopeField{}
				if w := protoscopeFieldsOf(inner, path, depth+1, fields); w == walkLimit {
					return w
				} else if w == walkInvalid {
					raw, err := protoscope.NewScanner(inner).Exec()
					if err != nil {
						return walkInvalid
					}
					out[path] = protoscopeField{kind: kindBytes, value: string(raw)}
					break
				}
				for k, f := range fields {
					out[k] = f
				}
			case nested:
				// Bytes protoscope wrote as hex.
				out[path] = protoscopeField{kind: kindBytes, value: lenValue(inner)}
			default:
				v := strings.TrimSpace(stripProtoscopeComments(rest))
				if strings.HasPrefix(v, "{") && strings.HasSuffix(v, "}") {
					v = v[1 : len(v)-1]
				}
				out[path] = protoscopeField{kind: kindBytes, value: lenValue(v)}
			}
		case strings.HasPrefix(strings.TrimSpace(rest), noiseMark):
			// A value its noise pattern allowed (stripNoisyBlocks), of the
			// wire class the mark ends with.
			wire := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(rest), noiseMark), ": ")
			out[path] = protoscopeField{kind: kindNoise, value: wire}
		default:
			kind, ok := scalarKind(rest)
			if !ok {
				return walkInvalid
			}
			out[path] = protoscopeField{kind: kind, value: protoscopeValue(block)}
		}
	}
	return walkOK
}

// varintText is a protoscope varint's value as written in the fewest bytes
// ("long-form:2 7" is 7).
func varintText(value string) string {
	value = strings.TrimSpace(value)
	if lf, ok := strings.CutPrefix(value, "long-form:"); ok {
		if n, v, ok := strings.Cut(lf, " "); ok && isDigits(n) {
			value = strings.TrimSpace(v)
		}
	}
	return value
}

// varintZero reports whether a protoscope varint ("0", "long-form:2 0") is
// zero: a bool's false, every other value its true.
func varintZero(value string) bool { return varintText(value) == "0" }

// sameLow32 reports whether two protoscope varints hold the same low 32
// bits, all a 32-bit field reads of them.
func sameLow32(a, b string) bool {
	x, okX := varintLow32(a)
	y, okY := varintLow32(b)
	return okX && okY && x == y
}

// varintLow32 is a protoscope varint's low 32 bits, all a 32-bit field
// reads of it; ok is false for a varint that is no number.
func varintLow32(v string) (uint64, bool) {
	// The low 32 bits are kept by masking in 64 bits, so no value is
	// narrowed by a conversion.
	const low32 = uint64(0xFFFFFFFF)
	v = varintText(v)
	if u, err := strconv.ParseUint(v, 10, 64); err == nil {
		return u & low32, true
	}
	if i, err := strconv.ParseInt(v, 10, 64); err == nil {
		return uint64(i) & low32, true
	}
	return 0, false
}

// holdsDefault reports whether a field holds its proto3 default: zero, an
// empty string or bytes (a negative zero float is no default).
func holdsDefault(f protoscopeField) bool {
	switch f.kind {
	case kindEmpty:
		return true
	case kindBytes:
		return f.value == ""
	case kindVarint:
		return varintZero(f.value)
	case kindI32, kindI64:
		v := strings.TrimSuffix(strings.TrimSuffix(f.value, "i64"), "i32")
		if h, ok := strings.CutPrefix(v, "0x"); ok {
			n, err := strconv.ParseUint(h, 16, 64)
			return err == nil && n == 0
		}
		x, err := strconv.ParseFloat(v, 64)
		return err == nil && x == 0 && !strings.HasPrefix(v, "-")
	}
	return false
}

// samePackedVarints reports whether two packed lists of a varint field
// (their bytes) hold as many elements, each the same value as the field
// reads it: a bool by its truth, a 32-bit field by its low 32 bits, any
// other by its whole value.
func samePackedVarints(a, b string, shape models.GrpcFieldShape) bool {
	va, okA := packedVarints(a, shape)
	vb, okB := packedVarints(b, shape)
	return okA && okB && slices.Equal(va, vb)
}

// packedVarints is a packed list of varints (the schema's shape says a
// repeated varint scalar), each the value its field reads it as (a bool's
// truth, a 32-bit field's low bits); ok is false for any other shape, or
// bytes that are no whole varints.
func packedVarints(raw string, shape models.GrpcFieldShape) ([]uint64, bool) {
	if !shape.Repeated || shape.Kind != models.GrpcFieldScalar || shape.Width != 0 {
		return nil, false
	}
	var out []uint64
	for rest := []byte(raw); len(rest) > 0; {
		v, n := binary.Uvarint(rest)
		if n <= 0 {
			return nil, false
		}
		switch {
		case shape.Bool && v != 0:
			v = 1
		case shape.Varint32:
			v = uint64(uint32(v))
		}
		out = append(out, v)
		rest = rest[n:]
	}
	return out, true
}

// scalarKind is the wire type of a protoscope scalar, as protoscope writes
// one with no schema: a varint ("7", "long-form:1 7" for one written in more
// bytes than it needs), or a fixed width written on the value ("7i32",
// "inf64", "0x7ff8000000000001i64") or, for a float, in its comment ("1.5  #
// 0x3ff8000000000000i64"); a float with no width is 64 bits wide.
func scalarKind(rest string) (string, bool) {
	value, comment, _ := strings.Cut(rest, "#")
	value, comment = strings.TrimSpace(value), strings.TrimSpace(comment)
	if lf, ok := strings.CutPrefix(value, "long-form:"); ok {
		if n, v, ok := strings.Cut(lf, " "); ok && isDigits(n) {
			value = strings.TrimSpace(v)
		}
	}
	switch {
	case value == "" || strings.ContainsAny(value, " \t\n{}"):
		return "", false
	case strings.HasSuffix(value, "i64"), strings.HasSuffix(comment, "i64"), strings.TrimPrefix(value, "-") == "inf64":
		return kindI64, true
	case strings.HasSuffix(value, "i32"), strings.HasSuffix(comment, "i32"), strings.TrimPrefix(value, "-") == "inf32":
		return kindI32, true
	case isDigits(strings.TrimPrefix(value, "-")):
		return kindVarint, true
	case strings.ContainsAny(value, "0123456789"):
		if _, err := strconv.ParseFloat(value, 64); err == nil {
			return kindI64, true
		}
	}
	return "", false // no value protoscope writes for a scalar ("EGROUP")
}

// isDigits reports whether s is one or more decimal digits.
func isDigits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

// messageText is the text the bytes of a message protoscope read spell
// (inner, its text inside the braces), ok when they are all printable UTF-8:
// a string that happened to parse as fields (a fresh id often does). A
// message's bytes almost always hold a control byte (the tag of fields 1 to
// 3, a length under 32), so one is never taken for text unless every byte
// reads as text. The bytes are those of the text as compared, whose fields
// may have been sorted: the same bytes in another order, all printable or
// not alike.
func messageText(inner string) (string, bool) {
	raw, err := protoscope.NewScanner(inner).Exec()
	if err != nil || len(raw) == 0 || !utf8.Valid(raw) {
		return "", false
	}
	for _, r := range string(raw) {
		if !unicode.IsGraphic(r) {
			return "", false
		}
	}
	return string(raw), true
}

// stringLike reports whether the message at p (fields, as read) reads as a
// string that happened to parse: its bytes are all printable text
// (messageText) and it holds a number field (a varint, fixed-width value or
// group) directly. Printable text parses as such fields by chance (a fresh
// id's bytes read as floats); a real message all of whose bytes print is
// one of text fields only (each tag and length a printable byte: fields 4
// to 15 holding 32 to 126 bytes of text), which stays a message.
func stringLike(fields map[string]protoscopeField, children map[string][]string, p string) bool {
	if _, ok := messageText(fields[p].inner); !ok {
		return false
	}
	for _, q := range children[p] {
		switch fields[q].kind {
		case kindVarint, kindI32, kindI64, kindGroup:
			return true
		}
	}
	return false
}

// childIndex lists each field occurrence's direct children ("5#0" ->
// ["5#0.9#0", ...]), so a message's fields are found without a walk of every
// field.
func childIndex(fields map[string]protoscopeField) map[string][]string {
	out := map[string][]string{}
	for q := range fields {
		if i := strings.LastIndex(q, "."); i >= 0 {
			out[q[:i]] = append(out[q[:i]], q)
		}
	}
	return out
}

// dropUnder deletes every field under path (not path itself), found through
// children (childIndex).
func dropUnder(fields map[string]protoscopeField, children map[string][]string, path string) {
	for _, q := range children[path] {
		dropUnder(fields, children, q)
		delete(fields, q)
	}
}

// reconcileTextMessages reads a length-delimited field protoscope read as a
// message on one side as the bytes it holds, when:
//   - the other side's bytes are no message (a string, bytes): a field whose
//     bytes are no valid message on either side is a string or bytes field,
//     its fields on the side that parsed a coincidence (a fresh id often
//     parses), so a content change is a changed value;
//   - both sides parsed as different messages that read as strings
//     (stringLike: printable text holding a number field), two fresh ids
//     that each parsed; or one side is empty ("{}", which parses as an empty
//     message) and the other reads as a string: a string that was empty.
//     Read as a message, it would be fields added: the LOW grade an
//     additive auto-pass passes;
//   - the recorded schema (shapes) defines the field as a string, bytes or a
//     repeated scalar (a packed list, packedCount).
//
// The fields read as a message are dropped. Both sides parsing as messages
// (an empty field "{}" parses as one) are otherwise compared field by field,
// as is a field the schema defines as a message.
func reconcileTextMessages(exp, act map[string]protoscopeField, shapes map[string]models.GrpcFieldShape) {
	expChildren, actChildren := childIndex(exp), childIndex(act)
	asBytes := func(fields map[string]protoscopeField, children map[string][]string, p string) {
		raw, err := protoscope.NewScanner(fields[p].inner).Exec()
		if err != nil {
			return
		}
		dropUnder(fields, children, p)
		fields[p] = protoscopeField{kind: kindBytes, value: string(raw)}
	}
	expBytes := func(p string) { asBytes(exp, expChildren, p) }
	actBytes := func(p string) { asBytes(act, actChildren, p) }
	for p, e := range exp {
		a, found := act[p]
		if !found {
			continue
		}
		switch k := shapes[fieldNoisePath(p)].Kind; {
		case k == models.GrpcFieldMessage:
		case k == models.GrpcFieldString || k == models.GrpcFieldBytes ||
			k == models.GrpcFieldScalar && shapes[fieldNoisePath(p)].Repeated:
			// A string, bytes, or a packed list of scalars.
			if e.kind == kindMessage {
				expBytes(p)
			}
			if a.kind == kindMessage {
				actBytes(p)
			}
		case e.kind == kindMessage && a.kind == kindBytes:
			expBytes(p)
		case a.kind == kindMessage && e.kind == kindBytes:
			actBytes(p)
		case e.kind == kindMessage && a.kind == kindEmpty:
			if stringLike(exp, expChildren, p) {
				expBytes(p)
			}
		case a.kind == kindMessage && e.kind == kindEmpty:
			if stringLike(act, actChildren, p) {
				actBytes(p)
			}
		case e.kind == kindMessage && a.kind == kindMessage && e.inner != a.inner:
			if stringLike(exp, expChildren, p) && stringLike(act, actChildren, p) {
				expBytes(p)
				actBytes(p)
			}
		}
	}
}

// lenBytes reports whether f is a length-delimited field read as bytes or
// empty, its value the bytes it holds.
func lenBytes(f protoscopeField) bool { return f.kind == kindBytes || f.kind == kindEmpty }

// packedElements are a packed list's elements, each the value its field
// reads it as (packedVarints; a fixed-width element its bytes), by the
// schema's shape of its field: ok is false for any other shape, or bytes
// that are no whole elements.
func packedElements(raw string, shape models.GrpcFieldShape) ([]string, bool) {
	if !shape.Repeated || shape.Kind != models.GrpcFieldScalar {
		return nil, false
	}
	if shape.Width > 0 {
		if len(raw)%shape.Width != 0 {
			return nil, false
		}
		out := make([]string, 0, len(raw)/shape.Width)
		for i := 0; i < len(raw); i += shape.Width {
			out = append(out, raw[i:i+shape.Width])
		}
		return out, true
	}
	values, ok := packedVarints(raw, shape)
	if !ok {
		return nil, false
	}
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = strconv.FormatUint(v, 10)
	}
	return out, true
}

// packedCount is how many elements a packed list's bytes hold, by the
// schema's shape of its field: -1 when they hold no whole elements, 0 when
// the shape is no repeated scalar (the bytes are a string or bytes, whose
// change is a changed value).
func packedCount(raw string, shape models.GrpcFieldShape) int {
	if !shape.Repeated || shape.Kind != models.GrpcFieldScalar {
		return 0
	}
	if shape.Width > 0 {
		if len(raw)%shape.Width != 0 {
			return -1
		}
		return len(raw) / shape.Width
	}
	if len(raw) > 0 && raw[len(raw)-1]&0x80 != 0 {
		return -1
	}
	n := 0
	for i := 0; i < len(raw); i++ {
		if raw[i]&0x80 == 0 {
			n++
		}
	}
	return n
}

// sameWireShape reports whether two occurrences of a field are the same kind
// of field: the same wire type, and for a length-delimited one the same
// reading (a message on one side and a string on the other is a changed
// schema). An empty one could be any length-delimited field. A value a noise
// pattern allowed is of the wire class its mark names (any, for a mark that
// names none).
func sameWireShape(a, b protoscopeField) bool {
	if a.kind == kindNoise || b.kind == kindNoise {
		class := func(f protoscopeField) string {
			if f.kind == kindNoise {
				return f.value
			}
			return wireClass(f.kind)
		}
		return class(a) == "" || class(b) == "" || class(a) == class(b)
	}
	return sameKind(a.kind, b.kind)
}

func sameKind(a, b string) bool {
	if a == b {
		return true
	}
	lenDelimited := func(k string) bool { return k == kindMessage || k == kindBytes || k == kindEmpty }
	return (a == kindEmpty && lenDelimited(b)) || (b == kindEmpty && lenDelimited(a))
}

// protoscopeDiff is how two protoscope messages differ, by the paths body
// noise names fields by ("5.9": every occurrence of field 9 of field 5).
type protoscopeDiff struct {
	added, removed, typeChanges, valueChanges map[string]bool
	// countChanges: a repeated field holding more or fewer occurrences, as a
	// JSON array of another length (graded as a value change).
	countChanges map[string]bool
	// repeatedMessages: repeated fields whose elements are messages (or
	// groups) on either side, by noise path: compared ignoring order, which
	// element drifted is unknowable.
	repeatedMessages map[string]bool
	// namesMessage: a path some occurrence of which is a message (or a
	// group), whose fields are judged themselves: a path naming it would
	// silence them all, so it is not learned (NoiseSkipOverBroad), even
	// where another occurrence of the field drifted as a value.
	namesMessage map[string]bool
	// expVals, actVals: by noise path, the values of the occurrences that
	// drifted, each side's, in the same order.
	expVals, actVals map[string][]string
	// packedExp, packedAct: of those, the pairs both of whose sides are
	// bytes (a packed list, by its field's shape), each side's.
	packedExp, packedAct map[string][]string
}

// diffProtoscope compares two protoscope messages field by field. ok is false
// when either has no field-by-field reading (protoscopeFields).
//
// An occurrence one side lacks is judged at the outermost such occurrence
// (a message removed is that field removed, not each field inside it too):
//   - of a field the same message holds on the other side too, it is a
//     repeated field of another length (countChanges), as a JSON array that
//     grew or shrank;
//   - else a field added or removed.
//
// shapes, the recorded schema's fields by field-number path (nil without
// one), settles what protoscope alone cannot: a string or bytes field is one
// whatever its bytes read as (reconcileTextMessages), and a field with
// implicit presence (proto3's default) is absent exactly when it holds its
// default, so one side lacking it is a changed value, not a field added or
// removed.
func diffProtoscope(expected, actual string, shapes map[string]models.GrpcFieldShape) (protoscopeDiff, bool) {
	exp, act, ok := protoscopeFieldsOfBoth(expected, actual, shapes)
	if !ok {
		return protoscopeDiff{}, false
	}
	return diffFields(exp, act, shapes), true
}

// protoscopeFieldsOfBoth is each side's fields as walked (protoscopeFields),
// read with the schema's shapes (reconcileTextMessages); ok is false when
// either has no field-by-field reading.
func protoscopeFieldsOfBoth(expected, actual string, shapes map[string]models.GrpcFieldShape) (exp, act map[string]protoscopeField, ok bool) {
	if exp, ok = protoscopeFields(expected); !ok {
		return nil, nil, false
	}
	if act, ok = protoscopeFields(actual); !ok {
		return nil, nil, false
	}
	reconcileTextMessages(exp, act, shapes)
	return exp, act, true
}

// diffFields is diffProtoscope of two sides' fields as walked
// (protoscopeFieldsOfBoth).
func diffFields(exp, act map[string]protoscopeField, shapes map[string]models.GrpcFieldShape) protoscopeDiff {
	d := protoscopeDiff{
		added: map[string]bool{}, removed: map[string]bool{}, typeChanges: map[string]bool{}, valueChanges: map[string]bool{},
		countChanges: map[string]bool{}, repeatedMessages: map[string]bool{}, namesMessage: map[string]bool{},
		expVals: map[string][]string{}, actVals: map[string][]string{},
		packedExp: map[string][]string{}, packedAct: map[string][]string{},
	}
	oneSided := func(p string, own, other map[string]protoscopeField, into map[string]bool) {
		parent := ""
		if i := strings.LastIndex(p, "."); i >= 0 {
			parent = p[:i]
		}
		if o, there := other[parent]; parent != "" && (!there || (o.kind != kindMessage && o.kind != kindGroup && o.kind != kindEmpty)) {
			// Judged at its outermost occurrence one side lacks, or
			// with its message's change of wire shape.
			return
		}
		np := fieldNoisePath(p)
		first, repeated := other[p[:strings.LastIndex(p, "#")]+"#0"]
		switch {
		case shapes[np].ImplicitPresence && !repeated && holdsDefault(own[p]):
			// A proto3 default written out: the same value as none.
		case shapes[np].ImplicitPresence && !repeated:
			d.valueChanges[np] = true
		case repeated && !sameWireShape(own[p], first):
			// An element of another wire shape than the list's.
			d.typeChanges[np] = true
		case repeated:
			d.countChanges[np] = true
		default:
			into[np] = true
		}
	}
	// A field is a repeated field of messages when it occurs more than once
	// on either side and any occurrence is a message.
	for _, fields := range []map[string]protoscopeField{exp, act} {
		for p, f := range fields {
			if f.kind != kindMessage && f.kind != kindGroup {
				continue
			}
			field := p[:strings.LastIndex(p, "#")]
			_, expMore := exp[field+"#1"]
			_, actMore := act[field+"#1"]
			if expMore || actMore {
				d.repeatedMessages[fieldNoisePath(p)] = true
			}
		}
	}
	for p, e := range exp {
		a, found := act[p]
		np := fieldNoisePath(p)
		switch {
		case !found:
			oneSided(p, exp, act, d.removed)
		case !sameWireShape(e, a):
			d.typeChanges[np] = true
		case (e.kind == kindNoise) != (a.kind == kindNoise):
			// A value its noise pattern allows on one side, one it does not
			// (or a message) on the other: a changed value.
			d.valueChanges[np] = true
			d.expVals[np] = append(d.expVals[np], e.value)
			d.actVals[np] = append(d.actVals[np], a.value)
		case e.kind == kindMessage || e.kind == kindGroup || a.kind == kindMessage || a.kind == kindGroup:
			// A message, on either side, is its fields, judged themselves; a
			// path naming it would silence them all (another occurrence of
			// its field may be a string).
			d.namesMessage[np] = true
		case e.kind == kindVarint && a.kind == kindVarint && varintText(e.value) == varintText(a.value):
			// The same varint written in more bytes than it needs.
		case e.kind == kindVarint && a.kind == kindVarint && shapes[np].Bool && varintZero(e.value) == varintZero(a.value):
			// A bool written as another varint of the same truth: the same
			// value (the schema says so).
		case e.kind == kindVarint && a.kind == kindVarint && shapes[np].Varint32 && sameLow32(e.value, a.value):
			// A 32-bit field (an int32 written as ten bytes, say) whose
			// varints differ only above the 32 bits it is read from.
		case e.value != a.value && lenBytes(e) && lenBytes(a) && samePackedVarints(e.value, a.value, shapes[np]):
			// A packed list of varints, each element the same value as its
			// field reads it (a bool's truth, a 32-bit field's low bits)
			// however it is written.
		case e.value != a.value && lenBytes(e) && lenBytes(a) && packedCount(e.value, shapes[np]) != packedCount(a.value, shapes[np]):
			// A packed list (the schema says a repeated scalar) holding
			// more or fewer elements, or one that does not read as one.
			d.countChanges[np] = true
		case e.value != a.value:
			d.valueChanges[np] = true
			d.expVals[np] = append(d.expVals[np], e.value)
			d.actVals[np] = append(d.actVals[np], a.value)
			if lenBytes(e) && lenBytes(a) {
				d.packedExp[np] = append(d.packedExp[np], e.value)
				d.packedAct[np] = append(d.packedAct[np], a.value)
			}
		default:
			// The same value on both sides (a value its pattern allowed on
			// both, too): it held, and bounds no path learned where another
			// occurrence of its field drifted, as a field of a JSON list's
			// items that held in some items (matcher.BodyNoiseFromJSONDiff).
			// A path that would overrule a pattern is the caller's to refuse
			// (NoiseFieldPaths: PATTERN_TOO_NARROW).
		}
	}
	for p := range act {
		if _, found := exp[p]; !found {
			oneSided(p, act, exp, d.added)
		}
	}
	return d
}

// listOccurrences is each occurrence of a field in fields (one per message
// holding it: its path less the element's index, "2#0.1"), its elements'
// paths in order ("" for a gap).
func listOccurrences(fields map[string]protoscopeField) map[string][]string {
	out := map[string][]string{}
	for p := range fields {
		cut := strings.LastIndex(p, "#")
		i, err := strconv.Atoi(p[cut+1:])
		if err != nil {
			continue
		}
		list := p[:cut]
		for len(out[list]) <= i {
			out[list] = append(out[list], "")
		}
		out[list][i] = p
	}
	return out
}

// pairOccurrences pairs the elements of the occurrences of repeated fields
// (listOccurrences) among the fields judge admits that hold as many
// elements on both sides, two or more: the pairing comparer
// (matcher.PairLeaves, by the leaves each element holds, elementLeaves),
// which pairs by position unless the order rule (matcher.LeavesReordered,
// the one JSON arrays are judged by) calls the occurrence reordered: some
// replayed element shares more of its leaves with a recorded element at
// another index than with the one at its own. Elements that also drifted
// are a reorder too: their fields, paired by position, would otherwise be
// learned as noise at every position.
//
// paired is a copy of act whose elements of each such occurrence are
// renumbered to the recorded element each pairs with, so a positional
// comparison of exp and paired compares each element with its own pair:
// neither side is reordered, the copy is. moved holds the occurrences
// paired out of position, unpairable those the rule calls reordered whose
// elements pair with none (one replaced by an element with nothing in
// common, or a tie: matcher.PairLeaves), each with its field's noise path
// ("2.1"). Occurrences are judged outermost first, each after the ones
// around it were paired; one inside an unpairable occurrence's elements is
// said by it, and left out.
//
// Each judged occurrence's elements are read into leaf sets, nested lists'
// elements again for each list holding them, each leaf keyed by its path in
// the element: about the body's fields times the square of the depth of
// judged lists around them, plus the pairing's own (matcher.PairLeaves).
func pairOccurrences(exp, act map[string]protoscopeField, shapes map[string]models.GrpcFieldShape, opaque map[string]bool, keepOrder bool, judge func(np string) bool) (paired map[string]protoscopeField, moved, unpairable, pairedLists map[string]string) {
	paired, moved, unpairable, pairedLists = act, map[string]string{}, map[string]string{}, map[string]string{}
	e := listOccurrences(exp)
	// By depth (the "#"s in an occurrence's path), outermost first: an
	// occurrence's path names its elements' recorded indices only once the
	// lists around it were paired.
	levels := map[int][]string{}
	deepest := -1
	for list, ev := range e {
		if len(ev) < 2 {
			continue
		}
		depth := strings.Count(list, "#")
		levels[depth] = append(levels[depth], list)
		deepest = max(deepest, depth)
	}
	expChildren := childIndex(exp)
	judged := map[string]bool{}
	for depth := 0; depth <= deepest; depth++ {
		if len(levels[depth]) == 0 {
			continue
		}
		slices.Sort(levels[depth])
		a := listOccurrences(paired)
		actChildren := childIndex(paired)
		renames := map[string]string{} // live element path -> recorded index's
		for _, list := range levels[depth] {
			ev, av := e[list], a[list]
			if len(ev) != len(av) || insideOccurrence(list, unpairable) {
				continue
			}
			np := fieldNoisePath(list)
			admit, seen := judged[np]
			if !seen {
				admit = judge(np)
				judged[np] = admit
			}
			if !admit {
				continue
			}
			rec := make([]map[string]struct{}, len(ev))
			live := make([]map[string]struct{}, len(av))
			for i := range ev {
				rec[i] = elementLeaves(exp, expChildren, shapes, opaque, ev[i])
				live[i] = elementLeaves(paired, actChildren, shapes, opaque, av[i])
			}
			// Compared in order, a list the order rule does not call
			// reordered pairs by position, as the matcher paired it; so
			// does a list of scalars whose shared values kept their order
			// (matcher.ValuesReordered: a window that slid): as a JSON
			// array of scalars, it is named by its path however its
			// elements pair, and learned so.
			if keepOrder {
				scalars := !holdsMessages(exp, expChildren, ev) && !holdsMessages(paired, actChildren, av)
				if scalars && !matcher.ValuesReordered(leafSetValues(rec), leafSetValues(live)) ||
					!scalars && !matcher.LeavesReordered(rec, len(live), func(i int) map[string]struct{} { return live[i] }) {
					continue
				}
			}
			pairing, ok := matcher.PairLeaves(rec, live)
			if !ok {
				unpairable[list] = np
				continue
			}
			pairedLists[list] = np
			for i, j := range pairing {
				if i != j && av[j] != "" {
					renames[av[j]] = list + "#" + strconv.Itoa(i)
					moved[list] = np
				}
			}
		}
		if len(renames) == 0 {
			continue
		}
		next := make(map[string]protoscopeField, len(paired))
		for p, f := range paired {
			next[renamedPath(p, renames)] = f
		}
		paired = next
	}
	return paired, moved, unpairable, pairedLists
}

// holdsMessages reports whether any of a list's elements is a message (or
// a group): one holding fields (children), as protoscope read it.
func holdsMessages(fields map[string]protoscopeField, children map[string][]string, elements []string) bool {
	for _, p := range elements {
		if k := fields[p].kind; k == kindMessage || k == kindGroup || len(children[p]) > 0 {
			return true
		}
	}
	return false
}

// leafSetValues is each element of a list of scalars (its leaf set) as one
// value, equal exactly when the sets are.
func leafSetValues(sets []map[string]struct{}) []string {
	out := make([]string, len(sets))
	for i, s := range sets {
		out[i] = strings.Join(slices.Sorted(maps.Keys(s)), "\x00")
	}
	return out
}

// renamedPath is p with its element path that renames holds (an element's
// path, "2#1": p itself or a prefix of it ending before a ".") replaced. An
// element's path holds one "#" more than its list's, so at most one prefix
// of p is renamed at one depth.
func renamedPath(p string, renames map[string]string) string {
	for i := 0; i <= len(p); i++ {
		if i < len(p) && p[i] != '.' {
			continue
		}
		if to, ok := renames[p[:i]]; ok {
			return to + p[i:]
		}
	}
	return p
}

// insideOccurrence reports whether path p lies inside an element of one of
// occurrences (by occurrence path, "2#0.1"): some prefix of p ending just
// before a "#" names one: one lookup per "#" in p.
func insideOccurrence[V any](p string, occurrences map[string]V) bool {
	return occurrenceOf(p, occurrences) != ""
}

// occurrenceOf is the outermost of occurrences (by path) that p lies
// inside, "" for none.
func occurrenceOf[V any](p string, occurrences map[string]V) string {
	for i := strings.IndexByte(p, '#'); i >= 0; {
		if _, ok := occurrences[p[:i]]; ok {
			return p[:i]
		}
		j := strings.IndexByte(p[i+1:], '#')
		if j < 0 {
			break
		}
		i += 1 + j
	}
	return ""
}

// elementLeaves is the leaf set of the element at path p (one of a list's
// occurrences, "" for a gap): each field in it that holds no fields (a
// value, an empty message), by its path in the element, its wire shape and
// its value as the field-by-field diff reads it (a varint however long it is
// written, a bool by its truth, a 32-bit field by its low 32 bits, a packed
// list by its values: shapes; an empty field as empty bytes), a long value
// by its digest; a value a noise pattern allowed, and a proto3 default
// written out, left out. An element that is no message is the one leaf of
// its value.
func elementLeaves(fields map[string]protoscopeField, children map[string][]string, shapes map[string]models.GrpcFieldShape, opaque map[string]bool, p string) map[string]struct{} {
	return elementLeavesExcept(fields, children, shapes, opaque, p, nil)
}

// elementLeavesExcept is elementLeaves with the fields whose noise path
// except holds (nil: none) left out, and what they hold.
func elementLeavesExcept(fields map[string]protoscopeField, children map[string][]string, shapes map[string]models.GrpcFieldShape, opaque map[string]bool, p string, except map[string]bool) map[string]struct{} {
	out := map[string]struct{}{}
	if p == "" {
		return out
	}
	var walk func(q string)
	walk = func(q string) {
		if q != p && except[fieldNoisePath(q)] {
			return
		}
		f := fields[q]
		if q != p && opaque[fieldNoisePath(q)] {
			// An entry of an opaque field (a map's), which the matcher
			// may have compared in any order: one leaf, by its contents,
			// at the field's path, whatever its index.
			entry := slices.Sorted(maps.Keys(elementLeaves(fields, children, shapes, opaque, q)))
			sum := sha256.Sum256([]byte(strings.Join(entry, "\x00")))
			rel := q[len(p):]
			out[strconv.Quote(rel[:strings.LastIndex(rel, "#")])+strconv.Quote("entry")+strconv.Quote(string(sum[:]))] = struct{}{}
			return
		}
		switch f.kind {
		case kindNoise:
			return
		case kindMessage, kindGroup:
			if len(children[q]) > 0 {
				for _, c := range children[q] {
					walk(c)
				}
				return
			}
		}
		shape := shapes[fieldNoisePath(q)]
		if values, ok := packedElements(f.value, shape); ok && lenBytes(f) && q != p {
			// A packed list is its elements, each a leaf at its index, as
			// the same list written unpacked is: both encodings vote alike.
			rel := q[len(p):]
			rel = rel[:strings.LastIndex(rel, "#")]
			for k, v := range values {
				kind := kindVarint
				switch {
				case shape.Width > 0:
					kind = "packed" + strconv.Itoa(shape.Width)
				case shape.Bool:
					v = strconv.FormatBool(v != "0")
				}
				out[strconv.Quote(rel+"#"+strconv.Itoa(k))+strconv.Quote(kind)+strconv.Quote(v)] = struct{}{}
			}
			return
		}
		kind, v, ok := leafValue(f, shape, q == p)
		if !ok {
			return
		}
		out[strconv.Quote(q[len(p):])+strconv.Quote(kind)+strconv.Quote(v)] = struct{}{}
	}
	walk(p)
	return out
}

// leafValue is a field that holds no fields as the field-by-field diff reads
// it: its wire shape and value (a varint however long it is written, a bool
// by its truth, a 32-bit field by its low 32 bits, a packed list by its
// values: shape; an empty field as empty bytes), a long value by its digest.
// ok is false for a proto3 default written out, the same as none, unless
// the field is the element itself (element).
func leafValue(f protoscopeField, shape models.GrpcFieldShape, element bool) (kind, v string, ok bool) {
	if shape.ImplicitPresence && holdsDefault(f) && !element {
		return "", "", false
	}
	kind, v = f.kind, f.value
	switch {
	case kind == kindVarint:
		switch low, ok := varintLow32(v); {
		case shape.Bool:
			v = strconv.FormatBool(!varintZero(v))
		case shape.Varint32 && ok:
			v = strconv.FormatUint(low, 10)
		default:
			v = varintText(v)
		}
	case lenBytes(f):
		kind = kindBytes
		if values, ok := packedVarints(v, shape); ok {
			v = fmt.Sprint(values)
		}
	}
	if len(v) > sha256.Size {
		sum := sha256.Sum256([]byte(v))
		v = "\x01" + string(sum[:])
	}
	return kind, v, true
}

// protoscopeAssessment grades the difference between two protoscope messages
// (as compared: noise taken out, canonicalized) field by field, as
// matcher.ComputeFailureAssessmentJSON grades a JSON difference: a field
// removed or of another wire shape is a broken schema (High); only fields
// added, an added schema (Low); fields added and values changed, an added
// schema (Medium); only values changed, an unchanged schema (Medium). Fields
// are named by their field-number paths, as body noise names them ("5.9").
//
// ok is false when either side has no field-by-field reading
// (protoscopeFields) or no field differs at all: the caller grades those as it
// always has.
func protoscopeAssessment(expected, actual string) (*models.FailureAssessment, bool) {
	d, ok := diffProtoscope(expected, actual, nil)
	if !ok {
		return nil, false
	}
	assess := &models.FailureAssessment{
		AddedFields:   sortedKeys(d.added),
		RemovedFields: sortedKeys(d.removed),
		TypeChanges:   sortedKeys(d.typeChanges),
		ValueChanges:  sortedKeys(union(d.valueChanges, d.countChanges)),
	}
	if !gradeFieldChanges(assess) {
		return nil, false
	}
	return assess, true
}

// gradeFieldChanges sets an assessment's risk, category and reasons from its
// field lists, as matcher.ComputeFailureAssessmentJSON does; false when the
// lists are empty.
func gradeFieldChanges(assess *models.FailureAssessment) bool {
	added, removed, typeChanges, valueChanges := assess.AddedFields, assess.RemovedFields, assess.TypeChanges, assess.ValueChanges
	assess.Reasons = nil
	switch {
	case len(removed) > 0 || len(typeChanges) > 0:
		if len(removed) > 0 {
			assess.Reasons = append(assess.Reasons, "Removed fields: "+strings.Join(removed, ", "))
		}
		if len(typeChanges) > 0 {
			assess.Reasons = append(assess.Reasons, "Type changes at: "+strings.Join(typeChanges, ", "))
		}
		assess.Category = []models.FailureCategory{models.SchemaBroken}
		assess.Risk = models.High
	case len(added) > 0 && len(valueChanges) == 0:
		assess.Reasons = []string{"Backward-compatible: only new fields added."}
		assess.Category = []models.FailureCategory{models.SchemaAdded}
		assess.Risk = models.Low
	case len(added) > 0:
		assess.Reasons = []string{"Backward-compatible (with value differences): new fields plus value changes on existing fields."}
		assess.Category = []models.FailureCategory{models.SchemaAdded}
		assess.Risk = models.Medium
	case len(valueChanges) > 0:
		assess.Reasons = []string{"Schema identical; only values changed."}
		assess.Category = []models.FailureCategory{models.SchemaUnchanged}
		assess.Risk = models.Medium
	default:
		return false
	}
	return true
}

// mergeAssessments is one assessment of a stream's messages: every field
// each names, graded together. One message is returned as it is.
func mergeAssessments(all []*models.FailureAssessment) *models.FailureAssessment {
	if len(all) == 1 {
		return all[0]
	}
	merged := &models.FailureAssessment{}
	for _, a := range all {
		merged.AddedFields = append(merged.AddedFields, a.AddedFields...)
		merged.RemovedFields = append(merged.RemovedFields, a.RemovedFields...)
		merged.TypeChanges = append(merged.TypeChanges, a.TypeChanges...)
		merged.ValueChanges = append(merged.ValueChanges, a.ValueChanges...)
	}
	for _, l := range []*[]string{&merged.AddedFields, &merged.RemovedFields, &merged.TypeChanges, &merged.ValueChanges} {
		slices.Sort(*l)
		*l = slices.Compact(*l)
	}
	graded := gradeFieldChanges(merged)
	// The messages' own risks stand when higher (one read through a schema,
	// an encoding-only difference, one read no field by field): the worst.
	var cats []models.FailureCategory
	for _, a := range all {
		merged.Risk = matcher.MaxRisk(merged.Risk, a.Risk)
		cats = append(cats, a.Category...)
	}
	// The messages' categories, with the one the merged lists grade to.
	cats = append(cats, merged.Category...)
	merged.Category = nil
	for _, c := range worstSchemaCategory(cats) {
		if !slices.Contains(merged.Category, c) {
			merged.Category = append(merged.Category, c)
		}
	}
	// The field lists' own reasons were written again for the merged lists;
	// a message's other reasons (an encoding-only difference, a reorder, a
	// message read no field by field) stand.
	for _, a := range all {
		for _, r := range a.Reasons {
			if (!graded || !isFieldListReason(r)) && !slices.Contains(merged.Reasons, r) {
				merged.Reasons = append(merged.Reasons, r)
			}
		}
	}
	return merged
}

// isFieldListReason reports whether r is a reason gradeFieldChanges (or the
// JSON grading it mirrors) writes from an assessment's field lists.
func isFieldListReason(r string) bool {
	switch r {
	case "Backward-compatible: only new fields added.",
		"Backward-compatible (with value differences): new fields plus value changes on existing fields.",
		"Schema identical; only values changed.",
		"Schema and values are identical.":
		return true
	}
	return strings.HasPrefix(r, "Removed fields: ") || strings.HasPrefix(r, "Type changes at: ")
}

// fieldNoisePath is a field occurrence path ("5#0.9#0") as body noise names its
// field ("5.9").
func fieldNoisePath(p string) string {
	segs := strings.Split(p, ".")
	for i, s := range segs {
		segs[i], _, _ = strings.Cut(s, "#")
	}
	return strings.Join(segs, ".")
}

func union(a, b map[string]bool) map[string]bool {
	out := make(map[string]bool, len(a)+len(b))
	for k := range a {
		out[k] = true
	}
	for k := range b {
		out[k] = true
	}
	return out
}

func sortedKeys(set map[string]bool) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// nestedMessage is the inside of a block's braces when they hold a message,
// not a string (protoscope writes a string as quoted pieces in braces).
func nestedMessage(block string) (string, bool) {
	open := indexFirstOpenBrace(block)
	if open < 0 {
		return "", false
	}
	closeIdx := findMatchingCloseBrace(block, open)
	if closeIdx <= open {
		return "", false
	}
	inner := block[open+1 : closeIdx]
	if _, isString := joinQuotedPieces(strings.TrimSpace(inner)); isString {
		return "", false
	}
	return inner, true
}
