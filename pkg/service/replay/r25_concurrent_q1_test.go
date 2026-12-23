package replay

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func mongoFindMock(name string, ms int64, qty int) *models.Mock {
	return &models.Mock{
		Name: name,
		Kind: shareKind,
		Spec: models.MockSpec{
			ReqTimestampMock: time.UnixMilli(ms),
			Metadata: map[string]string{
				"stmt": "FIND items",
				"req":  "filter=all",
				"ans":  fmt.Sprintf("qty=%d", qty),
			},
			MongoResponses: []models.MongoResponse{{
				Message: &models.MongoOpMessage{
					Sections: []string{
						fmt.Sprintf(`{ SectionSingle msg: {"cursor":{"firstBatch":[{"item":"widget","qty":{"$numberInt":"%d"}}]},"ok":{"$numberDouble":"1.0"}} }`, qty),
					},
				},
			}},
		},
	}
}

func httpTestCaseWithBody(name, body string) *models.TestCase {
	return &models.TestCase{
		Name: name,
		Kind: models.HTTP,
		HTTPResp: models.HTTPResp{
			StatusCode: 200,
			Body:       body,
		},
	}
}

// TestR25_Q1_UniqueRecordedResponsePairingSettlesAsProven verifies [plg-87] Q1:
// when overlapping tests issue byte-identical requests that received distinct
// recorded answers (e.g., qty=1..4 in java-mongo-5014 Scenario D), learn-time
// settlement pairs each mock with the test whose RECORDED response carries its
// distinct value. One consistent pairing => proven (pinned), even when replay
// executes the tests in a different order than recording.
func TestR25_Q1_UniqueRecordedResponsePairingSettlesAsProven(t *testing.T) {
	registerShareKeys(t)

	m1 := mongoFindMock("mock-1", 100, 1)
	m2 := mongoFindMock("mock-2", 200, 2)
	m3 := mongoFindMock("mock-3", 300, 3)
	m4 := mongoFindMock("mock-4", 400, 4)

	groups := []models.ConcurrencyGroup{{ID: "g1", Tests: []string{"test-1", "test-2", "test-3", "test-4"}}}
	mappings := map[string][]models.MockEntry{
		"test-1": {shEntry(m1, "g1"), shEntry(m2, "g1"), shEntry(m3, "g1"), shEntry(m4, "g1")},
		"test-2": {},
		"test-3": {},
		"test-4": {},
	}
	testCases := []*models.TestCase{
		httpTestCaseWithBody("test-1", `{"item":"widget","qty":3}`),
		httpTestCaseWithBody("test-2", `{"item":"widget","qty":1}`),
		httpTestCaseWithBody("test-3", `{"item":"widget","qty":4}`),
		httpTestCaseWithBody("test-4", `{"item":"widget","qty":2}`),
	}

	p := newExactPlan(mappings, nil, []*models.Mock{m1, m2, m3, m4})
	p.share = sharePlanOf(concurrencyOf(groups, mappings, nil), nil, []*models.Mock{m1, m2, m3, m4})
	p.share.setRecordedResponses(testCases)
	p.shareConcurrent(mappings)

	// Pre-pairing must serve each test ONLY its uniquely paired mock regardless
	// of replay order (even reversed: test-4, test-3, test-2, test-1).
	wantServing := map[string][]string{
		"test-1": {"mock-3"},
		"test-2": {"mock-1"},
		"test-3": {"mock-4"},
		"test-4": {"mock-2"},
	}
	for test, want := range wantServing {
		if got := p.concurrentServing(test); !reflect.DeepEqual(got, want) {
			t.Fatalf("concurrentServing(%s) = %v, want %v", test, got, want)
		}
	}

	// Simulate reversed replay execution order and verify settlement pins every
	// mock as proven, with zero failures and OrderAssumed == false.
	consumers := map[string][]string{}
	var results []models.TestResult
	for _, tc := range []struct{ test, mock string }{
		{"test-4", "mock-2"},
		{"test-3", "mock-4"},
		{"test-2", "mock-1"},
		{"test-1", "mock-3"},
	} {
		p.share.noteRun(tc.test, true)
		p.noteShares(tc.test, []models.MockState{used(tc.mock)}, nil)
		consumers[tc.mock] = append(consumers[tc.mock], tc.test)
		results = append(results, models.TestResult{TestCaseID: tc.test, Status: models.TestStatusPassed})
	}
	charged := p.settleShares(nil, results, consumers, true, nil)
	if len(charged) != 0 {
		t.Fatalf("uniquely paired Q1 class must not charge/fail any test, got charged=%v", charged)
	}
	gotShares, ok := p.setShares(models.TestSetStatusPassed)
	if !ok || gotShares.State != models.SharesComplete {
		t.Fatalf("setShares = (%+v, %v), want SharesComplete", gotShares, ok)
	}
	wantPins := map[string]string{
		"mock-1": "test-2",
		"mock-2": "test-4",
		"mock-3": "test-1",
		"mock-4": "test-3",
	}
	if !reflect.DeepEqual(gotShares.Pins, wantPins) {
		t.Fatalf("Pins = %v, want %v", gotShares.Pins, wantPins)
	}
	if len(gotShares.Moves) != 0 {
		t.Fatalf("uniquely paired Q1 class must have no unresolved Moves, got %+v", gotShares.Moves)
	}
	for _, r := range results {
		if r.Status != models.TestStatusPassed || r.OrderAssumed {
			t.Fatalf("test %s = (status=%s, orderAssumed=%v), want (PASSED, false)", r.TestCaseID, r.Status, r.OrderAssumed)
		}
	}
}

