package replayer

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/query/rowscols"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.uber.org/zap"
	yamlLib "gopkg.in/yaml.v3"
)

// mariaDBFraming is how a connection that negotiated both of MariaDB's
// result-set metadata extensions is framed.
const mariaDBFraming = mysql.FramingExtendedMetadata | mysql.FramingMetadataFollows

// lastStatement is the statement ID -1 of a COM_STMT_EXECUTE: the statement
// the connection prepared last.
var lastStatement = []byte{0xff, 0xff, 0xff, 0xff}

// comStmtBulkExecute is MariaDB's COM_STMT_BULK_EXECUTE.
const comStmtBulkExecute = 0xfa

// serverPrepared is MariaDB Connector/J's connection with server-side
// prepared statements to MariaDB 11.8, as captured, with what a row changes:
//   - byID: every EXECUTE names its statement by the ID the server gave it;
//   - withDefinitions: the server sends the column definitions with every
//     result, as it does to a client it did not send them to before.
func serverPrepared(t *testing.T, byID, withDefinitions bool) []capturedPacket {
	t.Helper()
	conv := readCapture(t, "testdata/mariadb-11.8-connector-j-server-prepared.txt")
	var stmtID []byte
	var definitions [][]byte
	var out []capturedPacket
	shift := byte(0)
	for i, p := range conv {
		b := bytes.Clone(p.bytes)
		switch {
		case !p.fromServer:
			shift = 0
			if byID && b[4] == mysql.COM_STMT_EXECUTE && bytes.Equal(b[5:9], lastStatement) {
				copy(b[5:9], stmtID)
			}
		case len(b) == 16 && b[4] == mysql.OK && conv[i-1].bytes[4] == mysql.COM_STMT_PREPARE:
			stmtID = b[5:9]
			// One parameter and two columns: the definitions the server
			// sends once, with the PREPARE's answer. The EXECUTE was sent
			// before the client read them.
			for _, d := range conv[i+3 : i+5] {
				definitions = append(definitions, bytes.Clone(d.bytes))
			}
		case withDefinitions && len(b) == 6 && b[3] == 1 && b[4] == 2 && b[5] == 0:
			b[5] = 1
			out = append(out, capturedPacket{fromServer: true, bytes: b})
			for n, d := range definitions {
				d = bytes.Clone(d)
				d[3] = byte(2 + n)
				out = append(out, capturedPacket{fromServer: true, bytes: d})
			}
			shift = byte(len(definitions))
			continue
		default:
			b[3] += shift
		}
		out = append(out, capturedPacket{fromServer: p.fromServer, bytes: b})
	}
	if stmtID == nil || len(definitions) != 2 {
		t.Fatal("the capture holds no PREPARE with two columns")
	}
	return out
}

// executed is what an EXECUTE's recorded exchange, or its replayed answer,
// says: its columns and its rows.
type executed struct {
	columns []string
	rows    []string
}

func (e executed) String() string { return fmt.Sprintf("%v %v", e.columns, e.rows) }

func executedOf(rs *mysql.BinaryProtocolResultSet) executed {
	var e executed
	for _, c := range rs.Columns {
		e.columns = append(e.columns, c.Name)
	}
	for _, r := range rs.Rows {
		var v []string
		for _, c := range r.Values {
			v = append(v, fmt.Sprint(c.Value))
		}
		e.rows = append(e.rows, strings.Join(v, "|"))
	}
	return e
}

// wantExecuted are the three results of the capture.
var wantExecuted = []string{"[id name] [1|a]", "[id name] [2|b]", "[id name] [3|c]"}

