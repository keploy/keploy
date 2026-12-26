package models

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/models/postgres"
)

func pgV3SlotMock(name, team, slot string) *Mock {
	return &Mock{
		Name: name,
		Kind: PostgresV3,
		Spec: MockSpec{
			PostgresV3: &PostgresV3Spec{
				Query: &PostgresV3QuerySpec{
					SQLAstHash:    "select-slot-hash",
					SQLNormalized: "SELECT answer FROM slots WHERE team = $1 AND slot = $2",
					BindValues: PostgresV3Cells{
						{Value: team},
						{Value: slot},
					},
				},
			},
		},
	}
}

func TestEvaluateColdCacheNoiseGuard(t *testing.T) {
	t.Run("pg_other_test_answered_with_unused_own_same_shape_blocks_noise", func(t *testing.T) {
		ownMock := pgV3SlotMock("mock-1", "alice", "db")
		otherMock := pgV3SlotMock("mock-2", "alice", "cache")
		byName := map[string]*Mock{
			"mock-1": ownMock,
			"mock-2": otherMock,
		}
		got := EvaluateColdCacheNoiseGuard(ColdCacheNoiseGuardInput{
			MockStats: MockStats{
				ColdCacheCounted: true,
				ColdCacheCrossTest: []ColdCacheNotice{
					{
						Kind:        PostgresV3,
						CallShape:   "SELECT answer FROM slots WHERE team = $1 AND slot = $2",
						OwnerTest:   "get-ask-slot-read-2",
						ServingTest: "get-ask-slot-read-1",
						MockName:    "mock-2",
					},
				},
			},
			TestCaseResults: []TestResult{
				{TestCaseID: "get-ask-slot-read-1", Status: TestStatusFailed},
				{TestCaseID: "get-ask-slot-read-2", Status: TestStatusPassed},
			},
			TestOwnedMocks: map[string][]string{
				"get-ask-slot-read-1": {"mock-1"},
				"get-ask-slot-read-2": {"mock-2"},
			},
			ResolveMock: func(name string) (ColdCacheMockInfo, bool) {
				m := byName[name]
				if m == nil {
					return ColdCacheMockInfo{}, false
				}
				return ColdCacheMockInfo{Kind: m.Kind, CallKey: MockCallKey(m), Mock: m}, true
			},
		})
		findings := got["get-ask-slot-read-1"]
		if len(findings) != 1 {
			t.Fatalf("got %d findings for test-1, want 1: %+v", len(findings), got)
		}
		f := findings[0]
		if f.UnusedOwnMock != "mock-1" || f.AskedMock != "mock-2" {
			t.Fatalf("unexpected finding mocks: %+v", f)
		}
		if !strings.Contains(f.Reason, "asked for alice/cache, recorded was alice/db") {
			t.Fatalf("reason = %q, want substring %q", f.Reason, "asked for alice/cache, recorded was alice/db")
		}
	})

	t.Run("cold_cache_product_5_and_7_when_own_consumed_stays_green", func(t *testing.T) {
		ownMock := pgV3SlotMock("mock-prod-5", "shop", "5")
		otherMock := pgV3SlotMock("mock-prod-7", "shop", "7")
		byName := map[string]*Mock{
			"mock-prod-5": ownMock,
			"mock-prod-7": otherMock,
		}
		got := EvaluateColdCacheNoiseGuard(ColdCacheNoiseGuardInput{
			MockStats: MockStats{
				ColdCacheCounted: true,
				ColdCacheCrossTest: []ColdCacheNotice{
					{
						Kind:        PostgresV3,
						CallShape:   "SELECT answer FROM slots WHERE team = $1 AND slot = $2",
						OwnerTest:   "test-2",
						ServingTest: "test-1",
						MockName:    "mock-prod-7",
					},
				},
			},
			TestCaseResults: []TestResult{
				{TestCaseID: "test-1", Status: TestStatusPassed},
			},
			TestOwnedMocks: map[string][]string{
				"test-1": {"mock-prod-5"},
			},
			ConsumedByTest: map[string]map[string]struct{}{
				"test-1": {"mock-prod-5": {}},
			},
			ResolveMock: func(name string) (ColdCacheMockInfo, bool) {
				m := byName[name]
				if m == nil {
					return ColdCacheMockInfo{}, false
				}
				return ColdCacheMockInfo{Kind: m.Kind, CallKey: MockCallKey(m), Mock: m}, true
			},
		})
		if len(got) != 0 {
			t.Fatalf("expected 0 findings when own product-5 mock was consumed, got %+v", got)
		}
	})

	t.Run("different_kind_or_call_shape_unused_own_mock_does_not_block", func(t *testing.T) {
		otherMock := pgV3SlotMock("mock-2", "alice", "cache")
		unrelatedHTTP := &Mock{
			Name: "mock-http-audit",
			Kind: HTTP,
			Spec: MockSpec{
				HTTPReq: &HTTPReq{Method: Method("POST"), URL: "http://audit.local/log"},
			},
		}
		byName := map[string]*Mock{"mock-2": otherMock, "mock-http-audit": unrelatedHTTP}
		got := EvaluateColdCacheNoiseGuard(ColdCacheNoiseGuardInput{
			MockStats: MockStats{
				ColdCacheCrossTest: []ColdCacheNotice{
					{Kind: PostgresV3, OwnerTest: "test-2", ServingTest: "test-1", MockName: "mock-2"},
				},
			},
			TestOwnedMocks: map[string][]string{"test-1": {"mock-http-audit"}},
			ResolveMock: func(name string) (ColdCacheMockInfo, bool) {
				m := byName[name]
				if m == nil {
					return ColdCacheMockInfo{}, false
				}
				return ColdCacheMockInfo{Kind: m.Kind, CallKey: MockCallKey(m), Mock: m}, true
			},
		})
		if len(got) != 0 {
			t.Fatalf("expected 0 findings for unrelated kind, got %+v", got)
		}
	})

	t.Run("mysql_mongo_redis_and_http_diff_labels", func(t *testing.T) {
		myOwn := &Mock{
			Name: "my-1",
			Kind: MySQL,
			Spec: MockSpec{
				MySQLRequests: []mysql.Request{
					{
						PacketBundle: mysql.PacketBundle{
							Message: &mysql.StmtExecutePacket{
								Parameters: []mysql.Parameter{{Value: "alice"}, {Value: "db"}},
							},
						},
					},
				},
			},
		}
		myAsked := &Mock{
			Name: "my-2",
			Kind: MySQL,
			Spec: MockSpec{
				MySQLRequests: []mysql.Request{
					{
						PacketBundle: mysql.PacketBundle{
							Message: &mysql.StmtExecutePacket{
								Parameters: []mysql.Parameter{{Value: "alice"}, {Value: "cache"}},
							},
						},
					},
				},
			},
		}
		a, r := MockRequestDiffLabels(myAsked, myOwn)
		if a != "alice/cache" || r != "alice/db" {
			t.Fatalf("mysql labels = (%q, %q), want (alice/cache, alice/db)", a, r)
		}

		// MongoDB find filter diff.
		mongoOwn := &Mock{
			Name: "mg-1",
			Kind: Mongo,
			Spec: MockSpec{
				MongoRequests: []MongoRequest{
					{
						Message: &MongoOpMessage{
							Sections: []string{`{"find":"slots","filter":{"team":"alice","slot":"db"},"$db":"app"}`},
						},
					},
				},
			},
		}
		mongoAsked := &Mock{
			Name: "mg-2",
			Kind: Mongo,
			Spec: MockSpec{
				MongoRequests: []MongoRequest{
					{
						Message: &MongoOpMessage{
							Sections: []string{`{"find":"slots","filter":{"team":"alice","slot":"cache"},"$db":"app"}`},
						},
					},
				},
			},
		}
		byMongo := map[string]*Mock{"mg-1": mongoOwn, "mg-2": mongoAsked}
		mgFindings := EvaluateColdCacheNoiseGuard(ColdCacheNoiseGuardInput{
			MockStats: MockStats{
				ColdCacheCrossTest: []ColdCacheNotice{
					{Kind: Mongo, CallShape: "find slots", OwnerTest: "test-2", ServingTest: "test-1", MockName: "mg-2"},
				},
			},
			TestOwnedMocks: map[string][]string{"test-1": {"mg-1"}},
			ResolveMock: func(name string) (ColdCacheMockInfo, bool) {
				m := byMongo[name]
				if m == nil {
					return ColdCacheMockInfo{}, false
				}
				return ColdCacheMockInfo{Kind: m.Kind, CallKey: MockCallKey(m), Mock: m}, true
			},
		})
		if len(mgFindings["test-1"]) != 1 || !strings.Contains(mgFindings["test-1"][0].Reason, "asked for cache/alice, recorded was db/alice") {
			t.Fatalf("mongo findings = %+v, want asked for cache/alice, recorded was db/alice", mgFindings)
		}

		// Redis GET with different literal keys still matches on GET command shape
		// and names both keys.
		redisOwn := &Mock{
			Name: "rd-1",
			Kind: REDIS,
			Spec: MockSpec{
				GenericRequests: []Payload{
					{Message: []OutputBinary{{Type: "string", Data: "*2\r\n$3\r\nGET\r\n$13\r\nslot:alice:db\r\n"}}},
				},
			},
		}
		redisAsked := &Mock{
			Name: "rd-2",
			Kind: REDIS,
			Spec: MockSpec{
				GenericRequests: []Payload{
					{Message: []OutputBinary{{Type: "string", Data: "*2\r\n$3\r\nGET\r\n$16\r\nslot:alice:cache\r\n"}}},
				},
			},
		}
		byRedis := map[string]*Mock{"rd-1": redisOwn, "rd-2": redisAsked}
		rdFindings := EvaluateColdCacheNoiseGuard(ColdCacheNoiseGuardInput{
			MockStats: MockStats{
				ColdCacheCrossTest: []ColdCacheNotice{
					{Kind: REDIS, CallShape: "GET", OwnerTest: "test-2", ServingTest: "test-1", MockName: "rd-2"},
				},
			},
			TestOwnedMocks: map[string][]string{"test-1": {"rd-1"}},
			ResolveMock: func(name string) (ColdCacheMockInfo, bool) {
				m := byRedis[name]
				if m == nil {
					return ColdCacheMockInfo{}, false
				}
				return ColdCacheMockInfo{Kind: m.Kind, CallKey: MockCallKey(m), Mock: m}, true
			},
		})
		if len(rdFindings["test-1"]) != 1 || !strings.Contains(rdFindings["test-1"][0].Reason, "asked for slot:alice:cache, recorded was slot:alice:db") {
			t.Fatalf("redis findings = %+v, want asked for slot:alice:cache, recorded was slot:alice:db", rdFindings)
		}

		httpOwn := &Mock{
			Name: "h-1",
			Kind: HTTP,
			Spec: MockSpec{HTTPReq: &HTTPReq{Method: Method("GET"), URL: "http://svc/slot?team=alice&slot=db"}},
		}
		httpAsked := &Mock{
			Name: "h-2",
			Kind: HTTP,
			Spec: MockSpec{HTTPReq: &HTTPReq{Method: Method("GET"), URL: "http://svc/slot?team=alice&slot=cache"}},
		}
		ha, hr := MockRequestDiffLabels(httpAsked, httpOwn)
		if ha != "cache/alice" || hr != "db/alice" {
			t.Fatalf("http query labels = (%q, %q), want (cache/alice, db/alice)", ha, hr)
		}

		// Nested JSON HTTP body diff flattens leaf values instead of Go map format.
		nestedOwn := &Mock{
			Name: "hn-1",
			Kind: HTTP,
			Spec: MockSpec{HTTPReq: &HTTPReq{Method: Method("POST"), URL: "http://svc/slot", Body: `{"lookup":{"team":"alice","slot":"db"}}`}},
		}
		nestedAsked := &Mock{
			Name: "hn-2",
			Kind: HTTP,
			Spec: MockSpec{HTTPReq: &HTTPReq{Method: Method("POST"), URL: "http://svc/slot", Body: `{"lookup":{"team":"alice","slot":"cache"}}`}},
		}
		na, nr := MockRequestDiffLabels(nestedAsked, nestedOwn)
		if na != "cache/alice" || nr != "db/alice" {
			t.Fatalf("nested json labels = (%q, %q), want (cache/alice, db/alice)", na, nr)
		}

		// Non-slash values (weekly -> monthly), PGv2, and MySQL LegacyQuery.
		wordsOwn := &Mock{
			Name: "hw-1",
			Kind: HTTP,
			Spec: MockSpec{HTTPReq: &HTTPReq{Method: Method("GET"), URL: "http://svc/plan?cadence=weekly"}},
		}
		wordsAsked := &Mock{
			Name: "hw-2",
			Kind: HTTP,
			Spec: MockSpec{HTTPReq: &HTTPReq{Method: Method("GET"), URL: "http://svc/plan?cadence=monthly"}},
		}
		wa, wr := MockRequestDiffLabels(wordsAsked, wordsOwn)
		if wa != "monthly" || wr != "weekly" {
			t.Fatalf("non-slash http labels = (%q, %q), want (monthly, weekly)", wa, wr)
		}

		pg2Own := &Mock{
			Name: "pg2-1",
			Kind: PostgresV2,
			Spec: MockSpec{PostgresRequestsV2: []postgres.Request{{Packets: []postgres.Packet{{Message: "SELECT * FROM plans WHERE name = 'weekly'"}}}}},
		}
		pg2Asked := &Mock{
			Name: "pg2-2",
			Kind: PostgresV2,
			Spec: MockSpec{PostgresRequestsV2: []postgres.Request{{Packets: []postgres.Packet{{Message: "SELECT * FROM plans WHERE name = 'monthly'"}}}}},
		}
		p2a, p2r := MockRequestDiffLabels(pg2Asked, pg2Own)
		if p2a != "monthly" || p2r != "weekly" {
			t.Fatalf("pgv2 labels = (%q, %q), want (monthly, weekly)", p2a, p2r)
		}

		myLegacyOwn := &Mock{
			Name: "myl-1",
			Kind: MySQL,
			Spec: MockSpec{MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{LegacyQuery: "SELECT * FROM jobs WHERE name='import-a'"}}}}},
		}
		myLegacyAsked := &Mock{
			Name: "myl-2",
			Kind: MySQL,
			Spec: MockSpec{MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{LegacyQuery: "SELECT * FROM jobs WHERE name='import-b'"}}}}},
		}
		mla, mlr := MockRequestDiffLabels(myLegacyAsked, myLegacyOwn)
		if mla != "import-b" || mlr != "import-a" {
			t.Fatalf("mysql legacy labels = (%q, %q), want (import-b, import-a)", mla, mlr)
		}
	})

	t.Run("mongo_real_section_single_with_large_boilerplate_and_identifier_skip", func(t *testing.T) {
		boilerplate := `"$db":"app","lsid":{"id":"00112233-4455-6677-8899-aabbccddeeff"},"$clusterTime":{"clusterTime":"7321000000000000001","signature":{"hash":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}`
		mongoOwn := &Mock{
			Name: "mg-ss-1",
			Kind: Mongo,
			Spec: MockSpec{
				MongoRequests: []MongoRequest{{
					Message: &MongoOpMessage{
						Sections: []string{
							`{ SectionSingle identifier: documents, msgs: [] }`,
							`{ SectionSingle msg: {"find":"slots",` + boilerplate + `,"filter":{"team":"alice","slot":"db"}} }`,
						},
					},
				}},
			},
		}
		mongoAsked := &Mock{
			Name: "mg-ss-2",
			Kind: Mongo,
			Spec: MockSpec{
				MongoRequests: []MongoRequest{{
					Message: &MongoOpMessage{
						Sections: []string{
							`{ SectionSingle identifier: documents, msgs: [] }`,
							`{ SectionSingle msg: {"find":"slots",` + boilerplate + `,"filter":{"team":"alice","slot":"cache"}} }`,
						},
					},
				}},
			},
		}
		a, r := MockRequestDiffLabels(mongoAsked, mongoOwn)
		if a != "cache/alice" || r != "db/alice" {
			t.Fatalf("SectionSingle mongo labels = (%q, %q), want (cache/alice, db/alice)", a, r)
		}
	})

	t.Run("redacts_secrets_sanitizes_binary_ansi_and_truncates_utf8_on_rune_boundary", func(t *testing.T) {
		// Unchanged sensitive query/JSON keys must never leak into labels.
		qOwn := &Mock{
			Name: "hq-1",
			Kind: HTTP,
			Spec: MockSpec{HTTPReq: &HTTPReq{Method: Method("GET"), URL: "http://svc/slot?api_key=sk-live-secret&slot=db"}},
		}
		qAsked := &Mock{
			Name: "hq-2",
			Kind: HTTP,
			Spec: MockSpec{HTTPReq: &HTTPReq{Method: Method("GET"), URL: "http://svc/slot?api_key=sk-live-secret&slot=cache"}},
		}
		qa, qr := MockRequestDiffLabels(qAsked, qOwn)
		if strings.Contains(qa, "sk-live-secret") || strings.Contains(qr, "sk-live-secret") {
			t.Fatalf("secret leaked in query labels: (%q, %q)", qa, qr)
		}
		if qa != "cache" || qr != "db" {
			t.Fatalf("query labels = (%q, %q), want (cache, db)", qa, qr)
		}

		jOwn := &Mock{
			Name: "hj-1",
			Kind: HTTP,
			Spec: MockSpec{HTTPReq: &HTTPReq{Method: Method("POST"), URL: "http://svc/slot", Body: `{"password":"s3cr3t","slot":"db"}`}},
		}
		jAsked := &Mock{
			Name: "hj-2",
			Kind: HTTP,
			Spec: MockSpec{HTTPReq: &HTTPReq{Method: Method("POST"), URL: "http://svc/slot", Body: `{"password":"s3cr3t","slot":"cache"}`}},
		}
		ja, jr := MockRequestDiffLabels(jAsked, jOwn)
		if strings.Contains(ja, "s3cr3t") || strings.Contains(jr, "s3cr3t") {
			t.Fatalf("password leaked in JSON labels: (%q, %q)", ja, jr)
		}
		if ja != "cache" || jr != "db" {
			t.Fatalf("json labels = (%q, %q), want (cache, db)", ja, jr)
		}

		// Non-form plain/XML body with '=' must not be misparsed, and raw
		// sensitive body must not leak.
		rawOwn := &Mock{
			Name: "hr-1",
			Kind: HTTP,
			Spec: MockSpec{HTTPReq: &HTTPReq{Method: Method("POST"), URL: "http://svc/raw", Body: "Authorization: Bearer sk-secret-1 slot=db"}},
		}
		rawAsked := &Mock{
			Name: "hr-2",
			Kind: HTTP,
			Spec: MockSpec{HTTPReq: &HTTPReq{Method: Method("POST"), URL: "http://svc/raw", Body: "Authorization: Bearer sk-secret-1 slot=cache"}},
		}
		ra, rr := MockRequestDiffLabels(rawAsked, rawOwn)
		if strings.Contains(ra, "sk-secret-1") || strings.Contains(rr, "sk-secret-1") {
			t.Fatalf("raw body secret leaked: (%q, %q)", ra, rr)
		}

		// Binary bytes and ANSI escape sequences are sanitized.
		binScalar := formatCompactScalar([]byte{0xff, 0x00, 0xfe, 0x01})
		if binScalar != "<binary 4 bytes>" {
			t.Fatalf("binary scalar = %q, want <binary 4 bytes>", binScalar)
		}
		ansiSan := sanitizeDiffText("\x1b[31malice\r\ncache\x1b[0m")
		if strings.Contains(ansiSan, "\x1b") || strings.Contains(ansiSan, "\r") || strings.Contains(ansiSan, "\n") {
			t.Fatalf("ANSI/CRLF survived sanitizeDiffText: %q", ansiSan)
		}
		if ansiSan != "alice  cache" {
			t.Fatalf("ansiSan = %q, want %q", ansiSan, "alice  cache")
		}

		// Multi-byte UTF-8 truncation stays valid UTF-8.
		multi := strings.Repeat("\u65e5\u672c\u8a9e-", 40)
		trunc := truncateLabel(multi, 20)
		if !utf8.ValidString(trunc) {
			t.Fatalf("truncateLabel produced invalid UTF-8: %q", trunc)
		}
		if !strings.HasSuffix(trunc, "...") {
			t.Fatalf("truncateLabel missing ellipsis: %q", trunc)
		}
	})

	t.Run("http_path_word_mongo_tenant_collection_and_pg_tenant_schema_caught", func(t *testing.T) {
		// 1. /rates/USD -> /rates/EUR
		rateOwn := &Mock{
			Name: "rate-usd",
			Kind: HTTP,
			Spec: MockSpec{HTTPReq: &HTTPReq{Method: Method("GET"), URL: "http://pricing/rates/USD"}},
		}
		rateAsked := &Mock{
			Name: "rate-eur",
			Kind: HTTP,
			Spec: MockSpec{HTTPReq: &HTTPReq{Method: Method("GET"), URL: "http://pricing/rates/EUR"}},
		}
		byRate := map[string]*Mock{"rate-usd": rateOwn, "rate-eur": rateAsked}
		rFindings := EvaluateColdCacheNoiseGuard(ColdCacheNoiseGuardInput{
			MockStats: MockStats{
				ColdCacheCrossTest: []ColdCacheNotice{
					{Kind: HTTP, CallShape: "GET /rates/EUR", OwnerTest: "test-2", ServingTest: "test-1", MockName: "rate-eur"},
				},
			},
			TestOwnedMocks: map[string][]string{"test-1": {"rate-usd"}},
			ResolveMock: func(name string) (ColdCacheMockInfo, bool) {
				m := byRate[name]
				if m == nil {
					return ColdCacheMockInfo{}, false
				}
				return ColdCacheMockInfo{Kind: m.Kind, CallKey: MockCallKey(m), Mock: m}, true
			},
		})
		if len(rFindings["test-1"]) != 1 || !strings.Contains(rFindings["test-1"][0].Reason, "asked for EUR, recorded was USD") {
			t.Fatalf("path word /rates/USD->EUR findings = %+v, want asked for EUR, recorded was USD", rFindings)
		}

		// 2. /customers/alice/orders -> /customers/bob/orders
		custOwn := &Mock{
			Name: "cust-alice",
			Kind: HTTP,
			Spec: MockSpec{HTTPReq: &HTTPReq{Method: Method("GET"), URL: "http://api/customers/alice/orders"}},
		}
		custAsked := &Mock{
			Name: "cust-bob",
			Kind: HTTP,
			Spec: MockSpec{HTTPReq: &HTTPReq{Method: Method("GET"), URL: "http://api/customers/bob/orders"}},
		}
		byCust := map[string]*Mock{"cust-alice": custOwn, "cust-bob": custAsked}
		cFindings := EvaluateColdCacheNoiseGuard(ColdCacheNoiseGuardInput{
			MockStats: MockStats{
				ColdCacheCrossTest: []ColdCacheNotice{
					{Kind: HTTP, CallShape: "GET /customers/bob/orders", OwnerTest: "test-2", ServingTest: "test-1", MockName: "cust-bob"},
				},
			},
			TestOwnedMocks: map[string][]string{"test-1": {"cust-alice"}},
			ResolveMock: func(name string) (ColdCacheMockInfo, bool) {
				m := byCust[name]
				if m == nil {
					return ColdCacheMockInfo{}, false
				}
				return ColdCacheMockInfo{Kind: m.Kind, CallKey: MockCallKey(m), Mock: m}, true
			},
		})
		if len(cFindings["test-1"]) != 1 || !strings.Contains(cFindings["test-1"][0].Reason, "bob") || !strings.Contains(cFindings["test-1"][0].Reason, "alice") {
			t.Fatalf("customer path findings = %+v, want bob vs alice", cFindings)
		}

		// 3. Mongo tenant collection orders_alice -> orders_bob
		mgOwn := &Mock{
			Name: "mg-orders-alice",
			Kind: Mongo,
			Spec: MockSpec{MongoRequests: []MongoRequest{{Message: &MongoOpMessage{Sections: []string{`{ SectionSingle msg: {"find":"orders_alice","filter":{"status":"open"},"$db":"app"} }`}}}}},
		}
		mgAsked := &Mock{
			Name: "mg-orders-bob",
			Kind: Mongo,
			Spec: MockSpec{MongoRequests: []MongoRequest{{Message: &MongoOpMessage{Sections: []string{`{ SectionSingle msg: {"find":"orders_bob","filter":{"status":"open"},"$db":"app"} }`}}}}},
		}
		byMg := map[string]*Mock{"mg-orders-alice": mgOwn, "mg-orders-bob": mgAsked}
		mgFindings := EvaluateColdCacheNoiseGuard(ColdCacheNoiseGuardInput{
			MockStats: MockStats{
				ColdCacheCrossTest: []ColdCacheNotice{
					{Kind: Mongo, CallShape: "find orders_bob", OwnerTest: "test-2", ServingTest: "test-1", MockName: "mg-orders-bob"},
				},
			},
			TestOwnedMocks: map[string][]string{"test-1": {"mg-orders-alice"}},
			ResolveMock: func(name string) (ColdCacheMockInfo, bool) {
				m := byMg[name]
				if m == nil {
					return ColdCacheMockInfo{}, false
				}
				return ColdCacheMockInfo{Kind: m.Kind, CallKey: MockCallKey(m), Mock: m}, true
			},
		})
		if len(mgFindings["test-1"]) != 1 || !strings.Contains(mgFindings["test-1"][0].Reason, "orders_bob") || !strings.Contains(mgFindings["test-1"][0].Reason, "orders_alice") {
			t.Fatalf("mongo tenant collection findings = %+v, want orders_bob vs orders_alice", mgFindings)
		}

		// 4. Postgres tenant schema alice.orders -> bob.orders (including real
		// recorder SQLAstHash where MockCallKey returns "postgres|ast:<hash>").
		pgOwn := &Mock{
			Name: "pg-sch-alice",
			Kind: PostgresV3,
			Spec: MockSpec{PostgresV3: &PostgresV3Spec{Query: &PostgresV3QuerySpec{
				SQLNormalized: "SELECT id FROM alice.orders WHERE active = $1",
				SQLAstHash:    "ast-hash-alice-orders",
				BindValues:    PostgresV3Cells{{Value: "true"}},
			}}},
		}
		pgAsked := &Mock{
			Name: "pg-sch-bob",
			Kind: PostgresV3,
			Spec: MockSpec{PostgresV3: &PostgresV3Spec{Query: &PostgresV3QuerySpec{
				SQLNormalized: "SELECT id FROM bob.orders WHERE active = $1",
				SQLAstHash:    "ast-hash-bob-orders",
				BindValues:    PostgresV3Cells{{Value: "true"}},
			}}},
		}
		byPg := map[string]*Mock{"pg-sch-alice": pgOwn, "pg-sch-bob": pgAsked}
		pgFindings := EvaluateColdCacheNoiseGuard(ColdCacheNoiseGuardInput{
			MockStats: MockStats{
				ColdCacheCrossTest: []ColdCacheNotice{
					{Kind: PostgresV3, CallShape: "SELECT bob.orders", OwnerTest: "test-2", ServingTest: "test-1", MockName: "pg-sch-bob"},
				},
			},
			TestOwnedMocks: map[string][]string{"test-1": {"pg-sch-alice"}},
			ResolveMock: func(name string) (ColdCacheMockInfo, bool) {
				m := byPg[name]
				if m == nil {
					return ColdCacheMockInfo{}, false
				}
				return ColdCacheMockInfo{Kind: m.Kind, CallKey: MockCallKey(m), Mock: m}, true
			},
		})
		if len(pgFindings["test-1"]) != 1 || !strings.Contains(pgFindings["test-1"][0].Reason, "bob.orders") || !strings.Contains(pgFindings["test-1"][0].Reason, "alice.orders") {
			t.Fatalf("pg tenant schema findings = %+v, want bob.orders vs alice.orders", pgFindings)
		}

		// Negative: completely different endpoints with 2 differing segments do NOT match.
		if sameHTTPCallKeyOnePathSegmentDiff("http|api|GET /v1/users/profile", "http|api|GET /v2/orders/list") {
			t.Fatalf("expected 2+ differing path segments not to match")
		}
	})

	t.Run("run_b_ttl_warm_to_cold_cache_excused_while_mutual_swap_still_caught", func(t *testing.T) {
		mk := func(name, path string) *Mock {
			return &Mock{
				Name: name,
				Kind: HTTP,
				Spec: MockSpec{HTTPReq: &HTTPReq{Method: Method("GET"), URL: "http://bff.local" + path}},
			}
		}
		m5 := mk("mock-prod-5", "/products/5")
		m6 := mk("mock-prod-6", "/products/6")
		byM := map[string]*Mock{"mock-prod-5": m5, "mock-prod-6": m6}
		resolve := func(name string) (ColdCacheMockInfo, bool) {
			m := byM[name]
			if m == nil {
				return ColdCacheMockInfo{}, false
			}
			return ColdCacheMockInfo{Kind: m.Kind, CallKey: MockCallKey(m), Mock: m}, true
		}

		// Run B (TTL cache): T3 cold-reads T4's mock-prod-5 (non-consuming, so
		// ConsumedByTest is empty); T4 then cold-reads T6's mock-prod-6.
		// Because T3 already used mock-prod-5 cold, mock-prod-5 did NOT stay
		// unused -> T4 must get 0 findings.
		ttlFindings := EvaluateColdCacheNoiseGuard(ColdCacheNoiseGuardInput{
			MockStats: MockStats{
				ColdCacheCounted: true,
				ColdCacheServed:  []string{"mock-prod-5", "mock-prod-6"},
				ColdCacheCrossTest: []ColdCacheNotice{
					{Kind: HTTP, CallShape: "GET /products/5", OwnerTest: "T4", ServingTest: "T3", MockName: "mock-prod-5"},
					{Kind: HTTP, CallShape: "GET /products/6", OwnerTest: "T6", ServingTest: "T4", MockName: "mock-prod-6"},
				},
			},
			TestOwnedMocks: map[string][]string{"T4": {"mock-prod-5"}, "T6": {"mock-prod-6"}},
			ResolveMock:    resolve,
		})
		if len(ttlFindings["T4"]) != 0 {
			t.Fatalf("Run B TTL cache cascade must not flag T4 when T3 cold-read mock-prod-5, got %+v", ttlFindings["T4"])
		}

		// Mutual swap (T1 asks for T2's mock-prod-6 AND T2 asks for T1's
		// mock-prod-5): both must STILL be caught!
		swapFindings := EvaluateColdCacheNoiseGuard(ColdCacheNoiseGuardInput{
			MockStats: MockStats{
				ColdCacheCounted: true,
				ColdCacheServed:  []string{"mock-prod-5", "mock-prod-6"},
				ColdCacheCrossTest: []ColdCacheNotice{
					{Kind: HTTP, CallShape: "GET /products/6", OwnerTest: "T2", ServingTest: "T1", MockName: "mock-prod-6"},
					{Kind: HTTP, CallShape: "GET /products/5", OwnerTest: "T1", ServingTest: "T2", MockName: "mock-prod-5"},
				},
			},
			TestOwnedMocks: map[string][]string{"T1": {"mock-prod-5"}, "T2": {"mock-prod-6"}},
			ResolveMock:    resolve,
		})
		if len(swapFindings["T1"]) != 1 || len(swapFindings["T2"]) != 1 {
			t.Fatalf("mutual swap T1<->T2 must still flag both tests, got %+v", swapFindings)
		}

		// Identical normalized requests (cached twin) must not emit a finding.
		m5Twin := mk("mock-prod-5-twin", "/products/5")
		byTwin := map[string]*Mock{"mock-prod-5": m5, "mock-prod-5-twin": m5Twin}
		twinFindings := EvaluateColdCacheNoiseGuard(ColdCacheNoiseGuardInput{
			MockStats: MockStats{
				ColdCacheCounted: true,
				ColdCacheCrossTest: []ColdCacheNotice{
					{Kind: HTTP, CallShape: "GET /products/5", OwnerTest: "T2", ServingTest: "T1", MockName: "mock-prod-5-twin"},
				},
			},
			TestOwnedMocks: map[string][]string{"T1": {"mock-prod-5"}},
			ResolveMock: func(name string) (ColdCacheMockInfo, bool) {
				m := byTwin[name]
				if m == nil {
					return ColdCacheMockInfo{}, false
				}
				return ColdCacheMockInfo{Kind: m.Kind, CallKey: MockCallKey(m), Mock: m}, true
			},
		})
		if len(twinFindings["T1"]) != 0 {
			t.Fatalf("identical normalized requests must not emit a finding, got %+v", twinFindings["T1"])
		}

		// 3-test rotation (T1->beta, T2->gamma, T3->alpha): cycle is NOT clean ->
		// ALL three tests must still be caught!
		mA := mk("rate-alpha", "/rates/alpha")
		mB := mk("rate-beta", "/rates/beta")
		mC := mk("rate-gamma", "/rates/gamma")
		byRot := map[string]*Mock{"rate-alpha": mA, "rate-beta": mB, "rate-gamma": mC}
		resolveRot := func(name string) (ColdCacheMockInfo, bool) {
			m := byRot[name]
			if m == nil {
				return ColdCacheMockInfo{}, false
			}
			return ColdCacheMockInfo{Kind: m.Kind, CallKey: MockCallKey(m), Mock: m}, true
		}
		rotFindings := EvaluateColdCacheNoiseGuard(ColdCacheNoiseGuardInput{
			MockStats: MockStats{
				ColdCacheCounted: true,
				ColdCacheCrossTest: []ColdCacheNotice{
					{Kind: HTTP, CallShape: "GET /rates/beta", OwnerTest: "T2", ServingTest: "T1", MockName: "rate-beta"},
					{Kind: HTTP, CallShape: "GET /rates/gamma", OwnerTest: "T3", ServingTest: "T2", MockName: "rate-gamma"},
					{Kind: HTTP, CallShape: "GET /rates/alpha", OwnerTest: "T1", ServingTest: "T3", MockName: "rate-alpha"},
				},
			},
			TestOwnedMocks: map[string][]string{"T1": {"rate-alpha"}, "T2": {"rate-beta"}, "T3": {"rate-gamma"}},
			ResolveMock:    resolveRot,
		})
		if len(rotFindings["T1"]) != 1 || len(rotFindings["T2"]) != 1 || len(rotFindings["T3"]) != 1 {
			t.Fatalf("3-test rotation must flag ALL three tests, got %+v", rotFindings)
		}

		// Different non-volatile header (Accept-Language: de vs fr) is NOT an equal twin.
		mDE := &Mock{Name: "lang-de", Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: Method("GET"), URL: "http://shop.local/home", Header: map[string]string{"Accept-Language": "de"}}}}
		mFR := &Mock{Name: "lang-fr", Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: Method("GET"), URL: "http://shop.local/home", Header: map[string]string{"Accept-Language": "fr"}}}}
		if coldCacheRequestsEqual(mDE, mFR) {
			t.Fatalf("requests with different Accept-Language headers must not be treated as equal")
		}
	})

	t.Run("three_test_off_by_one_shift_caught", func(t *testing.T) {
		mk := func(name, path string) *Mock {
			return &Mock{
				Name: name,
				Kind: HTTP,
				Spec: MockSpec{HTTPReq: &HTTPReq{Method: Method("GET"), URL: "http://bff.local" + path}},
			}
		}
		p1 := mk("page-1", "/items/1")
		p2 := mk("page-2", "/items/2")
		p3 := mk("page-3", "/items/3")
		p4 := mk("page-4", "/items/4")
		byShift := map[string]*Mock{"page-1": p1, "page-2": p2, "page-3": p3, "page-4": p4}
		resolveShift := func(name string) (ColdCacheMockInfo, bool) {
			m := byShift[name]
			if m == nil {
				return ColdCacheMockInfo{}, false
			}
			return ColdCacheMockInfo{Kind: m.Kind, CallKey: MockCallKey(m), Mock: m}, true
		}
		shiftFindings := EvaluateColdCacheNoiseGuard(ColdCacheNoiseGuardInput{
			MockStats: MockStats{
				ColdCacheCounted: true,
				ColdCacheCrossTest: []ColdCacheNotice{
					{Kind: HTTP, CallShape: "GET /items/2", OwnerTest: "T2", ServingTest: "T1", MockName: "page-2"},
					{Kind: HTTP, CallShape: "GET /items/3", OwnerTest: "T3", ServingTest: "T2", MockName: "page-3"},
					{Kind: HTTP, CallShape: "GET /items/4", OwnerTest: "T4", ServingTest: "T3", MockName: "page-4"},
				},
			},
			TestOwnedMocks: map[string][]string{"T1": {"page-1"}, "T2": {"page-2"}, "T3": {"page-3"}, "T4": {"page-4"}},
			ResolveMock:    resolveShift,
		})
		if len(shiftFindings["T1"]) != 1 || len(shiftFindings["T2"]) != 1 || len(shiftFindings["T3"]) != 1 {
			t.Fatalf("3-test shift must flag ALL three shifted tests, got %+v", shiftFindings)
		}
	})

	t.Run("later_clean_borrower_does_not_excuse_earlier_buggy_test", func(t *testing.T) {
		// T1 recorded USD, live asks for EUR (index 0: gets T2's EUR); later T3
		// (clean, owns no recording) borrows T1's unused USD (index 1). Because
		// T3 borrowed AFTER T1's cold hit (idx 1 >= idx 0), T1 MUST stay flagged!
		mUSD := &Mock{Name: "rate-usd", Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: Method("GET"), URL: "http://pricing.local/rate?currency=USD"}}}
		mEUR := &Mock{Name: "rate-eur", Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: Method("GET"), URL: "http://pricing.local/rate?currency=EUR"}}}
		byM := map[string]*Mock{"rate-usd": mUSD, "rate-eur": mEUR}
		findings := EvaluateColdCacheNoiseGuard(ColdCacheNoiseGuardInput{
			MockStats: MockStats{
				ColdCacheCounted: true,
				ColdCacheCrossTest: []ColdCacheNotice{
					{Kind: HTTP, CallShape: "GET /rate", OwnerTest: "T2", ServingTest: "T1", MockName: "rate-eur"},
					{Kind: HTTP, CallShape: "GET /rate", OwnerTest: "T1", ServingTest: "T3", MockName: "rate-usd"},
				},
			},
			TestOwnedMocks: map[string][]string{"T1": {"rate-usd"}, "T2": {"rate-eur"}},
			ResolveMock: func(name string) (ColdCacheMockInfo, bool) {
				m := byM[name]
				if m == nil {
					return ColdCacheMockInfo{}, false
				}
				return ColdCacheMockInfo{Kind: m.Kind, CallKey: MockCallKey(m), Mock: m}, true
			},
		})
		if len(findings["T1"]) != 1 {
			t.Fatalf("later clean borrower T3 must NOT excuse earlier buggy T1, got %+v", findings)
		}
	})

	t.Run("normal_set_with_no_cross_test_hits_returns_nil", func(t *testing.T) {
		called := false
		got := EvaluateColdCacheNoiseGuard(ColdCacheNoiseGuardInput{
			MockStats:      MockStats{ColdCacheCounted: true},
			TestOwnedMocks: map[string][]string{"test-1": {"mock-1"}},
			ResolveMock: func(string) (ColdCacheMockInfo, bool) {
				called = true
				return ColdCacheMockInfo{}, false
			},
		})
		if got != nil || called {
			t.Fatalf("expected nil with zero resolver calls on normal set, got=%v called=%v", got, called)
		}
	})

	t.Run("equal_answers_across_protocols_excuse_finding_while_different_answers_stay_blocked", func(t *testing.T) {
		t0 := time.Date(2026, 12, 26, 10, 0, 10, 0, time.UTC)
		t1 := t0.Add(15 * time.Second)
		clockStub := func(_ string, askedVal string, askedAt time.Time, ownVal string, ownAt time.Time) bool {
			ta, errA := time.Parse(time.RFC3339Nano, askedVal)
			tb, errB := time.Parse(time.RFC3339Nano, ownVal)
			if errA != nil || errB != nil {
				return false
			}
			da := ta.Sub(askedAt)
			db := tb.Sub(ownAt)
			if da < 0 {
				da = -da
			}
			if db < 0 {
				db = -db
			}
			return da <= 5*time.Second && db <= 5*time.Second
		}

		// HTTP equal JSON body with clock-moving timestamp + Date header -> no finding.
		httpA := &Mock{
			Name: "http-a", Kind: HTTP,
			Spec: MockSpec{
				ReqTimestampMock: t0, ResTimestampMock: t0,
				HTTPReq:  &HTTPReq{Method: Method("GET"), URL: "http://svc.local/roles?user=alice"},
				HTTPResp: &HTTPResp{StatusCode: 200, Header: map[string]string{"Content-Type": "application/json", "Date": t0.Format(time.RFC3339)}, Body: `{"role":"viewer","ts":"2026-12-26T10:00:10Z"}`},
			},
		}
		httpB := &Mock{
			Name: "http-b", Kind: HTTP,
			Spec: MockSpec{
				ReqTimestampMock: t1, ResTimestampMock: t1,
				HTTPReq:  &HTTPReq{Method: Method("GET"), URL: "http://svc.local/roles?user=bob"},
				HTTPResp: &HTTPResp{StatusCode: 200, Header: map[string]string{"Content-Type": "application/json", "Date": t1.Format(time.RFC3339)}, Body: `{"role":"viewer","ts":"2026-12-26T10:00:25Z"}`},
			},
		}
		// HTTP BodySkipped must fail closed (keep finding).
		httpSkipped := &Mock{
			Name: "http-skip", Kind: HTTP,
			Spec: MockSpec{
				ReqTimestampMock: t1, ResTimestampMock: t1,
				HTTPReq:  &HTTPReq{Method: Method("GET"), URL: "http://svc.local/roles?user=carol"},
				HTTPResp: &HTTPResp{StatusCode: 200, BodySkipped: true},
			},
		}
		// HTTP different historical timestamp must keep finding.
		httpOldTS := &Mock{
			Name: "http-oldts", Kind: HTTP,
			Spec: MockSpec{
				ReqTimestampMock: t1, ResTimestampMock: t1,
				HTTPReq:  &HTTPReq{Method: Method("GET"), URL: "http://svc.local/roles?user=dave"},
				HTTPResp: &HTTPResp{StatusCode: 200, Header: map[string]string{"Content-Type": "application/json", "Date": t1.Format(time.RFC3339)}, Body: `{"role":"viewer","ts":"2020-01-01T00:00:00Z"}`},
			},
		}
		// Redis equal nil response -> no finding.
		rdA := &Mock{Name: "rd-a", Kind: REDIS, Spec: MockSpec{GenericRequests: []Payload{{Message: []OutputBinary{{Data: "*2\r\n$3\r\nGET\r\n$5\r\njob:a\r\n"}}}}, GenericResponses: []Payload{{Message: []OutputBinary{{Data: "$-1\r\n"}}}}}}
		rdB := &Mock{Name: "rd-b", Kind: REDIS, Spec: MockSpec{GenericRequests: []Payload{{Message: []OutputBinary{{Data: "*2\r\n$3\r\nGET\r\n$5\r\njob:b\r\n"}}}}, GenericResponses: []Payload{{Message: []OutputBinary{{Data: "$-1\r\n"}}}}}}
		// MySQL equal empty TextResultSet -> no finding.
		myCols := []*mysql.ColumnDefinition41{{Name: "id", Type: 3}}
		myA := &Mock{
			Name: "my-a", Kind: MySQL,
			Spec: MockSpec{
				MySQLRequests:  []mysql.Request{{PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{Query: "SELECT id FROM jobs WHERE queue = 'email'"}}}},
				MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{Message: &mysql.TextResultSet{ColumnCount: 1, Columns: myCols}}}},
			},
		}
		myB := &Mock{
			Name: "my-b", Kind: MySQL,
			Spec: MockSpec{
				MySQLRequests:  []mysql.Request{{PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{Query: "SELECT id FROM jobs WHERE queue = 'reports'"}}}},
				MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{Message: &mysql.TextResultSet{ColumnCount: 1, Columns: myCols}}}},
			},
		}
		// MongoDB equal JSON response with clock-moving field -> no finding.
		mgA := &Mock{
			Name: "mg-a", Kind: Mongo,
			Spec: MockSpec{
				ReqTimestampMock: t0, ResTimestampMock: t0,
				MongoRequests:  []MongoRequest{{Message: &MongoOpMessage{Sections: []string{`{"find":"jobs","filter":{"queue":"email"}}`}}}},
				MongoResponses: []MongoResponse{{Message: &MongoOpMessage{Sections: []string{`{"cursor":{"firstBatch":[]},"ok":1,"checked_at":"2026-12-26T10:00:10Z"}`}}}},
			},
		}
		mgB := &Mock{
			Name: "mg-b", Kind: Mongo,
			Spec: MockSpec{
				ReqTimestampMock: t1, ResTimestampMock: t1,
				MongoRequests:  []MongoRequest{{Message: &MongoOpMessage{Sections: []string{`{"find":"jobs","filter":{"queue":"reports"}}`}}}},
				MongoResponses: []MongoResponse{{Message: &MongoOpMessage{Sections: []string{`{"cursor":{"firstBatch":[]},"ok":1,"checked_at":"2026-12-26T10:00:25Z"}`}}}},
			},
		}
		byName := map[string]*Mock{
			"http-a": httpA, "http-b": httpB, "http-skip": httpSkipped, "http-oldts": httpOldTS,
			"rd-a": rdA, "rd-b": rdB, "my-a": myA, "my-b": myB, "mg-a": mgA, "mg-b": mgB,
		}
		resolve := func(name string) (ColdCacheMockInfo, bool) {
			m := byName[name]
			if m == nil {
				return ColdCacheMockInfo{}, false
			}
			return ColdCacheMockInfo{Kind: m.Kind, CallKey: MockCallKey(m), Mock: m}, true
		}

		got := EvaluateColdCacheNoiseGuard(ColdCacheNoiseGuardInput{
			ClockEqual: clockStub,
			MockStats: MockStats{
				ColdCacheCounted: true,
				ColdCacheCrossTest: []ColdCacheNotice{
					{Kind: HTTP, OwnerTest: "T1", ServingTest: "T2", MockName: "http-a"},
					{Kind: REDIS, OwnerTest: "T1", ServingTest: "T2", MockName: "rd-a"},
					{Kind: MySQL, OwnerTest: "T1", ServingTest: "T2", MockName: "my-a"},
					{Kind: Mongo, OwnerTest: "T1", ServingTest: "T2", MockName: "mg-a"},
					{Kind: HTTP, OwnerTest: "T1", ServingTest: "T3", MockName: "http-a"},
					{Kind: HTTP, OwnerTest: "T1", ServingTest: "T4", MockName: "http-a"},
				},
			},
			TestOwnedMocks: map[string][]string{
				"T1": {"http-a", "rd-a", "my-a", "mg-a"},
				"T2": {"http-b", "rd-b", "my-b", "mg-b"},
				"T3": {"http-skip"},
				"T4": {"http-oldts"},
			},
			ResolveMock: resolve,
		})
		if len(got["T2"]) != 0 {
			t.Fatalf("T2 equal answers across HTTP/Redis/MySQL/Mongo must emit 0 findings, got %+v", got["T2"])
		}
		if len(got["T3"]) != 1 {
			t.Fatalf("T3 BodySkipped must fail closed and emit 1 finding, got %+v", got["T3"])
		}
		if len(got["T4"]) != 1 {
			t.Fatalf("T4 non-clock historical timestamp must emit 1 finding, got %+v", got["T4"])
		}
	})

	t.Run("raw_request_comparison_catches_binary_and_long_tail_diffs", func(t *testing.T) {
		pgSQL := "select data from items where id = $1"
		mkPG := func(name string, bind any, data string) *Mock {
			return &Mock{
				Name: name, Kind: PostgresV3,
				Spec: MockSpec{
					PostgresV3: &PostgresV3Spec{
						Query: &PostgresV3QuerySpec{
							SQLNormalized: pgSQL,
							BindValues:    PostgresV3Cells{{Value: bind}},
							Response: &PostgresV3Response{
								RowDescription:  []PostgresV3ColumnDescriptor{{Name: "data", TypeOID: 25}},
								Rows:            []PostgresV3Cells{{{Value: data}}},
								CommandComplete: "SELECT 1",
							},
						},
					},
				},
			}
		}
		// 1. PG binary bigint 521 vs 522 ([]byte AND PostgresV3CellRaw).
		pg521 := mkPG("pg-521", []byte{0, 0, 0, 0, 0, 0, 2, 9}, "answer-521")
		pg522 := mkPG("pg-522", []byte{0, 0, 0, 0, 0, 0, 2, 10}, "answer-522")
		pgRaw521 := mkPG("pg-raw-521", PostgresV3CellRaw{Format: 1, Bytes: []byte{0, 0, 0, 0, 0, 0, 2, 9}}, "answer-521")
		pgRaw522 := mkPG("pg-raw-522", PostgresV3CellRaw{Format: 1, Bytes: []byte{0, 0, 0, 0, 0, 0, 2, 10}}, "answer-522")
		// 2. PG binary UUID (16 bytes).
		uuidA := []byte{0x11, 0x22, 0x33, 0x44, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}
		uuidB := []byte{0x11, 0x22, 0x33, 0x44, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 2}
		pgUUIDA := mkPG("pg-uuid-a", uuidA, "user-a")
		pgUUIDB := mkPG("pg-uuid-b", uuidB, "user-b")
		// 3. MySQL BINARY(16) prepared statement parameter.
		mkMyBin := func(name string, param []byte, answer string) *Mock {
			return &Mock{
				Name: name, Kind: MySQL,
				Spec: MockSpec{
					Metadata: map[string]string{"query": "SELECT val FROM tokens WHERE id = ?"},
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Message: &mysql.StmtExecutePacket{
								StatementID: 1,
								Parameters:  []mysql.Parameter{{Type: 0xfe, Value: param}},
							},
						},
					}},
					MySQLResponses: []mysql.Response{{
						PacketBundle: mysql.PacketBundle{
							Message: &mysql.TextResultSet{
								ColumnCount: 1,
								Columns:     []*mysql.ColumnDefinition41{{Name: "val", Type: 0xfd}},
								Rows:        []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Name: "val", Value: answer}}}},
							},
						},
					}},
				},
			}
		}
		myBinA := mkMyBin("my-bin-a", uuidA, "row-a")
		myBinB := mkMyBin("my-bin-b", uuidB, "row-b")
		// 4. Long texts that differ only at the end (beyond the 96-rune display truncation).
		longPrefix := strings.Repeat("a", 180)
		pgLongA := mkPG("pg-long-a", longPrefix+"1", "long-a")
		pgLongB := mkPG("pg-long-b", longPrefix+"2", "long-b")
		// 5. Same numeric value with different Go types (int64 vs string) must NOT match.
		pgInt521 := mkPG("pg-int-521", int64(521), "int-521")
		pgStr521 := mkPG("pg-str-521", "521", "str-521")

		byName := map[string]*Mock{
			"pg-521": pg521, "pg-522": pg522,
			"pg-raw-521": pgRaw521, "pg-raw-522": pgRaw522,
			"pg-uuid-a": pgUUIDA, "pg-uuid-b": pgUUIDB,
			"my-bin-a": myBinA, "my-bin-b": myBinB,
			"pg-long-a": pgLongA, "pg-long-b": pgLongB,
			"pg-int-521": pgInt521, "pg-str-521": pgStr521,
		}
		resolve := func(name string) (ColdCacheMockInfo, bool) {
			m := byName[name]
			if m == nil {
				return ColdCacheMockInfo{}, false
			}
			return ColdCacheMockInfo{Kind: m.Kind, CallKey: MockCallKey(m), Mock: m}, true
		}

		got := EvaluateColdCacheNoiseGuard(ColdCacheNoiseGuardInput{
			MockStats: MockStats{
				ColdCacheCounted: true,
				ColdCacheCrossTest: []ColdCacheNotice{
					{Kind: PostgresV3, OwnerTest: "T2", ServingTest: "T1-pg-bigint", MockName: "pg-522"},
					{Kind: PostgresV3, OwnerTest: "T2", ServingTest: "T1-pg-raw", MockName: "pg-raw-522"},
					{Kind: PostgresV3, OwnerTest: "T2", ServingTest: "T1-pg-uuid", MockName: "pg-uuid-b"},
					{Kind: MySQL, OwnerTest: "T2", ServingTest: "T1-my-bin16", MockName: "my-bin-b"},
					{Kind: PostgresV3, OwnerTest: "T2", ServingTest: "T1-long-tail", MockName: "pg-long-b"},
					{Kind: PostgresV3, OwnerTest: "T2", ServingTest: "T1-type-diff", MockName: "pg-str-521"},
				},
			},
			TestOwnedMocks: map[string][]string{
				"T1-pg-bigint": {"pg-521"},
				"T1-pg-raw":    {"pg-raw-521"},
				"T1-pg-uuid":   {"pg-uuid-a"},
				"T1-my-bin16":  {"my-bin-a"},
				"T1-long-tail": {"pg-long-a"},
				"T1-type-diff": {"pg-int-521"},
				"T2":           {"pg-522", "pg-raw-522", "pg-uuid-b", "my-bin-b", "pg-long-b", "pg-str-521"},
			},
			ResolveMock: resolve,
		})
		for _, tc := range []string{"T1-pg-bigint", "T1-pg-raw", "T1-pg-uuid", "T1-my-bin16", "T1-long-tail", "T1-type-diff"} {
			if len(got[tc]) != 1 {
				t.Fatalf("%s must emit 1 finding (raw type/bytes differ), got %+v", tc, got[tc])
			}
		}
	})

	t.Run("mysql_stmt_sql_identity_fault_bodyref_and_json_trailing_bytes_fail_closed", func(t *testing.T) {
		mkMyStmt := func(name, sql, answer string, param []byte) *Mock {
			return &Mock{
				Name: name, Kind: MySQL,
				Spec: MockSpec{
					Metadata: map[string]string{"query": sql},
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Message: &mysql.StmtExecutePacket{
								StatementID: 1,
								Parameters:  []mysql.Parameter{{Type: 0xfe, Value: param}},
							},
						},
					}},
					MySQLResponses: []mysql.Response{{
						PacketBundle: mysql.PacketBundle{
							Message: &mysql.TextResultSet{
								ColumnCount: 1,
								Columns:     []*mysql.ColumnDefinition41{{Name: "role", Type: 0xfd}},
								Rows:        []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Name: "role", Value: answer}}}},
							},
						},
					}},
				},
			}
		}
		sameParam := []byte{0, 0, 0, 1}
		myTenantA := mkMyStmt("my-ta", "SELECT role FROM tenant_a.users WHERE id = ?", "admin", sameParam)
		myTenantB := mkMyStmt("my-tb", "SELECT role FROM tenant_b.users WHERE id = ?", "viewer", sameParam)

		httpClean := &Mock{
			Name: "http-clean", Kind: HTTP,
			Spec: MockSpec{
				HTTPReq:  &HTTPReq{Method: Method("GET"), URL: "http://svc.local/items/a"},
				HTTPResp: &HTTPResp{StatusCode: 200, Body: `{"ok":1}`},
			},
		}
		httpFault := &Mock{
			Name: "http-fault", Kind: HTTP,
			Spec: MockSpec{
				Fault:    &Fault{Kind: FaultReset, AfterHead: true},
				HTTPReq:  &HTTPReq{Method: Method("GET"), URL: "http://svc.local/items/b"},
				HTTPResp: &HTTPResp{StatusCode: 200, Body: `{"ok":1}`},
			},
		}

		httpRefA := &Mock{
			Name: "http-ref-a", Kind: HTTP,
			Spec: MockSpec{
				HTTPReq:  &HTTPReq{Method: Method("POST"), URL: "http://svc.local/upload", BodyRef: BodyRef{Path: "assets/a.bin", Size: 2000000}},
				HTTPResp: &HTTPResp{StatusCode: 200, Body: `{"id":"a"}`},
			},
		}
		httpRefB := &Mock{
			Name: "http-ref-b", Kind: HTTP,
			Spec: MockSpec{
				HTTPReq:  &HTTPReq{Method: Method("POST"), URL: "http://svc.local/upload", BodyRef: BodyRef{Path: "assets/b.bin", Size: 2000000}},
				HTTPResp: &HTTPResp{StatusCode: 200, Body: `{"id":"b"}`},
			},
		}

		httpTrailA := &Mock{
			Name: "http-trail-a", Kind: HTTP,
			Spec: MockSpec{
				HTTPReq:  &HTTPReq{Method: Method("GET"), URL: "http://svc.local/raw/a"},
				HTTPResp: &HTTPResp{StatusCode: 200, Body: `{"ok":1} tailA`},
			},
		}
		httpTrailB := &Mock{
			Name: "http-trail-b", Kind: HTTP,
			Spec: MockSpec{
				HTTPReq:  &HTTPReq{Method: Method("GET"), URL: "http://svc.local/raw/b"},
				HTTPResp: &HTTPResp{StatusCode: 200, Body: `{"ok":1} tailB`},
			},
		}

		byName := map[string]*Mock{
			"my-ta": myTenantA, "my-tb": myTenantB,
			"http-clean": httpClean, "http-fault": httpFault,
			"http-ref-a": httpRefA, "http-ref-b": httpRefB,
			"http-trail-a": httpTrailA, "http-trail-b": httpTrailB,
		}
		resolve := func(name string) (ColdCacheMockInfo, bool) {
			m := byName[name]
			if m == nil {
				return ColdCacheMockInfo{}, false
			}
			return ColdCacheMockInfo{Kind: m.Kind, CallKey: MockCallKey(m), Mock: m}, true
		}

		got := EvaluateColdCacheNoiseGuard(ColdCacheNoiseGuardInput{
			MockStats: MockStats{
				ColdCacheCounted: true,
				ColdCacheCrossTest: []ColdCacheNotice{
					{Kind: MySQL, OwnerTest: "T2", ServingTest: "T1-my-tenant", MockName: "my-tb"},
					{Kind: HTTP, OwnerTest: "T2", ServingTest: "T1-fault", MockName: "http-fault"},
					{Kind: HTTP, OwnerTest: "T2", ServingTest: "T1-bodyref", MockName: "http-ref-b"},
					{Kind: HTTP, OwnerTest: "T2", ServingTest: "T1-trailing", MockName: "http-trail-b"},
				},
			},
			TestOwnedMocks: map[string][]string{
				"T1-my-tenant": {"my-ta"},
				"T1-fault":     {"http-clean"},
				"T1-bodyref":   {"http-ref-a"},
				"T1-trailing":  {"http-trail-a"},
				"T2":           {"my-tb", "http-fault", "http-ref-b", "http-trail-b"},
			},
			ResolveMock: resolve,
		})
		for _, tc := range []string{"T1-my-tenant", "T1-fault", "T1-bodyref", "T1-trailing"} {
			if len(got[tc]) != 1 {
				t.Fatalf("%s must fail closed and emit 1 finding, got %+v", tc, got[tc])
			}
		}
	})
}
