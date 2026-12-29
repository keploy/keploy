package integrations

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

type fakeDeliveredStore struct {
	MockMemDb
	fakes       *mocknoise.DeliveredFakes
	outside     bool
	mapped      map[string]bool
	outsideMock map[string]bool
	ownMock     map[string]bool
	usedMock    map[string]bool
}

func (f *fakeDeliveredStore) DeliveredPIIMaskedFakes() *mocknoise.DeliveredFakes { return f.fakes }
func (f *fakeDeliveredStore) IsOutsideTest() bool                                { return f.outside }
func (f *fakeDeliveredStore) MappedToOtherTest(name string) bool                 { return f.mapped[name] }
func (f *fakeDeliveredStore) IsOutsideEveryTestRecording(m *models.Mock) bool {
	return m != nil && f.outsideMock[m.Name]
}
func (f *fakeDeliveredStore) OwnedByOpenTest(m *models.Mock) bool {
	if m == nil || f.outside {
		return false
	}
	if f.ownMock != nil {
		return f.ownMock[m.Name]
	}
	return !f.outsideMock[m.Name] && !f.mapped[m.Name]
}
func (f *fakeDeliveredStore) IsOutsidePoolUsed(name string) bool { return f.usedMock[name] }

func TestSelectOwnMaskedShapeFallback_RulesAndClearIDGuard(t *testing.T) {
	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("Fake.Alice@Example.com")

	mOwn1 := &models.Mock{Name: "own-1", Spec: models.MockSpec{Metadata: map[string]string{
		"cid":      "cust-1001",
		"order_id": "11111111-1111-4111-8111-111111111111",
		"last4":    "1234",
	}}}
	mOwn2 := &models.Mock{Name: "own-2", Spec: models.MockSpec{Metadata: map[string]string{
		"cid":      "cust-1001",
		"order_id": "22222222-2222-4222-8222-222222222222",
		"last4":    "5678",
	}}}
	mOther := &models.Mock{Name: "other-2", Spec: models.MockSpec{Metadata: map[string]string{
		"cid":      "cust-1002",
		"order_id": "33333333-3333-4333-8333-333333333333",
		"last4":    "9999",
	}}}
	all := []*models.Mock{mOwn1, mOwn2, mOther}
	extract := func(m *models.Mock) map[string]string {
		return map[string]string{
			"customer_id": m.Spec.Metadata["cid"],
			"order_id":    m.Spec.Metadata["order_id"],
			"phone_last4": m.Spec.Metadata["last4"],
		}
	}

	db := &fakeDeliveredStore{fakes: df, mapped: map[string]bool{"other-2": true}}

	// 1. Cut/derived value with matching clear-text ID serves own unused in order.
	got, ok := SelectOwnMaskedShapeFallback(db, map[string]string{
		"customer_id": "cust-1001",
		"phone_last4": "8841",
	}, []*models.Mock{mOwn1, mOwn2}, all, extract)
	if !ok || got != mOwn1 {
		t.Fatalf("first call = (%v, %v), want own-1", got, ok)
	}
	// 1b. New app-made UUID in order_id beside derived phone_last4 MUST BE SERVED
	// (no field-name list refusal).
	gotUUID, okUUID := SelectOwnMaskedShapeFallback(db, map[string]string{
		"order_id":    "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		"phone_last4": "8841",
	}, []*models.Mock{mOwn1, mOwn2}, all, extract)
	if !okUUID || gotUUID != mOwn1 {
		t.Fatalf("new app-made order_id UUID beside cut phone_last4 must serve own-1, got (%v, %v)", gotUUID, okUUID)
	}
	// 2. Recorded clear-text ID of another row (cust-1002) MUST REFUSE.
	if got2, ok2 := SelectOwnMaskedShapeFallback(db, map[string]string{
		"customer_id": "cust-1002",
		"phone_last4": "8841",
	}, []*models.Mock{mOwn1, mOwn2}, all, extract); ok2 || got2 != nil {
		t.Fatalf("recorded foreign clear-text ID must refuse, got (%v, %v)", got2, ok2)
	}
	// 2b. Recorded foreign UUID of another row MUST REFUSE.
	if gotForeignUUID, okForeignUUID := SelectOwnMaskedShapeFallback(db, map[string]string{
		"order_id":    "33333333-3333-4333-8333-333333333333",
		"phone_last4": "8841",
	}, []*models.Mock{mOwn1, mOwn2}, all, extract); okForeignUUID || gotForeignUUID != nil {
		t.Fatalf("recorded foreign order_id UUID must refuse, got (%v, %v)", gotForeignUUID, okForeignUUID)
	}
	// 2c. Never-recorded value inside an open test may consume at most own unused
	// recordings once; outside a test MUST REFUSE.
	dbOut := &fakeDeliveredStore{fakes: df, outside: true}
	if gotOutNever, okOutNever := SelectOwnMaskedShapeFallback(dbOut, map[string]string{
		"customer_id": "cust-never-9999",
	}, []*models.Mock{mOwn1}, all, extract); okOutNever || gotOutNever != nil {
		t.Fatalf("never-recorded clear-text ID outside test must refuse, got (%v, %v)", gotOutNever, okOutNever)
	}
	// 3. Outside an open test MUST REFUSE even with matching ID.
	if got3, ok3 := SelectOwnMaskedShapeFallback(dbOut, map[string]string{"customer_id": "cust-1001"}, []*models.Mock{mOwn1}, all, extract); ok3 || got3 != nil {
		t.Fatalf("outside test must refuse, got (%v, %v)", got3, ok3)
	}
	// 4. Without delivered fakes MUST REFUSE.
	dbEmpty := &fakeDeliveredStore{fakes: mocknoise.NewDeliveredFakes()}
	if got4, ok4 := SelectOwnMaskedShapeFallback(dbEmpty, map[string]string{"customer_id": "cust-1001"}, []*models.Mock{mOwn1}, all, extract); ok4 || got4 != nil {
		t.Fatalf("without delivered fakes must refuse, got (%v, %v)", got4, ok4)
	}
	// 5. Start-up / session / outside recording MUST NEVER be selected even if
	// present in the candidate slice alongside or instead of own recordings.
	mStartup := &models.Mock{
		Name:         "startup-rec-1",
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
		Spec:         models.MockSpec{Metadata: map[string]string{"cid": "cust-1001", "last4": "1234"}},
	}
	dbStartup := &fakeDeliveredStore{
		fakes:       df,
		outsideMock: map[string]bool{"startup-rec-1": true},
		ownMock:     map[string]bool{"own-1": true},
		usedMock:    map[string]bool{"own-1": true},
	}
	if gotS, okS := SelectOwnMaskedShapeFallback(dbStartup, map[string]string{"phone_last4": "8841"}, []*models.Mock{mStartup, mOwn1}, []*models.Mock{mStartup, mOwn1}, extract); okS || gotS != nil {
		t.Fatalf("start-up and already-used recordings must never be selected, got (%v, %v)", gotS, okS)
	}
}

