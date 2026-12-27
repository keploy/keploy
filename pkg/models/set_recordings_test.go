package models

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
)

func shapeHTTPMock(method, url string, vars MockVariables) *Mock {
	return &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: Method(method), URL: url}, Variables: vars}}
}

func mongoMock(sections ...string) *Mock {
	return &Mock{Kind: Mongo, Spec: MockSpec{MongoRequests: []MongoRequest{{Message: &MongoOpMessage{Sections: sections}}}}}
}

// Keploy reads the shape of an HTTP mock's call and of a MongoDB mock's OP_MSG
// command, as a miss's summary names them; no other mock's.
func TestRecordedCallOfReadsHTTPAndMongoCommands(t *testing.T) {
	for _, c := range []struct {
		name string
		m    *Mock
		want RecordedCall
	}{
		{"http", shapeHTTPMock("GET", "http://clock:80/api/tick?zone=utc", nil), RecordedCall{Kind: HTTP, Shape: CallShape("HTTP", "GET /api/tick?zone=utc"), Read: true}},
		{"http declared place", shapeHTTPMock("GET", "http://users/u/alice", MockVariables{"user": {Bind: "url.path[1]"}}), RecordedCall{Kind: HTTP, Shape: "GET /u/{}", Read: true}},
		{"mongo command on a collection", mongoMock(`{ SectionSingle msg: {"delete":"sessions","ordered":true,"$db":"api"} }`), RecordedCall{Kind: Mongo, Shape: "delete on sessions", Read: true}},
		{"mongo command with no collection", mongoMock(`{ SectionSingle msg: {"ping":1,"$db":"admin"} }`), RecordedCall{Kind: Mongo, Shape: "ping", Read: true}},
		{"mongo $cmd", mongoMock(`{ SectionSingle msg: {"isMaster":"$cmd"} }`), RecordedCall{Kind: Mongo, Shape: "isMaster", Read: true}},
		{"mongo sequence first", mongoMock(`{ SectionSingle identifier: documents }`, `{ SectionSingle msg: {"insert":"carts"} }`), RecordedCall{Kind: Mongo, Shape: "insert on carts", Read: true}},
		{"mongo unreadable body", mongoMock(`{ SectionSingle msg: [1] }`), RecordedCall{Kind: Mongo}},
		{"mongo body no document", mongoMock(`{ SectionSingle msg: ["find","sessions"] }`), RecordedCall{Kind: Mongo}},
		{"mongo body with an empty key", mongoMock(`{ SectionSingle msg: {"":"sessions"} }`), RecordedCall{Kind: Mongo}},
		{"mongo no OP_MSG", &Mock{Kind: Mongo, Spec: MockSpec{MongoRequests: []MongoRequest{{Message: &MongoOpQuery{FullCollectionName: "api.sessions"}}}}}, RecordedCall{Kind: Mongo}},
		{"mongo no request", &Mock{Kind: Mongo}, RecordedCall{Kind: Mongo}},
		{"http no request", &Mock{Kind: HTTP}, RecordedCall{Kind: HTTP}},
		{"http with no method or URL", shapeHTTPMock("", "", nil), RecordedCall{Kind: HTTP}},
		// A value Keploy Enterprise sealed (read as on disk) where the
		// shape is read from leaves the recording unread; a sealed query
		// value does not, as the shape holds no query value.
		{"http sealed segment", shapeHTTPMock("GET", "http://clock:80/api/ENC:t:k:dGljaw", nil), RecordedCall{Kind: HTTP}},
		{"http sealed segment of standard base64", shapeHTTPMock("GET", "http://clock:80/api/ENC:t:k:dG/ljaw==", nil), RecordedCall{Kind: HTTP}},
		{"http sealed query name", shapeHTTPMock("GET", "http://clock/api/tick?ENC:t:k:em9uZQ=utc", nil), RecordedCall{Kind: HTTP}},
		{"http sealed query value", shapeHTTPMock("GET", "http://clock/api/tick?zone=ENC%3At%3Ak%3AdXRj&flag", nil),
			RecordedCall{Kind: HTTP, Shape: CallShape("HTTP", "GET /api/tick?zone=utc&flag"), Read: true}},
		{"http sealed query value not escaped", shapeHTTPMock("GET", "http://clock/api/tick?zone=ENC:t:k:dXRj", nil),
			RecordedCall{Kind: HTTP, Shape: CallShape("HTTP", "GET /api/tick?zone=utc"), Read: true}},
		{"http sealed bare query component", shapeHTTPMock("GET", "http://clock/api/tick?ENC:t:k:MTY5", nil),
			RecordedCall{Kind: HTTP, Shape: CallShape("HTTP", "GET /api/tick?1697040000"), Read: true}},
		{"mongo sealed collection", mongoMock(`{ SectionSingle msg: {"find":"ENC:t:k:dXNlcnM","$db":"api"} }`), RecordedCall{Kind: Mongo}},
		{"mongo collection holding a sealed part", mongoMock(`{ SectionSingle msg: {"find":"users_ENC:t:k:NDI","$db":"api"} }`), RecordedCall{Kind: Mongo}},
		{"mongo sealed command", mongoMock(`{ SectionSingle msg: {"ENC:t:k:ZmluZA":"users"} }`), RecordedCall{Kind: Mongo}},
		{"mongo sealed command with no collection", mongoMock(`{ SectionSingle msg: {"ENC:t:k:cGluZw":1} }`), RecordedCall{Kind: Mongo}},
		{"mongo command whose value does not read", mongoMock(`{ SectionSingle msg: {"find":ENC:t:k:dXNlcnM} }`), RecordedCall{Kind: Mongo}},
		{"mongo command whose value is a document", mongoMock(`{ SectionSingle msg: {"explain":{"find":"users"}} }`), RecordedCall{Kind: Mongo, Shape: "explain", Read: true}},
		{"mongo with an HTTP request", &Mock{Kind: Mongo, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "GET", URL: "http://clock/api/tick"},
			MongoRequests: []MongoRequest{{Message: &MongoOpMessage{Sections: []string{`{ SectionSingle msg: {"find":"ticks"} }`}}}}}}, RecordedCall{Kind: Mongo, Shape: "find on ticks", Read: true}},
		{"redis", &Mock{Kind: REDIS}, RecordedCall{Kind: REDIS}},
		{"nil", nil, RecordedCall{}},
	} {
		if got := RecordedCallOf(c.m); got != c.want {
			t.Errorf("%s: RecordedCallOf = %+v; want %+v", c.name, got, c.want)
		}
	}
}

