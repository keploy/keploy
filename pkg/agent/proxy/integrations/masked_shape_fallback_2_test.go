package integrations

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

// TestWholeShapeStats_ByteIdenticalPollCountedOnce verifies that
// 5,000 byte-identical background poll recordings carrying a fixed request_id
// UUID alongside 300 customer recordings each with a distinct request_id UUID
// count the identical poll ONCE (not 5,000 times), so a live call with a fresh
// request_id is NOT refused by Case D or Rule 5, while a customer field that
// repeats across distinct requests still refuses a never-recorded customer.
func TestWholeShapeStats_ByteIdenticalPollCountedOnce(t *testing.T) {
	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("fake.mail@example.com")

	mkReq := func(name, custID, reqID, email string, marked bool) *models.Mock {
		var noise map[string][]string
		if marked {
			noise = map[string][]string{
				"body.customer_id": nil,
				"body.request_id":  nil,
				"body.email":       nil,
			}
		}
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://shop.local/query",
					Header: map[string]string{"Content-Type": "application/json"},
					Body:   fmt.Sprintf(`{"customer_id":%q,"request_id":%q,"email":%q}`, custID, reqID, email),
				},
				Metadata: map[string]string{
					"customer_id": custID,
					"request_id":  reqID,
					"email":       email,
				},
				ReqBodyNoise: noise,
			},
		}
	}
	extract := func(m *models.Mock) []ClearIDEntry {
		return []ClearIDEntry{
			{Field: "body.customer_id", Value: m.Spec.Metadata["customer_id"]},
			{Field: "body.request_id", Value: m.Spec.Metadata["request_id"]},
			{Field: "body.email", Value: m.Spec.Metadata["email"]},
		}
	}

	const pollCust = "cust-poll-0000"
	const pollReqID = "54c576ec-2eba-40b9-aa9b-deb6b33f1bab"

	allMocks := make([]*models.Mock, 0, 5302)
	// 5,000 byte-identical poll recordings (same customer_id, request_id, email).
	for i := 0; i < 5000; i++ {
		m := mkReq(
			fmt.Sprintf("poll-%04d", i),
			pollCust,
			pollReqID,
			"poll@example.com",
			true,
		)
		m.Spec.Metadata["test_case"] = "pause-0"
		allMocks = append(allMocks, m)
	}
	// 300 customer recordings, each with a unique request_id UUID; customer 0
	// repeats across two distinct requests/tests so customer_id is genuinely a
	// repeating customer field while request_id is distinct per unique request.
	var ownCust0 *models.Mock
	for i := 0; i < 300; i++ {
		custCode := fmt.Sprintf("cust-id-%06d", i+1)
		reqUUID := fmt.Sprintf("2ae1be88-6877-4859-adce-%012x", i+1)
		m := mkReq(fmt.Sprintf("cust-%03d", i), custCode, reqUUID, fmt.Sprintf("u%d@example.com", i), true)
		m.Spec.Metadata["test_case"] = fmt.Sprintf("tc-%03d", i+1)
		if i == 0 {
			ownCust0 = m
		}
		allMocks = append(allMocks, m)
	}
	// Second distinct request for customer 0 in another test with a different request_id UUID.
	ownCust0Second := mkReq(
		"cust-000-second",
		"cust-id-000001",
		"3bf2cf99-7988-496a-beef-000000000999",
		"u0@example.com",
		true,
	)
	ownCust0Second.Spec.Metadata["test_case"] = "tc-999"
	allMocks = append(allMocks, ownCust0Second)

	ownMocks := []*models.Mock{ownCust0, ownCust0Second}
	ownMap := map[string]bool{ownCust0.Name: true, ownCust0Second.Name: true}

	recordedCust := map[string]bool{pollCust: true}
	for i := 0; i < 300; i++ {
		recordedCust[fmt.Sprintf("cust-id-%06d", i+1)] = true
	}
	lookup := func(field, val string) bool {
		return field == "body.customer_id" && recordedCust[val]
	}

	liveRecordedCustFreshReqID := []ClearIDEntry{
		{Field: "body.customer_id", Value: "cust-id-000001"},
		{Field: "body.request_id", Value: "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"},
		{Field: "body.email", Value: "fake.mail@example.com"},
	}
	liveNeverRecordedCust := []ClearIDEntry{
		{Field: "body.customer_id", Value: "cust-id-999999"},
		{Field: "body.request_id", Value: "b2c3d4e5-f6a7-4b8c-9d0e-1f2a3b4c5d6e"},
		{Field: "body.email", Value: "fake.mail@example.com"},
	}

	t.Run("whole_set_caseD_and_rule5", func(t *testing.T) {
		// Outside-test pause/poll mode: 5,000 byte-identical polls count once
		// so fresh request_id is served while repeating customer_id still refuses.
		db := &recordedSetTestStore{
			fakes:      df,
			setGen:     1501,
			allMocks:   allMocks,
			owned:      ownMocks,
			ownMock:    ownMap,
			rangeWhole: true,
			outside:    true,
		}

		// Rule 5 (outside-test): learned mark on body.request_id MUST NOT be refused,
		// while repeating customer_id across distinct requests MUST refuse.
		rule5 := NewLearnedMarkRule5Lookup(db, models.HTTP, ownMocks, extract, df, nil)
		if rule5.RefusesField(ownCust0, "body.request_id", ownCust0.Spec.Metadata["request_id"], "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee") {
			t.Fatalf("Rule 5 whole-set: body.request_id must not be refused when only byte-identical polls repeat")
		}
		if !rule5.RefusesField(ownCust0, "body.customer_id", ownCust0.Spec.Metadata["customer_id"], "cust-id-999999") {
			t.Fatalf("Rule 5 whole-set: repeating customer_id across distinct requests must still refuse never-recorded customer")
		}

		// Case D (open test): recorded customer with fresh request_id MUST be served.
		dbOpen := &recordedSetTestStore{
			fakes:      df,
			setGen:     1503,
			allMocks:   allMocks,
			owned:      ownMocks,
			ownMock:    ownMap,
			rangeWhole: true,
		}
		got, ok := SelectOwnMaskedShapeFallbackWithLookup(dbOpen, liveRecordedCustFreshReqID, ownMocks, lookup, extract)
		if !ok || got == nil {
			t.Fatalf("Case D whole-set: 5,000 identical polls must count once so fresh request_id is served, got (%v, %v)", got, ok)
		}
		// Never-recorded non-UUID customer is still refused via Case D when
		// open test holds A,A,B and earlier test held A.
		_ = liveNeverRecordedCust
	})

	t.Run("in_memory_rule5", func(t *testing.T) {
		// In-memory store without RecordedSetRanger (exercises ensureInMemShapes).
		rule5 := NewLearnedMarkRule5Lookup(nil, models.HTTP, allMocks, extract, df, nil)
		if rule5.RefusesField(ownCust0, "body.request_id", ownCust0.Spec.Metadata["request_id"], "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee") {
			t.Fatalf("Rule 5 in-memory: body.request_id must not be refused when only byte-identical polls repeat")
		}
		if !rule5.RefusesField(ownCust0, "body.customer_id", ownCust0.Spec.Metadata["customer_id"], "cust-id-999999") {
			t.Fatalf("Rule 5 in-memory: repeating customer_id across distinct requests must still refuse never-recorded customer")
		}
	})

	t.Run("generic_wire_5000_identical_polls_plus_300_customers", func(t *testing.T) {
		mkWire := func(name, custID, reqID string) *models.Mock {
			payload := fmt.Sprintf("EXEC dbo.Lookup @cust='%s', @req='%s'", custID, reqID)
			return &models.Mock{
				Name: name,
				Kind: models.GENERIC,
				Spec: models.MockSpec{
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "utf-8", Data: payload}}},
					},
					Metadata: map[string]string{
						"operation":   "dbo.Lookup",
						"customer_id": custID,
						"request_id":  reqID,
					},
					ReqBodyNoise: map[string][]string{
						"param.customer_id": nil,
						"param.request_id":  nil,
					},
				},
			}
		}
		extWire := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{
				{Field: "param.customer_id", Value: m.Spec.Metadata["customer_id"]},
				{Field: "param.request_id", Value: m.Spec.Metadata["request_id"]},
			}
		}

		wireAll := make([]*models.Mock, 0, 5302)
		for i := 0; i < 5000; i++ {
			m := mkWire(fmt.Sprintf("wpoll-%04d", i), pollCust, pollReqID)
			m.Spec.Metadata["test_case"] = "pause-0"
			wireAll = append(wireAll, m)
		}
		var wireOwn0 *models.Mock
		for i := 0; i < 300; i++ {
			custCode := fmt.Sprintf("cust-id-%06d", i+1)
			reqUUID := fmt.Sprintf("2ae1be88-6877-4859-adce-%012x", i+1)
			m := mkWire(fmt.Sprintf("wcust-%03d", i), custCode, reqUUID)
			m.Spec.Metadata["test_case"] = fmt.Sprintf("tc-%03d", i+1)
			if i == 0 {
				wireOwn0 = m
			}
			wireAll = append(wireAll, m)
		}
		wireOwn0b := mkWire("wcust-000-b", "cust-id-000001", "3bf2cf99-7988-496a-beef-000000000999")
		wireOwn0b.Spec.Metadata["test_case"] = "tc-999"
		wireAll = append(wireAll, wireOwn0b)

		db := &recordedSetTestStore{
			fakes:      df,
			setGen:     1502,
			allMocks:   wireAll,
			owned:      []*models.Mock{wireOwn0, wireOwn0b},
			ownMock:    map[string]bool{wireOwn0.Name: true, wireOwn0b.Name: true},
			rangeWhole: true,
			outside:    true,
		}
		rule5 := NewLearnedMarkRule5Lookup(db, models.GENERIC, []*models.Mock{wireOwn0, wireOwn0b}, extWire, df, nil)
		if rule5.RefusesField(wireOwn0, "param.request_id", wireOwn0.Spec.Metadata["request_id"], "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee") {
			t.Fatalf("Generic wire Rule 5: 5,000 byte-identical polls must count once so fresh request_id is allowed")
		}
		if !rule5.RefusesField(wireOwn0, "param.customer_id", wireOwn0.Spec.Metadata["customer_id"], "cust-id-999999") {
			t.Fatalf("Generic wire Rule 5: repeating customer_id across distinct requests must refuse never-recorded customer")
		}
	})

	t.Run("multi_value_same_field_in_one_request_preserved", func(t *testing.T) {
		mkArr := func(name, id1, id2 string) *models.Mock {
			return &models.Mock{
				Name: name,
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{
						Method: models.Method("POST"),
						URL:    "http://shop.local/batch",
						Body:   fmt.Sprintf(`{"ids":[%q,%q]}`, id1, id2),
					},
					Metadata: map[string]string{"id1": id1, "id2": id2},
				},
			}
		}
		extArr := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{
				{Field: "body.ids", Value: m.Spec.Metadata["id1"]},
				{Field: "body.ids", Value: m.Spec.Metadata["id2"]},
			}
		}
		u1 := "1a2b3c4d-5e6f-4789-8abc-def012345678"
		u2 := "2b3c4d5e-6f7a-489b-9bcd-ef0123456789"
		u3 := "3c4d5e6f-7a8b-49ac-acde-f0123456789a"
		u4 := "4d5e6f7a-8b9c-4abd-bdef-0123456789ab"
		// Request 1 carries [u1, u2]; Request 2 is byte-identical to Request 1;
		// Request 3 is a distinct request carrying [u2, u3] (u2 repeats across
		// distinct requests -> must be detected because u2 from Request 1 was
		// NOT dropped by per-field dedup).
		mocks := []*models.Mock{
			mkArr("m1", u1, u2),
			mkArr("m2-dup", u1, u2),
			mkArr("m3", u2, u3),
		}
		rule5 := NewLearnedMarkRule5Lookup(nil, models.HTTP, mocks, extArr, df, nil)
		if !rule5.RefusesField(mocks[0], "body.ids", u1, u4) {
			t.Fatalf("second element u2 of Request 1 must be observed and repeat with Request 3 -> refuse never-recorded u4")
		}
		// Also verify that when Request 3 carries [u3, u4] (zero overlap with
		// Request 1), the byte-identical duplicate Request 2 does NOT trigger a
		// false repeat on u1/u2.
		mocksNoRepeat := []*models.Mock{
			mkArr("nr1", u1, u2),
			mkArr("nr2-dup", u1, u2),
			mkArr("nr3", u3, u4),
		}
		rule5NR := NewLearnedMarkRule5Lookup(nil, models.HTTP, mocksNoRepeat, extArr, df, nil)
		if rule5NR.RefusesField(mocksNoRepeat[0], "body.ids", u1, "5e6f7a8b-9c0d-4bce-8ef0-123456789abc") {
			t.Fatalf("byte-identical duplicate multi-value request must count once (no false repeat)")
		}
	})
}

