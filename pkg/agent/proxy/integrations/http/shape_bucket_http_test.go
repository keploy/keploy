package http

import (
	"context"
	"net/http"
	"net/url"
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
			name:     "array_body_field_downgraded_unsafe",
			method:   "POST",
			rawURL:   "http://api.internal/v1/batch",
			reqBody:  `{"tenant":"acme","tags":["a","b"]}`,
			respBody: `{"ok":true}`,
			wantSlots: []wantSlot{
				{"body.tags", integrations.ShapeBucketSlotUnsafe},
				{"body.tenant", integrations.ShapeBucketSlotPlain},
			},
			wantHasData: false,
			wantEchoes:  false,
		},
	}

	ctx := context.Background()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			liveIn := makeReq(tc.method, tc.rawURL, tc.reqBody)
			liveDest := liveDestination(ctx, liveIn)
			spec, ok := buildHTTPBucketLiveSpec(liveIn, liveDest, tc.method+":"+liveIn.url.Path, "", true, true, true)
			if !ok {
				t.Fatalf("buildHTTPBucketLiveSpec returned ok=false")
			}
			rec := makeRec("m-1", tc.method, tc.rawURL, tc.reqBody, tc.respBody)
			ext := extractHTTPShapeBucketRecord(rec, spec)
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
