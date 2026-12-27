package http

import (
	"bytes"
	"context"
	"fmt"
	nethttp "net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/pkg/variables"
	"go.uber.org/zap"
)

// laterPauseDoorsMockDb implements the open-test pause context and Concurrent
// candidate checks used by integrations.RefuseLaterPauseConcurrentChangedWrite,
// mirroring a real MockManager with an open test window [t1Start..t1End] and a
// later test window [t2Start..t2End].
type laterPauseDoorsMockDb struct {
	soleOwnWriteTestMockDb
	mu         sync.Mutex
	sched      *models.WindowSchedule
	curPause   int
	winEnd     time.Time
	concurrent map[string]bool
	stagingGen uint64
}

func (db *laterPauseDoorsMockDb) GetFilteredMocks() ([]*models.Mock, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	var out []*models.Mock
	for _, m := range db.filtered {
		if !db.consumed[m.Name] {
			out = append(out, m)
		}
	}
	return out, nil
}
func (db *laterPauseDoorsMockDb) DeleteFilteredMock(m models.Mock) bool {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.consumed == nil {
		db.consumed = make(map[string]bool)
	}
	if db.consumed[m.Name] {
		return false
	}
	db.consumed[m.Name] = true
	return true
}
func (db *laterPauseDoorsMockDb) MarkMockAsUsed(m models.Mock) bool {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.consumed == nil {
		db.consumed = make(map[string]bool)
	}
	if db.consumed[m.Name] {
		return false
	}
	db.consumed[m.Name] = true
	return true
}
func (db *laterPauseDoorsMockDb) StagingGeneration() uint64 {
	return db.stagingGen
}
func (db *laterPauseDoorsMockDb) StagingGenerationByKind(models.Kind) uint64 {
	return db.stagingGen
}
func (db *laterPauseDoorsMockDb) MockSpent(name string) bool {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.consumed[name]
}

func (db *laterPauseDoorsMockDb) ExactServing() bool { return true }
func (db *laterPauseDoorsMockDb) InOpenTest() bool   { return true }
func (db *laterPauseDoorsMockDb) OutsideTestView() (bool, bool) {
	return false, true
}
func (db *laterPauseDoorsMockDb) RecordedWindowSchedule() *models.WindowSchedule {
	return db.sched
}
func (db *laterPauseDoorsMockDb) RunPlace() models.RunPlace {
	return models.RunPlace{Windows: db.sched, Reached: 1}
}
func (db *laterPauseDoorsMockDb) RunPlaceChanged() <-chan struct{} { return nil }
func (db *laterPauseDoorsMockDb) IdleUntilRunPlaceChanges(<-chan struct{}, func() func()) (func(), bool) {
	return nil, false
}
func (db *laterPauseDoorsMockDb) OpenTestRecordings() []*models.Mock { return nil }
func (db *laterPauseDoorsMockDb) ClaimHold(string) bool              { return false }
func (db *laterPauseDoorsMockDb) OpenTestPauseContext() (int, time.Time, bool) {
	return db.curPause, db.winEnd, db.sched != nil
}

var (
	_ integrations.RunPlacer                          = (*laterPauseDoorsMockDb)(nil)
	_ integrations.OpenTestConcurrentCandidateChecker = (*laterPauseDoorsMockDb)(nil)
	_ integrations.OpenTestWindowIndexChecker         = (*laterPauseDoorsMockDb)(nil)
)

func (db *laterPauseDoorsMockDb) IsOpenTestConcurrentCandidate(mk *models.Mock) bool {
	if mk == nil {
		return false
	}
	return db.concurrent[mk.Name]
}
func (db *laterPauseDoorsMockDb) OwnedByOpenTest(mk *models.Mock) bool {
	if mk == nil {
		return false
	}
	return db.ownNames[mk.Name] || db.concurrent[mk.Name]
}
func (db *laterPauseDoorsMockDb) IsOutsideEveryTestRecording(mk *models.Mock) bool {
	if mk == nil {
		return false
	}
	return !db.OwnedByOpenTest(mk)
}

