package proxy

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestInboundTemplatizedRequestPairsEndToEnd(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)

	recOrderUUID := "550e8400-e29b-41d4-a716-446655440001"
	sentOrderUUID := "7c9e6679-7425-40de-944b-e07fc1f90ae1"
	otherOrderUUID := "99999999-9999-4999-8999-999999999999"

	recTenantUUID := "11111111-1111-4111-8111-111111111111"
	sentTenantUUID := "22222222-2222-4222-8222-222222222222"

	recSession := "sess_a1b2c3d4e5f6g7h8i9j0"
	sentSession := "sess_z9y8x7w6v5u4t3s2r1q0"

	recBearer := "tok_recorded_9876543210abcdef"
	sentBearer := "tok_sentlive_fedcba0123456789"

	recBodyID := "ord_33333333-3333-4333-8333-333333333333"
	sentBodyID := "ord_44444444-4444-4444-8444-444444444444"

	dm, err := NewDiskMocks(zap.NewNop())
	if err != nil {
		t.Fatalf("NewDiskMocks: %v", err)
	}
	defer func() { _ = dm.Close() }()

	m := &models.Mock{
		Name: "m-order-get",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/orders/" + recOrderUUID},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"id":"` + otherOrderUUID + `"}`},
		},
	}
	if err := dm.Add(m); err != nil {
		t.Fatalf("dm.Add: %v", err)
	}

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	defer mm.Close()

	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		return dm.RangeAll(visit)
	})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })

	p := &Proxy{logger: zap.NewNop()}
	p.setMockManager(mm)
	mm.ServeExactTest("test-templatized", []*models.Mock{m})
	p.SetInboundTestRequest(&models.TestRequest{
		Test: "test-templatized",
		Parts: []models.TestRequestPart{
			{
				Name:     "url",
				Recorded: "http://app.local/tenants/" + recTenantUUID + "/orders/" + recOrderUUID + "?ref=" + recOrderUUID,
				Sent:     "http://app.local/tenants/" + sentTenantUUID + "/orders/" + sentOrderUUID + "?ref=" + sentOrderUUID,
			},
			{
				Name:     "header.cookie",
				Recorded: "session=" + recSession + "; theme=dark",
				Sent:     "session=" + sentSession + "; theme=dark",
			},
			{
				Name:     "header.authorization",
				Recorded: "Bearer " + recBearer,
				Sent:     "Bearer " + sentBearer,
			},
			{
				Name:     "body",
				Recorded: `{"orderRef":"` + recBodyID + `","count":1}`,
				Sent:     `{"orderRef":"` + sentBodyID + `","count":1}`,
			},
		},
	})

	opts := integrations.DynamicValOptions(mm, recAt)
	if opts.IndexIncomplete {
		t.Fatal("expected complete origin index")
	}
	if opts.IsInboundPair == nil {
		t.Fatal("expected DynamicValOptions to wire IsInboundPair from inbound origin")
	}
	// Both recorded and sent inbound tokens are still known outside values.
	if !opts.IsKnownValue(recOrderUUID) || !opts.IsKnownValue(sentOrderUUID) {
		t.Fatal("expected both recorded and sent inbound UUIDs in IsKnownValue")
	}

	// 1. Direct paired UUID and composite Redis key / URL path serve as VerdictAppMinted.
	for _, tc := range []struct {
		name  string
		field string
		rec   string
		live  string
	}{
		{"bare_order_uuid", "id", recOrderUUID, sentOrderUUID},
		{"redis_key_order_uuid", "key", "order:" + recOrderUUID, "order:" + sentOrderUUID},
		{"url_path_order_uuid", "url", "/api/orders/" + recOrderUUID, "/api/orders/" + sentOrderUUID},
		{"dashless_order_uuid", "id", "550e8400e29b41d4a716446655440001", "7c9e6679742540de944be07fc1f90ae1"},
		{"tenant_uuid", "tenant_id", recTenantUUID, sentTenantUUID},
		{"cookie_session_id", "session", recSession, sentSession},
		{"cookie_key_prefix", "key", "sess:" + recSession, "sess:" + sentSession},
		{"bearer_token", "token", recBearer, sentBearer},
		{"json_body_id", "orderRef", recBodyID, sentBodyID},
		{"json_body_inner_uuid", "id", "33333333-3333-4333-8333-333333333333", "44444444-4444-4444-8444-444444444444"},
	} {
		v, k, msg := dynamicval.MatchFieldValueVerdict(tc.field, tc.rec, tc.live, opts)
		if v != dynamicval.VerdictAppMinted || k != dynamicval.KindID {
			t.Errorf("%s: got (%v, %v, %q), want (app_minted, id)", tc.name, v, k, msg)
		}
		if !opts.IsInboundPairMatch(tc.rec, tc.live) {
			t.Errorf("%s: expected IsInboundPairMatch=true", tc.name)
		}
	}

	// 2. Unrelated second ID, reversed pair, and cross-paired tokens MUST stay VerdictDifferent.
	for _, tc := range []struct {
		name  string
		field string
		rec   string
		live  string
	}{
		{"unrelated_other_uuid", "id", recOrderUUID, otherOrderUUID},
		{"redis_key_unrelated_uuid", "key", "order:" + recOrderUUID, "order:" + otherOrderUUID},
		{"reversed_order_uuid", "id", sentOrderUUID, recOrderUUID},
		{"cross_pair_order_vs_tenant", "id", recOrderUUID, sentTenantUUID},
		{"cross_pair_tenant_vs_order", "id", recTenantUUID, sentOrderUUID},
		{"cross_pair_session_vs_bearer", "token", recSession, sentBearer},
	} {
		v, _, msg := dynamicval.MatchFieldValueVerdict(tc.field, tc.rec, tc.live, opts)
		if v != dynamicval.VerdictDifferent {
			t.Errorf("%s: got (%v, %q), want VerdictDifferent", tc.name, v, msg)
		}
		if opts.IsInboundPairMatch(tc.rec, tc.live) {
			t.Errorf("%s: expected IsInboundPairMatch=false", tc.name)
		}
	}

	// 3. MergeInboundOrigin preserves directed inbound pairs across merges.
	extra := dynamicval.NewKnownSet()
	extra.AddInbound("extra-rec-token-123456")
	extra.AddInbound("extra-sent-token-654321")
	extra.AddInboundPair("extra-rec-token-123456", "extra-sent-token-654321")
	mm.MergeInboundOrigin(extra, false)

	optsMerged := integrations.DynamicValOptions(mm, recAt)
	if !optsMerged.IsInboundPairMatch(recOrderUUID, sentOrderUUID) {
		t.Fatal("MergeInboundOrigin lost existing inbound pair")
	}
	if !optsMerged.IsInboundPairMatch("extra-rec-token-123456", "extra-sent-token-654321") {
		t.Fatal("MergeInboundOrigin lost newly merged inbound pair")
	}

	// 4. ServeExactPool clears inbound pairs so test-1 pairs never leak into test-2.
	mm.ServeExactPool(models.PoolKeyNone, nil)
	optsPool := integrations.DynamicValOptions(mm, recAt)
	if optsPool.IsInboundPairMatch(recOrderUUID, sentOrderUUID) {
		t.Fatal("ServeExactPool failed to clear inbound pairs")
	}

	// 5. Non-templatized inbound request (no Recorded vs Sent diffs) leaves IsInboundPair nil.
	mm.ServeExactTest("test-static", []*models.Mock{m})
	p.SetInboundTestRequest(&models.TestRequest{
		Test: "test-static",
		Parts: []models.TestRequestPart{
			{
				Name:     "url",
				Recorded: "http://app.local/orders/" + recOrderUUID,
				Sent:     "http://app.local/orders/" + recOrderUUID,
			},
		},
	})
	optsStatic := integrations.DynamicValOptions(mm, recAt)
	if optsStatic.IsInboundPair != nil {
		t.Fatal("expected nil IsInboundPair when inbound request has no differing pairs")
	}
}

