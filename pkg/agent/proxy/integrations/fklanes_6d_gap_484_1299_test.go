package integrations

import (
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestMayServe_Gap484_LazyWholeShapeScan_ZeroLoadsOnDateOnlyDiff verifies
// 6D Gap #8, learned_mark_precedence.go:484:
// NewLearnedMarkRule5Lookup / MayServe must NOT eagerly scan the entire
// recorded set via getOrBuildWholeShapeRepeatSummaries when all differing
// fields are already exempt before Step 1 (such as a moved calendar date).
// A subsequent non-exempt customer diff on the same store must still trigger
// the lazy whole-set scan and refuse an unrecorded stranger.
func TestMayServe_Gap484_LazyWholeShapeScan_ZeroLoadsOnDateOnlyDiff(t *testing.T) {
	recBase := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	t1Start := recBase.Add(10 * time.Second)
	t1End := recBase.Add(20 * time.Second)
	t2Start := recBase.Add(40 * time.Second)
	t2End := recBase.Add(50 * time.Second)
	pause1At := recBase.Add(25 * time.Second)

	const (
		custA = "cust-24567"
		custB = "cust-99999"
		custC = "cust-66666"
	)

	all := make([]*models.Mock, 0, 204)
	t1A := makeMayServeMock("g484-t1-a0", t1Start.Add(time.Second), map[string]string{
		"body.customer": custA,
		"body.date":     "2026-12-29",
		"body.req_id":   "11111111-1111-4111-8111-111111111000",
	}, nil, nil)
	all = append(all, t1A)

	p1A1 := makeMayServeMock("g484-p1-a1", pause1At.Add(time.Second), map[string]string{
		"body.customer": custA,
		"body.date":     "2026-12-29",
		"body.req_id":   "11111111-1111-4111-8111-111111111001",
	}, nil, nil)
	p1B1 := makeMayServeMock("g484-p1-b1", pause1At.Add(2*time.Second), map[string]string{
		"body.customer": custB,
		"body.date":     "2026-12-29",
		"body.req_id":   "11111111-1111-4111-8111-111111111002",
	}, nil, nil)
	all = append(all, p1A1, p1B1)

	for i := 0; i < 200; i++ {
		all = append(all, makeMayServeMock(
			fmt.Sprintf("g484-p1-pad-%03d", i),
			pause1At.Add(time.Duration(10+i)*time.Millisecond),
			map[string]string{
				"body.customer": custA,
				"body.date":     "2026-12-29",
				"body.req_id":   fmt.Sprintf("22222222-2222-4222-8222-%012d", i+1),
			},
			nil,
			nil,
		))
	}

	outsideMap := make(map[string]bool, len(all))
	for _, m := range all[1:] {
		outsideMap[m.Name] = true
	}

	db := newMayServeTestStore(48401, all, nil, time.Time{}, time.Time{}, nil)
	db.outside = true
	db.outsideMock = outsideMap
	db.appNow = liveNow
	db.sched = models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "T1", Start: t1Start, End: t1End},
		{TestCase: "T2", Start: t2Start, End: t2End},
	})

	cfg := MayServeConfig{
		DB:      db,
		Kind:    models.HTTP,
		Extract: extractMayServeTestEntries,
	}

	// 1. Date-only diff (same customer & req_id, only calendar date moved):
	// must be served with ZERO whole-set scans and ZERO disk loads.
	dateOnlyLive := []ClearIDEntry{
		{Field: "body.customer", Value: custA},
		{Field: "body.date", Value: "2026-12-30"},
		{Field: "body.req_id", Value: "11111111-1111-4111-8111-111111111001"},
	}
	if !MayServe(cfg, p1A1, dateOnlyLive) {
		t.Fatalf("date-only diff must be allowed by MayServe")
	}
	if rc, tl := db.rangeCalls.Load(), db.totalLoads.Load(); rc != 0 || tl != 0 {
		t.Fatalf("date-only diff triggered eager whole-set scan: rangeCalls=%d totalLoads=%d (want 0, 0)", rc, tl)
	}

	// 2. Non-exempt stranger customer C must still trigger lazy whole-set scan and refuse.
	strangerLive := []ClearIDEntry{
		{Field: "body.customer", Value: custC},
		{Field: "body.date", Value: "2026-12-30"},
		{Field: "body.req_id", Value: "99999999-9999-4999-8999-999999999999"},
	}
	if MayServe(cfg, p1A1, strangerLive) {
		t.Fatalf("stranger customer %s must be refused once Step 2 lazily scans the set", custC)
	}
	if db.rangeCalls.Load() == 0 {
		t.Fatalf("expected lazy whole-set scan to run for non-exempt stranger customer")
	}
}