// TestSelectOwnMaskedShapeFallback_SixRowContractTable verifies all six contract
// rows of the shared masked-answer fallback:
//  1. A field the app leaves out (SQL: NULL / omitted JSON field), once and twice.
//  2. The same masked write twice: both confirmed, each with its own recording.
//  3. Two writes with a new UUID each: 1st call = 1st recording, 2nd = 2nd (in recorded order).
//  4. One write too many: refused.
//  5. Small sets (3..9 recordings) AND large sets (>256 recordings): identical verdicts.
//  6. Start-up row beside 3,000 masked recordings, 200 concurrent callers: start-up row never served.
func TestSelectOwnMaskedShapeFallback_SixRowContractTable(t *testing.T) {
	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("+1-555-019-8841")

	extract := func(m *models.Mock) []ClearIDEntry {
		if m == nil {
			return nil
		}
		out := make([]ClearIDEntry, 0, len(m.Spec.Metadata))
		for k, v := range m.Spec.Metadata {
			if k != "" && v != "" {
				out = append(out, ClearIDEntry{Field: k, Value: v})
			}
		}
		return out
	}

	buildLookup := func(all []*models.Mock) func(field, val string) bool {
		set := make(map[ClearIDEntry]struct{}, len(all)*3)
		for _, m := range all {
			for _, e := range extract(m) {
				set[e] = struct{}{}
			}
		}
		return func(field, val string) bool {
			_, ok := set[ClearIDEntry{Field: field, Value: val}]
			return ok
		}
	}

	t.Run("1_missing_field_once_and_twice", func(t *testing.T) {
		m1 := &models.Mock{Name: "own-miss-1", Spec: models.MockSpec{Metadata: map[string]string{
			"cluster_id": "c-1", "verified": "true", "capture_mode": "ebpf", "daemonset_enabled": "true",
		}}}
		m2 := &models.Mock{Name: "own-miss-2", Spec: models.MockSpec{Metadata: map[string]string{
			"cluster_id": "c-1", "verified": "true", "capture_mode": "ebpf", "daemonset_enabled": "true",
		}}}
		all := []*models.Mock{m1, m2}
		db := &fakeDeliveredStore{fakes: df, ownMock: map[string]bool{"own-miss-1": true, "own-miss-2": true}, usedMock: map[string]bool{}}
		lookup := buildLookup(all)
		// Live call leaves out verified (SQL NULL), capture_mode, daemonset_enabled.
		liveOmitted := []ClearIDEntry{{Field: "cluster_id", Value: "c-1"}}

		got1, ok1 := SelectOwnMaskedShapeFallbackWithLookup(db, liveOmitted, all, lookup, extract)
		if !ok1 || got1 != m1 {
			t.Fatalf("call 1 = (%v, %v), want own-miss-1", got1, ok1)
		}
		db.usedMock[got1.Name] = true
		got2, ok2 := SelectOwnMaskedShapeFallbackWithLookup(db, liveOmitted, all, lookup, extract)
		if !ok2 || got2 != m2 {
			t.Fatalf("call 2 = (%v, %v), want own-miss-2", got2, ok2)
		}
		db.usedMock[got2.Name] = true
		if got3, ok3 := SelectOwnMaskedShapeFallbackWithLookup(db, liveOmitted, all, lookup, extract); ok3 || got3 != nil {
			t.Fatalf("call 3 after exhaustion must refuse, got (%v, %v)", got3, ok3)
		}
	})

	t.Run("2_same_masked_write_twice_each_own_recording", func(t *testing.T) {
		m1 := &models.Mock{Name: "sms-1", Spec: models.MockSpec{Metadata: map[string]string{"user_id": "u-1", "phone_last4": "1234"}}}
		m2 := &models.Mock{Name: "sms-2", Spec: models.MockSpec{Metadata: map[string]string{"user_id": "u-1", "phone_last4": "1234"}}}
		all := []*models.Mock{m1, m2}
		db := &fakeDeliveredStore{fakes: df, ownMock: map[string]bool{"sms-1": true, "sms-2": true}, usedMock: map[string]bool{}}
		lookup := buildLookup(all)
		live := []ClearIDEntry{{Field: "user_id", Value: "u-1"}, {Field: "phone_last4", Value: "8841"}}

		got1, ok1 := SelectOwnMaskedShapeFallbackWithLookup(db, live, all, lookup, extract)
		if !ok1 || got1 != m1 {
			t.Fatalf("call 1 = (%v, %v), want sms-1", got1, ok1)
		}
		db.usedMock[got1.Name] = true
		got2, ok2 := SelectOwnMaskedShapeFallbackWithLookup(db, live, all, lookup, extract)
		if !ok2 || got2 != m2 {
			t.Fatalf("call 2 = (%v, %v), want sms-2", got2, ok2)
		}
	})

	t.Run("3_and_4_two_writes_new_uuid_in_recorded_order_then_one_too_many_refused", func(t *testing.T) {
		m1 := &models.Mock{Name: "ord-1", Spec: models.MockSpec{Metadata: map[string]string{"order_id": "11111111-1111-4111-8111-111111111111", "phone_last4": "1234"}}}
		m2 := &models.Mock{Name: "ord-2", Spec: models.MockSpec{Metadata: map[string]string{"order_id": "22222222-2222-4222-8222-222222222222", "phone_last4": "5678"}}}
		all := []*models.Mock{m1, m2}
		db := &fakeDeliveredStore{fakes: df, ownMock: map[string]bool{"ord-1": true, "ord-2": true}, usedMock: map[string]bool{}}
		lookup := buildLookup(all)

		got1, ok1 := SelectOwnMaskedShapeFallbackWithLookup(db, []ClearIDEntry{
			{Field: "order_id", Value: "aaaaaaaa-bbbb-4ccc-8ddd-111111111111"},
			{Field: "phone_last4", Value: "8841"},
		}, all, lookup, extract)
		if !ok1 || got1 != m1 {
			t.Fatalf("call 1 must return 1st recording ord-1 in recorded order, got (%v, %v)", got1, ok1)
		}
		db.usedMock[got1.Name] = true

		got2, ok2 := SelectOwnMaskedShapeFallbackWithLookup(db, []ClearIDEntry{
			{Field: "order_id", Value: "bbbbbbbb-cccc-4ddd-8eee-222222222222"},
			{Field: "phone_last4", Value: "8841"},
		}, all, lookup, extract)
		if !ok2 || got2 != m2 {
			t.Fatalf("call 2 must return 2nd recording ord-2 in recorded order, got (%v, %v)", got2, ok2)
		}
		db.usedMock[got2.Name] = true

		if got3, ok3 := SelectOwnMaskedShapeFallbackWithLookup(db, []ClearIDEntry{
			{Field: "order_id", Value: "cccccccc-dddd-4eee-8fff-333333333333"},
			{Field: "phone_last4", Value: "8841"},
		}, all, lookup, extract); ok3 || got3 != nil {
			t.Fatalf("one write too many must refuse, got (%v, %v)", got3, ok3)
		}
	})

	t.Run("5_small_set_and_over_256_same_verdict", func(t *testing.T) {
		runSet := func(otherCount int) (first, second string, thirdOK, foreignOK bool) {
			m1 := &models.Mock{Name: "own-1", Spec: models.MockSpec{Metadata: map[string]string{"order_id": "11111111-1111-4111-8111-111111111111", "customer_id": "cust-own", "phone_last4": "1234"}}}
			m2 := &models.Mock{Name: "own-2", Spec: models.MockSpec{Metadata: map[string]string{"order_id": "22222222-2222-4222-8222-222222222222", "customer_id": "cust-own", "phone_last4": "5678"}}}
			all := make([]*models.Mock, 0, 2+otherCount)
			all = append(all, m1, m2)
			mapped := make(map[string]bool, otherCount)
			for i := 0; i < otherCount; i++ {
				name := fmt.Sprintf("other-%04d", i)
				mapped[name] = true
				all = append(all, &models.Mock{Name: name, Spec: models.MockSpec{Metadata: map[string]string{
					"order_id":    fmt.Sprintf("99999999-9999-4999-8999-%012d", i),
					"customer_id": fmt.Sprintf("cust-other-%04d", i),
					"phone_last4": fmt.Sprintf("%04d", i%10000),
				}}})
			}
			db := &fakeDeliveredStore{
				fakes:    df,
				ownMock:  map[string]bool{"own-1": true, "own-2": true},
				mapped:   mapped,
				usedMock: map[string]bool{},
			}
			lookup := buildLookup(all)
			ownPool := []*models.Mock{m1, m2}

			if _, okF := SelectOwnMaskedShapeFallbackWithLookup(db, []ClearIDEntry{
				{Field: "customer_id", Value: "cust-other-0000"},
				{Field: "phone_last4", Value: "8841"},
			}, ownPool, lookup, extract); okF {
				foreignOK = true
			}
			if g1, ok1 := SelectOwnMaskedShapeFallbackWithLookup(db, []ClearIDEntry{
				{Field: "order_id", Value: "aaaaaaaa-0000-4000-8000-000000000001"},
				{Field: "phone_last4", Value: "8841"},
			}, ownPool, lookup, extract); ok1 && g1 != nil {
				first = g1.Name
				db.usedMock[g1.Name] = true
			}
			if g2, ok2 := SelectOwnMaskedShapeFallbackWithLookup(db, []ClearIDEntry{
				{Field: "order_id", Value: "aaaaaaaa-0000-4000-8000-000000000002"},
				{Field: "phone_last4", Value: "8841"},
			}, ownPool, lookup, extract); ok2 && g2 != nil {
				second = g2.Name
				db.usedMock[g2.Name] = true
			}
			_, thirdOK = SelectOwnMaskedShapeFallbackWithLookup(db, []ClearIDEntry{
				{Field: "order_id", Value: "aaaaaaaa-0000-4000-8000-000000000003"},
				{Field: "phone_last4", Value: "8841"},
			}, ownPool, lookup, extract)
			return
		}
		s1, s2, s3, sF := runSet(5)   // small set: 7 recordings total
		l1, l2, l3, lF := runSet(320) // large set: 322 recordings (> 256)
		if s1 != "own-1" || s2 != "own-2" || s3 || sF {
			t.Fatalf("small set (7 recs): got (%q,%q,%v,%v), want (own-1,own-2,false,false)", s1, s2, s3, sF)
		}
		if s1 != l1 || s2 != l2 || s3 != l3 || sF != lF {
			t.Fatalf("small vs >256 verdict mismatch: small=(%q,%q,%v,%v) large=(%q,%q,%v,%v)", s1, s2, s3, sF, l1, l2, l3, lF)
		}
	})

	t.Run("6_startup_row_beside_3000_masked_200_callers_never_served", func(t *testing.T) {
		mStartup := &models.Mock{
			Name:         "startup-own-1900001",
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
			Spec:         models.MockSpec{Metadata: map[string]string{"email": "startup.fake@example.com"}},
		}
		const ownCount = 5
		const totalMasked = 3000
		all := make([]*models.Mock, 0, 1+totalMasked)
		all = append(all, mStartup)
		ownMock := make(map[string]bool, ownCount)
		mapped := make(map[string]bool, totalMasked-ownCount)
		ownPool := make([]*models.Mock, 0, 1+ownCount)
		ownPool = append(ownPool, mStartup) // deliberately include start-up row first to prove rejection
		for i := 0; i < totalMasked; i++ {
			name := fmt.Sprintf("masked-%04d", i)
			m := &models.Mock{
				Name:         name,
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
				Spec:         models.MockSpec{Metadata: map[string]string{"email": fmt.Sprintf("fake.%04d@example.com", i)}},
			}
			all = append(all, m)
			if i < ownCount {
				ownMock[name] = true
				ownPool = append(ownPool, m)
			} else {
				mapped[name] = true
			}
		}
		lookup := buildLookup(all)

		var claimMu sync.Mutex
		used := make(map[string]bool, ownCount)
		db := &concurrentDeliveredStore{
			fakes:       df,
			outsideMock: map[string]bool{mStartup.Name: true},
			ownMock:     ownMock,
			mapped:      mapped,
			mu:          &claimMu,
			usedMock:    used,
		}

		var servedOwn atomic.Int32
		var servedStartup atomic.Int32
		var wg sync.WaitGroup
		for i := 0; i < 200; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				live := []ClearIDEntry{{Field: "email", Value: fmt.Sprintf("live.unrecorded.%04d@example.com", idx)}}
				picked, ok := SelectOwnMaskedShapeFallbackWithLookup(db, live, ownPool, lookup, extract)
				if !ok || picked == nil {
					return
				}
				if picked.Name == mStartup.Name {
					servedStartup.Add(1)
					return
				}
				claimMu.Lock()
				if !used[picked.Name] {
					used[picked.Name] = true
					servedOwn.Add(1)
				}
				claimMu.Unlock()
			}(i)
		}
		wg.Wait()

		if servedStartup.Load() != 0 {
			t.Fatalf("start-up row served %d times across 200 callers, want 0", servedStartup.Load())
		}
		if servedOwn.Load() != ownCount {
			t.Fatalf("own recordings served %d times across 200 callers, want %d", servedOwn.Load(), ownCount)
		}
	})
}

