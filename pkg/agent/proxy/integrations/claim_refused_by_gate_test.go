package integrations

import (
	"context"
	"fmt"
	"math/rand"
	"regexp"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

type claimGateTestStore struct {
	*ramOnlyEmptyRangerStore
	reached int
	inbound *dynamicval.KnownSet
	unread  bool
}

func (s *claimGateTestStore) InboundOrigin() (*dynamicval.KnownSet, bool) {
	return s.inbound, s.unread
}

func (s *claimGateTestStore) RunPlace() models.RunPlace {
	return models.RunPlace{
		Windows: s.RecordedWindowSchedule(),
		Reached: s.reached,
	}
}
func (s *claimGateTestStore) RunPlaceChanged() <-chan struct{} { return nil }
func (s *claimGateTestStore) IdleUntilRunPlaceChanges(_ <-chan struct{}, mark func() (release func())) (func(), bool) {
	return mark(), true
}
func (s *claimGateTestStore) OpenTestRecordings() []*models.Mock { return nil }
func (s *claimGateTestStore) ClaimHold(string) bool              { return true }

var _ RunPlacer = (*claimGateTestStore)(nil)

type openTestWithSchedStore struct {
	*mayServeTestStore
	sched *models.WindowSchedule
}

func (s *openTestWithSchedStore) RecordedWindowSchedule() *models.WindowSchedule {
	return s.sched
}

func makeGateTestUUID(idx int) string {
	return fmt.Sprintf("%08x-e29b-41d4-a716-%012x", uint32(0x550e8400+idx*2654435761), uint64(0x446655440000+idx*40503))
}

func build30kMaskedPauseFixture(t *testing.T, totalMocks, numCallers int) (
	db *claimGateTestStore,
	kind models.Kind,
	mocks []*models.Mock,
	byName map[string]*models.Mock,
	idx *ShapeBucketIndex,
	custUUIDs []string,
	strangerUUIDs []string,
	extract func(*models.Mock) []ClearIDEntry,
	shapeKeyFn func(*models.Mock) string,
) {
	t.Helper()
	t0 := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	kind = models.Kind("Memcached")
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
		{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
		{TestCase: "test-3", Start: t0.Add(10 * time.Minute), End: t0.Add(11 * time.Minute)},
	})

	custUUIDs = make([]string, numCallers)
	for i := 0; i < numCallers; i++ {
		custUUIDs[i] = "cust-" + makeGateTestUUID(i+1)
	}
	strangerUUIDs = make([]string, numCallers)
	for i := 0; i < numCallers; i++ {
		strangerUUIDs[i] = "cust-" + makeGateTestUUID(10000+i)
	}

	perPause := totalMocks / 3
	mocks = make([]*models.Mock, totalMocks)
	byName = make(map[string]*models.Mock, totalMocks)
	for i := 0; i < totalMocks; i++ {
		pauseIdx := i / perPause
		if pauseIdx > 2 {
			pauseIdx = 2
		}
		var ts time.Time
		var custID string
		switch pauseIdx {
		case 0:
			ts = t0.Add(2*time.Minute + time.Duration(i%perPause)*time.Microsecond)
			custID = custUUIDs[i%67]
		case 1:
			ts = t0.Add(7*time.Minute + time.Duration(i%perPause)*time.Microsecond)
			if i%perPause == 0 {
				custID = custUUIDs[0]
			} else {
				custID = custUUIDs[67+(i%67)]
			}
		default:
			ts = t0.Add(12*time.Minute + time.Duration(i%perPause)*time.Microsecond)
			custID = custUUIDs[134+(i%66)]
		}
		name := fmt.Sprintf("mc-vmail-%05d", i)
		emailFake := fmt.Sprintf("fake-%05d@example.com", i)
		m := &models.Mock{
			Kind:  kind,
			Name:  name,
			Noise: []string{fmt.Sprintf("^fake-%05d@example\\.com$", i)},
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				Metadata: map[string]string{
					"customer":        custID,
					"email":           emailFake,
					"keployPIIFields": "email: email, memcached.mail: email",
					"keployPIINoise":  "1",
					"keployRedaction": "v1",
				},
				GenericRequests: []models.Payload{
					{
						Origin:  models.FromClient,
						Message: []models.OutputBinary{{Type: "utf-8", Data: fmt.Sprintf("mc|%d|%s", i, custID)}},
					},
				},
				ReqBodyNoise: map[string][]string{
					"email": {"^.*$"},
				},
			},
		}
		mocks[i] = m
		byName[name] = m
	}

	baseDB := newRAMOnlyEmptyRangerStore(1, true, time.Time{})
	baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
	db = &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2}

	var err error
	idx, _, err = GetOrBuildShapeBucketIndex(context.Background(), db, ShapeBucketConfig{
		Kind:    kind,
		IsWrite: true,
		Shape:   fmt.Sprintf("mc-vmail-%d", totalMocks),
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for _, m := range mocks {
				if !visit(m) {
					break
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				Flags: ShapeBucketRecOutside,
				Slots: []ShapeBucketSlot{
					{FieldName: "customer", Value: m.Spec.Metadata["customer"], Class: ShapeBucketSlotUUID},
					{FieldName: "email", Value: m.Spec.Metadata["email"], Class: ShapeBucketSlotUnsafe},
				},
			}
		},
	})
	if err != nil || !idx.Complete {
		t.Fatalf("build shape bucket index failed: err=%v complete=%v", err, idx.Complete)
	}

	extract = func(m *models.Mock) []ClearIDEntry {
		if m == nil {
			return nil
		}
		return []ClearIDEntry{
			{Field: "customer", Value: m.Spec.Metadata["customer"]},
			{Field: "email", Value: m.Spec.Metadata["email"]},
		}
	}
	shapeKeyFn = func(*models.Mock) string { return "mc:vmail-30k" }
	return db, kind, mocks, byName, idx, custUUIDs, strangerUUIDs, extract, shapeKeyFn
}

// TestClaimRefusedByGate_30kMaskedShape_200Callers verifies the exact
// 30,000-recording x 200-caller masked pause scenario (both the first refused
// call and all 200 concurrent callers at once, where 67 callers belong to
// pause 1 and 133 belong to later pauses 2/3, plus a brand-new stranger):
// every refused caller stops on check #1 with ShapeBucketClaimOutcomeRefused
// (0 WindowEnded, <= 200 total checks across all 200 concurrent callers).
func TestClaimRefusedByGate_30kMaskedShape_200Callers(t *testing.T) {
	const (
		totalMocks = 30000
		numCallers = 200
		maxLooks   = 64
	)
	db, kind, mocks, byName, idx, custUUIDs, strangerUUIDs, extract, shapeKeyFn :=
		build30kMaskedPauseFixture(t, totalMocks, numCallers)

	qOpts := ShapeBucketQueryOpts{
		HasCurPause:      true,
		CurPause:         1,
		PresentPauseOnly: true,
	}

	// 1a. First refused call (stranger UUID absent from all pauses) hits the
	// 10,000-mock pause-1 general bucket and stops on check #1 with
	// ShapeBucketClaimOutcomeRefused (instead of 64 skips -> WindowEnded).
	strangerSlots := []ShapeBucketSlot{
		{FieldName: "customer", Value: strangerUUIDs[68], Class: ShapeBucketSlotUUID},
		{FieldName: "email", Value: "live-001@example.com", Class: ShapeBucketSlotUnsafe},
	}
	strangerLive := []ClearIDEntry{
		{Field: "customer", Value: strangerUUIDs[68]},
		{Field: "email", Value: "live-001@example.com"},
	}
	qStr := idx.Query(strangerSlots, qOpts)
	if qStr.UseSlowPath || qStr.NeverRecorded {
		t.Fatalf("expected usable bucket hit for 30k masked shape, got status=%d slow=%v never=%v", qStr.Status, qStr.UseSlowPath, qStr.NeverRecorded)
	}
	var firstLooks atomic.Int64
	res1, err := idx.ClaimNextOrderedDetailed(
		context.Background(), qStr.BucketSig, strangerSlots, qOpts,
		ShapeBucketClaimOpts{MaxLooks: maxLooks}, nil,
		func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
			firstLooks.Add(1)
			allowed, shapeWide := MayServeWithReason(MayServeConfig{
				DB:         db,
				Kind:       kind,
				ShapeMocks: mocks,
				ShapeKey:   shapeKeyFn,
				Extract:    extract,
			}, byName[name], strangerLive)
			if !allowed {
				if shapeWide {
					return ShapeBucketClaimRefusedByGate, nil
				}
				return ShapeBucketClaimSkipCaller, nil
			}
			return ShapeBucketClaimWon, nil
		},
	)
	if err != nil {
		t.Fatalf("first call claim err: %v", err)
	}
	t.Logf("1st refused call: looks=%d outcome=%d (Refused=%d WindowEnded=%d)",
		firstLooks.Load(), res1.Outcome, ShapeBucketClaimOutcomeRefused, ShapeBucketClaimOutcomeWindowEnded)
	if firstLooks.Load() != 1 || res1.Outcome != ShapeBucketClaimOutcomeRefused {
		t.Fatalf("1st refused call: looks=%d outcome=%d; want looks=1 outcome=Refused(%d)",
			firstLooks.Load(), res1.Outcome, ShapeBucketClaimOutcomeRefused)
	}

	// 1b. Later-pause customer (custUUIDs[68], recorded in Pause 2 only:
	// minBucket=5 > curBucket=3) is also proven absent from Pause 1 by
	// MayServeWithReason (allowed=false, shapeWide=true) when compared against
	// any Pause-1 candidate.
	laterLive := []ClearIDEntry{
		{Field: "customer", Value: custUUIDs[68]},
		{Field: "email", Value: "live-later@example.com"},
	}
	allowedLater, wideLater := MayServeWithReason(MayServeConfig{
		DB:         db,
		Kind:       kind,
		ShapeMocks: mocks,
		ShapeKey:   shapeKeyFn,
		Extract:    extract,
	}, mocks[0], laterLive)
	if allowedLater || !wideLater {
		t.Fatalf("later-pause customer custUUIDs[68] in pause 1: allowed=%v shapeWide=%v; want false, true", allowedLater, wideLater)
	}

	// 2. 200 concurrent callers at once: 67 pause-1 customers + 133 strangers
	// hitting the 10,000-mock Pause-1 bucket.
	var totalLooks atomic.Int64
	var wonCount, refusedCount, winEndedCount atomic.Int64
	startCh := make(chan struct{})
	var wg sync.WaitGroup
	for c := 0; c < numCallers; c++ {
		wg.Add(1)
		go func(cid int) {
			defer wg.Done()
			cust := custUUIDs[cid]
			if cid >= 67 {
				cust = strangerUUIDs[cid]
			}
			email := fmt.Sprintf("live-%03d@example.com", cid)
			slots := []ShapeBucketSlot{
				{FieldName: "customer", Value: cust, Class: ShapeBucketSlotUUID},
				{FieldName: "email", Value: email, Class: ShapeBucketSlotUnsafe},
			}
			live := []ClearIDEntry{
				{Field: "customer", Value: cust},
				{Field: "email", Value: email},
			}
			cq := idx.Query(slots, qOpts)
			<-startCh
			res, cerr := idx.ClaimNextOrderedDetailed(
				context.Background(), cq.BucketSig, slots, qOpts,
				ShapeBucketClaimOpts{MaxLooks: maxLooks}, nil,
				func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
					totalLooks.Add(1)
					allowed, shapeWide := MayServeWithReason(MayServeConfig{
						DB:         db,
						Kind:       kind,
						ShapeMocks: mocks,
						ShapeKey:   shapeKeyFn,
						Extract:    extract,
					}, byName[name], live)
					if !allowed {
						if shapeWide {
							return ShapeBucketClaimRefusedByGate, nil
						}
						return ShapeBucketClaimSkipCaller, nil
					}
					return ShapeBucketClaimWon, nil
				},
			)
			if cerr != nil {
				return
			}
			switch {
			case res.Won:
				wonCount.Add(1)
			case res.Outcome == ShapeBucketClaimOutcomeRefused:
				refusedCount.Add(1)
			case res.Outcome == ShapeBucketClaimOutcomeWindowEnded:
				winEndedCount.Add(1)
			}
		}(c)
	}
	close(startCh)
	wg.Wait()

	t.Logf("200 concurrent callers: won=%d refused=%d windowEnded=%d totalLooks=%d",
		wonCount.Load(), refusedCount.Load(), winEndedCount.Load(), totalLooks.Load())
	if wonCount.Load() != 67 || refusedCount.Load() != 133 || winEndedCount.Load() != 0 || totalLooks.Load() > 200 {
		t.Fatalf("200 concurrent callers: won=%d (want 67) refused=%d (want 133) windowEnded=%d (want 0) totalLooks=%d (want <= 200)",
			wonCount.Load(), refusedCount.Load(), winEndedCount.Load(), totalLooks.Load())
	}
}

// TestClaimRefusedByGate_RepeatableRead verifies the RepeatableRead path of
// ClaimNextOrderedDetailed also stops on check #1 with
// ShapeBucketClaimOutcomeRefused for both strangers and later-pause customers
// and keeps winning candidates unspent.
func TestClaimRefusedByGate_RepeatableRead(t *testing.T) {
	db, kind, mocks, byName, idx, custUUIDs, strangerUUIDs, extract, shapeKeyFn :=
		build30kMaskedPauseFixture(t, 600, 200)

	qOpts := ShapeBucketQueryOpts{
		HasCurPause:      true,
		CurPause:         1,
		PresentPauseOnly: true,
	}

	strangerSlots := []ShapeBucketSlot{
		{FieldName: "customer", Value: strangerUUIDs[0], Class: ShapeBucketSlotUUID},
		{FieldName: "email", Value: "live-rep@example.com", Class: ShapeBucketSlotUnsafe},
	}
	strangerLive := []ClearIDEntry{
		{Field: "customer", Value: strangerUUIDs[0]},
		{Field: "email", Value: "live-rep@example.com"},
	}
	q := idx.Query(strangerSlots, qOpts)
	looks := 0
	res, err := idx.ClaimNextOrderedDetailed(
		context.Background(), q.BucketSig, strangerSlots, qOpts,
		ShapeBucketClaimOpts{RepeatableRead: true, MaxLooks: 64}, nil,
		func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
			looks++
			allowed, shapeWide := MayServeWithReason(MayServeConfig{
				DB:         db,
				Kind:       kind,
				ShapeMocks: mocks,
				ShapeKey:   shapeKeyFn,
				Extract:    extract,
			}, byName[name], strangerLive)
			if !allowed {
				if shapeWide {
					return ShapeBucketClaimRefusedByGate, nil
				}
				return ShapeBucketClaimSkipCaller, nil
			}
			return ShapeBucketClaimWonKeepUnspent, nil
		},
	)
	if err != nil {
		t.Fatalf("repeatable read stranger err: %v", err)
	}
	if looks != 1 || res.Outcome != ShapeBucketClaimOutcomeRefused {
		t.Fatalf("repeatable read stranger: looks=%d outcome=%d; want looks=1 outcome=Refused(%d)",
			looks, res.Outcome, ShapeBucketClaimOutcomeRefused)
	}

	// Pause-1 customer wins twice on RepeatableRead.
	hitSlots := []ShapeBucketSlot{
		{FieldName: "customer", Value: custUUIDs[1], Class: ShapeBucketSlotUUID},
		{FieldName: "email", Value: "live-hit@example.com", Class: ShapeBucketSlotUnsafe},
	}
	hitLive := []ClearIDEntry{
		{Field: "customer", Value: custUUIDs[1]},
		{Field: "email", Value: "live-hit@example.com"},
	}
	qHit := idx.Query(hitSlots, qOpts)
	for round := 0; round < 2; round++ {
		r, rerr := idx.ClaimNextOrderedDetailed(
			context.Background(), qHit.BucketSig, hitSlots, qOpts,
			ShapeBucketClaimOpts{RepeatableRead: true, MaxLooks: 64}, nil,
			func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				allowed, shapeWide := MayServeWithReason(MayServeConfig{
					DB:         db,
					Kind:       kind,
					ShapeMocks: mocks,
					ShapeKey:   shapeKeyFn,
					Extract:    extract,
				}, byName[name], hitLive)
				if !allowed {
					if shapeWide {
						return ShapeBucketClaimRefusedByGate, nil
					}
					return ShapeBucketClaimSkipCaller, nil
				}
				return ShapeBucketClaimWonKeepUnspent, nil
			},
		)
		if rerr != nil || !r.Won {
			t.Fatalf("repeatable read round %d: won=%v outcome=%d err=%v", round, r.Won, r.Outcome, rerr)
		}
	}
}

