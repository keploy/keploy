package proxy

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

func makeOutsideHTTPMock(name string, at time.Duration, method, url, reqBody, respBody string, headers map[string]string) *models.Mock {
	m := exactMock(name, at, models.LifetimeSession)
	m.TestModeInfo.Consume = models.ConsumeCursorSaturate
	if headers == nil {
		headers = map[string]string{"Host": "deps"}
	}
	m.Spec.HTTPReq = &models.HTTPReq{
		Method:     models.Method(method),
		ProtoMajor: 1,
		ProtoMinor: 1,
		URL:        url,
		Header:     headers,
		Body:       reqBody,
	}
	m.Spec.HTTPResp = &models.HTTPResp{
		StatusCode: http.StatusOK,
		Header: map[string]string{
			"Content-Type":   "application/json",
			"Content-Length": strconv.Itoa(len(respBody)),
		},
		Body: respBody,
	}
	return m
}

func makeOutsideMySQLMock(name string, at time.Duration, query string) *models.Mock {
	// Autocommit (0x0002), not in-tx, valid EOF terminator (payloadLen=5, 0xfe).
	eofData := []byte{0x05, 0x00, 0x00, 0x03, 0xfe, 0x00, 0x00, 0x02, 0x00}
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: exactT0.Add(at),
			ResTimestampMock: exactT0.Add(at + time.Millisecond),
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
					Message: &mysql.QueryPacket{Query: query},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Message: &mysql.TextResultSet{
						FinalResponse: &mysql.GenericResponse{Data: eofData},
					},
				},
			}},
		},
	}
	m.TestModeInfo.Lifetime = models.LifetimeSession
	m.TestModeInfo.LifetimeDerived = true
	return m
}

func makeOutsideMongoMock(name string, at time.Duration, cmdJSON string) *models.Mock {
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.Mongo,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: exactT0.Add(at),
			ResTimestampMock: exactT0.Add(at + time.Millisecond),
			MongoRequests: []models.MongoRequest{{
				Message: &models.MongoOpMessage{Sections: []string{cmdJSON}},
			}},
			MongoResponses: []models.MongoResponse{{
				Message: &models.MongoOpMessage{Sections: []string{`{"cursor":{"id":0,"firstBatch":[{"k":"v"}]},"ok":1}`}},
			}},
		},
	}
	m.TestModeInfo.Lifetime = models.LifetimeSession
	m.TestModeInfo.LifetimeDerived = true
	return m
}

func outsideHTTPCall(t *testing.T, mm integrations.MockMemDb, rawReq string) (string, *models.MockMismatchReport) {
	t.Helper()
	return httpMissSend(t, mm, rawReq)
}