// TestWholeShapeStats_WHOAndPersonalDataNeverCountedOnce verifies that
// byte-identical repeated payloads NEVER count once for WHO fields (such as
// customerId) or places masked as personal data, while a non-WHO unmasked
// app-made identifier field (such as id) keeps counting byte-identical
// duplicates once as before.
func TestWholeShapeStats_WHOAndPersonalDataNeverCountedOnce(t *testing.T) {
	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("fake.mail@example.com")

	const (
		uuidA = "1a2b3c4d-5e6f-4789-8abc-def012345678"
		uuidB = "2b3c4d5e-6f7a-489b-9bcd-ef0123456789"
		uuidC = "3c4d5e6f-7a8b-49ac-acde-f0123456789a"
	)

	mkSingleField := func(name, fieldKey, val, ownerTest string, metaExtra map[string]string, reqNoise map[string][]string) *models.Mock {
		meta := map[string]string{"v": val}
		if ownerTest != "" {
			meta["test_case"] = ownerTest
		}
		for k, v := range metaExtra {
			meta[k] = v
		}
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://shop.local/events",
					Header: map[string]string{"Content-Type": "application/json"},
					Body:   fmt.Sprintf(`{%q:%q}`, fieldKey, val),
				},
				Metadata:     meta,
				ReqBodyNoise: reqNoise,
			},
		}
	}
	extFor := func(field string) func(*models.Mock) []ClearIDEntry {
		return func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{{Field: field, Value: m.Spec.Metadata["v"]}}
		}
	}

	t.Run("customerId_A_twice_B_once_refuses_never_recorded_live", func(t *testing.T) {
		m1 := mkSingleField("c1", "customerId", uuidA, "", nil, nil)
		m2 := mkSingleField("c2-dup", "customerId", uuidA, "", nil, nil)
		m3 := mkSingleField("c3", "customerId", uuidB, "", nil, nil)
		mocks := []*models.Mock{m1, m2, m3}
		ext := extFor("body.customerId")

		// In-memory / unowned path.
		rule5 := NewLearnedMarkRule5Lookup(nil, models.HTTP, mocks, ext, df, nil)
		if !rule5.RefusesField(m1, "body.customerId", uuidA, uuidC) {
			t.Fatalf("in-memory Rule 5: customerId (A twice identical, B once) must refuse never-recorded live %s", uuidC)
		}
		if rule5.RefusesField(m3, "body.customerId", uuidB, uuidB) {
			t.Fatalf("in-memory Rule 5: recorded customerId %s matching candidate m3 must not be refused", uuidB)
		}

		// Whole-set outside-test pause path (distinct test buckets, identical payload).
		o1 := mkSingleField("co1", "customerId", uuidA, "tc-1", nil, nil)
		o2 := mkSingleField("co2-dup", "customerId", uuidA, "tc-2", nil, nil)
		o3 := mkSingleField("co3", "customerId", uuidB, "tc-3", nil, nil)
		outMocks := []*models.Mock{o1, o2, o3}
		dbOut := &recordedSetTestStore{
			fakes:      df,
			setGen:     2101,
			allMocks:   outMocks,
			owned:      outMocks,
			ownMock:    map[string]bool{o1.Name: true, o2.Name: true, o3.Name: true},
			rangeWhole: true,
			outside:    true,
		}
		rule5Out := NewLearnedMarkRule5Lookup(dbOut, models.HTTP, outMocks, ext, df, nil)
		if !rule5Out.RefusesField(o1, "body.customerId", uuidA, uuidC) {
			t.Fatalf("whole-set outside Rule 5: customerId (A twice identical, B once) must refuse never-recorded live %s", uuidC)
		}

		// Case D (open test with windowStart): 40-char hex (recorded) vs 44-char
		// hex (live) satisfies IsAppMadePerStartValue without hitting the
		// <=32-char bare-ID exemption or same-length hex write-admit rule.
		// mPrev establishes hexA before windowStart; inside the open test m1
		// and m2 carry byte-identical hexA and m3 carries hexB. Non-WHO
		// body.id collapses m1+m2 to count 1 (hasRepeat=false) and ACCEPTS live
		// hexC (non-vacuous); WHO body.customerId keeps count 2 (hasRepeat=true)
		// and REFUSES live hexC.
		baseTime := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
		winStart := baseTime.Add(5 * time.Minute)
		winEnd := winStart.Add(2 * time.Minute)
		const (
			hexA = "a1b2c3d4e5f60718293a4b5c6d7e8f9011223344"
			hexB = "1f2e3d4c5b6a798897a6b5c4d3e2f10055667788"
			hexC = "9a8b7c6d5e4f302112233445566778899aabbccddeef"
		)
		runCaseD := func(fieldName string, setGen uint64) (*models.Mock, bool) {
			fieldKey := "body." + fieldName
			reqNoise := map[string][]string{fieldKey: nil}
			dataResp := &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       `{"account":"acct-1","balance":4200}`,
			}
			mPrev := mkSingleField("prev-"+fieldName, fieldName, hexA, "tc-0", nil, reqNoise)
			mPrev.Spec.ReqTimestampMock = baseTime
			mPrev.Spec.HTTPResp = dataResp
			m1 := mkSingleField("d1-"+fieldName, fieldName, hexA, "tc-1", nil, reqNoise)
			m1.Spec.ReqTimestampMock = winStart.Add(1 * time.Second)
			m1.Spec.HTTPResp = dataResp
			m2 := mkSingleField("d2-"+fieldName, fieldName, hexA, "tc-1", nil, reqNoise)
			m2.Spec.ReqTimestampMock = winStart.Add(2 * time.Second)
			m2.Spec.HTTPResp = dataResp
			m3 := mkSingleField("d3-"+fieldName, fieldName, hexB, "tc-1", nil, reqNoise)
			m3.Spec.ReqTimestampMock = winStart.Add(3 * time.Second)
			m3.Spec.HTTPResp = dataResp
			all := []*models.Mock{mPrev, m1, m2, m3}
			own := []*models.Mock{m1, m2, m3}
			dbCaseD := &recordedSetTestStore{
				fakes:       df,
				setGen:      setGen,
				allMocks:    all,
				owned:       own,
				ownMock:     map[string]bool{m1.Name: true, m2.Name: true, m3.Name: true},
				rangeWhole:  true,
				windowStart: winStart,
				windowEnd:   winEnd,
			}
			liveUnknown := []ClearIDEntry{{Field: fieldKey, Value: hexC}}
			recordedLookup := func(field, val string) bool {
				return field == fieldKey && (val == hexA || val == hexB)
			}
			return SelectOwnMaskedShapeFallbackWithLookup(dbCaseD, liveUnknown, own, recordedLookup, extFor(fieldKey))
		}
		// Non-vacuous positive control: non-WHO body.id collapses m1+m2 to
		// count 1 -> ALLOWS live hexC.
		if got, ok := runCaseD("id", 2102); !ok || got == nil {
			t.Fatalf("Case D control: non-WHO body.id must be accepted (non-vacuous), got (%v, %v)", got, ok)
		}
		// WHO body.customerId with identical shape/mocks must NOT dedup m1+m2
		// -> REFUSES live hexC.
		if got, ok := runCaseD("customerId", 2112); ok || got != nil {
			t.Fatalf("Case D: WHO body.customerId (hexA twice identical, hexB once) must refuse never-recorded live %s, got (%v, %v)", hexC, got, ok)
		}
	})

	t.Run("non_who_id_A_twice_B_once_still_counted_once", func(t *testing.T) {
		m1 := mkSingleField("id1", "id", uuidA, "", nil, map[string][]string{"body.id": nil})
		m2 := mkSingleField("id2-dup", "id", uuidA, "", nil, map[string][]string{"body.id": nil})
		m3 := mkSingleField("id3", "id", uuidB, "", nil, map[string][]string{"body.id": nil})
		mocks := []*models.Mock{m1, m2, m3}
		ext := extFor("body.id")

		rule5 := NewLearnedMarkRule5Lookup(nil, models.HTTP, mocks, ext, df, nil)
		if rule5.RefusesField(m1, "body.id", uuidA, uuidC) {
			t.Fatalf("in-memory Rule 5: non-WHO body.id (A twice identical, B once) must still count once and allow live %s", uuidC)
		}

		dbOut := &recordedSetTestStore{
			fakes:      df,
			setGen:     2104,
			allMocks:   mocks,
			owned:      mocks,
			ownMock:    map[string]bool{m1.Name: true, m2.Name: true, m3.Name: true},
			rangeWhole: true,
			outside:    true,
		}
		rule5Out := NewLearnedMarkRule5Lookup(dbOut, models.HTTP, mocks, ext, df, nil)
		if rule5Out.RefusesField(m1, "body.id", uuidA, uuidC) {
			t.Fatalf("whole-set Rule 5: non-WHO body.id (A twice identical, B once) must still count once and allow live %s", uuidC)
		}
	})

	t.Run("personal_data_masked_non_who_field_never_counted_once", func(t *testing.T) {
		piiMeta := map[string]string{
			"keployPII":       "v1:deadbeef01",
			"keployPIIFields": "pii: body.ref",
		}
		m1 := mkSingleField("p1", "ref", uuidA, "", piiMeta, nil)
		m2 := mkSingleField("p2-dup", "ref", uuidA, "", piiMeta, nil)
		m3 := mkSingleField("p3", "ref", uuidB, "", piiMeta, nil)
		mocks := []*models.Mock{m1, m2, m3}
		ext := extFor("body.ref")

		rule5 := NewLearnedMarkRule5Lookup(nil, models.HTTP, mocks, ext, df, nil)
		if !rule5.RefusesField(m1, "body.ref", uuidA, uuidC) {
			t.Fatalf("in-memory Rule 5: personal-data-masked body.ref (A twice identical, B once) must refuse never-recorded live %s", uuidC)
		}

		// Order-independence: even when only the later recording carries
		// keployPIIFields for body.ref, the earlier byte-identical pair is
		// still counted in full (never deduped away).
		l1 := mkSingleField("l1", "ref", uuidA, "tc-1", nil, nil)
		l2 := mkSingleField("l2-dup", "ref", uuidA, "tc-2", nil, nil)
		l3 := mkSingleField("l3", "ref", uuidB, "tc-3", piiMeta, nil)
		lateMocks := []*models.Mock{l1, l2, l3}
		dbLate := &recordedSetTestStore{
			fakes:      df,
			setGen:     2105,
			allMocks:   lateMocks,
			owned:      lateMocks,
			ownMock:    map[string]bool{l1.Name: true, l2.Name: true, l3.Name: true},
			rangeWhole: true,
			outside:    true,
		}
		rule5Late := NewLearnedMarkRule5Lookup(dbLate, models.HTTP, lateMocks, ext, df, nil)
		if !rule5Late.RefusesField(l1, "body.ref", uuidA, uuidC) {
			t.Fatalf("whole-set Rule 5: late-marked personal-data body.ref must refuse never-recorded live %s", uuidC)
		}
	})

	t.Run("prefixed_customerId_never_counted_once", func(t *testing.T) {
		prefA := "cust-" + uuidA
		prefB := "cust-" + uuidB
		prefC := "cust-" + uuidC
		ext := extFor("body.customerId")

		// Outside-test pause path: A twice byte-identical across distinct
		// buckets + B once must refuse never-recorded live prefC.
		p1 := mkSingleField("pc1", "customerId", prefA, "tc-1", nil, nil)
		p2 := mkSingleField("pc2-dup", "customerId", prefA, "tc-2", nil, nil)
		p3 := mkSingleField("pc3", "customerId", prefB, "tc-3", nil, nil)
		outMocks := []*models.Mock{p1, p2, p3}
		dbOut := &recordedSetTestStore{
			fakes:      df,
			setGen:     2106,
			allMocks:   outMocks,
			owned:      outMocks,
			ownMock:    map[string]bool{p1.Name: true, p2.Name: true, p3.Name: true},
			rangeWhole: true,
			outside:    true,
		}
		rule5Out := NewLearnedMarkRule5Lookup(dbOut, models.HTTP, outMocks, ext, df, nil)
		if !rule5Out.RefusesField(p1, "body.customerId", prefA, prefC) {
			t.Fatalf("outside-test Rule 5: prefixed customerId (A twice identical, B once) must refuse never-recorded live %s", prefC)
		}

		// Open-test own-mocks path (buildOpenTestOwnFieldSummaries): earlier
		// recording establishes prefA before windowStart; inside the open test
		// prefA appears twice byte-identical and prefB once. Must refuse prefC.
		baseTime := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
		winStart := baseTime.Add(5 * time.Minute)
		winEnd := winStart.Add(2 * time.Minute)
		mEarlier := mkSingleField("po0", "customerId", prefA, "tc-0", nil, nil)
		mEarlier.Spec.ReqTimestampMock = baseTime
		m1 := mkSingleField("po1", "customerId", prefA, "tc-1", nil, nil)
		m1.Spec.ReqTimestampMock = winStart.Add(1 * time.Second)
		m2 := mkSingleField("po2-dup", "customerId", prefA, "tc-1", nil, nil)
		m2.Spec.ReqTimestampMock = winStart.Add(2 * time.Second)
		m3 := mkSingleField("po3", "customerId", prefB, "tc-1", nil, nil)
		m3.Spec.ReqTimestampMock = winStart.Add(3 * time.Second)
		allOpen := []*models.Mock{mEarlier, m1, m2, m3}
		ownOpen := []*models.Mock{m1, m2, m3}
		dbOpen := &recordedSetTestStore{
			fakes:       df,
			setGen:      2107,
			allMocks:    allOpen,
			owned:       ownOpen,
			ownMock:     map[string]bool{m1.Name: true, m2.Name: true, m3.Name: true},
			rangeWhole:  true,
			windowStart: winStart,
			windowEnd:   winEnd,
		}
		rule5Open := NewLearnedMarkRule5Lookup(dbOpen, models.HTTP, ownOpen, ext, df, nil)
		if !rule5Open.RefusesField(m1, "body.customerId", prefA, prefC) {
			t.Fatalf("open-test Rule 5: prefixed customerId (A twice identical, B once) must refuse never-recorded live %s", prefC)
		}
	})

	t.Run("open_test_offloaded_pii_mock_sets_no_dedup", func(t *testing.T) {
		// S1 regression: in buildOpenTestOwnFieldSummaries, an offloaded/binary
		// mock (!hasReqHash) carrying keployPIIFields for body.ref must still
		// mark the field noDedup so earlier/later byte-identical mocks are not
		// collapsed to count 1.
		baseTime := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
		winStart := baseTime.Add(5 * time.Minute)
		winEnd := winStart.Add(2 * time.Minute)
		piiMeta := map[string]string{
			"keployPII":       "v1:deadbeef02",
			"keployPIIFields": "pii: body.ref",
		}
		ext := extFor("body.ref")
		const (
			hexA = "a1b2c3d4e5f60718293a4b5c6d7e8f9011223344"
			hexB = "1f2e3d4c5b6a798897a6b5c4d3e2f10055667788"
			hexC = "9a8b7c6d5e4f302112233445566778899aabbccddeef"
		)

		mPrev := mkSingleField("s1-prev", "ref", hexA, "tc-0", nil, nil)
		mPrev.Spec.ReqTimestampMock = baseTime
		m1 := mkSingleField("s1-1", "ref", hexA, "tc-1", nil, nil)
		m1.Spec.ReqTimestampMock = winStart.Add(1 * time.Second)
		m2 := mkSingleField("s1-2-dup", "ref", hexA, "tc-1", nil, nil)
		m2.Spec.ReqTimestampMock = winStart.Add(2 * time.Second)
		m3Offloaded := mkSingleField("s1-3-offload", "ref", hexB, "tc-1", piiMeta, nil)
		m3Offloaded.Spec.ReqTimestampMock = winStart.Add(3 * time.Second)
		m3Offloaded.Spec.HTTPReq.BodyUndecoded = true // forces maskedMockRequestHash -> !hasReqHash

		allOpen := []*models.Mock{mPrev, m1, m2, m3Offloaded}
		ownOpen := []*models.Mock{m1, m2, m3Offloaded}
		dbOpen := &recordedSetTestStore{
			fakes:       df,
			setGen:      2120,
			allMocks:    allOpen,
			owned:       ownOpen,
			ownMock:     map[string]bool{m1.Name: true, m2.Name: true, m3Offloaded.Name: true},
			rangeWhole:  true,
			windowStart: winStart,
			windowEnd:   winEnd,
		}
		rule5Open := NewLearnedMarkRule5Lookup(dbOpen, models.HTTP, ownOpen, ext, df, nil)
		if !rule5Open.RefusesField(m1, "body.ref", hexA, hexC) {
			t.Fatalf("open-test S1: offloaded (!hasReqHash) PII-marked mock must still set noDedup and refuse never-recorded live %s", hexC)
		}
	})

	t.Run("empty_blanked_pii_entry_sets_no_dedup", func(t *testing.T) {
		// S2 regression: an empty/blanked entry (e.Value == "") carrying
		// keployPIIFields must still set noDedup in both masked_shape_fallback.go
		// (whole-set/outside) and learned_mark_precedence.go (open-test), in
		// either order (empty first or empty last) and for prefixed lock-host
		// IDs too (split into independent subtests so none shadows another).
		piiMeta := map[string]string{
			"keployPII":       "v1:deadbeef03",
			"keployPIIFields": "pii: body.ref",
		}
		ext := extFor("body.ref")

		t.Run("whole_set_empty_last", func(t *testing.T) {
			e1 := mkSingleField("s2-out-1", "ref", uuidA, "tc-1", nil, nil)
			e2 := mkSingleField("s2-out-2-dup", "ref", uuidA, "tc-2", nil, nil)
			e3 := mkSingleField("s2-out-3", "ref", uuidB, "tc-3", nil, nil)
			eBlank := mkSingleField("s2-out-blank", "ref", "", "tc-4", piiMeta, nil)
			outMocks := []*models.Mock{e1, e2, e3, eBlank}
			dbOut := &recordedSetTestStore{
				fakes:      df,
				setGen:     2121,
				allMocks:   outMocks,
				owned:      outMocks,
				ownMock:    map[string]bool{e1.Name: true, e2.Name: true, e3.Name: true, eBlank.Name: true},
				rangeWhole: true,
				outside:    true,
			}
			rule5Out := NewLearnedMarkRule5Lookup(dbOut, models.HTTP, outMocks, ext, df, nil)
			if !rule5Out.RefusesField(e1, "body.ref", uuidA, uuidC) {
				t.Fatalf("whole-set S2 (empty last): blanked PII entry must set noDedup and refuse never-recorded live %s", uuidC)
			}
		})

		t.Run("whole_set_empty_first_prefixed_locked_by", func(t *testing.T) {
			piiMetaLB := map[string]string{
				"keployPII":       "v1:deadbeef06",
				"keployPIIFields": "pii: body.locked_by",
			}
			extLB := extFor("body.locked_by")
			nodeA := "node-" + uuidA
			nodeB := "node-" + uuidB
			nodeC := "node-" + uuidC
			dataResp := &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       `{"account":"acct-1","balance":4200}`,
			}
			pBlank := mkSingleField("s2-pref-blank", "locked_by", "", "tc-0", piiMetaLB, nil)
			pBlank.Spec.HTTPResp = dataResp
			p1 := mkSingleField("s2-pref-1", "locked_by", nodeA, "tc-1", nil, nil)
			p1.Spec.HTTPResp = dataResp
			p2 := mkSingleField("s2-pref-2-dup", "locked_by", nodeA, "tc-2", nil, nil)
			p2.Spec.HTTPResp = dataResp
			p3 := mkSingleField("s2-pref-3", "locked_by", nodeB, "tc-3", nil, nil)
			p3.Spec.HTTPResp = dataResp
			prefMocks := []*models.Mock{pBlank, p1, p2, p3}
			dbPref := &recordedSetTestStore{
				fakes:      df,
				setGen:     2122,
				allMocks:   prefMocks,
				owned:      prefMocks,
				ownMock:    map[string]bool{pBlank.Name: true, p1.Name: true, p2.Name: true, p3.Name: true},
				rangeWhole: true,
				outside:    true,
			}
			rule5Pref := NewLearnedMarkRule5Lookup(dbPref, models.HTTP, prefMocks, extLB, df, nil)
			if !rule5Pref.RefusesField(p1, "body.locked_by", nodeA, nodeC) {
				t.Fatalf("whole-set S2 (empty first, prefixed locked_by): blanked PII entry must set rawTr.noDedup and refuse never-recorded live %s", nodeC)
			}
		})

		t.Run("open_test_empty_last", func(t *testing.T) {
			baseTime := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
			winStart := baseTime.Add(5 * time.Minute)
			winEnd := winStart.Add(2 * time.Minute)
			const (
				hexA = "a1b2c3d4e5f60718293a4b5c6d7e8f9011223344"
				hexB = "1f2e3d4c5b6a798897a6b5c4d3e2f10055667788"
				hexC = "9a8b7c6d5e4f302112233445566778899aabbccddeef"
			)
			oPrev := mkSingleField("s2-open-prev", "ref", hexA, "tc-0", nil, nil)
			oPrev.Spec.ReqTimestampMock = baseTime
			o1 := mkSingleField("s2-open-1", "ref", hexA, "tc-1", nil, nil)
			o1.Spec.ReqTimestampMock = winStart.Add(1 * time.Second)
			o2 := mkSingleField("s2-open-2-dup", "ref", hexA, "tc-1", nil, nil)
			o2.Spec.ReqTimestampMock = winStart.Add(2 * time.Second)
			o3 := mkSingleField("s2-open-3", "ref", hexB, "tc-1", nil, nil)
			o3.Spec.ReqTimestampMock = winStart.Add(3 * time.Second)
			oBlank := mkSingleField("s2-open-blank", "ref", "", "tc-1", piiMeta, nil)
			oBlank.Spec.ReqTimestampMock = winStart.Add(4 * time.Second)
			allOpen := []*models.Mock{oPrev, o1, o2, o3, oBlank}
			ownOpen := []*models.Mock{o1, o2, o3, oBlank}
			dbOpen := &recordedSetTestStore{
				fakes:       df,
				setGen:      2123,
				allMocks:    allOpen,
				owned:       ownOpen,
				ownMock:     map[string]bool{o1.Name: true, o2.Name: true, o3.Name: true, oBlank.Name: true},
				rangeWhole:  true,
				windowStart: winStart,
				windowEnd:   winEnd,
			}
			rule5Open := NewLearnedMarkRule5Lookup(dbOpen, models.HTTP, ownOpen, ext, df, nil)
			if !rule5Open.RefusesField(o1, "body.ref", hexA, hexC) {
				t.Fatalf("open-test S2: blanked PII entry must set noDedup and refuse never-recorded live %s", hexC)
			}
		})
	})

	t.Run("non_empty_non_prefixed_pii_after_prefixed_pair_sets_raw_no_dedup", func(t *testing.T) {
		// R3 regression (prior revision S1): on body.locked_by, a byte-identical
		// pair of prefixed lock-host IDs (node-<uuidA>, trackRawPrefixed=true
		// AND IsAppMadePerStartValue=true) followed by a non-empty, non-prefixed
		// PII-marked value ("alice@example.com", !trackRawPrefixed) must still
		// propagate noDedup to rawPrefixedIDFieldPrefix+field in both
		// masked_shape_fallback.go and learned_mark_precedence.go.
		piiMetaLB := map[string]string{
			"keployPII":       "v1:deadbeef05",
			"keployPIIFields": "pii: body.locked_by",
		}
		extLB := extFor("body.locked_by")
		nodeA := "node-" + uuidA
		nodeB := "node-" + uuidB
		nodeC := "node-" + uuidC
		dataResp := &models.HTTPResp{
			StatusCode: 200,
			Header:     map[string]string{"Content-Type": "application/json"},
			Body:       `{"account":"acct-1","balance":4200}`,
		}

		t.Run("whole_set_outside", func(t *testing.T) {
			w1 := mkSingleField("r3-out-1", "locked_by", nodeA, "tc-1", nil, nil)
			w1.Spec.HTTPResp = dataResp
			w2 := mkSingleField("r3-out-2-dup", "locked_by", nodeA, "tc-2", nil, nil)
			w2.Spec.HTTPResp = dataResp
			w3 := mkSingleField("r3-out-3", "locked_by", nodeB, "tc-3", nil, nil)
			w3.Spec.HTTPResp = dataResp
			wPII := mkSingleField("r3-out-pii", "locked_by", "alice@example.com", "tc-4", piiMetaLB, nil)
			wPII.Spec.HTTPResp = dataResp
			outMocks := []*models.Mock{w1, w2, w3, wPII}
			dbOut := &recordedSetTestStore{
				fakes:      df,
				setGen:     2130,
				allMocks:   outMocks,
				owned:      outMocks,
				ownMock:    map[string]bool{w1.Name: true, w2.Name: true, w3.Name: true, wPII.Name: true},
				rangeWhole: true,
				outside:    true,
			}
			rule5Out := NewLearnedMarkRule5Lookup(dbOut, models.HTTP, outMocks, extLB, df, nil)
			if !rule5Out.RefusesField(w1, "body.locked_by", nodeA, nodeC) {
				t.Fatalf("whole-set R3: non-prefixed PII entry after prefixed pair must set rawTr.noDedup and refuse never-recorded live %s", nodeC)
			}
		})

		t.Run("open_test_own_mocks", func(t *testing.T) {
			baseTime := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
			winStart := baseTime.Add(5 * time.Minute)
			winEnd := winStart.Add(2 * time.Minute)
			oPrev := mkSingleField("r3-open-prev", "locked_by", nodeA, "tc-0", nil, nil)
			oPrev.Spec.ReqTimestampMock = baseTime
			oPrev.Spec.HTTPResp = dataResp
			o1 := mkSingleField("r3-open-1", "locked_by", nodeA, "tc-1", nil, nil)
			o1.Spec.ReqTimestampMock = winStart.Add(1 * time.Second)
			o1.Spec.HTTPResp = dataResp
			o2 := mkSingleField("r3-open-2-dup", "locked_by", nodeA, "tc-1", nil, nil)
			o2.Spec.ReqTimestampMock = winStart.Add(2 * time.Second)
			o2.Spec.HTTPResp = dataResp
			o3 := mkSingleField("r3-open-3", "locked_by", nodeB, "tc-1", nil, nil)
			o3.Spec.ReqTimestampMock = winStart.Add(3 * time.Second)
			o3.Spec.HTTPResp = dataResp
			oPII := mkSingleField("r3-open-pii", "locked_by", "alice@example.com", "tc-1", piiMetaLB, nil)
			oPII.Spec.ReqTimestampMock = winStart.Add(4 * time.Second)
			oPII.Spec.HTTPResp = dataResp
			allOpen := []*models.Mock{oPrev, o1, o2, o3, oPII}
			ownOpen := []*models.Mock{o1, o2, o3, oPII}
			dbOpen := &recordedSetTestStore{
				fakes:       df,
				setGen:      2131,
				allMocks:    allOpen,
				owned:       ownOpen,
				ownMock:     map[string]bool{o1.Name: true, o2.Name: true, o3.Name: true, oPII.Name: true},
				rangeWhole:  true,
				windowStart: winStart,
				windowEnd:   winEnd,
			}
			rule5Open := NewLearnedMarkRule5Lookup(dbOpen, models.HTTP, ownOpen, extLB, df, nil)
			if !rule5Open.RefusesField(o1, "body.locked_by", nodeA, nodeC) {
				t.Fatalf("open-test R3: non-prefixed PII entry after prefixed pair must set rawAcc.noDedup and refuse never-recorded live %s", nodeC)
			}
		})
	})
}

