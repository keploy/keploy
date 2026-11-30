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
		usersByKey   = "SELECT name FROM users WHERE id = ? AND api_key = ?"
		recordedRead = "SELECT name FROM users WHERE id = 1"
		driftedRead  = "SELECT name, email FROM users WHERE id = 1"
	)
	prepareAndExecute := func(sql string, vals ...string) func(c mysqlClient) {
		return func(c mysqlClient) {
			c.send(0, append([]byte{mysql.COM_STMT_PREPARE}, sql...))
			ok := c.read()
			if len(ok) < 5 || ok[0] != 0x00 {
				c.t.Fatalf("the PREPARE was answered with %x, want a COM_STMT_PREPARE_OK", ok)
			}
			// A PREPARE the replay answers with a statement of its own is
			// followed by its parameters' definitions: read them, or the
			// replay waits to write them while the client writes.
			drainAnswer(c)
			c.send(0, executeBytes(binary.LittleEndian.Uint32(ok[1:5]), vals...))
		}
	}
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
				preparedMock("mock-prepare-users", "0", 1, usersByKey, stmtT0),
				executedMock("mock-execute-users", 1, stmtT0.Add(time.Millisecond), "user row", "", "41", "k1")}}
		},
		strict:       true,
		send:         prepareAndExecute(usersByKey, "41", "k2"),
		wantClosest:  "COM_STMT_EXECUTE " + usersByKey + "\nparam 1: 41 (VAR_STRING)\nparam 2: k1 (VAR_STRING)",
		wantReceived: "COM_STMT_EXECUTE " + usersByKey + "\nparam 1: 41 (VAR_STRING)\nparam 2: k2 (VAR_STRING)",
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

// drainAnswer reads the packets the replayer writes after the one the client
// just read, until it writes nothing more for a moment.
func drainAnswer(c mysqlClient) {
	defer func() { _ = c.c.SetReadDeadline(time.Time{}) }()
	for {
		_ = c.c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		var hdr [4]byte
		if _, err := io.ReadFull(c.c, hdr[:]); err != nil {
			return
		}
		payload := make([]byte, int(hdr[0])|int(hdr[1])<<8|int(hdr[2])<<16)
		if _, err := io.ReadFull(c.c, payload); err != nil {
			return
		}
	}
}

// The commands the tests below render: a COM_QUERY of sql with query
// attributes attrs, a COM_STMT_EXECUTE of statement 7 with values params, and
// a mock recording reqs.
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

var execCtx = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{7: stmtByID}}

