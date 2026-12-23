package integrations

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

type stubDynamicValDB struct {
	MockMemDb
	rev        uint64
	filtered   []*models.Mock
	unfiltered []*models.Mock
	kept       map[any]any
	onRestage  map[any]func()
	knownProv  func(string) bool
	recProv    func(string) bool
}

func (s *stubDynamicValDB) Revision() uint64                            { return s.rev }
func (s *stubDynamicValDB) GetFilteredMocks() ([]*models.Mock, error)   { return s.filtered, nil }
func (s *stubDynamicValDB) GetUnFilteredMocks() ([]*models.Mock, error) { return s.unfiltered, nil }
func (s *stubDynamicValDB) Keep(slot any, mk func() any) (any, bool) {
	if s.kept == nil {
		s.kept = make(map[any]any)
	}
	if v, ok := s.kept[slot]; ok {
		return v, true
	}
	v := mk()
	s.kept[slot] = v
	return v, true
}
func (s *stubDynamicValDB) WhenRestaged(slot any, release func()) {
	if s.onRestage == nil {
		s.onRestage = make(map[any]func())
	}
	s.onRestage[slot] = release
}
func (s *stubDynamicValDB) triggerRestage() {
	s.rev++
	for _, fn := range s.onRestage {
		fn()
	}
}

type stubDynamicValKnownDB struct {
	*stubDynamicValDB
}

func (s *stubDynamicValKnownDB) DynamicValKnownValue(v string) bool {
	return s.knownProv != nil && s.knownProv(v)
}

func (s *stubDynamicValKnownDB) DynamicValRecordedValue(v string) bool {
	return s.recProv != nil && s.recProv(v)
}

func TestDynamicValOptions_OnePlaceKnownValueAndObservedChanging(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	uuidA := "550e8400-e29b-41d4-a716-446655440000"
	uuidB := "661f9511-f3ac-42e5-b827-557766551111"
	uuidFresh := "772a0622-04bd-43f6-a938-668877662222"

	db := &stubDynamicValDB{
		rev: 1,
		filtered: []*models.Mock{
			{
				Name: "mock-1",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{
						Method: "POST",
						URL:    "/api/customers/" + uuidA,
						Body:   `{"customer_id":"` + uuidA + `","opaque_blob":"K9mP2xR7vN4qT8wB1cF5hJ3z"}`,
					},
				},
			},
			{
				Name: "mock-2",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{
						Method: "POST",
						URL:    "/api/customers/" + uuidA,
						Body:   `{"customer_id":"` + uuidB + `","opaque_blob":"L8nQ3yS6wM5rU9xC2dG6jK4a"}`,
					},
				},
			},
		},
	}

	opts := DynamicValOptions(db, recAt)

	// Rule 1: Customer B's UUID from mock-2 MUST NOT match Customer A's UUID!
	if _, ok := dynamicval.MatchValue(uuidA, uuidB, opts); ok {
		t.Fatal("expected known UUID from another recorded mock in db to be refused")
	}
	// Rule 1 inside prefixed ID: "cust_<uuidB>" MUST also be refused!
	if _, ok := dynamicval.MatchValue("cust_"+uuidA, "cust_"+uuidB, opts); ok {
		t.Fatal("expected known inner UUID inside prefixed ID to be refused")
	}
	// Genuine fresh per-run UUID (only in mock-1 once? Wait: uuidA appeared in
	// BOTH mock-1 and mock-2 URLs, so uuidA is shared -> refused! Test with a
	// unique per-run request_id present only in mock-1.)
	reqID1 := "883b1733-15ce-44a7-b049-779988773333"
	db.filtered[0].Spec.HTTPReq.Header = map[string]string{"X-Request-Id": reqID1}
	db.triggerRestage()

	opts2 := DynamicValOptions(db, recAt)
	if kind, ok := dynamicval.MatchValue(reqID1, uuidFresh, opts2); !ok || kind != dynamicval.KindUUID {
		t.Fatalf("expected unique per-run UUID -> fresh UUID to pass, got (%q, %v)", kind, ok)
	}

	// Rule 3: two recordings of POST /api/customers/... already showed
	// "opaque_blob" taking different values -> passes for BOTH "opaque_blob"
	// and "body.opaque_blob", while unobserved "static_code" is refused.
	oChanging := opts2
	oChanging.FieldName = "opaque_blob"
	if kind, ok := dynamicval.MatchValue("K9mP2xR7vN4qT8wB1cF5hJ3z", "M7pR4zT5xN6sV0yD3eH7kL5b", oChanging); !ok || kind != dynamicval.KindOpaqueToken {
		t.Fatalf("expected observed-changing field opaque_blob to pass, got (%q, %v)", kind, ok)
	}
	oBodyPrefix := opts2
	oBodyPrefix.FieldName = "body.opaque_blob"
	if kind, ok := dynamicval.MatchValue("K9mP2xR7vN4qT8wB1cF5hJ3z", "M7pR4zT5xN6sV0yD3eH7kL5b", oBodyPrefix); !ok || kind != dynamicval.KindOpaqueToken {
		t.Fatalf("expected observed-changing field body.opaque_blob to pass, got (%q, %v)", kind, ok)
	}
	oStatic := opts2
	oStatic.FieldName = "static_code"
	if _, ok := dynamicval.MatchValue("K9mP2xR7vN4qT8wB1cF5hJ3z", "M7pR4zT5xN6sV0yD3eH7kL5b", oStatic); ok {
		t.Fatal("expected unobserved free-text field static_code to be refused")
	}
}

