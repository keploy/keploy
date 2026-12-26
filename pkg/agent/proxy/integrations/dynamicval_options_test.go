package integrations

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/query/rowscols"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/models/postgres"
	"go.uber.org/zap"
)

type stubOriginDB struct {
	MockMemDb
	exact         bool
	epoch         uint64
	mocks         []*models.Mock
	whole         bool
	rangeErr      error
	loadErrAt     int // 1-based index to fail load, 0 = none
	buildDelay    time.Duration
	rangeCalls    atomic.Int64
	kept          map[any]any
	keptMu        sync.Mutex
	onRestage     map[any]func()
	restageMu     sync.Mutex
	inbound       *dynamicval.KnownSet
	inboundUnread bool
	appClock      func(time.Time) (time.Time, bool)
}

func newExactOriginDB(mocks ...*models.Mock) *stubOriginDB {
	return &stubOriginDB{
		exact: true,
		epoch: 1,
		mocks: mocks,
		whole: true,
	}
}

func (s *stubOriginDB) ExactServing() bool { return s.exact }
func (s *stubOriginDB) StagingEpoch() uint64 {
	return atomic.LoadUint64(&s.epoch)
}
func (s *stubOriginDB) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	s.rangeCalls.Add(1)
	if s.buildDelay > 0 {
		time.Sleep(s.buildDelay)
	}
	if !s.whole {
		return false, s.rangeErr
	}
	if s.rangeErr != nil {
		return false, s.rangeErr
	}
	for i, mk := range s.mocks {
		idx := i
		m := mk
		name := ""
		if m != nil {
			name = m.Name
		}
		if !visit(name, func() (*models.Mock, error) {
			if s.loadErrAt > 0 && idx+1 == s.loadErrAt {
				return nil, errors.New("simulated disk read error")
			}
			return m, nil
		}) {
			return true, nil
		}
	}
	return true, nil
}
func (s *stubOriginDB) Keep(slot any, mk func() any) (any, bool) {
	s.keptMu.Lock()
	defer s.keptMu.Unlock()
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
func (s *stubOriginDB) WhenRestaged(slot any, release func()) {
	s.restageMu.Lock()
	defer s.restageMu.Unlock()
	if s.onRestage == nil {
		s.onRestage = make(map[any]func())
	}
	s.onRestage[slot] = release
}
func (s *stubOriginDB) restage(nextMocks ...*models.Mock) {
	atomic.AddUint64(&s.epoch, 1)
	s.mocks = nextMocks
	// Mirror MockManager.letDerivedGo: take and clear callbacks on restage.
	s.restageMu.Lock()
	fns := s.onRestage
	s.onRestage = nil
	s.restageMu.Unlock()
	for _, fn := range fns {
		fn()
	}
}
func (s *stubOriginDB) slideWindow() {
	// Mirror MockManager.letDerivedGo on a mid-epoch per-test window slide:
	// callbacks fire and are cleared while stagingEpoch stays unchanged.
	s.restageMu.Lock()
	fns := s.onRestage
	s.onRestage = nil
	s.restageMu.Unlock()
	for _, fn := range fns {
		fn()
	}
}
func (s *stubOriginDB) InboundOrigin() (*dynamicval.KnownSet, bool) {
	return s.inbound, s.inboundUnread
}
func (s *stubOriginDB) AppClockNow(real time.Time) (time.Time, bool) {
	if s.appClock == nil {
		return time.Time{}, false
	}
	return s.appClock(real)
}

type stubDynamicValKnownDB struct {
	*stubOriginDB
	knownProv    func(string) bool
	recProv      func(string) bool
	changingProv func(string) bool
}

func (s *stubDynamicValKnownDB) DynamicValKnownValue(v string) bool {
	return s.knownProv != nil && s.knownProv(v)
}
func (s *stubDynamicValKnownDB) DynamicValRecordedValue(v string) bool {
	return s.recProv != nil && s.recProv(v)
}
func (s *stubDynamicValKnownDB) DynamicValObservedChanging(f string) bool {
	return s.changingProv != nil && s.changingProv(f)
}

// TestOriginIndex_EveryParserKind proves that a real recording of EVERY parser
// kind has its ANSWER value marked fromOutside (even on count == 1) and its
// REQUEST-ONLY value kept in inRecordedSet ONLY (not fromOutside).
func TestOriginIndex_EveryParserKind(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	type row struct {
		parser   string
		ansVal   string
		reqVal   string
		mock     *models.Mock
		alsoLook []string // additional canonical/nested lookups expected true in FromOutside
	}

	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

	rows := []row{
		{
			parser: "HTTP/1.1 body + response header",
			ansVal: "550e8400-e29b-41d4-a716-446655440001",
			reqVal: "660e8400-e29b-41d4-a716-446655440001",
			alsoLook: []string{
				"550e8400e29b41d4a716446655440001",     // dashless canonical UUID
				"770e8400-e29b-41d4-a716-446655440001", // from Location response header
			},
			mock: &models.Mock{
				Name: "http-1", Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{
						Method: "POST", URL: "http://orders.internal/v1/orders",
						Header: map[string]string{"X-Api-Key": "tenant-secret-key-999"},
						Body:   `{"app_minted_id":"660e8400-e29b-41d4-a716-446655440001"}`,
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 201,
						Header:     map[string]string{"Location": "/v1/orders/770e8400-e29b-41d4-a716-446655440001"},
						Body:       `{"server_id":"550e8400-e29b-41d4-a716-446655440001"}`,
					},
				},
			},
		},
		{
			parser: "HTTP/2 body + response header",
			ansVal: "550e8400-e29b-41d4-a716-446655440002",
			reqVal: "660e8400-e29b-41d4-a716-446655440002",
			alsoLook: []string{
				"770e8400-e29b-41d4-a716-446655440002",
			},
			mock: &models.Mock{
				Name: "h2-1", Kind: models.HTTP2,
				Spec: models.MockSpec{
					HTTP2Req: &models.HTTP2Req{
						Method: "POST", Authority: "api.h2.local", URL: "/items",
						Body: `{"client_ref":"660e8400-e29b-41d4-a716-446655440002"}`,
					},
					HTTP2Resp: &models.HTTP2Resp{
						StatusCode: 200,
						Headers:    map[string]string{"x-resource-id": "770e8400-e29b-41d4-a716-446655440002"},
						Body:       `{"item_id":"550e8400-e29b-41d4-a716-446655440002"}`,
					},
				},
			},
		},
		{
			parser: "gRPC",
			ansVal: "550e8400-e29b-41d4-a716-446655440003",
			reqVal: "660e8400-e29b-41d4-a716-446655440003",
			alsoLook: []string{
				"770e8400-e29b-41d4-a716-446655440003",
			},
			mock: &models.Mock{
				Name: "grpc-1", Kind: models.GRPC_EXPORT,
				Spec: models.MockSpec{
					GRPCReq: &models.GrpcReq{
						Headers: models.GrpcHeaders{PseudoHeaders: map[string]string{":path": "/svc.Orders/Create"}},
						Body:    models.GrpcLengthPrefixedMessage{DecodedData: `{"req_id":"660e8400-e29b-41d4-a716-446655440003"}`},
					},
					GRPCResp: &models.GrpcResp{
						Headers:  models.GrpcHeaders{OrdinaryHeaders: map[string]string{"x-grpc-id": "770e8400-e29b-41d4-a716-446655440003"}},
						Body:     models.GrpcLengthPrefixedMessage{DecodedData: `{"order_id":"550e8400-e29b-41d4-a716-446655440003"}`},
						Trailers: models.GrpcHeaders{OrdinaryHeaders: map[string]string{"grpc-status": "0"}},
					},
				},
			},
		},
		{
			parser: "MongoDB OP_MSG",
			ansVal: "507f1f77bcf86cd799439011",
			reqVal: "507f1f77bcf86cd799439099",
			mock: &models.Mock{
				Name: "mongo-1", Kind: models.Mongo,
				Spec: models.MockSpec{
					MongoRequests: []models.MongoRequest{{
						Message: &models.MongoOpMessage{
							Sections: []string{`{ SectionSingle msg: {"find":"users","filter":{"req_id":"507f1f77bcf86cd799439099"},"$db":"app"} }`},
						},
					}},
					MongoResponses: []models.MongoResponse{{
						Message: &models.MongoOpMessage{
							Sections: []string{`{ SectionSingle msg: {"cursor":{"firstBatch":[{"_id":"507f1f77bcf86cd799439011"}]},"ok":1} }`},
						},
					}},
				},
			},
		},
		{
			parser: "MySQL TextResultSet",
			ansVal: "550e8400-e29b-41d4-a716-446655440005",
			reqVal: "660e8400-e29b-41d4-a716-446655440005",
			mock: &models.Mock{
				Name: "mysql-1", Kind: models.MySQL,
				Spec: models.MockSpec{
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Message: &mysql.QueryPacket{Query: "SELECT id FROM users WHERE ref = '660e8400-e29b-41d4-a716-446655440005'"},
						},
					}},
					MySQLResponses: []mysql.Response{{
						PacketBundle: mysql.PacketBundle{
							Message: &mysql.TextResultSet{
								Rows: []*mysql.TextRow{{
									Values: []mysql.ColumnEntry{{Name: "id", Value: "550e8400-e29b-41d4-a716-446655440005"}},
								}},
							},
						},
					}},
				},
			},
		},
		{
			parser: "PostgresV2",
			ansVal: "550e8400-e29b-41d4-a716-446655440006",
			reqVal: "660e8400-e29b-41d4-a716-446655440006",
			mock: &models.Mock{
				Name: "pgv2-1", Kind: models.PostgresV2,
				Spec: models.MockSpec{
					PostgresRequestsV2: []postgres.Request{{
						PacketBundle: postgres.PacketBundle{
							Packets: []postgres.Packet{{
								Message: map[string]interface{}{"String": "SELECT id FROM accounts WHERE code='660e8400-e29b-41d4-a716-446655440006'"},
							}},
						},
					}},
					PostgresResponsesV2: []postgres.Response{{
						PacketBundle: postgres.PacketBundle{
							Packets: []postgres.Packet{{
								Message: map[string]interface{}{"Values": [][]byte{[]byte("550e8400-e29b-41d4-a716-446655440006")}},
							}},
						},
					}},
				},
			},
		},
		{
			parser: "PostgresV3 Query + Data",
			ansVal: "550e8400-e29b-41d4-a716-446655440007",
			reqVal: "660e8400-e29b-41d4-a716-446655440007",
			mock: &models.Mock{
				Name: "pgv3-1", Kind: models.PostgresV3,
				Spec: models.MockSpec{
					PostgresV3: &models.PostgresV3Spec{
						Type: models.PostgresV3TypeQuery,
						Query: &models.PostgresV3QuerySpec{
							SQLNormalized: "SELECT id FROM ledger WHERE trace_id = $1",
							BindValues:    models.PostgresV3Cells{{Value: "660e8400-e29b-41d4-a716-446655440007"}},
							Response: &models.PostgresV3Response{
								Rows: []models.PostgresV3Cells{{{Value: "550e8400-e29b-41d4-a716-446655440007"}}},
							},
						},
					},
				},
			},
		},
		{
			parser: "SQS nested JSON-in-JSON (HTTP)",
			ansVal: "550e8400-e29b-41d4-a716-446655440008",
			reqVal: "660e8400-e29b-41d4-a716-446655440008",
			mock: &models.Mock{
				Name: "sqs-1", Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{
						Method: "POST", URL: "http://sqs.local/queue",
						Body: `{"QueueUrl":"http://sqs.local/660e8400-e29b-41d4-a716-446655440008"}`,
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Body:       `{"Messages":[{"MessageId":"m-1","Body":"{\"order_id\":\"550e8400-e29b-41d4-a716-446655440008\"}"}]}`,
					},
				},
			},
		},
		{
			parser: "Redis",
			ansVal: "550e8400-e29b-41d4-a716-446655440009",
			reqVal: "660e8400-e29b-41d4-a716-446655440009",
			mock: &models.Mock{
				Name: "redis-1", Kind: models.REDIS,
				Spec: models.MockSpec{
					GenericRequests: []models.Payload{{
						Message: []models.OutputBinary{{Type: "utf-8", Data: "*2\r\n$3\r\nGET\r\n$36\r\n660e8400-e29b-41d4-a716-446655440009\r\n"}},
					}},
					GenericResponses: []models.Payload{{
						Message: []models.OutputBinary{{Type: "utf-8", Data: "$36\r\n550e8400-e29b-41d4-a716-446655440009\r\n"}},
					}},
				},
			},
		},
		{
			parser: "Kafka binary frame (real Keploy Type=binary)",
			ansVal: "550e8400-e29b-41d4-a716-446655440010",
			reqVal: "660e8400-e29b-41d4-a716-446655440010",
			mock: &models.Mock{
				Name: "kafka-1", Kind: models.KAFKA,
				Spec: models.MockSpec{
					GenericRequests: []models.Payload{{
						Message: []models.OutputBinary{{Type: "binary", Data: b64("\x00\x01\x02topic\x00660e8400-e29b-41d4-a716-446655440010\x00")}},
					}},
					GenericResponses: []models.Payload{{
						Message: []models.OutputBinary{{Type: "binary", Data: b64("\x00\x00\x01{\"event_id\":\"550e8400-e29b-41d4-a716-446655440010\"}\x00")}},
					}},
				},
			},
		},
		{
			parser: "Aerospike binary frame (real Keploy Type=binary)",
			ansVal: "550e8400-e29b-41d4-a716-446655440011",
			reqVal: "660e8400-e29b-41d4-a716-446655440011",
			mock: &models.Mock{
				Name: "aero-1", Kind: models.Aerospike,
				Spec: models.MockSpec{
					GenericRequests: []models.Payload{{
						Message: []models.OutputBinary{{Type: "binary", Data: b64("\x02\x03\x00660e8400-e29b-41d4-a716-446655440011\x00")}},
					}},
					GenericResponses: []models.Payload{{
						Message: []models.OutputBinary{{Type: "binary", Data: b64("\x02\x03\x00550e8400-e29b-41d4-a716-446655440011\x00")}},
					}},
				},
			},
		},
		{
			parser: "Generic TCP / Pulsar / Couchbase / Memcached / HBase / ZK base64 frame",
			ansVal: "550e8400-e29b-41d4-a716-446655440012",
			reqVal: "660e8400-e29b-41d4-a716-446655440012",
			mock: &models.Mock{
				Name: "gen-1", Kind: models.GENERIC,
				Spec: models.MockSpec{
					GenericRequests: []models.Payload{{
						Message: []models.OutputBinary{{Type: "base64", Data: b64("CMD\x00660e8400-e29b-41d4-a716-446655440012\xff")}},
					}},
					GenericResponses: []models.Payload{{
						Message: []models.OutputBinary{{Type: "base64", Data: b64("RSP\x00550e8400-e29b-41d4-a716-446655440012\xff")}},
					}},
				},
			},
		},
		{
			parser: "DNS",
			ansVal: "198.51.100.40",
			reqVal: "svc-alpha.prod.internal",
			mock: &models.Mock{
				Name: "dns-1", Kind: models.DNS,
				Spec: models.MockSpec{
					DNSReq:  &models.DNSReq{Name: "svc-alpha.prod.internal"},
					DNSResp: &models.DNSResp{Answers: []string{"svc-alpha.prod.internal. 60 IN A 198.51.100.40"}},
				},
			},
		},
	}

	for _, r := range rows {
		t.Run(r.parser, func(t *testing.T) {
			db := newExactOriginDB(r.mock)
			opts := DynamicValOptions(db, recAt)
			if !opts.IsKnownValue(r.ansVal) {
				t.Fatalf("%s: answer value %q MUST be FromOutside=true (even count==1)", r.parser, r.ansVal)
			}
			if !opts.IsKnownRecordedValue(r.ansVal) {
				t.Fatalf("%s: answer value %q MUST be InRecordedSet=true", r.parser, r.ansVal)
			}
			if opts.IsKnownValue(r.reqVal) {
				t.Fatalf("%s: request-only value %q MUST NOT be FromOutside=true", r.parser, r.reqVal)
			}
			if !opts.IsKnownRecordedValue(r.reqVal) {
				t.Fatalf("%s: request-only value %q MUST be InRecordedSet=true", r.parser, r.reqVal)
			}
			for _, extra := range r.alsoLook {
				if !opts.IsKnownValue(extra) {
					t.Fatalf("%s: extra answer lookup %q MUST be FromOutside=true", r.parser, extra)
				}
			}
		})
	}

	t.Run("DNS_skips_private_container_IP", func(t *testing.T) {
		db := newExactOriginDB(&models.Mock{
			Name: "dns-private-1", Kind: models.DNS,
			Spec: models.MockSpec{
				DNSReq:  &models.DNSReq{Name: "svc-alpha.prod.internal"},
				DNSResp: &models.DNSResp{Answers: []string{"svc-alpha.prod.internal. 60 IN A 10.20.30.40"}},
			},
		})
		opts := DynamicValOptions(db, recAt)
		if opts.IsKnownValue("10.20.30.40") {
			t.Fatalf("DNS private container IP 10.20.30.40 MUST be skipped as ephemeral")
		}
		if opts.IsKnownRecordedValue("10.20.30.40") {
			t.Fatalf("DNS private container IP 10.20.30.40 MUST NOT enter InRecordedSet")
		}
	})
}

