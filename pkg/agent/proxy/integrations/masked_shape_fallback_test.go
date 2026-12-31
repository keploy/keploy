package integrations

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

type fakeDeliveredStore struct {
	MockMemDb
	fakes       *mocknoise.DeliveredFakes
	outside     bool
	mapped      map[string]bool
	outsideMock map[string]bool
	ownMock     map[string]bool
	usedMock    map[string]bool
	inbound     *dynamicval.KnownSet
	winStart    time.Time
}

func (f *fakeDeliveredStore) DeliveredPIIMaskedFakes() *mocknoise.DeliveredFakes { return f.fakes }
func (f *fakeDeliveredStore) IsOutsideTest() bool                                { return f.outside }
func (f *fakeDeliveredStore) MappedToOtherTest(name string) bool                 { return f.mapped[name] }
func (f *fakeDeliveredStore) InboundOrigin() (*dynamicval.KnownSet, bool) {
	return f.inbound, false
}
func (f *fakeDeliveredStore) CurrentTestWindow() (time.Time, time.Time) {
	return f.winStart, time.Time{}
}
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
	inbound     *dynamicval.KnownSet
}

func (s *caseDOwnedStore) DeliveredPIIMaskedFakes() *mocknoise.DeliveredFakes { return s.fakes }
func (s *caseDOwnedStore) IsOutsideTest() bool                                { return false }
func (s *caseDOwnedStore) MappedToOtherTest(name string) bool                 { return s.mapped[name] }
func (s *caseDOwnedStore) InboundOrigin() (*dynamicval.KnownSet, bool)        { return s.inbound, false }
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

			inCust := dynamicval.NewKnownSet()
			inCust.AddInbound("cust-a")
			inCust.AddInbound("cust-b")
			inCust.Freeze()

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
				inbound:  inCust,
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

			inCust := dynamicval.NewKnownSet()
			inCust.AddInbound("cust-a")
			inCust.AddInbound("cust-b")
			inCust.Freeze()
			var mu sync.Mutex
			used := map[string]bool{}
			db := &caseDOwnedStore{
				fakes:    df,
				mu:       &mu,
				owned:    []*models.Mock{mA1, mA2, mB1},
				ownMock:  map[string]bool{mA1.Name: true, mA2.Name: true, mB1.Name: true},
				usedMock: used,
				inbound:  inCust,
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

		// 3a. All distinct numbered IDs -> allowed via Step 2; plain-word live value -> refused by ordinary judge.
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
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(dbD, []ClearIDEntry{{Field: "req_id", Value: "req-99"}}, poolD, buildLookup(poolD, exD), exD); !ok || got != m1 {
			t.Fatalf("all-distinct numbered field must allow as today, got (%v, %v)", got, ok)
		}
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(dbD, []ClearIDEntry{{Field: "req_id", Value: "req-new"}}, poolD, buildLookup(poolD, exD), exD); ok || got != nil {
			t.Fatalf("plain-word req-new against req-1 must be refused by Case D ordinary judge, got (%v, %v)", got, ok)
		}

		// 3b. Single distinct numbered value across all recordings -> allowed via Step 2;
		// cloud region plain words (us-east -> eu-west) -> refused by ordinary judge.
		byConstNum := map[*models.Mock][]ClearIDEntry{
			m1: {{Field: "ord_id", Value: "ord-1"}},
			m2: {{Field: "ord_id", Value: "ord-1"}},
			m3: {{Field: "ord_id", Value: "ord-1"}},
		}
		exCN := extractFromEntries(byConstNum)
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(dbD, []ClearIDEntry{{Field: "ord_id", Value: "ord-99"}}, poolD, buildLookup(poolD, exCN), exCN); !ok || got != m1 {
			t.Fatalf("single-value numbered field must allow as today, got (%v, %v)", got, ok)
		}
		byConst := map[*models.Mock][]ClearIDEntry{
			m1: {{Field: "region", Value: "us-east"}},
			m2: {{Field: "region", Value: "us-east"}},
			m3: {{Field: "region", Value: "us-east"}},
		}
		exC := extractFromEntries(byConst)
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(dbD, []ClearIDEntry{{Field: "region", Value: "eu-west"}}, poolD, buildLookup(poolD, exC), exC); ok || got != nil {
			t.Fatalf("plain-word cloud region us-east -> eu-west must be refused by Case D ordinary judge, got (%v, %v)", got, ok)
		}

		// 3c. Two repeating pods [pod-1, pod-1, pod-2, pod-2] with earlier test -> REFUSED inside masked fallback.
		t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
		mPrevPod := makePOST("d0", "http://svc/ord")
		mPrevPod.Spec.ReqTimestampMock = t0.Add(-time.Minute)
		m1p := makePOST("d1", "http://svc/ord")
		m1p.Spec.ReqTimestampMock = t0
		m2p := makePOST("d2", "http://svc/ord")
		m2p.Spec.ReqTimestampMock = t0.Add(time.Second)
		m2p.Spec.HTTPReq.Header = map[string]string{"X-Call-Seq": "2"}
		m3p := makePOST("d3", "http://svc/ord")
		m3p.Spec.ReqTimestampMock = t0.Add(2 * time.Second)
		m4p := makePOST("d4", "http://svc/ord")
		m4p.Spec.ReqTimestampMock = t0.Add(3 * time.Second)
		m4p.Spec.HTTPReq.Header = map[string]string{"X-Call-Seq": "4"}
		poolPods := []*models.Mock{m1p, m2p, m3p, m4p}
		allPods := []*models.Mock{mPrevPod, m1p, m2p, m3p, m4p}
		byPods := map[*models.Mock][]ClearIDEntry{
			mPrevPod: {{Field: "pod_id", Value: "pod-1"}},
			m1p:      {{Field: "pod_id", Value: "pod-1"}},
			m2p:      {{Field: "pod_id", Value: "pod-1"}},
			m3p:      {{Field: "pod_id", Value: "pod-2"}},
			m4p:      {{Field: "pod_id", Value: "pod-2"}},
		}
		exP := extractFromEntries(byPods)
		dbP := &recordedSetTestStore{
			fakes: df, setGen: 2101, allMocks: allPods, owned: poolPods,
			ownMock: map[string]bool{"d1": true, "d2": true, "d3": true, "d4": true}, rangeWhole: true,
		}
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(dbP, []ClearIDEntry{{Field: "pod_id", Value: "pod-3"}}, poolPods, buildLookup(poolPods, exP), exP); ok || got != nil {
			t.Fatalf("two repeating pods inside masked fallback must refuse new pod-3, got (%v, %v)", got, ok)
		}

		// 3d. Cut/derived fake (last4="8841" from "+15550198841") on a repeating
		// multi-value last4 field ([1234, 1234, 5678]): A allowed, C refused.
		inCut := dynamicval.NewKnownSet()
		inCut.AddInbound("cust-a")
		inCut.AddInbound("cust-b")
		inCut.Freeze()
		dbCut := &fakeDeliveredStore{fakes: df, ownMock: map[string]bool{"d1": true, "d2": true, "d3": true}, inbound: inCut}
		byCut := map[*models.Mock][]ClearIDEntry{
			m1: {{Field: "customer", Value: "cust-a"}, {Field: "last4", Value: "1234"}},
			m2: {{Field: "customer", Value: "cust-a"}, {Field: "last4", Value: "1234"}},
			m3: {{Field: "customer", Value: "cust-b"}, {Field: "last4", Value: "5678"}},
		}
		exCut := extractFromEntries(byCut)
		lkCut := buildLookup(poolD, exCut)
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(dbCut, []ClearIDEntry{
			{Field: "customer", Value: "cust-a"},
			{Field: "last4", Value: "8841"},
		}, poolD, lkCut, exCut); !ok || got != m1 {
			t.Fatalf("Caller A with cut phone_last4 derived from delivered fake must be allowed, got (%v, %v)", got, ok)
		}
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(dbCut, []ClearIDEntry{
			{Field: "customer", Value: "cust-c"},
			{Field: "last4", Value: "8841"},
		}, poolD, lkCut, exCut); ok || got != nil {
			t.Fatalf("never-recorded Caller C beside cut phone_last4 must refuse, got (%v, %v)", got, ok)
		}

		// 3e. Duplicate element inside ONE recording's list does NOT count as cross-recording repeat
		// for Step-2 numbered IDs; plain-word tag-a/tag-b -> tag-new is refused by Case D ordinary judge.
		byDupList := map[*models.Mock][]ClearIDEntry{
			m1: {{Field: "tags[]", Value: "tag-1"}, {Field: "tags[]", Value: "tag-1"}},
			m2: {{Field: "tags[]", Value: "tag-2"}},
		}
		exDup := extractFromEntries(byDupList)
		poolDup := []*models.Mock{m1, m2}
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(dbD, []ClearIDEntry{{Field: "tags[]", Value: "tag-99"}}, poolDup, buildLookup(poolDup, exDup), exDup); !ok || got != m1 {
			t.Fatalf("duplicate value within a single recording's list must not count as cross-recording repeat, got (%v, %v)", got, ok)
		}
		byDupPlain := map[*models.Mock][]ClearIDEntry{
			m1: {{Field: "tags[]", Value: "tag-a"}, {Field: "tags[]", Value: "tag-a"}},
			m2: {{Field: "tags[]", Value: "tag-b"}},
		}
		exDupPlain := extractFromEntries(byDupPlain)
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(dbD, []ClearIDEntry{{Field: "tags[]", Value: "tag-new"}}, poolDup, buildLookup(poolDup, exDupPlain), exDupPlain); ok || got != nil {
			t.Fatalf("plain-word tag-a/tag-b -> tag-new must be refused by Case D ordinary judge, got (%v, %v)", got, ok)
		}

		// 3f. Spent GET /profile mock with customer="cust-1" must NOT pollute
		// POST /sms shape whose own recordings are distinct [cust-1, cust-2];
		// plain-word cust-a/cust-b -> cust-new is refused by Case D ordinary judge.
		mGet := makeGET("get-prof", "http://svc/profile")
		byNoPollute := map[*models.Mock][]ClearIDEntry{
			mGet: {{Field: "customer", Value: "cust-1"}},
			m1:   {{Field: "customer", Value: "cust-1"}, {Field: "last4", Value: "6760"}},
			m2:   {{Field: "customer", Value: "cust-2"}, {Field: "last4", Value: "6760"}},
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
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(dbNP, []ClearIDEntry{{Field: "customer", Value: "cust-99"}, {Field: "last4", Value: "8841"}}, poolNP, buildLookup(poolNP, exNP), exNP); !ok || got != m1 {
			t.Fatalf("spent GET /profile must not pollute distinct POST /sms field stats, got (%v, %v)", got, ok)
		}
		byNPPlain := map[*models.Mock][]ClearIDEntry{
			mGet: {{Field: "customer", Value: "cust-a"}},
			m1:   {{Field: "customer", Value: "cust-a"}, {Field: "last4", Value: "6760"}},
			m2:   {{Field: "customer", Value: "cust-b"}, {Field: "last4", Value: "6760"}},
		}
		exNPPlain := extractFromEntries(byNPPlain)
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(dbNP, []ClearIDEntry{{Field: "customer", Value: "cust-new"}, {Field: "last4", Value: "8841"}}, poolNP, buildLookup(poolNP, exNPPlain), exNPPlain); ok || got != nil {
			t.Fatalf("plain-word cust-a/cust-b -> cust-new must be refused by Case D ordinary judge, got (%v, %v)", got, ok)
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

		t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
		mPrev := makePOST("rec-prev", "http://svc/sms")
		mPrev.Spec.ReqTimestampMock = t0.Add(-time.Minute)
		mA1 := makePOST("rec-a1", "http://svc/sms")
		mA1.Spec.ReqTimestampMock = t0
		mA2 := makePOST("rec-a2", "http://svc/sms")
		mA2.Spec.ReqTimestampMock = t0.Add(time.Second)
		mA2.Spec.HTTPReq.Header = map[string]string{"X-Call-Seq": "2"}
		mB1 := makePOST("rec-b1", "http://svc/sms")
		mB1.Spec.ReqTimestampMock = t0.Add(2 * time.Second)
		kvByMock := map[*models.Mock]map[string]string{
			mPrev: {"customer": "cust-a", "last4": "6760"},
			mA1:   {"customer": "cust-a", "last4": "6760"},
			mA2:   {"customer": "cust-a", "last4": "6760"},
			mB1:   {"customer": "cust-b", "last4": "6760"},
		}
		exMap := func(m *models.Mock) map[string]string { return kvByMock[m] }
		all := []*models.Mock{mPrev, mA1, mA2, mB1}
		inConv := dynamicval.NewKnownSet()
		inConv.AddInbound("cust-a")
		inConv.AddInbound("cust-b")
		inConv.Freeze()
		db := &fakeDeliveredStore{
			fakes:    df,
			ownMock:  map[string]bool{mA1.Name: true, mA2.Name: true, mB1.Name: true},
			usedMock: map[string]bool{},
			inbound:  inConv,
			winStart: t0,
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

type recordedSetTestStore struct {
	MockMemDb
	fakes       *mocknoise.DeliveredFakes
	mu          sync.Mutex
	setGen      uint64
	allMocks    []*models.Mock
	owned       []*models.Mock
	ownMock     map[string]bool
	outsideMock map[string]bool
	mapped      map[string]bool
	usedMock    map[string]bool
	keepStore   map[any]any
	restagedCBs map[any]func()
	rangeWhole  bool
	rangeErr    error
	loadErrAt   string
	rangeCalls  atomic.Int64
	totalLoads  atomic.Int64
	loadsByName map[string]int64
	windowStart time.Time
	windowEnd   time.Time
	outside     bool
	inbound     *dynamicval.KnownSet
	sched       *models.WindowSchedule
	appNow      time.Time
}

func (s *recordedSetTestStore) RecordedWindowSchedule() *models.WindowSchedule {
	return s.sched
}

func (s *recordedSetTestStore) AppClockNow(real time.Time) (time.Time, bool) {
	if !s.appNow.IsZero() {
		return s.appNow, true
	}
	return real, false
}

func (s *recordedSetTestStore) CurrentTestWindow() (time.Time, time.Time) {
	return s.windowStart, s.windowEnd
}

func (s *recordedSetTestStore) InboundOrigin() (*dynamicval.KnownSet, bool) {
	return s.inbound, false
}

func (s *recordedSetTestStore) DeliveredPIIMaskedFakes() *mocknoise.DeliveredFakes { return s.fakes }
func (s *recordedSetTestStore) IsOutsideTest() bool                                { return s.outside }
func (s *recordedSetTestStore) MappedToOtherTest(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mapped[name]
}
func (s *recordedSetTestStore) IsOutsideEveryTestRecording(m *models.Mock) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return m != nil && s.outsideMock[m.Name]
}
func (s *recordedSetTestStore) OwnedByOpenTest(m *models.Mock) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return m != nil && s.ownMock[m.Name]
}
func (s *recordedSetTestStore) IsOutsidePoolUsed(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.usedMock[name]
}
func (s *recordedSetTestStore) OwnedRecordings() (uint64, []*models.Mock, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.setGen, s.owned, true
}
func (s *recordedSetTestStore) RecordedSetGen() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.setGen
}
func (s *recordedSetTestStore) Keep(slot any, mk func() any) (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.keepStore == nil {
		s.keepStore = make(map[any]any)
	}
	if v, ok := s.keepStore[slot]; ok {
		return v, true
	}
	v := mk()
	s.keepStore[slot] = v
	return v, true
}
func (s *recordedSetTestStore) WhenRestaged(slot any, release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.restagedCBs == nil {
		s.restagedCBs = make(map[any]func())
	}
	s.restagedCBs[slot] = release
}
func (s *recordedSetTestStore) triggerRestage(newGen uint64, newAll, newOwned []*models.Mock, newOwn, newMapped map[string]bool) {
	s.mu.Lock()
	cbs := make([]func(), 0, len(s.restagedCBs))
	for _, fn := range s.restagedCBs {
		cbs = append(cbs, fn)
	}
	s.restagedCBs = nil
	s.setGen = newGen
	s.allMocks = newAll
	s.owned = newOwned
	s.ownMock = newOwn
	s.mapped = newMapped
	s.usedMock = map[string]bool{}
	s.mu.Unlock()
	for _, fn := range cbs {
		fn()
	}
}
func (s *recordedSetTestStore) RangeRecordedSetRequestsOnly(_ MockMemDb, kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	s.rangeCalls.Add(1)
	s.mu.Lock()
	whole := s.rangeWhole
	rErr := s.rangeErr
	loadErrAt := s.loadErrAt
	mocks := append([]*models.Mock(nil), s.allMocks...)
	s.mu.Unlock()
	if rErr != nil {
		return false, rErr
	}
	if !whole {
		return false, nil
	}
	for _, m := range mocks {
		if m == nil || (kind != "" && m.Kind != kind) {
			continue
		}
		mc := m
		if !visit(mc.Name, func() (*models.Mock, error) {
			s.totalLoads.Add(1)
			s.mu.Lock()
			if s.loadsByName == nil {
				s.loadsByName = make(map[string]int64, len(mocks))
			}
			s.loadsByName[mc.Name]++
			s.mu.Unlock()
			if loadErrAt != "" && mc.Name == loadErrAt {
				return nil, errors.New("simulated disk load error")
			}
			return mc, nil
		}) {
			break
		}
	}
	return true, nil
}
func (s *recordedSetTestStore) maxLoadsPerMock() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var maxL int64
	for _, c := range s.loadsByName {
		if c > maxL {
			maxL = c
		}
	}
	return maxL
}