func TestInboundHyphenatedUUIDAndMultiIDBodies(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)

	recPrefUUID := "550e8400-e29b-41d4-a716-446655440001"
	sentPrefUUID := "7c9e6679-7425-40de-944b-e07fc1f90ae1"
	recSufUUID := "11111111-1111-4111-8111-111111111111"
	sentSufUUID := "22222222-2222-4222-8222-222222222222"
	recSharedUUID := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeee0001"
	sentSharedUUID := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeee0002"

	xmlRecUser := "33333333-3333-4333-8333-333333333331"
	xmlSentUser := "44444444-4444-4444-8444-444444444441"
	xmlRecOrder := "55555555-5555-4555-8555-555555555551"
	xmlSentOrder := "66666666-6666-4666-8666-666666666661"

	grpcRecUser := "77777777-7777-4777-8777-777777777771"
	grpcSentUser := "88888888-8888-4888-8888-888888888881"
	grpcRecOrder := "99999999-9999-4999-8999-999999999991"
	grpcSentOrder := "12121212-1212-4121-8121-121212121212"

	txtRecUser := "13131313-1313-4131-8131-131313131313"
	txtSentUser := "14141414-1414-4141-8141-141414141414"
	txtRecOrder := "15151515-1515-4151-8151-151515151515"
	txtSentOrder := "16161616-1616-4161-8161-161616161616"

	dm, err := NewDiskMocks(zap.NewNop())
	if err != nil {
		t.Fatalf("NewDiskMocks: %v", err)
	}
	defer func() { _ = dm.Close() }()

	m := &models.Mock{
		Name: "m-hyphen-multi",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/orders/" + recPrefUUID},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
		},
	}
	if err := dm.Add(m); err != nil {
		t.Fatalf("dm.Add: %v", err)
	}

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	defer mm.Close()

	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		return dm.RangeAll(visit)
	})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })

	p := &Proxy{logger: zap.NewNop()}
	p.setMockManager(mm)
	mm.ServeExactTest("test-hyphen-multi", []*models.Mock{m})
	p.SetInboundTestRequest(&models.TestRequest{
		Test: "test-hyphen-multi",
		Parts: []models.TestRequestPart{
			{
				Name:     "url",
				Recorded: "http://app.local/orders/order-" + recPrefUUID + "/rev/" + recSufUUID + "-v1",
				Sent:     "http://app.local/orders/order-" + sentPrefUUID + "/rev/" + sentSufUUID + "-v1",
			},
			{
				Name:     "body",
				Recorded: `{"ref":"order-` + recSharedUUID + `"}`,
				Sent:     `{"ref":"order-` + sentSharedUUID + `"}`,
			},
			{
				Name:     "xml.body",
				Recorded: `<req version="1"><userId>` + xmlRecUser + `</userId><orderId>` + xmlRecOrder + `</orderId></req>`,
				Sent:     `<req version="1"><userId>` + xmlSentUser + `</userId><orderId>` + xmlSentOrder + `</orderId></req>`,
			},
			{
				Name:     "grpc.body",
				Recorded: "\x0a$" + grpcRecUser + "\x12$" + grpcRecOrder,
				Sent:     "\x0a$" + grpcSentUser + "\x12$" + grpcSentOrder,
			},
			{
				Name:     "text.body",
				Recorded: "user=" + txtRecUser + " order=" + txtRecOrder,
				Sent:     "user=" + txtSentUser + " order=" + txtSentOrder,
			},
		},
	})

	opts := integrations.DynamicValOptions(mm, recAt)
	if opts.IsInboundPair == nil {
		t.Fatal("expected IsInboundPair to be wired")
	}

	for _, tc := range []struct {
		name string
		rec  string
		live string
	}{
		{"hyphen_prefix_bare_uuid", recPrefUUID, sentPrefUUID},
		{"hyphen_prefix_redis_key", "order:" + recPrefUUID, "order:" + sentPrefUUID},
		{"hyphen_suffix_bare_uuid", recSufUUID, sentSufUUID},
		{"hyphen_shared_prefix_bare_uuid", recSharedUUID, sentSharedUUID},
		{"xml_user_id", xmlRecUser, xmlSentUser},
		{"xml_order_id", xmlRecOrder, xmlSentOrder},
		{"grpc_user_id", grpcRecUser, grpcSentUser},
		{"grpc_order_id", grpcRecOrder, grpcSentOrder},
		{"text_user_id", txtRecUser, txtSentUser},
		{"text_order_id", txtRecOrder, txtSentOrder},
	} {
		v, k, msg := dynamicval.MatchFieldValueVerdict("id", tc.rec, tc.live, opts)
		if v != dynamicval.VerdictAppMinted || k != dynamicval.KindID {
			t.Errorf("%s: got (%v, %v, %q), want (app_minted, id)", tc.name, v, k, msg)
		}
	}

	// Cross-pairs and partial UUID fragments MUST NOT be accepted.
	for _, tc := range []struct {
		name string
		rec  string
		live string
	}{
		{"xml_cross_pair", xmlRecUser, xmlSentOrder},
		{"grpc_cross_pair", grpcRecUser, grpcSentOrder},
		{"text_cross_pair", txtRecUser, txtSentOrder},
		{"partial_shared_uuid_fragment", "eeeeeeee0001", "eeeeeeee0002"},
	} {
		if opts.IsInboundPairMatch(tc.rec, tc.live) {
			t.Errorf("%s: expected IsInboundPairMatch=false", tc.name)
		}
		if tc.name != "partial_shared_uuid_fragment" {
			v, _, msg := dynamicval.MatchFieldValueVerdict("id", tc.rec, tc.live, opts)
			if v != dynamicval.VerdictDifferent {
				t.Errorf("%s: got (%v, %q), want VerdictDifferent", tc.name, v, msg)
			}
		}
	}

	// Moved date in query param (date=2026-12-24 -> date=2026-12-25) MUST pair
	// the full date without leaking a short ("24", "25") fragment pair.
	dateReq := &models.TestRequest{
		Parts: []models.TestRequestPart{
			{Recorded: "GET /reports?date=2026-12-24", Sent: "GET /reports?date=2026-12-25"},
		},
	}
	applyInboundTestRequest(mm, dateReq)
	dateOpts := integrations.DynamicValOptions(mm, time.Now().UTC())
	if !dateOpts.IsInboundPairMatch("2026-12-24", "2026-12-25") {
		t.Fatalf("expected full moved date pair (2026-12-24, 2026-12-25) to match")
	}
	if dateOpts.IsInboundPairMatch("24", "25") {
		t.Fatalf("moved date query MUST NOT leak short pair (24, 25)")
	}
	vQty, _, msgQty := dynamicval.MatchFieldValueVerdict("quantity", "24", "25", dateOpts)
	if vQty != dynamicval.VerdictDifferent {
		t.Fatalf("quantity 24 vs 25 MUST stay VerdictDifferent under moved date request, got (%v, %q)", vQty, msgQty)
	}

	// Signed query param (delta=-1 -> delta=-2) MUST NOT leak positive pair ("1", "2").
	negReq := &models.TestRequest{
		Parts: []models.TestRequestPart{
			{Recorded: "GET /calc?delta=-1", Sent: "GET /calc?delta=-2"},
		},
	}
	applyInboundTestRequest(mm, negReq)
	negOpts := integrations.DynamicValOptions(mm, time.Now().UTC())
	if negOpts.IsInboundPairMatch("1", "2") {
		t.Fatalf("signed query param delta=-1 -> delta=-2 MUST NOT leak positive pair (1, 2)")
	}

	// Cut-out pieces under 6 digits MUST NOT be stored regardless of separator
	// (slash 24/12/2026, dot 24.12.2026, colon 10:15, version 1.2.3).
	for _, tc := range []struct {
		name     string
		partName string
		rec      string
		sent     string
		fullRec  string
		fullSent string
		leakRec  string
		leakSent string
	}{
		{"slash_date", "url", "http://app.local/reports?date=24/12/2026", "http://app.local/reports?date=25/12/2026", "24/12/2026", "25/12/2026", "24", "25"},
		{"dot_date", "url", "http://app.local/reports?date=24.12.2026", "http://app.local/reports?date=25.12.2026", "24.12.2026", "25.12.2026", "24", "25"},
		{"colon_time", "url", "http://app.local/slots?at=10:15", "http://app.local/slots?at=11:15", "10:15", "11:15", "10", "11"},
		{"semver", "url", "http://app.local/release?ver=1.2.3", "http://app.local/release?ver=1.2.4", "1.2.3", "1.2.4", "3", "4"},
		{"text_body_slash_date", "text.body", "date 24/12/2026 ok", "date 25/12/2026 ok", "date 24/12/2026 ok", "date 25/12/2026 ok", "24", "25"},
	} {
		req := &models.TestRequest{
			Parts: []models.TestRequestPart{
				{Name: tc.partName, Recorded: tc.rec, Sent: tc.sent},
			},
		}
		applyInboundTestRequest(mm, req)
		sOpts := integrations.DynamicValOptions(mm, time.Now().UTC())
		if sOpts.IsInboundPair == nil || !sOpts.IsInboundPair(tc.fullRec, tc.fullSent) {
			t.Errorf("%s: expected full pair (%q, %q) to be stored", tc.name, tc.fullRec, tc.fullSent)
		}
		if sOpts.IsInboundPair != nil && sOpts.IsInboundPair(tc.leakRec, tc.leakSent) {
			t.Errorf("%s: MUST NOT store cut-out piece (%q, %q)", tc.name, tc.leakRec, tc.leakSent)
		}
		if sOpts.IsInboundPairMatch(tc.leakRec, tc.leakSent) {
			t.Errorf("%s: IsInboundPairMatch MUST stay false for cut-out piece (%q, %q)", tc.name, tc.leakRec, tc.leakSent)
		}
		vQty, _, msgQty := dynamicval.MatchFieldValueVerdict("quantity", tc.leakRec, tc.leakSent, sOpts)
		if vQty != dynamicval.VerdictDifferent {
			t.Errorf("%s: quantity %q->%q MUST stay VerdictDifferent, got (%v, %q)", tc.name, tc.leakRec, tc.leakSent, vQty, msgQty)
		}
	}

	// End-to-end weak inbound pair scoping: short numeric pair from test request
	// (order_id: 1->2, custom_slot: 7->8, invoice_id: 100->200) returns
	// VerdictUnclear (NO echo/binding) ONLY in id-like or learned field;
	// quantity, page, limit, price, amount stay VerdictDifferent.
	weakReq := &models.TestRequest{
		Parts: []models.TestRequestPart{
			{
				Name:     "body",
				Recorded: `{"order_id":1,"invoice_id":100,"custom_slot":7}`,
				Sent:     `{"order_id":2,"invoice_id":200,"custom_slot":8}`,
			},
		},
	}
	applyInboundTestRequest(mm, weakReq)
	wOpts := integrations.DynamicValOptions(mm, time.Now().UTC())
	if wOpts.IsInboundFieldPair == nil || wOpts.LookupInboundLiveHashes == nil || wOpts.LookupInboundRecHashes == nil {
		t.Fatal("expected DynamicValOptions to wire IsInboundFieldPair and hash lookup callbacks")
	}
	for _, tc := range []struct {
		field string
		rec   string
		live  string
		want  dynamicval.Verdict
	}{
		{"order_id", "1", "2", dynamicval.VerdictUnclear},
		{"user_id", "1", "2", dynamicval.VerdictUnclear},
		{"body.custom_slot", "7", "8", dynamicval.VerdictUnclear},
		{"quantity", "1", "2", dynamicval.VerdictDifferent},
		{"page", "1", "2", dynamicval.VerdictDifferent},
		{"limit", "1", "2", dynamicval.VerdictDifferent},
		{"price", "1", "2", dynamicval.VerdictDifferent},
		{"amount", "100", "200", dynamicval.VerdictDifferent},
		{"other_num", "1", "2", dynamicval.VerdictDifferent},
	} {
		v, k, msg := dynamicval.MatchFieldValueVerdict(tc.field, tc.rec, tc.live, wOpts)
		if v != tc.want {
			t.Errorf("weak pair field=%q %q->%q: got (%v, %v, %q), want %v", tc.field, tc.rec, tc.live, v, k, msg, tc.want)
		}
		if v == dynamicval.VerdictUnclear && k != dynamicval.KindNone {
			t.Errorf("weak pair field=%q must have KindNone (no echo/binding), got %v", tc.field, k)
		}
		if _, legacyOK := dynamicval.MatchFieldValue(tc.field, tc.rec, tc.live, wOpts); legacyOK {
			t.Errorf("weak pair field=%q must return legacy ok=false", tc.field)
		}
	}
}
