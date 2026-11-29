package models

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// SQLShape must never leak bare-word values in SET statements, connection
// strings (libpq/ODBC/DSN), DDL/DCL credential clauses, VALUES tuples, or
// non-SQL strings passed in a SQL-kind operation, while keeping SQL keywords
// and table/column identifiers readable and keeping every shape idempotent.
func TestSQLShapeBareWordValuesAndConnStrings(t *testing.T) {
	cases := []struct {
		name, in, want string
		forbidden      []string
	}{
		// Postgres / MySQL SET bare-word values.
		{"pg SET bare word", "SET app.api_key = X", "SET app.api_key = ?", []string{" X"}},
		{"pg SET bare lowercase secret", "SET app.api_key = mysecret", "SET app.api_key = ?", []string{"mysecret"}},
		{"pg SET LOCAL TO bare value", "SET LOCAL app.api_key TO MagicLinkTokenAbc", "SET LOCAL app.api_key TO ?", []string{"MagicLinkTokenAbc"}},
		{"pg SET SESSION bare token", "SET SESSION app.token = sk_live_APIKEYSECRET", "SET SESSION app.token = ?", []string{"sk_live_APIKEYSECRET"}},
		{"pg SET quoted value", "SET SESSION app.token = 'PGSECRET'", "SET SESSION app.token = ?", []string{"PGSECRET"}},
		{"pg SET multi-value list", "SET search_path = secret_tenant, public", "SET search_path = ?, ?", []string{"secret_tenant", "public"}},
		{"mysql SET multi-assignment", "SET @tok = secretone, @@session.x = secrettwo", "SET @tok = ?, @@session.x = ?", []string{"secretone", "secrettwo"}},
		{"pg SET TIME ZONE bare", "SET TIME ZONE UTC", "SET TIME ZONE ?", []string{"UTC"}},
		{"pg SET ROLE bare", "SET ROLE secret_role", "SET ROLE ?", []string{"secret_role"}},
		{"pg SET SESSION AUTHORIZATION bare", "SET SESSION AUTHORIZATION alice", "SET SESSION AUTHORIZATION ?", []string{"alice"}},
		{"mysql SET NAMES bare", "SET NAMES utf8mb4", "SET NAMES ?", []string{"utf8mb4"}},
		{"mysql SET CHARACTER SET bare", "SET CHARACTER SET utf8mb4", "SET CHARACTER SET ?", []string{"utf8mb4"}},
		{"mysql SET PASSWORD FOR bare", "SET PASSWORD FOR alice = mypass", "SET PASSWORD FOR ? = ?", []string{"alice", "mypass"}},
		{"pg SET TRANSACTION keywords kept", "SET TRANSACTION ISOLATION LEVEL READ COMMITTED", "SET TRANSACTION ISOLATION LEVEL READ COMMITTED", nil},
		{"COM_QUERY SET bare", "COM_QUERY SET app.api_key = MYSECRET", "COM_QUERY SET app.api_key = ?", []string{"MYSECRET"}},
		{"multi-statement SELECT then SET", "SELECT 1; SET app.api_key = MYSECRET", "SELECT ?; SET app.api_key = ?", []string{"MYSECRET"}},
		{"multi-statement SELECT then non-SQL AUTH", "SELECT 1; AUTH default MYSECRET", "SELECT ?; ?", []string{"default", "MYSECRET"}},
		{"multi-statement SELECT then libpq conn", "SELECT 1; host=db password=MYSECRET", "SELECT ?; host=? password=?", []string{"MYSECRET"}},
		{"multi-statement SELECT then SCRAM", "SELECT 1; SCRAM-SHA-256 n,,n=alice,r=NONCESECRET", "SELECT ?; ?", []string{"alice", "NONCESECRET"}},
		{"multi-statement SELECT then COM_CHANGE_USER", "SELECT 1; COM_CHANGE_USER alice MYSECRET", "SELECT ?; COM_CHANGE_USER ?", []string{"alice", "MYSECRET"}},
		{"SET base64 == in list not treated as assignment", "SET app.keys = firstval, MYSECRET==", "SET app.keys = ?, ?", []string{"firstval", "MYSECRET"}},
		{"SET base64 lowercase == in list", "SET app.tokens = tok1, resettokenlowerq==", "SET app.tokens = ?, ?", []string{"resettokenlowerq"}},
		{"SET base64 trailing = in list", "SET app.tokens = tok1, MagicLinkTokenAbc=", "SET app.tokens = ?, ?", []string{"MagicLinkTokenAbc"}},
		{"SET parenthesized value followed by SELECT", "SET app.a = (MYSECRET); SELECT 1", "SET app.a = (?); SELECT ?", []string{"MYSECRET"}},
		{"ALTER SYSTEM SET bare", "ALTER SYSTEM SET app.api_key = MYSECRET", "ALTER SYSTEM SET app.api_key = ?", []string{"MYSECRET"}},
		{"ALTER ROLE SET bare", "ALTER ROLE alice SET app.api_key = MYSECRET", "ALTER ROLE ? SET app.api_key = ?", []string{"alice", "MYSECRET"}},
		{"ALTER USER CURRENT_USER SET bare", "ALTER USER CURRENT_USER SET app.api_key = MYSECRET", "ALTER USER CURRENT_USER SET app.api_key = ?", []string{"MYSECRET"}},
		{"ALTER DATABASE SET bare", "ALTER DATABASE prod SET app.api_key = MYSECRET", "ALTER DATABASE prod SET app.api_key = ?", []string{"MYSECRET"}},
		{"SET backslash quote fails closed", `SET app.api_key = 'it\'s' ; SELECT 'tail'`, "SET app.api_key = ? …", []string{"tail"}},
		{"SET already shaped idempotent", "SET app.api_key = ?", "SET app.api_key = ?", nil},
		{"SET dollar placeholder preserved", "SET app.api_key = $1", "SET app.api_key = $1", nil},

		// DDL/DCL credential clauses.
		{"ALTER USER WITH PASSWORD bare", "ALTER USER bob WITH PASSWORD PGV3SECRET", "ALTER USER ? WITH PASSWORD ?", []string{"bob", "PGV3SECRET"}},
		{"ALTER USER WITH PASSWORD quoted", "ALTER USER bob WITH PASSWORD 'PGV3SECRET'", "ALTER USER ? WITH PASSWORD ?", []string{"bob", "PGV3SECRET"}},
		{"ALTER USER PASSWORD without WITH", "ALTER USER bob PASSWORD MYSECRET", "ALTER USER ? PASSWORD ?", []string{"bob", "MYSECRET"}},
		{"CREATE USER PASSWORD without WITH", "CREATE USER bob PASSWORD MYSECRET", "CREATE USER ? PASSWORD ?", []string{"bob", "MYSECRET"}},
		{"ALTER ROLE SUPERUSER PASSWORD", "ALTER ROLE bob SUPERUSER PASSWORD MYSECRET", "ALTER ROLE ? SUPERUSER PASSWORD ?", []string{"bob", "MYSECRET"}},
		{"CREATE ROLE CREATEDB PASSWORD", "CREATE ROLE bob CREATEDB PASSWORD MYSECRET", "CREATE ROLE ? CREATEDB PASSWORD ?", []string{"bob", "MYSECRET"}},
		{"ALTER USER CURRENT_USER WITH PASSWORD", "ALTER USER CURRENT_USER WITH PASSWORD MYSECRET", "ALTER USER CURRENT_USER WITH PASSWORD ?", []string{"MYSECRET"}},
		{"ALTER ROLE SESSION_USER WITH PASSWORD", "ALTER ROLE SESSION_USER WITH PASSWORD MYSECRET", "ALTER ROLE SESSION_USER WITH PASSWORD ?", []string{"MYSECRET"}},
		{"CREATE USER IDENTIFIED BY bare", "CREATE USER bob IDENTIFIED BY MYSQLIDENTSECRET", "CREATE USER ? IDENTIFIED BY ?", []string{"bob", "MYSQLIDENTSECRET"}},
		{"CREATE USER IDENTIFIED WITH plugin BY", "CREATE USER bob IDENTIFIED WITH mysql_native_password BY MYSECRET", "CREATE USER ? IDENTIFIED WITH mysql_native_password BY ?", []string{"bob", "MYSECRET"}},
		{"ALTER USER IDENTIFIED WITH plugin BY", "ALTER USER bob IDENTIFIED WITH caching_sha256_password BY MYSECRET", "ALTER USER ? IDENTIFIED WITH caching_sha256_password BY ?", []string{"bob", "MYSECRET"}},
		{"CREATE USER quoted host IDENTIFIED BY quoted", "COM_QUERY CREATE USER 'bob'@'%' IDENTIFIED BY 'MYSQLIDENTSECRET'", "COM_QUERY CREATE USER ?@? IDENTIFIED BY ?", []string{"bob", "MYSQLIDENTSECRET"}},
		{"CREATE ROLE LOGIN PASSWORD bare", "CREATE ROLE alice LOGIN PASSWORD MYPASS", "CREATE ROLE ? LOGIN PASSWORD ?", []string{"alice", "MYPASS"}},

		// Connection strings (libpq / ODBC / DSN URLs).
		{"libpq host and password", "host=db password=X", "host=? password=?", []string{"=db", "=X"}},
		{"libpq full conninfo", "host=db.internal port=5432 user=alice password=PA55W0RDA dbname=prod sslmode=require", "host=? port=? user=? password=? dbname=? sslmode=?", []string{"db.internal", "5432", "alice", "PA55W0RDA", "prod", "require"}},
		{"libpq quoted values", `host=db password='my secret' user="alice"`, "host=? password=? user=?", []string{"my secret", "alice"}},
		{"libpq quoted semicolon stays libpq", `host=db password='a;b' user=alice`, "host=? password=? user=?", []string{"a;b", "alice"}},
		{"libpq backslash quote fails closed", `host=db password='my\'secret' user=bob`, "host=? password=? …", []string{"secret", "bob"}},
		{"libpq punctuation value", "host=db password=sk_live_abc-123/xyz+456==", "host=? password=?", []string{"sk_live", "abc", "xyz"}},
		{"libpq single pair", "password=MYSECRET", "password=?", []string{"MYSECRET"}},
		{"odbc semicolon pairs", "Server=db.internal;Database=prod;Uid=alice;Pwd=MYSECRET;", "Server=?;Database=?;Uid=?;Pwd=?;", []string{"db.internal", "prod", "alice", "MYSECRET"}},
		{"odbc space and equals inside value", "Server=db;Pwd=my MYSECRET=1;Uid=alice", "Server=?;Pwd=?;Uid=?", []string{"MYSECRET", "alice"}},
		{"odbc host password space and equals", "host=db;password=foo resettokenlowerq=bar", "host=?;password=?", []string{"resettokenlowerq", "bar"}},
		{"odbc backslash quote fails closed", `Server=db;Pwd='my\'secret';Uid=alice`, "Server=?;Pwd=? …", []string{"secret", "alice"}},
		{"odbc bare backslash fails closed", `Server=db;Pwd=my\secret;Uid=alice`, "Server=?;Pwd=? …", []string{"secret", "alice"}},
		{"odbc unclosed quote fails closed", "Server=db;Pwd='unclosed", "Server=?;Pwd=? …", []string{"unclosed"}},
		{"postgres URL DSN", "postgres://alice:PA55W0RDA@db:5432/prod?password=TOKQUERYA", "?", []string{"alice", "PA55W0RDA", "TOKQUERYA"}},
		{"mysql URL DSN", "mysql://root:MYSECRET@127.0.0.1:3306/app", "?", []string{"root", "MYSECRET"}},

		// Non-SQL strings and MySQL wire commands carrying credentials.
		{"non-SQL AUTH string", "AUTH default REDISAUTHPW", "?", []string{"default", "REDISAUTHPW"}},
		{"non-SQL SCRAM payload", "SCRAM-SHA-256 n,,n=alice,r=NONCESECRET", "?", []string{"alice", "NONCESECRET"}},
		{"non-SQL startup message", "StartupMessage user=alice database=prod password=MYSECRET", "?", []string{"alice", "MYSECRET"}},
		{"COM_CHANGE_USER masks creds", "COM_CHANGE_USER alice MYSECRET", "COM_CHANGE_USER ?", []string{"alice", "MYSECRET"}},
		{"COM_INIT_DB masks db", "COM_INIT_DB secret_tenant_db", "COM_INIT_DB ?", []string{"secret_tenant_db"}},

		// Unquoted literals inside VALUES and general SQL.
		{"INSERT VALUES bare words", "INSERT INTO t VALUES (MYSECRET, 42, 'x')", "INSERT INTO t VALUES (?, ?, ?)", []string{"MYSECRET", "42"}},
		{"INSERT VALUES multi-row", "INSERT INTO t (a, b) VALUES (secretone, secrettwo), (secretthree, 9)", "INSERT INTO t (a, b) VALUES (?, ?), (?, ?)", []string{"secretone", "secrettwo", "secretthree"}},
		{"INSERT VALUES keeps func and NULL", "INSERT INTO t VALUES (NOW(), MYSECRET, NULL)", "INSERT INTO t VALUES (NOW(), ?, NULL)", []string{"MYSECRET"}},
		{"INSERT ON CONFLICT preserves column assign", "INSERT INTO t (a, b) VALUES (1, 2) ON CONFLICT (a) DO UPDATE SET b = EXCLUDED.b", "INSERT INTO t (a, b) VALUES (?, ?) ON CONFLICT (a) DO UPDATE SET b = EXCLUDED.b", nil},
		{"WHERE unquoted UUID", "SELECT * FROM t WHERE id = 550e8400-e29b-41d4-a716-446655440000", "SELECT * FROM t WHERE id = ?", []string{"550e8400", "e29b", "a716"}},
		{"WHERE unquoted email", "SELECT * FROM t WHERE email = alice@example.com", "SELECT * FROM t WHERE email = ?", []string{"alice", "example"}},
		{"WHERE unquoted JWT", "SELECT * FROM t WHERE tok = eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ4In0.JWTSIGSECRET", "SELECT * FROM t WHERE tok = ?", []string{"eyJhbGciOiJIUzI1NiJ9", "JWTSIGSECRET"}},
		{"WHERE unquoted alnum password", "SELECT * FROM t WHERE pw = PA55W0RDA", "SELECT * FROM t WHERE pw = ?", []string{"PA55W0RDA"}},
		{"WHERE unquoted hex digest", "SELECT * FROM t WHERE h = deadbeefcafe1234", "SELECT * FROM t WHERE h = ?", []string{"deadbeefcafe1234"}},
		{"WHERE unquoted prefixed api key", "SELECT * FROM t WHERE k = sk_live_APIKEYSECRET", "SELECT * FROM t WHERE k = ?", []string{"sk_live_APIKEYSECRET"}},

		// Valid SQL keywords and identifiers preserved.
		{"SELECT columns and join preserved", "SELECT o.id, col1, t2.c3 FROM orders o JOIN users u ON o.user_id = u.id WHERE u.active = true", "SELECT o.id, col1, t2.c3 FROM orders o JOIN users u ON o.user_id = u.id WHERE u.active = true", nil},
		{"UPDATE column-to-column preserved", "UPDATE users SET a = b WHERE id = 7", "UPDATE users SET a = b WHERE id = ?", nil},
		{"ALTER TABLE SET NOT NULL preserved", "ALTER TABLE users ALTER COLUMN email SET NOT NULL", "ALTER TABLE users ALTER COLUMN email SET NOT NULL", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SQLShape(tc.in)
			require.Equal(t, tc.want, got)
			require.Equal(t, got, SQLShape(got), "SQLShape must be idempotent")
			for _, f := range tc.forbidden {
				require.NotContains(t, got, f, "leaked %q in %q", f, got)
			}
		})
	}
}