// TestClaimRefusedByGate_UnprojectedFieldPrefProjNil verifies that when
// prefProj == nil (customer is not projected as a ShapeBucketSlot), a recorded
// visible customer (C-2) sitting behind rec1 (C-1) gets shapeWideRefusal=false
// and WINS rec2, while a stranger (C-999) and a future-pause customer (C-3)
// both stop in 1 check with ShapeBucketClaimOutcomeRefused. Also verifies
// out-of-order recording timestamps still compute the earliest bucket (minBucket).
func TestClaimRefusedByGate_UnprojectedFieldPrefProjNil(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	kind := models.Kind("Memcached")
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
		{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
	})

	makeRec := func(name string, ts time.Time, cust, email string) *models.Mock {
		return &models.Mock{
			Kind: kind,
			Name: name,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				Metadata: map[string]string{
					"customer":        cust,
					"email":           email,
					"keployPIIFields": "email: email",
				},
				ReqBodyNoise: map[string][]string{"email": {"^.*$"}},
			},
		}
	}
	// Place Pause-2 C-2 mock BEFORE Pause-1 C-2 mock to prove minBucket tracks
	// the earliest chronological bucket regardless of recording order.
	rec1 := makeRec("b1-p1-c1", t0.Add(2*time.Minute), "C-1", "a@example.com")
	rec2 := makeRec("b1-p1-c2", t0.Add(2*time.Minute+time.Second), "C-2", "b@example.com")
	rec3 := makeRec("b1-p2-c1", t0.Add(7*time.Minute), "C-1", "c@example.com")
	rec4 := makeRec("b1-p2-c3", t0.Add(7*time.Minute+time.Second), "C-3", "d@example.com")
	rec5 := makeRec("b1-p2-c2", t0.Add(7*time.Minute+2*time.Second), "C-2", "e@example.com")
	mocks := []*models.Mock{rec5, rec1, rec2, rec3, rec4}
	byName := map[string]*models.Mock{
		rec1.Name: rec1, rec2.Name: rec2, rec3.Name: rec3, rec4.Name: rec4, rec5.Name: rec5,
	}

	baseDB := newRAMOnlyEmptyRangerStore(1, true, time.Time{})
	baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
	db := &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2} // pause 1

	idx, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, ShapeBucketConfig{
		Kind:    kind,
		IsWrite: true,
		Shape:   "b1-unprojected",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for _, m := range mocks {
				if !visit(m) {
					break
				}
			}
			return nil
		},
		Extract: func(_ *models.Mock) ShapeBucketExtracted {
			// No ShapeBucketSlots -> prefProj == nil.
			return ShapeBucketExtracted{Flags: ShapeBucketRecOutside}
		},
	})
	if err != nil || !idx.Complete {
		t.Fatalf("build b1 index: err=%v complete=%v", err, idx.Complete)
	}

	extract := func(m *models.Mock) []ClearIDEntry {
		return []ClearIDEntry{
			{Field: "customer", Value: m.Spec.Metadata["customer"]},
			{Field: "email", Value: m.Spec.Metadata["email"]},
		}
	}
	shapeKeyFn := func(*models.Mock) string { return "shape:b1" }
	qOpts := ShapeBucketQueryOpts{HasCurPause: true, CurPause: 1, PresentPauseOnly: true}
	qRes := idx.Query(nil, qOpts)

	// 1. Recorded Pause-1 customer C-2 sits behind rec1 (C-1): MUST win rec2.
	liveC2 := []ClearIDEntry{{Field: "customer", Value: "C-2"}, {Field: "email", Value: "live@example.com"}}
	looksC2 := 0
	resC2, err := idx.ClaimNextOrderedDetailed(
		context.Background(), qRes.BucketSig, nil, qOpts,
		ShapeBucketClaimOpts{MaxLooks: 64}, nil,
		func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
			looksC2++
			allowed, shapeWide := MayServeWithReason(MayServeConfig{
				DB: db, Kind: kind, ShapeMocks: mocks, ShapeKey: shapeKeyFn, Extract: extract,
			}, byName[name], liveC2)
			if !allowed {
				if shapeWide {
					return ShapeBucketClaimRefusedByGate, nil
				}
				return ShapeBucketClaimSkipCaller, nil
			}
			return ShapeBucketClaimWon, nil
		},
	)
	if err != nil || !resC2.Won || idx.RecName(resC2.RecIdx) != rec2.Name || looksC2 != 2 {
		t.Fatalf("B1 C-2: won=%v rec=%q looks=%d outcome=%d err=%v; want rec2 in 2 looks",
			resC2.Won, idx.RecName(resC2.RecIdx), looksC2, resC2.Outcome, err)
	}

	// 2. Stranger C-999 and Pause-2-only C-3 stop in 1 check with Refused.
	for _, cust := range []string{"C-999", "C-3"} {
		live := []ClearIDEntry{{Field: "customer", Value: cust}, {Field: "email", Value: "live@example.com"}}
		looks := 0
		res, cerr := idx.ClaimNextOrderedDetailed(
			context.Background(), qRes.BucketSig, nil, qOpts,
			ShapeBucketClaimOpts{MaxLooks: 64}, nil,
			func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				looks++
				allowed, shapeWide := MayServeWithReason(MayServeConfig{
					DB: db, Kind: kind, ShapeMocks: mocks, ShapeKey: shapeKeyFn, Extract: extract,
				}, byName[name], live)
				if !allowed {
					if shapeWide {
						return ShapeBucketClaimRefusedByGate, nil
					}
					return ShapeBucketClaimSkipCaller, nil
				}
				return ShapeBucketClaimWon, nil
			},
		)
		if cerr != nil || res.Won || res.Outcome != ShapeBucketClaimOutcomeRefused || looks != 1 {
			t.Fatalf("B1 %s: won=%v outcome=%d looks=%d err=%v; want Refused in 1 look",
				cust, res.Won, res.Outcome, looks, cerr)
		}
	}
}

// TestClaimRefusedByGate_TwoFieldPrefProj verifies a 2-field shape
// (tenant, customer, email_masked) where prefProj projects only tenant=T-1
// (containing both rec1=(T-1,C-1) and rec2=(T-1,C-2)): live (T-1,C-2) MUST
// skip rec1 inside prefProj and win rec2, while (T-1,C-999) and (T-1,C-3)
// stop in 1 check with ShapeBucketClaimOutcomeRefused.
func TestClaimRefusedByGate_TwoFieldPrefProj(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	kind := models.Kind("Memcached")
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
		{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
	})

	makeRec := func(name string, ts time.Time, tenant, cust, email string) *models.Mock {
		return &models.Mock{
			Kind: kind,
			Name: name,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				Metadata: map[string]string{
					"tenant":          tenant,
					"customer":        cust,
					"email":           email,
					"keployPIIFields": "email: email",
				},
				ReqBodyNoise: map[string][]string{"email": {"^.*$"}},
			},
		}
	}
	rec1 := makeRec("b2-p1-t1-c1", t0.Add(2*time.Minute), "T-1", "C-1", "a@example.com")
	rec2 := makeRec("b2-p1-t1-c2", t0.Add(2*time.Minute+time.Second), "T-1", "C-2", "b@example.com")
	rec3 := makeRec("b2-p2-t1-c1", t0.Add(7*time.Minute), "T-1", "C-1", "c@example.com")
	rec4 := makeRec("b2-p2-t2-c3", t0.Add(7*time.Minute+time.Second), "T-2", "C-3", "d@example.com")
	mocks := []*models.Mock{rec1, rec2, rec3, rec4}
	byName := map[string]*models.Mock{rec1.Name: rec1, rec2.Name: rec2, rec3.Name: rec3, rec4.Name: rec4}

	baseDB := newRAMOnlyEmptyRangerStore(1, true, time.Time{})
	baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
	db := &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2} // pause 1

	idx, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, ShapeBucketConfig{
		Kind:    kind,
		IsWrite: true,
		Shape:   "b2-two-field",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for _, m := range mocks {
				if !visit(m) {
					break
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			// Project ONLY tenant; customer is unprojected.
			return ShapeBucketExtracted{
				Flags: ShapeBucketRecOutside,
				Slots: []ShapeBucketSlot{
					{FieldName: "tenant", Value: m.Spec.Metadata["tenant"], Class: ShapeBucketSlotUUID},
					{FieldName: "email", Value: m.Spec.Metadata["email"], Class: ShapeBucketSlotUnsafe},
				},
			}
		},
	})
	if err != nil || !idx.Complete {
		t.Fatalf("build b2 index: err=%v complete=%v", err, idx.Complete)
	}

	extract := func(m *models.Mock) []ClearIDEntry {
		return []ClearIDEntry{
			{Field: "tenant", Value: m.Spec.Metadata["tenant"]},
			{Field: "customer", Value: m.Spec.Metadata["customer"]},
			{Field: "email", Value: m.Spec.Metadata["email"]},
		}
	}
	shapeKeyFn := func(*models.Mock) string { return "shape:b2" }
	qOpts := ShapeBucketQueryOpts{HasCurPause: true, CurPause: 1, PresentPauseOnly: true}
	t1Slots := []ShapeBucketSlot{
		{FieldName: "tenant", Value: "T-1", Class: ShapeBucketSlotUUID},
		{FieldName: "email", Value: "live@example.com", Class: ShapeBucketSlotUnsafe},
	}
	qT1 := idx.Query(t1Slots, qOpts)

	// 1. Live (T-1, C-2) MUST skip rec1 inside prefProj and win rec2.
	liveT1C2 := []ClearIDEntry{
		{Field: "tenant", Value: "T-1"},
		{Field: "customer", Value: "C-2"},
		{Field: "email", Value: "live@example.com"},
	}
	looks := 0
	res, err := idx.ClaimNextOrderedDetailed(
		context.Background(), qT1.BucketSig, t1Slots, qOpts,
		ShapeBucketClaimOpts{MaxLooks: 64}, nil,
		func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
			looks++
			allowed, shapeWide := MayServeWithReason(MayServeConfig{
				DB: db, Kind: kind, ShapeMocks: mocks, ShapeKey: shapeKeyFn, Extract: extract,
			}, byName[name], liveT1C2)
			if !allowed {
				if shapeWide {
					return ShapeBucketClaimRefusedByGate, nil
				}
				return ShapeBucketClaimSkipCaller, nil
			}
			return ShapeBucketClaimWon, nil
		},
	)
	if err != nil || !res.Won || idx.RecName(res.RecIdx) != rec2.Name || looks != 2 {
		t.Fatalf("B2 (T-1,C-2): won=%v rec=%q looks=%d outcome=%d err=%v; want rec2 in 2 looks",
			res.Won, idx.RecName(res.RecIdx), looks, res.Outcome, err)
	}

	// 2. Live (T-1, C-999) and (T-1, C-3) stop in 1 check with Refused.
	for _, cust := range []string{"C-999", "C-3"} {
		live := []ClearIDEntry{
			{Field: "tenant", Value: "T-1"},
			{Field: "customer", Value: cust},
			{Field: "email", Value: "live@example.com"},
		}
		l := 0
		r, cerr := idx.ClaimNextOrderedDetailed(
			context.Background(), qT1.BucketSig, t1Slots, qOpts,
			ShapeBucketClaimOpts{MaxLooks: 64}, nil,
			func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				l++
				allowed, shapeWide := MayServeWithReason(MayServeConfig{
					DB: db, Kind: kind, ShapeMocks: mocks, ShapeKey: shapeKeyFn, Extract: extract,
				}, byName[name], live)
				if !allowed {
					if shapeWide {
						return ShapeBucketClaimRefusedByGate, nil
					}
					return ShapeBucketClaimSkipCaller, nil
				}
				return ShapeBucketClaimWon, nil
			},
		)
		if cerr != nil || r.Won || r.Outcome != ShapeBucketClaimOutcomeRefused || l != 1 {
			t.Fatalf("B2 (T-1,%s): won=%v outcome=%d looks=%d err=%v; want Refused in 1 look",
				cust, r.Won, r.Outcome, l, cerr)
		}
	}
}

