package replay

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type credProbePayloadSource struct{ orig *models.Mock }

func (s credProbePayloadSource) LoadPayload(context.Context, models.PayloadAt) (*models.Mock, error) {
	c := *s.orig
	return &c, nil
}
func (credProbePayloadSource) SetPayloadMutator(models.PayloadMutator) {}
func (credProbePayloadSource) PayloadMutator() models.PayloadMutator   { return nil }

func credProbeMeta(extra map[string]string) map[string]string {
	md := map[string]string{"type": "mocks", "lifetime": models.MetadataLifetimePerTest}
	for k, v := range extra {
		md[k] = v
	}
	return md
}

type credProbeCase struct {
	name    string
	secrets []string
	mk      func(name string) *models.Mock
}

func credProbeHTTP(method, rawURL string, hdr map[string]string, body string) func(string) *models.Mock {
	return func(name string) *models.Mock {
		h := map[string]string{}
		for k, v := range hdr {
			h[k] = v
		}
		return &models.Mock{
			Version: "api.keploy.io/v1beta1",
			Name:    name,
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata:         credProbeMeta(map[string]string{"type": "HTTP_CLIENT"}),
				HTTPReq:          &models.HTTPReq{Method: models.Method(method), URL: rawURL, Header: h, Body: body},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"ok":"RESPBODYSECRET"}`},
				ReqTimestampMock: attrAt(1040),
				ResTimestampMock: attrAt(1045),
			},
		}
	}
}

func credProbeKind(kind models.Kind, md map[string]string, fill func(*models.Mock)) func(string) *models.Mock {
	return func(name string) *models.Mock {
		m := &models.Mock{
			Version: "api.keploy.io/v1beta1",
			Name:    name,
			Kind:    kind,
			Spec: models.MockSpec{
				Metadata:         credProbeMeta(md),
				ReqTimestampMock: attrAt(1040),
				ResTimestampMock: attrAt(1045),
			},
		}
		if fill != nil {
			fill(m)
		}
		return m
	}
}

func adversarialCredCases() []credProbeCase {
	long := strings.Repeat("LONGQSECRET", 30)
	mongoReq := func(m *models.Mock) { m.Spec.MongoRequests = []models.MongoRequest{{}} }
	mysqlReq := func(m *models.Mock) { m.Spec.MySQLRequests = []mysql.Request{{}} }
	grpcReq := func(m *models.Mock) { m.Spec.GRPCReq = &models.GrpcReq{} }
	return []credProbeCase{
		// HTTP: userinfo, query, fragment.
		{"h-userinfo-query-frag", []string{"alice", "PA55W0RDA", "TOKQUERYA", "FRAGSECRETA"},
			credProbeHTTP("POST", "http://alice:PA55W0RDA@payments:8080/charge?token=TOKQUERYA#FRAGSECRETA", nil, `{"card":"REQBODYSECRET"}`)},
		// HTTP: path segments that are tokens of every shape.
		{"h-reset-lowertoken", []string{"resettokenlowerq"}, credProbeHTTP("GET", "/reset/resettokenlowerq", map[string]string{"Host": "auth.example.com"}, "")},
		{"h-reset-jwt", []string{"eyJhbGciOiJIUzI1NiJ9", "eyJzdWIiOiJKV1RTRUNSRVQifQ", "JWTSIGSECRET"},
			credProbeHTTP("GET", "https://auth.example.com/reset/eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJKV1RTRUNSRVQifQ.JWTSIGSECRET", nil, "")},
		{"h-email-path", []string{"emailuser@example.org", "emailuser"}, credProbeHTTP("GET", "https://auth.example.com/users/emailuser@example.org/verify/482913", nil, "")},
		{"h-apikey-path", []string{"sk_live_APIKEYSECRET"}, credProbeHTTP("DELETE", "https://api.example.com/v1/keys/sk_live_APIKEYSECRET", nil, "")},
		{"h-uuid-path", []string{"3f2504e0-4f89-11d3-9a0c-0305e82c3301"}, credProbeHTTP("PUT", "/sessions/3f2504e0-4f89-11d3-9a0c-0305e82c3301", map[string]string{"Host": "sess.internal:9000"}, "")},
		{"h-camel-token", []string{"MagicLinkTokenAbc"}, credProbeHTTP("GET", "/login/MagicLinkTokenAbc", map[string]string{"Host": "auth.example.com"}, "")},
		// HTTP: path-only with "//userinfo@host".
		{"h-doubleslash-userinfo", []string{"bobuser", "HUNTER2X", "secretpathsegb"}, credProbeHTTP("POST", "//bobuser:HUNTER2X@evil.example.com/p/secretpathsegb", map[string]string{"Host": "evil.example.com"}, "")},
		// HTTP: fragment carrying OAuth token, path-only query + fragment.
		{"h-oauth-fragment", []string{"FRAGSECRETB"}, credProbeHTTP("GET", "https://auth.example.com/cb#access_token=FRAGSECRETB", nil, "")},
		{"h-pathonly-query-frag", []string{"CODESECRETC", "FRAGSECRETC"}, credProbeHTTP("GET", "/cb?code=CODESECRETC#FRAGSECRETC", map[string]string{"Host": "auth.example.com"}, "")},
		// HTTP: scheme-less, no path, bad escape, matrix params, %2F, control char, space.
		{"h-schemeless", []string{"schemelesssecret", "TOKQUERYD"}, credProbeHTTP("POST", "payments:8080/reset/schemelesssecret?token=TOKQUERYD", nil, "")},
		{"h-userinfo-nopath", []string{"carol", "PA55W0RDE"}, credProbeHTTP("GET", "http://carol:PA55W0RDE@payments:8080", nil, "")},
		{"h-badescape", []string{"dave", "PA55W0RDF", "badescsecret", "TOKQUERYF"}, credProbeHTTP("GET", "http://dave:PA55W0RDF@payments:8080/r%zz/badescsecret?token=TOKQUERYF", nil, "")},
		{"h-matrix", []string{"MATRIXSECRET"}, credProbeHTTP("GET", "/reset;token=MATRIXSECRET/x", map[string]string{"Host": "auth.example.com"}, "")},
		{"h-pct-slash", []string{"PCTSECRET"}, credProbeHTTP("GET", "/files/a%2FPCTSECRET", map[string]string{"Host": "files.example.com"}, "")},
		{"h-ctl-char", []string{"INJECTSECRET"}, credProbeHTTP("GET", "/a/b\nINJECTSECRET", map[string]string{"Host": "files.example.com"}, "")},
		{"h-space-path", []string{"spacesecret"}, credProbeHTTP("GET", "/a/x spacesecret", map[string]string{"Host": "files.example.com"}, "")},
		// HTTP: non-standard method, empty method, CONNECT authority.
		{"h-lower-method", []string{"erinusrq", "PA55W0RDG", "TOKQUERYG"}, credProbeHTTP("post", "http://erinusrq:PA55W0RDG@payments:8080/x?token=TOKQUERYG", nil, "")},
		{"h-empty-method", []string{"frank", "PA55W0RDH", "TOKQUERYH"}, credProbeHTTP("", "http://frank:PA55W0RDH@payments:8080/x?token=TOKQUERYH", nil, "")},
		{"h-connect", []string{"grace", "PA55W0RDI"}, credProbeHTTP("CONNECT", "grace:PA55W0RDI@proxy.example.com:443", nil, "")},
		// HTTP: secrets in Host header and IPv6 zone.
		{"h-host-userinfo", []string{"heidi", "HOSTPWJ"}, credProbeHTTP("GET", "/x", map[string]string{"Host": "heidi:HOSTPWJ@payments:8080"}, "")},
		{"h-host-space", []string{"HOSTSPK"}, credProbeHTTP("GET", "/x", map[string]string{"Host": "payments:8080 HOSTSPK"}, "")},
		{"h-host-frag", []string{"HOSTFRAGL"}, credProbeHTTP("GET", "/x", map[string]string{"Host": "payments:8080#HOSTFRAGL"}, "")},
		{"h-ipv6-zone", []string{"ZONESECRETM"}, credProbeHTTP("GET", "http://[fe80::1%25ZONESECRETM]:80/x", nil, "")},
		// HTTP: over 256 bytes (recomputed from disk when payload is left on disk).
		{"h-long", []string{"LONGQSECRET", "ivan", "PA55W0RDN", "longpathsecret"}, credProbeHTTP("POST", "http://ivan:PA55W0RDN@payments:8080/a/longpathsecret?token="+long, nil, "")},
		// SQS (HTTP mocks): query API, form body, JSON body.
		{"sqs-query", []string{"SQSBODYSECRET", "ATTRSECRET", "123456789012", "ordersqueuesecret"},
			credProbeHTTP("GET", "https://sqs.us-east-1.amazonaws.com/123456789012/ordersqueuesecret?Action=SendMessage&MessageBody=SQSBODYSECRET&MessageAttribute.1.Value.StringValue=ATTRSECRET", nil, "")},
		{"sqs-form", []string{"SQSFORMSECRET", "210987654321"}, credProbeHTTP("POST", "https://sqs.eu-west-1.amazonaws.com/210987654321/q", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, "Action=SendMessage&MessageBody=SQSFORMSECRET")},
		{"sqs-json", []string{"SQSJSONSECRET"}, credProbeHTTP("POST", "https://sqs.eu-west-1.amazonaws.com/", map[string]string{"X-Amz-Target": "AmazonSQS.SendMessage"}, `{"MessageBody":"SQSJSONSECRET"}`)},
		// HTTP2.
		{"h2-op", []string{"h2user", "H2PASS", "h2pathsecret", "H2KEY"},
			credProbeKind(models.HTTP2, map[string]string{"type": "HTTP2_CLIENT", "operation": "POST https://h2user:H2PASS@api.internal:8443/v1/pay/h2pathsecret?api_key=H2KEY", "destAddr": "api.internal:8443"}, nil)},
		// gRPC.
		{"grpc-query", []string{"GRPCQSECRET"}, credProbeKind(models.GRPC_EXPORT, map[string]string{"operation": "/orders.v1.OrderService/Create?auth=GRPCQSECRET", "destAddr": "orders:50051"}, grpcReq)},
		{"grpc-body", []string{"GRPCBODYSECRET"}, credProbeKind(models.GRPC_EXPORT, map[string]string{"operation": `/orders.v1.OrderService/Create {"token":"GRPCBODYSECRET"}`}, grpcReq)},
		{"grpc-bearer", []string{"GRPCBEARER"}, credProbeKind(models.GRPC_EXPORT, map[string]string{"operation": "gRPC authorization: Bearer GRPCBEARER"}, grpcReq)},
		{"grpc-jwt-seg", []string{"eyJhbGciOiJub25lIn0"}, credProbeKind(models.GRPC_EXPORT, map[string]string{"operation": "/svc.Auth/Verify/eyJhbGciOiJub25lIn0"}, grpcReq)},
		// MongoDB.
		{"mongo-now", nil, credProbeKind(models.Mongo, map[string]string{"operation": "OP_MSG insert app.users", "destAddr": "mongo:27017"}, mongoReq)},
		{"mongo-legacy", []string{"MONGOPWSECRET", "mongotokval"}, credProbeKind(models.Mongo, map[string]string{"operation": `{ OpMsg flags: 0, sections: [{ SectionSingle msg: {"insert":"users","documents":[{"password":"MONGOPWSECRET","t":"mongotokval"}]} }], checksum: 0 }`}, mongoReq)},
		{"mongo-filter", []string{"MONGOFILTERVAL"}, credProbeKind(models.Mongo, map[string]string{"operation": `find on app.users filter email {"email":"MONGOFILTERVAL"}`}, mongoReq)},
		{"mongo-sasl", []string{"MONGOSASLSECRET"}, credProbeKind(models.Mongo, map[string]string{"operation": `saslStart {"payload":"MONGOSASLSECRET"}`}, mongoReq)},
		{"mongo-fromreq", []string{"MONGOKEYSECRET"}, credProbeKind(models.Mongo, nil, func(m *models.Mock) {
			m.Spec.MongoRequests = []models.MongoRequest{{Message: &models.MongoOpMessage{Sections: []string{`{"authenticate":1,"user":"u","key":"MONGOKEYSECRET"}`}}}}
		})},
		{"mongo-long", []string{"MONGOLONGSECRET"}, credProbeKind(models.Mongo, map[string]string{"operation": `{ OpMsg sections: [{ SectionSingle msg: {"update":"users","updates":[{"q":{"_id":1},"u":{"$set":{"apiKey":"` + strings.Repeat("MONGOLONGSECRET", 20) + `"}}}]} }] }`}, mongoReq)},
		// MySQL.
		{"mysql-dq", []string{"MYSQLDQSECRET"}, credProbeKind(models.MySQL, map[string]string{"operation": `COM_QUERY SELECT * FROM users WHERE password = "MYSQLDQSECRET"`, "destAddr": "mysql:3306"}, mysqlReq)},
		{"mysql-backslash", []string{"MYSQLBSSECRET", "tailsecret"}, credProbeKind(models.MySQL, map[string]string{"operation": `COM_QUERY UPDATE users SET pw='MYSQLBSSECRET\' tailsecret' WHERE id=1`}, mysqlReq)},
		{"mysql-params", []string{"MYSQLPARAMSECRET"}, credProbeKind(models.MySQL, map[string]string{"operation": `COM_STMT_EXECUTE INSERT INTO t VALUES (?) params=[MYSQLPARAMSECRET]`}, mysqlReq)},
		{"mysql-comment", []string{"MYSQLCOMMENTSECRET", "MYSQLHASHSECRET", "MYSQLDASHSECRET"}, credProbeKind(models.MySQL, map[string]string{"operation": `COM_QUERY SELECT 1 /* MYSQLCOMMENTSECRET */ # MYSQLHASHSECRET -- MYSQLDASHSECRET`}, mysqlReq)},
		{"mysql-hex", []string{"4D59534B", "DEADBEEF99"}, credProbeKind(models.MySQL, map[string]string{"operation": `COM_QUERY SELECT x'4D59534B', 0xDEADBEEF99`}, mysqlReq)},
		{"mysql-identified", []string{"MYSQLIDENTSECRET"}, credProbeKind(models.MySQL, map[string]string{"operation": `COM_QUERY CREATE USER 'bob'@'%' IDENTIFIED BY 'MYSQLIDENTSECRET'`}, mysqlReq)},
		{"mysql-unclosed", []string{"MYSQLOPENSECRET"}, credProbeKind(models.MySQL, map[string]string{"operation": `COM_QUERY SELECT * FROM t WHERE a='MYSQLOPENSECRET`}, mysqlReq)},
		// Postgres (v1, v2, v3).
		{"pg-v2", []string{"PGSQSECRET"}, credProbeKind(models.PostgresV2, map[string]string{"operation": "SELECT * FROM sessions WHERE token = 'PGSQSECRET'", "destAddr": "postgres:5432"}, nil)},
		{"pg-dollar", []string{"PGDOLLARSECRET"}, credProbeKind(models.PostgresV2, map[string]string{"operation": "SELECT $tag$PGDOLLARSECRET$tag$"}, nil)},
		{"pg-escape", []string{"PGESCSECRET"}, credProbeKind(models.Postgres, map[string]string{"operation": `SELECT E'PGESC\'PGESCSECRET'`}, nil)},
		{"pg-v3-alter", []string{"PGV3SECRET"}, credProbeKind(models.PostgresV3, map[string]string{"operation": "ALTER USER bob WITH PASSWORD 'PGV3SECRET'"}, nil)},
		{"pg-num", []string{"4111111111111111"}, credProbeKind(models.PostgresV2, map[string]string{"operation": "SELECT * FROM cards WHERE pan = 4111111111111111"}, nil)},
		// Redis.
		{"redis-auth", []string{"REDISAUTHPW", "default"}, credProbeKind(models.REDIS, map[string]string{"operation": "AUTH default REDISAUTHPW", "destAddr": "redis:6379"}, nil)},
		{"redis-set", []string{"REDISKEYSECRET", "REDISVALSECRET"}, credProbeKind(models.REDIS, map[string]string{"operation": "SET session:REDISKEYSECRET REDISVALSECRET"}, nil)},
		{"redis-hello", []string{"REDISHELLOPW"}, credProbeKind(models.REDIS, map[string]string{"operation": "HELLO 3 AUTH default REDISHELLOPW"}, nil)},
		{"redis-colonkey", []string{"REDISCOLONSECRET"}, credProbeKind(models.REDIS, map[string]string{"operation": "session:abc:REDISCOLONSECRET"}, nil)},
		{"redis-reqop", []string{"REDISREQOPSECRET"}, credProbeKind(models.REDIS, map[string]string{"requestOperation": "AUTH REDISREQOPSECRET"}, nil)},
		// Kafka.
		{"kafka-cred-topic", []string{"kafkauser", "KAFKACRED", "KAFKATOK"}, func(name string) *models.Mock {
			return kafkaProduceMock(name, "kafkauser:KAFKACRED@kafka/t?token=KAFKATOK", "kafka:9092", attrAt(1040))
		}},
		{"kafka-extra", []string{"KAFKAKEYSECRET"}, func(name string) *models.Mock {
			m := kafkaProduceMock(name, "order-events", "kafka:9092", attrAt(1040))
			m.Spec.Metadata["operation"] = "Produce order-events key=KAFKAKEYSECRET"
			return m
		}},
		// DNS.
		{"dns-name", []string{"tenantdnssecret"}, credProbeKind(models.DNS, nil, func(m *models.Mock) { m.Spec.DNSReq = &models.DNSReq{Name: "api.tenantdnssecret.internal."} })},
		{"dns-op", []string{"tenantdnsop"}, credProbeKind(models.DNS, map[string]string{"operation": "A tenantdnsop.example.com"}, nil)},
		// Generic and Aerospike.
		{"generic", []string{"GENSECRET"}, credProbeKind(models.GENERIC, map[string]string{"operation": "AUTH user:GENSECRET", "destAddr": "db:5432"}, nil)},
		{"aerospike", []string{"AEROKEYSECRET"}, credProbeKind(models.Aerospike, map[string]string{"operation": "put ns:set:AEROKEYSECRET"}, nil)},
		// Destination from destAddr metadata with credentials, path, query, or IPv6 zone.
		{"dest-userinfo", []string{"destuser", "DESTPWQ"}, credProbeKind(models.GENERIC, map[string]string{"destAddr": "destuser:DESTPWQ@db:5432"}, nil)},
		{"dest-path", []string{"DESTPATHR"}, credProbeKind(models.REDIS, map[string]string{"destAddr": "db:5432/DESTPATHR"}, nil)},
		{"dest-query", []string{"DESTQS"}, credProbeKind(models.MySQL, map[string]string{"destAddr": "db:5432?t=DESTQS"}, mysqlReq)},
		{"dest-zone", []string{"DESTZONET"}, credProbeKind(models.PostgresV2, map[string]string{"destAddr": "[fe80::1%DESTZONET]:5432"}, nil)},
		// Malformed and portless destAddr combined with SQL operations (guards nilLookup fallback).
		{"dest-sql-slash-only", []string{"DESTSLASHONLY"}, credProbeKind(models.PostgresV2, map[string]string{"destAddr": "db/DESTSLASHONLY"}, nil)},
		{"dest-sql-port-slash-op", []string{"DESTPORTSLASH"}, credProbeKind(models.MySQL, map[string]string{"destAddr": "db:5432/DESTPORTSLASH", "operation": "SELECT 1"}, mysqlReq)},
		{"dest-sql-badport-op", []string{"DESTBADPORTPW"}, credProbeKind(models.PostgresV2, map[string]string{"destAddr": "user:DESTBADPORTPW", "operation": "SELECT 1"}, nil)},
		{"dest-sql-portless-dotted", nil, credProbeKind(models.PostgresV2, map[string]string{"destAddr": "tenantsecret.rds.internal", "operation": "SELECT 1"}, nil)},
		{"dest-sql-comment-colon", []string{"DESTCOMMENTSECRET"}, credProbeKind(models.MySQL, map[string]string{"requestOperation": "/*:a?b DESTCOMMENTSECRET */ SELECT 1"}, mysqlReq)},
	}
}

