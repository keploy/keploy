package integrations

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

func TestCustUUID_RepeatingPrefixUUID_RefusesStrangerAndAllowsSingleTest(t *testing.T) {
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	openStart := base.Add(10 * time.Minute)
	openEnd := base.Add(20 * time.Minute)

	// Genuine high-entropy v4 UUIDs that dynamicval.StripStructuredIDs strips
	// down to the shared "cust" prefix (reproducing custuuid- RED on 21c86b55).
	custA := "cust-a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"
	custB := "cust-b2c3d4e5-f6a7-4b8c-9d0e-1f2a3b4c5d6e"
	custC := "cust-c3d4e5f6-a7b8-4c9d-8e0f-2a3b4c5d6e7f"
	if rest, had := dynamicval.StripStructuredIDs(custA); !had || rest != "cust" {
		t.Fatalf("fixture sanity: expected StripStructuredIDs(%q)=(cust, true), got (%q, %v)", custA, rest, had)
	}

	mkMock := func(name string, ts time.Time, cust string) *models.Mock {
		return &models.Mock{
			Kind: models.HTTP,
			Name: name,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://svc/orders",
				},
				Metadata:         map[string]string{"op": "write", "kv:body.customer": cust},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		}
	}
	extract := func(m *models.Mock) []ClearIDEntry {
		if m == nil {
			return nil
		}
		if v := m.Spec.Metadata["kv:body.customer"]; v != "" {
			return []ClearIDEntry{{Field: "body.customer", Value: v}}
		}
		return nil
	}

	t.Run("known_from_earlier_test_refuses_C_in_Rule5_and_CaseD", func(t *testing.T) {
		prevA := mkMock("cu-prev-a", base.Add(time.Minute), custA)
		prevB := mkMock("cu-prev-b", base.Add(2*time.Minute), custB)
		ownA1 := mkMock("cu-own-a1", openStart.Add(1*time.Second), custA)
		ownA2 := mkMock("cu-own-a2", openStart.Add(2*time.Second), custA)
		ownB1 := mkMock("cu-own-b1", openStart.Add(3*time.Second), custB)

		fakes := mocknoise.NewDeliveredFakes()
		fakes.AddLiteral("555-9999")
		db := &recordedSetTestStore{
			fakes:       fakes,
			setGen:      501,
			allMocks:    []*models.Mock{prevA, prevB, ownA1, ownA2, ownB1},
			owned:       []*models.Mock{ownA1, ownA2, ownB1},
			ownMock:     map[string]bool{ownA1.Name: true, ownA2.Name: true, ownB1.Name: true},
			mapped:      map[string]bool{prevA.Name: true, prevB.Name: true},
			usedMock:    map[string]bool{},
			rangeWhole:  true,
			windowStart: openStart,
			windowEnd:   openEnd,
		}

		r5 := NewLearnedMarkRule5Lookup(db, models.HTTP, nil, extract, nil, nil)
		r5.SetLiveEntries([]ClearIDEntry{{Field: "body.customer", Value: custC}})
		if !r5.RefusesField(ownA1, "body.customer", custA, custC) {
			t.Fatalf("Rule 5 RefusesField MUST refuse unrecorded prefix+UUID %s against repeating %s/%s", custC, custA, custB)
		}

		isRec := func(field, val string) bool {
			return field == "body.customer" && (val == custA || val == custB)
		}
		if picked, ok := SelectOwnMaskedShapeFallbackWithLookup(
			db,
			[]ClearIDEntry{{Field: "body.customer", Value: custC}},
			[]*models.Mock{ownA1, ownA2, ownB1},
			isRec,
			extract,
		); ok || picked != nil {
			t.Fatalf("Case D MUST refuse unrecorded prefix+UUID %s, got (%v, %v)", custC, ok, picked)
		}
	})

	t.Run("single_test_only_ownsess_prefix_uuid_served", func(t *testing.T) {
		ownA1 := mkMock("cu-s-a1", openStart.Add(1*time.Second), custA)
		ownA2 := mkMock("cu-s-a2", openStart.Add(2*time.Second), custA)
		ownB1 := mkMock("cu-s-b1", openStart.Add(3*time.Second), custB)

		db := &recordedSetTestStore{
			setGen:      502,
			allMocks:    []*models.Mock{ownA1, ownA2, ownB1},
			owned:       []*models.Mock{ownA1, ownA2, ownB1},
			ownMock:     map[string]bool{ownA1.Name: true, ownA2.Name: true, ownB1.Name: true},
			mapped:      map[string]bool{},
			usedMock:    map[string]bool{},
			rangeWhole:  true,
			windowStart: openStart,
			windowEnd:   openEnd,
		}

		r5 := NewLearnedMarkRule5Lookup(db, models.HTTP, nil, extract, nil, nil)
		r5.SetLiveEntries([]ClearIDEntry{{Field: "body.customer", Value: custC}})
		if r5.RefusesField(ownA1, "body.customer", custA, custC) {
			t.Fatalf("Rule 5 RefusesField MUST allow single-test-only prefix+UUID %s (not in earlier test)", custC)
		}
	})
}

