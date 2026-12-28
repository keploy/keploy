package models

import (
	"context"
	"encoding/json"
	"strings"
)

// What a test set's recordings hold of the shape of a call outside every
// test (UnmatchedCall.SetRecorded), read from every recording of the set as
// the replay loaded it: each test's window and the session's, spent or not.
// A miss's match phase speaks only of the pool its matcher read, one test's
// window and the session's less what was spent, so a call whose shape the set
// recorded only in another test's window (a timer of the application's,
// recorded as it fired inside one test, made between two others on replay)
// found none there although the set has some.

// RecordedCall is a recording of a test set as SetShapeRecordings reads it:
// its kind and the shape of its call (Shape), Read false where keploy reads no
// shape from it.
type RecordedCall struct {
	Kind  Kind
	Shape string
	Read  bool
}

// RecordedCallOf is m as SetShapeRecordings reads it. Keploy reads the shape
// of an HTTP mock's call (its method and its URL's target shape, with each
// path place the mock declares for a test variable written {}) and of a
// MongoDB mock's OP_MSG command (the command and the collection it runs on, as
// a miss's summary names them, in their shape); of a mock whose payload was
// left on disk, from the short shape kept by LeavePayloadOnDisk (falling back
// to LoadPayload only when the shape was not cached or was sealed with ENC:
// and a PayloadMutator is attached). A mock of any other kind, one whose
// payload cannot be read back, a MongoDB mock with no OP_MSG command it can
// read, and a mock that holds a sealed value where its shape is read from
// (sealedMark) are not read.
func RecordedCallOf(m *Mock) RecordedCall {
	if m == nil {
		return RecordedCall{}
	}
	r := RecordedCall{Kind: m.Kind}
	if m.Kind != HTTP && m.Kind != Mongo {
		return r
	}
	if d := m.onDisk; d != nil {
		if d.hasRecordedCall && (!d.recordedCallSealed || d.src == nil || d.src.PayloadMutator() == nil) {
			return d.recordedCall
		}
		if d.src == nil {
			return r
		}
		read, err := d.src.LoadPayload(context.Background(), d.at)
		if err != nil || read == nil {
			return r
		}
		c := *m
		c.onDisk = nil
		c.Spec = read.Spec
		m = &c
	}
	rc, _ := recordedCallFromSpec(m)
	return rc
}

// recordedCallFromSpec extracts RecordedCall from an in-memory mock's Spec.
// sealed is true only when an ENC: seal prevented reading the call shape.
func recordedCallFromSpec(m *Mock) (RecordedCall, bool) {
	if m == nil {
		return RecordedCall{}, false
	}
	r := RecordedCall{Kind: m.Kind}
	if m.Kind == Mongo {
		s, ok, sealed := mongoRecordedSummary(m.Spec.MongoRequests)
		if ok {
			r.Shape, r.Read = strings.Clone(mongoShape(s)), true
			return r, false
		}
		return r, sealed
	}
	if m.Kind != HTTP {
		return r, false
	}
	if req := m.Spec.HTTPReq; req != nil {
		if sealedTarget(req.URL) {
			return r, true
		}
		if shape := CallShape(string(HTTP), string(req.Method)+" "+strings.TrimSpace(req.URL)); shape != "" {
			r.Shape, r.Read = strings.Clone(holePathPlaces(shape, DeclaredPathPlaces(m))), true
		}
	}
	return r, false
}

// sealedMark opens a value Keploy Enterprise sealed in a recording
// ("ENC:<type>:<key>:<ciphertext>"), which a reader that does not open it
// cannot tell from any other: a sealed collection's name reads as a name the
// call does not have, and a sealed path segment's ciphertext in the older
// standard base64 may hold '/', so its path reads as one of more segments.
// A recording that holds one
// where its shape is read from is not read, so the set is never said to have
// no recording of a call's shape because a value of it was sealed.
const sealedMark = "ENC:"

// sealedTarget reports whether rawURL, an HTTP mock's URL, holds a sealed
// value where its shape is read from: anywhere before its query, or in a
// query parameter's name. A sealed query value is read: the shape holds no
// query value (PathShape), nor a component with no '='.
func sealedTarget(rawURL string) bool {
	target, query, _ := strings.Cut(rawURL, "?")
	if strings.Contains(target, sealedMark) {
		return true
	}
	for _, kv := range strings.Split(query, "&") {
		if name, _, hasValue := strings.Cut(kv, "="); hasValue && strings.Contains(name, sealedMark) {
			return true
		}
	}
	return false
}

