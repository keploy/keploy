package http

import (
	"context"
	"fmt"
	"math/rand"
	nethttp "net/http"
	"net/url"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

type parityRecordedSetStore struct {
	integrations.MockMemDb
	fakes      *mocknoise.DeliveredFakes
	setGen     uint64
	allMocks   []*models.Mock
	mapped     map[string]bool
	keepStore  map[any]any
	useSetIdx  bool
	rangeCalls int
}

func (s *parityRecordedSetStore) DeliveredPIIMaskedFakes() *mocknoise.DeliveredFakes { return s.fakes }
func (s *parityRecordedSetStore) IsOutsideTest() bool                                { return false }
func (s *parityRecordedSetStore) MappedToOtherTest(name string) bool                 { return s.mapped[name] }
func (s *parityRecordedSetStore) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	return s.allMocks, nil
}
func (s *parityRecordedSetStore) GetStartupMocks() ([]*models.Mock, error)       { return nil, nil }
func (s *parityRecordedSetStore) GetSessionScopedMocks() ([]*models.Mock, error) { return nil, nil }
func (s *parityRecordedSetStore) RecordedSetGen() uint64 {
	if !s.useSetIdx {
		return 0
	}
	return s.setGen
}
func (s *parityRecordedSetStore) Keep(slot any, init func() any) (any, bool) {
	if !s.useSetIdx {
		return nil, false
	}
	if s.keepStore == nil {
		s.keepStore = make(map[any]any)
	}
	if v, ok := s.keepStore[slot]; ok {
		return v, true
	}
	v := init()
	s.keepStore[slot] = v
	return v, true
}
func (s *parityRecordedSetStore) WhenRestaged(_ any, _ func()) {}
func (s *parityRecordedSetStore) RangeAllRecordedSetRequestsOnly(_ integrations.MockMemDb, visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
	if !s.useSetIdx {
		return false, nil
	}
	s.rangeCalls++
	for _, m := range s.allMocks {
		mockCopy := m
		if !visit(mockCopy.Name, func() (*models.Mock, error) { return mockCopy, nil }) {
			break
		}
	}
	return true, nil
}

