package integrations

import (
	"encoding/base64"
	"fmt"
	"runtime/debug"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

func isRaceEnabledIntegrations() bool {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return false
	}
	for _, s := range bi.Settings {
		if s.Key == "-race" && s.Value == "true" {
			return true
		}
	}
	return false
}

func TestDynamicValOptions_WiresPhraseAndShortWordOriginHooks(t *testing.T) {
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	// Recorded HTTP answer with a pre-existing word ("Partner") and RFC1123
	// date header, plus real Keploy MongoDB OP_MSG SectionSingle (both msg:
	// with embedded "msgs: [1,2]" and identifier/msgs:) and SectionSequence
	// (identifier/objs:) inserts.
	httpAns := &models.Mock{
		Name: "mock-http-ans",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: base,
			ResTimestampMock: base.Add(5 * time.Millisecond),
			HTTPReq:          &models.HTTPReq{Method: models.MethodGet, URL: "/partners"},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Date": "Fri, 25 Dec 2026 10:00:00 GMT"},
				Body:       `{"name":"Partner"}`,
			},
		},
	}
	mongoRec := &models.Mock{
		Name: "mock-mongo-other",
		Kind: models.Mongo,
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(time.Second),
			ResTimestampMock: base.Add(time.Second + 5*time.Millisecond),
			MongoRequests: []models.MongoRequest{
				{Message: &models.MongoOpMessage{Sections: []string{
					`{ SectionSingle msg: {"insert":"archive","documents":[{"name":"Other Desk Lamp","note":"msgs: [1,2]"}]} }`,
					`{ SectionSingle identifier: documents , msgs: [{"name":"Batch Floor Mirror"}] }`,
					`{ SectionSequence identifier: documents , objs: [{"name":"Quiet Harbor Bench"}] }`,
				}}},
			},
		},
	}

	jwtHdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	jwtPay := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"7","display":"Nora Klein"}`))

	inbound := dynamicval.NewKnownSet()
	body := `{"first_name":"Alice","last_name":"Smith","title":"Oak Desk","garden_id":7}`
	inbound.AddInbound(body)
	inbound.AddInboundTokensFromText(body)
	inbound.AddInboundFieldValue("Authorization", "Bearer "+jwtHdr+"."+jwtPay+".sig999")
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
	if opts.IsInboundFieldValue == nil {
		t.Fatalf("expected DynamicValOptions to wire IsInboundFieldValue for inbound headers/fields")
	}

	appMinted := []string{
		"Blue Garden Chair",
		"Red Velvet Sofa",
		"Oak Dining Table",
		"Silver Coffee Maker",
		"Bright Solar Lamp",
		"Warm Cedar Bench",
	}

	// Fresh app-minted live phrase -> VerdictUnclear (even though inbound JSON
	// has key "garden_id" and HTTP answer has Date header "Fri, 25 Dec ...").
	optsName := opts
	optsName.FieldName = "product_name"
	if v, reason := dynamicval.MatchGeneratedPhraseColumnVerdict(true, appMinted, "Maple Forest Desk", optsName); v != dynamicval.VerdictUnclear || reason == "" {
		t.Fatalf("app-minted phrase = (%v,%q), want VerdictUnclear", v, reason)
	}

	// Live swapping in real Mongo SectionSingle msg:/msgs: or SectionSequence objs: -> VerdictDifferent.
	for _, stolen := range []string{"Other Desk Lamp", "Batch Floor Mirror", "Quiet Harbor Bench"} {
		if v, _ := dynamicval.MatchGeneratedPhraseColumnVerdict(true, appMinted, stolen, optsName); v != dynamicval.VerdictDifferent {
			t.Fatalf("mongo recorded phrase %q = %v, want VerdictDifferent", stolen, v)
		}
	}

	// Live containing pre-existing HTTP answer word "Partner" -> VerdictDifferent.
	if v, _ := dynamicval.MatchGeneratedPhraseColumnVerdict(true, appMinted, "Partner Forest Desk", optsName); v != dynamicval.VerdictDifferent {
		t.Fatalf("answer-word phrase = %v, want VerdictDifferent", v)
	}

	// Live containing JWT claim word "Nora" from Authorization Bearer header -> VerdictDifferent.
	if v, _ := dynamicval.MatchGeneratedPhraseColumnVerdict(true, appMinted, "Nora Forest Desk", optsName); v != dynamicval.VerdictDifferent {
		t.Fatalf("jwt-claim phrase = %v, want VerdictDifferent", v)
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

func TestDynamicValOptions_PhraseForTest2000x2000FastPathWithInboundFields(t *testing.T) {
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	adjs := []string{"Amber", "Brisk", "Coral", "Dusky", "Ember", "Frost", "Gilded", "Hazel", "Ivory", "Jade", "Linen", "Misty", "Nacre", "Ochre", "Pearl", "Quartz", "Russet", "Sable", "Topaz", "Umber"}
	mids := []string{"Alder", "Birch", "Creek", "Dune", "Fjord", "Grove", "Heath", "Inlet", "Knoll", "Ledge", "Marsh", "Nook", "Orchard", "Pines", "Quarry", "Ridge", "Shore", "Trail", "Vale", "Woods"}
	nouns := []string{"Anchor", "Basket", "Candle", "Drawer", "Easel", "Fender", "Goblet", "Hammer", "Inkpot", "Kettle"}

	rec := make([]string, 0, 2000)
	for i := 0; i < 2000; i++ {
		a := adjs[i%len(adjs)]
		m := mids[(i/len(adjs))%len(mids)]
		n := nouns[(i/(len(adjs)*len(mids)))%len(nouns)]
		rec = append(rec, a+" "+m+" "+n)
	}

	// Build a real production DynamicValOptions with inbound JSON + headers
	// so opts.IsInboundFieldValue is wired (same shape as proxy.go:6362).
	mocks := make([]*models.Mock, 0, 16)
	for i := 0; i < 16; i++ {
		mocks = append(mocks, &models.Mock{
			Name: fmt.Sprintf("mock-rec-%d", i),
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: base.Add(time.Duration(i) * time.Millisecond),
				ResTimestampMock: base.Add(time.Duration(i)*time.Millisecond + time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: models.MethodPost, URL: "/items", Body: fmt.Sprintf(`{"name":%q}`, rec[i])},
				HTTPResp:         &models.HTTPResp{StatusCode: 201, Body: `{"ok":true}`},
			},
		})
	}
	inbound := dynamicval.NewKnownSet()
	inbound.AddInboundTokensFromText(`{"category":"Widget","ref":"99210"}`)
	inbound.AddInboundFieldValue("x-request-mode", "normal")
	inbound.Freeze()

	db := newExactOriginDB(mocks...)
	db.inbound = inbound

	setOpts := DynamicValOptions(newExactOriginDB(mocks...), base.Add(time.Second))
	setOpts.FieldName = "name"
	setCol := dynamicval.PrepareGeneratedPhraseColumn(rec, setOpts)
	if !setCol.Valid() {
		t.Fatalf("expected 2000-recording set-wide column to be valid")
	}

	testOpts := DynamicValOptions(db, base.Add(time.Second))
	testOpts.FieldName = "name"
	if testOpts.IsInboundFieldValue == nil || testOpts.AnyKnownWordOrPhraseIn == nil {
		t.Fatalf("expected production DynamicValOptions to wire both IsInboundFieldValue and AnyKnownWordOrPhraseIn")
	}

	// 2,000x ForTest over 2,000 recordings with real DynamicValOptions MUST
	// stay O(min(|inbound|, |recorded|)) with 0 allocations per call.
	start := time.Now()
	var specialized dynamicval.GeneratedPhraseColumn
	for i := 0; i < 2000; i++ {
		specialized = setCol.ForTest(testOpts)
		if !specialized.Valid() {
			t.Fatalf("ForTest unexpectedly invalidated clean test %d", i)
		}
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("2000x ForTest through real DynamicValOptions took %v, expected fast O(min(|in|,|rec|)) path", elapsed)
	}

	if v, reason := specialized.MatchLive(true, "Quiet Stone Lantern", testOpts); v != dynamicval.VerdictUnclear || reason != dynamicval.GeneratedPhraseColumnReason {
		t.Fatalf("MatchLive through real DynamicValOptions = (%v,%q), want VerdictUnclear", v, reason)
	}

	if testing.Short() {
		return
	}
	// Run zero-alloc check only under non-race builds (race detector adds
	// closure/sync instrumentation allocations).
	if allocs := testing.AllocsPerRun(50, func() {
		tc := setCol.ForTest(testOpts)
		if !tc.Valid() {
			t.Fatalf("expected valid")
		}
	}); allocs > 0 && !isRaceEnabledIntegrations() {
		t.Fatalf("ForTest through real DynamicValOptions allocated %.1f times/op, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(50, func() {
		v, _ := specialized.MatchLive(true, "quiet stone lantern", testOpts)
		if v != dynamicval.VerdictUnclear {
			t.Fatalf("unexpected verdict %v", v)
		}
	}); allocs > 0 && !isRaceEnabledIntegrations() {
		t.Fatalf("MatchLive (lowercase) through real DynamicValOptions allocated %.1f times/op, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(50, func() {
		v, _ := specialized.MatchLive(true, "Quiet Stone Lantern", testOpts)
		if v != dynamicval.VerdictUnclear {
			t.Fatalf("unexpected verdict %v", v)
		}
	}); allocs > 1 && !isRaceEnabledIntegrations() {
		t.Fatalf("MatchLive (TitleCase) through real DynamicValOptions allocated %.1f times/op, want <= 1", allocs)
	}
}