func newLaterPauseDoorsFixture(t *testing.T) (
	h *HTTP,
	db *laterPauseDoorsMockDb,
	t1Start, t1End, t2Start, t2End time.Time,
	ownFn func(*models.Mock) bool,
) {
	t.Helper()
	t.Setenv(provenswitch.Env, "1")
	base := time.Date(2026, 12, 28, 2, 0, 0, 0, time.UTC)
	t1Start = base
	t1End = base.Add(10 * time.Second)
	t2Start = base.Add(20 * time.Second)
	t2End = base.Add(30 * time.Second)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t1Start, End: t1End},
		{TestCase: "test-2", Start: t2Start, End: t2End},
	})
	db = &laterPauseDoorsMockDb{
		soleOwnWriteTestMockDb: soleOwnWriteTestMockDb{
			openTest: "test-1",
			ownNames: map[string]bool{},
			consumed: map[string]bool{},
		},
		sched:      sched,
		curPause:   0,
		winEnd:     t1End,
		concurrent: map[string]bool{},
	}
	ownFn = func(m *models.Mock) bool { return db.OwnedByOpenTest(m) }
	return New(zap.NewNop()).(*HTTP), db, t1Start, t1End, t2Start, t2End, ownFn
}

func makeDoorHTTPReq(t *testing.T, method, rawURL, contentType string, body []byte) *req {
	t.Helper()
	r, err := nethttp.NewRequest(method, rawURL, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new req: %v", err)
	}
	r.Host = r.URL.Host
	r.Header.Set("Host", r.URL.Host)
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	return &req{
		method: method,
		url:    r.URL,
		header: r.Header,
		body:   body,
	}
}

func makeDoorMock(name, method, rawURL, ct, reqBody string, status int, respBody string, reqAt time.Time, concurrent bool) *models.Mock {
	hdr := map[string]string{"Host": "127.0.0.1:8097"}
	if ct != "" {
		hdr["Content-Type"] = ct
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{},
			HTTPReq: &models.HTTPReq{
				Method: models.Method(method),
				URL:    rawURL,
				Header: hdr,
				Body:   reqBody,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: status,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       respBody,
			},
			ReqTimestampMock: reqAt,
			ResTimestampMock: reqAt.Add(5 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			IsFiltered:      true,
			Lifetime:        models.LifetimePerTest,
			LifetimeDerived: true,
			Concurrent:      concurrent,
		},
	}
}