func TestDynamicValOptions_DoesNotPoisonSharedCredentialsOrSameDayTimestamps(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC)
	respUUID := "994c2844-26df-45b8-a150-88aa99884444"
	otherUUID := "550e8400-e29b-41d4-a716-446655440000"

	db := &stubDynamicValDB{
		rev: 1,
		filtered: []*models.Mock{
			{
				Name: "m1",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{
						Method: "GET",
						URL:    "/api/a",
						Header: map[string]string{"Authorization": "Bearer shared-session-tok-1"},
						Body:   `{"ts":"2026-12-23 10:00:00","meta":{"value":"v1"}}`,
					},
					HTTPResp: &models.HTTPResp{
						Body: `{"customer_id":"` + respUUID + `"}`,
					},
				},
			},
			{
				Name: "m2",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{
						Method: "GET",
						URL:    "/api/a",
						Header: map[string]string{"Authorization": "Bearer shared-session-tok-1"},
						Body:   `{"ts":"2026-12-23 10:05:00","meta":{"value":"v2"}}`,
					},
				},
			},
		},
	}

	opts := DynamicValOptions(db, recAt)
	opts.Now = now

	// Shared recorded Authorization Bearer across 2 mocks must NOT block rotation!
	if k, ok := dynamicval.MatchHeader("Authorization", "Bearer shared-session-tok-1", "Bearer fresh-session-tok-2", opts); !ok || k != dynamicval.KindCredentialHeader {
		t.Fatalf("expected shared recorded Bearer token to rotate cleanly, got (%q, %v)", k, ok)
	}
	// Two SQL space-separated datetimes on the same day must NOT poison plain "today" date matching!
	if !dynamicval.MatchTimestamp("2026-12-23", "2026-12-24", opts) {
		t.Fatal("expected plain today date match not to be poisoned by SQL datetime prefix")
	}
	// Entity UUID returned in an earlier mock's HTTPResp MUST be refused as known!
	if _, ok := dynamicval.MatchValue(otherUUID, respUUID, opts); ok {
		t.Fatal("expected UUID from recorded mock response body to be refused")
	}
	// Nested "meta.value" variation must NOT leak to unrelated top-level "value"!
	oTopValue := opts
	oTopValue.FieldName = "value"
	if _, ok := dynamicval.MatchValue("K9mP2xR7vN4qT8wB1cF5hJ3z", "M7pR4zT5xN6sV0yD3eH7kL5b", oTopValue); ok {
		t.Fatal("nested meta.value variation must not leak to top-level value")
	}
}

func TestDynamicValOptions_SameNamedMocksBothIndexed(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	uuidA := "550e8400-e29b-41d4-a716-446655440000"
	uuidB := "661f9511-f3ac-42e5-b827-557766551111"

	// Two distinct mocks sharing the same constant Mock.Name (like PostgresV3Query)
	// must BOTH be indexed so uuidB from the second mock is refused.
	db := &stubDynamicValDB{
		rev: 1,
		filtered: []*models.Mock{
			{
				Name: "PostgresV3Query",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{Method: "POST", URL: "/q", Body: `{"id":"` + uuidA + `"}`},
				},
			},
			{
				Name: "PostgresV3Query",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{Method: "POST", URL: "/q", Body: `{"id":"` + uuidB + `"}`},
				},
			},
		},
	}

	opts := DynamicValOptions(db, recAt)
	if _, ok := dynamicval.MatchValue(uuidA, uuidB, opts); ok {
		t.Fatal("expected second same-named mock's UUID to be indexed and refused")
	}
}

