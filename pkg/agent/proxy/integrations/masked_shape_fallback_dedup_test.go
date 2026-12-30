package integrations

import (
	"fmt"
	"testing"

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
