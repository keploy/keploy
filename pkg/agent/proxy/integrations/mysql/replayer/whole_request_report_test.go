package replayer

import (
	"encoding/binary"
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
)

// A MySQL miss report carries the whole live command (ReceivedReq) and the
// whole recorded command of the mock it names (ClosestMockReq), each as
// "<type> <statement>" and then one "param N: value (TYPE)" line per bound
// value, so the report's side-by-side view marks the clause or the value
// that drifted. A value the recording redacted reads (redacted) on both
// sides.
func TestMySQLMissReportCarriesBothWholeCommands(t *testing.T) {
	const (
		byID         = "SELECT id, name FROM products WHERE id = ?"
		byIDDrifted  = "SELECT id, name FROM products WHERE id = ? AND stock >= 0 LIMIT 1"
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
	}{{
		name: "an execute of a prepared statement whose WHERE drifted",
		db: func() *fakeMockDb {
			return &fakeMockDb{session: []*models.Mock{nativeHandshake(),
				preparedMock("mock-prepare-by-id", "0", 1, byID, stmtT0),
				executedMock("mock-execute-by-id", 1, stmtT0.Add(time.Millisecond), "row", "", "41")}}
		},
		send:         prepareAndExecute(byIDDrifted, "41"),
		wantClosest:  "COM_STMT_EXECUTE " + byID + "\nparam 1: 41 (VAR_STRING)",
		wantReceived: "COM_STMT_EXECUTE " + byIDDrifted + "\nparam 1: 41 (VAR_STRING)",
	}, {
		name: "a text query that drifted",
		db: func() *fakeMockDb {
			return &fakeMockDb{session: []*models.Mock{nativeHandshake(), queryRecorded("mock-users", recordedRead, nil)}}
		},
		send: func(c mysqlClient) {
			c.send(0, append([]byte{mysql.COM_QUERY}, driftedRead...))
		},
		wantClosest:  "COM_QUERY " + recordedRead,
		wantReceived: "COM_QUERY " + driftedRead,
	}, {
		name: "a text query written on several lines that drifted",
		db: func() *fakeMockDb {
			return &fakeMockDb{session: []*models.Mock{nativeHandshake(), queryRecorded("mock-users", "SELECT name\nFROM users\nWHERE id = 1", nil)}}
		},
		send: func(c mysqlClient) {
			c.send(0, append([]byte{mysql.COM_QUERY}, "SELECT name, email\nFROM users\nWHERE id = 1"...))
		},
		wantClosest:  "COM_QUERY SELECT name FROM users WHERE id = 1",
		wantReceived: "COM_QUERY SELECT name, email FROM users WHERE id = 1",
	}, {
		name: "an execute whose bound value drifted, under the strict gate",
		db: func() *fakeMockDb {
			return &fakeMockDb{session: []*models.Mock{nativeHandshake(),
				preparedMock("mock-prepare-users", "0", 1, usersByOrg, stmtT0),
				executedMock("mock-execute-users", 1, stmtT0.Add(time.Millisecond), "user row", "", "41", "acme")}}
		},
		strict:       true,
		send:         prepareAndExecute(usersByOrg, "41", "globex"),
		wantClosest:  "COM_STMT_EXECUTE " + usersByOrg + "\nparam 1: 41 (VAR_STRING)\nparam 2: acme (VAR_STRING)",
		wantReceived: "COM_STMT_EXECUTE " + usersByOrg + "\nparam 1: 41 (VAR_STRING)\nparam 2: globex (VAR_STRING)",
	}, {
		name: "an execute whose bound value the recording redacted",
		db: func() *fakeMockDb {
			exec := executedMock("mock-execute-users", 1, stmtT0.Add(time.Millisecond), "user row", "", "41", redactedPlaceholder)
			exec.Noise = redactedNoise
			return &fakeMockDb{session: []*models.Mock{nativeHandshake(), preparedMock("mock-prepare-users", "0", 1, usersByKey, stmtT0), exec}}
		},
		strict:       true,
		send:         prepareAndExecute(usersByKey, "42", liveSecret),
		wantClosest:  "COM_STMT_EXECUTE " + usersByKey + "\nparam 1: 41 (VAR_STRING)\nparam 2: " + valueRedacted + " (VAR_STRING)",
		wantReceived: "COM_STMT_EXECUTE " + usersByKey + "\nparam 1: 42 (VAR_STRING)\nparam 2: " + valueRedacted + " (VAR_STRING)",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			rep, _ := missOf(t, tc.db(), models.OutgoingOptions{MockNoiseStrict: tc.strict}, tc.send)
			assert.Equal(t, tc.wantClosest, rep.ClosestMockReq, "the recorded command of %s", rep.ClosestMock)
			assert.Equal(t, tc.wantReceived, rep.ReceivedReq, "the live command")
			assert.NotContains(t, rep.ClosestMockReq+rep.ReceivedReq, liveSecret)
			assert.NotContains(t, rep.ClosestMockReq+rep.ReceivedReq, redactedPlaceholder)
		})
	}
}

// prepareAndExecute prepares sql and executes it binding vals. A PREPARE the
// replay answers with a statement of its own is followed by its parameters'
// definitions, and the replay reads the EXECUTE only once they are read; a
// recorded one may carry none. So the EXECUTE is sent alongside, while the
// client reads whatever the replay writes until it closes the connection on
// the EXECUTE's miss: no packet count is guessed and no pause is timed.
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

// The commands the tests below render: a COM_QUERY of sql with query
// attributes attrs, a COM_STMT_EXECUTE of statement 7 with values params,
// and a mock recording reqs.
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

// missNaming is a miss that names mock and the statement stmt the scan
// resolved for it, for a live command of type liveType, as matchCommand
// builds it.
func missNaming(mock *models.Mock, stmt, liveType string, places redactedPlaces) *mockMiss {
	c, ok := recordedShown(mock, stmt, liveType)
	return &mockMiss{closest: c, closestOK: ok, places: places}
}

const stmtByID = "SELECT id FROM t WHERE id = ?"

// execOf is the decode context of a connection that prepared stmt as
// statement 7.
func execOf(stmt string) *wire.DecodeContext {
	return &wire.DecodeContext{StmtIDToQuery: map[uint32]string{7: stmt}}
}

// The CLI reads a whole request as a request line and then "key: value"
// fields: no line of a value or of a statement may break that.
func TestWholeRequestsKeepOneLinePerField(t *testing.T) {
	miss := missNaming(mockOf(executeCmd(str("a\r\nb"))), stmtByID, "COM_STMT_EXECUTE", redactedPlaces{})
	closest, received := miss.wholeRequests(executeCmd(str("a\nc")), execOf(stmtByID))
	assert.Equal(t, "COM_STMT_EXECUTE "+stmtByID+`
param 1: a\r\nb (VAR_STRING)`, closest)
	assert.Equal(t, "COM_STMT_EXECUTE "+stmtByID+`
param 1: a\nc (VAR_STRING)`, received)
	for _, side := range []string{closest, received} {
		for _, line := range strings.Split(side, "\n")[1:] {
			assert.Contains(t, line, ": ", "a field line the CLI would drop")
		}
	}
}

