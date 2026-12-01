package replayer

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"gopkg.in/yaml.v3"
)

// A MySQL miss report carries the masked statement shape and per-parameter /
// per-literal metadata (type, byte length, same-as-recorded vs differs-from-
// recorded) on both ClosestMockReq and ReceivedReq without ever printing any
// SQL literal or parameter value.
func TestMySQLMissReportCarriesBothWholeCommands(t *testing.T) {
	const (
		byID         = "SELECT id, name FROM products WHERE id = ?"
		byIDDrifted  = "SELECT id, name FROM products WHERE id = ? AND stock >= 0 LIMIT 1"
		byIDShape    = "SELECT id, name FROM products WHERE id = ? AND stock >= <num> LIMIT <num>"
		usersByOrg   = "SELECT name FROM users WHERE id = ? AND org = ?"
		usersByKey   = "SELECT name FROM users WHERE id = ? AND api_key = ?"
		recordedRead = "SELECT name FROM users WHERE id = 1"
		driftedRead  = "SELECT name, email FROM users WHERE id = 1"
	)
	for _, tc := range []struct {
		name         string
		db           func() *fakeMockDb
		strict       bool
		send         func(c mysqlClient)
		wantClosest  string
		wantReceived string
		forbidden    []string
	}{{
		name: "an execute of a prepared statement whose WHERE drifted",
		db: func() *fakeMockDb {
			return &fakeMockDb{session: []*models.Mock{nativeHandshake(),
				preparedMock("mock-prepare-by-id", "0", 1, byID, stmtT0),
				executedMock("mock-execute-by-id", 1, stmtT0.Add(time.Millisecond), "row", "", "val-41-secret")}}
		},
		send:         prepareAndExecute(byIDDrifted, "val-41-secret"),
		wantClosest:  "COM_STMT_EXECUTE " + byID + "\nparam 1: <masked> (VAR_STRING, 13 bytes, same as recorded)",
		wantReceived: "COM_STMT_EXECUTE " + byIDShape + "\nparam 1: <masked> (VAR_STRING, 13 bytes, same as recorded)",
		forbidden:    []string{"val-41-secret"},
	}, {
		name: "a text query that drifted",
		db: func() *fakeMockDb {
			return &fakeMockDb{session: []*models.Mock{nativeHandshake(), queryRecorded("mock-users", recordedRead, nil)}}
		},
		send: func(c mysqlClient) {
			c.send(0, append([]byte{mysql.COM_QUERY}, driftedRead...))
		},
		wantClosest:  "COM_QUERY SELECT name FROM users WHERE id = <num>\nliteral 1: <num> (1 bytes)",
		wantReceived: "COM_QUERY SELECT name, email FROM users WHERE id = <num>\nliteral 1: <num> (1 bytes)",
	}, {
		name: "a text query written on several lines that drifted",
		db: func() *fakeMockDb {
			return &fakeMockDb{session: []*models.Mock{nativeHandshake(), queryRecorded("mock-users", "SELECT name\nFROM users\nWHERE id = 1", nil)}}
		},
		send: func(c mysqlClient) {
			c.send(0, append([]byte{mysql.COM_QUERY}, "SELECT name, email\nFROM users\nWHERE id = 1"...))
		},
		wantClosest:  "COM_QUERY SELECT name FROM users WHERE id = <num>\nliteral 1: <num> (1 bytes)",
		wantReceived: "COM_QUERY SELECT name, email FROM users WHERE id = <num>\nliteral 1: <num> (1 bytes)",
	}, {
		name: "an execute whose bound value drifted, under the strict gate",
		db: func() *fakeMockDb {
			return &fakeMockDb{session: []*models.Mock{nativeHandshake(),
				preparedMock("mock-prepare-users", "0", 1, usersByOrg, stmtT0),
				executedMock("mock-execute-users", 1, stmtT0.Add(time.Millisecond), "user row", "", "val-41-secret", "acme")}}
		},
		strict:       true,
		send:         prepareAndExecute(usersByOrg, "val-41-secret", "globex"),
		wantClosest:  "COM_STMT_EXECUTE " + usersByOrg + "\nparam 1: <masked> (VAR_STRING, 13 bytes, same as recorded)\nparam 2: <masked> (VAR_STRING, 4 bytes)",
		wantReceived: "COM_STMT_EXECUTE " + usersByOrg + "\nparam 1: <masked> (VAR_STRING, 13 bytes, same as recorded)\nparam 2: <masked> (VAR_STRING, 6 bytes, differs from recorded)",
		forbidden:    []string{"val-41-secret", "acme", "globex"},
	}, {
		name: "an execute whose bound value the recording redacted",
		db: func() *fakeMockDb {
			exec := executedMock("mock-execute-users", 1, stmtT0.Add(time.Millisecond), "user row", "", "val-41-secret", redactedPlaceholder)
			exec.Noise = redactedNoise
			return &fakeMockDb{session: []*models.Mock{nativeHandshake(), preparedMock("mock-prepare-users", "0", 1, usersByKey, stmtT0), exec}}
		},
		strict:       true,
		send:         prepareAndExecute(usersByKey, "val-42-secret", liveSecret),
		wantClosest:  "COM_STMT_EXECUTE " + usersByKey + "\nparam 1: <masked> (VAR_STRING, 13 bytes)\nparam 2: <masked> (VAR_STRING, redacted in the recording)",
		wantReceived: "COM_STMT_EXECUTE " + usersByKey + "\nparam 1: <masked> (VAR_STRING, 13 bytes, differs from recorded)\nparam 2: <masked> (VAR_STRING, redacted in the recording)",
		forbidden:    []string{"val-41-secret", "val-42-secret", liveSecret, redactedPlaceholder},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			rep, logs := missOf(t, tc.db(), models.OutgoingOptions{MockNoiseStrict: tc.strict}, tc.send)
			assert.Equal(t, tc.wantClosest, rep.ClosestMockReq, "the recorded command of %s", rep.ClosestMock)
			assert.Equal(t, tc.wantReceived, rep.ReceivedReq, "the live command")
			assertNoReportLeaks(t, rep, logs, tc.forbidden...)
		})
	}
}

// assertNoReportLeaks verifies that none of secrets appears in any serialized
// surface of rep (JSON, YAML, %+v) or in the replay's debug logs.
func assertNoReportLeaks(t *testing.T, rep *models.MockMismatchReport, logs []observer.LoggedEntry, secrets ...string) {
	t.Helper()
	js, err := json.Marshal(rep)
	require.NoError(t, err)
	ym, err := yaml.Marshal(rep)
	require.NoError(t, err)
	surfaces := map[string]string{
		"json": string(js),
		"yaml": string(ym),
		"text": reportText(rep),
		"logs": logText(logs),
	}
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		for name, content := range surfaces {
			assert.NotContains(t, content, secret, "surface %s leaked %q", name, secret)
		}
	}
}