// What a set's recordings hold of a call's shape is read from every one of
// them: a recording of its shape anywhere in the set is "shape", none of its
// kind with it "none", and a call whose kind keploy reads no shape of, or a
// recording of its kind keploy did not read, "": it cannot tell.
func TestSetShapeRecordingsReadsTheWholeSet(t *testing.T) {
	tick := RecordedCallOf(shapeHTTPMock("GET", "http://clock:80/api/tick", nil))
	user := RecordedCallOf(shapeHTTPMock("GET", "http://users/u/alice", MockVariables{"user": {Bind: "url.path[1]"}}))
	del := RecordedCallOf(mongoMock(`{ SectionSingle msg: {"delete":"sessions"} }`))
	unread := RecordedCall{Kind: HTTP}
	get := UnmatchedCall{Protocol: "HTTP", ActualSummary: "GET /api/tick", MatchPhase: MatchPhaseNoMocks}
	for _, c := range []struct {
		name     string
		call     UnmatchedCall
		recorded []RecordedCall
		want     string
	}{
		{"recorded in another window", get, []RecordedCall{del, tick}, RecordedShape},
		{"recorded under https", UnmatchedCall{Protocol: "HTTPS", ActualSummary: "GET http://clock/api/tick"}, []RecordedCall{tick}, RecordedShape},
		{"a declared place holds another value", UnmatchedCall{Protocol: "HTTP", ActualSummary: "GET /u/bob"}, []RecordedCall{user}, RecordedShape},
		{"another method", UnmatchedCall{Protocol: "HTTP", ActualSummary: "POST /api/tick"}, []RecordedCall{tick}, RecordedNone},
		{"another path", UnmatchedCall{Protocol: "HTTP", ActualSummary: "GET /api/tock"}, []RecordedCall{tick, del}, RecordedNone},
		{"none of its kind", get, []RecordedCall{del}, RecordedNone},
		{"an empty set", get, nil, RecordedNone},
		{"one of its kind not read", get, []RecordedCall{unread, user}, ""},
		{"read after a match", get, []RecordedCall{unread, tick}, RecordedShape},
		{"mongo recorded", UnmatchedCall{Protocol: "Mongo", ActualSummary: "delete on sessions", MatchPhase: MatchPhaseSchema}, []RecordedCall{tick, del}, RecordedShape},
		{"mongo another collection", UnmatchedCall{Protocol: "MongoDB", ActualSummary: "delete on carts"}, []RecordedCall{del}, RecordedNone},
		{"a protocol keploy reads no shape of", UnmatchedCall{Protocol: "Redis", Command: "GET"}, nil, ""},
		{"http2", UnmatchedCall{Protocol: "HTTP2", ActualSummary: "GET /api/tick"}, []RecordedCall{tick}, ""},
		{"no summary", UnmatchedCall{Protocol: "HTTP"}, nil, ""},
		// A recording that holds a value Keploy Enterprise sealed where
		// its shape is read from (read as on disk, never opened) makes the
		// set's answer for the call's kind "cannot tell", never "none";
		// one recording of the call's shape still says "shape".
		{"a segment recorded sealed", get, []RecordedCall{RecordedCallOf(shapeHTTPMock("GET", "http://clock:80/api/ENC:t:k:dGljaw", nil))}, ""},
		{"mongo collection recorded sealed", UnmatchedCall{Protocol: "Mongo", ActualSummary: "delete on sessions", MatchPhase: MatchPhaseNoMocks},
			[]RecordedCall{RecordedCallOf(mongoMock(`{ SectionSingle msg: {"delete":"ENC:t:k:c2Vzc2lvbnM","$db":"api"} }`)), tick}, ""},
		{"mongo collection recorded sealed and the call's own", UnmatchedCall{Protocol: "Mongo", ActualSummary: "delete on sessions"},
			[]RecordedCall{RecordedCallOf(mongoMock(`{ SectionSingle msg: {"delete":"ENC:t:k:c2Vzc2lvbnM"} }`)), del}, RecordedShape},
		{"http recorded sealed, a mongo call", UnmatchedCall{Protocol: "Mongo", ActualSummary: "delete on carts"},
			[]RecordedCall{RecordedCallOf(shapeHTTPMock("GET", "http://clock:80/api/ENC:t:k:dGljaw", nil)), del}, RecordedNone},
		{"another kind with its shape", get, []RecordedCall{{Kind: Mongo, Shape: CallShape("HTTP", "GET /api/tick"), Read: true}}, RecordedNone},
		{"a shorter path", UnmatchedCall{Protocol: "HTTP", ActualSummary: "GET /api"}, []RecordedCall{tick}, RecordedNone},
		{"a place the call holes", UnmatchedCall{Protocol: "HTTP", ActualSummary: "GET /u/bob", VariablePlaces: []string{"url.path[1]"}},
			[]RecordedCall{RecordedCallOf(shapeHTTPMock("GET", "http://users/u/alice", nil))}, RecordedShape},
		{"mongo as received, with its database", UnmatchedCall{Protocol: "Mongo", ActualSummary: "delete on sessions", ReceivedReq: `{"cmd":{"delete":"sessions","$db":"api"}}`},
			[]RecordedCall{del}, RecordedShape},
	} {
		if got := SetShapeRecordings(c.call, c.recorded); got != c.want {
			t.Errorf("%s: SetShapeRecordings = %q; want %q", c.name, got, c.want)
		}
	}
}

