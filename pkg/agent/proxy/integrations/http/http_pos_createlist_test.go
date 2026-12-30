package http

import (
	"context"
	nethttp "net/http"
	"regexp"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestHTTP_PositionalIsolation_NeighborPosition verifies that masking a
// single indexed position (body.items.0.email or path.1) never masks the
// neighbor position (body.items.1.email or path.3): a stranger customer C at
// the neighbor position is refused with zero mocks consumed, while own A and B
// serve in recorded order through the final MayServe gate.
func TestHTTP_PositionalIsolation_NeighborPosition(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	earlierTS := t0.Add(10 * time.Second)
	openTS := t0.Add(40 * time.Second)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: t0.Add(9 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "test-2", Start: t0.Add(39 * time.Second), End: t0.Add(45 * time.Second)},
	}

	t.Run("json_body_items_0_masked_items_1_neighbor_clear", func(t *testing.T) {
		mk := func(name string, seq int, maskedEmail, neighborCust, reqID string, ts time.Time) *models.Mock {
			m := makeHTTPMayServeMock(
				name, seq, nethttp.MethodPost, "http://127.0.0.1:8097/v1/batch", "application/json",
				`{"items":[{"email":"`+maskedEmail+`"},{"email":"`+neighborCust+`"}],"req_id":"`+reqID+`"}`,
				`{"served":"`+name+`"}`,
				ts, true, httpMayServeMaskMode{}, nil,
			)
			m.Spec.Metadata[piiMetadataKey] = "v1:test"
			m.Spec.Metadata[piiFieldsMetadataKey] = "email: request.body.items.0.email"
			m.Noise = append(m.Noise, "^"+regexp.QuoteMeta(maskedEmail)+"$")
			return m
		}
		recMasked := "masked-0@example.com"
		liveMasked := "live-masked-0@example.com"
		prevA := mk("prev-a1", 1, recMasked, "cust-a-1001", "11111111-1111-4111-8111-111111111111", earlierTS)
		prevB := mk("prev-b1", 2, recMasked, "cust-b-2002", "22222222-2222-4222-8222-222222222222", earlierTS.Add(time.Millisecond))
		openA := mk("open-a1", 3, recMasked, "cust-a-1001", "33333333-3333-4333-8333-333333333333", openTS)
		openB := mk("open-b1", 4, recMasked, "cust-b-2002", "44444444-4444-4444-8444-444444444444", openTS.Add(time.Millisecond))

		db := &learn4RefuseTestDB{
			mayServeDoorDB: buildMayServeDoorDB(
				true, true, true, openTS, httpMayServeMaskMode{},
				[]*models.Mock{openA, openB}, []*models.Mock{prevA, prevB}, windows,
			),
		}
		h := New(zap.NewNop()).(*HTTP)

		// 1. Stranger customer C at neighbor items.1.email MUST be refused.
		inC := makeSoleOwnWritePostReq(t, "/v1/batch",
			`{"items":[{"email":"`+liveMasked+`"},{"email":"cust-c-9999"}],"req_id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"}`)
		var how servedAs
		okC, servedC, _, errC := h.matchServing(context.Background(), &how, inC, db, db, nil, nil, nil, true, false, false, true, false)
		if errC != nil {
			t.Fatalf("neighbor stranger C error: %v", errC)
		}
		if okC || servedC != nil {
			t.Fatalf("stranger customer at neighbor body.items.1.email must be refused when only items.0.email is masked, got %v", servedC)
		}

		// 2. Own A then own B at neighbor items.1.email MUST still be served in order.
		inA := makeSoleOwnWritePostReq(t, "/v1/batch",
			`{"items":[{"email":"`+liveMasked+`"},{"email":"cust-a-1001"}],"req_id":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"}`)
		okA, servedA, _, errA := h.matchServing(context.Background(), &how, inA, db, db, nil, nil, nil, true, false, false, true, false)
		if errA != nil || !okA || servedA == nil || servedA.Name != "open-a1" {
			t.Fatalf("own A at neighbor items.1.email must serve open-a1, got ok=%v served=%v err=%v", okA, servedA, errA)
		}
		inB := makeSoleOwnWritePostReq(t, "/v1/batch",
			`{"items":[{"email":"`+liveMasked+`"},{"email":"cust-b-2002"}],"req_id":"cccccccc-cccc-4ccc-8ccc-cccccccccccc"}`)
		okB, servedB, _, errB := h.matchServing(context.Background(), &how, inB, db, db, nil, nil, nil, true, false, false, true, false)
		if errB != nil || !okB || servedB == nil || servedB.Name != "open-b1" {
			t.Fatalf("own B at neighbor items.1.email must serve open-b1, got ok=%v served=%v err=%v", okB, servedB, errB)
		}
	})

	t.Run("url_path_1_masked_path_3_neighbor_clear", func(t *testing.T) {
		mk := func(name string, seq int, maskedSeg, neighborCust, reqID string, ts time.Time) *models.Mock {
			m := makeHTTPMayServeMock(
				name, seq, nethttp.MethodPost, "http://127.0.0.1:8097/v1/"+maskedSeg+"/members/"+neighborCust, "application/json",
				`{"req_id":"`+reqID+`"}`,
				`{"served":"`+name+`"}`,
				ts, true, httpMayServeMaskMode{}, nil,
			)
			m.Spec.Metadata[piiMetadataKey] = "v1:test"
			m.Spec.Metadata[piiFieldsMetadataKey] = "email: request.path.1"
			m.Noise = append(m.Noise, "^"+regexp.QuoteMeta(maskedSeg)+"$")
			return m
		}
		recMasked := "rec-seg-0@example.com"
		liveMasked := "live-seg-0@example.com"
		prevA := mk("prev-pa1", 11, recMasked, "cust-a-1001", "11111111-1111-4111-8111-111111111111", earlierTS)
		prevB := mk("prev-pb1", 12, recMasked, "cust-b-2002", "22222222-2222-4222-8222-222222222222", earlierTS.Add(time.Millisecond))
		openA := mk("open-pa1", 13, recMasked, "cust-a-1001", "33333333-3333-4333-8333-333333333333", openTS)
		openB := mk("open-pb1", 14, recMasked, "cust-b-2002", "44444444-4444-4444-8444-444444444444", openTS.Add(time.Millisecond))

		db := &learn4RefuseTestDB{
			mayServeDoorDB: buildMayServeDoorDB(
				true, true, true, openTS, httpMayServeMaskMode{},
				[]*models.Mock{openA, openB}, []*models.Mock{prevA, prevB}, windows,
			),
		}
		h := New(zap.NewNop()).(*HTTP)

		// Stranger C at neighbor path.3 MUST be refused.
		inC := makeSoleOwnWritePostReq(t, "/v1/"+liveMasked+"/members/cust-c-9999",
			`{"req_id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"}`)
		var how servedAs
		okC, servedC, _, errC := h.matchServing(context.Background(), &how, inC, db, db, nil, nil, nil, true, false, false, true, false)
		if errC != nil {
			t.Fatalf("neighbor path.3 stranger C error: %v", errC)
		}
		if okC || servedC != nil {
			t.Fatalf("stranger customer at neighbor path.3 must be refused when only path.1 is masked, got %v", servedC)
		}

		// Own A then B at neighbor path.3 MUST serve in order.
		inA := makeSoleOwnWritePostReq(t, "/v1/"+liveMasked+"/members/cust-a-1001",
			`{"req_id":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"}`)
		okA, servedA, _, errA := h.matchServing(context.Background(), &how, inA, db, db, nil, nil, nil, true, false, false, true, false)
		if errA != nil || !okA || servedA == nil || servedA.Name != "open-pa1" {
			t.Fatalf("own A at neighbor path.3 must serve open-pa1, got ok=%v served=%v err=%v", okA, servedA, errA)
		}
		inB := makeSoleOwnWritePostReq(t, "/v1/"+liveMasked+"/members/cust-b-2002",
			`{"req_id":"cccccccc-cccc-4ccc-8ccc-cccccccccccc"}`)
		okB, servedB, _, errB := h.matchServing(context.Background(), &how, inB, db, db, nil, nil, nil, true, false, false, true, false)
		if errB != nil || !okB || servedB == nil || servedB.Name != "open-pb1" {
			t.Fatalf("own B at neighbor path.3 must serve open-pb1, got ok=%v served=%v err=%v", okB, servedB, errB)
		}
	})
}