// prepareAndExecute prepares sql and executes it binding vals.
func prepareAndExecute(sql string, vals ...string) func(c mysqlClient) {
	return func(c mysqlClient) {
		c.send(0, append([]byte{mysql.COM_STMT_PREPARE}, sql...))
		ok := c.read()
		if len(ok) < 5 || ok[0] != 0x00 {
			c.t.Fatalf("the PREPARE was answered with %x, want a COM_STMT_PREPARE_OK", ok)
		}
		exec := executeBytes(binary.LittleEndian.Uint32(ok[1:5]), vals...)
		pkt := binary.LittleEndian.AppendUint32(nil, uint32(len(exec)))
		pkt[3] = 0
		sent := make(chan error, 1)
		go func() {
			_, err := c.c.Write(append(pkt, exec...))
			sent <- err
		}()
		_, _ = io.Copy(io.Discard, c.c)
		if err := <-sent; err != nil {
			c.t.Fatalf("the client's EXECUTE: %v", err)
		}
	}
}

func queryCmd(sql string, attrs ...mysql.Parameter) mysql.Request {
	return mysql.Request{PacketBundle: mysql.PacketBundle{
		Header:  &mysql.PacketInfo{Header: &mysql.Header{}, Type: "COM_QUERY"},
		Message: &mysql.QueryPacket{Query: sql, ParameterCount: len(attrs), Parameters: attrs},
	}}
}

func executeCmd(params ...mysql.Parameter) mysql.Request {
	return mysql.Request{PacketBundle: mysql.PacketBundle{
		Header:  &mysql.PacketInfo{Header: &mysql.Header{}, Type: "COM_STMT_EXECUTE"},
		Message: &mysql.StmtExecutePacket{StatementID: 7, ParameterCount: len(params), Parameters: params},
	}}
}

func mockOf(reqs ...mysql.Request) *models.Mock {
	m := &models.Mock{Name: "mock-closest", Kind: models.MySQL}
	m.Spec.MySQLRequests = reqs
	return m
}

func str(v string) mysql.Parameter {
	return mysql.Parameter{Type: uint16(mysql.FieldTypeVarString), Value: v}
}

func missNaming(mock *models.Mock, stmt, liveType string, places redactedPlaces) *mockMiss {
	c, ok := recordedShown(mock, stmt, liveType)
	return &mockMiss{closest: c, closestOK: ok, places: places}
}

const stmtByID = "SELECT id FROM t WHERE id = ?"

func execOf(stmt string) *wire.DecodeContext {
	return &wire.DecodeContext{StmtIDToQuery: map[uint32]string{7: stmt}}
}

// Every field line in ClosestMockReq and ReceivedReq is single-line "key: value",
// even when bound values or attribute names contain line breaks.
func TestWholeRequestsKeepOneLinePerField(t *testing.T) {
	miss := missNaming(mockOf(executeCmd(str("a\r\nb"))), stmtByID, "COM_STMT_EXECUTE", redactedPlaces{})
	closest, received := miss.wholeRequests(executeCmd(str("a\nc")), execOf(stmtByID))
	assert.Equal(t, "COM_STMT_EXECUTE "+stmtByID+"\nparam 1: <masked> (VAR_STRING, 4 bytes)", closest)
	assert.Equal(t, "COM_STMT_EXECUTE "+stmtByID+"\nparam 1: <masked> (VAR_STRING, 3 bytes, differs from recorded)", received)
	assert.NotContains(t, closest+received, "a\r\nb")
	assert.NotContains(t, closest+received, "a\nc")
	for _, side := range []string{closest, received} {
		for _, line := range strings.Split(side, "\n")[1:] {
			assert.Contains(t, line, ": ", "a field line the CLI would drop")
		}
	}
}

// The statement is bounded to maxRenderedStatement, literals are capped at
// maxRenderedLiterals, and attribute names are capped at maxRenderedName.
func TestWholeRequestsBoundTheStatement(t *testing.T) {
	bulk := "INSERT INTO t VALUES " + strings.Repeat("(1, 'row'), ", 2000) + "(1, 'row')"
	miss := missNaming(mockOf(queryCmd("INSERT INTO t VALUES (1, 'row')")), "", "COM_QUERY", redactedPlaces{})
	closest, received := miss.wholeRequests(queryCmd(bulk, mysql.Parameter{Name: strings.Repeat("n", 500), Value: "secretval"}), nil)
	require.NotEmpty(t, closest)
	assert.NotContains(t, received, "secretval")
	assert.NotContains(t, received, "'row'")
	lines := strings.Split(received, "\n")
	assert.LessOrEqual(t, len(lines[0]), len("COM_QUERY ")+maxRenderedStatement)
	assert.Contains(t, received, "literals not shown:")
	for _, line := range lines[1:] {
		if strings.HasPrefix(line, "attribute ") {
			assert.LessOrEqual(t, len(line), len("attribute : <masked> (DECIMAL, 9 bytes, differs from recorded)")+maxRenderedName)
		}
	}
}

// A 16 MiB parameter value is hashed without copying and renders in constant
// size with accurate byte length and differs-from-recorded status.
func TestWholeRequestsReadALargeValueOnlyAsFarAsTheyShowIt(t *testing.T) {
	huge := strings.Repeat("x", 16<<20)
	miss := missNaming(mockOf(executeCmd(str(huge+"1"))), stmtByID, "COM_STMT_EXECUTE", redactedPlaces{})
	start := time.Now()
	closest, received := miss.wholeRequests(executeCmd(str(huge+"2")), execOf(stmtByID))
	assert.Less(t, time.Since(start), 5*time.Second)
	assert.Contains(t, closest, fmt.Sprintf("(VAR_STRING, %d bytes)", len(huge)+1))
	assert.Contains(t, received, fmt.Sprintf("(VAR_STRING, %d bytes, differs from recorded)", len(huge)+1))
	assert.NotContains(t, closest+received, "xxxx")
	assert.Less(t, len(received), len(stmtByID)+128)
}

// Identical commands (same statement shape, same parameter values, same query
// attribute values) omit ClosestMockReq so the CLI does not print an empty diff,
// while differing values of the same length/type ALWAYS produce a visible diff.
func TestWholeRequestsIdenticalVsDifferingValues(t *testing.T) {
	t.Run("identical command omits ClosestMockReq", func(t *testing.T) {
		miss := missNaming(mockOf(executeCmd(str("41"))), stmtByID, "COM_STMT_EXECUTE", redactedPlaces{})
		closest, received := miss.wholeRequests(executeCmd(str("41")), execOf(stmtByID))
		assert.Empty(t, closest)
		assert.Contains(t, received, "same as recorded")
		assert.NotContains(t, received, "41")
	})

	t.Run("identical query attribute omits ClosestMockReq", func(t *testing.T) {
		attr := mysql.Parameter{Name: "traceparent", Type: uint16(mysql.FieldTypeVarString), Value: "00-a-01"}
		miss := missNaming(mockOf(queryCmd("SELECT 1", attr)), "", "COM_QUERY", redactedPlaces{})
		closest, received := miss.wholeRequests(queryCmd("SELECT 1", attr), nil)
		assert.Empty(t, closest)
		assert.Contains(t, received, "attribute traceparent: <masked> (VAR_STRING, 7 bytes, same as recorded)")
		assert.NotContains(t, received, "00-a-01")
	})

	t.Run("differing query attribute of same length renders diff without value", func(t *testing.T) {
		recAttr := mysql.Parameter{Name: "traceparent", Type: uint16(mysql.FieldTypeVarString), Value: "00-a-01"}
		liveAttr := mysql.Parameter{Name: "traceparent", Type: uint16(mysql.FieldTypeVarString), Value: "00-b-01"}
		miss := missNaming(mockOf(queryCmd("SELECT 1", recAttr)), "", "COM_QUERY", redactedPlaces{})
		closest, received := miss.wholeRequests(queryCmd("SELECT 1", liveAttr), nil)
		assert.Contains(t, closest, "attribute traceparent: <masked> (VAR_STRING, 7 bytes)")
		assert.Contains(t, received, "attribute traceparent: <masked> (VAR_STRING, 7 bytes, differs from recorded)")
		assert.NotContains(t, closest+received, "00-a-01")
		assert.NotContains(t, closest+received, "00-b-01")
	})

	t.Run("differing param of same length and type renders diff without value", func(t *testing.T) {
		miss := missNaming(mockOf(executeCmd(str("oldpass1"))), stmtByID, "COM_STMT_EXECUTE", redactedPlaces{})
		closest, received := miss.wholeRequests(executeCmd(str("newpass2")), execOf(stmtByID))
		assert.Contains(t, closest, "param 1: <masked> (VAR_STRING, 8 bytes)")
		assert.Contains(t, received, "param 1: <masked> (VAR_STRING, 8 bytes, differs from recorded)")
		assert.NotContains(t, closest+received, "oldpass1")
		assert.NotContains(t, closest+received, "newpass2")
	})
}

