package integrations

import (
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

type stubOutsideWriteDB struct {
	MockMemDb
	outside        bool
	outsideDecided bool
	exact          bool
	seqTest        string
	optedOut       bool
	suppressed     bool
	epoch          atomic.Uint64
	place          atomic.Pointer[models.RunPlace]

	mu       sync.Mutex
	used     map[string]bool
	kept     map[any]any
	restaged map[any]func()
}

func newStubOutsideWriteDB(sched *models.WindowSchedule, reached int, outside, exact bool) *stubOutsideWriteDB {
	db := &stubOutsideWriteDB{
		outside:        outside,
		outsideDecided: true,
		exact:          exact,
		used:           map[string]bool{},
		kept:           map[any]any{},
		restaged:       map[any]func(){},
	}
	db.epoch.Store(1)
	p := models.RunPlace{Windows: sched, Reached: reached}
	db.place.Store(&p)
	return db
}

func (s *stubOutsideWriteDB) OutsideTestView() (bool, bool) { return s.outside, s.outsideDecided }
func (s *stubOutsideWriteDB) SequenceView() (SequenceView, bool) {
	return SequenceView{Test: s.seqTest}, s.exact
}
func (s *stubOutsideWriteDB) StrictMockWindowOptedOut() bool { return s.optedOut }
func (s *stubOutsideWriteDB) ExactMatchingSuppressed() bool  { return s.suppressed }
func (s *stubOutsideWriteDB) StagingEpoch() uint64           { return s.epoch.Load() }
func (s *stubOutsideWriteDB) IsRecordingUsed(mk *models.Mock) bool {
	if mk == nil || mk.Name == "" {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used[mk.Name]
}
func (s *stubOutsideWriteDB) markUsed(name string) {
	s.mu.Lock()
	s.used[name] = true
	s.mu.Unlock()
}
func (s *stubOutsideWriteDB) Keep(slot any, mk func() any) (any, bool) {
	s.mu.Lock()
	if v, ok := s.kept[slot]; ok {
		s.mu.Unlock()
		return v, true
	}
	s.mu.Unlock()
	v := mk()
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.kept[slot]; ok {
		return cur, true
	}
	s.kept[slot] = v
	return v, true
}
func (s *stubOutsideWriteDB) WhenRestaged(slot any, fn func()) {
	s.mu.Lock()
	s.restaged[slot] = fn
	s.mu.Unlock()
}
func (s *stubOutsideWriteDB) fireRestage(newEpoch uint64) {
	s.epoch.Store(newEpoch)
	s.mu.Lock()
	cbs := make([]func(), 0, len(s.restaged))
	for k, fn := range s.restaged {
		cbs = append(cbs, fn)
		delete(s.restaged, k)
	}
	s.mu.Unlock()
	for _, fn := range cbs {
		fn()
	}
}
func (s *stubOutsideWriteDB) RunPlace() models.RunPlace {
	if p := s.place.Load(); p != nil {
		return *p
	}
	return models.RunPlace{}
}
func (s *stubOutsideWriteDB) RunPlaceChanged() <-chan struct{} { return nil }
func (s *stubOutsideWriteDB) IdleUntilRunPlaceChanges(<-chan struct{}, func() func()) (func(), bool) {
	return func() {}, false
}
func (s *stubOutsideWriteDB) OpenTestRecordings() []*models.Mock { return nil }
func (s *stubOutsideWriteDB) ClaimHold(string) bool              { return false }

type baseWrapPauseDB struct {
	MockMemDb
	base MockMemDb
}

func (w *baseWrapPauseDB) BaseMockDb() MockMemDb { return w.base }
func (w *baseWrapPauseDB) OutsideTestView() (bool, bool) {
	if v, ok := w.base.(OutsideTestViewer); ok {
		return v.OutsideTestView()
	}
	return false, false
}
func (w *baseWrapPauseDB) SequenceView() (SequenceView, bool) {
	return SequenceViewOf(w.base)
}

type cyclicPauseDB struct {
	MockMemDb
	next *cyclicPauseDB
}

func (c *cyclicPauseDB) BaseMockDb() MockMemDb         { return c.next }
func (c *cyclicPauseDB) OutsideTestView() (bool, bool) { return true, true }

func makeHTTPMock(name string, at time.Time, status int, headers map[string]string, body string) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    name,
		Spec: models.MockSpec{
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
			HTTPResp: &models.HTTPResp{
				StatusCode: status,
				Header:     headers,
				Body:       body,
			},
		},
	}
}

func makeGenericMock(name string, at time.Time, resp string) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.REDIS,
		Name:    name,
		Spec: models.MockSpec{
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
			GenericResponses: []models.Payload{
				{Message: []models.OutputBinary{{Type: "utf-8", Data: resp}}},
			},
		},
	}
}

func TestIsOutsideWriteDiffChanged_AllClasses(t *testing.T) {
	cases := []struct {
		name         string
		diff         OutsideWriteDiff
		wantNoData   bool
		wantWithData bool
	}{
		{
			name:         "VerdictDifferent",
			diff:         OutsideWriteDiff{Verdict: dynamicval.VerdictDifferent},
			wantNoData:   true,
			wantWithData: true,
		},
		{
			name:         "VerdictUnclear",
			diff:         OutsideWriteDiff{Verdict: dynamicval.VerdictUnclear},
			wantNoData:   true,
			wantWithData: true,
		},
		{
			name:         "AppMintedUUID",
			diff:         OutsideWriteDiff{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindUUID},
			wantNoData:   true,
			wantWithData: true,
		},
		{
			name:         "AppMintedTimestamp_MovedTime",
			diff:         OutsideWriteDiff{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp},
			wantNoData:   false, // heartbeat with ts -> NOT changed
			wantWithData: true,  // time-only write whose answers carry data -> CHANGED
		},
		{
			name:         "MarkedOrMasked",
			diff:         OutsideWriteDiff{Verdict: dynamicval.VerdictDifferent, MarkedOrMasked: true},
			wantNoData:   false,
			wantWithData: true,
		},
		{
			name:         "ListOrderOnly",
			diff:         OutsideWriteDiff{Verdict: dynamicval.VerdictUnclear, ListOrderOnly: true},
			wantNoData:   false,
			wantWithData: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsOutsideWriteDiffChanged(tc.diff, false); got != tc.wantNoData {
				t.Fatalf("answerHasData=false: got %v, want %v", got, tc.wantNoData)
			}
			if got := IsOutsideWriteDiffChanged(tc.diff, true); got != tc.wantWithData {
				t.Fatalf("answerHasData=true: got %v, want %v", got, tc.wantWithData)
			}
		})
	}

	// All non-timestamp app-minted kinds count as changed in both modes.
	nonTSKinds := []dynamicval.Kind{
		dynamicval.KindNone,
		dynamicval.KindID,
		dynamicval.KindUUID,
		dynamicval.KindULID,
		dynamicval.KindObjectID,
		dynamicval.KindKSUID,
		dynamicval.KindHexID,
		dynamicval.KindPrefixedID,
		dynamicval.KindOpaqueToken,
		dynamicval.KindBase64Token,
		dynamicval.KindJWT,
		dynamicval.KindSnowflake,
		dynamicval.KindCorrelationHeader,
		dynamicval.KindCredentialHeader,
		dynamicval.KindMeasured,
	}
	for _, k := range nonTSKinds {
		d := OutsideWriteDiff{Verdict: dynamicval.VerdictAppMinted, Kind: k}
		if !IsOutsideWriteDiffChanged(d, true) || !IsOutsideWriteDiffChanged(d, false) {
			t.Fatalf("app-minted kind %v must count as changed", k)
		}
	}
}

func TestCurrentPauseIndexAndWindow_AllPhases(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	t0s, t0e := base.Add(10*time.Second), base.Add(15*time.Second)
	t1s, t1e := base.Add(25*time.Second), base.Add(30*time.Second)
	t2s, t2e := base.Add(40*time.Second), base.Add(45*time.Second)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-0", Start: t0s, End: t0e},
		{TestCase: "test-1", Start: t1s, End: t1e},
		{TestCase: "test-2", Start: t2s, End: t2e},
	})

	if _, _, ok := CurrentPauseIndex(nil); ok {
		t.Fatal("nil db must return ok=false")
	}
	c1, c2 := &cyclicPauseDB{}, &cyclicPauseDB{}
	c1.next, c2.next = c2, c1
	if _, _, ok := CurrentPauseIndex(c1); ok {
		t.Fatal("cyclic BaseMockDb must terminate and return ok=false")
	}

	checks := []struct {
		label   string
		reached int
		setEnd  bool
		outside bool
		exact   bool
		wantIdx int
		wantS   time.Time
		wantE   time.Time
	}{
		{"startup", 0, false, true, true, 0, time.Time{}, t0s},
		{"test0_open_uses_pause_before_it", models.RunOpen(0), false, false, true, 0, time.Time{}, t0s},
		{"test0_presend", models.RunOpen(0), false, true, true, 0, time.Time{}, t0s},
		{"pause1_after_test0", models.RunEnd(0), false, true, true, 1, t0e, t1s},
		{"test1_open_uses_pause1", models.RunOpen(1), false, false, true, 1, t0e, t1s},
		{"non_exact_closed_test1_before_endruntest", models.RunOpen(1), false, true, false, 2, t1e, t2s},
		{"pause2_after_test1", models.RunEnd(1), false, true, true, 2, t1e, t2s},
		{"post_last_after_test2", models.RunEnd(2), false, true, true, 3, t2e, time.Time{}},
		{"set_end_overrides_to_last", models.RunEnd(0), true, true, true, 3, t2e, time.Time{}},
	}
	for _, tc := range checks {
		t.Run(tc.label, func(t *testing.T) {
			db := newStubOutsideWriteDB(sched, tc.reached, tc.outside, tc.exact)
			p := models.RunPlace{Windows: sched, Reached: tc.reached, SetEnd: tc.setEnd}
			db.place.Store(&p)
			wrapped := &baseWrapPauseDB{base: db}
			idx, gotW, ok := CurrentPauseIndex(wrapped)
			if !ok || idx != tc.wantIdx || gotW != sched {
				t.Fatalf("CurrentPauseIndex got (%d, %v), want (%d, true)", idx, ok, tc.wantIdx)
			}
			s, e, ok := CurrentPauseWindow(wrapped)
			if !ok || !s.Equal(tc.wantS) || !e.Equal(tc.wantE) {
				t.Fatalf("CurrentPauseWindow got (%v, %v, %v), want (%v, %v, true)", s, e, ok, tc.wantS, tc.wantE)
			}
		})
	}
}

func TestAnswersEqualApartFromTimes_AllFormats(t *testing.T) {
	tA := time.Date(2026, 12, 27, 10, 0, 18, 0, time.UTC)
	tB := time.Date(2026, 12, 27, 10, 0, 32, 0, time.UTC)

	// 1. Equal JSON (heartbeat).
	if !AnswersEqualApartFromTimes([]byte(`{"next_in":30}`), tA, []byte(`{"next_in":30}`), tB) {
		t.Fatal("identical JSON must be equal")
	}
	// 2. JSON differing only in RFC3339 timestamp + key order.
	if !AnswersEqualApartFromTimes(
		[]byte(`{"next_in":30,"ts":"2026-12-27T10:00:18Z"}`), tA,
		[]byte(`{"ts":"2026-12-27T10:00:32Z","next_in":30}`), tB,
	) {
		t.Fatal("JSON differing only in RFC3339 timestamp must be equal apart from times")
	}
	// 3. JSON differing only in Unix epoch seconds.
	if !AnswersEqualApartFromTimes(
		[]byte(fmt.Sprintf(`{"ok":true,"ts":%d}`, tA.Unix())), tA,
		[]byte(fmt.Sprintf(`{"ok":true,"ts":%d}`, tB.Unix())), tB,
	) {
		t.Fatal("JSON differing only in epoch seconds must be equal apart from times")
	}
	// 4. JSON differing in data ID alongside timestamp -> MUST report carries data (false).
	if AnswersEqualApartFromTimes(
		[]byte(`{"id":101,"ts":"2026-12-27T10:00:18Z"}`), tA,
		[]byte(`{"id":102,"ts":"2026-12-27T10:00:32Z"}`), tB,
	) {
		t.Fatal("JSON differing in numeric id must NOT be equal apart from times")
	}
	// 5. JSON differing in UUID -> MUST report carries data (false).
	if AnswersEqualApartFromTimes(
		[]byte(`{"id":"550e8400-e29b-41d4-a716-446655440000"}`), tA,
		[]byte(`{"id":"550e8400-e29b-41d4-a716-446655440001"}`), tB,
	) {
		t.Fatal("JSON differing in UUID must NOT be equal apart from times")
	}
	// 6. Business birth dates far from recordedAt -> MUST report carries data (false).
	if AnswersEqualApartFromTimes(
		[]byte(`{"dob":"1990-05-01"}`), tA,
		[]byte(`{"dob":"1992-08-15"}`), tB,
	) {
		t.Fatal("historical business dates must NOT be ignored as wall-clock timestamps")
	}
	// 7. HTTP Date header moving with identical body -> equal apart from times.
	mA := makeHTTPMock("a", tA, 200, map[string]string{
		"Date":           tA.Format(time.RFC1123),
		"Content-Length": "14",
	}, `{"next_in":30}`)
	mB := makeHTTPMock("b", tB, 200, map[string]string{
		"Date":           tB.Format(time.RFC1123),
		"Content-Length": "14",
	}, `{"next_in":30}`)
	if !mocksAnswerEqualApartFromTimes(mA, mB) {
		t.Fatal("HTTP responses differing only in Date header must be equal apart from times")
	}
	// 8. HTTP Location header differing -> carries data.
	mC := makeHTTPMock("c", tA, 201, map[string]string{"Location": "/items/1"}, ``)
	mD := makeHTTPMock("d", tB, 201, map[string]string{"Location": "/items/2"}, ``)
	if mocksAnswerEqualApartFromTimes(mC, mD) {
		t.Fatal("HTTP responses with different Location headers must carry data")
	}
	// 9. HTTP BodySkipped (>1 MiB unread) -> fail-safe carries data.
	mSkipA := makeHTTPMock("sa", tA, 200, nil, "")
	mSkipA.Spec.HTTPResp.BodySkipped = true
	mSkipB := makeHTTPMock("sb", tB, 200, nil, "")
	mSkipB.Spec.HTTPResp.BodySkipped = true
	if mocksAnswerEqualApartFromTimes(mSkipA, mSkipB) {
		t.Fatal("BodySkipped HTTP responses must not be treated as no-data")
	}

	// 10. Real time.Time, []byte, numbers, and Postgres
	// timestamptz with +00 offset (both raw []byte and base64-encoded in JSON).
	if !ValuesEqualApartFromTimes(tA, tA, tB, tB) {
		t.Fatal("real time.Time values matching recordedAt/now must be equal apart from times")
	}
	oldA := time.Date(1990, 5, 1, 0, 0, 0, 0, time.UTC)
	oldB := time.Date(1992, 8, 15, 0, 0, 0, 0, time.UTC)
	if ValuesEqualApartFromTimes(oldA, tA, oldB, tB) {
		t.Fatal("historical time.Time values far from recordedAt must carry data")
	}
	pgBytesA := []byte("2026-12-27 10:00:18.123456+00")
	pgBytesB := []byte("2026-12-27 10:00:32.654321+00")
	if !ValuesEqualApartFromTimes(pgBytesA, tA, pgBytesB, tB) {
		t.Fatal("[]byte Postgres timestamptz +00 values must be equal apart from times")
	}
	if ValuesEqualApartFromTimes([]byte("101"), tA, []byte("102"), tB) {
		t.Fatal("[]byte non-timestamp IDs must carry data")
	}
	// Real PostgresV3 RETURNING rows with distinct InvocationID (request-side,
	// ignored), real time.Time, and []byte timestamptz +00 offset -> equal
	// apart from times (heartbeat); adding a differing RETURNING id -> data!
	makePGMock := func(name, invID string, at time.Time, row models.PostgresV3Cells, cols []models.PostgresV3ColumnDescriptor) *models.Mock {
		return &models.Mock{
			Kind: models.PostgresV3,
			Name: name,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				PostgresV3: &models.PostgresV3Spec{
					Type: "query",
					Query: &models.PostgresV3QuerySpec{
						InvocationID: invID,
						Response: &models.PostgresV3Response{
							RowDescription:  cols,
							Rows:            []models.PostgresV3Cells{row},
							CommandComplete: "INSERT 0 1",
						},
					},
				},
			},
		}
	}
	hbCols := []models.PostgresV3ColumnDescriptor{
		{Name: "updated_at", TypeOID: 1184},
		{Name: "raw_ts", TypeOID: 1184},
		{Name: "epoch_ms", TypeOID: 20},
	}
	pgMockA := makePGMock("pg-hb-1", "0:1", tA, models.PostgresV3Cells{
		{Value: tA},
		{Value: pgBytesA},
		{Value: tA.UnixMilli()},
	}, hbCols)
	pgMockB := makePGMock("pg-hb-2", "0:2", tB, models.PostgresV3Cells{
		{Value: tB},
		{Value: pgBytesB},
		{Value: tB.UnixMilli()},
	}, hbCols)
	if !mocksAnswerEqualApartFromTimes(pgMockA, pgMockB) {
		t.Fatal("PostgresV3 RETURNING time.Time + []byte(+00) + epoch_ms must be equal apart from times")
	}
	idCols := []models.PostgresV3ColumnDescriptor{
		{Name: "id", TypeOID: 20},
		{Name: "updated_at", TypeOID: 1184},
	}
	pgDataA := makePGMock("pg-id-1", "0:3", tA, models.PostgresV3Cells{
		{Value: int64(101)},
		{Value: tA},
	}, idCols)
	pgDataB := makePGMock("pg-id-2", "0:4", tB, models.PostgresV3Cells{
		{Value: int64(102)},
		{Value: tB},
	}, idCols)
	if mocksAnswerEqualApartFromTimes(pgDataA, pgDataB) {
		t.Fatal("PostgresV3 RETURNING id 101 vs 102 must carry data")
	}
	// JSON containing base64-encoded []byte (as json.Marshal produces for
	// structs with []byte fields).
	b64A := fmt.Sprintf(`{"ts":%q}`, "MjAyNi0xMi0yNyAxMDowMDoxOC4xMjM0NTYrMDA=")
	b64B := fmt.Sprintf(`{"ts":%q}`, "MjAyNi0xMi0yNyAxMDowMDozMi42NTQzMjErMDA=")
	if !AnswersEqualApartFromTimes([]byte(b64A), tA, []byte(b64B), tB) {
		t.Fatal("base64-encoded []byte Postgres timestamptz +00 in JSON must be equal apart from times")
	}
	// Numeric epoch timestamps vs numeric IDs.
	if !ValuesEqualApartFromTimes(tA.Unix(), tA, tB.Unix(), tB) {
		t.Fatal("int64 Unix epoch seconds must be equal apart from times")
	}
	if !ValuesEqualApartFromTimes(tA.UnixMilli(), tA, tB.UnixMilli(), tB) {
		t.Fatal("int64 Unix epoch millis must be equal apart from times")
	}
	if ValuesEqualApartFromTimes(int64(101), tA, int64(102), tB) {
		t.Fatal("int64 business IDs 101 vs 102 must carry data")
	}
	if ValuesEqualApartFromTimes(float64(10.5), tA, float64(20.5), tB) {
		t.Fatal("float64 business numbers must carry data")
	}
}