// TestClaimRefusedByGate_Pause2EarlierPauseVisibleAndPause3Refused verifies
// that in Pause 2 (Reached=4, PresentPauseOnly=false), a Pause-1 customer
// (minBucket=3 <= 5) is NOT falsely refused and wins its Pause-1 recording,
// while a Pause-3 customer (minBucket=7 > 5) and a stranger both stop in 1
// check with ShapeBucketClaimOutcomeRefused.
func TestClaimRefusedByGate_Pause2EarlierPauseVisibleAndPause3Refused(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	kind := models.Kind("Memcached")
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
		{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
		{TestCase: "test-3", Start: t0.Add(10 * time.Minute), End: t0.Add(11 * time.Minute)},
	})

	uP1A := makeGateTestUUID(1)
	uP1B := makeGateTestUUID(2)
	uP2A := makeGateTestUUID(3)
	uP3A := makeGateTestUUID(4)
	uStr := makeGateTestUUID(999)

	makeRec := func(name string, ts time.Time, cust, email string) *models.Mock {
		return &models.Mock{
			Kind: kind,
			Name: name,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				Metadata: map[string]string{
					"customer":        cust,
					"email":           email,
					"keployPIIFields": "email: email",
				},
				ReqBodyNoise: map[string][]string{"email": {"^.*$"}},
			},
		}
	}
	mocks := []*models.Mock{
		makeRec("p1-a", t0.Add(2*time.Minute), uP1A, "e1@example.com"),
		makeRec("p1-b", t0.Add(2*time.Minute+time.Second), uP1B, "e2@example.com"),
		makeRec("p2-a", t0.Add(7*time.Minute), uP1A, "e3@example.com"),
		makeRec("p2-b", t0.Add(7*time.Minute+time.Second), uP2A, "e4@example.com"),
		makeRec("p3-a", t0.Add(12*time.Minute), uP3A, "e5@example.com"),
	}
	byName := make(map[string]*models.Mock, len(mocks))
	for _, m := range mocks {
		byName[m.Name] = m
	}

	baseDB := newRAMOnlyEmptyRangerStore(1, true, time.Time{})
	baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
	db := &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 4} // pause 2

	idx, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, ShapeBucketConfig{
		Kind:    kind,
		IsWrite: true,
		Shape:   "p2-vis-test",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for _, m := range mocks {
				if !visit(m) {
					break
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				Flags: ShapeBucketRecOutside,
				Slots: []ShapeBucketSlot{
					{FieldName: "customer", Value: m.Spec.Metadata["customer"], Class: ShapeBucketSlotUUID},
					{FieldName: "email", Value: m.Spec.Metadata["email"], Class: ShapeBucketSlotUnsafe},
				},
			}
		},
	})
	if err != nil || !idx.Complete {
		t.Fatalf("build p2 index: err=%v complete=%v", err, idx.Complete)
	}
	extract := func(m *models.Mock) []ClearIDEntry {
		return []ClearIDEntry{
			{Field: "customer", Value: m.Spec.Metadata["customer"]},
			{Field: "email", Value: m.Spec.Metadata["email"]},
		}
	}
	shapeKeyFn := func(*models.Mock) string { return "shape:p2-vis" }
	qOpts := ShapeBucketQueryOpts{HasCurPause: true, CurPause: 2, PresentPauseOnly: false}

	// Pause-1 customer uP1B wins its Pause-1 recording in Pause 2.
	p1Slots := []ShapeBucketSlot{
		{FieldName: "customer", Value: uP1B, Class: ShapeBucketSlotUUID},
		{FieldName: "email", Value: "live-p1@example.com", Class: ShapeBucketSlotUnsafe},
	}
	p1Live := []ClearIDEntry{{Field: "customer", Value: uP1B}, {Field: "email", Value: "live-p1@example.com"}}
	qP1 := idx.Query(p1Slots, qOpts)
	resP1, err := idx.ClaimNextOrderedDetailed(
		context.Background(), qP1.BucketSig, p1Slots, qOpts,
		ShapeBucketClaimOpts{MaxLooks: 64}, nil,
		func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
			allowed, shapeWide := MayServeWithReason(MayServeConfig{
				DB: db, Kind: kind, ShapeMocks: mocks, ShapeKey: shapeKeyFn, Extract: extract,
			}, byName[name], p1Live)
			if !allowed {
				if shapeWide {
					return ShapeBucketClaimRefusedByGate, nil
				}
				return ShapeBucketClaimSkipCaller, nil
			}
			return ShapeBucketClaimWon, nil
		},
	)
	if err != nil || !resP1.Won || idx.RecName(resP1.RecIdx) != "p1-b" {
		t.Fatalf("pause-2 earlier-pause uP1B: won=%v rec=%q outcome=%d err=%v; want p1-b",
			resP1.Won, idx.RecName(resP1.RecIdx), resP1.Outcome, err)
	}

	// Pause-3 customer (future pause) and stranger both stop in 1 check when
	// future-pause recordings are not visible during Pause 2.
	for _, tc := range []struct {
		name string
		cust string
	}{
		{name: "pause3_future", cust: uP3A},
		{name: "stranger", cust: uStr},
	} {
		live := []ClearIDEntry{{Field: "customer", Value: tc.cust}, {Field: "email", Value: "live-str@example.com"}}
		if tc.name == "pause3_future" {
			// Verify directly against a Pause-2 candidate (minBucket=7 > curBucket=5).
			allowed, shapeWide := MayServeWithReason(MayServeConfig{
				DB: db, Kind: kind, ShapeMocks: mocks, ShapeKey: shapeKeyFn, Extract: extract,
			}, byName["p2-a"], live)
			if allowed || !shapeWide {
				t.Fatalf("pause-2 pause3_future direct: allowed=%v shapeWide=%v; want false, true", allowed, shapeWide)
			}
			continue
		}
		slots := []ShapeBucketSlot{
			{FieldName: "customer", Value: tc.cust, Class: ShapeBucketSlotUUID},
			{FieldName: "email", Value: "live-str@example.com", Class: ShapeBucketSlotUnsafe},
		}
		q := idx.Query(slots, qOpts)
		looks := 0
		res, cerr := idx.ClaimNextOrderedDetailed(
			context.Background(), q.BucketSig, slots, qOpts,
			ShapeBucketClaimOpts{MaxLooks: 64}, nil,
			func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				looks++
				allowed, shapeWide := MayServeWithReason(MayServeConfig{
					DB: db, Kind: kind, ShapeMocks: mocks, ShapeKey: shapeKeyFn, Extract: extract,
				}, byName[name], live)
				if !allowed {
					if shapeWide {
						return ShapeBucketClaimRefusedByGate, nil
					}
					return ShapeBucketClaimSkipCaller, nil
				}
				return ShapeBucketClaimWon, nil
			},
		)
		if cerr != nil || res.Won || res.Outcome != ShapeBucketClaimOutcomeRefused || looks != 1 {
			t.Fatalf("pause-2 %s: won=%v outcome=%d looks=%d err=%v; want Refused in 1 look",
				tc.name, res.Won, res.Outcome, looks, cerr)
		}
	}
}

// TestMayServeWithReason_UnclearIncompleteStep1ListAndBothSpellings verifies:
//   - Incomplete / unclear gate state never sets shapeWideRefusal=true.
//   - Open-test pause candidates and per-recording masked fields never set
//     shapeWideRefusal=true.
//   - Step 1 per-candidate origin refusal returns shapeWideRefusal=false so a
//     later matching candidate in the same bucket still wins.
//   - Multi-value list diffs never set shapeWideRefusal=true.
//   - Both field spellings ("body.1" and "1") in the same shape are judged
//     independently without conflating the two fields.
func TestMayServeWithReason_UnclearIncompleteStep1ListAndBothSpellings(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
		{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
	})

	t.Run("incomplete_never_refuses_or_stops", func(t *testing.T) {
		kind := models.Kind("Memcached")
		m1 := &models.Mock{
			Kind: kind,
			Name: "inc-1",
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(2 * time.Minute),
				Metadata:         map[string]string{"customer": "cust-alpha"},
			},
		}
		m2 := &models.Mock{
			Kind: kind,
			Name: "inc-2",
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(7 * time.Minute),
				Metadata:         map[string]string{"customer": "cust-alpha"},
			},
		}
		m3 := &models.Mock{
			Kind: kind,
			Name: "inc-3",
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(2*time.Minute + time.Second),
				Metadata:         map[string]string{"customer": "cust-beta"},
			},
		}
		extract := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{{Field: "customer", Value: m.Spec.Metadata["customer"]}}
		}
		baseDB := newRAMOnlyEmptyRangerStore(1, true, time.Time{})
		baseDB.restage(nil, nil, []*models.Mock{m1, m2, m3}, true, time.Time{}, sched)
		r5 := NewLearnedMarkRule5Lookup(baseDB, kind, []*models.Mock{m1, m2, m3}, extract, nil, nil)
		r5.SetShapeKey(func(*models.Mock) string { return "shape:inc" })
		r5.incomplete = true

		allowed, shapeWide := r5.MayServeWithReason(m1, []ClearIDEntry{{Field: "customer", Value: "cust-stranger"}})
		if !allowed || shapeWide {
			t.Fatalf("incomplete lookup: allowed=%v shapeWide=%v; want allowed=true shapeWide=false", allowed, shapeWide)
		}

		// Incomplete delivered fakes also never refuse or stop.
		incFakes := mocknoise.NewDeliveredFakes()
		incFakes.AddEntry(mocknoise.DeliveredFakeEntry{Literals: []string{"fake@a.test"}, Incomplete: true})
		r5Fakes := NewLearnedMarkRule5Lookup(baseDB, kind, []*models.Mock{m1, m2, m3}, extract, incFakes, nil)
		r5Fakes.SetShapeKey(func(*models.Mock) string { return "shape:inc" })
		allowed, shapeWide = r5Fakes.MayServeWithReason(m1, []ClearIDEntry{{Field: "customer", Value: "cust-stranger"}})
		if !allowed || shapeWide {
			t.Fatalf("incomplete fakes: allowed=%v shapeWide=%v; want allowed=true shapeWide=false", allowed, shapeWide)
		}
	})

	t.Run("open_test_pause_candidate_never_sets_shape_wide", func(t *testing.T) {
		kind := models.Kind("Memcached")
		u1 := makeGateTestUUID(501)
		u2 := makeGateTestUUID(502)
		uLive := makeGateTestUUID(599)
		p1 := &models.Mock{
			Kind: kind,
			Name: "ot-pause-1",
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(2 * time.Minute),
				Metadata:         map[string]string{"customer": u1},
			},
		}
		p2 := &models.Mock{
			Kind: kind,
			Name: "ot-pause-2",
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(7 * time.Minute),
				Metadata:         map[string]string{"customer": u1},
			},
		}
		p3 := &models.Mock{
			Kind: kind,
			Name: "ot-pause-3",
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(2*time.Minute + time.Second),
				Metadata:         map[string]string{"customer": u2},
			},
		}
		own := &models.Mock{
			Kind: kind,
			Name: "ot-own-1",
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(5*time.Minute + 10*time.Second),
				Metadata:         map[string]string{"customer": u1},
			},
		}
		all := []*models.Mock{p1, p2, p3, own}
		extract := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{{Field: "customer", Value: m.Spec.Metadata["customer"]}}
		}
		baseOpenDB := newMayServeTestStore(8801, all, []*models.Mock{own}, t0.Add(5*time.Minute), t0.Add(6*time.Minute), nil)
		baseOpenDB.mapped = map[string]bool{}
		db := &openTestWithSchedStore{mayServeTestStore: baseOpenDB, sched: sched}
		allowedP, wideP := MayServeWithReason(MayServeConfig{
			DB:         db,
			Kind:       kind,
			ShapeMocks: all,
			ShapeKey:   func(*models.Mock) string { return "shape:ot-pause" },
			Extract:    extract,
		}, p1, []ClearIDEntry{{Field: "customer", Value: uLive}})
		if allowedP || wideP {
			t.Fatalf("open-test pause candidate: allowed=%v shapeWide=%v; want allowed=false shapeWide=false", allowedP, wideP)
		}
		// Own candidate in the open test passes via bare-UUID exemption.
		allowedOwn, wideOwn := MayServeWithReason(MayServeConfig{
			DB:         db,
			Kind:       kind,
			ShapeMocks: all,
			ShapeKey:   func(*models.Mock) string { return "shape:ot-pause" },
			Extract:    extract,
		}, own, []ClearIDEntry{{Field: "customer", Value: uLive}})
		if !allowedOwn || wideOwn {
			t.Fatalf("open-test own candidate: allowed=%v shapeWide=%v; want allowed=true shapeWide=false", allowedOwn, wideOwn)
		}
	})

	t.Run("per_recording_masked_sibling_never_sets_shape_wide", func(t *testing.T) {
		kind := models.Kind("Memcached")
		m1 := &models.Mock{
			Kind: kind,
			Name: "pm-1",
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(2 * time.Minute),
				Metadata:         map[string]string{"customer": "cust-a"},
			},
		}
		m2 := &models.Mock{
			Kind: kind,
			Name: "pm-2",
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(7 * time.Minute),
				Metadata:         map[string]string{"customer": "cust-a"},
			},
		}
		m3 := &models.Mock{
			Kind: kind,
			Name: "pm-3",
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(2*time.Minute + time.Second),
				Metadata: map[string]string{
					"customer":        "cust-b",
					"keployPIIFields": "customer: customer",
				},
			},
		}
		mocks := []*models.Mock{m1, m2, m3}
		extract := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{{Field: "customer", Value: m.Spec.Metadata["customer"]}}
		}
		baseDB := newRAMOnlyEmptyRangerStore(1, true, time.Time{})
		baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
		db := &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2}
		allowed, shapeWide := MayServeWithReason(MayServeConfig{
			DB:         db,
			Kind:       kind,
			ShapeMocks: mocks,
			ShapeKey:   func(*models.Mock) string { return "shape:per-rec-mask" },
			Extract:    extract,
		}, m1, []ClearIDEntry{{Field: "customer", Value: "cust-stranger"}})
		if allowed || shapeWide {
			t.Fatalf("per-recording masked sibling: allowed=%v shapeWide=%v; want allowed=false shapeWide=false", allowed, shapeWide)
		}

		// Legacy unnoised keployRedaction (no keployPIINoise, no field list, no
		// ReqBodyNoise) must also fail closed with shapeWide=false.
		mLegacy := &models.Mock{
			Kind: kind,
			Name: "pm-legacy",
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(2*time.Minute + 2*time.Second),
				Metadata: map[string]string{
					"customer":        "cust-b",
					"keployRedaction": "v1",
				},
			},
		}
		legacyMocks := []*models.Mock{m1, m2, mLegacy}
		baseDB2 := newRAMOnlyEmptyRangerStore(2, true, time.Time{})
		baseDB2.restage(nil, nil, legacyMocks, true, time.Time{}, sched)
		db2 := &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB2, reached: 2}
		allowedL, wideL := MayServeWithReason(MayServeConfig{
			DB:         db2,
			Kind:       kind,
			ShapeMocks: legacyMocks,
			ShapeKey:   func(*models.Mock) string { return "shape:legacy-redact" },
			Extract:    extract,
		}, m1, []ClearIDEntry{{Field: "customer", Value: "cust-stranger"}})
		if allowedL || wideL {
			t.Fatalf("legacy unnoised keployRedaction: allowed=%v shapeWide=%v; want allowed=false shapeWide=false", allowedL, wideL)
		}
	})

	t.Run("step1_per_candidate_refusal_never_stops_claim", func(t *testing.T) {
		kind := models.Kind("Memcached")
		cand1 := &models.Mock{
			Kind: kind,
			Name: "s1-cand-1",
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(2 * time.Minute),
				Metadata:         map[string]string{"owner": "alice-owner"},
			},
		}
		cand2 := &models.Mock{
			Kind: kind,
			Name: "s1-cand-2",
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(2*time.Minute + time.Second),
				Metadata:         map[string]string{"owner": "bob-owner"},
			},
		}
		mocks := []*models.Mock{cand1, cand2}
		byName := map[string]*models.Mock{cand1.Name: cand1, cand2.Name: cand2}
		extract := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{{Field: "owner", Value: m.Spec.Metadata["owner"]}}
		}
		baseDB := newRAMOnlyEmptyRangerStore(1, true, time.Time{})
		baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
		inIdx := dynamicval.NewKnownSet()
		inIdx.AddInbound("alice-owner")
		inIdx.Freeze()
		db := &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2, inbound: inIdx}

		live := []ClearIDEntry{{Field: "owner", Value: "bob-owner"}}
		allowed1, wide1 := MayServeWithReason(MayServeConfig{
			DB:         db,
			Kind:       kind,
			ShapeMocks: mocks,
			ShapeKey:   func(*models.Mock) string { return "shape:s1" },
			Extract:    extract,
		}, cand1, live)
		if allowed1 || wide1 {
			t.Fatalf("step1 cand1: allowed=%v shapeWide=%v; want allowed=false shapeWide=false", allowed1, wide1)
		}

		idx, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, ShapeBucketConfig{
			Kind:    kind,
			IsWrite: true,
			Shape:   "shape:s1-claim",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						break
					}
				}
				return nil
			},
			Extract: func(_ *models.Mock) ShapeBucketExtracted {
				return ShapeBucketExtracted{Flags: ShapeBucketRecOutside}
			},
		})
		if err != nil || !idx.Complete {
			t.Fatalf("build s1 index: err=%v complete=%v", err, idx.Complete)
		}
		qOpts := ShapeBucketQueryOpts{HasCurPause: true, CurPause: 1, PresentPauseOnly: true}
		qRes := idx.Query(nil, qOpts)
		checked := 0
		res, err := idx.ClaimNextOrderedDetailed(
			context.Background(), qRes.BucketSig, nil, qOpts,
			ShapeBucketClaimOpts{MaxLooks: 64}, nil,
			func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				checked++
				allowed, shapeWide := MayServeWithReason(MayServeConfig{
					DB:         db,
					Kind:       kind,
					ShapeMocks: mocks,
					ShapeKey:   func(*models.Mock) string { return "shape:s1" },
					Extract:    extract,
				}, byName[name], live)
				if !allowed {
					if shapeWide {
						return ShapeBucketClaimRefusedByGate, nil
					}
					return ShapeBucketClaimSkipCaller, nil
				}
				return ShapeBucketClaimWon, nil
			},
		)
		if err != nil || !res.Won || idx.RecName(res.RecIdx) != cand2.Name || checked != 2 {
			t.Fatalf("step1 claim: won=%v rec=%q checked=%d outcome=%d err=%v; want won cand2 in 2 checks",
				res.Won, idx.RecName(res.RecIdx), checked, res.Outcome, err)
		}
	})

	t.Run("list_diff_never_sets_shape_wide", func(t *testing.T) {
		kind := models.Kind("Memcached")
		m1 := &models.Mock{
			Kind: kind,
			Name: "list-1",
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(2 * time.Minute),
				Metadata:         map[string]string{"t1": "cust-a", "t2": "cust-b"},
			},
		}
		m2 := &models.Mock{
			Kind: kind,
			Name: "list-2",
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(7 * time.Minute),
				Metadata:         map[string]string{"t1": "cust-a", "t2": "cust-b"},
			},
		}
		m3 := &models.Mock{
			Kind: kind,
			Name: "list-3",
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(2*time.Minute + time.Second),
				Metadata:         map[string]string{"t1": "cust-c", "t2": "cust-d"},
			},
		}
		mocks := []*models.Mock{m1, m2, m3}
		extract := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{
				{Field: "tags", Value: m.Spec.Metadata["t1"]},
				{Field: "tags", Value: m.Spec.Metadata["t2"]},
			}
		}
		baseDB := newRAMOnlyEmptyRangerStore(1, true, time.Time{})
		baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
		allowed, shapeWide := MayServeWithReason(MayServeConfig{
			DB:         baseDB,
			Kind:       kind,
			ShapeMocks: mocks,
			ShapeKey:   func(*models.Mock) string { return "shape:list" },
			Extract:    extract,
		}, m1, []ClearIDEntry{
			{Field: "tags", Value: "cust-a"},
			{Field: "tags", Value: "cust-stranger"},
		})
		if allowed || shapeWide {
			t.Fatalf("list diff: allowed=%v shapeWide=%v; want allowed=false shapeWide=false", allowed, shapeWide)
		}
	})

	t.Run("both_spellings_body1_and_1_in_same_shape", func(t *testing.T) {
		kind := models.Kind("gRPC")
		req1 := makeGateTestUUID(9001)
		req2 := makeGateTestUUID(9002)
		req3 := makeGateTestUUID(9003)
		reqLive := makeGateTestUUID(9999)

		// Shape has BOTH "body.1" (fresh per-call request_id UUID) AND "1"
		// (repeating customer id across 2 pauses) simultaneously.
		m1 := &models.Mock{
			Kind: kind,
			Name: "grpc-both-1",
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(2 * time.Minute),
				Metadata:         map[string]string{"body.1": req1, "1": "cust-alpha"},
			},
		}
		m2 := &models.Mock{
			Kind: kind,
			Name: "grpc-both-2",
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(7 * time.Minute),
				Metadata:         map[string]string{"body.1": req2, "1": "cust-alpha"},
			},
		}
		m3 := &models.Mock{
			Kind: kind,
			Name: "grpc-both-3",
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(2*time.Minute + time.Second),
				Metadata:         map[string]string{"body.1": req3, "1": "cust-beta"},
			},
		}
		mocks := []*models.Mock{m1, m2, m3}
		extract := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{
				{Field: "body.1", Value: m.Spec.Metadata["body.1"]},
				{Field: "1", Value: m.Spec.Metadata["1"]},
			}
		}
		baseDB := newRAMOnlyEmptyRangerStore(1, true, time.Time{})
		baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
		db := &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2}
		cfg := MayServeConfig{
			DB:         db,
			Kind:       kind,
			ShapeMocks: mocks,
			ShapeKey:   func(*models.Mock) string { return "grpc:Reserve" },
			Extract:    extract,
		}

		cases := []struct {
			name          string
			live          []ClearIDEntry
			wantAllowed   bool
			wantShapeWide bool
		}{
			{
				name: "new_uuid_on_body1_same_customer_on_1_allowed",
				live: []ClearIDEntry{
					{Field: "body.1", Value: reqLive},
					{Field: "1", Value: "cust-alpha"},
				},
				wantAllowed:   true,
				wantShapeWide: false,
			},
			{
				name: "same_body1_existing_p1_customer_on_1_refused_not_wide",
				live: []ClearIDEntry{
					{Field: "body.1", Value: req1},
					{Field: "1", Value: "cust-beta"},
				},
				wantAllowed:   false,
				wantShapeWide: false,
			},
			{
				name: "same_body1_stranger_on_1_refused_shape_wide",
				live: []ClearIDEntry{
					{Field: "body.1", Value: req1},
					{Field: "1", Value: "cust-stranger"},
				},
				wantAllowed:   false,
				wantShapeWide: true,
			},
			{
				name: "new_uuid_on_body1_stranger_on_1_refused_shape_wide",
				live: []ClearIDEntry{
					{Field: "body.1", Value: reqLive},
					{Field: "1", Value: "cust-stranger"},
				},
				wantAllowed:   false,
				wantShapeWide: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				allowed, shapeWide := MayServeWithReason(cfg, m1, tc.live)
				if allowed != tc.wantAllowed || shapeWide != tc.wantShapeWide {
					t.Fatalf("%s: got (allowed=%v, shapeWide=%v); want (%v, %v)",
						tc.name, allowed, shapeWide, tc.wantAllowed, tc.wantShapeWide)
				}
			})
		}
	})
}