// A MariaDB server sends a prepared statement's column definitions once, and
// leaves them out of each result whose columns did not change since; a client
// may name the statement it prepared last by the ID -1, before it knows the
// ID. Each EXECUTE is recorded all the same, on its own statement and with its
// columns.
func TestRecordV2_AMariaDBServerPreparedStatementIsRecorded(t *testing.T) {
	for _, c := range []struct {
		name                  string
		byID, withDefinitions bool
	}{
		{"as captured", false, false},
		{"named by its ID, its definitions left out", true, false},
		{"named by -1, its definitions sent", false, true},
		{"named by its ID, its definitions sent", true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			var got []string
			prepares := 0
			for _, m := range recordCapture(t, serverPrepared(t, c.byID, c.withDefinitions)) {
				switch q := m.Spec.MySQLRequests[0].Message.(type) {
				case *mysql.StmtPreparePacket:
					prepares++
				case *mysql.StmtExecutePacket:
					rs, ok := m.Spec.MySQLResponses[0].Message.(*mysql.BinaryProtocolResultSet)
					if !ok {
						t.Fatalf("an EXECUTE recorded with a %T", m.Spec.MySQLResponses[0].Message)
					}
					got = append(got, executedOf(rs).String())
					if q.StatementID != 1 || len(q.Parameters) != 1 || fmt.Sprint(q.Parameters[0].Value) != fmt.Sprint(len(got)) {
						t.Errorf("EXECUTE %d recorded on statement %d with parameters %+v, want statement 1 with %d", len(got), q.StatementID, q.Parameters, len(got))
					}
				}
			}
			if prepares != 1 {
				t.Errorf("recorded %d PREPAREs, want 1", prepares)
			}
			if fmt.Sprint(got) != fmt.Sprint(wantExecuted) {
				t.Errorf("recorded the EXECUTEs %v, want %v", got, wantExecuted)
			}
		})
	}
}

// maybe starts a line of what a recording holds that it may do without.
const maybe = "maybe "

// recordedCommands says what was recorded after the login, one line a mock: the
// command, on the statement it is recorded on (#1 is the one prepared first)
// and with its parameters, and what it was answered.
func recordedCommands(t *testing.T, recorded []*models.Mock) []string {
	t.Helper()
	var out []string
	statements := map[uint32]string{}
	statement := func(id uint32) string {
		if s, ok := statements[id]; ok {
			return s
		}
		return fmt.Sprintf("#?%d", id)
	}
	for _, m := range recorded {
		if m.Name == "config" {
			continue
		}
		var answer any // none for a command the server does not answer
		if len(m.Spec.MySQLResponses) > 0 {
			answer = m.Spec.MySQLResponses[0].Message
		}
		var line string
		switch q := m.Spec.MySQLRequests[0].Message.(type) {
		case *mysql.QueryPacket:
			line = "QUERY " + q.Query
		case *mysql.StmtPreparePacket:
			line = "PREPARE " + q.Query
			if ok, isOK := answer.(*mysql.StmtPrepareOkPacket); isOK {
				statements[ok.StatementID] = fmt.Sprintf("#%d", len(statements)+1)
				line = fmt.Sprintf("PREPARE %s %s", statement(ok.StatementID), q.Query)
			}
		case *mysql.StmtExecutePacket:
			line = "EXECUTE " + statement(q.StatementID)
			for _, p := range q.Parameters {
				line += fmt.Sprintf(" (%v)", p.Value)
			}
		case *mysql.StmtSendLongDataPacket:
			line = "LONG DATA " + statement(q.StatementID)
		case *mysql.StmtResetPacket:
			line = "RESET " + statement(q.StatementID)
		case *mysql.StmtClosePacket:
			line = "CLOSE " + statement(q.StatementID)
		default:
			line = m.Spec.Metadata["requestOperation"]
		}
		switch r := answer.(type) {
		case *mysql.ERRPacket:
			line += fmt.Sprintf(": ERR %d", r.ErrorCode)
		case *mysql.BinaryProtocolResultSet:
			line += ": " + typedColumns(r.Columns) + strings.TrimPrefix(executedOf(r).String(), fmt.Sprint(executedOf(r).columns))
			if opened := len(r.EOFAfterColumns) == 9 && r.EOFAfterColumns[7]&0x40 != 0; opened || r.FinalResponse != nil && r.FinalResponse.Data[7]&0x40 != 0 {
				line += " in a cursor"
			}
		case *mysql.TextResultSet:
			line += ": " + typedColumns(r.Columns)
			for _, row := range r.Rows {
				line += fmt.Sprintf(" [%v]", row.Values[0].Value)
			}
		}
		out = append(out, line)
	}
	return out
}