func TestDecideOutsideChangedCall_FullPauseAndTickOffRules(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "t1", Start: base.Add(25 * time.Second), End: base.Add(30 * time.Second)},
		{TestCase: "t2", Start: base.Add(40 * time.Second), End: base.Add(45 * time.Second)},
	})

	// Pause 0 (startup): m0; Pause 1: m1a, m1b; Pause 2: m2a.
	// Each recorded answer carries distinct data (different IDs).
	m0 := makeGenericMock("m0", base.Add(2*time.Second), `{"id":100,"ts":"2026-12-27T10:00:02Z"}`)
	m1a := makeGenericMock("m1a", base.Add(18*time.Second), `{"id":101,"ts":"2026-12-27T10:00:18Z"}`)
	m1b := makeGenericMock("m1b", base.Add(20*time.Second), `{"id":102,"ts":"2026-12-27T10:00:20Z"}`)
	m2a := makeGenericMock("m2a", base.Add(35*time.Second), `{"id":103,"ts":"2026-12-27T10:00:35Z"}`)
	cands := []*models.Mock{m0, m1b, m1a, m2a}
	origSnapshot := slices.Clone(cands)

	// Start in Pause 1 (after t0 ended). m0 from startup (Pause 0) is still unused!
	db := newStubOutsideWriteDB(sched, models.RunEnd(0), true, true)
	answerReads := 0
	req := OutsideChangedCallRequest[*models.Mock]{
		ShapeKey: "redis:POST:/jobs",
		Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindUUID}},
		MockOf:   func(m *models.Mock) *models.Mock { return m },
		AnswerBytes: func(m *models.Mock) []byte {
			answerReads++
			return []byte(m.Spec.GenericResponses[0].Message[0].Data)
		},
		Fits: func(*models.Mock) bool { return true },
	}

	// 1. EQUAL call (empty Diffs) -> OutsidePauseAsToday, 0 answer reads, 0 allocs.
	eqReq := req
	eqReq.Diffs = nil
	if dec := DecideOutsideChangedCall(db, eqReq, cands); dec.Action != OutsidePauseAsToday {
		t.Fatalf("equal call got %v, want AsToday", dec.Action)
	}
	if answerReads != 0 {
		t.Fatalf("equal call read answers %d times, want 0", answerReads)
	}
	if allocs := testing.AllocsPerRun(20, func() {
		_ = DecideOutsideChangedCall(db, eqReq, cands)
	}); allocs != 0 {
		t.Fatalf("equal call allocated %.1f times, want 0", allocs)
	}

	// 2. Marked/masked or list-order-only diff on a data-bearing shape
	// counts as equal-like with one limit -- never takes a recording of a
	// LATER pause. Serves the next unused recording of the present pause
	// (m1a, ignoring earlier unused m0!), and once the present pause is
	// exhausted returns OutsidePauseRefuse rather than stealing m2a or
	// reusing a used recording.
	eqLikeDB := newStubOutsideWriteDB(sched, models.RunEnd(0), true, true)
	for _, eqLike := range []OutsideWriteDiff{
		{Verdict: dynamicval.VerdictDifferent, MarkedOrMasked: true},
		{Verdict: dynamicval.VerdictUnclear, ListOrderOnly: true},
	} {
		exReq := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey: "redis:POST:/jobs-eq-like",
			Diffs:    []OutsideWriteDiff{eqLike},
			MockOf:   func(m *models.Mock) *models.Mock { return m },
			Fits:     func(*models.Mock) bool { return true },
		}
		// Present pause (Pause 1) has m1a, m1b unused (even though Pause 0 m0
		// is unused, equal-like does NOT refuse/tick off m0!).
		d1 := DecideOutsideChangedCall(eqLikeDB, exReq, cands)
		if d1.Action != OutsidePauseServe || d1.Mock != m1a {
			t.Fatalf("equal-like %+v call 1 got %+v, want Serve(m1a)", eqLike, d1)
		}
		eqLikeDB.markUsed(m1a.Name)
		d2 := DecideOutsideChangedCall(eqLikeDB, exReq, cands)
		if d2.Action != OutsidePauseServe || d2.Mock != m1b {
			t.Fatalf("equal-like %+v call 2 got %+v, want Serve(m1b)", eqLike, d2)
		}
		eqLikeDB.markUsed(m1b.Name)
		// Present pause exhausted while Pause 2 still has m2a -> MUST REFUSE
		// never a later pause, never a used one, no third answer.
		d3 := DecideOutsideChangedCall(eqLikeDB, exReq, cands)
		if d3.Action != OutsidePauseRefuse || d3.Reason != OutsidePauseRefuseNoPresentPause || !d3.AnswersHasData {
			t.Fatalf("equal-like %+v exhausted got %+v, want Refuse(NoPresentPause)", eqLike, d3)
		}
		// Mark m0 and m2a used too -> all used -> Refuse(AllUsed).
		eqLikeDB.markUsed(m0.Name)
		eqLikeDB.markUsed(m2a.Name)
		d4 := DecideOutsideChangedCall(eqLikeDB, exReq, cands)
		if d4.Action != OutsidePauseRefuse || d4.Reason != OutsidePauseRefuseAllUsed || !d4.AnswersHasData {
			t.Fatalf("equal-like %+v all-used got %+v, want Refuse(AllUsed)", eqLike, d4)
		}
		// Reset used for second sub-case.
		eqLikeDB = newStubOutsideWriteDB(sched, models.RunEnd(0), true, true)
	}
	// On a NO-DATA shape (heartbeat), marked/masked or list-order stays AsToday.
	hbNoData := []*models.Mock{
		makeGenericMock("hb-eq-1", base.Add(2*time.Second), `{"next_in":30,"ts":"2026-12-27T10:00:02Z"}`),
		makeGenericMock("hb-eq-2", base.Add(18*time.Second), `{"next_in":30,"ts":"2026-12-27T10:00:18Z"}`),
	}
	hbEqReq := OutsideChangedCallRequest[*models.Mock]{
		ShapeKey: "redis:POST:/hb-eq-like",
		Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent, MarkedOrMasked: true}},
		MockOf:   func(m *models.Mock) *models.Mock { return m },
		Fits:     func(*models.Mock) bool { return true },
	}
	if dec := DecideOutsideChangedCall(db, hbEqReq, hbNoData); dec.Action != OutsidePauseAsToday {
		t.Fatalf("no-data marked diff got %+v, want AsToday", dec)
	}

	// 3. First CHANGED call in Pause 1 while startup m0 is unused -> Rule 3:
	// REFUSE and tick off m0 (oldest earlier-pause unused) for changed calls only.
	dec1 := DecideOutsideChangedCall(db, req, cands)
	if dec1.Action != OutsidePauseRefuse || dec1.Reason != OutsidePauseRefuseEarlierUnused || dec1.TickedOff != "m0" {
		t.Fatalf("call 1 got %+v, want Refuse(EarlierUnused, TickedOff=m0)", dec1)
	}
	if !IsTickedOffForChangedOutsideCalls(db, nil, "m0") {
		t.Fatal("m0 must be recorded as ticked off for changed calls")
	}
	// m0 must NOT be marked used in the store so an EQUAL call can still get it!
	if db.IsRecordingUsed(m0) {
		t.Fatal("ticking off m0 for changed calls must NOT mark m0 used for equal calls")
	}
	// Shape classification must now be cached (stopped after comparing m0 vs m1b).
	readsAfterFirst := answerReads
	if readsAfterFirst != 2 {
		t.Fatalf("expected 2 answer reads to prove hasData, got %d", readsAfterFirst)
	}

	// 4. Second CHANGED call in Pause 1: m0 is ticked off -> only present pause
	// has unused (m1a, m1b) -> Rule 2 serves m1a (oldest in recorded order!)
	// with ZERO additional answer reads!
	dec2 := DecideOutsideChangedCall(db, req, cands)
	if dec2.Action != OutsidePauseServe || dec2.Mock != m1a {
		t.Fatalf("call 2 got %+v, want Serve(m1a)", dec2)
	}
	if answerReads != readsAfterFirst {
		t.Fatalf("cached shape re-read answers: %d -> %d", readsAfterFirst, answerReads)
	}
	db.markUsed(m1a.Name)

	// 5. Time-only write on this SAME data-bearing shape:
	// follows the SAME rule -> serves m1b (never reuses used m1a!).
	tsReq := req
	tsReq.Diffs = []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}}
	dec3 := DecideOutsideChangedCall(db, tsReq, cands)
	if dec3.Action != OutsidePauseServe || dec3.Mock != m1b {
		t.Fatalf("time-only write with data got %+v, want Serve(m1b)", dec3)
	}
	db.markUsed(m1b.Name)

	// 6. Extra changed call in Pause 1 when Pause 1 is exhausted while Pause 2
	// still has m2a -> REFUSE (NoPresentPause): NEVER steals future m2a!
	dec4 := DecideOutsideChangedCall(db, req, cands)
	if dec4.Action != OutsidePauseRefuse || dec4.Reason != OutsidePauseRefuseNoPresentPause {
		t.Fatalf("extra call in pause 1 got %+v, want Refuse(NoPresentPause)", dec4)
	}

	// 7. Move to Test 1 open (Reached == RunOpen(1)): curPause is STILL 1 (the
	// pause just before Test 1) -> still refuses, never steals Pause 2's m2a!
	pOpen1 := models.RunPlace{Windows: sched, Reached: models.RunOpen(1)}
	db.place.Store(&pOpen1)
	db.outside = false
	decOpen1 := DecideOutsideChangedCall(db, req, cands)
	if decOpen1.Action != OutsidePauseRefuse || decOpen1.CurrentPause != 1 {
		t.Fatalf("late call during test-1 got %+v, want Refuse at pause 1", decOpen1)
	}

	// 8. End Test 1 -> Pause 2 (Reached == RunEnd(1)): m2a is served!
	pPause2 := models.RunPlace{Windows: sched, Reached: models.RunEnd(1)}
	db.place.Store(&pPause2)
	db.outside = true
	dec5 := DecideOutsideChangedCall(db, req, cands)
	if dec5.Action != OutsidePauseServe || dec5.Mock != m2a {
		t.Fatalf("pause 2 call got %+v, want Serve(m2a)", dec5)
	}
	db.markUsed(m2a.Name)

	// 9. All recordings used -> Refuse(AllUsed).
	dec6 := DecideOutsideChangedCall(db, req, cands)
	if dec6.Action != OutsidePauseRefuse || dec6.Reason != OutsidePauseRefuseAllUsed {
		t.Fatalf("all used got %+v, want Refuse(AllUsed)", dec6)
	}

	// Backing slice must never be mutated.
	if !slices.Equal(cands, origSnapshot) {
		t.Fatal("candidates slice was mutated in place")
	}

	// 10. Restage clears cached shapes and tick-offs.
	db.fireRestage(2)
	if IsTickedOffForChangedOutsideCalls(db, nil, "m0") {
		t.Fatal("restage must clear ticked-off set")
	}
}

func TestDecideOutsideChangedCall_HeartbeatSingleAndStartupOnly(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "t1", Start: base.Add(25 * time.Second), End: base.Add(30 * time.Second)},
	})
	db := newStubOutsideWriteDB(sched, models.RunEnd(0), true, true)

	// 1. Heartbeat (all answers equal apart from times, even when ALL used):
	// N+1 calls stay OutsidePauseAsToday.
	hb1 := makeGenericMock("hb1", base.Add(2*time.Second), `{"next_in":30,"ts":"2026-12-27T10:00:02Z"}`)
	hb2 := makeGenericMock("hb2", base.Add(18*time.Second), `{"next_in":30,"ts":"2026-12-27T10:00:18Z"}`)
	db.markUsed("hb1")
	db.markUsed("hb2")
	hbReq := OutsideChangedCallRequest[*models.Mock]{
		ShapeKey: "http:POST:/heartbeat",
		Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}},
		MockOf:   func(m *models.Mock) *models.Mock { return m },
		Fits:     func(*models.Mock) bool { return true },
	}
	if dec := DecideOutsideChangedCall(db, hbReq, []*models.Mock{hb1, hb2}); dec.Action != OutsidePauseAsToday || dec.AnswersHasData {
		t.Fatalf("heartbeat N+1 got %+v, want AsToday(AnswersHasData=false)", dec)
	}

	// 2. Single recorded answer -> FallbackReleased.
	only := makeGenericMock("only-1", base.Add(18*time.Second), `{"id":999}`)
	singleReq := OutsideChangedCallRequest[*models.Mock]{
		ShapeKey: "http:POST:/single",
		Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}},
		MockOf:   func(m *models.Mock) *models.Mock { return m },
		Fits:     func(*models.Mock) bool { return true },
	}
	if dec := DecideOutsideChangedCall(db, singleReq, []*models.Mock{only}); dec.Action != OutsidePauseFallbackReleased {
		t.Fatalf("single recording got %+v, want FallbackReleased", dec)
	}

	// 3. Delete-door survival: shape previously seen with >=2 data-bearing
	// recordings shrunk to 1 remaining recording must NOT regress to
	// FallbackReleased.
	d1 := makeGenericMock("del-1", base.Add(18*time.Second), `{"id":1}`)
	d2 := makeGenericMock("del-2", base.Add(20*time.Second), `{"id":2}`)
	delReq := OutsideChangedCallRequest[*models.Mock]{
		ShapeKey: "http:POST:/delete-door",
		Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}},
		MockOf:   func(m *models.Mock) *models.Mock { return m },
		Fits:     func(*models.Mock) bool { return true },
	}
	if dec := DecideOutsideChangedCall(db, delReq, []*models.Mock{d1, d2}); dec.Action != OutsidePauseServe || dec.Mock != d1 {
		t.Fatalf("delete-door call 1 got %+v, want Serve(del-1)", dec)
	}
	// Simulate delete door removing d1 from store; only d2 remains, already used.
	db.markUsed("del-2")
	if dec := DecideOutsideChangedCall(db, delReq, []*models.Mock{d2}); dec.Action != OutsidePauseRefuse || dec.Reason != OutsidePauseRefuseAllUsed {
		t.Fatalf("delete-door shrunk-to-1 used got %+v, want Refuse(AllUsed)", dec)
	}

	// 4. Shape recorded ONLY at start-up (Pause 0) and asked between tests
	// (Pause 1, e.g. HTTP/1.1): NEVER answered from start-up -- refused every
	// time (ticks off start-up recordings for changed calls only, then AllUsed).
	st1 := makeHTTPMock("http-boot-1", base.Add(2*time.Second), 201, nil, `{"id":1}`)
	st2 := makeHTTPMock("http-boot-2", base.Add(4*time.Second), 201, nil, `{"id":2}`)
	httpReq := OutsideChangedCallRequest[*models.Mock]{
		ShapeKey: "http:POST:/boot-only",
		Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindUUID}},
		MockOf:   func(m *models.Mock) *models.Mock { return m },
		Fits:     func(*models.Mock) bool { return true },
	}
	if dec := DecideOutsideChangedCall(db, httpReq, []*models.Mock{st1, st2}); dec.Action != OutsidePauseRefuse || dec.Reason != OutsidePauseRefuseEarlierUnused || dec.TickedOff != "http-boot-1" {
		t.Fatalf("http boot-only in pause 1 call 1 got %+v, want Refuse(EarlierUnused, http-boot-1)", dec)
	}
	if dec := DecideOutsideChangedCall(db, httpReq, []*models.Mock{st1, st2}); dec.Action != OutsidePauseRefuse || dec.Reason != OutsidePauseRefuseEarlierUnused || dec.TickedOff != "http-boot-2" {
		t.Fatalf("http boot-only in pause 1 call 2 got %+v, want Refuse(EarlierUnused, http-boot-2)", dec)
	}
	if dec := DecideOutsideChangedCall(db, httpReq, []*models.Mock{st1, st2}); dec.Action != OutsidePauseRefuse || dec.Reason != OutsidePauseRefuseAllUsed {
		t.Fatalf("http boot-only in pause 1 call 3 got %+v, want Refuse(AllUsed)", dec)
	}
}