func TestDynamicValOptions_WrappedIDsSigV4AndSameSecondTimestampsPass(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC)
	uuid1 := "550e8400-e29b-41d4-a716-446655440000"
	uuidFresh := "772a0622-04bd-43f6-a938-668877662222"

	db := &stubDynamicValDB{
		rev: 1,
		filtered: []*models.Mock{
			{
				Name: "m1",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{
						Method:    "POST",
						URL:       "/orders/" + uuid1 + "?date=2026-12-23",
						URLParams: map[string]string{"date": "2026-12-23", "ts": "1798020000"},
						Header:    map[string]string{"X-Region": "us-east-1", "If-Modified-Since": "Wed, 23 Dec 2026 10:00:00 GMT"},
						Body:      `{"created_at":"2026-12-23T10:00:00Z","report_date":"2026-12-23","ts":"1798020000","path":"user/507f1f77bcf86cd799439011/avatar","stripe":"payments/pi_3N8xK2LkdIwHu7ix0aB1cD2e/confirm","vendor":"datadog","svc":"payment"}`,
					},
				},
			},
			{
				Name: "m2",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{
						Method:    "POST",
						URL:       "/orders/summary?date=2026-12-23",
						URLParams: map[string]string{"date": "2026-12-23", "ts": "1798020000"},
						Header:    map[string]string{"If-Modified-Since": "Wed, 23 Dec 2026 10:00:00 GMT"},
						Body:      `{"created_at":"2026-12-23T10:00:00Z","report_date":"2026-12-23","ts":"1798020000"}`,
					},
				},
			},
		},
	}

	opts := DynamicValOptions(db, recAt)
	opts.Now = now

	// 1. Path-wrapped UUID & ObjectID with static >=6-char segments ("orders", "avatar") MUST PASS!
	if k, ok := dynamicval.MatchValue("/orders/"+uuid1, "/orders/"+uuidFresh, opts); !ok || k != dynamicval.KindPrefixedID {
		t.Fatalf("expected path-wrapped UUID with static /orders/ prefix to pass, got (%q, %v)", k, ok)
	}
	if k, ok := dynamicval.MatchValue("user/507f1f77bcf86cd799439011/avatar", "user/65a1b2c3d4e5f60718293a4b/avatar", opts); !ok || k != dynamicval.KindPrefixedID {
		t.Fatalf("expected path-wrapped ObjectID with static /avatar suffix to pass, got (%q, %v)", k, ok)
	}
	// 2. Wrapped Stripe ID with static "payments" / "confirm" segments MUST PASS under dynamic field name!
	oSess := opts
	oSess.FieldName = "session_id"
	if k, ok := dynamicval.MatchValue("payments/pi_3N8xK2LkdIwHu7ix0aB1cD2e/confirm", "payments/pi_9M4pL7QweJxKv2mz8cF6gH1r/confirm", oSess); !ok || k != dynamicval.KindOpaqueToken {
		t.Fatalf("expected wrapped Stripe ID under session_id to pass, got (%q, %v)", k, ok)
	}
	// 3. AWS SigV4 with static region "us-east-1" present in db MUST PASS!
	sigRec := "AWS4-HMAC-SHA256 Credential=AKIA1111111111111111/20261223/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-date, Signature=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	sigLive := "AWS4-HMAC-SHA256 Credential=AKIA2222222222222222/20261224/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-date, Signature=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if k, ok := dynamicval.MatchHeader("Authorization", sigRec, sigLive, opts); !ok || k != dynamicval.KindCredentialHeader {
		t.Fatalf("expected AWS SigV4 with region us-east-1 in db to pass, got (%q, %v)", k, ok)
	}
	// 4. tracestate & prefixed short x-request-id with static prefix present in db MUST PASS!
	if k, ok := dynamicval.MatchHeader("tracestate", "datadog=abc12345", "datadog=def67890", opts); !ok || k != dynamicval.KindCorrelationHeader {
		t.Fatalf("expected tracestate with static key datadog in db to pass, got (%q, %v)", k, ok)
	}
	if k, ok := dynamicval.MatchHeader("tracestate", "vendor=payment_a8f3k2p9,dd=s:1", "vendor=payment_b7e4m1q2,dd=s:1", opts); !ok || k != dynamicval.KindCorrelationHeader {
		t.Fatalf("expected multi-member tracestate with static prefix payment_ in db to pass, got (%q, %v)", k, ok)
	}
	if k, ok := dynamicval.MatchHeader("x-request-id", "payment-a8f3k2p9", "payment-b7e4m1q2", opts); !ok || k != dynamicval.KindCorrelationHeader {
		t.Fatalf("expected short x-request-id with static prefix payment in db to pass, got (%q, %v)", k, ok)
	}
	// 5. Same-second / same-day recording timestamps across >=2 mocks MUST NOT self-poison!
	if !dynamicval.MatchTimestamp("2026-12-23T10:00:00Z", "2026-12-24T02:00:00Z", opts) {
		t.Fatal("expected same-second recorded RFC3339 timestamps across 2 mocks to pass on replay")
	}
	if !dynamicval.MatchTimestamp("2026-12-23", "2026-12-24", opts) {
		t.Fatal("expected same-day recorded plain dates across 2 mocks to pass on next-day replay")
	}
	if !dynamicval.MatchTimestamp("1798020000", "1798077600", opts) {
		t.Fatal("expected same-second recorded Unix epochs across 2 mocks to pass on replay")
	}

	// 6. 19-digit Snowflake IDs & compact JSON numbers across recorded mocks MUST still be refused (Rule 1)!
	sfDB := &stubDynamicValDB{
		rev: 1,
		filtered: []*models.Mock{
			{Name: "sf1", Kind: models.HTTP, Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Method: "POST", URL: "/e", Body: `{"snowflake_id":"1871234567890123456"}`}}},
			{Name: "sf2", Kind: models.HTTP, Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Method: "POST", URL: "/e", Body: `{"snowflake_id":"1871234567890123999","request_id":187123456789012345}`}}},
		},
	}
	sfOpts := DynamicValOptions(sfDB, recAt)
	if _, ok := dynamicval.MatchFieldValue("snowflake_id", "1871234567890123456", "1871234567890123999", sfOpts); ok {
		t.Fatal("expected known 19-digit Snowflake ID from another recorded mock to be refused")
	}
	if _, ok := dynamicval.MatchFieldValue("request_id", "187123456789012300", "187123456789012345", sfOpts); ok {
		t.Fatal("expected known unquoted compact-JSON Snowflake ID from another recorded mock to be refused")
	}
}