// The statement is cut like an HTTP body, so a bulk INSERT cannot flood the
// report; a query attribute's name is cut too.
func TestWholeRequestsBoundTheStatement(t *testing.T) {
	bulk := "INSERT INTO t VALUES " + strings.Repeat("(1, 'row'), ", 2000) + "(1, 'row')"
	miss := missNaming(mockOf(queryCmd("INSERT INTO t VALUES (1, 'row')")), "", "COM_QUERY", redactedPlaces{})
	closest, received := miss.wholeRequests(queryCmd(bulk, mysql.Parameter{Name: strings.Repeat("n", 500), Value: "v"}), nil)
	require.NotEmpty(t, closest)
	lines := strings.Split(received, "\n")
	assert.LessOrEqual(t, len(lines[0]), len("COM_QUERY ")+maxRenderedStatement)
	assert.LessOrEqual(t, len(lines[1]), len("attribute : [masked] (DECIMAL)")+maxRenderedName)
}

// A value is read only as far as the view shows it, and the size it names is
// the value's own, not that of the text that writes its line breaks.
func TestWholeRequestsReadALargeValueOnlyAsFarAsTheyShowIt(t *testing.T) {
	huge := strings.Repeat("x", 16<<20)
	miss := missNaming(mockOf(executeCmd(str(huge+"1"))), stmtByID, "COM_STMT_EXECUTE", redactedPlaces{})
	start := time.Now()
	_, received := miss.wholeRequests(executeCmd(str(huge+"2")), execOf(stmtByID))
	assert.Less(t, time.Since(start), 5*time.Second, "a 16 MiB value was read whole")
	assert.Contains(t, received, fmt.Sprintf("(VAR_STRING, %d bytes)", len(huge)+1))
	assert.Less(t, len(received), 2*maxRenderedValue+len(stmtByID)+64)

	broken := strings.Repeat("line\n", 60) // 300 bytes, 60 of them line breaks
	miss = missNaming(mockOf(executeCmd(str("other"))), stmtByID, "COM_STMT_EXECUTE", redactedPlaces{})
	_, received = miss.wholeRequests(executeCmd(str(broken)), execOf(stmtByID))
	assert.Contains(t, received, "(VAR_STRING, 300 bytes)")
}

// Two commands that render alike carry no recorded side: what made the call
// miss is not in the view (a query attribute's value, which is never shown;
// a value past what is shown of it; the window the call fell in), and the
// report's Diff and FieldDiffs name it.
func TestWholeRequestsLeaveOutARecordingThatRendersAlike(t *testing.T) {
	for name, tc := range map[string]struct {
		recorded, live mysql.Request
		ctx            *wire.DecodeContext
	}{
		"the same command": {executeCmd(str("41")), executeCmd(str("41")), execOf(stmtByID)},
		"a query attribute's value": {
			queryCmd("SELECT 1", mysql.Parameter{Name: "traceparent", Type: uint16(mysql.FieldTypeVarString), Value: "00-a-01"}),
			queryCmd("SELECT 1", mysql.Parameter{Name: "traceparent", Type: uint16(mysql.FieldTypeVarString), Value: "00-b-01"}),
			nil,
		},
		"a value past what is shown of it": {
			executeCmd(str(strings.Repeat("x", 2*maxRenderedValue) + "1")),
			executeCmd(str(strings.Repeat("x", 2*maxRenderedValue) + "2")),
			execOf(stmtByID),
		},
	} {
		t.Run(name, func(t *testing.T) {
			liveType, stmt := tc.live.Header.Type, ""
			if tc.ctx != nil {
				stmt = stmtByID
			}
			miss := missNaming(mockOf(tc.recorded), stmt, liveType, redactedPlaces{})
			closest, received := miss.wholeRequests(tc.live, tc.ctx)
			assert.Empty(t, closest)
			assert.NotEmpty(t, received)
			assert.NotContains(t, received, "00-b-01", "a query attribute's value is never shown")
		})
	}
}

// A miss of a restaged test set widens its places to every place after the
// scan (matchCommand): both sides are rendered with them, so the recorded
// side never shows what the live side hides.
func TestWholeRequestsRedactBothSidesOfARestagedMiss(t *testing.T) {
	miss := missNaming(mockOf(queryCmd("SELECT ssn FROM people WHERE id = 1")), "", "COM_QUERY", everyPlace)
	closest, received := miss.wholeRequests(queryCmd("SELECT ssn FROM people WHERE id = 2"), nil)
	assert.Equal(t, "COM_QUERY "+valueRedacted, received)
	assert.Empty(t, closest, "both sides read (redacted)")
}

// When the live statement is of another template than a recording that
// redacted a literal, every literal is redacted on both sides, so a literal
// that did not change does not read as changed.
func TestWholeRequestsRedactEveryLiteralOfBothSidesOfADriftedTemplate(t *testing.T) {
	rec := queryRecorded("mock-users", "SELECT name FROM users WHERE id = 1 AND api_key = '"+redactedPlaceholder+"'", redactedNoise)
	miss := missNaming(rec, "", "COM_QUERY", placesOf(rec))
	closest, received := miss.wholeRequests(queryCmd("SELECT name FROM users WHERE id = 1 AND api_key = '"+liveSecret+"' LIMIT 5"), nil)
	assert.Contains(t, closest, "id = '"+valueRedacted+"'")
	assert.Contains(t, received, "id = '"+valueRedacted+"'")
	assert.NotContains(t, closest+received, liveSecret)
	assert.NotContains(t, closest+received, redactedPlaceholder)
}

// A value or a literal that looks like a credential reads (redacted), though
// the recording did not redact it.
func TestWholeRequestsRedactACredentialShapedValue(t *testing.T) {
	recToken := "ghp_" + strings.Repeat("A", 36)
	liveToken := "ghp_" + strings.Repeat("B", 36)
	miss := missNaming(mockOf(executeCmd(str(recToken), str("1"))), stmtByID+" AND n = ?", "COM_STMT_EXECUTE", redactedPlaces{})
	closest, received := miss.wholeRequests(executeCmd(str(liveToken), str("2")), execOf(stmtByID+" AND n = ?"))
	assert.Contains(t, closest, "param 1: "+valueRedacted+" (VAR_STRING)")
	assert.Contains(t, received, "param 1: "+valueRedacted+" (VAR_STRING)")
	assert.NotContains(t, closest+received, "ghp_")

	key := "sk_live_" + strings.Repeat("x", 24)
	miss = missNaming(mockOf(queryCmd("SELECT 1")), "", "COM_QUERY", redactedPlaces{})
	_, received = miss.wholeRequests(queryCmd("SELECT * FROM t WHERE k = '"+key+"'"), nil)
	assert.NotContains(t, received, key)
}