// TestHTTPLaterPauseDoors_F3_ArrayOrderDoesNotHideValidSecondCandidate proves
// cc2 F3 (INBOX 22:46 #2, 23:00 #2): a later-pause Concurrent data-carrying
// write candidate must be skipped BEFORE the own/other split inside
// strictArrayOrderUniqueFits so it never hides a valid second candidate from
// the present pause, while receipt-only answers, GET reads, and direct own
// recordings remain untouched.
func TestHTTPLaterPauseDoors_F3_ArrayOrderDoesNotHideValidSecondCandidate(t *testing.T) {
	h, db, t1Start, _, t2Start, _, ownFn := newLaterPauseDoorsFixture(t)

	laterConc := makeDoorMock(
		"later-conc-ao", nethttp.MethodPost, "http://127.0.0.1:8097/orders",
		"application/json", `{"items":[{"sku":"alpha","qty":1},{"sku":"beta","qty":2}]}`,
		200, `{"id":"from-later-pause"}`, t2Start.Add(2*time.Second), true,
	)
	presentOther := makeDoorMock(
		"present-other-ao", nethttp.MethodPost, "http://127.0.0.1:8097/orders",
		"application/json", `{"items":[{"sku":"alpha","qty":1},{"sku":"beta","qty":2}]}`,
		200, `{"id":"from-present-pause"}`, t1Start.Add(-2*time.Second), false,
	)
	db.concurrent[laterConc.Name] = true
	if !integrations.RefuseLaterPauseConcurrentChangedWrite(db, laterConc) {
		t.Fatalf("fixture sanity: RefuseLaterPauseConcurrentChangedWrite(db, laterConc) must be true")
	}
	if integrations.RefuseLaterPauseConcurrentChangedWrite(db, presentOther) {
		t.Fatalf("fixture sanity: RefuseLaterPauseConcurrentChangedWrite(db, presentOther) must be false")
	}
	pool := []*models.Mock{laterConc, presentOther}

	ctx := context.WithValue(context.WithValue(context.Background(), ownedKey{}, ownFn), storeKey{}, db)
	liveInput := makeDoorHTTPReq(t, nethttp.MethodPost, "http://127.0.0.1:8097/orders", "application/json", []byte(`{"items":[{"sku":"beta","qty":2},{"sku":"alpha","qty":1}]}`))
	live := liveDestination(ctx, liveInput)
	n := h.newStrictNoiseFor(ctx, liveInput, nil, nil, nil).withSources(db)

	// End-to-end through strictServeKnown with allowDynamic=false (so the
	// array-order door itself MUST return presentOther rather than having
	// laterConc enter ownFits, drop presentOther, and empty aoFits at strict.go:494):
	servedNoDyn, diagNoDyn, retryNoDyn, errNoDyn := h.strictServeKnown(ctx, liveInput, pool, pool, db, n, true, false, false, false)
	if errNoDyn != nil || retryNoDyn || diagNoDyn != nil || servedNoDyn == nil || servedNoDyn.Name != presentOther.Name {
		t.Fatalf("F3 array-order (allowDynamic=false): expected presentOther served by array-order door (not hidden by laterConc), got served=%v diag=%v retry=%v err=%v", servedNoDyn, diagNoDyn, retryNoDyn, errNoDyn)
	}
	// Reset consumed mark on presentOther and verify allowDynamic=true too.
	delete(db.consumed, presentOther.Name)
	served, diag, retry, err := h.strictServeKnown(ctx, liveInput, pool, pool, db, n, true, false, false, true)
	if err != nil || retry || diag != nil || served == nil {
		t.Fatalf("F3 array-order: expected presentOther served (not hidden by laterConc), got served=%v diag=%v retry=%v err=%v", served, diag, retry, err)
	}
	if served.Name != presentOther.Name {
		t.Fatalf("F3 array-order: got %s, want %s", served.Name, presentOther.Name)
	}

	// Receipt-only later-pause Concurrent answer (204) must remain allowed.
	laterReceipt := makeDoorMock(
		"later-conc-receipt-ao", nethttp.MethodPost, "http://127.0.0.1:8097/orders",
		"application/json", `{"items":[{"sku":"alpha","qty":1},{"sku":"beta","qty":2}]}`,
		204, ``, t2Start.Add(3*time.Second), true,
	)
	db.concurrent[laterReceipt.Name] = true
	servedRec, diagRec, _, errRec := h.strictServeKnown(ctx, liveInput, []*models.Mock{laterReceipt}, []*models.Mock{laterReceipt}, db, n, true, false, false, true)
	if errRec != nil || diagRec != nil || servedRec == nil || servedRec.Name != laterReceipt.Name {
		t.Fatalf("F3 receipt-only: expected laterReceipt allowed, got served=%v diag=%v err=%v", servedRec, diagRec, errRec)
	}

	// GET read with reordered array must remain untouched.
	laterGet := makeDoorMock(
		"later-conc-get-ao", nethttp.MethodGet, "http://127.0.0.1:8097/orders",
		"application/json", `{"items":[{"sku":"alpha","qty":1},{"sku":"beta","qty":2}]}`,
		200, `{"id":"get-later"}`, t2Start.Add(4*time.Second), true,
	)
	db.concurrent[laterGet.Name] = true
	getInput := makeDoorHTTPReq(t, nethttp.MethodGet, "http://127.0.0.1:8097/orders", "application/json", []byte(`{"items":[{"sku":"beta","qty":2},{"sku":"alpha","qty":1}]}`))
	getN := h.newStrictNoiseFor(ctx, getInput, nil, nil, nil).withSources(db)
	servedGet, diagGet, _, errGet := h.strictServeKnown(ctx, getInput, []*models.Mock{laterGet}, []*models.Mock{laterGet}, db, getN, true, false, false, true)
	if errGet != nil || diagGet != nil || servedGet == nil || servedGet.Name != laterGet.Name {
		t.Fatalf("F3 GET read: must stay untouched, got served=%v diag=%v err=%v", servedGet, diagGet, errGet)
	}

	// Open-test's own normal POST (same window) still wins over presentOther.
	ownPost := makeDoorMock(
		"own-t1-ao", nethttp.MethodPost, "http://127.0.0.1:8097/orders",
		"application/json", `{"items":[{"sku":"alpha","qty":1},{"sku":"beta","qty":2}]}`,
		200, `{"id":"from-own-t1"}`, t1Start.Add(2*time.Second), false,
	)
	db.ownNames[ownPost.Name] = true
	servedOwn, diagOwn, _, errOwn := h.strictServeKnown(ctx, liveInput, []*models.Mock{laterConc, ownPost, presentOther}, []*models.Mock{laterConc, ownPost, presentOther}, db, n, true, false, false, true)
	if errOwn != nil || diagOwn != nil || servedOwn == nil || servedOwn.Name != ownPost.Name {
		t.Fatalf("F3 own POST: expected ownPost served, got served=%v diag=%v err=%v", servedOwn, diagOwn, errOwn)
	}
	_ = live
}