// Restaged test sets widen places to everyPlace: both sides render as redacted.
func TestWholeRequestsRedactBothSidesOfARestagedMiss(t *testing.T) {
	miss := missNaming(mockOf(queryCmd("SELECT ssn FROM people WHERE id = 1")), "", "COM_QUERY", everyPlace)
	closest, received := miss.wholeRequests(queryCmd("SELECT ssn FROM people WHERE id = 2"), nil)
	assert.Equal(t, "COM_QUERY "+valueRedacted, received)
	assert.Empty(t, closest)
}

// A recording of multiple commands of the live type, or a legacy query-attribute
// recording, is not paired as ClosestMockReq.
func TestWholeRequestsShowNoRecordingTheyCannotPairWithTheCall(t *testing.T) {
	miss := missNaming(mockOf(executeCmd(str("1")), executeCmd(str("2"))), stmtByID, "COM_STMT_EXECUTE", redactedPlaces{})
	closest, received := miss.wholeRequests(executeCmd(str("3")), execOf(stmtByID))
	assert.Empty(t, closest)
	assert.NotEmpty(t, received)

	legacy := mockOf(queryCmd("7 00-a5ff-01SELECT 1 AS v", mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "traceparent"}))
	require.True(t, legacyRecordedMock(legacy))
	miss = missNaming(legacy, "", "COM_QUERY", redactedPlaces{})
	closest, _ = miss.wholeRequests(queryCmd("SELECT 2 AS v", mysql.Parameter{Name: "traceparent", Value: "00-b-01"}), nil)
	assert.Empty(t, closest)
}

func TestNamedForViewShowsTheRecordingTheFieldDiffsAreOf(t *testing.T) {
	a, b, n := mockOf(), mockOf(), mockOf()
	got, q := namedForView(a, "qa", nil, "", n)
	assert.Same(t, a, got)
	assert.Equal(t, "qa", q)
	got, _ = namedForView(a, "qa", a, "qa", n)
	assert.Same(t, a, got)
	got, q = namedForView(nil, "", b, "qb", n)
	assert.Same(t, b, got)
	assert.Equal(t, "qb", q)
	got, q = namedForView(nil, "qn", nil, "", n)
	assert.Same(t, n, got)
	assert.Equal(t, "qn", q)
	got, _ = namedForView(a, "qa", b, "qb", n)
	assert.Nil(t, got)
}

// Parameter types (including unsigned and NULL) are shown clearly without values.
func TestWholeRequestsShowEachValuesType(t *testing.T) {
	miss := missNaming(mockOf(executeCmd(mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong) | 0x8000, Unsigned: true, Value: uint64(41)})), stmtByID, "COM_STMT_EXECUTE", redactedPlaces{})
	closest, received := miss.wholeRequests(executeCmd(mysql.Parameter{Type: uint16(mysql.FieldTypeNULL), Value: nil}), execOf(stmtByID))
	assert.Equal(t, "COM_STMT_EXECUTE "+stmtByID+"\nparam 1: <masked> (LONGLONG unsigned, 8 bytes)", closest)
	assert.Equal(t, "COM_STMT_EXECUTE "+stmtByID+"\nparam 1: NULL (NULL, differs from recorded)", received)
	assert.NotContains(t, closest+received, "41")
}

// An EXECUTE whose statement is not known shows "(statement not known)".
func TestWholeRequestsNameAStatementThatIsNotKnown(t *testing.T) {
	miss := missNaming(mockOf(executeCmd(str("1"))), stmtByID, "COM_STMT_EXECUTE", redactedPlaces{})
	closest, received := miss.wholeRequests(executeCmd(str("1")), &wire.DecodeContext{})
	assert.Equal(t, "COM_STMT_EXECUTE (statement not known)\nparam 1: <masked> (VAR_STRING, 1 bytes, same as recorded)", received)
	assert.Equal(t, "COM_STMT_EXECUTE "+stmtByID+"\nparam 1: <masked> (VAR_STRING, 1 bytes, same as recorded)", closest)

	miss = missNaming(mockOf(executeCmd(str("1"))), "", "COM_STMT_EXECUTE", redactedPlaces{})
	closest, received = miss.wholeRequests(executeCmd(str("2")), &wire.DecodeContext{})
	assert.Equal(t, strings.Split(closest, "\n")[0], strings.Split(received, "\n")[0])
	assert.Contains(t, received, "differs from recorded")
}

// Two statements whose masked shapes differ only past maxRenderedStatement are
// marked with pastCutMark on the live side.
func TestWholeRequestsMarkAStatementThatDiffersPastTheCut(t *testing.T) {
	cols := strings.Repeat("col_name_padding, ", 260) // > 4096 bytes of SQL shape
	recStmt := "SELECT " + cols + "id FROM notes WHERE id = ? AND a = ?"
	liveStmt := "SELECT " + cols + "id FROM notes WHERE id = ? AND b = ?"
	miss := missNaming(mockOf(executeCmd(str("1"), str("2"))), recStmt, "COM_STMT_EXECUTE", redactedPlaces{})
	closest, received := miss.wholeRequests(executeCmd(str("1"), str("2")), execOf(liveStmt))
	recFirst, liveFirst := strings.Split(closest, "\n")[0], strings.Split(received, "\n")[0]
	assert.True(t, strings.HasSuffix(liveFirst, pastCutMark), liveFirst[len(liveFirst)-60:])
	assert.False(t, strings.HasSuffix(recFirst, pastCutMark))
	assert.Equal(t, recFirst+pastCutMark, liveFirst)

	// Identical long shapes carry no pastCutMark.
	miss = missNaming(mockOf(executeCmd(str("1"), str("2"))), recStmt, "COM_STMT_EXECUTE", redactedPlaces{})
	_, received = miss.wholeRequests(executeCmd(str("1"), str("3")), execOf(recStmt))
	assert.NotContains(t, received, pastCutMark)
}