// TestHTTPMaskedClearValLookup_HashIndexVsPoolParity verifies that the
// singleflight-shared 16-byte hash index path (RecordedSetGen wired) and the
// in-memory pool-fallback path produce identical fallback selections across
// 200 seeded random calls covering exact, foreign, missing-field, array, and
// app-minted UUID shapes.
func TestHTTPMaskedClearValLookup_HashIndexVsPoolParity(t *testing.T) {
	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("Fake.Parity@Example.com")

	mkMock := func(name, method, rawURL, body string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method(method),
					URL:    rawURL,
					Header: map[string]string{"Host": "api.local", "Content-Type": "application/json"},
					Body:   body,
				},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"mock":"` + name + `"}`},
			},
		}
	}

	ownMocks := []*models.Mock{
		mkMock("own-post-1", "POST", "http://api.local/v1/notify", `{"customer_id":"cust-own-1","order_id":"11111111-1111-4111-8111-111111111111","phone_last4":"1234","capture_mode":"ebpf","items":["a-1"]}`),
		mkMock("own-post-2", "POST", "http://api.local/v1/notify", `{"customer_id":"cust-own-2","order_id":"22222222-2222-4222-8222-222222222222","phone_last4":"5678","capture_mode":"ebpf","items":["a-2"]}`),
		mkMock("own-get-1", "GET", "http://api.local/v1/orders?customer_id=cust-own-1&tag=alpha", ""),
	}
	otherMocks := []*models.Mock{
		mkMock("other-post-1", "POST", "http://api.local/v1/notify", `{"customer_id":"cust-other-9","order_id":"99999999-9999-4999-8999-999999999999","phone_last4":"9999","capture_mode":"ebpf","items":["z-9"]}`),
		mkMock("other-get-1", "GET", "http://api.local/v1/orders?customer_id=cust-other-9&tag=alpha", ""),
	}
	allMocks := append(append([]*models.Mock(nil), ownMocks...), otherMocks...)
	mapped := map[string]bool{"other-post-1": true, "other-get-1": true}

	dbIdx := &parityRecordedSetStore{fakes: df, setGen: 7, allMocks: allMocks, mapped: mapped, useSetIdx: true}
	dbPool := &parityRecordedSetStore{fakes: df, setGen: 0, allMocks: allMocks, mapped: mapped, useSetIdx: false}

	rng := rand.New(rand.NewSource(20261229))
	cids := []string{"cust-own-1", "cust-own-2", "cust-other-9", "cust-brand-new", "Fake.Parity@Example.com"}
	items := []string{"a-1", "a-2", "z-9", "new-item"}
	last4s := []string{"1234", "8841", "0000"}
	liveDest := destination{host: "api.local"}

	for step := 0; step < 200; step++ {
		var input *req
		var ownPool []*models.Mock
		if rng.Intn(3) == 0 {
			cid := cids[rng.Intn(len(cids))]
			u, _ := url.Parse(fmt.Sprintf("http://api.local/v1/orders?customer_id=%s&tag=alpha", url.QueryEscape(cid)))
			input = &req{
				method: nethttp.MethodGet,
				url:    u,
				header: nethttp.Header{"Host": {"api.local"}},
			}
			ownPool = []*models.Mock{ownMocks[2]}
		} else {
			cid := cids[rng.Intn(len(cids))]
			it := items[rng.Intn(len(items))]
			l4 := last4s[rng.Intn(len(last4s))]
			u, _ := url.Parse("http://api.local/v1/notify")
			var body string
			if rng.Intn(2) == 0 {
				// Omit capture_mode (cleared by app after masked answer).
				body = fmt.Sprintf(`{"customer_id":%q,"order_id":"aaaaaaaa-bbbb-4ccc-8ddd-%012d","phone_last4":%q,"items":[%q]}`, cid, step, l4, it)
			} else {
				body = fmt.Sprintf(`{"customer_id":%q,"order_id":"aaaaaaaa-bbbb-4ccc-8ddd-%012d","phone_last4":%q,"capture_mode":"ebpf","items":[%q]}`, cid, step, l4, it)
			}
			input = &req{
				method: nethttp.MethodPost,
				url:    u,
				header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}},
				body:   []byte(body),
			}
			ownPool = []*models.Mock{ownMocks[0], ownMocks[1]}
		}

		sig := httpShapeSignatureOfInput(input, liveDest)
		var matchedOwn []*models.Mock
		for _, m := range ownPool {
			if httpMockMatchesShape(dbIdx, m, liveDest, sig, df) {
				matchedOwn = append(matchedOwn, m)
			}
		}
		liveIDs := extractHTTPClearValuesFromInput(input)

		lkIdx := getOrBuildHTTPMaskedClearValLookup(context.Background(), dbIdx, allMocks, liveDest, sig, df)
		lkPool := getOrBuildHTTPMaskedClearValLookup(context.Background(), dbPool, allMocks, liveDest, sig, df)

		gotIdx, okIdx := integrations.SelectOwnMaskedShapeFallbackWithLookup(dbIdx, liveIDs, matchedOwn, lkIdx, extractHTTPClearValuesFromMock)
		gotPool, okPool := integrations.SelectOwnMaskedShapeFallbackWithLookup(dbPool, liveIDs, matchedOwn, lkPool, extractHTTPClearValuesFromMock)

		nameIdx, namePool := "", ""
		if gotIdx != nil {
			nameIdx = gotIdx.Name
		}
		if gotPool != nil {
			namePool = gotPool.Name
		}
		if okIdx != okPool || nameIdx != namePool {
			t.Fatalf("step %d parity mismatch: hashIdx=(%v,%q) pool=(%v,%q) req=%s %s body=%s",
				step, okIdx, nameIdx, okPool, namePool, input.method, input.url.String(), string(input.body))
		}
	}
	if dbIdx.rangeCalls < 1 || dbIdx.rangeCalls > 2 {
		t.Fatalf("expected hash-index and whole-shape singleflight builds to scan recorded set at most once each across 200 calls (<= 2), got %d", dbIdx.rangeCalls)
	}
	if dbPool.rangeCalls != 0 {
		t.Fatalf("expected pool-fallback path to perform 0 recorded-set scans, got %d", dbPool.rangeCalls)
	}

	// Cross-host and cross-X-Amz-Target isolation parity: a recorded clear-text
	// ID on svc-b (or X-Amz-Target: GetItem) must NOT collide in setHashes with
	// POST svc-a (X-Amz-Target: PutItem) so hash-index and pool paths agree.
	mkRPCHeaderMock := func(name, host, target, body string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://" + host + "/rpc",
					Header: map[string]string{
						"Host":         host,
						"Content-Type": "application/json",
						"X-Amz-Target": target,
					},
					Body: body,
				},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"mock":"` + name + `"}`},
			},
		}
	}
	ownRPC := mkRPCHeaderMock("own-rpc-put", "svc-a", "PutItem", `{"customer_id":"cust-own-a","phone_last4":"1234"}`)
	otherHostRPC := mkRPCHeaderMock("other-host-rpc", "svc-b", "PutItem", `{"customer_id":"cust-cross-host","phone_last4":"5555"}`)
	otherTargetRPC := mkRPCHeaderMock("other-target-rpc", "svc-a", "GetItem", `{"customer_id":"cust-cross-target","phone_last4":"6666"}`)
	rpcAll := []*models.Mock{ownRPC, otherHostRPC, otherTargetRPC}
	rpcMapped := map[string]bool{"other-host-rpc": true, "other-target-rpc": true}
	rpcIdxDB := &parityRecordedSetStore{fakes: df, setGen: 9, allMocks: rpcAll, mapped: rpcMapped, useSetIdx: true}
	rpcPoolDB := &parityRecordedSetStore{fakes: df, setGen: 9, allMocks: rpcAll, mapped: rpcMapped, useSetIdx: false}
	for _, tc := range []struct {
		name string
		cid  string
	}{
		{"cross_host_value_does_not_collide", "cust-cross-host"},
		{"cross_amz_target_value_does_not_collide", "cust-cross-target"},
	} {
		uRPC, _ := url.Parse("http://svc-a/rpc")
		inRPC := &req{
			method: nethttp.MethodPost,
			url:    uRPC,
			header: nethttp.Header{
				"Host":         {"svc-a"},
				"Content-Type": {"application/json"},
				"X-Amz-Target": {"PutItem"},
			},
			body: []byte(fmt.Sprintf(`{"customer_id":%q,"phone_last4":"8841"}`, tc.cid)),
		}
		destA := destination{host: "svc-a"}
		sigRPC := httpShapeSignatureOfInput(inRPC, destA)
		liveRPC := extractHTTPClearValuesFromInput(inRPC)
		lkI := getOrBuildHTTPMaskedClearValLookup(context.Background(), rpcIdxDB, rpcAll, destA, sigRPC, df)
		lkP := getOrBuildHTTPMaskedClearValLookup(context.Background(), rpcPoolDB, rpcAll, destA, sigRPC, df)
		gI, okI := integrations.SelectOwnMaskedShapeFallbackWithLookup(rpcIdxDB, liveRPC, []*models.Mock{ownRPC}, lkI, extractHTTPClearValuesFromMock)
		gP, okP := integrations.SelectOwnMaskedShapeFallbackWithLookup(rpcPoolDB, liveRPC, []*models.Mock{ownRPC}, lkP, extractHTTPClearValuesFromMock)
		if !okI || !okP || gI != ownRPC || gP != ownRPC {
			t.Fatalf("%s: expected both hashIdx and pool to serve own-rpc-put without cross-shape collision, got idx=(%v,%v) pool=(%v,%v)",
				tc.name, gI, okI, gP, okP)
		}
	}
}