type concurrentDeliveredStore struct {
	MockMemDb
	fakes       *mocknoise.DeliveredFakes
	outsideMock map[string]bool
	ownMock     map[string]bool
	mapped      map[string]bool
	mu          *sync.Mutex
	usedMock    map[string]bool
}

func (c *concurrentDeliveredStore) DeliveredPIIMaskedFakes() *mocknoise.DeliveredFakes {
	return c.fakes
}
func (c *concurrentDeliveredStore) IsOutsideTest() bool                { return false }
func (c *concurrentDeliveredStore) MappedToOtherTest(name string) bool { return c.mapped[name] }
func (c *concurrentDeliveredStore) IsOutsideEveryTestRecording(m *models.Mock) bool {
	return m != nil && c.outsideMock[m.Name]
}
func (c *concurrentDeliveredStore) OwnedByOpenTest(m *models.Mock) bool {
	return m != nil && c.ownMock[m.Name]
}
func (c *concurrentDeliveredStore) IsOutsidePoolUsed(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.usedMock[name]
}

type caseDOwnedStore struct {
	MockMemDb
	fakes       *mocknoise.DeliveredFakes
	mu          *sync.Mutex
	owned       []*models.Mock
	ownMock     map[string]bool
	outsideMock map[string]bool
	mapped      map[string]bool
	usedMock    map[string]bool
}