func TestDecideOutsideChangedCall_SliceMatchesStreamingCollector_Differential(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "t1", Start: base.Add(25 * time.Second), End: base.Add(30 * time.Second)},
		{TestCase: "t2", Start: base.Add(40 * time.Second), End: base.Add(45 * time.Second)},
	})
	rng := rand.New(rand.NewSource(260261))
	reachedVals := []int{0, models.RunOpen(0), models.RunEnd(0), models.RunOpen(1), models.RunEnd(1), models.RunEnd(2)}

	for trial := 0; trial < 500; trial++ {
		reached := reachedVals[rng.Intn(len(reachedVals))]
		dbSlice := newStubOutsideWriteDB(sched, reached, rng.Intn(2) == 0, true)
		dbStream := newStubOutsideWriteDB(sched, reached, dbSlice.outside, true)

		n := 1 + rng.Intn(12)
		sameAns := rng.Intn(3) == 0
		cands := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			sec := rng.Intn(55)
			at := base.Add(time.Duration(sec) * time.Second)
			name := fmt.Sprintf("m-%d-%d", trial, i)
			if rng.Intn(15) == 0 {
				name = ""
			}
			body := fmt.Sprintf(`{"id":%d,"ts":"%s"}`, i+1, at.Format(time.RFC3339))
			if sameAns {
				body = fmt.Sprintf(`{"next_in":30,"ts":"%s"}`, at.Format(time.RFC3339))
			}
			cands[i] = makeGenericMock(name, at, body)
			if name != "" && rng.Intn(3) == 0 {
				dbSlice.markUsed(name)
				dbStream.markUsed(name)
			}
		}

		var diffs []OutsideWriteDiff
		switch rng.Intn(5) {
		case 0:
			diffs = nil
		case 1:
			diffs = []OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}}
		case 2:
			diffs = []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}}
		case 3:
			diffs = []OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent, MarkedOrMasked: true}}
		case 4:
			diffs = []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindUUID}}
		}
		req := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey: fmt.Sprintf("shape-%d", trial),
			Diffs:    diffs,
			MockOf:   func(m *models.Mock) *models.Mock { return m },
			Fits:     func(*models.Mock) bool { return true },
		}

		d1 := DecideOutsideChangedCall(dbSlice, req, cands)
		col := NewOutsidePauseCollector(dbStream, req)
		for _, c := range cands {
			col.Add(c)
		}
		d2 := col.Decide()

		if d1.Action != d2.Action || d1.Mock != d2.Mock || d1.Reason != d2.Reason ||
			d1.TickedOff != d2.TickedOff || d1.AnswersHasData != d2.AnswersHasData ||
			d1.CurrentPause != d2.CurrentPause {
			t.Fatalf("trial %d mismatch:\n slice = %+v\n stream= %+v", trial, d1, d2)
		}
	}
}

func TestDecideOutsideChangedCall_ConcurrentSharedSliceAndTickOffRace(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "t1", Start: base.Add(25 * time.Second), End: base.Add(30 * time.Second)},
	})
	db := newStubOutsideWriteDB(sched, models.RunEnd(1), true, true)

	// 8 earlier-pause recordings + 4 present-pause recordings.
	shared := make([]*models.Mock, 0, 12)
	for i := 0; i < 8; i++ {
		shared = append(shared, makeGenericMock(fmt.Sprintf("early-%d", i), base.Add(time.Duration(16+i)*time.Second), fmt.Sprintf(`{"id":%d}`, i)))
	}
	for i := 0; i < 4; i++ {
		shared = append(shared, makeGenericMock(fmt.Sprintf("now-%d", i), base.Add(time.Duration(31+i)*time.Second), fmt.Sprintf(`{"id":%d}`, 100+i)))
	}
	snapshot := slices.Clone(shared)

	req := OutsideChangedCallRequest[*models.Mock]{
		ShapeKey: "http:POST:/concurrent",
		Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindUUID}},
		MockOf:   func(m *models.Mock) *models.Mock { return m },
		Fits:     func(*models.Mock) bool { return true },
	}

	// Launch 16 concurrent goroutines: each of the 8 earlier-pause recordings
	// must be ticked off AT MOST ONCE (zero double-tick-off!).
	var mu sync.Mutex
	tickedCounts := map[string]int{}
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dec := DecideOutsideChangedCall(db, req, shared)
			if dec.TickedOff != "" {
				mu.Lock()
				tickedCounts[dec.TickedOff]++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if len(tickedCounts) != 8 {
		t.Fatalf("expected 8 distinct earlier recordings ticked off, got %d (%v)", len(tickedCounts), tickedCounts)
	}
	for name, cnt := range tickedCounts {
		if cnt != 1 {
			t.Fatalf("recording %s ticked off %d times, want 1", name, cnt)
		}
	}
	if !slices.Equal(shared, snapshot) {
		t.Fatal("shared candidates slice mutated under concurrency")
	}
}

func TestDecideOutsideChangedCall_Scale5000TestsAnd1MBAnswerCost(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	const numTests = 5000
	windows := make([]models.TestWindow, numTests)
	for i := 0; i < numTests; i++ {
		s := base.Add(time.Duration(i*10+2) * time.Second)
		windows[i] = models.TestWindow{
			TestCase: fmt.Sprintf("test-%d", i),
			Start:    s,
			End:      s.Add(5 * time.Second),
		}
	}
	sched := models.NewWindowSchedule(windows)
	db := newStubOutsideWriteDB(sched, models.RunEnd(2500), true, true)

	// Two 1 MB answers differing at the very end -> classified once, cached.
	bigA := make([]byte, 1<<20)
	bigB := make([]byte, 1<<20)
	for i := range bigA {
		bigA[i] = 'a'
		bigB[i] = 'a'
	}
	bigB[len(bigB)-1] = 'b'
	mA := makeGenericMock("big-a", base.Add(time.Duration(2500*10+8)*time.Second), string(bigA))
	mB := makeGenericMock("big-b", base.Add(time.Duration(2500*10+9)*time.Second), string(bigB))
	cands := []*models.Mock{mA, mB}

	answerCalls := 0
	req := OutsideChangedCallRequest[*models.Mock]{
		ShapeKey: "http:POST:/big",
		Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}},
		MockOf:   func(m *models.Mock) *models.Mock { return m },
		AnswerBytes: func(m *models.Mock) []byte {
			answerCalls++
			return []byte(m.Spec.GenericResponses[0].Message[0].Data)
		},
		Fits: func(*models.Mock) bool { return true },
	}

	if dec := DecideOutsideChangedCall(db, req, cands); dec.Action != OutsidePauseServe || dec.Mock != mA {
		t.Fatalf("first big call got %+v, want Serve(big-a)", dec)
	}
	if answerCalls != 2 {
		t.Fatalf("expected 2 initial answer reads, got %d", answerCalls)
	}
	// Next 500 calls must hit the shape cache with ZERO answer reads.
	for i := 0; i < 500; i++ {
		if dec := DecideOutsideChangedCall(db, req, cands); dec.Action != OutsidePauseServe {
			t.Fatalf("cached call %d got %+v", i, dec)
		}
	}
	if answerCalls != 2 {
		t.Fatalf("cached calls re-read 1MB answers: got %d total reads, want 2", answerCalls)
	}
}

func TestMocksAnswerEqualApartFromTimes_SpilledAndFaultFailSafe(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
	})
	db := newStubOutsideWriteDB(sched, models.RunEnd(0), true, true)

	// Two disk-spilled mocks have nil inline responses; must NEVER be treated
	// as equal empty `{}` heartbeats.
	s1 := &models.Mock{
		Name: "spilled-1",
		Spec: models.MockSpec{ReqTimestampMock: base.Add(16 * time.Second)},
	}
	s1.SetSpilled(func() (*models.HTTPResp, []models.MongoResponse, error) {
		return &models.HTTPResp{StatusCode: 200, Body: `{"id":1}`}, nil, nil
	}, 10, [32]byte{1})
	s2 := &models.Mock{
		Name: "spilled-2",
		Spec: models.MockSpec{ReqTimestampMock: base.Add(17 * time.Second)},
	}
	s2.SetSpilled(func() (*models.HTTPResp, []models.MongoResponse, error) {
		return &models.HTTPResp{StatusCode: 200, Body: `{"id":2}`}, nil, nil
	}, 10, [32]byte{2})
	if !s1.HasSpilledResponse() || !s2.HasSpilledResponse() {
		t.Fatal("expected spilled fixtures to report HasSpilledResponse()==true")
	}

	req := OutsideChangedCallRequest[*models.Mock]{
		ShapeKey: "http:POST:/spilled",
		Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindUUID}},
		MockOf:   func(m *models.Mock) *models.Mock { return m },
		Fits:     func(*models.Mock) bool { return true },
	}
	dec := DecideOutsideChangedCall(db, req, []*models.Mock{s1, s2})
	if dec.Action != OutsidePauseServe || !dec.AnswersHasData || dec.Mock != s1 {
		t.Fatalf("spilled mocks must fail safe as data-bearing: got %+v, want Serve(spilled-1) with AnswersHasData=true", dec)
	}

	// Fault mocks with identical Fault specs (ignoring Observed text) stay
	// equal (no data), while differing Fault specs count as carrying data.
	f1 := &models.Mock{
		Name: "fault-1",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(18 * time.Second),
			Fault:            &models.Fault{Kind: models.FaultReset, Observed: "read: connection reset by peer"},
		},
	}
	f2 := &models.Mock{
		Name: "fault-2",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(19 * time.Second),
			Fault:            &models.Fault{Kind: models.FaultReset, Observed: "EOF"},
		},
	}
	reqFaultEq := req
	reqFaultEq.ShapeKey = "http:POST:/fault-equal"
	decFEq := DecideOutsideChangedCall(db, reqFaultEq, []*models.Mock{f1, f2})
	if decFEq.Action != OutsidePauseAsToday || decFEq.AnswersHasData {
		t.Fatalf("identical faults differing only in Observed got %+v, want AsToday(AnswersHasData=false)", decFEq)
	}

	fDiff := &models.Mock{
		Name: "fault-diff",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(20 * time.Second),
			Fault:            &models.Fault{Kind: models.FaultTimeout},
		},
	}
	reqFaultDiff := req
	reqFaultDiff.ShapeKey = "http:POST:/fault-diff"
	decFDiff := DecideOutsideChangedCall(db, reqFaultDiff, []*models.Mock{f1, fDiff})
	if decFDiff.Action != OutsidePauseServe || !decFDiff.AnswersHasData || decFDiff.Mock != f1 {
		t.Fatalf("differing fault kinds must count as data-bearing: got %+v, want Serve(fault-1) with AnswersHasData=true", decFDiff)
	}
}

func TestMocksAnswerEqualApartFromTimes_MongoHeaderAndReadDelayIgnored(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
	})
	db := newStubOutsideWriteDB(sched, models.RunEnd(0), true, true)

	// Two real recorded MongoOpMessage replica-set replies carrying different
	// wire Header IDs, ReadDelay, Checksum, $clusterTime (with auth signature),
	// operationTime, opTime, and electionId -> equal apart from times (no data).
	rs1 := &models.Mock{
		Name: "mongo-rs-hb-1",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(16 * time.Second),
			MongoResponses: []models.MongoResponse{{
				Header:    &models.MongoHeader{Length: 312, RequestID: 11, ResponseTo: 10, Opcode: models.OpCodeMsg},
				ReadDelay: 5,
				Message: &models.MongoOpMessage{
					FlagBits: 0,
					Checksum: 111111,
					Sections: []string{
						`{ SectionSingle msg: {"n":1,"nModified":1,"ok":1,"$clusterTime":{"clusterTime":{"$timestamp":{"t":1798365616,"i":1}},"signature":{"hash":{"$binary":{"base64":"AAAAAAAAAAAAAAAAAAAAAAAAAAA=","subType":"00"}},"keyId":{"$numberLong":"7451234567890123456"}}},"operationTime":{"$timestamp":{"t":1798365616,"i":1}},"opTime":{"ts":{"$timestamp":{"t":1798365616,"i":1}},"t":{"$numberLong":"4"}},"electionId":{"$oid":"7fffffff0000000000000004"}} }`,
					},
				},
			}},
		},
	}
	rs2 := &models.Mock{
		Name: "mongo-rs-hb-2",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(26 * time.Second),
			MongoResponses: []models.MongoResponse{{
				Header:    &models.MongoHeader{Length: 316, RequestID: 29, ResponseTo: 28, Opcode: models.OpCodeMsg},
				ReadDelay: 42,
				Message: &models.MongoOpMessage{
					FlagBits: 0,
					Checksum: 999999,
					Sections: []string{
						`{ SectionSingle msg: {"n":1,"nModified":1,"ok":1,"$clusterTime":{"clusterTime":{"$timestamp":{"t":1798365626,"i":3}},"signature":{"hash":{"$binary":{"base64":"BBBBBBBBBBBBBBBBBBBBBBBBBBB=","subType":"00"}},"keyId":{"$numberLong":"7451234567890123499"}}},"operationTime":{"$timestamp":{"t":1798365626,"i":3}},"opTime":{"ts":{"$timestamp":{"t":1798365626,"i":3}},"t":{"$numberLong":"5"}},"electionId":{"$oid":"7fffffff0000000000000005"}} }`,
					},
				},
			}},
		},
	}
	reqHB := OutsideChangedCallRequest[*models.Mock]{
		ShapeKey: "mongo:update:workers",
		Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}},
		MockOf:   func(m *models.Mock) *models.Mock { return m },
		Fits:     func(*models.Mock) bool { return true },
	}
	decHB := DecideOutsideChangedCall(db, reqHB, []*models.Mock{rs1, rs2})
	if decHB.Action != OutsidePauseAsToday || decHB.AnswersHasData {
		t.Fatalf("mongo replica-set OpMessage heartbeat got %+v, want AsToday(AnswersHasData=false)", decHB)
	}

	// Two real recorded MongoOpMessage replies with differing business payload
	// inside SectionSingle msg -> carries data.
	d1 := &models.Mock{
		Name: "mongo-data-1",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(16 * time.Second),
			MongoResponses: []models.MongoResponse{{
				Header:    &models.MongoHeader{RequestID: 31, ResponseTo: 30, Opcode: models.OpCodeMsg},
				ReadDelay: 1,
				Message: &models.MongoOpMessage{
					Sections: []string{
						`{ SectionSingle msg: {"ok":1,"insertedId":"ord-101","operationTime":{"$timestamp":{"t":1798365616,"i":1}}} }`,
					},
				},
			}},
		},
	}
	d2 := &models.Mock{
		Name: "mongo-data-2",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(18 * time.Second),
			MongoResponses: []models.MongoResponse{{
				Header:    &models.MongoHeader{RequestID: 33, ResponseTo: 32, Opcode: models.OpCodeMsg},
				ReadDelay: 2,
				Message: &models.MongoOpMessage{
					Sections: []string{
						`{ SectionSingle msg: {"ok":1,"insertedId":"ord-102","operationTime":{"$timestamp":{"t":1798365618,"i":2}}} }`,
					},
				},
			}},
		},
	}
	reqData := reqHB
	reqData.ShapeKey = "mongo:insert:orders"
	decData := DecideOutsideChangedCall(db, reqData, []*models.Mock{d1, d2})
	if decData.Action != OutsidePauseServe || !decData.AnswersHasData || decData.Mock != d1 {
		t.Fatalf("mongo OpMessage insert carrying distinct insertedId got %+v, want Serve(mongo-data-1) with AnswersHasData=true", decData)
	}
}