// TestPerTestOutsideSpend_TokenRefreshByPOSTInTests2_5_9 verifies that
// an equal start-up or worker POST recording (OAuth token refresh, DynamoDB
// GetItem, GraphQL query by POST) answers once per TEST in tests 2, 5, and 9
// — even after being consumed at app start — across both worker and background
// pool scopes, both evicting and keeping doors, and end-to-end through the
// real HTTP parser.
func TestPerTestOutsideSpend_TokenRefreshByPOSTInTests2_5_9(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")

	t.Run("store_doors_worker_and_bg_pool_with_app_start_consume", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			bgPool   bool
			evicting bool
		}{
			{"worker_delete_door", false, true},
			{"worker_keeping_door", false, false},
			{"bg_pool_delete_door", true, true},
			{"bg_pool_keeping_door", true, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tok := makeOutsideHTTPMock("startup-token", time.Second, "POST", "http://deps/oauth/token", "grant_type=client_credentials", `{"access_token":"tok-1"}`, map[string]string{"Host": "deps", "Content-Type": "application/x-www-form-urlencoded"})
				mm := stagedManager(t, nil, []*models.Mock{tok})
				if tc.bgPool {
					mm.ServeExactBackground(models.RecordedWithS12Routing, []string{tok.Name}, nil)
					mm.ServeExactPool(models.PoolKeyNone, []string{tok.Name})
				} else {
					mm.ServeExactWorker([]string{tok.Name})
					mm.ServeExactPool(models.PoolKeyNone, nil)
				}
				consume := func(mk *models.Mock) bool {
					if tc.evicting {
						return mm.DeleteFilteredMock(*mk)
					}
					return mm.MarkMockAsUsed(*mk)
				}
				// App boot consumes the start-up recording before test 1.
				if !consume(tok) {
					t.Fatal("app start consume of startup-token was refused")
				}
				// Run tests 1..9; tests 2, 5, and 9 each perform a POST token refresh.
				for n := 1; n <= 9; n++ {
					testName := fmt.Sprintf("test-%d", n)
					mm.ServeExactTest(testName, nil)
					if n == 2 || n == 5 || n == 9 {
						if !consume(tok) {
							t.Fatalf("%s: POST token refresh was refused (must answer once per test)", testName)
						}
						// Second equal POST in the same test must be refused.
						if consume(tok) {
							t.Fatalf("%s: second equal POST token refresh in the same test was wrongly served", testName)
						}
					}
					if tc.bgPool {
						mm.ServeExactPool(models.PoolKeyNone, []string{tok.Name})
					} else {
						mm.ServeExactPool(models.PoolKeyNone, nil)
					}
				}
				// --remove-unused-mocks attribution must record startup-token as consumed.
				consumed := mm.GetConsumedMocks()
				found := false
				for _, st := range consumed {
					if st.Name == tok.Name {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("GetConsumedMocks() missing %s: %+v", tok.Name, consumed)
				}
			})
		}
	})

	t.Run("real_http_parser_token_dynamodb_graphql_in_tests_2_5_9", func(t *testing.T) {
		tok := makeOutsideHTTPMock("startup-token", time.Second, "POST", "http://deps/oauth/token", "grant_type=client_credentials", `{"access_token":"tok-1"}`, map[string]string{"Host": "deps", "Content-Type": "application/x-www-form-urlencoded"})
		ddb := makeOutsideHTTPMock("startup-ddb", 2*time.Second, "POST", "http://deps/", `{"TableName":"cfg","Key":{"id":{"S":"1"}}}`, `{"Item":{"v":{"S":"ok"}}}`, map[string]string{"Host": "deps", "X-Amz-Target": "DynamoDB_20120810.GetItem", "Content-Type": "application/x-amz-json-1.0"})
		gql := makeOutsideHTTPMock("startup-gql", 3*time.Second, "POST", "http://deps/graphql", `{"query":"{ viewer { id } }"}`, `{"data":{"viewer":{"id":"u1"}}}`, map[string]string{"Host": "deps", "Content-Type": "application/json"})

		mm := stagedManager(t, nil, []*models.Mock{tok, ddb, gql})
		names := []string{tok.Name, ddb.Name, gql.Name}
		mm.ServeExactBackground(models.RecordedWithS12Routing, names, nil)
		mm.ServeExactPool(models.PoolKeyNone, names)

		tokReq := "POST /oauth/token HTTP/1.1\r\nHost: deps\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: 29\r\n\r\ngrant_type=client_credentials"
		ddbBody := `{"TableName":"cfg","Key":{"id":{"S":"1"}}}`
		ddbReq := fmt.Sprintf("POST / HTTP/1.1\r\nHost: deps\r\nX-Amz-Target: DynamoDB_20120810.GetItem\r\nContent-Type: application/x-amz-json-1.0\r\nContent-Length: %d\r\n\r\n%s", len(ddbBody), ddbBody)
		gqlBody := `{"query":"{ viewer { id } }"}`
		gqlReq := fmt.Sprintf("POST /graphql HTTP/1.1\r\nHost: deps\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(gqlBody), gqlBody)

		// Boot call before test 1.
		if body, miss := outsideHTTPCall(t, mm, tokReq); body != `{"access_token":"tok-1"}` {
			t.Fatalf("boot token refresh: body=%q miss=%+v", body, miss)
		}

		for n := 1; n <= 9; n++ {
			testName := fmt.Sprintf("test-%d", n)
			mm.ServeExactTest(testName, nil)
			if n == 2 || n == 5 || n == 9 {
				if body, miss := outsideHTTPCall(t, mm, tokReq); body != `{"access_token":"tok-1"}` {
					t.Fatalf("%s token refresh: body=%q miss=%+v", testName, body, miss)
				}
				if body, miss := outsideHTTPCall(t, mm, ddbReq); body != `{"Item":{"v":{"S":"ok"}}}` {
					t.Fatalf("%s DynamoDB GetItem: body=%q miss=%+v", testName, body, miss)
				}
				if body, miss := outsideHTTPCall(t, mm, gqlReq); body != `{"data":{"viewer":{"id":"u1"}}}` {
					t.Fatalf("%s GraphQL POST: body=%q miss=%+v", testName, body, miss)
				}
			}
			mm.ServeExactPool(models.PoolKeyNone, names)
		}
	})
}