// TestOriginIndex_AppMintedReusedAcrossOutgoingCallsIsMadeByApp proves the
// core one-bit origin rule: an app-minted order_id sent in 3 outgoing requests
// (and never seen in any answer or inbound request) has IsKnownValue == false
// ("made by the app"), while cross-tenant request secrets still have
// IsKnownRecordedValue == true so live swaps are refused.
func TestOriginIndex_AppMintedReusedAcrossOutgoingCallsIsMadeByApp(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	appOrderID := "550e8400-e29b-41d4-a716-44665544aaaa"
	tenantBKey := "sk_live_tenant_b_9876543210abcdef"

	db := newExactOriginDB(
		&models.Mock{
			Name: "call-1", Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: "POST", URL: "http://orders/v1",
					Header: map[string]string{"X-Api-Key": "sk_live_tenant_a_1111111111111111"},
					Body:   `{"order_id":"` + appOrderID + `","opaque_blob":"K9mP2xR7vN4qT8wB1cF5hJ3z"}`,
				},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
			},
		},
		&models.Mock{
			Name: "call-2", Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: "POST", URL: "http://payments/v1",
					Header: map[string]string{"X-Api-Key": tenantBKey},
					Body:   `{"order_id":"` + appOrderID + `","opaque_blob":"L8nQ3yS6wM5rU9xC2dG6jK4a"}`,
				},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"charged":true}`},
			},
		},
		&models.Mock{
			Name: "call-3", Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: "POST", URL: "http://audit/v1",
					Body: `{"order_id":"` + appOrderID + `"}`,
				},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"logged":true}`},
			},
		},
	)

	opts := DynamicValOptions(db, recAt)
	if opts.IsKnownValue(appOrderID) {
		t.Fatalf("app-minted order_id %q seen only in 3 outgoing requests must have IsKnownValue==false", appOrderID)
	}
	if !opts.IsKnownRecordedValue(appOrderID) {
		t.Fatalf("app-minted order_id %q must still be in InRecordedSet", appOrderID)
	}
	// Cross-tenant key seen in call-2 request must be caught by IsKnownRecordedValue.
	if !opts.IsKnownRecordedValue(tenantBKey) {
		t.Fatalf("tenant B X-Api-Key %q must be in InRecordedSet to refuse cross-tenant swaps", tenantBKey)
	}
	// Cross-call differences must NEVER fabricate IsObservedChanging without
	// an explicit provider.
	if opts.IsObservedChanging != nil {
		t.Fatalf("IsObservedChanging must be nil without an explicit provider")
	}
}

// TestOriginIndex_TokenAnswerRotationVsCrossTenantSwap verifies token-answer
// origin tracking: tokens from POST /oauth/token track their endpoint so
// rotation from the same token endpoint is distinguished from another
// endpoint's token or another tenant's static key.
func TestOriginIndex_TokenAnswerRotationVsCrossTenantSwap(t *testing.T) {
	recTokA := "eyJhbGciOiJIUzI1NiJ9.token_from_oauth_a.sig111"
	recTokA2 := "eyJhbGciOiJIUzI1NiJ9.token_from_oauth_a.sig222"
	recTokOther := "eyJhbGciOiJIUzI1NiJ9.token_from_other_ep.sig333"
	staticTenantB := "tenant-b-static-secret-999999"
	freshLiveTok := "eyJhbGciOiJIUzI1NiJ9.fresh_live_token.sig444"

	db := newExactOriginDB(
		&models.Mock{
			Name: "oauth-1", Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: "POST", URL: "https://auth.example.com/oauth/token"},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"access_token":"` + recTokA + `","expires_in":3600}`},
			},
		},
		&models.Mock{
			Name: "oauth-2", Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: "POST", URL: "https://auth.example.com/oauth/token"},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"access_token":"` + recTokA2 + `","expires_in":3600}`},
			},
		},
		&models.Mock{
			Name: "other-auth", Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: "POST", URL: "https://partner.example.com/v2/token"},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"access_token":"` + recTokOther + `"}`},
			},
		},
		&models.Mock{
			Name: "tenant-b-call", Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: "GET", URL: "https://api.example.com/data",
					Header: map[string]string{"Authorization": "Bearer " + staticTenantB},
				},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{}`},
			},
		},
	)

	setIdx, _, complete := DynamicValOriginIndex(db)
	if !complete || setIdx == nil {
		t.Fatal("expected complete origin index")
	}
	if !setIdx.FromTokenAnswer(recTokA) {
		t.Fatal("expected recTokA to be marked FromTokenAnswer")
	}
	if setIdx.FromTokenAnswer(staticTenantB) {
		t.Fatal("static request key must NOT be marked FromTokenAnswer")
	}
	if !setIdx.SameTokenAnswerOrigin(recTokA, recTokA2) {
		t.Fatal("two tokens from the same /oauth/token endpoint must share SameTokenAnswerOrigin")
	}
	if !setIdx.SameTokenAnswerOrigin(recTokA, freshLiveTok) {
		t.Fatal("freshly issued live token replacing a token-answer token must be allowed")
	}
	if setIdx.SameTokenAnswerOrigin(recTokA, recTokOther) {
		t.Fatal("token from a different endpoint must NOT pass SameTokenAnswerOrigin")
	}
	if setIdx.SameTokenAnswerOrigin(recTokA, staticTenantB) {
		t.Fatal("swapping to another tenant's recorded static key must NOT pass SameTokenAnswerOrigin")
	}

	// End-to-end verification through DynamicValOptions -> MatchHeader:
	// IsCredentialRotation is wired to setIdx.SameTokenAnswerOrigin.
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	jwtA1 := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ1c2VyMSIsImV4cCI6MTc5ODAxMjgwMH0.sigA111111111111111"
	jwtA2 := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ1c2VyMSIsImV4cCI6MTc5ODAxNjQwMH0.sigA222222222222222"
	jwtFresh := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ1c2VyMSIsImV4cCI6MTc5ODAyMDAwMH0.sigA333333333333333"
	jwtOther := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ1c2VyMSIsImV4cCI6MTc5ODAxNjQwMH0.sigO444444444444444"
	dbRot := newExactOriginDB(
		&models.Mock{
			Name: "rot-a1", Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: "POST", URL: "https://auth.example.com/oauth/token"},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"access_token":"` + jwtA1 + `"}`},
			},
		},
		&models.Mock{
			Name: "rot-a2", Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: "POST", URL: "https://auth.example.com/oauth/token"},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"access_token":"` + jwtA2 + `"}`},
			},
		},
		&models.Mock{
			Name: "rot-other", Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: "POST", URL: "https://other.example.com/oauth/token"},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"access_token":"` + jwtOther + `"}`},
			},
		},
	)
	rotOpts := DynamicValOptions(dbRot, recAt)
	if rotOpts.IsCredentialRotation == nil {
		t.Fatal("DynamicValOptions must wire IsCredentialRotation to SameTokenAnswerOrigin")
	}
	if _, ok := dynamicval.MatchHeader("Authorization", "Bearer "+jwtA1, "Bearer "+jwtA2, rotOpts); !ok {
		t.Fatal("same-endpoint rotated OAuth JWT must be allowed via IsCredentialRotation")
	}
	if _, ok := dynamicval.MatchHeader("Authorization", "Bearer "+jwtA1, "Bearer "+jwtFresh, rotOpts); !ok {
		t.Fatal("freshly issued live OAuth JWT replacing same-endpoint token must be allowed")
	}
	if _, ok := dynamicval.MatchHeader("Authorization", "Bearer "+jwtA1, "Bearer "+jwtOther, rotOpts); ok {
		t.Fatal("swapping to a different endpoint's recorded JWT must be refused")
	}

	// Non-credential pagination/sync tokens (continuation_token, next_token,
	// page_token, x-ms-continuation) MUST stay exact answers (FromOutside=true)
	// and MUST NOT be classified as rotating credentials (FromTokenAnswer=false).
	contTok := "cont_page2_cursor_abcdef123456"
	nextTok := "next_page3_cursor_fedcba654321"
	dbPage := newExactOriginDB(&models.Mock{
		Name: "list-page", Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{Method: "GET", URL: "https://api.example.com/items"},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"x-ms-continuation": contTok},
				Body:       `{"next_token":"` + nextTok + `","continuation_token":"` + contTok + `"}`,
			},
		},
	})
	pageIdx, _, okPage := DynamicValOriginIndex(dbPage)
	if !okPage || pageIdx == nil {
		t.Fatal("expected complete origin index for pagination response")
	}
	if !pageIdx.FromOutside(contTok) || !pageIdx.FromOutside(nextTok) {
		t.Fatal("pagination tokens in response must still be FromOutside=true")
	}
	if pageIdx.FromTokenAnswer(contTok) || pageIdx.FromTokenAnswer(nextTok) {
		t.Fatal("pagination/continuation tokens must NOT be marked FromTokenAnswer")
	}
}

// TestOriginIndex_MultiRestaging3rd4th5thAndSingleFlight proves:
//  1. 50 concurrent goroutines on a fresh staging trigger exactly ONE build.
//  2. The index is reused across repeated lookups in the same staging.
//  3. Restaging 2nd, 3rd, 4th, and 5th times drops the previous index cleanly
//     and reflects ONLY the newly staged set.
func TestOriginIndex_MultiRestaging3rd4th5thAndSingleFlight(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	makeSet := func(gen int) *models.Mock {
		id := fmt.Sprintf("550e8400-e29b-41d4-a716-44665544%04d", gen)
		return &models.Mock{
			Name: fmt.Sprintf("mock-%d", gen), Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/item"},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"id":"` + id + `"}`},
			},
		}
	}

	db := newExactOriginDB(makeSet(1))
	db.buildDelay = 20 * time.Millisecond

	// 50 concurrent callers on staging #1 -> exactly ONE RangeAllRecordedSet call.
	const workers = 50
	var wg sync.WaitGroup
	id1 := "550e8400-e29b-41d4-a716-446655440001"
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			opts := DynamicValOptions(db, recAt)
			if !opts.IsKnownValue(id1) {
				t.Errorf("concurrent lookup missed %s", id1)
			}
		}()
	}
	wg.Wait()
	if got := db.rangeCalls.Load(); got != 1 {
		t.Fatalf("single-flight failed: %d parallel callers triggered %d builds, want 1", workers, got)
	}

	// Repeat lookups on staging #1 must reuse cache (still 1 build).
	db.buildDelay = 0
	for i := 0; i < 20; i++ {
		if !DynamicValOptions(db, recAt).IsKnownValue(id1) {
			t.Fatal("cached staging #1 lookup failed")
		}
	}
	if got := db.rangeCalls.Load(); got != 1 {
		t.Fatalf("cached lookups rebuilt index: got %d, want 1", got)
	}

	// Restage for 2nd, 3rd, 4th, and 5th stagings.
	// Verify WhenRestaged drops the cached index immediately on EVERY restage
	// (before the next lookup), proving the callback is re-registered per build
	// rather than gated behind sync.Once.
	cacheVal, okCache := db.Keep(dynamicValCacheSlot{}, func() any { return nil })
	cache, _ := cacheVal.(*dynamicValSetCache)
	if !okCache || cache == nil {
		t.Fatal("expected dynamicValSetCache stored via Keep")
	}
	for gen := 2; gen <= 5; gen++ {
		prevID := fmt.Sprintf("550e8400-e29b-41d4-a716-44665544%04d", gen-1)
		curID := fmt.Sprintf("550e8400-e29b-41d4-a716-44665544%04d", gen)
		db.restage(makeSet(gen))
		cache.mu.Lock()
		stillBuilt, stillKnown := cache.built, cache.known
		cache.mu.Unlock()
		if stillBuilt || stillKnown != nil {
			t.Fatalf("staging #%d: WhenRestaged failed to release previous index immediately (built=%v known=%v)", gen, stillBuilt, stillKnown != nil)
		}
		opts := DynamicValOptions(db, recAt)
		if opts.IsKnownValue(prevID) {
			t.Fatalf("staging #%d leaked previous staging's value %s", gen, prevID)
		}
		if !opts.IsKnownValue(curID) {
			t.Fatalf("staging #%d missed its own value %s", gen, curID)
		}
		if got := db.rangeCalls.Load(); got != int64(gen) {
			t.Fatalf("staging #%d build count = %d, want %d", gen, got, gen)
		}
	}
}