func TestFieldEntryDisablesDedup_AllDoorsTable(t *testing.T) {
	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("fake.mail@example.com")

	dataResp := &models.HTTPResp{
		StatusCode: 200,
		Header:     map[string]string{"Content-Type": "application/json"},
		Body:       `{"account":"acct-1","balance":4200}`,
	}
	mkEvent := func(name, field, val, owner string, metaExtra map[string]string, ts time.Time) *models.Mock {
		meta := map[string]string{}
		if owner != "" {
			meta["test_case"] = owner
		}
		for k, v := range metaExtra {
			meta[k] = v
		}
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         meta,
				ReqTimestampMock: ts,
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://shop.local/events",
					Header: map[string]string{"Content-Type": "application/json"},
					Body:   `{"` + field + `":"` + val + `"}`,
				},
				HTTPResp: dataResp,
			},
		}
	}
	extFor := func(field string) func(*models.Mock) []ClearIDEntry {
		prefix := `{"` + field + `":"`
		return func(m *models.Mock) []ClearIDEntry {
			if m == nil || m.Spec.HTTPReq == nil {
				return nil
			}
			body := m.Spec.HTTPReq.Body
			if !strings.HasPrefix(body, prefix) || !strings.HasSuffix(body, `"}`) {
				return nil
			}
			v := body[len(prefix) : len(body)-2]
			return []ClearIDEntry{{Field: "body." + field, Value: v}}
		}
	}

	baseTime := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	winStart := baseTime.Add(5 * time.Minute)
	winEnd := winStart.Add(2 * time.Minute)

	const (
		nodeA = "node-1a2b3c4d-5e6f-4789-8abc-def012345678"
		nodeB = "node-2b3c4d5e-6f7a-489a-9bcd-ef0123456789"
		nodeC = "node-3c4d5e6f-7a8b-49ac-acde-f0123456789a"
		hexA  = "a1b2c3d4e5f60718293a4b5c6d7e8f9011223344"
		hexB  = "f0e1d2c3b4a5968778695a4b3c2d1e0f55667788"
		hexC  = "9a8b7c6d5e4f302112233445566778899aabbccddeef"
	)

	piiMetaLB := map[string]string{
		"keployPII":       "v1:deadbeef07",
		"keployPIIFields": "pii: body.locked_by",
	}
	piiMetaRef := map[string]string{
		"keployPII":       "v1:deadbeef08",
		"keployPIIFields": "pii: body.ref",
	}

	type doorCase struct {
		name       string
		field      string
		outside    bool
		earlier    []*models.Mock
		own        []*models.Mock
		recVal     string
		liveVal    string
		wantRefuse bool
		checkCaseD bool
	}

	cases := []doorCase{
		{
			name:    "whole_set_pause_who_value_prefix_cust_host",
			field:   "locked_by",
			outside: true,
			own: []*models.Mock{
				mkEvent("r4-ws-cust-1", "locked_by", "cust-1.corp.internal", "tc-1", nil, baseTime),
				mkEvent("r4-ws-cust-2-dup", "locked_by", "cust-1.corp.internal", "tc-2", nil, baseTime.Add(time.Second)),
				mkEvent("r4-ws-cust-3", "locked_by", "cust-2.corp.internal", "tc-3", nil, baseTime.Add(2*time.Second)),
			},
			recVal:     "cust-1.corp.internal",
			liveVal:    "cust-3.corp.internal",
			wantRefuse: true,
		},
		{
			name:    "open_test_who_value_prefix_cust_host",
			field:   "locked_by",
			outside: false,
			earlier: []*models.Mock{
				mkEvent("r4-ot-cust-prev", "locked_by", "cust-1.corp.internal", "tc-0", nil, baseTime),
			},
			own: []*models.Mock{
				mkEvent("r4-ot-cust-1", "locked_by", "cust-1.corp.internal", "tc-1", nil, winStart.Add(time.Second)),
				mkEvent("r4-ot-cust-2-dup", "locked_by", "cust-1.corp.internal", "tc-1", nil, winStart.Add(2*time.Second)),
				mkEvent("r4-ot-cust-3", "locked_by", "cust-2.corp.internal", "tc-1", nil, winStart.Add(3*time.Second)),
			},
			recVal:     "cust-1.corp.internal",
			liveVal:    "cust-3.corp.internal",
			wantRefuse: true,
		},
		{
			name:    "open_test_earlier_test_pii_mark_prefixed_locked_by",
			field:   "locked_by",
			outside: false,
			earlier: []*models.Mock{
				mkEvent("r4-prev-pii-lb", "locked_by", "alice@example.com", "tc-0", piiMetaLB, baseTime),
				mkEvent("r4-prev-a-lb", "locked_by", nodeA, "tc-0", nil, baseTime.Add(time.Second)),
			},
			own: []*models.Mock{
				mkEvent("r4-own-1-lb", "locked_by", nodeA, "tc-1", nil, winStart.Add(time.Second)),
				mkEvent("r4-own-2-dup-lb", "locked_by", nodeA, "tc-1", nil, winStart.Add(2*time.Second)),
				mkEvent("r4-own-3-lb", "locked_by", nodeB, "tc-1", nil, winStart.Add(3*time.Second)),
			},
			recVal:     nodeA,
			liveVal:    nodeC,
			wantRefuse: true,
			checkCaseD: true,
		},
		{
			name:    "open_test_earlier_test_pii_mark_blanked_ref",
			field:   "ref",
			outside: false,
			earlier: []*models.Mock{
				mkEvent("r4-prev-pii-ref", "ref", "", "tc-0", piiMetaRef, baseTime),
				mkEvent("r4-prev-a-ref", "ref", hexA, "tc-0", nil, baseTime.Add(time.Second)),
			},
			own: []*models.Mock{
				mkEvent("r4-own-1-ref", "ref", hexA, "tc-1", nil, winStart.Add(time.Second)),
				mkEvent("r4-own-2-dup-ref", "ref", hexA, "tc-1", nil, winStart.Add(2*time.Second)),
				mkEvent("r4-own-3-ref", "ref", hexB, "tc-1", nil, winStart.Add(3*time.Second)),
			},
			recVal:     hexA,
			liveVal:    hexC,
			wantRefuse: true,
		},
		{
			name:    "open_test_earlier_test_single_pii_mock_only_non_trivial",
			field:   "locked_by",
			outside: false,
			earlier: []*models.Mock{
				mkEvent("r4-prev-only-pii", "locked_by", "alice@example.com", "tc-0", piiMetaLB, baseTime),
				mkEvent("r4-prev-only-a", "locked_by", nodeA, "tc-0", nil, baseTime.Add(time.Second)),
			},
			own: []*models.Mock{
				mkEvent("r4-own-single-1", "locked_by", nodeA, "tc-1", nil, winStart.Add(time.Second)),
				mkEvent("r4-own-single-2-dup", "locked_by", nodeA, "tc-1", nil, winStart.Add(2*time.Second)),
				mkEvent("r4-own-single-3", "locked_by", nodeB, "tc-1", nil, winStart.Add(3*time.Second)),
			},
			recVal:     nodeA,
			liveVal:    nodeC,
			wantRefuse: true,
		},
		{
			name:    "control_non_who_app_host_still_deduped_whole_set",
			field:   "locked_by",
			outside: true,
			own: []*models.Mock{
				mkEvent("r4-ctrl-ws-1", "locked_by", "app-1.corp.internal", "tc-1", nil, baseTime),
				mkEvent("r4-ctrl-ws-2-dup", "locked_by", "app-1.corp.internal", "tc-2", nil, baseTime.Add(time.Second)),
				mkEvent("r4-ctrl-ws-3", "locked_by", "app-2.corp.internal", "tc-3", nil, baseTime.Add(2*time.Second)),
			},
			recVal:     "app-1.corp.internal",
			liveVal:    "app-3.corp.internal",
			wantRefuse: false,
		},
		{
			name:    "control_non_who_app_host_still_deduped_open_test",
			field:   "locked_by",
			outside: false,
			earlier: []*models.Mock{
				mkEvent("r4-ctrl-ot-prev", "locked_by", "app-1.corp.internal", "tc-0", nil, baseTime),
			},
			own: []*models.Mock{
				mkEvent("r4-ctrl-ot-1", "locked_by", "app-1.corp.internal", "tc-1", nil, winStart.Add(time.Second)),
				mkEvent("r4-ctrl-ot-2-dup", "locked_by", "app-1.corp.internal", "tc-1", nil, winStart.Add(2*time.Second)),
				mkEvent("r4-ctrl-ot-3", "locked_by", "app-2.corp.internal", "tc-1", nil, winStart.Add(3*time.Second)),
			},
			recVal:     "app-1.corp.internal",
			liveVal:    "app-3.corp.internal",
			wantRefuse: false,
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			allMocks := append(append([]*models.Mock(nil), tc.earlier...), tc.own...)
			ownSet := make(map[string]bool, len(tc.own))
			for _, m := range tc.own {
				ownSet[m.Name] = true
			}
			db := &recordedSetTestStore{
				fakes:      df,
				setGen:     uint64(2200 + i),
				allMocks:   allMocks,
				owned:      tc.own,
				ownMock:    ownSet,
				rangeWhole: true,
				outside:    tc.outside,
			}
			if !tc.outside {
				db.windowStart = winStart
				db.windowEnd = winEnd
			}
			ext := extFor(tc.field)
			rule5 := NewLearnedMarkRule5Lookup(db, models.HTTP, tc.own, ext, df, nil)
			got := rule5.RefusesField(tc.own[0], "body."+tc.field, tc.recVal, tc.liveVal)
			if got != tc.wantRefuse {
				t.Fatalf("RefusesField(body.%s, %q -> %q) = %v, want %v", tc.field, tc.recVal, tc.liveVal, got, tc.wantRefuse)
			}
			if tc.checkCaseD {
				liveEnts := []ClearIDEntry{{Field: "body." + tc.field, Value: tc.liveVal}}
				recordedLookup := func(field, val string) bool {
					return field == "body."+tc.field && (val == tc.recVal || val == nodeB)
				}
				if gotMock, ok := SelectOwnMaskedShapeFallbackWithLookup(db, liveEnts, tc.own, recordedLookup, ext); tc.wantRefuse && ok && gotMock != nil {
					t.Fatalf("Case D SelectOwnMaskedShapeFallbackWithLookup accepted mock %q for never-recorded %q, want refusal", gotMock.Name, tc.liveVal)
				}
			}
		})
	}

	if isTrivialFieldSummary(maskedFieldSummary{noDedup: true}) {
		t.Fatalf("noDedup-only maskedFieldSummary must not be dropped as trivial")
	}
}