// TestPerTestOutsideSpend_TwoEqualWritesInOneTestSecondRefused verifies that across protocols and doors, a start-up/worker write answers once in a
// test and refuses a second equal write in the same test, while still
// answering fresh in a later test.
func TestPerTestOutsideSpend_TwoEqualWritesInOneTestSecondRefused(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")

	httpPost := makeOutsideHTTPMock("w-http-post", time.Second, "POST", "http://deps/orders", `{"sku":"A"}`, `{"id":1}`, map[string]string{"Host": "deps", "Content-Type": "application/json"})
	httpPut := makeOutsideHTTPMock("w-http-put", 2*time.Second, "PUT", "http://deps/items/1", `{"qty":2}`, `{"ok":true}`, map[string]string{"Host": "deps", "Content-Type": "application/json"})
	httpDel := makeOutsideHTTPMock("w-http-del", 3*time.Second, "DELETE", "http://deps/items/1", "", `{"ok":true}`, map[string]string{"Host": "deps"})

	http2Post := &models.Mock{
		Version: models.GetVersion(),
		Name:    "w-h2-post",
		Kind:    models.HTTP2,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: exactT0.Add(4 * time.Second),
			ResTimestampMock: exactT0.Add(4*time.Second + time.Millisecond),
			HTTP2Req:         &models.HTTP2Req{Method: "POST", URL: "/rpc/CreateOrder"},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession, LifetimeDerived: true},
	}

	pgWrite := &models.Mock{
		Version: models.GetVersion(),
		Name:    "w-pg-insert",
		Kind:    models.PostgresV3,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: exactT0.Add(5 * time.Second),
			ResTimestampMock: exactT0.Add(5*time.Second + time.Millisecond),
			PostgresV3: &models.PostgresV3Spec{
				Type:  models.PostgresV3TypeQuery,
				Query: &models.PostgresV3QuerySpec{Class: "write", SQLNormalized: "INSERT INTO orders VALUES ($1)"},
			},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession, LifetimeDerived: true},
	}

	mysqlWrite := makeOutsideMySQLMock("w-mysql-insert", 6*time.Second, "INSERT INTO orders VALUES (1)")
	mongoWrite := makeOutsideMongoMock("w-mongo-insert", 7*time.Second, `{"insert":"orders","documents":[{"id":1}],"$db":"app"}`)
	genericUnknown := &models.Mock{
		Version: models.GetVersion(),
		Name:    "w-generic",
		Kind:    models.GENERIC,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: exactT0.Add(8 * time.Second),
			ResTimestampMock: exactT0.Add(8*time.Second + time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession, LifetimeDerived: true},
	}

	// Even a GET registered via RegisterWriteKind must fail closed as a write.
	customKind := models.Kind("PerTestOutsideWriteKindTest")
	t.Cleanup(models.RegisterWriteKind(customKind, func(*models.Mock) (string, bool) {
		return "PerTestOutsideWriteKindTest write", true
	}))
	registeredWrite := &models.Mock{
		Version: models.GetVersion(),
		Name:    "w-registered-write",
		Kind:    customKind,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks", models.MetadataCuratedReadOnlyKey: "true"},
			ReqTimestampMock: exactT0.Add(9 * time.Second),
			ResTimestampMock: exactT0.Add(9*time.Second + time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession, LifetimeDerived: true},
	}

	writes := []*models.Mock{httpPost, httpPut, httpDel, http2Post, pgWrite, mysqlWrite, mongoWrite, genericUnknown, registeredWrite}
	names := make([]string, len(writes))
	for i, w := range writes {
		names[i] = w.Name
	}

	doors := []struct {
		name    string
		consume func(mm *MockManager, mk *models.Mock) bool
	}{
		{"DeleteFilteredMock", func(mm *MockManager, mk *models.Mock) bool { return mm.DeleteFilteredMock(*mk) }},
		{"DeleteUnFilteredMock", func(mm *MockManager, mk *models.Mock) bool { return mm.DeleteUnFilteredMock(*mk) }},
		{"MarkMockAsUsed", func(mm *MockManager, mk *models.Mock) bool { return mm.MarkMockAsUsed(*mk) }},
		{"SpendByKind", func(mm *MockManager, mk *models.Mock) bool { return mm.SpendByKind(mk) }},
	}

	for _, door := range doors {
		t.Run(door.name, func(t *testing.T) {
			mm := stagedManager(t, nil, writes)
			mm.ServeExactBackground(models.RecordedWithS12Routing, nil, names)
			mm.ServeExactWorker(names)
			mm.ServeExactTest("test-2", nil)

			for _, w := range writes {
				if !door.consume(mm, w) {
					t.Fatalf("test-2 first %s of %s was refused", door.name, w.Name)
				}
				if !mm.MockSpent(w.Name) {
					t.Fatalf("test-2 MockSpent(%s) = false after first write consume", w.Name)
				}
				if door.consume(mm, w) {
					t.Fatalf("test-2 second equal %s of write %s was wrongly served", door.name, w.Name)
				}
			}

			// Next test starts fresh: each write answers once again and refuses the second.
			mm.ServeExactTest("test-5", nil)
			for _, w := range writes {
				if mm.MockSpent(w.Name) {
					t.Fatalf("test-5 MockSpent(%s) = true before first consume in test-5", w.Name)
				}
				if !door.consume(mm, w) {
					t.Fatalf("test-5 first %s of %s was refused", door.name, w.Name)
				}
				if door.consume(mm, w) {
					t.Fatalf("test-5 second equal %s of write %s was wrongly served", door.name, w.Name)
				}
			}
		})
	}

	t.Run("real_http_parser_second_POST_refused_in_same_test_fresh_in_next", func(t *testing.T) {
		post := makeOutsideHTTPMock("w-post-order", time.Second, "POST", "http://deps/orders", `{"sku":"A"}`, `{"id":1}`, map[string]string{"Host": "deps", "Content-Type": "application/json"})
		mm := stagedManager(t, nil, []*models.Mock{post})
		mm.ServeExactWorker([]string{post.Name})
		mm.ServeExactTest("test-2", nil)
		req := "POST /orders HTTP/1.1\r\nHost: deps\r\nContent-Type: application/json\r\nContent-Length: 11\r\n\r\n{\"sku\":\"A\"}"

		if body, miss := outsideHTTPCall(t, mm, req); body != `{"id":1}` {
			t.Fatalf("test-2 first POST /orders: body=%q miss=%+v", body, miss)
		}
		if body, miss := outsideHTTPCall(t, mm, req); body != "" {
			t.Fatalf("test-2 second equal POST /orders was wrongly answered: body=%q", body)
		} else if miss == nil || miss.Repeat == nil || miss.Repeat.Mock != post.Name {
			t.Fatalf("test-2 second POST /orders miss did not name %s: %+v", post.Name, miss)
		}
		mm.ServeExactTest("test-5", nil)
		if body, miss := outsideHTTPCall(t, mm, req); body != `{"id":1}` {
			t.Fatalf("test-5 first POST /orders: body=%q miss=%+v", body, miss)
		}
	})
}