// TestOriginIndex_FailClosedEveryDegradedState proves every failure mode marks
// opts.IndexIncomplete = true (so MatchValue refuses while MatchValueVerdict
// can return VerdictUnclear for unknown tokens and VerdictDifferent for plain
// words, numbers, and known values).
func TestOriginIndex_FailClosedEveryDegradedState(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	probe := "a3f8c21e-9b4d-4e7a-8c1f-2d6e9a0b4c51"
	liveProbe := "f1e4a8c3-6d29-4b5e-a07c-8e3f2b19d460"

	assertIncomplete := func(t *testing.T, label string, opts dynamicval.Options) {
		t.Helper()
		if !opts.IndexIncomplete {
			t.Fatalf("%s: expected opts.IndexIncomplete=true", label)
		}
		if _, ok := dynamicval.MatchValue(probe, liveProbe, opts); ok {
			t.Fatalf("%s: MatchValue must return false when IndexIncomplete=true", label)
		}
		if _, ok := dynamicval.MatchURL(
			"https://bucket.s3.amazonaws.com/key?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20261224%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20261224T100000Z&X-Amz-Expires=900&X-Amz-SignedHeaders=host&X-Amz-Signature="+strings.Repeat("a", 64),
			"https://bucket.s3.amazonaws.com/key?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20261224%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20261224T100001Z&X-Amz-Expires=900&X-Amz-SignedHeaders=host&X-Amz-Signature="+strings.Repeat("b", 64),
			opts,
		); ok {
			t.Fatalf("%s: MatchURL must return false when IndexIncomplete=true", label)
		}
		if _, ok := dynamicval.MatchQuery("req_id="+probe, "req_id="+liveProbe, opts); ok {
			t.Fatalf("%s: MatchQuery must return false when IndexIncomplete=true", label)
		}
		if dynamicval.MatchTimestamp("2026-12-24T10:00:00Z", "2026-12-24T10:00:01Z", opts) {
			t.Fatalf("%s: MatchTimestamp must return false when IndexIncomplete=true", label)
		}
		if _, ok := dynamicval.MatchHeader("X-Request-Id", probe, liveProbe, opts); ok {
			t.Fatalf("%s: MatchHeader must return false when IndexIncomplete=true", label)
		}
		if dynamicval.MatchCredentialHeader("Authorization", "Bearer a1b2c3d4e5f6g7h8i9j0k1l2m3n4o5p6", "Bearer z9y8x7w6v5u4t3s2r1q0p9o8n7m6l5k4", opts) {
			t.Fatalf("%s: MatchCredentialHeader must return false when IndexIncomplete=true", label)
		}
	}

	// 1. nil db
	assertIncomplete(t, "nil db", DynamicValOptions(nil, recAt))

	// 2. Store not in exact mode
	dbNotExact := newExactOriginDB()
	dbNotExact.exact = false
	assertIncomplete(t, "ExactServing==false", DynamicValOptions(dbNotExact, recAt))

	// 3. Old proxy / whole == false
	dbIncomplete := newExactOriginDB()
	dbIncomplete.whole = false
	assertIncomplete(t, "whole==false", DynamicValOptions(dbIncomplete, recAt))

	// 4. Load error mid-range
	dbLoadErr := newExactOriginDB(&models.Mock{Name: "m1", Kind: models.HTTP})
	dbLoadErr.loadErrAt = 1
	assertIncomplete(t, "load error", DynamicValOptions(dbLoadErr, recAt))

	// 5. RestagedGeneration / ElsewhereGeneration
	dbRestaged := newExactOriginDB()
	dbRestaged.epoch = RestagedGeneration
	assertIncomplete(t, "RestagedGeneration", DynamicValOptions(dbRestaged, recAt))
	dbElsewhere := newExactOriginDB()
	dbElsewhere.epoch = ElsewhereGeneration
	assertIncomplete(t, "ElsewhereGeneration", DynamicValOptions(dbElsewhere, recAt))

	// 6. Unread inbound request (>16 MiB or moved heldScope)
	dbUnread := newExactOriginDB()
	dbUnread.inboundUnread = true
	assertIncomplete(t, "unread inbound", DynamicValOptions(dbUnread, recAt))
}

// TestOriginIndex_InboundAndAppClockAndProviders verifies inbound request
// merging, app clock/zone wiring, and frozen provider interface compatibility.
func TestOriginIndex_InboundAndAppClockAndProviders(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	ist := time.FixedZone("IST", 5*3600+30*60)
	frozenAppNow := time.Date(2026, 12, 24, 15, 30, 0, 0, ist)

	inbound := dynamicval.NewKnownSet()
	inbound.AddInbound("cust-inbound-424242")
	inbound.Freeze()

	db := newExactOriginDB(&models.Mock{
		Name: "m1", Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/ok"},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
		},
	})
	db.inbound = inbound
	db.appClock = func(time.Time) (time.Time, bool) { return frozenAppNow, true }

	opts := DynamicValOptions(db, recAt)
	if !opts.IsKnownValue("cust-inbound-424242") {
		t.Fatal("inbound request value must be marked FromOutside=true")
	}
	if opts.IsKnownValue("fresh-app-minted-999999") {
		t.Fatal("fresh unseen value must be FromOutside=false")
	}
	if !opts.Now.Equal(frozenAppNow) || opts.Now.Location().String() != "IST" {
		t.Fatalf("opts.Now = %v (%s), want %v (IST)", opts.Now, opts.Now.Location(), frozenAppNow)
	}

	// Frozen DynamicValKnownProvider & DynamicValObservedChangingProvider still work.
	kdb := &stubDynamicValKnownDB{
		stubOriginDB: db,
		knownProv:    func(v string) bool { return v == "prov-known" },
		recProv:      func(v string) bool { return v == "prov-rec" },
		changingProv: func(f string) bool { return f == "explicit_field" },
	}
	kopts := DynamicValOptions(kdb, recAt)
	if !kopts.IsKnownValue("prov-known") || kopts.IsKnownValue("other") {
		t.Fatal("DynamicValKnownProvider.DynamicValKnownValue not wired")
	}
	if !kopts.IsKnownRecordedValue("prov-rec") || kopts.IsKnownRecordedValue("other") {
		t.Fatal("DynamicValKnownProvider.DynamicValRecordedValue not wired")
	}
	if kopts.IsObservedChanging == nil || !kopts.IsObservedChanging("explicit_field") || kopts.IsObservedChanging("other") {
		t.Fatal("DynamicValObservedChangingProvider not wired")
	}
}

// TestOriginIndex_No64KiBCapAnd16MiBBody verifies that values past 64 KiB and
// at the tail of a 16 MiB body are indexed without pinning the 16 MiB buffer
// on the heap.
func TestOriginIndex_No64KiBCapAnd16MiBBody(t *testing.T) {
	tailUUID := "550e8400-e29b-41d4-a716-44665544ffff"
	midUUID := "550e8400-e29b-41d4-a716-44665544eeee"

	var sb strings.Builder
	sb.Grow(16<<20 + 256)
	sb.WriteString(`{"pad":"`)
	chunk := strings.Repeat("a", 4096)
	for i := 0; i < 40; i++ { // 160 KiB before midUUID (well past old 64 KiB cap)
		sb.WriteString(chunk)
	}
	sb.WriteString(`","mid":"` + midUUID + `","tail_pad":"`)
	for sb.Len() < (16<<20)-128 {
		sb.WriteString(chunk)
	}
	sb.WriteString(`","tail":"` + tailUUID + `"}`)

	body := sb.String()
	db := newExactOriginDB(&models.Mock{
		Name: "giant-16m", Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/giant"},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: body},
		},
	})

	start := time.Now()
	setIdx, _, ok := DynamicValOriginIndex(db)
	elapsed := time.Since(start)
	if !ok || setIdx == nil {
		t.Fatal("expected complete origin index for 16 MiB body")
	}
	if !setIdx.FromOutside(midUUID) {
		t.Fatalf("UUID at 160 KiB (%s) missed — 64 KiB cap regression!", midUUID)
	}
	if !setIdx.FromOutside(tailUUID) {
		t.Fatalf("UUID at 16 MiB tail (%s) missed!", tailUUID)
	}
	if !setIdx.FromOutside(strings.ReplaceAll(tailUUID, "-", "")) {
		t.Fatalf("dashless canonical form of 16 MiB tail UUID missed!")
	}

	// Drop mock references and confirm the 16 MiB body is NOT pinned by KnownSet.
	db.mocks = nil
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	outside, recorded := setIdx.HashCount()
	t.Logf("16 MiB body origin index: build=%v outside_hashes=%d recorded_hashes=%d heap_alloc=%.2f MiB",
		elapsed, outside, recorded, float64(ms.HeapAlloc)/(1<<20))
	if ms.HeapAlloc > 12<<20 {
		t.Fatalf("16 MiB body buffer appears pinned on heap: HeapAlloc=%.2f MiB", float64(ms.HeapAlloc)/(1<<20))
	}
	// Keep setIdx alive across GC measurement.
	if !setIdx.FromOutside(tailUUID) {
		t.Fatal("setIdx lost tailUUID after GC")
	}
}

// TestOriginIndex_Scale100kRecordings measures build time and retained memory
// across 100,000 recorded mocks streamed on demand (as DiskMocks.RangeAll does).
func TestOriginIndex_Scale100kRecordings(t *testing.T) {
	const total = 100_000
	db := &streamingScaleOriginDB{total: total}

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	start := time.Now()
	setIdx, _, ok := DynamicValOriginIndex(db)
	elapsed := time.Since(start)
	if !ok || setIdx == nil {
		t.Fatal("expected complete origin index for 100k streaming mocks")
	}

	runtime.GC()
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	firstAns := "550e8400-e29b-41d4-a716-000000000000"
	lastAns := fmt.Sprintf("550e8400-e29b-41d4-a716-%012d", total-1)
	lastReq := fmt.Sprintf("660e8400-e29b-41d4-a716-%012d", total-1)
	if !setIdx.FromOutside(firstAns) || !setIdx.FromOutside(lastAns) {
		t.Fatal("100k origin index missed first or last answer UUID")
	}
	if setIdx.FromOutside(lastReq) {
		t.Fatal("100k origin index misclassified request-only UUID as FromOutside")
	}
	if !setIdx.InRecordedSet(lastReq) {
		t.Fatal("100k origin index missed request-only UUID in InRecordedSet")
	}

	outside, recorded := setIdx.HashCount()
	var deltaBytes int64
	if after.HeapAlloc > before.HeapAlloc {
		deltaBytes = int64(after.HeapAlloc - before.HeapAlloc)
	}
	t.Logf("100k recordings origin index: build=%v outside_hashes=%d recorded_hashes=%d heap_delta=%.2f MiB heap_alloc=%.2f MiB",
		elapsed, outside, recorded, float64(deltaBytes)/(1<<20), float64(after.HeapAlloc)/(1<<20))

	// With 8 bytes per hash in flat sorted []uint64, 100k mocks (~200k outside +
	// ~400k recorded hashes) stays well under 32 MiB retained heap.
	if deltaBytes > 64<<20 {
		t.Fatalf("100k origin index retained too much heap: %.2f MiB (want < 64 MiB)", float64(deltaBytes)/(1<<20))
	}
}

type streamingScaleOriginDB struct {
	MockMemDb
	total int
	kept  sync.Map
}

