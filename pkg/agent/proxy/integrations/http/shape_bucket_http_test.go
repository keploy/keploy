package http

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

// TestHTTPShapeBucket_ExtractorPositionSafetyTable verifies HTTP/1.1 slot
// classification (safe, date, UUID, unsafe) and answer flags (AnswerHasData,
// ShapeBucketRecEchoesID) across read and write surfaces.
func TestHTTPShapeBucket_ExtractorPositionSafetyTable(t *testing.T) {
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	makeReq := func(method, rawURL, body string) *req {
		u, err := url.Parse(rawURL)
		if err != nil {
			t.Fatal(err)
		}
		return &req{
			method: method,
			url:    u,
			header: http.Header{
				"Host":         {"api.internal"},
				"Content-Type": {"application/json"},
			},
			body: []byte(body),
		}
	}
	makeRec := func(name, method, rawURL, reqBody, respBody string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: recTS,
				HTTPReq: &models.HTTPReq{
					Method: models.Method(method),
					URL:    rawURL,
					Header: map[string]string{"Host": "api.internal", "Content-Type": "application/json"},
					Body:   reqBody,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       respBody,
				},
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime: models.LifetimeSession,
				Consume:  models.ConsumeReuse,
			},
		}
	}

	type wantSlot struct {
		name  string
		class integrations.ShapeBucketSlotClass
	}
	cases := []struct {
		name        string
		method      string
		rawURL      string
		reqBody     string
		respBody    string
		wantSlots   []wantSlot
		wantHasData bool
		wantEchoes  bool
	}{
		{
			name:     "dated_read_query_id_safe_day_date",
			method:   "GET",
			rawURL:   "http://api.internal/v1/orders?id=1001&day=2026-12-27",
			respBody: `{"id":1001,"total":42}`,
			wantSlots: []wantSlot{
				{"query.day", integrations.ShapeBucketSlotDate},
				{"query.id", integrations.ShapeBucketSlotPlain},
			},
			wantHasData: true,
			wantEchoes:  true,
		},
		{
			name:     "dated_write_body_id_and_email_safe_day_date_latency_unsafe",
			method:   "POST",
			rawURL:   "http://api.internal/v1/orders",
			reqBody:  `{"id":1001,"email":"alice@example.com","day":"2026-12-27","latency_ms":"15ms","attempt":2}`,
			respBody: `{"ok":true}`,
			wantSlots: []wantSlot{
				{"body.attempt", integrations.ShapeBucketSlotUnsafe},
				{"body.day", integrations.ShapeBucketSlotDate},
				{"body.email", integrations.ShapeBucketSlotPlain},
				{"body.id", integrations.ShapeBucketSlotPlain},
				{"body.latency_ms", integrations.ShapeBucketSlotUnsafe},
			},
			wantHasData: false,
			wantEchoes:  false,
		},
		{
			name:     "uuid_write_echoing_id_sets_EchoesID",
			method:   "POST",
			rawURL:   "http://api.internal/v1/items",
			reqBody:  `{"id":"550e8400-e29b-41d4-a716-446655440001","amount":50}`,
			respBody: `wrote-550e8400-e29b-41d4-a716-446655440001`,
			wantSlots: []wantSlot{
				{"body.amount", integrations.ShapeBucketSlotPlain},
				{"body.id", integrations.ShapeBucketSlotUUID},
			},
			wantHasData: true,
			wantEchoes:  true,
		},
		{
			name:     "uuid_write_bare_receipt_no_echo",
			method:   "POST",
			rawURL:   "http://api.internal/v1/events",
			reqBody:  `{"id":"550e8400-e29b-41d4-a716-446655440002","request_id":"req-abc"}`,
			respBody: `{"ok":true}`,
			wantSlots: []wantSlot{
				{"body.id", integrations.ShapeBucketSlotUUID},
				{"body.request_id", integrations.ShapeBucketSlotUnsafe},
			},
			wantHasData: false,
			wantEchoes:  false,
		},
		{
			name:     "uuid_write_returning_generated_seq_has_data_no_echo",
			method:   "POST",
			rawURL:   "http://api.internal/v1/ledger",
			reqBody:  `{"id":"550e8400-e29b-41d4-a716-446655440003","amount":99}`,
			respBody: `{"seq":7100001}`,
			wantSlots: []wantSlot{
				{"body.amount", integrations.ShapeBucketSlotPlain},
				{"body.id", integrations.ShapeBucketSlotUUID},
			},
			wantHasData: true,
			wantEchoes:  false,
		},
		{
			name:     "uuid_read_query_uuid_classified_uuid",
			method:   "GET",
			rawURL:   "http://api.internal/v1/items?id=550e8400-e29b-41d4-a716-446655440004",
			respBody: `{"item":"widget"}`,
			wantSlots: []wantSlot{
				{"query.id", integrations.ShapeBucketSlotUUID},
			},
			wantHasData: true,
			wantEchoes:  false,
		},
		{
			name:     "uuid_plus_date_write_everyday_fields",
			method:   "POST",
			rawURL:   "http://api.internal/v1/orders",
			reqBody:  `{"id":"550e8400-e29b-41d4-a716-446655440005","made":"2026-12-27","amount":125,"mail":"u1@example.com"}`,
			respBody: `{"seq":7100002}`,
			wantSlots: []wantSlot{
				{"body.amount", integrations.ShapeBucketSlotPlain},
				{"body.id", integrations.ShapeBucketSlotUUID},
				{"body.made", integrations.ShapeBucketSlotDate},
				{"body.mail", integrations.ShapeBucketSlotPlain},
			},
			wantHasData: true,
			wantEchoes:  false,
		},
		{
			name:     "uuid_plus_date_read_path_and_query",
			method:   "GET",
			rawURL:   "http://api.internal/own/550e8400-e29b-41d4-a716-446655440006?before=2026-12-27",
			respBody: `own-550e8400-e29b-41d4-a716-446655440006`,
			wantSlots: []wantSlot{
				{"query.before", integrations.ShapeBucketSlotDate},
			},
			wantHasData: true,
			wantEchoes:  false,
		},
		{
			name:     "null_and_empty_body_fields_distinct_plain_slots",
			method:   "POST",
			rawURL:   "http://api.internal/v1/nulls",
			reqBody:  `{"a":null,"b":""}`,
			respBody: `{"ok":true}`,
			wantSlots: []wantSlot{
				{"body.a", integrations.ShapeBucketSlotPlain},
				{"body.b", integrations.ShapeBucketSlotPlain},
			},
			wantHasData: false,
			wantEchoes:  false,
		},
	}

	t.Run("array_body_flattens_small_and_falls_back_large_and_multi_value_query", func(t *testing.T) {
		ctx := context.Background()
		arrIn := makeReq("POST", "http://api.internal/v1/batch", `{"tenant":"acme","items":[{"sku":"SKU-1","qty":2}]}`)
		arrSpec, ok := buildHTTPBucketLiveSpec(arrIn, liveDestination(ctx, arrIn), "POST:/v1/batch", "", true, true, true, nil)
		if !ok {
			t.Fatalf("expected small JSON array body to flatten into ShapeBucketIndex slots")
		}
		var foundSKU bool
		for _, sl := range arrSpec.liveSlots {
			if sl.FieldName == "body.items[0].sku" && sl.Value == "SKU-1" {
				foundSKU = true
			}
		}
		if !foundSKU {
			t.Fatalf("expected body.items[0].sku=SKU-1 slot, got %+v", arrSpec.liveSlots)
		}
		var bigElems []string
		for i := 0; i < 17; i++ {
			bigElems = append(bigElems, fmt.Sprintf(`"item-%02d"`, i))
		}
		bigArrIn := makeReq("POST", "http://api.internal/v1/batch", `{"tenant":"acme","tags":[`+strings.Join(bigElems, ",")+`]}`)
		if _, ok := buildHTTPBucketLiveSpec(bigArrIn, liveDestination(ctx, bigArrIn), "POST:/v1/batch", "", true, true, true, nil); ok {
			t.Fatalf("expected >16-element JSON array body to fall back (ok=false)")
		}
		mqIn := makeReq("GET", "http://api.internal/v1/items?tag=a&tag=b", "")
		if _, ok := buildHTTPBucketLiveSpec(mqIn, liveDestination(ctx, mqIn), "GET:/v1/items", "", true, true, true, nil); ok {
			t.Fatalf("expected multi-value query params to fall back (ok=false)")
		}
	})

	t.Run("selector_header_and_auth_token_slots", func(t *testing.T) {
		ctx := context.Background()
		in := makeReq("GET", "http://api.internal/v1/profile?fields=basic", "")
		in.header.Set("X-Tenant-Id", "tenant-B")
		in.header.Set("X-Auth-Token", "tok-B")
		spec, ok := buildHTTPBucketLiveSpec(in, liveDestination(ctx, in), "GET:/v1/profile", "", true, true, true, nil)
		if !ok {
			t.Fatalf("expected ok=true for selector header request")
		}
		if spec.loginHash == 0 {
			t.Fatalf("expected non-zero loginHash for X-Auth-Token")
		}
		foundTenant := false
		for _, sl := range spec.liveSlots {
			if sl.FieldName == "hdr.x-tenant-id" && sl.Value == "tenant-B" {
				foundTenant = true
			}
		}
		if !foundTenant {
			t.Fatalf("expected hdr.x-tenant-id=tenant-B slot, got %+v", spec.liveSlots)
		}
		recA := makeRec("m-a", "GET", "http://api.internal/v1/profile?fields=basic", "", `{"tenant":"A"}`)
		recA.Spec.HTTPReq.Header["X-Tenant-Id"] = "tenant-A"
		recA.Spec.HTTPReq.Header["X-Auth-Token"] = "tok-A"
		extA := extractHTTPShapeBucketRecord(recA, spec, nil)
		if extA.Undecided || extA.LoginHash == spec.loginHash {
			t.Fatalf("expected distinct LoginHash for tok-A vs tok-B, got undecided=%v hashA=%d hashB=%d", extA.Undecided, extA.LoginHash, spec.loginHash)
		}
	})

	t.Run("multi_date_weekday_matches_later_date_slot", func(t *testing.T) {
		slots := []integrations.ShapeBucketSlot{
			{FieldName: "query.from", Value: "2026-12-20", Class: integrations.ShapeBucketSlotDate},
			{FieldName: "query.to", Value: "2026-12-28", Class: integrations.ShapeBucketSlotDate},
		}
		if !httpBucketWeekdayMatchesLiveDate("Monday", slots) {
			t.Fatalf("expected Monday to match second date slot 2026-12-28")
		}
	})

	ctx := context.Background()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			liveIn := makeReq(tc.method, tc.rawURL, tc.reqBody)
			liveDest := liveDestination(ctx, liveIn)
			spec, ok := buildHTTPBucketLiveSpec(liveIn, liveDest, tc.method+":"+liveIn.url.Path, "", true, true, true, nil)
			if !ok {
				t.Fatalf("buildHTTPBucketLiveSpec returned ok=false")
			}
			rec := makeRec("m-1", tc.method, tc.rawURL, tc.reqBody, tc.respBody)
			ext := extractHTTPShapeBucketRecord(rec, spec, nil)
			if ext.Undecided {
				t.Fatalf("unexpected Undecided=true")
			}
			if ext.AnswerHasData != tc.wantHasData {
				t.Fatalf("AnswerHasData=%v, want %v", ext.AnswerHasData, tc.wantHasData)
			}
			gotEcho := ext.Flags&integrations.ShapeBucketRecEchoesID != 0
			if gotEcho != tc.wantEchoes {
				t.Fatalf("EchoesID=%v, want %v", gotEcho, tc.wantEchoes)
			}
			if len(ext.Slots) != len(tc.wantSlots) {
				t.Fatalf("slot count=%d, want %d (%+v)", len(ext.Slots), len(tc.wantSlots), ext.Slots)
			}
			for i, ws := range tc.wantSlots {
				if ext.Slots[i].FieldName != ws.name || ext.Slots[i].Class != ws.class {
					t.Fatalf("slot[%d]=(%s, class=%d), want (%s, class=%d)",
						i, ext.Slots[i].FieldName, ext.Slots[i].Class, ws.name, ws.class)
				}
			}
		})
	}
}