func TestMissingDepLogNamesAndUnmadeRowsNeverLeakSecrets(t *testing.T) {
	cases := adversarialCredCases()
	allSecrets := []string{"REQBODYSECRET", "RESPBODYSECRET"}
	for _, c := range cases {
		allSecrets = append(allSecrets, c.secrets...)
	}

	for _, onDisk := range []bool{false, true} {
		lookup := map[string]mockDisplayInfo{}
		kindByName := map[string]models.Kind{}
		var missing []models.UnconsumedMock
		var expected []models.MockEntry
		for _, c := range cases {
			m := c.mk(c.name)
			m.DeriveLifetime()
			if onDisk {
				m.LeavePayloadOnDisk(credProbePayloadSource{orig: c.mk(c.name)}, models.PayloadAt{Name: c.name})
			}
			addMockDisplayInfo(lookup, []*models.Mock{m})
			info := lookup[c.name]
			info.testDriven = true
			lookup[c.name] = info
			kindByName[c.name] = m.Kind
			missing = append(missing, models.UnconsumedMock{Name: c.name, Kind: string(m.Kind)})
			expected = append(expected, models.MockEntry{Name: c.name, Kind: string(m.Kind)})
		}

		// 1. Unmade outgoing-call rows (console table + WARN unmade_calls).
		rows := buildUnmadeOutgoingCallRows("ts-cred", "tc-cred", missing, lookup)
		if len(rows) != len(cases) {
			t.Fatalf("onDisk=%v: got %d unmade rows for %d cases", onDisk, len(rows), len(cases))
		}
		var table bytes.Buffer
		NewTestFailureStore().PrintOutgoingDiffTable(&table, rows)
		warnJoined := strings.Join(unmadeCallDescriptions(rows), "\n")
		if !strings.Contains(table.String(), "[Mongo] insert on app.users -> mongo:27017") {
			t.Errorf("onDisk=%v: expected Mongo OP_MSG to reshape to 'insert on app.users -> mongo:27017' in table:\n%s", onDisk, table.String())
		}
		if !strings.Contains(warnJoined, "[Mongo] insert on app.users -> {}:27017") {
			t.Errorf("onDisk=%v: expected Mongo OP_MSG to reshape to 'insert on app.users -> {}:27017' in warn:\n%s", onDisk, warnJoined)
		}

		// 2. The rows' names (the report file, keploy report, JUnit, NDJSON)
		// and their log names, across chunks <= depMissingRowCap so every
		// non-DNS mock is individually emitted (none hidden by the 50-row
		// cap), both WITH the lookup and WITHOUT it.
		var rowNames, logNames, nilRowNames, nilLogNames []string
		for start := 0; start < len(expected); start += depMissingRowCap {
			end := start + depMissingRowCap
			if end > len(expected) {
				end = len(expected)
			}
			dep := buildDepResults(expected[start:end], nil, true, nil, kindByName, lookup)
			rowNames = append(rowNames, models.MissingDepNames(dep.Rows)...)
			logNames = append(logNames, dep.LogNames...)
			nilDep := buildDepResults(expected[start:end], nil, true, nil, kindByName, nil)
			nilRowNames = append(nilRowNames, models.MissingDepNames(nilDep.Rows)...)
			nilLogNames = append(nilLogNames, nilDep.LogNames...)
		}
		// The overflow row passes through when > depMissingRowCap.
		fullDep := buildDepResults(expected, nil, true, nil, kindByName, lookup)
		if len(fullDep.LogNames) != depMissingRowCap+1 || len(fullDep.LogNames) != len(fullDep.Rows) ||
			fullDep.LogNames[depMissingRowCap] != fullDep.Rows[depMissingRowCap].Name ||
			!strings.Contains(fullDep.LogNames[depMissingRowCap], "more not consumed (presence)") {
			t.Fatalf("onDisk=%v: expected %d log names ending with the overflow row, got %d: %v", onDisk, depMissingRowCap+1, len(fullDep.LogNames), fullDep.LogNames)
		}

		for _, got := range [][]string{rowNames, logNames, nilRowNames, nilLogNames} {
			if len(got) != len(cases)-2 {
				t.Fatalf("onDisk=%v: expected %d non-DNS dependency rows, got rows=%d logs=%d nilRows=%d nilLogs=%d",
					onDisk, len(cases)-2, len(rowNames), len(logNames), len(nilRowNames), len(nilLogNames))
			}
		}
		rowJoined := strings.Join(rowNames, "\n")
		logJoined := strings.Join(logNames, "\n")
		nilJoined := strings.Join(append(nilRowNames, nilLogNames...), "\n")
		if !strings.Contains(rowJoined, "mongo insert on app.users -> mongo:27017 (presence)") {
			t.Errorf("onDisk=%v: expected the Mongo OP_MSG row named by its shape and whole host:\n%s", onDisk, rowJoined)
		}
		if !strings.Contains(logJoined, "mongo insert on app.users -> {}:27017 (presence)") {
			t.Errorf("onDisk=%v: expected the Mongo OP_MSG row's log name with its host's shape:\n%s", onDisk, logJoined)
		}
		if !strings.Contains(rowJoined, "postgres SELECT ? -> tenantsecret.rds.internal (presence)") ||
			!strings.Contains(logJoined, "postgres SELECT ? -> {}.{}.{} (presence)") {
			t.Errorf("onDisk=%v: expected a portless dotted SQL host whole in the row and shaped in its log name:\n%s\n%s", onDisk, rowJoined, logJoined)
		}
		if strings.Contains(warnJoined, "tenantsecret") || strings.Contains(logJoined, "tenantsecret") || strings.Contains(nilJoined, "tenantsecret") {
			t.Errorf("onDisk=%v: a log name leaked the portless dotted host label %q", onDisk, "tenantsecret")
		}
		for _, s := range allSecrets {
			if strings.Contains(table.String(), s) {
				t.Errorf("LEAK table onDisk=%v: %q", onDisk, s)
			}
			if strings.Contains(warnJoined, s) {
				t.Errorf("LEAK warn onDisk=%v: %q", onDisk, s)
			}
			if strings.Contains(rowJoined, s) {
				t.Errorf("LEAK DepResult.Name onDisk=%v: %q", onDisk, s)
			}
			if strings.Contains(logJoined, s) {
				t.Errorf("LEAK LogNames onDisk=%v: %q", onDisk, s)
			}
			if strings.Contains(nilJoined, s) {
				t.Errorf("LEAK nil-lookup rows onDisk=%v: %q", onDisk, s)
			}
		}
	}
}