func (s *streamingScaleOriginDB) ExactServing() bool   { return true }
func (s *streamingScaleOriginDB) StagingEpoch() uint64 { return 1 }
func (s *streamingScaleOriginDB) Keep(slot any, mk func() any) (any, bool) {
	v, _ := s.kept.LoadOrStore(slot, mk())
	return v, true
}
func (s *streamingScaleOriginDB) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	for i := 0; i < s.total; i++ {
		idx := i
		if !visit(fmt.Sprintf("m-%d", idx), func() (*models.Mock, error) {
			ansUUID := fmt.Sprintf("550e8400-e29b-41d4-a716-%012d", idx)
			reqUUID := fmt.Sprintf("660e8400-e29b-41d4-a716-%012d", idx)
			return &models.Mock{
				Name: fmt.Sprintf("m-%d", idx),
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq:  &models.HTTPReq{Method: "POST", URL: "http://svc/orders", Body: `{"req":"` + reqUUID + `"}`},
					HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"id":"` + ansUUID + `"}`},
				},
			}, nil
		}) {
			return true, nil
		}
	}
	return true, nil
}

// TestOriginIndex_ListmonkTwoInsertsWithClientUUIDs covers the Listmonk
// changing-values scenario: two PostgresV3 INSERTs with client-minted UUIDs
// in BindValues (no learned noise) have FromOutside == false ("made by the
// app") so dynamicval accepts fresh per-run UUIDs on both INSERTs, whereas a
// third INSERT carrying a UUID that previously appeared in a DB SELECT answer
// has FromOutside == true and is refused.
func TestOriginIndex_ListmonkTwoInsertsWithClientUUIDs(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	uuidSub1 := "a3f8c21e-9b4d-4e7a-8c1f-2d6e9a0b4c51"
	uuidSub2 := "7d2b4e91-3c8a-4f12-9a6e-5b0d8c3f1a24"
	liveSub1 := "f1e4a8c3-6d29-4b5e-a07c-8e3f2b19d460"
	liveSub2 := "4c9a1e72-8f3b-4d61-92e5-3a7c0f8b6d19"
	dbListUUID := "e8b3d149-5a7c-4f20-8e94-1c6a3b7d9e02"
	liveListSwap := "2f7c9a64-1e8b-4a35-9d12-6e4b8c0f3a75"

	db := newExactOriginDB(
		&models.Mock{
			Name: "pg3-select-list", Kind: models.PostgresV3,
			Spec: models.MockSpec{
				PostgresV3: &models.PostgresV3Spec{
					Query: &models.PostgresV3QuerySpec{
						SQLNormalized: "SELECT id, uuid FROM lists WHERE id = $1",
						BindValues:    models.PostgresV3Cells{{Value: int64(1)}},
						Response: &models.PostgresV3Response{
							Rows: []models.PostgresV3Cells{
								{{Value: int64(1)}, {Value: dbListUUID}},
							},
						},
					},
				},
			},
		},
		&models.Mock{
			Name: "pg3-insert-sub-1", Kind: models.PostgresV3,
			Spec: models.MockSpec{
				PostgresV3: &models.PostgresV3Spec{
					Query: &models.PostgresV3QuerySpec{
						SQLNormalized: "INSERT INTO subscribers (uuid, email, name) VALUES ($1, $2, $3)",
						BindValues: models.PostgresV3Cells{
							{Value: uuidSub1},
							{Value: "alice@example.com"},
							{Value: "Alice"},
						},
						Response: &models.PostgresV3Response{CommandComplete: "INSERT 0 1"},
					},
				},
			},
		},
		&models.Mock{
			Name: "pg3-insert-sub-2", Kind: models.PostgresV3,
			Spec: models.MockSpec{
				PostgresV3: &models.PostgresV3Spec{
					Query: &models.PostgresV3QuerySpec{
						SQLNormalized: "INSERT INTO subscribers (uuid, email, name) VALUES ($1, $2, $3)",
						BindValues: models.PostgresV3Cells{
							{Value: uuidSub2},
							{Value: "bob@example.com"},
							{Value: "Bob"},
						},
						Response: &models.PostgresV3Response{CommandComplete: "INSERT 0 1"},
					},
				},
			},
		},
		// Even when the app reuses its own minted uuidSub1 in a second
		// outgoing INSERT (subscriber_lists), it never came from an answer.
		&models.Mock{
			Name: "pg3-insert-sub-list-1", Kind: models.PostgresV3,
			Spec: models.MockSpec{
				PostgresV3: &models.PostgresV3Spec{
					Query: &models.PostgresV3QuerySpec{
						SQLNormalized: "INSERT INTO subscriber_lists (sub_uuid, list_uuid) VALUES ($1, $2)",
						BindValues: models.PostgresV3Cells{
							{Value: uuidSub1},
							{Value: dbListUUID},
						},
						Response: &models.PostgresV3Response{CommandComplete: "INSERT 0 1"},
					},
				},
			},
		},
	)

	opts := DynamicValOptions(db, recAt)
	if opts.IsObservedChanging != nil {
		t.Fatal("Listmonk row must pass without any learned noise")
	}
	for _, rec := range []struct{ rec, live string }{{uuidSub1, liveSub1}, {uuidSub2, liveSub2}} {
		if opts.IsKnownValue(rec.rec) {
			t.Fatalf("client-minted UUID %s must have FromOutside=false", rec.rec)
		}
		if !opts.IsKnownRecordedValue(rec.rec) {
			t.Fatalf("client-minted UUID %s must have InRecordedSet=true", rec.rec)
		}
		if _, ok := dynamicval.MatchValue(rec.rec, rec.live, opts); !ok {
			t.Fatalf("dynamicval.MatchValue(%s, %s) refused client-minted INSERT UUID", rec.rec, rec.live)
		}
		// Swapping to another recorded subscriber's UUID must still be refused!
		if _, ok := dynamicval.MatchValue(rec.rec, uuidSub2, opts); rec.rec != uuidSub2 && ok {
			t.Fatalf("dynamicval.MatchValue(%s, %s) allowed cross-record UUID swap", rec.rec, uuidSub2)
		}
	}
	// DB-originated list UUID MUST be FromOutside=true and refused on diff.
	if !opts.IsKnownValue(dbListUUID) {
		t.Fatalf("DB-returned list UUID %s must have FromOutside=true", dbListUUID)
	}
	if _, ok := dynamicval.MatchValue(dbListUUID, liveListSwap, opts); ok {
		t.Fatalf("dynamicval.MatchValue allowed changing DB-returned list UUID %s -> %s", dbListUUID, liveListSwap)
	}
}

// TestOriginIndex_SpilledResponseHydrationAndFailClosed verifies that spilled
// mocks are hydrated on a ShallowCopy without mutating the original spilled
// mock, and that hydration errors fail closed.
func TestOriginIndex_SpilledResponseHydrationAndFailClosed(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	spilledAns := "550e8400-e29b-41d4-a716-446655447101"

	m := &models.Mock{
		Name: "spilled-1", Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{Method: "GET", URL: "http://svc/large"},
		},
	}
	m.SetSpilled(func() (*models.HTTPResp, []models.MongoResponse, error) {
		return &models.HTTPResp{StatusCode: 200, Body: `{"id":"` + spilledAns + `"}`}, nil, nil
	}, 16384, [32]byte{})

	db := newExactOriginDB(m)
	opts := DynamicValOptions(db, recAt)
	if !opts.IsKnownValue(spilledAns) {
		t.Fatalf("spilled response answer %s missed after hydration", spilledAns)
	}
	if !m.HasSpilledResponse() || m.Spec.HTTPResp != nil {
		t.Fatal("hydrating a ShallowCopy mutated the resident spilled mock in place")
	}

	// Failing hydrator MUST fail closed.
	mErr := &models.Mock{
		Name: "spilled-err", Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{Method: "GET", URL: "http://svc/broken"},
		},
	}
	mErr.SetSpilled(func() (*models.HTTPResp, []models.MongoResponse, error) {
		return nil, nil, errors.New("spilled blob corrupted")
	}, 16384, [32]byte{})
	dbErr := newExactOriginDB(mErr)
	optsErr := DynamicValOptions(dbErr, recAt)
	if !optsErr.IndexIncomplete {
		t.Fatal("hydration failure must set IndexIncomplete=true")
	}
	if _, _, complete := DynamicValOriginIndex(dbErr); complete {
		t.Fatal("hydration failure must return complete=false")
	}
}

// TestOriginIndex_DeepJSONTokenNoPanic verifies that >=17-level nested JSON
// containing token keywords never panics and still tracks deep token fields.
func TestOriginIndex_DeepJSONTokenNoPanic(t *testing.T) {
	const depth = 25
	deepTok := "eyJhbGciOiJIUzI1NiJ9.deep_level_25_token.sig999"
	var sb strings.Builder
	for i := 0; i < depth; i++ {
		sb.WriteString(`{"n":`)
	}
	sb.WriteString(`{"next_token":"page_cursor_123456","access_token":"` + deepTok + `"}`)
	for i := 0; i < depth; i++ {
		sb.WriteByte('}')
	}

	db := newExactOriginDB(&models.Mock{
		Name: "deep-json", Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: "POST", URL: "https://auth.example.com/deep"},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: sb.String()},
		},
	})
	setIdx, _, complete := DynamicValOriginIndex(db)
	if !complete || setIdx == nil {
		t.Fatal("expected complete origin index for 25-deep JSON")
	}
	if !setIdx.FromTokenAnswer(deepTok) {
		t.Fatalf("deep level-%d access_token was not tracked in FromTokenAnswer", depth)
	}
	if setIdx.FromTokenAnswer("page_cursor_123456") {
		t.Fatal("pagination next_token must NOT be tracked as FromTokenAnswer")
	}
}

type typedNilStringer struct{ s string }

func (t *typedNilStringer) String() string { return t.s }

// TestOriginIndex_TypedNilTimeAndTimestampNonPoisoning verifies:
//  1. (*time.Time)(nil), &time.Time{}, and typed-nil fmt.Stringer never panic
//     and never poison KnownSet with recorded timestamps.
//  2. HTTP Date/Expires/Last-Modified response headers and SQL date/datetime
//     strings never enter FromOutside, so dynamicval.MatchHeader("Date", ...)
//     and dynamicval.MatchTimestamp("2026-12-23", "2026-12-24", opts) pass.
func TestOriginIndex_TypedNilTimeAndTimestampNonPoisoning(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)
	var nilTimePtr *time.Time
	var nilStrPtr *typedNilStringer
	nonNilTime := recAt

	db := newExactOriginDB(
		&models.Mock{
			Name: "http-date-hdr", Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{Method: "GET", URL: "http://svc/time"},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header: map[string]string{
						"Date":          "Wed, 23 Dec 2026 10:00:00 GMT",
						"Expires":       "Thu, 24 Dec 2026 10:00:00 GMT",
						"Last-Modified": "Tue, 22 Dec 2026 09:00:00 GMT",
						"X-Real-ID":     "550e8400-e29b-41d4-a716-446655447201",
					},
					Body: `{"ok":true}`,
				},
			},
		},
		&models.Mock{
			Name: "pg3-dates-and-nils", Kind: models.PostgresV3,
			Spec: models.MockSpec{
				PostgresV3: &models.PostgresV3Spec{
					Query: &models.PostgresV3QuerySpec{
						SQLNormalized: "SELECT created_at, day, flag FROM events",
						Response: &models.PostgresV3Response{
							Rows: []models.PostgresV3Cells{
								{
									{Value: nilTimePtr},
									{Value: &nonNilTime},
									{Value: nilStrPtr},
									{Value: "2026-12-23"},
									{Value: "2026-12-23 10:00:00"},
									{Value: "1"},
									{Value: "550e8400-e29b-41d4-a716-446655447202"},
								},
							},
						},
					},
				},
			},
		},
	)
	db.appClock = func(time.Time) (time.Time, bool) { return liveNow, true }

	opts := DynamicValOptions(db, recAt)
	if !opts.IsKnownValue("550e8400-e29b-41d4-a716-446655447201") || !opts.IsKnownValue("550e8400-e29b-41d4-a716-446655447202") {
		t.Fatal("real header/SQL answer UUIDs must remain in FromOutside")
	}
	for _, poisoned := range []string{
		"Wed, 23 Dec 2026 10:00:00 GMT",
		"2026-12-23",
		"2026-12-23 10:00:00",
		nonNilTime.String(),
		"1",
	} {
		if opts.IsKnownValue(poisoned) {
			t.Fatalf("timestamp/short scalar %q poisoned FromOutside!", poisoned)
		}
	}
	if _, ok := dynamicval.MatchHeader("Date", "Wed, 23 Dec 2026 10:00:00 GMT", "Thu, 24 Dec 2026 11:00:00 GMT", opts); !ok {
		t.Fatal("dynamicval.MatchHeader(\"Date\", ...) failed — response Date header poisoned KnownSet")
	}
	if !dynamicval.MatchTimestamp("2026-12-23", "2026-12-24", opts) {
		t.Fatal("dynamicval.MatchTimestamp(\"2026-12-23\", \"2026-12-24\", opts) failed — SQL plain date poisoned KnownSet")
	}
}

// TestOriginIndex_JSONUnicodeEscapeFormAndPayloadFallback verifies \u0022
// JSON escapes, HTTPReq.Form (Values + FileContents), and MySQL/PostgresV2
// response Payload base64 fallback.
func TestOriginIndex_JSONUnicodeEscapeFormAndPayloadFallback(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	uniAns := "550e8400-e29b-41d4-a716-446655447301"
	formVal := "660e8400-e29b-41d4-a716-446655447302"
	formFile := "660e8400-e29b-41d4-a716-446655447303"
	mysqlRespPay := "550e8400-e29b-41d4-a716-446655447304"
	pg2RespPay := "550e8400-e29b-41d4-a716-446655447305"

	db := newExactOriginDB(
		&models.Mock{
			Name: "http-form-and-uni", Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: "POST", URL: "http://svc/upload",
					Form: []models.FormData{{
						Key:          "doc",
						Values:       []string{formVal},
						FileContents: [][]byte{[]byte("file-id:" + formFile)},
					}},
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Body:       `{"nested":"{\u0022id\u0022:\u0022` + uniAns + `\u0022}"}`,
				},
			},
		},
		&models.Mock{
			Name: "mysql-resp-payload", Kind: models.MySQL,
			Spec: models.MockSpec{
				MySQLResponses: []mysql.Response{{
					Payload: base64.StdEncoding.EncodeToString([]byte("ROW:" + mysqlRespPay)),
				}},
			},
		},
		&models.Mock{
			Name: "pg2-resp-payload", Kind: models.Postgres,
			Spec: models.MockSpec{
				PostgresResponsesV2: []postgres.Response{{
					Payload: base64.StdEncoding.EncodeToString([]byte("ROW:" + pg2RespPay)),
				}},
			},
		},
	)

	opts := DynamicValOptions(db, recAt)
	for _, av := range []string{uniAns, mysqlRespPay, pg2RespPay} {
		if !opts.IsKnownValue(av) {
			t.Fatalf("answer value %s missed in FromOutside", av)
		}
	}
	for _, rv := range []string{formVal, formFile} {
		if opts.IsKnownValue(rv) {
			t.Fatalf("request value %s must NOT be FromOutside", rv)
		}
		if !opts.IsKnownRecordedValue(rv) {
			t.Fatalf("request value %s missed in InRecordedSet", rv)
		}
	}
}

// TestOriginIndex_CacheEpochRegressionAndRestageRace deterministically verifies
// both concurrent restaging invariants:
//  1. A lagging epoch-1 goroutine waking up after epoch 2 stored and registered
//     WhenRestaged cannot disable invalidation of epoch 2 when epoch 3 restages
//     (or when the store closes) because invalidateIfStale reads the live epoch.
//  2. A lagging epoch-1 build cannot regress c.epoch backwards from 2 to 1 even
//     after epoch 2 was already invalidated (c.built == false).
func TestOriginIndex_CacheEpochRegressionAndRestageRace(t *testing.T) {
	// 1. WhenRestaged slot overwrite cannot pin epoch 2 after epoch 3 restages.
	m1 := &models.Mock{
		Name: "m-e1", Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/e1"},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"id":"550e8400-e29b-41d4-a716-446655447401"}`},
		},
	}
	m2 := &models.Mock{
		Name: "m-e2", Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/e2"},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"id":"550e8400-e29b-41d4-a716-446655447402"}`},
		},
	}
	m3 := &models.Mock{
		Name: "m-e3", Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/e3"},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"id":"550e8400-e29b-41d4-a716-446655447403"}`},
		},
	}

	db := newExactOriginDB(m1)
	c := &dynamicValSetCache{}
	if _, ok := c.getOrBuild(db); !ok {
		t.Fatal("epoch 1 build failed")
	}
	// Advance to epoch 2 and build.
	db.restage(m2)
	if _, ok := c.getOrBuild(db); !ok {
		t.Fatal("epoch 2 build failed")
	}
	// Simulate a lagging epoch-1 goroutine overwriting the single WhenRestaged
	// slot AFTER epoch 2 already registered its callback.
	WhenRestaged(db, dynamicValCacheSlot{}, func() {
		c.invalidateIfStale(db)
	})
	// Restage to epoch 3: epoch 2 MUST still be invalidated (never pinned).
	db.restage(m3)
	c.mu.Lock()
	if c.built || c.known != nil {
		c.mu.Unlock()
		t.Fatal("WhenRestaged slot overwrite pinned epoch 2 KnownSet after epoch 3 restaging")
	}
	c.mu.Unlock()

	// 2. Backwards c.epoch regression prevented even when c.built == false.
	// Simulate c having previously cached epoch 2 and then invalidated it
	// (c.epoch == 2, c.built == false), while a lagging epoch-1 goroutine tries
	// to store epoch 1.
	dbLag := newExactOriginDB(m1)
	c2 := &dynamicValSetCache{epoch: 2, built: false}
	if _, ok := c2.getOrBuild(dbLag); !ok {
		t.Fatal("expected lagging epoch 1 build to return its own built set")
	}
	c2.mu.Lock()
	gotEpoch, gotBuilt := c2.epoch, c2.built
	c2.mu.Unlock()
	if gotEpoch != 2 || gotBuilt {
		t.Fatalf("lagging epoch-1 build regressed cache backwards: epoch=%d built=%v (want epoch=2 built=false)", gotEpoch, gotBuilt)
	}

	// 3. A mid-epoch window slide (letDerivedGo without bumping epoch)
	// MUST keep the cached KnownSet alive AND re-arm WhenRestaged so that a
	// subsequent BaseTime restage immediately releases c.known without waiting
	// for another DynamicValOptions lookup.
	dbSlide := newExactOriginDB(m1)
	c3 := &dynamicValSetCache{}
	if _, ok := c3.getOrBuild(dbSlide); !ok {
		t.Fatal("slide epoch 1 build failed")
	}
	dbSlide.slideWindow()
	c3.mu.Lock()
	if !c3.built || c3.known == nil {
		c3.mu.Unlock()
		t.Fatal("mid-epoch window slide must preserve valid cached KnownSet")
	}
	c3.mu.Unlock()
	// Now advance epoch via restage WITHOUT calling getOrBuild: the re-armed
	// callback MUST have released the cached KnownSet immediately.
	dbSlide.restage(m2)
	c3.mu.Lock()
	if c3.built || c3.known != nil {
		c3.mu.Unlock()
		t.Fatal("mid-epoch window slide dropped WhenRestaged re-arm; epoch-1 KnownSet leaked after restage")
	}
	c3.mu.Unlock()
}

// TestOriginIndex_CredentialRotationRefusesInboundAndAllowsBareSetCookie verifies:
//  1. IsCredentialRotation refuses when the live credential originated from the
//     inbound test request (prevents replaying a different user's inbound token
//     as if it were a fresh token-endpoint rotation).
//  2. Bare `Set-Cookie: session=<tok>` (without `; Path=/`) still registers
//     same-endpoint rotation for `Cookie: session=<tok>` via MatchHeader while
//     refusing cross-endpoint or inbound cookie swaps.
func TestOriginIndex_CredentialRotationRefusesInboundAndAllowsBareSetCookie(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	tokRec := "kX9fQ2LmB7tRw3Zp8aBcDeFg11"
	tokSameEP := "dBjftJeZ4CVPmB92mNpQrStU22"
	tokOtherEP := "zM4vN8cX2bL9qW7eR5tY1uIo33"

	db := newExactOriginDB(
		&models.Mock{
			Name: "login-1", Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{Method: "POST", URL: "https://auth.example.com/login"},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Set-Cookie": "session=" + tokRec},
				},
			},
		},
		&models.Mock{
			Name: "login-2", Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{Method: "POST", URL: "https://auth.example.com/login"},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Set-Cookie": "session=" + tokSameEP},
				},
			},
		},
		&models.Mock{
			Name: "other-ep", Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{Method: "POST", URL: "https://admin.example.com/impersonate"},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Set-Cookie": "session=" + tokOtherEP},
				},
			},
		},
	)
	db.appClock = func(time.Time) (time.Time, bool) { return now, true }

	// Same-endpoint bare Set-Cookie rotation works through MatchHeader("Cookie", ...).
	opts := DynamicValOptions(db, recAt)
	if !opts.IsKnownValue(tokRec) || !opts.IsKnownValue("session="+tokRec) {
		t.Fatal("expected bare Set-Cookie token and kv pair to be indexed as FromOutside")
	}
	if _, ok := dynamicval.MatchHeader("Cookie", "session="+tokRec, "session="+tokSameEP, opts); !ok {
		t.Fatal("same-endpoint bare Set-Cookie rotation must pass Cookie header match")
	}
	if _, ok := dynamicval.MatchHeader("Cookie", "session="+tokRec, "session="+tokOtherEP, opts); ok {
		t.Fatal("cross-endpoint Set-Cookie swap must be refused")
	}

	// If the live token ALSO came from the current inbound request, rotation
	// MUST be refused (attacker/other-user inbound token must never look rotated).
	inb := dynamicval.NewKnownSet()
	inb.AddInbound(tokSameEP)
	inb.AddInbound("session=" + tokSameEP)
	inb.Freeze()
	db.inbound = inb

	optsWithInbound := DynamicValOptions(db, recAt)
	if optsWithInbound.IsCredentialRotation(tokRec, tokSameEP) {
		t.Fatal("IsCredentialRotation must refuse live credential present in inboundIdx")
	}
	if _, ok := dynamicval.MatchHeader("Cookie", "session="+tokRec, "session="+tokSameEP, optsWithInbound); ok {
		t.Fatal("Cookie header match must refuse live token originating from inbound request")
	}
}