func TestSelectOwnMaskedShapeFallback_WholeShapeSetIndex_OwnIDAnd4096(t *testing.T) {
	makeSMS := func(name, cust, last4 string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://svc/sms",
				},
				Metadata: map[string]string{
					"customer": cust,
					"last4":    last4,
				},
			},
		}
	}
	extract := func(m *models.Mock) []ClearIDEntry {
		if m == nil {
			return nil
		}
		var out []ClearIDEntry
		if c := m.Spec.Metadata["customer"]; c != "" {
			out = append(out, ClearIDEntry{Field: "customer", Value: c})
		}
		if l := m.Spec.Metadata["last4"]; l != "" {
			out = append(out, ClearIDEntry{Field: "last4", Value: l})
		}
		return out
	}
	buildLookup := func(all []*models.Mock) func(field, val string) bool {
		set := make(map[ClearIDEntry]struct{}, len(all)*2)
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

	buildOwnIDSet := func(otherCount int) (*recordedSetTestStore, []*models.Mock, func(string, string) bool) {
		df := mocknoise.NewDeliveredFakes()
		df.AddLiteral("+1-555-019-8841")

		ownMocks := make([]*models.Mock, 0, 5)
		ownMap := make(map[string]bool, 5)
		all := make([]*models.Mock, 0, 5+otherCount+1)

		// Include a spent GET /profile mock to ensure non-matching shapes stay isolated.
		mRead := &models.Mock{
			Name: "read-profile-1",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: models.Method("GET"), URL: "http://svc/profile"},
				Metadata: map[string]string{"customer": "own-m"},
			},
		}
		all = append(all, mRead)
		ownMap[mRead.Name] = true

		for i := 1; i <= 5; i++ {
			m := makeSMS(fmt.Sprintf("own-m-%d", i), "own-m", "6760")
			ownMocks = append(ownMocks, m)
			ownMap[m.Name] = true
			all = append(all, m)
		}
		mapped := make(map[string]bool, otherCount)
		for i := 1; i <= otherCount; i++ {
			name := fmt.Sprintf("other-cust-%04d", i)
			mapped[name] = true
			all = append(all, makeSMS(name, fmt.Sprintf("cust-%04d", i), fmt.Sprintf("%04d", (i*73)%10000)))
		}
		inOwn := dynamicval.NewKnownSet()
		inOwn.AddInbound("own-m")
		inOwn.Freeze()
		db := &recordedSetTestStore{
			fakes:      df,
			setGen:     1,
			allMocks:   all,
			owned:      append([]*models.Mock{mRead}, ownMocks...),
			ownMock:    ownMap,
			mapped:     mapped,
			usedMock:   map[string]bool{mRead.Name: true},
			rangeWhole: true,
			inbound:    inOwn,
		}
		return db, ownMocks, buildLookup(all)
	}

	filterUnused := func(db *recordedSetTestStore, pool []*models.Mock) []*models.Mock {
		db.mu.Lock()
		defer db.mu.Unlock()
		out := make([]*models.Mock, 0, len(pool))
		for _, m := range pool {
			if !db.usedMock[m.Name] {
				out = append(out, m)
			}
		}
		return out
	}

	// 1. ownid- tests 10 and 11 (1 caller): open test has 5 recordings of "own-m",
	// 20 other customers recorded in other tests of the same shape.
	t.Run("ownid_test10_fresh_x6_all_refused_1c", func(t *testing.T) {
		db, ownMocks, lookup := buildOwnIDSet(20)
		liveFresh := []ClearIDEntry{{Field: "customer", Value: "fresh-m"}, {Field: "last4", Value: "8841"}}
		for i := 0; i < 6; i++ {
			if got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, liveFresh, filterUnused(db, ownMocks), lookup, extract); ok || got != nil {
				t.Fatalf("ownid test 10 call %d: fresh-m must refuse before taking any row, got (%v, %v)", i+1, got, ok)
			}
		}
		if got := db.rangeCalls.Load(); got != 1 {
			t.Fatalf("expected exactly 1 recorded-set scan across 6 calls, got %d", got)
		}
	})

	t.Run("ownid_test11_fresh_refused_then_all_5_own_m_answered_1c", func(t *testing.T) {
		db, ownMocks, lookup := buildOwnIDSet(20)
		liveFresh := []ClearIDEntry{{Field: "customer", Value: "fresh-m"}, {Field: "last4", Value: "8841"}}
		liveOwn := []ClearIDEntry{{Field: "customer", Value: "own-m"}, {Field: "last4", Value: "8841"}}

		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, liveFresh, filterUnused(db, ownMocks), lookup, extract); ok || got != nil {
			t.Fatalf("ownid test 11: fresh-m must refuse before taking any row, got (%v, %v)", got, ok)
		}
		for i := 1; i <= 5; i++ {
			got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, liveOwn, filterUnused(db, ownMocks), lookup, extract)
			want := fmt.Sprintf("own-m-%d", i)
			if !ok || got == nil || got.Name != want {
				t.Fatalf("ownid test 11 own-m write %d: got (%v, %v), want %q", i, got, ok, want)
			}
			db.mu.Lock()
			db.usedMock[got.Name] = true
			db.mu.Unlock()
		}
		if got := db.rangeCalls.Load(); got != 1 {
			t.Fatalf("expected exactly 1 recorded-set scan, got %d", got)
		}
	})

	// 2. ownid- test 11 with 200 concurrent callers (-race): 195 fresh-m + 5 own-m.
	t.Run("ownid_test11_200_concurrent_callers", func(t *testing.T) {
		db, ownMocks, lookup := buildOwnIDSet(20)
		var freshGot atomic.Int32
		var ownGot atomic.Int32

		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < 200; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				isOwn := idx < 5
				cust := "fresh-m"
				if isOwn {
					cust = "own-m"
				}
				live := []ClearIDEntry{{Field: "customer", Value: cust}, {Field: "last4", Value: "8841"}}
				for {
					unused := filterUnused(db, ownMocks)
					got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, live, unused, lookup, extract)
					if !ok || got == nil {
						return
					}
					db.mu.Lock()
					if !db.usedMock[got.Name] {
						db.usedMock[got.Name] = true
						db.mu.Unlock()
						if isOwn {
							ownGot.Add(1)
						} else {
							freshGot.Add(1)
						}
						return
					}
					db.mu.Unlock()
				}
			}(i)
		}
		close(start)
		wg.Wait()

		if freshGot.Load() != 0 {
			t.Fatalf("200c ownid: fresh-m stole %d rows, want 0", freshGot.Load())
		}
		if ownGot.Load() != 5 {
			t.Fatalf("200c ownid: own-m got %d rows, want 5", ownGot.Load())
		}
		if got := db.rangeCalls.Load(); got != 1 {
			t.Fatalf("200c ownid: expected singleflight 1 recorded-set scan, got %d", got)
		}
		if maxL := db.maxLoadsPerMock(); maxL != 1 {
			t.Fatalf("200c ownid: expected max 1 disk load per mock, got %d", maxL)
		}
	})

	// 3. 4,096 recordings scale + disk read count (1 caller & 200 concurrent callers).
	t.Run("scale_4096_recordings_disk_read_count_1c_and_200c", func(t *testing.T) {
		// 1 caller cold + 200 sequential calls across 4,096 recordings.
		db1, own1, lk1 := buildOwnIDSet(4090) // 1 read + 5 own + 4090 others = 4,096 HTTP mocks
		liveFresh := []ClearIDEntry{{Field: "customer", Value: "fresh-m"}, {Field: "last4", Value: "8841"}}
		liveOwn := []ClearIDEntry{{Field: "customer", Value: "own-m"}, {Field: "last4", Value: "8841"}}

		t0 := time.Now()
		for i := 0; i < 200; i++ {
			if got, ok := SelectOwnMaskedShapeFallbackWithLookup(db1, liveFresh, filterUnused(db1, own1), lk1, extract); ok || got != nil {
				t.Fatalf("4096 1c call %d: fresh-m must refuse, got (%v, %v)", i, got, ok)
			}
		}
		for i := 1; i <= 5; i++ {
			got, ok := SelectOwnMaskedShapeFallbackWithLookup(db1, liveOwn, filterUnused(db1, own1), lk1, extract)
			if !ok || got == nil {
				t.Fatalf("4096 1c own-m %d refused", i)
			}
			db1.mu.Lock()
			db1.usedMock[got.Name] = true
			db1.mu.Unlock()
		}
		elapsed1c := time.Since(t0)
		if got := db1.rangeCalls.Load(); got != 1 {
			t.Fatalf("4096 1c: expected 1 recorded-set scan across 205 calls, got %d", got)
		}
		if loads := db1.totalLoads.Load(); loads != 4096 {
			t.Fatalf("4096 1c: expected 4096 total disk loads (1x), got %d", loads)
		}
		if maxL := db1.maxLoadsPerMock(); maxL != 1 {
			t.Fatalf("4096 1c: expected max 1 disk load per mock, got %d", maxL)
		}
		if elapsed1c > 2*time.Second {
			t.Fatalf("4096 1c took %v, expected well under 2s", elapsed1c)
		}

		// 200 concurrent callers cold on 4,096 recordings.
		db200, own200, lk200 := buildOwnIDSet(4090)
		var fresh200, own200Got atomic.Int32
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < 200; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				live := liveFresh
				if idx < 5 {
					live = liveOwn
				}
				for {
					got, ok := SelectOwnMaskedShapeFallbackWithLookup(db200, live, filterUnused(db200, own200), lk200, extract)
					if !ok || got == nil {
						return
					}
					db200.mu.Lock()
					if !db200.usedMock[got.Name] {
						db200.usedMock[got.Name] = true
						db200.mu.Unlock()
						if idx < 5 {
							own200Got.Add(1)
						} else {
							fresh200.Add(1)
						}
						return
					}
					db200.mu.Unlock()
				}
			}(i)
		}
		close(start)
		wg.Wait()

		if fresh200.Load() != 0 || own200Got.Load() != 5 {
			t.Fatalf("4096 200c: fresh=%d own=%d, want 0 and 5", fresh200.Load(), own200Got.Load())
		}
		if got := db200.rangeCalls.Load(); got != 1 {
			t.Fatalf("4096 200c: expected singleflight 1 recorded-set scan, got %d", got)
		}
		if loads := db200.totalLoads.Load(); loads != 4096 {
			t.Fatalf("4096 200c: expected 4096 total disk loads (1x), got %d", loads)
		}
		if maxL := db200.maxLoadsPerMock(); maxL != 1 {
			t.Fatalf("4096 200c: expected max 1 disk load per mock, got %d", maxL)
		}
	})

	// 4. Incomplete recorded-set scan MUST NEVER refuse Step-2 unclear values,
	// while a differing plain-word value (own-m -> fresh-m) is refused locally
	// by the Case D ordinary judge without depending on the incomplete count.
	t.Run("incomplete_set_never_refuses", func(t *testing.T) {
		cases := []struct {
			name string
			mut  func(db *recordedSetTestStore)
		}{
			{name: "range_whole_false", mut: func(db *recordedSetTestStore) { db.rangeWhole = false }},
			{name: "range_error", mut: func(db *recordedSetTestStore) { db.rangeErr = errors.New("disk I/O error") }},
			{name: "load_error_mid_scan", mut: func(db *recordedSetTestStore) { db.loadErrAt = "other-cust-0010" }},
			{name: "elsewhere_generation", mut: func(db *recordedSetTestStore) { db.setGen = ElsewhereGeneration }},
		}
		liveUnclear := []ClearIDEntry{{Field: "customer", Value: "fresh-99"}, {Field: "last4", Value: "8841"}}
		livePlainWord := []ClearIDEntry{{Field: "customer", Value: "fresh-m"}, {Field: "last4", Value: "8841"}}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				db, ownMocks, lookup := buildOwnIDSet(20)
				db.inbound = nil
				for _, m := range ownMocks {
					m.Spec.Metadata["customer"] = "own-1"
				}
				tc.mut(db)
				got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, liveUnclear, ownMocks, lookup, extract)
				if !ok || got == nil || got.Name != "own-m-1" {
					t.Fatalf("%s: incomplete whole-shape scan must never refuse unclear numbered ID, got (%v, %v)", tc.name, got, ok)
				}
			})
		}
		t.Run("plain_word_own_m_vs_fresh_m_refused_locally", func(t *testing.T) {
			db, ownMocks, lookup := buildOwnIDSet(20)
			db.inbound = nil
			db.rangeWhole = false
			if got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, livePlainWord, ownMocks, lookup, extract); ok || got != nil {
				t.Fatalf("plain-word own-m -> fresh-m must be refused by local ordinary judge, got (%v, %v)", got, ok)
			}
		})
	})

	// 5. Restaging clears cache and re-arms WhenRestaged across multiple sets reusing mock names.
	t.Run("restage_clears_and_rearms_across_sets_reusing_mock_names", func(t *testing.T) {
		db, ownMocks, lookup := buildOwnIDSet(20)
		liveFresh := []ClearIDEntry{{Field: "customer", Value: "fresh-m"}, {Field: "last4", Value: "8841"}}

		// Set 1 (gen=1): repeating own-m + 20 others -> refuse.
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, liveFresh, ownMocks, lookup, extract); ok || got != nil {
			t.Fatalf("set 1: fresh-m must refuse, got (%v, %v)", got, ok)
		}

		// Set 2 (gen=2): REUSES exact same mock names "own-m-1..5" and "other-cust-0001..0020",
		// but every mock now has a DISTINCT customer (no repeats) -> allow!
		own2 := make([]*models.Mock, 0, 5)
		ownMap2 := make(map[string]bool, 5)
		all2 := make([]*models.Mock, 0, 25)
		for i := 1; i <= 5; i++ {
			m := makeSMS(fmt.Sprintf("own-m-%d", i), fmt.Sprintf("uniq-own-%d", i), "6760")
			own2 = append(own2, m)
			ownMap2[m.Name] = true
			all2 = append(all2, m)
		}
		mapped2 := make(map[string]bool, 20)
		for i := 1; i <= 20; i++ {
			name := fmt.Sprintf("other-cust-%04d", i)
			mapped2[name] = true
			all2 = append(all2, makeSMS(name, fmt.Sprintf("uniq-other-%04d", i), "6760"))
		}
		db.triggerRestage(2, all2, own2, ownMap2, mapped2)
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, liveFresh, own2, buildLookup(all2), extract); !ok || got != own2[0] {
			t.Fatalf("set 2 (all distinct after restage): must allow own-m-1, got (%v, %v)", got, ok)
		}

		// Set 3 (gen=3): restaged a SECOND time (verifying WhenRestaged re-armed!) back to repeating own-m -> refuse!
		db3, own3, lk3 := buildOwnIDSet(20)
		db.triggerRestage(3, db3.allMocks, db3.owned, db3.ownMock, db3.mapped)
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, liveFresh, own3, lk3, extract); ok || got != nil {
			t.Fatalf("set 3 (repeating again after 2nd restage): fresh-m must refuse, got (%v, %v)", got, ok)
		}
	})
}