func TestReplayRunDepLogsWriteNoSecretAtAnyLevel(t *testing.T) {
	cases := adversarialCredCases()
	// The package's TestMain clears KEPLOY_PROVEN, so each row sets the
	// switch: under it the per-test line is the Error line whatever the flag.
	for _, row := range []struct{ proven, assertDeps bool }{{false, false}, {false, true}, {true, false}} {
		proven, assertDeps := row.proven, row.assertDeps
		errorLine := assertDeps || proven
		mode := "debug_reported_only"
		if assertDeps {
			mode = "error_assert_dependencies"
		}
		if proven {
			mode = "error_proven_switch"
		}
		t.Run(mode, func(t *testing.T) {
			provenOn(t, proven)
			// Split across batches <= depMissingRowCap so every non-DNS mock is
			// emitted as its own row in missingDependencies rather than folded
			// behind the 50-row overflow cap.
			for start := 0; start < len(cases); start += depMissingRowCap {
				end := start + depMissingRowCap
				if end > len(cases) {
					end = len(cases)
				}
				batch := cases[start:end]

				h := newPartialRunHarness(t, 1, 0)
				h.cases[0].Name = "post-orders-1"
				pinWindows(h)
				h.replayer.config.Command = "./app"
				h.replayer.config.CommandType = string(utils.Native)
				h.replayer.config.Test.MaxFlakyChecks = 1
				h.replayer.config.Test.AssertDependencies = assertDeps

				var mocks []*models.Mock
				var entries []models.MockEntry
				secrets := []string{"REQBODYSECRET", "RESPBODYSECRET"}
				for _, c := range batch {
					m := c.mk(c.name)
					mocks = append(mocks, m)
					entries = append(entries, models.MockEntry{Name: m.Name, Kind: string(m.Kind)})
					secrets = append(secrets, c.secrets...)
				}
				h.mocks.filtered = mocks
				h.mappings.exists = true
				h.mappings.onDisk = map[string][]models.MockEntry{"post-orders-1": entries}
				h.replayer.hookImpl = prHooks{}

				var consoleBuf bytes.Buffer
				h.replayer.console = &consoleBuf
				core, logs := observer.New(zapcore.DebugLevel)
				h.replayer.logger = zap.New(core)

				saved := utils.ErrCode
				utils.ErrCode = 0
				t.Cleanup(func() { utils.ErrCode = saved })

				ctx, cancel := context.WithTimeout(context.Background(), prTimeout)
				defer cancel()
				_ = h.replayer.Start(ctx)

				out := consoleBuf.String()
				for _, s := range secrets {
					if strings.Contains(out, s) {
						t.Errorf("LEAK console (batch %d..%d): %q", start, end, s)
					}
				}

				enc := zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig())
				sawDepLog := false
				for _, e := range logs.All() {
					buf, err := enc.EncodeEntry(e.Entry, e.Context)
					if err != nil {
						t.Fatal(err)
					}
					line := buf.String()
					if errorLine && e.Level == zapcore.ErrorLevel && strings.Contains(e.Message, "dependency assertion failed") {
						sawDepLog = true
					}
					if !errorLine && e.Level == zapcore.DebugLevel && strings.Contains(e.Message, "expected dependencies were not observed during this test's window") {
						sawDepLog = true
					}
					for _, s := range append(secrets, "tenantsecret") {
						if strings.Contains(line, s) {
							t.Errorf("LEAK log level=%s (batch %d..%d): %q in %s", e.Level, start, end, s, strings.TrimSpace(line))
						}
					}
				}
				if !sawDepLog {
					t.Fatalf("expected dependency log line (assertDeps=%v) in batch %d..%d so the probe is not vacuous", assertDeps, start, end)
				}
				// The persisted rows, as `keploy report` prints them (the
				// report file, JUnit and NDJSON carry the same names).
				sawRows := false
				var persistedRows []models.TestResult
				if h.report.report != nil {
					persistedRows = h.report.report.Tests
				}
				for _, r := range persistedRows {
					text := models.FormatDepNotice(r.Result.DepResult) + models.FormatDepResults(r.Result.DepResult)
					sawRows = sawRows || len(r.Result.DepResult) > 0
					for _, s := range secrets {
						if strings.Contains(text, s) {
							t.Errorf("LEAK report (batch %d..%d): %q in %s", start, end, s, text)
						}
					}
				}
				if !sawRows {
					t.Fatalf("no dependency row was persisted in batch %d..%d; the report check would be vacuous", start, end)
				}
			}
		})
	}
}

