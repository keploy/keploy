package models

import (
	"reflect"
	"testing"

	"go.keploy.io/server/v3/pkg/models/mysql"
)

func TestRegisterReadKindLifecycle(t *testing.T) {
	kind := Kind("TestReadKindLifecycle")
	mk := &Mock{Name: "r1", Kind: kind}
	if ReadKindOf(mk) {
		t.Fatal("ReadKindOf should be false before registration")
	}
	if ReadKindOf(nil) {
		t.Fatal("ReadKindOf(nil) should be false")
	}

	unreg := RegisterReadKind(kind, func(m *Mock) bool {
		return m != nil && m.Name == "r1"
	})
	if !ReadKindOf(mk) {
		t.Fatal("ReadKindOf should be true for matching mock")
	}
	if ReadKindOf(&Mock{Name: "w1", Kind: kind}) {
		t.Fatal("ReadKindOf should be false for non-matching mock")
	}

	// Duplicate registration must panic.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on duplicate RegisterReadKind")
			}
		}()
		RegisterReadKind(kind, func(*Mock) bool { return true })
	}()

	// Nil registration must panic.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on nil RegisterReadKind")
			}
		}()
		RegisterReadKind(Kind("TestReadKindNil"), nil)
	}()

	unreg()
	unreg() // idempotent
	if ReadKindOf(mk) {
		t.Fatal("ReadKindOf should be false after unregister")
	}
}