// TestClaimRefusedByGate_ExemptionsRunABCAndD verifies that a Step 2 refusal on
// candidate #1 NEVER sets shapeWideRefusal=true when another candidate in the
// shape could be allowed via any candidate-dependent exemption:
//   - Run A: Step 1 inbound pair (U1 -> L1) behind a Step 2 refused U0.
//   - Run B: up-to-4-digit number (980) behind a Step 2 refused long number (10012).
//   - Run C: open-test bare UUID behind Step 2 refused word ("system").
//   - Run D: flag / ISO date / epoch-ms behind Step 2 refused word ("cust-a").
func TestClaimRefusedByGate_ExemptionsRunABCAndD(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
		{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
	})
	kind := models.Kind("Memcached")
	extract := func(m *models.Mock) []ClearIDEntry {
		return []ClearIDEntry{{Field: "order_id", Value: m.Spec.Metadata["order_id"]}}
	}

	runPauseClaim := func(t *testing.T, shape string, mocks []*models.Mock, inIdx *dynamicval.KnownSet, liveVal, wantWinName string) {
		t.Helper()
		byName := make(map[string]*models.Mock, len(mocks))
		for _, m := range mocks {
			byName[m.Name] = m
		}
		baseDB := newRAMOnlyEmptyRangerStore(1, true, time.Time{})
		baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
		db := &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2, inbound: inIdx}
		idx, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, ShapeBucketConfig{
			Kind:    kind,
			IsWrite: true,
			Shape:   shape,
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						break
					}
				}
				return nil
			},
			Extract: func(_ *models.Mock) ShapeBucketExtracted {
				return ShapeBucketExtracted{Flags: ShapeBucketRecOutside}
			},
		})
		if err != nil || !idx.Complete {
			t.Fatalf("%s: build index: err=%v complete=%v", shape, err, idx.Complete)
		}
		qOpts := ShapeBucketQueryOpts{HasCurPause: true, CurPause: 1, PresentPauseOnly: true}
		qRes := idx.Query(nil, qOpts)
		live := []ClearIDEntry{{Field: "order_id", Value: liveVal}}
		cfg := MayServeConfig{
			DB:         db,
			Kind:       kind,
			ShapeMocks: mocks,
			ShapeKey:   func(*models.Mock) string { return shape },
			Extract:    extract,
		}
		res, err := idx.ClaimNextOrderedDetailed(
			context.Background(), qRes.BucketSig, nil, qOpts,
			ShapeBucketClaimOpts{MaxLooks: 64}, nil,
			func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				allowed, shapeWide := MayServeWithReason(cfg, byName[name], live)
				if !allowed {
					if shapeWide {
						return ShapeBucketClaimRefusedByGate, nil
					}
					return ShapeBucketClaimSkipCaller, nil
				}
				return ShapeBucketClaimWon, nil
			},
		)
		if err != nil || !res.Won || idx.RecName(res.RecIdx) != wantWinName {
			t.Fatalf("%s: won=%v rec=%q outcome=%d err=%v; want win %q",
				shape, res.Won, idx.RecName(res.RecIdx), res.Outcome, err, wantWinName)
		}
	}

	t.Run("runA_step1_pair_between_tests", func(t *testing.T) {
		u0 := "ord-seeded-0000"
		u1 := "ord-inbound-1111"
		l1 := "ord-live-9999"
		recA1 := &models.Mock{Kind: kind, Name: "runA-u0-p1", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2 * time.Minute), Metadata: map[string]string{"order_id": u0}}}
		recB := &models.Mock{Kind: kind, Name: "runA-u1-p1", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2*time.Minute + time.Second), Metadata: map[string]string{"order_id": u1}}}
		recA2 := &models.Mock{Kind: kind, Name: "runA-u0-p2", Spec: models.MockSpec{ReqTimestampMock: t0.Add(7 * time.Minute), Metadata: map[string]string{"order_id": u0}}}
		inIdx := dynamicval.NewKnownSet()
		inIdx.AddInbound(u1)
		inIdx.AddInboundPair(u1, l1)
		inIdx.Freeze()
		runPauseClaim(t, "shape:runA", []*models.Mock{recA1, recB, recA2}, inIdx, l1, recB.Name)
	})

	t.Run("runB_4digit_number_mixed_with_long_number", func(t *testing.T) {
		recLong1 := &models.Mock{Kind: kind, Name: "runB-10012-p1", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2 * time.Minute), Metadata: map[string]string{"order_id": "10012"}}}
		recShort := &models.Mock{Kind: kind, Name: "runB-980-p1", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2*time.Minute + time.Second), Metadata: map[string]string{"order_id": "980"}}}
		recLong2 := &models.Mock{Kind: kind, Name: "runB-10012-p2", Spec: models.MockSpec{ReqTimestampMock: t0.Add(7 * time.Minute), Metadata: map[string]string{"order_id": "10012"}}}
		runPauseClaim(t, "shape:runB", []*models.Mock{recLong1, recShort, recLong2}, nil, "975", recShort.Name)
	})

	t.Run("runC_open_test_mixed_word_and_bare_uuid", func(t *testing.T) {
		openStart := t0.Add(5 * time.Minute)
		openEnd := t0.Add(6 * time.Minute)
		uRec := makeGateTestUUID(701)
		uLive := makeGateTestUUID(702)
		prevSys := &models.Mock{Kind: kind, Name: "runC-prev-sys", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2 * time.Minute), Metadata: map[string]string{"order_id": "system"}}}
		ownSys1 := &models.Mock{Kind: kind, Name: "runC-own-sys1", Spec: models.MockSpec{ReqTimestampMock: openStart.Add(time.Second), Metadata: map[string]string{"order_id": "system"}}}
		ownSys2 := &models.Mock{Kind: kind, Name: "runC-own-sys2", Spec: models.MockSpec{ReqTimestampMock: openStart.Add(2 * time.Second), Metadata: map[string]string{"order_id": "system"}}}
		ownUUID := &models.Mock{Kind: kind, Name: "runC-own-uuid", Spec: models.MockSpec{ReqTimestampMock: openStart.Add(3 * time.Second), Metadata: map[string]string{"order_id": uRec}}}
		all := []*models.Mock{prevSys, ownSys1, ownSys2, ownUUID}
		own := []*models.Mock{ownSys1, ownSys2, ownUUID}
		baseOpen := newMayServeTestStore(9101, all, own, openStart, openEnd, nil)
		baseOpen.mapped = map[string]bool{}
		db := &openTestWithSchedStore{mayServeTestStore: baseOpen, sched: sched}
		cfg := MayServeConfig{
			DB:         db,
			Kind:       kind,
			ShapeMocks: all,
			ShapeKey:   func(*models.Mock) string { return "shape:runC" },
			Extract:    extract,
		}
		live := []ClearIDEntry{{Field: "order_id", Value: uLive}}
		allowed1, wide1 := MayServeWithReason(cfg, ownSys1, live)
		if allowed1 || wide1 {
			t.Fatalf("runC ownSys1: got (allowed=%v, wide=%v); want (false, false) so ownUUID is not hidden", allowed1, wide1)
		}
		allowedUUID, wideUUID := MayServeWithReason(cfg, ownUUID, live)
		if !allowedUUID || wideUUID {
			t.Fatalf("runC ownUUID: got (allowed=%v, wide=%v); want (true, false)", allowedUUID, wideUUID)
		}
	})

	t.Run("runD_flag_date_epoch_mixed_with_words", func(t *testing.T) {
		now := time.Now().UTC()
		recDate := now.Add(-24 * time.Hour).Format("2006-01-02")
		liveDate := now.Format("2006-01-02")
		recEpoch := fmt.Sprintf("%d", now.Add(-2*time.Minute).UnixMilli())
		liveEpoch := fmt.Sprintf("%d", now.UnixMilli())
		cases := []struct {
			name    string
			exemptV string
			liveV   string
			recTime time.Time
		}{
			{name: "flag", exemptV: "true", liveV: "false", recTime: t0.Add(2*time.Minute + time.Second)},
			{name: "iso_date", exemptV: recDate, liveV: liveDate, recTime: now.Add(-24 * time.Hour)},
			{name: "epoch_ms", exemptV: recEpoch, liveV: liveEpoch, recTime: now.Add(-2 * time.Minute)},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ts1 := t0.Add(2 * time.Minute)
				ts2 := t0.Add(7 * time.Minute)
				recW1 := &models.Mock{Kind: kind, Name: "runD-w1", Spec: models.MockSpec{ReqTimestampMock: ts1, Metadata: map[string]string{"order_id": "cust-alpha"}}}
				recEx := &models.Mock{Kind: kind, Name: "runD-ex", Spec: models.MockSpec{ReqTimestampMock: ts1.Add(time.Second), Metadata: map[string]string{"order_id": tc.exemptV}}}
				recW2 := &models.Mock{Kind: kind, Name: "runD-w2", Spec: models.MockSpec{ReqTimestampMock: ts2, Metadata: map[string]string{"order_id": "cust-alpha"}}}
				if tc.name == "epoch_ms" {
					// Keep recEx inside Pause 1 while matching now-anchored clock window.
					sNow := models.NewWindowSchedule([]models.TestWindow{
						{TestCase: "test-1", Start: now.Add(-10 * time.Minute), End: now.Add(-9 * time.Minute)},
						{TestCase: "test-2", Start: now.Add(-5 * time.Minute), End: now.Add(-4 * time.Minute)},
					})
					recW1.Spec.ReqTimestampMock = now.Add(-7 * time.Minute)
					recEx.Spec.ReqTimestampMock = now.Add(-7*time.Minute + time.Second)
					recW2.Spec.ReqTimestampMock = now.Add(-2 * time.Minute)
					mocks := []*models.Mock{recW1, recEx, recW2}
					baseDB := newRAMOnlyEmptyRangerStore(1, true, time.Time{})
					baseDB.restage(nil, nil, mocks, true, time.Time{}, sNow)
					db := &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2}
					cfg := MayServeConfig{DB: db, Kind: kind, ShapeMocks: mocks, ShapeKey: func(*models.Mock) string { return "shape:runD-epoch" }, Extract: extract}
					allowed, wide := MayServeWithReason(cfg, recW1, []ClearIDEntry{{Field: "order_id", Value: tc.liveV}})
					if allowed || wide {
						t.Fatalf("runD epoch_ms recW1: got (allowed=%v, wide=%v); want (false, false)", allowed, wide)
					}
					return
				}
				runPauseClaim(t, "shape:runD-"+tc.name, []*models.Mock{recW1, recEx, recW2}, nil, tc.liveV, recEx.Name)
			})
		}
	})
}