// TestMayServe_Gap1299_OpenTestOutsidePauseCandidate_AppliesPauseRule verifies
// learned_mark_precedence.go:1295,:1299:
// When a test is open and a door proposes an outside-every-test (pause/background)
// candidate whose shape has no own recordings in the open test (both when the
// open test has unrelated own mocks and when the open test has 0 own mocks),
// MayServe must apply the pause Step 2 rule (11:31 #2):
//   - Refuse unrecorded customer C across all 3 forms (prefix_uuid, num5, date_num)
//     when A repeats across 2+ pauses/tests (T1 + Pause 1);
//   - Serve recorded A and recorded B with fresh per-call req_id UUIDs;
//   - Serve C in the single-scope control where A/B appear only in Pause 1.
func TestMayServe_Gap1299_OpenTestOutsidePauseCandidate_AppliesPauseRule(t *testing.T) {
	recBase := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	t1Start := recBase.Add(10 * time.Second)
	t1End := recBase.Add(20 * time.Second)
	t2Start := recBase.Add(40 * time.Second)
	t2End := recBase.Add(50 * time.Second)
	pause1At := recBase.Add(25 * time.Second)

	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "T1", Start: t1Start, End: t1End},
		{TestCase: "T2", Start: t2Start, End: t2End},
	})

	forms := []struct {
		name  string
		custA string
		custB string
		custC string
	}{
		{
			name:  "prefix_uuid",
			custA: "cust-550e8400-e29b-41d4-a716-446655440001",
			custB: "cust-550e8400-e29b-41d4-a716-446655440002",
			custC: "cust-661f9511-f3ac-42e5-b827-557766551199",
		},
		{
			name:  "num5",
			custA: "cust-24567",
			custB: "cust-99999",
			custC: "cust-66666",
		},
		{
			name:  "date_num",
			custA: "cust-20261229-00017",
			custB: "cust-20261229-00018",
			custC: "cust-20261230-00019",
		},
	}

	genSeq := uint64(12990)
	for _, hasUnrelatedOwn := range []bool{true, false} {
		ownTag := "unrelated_own_mock"
		if !hasUnrelatedOwn {
			ownTag = "zero_own_mocks"
		}
		for _, f := range forms {
			f := f
			t.Run(ownTag+"/"+f.name, func(t *testing.T) {
				genSeq++
				t1A0 := makeMayServeMock("g1299-t1-a0", t1Start.Add(200*time.Millisecond), map[string]string{
					"body.customer": f.custA,
					"body.req_id":   "11111111-1111-4111-8111-111111111000",
				}, nil, nil)
				p1A1 := makeMayServeMock("g1299-p1-a1", pause1At.Add(100*time.Millisecond), map[string]string{
					"body.customer": f.custA,
					"body.req_id":   "11111111-1111-4111-8111-111111111001",
				}, nil, nil)
				p1A2 := makeMayServeMock("g1299-p1-a2", pause1At.Add(200*time.Millisecond), map[string]string{
					"body.customer": f.custA,
					"body.req_id":   "11111111-1111-4111-8111-111111111002",
				}, nil, nil)
				p1B1 := makeMayServeMock("g1299-p1-b1", pause1At.Add(300*time.Millisecond), map[string]string{
					"body.customer": f.custB,
					"body.req_id":   "11111111-1111-4111-8111-111111111003",
				}, nil, nil)

				all := []*models.Mock{t1A0, p1A1, p1A2, p1B1}
				var own []*models.Mock
				if hasUnrelatedOwn {
					t2Other := &models.Mock{
						Kind: models.HTTP,
						Name: "g1299-t2-unrelated-read",
						Spec: models.MockSpec{
							HTTPReq: &models.HTTPReq{
								Method: models.Method("GET"),
								URL:    "http://svc/health",
							},
							Metadata:         map[string]string{"op": "read", "kv:body.qty": "1"},
							ReqTimestampMock: t2Start.Add(50 * time.Millisecond),
							ResTimestampMock: t2Start.Add(51 * time.Millisecond),
						},
					}
					own = []*models.Mock{t2Other}
					all = append(all, t2Other)
				}

				db := newMayServeTestStore(genSeq, all, own, t2Start, t2End, nil)
				db.outside = false // T2 IS OPEN
				db.outsideMock = map[string]bool{
					p1A1.Name: true,
					p1A2.Name: true,
					p1B1.Name: true,
				}
				db.mapped = map[string]bool{t1A0.Name: true}
				db.appNow = liveNow
				db.sched = sched

				cfg := MayServeConfig{
					DB:      db,
					Kind:    models.HTTP,
					Extract: extractMayServeTestEntries,
				}

				// Refusal direction: unrecorded C against pause candidate p1A1 MUST be refused.
				liveC := []ClearIDEntry{
					{Field: "body.customer", Value: f.custC},
					{Field: "body.req_id", Value: "99999999-9999-4999-8999-999999999100"},
				}
				if MayServe(cfg, p1A1, liveC) {
					t.Fatalf("%s/%s: open-test outside-pause candidate p1-a1 MUST refuse unrecorded customer C (%s)", ownTag, f.name, f.custC)
				}

				// Serve direction: recorded A and B with fresh req_id UUIDs MUST be served.
				liveA := []ClearIDEntry{
					{Field: "body.customer", Value: f.custA},
					{Field: "body.req_id", Value: "99999999-9999-4999-8999-999999999101"},
				}
				if !MayServe(cfg, p1A1, liveA) {
					t.Fatalf("%s/%s: recorded customer A (%s) with fresh req_id MUST be allowed on p1-a1", ownTag, f.name, f.custA)
				}
				liveB := []ClearIDEntry{
					{Field: "body.customer", Value: f.custB},
					{Field: "body.req_id", Value: "99999999-9999-4999-8999-999999999102"},
				}
				if !MayServe(cfg, p1B1, liveB) {
					t.Fatalf("%s/%s: recorded customer B (%s) with fresh req_id MUST be allowed on p1-b1", ownTag, f.name, f.custB)
				}

				// Single-scope control: without t1A0 (only Pause 1 holds A/B), pause rule
				// sees only 1 pause scope and MUST NOT refuse.
				genSeq++
				singleAll := []*models.Mock{p1A1, p1A2, p1B1}
				if len(own) > 0 {
					singleAll = append(singleAll, own...)
				}
				dbSingle := newMayServeTestStore(genSeq, singleAll, own, t2Start, t2End, nil)
				dbSingle.outside = false
				dbSingle.outsideMock = map[string]bool{
					p1A1.Name: true,
					p1A2.Name: true,
					p1B1.Name: true,
				}
				dbSingle.mapped = map[string]bool{}
				dbSingle.appNow = liveNow
				dbSingle.sched = sched
				cfgSingle := MayServeConfig{
					DB:      dbSingle,
					Kind:    models.HTTP,
					Extract: extractMayServeTestEntries,
				}
				if !MayServe(cfgSingle, p1A1, liveC) {
					t.Fatalf("%s/%s: single-pause-only control (no T1 occurrence) must NOT refuse", ownTag, f.name)
				}
			})
		}
	}
}