func TestValuesEqualApartFromTimes_EqualArbitraryTypesAndReceiptHeaders(t *testing.T) {
	tA := time.Date(2026, 12, 27, 10, 0, 16, 0, time.UTC)
	tB := time.Date(2026, 12, 27, 10, 0, 26, 0, time.UTC)

	// Equal arbitrary value types (such as pgtype.Numeric / Interval / custom
	// structs) must compare equal rather than defaulting to false.
	type numericLike struct {
		Digits int64
		Exp    int32
		Valid  bool
	}
	if !ValuesEqualApartFromTimes(numericLike{Digits: 1250, Exp: -2, Valid: true}, tA, numericLike{Digits: 1250, Exp: -2, Valid: true}, tB) {
		t.Fatal("identical numericLike values must compare equal")
	}
	if ValuesEqualApartFromTimes(numericLike{Digits: 1250, Exp: -2, Valid: true}, tA, numericLike{Digits: 1300, Exp: -2, Valid: true}, tB) {
		t.Fatal("distinct numericLike values must not compare equal")
	}

	// PostgresV3 response with identical custom-typed cells compares as no-data.
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "t1", Start: base.Add(25 * time.Second), End: base.Add(30 * time.Second)},
	})
	db := newStubOutsideWriteDB(sched, models.RunEnd(0), true, true)
	pgNum1 := &models.Mock{
		Name: "pg-num-1",
		Spec: models.MockSpec{
			ReqTimestampMock: tA,
			PostgresV3: &models.PostgresV3Spec{
				Type: "query",
				Query: &models.PostgresV3QuerySpec{
					Response: &models.PostgresV3Response{
						CommandComplete: "UPDATE 1",
						RowDescription:  []models.PostgresV3ColumnDescriptor{{Name: "balance", TypeOID: 1700}},
						Rows:            []models.PostgresV3Cells{{{Value: numericLike{Digits: 5000, Exp: -2, Valid: true}}}},
					},
				},
			},
		},
	}
	pgNum2 := &models.Mock{
		Name: "pg-num-2",
		Spec: models.MockSpec{
			ReqTimestampMock: tB,
			PostgresV3: &models.PostgresV3Spec{
				Type: "query",
				Query: &models.PostgresV3QuerySpec{
					Response: &models.PostgresV3Response{
						CommandComplete: "UPDATE 1",
						RowDescription:  []models.PostgresV3ColumnDescriptor{{Name: "balance", TypeOID: 1700}},
						Rows:            []models.PostgresV3Cells{{{Value: numericLike{Digits: 5000, Exp: -2, Valid: true}}}},
					},
				},
			},
		},
	}
	pgReq := OutsideChangedCallRequest[*models.Mock]{
		ShapeKey: "pg:UPDATE wallet RETURNING balance",
		Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}},
		MockOf:   func(m *models.Mock) *models.Mock { return m },
		Fits:     func(*models.Mock) bool { return true },
	}
	if dec := DecideOutsideChangedCall(db, pgReq, []*models.Mock{pgNum1, pgNum2}); dec.Action != OutsidePauseAsToday || dec.AnswersHasData {
		t.Fatalf("identical pg numeric cells got %+v, want AsToday(AnswersHasData=false)", dec)
	}

	// Receipt headers (X-Request-Id, X-Runtime, Server-Timing, CF-Ray,
	// X-Envoy-Upstream-Service-Time, X-RateLimit-Remaining/Reset, etc.) do NOT
	// turn an identical {"ok":true} heartbeat into data: 3 recorded (all used),
	// 4th sent -> OutsidePauseAsToday.
	hb1 := makeHTTPMock("hb-hdr-1", base.Add(16*time.Second), 200, map[string]string{
		"Content-Type":                  "application/json",
		"X-Request-Id":                  "req-aaa-111",
		"X-Runtime":                     "0.004123",
		"Server-Timing":                 "app;dur=4.1",
		"X-Envoy-Upstream-Service-Time": "3",
		"CF-Ray":                        "8f1a00001-DEL",
		"X-RateLimit-Remaining":         "99",
		"X-RateLimit-Reset":             "1798365660",
	}, `{"ok":true}`)
	hb2 := makeHTTPMock("hb-hdr-2", base.Add(18*time.Second), 200, map[string]string{
		"Content-Type":                  "application/json",
		"X-Request-Id":                  "req-bbb-222",
		"X-Runtime":                     "0.009876",
		"Server-Timing":                 "app;dur=9.8",
		"X-Envoy-Upstream-Service-Time": "8",
		"CF-Ray":                        "8f1a00002-DEL",
		"X-RateLimit-Remaining":         "98",
		"X-RateLimit-Reset":             "1798365662",
	}, `{"ok":true}`)
	hb3 := makeHTTPMock("hb-hdr-3", base.Add(20*time.Second), 200, map[string]string{
		"Content-Type":                  "application/json",
		"X-Request-Id":                  "req-ccc-333",
		"X-Runtime":                     "0.002001",
		"Server-Timing":                 "app;dur=2.0",
		"X-Envoy-Upstream-Service-Time": "1",
		"CF-Ray":                        "8f1a00003-DEL",
		"X-RateLimit-Remaining":         "97",
		"X-RateLimit-Reset":             "1798365664",
	}, `{"ok":true}`)
	db.markUsed(hb1.Name)
	db.markUsed(hb2.Name)
	db.markUsed(hb3.Name)
	hbHdrReq := OutsideChangedCallRequest[*models.Mock]{
		ShapeKey: "http:POST:/health-ping",
		Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}},
		MockOf:   func(m *models.Mock) *models.Mock { return m },
		Fits:     func(*models.Mock) bool { return true },
	}
	if dec := DecideOutsideChangedCall(db, hbHdrReq, []*models.Mock{hb1, hb2, hb3}); dec.Action != OutsidePauseAsToday || dec.AnswersHasData {
		t.Fatalf("3-recorded 4th-sent receipt-header heartbeat got %+v, want AsToday(AnswersHasData=false)", dec)
	}

	// Same receipt headers with a differing body -> carries data -> 4th call
	// after all 3 used MUST be refused.
	bd1 := makeHTTPMock("bd-hdr-1", base.Add(16*time.Second), 200, map[string]string{"X-Request-Id": "req-1"}, `{"ok":true,"id":1}`)
	bd2 := makeHTTPMock("bd-hdr-2", base.Add(18*time.Second), 200, map[string]string{"X-Request-Id": "req-2"}, `{"ok":true,"id":2}`)
	bd3 := makeHTTPMock("bd-hdr-3", base.Add(20*time.Second), 200, map[string]string{"X-Request-Id": "req-3"}, `{"ok":true,"id":3}`)
	db.markUsed(bd1.Name)
	db.markUsed(bd2.Name)
	db.markUsed(bd3.Name)
	bdHdrReq := hbHdrReq
	bdHdrReq.ShapeKey = "http:POST:/orders-hdr"
	if dec := DecideOutsideChangedCall(db, bdHdrReq, []*models.Mock{bd1, bd2, bd3}); dec.Action != OutsidePauseRefuse || dec.Reason != OutsidePauseRefuseAllUsed || !dec.AnswersHasData {
		t.Fatalf("3-recorded 4th-sent differing-body with receipt headers got %+v, want Refuse(AllUsed, AnswersHasData=true)", dec)
	}

	// Non-receipt header differing (e.g. X-Session-Token) STILL counts as data.
	tok1 := makeHTTPMock("tok-hdr-1", base.Add(16*time.Second), 200, map[string]string{"X-Session-Token": "tok-1"}, `{"ok":true}`)
	tok2 := makeHTTPMock("tok-hdr-2", base.Add(18*time.Second), 200, map[string]string{"X-Session-Token": "tok-2"}, `{"ok":true}`)
	db.markUsed(tok1.Name)
	db.markUsed(tok2.Name)
	tokReq := hbHdrReq
	tokReq.ShapeKey = "http:POST:/session-hdr"
	if dec := DecideOutsideChangedCall(db, tokReq, []*models.Mock{tok1, tok2}); dec.Action != OutsidePauseRefuse || !dec.AnswersHasData {
		t.Fatalf("differing non-receipt header must count as data: got %+v", dec)
	}

	// HTTP/2 & gRPC union receipt headers (x-cloud-trace-context, age,
	// x-served-by, grpc-server-stats-bin, traceparent, x-b3-traceid) also
	// stay no-data.
	grpc1 := &models.Mock{
		Name: "grpc-hb-1",
		Spec: models.MockSpec{
			ReqTimestampMock: tA,
			GRPCResp: &models.GrpcResp{
				Headers: models.GrpcHeaders{
					OrdinaryHeaders: map[string]string{
						"content-type":          "application/grpc",
						"x-cloud-trace-context": "abc/1;o=1",
						"grpc-server-stats-bin": "AAAA",
						"x-b3-traceid":          "1111",
					},
				},
				Body: models.GrpcLengthPrefixedMessage{DecodedData: `{"ok":true}`},
			},
		},
	}
	grpc2 := &models.Mock{
		Name: "grpc-hb-2",
		Spec: models.MockSpec{
			ReqTimestampMock: tB,
			GRPCResp: &models.GrpcResp{
				Headers: models.GrpcHeaders{
					OrdinaryHeaders: map[string]string{
						"content-type":          "application/grpc",
						"x-cloud-trace-context": "def/2;o=1",
						"grpc-server-stats-bin": "BBBB",
						"x-b3-traceid":          "2222",
					},
				},
				Body: models.GrpcLengthPrefixedMessage{DecodedData: `{"ok":true}`},
			},
		},
	}
	grpcReq := hbHdrReq
	grpcReq.ShapeKey = "grpc:/health.Check"
	if dec := DecideOutsideChangedCall(db, grpcReq, []*models.Mock{grpc1, grpc2}); dec.Action != OutsidePauseAsToday || dec.AnswersHasData {
		t.Fatalf("grpc receipt-header heartbeat got %+v, want AsToday(AnswersHasData=false)", dec)
	}
}

func TestOutsidePauseCollector_CohortGrowthComparesAgainstFirstCandidate(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
	})
	db := newStubOutsideWriteDB(sched, models.RunEnd(0), true, true)

	m1 := makeGenericMock("c-1", base.Add(16*time.Second), `{"ok":true}`)
	m2 := makeGenericMock("c-2", base.Add(17*time.Second), `{"ok":true}`)
	m3 := makeGenericMock("c-3", base.Add(18*time.Second), `{"ok":true,"row_id":99}`)

	answerCalls := 0
	req := OutsideChangedCallRequest[*models.Mock]{
		ShapeKey: "http:POST:/grow",
		Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindUUID}},
		MockOf:   func(m *models.Mock) *models.Mock { return m },
		AnswerBytes: func(m *models.Mock) []byte {
			answerCalls++
			return []byte(m.Spec.GenericResponses[0].Message[0].Data)
		},
		Fits: func(*models.Mock) bool { return true },
	}

	// Pass 1: 2 identical mocks -> cached as hasData=false with checkedCount=2.
	if dec := DecideOutsideChangedCall(db, req, []*models.Mock{m1, m2}); dec.Action != OutsidePauseAsToday || dec.AnswersHasData {
		t.Fatalf("pass 1 got %+v, want AsToday(AnswersHasData=false)", dec)
	}
	if answerCalls != 2 {
		t.Fatalf("pass 1 expected 2 AnswerBytes calls, got %d", answerCalls)
	}

	// Pass 2: same size (2 mocks) -> zero AnswerBytes calls on cache hit.
	if dec := DecideOutsideChangedCall(db, req, []*models.Mock{m1, m2}); dec.Action != OutsidePauseAsToday || dec.AnswersHasData {
		t.Fatalf("pass 2 got %+v, want AsToday(AnswersHasData=false)", dec)
	}
	if answerCalls != 2 {
		t.Fatalf("pass 2 cache hit should do 0 AnswerBytes calls, got total %d", answerCalls)
	}

	// Pass 3: cohort grows to 3 mocks where candidate 3 carries distinct data ->
	// MUST compare candidate 3 against candidate 1 and flip AnswersHasData=true.
	dec3 := DecideOutsideChangedCall(db, req, []*models.Mock{m1, m2, m3})
	if dec3.Action != OutsidePauseServe || !dec3.AnswersHasData || dec3.Mock != m1 {
		t.Fatalf("pass 3 cohort growth failed to detect data on candidate 3: got %+v, want Serve(c-1) with AnswersHasData=true", dec3)
	}
}

func TestOutsidePauseCollector_ConcurrentStreamingRacedTick(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: base.Add(2 * time.Second), End: base.Add(4 * time.Second)},
		{TestCase: "test-2", Start: base.Add(10 * time.Second), End: base.Add(12 * time.Second)},
	})

	t.Run("two_concurrent_collectors_boot1_and_p1a", func(t *testing.T) {
		db := newStubOutsideWriteDB(sched, models.RunEnd(0), true, true)
		mBoot := makeHTTPMock("boot-1", base.Add(1*time.Second), 200, nil, `{"id":1}`)
		mP1a := makeHTTPMock("p1-a", base.Add(6*time.Second), 200, nil, `{"id":2}`)
		req := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey: "http:POST:/stream-race-1",
			Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}},
			MockOf:   func(m *models.Mock) *models.Mock { return m },
			Fits:     func(*models.Mock) bool { return true },
		}

		// Two streaming goroutines finish Add before either calls Decide.
		col1 := NewOutsidePauseCollector(db, req)
		col2 := NewOutsidePauseCollector(db, req)
		for _, mk := range []*models.Mock{mBoot, mP1a} {
			col1.Add(mk)
			col2.Add(mk)
		}

		dec1 := col1.Decide()
		if dec1.Action != OutsidePauseRefuse || dec1.Reason != OutsidePauseRefuseEarlierUnused || dec1.TickedOff != "boot-1" {
			t.Fatalf("collector 1 got %+v, want Refuse(EarlierUnused, boot-1)", dec1)
		}
		dec2 := col2.Decide()
		if dec2.Action != OutsidePauseServe || dec2.Mock != mP1a {
			t.Fatalf("collector 2 raced boot-1 tick: got %+v, want Serve(p1-a)", dec2)
		}
	})

	t.Run("three_concurrent_collectors_two_boot_and_p1a", func(t *testing.T) {
		db := newStubOutsideWriteDB(sched, models.RunEnd(0), true, true)
		mBoot1 := makeHTTPMock("boot-1", base.Add(1*time.Second), 200, nil, `{"id":1}`)
		mBoot2 := makeHTTPMock("boot-2", base.Add(1500*time.Millisecond), 200, nil, `{"id":2}`)
		mP1a := makeHTTPMock("p1-a", base.Add(6*time.Second), 200, nil, `{"id":3}`)
		req := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey: "http:POST:/stream-race-2",
			Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}},
			MockOf:   func(m *models.Mock) *models.Mock { return m },
			Fits:     func(*models.Mock) bool { return true },
		}

		cols := []*OutsidePauseCollector[*models.Mock]{
			NewOutsidePauseCollector(db, req),
			NewOutsidePauseCollector(db, req),
			NewOutsidePauseCollector(db, req),
		}
		for _, mk := range []*models.Mock{mBoot2, mP1a, mBoot1} {
			for _, col := range cols {
				col.Add(mk)
			}
		}

		d1 := cols[0].Decide()
		if d1.Action != OutsidePauseRefuse || d1.Reason != OutsidePauseRefuseEarlierUnused || d1.TickedOff != "boot-1" {
			t.Fatalf("col 0 got %+v, want Refuse(EarlierUnused, boot-1)", d1)
		}
		d2 := cols[1].Decide()
		if d2.Action != OutsidePauseRefuse || d2.Reason != OutsidePauseRefuseEarlierUnused || d2.TickedOff != "boot-2" {
			t.Fatalf("col 1 got %+v, want Refuse(EarlierUnused, boot-2)", d2)
		}
		d3 := cols[2].Decide()
		if d3.Action != OutsidePauseServe || d3.Mock != mP1a {
			t.Fatalf("col 2 got %+v, want Serve(p1-a)", d3)
		}
	})

	t.Run("only_earlier_unused_raced_reports_all_used", func(t *testing.T) {
		db := newStubOutsideWriteDB(sched, models.RunEnd(0), true, true)
		mUsed := makeHTTPMock("boot-0", base.Add(500*time.Millisecond), 200, nil, `{"id":0}`)
		mBoot := makeHTTPMock("boot-1", base.Add(1*time.Second), 200, nil, `{"id":1}`)
		db.used["boot-0"] = true
		req := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey: "http:POST:/stream-race-only-boot",
			Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}},
			MockOf:   func(m *models.Mock) *models.Mock { return m },
			Fits:     func(*models.Mock) bool { return true },
		}
		col1 := NewOutsidePauseCollector(db, req)
		col2 := NewOutsidePauseCollector(db, req)
		for _, mk := range []*models.Mock{mUsed, mBoot} {
			col1.Add(mk)
			col2.Add(mk)
		}
		d1 := col1.Decide()
		if d1.Action != OutsidePauseRefuse || d1.Reason != OutsidePauseRefuseEarlierUnused || d1.TickedOff != "boot-1" {
			t.Fatalf("col 1 got %+v, want Refuse(EarlierUnused, boot-1)", d1)
		}
		d2 := col2.Decide()
		if d2.Action != OutsidePauseRefuse || d2.Reason != OutsidePauseRefuseAllUsed || d2.TickedOff != "" {
			t.Fatalf("col 2 got %+v, want Refuse(AllUsed)", d2)
		}
	})
}

