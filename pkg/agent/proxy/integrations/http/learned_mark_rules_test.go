package http

import (
	"bytes"
	"context"
	"fmt"
	nethttp "net/http"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// learnedMarkRulesMockDb extends concurrentMaskedMockDb with OwnedLister and
// ExactConsumedReader (matching MockManager in live replay) plus an optional
// incomplete-range toggle to verify Rule 5 never refuses on incomplete stats.
type learnedMarkRulesMockDb struct {
	concurrentMaskedMockDb
	incompleteRange bool
	ramResidentOnly bool
}

func (db *learnedMarkRulesMockDb) OwnedRecordings() (uint64, []*models.Mock, bool) {
	db.mu.Lock()
	defer db.mu.Unlock()
	out := make([]*models.Mock, 0, len(db.filtered))
	for _, m := range db.filtered {
		if m != nil && db.ownNames[m.Name] {
			out = append(out, m)
		}
	}
	return db.setGen, out, true
}

func (db *learnedMarkRulesMockDb) ConsumedTestMocks() []*models.Mock {
	db.mu.Lock()
	defer db.mu.Unlock()
	var out []*models.Mock
	for _, m := range db.filtered {
		if m != nil && db.consumed[m.Name] {
			out = append(out, m)
		}
	}
	return out
}

func (db *learnedMarkRulesMockDb) RangeRecordedSetRequestsOnly(base integrations.MockMemDb, kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if db.incompleteRange || db.ramResidentOnly {
		return false, nil
	}
	return db.concurrentMaskedMockDb.RangeRecordedSetRequestsOnly(base, kind, visit)
}

func (db *learnedMarkRulesMockDb) RangeAllRecordedSetRequestsOnly(base integrations.MockMemDb, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if db.incompleteRange {
		return false, nil
	}
	return db.concurrentMaskedMockDb.RangeAllRecordedSetRequestsOnly(base, visit)
}

func makeLearnedMarkHTTPMock(name, body, receipt string, ts time.Time, reqBodyNoise map[string][]string) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    name,
		Spec: models.MockSpec{
			ReqTimestampMock: ts,
			ReqBodyNoise:     reqBodyNoise,
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://127.0.0.1:8097/sms",
				Header: map[string]string{
					"Host":         "127.0.0.1:8097",
					"Content-Type": "application/json",
				},
				Body: body,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: nethttp.StatusOK,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       fmt.Sprintf(`{"receipt":%s}`, receipt),
			},
		},
		TestModeInfo: models.TestModeInfo{
			IsFiltered: true,
			Lifetime:   models.LifetimePerTest,
			Consume:    models.ConsumeReuse,
		},
	}
}

func makeLearnedMarkHTTPReq(t *testing.T, body string) *req {
	t.Helper()
	httpReq, err := nethttp.NewRequest("POST", "http://127.0.0.1:8097/sms", bytes.NewBufferString(body))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	httpReq.Host = "127.0.0.1:8097"
	httpReq.Header.Set("Host", "127.0.0.1:8097")
	httpReq.Header.Set("Content-Type", "application/json")
	return &req{
		method: "POST",
		url:    httpReq.URL,
		header: httpReq.Header,
		body:   []byte(body),
	}
}

// dispatchHTTPLearnedThenStrict runs the same decode.go replay order:
// learnedMatchOf first (when opts.Learn is active), then matchServing ->
// strictServeKnown on miss.
func dispatchHTTPLearnedThenStrict(
	t *testing.T,
	h *HTTP,
	db *learnedMarkRulesMockDb,
	input *req,
	userBodyNoise map[string][]string,
) (*models.Mock, bool) {
	t.Helper()
	ctx := withLiveDestination(context.Background(), destination{host: "127.0.0.1:8097"})
	opts := models.OutgoingOptions{Learn: true}
	learnN := h.newLearnNoise(opts, userBodyNoise, nil).withSources(db)
	stub, err := h.learnedMatchOf(ctx, input, db, db, learnN, opts)
	if err != nil {
		t.Fatalf("learnedMatchOf error: %v", err)
	}
	if stub != nil {
		return stub, true
	}
	var how servedAs
	ok, stub, _, err := h.matchServing(ctx, &how, input, db, db, nil, userBodyNoise, nil, true, false, false, true, true)
	if err != nil {
		t.Fatalf("matchServing error: %v", err)
	}
	return stub, ok
}