// JSON documents (bound params, COM_QUERY literals, nested objects, arrays,
// EAV name/value arrays, double-encoded JSON, and truncated JSON) show ONLY
// keys and per-path same/differs markers, leaking ZERO values on any surface.
func TestMySQLMissReportJSONDocumentsMaskAllValues(t *testing.T) {
	const (
		recSecret  = "OldRecPwZQ"
		liveSecret = "Hunt3rLiveZQ"
	)

	t.Run("EXECUTE bound JSON variants", func(t *testing.T) {
		const stmt = "INSERT INTO prefs (id, data) VALUES (?, ?)"
		for _, tc := range []struct {
			name        string
			rec         string
			live        string
			wantLiveSub []string
			forbid      []string
		}{
			{
				name:        "top-level object with equal and differing keys",
				rec:         `{"user":"alice","password":"` + recSecret + `"}`,
				live:        `{"user":"alice","password":"` + liveSecret + `"}`,
				wantLiveSub: []string{"json{", "password: <str len=12, differs>", "user: <str len=5, same>"},
				forbid:      []string{"alice", recSecret, liveSecret},
			},
			{
				name:        "nested object with pass key",
				rec:         `{"smtp":{"user":"a","pass":"` + recSecret + `"}}`,
				live:        `{"smtp":{"user":"a","pass":"` + liveSecret + `"}}`,
				wantLiveSub: []string{"smtp.pass: <str len=12, differs>", "smtp.user: <str len=1, same>"},
				forbid:      []string{recSecret, liveSecret},
			},
			{
				name:        "array of EAV name/value objects",
				rec:         `[{"name":"smtp_password","value":"` + recSecret + `"}]`,
				live:        `[{"name":"smtp_password","value":"` + liveSecret + `"}]`,
				wantLiveSub: []string{"[0].name: <str len=13, same>", "[0].value: <str len=12, differs>"},
				forbid:      []string{"smtp_password", recSecret, liveSecret},
			},
			{
				name:        "double-encoded JSON string leaks zero inner values",
				rec:         `{"payload":"{\"password\":\"` + recSecret + `\"}"}`,
				live:        `{"payload":"{\"password\":\"` + liveSecret + `\"}"}`,
				wantLiveSub: []string{"payload: <str len=27, differs>"},
				forbid:      []string{recSecret, liveSecret, `\"password\"`},
			},
			{
				name:        "oversized JSON beyond maxJSONScanBytes fails closed",
				rec:         `{"password":"` + recSecret + `","pad":"` + strings.Repeat("a", maxJSONScanBytes+128) + `"}`,
				live:        `{"password":"` + liveSecret + `","pad":"` + strings.Repeat("b", maxJSONScanBytes+128) + `"}`,
				wantLiveSub: []string{"param 2: <masked> (VAR_STRING,", "differs from recorded"},
				forbid:      []string{recSecret, liveSecret, "aaaa", "bbbb"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				db := &fakeMockDb{session: []*models.Mock{
					nativeHandshake(),
					preparedMock("mock-prepare", "0", 1, stmt, stmtT0),
					executedMock("mock-execute", 1, stmtT0.Add(time.Millisecond), "row", "", "1", tc.rec),
				}}
				rep, logs := missOf(t, db, models.OutgoingOptions{MockNoiseStrict: true}, prepareAndExecute(stmt, "1", tc.live))
				assertNoReportLeaks(t, rep, logs, tc.forbid...)
				for _, want := range tc.wantLiveSub {
					assert.Contains(t, rep.ReceivedReq, want)
				}
				require.NotEmpty(t, rep.FieldDiffs)
				for _, d := range rep.FieldDiffs {
					assert.Equal(t, valueRedacted, d.Expected, d.Path)
					assert.Equal(t, valueRedacted, d.Actual, d.Path)
				}
			})
		}
	})

	t.Run("COM_QUERY JSON literals including double-encoded", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			recSQL      string
			liveSQL     string
			wantLiveSub []string
			forbid      []string
		}{
			{
				name:        "parseable JSON literal",
				recSQL:      `INSERT INTO prefs (id, data) VALUES (1, '{"user":"alice","password":"` + recSecret + `"}')`,
				liveSQL:     `INSERT INTO prefs (id, data) VALUES (1, '{"user":"alice","password":"` + liveSecret + `"}')`,
				wantLiveSub: []string{"INSERT INTO prefs (id, data) VALUES (<num>, <str>)", "literal 1: <num> (1 bytes, same as recorded)", "password: <str len=12, differs>", "user: <str len=5, same>"},
				forbid:      []string{"alice", recSecret, liveSecret},
			},
			{
				name:        "double-encoded JSON literal",
				recSQL:      `INSERT INTO events (id, payload) VALUES (1, '{"payload":"{\\"password\\":\\"` + recSecret + `\\"}"}')`,
				liveSQL:     `INSERT INTO events (id, payload) VALUES (1, '{"payload":"{\\"password\\":\\"` + liveSecret + `\\"}"}')`,
				wantLiveSub: []string{"INSERT INTO events (id, payload) VALUES (<num>, <str>)", "payload: <str len=27, differs>"},
				forbid:      []string{recSecret, liveSecret},
			},
			{
				name:        "unparseable multi-statement JSON literal",
				recSQL:      `INSERT INTO prefs (id, data) VALUES (1, '{"api-key":"` + recSecret + `"}'); SELECT 1`,
				liveSQL:     `INSERT INTO prefs (id, data) VALUES (1, '{"api-key":"` + liveSecret + `"}'); SELECT 1`,
				wantLiveSub: []string{"INSERT INTO prefs (id, data) VALUES (<num>, <str>); SELECT <num>", "api-key: <str len=12, differs>"},
				forbid:      []string{recSecret, liveSecret},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				db := &fakeMockDb{session: []*models.Mock{
					nativeHandshake(),
					queryRecorded("mock-json-q", tc.recSQL, nil),
				}}
				rep, logs := missOf(t, db, models.OutgoingOptions{MockNoiseStrict: true}, func(c mysqlClient) {
					c.send(0, append([]byte{mysql.COM_QUERY}, tc.liveSQL...))
				})
				assertNoReportLeaks(t, rep, logs, tc.forbid...)
				for _, want := range tc.wantLiveSub {
					assert.Contains(t, rep.ReceivedReq, want)
				}
			})
		}
	})
}

