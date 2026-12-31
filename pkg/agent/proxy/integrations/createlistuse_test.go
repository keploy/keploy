package integrations

import (
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

// TestCreateListUse_AppMintedID_BareAndPrefixed_MayServeAndCaseD verifies that
// an app-minted ID written at t=0 (create), returned by a later read at t+1s
// (list), and sent again at t+2s (use) is NEVER refused as an outside-origin
// value in either MayServe or Case D, for both bare UUIDs and prefixed UUIDs,
// while the reverse (answered at t=0 before any outgoing send, used at t+1s)
// remains refused.
func TestCreateListUse_AppMintedID_BareAndPrefixed_MayServeAndCaseD(t *testing.T) {
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	const (
		bareRec  = "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"
		bareLive = "b2c3d4e5-f6a7-4b8c-9d0e-1f2a3b4c5d6e"
		prefRec  = "req-c3d4e5f6-a7b8-4c9d-8e0f-2a3b4c5d6e7f"
		prefLive = "req-d4e5f6a7-b8c9-4d0e-9f1a-3b4c5d6e7f8a"
	)

	extractOrder := func(m *models.Mock) []ClearIDEntry {
		if m == nil {
			return nil
		}
		var out []ClearIDEntry
		if v := m.Spec.Metadata["kv:body.order_id"]; v != "" {
			out = append(out, ClearIDEntry{Field: "body.order_id", Value: v})
		}
		if v := m.Spec.Metadata["kv:body.last4"]; v != "" {
			out = append(out, ClearIDEntry{Field: "body.last4", Value: v})
		}
		return out
	}

	buildScenario := func(gen uint64, recID string, includeCreate bool, withMaskedSibling bool) (*models.Mock, *gap827AllSetStore, *mocknoise.DeliveredFakes) {
		var mocks []*models.Mock
		if includeCreate {
			createMock := &models.Mock{
				Kind: models.HTTP,
				Name: "step1-create",
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{
						Method: models.Method("POST"),
						URL:    "http://svc/orders",
						Body:   fmt.Sprintf(`{"order_id":%q}`, recID),
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 201,
						Body:       `{"ok":true}`,
					},
					Metadata: map[string]string{
						"op":               "create",
						"kv:body.order_id": recID,
					},
					ReqTimestampMock: base,
					ResTimestampMock: base.Add(10 * time.Millisecond),
				},
			}
			mocks = append(mocks, createMock)
		}

		listTS := base.Add(time.Second)
		payTS := base.Add(2 * time.Second)
		if !includeCreate {
			listTS = base
			payTS = base.Add(time.Second)
		}

		listMock := &models.Mock{
			Kind: models.HTTP,
			Name: "step2-list",
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("GET"),
					URL:    "http://svc/orders",
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Body:       fmt.Sprintf(`{"orders":[{"order_id":%q}]}`, recID),
				},
				ReqTimestampMock: listTS,
				ResTimestampMock: listTS.Add(10 * time.Millisecond),
			},
		}
		mocks = append(mocks, listMock)

		payMeta := map[string]string{
			"op":               "pay",
			"kv:body.order_id": recID,
		}
		payBody := fmt.Sprintf(`{"order_id":%q}`, recID)
		var fakes *mocknoise.DeliveredFakes
		if withMaskedSibling {
			payMeta["kv:body.last4"] = "4539"
			payMeta[mocknoise.PIIMetadataKey] = "v1"
			payMeta[mocknoise.PIIFieldsMetadataKey] = "phone: request.body.phone"
			payBody = fmt.Sprintf(`{"order_id":%q,"phone":"+1-555-010-4539","last4":"4539"}`, recID)
			fakes = mocknoise.NewDeliveredFakes()
			fakes.AddLiteral("+1-555-019-0202")
		}
		payMock := &models.Mock{
			Kind: models.HTTP,
			Name: "step3-pay",
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://svc/pay",
					Body:   payBody,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Body:       `{"paid":true}`,
				},
				Metadata:         payMeta,
				ReqTimestampMock: payTS,
				ResTimestampMock: payTS.Add(10 * time.Millisecond),
			},
		}
		mocks = append(mocks, payMock)

		st := &gap827AllSetStore{
			mayServeTestStore: newMayServeTestStore(gen, mocks, mocks, base.Add(-time.Second), base.Add(10*time.Second), fakes),
		}
		return payMock, st, fakes
	}

	cases := []struct {
		name   string
		recID  string
		liveID string
	}{
		{name: "bare_uuid", recID: bareRec, liveID: bareLive},
		{name: "prefixed_uuid", recID: prefRec, liveID: prefLive},
	}

	for idx, tc := range cases {
		t.Run(tc.name+"/MayServe_create_list_use_served", func(t *testing.T) {
			payMock, st, _ := buildScenario(uint64(9100+idx*10+1), tc.recID, true, false)
			cfg := MayServeConfig{DB: st, Kind: models.HTTP, Extract: extractOrder}
			live := []ClearIDEntry{{Field: "body.order_id", Value: tc.liveID}}
			if !MayServe(cfg, payMock, live) {
				t.Fatalf("%s create->list->use MUST be served by MayServe, got false", tc.name)
			}
		})

		t.Run(tc.name+"/CaseD_create_list_use_served", func(t *testing.T) {
			payMock, st, _ := buildScenario(uint64(9100+idx*10+2), tc.recID, true, true)
			live := []ClearIDEntry{
				{Field: "body.order_id", Value: tc.liveID},
				{Field: "body.last4", Value: "0202"},
			}
			lookup := func(field, val string) bool {
				return (field == "body.order_id" && val == tc.recID) || (field == "body.last4" && val == "4539")
			}
			got, ok := SelectOwnMaskedShapeFallbackWithLookup(st, live, []*models.Mock{payMock}, lookup, extractOrder)
			if !ok || got != payMock {
				t.Fatalf("%s create->list->use MUST be served by Case D, got (%v, %v)", tc.name, got, ok)
			}
		})

		t.Run(tc.name+"/MayServe_answer_first_then_use_refused", func(t *testing.T) {
			payMock, st, _ := buildScenario(uint64(9100+idx*10+3), tc.recID, false, false)
			cfg := MayServeConfig{DB: st, Kind: models.HTTP, Extract: extractOrder}
			live := []ClearIDEntry{{Field: "body.order_id", Value: tc.liveID}}
			if MayServe(cfg, payMock, live) {
				t.Fatalf("%s answer-first->use MUST be refused by MayServe, got true", tc.name)
			}
		})
	}

	t.Run("mutable_unfrozen_KnownSet_FromOutsideAt_respects_isOutside", func(t *testing.T) {
		ks := dynamicval.NewKnownSet()
		req1 := dynamicval.NewKnownSet()
		req1.Add(bareRec)
		resp1 := dynamicval.NewKnownSet()
		ks.MergeMockOriginAtStream(req1, resp1, base.UnixNano(), base.Add(10*time.Millisecond).UnixNano(), false)

		req2 := dynamicval.NewKnownSet()
		resp2 := dynamicval.NewKnownSet()
		resp2.Add(bareRec)
		resp2.Add(prefRec) // never sent in an earlier request -> genuine outside answer
		ks.MergeMockOriginAtStream(req2, resp2, base.Add(time.Second).UnixNano(), base.Add(1010*time.Millisecond).UnixNano(), false)

		if ks.FromOutsideAt(bareRec, base.Add(2*time.Second)) {
			t.Fatalf("mutable KnownSet: app-minted create->list->use ID must NOT be FromOutsideAt at t+2s")
		}
		if ks.FromOutsideAt(prefRec, base) {
			t.Fatalf("mutable KnownSet: outside answer at t+1s must NOT be FromOutsideAt at t=0")
		}
		if !ks.FromOutsideAt(prefRec, base.Add(2*time.Second)) {
			t.Fatalf("mutable KnownSet: outside answer at t+1s MUST be FromOutsideAt at t+2s")
		}
	})

	t.Run("rotated_oauth_same_token_endpoint_served_cross_tenant_refused", func(t *testing.T) {
		const (
			tokA = "ya29.a0AfB_byC1234567890recordedTokenAlpha"
			tokB = "ya29.a0AfB_byC9876543210rotatedTokenBeta"
			tokX = "ya29.a0AfB_byC5555555555otherTenantTokenX"
		)
		tokResp1 := &models.Mock{
			Kind: models.HTTP,
			Name: "oauth-token-1",
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: models.Method("POST"), URL: "https://oauth2.googleapis.com/token"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: fmt.Sprintf(`{"access_token":%q}`, tokA)},
				ReqTimestampMock: base,
				ResTimestampMock: base.Add(5 * time.Millisecond),
			},
		}
		tokResp2 := &models.Mock{
			Kind: models.HTTP,
			Name: "oauth-token-2",
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: models.Method("POST"), URL: "https://oauth2.googleapis.com/token"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: fmt.Sprintf(`{"access_token":%q}`, tokB)},
				ReqTimestampMock: base.Add(10 * time.Millisecond),
				ResTimestampMock: base.Add(15 * time.Millisecond),
			},
		}
		tokOther := &models.Mock{
			Kind: models.HTTP,
			Name: "oauth-other-tenant",
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: models.Method("POST"), URL: "https://other-idp.example.com/token"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: fmt.Sprintf(`{"access_token":%q}`, tokX)},
				ReqTimestampMock: base.Add(20 * time.Millisecond),
				ResTimestampMock: base.Add(25 * time.Millisecond),
			},
		}
		apiCall := makeMayServeMock("api-with-oauth", base.Add(time.Second), map[string]string{"header.authorization": tokA}, nil, nil)
		all := []*models.Mock{tokResp1, tokResp2, tokOther, apiCall}
		st := &gap827AllSetStore{
			mayServeTestStore: newMayServeTestStore(9190, all, []*models.Mock{apiCall}, base.Add(-time.Second), base.Add(10*time.Second), nil),
		}
		extAuth := func(m *models.Mock) []ClearIDEntry {
			if m == nil {
				return nil
			}
			if v := m.Spec.Metadata["kv:header.authorization"]; v != "" {
				return []ClearIDEntry{{Field: "header.authorization", Value: v}}
			}
			return nil
		}
		cfg := MayServeConfig{DB: st, Kind: models.HTTP, Extract: extAuth}
		if !MayServe(cfg, apiCall, []ClearIDEntry{{Field: "header.authorization", Value: tokB}}) {
			t.Fatalf("same-endpoint rotated OAuth token MUST be served by MayServe (IsCredentialRotation)")
		}
		if MayServe(cfg, apiCall, []ClearIDEntry{{Field: "header.authorization", Value: tokX}}) {
			t.Fatalf("cross-tenant OAuth token from different endpoint MUST remain refused")
		}
	})

	// Different-customer card vault returning {"token": ...} for two
	// customers must NOT allow IsCredentialRotation to excuse a learned-marked
	// card_token / customer_token field (only dynamicval.IsCredentialFieldName
	// fields such as access_token / authorization qualify for rotation).
	t.Run("card_vault_two_customers_card_token_learned_mark_refused", func(t *testing.T) {
		const (
			cardTokA = "tok_visa_custA_9f8e7d6c5b4a32109876"
			cardTokB = "tok_visa_custB_1a2b3c4d5e6f78901234"
		)
		vaultA := &models.Mock{
			Kind: models.HTTP,
			Name: "card-vault-cust-a",
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: models.Method("POST"), URL: "https://vault.payments.example/v1/tokens"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: fmt.Sprintf(`{"token":%q}`, cardTokA)},
				ReqTimestampMock: base,
				ResTimestampMock: base.Add(5 * time.Millisecond),
			},
		}
		vaultB := &models.Mock{
			Kind: models.HTTP,
			Name: "card-vault-cust-b",
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: models.Method("POST"), URL: "https://vault.payments.example/v1/tokens"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: fmt.Sprintf(`{"token":%q}`, cardTokB)},
				ReqTimestampMock: base.Add(10 * time.Millisecond),
				ResTimestampMock: base.Add(15 * time.Millisecond),
			},
		}
		chargeA := makeMayServeMock("charge-cust-a", base.Add(time.Second),
			map[string]string{"body.card_token": cardTokA},
			nil,
			nil,
		)
		chargeA.Spec.ReqBodyNoise = map[string][]string{"body.card_token": {"^.*$"}}
		all := []*models.Mock{vaultA, vaultB, chargeA}
		st := &gap827AllSetStore{
			mayServeTestStore: newMayServeTestStore(9191, all, []*models.Mock{chargeA}, base.Add(-time.Second), base.Add(10*time.Second), nil),
		}
		extCard := func(m *models.Mock) []ClearIDEntry {
			if m == nil {
				return nil
			}
			if v := m.Spec.Metadata["kv:body.card_token"]; v != "" {
				return []ClearIDEntry{{Field: "body.card_token", Value: v}}
			}
			return nil
		}
		cfg := MayServeConfig{DB: st, Kind: models.HTTP, Extract: extCard}
		if MayServe(cfg, chargeA, []ClearIDEntry{{Field: "body.card_token", Value: cardTokB}}) {
			t.Fatalf("other customer's card_token from same vault endpoint MUST be refused by MayServe")
		}
		if got := FilterByLearnedMarkPrecedenceWithRule5(
			st,
			[]ClearIDEntry{{Field: "body.card_token", Value: cardTokB}},
			[]*models.Mock{chargeA},
			all,
			nil,
			extCard,
			nil,
			nil,
			nil,
		); len(got) != 0 {
			t.Fatalf("other customer's card_token with learned mark MUST be refused by Rule 5; got %d candidates", len(got))
		}
	})
}