func TestHTTPMockMatchesShape_NoStaticRouteWordDiff(t *testing.T) {
	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("live.alice@example.com")
	db := &parityRecordedSetStore{fakes: df}

	mk := func(method, rawURL string, noise []string, meta map[string]string) *models.Mock {
		u, err := url.Parse(rawURL)
		if err != nil {
			t.Fatalf("url.Parse(%q): %v", rawURL, err)
		}
		return &models.Mock{
			Name:  "rec-" + method + "-" + u.Path,
			Kind:  models.HTTP,
			Noise: noise,
			Spec: models.MockSpec{
				Metadata: meta,
				HTTPReq: &models.HTTPReq{
					Method: models.Method(method),
					URL:    rawURL,
					Header: map[string]string{"Host": u.Host},
				},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
			},
		}
	}

	cases := []struct {
		name      string
		recMethod string
		recURL    string
		recNoise  []string
		recMeta   map[string]string
		liveMeth  string
		liveURL   string
		want      bool
	}{
		{
			name:      "static_v1_health_vs_profile_refused",
			recMethod: "GET",
			recURL:    "http://auth.local/v1/health",
			liveMeth:  "GET",
			liveURL:   "http://auth.local/v1/profile",
			want:      false,
		},
		{
			name:      "static_v1_cfg_h_vs_other_h_header_pii_refused",
			recMethod: "GET",
			recURL:    "http://pii.local/v1/cfg-h",
			recMeta:   map[string]string{"keployPII": "v1:1", "keployPIIFields": "email: request.header.X"},
			liveMeth:  "GET",
			liveURL:   "http://pii.local/v1/other-h",
			want:      false,
		},
		{
			name:      "static_trailing_orders_vs_invoices_refused",
			recMethod: "GET",
			recURL:    "http://api.local/users/11111111-1111-4111-8111-111111111111/orders",
			liveMeth:  "GET",
			liveURL:   "http://api.local/users/22222222-2222-4222-8222-222222222222/invoices",
			want:      false,
		},
		{
			name:      "static_first_segment_diff_refused",
			recMethod: "GET",
			recURL:    "http://api.local/v1/orders",
			liveMeth:  "GET",
			liveURL:   "http://api.local/v2/orders",
			want:      false,
		},
		{
			name:      "segment_count_diff_refused",
			recMethod: "GET",
			recURL:    "http://api.local/v1/users/11111111-1111-4111-8111-111111111111",
			liveMeth:  "GET",
			liveURL:   "http://api.local/v1/users/11111111-1111-4111-8111-111111111111/orders",
			want:      false,
		},
		{
			name:      "different_host_refused",
			recMethod: "GET",
			recURL:    "http://svc-a.local/v1/orders",
			liveMeth:  "GET",
			liveURL:   "http://svc-b.local/v1/orders",
			want:      false,
		},
		{
			name:      "different_method_refused",
			recMethod: "GET",
			recURL:    "http://api.local/v1/orders",
			liveMeth:  "POST",
			liveURL:   "http://api.local/v1/orders",
			want:      false,
		},
		{
			name:      "id_segment_with_recorded_masked_value_allowed",
			recMethod: "GET",
			recURL:    "http://api.local/users/masked.alice@example.com/orders",
			recNoise:  []string{`^masked\.alice@example\.com$`},
			recMeta:   map[string]string{"keployPII": "v1:1", "keployPIIFields": "email: request.url"},
			liveMeth:  "GET",
			liveURL:   "http://api.local/users/live.bob@example.com/orders",
			want:      true,
		},
		{
			name:      "id_segment_with_delivered_live_fake_allowed",
			recMethod: "GET",
			recURL:    "http://api.local/users/rec.user@example.com/orders",
			liveMeth:  "GET",
			liveURL:   "http://api.local/users/live.alice@example.com/orders",
			want:      true,
		},
		{
			name:      "id_segment_with_app_minted_uuid_allowed",
			recMethod: "GET",
			recURL:    "http://api.local/users/f47ac10b-58cc-4372-a567-0e02b2c3d479/orders",
			liveMeth:  "GET",
			liveURL:   "http://api.local/users/9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d/orders",
			want:      true,
		},
		{
			name:      "id_segment_with_numeric_entity_id_allowed",
			recMethod: "GET",
			recURL:    "http://api.local/users/1001/profile",
			liveMeth:  "GET",
			liveURL:   "http://api.local/users/2002/profile",
			want:      true,
		},
		{
			name:      "date_segment_iso_allowed",
			recMethod: "GET",
			recURL:    "http://api.local/reports/2026-12-24/summary",
			liveMeth:  "GET",
			liveURL:   "http://api.local/reports/2026-12-25/summary",
			want:      true,
		},
		{
			name:      "date_folder_run_allowed",
			recMethod: "GET",
			recURL:    "http://api.local/bucket/2026/12/24/report.json",
			liveMeth:  "GET",
			liveURL:   "http://api.local/bucket/2026/12/25/report.json",
			want:      true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := mk(tc.recMethod, tc.recURL, tc.recNoise, tc.recMeta)
			liveU, err := url.Parse(tc.liveURL)
			if err != nil {
				t.Fatalf("url.Parse(%q): %v", tc.liveURL, err)
			}
			in := &req{
				method: tc.liveMeth,
				url:    liveU,
				header: nethttp.Header{"Host": {liveU.Host}},
			}
			dest := destination{host: liveU.Host}
			sig := httpShapeSignatureOfInput(in, dest)
			got := httpMockMatchesShape(db, rec, dest, sig, df)
			if got != tc.want {
				t.Fatalf("%s: httpMockMatchesShape(%s %s vs %s %s) = %v, want %v",
					tc.name, tc.recMethod, tc.recURL, tc.liveMeth, tc.liveURL, got, tc.want)
			}
		})
	}

	t.Run("json_array_never_matches_json_object", func(t *testing.T) {
		recObj := mk("POST", "http://api.local/v1/items", nil, nil)
		recObj.Spec.HTTPReq.Body = `{"id":"u1"}`
		liveU, _ := url.Parse("http://api.local/v1/items")
		inArr := &req{
			method: "POST",
			url:    liveU,
			header: nethttp.Header{"Host": {"api.local"}},
			body:   []byte(`[{"id":"u1"}]`),
		}
		dest := destination{host: "api.local"}
		if httpMockMatchesShape(db, recObj, dest, httpShapeSignatureOfInput(inArr, dest), df) {
			t.Fatal("JSON array live body must not match recorded JSON object body")
		}
		recArr := mk("POST", "http://api.local/v1/items", nil, nil)
		recArr.Spec.HTTPReq.Body = `[{"id":"u1"}]`
		if !httpMockMatchesShape(db, recArr, dest, httpShapeSignatureOfInput(inArr, dest), df) {
			t.Fatal("JSON array live body must match recorded JSON array body")
		}
		inObj := &req{
			method: "POST",
			url:    liveU,
			header: nethttp.Header{"Host": {"api.local"}},
			body:   []byte(`{"id":"u1"}`),
		}
		if httpMockMatchesShape(db, recArr, dest, httpShapeSignatureOfInput(inObj, dest), df) {
			t.Fatal("JSON object live body must not match recorded JSON array body")
		}
	})

	t.Run("json_array_cap_fails_closed_above_limit", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteByte('[')
		for i := 0; i < 70; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, `{"id":"cust-%03d"}`, i)
		}
		sb.WriteByte(']')
		vals, ok := addJSONClearValuesChecked(nil, []byte(sb.String()))
		if !ok {
			t.Fatal("70-item JSON array should scan completely within limit")
		}
		found69 := false
		for _, v := range vals {
			if v.Value == "cust-069" {
				found69 = true
				break
			}
		}
		if !found69 {
			t.Fatal("70-item JSON array missed element 69 clear ID")
		}

		sb.Reset()
		sb.WriteByte('[')
		for i := 0; i < maxHTTPMaskedJSONArrayItems+1; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, `{"id":"cust-%04d"}`, i)
		}
		sb.WriteByte(']')
		if _, ok := addJSONClearValuesChecked(nil, []byte(sb.String())); ok {
			t.Fatalf("JSON array exceeding %d items must fail closed", maxHTTPMaskedJSONArrayItems)
		}
	})
}