// typedColumns are columns by name, type and length, as [id/3:11 name/253:560].
func typedColumns(cols []*mysql.ColumnDefinition41) string {
	var out []string
	for _, c := range cols {
		out = append(out, fmt.Sprintf("%s/%d:%d", c.Name, c.Type, c.ColumnLength))
	}
	return "[" + strings.Join(out, " ") + "]"
}

// requireRecordedCommands fails the test unless recorded holds want after the
// login. A line of want that starts with maybe may be missing.
func requireRecordedCommands(t *testing.T, recorded []*models.Mock, lines []string) {
	t.Helper()
	got := recordedCommands(t, recorded)
	var want []string
	for _, line := range lines {
		line, optional := strings.CutPrefix(line, maybe)
		if !optional || len(want) < len(got) && got[len(want)] == line {
			want = append(want, line)
		}
	}
	for i := range max(len(got), len(want)) {
		g, w := "nothing", "nothing"
		if i < len(got) {
			g = got[i]
		}
		if i < len(want) {
			w = want[i]
		}
		if g != w {
			t.Errorf("command %d recorded is\n\t%s\nwant\n\t%s\nall:\n\t%s", i+1, g, w, strings.Join(got, "\n\t"))
			return
		}
	}
}

// MariaDB's Node.js connector names a statement it has just prepared by -1 with
// its default settings, and goes on using the connection after a PREPARE the
// server refuses, whose EXECUTE is refused too. Every result the application
// got is recorded, those after the refused statement included. The refused
// EXECUTE executed no statement: it is not recorded as one of another.
func TestRecordV2_AMariaDBNodeConnectorConnectionIsRecorded(t *testing.T) {
	requireRecordedCommands(t, recordCapture(t, readCapture(t, "testdata/mariadb-11.8-node-connector.txt")), []string{
		"PREPARE #1 SELECT id, name FROM demo.t WHERE id = ?",
		"EXECUTE #1 (1): [id/3:11 name/253:560] [1|a]",
		"EXECUTE #1 (2): [id/3:11 name/253:560] [2|b]",
		"QUERY SELECT name FROM demo.t WHERE id = 3: [name/253:560] [c]",
		"PREPARE SELECT nope FROM demo.t WHERE id = ?: ERR 1054",
		"PREPARE #2 SELECT name FROM demo.t WHERE id = ?",
		"EXECUTE #2 (4): [name/253:560] [d]",
		"COM_QUIT",
	})
}

