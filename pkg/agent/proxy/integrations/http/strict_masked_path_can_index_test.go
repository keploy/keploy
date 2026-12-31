package http

import (
	"context"
	"errors"
	nethttp "net/http"
	"net/url"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

func TestHTTPMockCanIndexPerPlace_FailClosedOnBareAndAmbiguousFields(t *testing.T) {
	baseReq := &models.HTTPReq{
		Method: models.Method("POST"),
		URL:    "http://127.0.0.1:8097/own/find",
		Body:   `{"customer":"c-1","email":"masked@example.com","response":{"email":"masked@example.com"}}`,
	}

	cases := []struct {
		name      string
		meta      map[string]string
		noise     []string
		wantAllow bool
	}{
		{
			name:      "plain_unmasked",
			meta:      nil,
			wantAllow: true,
		},
		{
			name:      "bare_pii_stamp_only",
			meta:      map[string]string{"keployPII": "masked"},
			wantAllow: true,
		},
		{
			name:      "named_body_field_with_kind",
			meta:      map[string]string{"keployPII": "masked", "keployPIIFields": "email: body.email"},
			wantAllow: true,
		},
		{
			name:      "named_query_field",
			meta:      map[string]string{"keployPII": "masked", "keployPIIFields": "query.email"},
			wantAllow: true,
		},
		{
			name:      "response_only_without_request_noise",
			meta:      map[string]string{"keployPII": "masked", "keployPIIFields": "response.body.email"},
			wantAllow: true,
		},
		{
			name:      "prefixed_http_response_fails_closed",
			meta:      map[string]string{"keployPII": "masked", "keployPIIFields": "http.response.email"},
			wantAllow: false,
		},
		{
			name:      "prefixed_http2_response_fails_closed",
			meta:      map[string]string{"keployPII": "masked", "keployPIIFields": "http2.response.email"},
			wantAllow: false,
		},
		{
			name:      "resp_abbreviated_prefix_fails_closed",
			meta:      map[string]string{"keployPII": "masked", "keployPIIFields": "resp.body.email"},
			wantAllow: false,
		},
		{
			name:      "response_only_with_unaccounted_request_noise_fails_closed",
			meta:      map[string]string{"keployPII": "masked", "keployPIIFields": "response.body.email, response.body.phone"},
			noise:     []string{"^masked@example\\.com$"},
			wantAllow: false,
		},
		{
			name:      "bare_protocol_fails_closed",
			meta:      map[string]string{"keployPII": "masked", "keployPIIFields": "email: http"},
			wantAllow: false,
		},
		{
			name:      "bare_envelope_request_body_fails_closed",
			meta:      map[string]string{"keployPII": "masked", "keployPIIFields": "request.body"},
			wantAllow: false,
		},
		{
			name:      "bare_envelope_body_fails_closed",
			meta:      map[string]string{"keployPII": "masked", "keployPIIFields": "body"},
			wantAllow: false,
		},
		{
			name:      "bare_kind_only_fails_closed",
			meta:      map[string]string{"keployPII": "masked", "keployPIIFields": "email"},
			wantAllow: false,
		},
		{
			name:      "bare_path_fails_closed",
			meta:      map[string]string{"keployPII": "masked", "keployPIIFields": "url.path"},
			wantAllow: false,
		},
		{
			name:      "truncated_and_more_fails_closed",
			meta:      map[string]string{"keployPII": "masked", "keployPIIFields": "email: body.email, and more"},
			wantAllow: false,
		},
		{
			name:      "wildcard_fails_closed",
			meta:      map[string]string{"keployPII": "masked", "keployPIIFields": "body.*"},
			wantAllow: false,
		},
		{
			name:      "indexed_list_fails_closed",
			meta:      map[string]string{"keployPII": "masked", "keployPIIFields": "body.items[0]"},
			wantAllow: false,
		},
		{
			name:      "redaction_plus_pii_without_proof_fails_closed",
			meta:      map[string]string{"keployPII": "masked", "keployPIIFields": "email: body.email", "keployRedaction": "secrets"},
			wantAllow: false,
		},
		{
			name:      "blanked_request_fails_closed",
			meta:      map[string]string{"keployPII": "blanked", "keployPIIFields": "email: body.email"},
			wantAllow: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := &models.Mock{
				Kind:  models.HTTP,
				Name:  "mock-" + tc.name,
				Noise: tc.noise,
				Spec: models.MockSpec{
					Metadata: tc.meta,
					HTTPReq:  baseReq,
				},
			}
			_, got := httpMockCanIndexPerPlace(m)
			if got != tc.wantAllow {
				t.Fatalf("httpMockCanIndexPerPlace(%s) = %v, want %v", tc.name, got, tc.wantAllow)
			}
		})
	}
}