// TestR25_Q1_NoUniquePairingFailsAmbiguousNamingBothCandidates verifies
// Rule (2): when overlapping tests make byte-identical requests with
// different answers and NO unique pairing exists from the recorded responses,
// Keploy NEVER passes green by luck — it charges both tests FAILED with
// MissConcurrentAmbiguous naming both candidate mocks, and marks the entries
// MockEntryUnresolvedAmbiguous so subsequent strict replays also fail closed.
func TestR25_Q1_NoUniquePairingFailsAmbiguousNamingBothCandidates(t *testing.T) {
	registerShareKeys(t)

	m1 := mongoFindMock("mock-1", 100, 1)
	m2 := mongoFindMock("mock-2", 200, 2)
	groups := []models.ConcurrencyGroup{{ID: "g1", Tests: []string{"test-1", "test-2"}}}
	mappings := map[string][]models.MockEntry{
		"test-1": {shEntry(m1, "g1"), shEntry(m2, "g1")},
		"test-2": {},
	}
	// Recorded responses do NOT carry distinguishing qty values (both return ok:true).
	testCases := []*models.TestCase{
		httpTestCaseWithBody("test-1", `{"ok":true}`),
		httpTestCaseWithBody("test-2", `{"ok":true}`),
	}

	p := newExactPlan(mappings, nil, []*models.Mock{m1, m2})
	p.share = sharePlanOf(concurrencyOf(groups, mappings, nil), nil, []*models.Mock{m1, m2})
	p.share.setRecordedResponses(testCases)
	p.shareConcurrent(mappings)

	// Without unique pairing, both tests still receive candidates in recorded order.
	if got := p.concurrentServing("test-1"); !reflect.DeepEqual(got, []string{"mock-1", "mock-2"}) {
		t.Fatalf("concurrentServing(test-1) = %v, want [mock-1 mock-2]", got)
	}

	p.share.noteRun("test-1", true)
	p.noteShares("test-1", []models.MockState{used("mock-1")}, nil)
	p.share.noteRun("test-2", true)
	p.noteShares("test-2", []models.MockState{used("mock-2")}, nil)
	results := []models.TestResult{
		{TestCaseID: "test-1", Status: models.TestStatusPassed},
		{TestCaseID: "test-2", Status: models.TestStatusPassed},
	}
	charged := p.settleShares(nil, results, map[string][]string{"mock-1": {"test-1"}, "mock-2": {"test-2"}}, true, nil)
	if !reflect.DeepEqual(charged, []string{"test-1", "test-2"}) {
		t.Fatalf("ambiguous class must charge both tests, got charged=%v", charged)
	}
	gotShares, _ := p.setShares(models.TestSetStatusFailed)
	if len(gotShares.Pins) != 0 {
		t.Fatalf("ambiguous mocks must NOT be pinned, got %+v", gotShares.Pins)
	}
	wantMoves := map[string]models.ShareMove{
		"mock-1": {To: "test-1", Marker: models.MockEntryUnresolvedAmbiguous},
		"mock-2": {To: "test-2", Marker: models.MockEntryUnresolvedAmbiguous},
	}
	if !reflect.DeepEqual(gotShares.Moves, wantMoves) {
		t.Fatalf("Moves = %+v, want %+v", gotShares.Moves, wantMoves)
	}
	for _, r := range results {
		if r.Status != models.TestStatusFailed {
			t.Fatalf("test %s status = %s, want FAILED", r.TestCaseID, r.Status)
		}
		if len(r.FailureInfo.UnmatchedCalls) == 0 || r.FailureInfo.UnmatchedCalls[0].Reason != models.MissConcurrentAmbiguous {
			t.Fatalf("test %s unmatched calls = %+v, want MissConcurrentAmbiguous", r.TestCaseID, r.FailureInfo.UnmatchedCalls)
		}
		if !reflect.DeepEqual(r.FailureInfo.UnmatchedCalls[0].Concurrent.Class, []string{"mock-1", "mock-2"}) {
			t.Fatalf("test %s Concurrent.Class = %v, want [mock-1 mock-2]", r.TestCaseID, r.FailureInfo.UnmatchedCalls[0].Concurrent.Class)
		}
	}

	// Verify subsequent strict replay (annotateConcurrent) keeps failing ambiguous tests.
	e1 := shEntry(m1, "g1")
	e1.Unresolved = models.MockEntryUnresolvedAmbiguous
	e2 := shEntry(m2, "g1")
	e2.Unresolved = models.MockEntryUnresolvedAmbiguous
	strictMap := map[string][]models.MockEntry{"test-1": {e1}, "test-2": {e2}}
	pStrict := newExactPlan(strictMap, nil, []*models.Mock{m1, m2})
	pStrict.share = sharePlanOf(concurrencyOf(groups, strictMap, nil), nil, []*models.Mock{m1, m2})
	strictResults := []models.TestResult{
		{TestCaseID: "test-1", Status: models.TestStatusPassed},
		{TestCaseID: "test-2", Status: models.TestStatusPassed},
	}
	if strictCharged := pStrict.annotateConcurrent(nil, strictResults, nil); !reflect.DeepEqual(strictCharged, []string{"test-1", "test-2"}) {
		t.Fatalf("strict replay must fail unresolved-ambiguous tests, got charged=%v", strictCharged)
	}
}