func buildRepeatingCustomerSet(t0 time.Time, openMocks []*models.Mock) []*models.Mock {
	all := make([]*models.Mock, 0, len(openMocks)+6)
	for i := 0; i < 3; i++ {
		ts := t0.Add(-time.Duration(10-i) * time.Second)
		all = append(all,
			makeLearnedMarkHTTPMock(fmt.Sprintf("other-a-%d", i), `{"customer":"cust-a","last4":"4539"}`, fmt.Sprintf("60%d1", i), ts, nil),
			makeLearnedMarkHTTPMock(fmt.Sprintf("other-b-%d", i), `{"customer":"cust-b","last4":"8812"}`, fmt.Sprintf("60%d2", i), ts.Add(10*time.Millisecond), nil),
		)
	}
	all = append(all, openMocks...)
	return all
}

func newDeliveredPhoneFake(t *testing.T) *mocknoise.DeliveredFakes {
	t.Helper()
	fakes := mocknoise.NewDeliveredFakes()
	fakes.AddFromMock(&models.Mock{
		Kind: models.HTTP,
		Name: "read-phone",
		Spec: models.MockSpec{
			Metadata: map[string]string{"keployPIIFields": "phone: response.body.phone"},
			HTTPReq:  &models.HTTPReq{Method: models.Method("GET"), URL: "http://127.0.0.1:8097/phone"},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"phone":"+919202260202"}`},
		},
	})
	return fakes
}

func TestHTTPLearnedMarkRules_Test2_BFirstOrMiddleDoesNotStealSecondA(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)

	for _, mode := range []string{"marks-b", "marks-all"} {
		t.Run(mode, func(t *testing.T) {
			var mA1Noise, mA2Noise, mBNoise map[string][]string
			mBNoise = map[string][]string{"body.customer": nil, "body.last4": nil}
			if mode == "marks-all" {
				mA1Noise = map[string][]string{"body.customer": nil, "body.last4": nil}
				mA2Noise = map[string][]string{"body.customer": nil, "body.last4": nil}
			} else {
				mA1Noise = map[string][]string{"body.last4": nil}
				mA2Noise = map[string][]string{"body.last4": nil}
			}

			// Recorded order: A1(5004), B(5005, marked), A2(5006), exact test 2 layout.
			mA1 := makeLearnedMarkHTTPMock("mock-a1", `{"customer":"cust-a","last4":"4539"}`, "5004", t0, mA1Noise)
			mB := makeLearnedMarkHTTPMock("mock-b", `{"customer":"cust-b","last4":"8812"}`, "5005", t0.Add(time.Millisecond), mBNoise)
			mA2 := makeLearnedMarkHTTPMock("mock-a2", `{"customer":"cust-a","last4":"4539"}`, "5006", t0.Add(2*time.Millisecond), mA2Noise)

			open := []*models.Mock{mA1, mB, mA2}
			db := &learnedMarkRulesMockDb{
				concurrentMaskedMockDb: concurrentMaskedMockDb{
					filtered: open,
					allMocks: buildRepeatingCustomerSet(t0, open),
					ownNames: map[string]bool{"mock-a1": true, "mock-b": true, "mock-a2": true},
					fakes:    newDeliveredPhoneFake(t),
					setGen:   1,
				},
			}
			h := &HTTP{Logger: zap.NewNop()}

			// Call 1: A gets 5004.
			s1, ok1 := dispatchHTTPLearnedThenStrict(t, h, db, makeLearnedMarkHTTPReq(t, `{"customer":"cust-a","last4":"0202"}`), nil)
			if !ok1 || s1 == nil || s1.Name != "mock-a1" {
				t.Fatalf("call 1 (A1): got ok=%v mock=%v, want mock-a1", ok1, mockNameOrNil(s1))
			}
			// Call 2: second A MUST get mock-a2 (5006), NEVER mock-b (5005).
			s2, ok2 := dispatchHTTPLearnedThenStrict(t, h, db, makeLearnedMarkHTTPReq(t, `{"customer":"cust-a","last4":"0202"}`), nil)
			if !ok2 || s2 == nil || s2.Name != "mock-a2" {
				t.Fatalf("call 2 (A2): got ok=%v mock=%v, want mock-a2 (must not steal mock-b)", ok2, mockNameOrNil(s2))
			}
			// Call 3: B gets mock-b (5005).
			s3, ok3 := dispatchHTTPLearnedThenStrict(t, h, db, makeLearnedMarkHTTPReq(t, `{"customer":"cust-b","last4":"0202"}`), nil)
			if !ok3 || s3 == nil || s3.Name != "mock-b" {
				t.Fatalf("call 3 (B): got ok=%v mock=%v, want mock-b", ok3, mockNameOrNil(s3))
			}
		})
	}
}

func TestHTTPLearnedMarkRules_Test11_ExtraThirdARefusedAndBKeptFree(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name            string
		mode            string
		incompleteRange bool
	}{
		{name: "marks-b_complete", mode: "marks-b"},
		{name: "marks-all_complete", mode: "marks-all"},
		// Even with incomplete whole-set statistics, Rule 2 MUST refuse extra A
		// because the open test's own spent recordings matched A without the mark.
		{name: "marks-b_incomplete_stats_rule2", mode: "marks-b", incompleteRange: true},
		{name: "marks-all_incomplete_stats_rule2", mode: "marks-all", incompleteRange: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mA1Noise, mA2Noise, mBNoise map[string][]string
			mBNoise = map[string][]string{"body.customer": nil, "body.last4": nil}
			if tc.mode == "marks-all" {
				mA1Noise = map[string][]string{"body.customer": nil, "body.last4": nil}
				mA2Noise = map[string][]string{"body.customer": nil, "body.last4": nil}
			} else {
				mA1Noise = map[string][]string{"body.last4": nil}
				mA2Noise = map[string][]string{"body.last4": nil}
			}

			mA1 := makeLearnedMarkHTTPMock("mock-5031", `{"customer":"cust-a","last4":"4539"}`, "5031", t0, mA1Noise)
			mA2 := makeLearnedMarkHTTPMock("mock-5032", `{"customer":"cust-a","last4":"4539"}`, "5032", t0.Add(time.Millisecond), mA2Noise)
			mB := makeLearnedMarkHTTPMock("mock-5033", `{"customer":"cust-b","last4":"8812"}`, "5033", t0.Add(2*time.Millisecond), mBNoise)

			open := []*models.Mock{mA1, mA2, mB}
			db := &learnedMarkRulesMockDb{
				concurrentMaskedMockDb: concurrentMaskedMockDb{
					filtered: open,
					allMocks: buildRepeatingCustomerSet(t0, open),
					ownNames: map[string]bool{"mock-5031": true, "mock-5032": true, "mock-5033": true},
					fakes:    newDeliveredPhoneFake(t),
					setGen:   1,
				},
				incompleteRange: tc.incompleteRange,
			}
			h := &HTTP{Logger: zap.NewNop()}

			s1, ok1 := dispatchHTTPLearnedThenStrict(t, h, db, makeLearnedMarkHTTPReq(t, `{"customer":"cust-a","last4":"0202"}`), nil)
			if !ok1 || s1 == nil || s1.Name != "mock-5031" {
				t.Fatalf("A1: got ok=%v mock=%v, want mock-5031", ok1, mockNameOrNil(s1))
			}
			s2, ok2 := dispatchHTTPLearnedThenStrict(t, h, db, makeLearnedMarkHTTPReq(t, `{"customer":"cust-a","last4":"0202"}`), nil)
			if !ok2 || s2 == nil || s2.Name != "mock-5032" {
				t.Fatalf("A2: got ok=%v mock=%v, want mock-5032", ok2, mockNameOrNil(s2))
			}
			// Extra 3rd A MUST be refused; mock-5033 must remain unspent.
			sExtra, okExtra := dispatchHTTPLearnedThenStrict(t, h, db, makeLearnedMarkHTTPReq(t, `{"customer":"cust-a","last4":"0202"}`), nil)
			if okExtra || sExtra != nil {
				t.Fatalf("extra 3rd A: got ok=%v mock=%v, want REFUSED", okExtra, mockNameOrNil(sExtra))
			}
			// Real B MUST still receive mock-5033.
			sB, okB := dispatchHTTPLearnedThenStrict(t, h, db, makeLearnedMarkHTTPReq(t, `{"customer":"cust-b","last4":"0202"}`), nil)
			if !okB || sB == nil || sB.Name != "mock-5033" {
				t.Fatalf("B after refused extra A: got ok=%v mock=%v, want mock-5033", okB, mockNameOrNil(sB))
			}
		})
	}
}

func TestHTTPLearnedMarkRules_Test13_NeverRecordedCustomerRefusedUsesNothing(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)

	for _, mode := range []string{"marks-a1", "marks-b", "marks-all"} {
		t.Run(mode, func(t *testing.T) {
			mA1Noise := map[string][]string{"body.last4": nil}
			mA2Noise := map[string][]string{"body.last4": nil}
			mBNoise := map[string][]string{"body.last4": nil}
			switch mode {
			case "marks-a1":
				mA1Noise["body.customer"] = nil
			case "marks-b":
				mBNoise["body.customer"] = nil
			case "marks-all":
				mA1Noise["body.customer"] = nil
				mA2Noise["body.customer"] = nil
				mBNoise["body.customer"] = nil
			}

			mA1 := makeLearnedMarkHTTPMock("mock-5037", `{"customer":"cust-a","last4":"4539"}`, "5037", t0, mA1Noise)
			mA2 := makeLearnedMarkHTTPMock("mock-5038", `{"customer":"cust-a","last4":"4539"}`, "5038", t0.Add(time.Millisecond), mA2Noise)
			mA2.Spec.HTTPReq.Header["X-Call-Seq"] = "2"
			mB := makeLearnedMarkHTTPMock("mock-5039", `{"customer":"cust-b","last4":"8812"}`, "5039", t0.Add(2*time.Millisecond), mBNoise)

			open := []*models.Mock{mA1, mA2, mB}
			db := &learnedMarkRulesMockDb{
				concurrentMaskedMockDb: concurrentMaskedMockDb{
					filtered: open,
					allMocks: buildRepeatingCustomerSet(t0, open),
					ownNames: map[string]bool{"mock-5037": true, "mock-5038": true, "mock-5039": true},
					fakes:    newDeliveredPhoneFake(t),
					setGen:   1,
				},
			}
			h := &HTTP{Logger: zap.NewNop()}

			// Never-recorded customer C arrives FIRST -> MUST be refused and consume nothing.
			sC, okC := dispatchHTTPLearnedThenStrict(t, h, db, makeLearnedMarkHTTPReq(t, `{"customer":"cust-c","last4":"0202"}`), nil)
			if okC || sC != nil {
				t.Fatalf("never-recorded C (%s): got ok=%v mock=%v, want REFUSED", mode, okC, mockNameOrNil(sC))
			}
			// All three own recordings remain free and serve A, A, B.
			sA1, okA1 := dispatchHTTPLearnedThenStrict(t, h, db, makeLearnedMarkHTTPReq(t, `{"customer":"cust-a","last4":"0202"}`), nil)
			sA2, okA2 := dispatchHTTPLearnedThenStrict(t, h, db, makeLearnedMarkHTTPReq(t, `{"customer":"cust-a","last4":"0202"}`), nil)
			sB, okB := dispatchHTTPLearnedThenStrict(t, h, db, makeLearnedMarkHTTPReq(t, `{"customer":"cust-b","last4":"0202"}`), nil)
			if !okA1 || sA1 == nil || sA1.Name != "mock-5037" ||
				!okA2 || sA2 == nil || sA2.Name != "mock-5038" ||
				!okB || sB == nil || sB.Name != "mock-5039" {
				t.Fatalf("after refused C (%s): got A1=%v A2=%v B=%v", mode, mockNameOrNil(sA1), mockNameOrNil(sA2), mockNameOrNil(sB))
			}
		})
	}
}

func TestHTTPLearnedMarkRules_UserNoiseAndExemptionsStillAllowed(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)

	t.Run("user_configured_noise_stays_untouched", func(t *testing.T) {
		mA1 := makeLearnedMarkHTTPMock("mock-u1", `{"customer":"cust-a","last4":"4539"}`, "5101", t0, nil)
		mA2 := makeLearnedMarkHTTPMock("mock-u2", `{"customer":"cust-a","last4":"4539"}`, "5102", t0.Add(time.Millisecond), nil)
		mB := makeLearnedMarkHTTPMock("mock-u3", `{"customer":"cust-b","last4":"8812"}`, "5103", t0.Add(2*time.Millisecond), nil)
		open := []*models.Mock{mA1, mA2, mB}
		db := &learnedMarkRulesMockDb{
			concurrentMaskedMockDb: concurrentMaskedMockDb{
				filtered: open,
				allMocks: buildRepeatingCustomerSet(t0, open),
				ownNames: map[string]bool{"mock-u1": true, "mock-u2": true, "mock-u3": true},
				fakes:    newDeliveredPhoneFake(t),
				setGen:   1,
			},
		}
		h := &HTTP{Logger: zap.NewNop()}
		// User explicitly configured customer and last4 in keploy.yml body noise.
		userNoise := map[string][]string{"customer": nil, "last4": nil}
		sC, okC := dispatchHTTPLearnedThenStrict(t, h, db, makeLearnedMarkHTTPReq(t, `{"customer":"cust-c","last4":"0202"}`), userNoise)
		if !okC || sC == nil {
			t.Fatalf("user-configured noise on body.customer must still allow cust-c, got refused")
		}
	})

	t.Run("fresh_request_id_and_flag_and_4digit_allowed", func(t *testing.T) {
		noise := map[string][]string{
			"body.request_id": nil,
			"body.retry":      nil,
			"body.dry_run":    nil,
		}
		m1 := makeLearnedMarkHTTPMock("mock-r1", `{"customer":"cust-a","request_id":"req-1001","retry":"1","dry_run":"false"}`, "5201", t0, noise)
		m2 := makeLearnedMarkHTTPMock("mock-r2", `{"customer":"cust-a","request_id":"req-1002","retry":"2","dry_run":"true"}`, "5202", t0.Add(time.Millisecond), noise)
		m3 := makeLearnedMarkHTTPMock("mock-r3", `{"customer":"cust-b","request_id":"req-1003","retry":"1","dry_run":"false"}`, "5203", t0.Add(2*time.Millisecond), noise)
		open := []*models.Mock{m1, m2, m3}
		db := &learnedMarkRulesMockDb{
			concurrentMaskedMockDb: concurrentMaskedMockDb{
				filtered: open,
				allMocks: open,
				ownNames: map[string]bool{"mock-r1": true, "mock-r2": true, "mock-r3": true},
				setGen:   1,
			},
		}
		h := &HTTP{Logger: zap.NewNop()}
		s1, ok1 := dispatchHTTPLearnedThenStrict(t, h, db, makeLearnedMarkHTTPReq(t, `{"customer":"cust-a","request_id":"req-live-9999","retry":"99","dry_run":"true"}`), nil)
		if !ok1 || s1 == nil || (s1.Name != "mock-r1" && s1.Name != "mock-r2") {
			t.Fatalf("fresh request_id + 4-digit + flag on matching customer: got ok=%v mock=%v, want mock-r1 or mock-r2", ok1, mockNameOrNil(s1))
		}
	})
}

func mockNameOrNil(m *models.Mock) string {
	if m == nil {
		return "<nil>"
	}
	return m.Name
}

func TestHTTPLearnedMarkRules_CrossTestDiskUnmarkedBlocksMarkedSteal(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)

	// Test 1 (on disk only, outside Test 2's pool) recorded cust-a UNMARKED
	// once (so customer does not repeat -> Rule 5 sees hasRepeat == false).
	// Test 2 owns only cust-b with a learned mark on body.customer.
	// Rule 2 MUST check the recorded set on disk and refuse Test 2 calling with
	// cust-a instead of stealing Test 2's marked cust-b recording.
	mOtherTestA := makeLearnedMarkHTTPMock("mock-t1-a", `{"customer":"cust-a","last4":"4539"}`, "7001", t0, nil)
	mOpenTestB := makeLearnedMarkHTTPMock("mock-t2-b", `{"customer":"cust-b","last4":"8812"}`, "7002", t0.Add(time.Second), map[string][]string{
		"body.customer": nil,
		"body.last4":    nil,
	})

	db := &learnedMarkRulesMockDb{
		concurrentMaskedMockDb: concurrentMaskedMockDb{
			filtered: []*models.Mock{mOpenTestB},
			allMocks: []*models.Mock{mOtherTestA, mOpenTestB},
			ownNames: map[string]bool{"mock-t2-b": true},
			fakes:    newDeliveredPhoneFake(t),
			setGen:   1,
		},
	}
	h := &HTTP{Logger: zap.NewNop()}

	// Calling with cust-a in Test 2 MUST be refused (Rule 2 sees unmarked
	// mock-t1-a on disk), leaving mock-t2-b free for real cust-b.
	sA, okA := dispatchHTTPLearnedThenStrict(t, h, db, makeLearnedMarkHTTPReq(t, `{"customer":"cust-a","last4":"0202"}`), nil)
	if okA || sA != nil {
		t.Fatalf("Rule 2 disk check: cust-a must not steal Test 2 marked cust-b, got ok=%v mock=%v", okA, mockNameOrNil(sA))
	}
	sB, okB := dispatchHTTPLearnedThenStrict(t, h, db, makeLearnedMarkHTTPReq(t, `{"customer":"cust-b","last4":"0202"}`), nil)
	if !okB || sB == nil || sB.Name != "mock-t2-b" {
		t.Fatalf("Test 2 cust-b after refused cust-a: got ok=%v mock=%v, want mock-t2-b", okB, mockNameOrNil(sB))
	}
}

func TestHTTPLearnedMarkRules_RAMResidentSetFallback(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)

	t.Run("rule2_cross_test_unmarked_on_ram_set", func(t *testing.T) {
		mOtherTestA := makeLearnedMarkHTTPMock("ram-t1-a", `{"customer":"cust-a","last4":"4539"}`, "7101", t0, nil)
		mOpenTestB := makeLearnedMarkHTTPMock("ram-t2-b", `{"customer":"cust-b","last4":"8812"}`, "7102", t0.Add(time.Second), map[string][]string{
			"body.customer": nil,
			"body.last4":    nil,
		})
		db := &learnedMarkRulesMockDb{
			concurrentMaskedMockDb: concurrentMaskedMockDb{
				filtered: []*models.Mock{mOpenTestB},
				allMocks: []*models.Mock{mOtherTestA, mOpenTestB},
				ownNames: map[string]bool{"ram-t2-b": true},
				fakes:    newDeliveredPhoneFake(t),
				setGen:   1,
			},
			ramResidentOnly: true,
		}
		h := &HTTP{Logger: zap.NewNop()}
		sA, okA := dispatchHTTPLearnedThenStrict(t, h, db, makeLearnedMarkHTTPReq(t, `{"customer":"cust-a","last4":"0202"}`), nil)
		if okA || sA != nil {
			t.Fatalf("RAM set Rule 2: cust-a must not steal Test 2 marked cust-b, got ok=%v mock=%v", okA, mockNameOrNil(sA))
		}
		sB, okB := dispatchHTTPLearnedThenStrict(t, h, db, makeLearnedMarkHTTPReq(t, `{"customer":"cust-b","last4":"0202"}`), nil)
		if !okB || sB == nil || sB.Name != "ram-t2-b" {
			t.Fatalf("RAM set Test 2 cust-b: got ok=%v mock=%v, want ram-t2-b", okB, mockNameOrNil(sB))
		}
	})

	t.Run("rule5c_never_recorded_c_refused_on_ram_set", func(t *testing.T) {
		mOpenA1 := makeLearnedMarkHTTPMock("ram5-t2-a1", `{"customer":"cust-a","last4":"4539"}`, "7200", t0, map[string][]string{
			"body.customer": nil,
			"body.last4":    nil,
		})
		mOpenA2 := makeLearnedMarkHTTPMock("ram5-t2-a2", `{"customer":"cust-a","last4":"4539"}`, "7201", t0.Add(time.Millisecond), map[string][]string{
			"body.customer": nil,
			"body.last4":    nil,
		})
		mOpenA2.Spec.HTTPReq.Header["X-Call-Seq"] = "2"
		mOpenTestB := makeLearnedMarkHTTPMock("ram5-t2-b", `{"customer":"cust-b","last4":"8812"}`, "7202", t0.Add(2*time.Millisecond), map[string][]string{
			"body.customer": nil,
			"body.last4":    nil,
		})
		open := []*models.Mock{mOpenA1, mOpenA2, mOpenTestB}
		db := &learnedMarkRulesMockDb{
			concurrentMaskedMockDb: concurrentMaskedMockDb{
				filtered: open,
				allMocks: buildRepeatingCustomerSet(t0, open),
				ownNames: map[string]bool{"ram5-t2-a1": true, "ram5-t2-a2": true, "ram5-t2-b": true},
				fakes:    newDeliveredPhoneFake(t),
				setGen:   1,
			},
			ramResidentOnly: true,
		}
		h := &HTTP{Logger: zap.NewNop()}
		sC, okC := dispatchHTTPLearnedThenStrict(t, h, db, makeLearnedMarkHTTPReq(t, `{"customer":"cust-c","last4":"0202"}`), nil)
		if okC || sC != nil {
			t.Fatalf("RAM set Rule 5c: never-recorded cust-c must be refused, got ok=%v mock=%v", okC, mockNameOrNil(sC))
		}
		sB, okB := dispatchHTTPLearnedThenStrict(t, h, db, makeLearnedMarkHTTPReq(t, `{"customer":"cust-b","last4":"0202"}`), nil)
		if !okB || sB == nil || sB.Name != "ram5-t2-b" {
			t.Fatalf("RAM set Rule 5c cust-b: got ok=%v mock=%v, want ram5-t2-b", okB, mockNameOrNil(sB))
		}
	})
}

// begunOwnerLearnedMarkRulesMockDb extends learnedMarkRulesMockDb with
// BegunOwnerReader and PoolMembership (matching live MockManager) so tests can
// verify unstarted future tests still block non-exempt customer steals.
type begunOwnerLearnedMarkRulesMockDb struct {
	*learnedMarkRulesMockDb
	begunNames map[string]bool
	poolNames  map[string]bool
}

func (db *begunOwnerLearnedMarkRulesMockDb) StagedOwnerBegun(name string) bool {
	return db.begunNames[name]
}

func (db *begunOwnerLearnedMarkRulesMockDb) InPool(m *models.Mock) (bool, bool) {
	if m == nil || db.poolNames == nil {
		return false, false
	}
	return db.poolNames[m.Name], true
}

func TestHTTPLearnedMarkRules_UnstartedFutureTestUnmarkedStillBlocksCustomerSteal(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)

	// Test 1 owns only cust-b with a learned mark on body.customer.
	// Unstarted Test 2 (not begun, not in pool) recorded cust-a UNMARKED once
	// (no repeats -> Rule 5 alone does not fire).
	// Calling with cust-a during Test 1 MUST STILL be blocked by Rule 2:
	// BegunOwnerReader unstarted-test skipping applies ONLY to Rule-5-exempt
	// diffs (such as <=4-digit counters), NEVER to non-exempt customer diffs.
	mOpenTest1B := makeLearnedMarkHTTPMock("mock-t1-b", `{"customer":"cust-b","last4":"8812"}`, "8001", t0, map[string][]string{
		"body.customer": nil,
		"body.last4":    nil,
	})
	mFutureTest2A := makeLearnedMarkHTTPMock("mock-t2-a", `{"customer":"cust-a","last4":"4539"}`, "8002", t0.Add(time.Second), nil)

	base := &learnedMarkRulesMockDb{
		concurrentMaskedMockDb: concurrentMaskedMockDb{
			filtered: []*models.Mock{mOpenTest1B},
			allMocks: []*models.Mock{mOpenTest1B, mFutureTest2A},
			ownNames: map[string]bool{"mock-t1-b": true},
			fakes:    newDeliveredPhoneFake(t),
			setGen:   1,
		},
	}
	db := &begunOwnerLearnedMarkRulesMockDb{
		learnedMarkRulesMockDb: base,
		begunNames:             map[string]bool{"mock-t1-b": true},
		poolNames:              map[string]bool{},
	}
	h := &HTTP{Logger: zap.NewNop()}
	ctx := withLiveDestination(context.Background(), destination{host: "127.0.0.1:8097"})
	opts := models.OutgoingOptions{Learn: true}

	// Learned path + strict path must both refuse cust-a stealing marked cust-b.
	inA := makeLearnedMarkHTTPReq(t, `{"customer":"cust-a","last4":"0202"}`)
	learnN := h.newLearnNoise(opts, nil, nil).withSources(db)
	if stub, err := h.learnedMatchOf(ctx, inA, db, db, learnN, opts); err != nil || stub != nil {
		t.Fatalf("learnedMatchOf cust-a vs unstarted Test 2 unmarked cust-a: got (%v, %v), want (nil, nil)", mockNameOrNil(stub), err)
	}
	var how servedAs
	if ok, stub, _, err := h.matchServing(ctx, &how, inA, db, db, nil, nil, nil, true, false, false, true, true); err != nil || ok || stub != nil {
		t.Fatalf("matchServing cust-a vs unstarted Test 2 unmarked cust-a: got ok=%v stub=%v err=%v, want refused", ok, mockNameOrNil(stub), err)
	}

	// Own cust-b is still served cleanly.
	inB := makeLearnedMarkHTTPReq(t, `{"customer":"cust-b","last4":"0202"}`)
	stubB, err := h.learnedMatchOf(ctx, inB, db, db, learnN, opts)
	if err != nil || stubB == nil || stubB.Name != "mock-t1-b" {
		t.Fatalf("Test 1 own cust-b after refused cust-a: got (%v, %v), want mock-t1-b", mockNameOrNil(stubB), err)
	}
}

func TestHTTPLearnedMarkRules_Rule6_OneRecordedPodServedInOpenTest(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)

	// One Deployment pod name recorded on a learned-marked worker/heartbeat
	// recording called inside an open test: live container id, replay host, and
	// another deployment pod must all be served via Rule 6 single-rest rule.
	for _, liveHost := range []string{
		"3f2a9c1b7d4e",
		"web-rpl-ab12cd",
		"api-6b8d2f4g9h-z7w4n",
	} {
		t.Run(liveHost, func(t *testing.T) {
			mPod := makeLearnedMarkHTTPMock(
				"worker-pod-1",
				`{"host":"web-7d4b9c8f6d-k9x2m","action":"heartbeat"}`,
				"9101",
				t0,
				map[string][]string{"body.host": nil},
			)
			db := &learnedMarkRulesMockDb{
				concurrentMaskedMockDb: concurrentMaskedMockDb{
					filtered: []*models.Mock{mPod},
					allMocks: []*models.Mock{mPod},
					ownNames: map[string]bool{"worker-pod-1": true},
					setGen:   1,
				},
			}
			h := &HTTP{Logger: zap.NewNop()}
			ctx := withLiveDestination(context.Background(), destination{host: "127.0.0.1:8097"})
			opts := models.OutgoingOptions{Learn: true}
			learnN := h.newLearnNoise(opts, nil, nil).withSources(db)
			in := makeLearnedMarkHTTPReq(t, `{"host":"`+liveHost+`","action":"heartbeat"}`)
			stub, err := h.learnedMatchOf(ctx, in, db, db, learnN, opts)
			if err != nil || stub == nil || stub.Name != "worker-pod-1" {
				t.Fatalf("live host %q vs single recorded pod: got (%v, %v), want worker-pod-1", liveHost, mockNameOrNil(stub), err)
			}
		})
	}
}

func TestHTTPLearnedMarkRules_TwoPodBareUUIDHeartbeat_BareReceiptConfirmed_DataBearingRefused(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	p1 := base.Add(12 * time.Minute)
	p2 := base.Add(35 * time.Minute)
	openStart := base.Add(20 * time.Minute)
	openEnd := base.Add(30 * time.Minute)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t1", Start: base.Add(5 * time.Minute), End: base.Add(10 * time.Minute)},
		{TestCase: "t2", Start: openStart, End: openEnd},
	})

	const (
		pod1UUID = "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"
		pod2UUID = "b2c3d4e5-f6a7-4b8c-9d0e-1f2a3b4c5d6e"
		pod3UUID = "c3d4e5f6-a7b8-4c9d-8e0f-2a3b4c5d6e7f"
	)

	makeHB := func(name, podID, reqID, respBody string, ts time.Time) *models.Mock {
		m := makeLearnedMarkHTTPMock(
			name,
			`{"pod":"`+podID+`","req_id":"`+reqID+`","action":"heartbeat"}`,
			respBody,
			ts,
			map[string][]string{"body.pod": nil, "body.req_id": nil},
		)
		m.Spec.HTTPResp.Body = respBody
		return m
	}

	for _, tc := range []struct {
		name      string
		respBody  string
		wantServe bool
	}{
		{name: "bare_receipt_confirmed", respBody: `{"ok":true}`, wantServe: true},
		{name: "data_bearing_refused", respBody: `{"tenant":"acme","balance":4200,"plan":"enterprise"}`, wantServe: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hb1a := makeHB("hb-1a", pod1UUID, "d4e5f6a7-b8c9-4d0e-8f1a-10a2b3c4d501", tc.respBody, base.Add(time.Second))
			hb2a := makeHB("hb-2a", pod2UUID, "d4e5f6a7-b8c9-4d0e-8f1a-10a2b3c4d502", tc.respBody, base.Add(2*time.Second))
			hb1b := makeHB("hb-1b", pod1UUID, "d4e5f6a7-b8c9-4d0e-8f1a-10a2b3c4d503", tc.respBody, p1.Add(time.Second))
			hb2b := makeHB("hb-2b", pod2UUID, "d4e5f6a7-b8c9-4d0e-8f1a-10a2b3c4d504", tc.respBody, p2.Add(time.Second))
			all := []*models.Mock{hb1a, hb2a, hb1b, hb2b}

			db := &learnedMarkRulesMockDb{
				concurrentMaskedMockDb: concurrentMaskedMockDb{
					filtered: all,
					allMocks: all,
					ownNames: map[string]bool{}, // pause candidates judged during open test
					setGen:   9201,
				},
			}
			dbWithSched := &httpHBWindowStore{learnedMarkRulesMockDb: db, sched: sched, winStart: openStart, winEnd: openEnd}
			h := &HTTP{Logger: zap.NewNop()}
			ctx := withLiveDestination(context.Background(), destination{host: "127.0.0.1:8097"})
			opts := models.OutgoingOptions{Learn: true}
			learnN := h.newLearnNoise(opts, nil, nil).withSources(dbWithSched)
			in := makeLearnedMarkHTTPReq(t, `{"pod":"`+pod3UUID+`","req_id":"e5f6a7b8-c9d0-4e1f-9a2b-3c4d5e6f7a8b","action":"heartbeat"}`)
			stub, err := h.learnedMatchOf(ctx, in, dbWithSched, dbWithSched, learnN, opts)
			if err != nil {
				t.Fatalf("learnedMatchOf unexpected err: %v", err)
			}
			if tc.wantServe && stub == nil {
				t.Fatalf("%s: expected two-pod bare-UUID heartbeat to be confirmed during open test, got nil", tc.name)
			}
			if !tc.wantServe && stub != nil {
				t.Fatalf("%s: expected data-bearing two-pod response to be refused, got %s", tc.name, stub.Name)
			}
		})
	}
}

type httpHBWindowStore struct {
	*learnedMarkRulesMockDb
	sched    *models.WindowSchedule
	winStart time.Time
	winEnd   time.Time
}

func (s *httpHBWindowStore) RecordedWindowSchedule() *models.WindowSchedule { return s.sched }
func (s *httpHBWindowStore) CurrentTestWindow() (time.Time, time.Time)      { return s.winStart, s.winEnd }
func (s *httpHBWindowStore) IsOutsideEveryTestRecording(*models.Mock) bool  { return true }
func (s *httpHBWindowStore) OwnedByOpenTest(*models.Mock) bool              { return false }