// A connection that names its statements by the ID -1 in every command that
// names one, and is sent definitions again when they change, on both of
// MariaDB's result-set framings. Each command is recorded on the statement the
// server ran it on, with the definitions the server sent last for that
// statement. What is left out is left out alone: an EXECUTE of -1 the server
// refused for there was no such statement, a COM_STMT_BULK_EXECUTE, an answer
// that ends with an ERR, an EXECUTE with a DECIMAL and a CALL's several results.
func TestRecordV2_AMariaDBStatementNamedByTheIDMinusOneIsRecorded(t *testing.T) {
	const a, b, long = "[id/3:11 name/253:560]", "[v/253:4]", "SELECT ? AS v, (SELECT q.seq FROM seq_1_to_3 q WHERE q.seq <= ? AND s.seq = 3) AS e FROM seq_1_to_3 s"
	for _, capture := range []string{"mariadb-11.8-statements-eof.txt", "mariadb-11.8-statements-ok.txt"} {
		t.Run(capture, func(t *testing.T) {
			requireRecordedCommands(t, recordCapture(t, readCapture(t, "testdata/"+capture)), []string{
				"PREPARE #1 SELECT id, name FROM t WHERE id = ?",
				"EXECUTE #1 (1): " + a + " [1|a]",
				"EXECUTE #1 (2): " + a + " [2|b]",
				"PREPARE SELECT nope FROM t WHERE id = ?: ERR 1054",
				"EXECUTE #1 (3): " + a + " [3|c]",
				// The column has the type of the parameter.
				"PREPARE #2 SELECT ? AS v",
				"EXECUTE #2 (7): [v/3:11] [7]",
				"EXECUTE #2 (x): " + b + " [x]",
				"EXECUTE #2 (y): " + b + " [y]",
				"RESET #2",
				"EXECUTE #2 (z): " + b + " [z]",
				"LONG DATA #2",
				"EXECUTE #2 (<nil>): [v/253:16] [long]",
				"EXECUTE #1 (1): " + a + " [1|a]",
				"EXECUTE #2 (c): " + b + " [c]",
				"PREPARE #3 INSERT INTO w (n) VALUES (?)",
				"EXECUTE #3 (5)",
				"PREPARE #4 INSERT INTO w (n) VALUES (?) RETURNING n, 'r' AS r",
				"EXECUTE #4 (8): [n/3:11 r/253:4] [8|r]",
				// Behind a bulk execute: its answer is not recorded, and a
				// recorder may forget the statement's definitions at it.
				maybe + "EXECUTE #4 (11): [n/3:11 r/253:4] [11|r]",
				"QUERY ALTER TABLE w MODIFY n BIGINT",
				maybe + "EXECUTE #4 (14): [n/8:20 r/253:4] [14|r]",
				"QUERY ALTER TABLE w MODIFY n INT",
				// The definitions came with the answer that ended with an ERR.
				"PREPARE #5 " + long,
				"EXECUTE #5 (b) (1): [v/253:4 e/8:20] [b|<nil> b|<nil> b|1]",
				"EXECUTE #1 (2): " + a + " [] in a cursor",
				"EXECUTE #1 (3): " + a + " [] in a cursor",
				"EXECUTE #1 (2): " + a + " [2|b]",
				"EXECUTE #1 (1): " + a + " [1|a]",
				"EXECUTE #2 (s): " + b + " [s]",
				"EXECUTE #2 (t): " + b + " [t]",
				"QUERY SET NAMES latin1",
				"EXECUTE #1 (1): [id/3:11 name/253:140] [1|a]",
				"EXECUTE #1 (1): [id/3:11 name/253:140] [1|a]",
				"QUERY SET NAMES utf8mb4",
				"EXECUTE #1 (1): " + a + " [1|a]",
				"QUERY ALTER TABLE t MODIFY name VARCHAR(77)",
				"EXECUTE #1 (1): [id/3:11 name/253:308] [1|a]",
				"EXECUTE #1 (1): [id/3:11 name/253:308] [1|a]",
				"QUERY ALTER TABLE t MODIFY name VARCHAR(140)",
				"CLOSE #5",
				"EXECUTE #5 (b) (1): ERR 1243",
				"PREPARE #6 SELECT name FROM t WHERE id = ?",
				"CLOSE #3",
				"EXECUTE #6 (1): [name/253:560] [a]",
				"CLOSE #6",
				"RESET #?4294967295: ERR 1243",
				"PREPARE #7 SELECT name FROM t WHERE id = ?",
				"COM_RESET_CONNECTION",
				"EXECUTE #7 (1): ERR 1243",
				"PREPARE #8 SELECT name FROM t WHERE id = ?",
				"EXECUTE #8 (1): [name/253:560] [a]",
				"PREPARE #9 CALL two(?)",
				"COM_QUIT",
			})
		})
	}
}

