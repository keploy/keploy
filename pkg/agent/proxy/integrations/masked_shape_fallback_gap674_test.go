package integrations

import (
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

type gap674PauseTestStore struct {
	*mayServeTestStore
	sched *models.WindowSchedule
}

func (s *gap674PauseTestStore) RecordedWindowSchedule() *models.WindowSchedule {
	return s.sched
}

func buildGap674Windows(base time.Time, count int) []models.TestWindow {
	wins := make([]models.TestWindow, 0, count)
	for i := 0; i < count; i++ {
		start := base.Add(time.Duration(i*30+10) * time.Second)
		wins = append(wins, models.TestWindow{
			TestCase: fmt.Sprintf("tc-%d", i+1),
			Start:    start,
			End:      start.Add(5 * time.Second),
		})
	}
	return wins
}

// TestObserveBucket_ByteIdenticalPollsAcrossPausesCountedOnce reproduces
// masked_shape_fallback.go:674 (observeBucket) on the real SQL Server pattern
// from real_subset_mocks.yaml: 102 byte-identical background polls sharing
// request_id=54c576ec-2eba-40b9-aa9b-deb6b33f1bab across pauses 1..9 alongside
// 259 distinct per-query request_id UUIDs and masked email.
//
// Byte-identical polls on an app-made ID field (IsAppMadePerStartValue == true)
// MUST be counted once in observeBucket and observeEarliestTime, so a live
// pause or open-test query with a fresh request_id UUID and a matching recorded
// customer_id is SERVED, while an unrecorded customer_id is still REFUSED.
func TestObserveBucket_ByteIdenticalPollsAcrossPausesCountedOnce(t *testing.T) {
	base := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	wins := buildGap674Windows(base, 10)
	sched := models.NewWindowSchedule(wins)

	const (
		pollReqID  = "54c576ec-2eba-40b9-aa9b-deb6b33f1bab"
		pollCustID = "11111111-1111-4111-8111-000000000000"
		pollEmail  = "masked-poll@example.invalid"
	)

	mkOpenJSON := func(name string, ts time.Time, custID, reqID, email string) *models.Mock {
		body := fmt.Sprintf(`{"customer_id":%q,"request_id":%q,"email":%q}`, custID, reqID, email)
		m := &models.Mock{
			Kind: models.HTTP,
			Name: name,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://sqls.local/openjson",
					Header: map[string]string{"Content-Type": "application/json"},
					Body:   body,
				},
				Metadata: map[string]string{
					"op":                        "openjson",
					"customer_id":               custID,
					"request_id":                reqID,
					"email":                     email,
					models.PIIMetadataKey:       "v1:test",
					models.PIIFieldsMetadataKey: "email: request.body.email",
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime: models.LifetimeSession,
			},
		}
		return m
	}

	extract := func(m *models.Mock) []ClearIDEntry {
		if m == nil {
			return nil
		}
		return []ClearIDEntry{
			{Field: "body.customer_id", Value: m.Spec.Metadata["customer_id"]},
			{Field: "body.request_id", Value: m.Spec.Metadata["request_id"]},
			{Field: "body.email", Value: m.Spec.Metadata["email"]},
		}
	}

	allMocks := make([]*models.Mock, 0, 365)

	// 102 byte-identical background polls spread across pauses 1..9.
	for i := 0; i < 102; i++ {
		pauseIdx := i % 9
		ts := wins[pauseIdx].End.Add(time.Duration(100+i) * time.Millisecond)
		allMocks = append(allMocks, mkOpenJSON(fmt.Sprintf("poll-%03d", i), ts, pollCustID, pollReqID, pollEmail))
	}

	// 259 customer queries across pauses 1..9, each with a unique request_id
	// UUID; cust0 appears twice across distinct requests/pauses (different
	// request_id UUIDs) so customer_id is a real repeating customer ID.
	cust0 := "22222222-2222-4222-8222-000000000001"
	var targetPause3 *models.Mock
	for i := 0; i < 259; i++ {
		pauseIdx := i % 9
		ts := wins[pauseIdx].End.Add(time.Duration(500+i) * time.Millisecond)
		cid := fmt.Sprintf("22222222-2222-4222-8222-%012d", i+1)
		if i == 2 {
			cid = cust0
		}
		rid := fmt.Sprintf("aaaaaaaa-bbbb-4ccc-8ddd-%012d", i+1)
		email := fmt.Sprintf("masked-%03d@example.invalid", i+1)
		m := mkOpenJSON(fmt.Sprintf("mock-%04d", 3556+i), ts, cid, rid, email)
		if i == 2 {
			targetPause3 = m
		}
		allMocks = append(allMocks, m)
	}
	if targetPause3 == nil {
		t.Fatal("targetPause3 not initialized")
	}

	// Pause state (between tc-3 and tc-4).
	baseStore := newMayServeTestStore(1, allMocks, nil, time.Time{}, time.Time{}, nil)
	baseStore.outside = true
	store := &gap674PauseTestStore{mayServeTestStore: baseStore, sched: sched}

	// 1. Live pause query with matching customer_id and fresh request_id UUID MUST be served.
	liveFresh := []ClearIDEntry{
		{Field: "body.customer_id", Value: cust0},
		{Field: "body.request_id", Value: "bbbbbbbb-cccc-4ddd-8eee-000000000099"},
		{Field: "body.email", Value: "live-real@corp.example"},
	}
	cfg := MayServeConfig{DB: store, Kind: models.HTTP, Extract: extract}
	if !MayServe(cfg, targetPause3, liveFresh) {
		t.Fatalf("pause query with matching customer_id and fresh request_id was falsely refused (102 byte-identical polls poisoned observeBucket)")
	}

	// 2. Live pause query with unrecorded customer_id MUST still be refused.
	liveStranger := []ClearIDEntry{
		{Field: "body.customer_id", Value: "deadbeef-dead-4bee-8fed-999999999999"},
		{Field: "body.request_id", Value: "bbbbbbbb-cccc-4ddd-8eee-000000000100"},
		{Field: "body.email", Value: "live-real@corp.example"},
	}
	if MayServe(cfg, targetPause3, liveStranger) {
		t.Fatalf("pause query with never-recorded customer_id must be refused")
	}

	// 3. Open test (tc-4) carrying two own recordings with fresh request_id UUIDs
	// and a repeated customer_id must also allow a fresh live request_id UUID
	// (earliestSorted must not mark pollReqID as multi from byte-identical polls).
	ownA1 := mkOpenJSON("t4-own-a1", wins[3].Start.Add(time.Second), cust0, "cccccccc-dddd-4eee-8fff-000000000001", "masked-t4@example.invalid")
	ownA1.TestModeInfo.Lifetime = models.LifetimePerTest
	ownA2 := mkOpenJSON("t4-own-a2", wins[3].Start.Add(2*time.Second), cust0, "cccccccc-dddd-4eee-8fff-000000000002", "masked-t4@example.invalid")
	ownA2.TestModeInfo.Lifetime = models.LifetimePerTest
	ownB1 := mkOpenJSON("t4-own-b1", wins[3].Start.Add(3*time.Second), "22222222-2222-4222-8222-000000000002", "cccccccc-dddd-4eee-8fff-000000000003", "masked-t4@example.invalid")
	ownB1.TestModeInfo.Lifetime = models.LifetimePerTest

	allWithOpen := append(append([]*models.Mock(nil), allMocks...), ownA1, ownA2, ownB1)
	openBase := newMayServeTestStore(2, allWithOpen, []*models.Mock{ownA1, ownA2, ownB1}, wins[3].Start, wins[3].End, nil)
	openStore := &gap674PauseTestStore{mayServeTestStore: openBase, sched: sched}

	openCfg := MayServeConfig{DB: openStore, Kind: models.HTTP, Extract: extract}
	if !MayServe(openCfg, ownA1, liveFresh) {
		t.Fatalf("open-test query with matching customer_id and fresh request_id was falsely refused")
	}
	if MayServe(openCfg, ownA1, liveStranger) {
		t.Fatalf("open-test query with never-recorded customer_id must be refused")
	}
}

