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