// The CLI reads a whole request as a request line and then "key: value"
// fields: no line of a value or of a statement may break that.
func TestWholeRequestsKeepOneLinePerField(t *testing.T) {
	miss := missNaming(mockOf(executeCmd(str("a\r\nb"))), stmtByID, "COM_STMT_EXECUTE", redactedPlaces{})
	closest, received := miss.wholeRequests(executeCmd(str("a\nc")), execCtx)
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

// Two commands that render alike carry no recorded side: what made the call
// miss is not in the view, and the report's Diff and FieldDiffs name it.
func TestWholeRequestsLeaveOutARecordingThatRendersAlike(t *testing.T) {
	miss := missNaming(mockOf(executeCmd(str("41"))), stmtByID, "COM_STMT_EXECUTE", redactedPlaces{})
	closest, received := miss.wholeRequests(executeCmd(str("41")), execCtx)
	assert.Empty(t, closest)
	assert.Equal(t, "COM_STMT_EXECUTE "+stmtByID+"\nparam 1: 41 (VAR_STRING)", received)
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
// the recording did not redact it; a value that differs there is still
// marked as differing.
func TestWholeRequestsRedactACredentialShapedValue(t *testing.T) {
	recToken := "ghp_" + strings.Repeat("A", 36)
	liveToken := "ghp_" + strings.Repeat("B", 36)
	miss := missNaming(mockOf(executeCmd(str(recToken))), stmtByID, "COM_STMT_EXECUTE", redactedPlaces{})
	closest, received := miss.wholeRequests(executeCmd(str(liveToken)), execCtx)
	assert.Equal(t, "COM_STMT_EXECUTE "+stmtByID+"\nparam 1: "+valueRedacted+" (VAR_STRING)", closest)
	assert.Equal(t, "COM_STMT_EXECUTE "+stmtByID+"\nparam 1: "+valueRedacted+" (VAR_STRING)"+differsMark, received)

	key := "sk_live_" + strings.Repeat("x", 24)
	miss = missNaming(mockOf(queryCmd("SELECT 1")), "", "COM_QUERY", redactedPlaces{})
	_, received = miss.wholeRequests(queryCmd("SELECT * FROM t WHERE k = '"+key+"'"), nil)
	assert.NotContains(t, received, key)
}

// A recording of several commands of the live command's type is not shown:
// which of them the scan compared is not kept.
func TestWholeRequestsShowNoRecordingOfSeveralCommandsOfTheType(t *testing.T) {
	miss := missNaming(mockOf(executeCmd(str("1")), executeCmd(str("2"))), stmtByID, "COM_STMT_EXECUTE", redactedPlaces{})
	closest, received := miss.wholeRequests(executeCmd(str("3")), execCtx)
	assert.Empty(t, closest)
	assert.NotEmpty(t, received)
}

// A difference the view does not show of a value (a query attribute's value,
// shown masked; bytes past those shown; a value past those shown) is marked
// on the live side, so the two sides never read alike when they differ.
func TestWholeRequestsMarkADifferenceTheyDoNotShow(t *testing.T) {
	attr := func(v string) mysql.Parameter {
		return mysql.Parameter{Name: "traceparent", Type: uint16(mysql.FieldTypeVarString), Value: v}
	}
	miss := missNaming(mockOf(queryCmd("SELECT 1", attr("00-a-01"))), "", "COM_QUERY", redactedPlaces{})
	closest, received := miss.wholeRequests(queryCmd("SELECT 1", attr("00-b-01")), nil)
	assert.Equal(t, "COM_QUERY SELECT 1\nattribute traceparent: "+maskedAttributeValue+" (VAR_STRING)", closest)
	assert.Equal(t, "COM_QUERY SELECT 1\nattribute traceparent: "+maskedAttributeValue+" (VAR_STRING)"+differsMark, received)

	long := strings.Repeat("x", 2*maxRenderedValue)
	miss = missNaming(mockOf(executeCmd(str(long+"1"))), stmtByID, "COM_STMT_EXECUTE", redactedPlaces{})
	_, received = miss.wholeRequests(executeCmd(str(long+"2")), execCtx)
	assert.Contains(t, received, fmt.Sprintf("(VAR_STRING, %d bytes)%s", len(long)+1, differsMark))

	many := func(last string) []mysql.Parameter {
		ps := make([]mysql.Parameter, maxRenderedParams+6)
		for i := range ps {
			ps[i] = str(fmt.Sprintf("v%d", i))
		}
		ps[len(ps)-1] = str(last)
		return ps
	}
	miss = missNaming(mockOf(executeCmd(many("old")...)), stmtByID, "COM_STMT_EXECUTE", redactedPlaces{})
	closest, received = miss.wholeRequests(executeCmd(many("new")...), execCtx)
	assert.True(t, strings.HasSuffix(closest, "\nparams not shown: 6"), closest)
	assert.True(t, strings.HasSuffix(received, "\nparams not shown: 6"+differsMark), received)
	assert.Len(t, strings.Split(received, "\n"), 1+maxRenderedParams+1)
}

// A value's type is shown, so a value bound as another type reads as
// changed, and a NULL reads as NULL.
func TestWholeRequestsShowEachValuesType(t *testing.T) {
	miss := missNaming(mockOf(executeCmd(mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong) | 0x8000, Unsigned: true, Value: uint64(41)})), stmtByID, "COM_STMT_EXECUTE", redactedPlaces{})
	closest, received := miss.wholeRequests(executeCmd(mysql.Parameter{Type: uint16(mysql.FieldTypeNULL), Value: nil}), execCtx)
	assert.Equal(t, "COM_STMT_EXECUTE "+stmtByID+"\nparam 1: 41 (LONGLONG unsigned)", closest)
	assert.Equal(t, "COM_STMT_EXECUTE "+stmtByID+"\nparam 1: NULL (NULL)", received)
}