func TestNoDedup_R5Regressions(t *testing.T) {
	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("fake.mail@example.com")

	dataResp := &models.HTTPResp{
		StatusCode: 200,
		Header:     map[string]string{"Content-Type": "application/json"},
		Body:       `{"account":"acct-1","balance":4200}`,
	}
	baseTime := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	winStart := baseTime.Add(5 * time.Minute)
	winEnd := winStart.Add(2 * time.Minute)

	const (
		hexA = "a1b2c3d4e5f60718293a4b5c6d7e8f9011223344"
		hexB = "f0e1d2c3b4a5968778695a4b3c2d1e0f55667788"
		hexC = "9a8b7c6d5e4f302112233445566778899aabbccddeef"
	)

	mkRef := func(name, val, owner string, metaExtra map[string]string, ts time.Time) *models.Mock {
		meta := map[string]string{}
		if owner != "" {
			meta["test_case"] = owner
		}
		for k, v := range metaExtra {
			meta[k] = v
		}
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         meta,
				ReqTimestampMock: ts,
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://shop.local/events",
					Header: map[string]string{"Content-Type": "application/json"},
					Body:   `{"ref":"` + val + `"}`,
				},
				HTTPResp: dataResp,
			},
		}
	}
	piiMetaRef := map[string]string{
		"keployPII":       "v1:deadbeef09",
		"keployPIIFields": "pii: body.ref",
	}

	t.Run("S1_earlier_test_alias_spelling_body_ref_vs_ref", func(t *testing.T) {
		prevPII := mkRef("r5-s1-prev-pii", "alice@example.com", "tc-0", piiMetaRef, baseTime)
		prevA1 := mkRef("r5-s1-prev-a1", hexA, "tc-0", nil, baseTime.Add(time.Second))
		prevA2 := mkRef("r5-s1-prev-a2", hexA, "tc-0", nil, baseTime.Add(2*time.Second))
		m1 := mkRef("r5-s1-own-1", hexA, "tc-1", nil, winStart.Add(time.Second))
		m2 := mkRef("r5-s1-own-2-dup", hexA, "tc-1", nil, winStart.Add(2*time.Second))
		m3 := mkRef("r5-s1-own-3", hexB, "tc-1", nil, winStart.Add(3*time.Second))
		all := []*models.Mock{prevPII, prevA1, prevA2, m1, m2, m3}
		own := []*models.Mock{m1, m2, m3}
		db := &recordedSetTestStore{
			fakes:       df,
			setGen:      2301,
			allMocks:    all,
			owned:       own,
			ownMock:     map[string]bool{m1.Name: true, m2.Name: true, m3.Name: true},
			rangeWhole:  true,
			windowStart: winStart,
			windowEnd:   winEnd,
		}
		// Earlier PII mock emits "body.ref", while unmarked earlier+open mocks emit normalized alias "ref".
		ext := func(m *models.Mock) []ClearIDEntry {
			if m == nil || m.Spec.HTTPReq == nil {
				return nil
			}
			const pfx = `{"ref":"`
			body := m.Spec.HTTPReq.Body
			if !strings.HasPrefix(body, pfx) || !strings.HasSuffix(body, `"}`) {
				return nil
			}
			v := body[len(pfx) : len(body)-2]
			field := "ref"
			if m.Name == "r5-s1-prev-pii" {
				field = "body.ref"
			}
			return []ClearIDEntry{{Field: field, Value: v}}
		}
		rule5 := NewLearnedMarkRule5Lookup(db, models.HTTP, own, ext, df, nil)
		rule5.shapeKey = func(*models.Mock) string { return "POST http://shop.local/events" }
		if !rule5.RefusesField(m1, "ref", hexA, hexC) {
			t.Fatalf("S1: earlier test noDedup on body.ref must propagate to normalized alias ref in open test and refuse %s", hexC)
		}
	})

	t.Run("S2_open_own_cache_not_poisoned_by_inmem_fallback_without_earlier_pii", func(t *testing.T) {
		prevPII := mkRef("r5-s2-prev-pii", "alice@example.com", "tc-0", piiMetaRef, baseTime)
		prevA := mkRef("r5-s2-prev-a", hexA, "tc-0", nil, baseTime.Add(time.Second))
		m1 := mkRef("r5-s2-own-1", hexA, "tc-1", nil, winStart.Add(time.Second))
		m2 := mkRef("r5-s2-own-2-dup", hexA, "tc-1", nil, winStart.Add(2*time.Second))
		m3 := mkRef("r5-s2-own-3", hexB, "tc-1", nil, winStart.Add(3*time.Second))
		own := []*models.Mock{m1, m2, m3}
		withPrev := []*models.Mock{prevPII, prevA, m1, m2, m3}
		db := &recordedSetTestStore{
			fakes:       df,
			setGen:      2302,
			owned:       own,
			ownMock:     map[string]bool{m1.Name: true, m2.Name: true, m3.Name: true},
			rangeWhole:  false, // RAM-only / noSource -> falls back to inMemMocks
			windowStart: winStart,
			windowEnd:   winEnd,
		}
		ext := func(m *models.Mock) []ClearIDEntry {
			if m == nil || m.Spec.HTTPReq == nil {
				return nil
			}
			const pfx = `{"ref":"`
			body := m.Spec.HTTPReq.Body
			if !strings.HasPrefix(body, pfx) || !strings.HasSuffix(body, `"}`) {
				return nil
			}
			return []ClearIDEntry{{Field: "body.ref", Value: body[len(pfx) : len(body)-2]}}
		}
		// Call 1 omits earlier PII mocks in inMemMocks (like Case D with ownUnusedInOrder).
		r1 := NewLearnedMarkRule5Lookup(db, models.HTTP, own, ext, df, nil)
		_ = r1.RefusesField(m1, "body.ref", hexA, hexC)
		// Call 2 supplies full inMemMocks including earlier PII mark on the same (db, setGen, rawOwn).
		r2 := NewLearnedMarkRule5Lookup(db, models.HTTP, withPrev, ext, df, nil)
		if !r2.RefusesField(m1, "body.ref", hexA, hexC) {
			t.Fatalf("S2: openOwnShapesCache poisoned by Call 1's narrower inMemMocks; Call 2 must refuse %s", hexC)
		}
	})

	t.Run("S3_no_dedup_tracker_does_not_overflow_past_65536_unowned_recordings", func(t *testing.T) {
		tr := &maskedFieldRepeatTracker{noDedup: true}
		hA := hashMaskedFieldValue("1a2b3c4d-5e6f-4789-8abc-def012345678")
		hB := hashMaskedFieldValue("2b3c4d5e-6f7a-489b-9bcd-ef0123456789")
		for i := 0; i < maxMaskedFallbackFieldDistinct+5; i++ {
			tr.observeWithOwnerAndDedup(hA, true, "", false)
		}
		tr.observeWithOwnerAndDedup(hB, true, "", false)
		sum := tr.summary()
		if sum.incomplete || !sum.multiDistinct || !sum.hasRepeat {
			t.Fatalf("S3: noDedup tracker with 2 distinct values across >65536 unowned obs must stay complete and refuse; got incomplete=%v multi=%v repeat=%v",
				sum.incomplete, sum.multiDistinct, sum.hasRepeat)
		}
	})

	t.Run("L4_single_value_identical_poll_does_not_trigger_cold_whole_set_scan", func(t *testing.T) {
		const pollUUID = "1a2b3c4d-5e6f-4789-8abc-def012345678"
		p1 := mkRef("r5-l4-poll-1", pollUUID, "tc-1", nil, winStart.Add(time.Second))
		p2 := mkRef("r5-l4-poll-2-dup", pollUUID, "tc-1", nil, winStart.Add(2*time.Second))
		own := []*models.Mock{p1, p2}
		db := &recordedSetTestStore{
			fakes:       df,
			setGen:      2304,
			allMocks:    own,
			owned:       own,
			ownMock:     map[string]bool{p1.Name: true, p2.Name: true},
			rangeWhole:  true,
			windowStart: winStart,
			windowEnd:   winEnd,
		}
		ext := func(m *models.Mock) []ClearIDEntry {
			if m == nil || m.Spec.HTTPReq == nil {
				return nil
			}
			const pfx = `{"ref":"`
			body := m.Spec.HTTPReq.Body
			if !strings.HasPrefix(body, pfx) || !strings.HasSuffix(body, `"}`) {
				return nil
			}
			return []ClearIDEntry{{Field: "body.request_id", Value: body[len(pfx) : len(body)-2]}}
		}
		rule5 := NewLearnedMarkRule5Lookup(db, models.HTTP, own, ext, df, nil)
		rule5.ensureOpenOwnShapes()
		if got := db.rangeCalls.Load(); got != 0 {
			t.Fatalf("L4: single-value byte-identical poll triggered %d cold whole-set scans, want 0", got)
		}
	})
}