func TestSelectOwnMaskedShapeFallback_ShapeIsolation(t *testing.T) {
	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("fake.alice@example.com")

	// 1. MySQL: two spent SELECTs (lit.0="1") must NOT mix with INSERT INTO otp_log
	// whose positional field is also lit.0 (new UUID).
	t.Run("mysql_different_statements_do_not_mix", func(t *testing.T) {
		mkMySQL := func(name, q string) *models.Mock {
			return &models.Mock{
				Name: name,
				Kind: models.MySQL,
				Spec: models.MockSpec{
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Message: &mysql.QueryPacket{Query: q},
						},
					}},
				},
			}
		}
		mSel1 := mkMySQL("sel-1", "SELECT email FROM users WHERE id=1")
		mSel2 := mkMySQL("sel-2", "SELECT role FROM users WHERE id=1")
		mIns1 := mkMySQL("ins-1", "INSERT INTO otp_log(otp_id, username) VALUES ('11111111-1111-4111-8111-111111111111', 'realalice')")
		entriesByMock := map[*models.Mock][]ClearIDEntry{
			mSel1: {{Field: "lit.0", Value: "1"}},
			mSel2: {{Field: "lit.0", Value: "1"}},
			mIns1: {{Field: "lit.0", Value: "11111111-1111-4111-8111-111111111111"}, {Field: "lit.1", Value: "realalice"}},
		}
		extract := func(m *models.Mock) []ClearIDEntry { return entriesByMock[m] }
		all := []*models.Mock{mSel1, mSel2, mIns1}
		lkIns := func(field, val string) bool {
			return field == "lit.0" && val == "11111111-1111-4111-8111-111111111111"
		}
		live := []ClearIDEntry{
			{Field: "lit.0", Value: "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"},
			{Field: "lit.1", Value: "fake.alice"},
		}

		// Both via OwnedRecordings fallback (no RecordedSetRanger) and via whole-set RecordedSetRanger.
		var mu sync.Mutex
		dbOwned := &caseDOwnedStore{
			fakes:    df,
			mu:       &mu,
			owned:    all,
			ownMock:  map[string]bool{mSel1.Name: true, mSel2.Name: true, mIns1.Name: true},
			usedMock: map[string]bool{mSel1.Name: true, mSel2.Name: true},
		}
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(dbOwned, live, []*models.Mock{mIns1}, lkIns, extract); !ok || got != mIns1 {
			t.Fatalf("OwnedRecordings path: different MySQL SELECTs must not pollute INSERT, got (%v, %v)", got, ok)
		}

		dbSet := &recordedSetTestStore{
			fakes:      df,
			setGen:     1,
			allMocks:   all,
			owned:      all,
			ownMock:    map[string]bool{mSel1.Name: true, mSel2.Name: true, mIns1.Name: true},
			usedMock:   map[string]bool{mSel1.Name: true, mSel2.Name: true},
			rangeWhole: true,
		}
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(dbSet, live, []*models.Mock{mIns1}, lkIns, extract); !ok || got != mIns1 {
			t.Fatalf("RecordedSet path: different MySQL SELECTs must not pollute INSERT, got (%v, %v)", got, ok)
		}
	})

	// 2. HTTP: two distinct POST routes (POST /audit vs POST /orders) with identical
	// body field names must NOT mix.
	t.Run("http_different_post_routes_do_not_mix", func(t *testing.T) {
		mkHTTP := func(name, rawURL, cust string) *models.Mock {
			return &models.Mock{
				Name: name,
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq:  &models.HTTPReq{Method: models.Method("POST"), URL: rawURL},
					Metadata: map[string]string{"customer": cust},
				},
			}
		}
		mAud1 := mkHTTP("audit-1", "http://svc/audit", "cust-1")
		mAud2 := mkHTTP("audit-2", "http://svc/audit", "cust-1")
		mOrd1 := mkHTTP("ord-1", "http://svc/orders", "cust-1")
		mOrd2 := mkHTTP("ord-2", "http://svc/orders", "cust-2")
		extract := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{{Field: "customer", Value: m.Spec.Metadata["customer"]}}
		}
		lkOrd := func(field, val string) bool {
			return field == "customer" && (val == "cust-1" || val == "cust-2")
		}
		all := []*models.Mock{mAud1, mAud2, mOrd1, mOrd2}
		dbSet := &recordedSetTestStore{
			fakes:      df,
			setGen:     1,
			allMocks:   all,
			owned:      all,
			ownMock:    map[string]bool{mAud1.Name: true, mAud2.Name: true, mOrd1.Name: true, mOrd2.Name: true},
			usedMock:   map[string]bool{mAud1.Name: true, mAud2.Name: true},
			rangeWhole: true,
		}
		// POST /orders has distinct numbered [cust-1, cust-2] -> new numbered value allowed; POST /audit repeats must NOT pollute it.
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(dbSet, []ClearIDEntry{{Field: "customer", Value: "cust-99"}}, []*models.Mock{mOrd1, mOrd2}, lkOrd, extract); !ok || got != mOrd1 {
			t.Fatalf("POST /audit repeats must not pollute distinct POST /orders, got (%v, %v)", got, ok)
		}
		// Plain-word cust-a / cust-b -> cust-new is refused by Case D ordinary judge.
		mPlain1 := mkHTTP("ord-p1", "http://svc/orders", "cust-a")
		mPlain2 := mkHTTP("ord-p2", "http://svc/orders", "cust-b")
		dbPlain := &recordedSetTestStore{
			fakes:      df,
			setGen:     2,
			allMocks:   []*models.Mock{mPlain1, mPlain2},
			owned:      []*models.Mock{mPlain1, mPlain2},
			ownMock:    map[string]bool{mPlain1.Name: true, mPlain2.Name: true},
			usedMock:   map[string]bool{},
			rangeWhole: true,
		}
		lkPlain := func(field, val string) bool { return field == "customer" && (val == "cust-a" || val == "cust-b") }
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(dbPlain, []ClearIDEntry{{Field: "customer", Value: "cust-new"}}, []*models.Mock{mPlain1, mPlain2}, lkPlain, extract); ok || got != nil {
			t.Fatalf("plain-word cust-a/cust-b -> cust-new must be refused by Case D ordinary judge, got (%v, %v)", got, ok)
		}
	})

	// 3. Unknown binary Generic payload (not TDS, not RESP, no structural metadata)
	// returns unknown shape and never mixes across statements.
	t.Run("unknown_binary_generic_never_mixes", func(t *testing.T) {
		mkBin := func(name, b64, val string) *models.Mock {
			return &models.Mock{
				Name: name,
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					GenericRequests: []models.Payload{{
						Message: []models.OutputBinary{{Type: "base64", Data: b64}},
					}},
					Metadata: map[string]string{"v": val},
				},
			}
		}
		// Non-TDS, non-RESP opaque binary frames.
		m1 := mkBin("bin-1", "////AAAA", "v1")
		m2 := mkBin("bin-2", "////AAAA", "v1")
		m3 := mkBin("bin-3", "////BBBB", "v2")
		extract := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{{Field: "tok.0", Value: m.Spec.Metadata["v"]}}
		}
		lk := func(field, val string) bool { return field == "tok.0" && (val == "v1" || val == "v2") }
		all := []*models.Mock{m1, m2, m3}
		dbSet := &recordedSetTestStore{
			fakes:      df,
			setGen:     1,
			allMocks:   all,
			owned:      all,
			ownMock:    map[string]bool{m1.Name: true, m2.Name: true, m3.Name: true},
			usedMock:   map[string]bool{m1.Name: true, m2.Name: true},
			rangeWhole: true,
		}
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(dbSet, []ClearIDEntry{{Field: "tok.0", Value: "v-new"}}, []*models.Mock{m3}, lk, extract); !ok || got != m3 {
			t.Fatalf("unknown binary Generic shape must not mix and must fall back as today, got (%v, %v)", got, ok)
		}
	})
}

type clockMockStore struct {
	*fakeDeliveredStore
	now time.Time
}

func (c *clockMockStore) AppClockNow(_ time.Time) (time.Time, bool) { return c.now, true }

func TestSelectOwnMaskedShapeFallback_ClockAndMeasured(t *testing.T) {
	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("fake.alice@example.com")

	recAt := time.Date(2026, 12, 29, 10, 0, 41, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 10, 5, 12, 0, time.UTC)

	makeTimedPOST := func(name string, at time.Time, meta map[string]string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				HTTPReq:          &models.HTTPReq{Method: models.Method("POST"), URL: "http://svc/events"},
				Metadata:         meta,
			},
		}
	}
	extractMeta := func(m *models.Mock) []ClearIDEntry {
		out := make([]ClearIDEntry, 0, len(m.Spec.Metadata))
		for k, v := range m.Spec.Metadata {
			if k != "" && v != "" {
				out = append(out, ClearIDEntry{Field: k, Value: v})
			}
		}
		return out
	}
	buildLookup := func(all []*models.Mock) func(string, string) bool {
		set := make(map[ClearIDEntry]struct{}, len(all)*3)
		for _, m := range all {
			for _, e := range extractMeta(m) {
				set[e] = struct{}{}
			}
		}
		return func(field, val string) bool {
			_, ok := set[ClearIDEntry{Field: field, Value: val}]
			return ok
		}
	}

	// 1. Whole-second RFC3339 timestamps [s1, s1, s2]: recorded customer A with
	// live moved timestamp s3 is ALLOWED; never-recorded customer C is STILL REFUSED.
	t.Run("rfc3339_whole_second_timestamps_allowed_customer_C_still_refused", func(t *testing.T) {
		m1 := makeTimedPOST("ts-1", recAt, map[string]string{"customer_id": "cust-a", "username": "realalice", "sent_at": "2026-12-29T10:00:41Z"})
		m2 := makeTimedPOST("ts-2", recAt, map[string]string{"customer_id": "cust-a", "username": "realalice", "sent_at": "2026-12-29T10:00:41Z"})
		m3 := makeTimedPOST("ts-3", recAt.Add(time.Second), map[string]string{"customer_id": "cust-b", "username": "realbob", "sent_at": "2026-12-29T10:00:42Z"})
		all := []*models.Mock{m1, m2, m3}
		inCust := dynamicval.NewKnownSet()
		inCust.AddInbound("cust-a")
		inCust.AddInbound("cust-b")
		inCust.Freeze()
		db := &clockMockStore{
			fakeDeliveredStore: &fakeDeliveredStore{
				fakes:    df,
				ownMock:  map[string]bool{"ts-1": true, "ts-2": true, "ts-3": true},
				usedMock: map[string]bool{},
				inbound:  inCust,
			},
			now: liveNow,
		}
		lk := buildLookup(all)

		liveA := []ClearIDEntry{
			{Field: "customer_id", Value: "cust-a"},
			{Field: "username", Value: "fake.alice"},
			{Field: "sent_at", Value: "2026-12-29T10:05:12Z"},
		}
		got1, ok1 := SelectOwnMaskedShapeFallbackWithLookup(db, liveA, all, lk, extractMeta)
		if !ok1 || got1 != m1 {
			t.Fatalf("moved whole-second RFC3339 timestamp for cust-a must serve ts-1, got (%v, %v)", got1, ok1)
		}
		db.usedMock[got1.Name] = true
		got2, ok2 := SelectOwnMaskedShapeFallbackWithLookup(db, liveA, all, lk, extractMeta)
		if !ok2 || got2 != m2 {
			t.Fatalf("second cust-a call with moved timestamp must serve ts-2, got (%v, %v)", got2, ok2)
		}

		// Never-recorded customer C beside moved timestamp MUST STILL REFUSE.
		liveC := []ClearIDEntry{
			{Field: "customer_id", Value: "cust-c"},
			{Field: "username", Value: "fake.alice"},
			{Field: "sent_at", Value: "2026-12-29T10:05:12Z"},
		}
		if gotC, okC := SelectOwnMaskedShapeFallbackWithLookup(db, liveC, all, lk, extractMeta); okC || gotC != nil {
			t.Fatalf("never-recorded cust-c beside moved timestamp must still refuse, got (%v, %v)", gotC, okC)
		}
	})

	// 2. Measured runtime value latency_ms [1, 1, 2] -> live 3 ALLOWED for A,
	// while never-recorded customer C beside latency_ms=3 is STILL REFUSED.
	t.Run("measured_latency_ms_allowed_customer_C_still_refused", func(t *testing.T) {
		m1 := makeTimedPOST("lat-1", recAt, map[string]string{"customer_id": "cust-a", "username": "realalice", "latency_ms": "1"})
		m2 := makeTimedPOST("lat-2", recAt, map[string]string{"customer_id": "cust-a", "username": "realalice", "latency_ms": "1"})
		m3 := makeTimedPOST("lat-3", recAt, map[string]string{"customer_id": "cust-b", "username": "realbob", "latency_ms": "2"})
		all := []*models.Mock{m1, m2, m3}
		inCust := dynamicval.NewKnownSet()
		inCust.AddInbound("cust-a")
		inCust.AddInbound("cust-b")
		inCust.Freeze()
		db := &clockMockStore{
			fakeDeliveredStore: &fakeDeliveredStore{
				fakes:    df,
				ownMock:  map[string]bool{"lat-1": true, "lat-2": true, "lat-3": true},
				usedMock: map[string]bool{},
				inbound:  inCust,
			},
			now: liveNow,
		}
		lk := buildLookup(all)

		liveA := []ClearIDEntry{
			{Field: "customer_id", Value: "cust-a"},
			{Field: "username", Value: "fake.alice"},
			{Field: "latency_ms", Value: "3"},
		}
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, liveA, all, lk, extractMeta); !ok || got != m1 {
			t.Fatalf("measured latency_ms=3 for cust-a must serve lat-1, got (%v, %v)", got, ok)
		}

		liveC := []ClearIDEntry{
			{Field: "customer_id", Value: "cust-c"},
			{Field: "username", Value: "fake.alice"},
			{Field: "latency_ms", Value: "3"},
		}
		if gotC, okC := SelectOwnMaskedShapeFallbackWithLookup(db, liveC, all, lk, extractMeta); okC || gotC != nil {
			t.Fatalf("never-recorded cust-c beside latency_ms=3 must still refuse, got (%v, %v)", gotC, okC)
		}
	})

	// 3. Repeating customer UUIDs [uuidA, uuidA, uuidB] -> never-recorded uuidC
	// MUST STILL REFUSE (UUIDs are never exempted by clock/measured skip).
	t.Run("repeating_customer_uuid_still_refused", func(t *testing.T) {
		const uuidA = "11111111-1111-4111-8111-111111111111"
		const uuidB = "22222222-2222-4222-8222-222222222222"
		const uuidC = "33333333-3333-4333-8333-333333333333"
		m1 := makeTimedPOST("u-1", recAt, map[string]string{"customer_id": uuidA, "username": "realalice"})
		m2 := makeTimedPOST("u-2", recAt, map[string]string{"customer_id": uuidA, "username": "realalice"})
		m3 := makeTimedPOST("u-3", recAt, map[string]string{"customer_id": uuidB, "username": "realbob"})
		all := []*models.Mock{m1, m2, m3}
		inUUID := dynamicval.NewKnownSet()
		inUUID.AddInbound(uuidA)
		inUUID.AddInbound(uuidB)
		inUUID.Freeze()
		db := &clockMockStore{
			fakeDeliveredStore: &fakeDeliveredStore{
				fakes:    df,
				ownMock:  map[string]bool{"u-1": true, "u-2": true, "u-3": true},
				usedMock: map[string]bool{},
				inbound:  inUUID,
			},
			now: liveNow,
		}
		lk := buildLookup(all)

		liveC := []ClearIDEntry{
			{Field: "customer_id", Value: uuidC},
			{Field: "username", Value: "fake.alice"},
		}
		if gotC, okC := SelectOwnMaskedShapeFallbackWithLookup(db, liveC, all, lk, extractMeta); okC || gotC != nil {
			t.Fatalf("never-recorded customer UUID on repeating [uuidA,uuidA,uuidB] must still refuse, got (%v, %v)", gotC, okC)
		}
	})
}

type windowOwnedRecordedSetStore struct {
	*recordedSetTestStore
	ownerByMock map[string]models.TestWindow
}

func (s *windowOwnedRecordedSetStore) OwnerTestWindow(t time.Time) (models.TestWindow, bool, bool) {
	for _, w := range s.ownerByMock {
		if !w.Start.IsZero() && !w.End.IsZero() && !t.Before(w.Start) && !t.After(w.End) {
			return w, true, true
		}
	}
	return models.TestWindow{}, false, true
}

func (s *windowOwnedRecordedSetStore) OwnerTestWindowSpan(start, end time.Time) (models.TestWindow, bool) {
	for _, w := range s.ownerByMock {
		if !w.Start.IsZero() && !w.End.IsZero() && !start.Before(w.Start) && !end.After(w.End) {
			return w, true
		}
	}
	return models.TestWindow{}, false
}

func (s *windowOwnedRecordedSetStore) EdgeOwnerWindow(m *models.Mock) (models.TestWindow, bool) {
	if m == nil {
		return models.TestWindow{}, false
	}
	w, ok := s.ownerByMock[m.Name]
	return w, ok
}