// Probe credential markers across SQL bare-word value positions
// (SET, connection strings, DDL credentials, VALUES, non-SQL operations)
// through SQLShape, CallShape, MissShape, and UnmatchedCall.Sanitized().
func TestSQLShapeCredentialMarkersNeverLeak(t *testing.T) {
	markers := []string{
		"PA55W0RDA",
		"TOKQUERYA",
		"FRAGSECRETA",
		"resettokenlowerq",
		"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJKV1RTRUNSRVQifQ.JWTSIGSECRET",
		"emailuser@example.org",
		"sk_live_APIKEYSECRET",
		"3f2504e0-4f89-11d3-9a0c-0305e82c3301",
		"MagicLinkTokenAbc",
		"HUNTER2X",
		"MYSQLDQSECRET",
		"MYSQLIDENTSECRET",
		"PGSQSECRET",
		"PGV3SECRET",
		"4111111111111111",
		"REDISAUTHPW",
		"MONGOPWSECRET",
		"GENSECRET",
	}
	templates := []struct {
		name string
		fn   func(m string) string
	}{
		{"pg_set_eq", func(m string) string { return "SET app.api_key = " + m }},
		{"pg_set_local_to", func(m string) string { return "SET LOCAL app.token TO " + m }},
		{"pg_set_role", func(m string) string { return "SET ROLE " + m }},
		{"mysql_set_var", func(m string) string { return "COM_QUERY SET @secret = " + m }},
		{"libpq_conninfo", func(m string) string { return "host=db user=alice password=" + m + " dbname=app" }},
		{"odbc_conninfo", func(m string) string { return "Server=db;Uid=alice;Pwd=" + m + ";" }},
		{"dsn_url", func(m string) string { return "postgres://alice:" + m + "@db:5432/app?token=" + m }},
		{"alter_user_pw", func(m string) string { return "ALTER USER bob WITH PASSWORD " + m }},
		{"create_user_id", func(m string) string { return "CREATE USER bob IDENTIFIED BY " + m }},
		{"insert_values", func(m string) string { return "INSERT INTO secrets VALUES (" + m + ")" }},
		{"non_sql_auth", func(m string) string { return "AUTH default " + m }},
		{"com_change_user", func(m string) string { return "COM_CHANGE_USER alice " + m }},
	}
	for _, tmpl := range templates {
		for _, marker := range markers {
			q := tmpl.fn(marker)
			gotSQL := SQLShape(q)
			require.NotContains(t, gotSQL, marker, "%s leaked marker via SQLShape(%q) = %q", tmpl.name, q, gotSQL)
			for _, proto := range []string{"PostgreSQL", "PostgresV2", "MySQL"} {
				gotCall := CallShape(proto, q)
				require.NotContains(t, gotCall, marker, "%s leaked marker via CallShape(%s, %q) = %q", tmpl.name, proto, q, gotCall)
				miss := UnmatchedCall{Protocol: proto, ActualSummary: q}
				gotMiss := MissShape(miss)
				require.NotContains(t, gotMiss, marker, "%s leaked marker via MissShape(%s, %q) = %q", tmpl.name, proto, q, gotMiss)
				san := miss.Sanitized()
				require.NotContains(t, san.ActualSummary, marker, "%s leaked marker via Sanitized(%s, %q) = %q", tmpl.name, proto, q, san.ActualSummary)
			}
		}
	}
}