// A phase that compared recordings of the call's shape says the set has
// some; any other phase says what a read of the whole set found, and nothing
// without one: a pool that held no recording of the shape is one test's.
func TestShapeRecordingsNeedsTheWholeSetToSayNone(t *testing.T) {
	for _, c := range []struct {
		phase, set, want string
	}{
		{MatchPhaseBody, "", RecordedShape},
		{MatchPhaseStrict, RecordedNone, RecordedShape},
		{MatchPhaseVariable, "", RecordedShape},
		{MatchPhaseNoMocks, "", ""},
		{MatchPhaseSchema, "", ""},
		{MatchPhaseNoMocks, RecordedNone, RecordedNone},
		{MatchPhaseSchema, RecordedShape, RecordedShape},
		{MatchPhaseExhausted, RecordedNone, RecordedNone},
		{"", "bogus", ""},
	} {
		if got := (UnmatchedCall{MatchPhase: c.phase, SetRecorded: c.set}).ShapeRecordings(); got != c.want {
			t.Errorf("phase %q, set %q: ShapeRecordings = %q; want %q", c.phase, c.set, got, c.want)
		}
	}
	if got := (UnmatchedCall{MatchPhase: MatchPhaseNoMocks, SetRecorded: RecordedNone}).Sanitized().ShapeRecordings(); got != RecordedNone {
		t.Errorf("a sanitized call says %q; it keeps what the set read found", got)
	}
}