// TestClaimRefusedByGate_ThreeCallSequenceAAB sends A, stranger C, A, B in
// sequence on Pause 1 and verifies exact consumption order with zero
// consumption on refusal.
func TestClaimRefusedByGate_ThreeCallSequenceAAB(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	kind := models.Kind("Memcached")
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
		{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
	})
	makeRec := func(name string, ts time.Time, cust string) *models.Mock {
		return &models.Mock{
			Kind: kind,
			Name: name,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				Metadata:         map[string]string{"customer": cust},
			},
		}
	}
	recA1 := makeRec("seq-a1", t0.Add(2*time.Minute), "cust-A")
	recA2 := makeRec("seq-a2", t0.Add(2*time.Minute+time.Second), "cust-A")
	recB1 := makeRec("seq-b1", t0.Add(2*time.Minute+2*time.Second), "cust-B")
	recAP2 := makeRec("seq-ap2", t0.Add(7*time.Minute), "cust-A")
	mocks := []*models.Mock{recA1, recA2, recB1, recAP2}
	byName := map[string]*models.Mock{recA1.Name: recA1, recA2.Name: recA2, recB1.Name: recB1, recAP2.Name: recAP2}

	baseDB := newRAMOnlyEmptyRangerStore(1, true, time.Time{})
	baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
	db := &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2}
	idx, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, ShapeBucketConfig{
		Kind: kind, IsWrite: true, Shape: "seq-aab",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for _, m := range mocks {
				if !visit(m) {
					break
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				Flags: ShapeBucketRecOutside,
				Slots: []ShapeBucketSlot{{FieldName: "customer", Value: m.Spec.Metadata["customer"], Class: ShapeBucketSlotUUID}},
			}
		},
	})
	if err != nil || !idx.Complete {
		t.Fatalf("build seq index: err=%v complete=%v", err, idx.Complete)
	}
	extract := func(m *models.Mock) []ClearIDEntry {
		return []ClearIDEntry{{Field: "customer", Value: m.Spec.Metadata["customer"]}}
	}
	cfg := MayServeConfig{DB: db, Kind: kind, ShapeMocks: mocks, ShapeKey: func(*models.Mock) string { return "shape:seq-aab" }, Extract: extract}
	qOpts := ShapeBucketQueryOpts{HasCurPause: true, CurPause: 1, PresentPauseOnly: true}
	claimOne := func(cust string) (ShapeBucketClaimResult, string) {
		slots := []ShapeBucketSlot{{FieldName: "customer", Value: cust, Class: ShapeBucketSlotUUID}}
		live := []ClearIDEntry{{Field: "customer", Value: cust}}
		q := idx.Query(slots, qOpts)
		res, cerr := idx.ClaimNextOrderedDetailed(
			context.Background(), q.BucketSig, slots, qOpts,
			ShapeBucketClaimOpts{MaxLooks: 64}, nil,
			func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				allowed, shapeWide := MayServeWithReason(cfg, byName[name], live)
				if !allowed {
					if shapeWide {
						return ShapeBucketClaimRefusedByGate, nil
					}
					return ShapeBucketClaimSkipCaller, nil
				}
				return ShapeBucketClaimWon, nil
			},
		)
		if cerr != nil {
			t.Fatalf("claim %s err: %v", cust, cerr)
		}
		nm := ""
		if res.Won {
			nm = idx.RecName(res.RecIdx)
		}
		return res, nm
	}

	r1, n1 := claimOne("cust-A")
	rRef, _ := claimOne("cust-C-stranger")
	r2, n2 := claimOne("cust-A")
	r3, n3 := claimOne("cust-B")
	if !r1.Won || n1 != recA1.Name ||
		rRef.Won || rRef.Outcome != ShapeBucketClaimOutcomeRefused ||
		!r2.Won || n2 != recA2.Name ||
		!r3.Won || n3 != recB1.Name {
		t.Fatalf("sequence A,C,A,B got (%v:%s, %v:%d, %v:%s, %v:%s)",
			r1.Won, n1, rRef.Won, rRef.Outcome, r2.Won, n2, r3.Won, n3)
	}
}

// TestClaimRefusedByGate_RandomParity500Rounds runs 500 seeded random rounds
// (in BOTH forward and reversed candidate orders = 1,000 parity checks) mixing
// 3+ kinds of recorded values in the same field (plain words, bare UUIDs,
// prefixed UUIDs, <=4-digit numbers, long numbers, ISO dates, 13-digit epochs,
// flags, measured durations, missing fields, and inbound pairs across both
// pause and open-test modes, both RepeatableRead=false/true, and both
// prefProj==nil / prefProj!=nil).
//
// In every round and order it verifies:
//  1. If any visible candidate returns (allowed=false, shapeWide=true),
//     MayServe is false for EVERY visible candidate in the shape.
//  2. ClaimNextOrderedDetailed with ShapeBucketClaimRefusedByGate produces the
//     EXACT same Won, winning recording name, and consumed set as a full scan
//     with ShapeBucketClaimSkipCaller (ignoring shapeWide).
func TestClaimRefusedByGate_RandomParity500Rounds(t *testing.T) {
	rng := rand.New(rand.NewSource(20261230))
	now := time.Now().UTC()
	t0 := now.Add(-20 * time.Minute)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
		{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
	})
	kind := models.Kind("Memcached")

	wordPool := []string{"cust-alpha", "cust-beta", "cust-gamma", "system", "org-delta"}
	uuidPool := []string{makeGateTestUUID(101), makeGateTestUUID(102), makeGateTestUUID(103), makeGateTestUUID(104)}
	prefUUIDPool := []string{"cust-" + makeGateTestUUID(201), "cust-" + makeGateTestUUID(202), "vip-" + makeGateTestUUID(203)}
	shortNumPool := []string{"7", "42", "980", "975", "1234"}
	longNumPool := []string{"10012", "10013", "99999"}
	flagPool := []string{"true", "false", "yes", "no"}
	datePool := []string{now.Add(-24 * time.Hour).Format("2006-01-02"), now.Format("2006-01-02"), now.Add(-48 * time.Hour).Format("2006-01-02")}
	epochPool := []string{fmt.Sprintf("%d", now.Add(-15*time.Minute).UnixMilli()), fmt.Sprintf("%d", now.UnixMilli())}
	measPool := []string{"12ms", "45ms", "250ms"}

	pickKindVal := func(k int) string {
		switch k {
		case 0:
			return wordPool[rng.Intn(len(wordPool))]
		case 1:
			return uuidPool[rng.Intn(len(uuidPool))]
		case 2:
			return prefUUIDPool[rng.Intn(len(prefUUIDPool))]
		case 3:
			return shortNumPool[rng.Intn(len(shortNumPool))]
		case 4:
			return longNumPool[rng.Intn(len(longNumPool))]
		case 5:
			return flagPool[rng.Intn(len(flagPool))]
		case 6:
			return datePool[rng.Intn(len(datePool))]
		case 7:
			return epochPool[rng.Intn(len(epochPool))]
		default:
			return measPool[rng.Intn(len(measPool))]
		}
	}

	const numRounds = 500
	wideStops := 0
	bareWideStops := 0
	for round := 0; round < numRounds; round++ {
		// Pick 3 distinct value kinds to mix into the same field, plus an
		// optional pure-word/UUID case (1 in 5 rounds) so shapeWide=true fires
		// frequently and gets heavily parity-tested too.
		pureIDs := round%5 == 0
		var kinds [3]int
		if pureIDs {
			kinds = [3]int{0, 1, 4}
		} else {
			perm := rng.Perm(9)
			kinds = [3]int{perm[0], perm[1], perm[2]}
		}

		// Build 4..7 recordings across Pause 1 and Pause 2 with at least one
		// repeating value across both pauses so Step 2 pause activates often.
		nP1 := 2 + rng.Intn(3)
		nP2 := 2 + rng.Intn(2)
		repeatVal := pickKindVal(kinds[0])
		useMissing := !pureIDs && rng.Intn(4) == 0
		useInboundPair := rng.Intn(4) == 0
		usePrefProj := rng.Intn(2) == 0
		repeatable := rng.Intn(3) == 0
		openMode := rng.Intn(4) == 0
		bareMode := rng.Intn(3) // 0=all false, 1=all true, 2=mixed per-candidate
		useAnchoredNoise := !pureIDs && rng.Intn(5) == 0
		useLegacyRedaction := !pureIDs && rng.Intn(6) == 0

		baseMocks := make([]*models.Mock, 0, nP1+nP2)
		for i := 0; i < nP1; i++ {
			var v string
			switch {
			case i == 0:
				v = repeatVal
			case useMissing && i == nP1-1:
				v = ""
			default:
				v = pickKindVal(kinds[i%3])
			}
			ts := t0.Add(2*time.Minute + time.Duration(i)*time.Second)
			if openMode {
				ts = t0.Add(5*time.Minute + time.Duration(i+1)*time.Second)
			}
			meta := map[string]string{"tenant": "T-1"}
			if v != "" {
				meta["val"] = v
			}
			var noise []string
			var reqBodyNoise map[string][]string
			if useAnchoredNoise && i == nP1-1 && v != "" {
				noise = []string{"^" + regexp.QuoteMeta(v) + "$"}
			}
			if useLegacyRedaction && i == nP1-1 {
				meta["keployRedaction"] = "v1"
				reqBodyNoise = map[string][]string{"email": {"^.*$"}}
			}
			baseMocks = append(baseMocks, &models.Mock{
				Kind:  kind,
				Name:  fmt.Sprintf("r%d-p1-%d", round, i),
				Noise: noise,
				Spec:  models.MockSpec{ReqTimestampMock: ts, Metadata: meta, ReqBodyNoise: reqBodyNoise},
			})
		}
		for i := 0; i < nP2; i++ {
			v := repeatVal
			if i > 0 {
				v = pickKindVal(kinds[(i+1)%3])
			}
			ts := t0.Add(7*time.Minute + time.Duration(i)*time.Second)
			if openMode {
				// Earlier pause so Step 2 open-test has earlier evidence.
				ts = t0.Add(2*time.Minute + time.Duration(i)*time.Second)
			}
			baseMocks = append(baseMocks, &models.Mock{
				Kind: kind,
				Name: fmt.Sprintf("r%d-p2-%d", round, i),
				Spec: models.MockSpec{
					ReqTimestampMock: ts,
					Metadata:         map[string]string{"tenant": "T-1", "val": v},
				},
			})
		}

		// Choose live value: either a fresh value from one of the mixed kinds,
		// a brand-new stranger, or an inbound-paired live token.
		var liveVal string
		switch rng.Intn(4) {
		case 0:
			liveVal = fmt.Sprintf("stranger-%d", round)
		case 1:
			liveVal = makeGateTestUUID(50000 + round)
		case 2:
			liveVal = pickKindVal(kinds[rng.Intn(3)])
		default:
			liveVal = shortNumPool[rng.Intn(len(shortNumPool))]
		}

		var inIdx *dynamicval.KnownSet
		if useInboundPair {
			inIdx = dynamicval.NewKnownSet()
			// Pair one of the Pause-1 / own recordings with liveVal.
			if pv := baseMocks[nP1-1].Spec.Metadata["val"]; pv != "" && pv != liveVal {
				inIdx.AddInbound(pv)
				inIdx.AddInboundPair(pv, liveVal)
			}
			inIdx.Freeze()
		}

		extract := func(m *models.Mock) []ClearIDEntry {
			ents := []ClearIDEntry{{Field: "tenant", Value: m.Spec.Metadata["tenant"]}}
			if v := m.Spec.Metadata["val"]; v != "" {
				ents = append(ents, ClearIDEntry{Field: "val", Value: v})
			}
			return ents
		}
		live := []ClearIDEntry{{Field: "tenant", Value: "T-1"}, {Field: "val", Value: liveVal}}
		shapeKeyFn := func(*models.Mock) string { return fmt.Sprintf("shape:rnd-%d", round) }

		// Test BOTH forward and reversed candidate orders.
		for order := 0; order < 2; order++ {
			mocks := make([]*models.Mock, len(baseMocks))
			copy(mocks, baseMocks)
			if order == 1 {
				for i, j := 0, len(mocks)-1; i < j; i, j = i+1, j-1 {
					mocks[i], mocks[j] = mocks[j], mocks[i]
				}
			}
			byName := make(map[string]*models.Mock, len(mocks))
			var visible []*models.Mock
			for _, m := range mocks {
				byName[m.Name] = m
				if openMode {
					if !m.Spec.ReqTimestampMock.Before(t0.Add(5*time.Minute)) && !m.Spec.ReqTimestampMock.After(t0.Add(6*time.Minute)) {
						visible = append(visible, m)
					}
				} else {
					if m.Spec.ReqTimestampMock.Before(t0.Add(5 * time.Minute)) {
						visible = append(visible, m)
					}
				}
			}

			var db MockMemDb
			if openMode {
				baseOpen := newMayServeTestStore(uint64(10000+round*2+order), mocks, visible, t0.Add(5*time.Minute), t0.Add(6*time.Minute), nil)
				baseOpen.mapped = map[string]bool{}
				if inIdx != nil {
					db = &openTestSchedInboundStore{openTestWithSchedStore: &openTestWithSchedStore{mayServeTestStore: baseOpen, sched: sched}, inbound: inIdx}
				} else {
					db = &openTestWithSchedStore{mayServeTestStore: baseOpen, sched: sched}
				}
			} else {
				baseDB := newRAMOnlyEmptyRangerStore(uint64(20000+round*2+order), true, time.Time{})
				baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
				db = &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2, inbound: inIdx}
			}
			isBareForMock := func(m *models.Mock) bool {
				switch bareMode {
				case 1:
					return true
				case 2:
					return len(m.Name) > 0 && (m.Name[len(m.Name)-1]-'0')%2 == 1
				default:
					return false
				}
			}
			cfgFor := func(m *models.Mock) MayServeConfig {
				return MayServeConfig{
					DB:               db,
					Kind:             kind,
					ShapeMocks:       mocks,
					ShapeKey:         shapeKeyFn,
					Extract:          extract,
					BareReceiptWrite: isBareForMock(m),
				}
			}

			// Invariant 1: if ANY visible candidate returns (false, true),
			// MayServe MUST return false for EVERY visible candidate.
			anyWide := false
			anyBareWide := false
			anyAllowed := false
			var wideName, allowedName string
			for _, m := range visible {
				c := cfgFor(m)
				allowed, wide := MayServeWithReason(c, m, live)
				if allowed {
					anyAllowed = true
					allowedName = m.Name
				} else if wide {
					anyWide = true
					wideName = m.Name
					if c.BareReceiptWrite {
						anyBareWide = true
					}
				}
			}
			if anyWide && anyAllowed {
				t.Fatalf("round=%d order=%d open=%v bareMode=%d live=%q: candidate %s returned shapeWide=true while visible candidate %s (val=%q) is allowed!",
					round, order, openMode, bareMode, liveVal, wideName, allowedName, byName[allowedName].Spec.Metadata["val"])
			}
			if anyWide {
				wideStops++
			}
			if anyBareWide {
				bareWideStops++
			}

			// Invariant 2 (Pause mode via ClaimNextOrderedDetailed): shortcut
			// with ShapeBucketClaimRefusedByGate vs full scan with SkipCaller.
			if openMode {
				continue
			}
			buildIdx := func(tag string) *ShapeBucketIndex {
				ix, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, ShapeBucketConfig{
					Kind:    kind,
					IsWrite: true,
					Shape:   fmt.Sprintf("rnd-%d-%d-%s", round, order, tag),
					Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
						for _, m := range mocks {
							if !visit(m) {
								break
							}
						}
						return nil
					},
					Extract: func(m *models.Mock) ShapeBucketExtracted {
						if !usePrefProj {
							return ShapeBucketExtracted{Flags: ShapeBucketRecOutside}
						}
						return ShapeBucketExtracted{
							Flags: ShapeBucketRecOutside,
							Slots: []ShapeBucketSlot{{FieldName: "tenant", Value: m.Spec.Metadata["tenant"], Class: ShapeBucketSlotUUID}},
						}
					},
				})
				if err != nil || !ix.Complete {
					t.Fatalf("round=%d build index err=%v", round, err)
				}
				return ix
			}
			var qSlots []ShapeBucketSlot
			if usePrefProj {
				qSlots = []ShapeBucketSlot{{FieldName: "tenant", Value: "T-1", Class: ShapeBucketSlotUUID}}
			}
			qOpts := ShapeBucketQueryOpts{HasCurPause: true, CurPause: 1, PresentPauseOnly: true}
			cOpts := ShapeBucketClaimOpts{RepeatableRead: repeatable, MaxLooks: 64}

			ixFast := buildIdx("fast")
			ixFull := buildIdx("full")
			qFast := ixFast.Query(qSlots, qOpts)
			qFull := ixFull.Query(qSlots, qOpts)

			fastSpent := map[string]bool{}
			fullSpent := map[string]bool{}
			resFast, errFast := ixFast.ClaimNextOrderedDetailed(
				context.Background(), qFast.BucketSig, qSlots, qOpts, cOpts, nil,
				func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
					cand := byName[name]
					allowed, shapeWide := MayServeWithReason(cfgFor(cand), cand, live)
					if !allowed {
						if shapeWide {
							return ShapeBucketClaimRefusedByGate, nil
						}
						return ShapeBucketClaimSkipCaller, nil
					}
					if repeatable {
						return ShapeBucketClaimWonKeepUnspent, nil
					}
					fastSpent[name] = true
					return ShapeBucketClaimWon, nil
				},
			)
			resFull, errFull := ixFull.ClaimNextOrderedDetailed(
				context.Background(), qFull.BucketSig, qSlots, qOpts, cOpts, nil,
				func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
					cand := byName[name]
					if !MayServe(cfgFor(cand), cand, live) {
						return ShapeBucketClaimSkipCaller, nil
					}
					if repeatable {
						return ShapeBucketClaimWonKeepUnspent, nil
					}
					fullSpent[name] = true
					return ShapeBucketClaimWon, nil
				},
			)
			if errFast != nil || errFull != nil {
				t.Fatalf("round=%d order=%d errFast=%v errFull=%v", round, order, errFast, errFull)
			}
			fastWin, fullWin := "", ""
			if resFast.Won {
				fastWin = ixFast.RecName(resFast.RecIdx)
			}
			if resFull.Won {
				fullWin = ixFull.RecName(resFull.RecIdx)
			}
			if resFast.Won != resFull.Won || fastWin != fullWin || len(fastSpent) != len(fullSpent) {
				t.Fatalf("round=%d order=%d parity mismatch: fast=(won=%v rec=%q outcome=%d spent=%v) full=(won=%v rec=%q outcome=%d spent=%v)",
					round, order, resFast.Won, fastWin, resFast.Outcome, fastSpent, resFull.Won, fullWin, resFull.Outcome, fullSpent)
			}
			for k := range fastSpent {
				if !fullSpent[k] {
					t.Fatalf("round=%d order=%d spent mismatch: fast=%v full=%v", round, order, fastSpent, fullSpent)
				}
			}
			if resFast.Outcome == ShapeBucketClaimOutcomeRefused && resFull.Won {
				t.Fatalf("round=%d order=%d fast Refused while full won %q", round, order, fullWin)
			}
		}
	}
	if wideStops == 0 || bareWideStops == 0 {
		t.Fatalf("random parity test exercised wideStops=%d bareWideStops=%d; expected both > 0", wideStops, bareWideStops)
	}
	t.Logf("random parity 500 rounds x 2 orders = 1000 checks: 0 diffs, wideStops=%d, bareWideStops=%d", wideStops, bareWideStops)
}