// CallShape("MongoDB", ...) reaches its fixed point in a single pass across
// non-collection commands, mixed-case commands, $cmd namespaces, and
// adversarial inputs: shape(shape(x)) == shape(x).
func TestCallShapeMongoIdempotent(t *testing.T) {
	exact := []struct {
		name, in, want string
	}{
		{"createUser drops db.user in one pass", "createUser on admin.bob", "createUser"},
		{"createUser drops bare user", "createUser on bob", "createUser"},
		{"dropUser drops db.user in one pass", "dropUser on app.alice", "dropUser"},
		{"grantRolesToUser drops db.user in one pass", "grantRolesToUser on admin.carol", "grantRolesToUser"},
		{"saslStart drops db.payload in one pass", "saslStart on admin.secret", "saslStart"},
		{"authenticate drops db.user in one pass", "authenticate on admin.alice", "authenticate"},
		{"isMaster keeps admin.$cmd", "isMaster on admin.$cmd", "isMaster on admin.$cmd"},
		{"isMaster keeps $cmd", "isMaster on $cmd", "isMaster on $cmd"},
		{"isMaster shapes tenant db.$cmd", "isMaster on tenant_42.$cmd", "isMaster on {}.$cmd"},
		{"non-collection deep dot $cmd dropped", "isMaster on a.b.$cmd", "isMaster"},
		{"mixed-case non-camelCase collection cmd drops ns", "fInD on users", "{}"},
		{"collection cmd preserves db.coll", "find on api.app_config_audits", "find on api.app_config_audits"},
		{"collection cmd with filter", "find on api.users filter appId,name", "find on api.users filter appId,name"},
	}
	for _, tc := range exact {
		t.Run(tc.name, func(t *testing.T) {
			once := CallShape("MongoDB", tc.in)
			require.Equal(t, tc.want, once)
			twice := CallShape("MongoDB", once)
			require.Equal(t, once, twice, "CallShape(MongoDB) not idempotent on %q: once=%q twice=%q", tc.in, once, twice)
		})
	}

	adversarial := []string{
		"",
		"   ",
		"createUser",
		"createUser on",
		"createUser on admin",
		"createUser on admin.bob",
		"createUser on admin.bob.extra",
		"createUser on admin.bob filter secret,a.b",
		"createUser on tenant_42.bob",
		"createUser on $cmd",
		"createUser on admin.$cmd",
		"createUser on .$cmd",
		"createUser on $cmd.$cmd",
		"isMaster on a.b.$cmd",
		"find on users",
		"find on api.users",
		"find on tenant_42.users_123",
		"find on .",
		"find on ..",
		"find on {}",
		"find on filter",
		"find on on filter a,b",
		"find on users filter",
		"find on users filter ",
		"find on users filter ,",
		"find on users filter ,,,",
		"find on users filter a,a,b",
		"find on users filter …",
		"find on users filter …,a,…",
		"find on users filter a,…,b",
		"find filter a,b",
		"fInD on users",
		"fInD on api.users filter a,b",
		"FIND on users",
		"Find on users",
		"findAndModify on api.users",
		"12345 on users",
		"{} on users",
		"{} on $cmd",
		"{} on admin.$cmd",
		"on on users",
		"on on admin.bob",
		"on on $cmd",
		"filter on users",
		"filter filter a,b",
		`{ OpMsg flags: 0, sections: [{ SectionSingle msg: {"insert":"users"} }] }`,
		`saslStart {"payload":"SECRET"}`,
		"getMore on 8723648723",
	}
	for i, s := range adversarial {
		t.Run(fmt.Sprintf("prop/%d", i), func(t *testing.T) {
			once := CallShape("MongoDB", s)
			twice := CallShape("MongoDB", once)
			require.Equal(t, once, twice, "CallShape(MongoDB) not idempotent on %q: once=%q twice=%q", s, once, twice)
			miss := UnmatchedCall{Protocol: "MongoDB", ActualSummary: s}
			mOnce := MissShape(miss)
			mTwice := MissShape(UnmatchedCall{Protocol: "MongoDB", ActualSummary: mOnce})
			require.Equal(t, mOnce, mTwice, "MissShape(MongoDB) not idempotent on %q: once=%q twice=%q", s, mOnce, mTwice)
			require.Equal(t, mOnce, CallShape("MongoDB", mOnce), "CallShape(MissShape) mismatch on %q", s)
		})
	}

	// MissShape with ReceivedReq for mixed-case non-camelCase command must also
	// round-trip through CallShape("MongoDB", ...).
	mixedMiss := UnmatchedCall{
		Protocol:      "MongoDB",
		ActualSummary: "fInD on users",
		ReceivedReq:   `{"cmd":{"$db":"api","fInD":"users","filter":{"a":1}}}`,
	}
	gotMixed := MissShape(mixedMiss)
	require.Equal(t, gotMixed, CallShape("MongoDB", gotMixed), "MissShape with mixed-case cmd must be idempotent")
	require.Equal(t, gotMixed, MissShape(UnmatchedCall{Protocol: "MongoDB", ActualSummary: gotMixed}))
}