func TestDynamicValOptions_InboundProviderRefusesKnownRequestValue(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	inboundUUID := "550e8400-e29b-41d4-a716-446655440000"
	freshUUID := "661f9511-f3ac-42e5-b827-557766551111"

	db := &stubDynamicValKnownDB{
		stubDynamicValDB: &stubDynamicValDB{
			rev:       1,
			knownProv: func(v string) bool { return v == inboundUUID },
		},
	}

	opts := DynamicValOptions(db, recAt)
	// Known in inbound request as recVal OR liveVal -> refused in both directions.
	if _, ok := dynamicval.MatchValue(inboundUUID, freshUUID, opts); ok {
		t.Fatal("expected inbound known recVal to be refused")
	}
	if _, ok := dynamicval.MatchValue(freshUUID, inboundUUID, opts); ok {
		t.Fatal("expected inbound known liveVal to be refused")
	}
	if _, ok := dynamicval.MatchValue("user/"+freshUUID+"/profile", "user/"+inboundUUID+"/profile", opts); ok {
		t.Fatal("expected inbound known inner ID inside prefixed ID to be refused")
	}
}

func TestDynamicValOptions_NilDB(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	opts := DynamicValOptions(nil, recAt)
	if !opts.RecordedAt.Equal(recAt) {
		t.Fatalf("expected RecordedAt %v, got %v", recAt, opts.RecordedAt)
	}
	if !opts.Now.IsZero() {
		t.Fatalf("expected zero Now so MatchTimestamp checks UTC and local symmetrically, got %v", opts.Now)
	}
}