// loaded is recorded as replay reads it: written to a mocks.yaml, read back.
func loaded(t *testing.T, recorded []*models.Mock) *fakeMockDb {
	t.Helper()
	var buf bytes.Buffer
	enc := yamlLib.NewEncoder(&buf)
	for _, m := range recorded {
		doc, err := mockdb.EncodeMock(m, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		if err := enc.Encode(doc); err != nil {
			t.Fatal(err)
		}
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	var docs []*yaml.NetworkTrafficDoc
	for dec := yamlLib.NewDecoder(&buf); ; {
		doc := &yaml.NetworkTrafficDoc{}
		if err := dec.Decode(doc); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		docs = append(docs, doc)
	}
	read, err := mockdb.DecodeMocks(docs, zap.NewNop())
	if err != nil || len(read) != len(recorded) {
		t.Fatalf("read back %d of the %d mocks recorded: %v", len(read), len(recorded), err)
	}
	db := &fakeMockDb{}
	for _, m := range read {
		m.DeriveLifetime()
		if m.TestModeInfo.Lifetime == models.LifetimePerTest {
			db.perTest = append(db.perTest, m)
		} else {
			db.session = append(db.session, m)
		}
	}
	return db
}

// readResult reads the answer to an EXECUTE as a client does: the column
// count and whether the definitions follow, the definitions if they do, the
// rows, and the OK that ends them, each packet's sequence ID the next one. A
// result that leaves its definitions out is read with cached, the columns the
// client has from before; a client that has none (nil) cannot read it.
func readResult(t *testing.T, c mysqlClient, cached []*mysql.ColumnDefinition41) executed {
	t.Helper()
	ctx, seq := context.Background(), byte(1)
	next := func() []byte {
		p := c.readWholePacket()
		if p[3] != seq {
			t.Fatalf("replay sent a packet with sequence ID %d, want %d: % x", p[3], seq, p)
		}
		seq++
		return p
	}
	head := next()
	if len(head) != 6 || head[4] == mysql.ERR || head[5] > 1 {
		t.Fatalf("replay answered the EXECUTE with % x, want a column count and its metadata-follows byte", head)
	}
	rs := &mysql.BinaryProtocolResultSet{Columns: cached}
	if head[5] == 1 {
		rs.Columns = nil
		for range int(head[4]) {
			col, _, err := rowscols.DecodeColumn(ctx, zap.NewNop(), next(), mariaDBFraming)
			if err != nil {
				t.Fatalf("a column definition replay sent does not decode: %v", err)
			}
			rs.Columns = append(rs.Columns, col)
		}
	} else if cached == nil {
		t.Fatal("replay left the column definitions out, and the client was never sent them")
	}
	for {
		p := next()
		if p[4] == mysql.EOF {
			return executedOf(rs)
		}
		row, _, err := rowscols.DecodeBinaryRow(ctx, zap.NewNop(), p, rs.Columns)
		if err != nil {
			t.Fatalf("a row replay sent does not decode: %v", err)
		}
		rs.Rows = append(rs.Rows, row)
	}
}

// A recorded result replays to its client whatever the server left out of it
// and whatever the client has cached: recorded without its column
// definitions, to a client that was never sent them, and recorded with them,
// to a client that has them from the PREPARE.
func TestReplay_AMariaDBServerPreparedStatementIsAnsweredWithItsColumns(t *testing.T) {
	for _, c := range []struct {
		name            string
		byID            bool // the replaying client names the statement by its ID
		withDefinitions bool // recorded with the definitions in every result
		cached          bool // the replaying client keeps the PREPARE's definitions
	}{
		{"recorded without definitions, a client that has them", false, false, true},
		{"recorded without definitions, a client that does not", false, false, false},
		{"recorded with definitions, a client that has them", false, true, true},
		{"recorded with definitions, a client that does not", false, true, false},
		{"named by its ID, recorded with definitions, a client that has them", true, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			conv := serverPrepared(t, c.byID, c.withDefinitions)
			client, done := replay(t, loaded(t, recordCapture(t, conv)))
			send := func(b []byte) {
				if err := client.c.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
					t.Fatal(err)
				}
				if _, err := client.c.Write(b); err != nil {
					t.Fatalf("the client's write: %v", err)
				}
			}
			client.readWholePacket() // the greeting
			var got []string
			var cached []*mysql.ColumnDefinition41
			for _, p := range conv {
				if p.fromServer {
					continue
				}
				switch {
				case p.bytes[3] != 0: // the login
					send(p.bytes)
					client.readWholePacket()
				case p.bytes[4] == mysql.COM_STMT_PREPARE:
					send(p.bytes)
					if ok := client.readWholePacket(); len(ok) != 16 || ok[4] != mysql.OK {
						t.Fatalf("replay answered the PREPARE with % x", ok)
					}
					var defs []*mysql.ColumnDefinition41
					for range 3 { // the parameter's definition and the columns'
						col, _, err := rowscols.DecodeColumn(context.Background(), zap.NewNop(), client.readWholePacket(), mariaDBFraming)
						if err != nil {
							t.Fatalf("a definition of the replayed PREPARE does not decode: %v", err)
						}
						defs = append(defs, col)
					}
					if c.cached {
						cached = defs[1:]
					}
				case p.bytes[4] == mysql.COM_STMT_EXECUTE:
					send(p.bytes)
					got = append(got, readResult(t, client, cached).String())
				case p.bytes[4] == mysql.COM_QUIT:
					send(p.bytes)
				case bytes.HasPrefix(p.bytes[5:], []byte("set ")):
					send(p.bytes)
					client.readWholePacket()
				}
			}
			_ = client.c.Close()
			<-done
			if fmt.Sprint(got) != fmt.Sprint(wantExecuted) {
				t.Errorf("replayed %v, want %v", got, wantExecuted)
			}
		})
	}
}