// TestHTTPLaterPauseDoors_F2_MarkedExactWhenDynamicOff proves cc2 F2:
// when allowDynamic is false and Exact Door fits rely only on noise marks, a
// later-pause Concurrent data-carrying write candidate is skipped while a valid
// own marked candidate is served (and without a valid candidate the call is not
// answered with the later-pause Concurrent mock).
func TestHTTPLaterPauseDoors_F2_MarkedExactWhenDynamicOff(t *testing.T) {
	h, db, t1Start, _, t2Start, _, ownFn := newLaterPauseDoorsFixture(t)

	laterConc := makeDoorMock(
		"later-conc-marked", nethttp.MethodPost, "http://127.0.0.1:8097/events",
		"application/json", `{"requestId":"rec-later","kind":"order"}`,
		200, `{"id":"later-row"}`, t2Start.Add(2*time.Second), true,
	)
	laterConc.Spec.ReqBodyNoise = map[string][]string{"body.requestId": nil}
	ownValid := makeDoorMock(
		"own-t1-marked", nethttp.MethodPost, "http://127.0.0.1:8097/events",
		"application/json", `{"requestId":"rec-own","kind":"order"}`,
		200, `{"id":"own-row"}`, t1Start.Add(2*time.Second), false,
	)
	ownValid.Spec.ReqBodyNoise = map[string][]string{"body.requestId": nil}
	db.concurrent[laterConc.Name] = true
	db.ownNames[ownValid.Name] = true

	ctx := context.WithValue(context.WithValue(context.Background(), ownedKey{}, ownFn), storeKey{}, db)
	liveInput := makeDoorHTTPReq(t, nethttp.MethodPost, "http://127.0.0.1:8097/events", "application/json", []byte(`{"requestId":"live-new","kind":"order"}`))
	n := h.newStrictNoiseFor(ctx, liveInput, nil, nil, nil).withSources(db)

	// With both in pool and allowDynamic=false: skip laterConc, serve ownValid.
	served, diag, retry, err := h.strictServeKnown(ctx, liveInput, []*models.Mock{laterConc, ownValid}, []*models.Mock{laterConc, ownValid}, db, n, true, false, false, false)
	if err != nil || retry || diag != nil || served == nil || served.Name != ownValid.Name {
		t.Fatalf("F2 allowDynamic=false (with ownValid): got served=%v diag=%v retry=%v err=%v, want %s", served, diag, retry, err, ownValid.Name)
	}

	// With only laterConc in pool and allowDynamic=false: must NOT serve laterConc.
	servedOnly, _, _, errOnly := h.strictServeKnown(ctx, liveInput, []*models.Mock{laterConc}, []*models.Mock{laterConc}, db, n, true, false, false, false)
	if errOnly != nil || servedOnly != nil {
		t.Fatalf("F2 allowDynamic=false (only laterConc): must skip laterConc, got served=%v err=%v", servedOnly, errOnly)
	}

	// Exact equal write must still match laterConc even with allowDynamic=false.
	eqInput := makeDoorHTTPReq(t, nethttp.MethodPost, "http://127.0.0.1:8097/events", "application/json", []byte(`{"requestId":"rec-later","kind":"order"}`))
	eqN := h.newStrictNoiseFor(ctx, eqInput, nil, nil, nil).withSources(db)
	servedEq, diagEq, _, errEq := h.strictServeKnown(ctx, eqInput, []*models.Mock{laterConc}, []*models.Mock{laterConc}, db, eqN, true, false, false, false)
	if errEq != nil || diagEq != nil || servedEq == nil || servedEq.Name != laterConc.Name {
		t.Fatalf("F2 equal write: must stay untouched, got served=%v diag=%v err=%v", servedEq, diagEq, errEq)
	}
}