// A value bound to a column whose name marks a credential reads (redacted)
// on both sides, as the HTTP view redacts a value by its key's name: by a
// comparison or SET, an INSERT's column list, an IN list, a call compared
// with the column, and a literal written there.
func TestWholeRequestsRedactValuesBoundToCredentialColumns(t *testing.T) {
	for _, tc := range []struct {
		stmt     string
		recorded []string
		live     []string
		want     string // the live side
	}{{
		stmt: "UPDATE users SET password_hash = ? WHERE id = ?", recorded: []string{"h1", "7"}, live: []string{"h2", "8"},
		want: "param 1: (redacted) (VAR_STRING)\nparam 2: 8 (VAR_STRING)",
	}, {
		stmt: "SELECT * FROM t WHERE `api_key` = ? AND id = ?", recorded: []string{"k1", "7"}, live: []string{"k2", "8"},
		want: "param 1: (redacted) (VAR_STRING)\nparam 2: 8 (VAR_STRING)",
	}, {
		stmt: "INSERT INTO users (email, password) VALUES (?, ?)", recorded: []string{"a@x.io", "p1"}, live: []string{"b@x.io", "p2"},
		want: "param 1: b@x.io (VAR_STRING)\nparam 2: (redacted) (VAR_STRING)",
	}, {
		stmt: "INSERT INTO users (email, secret) VALUES (?, SHA2(?, 256))", recorded: []string{"a@x.io", "s1"}, live: []string{"b@x.io", "s2"},
		want: "param 1: b@x.io (VAR_STRING)\nparam 2: (redacted) (VAR_STRING)",
	}, {
		stmt: "SELECT * FROM sessions WHERE token IN (?, ?) AND user_id = ?", recorded: []string{"t1", "t2", "7"}, live: []string{"t3", "t4", "8"},
		want: "param 1: (redacted) (VAR_STRING)\nparam 2: (redacted) (VAR_STRING)\nparam 3: 8 (VAR_STRING)",
	}, {
		stmt: "UPDATE users SET password = SHA2(?, 256) WHERE id = ?", recorded: []string{"p1", "7"}, live: []string{"p2", "8"},
		want: "param 1: (redacted) (VAR_STRING)\nparam 2: 8 (VAR_STRING)",
	}} {
		t.Run(tc.stmt, func(t *testing.T) {
			params := func(vals []string) []mysql.Parameter {
				out := make([]mysql.Parameter, len(vals))
				for i, v := range vals {
					out[i] = str(v)
				}
				return out
			}
			miss := missNaming(mockOf(executeCmd(params(tc.recorded)...)), tc.stmt, "COM_STMT_EXECUTE", redactedPlaces{})
			closest, received := miss.wholeRequests(executeCmd(params(tc.live)...), execOf(tc.stmt))
			assert.Equal(t, "COM_STMT_EXECUTE "+tc.stmt+"\n"+tc.want, received)
			for _, secret := range []string{"h1", "h2", "k1", "k2", "p1", "p2", "s1", "s2", "t1", "t2", "t3", "t4"} {
				assert.NotContains(t, strings.ReplaceAll(closest+received, tc.stmt, ""), " "+secret+" ")
			}
		})
	}

	miss := missNaming(mockOf(queryCmd("UPDATE users SET password = 'hunter1' WHERE id = 1")), "", "COM_QUERY", redactedPlaces{})
	closest, received := miss.wholeRequests(queryCmd("UPDATE users SET password = 'hunter2' WHERE id = 2"), nil)
	assert.Equal(t, "COM_QUERY UPDATE users SET password = '(redacted)' WHERE id = 1", closest)
	assert.Equal(t, "COM_QUERY UPDATE users SET password = '(redacted)' WHERE id = 2", received)
}

// A recording of several commands of the live command's type is not shown
// (which of them the scan compared is not kept), and neither is one an older
// keploy made of a query sending attributes: it glued an attribute's value
// to the statement, and the matcher compares it with the live query as that
// keploy read it.
func TestWholeRequestsShowNoRecordingTheyCannotPairWithTheCall(t *testing.T) {
	miss := missNaming(mockOf(executeCmd(str("1")), executeCmd(str("2"))), stmtByID, "COM_STMT_EXECUTE", redactedPlaces{})
	closest, received := miss.wholeRequests(executeCmd(str("3")), execOf(stmtByID))
	assert.Empty(t, closest)
	assert.NotEmpty(t, received)

	legacy := mockOf(queryCmd("7 00-a5ff-01SELECT 1 AS v", mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "traceparent"}))
	require.True(t, legacyRecordedMock(legacy), "precondition: an older keploy's recording")
	miss = missNaming(legacy, "", "COM_QUERY", redactedPlaces{})
	closest, _ = miss.wholeRequests(queryCmd("SELECT 2 AS v", mysql.Parameter{Name: "traceparent", Value: "00-b-01"}), nil)
	assert.Empty(t, closest)
}

// The view shows the partial match, else the first recording the strict gate
// rejected, else the nearest; but not a partial match when the gate rejected
// another recording first: the report's field diffs are that one's.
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
	assert.Nil(t, got, "the field diffs are b's, the view would show a")
}

// A value's type is shown, so a value bound as another type reads as
// changed, and a NULL reads as NULL.
func TestWholeRequestsShowEachValuesType(t *testing.T) {
	miss := missNaming(mockOf(executeCmd(mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong) | 0x8000, Unsigned: true, Value: uint64(41)})), stmtByID, "COM_STMT_EXECUTE", redactedPlaces{})
	closest, received := miss.wholeRequests(executeCmd(mysql.Parameter{Type: uint16(mysql.FieldTypeNULL), Value: nil}), execOf(stmtByID))
	assert.Equal(t, "COM_STMT_EXECUTE "+stmtByID+"\nparam 1: 41 (LONGLONG unsigned)", closest)
	assert.Equal(t, "COM_STMT_EXECUTE "+stmtByID+"\nparam 1: NULL (NULL)", received)
}

// An EXECUTE whose statement is not known reads so, never as one that sent
// no SQL: a live one the connection did not prepare here (a statement cached
// by the driver across a reconnect), and a recording that lost its PREPARE.
func TestWholeRequestsNameAStatementThatIsNotKnown(t *testing.T) {
	miss := missNaming(mockOf(executeCmd(str("1"))), stmtByID, "COM_STMT_EXECUTE", redactedPlaces{})
	closest, received := miss.wholeRequests(executeCmd(str("1")), &wire.DecodeContext{})
	assert.Equal(t, "COM_STMT_EXECUTE (statement not known)\nparam 1: 1 (VAR_STRING)", received)
	assert.Equal(t, "COM_STMT_EXECUTE "+stmtByID+"\nparam 1: 1 (VAR_STRING)", closest)

	miss = missNaming(mockOf(executeCmd(str("1"))), "", "COM_STMT_EXECUTE", redactedPlaces{})
	closest, received = miss.wholeRequests(executeCmd(str("1")), execOf(stmtByID))
	assert.Equal(t, "COM_STMT_EXECUTE (statement not known)\nparam 1: 1 (VAR_STRING)", closest)
	assert.Equal(t, "COM_STMT_EXECUTE "+stmtByID+"\nparam 1: 1 (VAR_STRING)", received)

	// Neither known: the same text on both sides, so no statement change.
	miss = missNaming(mockOf(executeCmd(str("1"))), "", "COM_STMT_EXECUTE", redactedPlaces{})
	closest, received = miss.wholeRequests(executeCmd(str("2")), &wire.DecodeContext{})
	assert.Equal(t, strings.Split(closest, "\n")[0], strings.Split(received, "\n")[0])
}

// Two statements that differ only past the bytes shown of them read alike
// on the view's first line: the live one is marked, so a value that also
// differs is not taken for the only difference.
func TestWholeRequestsMarkAStatementThatDiffersPastTheCut(t *testing.T) {
	head := "SELECT * FROM notes WHERE id = ? AND body = '" + strings.Repeat("x", maxRenderedStatement+maxRenderedValue)
	recStmt, liveStmt := head+"a'", head+"b'"
	miss := missNaming(mockOf(executeCmd(str("1"))), recStmt, "COM_STMT_EXECUTE", redactedPlaces{})
	closest, received := miss.wholeRequests(executeCmd(str("2")), execOf(liveStmt))
	recFirst, liveFirst := strings.Split(closest, "\n")[0], strings.Split(received, "\n")[0]
	assert.True(t, strings.HasSuffix(liveFirst, pastCutMark), liveFirst[len(liveFirst)-60:])
	assert.False(t, strings.HasSuffix(recFirst, pastCutMark))
	assert.Equal(t, recFirst+pastCutMark, liveFirst)

	// Statements that are the same carry no mark.
	miss = missNaming(mockOf(executeCmd(str("1"))), recStmt, "COM_STMT_EXECUTE", redactedPlaces{})
	_, received = miss.wholeRequests(executeCmd(str("2")), execOf(recStmt))
	assert.NotContains(t, received, pastCutMark)
}