func TestSelectOwnMaskedShapeFallback_WantsAnswerSeparation(t *testing.T) {
	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("+15550006795")

	const (
		u1    = "11111111-1111-4111-8111-111111111111"
		u2    = "22222222-2222-4222-8222-222222222222"
		uLive = "99999999-9999-4999-8999-999999999999"
	)

	// 1. Memcached text noreply + answered pair writing the same request UUID
	// twice (set sms:4 ... noreply followed by set sms:4 ...) MUST stay in
	// separate shape keys so neither side looks repeated.
	t.Run("memcached_text_noreply_vs_reply_do_not_mix", func(t *testing.T) {
		mkMC := func(name, reqID string, noreply bool) *models.Mock {
			body := `{"last4":"6761","request_id":"` + reqID + `","verified":"true"}`
			hdr := "set sms:4 0 0 67"
			if noreply {
				hdr += " noreply"
			}
			return &models.Mock{
				Name: name,
				Kind: models.Kind("Memcached"),
				Spec: models.MockSpec{
					GenericRequests: []models.Payload{{
						Message: []models.OutputBinary{{
							Type: "utf-8",
							Data: hdr + "\r\n" + body + "\r\n",
						}},
					}},
					Metadata: map[string]string{"req_id": reqID, "last4": "6761"},
				},
			}
		}
		mNoRep1 := mkMC("mc-nr-1", u1, true)
		mRep1 := mkMC("mc-rep-1", u1, false)
		mNoRep2 := mkMC("mc-nr-2", u2, true)
		mRep2 := mkMC("mc-rep-2", u2, false)
		all := []*models.Mock{mNoRep1, mRep1, mNoRep2, mRep2}
		extract := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{
				{Field: "last4", Value: m.Spec.Metadata["last4"]},
				{Field: "request_id", Value: m.Spec.Metadata["req_id"]},
			}
		}
		lk := func(field, val string) bool {
			return (field == "last4" && val == "6761") || (field == "request_id" && (val == u1 || val == u2))
		}
		live := []ClearIDEntry{
			{Field: "last4", Value: "6795"},
			{Field: "request_id", Value: uLive},
		}

		// Both whole-shape RecordedSet path and in-memory OwnedRecordings path
		// (after noreply-1 is already consumed) must serve reply-1 and reply-2.
		for _, useSet := range []bool{true, false} {
			ownMap := map[string]bool{mNoRep1.Name: true, mRep1.Name: true, mNoRep2.Name: true, mRep2.Name: true}
			usedMap := map[string]bool{mNoRep1.Name: true}
			var db MockMemDb
			if useSet {
				db = &recordedSetTestStore{
					fakes:      df,
					setGen:     1,
					allMocks:   all,
					owned:      all,
					ownMock:    ownMap,
					usedMock:   usedMap,
					rangeWhole: true,
				}
			} else {
				db = &recordedSetTestStore{
					fakes:      df,
					setGen:     0,
					allMocks:   all,
					owned:      all,
					ownMock:    ownMap,
					usedMock:   usedMap,
					rangeWhole: false,
				}
			}
			got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, live, []*models.Mock{mRep1, mRep2}, lk, extract)
			if !ok || got != mRep1 {
				t.Fatalf("useSet=%v: Memcached reply write after noreply with same UUID must serve mc-rep-1, got (%v, %v)", useSet, got, ok)
			}
		}
	})

	// 2. MongoDB OP_MSG w:0 (moreToCome / writeConcern w:0) vs acknowledged w:1
	// writing the same request UUID MUST stay in separate shape keys.
	t.Run("mongodb_w0_vs_acked_do_not_mix", func(t *testing.T) {
		mkMongo := func(name, reqID string, w0 bool) *models.Mock {
			flagBits := 0
			sec := `{"update":"counters","updates":[{"q":{"_id":"sms"},"u":{"$push":{"req_id":"` + reqID + `"}}}],"writeConcern":{"w":1}}`
			if w0 {
				flagBits = 2
				sec = `{"update":"counters","updates":[{"q":{"_id":"sms"},"u":{"$push":{"req_id":"` + reqID + `"}}}],"writeConcern":{"w":0}}`
			}
			return &models.Mock{
				Name: name,
				Kind: models.Mongo,
				Spec: models.MockSpec{
					MongoRequests: []models.MongoRequest{{
						Message: &models.MongoOpMessage{
							FlagBits: flagBits,
							Sections: []string{sec},
						},
					}},
					Metadata: map[string]string{
						"operation":  "update",
						"collection": "counters",
						"req_id":     reqID,
					},
				},
			}
		}
		mW0_1 := mkMongo("mg-w0-1", u1, true)
		mW1_1 := mkMongo("mg-w1-1", u1, false)
		mW0_2 := mkMongo("mg-w0-2", u2, true)
		mW1_2 := mkMongo("mg-w1-2", u2, false)
		all := []*models.Mock{mW0_1, mW1_1, mW0_2, mW1_2}
		extract := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{{Field: "request_id", Value: m.Spec.Metadata["req_id"]}}
		}
		lk := func(field, val string) bool { return field == "request_id" && (val == u1 || val == u2) }
		db := &recordedSetTestStore{
			fakes:      df,
			setGen:     2,
			allMocks:   all,
			owned:      all,
			ownMock:    map[string]bool{mW0_1.Name: true, mW1_1.Name: true, mW0_2.Name: true, mW1_2.Name: true},
			usedMock:   map[string]bool{mW0_1.Name: true},
			rangeWhole: true,
		}
		got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, []ClearIDEntry{{Field: "request_id", Value: uLive}}, []*models.Mock{mW1_1, mW1_2}, lk, extract)
		if !ok || got != mW1_1 {
			t.Fatalf("MongoDB acked write after w:0 write with same UUID must serve mg-w1-1, got (%v, %v)", got, ok)
		}
	})

	// 3. Kafka Produce acks=0 vs acks=1 writing the same request UUID MUST stay
	// in separate shape keys.
	t.Run("kafka_acks0_vs_acks1_do_not_mix", func(t *testing.T) {
		mkKafka := func(name, reqID string, acks0 bool) *models.Mock {
			acks := "1"
			if acks0 {
				acks = "0"
			}
			frame := `{"apiKeyName":"Produce","body":{"acks":` + acks + `,"topics":[{"name":"sms"}]}}`
			return &models.Mock{
				Name: name,
				Kind: models.KAFKA,
				Spec: models.MockSpec{
					GenericRequests: []models.Payload{{
						Message: []models.OutputBinary{{Type: "utf-8", Data: frame}},
					}},
					Metadata: map[string]string{
						"operation": "Produce",
						"topic":     "sms",
						"req_id":    reqID,
					},
				},
			}
		}
		mA0_1 := mkKafka("kf-a0-1", u1, true)
		mA1_1 := mkKafka("kf-a1-1", u1, false)
		mA0_2 := mkKafka("kf-a0-2", u2, true)
		mA1_2 := mkKafka("kf-a1-2", u2, false)
		all := []*models.Mock{mA0_1, mA1_1, mA0_2, mA1_2}
		extract := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{{Field: "request_id", Value: m.Spec.Metadata["req_id"]}}
		}
		lk := func(field, val string) bool { return field == "request_id" && (val == u1 || val == u2) }
		db := &recordedSetTestStore{
			fakes:      df,
			setGen:     3,
			allMocks:   all,
			owned:      all,
			ownMock:    map[string]bool{mA0_1.Name: true, mA1_1.Name: true, mA0_2.Name: true, mA1_2.Name: true},
			usedMock:   map[string]bool{mA0_1.Name: true},
			rangeWhole: true,
		}
		got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, []ClearIDEntry{{Field: "request_id", Value: uLive}}, []*models.Mock{mA1_1, mA1_2}, lk, extract)
		if !ok || got != mA1_1 {
			t.Fatalf("Kafka acks=1 Produce after acks=0 Produce with same UUID must serve kf-a1-1, got (%v, %v)", got, ok)
		}
	})

	// 4. Genuine repeating customer on the reply side MUST STILL REFUSE.
	t.Run("memcached_reply_repeating_customer_still_refused", func(t *testing.T) {
		mkMC := func(name, cust string, noreply bool) *models.Mock {
			hdr := "set sms:4 0 0 67"
			if noreply {
				hdr += " noreply"
			}
			return &models.Mock{
				Name: name,
				Kind: models.Kind("Memcached"),
				Spec: models.MockSpec{
					GenericRequests: []models.Payload{{
						Message: []models.OutputBinary{{Type: "utf-8", Data: hdr + "\r\n{\"customer\":\"" + cust + "\"}\r\n"}},
					}},
					Metadata: map[string]string{"customer": cust},
				},
			}
		}
		t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
		m0 := mkMC("mc-c-0", "cust-a", false)
		m0.Spec.ReqTimestampMock = t0.Add(-time.Minute)
		m1 := mkMC("mc-c-1", "cust-a", false)
		m1.Spec.ReqTimestampMock = t0
		m2 := mkMC("mc-c-2", "cust-a", false)
		m2.Spec.ReqTimestampMock = t0.Add(time.Second)
		m2.Spec.GenericRequests[0].Message[0].Data += "#2"
		m3 := mkMC("mc-c-3", "cust-b", false)
		m3.Spec.ReqTimestampMock = t0.Add(2 * time.Second)
		open := []*models.Mock{m1, m2, m3}
		all := []*models.Mock{m0, m1, m2, m3}
		extract := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{{Field: "customer", Value: m.Spec.Metadata["customer"]}}
		}
		lk := func(field, val string) bool { return field == "customer" && (val == "cust-a" || val == "cust-b") }
		db := &recordedSetTestStore{
			fakes:      df,
			setGen:     4,
			allMocks:   all,
			owned:      open,
			ownMock:    map[string]bool{m1.Name: true, m2.Name: true, m3.Name: true},
			usedMock:   map[string]bool{},
			rangeWhole: true,
		}
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, []ClearIDEntry{{Field: "customer", Value: "cust-never"}}, open, lk, extract); ok || got != nil {
			t.Fatalf("repeating customer on Memcached reply shape must still refuse, got (%v, %v)", got, ok)
		}
	})
}

func TestSelectOwnMaskedShapeFallback_SameTestAppIDPairCountedOnce(t *testing.T) {
	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("fake.user@example.org")

	t0 := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)
	mkEvent := func(name, reqID string, at time.Time) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				HTTPReq:          &models.HTTPReq{Method: models.Method("POST"), URL: "http://svc/events"},
				Metadata:         map[string]string{"req_id": reqID},
			},
		}
	}
	extract := func(m *models.Mock) []ClearIDEntry {
		return []ClearIDEntry{{Field: "req_id", Value: m.Spec.Metadata["req_id"]}}
	}

	const (
		p1    = "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c51"
		p2    = "b2c3d4e5-f6a7-4b8c-9d0e-1f2a3b4c5d62"
		u1    = "c3d4e5f6-a7b8-4c9d-8e0f-2a3b4c5d6e73"
		u2    = "d4e5f6a7-b8c9-4d0e-9f1a-3b4c5d6e7f84"
		u3a   = "e5f6a7b8-c9d0-4e1f-8a2b-4c5d6e7f8a95"
		u3b   = "f6a7b8c9-d0e1-4f2a-9b3c-5d6e7f8a9b06"
		uLive = "9a8b7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c67"
	)

	// 1. Two tests each write ONE UUID twice ([u1, u1] in tc-1, [u2, u2] in tc-2),
	// pauses write distinct UUIDs ([p1, p2]), and tc-3 writes distinct UUIDs
	// ([u3a, u3b]). Counting each same-test single-UUID pair as one keeps the
	// whole shape non-repeating so tc-3 (and tc-1) serve new live UUIDs.
	t.Run("two_tests_writing_one_uuid_twice_do_not_refuse_new_uuid", func(t *testing.T) {
		mP1 := mkEvent("pause-1", p1, t0)
		mP2 := mkEvent("pause-2", p2, t0.Add(time.Second))
		mT1a := mkEvent("t1-a", u1, t0.Add(10*time.Second))
		mT1b := mkEvent("t1-b", u1, t0.Add(11*time.Second))
		mT2a := mkEvent("t2-a", u2, t0.Add(20*time.Second))
		mT2b := mkEvent("t2-b", u2, t0.Add(21*time.Second))
		mT3a := mkEvent("t3-a", u3a, t0.Add(30*time.Second))
		mT3b := mkEvent("t3-b", u3b, t0.Add(31*time.Second))
		all := []*models.Mock{mP1, mP2, mT1a, mT1b, mT2a, mT2b, mT3a, mT3b}

		w1 := models.TestWindow{TestCase: "tc-1", Start: t0.Add(9 * time.Second), End: t0.Add(15 * time.Second)}
		w2 := models.TestWindow{TestCase: "tc-2", Start: t0.Add(19 * time.Second), End: t0.Add(25 * time.Second)}
		w3 := models.TestWindow{TestCase: "tc-3", Start: t0.Add(29 * time.Second), End: t0.Add(35 * time.Second)}
		ownerByMock := map[string]models.TestWindow{
			mT1a.Name: w1, mT1b.Name: w1,
			mT2a.Name: w2, mT2b.Name: w2,
			mT3a.Name: w3, mT3b.Name: w3,
		}
		base := &recordedSetTestStore{
			fakes:       df,
			setGen:      10,
			allMocks:    all,
			owned:       []*models.Mock{mT3a, mT3b},
			ownMock:     map[string]bool{mT3a.Name: true, mT3b.Name: true},
			outsideMock: map[string]bool{mP1.Name: true, mP2.Name: true},
			usedMock:    map[string]bool{},
			rangeWhole:  true,
		}
		db := &windowOwnedRecordedSetStore{recordedSetTestStore: base, ownerByMock: ownerByMock}
		lk := func(field, val string) bool {
			return field == "req_id" && (val == p1 || val == p2 || val == u1 || val == u2 || val == u3a || val == u3b)
		}
		live := []ClearIDEntry{
			{Field: "email_user", Value: "fake.user"},
			{Field: "req_id", Value: uLive},
		}
		got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, live, []*models.Mock{mT3a, mT3b}, lk, extract)
		if !ok || got != mT3a {
			t.Fatalf("new live UUID in tc-3 must be allowed when tc-1/tc-2 only repeat one UUID within each test, got (%v, %v)", got, ok)
		}
	})

	// 2. A UUID coming from the test's inbound request (Step 1 origin) refuses a
	// non-counterpart live UUID, while an app-made bare UUID (origin NO) serves.
	t.Run("cross_test_repeating_uuid_origin_refused_app_made_served", func(t *testing.T) {
		mT1 := mkEvent("t1-u1", u1, t0.Add(10*time.Second))
		mT2 := mkEvent("t2-u1", u1, t0.Add(20*time.Second))
		mT3 := mkEvent("t3-u2", u2, t0.Add(30*time.Second))
		all := []*models.Mock{mT1, mT2, mT3}
		w1 := models.TestWindow{TestCase: "tc-1", Start: t0.Add(9 * time.Second), End: t0.Add(15 * time.Second)}
		w2 := models.TestWindow{TestCase: "tc-2", Start: t0.Add(19 * time.Second), End: t0.Add(25 * time.Second)}
		w3 := models.TestWindow{TestCase: "tc-3", Start: t0.Add(29 * time.Second), End: t0.Add(35 * time.Second)}
		inU2 := dynamicval.NewKnownSet()
		inU2.AddInbound(u2)
		inU2.Freeze()
		base := &recordedSetTestStore{
			fakes:      df,
			setGen:     11,
			allMocks:   all,
			owned:      []*models.Mock{mT3},
			ownMock:    map[string]bool{mT3.Name: true},
			usedMock:   map[string]bool{},
			rangeWhole: true,
			inbound:    inU2,
		}
		db := &windowOwnedRecordedSetStore{
			recordedSetTestStore: base,
			ownerByMock:          map[string]models.TestWindow{mT1.Name: w1, mT2.Name: w2, mT3.Name: w3},
		}
		lk := func(field, val string) bool { return field == "req_id" && (val == u1 || val == u2) }
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, []ClearIDEntry{{Field: "req_id", Value: uLive}}, []*models.Mock{mT3}, lk, extract); ok || got != nil {
			t.Fatalf("inbound-origin UUID u2 in tc-3 must refuse non-counterpart uLive, got (%v, %v)", got, ok)
		}
		// Without inbound origin, bare app-made UUID serves own unused recording.
		base.inbound = nil
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, []ClearIDEntry{{Field: "req_id", Value: uLive}}, []*models.Mock{mT3}, lk, extract); !ok || got != mT3 {
			t.Fatalf("app-made bare UUID (origin=NO) must serve mT3, got (%v, %v)", got, ok)
		}
	})

	// 3. A test containing repeating non-UUID customer codes [cust-a, cust-a, cust-b]
	// with an earlier test holding cust-a MUST STILL REFUSE never-recorded cust-c.
	t.Run("same_test_multi_customer_with_repeat_and_earlier_test_still_refused", func(t *testing.T) {
		m0 := mkEvent("t0-a", "cust-a", t0)
		m1 := mkEvent("t1-1", "cust-a", t0.Add(10*time.Second))
		m2 := mkEvent("t1-2", "cust-a", t0.Add(11*time.Second))
		m2.Spec.HTTPReq.Header = map[string]string{"X-Call-Seq": "2"}
		m3 := mkEvent("t1-3", "cust-b", t0.Add(12*time.Second))
		open := []*models.Mock{m1, m2, m3}
		all := []*models.Mock{m0, m1, m2, m3}
		w1 := models.TestWindow{TestCase: "tc-1", Start: t0.Add(9 * time.Second), End: t0.Add(15 * time.Second)}
		base := &recordedSetTestStore{
			fakes:      df,
			setGen:     12,
			allMocks:   all,
			owned:      open,
			ownMock:    map[string]bool{m1.Name: true, m2.Name: true, m3.Name: true},
			usedMock:   map[string]bool{},
			rangeWhole: true,
		}
		db := &windowOwnedRecordedSetStore{
			recordedSetTestStore: base,
			ownerByMock:          map[string]models.TestWindow{m1.Name: w1, m2.Name: w1, m3.Name: w1},
		}
		lk := func(field, val string) bool { return field == "req_id" && (val == "cust-a" || val == "cust-b") }
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, []ClearIDEntry{{Field: "req_id", Value: "cust-c"}}, open, lk, extract); ok || got != nil {
			t.Fatalf("open test with [cust-a,cust-a,cust-b] and earlier cust-a must refuse cust-c, got (%v, %v)", got, ok)
		}
	})
}