// statementClient reads a server's answers to a connection's commands as
// MariaDB's connectors do: a result that leaves its column definitions out is
// read with the ones the server sent last for its statement.
type statementClient struct {
	t      *testing.T
	next   func() []byte // the server's next packet
	okEOF  bool          // CLIENT_DEPRECATE_EOF
	last   uint32        // the statement prepared last
	cached map[uint32][]*mysql.ColumnDefinition41
}

// answer reads the answer to cmd, and says what it is. Each of its packets has
// the next sequence ID.
func (c *statementClient) answer(cmd []byte) string {
	c.t.Helper()
	switch cmd[4] {
	case mysql.COM_STMT_SEND_LONG_DATA, mysql.COM_STMT_CLOSE, mysql.COM_QUIT:
		return "nothing"
	}
	ctx, seq := context.Background(), byte(1)
	next := func() []byte {
		p := c.next()
		if p[3] != seq {
			c.t.Fatalf("the server sent a packet with sequence ID %d, want %d: % x", p[3], seq, p)
		}
		seq++
		return p
	}
	refusal := func(p []byte) string {
		return fmt.Sprintf("ERR %d %s", int(p[5])|int(p[6])<<8, p[8:13])
	}
	columns := func(n int) []*mysql.ColumnDefinition41 {
		cols := make([]*mysql.ColumnDefinition41, n)
		for i := range cols {
			col, _, err := rowscols.DecodeColumn(ctx, zap.NewNop(), next(), mariaDBFraming)
			if err != nil {
				c.t.Fatalf("a column definition the server sent does not decode: %v", err)
			}
			cols[i] = col
		}
		return cols
	}
	head := next()
	if head[4] == mysql.ERR {
		return refusal(head)
	}
	if head[4] == mysql.OK && cmd[4] != mysql.COM_STMT_PREPARE {
		return "OK"
	}
	if head[4] == mysql.OK {
		c.last = binary.LittleEndian.Uint32(head[5:])
		n := []int{int(binary.LittleEndian.Uint16(head[11:])), int(binary.LittleEndian.Uint16(head[9:]))} // parameters, columns
		var said []string
		for i := range n {
			c.cached[c.last] = columns(n[i])
			said = append(said, typedColumns(c.cached[c.last]))
			if n[i] > 0 && !c.okEOF && next()[4] != mysql.EOF {
				c.t.Fatal("the server sent no EOF behind the definitions")
			}
		}
		return "a statement of " + strings.Join(said, " ")
	}
	id := c.last
	if named := cmd[5:9]; !bytes.Equal(named, lastStatement) {
		id = binary.LittleEndian.Uint32(named)
	}
	n, follow := int(head[4]), head[5]
	if len(head) != 6 || follow > 1 || follow == 0 && len(c.cached[id]) != n {
		c.t.Fatalf("the server answered with % x, want a column count and its metadata-follows byte, 0 only for a client that has the %d definitions", head, n)
	}
	cols := c.cached[id]
	if follow == 1 {
		cols = columns(n)
		if cmd[4] == mysql.COM_STMT_EXECUTE {
			c.cached[id] = cols
		}
	}
	said := typedColumns(cols)
	if !c.okEOF {
		if eof := next(); eof[4] != mysql.EOF {
			c.t.Fatalf("the server sent % x where an EOF ends the definitions", eof)
		} else if eof[7]&0x40 != 0 {
			return said + " in a cursor"
		}
	}
	for {
		p := next()
		if p[4] == mysql.ERR {
			return said + " " + refusal(p)
		}
		if p[4] == mysql.EOF && len(p) < 4+9 {
			return said
		}
		if cmd[4] == mysql.COM_QUERY {
			said += fmt.Sprintf(" % x", p[4:])
			continue
		}
		row, _, err := rowscols.DecodeBinaryRow(ctx, zap.NewNop(), p, cols)
		if err != nil {
			c.t.Fatalf("a row the server sent does not decode: %v", err)
		}
		for _, v := range row.Values {
			said += fmt.Sprintf(" %v", v.Value)
		}
	}
}