type openTestSchedInboundStore struct {
	*openTestWithSchedStore
	inbound *dynamicval.KnownSet
}

func (s *openTestSchedInboundStore) InboundOrigin() (*dynamicval.KnownSet, bool) {
	return s.inbound, false
}

type chronoBucketTestStore struct {
	*claimGateTestStore
	setEnd    bool
	winActive bool
	winStart  time.Time
	winEnd    time.Time
	ownNames  map[string]bool
}

func (s *chronoBucketTestStore) RunPlace() models.RunPlace {
	return models.RunPlace{
		Windows: s.RecordedWindowSchedule(),
		Reached: s.reached,
		SetEnd:  s.setEnd,
	}
}

func (s *chronoBucketTestStore) IsTestWindowActive() bool {
	return s.winActive
}

func (s *chronoBucketTestStore) CurrentTestWindow() (time.Time, time.Time) {
	return s.winStart, s.winEnd
}

func (s *chronoBucketTestStore) IsOutsideTest() bool {
	return !s.winActive
}

func (s *chronoBucketTestStore) OwnedByOpenTest(m *models.Mock) bool {
	if m == nil || len(s.ownNames) == 0 {
		return false
	}
	return s.ownNames[m.Name]
}

func (s *chronoBucketTestStore) Keep(slot any, mk func() any) (any, bool) {
	return s.ramOnlyEmptyRangerStore.Keep(slot, mk)
}

var _ ParserKeep = (*chronoBucketTestStore)(nil)
var _ TestOwner = (*chronoBucketTestStore)(nil)

// TestClaimRefusedByGate_CurrentChronoBucketParityCasesABC verifies that
// currentChronoBucket agrees with CurrentPauseIndex across all three divergence
// cases where raw RunPlace.Reached+1 lags behind visible pauses:
//   - (a) non-exact closed window (KEPLOY_PROVEN unset after CloseActiveTestWindow:
//     Reached is odd RunOpen(i) while IsTestWindowActive() == false),
//   - (b) EndRunSet (SetEnd == true while Reached stays at an earlier anchor),
//   - (c) non-exact active window (CurrentTestWindow already advanced to a later
//     window index before RunPlace.Reached caught up).
//
// In all three cases, a customer recorded in Pause 2 (minBucket=5) is visible
// and MUST receive shapeWideRefusal=false (never falsely stopped on check #1),
// while a true stranger still stops on check #1 with shapeWideRefusal=true.
func TestClaimRefusedByGate_CurrentChronoBucketParityCasesABC(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	kind := models.Kind("Memcached")
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
		{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
		{TestCase: "test-3", Start: t0.Add(10 * time.Minute), End: t0.Add(11 * time.Minute)},
	})
	makeRec := func(name string, ts time.Time, cust string) *models.Mock {
		return &models.Mock{
			Kind: kind,
			Name: name,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				Metadata:         map[string]string{"customer": cust},
			},
		}
	}
	p1A := makeRec("cb-p1-a", t0.Add(2*time.Minute), "cust-A")
	p2A := makeRec("cb-p2-a", t0.Add(7*time.Minute), "cust-A")
	p2B := makeRec("cb-p2-b", t0.Add(7*time.Minute+time.Second), "cust-B")
	t3Own1 := makeRec("cb-t3-own1", t0.Add(10*time.Minute+time.Second), "cust-A")
	t3Own2 := makeRec("cb-t3-own2", t0.Add(10*time.Minute+2*time.Second), "cust-A")
	t3Own3 := makeRec("cb-t3-own3", t0.Add(10*time.Minute+3*time.Second), "cust-X")
	mocks := []*models.Mock{p1A, p2A, p2B, t3Own1, t3Own2, t3Own3}
	extract := func(m *models.Mock) []ClearIDEntry {
		return []ClearIDEntry{{Field: "customer", Value: m.Spec.Metadata["customer"]}}
	}

	cases := []struct {
		name      string
		reached   int
		setEnd    bool
		winActive bool
		winStart  time.Time
		winEnd    time.Time
		cand      *models.Mock
	}{
		{
			name:      "a_non_exact_closed_window_after_test2",
			reached:   models.RunOpen(1), // 3 (odd), IsTestWindowActive=false -> CurrentPauseIndex=2 (bucket 5)
			setEnd:    false,
			winActive: false,
			cand:      p1A,
		},
		{
			name:      "b_after_end_run_set",
			reached:   models.RunEnd(0), // 2, SetEnd=true -> CurrentPauseIndex=3 (all visible)
			setEnd:    true,
			winActive: false,
			cand:      p1A,
		},
		{
			name:      "c_non_exact_active_window_test3_ahead_of_reached",
			reached:   models.RunEnd(0), // 2, CurrentTestWindow=test-3 (idx 2) -> CurrentPauseIndex=2 (bucket >= 5)
			setEnd:    false,
			winActive: true,
			winStart:  t0.Add(10 * time.Minute),
			winEnd:    t0.Add(11 * time.Minute),
			cand:      t3Own1,
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var own []*models.Mock
			var ownNames map[string]bool
			outside := mocks
			if tc.winActive {
				own = []*models.Mock{t3Own1, t3Own2, t3Own3}
				ownNames = map[string]bool{t3Own1.Name: true, t3Own2.Name: true, t3Own3.Name: true}
				outside = []*models.Mock{p1A, p2A, p2B}
			}
			baseDB := newRAMOnlyEmptyRangerStore(uint64(30000+i), !tc.winActive, tc.winStart)
			baseDB.restage(own, nil, outside, !tc.winActive, tc.winStart, sched)
			db := &chronoBucketTestStore{
				claimGateTestStore: &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: tc.reached},
				setEnd:             tc.setEnd,
				winActive:          tc.winActive,
				winStart:           tc.winStart,
				winEnd:             tc.winEnd,
				ownNames:           ownNames,
			}
			// Verify CurrentPauseIndex itself reports >= 2 in all three cases.
			curP, _, okP := CurrentPauseIndex(db)
			if !okP || curP < 2 {
				t.Fatalf("%s: CurrentPauseIndex = (%d, %v), want >= 2", tc.name, curP, okP)
			}
			cfg := MayServeConfig{
				DB:         db,
				Kind:       kind,
				ShapeMocks: mocks,
				ShapeKey:   func(*models.Mock) string { return "shape:" + tc.name },
				Extract:    extract,
			}
			// Visible Pause-2 customer cust-B checked against tc.cand MUST NOT
			// be shape-wide refused (shapeWide must be false so p2B can win).
			allowedB, wideB := MayServeWithReason(cfg, tc.cand, []ClearIDEntry{{Field: "customer", Value: "cust-B"}})
			if allowedB || wideB {
				t.Fatalf("%s visible cust-B on %s: got (allowed=%v, shapeWide=%v); want (false, false)", tc.name, tc.cand.Name, allowedB, wideB)
			}
			// A brand-new stranger absent from every bucket still gets shapeWide=true.
			allowedStr, wideStr := MayServeWithReason(cfg, tc.cand, []ClearIDEntry{{Field: "customer", Value: "cust-stranger"}})
			if allowedStr || !wideStr {
				t.Fatalf("%s stranger on %s: got (allowed=%v, shapeWide=%v); want (false, true)", tc.name, tc.cand.Name, allowedStr, wideStr)
			}
		})
	}
}