// A value bound to a column whose name marks a credential is hidden in every
// field of the report, not only its whole-request view: Diff, ActualSummary
// and FieldDiffs carry neither the live nor the recorded value, and neither
// do the replay's logs carry the live one.
func TestMySQLMissReportHidesACredentialColumnsValueInEveryField(t *testing.T) {
	const byPassword = "SELECT id FROM users WHERE email = ? AND password = ?"
	query := func(sql string) func(c mysqlClient) {
		return func(c mysqlClient) { c.send(0, append([]byte{mysql.COM_QUERY}, sql...)) }
	}
	for _, tc := range []struct {
		name   string
		db     func() *fakeMockDb
		strict bool
		send   func(c mysqlClient)
	}{{
		name: "a bound value that drifted, under the strict gate",
		db: func() *fakeMockDb {
			return &fakeMockDb{session: []*models.Mock{nativeHandshake(),
				preparedMock("mock-prepare-login", "0", 1, byPassword, stmtT0),
				executedMock("mock-execute-login", 1, stmtT0.Add(time.Millisecond), "row", "", "a@x.io", "oldpass1")}}
		},
		strict: true,
		send:   prepareAndExecute(byPassword, "a@x.io", "hunter2pw"),
	}, {
		name: "a literal of a query that drifted",
		db: func() *fakeMockDb {
			return &fakeMockDb{session: []*models.Mock{nativeHandshake(), queryRecorded("mock-update", "UPDATE users SET password = 'oldpass1' WHERE id = 1", nil)}}
		},
		send: query("UPDATE users SET password = 'hunter2pw', name = 'x' WHERE id = 1"),
	}, {
		name: "a literal that drifted alone, under the strict gate",
		db: func() *fakeMockDb {
			return &fakeMockDb{session: []*models.Mock{nativeHandshake(), queryRecorded("mock-update", "UPDATE users SET password = 'oldpass1' WHERE id = 1", nil)}}
		},
		strict: true,
		send:   query("UPDATE users SET password = 'hunter2pw' WHERE id = 1"),
	}} {
		t.Run(tc.name, func(t *testing.T) {
			rep, logs := missOf(t, tc.db(), models.OutgoingOptions{MockNoiseStrict: tc.strict}, tc.send)
			text := reportText(rep)
			for _, secret := range []string{"hunter2pw", "oldpass1"} {
				assert.NotContains(t, text, secret, "a field of the report carries %q", secret)
			}
			assert.NotContains(t, logText(logs), "hunter2pw", "the replay logged the live value")
			assert.NotEmpty(t, rep.ActualSummary)
			assert.Contains(t, rep.ActualSummary, valueRedacted)
			if tc.strict {
				// The strict gate names the field that drifted: its values
				// are hidden, its path is not.
				require.NotEmpty(t, rep.FieldDiffs)
				for _, d := range rep.FieldDiffs {
					assert.Equal(t, valueRedacted, d.Expected, d.Path)
					assert.Equal(t, valueRedacted, d.Actual, d.Path)
				}
			}
		})
	}
}

// Credential literals longer than the field differ's 96-byte truncation cut
// and escaped string literals (whose parsed form differs from their SQL text)
// are redacted before truncation so neither side leaks into FieldDiffs or any
// other report field.
func TestMySQLMissReportRedactsLongAndEscapedCredentialLiteralsBeforeTruncation(t *testing.T) {
	query := func(sql string) func(c mysqlClient) {
		return func(c mysqlClient) { c.send(0, append([]byte{mysql.COM_QUERY}, sql...)) }
	}
	longRec := "OLDSECRET" + strings.Repeat("o", 115)
	longLive := "LIVESECRET" + strings.Repeat("s", 115)

	for _, tc := range []struct {
		name     string
		recorded string
		live     string
		leaks    []string
		noDiffs  bool
	}{{
		name:     "credential literal longer than 96 bytes",
		recorded: "UPDATE users SET password = '" + longRec + "' WHERE id = 1",
		live:     "UPDATE users SET password = '" + longLive + "' WHERE id = 1",
		leaks:    []string{"OLDSECRET", "LIVESECRET", strings.Repeat("o", 40), strings.Repeat("s", 40)},
	}, {
		name:     "both sides hold escaped credential literals",
		recorded: `UPDATE users SET password = 'old\'pass1' WHERE id = 1`,
		live:     `UPDATE users SET password = 'hunter\'2pw' WHERE id = 1`,
		leaks:    []string{"old'pass1", `old\'pass1`, "hunter'2pw", `hunter\'2pw`},
	}, {
		name:     "live side holds an escaped credential literal",
		recorded: `UPDATE users SET password = 'oldpass1' WHERE id = 1`,
		live:     `UPDATE users SET password = 'hunter\'2pw' WHERE id = 1`,
		leaks:    []string{"oldpass1", "hunter'2pw", `hunter\'2pw`},
	}, {
		name:     "unparseable sensitive multi-statement longer than 96 bytes",
		recorded: "UPDATE users SET password = '" + longRec + "' WHERE id = 1; SELECT 1",
		live:     "UPDATE users SET password = '" + longLive + "' WHERE id = 1; SELECT 1",
		leaks:    []string{"OLDSECRET", "LIVESECRET", strings.Repeat("o", 40), strings.Repeat("s", 40)},
		noDiffs:  true,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			db := &fakeMockDb{session: []*models.Mock{nativeHandshake(), queryRecorded("mock-stmt", tc.recorded, nil)}}
			rep, logs := missOf(t, db, models.OutgoingOptions{MockNoiseStrict: true}, query(tc.live))
			text, logged := reportText(rep), logText(logs)
			for _, secret := range tc.leaks {
				assert.NotContains(t, text, secret, "report leaked %q", secret)
				assert.NotContains(t, logged, secret, "logs leaked %q", secret)
			}
			if !tc.noDiffs {
				require.NotEmpty(t, rep.FieldDiffs)
			}
			for _, d := range rep.FieldDiffs {
				assert.Equal(t, valueRedacted, d.Expected, d.Path)
				assert.Equal(t, valueRedacted, d.Actual, d.Path)
			}
		})
	}
}