// TestPerTestOutsideSpend_TwoEqualReadsInOneTestBothAnswered verifies that two equal reads matching a start-up/worker recording in the same test
// are both answered, and multiple recorded reads walk 1, 2, 2 in recorded
// order per test (starting fresh in each test).
func TestPerTestOutsideSpend_TwoEqualReadsInOneTestBothAnswered(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")

	httpGet := makeOutsideHTTPMock("r-http-get", time.Second, "GET", "http://deps/config", "", `{"env":"prod"}`, nil)
	httpHead := makeOutsideHTTPMock("r-http-head", 2*time.Second, "HEAD", "http://deps/health", "", "", nil)
	httpOpt := makeOutsideHTTPMock("r-http-opt", 3*time.Second, "OPTIONS", "http://deps/cors", "", "", nil)
	http2Get := &models.Mock{
		Version: models.GetVersion(),
		Name:    "r-h2-get",
		Kind:    models.HTTP2,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: exactT0.Add(4 * time.Second),
			ResTimestampMock: exactT0.Add(4*time.Second + time.Millisecond),
			HTTP2Req:         &models.HTTP2Req{Method: "GET", URL: "/v1/flags"},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession, LifetimeDerived: true},
	}
	pgRead := &models.Mock{
		Version: models.GetVersion(),
		Name:    "r-pg-select",
		Kind:    models.PostgresV3,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: exactT0.Add(5 * time.Second),
			ResTimestampMock: exactT0.Add(5*time.Second + time.Millisecond),
			PostgresV3: &models.PostgresV3Spec{
				Type:  models.PostgresV3TypeQuery,
				Query: &models.PostgresV3QuerySpec{Class: "read", SQLNormalized: "SELECT * FROM config"},
			},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession, LifetimeDerived: true},
	}
	mysqlRead := makeOutsideMySQLMock("r-mysql-select", 6*time.Second, "SELECT id FROM config")
	mongoRead := makeOutsideMongoMock("r-mongo-find", 7*time.Second, `{"find":"config","$db":"app"}`)

	reads := []*models.Mock{httpGet, httpHead, httpOpt, http2Get, pgRead, mysqlRead, mongoRead}
	names := make([]string, len(reads))
	for i, r := range reads {
		names[i] = r.Name
	}

	for _, evicting := range []bool{true, false} {
		label := "keeping_door"
		if evicting {
			label = "delete_door"
		}
		t.Run(label, func(t *testing.T) {
			mm := stagedManager(t, nil, reads)
			mm.ServeExactWorker(names)
			mm.ServeExactTest("test-2", nil)
			consume := func(mk *models.Mock) bool {
				if evicting {
					return mm.DeleteFilteredMock(*mk)
				}
				return mm.MarkMockAsUsed(*mk)
			}
			for _, r := range reads {
				if !consume(r) {
					t.Fatalf("test-2 first read of %s was refused", r.Name)
				}
				if !consume(r) {
					t.Fatalf("test-2 second equal read of %s in the same test was refused", r.Name)
				}
				if mm.MockSpent(r.Name) {
					t.Fatalf("test-2 MockSpent(%s) = true for read-only recording", r.Name)
				}
			}
			mm.ServeExactTest("test-5", nil)
			for _, r := range reads {
				if !consume(r) || !consume(r) {
					t.Fatalf("test-5 repeated reads of %s were refused", r.Name)
				}
			}
		})
	}

	t.Run("real_http_parser_single_and_multi_read_walk_1_2_2", func(t *testing.T) {
		r1 := makeOutsideHTTPMock("r-cfg-1", time.Second, "GET", "http://deps/config", "", "v1", nil)
		r2 := makeOutsideHTTPMock("r-cfg-2", 2*time.Second, "GET", "http://deps/config", "", "v2", nil)
		mm := stagedManager(t, nil, []*models.Mock{r1, r2})
		mm.ServeExactWorker([]string{r1.Name, r2.Name})
		req := "GET /config HTTP/1.1\r\nHost: deps\r\n\r\n"

		for _, tc := range []struct {
			testName string
			want     []string
		}{
			{"test-2", []string{"v1", "v2", "v2"}},
			{"test-5", []string{"v2", "v2", "v2"}},
		} {
			mm.ServeExactTest(tc.testName, nil)
			var got []string
			for i := 0; i < 3; i++ {
				body, miss := outsideHTTPCall(t, mm, req)
				if body == "" {
					t.Fatalf("%s call %d missed: %+v", tc.testName, i+1, miss)
				}
				got = append(got, body)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("%s GET /config sequence = %v, want %v", tc.testName, got, tc.want)
			}
		}
	})
}

