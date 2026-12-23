package models

import (
	"fmt"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models/mysql"
)

func pgQueryMock(sql string) *Mock {
	return &Mock{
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

func mysqlQueryMock(sql string) *Mock {
	// Protocol 4.1 EOF packet: payloadLen=5, seq=1, header=0xfe, warnings=0, status=AUTOCOMMIT(0x0002).
	eof := []byte{0x05, 0x00, 0x00, 0x01, 0xfe, 0x00, 0x00, 0x02, 0x00}
	return &Mock{
		Kind: MySQL,
		Spec: MockSpec{
			MySQLRequests: []mysql.Request{
				{Message: &mysql.QueryPacket{Query: sql}},
			},
			MySQLResponses: []mysql.Response{
				{Message: &mysql.TextResultSet{FinalResponse: &mysql.GenericResponse{Data: eof}}},
			},
		},
	}
}

func roMongoOpMsgMock(reqJSON string) *Mock {
	return &Mock{
		Kind: Mongo,
		Spec: MockSpec{
			MongoRequests: []MongoRequest{
				{Message: &MongoOpMessage{Sections: []string{fmt.Sprintf("{ SectionSingle msg: %s }", reqJSON)}}},
			},
			MongoResponses: []MongoResponse{
				{Message: &MongoOpMessage{Sections: []string{`{ SectionSingle msg: {"cursor":{"firstBatch":[],"id":0,"ns":"app.items"},"ok":1} }`}}},
			},
		},
	}
}

func redisCommandMock(args ...string) *Mock {
	var b strings.Builder
	fmt.Fprintf(&b, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(a), a)
	}
	return &Mock{
		Kind: REDIS,
		Spec: MockSpec{
			GenericRequests: []Payload{
				{Message: []OutputBinary{{Type: "utf-8", Data: b.String()}}},
			},
			GenericResponses: []Payload{
				{Message: []OutputBinary{{Type: "utf-8", Data: "+OK\r\n"}}},
			},
		},
	}
}

func httpReadMock(method, body string, headers map[string]string) *Mock {
	return &Mock{
		Kind: HTTP,
		Spec: MockSpec{
			HTTPReq: &HTTPReq{
				Method: Method(method),
				URL:    "http://api.local/items",
				Header: headers,
				Body:   body,
			},
			HTTPResp: &HTTPResp{
				StatusCode: 200,
				Body:       `{"ok":true}`,
			},
		},
	}
}

func http2ReadMock(method, body string, headers map[string]string) *Mock {
	return &Mock{
		Kind: HTTP2,
		Spec: MockSpec{
			HTTP2Req: &HTTP2Req{
				Method:  Method(method),
				URL:     "/items",
				Headers: headers,
				Body:    body,
			},
			HTTP2Resp: &HTTP2Resp{
				StatusCode: 200,
				Body:       `{"ok":true}`,
			},
		},
	}
}

func TestIsReadOnlyDataMock_SQLConditions(t *testing.T) {
	allowed := []string{
		"SELECT id, name FROM items WHERE id = $1",
		"SELECT COUNT(*), COALESCE(MAX(price), 0) FROM items WHERE status IN ('a', 'b')",
		"SELECT CAST(id AS VARCHAR(32)), LOWER(name) FROM items ORDER BY id LIMIT 10",
		"SELECT id FROM items WHERE EXISTS (SELECT 1 FROM tags WHERE tags.item_id = items.id)",
	}
	for _, sql := range allowed {
		if !IsReadOnlyDataMock(pgQueryMock(sql)) {
			t.Errorf("Postgres pure SELECT should be read-only: %q", sql)
		}
		if !IsReadOnlyDataMock(mysqlQueryMock(sql)) {
			t.Errorf("MySQL pure SELECT should be read-only: %q", sql)
		}
	}

	rejected := []struct {
		name string
		sql  string
	}{
		{"for_update", "SELECT id FROM items WHERE id = 1 FOR UPDATE"},
		{"for_share", "SELECT id FROM items WHERE id = 1 FOR SHARE"},
		{"select_into", "SELECT id INTO temp_items FROM items"},
		{"nextval", "SELECT nextval('items_id_seq') FROM items"},
		{"setval", "SELECT setval('items_id_seq', 42) FROM items"},
		{"pg_advisory_lock", "SELECT pg_advisory_lock(1) FROM items"},
		{"lo_create", "SELECT lo_create(0) FROM items"},
		{"lo_open", "SELECT lo_open(1234, 131072) FROM items"},
		{"lo_put", "SELECT lo_put(1234, 0, 'x') FROM items"},
		{"dblink", "SELECT dblink('dbname=other', 'DELETE FROM t') FROM items"},
		{"user_func", "SELECT audit_touch(id) FROM items"},
		{"schema_qualified_func", "SELECT public.count(id) FROM items"},
		{"quoted_func", `SELECT "my_writer"(id) FROM items`},
		{"call", "CALL refresh_materialized_items()"},
		{"explain_analyze_write", "EXPLAIN ANALYZE DELETE FROM items WHERE id = 1"},
		{"with_insert", "WITH ins AS (INSERT INTO items(name) VALUES ('a') RETURNING id) SELECT id FROM ins"},
		{"with_update", "WITH upd AS (UPDATE items SET name='b' RETURNING id) SELECT id FROM upd"},
		{"with_delete", "WITH del AS (DELETE FROM items RETURNING id) SELECT id FROM del"},
	}
	for _, tc := range rejected {
		t.Run("pg/"+tc.name, func(t *testing.T) {
			if IsReadOnlyDataMock(pgQueryMock(tc.sql)) {
				t.Fatalf("Postgres SQL must NOT be classified read-only: %q", tc.sql)
			}
		})
		t.Run("mysql/"+tc.name, func(t *testing.T) {
			if IsReadOnlyDataMock(mysqlQueryMock(tc.sql)) {
				t.Fatalf("MySQL SQL must NOT be classified read-only: %q", tc.sql)
			}
		})
	}
}

func TestIsReadOnlyDataMock_MongoConditions(t *testing.T) {
	if !IsReadOnlyDataMock(roMongoOpMsgMock(`{"find":"items","filter":{"active":true},"$db":"app"}`)) {
		t.Fatal("plain Mongo find should be read-only")
	}
	if !IsReadOnlyDataMock(roMongoOpMsgMock(`{"aggregate":"items","pipeline":[{"$match":{"active":true}}],"cursor":{},"$db":"app"}`)) {
		t.Fatal("plain Mongo read-only aggregate should be read-only")
	}

	rejected := []struct {
		name string
		req  string
	}{
		{"aggregate_out", `{"aggregate":"items","pipeline":[{"$match":{}},{"$out":"copy"}],"cursor":{},"$db":"app"}`},
		{"aggregate_merge", `{"aggregate":"items","pipeline":[{"$match":{}},{"$merge":{"into":"copy"}}],"cursor":{},"$db":"app"}`},
		{"aggregate_nested_merge", `{"aggregate":"items","pipeline":[{"$unionWith":{"coll":"other","pipeline":[{"$merge":{"into":"copy"}}]}}],"cursor":{},"$db":"app"}`},
		{"findAndModify", `{"findAndModify":"items","query":{"id":1},"update":{"$set":{"x":2}},"$db":"app"}`},
		{"getMore_tailable", `{"getMore":123456,"collection":"events","maxTimeMS":1000,"$db":"app"}`},
		{"find_tailable", `{"find":"events","tailable":true,"awaitData":true,"$db":"app"}`},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			if IsReadOnlyDataMock(roMongoOpMsgMock(tc.req)) {
				t.Fatalf("Mongo command must NOT be classified read-only: %s", tc.req)
			}
		})
	}
}

