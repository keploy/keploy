package integrations

import (
	"encoding/base64"
	"fmt"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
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
			HTTPReq:          &models.HTTPReq{Method: "GET", URL: "/partners"},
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
	body := `{"first_name":"Alice","last_name":"Smith","title":"Pine Stool","garden_id":7}`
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
	withInboundTitle := append(append([]string{}, appMinted[:5]...), "Pine Stool")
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
				HTTPReq:          &models.HTTPReq{Method: "POST", URL: "/items", Body: fmt.Sprintf(`{"name":%q}`, rec[i])},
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

	setOpts := DynamicValSetPhraseOptions(newExactOriginDB(mocks...), "name", base.Add(time.Second))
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

func TestDynamicValOptions_PhraseOriginBoundariesAndCutLog(t *testing.T) {
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	products := []string{
		"Blue Garden Chair",
		"Red Velvet Sofa",
		"Oak Dining Table",
		"Silver Coffee Maker",
		"Bright Solar Lamp",
		"Warm Cedar Bench",
	}

	t.Run("products_then_order_items_and_kafka_stream", func(t *testing.T) {
		var mocks []*models.Mock
		for i, p := range products {
			ts := base.Add(time.Duration(i+1) * time.Second)
			mocks = append(mocks, &models.Mock{
				Name: fmt.Sprintf("mock-prod-%d", i+1),
				Kind: models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(5 * time.Millisecond),
					HTTPReq:          &models.HTTPReq{Method: "POST", URL: "/products", Body: fmt.Sprintf(`{"name":%q}`, p)},
					HTTPResp:         &models.HTTPResp{StatusCode: 201, Body: `{"ok":true}`},
				},
			})
		}
		for i, p := range products {
			selTS := base.Add(time.Duration(i+7) * time.Second)
			mocks = append(mocks, &models.Mock{
				Name: fmt.Sprintf("mock-select-%d", i+1),
				Kind: models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: selTS,
					ResTimestampMock: selTS.Add(5 * time.Millisecond),
					HTTPReq:          &models.HTTPReq{Method: "GET", URL: fmt.Sprintf("/products/%d", i+1)},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: fmt.Sprintf(`{"name":%q}`, p)},
				},
			})
		}
		// Long Kafka streaming answer started at t=20s, ended at t=60s carrying "Violet Maple Stool".
		mocks = append(mocks, &models.Mock{
			Name: "mock-kafka-stream",
			Kind: models.KAFKA,
			Spec: models.MockSpec{
				ReqTimestampMock: base.Add(20 * time.Second),
				ResTimestampMock: base.Add(60 * time.Second),
				GenericResponses: []models.Payload{
					{Message: []models.OutputBinary{{Type: "utf-8", Data: `{"name":"Violet Maple Stool"}`}}},
				},
			},
		})

		inbound := dynamicval.NewKnownSet()
		inbound.AddInboundTokensFromText(`{"product_id":1}`)
		inbound.Freeze()
		db := newExactOriginDB(mocks...)
		db.inbound = inbound

		// Write to products at t=6s (before SELECT at t=7s): allowed.
		prodOpts := DynamicValOptions(db, base.Add(6*time.Second))
		prodOpts.FieldName = "name"
		if v, _ := dynamicval.MatchGeneratedPhraseColumnVerdict(true, products, "Maple Forest Desk", prodOpts); v != dynamicval.VerdictUnclear {
			t.Fatalf("products write before select = %v, want VerdictUnclear", v)
		}

		// Write to order_items at t=7.01s (after SELECT at t=7s): MUST refuse "Garden Furniture Set".
		orderOpts := DynamicValOptions(db, base.Add(7*time.Second+10*time.Millisecond))
		orderOpts.FieldName = "product_name"
		if v, _ := dynamicval.MatchGeneratedPhraseColumnVerdict(true, products, "Garden Furniture Set", orderOpts); v != dynamicval.VerdictDifferent {
			t.Fatalf("order_items write after select = %v, want VerdictDifferent", v)
		}

		// Write mid-stream at t=25s (Kafka stream 20s..60s): MUST refuse.
		streamCol := append(append([]string{}, products[:5]...), "Violet Maple Stool")
		midStreamOpts := DynamicValOptions(db, base.Add(25*time.Second))
		midStreamOpts.FieldName = "product_name"
		if v, _ := dynamicval.MatchGeneratedPhraseColumnVerdict(true, streamCol, "Fresh Pine Desk", midStreamOpts); v != dynamicval.VerdictDifferent {
			t.Fatalf("mid-stream write = %v, want VerdictDifferent", v)
		}
	})

	t.Run("mock_replay_no_inbound_index_refuses", func(t *testing.T) {
		// keploy mock replay arms ExactMatching with no open test (inbound == nil).
		names := []string{"Alice Smith", "Bob Jones", "Carol White", "David Brown", "Emma Clark", "Frank Lewis"}
		var mocks []*models.Mock
		for i, n := range names {
			ts := base.Add(time.Duration(i+1) * time.Second)
			mocks = append(mocks, &models.Mock{
				Name: fmt.Sprintf("mock-ins-%d", i+1),
				Kind: models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(5 * time.Millisecond),
					HTTPReq:          &models.HTTPReq{Method: "POST", URL: "/users", Body: fmt.Sprintf(`{"name":%q}`, n)},
					HTTPResp:         &models.HTTPResp{StatusCode: 201, Body: `{"ok":true}`},
				},
			})
		}
		dbNoInbound := newExactOriginDB(mocks...)
		dbNoInbound.inbound = nil

		opts := DynamicValOptions(dbNoInbound, base.Add(10*time.Second))
		opts.FieldName = "full_name"
		if opts.IsKnownWordOrPhrase != nil || opts.AnyKnownWordOrPhraseIn != nil {
			t.Fatalf("expected DynamicValOptions without inbound index to leave phrase hooks nil")
		}
		if v, _ := dynamicval.MatchGeneratedPhraseColumnVerdict(true, names, "Grace Miller", opts); v != dynamicval.VerdictDifferent {
			t.Fatalf("mock replay one-shot = %v, want VerdictDifferent", v)
		}
		setOpts := DynamicValSetPhraseOptions(dbNoInbound, "full_name", base.Add(10*time.Second))
		setCol := dynamicval.PrepareGeneratedPhraseColumn(names, setOpts)
		if !setCol.Valid() {
			t.Fatalf("expected DynamicValSetPhraseOptions set-wide Prepare to succeed")
		}
		if tc := setCol.ForTest(opts); tc.Valid() {
			t.Fatalf("ForTest without inbound index must be invalid")
		}
		if v, _ := setCol.MatchLive(true, "Grace Miller", opts); v != dynamicval.VerdictDifferent {
			t.Fatalf("MatchLive without inbound index = %v, want VerdictDifferent", v)
		}
		// Calling one-shot, ForTest, or MatchLive with DynamicValSetPhraseOptions
		// directly MUST also fail closed.
		if v, _ := dynamicval.MatchGeneratedPhraseColumnVerdict(true, names, "Grace Miller", setOpts); v != dynamicval.VerdictDifferent {
			t.Fatalf("one-shot with DynamicValSetPhraseOptions = %v, want VerdictDifferent", v)
		}
		if tc := setCol.ForTest(setOpts); tc.Valid() {
			t.Fatalf("ForTest with DynamicValSetPhraseOptions must be invalid")
		}
		if v, _ := setCol.MatchLive(true, "Grace Miller", setOpts); v != dynamicval.VerdictDifferent {
			t.Fatalf("MatchLive with DynamicValSetPhraseOptions = %v, want VerdictDifferent", v)
		}
	})

	t.Run("skipped_or_undecodable_body_refuses", func(t *testing.T) {
		skippedMock := &models.Mock{
			Name: "mock-catalogue-skipped",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: base,
				ResTimestampMock: base.Add(5 * time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: "/catalogue"},
				HTTPResp: &models.HTTPResp{
					StatusCode:  200,
					BodySkipped: true,
				},
			},
		}
		inbound := dynamicval.NewKnownSet()
		inbound.AddInboundTokensFromText(`{"id":1}`)
		inbound.Freeze()
		db := newExactOriginDB(skippedMock)
		db.inbound = inbound

		opts := DynamicValOptions(db, base.Add(time.Second))
		opts.FieldName = "product_name"
		if len(opts.SkippedBodies) == 0 {
			t.Fatalf("expected SkippedBodies to be populated")
		}
		if v, _ := dynamicval.MatchGeneratedPhraseColumnVerdict(true, products, "Maple Forest Desk", opts); v != dynamicval.VerdictDifferent {
			t.Fatalf("skipped body one-shot = %v, want VerdictDifferent", v)
		}
		setOpts := DynamicValSetPhraseOptions(db, "product_name", base.Add(time.Second))
		if col := dynamicval.PrepareGeneratedPhraseColumn(products, setOpts); col.Valid() {
			t.Fatalf("DynamicValSetPhraseOptions with skipped body must fail closed")
		}
	})

	t.Run("logs_once_per_set_when_phrase_index_cut", func(t *testing.T) {
		// Do NOT call zap.ReplaceGlobals: verify the notice reaches the real
		// proxy logger supplied via DynamicValLoggerProvider even when zap.L()
		// is Nop (production default).
		core, logs := observer.New(zapcore.InfoLevel)
		proxyLogger := zap.New(core)

		var bigJSON strings.Builder
		bigJSON.WriteByte('{')
		for i := 0; i < 600; i++ {
			if i > 0 {
				bigJSON.WriteByte(',')
			}
			fmt.Fprintf(&bigJSON, `"k%d":"SecretUserValue%d"`, i, i)
		}
		bigJSON.WriteByte('}')

		mock1 := &models.Mock{
			Name: "mock-big-batch-1",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: base,
				ResTimestampMock: base.Add(5 * time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: "/batch1"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: bigJSON.String()},
			},
		}
		mock2 := &models.Mock{
			Name: "mock-big-batch-2",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: base.Add(time.Second),
				ResTimestampMock: base.Add(time.Second + 5*time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: "/batch2"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: bigJSON.String()},
			},
		}
		inbound := dynamicval.NewKnownSet()
		inbound.AddInboundTokensFromText(`{"ok":1}`)
		inbound.Freeze()
		baseDB := newExactOriginDB(mock1, mock2)
		baseDB.inbound = inbound
		db := &loggedExactOriginDB{stubOriginDB: baseDB, logger: proxyLogger}

		opts := DynamicValOptions(db, base.Add(2*time.Second))
		opts.FieldName = "product_name"
		if v, _ := dynamicval.MatchGeneratedPhraseColumnVerdict(true, products, "Maple Forest Desk", opts); v != dynamicval.VerdictDifferent {
			t.Fatalf("cut index must refuse, got %v", v)
		}

		entries := logs.FilterMessage("generated phrase index disabled for test set due to indexing limit").All()
		if len(entries) != 1 {
			t.Fatalf("expected exactly 1 phrase-cut log line per set, got %d", len(entries))
		}
		fields := entries[0].ContextMap()
		if fields["mock"] != "mock-big-batch-1" {
			t.Fatalf("expected first cut mock mock-big-batch-1, got %v", fields["mock"])
		}
		if fields["reason"] != "more than 512 strings in text" {
			t.Fatalf("expected reason 'more than 512 strings in text', got %v", fields["reason"])
		}
		if strings.Contains(fmt.Sprintf("%v", fields), "SecretUserValue") {
			t.Fatalf("log line must not leak user values: %v", fields)
		}
	})
}

type loggedExactOriginDB struct {
	*stubOriginDB
	logger *zap.Logger
}

func (d *loggedExactOriginDB) DynamicValLogger() *zap.Logger {
	return d.logger
}