func TestGenericBase64TextShape_RefusesFieldAndNeverMixesBinary(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	mkGenMock := func(name string, kind models.Kind, typ string, raw string, encodeB64 bool, ts time.Time) *models.Mock {
		data := raw
		if encodeB64 {
			data = base64.StdEncoding.EncodeToString([]byte(raw))
		}
		return &models.Mock{
			Kind: kind,
			Name: name,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				GenericRequests: []models.Payload{
					{
						Origin: models.FromClient,
						Message: []models.OutputBinary{
							{Type: typ, Data: data},
						},
					},
				},
				GenericResponses: []models.Payload{
					{
						Origin: models.FromServer,
						Message: []models.OutputBinary{
							{Type: typ, Data: data},
						},
					},
				},
			},
		}
	}
	extractCust := func(m *models.Mock) []ClearIDEntry {
		if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericRequests[0].Message) == 0 {
			return nil
		}
		msg := m.Spec.GenericRequests[0].Message[0]
		s := msg.Data
		if msg.Type == "base64" || msg.Type == "aerospike-frame" {
			dec, err := base64.StdEncoding.DecodeString(msg.Data)
			if err != nil {
				return nil
			}
			s = string(dec)
		}
		for _, cand := range []string{"cust-a", "cust-b", "cust-c"} {
			for i := 0; i+len(cand) <= len(s); i++ {
				if s[i:i+len(cand)] == cand {
					return []ClearIDEntry{{Field: "customer", Value: cand}}
				}
			}
		}
		return nil
	}

	mkDB := func(gen uint64, m0, m1a, m1b, m2 *models.Mock) (MockMemDb, []*models.Mock) {
		w0 := models.TestWindow{TestCase: "tc-0", Start: t0.Add(-time.Second), End: t0.Add(5 * time.Second)}
		w1 := models.TestWindow{TestCase: "tc-1", Start: t0.Add(9 * time.Second), End: t0.Add(20 * time.Second)}
		open := []*models.Mock{m1a, m1b, m2}
		all := []*models.Mock{m0, m1a, m1b, m2}
		return &windowOwnedRecordedSetStore{
			recordedSetTestStore: &recordedSetTestStore{
				setGen:     gen,
				allMocks:   all,
				owned:      open,
				ownMock:    map[string]bool{m1a.Name: true, m1b.Name: true, m2.Name: true},
				rangeWhole: true,
			},
			ownerByMock: map[string]models.TestWindow{
				m0.Name:  w0,
				m1a.Name: w1,
				m1b.Name: w1,
				m2.Name:  w1,
			},
		}, all
	}

	t.Run("base64_json_refuses_never_recorded_customer", func(t *testing.T) {
		m0 := mkGenMock("g-json-0", models.GENERIC, "base64", `{"customer":"cust-a","phone":"555-0001"}`, true, t0)
		m1a := mkGenMock("g-json-1a", models.GENERIC, "base64", `{"customer":"cust-a","phone":"555-0100"}`, true, t0.Add(10*time.Second))
		m1b := mkGenMock("g-json-1b", models.GENERIC, "base64", `{"customer":"cust-a","phone":"555-0101"}`, true, t0.Add(11*time.Second))
		m2 := mkGenMock("g-json-2", models.GENERIC, "base64", `{"customer":"cust-b","phone":"555-0200"}`, true, t0.Add(12*time.Second))
		db, all := mkDB(101, m0, m1a, m1b, m2)
		r5 := NewLearnedMarkRule5Lookup(db, models.GENERIC, all, extractCust, nil, nil)
		if !r5.RefusesField(m2, "customer", "cust-b", "cust-c") {
			t.Fatalf("base64-encoded Generic JSON must share shape and refuse never-recorded customer cust-c")
		}
		if r5.RefusesField(m2, "customer", "cust-b", "cust-b") {
			t.Fatalf("equal recorded customer cust-b must not be refused")
		}
	})

	t.Run("base64_and_string_kv_text_share_shape_across_customers", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			typ       string
			encodeB64 bool
			gen       uint64
		}{
			{"base64", "base64", true, 102},
			{"string", "string", false, 103},
		} {
			t.Run(tc.name, func(t *testing.T) {
				m0 := mkGenMock("g-txt-0", models.GENERIC, tc.typ, "NOTIFY customer=cust-a phone=555-0001\n", tc.encodeB64, t0)
				m1a := mkGenMock("g-txt-1a", models.GENERIC, tc.typ, "NOTIFY customer=cust-a phone=555-0100\n", tc.encodeB64, t0.Add(10*time.Second))
				m1b := mkGenMock("g-txt-1b", models.GENERIC, tc.typ, "NOTIFY customer=cust-a phone=555-0101\n", tc.encodeB64, t0.Add(11*time.Second))
				m2 := mkGenMock("g-txt-2", models.GENERIC, tc.typ, "NOTIFY customer=cust-b phone=555-0200\n", tc.encodeB64, t0.Add(12*time.Second))
				db, all := mkDB(tc.gen, m0, m1a, m1b, m2)
				r5 := NewLearnedMarkRule5Lookup(db, models.GENERIC, all, extractCust, nil, nil)
				if !r5.RefusesField(m2, "customer", "cust-b", "cust-c") {
					t.Fatalf("%s key=value Generic text must share shape and refuse never-recorded customer cust-c", tc.name)
				}
			})
		}
	})

	t.Run("aerospike_frame_base64_json_shares_shape", func(t *testing.T) {
		m0 := mkGenMock("as-0", models.GENERIC, "aerospike-frame", `{"op":"get","customer":"cust-a","seq":0}`, true, t0)
		m1a := mkGenMock("as-1a", models.GENERIC, "aerospike-frame", `{"op":"get","customer":"cust-a","seq":1}`, true, t0.Add(10*time.Second))
		m1b := mkGenMock("as-1b", models.GENERIC, "aerospike-frame", `{"op":"get","customer":"cust-a","seq":2}`, true, t0.Add(11*time.Second))
		m2 := mkGenMock("as-2", models.GENERIC, "aerospike-frame", `{"op":"get","customer":"cust-b","seq":3}`, true, t0.Add(12*time.Second))
		db, all := mkDB(104, m0, m1a, m1b, m2)
		r5 := NewLearnedMarkRule5Lookup(db, models.GENERIC, all, extractCust, nil, nil)
		if !r5.RefusesField(m2, "customer", "cust-b", "cust-c") {
			t.Fatalf("aerospike-frame base64 JSON must share shape and refuse never-recorded customer cust-c")
		}
	})

	t.Run("distinct_static_second_verb_stays_distinct_and_binary_stays_unmixed", func(t *testing.T) {
		mSMS := mkGenMock("g-sms", models.GENERIC, "base64", `WRITE sms {"customer":"cust-a"}`, true, t0)
		mEmail := mkGenMock("g-email", models.GENERIC, "base64", `WRITE email {"customer":"cust-b"}`, true, t0.Add(time.Second))
		shSMS, okSMS := extractGenericOrWireDiscriminator(mSMS, extractCust(mSMS))
		shEmail, okEmail := extractGenericOrWireDiscriminator(mEmail, extractCust(mEmail))
		if !okSMS || !okEmail || shSMS == shEmail {
			t.Fatalf("distinct verbs must keep distinct shapes: sms=(%q,%v) email=(%q,%v)", shSMS, okSMS, shEmail, okEmail)
		}

		// Opaque binary payload with NUL/control bytes must remain unmixed.
		mBin := mkGenMock("g-bin", models.GENERIC, "base64", "\x00\x01\x02\x03cust-a", true, t0)
		if shBin, okBin := extractGenericOrWireDiscriminator(mBin, nil); okBin || shBin != "" {
			t.Fatalf("opaque binary Generic payload must stay unmixed, got (%q, %v)", shBin, okBin)
		}
	})
}

func TestCaseDOrdinaryJudge_OwnIDAndPlainNumberException(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	mkHTTP := func(name, body string, md map[string]string, noise []string, reqBodyNoise map[string][]string, ts time.Time) *models.Mock {
		return &models.Mock{
			Name:  name,
			Kind:  models.HTTP,
			Noise: noise,
			Spec: models.MockSpec{
				Metadata:         md,
				ReqBodyNoise:     reqBodyNoise,
				ReqTimestampMock: ts,
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://svc.local/events",
					Body:   body,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Body:       fmt.Sprintf(`{"served":"%s"}`, name),
				},
			},
		}
	}
	extractKV := func(m *models.Mock) []ClearIDEntry {
		if m == nil || m.Spec.HTTPReq == nil {
			return nil
		}
		var out []ClearIDEntry
		// Simple k=v;k=v format for deterministic, zero-import extraction.
		s := m.Spec.HTTPReq.Body
		start := 0
		for i := 0; i <= len(s); i++ {
			if i == len(s) || s[i] == ';' {
				part := s[start:i]
				start = i + 1
				for j := 0; j < len(part); j++ {
					if part[j] == '=' {
						k, v := part[:j], part[j+1:]
						if k != "" && v != "" {
							out = append(out, ClearIDEntry{Field: "body." + k, Value: v})
						}
						break
					}
				}
			}
		}
		return out
	}

	// 1. RED-BEFORE (ownid- test 10): 5 own rows holding ONE unmasked customer
	// "own-m" alongside a masked phone + derived last4. Stranger "fresh-m"
	// must be refused 6/6 (0 own rows consumed); real customer "own-m" (sending
	// REAL phone different from MASKED recorded phone + derived last4) gets 5/5!
	t.Run("ownid_test10_stranger_refused_and_real_customer_with_real_phone_served", func(t *testing.T) {
		df := mocknoise.NewDeliveredFakes()
		df.AddLiteral("555-0199-4321") // masked read phone -> "4321" is derived
		piiMD := map[string]string{
			"keployPII":       "v1:hmac",
			"keployPIIFields": "phone: request.body.phone",
			"keployPIINoise":  "1",
		}
		own := make([]*models.Mock, 5)
		ownMap := make(map[string]bool, 5)
		for i := 0; i < 5; i++ {
			m := mkHTTP(
				fmt.Sprintf("ownid-%d", i+1),
				fmt.Sprintf("customer=own-m;phone=555-0100-9999;last4=9999;seq=%d", i+1),
				piiMD,
				[]string{`^555-0100-9999$`},
				nil,
				t0.Add(time.Duration(i)*time.Second),
			)
			own[i] = m
			ownMap[m.Name] = true
		}
		db := &recordedSetTestStore{
			fakes:      df,
			setGen:     201,
			allMocks:   own,
			owned:      own,
			ownMock:    ownMap,
			usedMock:   map[string]bool{},
			rangeWhole: true,
		}
		isRec := func(field, val string) bool {
			return field == "body.customer" && val == "own-m"
		}
		// Stranger "fresh-m" 6 times: 6/6 refused, 0 own rows consumed.
		for i := 0; i < 6; i++ {
			got, ok := SelectOwnMaskedShapeFallbackWithLookup(
				db,
				[]ClearIDEntry{
					{Field: "body.customer", Value: "fresh-m"},
					{Field: "body.phone", Value: "999-888-7777"},
					{Field: "body.last4", Value: "4321"},
				},
				own, isRec, extractKV,
			)
			if ok || got != nil {
				t.Fatalf("stranger call %d must be refused, got (%v, %v)", i+1, got, ok)
			}
		}
		if len(db.usedMock) != 0 {
			t.Fatalf("stranger calls must consume 0 own rows, got %d", len(db.usedMock))
		}
		// Real customer "own-m" sending REAL phone (different from MASKED recorded phone)
		// + derived last4: 5/5 served in order with matching response bodies.
		for i := 0; i < 5; i++ {
			got, ok := SelectOwnMaskedShapeFallbackWithLookup(
				db,
				[]ClearIDEntry{
					{Field: "body.customer", Value: "own-m"},
					{Field: "body.phone", Value: "212-555-0142"}, // real live phone != masked 555-0100-9999
					{Field: "body.last4", Value: "4321"},
				},
				own, isRec, extractKV,
			)
			wantName := fmt.Sprintf("ownid-%d", i+1)
			wantBody := fmt.Sprintf(`{"served":"%s"}`, wantName)
			if !ok || got == nil || got.Name != wantName || got.Spec.HTTPResp.Body != wantBody {
				t.Fatalf("real customer call %d got (%v, %v), want %s body=%s", i+1, got, ok, wantName, wantBody)
			}
			db.usedMock[got.Name] = true
		}
	})

	// 2. Plain-number exception (ordclr- / ordten-): unmasked 10-digit order
	// number alongside derived last4 MUST stay served (goes to Steps 1 & 2,
	// never refused by ordinary judge Step 7).
	t.Run("plain_number_ordclr_stays_served_in_case_d", func(t *testing.T) {
		df := mocknoise.NewDeliveredFakes()
		df.AddLiteral("555-0199-4321")
		m1 := mkHTTP("ordclr-1", "order_no=5000010001;last4=9999", nil, nil, nil, t0)
		m2 := mkHTTP("ordclr-2", "order_no=5000010001;last4=9999", nil, nil, nil, t0.Add(time.Second))
		own := []*models.Mock{m1, m2}
		db := &recordedSetTestStore{
			fakes:      df,
			setGen:     202,
			allMocks:   own,
			owned:      own,
			ownMock:    map[string]bool{m1.Name: true, m2.Name: true},
			usedMock:   map[string]bool{},
			rangeWhole: true,
		}
		isRec := func(field, val string) bool { return false }
		for i := 0; i < 2; i++ {
			got, ok := SelectOwnMaskedShapeFallbackWithLookup(
				db,
				[]ClearIDEntry{
					{Field: "body.order_no", Value: "5000099999"},
					{Field: "body.last4", Value: "4321"},
				},
				own, isRec, extractKV,
			)
			if !ok || got == nil {
				t.Fatalf("ordclr write %d: plain-number order_no must stay served, got refused", i+1)
			}
			db.usedMock[got.Name] = true
		}
	})

	// 3. Masked customer email (ownidmail-): recording holds MASKED email,
	// live sends REAL email -> 5/5 served (masked place skips ordinary judge).
	t.Run("masked_email_recorded_masked_live_real_five_served", func(t *testing.T) {
		df := mocknoise.NewDeliveredFakes()
		df.AddLiteral("555-0199-4321")
		mailMD := map[string]string{
			"keployPII":       "v1:hmac",
			"keployPIIFields": "email: request.body.email",
			"keployPIINoise":  "1",
		}
		own := make([]*models.Mock, 5)
		ownMap := make(map[string]bool, 5)
		for i := 0; i < 5; i++ {
			m := mkHTTP(
				fmt.Sprintf("mail-%d", i+1),
				"email=fake.alice@example.test;last4=9999",
				mailMD,
				[]string{`^fake\.alice@example\.test$`},
				nil,
				t0.Add(time.Duration(i)*time.Second),
			)
			own[i] = m
			ownMap[m.Name] = true
		}
		db := &recordedSetTestStore{
			fakes:      df,
			setGen:     203,
			allMocks:   own,
			owned:      own,
			ownMock:    ownMap,
			usedMock:   map[string]bool{},
			rangeWhole: true,
		}
		isRec := func(field, val string) bool { return false }
		for i := 0; i < 5; i++ {
			got, ok := SelectOwnMaskedShapeFallbackWithLookup(
				db,
				[]ClearIDEntry{
					{Field: "body.email", Value: "real.alice@acme.org"},
					{Field: "body.last4", Value: "4321"},
				},
				own, isRec, extractKV,
			)
			if !ok || got == nil || got.Name != fmt.Sprintf("mail-%d", i+1) {
				t.Fatalf("ownidmail call %d got (%v, %v), want mail-%d", i+1, got, ok, i+1)
			}
			db.usedMock[got.Name] = true
		}
	})

	// 4. Secret-only Noise (one3ktok-), learned mark (ReqBodyNoise),
	// numbered order (ordbatch-), and live UUID (ownsess-) all stay allowed.
	t.Run("secret_noise_learned_mark_ordbatch_and_uuid_stay_allowed", func(t *testing.T) {
		df := mocknoise.NewDeliveredFakes()
		df.AddLiteral("555-0199-4321")

		// Secret-only Noise on token field.
		mTok := mkHTTP("tok-1", "token=secret-tok-alpha;last4=9999", nil, []string{`^secret-tok-alpha$`}, nil, t0)
		dbTok := &recordedSetTestStore{
			fakes: df, setGen: 204, allMocks: []*models.Mock{mTok}, owned: []*models.Mock{mTok},
			ownMock: map[string]bool{mTok.Name: true}, usedMock: map[string]bool{}, rangeWhole: true,
		}
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(
			dbTok, []ClearIDEntry{{Field: "body.token", Value: "secret-tok-beta"}, {Field: "body.last4", Value: "4321"}},
			[]*models.Mock{mTok}, func(string, string) bool { return false }, extractKV,
		); !ok || got != mTok {
			t.Fatalf("secret-only Noise must stay allowed, got (%v, %v)", got, ok)
		}

		// Learned mark in ReqBodyNoise on customer field.
		mMark := mkHTTP("mark-1", "customer=own-m;last4=9999", nil, nil, map[string][]string{"body.customer": {}}, t0)
		dbMark := &recordedSetTestStore{
			fakes: df, setGen: 205, allMocks: []*models.Mock{mMark}, owned: []*models.Mock{mMark},
			ownMock: map[string]bool{mMark.Name: true}, usedMock: map[string]bool{}, rangeWhole: true,
		}
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(
			dbMark, []ClearIDEntry{{Field: "body.customer", Value: "fresh-m"}, {Field: "body.last4", Value: "4321"}},
			[]*models.Mock{mMark}, func(string, string) bool { return false }, extractKV,
		); !ok || got != mMark {
			t.Fatalf("learned-marked field must skip ordinary judge and stay allowed, got (%v, %v)", got, ok)
		}

		// Numbered order (ORD-2026-0001 -> ORD-2026-9999) + live UUID.
		mOrd := mkHTTP("ord-1", "order_no=ORD-2026-0001;sess=11111111-2222-4333-8444-555555555555;last4=9999", nil, nil, nil, t0)
		dbOrd := &recordedSetTestStore{
			fakes: df, setGen: 206, allMocks: []*models.Mock{mOrd}, owned: []*models.Mock{mOrd},
			ownMock: map[string]bool{mOrd.Name: true}, usedMock: map[string]bool{}, rangeWhole: true,
		}
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(
			dbOrd,
			[]ClearIDEntry{
				{Field: "body.order_no", Value: "ORD-2026-9999"},
				{Field: "body.sess", Value: "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"},
				{Field: "body.last4", Value: "4321"},
			},
			[]*models.Mock{mOrd}, func(string, string) bool { return false }, extractKV,
		); !ok || got != mOrd {
			t.Fatalf("ordbatch + live UUID must stay allowed, got (%v, %v)", got, ok)
		}
	})
}