// Credential-shaped values (tokens, API keys, JWTs) are redacted across every
// field of the report (ReceivedReq, ClosestMockReq, Diff, ActualSummary and
// FieldDiffs) even when bound to a non-sensitive column name and even when
// longer than formatExecParams's 48-byte display cut.
func TestMySQLMissReportRedactsCredentialShapedValuesInEveryField(t *testing.T) {
	const stmt = "SELECT name FROM users WHERE id = ? AND ref = ?"
	recTok := "ghp_" + strings.Repeat("A", 36)
	liveTok := "ghp_" + strings.Repeat("B", 36)
	// Payload exceeds 60 bytes so the third JWT segment sits past the 96-byte
	// FieldDiffs truncation boundary; only pre-cut redaction sees the full token.
	recJWT := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9." + strings.Repeat("A", 64) + "." + strings.Repeat("C", 32)
	liveJWT := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9." + strings.Repeat("B", 64) + "." + strings.Repeat("D", 32)

	for _, tc := range []struct {
		name  string
		rec   string
		live  string
		leaks []string
	}{{
		name:  "GitHub token bound to a non-sensitive column",
		rec:   recTok,
		live:  liveTok,
		leaks: []string{"ghp_A", "ghp_B", recTok, liveTok},
	}, {
		name:  "JWT longer than 48 bytes bound to a non-sensitive column",
		rec:   recJWT,
		live:  liveJWT,
		leaks: []string{"eyJhbGci", strings.Repeat("A", 20), strings.Repeat("B", 20)},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			db := &fakeMockDb{session: []*models.Mock{
				nativeHandshake(),
				preparedMock("mock-prepare", "0", 1, stmt, stmtT0),
				executedMock("mock-execute", 1, stmtT0.Add(time.Millisecond), "row", "", "41", tc.rec),
			}}
			rep, logs := missOf(t, db, models.OutgoingOptions{MockNoiseStrict: true}, prepareAndExecute(stmt, "41", tc.live))
			text, logged := reportText(rep), logText(logs)
			for _, secret := range tc.leaks {
				assert.NotContains(t, text, secret, "report leaked %q", secret)
				assert.NotContains(t, logged, secret, "logs leaked %q", secret)
			}
			assert.Contains(t, rep.ReceivedReq, valueRedacted)
			assert.Contains(t, rep.Diff, valueRedacted)
			assert.Contains(t, rep.ActualSummary, valueRedacted)
			require.NotEmpty(t, rep.FieldDiffs)
			for _, d := range rep.FieldDiffs {
				assert.Equal(t, valueRedacted, d.Expected, d.Path)
				assert.Equal(t, valueRedacted, d.Actual, d.Path)
			}
		})
	}

	// Token written inline in a COM_QUERY on a non-sensitive column.
	recKey := "sk_live_" + strings.Repeat("A", 24)
	liveKey := "sk_live_" + strings.Repeat("B", 24)
	db := &fakeMockDb{session: []*models.Mock{
		nativeHandshake(),
		queryRecorded("mock-query", "SELECT id FROM t WHERE ref = '"+recKey+"'", nil),
	}}
	rep, logs := missOf(t, db, models.OutgoingOptions{MockNoiseStrict: true}, func(c mysqlClient) {
		c.send(0, append([]byte{mysql.COM_QUERY}, "SELECT id FROM t WHERE ref = '"+liveKey+"'"...))
	})
	text, logged := reportText(rep), logText(logs)
	for _, secret := range []string{"sk_live_A", "sk_live_B"} {
		assert.NotContains(t, text, secret, "query report leaked %q", secret)
		assert.NotContains(t, logged, secret, "query logs leaked %q", secret)
	}
	assert.Contains(t, rep.Diff, valueRedacted)
	assert.Contains(t, rep.ActualSummary, valueRedacted)
}

// Statements that vitess cannot parse or that bind values through shapes
// column attribution cannot tie to a non-sensitive column fail closed when a
// sensitive identifier or cryptographic function is present.
func TestWholeRequestsFailClosedOnUnattributableAndUnparseableSQLShapes(t *testing.T) {
	const secret = "hunter2pw"
	params := func(vals ...string) []mysql.Parameter {
		out := make([]mysql.Parameter, len(vals))
		for i, v := range vals {
			out[i] = str(v)
		}
		return out
	}

	for _, tc := range []struct {
		stmt string
		vals []string
		kept string // optional non-sensitive value that stays readable
	}{
		{"SELECT id FROM users WHERE email = ? AND password = BINARY ?", []string{"a@x.io", secret}, "a@x.io"},
		{"SELECT id FROM users WHERE ? = password", []string{secret}, ""},
		{"SELECT id FROM users WHERE password NOT LIKE ?", []string{secret}, ""},
		{"SELECT id FROM users WHERE LOWER(api_key) = ?", []string{secret}, ""},
		{"UPDATE users SET data = JSON_SET(data, '$.password', ?) WHERE id = ?", []string{secret, "42"}, "42"},
		{"SELECT id FROM users WHERE JSON_EXTRACT(data, '$.password') = ?", []string{secret}, ""},
		{"INSERT INTO users (id, password) SELECT ?, ?", []string{"1", secret}, ""},
		{"SELECT id FROM users WHERE (email, password) = (?, ?)", []string{"a@x.io", secret}, ""},
		{"SELECT AES_DECRYPT(col, ?) FROM t WHERE id = ?", []string{secret, "42"}, "42"},
		{"SET PASSWORD FOR 'app'@'%' = ?", []string{secret}, ""},
	} {
		t.Run("execute/"+tc.stmt, func(t *testing.T) {
			miss := missNaming(mockOf(executeCmd(params(tc.vals...)...)), tc.stmt, "COM_STMT_EXECUTE", redactedPlaces{})
			_, received := miss.wholeRequests(executeCmd(params(tc.vals...)...), execOf(tc.stmt))
			diff := miss.liveCommand(executeCmd(params(tc.vals...)...).Message, execOf(tc.stmt))
			assert.NotContains(t, received, secret, "view leaked secret")
			assert.NotContains(t, diff, secret, "diff leaked secret")
			assert.Contains(t, received, valueRedacted)
			assert.Contains(t, diff, valueRedacted)
			if tc.kept != "" {
				assert.Contains(t, received, tc.kept)
			}
		})
	}

	for _, q := range []string{
		"UPDATE users SET password = 'hunter2pw' WHERE id = 1; SELECT 1",
		"ALTER USER 'app'@'%' IDENTIFIED BY 'hunter2pw'",
		"CREATE USER 'app'@'%' IDENTIFIED BY 'hunter2pw'",
		"SET PASSWORD FOR 'app'@'%' = 'hunter2pw'",
		"SELECT id FROM users WHERE password = BINARY 'hunter2pw'",
		"SELECT id FROM users WHERE 'hunter2pw' = password",
		"UPDATE users SET data = JSON_SET(data, '$.password', 'hunter2pw') WHERE id = 1",
	} {
		t.Run("query/"+q, func(t *testing.T) {
			miss := missNaming(mockOf(queryCmd("SELECT 1")), "", "COM_QUERY", redactedPlaces{})
			_, received := miss.wholeRequests(queryCmd(q), nil)
			diff := miss.liveCommand(queryCmd(q).Message, nil)
			assert.NotContains(t, received, secret, "view leaked secret")
			assert.NotContains(t, diff, secret, "diff leaked secret")
			assert.Contains(t, received, valueRedacted)
			assert.Contains(t, diff, valueRedacted)
		})
	}
}

