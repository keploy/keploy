package integrations

import (
	"fmt"
	"math/rand"
	"slices"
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
			wantWithData: false,
		},
		{
			name:         "ListOrderOnly",
			diff:         OutsideWriteDiff{Verdict: dynamicval.VerdictUnclear, ListOrderOnly: true},
			wantNoData:   false,
			wantWithData: false,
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

	// 10. INBOX 09:32 #3: real time.Time, []byte, numbers, and Postgres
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

	// 2. Marked/masked or list-order-only diff -> OutsidePauseAsToday (08:39 #4).
	for _, exempt := range []OutsideWriteDiff{
		{Verdict: dynamicval.VerdictDifferent, MarkedOrMasked: true},
		{Verdict: dynamicval.VerdictUnclear, ListOrderOnly: true},
	} {
		exReq := req
		exReq.Diffs = []OutsideWriteDiff{exempt}
		if dec := DecideOutsideChangedCall(db, exReq, cands); dec.Action != OutsidePauseAsToday {
			t.Fatalf("exempt diff %+v got %v, want AsToday", exempt, dec.Action)
		}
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

	// 5. Time-only write on this SAME data-bearing shape (INBOX 08:39 #2):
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

	// Backing slice must never be mutated (Q9).
	if !slices.Equal(cands, origSnapshot) {
		t.Fatal("candidates slice was mutated in place")
	}

	// 10. Restage clears cached shapes and tick-offs.
	db.fireRestage(2)
	if IsTickedOffForChangedOutsideCalls(db, nil, "m0") {
		t.Fatal("restage must clear ticked-off set")
	}
}

func TestDecideOutsideChangedCall_HeartbeatSingleAndMySQLOverride(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t0", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "t1", Start: base.Add(25 * time.Second), End: base.Add(30 * time.Second)},
	})
	db := newStubOutsideWriteDB(sched, models.RunEnd(0), true, true)

	// 1. Heartbeat (all answers equal apart from times, even when ALL used):
	// N+1 calls stay OutsidePauseAsToday (INBOX 08:39 #1).
	hb1 := makeGenericMock("hb1", base.Add(2*time.Second), `{"next_in":30,"ts":"2026-12-27T10:00:02Z"}`)
	hb2 := makeGenericMock("hb2", base.Add(18*time.Second), `{"next_in":30,"ts":"2026-12-27T10:00:18Z"}`)
	db.markUsed("hb1")
	db.markUsed("hb2")
	hbReq := OutsideChangedCallRequest[*models.Mock]{
		ShapeKey: "http:POST:/heartbeat",
		Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindTimestamp}},
		MockOf:   func(m *models.Mock) *models.Mock { return m },
	}
	if dec := DecideOutsideChangedCall(db, hbReq, []*models.Mock{hb1, hb2}); dec.Action != OutsidePauseAsToday || dec.AnswersHasData {
		t.Fatalf("heartbeat N+1 got %+v, want AsToday(AnswersHasData=false)", dec)
	}

	// 2. Single recorded answer (INBOX 08:39 #3) -> FallbackReleased.
	only := makeGenericMock("only-1", base.Add(18*time.Second), `{"id":999}`)
	singleReq := OutsideChangedCallRequest[*models.Mock]{
		ShapeKey: "http:POST:/single",
		Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}},
		MockOf:   func(m *models.Mock) *models.Mock { return m },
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
	}
	if dec := DecideOutsideChangedCall(db, delReq, []*models.Mock{d1, d2}); dec.Action != OutsidePauseServe || dec.Mock != d1 {
		t.Fatalf("delete-door call 1 got %+v, want Serve(del-1)", dec)
	}
	// Simulate delete door removing d1 from store; only d2 remains, already used.
	db.markUsed("del-2")
	if dec := DecideOutsideChangedCall(db, delReq, []*models.Mock{d2}); dec.Action != OutsidePauseRefuse || dec.Reason != OutsidePauseRefuseAllUsed {
		t.Fatalf("delete-door shrunk-to-1 used got %+v, want Refuse(AllUsed)", dec)
	}

	// 4. MySQL / measured cross-pause override (08:32 #5, 08:39 #5):
	// answers unused even when earlier pause has unused, but NEVER reuses used!
	my0 := makeGenericMock("my0", base.Add(2*time.Second), `{"insert_id":1}`)
	my1 := makeGenericMock("my1", base.Add(18*time.Second), `{"insert_id":2}`)
	myReq := OutsideChangedCallRequest[*models.Mock]{
		ShapeKey:                  "mysql:INSERT INTO jobs",
		Diffs:                     []OutsideWriteDiff{{Verdict: dynamicval.VerdictDifferent}},
		MockOf:                    func(m *models.Mock) *models.Mock { return m },
		ReleasedAnswersCrossPause: true,
	}
	// Present pause (Pause 1) has my1 -> serves my1 first.
	decMy1 := DecideOutsideChangedCall(db, myReq, []*models.Mock{my0, my1})
	if decMy1.Action != OutsidePauseServe || decMy1.Mock != my1 {
		t.Fatalf("mysql cross-pause 1 got %+v, want Serve(my1)", decMy1)
	}
	db.markUsed("my1")
	// Present pause empty, earlier pause still has unused my0 -> serves my0.
	decMy2 := DecideOutsideChangedCall(db, myReq, []*models.Mock{my0, my1})
	if decMy2.Action != OutsidePauseServe || decMy2.Mock != my0 {
		t.Fatalf("mysql cross-pause 2 got %+v, want Serve(my0)", decMy2)
	}
	db.markUsed("my0")
	// All used -> MUST refuse (never gives a used recording again).
	decMy3 := DecideOutsideChangedCall(db, myReq, []*models.Mock{my0, my1})
	if decMy3.Action != OutsidePauseRefuse || decMy3.Reason != OutsidePauseRefuseAllUsed {
		t.Fatalf("mysql all-used got %+v, want Refuse(AllUsed)", decMy3)
	}

	// 5. Shape recorded ONLY at start-up (Pause 0) and asked between tests
	// (Pause 1, e.g. HTTP/1.1): NEVER answered from start-up -- refused every
	// time (ticks off start-up recordings for changed calls only, then AllUsed).
	st1 := makeHTTPMock("http-boot-1", base.Add(2*time.Second), 201, nil, `{"id":1}`)
	st2 := makeHTTPMock("http-boot-2", base.Add(4*time.Second), 201, nil, `{"id":2}`)
	httpReq := OutsideChangedCallRequest[*models.Mock]{
		ShapeKey: "http:POST:/boot-only",
		Diffs:    []OutsideWriteDiff{{Verdict: dynamicval.VerdictAppMinted, Kind: dynamicval.KindUUID}},
		MockOf:   func(m *models.Mock) *models.Mock { return m },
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
		cross := rng.Intn(4) == 0
		req := OutsideChangedCallRequest[*models.Mock]{
			ShapeKey:                  fmt.Sprintf("shape-%d", trial),
			Diffs:                     diffs,
			MockOf:                    func(m *models.Mock) *models.Mock { return m },
			ReleasedAnswersCrossPause: cross,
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