func TestCaseDOrdinaryJudge_ListFieldsEqualRemovalAndAllRemainingDifferent(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	mkListMock := func(name string, tags []string, md map[string]string, noise []string) *models.Mock {
		return &models.Mock{
			Name:  name,
			Kind:  models.HTTP,
			Noise: noise,
			Spec: models.MockSpec{
				ReqTimestampMock: t0,
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://127.0.0.1:8097/mandrill/send",
					Body:   strings.Join(tags, "|") + ";last4=9999",
				},
				Metadata: md,
			},
		}
	}
	extractList := func(m *models.Mock) []ClearIDEntry {
		if m == nil || m.Spec.HTTPReq == nil {
			return nil
		}
		parts := strings.Split(m.Spec.HTTPReq.Body, ";")
		var out []ClearIDEntry
		for _, tag := range strings.Split(parts[0], "|") {
			if tag != "" {
				out = append(out, ClearIDEntry{Field: "body.tags", Value: tag})
			}
		}
		out = append(out, ClearIDEntry{Field: "body.last4", Value: "9999"})
		return out
	}

	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("555-0199-4321")

	makeDB := func(gen uint64, m *models.Mock) (*recordedSetTestStore, func(string, string) bool) {
		recSet := make(map[string]bool)
		for _, e := range extractList(m) {
			recSet[e.Field+"="+e.Value] = true
		}
		db := &recordedSetTestStore{
			fakes:      df,
			setGen:     gen,
			allMocks:   []*models.Mock{m},
			owned:      []*models.Mock{m},
			ownMock:    map[string]bool{m.Name: true},
			usedMock:   map[string]bool{},
			rangeWhole: true,
		}
		isRec := func(field, val string) bool { return recSet[field+"="+val] }
		return db, isRec
	}

	// 1. Tags list: ["order-1001","order-paid"] -> ["order-4821","order-paid"] served.
	t.Run("tags_order_id_and_status_served", func(t *testing.T) {
		m := mkListMock("tags-1", []string{"order-1001", "order-paid"}, nil, nil)
		db, isRec := makeDB(301, m)
		got, ok := SelectOwnMaskedShapeFallbackWithLookup(
			db,
			[]ClearIDEntry{
				{Field: "body.tags", Value: "order-4821"},
				{Field: "body.tags", Value: "order-paid"},
				{Field: "body.last4", Value: "4321"},
			},
			[]*models.Mock{m}, isRec, extractList,
		)
		if !ok || got != m {
			t.Fatalf("tags list [order-1001,order-paid] -> [order-4821,order-paid] must be served, got (%v, %v)", got, ok)
		}
	})

	// 2. Weekday beside unchanged status: ["Wednesday","confirmed"] -> ["Saturday","confirmed"] served
	// when replayed on Saturday (3 days after the Wednesday recording).
	t.Run("weekday_and_status_same_served", func(t *testing.T) {
		m := mkListMock("wk-1", []string{"Wednesday", "confirmed"}, nil, nil)
		m.Spec.ReqTimestampMock = time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC) // Wednesday
		db, isRec := makeDB(302, m)
		db.appNow = time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC) // Saturday
		got, ok := SelectOwnMaskedShapeFallbackWithLookup(
			db,
			[]ClearIDEntry{
				{Field: "body.tags", Value: "Saturday"},
				{Field: "body.tags", Value: "confirmed"},
				{Field: "body.last4", Value: "4321"},
			},
			[]*models.Mock{m}, isRec, extractList,
		)
		if !ok || got != m {
			t.Fatalf("weekday list [Wednesday,confirmed] -> [Saturday,confirmed] must be served, got (%v, %v)", got, ok)
		}
	})

	// 3. Weekday beside changed status: ["Wednesday","confirmed"] -> ["Saturday","cancelled"] refused.
	t.Run("weekday_and_status_changed_refused", func(t *testing.T) {
		m := mkListMock("wk-2", []string{"Wednesday", "confirmed"}, nil, nil)
		db, isRec := makeDB(303, m)
		got, ok := SelectOwnMaskedShapeFallbackWithLookup(
			db,
			[]ClearIDEntry{
				{Field: "body.tags", Value: "Saturday"},
				{Field: "body.tags", Value: "cancelled"},
				{Field: "body.last4", Value: "4321"},
			},
			[]*models.Mock{m}, isRec, extractList,
		)
		if ok || got != nil {
			t.Fatalf("weekday list [Wednesday,confirmed] -> [Saturday,cancelled] must be refused, got (%v, %v)", got, ok)
		}
	})

	// 4. Masked name beside plain word: served both when plain word matches and when live sends only the name.
	t.Run("masked_name_beside_plain_word_served", func(t *testing.T) {
		piiMD := map[string]string{
			"keployPII":      "v1:hmac",
			"keployPIINoise": "1",
		}
		m1 := mkListMock("mask-list-1", []string{"Fake Alice", "confirmed"}, piiMD, []string{`^Fake Alice$`})
		db1, isRec1 := makeDB(304, m1)
		got1, ok1 := SelectOwnMaskedShapeFallbackWithLookup(
			db1,
			[]ClearIDEntry{
				{Field: "body.tags", Value: "Real Bob"},
				{Field: "body.tags", Value: "confirmed"},
				{Field: "body.last4", Value: "4321"},
			},
			[]*models.Mock{m1}, isRec1, extractList,
		)
		if !ok1 || got1 != m1 {
			t.Fatalf("masked name beside matching plain word must be served, got (%v, %v)", got1, ok1)
		}

		m2 := mkListMock("mask-list-2", []string{"Fake Alice", "confirmed"}, piiMD, []string{`^Fake Alice$`})
		db2, isRec2 := makeDB(305, m2)
		got2, ok2 := SelectOwnMaskedShapeFallbackWithLookup(
			db2,
			[]ClearIDEntry{
				{Field: "body.tags", Value: "Real Bob"},
				{Field: "body.last4", Value: "4321"},
			},
			[]*models.Mock{m2}, isRec2, extractList,
		)
		if !ok2 || got2 != m2 {
			t.Fatalf("masked remaining item beside plain word must not be refused by ordinary judge, got (%v, %v)", got2, ok2)
		}
	})

	// 5. Two plain words vs stranger: ["own-m","own-n"] -> ["fresh-m"] refused.
	t.Run("two_plain_words_stranger_refused", func(t *testing.T) {
		m := mkListMock("plain-list-1", []string{"own-m", "own-n"}, nil, nil)
		db, isRec := makeDB(306, m)
		got, ok := SelectOwnMaskedShapeFallbackWithLookup(
			db,
			[]ClearIDEntry{
				{Field: "body.tags", Value: "fresh-m"},
				{Field: "body.last4", Value: "4321"},
			},
			[]*models.Mock{m}, isRec, extractList,
		)
		if ok || got != nil {
			t.Fatalf("[own-m,own-n] -> [fresh-m] must be refused, got (%v, %v)", got, ok)
		}
	})
}