func TestIsReadOnlyDataMock_RedisConditions(t *testing.T) {
	if !IsReadOnlyDataMock(redisCommandMock("GET", "k")) {
		t.Fatal("Redis GET should be read-only")
	}
	if !IsReadOnlyDataMock(redisCommandMock("HGETALL", "h")) {
		t.Fatal("Redis HGETALL should be read-only")
	}

	rejected := [][]string{
		{"GETDEL", "k"},
		{"GETEX", "k", "EX", "60"},
		{"GETSET", "k", "v"},
		{"SPOP", "s"},
		{"BLPOP", "q", "1"},
		{"BRPOP", "q", "1"},
		{"XREADGROUP", "GROUP", "g", "c", "STREAMS", "s", ">"},
		{"EVAL", "return redis.call('set', KEYS[1], ARGV[1])", "1", "k", "v"},
		{"EVALSHA", "deadbeef", "1", "k"},
		{"FCALL", "my_fn", "1", "k"},
		{"SCAN", "0", "MATCH", "user:*"},
		{"SCAN", "42", "COUNT", "10"},
	}
	for _, cmd := range rejected {
		t.Run(strings.Join(cmd, "_"), func(t *testing.T) {
			if IsReadOnlyDataMock(redisCommandMock(cmd...)) {
				t.Fatalf("Redis command %v must NOT be classified read-only", cmd)
			}
		})
	}
}

