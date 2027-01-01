package proxy

import (
	"bytes"
	"encoding/gob"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

// TestAKeptDecoderRefusesWhatItDoesNotReadWhole: a record a kept decoder
// reads only part of fails the read, and the decoder is not kept.
func TestAKeptDecoderRefusesWhatItDoesNotReadWhole(t *testing.T) {
	d := newStoreWith(t, residentBudgetBytes, perTestMockAt("a", 1))
	defer func() { _ = d.Close() }()
	e := d.byName["a"]
	rec, err := d.bytesAt(e.off, e.length)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeRecord[models.Mock](d, e.off, rec); err != nil {
		t.Fatalf("precondition: %v", err)
	}
	built := d.DecodersBuilt()
	padded := append(append([]byte(nil), rec...), rec...)
	if _, err := decodeRecord[models.Mock](d, e.off, padded); !errors.Is(err, errGobRecord) {
		t.Fatalf("a record followed by more bytes read with %v, want errGobRecord", err)
	}
	if _, err := decodeRecord[models.Mock](d, e.off, rec); err != nil {
		t.Fatal(err)
	}
	if got := d.DecodersBuilt(); got != built+1 {
		t.Fatalf("after a refused read, %d decoders built, want the refused one dropped and one more (%d)", got, built+1)
	}
}

// TestAStoreKeepsAtMostMaxKeptDecodersIdle: a burst of readers builds a
// decoder each, and the store keeps no more than maxKeptDecoders of them.
func TestAStoreKeepsAtMostMaxKeptDecodersIdle(t *testing.T) {
	d := newStoreWith(t, residentBudgetBytes)
	defer func() { _ = d.Close() }()
	var ks []*keptDecoder
	for i := 0; i < maxKeptDecoders+8; i++ {
		ks = append(ks, d.records.get())
	}
	for _, k := range ks {
		d.records.put(k)
	}
	if got := len(d.records.free); got != maxKeptDecoders {
		t.Fatalf("%d idle decoders kept, want %d", got, maxKeptDecoders)
	}
}

// TestAStreamThatLostALessonGoesOnInStreamsOfTheirOwn: a lesson the store
// fails to keep leaves the encoder having sent definitions no lesson holds,
// so every record after it is a gob stream of its own, which a new decoder
// reads alone.
func TestAStreamThatLostALessonGoesOnInStreamsOfTheirOwn(t *testing.T) {
	g := newGobRecords()
	failing := func([]byte) (int64, int, error) { return 0, 0, errors.New("disk full") }
	if _, err := g.encodeLocked(perTestMockAt("first", 1), false, 0, failing); err == nil {
		t.Fatal("a lesson the store failed to keep was not an error")
	}
	var kept [][]byte
	keeping := func(b []byte) (int64, int, error) { kept = append(kept, b); return int64(len(kept)), len(b), nil }
	b, err := g.encodeLocked(perTestMockAt("second", 2), false, 0, keeping)
	if err != nil {
		t.Fatal(err)
	}
	if g.freshFrom != 0 {
		t.Fatalf("records from %d are streams of their own, want from 0", g.freshFrom)
	}
	var m models.Mock
	if err := gob.NewDecoder(bytes.NewReader(b)).Decode(&m); err != nil || m.Name != "second" {
		t.Fatalf("the record after the lost lesson does not read alone: %v (%q)", err, m.Name)
	}
}

// mysqlExecMock is a per-test MySQL COM_STMT_EXECUTE mock whose one
// parameter holds v: an interface value (Parameter.Value) inside an
// interface value (PacketBundle.Message).
func mysqlExecMock(name string, sec int64, v any) *models.Mock {
	m := perTestMockAt(name, sec)
	m.Kind = models.MySQL
	m.Spec.MySQLRequests = []mysql.Request{{PacketBundle: mysql.PacketBundle{
		Header:  &mysql.PacketInfo{Type: "COM_STMT_EXECUTE"},
		Message: &mysql.StmtExecutePacket{StatementID: 1, ParameterCount: 1, Parameters: []mysql.Parameter{{Type: 245, Value: v}}},
	}}}
	return m
}

// nestedMocks are three mocks whose second is the first to hold a
// map[string]interface{} in an interface value inside an interface value.
// gob writes that map's definition inside the outer value's message, so the
// second mock's record, one gob message, still carries a definition, and
// the third mock's record reads only with it.
func nestedMocks() []*models.Mock {
	return []*models.Mock{
		mysqlExecMock("a-int", 1, int64(7)),
		mysqlExecMock("b-json", 2, map[string]interface{}{"k": "v"}),
		mysqlExecMock("c-json", 3, map[string]interface{}{"k": "w"}),
	}
}

// TestADefinitionInsideAnInterfaceValueIsALesson: a mock whose only new type
// sits in an interface value inside an interface value teaches that type in
// a lesson, so a reader that skips it (a window that starts after it, a
// re-run of one failing test) reads a later mock of that type, as main did,
// where every record was a stream of its own.
func TestADefinitionInsideAnInterfaceValueIsALesson(t *testing.T) {
	ms := nestedMocks()
	for _, budget := range []int64{0, residentBudgetBytes} {
		d := newStoreWith(t, budget, ms...)
		if got, want := servedRead(t, d, "c-json"), freshAsStored(t, d, ms[2]); !reflect.DeepEqual(got, want) {
			t.Fatalf("budget %d: c-json served\n%+v\nwant\n%+v", budget, got.Spec, want.Spec)
		}
		_ = d.Close()
	}
}

// TestNestedInterfaceMocksReadInEveryOrder: a new store, read in each of
// the six orders, serves every mock as a new decoder reads it alone.
func TestNestedInterfaceMocksReadInEveryOrder(t *testing.T) {
	ms := nestedMocks()
	orders := [][3]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}
	for _, budget := range []int64{0, residentBudgetBytes} {
		for _, o := range orders {
			d := newStoreWith(t, budget, ms...)
			sameAsFresh(t, d, []*models.Mock{ms[o[0]], ms[o[1]], ms[o[2]]}, fmt.Sprintf("budget %d, order %v", budget, o))
			_ = d.Close()
		}
	}
}