func TestCaseD_MaskedRecording1NotRefusedBySiblingInboundNumber(t *testing.T) {
	// Recording 1 has a masked account number; recording 2 has plain 12345
	// that came in with the test; live call sends 67890. Whole-call check must
	// refuse only if EVERY candidate is refused, so recording 1 fits and is
	// served regardless of candidate ordering while a lone recording 2 refuses.
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	openStart := base.Add(10 * time.Minute)
	openEnd := base.Add(20 * time.Minute)

	m1 := &models.Mock{
		Kind: models.HTTP,
		Name: "rec-1-masked-account",
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://svc/accounts",
			},
			Metadata: map[string]string{
				"op":                           "write",
				"kv:body.account":              "MASKED-ACCT-1",
				mocknoise.PIIMetadataKey:       "1",
				mocknoise.PIIFieldsMetadataKey: "account: body.account",
			},
			ReqTimestampMock: openStart.Add(1 * time.Second),
			ResTimestampMock: openStart.Add(2 * time.Second),
		},
	}
	m2 := &models.Mock{
		Kind: models.HTTP,
		Name: "rec-2-inbound-12345",
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://svc/accounts",
			},
			Metadata: map[string]string{
				"op":              "write",
				"kv:body.account": "12345",
			},
			ReqTimestampMock: openStart.Add(3 * time.Second),
			ResTimestampMock: openStart.Add(4 * time.Second),
		},
	}
	extract := func(m *models.Mock) []ClearIDEntry {
		if m == nil {
			return nil
		}
		if v := m.Spec.Metadata["kv:body.account"]; v != "" {
			return []ClearIDEntry{{Field: "body.account", Value: v}}
		}
		return nil
	}

	inbound := dynamicval.NewKnownSet()
	inbound.AddInboundFieldValue("body.account", "12345")
	inbound.Freeze()

	fakes := mocknoise.NewDeliveredFakes()
	fakes.AddLiteral("MASKED-ACCT-LIVE")

	isRec := func(field, val string) bool {
		return field == "body.account" && (val == "MASKED-ACCT-1" || val == "12345")
	}
	live := []ClearIDEntry{{Field: "body.account", Value: "67890"}}

	for _, tc := range []struct {
		name  string
		cands []*models.Mock
	}{
		{"masked_first", []*models.Mock{m1, m2}},
		{"inbound_sibling_first", []*models.Mock{m2, m1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := &recordedSetTestStore{
				fakes:       fakes,
				setGen:      503,
				allMocks:    tc.cands,
				owned:       tc.cands,
				ownMock:     map[string]bool{m1.Name: true, m2.Name: true},
				mapped:      map[string]bool{},
				usedMock:    map[string]bool{},
				rangeWhole:  true,
				windowStart: openStart,
				windowEnd:   openEnd,
				inbound:     inbound,
			}
			picked, ok := SelectOwnMaskedShapeFallbackWithLookup(db, live, tc.cands, isRec, extract)
			if !ok || picked == nil || picked.Name != m1.Name {
				t.Fatalf("expected masked recording 1 %q to be served despite inbound sibling 12345, got (ok=%v, picked=%v)", m1.Name, ok, picked)
			}
		})
	}

	t.Run("lone_inbound_12345_still_refused", func(t *testing.T) {
		db := &recordedSetTestStore{
			fakes:       fakes,
			setGen:      504,
			allMocks:    []*models.Mock{m2},
			owned:       []*models.Mock{m2},
			ownMock:     map[string]bool{m2.Name: true},
			mapped:      map[string]bool{},
			usedMock:    map[string]bool{},
			rangeWhole:  true,
			windowStart: openStart,
			windowEnd:   openEnd,
			inbound:     inbound,
		}
		if picked, ok := SelectOwnMaskedShapeFallbackWithLookup(db, live, []*models.Mock{m2}, isRec, extract); ok || picked != nil {
			t.Fatalf("lone inbound 12345 MUST remain refused for live 67890, got (%v, %v)", ok, picked)
		}
	})
}
