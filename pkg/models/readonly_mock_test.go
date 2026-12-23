package models

import (
	"fmt"
	"testing"

	"go.keploy.io/server/v3/pkg/models/mysql"
)

func makeMySQLAutocommitResultSet() mysql.Response {
	// Protocol 4.1 EOF packet: 4-byte header (payloadLen=5, seq=1) + 0xFE + 2B warnings + 2B status (AUTOCOMMIT=0x0002).
	eof := &mysql.GenericResponse{
		Data: []byte{0x05, 0x00, 0x00, 0x01, 0xFE, 0x00, 0x00, 0x02, 0x00},
	}
	return mysql.Response{
		Message: &mysql.TextResultSet{
			FinalResponse: eof,
		},
	}
}

func makeMySQLQueryMock(name, sql string) *Mock {
	return &Mock{
		Name: name,
		Kind: MySQL,
		Spec: MockSpec{
			Metadata:       map[string]string{"destPort": "3306", "database": "app"},
			MySQLRequests:  []mysql.Request{{Message: &mysql.QueryPacket{Query: sql}}},
			MySQLResponses: []mysql.Response{makeMySQLAutocommitResultSet()},
		},
	}
}

func makePGQueryMock(name, sql string) *Mock {
	return &Mock{
		Name: name,
		Kind: PostgresV3,
		Spec: MockSpec{
			PostgresV3: &PostgresV3Spec{
				Type: PostgresV3TypeQuery,
				Query: &PostgresV3QuerySpec{
					SQLNormalized: sql,
					Response:      &PostgresV3Response{CommandComplete: "SELECT 1"},
				},
			},
		},
	}
}

func makeMongoOpMsgMock(name, reqJSON, respJSON string) *Mock {
	return &Mock{
		Name: name,
		Kind: Mongo,
		Spec: MockSpec{
			Metadata: map[string]string{"destPort": "27017"},
			MongoRequests: []MongoRequest{{
				Message: &MongoOpMessage{
					Sections: []string{"{ SectionSingle msg: " + reqJSON + " }"},
				},
			}},
			MongoResponses: []MongoResponse{{
				Message: &MongoOpMessage{
					Sections: []string{"{ SectionSingle msg: " + respJSON + " }"},
				},
			}},
		},
	}
}

func makeRESPArray(args ...string) string {
	out := fmt.Sprintf("*%d\r\n", len(args))
	for _, a := range args {
		out += fmt.Sprintf("$%d\r\n%s\r\n", len(a), a)
	}
	return out
}

func makeRedisMock(name, reqRaw, respRaw string) *Mock {
	return &Mock{
		Name: name,
		Kind: REDIS,
		Spec: MockSpec{
			GenericRequests:  []Payload{{Origin: FromClient, Message: []OutputBinary{{Type: "utf-8", Data: reqRaw}}}},
			GenericResponses: []Payload{{Origin: FromServer, Message: []OutputBinary{{Type: "utf-8", Data: respRaw}}}},
		},
	}
}