// SQL column sensitivity uses a hybrid rule: unambiguous credential stems
// match as substrings (catching compound, mixed-case and digit-suffixed names),
// while short ambiguous tokens match on word boundaries (including camelCase
// and digit boundaries), so non-credential columns such as author_id, keyword,
// monkey and idempotency_key stay readable.
func TestWholeRequestsUseWordBoundaryColumnMatching(t *testing.T) {
	for _, stmt := range []string{
		"SELECT id FROM posts WHERE author_id = ?",
		"SELECT id FROM docs WHERE keyword LIKE ?",
		"SELECT id FROM t WHERE monkey = ?",
		"SELECT id FROM t WHERE idempotency_key = ?",
	} {
		t.Run("not_redacted/"+stmt, func(t *testing.T) {
			miss := missNaming(mockOf(executeCmd(str("41"))), stmt, "COM_STMT_EXECUTE", redactedPlaces{})
			closest, received := miss.wholeRequests(executeCmd(str("42")), execOf(stmt))
			diff := miss.liveCommand(executeCmd(str("42")).Message, execOf(stmt))
			assert.Contains(t, closest, "param 1: 41 (VAR_STRING)")
			assert.Contains(t, received, "param 1: 42 (VAR_STRING)")
			assert.Contains(t, diff, "42")
			assert.NotContains(t, closest+received+diff, valueRedacted)
		})
	}

	for _, col := range []string{
		"password", "PassWord", "PASSword", "newpassword", "userpassword",
		"passwordhash", "password2", "passwd", "pwd", "pwd2", "userPwd",
		"secret", "token", "apitoken", "api_key", "apiKey", "`api-key`",
		"`x-api-key`", "`user password`", "access_key", "private_key",
		"webhookKey", "auth_token", "auth_header", "userAuth", "authorization",
		"credential", "session_id", "session_token", "refresh_token",
		"client_secret", "bearer", "cookie", "jwt", "otp", "userOTPCode",
		"pin", "pin1", "ssn", "cvv", "salt", "hash", "signature",
	} {
		t.Run("redacted/"+col, func(t *testing.T) {
			stmt := "SELECT id FROM t WHERE " + col + " = ?"
			miss := missNaming(mockOf(executeCmd(str("val1"))), stmt, "COM_STMT_EXECUTE", redactedPlaces{})
			_, received := miss.wholeRequests(executeCmd(str("val2")), execOf(stmt))
			diff := miss.liveCommand(executeCmd(str("val2")).Message, execOf(stmt))
			assert.Contains(t, received, valueRedacted)
			assert.NotContains(t, received, "val2")
			assert.Contains(t, diff, valueRedacted)
			assert.NotContains(t, diff, "val2")
		})
	}

	// Mixed-case, compound, and backticked hyphenated column names in COM_QUERY
	// and unattributed fail-closed shapes.
	for _, q := range []string{
		"uPdAtE users sEt PassWord = 'secretval' wHeRe id = 1",
		"UPDATE users SET userpassword = 'secretval' WHERE id = 1",
		"UPDATE `users` SET `api-key` = 'secretval' WHERE `id` = 1",
		"UPDATE `users` SET `api-key` = BINARY 'secretval' WHERE `id` = 1",
	} {
		t.Run("query/"+q, func(t *testing.T) {
			miss := missNaming(mockOf(queryCmd("SELECT 1")), "", "COM_QUERY", redactedPlaces{})
			_, received := miss.wholeRequests(queryCmd(q), nil)
			diff := miss.liveCommand(queryCmd(q).Message, nil)
			assert.NotContains(t, received, "secretval")
			assert.NotContains(t, diff, "secretval")
			assert.Contains(t, received, valueRedacted)
			assert.Contains(t, diff, valueRedacted)
		})
	}
}

// Sensitive parameter field diffs cover value envelopes ($bin, $ts) as well as
// plain values, while leaving parameter metadata (name, type, unsigned) visible.
func TestSensitiveFieldDiffsRedactParameterEnvelopes(t *testing.T) {
	sv := sensitiveValues{markers: map[int]bool{1: true}}
	diffs := sv.fieldDiffs([]models.MockFieldDiff{
		{Path: "body.parameters.1.value.$bin", Kind: models.DiffKindValueChanged, Expected: "b2xk", Actual: "bmV3"},
		{Path: "body.parameters.1.value.$ts", Kind: models.DiffKindValueChanged, Expected: "2026-01-01T00:00:00Z", Actual: "2026-01-02T00:00:00Z"},
		{Path: "body.parameters.1.type", Kind: models.DiffKindValueChanged, Expected: "253", Actual: "3"},
		{Path: "body.parameters.1.unsigned", Kind: models.DiffKindValueChanged, Expected: "false", Actual: "true"},
		{Path: "body.parameters.0.value.$bin", Kind: models.DiffKindValueChanged, Expected: "b2s=", Actual: "b2sy"},
	})
	assert.Equal(t, valueRedacted, diffs[0].Expected)
	assert.Equal(t, valueRedacted, diffs[0].Actual)
	assert.Equal(t, valueRedacted, diffs[1].Expected)
	assert.Equal(t, valueRedacted, diffs[1].Actual)
	assert.Equal(t, "253", diffs[2].Expected)
	assert.Equal(t, "3", diffs[2].Actual)
	assert.Equal(t, "false", diffs[3].Expected)
	assert.Equal(t, "true", diffs[3].Actual)
	assert.Equal(t, "b2s=", diffs[4].Expected)
	assert.Equal(t, "b2sy", diffs[4].Actual)

	// Positional literal redaction also covers already-truncated literal diffs.
	svLit := sensitiveValues{literalIdxs: map[int]bool{0: true}}
	litDiffs := svLit.fieldDiffs([]models.MockFieldDiff{
		{Path: "body.query.literals.0", Kind: models.DiffKindValueChanged, Expected: "OLDooo…", Actual: "LIVEsss…"},
		{Path: "body.query.literals.1", Kind: models.DiffKindValueChanged, Expected: "1", Actual: "2"},
	})
	assert.Equal(t, valueRedacted, litDiffs[0].Expected)
	assert.Equal(t, valueRedacted, litDiffs[0].Actual)
	assert.Equal(t, "1", litDiffs[1].Expected)
	assert.Equal(t, "2", litDiffs[1].Actual)
}