// TestClaimRefusedByGate_FourMetadataKeysTable verifies mockMayMaskField and
// MayServeWithReason shapeWide behavior across all four masking metadata keys
// (keployPIINoise, keployRedaction, keployPIIUnmasked, keployPIIFields) plus
// keployPII="blanked", case-variant keployPIIFields, and truncated "and more".
func TestClaimRefusedByGate_FourMetadataKeysTable(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	kind := models.Kind("Memcached")
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
		{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
	})

	rows := []struct {
		name          string
		extraMeta     map[string]string
		reqBodyNoise  map[string][]string
		m12Noise      []string
		m3Cust        string
		m3Noise       []string
		fieldName     string
		wantShapeWide bool
	}{
		{
			name: "keployPIINoise_with_sibling_email_keeps_clear_customer_wide",
			extraMeta: map[string]string{
				"keployPIINoise":  "1",
				"keployPIIFields": "memcached.mail: email",
			},
			m12Noise:      []string{"^a@x\\.test$"},
			m3Noise:       []string{"^c@x\\.test$"},
			reqBodyNoise:  map[string][]string{"email": {"^.*$"}},
			wantShapeWide: true,
		},
		{
			name: "keployRedaction_with_keployPIINoise_and_anchored_noise_keeps_clear_customer_wide",
			extraMeta: map[string]string{
				"keployRedaction": "v1",
				"keployPIINoise":  "1",
				"keployPIIFields": "memcached.mail: email",
			},
			m12Noise:      []string{"^a@x\\.test$"},
			m3Noise:       []string{"^c@x\\.test$"},
			reqBodyNoise:  map[string][]string{"email": {"^.*$"}},
			wantShapeWide: true,
		},
		{
			name: "keployPIINoise_with_redaction_and_empty_noise_fails_closed",
			extraMeta: map[string]string{
				"keployRedaction": "v1",
				"keployPIINoise":  "1",
				"keployPIIFields": "memcached.mail: email",
			},
			wantShapeWide: false,
		},
		{
			name: "keployPIINoise_anchored_mock_noise_on_sibling_secret_fails_closed",
			extraMeta: map[string]string{
				"keployRedaction": "v1",
				"keployPIINoise":  "1",
				"keployPIIFields": "memcached.mail: email",
			},
			m12Noise:      []string{"^a@x\\.test$"},
			m3Cust:        "sk_live_fake_b",
			m3Noise:       []string{"^c@x\\.test$", "^sk_live_fake_b$"},
			reqBodyNoise:  map[string][]string{"email": {"^.*$"}},
			wantShapeWide: false,
		},
		{
			name: "keployPIINoise_with_and_more_and_sibling_noise_fails_closed",
			extraMeta: map[string]string{
				"keployPIINoise":  "1",
				"keployPIIFields": "email: email, and more",
			},
			m12Noise:      []string{"^a@x\\.test$"},
			m3Cust:        "fake-cust-b",
			m3Noise:       []string{"^c@x\\.test$", "^fake-cust-b$"},
			wantShapeWide: false,
		},
		{
			name:          "secret_only_anchored_mock_noise_without_metadata_fails_closed",
			m3Cust:        "sk_live_fake_b",
			m3Noise:       []string{"^sk_live_fake_b$"},
			wantShapeWide: false,
		},
		{
			name: "keployRedaction_legacy_unnoised_without_proof_or_field_list_fails_closed",
			extraMeta: map[string]string{
				"keployRedaction": "v1",
			},
			wantShapeWide: false,
		},
		{
			name: "keployRedaction_unnoised_with_sibling_piiFields_and_unrelated_reqBodyNoise_fails_closed",
			extraMeta: map[string]string{
				"keployRedaction": "v1",
				"keployPIIFields": "email: email",
			},
			reqBodyNoise:  map[string][]string{"email": {"^.*$"}},
			wantShapeWide: false,
		},
		{
			name: "keployPII_unscoped_v1_without_fields_or_proof_fails_closed",
			extraMeta: map[string]string{
				"keployPII": "v1",
			},
			wantShapeWide: false,
		},
		{
			name: "keployPIIUnmasked_fails_closed",
			extraMeta: map[string]string{
				"keployPIIUnmasked": "1",
				"keployPIINoise":    "1",
			},
			m12Noise:      []string{"^a@x\\.test$"},
			m3Noise:       []string{"^c@x\\.test$"},
			wantShapeWide: false,
		},
		{
			name: "keployPIIFields_naming_customer_case_variant_fails_closed",
			extraMeta: map[string]string{
				"keployPIIFields": "pii: Body.Customer",
			},
			wantShapeWide: false,
		},
		{
			name: "keployPIIFields_array_brackets_stripped_fails_closed",
			extraMeta: map[string]string{
				"keployPIIFields": "email: body.customers",
			},
			fieldName:     "body.customers[]",
			wantShapeWide: false,
		},
		{
			name: "keployPIIFields_truncated_and_more_without_proof_fails_closed",
			extraMeta: map[string]string{
				"keployPIIFields": "email: email, and more",
			},
			wantShapeWide: false,
		},
		{
			name: "keployPIIFields_truncated_ellipsis_without_proof_fails_closed",
			extraMeta: map[string]string{
				"keployPIIFields": "email: email, ...",
			},
			wantShapeWide: false,
		},
		{
			name: "keployPIIFields_truncated_unicode_ellipsis_without_proof_fails_closed",
			extraMeta: map[string]string{
				"keployPIIFields": "email: email, \u2026",
			},
			wantShapeWide: false,
		},
		{
			name: "keployPIIFields_bare_kind_email_on_sibling_fails_closed",
			extraMeta: map[string]string{
				"keployPIIFields": "email: memcached",
			},
			m3Cust:        "secret.user@example.com",
			fieldName:     "contact",
			wantShapeWide: false,
		},
		{
			name: "keployPIIFields_truncated_a_field_without_proof_fails_closed",
			extraMeta: map[string]string{
				"keployPIIFields": "email: a field",
			},
			wantShapeWide: false,
		},
		{
			name: "keployPII_blanked_fails_closed",
			extraMeta: map[string]string{
				"keployPII": "blanked",
			},
			wantShapeWide: false,
		},
	}

	for idx, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			custField := tc.fieldName
			if custField == "" {
				custField = "customer"
			}
			m3Cust := tc.m3Cust
			if m3Cust == "" {
				m3Cust = "cust-b"
			}
			rowExtract := func(m *models.Mock) []ClearIDEntry {
				return []ClearIDEntry{
					{Field: custField, Value: m.Spec.Metadata["customer"]},
					{Field: "email", Value: m.Spec.Metadata["email"]},
				}
			}
			makeMeta := func(cust, email string, withExtra bool) map[string]string {
				md := map[string]string{"customer": cust, "email": email}
				if withExtra {
					for k, v := range tc.extraMeta {
						md[k] = v
					}
				}
				return md
			}
			// For wantShapeWide=true rows, stamp extraMeta on ALL mocks (including m1)
			// to prove clear sibling "customer" still gets shapeWide=true on masked
			// recordings. For wantShapeWide=false rows, stamp extraMeta/m3Noise on
			// sibling m3 while m1 stays clear so MayServe refuses m1 with
			// shapeWide=false (never hiding masked sibling m3).
			m1 := &models.Mock{Kind: kind, Name: "mk-1", Noise: tc.m12Noise, Spec: models.MockSpec{ReqTimestampMock: t0.Add(2 * time.Minute), Metadata: makeMeta("cust-a", "a@x.test", tc.wantShapeWide), ReqBodyNoise: tc.reqBodyNoise}}
			m2 := &models.Mock{Kind: kind, Name: "mk-2", Noise: tc.m12Noise, Spec: models.MockSpec{ReqTimestampMock: t0.Add(7 * time.Minute), Metadata: makeMeta("cust-a", "b@x.test", tc.wantShapeWide), ReqBodyNoise: tc.reqBodyNoise}}
			m3 := &models.Mock{Kind: kind, Name: "mk-3", Noise: tc.m3Noise, Spec: models.MockSpec{ReqTimestampMock: t0.Add(2*time.Minute + time.Second), Metadata: makeMeta(m3Cust, "c@x.test", true), ReqBodyNoise: tc.reqBodyNoise}}
			mocks := []*models.Mock{m1, m2, m3}
			baseDB := newRAMOnlyEmptyRangerStore(uint64(31000+idx), true, time.Time{})
			baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
			db := &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2}
			allowed, wide := MayServeWithReason(MayServeConfig{
				DB:         db,
				Kind:       kind,
				ShapeMocks: mocks,
				ShapeKey:   func(*models.Mock) string { return "shape:meta-" + tc.name },
				Extract:    rowExtract,
			}, m1, []ClearIDEntry{
				{Field: custField, Value: "cust-stranger"},
				{Field: "email", Value: "a@x.test"},
			})
			if allowed || wide != tc.wantShapeWide {
				t.Fatalf("%s: got (allowed=%v, shapeWide=%v); want (false, %v)", tc.name, allowed, wide, tc.wantShapeWide)
			}
		})
	}
}

// TestClaimRefusedByGate_30kMaskedShape_200Callers_BareReceiptWriteTrue verifies
// that setting BareReceiptWrite=true on 30,000 masked recordings (prefixed
// customer IDs, matching real vmail- writes) keeps shapeWide active so the 1st
// refused call does 1 lookup and 200 concurrent callers (67 recorded + 133
// strangers) do exactly 200 lookups (1.00/call), 0 WindowEnded.
func TestClaimRefusedByGate_30kMaskedShape_200Callers_BareReceiptWriteTrue(t *testing.T) {
	const (
		totalMocks = 30000
		numCallers = 200
		maxLooks   = 64
	)
	t0 := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	kind := models.Kind("Memcached")
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
		{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
		{TestCase: "test-3", Start: t0.Add(10 * time.Minute), End: t0.Add(11 * time.Minute)},
	})
	custIDs := make([]string, numCallers)
	strangerIDs := make([]string, numCallers)
	for i := 0; i < numCallers; i++ {
		custIDs[i] = fmt.Sprintf("cust-%05d", i+1)
		strangerIDs[i] = fmt.Sprintf("cust-stranger-%05d", i+1)
	}
	perPause := totalMocks / 3
	mocks := make([]*models.Mock, totalMocks)
	byName := make(map[string]*models.Mock, totalMocks)
	for i := 0; i < totalMocks; i++ {
		pauseIdx := i / perPause
		if pauseIdx > 2 {
			pauseIdx = 2
		}
		var ts time.Time
		var custID string
		switch pauseIdx {
		case 0:
			ts = t0.Add(2*time.Minute + time.Duration(i%perPause)*time.Microsecond)
			custID = custIDs[i%67]
		case 1:
			ts = t0.Add(7*time.Minute + time.Duration(i%perPause)*time.Microsecond)
			if i%perPause == 0 {
				custID = custIDs[0]
			} else {
				custID = custIDs[67+(i%67)]
			}
		default:
			ts = t0.Add(12*time.Minute + time.Duration(i%perPause)*time.Microsecond)
			custID = custIDs[134+(i%66)]
		}
		name := fmt.Sprintf("mc-vmail-bare-%05d", i)
		emailFake := fmt.Sprintf("fake-%05d@example.com", i)
		m := &models.Mock{
			Kind:  kind,
			Name:  name,
			Noise: []string{fmt.Sprintf("^fake-%05d@example\\.com$", i)},
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				Metadata: map[string]string{
					"customer":        custID,
					"email":           emailFake,
					"keployPIIFields": "email: email, memcached.mail: email",
					"keployPIINoise":  "1",
					"keployRedaction": "v1",
				},
				ReqBodyNoise: map[string][]string{"email": {"^.*$"}},
			},
		}
		mocks[i] = m
		byName[name] = m
	}
	baseDB := newRAMOnlyEmptyRangerStore(41900, true, time.Time{})
	baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
	db := &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2}
	idx, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, ShapeBucketConfig{
		Kind: kind, IsWrite: true, Shape: "mc-vmail-bare-30k",
		Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
			for _, m := range mocks {
				if !visit(m) {
					break
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) ShapeBucketExtracted {
			return ShapeBucketExtracted{
				Flags: ShapeBucketRecOutside,
				Slots: []ShapeBucketSlot{
					{FieldName: "customer", Value: m.Spec.Metadata["customer"], Class: ShapeBucketSlotUUID},
					{FieldName: "email", Value: m.Spec.Metadata["email"], Class: ShapeBucketSlotUnsafe},
				},
			}
		},
	})
	if err != nil || !idx.Complete {
		t.Fatalf("build 30k bare index err=%v complete=%v", err, idx != nil && idx.Complete)
	}
	extract := func(m *models.Mock) []ClearIDEntry {
		return []ClearIDEntry{
			{Field: "customer", Value: m.Spec.Metadata["customer"]},
			{Field: "email", Value: m.Spec.Metadata["email"]},
		}
	}
	shapeKeyFn := func(*models.Mock) string { return "mc:vmail-bare-30k" }
	custUUIDs := custIDs
	strangerUUIDs := strangerIDs

	qOpts := ShapeBucketQueryOpts{
		HasCurPause:      true,
		CurPause:         1,
		PresentPauseOnly: true,
	}

	// 1st call: never-recorded customer with BareReceiptWrite=true MUST stop on look 1.
	strangerSlots := []ShapeBucketSlot{
		{FieldName: "customer", Value: strangerUUIDs[68], Class: ShapeBucketSlotUUID},
		{FieldName: "email", Value: "live-001@example.com", Class: ShapeBucketSlotUnsafe},
	}
	strangerLive := []ClearIDEntry{
		{Field: "customer", Value: strangerUUIDs[68]},
		{Field: "email", Value: "live-001@example.com"},
	}
	qStr := idx.Query(strangerSlots, qOpts)
	if qStr.UseSlowPath || qStr.NeverRecorded {
		t.Fatalf("expected usable bucket hit for 30k masked shape, got status=%d slow=%v never=%v", qStr.Status, qStr.UseSlowPath, qStr.NeverRecorded)
	}
	var firstLooks atomic.Int64
	res1, err := idx.ClaimNextOrderedDetailed(
		context.Background(), qStr.BucketSig, strangerSlots, qOpts,
		ShapeBucketClaimOpts{MaxLooks: maxLooks}, nil,
		func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
			firstLooks.Add(1)
			m := byName[name]
			if m == nil {
				return ShapeBucketClaimSkipCaller, nil
			}
			allowed, shapeWide := MayServeWithReason(MayServeConfig{
				DB:               db,
				Kind:             kind,
				ShapeMocks:       mocks,
				ShapeKey:         shapeKeyFn,
				Extract:          extract,
				BareReceiptWrite: true,
			}, m, strangerLive)
			if !allowed {
				if shapeWide {
					return ShapeBucketClaimRefusedByGate, nil
				}
				return ShapeBucketClaimSkipCaller, nil
			}
			return ShapeBucketClaimWon, nil
		},
	)
	if err != nil {
		t.Fatalf("1st refused call error: %v", err)
	}
	if res1.Won || res1.Outcome != ShapeBucketClaimOutcomeRefused || firstLooks.Load() != 1 {
		t.Fatalf("BareReceiptWrite=true 1st refused call: won=%v outcome=%d looks=%d; want won=false outcome=Refused(%d) looks=1",
			res1.Won, res1.Outcome, firstLooks.Load(), ShapeBucketClaimOutcomeRefused)
	}
	t.Logf("BareReceiptWrite=true 1st refused call: looks=%d outcome=%d", firstLooks.Load(), res1.Outcome)

	// 200 concurrent callers (67 recorded + 133 strangers) with BareReceiptWrite=true.
	var (
		wonCount      atomic.Int64
		refusedCount  atomic.Int64
		windowEndCnt  atomic.Int64
		totalLookups  atomic.Int64
		unexpectedErr atomic.Int64
		wg            sync.WaitGroup
	)
	start := make(chan struct{})
	for c := 0; c < numCallers; c++ {
		wg.Add(1)
		go func(callerID int) {
			defer wg.Done()
			<-start
			isRecorded := callerID < 67
			var cust string
			if isRecorded {
				cust = custUUIDs[callerID]
			} else {
				cust = strangerUUIDs[callerID]
			}
			live := []ClearIDEntry{
				{Field: "customer", Value: cust},
				{Field: "email", Value: fmt.Sprintf("live-%03d@example.com", callerID)},
			}
			slots := []ShapeBucketSlot{
				{FieldName: "customer", Value: cust, Class: ShapeBucketSlotUUID},
				{FieldName: "email", Value: fmt.Sprintf("live-%03d@example.com", callerID), Class: ShapeBucketSlotUnsafe},
			}
			q := idx.Query(slots, qOpts)
			res, callErr := idx.ClaimNextOrderedDetailed(
				context.Background(), q.BucketSig, slots, qOpts,
				ShapeBucketClaimOpts{MaxLooks: maxLooks}, nil,
				func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
					totalLookups.Add(1)
					m := byName[name]
					if m == nil {
						return ShapeBucketClaimSkipCaller, nil
					}
					allowed, shapeWide := MayServeWithReason(MayServeConfig{
						DB:               db,
						Kind:             kind,
						ShapeMocks:       mocks,
						ShapeKey:         shapeKeyFn,
						Extract:          extract,
						BareReceiptWrite: true,
					}, m, live)
					if !allowed {
						if shapeWide {
							return ShapeBucketClaimRefusedByGate, nil
						}
						return ShapeBucketClaimSkipCaller, nil
					}
					return ShapeBucketClaimWon, nil
				},
			)
			if callErr != nil {
				unexpectedErr.Add(1)
				return
			}
			switch {
			case res.Won:
				wonCount.Add(1)
			case res.Outcome == ShapeBucketClaimOutcomeRefused:
				refusedCount.Add(1)
			case res.Outcome == ShapeBucketClaimOutcomeWindowEnded:
				windowEndCnt.Add(1)
			default:
				unexpectedErr.Add(1)
			}
		}(c)
	}
	close(start)
	wg.Wait()

	if unexpectedErr.Load() != 0 {
		t.Fatalf("BareReceiptWrite=true 200c unexpected errors: %d", unexpectedErr.Load())
	}
	if wonCount.Load() != 67 || refusedCount.Load() != 133 || windowEndCnt.Load() != 0 {
		t.Fatalf("BareReceiptWrite=true 200c outcomes: won=%d refused=%d windowEnded=%d; want 67/133/0",
			wonCount.Load(), refusedCount.Load(), windowEndCnt.Load())
	}
	if totalLookups.Load() != numCallers {
		t.Fatalf("BareReceiptWrite=true 200c totalLookups=%d; want exactly %d (1.00/call)", totalLookups.Load(), numCallers)
	}
	t.Logf("BareReceiptWrite=true 200 concurrent callers: won=%d refused=%d windowEnded=%d totalLooks=%d",
		wonCount.Load(), refusedCount.Load(), windowEndCnt.Load(), totalLookups.Load())
}

