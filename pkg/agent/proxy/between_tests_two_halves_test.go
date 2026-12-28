package proxy

import (
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func makeGenericOutsideReceiptMock(name, req, resp string, at time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.GENERIC,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "generic",
				models.MetadataLifetimeKey: models.MetadataLifetimeSession,
			},
			GenericRequests: []models.Payload{{
				Origin:  models.FromClient,
				Message: []models.OutputBinary{{Type: models.String, Data: req}},
			}},
			GenericResponses: []models.Payload{{
				Origin:  models.FromServer,
				Message: []models.OutputBinary{{Type: models.String, Data: resp}},
			}},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime: models.LifetimeSession,
		},
	}
}

// TestBetweenTestsTwoHalves_SharedContractParity proves INBOX 02:54 #1-#3:
// until the next test's request goes out, every call arriving between tests --
// both Half 1 (before test-capture/begin / BeginAwaiting) and Half 2 (after
// BeginAwaiting, after TakeTestRequest, and during ServeExactTestPreSend) --
// sees identical "between tests" state (OutsideTestView=true, IsOutsideTest=true,
// TrackerAhead=false, InOpenTest=false, CurrentPauseIndex=present pause, kept
// OutsidePoolRevision, RoundMeta=RoundBetween). Once ReleaseExactTest opens
// the next test, calls of that opening test MUST see OutsideTestView=false and
// InOpenTest=true (never treated as "between tests"), while non-awaiting
// LearnBoundary(Begin) preserves TrackerAhead=true (read-twice race cure).
func TestBetweenTestsTwoHalves_SharedContractParity(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	base := time.Date(2026, 12, 28, 4, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "test-2", Start: base.Add(30 * time.Second), End: base.Add(35 * time.Second)},
	}
	t1Own := makeOutsidePauseTestMock("bt-t1", "/t/1", `{"t":1}`, base.Add(12*time.Second))
	t2Own := makeOutsidePauseTestMock("bt-t2", "/t/2", `{"t":2}`, base.Add(32*time.Second))
	p0Mock := makeOutsidePauseHTTPMock("bt-p0", "/jobs", `{"id":"00000000-0000-4000-8000-000000000001"}`, `{"p":0}`, base.Add(2*time.Second))
	p1Mock := makeOutsidePauseHTTPMock("bt-p1", "/jobs", `{"id":"00000000-0000-4000-8000-000000000002"}`, `{"p":1}`, base.Add(20*time.Second))

	mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1Own, t2Own}, []*models.Mock{p0Mock, p1Mock})
	mm.SetExactMatching(true)
	tr := learn.NewTracker()

	assertBetween := func(stage string, wantPause int, wantBeforeFirst bool) {
		t.Helper()
		call := mm.MarkCallRound()
		if call.InTest() || call.TrackerAhead() {
			t.Fatalf("%s: MarkCallRound InTest=%v TrackerAhead=%v, want false/false", stage, call.InTest(), call.TrackerAhead())
		}
		if call.BeforeFirstTest() != wantBeforeFirst {
			t.Fatalf("%s: MarkCallRound BeforeFirstTest=%v, want %v", stage, call.BeforeFirstTest(), wantBeforeFirst)
		}
		held, _ := mm.HoldToRound(call)
		if !integrations.OutsideTestView(held) {
			t.Fatalf("%s: OutsideTestView(held) = false, want true", stage)
		}
		if !integrations.IsOutsideTest(held) {
			t.Fatalf("%s: IsOutsideTest(held) = false, want true", stage)
		}
		if tat, ok := held.(integrations.TrackerAheadTeller); ok && tat.TrackerAhead() {
			t.Fatalf("%s: held.TrackerAhead() = true, want false", stage)
		}
		if otc, ok := held.(integrations.OpenTestChecker); ok && otc.InOpenTest() {
			t.Fatalf("%s: held.InOpenTest() = true, want false", stage)
		}
		if bft, ok := held.(integrations.BeforeFirstTestChecker); ok && bft.BeforeFirstTest() != wantBeforeFirst {
			t.Fatalf("%s: held.BeforeFirstTest() = %v, want %v", stage, bft.BeforeFirstTest(), wantBeforeFirst)
		}
		if cur, _, hasSched := integrations.CurrentPauseIndex(held); !hasSched || cur != wantPause {
			t.Fatalf("%s: CurrentPauseIndex = (%d, %v), want (%d, true)", stage, cur, hasSched, wantPause)
		}
		if _, _, okPool := integrations.OutsideTestPool(held, models.HTTP); !okPool {
			t.Fatalf("%s: OutsideTestPool returned ok=false, want true", stage)
		}
		if rev, okRev := integrations.OutsidePoolRevision(held, models.HTTP); !okRev || !integrations.KeptGeneration(rev) {
			t.Fatalf("%s: OutsidePoolRevision = (%d, %v), want kept generation", stage, rev, okRev)
		}
		// Scoped wrapper must agree identically.
		scoped := &scopedMockDb{MockMemDb: held}
		if !integrations.OutsideTestView(scoped) {
			t.Fatalf("%s: OutsideTestView(scoped) = false, want true", stage)
		}
	}

	// App start (Pause 0): Half 1 before test-1 capture, then Half 2 after test-1 BeginAwaiting.
	mm.ServeExactPool(models.PoolKeyNone, poolNames)
	assertBetween("pause0_half1_before_begin_awaiting", 0, true)

	mm.LearnBoundary(tr, (*learn.Tracker).BeginAwaiting)
	assertBetween("pause0_half2a_after_begin_awaiting", 0, true)

	// Open and complete test-1.
	tr.GiveRequest(&models.TestRequest{Test: "test-1"})
	mm.ServeExactTestPreSend("test-1", []*models.Mock{t1Own}, nil, true, nil, nil)
	assertBetween("pause0_half2c_presend", 0, true)
	mm.ReleaseExactTest("test-1", time.Now())
	time.Sleep(time.Millisecond)
	t1Call := mm.MarkCallRound()
	t1Held, _ := mm.HoldToRound(t1Call)
	if integrations.OutsideTestView(t1Held) || !t1Call.InTest() {
		t.Fatalf("open test-1: OutsideTestView=%v InTest=%v, want false/true", integrations.OutsideTestView(t1Held), t1Call.InTest())
	}
	mm.LearnBoundary(tr, (*learn.Tracker).End)
	mm.ServeExactPool(models.PoolKeyNone, poolNames)

	// Pause 1 Half 1 (before test-2's /test-capture/begin).
	assertBetween("pause1_half1_before_begin_awaiting", 1, false)

	// Pause 1 Half 2a (after test-2's /test-capture/begin -> BeginAwaiting, BEFORE TakeTestRequest).
	mm.LearnBoundary(tr, (*learn.Tracker).BeginAwaiting)
	assertBetween("pause1_half2a_after_begin_awaiting", 1, false)

	// Pause 1 Half 2b (after TakeTestRequest / GiveRequest, BEFORE ServeExactTestPreSend).
	tr.GiveRequest(&models.TestRequest{Test: "test-2"})
	assertBetween("pause1_half2b_after_give_before_presend", 1, false)

	// Pause 1 Half 2c (after ServeExactTestPreSend, BEFORE ReleaseExactTest).
	mm.ServeExactTestPreSend("test-2", []*models.Mock{t2Own}, nil, true, nil, nil)
	assertBetween("pause1_half2c_presend", 1, false)
	if meta, okMeta := mm.RoundMeta(tr); !okMeta || meta.Open || meta.Test != "" || meta.Phase != integrations.RoundBetween {
		t.Fatalf("pause1_half2c RoundMeta = (ok=%v open=%v test=%q phase=%v), want (true, false, \"\", RoundBetween)", okMeta, meta.Open, meta.Test, meta.Phase)
	}

	// Post-release: Test 2's own call MUST be in-test, NEVER "between tests".
	cutoff := time.Now()
	mm.ReleaseExactTest("test-2", cutoff)
	time.Sleep(time.Millisecond)
	t2Call := mm.MarkCallRound()
	if !t2Call.InTest() || t2Call.TrackerAhead() {
		t.Fatalf("post-release test-2: InTest=%v TrackerAhead=%v, want true/false", t2Call.InTest(), t2Call.TrackerAhead())
	}
	t2Held, _ := mm.HoldToRound(t2Call)
	if integrations.OutsideTestView(t2Held) {
		t.Fatalf("post-release test-2: OutsideTestView = true, want false")
	}
	if otc, ok := t2Held.(integrations.OpenTestChecker); ok && !otc.InOpenTest() {
		t.Fatalf("post-release test-2: InOpenTest = false, want true")
	}

	// Non-awaiting LearnBoundary(Begin) MUST keep TrackerAhead=true (read-twice race cure).
	mm.LearnBoundary(tr, (*learn.Tracker).End)
	mm.ServeExactPool(models.PoolKeyNone, poolNames)
	mm.LearnBoundary(tr, (*learn.Tracker).Begin)
	nonAwaitCall := mm.MarkCallRound()
	if !nonAwaitCall.TrackerAhead() {
		t.Fatalf("non-awaiting Begin: MarkCallRound.TrackerAhead() = false, want true (read-twice cure preserved)")
	}
	nonAwaitHeld, _ := mm.HoldToRound(nonAwaitCall)
	if integrations.OutsideTestView(nonAwaitHeld) {
		t.Fatalf("non-awaiting Begin: OutsideTestView = true, want false")
	}
}