// Only a call that names no closest recording and does not already know the
// set has one of its shape needs its whole set read: one with a closest
// recording says its diffs, one whose phase or read found the shape says so.
// A read that said "none" or could not tell is read again (another path's
// read may say more), never trusted as "shape".
func TestNeedsSetRecordedOnlyWhenNothingSaysTheShape(t *testing.T) {
	for _, c := range []struct {
		name string
		call UnmatchedCall
		want bool
	}{
		{"no closest, phase found none", UnmatchedCall{MatchPhase: MatchPhaseNoMocks}, true},
		{"no closest, schema phase", UnmatchedCall{MatchPhase: MatchPhaseSchema}, true},
		{"no closest, no phase", UnmatchedCall{}, true},
		{"no closest, read said none", UnmatchedCall{MatchPhase: MatchPhaseNoMocks, SetRecorded: RecordedNone}, true},
		{"no closest, read could not tell", UnmatchedCall{SetRecorded: "bogus"}, true},
		{"no closest, read found the shape", UnmatchedCall{MatchPhase: MatchPhaseNoMocks, SetRecorded: RecordedShape}, false},
		{"no closest, body phase compared the shape", UnmatchedCall{MatchPhase: MatchPhaseBody}, false},
		{"no closest, strict phase", UnmatchedCall{MatchPhase: MatchPhaseStrict}, false},
		{"no closest, variable phase", UnmatchedCall{MatchPhase: MatchPhaseVariable}, false},
		{"a closest recording, phase found none", UnmatchedCall{ClosestMock: "mock-3", MatchPhase: MatchPhaseNoMocks}, false},
		{"a closest recording, read said none", UnmatchedCall{ClosestMock: "mock-3", SetRecorded: RecordedNone}, false},
	} {
		if got := c.call.NeedsSetRecorded(); got != c.want {
			t.Errorf("%s: NeedsSetRecorded = %v; want %v", c.name, got, c.want)
		}
	}
}

// A plaintext recording whose payload LeavePayloadOnDisk left on disk keeps
// its short call shape in memory (zero LoadPayload calls); a sealed recording
// with a PayloadMutator reads back through LoadPayload and returns unread when
// the file cannot be read back.
func TestRecordedCallOfReadsAPayloadLeftOnDisk(t *testing.T) {
	wantPlain := RecordedCall{Kind: HTTP, Shape: CallShape("HTTP", "GET /api/tick"), Read: true}
	for _, c := range []struct {
		name string
		err  error
	}{
		{"plain cached", nil},
		{"plain cached despite replaced file", ErrPayloadFileReplaced},
		{"plain cached despite unreadable file", errors.New("the file is cut")},
	} {
		recorded := shapeHTTPMock("GET", "http://clock:80/api/tick", nil)
		src := &countingOnDiskSource{recorded: recorded, err: c.err}
		m := recorded.DeepCopy()
		m.LeavePayloadOnDisk(src, PayloadAt{Name: "tick"})
		if m.Spec.HTTPReq != nil {
			t.Fatalf("%s: the mock kept its payload in memory", c.name)
		}
		if got := RecordedCallOf(m); got != wantPlain {
			t.Errorf("%s: RecordedCallOf = %+v; want %+v", c.name, got, wantPlain)
		}
		if got := src.loads.Load(); got != 0 {
			t.Errorf("%s: LoadPayload calls = %d; want 0", c.name, got)
		}
	}

	for _, c := range []struct {
		name string
		err  error
		want RecordedCall
	}{
		{"sealed decrypted read back", nil, wantPlain},
		{"sealed file replaced", ErrPayloadFileReplaced, RecordedCall{Kind: HTTP}},
		{"sealed unreadable", errors.New("the file is cut"), RecordedCall{Kind: HTTP}},
	} {
		recorded := shapeHTTPMock("GET", "http://clock:80/api/ENC:t:k:dGljaw", nil)
		src := &countingOnDiskSource{
			recorded: recorded,
			err:      c.err,
			mutator: func(_ context.Context, mk *Mock) error {
				mk.Spec.HTTPReq.URL = "http://clock:80/api/tick"
				return nil
			},
		}
		m := recorded.DeepCopy()
		m.LeavePayloadOnDisk(src, PayloadAt{Name: "tick"})
		if m.Spec.HTTPReq != nil {
			t.Fatalf("%s: the mock kept its payload in memory", c.name)
		}
		if got := RecordedCallOf(m); got != c.want {
			t.Errorf("%s: RecordedCallOf = %+v; want %+v", c.name, got, c.want)
		}
		if got := src.loads.Load(); got != 1 {
			t.Errorf("%s: LoadPayload calls = %d; want 1", c.name, got)
		}
	}
}