// Covers recorded-side place redaction on a non-sensitive column, scrubbing a
// credential that straddles the 4096-byte statement cut before truncation, and
// redacting a credential bound only by the recorded side of a drifted template.
func TestWholeRequestsRecordedPlacesCutBoundaryAndDriftedTemplate(t *testing.T) {
	t.Run("recorded bound value at a recording-redacted place on a non-sensitive column", func(t *testing.T) {
		const stmt = "SELECT name FROM users WHERE id = ? AND ref = ?"
		rec := mockOf(executeCmd(str("41"), str(redactedPlaceholder)))
		rec.Noise = redactedNoise
		miss := missNaming(rec, stmt, "COM_STMT_EXECUTE", placesOf(rec))
		closest, received := miss.wholeRequests(executeCmd(str("42"), str(liveSecret)), execOf(stmt))
		assert.Contains(t, closest, "param 2: "+valueRedacted+" (VAR_STRING)")
		assert.Contains(t, received, "param 2: "+valueRedacted+" (VAR_STRING)")
		assert.NotContains(t, closest, redactedPlaceholder)
		assert.NotContains(t, received, liveSecret)
	})

	t.Run("credential straddling the 4096-byte statement cut is scrubbed before truncation", func(t *testing.T) {
		tok := "ghp_" + strings.Repeat("A", 36)
		prefix := "SELECT * FROM notes WHERE body = '"
		padLen := maxRenderedStatement - len(prefix) - 16
		// Total length exceeds maxRenderedStatement+maxRenderedValue (4352 B) so
		// the scan window cut is exercised with the token straddling 4096.
		q := prefix + strings.Repeat("x", padLen) + " " + tok + " " + strings.Repeat("z", 512) + "'"
		require.Greater(t, len(q), maxRenderedStatement+maxRenderedValue)
		miss := missNaming(mockOf(queryCmd("SELECT 1")), "", "COM_QUERY", redactedPlaces{})
		_, received := miss.wholeRequests(queryCmd(q), nil)
		assert.Contains(t, received, valueRedacted)
		assert.NotContains(t, received, "ghp_")
	})

	t.Run("recorded template binds a credential column at a position the live template does not", func(t *testing.T) {
		const (
			recStmt  = "SELECT name FROM users WHERE password = ? AND id = ?"
			liveStmt = "SELECT name FROM users WHERE id = ? AND ref = ?"
		)
		miss := missNaming(mockOf(executeCmd(str("oldpass1"), str("41"))), recStmt, "COM_STMT_EXECUTE", redactedPlaces{})
		closest, received := miss.wholeRequests(executeCmd(str("41"), str("v2")), execOf(liveStmt))
		assert.Contains(t, closest, "param 1: "+valueRedacted+" (VAR_STRING)")
		assert.Contains(t, received, "param 1: "+valueRedacted+" (VAR_STRING)")
		assert.NotContains(t, closest, "oldpass1")
	})

	t.Run("readable IN list beside a credential column and fail-closed NOT IN", func(t *testing.T) {
		const stmtIn = "SELECT name FROM users WHERE password = ? AND id IN (?, ?)"
		miss := missNaming(mockOf(executeCmd(str("oldpw"), str("101"), str("202"))), stmtIn, "COM_STMT_EXECUTE", redactedPlaces{})
		_, received := miss.wholeRequests(executeCmd(str("livepw"), str("101"), str("303")), execOf(stmtIn))
		assert.Contains(t, received, "param 1: "+valueRedacted)
		assert.NotContains(t, received, "livepw")
		assert.Contains(t, received, "param 2: 101")
		assert.Contains(t, received, "param 3: 303")

		const stmtNotIn = "SELECT id FROM users WHERE password NOT IN (?)"
		missNotIn := missNaming(mockOf(executeCmd(str("oldpw"))), stmtNotIn, "COM_STMT_EXECUTE", redactedPlaces{})
		_, recNotIn := missNotIn.wholeRequests(executeCmd(str("livepw")), execOf(stmtNotIn))
		diffNotIn := missNotIn.liveCommand(executeCmd(str("livepw")).Message, execOf(stmtNotIn))
		assert.NotContains(t, recNotIn, "livepw")
		assert.NotContains(t, diffNotIn, "livepw")
		assert.Contains(t, recNotIn, valueRedacted)
	})

	t.Run("unparseable multi-statement with double-quoted or backslash-escaped credential", func(t *testing.T) {
		for _, tc := range []struct {
			q     string
			leaks []string
		}{
			{`UPDATE users SET password = "secretval" WHERE id = 1; SELECT 1`, []string{"secretval"}},
			{`UPDATE users SET password = 'sec\'retval' WHERE id = 1; SELECT 1`, []string{"sec", "retval"}},
		} {
			miss := missNaming(mockOf(queryCmd("SELECT 1")), "", "COM_QUERY", redactedPlaces{})
			_, received := miss.wholeRequests(queryCmd(tc.q), nil)
			diff := miss.liveCommand(queryCmd(tc.q).Message, nil)
			for _, leak := range tc.leaks {
				assert.NotContains(t, received, leak)
				assert.NotContains(t, diff, leak)
			}
			assert.Contains(t, received, valueRedacted)
		}
	})

	t.Run("JSON path literal stays readable while its bound secret is redacted", func(t *testing.T) {
		const q = "UPDATE users SET data = JSON_SET(data, '$.password', 'secretval') WHERE id = 1"
		miss := missNaming(mockOf(queryCmd("SELECT 1")), "", "COM_QUERY", redactedPlaces{})
		_, received := miss.wholeRequests(queryCmd(q), nil)
		assert.Contains(t, received, "'$.password'")
		assert.Contains(t, received, valueRedacted)
		assert.NotContains(t, received, "secretval")
	})

	t.Run("string value scanning stops at maxScannedValue", func(t *testing.T) {
		tok := "ghp_" + strings.Repeat("A", 36)
		val := strings.Repeat("x", maxScannedValue+64) + " " + tok
		shown, size := shownValue(val)
		assert.Equal(t, len(val), size)
		assert.NotEqual(t, valueRedacted, shown)
		assert.NotContains(t, shown, "ghp_")
		assert.True(t, strings.HasPrefix(shown, strings.Repeat("x", 32)))
	})

	t.Run("versioned comment makes literal indices unmatched and fails closed", func(t *testing.T) {
		const q = "SELECT /*!50000 SQL_NO_CACHE */ id FROM users WHERE password = ? AND id = 1"
		st := analyzeSensitiveSlots(q)
		assert.True(t, st.allLiterals)
		miss := missNaming(mockOf(executeCmd(str("oldpw"))), q, "COM_STMT_EXECUTE", redactedPlaces{})
		sv := miss.sensitiveFor(executeCmd(str("livepw")).Message, execOf(q))
		diffs := sv.fieldDiffs([]models.MockFieldDiff{
			{Path: "body.query.literals.0", Kind: models.DiffKindValueChanged, Expected: "1", Actual: "2"},
		})
		assert.Equal(t, valueRedacted, diffs[0].Expected)
		assert.Equal(t, valueRedacted, diffs[0].Actual)
	})
}

// JSON documents carrying credential-named keys bound to a non-sensitive column
// or written as COM_QUERY literals are redacted across every report surface,
// failing closed when a document is truncated at the scan bound.
func TestMySQLMissReportRedactsJSONDocumentCredentials(t *testing.T) {
	const (
		recSecret  = "OldRecPwZQ"
		liveSecret = "Hunt3rLiveZQ"
	)

	t.Run("EXECUTE bound JSON object, nested object, array, and truncated JSON", func(t *testing.T) {
		const stmt = "INSERT INTO prefs (id, data) VALUES (?, ?)"
		for _, tc := range []struct {
			name      string
			rec       string
			live      string
			keepInReq string
		}{
			{
				name:      "top-level credential key with readable sibling",
				rec:       `{"user":"alice","password":"` + recSecret + `"}`,
				live:      `{"user":"alice","password":"` + liveSecret + `"}`,
				keepInReq: `"user":"alice"`,
			},
			{
				name: "nested hyphenated credential key",
				rec:  `{"nested":{"api-key":"` + recSecret + `"}}`,
				live: `{"nested":{"api-key":"` + liveSecret + `"}}`,
			},
			{
				name: "array of objects with credential key",
				rec:  `[{"token":"` + recSecret + `"}]`,
				live: `[{"token":"` + liveSecret + `"}]`,
			},
			{
				name: "truncated JSON over maxScannedValue fails closed",
				rec:  `{"password":"` + recSecret + `","pad":"` + strings.Repeat("a", maxScannedValue+128) + `"}`,
				live: `{"password":"` + liveSecret + `","pad":"` + strings.Repeat("b", maxScannedValue+128) + `"}`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				db := &fakeMockDb{session: []*models.Mock{
					nativeHandshake(),
					preparedMock("mock-prepare", "0", 1, stmt, stmtT0),
					executedMock("mock-execute", 1, stmtT0.Add(time.Millisecond), "row", "", "1", tc.rec),
				}}
				rep, logs := missOf(t, db, models.OutgoingOptions{MockNoiseStrict: true}, prepareAndExecute(stmt, "1", tc.live))
				text, logged := reportText(rep), logText(logs)
				for _, s := range []string{recSecret, liveSecret} {
					assert.NotContains(t, text, s, "report leaked %q", s)
					assert.NotContains(t, logged, s, "logs leaked %q", s)
				}
				assert.Contains(t, rep.ReceivedReq, valueRedacted)
				assert.Contains(t, rep.Diff, valueRedacted)
				assert.Contains(t, rep.ActualSummary, valueRedacted)
				require.NotEmpty(t, rep.FieldDiffs)
				for _, d := range rep.FieldDiffs {
					assert.Equal(t, valueRedacted, d.Expected, d.Path)
					assert.Equal(t, valueRedacted, d.Actual, d.Path)
				}
				if tc.keepInReq != "" {
					assert.Contains(t, rep.ReceivedReq, tc.keepInReq)
				}
			})
		}
	})

	t.Run("non-sensitive JSON stays readable", func(t *testing.T) {
		const stmt = "INSERT INTO prefs (id, data) VALUES (?, ?)"
		val := `{"author_id":42,"keyword":"go","idempotency_key":"k1"}`
		miss := missNaming(mockOf(executeCmd(str("1"), str(val))), stmt, "COM_STMT_EXECUTE", redactedPlaces{})
		_, received := miss.wholeRequests(executeCmd(str("2"), str(val)), execOf(stmt))
		diff := miss.liveCommand(executeCmd(str("2"), str(val)).Message, execOf(stmt))
		assert.Contains(t, received, val)
		assert.NotContains(t, received+diff, valueRedacted)
	})

	t.Run("COM_QUERY JSON literals (parseable and unparseable multi-statement)", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			recSQL   string
			liveSQL  string
			keepText string
		}{
			{
				name:     "parseable JSON literal",
				recSQL:   `INSERT INTO prefs (id, data) VALUES (1, '{"password":"` + recSecret + `"}')`,
				liveSQL:  `INSERT INTO prefs (id, data) VALUES (1, '{"password":"` + liveSecret + `"}')`,
				keepText: "(1, ",
			},
			{
				name:    "nested JSON literal",
				recSQL:  `UPDATE prefs SET data = '{"meta":{"api_key":"` + recSecret + `"}}' WHERE id = 1`,
				liveSQL: `UPDATE prefs SET data = '{"meta":{"api_key":"` + liveSecret + `"}}' WHERE id = 1`,
			},
			{
				name:    "unparseable multi-statement JSON literal with hyphenated key",
				recSQL:  `INSERT INTO prefs (id, data) VALUES (1, '{"api-key":"` + recSecret + `"}'); SELECT 1`,
				liveSQL: `INSERT INTO prefs (id, data) VALUES (1, '{"api-key":"` + liveSecret + `"}'); SELECT 1`,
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
				text, logged := reportText(rep), logText(logs)
				for _, s := range []string{recSecret, liveSecret} {
					assert.NotContains(t, text, s, "report leaked %q", s)
					assert.NotContains(t, logged, s, "logs leaked %q", s)
				}
				assert.Contains(t, rep.ReceivedReq, valueRedacted)
				if tc.keepText != "" {
					assert.Contains(t, rep.ReceivedReq, tc.keepText)
				}
			})
		}
	})
}