// A client that sends an EXECUTE of the statement -1 behind each PREPARE, in one
// write, is answered in replay as it was by the server: also where the server
// refused the PREPARE. The EXECUTE behind that one is refused too, and the
// connection serves the commands after it.
func TestReplay_AStatementPreparedAndExecutedInOneWriteIsAnsweredAsTheServerDid(t *testing.T) {
	for _, capture := range []string{"mariadb-11.8-node-connector.txt", "mariadb-11.8-statements-eof.txt", "mariadb-11.8-statements-ok.txt"} {
		t.Run(capture, func(t *testing.T) {
			conv := readCapture(t, "testdata/"+capture)
			for i, p := range conv {
				if !p.fromServer && p.bytes[4] == comStmtBulkExecute { // not replayed, nor what comes after it
					conv = conv[:i]
					break
				}
			}
			client, done := replay(t, loaded(t, recordCapture(t, conv)))
			var sent []capturedPacket // by the server, not read yet
			for _, p := range conv {
				if p.fromServer {
					sent = append(sent, p)
				}
			}
			login := conv[1].bytes
			okEOF := binary.LittleEndian.Uint32(login[4:])&mysql.CLIENT_DEPRECATE_EOF != 0
			captured := &statementClient{t: t, okEOF: okEOF, cached: map[uint32][]*mysql.ColumnDefinition41{}, next: func() []byte {
				p := sent[0].bytes
				sent = sent[1:]
				return p
			}}
			replayed := &statementClient{t: t, okEOF: okEOF, cached: map[uint32][]*mysql.ColumnDefinition41{}, next: client.readWholePacket}
			ids := map[uint32]uint32{} // a statement's ID in the capture, and in the replay
			var written chan error
			finish := func() {
				if written == nil {
					return
				}
				if err := <-written; err != nil {
					t.Fatalf("the client's write: %v", err)
				}
			}
			executes, refused := 0, 0
			captured.next()
			replayed.next() // the greeting
			for i := 1; i < len(conv); {
				if conv[i].fromServer {
					i++
					continue
				}
				// Everything the client sent before the server's next packet.
				var commands [][]byte
				var write []byte
				for ; i < len(conv) && !conv[i].fromServer; i++ {
					cmd := conv[i].bytes
					commands = append(commands, cmd)
					cmd = bytes.Clone(cmd)
					if len(cmd) >= 9 {
						switch cmd[4] {
						case mysql.COM_STMT_EXECUTE, mysql.COM_STMT_CLOSE, mysql.COM_STMT_RESET, mysql.COM_STMT_SEND_LONG_DATA:
							if id, ok := ids[binary.LittleEndian.Uint32(cmd[5:])]; ok {
								binary.LittleEndian.PutUint32(cmd[5:], id)
							}
						}
					}
					write = append(write, cmd...)
				}
				finish()
				written = make(chan error, 1)
				go func(done chan<- error) {
					_ = client.c.SetWriteDeadline(time.Now().Add(10 * time.Second))
					_, err := client.c.Write(write)
					done <- err
				}(written)
				for _, cmd := range commands {
					if cmd[3] != 0 { // the login
						captured.next()
						if ok := replayed.next(); ok[4] != mysql.OK {
							t.Fatalf("replay answered the login with % x", ok)
						}
						continue
					}
					want, got := captured.answer(cmd), replayed.answer(cmd)
					if got != want {
						t.Fatalf("replay answered % x with\n\t%s\nthe server had answered\n\t%s", cmd[4:], got, want)
					}
					if cmd[4] == mysql.COM_STMT_PREPARE {
						ids[captured.last] = replayed.last
					}
					if cmd[4] == mysql.COM_STMT_EXECUTE {
						if executes++; strings.HasPrefix(want, "ERR 1243 ") {
							refused++
						}
					}
				}
			}
			finish()
			_ = client.c.Close()
			<-done
			if executes < 4 || refused != 1 {
				t.Errorf("the capture has %d EXECUTEs with %d refused for naming no statement, want 4 or more with 1", executes, refused)
			}
		})
	}
}
