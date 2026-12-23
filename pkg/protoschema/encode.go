package protoschema

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/protocolbuffers/protoscope"
	"go.keploy.io/server/v3/utils"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"
)

// ErrUnknownFieldEdited is returned by EncodeProtoscope when an edit changes,
// adds or removes a field the schema does not define ("#<number>"): such a
// field is shown decoded by a guess at its wire type, which cannot be written
// back. It is edited by field number instead.
var ErrUnknownFieldEdited = fmt.Errorf("a field the schema does not define (shown as #<number>) was changed; edit it by field number")

// EncodeProtoscope is a message edited by its field names written back as a
// test case stores it (protoscope text): edited is the message as DecodeWire
// shows it (field names, "#<number>" for the fields the schema does not
// define), with the user's changes; original is the message as recorded.
//
// A field the schema defines takes its edited value. A field it does not
// define is carried over from the recording byte for byte, at its place in
// the message (the top level, a message field, an element of a repeated
// message field, a map value), and may not be edited: ErrUnknownFieldEdited.
// The result is the message's encoding in field-number order, in the shape
// the recording wrote it where the edit kept its value (keepWireShape): an
// explicit zero, a repeated number packed or not.
func (s *Schema) EncodeProtoscope(md protoreflect.MessageDescriptor, edited []byte, original string) (string, error) {
	origWire, err := utils.ProtoTextToWire(original)
	if err != nil {
		return "", fmt.Errorf("read the recorded body: %w", err)
	}
	orig := dynamicpb.NewMessage(md)
	if err := (proto.UnmarshalOptions{Resolver: s.types, DiscardUnknown: false}).Unmarshal(origWire, orig); err != nil {
		return "", fmt.Errorf("the recorded body is not a %s: %w", md.FullName(), err)
	}
	origShown, err := s.DecodeWire(md, origWire)
	if err != nil {
		return "", err
	}

	var editedObj, origObj any
	if err := decodeNumbers(edited, &editedObj); err != nil {
		return "", fmt.Errorf("the edited message is not JSON: %w", err)
	}
	if err := decodeNumbers(origShown.JSON, &origObj); err != nil {
		return "", err
	}
	if !sameUnknown(origObj, editedObj) {
		return "", ErrUnknownFieldEdited
	}
	stripped, err := json.Marshal(withoutUnknown(editedObj))
	if err != nil {
		return "", err
	}
	msg := dynamicpb.NewMessage(md)
	if err := (protojson.UnmarshalOptions{Resolver: s.types}).Unmarshal(stripped, msg); err != nil {
		return "", fmt.Errorf("the edited message is not a %s: %w", md.FullName(), err)
	}
	carryUnknown(orig, msg)
	wire, err := proto.MarshalOptions{Deterministic: true}.Marshal(msg)
	if err != nil {
		return "", fmt.Errorf("encode %s: %w", md.FullName(), err)
	}
	return protoscope.Write(keepWireShape(md, origWire, wire), protoscope.WriterOptions{}), nil
}

func decodeNumbers(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	return dec.Decode(v)
}

// isUnknownKey reports whether a decoded message's key is a field the schema
// does not define ("#<number>").
func isUnknownKey(k string) bool { return strings.HasPrefix(k, "#") }

// withoutUnknown is v with every "#<number>" key removed, at any depth.
func withoutUnknown(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, c := range t {
			if !isUnknownKey(k) {
				out[k] = withoutUnknown(c)
			}
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, c := range t {
			out[i] = withoutUnknown(c)
		}
		return out
	}
	return v
}

// sameUnknown reports whether the "#<number>" fields of the edited message
// are the recording's: the same keys with the same values, at the same
// places. A place the edit removed whole (a message field, a list element)
// takes its unknown fields with it, which is no edit of them; a place it
// added has none.
func sameUnknown(orig, edited any) bool {
	o, e := unknownAt(orig, ""), unknownAt(edited, "")
	for path, ov := range o {
		ev, ok := e[path]
		if !ok {
			if parentRemoved(path, edited) {
				continue
			}
			return false
		}
		if !reflect.DeepEqual(ov, ev) {
			return false
		}
	}
	for path := range e {
		if _, ok := o[path]; !ok {
			return false
		}
	}
	return true
}

// unknownAt lists every "#<number>" value of v by its JSON path.
func unknownAt(v any, at string) map[string]any {
	out := map[string]any{}
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			p := at + "/" + k
			if isUnknownKey(k) {
				out[p] = t[k]
				continue
			}
			for kk, vv := range unknownAt(t[k], p) {
				out[kk] = vv
			}
		}
	case []any:
		for i, c := range t {
			for kk, vv := range unknownAt(c, fmt.Sprintf("%s/%d", at, i)) {
				out[kk] = vv
			}
		}
	}
	return out
}

// parentRemoved reports whether the place holding the unknown field at path
// is gone from v (the edit removed the message or the element).
func parentRemoved(path string, v any) bool {
	segs := strings.Split(strings.TrimPrefix(path, "/"), "/")
	cur := v
	for _, seg := range segs[:len(segs)-1] {
		switch t := cur.(type) {
		case map[string]any:
			next, ok := t[seg]
			if !ok {
				return true
			}
			cur = next
		case []any:
			i := 0
			if _, err := fmt.Sscanf(seg, "%d", &i); err != nil || i >= len(t) {
				return true
			}
			cur = t[i]
		default:
			return true
		}
	}
	return false
}

// carryUnknown copies the unknown fields of orig into msg, at the same places:
// the message itself, each message field both set, each element of a
// repeated message field both have at an index, and each map value both have
// at a key.
func carryUnknown(orig, msg protoreflect.Message) {
	if u := orig.GetUnknown(); len(u) > 0 {
		msg.SetUnknown(append(protoreflect.RawFields(nil), u...))
	}
	orig.Range(func(fd protoreflect.FieldDescriptor, ov protoreflect.Value) bool {
		if !msg.Has(fd) {
			return true
		}
		switch {
		case fd.IsMap():
			if fd.MapValue().Message() == nil {
				return true
			}
			nm := msg.Get(fd).Map()
			ov.Map().Range(func(k protoreflect.MapKey, v protoreflect.Value) bool {
				if nv := nm.Get(k); nv.IsValid() {
					carryUnknown(v.Message(), nv.Message())
				}
				return true
			})
		case fd.IsList():
			if fd.Message() == nil {
				return true
			}
			ol, nl := ov.List(), msg.Get(fd).List()
			for i := 0; i < ol.Len() && i < nl.Len(); i++ {
				carryUnknown(ol.Get(i).Message(), nl.Get(i).Message())
			}
		case fd.Message() != nil:
			carryUnknown(ov.Message(), msg.Get(fd).Message())
		}
		return true
	})
}