func FuzzCallShapeMongoIdempotent(f *testing.F) {
	for _, s := range []string{
		"createUser on admin.bob",
		"isMaster on admin.$cmd",
		"isMaster on $cmd",
		"find on api.users filter a,b,…",
		"fInD on users",
		"on on admin.bob filter x",
		"{} on users",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		once := CallShape("MongoDB", s)
		if twice := CallShape("MongoDB", once); twice != once {
			t.Fatalf("CallShape(MongoDB, %q) = %q, second pass = %q", s, once, twice)
		}
	})
}

func FuzzSQLShapeIdempotent(f *testing.F) {
	for _, s := range []string{
		"SET app.api_key = X",
		"SET LOCAL app.token TO mysecret",
		"host=db password=X",
		"Server=db;Pwd=X;",
		"postgres://alice:pw@db:5432/app",
		"SELECT * FROM users WHERE email = 'alice@example.com' AND id = 42",
		"INSERT INTO t VALUES (MYSECRET, 1)",
		"ALTER USER bob WITH PASSWORD SECRET",
		"COM_QUERY SET app.api_key = SECRET",
		"SET--@0!",
		"SET…!",
		`SET =0 ("0`,
		`SET =0)0"`,
		`A=;="000`,
		`A=""0`,
		"ALTER-@0 0",
		"SELECT@00!",
		"INSERt!",
		"0000=0000000000000",
		`Server=db;Pwd='my\'secret';Uid=alice`,
		`Server=db;Pwd=my\secret;Uid=alice`,
		"Server=db;Pwd='unclosed",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		once := SQLShape(s)
		// Statements truncated at maxSQLText end with "…" and may shorten by
		// one word on a second pass (documented on CallShape); check exact
		// idempotency for every untruncated shape.
		if len(once) >= maxSQLText {
			return
		}
		if twice := SQLShape(once); twice != once {
			t.Fatalf("SQLShape(%q) = %q, second pass = %q", s, once, twice)
		}
	})
}