func TestIsValidDestinationHostAndUnmadeDestinationComposeAndSchemeless(t *testing.T) {
	// Docker Compose service names with '_' are valid destination hosts.
	for _, host := range []string{"user_service:8080", "user_service", "order_service.internal:9000", "order_service.internal"} {
		if !isValidDestinationHost(host, true) {
			t.Errorf("isValidDestinationHost(%q, true) = false, want true", host)
		}
	}
	if !isValidDestinationHost("user_service:8080", false) {
		t.Error("isValidDestinationHost(\"user_service:8080\", false) = false, want true")
	}
	// Bare token with '_' (no port, no dot) and TLD with '_' remain rejected in fallback mode.
	for _, bad := range []string{"sk_live_APIKEYSECRET", "foo.bar_baz", "_bad:8080", "bad_:8080", "___:8080"} {
		if isValidDestinationHost(bad, false) {
			t.Errorf("isValidDestinationHost(%q, false) = true, want false", bad)
		}
	}

	// Host header with Docker Compose name preserves "-> user_service:8080" in console and shapes host in WARN.
	composeMock := credProbeHTTP("POST", "/orders/secret-id-123", map[string]string{"Host": "user_service:8080"}, "")("mock-compose")
	composeMock.DeriveLifetime()
	// Scheme-less IP:port/path?query with no Host header preserves "-> 127.0.0.1:8080" without leaking query.
	schemelessMock := credProbeHTTP("GET", "127.0.0.1:8080/x?q=QUERYSECRET", nil, "")("mock-schemeless")
	schemelessMock.DeriveLifetime()
	// Relative path with query must still yield no destination.
	relMock := credProbeHTTP("GET", "charge.php?token=QUERYSECRET", nil, "")("mock-rel")
	relMock.DeriveLifetime()

	lookup := map[string]mockDisplayInfo{}
	addMockDisplayInfo(lookup, []*models.Mock{composeMock, schemelessMock, relMock})
	for _, name := range []string{"mock-compose", "mock-schemeless", "mock-rel"} {
		info := lookup[name]
		info.testDriven = true
		lookup[name] = info
	}

	rows := buildUnmadeOutgoingCallRows("ts-1", "tc-1", []models.UnconsumedMock{
		{Name: "mock-compose", Kind: string(models.HTTP)},
		{Name: "mock-schemeless", Kind: string(models.HTTP)},
		{Name: "mock-rel", Kind: string(models.HTTP)},
	}, lookup)
	if len(rows) != 3 {
		t.Fatalf("got %d rows, want 3", len(rows))
	}
	if got := rows[0].MismatchReport.Destination; got != "user_service:8080" {
		t.Errorf("compose Destination = %q, want %q", got, "user_service:8080")
	}
	if got := rows[1].MismatchReport.Destination; got != "127.0.0.1:8080" {
		t.Errorf("schemeless Destination = %q, want %q", got, "127.0.0.1:8080")
	}
	if got := rows[2].MismatchReport.Destination; got != "" {
		t.Errorf("relative query Destination = %q, want empty", got)
	}
	warn := strings.Join(unmadeCallDescriptions(rows), "\n")
	if strings.Contains(warn, "user_service") || strings.Contains(warn, "QUERYSECRET") || strings.Contains(warn, "secret-id-123") {
		t.Errorf("WARN leaked host/secret: %s", warn)
	}
	if !strings.Contains(warn, "-> {}:8080") {
		t.Errorf("WARN should shape compose host to {}:8080, got: %s", warn)
	}
}
