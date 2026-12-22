package proxy

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// mongoSectionOf returns the one OP_MSG section of a hydrated Mongo answer.
func mongoSectionOf(t *testing.T, m *models.Mock) string {
	t.Helper()
	if len(m.Spec.MongoResponses) != 1 {
		t.Fatalf("mock %s: %d MongoResponses, want 1", m.Name, len(m.Spec.MongoResponses))
	}
	msg, ok := m.Spec.MongoResponses[0].Message.(*models.MongoOpMessage)
	if !ok || len(msg.Sections) != 1 {
		t.Fatalf("mock %s: hydrated answer is %T, want one OP_MSG section", m.Name, m.Spec.MongoResponses[0].Message)
	}
	return msg.Sections[0]
}

func TestASmallMongoAnswerIsKeptApartAndHydratesOnServe(t *testing.T) {
	d := newStoreWith(t, 0, mongoAnswerMock("small-mongo", 1_700_000_100, 200))
	defer func() { _ = d.Close() }()

	if got := d.SpilledResponses(); got != 1 {
		t.Fatalf("SpilledResponses = %d, want 1 for a small Mongo answer", got)
	}
	loaded, err := d.LoadByNames([]string{"small-mongo"})
	if err != nil {
		t.Fatalf("LoadByNames: %v", err)
	}
	if len(loaded) != 1 {
		t.Fatalf("LoadByNames len = %d, want 1", len(loaded))
	}
	if !loaded[0].HasSpilledResponse() || len(loaded[0].Spec.MongoResponses) != 0 {
		t.Fatalf("expected the small Mongo mock loaded spilled, got spilled=%v responses=%d",
			loaded[0].HasSpilledResponse(), len(loaded[0].Spec.MongoResponses))
	}
	if err := loaded[0].HydrateResponse(); err != nil {
		t.Fatalf("HydrateResponse: %v", err)
	}
	if got := mongoSectionOf(t, loaded[0]); got != strings.Repeat("d", 200) {
		t.Fatalf("hydrated section = %q..., want 200 d's", got[:min(10, len(got))])
	}
}

// TestAWindowOpenDecodesNoSmallMongoAnswer is the #4967 measurement: opening
// a window (LoadByNames) over small Mongo mocks decodes their records only,
// none of their kept-apart answers.
func TestAWindowOpenDecodesNoSmallMongoAnswer(t *testing.T) {
	const n = 50
	ms := make([]*models.Mock, 0, n)
	names := make([]string, 0, n)
	for i := range n {
		name := fmt.Sprintf("small-mongo-%d", i)
		names = append(names, name)
		ms = append(ms, mongoAnswerMock(name, 1_700_000_200+int64(i), 200))
	}
	d := newStoreWith(t, residentBudgetBytes, ms...)
	defer func() { _ = d.Close() }()

	var recordBytes, answerBytes int64
	for _, name := range names {
		e := d.byName[name]
		recordBytes += int64(e.length)
		answerBytes += int64(e.respLen)
	}

	before := d.DecodedBytes()
	start := time.Now()
	loaded, err := d.LoadByNames(names)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("LoadByNames: %v", err)
	}
	if got := d.DecodedBytes() - before; got != recordBytes {
		t.Fatalf("window open decoded %d bytes, want %d (records only; answers are %d bytes kept apart)", got, recordBytes, answerBytes)
	}
	for _, m := range loaded {
		if !m.HasSpilledResponse() || len(m.Spec.MongoResponses) != 0 {
			t.Fatalf("mock %s loaded with its answer decoded (spilled=%v responses=%d)", m.Name, m.HasSpilledResponse(), len(m.Spec.MongoResponses))
		}
	}

	durations := make([]time.Duration, 0, 6)
	for range 6 {
		start = time.Now()
		if _, err := d.LoadByNames(names); err != nil {
			t.Fatalf("LoadByNames (timed): %v", err)
		}
		durations = append(durations, time.Since(start))
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	t.Logf("LoadByNames x%d small Mongo: decoded=%d B (answers kept apart=%d B), first=%s median-of-6=%s",
		n, recordBytes, answerBytes, elapsed, durations[len(durations)/2])
}