// Comprehensive end-to-end leak regression matrix covering every tricky SQL
// shape: short/compound column names, EAV tables, ANSI_QUOTES identifiers,
// MySQL executable comments (/*!50000 ... */), regular comments, PREPARE FROM,
// CALL, column-less INSERT, hex/bit/base64/escaped/long/non-UTF8 literals,
// 100 bound params, multi-statements, and unparseable SQL.
func TestMySQLMissReportPrintsZeroValuesAcrossAllSurfaces(t *testing.T) {
	const (
		live = "Hunt3rLiveZQ"
		rec  = "OldRecPwZQ"
	)

	preparedN := func(name string, stmtID uint32, query string, at time.Time, n int) *models.Mock {
		m := preparedMock(name, "0", stmtID, query, at)
		m.Spec.MySQLResponses[0].Message.(*mysql.StmtPrepareOkPacket).NumParams = uint16(n)
		return m
	}

	execCases := []struct {
		name      string
		stmt      string
		live      []string
		rec       []string
		forbidden []string
	}{
		{"user_pass", "UPDATE wp_users SET user_pass = ? WHERE ID = ?", []string{live, "1"}, []string{rec, "1"}, []string{live, rec}},
		{"pass", "SELECT id FROM users WHERE login = ? AND pass = ?", []string{"bob", live}, []string{"bob", rec}, []string{"bob", live, rec}},
		{"creds", "UPDATE integrations SET creds = ? WHERE id = ?", []string{live, "1"}, []string{rec, "1"}, []string{live, rec}},
		{"userpwd", "UPDATE users SET userpwd = ? WHERE id = ?", []string{live, "1"}, []string{rec, "1"}, []string{live, rec}},
		{"appkey", "SELECT id FROM apps WHERE appkey = ?", []string{live}, []string{rec}, []string{live, rec}},
		{"basicauth", "UPDATE proxies SET basicauth = ? WHERE id = ?", []string{live, "1"}, []string{rec, "1"}, []string{live, rec}},
		{"privkey", "UPDATE certs SET privkey = ? WHERE id = ?", []string{live, "1"}, []string{rec, "1"}, []string{live, rec}},
		{"eav_settings_update", "UPDATE settings SET value = ? WHERE name = 'smtp_password'", []string{live}, []string{rec}, []string{"smtp_password", live, rec}},
		{"eav_wp_options_insert", "INSERT INTO wp_options (option_name, option_value) VALUES ('mailserver_pass', ?)", []string{live}, []string{rec}, []string{"mailserver_pass", live, rec}},
		{"ansi_quotes_where", `SELECT id FROM users WHERE "password" = ?`, []string{live}, []string{rec}, []string{live, rec}},
		{"call_sp_login", "CALL sp_login(?, ?)", []string{"a@x.io", live}, []string{"a@x.io", rec}, []string{"a@x.io", live, rec}},
		{"non_utf8_param", "UPDATE users SET password = ? WHERE id = ?", []string{"\xff\xfe" + live, "1"}, []string{"\xff\xfe" + rec, "1"}, []string{live, rec}},
		{"non_utf8_stmt", "UPDATE users SET password = ? WHERE id = ? /* \xff\xfe */", []string{live, "1"}, []string{rec, "1"}, []string{live, rec}},
		{"long_param_over_96B", "SELECT id FROM users WHERE email = ? AND ref = ?", []string{"a@x.io", "LIVESECRET" + strings.Repeat("s", 110)}, []string{"a@x.io", "OLDSECRETX" + strings.Repeat("o", 110)}, []string{"a@x.io", "LIVESECRET", "OLDSECRETX"}},
		{"github_token_plain_col", "SELECT name FROM users WHERE id = ? AND ref = ?", []string{"41", "ghp_" + strings.Repeat("B", 36)}, []string{"41", "ghp_" + strings.Repeat("A", 36)}, []string{"ghp_BBBB", "ghp_AAAA"}},
	}

	// Add 100-parameter EXECUTE case where param 100 (past maxRenderedParams=64) differs.
	{
		cols := make([]string, 100)
		qs := make([]string, 100)
		lv := make([]string, 100)
		rv := make([]string, 100)
		for i := 0; i < 99; i++ {
			cols[i], qs[i] = fmt.Sprintf("c%d", i), "?"
			lv[i], rv[i] = fmt.Sprintf("v%d", i), fmt.Sprintf("v%d", i)
		}
		cols[99], qs[99], lv[99], rv[99] = "password", "?", live, rec
		execCases = append(execCases, struct {
			name      string
			stmt      string
			live      []string
			rec       []string
			forbidden []string
		}{
			name:      "many_params_100",
			stmt:      "INSERT INTO users (" + strings.Join(cols, ", ") + ") VALUES (" + strings.Join(qs, ", ") + ")",
			live:      lv,
			rec:       rv,
			forbidden: []string{live, rec, "v0", "v98"},
		})
	}

	for _, tc := range execCases {
		t.Run("execute/"+tc.name, func(t *testing.T) {
			n := strings.Count(tc.stmt, "?")
			db := &fakeMockDb{session: []*models.Mock{
				nativeHandshake(),
				preparedN("mock-prepare", 1, tc.stmt, stmtT0, n),
				executedMock("mock-execute", 1, stmtT0.Add(time.Millisecond), "row", "", tc.rec...),
			}}
			rep, logs := missOf(t, db, models.OutgoingOptions{MockNoiseStrict: true}, prepareAndExecute(tc.stmt, tc.live...))
			assertNoReportLeaks(t, rep, logs, tc.forbidden...)
			assert.NotEmpty(t, rep.ReceivedReq)
			assert.Contains(t, rep.ReceivedReq, differsFromRecorded)
		})
	}

	b64l, b64r := base64.StdEncoding.EncodeToString([]byte(live)), base64.StdEncoding.EncodeToString([]byte(rec))
	hl, hr := hex.EncodeToString([]byte(live)), hex.EncodeToString([]byte(rec))
	longRec := "OLDSECRET" + strings.Repeat("o", 115)
	longLive := "LIVESECRET" + strings.Repeat("s", 115)

	queryCases := []struct {
		name      string
		recSQL    string
		liveSQL   string
		forbidden []string
	}{
		{"user_pass", "UPDATE wp_users SET user_pass = '" + rec + "' WHERE ID = 1", "UPDATE wp_users SET user_pass = '" + live + "' WHERE ID = 1", []string{rec, live}},
		{"userpwd", "UPDATE users SET userpwd = '" + rec + "' WHERE id = 1", "UPDATE users SET userpwd = '" + live + "' WHERE id = 1", []string{rec, live}},
		{"eav_update", "UPDATE settings SET value = '" + rec + "' WHERE name = 'smtp_password'", "UPDATE settings SET value = '" + live + "' WHERE name = 'smtp_password'", []string{"smtp_password", rec, live}},
		{"eav_insert", "INSERT INTO wp_options (option_name, option_value) VALUES ('mailserver_pass', '" + rec + "')", "INSERT INTO wp_options (option_name, option_value) VALUES ('mailserver_pass', '" + live + "')", []string{"mailserver_pass", rec, live}},
		{"ansi_quotes_where", `SELECT id FROM users WHERE "password" = '` + rec + `'`, `SELECT id FROM users WHERE "password" = '` + live + `'`, []string{rec, live}},
		{"exec_comment_col", "UPDATE users SET /*!50000 password */ = '" + rec + "' WHERE id = 1", "UPDATE users SET /*!50000 password */ = '" + live + "' WHERE id = 1", []string{rec, live}},
		{"exec_comment_whole", "UPDATE users SET name = 'n' /*!50000 , password = '" + rec + "' */ WHERE id = 1", "UPDATE users SET name = 'n' /*!50000 , password = '" + live + "' */ WHERE id = 1", []string{rec, live}},
		{"exec_comment_kw", "UPDATE users SET name = 'n' WHERE id = 1 /*!50000 AND password = '" + rec + "' */", "UPDATE users SET name = 'n' WHERE id = 1 /*!50000 AND password = '" + live + "' */", []string{rec, live}},
		{"exec_comment_nested_close_token", "SELECT /*!50000 '*/' , '" + rec + "' */ FROM t", "SELECT /*!50000 '*/' , '" + live + "' */ FROM t", []string{rec, live}},
		{"mariadb_exec_comment_nested_close", "UPDATE users SET name = 'n' /*M!100100 , note = 'a*/', password = '" + rec + "' */ WHERE id = 1", "UPDATE users SET name = 'n' /*M!100100 , note = 'a*/', password = '" + live + "' */ WHERE id = 1", []string{rec, live}},
		{"mariadb_exec_comment_plain", "UPDATE users SET name = 'n' /*M!100100 , password = '" + rec + "' */ WHERE id = 1", "UPDATE users SET name = 'n' /*M!100100 , password = '" + live + "' */ WHERE id = 1", []string{rec, live}},
		{"tidb_exec_comment_nested_close", "UPDATE users SET name = 'n' /*T![x] , note = 'a*/', password = '" + rec + "' */ WHERE id = 1", "UPDATE users SET name = 'n' /*T![x] , note = 'a*/', password = '" + live + "' */ WHERE id = 1", []string{rec, live}},
		{"dashdash_double_unary_minus_newline", "UPDATE users SET n = 5--'a\n', password = '" + rec + "' WHERE id = 1", "UPDATE users SET n = 5--'a\n', password = '" + live + "' WHERE id = 1", []string{rec, live}},
		{"dashdash_double_unary_minus_inline", "UPDATE users SET n = n--'x', password = '" + rec + "'\nWHERE id = 1", "UPDATE users SET n = n--'x', password = '" + live + "'\nWHERE id = 1", []string{rec, live}},
		{"dashdash_formfeed_comment", "SELECT id FROM t WHERE id = 1 --\f" + rec + "\nAND k = '" + rec + "'", "SELECT id FROM t WHERE id = 2 --\f" + live + "\nAND k = '" + live + "'", []string{rec, live}},
		{"dashdash_vtab_comment", "SELECT id FROM t WHERE id = 1 --\v" + rec + "\nAND k = '" + rec + "'", "SELECT id FROM t WHERE id = 2 --\v" + live + "\nAND k = '" + live + "'", []string{rec, live}},
		{"no_backslash_escapes_json_key_injection", `SELECT '{"a":"x\' ","` + rec + `":"y"}' AND b = 'z'`, `SELECT '{"a":"x\' ","` + live + `":"y"}' AND b = 'z'`, []string{rec, live}},
		{"plain_comment_secret", "SELECT /* password=" + rec + " */ id FROM t WHERE id = 1", "SELECT /* password=" + live + " */ id FROM t WHERE id = 2", []string{rec, live}},
		{"line_comment_secret", "SELECT id FROM t WHERE id = 1 -- " + rec, "SELECT id FROM t WHERE id = 2 # " + live, []string{rec, live}},
		{"prepare_from_sq", "PREPARE s FROM 'UPDATE wp_users SET user_pass = ''" + rec + "'' WHERE ID = 1'", "PREPARE s FROM 'UPDATE wp_users SET user_pass = ''" + live + "'' WHERE ID = 1'", []string{rec, live}},
		{"prepare_from_dq", `PREPARE s FROM "UPDATE users SET password = '` + rec + `' WHERE id = 1"`, `PREPARE s FROM "UPDATE users SET password = '` + live + `' WHERE id = 1"`, []string{rec, live}},
		{"prepare_from_concat", "PREPARE s FROM CONCAT('UPDATE users SET pass', 'word = ''" + rec + "'' WHERE id = 1')", "PREPARE s FROM CONCAT('UPDATE users SET pass', 'word = ''" + live + "'' WHERE id = 1')", []string{rec, live}},
		{"call_sp_login", "CALL sp_login('a@x.io', '" + rec + "')", "CALL sp_login('a@x.io', '" + live + "')", []string{"a@x.io", rec, live}},
		{"columnless_insert", "INSERT INTO users VALUES (1, '" + rec + "')", "INSERT INTO users VALUES (1, '" + live + "')", []string{rec, live}},
		{"long_literal_over_96B", "UPDATE users SET password = '" + longRec + "' WHERE id = 1", "UPDATE users SET password = '" + longLive + "' WHERE id = 1", []string{"OLDSECRET", "LIVESECRET"}},
		{"long_8k_secret", "UPDATE users SET password = '" + rec + strings.Repeat("R", 8192) + "' WHERE id = 1", "UPDATE users SET password = '" + live + strings.Repeat("L", 8192) + "' WHERE id = 1", []string{rec, live, "RRRR", "LLLL"}},
		{"escaped_quote", `UPDATE users SET password = 'OldRec\'PwZQ' WHERE id = 1`, `UPDATE users SET password = 'Hunt3r\'LiveZQ' WHERE id = 1`, []string{"OldRec", "PwZQ", "Hunt3r", "LiveZQ"}},
		{"adjacent_strings", "UPDATE users SET password = 'OldRec' 'PwZQ' WHERE id = 1", "UPDATE users SET password = 'Hunt3r' 'LiveZQ' WHERE id = 1", []string{"OldRec", "PwZQ", "Hunt3r", "LiveZQ"}},
		{"hex_0x", "UPDATE users SET password = 0x" + hr + " WHERE id = 1", "UPDATE users SET password = 0x" + hl + " WHERE id = 1", []string{hr, hl}},
		{"hex_X_quote", "UPDATE users SET password = X'" + hr + "' WHERE id = 1", "UPDATE users SET password = X'" + hl + "' WHERE id = 1", []string{hr, hl}},
		{"bit_0b_and_b_quote", "UPDATE t SET flags = 0b10110111, b2 = b'11001100' WHERE id = 1", "UPDATE t SET flags = 0b10110110, b2 = b'11001101' WHERE id = 1", []string{"10110111", "10110110", "11001100", "11001101"}},
		{"from_base64", "UPDATE users SET password = FROM_BASE64('" + b64r + "') WHERE id = 1", "UPDATE users SET password = FROM_BASE64('" + b64l + "') WHERE id = 1", []string{b64r, b64l}},
		{"non_utf8_literal", "UPDATE users SET password = '\xff\xfe" + rec + "' WHERE id = 1", "UPDATE users SET password = '\xff\xfe" + live + "' WHERE id = 1", []string{rec, live}},
		{"multi_stmt_unparseable", "UPDATE users SET name = 'a' WHERE id = 1; UPDATE users SET password = '" + rec + "' WHERE id = 1", "UPDATE users SET name = 'a' WHERE id = 1; UPDATE users SET password = '" + live + "' WHERE id = 1", []string{rec, live}},
		{"unclosed_string_unparseable", "UPDATE users SET x = 'first' AND y = '" + rec, "UPDATE users SET x = 'first' AND y = '" + live, []string{"first", rec, live}},
		{"unclosed_backtick_unparseable", "SELECT * FROM `users WHERE k = '" + rec + "'", "SELECT * FROM `users WHERE k = '" + live + "'", []string{rec, live}},
	}

	for _, tc := range queryCases {
		t.Run("query/"+tc.name, func(t *testing.T) {
			db := &fakeMockDb{session: []*models.Mock{
				nativeHandshake(),
				queryRecorded("mock-q", tc.recSQL, nil),
			}}
			rep, logs := missOf(t, db, models.OutgoingOptions{MockNoiseStrict: true}, func(c mysqlClient) {
				c.send(0, append([]byte{mysql.COM_QUERY}, tc.liveSQL...))
			})
			assertNoReportLeaks(t, rep, logs, tc.forbidden...)
			assert.NotEmpty(t, rep.ReceivedReq)
		})
	}
}