func (s *caseDOwnedStore) DeliveredPIIMaskedFakes() *mocknoise.DeliveredFakes { return s.fakes }
func (s *caseDOwnedStore) IsOutsideTest() bool                                { return false }
func (s *caseDOwnedStore) MappedToOtherTest(name string) bool                 { return s.mapped[name] }
func (s *caseDOwnedStore) IsOutsideEveryTestRecording(m *models.Mock) bool {
	return m != nil && s.outsideMock[m.Name]
}
func (s *caseDOwnedStore) OwnedByOpenTest(m *models.Mock) bool {
	return m != nil && s.ownMock[m.Name]
}
func (s *caseDOwnedStore) IsOutsidePoolUsed(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.usedMock[name]
}
func (s *caseDOwnedStore) OwnedRecordings() (uint64, []*models.Mock, bool) {
	return 1, s.owned, true
}

func TestSelectOwnMaskedShapeFallback_CaseD_Table(t *testing.T) {
	extractFromEntries := func(byMock map[*models.Mock][]ClearIDEntry) func(*models.Mock) []ClearIDEntry {
		return func(m *models.Mock) []ClearIDEntry {
			return byMock[m]
		}
	}
	buildLookup := func(all []*models.Mock, extract func(*models.Mock) []ClearIDEntry) func(field, val string) bool {
		set := make(map[ClearIDEntry]struct{}, len(all)*3)
		for _, m := range all {
			for _, e := range extract(m) {
				if e.Field != "" && e.Value != "" {
					set[e] = struct{}{}
				}
			}
		}
		return func(field, val string) bool {
			_, ok := set[ClearIDEntry{Field: field, Value: val}]
			return ok
		}
	}

	makePOST := func(name, url string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{Method: models.Method("POST"), URL: url},
			},
		}
	}
	makeGET := func(name, url string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{Method: models.Method("GET"), URL: url},
			},
		}
	}

	// Filter unused own mocks as protocol callers (HTTP, Generic, Redis, etc.)
	// do before invoking SelectOwnMaskedShapeFallbackWithLookup.
	filterUnused := func(pool []*models.Mock, mu *sync.Mutex, used map[string]bool) []*models.Mock {
		mu.Lock()
		defer mu.Unlock()
		out := make([]*models.Mock, 0, len(pool))
		for _, m := range pool {
			if !used[m.Name] {
				out = append(out, m)
			}
		}
		return out
	}

	// 1. Test 13 table: C first, C between, C last (and B first / equal readable
	// values first), across both scalar text fields and list ("[]") fields.
	type seqStep struct {
		label   string
		live    []ClearIDEntry
		wantRow string // "" means must refuse before taking any row
	}
	type seqCase struct {
		name  string
		isLst bool
		steps []seqStep
	}
	textLive := func(cust, last4 string) []ClearIDEntry {
		return []ClearIDEntry{
			{Field: "customer", Value: cust},
			{Field: "last4", Value: last4},
		}
	}
	listLive := func(custs []string, last4 string) []ClearIDEntry {
		out := make([]ClearIDEntry, 0, len(custs)+1)
		for _, c := range custs {
			out = append(out, ClearIDEntry{Field: "customers[]", Value: c})
		}
		out = append(out, ClearIDEntry{Field: "last4", Value: last4})
		return out
	}

	seqCases := []seqCase{
		{
			name: "text_C_first_cAAB",
			steps: []seqStep{
				{label: "C_first", live: textLive("cust-c", "8841"), wantRow: ""},
				{label: "A_first", live: textLive("cust-a", "8841"), wantRow: "rec-a1"},
				{label: "A_second", live: textLive("cust-a", "8841"), wantRow: "rec-a2"},
				{label: "B", live: textLive("cust-b", "8841"), wantRow: "rec-b1"},
			},
		},
		{
			name: "text_C_between_ACAB",
			steps: []seqStep{
				{label: "A_first", live: textLive("cust-a", "8841"), wantRow: "rec-a1"},
				{label: "C_between", live: textLive("cust-c", "8841"), wantRow: ""},
				{label: "A_second_after_C", live: textLive("cust-a", "8841"), wantRow: "rec-a2"},
				{label: "B", live: textLive("cust-b", "8841"), wantRow: "rec-b1"},
			},
		},
		{
			name: "text_C_last_before_B_AACB",
			steps: []seqStep{
				{label: "A_first", live: textLive("cust-a", "8841"), wantRow: "rec-a1"},
				{label: "A_second", live: textLive("cust-a", "8841"), wantRow: "rec-a2"},
				{label: "C_last_before_B", live: textLive("cust-c", "8841"), wantRow: ""},
				{label: "B_after_C", live: textLive("cust-b", "8841"), wantRow: "rec-b1"},
			},
		},
		{
			name: "text_B_first_equal_readable_values_first_BAA",
			steps: []seqStep{
				{label: "B_first", live: textLive("cust-b", "8841"), wantRow: "rec-b1"},
				{label: "A_first", live: textLive("cust-a", "8841"), wantRow: "rec-a1"},
				{label: "A_second", live: textLive("cust-a", "8841"), wantRow: "rec-a2"},
			},
		},
		{
			name:  "list_C_first_cAAB",
			isLst: true,
			steps: []seqStep{
				{label: "C_first", live: listLive([]string{"cust-c"}, "8841"), wantRow: ""},
				{label: "A_first", live: listLive([]string{"cust-a"}, "8841"), wantRow: "rec-a1"},
				{label: "A_second", live: listLive([]string{"cust-a"}, "8841"), wantRow: "rec-a2"},
				{label: "B", live: listLive([]string{"cust-b"}, "8841"), wantRow: "rec-b1"},
			},
		},
		{
			name:  "list_C_between_ACAB_and_mixed_list",
			isLst: true,
			steps: []seqStep{
				{label: "A_first", live: listLive([]string{"cust-a"}, "8841"), wantRow: "rec-a1"},
				{label: "C_between", live: listLive([]string{"cust-c"}, "8841"), wantRow: ""},
				{label: "A_plus_C_mixed", live: listLive([]string{"cust-a", "cust-c"}, "8841"), wantRow: ""},
				{label: "A_second_after_C", live: listLive([]string{"cust-a"}, "8841"), wantRow: "rec-a2"},
				{label: "B", live: listLive([]string{"cust-b"}, "8841"), wantRow: "rec-b1"},
			},
		},
		{
			name:  "list_C_last_before_B_AACB",
			isLst: true,
			steps: []seqStep{
				{label: "A_first", live: listLive([]string{"cust-a"}, "8841"), wantRow: "rec-a1"},
				{label: "A_second", live: listLive([]string{"cust-a"}, "8841"), wantRow: "rec-a2"},
				{label: "C_last_before_B", live: listLive([]string{"cust-c"}, "8841"), wantRow: ""},
				{label: "B_after_C", live: listLive([]string{"cust-b"}, "8841"), wantRow: "rec-b1"},
			},
		},
		{
			name:  "list_B_first_equal_readable_values_first_BAA",
			isLst: true,
			steps: []seqStep{
				{label: "B_first", live: listLive([]string{"cust-b"}, "8841"), wantRow: "rec-b1"},
				{label: "A_first", live: listLive([]string{"cust-a"}, "8841"), wantRow: "rec-a1"},
				{label: "A_second", live: listLive([]string{"cust-a"}, "8841"), wantRow: "rec-a2"},
			},
		},
	}

	for _, tc := range seqCases {
		t.Run(tc.name, func(t *testing.T) {
			df := mocknoise.NewDeliveredFakes()
			df.AddLiteral("+1-555-019-8841")

			mRead := makeGET("rec-read-profile", "http://svc/profile")
			mA1 := makePOST("rec-a1", "http://svc/sms")
			mA2 := makePOST("rec-a2", "http://svc/sms")
			mB1 := makePOST("rec-b1", "http://svc/sms")

			byMock := map[*models.Mock][]ClearIDEntry{
				mRead: {{Field: "customer", Value: "cust-read"}},
			}
			if tc.isLst {
				byMock[mA1] = listLive([]string{"cust-a"}, "6760")
				byMock[mA2] = listLive([]string{"cust-a"}, "6760")
				byMock[mB1] = listLive([]string{"cust-b"}, "6760")
			} else {
				byMock[mA1] = textLive("cust-a", "6760")
				byMock[mA2] = textLive("cust-a", "6760")
				byMock[mB1] = textLive("cust-b", "6760")
			}
			extract := extractFromEntries(byMock)
			shapePool := []*models.Mock{mA1, mA2, mB1}
			lookup := buildLookup(shapePool, extract)

			var mu sync.Mutex
			used := map[string]bool{mRead.Name: true}
			db := &caseDOwnedStore{
				fakes: df,
				mu:    &mu,
				owned: []*models.Mock{mRead, mA1, mA2, mB1},
				ownMock: map[string]bool{
					mRead.Name: true, mA1.Name: true, mA2.Name: true, mB1.Name: true,
				},
				usedMock: used,
			}

			for _, st := range tc.steps {
				unused := filterUnused(shapePool, &mu, used)
				got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, st.live, unused, lookup, extract)
				if st.wantRow == "" {
					if ok || got != nil {
						t.Fatalf("step %s: got (%v, %v), want refusal (nil, false)", st.label, got, ok)
					}
					continue
				}
				if !ok || got == nil || got.Name != st.wantRow {
					gotName := ""
					if got != nil {
						gotName = got.Name
					}
					t.Fatalf("step %s: got (%q, %v), want (%q, true)", st.label, gotName, ok, st.wantRow)
				}
				mu.Lock()
				used[got.Name] = true
				mu.Unlock()
			}
		})
	}

	// 2. 200 concurrent callers (197 never-recorded C + 2 A + 1 B) for both text
	// and list fields: zero C callers get a row, A gets both rows, B gets its row.
	for _, isList := range []bool{false, true} {
		mode := "text"
		if isList {
			mode = "list"
		}
		t.Run("200_concurrent_callers_"+mode, func(t *testing.T) {
			df := mocknoise.NewDeliveredFakes()
			df.AddLiteral("+1-555-019-8841")

			mA1 := makePOST("rec-a1", "http://svc/sms")
			mA2 := makePOST("rec-a2", "http://svc/sms")
			mB1 := makePOST("rec-b1", "http://svc/sms")
			byMock := map[*models.Mock][]ClearIDEntry{}
			if isList {
				byMock[mA1] = listLive([]string{"cust-a"}, "6760")
				byMock[mA2] = listLive([]string{"cust-a"}, "6760")
				byMock[mB1] = listLive([]string{"cust-b"}, "6760")
			} else {
				byMock[mA1] = textLive("cust-a", "6760")
				byMock[mA2] = textLive("cust-a", "6760")
				byMock[mB1] = textLive("cust-b", "6760")
			}
			extract := extractFromEntries(byMock)
			shapePool := []*models.Mock{mA1, mA2, mB1}
			lookup := buildLookup(shapePool, extract)

			var mu sync.Mutex
			used := map[string]bool{}
			db := &caseDOwnedStore{
				fakes:    df,
				mu:       &mu,
				owned:    []*models.Mock{mA1, mA2, mB1},
				ownMock:  map[string]bool{mA1.Name: true, mA2.Name: true, mB1.Name: true},
				usedMock: used,
			}

			claimFor := func(live []ClearIDEntry) string {
				for {
					unused := filterUnused(shapePool, &mu, used)
					picked, ok := SelectOwnMaskedShapeFallbackWithLookup(db, live, unused, lookup, extract)
					if !ok || picked == nil {
						return ""
					}
					mu.Lock()
					if !used[picked.Name] {
						used[picked.Name] = true
						mu.Unlock()
						return picked.Name
					}
					mu.Unlock()
				}
			}

			var cGot atomic.Int32
			var aGot atomic.Int32
			var bGot atomic.Int32
			var wrongOwner atomic.Int32

			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := 0; i < 200; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start
					var who string
					switch idx {
					case 0, 100:
						who = "cust-a"
					case 150:
						who = "cust-b"
					default:
						who = fmt.Sprintf("cust-never-%03d", idx)
					}
					var live []ClearIDEntry
					if isList {
						live = listLive([]string{who}, "8841")
					} else {
						live = textLive(who, "8841")
					}
					got := claimFor(live)
					if got == "" {
						return
					}
					switch who {
					case "cust-a":
						aGot.Add(1)
						if got != "rec-a1" && got != "rec-a2" {
							wrongOwner.Add(1)
						}
					case "cust-b":
						bGot.Add(1)
						if got != "rec-b1" {
							wrongOwner.Add(1)
						}
					default:
						cGot.Add(1)
					}
				}(i)
			}
			close(start)
			wg.Wait()

			if cGot.Load() != 0 {
				t.Fatalf("never-recorded C callers got %d rows, want 0", cGot.Load())
			}
			if aGot.Load() != 2 {
				t.Fatalf("A callers got %d rows, want 2", aGot.Load())
			}
			if bGot.Load() != 1 {
				t.Fatalf("B caller got %d rows, want 1", bGot.Load())
			}
			if wrongOwner.Load() != 0 {
				t.Fatalf("recorded caller received wrong customer's row %d times", wrongOwner.Load())
			}
		})
	}

	// 3. Rule boundaries:
	//   - All values distinct (!hasRepeat) -> allowed as today
	//   - Single distinct value (distinct == 1) -> allowed as today
	//   - Two repeating values ([pod-1, pod-1, pod-2, pod-2]) -> REFUSED inside masked fallback
	//   - Cut/derived fake (phone_last4="8841" from "+15550198841") on a repeating
	//     multi-value field ([1234, 1234, 5678]) -> Caller A STILL ALLOWED, Caller C REFUSED
	//   - Duplicate value inside a SINGLE recording's list does NOT count as repeat
	//   - Different spent shape (GET /profile) does NOT pollute POST /sms stats
	t.Run("rule_boundaries_and_derived_fake_guard", func(t *testing.T) {
		df := mocknoise.NewDeliveredFakes()
		df.AddLiteral("+15550198841") // E.164 without hyphens

		// 3a. All distinct values -> allowed.
		m1 := makePOST("d1", "http://svc/ord")
		m2 := makePOST("d2", "http://svc/ord")
		m3 := makePOST("d3", "http://svc/ord")
		byDistinct := map[*models.Mock][]ClearIDEntry{
			m1: {{Field: "req_id", Value: "req-1"}},
			m2: {{Field: "req_id", Value: "req-2"}},
			m3: {{Field: "req_id", Value: "req-3"}},
		}
		exD := extractFromEntries(byDistinct)
		poolD := []*models.Mock{m1, m2, m3}
		dbD := &fakeDeliveredStore{fakes: df, ownMock: map[string]bool{"d1": true, "d2": true, "d3": true}}
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(dbD, []ClearIDEntry{{Field: "req_id", Value: "req-new"}}, poolD, buildLookup(poolD, exD), exD); !ok || got != m1 {
			t.Fatalf("all-distinct field must allow as today, got (%v, %v)", got, ok)
		}

		// 3b. Single distinct value across all recordings -> allowed.
		byConst := map[*models.Mock][]ClearIDEntry{
			m1: {{Field: "region", Value: "us-east"}},
			m2: {{Field: "region", Value: "us-east"}},
			m3: {{Field: "region", Value: "us-east"}},
		}
		exC := extractFromEntries(byConst)
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(dbD, []ClearIDEntry{{Field: "region", Value: "eu-west"}}, poolD, buildLookup(poolD, exC), exC); !ok || got != m1 {
			t.Fatalf("single-value field must allow as today, got (%v, %v)", got, ok)
		}

		// 3c. Two repeating pods [pod-1, pod-1, pod-2, pod-2] -> REFUSED inside masked fallback.
		m4 := makePOST("d4", "http://svc/ord")
		poolPods := []*models.Mock{m1, m2, m3, m4}
		byPods := map[*models.Mock][]ClearIDEntry{
			m1: {{Field: "pod_id", Value: "pod-1"}},
			m2: {{Field: "pod_id", Value: "pod-1"}},
			m3: {{Field: "pod_id", Value: "pod-2"}},
			m4: {{Field: "pod_id", Value: "pod-2"}},
		}
		exP := extractFromEntries(byPods)
		dbP := &fakeDeliveredStore{fakes: df, ownMock: map[string]bool{"d1": true, "d2": true, "d3": true, "d4": true}}
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(dbP, []ClearIDEntry{{Field: "pod_id", Value: "pod-3"}}, poolPods, buildLookup(poolPods, exP), exP); ok || got != nil {
			t.Fatalf("two repeating pods inside masked fallback must refuse new pod-3, got (%v, %v)", got, ok)
		}

		// 3d. Cut/derived fake (last4="8841" from "+15550198841") on a repeating
		// multi-value last4 field ([1234, 1234, 5678]): A allowed, C refused.
		byCut := map[*models.Mock][]ClearIDEntry{
			m1: {{Field: "customer", Value: "cust-a"}, {Field: "last4", Value: "1234"}},
			m2: {{Field: "customer", Value: "cust-a"}, {Field: "last4", Value: "1234"}},
			m3: {{Field: "customer", Value: "cust-b"}, {Field: "last4", Value: "5678"}},
		}
		exCut := extractFromEntries(byCut)
		lkCut := buildLookup(poolD, exCut)
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(dbD, []ClearIDEntry{
			{Field: "customer", Value: "cust-a"},
			{Field: "last4", Value: "8841"},
		}, poolD, lkCut, exCut); !ok || got != m1 {
			t.Fatalf("Caller A with cut phone_last4 derived from delivered fake must be allowed, got (%v, %v)", got, ok)
		}
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(dbD, []ClearIDEntry{
			{Field: "customer", Value: "cust-c"},
			{Field: "last4", Value: "8841"},
		}, poolD, lkCut, exCut); ok || got != nil {
			t.Fatalf("never-recorded Caller C beside cut phone_last4 must refuse, got (%v, %v)", got, ok)
		}

		// 3e. Duplicate element inside ONE recording's list does NOT count as cross-recording repeat.
		byDupList := map[*models.Mock][]ClearIDEntry{
			m1: {{Field: "tags[]", Value: "tag-a"}, {Field: "tags[]", Value: "tag-a"}},
			m2: {{Field: "tags[]", Value: "tag-b"}},
		}
		exDup := extractFromEntries(byDupList)
		poolDup := []*models.Mock{m1, m2}
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(dbD, []ClearIDEntry{{Field: "tags[]", Value: "tag-new"}}, poolDup, buildLookup(poolDup, exDup), exDup); !ok || got != m1 {
			t.Fatalf("duplicate value within a single recording's list must not count as cross-recording repeat, got (%v, %v)", got, ok)
		}

		// 3f. Spent GET /profile mock with customer="cust-a" must NOT pollute
		// POST /sms shape whose own recordings are distinct [cust-a, cust-b].
		mGet := makeGET("get-prof", "http://svc/profile")
		byNoPollute := map[*models.Mock][]ClearIDEntry{
			mGet: {{Field: "customer", Value: "cust-a"}},
			m1:   {{Field: "customer", Value: "cust-a"}, {Field: "last4", Value: "6760"}},
			m2:   {{Field: "customer", Value: "cust-b"}, {Field: "last4", Value: "6760"}},
		}
		exNP := extractFromEntries(byNoPollute)
		poolNP := []*models.Mock{m1, m2}
		var muNP sync.Mutex
		dbNP := &caseDOwnedStore{
			fakes:    df,
			mu:       &muNP,
			owned:    []*models.Mock{mGet, m1, m2},
			ownMock:  map[string]bool{mGet.Name: true, m1.Name: true, m2.Name: true},
			usedMock: map[string]bool{mGet.Name: true},
		}
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(dbNP, []ClearIDEntry{{Field: "customer", Value: "cust-new"}, {Field: "last4", Value: "8841"}}, poolNP, buildLookup(poolNP, exNP), exNP); !ok || got != m1 {
			t.Fatalf("spent GET /profile must not pollute distinct POST /sms field stats, got (%v, %v)", got, ok)
		}
	})

	// 4. WithJudge prefers literal-equal readable values FIRST over an earlier
	// candidate that only matches via judge == VerdictAppMinted.
	t.Run("with_judge_prefers_literal_equal_first", func(t *testing.T) {
		df := mocknoise.NewDeliveredFakes()
		df.AddLiteral("+1-555-019-8841")

		mA1 := makePOST("rec-a1", "http://svc/sms")
		mB1 := makePOST("rec-b1", "http://svc/sms")
		byMock := map[*models.Mock][]ClearIDEntry{
			mA1: textLive("cust-a", "6760"),
			mB1: textLive("cust-b", "6760"),
		}
		ex := extractFromEntries(byMock)
		pool := []*models.Mock{mA1, mB1}
		db := &fakeDeliveredStore{fakes: df, ownMock: map[string]bool{mA1.Name: true, mB1.Name: true}}
		alwaysAppMinted := func(_, _, _ string) dynamicval.Verdict { return dynamicval.VerdictAppMinted }

		got, ok := SelectOwnMaskedShapeFallbackWithJudge(db, textLive("cust-b", "8841"), pool, buildLookup(pool, ex), ex, alwaysAppMinted)
		if !ok || got != mB1 {
			t.Fatalf("WithJudge must prefer literal-equal rec-b1 over earlier judge-excused rec-a1, got (%v, %v)", got, ok)
		}
	})

	// 5. Convenience wrapper SelectOwnMaskedShapeFallback (using allShapeMocks
	// without OwnedLister): C first, C between, C last all refuse and A's
	// second write still gets its row.
	t.Run("convenience_wrapper_C_first_between_last", func(t *testing.T) {
		df := mocknoise.NewDeliveredFakes()
		df.AddLiteral("+1-555-019-8841")

		mA1 := makePOST("rec-a1", "http://svc/sms")
		mA2 := makePOST("rec-a2", "http://svc/sms")
		mB1 := makePOST("rec-b1", "http://svc/sms")
		kvByMock := map[*models.Mock]map[string]string{
			mA1: {"customer": "cust-a", "last4": "6760"},
			mA2: {"customer": "cust-a", "last4": "6760"},
			mB1: {"customer": "cust-b", "last4": "6760"},
		}
		exMap := func(m *models.Mock) map[string]string { return kvByMock[m] }
		all := []*models.Mock{mA1, mA2, mB1}
		db := &fakeDeliveredStore{
			fakes:    df,
			ownMock:  map[string]bool{mA1.Name: true, mA2.Name: true, mB1.Name: true},
			usedMock: map[string]bool{},
		}

		// C first
		if got, ok := SelectOwnMaskedShapeFallback(db, map[string]string{"customer": "cust-c", "last4": "8841"}, []*models.Mock{mA1, mA2, mB1}, all, exMap); ok || got != nil {
			t.Fatalf("C first: got (%v, %v), want refusal", got, ok)
		}
		// A first
		gotA1, okA1 := SelectOwnMaskedShapeFallback(db, map[string]string{"customer": "cust-a", "last4": "8841"}, []*models.Mock{mA1, mA2, mB1}, all, exMap)
		if !okA1 || gotA1 != mA1 {
			t.Fatalf("A first: got (%v, %v), want rec-a1", gotA1, okA1)
		}
		db.usedMock[mA1.Name] = true
		// C between (with pre-filtered ownUnused=[mA2, mB1])
		if got, ok := SelectOwnMaskedShapeFallback(db, map[string]string{"customer": "cust-c", "last4": "8841"}, []*models.Mock{mA2, mB1}, all, exMap); ok || got != nil {
			t.Fatalf("C between: got (%v, %v), want refusal", got, ok)
		}
		// A second after C
		gotA2, okA2 := SelectOwnMaskedShapeFallback(db, map[string]string{"customer": "cust-a", "last4": "8841"}, []*models.Mock{mA2, mB1}, all, exMap)
		if !okA2 || gotA2 != mA2 {
			t.Fatalf("A second after C: got (%v, %v), want rec-a2", gotA2, okA2)
		}
		db.usedMock[mA2.Name] = true
		// C last before B (with pre-filtered ownUnused=[mB1])
		if got, ok := SelectOwnMaskedShapeFallback(db, map[string]string{"customer": "cust-c", "last4": "8841"}, []*models.Mock{mB1}, all, exMap); ok || got != nil {
			t.Fatalf("C last: got (%v, %v), want refusal", got, ok)
		}
		// B after C
		gotB1, okB1 := SelectOwnMaskedShapeFallback(db, map[string]string{"customer": "cust-b", "last4": "8841"}, []*models.Mock{mB1}, all, exMap)
		if !okB1 || gotB1 != mB1 {
			t.Fatalf("B after C: got (%v, %v), want rec-b1", gotB1, okB1)
		}
	})
}