func TestIsReadOnlyDataMock_SQLConditionsFailClosed(t *testing.T) {
	disallowed := []struct {
		name string
		sql  string
	}{
		{"select_for_update", "SELECT id, val FROM orders WHERE id = 1 FOR UPDATE"},
		{"select_for_share", "SELECT id, val FROM orders WHERE id = 1 FOR SHARE"},
		{"select_for_no_key_update", "SELECT id FROM orders WHERE id = 1 FOR NO KEY UPDATE"},
		{"select_for_key_share", "SELECT id FROM orders WHERE id = 1 FOR KEY SHARE"},
		{"select_lock_in_share_mode", "SELECT id FROM orders WHERE id = 1 LOCK IN SHARE MODE"},
		{"select_for_update_comment_bypass", "SELECT id FROM orders FOR/**/UPDATE"},
		{"select_into_table", "SELECT id, val INTO orders_backup FROM orders"},
		{"select_into_outfile", "SELECT id INTO OUTFILE '/tmp/out.csv' FROM orders"},
		{"fn_nextval", "SELECT nextval('order_id_seq') FROM orders"},
		{"fn_setval", "SELECT setval('order_id_seq', 100) FROM orders"},
		{"fn_pg_advisory_lock", "SELECT pg_advisory_lock(42) FROM orders"},
		{"fn_lo_create", "SELECT lo_create(0) FROM orders"},
		{"fn_lo_open", "SELECT lo_open(1234, 131072) FROM orders"},
		{"fn_lo_put", "SELECT lo_put(1234, 0, 'abc') FROM orders"},
		{"fn_lo_unlink", "SELECT lo_unlink(1234) FROM orders"},
		{"fn_dblink", "SELECT dblink('dbname=other', 'DELETE FROM t') FROM orders"},
		{"fn_user_function", "SELECT my_custom_audit_fn(id) FROM orders"},
		{"fn_user_function_in_where", "SELECT id FROM orders WHERE mutate_counter(id) > 0"},
		{"fn_schema_qualified", "SELECT public.count(id) FROM orders"},
		{"fn_quoted_ident", `SELECT "nextval"('order_id_seq') FROM orders`},
		{"fn_backtick_ident", "SELECT `my_fn`(id) FROM orders"},
		{"call_proc", "CALL refresh_inventory(1)"},
		{"explain_analyze_delete", "EXPLAIN ANALYZE DELETE FROM orders WHERE id = 1"},
		{"explain_analyze_insert", "EXPLAIN ANALYZE INSERT INTO orders (id) VALUES (1)"},
		{"with_delete", "WITH gone AS (DELETE FROM orders WHERE id = 1 RETURNING id) SELECT id FROM gone"},
		{"with_insert", "WITH added AS (INSERT INTO audit (id) VALUES (1) RETURNING id) SELECT id FROM added"},
		{"with_update", "WITH changed AS (UPDATE orders SET val = 'x' RETURNING id) SELECT id FROM changed"},
		{"multi_statement", "SELECT id FROM orders; DELETE FROM orders"},
	}

	for _, tc := range disallowed {
		t.Run("pg_"+tc.name, func(t *testing.T) {
			if IsReadOnlyDataMock(makePGQueryMock("pg-"+tc.name, tc.sql)) {
				t.Fatalf("PostgresV3 SQL %q must NOT be classified as read-only", tc.sql)
			}
		})
		t.Run("mysql_"+tc.name, func(t *testing.T) {
			if IsReadOnlyDataMock(makeMySQLQueryMock("mysql-"+tc.name, tc.sql)) {
				t.Fatalf("MySQL SQL %q must NOT be classified as read-only", tc.sql)
			}
		})
	}

	allowed := []struct {
		name string
		sql  string
	}{
		{"plain_select", "SELECT id, val FROM orders WHERE id = $1"},
		{"pure_agg_and_scalar_fns", "SELECT COUNT(*), COALESCE(LOWER(val), 'none') FROM orders WHERE id IN (1, 2, 3)"},
		{"string_literal_with_fn_names", "SELECT id FROM orders WHERE note = 'dblink() my_user_fn()'"},
		{"cast_varchar", "SELECT CAST(id AS VARCHAR(32)) FROM orders WHERE id = 1"},
	}
	for _, tc := range allowed {
		t.Run("pg_ok_"+tc.name, func(t *testing.T) {
			if !IsReadOnlyDataMock(makePGQueryMock("pg-ok-"+tc.name, tc.sql)) {
				t.Fatalf("PostgresV3 pure SELECT %q should be read-only", tc.sql)
			}
		})
		t.Run("mysql_ok_"+tc.name, func(t *testing.T) {
			if !IsReadOnlyDataMock(makeMySQLQueryMock("mysql-ok-"+tc.name, tc.sql)) {
				t.Fatalf("MySQL pure SELECT %q should be read-only", tc.sql)
			}
		})
	}

	// PostgresV3 side-effect or error response fails closed.
	pgErr := makePGQueryMock("pg-err", "SELECT id FROM orders")
	pgErr.Spec.PostgresV3.Query.Response = &PostgresV3Response{Error: &PostgresV3Error{Message: "boom"}}
	if IsReadOnlyDataMock(pgErr) {
		t.Fatal("PostgresV3 query with Error response must not be read-only")
	}
	pgSide := makePGQueryMock("pg-side", "SELECT id FROM orders")
	pgSide.Spec.PostgresV3.Query.SideEffects = &PostgresV3SideEffects{}
	if IsReadOnlyDataMock(pgSide) {
		t.Fatal("PostgresV3 query with SideEffects must not be read-only")
	}
}