// TestObserveBucket_NegativeControls_NonByteEqualNonAppMadeAndMixed verifies
// that byte-equal dedup NEVER weakens refusal for:
//  1. non-byte-equal requests carrying a repeating bare UUID across pauses,
//  2. byte-identical requests carrying non-app-made customer forms (int5, num5,
//     date+num, prefix+UUID) across pauses,
//  3. mixed fields where byte-identical UUID polls appear BEFORE a non-app-made
//     value on the same field.
func TestObserveBucket_NegativeControls_NonByteEqualNonAppMadeAndMixed(t *testing.T) {
	base := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	wins := buildGap674Windows(base, 4)
	sched := models.NewWindowSchedule(wins)

	mkBodyMock := func(name string, ts time.Time, cust, extra string) *models.Mock {
		return &models.Mock{
			Kind: models.HTTP,
			Name: name,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://svc.local/write",
					Header: map[string]string{"Content-Type": "application/json"},
					Body:   fmt.Sprintf(`{"customer":%q,"note":%q}`, cust, extra),
				},
				Metadata: map[string]string{
					"op":       "write",
					"customer": cust,
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
		}
	}
	extract := func(m *models.Mock) []ClearIDEntry {
		return []ClearIDEntry{{Field: "body.customer", Value: m.Spec.Metadata["customer"]}}
	}

	t.Run("non_byte_equal_uuid_across_pauses_still_refused", func(t *testing.T) {
		uA := "550e8400-e29b-41d4-a716-446655440001"
		uB := "550e8400-e29b-41d4-a716-446655440002"
		uC := "661f9511-f3ac-42e5-b827-557766551199"
		m1 := mkBodyMock("p1-a", wins[0].End.Add(time.Second), uA, "first-call")
		m2 := mkBodyMock("p2-a", wins[1].End.Add(time.Second), uA, "second-distinct-call")
		m3 := mkBodyMock("p2-b", wins[1].End.Add(2*time.Second), uB, "other-cust")

		baseStore := newMayServeTestStore(10, []*models.Mock{m1, m2, m3}, nil, time.Time{}, time.Time{}, nil)
		baseStore.outside = true
		store := &gap674PauseTestStore{mayServeTestStore: baseStore, sched: sched}

		if MayServe(MayServeConfig{DB: store, Kind: models.HTTP, Extract: extract}, m2, []ClearIDEntry{{Field: "body.customer", Value: uC}}) {
			t.Fatalf("stranger UUID %s must be refused when recorded UUID %s repeated across pauses in non-byte-equal requests", uC, uA)
		}
	})

	for _, tc := range []struct {
		name  string
		custA string
		custB string
		custC string
	}{
		{name: "int5", custA: "24567", custB: "99999", custC: "66666"},
		{name: "num5", custA: "cust-24567", custB: "cust-99999", custC: "cust-66666"},
		{name: "date_num", custA: "cust-20261229-00017", custB: "cust-20261229-00018", custC: "cust-20261230-00019"},
		{name: "prefix_uuid", custA: "cust-550e8400-e29b-41d4-a716-446655440001", custB: "cust-550e8400-e29b-41d4-a716-446655440002", custC: "cust-661f9511-f3ac-42e5-b827-557766551199"},
	} {
		t.Run("non_app_made_byte_identical_across_pauses_refused_"+tc.name, func(t *testing.T) {
			// Exact byte-identical bodies in pause 1 and pause 2: because these
			// values are NOT app-made per start, they must NOT be collapsed.
			m1 := mkBodyMock("p1-a", wins[0].End.Add(time.Second), tc.custA, "same-body")
			m2 := mkBodyMock("p2-a", wins[1].End.Add(time.Second), tc.custA, "same-body")
			m3 := mkBodyMock("p2-b", wins[1].End.Add(2*time.Second), tc.custB, "same-body")

			baseStore := newMayServeTestStore(20, []*models.Mock{m1, m2, m3}, nil, time.Time{}, time.Time{}, nil)
			baseStore.outside = true
			store := &gap674PauseTestStore{mayServeTestStore: baseStore, sched: sched}

			if MayServe(MayServeConfig{DB: store, Kind: models.HTTP, Extract: extract}, m2, []ClearIDEntry{{Field: "body.customer", Value: tc.custC}}) {
				t.Fatalf("%s: stranger %s must be refused even when recorded %s was byte-identical across pauses", tc.name, tc.custC, tc.custA)
			}
		})
	}

	t.Run("mixed_field_byte_identical_uuid_before_non_app_value_refused", func(t *testing.T) {
		uA := "550e8400-e29b-41d4-a716-446655440001"
		// Polls 1 and 2 are byte-identical bare UUIDs across pause 1 & pause 2;
		// recording 3 later adds a non-app-made value ("cust-alice") to the same
		// field, flipping hasNonAppValue=true -> raw bucket tracking must still refuse.
		m1 := mkBodyMock("p1-u", wins[0].End.Add(time.Second), uA, "same-body")
		m2 := mkBodyMock("p2-u", wins[1].End.Add(time.Second), uA, "same-body")
		m3 := mkBodyMock("p3-nonapp", wins[2].End.Add(time.Second), "cust-alice", "same-body")

		baseStore := newMayServeTestStore(30, []*models.Mock{m1, m2, m3}, nil, time.Time{}, time.Time{}, nil)
		baseStore.outside = true
		store := &gap674PauseTestStore{mayServeTestStore: baseStore, sched: sched}

		if MayServe(MayServeConfig{DB: store, Kind: models.HTTP, Extract: extract}, m2, []ClearIDEntry{{Field: "body.customer", Value: "cust-stranger"}}) {
			t.Fatalf("mixed field with non-app-made value must fall back to raw bucket tracking and refuse stranger")
		}
	})
}