// TestPerTestOutsideSpend_DeliveriesStaySingleUseAcrossRun verifies that
// broker message deliveries (Kafka Fetch with records, SQS ReceiveMessage with
// messages) and answersOnce recordings remain strictly single-use across the
// entire staging, even when listed in worker, curated reusable, or background
// pool scopes, and start fresh only on the next staging cycle.
func TestPerTestOutsideSpend_DeliveriesStaySingleUseAcrossRun(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")

	kafkaDeliv := makeKafkaFetchDeliveryMock("deliv-kafka", exactT0.Add(time.Second), true)
	sqsDeliv := makeSQSDeliveryMock("deliv-sqs", exactT0.Add(2*time.Second), true)
	trailWrite := makeOutsideHTTPMock("trail-once", 3*time.Second, "POST", "http://deps/audit", `{"e":1}`, `{"ok":true}`, nil)

	if !models.IsMessageDelivery(kafkaDeliv) || !models.IsMessageDelivery(sqsDeliv) {
		t.Fatal("precondition: fixtures must be message deliveries")
	}

	t.Run("worker_and_curated_reusable_deliveries_single_use", func(t *testing.T) {
		mm := stagedManager(t, nil, []*models.Mock{kafkaDeliv, sqsDeliv, trailWrite})
		names := []string{kafkaDeliv.Name, sqsDeliv.Name, trailWrite.Name}
		mm.ServeExactWorkerReusable(names, names)
		mm.SetPoolTrails(map[string]string{trailWrite.Name: "test-1"})

		mm.ServeExactTest("test-2", nil)
		for _, mk := range []*models.Mock{kafkaDeliv, sqsDeliv, trailWrite} {
			if !mm.DeleteFilteredMock(*mk) {
				t.Fatalf("test-2 first consume of %s failed", mk.Name)
			}
			if mm.DeleteFilteredMock(*mk) {
				t.Fatalf("test-2 second consume of %s wrongly succeeded", mk.Name)
			}
		}
		// Later test must still see deliveries and answersOnce as spent.
		mm.ServeExactTest("test-5", nil)
		for _, mk := range []*models.Mock{kafkaDeliv, sqsDeliv, trailWrite} {
			if !mm.MockSpent(mk.Name) {
				t.Fatalf("test-5 MockSpent(%s) = false, want true", mk.Name)
			}
			if mm.DeleteFilteredMock(*mk) || mm.MarkMockAsUsed(*mk) {
				t.Fatalf("test-5 reused single-use recording %s across tests", mk.Name)
			}
		}
		// Gap between tests must also refuse already-delivered messages.
		mm.ServeExactPool(models.PoolKeyNone, nil)
		for _, mk := range []*models.Mock{kafkaDeliv, sqsDeliv, trailWrite} {
			if mm.DeleteFilteredMock(*mk) || mm.MarkMockAsUsed(*mk) {
				t.Fatalf("gap reused single-use recording %s", mk.Name)
			}
		}
		// Next staging cycle starts fresh.
		mm.SetMocksWithWindow(nil, []*models.Mock{kafkaDeliv, sqsDeliv, trailWrite}, models.BaseTime, time.Now())
		mm.ServeExactWorkerReusable(names, names)
		mm.SetPoolTrails(map[string]string{trailWrite.Name: "test-1"})
		mm.ServeExactTest("test-2", nil)
		for _, mk := range []*models.Mock{kafkaDeliv, sqsDeliv, trailWrite} {
			if !mm.DeleteFilteredMock(*mk) {
				t.Fatalf("next staging cycle: first consume of %s failed", mk.Name)
			}
		}
	})

	t.Run("delivery_consumed_at_app_start_stays_spent_in_tests", func(t *testing.T) {
		mm := stagedManager(t, nil, []*models.Mock{kafkaDeliv, sqsDeliv})
		names := []string{kafkaDeliv.Name, sqsDeliv.Name}
		mm.ServeExactBackground(models.RecordedWithS12Routing, names, nil)
		mm.ServeExactPool(models.PoolKeyNone, names)

		if !mm.DeleteFilteredMock(*kafkaDeliv) || !mm.MarkMockAsUsed(*sqsDeliv) {
			t.Fatal("app start consume of deliveries failed")
		}
		mm.ServeExactTest("test-2", nil)
		if mm.DeleteFilteredMock(*kafkaDeliv) || mm.MarkMockAsUsed(*sqsDeliv) {
			t.Fatal("delivery consumed at app start was wrongly re-served in test-2")
		}
	})
}