func TestIsReadOnlyDataMock_MongoConditionsFailClosed(t *testing.T) {
	closedResp := `{"cursor":{"id":0,"firstBatch":[{"_id":1}]},"ok":1}`
	okResp := `{"ok":1}`

	disallowed := []struct {
		name string
		req  string
		resp string
	}{
		{"aggregate_out", `{"aggregate":"orders","pipeline":[{"$match":{"a":1}},{"$out":"orders_copy"}],"cursor":{},"$db":"app"}`, closedResp},
		{"aggregate_merge", `{"aggregate":"orders","pipeline":[{"$merge":{"into":"orders_copy"}}],"cursor":{},"$db":"app"}`, closedResp},
		{"aggregate_nested_unionwith_merge", `{"aggregate":"orders","pipeline":[{"$unionWith":{"coll":"other","pipeline":[{"$merge":{"into":"sink"}}]}}],"cursor":{},"$db":"app"}`, closedResp},
		{"aggregate_changestream", `{"aggregate":"orders","pipeline":[{"$changeStream":{}}],"cursor":{},"$db":"app"}`, closedResp},
		{"find_and_modify", `{"findAndModify":"orders","query":{"_id":1},"update":{"$set":{"v":2}},"$db":"app"}`, okResp},
		{"getmore_tailable", `{"getMore":12345,"collection":"oplog","maxTimeMS":1000,"$db":"local"}`, closedResp},
		{"find_tailable", `{"find":"oplog","tailable":true,"awaitData":true,"$db":"local"}`, closedResp},
		{"insert", `{"insert":"orders","documents":[{"_id":1}],"$db":"app"}`, okResp},
		{"open_cursor_response", `{"find":"orders","filter":{"_id":1},"$db":"app"}`, `{"cursor":{"id":99,"firstBatch":[{"_id":1}]},"ok":1}`},
	}
	for _, tc := range disallowed {
		t.Run(tc.name, func(t *testing.T) {
			if IsReadOnlyDataMock(makeMongoOpMsgMock("mongo-"+tc.name, tc.req, tc.resp)) {
				t.Fatalf("Mongo %s must NOT be classified as read-only", tc.name)
			}
		})
	}

	if !IsReadOnlyDataMock(makeMongoOpMsgMock("mongo-find-ok", `{"find":"orders","filter":{"_id":1},"$db":"app"}`, closedResp)) {
		t.Fatal("Mongo closed-cursor find should be read-only")
	}
	if !IsReadOnlyDataMock(makeMongoOpMsgMock("mongo-agg-ok", `{"aggregate":"orders","pipeline":[{"$match":{"_id":1}}],"cursor":{},"$db":"app"}`, closedResp)) {
		t.Fatal("Mongo pure read aggregate should be read-only")
	}
}