// Two shapes are one call's where they are equal segment by segment, either
// side writing a segment {} for any, and of one length.
func TestSameCallShapeHolesEitherSide(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"GET /u/{}", "GET /u/alice", true},
		{"GET /u/alice", "GET /u/{}", true},
		{"GET /u/alice", "GET /u/bob", false},
		{"GET /u", "GET /u/{}", false},
		{"delete on sessions", "delete on sessions", true},
	} {
		if got := sameCallShape(c.a, c.b); got != c.want {
			t.Errorf("sameCallShape(%q, %q) = %v; want %v", c.a, c.b, got, c.want)
		}
	}
}

type countingOnDiskSource struct {
	recorded *Mock
	err      error
	mutator  PayloadMutator
	loads    atomic.Int64
}

func (s *countingOnDiskSource) LoadPayload(ctx context.Context, _ PayloadAt) (*Mock, error) {
	s.loads.Add(1)
	if s.err != nil {
		return nil, s.err
	}
	cp := s.recorded.DeepCopy()
	if s.mutator != nil {
		if err := s.mutator(ctx, cp); err != nil {
			return nil, err
		}
	}
	return cp, nil
}
func (s *countingOnDiskSource) SetPayloadMutator(m PayloadMutator) { s.mutator = m }
func (s *countingOnDiskSource) PayloadMutator() PayloadMutator     { return s.mutator }

