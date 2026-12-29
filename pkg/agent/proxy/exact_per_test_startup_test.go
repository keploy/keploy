package proxy

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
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
// (even after being consumed at app start) across both worker and background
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
				tok := makeOutsideHTTPMock("startup-token", time.Second, "POST", "http://deps/auth.Svc/CreateToken", "grant_type=client_credentials", `{"access_token":"tok-1"}`, map[string]string{"Host": "deps", "Content-Type": "application/x-www-form-urlencoded"})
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

	httpPost := makeOutsideHTTPMock("w-http-post", time.Second, "POST", "http://deps/rpc/CreateOrder", `{"sku":"A"}`, `{"id":1}`, map[string]string{"Host": "deps", "Content-Type": "application/json"})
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

	writes := []*models.Mock{httpPost, httpPut, httpDel, http2Post, pgWrite, mysqlWrite, mongoWrite, registeredWrite}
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
		post := makeOutsideHTTPMock("w-post-order", time.Second, "POST", "http://deps/rpc/CreateOrder", `{"sku":"A"}`, `{"id":1}`, map[string]string{"Host": "deps", "Content-Type": "application/json"})
		mm := stagedManager(t, nil, []*models.Mock{post})
		mm.ServeExactWorker([]string{post.Name})
		mm.ServeExactTest("test-2", nil)
		req := "POST /rpc/CreateOrder HTTP/1.1\r\nHost: deps\r\nContent-Type: application/json\r\nContent-Length: 11\r\n\r\n{\"sku\":\"A\"}"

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
				tok := makeOutsideHTTPMock("startup-token", time.Second, "PUT", "http://deps/oauth/token", "grant_type=client_credentials", `{"access_token":"tok"}`, nil)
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
		writeMk := makeOutsideHTTPMock("race-write", time.Second, "PUT", "http://deps/orders", `{"x":1}`, `{"ok":true}`, nil)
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
// query (single or batched array of queries) sent by HTTP POST answers
// repeated equal calls inside the same test, mutations and subscriptions spend
// once per test, and ambiguous mixed or Apollo persisted queries stay unknown.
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
			{"batched_array_of_queries", `[{"query":"{ viewer { id } }"}]`, true},
			{"batched_array_with_mutation", `[{"query":"{ viewer { id } }"},{"query":"mutation { createOrder { id } }"}]`, false},
			{"apollo_persisted_query", `{"operationName":"GetUser","extensions":{"persistedQuery":{"version":1,"sha256Hash":"abc123"}}}`, false},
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
		tok1 := makeOutsideHTTPMock("tok-1", time.Second, "POST", "http://deps/auth.Svc/CreateToken", "grant_type=client_credentials", `{"t":"1"}`, map[string]string{"Host": "deps", "Content-Type": "application/x-www-form-urlencoded"})
		tok2 := makeOutsideHTTPMock("tok-2", 2*time.Second, "POST", "http://deps/auth.Svc/CreateToken", "grant_type=client_credentials", `{"t":"2"}`, map[string]string{"Host": "deps", "Content-Type": "application/x-www-form-urlencoded"})
		mm := stagedManager(t, nil, []*models.Mock{tok1, tok2})
		mm.ServeExactWorker([]string{tok1.Name, tok2.Name})
		req := "POST /auth.Svc/CreateToken HTTP/1.1\r\nHost: deps\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: 29\r\n\r\ngrant_type=client_credentials"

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
		// N=2 start-up writes allow at most 2 answers in test-3 (t2 first,
		// then t1 in recorded order), and the 3rd equal POST is refused.
		if body, miss := outsideHTTPCall(t, mm, req); miss != nil || body != `{"t":"1"}` {
			t.Fatalf("test-3 second POST /oauth/token = (%q, %+v), want {\"t\":\"1\"}", body, miss)
		}
		if body, _ := outsideHTTPCall(t, mm, req); body != "" {
			t.Fatalf("test-3 third POST /oauth/token was wrongly answered: %q", body)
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
	tok := makeOutsideHTTPMock("pool-tok", time.Second, "PUT", "http://deps/oauth/token", "grant_type=client_credentials", `{"access_token":"tok"}`, nil)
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

// TestPerTestOutsideSpend_StartupCursorCarriesIntoTests verifies that start-up
// calls made before the first test opens carry into test windows for both HTTP
// (GET and POST) and list-ordered kinds (MySQL SELECT and INSERT), including
// 2 and 3 start-up recordings with 0..3 used at start, one test run alone, and
// the first test opening while start-up calls are still running, while calls
// between tests after the first test never move the in-test order.
func TestPerTestOutsideSpend_StartupCursorCarriesIntoTests(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")

	t.Run("http_get_2_and_3_recordings_0_to_3_used_at_start", func(t *testing.T) {
		rawGet := "GET /health HTTP/1.1\r\nHost: deps\r\n\r\n"
		for _, nRec := range []int{2, 3} {
			for usedAtStart := 0; usedAtStart <= nRec; usedAtStart++ {
				t.Run(fmt.Sprintf("n%d_start%d", nRec, usedAtStart), func(t *testing.T) {
					var mocks []*models.Mock
					var names []string
					for i := 0; i < nRec; i++ {
						m := makeOutsideHTTPMock(fmt.Sprintf("h-%d", i), time.Duration(i+1)*time.Second,
							"GET", "http://deps/health", "", fmt.Sprintf("ans-%d", i),
							map[string]string{"Host": "deps"})
						mocks = append(mocks, m)
						names = append(names, m.Name)
					}
					mm := stagedManager(t, nil, mocks)
					mm.ServeExactWorker(names)
					mm.ServeExactPool(models.PoolKeyNone, nil)

					for i := 0; i < usedAtStart; i++ {
						body, miss := outsideHTTPCall(t, mm, rawGet)
						want := fmt.Sprintf("ans-%d", i)
						if miss != nil || body != want {
							t.Fatalf("start call %d: body=%q miss=%+v, want %q", i, body, miss, want)
						}
					}

					// First test (even run alone as test-7) starts where start-up stopped.
					mm.ServeExactTest("test-7", nil)
					wantFirst := usedAtStart
					if wantFirst >= nRec {
						wantFirst = nRec - 1
					}
					got1, miss1 := outsideHTTPCall(t, mm, rawGet)
					if miss1 != nil || got1 != fmt.Sprintf("ans-%d", wantFirst) {
						t.Fatalf("test-7 call 1: body=%q miss=%+v, want ans-%d", got1, miss1, wantFirst)
					}
					for step := wantFirst + 1; step <= nRec; step++ {
						wantIdx := step
						if wantIdx >= nRec {
							wantIdx = nRec - 1
						}
						got, miss := outsideHTTPCall(t, mm, rawGet)
						if miss != nil || got != fmt.Sprintf("ans-%d", wantIdx) {
							t.Fatalf("test-7 step %d: body=%q miss=%+v, want ans-%d", step, got, miss, wantIdx)
						}
					}
				})
			}
		}
	})

	t.Run("http_first_test_opens_mid_startup", func(t *testing.T) {
		g1 := makeOutsideHTTPMock("idx-get-1", time.Second, "GET", "http://es/index", "", "404", map[string]string{"Host": "es"})
		p1 := makeOutsideHTTPMock("idx-put-1", 2*time.Second, "PUT", "http://es/index", `{"ok":true}`, "201", map[string]string{"Host": "es"})
		g2 := makeOutsideHTTPMock("idx-get-2", 3*time.Second, "GET", "http://es/index", "", "200", map[string]string{"Host": "es"})
		names := []string{g1.Name, p1.Name, g2.Name}
		mm := stagedManager(t, nil, []*models.Mock{g1, p1, g2})
		mm.ServeExactWorker(names)
		mm.ServeExactPool(models.PoolKeyNone, nil)

		rawGet := "GET /index HTTP/1.1\r\nHost: es\r\n\r\n"
		rawPut := "PUT /index HTTP/1.1\r\nHost: es\r\nContent-Length: 11\r\n\r\n{\"ok\":true}"
		if body, miss := outsideHTTPCall(t, mm, rawGet); miss != nil || body != "404" {
			t.Fatalf("startup GET 1: body=%q miss=%+v, want 404", body, miss)
		}
		if body, miss := outsideHTTPCall(t, mm, rawPut); miss != nil || body != "201" {
			t.Fatalf("startup PUT: body=%q miss=%+v, want 201", body, miss)
		}
		mm.ServeExactTest("test-1", nil)
		if body, miss := outsideHTTPCall(t, mm, rawGet); miss != nil || body != "200" {
			t.Fatalf("test-1 GET after mid-startup open: body=%q miss=%+v, want 200 (not 404)", body, miss)
		}
	})

	t.Run("inflight_startup_hold_to_round_settles_after_first_test_opens", func(t *testing.T) {
		// MySQL list-ordered start-up call read before test-1 opens (HoldToRound)
		// that commits AFTER ServeExactTest("test-1") must still mark r1 in
		// windowUsed and bump SharedGeneration so test-1 starts at r2.
		r1 := makeOutsideMySQLMock("m-1", time.Second, "SELECT id FROM cfg WHERE k = 1")
		r2 := makeOutsideMySQLMock("m-2", 2*time.Second, "SELECT id FROM cfg WHERE k = 1")
		mm := stagedManager(t, nil, []*models.Mock{r1, r2})
		mm.ServeExactWorker([]string{"m-1", "m-2"})
		mm.ServeExactPool(models.PoolKeyNone, nil)

		heldStart, _ := mm.HoldToRound(mm.MarkCallRound())
		mm.ServeExactTest("test-1", nil)
		genBefore, _ := mm.SharedGeneration(models.MySQL)
		if !heldStart.DeleteFilteredMock(*r1) {
			t.Fatal("in-flight start-up MySQL call could not settle m-1 after test-1 opened")
		}
		if genAfter, _ := mm.SharedGeneration(models.MySQL); genAfter == genBefore {
			t.Fatalf("SharedGeneration(MySQL) did not move after late start-up settle: %+v", genAfter)
		}
		list, _ := mm.GetSessionScopedMocks()
		var got string
		for _, mk := range list {
			if mk.Kind == models.MySQL && mm.DeleteFilteredMock(*mk) {
				got = mk.Name
				break
			}
		}
		if got != "m-2" {
			t.Fatalf("test-1 after late start-up MySQL settle got %q, want m-2", got)
		}
	})

	t.Run("http_post_write_2_and_3_recordings_0_to_3_used_at_start", func(t *testing.T) {
		rawPost := "POST /auth.Svc/CreateToken HTTP/1.1\r\nHost: auth\r\nContent-Length: 8\r\n\r\ngrant=cc"
		for _, nRec := range []int{2, 3} {
			for usedAtStart := 0; usedAtStart <= nRec; usedAtStart++ {
				t.Run(fmt.Sprintf("n%d_start%d", nRec, usedAtStart), func(t *testing.T) {
					var mocks []*models.Mock
					var names []string
					for i := 0; i < nRec; i++ {
						m := makeOutsideHTTPMock(fmt.Sprintf("tok-%d", i), time.Duration(i+1)*time.Second,
							"POST", "http://auth/auth.Svc/CreateToken", "grant=cc", fmt.Sprintf("t%d", i),
							map[string]string{"Host": "auth"})
						mocks = append(mocks, m)
						names = append(names, m.Name)
					}
					mm := stagedManager(t, nil, mocks)
					mm.ServeExactWorker(names)
					mm.ServeExactPool(models.PoolKeyNone, nil)
					for i := 0; i < usedAtStart; i++ {
						body, miss := outsideHTTPCall(t, mm, rawPost)
						if miss != nil || body != fmt.Sprintf("t%d", i) {
							t.Fatalf("startup POST %d: body=%q miss=%+v", i, body, miss)
						}
					}
					mm.ServeExactTest("test-1", nil)
					var got []string
					for i := 0; i < nRec; i++ {
						body, miss := outsideHTTPCall(t, mm, rawPost)
						if miss != nil {
							t.Fatalf("test-1 POST %d refused unexpectedly: %+v", i, miss)
						}
						got = append(got, body)
					}
					var want []string
					for i := usedAtStart; i < nRec; i++ {
						want = append(want, fmt.Sprintf("t%d", i))
					}
					if usedAtStart == nRec {
						want = append(want, fmt.Sprintf("t%d", nRec-1))
						for i := 0; i < nRec-1; i++ {
							want = append(want, fmt.Sprintf("t%d", i))
						}
					} else {
						for i := 0; i < usedAtStart; i++ {
							want = append(want, fmt.Sprintf("t%d", i))
						}
					}
					if !slices.Equal(got, want) {
						t.Fatalf("test-1 POST sequence = %v, want %v", got, want)
					}
					if body, miss := outsideHTTPCall(t, mm, rawPost); miss == nil {
						t.Fatalf("test-1 (%d+1)th POST wrongly answered %q; want refused", nRec, body)
					}
				})
			}
		}
	})

	t.Run("mysql_select_and_insert_2_and_3_recordings_0_to_3_used_at_start", func(t *testing.T) {
		for _, isWrite := range []bool{false, true} {
			for _, nRec := range []int{2, 3} {
				for usedAtStart := 0; usedAtStart <= nRec; usedAtStart++ {
					label := "select"
					sqlText := "SELECT id FROM cfg WHERE k = 1"
					if isWrite {
						label = "insert"
						sqlText = "INSERT INTO audit VALUES (1)"
					}
					t.Run(fmt.Sprintf("%s_n%d_start%d", label, nRec, usedAtStart), func(t *testing.T) {
						var mocks []*models.Mock
						var names []string
						for i := 0; i < nRec; i++ {
							m := makeOutsideMySQLMock(fmt.Sprintf("m-%d", i), time.Duration(i+1)*time.Second, sqlText)
							mocks = append(mocks, m)
							names = append(names, m.Name)
						}
						mm := stagedManager(t, nil, mocks)
						mm.ServeExactWorker(names)
						mm.ServeExactPool(models.PoolKeyNone, nil)
						pick := func() string {
							list, _ := mm.GetSessionScopedMocks()
							for _, mk := range list {
								if mk.Kind == models.MySQL && mm.DeleteFilteredMock(*mk) {
									return mk.Name
								}
							}
							return "miss"
						}
						for i := 0; i < usedAtStart; i++ {
							if got := pick(); got != fmt.Sprintf("m-%d", i) {
								t.Fatalf("start %d = %q, want m-%d", i, got, i)
							}
						}
						mm.ServeExactTest("test-1", nil)
						if !isWrite {
							wantFirst := usedAtStart
							if wantFirst >= nRec {
								wantFirst = nRec - 1
							}
							if got := pick(); got != fmt.Sprintf("m-%d", wantFirst) {
								t.Fatalf("SELECT test-1 call 1 = %q, want m-%d", got, wantFirst)
							}
							mm.ServeExactPool(models.PoolKeyNone, nil)
							_ = pick()
							mm.ServeExactTest("test-2", nil)
							wantNext := wantFirst + 1
							if wantNext >= nRec {
								wantNext = nRec - 1
							}
							if got := pick(); got != fmt.Sprintf("m-%d", wantNext) {
								t.Fatalf("SELECT test-2 after gap call = %q, want m-%d", got, wantNext)
							}
						} else {
							var got []string
							for i := 0; i < nRec+1; i++ {
								got = append(got, pick())
							}
							var want []string
							for i := usedAtStart; i < nRec; i++ {
								want = append(want, fmt.Sprintf("m-%d", i))
							}
							for i := 0; i < usedAtStart; i++ {
								want = append(want, fmt.Sprintf("m-%d", i))
							}
							want = append(want, "miss")
							if !slices.Equal(got, want) {
								t.Fatalf("INSERT test-1 sequence = %v, want %v", got, want)
							}
						}
					})
				}
			}
		}
	})
}

// TestPerTestOutsideSpend_WriteWrapOrderHTTPAndList verifies that when all
// start-up writes have already been used in the run, HTTP begins with the last
// recording and continues in recorded order (test-2 gets t1,t2; test-5 gets
// t2,t1 and 3rd refused) while list-ordered kinds begin with r1 in recorded
// order (3 MySQL INSERTs: tests 1-3 use r1,r2,r3; test-4 gets r1,r2,r3 and 4th
// refused, never falling order).
func TestPerTestOutsideSpend_WriteWrapOrderHTTPAndList(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")

	t.Run("http_two_post_tokens_across_tests", func(t *testing.T) {
		for _, bgRules := range []bool{false, true} {
			t.Run(fmt.Sprintf("bgRules=%v", bgRules), func(t *testing.T) {
				t1 := makeOutsideHTTPMock("tok-1", time.Second, "POST", "http://auth/auth.Svc/CreateToken", "grant=cc", "t1", map[string]string{"Host": "auth"})
				t2 := makeOutsideHTTPMock("tok-2", 2*time.Second, "POST", "http://auth/auth.Svc/CreateToken", "grant=cc", "t2", map[string]string{"Host": "auth"})
				mm := stagedManager(t, nil, []*models.Mock{t1, t2})
				if bgRules {
					mm.ServeExactBackground(models.RecordedWithS12Routing, nil, []string{t1.Name, t2.Name})
				}
				mm.ServeExactWorker([]string{t1.Name, t2.Name})
				mm.ServeExactPool(models.PoolKeyNone, nil)
				rawPost := "POST /auth.Svc/CreateToken HTTP/1.1\r\nHost: auth\r\nContent-Length: 8\r\n\r\ngrant=cc"

				mm.ServeExactTest("test-2", nil)
				b1, m1 := outsideHTTPCall(t, mm, rawPost)
				b2, m2 := outsideHTTPCall(t, mm, rawPost)
				if m1 != nil || m2 != nil || b1 != "t1" || b2 != "t2" {
					t.Fatalf("test-2 got (%q,%v), (%q,%v); want t1, t2", b1, m1, b2, m2)
				}
				if b3, m3 := outsideHTTPCall(t, mm, rawPost); m3 == nil {
					t.Fatalf("test-2 3rd POST wrongly answered %q; want refused", b3)
				}

				mm.ServeExactTest("test-5", nil)
				b1, m1 = outsideHTTPCall(t, mm, rawPost)
				b2, m2 = outsideHTTPCall(t, mm, rawPost)
				if m1 != nil || m2 != nil || b1 != "t2" || b2 != "t1" {
					t.Fatalf("test-5 got (%q,%v), (%q,%v); want t2, t1", b1, m1, b2, m2)
				}
				if b3, m3 := outsideHTTPCall(t, mm, rawPost); m3 == nil {
					t.Fatalf("test-5 3rd POST wrongly answered %q; want refused", b3)
				}
			})
		}
	})

	t.Run("mysql_three_inserts_recorded_order_never_falling", func(t *testing.T) {
		r1 := makeOutsideMySQLMock("r1", time.Second, "INSERT INTO orders VALUES (1)")
		r2 := makeOutsideMySQLMock("r2", 2*time.Second, "INSERT INTO orders VALUES (1)")
		r3 := makeOutsideMySQLMock("r3", 3*time.Second, "INSERT INTO orders VALUES (1)")
		mm := stagedManager(t, nil, []*models.Mock{r1, r2, r3})
		mm.ServeExactWorker([]string{"r1", "r2", "r3"})
		pick := func() string {
			list, _ := mm.GetSessionScopedMocks()
			for _, mk := range list {
				if mk.Kind == models.MySQL && mm.DeleteFilteredMock(*mk) {
					return mk.Name
				}
			}
			return "miss"
		}
		for i, want := range []string{"r1", "r2", "r3"} {
			mm.ServeExactTest(fmt.Sprintf("test-%d", i+1), nil)
			if got := pick(); got != want {
				t.Fatalf("test-%d got %q, want %q", i+1, got, want)
			}
		}
		mm.ServeExactTest("test-4", nil)
		var got []string
		for i := 0; i < 4; i++ {
			got = append(got, pick())
		}
		if want := []string{"r1", "r2", "r3", "miss"}; !slices.Equal(got, want) {
			t.Fatalf("test-4 got %v, want %v (recorded order, never falling r3,r2,r1)", got, want)
		}
	})
}

// TestPerTestOutsideSpend_ReadRegistrationAndUnknownNotice verifies that
// RegisterReadKind makes parser-declared reads (such as MySQL prepared SELECTs,
// Redis GET, gRPC reads) answer repeatedly with zero notices, while
// unknown-class recordings (Generic, unregistered gRPC, HTTP POST search)
// repeat their last answer with exactly one notice per staging and are never
// refused.
func TestPerTestOutsideSpend_ReadRegistrationAndUnknownNotice(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")

	t.Run("registered_read_kind_repeats_without_notice", func(t *testing.T) {
		readKind := models.Kind("OutsideRegisteredReadTest")
		t.Cleanup(models.RegisterReadKind(readKind, func(m *models.Mock) bool {
			return m != nil && strings.HasPrefix(m.Name, "rd-")
		}))
		core, logs := observer.New(zap.WarnLevel)
		mk := &models.Mock{
			Version: models.GetVersion(),
			Name:    "rd-prepared-select",
			Kind:    readKind,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: exactT0.Add(time.Second),
				ResTimestampMock: exactT0.Add(time.Second + time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession, LifetimeDerived: true},
		}
		mm := NewMockManager(nil, nil, zap.New(core))
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow(nil, []*models.Mock{mk}, models.BaseTime, time.Now())
		mm.ServeExactWorker([]string{mk.Name})
		mm.ServeExactTest("test-1", nil)
		for i := 0; i < 3; i++ {
			if !mm.DeleteFilteredMock(*mk) {
				t.Fatalf("registered read call %d refused", i)
			}
		}
		if logs.Len() != 0 {
			t.Fatalf("registered read emitted %d warnings, want 0", logs.Len())
		}
	})

	t.Run("unknown_class_generic_grpc_and_post_search_repeat_with_one_notice", func(t *testing.T) {
		core, logs := observer.New(zap.WarnLevel)
		gen1 := &models.Mock{
			Version: models.GetVersion(),
			Name:    "gen-1",
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: exactT0.Add(time.Second),
				ResTimestampMock: exactT0.Add(time.Second + time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession, LifetimeDerived: true},
		}
		grpc1 := &models.Mock{
			Version: models.GetVersion(),
			Name:    "grpc-1",
			Kind:    models.GRPC_EXPORT,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: exactT0.Add(2 * time.Second),
				ResTimestampMock: exactT0.Add(2*time.Second + time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession, LifetimeDerived: true},
		}
		postSearch := makeOutsideHTTPMock("post-search-1", 3*time.Second, "POST", "http://es/items/_search", `{"q":"a"}`, `{"hits":1}`, map[string]string{"Host": "es"})
		mocks := []*models.Mock{gen1, grpc1, postSearch}
		mm := NewMockManager(nil, nil, zap.New(core))
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, time.Now())
		mm.ServeExactWorker([]string{gen1.Name, grpc1.Name, postSearch.Name})
		mm.ServeExactTest("test-1", nil)

		// First call to each unknown recording produces 0 notices; repeats
		// produce exactly one notice per recording across the staging.
		for _, mk := range mocks {
			if !mm.DeleteFilteredMock(*mk) {
				t.Fatalf("unknown-class %s first call wrongly refused", mk.Name)
			}
		}
		if got := logs.FilterMessageSnippet("unknown read/write class").Len(); got != 0 {
			t.Fatalf("first non-repeated unknown-class calls emitted %d notices, want 0", got)
		}
		for _, mk := range mocks {
			for i := 1; i < 3; i++ {
				if !mm.DeleteFilteredMock(*mk) {
					t.Fatalf("unknown-class %s repeat call %d wrongly refused", mk.Name, i)
				}
			}
		}
		if got := logs.FilterMessageSnippet("unknown read/write class").Len(); got != len(mocks) {
			t.Fatalf("unknown-class notices = %d, want %d (exactly one per repeated recording)", got, len(mocks))
		}
	})

	t.Run("postgres_app_insert_refused_and_select_reused_and_persisted_graphql_and_embeddings_unknown", func(t *testing.T) {
		core, logs := observer.New(zap.WarnLevel)
		pgInsert := &models.Mock{
			Name: "pg-app-insert",
			Kind: models.PostgresV3,
			Spec: models.MockSpec{
				ReqTimestampMock: models.BaseTime.Add(time.Second),
				ResTimestampMock: models.BaseTime.Add(time.Second + time.Millisecond),
				PostgresV3: &models.PostgresV3Spec{
					Type: models.PostgresV3TypeQuery,
					Query: &models.PostgresV3QuerySpec{
						Class:         "APP",
						SQLNormalized: "INSERT INTO orders (id) VALUES ($1)",
					},
				},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}
		pgSelect := &models.Mock{
			Name: "pg-app-select",
			Kind: models.PostgresV3,
			Spec: models.MockSpec{
				ReqTimestampMock: models.BaseTime.Add(2 * time.Second),
				ResTimestampMock: models.BaseTime.Add(2*time.Second + time.Millisecond),
				PostgresV3: &models.PostgresV3Spec{
					Type: models.PostgresV3TypeQuery,
					Query: &models.PostgresV3QuerySpec{
						Class:         "APP",
						SQLNormalized: "SELECT id FROM users WHERE id = $1",
					},
				},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}
		persistedGQL := makeOutsideHTTPMock("gql-persisted", 3*time.Second, "POST", "http://deps/graphql",
			`{"operationName":"GetUser","extensions":{"persistedQuery":{"version":1,"sha256Hash":"abc123"}}}`,
			`{"data":{"user":{"id":"1"}}}`, map[string]string{"Host": "deps", "Content-Type": "application/json"})
		embeddings := makeOutsideHTTPMock("post-embeddings", 4*time.Second, "POST", "http://deps/v1/embeddings",
			`{"model":"text-embedding-3-small","input":"hello"}`,
			`{"data":[{"embedding":[0.1,0.2]}]}`, map[string]string{"Host": "deps", "Content-Type": "application/json"})

		mocks := []*models.Mock{pgInsert, pgSelect, persistedGQL, embeddings}
		mm := NewMockManager(nil, nil, zap.New(core))
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, time.Now())
		mm.ServeExactWorker([]string{pgInsert.Name, pgSelect.Name, persistedGQL.Name, embeddings.Name})
		mm.ServeExactTest("test-1", nil)

		// Postgres APP INSERT: 1st served, 2nd refused.
		if !mm.DeleteFilteredMock(*pgInsert) {
			t.Fatal("pg APP INSERT first call wrongly refused")
		}
		if mm.DeleteFilteredMock(*pgInsert) {
			t.Fatal("pg APP INSERT second call in same test must be refused")
		}
		// Postgres APP SELECT: served repeatedly without notice.
		for i := 0; i < 3; i++ {
			if !mm.DeleteFilteredMock(*pgSelect) {
				t.Fatalf("pg APP SELECT call %d wrongly refused", i+1)
			}
		}
		// Apollo persisted query & POST /v1/embeddings: served repeatedly with
		// one notice on repeat and never refused.
		for _, mk := range []*models.Mock{persistedGQL, embeddings} {
			for i := 0; i < 3; i++ {
				if !mm.DeleteFilteredMock(*mk) {
					t.Fatalf("%s call %d wrongly refused", mk.Name, i+1)
				}
			}
		}
		if got := logs.FilterMessageSnippet("unknown read/write class").Len(); got != 2 {
			t.Fatalf("unknown-class notices = %d, want 2 (persistedGQL + embeddings)", got)
		}
	})

	t.Run("aws_get_secret_and_algolia_queries_repeat_in_one_test", func(t *testing.T) {
		awsSecret := makeOutsideHTTPMock("aws-get-secret", time.Second, "POST", "https://secretsmanager.us-east-1.amazonaws.com/",
			`{"SecretId":"db"}`, `{"SecretString":"pw"}`,
			map[string]string{"Host": "secretsmanager.us-east-1.amazonaws.com", "X-Amz-Target": "secretsmanager.GetSecretValue"})
		algolia := makeOutsideHTTPMock("algolia-queries", 2*time.Second, "POST", "https://algolia.net/1/indexes/items/queries",
			`{"requests":[]}`, `{"results":[]}`,
			map[string]string{"Host": "algolia.net"})
		mm := stagedManager(t, nil, []*models.Mock{awsSecret, algolia})
		mm.ServeExactWorker([]string{awsSecret.Name, algolia.Name})
		mm.ServeExactTest("test-1", nil)
		for _, mk := range []*models.Mock{awsSecret, algolia} {
			for i := 0; i < 3; i++ {
				if !mm.DeleteFilteredMock(*mk) {
					t.Fatalf("%s call %d wrongly refused", mk.Name, i+1)
				}
			}
		}
	})

	t.Run("mongo_getmore_cursor_chain_drains_in_order_across_reloads_and_tests", func(t *testing.T) {
		makeMongo := func(name string, at time.Duration, sec string) *models.Mock {
			return &models.Mock{
				Name: name,
				Kind: models.Mongo,
				Spec: models.MockSpec{
					ReqTimestampMock: models.BaseTime.Add(at),
					ResTimestampMock: models.BaseTime.Add(at + time.Millisecond),
					MongoRequests: []models.MongoRequest{{
						Message: &models.MongoOpMessage{Sections: []string{sec}},
					}},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			}
		}
		findPage1 := makeMongo("mongo-find-p1", time.Second, `{ SectionSingle msg: {"find":"products","batchSize":100,"$db":"app"} }`)
		gmPage2 := makeMongo("mongo-getmore-p2", 2*time.Second, `{ SectionSingle msg: {"getMore":42,"collection":"products","$db":"app"} }`)
		gmPage3 := makeMongo("mongo-getmore-p3", 3*time.Second, `{ SectionSingle msg: {"getMore":42,"collection":"products","$db":"app"} }`)

		mm := stagedManager(t, nil, []*models.Mock{findPage1, gmPage2, gmPage3})
		mm.ServeExactWorker([]string{findPage1.Name, gmPage2.Name, gmPage3.Name})
		mm.ServeExactPool(models.PoolKeyNone, nil)

		drainChain := func(label string) {
			t.Helper()
			if !mm.MarkMockAsUsed(*findPage1) {
				t.Fatalf("%s: findPage1 refused", label)
			}
			var got []string
			for step := 0; step < 2; step++ {
				sess, err := mm.GetSessionMocks()
				if err != nil {
					t.Fatalf("%s step %d GetSessionMocks: %v", label, step, err)
				}
				var pick *models.Mock
				for _, mk := range sess {
					if mk.Name == gmPage2.Name || mk.Name == gmPage3.Name {
						pick = mk
						break
					}
				}
				if pick == nil {
					t.Fatalf("%s step %d: no getMore mock offered", label, step)
				}
				if !mm.MarkMockAsUsed(*pick) {
					t.Fatalf("%s step %d: MarkMockAsUsed(%s) refused", label, step, pick.Name)
				}
				got = append(got, pick.Name)
			}
			want := []string{gmPage2.Name, gmPage3.Name}
			if !slices.Equal(got, want) {
				t.Fatalf("%s: getMore chain = %v, want %v (page 2 must precede page 3)", label, got, want)
			}
		}

		// Drain full 3-page chain at app start, twice in test-1, partial in test-2,
		// and full chain again in test-3 (partial chain in test-2 must not truncate test-3).
		drainChain("startup")
		mm.ServeExactTest("test-1", nil)
		drainChain("test-1-reload-1")
		drainChain("test-1-reload-2")
		mm.ServeExactTest("test-2", nil)
		if !mm.MarkMockAsUsed(*findPage1) {
			t.Fatalf("test-2-partial: findPage1 refused")
		}
		sessPartial, err := mm.GetSessionMocks()
		if err != nil {
			t.Fatalf("test-2-partial GetSessionMocks: %v", err)
		}
		var firstPartial *models.Mock
		for _, mk := range sessPartial {
			if mk.Name == gmPage2.Name || mk.Name == gmPage3.Name {
				firstPartial = mk
				break
			}
		}
		if firstPartial == nil || firstPartial.Name != gmPage2.Name {
			t.Fatalf("test-2-partial: first getMore = %v, want %s", firstPartial, gmPage2.Name)
		}
		if !mm.MarkMockAsUsed(*firstPartial) {
			t.Fatalf("test-2-partial: gmPage2 refused")
		}
		mm.ServeExactTest("test-3", nil)
		drainChain("test-3-after-partial-test-2")
	})

	t.Run("mongo_getmore_unused_at_startup_partial_test1_full_test2", func(t *testing.T) {
		makeMongo := func(name string, at time.Duration, sec string) *models.Mock {
			return &models.Mock{
				Name: name,
				Kind: models.Mongo,
				Spec: models.MockSpec{
					ReqTimestampMock: models.BaseTime.Add(at),
					ResTimestampMock: models.BaseTime.Add(at + time.Millisecond),
					MongoRequests: []models.MongoRequest{{
						Message: &models.MongoOpMessage{Sections: []string{sec}},
					}},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			}
		}
		gmPage2 := makeMongo("partial-getmore-p2", 2*time.Second, `{ SectionSingle msg: {"getMore":99,"collection":"items","$db":"app"} }`)
		gmPage3 := makeMongo("partial-getmore-p3", 3*time.Second, `{ SectionSingle msg: {"getMore":99,"collection":"items","$db":"app"} }`)

		// Startup never consumes page 2 or page 3; test-1 reads only page 2 and closes.
		mm := stagedManager(t, nil, []*models.Mock{gmPage2, gmPage3})
		mm.ServeExactWorker([]string{gmPage2.Name, gmPage3.Name})
		mm.ServeExactTest("test-1", nil)
		if !mm.MarkMockAsUsed(*gmPage2) {
			t.Fatalf("test-1: gmPage2 refused")
		}
		// In test-2, page 2 (used in test-1, unseen in test-2) MUST still come before
		// page 3 (never used in run), so the chain drains [p2, p3] without losing page 2.
		mm.ServeExactTest("test-2", nil)
		var got []string
		for step := 0; step < 2; step++ {
			sess, err := mm.GetSessionMocks()
			if err != nil {
				t.Fatalf("test-2 step %d: %v", step, err)
			}
			var pick *models.Mock
			for _, mk := range sess {
				if mk.Name == gmPage2.Name || mk.Name == gmPage3.Name {
					pick = mk
					break
				}
			}
			if pick == nil {
				t.Fatalf("test-2 step %d: no getMore offered", step)
			}
			if !mm.MarkMockAsUsed(*pick) {
				t.Fatalf("test-2 step %d: %s refused", step, pick.Name)
			}
			got = append(got, pick.Name)
		}
		want := []string{gmPage2.Name, gmPage3.Name}
		if !slices.Equal(got, want) {
			t.Fatalf("partial test-2 chain = %v, want %v", got, want)
		}
	})

	t.Run("post_clickhouse_jsonrpc_soap_aws_qdrant_firebase_repeat_twice", func(t *testing.T) {
		core, logs := observer.New(zap.WarnLevel)
		chSelect := makeOutsideHTTPMock("ch-select", time.Second, "POST", "http://ch:8123/?database=app",
			"SELECT count() FROM events", "42", map[string]string{"Host": "ch:8123"})
		ethRPC := makeOutsideHTTPMock("eth-rpc", 2*time.Second, "POST", "https://mainnet.infura.io/v3/k",
			`{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}`, `{"jsonrpc":"2.0","id":1,"result":"0x1"}`,
			map[string]string{"Host": "mainnet.infura.io"})
		soapRates := makeOutsideHTTPMock("soap-rates", 3*time.Second, "POST", "https://fx.example/RateService.svc",
			"<soap:Envelope/>", "<soap:Envelope/>", map[string]string{"Host": "fx.example", "SOAPAction": "GetRates"})
		cognitoRead := makeOutsideHTTPMock("cognito-get", 4*time.Second, "POST", "https://cognito-idp.us-east-1.amazonaws.com/",
			`{"Username":"u"}`, `{"Username":"u"}`,
			map[string]string{"Host": "cognito-idp.us-east-1.amazonaws.com", "X-Amz-Target": "AWSCognitoIdentityProviderService.AdminGetUser"})
		qdrantScroll := makeOutsideHTTPMock("qdrant-scroll", 5*time.Second, "POST", "http://qdrant:6333/collections/c/points/scroll",
			`{"limit":10}`, `{"result":{}}`, map[string]string{"Host": "qdrant:6333"})
		firebaseLookup := makeOutsideHTTPMock("firebase-lookup", 6*time.Second, "POST", "https://identitytoolkit.googleapis.com/v1/accounts:lookup",
			`{"idToken":"t"}`, `{"users":[]}`, map[string]string{"Host": "identitytoolkit.googleapis.com"})
		plainOrder := makeOutsideHTTPMock("plain-order", 7*time.Second, "POST", "https://api.example/orders",
			`{"item":1}`, `{"id":1}`, map[string]string{"Host": "api.example"})
		awsExecStmt := makeOutsideHTTPMock("aws-exec-stmt", 8*time.Second, "POST", "https://dynamodb.us-east-1.amazonaws.com/",
			`{"Statement":"SELECT * FROM settings"}`, `{"Items":[]}`,
			map[string]string{"Host": "dynamodb.us-east-1.amazonaws.com", "X-Amz-Target": "DynamoDB_20120810.ExecuteStatement"})
		awsStartQuery := makeOutsideHTTPMock("aws-start-query", 9*time.Second, "POST", "https://athena.us-east-1.amazonaws.com/",
			`{"QueryString":"SELECT 1"}`, `{"QueryExecutionId":"q1"}`,
			map[string]string{"Host": "athena.us-east-1.amazonaws.com", "X-Amz-Target": "AmazonAthena.StartQueryExecution"})
		awsAdminInitAuth := makeOutsideHTTPMock("aws-admin-init-auth", 10*time.Second, "POST", "https://cognito-idp.us-east-1.amazonaws.com/",
			`{"AuthFlow":"ADMIN_USER_PASSWORD_AUTH"}`, `{"AuthenticationResult":{}}`,
			map[string]string{"Host": "cognito-idp.us-east-1.amazonaws.com", "X-Amz-Target": "AWSCognitoIdentityProviderService.AdminInitiateAuth"})
		putOrder := makeOutsideHTTPMock("put-order", 11*time.Second, "PUT", "https://api.example/orders/1",
			`{"item":1}`, `{"id":1}`, map[string]string{"Host": "api.example"})

		all := []*models.Mock{chSelect, ethRPC, soapRates, cognitoRead, qdrantScroll, firebaseLookup, plainOrder, awsExecStmt, awsStartQuery, awsAdminInitAuth, putOrder}
		names := make([]string, len(all))
		for i, mk := range all {
			names[i] = mk.Name
		}
		mm := NewMockManager(nil, nil, zap.New(core))
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow(nil, all, models.BaseTime, time.Now())
		mm.ServeExactWorker(names)
		mm.ServeExactTest("test-1", nil)

		// All 10 read/unknown POSTs (including plain POST /orders and AWS Execute/Start/AdminInitiate) answer twice in one test without refusal.
		for _, mk := range []*models.Mock{chSelect, ethRPC, soapRates, cognitoRead, qdrantScroll, firebaseLookup, plainOrder, awsExecStmt, awsStartQuery, awsAdminInitAuth} {
			if !mm.DeleteFilteredMock(*mk) || !mm.DeleteFilteredMock(*mk) {
				t.Fatalf("%s must answer twice in one test without refusal", mk.Name)
			}
		}
		// Known write (PUT /orders/1) spends once per test and refuses the second call.
		if !mm.DeleteFilteredMock(*putOrder) {
			t.Fatalf("putOrder first call refused")
		}
		if mm.DeleteFilteredMock(*putOrder) {
			t.Fatalf("putOrder second call in same test must be refused")
		}
		// 8 unknown-class calls (ethRPC, soapRates, qdrantScroll, firebaseLookup, plainOrder,
		// awsExecStmt, awsStartQuery, awsAdminInitAuth) log 1 notice each;
		// 2 read-class calls (chSelect, cognitoRead) log 0 notices.
		if got := logs.FilterMessageSnippet("unknown read/write class").Len(); got != 8 {
			t.Fatalf("unknown-class notices = %d, want 8", got)
		}

		// Real HTTP parser round-trip: every walk-table POST answers twice in one test.
		makeRaw := func(path, host, extraHdr, body string) string {
			return fmt.Sprintf("POST %s HTTP/1.1\r\nHost: %s\r\n%sContent-Length: %d\r\n\r\n%s", path, host, extraHdr, len(body), body)
		}
		realCases := []struct {
			name string
			req  string
			want string
		}{
			{"clickhouse", makeRaw("/?database=app", "ch:8123", "", "SELECT count() FROM events"), "42"},
			{"eth_jsonrpc", makeRaw("/v3/k", "mainnet.infura.io", "", `{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}`), `{"jsonrpc":"2.0","id":1,"result":"0x1"}`},
			{"soap_rates", makeRaw("/RateService.svc", "fx.example", "SOAPAction: GetRates\r\n", "<soap:Envelope/>"), "<soap:Envelope/>"},
			{"cognito_get", makeRaw("/", "cognito-idp.us-east-1.amazonaws.com", "X-Amz-Target: AWSCognitoIdentityProviderService.AdminGetUser\r\n", `{"Username":"u"}`), `{"Username":"u"}`},
			{"qdrant_scroll", makeRaw("/collections/c/points/scroll", "qdrant:6333", "", `{"limit":10}`), `{"result":{}}`},
			{"firebase_lookup", makeRaw("/v1/accounts:lookup", "identitytoolkit.googleapis.com", "", `{"idToken":"t"}`), `{"users":[]}`},
			{"aws_exec_stmt", makeRaw("/", "dynamodb.us-east-1.amazonaws.com", "X-Amz-Target: DynamoDB_20120810.ExecuteStatement\r\n", `{"Statement":"SELECT * FROM settings"}`), `{"Items":[]}`},
			{"aws_start_query", makeRaw("/", "athena.us-east-1.amazonaws.com", "X-Amz-Target: AmazonAthena.StartQueryExecution\r\n", `{"QueryString":"SELECT 1"}`), `{"QueryExecutionId":"q1"}`},
			{"aws_admin_init_auth", makeRaw("/", "cognito-idp.us-east-1.amazonaws.com", "X-Amz-Target: AWSCognitoIdentityProviderService.AdminInitiateAuth\r\n", `{"AuthFlow":"ADMIN_USER_PASSWORD_AUTH"}`), `{"AuthenticationResult":{}}`},
		}
		mm.ServeExactTest("test-2", nil)
		for _, rc := range realCases {
			for i := 1; i <= 2; i++ {
				if body, miss := outsideHTTPCall(t, mm, rc.req); body != rc.want {
					t.Fatalf("real HTTP %s call %d: body=%q miss=%+v, want %q", rc.name, i, body, miss, rc.want)
				}
			}
		}
	})

	t.Run("post_introspect_completions_jsonrpc_repeat_and_rpc_create_refused", func(t *testing.T) {
		core, logs := observer.New(zap.WarnLevel)
		introspect := makeOutsideHTTPMock("post-introspect", time.Second, "POST", "https://idp.example/oauth2/introspect",
			`token=abc`, `{"active":true}`, map[string]string{"Host": "idp.example"})
		completions := makeOutsideHTTPMock("post-completions", 2*time.Second, "POST", "https://api.openai.com/v1/chat/completions",
			`{"model":"gpt"}`, `{"choices":[]}`, map[string]string{"Host": "api.openai.com"})
		jsonrpc := makeOutsideHTTPMock("post-jsonrpc", 3*time.Second, "POST", "https://odoo.example/jsonrpc",
			`{"method":"call"}`, `{"result":[]}`, map[string]string{"Host": "odoo.example"})
		rpcWrite := makeOutsideHTTPMock("post-rpc-create", 4*time.Second, "POST", "https://svc.example/rpc/CreateOrder",
			`{"id":1}`, `{"ok":true}`, map[string]string{"Host": "svc.example"})

		mm := NewMockManager(nil, nil, zap.New(core))
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow(nil, []*models.Mock{introspect, completions, jsonrpc, rpcWrite}, models.BaseTime, time.Now())
		mm.ServeExactWorker([]string{introspect.Name, completions.Name, jsonrpc.Name, rpcWrite.Name})
		mm.ServeExactTest("test-1", nil)

		for _, mk := range []*models.Mock{introspect, completions, jsonrpc} {
			if !mm.DeleteFilteredMock(*mk) || !mm.DeleteFilteredMock(*mk) {
				t.Fatalf("%s must answer twice in one test without refusal", mk.Name)
			}
		}
		if !mm.DeleteFilteredMock(*rpcWrite) {
			t.Fatalf("rpcWrite first call refused")
		}
		if mm.DeleteFilteredMock(*rpcWrite) {
			t.Fatalf("rpcWrite second call in one test must be refused")
		}
		if got := logs.FilterMessageSnippet("unknown read/write class").Len(); got != 3 {
			t.Fatalf("unknown-class notices = %d, want 3 (introspect + completions + jsonrpc)", got)
		}
	})

	t.Run("outside_class_cache_invalidates_on_rule_change", func(t *testing.T) {
		kind := models.Kind("TestOutsideClassCacheInvalidation")
		mk := &models.Mock{
			Name: "custom-cached-1",
			Kind: kind,
			Spec: models.MockSpec{
				ReqTimestampMock: models.BaseTime.Add(time.Second),
				ResTimestampMock: models.BaseTime.Add(time.Second + time.Millisecond),
			},
		}
		st := &outsideState{epoch: 1}
		if got := st.classifyOutside(mk); got != models.OutsideCallUnknown {
			t.Fatalf("before registration: got %v, want OutsideCallUnknown", got)
		}
		unreg := models.RegisterReadKind(kind, func(m *models.Mock) bool { return m != nil && m.Name == mk.Name })
		if got := st.classifyOutside(mk); got != models.OutsideCallRead {
			unreg()
			t.Fatalf("after RegisterReadKind: got %v, want OutsideCallRead", got)
		}
		unreg()
		if got := st.classifyOutside(mk); got != models.OutsideCallUnknown {
			t.Fatalf("after unregister: got %v, want OutsideCallUnknown", got)
		}
	})
}

// BenchmarkOutside300Startup_MongoInTest measures 300 start-up MongoDB
// recordings (all used while the app starts) followed by 3,000 in-test
// MongoDB keyed lookups (each scanning GetSessionMocks twice).
func BenchmarkOutside300Startup_MongoInTest(b *testing.B) {
	b.Setenv(provenswitch.Env, "1")
	const nRec, nCalls = 300, 3000
	mocks := make([]*models.Mock, nRec)
	names := make([]string, nRec)
	for i := 0; i < nRec; i++ {
		section := fmt.Sprintf(`{ SectionSingle msg: {"find":"settings","filter":{"k":"%d"},"$db":"app"} }`, i)
		if i%5 == 0 {
			section = fmt.Sprintf(`{ SectionSingle msg: {"insert":"audit","documents":[{"k":"%d"}],"$db":"app"} }`, i)
		}
		m := &models.Mock{
			Name: fmt.Sprintf("mongo-start-%03d", i),
			Kind: models.Mongo,
			Spec: models.MockSpec{
				ReqTimestampMock: models.BaseTime.Add(time.Duration(i+1) * time.Millisecond),
				ResTimestampMock: models.BaseTime.Add(time.Duration(i+1)*time.Millisecond + 100*time.Microsecond),
				MongoRequests: []models.MongoRequest{{
					Message: &models.MongoOpMessage{Sections: []string{section}},
				}},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}
		mocks[i] = m
		names[i] = m.Name
	}
	mm := NewMockManager(nil, nil, zap.NewNop())
	b.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetMocksWithWindow(nil, mocks, models.BaseTime, time.Now())
	mm.ServeExactWorker(names)
	mm.ServeExactPool(models.PoolKeyNone, nil)
	// Use all 300 recordings during app start so every one enters st.windowUsed.
	for _, m := range mocks {
		if !mm.MarkMockAsUsed(*m) {
			b.Fatalf("app-start use of %s failed", m.Name)
		}
	}
	if st := mm.outsideNow(); st == nil || st.windowUsedN.Load() != nRec {
		var got int64
		if st != nil {
			got = st.windowUsedN.Load()
		}
		b.Fatalf("app-start windowUsedN = %d, want %d", got, nRec)
	}
	mm.ServeExactTest("bench-mongo-1", nil)

	b.ReportAllocs()
	b.ResetTimer()
	for iter := 0; iter < b.N; iter++ {
		for c := 0; c < nCalls; c++ {
			if _, err := mm.GetSessionMocks(); err != nil {
				b.Fatalf("call %d pass 1: %v", c, err)
			}
			if _, err := mm.GetSessionMocks(); err != nil {
				b.Fatalf("call %d pass 2: %v", c, err)
			}
		}
	}
}

// BenchmarkOutside20kStartup_OneShape measures 20,000 start-up HTTP
// recordings of one shape with 2,000 in-test calls (strict matching armed).
func BenchmarkOutside20kStartup_OneShape(b *testing.B) {
	benchmarkOutside20kStartup(b, 20000, 2000, false)
}

// BenchmarkOutside20kStartup_ManyShapes measures 20,000 start-up HTTP
// recordings across many distinct shapes with 2,000 in-test calls (strict
// matching armed).
func BenchmarkOutside20kStartup_ManyShapes(b *testing.B) {
	benchmarkOutside20kStartup(b, 20000, 2000, true)
}

func benchmarkOutside20kStartup(b *testing.B, nRec, nCalls int, manyShapes bool) {
	b.Helper()
	b.Setenv(provenswitch.Env, "1")
	mocks := make([]*models.Mock, nRec)
	names := make([]string, nRec)
	for i := 0; i < nRec; i++ {
		path := "/config"
		if manyShapes {
			path = fmt.Sprintf("/cfg/%d", i)
		}
		m := makeOutsideHTTPMock(fmt.Sprintf("w-%d", i), time.Duration(i+1)*time.Millisecond,
			"GET", "http://deps"+path, "", "ok", map[string]string{"Host": "deps"})
		mocks[i] = m
		names[i] = m.Name
	}
	mm := NewMockManager(nil, nil, zap.NewNop())
	b.Cleanup(mm.Close)
	prevVerify := exactViewVerify.Swap(false)
	b.Cleanup(func() { exactViewVerify.Store(prevVerify) })
	mm.SetExactMatching(true)
	mm.SetMocksWithWindow(nil, mocks, models.BaseTime, time.Now())
	mm.ServeExactWorker(names)
	mm.ServeExactTest("bench-1", nil)
	genBefore, _ := mm.SharedGeneration(models.HTTP)

	b.ReportAllocs()
	b.ResetTimer()
	for iter := 0; iter < b.N; iter++ {
		for c := 0; c < nCalls; c++ {
			mk := mocks[c%nRec]
			if !mm.MarkMockAsUsed(*mk) {
				b.Fatalf("call %d refused", c)
			}
		}
	}
	b.StopTimer()
	if genAfter, _ := mm.SharedGeneration(models.HTTP); genAfter != genBefore {
		b.Fatalf("SharedGeneration moved during HTTP start-up calls: before=%+v after=%+v", genBefore, genAfter)
	}
}

// TestShownOfDelGenAndReusableUnionInvalidation verifies that exactView's
// cached shownOf slice and cached reusable union drop deleted recordings
// immediately when TreeDb removes an entry, and stay consistent with
// exactViewVerify both off and on.
func TestShownOfDelGenAndReusableUnionInvalidation(t *testing.T) {
	for _, verify := range []bool{false, true} {
		t.Run(fmt.Sprintf("verify=%v", verify), func(t *testing.T) {
			prev := exactViewVerify.Swap(verify)
			t.Cleanup(func() { exactViewVerify.Store(prev) })
			t.Setenv(provenswitch.Env, "1")

			m1 := makeOutsideMySQLMock("m-1", 10*time.Millisecond, "SELECT 1")
			m2 := makeOutsideMySQLMock("m-2", 20*time.Millisecond, "SELECT 2")
			m3 := makeOutsideMySQLMock("m-3", 30*time.Millisecond, "INSERT INTO audit(k) VALUES ('a')")
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2, m3}, models.BaseTime, time.Now())
			mm.ServeExactWorker([]string{m1.Name, m2.Name, m3.Name})
			mm.ServeExactTest("t-1", nil)

			// Warm cached shownOf and cachedReusableUnion.
			got1, err := mm.GetUnFilteredMocks()
			if err != nil || len(got1) != 3 {
				t.Fatalf("warm GetUnFilteredMocks = len %d err=%v, want 3", len(got1), err)
			}
			got2, err := mm.GetUnFilteredMocks()
			if err != nil || len(got2) != 3 {
				t.Fatalf("cached GetUnFilteredMocks = len %d err=%v, want 3", len(got2), err)
			}
			// Mutating caller's returned slice must not corrupt cached backing array.
			got2[0] = nil
			got3, err := mm.GetUnFilteredMocks()
			if err != nil || len(got3) != 3 || got3[0] == nil {
				t.Fatalf("post-caller-mutate GetUnFilteredMocks corrupted cached slice: %+v", got3)
			}

			// Mark a read used (updates usedNames) and spend a write (updates spentNames).
			if !mm.MarkMockAsUsed(*m1) {
				t.Fatalf("expected read m-1 serve to succeed")
			}
			if !mm.MarkMockAsUsed(*m3) {
				t.Fatalf("expected write m-3 first serve to succeed")
			}
			if mm.MarkMockAsUsed(*m3) {
				t.Fatalf("expected write m-3 second serve in same test to be refused")
			}
			afterUse, err := mm.GetUnFilteredMocks()
			if err != nil {
				t.Fatalf("afterUse GetUnFilteredMocks err=%v", err)
			}
			// m-3 is spent in this test; m-2 (unused) must precede m-1 (used read).
			if len(afterUse) != 2 || afterUse[0].Name != "m-2" || afterUse[1].Name != "m-1" {
				names := make([]string, len(afterUse))
				for i, mk := range afterUse {
					names[i] = mk.Name
				}
				t.Fatalf("afterUse order = %v, want [m-2 m-1]", names)
			}

			// Removing m-2 from unfiltered and startup must invalidate cached shownOf via delGen.
			mm.unfiltered.deleteByName("m-2")
			if st := mm.startupTree(); st != nil {
				st.deleteByName("m-2")
			}
			afterDel, err := mm.GetUnFilteredMocks()
			if err != nil {
				t.Fatalf("afterDel GetUnFilteredMocks err=%v", err)
			}
			if len(afterDel) != 1 || afterDel[0].Name != "m-1" {
				names := make([]string, len(afterDel))
				for i, mk := range afterDel {
					names[i] = mk.Name
				}
				t.Fatalf("afterDel = %v, want [m-1]", names)
			}

			// Removing m-1 through deleteStartupMockFromRelaxed must also move delGen
			// so warm shownOf and reusableUnion drop it immediately.
			mm.unfiltered.deleteByName("m-1")
			if st := mm.startupTree(); st != nil {
				if !mm.deleteStartupMockFrom(st, *m1) {
					t.Fatalf("deleteStartupMockFrom(m-1) = false, want true")
				}
			}
			afterStartupDel, err := mm.GetUnFilteredMocks()
			if err != nil {
				t.Fatalf("afterStartupDel GetUnFilteredMocks err=%v", err)
			}
			if len(afterStartupDel) != 0 {
				names := make([]string, len(afterStartupDel))
				for i, mk := range afterStartupDel {
					names[i] = mk.Name
				}
				t.Fatalf("afterStartupDel = %v, want []", names)
			}
		})
	}

	// Verify cursor ordering via GetUnFilteredMocks for both dual-tier
	// (cachedReusableUnion.hasCursor) and single-tier (shownSliceMeta.hasCursor).
	for _, tc := range []struct {
		name     string
		lifetime models.Lifetime
	}{
		{name: "dual_tier_cachedReusableUnion", lifetime: models.LifetimeSession},
		{name: "single_tier_shownSliceHasCursor", lifetime: models.LifetimePerTest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			makeCursor := func(name string, at time.Duration, sec string) *models.Mock {
				return &models.Mock{
					Name: name,
					Kind: models.Mongo,
					Spec: models.MockSpec{
						ReqTimestampMock: models.BaseTime.Add(at),
						ResTimestampMock: models.BaseTime.Add(at + time.Millisecond),
						MongoRequests: []models.MongoRequest{{
							Message: &models.MongoOpMessage{Sections: []string{sec}},
						}},
					},
					TestModeInfo: models.TestModeInfo{Lifetime: tc.lifetime},
				}
			}
			p2 := makeCursor("cursor-p2", 2*time.Second, `{ SectionSingle msg: {"getMore":77,"collection":"items","$db":"app"} }`)
			p3 := makeCursor("cursor-p3", 3*time.Second, `{ SectionSingle msg: {"getMore":77,"collection":"items","$db":"app"} }`)
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetMocksWithWindow(nil, []*models.Mock{p2, p3}, models.BaseTime, time.Now())
			mm.ServeExactWorker([]string{p2.Name, p3.Name})
			mm.ServeExactTest("t-1", nil)
			if !mm.MarkMockAsUsed(*p2) {
				t.Fatalf("t-1: p2 refused")
			}
			mm.ServeExactTest("t-2", nil)
			got, err := mm.GetUnFilteredMocks()
			if err != nil {
				t.Fatalf("t-2 GetUnFilteredMocks err=%v", err)
			}
			if len(got) != 2 || got[0].Name != "cursor-p2" || got[1].Name != "cursor-p3" {
				names := make([]string, len(got))
				for i, mk := range got {
					names[i] = mk.Name
				}
				t.Fatalf("t-2 cursor order = %v, want [cursor-p2 cursor-p3]", names)
			}
		})
	}
}

// TestMarkUnmarkWindowUsedConcurrentParity verifies that concurrent
// markWindowUsed and unmarkWindowUsed calls keep outsideState.windowUsed,
// windowUsedN, and usedNames in exact agreement under -race.
func TestMarkUnmarkWindowUsedConcurrentParity(t *testing.T) {
	st := &outsideState{epoch: 1}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 400; i++ {
				name := fmt.Sprintf("k-%d", (id*7+i)%32)
				if (id+i)%2 == 0 {
					st.markWindowUsed(name, uint64(i+1), i%3 == 0)
				} else {
					st.unmarkWindowUsed(name)
				}
			}
		}(g)
	}
	wg.Wait()

	st.usedMu.RLock()
	defer st.usedMu.RUnlock()
	inSyncMap := map[string]struct{}{}
	st.windowUsed.Range(func(k, _ any) bool {
		inSyncMap[k.(string)] = struct{}{}
		return true
	})
	if got := int(st.windowUsedN.Load()); got != len(inSyncMap) {
		t.Fatalf("windowUsedN = %d, sync.Map len = %d", got, len(inSyncMap))
	}
	if len(st.usedNames) != len(inSyncMap) {
		t.Fatalf("usedNames len = %d, sync.Map len = %d", len(st.usedNames), len(inSyncMap))
	}
	for k := range inSyncMap {
		if _, ok := st.usedNames[k]; !ok {
			t.Fatalf("key %q in windowUsed missing from usedNames", k)
		}
	}
}