func TestHTTPMaskedOwnFallback_OversizedRecordingLeavesOnlyItself(t *testing.T) {
	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("Fake.Oversized@Example.com")

	var bigSB strings.Builder
	bigSB.WriteByte('[')
	for i := 0; i < maxHTTPMaskedJSONArrayItems+1; i++ {
		if i > 0 {
			bigSB.WriteByte(',')
		}
		fmt.Fprintf(&bigSB, `{"id":"big-%04d","email":"Fake.Oversized@Example.com"}`, i)
	}
	bigSB.WriteByte(']')
	bigBody := bigSB.String()
	smallRecBody := `[{"id":"small-1","email":"Fake.Oversized@Example.com"}]`
	smallLiveBody := `[{"id":"small-1","email":"real-user@example.com"}]`
	foreignLiveBody := `[{"id":"big-0000","email":"real-user@example.com"}]`

	mkMock := func(name, body string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://api.local/v1/items",
					Header: map[string]string{"Host": "api.local", "Content-Type": "application/json"},
					Body:   body,
				},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"mock":"` + name + `"}`},
			},
		}
	}

	u, err := url.Parse("http://api.local/v1/items")
	if err != nil {
		t.Fatal(err)
	}
	dest := destination{host: "api.local"}
	liveSmall := &req{
		method: "POST",
		url:    u,
		header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}},
		body:   []byte(smallLiveBody),
	}
	liveBig := &req{
		method: "POST",
		url:    u,
		header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}},
		body:   []byte(bigBody),
	}
	liveForeign := &req{
		method: "POST",
		url:    u,
		header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}},
		body:   []byte(foreignLiveBody),
	}

	for _, useSetIdx := range []bool{true, false} {
		mode := "pool"
		if useSetIdx {
			mode = "set_index"
		}
		t.Run(mode, func(t *testing.T) {
			recBig := mkMock("rec-big", bigBody)
			recSmall := mkMock("rec-small", smallRecBody)
			all := []*models.Mock{recBig, recSmall}
			st := &parityRecordedSetStore{
				fakes:     df,
				setGen:    1,
				allMocks:  all,
				mapped:    map[string]bool{},
				useSetIdx: useSetIdx,
			}
			liveShape := httpShapeSignatureOfInput(liveSmall, dest)
			lookup := getOrBuildHTTPMaskedClearValLookup(context.Background(), st, all, dest, liveShape, df)

			// Filter ownUnused using the same per-recording check as strictMaskedOwnFallbackServe.
			var ownUnused []*models.Mock
			for _, m := range all {
				if !httpMockMatchesShape(st, m, dest, liveShape, df) {
					continue
				}
				if _, okVals := extractHTTPClearValuesFromMockChecked(m); !okVals {
					continue
				}
				ownUnused = append(ownUnused, m)
			}
			if len(ownUnused) != 1 || ownUnused[0].Name != "rec-small" {
				t.Fatalf("expected only normal neighbor rec-small in ownUnused (oversized rec-big excluded), got %d", len(ownUnused))
			}

			// Normal neighbor still matches cleanly.
			smallIDs, okSmall := extractHTTPClearValuesFromInputChecked(liveSmall)
			if !okSmall {
				t.Fatal("small live call must be within limit")
			}
			picked, okPick := integrations.SelectOwnMaskedShapeFallbackWithLookup(
				st, smallIDs, ownUnused, lookup, extractHTTPClearValuesFromMock,
			)
			if !okPick || picked == nil || picked.Name != "rec-small" {
				t.Fatalf("normal neighbor must still match when one oversized recording shares the shape: got ok=%v picked=%v", okPick, picked)
			}

			// Oversized live call refuses the fallback.
			if _, okBig := extractHTTPClearValuesFromInputChecked(liveBig); okBig {
				t.Fatal("oversized live call must refuse fallback")
			}

			// Clear ID from oversized recording's indexed prefix still cannot steal rec-small.
			foreignIDs, okForeign := extractHTTPClearValuesFromInputChecked(liveForeign)
			if !okForeign {
				t.Fatal("foreign live call must be within limit")
			}
			if p2, ok2 := integrations.SelectOwnMaskedShapeFallbackWithLookup(
				st, foreignIDs, ownUnused, lookup, extractHTTPClearValuesFromMock,
			); ok2 && p2 != nil {
				t.Fatalf("foreign clear ID from oversized recording must not steal rec-small, got %s", p2.Name)
			}
		})
	}
}