func TestDecideOutsideChangedCallStream_OverflowConcurrencyRace(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: base.Add(2 * time.Second), End: base.Add(4 * time.Second)},
		{TestCase: "test-2", Start: base.Add(10 * time.Second), End: base.Add(12 * time.Second)},
	})
	db := newStubOutsideWriteDB(sched, models.RunEnd(0), true, true)

	// 20 earlier-pause recordings (> maxTrackedEarlierUnused=16) + 1 present-pause recording.
	const numEarlier = 20
	cohort := make([]*models.Mock, 0, numEarlier+1)
	for i := 0; i < numEarlier; i++ {
		cohort = append(cohort, makeHTTPMock(
			fmt.Sprintf("boot-%02d", i),
			base.Add(time.Duration(100+i*10)*time.Millisecond),
			200,
			nil,
			fmt.Sprintf(`{"id":%d}`, i+1),
		))
	}
	mP1a := makeHTTPMock("p1-a", base.Add(6*time.Second), 200, nil, `{"id":999}`)
	cohort = append(cohort, mP1a)

	req := OutsideChangedCallRequest[*models.Mock]{
		ShapeKey: "http:POST:/stream-overflow",
		Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}},
		MockOf:   func(m *models.Mock) *models.Mock { return m },
		Fits:     func(*models.Mock) bool { return true },
	}

	// Direct RacedTick proof when 17 collectors exceed the 16-slot earlier buffer.
	t.Run("raced_tick_flagged_on_overflow", func(t *testing.T) {
		localDB := newStubOutsideWriteDB(sched, models.RunEnd(0), true, true)
		cols := make([]*OutsidePauseCollector[*models.Mock], maxTrackedEarlierUnused+1)
		for i := range cols {
			cols[i] = NewOutsidePauseCollector(localDB, req)
			for _, mk := range cohort {
				cols[i].Add(mk)
			}
		}
		for i := 0; i < maxTrackedEarlierUnused; i++ {
			dec := cols[i].Decide()
			if dec.Action != OutsidePauseRefuse || dec.TickedOff == "" || cols[i].RacedTick() {
				t.Fatalf("col %d got dec=%+v raced=%v, want non-raced tick-off", i, dec, cols[i].RacedTick())
			}
		}
		last := cols[maxTrackedEarlierUnused]
		dec := last.Decide()
		if !last.RacedTick() || dec.Action != OutsidePauseRefuse || dec.TickedOff != "" {
			t.Fatalf("overflow col got dec=%+v raced=%v, want RacedTick=true", dec, last.RacedTick())
		}
	})

	// 20 concurrent streaming goroutines tick off all 20 distinct earlier mocks,
	// then the 21st call serves p1-a.
	var mu sync.Mutex
	ticked := make(map[string]int, numEarlier)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < numEarlier; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			dec, err := DecideOutsideChangedCallStream(db, req, func(add func(*models.Mock)) error {
				for _, mk := range cohort {
					add(mk)
				}
				return nil
			})
			if err != nil {
				t.Errorf("DecideOutsideChangedCallStream err: %v", err)
				return
			}
			if dec.Action != OutsidePauseRefuse || dec.Reason != OutsidePauseRefuseEarlierUnused || dec.TickedOff == "" {
				t.Errorf("concurrent overflow stream got %+v, want Refuse(EarlierUnused, non-empty TickedOff)", dec)
				return
			}
			mu.Lock()
			ticked[dec.TickedOff]++
			mu.Unlock()
		}()
	}
	close(start)
	wg.Wait()

	if len(ticked) != numEarlier {
		t.Fatalf("expected %d distinct earlier recordings ticked off, got %d (%v)", numEarlier, len(ticked), ticked)
	}
	for name, cnt := range ticked {
		if cnt != 1 {
			t.Fatalf("recording %s ticked off %d times, want 1", name, cnt)
		}
	}

	decNext, err := DecideOutsideChangedCallStream(db, req, func(add func(*models.Mock)) error {
		for _, mk := range cohort {
			add(mk)
		}
		return nil
	})
	if err != nil || decNext.Action != OutsidePauseServe || decNext.Mock != mP1a {
		t.Fatalf("post-drain streaming call got dec=%+v err=%v, want Serve(p1-a)", decNext, err)
	}
}

func TestDecideInOpenTestOutsideChangedCall_PauseNWhileTestNPlus1Open(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "test-2", Start: base.Add(25 * time.Second), End: base.Add(30 * time.Second)},
		{TestCase: "test-3", Start: base.Add(40 * time.Second), End: base.Add(45 * time.Second)},
	})

	// Test 2 (index 1, i.e. test n+1 for n=1) is OPEN: Reached == RunOpen(1) == 3 -> Pause 1.
	for _, diffCase := range []struct {
		name string
		diff OutsideWriteDiff
	}{
		{"time_only", OutsideWriteDiff{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}},
		{"marked", OutsideWriteDiff{Verdict: dynamicval.VerdictDifferent, MarkedOrMasked: true}},
		{"list_order", OutsideWriteDiff{Verdict: dynamicval.VerdictDifferent, ListOrderOnly: true}},
	} {
		t.Run("data_bearing_"+diffCase.name, func(t *testing.T) {
			db := newStubOutsideWriteDB(sched, models.RunOpen(1), false, true)
			mBoot := makeHTTPMock("boot-1", base.Add(2*time.Second), 201, nil, `{"id":1}`)
			mP1a := makeHTTPMock("p1-a", base.Add(18*time.Second), 201, nil, `{"id":2}`)
			mP1b := makeHTTPMock("p1-b", base.Add(20*time.Second), 201, nil, `{"id":3}`)
			mP2a := makeHTTPMock("p2-a", base.Add(34*time.Second), 201, nil, `{"id":4}`)
			cohort := []*models.Mock{mBoot, mP1a, mP1b, mP2a}

			req := OutsideChangedCallRequest[*models.Mock]{
				ShapeKey: "http:POST:/in-open-test-" + diffCase.name,
				Diffs:    []OutsideWriteDiff{diffCase.diff},
				MockOf:   func(m *models.Mock) *models.Mock { return m },
				Fits:     func(*models.Mock) bool { return true },
			}

			// Call 1 serves oldest unused recording of Pause 1 (p1-a) without
			// ticking off unused boot-1 in Pause 0.
			dec1 := DecideInOpenTestOutsideChangedCall(db, req, cohort)
			if dec1.Action != OutsidePauseServe || dec1.Mock != mP1a || dec1.CurrentPause != 1 || !dec1.AnswersHasData {
				t.Fatalf("call 1 got %+v, want Serve(p1-a) at pause 1", dec1)
			}
			db.markUsed(mP1a.Name)

			// Call 2 via streaming helper serves p1-b.
			dec2, err := DecideInOpenTestOutsideChangedCallStream(db, req, func(add func(*models.Mock)) error {
				for _, mk := range cohort {
					add(mk)
				}
				return nil
			})
			if err != nil || dec2.Action != OutsidePauseServe || dec2.Mock != mP1b || dec2.CurrentPause != 1 {
				t.Fatalf("call 2 stream got dec=%+v err=%v, want Serve(p1-b) at pause 1", dec2, err)
			}
			db.markUsed(mP1b.Name)

			// Call 3: Pause 1 exhausted -> Refuse(NoPresentPause), nothing ticked off,
			// never steals p2-a from Pause 2, never reuses p1-a/p1-b.
			dec3 := DecideInOpenTestOutsideChangedCall(db, req, cohort)
			if dec3.Action != OutsidePauseRefuse || dec3.Reason != OutsidePauseRefuseNoPresentPause || dec3.TickedOff != "" || dec3.CurrentPause != 1 {
				t.Fatalf("call 3 got %+v, want Refuse(NoPresentPause, TickedOff=\"\") at pause 1", dec3)
			}
			if IsTickedOffForChangedOutsideCalls(db, nil, mBoot.Name) {
				t.Fatalf("open-test refusal must not tick off earlier-pause recording %s", mBoot.Name)
			}
		})
	}

	t.Run("disallowed_diffs_and_status_only_uuid_in_open_test", func(t *testing.T) {
		db := newStubOutsideWriteDB(sched, models.RunOpen(1), false, true)
		mBootData := makeHTTPMock("boot-data-1", base.Add(2*time.Second), 201, nil, `{"id":1}`)
		mP1Data := makeHTTPMock("p1-data-1", base.Add(18*time.Second), 201, nil, `{"id":2}`)
		dataCohort := []*models.Mock{mBootData, mP1Data}

		mBootHB := makeHTTPMock("boot-hb-1", base.Add(2*time.Second), 200, map[string]string{"ETag": `"v1"`}, `{"ok":true}`)
		mP1HB := makeHTTPMock("p1-hb-1", base.Add(18*time.Second), 200, map[string]string{"ETag": `"v2"`}, `{"ok":true}`)
		mBootHB.Spec.HTTPReq = &models.HTTPReq{Method: models.Method("PUT")}
		mP1HB.Spec.HTTPReq = &models.HTTPReq{Method: models.Method("PUT")}
		hbCohort := []*models.Mock{mBootHB, mP1HB}

		// Data-bearing new UUID, VerdictDifferent, VerdictUnclear, and mixed
		// (time+UUID on data-bearing) MUST refuse without ticking off.
		for _, tc := range []struct {
			name  string
			diffs []OutsideWriteDiff
			cands []*models.Mock
		}{
			{"new_uuid_data_bearing", []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindUUID}}, dataCohort},
			{"different_single_recording", []OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}}, []*models.Mock{mP1HB}},
			{"unclear", []OutsideWriteDiff{{Verdict: dynamicval.VerdictUnclear}}, hbCohort},
			{"mixed_time_and_uuid_data", []OutsideWriteDiff{
				{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp},
				{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindUUID},
			}, dataCohort},
		} {
			req := OutsideChangedCallRequest[*models.Mock]{
				ShapeKey: "http:PUT:/open-test-disallowed-" + tc.name,
				Diffs:    tc.diffs,
				MockOf:   func(m *models.Mock) *models.Mock { return m },
				Fits:     func(*models.Mock) bool { return true },
			}
			dec := DecideInOpenTestOutsideChangedCall(db, req, tc.cands)
			if dec.Action != OutsidePauseRefuse || dec.Reason != OutsidePauseRefuseInOpenTestDisallowed || dec.TickedOff != "" || dec.CurrentPause != 1 {
				t.Fatalf("%s slice got %+v, want Refuse(InOpenTestDisallowed, TickedOff=\"\", CurrentPause=1)", tc.name, dec)
			}
			decS, err := DecideInOpenTestOutsideChangedCallStream(db, req, func(add func(*models.Mock)) error {
				for _, mk := range tc.cands {
					add(mk)
				}
				return nil
			})
			if err != nil || decS.Action != OutsidePauseRefuse || decS.Reason != OutsidePauseRefuseInOpenTestDisallowed {
				t.Fatalf("%s stream got dec=%+v err=%v, want Refuse(InOpenTestDisallowed)", tc.name, decS, err)
			}
			if IsTickedOffForChangedOutsideCalls(db, nil, mBootData.Name) {
				t.Fatalf("%s must not tick off %s", tc.name, mBootData.Name)
			}
		}

		// Status-only write (no data, rising ETag) with a new UUID stays AsToday;
		// single-recording write with a new UUID stays FallbackReleased.
		uuidReq := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey: "http:PUT:/open-test-hb-uuid",
			Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindUUID}},
			MockOf:   func(m *models.Mock) *models.Mock { return m },
			Fits:     func(*models.Mock) bool { return true },
		}
		if dec := DecideInOpenTestOutsideChangedCall(db, uuidReq, hbCohort); dec.Action != OutsidePauseAsToday || dec.AnswersHasData {
			t.Fatalf("status-only heartbeat with new UUID got %+v, want AsToday(AnswersHasData=false)", dec)
		}
		singleUUIDReq := uuidReq
		singleUUIDReq.ShapeKey = "http:PUT:/open-test-single-uuid"
		if dec := DecideInOpenTestOutsideChangedCall(db, singleUUIDReq, []*models.Mock{mP1Data}); dec.Action != OutsidePauseFallbackReleased {
			t.Fatalf("single-recording write with new UUID got %+v, want FallbackReleased", dec)
		}

		// Empty candidates in BOTH slice and stream variants return AsToday (even for VerdictDifferent).
		emptyReq := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey: "http:PUT:/open-test-empty",
			Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}},
			MockOf:   func(m *models.Mock) *models.Mock { return m },
			Fits:     func(*models.Mock) bool { return true },
		}
		if dec := DecideInOpenTestOutsideChangedCall(db, emptyReq, nil); dec.Action != OutsidePauseAsToday {
			t.Fatalf("empty slice got %+v, want AsToday", dec)
		}
		if decS, err := DecideInOpenTestOutsideChangedCallStream(db, emptyReq, func(func(*models.Mock)) error { return nil }); err != nil || decS.Action != OutsidePauseAsToday {
			t.Fatalf("empty stream got dec=%+v err=%v, want AsToday", decS, err)
		}
	})

	t.Run("equal_nodata_and_single_recording_stay_as_released", func(t *testing.T) {
		db := newStubOutsideWriteDB(sched, models.RunOpen(1), false, true)
		m1 := makeHTTPMock("hb-1", base.Add(18*time.Second), 200, map[string]string{"ETag": `"e-1"`}, `{"ok":true}`)
		m2 := makeHTTPMock("hb-2", base.Add(20*time.Second), 200, map[string]string{"ETag": `"e-2"`}, `{"ok":true}`)
		m1.Spec.HTTPReq = &models.HTTPReq{Method: models.Method("PUT")}
		m2.Spec.HTTPReq = &models.HTTPReq{Method: models.Method("PUT")}
		db.markUsed(m1.Name)
		db.markUsed(m2.Name)

		// Equal call (empty Diffs) -> AsToday.
		eqReq := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey: "http:PUT:/hb-eq",
			MockOf:   func(m *models.Mock) *models.Mock { return m },
			Fits:     func(*models.Mock) bool { return true },
		}
		if dec := DecideInOpenTestOutsideChangedCall(db, eqReq, []*models.Mock{m1, m2}); dec.Action != OutsidePauseAsToday {
			t.Fatalf("equal call got %+v, want AsToday", dec)
		}

		// No-data heartbeat (distinct ETags on PUT) with moved timestamp -> AsToday.
		hbReq := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey: "http:PUT:/hb-nodata",
			Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}},
			MockOf:   func(m *models.Mock) *models.Mock { return m },
			Fits:     func(*models.Mock) bool { return true },
		}
		if dec := DecideInOpenTestOutsideChangedCall(db, hbReq, []*models.Mock{m1, m2}); dec.Action != OutsidePauseAsToday || dec.AnswersHasData {
			t.Fatalf("heartbeat no-data got %+v, want AsToday(AnswersHasData=false)", dec)
		}

		// Single recording -> FallbackReleased.
		oneReq := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey: "http:PUT:/single-rec",
			Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}},
			MockOf:   func(m *models.Mock) *models.Mock { return m },
			Fits:     func(*models.Mock) bool { return true },
		}
		if dec := DecideInOpenTestOutsideChangedCall(db, oneReq, []*models.Mock{m1}); dec.Action != OutsidePauseFallbackReleased {
			t.Fatalf("single recording got %+v, want FallbackReleased", dec)
		}
	})

	t.Run("unowned_worker_inside_open_test_window_is_present_not_later_pause", func(t *testing.T) {
		db := newStubOutsideWriteDB(sched, models.RunOpen(1), false, true)
		// Test 2 window is [25s, 30s]. Unowned worker mock at 27s sits inside
		// Test 2's window (present); mock at 34s sits in Pause 2 (later, never stolen).
		mInWin := makeHTTPMock("worker-in-t2", base.Add(27*time.Second), 201, nil, `{"id":10}`)
		mP2 := makeHTTPMock("worker-p2", base.Add(34*time.Second), 201, nil, `{"id":11}`)
		req := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey: "http:POST:/worker-in-open-window",
			Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}},
			MockOf:   func(m *models.Mock) *models.Mock { return m },
			Fits:     func(*models.Mock) bool { return true },
		}

		dec1 := DecideInOpenTestOutsideChangedCall(db, req, []*models.Mock{mInWin, mP2})
		if dec1.Action != OutsidePauseServe || dec1.Mock != mInWin || dec1.CurrentPause != 1 {
			t.Fatalf("unowned worker inside open test window got %+v, want Serve(worker-in-t2)", dec1)
		}
		db.markUsed(mInWin.Name)

		dec2 := DecideInOpenTestOutsideChangedCall(db, req, []*models.Mock{mInWin, mP2})
		if dec2.Action != OutsidePauseRefuse || dec2.Reason != OutsidePauseRefuseNoPresentPause {
			t.Fatalf("second call must refuse rather than stealing Pause 2 mock: got %+v", dec2)
		}
	})

	t.Run("unowned_worker_inside_overlapping_parallel_test_window_is_present", func(t *testing.T) {
		overlapSched := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
			{TestCase: "test-A", Start: base.Add(25 * time.Second), End: base.Add(35 * time.Second)},
			{TestCase: "test-B", Start: base.Add(28 * time.Second), End: base.Add(38 * time.Second)},
		})
		// test-A (index 1, [25s, 35s]) is open; worker mock recorded at 30s lies
		// inside test-A's window even though test-B started at 28s (RecordingPauseIndex == 3).
		db := newStubOutsideWriteDB(overlapSched, models.RunOpen(1), false, true)
		mOverlap := makeHTTPMock("worker-in-overlap-tA", base.Add(30*time.Second), 201, nil, `{"id":20}`)
		mAfter := makeHTTPMock("worker-after-tA", base.Add(37*time.Second), 201, nil, `{"id":21}`)
		req := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey: "http:POST:/worker-overlap-window",
			Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}},
			MockOf:   func(m *models.Mock) *models.Mock { return m },
			Fits:     func(*models.Mock) bool { return true },
		}

		dec1 := DecideInOpenTestOutsideChangedCall(db, req, []*models.Mock{mOverlap, mAfter})
		if dec1.Action != OutsidePauseServe || dec1.Mock != mOverlap {
			t.Fatalf("overlap worker inside test-A window got %+v, want Serve(worker-in-overlap-tA)", dec1)
		}
		db.markUsed(mOverlap.Name)
		dec2 := DecideInOpenTestOutsideChangedCall(db, req, []*models.Mock{mOverlap, mAfter})
		if dec2.Action != OutsidePauseRefuse || dec2.Reason != OutsidePauseRefuseNoPresentPause {
			t.Fatalf("after test-A window mock must not be stolen: got %+v", dec2)
		}
	})
}