// TestClaimRefusedByGate_BareReceiptWriteDirectionAndMixedShape proves both
// directions of the BareReceiptWrite shapeWide rule:
//   - BareReceiptWrite=true refusal holds with the easing, so it also holds
//     without it and stays shapeWide=true (pause and open test).
//   - BareReceiptWrite=false refusal drops shapeWide=false ONLY when a bare
//     sibling could use an easing (appMadePerStart or !barePauseShouldRefuse),
//     and stays shapeWide=true when neither easing applies (e.g. WHO field).
func TestClaimRefusedByGate_BareReceiptWriteDirectionAndMixedShape(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	kind := models.Kind("Memcached")
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
		{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
	})

	t.Run("flag_set_pause_vmail_stays_shape_wide", func(t *testing.T) {
		m1 := &models.Mock{Kind: kind, Name: "bw-p1", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2 * time.Minute), Metadata: map[string]string{"customer": "cust-a"}}}
		m2 := &models.Mock{Kind: kind, Name: "bw-p2", Spec: models.MockSpec{ReqTimestampMock: t0.Add(7 * time.Minute), Metadata: map[string]string{"customer": "cust-a"}}}
		m3 := &models.Mock{Kind: kind, Name: "bw-p3", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2*time.Minute + time.Second), Metadata: map[string]string{"customer": "cust-b"}}}
		mocks := []*models.Mock{m1, m2, m3}
		baseDB := newRAMOnlyEmptyRangerStore(41001, true, time.Time{})
		baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
		db := &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2}
		allowed, wide := MayServeWithReason(MayServeConfig{
			DB:         db,
			Kind:       kind,
			ShapeMocks: mocks,
			ShapeKey:   func(*models.Mock) string { return "shape:bw-pause" },
			Extract: func(m *models.Mock) []ClearIDEntry {
				return []ClearIDEntry{{Field: "customer", Value: m.Spec.Metadata["customer"]}}
			},
			BareReceiptWrite: true,
		}, m1, []ClearIDEntry{{Field: "customer", Value: "cust-stranger"}})
		if allowed || !wide {
			t.Fatalf("flag_set_pause_vmail: got (allowed=%v, shapeWide=%v); want (false, true)", allowed, wide)
		}
	})

	t.Run("flag_set_open_test_stays_shape_wide", func(t *testing.T) {
		p1 := &models.Mock{Kind: kind, Name: "bw-op-early", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2 * time.Minute), Metadata: map[string]string{"customer": "cust-a"}}}
		o1 := &models.Mock{Kind: kind, Name: "bw-op-1", Spec: models.MockSpec{ReqTimestampMock: t0.Add(5*time.Minute + 1*time.Second), Metadata: map[string]string{"customer": "cust-a"}}}
		o2 := &models.Mock{Kind: kind, Name: "bw-op-2", Spec: models.MockSpec{ReqTimestampMock: t0.Add(5*time.Minute + 2*time.Second), Metadata: map[string]string{"customer": "cust-a"}}}
		o3 := &models.Mock{Kind: kind, Name: "bw-op-3", Spec: models.MockSpec{ReqTimestampMock: t0.Add(5*time.Minute + 3*time.Second), Metadata: map[string]string{"customer": "cust-b"}}}
		mocks := []*models.Mock{p1, o1, o2, o3}
		baseOpen := newMayServeTestStore(41002, mocks, []*models.Mock{o1, o2, o3}, t0.Add(5*time.Minute), t0.Add(6*time.Minute), nil)
		baseOpen.mapped = map[string]bool{}
		db := &openTestWithSchedStore{mayServeTestStore: baseOpen, sched: sched}
		allowed, wide := MayServeWithReason(MayServeConfig{
			DB:         db,
			Kind:       kind,
			ShapeMocks: mocks,
			ShapeKey:   func(*models.Mock) string { return "shape:bw-open" },
			Extract: func(m *models.Mock) []ClearIDEntry {
				return []ClearIDEntry{{Field: "customer", Value: m.Spec.Metadata["customer"]}}
			},
			BareReceiptWrite: true,
		}, o1, []ClearIDEntry{{Field: "customer", Value: "cust-stranger"}})
		if allowed || !wide {
			t.Fatalf("flag_set_open_test: got (allowed=%v, shapeWide=%v); want (false, true)", allowed, wide)
		}
	})

	t.Run("flag_unset_mixed_shape_two-pod-heartbeat_does_not_hide_bare_sibling", func(t *testing.T) {
		u1 := makeGateTestUUID(8101)
		u2 := makeGateTestUUID(8102)
		uLive := makeGateTestUUID(8103)
		// Two UUIDs each repeated twice -> RepeatValueAppMadePerStart (two-pod-heartbeat).
		// Candidate 1 is data-bearing (BareReceiptWrite=false), candidate 2 is bare-receipt (true).
		m1 := &models.Mock{Kind: kind, Name: "hb-data-1", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2 * time.Minute), Metadata: map[string]string{"worker_id": u1, "bare": "0"}}}
		m2 := &models.Mock{Kind: kind, Name: "hb-bare-2", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2*time.Minute + time.Second), Metadata: map[string]string{"worker_id": u2, "bare": "1"}}}
		m3 := &models.Mock{Kind: kind, Name: "hb-p2-1", Spec: models.MockSpec{ReqTimestampMock: t0.Add(7 * time.Minute), Metadata: map[string]string{"worker_id": u1, "bare": "0"}}}
		m4 := &models.Mock{Kind: kind, Name: "hb-p2-2", Spec: models.MockSpec{ReqTimestampMock: t0.Add(7*time.Minute + time.Second), Metadata: map[string]string{"worker_id": u2, "bare": "1"}}}
		mocks := []*models.Mock{m1, m2, m3, m4}
		byName := map[string]*models.Mock{m1.Name: m1, m2.Name: m2, m3.Name: m3, m4.Name: m4}
		baseDB := newRAMOnlyEmptyRangerStore(41003, true, time.Time{})
		baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
		db := &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2}
		extract := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{{Field: "worker_id", Value: m.Spec.Metadata["worker_id"]}}
		}
		live := []ClearIDEntry{{Field: "worker_id", Value: uLive}}
		allowed1, wide1 := MayServeWithReason(MayServeConfig{
			DB: db, Kind: kind, ShapeMocks: mocks,
			ShapeKey: func(*models.Mock) string { return "shape:bw-hb-mixed" },
			Extract:  extract, BareReceiptWrite: false,
		}, m1, live)
		if allowed1 || wide1 {
			t.Fatalf("data-bearing m1 on two-pod-heartbeat mixed shape: got (allowed=%v, shapeWide=%v); want (false, false)", allowed1, wide1)
		}
		allowed2, _ := MayServeWithReason(MayServeConfig{
			DB: db, Kind: kind, ShapeMocks: mocks,
			ShapeKey: func(*models.Mock) string { return "shape:bw-hb-mixed" },
			Extract:  extract, BareReceiptWrite: true,
		}, m2, live)
		if !allowed2 {
			t.Fatalf("bare-receipt m2 on two-pod-heartbeat mixed shape: got allowed=false; want true")
		}
		// Through ClaimNextOrderedDetailed, m1 must NOT stop the bucket before m2 wins.
		ix, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, ShapeBucketConfig{
			Kind: kind, IsWrite: true, Shape: "bw-hb-mixed",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						break
					}
				}
				return nil
			},
			Extract: func(*models.Mock) ShapeBucketExtracted { return ShapeBucketExtracted{Flags: ShapeBucketRecOutside} },
		})
		if err != nil || !ix.Complete {
			t.Fatalf("build index err=%v", err)
		}
		qOpts := ShapeBucketQueryOpts{HasCurPause: true, CurPause: 1, PresentPauseOnly: true}
		q := ix.Query(nil, qOpts)
		res, err := ix.ClaimNextOrderedDetailed(context.Background(), q.BucketSig, nil, qOpts, ShapeBucketClaimOpts{MaxLooks: 64}, nil,
			func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				cand := byName[name]
				ok, wide := MayServeWithReason(MayServeConfig{
					DB: db, Kind: kind, ShapeMocks: mocks,
					ShapeKey:         func(*models.Mock) string { return "shape:bw-hb-mixed" },
					Extract:          extract,
					BareReceiptWrite: cand.Spec.Metadata["bare"] == "1",
				}, cand, live)
				if !ok {
					if wide {
						return ShapeBucketClaimRefusedByGate, nil
					}
					return ShapeBucketClaimSkipCaller, nil
				}
				return ShapeBucketClaimWon, nil
			},
		)
		if err != nil || !res.Won || ix.RecName(res.RecIdx) != m2.Name {
			t.Fatalf("ClaimNextOrderedDetailed on two-pod-heartbeat mixed shape: err=%v won=%v rec=%q; want %q", err, res.Won, ix.RecName(res.RecIdx), m2.Name)
		}
	})

	t.Run("flag_unset_mixed_shape_job_across_test_does_not_hide_bare_sibling", func(t *testing.T) {
		// Non-WHO job_ref spans 2 pauses with distinct clear rest ("created" vs "finished"):
		// pauseShouldRefuse=true (data-bearing refused), barePauseShouldRefuse=false (bare-receipt allowed).
		m1 := &models.Mock{Kind: kind, Name: "job-data-1", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2 * time.Minute), Metadata: map[string]string{"job_ref": "job-4711", "state": "created", "bare": "0"}}}
		m2 := &models.Mock{Kind: kind, Name: "job-bare-2", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2*time.Minute + time.Second), Metadata: map[string]string{"job_ref": "job-4712", "state": "queued", "bare": "1"}}}
		m3 := &models.Mock{Kind: kind, Name: "job-p2-1", Spec: models.MockSpec{ReqTimestampMock: t0.Add(7 * time.Minute), Metadata: map[string]string{"job_ref": "job-4711", "state": "finished", "bare": "0"}}}
		mocks := []*models.Mock{m1, m2, m3}
		byName := map[string]*models.Mock{m1.Name: m1, m2.Name: m2, m3.Name: m3}
		baseDB := newRAMOnlyEmptyRangerStore(41004, true, time.Time{})
		baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
		db := &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2}
		extract := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{
				{Field: "job_ref", Value: m.Spec.Metadata["job_ref"]},
				{Field: "state", Value: m.Spec.Metadata["state"]},
			}
		}
		live := []ClearIDEntry{{Field: "job_ref", Value: "job-9999"}, {Field: "state", Value: "queued"}}
		allowed1, wide1 := MayServeWithReason(MayServeConfig{
			DB: db, Kind: kind, ShapeMocks: mocks,
			ShapeKey: func(*models.Mock) string { return "shape:bw-job-mixed" },
			Extract:  extract, BareReceiptWrite: false,
		}, m1, live)
		if allowed1 || wide1 {
			t.Fatalf("data-bearing m1 on job-across-test mixed shape: got (allowed=%v, shapeWide=%v); want (false, false)", allowed1, wide1)
		}
		allowed2, _ := MayServeWithReason(MayServeConfig{
			DB: db, Kind: kind, ShapeMocks: mocks,
			ShapeKey: func(*models.Mock) string { return "shape:bw-job-mixed" },
			Extract:  extract, BareReceiptWrite: true,
		}, m2, live)
		if !allowed2 {
			t.Fatalf("bare-receipt m2 on job-across-test mixed shape: got allowed=false; want true")
		}
		ix, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, ShapeBucketConfig{
			Kind: kind, IsWrite: true, Shape: "bw-job-mixed",
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						break
					}
				}
				return nil
			},
			Extract: func(*models.Mock) ShapeBucketExtracted { return ShapeBucketExtracted{Flags: ShapeBucketRecOutside} },
		})
		if err != nil || !ix.Complete {
			t.Fatalf("build index err=%v", err)
		}
		qOpts := ShapeBucketQueryOpts{HasCurPause: true, CurPause: 1, PresentPauseOnly: true}
		q := ix.Query(nil, qOpts)
		res, err := ix.ClaimNextOrderedDetailed(context.Background(), q.BucketSig, nil, qOpts, ShapeBucketClaimOpts{MaxLooks: 64}, nil,
			func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
				cand := byName[name]
				ok, wide := MayServeWithReason(MayServeConfig{
					DB: db, Kind: kind, ShapeMocks: mocks,
					ShapeKey:         func(*models.Mock) string { return "shape:bw-job-mixed" },
					Extract:          extract,
					BareReceiptWrite: cand.Spec.Metadata["bare"] == "1",
				}, cand, live)
				if !ok {
					if wide {
						return ShapeBucketClaimRefusedByGate, nil
					}
					return ShapeBucketClaimSkipCaller, nil
				}
				return ShapeBucketClaimWon, nil
			},
		)
		if err != nil || !res.Won || ix.RecName(res.RecIdx) != m2.Name {
			t.Fatalf("ClaimNextOrderedDetailed on job-across-test mixed shape: err=%v won=%v rec=%q; want %q", err, res.Won, ix.RecName(res.RecIdx), m2.Name)
		}
	})

	t.Run("flag_unset_vmail_who_field_no_easing_stays_shape_wide", func(t *testing.T) {
		m1 := &models.Mock{Kind: kind, Name: "bw-who-1", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2 * time.Minute), Metadata: map[string]string{"customer": "cust-a"}}}
		m2 := &models.Mock{Kind: kind, Name: "bw-who-2", Spec: models.MockSpec{ReqTimestampMock: t0.Add(7 * time.Minute), Metadata: map[string]string{"customer": "cust-a"}}}
		m3 := &models.Mock{Kind: kind, Name: "bw-who-3", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2*time.Minute + time.Second), Metadata: map[string]string{"customer": "cust-b"}}}
		mocks := []*models.Mock{m1, m2, m3}
		baseDB := newRAMOnlyEmptyRangerStore(41005, true, time.Time{})
		baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
		db := &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2}
		allowed, wide := MayServeWithReason(MayServeConfig{
			DB:         db,
			Kind:       kind,
			ShapeMocks: mocks,
			ShapeKey:   func(*models.Mock) string { return "shape:bw-who-false" },
			Extract: func(m *models.Mock) []ClearIDEntry {
				return []ClearIDEntry{{Field: "customer", Value: m.Spec.Metadata["customer"]}}
			},
			BareReceiptWrite: false,
		}, m1, []ClearIDEntry{{Field: "customer", Value: "cust-stranger"}})
		if allowed || !wide {
			t.Fatalf("flag_unset_vmail_who: got (allowed=%v, shapeWide=%v); want (false, true)", allowed, wide)
		}
	})
}