func TestIsReadOnlyDataMock_HTTPConditions(t *testing.T) {
	if !IsReadOnlyDataMock(httpReadMock("GET", "", map[string]string{"Accept": "application/json"})) {
		t.Fatal("plain HTTP GET without body/Upgrade should be read-only")
	}
	if !IsReadOnlyDataMock(http2ReadMock("GET", "", map[string]string{"accept": "application/json"})) {
		t.Fatal("plain HTTP/2 GET without body/Upgrade should be read-only")
	}

	if IsReadOnlyDataMock(httpReadMock("GET", `{"mutate":true}`, nil)) {
		t.Fatal("HTTP GET with request body must NOT be classified read-only")
	}
	if IsReadOnlyDataMock(httpReadMock("GET", "", map[string]string{"Upgrade": "websocket", "Connection": "Upgrade"})) {
		t.Fatal("HTTP GET with Upgrade header must NOT be classified read-only")
	}
	if IsReadOnlyDataMock(httpReadMock("GET", "", map[string]string{"Connection": "keep-alive, Upgrade"})) {
		t.Fatal("HTTP GET with Connection: Upgrade must NOT be classified read-only")
	}
	if IsReadOnlyDataMock(http2ReadMock("GET", `{"mutate":true}`, nil)) {
		t.Fatal("HTTP/2 GET with request body must NOT be classified read-only")
	}
	if IsReadOnlyDataMock(http2ReadMock("GET", "", map[string]string{"upgrade": "h2c"})) {
		t.Fatal("HTTP/2 GET with upgrade header must NOT be classified read-only")
	}
	if IsReadOnlyDataMock(http2ReadMock("GET", "", map[string]string{":protocol": "websocket"})) {
		t.Fatal("HTTP/2 GET with :protocol upgrade must NOT be classified read-only")
	}
	// Unknown/unclassified kind must fail closed.
	if IsReadOnlyDataMock(&Mock{Kind: GENERIC}) {
		t.Fatal("Generic/unknown mock kind must fail closed (not read-only)")
	}
}