func TestOutsideServerReceiptRegistry_AllProtocolsAndDataPreserved(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
	})
	db := newStubOutsideWriteDB(sched, models.RunEnd(0), true, true)
	timeDiff := []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}}

	// Verify registry inspection helpers expose canonical receipt fields.
	for _, check := range []struct {
		kind  OutsideAnswerKind
		field string
		want  bool
	}{
		{OutsideAnswerKindMemcached, "cas", true},
		{OutsideAnswerKindMemcached, "body", false},
		{OutsideAnswerKindCouchbase, "mutation_token", true},
		{OutsideAnswerKindZooKeeper, "zxid", true},
		{OutsideAnswerKindZooKeeper, "version", true},
		{OutsideAnswerKindZooKeeper, "mtime", true},
		{OutsideAnswerKindZooKeeper, "path", false},
		{OutsideAnswerKindAerospike, "generation", true},
		{OutsideAnswerKindAerospike, "bins", false},
		{OutsideAnswerKindKafka, "offset", true},
		{OutsideAnswerKindSQS, "MessageId", true},
		{OutsideAnswerKindSQS, "SequenceNumber", true},
		{OutsideAnswerKindPulsar, "message_id", true},
		{OutsideAnswerKindMongo, "operationTime", true},
		{OutsideAnswerKindMongo, "$clusterTime", true},
		{OutsideAnswerKindHTTP, "ETag", true},
		{OutsideAnswerKindHTTP, "Last-Modified", true},
		{OutsideAnswerKindRedis, "stream_id", false},
		{OutsideAnswerKindMySQL, "insert_id", false},
		{OutsideAnswerKindPostgres, "id", false},
	} {
		if got := IsOutsideServerReceiptField(check.kind, check.field); got != check.want {
			t.Fatalf("IsOutsideServerReceiptField(%q, %q) = %v, want %v", check.kind, check.field, got, check.want)
		}
	}
	if len(OutsideServerReceiptFields(OutsideAnswerKindZooKeeper)) == 0 {
		t.Fatal("expected non-empty OutsideServerReceiptFields for zookeeper")
	}

	// 1. Structured AnswerFields heartbeats with RISING server receipts per recording -> AsToday (no data).
	type fieldsCase struct {
		name string
		kind OutsideAnswerKind
		f1   map[string]any
		f2   map[string]any
	}
	for _, tc := range []fieldsCase{
		{
			name: "memcached_rising_cas",
			kind: OutsideAnswerKindMemcached,
			f1:   map[string]any{"opcode": 1, "status": 0, "cas": uint64(1001), "opaque": uint32(11), "body": ""},
			f2:   map[string]any{"opcode": 1, "status": 0, "cas": uint64(1002), "opaque": uint32(12), "body": ""},
		},
		{
			name: "couchbase_rising_cas_and_mutation_token",
			kind: OutsideAnswerKindCouchbase,
			f1:   map[string]any{"opcode": 1, "status": 0, "cas": uint64(2001), "opaque": uint32(1), "vbucket_uuid": uint64(99), "seqno": uint64(501), "body": ""},
			f2:   map[string]any{"opcode": 1, "status": 0, "cas": uint64(2002), "opaque": uint32(2), "vbucket_uuid": uint64(99), "seqno": uint64(502), "body": ""},
		},
		{
			name: "zookeeper_rising_zxid_and_stat_versions_times",
			kind: OutsideAnswerKindZooKeeper,
			f1: map[string]any{
				"err": 0, "zxid": int64(5099), "xid": int32(1),
				"stat": map[string]any{"czxid": int64(5001), "mzxid": int64(5099), "ctime": int64(1700000001000), "mtime": int64(1700000010000), "version": int32(1), "cversion": int32(0), "aversion": int32(0), "ephemeralOwner": int64(111)},
			},
			f2: map[string]any{
				"err": 0, "zxid": int64(5100), "xid": int32(2),
				"stat": map[string]any{"czxid": int64(5001), "mzxid": int64(5100), "ctime": int64(1700000001000), "mtime": int64(1700000020000), "version": int32(2), "cversion": int32(0), "aversion": int32(0), "ephemeralOwner": int64(222)},
			},
		},
		{
			name: "aerospike_rising_generation_and_expiration",
			kind: OutsideAnswerKindAerospike,
			f1:   map[string]any{"result_code": 0, "generation": uint16(1), "expiration": uint32(420000001)},
			f2:   map[string]any{"result_code": 0, "generation": uint16(2), "expiration": uint32(420000005)},
		},
		{
			name: "kafka_rising_produce_offset",
			kind: OutsideAnswerKindKafka,
			f1:   map[string]any{"error_code": 0, "offset": int64(1001), "base_offset": int64(1001), "log_append_time": int64(1700000001), "correlation_id": int32(7)},
			f2:   map[string]any{"error_code": 0, "offset": int64(1002), "base_offset": int64(1002), "log_append_time": int64(1700000005), "correlation_id": int32(8)},
		},
		{
			name: "pulsar_rising_message_id",
			kind: OutsideAnswerKindPulsar,
			f1:   map[string]any{"message_id": "10:1", "ledger_id": uint64(10), "entry_id": uint64(1), "sequence_id": uint64(1), "request_id": uint64(1)},
			f2:   map[string]any{"message_id": "10:2", "ledger_id": uint64(10), "entry_id": uint64(2), "sequence_id": uint64(2), "request_id": uint64(2)},
		},
	} {
		t.Run("receipt_nodata_"+tc.name, func(t *testing.T) {
			m1 := makeGenericMock(tc.name+"-1", base.Add(16*time.Second), "ack1")
			m2 := makeGenericMock(tc.name+"-2", base.Add(18*time.Second), "ack2")
			db.markUsed(m1.Name)
			db.markUsed(m2.Name)
			fieldsByName := map[string]map[string]any{m1.Name: tc.f1, m2.Name: tc.f2}
			req := OutsideChangedCallRequest[*models.Mock]{
				ShapeKey:     "receipt:" + tc.name,
				AnswerKind:   tc.kind,
				Diffs:        timeDiff,
				MockOf:       func(m *models.Mock) *models.Mock { return m },
				AnswerFields: func(m *models.Mock) map[string]any { return fieldsByName[m.Name] },
				Fits:         func(*models.Mock) bool { return true },
			}
			dec := DecideOutsideChangedCall(db, req, []*models.Mock{m1, m2})
			if dec.Action != OutsidePauseAsToday || dec.AnswersHasData {
				t.Fatalf("%s got %+v, want AsToday(AnswersHasData=false)", tc.name, dec)
			}
		})
	}

	// 2. SQS over HTTP (XML and JSON) with rising MessageId / SequenceNumber / RequestId -> AsToday.
	t.Run("sqs_xml_and_json_rising_receipts_nodata", func(t *testing.T) {
		xml1 := `<SendMessageResponse><SendMessageResult><MD5OfMessageBody>aaaa</MD5OfMessageBody><MessageId>msg-0001</MessageId><SequenceNumber>10001</SequenceNumber></SendMessageResult><ResponseMetadata><RequestId>req-1</RequestId></ResponseMetadata></SendMessageResponse>`
		xml2 := `<SendMessageResponse><SendMessageResult><MD5OfMessageBody>bbbb</MD5OfMessageBody><MessageId>msg-0002</MessageId><SequenceNumber>10002</SequenceNumber></SendMessageResult><ResponseMetadata><RequestId>req-2</RequestId></ResponseMetadata></SendMessageResponse>`
		m1 := makeHTTPMock("sqs-xml-1", base.Add(16*time.Second), 200, map[string]string{"x-amzn-requestid": "req-1"}, xml1)
		m2 := makeHTTPMock("sqs-xml-2", base.Add(18*time.Second), 200, map[string]string{"x-amzn-requestid": "req-2"}, xml2)
		db.markUsed(m1.Name)
		db.markUsed(m2.Name)
		req := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey:   "sqs:SendMessage:xml",
			AnswerKind: OutsideAnswerKindSQS,
			Diffs:      timeDiff,
			MockOf:     func(m *models.Mock) *models.Mock { return m },
			Fits:       func(*models.Mock) bool { return true },
		}
		if dec := DecideOutsideChangedCall(db, req, []*models.Mock{m1, m2}); dec.Action != OutsidePauseAsToday || dec.AnswersHasData {
			t.Fatalf("SQS XML rising receipts got %+v, want AsToday(AnswersHasData=false)", dec)
		}

		j1 := makeHTTPMock("sqs-json-1", base.Add(16*time.Second), 200, nil, `{"MessageId":"m-1","SequenceNumber":"9001","MD5OfMessageBody":"111"}`)
		j2 := makeHTTPMock("sqs-json-2", base.Add(18*time.Second), 200, nil, `{"MessageId":"m-2","SequenceNumber":"9002","MD5OfMessageBody":"222"}`)
		db.markUsed(j1.Name)
		db.markUsed(j2.Name)
		reqJ := req
		reqJ.ShapeKey = "sqs:SendMessage:json"
		if dec := DecideOutsideChangedCall(db, reqJ, []*models.Mock{j1, j2}); dec.Action != OutsidePauseAsToday || dec.AnswersHasData {
			t.Fatalf("SQS JSON rising receipts got %+v, want AsToday(AnswersHasData=false)", dec)
		}
	})

	// 3. HTTP PUT ETag + Last-Modified are receipts (no data), while HTTP GET ETag and
	// HTTP JSON body field "age" STAY data!
	t.Run("http_put_etag_nodata_vs_get_etag_and_json_age_data", func(t *testing.T) {
		put1 := makeHTTPMock("put-1", base.Add(16*time.Second), 204, map[string]string{"ETag": `"v1"`, "Last-Modified": "Sun, 27 Dec 2026 10:00:16 GMT"}, "")
		put2 := makeHTTPMock("put-2", base.Add(18*time.Second), 204, map[string]string{"ETag": `"v2"`, "Last-Modified": "Sun, 27 Dec 2026 10:00:18 GMT"}, "")
		put1.Spec.HTTPReq = &models.HTTPReq{Method: models.Method("PUT")}
		put2.Spec.HTTPReq = &models.HTTPReq{Method: models.Method("PUT")}
		db.markUsed(put1.Name)
		db.markUsed(put2.Name)
		putReq := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey: "http:PUT:/lease",
			Diffs:    timeDiff,
			MockOf:   func(m *models.Mock) *models.Mock { return m },
			Fits:     func(*models.Mock) bool { return true },
		}
		if dec := DecideOutsideChangedCall(db, putReq, []*models.Mock{put1, put2}); dec.Action != OutsidePauseAsToday || dec.AnswersHasData {
			t.Fatalf("HTTP PUT rising ETag/Last-Modified got %+v, want AsToday(AnswersHasData=false)", dec)
		}

		// GET with differing ETag must still carry data.
		get1 := makeHTTPMock("get-1", base.Add(16*time.Second), 304, map[string]string{"ETag": `"v1"`}, "")
		get2 := makeHTTPMock("get-2", base.Add(18*time.Second), 304, map[string]string{"ETag": `"v2"`}, "")
		get1.Spec.HTTPReq = &models.HTTPReq{Method: models.Method("GET")}
		get2.Spec.HTTPReq = &models.HTTPReq{Method: models.Method("GET")}
		db.markUsed(get1.Name)
		db.markUsed(get2.Name)
		getReq := putReq
		getReq.ShapeKey = "http:GET:/etag-data"
		if dec := DecideOutsideChangedCall(db, getReq, []*models.Mock{get1, get2}); dec.Action != OutsidePauseRefuse || !dec.AnswersHasData {
			t.Fatalf("HTTP GET differing ETag must carry data: got %+v", dec)
		}

		// HTTP JSON body field named "age" MUST NOT be stripped by HTTP header "Age".
		age1 := makeHTTPMock("age-1", base.Add(16*time.Second), 200, nil, `{"user":"alice","age":25}`)
		age2 := makeHTTPMock("age-2", base.Add(18*time.Second), 200, nil, `{"user":"alice","age":30}`)
		db.markUsed(age1.Name)
		db.markUsed(age2.Name)
		ageReq := putReq
		ageReq.ShapeKey = "http:POST:/user-age"
		if dec := DecideOutsideChangedCall(db, ageReq, []*models.Mock{age1, age2}); dec.Action != OutsidePauseRefuse || !dec.AnswersHasData {
			t.Fatalf("HTTP JSON body field 'age' must carry data: got %+v", dec)
		}

		// Missing HTTPReq (nil) with differing ETag MUST fail closed as data.
		nilReq1 := makeHTTPMock("nilreq-etag-1", base.Add(16*time.Second), 200, map[string]string{"ETag": `"v1"`}, "")
		nilReq2 := makeHTTPMock("nilreq-etag-2", base.Add(18*time.Second), 200, map[string]string{"ETag": `"v2"`}, "")
		db.markUsed(nilReq1.Name)
		db.markUsed(nilReq2.Name)
		nilHTTPReq := putReq
		nilHTTPReq.ShapeKey = "http:nilreq-etag"
		if dec := DecideOutsideChangedCall(db, nilHTTPReq, []*models.Mock{nilReq1, nilReq2}); dec.Action != OutsidePauseRefuse || !dec.AnswersHasData {
			t.Fatalf("nil HTTPReq differing ETag must fail closed as data: got %+v", dec)
		}
	})

	// 4. Real server data MUST stay data (AnswersHasData == true -> Refuse(AllUsed)).
	t.Run("real_data_stays_data", func(t *testing.T) {
		// ZooKeeper sequential node name (even with rising zxid).
		zk1 := makeGenericMock("zk-seq-1", base.Add(16*time.Second), "s1")
		zk2 := makeGenericMock("zk-seq-2", base.Add(18*time.Second), "s2")
		db.markUsed(zk1.Name)
		db.markUsed(zk2.Name)
		zkFields := map[string]map[string]any{
			zk1.Name: {"err": 0, "zxid": int64(6001), "path": "/jobs/job-0000000001"},
			zk2.Name: {"err": 0, "zxid": int64(6002), "path": "/jobs/job-0000000002"},
		}
		zkReq := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey:     "zk:create-seq",
			AnswerKind:   OutsideAnswerKindZooKeeper,
			Diffs:        timeDiff,
			MockOf:       func(m *models.Mock) *models.Mock { return m },
			AnswerFields: func(m *models.Mock) map[string]any { return zkFields[m.Name] },
			Fits:         func(*models.Mock) bool { return true },
		}
		if dec := DecideOutsideChangedCall(db, zkReq, []*models.Mock{zk1, zk2}); dec.Action != OutsidePauseRefuse || !dec.AnswersHasData {
			t.Fatalf("ZooKeeper sequential node path must carry data: got %+v", dec)
		}

		// Aerospike operate returning counter bin (despite rising generation).
		as1 := makeGenericMock("as-bin-1", base.Add(16*time.Second), "a1")
		as2 := makeGenericMock("as-bin-2", base.Add(18*time.Second), "a2")
		db.markUsed(as1.Name)
		db.markUsed(as2.Name)
		asFields := map[string]map[string]any{
			as1.Name: {"result_code": 0, "generation": uint16(1), "bins": map[string]any{"hits": int64(1)}},
			as2.Name: {"result_code": 0, "generation": uint16(2), "bins": map[string]any{"hits": int64(2)}},
		}
		asReq := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey:     "aerospike:operate-counter",
			AnswerKind:   OutsideAnswerKindAerospike,
			Diffs:        timeDiff,
			MockOf:       func(m *models.Mock) *models.Mock { return m },
			AnswerFields: func(m *models.Mock) map[string]any { return asFields[m.Name] },
			Fits:         func(*models.Mock) bool { return true },
		}
		if dec := DecideOutsideChangedCall(db, asReq, []*models.Mock{as1, as2}); dec.Action != OutsidePauseRefuse || !dec.AnswersHasData {
			t.Fatalf("Aerospike counter bin must carry data: got %+v", dec)
		}

		// Memcached INCR counter body (despite rising CAS).
		mc1 := makeGenericMock("mc-incr-1", base.Add(16*time.Second), "m1")
		mc2 := makeGenericMock("mc-incr-2", base.Add(18*time.Second), "m2")
		db.markUsed(mc1.Name)
		db.markUsed(mc2.Name)
		mcFields := map[string]map[string]any{
			mc1.Name: {"opcode": 5, "status": 0, "cas": uint64(101), "body": "1"},
			mc2.Name: {"opcode": 5, "status": 0, "cas": uint64(102), "body": "2"},
		}
		mcReq := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey:     "memcached:incr",
			AnswerKind:   OutsideAnswerKindMemcached,
			Diffs:        timeDiff,
			MockOf:       func(m *models.Mock) *models.Mock { return m },
			AnswerFields: func(m *models.Mock) map[string]any { return mcFields[m.Name] },
			Fits:         func(*models.Mock) bool { return true },
		}
		if dec := DecideOutsideChangedCall(db, mcReq, []*models.Mock{mc1, mc2}); dec.Action != OutsidePauseRefuse || !dec.AnswersHasData {
			t.Fatalf("Memcached INCR body must carry data: got %+v", dec)
		}

		// Redis stream ID and counter stay data.
		rd1 := makeGenericMock("rd-xadd-1", base.Add(16*time.Second), "$15\r\n1798365616000-0\r\n")
		rd2 := makeGenericMock("rd-xadd-2", base.Add(18*time.Second), "$15\r\n1798365618000-0\r\n")
		rd1.Kind, rd2.Kind = models.REDIS, models.REDIS
		db.markUsed(rd1.Name)
		db.markUsed(rd2.Name)
		rdReq := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey: "redis:XADD",
			Diffs:    timeDiff,
			MockOf:   func(m *models.Mock) *models.Mock { return m },
			Fits:     func(*models.Mock) bool { return true },
		}
		if dec := DecideOutsideChangedCall(db, rdReq, []*models.Mock{rd1, rd2}); dec.Action != OutsidePauseRefuse || !dec.AnswersHasData {
			t.Fatalf("Redis stream ID must carry data: got %+v", dec)
		}

		rc1 := makeGenericMock("rd-incr-1", base.Add(16*time.Second), ":1\r\n")
		rc2 := makeGenericMock("rd-incr-2", base.Add(18*time.Second), ":2\r\n")
		rc1.Kind, rc2.Kind = models.REDIS, models.REDIS
		db.markUsed(rc1.Name)
		db.markUsed(rc2.Name)
		rcReq := rdReq
		rcReq.ShapeKey = "redis:INCR"
		if dec := DecideOutsideChangedCall(db, rcReq, []*models.Mock{rc1, rc2}); dec.Action != OutsidePauseRefuse || !dec.AnswersHasData {
			t.Fatalf("Redis counter must carry data: got %+v", dec)
		}

		// SQL insert_id / RETURNING id stays data.
		pg1 := &models.Mock{
			Name: "pg-ret-1",
			Kind: models.PostgresV3,
			Spec: models.MockSpec{
				ReqTimestampMock: base.Add(16 * time.Second),
				PostgresV3: &models.PostgresV3Spec{
					Type: models.PostgresV3TypeQuery,
					Query: &models.PostgresV3QuerySpec{
						Response: &models.PostgresV3Response{
							CommandComplete: "INSERT 0 1",
							RowDescription:  []models.PostgresV3ColumnDescriptor{{Name: "id", TypeOID: 20}},
							Rows:            []models.PostgresV3Cells{{{Value: int64(101)}}},
						},
					},
				},
			},
		}
		pg2 := &models.Mock{
			Name: "pg-ret-2",
			Kind: models.PostgresV3,
			Spec: models.MockSpec{
				ReqTimestampMock: base.Add(18 * time.Second),
				PostgresV3: &models.PostgresV3Spec{
					Type: models.PostgresV3TypeQuery,
					Query: &models.PostgresV3QuerySpec{
						Response: &models.PostgresV3Response{
							CommandComplete: "INSERT 0 1",
							RowDescription:  []models.PostgresV3ColumnDescriptor{{Name: "id", TypeOID: 20}},
							Rows:            []models.PostgresV3Cells{{{Value: int64(102)}}},
						},
					},
				},
			},
		}
		db.markUsed(pg1.Name)
		db.markUsed(pg2.Name)
		pgReq := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey: "pg:INSERT:RETURNING:id",
			Diffs:    timeDiff,
			MockOf:   func(m *models.Mock) *models.Mock { return m },
			Fits:     func(*models.Mock) bool { return true },
		}
		if dec := DecideOutsideChangedCall(db, pgReq, []*models.Mock{pg1, pg2}); dec.Action != OutsidePauseRefuse || !dec.AnswersHasData {
			t.Fatalf("Postgres RETURNING id must carry data: got %+v", dec)
		}

		// AnswerFields returning nil fails safe as carrying data.
		nilReq := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey:     "zk:nil-fields",
			AnswerKind:   OutsideAnswerKindZooKeeper,
			Diffs:        timeDiff,
			MockOf:       func(m *models.Mock) *models.Mock { return m },
			AnswerFields: func(*models.Mock) map[string]any { return nil },
			Fits:         func(*models.Mock) bool { return true },
		}
		if dec := DecideOutsideChangedCall(db, nilReq, []*models.Mock{zk1, zk2}); dec.Action != OutsidePauseRefuse || !dec.AnswersHasData {
			t.Fatalf("nil AnswerFields must fail safe as carrying data: got %+v", dec)
		}

		// User-data fields inside nested containers and embedded []byte MUST NOT be
		// stripped even when their key name matches a protocol server receipt.
		asBin1 := makeGenericMock("as-userttl-1", base.Add(16*time.Second), "u1")
		asBin2 := makeGenericMock("as-userttl-2", base.Add(18*time.Second), "u2")
		db.markUsed(asBin1.Name)
		db.markUsed(asBin2.Name)
		asUserTTLFields := map[string]map[string]any{
			asBin1.Name: {"result_code": 0, "generation": uint16(1), "bins": map[string]any{"ttl": 60}},
			asBin2.Name: {"result_code": 0, "generation": uint16(2), "bins": map[string]any{"ttl": 3600}},
		}
		asUserTTLReq := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey:     "aerospike:user-bin-ttl",
			AnswerKind:   OutsideAnswerKindAerospike,
			Diffs:        timeDiff,
			MockOf:       func(m *models.Mock) *models.Mock { return m },
			AnswerFields: func(m *models.Mock) map[string]any { return asUserTTLFields[m.Name] },
			Fits:         func(*models.Mock) bool { return true },
		}
		if dec := DecideOutsideChangedCall(db, asUserTTLReq, []*models.Mock{asBin1, asBin2}); dec.Action != OutsidePauseRefuse || !dec.AnswersHasData {
			t.Fatalf("Aerospike user bin named 'ttl' must stay data: got %+v", dec)
		}

		zkData1 := makeGenericMock("zk-userdata-1", base.Add(16*time.Second), "d1")
		zkData2 := makeGenericMock("zk-userdata-2", base.Add(18*time.Second), "d2")
		db.markUsed(zkData1.Name)
		db.markUsed(zkData2.Name)
		zkUserDataFields := map[string]map[string]any{
			zkData1.Name: {"err": 0, "zxid": int64(7001), "data": []byte(`{"version":1}`)},
			zkData2.Name: {"err": 0, "zxid": int64(7002), "data": []byte(`{"version":2}`)},
		}
		zkUserDataReq := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey:     "zk:user-data-version",
			AnswerKind:   OutsideAnswerKindZooKeeper,
			Diffs:        timeDiff,
			MockOf:       func(m *models.Mock) *models.Mock { return m },
			AnswerFields: func(m *models.Mock) map[string]any { return zkUserDataFields[m.Name] },
			Fits:         func(*models.Mock) bool { return true },
		}
		if dec := DecideOutsideChangedCall(db, zkUserDataReq, []*models.Mock{zkData1, zkData2}); dec.Action != OutsidePauseRefuse || !dec.AnswersHasData {
			t.Fatalf("ZooKeeper znode JSON data 'version' must stay data: got %+v", dec)
		}

		mcBody1 := makeGenericMock("mc-userbody-1", base.Add(16*time.Second), "b1")
		mcBody2 := makeGenericMock("mc-userbody-2", base.Add(18*time.Second), "b2")
		db.markUsed(mcBody1.Name)
		db.markUsed(mcBody2.Name)
		mcUserBodyFields := map[string]map[string]any{
			mcBody1.Name: {"opcode": 1, "status": 0, "cas": uint64(101), "body": []byte(`{"cas":1}`)},
			mcBody2.Name: {"opcode": 1, "status": 0, "cas": uint64(102), "body": []byte(`{"cas":2}`)},
		}
		mcUserBodyReq := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey:     "memcached:user-body-cas",
			AnswerKind:   OutsideAnswerKindMemcached,
			Diffs:        timeDiff,
			MockOf:       func(m *models.Mock) *models.Mock { return m },
			AnswerFields: func(m *models.Mock) map[string]any { return mcUserBodyFields[m.Name] },
			Fits:         func(*models.Mock) bool { return true },
		}
		if dec := DecideOutsideChangedCall(db, mcUserBodyReq, []*models.Mock{mcBody1, mcBody2}); dec.Action != OutsidePauseRefuse || !dec.AnswersHasData {
			t.Fatalf("Memcached JSON body field 'cas' must stay data: got %+v", dec)
		}

		// gRPC trailers (grpc-status) differing MUST count as data.
		gt1 := &models.Mock{
			Name: "grpc-tr-1",
			Kind: models.GRPC_EXPORT,
			Spec: models.MockSpec{
				ReqTimestampMock: base.Add(16 * time.Second),
				GRPCResp: &models.GrpcResp{
					Body:     models.GrpcLengthPrefixedMessage{DecodedData: `{"ok":true}`},
					Trailers: models.GrpcHeaders{OrdinaryHeaders: map[string]string{"grpc-status": "0"}},
				},
			},
		}
		gt2 := &models.Mock{
			Name: "grpc-tr-2",
			Kind: models.GRPC_EXPORT,
			Spec: models.MockSpec{
				ReqTimestampMock: base.Add(18 * time.Second),
				GRPCResp: &models.GrpcResp{
					Body:     models.GrpcLengthPrefixedMessage{DecodedData: `{"ok":true}`},
					Trailers: models.GrpcHeaders{OrdinaryHeaders: map[string]string{"grpc-status": "13"}},
				},
			},
		}
		db.markUsed(gt1.Name)
		db.markUsed(gt2.Name)
		gtReq := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey: "grpc:trailers-status",
			Diffs:    timeDiff,
			MockOf:   func(m *models.Mock) *models.Mock { return m },
			Fits:     func(*models.Mock) bool { return true },
		}
		if dec := DecideOutsideChangedCall(db, gtReq, []*models.Mock{gt1, gt2}); dec.Action != OutsidePauseRefuse || !dec.AnswersHasData {
			t.Fatalf("gRPC differing grpc-status trailer must count as data: got %+v", dec)
		}
	})
}