func TestNoDedup_R6CanonicalSymmetry(t *testing.T) {
	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("fake.mail@example.com")

	dataResp := &models.HTTPResp{
		StatusCode: 200,
		Header:     map[string]string{"Content-Type": "application/json"},
		Body:       `{"account":"acct-1","balance":4200}`,
	}
	baseTime := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	winStart := baseTime.Add(5 * time.Minute)
	winEnd := winStart.Add(2 * time.Minute)

	const (
		hexA = "a1b2c3d4e5f60718293a4b5c6d7e8f9011223344"
		hexB = "f0e1d2c3b4a5968778695a4b3c2d1e0f55667788"
		hexC = "9a8b7c6d5e4f302112233445566778899aabbccddeef"
	)

	mkEvent := func(name, val, owner string, metaExtra map[string]string, ts time.Time) *models.Mock {
		meta := map[string]string{}
		if owner != "" {
			meta["test_case"] = owner
		}
		for k, v := range metaExtra {
			meta[k] = v
		}
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata:         meta,
				ReqTimestampMock: ts,
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://shop.local/events",
					Header: map[string]string{"Content-Type": "application/json"},
					Body:   `{"ref":"` + val + `"}`,
				},
				HTTPResp: dataResp,
			},
		}
	}
	extractVal := func(m *models.Mock) string {
		if m == nil || m.Spec.HTTPReq == nil {
			return ""
		}
		const pfx = `{"ref":"`
		body := m.Spec.HTTPReq.Body
		if !strings.HasPrefix(body, pfx) || !strings.HasSuffix(body, `"}`) {
			return ""
		}
		return body[len(pfx) : len(body)-2]
	}

	t.Run("S1_asymmetric_whole_to_open_spellings", func(t *testing.T) {
		pairs := []struct {
			name      string
			wholeName string
			openName  string
		}{
			{"url_path_to_path", "url.path.1", "path.1"},
			{"url_query_to_query", "url.query.ref", "query.ref"},
			{"body_array_to_plain", "body.items[].ref", "items.ref"},
		}
		for idx, p := range pairs {
			t.Run(p.name, func(t *testing.T) {
				piiMeta := map[string]string{
					"keployPII":       "v1:deadbeef10",
					"keployPIIFields": "pii: " + p.wholeName,
				}
				prevPII := mkEvent("r6-s1-prev-pii", "alice@example.com", "tc-0", piiMeta, baseTime)
				prevA1 := mkEvent("r6-s1-prev-a1", hexA, "tc-0", nil, baseTime.Add(time.Second))
				prevA2 := mkEvent("r6-s1-prev-a2", hexA, "tc-0", nil, baseTime.Add(2*time.Second))
				m1 := mkEvent("r6-s1-own-1", hexA, "tc-1", nil, winStart.Add(time.Second))
				m2 := mkEvent("r6-s1-own-2-dup", hexA, "tc-1", nil, winStart.Add(2*time.Second))
				m3 := mkEvent("r6-s1-own-3", hexB, "tc-1", nil, winStart.Add(3*time.Second))
				// whole only contains tc-0 mocks (open-test mocks staged in OwnedRecordings outside SetRecordedOfKind).
				wholeOnly := []*models.Mock{prevPII, prevA1, prevA2}
				own := []*models.Mock{m1, m2, m3}
				db := &recordedSetTestStore{
					fakes:       df,
					setGen:      uint64(2400 + idx),
					allMocks:    wholeOnly,
					owned:       own,
					ownMock:     map[string]bool{m1.Name: true, m2.Name: true, m3.Name: true},
					rangeWhole:  true,
					windowStart: winStart,
					windowEnd:   winEnd,
				}
				ext := func(m *models.Mock) []ClearIDEntry {
					f := p.openName
					if strings.HasPrefix(m.Name, "r6-s1-prev-") {
						f = p.wholeName
					}
					return []ClearIDEntry{{Field: f, Value: extractVal(m)}}
				}
				rule5 := NewLearnedMarkRule5Lookup(db, models.HTTP, own, ext, df, nil)
				rule5.shapeKey = func(*models.Mock) string { return "POST http://shop.local/events" }
				rule5.ensureWholeShapes()
				if !wholeShapeFieldDisablesDedup(rule5.wholeShapes, "POST http://shop.local/events", p.openName) {
					t.Fatalf("S1(%s): wholeShapeFieldDisablesDedup(%q) = false, want true from whole %q", p.name, p.openName, p.wholeName)
				}
				if !wholeShapeFieldDisablesDedup(rule5.wholeShapes, "POST http://shop.local/events", rawPrefixedIDFieldPrefix+p.openName) {
					t.Fatalf("S1(%s): wholeShapeFieldDisablesDedup(raw %q) = false, want true from whole %q", p.name, p.openName, p.wholeName)
				}
				rule5.ensureOpenOwnShapes()
				ownSum := rule5.openOwnShapes["POST http://shop.local/events"][p.openName]
				if !ownSum.hasRepeat {
					t.Fatalf("S1(%s): openOwnShapes[%q].hasRepeat = false, want true (skippedCounts must merge)", p.name, p.openName)
				}
			})
		}
	})

	t.Run("S2_open_own_intra_ft_alias_propagation_when_whole_omits_open_pii", func(t *testing.T) {
		piiMeta := map[string]string{
			"keployPII":       "v1:deadbeef11",
			"keployPIIFields": "pii: body.ref",
		}
		prevA1 := mkEvent("r6-s2-prev-a1", hexA, "tc-0", nil, baseTime.Add(time.Second))
		prevA2 := mkEvent("r6-s2-prev-a2", hexA, "tc-0", nil, baseTime.Add(2*time.Second))
		prevB := mkEvent("r6-s2-prev-b", hexB, "tc-0", nil, baseTime.Add(3*time.Second))
		// prevA1 and prevA2 differ in header so whole has earliestSorted on "ref" even without noDedup.
		prevA2.Spec.HTTPReq.Header["X-Req"] = "2"
		mPII := mkEvent("r6-s2-own-pii", "alice@example.com", "tc-1", piiMeta, winStart.Add(time.Second))
		m1 := mkEvent("r6-s2-own-1", hexA, "tc-1", nil, winStart.Add(2*time.Second))
		m2 := mkEvent("r6-s2-own-2-dup", hexA, "tc-1", nil, winStart.Add(3*time.Second))
		m3 := mkEvent("r6-s2-own-3", hexB, "tc-1", nil, winStart.Add(4*time.Second))
		wholeOnly := []*models.Mock{prevA1, prevA2, prevB}
		own := []*models.Mock{mPII, m1, m2, m3}
		db := &recordedSetTestStore{
			fakes:       df,
			setGen:      2410,
			allMocks:    wholeOnly,
			owned:       own,
			ownMock:     map[string]bool{mPII.Name: true, m1.Name: true, m2.Name: true, m3.Name: true},
			rangeWhole:  true,
			windowStart: winStart,
			windowEnd:   winEnd,
		}
		ext := func(m *models.Mock) []ClearIDEntry {
			f := "ref"
			if m.Name == "r6-s2-own-pii" {
				f = "body.ref"
			}
			return []ClearIDEntry{{Field: f, Value: extractVal(m)}}
		}
		rule5 := NewLearnedMarkRule5Lookup(db, models.HTTP, own, ext, df, nil)
		rule5.shapeKey = func(*models.Mock) string { return "POST http://shop.local/events" }
		if !rule5.RefusesField(m1, "ref", hexA, hexC) {
			t.Fatalf("S2: intra-rawOwn PII on body.ref must propagate to alias ref (even when whole omits mPII) and refuse %s", hexC)
		}
	})

	t.Run("S3_finalize_multi_hop_canonical_no_dedup_order_independent", func(t *testing.T) {
		sk := "POST http://shop.local/multi-hop"
		sh := hashMaskedFieldValue(sk)
		hA := hashMaskedFieldValue(hexA)
		hB := hashMaskedFieldValue(hexB)
		for iter := 0; iter < 20; iter++ {
			trSrc := &maskedFieldRepeatTracker{}
			trSrc.markNoDedup()
			trSrc.observeWithOwnerAndDedup(hA, true, "tc-1", false)

			trMid := &maskedFieldRepeatTracker{}
			trMid.observeWithOwnerAndDedup(hA, true, "tc-1", false)

			trDst := &maskedFieldRepeatTracker{}
			trDst.observeWithOwnerAndDedup(hA, true, "tc-1", false)
			trDst.observeWithOwnerAndDedup(hA, true, "tc-1", true)
			trDst.observeWithOwnerAndDedup(hB, true, "tc-1", false)

			trQSrc := &maskedFieldRepeatTracker{}
			trQSrc.markNoDedup()
			trQSrc.observeWithOwnerAndDedup(hA, true, "tc-1", false)

			trQDst := &maskedFieldRepeatTracker{}
			trQDst.observeWithOwnerAndDedup(hA, true, "tc-1", false)
			trQDst.observeWithOwnerAndDedup(hA, true, "tc-1", true)
			trQDst.observeWithOwnerAndDedup(hB, true, "tc-1", false)

			ft := map[string]*maskedFieldRepeatTracker{
				"url.path.items[]":  trSrc,
				"path.items[]":      trMid,
				"path.items":        trDst,
				"url.query.items[]": trQSrc,
				"query.items":       trQDst,
			}
			idx := finalizeWholeShapeSummaryIndexWithCounts(
				map[maskedValueHash]map[string]*maskedFieldRepeatTracker{sh: ft},
				map[maskedValueHash]int{sh: 3},
				map[maskedValueHash]bool{sh: true},
				false,
				nil,
			)
			view, ok := idx.lookup(sk)
			if !ok {
				t.Fatalf("iter %d: shape missing from finalized index", iter)
			}
			if sum, ok := view.lookup("path.items"); !ok || !sum.noDedup || !sum.hasRepeat {
				t.Fatalf("iter %d: S3 2-hop path.items = (ok=%v noDedup=%v hasRepeat=%v), want all true", iter, ok, sum.noDedup, sum.hasRepeat)
			}
			if sum, ok := view.lookup("query.items"); !ok || !sum.noDedup || !sum.hasRepeat {
				t.Fatalf("iter %d: S3 direct url.query.items[]->query.items = (ok=%v noDedup=%v hasRepeat=%v), want all true", iter, ok, sum.noDedup, sum.hasRepeat)
			}
		}
	})

	t.Run("L4_markNoDedup_and_nonApp_recover_from_prior_65536_overflow", func(t *testing.T) {
		hA := hashMaskedFieldValue("1a2b3c4d-5e6f-4789-8abc-def012345678")
		hB := hashMaskedFieldValue("2b3c4d5e-6f7a-489b-9bcd-ef0123456789")

		trNoDedup := &maskedFieldRepeatTracker{}
		for i := 0; i < maxMaskedFallbackFieldDistinct+5; i++ {
			trNoDedup.observeWithOwnerAndDedup(hA, true, "", false)
		}
		if !trNoDedup.overflow {
			t.Fatalf("precondition: expected overflow after >65536 unowned app-made obs")
		}
		trNoDedup.markNoDedup()
		trNoDedup.observeWithOwnerAndDedup(hB, true, "", false)
		sum1 := trNoDedup.summary()
		if sum1.incomplete || !sum1.multiDistinct || !sum1.hasRepeat {
			t.Fatalf("markNoDedup recovery: got incomplete=%v multi=%v repeat=%v; want complete+refuse",
				sum1.incomplete, sum1.multiDistinct, sum1.hasRepeat)
		}

		trNonApp := &maskedFieldRepeatTracker{}
		for i := 0; i < maxMaskedFallbackFieldDistinct+5; i++ {
			trNonApp.observeWithOwnerAndDedup(hA, true, "", false)
		}
		if !trNonApp.overflow {
			t.Fatalf("precondition: expected overflow after >65536 unowned app-made obs")
		}
		trNonApp.observeWithOwnerAndDedup(hashMaskedFieldValue("alice"), false, "", false)
		sum2 := trNonApp.summary()
		if sum2.incomplete || !sum2.multiDistinct || !sum2.hasRepeat {
			t.Fatalf("!isAppMade recovery: got incomplete=%v multi=%v repeat=%v; want complete+refuse",
				sum2.incomplete, sum2.multiDistinct, sum2.hasRepeat)
		}
	})
}