// PREPARE ... FROM literals are analyzed recursively so credentials inside the
// inner SQL (or unreadable/dynamic FROM expressions) fail closed on every
// report surface, while clean non-sensitive PREPARE statements stay readable.
func TestMySQLMissReportRedactsPrepareFromCredentials(t *testing.T) {
	const (
		recSecret  = "OldRecPwZQ"
		liveSecret = "Hunt3rLiveZQ"
	)

	for _, tc := range []struct {
		name    string
		recSQL  string
		liveSQL string
	}{
		{
			name:    "sensitive column inside PREPARE FROM literal",
			recSQL:  "PREPARE s FROM 'UPDATE users SET password = ''" + recSecret + "'' WHERE id = 1'",
			liveSQL: "PREPARE s FROM 'UPDATE users SET password = ''" + liveSecret + "'' WHERE id = 1'",
		},
		{
			name:    "JSON document credential inside PREPARE FROM literal",
			recSQL:  `PREPARE s FROM 'INSERT INTO prefs (id, data) VALUES (1, ''{"password":"` + recSecret + `"}'')'`,
			liveSQL: `PREPARE s FROM 'INSERT INTO prefs (id, data) VALUES (1, ''{"password":"` + liveSecret + `"}'')'`,
		},
		{
			name:    "unparseable inner SQL fails closed",
			recSQL:  "PREPARE s FROM 'ALTER USER ''app''@''%'' IDENTIFIED BY ''" + recSecret + "'''",
			liveSQL: "PREPARE s FROM 'ALTER USER ''app''@''%'' IDENTIFIED BY ''" + liveSecret + "'''",
		},
		{
			name:    "dynamic CONCAT FROM expression fails closed",
			recSQL:  "PREPARE s FROM CONCAT('UPDATE users SET password = ', '''" + recSecret + "''')",
			liveSQL: "PREPARE s FROM CONCAT('UPDATE users SET password = ', '''" + liveSecret + "''')",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := &fakeMockDb{session: []*models.Mock{
				nativeHandshake(),
				queryRecorded("mock-prep", tc.recSQL, nil),
			}}
			rep, logs := missOf(t, db, models.OutgoingOptions{MockNoiseStrict: true}, func(c mysqlClient) {
				c.send(0, append([]byte{mysql.COM_QUERY}, tc.liveSQL...))
			})
			text, logged := reportText(rep), logText(logs)
			for _, s := range []string{recSecret, liveSecret} {
				assert.NotContains(t, text, s, "report leaked %q", s)
				assert.NotContains(t, logged, s, "logs leaked %q", s)
			}
			assert.Contains(t, rep.ReceivedReq, valueRedacted)
			assert.Contains(t, rep.Diff, valueRedacted)
			assert.Contains(t, rep.ActualSummary, valueRedacted)
			for _, d := range rep.FieldDiffs {
				assert.Equal(t, valueRedacted, d.Expected, d.Path)
				assert.Equal(t, valueRedacted, d.Actual, d.Path)
			}
		})
	}

	t.Run("clean non-sensitive PREPARE FROM stays readable", func(t *testing.T) {
		const q = "PREPARE s FROM 'SELECT id FROM users WHERE id = 1'"
		miss := missNaming(mockOf(queryCmd("SELECT 1")), "", "COM_QUERY", redactedPlaces{})
		_, received := miss.wholeRequests(queryCmd(q), nil)
		assert.Contains(t, received, "SELECT id FROM users WHERE id = 1")
		assert.NotContains(t, received, valueRedacted)
	})
}

// Multi-line SQL statements are flattened to single lines in Diff and
// ActualSummary so statement continuations never mimic extra note lines.
func TestMySQLMissReportFlattensMultilineSQLInDiff(t *testing.T) {
	db := &fakeMockDb{session: []*models.Mock{
		nativeHandshake(),
		queryRecorded("mock-users", "SELECT name\nFROM users\nWHERE id = 1", nil),
	}}
	rep, _ := missOf(t, db, models.OutgoingOptions{}, func(c mysqlClient) {
		c.send(0, append([]byte{mysql.COM_QUERY}, "SELECT name, email\nFROM users\nWHERE id = 1"...))
	})
	assert.Equal(t, "actual: SELECT name, email FROM users WHERE id = 1\nclosest: SELECT name FROM users WHERE id = 1", rep.Diff)
	assert.NotContains(t, rep.ActualSummary, "\n")
}

// Sharing one missSlotCache between strictGate.reportDiffsWithCache and
// mockMiss populates cache entries once and reuses them across report surfaces.
func TestMissSlotCacheSharedBetweenGateAndMockMiss(t *testing.T) {
	const (
		recSQL  = "UPDATE users SET password = 'old' WHERE id = 1"
		liveSQL = "UPDATE users SET password = 'new' WHERE id = 1"
	)
	cache := newMissSlotCache()
	_ = sensitiveDiffValueRedactor(liveSQL, recSQL, cache)
	require.Len(t, cache.entries, 2)
	_, okLive := cache.entries[liveSQL]
	_, okRec := cache.entries[recSQL]
	assert.True(t, okLive)
	assert.True(t, okRec)

	miss := missNaming(mockOf(queryCmd(recSQL)), recSQL, "COM_QUERY", redactedPlaces{})
	miss.slotCache = cache
	_ = miss.sensitiveFor(queryCmd(liveSQL).Message, nil)
	_, _ = miss.wholeRequests(queryCmd(liveSQL), nil)
	assert.Len(t, cache.entries, 2)
}