func TestVisitOutsideOrder(t *testing.T) {
	collect := func(n int, used []bool, isWrite, startAtLast bool) []int {
		var out []int
		VisitOutsideOrder(n, func(i int) bool { return used[i] }, isWrite, startAtLast, func(i int) bool {
			out = append(out, i)
			return false
		})
		return out
	}

	cases := []struct {
		name        string
		used        []bool
		isWrite     bool
		startAtLast bool
		want        []int
	}{
		{"http_write_none_used", []bool{false, false, false}, true, true, []int{0, 1, 2}},
		{"http_write_one_used", []bool{true, false, false}, true, true, []int{1, 2, 0}},
		{"http_write_two_used", []bool{true, true, false}, true, true, []int{2, 0, 1}},
		{"http_write_all_used", []bool{true, true, true}, true, true, []int{2, 0, 1}},
		{"http_write_2rec_all_used", []bool{true, true}, true, true, []int{1, 0}},
		{"list_write_none_used", []bool{false, false, false}, true, false, []int{0, 1, 2}},
		{"list_write_one_used", []bool{true, false, false}, true, false, []int{1, 2, 0}},
		{"list_write_two_used", []bool{true, true, false}, true, false, []int{2, 0, 1}},
		{"list_write_all_used", []bool{true, true, true}, true, false, []int{0, 1, 2}},
		{"read_none_used", []bool{false, false, false}, false, true, []int{0, 1, 2}},
		{"read_one_used", []bool{true, false, false}, false, true, []int{1, 2}},
		{"read_all_used", []bool{true, true, true}, false, true, []int{2}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := collect(len(tc.used), tc.used, tc.isWrite, tc.startAtLast); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestClassifyOutsideCall(t *testing.T) {
	customReadKind := Kind("TestOutsideClassReadKind")
	t.Cleanup(RegisterReadKind(customReadKind, func(m *Mock) bool {
		return m != nil && m.Name == "read-yes"
	}))
	customWriteKind := Kind("TestOutsideClassWriteKind")
	t.Cleanup(RegisterWriteKind(customWriteKind, func(*Mock) (string, bool) {
		return "custom write", true
	}))

	cases := []struct {
		name string
		mk   *Mock
		want OutsideCallClass
	}{
		{
			name: "http_get_read",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "GET", URL: "http://deps/config"}}},
			want: OutsideCallRead,
		},
		{
			name: "http_post_token_default_unknown",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "http://deps/oauth/token"}}},
			want: OutsideCallUnknown,
		},
		{
			name: "http_post_search_unknown",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "http://deps/api/search", Body: `{"q":"shoes"}`}}},
			want: OutsideCallUnknown,
		},
		{
			name: "http_post_es_search_unknown",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "http://es/items/_search", Body: `{}`}}},
			want: OutsideCallUnknown,
		},
		{
			name: "http_graphql_query_read",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "http://deps/graphql", Body: `{"query":"query { viewer { id } }"}`}}},
			want: OutsideCallRead,
		},
		{
			name: "http_graphql_mutation_write",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "http://deps/graphql", Body: `{"query":"mutation { createOrder { id } }"}`}}},
			want: OutsideCallWrite,
		},
		{
			name: "http_graphql_apollo_persisted_query_unknown",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "http://deps/graphql", Body: `{"operationName":"GetUser","extensions":{"persistedQuery":{"version":1,"sha256Hash":"abc123"}}}`}}},
			want: OutsideCallUnknown,
		},
		{
			name: "http_graphql_batched_queries_read",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "http://deps/graphql", Body: `[{"query":"{ viewer { id } }"},{"query":"query GetItem { item { id } }"}]`}}},
			want: OutsideCallRead,
		},
		{
			name: "http_graphql_batched_with_mutation_write",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "http://deps/graphql", Body: `[{"query":"{ viewer { id } }"},{"query":"mutation { createOrder { id } }"}]`}}},
			want: OutsideCallWrite,
		},
		{
			name: "http_graphql_batched_with_persisted_unknown",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "http://deps/graphql", Body: `[{"query":"{ viewer { id } }"},{"operationName":"GetUser","extensions":{"persistedQuery":{"version":1,"sha256Hash":"abc123"}}}]`}}},
			want: OutsideCallUnknown,
		},
		{
			name: "http_graphql_mixed_no_opname_unknown",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "http://deps/graphql", Body: `{"query":"query A { a } mutation B { b }"}`}}},
			want: OutsideCallUnknown,
		},
		{
			name: "http_post_embeddings_unknown",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "http://deps/v1/embeddings", Body: `{"model":"text-embedding-3-small","input":"hello"}`}}},
			want: OutsideCallUnknown,
		},
		{
			name: "http_post_rpc_create_order_write",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "http://deps/rpc/CreateOrder", Body: `{"id":1}`}}},
			want: OutsideCallWrite,
		},
		{
			name: "http_post_surveys_responses_default_unknown",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "http://deps/surveys/5/responses", Body: `{"a":1}`}}},
			want: OutsideCallUnknown,
		},
		{
			name: "http_post_aws_get_secret_value_read",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "https://secretsmanager.us-east-1.amazonaws.com/", Header: map[string]string{"X-Amz-Target": "secretsmanager.GetSecretValue"}, Body: `{"SecretId":"db"}`}}},
			want: OutsideCallRead,
		},
		{
			name: "http_post_aws_kms_decrypt_read",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "https://kms.us-east-1.amazonaws.com/", Header: map[string]string{"X-Amz-Target": "TrentService.Decrypt"}, Body: `{}`}}},
			want: OutsideCallRead,
		},
		{
			name: "http_post_connect_twirp_get_user_unknown",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "http://deps/twirp/users.v1.UserService/GetUser", Body: `{"id":"1"}`}}},
			want: OutsideCallUnknown,
		},
		{
			name: "http_post_algolia_queries_unknown",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "https://algolia.net/1/indexes/items/queries", Body: `{"requests":[]}`}}},
			want: OutsideCallUnknown,
		},
		{
			name: "http_post_firestore_runquery_unknown",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "https://firestore.googleapis.com/v1/projects/p/databases/(default)/documents:runQuery", Body: `{}`}}},
			want: OutsideCallUnknown,
		},
		{
			name: "kafka_offset_commit_write",
			mk: &Mock{
				Kind: KAFKA,
				Spec: MockSpec{
					GenericRequests: []Payload{{Message: []OutputBinary{{Data: `{"header":{"apiKey":8,"apiVersion":8},"body":{"groupId":"g1"}}`}}}},
				},
			},
			want: OutsideCallWrite,
		},
		{
			name: "postgres_app_insert_write",
			mk: &Mock{
				Kind: PostgresV3,
				Spec: MockSpec{
					PostgresV3: &PostgresV3Spec{
						Type:  PostgresV3TypeQuery,
						Query: &PostgresV3QuerySpec{Class: "APP", SQLNormalized: "INSERT INTO orders (id) VALUES ($1)"},
					},
				},
			},
			want: OutsideCallWrite,
		},
		{
			name: "postgres_app_select_read",
			mk: &Mock{
				Kind: PostgresV3,
				Spec: MockSpec{
					PostgresV3: &PostgresV3Spec{
						Type:  PostgresV3TypeQuery,
						Query: &PostgresV3QuerySpec{Class: "APP", SQLNormalized: "SELECT id FROM users WHERE id = $1"},
					},
				},
			},
			want: OutsideCallRead,
		},
		{
			name: "postgres_ddl_write",
			mk: &Mock{
				Kind: PostgresV3,
				Spec: MockSpec{
					PostgresV3: &PostgresV3Spec{
						Type:  PostgresV3TypeQuery,
						Query: &PostgresV3QuerySpec{Class: "DDL", SQLNormalized: "CREATE TABLE items (id int)"},
					},
				},
			},
			want: OutsideCallWrite,
		},
		{
			name: "postgres_catalog_read",
			mk: &Mock{
				Kind: PostgresV3,
				Spec: MockSpec{
					PostgresV3: &PostgresV3Spec{
						Type:  PostgresV3TypeQuery,
						Query: &PostgresV3QuerySpec{Class: "CATALOG", SQLNormalized: "SELECT oid FROM pg_type"},
					},
				},
			},
			want: OutsideCallRead,
		},
		{
			name: "postgres_tx_unknown",
			mk: &Mock{
				Kind: PostgresV3,
				Spec: MockSpec{
					PostgresV3: &PostgresV3Spec{
						Type:  PostgresV3TypeQuery,
						Query: &PostgresV3QuerySpec{Class: "TX", SQLNormalized: "BEGIN"},
					},
				},
			},
			want: OutsideCallUnknown,
		},
		{
			name: "postgres_writable_cte_write",
			mk: &Mock{
				Kind: PostgresV3,
				Spec: MockSpec{
					PostgresV3: &PostgresV3Spec{
						Type:  PostgresV3TypeQuery,
						Query: &PostgresV3QuerySpec{Class: "APP", SQLNormalized: "WITH ins AS (INSERT INTO orders VALUES ($1) RETURNING id) SELECT id FROM ins"},
					},
				},
			},
			want: OutsideCallWrite,
		},
		{
			name: "mysql_select_in_tx_read",
			mk: &Mock{
				Kind: MySQL,
				Spec: MockSpec{
					Metadata:      map[string]string{"inTx": "true"},
					MySQLRequests: []mysql.Request{{Message: &mysql.QueryPacket{Query: "SELECT id FROM users WHERE id = 1"}}},
				},
			},
			want: OutsideCallRead,
		},
		{
			name: "mysql_insert_write",
			mk: &Mock{
				Kind: MySQL,
				Spec: MockSpec{
					MySQLRequests: []mysql.Request{{Message: &mysql.QueryPacket{Query: "INSERT INTO orders VALUES (1)"}}},
				},
			},
			want: OutsideCallWrite,
		},
		{
			name: "mysql_stmt_execute_unregistered_unknown",
			mk: &Mock{
				Kind: MySQL,
				Spec: MockSpec{
					MySQLRequests: []mysql.Request{{Message: &mysql.StmtExecutePacket{StatementID: 1}}},
				},
			},
			want: OutsideCallUnknown,
		},
		{
			name: "mongo_insert_write",
			mk: &Mock{
				Kind: Mongo,
				Spec: MockSpec{
					MongoRequests: []MongoRequest{{Message: &MongoOpMessage{Sections: []string{`{ SectionSingle msg: {"insert":"orders","documents":[{"id":1}],"$db":"app"} }`}}}},
				},
			},
			want: OutsideCallWrite,
		},
		{
			name: "mongo_getmore_cursor",
			mk: &Mock{
				Kind: Mongo,
				Spec: MockSpec{
					MongoRequests: []MongoRequest{{Message: &MongoOpMessage{Sections: []string{`{ SectionSingle msg: {"getMore":123,"collection":"orders","$db":"app"} }`}}}},
				},
			},
			want: OutsideCallCursor,
		},
		{
			name: "generic_unknown",
			mk:   &Mock{Kind: GENERIC},
			want: OutsideCallUnknown,
		},
		{
			name: "grpc_unregistered_unknown",
			mk:   &Mock{Kind: GRPC_EXPORT},
			want: OutsideCallUnknown,
		},
		{
			name: "registered_read_kind_match",
			mk:   &Mock{Name: "read-yes", Kind: customReadKind},
			want: OutsideCallRead,
		},
		{
			name: "registered_read_kind_nonmatch_unknown",
			mk:   &Mock{Name: "other", Kind: customReadKind},
			want: OutsideCallUnknown,
		},
		{
			name: "registered_write_kind_overrides_curated_read",
			mk: &Mock{
				Name: "w1",
				Kind: customWriteKind,
				Spec: MockSpec{Metadata: map[string]string{MetadataCuratedReadOnlyKey: "true"}},
			},
			want: OutsideCallWrite,
		},
		{
			name: "http_post_oauth2_introspect_unknown",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "https://idp.example/oauth2/introspect"}}},
			want: OutsideCallUnknown,
		},
		{
			name: "http_post_chat_completions_unknown",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "https://api.openai.com/v1/chat/completions"}}},
			want: OutsideCallUnknown,
		},
		{
			name: "http_post_jsonrpc_unknown",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "https://odoo.example/jsonrpc"}}},
			want: OutsideCallUnknown,
		},
		{
			name: "http_post_rpc_create_order_refused_as_write",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "https://svc.example/rpc/CreateOrder"}}},
			want: OutsideCallWrite,
		},
		{
			name: "mongo_getmore_cursor_beats_curated_read",
			mk: &Mock{
				Kind: Mongo,
				Spec: MockSpec{
					Metadata: map[string]string{MetadataCuratedReadOnlyKey: "true"},
					MongoRequests: []MongoRequest{{
						Message: &MongoOpMessage{Sections: []string{`{ SectionSingle msg: {"getMore":42,"collection":"products","$db":"app"} }`}},
					}},
				},
			},
			want: OutsideCallCursor,
		},
		{
			name: "clickhouse_post_select_read",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "http://ch:8123/?database=app", Body: "SELECT count() FROM events"}}},
			want: OutsideCallRead,
		},
		{
			name: "clickhouse_post_insert_write",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "http://ch:8123/?database=app", Body: "INSERT INTO events VALUES (1)"}}},
			want: OutsideCallWrite,
		},
		{
			name: "jsonrpc_body_unknown",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "https://mainnet.infura.io/v3/abc", Body: `{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}`}}},
			want: OutsideCallUnknown,
		},
		{
			name: "soap_action_header_unknown",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "https://fx.example/RateService.svc", Header: map[string]string{"SOAPAction": "GetRates"}, Body: "<soap:Envelope/>"}}},
			want: OutsideCallUnknown,
		},
		{
			name: "aws_cognito_admin_get_user_read",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "https://cognito-idp.us-east-1.amazonaws.com/", Header: map[string]string{"X-Amz-Target": "AWSCognitoIdentityProviderService.AdminGetUser"}}}},
			want: OutsideCallRead,
		},
		{
			name: "aws_dynamodb_transact_get_items_read",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "https://dynamodb.us-east-1.amazonaws.com/", Header: map[string]string{"X-Amz-Target": "DynamoDB_20120810.TransactGetItems"}}}},
			want: OutsideCallRead,
		},
		{
			name: "aws_kms_generate_data_key_unknown",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "https://kms.us-east-1.amazonaws.com/", Header: map[string]string{"X-Amz-Target": "TrentService.GenerateDataKey"}}}},
			want: OutsideCallUnknown,
		},
		{
			name: "aws_sts_assume_role_unknown",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "https://sts.amazonaws.com/", Body: "Action=AssumeRole&Version=2011-06-15"}}},
			want: OutsideCallUnknown,
		},
		{
			name: "aws_dynamodb_put_item_write",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "https://dynamodb.us-east-1.amazonaws.com/", Header: map[string]string{"X-Amz-Target": "DynamoDB_20120810.PutItem"}}}},
			want: OutsideCallWrite,
		},
		{
			name: "aws_dynamodb_execute_statement_unknown",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "https://dynamodb.us-east-1.amazonaws.com/", Header: map[string]string{"X-Amz-Target": "DynamoDB_20120810.ExecuteStatement"}, Body: `{"Statement":"SELECT * FROM settings"}`}}},
			want: OutsideCallUnknown,
		},
		{
			name: "aws_athena_start_query_execution_unknown",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "https://athena.us-east-1.amazonaws.com/", Header: map[string]string{"X-Amz-Target": "AmazonAthena.StartQueryExecution"}, Body: `{"QueryString":"SELECT 1"}`}}},
			want: OutsideCallUnknown,
		},
		{
			name: "aws_cognito_admin_initiate_auth_unknown",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "https://cognito-idp.us-east-1.amazonaws.com/", Header: map[string]string{"X-Amz-Target": "AWSCognitoIdentityProviderService.AdminInitiateAuth"}, Body: `{"AuthFlow":"ADMIN_USER_PASSWORD_AUTH"}`}}},
			want: OutsideCallUnknown,
		},
		{
			name: "qdrant_points_scroll_unknown",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "http://qdrant:6333/collections/docs/points/scroll"}}},
			want: OutsideCallUnknown,
		},
		{
			name: "firebase_accounts_lookup_colon_unknown",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "https://identitytoolkit.googleapis.com/v1/accounts:lookup"}}},
			want: OutsideCallUnknown,
		},
		{
			name: "firestore_batchget_colon_unknown",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "https://firestore.googleapis.com/v1/projects/p/databases/d/documents:batchGet"}}},
			want: OutsideCallUnknown,
		},
		{
			name: "vertex_predict_colon_unknown",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "https://us-central1-aiplatform.googleapis.com/v1/endpoints/1:predict"}}},
			want: OutsideCallUnknown,
		},
		{
			name: "anthropic_v1_messages_unknown",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "https://api.anthropic.com/v1/messages"}}},
			want: OutsideCallUnknown,
		},
		{
			name: "connect_get_or_create_default_unknown",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "https://svc.example/billing.Svc/GetOrCreateCustomer"}}},
			want: OutsideCallUnknown,
		},
		{
			name: "http_post_rpc_write_prefixes",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "https://svc.example/billing.Svc/ChargeCard"}}},
			want: OutsideCallWrite,
		},
		{
			name: "http_post_rpc_publish_write",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "https://svc.example/events.Svc/PublishEvent"}}},
			want: OutsideCallWrite,
		},
		{
			name: "grpc_create_order_write",
			mk: &Mock{
				Kind: GRPC_EXPORT,
				Spec: MockSpec{GRPCReq: &GrpcReq{Headers: GrpcHeaders{PseudoHeaders: map[string]string{":path": "/orders.v1.OrderService/CreateOrder"}}}},
			},
			want: OutsideCallWrite,
		},
		{
			name: "grpc_send_email_write",
			mk: &Mock{
				Kind: GRPC_EXPORT,
				Spec: MockSpec{GRPCReq: &GrpcReq{Headers: GrpcHeaders{PseudoHeaders: map[string]string{":path": "/mail.v1.MailService/SendEmail"}}}},
			},
			want: OutsideCallWrite,
		},
		{
			name: "grpc_get_order_unknown",
			mk: &Mock{
				Kind: GRPC_EXPORT,
				Spec: MockSpec{GRPCReq: &GrpcReq{Headers: GrpcHeaders{PseudoHeaders: map[string]string{":path": "/orders.v1.OrderService/GetOrder"}}}},
			},
			want: OutsideCallUnknown,
		},
		{
			name: "sql_call_and_do_unknown",
			mk:   &Mock{Kind: MySQL, Spec: MockSpec{MySQLRequests: []mysql.Request{{Message: &mysql.QueryPacket{Query: "CALL get_rates()"}}}}},
			want: OutsideCallUnknown,
		},
		{
			name: "sql_do_unknown",
			mk:   &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "http://db:8123/", Body: "DO $$ BEGIN PERFORM 1; END $$;"}}},
			want: OutsideCallUnknown,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyOutsideCall(tc.mk); got != tc.want {
				t.Fatalf("ClassifyOutsideCall = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMayBeOutsideCursor(t *testing.T) {
	cases := []struct {
		name string
		mk   *Mock
		want bool
	}{
		{name: "nil", mk: nil, want: false},
		{name: "http_get", mk: &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "GET", URL: "http://a/fetch"}}}, want: false},
		{name: "http_post_sql_fetch", mk: &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "http://db:8123/", Body: "FETCH NEXT 10 FROM cur"}}}, want: true},
		{name: "http_post_sql_fetch_percent_encoded_query", mk: &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "http://db:8123/?query=%46ETCH%20NEXT%2010"}}}, want: true},
		{name: "http_post_whitespace_method_fetch", mk: &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: " POST ", URL: "http://db:8123/", Body: "FETCH NEXT 10 FROM cur"}}}, want: true},
		{name: "http_post_sql_move_cursor", mk: &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "http://db:8123/", Body: "MOVE FORWARD 10 FROM cur"}}}, want: true},
		{name: "http_post_sql_move_plus_query", mk: &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "http://db:8123/?query=MOVE+FORWARD+10+FROM+cur"}}}, want: true},
		{name: "http_post_stock_move_not_cursor", mk: &Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "POST", URL: "http://stock.local/stock/move", Body: `{"sku":"A","action":"remove"}`}}}, want: false},
		{name: "http2_post_sql_fetch_percent_encoded_query", mk: &Mock{Kind: HTTP2, Spec: MockSpec{HTTP2Req: &HTTP2Req{Method: "POST", URL: "https://db:8443/?query=%66etch%2010"}}}, want: true},
		{name: "mongo_getmore", mk: &Mock{Kind: Mongo, Spec: MockSpec{MongoRequests: []MongoRequest{{Message: &MongoOpMessage{Sections: []string{`{ SectionSingle msg: {"getMore":42,"collection":"orders","$db":"app"} }`}}}}}}, want: true},
		{name: "mongo_getmore_unicode_escape", mk: &Mock{Kind: Mongo, Spec: MockSpec{MongoRequests: []MongoRequest{{Message: &MongoOpMessage{Sections: []string{`{ SectionSingle msg: {"\u0067etMore":42,"collection":"orders","$db":"app"} }`}}}}}}, want: true},
		{name: "mongo_find", mk: &Mock{Kind: Mongo, Spec: MockSpec{MongoRequests: []MongoRequest{{Message: &MongoOpMessage{Sections: []string{`{ SectionSingle msg: {"find":"orders","$db":"app"} }`}}}}}}, want: false},
		{name: "pg_fetch", mk: &Mock{Kind: PostgresV3, Spec: MockSpec{PostgresV3: &PostgresV3Spec{Type: PostgresV3TypeQuery, Query: &PostgresV3QuerySpec{Class: "read", SQLNormalized: "FETCH FORWARD 100 FROM c1"}}}}, want: true},
		{name: "pg_move", mk: &Mock{Kind: PostgresV3, Spec: MockSpec{PostgresV3: &PostgresV3Spec{Type: PostgresV3TypeQuery, Query: &PostgresV3QuerySpec{Class: "read", SQLNormalized: "MOVE FORWARD 100 FROM c1"}}}}, want: true},
		{name: "pg_select_removed_not_cursor", mk: &Mock{Kind: PostgresV3, Spec: MockSpec{PostgresV3: &PostgresV3Spec{Type: PostgresV3TypeQuery, Query: &PostgresV3QuerySpec{Class: "read", SQLNormalized: "SELECT id FROM items WHERE removed = false"}}}}, want: false},
		{name: "pg_portal_suspended_not_outside_cursor", mk: &Mock{Kind: PostgresV3, Spec: MockSpec{PostgresV3: &PostgresV3Spec{Type: PostgresV3TypeQuery, Query: &PostgresV3QuerySpec{Class: "read", SQLNormalized: "SELECT id FROM big_table", Response: &PostgresV3Response{CommandComplete: "PORTAL_SUSPENDED", Rows: []PostgresV3Cells{{{Value: "1"}}, {{Value: "2"}}}}}}}}, want: false},
		{name: "pg_select", mk: &Mock{Kind: PostgresV3, Spec: MockSpec{PostgresV3: &PostgresV3Spec{Type: PostgresV3TypeQuery, Query: &PostgresV3QuerySpec{SQLNormalized: "SELECT id FROM orders"}}}}, want: false},
		{name: "mysql_fetch", mk: &Mock{Kind: MySQL, Spec: MockSpec{MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{Query: "fetch next from cur"}}}}}}, want: true},
		{name: "mysql_select_removed_not_cursor", mk: &Mock{Kind: MySQL, Spec: MockSpec{MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{Query: "SELECT id FROM items WHERE removed = 0"}}}}}}, want: false},
		{name: "mysql_select", mk: &Mock{Kind: MySQL, Spec: MockSpec{MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{Query: "SELECT v FROM settings WHERE k = 'a'"}}}}}}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := MayBeOutsideCursor(tc.mk); got != tc.want {
				t.Fatalf("MayBeOutsideCursor = %v, want %v", got, tc.want)
			}
			if tc.mk != nil && ClassifyOutsideCall(tc.mk) == OutsideCallCursor && !MayBeOutsideCursor(tc.mk) {
				t.Fatalf("MayBeOutsideCursor returned false for OutsideCallCursor mock")
			}
		})
	}
}