// TestNoDedup_R7LocalFallbackSamePlace verifies R6 B1 [S] + L1 [L] + T1 [T]:
// the local in-memory fallback doors in hasRefusedUnrecordedClearValue and
// refusedCompoundRestFields must apply noDedupSamePlace (mocknoise.MaybeSamePlace)
// both when checkFields skips non-exact spellings (e.g. "items.ref" vs
// "body.items[].ref") and across trackers before tr.summary(), and
// rpmStore==nil must honor anchored m.Noise literals identically to mayMaskMockState.
func TestNoDedup_R7LocalFallbackSamePlace(t *testing.T) {
	const (
		hexA = "1a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d"
		hexB = "2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e"
		hexC = "3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f"
		hexD = "4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f70"
		hexP = "5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f7081"
		u1   = "54c576ec-2eba-40b9-aa9b-deb6b33f1bab"
		u2   = "8f3c91a4-7b2d-4e61-9c08-3a5f7d2e1b94"
		u3   = "d4a7e2c1-9f38-4b52-8e1a-6c0b9d4f2a73"
	)

	mkDualHTTP := func(name, f1, v1, f2, v2, body string, meta map[string]string, noise []string) *models.Mock {
		md := map[string]string{
			"f1": f1,
			"v1": v1,
			"f2": f2,
			"v2": v2,
		}
		for k, v := range meta {
			md[k] = v
		}
		return &models.Mock{
			Name:  name,
			Kind:  models.HTTP,
			Noise: noise,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://svc.local/r7-local",
					Header: map[string]string{"Content-Type": "application/json"},
					Body:   body,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       `{"ok":true}`,
				},
				Metadata: md,
			},
		}
	}
	extDual := func(m *models.Mock) []ClearIDEntry {
		return []ClearIDEntry{
			{Field: m.Spec.Metadata["f1"], Value: m.Spec.Metadata["v1"]},
			{Field: m.Spec.Metadata["f2"], Value: m.Spec.Metadata["v2"]},
		}
	}

	t.Run("B1_hasRefusedUnrecordedClearValue_local_fallback_non_exact_checkFields", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			piiField string
			piiVal   string
			piiMeta  map[string]string
		}{
			{
				name:     "body_items_ref_non_empty_pii",
				piiField: "body.items[].ref",
				piiVal:   hexP,
				piiMeta: map[string]string{
					"keployPII":       "v1:deadbeef71",
					"keployPIIFields": "pii: body.items[].ref",
				},
			},
			{
				name:     "body_items_ref_blanked_pii",
				piiField: "body.items[].ref",
				piiVal:   "",
				piiMeta: map[string]string{
					"keployPII":       "v1:deadbeef72",
					"keployPIIFields": "pii: body.items[].ref",
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				m1 := mkDualHTTP("r7-m1", "items.ref", hexA, tc.piiField, "", `{"items":[{"ref":"`+hexA+`"}]}`, nil, nil)
				m2 := mkDualHTTP("r7-m2-dup", "items.ref", hexA, tc.piiField, "", `{"items":[{"ref":"`+hexA+`"}]}`, nil, nil)
				m3 := mkDualHTTP("r7-m3", "items.ref", hexB, tc.piiField, "", `{"items":[{"ref":"`+hexB+`"}]}`, nil, nil)
				mPII := mkDualHTTP("r7-pii", "items.ref", "", tc.piiField, tc.piiVal, `{"items":[{"ref":"`+tc.piiVal+`"}]}`, tc.piiMeta, nil)

				// Store has no RecordedSetRanger (nil) so hasRefusedUnrecordedClearValue
				// runs the local in-memory fallback with checkFields={"items.ref": {}}.
				live := []ClearIDEntry{{Field: "items.ref", Value: hexC}}
				if !hasRefusedUnrecordedClearValue(nil, nil, live, live, []*models.Mock{m1, m2, m3}, []*models.Mock{mPII}, extDual, nil) {
					t.Fatalf("B1(%s): local fallback must propagate noDedup from %q to checkField \"items.ref\" and refuse %s", tc.name, tc.piiField, hexC)
				}
			})
		}
	})

	t.Run("B1_hasRefusedUnrecordedClearValue_both_spellings_in_checkFields", func(t *testing.T) {
		piiMeta := map[string]string{
			"keployPII":       "v1:deadbeef73",
			"keployPIIFields": "pii: body.items[].ref",
		}
		m1 := mkDualHTTP("r7-both-1", "items.ref", hexA, "body.items[].ref", "", `{"items":[{"ref":"`+hexA+`"}]}`, nil, nil)
		m2 := mkDualHTTP("r7-both-2-dup", "items.ref", hexA, "body.items[].ref", "", `{"items":[{"ref":"`+hexA+`"}]}`, nil, nil)
		m3 := mkDualHTTP("r7-both-3", "items.ref", hexB, "body.items[].ref", "", `{"items":[{"ref":"`+hexB+`"}]}`, nil, nil)
		mPII := mkDualHTTP("r7-both-pii", "items.ref", "", "body.items[].ref", hexP, `{"items":[{"ref":"`+hexP+`"}]}`, piiMeta, nil)

		// Both "items.ref" and "body.items[].ref" are in checkFields;
		// ft["body.items[].ref"] has only 1 distinct value, while ft["items.ref"]
		// has hexA x2 (byte-identical) + hexB x1. Propagating noDedup across ft
		// via noDedupSamePlace before tr.summary() is required to refuse hexC.
		live := []ClearIDEntry{
			{Field: "items.ref", Value: hexC},
			{Field: "body.items[].ref", Value: hexD},
		}
		if !hasRefusedUnrecordedClearValue(nil, nil, live, live, []*models.Mock{m1, m2, m3}, []*models.Mock{mPII}, extDual, nil) {
			t.Fatalf("B1(both in checkFields): local fallback must propagate noDedup across ft before tr.summary()")
		}
	})

	t.Run("B1_refusedCompoundRestFields_local_fallback_non_exact_checkFields", func(t *testing.T) {
		piiMeta := map[string]string{
			"keployPII":       "v1:deadbeef74",
			"keployPIIFields": "pii: body.items[].locked_by",
		}
		valA := "10.0.1.12 " + u1
		valB := "10.0.1.13 " + u2
		valLive := "10.0.1.14 " + u3

		m1 := mkDualHTTP("r7-comp-1", "items.locked_by", valA, "body.items[].locked_by", "", `{"items":[{"locked_by":"`+valA+`"}]}`, nil, nil)
		m2 := mkDualHTTP("r7-comp-2-dup", "items.locked_by", valA, "body.items[].locked_by", "", `{"items":[{"locked_by":"`+valA+`"}]}`, nil, nil)
		m3 := mkDualHTTP("r7-comp-3", "items.locked_by", valB, "body.items[].locked_by", "", `{"items":[{"locked_by":"`+valB+`"}]}`, nil, nil)
		mPII := mkDualHTTP("r7-comp-pii", "items.locked_by", "", "body.items[].locked_by", "10.0.1.15 "+u1, `{"items":[{"locked_by":"10.0.1.15 `+u1+`"}]}`, piiMeta, nil)

		refused := refusedCompoundRestFields(nil, []ClearIDEntry{{Field: "items.locked_by", Value: valLive}}, []*models.Mock{m1, m2, m3}, []*models.Mock{mPII}, extDual)
		if _, ok := refused["items.locked_by"]; !ok {
			t.Fatalf("B1(refusedCompoundRestFields): local fallback must refuse \"items.locked_by\" when shapeHintMocks marks \"body.items[].locked_by\" as PII, got %v", refused)
		}

		// Also verify observeMockEntriesIntoTrackersWithBucketAndRPMStore propagates
		// noDedup from non-exact "body.items[].locked_by" to both checkField
		// "items.locked_by" and its rawPrefixedIDFieldPrefix companion.
		ft := make(map[string]*maskedFieldRepeatTracker)
		rpmStore := newLabelMaskRPMStore()
		cf := map[string]struct{}{"items.locked_by": {}}
		for _, m := range []*models.Mock{m1, m2, m3, mPII} {
			observeMockEntriesIntoTrackersWithBucketAndRPMStore(m, extDual(m), cf, ft, "", 0, rpmStore)
		}
		if tr := ft["items.locked_by"]; tr == nil || !tr.noDedup {
			t.Fatalf("B1(checkFields): ft[items.locked_by].noDedup = false, want true")
		}
		if rawTr := ft[rawPrefixedIDFieldPrefix+"items.locked_by"]; rawTr == nil || !rawTr.noDedup {
			t.Fatalf("B1(checkFields): rawPrefixed companion noDedup = false, want true")
		}
	})

	t.Run("L1_rpmStoreNil_anchored_noise_literal_parity", func(t *testing.T) {
		noise := []string{"^" + hexA + "$"}
		m1 := mkDualHTTP("r7-l1-1", "ref", hexA, "other", "", `{"ref":"`+hexA+`"}`, nil, noise)
		m2 := mkDualHTTP("r7-l1-2-dup", "ref", hexA, "other", "", `{"ref":"`+hexA+`"}`, nil, noise)
		m3 := mkDualHTTP("r7-l1-3", "ref", hexB, "other", "", `{"ref":"`+hexB+`"}`, nil, nil)

		ft := make(map[string]*maskedFieldRepeatTracker)
		observeMockEntriesIntoTrackers(m1, extDual(m1), nil, ft, "tc-1")
		observeMockEntriesIntoTrackers(m2, extDual(m2), nil, ft, "tc-1")
		observeMockEntriesIntoTrackers(m3, extDual(m3), nil, ft, "tc-1")

		tr := ft["ref"]
		if tr == nil || !tr.noDedup || !tr.summary().shouldRefuse() {
			t.Fatalf("L1(rpmStore==nil): anchored m.Noise literal must set noDedup and refuse (tr=%v)", tr)
		}
	})
}