type failingRecordedSetStore struct {
	parityRecordedSetStore
	rangeErr error
}

func (s *failingRecordedSetStore) RangeAllRecordedSetRequestsOnly(_ integrations.MockMemDb, visit func(string, func() (*models.Mock, error)) bool) (bool, error) {
	if s.rangeErr != nil {
		return false, s.rangeErr
	}
	return s.parityRecordedSetStore.RangeAllRecordedSetRequestsOnly(s, visit)
}

func TestHTTPMaskedClearValLookup_FailClosedAndExactInt64(t *testing.T) {
	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("masked@example.com")

	ownMock := &models.Mock{
		Name: "own-write-1",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://svc-a/orders",
				Header: map[string]string{"Host": "svc-a", "Content-Type": "application/json"},
				Body:   `{"account_id":9007199254740992,"email":"masked@example.com"}`,
			},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
		},
	}
	diskMock := &models.Mock{
		Name: "disk-other-customer",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://svc-a/orders",
				Header: map[string]string{"Host": "svc-a", "Content-Type": "application/json"},
				Body:   `{"account_id":9007199254740993,"email":"masked@example.com"}`,
			},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
		},
	}

	u, _ := url.Parse("http://svc-a/orders")
	dest := destination{host: "svc-a"}
	liveIn := &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{"Host": {"svc-a"}, "Content-Type": {"application/json"}},
		body:   []byte(`{"account_id":9007199254740993,"email":"real@example.com"}`),
	}
	liveSig := httpShapeSignatureOfInput(liveIn, dest)

	t.Run("exact_64bit_int_precision_preserved", func(t *testing.T) {
		entries := extractHTTPClearValuesFromInput(liveIn)
		found993 := false
		for _, e := range entries {
			if e.Field == "body.account_id" && e.Value == "9007199254740993" {
				found993 = true
			}
		}
		if !found993 {
			t.Fatalf("expected exact int64 9007199254740993 in clear values, got %+v", entries)
		}

		db := &parityRecordedSetStore{
			fakes:     df,
			setGen:    11,
			allMocks:  []*models.Mock{ownMock, diskMock},
			mapped:    map[string]bool{"disk-other-customer": true},
			useSetIdx: true,
		}
		lk := getOrBuildHTTPMaskedClearValLookup(context.Background(), db, []*models.Mock{ownMock}, dest, liveSig, df)
		if !lk("body.account_id", "9007199254740993") {
			t.Fatalf("expected 9007199254740993 to be found in recorded set")
		}
		if picked, ok := integrations.SelectOwnMaskedShapeFallbackWithLookup(db, entries, []*models.Mock{ownMock}, lk, extractHTTPClearValuesFromMock); ok || picked != nil {
			t.Fatalf("expected foreign 64-bit id 9007199254740993 to be refused against own 9007199254740992, got (%v, %v)", picked, ok)
		}
	})

	t.Run("fail_closed_on_cap_hit", func(t *testing.T) {
		origCap := maxHTTPMaskedClearValEntries
		maxHTTPMaskedClearValEntries = 1
		defer func() { maxHTTPMaskedClearValEntries = origCap }()

		db := &parityRecordedSetStore{
			fakes:     df,
			setGen:    12,
			allMocks:  []*models.Mock{ownMock, diskMock},
			mapped:    map[string]bool{"disk-other-customer": true},
			useSetIdx: true,
		}
		// pool contains ONLY ownMock; diskMock is off-heap. Hitting cap must
		// fail closed rather than falling open onto incomplete poolSet.
		lk := getOrBuildHTTPMaskedClearValLookup(context.Background(), db, []*models.Mock{ownMock}, dest, liveSig, df)
		if !lk("body.account_id", "9007199254740993") {
			t.Fatalf("expected cap-hit lookup to fail closed (return true)")
		}
		// Second caller hitting cached failedKey must also fail closed.
		lk2 := getOrBuildHTTPMaskedClearValLookup(context.Background(), db, []*models.Mock{ownMock}, dest, liveSig, df)
		if !lk2("body.account_id", "9007199254740993") {
			t.Fatalf("expected cached failedKey lookup to fail closed (return true)")
		}
	})

	t.Run("fail_closed_on_range_error", func(t *testing.T) {
		db := &failingRecordedSetStore{
			parityRecordedSetStore: parityRecordedSetStore{
				fakes:     df,
				setGen:    13,
				allMocks:  []*models.Mock{ownMock, diskMock},
				mapped:    map[string]bool{"disk-other-customer": true},
				useSetIdx: true,
			},
			rangeErr: errors.New("disk read failure"),
		}
		lk := getOrBuildHTTPMaskedClearValLookup(context.Background(), db, []*models.Mock{ownMock}, dest, liveSig, df)
		if !lk("body.account_id", "9007199254740993") {
			t.Fatalf("expected range error lookup to fail closed (return true)")
		}
	})

	t.Run("fail_closed_on_canceled_context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		db := &parityRecordedSetStore{
			fakes:     df,
			setGen:    14,
			allMocks:  []*models.Mock{ownMock, diskMock},
			mapped:    map[string]bool{"disk-other-customer": true},
			useSetIdx: true,
		}
		lk := getOrBuildHTTPMaskedClearValLookup(ctx, db, []*models.Mock{ownMock}, dest, liveSig, df)
		if !lk("body.account_id", "9007199254740993") {
			t.Fatalf("expected canceled ctx lookup to fail closed (return true)")
		}
	})
}