func TestDecideOutsideChangedCallStreamWithFallback_MidStreamClaimFlipRetries(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	t1Start := base.Add(1 * time.Minute)
	t1End := base.Add(2 * time.Minute)
	sched := models.NewWindowSchedule([]models.TestWindow{{TestCase: "t1", Start: t1Start, End: t1End}})
	diffDiff := []OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}}
	timeDiff := []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}}
	plainOKFields := func(*models.Mock) map[string]any { return map[string]any{"status": 0} }
	betterByUnusedThenTime := func(isUsed func(*models.Mock) bool) func(a, b *models.Mock) bool {
		return func(a, b *models.Mock) bool {
			au, bu := isUsed(a), isUsed(b)
			if au != bu {
				return !au
			}
			if !au {
				return a.Spec.ReqTimestampMock.Before(b.Spec.ReqTimestampMock)
			}
			return b.Spec.ReqTimestampMock.Before(a.Spec.ReqTimestampMock)
		}
	}

	t.Run("mid_stream_flip_as_today_claims_next_unused", func(t *testing.T) {
		// Reproduces the exact skipMark race on OutsidePauseAsToday: r0 is
		// unused when streamed, then another caller claims r0 mid-stream before
		// AdmitAndMark runs.
		db := newStubOutsideWriteDB(sched, 0, true, true)
		cl := NewOutsidePauseClaimSet(&struct{}{})
		r0 := makeGenericMock("ast-0", base.Add(10*time.Millisecond), "")
		r1 := makeGenericMock("ast-1", base.Add(20*time.Millisecond), "")
		isUsed := func(m *models.Mock) bool { return cl.IsClaimed(db, m.Name) || db.IsRecordingUsed(m) }
		req := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey:     "shape:ast",
			AnswerKind:   OutsideAnswerKindAerospike,
			Diffs:        diffDiff,
			MockOf:       func(m *models.Mock) *models.Mock { return m },
			IsUsed:       isUsed,
			Fits:         func(*models.Mock) bool { return false },
			AnswerFields: plainOKFields,
		}
		var admitCalls int
		fb := OutsideReleasedFallback[*models.Mock]{
			Better: betterByUnusedThenTime(isUsed),
			AdmitAndMark: func(dec OutsidePauseDecision[*models.Mock]) bool {
				admitCalls++
				if dec.Mock == nil || !cl.TryClaim(db, dec.Mock.Name) {
					return false
				}
				db.markUsed(dec.Mock.Name)
				return true
			},
		}
		passes := 0
		dec, err := DecideOutsideChangedCallStreamWithFallback(db, false, req, fb, func(add func(*models.Mock)) error {
			passes++
			add(r0)
			add(r1)
			if passes == 1 {
				// Simulate another concurrent caller claiming r0 mid-stream.
				cl.TryClaim(db, r0.Name)
				db.markUsed(r0.Name)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if dec.Mock == nil || dec.Mock.Name != r1.Name {
			t.Fatalf("loser duplicated mid-stream claimed r0 instead of claiming r1: got=%v passes=%d admitCalls=%d", dec.Mock, passes, admitCalls)
		}
		if admitCalls != 1 {
			t.Fatalf("expected claim of r1 via AdmitAndMark: passes=%d admitCalls=%d", passes, admitCalls)
		}
	})

	t.Run("mid_stream_flip_fallback_released_fits_claims_next_unused", func(t *testing.T) {
		db := newStubOutsideWriteDB(sched, 1, true, true)
		cl := NewOutsidePauseClaimSet(&struct{}{})
		p1a := makeGenericMock("fb-p1-0", t1End.Add(10*time.Millisecond), "")
		p1b := makeGenericMock("fb-p1-1", t1End.Add(20*time.Millisecond), "")
		isUsed := func(m *models.Mock) bool { return cl.IsClaimed(db, m.Name) || db.IsRecordingUsed(m) }
		req := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey:     "shape:fb",
			AnswerKind:   OutsideAnswerKindAerospike,
			Diffs:        timeDiff,
			MockOf:       func(m *models.Mock) *models.Mock { return m },
			IsUsed:       isUsed,
			Fits:         func(*models.Mock) bool { return true },
			AnswerFields: plainOKFields,
		}
		var admitCalls int
		fb := OutsideReleasedFallback[*models.Mock]{
			Better: betterByUnusedThenTime(isUsed),
			AdmitAndMark: func(dec OutsidePauseDecision[*models.Mock]) bool {
				admitCalls++
				if dec.Mock == nil || !cl.TryClaim(db, dec.Mock.Name) {
					return false
				}
				db.markUsed(dec.Mock.Name)
				return true
			},
		}
		passes := 0
		dec, err := DecideOutsideChangedCallStreamWithFallback(db, false, req, fb, func(add func(*models.Mock)) error {
			passes++
			add(p1a)
			add(p1b)
			if passes == 1 {
				cl.TryClaim(db, p1a.Name)
				db.markUsed(p1a.Name)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if dec.Mock == nil || dec.Mock.Name != p1b.Name {
			t.Fatalf("FallbackReleased loser duplicated p1a instead of claiming p1b: got=%v passes=%d admitCalls=%d", dec.Mock, passes, admitCalls)
		}
	})

	t.Run("mid_stream_flip_8_concurrent_callers_exhaust_then_repeat", func(t *testing.T) {
		for _, copies := range []int{8, 2, 36} {
			t.Run(fmt.Sprintf("copies_%d", copies), func(t *testing.T) {
				db := newStubOutsideWriteDB(sched, 0, true, true)
				cl := NewOutsidePauseClaimSet(&struct{}{})
				recs := make([]*models.Mock, copies)
				for i := 0; i < copies; i++ {
					recs[i] = makeGenericMock(fmt.Sprintf("c%d-%02d", copies, i), base.Add(time.Duration(10+i*5)*time.Millisecond), "")
				}
				callers := 8
				if copies > callers {
					callers = copies
				}
				var pass0Ready atomic.Int32
				allSawPass0 := make(chan struct{})
				picked := make([]string, callers)
				var wg sync.WaitGroup
				for c := 0; c < callers; c++ {
					wg.Add(1)
					go func(idx int) {
						defer wg.Done()
						isUsed := func(m *models.Mock) bool { return cl.IsClaimed(db, m.Name) || db.IsRecordingUsed(m) }
						req := OutsideChangedCallRequest[*models.Mock]{
							ShapeKey:     fmt.Sprintf("shape:conc-%d", copies),
							AnswerKind:   OutsideAnswerKindAerospike,
							Diffs:        diffDiff,
							MockOf:       func(m *models.Mock) *models.Mock { return m },
							IsUsed:       isUsed,
							Fits:         func(*models.Mock) bool { return false },
							AnswerFields: plainOKFields,
						}
						fb := OutsideReleasedFallback[*models.Mock]{
							Better: betterByUnusedThenTime(isUsed),
							AdmitAndMark: func(dec OutsidePauseDecision[*models.Mock]) bool {
								if dec.Mock == nil || !cl.TryClaim(db, dec.Mock.Name) {
									return false
								}
								db.markUsed(dec.Mock.Name)
								return true
							},
						}
						firstPass := true
						dec, err := DecideOutsideChangedCallStreamWithFallback(db, false, req, fb, func(add func(*models.Mock)) error {
							for _, r := range recs {
								add(r)
							}
							if firstPass {
								firstPass = false
								if pass0Ready.Add(1) == int32(callers) {
									close(allSawPass0)
								}
								<-allSawPass0
							}
							return nil
						})
						if err != nil || dec.Mock == nil {
							return
						}
						picked[idx] = dec.Mock.Name
					}(c)
				}
				wg.Wait()
				seen := make(map[string]int, copies)
				for i, nm := range picked {
					if nm == "" {
						t.Fatalf("copies=%d caller %d refused: picked=%v", copies, i, picked)
					}
					seen[nm]++
				}
				for _, r := range recs {
					if seen[r.Name] == 0 {
						t.Fatalf("copies=%d unused recording %s was never claimed among %d concurrent callers: picked=%v", copies, r.Name, callers, picked)
					}
				}
			})
		}
	})

	t.Run("already_used_before_stream_repeats_in_single_pass", func(t *testing.T) {
		db := newStubOutsideWriteDB(sched, 0, true, true)
		r0 := makeGenericMock("rep-0", base.Add(10*time.Millisecond), "")
		r1 := makeGenericMock("rep-1", base.Add(20*time.Millisecond), "")
		db.markUsed(r0.Name)
		db.markUsed(r1.Name)
		isUsed := func(m *models.Mock) bool { return db.IsRecordingUsed(m) }
		req := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey:     "shape:repeat-once",
			AnswerKind:   OutsideAnswerKindAerospike,
			Diffs:        diffDiff,
			MockOf:       func(m *models.Mock) *models.Mock { return m },
			IsUsed:       isUsed,
			Fits:         func(*models.Mock) bool { return false },
			AnswerFields: plainOKFields,
		}
		var admitCalls int
		fb := OutsideReleasedFallback[*models.Mock]{
			Better: betterByUnusedThenTime(isUsed),
			AdmitAndMark: func(OutsidePauseDecision[*models.Mock]) bool {
				admitCalls++
				return true
			},
		}
		passes := 0
		dec, err := DecideOutsideChangedCallStreamWithFallback(db, false, req, fb, func(add func(*models.Mock)) error {
			passes++
			add(r0)
			add(r1)
			return nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if dec.Mock == nil || dec.Mock.Name != r1.Name || passes != 1 || admitCalls != 0 {
			t.Fatalf("expected single-pass repeat of r1 without AdmitAndMark: mock=%v passes=%d admitCalls=%d", dec.Mock, passes, admitCalls)
		}
	})

	t.Run("fitting_exhausted_with_non_fitting_fillers_never_steals_filler", func(t *testing.T) {
		for _, copies := range []int{1, 2} {
			t.Run(fmt.Sprintf("copies_%d", copies), func(t *testing.T) {
				db := newStubOutsideWriteDB(sched, 0, true, true)
				cl := NewOutsidePauseClaimSet(&struct{}{})
				fitSet := make(map[string]bool, copies)
				recs := make([]*models.Mock, 0, copies+200)
				for i := 0; i < copies; i++ {
					name := fmt.Sprintf("fit-%02d", i)
					fitSet[name] = true
					recs = append(recs, makeGenericMock(name, base.Add(time.Duration(10+i*5)*time.Millisecond), ""))
				}
				for i := 0; i < 200; i++ {
					recs = append(recs, makeGenericMock(fmt.Sprintf("filler-%03d", i), base.Add(time.Duration(100+i)*time.Millisecond), ""))
				}
				const callers = 8
				var pass0Ready atomic.Int32
				allSawPass0 := make(chan struct{})
				picked := make([]string, callers)
				var wg sync.WaitGroup
				for c := 0; c < callers; c++ {
					wg.Add(1)
					go func(idx int) {
						defer wg.Done()
						isUsed := func(m *models.Mock) bool { return cl.IsClaimed(db, m.Name) || db.IsRecordingUsed(m) }
						tierOf := func(m *models.Mock) int {
							f := fitSet[m.Name]
							u := isUsed(m)
							switch {
							case f && !u:
								return 0
							case f && u:
								return 1
							case !u:
								return 2
							default:
								return 3
							}
						}
						req := OutsideChangedCallRequest[*models.Mock]{
							ShapeKey:     fmt.Sprintf("shape:fit-filler-%d", copies),
							AnswerKind:   OutsideAnswerKindAerospike,
							Diffs:        diffDiff,
							MockOf:       func(m *models.Mock) *models.Mock { return m },
							IsUsed:       isUsed,
							Fits:         func(m *models.Mock) bool { return fitSet[m.Name] },
							AnswerFields: plainOKFields,
						}
						fb := OutsideReleasedFallback[*models.Mock]{
							Better: func(cand, best *models.Mock) bool {
								ct, bt := tierOf(cand), tierOf(best)
								if ct != bt {
									return ct < bt
								}
								if ct == 1 || ct == 3 {
									return cand.Spec.ReqTimestampMock.After(best.Spec.ReqTimestampMock)
								}
								return cand.Spec.ReqTimestampMock.Before(best.Spec.ReqTimestampMock)
							},
							AdmitAndMark: func(dec OutsidePauseDecision[*models.Mock]) bool {
								if dec.Mock == nil || !cl.TryClaim(db, dec.Mock.Name) {
									return false
								}
								db.markUsed(dec.Mock.Name)
								return true
							},
						}
						firstPass := true
						dec, err := DecideOutsideChangedCallStreamWithFallback(db, false, req, fb, func(add func(*models.Mock)) error {
							for _, r := range recs {
								add(r)
							}
							if firstPass {
								firstPass = false
								if pass0Ready.Add(1) == int32(callers) {
									close(allSawPass0)
								}
								<-allSawPass0
							}
							return nil
						})
						if err != nil || dec.Mock == nil {
							return
						}
						picked[idx] = dec.Mock.Name
					}(c)
				}
				wg.Wait()
				seen := make(map[string]int, copies)
				for i, nm := range picked {
					if !fitSet[nm] {
						t.Fatalf("copies=%d caller %d stole non-fitting filler %q: picked=%v", copies, i, nm, picked)
					}
					seen[nm]++
				}
				for name := range fitSet {
					if seen[name] == 0 {
						t.Fatalf("copies=%d fitting recording %s was never claimed among %d concurrent callers: picked=%v", copies, name, callers, picked)
					}
				}
			})
		}
	})

	t.Run("filler_before_used_fitting_repeats_fitting_without_stealing_filler", func(t *testing.T) {
		db := newStubOutsideWriteDB(sched, 0, true, true)
		filler0 := makeGenericMock("filler-000", base.Add(10*time.Millisecond), "")
		filler1 := makeGenericMock("filler-001", base.Add(20*time.Millisecond), "")
		fit0 := makeGenericMock("fit-00", base.Add(30*time.Millisecond), "")
		db.markUsed(fit0.Name)
		isUsed := func(m *models.Mock) bool { return db.IsRecordingUsed(m) }
		tierOf := func(m *models.Mock) int {
			f := m.Name == fit0.Name
			u := isUsed(m)
			switch {
			case f && !u:
				return 0
			case f && u:
				return 1
			case !u:
				return 2
			default:
				return 3
			}
		}
		req := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey:     "shape:filler-before-used-fit",
			AnswerKind:   OutsideAnswerKindAerospike,
			Diffs:        diffDiff,
			MockOf:       func(m *models.Mock) *models.Mock { return m },
			IsUsed:       isUsed,
			Fits:         func(m *models.Mock) bool { return m.Name == fit0.Name },
			AnswerFields: plainOKFields,
		}
		admitCalls := 0
		fb := OutsideReleasedFallback[*models.Mock]{
			Better: func(cand, best *models.Mock) bool {
				ct, bt := tierOf(cand), tierOf(best)
				if ct != bt {
					return ct < bt
				}
				return cand.Spec.ReqTimestampMock.Before(best.Spec.ReqTimestampMock)
			},
			AdmitAndMark: func(OutsidePauseDecision[*models.Mock]) bool {
				admitCalls++
				return true
			},
		}
		passes := 0
		dec, err := DecideOutsideChangedCallStreamWithFallback(db, false, req, fb, func(add func(*models.Mock)) error {
			passes++
			// Unused non-fitting fillers arrive before the already-used fitting
			// recording (matching both stream order and post-stream resident re-feed).
			add(filler0)
			add(filler1)
			add(fit0)
			return nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if dec.Mock == nil || dec.Mock.Name != fit0.Name || admitCalls != 0 || passes != 1 {
			t.Fatalf("expected single-pass repeat of used fit-00 without stealing filler: mock=%v admitCalls=%d passes=%d", dec.Mock, admitCalls, passes)
		}
		if db.IsRecordingUsed(filler0) || db.IsRecordingUsed(filler1) {
			t.Fatalf("non-fitting filler was wrongly marked used")
		}
	})

	t.Run("cross_pause_fallback_mid_stream_flip_never_marks_other_pause", func(t *testing.T) {
		// Current pause is 0 with a non-fitting unused sibling p0-other in pause 0
		// and two fitting unused recordings p1-a, p1-b in pause 1 (data-bearing
		// answers). DecideInternal returns OutsidePauseFallbackReleased with
		// pickedOtherPauseFit=true on p1-a. Even if p1-a flips to used mid-stream,
		// pickedOtherPauseFit must keep skipMark intact with 0 AdmitAndMark calls
		// so pause 1's p1-b stays unclaimed.
		db := newStubOutsideWriteDB(sched, 0, true, true)
		p0Other := makeGenericMock("p0-other", base.Add(10*time.Millisecond), "")
		p1a := makeGenericMock("p1-a", t1End.Add(10*time.Millisecond), "")
		p1b := makeGenericMock("p1-b", t1End.Add(15*time.Millisecond), "")
		isUsed := func(m *models.Mock) bool { return db.IsRecordingUsed(m) }
		req := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey:   "shape:cross-pause-flip",
			AnswerKind: OutsideAnswerKindAerospike,
			Diffs:      timeDiff,
			MockOf:     func(m *models.Mock) *models.Mock { return m },
			IsUsed:     isUsed,
			Fits:       func(m *models.Mock) bool { return m.Name == p1a.Name || m.Name == p1b.Name },
			AnswerFields: func(m *models.Mock) map[string]any {
				return map[string]any{"row": m.Name}
			},
		}
		admitCalls := 0
		fb := OutsideReleasedFallback[*models.Mock]{
			Better: betterByUnusedThenTime(isUsed),
			AdmitAndMark: func(dec OutsidePauseDecision[*models.Mock]) bool {
				admitCalls++
				if dec.Mock != nil {
					db.markUsed(dec.Mock.Name)
				}
				return true
			},
		}
		passes := 0
		dec, err := DecideOutsideChangedCallStreamWithFallback(db, false, req, fb, func(add func(*models.Mock)) error {
			passes++
			add(p0Other)
			add(p1a)
			add(p1b)
			if passes == 1 {
				// Simulate concurrent caller marking p1-a mid-stream.
				db.markUsed(p1a.Name)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if dec.Action != OutsidePauseFallbackReleased || dec.Mock == nil || dec.Mock.Name != p1a.Name {
			t.Fatalf("expected unmarked cross-pause repeat of p1-a: action=%v mock=%v", dec.Action, dec.Mock)
		}
		if admitCalls != 0 || passes != 1 {
			t.Fatalf("expected 0 AdmitAndMark calls and 1 pass on cross-pause flip: admitCalls=%d passes=%d", admitCalls, passes)
		}
		if db.IsRecordingUsed(p1b) {
			t.Fatalf("other pause recording p1-b was wrongly marked used")
		}
	})

	t.Run("unused_released_byte_cap_40_callers_64kb_6000_recs", func(t *testing.T) {
		const (
			callers   = 40
			totalRecs = 6000
		)
		payload64K := strings.Repeat("x", 64<<10)
		db := newStubOutsideWriteDB(sched, 0, true, true)
		recs := make([]*models.Mock, totalRecs)
		for i := 0; i < totalRecs; i++ {
			m := makeGenericMock(fmt.Sprintf("big64k-%04d", i), base.Add(time.Duration(i+1)*time.Millisecond), "")
			m.Spec.GenericResponses = []models.Payload{
				{
					Origin: models.FromServer,
					Message: []models.OutputBinary{
						{Type: models.String, Data: payload64K},
						{Type: models.String, Data: m.Name},
					},
				},
			}
			recs[i] = m
		}
		oneRecBytes := ApproxMockBytes(recs[0])
		if oneRecBytes < (64 << 10) {
			t.Fatalf("expected 64 KiB mock ApproxMockBytes >= 64 KiB, got %d", oneRecBytes)
		}
		isUsed := func(m *models.Mock) bool { return db.IsRecordingUsed(m) }
		req := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey:   "shape:byte-cap-40c-64kb-6000",
			AnswerKind: OutsideAnswerKindGeneric,
			Diffs:      timeDiff,
			MockOf:     func(m *models.Mock) *models.Mock { return m },
			IsUsed:     isUsed,
			Fits:       func(*models.Mock) bool { return true },
			AnswerFields: func(m *models.Mock) map[string]any {
				return map[string]any{"row": m.Name}
			},
		}
		var claimMu sync.Mutex
		fb := OutsideReleasedFallback[*models.Mock]{
			Better: betterByUnusedThenTime(isUsed),
			AdmitAndMark: func(dec OutsidePauseDecision[*models.Mock]) bool {
				if dec.Mock == nil {
					return false
				}
				claimMu.Lock()
				defer claimMu.Unlock()
				if db.IsRecordingUsed(dec.Mock) {
					return false
				}
				db.markUsed(dec.Mock.Name)
				return true
			},
		}
		unusedReleasedPeakBytes.Store(0)
		var (
			pass0Ready  atomic.Int32
			allSawPass0 = make(chan struct{})
			picked      = make([]string, callers)
			wg          sync.WaitGroup
		)
		wg.Add(callers)
		for c := 0; c < callers; c++ {
			go func(idx int) {
				defer wg.Done()
				firstPass := true
				dec, err := DecideOutsideChangedCallStreamWithFallback(db, false, req, fb, func(add func(*models.Mock)) error {
					for _, r := range recs {
						add(r)
					}
					if firstPass {
						firstPass = false
						if pass0Ready.Add(1) == int32(callers) {
							close(allSawPass0)
						}
						<-allSawPass0
					}
					return nil
				})
				if err != nil || dec.Mock == nil {
					return
				}
				picked[idx] = dec.Mock.Name
			}(c)
		}
		wg.Wait()
		unique := make(map[string]struct{}, callers)
		for i, nm := range picked {
			if nm == "" {
				t.Fatalf("caller %d got empty answer", i)
			}
			unique[nm] = struct{}{}
		}
		if len(unique) != callers {
			t.Fatalf("expected %d distinct answers across %d callers, got %d", callers, callers, len(unique))
		}
		peakHeld := unusedReleasedPeakBytes.Load()
		limit := int64(maxUnusedReleasedBytes) + oneRecBytes
		if peakHeld <= 0 || peakHeld > limit {
			t.Fatalf("held bytes per caller out of bounds: peak=%d, limit=%d (1 MiB + one rec %d)", peakHeld, limit, oneRecBytes)
		}
		t.Logf("40_callers_64kb_6000_recs: unique=%d oneRecBytes=%d peakHeldBytes=%d limitBytes=%d", len(unique), oneRecBytes, peakHeld, limit)
	})

	t.Run("unused_released_byte_cap_keeps_first_oversized_entry", func(t *testing.T) {
		payload2M := strings.Repeat("z", 2<<20)
		payload64K := strings.Repeat("y", 64<<10)
		db := newStubOutsideWriteDB(sched, 0, true, true)
		recs := make([]*models.Mock, 6)
		for i := range recs {
			m := makeGenericMock(fmt.Sprintf("over-%02d", i), base.Add(time.Duration(i+1)*time.Millisecond), "")
			body := payload64K
			if i == 0 {
				body = payload2M
			}
			m.Spec.GenericResponses = []models.Payload{
				{
					Origin: models.FromServer,
					Message: []models.OutputBinary{
						{Type: models.String, Data: body},
						{Type: models.String, Data: m.Name},
					},
				},
			}
			recs[i] = m
		}
		firstBytes := ApproxMockBytes(recs[0])
		if firstBytes <= maxUnusedReleasedBytes {
			t.Fatalf("expected first recording ApproxMockBytes > 1 MiB, got %d", firstBytes)
		}
		isUsed := func(m *models.Mock) bool { return db.IsRecordingUsed(m) }
		req := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey:   "shape:byte-cap-first-oversized",
			AnswerKind: OutsideAnswerKindGeneric,
			Diffs:      timeDiff,
			MockOf:     func(m *models.Mock) *models.Mock { return m },
			IsUsed:     isUsed,
			Fits:       func(*models.Mock) bool { return true },
			AnswerFields: func(m *models.Mock) map[string]any {
				return map[string]any{"row": m.Name}
			},
		}
		var claimMu sync.Mutex
		fb := OutsideReleasedFallback[*models.Mock]{
			Better: betterByUnusedThenTime(isUsed),
			AdmitAndMark: func(dec OutsidePauseDecision[*models.Mock]) bool {
				if dec.Mock == nil {
					return false
				}
				claimMu.Lock()
				defer claimMu.Unlock()
				if db.IsRecordingUsed(dec.Mock) {
					return false
				}
				db.markUsed(dec.Mock.Name)
				return true
			},
		}
		unusedReleasedPeakBytes.Store(0)
		var (
			pass0Ready  atomic.Int32
			allSawPass0 = make(chan struct{})
			picked      = make([]string, 3)
			wg          sync.WaitGroup
		)
		wg.Add(3)
		for c := 0; c < 3; c++ {
			go func(idx int) {
				defer wg.Done()
				firstPass := true
				dec, err := DecideOutsideChangedCallStreamWithFallback(db, false, req, fb, func(add func(*models.Mock)) error {
					for _, r := range recs {
						add(r)
					}
					if firstPass {
						firstPass = false
						if pass0Ready.Add(1) == 3 {
							close(allSawPass0)
						}
						<-allSawPass0
					}
					return nil
				})
				if err != nil || dec.Mock == nil {
					return
				}
				picked[idx] = dec.Mock.Name
			}(c)
		}
		wg.Wait()
		unique := map[string]struct{}{}
		for _, nm := range picked {
			if nm != "" {
				unique[nm] = struct{}{}
			}
		}
		if len(unique) != 3 {
			t.Fatalf("expected 3 distinct answers, got %v", picked)
		}
		if peak := unusedReleasedPeakBytes.Load(); peak != firstBytes {
			t.Fatalf("expected peak held bytes to equal first oversized recording %d (no 2nd entry added), got %d", firstBytes, peak)
		}
	})
}