// TestPerTestOutsideSpend_TwoTestsAtOnce verifies that overlapping test
// views (HoldToRound), ServeExactTestConcurrent, and concurrent goroutines
// under -race isolate per-test write spends, allow concurrent reads, and keep
// deliveries strictly single-use across overlapping tests.
func TestPerTestOutsideSpend_TwoTestsAtOnce(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")

	t.Run("overlapping_held_views_both_orders", func(t *testing.T) {
		for _, bFirst := range []bool{false, true} {
			name := "A_before_B"
			if bFirst {
				name = "B_before_A"
			}
			t.Run(name, func(t *testing.T) {
				tok := makeOutsideHTTPMock("startup-token", time.Second, "POST", "http://deps/oauth/token", "grant_type=client_credentials", `{"access_token":"tok"}`, nil)
				deliv := makeSQSDeliveryMock("deliv-sqs", exactT0.Add(2*time.Second), false)
				mm := stagedManager(t, nil, []*models.Mock{tok, deliv})
				mm.ServeExactWorker([]string{tok.Name, deliv.Name})

				// Open test-A and hold two calls to test-A's view.
				mm.ServeExactTest("test-A", nil)
				heldA1, _ := mm.HoldToRound(mm.MarkCallRound())
				heldA2, _ := mm.HoldToRound(mm.MarkCallRound())

				// Open test-B while test-A's calls are still in flight.
				mm.ServeExactTest("test-B", nil)

				if bFirst {
					if !mm.DeleteFilteredMock(*tok) {
						t.Fatal("test-B first token refresh failed")
					}
					if !heldA1.DeleteFilteredMock(*tok) {
						t.Fatal("test-A held call token refresh was blocked by test-B's spend")
					}
				} else {
					if !heldA1.DeleteFilteredMock(*tok) {
						t.Fatal("test-A held call token refresh failed")
					}
					if !mm.DeleteFilteredMock(*tok) {
						t.Fatal("test-B token refresh was blocked by test-A's held spend")
					}
				}
				// Second write in either test-A or test-B must be refused.
				if heldA2.DeleteFilteredMock(*tok) {
					t.Fatal("test-A second held token refresh wrongly succeeded")
				}
				if mm.DeleteFilteredMock(*tok) {
					t.Fatal("test-B second token refresh wrongly succeeded")
				}

				// Delivery across overlapping test-A and test-B: only one may win.
				wonA := heldA1.DeleteFilteredMock(*deliv)
				wonB := mm.DeleteFilteredMock(*deliv)
				if wonA == wonB {
					t.Fatalf("overlapping delivery served to both or neither: wonA=%v wonB=%v", wonA, wonB)
				}
			})
		}
	})

	t.Run("concurrent_goroutines_race_free", func(t *testing.T) {
		const workers = 16
		writeMk := makeOutsideHTTPMock("race-write", time.Second, "POST", "http://deps/orders", `{"x":1}`, `{"ok":true}`, nil)
		readMk := makeOutsideHTTPMock("race-read", 2*time.Second, "GET", "http://deps/config", "", `{"ok":true}`, nil)
		delivMk := makeKafkaFetchDeliveryMock("race-deliv", exactT0.Add(3*time.Second), false)

		mm := stagedManager(t, nil, []*models.Mock{writeMk, readMk, delivMk})
		mm.ServeExactWorker([]string{writeMk.Name, readMk.Name, delivMk.Name})
		mm.ServeExactTest("test-A", nil)

		heldAs := make([]integrations.MockMemDb, workers/2)
		for i := range heldAs {
			heldAs[i], _ = mm.HoldToRound(mm.MarkCallRound())
		}
		mm.ServeExactTest("test-B", nil)

		start := make(chan struct{})
		var writeWinsA, writeWinsB, readWins, delivWins atomic.Int32
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				<-start
				var db integrations.MockMemDb = mm
				isA := id < workers/2
				if isA {
					db = heldAs[id]
				}
				if db.DeleteFilteredMock(*writeMk) {
					if isA {
						writeWinsA.Add(1)
					} else {
						writeWinsB.Add(1)
					}
				}
				if db.MarkMockAsUsed(*readMk) {
					readWins.Add(1)
				}
				if db.DeleteFilteredMock(*delivMk) {
					delivWins.Add(1)
				}
			}(i)
		}
		close(start)
		wg.Wait()

		if writeWinsA.Load() != 1 || writeWinsB.Load() != 1 {
			t.Fatalf("concurrent write wins: A=%d B=%d, want 1 and 1", writeWinsA.Load(), writeWinsB.Load())
		}
		if readWins.Load() != workers {
			t.Fatalf("concurrent read wins = %d, want %d", readWins.Load(), workers)
		}
		if delivWins.Load() != 1 {
			t.Fatalf("concurrent delivery wins across two tests = %d, want 1", delivWins.Load())
		}
	})

	t.Run("ServeExactTestConcurrent_shared_cand_once_startup_per_test", func(t *testing.T) {
		cand := exactMock("shared-cand", 0, models.LifetimePerTest)
		tok := makeOutsideHTTPMock("startup-token", time.Second, "POST", "http://deps/oauth/token", "grant_type=client_credentials", `{"access_token":"tok"}`, nil)
		mm := stagedManager(t, []*models.Mock{cand}, []*models.Mock{tok})
		mm.ServeExactWorker([]string{tok.Name})

		mm.ServeExactTestConcurrent("test-A", nil, []*models.Mock{cand})
		if !mm.DeleteFilteredMock(*cand) {
			t.Fatal("test-A failed to claim shared cand")
		}
		if !mm.DeleteFilteredMock(*tok) {
			t.Fatal("test-A failed to consume startup-token")
		}

		mm.ServeExactTestConcurrent("test-B", nil, []*models.Mock{cand})
		if mm.DeleteFilteredMock(*cand) {
			t.Fatal("test-B wrongly re-claimed shared cand owned by test-A")
		}
		if !mm.DeleteFilteredMock(*tok) {
			t.Fatal("test-B failed to consume startup-token once per test")
		}
	})
}

