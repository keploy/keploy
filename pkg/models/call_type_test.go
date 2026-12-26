package models

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models/mysql"
)

// A served call and a missed call of the same query have the same type, though
// their summaries differ ("MongoDB OP_MSG find shop.uiOrderItems" and
// "find on uiOrderItems"): the recording read as its parser's miss reads the
// live call, with no value of either. Calls of another type differ. Mutation:
// keep the database in a mock's Mongo type, the host or query in an HTTP
// one's, a MySQL miss's packet type, or the case of a SQL table or a method,
// and a row fails.
func TestAServedAndAMissedCallOfOneQueryHaveOneCallType(t *testing.T) {
	mongoMock := func(section, op string) *Mock {
		return &Mock{Kind: Mongo, Spec: MockSpec{
			Metadata:      map[string]string{"operation": op},
			MongoRequests: []MongoRequest{{Message: &MongoOpMessage{Sections: []string{"{ SectionSingle msg: " + section + " }"}}}},
		}}
	}
	for _, row := range []struct {
		name string
		mock *Mock
		miss UnmatchedCall
		want string
	}{
		{
			"MongoDB find, the mock's summary naming its database",
			mongoMock(`{"find":"uiOrderItems","filter":{"key":"k-1f2e"},"$db":"shop"}`, "OP_MSG find shop.uiOrderItems"),
			UnmatchedCall{Protocol: "MongoDB", ActualSummary: "find on uiOrderItems"},
			"Mongo:find:uiOrderItems",
		},
		{
			"MongoDB command on no collection",
			mongoMock(`{"hello":1,"$db":"admin"}`, "OP_MSG hello admin.$cmd"),
			UnmatchedCall{Protocol: "MongoDB", ActualSummary: "hello"},
			"Mongo:hello",
		},
		{
			"HTTP, the mock's URL with host, id and query",
			&Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "GET", URL: "http://vault.example.com:8200/v1/jobs/42?standbyok=true"}}},
			UnmatchedCall{Protocol: "HTTP", ActualSummary: "GET /v1/jobs/77"},
			"Http:GET:/v1/jobs/{}",
		},
		{
			"HTTP, the miss's path already in its shape",
			&Mock{Kind: HTTP, Spec: MockSpec{HTTPReq: &HTTPReq{Method: "get", URL: "http://vault.example.com/v1/sys/health"}}},
			UnmatchedCall{Protocol: "HTTP", ActualSummary: "GET /v1/sys/health"},
			"Http:GET:/v1/sys/health",
		},
		{
			"HTTP/2",
			&Mock{Kind: HTTP2, Spec: MockSpec{HTTP2Req: &HTTP2Req{Method: "POST", URL: "https://api.example.com/v2/items?page=3"}}},
			UnmatchedCall{Protocol: "HTTP/2", ActualSummary: "POST /v2/items", Operation: "query Items"},
			"Http:POST:/v2/items",
		},
		{
			"PostgreSQL v3",
			&Mock{Kind: PostgresV3, Spec: MockSpec{PostgresV3: &PostgresV3Spec{Type: PostgresV3TypeQuery, Query: &PostgresV3QuerySpec{SQLNormalized: "select id, name from public.users where id = $1"}}}},
			UnmatchedCall{Protocol: "PostgreSQL", ActualSummary: `SELECT id, name FROM public."Users" WHERE id = $1`},
			"Postgres:SELECT:users",
		},
		{
			"MySQL, the miss led by its packet type",
			&Mock{Kind: MySQL, Spec: MockSpec{MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{Message: &mysql.QueryPacket{Query: "INSERT INTO `orders` (id, total) VALUES (7, 12.5)"}}}}}},
			UnmatchedCall{Protocol: "MySQL", ActualSummary: "COM_QUERY INSERT INTO `orders` (id, total) VALUES (?, ?)"},
			"MySQL:INSERT:orders",
		},
		{
			"gRPC",
			&Mock{Kind: GRPC_EXPORT, Spec: MockSpec{GRPCReq: &GrpcReq{Headers: GrpcHeaders{PseudoHeaders: map[string]string{":path": "/jobs.v1.Jobs/List"}}}}},
			UnmatchedCall{Protocol: "gRPC", ActualSummary: "/jobs.v1.Jobs/List"},
			"gRPC:/jobs.v1.Jobs/List",
		},
		{
			"Redis",
			&Mock{Kind: REDIS, Spec: MockSpec{GenericRequests: []Payload{{Message: []OutputBinary{{Data: "*2\r\n$3\r\nGET\r\n$9\r\nsess-1f2e\r\n"}}}}}},
			UnmatchedCall{Protocol: "Redis", Command: "get"},
			"Redis:GET",
		},
		{
			"a protocol keploy reads no type of",
			&Mock{Kind: GENERIC},
			UnmatchedCall{Protocol: "Generic", Command: "PRODUCE"},
			"Generic",
		},
		{
			"DNS",
			&Mock{Kind: DNS, Spec: MockSpec{DNSReq: &DNSReq{Name: "poller.example.com."}}},
			UnmatchedCall{Protocol: "DNS", ActualSummary: "A poller.example.com."},
			"",
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			if got := MockCallType(row.mock); got != row.want {
				t.Errorf("MockCallType = %q; want %q", got, row.want)
			}
			if got := MissCallType(row.miss); got != row.want {
				t.Errorf("MissCallType = %q; want %q", got, row.want)
			}
		})
	}

	// A collection or table named by a value is {} on both sides.
	if got, want := MissCallType(UnmatchedCall{Protocol: "MongoDB", ActualSummary: "find on tenant_42"}), "Mongo:find:{}"; got != want {
		t.Errorf("a collection named by a value: %q; want %q", got, want)
	}

	// Another call of a family is another type.
	for _, row := range []struct{ a, b UnmatchedCall }{
		{UnmatchedCall{Protocol: "MongoDB", ActualSummary: "find on uiOrderItems"}, UnmatchedCall{Protocol: "MongoDB", ActualSummary: "find on apps"}},
		{UnmatchedCall{Protocol: "MongoDB", ActualSummary: "find on apps"}, UnmatchedCall{Protocol: "MongoDB", ActualSummary: "insert on apps"}},
		{UnmatchedCall{Protocol: "HTTP", ActualSummary: "GET /v1/jobs"}, UnmatchedCall{Protocol: "HTTP", ActualSummary: "POST /v1/jobs"}},
		{UnmatchedCall{Protocol: "HTTP", ActualSummary: "POST /graphql", Operation: "query Jobs"}, UnmatchedCall{Protocol: "HTTP", ActualSummary: "POST /graphql", Operation: "mutation CreateJob"}},
		{UnmatchedCall{Protocol: "PostgreSQL", ActualSummary: "SELECT 1 FROM users"}, UnmatchedCall{Protocol: "PostgreSQL", ActualSummary: "SELECT 1 FROM jobs"}},
	} {
		if MissCallType(row.a) == MissCallType(row.b) {
			t.Errorf("%q and %q have one type, %q", row.a.ActualSummary, row.b.ActualSummary, MissCallType(row.a))
		}
	}
}