func TestStep2Lists_ExcludeLiveValuesInSameField_OpenTestAndPause(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	mkMock := func(name string, tags []string, status string, seq int, at time.Time, marks map[string][]string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://127.0.0.1:8097/mandrill/send",
					Header: map[string]string{"X-Seq": fmt.Sprintf("%d", seq)},
					Body:   strings.Join(tags, "|") + ";status=" + status + ";last4=9999",
				},
				ReqBodyNoise: marks,
			},
		}
	}
	extract := func(m *models.Mock) []ClearIDEntry {
		if m == nil || m.Spec.HTTPReq == nil {
			return nil
		}
		parts := strings.Split(m.Spec.HTTPReq.Body, ";")
		var out []ClearIDEntry
		for _, tag := range strings.Split(parts[0], "|") {
			if tag != "" {
				out = append(out, ClearIDEntry{Field: "body.tags", Value: tag})
			}
		}
		if len(parts) > 1 && strings.HasPrefix(parts[1], "status=") {
			if sv := strings.TrimPrefix(parts[1], "status="); sv != "" {
				out = append(out, ClearIDEntry{Field: "body.status", Value: sv})
			}
		}
		out = append(out, ClearIDEntry{Field: "body.last4", Value: "9999"})
		return out
	}

	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("555-0199-4321")

	tagMark := map[string][]string{"body.tags": {}}

	// Build a WindowSchedule with 4 tests (t1..t4) separated by pauses so both
	// open-test and pause Step 2 paths exercise real buckets and timestamps.
	w1 := models.TestWindow{TestCase: "tc-1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)}
	w2 := models.TestWindow{TestCase: "tc-2", Start: t0.Add(30 * time.Second), End: t0.Add(40 * time.Second)}
	w3 := models.TestWindow{TestCase: "tc-3", Start: t0.Add(50 * time.Second), End: t0.Add(60 * time.Second)}
	w4 := models.TestWindow{TestCase: "tc-4", Start: t0.Add(70 * time.Second), End: t0.Add(80 * time.Second)}
	sched := models.NewWindowSchedule([]models.TestWindow{w1, w2, w3, w4})

	makeOpenDB := func(gen uint64, all, own []*models.Mock, openStart time.Time) (*windowOwnedRecordedSetStore, func(string, string) bool) {
		ownMap := make(map[string]bool, len(own))
		ownerByMock := make(map[string]models.TestWindow, len(all))
		recSet := make(map[string]bool)
		for _, m := range own {
			ownMap[m.Name] = true
			ownerByMock[m.Name] = w3
		}
		for _, m := range all {
			if !ownMap[m.Name] {
				ownerByMock[m.Name] = w1
			}
			for _, e := range extract(m) {
				recSet[e.Field+"="+e.Value] = true
			}
		}
		base := &recordedSetTestStore{
			fakes:       df,
			setGen:      gen,
			allMocks:    all,
			owned:       own,
			ownMock:     ownMap,
			usedMock:    map[string]bool{},
			rangeWhole:  true,
			windowStart: openStart,
			sched:       sched,
		}
		db := &windowOwnedRecordedSetStore{recordedSetTestStore: base, ownerByMock: ownerByMock}
		return db, func(f, v string) bool { return recSet[f+"="+v] }
	}

	makePauseDB := func(gen uint64, all []*models.Mock) *recordedSetTestStore {
		outMap := make(map[string]bool, len(all))
		for _, m := range all {
			outMap[m.Name] = true
		}
		return &recordedSetTestStore{
			fakes:       df,
			setGen:      gen,
			allMocks:    all,
			outside:     true,
			outsideMock: outMap,
			usedMock:    map[string]bool{},
			rangeWhole:  true,
			sched:       sched,
		}
	}

	// Row 1: [cust-A, vip], [cust-B, vip], both customers repeat and stand earlier,
	// live [cust-C, vip] -> refused (open test AND pause).
	t.Run("open_test/cust_A_B_vip_repeat_earlier_live_cust_C_vip_refused", func(t *testing.T) {
		eA := mkMock("e-a", []string{"cust-A", "vip"}, "ok", 1, w1.Start.Add(time.Second), tagMark)
		eB := mkMock("e-b", []string{"cust-B", "vip"}, "ok", 2, w1.Start.Add(2*time.Second), tagMark)
		oA1 := mkMock("o-a1", []string{"cust-A", "vip"}, "ok", 3, w3.Start.Add(time.Second), tagMark)
		oA2 := mkMock("o-a2", []string{"cust-A", "vip"}, "ok", 4, w3.Start.Add(2*time.Second), tagMark)
		oB1 := mkMock("o-b1", []string{"cust-B", "vip"}, "ok", 5, w3.Start.Add(3*time.Second), tagMark)
		oB2 := mkMock("o-b2", []string{"cust-B", "vip"}, "ok", 6, w3.Start.Add(4*time.Second), tagMark)
		all := []*models.Mock{eA, eB, oA1, oA2, oB1, oB2}
		own := []*models.Mock{oA1, oA2, oB1, oB2}
		db, isRec := makeOpenDB(501, all, own, w3.Start)
		live := []ClearIDEntry{
			{Field: "body.tags", Value: "cust-C"},
			{Field: "body.tags", Value: "vip"},
			{Field: "body.status", Value: "ok"},
			{Field: "body.last4", Value: "4321"},
		}
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, live, own, isRec, extract); ok || got != nil {
			t.Fatalf("open test [cust-C,vip] must be refused, got (%v, %v)", got, ok)
		}
		rule5 := NewLearnedMarkRule5Lookup(db, models.HTTP, own, extract, df, nil)
		rule5.SetLiveEntries(live)
		if !rule5.RefusesField(oA1, "body.tags", "cust-A", "cust-C") {
			t.Fatalf("open test Step 2 RefusesField(cust-A -> cust-C) = false, want true")
		}
	})

	t.Run("pause/cust_A_B_vip_repeat_earlier_live_cust_C_vip_refused", func(t *testing.T) {
		p1 := mkMock("p1", []string{"cust-A", "vip"}, "ok", 1, t0.Add(1*time.Second), tagMark)
		p2 := mkMock("p2", []string{"cust-B", "vip"}, "ok", 2, t0.Add(22*time.Second), tagMark)
		p3 := mkMock("p3", []string{"cust-A", "vip"}, "ok", 3, t0.Add(42*time.Second), tagMark)
		p4 := mkMock("p4", []string{"cust-B", "vip"}, "ok", 4, t0.Add(62*time.Second), tagMark)
		all := []*models.Mock{p1, p2, p3, p4}
		db := makePauseDB(502, all)
		live := []ClearIDEntry{
			{Field: "body.tags", Value: "cust-C"},
			{Field: "body.tags", Value: "vip"},
			{Field: "body.status", Value: "ok"},
			{Field: "body.last4", Value: "4321"},
		}
		rule5 := NewLearnedMarkRule5Lookup(db, models.HTTP, all, extract, df, nil)
		rule5.SetLiveEntries(live)
		if !rule5.RefusesField(p1, "body.tags", "cust-A", "cust-C") {
			t.Fatalf("pause Step 2 RefusesField([cust-C,vip]) = false, want true")
		}
	})

	// Row 2: [cust-A, cust-B], [cust-A, cust-D], B and D repeat and stand earlier,
	// live [cust-A, cust-C] -> refused (open test AND pause).
	t.Run("open_test/cust_A_B_and_A_D_repeat_earlier_live_cust_A_C_refused", func(t *testing.T) {
		eB := mkMock("e-b", []string{"cust-A", "cust-B"}, "ok", 1, w1.Start.Add(time.Second), tagMark)
		eD := mkMock("e-d", []string{"cust-A", "cust-D"}, "ok", 2, w1.Start.Add(2*time.Second), tagMark)
		oB1 := mkMock("o-b1", []string{"cust-A", "cust-B"}, "ok", 3, w3.Start.Add(time.Second), tagMark)
		oB2 := mkMock("o-b2", []string{"cust-A", "cust-B"}, "ok", 4, w3.Start.Add(2*time.Second), tagMark)
		oD1 := mkMock("o-d1", []string{"cust-A", "cust-D"}, "ok", 5, w3.Start.Add(3*time.Second), tagMark)
		oD2 := mkMock("o-d2", []string{"cust-A", "cust-D"}, "ok", 6, w3.Start.Add(4*time.Second), tagMark)
		all := []*models.Mock{eB, eD, oB1, oB2, oD1, oD2}
		own := []*models.Mock{oB1, oB2, oD1, oD2}
		db, isRec := makeOpenDB(503, all, own, w3.Start)
		live := []ClearIDEntry{
			{Field: "body.tags", Value: "cust-A"},
			{Field: "body.tags", Value: "cust-C"},
			{Field: "body.status", Value: "ok"},
			{Field: "body.last4", Value: "4321"},
		}
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, live, own, isRec, extract); ok || got != nil {
			t.Fatalf("open test [cust-A,cust-C] must be refused, got (%v, %v)", got, ok)
		}
		rule5 := NewLearnedMarkRule5Lookup(db, models.HTTP, own, extract, df, nil)
		rule5.SetLiveEntries(live)
		if !rule5.RefusesField(oB1, "body.tags", "cust-B", "cust-C") {
			t.Fatalf("open test Step 2 RefusesField(cust-B -> cust-C) = false, want true")
		}
	})

	t.Run("pause/cust_A_B_and_A_D_repeat_earlier_live_cust_A_C_refused", func(t *testing.T) {
		p1 := mkMock("p1", []string{"cust-A", "cust-B"}, "ok", 1, t0.Add(1*time.Second), tagMark)
		p2 := mkMock("p2", []string{"cust-A", "cust-D"}, "ok", 2, t0.Add(22*time.Second), tagMark)
		p3 := mkMock("p3", []string{"cust-A", "cust-B"}, "ok", 3, t0.Add(42*time.Second), tagMark)
		p4 := mkMock("p4", []string{"cust-A", "cust-D"}, "ok", 4, t0.Add(62*time.Second), tagMark)
		all := []*models.Mock{p1, p2, p3, p4}
		db := makePauseDB(504, all)
		live := []ClearIDEntry{
			{Field: "body.tags", Value: "cust-A"},
			{Field: "body.tags", Value: "cust-C"},
			{Field: "body.status", Value: "ok"},
			{Field: "body.last4", Value: "4321"},
		}
		rule5 := NewLearnedMarkRule5Lookup(db, models.HTTP, all, extract, df, nil)
		rule5.SetLiveEntries(live)
		if !rule5.RefusesField(p1, "body.tags", "cust-B", "cust-C") {
			t.Fatalf("pause Step 2 RefusesField([cust-A,cust-C]) = false, want true")
		}
	})

	// Row 3: [cust-A, vip] and [cust-B, vip] recorded, live [cust-B, vip] ->
	// B's own recording, never A's (open test AND pause).
	t.Run("open_test/cust_A_vip_and_cust_B_vip_live_cust_B_vip_serves_B_never_A", func(t *testing.T) {
		mA := mkMock("rec-A", []string{"cust-A", "vip"}, "ok", 1, w3.Start.Add(time.Second), tagMark)
		mB := mkMock("rec-B", []string{"cust-B", "vip"}, "ok", 2, w3.Start.Add(2*time.Second), tagMark)
		own := []*models.Mock{mA, mB}
		db, isRec := makeOpenDB(505, own, own, w3.Start)
		liveB := []ClearIDEntry{
			{Field: "body.tags", Value: "cust-B"},
			{Field: "body.tags", Value: "vip"},
			{Field: "body.status", Value: "ok"},
			{Field: "body.last4", Value: "4321"},
		}
		got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, liveB, own, isRec, extract)
		if !ok || got != mB {
			t.Fatalf("open test live [cust-B,vip] got (%v, %v), want rec-B", got, ok)
		}
		got2, ok2 := SelectByLearnedMarkPrecedenceWithRule5(db, liveB, own, own, df, extract, nil, nil, nil)
		if !ok2 || got2 != mB {
			t.Fatalf("open test learned-mark live [cust-B,vip] got (%v, %v), want rec-B", got2, ok2)
		}
	})

	t.Run("pause/cust_A_vip_and_cust_B_vip_live_cust_B_vip_serves_B_never_A", func(t *testing.T) {
		mA := mkMock("p-rec-A", []string{"cust-A", "vip"}, "ok", 1, t0.Add(1*time.Second), tagMark)
		mB := mkMock("p-rec-B", []string{"cust-B", "vip"}, "ok", 2, t0.Add(22*time.Second), tagMark)
		all := []*models.Mock{mA, mB}
		db := makePauseDB(506, all)
		liveB := []ClearIDEntry{
			{Field: "body.tags", Value: "cust-B"},
			{Field: "body.tags", Value: "vip"},
			{Field: "body.status", Value: "ok"},
			{Field: "body.last4", Value: "4321"},
		}
		got, ok := SelectByLearnedMarkPrecedenceWithRule5(db, liveB, all, all, df, extract, nil, nil, nil)
		if !ok || got != mB {
			t.Fatalf("pause learned-mark live [cust-B,vip] got (%v, %v), want p-rec-B", got, ok)
		}
	})

	// Row 4: Same value in ANOTHER field (status: "vip" beside body.tags)
	// drops NOTHING from body.tags (open test AND pause).
	t.Run("open_test/same_value_in_other_field_drops_nothing", func(t *testing.T) {
		e1 := mkMock("e1", []string{"item-1", "vip"}, "vip", 1, w1.Start.Add(time.Second), tagMark)
		o1 := mkMock("o1", []string{"item-2", "vip"}, "vip", 2, w3.Start.Add(time.Second), tagMark)
		o2 := mkMock("o2", []string{"item-3", "vip"}, "vip", 3, w3.Start.Add(2*time.Second), tagMark)
		all := []*models.Mock{e1, o1, o2}
		own := []*models.Mock{o1, o2}
		db, _ := makeOpenDB(507, all, own, w3.Start)
		// Live carries "vip" ONLY in body.status (NOT in body.tags!).
		// Because "vip" is in another field, it MUST NOT be dropped from body.tags;
		// body.tags still has 2+ distinct values with "vip" repeating and standing earlier -> refused.
		live := []ClearIDEntry{
			{Field: "body.tags", Value: "item-9"},
			{Field: "body.tags", Value: "regular"},
			{Field: "body.status", Value: "vip"},
			{Field: "body.last4", Value: "4321"},
		}
		rule5 := NewLearnedMarkRule5Lookup(db, models.HTTP, own, extract, df, nil)
		rule5.SetLiveEntries(live)
		if !rule5.RefusesField(o1, "body.tags", "item-2", "item-9") {
			t.Fatalf("open test: status=vip must NOT drop vip from body.tags (expected refusal)")
		}
	})

	t.Run("pause/same_value_in_other_field_drops_nothing", func(t *testing.T) {
		p1 := mkMock("p1", []string{"item-1", "vip"}, "vip", 1, t0.Add(1*time.Second), tagMark)
		p2 := mkMock("p2", []string{"item-2", "vip"}, "vip", 2, t0.Add(22*time.Second), tagMark)
		all := []*models.Mock{p1, p2}
		db := makePauseDB(508, all)
		live := []ClearIDEntry{
			{Field: "body.tags", Value: "item-9"},
			{Field: "body.tags", Value: "regular"},
			{Field: "body.status", Value: "vip"},
			{Field: "body.last4", Value: "4321"},
		}
		rule5 := NewLearnedMarkRule5Lookup(db, models.HTTP, all, extract, df, nil)
		rule5.SetLiveEntries(live)
		if !rule5.RefusesField(p1, "body.tags", "item-1", "item-9") {
			t.Fatalf("pause: status=vip must NOT drop vip from body.tags (expected refusal)")
		}
	})

	// Row 5: Served -- [order-1600, order-paid] written twice in one test (plus earlier [order-1300, order-paid])
	// -> live [order-5712, order-paid] twice served in recorded order;
	// and [Tuesday, confirmed] written twice (plus earlier [Monday, confirmed]) -> live [Friday, confirmed] served.
	t.Run("open_test/order_paid_twice_and_weekday_confirmed_served", func(t *testing.T) {
		eOrd := mkMock("e-ord", []string{"order-1300", "order-paid"}, "ok", 1, w1.Start.Add(time.Second), nil)
		oOrd1 := mkMock("o-ord-1", []string{"order-1600", "order-paid"}, "ok", 2, w3.Start.Add(time.Second), nil)
		oOrd2 := mkMock("o-ord-2", []string{"order-1600", "order-paid"}, "ok", 3, w3.Start.Add(2*time.Second), nil)
		allOrd := []*models.Mock{eOrd, oOrd1, oOrd2}
		ownOrd := []*models.Mock{oOrd1, oOrd2}
		dbOrd, isRecOrd := makeOpenDB(509, allOrd, ownOrd, w3.Start)
		liveOrd := []ClearIDEntry{
			{Field: "body.tags", Value: "order-5712"},
			{Field: "body.tags", Value: "order-paid"},
			{Field: "body.status", Value: "ok"},
			{Field: "body.last4", Value: "4321"},
		}
		got1, ok1 := SelectOwnMaskedShapeFallbackWithLookup(dbOrd, liveOrd, ownOrd, isRecOrd, extract)
		if !ok1 || got1 != oOrd1 {
			t.Fatalf("open test order-paid call 1 got (%v, %v), want o-ord-1", got1, ok1)
		}
		dbOrd.usedMock[got1.Name] = true
		got2, ok2 := SelectOwnMaskedShapeFallbackWithLookup(dbOrd, liveOrd, ownOrd, isRecOrd, extract)
		if !ok2 || got2 != oOrd2 {
			t.Fatalf("open test order-paid call 2 got (%v, %v), want o-ord-2", got2, ok2)
		}

		tTue := time.Date(2026, 12, 22, 6, 0, 0, 0, time.UTC) // Tuesday
		eDay := mkMock("e-day", []string{"Monday", "confirmed"}, "ok", 1, tTue.Add(-24*time.Hour), nil)
		oDay1 := mkMock("o-day-1", []string{"Tuesday", "confirmed"}, "ok", 2, tTue.Add(time.Second), nil)
		oDay2 := mkMock("o-day-2", []string{"Tuesday", "confirmed"}, "ok", 3, tTue.Add(2*time.Second), nil)
		allDay := []*models.Mock{eDay, oDay1, oDay2}
		ownDay := []*models.Mock{oDay1, oDay2}
		dbDay, isRecDay := makeOpenDB(510, allDay, ownDay, tTue)
		dbDay.appNow = time.Date(2026, 12, 25, 6, 0, 0, 0, time.UTC) // Friday
		liveDay := []ClearIDEntry{
			{Field: "body.tags", Value: "Friday"},
			{Field: "body.tags", Value: "confirmed"},
			{Field: "body.status", Value: "ok"},
			{Field: "body.last4", Value: "4321"},
		}
		gotD1, okD1 := SelectOwnMaskedShapeFallbackWithLookup(dbDay, liveDay, ownDay, isRecDay, extract)
		if !okD1 || gotD1 != oDay1 {
			t.Fatalf("open test weekday [Friday,confirmed] call 1 got (%v, %v), want o-day-1", gotD1, okD1)
		}
		dbDay.usedMock[gotD1.Name] = true
		gotD2, okD2 := SelectOwnMaskedShapeFallbackWithLookup(dbDay, liveDay, ownDay, isRecDay, extract)
		if !okD2 || gotD2 != oDay2 {
			t.Fatalf("open test weekday [Friday,confirmed] call 2 got (%v, %v), want o-day-2", gotD2, okD2)
		}
	})

	t.Run("pause/order_paid_and_weekday_confirmed_served", func(t *testing.T) {
		pOrd1 := mkMock("p-ord-1", []string{"order-1300", "order-paid"}, "ok", 1, t0.Add(1*time.Second), tagMark)
		pOrd2 := mkMock("p-ord-2", []string{"order-1600", "order-paid"}, "ok", 2, t0.Add(22*time.Second), tagMark)
		allOrd := []*models.Mock{pOrd1, pOrd2}
		dbOrd := makePauseDB(511, allOrd)
		liveOrd := []ClearIDEntry{
			{Field: "body.tags", Value: "order-5712"},
			{Field: "body.tags", Value: "order-paid"},
			{Field: "body.status", Value: "ok"},
			{Field: "body.last4", Value: "4321"},
		}
		rule5Ord := NewLearnedMarkRule5Lookup(dbOrd, models.HTTP, allOrd, extract, df, nil)
		rule5Ord.SetLiveEntries(liveOrd)
		if rule5Ord.RefusesField(pOrd2, "body.tags", "order-1600", "order-5712") {
			t.Fatalf("pause [order-5712,order-paid] must NOT be refused by Step 2")
		}

		pDay1 := mkMock("p-day-1", []string{"Monday", "confirmed"}, "ok", 1, t0.Add(1*time.Second), tagMark)
		pDay2 := mkMock("p-day-2", []string{"Tuesday", "confirmed"}, "ok", 2, t0.Add(22*time.Second), tagMark)
		allDay := []*models.Mock{pDay1, pDay2}
		dbDay := makePauseDB(512, allDay)
		liveDay := []ClearIDEntry{
			{Field: "body.tags", Value: "Friday"},
			{Field: "body.tags", Value: "confirmed"},
			{Field: "body.status", Value: "ok"},
			{Field: "body.last4", Value: "4321"},
		}
		rule5Day := NewLearnedMarkRule5Lookup(dbDay, models.HTTP, allDay, extract, df, nil)
		rule5Day.SetLiveEntries(liveDay)
		if rule5Day.RefusesField(pDay2, "body.tags", "Tuesday", "Friday") {
			t.Fatalf("pause [Friday,confirmed] must NOT be refused by Step 2")
		}
	})

	// Row 6 (per-candidate live intersect cand): single field A, A, B (A also earlier),
	// live A, A, A -> 3rd A must NEVER get B (open test AND pause).
	t.Run("open_test/single_field_AAB_third_A_never_takes_B", func(t *testing.T) {
		eA := mkMock("e-a", []string{"cust-A"}, "ok", 1, w1.Start.Add(time.Second), tagMark)
		oA1 := mkMock("o-a1", []string{"cust-A"}, "ok", 2, w3.Start.Add(time.Second), tagMark)
		oA2 := mkMock("o-a2", []string{"cust-A"}, "ok", 3, w3.Start.Add(2*time.Second), tagMark)
		oB := mkMock("o-b", []string{"cust-B"}, "ok", 4, w3.Start.Add(3*time.Second), tagMark)
		all := []*models.Mock{eA, oA1, oA2, oB}
		own := []*models.Mock{oA1, oA2, oB}
		db, _ := makeOpenDB(513, all, own, w3.Start)
		liveA := []ClearIDEntry{
			{Field: "body.tags", Value: "cust-A"},
			{Field: "body.status", Value: "ok"},
			{Field: "body.last4", Value: "4321"},
		}
		rule5 := NewLearnedMarkRule5Lookup(db, models.HTTP, own, extract, df, nil)
		rule5.SetLiveEntries(liveA)
		if !rule5.RefusesField(oB, "body.tags", "cust-B", "cust-A") {
			t.Fatalf("open test single-field A,A,B: 3rd A must be refused on candidate B")
		}
		// Full selection after A1 and A2 are spent: unused = [oB], allSet = own.
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(db, liveA, []*models.Mock{oB}, all, df, extract, nil, nil, nil); ok || got != nil {
			t.Fatalf("open test single-field A,A,B: 3rd A stole B (%v, %v)", got, ok)
		}
	})

	t.Run("pause/single_field_AB_two_pauses_extra_A_never_takes_B", func(t *testing.T) {
		pA1 := mkMock("p-a1", []string{"cust-A"}, "ok", 1, t0.Add(1*time.Second), tagMark)
		pB1 := mkMock("p-b1", []string{"cust-B"}, "ok", 2, t0.Add(22*time.Second), tagMark)
		pA2 := mkMock("p-a2", []string{"cust-A"}, "ok", 3, t0.Add(42*time.Second), tagMark)
		pB2 := mkMock("p-b2", []string{"cust-B"}, "ok", 4, t0.Add(62*time.Second), tagMark)
		all := []*models.Mock{pA1, pB1, pA2, pB2}
		db := makePauseDB(514, all)
		liveA := []ClearIDEntry{
			{Field: "body.tags", Value: "cust-A"},
			{Field: "body.status", Value: "ok"},
			{Field: "body.last4", Value: "4321"},
		}
		rule5 := NewLearnedMarkRule5Lookup(db, models.HTTP, all, extract, df, nil)
		rule5.SetLiveEntries(liveA)
		if !rule5.RefusesField(pB1, "body.tags", "cust-B", "cust-A") {
			t.Fatalf("pause single-field A,B in two pauses: extra A must be refused on candidate B")
		}
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(db, liveA, []*models.Mock{pB1, pB2}, all, df, extract, nil, nil, nil); ok || got != nil {
			t.Fatalf("pause single-field extra A stole B (%v, %v)", got, ok)
		}
	})

	// Row 7 (per-candidate live intersect cand on lists): [cust-A, cust-B] twice,
	// [cust-A, cust-D] once, 3rd call [cust-A, cust-B] -> NEVER gets [cust-A, cust-D]
	// (open test AND pause).
	t.Run("open_test/list_AB_twice_AD_once_third_AB_never_takes_AD", func(t *testing.T) {
		eAB := mkMock("e-ab", []string{"cust-A", "cust-B"}, "ok", 1, w1.Start.Add(time.Second), tagMark)
		oAB1 := mkMock("o-ab1", []string{"cust-A", "cust-B"}, "ok", 2, w3.Start.Add(time.Second), tagMark)
		oAB2 := mkMock("o-ab2", []string{"cust-A", "cust-B"}, "ok", 3, w3.Start.Add(2*time.Second), tagMark)
		oAD := mkMock("o-ad", []string{"cust-A", "cust-D"}, "ok", 4, w3.Start.Add(3*time.Second), tagMark)
		all := []*models.Mock{eAB, oAB1, oAB2, oAD}
		own := []*models.Mock{oAB1, oAB2, oAD}
		db, _ := makeOpenDB(515, all, own, w3.Start)
		liveAB := []ClearIDEntry{
			{Field: "body.tags", Value: "cust-A"},
			{Field: "body.tags", Value: "cust-B"},
			{Field: "body.status", Value: "ok"},
			{Field: "body.last4", Value: "4321"},
		}
		rule5 := NewLearnedMarkRule5Lookup(db, models.HTTP, own, extract, df, nil)
		rule5.SetLiveEntries(liveAB)
		if !rule5.RefusesField(oAD, "body.tags", "cust-D", "cust-B") {
			t.Fatalf("open test [cust-A,cust-B] twice + [cust-A,cust-D] once: 3rd [cust-A,cust-B] must refuse candidate o-ad")
		}
	})

	t.Run("pause/list_AB_twice_AD_once_third_AB_never_takes_AD", func(t *testing.T) {
		pAB1 := mkMock("p-ab1", []string{"cust-A", "cust-B"}, "ok", 1, t0.Add(1*time.Second), tagMark)
		pAB2 := mkMock("p-ab2", []string{"cust-A", "cust-B"}, "ok", 2, t0.Add(22*time.Second), tagMark)
		pAD := mkMock("p-ad", []string{"cust-A", "cust-D"}, "ok", 3, t0.Add(42*time.Second), tagMark)
		all := []*models.Mock{pAB1, pAB2, pAD}
		db := makePauseDB(516, all)
		liveAB := []ClearIDEntry{
			{Field: "body.tags", Value: "cust-A"},
			{Field: "body.tags", Value: "cust-B"},
			{Field: "body.status", Value: "ok"},
			{Field: "body.last4", Value: "4321"},
		}
		rule5 := NewLearnedMarkRule5Lookup(db, models.HTTP, all, extract, df, nil)
		rule5.SetLiveEntries(liveAB)
		if !rule5.RefusesField(pAD, "body.tags", "cust-D", "cust-B") {
			t.Fatalf("pause [cust-A,cust-B] twice + [cust-A,cust-D] once: 3rd [cust-A,cust-B] must refuse candidate p-ad")
		}
	})

	// Row 8 (cand \ live non-empty guard): longer live list ["cust-A","vip","cust-C"]
	// against candidate ["cust-A","vip"] (with both customers twice and earlier) ->
	// cand \ live is empty, so nothing is dropped -> REFUSED (open test AND pause).
	t.Run("open_test/longer_live_list_subset_candidate_refused", func(t *testing.T) {
		eA := mkMock("e-a", []string{"cust-A", "vip"}, "ok", 1, w1.Start.Add(time.Second), tagMark)
		eB := mkMock("e-b", []string{"cust-B", "vip"}, "ok", 2, w1.Start.Add(2*time.Second), tagMark)
		oA1 := mkMock("o-a1", []string{"cust-A", "vip"}, "ok", 3, w3.Start.Add(time.Second), tagMark)
		oA2 := mkMock("o-a2", []string{"cust-A", "vip"}, "ok", 4, w3.Start.Add(2*time.Second), tagMark)
		oB1 := mkMock("o-b1", []string{"cust-B", "vip"}, "ok", 5, w3.Start.Add(3*time.Second), tagMark)
		oB2 := mkMock("o-b2", []string{"cust-B", "vip"}, "ok", 6, w3.Start.Add(4*time.Second), tagMark)
		all := []*models.Mock{eA, eB, oA1, oA2, oB1, oB2}
		own := []*models.Mock{oA1, oA2, oB1, oB2}
		db, isRec := makeOpenDB(517, all, own, w3.Start)
		liveLonger := []ClearIDEntry{
			{Field: "body.tags", Value: "cust-A"},
			{Field: "body.tags", Value: "vip"},
			{Field: "body.tags", Value: "cust-C"},
			{Field: "body.status", Value: "ok"},
			{Field: "body.last4", Value: "4321"},
		}
		if got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, liveLonger, []*models.Mock{oA1, oA2}, isRec, extract); ok || got != nil {
			t.Fatalf("open test longer live [cust-A,vip,cust-C] must NOT wipe out [cust-A,vip], got (%v, %v)", got, ok)
		}
		rule5 := NewLearnedMarkRule5Lookup(db, models.HTTP, own, extract, df, nil)
		rule5.SetLiveEntries(liveLonger)
		if !rule5.RefusesField(oA1, "body.tags", "", "cust-C") {
			t.Fatalf("open test Step 2 RefusesField on subset candidate o-a1 = false, want true")
		}
	})

	t.Run("pause/longer_live_list_subset_candidate_refused", func(t *testing.T) {
		p1 := mkMock("p1", []string{"cust-A", "vip"}, "ok", 1, t0.Add(1*time.Second), tagMark)
		p2 := mkMock("p2", []string{"cust-B", "vip"}, "ok", 2, t0.Add(22*time.Second), tagMark)
		p3 := mkMock("p3", []string{"cust-A", "vip"}, "ok", 3, t0.Add(42*time.Second), tagMark)
		p4 := mkMock("p4", []string{"cust-B", "vip"}, "ok", 4, t0.Add(62*time.Second), tagMark)
		all := []*models.Mock{p1, p2, p3, p4}
		db := makePauseDB(518, all)
		liveLonger := []ClearIDEntry{
			{Field: "body.tags", Value: "cust-A"},
			{Field: "body.tags", Value: "vip"},
			{Field: "body.tags", Value: "cust-C"},
			{Field: "body.status", Value: "ok"},
			{Field: "body.last4", Value: "4321"},
		}
		rule5 := NewLearnedMarkRule5Lookup(db, models.HTTP, all, extract, df, nil)
		rule5.SetLiveEntries(liveLonger)
		if !rule5.RefusesField(p1, "body.tags", "", "cust-C") {
			t.Fatalf("pause Step 2 RefusesField on subset candidate p1 = false, want true")
		}
	})
}