// TestOriginIndex_SameMockEchoAndCompressedResponseFailClosed verifies:
//  1. A dependency echoing an app-minted UUID, X-Request-Id, Idempotency-Key,
//     or Postgres INSERT ... RETURNING value back in THAT SAME mock's response
//     does NOT stamp FromOutside=true (so Request #1 and subsequent requests
//     pass while DB-minted SELECT/RETURNING columns stay FromOutside=true).
//  2. A value introduced from outside by an earlier mock's response stays
//     FromOutside=true even if a later mock echoes it in both request and
//     response.
//  3. A recorded HTTP response with BodyUndecoded=true and non-identity
//     Content-Encoding fails closed (complete=false).
func TestOriginIndex_SameMockEchoAndCompressedResponseFailClosed(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	appOrderUUID := "a3f8c21e-9b4d-4e7a-8c1f-2d6e9a0b4c11"
	appReqID := "b4f9d32f-8a3c-4f6b-9d2e-3e7f0b1c5d22"
	appIdemKey := "c5a0e43a-7b2d-4e5c-a13f-4f8a1c2d6e33"
	pgClientUUID := "d6b1f54b-6c1e-4d4d-b24a-5a9b2d3e7f44"
	pgServerRowID := "e7c2a65c-5d0f-4c3e-835b-6bac3e4f8a55"
	dbSelectUUID := "f8d3b76d-4e90-4b2f-946c-7cbd4f5a9b66"

	liveOrderUUID := "1a4f7c2b-9e3d-4b8a-8c5f-2e7a9b0c4d11"
	liveReqID := "2b5e8d3c-af4e-4c9b-9d6a-3f8b0c1d5e22"
	liveIdemKey := "3c6f9e4d-b05f-4dac-ae7b-409c1d2e6f33"
	livePGUUID := "4d7a0f5e-c16a-4ebd-bf8c-51ad2e3f7044"
	liveSwapUUID := "5e8b106f-d27b-4fce-809d-62be3f408155"

	db := newExactOriginDB(
		// Mock 1: HTTP POST echoing app-minted order UUID + X-Request-Id + Idempotency-Key.
		&models.Mock{
			Name: "http-post-echo", Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: "POST", URL: "http://svc/orders",
					Header: map[string]string{
						"X-Request-Id":    appReqID,
						"Idempotency-Key": appIdemKey,
					},
					Body: `{"id":"` + appOrderUUID + `","item":"widget"}`,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 201,
					Header: map[string]string{
						"X-Request-Id":    appReqID,
						"Idempotency-Key": appIdemKey,
					},
					Body: `{"id":"` + appOrderUUID + `","status":"created"}`,
				},
			},
		},
		// Mock 2: Postgres INSERT ... RETURNING id, uuid (echoes client uuid, mints server row id).
		&models.Mock{
			Name: "pg-insert-returning", Kind: models.PostgresV3,
			Spec: models.MockSpec{
				PostgresV3: &models.PostgresV3Spec{
					Query: &models.PostgresV3QuerySpec{
						SQLNormalized: "INSERT INTO lists (uuid, name) VALUES ($1, $2) RETURNING id, uuid",
						BindValues:    models.PostgresV3Cells{{Value: pgClientUUID}, {Value: "news"}},
						Response: &models.PostgresV3Response{
							Rows: []models.PostgresV3Cells{
								{{Value: pgServerRowID}, {Value: pgClientUUID}},
							},
						},
					},
				},
			},
		},
		// Mock 3: DB SELECT introducing dbSelectUUID from outside.
		&models.Mock{
			Name: "pg-select-outside", Kind: models.PostgresV3,
			Spec: models.MockSpec{
				PostgresV3: &models.PostgresV3Spec{
					Query: &models.PostgresV3QuerySpec{
						SQLNormalized: "SELECT id FROM accounts WHERE id = 1",
						Response: &models.PostgresV3Response{
							Rows: []models.PostgresV3Cells{{{Value: dbSelectUUID}}},
						},
					},
				},
			},
		},
		// Mock 4: Later HTTP call echoing dbSelectUUID in BOTH request and response.
		&models.Mock{
			Name: "http-echo-outside", Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: "POST", URL: "http://svc/audit", Body: `{"acct":"` + dbSelectUUID + `"}`},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"acct":"` + dbSelectUUID + `"}`},
			},
		},
	)
	db.appClock = func(time.Time) (time.Time, bool) { return now, true }

	opts := DynamicValOptions(db, recAt)
	// Echoed app-minted values MUST NOT be marked FromOutside -> allowed to change.
	for _, tc := range []struct {
		name, rec, live string
		hdr             string
	}{
		{"POST->201 echoed UUID", appOrderUUID, liveOrderUUID, ""},
		{"echoed X-Request-Id", appReqID, liveReqID, "X-Request-Id"},
		{"echoed Idempotency-Key", appIdemKey, liveIdemKey, "Idempotency-Key"},
		{"PG INSERT RETURNING client UUID", pgClientUUID, livePGUUID, ""},
	} {
		if opts.IsKnownValue(tc.rec) {
			t.Fatalf("%s: echoed app-minted %s wrongly marked FromOutside=true", tc.name, tc.rec)
		}
		if !opts.IsKnownRecordedValue(tc.rec) {
			t.Fatalf("%s: %s missing from InRecordedSet", tc.name, tc.rec)
		}
		var ok bool
		if tc.hdr != "" {
			_, ok = dynamicval.MatchHeader(tc.hdr, tc.rec, tc.live, opts)
		} else {
			_, ok = dynamicval.MatchValue(tc.rec, tc.live, opts)
		}
		if !ok {
			t.Fatalf("%s: fresh live value refused on echoed app-minted value", tc.name)
		}
	}

	// Server-minted RETURNING id and earlier DB SELECT UUID (even when later
	// echoed) MUST stay FromOutside=true and refuse changes.
	for _, outsideVal := range []string{pgServerRowID, dbSelectUUID} {
		if !opts.IsKnownValue(outsideVal) {
			t.Fatalf("external server value %s lost FromOutside=true", outsideVal)
		}
		if _, ok := dynamicval.MatchValue(outsideVal, liveSwapUUID, opts); ok {
			t.Fatalf("external server value %s allowed to swap!", outsideVal)
		}
	}

	// Compressed undecoded HTTP response skips ONLY that body (does NOT disable
	// the whole set's index): DynamicValOriginIndex reports complete=false while
	// still returning the built setIdx, and DynamicValOptions keeps indexing
	// remaining mocks + reports the skipped mock in opts.SkippedBodies.
	otherUUID := "66aa77bb-88cc-4dde-8ff0-112233445566"
	otherMock := &models.Mock{
		Name: "http-healthy-peer", Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/healthy"},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"peer_id":"` + otherUUID + `"}`},
		},
	}
	dbGzip := newExactOriginDB(
		&models.Mock{
			Name: "http-gzip-undecoded", Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{Method: "GET", URL: "http://svc/compressed"},
				HTTPResp: &models.HTTPResp{
					StatusCode:    200,
					Header:        map[string]string{"Content-Encoding": "gzip"},
					BodyRaw:       []byte{0x1f, 0x8b, 0x08, 0x00, 0x01, 0x02},
					BodyUndecoded: true,
				},
			},
		},
		otherMock,
	)
	if setIdx, _, complete := DynamicValOriginIndex(dbGzip); complete || setIdx == nil {
		t.Fatalf("compressed BodyUndecoded HTTP response must return setIdx!=nil and complete=false, got setIdx=%v complete=%v", setIdx != nil, complete)
	}
	gzipOpts := DynamicValOptions(dbGzip, recAt)
	if gzipOpts.IndexIncomplete {
		t.Fatal("single unreadable body must NOT set IndexIncomplete=true for the whole set")
	}
	if len(gzipOpts.SkippedBodies) != 1 || gzipOpts.SkippedBodies[0] != "http-gzip-undecoded" {
		t.Fatalf("expected SkippedBodies=[http-gzip-undecoded], got %v", gzipOpts.SkippedBodies)
	}
	if !gzipOpts.IsKnownValue(otherUUID) {
		t.Fatalf("healthy peer mock UUID %s must stay indexed when another mock has a gzip body", otherUUID)
	}
	if gzipOpts.IsKnownValue(liveOrderUUID) {
		t.Fatal("unseen UUID must NOT be marked known just because another mock's body was gzip-skipped")
	}

	// BodySkipped HTTP response, BodyRef HTTP request, and compressed
	// BodyUndecoded HTTP request all leave out ONLY that single body, report it
	// in SkippedBodies, and return complete=false from DynamicValOriginIndex.
	for _, tc := range []struct {
		name string
		mock *models.Mock
	}{
		{
			name: "resp.BodySkipped",
			mock: &models.Mock{
				Name: "http-body-skipped", Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/huge"},
					HTTPResp: &models.HTTPResp{StatusCode: 200, BodySkipped: true, BodySize: 2 << 20},
				},
			},
		},
		{
			name: "req.BodyRef",
			mock: &models.Mock{
				Name: "http-req-bodyref", Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq:  &models.HTTPReq{Method: "POST", URL: "http://svc/upload", BodyRef: models.BodyRef{Path: "assets/req-1.bin", Size: 2 << 20}},
					HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
				},
			},
		},
		{
			name: "req.BodyUndecoded+gzip",
			mock: &models.Mock{
				Name: "http-req-gzip", Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{
						Method: "POST", URL: "http://svc/gzip",
						Header:        map[string]string{"Content-Encoding": "gzip"},
						BodyRaw:       []byte{0x1f, 0x8b, 0x08, 0x00},
						BodyUndecoded: true,
					},
					HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
				},
			},
		},
	} {
		dbSkip := newExactOriginDB(tc.mock, otherMock)
		if setIdx, _, complete := DynamicValOriginIndex(dbSkip); complete || setIdx == nil {
			t.Fatalf("%s must return setIdx!=nil and complete=false, got setIdx=%v complete=%v", tc.name, setIdx != nil, complete)
		}
		o := DynamicValOptions(dbSkip, recAt)
		if o.IndexIncomplete {
			t.Fatalf("%s must NOT mark IndexIncomplete=true for the whole set", tc.name)
		}
		if len(o.SkippedBodies) != 1 || o.SkippedBodies[0] != tc.mock.Name {
			t.Fatalf("%s: expected SkippedBodies=[%s], got %v", tc.name, tc.mock.Name, o.SkippedBodies)
		}
		if !o.IsKnownValue(otherUUID) {
			t.Fatalf("%s: healthy peer mock UUID must stay indexed", tc.name)
		}
	}

	// StreamBody HTTP response chunks must be indexed as FromOutside == true.
	streamUUID := "77aa88bb-99cc-4dde-8ff0-112233445566"
	dbStream := newExactOriginDB(&models.Mock{
		Name: "http-stream-resp", Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{Method: "GET", URL: "http://svc/events"},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				StreamBody: []models.HTTPStreamChunk{{
					Data: []models.HTTPStreamDataField{{Key: "data", Value: `{"event_id":"` + streamUUID + `"}`}},
				}},
			},
		},
	})
	if !DynamicValOptions(dbStream, recAt).IsKnownValue(streamUUID) {
		t.Fatalf("StreamBody chunk UUID %s must be indexed as FromOutside=true", streamUUID)
	}
}