func TestAMongoAnswerUnderResponseSpillMinBytesIsReadOnceForAllItsCopies(t *testing.T) {
	d := newStoreWith(t, 0, mongoAnswerMock("small-mongo", 1_700_000_300, 200))
	defer func() { _ = d.Close() }()

	loaded, err := d.LoadByNames([]string{"small-mongo"})
	if err != nil {
		t.Fatalf("LoadByNames: %v", err)
	}
	m := loaded[0]

	before := d.DecodedBytes()
	cp := m.ShallowCopy()
	if err := cp.HydrateResponse(); err != nil {
		t.Fatalf("HydrateResponse (shallow copy): %v", err)
	}
	once := d.DecodedBytes() - before
	if once <= 0 {
		t.Fatalf("first hydrate decoded %d bytes, want > 0", once)
	}
	if got := mongoSectionOf(t, cp); got != strings.Repeat("d", 200) {
		t.Fatal("shallow copy hydrated the wrong answer")
	}

	for _, tc := range []struct {
		name string
		cp   *models.Mock
	}{
		{"second shallow copy", m.ShallowCopy()},
		{"deep copy", m.DeepCopy()},
	} {
		if err := tc.cp.HydrateResponse(); err != nil {
			t.Fatalf("HydrateResponse (%s): %v", tc.name, err)
		}
		if got := d.DecodedBytes() - before; got != once {
			t.Fatalf("%s re-decoded the answer: decoded=%d B, want %d (read once)", tc.name, got, once)
		}
	}

	// Concurrent copies race on the one held answer; -race proves the lock,
	// and the decode count proves they shared it.
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := range 16 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var cp *models.Mock
			if i%2 == 0 {
				cp = m.ShallowCopy()
			} else {
				cp = m.DeepCopy()
			}
			if err := cp.HydrateResponse(); err != nil {
				errs <- err
				return
			}
			if got := mongoSectionOf(t, cp); got != strings.Repeat("d", 200) {
				errs <- fmt.Errorf("goroutine %d hydrated the wrong answer", i)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got := d.DecodedBytes() - before; got != once {
		t.Fatalf("concurrent hydrates decoded %d B total, want %d (read once)", got, once)
	}
}

func TestAMongoAnswerIsHeldOnlyUnderResponseSpillMinBytes(t *testing.T) {
	d := newStoreWith(t, 0, mongoAnswerMock("big-mongo", 1_700_000_400, responseSpillMinBytes+1024))
	defer func() { _ = d.Close() }()

	loaded, err := d.LoadByNames([]string{"big-mongo"})
	if err != nil {
		t.Fatalf("LoadByNames: %v", err)
	}
	m := loaded[0]
	if !m.HasSpilledResponse() {
		t.Fatal("big Mongo mock loaded inline, want spilled")
	}

	before := d.DecodedBytes()
	cp1 := m.ShallowCopy()
	if err := cp1.HydrateResponse(); err != nil {
		t.Fatalf("HydrateResponse (first copy): %v", err)
	}
	once := d.DecodedBytes() - before
	cp2 := m.ShallowCopy()
	if err := cp2.HydrateResponse(); err != nil {
		t.Fatalf("HydrateResponse (second copy): %v", err)
	}
	if got := d.DecodedBytes() - before; got != 2*once {
		t.Fatalf("two serves decoded %d B, want %d (2x %d): answers at/over the spill minimum must not be held", got, 2*once, once)
	}
}

func TestHeldAnswerSliceIsolationBetweenCallers(t *testing.T) {
	d := newStoreWith(t, 0, mongoAnswerMock("small-mongo", 1_700_000_500, 200))
	defer func() { _ = d.Close() }()

	loaded, err := d.LoadByNames([]string{"small-mongo"})
	if err != nil {
		t.Fatalf("LoadByNames: %v", err)
	}
	m := loaded[0]

	cp1 := m.ShallowCopy()
	if err := cp1.HydrateResponse(); err != nil {
		t.Fatalf("HydrateResponse (first copy): %v", err)
	}
	// Mutating one caller's slice element must not reach the next caller.
	cp1.Spec.MongoResponses[0].Header = nil
	cp1.Spec.MongoResponses = cp1.Spec.MongoResponses[:0]

	cp2 := m.ShallowCopy()
	if err := cp2.HydrateResponse(); err != nil {
		t.Fatalf("HydrateResponse (second copy): %v", err)
	}
	if cp2.Spec.MongoResponses[0].Header == nil {
		t.Fatal("second caller saw the first caller's slice mutation")
	}
	if got := mongoSectionOf(t, cp2); got != strings.Repeat("d", 200) {
		t.Fatal("second caller hydrated the wrong answer")
	}
}

func TestAFailedReadOfAnAnswerIsNotHeld(t *testing.T) {
	d := newStoreWith(t, 0, mongoAnswerMock("small-mongo", 1_700_000_600, 200))
	defer func() { _ = d.Close() }()

	e := d.byName["small-mongo"]
	h := &heldAnswer{d: d, off: e.respOff, n: e.respLen + 1<<20}
	if _, _, err := h.load(); err == nil {
		t.Fatal("load at a bogus length succeeded, want an error")
	}
	if h.held {
		t.Fatal("failed load was held; the next call must retry, not serve the failure")
	}

	h.n = e.respLen
	httpResp, mongoResp, err := h.load()
	if err != nil {
		t.Fatalf("retry after failure: %v", err)
	}
	if httpResp != nil || len(mongoResp) != 1 {
		t.Fatalf("retry load = (%v, %d responses), want (nil, 1)", httpResp, len(mongoResp))
	}
	if !h.held {
		t.Fatal("successful retry did not hold the answer")
	}
}

func TestUnfilteredSmallMongoSessionMockSpillsButReadThroughDoesNot(t *testing.T) {
	sess := mongoAnswerMock("sess-mongo", 1_700_000_700, 200)
	sess.TestModeInfo.Lifetime = models.LifetimeSession
	sess.TestModeInfo.LifetimeDerived = true

	rtSection := fmt.Sprintf(`{ SectionSingle msg: {"cursor":{"firstBatch":[{"_id":"doc-1","payload":%q}],"id":{"$numberLong":"0"},"ns":"appdb.app_config"},"ok":{"$numberDouble":"1.0"}} }`, strings.Repeat("r", 200))
	rt := &models.Mock{
		Version: "api.keploy.io/v1beta2",
		Kind:    models.Mongo,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":     "mocks",
				"destAddr": "mongo:27017",
			},
			MongoRequests: []models.MongoRequest{{
				Header: &models.MongoHeader{Opcode: 2013},
				Message: &models.MongoOpMessage{
					Sections: []string{`{ SectionSingle msg: {"find":"app_config","filter":{"cfgId":"cfg-rt-small"},"$db":"appdb"} }`},
				},
			}},
			MongoResponses: []models.MongoResponse{{
				Header: &models.MongoHeader{Opcode: 2013},
				Message: &models.MongoOpMessage{
					Sections: []string{rtSection},
				},
			}},
			ReqTimestampMock: time.Unix(1_700_000_701, 0).UTC(),
			ResTimestampMock: time.Unix(1_700_000_701, 0).UTC().Add(time.Millisecond),
		},
	}
	if !models.MarkReadThrough(rt) {
		t.Fatal("rt failed MarkReadThrough")
	}
	key, ok := models.ReadThroughKey(rt)
	if !ok {
		t.Fatal("rt failed ReadThroughKey")
	}
	rt.Name = models.ReadThroughMockName(key)

	d := newStoreWith(t, 0, sess, rt)
	defer func() { _ = d.Close() }()

	if got := d.SpilledResponses(); got != 1 {
		t.Fatalf("SpilledResponses = %d, want 1 (session Mongo only; read-through stays inline)", got)
	}
	all, err := d.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("LoadAll len = %d, want 2", len(all))
	}
	for _, m := range all {
		switch m.Name {
		case sess.Name:
			if !m.HasSpilledResponse() || len(m.Spec.MongoResponses) != 0 {
				t.Fatalf("session Mongo loaded inline (spilled=%v responses=%d), want spilled", m.HasSpilledResponse(), len(m.Spec.MongoResponses))
			}
			if err := m.HydrateResponse(); err != nil {
				t.Fatalf("HydrateResponse(session): %v", err)
			}
			if got := mongoSectionOf(t, m); got != strings.Repeat("d", 200) {
				t.Fatal("session Mongo hydrated the wrong answer")
			}
		case rt.Name:
			if m.HasSpilledResponse() {
				t.Fatalf("read-through Mongo spilled; want inline (ReadThroughKey fails closed on spilled)")
			}
			if got := mongoSectionOf(t, m); got != rtSection {
				t.Fatal("read-through Mongo lost its inline answer")
			}
		default:
			t.Fatalf("unexpected mock %q", m.Name)
		}
	}
}

// BenchmarkLoadByNamesSmallMongoAnswers measures opening a window over small
// Mongo mocks: before the fix every answer was gob-decoded inline here.
func BenchmarkLoadByNamesSmallMongoAnswers(b *testing.B) {
	const n = 50
	d, err := newDiskMocks(zap.NewNop(), residentBudgetBytes)
	if err != nil {
		b.Fatalf("newDiskMocks: %v", err)
	}
	defer func() { _ = d.Close() }()
	names := make([]string, 0, n)
	for i := range n {
		name := fmt.Sprintf("bench-mongo-%d", i)
		names = append(names, name)
		if err := d.Add(mongoAnswerMock(name, 1_700_000_800+int64(i), 200)); err != nil {
			b.Fatalf("Add(%s): %v", name, err)
		}
	}
	d.Finalize()

	b.ResetTimer()
	for range b.N {
		loaded, err := d.LoadByNames(names)
		if err != nil {
			b.Fatalf("LoadByNames: %v", err)
		}
		if len(loaded) != n {
			b.Fatalf("LoadByNames len = %d, want %d", len(loaded), n)
		}
	}
}