func TestCaseDAndLearnedMarks_FlagsExemptAndSpentTrueNeverTakesFalse(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	mkFlag := func(name, giftWrap, respBody string, at time.Time, marks map[string][]string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://127.0.0.1:8097/checkout",
					Body:   "gift_wrap=" + giftWrap + ";last4=9999",
				},
				HTTPResp:     &models.HTTPResp{StatusCode: 200, Body: respBody},
				ReqBodyNoise: marks,
			},
		}
	}
	extractFlag := func(m *models.Mock) []ClearIDEntry {
		if m == nil || m.Spec.HTTPReq == nil {
			return nil
		}
		parts := strings.Split(m.Spec.HTTPReq.Body, ";")
		gw := strings.TrimPrefix(parts[0], "gift_wrap=")
		return []ClearIDEntry{
			{Field: "body.gift_wrap", Value: gw},
			{Field: "body.last4", Value: "9999"},
		}
	}
	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("555-0199-4321")

	// 1. gift_wrap true -> false beside a masked field (false never recorded) -> served!
	t.Run("case_d_gift_wrap_true_to_false_beside_masked_field_served", func(t *testing.T) {
		mTrue := mkFlag("gw-true", "true", `{"ok":true}`, t0, nil)
		db := &recordedSetTestStore{
			fakes: df, setGen: 701, allMocks: []*models.Mock{mTrue}, owned: []*models.Mock{mTrue},
			ownMock: map[string]bool{mTrue.Name: true}, usedMock: map[string]bool{}, rangeWhole: true,
		}
		isRec := func(field, val string) bool { return field == "body.gift_wrap" && val == "true" }
		got, ok := SelectOwnMaskedShapeFallbackWithLookup(
			db,
			[]ClearIDEntry{{Field: "body.gift_wrap", Value: "false"}, {Field: "body.last4", Value: "4321"}},
			[]*models.Mock{mTrue}, isRec, extractFlag,
		)
		if !ok || got != mTrue {
			t.Fatalf("Case D gift_wrap true->false beside masked field must be served, got (%v, %v)", got, ok)
		}
	})

	// 2. true and false both recorded with different answers: each call gets its own,
	// and once true is spent, a second true NEVER takes false (Case D open test).
	t.Run("case_d_both_recorded_each_gets_own_and_spent_true_never_takes_false", func(t *testing.T) {
		mTrue := mkFlag("gw-true", "true", `{"wrapped":true}`, t0, nil)
		mFalse := mkFlag("gw-false", "false", `{"wrapped":false}`, t0.Add(time.Second), nil)
		own := []*models.Mock{mTrue, mFalse}
		db := &recordedSetTestStore{
			fakes: df, setGen: 702, allMocks: own, owned: own,
			ownMock: map[string]bool{mTrue.Name: true, mFalse.Name: true}, usedMock: map[string]bool{}, rangeWhole: true,
		}
		isRec := func(field, val string) bool {
			return field == "body.gift_wrap" && (val == "true" || val == "false")
		}
		liveTrue := []ClearIDEntry{{Field: "body.gift_wrap", Value: "true"}, {Field: "body.last4", Value: "4321"}}
		liveFalse := []ClearIDEntry{{Field: "body.gift_wrap", Value: "false"}, {Field: "body.last4", Value: "4321"}}

		gotT, okT := SelectOwnMaskedShapeFallbackWithLookup(db, liveTrue, own, isRec, extractFlag)
		if !okT || gotT != mTrue || gotT.Spec.HTTPResp.Body != `{"wrapped":true}` {
			t.Fatalf("live true got (%v, %v), want gw-true", gotT, okT)
		}
		db.usedMock[mTrue.Name] = true

		// Spent true MUST NEVER take unused false!
		if gotExtra, okExtra := SelectOwnMaskedShapeFallbackWithLookup(db, liveTrue, []*models.Mock{mFalse}, isRec, extractFlag); okExtra || gotExtra != nil {
			t.Fatalf("Case D: spent true must NEVER take false, got (%v, %v)", gotExtra, okExtra)
		}

		// Live false still gets its own gw-false.
		gotF, okF := SelectOwnMaskedShapeFallbackWithLookup(db, liveFalse, []*models.Mock{mFalse}, isRec, extractFlag)
		if !okF || gotF != mFalse || gotF.Spec.HTTPResp.Body != `{"wrapped":false}` {
			t.Fatalf("live false got (%v, %v), want gw-false", gotF, okF)
		}
	})

	// 3. Learned marks: spent true NEVER takes marked false (open test AND pause).
	t.Run("learned_marks_spent_true_never_takes_false_open_test_and_pause", func(t *testing.T) {
		marks := map[string][]string{"body.gift_wrap": {}}
		w1 := models.TestWindow{TestCase: "tc-1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)}
		sched := models.NewWindowSchedule([]models.TestWindow{w1})

		// Open test
		mTrueOpen := mkFlag("open-true", "true", `{"wrapped":true}`, w1.Start.Add(time.Second), marks)
		mFalseOpen := mkFlag("open-false", "false", `{"wrapped":false}`, w1.Start.Add(2*time.Second), marks)
		allOpen := []*models.Mock{mTrueOpen, mFalseOpen}
		dbOpen := &recordedSetTestStore{
			fakes: df, setGen: 703, allMocks: allOpen, owned: allOpen,
			ownMock:  map[string]bool{mTrueOpen.Name: true, mFalseOpen.Name: true},
			usedMock: map[string]bool{mTrueOpen.Name: true}, rangeWhole: true, windowStart: w1.Start, sched: sched,
		}
		liveTrue := []ClearIDEntry{{Field: "body.gift_wrap", Value: "true"}, {Field: "body.last4", Value: "4321"}}
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(dbOpen, liveTrue, []*models.Mock{mFalseOpen}, allOpen, df, extractFlag, nil, nil, nil); ok || got != nil {
			t.Fatalf("open test learned marks: spent true must NEVER take marked false, got (%v, %v)", got, ok)
		}

		// Pause
		mTruePause := mkFlag("pause-true", "true", `{"wrapped":true}`, t0.Add(time.Second), marks)
		mFalsePause := mkFlag("pause-false", "false", `{"wrapped":false}`, t0.Add(25*time.Second), marks)
		allPause := []*models.Mock{mTruePause, mFalsePause}
		dbPause := &recordedSetTestStore{
			fakes: df, setGen: 704, allMocks: allPause, outside: true,
			outsideMock: map[string]bool{mTruePause.Name: true, mFalsePause.Name: true},
			usedMock:    map[string]bool{mTruePause.Name: true}, rangeWhole: true, sched: sched,
		}
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(dbPause, liveTrue, []*models.Mock{mFalsePause}, allPause, df, extractFlag, nil, nil, nil); ok || got != nil {
			t.Fatalf("pause learned marks: spent true must NEVER take marked false, got (%v, %v)", got, ok)
		}
	})
}

func TestCaseD_MaskedCandidateNeverRefusedBySiblingInboundCandidate(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("555-0199-4321")

	// Open test with inbound pair env="prod" -> live "staging".
	// Candidate m1 holds masked "Fake Alice" at body.tag; sibling m2 holds unmasked
	// inbound "prod" at body.tag. A live call sending "Real Bob" must serve m1
	// (never whole-call refused because m2 is rejected by the ordinary judge).
	inIdx := dynamicval.NewKnownSet()
	inIdx.AddInbound("prod")
	inIdx.AddInboundFieldPair("body.tag", "prod", "staging")
	inIdx.AddInboundPair("prod", "staging")
	inIdx.Freeze()

	piiMD := map[string]string{
		"keployPII":      "v1:hmac",
		"keployPIINoise": "1",
	}
	m1 := &models.Mock{
		Name:  "masked-cand-1",
		Kind:  models.HTTP,
		Noise: []string{`^Fake Alice$`},
		Spec: models.MockSpec{
			ReqTimestampMock: t0,
			Metadata:         piiMD,
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://127.0.0.1:8097/notify",
				Body:   "tag=Fake Alice;last4=9999",
			},
		},
	}
	m2 := &models.Mock{
		Name: "inbound-cand-2",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: t0.Add(time.Second),
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://127.0.0.1:8097/notify",
				Body:   "tag=prod;last4=9999",
			},
		},
	}
	extract := func(m *models.Mock) []ClearIDEntry {
		if m == nil || m.Spec.HTTPReq == nil {
			return nil
		}
		parts := strings.Split(m.Spec.HTTPReq.Body, ";")
		return []ClearIDEntry{
			{Field: "body.tag", Value: strings.TrimPrefix(parts[0], "tag=")},
			{Field: "body.last4", Value: "9999"},
		}
	}
	own := []*models.Mock{m1, m2}
	db := &recordedSetTestStore{
		fakes:      df,
		setGen:     750,
		allMocks:   own,
		owned:      own,
		ownMock:    map[string]bool{m1.Name: true, m2.Name: true},
		usedMock:   map[string]bool{},
		rangeWhole: true,
		inbound:    inIdx,
	}
	isRec := func(field, val string) bool {
		return field == "body.tag" && (val == "Fake Alice" || val == "prod")
	}
	got, ok := SelectOwnMaskedShapeFallbackWithLookup(
		db,
		[]ClearIDEntry{
			{Field: "body.tag", Value: "Real Bob"},
			{Field: "body.last4", Value: "4321"},
		},
		own, isRec, extract,
	)
	if !ok || got != m1 {
		t.Fatalf("masked candidate m1 must be served (not whole-call refused by sibling inbound m2), got (%v, %v)", got, ok)
	}
}

func buildTestTDSRPCExecSQL(stmt, paramDecl, p1Val string) []byte {
	encUTF16 := func(s string) []byte {
		u := utf16.Encode([]rune(s))
		b := make([]byte, len(u)*2)
		for i, v := range u {
			binary.LittleEndian.PutUint16(b[i*2:], v)
		}
		return b
	}
	appendNVarcharParam := func(dst []byte, name, val string) []byte {
		nameU := encUTF16(name)
		dst = append(dst, byte(len(nameU)/2))
		dst = append(dst, nameU...)
		dst = append(dst, 0x00) // statusFlags
		dst = append(dst, 0xe7) // NVARCHARTYPE
		valU := encUTF16(val)
		maxLen := uint16(len(valU))
		if maxLen < 200 {
			maxLen = 200
		}
		dst = binary.LittleEndian.AppendUint16(dst, maxLen)
		dst = append(dst, 0x09, 0x04, 0xd0, 0x00, 0x34) // collation
		dst = binary.LittleEndian.AppendUint16(dst, uint16(len(valU)))
		dst = append(dst, valU...)
		return dst
	}
	var body []byte
	body = binary.LittleEndian.AppendUint32(body, 4) // ALL_HEADERS totalLen=4
	body = binary.LittleEndian.AppendUint16(body, 0xffff)
	body = binary.LittleEndian.AppendUint16(body, 10) // sp_executesql
	body = binary.LittleEndian.AppendUint16(body, 0)  // optionFlags
	body = appendNVarcharParam(body, "", stmt)
	body = appendNVarcharParam(body, "", paramDecl)
	body = appendNVarcharParam(body, "@p1", p1Val)
	pktLen := 8 + len(body)
	pkt := make([]byte, pktLen)
	pkt[0] = 0x03 // RPC Request
	pkt[1] = 0x01 // EOM
	binary.BigEndian.PutUint16(pkt[2:4], uint16(pktLen))
	copy(pkt[8:], body)
	return pkt
}

func TestExtractTDSSQLSkeleton_RPC_IgnoresBoundParamValues(t *testing.T) {
	stmt := "SELECT status FROM orders WHERE customer_id = @p1"
	decl := "@p1 nvarchar(64)"
	pktA := buildTestTDSRPCExecSQL(stmt, decl, "cust-a")
	pktB := buildTestTDSRPCExecSQL(stmt, decl, "cust-b")

	skelA := extractTDSSQLSkeleton(pktA)
	skelB := extractTDSSQLSkeleton(pktB)
	if skelA == "" || skelB == "" {
		t.Fatalf("empty TDS RPC skeleton: A=%q B=%q", skelA, skelB)
	}
	if skelA != skelB {
		t.Fatalf("TDS RPC skeletons differ by bound param value: A=%q B=%q", skelA, skelB)
	}
	if strings.Contains(skelA, "cust-a") || strings.Contains(skelB, "cust-b") {
		t.Fatalf("TDS RPC skeleton leaked bound param value: A=%q B=%q", skelA, skelB)
	}

	mkMock := func(name string, pkt []byte, cust string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: "base64", Data: base64.StdEncoding.EncodeToString(pkt)}},
				}},
				Metadata: map[string]string{"cid": cust},
			},
		}
	}
	mA1 := mkMock("tds-a1", pktA, "cust-a")
	mA2 := mkMock("tds-a2", pktA, "cust-a")
	mB := mkMock("tds-b", pktB, "cust-b")
	mB.Noise = []string{"body.@p1"}
	extract := func(m *models.Mock) []ClearIDEntry {
		return []ClearIDEntry{{Field: "@p1", Value: m.Spec.Metadata["cid"]}}
	}
	kA, okA := maskedFallbackShapeKeyOf(mA1, extract(mA1))
	kB, okB := maskedFallbackShapeKeyOf(mB, extract(mB))
	if !okA || !okB || kA != kB {
		t.Fatalf("maskedFallbackShapeKeyOf mismatch across bound RPC params: A=(%q,%v) B=(%q,%v)", kA, okA, kB, okB)
	}

	// Prove Rule 5 refuses never-recorded cust-c against B-first learned-marked RPC mock
	// when A repeats across >= 2 recordings of the same SQL statement.
	db := &recordedSetTestStore{
		setGen:     99,
		allMocks:   []*models.Mock{mB, mA1, mA2},
		owned:      []*models.Mock{mB, mA1, mA2},
		ownMock:    map[string]bool{mB.Name: true, mA1.Name: true, mA2.Name: true},
		usedMock:   map[string]bool{},
		rangeWhole: true,
	}
	got := FilterByLearnedMarkPrecedenceWithRule5(
		db,
		[]ClearIDEntry{{Field: "@p1", Value: "cust-c"}},
		[]*models.Mock{mB},
		[]*models.Mock{mB, mA1, mA2},
		nil,
		extract,
		func(m *models.Mock) map[string][]string {
			if m == mB {
				return map[string][]string{"@p1": nil}
			}
			return nil
		},
		nil,
		nil,
	)
	if len(got) != 0 {
		t.Fatalf("Rule 5 must refuse never-recorded cust-c on MS-TDS RPC when A(cust-a) repeats and B(cust-b) share the same SQL statement, got %v", got)
	}
}