// TestASecondDecoderReadsANestedInterfaceMock: while one reader holds the
// kept decoder that read the second mock, another reader builds a decoder
// of its own and reads the third.
func TestASecondDecoderReadsANestedInterfaceMock(t *testing.T) {
	ms := nestedMocks()
	for _, budget := range []int64{0, residentBudgetBytes} {
		d := newStoreWith(t, budget, ms...)
		servedRead(t, d, "b-json")
		held := d.records.get()
		if d.DecodersBuilt() != 1 {
			t.Fatalf("precondition: %d decoders built before the second reader, want 1", d.DecodersBuilt())
		}
		if got, want := servedRead(t, d, "c-json"), freshAsStored(t, d, ms[2]); !reflect.DeepEqual(got, want) {
			t.Fatalf("budget %d: c-json served by a second decoder\n%+v\nwant\n%+v", budget, got.Spec, want.Spec)
		}
		if d.DecodersBuilt() != 2 {
			t.Fatalf("precondition: %d decoders built, want the held one and the second reader's", d.DecodersBuilt())
		}
		d.records.put(held)
		_ = d.Close()
	}
}

// encodedSequence is what the store encodes in a set: mocks whose first and
// nested interface values teach definitions (lessons), answers kept apart,
// one 16 MiB record, and small ones after it.
func encodedSequence() []any {
	base := time.Unix(1_700_000_000, 0).UTC()
	var vs []any
	for _, m := range nestedMocks() {
		vs = append(vs, m)
	}
	vs = append(vs,
		&spilledResponse{HTTP: &models.HTTPResp{StatusCode: 200, Body: strings.Repeat("r", 3*responseSpillMinBytes)}},
		bigMockAt("big", base, 16<<20),
		&spilledResponse{Mongo: mongoAnswerMock("mongo", 2, 2*responseSpillMinBytes).Spec.MongoResponses},
		perTestMockAt("small-after-big", 3),
		mysqlExecMock("d-json", 4, map[string]interface{}{"k": 1.5}),
	)
	return vs
}