// TestHTTPLaterPauseDoors_BinaryBodySmallPoolAndFastIndex verifies both the
// small-pool binary body door (strict_binary_body.go) and the fast-index binary
// loop (strict_fast_index.go) skip later-pause Concurrent data-carrying writes
// and continue to a valid candidate.
func TestHTTPLaterPauseDoors_BinaryBodySmallPoolAndFastIndex(t *testing.T) {
	h, db, t1Start, _, t2Start, _, ownFn := newLaterPauseDoorsFixture(t)

	laterBin := makeDoorMock(
		"later-conc-bin", nethttp.MethodPost, "http://127.0.0.1:8097/upload",
		"application/octet-stream", "\x89PNG\r\n\x1a\nrec-later-bytes",
		200, `{"fileId":"later-99"}`, t2Start.Add(2*time.Second), true,
	)
	ownBin := makeDoorMock(
		"own-t1-bin", nethttp.MethodPost, "http://127.0.0.1:8097/upload",
		"application/octet-stream", "\x89PNG\r\n\x1a\nrec-own-bytes",
		200, `{"fileId":"own-1"}`, t1Start.Add(2*time.Second), false,
	)
	db.concurrent[laterBin.Name] = true
	db.ownNames[ownBin.Name] = true

	ctx := context.WithValue(context.WithValue(context.Background(), ownedKey{}, ownFn), storeKey{}, db)
	liveInput := makeDoorHTTPReq(t, nethttp.MethodPost, "http://127.0.0.1:8097/upload", "application/octet-stream", []byte("\x89PNG\r\n\x1a\nlive-changed-bytes"))
	live := liveDestination(ctx, liveInput)
	n := h.newStrictNoiseFor(ctx, liveInput, nil, nil, nil).withSources(db)

	// 1. Small-pool binary path (<=16 mocks -> strict_binary_body.go fallback loop).
	fits, err := strictBinaryBodyFitsIndexed(ctx, liveInput, live, []*models.Mock{laterBin, ownBin}, ownFn, db, n, nil)
	if err != nil {
		t.Fatalf("small-pool binary: err=%v", err)
	}
	if len(fits) != 1 || fits[0].Name != ownBin.Name {
		names := make([]string, 0, len(fits))
		for _, f := range fits {
			names = append(names, f.Name)
		}
		t.Fatalf("small-pool binary: got %v, want [%s]", names, ownBin.Name)
	}

	// 2. Fast-index binary loop (>16 mocks -> strict_fast_index.go:1905).
	entries := make([]*models.Mock, 0, 20)
	entries = append(entries, laterBin)
	for i := 0; i < 18; i++ {
		m := makeDoorMock(
			"filler-later-bin-"+string(rune('a'+i)), nethttp.MethodPost, "http://127.0.0.1:8097/upload",
			"application/octet-stream", "\x89PNG\r\n\x1a\nrec-filler",
			200, `{"fileId":"filler"}`, t2Start.Add(time.Duration(3+i)*time.Second), true,
		)
		db.concurrent[m.Name] = true
		entries = append(entries, m)
	}
	entries = append(entries, ownBin)

	ix := buildStrictIndex(1, entries, nil, n)
	look := strictLook{ix: ix}
	sieve := newStrictSieve(liveInput, n)
	mockSpentFn := func(name string) bool { return db.consumed[name] }
	spentFn := func(m *models.Mock) bool { return m != nil && db.consumed[m.Name] }
	served, retry, fErr := h.strictIndexedDynamicOrBinaryFast(ctx, liveInput, live, db, look, sieve, ownFn, n, false, mockSpentFn, spentFn)
	if fErr != nil || retry || served == nil || served.Name != ownBin.Name {
		t.Fatalf("fast-index binary: got served=%v retry=%v err=%v, want %s", served, retry, fErr, ownBin.Name)
	}
}

// TestHTTPLaterPauseDoors_MaskedPathDoesNotHideValidCandidate proves
// strictMaskedPathUniqueFits skips later-pause Concurrent data-carrying write
// candidates before the own/other split so a valid present-pause candidate is
// served instead of hidden.
func TestHTTPLaterPauseDoors_MaskedPathDoesNotHideValidCandidate(t *testing.T) {
	h, db, t1Start, _, t2Start, _, ownFn := newLaterPauseDoorsFixture(t)

	laterMasked := makeDoorMock(
		"later-conc-masked-path", nethttp.MethodPost, "http://127.0.0.1:8097/users/john.doe@example.com/profile",
		"application/json", `{"role":"member"}`,
		200, `{"id":"later-user"}`, t2Start.Add(2*time.Second), true,
	)
	laterMasked.Spec.Metadata[piiFieldsMetadataKey] = "url:email"

	presentMasked := makeDoorMock(
		"present-other-masked-path", nethttp.MethodPost, "http://127.0.0.1:8097/users/jane.roe@example.com/profile",
		"application/json", `{"role":"member"}`,
		200, `{"id":"present-user"}`, t1Start.Add(-2*time.Second), false,
	)
	presentMasked.Spec.Metadata[piiFieldsMetadataKey] = "url:email"

	db.concurrent[laterMasked.Name] = true

	ctx := context.WithValue(context.WithValue(context.Background(), ownedKey{}, ownFn), storeKey{}, db)
	liveInput := makeDoorHTTPReq(t, nethttp.MethodPost, "http://127.0.0.1:8097/users/live.new@example.com/profile", "application/json", []byte(`{"role":"member"}`))
	live := liveDestination(ctx, liveInput)
	n := h.newStrictNoiseFor(ctx, liveInput, nil, nil, nil).withSources(db)

	fits, ok, err := strictMaskedPathUniqueFits(ctx, liveInput, live, []*models.Mock{laterMasked, presentMasked}, ownFn, db, n)
	if err != nil || !ok || len(fits) != 1 || fits[0].Name != presentMasked.Name {
		names := make([]string, 0, len(fits))
		for _, f := range fits {
			names = append(names, f.Name)
		}
		t.Fatalf("masked-path door: got ok=%v fits=%v err=%v, want [%s]", ok, names, err, presentMasked.Name)
	}
}