// TestR25_Q1_LiveResponseIsNeverConsulted verifies that settlement strictly
// uses the RECORDED test responses and NEVER consults live replay responses
// (in models.TestResult.Result.BodyResult), so a regressed live response cannot
// steer pairing to hide itself.
func TestR25_Q1_LiveResponseIsNeverConsulted(t *testing.T) {
	registerShareKeys(t)

	m1 := mongoFindMock("mock-1", 100, 1)
	m2 := mongoFindMock("mock-2", 200, 2)
	groups := []models.ConcurrencyGroup{{ID: "g1", Tests: []string{"test-1", "test-2"}}}
	mappings := map[string][]models.MockEntry{
		"test-1": {shEntry(m1, "g1"), shEntry(m2, "g1")},
		"test-2": {},
	}
	// Recorded responses do NOT disambiguate qty.
	testCases := []*models.TestCase{
		httpTestCaseWithBody("test-1", `{"status":"done"}`),
		httpTestCaseWithBody("test-2", `{"status":"done"}`),
	}
	p := newExactPlan(mappings, nil, []*models.Mock{m1, m2})
	p.share = sharePlanOf(concurrencyOf(groups, mappings, nil), nil, []*models.Mock{m1, m2})
	p.share.setRecordedResponses(testCases)
	p.shareConcurrent(mappings)

	p.share.noteRun("test-1", true)
	p.noteShares("test-1", []models.MockState{used("mock-1")}, nil)
	p.share.noteRun("test-2", true)
	p.noteShares("test-2", []models.MockState{used("mock-2")}, nil)

	// Even if live replay responses contain qty=2 and qty=1 (which would have
	// uniquely paired if consulted!), settlement MUST ignore live responses and
	// mark the class ambiguous (not pinned!).
	results := []models.TestResult{
		{
			TestCaseID: "test-1",
			Status:     models.TestStatusPassed,
			Result:     models.Result{BodyResult: []models.BodyResult{{Normal: true, Actual: `{"qty":2}`}}},
		},
		{
			TestCaseID: "test-2",
			Status:     models.TestStatusPassed,
			Result:     models.Result{BodyResult: []models.BodyResult{{Normal: true, Actual: `{"qty":1}`}}},
		},
	}
	charged := p.settleShares(nil, results, map[string][]string{"mock-1": {"test-1"}, "mock-2": {"test-2"}}, true, nil)
	if len(charged) != 2 {
		t.Fatalf("expected both tests charged ambiguous, got charged=%v", charged)
	}
	gotShares, _ := p.setShares(models.TestSetStatusFailed)
	if len(gotShares.Pins) != 0 {
		t.Fatalf("live response was consulted to create Pins=%+v; must never use live responses", gotShares.Pins)
	}
	if gotShares.Moves["mock-1"].Marker != models.MockEntryUnresolvedAmbiguous {
		t.Fatalf("expected ambiguous marker when recorded responses do not disambiguate, got %+v", gotShares.Moves)
	}
}