// TestOriginIndex_TimeOrder_PostThenGetAndGetThenPost_HTTP_SQL_Mongo verifies
// Point 2 across HTTP, SQL (PostgresV3 & MySQL), and MongoDB:
//   - Test 1 POST/INSERT/insertOne mints U1 at t=1; Test 2 GET/SELECT/find
//     returns a list containing U1 at t=2 -> FromOutside(U1)==false while
//     InRecordedSet(U1)==true (even when visited out of timestamp order!).
//   - Reverse order: GET/SELECT/find returns U2 at t=1; POST/INSERT/insertOne
//     sends U2 at t=2 -> FromOutside(U2)==true!
func TestOriginIndex_TimeOrder_PostThenGetAndGetThenPost_HTTP_SQL_Mongo(t *testing.T) {
	t1 := time.Date(2026, 12, 23, 10, 0, 1, 0, time.UTC)
	t2 := time.Date(2026, 12, 23, 10, 0, 5, 0, time.UTC)
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	u1 := "a3f8c21e-9b4d-4e7a-8c1f-2d6e9a0b4c01"
	u1Live := "f1e4a8c3-6d29-4b5e-a07c-8e3f2b19d460"
	u2 := "b4f9d32f-8a3c-4f6b-9d2e-3e7f0b1c5d02"
	u2Live := "4c9a1e72-8f3b-4d61-92e5-3a7c0f8b6d19"

	cases := []struct {
		name  string
		mocks []*models.Mock
	}{
		{
			name: "HTTP (POST t1 -> GET list t2, and GET t1 -> POST t2, visited out of order)",
			mocks: []*models.Mock{
				// Visited FIRST even though recorded LATER (t2): GET /orders lists U1, POST /pay sends U2.
				{
					Name: "http-t2-get-list", Kind: models.HTTP,
					Spec: models.MockSpec{
						ReqTimestampMock: t2, ResTimestampMock: t2.Add(5 * time.Millisecond),
						HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/orders"},
						HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"orders":[{"id":"` + u1 + `"}]}`},
					},
				},
				{
					Name: "http-t2-post-u2", Kind: models.HTTP,
					Spec: models.MockSpec{
						ReqTimestampMock: t2, ResTimestampMock: t2.Add(5 * time.Millisecond),
						HTTPReq:  &models.HTTPReq{Method: "POST", URL: "http://svc/pay", Body: `{"acct":"` + u2 + `"}`},
						HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
					},
				},
				// Recorded EARLIER (t1): POST /orders mints U1; GET /accounts returns U2.
				{
					Name: "http-t1-post-u1", Kind: models.HTTP,
					Spec: models.MockSpec{
						ReqTimestampMock: t1, ResTimestampMock: t1.Add(5 * time.Millisecond),
						HTTPReq:  &models.HTTPReq{Method: "POST", URL: "http://svc/orders", Body: `{"id":"` + u1 + `"}`},
						HTTPResp: &models.HTTPResp{StatusCode: 201, Body: `{"id":"` + u1 + `"}`},
					},
				},
				{
					Name: "http-t1-get-u2", Kind: models.HTTP,
					Spec: models.MockSpec{
						ReqTimestampMock: t1, ResTimestampMock: t1.Add(5 * time.Millisecond),
						HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/accounts"},
						HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"acct":"` + u2 + `"}`},
					},
				},
			},
		},
		{
			name: "SQL PostgresV3 (INSERT t1 -> SELECT list t2, and SELECT t1 -> INSERT t2)",
			mocks: []*models.Mock{
				{
					Name: "pg-t2-select-list", Kind: models.PostgresV3,
					Spec: models.MockSpec{
						ReqTimestampMock: t2, ResTimestampMock: t2.Add(2 * time.Millisecond),
						PostgresV3: &models.PostgresV3Spec{
							Query: &models.PostgresV3QuerySpec{
								SQLNormalized: "SELECT id FROM orders",
								Response: &models.PostgresV3Response{
									Rows: []models.PostgresV3Cells{{{Value: u1}}},
								},
							},
						},
					},
				},
				{
					Name: "pg-t2-insert-u2", Kind: models.PostgresV3,
					Spec: models.MockSpec{
						ReqTimestampMock: t2, ResTimestampMock: t2.Add(2 * time.Millisecond),
						PostgresV3: &models.PostgresV3Spec{
							Query: &models.PostgresV3QuerySpec{
								SQLNormalized: "INSERT INTO audit (acct_id) VALUES ($1)",
								BindValues:    models.PostgresV3Cells{{Value: u2}},
								Response:      &models.PostgresV3Response{CommandComplete: "INSERT 0 1"},
							},
						},
					},
				},
				{
					Name: "pg-t1-insert-u1", Kind: models.PostgresV3,
					Spec: models.MockSpec{
						ReqTimestampMock: t1, ResTimestampMock: t1.Add(2 * time.Millisecond),
						PostgresV3: &models.PostgresV3Spec{
							Query: &models.PostgresV3QuerySpec{
								SQLNormalized: "INSERT INTO orders (id) VALUES ($1)",
								BindValues:    models.PostgresV3Cells{{Value: u1}},
								Response:      &models.PostgresV3Response{CommandComplete: "INSERT 0 1"},
							},
						},
					},
				},
				{
					Name: "pg-t1-select-u2", Kind: models.PostgresV3,
					Spec: models.MockSpec{
						ReqTimestampMock: t1, ResTimestampMock: t1.Add(2 * time.Millisecond),
						PostgresV3: &models.PostgresV3Spec{
							Query: &models.PostgresV3QuerySpec{
								SQLNormalized: "SELECT id FROM accounts LIMIT 1",
								Response: &models.PostgresV3Response{
									Rows: []models.PostgresV3Cells{{{Value: u2}}},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "SQL MySQL (INSERT t1 -> SELECT list t2, and SELECT t1 -> INSERT t2)",
			mocks: []*models.Mock{
				{
					Name: "mysql-t1-insert-u1", Kind: models.MySQL,
					Spec: models.MockSpec{
						ReqTimestampMock: t1, ResTimestampMock: t1.Add(2 * time.Millisecond),
						MySQLRequests: []mysql.Request{{
							PacketBundle: mysql.PacketBundle{
								Message: &mysql.QueryPacket{Query: "INSERT INTO orders (id) VALUES ('" + u1 + "')"},
							},
						}},
						MySQLResponses: []mysql.Response{{
							PacketBundle: mysql.PacketBundle{Message: &mysql.OKPacket{AffectedRows: 1}},
						}},
					},
				},
				{
					Name: "mysql-t1-select-u2", Kind: models.MySQL,
					Spec: models.MockSpec{
						ReqTimestampMock: t1, ResTimestampMock: t1.Add(2 * time.Millisecond),
						MySQLRequests: []mysql.Request{{
							PacketBundle: mysql.PacketBundle{
								Message: &mysql.QueryPacket{Query: "SELECT id FROM accounts"},
							},
						}},
						MySQLResponses: []mysql.Response{{
							PacketBundle: mysql.PacketBundle{
								Message: &mysql.TextResultSet{
									Rows: []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Value: u2}}}},
								},
							},
						}},
					},
				},
				{
					Name: "mysql-t2-select-list", Kind: models.MySQL,
					Spec: models.MockSpec{
						ReqTimestampMock: t2, ResTimestampMock: t2.Add(2 * time.Millisecond),
						MySQLRequests: []mysql.Request{{
							PacketBundle: mysql.PacketBundle{
								Message: &mysql.QueryPacket{Query: "SELECT id FROM orders"},
							},
						}},
						MySQLResponses: []mysql.Response{{
							PacketBundle: mysql.PacketBundle{
								Message: &mysql.TextResultSet{
									Rows: []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Value: u1}}}},
								},
							},
						}},
					},
				},
				{
					Name: "mysql-t2-insert-u2", Kind: models.MySQL,
					Spec: models.MockSpec{
						ReqTimestampMock: t2, ResTimestampMock: t2.Add(2 * time.Millisecond),
						MySQLRequests: []mysql.Request{{
							PacketBundle: mysql.PacketBundle{
								Message: &mysql.QueryPacket{Query: "INSERT INTO audit (acct_id) VALUES ('" + u2 + "')"},
							},
						}},
						MySQLResponses: []mysql.Response{{
							PacketBundle: mysql.PacketBundle{Message: &mysql.OKPacket{AffectedRows: 1}},
						}},
					},
				},
			},
		},
		{
			name: "MongoDB (insertOne t1 -> find list t2, and find t1 -> insertOne t2)",
			mocks: []*models.Mock{
				{
					Name: "mongo-t2-find-list", Kind: models.Mongo,
					Spec: models.MockSpec{
						ReqTimestampMock: t2, ResTimestampMock: t2.Add(2 * time.Millisecond),
						MongoRequests: []models.MongoRequest{{
							Message: &models.MongoOpMessage{Sections: []string{`{"find":"orders","$db":"app"}`}},
						}},
						MongoResponses: []models.MongoResponse{{
							Message: &models.MongoOpMessage{Sections: []string{`{"cursor":{"firstBatch":[{"order_id":"` + u1 + `"}]},"ok":1}`}},
						}},
					},
				},
				{
					Name: "mongo-t2-insert-u2", Kind: models.Mongo,
					Spec: models.MockSpec{
						ReqTimestampMock: t2, ResTimestampMock: t2.Add(2 * time.Millisecond),
						MongoRequests: []models.MongoRequest{{
							Message: &models.MongoOpMessage{Sections: []string{`{"insert":"audit","documents":[{"acct":"` + u2 + `"}],"$db":"app"}`}},
						}},
						MongoResponses: []models.MongoResponse{{
							Message: &models.MongoOpMessage{Sections: []string{`{"n":1,"ok":1}`}},
						}},
					},
				},
				{
					Name: "mongo-t1-insert-u1", Kind: models.Mongo,
					Spec: models.MockSpec{
						ReqTimestampMock: t1, ResTimestampMock: t1.Add(2 * time.Millisecond),
						MongoRequests: []models.MongoRequest{{
							Message: &models.MongoOpMessage{Sections: []string{`{"insert":"orders","documents":[{"order_id":"` + u1 + `"}],"$db":"app"}`}},
						}},
						MongoResponses: []models.MongoResponse{{
							Message: &models.MongoOpMessage{Sections: []string{`{"n":1,"ok":1}`}},
						}},
					},
				},
				{
					Name: "mongo-t1-find-u2", Kind: models.Mongo,
					Spec: models.MockSpec{
						ReqTimestampMock: t1, ResTimestampMock: t1.Add(2 * time.Millisecond),
						MongoRequests: []models.MongoRequest{{
							Message: &models.MongoOpMessage{Sections: []string{`{"find":"accounts","$db":"app"}`}},
						}},
						MongoResponses: []models.MongoResponse{{
							Message: &models.MongoOpMessage{Sections: []string{`{"cursor":{"firstBatch":[{"acct":"` + u2 + `"}]},"ok":1}`}},
						}},
					},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := newExactOriginDB(tc.mocks...)
			db.appClock = func(time.Time) (time.Time, bool) { return now, true }
			opts := DynamicValOptions(db, t1)
			if opts.IndexIncomplete {
				t.Fatal("expected complete origin index")
			}
			if opts.IsKnownValue(u1) {
				t.Fatalf("U1 minted at t1 then listed at t2 must have FromOutside=false")
			}
			if !opts.IsKnownRecordedValue(u1) {
				t.Fatalf("U1 must still have InRecordedSet=true")
			}
			if _, ok := dynamicval.MatchValue(u1, u1Live, opts); !ok {
				t.Fatalf("MatchValue refused app-minted U1 -> U1'")
			}
			if !opts.IsKnownValue(u2) {
				t.Fatalf("U2 returned at t1 before request at t2 must have FromOutside=true")
			}
			if _, ok := dynamicval.MatchValue(u2, u2Live, opts); ok {
				t.Fatalf("MatchValue allowed changing outside-origin U2 -> U2'")
			}
		})
	}
}

// TestOriginIndex_Point3_AWSChunked_SingleBodySkip_AndFailedBuildCached proves:
//  1. Content-Encoding: aws-chunked S3 upload body is decoded and indexed cleanly.
//  2. One deflate or gRPC BodySkipped body leaves out ONLY that body while
//     remaining mocks stay indexed and opts.SkippedBodies names the skipped mock.
//  3. A failed build (storage load error) is cached per set key so subsequent
//     calls do 0 rebuilds.
func TestOriginIndex_Point3_AWSChunked_SingleBodySkip_AndFailedBuildCached(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	// 1. aws-chunked S3 streaming upload (chunk headers + signatures + trailing checksum).
	s3ReqUUID := "a3f8c21e-9b4d-4e7a-8c1f-2d6e9a0b4c77"
	s3RespUUID := "b4f9d32f-8a3c-4f6b-9d2e-3e7f0b1c5d88"
	part1 := `{"upload_id":"` + s3ReqUUID + `",`
	part2 := `"bucket":"assets"}`
	awsChunkedBody := fmt.Sprintf("%x;chunk-signature=deadbeef01\r\n%s\r\n%x;chunk-signature=deadbeef02\r\n%s\r\n0;chunk-signature=deadbeef03\r\nx-amz-checksum-crc32:AAAAAA==\r\n\r\n",
		len(part1), part1, len(part2), part2)

	dbAWS := newExactOriginDB(&models.Mock{
		Name: "s3-put-chunked", Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method:        "PUT",
				URL:           "https://s3.us-east-1.amazonaws.com/assets/doc.json",
				Header:        map[string]string{"Content-Encoding": "aws-chunked"},
				BodyRaw:       []byte(awsChunkedBody),
				BodyUndecoded: true,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       `{"etag_ref":"` + s3RespUUID + `"}`,
			},
		},
	})
	if setIdx, _, complete := DynamicValOriginIndex(dbAWS); !complete || setIdx == nil {
		t.Fatalf("aws-chunked upload must build a complete index, got complete=%v setIdx=%v", complete, setIdx != nil)
	}
	awsOpts := DynamicValOptions(dbAWS, recAt)
	if awsOpts.IndexIncomplete || len(awsOpts.SkippedBodies) != 0 {
		t.Fatalf("aws-chunked must not report incomplete or skipped bodies: incomplete=%v skipped=%v", awsOpts.IndexIncomplete, awsOpts.SkippedBodies)
	}
	if !awsOpts.IsKnownRecordedValue(s3ReqUUID) {
		t.Fatalf("UUID %s inside aws-chunked upload body missed in InRecordedSet", s3ReqUUID)
	}
	if awsOpts.IsKnownValue(s3ReqUUID) {
		t.Fatalf("request-only UUID %s inside aws-chunked body must have FromOutside=false", s3ReqUUID)
	}
	if !awsOpts.IsKnownValue(s3RespUUID) {
		t.Fatalf("response UUID %s missed in FromOutside", s3RespUUID)
	}

	// 2. Single deflate body + single gRPC BodySkipped body leave out ONLY those
	// bodies while another mock's UUID still matches and SkippedBodies names both.
	goodAnsUUID := "c5a0e43a-7b2d-4e5c-a13f-4f8a1c2d6e99"
	goodReqUUID := "d6b1f54b-6c1e-4d4d-b24a-5a9b2d3e7f99"
	liveGoodReq := "2f7c9a64-1e8b-4a35-9d12-6e4b8c0f3a75"
	dbPartial := newExactOriginDB(
		&models.Mock{
			Name: "nr-deflate-post", Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method:        "POST",
					URL:           "https://collector.newrelic.com/ingest",
					Header:        map[string]string{"Content-Encoding": "deflate"},
					BodyRaw:       []byte{0x78, 0x9c, 0x03, 0x00, 0x00, 0x00, 0x00, 0x01},
					BodyUndecoded: true,
				},
				HTTPResp: &models.HTTPResp{StatusCode: 202, Body: `{"accepted":true}`},
			},
		},
		&models.Mock{
			Name: "grpc-huge-stream", Kind: models.GRPC_EXPORT,
			Spec: models.MockSpec{
				GRPCReq:  &models.GrpcReq{Headers: models.GrpcHeaders{PseudoHeaders: map[string]string{":path": "/svc.Files/Download"}}},
				GRPCResp: &models.GrpcResp{BodySkipped: true, BodySize: 5 << 20},
			},
		},
		&models.Mock{
			Name: "orders-create", Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: "POST", URL: "http://svc/orders", Body: `{"client_id":"` + goodReqUUID + `"}`},
				HTTPResp: &models.HTTPResp{StatusCode: 201, Body: `{"server_id":"` + goodAnsUUID + `"}`},
			},
		},
	)
	partialOpts := DynamicValOptions(dbPartial, recAt)
	if partialOpts.IndexIncomplete {
		t.Fatal("single skipped bodies must NOT mark IndexIncomplete=true")
	}
	if len(partialOpts.SkippedBodies) != 2 || partialOpts.SkippedBodies[0] != "nr-deflate-post" || partialOpts.SkippedBodies[1] != "grpc-huge-stream" {
		t.Fatalf("unexpected SkippedBodies: %v", partialOpts.SkippedBodies)
	}
	if !partialOpts.IsKnownValue(goodAnsUUID) {
		t.Fatal("healthy mock answer UUID lost when peer mocks had skipped bodies")
	}
	if _, ok := dynamicval.MatchValue(goodReqUUID, liveGoodReq, partialOpts); !ok {
		t.Fatal("healthy mock app-minted UUID refused when peer mocks had skipped bodies")
	}

	// 3. Failed build is cached per set key so 2nd & 3rd calls do 0 rebuilds.
	dbFail := newExactOriginDB(&models.Mock{Name: "broken-disk-mock", Kind: models.HTTP})
	dbFail.loadErrAt = 1
	for i := 0; i < 5; i++ {
		o := DynamicValOptions(dbFail, recAt)
		if !o.IndexIncomplete {
			t.Fatalf("call %d: expected IndexIncomplete=true on load error", i+1)
		}
	}
	if got := dbFail.rangeCalls.Load(); got != 1 {
		t.Fatalf("failed build was NOT cached: rangeCalls=%d, want 1", got)
	}
	// Restaging to a healthy set invalidates the cached failure and succeeds.
	dbFail.loadErrAt = 0
	dbFail.restage(&models.Mock{
		Name: "recovered-mock", Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/ok"},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"id":"` + goodAnsUUID + `"}`},
		},
	})
	recOpts := DynamicValOptions(dbFail, recAt)
	if recOpts.IndexIncomplete || !recOpts.IsKnownValue(goodAnsUUID) {
		t.Fatalf("restage after cached failure did not rebuild cleanly: incomplete=%v known=%v", recOpts.IndexIncomplete, recOpts.IsKnownValue(goodAnsUUID))
	}
	if got := dbFail.rangeCalls.Load(); got != 2 {
		t.Fatalf("expected 2 total rangeCalls (1 cached fail + 1 healthy restage), got %d", got)
	}
}