func TestIsReadOnlyDataMock_SurvivesLeavePayloadOnDisk(t *testing.T) {
	roCases := []*Mock{
		httpReadMock("GET", "", map[string]string{"Accept": "application/json"}),
		http2ReadMock("GET", "", map[string]string{"accept": "application/json"}),
		pgQueryMock("SELECT id, name FROM items WHERE id = $1"),
		mysqlQueryMock("SELECT id, name FROM items WHERE id = 1"),
		roMongoOpMsgMock(`{"find":"items","filter":{"active":true},"$db":"app"}`),
		redisCommandMock("GET", "k"),
	}
	for i, m := range roCases {
		sigBefore, okBefore := ReadOnlyCallSignature(m)
		if !okBefore || sigBefore == "" || !IsReadOnlyDataMock(m) {
			t.Fatalf("roCases[%d] before LeavePayloadOnDisk: ok=%v sig=%q", i, okBefore, sigBefore)
		}
		m.LeavePayloadOnDisk(nil, PayloadAt{Name: m.Name})
		sigAfter, okAfter := ReadOnlyCallSignature(m)
		if !IsReadOnlyDataMock(m) || !okAfter || sigAfter != sigBefore {
			t.Fatalf("roCases[%d] after LeavePayloadOnDisk: ro=%v ok=%v sig=%q want %q", i, IsReadOnlyDataMock(m), okAfter, sigAfter, sigBefore)
		}
	}

	writeCases := []*Mock{
		httpReadMock("POST", `{"x":1}`, nil),
		httpReadMock("GET", `{"mutate":true}`, nil),
		httpReadMock("GET", "", map[string]string{"Upgrade": "websocket"}),
		pgQueryMock("SELECT nextval('items_id_seq') FROM items"),
		roMongoOpMsgMock(`{"aggregate":"items","pipeline":[{"$out":"copy"}],"cursor":{},"$db":"app"}`),
		redisCommandMock("GETDEL", "k"),
	}
	for i, m := range writeCases {
		m.LeavePayloadOnDisk(nil, PayloadAt{Name: m.Name})
		if IsReadOnlyDataMock(m) {
			t.Fatalf("writeCases[%d] after LeavePayloadOnDisk must stay false", i)
		}
		if sig, ok := ReadOnlyCallSignature(m); ok || sig != "" {
			t.Fatalf("writeCases[%d] after LeavePayloadOnDisk must have empty signature; got %q", i, sig)
		}
	}
}

func TestReadOnlyCallSignature_DifferentAnswersNeverCollide(t *testing.T) {
	// Probe (b): same request signature, different recorded answer MUST produce
	// different ReadOnlyCallSignature values so an in-window test read with a
	// different answer is NEVER moved to worker scope.
	h1 := httpReadMock("GET", "", map[string]string{"Accept": "application/json"})
	h1.Spec.HTTPResp.Body = `{"ver":1}`
	h2 := httpReadMock("GET", "", map[string]string{"Accept": "application/json"})
	h2.Spec.HTTPResp.Body = `{"ver":2}`
	s1, ok1 := ReadOnlyCallSignature(h1)
	s2, ok2 := ReadOnlyCallSignature(h2)
	if !ok1 || !ok2 || s1 == s2 {
		t.Fatalf("HTTP same request different body collided: ok=(%v,%v) s1=%q s2=%q", ok1, ok2, s1, s2)
	}

	p1 := pgQueryMock("SELECT val FROM cfg WHERE id = $1")
	p1.Spec.PostgresV3.Query.Response = &PostgresV3Response{CommandComplete: "SELECT 1", Rows: []PostgresV3Cells{{{Value: "v1"}}}}
	p2 := pgQueryMock("SELECT val FROM cfg WHERE id = $1")
	p2.Spec.PostgresV3.Query.Response = &PostgresV3Response{CommandComplete: "SELECT 1", Rows: []PostgresV3Cells{{{Value: "v2"}}}}
	ps1, pok1 := ReadOnlyCallSignature(p1)
	ps2, pok2 := ReadOnlyCallSignature(p2)
	if !pok1 || !pok2 || ps1 == ps2 {
		t.Fatalf("Postgres same request different rows collided: ok=(%v,%v) s1=%q s2=%q", pok1, pok2, ps1, ps2)
	}

	r1 := redisCommandMock("GET", "cfg")
	r1.Spec.GenericResponses = []Payload{{Message: []OutputBinary{{Type: "utf-8", Data: "$2\r\nv1\r\n"}}}}
	r2 := redisCommandMock("GET", "cfg")
	r2.Spec.GenericResponses = []Payload{{Message: []OutputBinary{{Type: "utf-8", Data: "$2\r\nv2\r\n"}}}}
	rs1, rok1 := ReadOnlyCallSignature(r1)
	rs2, rok2 := ReadOnlyCallSignature(r2)
	if !rok1 || !rok2 || rs1 == rs2 {
		t.Fatalf("Redis same request different answer collided: ok=(%v,%v) s1=%q s2=%q", rok1, rok2, rs1, rs2)
	}
}