// TestBetweenTestsTwoHalves_HTTP11AndGenericSameAnswer reproduces both
// [prbatch] 04:02/04:05 live failures (HTTP/1.1 never-recorded writes answered
// in Half 2 while refused in Half 1; Generic/SQL-Server data-free receipt
// refused in Half 2 while answered in Half 1) and proves Half 1 == Half 2.
func TestBetweenTestsTwoHalves_HTTP11AndGenericSameAnswer(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	base := time.Date(2026, 12, 28, 4, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "test-2", Start: base.Add(30 * time.Second), End: base.Add(35 * time.Second)},
	}

	t.Run("http11_never_recorded_writes_refused_in_both_halves", func(t *testing.T) {
		runHalf := func(t *testing.T, half2 bool) []int {
			t.Helper()
			t1Own := makeOutsidePauseTestMock("h1-t1", "/t/1", `{"t":1}`, base.Add(12*time.Second))
			t2Own := makeOutsidePauseTestMock("h1-t2", "/t/2", `{"t":2}`, base.Add(32*time.Second))
			// Two recorded writes in Pause 2 (0 in Pause 1) with distinct
			// data-bearing responses: a write arriving in Pause 1 (either
			// Half 1 before /test-capture/begin or Half 2 after BeginAwaiting)
			// must NEVER steal Pause 2's recordings.
			w1 := makeOutsidePauseHTTPMock("h1-w1", "/orders", fmt.Sprintf(`{"id":%q,"op":"create"}`, uuidFor(210, 1)), `{"saved":"p2-1"}`, base.Add(40*time.Second))
			w2 := makeOutsidePauseHTTPMock("h1-w2", "/orders", fmt.Sprintf(`{"id":%q,"op":"create"}`, uuidFor(210, 2)), `{"saved":"p2-2"}`, base.Add(41*time.Second))

			mm, poolNames := setupOutsidePauseStore(t, windows, []*models.Mock{t1Own, t2Own}, []*models.Mock{w1, w2})
			mm.SetExactMatching(true)
			tr := learn.NewTracker()
			parser := httpint.New(zap.NewNop())

			// Complete test-1, enter Pause 1 pool.
			mm.LearnBoundary(tr, (*learn.Tracker).BeginAwaiting)
			tr.GiveRequest(&models.TestRequest{Test: "test-1"})
			mm.ServeExactTest("test-1", []*models.Mock{t1Own})
			mm.LearnBoundary(tr, (*learn.Tracker).End)
			mm.ServeExactPool(models.PoolKeyNone, poolNames)

			if half2 {
				// Second half of "between tests": /test-capture/begin opened test-2 capture!
				mm.LearnBoundary(tr, (*learn.Tracker).BeginAwaiting)
			}

			hdr := map[string]string{"Content-Type": "application/json"}
			statuses := make([]int, 0, 3)
			for i := 0; i < 3; i++ {
				body := fmt.Sprintf(`{"id":%q,"op":"create"}`, uuidFor(220, i+1))
				st, _ := sendRealStoreHTTP(t, parser, mm, http.MethodPost, "api.pause.local", "/orders", hdr, body)
				statuses = append(statuses, st)
			}
			return statuses
		}

		half1 := runHalf(t, false)
		half2 := runHalf(t, true)
		for i := range half1 {
			if half1[i] == http.StatusOK {
				t.Fatalf("Half 1 never-recorded write %d unexpectedly answered 200", i)
			}
			if half2[i] != half1[i] {
				t.Fatalf("Half 2 write %d status = %d, Half 1 = %d (must match identically)", i, half2[i], half1[i])
			}
		}
	})

	t.Run("generic_receipt_writes_answered_in_both_halves", func(t *testing.T) {
		runGenericHalf := func(t *testing.T, half2 bool) bool {
			t.Helper()
			t1Own := makeGenericOutsideReceiptMock("gen-t1", "SELECT 1", "ROW-1", base.Add(12*time.Second))
			t1Own.TestModeInfo.IsFiltered = true
			t1Own.TestModeInfo.Lifetime = models.LifetimePerTest
			t2Own := makeGenericOutsideReceiptMock("gen-t2", "SELECT 2", "ROW-2", base.Add(32*time.Second))
			t2Own.TestModeInfo.IsFiltered = true
			t2Own.TestModeInfo.Lifetime = models.LifetimePerTest
			rec1 := makeGenericOutsideReceiptMock("gen-rcpt-1", "INSERT INTO audit VALUES ('9f3c7e1a-4b2d-48e5-9c10-7a6b5d4e3f21')", "OK", base.Add(20*time.Second))
			rec2 := makeGenericOutsideReceiptMock("gen-rcpt-2", "INSERT INTO audit VALUES ('550e8400-e29b-41d4-a716-446655440000')", "OK", base.Add(21*time.Second))

			mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SeedRecordedWindows(windows)
			allRec := []*models.Mock{t1Own, t2Own, rec1, rec2}
			mm.SetRecordedAll(func(visit func(string, func() (*models.Mock, error)) bool) error {
				for _, rec := range allRec {
					r := rec
					if !visit(r.Name, func() (*models.Mock, error) { return r, nil }) {
						break
					}
				}
				return nil
			})
			mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, []*models.Mock{rec1, rec2}, models.BaseTime, base.Add(time.Hour))
			tr := learn.NewTracker()

			// Complete test-1, enter Pause 1 pool.
			mm.LearnBoundary(tr, (*learn.Tracker).BeginAwaiting)
			tr.GiveRequest(&models.TestRequest{Test: "test-1"})
			mm.ServeExactTest("test-1", []*models.Mock{t1Own})
			mm.LearnBoundary(tr, (*learn.Tracker).End)
			mm.ServeExactPool(models.PoolKeyNone, []string{rec1.Name, rec2.Name})

			if half2 {
				mm.LearnBoundary(tr, (*learn.Tracker).BeginAwaiting)
			}

			miss := genericServe(t, mm, "INSERT INTO audit VALUES ('e4a1b8c2-7d3f-49a6-8b5e-1c2d3e4f5a60')")
			return miss == nil
		}

		ok1 := runGenericHalf(t, false)
		ok2 := runGenericHalf(t, true)
		if !ok1 || ok2 != ok1 {
			t.Fatalf("generic receipt: Half 1 ok=%v, Half 2 ok=%v; want both true", ok1, ok2)
		}
	})

	t.Run("generic_writes_never_recorded_refused_in_both_halves", func(t *testing.T) {
		runGenericWriteHalf := func(t *testing.T, half2 bool) []bool {
			t.Helper()
			t1Own := makeGenericOutsideReceiptMock("gw-t1", "SELECT 1", "ROW-1", base.Add(12*time.Second))
			t1Own.TestModeInfo.IsFiltered = true
			t1Own.TestModeInfo.Lifetime = models.LifetimePerTest
			t2Own := makeGenericOutsideReceiptMock("gw-t2", "SELECT 2", "ROW-2", base.Add(32*time.Second))
			t2Own.TestModeInfo.IsFiltered = true
			t2Own.TestModeInfo.Lifetime = models.LifetimePerTest
			// Two data-bearing writes in Pause 2 (0 in Pause 1): neither Half 1
			// nor Half 2 in Pause 1 may steal Pause 2's data-bearing recordings.
			w1 := makeGenericOutsideReceiptMock("gw-p2-1", `PUT {"id":"11111111-1111-4111-8111-111111111111","op":"save"}`, `{"saved":"p2-1"}`, base.Add(40*time.Second))
			w2 := makeGenericOutsideReceiptMock("gw-p2-2", `PUT {"id":"22222222-2222-4222-8222-222222222222","op":"save"}`, `{"saved":"p2-2"}`, base.Add(41*time.Second))

			mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SeedRecordedWindows(windows)
			mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, []*models.Mock{w1, w2}, models.BaseTime, base.Add(time.Hour))
			tr := learn.NewTracker()

			mm.LearnBoundary(tr, (*learn.Tracker).BeginAwaiting)
			tr.GiveRequest(&models.TestRequest{Test: "test-1"})
			mm.ServeExactTest("test-1", []*models.Mock{t1Own})
			mm.LearnBoundary(tr, (*learn.Tracker).End)
			mm.ServeExactPool(models.PoolKeyNone, []string{w1.Name, w2.Name})

			if half2 {
				mm.LearnBoundary(tr, (*learn.Tracker).BeginAwaiting)
			}

			out := make([]bool, 0, 3)
			for i := 0; i < 3; i++ {
				req := fmt.Sprintf(`PUT {"id":%q,"op":"save"}`, uuidFor(330, i+1))
				miss := genericServe(t, mm, req)
				out = append(out, miss == nil)
			}
			return out
		}

		ans1 := runGenericWriteHalf(t, false)
		ans2 := runGenericWriteHalf(t, true)
		for i := range ans1 {
			if ans1[i] {
				t.Fatalf("Half 1 generic write %d unexpectedly answered", i)
			}
			if ans2[i] != ans1[i] {
				t.Fatalf("generic write %d: Half 1 answered=%v, Half 2 answered=%v; want both false", i, ans1[i], ans2[i])
			}
		}
	})

	t.Run("generic_reads_same_answer_in_both_halves", func(t *testing.T) {
		runGenericReadHalf := func(t *testing.T, half2 bool) bool {
			t.Helper()
			t1Own := makeGenericOutsideReceiptMock("gr-t1", "GET t1:key", "VAL-T1", base.Add(12*time.Second))
			t1Own.TestModeInfo.IsFiltered = true
			t1Own.TestModeInfo.Lifetime = models.LifetimePerTest
			t2Own := makeGenericOutsideReceiptMock("gr-t2", "GET t2:key", "VAL-T2", base.Add(32*time.Second))
			t2Own.TestModeInfo.IsFiltered = true
			t2Own.TestModeInfo.Lifetime = models.LifetimePerTest
			r1 := makeGenericOutsideReceiptMock("gr-p1-1", "GET item:11111111-1111-4111-8111-111111111111", "VAL-1", base.Add(20*time.Second))
			r2 := makeGenericOutsideReceiptMock("gr-p1-2", "GET item:22222222-2222-4222-8222-222222222222", "VAL-2", base.Add(21*time.Second))

			mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SeedRecordedWindows(windows)
			mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, []*models.Mock{r1, r2}, models.BaseTime, base.Add(time.Hour))
			tr := learn.NewTracker()

			mm.LearnBoundary(tr, (*learn.Tracker).BeginAwaiting)
			tr.GiveRequest(&models.TestRequest{Test: "test-1"})
			mm.ServeExactTest("test-1", []*models.Mock{t1Own})
			mm.LearnBoundary(tr, (*learn.Tracker).End)
			mm.ServeExactPool(models.PoolKeyNone, []string{r1.Name, r2.Name})

			if half2 {
				mm.LearnBoundary(tr, (*learn.Tracker).BeginAwaiting)
			}

			// Verify outside view stays true in Half 2 (never taking the slow
			// in-test genericOutsideToInsideClockMismatch path) and read answer
			// matches Half 1 identically.
			call := mm.MarkCallRound()
			held, _ := mm.HoldToRound(call)
			if !integrations.OutsideTestView(held) {
				t.Fatalf("generic read half2=%v: OutsideTestView = false, want true", half2)
			}
			miss := genericServe(t, mm, "GET item:aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
			return miss == nil
		}

		ok1 := runGenericReadHalf(t, false)
		ok2 := runGenericReadHalf(t, true)
		if ok2 != ok1 {
			t.Fatalf("generic read: Half 1 answered=%v, Half 2 answered=%v; want identical", ok1, ok2)
		}
	})
}