// TestOriginIndex_Point6_JWT_PubSub_Binary16_MongoBinary_EmbeddedUUID_MapKeys
// verifies every Point 6 origin-indexing case end to end.
func TestOriginIndex_Point6_JWT_PubSub_Binary16_MongoBinary_EmbeddedUUID_MapKeys(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	uuidA := "a3f8c21e-9b4d-4e7a-8c1f-2d6e9a0b4c11"
	uuidB := "b4f9d32f-8a3c-4f6b-9d2e-3e7f0b1c5d22"
	uuidC := "c5a0e43a-7b2d-4e5c-a13f-4f8a1c2d6e33"
	uuidBuyer := "11223344-5566-4777-8888-99aabbccddee"
	uuidSeller := "22334455-6677-4888-9999-aabbccddeeff"
	uuidExecParam := "31323334-3536-4738-9a3b-3c3d3e3f4041"
	uuidASCIIBin := "41424344-4546-4748-494a-4b4c4d4e4f50"
	uuidPGArray := "33445566-7788-4999-aaaa-bbccddeeff00"
	uuidMongo04 := "44556677-8899-4aaa-bbbb-ccddeeff0011"
	uuidMongo03CS := "55667788-99aa-4bbb-8ccc-ddeeff001122"
	uuidMongo03JV := "66778899-aabb-4ccc-9ddd-eeff00112233"
	uuidJDK := "778899aa-bbcc-4ddd-aeee-ff0011223344"
	uuidMapKey := "8899aabb-ccdd-4eee-bfff-001122334455"

	buyerBytes := []byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x47, 0x77, 0x88, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee}
	sellerBytes := []byte{0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x48, 0x88, 0x99, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}
	execParamBytes := []byte{0x31, 0x32, 0x33, 0x34, 0x35, 0x36, 0x47, 0x38, 0x9a, 0x3b, 0x3c, 0x3d, 0x3e, 0x3f, 0x40, 0x41}
	asciiBinBytes := []byte("ABCDEFGHIJKLMNOP") // all printable ASCII in a BINARY(16) column
	pgArrElem := [16]byte{0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x49, 0x99, 0xaa, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x00}

	// Build a REAL MySQL BinaryRow using rowscols.DecodeBinaryRow so the cell
	// types are genuine recorder Go strings (not synthetic []byte/[16]byte).
	binCols := []*mysql.ColumnDefinition41{
		{Name: "buyer_id", Type: byte(mysql.FieldTypeString), Flags: mysql.BINARY_FLAG, CharacterSet: 63, ColumnLength: 16},
		{Name: "seller_id", Type: byte(mysql.FieldTypeString), Flags: mysql.BINARY_FLAG, CharacterSet: 63, ColumnLength: 16},
		{Name: "ascii_id", Type: byte(mysql.FieldTypeString), Flags: mysql.BINARY_FLAG, CharacterSet: 63, ColumnLength: 16},
	}
	rowBody := make([]byte, 0, 1+1+3*17)
	rowBody = append(rowBody, 0x00, 0x00) // OK header + 1-byte null bitmap (3 cols, no NULLs)
	rowBody = append(rowBody, 16)
	rowBody = append(rowBody, buyerBytes...)
	rowBody = append(rowBody, 16)
	rowBody = append(rowBody, sellerBytes...)
	rowBody = append(rowBody, 16)
	rowBody = append(rowBody, asciiBinBytes...)
	rawRowPkt := make([]byte, 4, 4+len(rowBody))
	rawRowPkt[0] = byte(len(rowBody))
	rawRowPkt[1] = byte(len(rowBody) >> 8)
	rawRowPkt[2] = byte(len(rowBody) >> 16)
	rawRowPkt[3] = 1
	rawRowPkt = append(rawRowPkt, rowBody...)
	decodedBinRow, _, err := rowscols.DecodeBinaryRow(context.Background(), zap.NewNop(), rawRowPkt, binCols)
	if err != nil {
		t.Fatalf("DecodeBinaryRow: %v", err)
	}
	if _, ok := decodedBinRow.Values[0].Value.(string); !ok {
		t.Fatalf("expected DecodeBinaryRow to produce Go string, got %T", decodedBinRow.Values[0].Value)
	}

	// Mongo subtype 04 (RFC 4122 big-endian).
	mongo04Raw := []byte{0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0x4a, 0xaa, 0xbb, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x00, 0x11}
	mongo04B64 := base64.StdEncoding.EncodeToString(mongo04Raw)
	// Mongo subtype 03 C# byte-swapped (bytes [0..3], [4..5], [6..7] reversed).
	mongo03CSRaw := []byte{0x88, 0x77, 0x66, 0x55, 0xaa, 0x99, 0xbb, 0x4b, 0x8c, 0xcc, 0xdd, 0xee, 0xff, 0x00, 0x11, 0x22}
	mongo03CSB64 := base64.StdEncoding.EncodeToString(mongo03CSRaw)
	// Mongo subtype 03 Java byte-swapped (MSB [0..7] reversed, LSB [8..15] reversed).
	mongo03JVRaw := []byte{0xcc, 0x4c, 0xbb, 0xaa, 0x99, 0x88, 0x77, 0x66, 0x33, 0x22, 0x11, 0x00, 0xff, 0xee, 0xdd, 0x9d}
	mongo03JVB64 := base64.StdEncoding.EncodeToString(mongo03JVRaw)

	// Inbound JWT (sub=UUID-A, tenant_id=UUID-B) + Pub/Sub push base64 JSON (order_id=UUID-C).
	jwtHdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	jwtPay := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"` + uuidA + `","tenant_id":"` + uuidB + `"}`))
	pubsubB64 := base64.StdEncoding.EncodeToString([]byte(`{"order_id":"` + uuidC + `"}`))
	inb := dynamicval.NewKnownSet()
	inb.AddInboundTokensFromText("Bearer " + jwtHdr + "." + jwtPay + ".sig123456")
	inb.AddInboundTokensFromText(`{"message":{"data":"` + pubsubB64 + `"}}`)
	inb.Freeze()

	db := newExactOriginDB(
		// MySQL BINARY(16) row produced by real DecodeBinaryRow (Go string cells)
		// + COM_STMT_EXECUTE base64-encoded non-ASCII 16-byte parameter.
		&models.Mock{
			Name: "mysql-binary16", Kind: models.MySQL,
			Spec: models.MockSpec{
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Message: &mysql.StmtExecutePacket{
							StatementID: 1,
							Parameters: []mysql.Parameter{{
								Type:  uint16(mysql.FieldTypeString),
								Value: base64.StdEncoding.EncodeToString(execParamBytes),
							}},
						},
					},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Message: &mysql.BinaryProtocolResultSet{
							Columns: binCols,
							Rows:    []*mysql.BinaryRow{decodedBinRow},
						},
					},
				}},
			},
		},
		// Postgres uuid[] ([][16]byte) + map key UUID.
		&models.Mock{
			Name: "pg-uuid-array-and-mapkey", Kind: models.PostgresV3,
			Spec: models.MockSpec{
				PostgresV3: &models.PostgresV3Spec{
					Query: &models.PostgresV3QuerySpec{
						SQLNormalized: "SELECT ids, meta FROM docs",
						Response: &models.PostgresV3Response{
							Rows: []models.PostgresV3Cells{
								{
									{Value: [][16]byte{pgArrElem}},
									{Value: map[string]interface{}{uuidMapKey: "active"}},
								},
							},
						},
					},
				},
			},
		},
		// Mongo $binary subtype 04 (v2) + subtype 03 C# (v2) + subtype 03 Java (v1 $type).
		&models.Mock{
			Name: "mongo-binary-uuids", Kind: models.Mongo,
			Spec: models.MockSpec{
				MongoRequests: []models.MongoRequest{{
					Message: &models.MongoOpMessage{Sections: []string{`{"find":"wallets","$db":"app"}`}},
				}},
				MongoResponses: []models.MongoResponse{{
					Message: &models.MongoOpMessage{
						Sections: []string{
							`{ SectionSingle msg: {"cursor":{"firstBatch":[` +
								`{"id4":{"$binary":{"base64":"` + mongo04B64 + `","subType":"04"}}},` +
								`{"id3cs":{"$binary":{"base64":"` + mongo03CSB64 + `","subType":"03"}}},` +
								`{"id3jv":{"$binary":"` + mongo03JVB64 + `","$type":"03"}}` +
								`]},"ok":1} }`,
						},
					},
				}},
			},
		},
		// Redis / Generic binary frame carrying JDK-serialised length-prefixed $<uuid>.
		&models.Mock{
			Name: "redis-jdk-uuid", Kind: models.REDIS,
			Spec: models.MockSpec{
				GenericResponses: []models.Payload{{
					Message: []models.OutputBinary{{
						Type: "binary",
						Data: base64.StdEncoding.EncodeToString([]byte("\xac\xed\x00\x05t\x00$" + uuidJDK)),
					}},
				}},
			},
		},
	)
	db.inbound = inb

	opts := DynamicValOptions(db, recAt)
	if opts.IndexIncomplete {
		t.Fatal("expected complete origin index")
	}

	mustBeOutside := []struct {
		label, val string
	}{
		{"inbound JWT sub", uuidA},
		{"inbound JWT tenant_id", uuidB},
		{"Pub/Sub base64 JSON order_id", uuidC},
		{"MySQL BINARY(16) DecodeBinaryRow string buyer", uuidBuyer},
		{"MySQL BINARY(16) DecodeBinaryRow string seller", uuidSeller},
		{"MySQL BINARY(16) all-ASCII printable binary column", uuidASCIIBin},
		{"Postgres uuid[] [][16]byte", uuidPGArray},
		{"Mongo $binary subtype 04", uuidMongo04},
		{"Mongo $binary subtype 03 C# byte-swapped", uuidMongo03CS},
		{"Mongo $binary subtype 03 Java byte-swapped (v1 $type)", uuidMongo03JV},
		{"JDK length-prefixed $<uuid>", uuidJDK},
		{"map key UUID", uuidMapKey},
	}
	for _, item := range mustBeOutside {
		if !opts.IsKnownValue(item.val) {
			t.Fatalf("%s (%s) missed in FromOutside", item.label, item.val)
		}
	}
	if !opts.IsKnownRecordedValue(uuidExecParam) {
		t.Fatalf("MySQL EXECUTE base64 BINARY(16) parameter (%s) missed in InRecordedSet", uuidExecParam)
	}

	// Swaps must all be refused as VerdictDifferent.
	if v, _, _ := dynamicval.MatchValueVerdict(uuidB, uuidA, opts); v != dynamicval.VerdictDifferent {
		t.Fatalf("swapping inbound JWT tenant_id for sub must return VerdictDifferent, got %s", v)
	}
	if v, _, _ := dynamicval.MatchValueVerdict(uuidBuyer, uuidSeller, opts); v != dynamicval.VerdictDifferent {
		t.Fatalf("swapping MySQL BINARY(16) buyer for seller must return VerdictDifferent, got %s", v)
	}
	if v, _, _ := dynamicval.MatchValueVerdict(uuidMongo04, uuidMongo03CS, opts); v != dynamicval.VerdictDifferent {
		t.Fatalf("swapping Mongo $binary subtype 04 for subtype 03 UUID must return VerdictDifferent, got %s", v)
	}
	if v, _, _ := dynamicval.MatchValueVerdict("99999999-8888-4777-8666-555555555555", uuidExecParam, opts); v != dynamicval.VerdictDifferent {
		t.Fatalf("swapping MySQL EXECUTE base64 BINARY(16) recorded param on live side must return VerdictDifferent, got %s", v)
	}
}

// TestOriginIndex_CreateListUse_AndStreamOverlap verifies DynamicValOptions
// wires WasAnsweredBefore so:
//   - Create -> List -> Use: Test 1 INSERT (U1 at T+1s) -> Test 2 SELECT returns
//     U1 (T+10s) -> Test 2 payment POST sends U1 (T+11s), live sends fresh U2:
//   - Test 1 INSERT (RecordedAt=T+1s) -> VerdictAppMinted
//   - Test 2 payment POST (RecordedAt=T+11s) -> VerdictUnclear (NOT AppMinted)
//   - Stream overlap: SSE stream (T+0s..T+30s) emits U_stream, HTTP call at T+5s
//     sends U_stream -> VerdictUnclear (NOT AppMinted)
//   - Same-mock echo: POST (T+0s..T+10ms) sends U_post and echoes U_post in its
//     own response -> VerdictAppMinted.
func TestOriginIndex_CreateListUse_AndStreamOverlap(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	u1 := "a3f8c21e-9b4d-4e7a-8c1f-2d6e9a0b4c11"
	u2 := "b4f9d32f-8a3c-4f6b-9d2e-3e7f0b1c5d22"
	uStream := "c5a0e43a-7b2d-4e5c-a13f-4f8a1c2d6e33"
	uPostEcho := "d6b1f54b-6c1e-4d4d-b24a-5a9b2d3e7f44"

	db := newExactOriginDB(
		// Test 1 INSERT mints U1 at T+1s.
		&models.Mock{
			Name: "t1-insert-u1", Kind: models.MySQL,
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(1 * time.Second),
				ResTimestampMock: t0.Add(1*time.Second + 5*time.Millisecond),
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{Query: "INSERT INTO orders (id) VALUES ('" + u1 + "')"}},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{Message: &mysql.OKPacket{AffectedRows: 1}},
				}},
			},
		},
		// Test 2 SELECT lists U1 at T+10s.
		&models.Mock{
			Name: "t2-select-u1", Kind: models.MySQL,
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(10 * time.Second),
				ResTimestampMock: t0.Add(10*time.Second + 5*time.Millisecond),
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{Query: "SELECT id FROM orders"}},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Message: &mysql.TextResultSet{
							Rows: []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Value: u1}}}},
						},
					},
				}},
			},
		},
		// Test 2 payment POST sends U1 at T+11s.
		&models.Mock{
			Name: "t2-pay-u1", Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(11 * time.Second),
				ResTimestampMock: t0.Add(11*time.Second + 5*time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: "POST", URL: "http://svc/pay", Body: `{"order_id":"` + u1 + `"}`},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
			},
		},
		// Open SSE stream (T+0s..T+30s) emitting U_stream.
		&models.Mock{
			Name: "sse-stream", Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: t0,
				ResTimestampMock: t0.Add(30 * time.Second),
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://svc/events"},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "text/event-stream"},
					StreamBody: []models.HTTPStreamChunk{{
						Data: []models.HTTPStreamDataField{{Key: "data", Value: `{"event_id":"` + uStream + `"}`}},
					}},
				},
			},
		},
		// Outgoing HTTP call at T+5s while SSE stream is still open, forwarding U_stream.
		&models.Mock{
			Name: "http-during-stream", Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(5 * time.Second),
				ResTimestampMock: t0.Add(5*time.Second + 5*time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: "POST", URL: "http://svc/ack", Body: `{"event_id":"` + uStream + `"}`},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
			},
		},
		// Normal POST echoing its own newly-minted ID at T+0s..T+10ms.
		&models.Mock{
			Name: "post-echo-own-id", Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: t0,
				ResTimestampMock: t0.Add(10 * time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: "POST", URL: "http://svc/items", Body: `{"id":"` + uPostEcho + `"}`},
				HTTPResp:         &models.HTTPResp{StatusCode: 201, Body: `{"id":"` + uPostEcho + `"}`},
			},
		},
	)
	db.appClock = func(time.Time) (time.Time, bool) { return now, true }

	// Parser pattern: build baseOpts ONCE with zero RecordedAt, copy per candidate.
	baseOpts := DynamicValOptions(db, time.Time{})
	if baseOpts.IndexIncomplete {
		t.Fatal("expected complete origin index")
	}

	// 1. Test 1 INSERT (T+1s) -> VerdictAppMinted.
	optsCreate := baseOpts
	optsCreate.RecordedAt = t0.Add(1 * time.Second)
	if v, k, _ := dynamicval.MatchFieldValueVerdict("id", u1, u2, optsCreate); v != dynamicval.VerdictAppMinted || k != dynamicval.KindUUID {
		t.Fatalf("Test 1 INSERT got (%s, %s), want (app_minted, uuid)", v, k)
	}

	// 2. Test 2 payment POST (T+11s, after SELECT at T+10s) -> VerdictUnclear!
	optsPay := baseOpts
	optsPay.RecordedAt = t0.Add(11 * time.Second)
	if v, k, _ := dynamicval.MatchFieldValueVerdict("order_id", u1, u2, optsPay); v != dynamicval.VerdictUnclear || k != dynamicval.KindNone {
		t.Fatalf("Create-List-Use Test 2 POST /pay got (%s, %s), want (unclear, none)", v, k)
	}
	if _, ok := dynamicval.MatchValue(u1, u2, optsPay); ok {
		t.Fatal("legacy MatchValue must return false for Create-List-Use")
	}

	// 3. HTTP call during open SSE stream (T+5s overlaps T+0s..T+30s) -> VerdictUnclear!
	optsStream := baseOpts
	optsStream.RecordedAt = t0.Add(5 * time.Second)
	if v, k, _ := dynamicval.MatchFieldValueVerdict("event_id", uStream, u2, optsStream); v != dynamicval.VerdictUnclear || k != dynamicval.KindNone {
		t.Fatalf("SSE stream overlap got (%s, %s), want (unclear, none)", v, k)
	}
	if _, ok := dynamicval.MatchValue(uStream, u2, optsStream); ok {
		t.Fatal("legacy MatchValue must return false for SSE stream overlap")
	}

	// 4. Normal POST echoing its own minted ID (T+0s..T+10ms) -> VerdictAppMinted!
	optsEcho := baseOpts
	optsEcho.RecordedAt = t0
	if v, k, _ := dynamicval.MatchFieldValueVerdict("id", uPostEcho, u2, optsEcho); v != dynamicval.VerdictAppMinted || k != dynamicval.KindUUID {
		t.Fatalf("same-mock echo POST got (%s, %s), want (app_minted, uuid)", v, k)
	}
}

type panickingOriginDB struct {
	*stubOriginDB
	started chan struct{}
	release chan struct{}
}

func (p *panickingOriginDB) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	close(p.started)
	<-p.release
	panic("simulated decoder panic")
}

// TestOriginIndex_Point7_PanicRecovery_AndScratchShrink proves:
//  1. A panic inside buildOriginIndex cleans up inFlight and wakes concurrent
//     waiters with IndexIncomplete=true (never deadlocking on <-f.done).
//  2. A huge mock exceeding maxScratchKnownSetLen (16384) shrinks scratch sets
//     so subsequent small mocks don't retain the huge backing map.
func TestOriginIndex_Point7_PanicRecovery_AndScratchShrink(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	// 1. Panic recovery wakes waiting goroutine cleanly.
	pdb := &panickingOriginDB{
		stubOriginDB: newExactOriginDB(),
		started:      make(chan struct{}),
		release:      make(chan struct{}),
	}
	var panicked atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer func() {
			if recover() != nil {
				panicked.Store(true)
			}
		}()
		_ = DynamicValOptions(pdb, recAt)
	}()
	<-pdb.started
	waiterDone := make(chan dynamicval.Options, 1)
	go func() {
		waiterDone <- DynamicValOptions(pdb, recAt)
	}()
	// Let waiter enter c.inFlight wait, then release panic.
	time.Sleep(10 * time.Millisecond)
	close(pdb.release)
	wg.Wait()
	if !panicked.Load() {
		t.Fatal("expected build goroutine to observe panic")
	}
	waiterOpts := <-waiterDone
	if !waiterOpts.IndexIncomplete {
		t.Fatal("waiter woken from panicked build must receive IndexIncomplete=true")
	}

	// 2. Giant mock (> 16384 distinct hashes) followed by a small mock builds cleanly.
	var giant strings.Builder
	giant.Grow(20000 * 14)
	giant.WriteByte('[')
	for i := 0; i < 20000; i++ {
		if i > 0 {
			giant.WriteByte(',')
		}
		fmt.Fprintf(&giant, `"tok_%07d"`, i)
	}
	giant.WriteByte(']')
	smallUUID := "550e8400-e29b-41d4-a716-446655449876"
	dbShrink := newExactOriginDB(
		&models.Mock{
			Name: "giant-20k-tokens", Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/giant"},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: giant.String()},
			},
		},
		&models.Mock{
			Name: "small-after-giant", Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/small"},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"id":"` + smallUUID + `"}`},
			},
		},
	)
	optsShrink := DynamicValOptions(dbShrink, recAt)
	if optsShrink.IndexIncomplete || !optsShrink.IsKnownValue(smallUUID) || !optsShrink.IsKnownValue("tok_0019999") {
		t.Fatalf("scratch shrink test failed: incomplete=%v small=%v giantTail=%v",
			optsShrink.IndexIncomplete, optsShrink.IsKnownValue(smallUUID), optsShrink.IsKnownValue("tok_0019999"))
	}
}