// TestRecordedCallOfOnDiskZeroLoadPayloadFor30k verifies INBOX 04:18 #4:
// calling RecordedCallOf across 30,000 SQS/HTTP and MongoDB mocks left on disk
// must perform 0 LoadPayload calls (down from 30,000), while preserving exact
// shapes (including DeclaredPathPlaces) and still decrypting sealed (ENC:)
// payloads when a PayloadMutator is registered.
func TestRecordedCallOfOnDiskZeroLoadPayloadFor30k(t *testing.T) {
	const n = 30000
	sqsTemplate := shapeHTTPMock("POST", "/", nil)
	sqsTemplate.Spec.HTTPReq.Header = map[string]string{"X-Amz-Target": "AmazonSQS.SendMessage"}
	src := &countingOnDiskSource{recorded: sqsTemplate}

	wantSQS := RecordedCall{Kind: HTTP, Shape: CallShape("HTTP", "POST /"), Read: true}
	mocks := make([]*Mock, n)
	for i := 0; i < n; i++ {
		m := sqsTemplate.DeepCopy()
		m.Name = fmt.Sprintf("mock-%d", i+1)
		m.LeavePayloadOnDisk(src, PayloadAt{Name: m.Name})
		mocks[i] = m
	}

	for i, m := range mocks {
		if got := RecordedCallOf(m); got != wantSQS {
			t.Fatalf("mock[%d]: RecordedCallOf = %+v, want %+v", i, got, wantSQS)
		}
	}
	if got := src.loads.Load(); got != 0 {
		t.Fatalf("30,000 on-disk SQS/HTTP mocks triggered %d LoadPayload calls, want 0", got)
	}

	// HTTP mock with DeclaredPathPlaces + MongoDB OP_MSG mock: 0 LoadPayload calls.
	httpVarRec := shapeHTTPMock("GET", "http://users/u/alice", MockVariables{"user": {Bind: "url.path[1]"}})
	httpVarSrc := &countingOnDiskSource{recorded: httpVarRec}
	httpVar := httpVarRec.DeepCopy()
	httpVar.LeavePayloadOnDisk(httpVarSrc, PayloadAt{Name: "u1"})
	wantHTTPVar := RecordedCall{Kind: HTTP, Shape: "GET /u/{}", Read: true}
	if got := RecordedCallOf(httpVar); got != wantHTTPVar {
		t.Fatalf("http var on-disk RecordedCallOf = %+v, want %+v", got, wantHTTPVar)
	}
	if got := httpVarSrc.loads.Load(); got != 0 {
		t.Fatalf("http var on-disk LoadPayload calls = %d, want 0", got)
	}

	mongoRec := mongoMock(`{ SectionSingle msg: {"delete":"sessions","$db":"api"} }`)
	mongoSrc := &countingOnDiskSource{recorded: mongoRec}
	mm := mongoRec.DeepCopy()
	mm.LeavePayloadOnDisk(mongoSrc, PayloadAt{Name: "m1"})
	wantMongo := RecordedCall{Kind: Mongo, Shape: "delete on sessions", Read: true}
	if got := RecordedCallOf(mm); got != wantMongo {
		t.Fatalf("mongo on-disk RecordedCallOf = %+v, want %+v", got, wantMongo)
	}
	if got := mongoSrc.loads.Load(); got != 0 {
		t.Fatalf("mongo on-disk LoadPayload calls = %d, want 0", got)
	}

	// Sealed HTTP mock: 0 LoadPayload calls with nil mutator (Read=false),
	// decrypts via LoadPayload when Enterprise PayloadMutator is registered.
	sealedRec := shapeHTTPMock("GET", "http://clock:80/api/ENC:t:k:dGljaw", nil)
	sealedSrc := &countingOnDiskSource{recorded: sealedRec}
	sm := sealedRec.DeepCopy()
	sm.LeavePayloadOnDisk(sealedSrc, PayloadAt{Name: "s1"})
	if got := RecordedCallOf(sm); got != (RecordedCall{Kind: HTTP}) {
		t.Fatalf("sealed nil-mutator RecordedCallOf = %+v, want unread", got)
	}
	if got := sealedSrc.loads.Load(); got != 0 {
		t.Fatalf("sealed nil-mutator LoadPayload calls = %d, want 0", got)
	}
	sealedSrc.SetPayloadMutator(func(_ context.Context, mk *Mock) error {
		mk.Spec.HTTPReq.URL = "http://clock:80/api/tick"
		return nil
	})
	wantDecrypted := RecordedCall{Kind: HTTP, Shape: CallShape("HTTP", "GET /api/tick"), Read: true}
	if got := RecordedCallOf(sm); got != wantDecrypted {
		t.Fatalf("sealed with mutator RecordedCallOf = %+v, want %+v", got, wantDecrypted)
	}
	if got := sealedSrc.loads.Load(); got != 1 {
		t.Fatalf("sealed with mutator LoadPayload calls = %d, want 1", got)
	}

	// Sealed MongoDB mock: 0 LoadPayload calls with nil mutator (Read=false),
	// decrypts via LoadPayload when PayloadMutator is registered.
	sealedMongoRec := mongoMock(`{ SectionSingle msg: {"delete":"ENC:t:k:c2Vzc2lvbnM","$db":"api"} }`)
	sealedMongoSrc := &countingOnDiskSource{recorded: sealedMongoRec}
	smm := sealedMongoRec.DeepCopy()
	smm.LeavePayloadOnDisk(sealedMongoSrc, PayloadAt{Name: "sm1"})
	if got := RecordedCallOf(smm); got != (RecordedCall{Kind: Mongo}) {
		t.Fatalf("sealed mongo nil-mutator RecordedCallOf = %+v, want unread", got)
	}
	if got := sealedMongoSrc.loads.Load(); got != 0 {
		t.Fatalf("sealed mongo nil-mutator LoadPayload calls = %d, want 0", got)
	}
	sealedMongoSrc.SetPayloadMutator(func(_ context.Context, mk *Mock) error {
		mk.Spec.MongoRequests[0].Message = &MongoOpMessage{Sections: []string{`{ SectionSingle msg: {"delete":"sessions","$db":"api"} }`}}
		return nil
	})
	if got := RecordedCallOf(smm); got != wantMongo {
		t.Fatalf("sealed mongo with mutator RecordedCallOf = %+v, want %+v", got, wantMongo)
	}
	if got := sealedMongoSrc.loads.Load(); got != 1 {
		t.Fatalf("sealed mongo with mutator LoadPayload calls = %d, want 1", got)
	}
}