// TestBetweenTestsTwoHalves_ConcurrentTransitionRace verifies under -race that
// concurrent Half 2a calls racing with TakeTestRequest -> ServeExactTestPreSend
// -> ReleaseExactTest never see or consume the opening test's owned recording,
// and the opening test's post-release call consumes it cleanly.
func TestBetweenTestsTwoHalves_ConcurrentTransitionRace(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	base := time.Date(2026, 12, 28, 4, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "test-2", Start: base.Add(30 * time.Second), End: base.Add(35 * time.Second)},
	}
	t1Own := testPreSendMock("race-t1", models.MySQL, base.Add(12*time.Second))
	t2Own := testPreSendMock("race-t2", models.MySQL, base.Add(32*time.Second))
	poolMock := testPreSendMock("race-pool", models.MySQL, base.Add(20*time.Second))
	poolMock.TestModeInfo.Lifetime = models.LifetimeSession

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SeedRecordedWindows(windows)
	mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, []*models.Mock{poolMock}, models.BaseTime, base.Add(time.Hour))
	tr := learn.NewTracker()

	// Complete test-1 and enter Half 2a (BeginAwaiting on poolView).
	mm.LearnBoundary(tr, (*learn.Tracker).BeginAwaiting)
	tr.GiveRequest(&models.TestRequest{Test: "test-1"})
	mm.ServeExactTest("test-1", []*models.Mock{t1Own})
	mm.LearnBoundary(tr, (*learn.Tracker).End)
	mm.ServeExactPool(models.PoolKeyNone, []string{poolMock.Name})
	mm.LearnBoundary(tr, (*learn.Tracker).BeginAwaiting)

	const workers = 32
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	// Capture all 32 Half 2a call rounds BEFORE ServeExactTestPreSend.
	calls := make([]integrations.CallRound, workers)
	for i := 0; i < workers; i++ {
		calls[i] = mm.MarkCallRound()
	}

	// Race Half 2a HoldToRound + reads + consume attempts against transition to test-2.
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		c := calls[i]
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			held, _ := mm.HoldToRound(c)
			if !integrations.OutsideTestView(held) {
				errs <- fmt.Errorf("Half 2a call got OutsideTestView=false during transition")
				return
			}
			filt, err := held.GetPerTestMocksInWindow()
			if err != nil {
				errs <- err
				return
			}
			for _, mk := range filt {
				if mk.Name == t2Own.Name {
					errs <- fmt.Errorf("Half 2a call saw test-2 owned mock %s", t2Own.Name)
					return
				}
			}
			if held.DeleteFilteredMock(*t2Own) {
				errs <- fmt.Errorf("Half 2a call consumed test-2 owned mock %s", t2Own.Name)
				return
			}
		}()
	}

	close(start)
	tr.GiveRequest(&models.TestRequest{Test: "test-2"})
	mm.ServeExactTestPreSend("test-2", []*models.Mock{t2Own}, nil, true, nil, nil)
	cutoff := time.Now().Add(2 * time.Millisecond)
	mm.ReleaseExactTest("test-2", cutoff)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	time.Sleep(5 * time.Millisecond)
	t2Call := mm.MarkCallRound()
	t2Held, _ := mm.HoldToRound(t2Call)
	if integrations.OutsideTestView(t2Held) {
		t.Fatal("test-2 post-release call got OutsideTestView=true, want false")
	}
	if !t2Held.DeleteFilteredMock(*t2Own) {
		t.Fatal("test-2 post-release call could not consume its own mock")
	}
}