// TestOriginIndex_SameOAuthEndpointTwoTenantJWTSwapRefused verifies that when
// two tenants obtain JWTs from the same /oauth/token endpoint (so
// SameTokenAnswerOrigin is true), swapping Tenant A's JWT with Tenant B's JWT
// on a credential field is still refused (VerdictDifferent), while rotating
// Tenant A's own JWT (same sub, rotated iat/exp/jti) stays VerdictAppMinted.
func TestOriginIndex_SameOAuthEndpointTwoTenantJWTSwapRefused(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	makeJWT := func(payJSON, sig string) string {
		h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
		p := base64.RawURLEncoding.EncodeToString([]byte(payJSON))
		return h + "." + p + "." + sig
	}
	sig1 := "aBcDeFgHiJkLmNoPqRsTuVwXyZ0123456789abcdef0"
	sig2 := "zYxWvUtSrQpOnMlKjIhGfEdCbA9876543210fedcba1"
	uA := "2d8f4b1a-7c3e-4a91-8f2b-5e1c9a0d3b44"
	uB := "7f1c9e3d-4a82-4b65-9c1d-8a3f2e7b6c99"
	jwtA := makeJWT(`{"sub":"`+uA+`","iat":1735000000,"exp":1735003600,"jti":"jti-a-1"}`, sig1)
	jwtB := makeJWT(`{"sub":"`+uB+`","iat":1735000100,"exp":1735003700,"jti":"jti-b-2"}`, sig2)
	jwtARot := makeJWT(`{"sub":"`+uA+`","iat":1735000200,"exp":1735003800,"jti":"jti-a-3"}`, sig2)

	db := newExactOriginDB(
		&models.Mock{
			Name: "oauth-tenant-a", Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt.Add(-20 * time.Second),
				ResTimestampMock: recAt.Add(-19 * time.Second),
				HTTPReq:          &models.HTTPReq{Method: "POST", URL: "http://auth.svc/oauth/token"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"access_token":"` + jwtA + `"}`},
			},
		},
		&models.Mock{
			Name: "oauth-tenant-b", Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt.Add(-15 * time.Second),
				ResTimestampMock: recAt.Add(-14 * time.Second),
				HTTPReq:          &models.HTTPReq{Method: "POST", URL: "http://auth.svc/oauth/token"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"access_token":"` + jwtB + `"}`},
			},
		},
		&models.Mock{
			Name: "oauth-tenant-a-rot", Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: recAt.Add(-10 * time.Second),
				ResTimestampMock: recAt.Add(-9 * time.Second),
				HTTPReq:          &models.HTTPReq{Method: "POST", URL: "http://auth.svc/oauth/token"},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"access_token":"` + jwtARot + `"}`},
			},
		},
	)
	opts := DynamicValOptions(db, recAt)
	opts.Now = now
	if opts.IndexIncomplete {
		t.Fatal("expected complete origin index")
	}
	if opts.IsCredentialRotation == nil || !opts.IsCredentialRotation(jwtA, jwtB) {
		t.Fatal("expected jwtA and jwtB to share the same /oauth/token answer origin")
	}
	if v, k, _ := dynamicval.MatchFieldValueVerdict("access_token", jwtA, jwtB, opts); v != dynamicval.VerdictDifferent || k != dynamicval.KindNone {
		t.Fatalf("cross-tenant JWT swap from same /oauth/token got (%s, %s), want (different, none)", v, k)
	}
	if v, k, _ := dynamicval.MatchFieldValueVerdict("access_token", jwtA, jwtARot, opts); v != dynamicval.VerdictAppMinted || k != dynamicval.KindJWT {
		t.Fatalf("same-tenant JWT rotation from same /oauth/token got (%s, %s), want (app_minted, jwt)", v, k)
	}
}

func TestDynamicValOptions_HasInboundDay(t *testing.T) {
	day1 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	ksWithDate := dynamicval.NewKnownSet()
	ksWithDate.AddInbound("2026-12-25T10:00:00Z")
	ksWithDate.Freeze()

	// Complete origin index + inbound request carrying a date wires HasInboundDay.
	dbComplete := newExactOriginDB(&models.Mock{
		Name: "m-1", Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/items"},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
		},
	})
	dbComplete.inbound = ksWithDate

	opts := DynamicValOptions(dbComplete, day1)
	if opts.IndexIncomplete {
		t.Fatal("expected complete origin index")
	}
	if opts.HasInboundDay == nil {
		t.Fatal("expected HasInboundDay to be wired when inbound KnownSet has days")
	}
	if !opts.HasInboundDay(2026, 12, 25) || opts.HasInboundDay(2026, 12, 26) {
		t.Fatal("HasInboundDay did not match indexed inbound day 2026-12-25")
	}
	if !dynamicval.OutsideToInsideClockMismatchWithOptions("2026-12-24", day1, "2026-12-25", day2, opts) {
		t.Fatal("expected live inbound calendar day to be refused via wired HasInboundDay")
	}
	if dynamicval.OutsideToInsideClockMismatchWithOptions("2026-12-25", day1, "2026-12-26", day2, opts) {
		t.Fatal("expected non-inbound next-day live date to be allowed via wired HasInboundDay")
	}

	// Incomplete set index still wires HasInboundDay when inbound was readable.
	dbIncomplete := newExactOriginDB()
	dbIncomplete.whole = false
	dbIncomplete.inbound = ksWithDate

	optsInc := DynamicValOptions(dbIncomplete, day1)
	if !optsInc.IndexIncomplete {
		t.Fatal("expected IndexIncomplete=true when set index is incomplete")
	}
	if optsInc.HasInboundDay == nil || !optsInc.HasInboundDay(2026, 12, 25) || optsInc.HasInboundDay(2026, 12, 26) {
		t.Fatal("expected HasInboundDay to remain wired when set index is incomplete but inbound is readable")
	}

	// Unread inbound leaves HasInboundDay nil.
	dbUnread := newExactOriginDB()
	dbUnread.inbound = ksWithDate
	dbUnread.inboundUnread = true
	optsUnread := DynamicValOptions(dbUnread, day1)
	if !optsUnread.IndexIncomplete || optsUnread.HasInboundDay != nil {
		t.Fatalf("expected IndexIncomplete=true and nil HasInboundDay for unread inbound, got incomplete=%v hasFn=%v",
			optsUnread.IndexIncomplete, optsUnread.HasInboundDay != nil)
	}

	// Inbound without any dates leaves HasInboundDay nil.
	ksNoDates := dynamicval.NewKnownSet()
	ksNoDates.AddInbound("tenant-alpha")
	ksNoDates.Freeze()
	dbNoDates := newExactOriginDB()
	dbNoDates.inbound = ksNoDates
	optsNoDates := DynamicValOptions(dbNoDates, day1)
	if optsNoDates.HasInboundDay != nil {
		t.Fatal("expected nil HasInboundDay when inbound KnownSet has no extracted calendar days")
	}
}

func TestDynamicValOptions_ClockZonePinPerSetIsolation(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC)

	dbA := newExactOriginDB()
	optsA1 := DynamicValOptions(dbA, recAt)
	optsA1.Now = now
	if optsA1.ClockZonePin == nil {
		t.Fatal("expected DynamicValOptions to wire per-set ClockZonePin")
	}

	// Pin (+22, 0) (Docker Asia/Kolkata -> CI UTC) via first call on set A.
	optsA1.FieldName = "last_seen_at"
	if !dynamicval.MatchTimestamp("2026-12-25 15:30:00", "2026-12-26 10:00:05", optsA1) {
		t.Fatal("expected Docker->CI naive timestamp to match and pin set A")
	}
	optsA2 := DynamicValOptions(dbA, recAt)
	optsA2.Now = now
	if optsA2.ClockZonePin != optsA1.ClockZonePin {
		t.Fatal("expected same test set to share one ClockZonePin across calls")
	}
	z1, z2, pinned := optsA2.ClockZonePin.Pair()
	if !pinned || z1 != 22 || z2 != 0 {
		t.Fatalf("set A pin = (%d, %d, %v), want (22, 0, true)", z1, z2, pinned)
	}
	// Same-zone UTC->UTC (0, 0) stays allowed on the (+22, 0)-pinned set A,
	// while a conflicting cross-zone (+8, 0) pair is refused.
	optsA2.FieldName = "created_at"
	if !dynamicval.MatchTimestamp("2026-12-25 10:00:00", "2026-12-26 10:00:05", optsA2) {
		t.Fatal("expected same-zone (0, 0) naive timestamp on (+22, 0)-pinned set A to stay allowed")
	}
	if dynamicval.MatchTimestamp("2026-12-25 12:00:00", "2026-12-26 10:00:05", optsA2) {
		t.Fatal("expected conflicting cross-zone (+8, 0) naive timestamp on (+22, 0)-pinned set A to be refused")
	}

	// Restaging dbA to a new epoch resets ClockZonePin so it never leaks across sets.
	dbA.epoch++
	optsA3 := DynamicValOptions(dbA, recAt)
	if optsA3.ClockZonePin == nil || optsA3.ClockZonePin == optsA1.ClockZonePin {
		t.Fatal("expected restaging dbA to allocate a fresh ClockZonePin")
	}
	if _, _, p := optsA3.ClockZonePin.Pair(); p {
		t.Fatal("expected new test set epoch to start unpinned")
	}

	// Independent store dbB starts unpinned and is completely isolated from dbA.
	dbB := newExactOriginDB()
	optsB := DynamicValOptions(dbB, recAt)
	if optsB.ClockZonePin == nil || optsB.ClockZonePin == optsA1.ClockZonePin {
		t.Fatal("expected separate MockMemDb to have an isolated ClockZonePin")
	}
	if _, _, p := optsB.ClockZonePin.Pair(); p {
		t.Fatal("expected separate MockMemDb to start unpinned")
	}
}