func TestIsReadOnlyDataMock_RedisConditionsFailClosed(t *testing.T) {
	disallowed := []struct {
		name string
		req  string
		resp string
	}{
		{"getdel", makeRESPArray("GETDEL", "k"), "$1\r\nv\r\n"},
		{"getex", makeRESPArray("GETEX", "k", "EX", "60"), "$1\r\nv\r\n"},
		{"getset", makeRESPArray("GETSET", "k", "v2"), "$1\r\nv\r\n"},
		{"spop", makeRESPArray("SPOP", "s"), "$1\r\na\r\n"},
		{"blpop", makeRESPArray("BLPOP", "q", "1"), "*2\r\n$1\r\nq\r\n$1\r\nx\r\n"},
		{"brpop", makeRESPArray("BRPOP", "q", "1"), "*2\r\n$1\r\nq\r\n$1\r\nx\r\n"},
		{"xreadgroup", makeRESPArray("XREADGROUP", "GROUP", "g", "c", "STREAMS", "s", ">"), "*0\r\n"},
		{"eval", makeRESPArray("EVAL", "return redis.call('SET','k','v')", "0"), "+OK\r\n"},
		{"evalsha", makeRESPArray("EVALSHA", "deadbeef", "0"), "+OK\r\n"},
		{"fcall", makeRESPArray("FCALL", "myfunc", "0"), "+OK\r\n"},
		{"scan_cursor_chain", makeRESPArray("SCAN", "0", "COUNT", "10"), "*2\r\n$2\r\n42\r\n*0\r\n"},
		{"hscan_cursor_chain", makeRESPArray("HSCAN", "h", "0"), "*2\r\n$1\r\n0\r\n*0\r\n"},
		{"pipeline_get_and_set", makeRESPArray("GET", "k") + makeRESPArray("SET", "k", "v"), "$1\r\nv\r\n+OK\r\n"},
		{"redis_error_resp", makeRESPArray("GET", "k"), "-ERR wrong kind\r\n"},
		{"inline_multiline", "GET k\r\nSET k v\r\n", "$1\r\nv\r\n"},
	}
	for _, tc := range disallowed {
		t.Run(tc.name, func(t *testing.T) {
			if IsReadOnlyDataMock(makeRedisMock("redis-"+tc.name, tc.req, tc.resp)) {
				t.Fatalf("Redis %s must NOT be classified as read-only", tc.name)
			}
		})
	}

	if !IsReadOnlyDataMock(makeRedisMock("redis-get-ok", makeRESPArray("GET", "item:42"), "$3\r\nval\r\n")) {
		t.Fatal("Redis GET should be read-only")
	}
	// Bulk string argument starting with '*' must still parse cleanly as 1 command.
	if !IsReadOnlyDataMock(makeRedisMock("redis-get-star-key", makeRESPArray("GET", "*pattern*"), "$3\r\nval\r\n")) {
		t.Fatal("Redis GET with argument starting with '*' should be read-only")
	}
}