// TestHTTPLaterPauseDoors_VariablePassSkipsLaterConcurrentChangedWrite proves
// variablePass skips later-pause Concurrent data-carrying write candidates when
// the live request differs from the recorded request, while keeping equal writes
// and GET reads untouched.
func TestHTTPLaterPauseDoors_VariablePassSkipsLaterConcurrentChangedWrite(t *testing.T) {
	h, db, t1Start, _, t2Start, _, ownFn := newLaterPauseDoorsFixture(t)

	laterVar := varMock("later-conc-var", "POST", "http://127.0.0.1:8097/orders", `{"id":"rec-later","item":"pen"}`,
		200, `{"orderId":"later-1"}`, models.MockVariables{"oid": bindV("rec-later", "body.id")})
	laterVar.Spec.ReqTimestampMock = t2Start.Add(2 * time.Second)
	laterVar.Spec.ResTimestampMock = t2Start.Add(3 * time.Second)
	laterVar.TestModeInfo.Concurrent = true
	laterVar.TestModeInfo.Lifetime = models.LifetimePerTest
	laterVar.TestModeInfo.LifetimeDerived = true

	ownVar := varMock("own-t1-var", "POST", "http://127.0.0.1:8097/orders", `{"id":"rec-own","item":"pen"}`,
		200, `{"orderId":"own-1"}`, models.MockVariables{"oid": bindV("rec-own", "body.id")})
	ownVar.Spec.ReqTimestampMock = t1Start.Add(2 * time.Second)
	ownVar.Spec.ResTimestampMock = t1Start.Add(3 * time.Second)
	ownVar.TestModeInfo.Lifetime = models.LifetimePerTest
	ownVar.TestModeInfo.LifetimeDerived = true

	db.concurrent[laterVar.Name] = true
	db.ownNames[ownVar.Name] = true

	var tab variables.Table
	tab.Start(nil)
	scope := varScope{table: &tab, gen: tab.Gen()}
	ctx := context.WithValue(context.WithValue(context.Background(), ownedKey{}, ownFn), storeKey{}, db)

	// Changed live POST value: laterVar must be skipped, ownVar returned.
	chgInput := makeDoorHTTPReq(t, nethttp.MethodPost, "http://127.0.0.1:8097/orders", "application/json", []byte(`{"id":"live-fresh","item":"pen"}`))
	hits, _, err := h.variablePass(ctx, chgInput, []*models.Mock{laterVar, ownVar}, scope, nil, nil, nil)
	if err != nil {
		t.Fatalf("variablePass changed: err=%v", err)
	}
	if len(hits) != 1 || hits[0].mock.Name != ownVar.Name {
		names := make([]string, 0, len(hits))
		for _, ht := range hits {
			names = append(names, ht.mock.Name)
		}
		t.Fatalf("variablePass changed: got %v, want [%s]", names, ownVar.Name)
	}

	// Literally equal live POST to laterVar must stay untouched.
	eqInput := makeDoorHTTPReq(t, nethttp.MethodPost, "http://127.0.0.1:8097/orders", "application/json", []byte(`{"id":"rec-later","item":"pen"}`))
	eqHits, _, eqErr := h.variablePass(ctx, eqInput, []*models.Mock{laterVar}, scope, nil, nil, nil)
	if eqErr != nil || len(eqHits) != 1 || eqHits[0].mock.Name != laterVar.Name {
		t.Fatalf("variablePass equal: must stay untouched, got len=%d err=%v", len(eqHits), eqErr)
	}
}