func TestHTTPBucketRPMPlaceName_HeaderSlotMarkedUnsafe(t *testing.T) {
	if got := httpBucketRPMPlaceName("hdr.x-tenant-email"); got != "header.x-tenant-email" {
		t.Fatalf("httpBucketRPMPlaceName(hdr.x-tenant-email) = %q, want header.x-tenant-email", got)
	}
	if got := httpBucketRPMPlaceName("body.email"); got != "body.email" {
		t.Fatalf("httpBucketRPMPlaceName(body.email) = %q, want body.email", got)
	}

	m := &models.Mock{
		Name: "mock-masked-header",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"keployPII":       "masked",
				"keployPIIFields": "email: header.x-tenant-id",
			},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://svc-a/profile?customer_id=cust-1",
				Header: map[string]string{
					"Host":        "svc-a",
					"X-Tenant-Id": "masked@example.com",
				},
			},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
		},
	}
	spec := httpBucketLiveSpec{
		slotKeys: []httpBucketSlotKey{
			{origin: httpBucketFromQuery, rawKey: "customer_id", name: "query.customer_id"},
			{origin: httpBucketFromHeader, rawKey: "x-tenant-id", name: "hdr.x-tenant-id"},
		},
	}
	ex := extractHTTPShapeBucketRecord(m, spec, nil)
	if ex.Undecided {
		t.Fatalf("expected named header PII recording to remain indexable, got Undecided=true")
	}
	if len(ex.Slots) != 2 {
		t.Fatalf("expected 2 slots, got %d", len(ex.Slots))
	}
	if ex.Slots[0].Class == integrations.ShapeBucketSlotUnsafe {
		t.Fatalf("expected clear query.customer_id slot to stay clear, got Unsafe")
	}
	if ex.Slots[1].Class != integrations.ShapeBucketSlotUnsafe {
		t.Fatalf("expected masked hdr.x-tenant-id slot to be marked Unsafe via header.x-tenant-id, got class=%v", ex.Slots[1].Class)
	}
}