// FieldDiffs allowlist masks every value path (including $bin/$ts envelopes,
// literals, comments, data chunks, and unknown paths) while preserving
// parameter type/unsigned metadata and masked SQL templates.
func TestMaskMySQLFieldDiffsAllowlist(t *testing.T) {
	secretKey := "ghp_" + strings.Repeat("B", 36)
	diffs := maskMySQLFieldDiffs([]models.MockFieldDiff{
		{Path: "body.parameters.1.value.$bin", Kind: models.DiffKindValueChanged, Expected: "b2xk", Actual: "bmV3"},
		{Path: "body.parameters.1.value.$ts", Kind: models.DiffKindValueChanged, Expected: "2026-01-01T00:00:00Z", Actual: "2026-01-02T00:00:00Z"},
		{Path: "body.parameters.1.type", Kind: models.DiffKindValueChanged, Expected: "253", Actual: "3"},
		{Path: "body.parameters.1.unsigned", Kind: models.DiffKindValueChanged, Expected: "false", Actual: "true"},
		{Path: "body.parameters.0.value", Kind: models.DiffKindTypeChanged, Expected: "number: 41", Actual: "string: 41"},
		{Path: "body.query.literals.0", Kind: models.DiffKindValueChanged, Expected: "secret1", Actual: "secret2"},
		{Path: "body.query.comments", Kind: models.DiffKindValueChanged, Expected: "/* secret1 */", Actual: "/* secret2 */"},
		{Path: "body.query", Kind: models.DiffKindValueChanged, Expected: "UPDATE t SET p = 'secret1'", Actual: "UPDATE t SET p = 'secret2'"},
		{Path: "body.query.template", Kind: models.DiffKindValueChanged, Expected: "SELECT a INTO OUTFILE '/tmp/s1'", Actual: "SELECT a INTO OUTFILE '/tmp/s2'"},
		{Path: "body.data.password", Kind: models.DiffKindValueChanged, Expected: "s1", Actual: "s2"},
		{Path: "body.unknown.future", Kind: models.DiffKindValueChanged, Expected: "raw1", Actual: "raw2"},
		{Path: "body.data." + secretKey, Kind: models.DiffKindValueChanged, Expected: "s1", Actual: "s2"},
		{Path: "body.parameters.1.value." + secretKey, Kind: models.DiffKindValueChanged, Expected: "s1", Actual: "s2"},
		{Path: "body.attributes." + secretKey + ".value", Kind: models.DiffKindValueChanged, Expected: "s1", Actual: "s2"},
	})
	assert.Equal(t, valueRedacted, diffs[0].Expected)
	assert.Equal(t, valueRedacted, diffs[0].Actual)
	assert.Equal(t, valueRedacted, diffs[1].Expected)
	assert.Equal(t, valueRedacted, diffs[1].Actual)
	assert.Equal(t, "253", diffs[2].Expected)
	assert.Equal(t, "3", diffs[2].Actual)
	assert.Equal(t, "false", diffs[3].Expected)
	assert.Equal(t, "true", diffs[3].Actual)
	assert.Equal(t, "number: "+valueRedacted, diffs[4].Expected)
	assert.Equal(t, "string: "+valueRedacted, diffs[4].Actual)
	assert.Equal(t, valueRedacted, diffs[5].Expected)
	assert.Equal(t, valueRedacted, diffs[5].Actual)
	assert.Equal(t, valueRedacted, diffs[6].Expected)
	assert.Equal(t, valueRedacted, diffs[6].Actual)
	assert.Equal(t, "UPDATE t SET p = <str>", diffs[7].Expected)
	assert.Equal(t, "UPDATE t SET p = <str>", diffs[7].Actual)
	assert.Equal(t, "SELECT a INTO OUTFILE <str>", diffs[8].Expected)
	assert.Equal(t, "SELECT a INTO OUTFILE <str>", diffs[8].Actual)
	assert.Equal(t, "body.data.password", diffs[9].Path)
	assert.Equal(t, valueRedacted, diffs[9].Expected)
	assert.Equal(t, valueRedacted, diffs[9].Actual)
	assert.Equal(t, valueRedacted, diffs[10].Expected)
	assert.Equal(t, valueRedacted, diffs[10].Actual)
	assert.Equal(t, "body.data."+valueRedacted, diffs[11].Path)
	assert.NotContains(t, diffs[11].Path, secretKey)
	assert.Equal(t, "body.parameters.1.value."+valueRedacted, diffs[12].Path)
	assert.Equal(t, "body.attributes."+valueRedacted+".value", diffs[13].Path)
}