// TestMarkSpentConcurrentParity verifies that concurrent markSpent calls keep
// exactView.spent, spentNames, spentMapN, and reusableWithMode in exact
// agreement under -race: once markSpent observes a name as spent, any
// subsequent reusableWithMode read omits it.
func TestMarkSpentConcurrentParity(t *testing.T) {
	const nMocks = 32
	mocks := make([]*models.Mock, nMocks)
	for i := 0; i < nMocks; i++ {
		mocks[i] = &models.Mock{
			Name: fmt.Sprintf("w-%d", i),
			Kind: models.HTTP,
		}
	}
	v := &exactView{
		shown: map[shownAt]*shownExtra{
			{}: {merged: mocks},
		},
	}
	// Seed one spent write so spentMapN > 0 and reusableWithMode uses spentNames.
	if !v.markSpent("seed-write") {
		t.Fatal("seed-write markSpent returned false")
	}

	var wg sync.WaitGroup
	errCh := make(chan string, 16)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < nMocks; i++ {
				idx := (id*5 + i) % nMocks
				name := mocks[idx].Name
				v.markSpent(name)
				// Once markSpent returns (whether first or duplicate),
				// reusableWithMode must never hand this mock back as unspent.
				got := v.reusableWithMode(models.HTTP, nil, v.shows, true, mocks)
				for _, mk := range got {
					if mk.Name == name {
						select {
						case errCh <- fmt.Sprintf("spent mock %q returned by reusableWithMode", name):
						default:
						}
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatal(msg)
	}

	v.spentMu.RLock()
	defer v.spentMu.RUnlock()
	inSyncMap := map[string]struct{}{}
	v.spent.Range(func(k, _ any) bool {
		inSyncMap[k.(string)] = struct{}{}
		return true
	})
	if got := int(v.spentMapN.Load()); got != len(inSyncMap) {
		t.Fatalf("spentMapN = %d, sync.Map len = %d", got, len(inSyncMap))
	}
	if len(v.spentNames) != len(inSyncMap) {
		t.Fatalf("spentNames len = %d, sync.Map len = %d", len(v.spentNames), len(inSyncMap))
	}
	for k := range inSyncMap {
		if _, ok := v.spentNames[k]; !ok {
			t.Fatalf("key %q in spent missing from spentNames", k)
		}
	}
}
