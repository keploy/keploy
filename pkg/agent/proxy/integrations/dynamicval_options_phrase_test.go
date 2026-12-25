package integrations

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

func TestDynamicValOptions_WiresPhraseAndShortWordOriginHooks(t *testing.T) {
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	// Recorded HTTP answer with a pre-existing word ("Partner") and a recorded
	// MongoDB insert carrying "Other Desk Lamp" (token-indexed).
	httpAns := &models.Mock{
		Name: "mock-http-ans",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: base,
			ResTimestampMock: base.Add(5 * time.Millisecond),
			HTTPReq:          &models.HTTPReq{Method: models.MethodGet, URL: "/partners"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"name":"Partner"}`},
		},
	}
	mongoRec := &models.Mock{
		Name: "mock-mongo-other",
		Kind: models.Mongo,
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(time.Second),
			ResTimestampMock: base.Add(time.Second + 5*time.Millisecond),
			MongoRequests: []models.MongoRequest{
				{Message: &models.MongoOpMessage{Sections: []string{`{"insert":"archive","documents":[{"name":"Other Desk Lamp"}]}`}}},
			},
		},
	}

	inbound := dynamicval.NewKnownSet()
	inbound.AddInboundTokensFromText(`{"first_name":"Alice","last_name":"Smith","title":"Oak Desk"}`)
	inbound.Freeze()

	db := newExactOriginDB(httpAns, mongoRec)
	db.inbound = inbound

	opts := DynamicValOptions(db, base.Add(2*time.Second))
	if opts.IndexIncomplete {
		t.Fatalf("expected complete origin index")
	}
	if opts.IsKnownWordOrPhrase == nil || opts.IsKnownRecordedPhrase == nil || opts.AnyKnownWordOrPhraseIn == nil {
		t.Fatalf("expected DynamicValOptions to wire phrase/short-word hooks")
	}

	appMinted := []string{
		"Blue Garden Chair",
		"Red Velvet Sofa",
		"Oak Dining Table",
		"Silver Coffee Maker",
		"Bright Solar Lamp",
		"Warm Cedar Bench",
	}

	// Fresh app-minted live phrase -> VerdictUnclear.
	optsName := opts
	optsName.FieldName = "product_name"
	if v, reason := dynamicval.MatchGeneratedPhraseColumnVerdict(true, appMinted, "Maple Forest Desk", optsName); v != dynamicval.VerdictUnclear || reason == "" {
		t.Fatalf("app-minted phrase = (%v,%q), want VerdictUnclear", v, reason)
	}

	// Live swapping in another Mongo recording's whole phrase -> VerdictDifferent.
	if v, _ := dynamicval.MatchGeneratedPhraseColumnVerdict(true, appMinted, "Other Desk Lamp", optsName); v != dynamicval.VerdictDifferent {
		t.Fatalf("mongo other-recording phrase = %v, want VerdictDifferent", v)
	}

	// Live containing pre-existing HTTP answer word "Partner" -> VerdictDifferent.
	if v, _ := dynamicval.MatchGeneratedPhraseColumnVerdict(true, appMinted, "Partner Forest Desk", optsName); v != dynamicval.VerdictDifferent {
		t.Fatalf("answer-word phrase = %v, want VerdictDifferent", v)
	}

	// First + last name joined from 5-byte JSON inbound leaves -> VerdictDifferent.
	joined := []string{
		"Alice Smith",
		"Carol White",
		"David Brown",
		"Emma Clark",
		"Frank Lewis",
		"Henry Adams",
	}
	optsFull := opts
	optsFull.FieldName = "full_name"
	if v, _ := dynamicval.MatchGeneratedPhraseColumnVerdict(true, joined, "Smith Alice", optsFull); v != dynamicval.VerdictDifferent {
		t.Fatalf("joined inbound first+last name = %v, want VerdictDifferent", v)
	}

	// Whole inbound phrase under a different field name ("title" -> "item_name") -> VerdictDifferent.
	withInboundTitle := append(append([]string{}, appMinted[:5]...), "Oak Desk")
	optsItem := opts
	optsItem.FieldName = "item_name"
	if v, _ := dynamicval.MatchGeneratedPhraseColumnVerdict(true, withInboundTitle, "Maple Forest Desk", optsItem); v != dynamicval.VerdictDifferent {
		t.Fatalf("inbound whole phrase under different field = %v, want VerdictDifferent", v)
	}
}
