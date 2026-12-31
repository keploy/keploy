package integrations

import (
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

// openTestOriginStore extends recordedSetTestStore with configurable open-test
// window start, outside-test mode, inbound KnownSet (for Step 1 origin,
// inbound field values, and inbound pairs), and set-wide known values.
type openTestOriginStore struct {
	*recordedSetTestStore
	outside        bool
	firstTestFired bool
	sched          *models.WindowSchedule
	inbound        *dynamicval.KnownSet
	knownVals      map[string]bool
	recVals        map[string]bool
	appClockNow    time.Time
	winStart       time.Time
	winEnd         time.Time
}

func (s *openTestOriginStore) IsOutsideTest() bool { return s.outside }

func (s *openTestOriginStore) HasFirstTestFired() bool { return s.firstTestFired }

func (s *openTestOriginStore) RecordedWindowSchedule() *models.WindowSchedule { return s.sched }

func (s *openTestOriginStore) CurrentTestWindow() (time.Time, time.Time) {
	return s.winStart, s.winEnd
}

func (s *openTestOriginStore) InboundOrigin() (*dynamicval.KnownSet, bool) {
	return s.inbound, false
}

func (s *openTestOriginStore) AppClockNow(time.Time) (time.Time, bool) {
	if s.appClockNow.IsZero() {
		return time.Time{}, false
	}
	return s.appClockNow, true
}

// dynamicValOriginMockStore additionally implements DynamicValKnownProvider
// when tests want to exercise set-wide known values without building a full
// disk-backed origin index.
type openTestKnownOnlyStore struct {
	*openTestOriginStore
}

func (s *openTestKnownOnlyStore) DynamicValKnownValue(v string) bool {
	if s.inbound != nil && s.inbound.FromOutside(v) {
		return true
	}
	return s.knownVals[v]
}

func (s *openTestKnownOnlyStore) DynamicValRecordedValue(v string) bool {
	return s.recVals[v] || s.DynamicValKnownValue(v)
}

// TestOpenTestUnifiedChangedValueRule_Table covers the complete open-test
// changed-value contract (Step 1 origin + Step 2 (a)+(b)+(c) earlier test or
// pause + all 7 boundary rules + Case D masked-phone parity + outside-test
// unchanged behavior).
func TestOpenTestUnifiedChangedValueRule_Table(t *testing.T) {
	tBase := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	mkHTTP := func(name, field, val, last4 string, ts time.Time, markField bool) *models.Mock {
		var noise map[string][]string
		if markField {
			noise = map[string][]string{field: nil}
		}
		meta := map[string]string{"field": field, "val": val}
		body := fmt.Sprintf(`{"%s":"%s"}`, field, val)
		if last4 != "" {
			meta["last4"] = last4
			body = fmt.Sprintf(`{"%s":"%s","last4":"%s"}`, field, val, last4)
			if noise != nil {
				noise["body.last4"] = nil
			}
		}
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://127.0.0.1:8097/events",
					Header: map[string]string{"Content-Type": "application/json"},
					Body:   body,
				},
				Metadata:     meta,
				ReqBodyNoise: noise,
			},
		}
	}
	extract := func(m *models.Mock) []ClearIDEntry {
		out := []ClearIDEntry{{Field: m.Spec.Metadata["field"], Value: m.Spec.Metadata["val"]}}
		if l4 := m.Spec.Metadata["last4"]; l4 != "" {
			out = append(out, ClearIDEntry{Field: "body.last4", Value: l4})
		}
		return out
	}

	makeFakes := func(masked bool) *mocknoise.DeliveredFakes {
		if !masked {
			return nil
		}
		df := mocknoise.NewDeliveredFakes()
		df.AddLiteral("+919202260202")
		return df
	}
	liveEntries := func(field, val string, masked bool) []ClearIDEntry {
		out := []ClearIDEntry{{Field: field, Value: val}}
		if masked {
			out = append(out, ClearIDEntry{Field: "body.last4", Value: "0202"})
		}
		return out
	}

	var genCounter uint64 = 3000
	newStore := func(all, owned []*models.Mock, winStart time.Time, fakes *mocknoise.DeliveredFakes, inbound *dynamicval.KnownSet) *openTestOriginStore {
		genCounter++
		ownMap := make(map[string]bool, len(owned))
		for _, m := range owned {
			ownMap[m.Name] = true
		}
		return &openTestOriginStore{
			recordedSetTestStore: &recordedSetTestStore{
				fakes:      fakes,
				setGen:     genCounter,
				allMocks:   all,
				owned:      owned,
				ownMock:    ownMap,
				rangeWhole: true,
			},
			inbound:     inbound,
			appClockNow: winStart.Add(time.Second),
			winStart:    winStart,
			winEnd:      winStart.Add(30 * time.Second),
		}
	}

	// Run every core scenario both plain (unmasked) and with a masked phone beside it.
	for _, masked := range []bool{false, true} {
		mode := "unmasked"
		last4 := ""
		if masked {
			mode = "masked_phone"
			last4 = "4539"
		}

		t.Run(mode+"/order_plus_line_served", func(t *testing.T) {
			fakes := makeFakes(masked)
			m1 := mkHTTP("o1", "body.order_no", "ORD-20261230-0001", last4, tBase, true)
			m2 := mkHTTP("o2", "body.order_no", "ORD-20261230-0001", last4, tBase.Add(time.Second), true)
			open := []*models.Mock{m1, m2}
			db := newStore(open, open, tBase, fakes, nil)
			rule5 := NewLearnedMarkRule5Lookup(db, models.HTTP, open, extract, fakes, nil)
			if rule5.RefusesField(m1, "body.order_no", "ORD-20261230-0001", "ORD-20261230-9901") {
				t.Fatalf("order + line in open test must be served")
			}
			got, ok := SelectByLearnedMarkPrecedenceWithRule5(db, liveEntries("body.order_no", "ORD-20261230-9901", masked), open, open, fakes, extract, nil, nil, nil)
			if !ok || got != m1 {
				t.Fatalf("order + line: got (%v, %v), want o1", got, ok)
			}
			if masked {
				lk := func(_, _ string) bool { return false }
				if gotD, okD := SelectOwnMaskedShapeFallbackWithLookup(db, liveEntries("body.order_no", "ORD-20261230-9901", true), open, lk, extract); !okD || gotD != m1 {
					t.Fatalf("Case D order + line: got (%v, %v), want o1", gotD, okD)
				}
			}
		})

		t.Run(mode+"/order_made_in_test1_paid_in_test2", func(t *testing.T) {
			fakes := makeFakes(masked)
			t1Start := tBase
			t2Start := tBase.Add(time.Minute)
			mT1a := mkHTTP("t1-a", "body.order_no", "ORD-20261230-0001", last4, t1Start, true)
			mT1b := mkHTTP("t1-b", "body.order_no", "ORD-20261230-0001", last4, t1Start.Add(time.Second), true)
			mT2 := mkHTTP("t2-pay", "body.order_no", "ORD-20261230-0001", last4, t2Start, true)
			all := []*models.Mock{mT1a, mT1b, mT2}

			// Test 1: app made ORD-1 -> served for new live order.
			db1 := newStore(all, []*models.Mock{mT1a, mT1b}, t1Start, fakes, nil)
			if got, ok := SelectByLearnedMarkPrecedenceWithRule5(db1, liveEntries("body.order_no", "ORD-20261230-9901", masked), []*models.Mock{mT1a, mT1b}, all, fakes, extract, nil, nil, nil); !ok || got != mT1a {
				t.Fatalf("test 1 order creation must be served, got (%v, %v)", got, ok)
			}

			// Test 2: ORD-1 came in via Test 2's inbound URL with live counterpart ORD-LIVE-77.
			in2 := dynamicval.NewKnownSet()
			in2.AddInbound("ORD-20261230-0001")
			in2.AddInboundPair("ORD-20261230-0001", "ORD-20261230-7777")
			in2.Freeze()
			db2 := newStore(all, []*models.Mock{mT2}, t2Start, fakes, in2)
			// Counterpart served:
			if got, ok := SelectByLearnedMarkPrecedenceWithRule5(db2, liveEntries("body.order_no", "ORD-20261230-7777", masked), []*models.Mock{mT2}, all, fakes, extract, nil, nil, nil); !ok || got != mT2 {
				t.Fatalf("test 2 counterpart must be served, got (%v, %v)", got, ok)
			}
			// Non-counterpart refused by Step 1:
			if got, ok := SelectByLearnedMarkPrecedenceWithRule5(db2, liveEntries("body.order_no", "ORD-20261230-8888", masked), []*models.Mock{mT2}, all, fakes, extract, nil, nil, nil); ok || got != nil {
				t.Fatalf("test 2 non-counterpart must be refused by Step 1, got (%v, %v)", got, ok)
			}
			if masked {
				lk := func(_, _ string) bool { return false }
				if gotD, okD := SelectOwnMaskedShapeFallbackWithLookup(db2, liveEntries("body.order_no", "ORD-20261230-8888", true), []*models.Mock{mT2}, lk, extract); okD || gotD != nil {
					t.Fatalf("Case D test 2 non-counterpart must be refused, got (%v, %v)", gotD, okD)
				}
			}
		})

		t.Run(mode+"/two_orders_x_two_lines_and_later_test_plus_pause", func(t *testing.T) {
			fakes := makeFakes(masked)
			t1Start := tBase
			t2Start := tBase.Add(time.Minute)
			p2Time := tBase.Add(2 * time.Minute)
			t1Mocks := []*models.Mock{
				mkHTTP("t1-1a", "body.order_no", "ORD-20261230-0001", last4, t1Start, true),
				mkHTTP("t1-1b", "body.order_no", "ORD-20261230-0001", last4, t1Start.Add(time.Second), true),
				mkHTTP("t1-2a", "body.order_no", "ORD-20261230-0002", last4, t1Start.Add(2*time.Second), true),
				mkHTTP("t1-2b", "body.order_no", "ORD-20261230-0002", last4, t1Start.Add(3*time.Second), true),
			}
			t2Mock := mkHTTP("t2-pay", "body.order_no", "ORD-20261230-0001", last4, t2Start, true)
			p2Mock := mkHTTP("p2-work", "body.order_no", "ORD-20261230-0001", last4, p2Time, true)
			all := append(append([]*models.Mock(nil), t1Mocks...), t2Mock, p2Mock)

			// Test 1: ORD-1 & ORD-2 appear later (test 2 & pause 2), NOT earlier -> Step 2(c) is false -> all 4 served in recorded order!
			db1 := newStore(all, t1Mocks, t1Start, fakes, nil)
			unused := append([]*models.Mock(nil), t1Mocks...)
			for i, liveOrd := range []string{"ORD-20261230-9001", "ORD-20261230-9001", "ORD-20261230-9002", "ORD-20261230-9002"} {
				got, ok := SelectByLearnedMarkPrecedenceWithRule5(db1, liveEntries("body.order_no", liveOrd, masked), unused, all, fakes, extract, nil, nil, nil)
				if !ok || got != t1Mocks[i] {
					t.Fatalf("test 1 call #%d (%s): got (%v, %v), want %s", i+1, liveOrd, got, ok, t1Mocks[i].Name)
				}
				unused = unused[1:]
			}
			// Test 1 with Case D (masked): also served!
			if masked {
				lk := func(_, _ string) bool { return false }
				if gotD, okD := SelectOwnMaskedShapeFallbackWithLookup(db1, liveEntries("body.order_no", "ORD-20261230-9001", true), t1Mocks, lk, extract); !okD || gotD != t1Mocks[0] {
					t.Fatalf("Case D test 1 two-orders x two-lines must be served, got (%v, %v)", gotD, okD)
				}
			}

			// Test 2: ORD-1 came from Test 2's URL -> only counterpart served, stranger refused!
			in2 := dynamicval.NewKnownSet()
			in2.AddInbound("ORD-20261230-0001")
			in2.AddInboundPair("ORD-20261230-0001", "ORD-20261230-9001")
			in2.Freeze()
			db2 := newStore(all, []*models.Mock{t2Mock}, t2Start, fakes, in2)
			if got, ok := SelectByLearnedMarkPrecedenceWithRule5(db2, liveEntries("body.order_no", "ORD-20261230-9001", masked), []*models.Mock{t2Mock}, all, fakes, extract, nil, nil, nil); !ok || got != t2Mock {
				t.Fatalf("test 2 counterpart must be served, got (%v, %v)", got, ok)
			}
			if got, ok := SelectByLearnedMarkPrecedenceWithRule5(db2, liveEntries("body.order_no", "ORD-20261230-9999", masked), []*models.Mock{t2Mock}, all, fakes, extract, nil, nil, nil); ok || got != nil {
				t.Fatalf("test 2 stranger must be refused, got (%v, %v)", got, ok)
			}
		})

		t.Run(mode+"/customer_from_url_one_recording_per_customer", func(t *testing.T) {
			fakes := makeFakes(masked)
			m1 := mkHTTP("c1", "body.customer", "cust-24567", last4, tBase, true)
			all := []*models.Mock{m1}
			in := dynamicval.NewKnownSet()
			in.AddInbound("cust-24567")
			in.AddInboundPair("cust-24567", "cust-55555")
			in.Freeze()
			db := newStore(all, all, tBase, fakes, in)
			if got, ok := SelectByLearnedMarkPrecedenceWithRule5(db, liveEntries("body.customer", "cust-55555", masked), all, all, fakes, extract, nil, nil, nil); !ok || got != m1 {
				t.Fatalf("URL customer counterpart must be served, got (%v, %v)", got, ok)
			}
			if got, ok := SelectByLearnedMarkPrecedenceWithRule5(db, liveEntries("body.customer", "cust-99999", masked), all, all, fakes, extract, nil, nil, nil); ok || got != nil {
				t.Fatalf("URL customer stranger must be refused even with 1 recording, got (%v, %v)", got, ok)
			}
		})

		t.Run(mode+"/app_held_AAB_with_C_first_refuses_C_and_serves_AAB", func(t *testing.T) {
			fakes := makeFakes(masked)
			// Distinct requests for cust-a (seq 1 vs seq 2) so byte-identical dedup
			// does not collapse two distinct calls of cust-a in the same test.
			earlier := mkHTTP("t0-a", "body.customer", "cust-24567", last4, tBase.Add(-time.Minute), true)
			mA1 := mkHTTP("a1", "body.customer", "cust-24567", last4, tBase, true)
			mA2 := mkHTTP("a2", "body.customer", "cust-24567", last4, tBase.Add(time.Second), true)
			mA2.Spec.HTTPReq.Header["X-Call-Seq"] = "2"
			mB := mkHTTP("b1", "body.customer", "cust-88888", last4, tBase.Add(2*time.Second), true)
			open := []*models.Mock{mA1, mA2, mB}
			all := []*models.Mock{earlier, mA1, mA2, mB}
			db := newStore(all, open, tBase, fakes, nil)

			// C arrives first -> ALL THREE (a)+(b)+(c) hold -> REFUSED, uses up nothing!
			if gotC, okC := SelectByLearnedMarkPrecedenceWithRule5(db, liveEntries("body.customer", "cust-99999", masked), open, all, fakes, extract, nil, nil, nil); okC || gotC != nil {
				t.Fatalf("app-held A,A,B with earlier test: C first must be refused, got (%v, %v)", gotC, okC)
			}
			if masked {
				lk := func(field, val string) bool {
					return field == "body.customer" && (val == "cust-24567" || val == "cust-88888")
				}
				if gotD, okD := SelectOwnMaskedShapeFallbackWithLookup(db, liveEntries("body.customer", "cust-99999", true), open, lk, extract); okD || gotD != nil {
					t.Fatalf("Case D app-held A,A,B with earlier test: C first must be refused, got (%v, %v)", gotD, okD)
				}
			}
			// A, A, B still served; 3rd extra A refused (Rule 2)!
			unused := append([]*models.Mock(nil), open...)
			for i, want := range []string{"cust-24567", "cust-24567"} {
				got, ok := SelectByLearnedMarkPrecedenceWithRule5(db, liveEntries("body.customer", want, masked), unused, all, fakes, extract, nil, nil, nil)
				if !ok || got == nil || got.Spec.Metadata["val"] != want {
					t.Fatalf("A#%d: got (%v, %v)", i+1, got, ok)
				}
				unused = unused[1:]
			}
			if gotExtra, okExtra := SelectByLearnedMarkPrecedenceWithRule5(db, liveEntries("body.customer", "cust-24567", masked), unused, all, fakes, extract, nil, nil, nil); okExtra || gotExtra != nil {
				t.Fatalf("3rd call on 2 A recordings must be refused, got (%v, %v)", gotExtra, okExtra)
			}
		})

		t.Run(mode+"/host1_uuid_to_ci7_uuid_one_and_two_calls_served", func(t *testing.T) {
			fakes := makeFakes(masked)
			h1 := mkHTTP("h1", "body.host", "host1-23cd92ee-0a16-4961-a529-84516083ddca", last4, tBase, true)
			h2 := mkHTTP("h2", "body.host", "host1-af8a808a-68ad-4f48-866b-d8d0435602c3", last4, tBase.Add(time.Second), true)
			for _, tc := range []struct {
				name  string
				mocks []*models.Mock
			}{
				{name: "one_call", mocks: []*models.Mock{h1}},
				{name: "two_calls", mocks: []*models.Mock{h1, h2}},
			} {
				db := newStore(tc.mocks, tc.mocks, tBase, fakes, nil)
				if got, ok := SelectByLearnedMarkPrecedenceWithRule5(db, liveEntries("body.host", "ci-7-859580e2-b985-4ce1-86da-c838bb2e1133", masked), tc.mocks, tc.mocks, fakes, extract, nil, nil, nil); !ok || got != h1 {
					t.Fatalf("%s host1-UUID -> ci-7-UUID must be served, got (%v, %v)", tc.name, got, ok)
				}
			}
		})
	}

	// Boundary rows for origin ordering, <=4-digit field matching, echoes,
	// compound rests, masked-answer fakes, and marked vs unmarked plain words.
	t.Run("11_19_1_step1_before_uuid_exemption_and_ownsess_served", func(t *testing.T) {
		uA := "23cd92ee-0a16-4961-a529-84516083ddca"
		uC := "c9f1a7b3-4e2d-48a1-9b6c-7f0e3a5d2c84"
		m := mkHTTP("u1", "body.user_id", uA, "", tBase, true)
		all := []*models.Mock{m}

		// UUID came from GET /u/<uuid-A>: stranger <uuid-C> REFUSED by Step 1!
		in := dynamicval.NewKnownSet()
		in.AddInbound(uA)
		in.Freeze()
		dbIn := newStore(all, all, tBase, nil, in)
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(dbIn, liveEntries("body.user_id", uC, false), all, all, nil, extract, nil, nil, nil); ok || got != nil {
			t.Fatalf("Step 1 must refuse stranger UUID when recorded UUID came from URL, got (%v, %v)", got, ok)
		}

		// App-made UUID (ownsess-, origin=NO) even if repeated in earlier test: SERVED!
		mPrev := mkHTTP("u0", "body.session_id", uA, "", tBase.Add(-time.Minute), true)
		m1 := mkHTTP("u1", "body.session_id", uA, "", tBase, true)
		m2 := mkHTTP("u2", "body.session_id", uA, "", tBase.Add(time.Second), true)
		m3 := mkHTTP("u3", "body.session_id", "af8a808a-68ad-4f48-866b-d8d0435602c3", "", tBase.Add(2*time.Second), true)
		open := []*models.Mock{m1, m2, m3}
		full := []*models.Mock{mPrev, m1, m2, m3}
		dbApp := newStore(full, open, tBase, nil, nil)
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(dbApp, liveEntries("body.session_id", uC, false), open, full, nil, extract, nil, nil, nil); !ok || got == nil {
			t.Fatalf("app-made UUID (origin=NO) must be served (%v, %v)", got, ok)
		}
	})

	t.Run("11_19_2_4digit_step1_same_field_name_only", func(t *testing.T) {
		in := dynamicval.NewKnownSet()
		in.AddInboundFieldValue("limit", "20")
		in.AddInboundFieldValue("user_id", "1001")
		in.Freeze()

		// Different field name ("body.count" vs inbound "limit"): 20 -> 25 EXEMPT (served).
		mCount := mkHTTP("cnt1", "body.count", "20", "", tBase, true)
		dbCount := newStore([]*models.Mock{mCount}, []*models.Mock{mCount}, tBase, nil, in)
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(dbCount, liveEntries("body.count", "25", false), []*models.Mock{mCount}, []*models.Mock{mCount}, nil, extract, nil, nil, nil); !ok || got != mCount {
			t.Fatalf("<=4-digit under different field name must stay exempt, got (%v, %v)", got, ok)
		}

		// Same field name ("body.user_id" == inbound "user_id"): 1001 -> 1002 REFUSED by Step 1.
		mUID := mkHTTP("uid1", "body.user_id", "1001", "", tBase, true)
		dbUID := newStore([]*models.Mock{mUID}, []*models.Mock{mUID}, tBase, nil, in)
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(dbUID, liveEntries("body.user_id", "1002", false), []*models.Mock{mUID}, []*models.Mock{mUID}, nil, extract, nil, nil, nil); ok || got != nil {
			t.Fatalf("<=4-digit under SAME inbound field name must be refused by Step 1, got (%v, %v)", got, ok)
		}
	})

	t.Run("11_19_3_echo_uses_IsKnownValueAt_time_ordered", func(t *testing.T) {
		// Create (t=0) -> list echo (t+1s) -> use (t+2s): app-made ID echoed in
		// a later response stays app-made (FromOutsideAt=false) and is served,
		// whereas an ID answered first at t=0 and used at t+1s is refused.
		mCreate := mkHTTP("e1-create", "body.order_no", "ORD-20261230-0001", "", tBase, true)
		mList := &models.Mock{
			Name: "e2-list",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: tBase.Add(time.Second),
				ResTimestampMock: tBase.Add(1010 * time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://127.0.0.1:8097/orders"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"order_no":"ORD-20261230-0001"}`},
			},
		}
		mUse := mkHTTP("e3-use", "body.order_no", "ORD-20261230-0001", "", tBase.Add(2*time.Second), true)
		allCreate := []*models.Mock{mCreate, mList, mUse}
		dbCreate := &gap827AllSetStore{
			mayServeTestStore: newMayServeTestStore(3931, allCreate, allCreate, tBase.Add(-time.Second), tBase.Add(10*time.Second), nil),
		}
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(dbCreate, liveEntries("body.order_no", "ORD-20261230-9901", false), []*models.Mock{mUse}, allCreate, nil, extract, nil, nil, nil); !ok || got != mUse {
			t.Fatalf("create->list->use app-written value echoed later must stay served, got (%v, %v)", got, ok)
		}

		// Reverse (no prior create): answer at t=0, send at t+1s -> refused.
		mAns := &models.Mock{
			Name: "e0-ans",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: tBase,
				ResTimestampMock: tBase.Add(10 * time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://127.0.0.1:8097/orders"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"order_no":"ORD-20261230-0002"}`},
			},
		}
		mUseAfter := mkHTTP("e1-use", "body.order_no", "ORD-20261230-0002", "", tBase.Add(time.Second), true)
		allAns := []*models.Mock{mAns, mUseAfter}
		dbAns := &gap827AllSetStore{
			mayServeTestStore: newMayServeTestStore(3932, allAns, allAns, tBase.Add(-time.Second), tBase.Add(10*time.Second), nil),
		}
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(dbAns, liveEntries("body.order_no", "ORD-20261230-9902", false), []*models.Mock{mUseAfter}, allAns, nil, extract, nil, nil, nil); ok || got != nil {
			t.Fatalf("answer-first at t=0 then send at t+1s must be refused via IsKnownValueAt, got (%v, %v)", got, ok)
		}
	})

	t.Run("11_19_4_step1_checks_compound_whole_and_rest", func(t *testing.T) {
		m1 := mkHTTP("cmp1", "body.msg", "cust-a 23cd92ee-0a16-4961-a529-84516083ddca", "", tBase, true)
		all := []*models.Mock{m1}
		in := dynamicval.NewKnownSet()
		in.AddInbound("cust-a")
		in.AddInboundPair("cust-a", "cust-b")
		in.Freeze()
		db := newStore(all, all, tBase, nil, in)
		// Counterpart rest cust-b -> SERVED.
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(db, liveEntries("body.msg", "cust-b c9f1a7b3-4e2d-48a1-9b6c-7f0e3a5d2c84", false), all, all, nil, extract, nil, nil, nil); !ok || got != m1 {
			t.Fatalf("compound counterpart rest cust-b must be served, got (%v, %v)", got, ok)
		}
		// Stranger rest cust-c -> REFUSED via Step 1 on rest cust-a!
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(db, liveEntries("body.msg", "cust-c c9f1a7b3-4e2d-48a1-9b6c-7f0e3a5d2c84", false), all, all, nil, extract, nil, nil, nil); ok || got != nil {
			t.Fatalf("compound stranger rest cust-c must be refused via Step 1 on rest, got (%v, %v)", got, ok)
		}
	})

	t.Run("11_19_5_masked_answer_derived_live_fake_never_refused", func(t *testing.T) {
		fakes := makeFakes(true)
		m1 := mkHTTP("mk1", "body.last4", "4539", "", tBase, true)
		all := []*models.Mock{m1}
		base := newStore(all, all, tBase, fakes, nil)
		base.knownVals = map[string]bool{"4539": true}
		db := &openTestKnownOnlyStore{openTestOriginStore: base}
		rule5 := NewLearnedMarkRule5Lookup(db, models.HTTP, all, extract, fakes, nil)
		if rule5.RefusesField(m1, "body.last4", "4539", "0202") {
			t.Fatalf("derived live fake 0202 from delivered fake phone must never be refused")
		}
	})

	t.Run("11_19_7_marked_plain_word_uses_step1_step2_unmarked_refuses", func(t *testing.T) {
		// Marked plain word in 1-test set with origin=NO -> Step 1/2 decide -> served.
		mMarked := mkHTTP("mw1", "body.customer", "cust-a", "", tBase, true)
		dbM := newStore([]*models.Mock{mMarked}, []*models.Mock{mMarked}, tBase, nil, nil)
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(dbM, liveEntries("body.customer", "cust-c", false), []*models.Mock{mMarked}, []*models.Mock{mMarked}, nil, extract, nil, nil, nil); !ok || got != mMarked {
			t.Fatalf("marked plain word with origin=NO and 1-test set must serve, got (%v, %v)", got, ok)
		}
		// Unmarked plain word -> VerdictDifferent refuses as today!
		mUnmarked := mkHTTP("uw1", "body.customer", "cust-a", "", tBase, false)
		dbU := newStore([]*models.Mock{mUnmarked}, []*models.Mock{mUnmarked}, tBase, nil, nil)
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(dbU, liveEntries("body.customer", "cust-c", false), []*models.Mock{mUnmarked}, []*models.Mock{mUnmarked}, nil, extract, nil, nil, nil); ok || got != nil {
			t.Fatalf("unmarked plain word cust-a -> cust-c must stay refused, got (%v, %v)", got, ok)
		}
	})

	t.Run("outside_test_pause_ordtwicep_served_and_cross_pause_customer_refused_and_app_start_never_refuses", func(t *testing.T) {
		sched := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "tc-1", Start: tBase, End: tBase.Add(10 * time.Second)},
			{TestCase: "tc-2", Start: tBase.Add(30 * time.Second), End: tBase.Add(40 * time.Second)},
			{TestCase: "tc-3", Start: tBase.Add(60 * time.Second), End: tBase.Add(70 * time.Second)},
		})

		// Pause 1 (after tc-1): ORD-1 written twice; Pause 2 (after tc-2): ORD-2 written twice.
		// Each order appears in ONLY ONE pause -> ordtwicep- MUST BE SERVED!
		p1a := mkHTTP("p1-a", "body.order_no", "ORD-20261230-0001", "", tBase.Add(15*time.Second), true)
		p1b := mkHTTP("p1-b", "body.order_no", "ORD-20261230-0001", "", tBase.Add(16*time.Second), true)
		p1b.Spec.HTTPReq.Header["X-Call-Seq"] = "2"
		p2a := mkHTTP("p2-a", "body.order_no", "ORD-20261230-0002", "", tBase.Add(45*time.Second), true)
		p2b := mkHTTP("p2-b", "body.order_no", "ORD-20261230-0002", "", tBase.Add(46*time.Second), true)
		p2b.Spec.HTTPReq.Header["X-Call-Seq"] = "2"
		ordAll := []*models.Mock{p1a, p1b, p2a, p2b}
		dbOrdPause := newStore(ordAll, ordAll, tBase, nil, nil)
		dbOrdPause.outside = true
		dbOrdPause.firstTestFired = true
		dbOrdPause.sched = sched
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(dbOrdPause, liveEntries("body.order_no", "ORD-20261230-9901", false), ordAll, ordAll, nil, extract, nil, nil, nil); !ok || got == nil {
			t.Fatalf("pause ordtwicep- (each order in 1 pause only) must be served, got (%v, %v)", got, ok)
		}

		// One customer per pause repeating across pauses (P1: cust-24567, P2: cust-88888, P3: cust-24567):
		// >=2 distinct values AND cust-24567 in >=2 different pauses -> REFUSED in pause!
		cp1 := mkHTTP("cp1", "body.customer", "cust-24567", "", tBase.Add(15*time.Second), true)
		cp2 := mkHTTP("cp2", "body.customer", "cust-88888", "", tBase.Add(45*time.Second), true)
		cp3 := mkHTTP("cp3", "body.customer", "cust-24567", "", tBase.Add(75*time.Second), true)
		custAll := []*models.Mock{cp1, cp2, cp3}
		dbCustPause := newStore(custAll, custAll, tBase, nil, nil)
		dbCustPause.outside = true
		dbCustPause.firstTestFired = true
		dbCustPause.sched = sched
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(dbCustPause, liveEntries("body.customer", "cust-66666", false), custAll, custAll, nil, extract, nil, nil, nil); ok || got != nil {
			t.Fatalf("pause cross-pause repeating customer must refuse stranger cust-66666, got (%v, %v)", got, ok)
		}

		// App start (live state HasFirstTestFired()==false): NEVER refuses even when
		// evaluating a candidate recorded in Pause 3!
		dbAppStart := newStore(custAll, custAll, tBase, nil, nil)
		dbAppStart.outside = true
		dbAppStart.firstTestFired = false
		dbAppStart.sched = sched
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(dbAppStart, liveEntries("body.customer", "cust-66666", false), custAll, custAll, nil, extract, nil, nil, nil); !ok || got == nil {
			t.Fatalf("app start (before first test) must NEVER refuse even on a pause candidate, got (%v, %v)", got, ok)
		}
	})

	t.Run("weak_url_path_inbound_pair_counterpart_served_and_unmarked_known_uuid_refused", func(t *testing.T) {
		// Weak URL-path inbound pair (/u/alice -> /u/bob): counterpart must serve!
		mW := mkHTTP("w1", "body.user", "alice", "", tBase, true)
		inW := dynamicval.NewKnownSet()
		inW.AddInbound("alice")
		inW.AddInboundPair("alice", "bob")
		inW.Freeze()
		dbW := newStore([]*models.Mock{mW}, []*models.Mock{mW}, tBase, nil, inW)
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(dbW, liveEntries("body.user", "bob", false), []*models.Mock{mW}, []*models.Mock{mW}, nil, extract, nil, nil, nil); !ok || got != mW {
			t.Fatalf("weak URL-path inbound pair alice->bob must be served, got (%v, %v)", got, ok)
		}
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(dbW, liveEntries("body.user", "charlie", false), []*models.Mock{mW}, []*models.Mock{mW}, nil, extract, nil, nil, nil); ok || got != nil {
			t.Fatalf("non-counterpart charlie on inbound alice must be refused, got (%v, %v)", got, ok)
		}

		// Unmarked known customer UUID beside a marked field MUST be refused!
		uA := "23cd92ee-0a16-4961-a529-84516083ddca"
		uC := "c9f1a7b3-4e2d-48a1-9b6c-7f0e3a5d2c84"
		mU := &models.Mock{
			Name: "uk1",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: tBase,
				HTTPReq:          &models.HTTPReq{Method: models.Method("POST"), URL: "http://127.0.0.1:8097/u"},
				Metadata:         map[string]string{"cust_uuid": uA, "note": "n1"},
				ReqBodyNoise:     map[string][]string{"body.note": nil},
			},
		}
		extU := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{
				{Field: "body.cust_uuid", Value: m.Spec.Metadata["cust_uuid"]},
				{Field: "body.note", Value: m.Spec.Metadata["note"]},
			}
		}
		inU := dynamicval.NewKnownSet()
		inU.AddInbound(uA)
		inU.Freeze()
		baseU := newStore([]*models.Mock{mU}, []*models.Mock{mU}, tBase, nil, inU)
		dbU := &openTestKnownOnlyStore{openTestOriginStore: baseU}
		liveSwap := []ClearIDEntry{
			{Field: "body.cust_uuid", Value: uC},
			{Field: "body.note", Value: "n2"},
		}
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(dbU, liveSwap, []*models.Mock{mU}, []*models.Mock{mU}, nil, extU, nil, nil, nil); ok || got != nil {
			t.Fatalf("unmarked known customer UUID swap beside marked field must be refused, got (%v, %v)", got, ok)
		}
	})

	t.Run("byte_identical_AAB_with_and_without_earlier_test_and_app_made_uuid_poll", func(t *testing.T) {
		// Byte-identical A, A, B WITH A in an earlier test -> stranger C MUST refuse!
		prevA := mkHTTP("bi-prev", "body.customer", "cust-24567", "", tBase.Add(-time.Minute), true)
		a1 := mkHTTP("bi-a1", "body.customer", "cust-24567", "", tBase, true)
		a2 := mkHTTP("bi-a2", "body.customer", "cust-24567", "", tBase.Add(time.Second), true) // byte-identical HTTPReq to a1!
		b1 := mkHTTP("bi-b1", "body.customer", "cust-88888", "", tBase.Add(2*time.Second), true)
		open := []*models.Mock{a1, a2, b1}
		allWithPrev := []*models.Mock{prevA, a1, a2, b1}
		dbWithPrev := newStore(allWithPrev, open, tBase, nil, nil)
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(dbWithPrev, liveEntries("body.customer", "cust-99999", false), open, allWithPrev, nil, extract, nil, nil, nil); ok || got != nil {
			t.Fatalf("byte-identical A,A,B WITH earlier A must refuse C, got (%v, %v)", got, ok)
		}

		// Byte-identical A, A, B WITHOUT A in an earlier test -> Step 2(c) false -> served!
		dbNoPrev := newStore(open, open, tBase, nil, nil)
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(dbNoPrev, liveEntries("body.customer", "cust-99999", false), open, open, nil, extract, nil, nil, nil); !ok || got == nil {
			t.Fatalf("byte-identical A,A,B WITHOUT earlier A must serve, got (%v, %v)", got, ok)
		}

		// Byte-identical polling with an app-made UUID -> counted ONCE -> served!
		uPoll := "23cd92ee-0a16-4961-a529-84516083ddca"
		uOther := "af8a808a-68ad-4f48-866b-d8d0435602c3"
		uLive := "c9f1a7b3-4e2d-48a1-9b6c-7f0e3a5d2c84"
		pPrev := mkHTTP("up-0", "body.req_id", uPoll, "", tBase.Add(-time.Minute), true)
		p1 := mkHTTP("up-1", "body.req_id", uPoll, "", tBase, true)
		p2 := mkHTTP("up-2", "body.req_id", uPoll, "", tBase.Add(time.Second), true)
		p3 := mkHTTP("up-3", "body.req_id", uOther, "", tBase.Add(2*time.Second), true)
		openP := []*models.Mock{p1, p2, p3}
		allP := []*models.Mock{pPrev, p1, p2, p3}
		dbPoll := newStore(allP, openP, tBase, nil, nil)
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(dbPoll, liveEntries("body.req_id", uLive, false), openP, allP, nil, extract, nil, nil, nil); !ok || got == nil {
			t.Fatalf("byte-identical app-made UUID poll must count once and serve, got (%v, %v)", got, ok)
		}
	})

	t.Run("pause_repeating_customer_uuid_refused_unique_request_uuid_served", func(t *testing.T) {
		sched := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "tc-1", Start: tBase, End: tBase.Add(10 * time.Second)},
			{TestCase: "tc-2", Start: tBase.Add(30 * time.Second), End: tBase.Add(40 * time.Second)},
			{TestCase: "tc-3", Start: tBase.Add(60 * time.Second), End: tBase.Add(70 * time.Second)},
		})
		uCustA := "23cd92ee-0a16-4961-a529-84516083ddca"
		uCustB := "af8a808a-68ad-4f48-866b-d8d0435602c3"
		uCustC := "c9f1a7b3-4e2d-48a1-9b6c-7f0e3a5d2c84"
		// Pause 1 & Pause 3 hold uCustA in two distinct requests (different
		// payload beside the bare UUID so byte-identical app-made
		// poll dedup does not collapse them), Pause 2 holds uCustB ->
		// repeating customer UUID across 2 pauses MUST refuse in pause!
		cu1 := mkHTTP("cu-1", "body.customer_id", uCustA, "1111", tBase.Add(15*time.Second), true)
		cu2 := mkHTTP("cu-2", "body.customer_id", uCustB, "2222", tBase.Add(45*time.Second), true)
		cu3 := mkHTTP("cu-3", "body.customer_id", uCustA, "3333", tBase.Add(75*time.Second), true)
		cuAll := []*models.Mock{cu1, cu2, cu3}
		dbCU := newStore(cuAll, cuAll, tBase, nil, nil)
		dbCU.outside = true
		dbCU.firstTestFired = true
		dbCU.sched = sched
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(dbCU, liveEntries("body.customer_id", uCustC, false), cuAll, cuAll, nil, extract, nil, nil, nil); ok || got != nil {
			t.Fatalf("pause repeating customer UUID across 2 pauses must refuse stranger UUID, got (%v, %v)", got, ok)
		}

		// Unique request_id UUID per pause -> never repeats across 2 pauses -> SERVED!
		ru1 := mkHTTP("ru-1", "body.request_id", uCustA, "", tBase.Add(15*time.Second), true)
		ru2 := mkHTTP("ru-2", "body.request_id", uCustB, "", tBase.Add(45*time.Second), true)
		ruAll := []*models.Mock{ru1, ru2}
		dbRU := newStore(ruAll, ruAll, tBase, nil, nil)
		dbRU.outside = true
		dbRU.firstTestFired = true
		dbRU.sched = sched
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(dbRU, liveEntries("body.request_id", uCustC, false), ruAll, ruAll, nil, extract, nil, nil, nil); !ok || got == nil {
			t.Fatalf("pause unique request_id UUID per pause must be served, got (%v, %v)", got, ok)
		}
	})

	t.Run("caseD_two_own_counterparts_selects_own_and_never_swaps", func(t *testing.T) {
		fakes := makeFakes(true)
		cand1 := mkHTTP("cd-1", "body.customer", "cust-a", "4539", tBase, false)
		cand2 := mkHTTP("cd-2", "body.customer", "cust-x", "8812", tBase.Add(time.Second), false)
		open := []*models.Mock{cand1, cand2}

		in := dynamicval.NewKnownSet()
		in.AddInbound("cust-a")
		in.AddInbound("cust-x")
		in.AddInboundPair("cust-a", "cust-b")
		in.AddInboundPair("cust-x", "cust-y")
		in.Freeze()
		db := newStore(open, open, tBase, fakes, in)
		lk := func(field, val string) bool {
			return field == "body.customer" && (val == "cust-a" || val == "cust-x")
		}

		// Live cust-b must get cand1 (not falsely refused by cand2).
		gotB, okB := SelectOwnMaskedShapeFallbackWithLookup(db, liveEntries("body.customer", "cust-b", true), open, lk, extract)
		if !okB || gotB != cand1 {
			t.Fatalf("Case D live cust-b must get cand1, got (%v, %v)", gotB, okB)
		}
		// Live cust-y must skip cand1 and get cand2 (never cand1!).
		gotY, okY := SelectOwnMaskedShapeFallbackWithLookup(db, liveEntries("body.customer", "cust-y", true), open, lk, extract)
		if !okY || gotY != cand2 {
			t.Fatalf("Case D live cust-y must get cand2 (never cand1), got (%v, %v)", gotY, okY)
		}
		// Stranger cust-z (no Step 1 counterpart on either candidate) must be refused!
		if gotZ, okZ := SelectOwnMaskedShapeFallbackWithLookup(db, liveEntries("body.customer", "cust-z", true), open, lk, extract); okZ || gotZ != nil {
			t.Fatalf("Case D stranger cust-z must be refused, got (%v, %v)", gotZ, okZ)
		}
	})

	t.Run("pause_two_spellings_body1_uuid_and_nested1_customer_isolated", func(t *testing.T) {
		sched := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "test-1", Start: tBase, End: tBase.Add(10 * time.Second)},
			{TestCase: "test-2", Start: tBase.Add(30 * time.Second), End: tBase.Add(40 * time.Second)},
		})
		mkTwo := func(name, uuidVal, custVal string, ts time.Time) *models.Mock {
			return &models.Mock{
				Name: name,
				Kind: models.GRPC_EXPORT,
				Spec: models.MockSpec{
					ReqTimestampMock: ts,
					Metadata:         map[string]string{"u": uuidVal, "c": custVal},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
			}
		}
		extractTwo := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{
				{Field: "body.1", Value: m.Spec.Metadata["u"]},
				{Field: "1", Value: m.Spec.Metadata["c"]},
			}
		}
		p1 := mkTwo("ts-p1", "11111111-1111-4111-8111-111111111111", "C-100234", tBase.Add(15*time.Second))
		p2a := mkTwo("ts-p2a", "22222222-2222-4222-8222-222222222222", "C-100234", tBase.Add(45*time.Second))
		p2b := mkTwo("ts-p2b", "33333333-3333-4333-8333-333333333333", "C-100777", tBase.Add(46*time.Second))
		all := []*models.Mock{p1, p2a, p2b}
		db := newStore(all, all, tBase, nil, nil)
		db.outside = true
		db.firstTestFired = true
		db.sched = sched

		liveNewUUID := []ClearIDEntry{
			{Field: "body.1", Value: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"},
			{Field: "1", Value: "C-100234"},
		}
		if !MayServe(MayServeConfig{DB: db, Kind: models.GRPC_EXPORT, Extract: extractTwo}, p1, liveNewUUID) {
			t.Fatalf("pause two-spellings: unique UUID in body.1 with unchanged nested 1=C-100234 must be served")
		}
		liveStrangerCust := []ClearIDEntry{
			{Field: "body.1", Value: "11111111-1111-4111-8111-111111111111"},
			{Field: "1", Value: "C-999999"},
		}
		if MayServe(MayServeConfig{DB: db, Kind: models.GRPC_EXPORT, Extract: extractTwo}, p1, liveStrangerCust) {
			t.Fatalf("pause two-spellings: stranger customer in repeating nested 1 must be refused")
		}
	})
}