// TestHTTPLaterPauseDoors_FastIndexDynamicSkipsLaterConcurrent verifies the
// fast dynamic proposal loop in strict_fast_index.go skips later-pause
// Concurrent data-carrying writes and claims a valid own candidate instead.
func TestHTTPLaterPauseDoors_FastIndexDynamicSkipsLaterConcurrent(t *testing.T) {
	h, db, t1Start, _, t2Start, _, ownFn := newLaterPauseDoorsFixture(t)

	entries := make([]*models.Mock, 0, 20)
	for i := 0; i < 19; i++ {
		m := makeDoorMock(
			"later-conc-dyn-"+string(rune('a'+i)), nethttp.MethodPost, "http://127.0.0.1:8097/jobs",
			"application/json", `{"note":"worker-sync","runId":"11111111-2222-4333-8444-555555555555"}`,
			200, `{"jobId":"later"}`, t2Start.Add(time.Duration(2+i)*time.Second), true,
		)
		db.concurrent[m.Name] = true
		entries = append(entries, m)
	}
	ownDyn := makeDoorMock(
		"own-t1-dyn", nethttp.MethodPost, "http://127.0.0.1:8097/jobs",
		"application/json", `{"note":"worker-sync","runId":"22222222-3333-4444-8555-666666666666"}`,
		200, `{"jobId":"own-1"}`, t1Start.Add(2*time.Second), false,
	)
	db.ownNames[ownDyn.Name] = true
	entries = append(entries, ownDyn)

	ctx := context.WithValue(context.WithValue(context.Background(), ownedKey{}, ownFn), storeKey{}, db)
	liveInput := makeDoorHTTPReq(t, nethttp.MethodPost, "http://127.0.0.1:8097/jobs", "application/json", []byte(`{"note":"worker-sync","runId":"99999999-8888-4777-8666-555555555555"}`))
	live := liveDestination(ctx, liveInput)
	n := h.newStrictNoiseFor(ctx, liveInput, nil, nil, nil).withSources(db)

	ix := buildStrictIndex(1, entries, nil, n)
	look := strictLook{ix: ix}
	sieve := newStrictSieve(liveInput, n)
	mockSpentFn := func(name string) bool { return db.consumed[name] }
	spentFn := func(m *models.Mock) bool { return m != nil && db.consumed[m.Name] }
	served, retry, err := h.strictIndexedDynamicOrBinaryFast(ctx, liveInput, live, db, look, sieve, ownFn, n, false, mockSpentFn, spentFn)
	if err != nil || retry || served == nil || served.Name != ownDyn.Name {
		t.Fatalf("fast-index dynamic: got served=%v retry=%v err=%v, want %s", served, retry, err, ownDyn.Name)
	}
	_ = integrations.RefuseLaterPauseConcurrentChangedWrite
}