func TestIsReadOnlyDataMock_HTTPConditionsFailClosed(t *testing.T) {
	baseHTTP := func() *Mock {
		return &Mock{
			Name: "http-1",
			Kind: HTTP,
			Spec: MockSpec{
				HTTPReq: &HTTPReq{
					Method: Method("GET"),
					URL:    "http://127.0.0.1:19102/item/42",
					Header: map[string]string{"Host": "127.0.0.1:19102"},
				},
				HTTPResp: &HTTPResp{StatusCode: 200, Body: `{"id":42}`},
			},
		}
	}
	if !IsReadOnlyDataMock(baseHTTP()) {
		t.Fatal("clean HTTP GET 200 should be read-only")
	}

	// HTTP GET with body -> NOT read-only
	withBody := baseHTTP()
	withBody.Spec.HTTPReq.Body = `{"action":"mutate"}`
	if IsReadOnlyDataMock(withBody) {
		t.Fatal("HTTP GET with request body must NOT be read-only")
	}

	// HTTP GET with BodyRaw -> NOT read-only
	withRawBody := baseHTTP()
	withRawBody.Spec.HTTPReq.BodyRaw = []byte("payload")
	if IsReadOnlyDataMock(withRawBody) {
		t.Fatal("HTTP GET with BodyRaw must NOT be read-only")
	}

	// HTTP GET with Upgrade header -> NOT read-only
	withUpgrade := baseHTTP()
	withUpgrade.Spec.HTTPReq.Header["Upgrade"] = "websocket"
	if IsReadOnlyDataMock(withUpgrade) {
		t.Fatal("HTTP GET with Upgrade header must NOT be read-only")
	}

	// HTTP GET with Connection: keep-alive, Upgrade -> NOT read-only
	withConnUpgrade := baseHTTP()
	withConnUpgrade.Spec.HTTPReq.Header["Connection"] = "keep-alive, Upgrade"
	if IsReadOnlyDataMock(withConnUpgrade) {
		t.Fatal("HTTP GET with Connection: Upgrade must NOT be read-only")
	}

	// HTTP 101 Switching Protocols -> NOT read-only
	with101 := baseHTTP()
	with101.Spec.HTTPResp.StatusCode = 101
	if IsReadOnlyDataMock(with101) {
		t.Fatal("HTTP 101 response must NOT be read-only")
	}

	// HTTP POST -> NOT read-only
	withPost := baseHTTP()
	withPost.Spec.HTTPReq.Method = Method("POST")
	if IsReadOnlyDataMock(withPost) {
		t.Fatal("HTTP POST must NOT be read-only")
	}

	// HTTP/2 controls
	baseH2 := func() *Mock {
		return &Mock{
			Name: "h2-1",
			Kind: HTTP2,
			Spec: MockSpec{
				HTTP2Req: &HTTP2Req{
					Method:  Method("GET"),
					URL:     "/item/42",
					Headers: map[string]string{":authority": "svc:8443"},
				},
				HTTP2Resp: &HTTP2Resp{StatusCode: 200, Body: `{"id":42}`},
			},
		}
	}
	if !IsReadOnlyDataMock(baseH2()) {
		t.Fatal("clean HTTP/2 GET 200 should be read-only")
	}
	h2Body := baseH2()
	h2Body.Spec.HTTP2Req.Body = `{"q":"x"}`
	if IsReadOnlyDataMock(h2Body) {
		t.Fatal("HTTP/2 GET with request body must NOT be read-only")
	}
	h2Upgrade := baseH2()
	h2Upgrade.Spec.HTTP2Req.Headers["Upgrade"] = "h2c"
	if IsReadOnlyDataMock(h2Upgrade) {
		t.Fatal("HTTP/2 GET with Upgrade header must NOT be read-only")
	}
	h2Proto := baseH2()
	h2Proto.Spec.HTTP2Req.Headers[":protocol"] = "websocket"
	if IsReadOnlyDataMock(h2Proto) {
		t.Fatal("HTTP/2 GET with :protocol header must NOT be read-only")
	}

	// Unknown/unsure kinds fail closed.
	if IsReadOnlyDataMock(&Mock{Name: "gen-1", Kind: GENERIC}) {
		t.Fatal("GENERIC mock must NOT be read-only")
	}
	if IsReadOnlyDataMock(&Mock{Name: "grpc-1", Kind: GRPC_EXPORT}) {
		t.Fatal("GRPC_EXPORT mock must NOT be read-only")
	}
	if IsReadOnlyDataMock(nil) {
		t.Fatal("nil mock must NOT be read-only")
	}

	// Indexed on-disk mocks (LeavePayloadOnDisk) preserve IsReadOnlyDataMock verdict.
	onDiskGet := baseHTTP()
	onDiskGet.LeavePayloadOnDisk(noopPayloadSource{}, PayloadAt{Name: onDiskGet.Name})
	if !IsReadOnlyDataMock(onDiskGet) {
		t.Fatal("on-disk indexed HTTP GET 200 mock must preserve readOnlyData=true")
	}
	onDiskPost := baseHTTP()
	onDiskPost.Spec.HTTPReq.Method = Method("POST")
	onDiskPost.LeavePayloadOnDisk(noopPayloadSource{}, PayloadAt{Name: onDiskPost.Name})
	if IsReadOnlyDataMock(onDiskPost) {
		t.Fatal("on-disk indexed HTTP POST mock must preserve readOnlyData=false")
	}

	// Offloaded HTTP request body (BodyRef) fails closed.
	withBodyRef := baseHTTP()
	withBodyRef.Spec.HTTPReq.BodyRef = BodyRef{Path: "body.bin", Size: 2048}
	if IsReadOnlyDataMock(withBodyRef) {
		t.Fatal("HTTP GET with offloaded BodyRef must NOT be read-only")
	}

	// PostgresV3 nil response, non-read class, and in-tx PrecedingTxState fail closed.
	pgNilResp := makePGQueryMock("pg-nil-resp", "SELECT id FROM orders WHERE id = $1")
	pgNilResp.Spec.PostgresV3.Query.Response = nil
	if IsReadOnlyDataMock(pgNilResp) {
		t.Fatal("PostgresV3 query with nil response must NOT be read-only")
	}
	pgDDL := makePGQueryMock("pg-ddl", "SELECT id FROM orders WHERE id = $1")
	pgDDL.Spec.PostgresV3.Query.Class = "ddl"
	if IsReadOnlyDataMock(pgDDL) {
		t.Fatal("PostgresV3 query with non-read Class must NOT be read-only")
	}
	pgInTx := makePGQueryMock("pg-intx", "SELECT id FROM orders WHERE id = $1")
	pgInTx.Spec.PostgresV3.Query.PrecedingTxState = "T"
	if IsReadOnlyDataMock(pgInTx) {
		t.Fatal("PostgresV3 query inside transaction (PrecedingTxState=T) must NOT be read-only")
	}
	pgIdleTx := makePGQueryMock("pg-idle", "SELECT id FROM orders WHERE id = $1")
	pgIdleTx.Spec.PostgresV3.Query.PrecedingTxState = "I"
	if !IsReadOnlyDataMock(pgIdleTx) {
		t.Fatal("PostgresV3 idle query (PrecedingTxState=I) should be read-only")
	}

	// Subquery locking clauses, dollar-quoting, and spaced schema-qualified calls fail closed.
	for _, tc := range []struct{ name, sql string }{
		{"subquery_for_update", "SELECT id FROM orders WHERE EXISTS (SELECT 1 FROM locks WHERE id = 1 FOR UPDATE)"},
		{"subquery_for_share", "SELECT id FROM (SELECT id FROM orders FOR SHARE) s"},
		{"subquery_lock_in_share", "SELECT id FROM (SELECT id FROM orders LOCK IN SHARE MODE) s"},
		{"dollar_quote_bypass", "SELECT $$'$$, my_evil_fn(42), $$'$$ FROM orders"},
		{"tagged_dollar_quote", "SELECT $tag$'$tag$, lo_open(1, 2), $tag$'$tag$ FROM orders"},
		{"non_ascii_dollar_quote", "SELECT $é$'$é$, my_evil_fn(42), $é$'$é$ FROM orders"},
		{"quoted_ident_apostrophe_subquery_for_update", `SELECT "a'b" FROM orders WHERE EXISTS (SELECT 1 FROM locks WHERE id = 1 FOR UPDATE)`},
		{"backtick_ident_apostrophe_subquery_lock", "SELECT `a'b` FROM orders WHERE EXISTS (SELECT 1 FROM locks WHERE id = 1 LOCK IN SHARE MODE)"},
		{"backslash_quote_desync_udf", "SELECT '\\', my_evil_fn(42), '\"' -- \"\nFROM orders"},
		{"pg_hash_op_for_update", "SELECT id FROM orders WHERE (id # 1) > 0 FOR UPDATE"},
		{"pg_hash_op_multi_delete", "SELECT id FROM orders WHERE (id # 1) > 0; DELETE FROM orders"},
		{"pg_jsonb_hash_op_udf", "SELECT data #> '{a}', my_evil_fn(id)\nFROM orders"},
		{"pg_dash_comment_no_space_udf", "SELECT id --'\n, my_evil_fn(id) --'\nFROM orders"},
		{"pg_nested_block_comment_udf", "SELECT id /* /* */ ' */ , my_evil_fn(id) /* /* */ ' */ FROM orders"},
		{"non_ascii_fn_cafe", "SELECT café(id) FROM orders"},
		{"non_ascii_fn_e", "SELECT é(id) FROM orders"},
		{"non_ascii_fn_suffix", "SELECT my_fn_é(42) FROM orders"},
		{"unspaced_into_quoted_table", `SELECT id INTO"backup_tbl" FROM orders`},
		{"unspaced_into_mysql_var", "SELECT id INTO@x FROM orders"},
		{"spaced_schema_fn", "SELECT public . count(id) FROM orders"},
		{"pg_bare_cr_dash_comment_delete", "SELECT id FROM orders -- \r; DELETE FROM orders"},
		{"pg_bare_cr_dash_comment_for_update", "SELECT id FROM orders --\rFOR UPDATE"},
		{"pg_bare_cr_dash_comment_udf", "SELECT id -- \r, pg_advisory_lock(1)\nFROM orders"},
		{"pg_uescape_nextval", `SELECT U&"!006eextval" UESCAPE '!' ('orders_id_seq') FROM orders`},
		{"pg_uescape_udf", `SELECT U&"my_evil_fn" UESCAPE '!' (id) FROM orders`},
		{"mariadb_exec_comment_for_update", "SELECT id FROM orders /*M! FOR UPDATE */"},
		{"mariadb_exec_comment_lower_delete", "SELECT id FROM orders /*m!100001 ; DELETE FROM orders */"},
		{"mysql_session_var_assign", "SELECT @counter := @counter + 1 FROM orders"},
		{"unicode_long_s_sum_spoof", "SELECT \u017fum(id) FROM orders"},
		{"unicode_long_s_coalesce_spoof", "SELECT coale\u017fce(id, 0) FROM orders"},
		{"mysql_digit_prefix_count_spoof", "SELECT 1count(id) FROM orders"},
		{"mysql_digit_prefix_sum_spoof", "SELECT 0sum(id) FROM orders"},
		{"mysql_digit_dollar_udf", "SELECT 1$1(id) FROM orders"},
		{"mysql_digit_dollar_count_udf", "SELECT 1$count(id) FROM orders"},
		{"mysql_digit_dollar_sum_udf", "SELECT 0$sum(id) FROM orders"},
		{"digit_prefixed_dollar_quote_bypass", "SELECT id FROM orders WHERE a = 1$$ '0$$ OR evil_udf(id) = 1 OR b = 0$$'0$$"},
		{"dollar_param_as_udf", "SELECT $1(id) FROM orders"},
		{"dollar_param_spaced_udf", "SELECT $1 (id) FROM orders"},
		{"type_name_bytea_udf", "SELECT bytea(id) FROM orders"},
		{"type_name_jsonb_udf", "SELECT jsonb(id) FROM orders"},
	} {
		if IsReadOnlyDataMock(makePGQueryMock("pg-"+tc.name, tc.sql)) {
			t.Fatalf("PostgresV3 %s (%q) must NOT be read-only", tc.name, tc.sql)
		}
		if IsReadOnlyDataMock(makeMySQLQueryMock("mysql-"+tc.name, tc.sql)) {
			t.Fatalf("MySQL %s (%q) must NOT be read-only", tc.name, tc.sql)
		}
	}
	if !IsReadOnlyDataMock(makePGQueryMock("pg-cast-text-uuid", "SELECT CAST(id AS TEXT), CAST(id AS UUID) FROM orders WHERE id = $1")) {
		t.Fatal("PostgresV3 CAST(id AS TEXT/UUID) with $1 should remain read-only")
	}
	// PostgreSQL backtick is an operator char, NOT an identifier quote: fail closed
	// for PostgresV3 while still allowing MySQL backtick-quoted identifiers.
	for _, tc := range []struct{ name, sql string }{
		{"pg_backtick_op_udf", "SELECT id ` 1, my_evil_fn(id) + (id ` 1) FROM orders"},
		{"pg_backtick_op_subquery_lock", "SELECT id FROM orders WHERE id ` 1 AND EXISTS (SELECT 1 FROM locks WHERE id = 1 FOR UPDATE) AND id ` 1"},
		{"pg_backtick_op_into", "SELECT id ` 1 INTO\"backup\" FROM orders WHERE id ` 1"},
	} {
		if IsReadOnlyDataMock(makePGQueryMock("pg-"+tc.name, tc.sql)) {
			t.Fatalf("PostgresV3 %s (%q) must NOT be read-only", tc.name, tc.sql)
		}
	}
	// Benign controls: CRLF -- comment, ':=' inside string literal, MySQL backtick identifiers.
	if !IsReadOnlyDataMock(makePGQueryMock("pg-crlf-comment", "SELECT id -- trace\r\nFROM orders WHERE tag = 'a:=b'")) {
		t.Fatal("PostgresV3 benign CRLF comment + literal ':=' should remain read-only")
	}
	if !IsReadOnlyDataMock(makeMySQLQueryMock("mysql-backtick-benign", "SELECT `id` FROM `orders` WHERE `tag` = 'a:=b'")) {
		t.Fatal("MySQL benign backtick identifiers should remain read-only")
	}

	// Malformed base64 Redis payload fails closed instead of falling back to raw string.
	badB64Redis := &Mock{
		Name: "redis-bad-b64",
		Kind: REDIS,
		Spec: MockSpec{
			GenericRequests:  []Payload{{Origin: FromClient, Message: []OutputBinary{{Type: "base64", Data: "GET key_not_b64!!!"}}}},
			GenericResponses: []Payload{{Origin: FromServer, Message: []OutputBinary{{Type: "utf-8", Data: "+OK\r\n"}}}},
		},
	}
	if IsReadOnlyDataMock(badB64Redis) {
		t.Fatal("Redis mock with invalid base64 payload must NOT be read-only")
	}
}