// TestHTTP_CreateListUse_BareAndPrefixed verifies the 3-step create ->
// list -> use sequence through full HTTP/1.1 matchServing + final MayServe:
// an app-created ID (both bare UUID and prefixed ord-<UUID>) that later appears
// in a GET /orders list response must still be answered when the app uses it in
// POST /orders/ship, while a stranger ID that came ONLY from a list response is
// refused.
func TestHTTP_CreateListUse_BareAndPrefixed(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	earlierTS := t0.Add(10 * time.Second)
	openTS := t0.Add(40 * time.Second)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: t0.Add(9 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "test-2", Start: t0.Add(39 * time.Second), End: t0.Add(45 * time.Second)},
	}

	cases := []struct {
		name         string
		prevID       string
		recID        string
		liveID       string
		strangerResp string
	}{
		{
			name:         "bare_uuid",
			prevID:       "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d",
			recID:        "6ec0bd7f-11c0-43da-975e-2a8ad9ebae0b",
			liveID:       "f47ac10b-58cc-4372-a567-0e02b2c3d479",
			strangerResp: "d290f1ee-6c54-4b01-90e6-d701748f0851",
		},
		{
			name:         "prefixed_ord_uuid",
			prevID:       "ord-9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d",
			recID:        "ord-6ec0bd7f-11c0-43da-975e-2a8ad9ebae0b",
			liveID:       "ord-f47ac10b-58cc-4372-a567-0e02b2c3d479",
			strangerResp: "ord-d290f1ee-6c54-4b01-90e6-d701748f0851",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Earlier test recorded create -> list -> use with prevID.
			prevCreate := makeHTTPMayServeMock(
				"prev-create", 1, nethttp.MethodPost, "http://127.0.0.1:8097/orders", "application/json",
				`{"order_id":"`+tc.prevID+`","item":"book"}`,
				`{"ok":true,"order_id":"`+tc.prevID+`"}`,
				earlierTS, true, httpMayServeMaskMode{}, nil,
			)
			prevList := makeHTTPMayServeMock(
				"prev-list", 2, nethttp.MethodGet, "http://127.0.0.1:8097/orders", "",
				"",
				`{"orders":["`+tc.prevID+`","`+tc.strangerResp+`"]}`,
				earlierTS.Add(10*time.Millisecond), true, httpMayServeMaskMode{}, nil,
			)
			prevUse := makeHTTPMayServeMock(
				"prev-use", 3, nethttp.MethodPost, "http://127.0.0.1:8097/orders/ship", "application/json",
				`{"order_id":"`+tc.prevID+`"}`,
				`{"shipped":"`+tc.prevID+`"}`,
				earlierTS.Add(20*time.Millisecond), true, httpMayServeMaskMode{}, nil,
			)

			// Open test recorded create -> list -> use with recID.
			openCreate := makeHTTPMayServeMock(
				"open-create", 4, nethttp.MethodPost, "http://127.0.0.1:8097/orders", "application/json",
				`{"order_id":"`+tc.recID+`","item":"book"}`,
				`{"ok":true,"order_id":"`+tc.recID+`"}`,
				openTS, true, httpMayServeMaskMode{}, nil,
			)
			openList := makeHTTPMayServeMock(
				"open-list", 5, nethttp.MethodGet, "http://127.0.0.1:8097/orders", "",
				"",
				`{"orders":["`+tc.recID+`","`+tc.strangerResp+`"]}`,
				openTS.Add(10*time.Millisecond), true, httpMayServeMaskMode{}, nil,
			)
			openUse := makeHTTPMayServeMock(
				"open-use", 6, nethttp.MethodPost, "http://127.0.0.1:8097/orders/ship", "application/json",
				`{"order_id":"`+tc.recID+`"}`,
				`{"shipped":"`+tc.recID+`"}`,
				openTS.Add(20*time.Millisecond), true, httpMayServeMaskMode{}, nil,
			)

			db := &learn4RefuseTestDB{
				mayServeDoorDB: buildMayServeDoorDB(
					true, true, true, openTS, httpMayServeMaskMode{},
					[]*models.Mock{openCreate, openList, openUse},
					[]*models.Mock{prevCreate, prevList, prevUse},
					windows,
				),
			}
			h := New(zap.NewNop()).(*HTTP)
			var how servedAs

			// Step 1: create with liveID -> must answer open-create.
			inCreate := makeSoleOwnWritePostReq(t, "/orders", `{"order_id":"`+tc.liveID+`","item":"book"}`)
			ok1, s1, _, err1 := h.matchServing(context.Background(), &how, inCreate, db, db, nil, nil, nil, true, false, false, true, false)
			if err1 != nil || !ok1 || s1 == nil || s1.Name != "open-create" {
				t.Fatalf("step 1 create must serve open-create, got ok=%v served=%v err=%v", ok1, s1, err1)
			}

			// Step 2: list GET /orders -> must answer open-list.
			rList, err := nethttp.NewRequest(nethttp.MethodGet, "http://127.0.0.1:8097/orders", nil)
			if err != nil {
				t.Fatalf("new list req: %v", err)
			}
			rList.Host = "127.0.0.1:8097"
			rList.Header.Set("Host", "127.0.0.1:8097")
			inList := &req{method: nethttp.MethodGet, url: rList.URL, header: rList.Header}
			ok2, s2, _, err2 := h.matchServing(context.Background(), &how, inList, db, db, nil, nil, nil, true, false, false, true, false)
			if err2 != nil || !ok2 || s2 == nil || s2.Name != "open-list" {
				t.Fatalf("step 2 list must serve open-list, got ok=%v served=%v err=%v", ok2, s2, err2)
			}

			// Negative control: using strangerResp (which came ONLY from GET /orders response,
			// never created by the app) MUST be refused and must NOT consume open-use.
			inStranger := makeSoleOwnWritePostReq(t, "/orders/ship", `{"order_id":"`+tc.strangerResp+`"}`)
			okBad, sBad, _, errBad := h.matchServing(context.Background(), &how, inStranger, db, db, nil, nil, nil, true, false, false, true, false)
			if errBad != nil {
				t.Fatalf("stranger use error: %v", errBad)
			}
			if okBad || sBad != nil {
				t.Fatalf("response-only stranger ID %s must be refused, got %v", tc.strangerResp, sBad)
			}

			// Step 3: use liveID -> must answer open-use!
			inUse := makeSoleOwnWritePostReq(t, "/orders/ship", `{"order_id":"`+tc.liveID+`"}`)
			ok3, s3, _, err3 := h.matchServing(context.Background(), &how, inUse, db, db, nil, nil, nil, true, false, false, true, false)
			if err3 != nil || !ok3 || s3 == nil || s3.Name != "open-use" {
				t.Fatalf("step 3 use must serve open-use (create->list->use), got ok=%v served=%v err=%v", ok3, s3, err3)
			}
		})
	}
}