// TestHTTPLaterPauseDoors_UniformPlainCachedSliceNotMutated proves that
// filtering later-pause Concurrent writes out of marked fits in strict.go
// never mutates the cached uniformSorted slice shared across calls: 20 equal
// recordings with a global body noise field and the middle recording from a
// later pause, across 3 sequential calls and 2 concurrent calls under -race,
// leave the cached slice identical in length, order, and elements.
func TestHTTPLaterPauseDoors_UniformPlainCachedSliceNotMutated(t *testing.T) {
	h, db, t1Start, _, t2Start, _, ownFn := newLaterPauseDoorsFixture(t)
	h.verify = &atomic.Bool{}
	db.stagingGen = 1

	const total = 20
	const midIdx = 10
	pool := make([]*models.Mock, 0, total)
	for i := 0; i < total; i++ {
		name := fmt.Sprintf("uniform-write-%02d", i)
		var ts time.Time
		concurrent := false
		switch {
		case i < midIdx:
			ts = t1Start.Add(time.Duration(i+1) * 10 * time.Millisecond)
			db.ownNames[name] = true
		case i == midIdx:
			ts = t2Start.Add(2 * time.Second)
			concurrent = true
			db.concurrent[name] = true
		default:
			ts = t2Start.Add(3*time.Second + time.Duration(i)*10*time.Millisecond)
			db.ownNames[name] = true
		}
		m := makeDoorMock(
			name, nethttp.MethodPost, "http://127.0.0.1:8097/orders",
			"application/json", `{"traceId":"rec-0","item":"pen"}`,
			200, `{"id":"ok"}`, ts, concurrent,
		)
		pool = append(pool, m)
	}
	db.filtered = pool
	db.allMocks = pool

	if !integrations.RefuseLaterPauseConcurrentChangedWrite(db, pool[midIdx]) {
		t.Fatalf("fixture sanity: middle mock must be a refused later-pause Concurrent write")
	}

	ctx := context.WithValue(context.WithValue(context.Background(), ownedKey{}, ownFn), storeKey{}, db)
	bodyNoise := map[string][]string{"traceId": {".*"}}
	warmReq := makeDoorHTTPReq(t, nethttp.MethodPost, "http://127.0.0.1:8097/orders", "application/json", []byte(`{"traceId":"live-warm","item":"pen"}`))
	n := h.newStrictNoiseFor(ctx, warmReq, nil, bodyNoise, nil).withSources(db)
	if !hasGlobalNoiseMarkings(n) {
		t.Fatalf("fixture sanity: hasGlobalNoiseMarkings(n) must be true")
	}
	if !strictFitsMock(ctx, warmReq, liveDestination(ctx, warmReq), pool[0], n) {
		t.Fatalf("fixture sanity: global body noise traceId must make warmReq fit pool[0]")
	}
	if strictFitsMock(ctx, warmReq, liveDestination(ctx, warmReq), pool[0], unmaskedStrictNoise(n)) {
		t.Fatalf("fixture sanity: unmasked warmReq must NOT fit pool[0]")
	}
	if !skipLaterPauseConcurrentHTTPWrite(db, warmReq, pool[midIdx]) {
		t.Fatalf("fixture sanity: skipLaterPauseConcurrentHTTPWrite must be true for middle mock")
	}
	if h.verifying() || isDryMatch(ctx) || n.noiseStrict || n.absent != nil || n.absentNames != nil {
		t.Fatalf("fixture sanity: unexpected strict fast-path blocker verifying=%v dry=%v strict=%v absent=%v/%v", h.verifying(), isDryMatch(ctx), n.noiseStrict, n.absent != nil, n.absentNames != nil)
	}

	dynIx := h.dynPoolIx.get(db, pool, n)
	if dynIx == nil {
		t.Fatalf("expected cached dynamicPoolBucketIndex")
	}
	pk, _ := dynIx.exactPathBucket(nethttp.MethodPost, "/orders", n)
	cachedBefore, ok := dynIx.uniformPlainBucket(pk)
	if !ok || len(cachedBefore) != total {
		t.Fatalf("expected uniformPlainBucket of %d mocks, got ok=%v len=%d", total, ok, len(cachedBefore))
	}
	wantNames := make([]string, len(cachedBefore))
	for i, m := range cachedBefore {
		wantNames[i] = m.Name
	}
	if wantNames[midIdx] != pool[midIdx].Name {
		t.Fatalf("expected middle mock %s at cached index %d, got %s", pool[midIdx].Name, midIdx, wantNames[midIdx])
	}

	checkCachedUnchanged := func(stage string) {
		t.Helper()
		cachedNow, okNow := dynIx.uniformPlainBucket(pk)
		if !okNow || len(cachedNow) != len(wantNames) {
			t.Fatalf("%s: cached uniformPlainBucket ok=%v len=%d, want %d", stage, okNow, len(cachedNow), len(wantNames))
		}
		for i, want := range wantNames {
			if cachedNow[i] == nil || cachedNow[i].Name != want {
				got := "<nil>"
				if cachedNow[i] != nil {
					got = cachedNow[i].Name
				}
				t.Fatalf("%s: cached[%d] = %s, want %s (middle mock vanished or tail duplicated)", stage, i, got, want)
			}
		}
	}

	// Three sequential calls differing only in the global noise field.
	for call := 1; call <= 3; call++ {
		liveReq := makeDoorHTTPReq(
			t, nethttp.MethodPost, "http://127.0.0.1:8097/orders", "application/json",
			[]byte(fmt.Sprintf(`{"traceId":"live-seq-%d","item":"pen"}`, call)),
		)
		callN := h.newStrictNoiseFor(ctx, liveReq, nil, bodyNoise, nil).withSources(db)
		served, _, _, err := h.strictServeKnown(ctx, liveReq, pool, pool, db, callN, true, false, false, true)
		if err != nil {
			t.Fatalf("seq call %d: err=%v", call, err)
		}
		if served != nil && served.Name == pool[midIdx].Name {
			t.Fatalf("seq call %d: served later-pause Concurrent mock %s", call, served.Name)
		}
		checkCachedUnchanged(fmt.Sprintf("after seq call %d", call))
	}

	// Two concurrent calls under -race.
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for g := 0; g < 2; g++ {
		g := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			liveReq := makeDoorHTTPReq(
				t, nethttp.MethodPost, "http://127.0.0.1:8097/orders", "application/json",
				[]byte(fmt.Sprintf(`{"traceId":"live-conc-%d","item":"pen"}`, g)),
			)
			callN := h.newStrictNoiseFor(ctx, liveReq, nil, bodyNoise, nil).withSources(db)
			served, _, _, err := h.strictServeKnown(ctx, liveReq, pool, pool, db, callN, true, false, false, true)
			if err != nil {
				errs <- fmt.Errorf("conc call %d: err=%v", g, err)
				return
			}
			if served != nil && served.Name == pool[midIdx].Name {
				errs <- fmt.Errorf("conc call %d: served later-pause Concurrent mock %s", g, served.Name)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	checkCachedUnchanged("after concurrent calls")
}