// mongoMsgSection opens a recorded OP_MSG body section: "{ SectionSingle
// msg: <extended JSON> }".
const mongoMsgSection = "{ SectionSingle msg: "

// mongoRecordedSummary is the call of a MongoDB mock's first request as its
// parser's miss summary names one: the command (the first key of its OP_MSG
// body section) and, when that key's value is a collection's name other than
// the $cmd pseudo-collection, " on <collection>". False for a request that is
// no OP_MSG, whose body section does not read as a command, whose command's
// value does not read, or whose command or collection holds a sealed value
// (sealedMark).
func mongoRecordedSummary(reqs []MongoRequest) (string, bool, bool) {
	if len(reqs) == 0 {
		return "", false, false
	}
	// A request that is no OP_MSG (or a nil one) is a nil msg.
	msg, _ := reqs[0].Message.(*MongoOpMessage)
	if msg == nil {
		return "", false, false
	}
	for _, sec := range msg.Sections {
		body, ok := strings.CutPrefix(sec, mongoMsgSection)
		if !ok {
			continue
		}
		// A token that is not there (a read error) is nil, which is
		// neither the document's "{" nor a name.
		dec := json.NewDecoder(strings.NewReader(body))
		if open, _ := dec.Token(); open != json.Delim('{') {
			return "", false, strings.Contains(body, sealedMark)
		}
		key, _ := dec.Token()
		cmd, _ := key.(string)
		if cmd == "" {
			return "", false, strings.Contains(body, sealedMark)
		}
		// A value that does not read (a sealed value written bare) may
		// be the collection's name.
		value, err := dec.Token()
		if err != nil {
			return "", false, strings.Contains(body, sealedMark)
		}
		coll, _ := value.(string)
		if strings.Contains(cmd, sealedMark) || strings.Contains(coll, sealedMark) {
			return "", false, true
		}
		if coll != "" && coll != "$cmd" {
			return cmd + " on " + coll, true, false
		}
		return cmd, true, false
	}
	return "", false, false
}

// recordedKindOf is the kind of the mocks that record a call of protocol, as
// a miss names its protocol, for the protocols whose recordings keploy reads
// a shape from (RecordedCallOf): HTTP's and MongoDB's.
func recordedKindOf(protocol string) (Kind, bool) {
	switch {
	case strings.EqualFold(protocol, "HTTP"), strings.EqualFold(protocol, "HTTPS"):
		return HTTP, true
	case isMongoCall(protocol):
		return Mongo, true
	}
	return "", false
}

// SetShapeRecordings says what recorded, every recording of c's test set
// (RecordedCallOf), holds of c's shape: RecordedShape when one of c's kind has
// it (a path segment either side writes {} stands for any), RecordedNone when
// keploy read every recording of c's kind and none has it (or the set has
// none of c's kind), and "" when it cannot tell: c's protocol is one keploy
// reads no shape of from a recording (any but HTTP and MongoDB), c's summary
// has no shape, or a recording of c's kind was not read.
func SetShapeRecordings(c UnmatchedCall, recorded []RecordedCall) string {
	kind, ok := recordedKindOf(c.Protocol)
	if !ok {
		return ""
	}
	shape := MissShape(c)
	if isMongoCall(c.Protocol) {
		// A miss's shape names its database and filter keys where its
		// rendered request holds them; a recording's names neither.
		shape = CallShape(c.Protocol, c.ActualSummary)
	}
	if shape == "" {
		return ""
	}
	out := RecordedNone
	for _, r := range recorded {
		if r.Kind != kind {
			continue
		}
		if !r.Read {
			out = ""
			continue
		}
		if sameCallShape(shape, r.Shape) {
			return RecordedShape
		}
	}
	return out
}

// sameCallShape reports whether shapes a and b are one call's: equal, or
// equal segment by segment where either writes a segment {}.
func sameCallShape(a, b string) bool {
	if a == b {
		return true
	}
	as, bs := strings.Split(a, "/"), strings.Split(b, "/")
	if len(as) != len(bs) {
		return false
	}
	for i := range as {
		if as[i] != bs[i] && as[i] != pathHole && bs[i] != pathHole {
			return false
		}
	}
	return true
}
