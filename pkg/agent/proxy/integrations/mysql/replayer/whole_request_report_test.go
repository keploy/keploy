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
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

// A MySQL miss report carries the whole live command (ReceivedReq) and the
// whole recorded command of the mock it names (ClosestMockReq), each as
// "<type> <statement>" and then one "param N: value" line per bound value,
// so the report's side-by-side view marks the clause or the value that
// drifted. A value the recording redacted reads (redacted) on both sides.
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
		wantClosest:  "COM_STMT_EXECUTE " + byID + "\nparam 1: 41",
		wantReceived: "COM_STMT_EXECUTE " + byIDDrifted + "\nparam 1: 41",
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
		name: "an execute whose bound value drifted, under the strict gate",
		db: func() *fakeMockDb {
			return &fakeMockDb{session: []*models.Mock{nativeHandshake(),
				preparedMock("mock-prepare-users", "0", 1, usersByKey, stmtT0),
				executedMock("mock-execute-users", 1, stmtT0.Add(time.Millisecond), "user row", "", "41", "k1")}}
		},
		strict:       true,
		send:         prepareAndExecute(usersByKey, "41", "k2"),
		wantClosest:  "COM_STMT_EXECUTE " + usersByKey + "\nparam 1: 41\nparam 2: k1",
		wantReceived: "COM_STMT_EXECUTE " + usersByKey + "\nparam 1: 41\nparam 2: k2",
	}, {
		name: "an execute whose bound value the recording redacted",
		db: func() *fakeMockDb {
			exec := executedMock("mock-execute-users", 1, stmtT0.Add(time.Millisecond), "user row", "", "41", redactedPlaceholder)
			exec.Noise = redactedNoise
			return &fakeMockDb{session: []*models.Mock{nativeHandshake(), preparedMock("mock-prepare-users", "0", 1, usersByKey, stmtT0), exec}}
		},
		strict:       true,
		send:         prepareAndExecute(usersByKey, "42", liveSecret),
		wantClosest:  "COM_STMT_EXECUTE " + usersByKey + "\nparam 1: 41\nparam 2: " + valueRedacted,
		wantReceived: "COM_STMT_EXECUTE " + usersByKey + "\nparam 1: 42\nparam 2: " + valueRedacted,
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

// renderedCommand bounds what it shows: at most maxRenderedParams values,
// each cut at maxRenderedValue bytes; a query attribute's value is masked,
// and a NULL reads as such.
func TestRenderedCommandBoundsAndMasks(t *testing.T) {
	var none redactedPlaces

	many := make([]mysql.Parameter, maxRenderedParams+6)
	for i := range many {
		many[i] = mysql.Parameter{Type: 0xfd, Value: fmt.Sprintf("v%d", i)}
	}
	got := none.renderedCommand("COM_STMT_EXECUTE", "INSERT INTO t VALUES (?)", many)
	lines := strings.Split(got, "\n")
	require.Len(t, lines, 1+maxRenderedParams+1, "the statement, the values shown, and the count of the rest")
	assert.Equal(t, "COM_STMT_EXECUTE INSERT INTO t VALUES (?)", lines[0])
	assert.Equal(t, fmt.Sprintf("param %d: v%d", maxRenderedParams, maxRenderedParams-1), lines[maxRenderedParams])
	assert.Equal(t, "(6 more params)", lines[len(lines)-1])

	long := strings.Repeat("x", 4*maxRenderedValue)
	got = none.renderedCommand("COM_STMT_EXECUTE", "SELECT ?", []mysql.Parameter{{Value: long}})
	assert.LessOrEqual(t, len(strings.TrimPrefix(strings.Split(got, "\n")[1], "param 1: ")), maxRenderedValue)

	got = none.renderedCommand("COM_STMT_EXECUTE", "SELECT ?", []mysql.Parameter{
		{Value: nil},
		{Name: "traceparent", Value: "00-secret-01"},
	})
	assert.Equal(t, "COM_STMT_EXECUTE SELECT ?\nparam 1: <nil>\nattribute traceparent: "+maskedAttributeValue, got)

	assert.Empty(t, none.renderedCommand("COM_STMT_SEND_LONG_DATA", "", nil), "nothing to show")
	assert.Empty(t, recordedCommand(nil, "SELECT 1", "COM_QUERY", none), "no mock")
}