// COM_STMT_SEND_LONG_DATA misses show chunk type, byte length, JSON keys (when
// JSON), and same/differs status without printing any chunk bytes.
func TestWholeRequestsSendLongData(t *testing.T) {
	rec := sldMockOf("sld-rec", []byte(`{"user":"a","password":"OldRecPwZQ"}`))
	miss := missNaming(rec, "", "COM_STMT_SEND_LONG_DATA", redactedPlaces{})
	closest, received := miss.wholeRequests(sldReq([]byte(`{"user":"a","password":"Hunt3rLiveZQ"}`)), nil)
	assert.Contains(t, closest, "COM_STMT_SEND_LONG_DATA")
	assert.Contains(t, closest, "param 2: json{password: <str len=10>, user: <str len=1>} (LONG_DATA, 36 bytes)")
	assert.Contains(t, received, "param 2: json{password: <str len=12, differs>, user: <str len=1, same>} (LONG_DATA, 38 bytes, differs from recorded)")
	assert.NotContains(t, closest+received, "OldRecPwZQ")
	assert.NotContains(t, closest+received, "Hunt3rLiveZQ")
}

// Multi-line SQL statements are flattened to single lines in Diff and
// ActualSummary (with literals masked) so statement continuations never mimic
// extra note lines.
func TestMySQLMissReportFlattensMultilineSQLInDiff(t *testing.T) {
	db := &fakeMockDb{session: []*models.Mock{
		nativeHandshake(),
		queryRecorded("mock-users", "SELECT name\nFROM users\nWHERE id = 1", nil),
	}}
	rep, _ := missOf(t, db, models.OutgoingOptions{}, func(c mysqlClient) {
		c.send(0, append([]byte{mysql.COM_QUERY}, "SELECT name, email\nFROM users\nWHERE id = 1"...))
	})
	assert.Equal(t, "actual: SELECT name, email FROM users WHERE id = <num>\nclosest: SELECT name FROM users WHERE id = <num>", rep.Diff)
	assert.NotContains(t, rep.ActualSummary, "\n")
}

// When a JSON document has fewer than maxJSONPaths keys so extraPaths is 0,
// but the rendered summary hits maxRenderedJSONSummary before the differing
// key, the "+N more" suffix still marks "(differs)".
func TestRenderMaskedJSONMarksRemainingShownEntriesDiff(t *testing.T) {
	var recParts, liveParts []string
	for i := 0; i < 25; i++ {
		val := "same"
		if i == 24 {
			recParts = append(recParts, fmt.Sprintf(`"field_with_long_name_%02d":"rec_secret"`, i))
			liveParts = append(liveParts, fmt.Sprintf(`"field_with_long_name_%02d":"live_secret"`, i))
			continue
		}
		kv := fmt.Sprintf(`"field_with_long_name_%02d":"%s"`, i, val)
		recParts = append(recParts, kv)
		liveParts = append(liveParts, kv)
	}
	recJSON := parseMaskedJSON("{" + strings.Join(recParts, ",") + "}")
	liveJSON := parseMaskedJSON("{" + strings.Join(liveParts, ",") + "}")
	require.NotNil(t, recJSON)
	require.NotNil(t, liveJSON)
	require.Zero(t, liveJSON.extraPaths)
	out := renderMaskedJSON(liveJSON, recJSON, true, false)
	assert.Contains(t, out, "more (differs)")
	assert.NotContains(t, out, "rec_secret")
	assert.NotContains(t, out, "live_secret")
}

