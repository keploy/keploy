package protoschema

import (
	"sort"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// keepWireShape is enc, a message re-encoded after an edit, with two choices
// of the recording orig's encoding kept where the edit kept the value: a
// field the recording wrote explicitly at its zero value (an implicit-
// presence scalar, which proto3 encoding drops) is written again, and a
// repeated scalar the recording wrote unpacked (one record per element) or
// packed is written that way again. Either would otherwise read as a change
// of the body to keploy's comparison. Fields come out in field-number order,
// which the comparison does not read (it compares field numbers in any
// order); a map's entries in key order. Singular message fields are kept so
// at each level, and a repeated message field's elements when the edit kept
// their count (paired by position); a level either side cannot parse is left
// as encoded.
func keepWireShape(md protoreflect.MessageDescriptor, orig, enc []byte) []byte {
	if md == nil {
		return enc
	}
	o, ok1 := records(orig)
	e, ok2 := records(enc)
	if !ok1 || !ok2 {
		return enc
	}
	byNum := func(rs []record) map[protowire.Number][]record {
		m := map[protowire.Number][]record{}
		for _, r := range rs {
			m[r.num] = append(m[r.num], r)
		}
		return m
	}
	on, en := byNum(o), byNum(e)
	var out []record
	nums := map[protowire.Number]bool{}
	for n := range on {
		nums[n] = true
	}
	for n := range en {
		nums[n] = true
	}
	sorted := make([]protowire.Number, 0, len(nums))
	for n := range nums {
		sorted = append(sorted, n)
	}
	sort.Slice(sorted, func(a, b int) bool { return sorted[a] < sorted[b] })
	for _, n := range sorted {
		fd := md.Fields().ByNumber(n)
		or, er := on[n], en[n]
		switch {
		case fd == nil || fd.IsMap():
			out = append(out, er...)
		case fd.IsList() && fd.Message() == nil:
			out = append(out, listInShape(fd, or, er)...)
		case fd.Message() != nil:
			for i, r := range er {
				// Elements pair by position only when the edit kept their
				// count: with one removed or added, position i is another
				// element.
				if len(or) == len(er) && or[i].typ == protowire.BytesType && r.typ == protowire.BytesType {
					r = bytesRecord(n, keepWireShape(fd.Message(), or[i].val, r.val))
				}
				out = append(out, r)
			}
		case len(er) == 0 && len(or) == 1 && zeroRecord(or[0]) && !fd.HasPresence() && fd.ContainingOneof() == nil:
			// Written at its zero value by the recording; the edit kept it.
			// Not a field with presence (proto3 optional, a oneof member):
			// encoding writes one of those whenever it is set, so its
			// absence is the edit's (cleared, another member chosen).
			out = append(out, or[0])
		default:
			out = append(out, er...)
		}
	}
	var b []byte
	for _, r := range out {
		b = append(b, r.raw...)
	}
	return b
}

// record is one field record of a message's wire: its number, wire type,
// value (a length-delimited one's content, else its encoded value) and its
// whole encoding.
type record struct {
	num protowire.Number
	typ protowire.Type
	val []byte
	raw []byte
}

func records(b []byte) ([]record, bool) {
	var out []record
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return nil, false
		}
		m := protowire.ConsumeFieldValue(num, typ, b[n:])
		if m < 0 {
			return nil, false
		}
		r := record{num: num, typ: typ, raw: b[:n+m], val: b[n : n+m]}
		if typ == protowire.BytesType {
			v, _ := protowire.ConsumeBytes(b[n:])
			r.val = v
		}
		out = append(out, r)
		b = b[n+m:]
	}
	return out, true
}

func bytesRecord(n protowire.Number, v []byte) record {
	raw := protowire.AppendTag(nil, n, protowire.BytesType)
	raw = protowire.AppendBytes(raw, v)
	return record{num: n, typ: protowire.BytesType, val: v, raw: raw}
}

// zeroRecord reports whether a scalar record holds its type's zero value.
func zeroRecord(r record) bool {
	switch r.typ {
	case protowire.VarintType:
		v, _ := protowire.ConsumeVarint(r.val)
		return v == 0
	case protowire.Fixed32Type:
		v, _ := protowire.ConsumeFixed32(r.val)
		return v == 0
	case protowire.Fixed64Type:
		v, _ := protowire.ConsumeFixed64(r.val)
		return v == 0
	case protowire.BytesType:
		return len(r.val) == 0
	}
	return false
}

// elemType is the wire type one element of a packable repeated scalar is
// written with unpacked.
func elemType(fd protoreflect.FieldDescriptor) (protowire.Type, bool) {
	switch fd.Kind() {
	case protoreflect.BoolKind, protoreflect.EnumKind, protoreflect.Int32Kind, protoreflect.Int64Kind,
		protoreflect.Uint32Kind, protoreflect.Uint64Kind, protoreflect.Sint32Kind, protoreflect.Sint64Kind:
		return protowire.VarintType, true
	case protoreflect.Fixed32Kind, protoreflect.Sfixed32Kind, protoreflect.FloatKind:
		return protowire.Fixed32Type, true
	case protoreflect.Fixed64Kind, protoreflect.Sfixed64Kind, protoreflect.DoubleKind:
		return protowire.Fixed64Type, true
	}
	return 0, false
}

// listInShape is a repeated scalar's records enc, written packed or
// unpacked as the recording's were (a list the recording did not hold, as
// encoded).
func listInShape(fd protoreflect.FieldDescriptor, orig, enc []record) []record {
	et, packable := elemType(fd)
	if !packable || len(orig) == 0 || len(enc) == 0 {
		return enc
	}
	// The elements' encoded values, whichever way enc wrote them.
	var elems [][]byte
	for _, r := range enc {
		if r.typ != protowire.BytesType {
			elems = append(elems, r.val)
			continue
		}
		for v := r.val; len(v) > 0; {
			m := protowire.ConsumeFieldValue(fd.Number(), et, v)
			if m < 0 {
				return enc
			}
			elems = append(elems, v[:m])
			v = v[m:]
		}
	}
	unpacked := orig[0].typ != protowire.BytesType
	if unpacked {
		out := make([]record, 0, len(elems))
		for _, v := range elems {
			raw := protowire.AppendTag(nil, fd.Number(), et)
			out = append(out, record{num: fd.Number(), typ: et, val: v, raw: append(raw, v...)})
		}
		return out
	}
	var packed []byte
	for _, v := range elems {
		packed = append(packed, v...)
	}
	return []record{bytesRecord(fd.Number(), packed)}
}