// TestAStoreWritesEachRecordAsOneEncoderIntoOneBufferDid: every record and
// lesson the store keeps is byte for byte what one gob.Encoder writing into
// one reused buffer, copied out after each encode, wrote for the same values
// encoded as many times: what the store kept before it wrote each record into
// a slice of its own.
func TestAStoreWritesEachRecordAsOneEncoderIntoOneBufferDid(t *testing.T) {
	g := newGobRecords()
	var refBuf bytes.Buffer
	ref := gob.NewEncoder(&refBuf)
	var lessons [][]byte
	store := func(b []byte) (int64, int, error) {
		lessons = append(lessons, b)
		return int64(len(lessons)), len(b), nil
	}
	for i, v := range encodedSequence() {
		encodes, kept := g.encodes.Load(), len(lessons)
		rec, err := g.encodeLocked(v, false, 0, store)
		if err != nil {
			t.Fatalf("value %d: %v", i, err)
		}
		var want [][]byte
		for range g.encodes.Load() - encodes {
			refBuf.Reset()
			if err := ref.Encode(v); err != nil {
				t.Fatal(err)
			}
			want = append(want, bytes.Clone(refBuf.Bytes()))
		}
		if len(want) == 0 || !bytes.Equal(rec, want[len(want)-1]) {
			t.Fatalf("value %d: record of %d bytes differs from the one encoder's last write (%d encodes)", i, len(rec), len(want))
		}
		if len(lessons) > kept && !bytes.Equal(lessons[kept], want[0]) {
			t.Fatalf("value %d: lesson of %d bytes differs from the one encoder's first write", i, len(lessons[kept]))
		}
	}
	if len(lessons) < 2 {
		t.Fatalf("precondition: %d lessons kept, want the first mock's and a nested interface's", len(lessons))
	}
}

// TestARecordIsKeptInASliceOfItsOwnSize: after a 16 MiB record and a small
// one, the store holds no encode buffer of the big one's size: the small
// record's slice is its own size, and nothing is left behind.
func TestARecordIsKeptInASliceOfItsOwnSize(t *testing.T) {
	g := newGobRecords()
	store := func(b []byte) (int64, int, error) { return 0, len(b), nil }
	big, err := g.encodeLocked(bigMockAt("big", time.Unix(1, 0), 16<<20), false, 0, store)
	if err != nil || len(big) < 16<<20 {
		t.Fatalf("precondition: big record of %d bytes, %v", len(big), err)
	}
	small, err := g.encodeLocked(perTestMockAt("small", 2), false, 0, store)
	if err != nil {
		t.Fatal(err)
	}
	if cap(small) > 2*len(small) {
		t.Fatalf("a %d-byte record is kept in %d bytes, want its own size", len(small), cap(small))
	}
}

// TestReleaseKeepsWhereALostLessonStartedStreamsOfTheirOwn: after an encode
// lost a lesson, the records from its offset are streams of their own; a
// later release (Finalize) must not move that start, or records written
// between the two would be read with a decoder that never saw their types.
func TestReleaseKeepsWhereALostLessonStartedStreamsOfTheirOwn(t *testing.T) {
	g := newGobRecords()
	failing := func([]byte) (int64, int, error) { return 0, 0, errors.New("disk full") }
	if _, err := g.encodeLocked(perTestMockAt("first", 1), false, 5, failing); err == nil {
		t.Fatal("a lesson the store failed to keep was not an error")
	}
	if g.freshFrom != 5 || g.enc != nil {
		t.Fatalf("after the lost lesson: freshFrom=%d enc=%v, want 5 and no encoder", g.freshFrom, g.enc != nil)
	}
	g.release(100)
	if g.freshFrom != 5 {
		t.Fatalf("release moved the start of streams of their own to %d, want 5", g.freshFrom)
	}
}