// Dialect executable comments (MariaDB /*M!...*/, TiDB /*T!...*/) are kept in
// statement identity and are never silently discarded by AST/shape matching:
// differing bodies are rejected in both strict and non-strict modes, while an
// identical executable comment body still matches.
func TestDialectExecutableCommentsArePreservedAndNotCrossServed(t *testing.T) {
	assert.Equal(t, "UPDATE users SET n = 5--'a'", stripInertSQLComments("UPDATE users SET n = 5--'a'"))
	assert.Equal(t, "SELECT 1 FROM dual", stripInertSQLComments("SELECT 1 --\fhidden\nFROM dual"))
	assert.Equal(t, "SELECT 1 FROM dual", stripInertSQLComments("SELECT 1 --\vhidden\nFROM dual"))
	assert.Contains(t, stripInertSQLComments("UPDATE users SET name = 'n' /*M!100100 , password = 'x' */ WHERE id = 1"), "/*M!100100")
	assert.Contains(t, stripInertSQLComments("UPDATE users SET name = 'n' /*T![x] , password = 'x' */ WHERE id = 1"), "/*T![x]")

	for _, tc := range []struct {
		name    string
		recSQL  string
		liveSQL string
	}{
		{
			name:    "mariadb executable comment body differs",
			recSQL:  "UPDATE users SET name = 'n' /*M!100100 , password = 'OldRecPwZQ' */ WHERE id = 1",
			liveSQL: "UPDATE users SET name = 'n' /*M!100100 , password = 'Hunt3rLiveZQ' */ WHERE id = 1",
		},
		{
			name:    "tidb executable comment body differs",
			recSQL:  "UPDATE users SET name = 'n' /*T![x] , password = 'OldRecPwZQ' */ WHERE id = 1",
			liveSQL: "UPDATE users SET name = 'n' /*T![x] , password = 'Hunt3rLiveZQ' */ WHERE id = 1",
		},
	} {
		for _, strict := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/strict=%v", tc.name, strict), func(t *testing.T) {
				db := &fakeMockDb{session: []*models.Mock{
					nativeHandshake(),
					queryRecorded("mock-dialect", tc.recSQL, nil),
				}}
				rep, logs := missOf(t, db, models.OutgoingOptions{MockNoiseStrict: strict}, func(c mysqlClient) {
					c.send(0, append([]byte{mysql.COM_QUERY}, tc.liveSQL...))
				})
				assertNoReportLeaks(t, rep, logs, "OldRecPwZQ", "Hunt3rLiveZQ")
				assert.Contains(t, rep.ReceivedReq, "/*?*/...")
			})
		}
	}

	// Identical MariaDB executable comment body still matches via exact identity.
	const sameSQL = "UPDATE users SET name = 'n' /*M!100100 , password = 'same' */ WHERE id = 1"
	ok, score, _ := matchQueryLive(zap.NewNop(), queryBundle(sameSQL), queryBundle(sameSQL), &liveQuery{}, queryPacketText)
	assert.True(t, ok)
	assert.Equal(t, scoreQueryExact, score)
}

// Inline literals in maskSQLShape use value-free kind tokens (<str>, <num>,
// <hex>, <bit>) distinct from prepared-statement ? placeholders so an EXECUTE
// mixing both never makes inline literals look like extra bound parameters.
func TestMaskSQLShapeDistinguishesInlineLiteralsFromPlaceholders(t *testing.T) {
	const stmt = "UPDATE settings SET value = ?, flags = 0x1f, bits = b'101', retries = 3 WHERE name = 'smtp_password' AND tenant_id = ?"
	got := maskSQLForReport(stmt, maxRenderedStatement)
	assert.Equal(t, "UPDATE settings SET value = ?, flags = <hex>, bits = <bit>, retries = <num> WHERE name = <str> AND tenant_id = ?", got)
	assert.Equal(t, 2, strings.Count(got, "?"))
}

// Recording-redacted inline literals and SEND_LONG_DATA chunks label those
// places "redacted in the recording" on both sides without a misleading
// differs-from-recorded marker, while non-redacted siblings keep their diff.
func TestWholeRequestsMarkRecordingRedactedLiteralsAndLongData(t *testing.T) {
	t.Run("COM_QUERY redacted literal beside drifted literal", func(t *testing.T) {
		db := &fakeMockDb{session: []*models.Mock{
			nativeHandshake(),
			queryRecorded("mock-users", "SELECT name FROM users WHERE api_key = '"+redactedPlaceholder+"' AND org = 'acme'", redactedNoise),
		}}
		rep, logs := missOf(t, db, models.OutgoingOptions{MockNoiseStrict: true}, func(c mysqlClient) {
			c.send(0, append([]byte{mysql.COM_QUERY}, "SELECT name FROM users WHERE api_key = '"+liveSecret+"' AND org = 'globex'"...))
		})
		assertNoReportLeaks(t, rep, logs, liveSecret, redactedPlaceholder, "acme", "globex")
		assert.Contains(t, rep.ClosestMockReq, "literal 1: <str> (redacted in the recording)")
		assert.Contains(t, rep.ReceivedReq, "literal 1: <str> (redacted in the recording)")
		assert.Contains(t, rep.ClosestMockReq, "literal 2: <str> (4 bytes)")
		assert.Contains(t, rep.ReceivedReq, "literal 2: <str> (6 bytes, differs from recorded)")
	})

	t.Run("COM_STMT_SEND_LONG_DATA redacted chunk", func(t *testing.T) {
		rec := sldMockOf("sld-rec", []byte(redactedPlaceholder))
		rec.Noise = redactedNoise
		miss := missNaming(rec, "", "COM_STMT_SEND_LONG_DATA", placesOf(rec))
		closest, received := miss.wholeRequests(sldReq([]byte(liveSecret)), nil)
		assert.Empty(t, closest, "identical redacted sides omit ClosestMockReq")
		assert.Contains(t, received, "param 2: <masked> (LONG_DATA, redacted in the recording)")
		assert.NotContains(t, received, differsFromRecorded)
		assert.NotContains(t, received, liveSecret)
	})
}

// COM_STMT_SEND_LONG_DATA parameter numbering is consistently 1-based across
// whole-request view, liveCommand (ActualSummary/Diff), and liveCommandShape.
func TestSendLongDataUsesConsistentOneBasedParamNumbering(t *testing.T) {
	req := sldReq([]byte("chunk-bytes"))
	miss := missNaming(sldMockOf("sld-rec", []byte("other-bytes")), "", "COM_STMT_SEND_LONG_DATA", redactedPlaces{})
	closest, received := miss.wholeRequests(req, nil)
	assert.Contains(t, closest, "param 2:")
	assert.Contains(t, received, "param 2:")
	assert.Equal(t, "(param 2, 11 streamed bytes)", miss.liveCommand(req.Message, nil))
	assert.Equal(t, "(param 2, 11 streamed bytes)", liveCommandShape(req.Message, nil))
}