// TestPerTestOutsideSpend_GraphQLReadAndMutationByPOST verifies that a GraphQL
// query sent by HTTP POST answers repeated equal calls inside the same test,
// while GraphQL mutations, subscriptions, ambiguous mixed documents, and
// batched POST bodies fail closed to once-per-test writes.
func TestPerTestOutsideSpend_GraphQLReadAndMutationByPOST(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")

	t.Run("real_http_parser_graphql_query_twice_in_one_test_and_mutation_refused", func(t *testing.T) {
		qBody := `{"query":"{ viewer { id } }"}`
		mBody := `{"query":"mutation CreateOrder { createOrder { id } }"}`
		gqlQuery := makeOutsideHTTPMock("gql-query", time.Second, "POST", "http://deps/graphql", qBody, `{"data":{"viewer":{"id":"u1"}}}`, map[string]string{"Host": "deps", "Content-Type": "application/json"})
		gqlMut := makeOutsideHTTPMock("gql-mut", 2*time.Second, "POST", "http://deps/graphql", mBody, `{"data":{"createOrder":{"id":"o1"}}}`, map[string]string{"Host": "deps", "Content-Type": "application/json"})

		mm := stagedManager(t, nil, []*models.Mock{gqlQuery, gqlMut})
		mm.ServeExactWorker([]string{gqlQuery.Name, gqlMut.Name})
		qReq := fmt.Sprintf("POST /graphql HTTP/1.1\r\nHost: deps\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(qBody), qBody)
		mReq := fmt.Sprintf("POST /graphql HTTP/1.1\r\nHost: deps\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(mBody), mBody)

		mm.ServeExactTest("test-2", nil)
		// Two equal GraphQL reads by POST in one test: BOTH must be answered.
		for i := 1; i <= 2; i++ {
			if body, miss := outsideHTTPCall(t, mm, qReq); body != `{"data":{"viewer":{"id":"u1"}}}` {
				t.Fatalf("test-2 GraphQL query call %d: body=%q miss=%+v", i, body, miss)
			}
		}
		// Two equal GraphQL mutations by POST in one test: 1st answered, 2nd refused.
		if body, miss := outsideHTTPCall(t, mm, mReq); body != `{"data":{"createOrder":{"id":"o1"}}}` {
			t.Fatalf("test-2 GraphQL mutation call 1: body=%q miss=%+v", body, miss)
		}
		if body, _ := outsideHTTPCall(t, mm, mReq); body != "" {
			t.Fatalf("test-2 GraphQL mutation call 2 was wrongly answered: %q", body)
		}
		// Next test starts fresh for the mutation too.
		mm.ServeExactTest("test-5", nil)
		if body, miss := outsideHTTPCall(t, mm, mReq); body != `{"data":{"createOrder":{"id":"o1"}}}` {
			t.Fatalf("test-5 GraphQL mutation call 1: body=%q miss=%+v", body, miss)
		}
	})

	t.Run("graphql_classifier_edge_cases", func(t *testing.T) {
		cases := []struct {
			name string
			body string
			want bool
		}{
			{"shorthand_query", `{"query":"{ viewer { id } }"}`, true},
			{"named_query_with_vars_and_fragment", `{"query":"# comment\nfragment F on User { id }\nquery GetUser($id: ID!) { user(id: $id) { ...F } }"}`, true},
			{"query_with_mutation_word_in_string_arg", `{"query":"query { node(note: \"mutation\") { id } }"}`, true},
			{"mutation", `{"query":"mutation { createOrder { id } }"}`, false},
			{"subscription", `{"query":"subscription { orderAdded { id } }"}`, false},
			{"mixed_doc_no_operation_name", `{"query":"query A { a } mutation B { b }"}`, false},
			{"mixed_doc_selecting_query", `{"query":"query A { a } mutation B { b }","operationName":"A"}`, true},
			{"mixed_doc_selecting_mutation", `{"query":"query A { a } mutation B { b }","operationName":"B"}`, false},
			{"batched_array_fail_closed", `[{"query":"{ viewer { id } }"}]`, false},
			{"non_graphql_json", `{"sku":"A"}`, false},
			{"form_token_refresh", `grant_type=client_credentials`, false},
		}
		for _, tc := range cases {
			if got := isGraphQLReadBody(tc.body); got != tc.want {
				t.Errorf("%s: isGraphQLReadBody = %v, want %v", tc.name, got, tc.want)
			}
		}
	})
}

// TestPerTestOutsideSpend_MultiRecordingOrderAcrossTestsAndWithinTest verifies
// that multiple equal start-up/worker recordings (r1, r2, r3) preserve their
// recorded order across tests (r1, r2, r3, r3) and within a test (r1, r2, r2)
// for HTTP GET, HTTP POST token refresh, MySQL SELECT, Mongo find, and
// PostgreSQL SELECT.
func TestPerTestOutsideSpend_MultiRecordingOrderAcrossTestsAndWithinTest(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")

	t.Run("http_get_flags_across_4_tests", func(t *testing.T) {
		r1 := makeOutsideHTTPMock("flag-1", time.Second, "GET", "http://deps/flags", "", "v1", nil)
		r2 := makeOutsideHTTPMock("flag-2", 2*time.Second, "GET", "http://deps/flags", "", "v2", nil)
		r3 := makeOutsideHTTPMock("flag-3", 3*time.Second, "GET", "http://deps/flags", "", "v3", nil)
		mm := stagedManager(t, nil, []*models.Mock{r1, r2, r3})
		mm.ServeExactWorker([]string{r1.Name, r2.Name, r3.Name})
		req := "GET /flags HTTP/1.1\r\nHost: deps\r\n\r\n"

		var got []string
		for n := 1; n <= 4; n++ {
			mm.ServeExactTest(fmt.Sprintf("test-%d", n), nil)
			body, miss := outsideHTTPCall(t, mm, req)
			if body == "" {
				t.Fatalf("test-%d GET /flags missed: %+v", n, miss)
			}
			got = append(got, body)
		}
		if want := []string{"v1", "v2", "v3", "v3"}; !slices.Equal(got, want) {
			t.Fatalf("GET /flags across 4 tests = %v, want %v", got, want)
		}
	})

	t.Run("http_post_token_refresh_two_recordings_across_3_tests", func(t *testing.T) {
		tok1 := makeOutsideHTTPMock("tok-1", time.Second, "POST", "http://deps/oauth/token", "grant_type=client_credentials", `{"t":"1"}`, map[string]string{"Host": "deps", "Content-Type": "application/x-www-form-urlencoded"})
		tok2 := makeOutsideHTTPMock("tok-2", 2*time.Second, "POST", "http://deps/oauth/token", "grant_type=client_credentials", `{"t":"2"}`, map[string]string{"Host": "deps", "Content-Type": "application/x-www-form-urlencoded"})
		mm := stagedManager(t, nil, []*models.Mock{tok1, tok2})
		mm.ServeExactWorker([]string{tok1.Name, tok2.Name})
		req := "POST /oauth/token HTTP/1.1\r\nHost: deps\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: 29\r\n\r\ngrant_type=client_credentials"

		var got []string
		for n := 1; n <= 3; n++ {
			mm.ServeExactTest(fmt.Sprintf("test-%d", n), nil)
			body, miss := outsideHTTPCall(t, mm, req)
			if body == "" {
				t.Fatalf("test-%d POST /oauth/token missed: %+v", n, miss)
			}
			got = append(got, body)
		}
		if want := []string{`{"t":"1"}`, `{"t":"2"}`, `{"t":"2"}`}; !slices.Equal(got, want) {
			t.Fatalf("POST /oauth/token across 3 tests = %v, want %v", got, want)
		}
		// Second equal POST in test-3 must be refused.
		if body, _ := outsideHTTPCall(t, mm, req); body != "" {
			t.Fatalf("test-3 second POST /oauth/token was wrongly answered: %q", body)
		}
	})

	for _, proto := range []struct {
		name string
		kind models.Kind
		make func(name string, at time.Duration) *models.Mock
	}{
		{"mysql_select", models.MySQL, func(name string, at time.Duration) *models.Mock {
			return makeOutsideMySQLMock(name, at, "SELECT id FROM config")
		}},
		{"mongo_find", models.Mongo, func(name string, at time.Duration) *models.Mock {
			return makeOutsideMongoMock(name, at, `{"find":"config","$db":"app"}`)
		}},
		{"postgres_select", models.PostgresV3, func(name string, at time.Duration) *models.Mock {
			return &models.Mock{
				Version: models.GetVersion(),
				Name:    name,
				Kind:    models.PostgresV3,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks"},
					ReqTimestampMock: exactT0.Add(at),
					ResTimestampMock: exactT0.Add(at + time.Millisecond),
					PostgresV3: &models.PostgresV3Spec{
						Type:  models.PostgresV3TypeQuery,
						Query: &models.PostgresV3QuerySpec{Class: "read", SQLNormalized: "SELECT * FROM jobs"},
					},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession, LifetimeDerived: true},
			}
		}},
	} {
		t.Run(proto.name+"_across_4_tests_and_within_one_test", func(t *testing.T) {
			// 1) r1, r2, r3 across 4 tests -> r1, r2, r3, r3.
			r1 := proto.make("r1", time.Second)
			r2 := proto.make("r2", 2*time.Second)
			r3 := proto.make("r3", 3*time.Second)
			mm := stagedManager(t, nil, []*models.Mock{r1, r2, r3})
			mm.ServeExactWorker([]string{"r1", "r2", "r3"})

			pickAndConsume := func(evicts bool) string {
				mocks, err := mm.GetSessionScopedMocks()
				if err != nil {
					t.Fatalf("GetSessionScopedMocks: %v", err)
				}
				for _, mk := range mocks {
					if mk.Kind != proto.kind {
						continue
					}
					var ok bool
					if evicts {
						ok = mm.DeleteFilteredMock(*mk)
					} else {
						ok = mm.MarkMockAsUsed(*mk)
					}
					if ok {
						return mk.Name
					}
				}
				return "miss"
			}

			var across []string
			for n := 1; n <= 4; n++ {
				mm.ServeExactTest(fmt.Sprintf("test-%d", n), nil)
				across = append(across, pickAndConsume(true))
			}
			if want := []string{"r1", "r2", "r3", "r3"}; !slices.Equal(across, want) {
				t.Fatalf("%s across 4 tests = %v, want %v", proto.name, across, want)
			}

			// 2) r1, r2 called 3 times inside ONE test -> r1, r2, r2 (both delete and keeping doors).
			for _, evicts := range []bool{true, false} {
				mm2 := stagedManager(t, nil, []*models.Mock{proto.make("r1", time.Second), proto.make("r2", 2*time.Second)})
				mm2.ServeExactWorker([]string{"r1", "r2"})
				mm2.ServeExactTest("test-1", nil)
				var within []string
				for i := 0; i < 3; i++ {
					mocks, _ := mm2.GetSessionScopedMocks()
					for _, mk := range mocks {
						if mk.Kind != proto.kind {
							continue
						}
						var ok bool
						if evicts {
							ok = mm2.DeleteFilteredMock(*mk)
						} else {
							ok = mm2.MarkMockAsUsed(*mk)
						}
						if ok {
							within = append(within, mk.Name)
							break
						}
					}
				}
				if want := []string{"r1", "r2", "r2"}; !slices.Equal(within, want) {
					t.Fatalf("%s within one test (evicts=%v) = %v, want %v", proto.name, evicts, within, want)
				}
			}
		})
	}
}

// TestPerTestOutsideSpend_PoolReadBetweenTestsSettlingInTestDoesNotConsumeTestAnswer
// verifies that a background-pool call read between tests whose delete settles
// after the next test opens spends staging-wide (in outsideState.spent) rather
// than spending the newly opened test's per-test view.
func TestPerTestOutsideSpend_PoolReadBetweenTestsSettlingInTestDoesNotConsumeTestAnswer(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	tok := makeOutsideHTTPMock("pool-tok", time.Second, "POST", "http://deps/oauth/token", "grant_type=client_credentials", `{"access_token":"tok"}`, nil)
	mm := stagedManager(t, nil, []*models.Mock{tok})
	mm.ServeExactBackground(models.RecordedWithS12Routing, []string{tok.Name}, nil)
	mm.ServeExactPool(models.PoolKeyNone, []string{tok.Name})

	// Hold a call read between tests, then open test-1 before its delete lands.
	heldBetween, _ := mm.HoldToRound(mm.MarkCallRound())
	mm.ServeExactTest("test-1", nil)

	if !heldBetween.DeleteUnFilteredMock(*tok) {
		t.Fatal("between-tests held call could not consume pool-tok after test-1 opened")
	}
	// test-1's own equal call must STILL be answered once, then refuse a second.
	if !mm.DeleteFilteredMock(*tok) {
		t.Fatal("test-1's own equal call was wrongly consumed by the late between-tests settle")
	}
	if mm.DeleteFilteredMock(*tok) {
		t.Fatal("test-1's second equal POST was wrongly answered")
	}
}
