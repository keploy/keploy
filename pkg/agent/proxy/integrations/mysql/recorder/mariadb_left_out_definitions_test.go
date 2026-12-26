package recorder

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	connphase "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/conn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// lastStmtID is the statement ID -1: to a MariaDB server, the statement the
// connection prepared last.
const lastStmtID = 0xffffffff

// stmtConn is a connection that prepares and executes, as the recorder reads
// it: the login, then what a test sends.
type stmtConn struct {
	t       *testing.T
	h       *v2Harness
	leftOut *orphanSpans
	at      func() time.Time
	okEOF   bool // CLIENT_DEPRECATE_EOF
}

// loginToMariaDB starts a recording of a connection to MariaDB that negotiated
// its metadata cache, framed with EOF packets or, with okEOF, without.
func loginToMariaDB(t *testing.T, okEOF bool) *stmtConn {
	t.Helper()
	return loginTo(t, okEOF, 0, mariaDBExtCaps)
}

// loginTo is loginToMariaDB with the capability flags and the extended ones
// the server and the client send besides.
func loginTo(t *testing.T, okEOF bool, caps, ext uint32) *stmtConn {
	t.Helper()
	caps |= mariaDBLoginCaps
	if okEOF {
		caps |= mysql.CLIENT_DEPRECATE_EOF
	}
	h := newV2Harness(t)
	h.mocks = make(chan *models.Mock, 512)
	h.sess.Mocks = h.mocks
	c := &stmtConn{t: t, h: h, leftOut: &orphanSpans{}, okEOF: okEOF}
	h.sess.Orphans = c.leftOut
	tick := 0
	c.at = func() time.Time { tick++; return wireBase.Add(time.Duration(tick) * time.Millisecond) }
	greeting, err := connphase.EncodeHandshakeV10(context.Background(), zap.NewNop(), &mysql.HandshakeV10Packet{
		ProtocolVersion: 0x0a, ServerVersion: "11.8.10", ConnectionID: 42, AuthPluginData: make([]byte, 20),
		CapabilityFlags: caps, CharacterSet: 0x2d, StatusFlags: 0x02, MariaDBCapabilities: ext, AuthPluginName: string(mysql.Native),
	})
	if err != nil {
		t.Fatal(err)
	}
	login := &mysql.HandshakeResponse41Packet{CapabilityFlags: caps, MaxPacketSize: 1 << 24, CharacterSet: 0x2d,
		Username: "app", AuthResponse: make([]byte, 20), AuthPluginName: string(mysql.Native)}
	binary.LittleEndian.PutUint32(login.Filler[19:], ext)
	lb, err := connphase.EncodeHandshakeResponse41(context.Background(), zap.NewNop(), login)
	if err != nil {
		t.Fatal(err)
	}
	h.pushDest(wrapPacket(greeting, 0), c.at())
	h.pushClient(wrapPacket(lb, 1), c.at())
	h.pushDest(cannedOK(t, 2, caps), c.at())
	return c
}

func (c *stmtConn) send(cmd []byte)    { c.h.pushClient(wrapPacket(cmd, 0), c.at()) }
func (c *stmtConn) answer(p ...[]byte) { c.answerFrom(1, p...) }

// answerFrom is an answer whose first packet has sequence ID seq, sent at once.
func (c *stmtConn) answerFrom(seq int, payloads ...[]byte) {
	var b []byte
	for i, p := range payloads {
		b = append(b, wrapPacket(p, byte(seq+i))...)
	}
	c.h.pushDest(b, c.at())
}

// prepare sends a COM_STMT_PREPARE and the answer that gives it the ID id.
func (c *stmtConn) prepare(id uint32, query string, params int, cols ...[]byte) {
	c.send(append([]byte{mysql.COM_STMT_PREPARE}, query...))
	ok := binary.LittleEndian.AppendUint32([]byte{0x00}, id)
	ok = binary.LittleEndian.AppendUint16(ok, uint16(len(cols)))
	ok = binary.LittleEndian.AppendUint16(ok, uint16(params))
	p := [][]byte{append(ok, 0, 0, 0)}
	for range params {
		p = append(p, mariaDBColumn("?", []byte{0}, 0x3f, 0, byte(mysql.FieldTypeNULL)))
	}
	if params > 0 && !c.okEOF {
		p = append(p, eofPayload)
	}
	p = append(p, cols...)
	if len(cols) > 0 && !c.okEOF {
		p = append(p, eofPayload)
	}
	c.answer(p...)
}

// result is the answer to an EXECUTE: count columns, their definitions unless
// it leaves them out (none given), and its rows.
func (c *stmtConn) result(count int, cols [][]byte, rows ...[]byte) [][]byte {
	head := []byte{byte(count)}
	if count >= 0xfb {
		head = binary.LittleEndian.AppendUint16([]byte{0xfc}, uint16(count))
	}
	follow := byte(0)
	if len(cols) > 0 {
		follow = 1
	}
	p := append([][]byte{append(head, follow)}, cols...)
	if !c.okEOF {
		p = append(p, eofPayload)
	}
	p = append(p, rows...)
	if c.okEOF {
		return append(p, okEOFPayload)
	}
	return append(p, eofPayload)
}

// query sends a query the server answers OK. Two of them behind an exchange
// left out show that the recording went on: the second confirms the first.
func (c *stmtConn) query(q string) {
	c.send(append([]byte{mysql.COM_QUERY}, q...))
	c.answer([]byte{0x00, 0x00, 0x00, 0x02, 0x00, 0x00, 0x00})
}

// executeOf is a COM_STMT_EXECUTE of a statement with one parameter: v is an
// int32 or a string, and its type is sent with it.
func executeOf(id uint32, v any) []byte {
	p := binary.LittleEndian.AppendUint32([]byte{mysql.COM_STMT_EXECUTE}, id)
	p = append(p, 0, 1, 0, 0, 0, 0, 1)
	switch v := v.(type) {
	case int:
		return binary.LittleEndian.AppendUint32(append(p, byte(mysql.FieldTypeLong), 0), uint32(v))
	case string:
		return append(append(p, byte(mysql.FieldTypeVarString), 0), lenencStr(v)...)
	}
	panic(fmt.Sprintf("no type for %T", v))
}

// Definitions and rows of a result of one column v, whose type is its
// parameter's (SELECT ? AS v).
var (
	untypedColumn = mariaDBColumn("v", []byte{0}, 0x3f, 0, byte(mysql.FieldTypeNULL))
	intColumn     = mariaDBColumn("v", []byte{0}, 0x3f, 11, byte(mysql.FieldTypeLong))
	stringColumn  = mariaDBColumn("v", []byte{0}, 0x2d, 4, byte(mysql.FieldTypeVarString))
)

func intRow(n int) []byte { return binary.LittleEndian.AppendUint32([]byte{0, 0}, uint32(n)) }
func stringRow(s string) []byte {
	return append([]byte{0, 0}, lenencStr(s)...)
}

// recordedCommands says what was recorded after the login, one line a mock.
func recordedCommands(t *testing.T, mocks []*models.Mock) []string {
	t.Helper()
	var out []string
	for _, m := range mocks {
		if m.Name == "config" {
			continue
		}
		line := ""
		switch q := m.Spec.MySQLRequests[0].Message.(type) {
		case *mysql.QueryPacket:
			line = "QUERY " + q.Query
		case *mysql.StmtPreparePacket:
			line = "PREPARE"
		case *mysql.StmtExecutePacket:
			line = fmt.Sprintf("EXECUTE %d", q.StatementID)
		default:
			line = m.Spec.Metadata["requestOperation"]
		}
		if len(m.Spec.MySQLResponses) > 0 {
			switch r := m.Spec.MySQLResponses[0].Message.(type) {
			case *mysql.ERRPacket:
				line += fmt.Sprintf(": ERR %d", r.ErrorCode)
			case *mysql.BinaryProtocolResultSet:
				line += ":"
				for _, c := range r.Columns {
					line += fmt.Sprintf(" %s/%d", c.Name, c.Type)
				}
				for _, row := range r.Rows {
					for _, v := range row.Values {
						line += fmt.Sprintf(" %v", v.Value)
					}
				}
			}
		}
		out = append(out, line)
	}
	return out
}

// requireRecorded runs the recording and fails the test unless it recorded
// want after the login and left out n exchanges.
func (c *stmtConn) requireRecorded(n int, want ...string) []*models.Mock {
	c.t.Helper()
	mocks := recordAll(c.t, c.h)
	if got := recordedCommands(c.t, mocks); strings.Join(got, "\n") != strings.Join(want, "\n") {
		c.t.Errorf("recorded\n\t%s\nwant\n\t%s", strings.Join(got, "\n\t"), strings.Join(want, "\n\t"))
	}
	if got := c.leftOut.count(); got != n {
		c.t.Errorf("%d exchanges left out, want %d", got, n)
	}
	return mocks
}

// eachFraming runs a test on both of MariaDB's result-set framings.
func eachFraming(t *testing.T, f func(t *testing.T, c *stmtConn)) {
	for _, okEOF := range []bool{false, true} {
		t.Run(map[bool]string{false: "EOF packets", true: "CLIENT_DEPRECATE_EOF"}[okEOF], func(t *testing.T) {
			t.Parallel()
			f(t, loginToMariaDB(t, okEOF))
		})
	}
}

// An answer that leaves its column definitions out means the ones the server
// sent last, which need not be the PREPARE's, nor in an exchange that was
// recorded: the column of SELECT ? has the type of the parameter sent last.
func TestRecordV2_LeftOutDefinitionsAreTheOnesSentLast(t *testing.T) {
	t.Parallel()
	for _, k := range []struct {
		name    string
		between func(c *stmtConn) // after an EXECUTE with an int
		leftOut int
		want    []string // the last of these is an EXECUTE without definitions
	}{
		{"sent with an EXECUTE that is recorded", func(c *stmtConn) {
			c.send(executeOf(5, "x"))
			c.answer(c.result(1, [][]byte{stringColumn}, stringRow("x"))...)
		}, 0, []string{"EXECUTE 5: v/253 x", "EXECUTE 5: v/253 y"}},
		{"sent with an answer that ends with an ERR", func(c *stmtConn) {
			c.send(executeOf(5, "x"))
			p := c.result(1, [][]byte{stringColumn}, stringRow("x"))
			p[len(p)-1] = append([]byte{mysql.ERR, 0xda, 0x04}, "#21000Subquery returns more than 1 row"...)
			c.answer(p...)
		}, 1, []string{"EXECUTE 5: v/253 y"}},
		{"sent with an answer to an EXECUTE that does not decode", func(c *stmtConn) {
			decimal := executeOf(5, "1.5")
			decimal[12] = 246 // NEWDECIMAL, which the decoder does not know
			c.send(decimal)
			c.answer(c.result(1, [][]byte{stringColumn}, stringRow("1.5"))...)
		}, 1, []string{"EXECUTE 5: v/253 y"}},
	} {
		t.Run(k.name, func(t *testing.T) {
			eachFraming(t, func(t *testing.T, c *stmtConn) {
				c.prepare(5, "SELECT ? AS v", 1, untypedColumn)
				c.send(executeOf(5, 7))
				c.answer(c.result(1, [][]byte{intColumn}, intRow(7))...)
				k.between(c)
				c.send(executeOf(5, "y"))
				c.answer(c.result(1, nil, stringRow("y"))...)
				c.query("SELECT 1")
				c.query("SELECT 2")
				c.requireRecorded(k.leftOut, append(append([]string{"PREPARE", "EXECUTE 5: v/3 7"}, k.want...), "QUERY SELECT 1", "QUERY SELECT 2")...)
			})
		})
	}
}

// The server may have sent new definitions in an answer whose framing was
// lost. The ones known from before it are not used after it: the answer that
// leaves its definitions out is left out, and the recording goes on.
func TestRecordV2_DefinitionsAreNotKnownAfterAnAnswerThatWasLost(t *testing.T) {
	t.Parallel()
	eachFraming(t, func(t *testing.T, c *stmtConn) {
		c.prepare(5, "SELECT ? AS v", 1, untypedColumn)
		c.send(executeOf(5, 7))
		c.answer(c.result(1, [][]byte{intColumn}, intRow(7))...)
		c.send(executeOf(5, "x"))
		p := c.result(1, [][]byte{stringColumn}, stringRow("x"))
		c.answer(p[0])
		c.answerFrom(3, p[2:]...) // its second packet, the definition, is lost
		c.send(executeOf(5, "\x01\x02\x03"))
		c.answer(c.result(1, nil, stringRow("\x01\x02\x03"))...) // as many bytes as the row of an int
		c.query("SELECT 1")
		c.query("SELECT 2")
		c.requireRecorded(2, "PREPARE", "EXECUTE 5: v/3 7", "QUERY SELECT 1", "QUERY SELECT 2")
	})
}

// The capture that lost the end of an answer may have lost whole exchanges
// behind it: a PREPARE, after which the ID -1 names another statement, or an
// EXECUTE whose answer brought other definitions. An EXECUTE behind them is
// not recorded under the old statement, nor read by the old definitions.
func TestRecordV2_NothingIsKnownOfAStatementAfterALostCapture(t *testing.T) {
	t.Parallel()
	rows := func(c *stmtConn) [][]byte { return c.result(1, nil, stringRow("\x01\x02\x03")) } // as many bytes as the row of an int
	for _, k := range []struct {
		name   string
		id     uint32
		answer func(c *stmtConn) [][]byte
	}{
		{"a PREPARE of a SELECT was lost", lastStmtID, rows},
		{"a PREPARE of an INSERT was lost", lastStmtID, func(*stmtConn) [][]byte { return [][]byte{{0x00, 0x01, 0x00, 0x02, 0x00, 0x00, 0x00}} }},
		{"an EXECUTE with new definitions was lost", 5, rows},
	} {
		t.Run(k.name, func(t *testing.T) {
			eachFraming(t, func(t *testing.T, c *stmtConn) {
				c.prepare(5, "SELECT ? AS v", 1, untypedColumn)
				c.send(executeOf(5, 7))
				c.answer(c.result(1, [][]byte{intColumn}, intRow(7))...)
				c.send(append([]byte{mysql.COM_QUERY}, "SELECT v FROM t"...))
				p := c.result(1, [][]byte{stringColumn}, lenencStr("x"))
				c.answer(p[0])
				c.answerFrom(3, p[2:]...)
				// Lost here with the packet above: the exchange k names.
				c.send(executeOf(k.id, "\x01\x02\x03"))
				c.answer(k.answer(c)...)
				c.query("SELECT 1")
				c.query("SELECT 2")
				c.requireRecorded(2, "PREPARE", "EXECUTE 5: v/3 7", "QUERY SELECT 1", "QUERY SELECT 2")
			})
		})
	}
}

// An answer whose left-out definitions the recording does not hold still
// frames itself. It is left out alone, whatever ends it, and also when the
// client sent its next commands before reading it.
func TestRecordV2_AnAnswerWhoseDefinitionsAreNotKnownIsLeftOutAlone(t *testing.T) {
	t.Parallel()
	for _, k := range []struct {
		name    string
		prepare func(c *stmtConn) // nil: the recording did not see it prepared
		answer  func(c *stmtConn) [][]byte
	}{
		{"a statement prepared before the recording", nil, func(c *stmtConn) [][]byte {
			return c.result(1, nil, stringRow("a"), stringRow("b"))
		}},
		{"no rows", nil, func(c *stmtConn) [][]byte { return c.result(1, nil) }},
		{"an ERR after the first row", nil, func(c *stmtConn) [][]byte {
			p := c.result(1, nil, stringRow("a"))
			p[len(p)-1] = append([]byte{mysql.ERR, 0xda, 0x04}, "#21000Subquery returns more than 1 row"...)
			return p
		}},
		{"a cursor", nil, func(c *stmtConn) [][]byte {
			if c.okEOF {
				return [][]byte{{1, 0}, {0xfe, 0, 0, 0x42, 0, 0, 0}}
			}
			return [][]byte{{1, 0}, {0xfe, 0, 0, 0x42, 0}}
		}},
		{"more columns than the recording knows of", func(c *stmtConn) { c.prepare(5, "SELECT ? AS v", 1, untypedColumn) },
			func(c *stmtConn) [][]byte { return c.result(2, nil, append(stringRow("a"), lenencStr("b")...)) }},
		{"fewer columns than the recording knows of", func(c *stmtConn) { c.prepare(5, "SELECT ? AS v, 1", 1, untypedColumn, intColumn) },
			func(c *stmtConn) [][]byte { return c.result(1, nil, stringRow("a")) }},
	} {
		for _, pipelined := range []bool{false, true} {
			name := k.name
			if pipelined {
				name += ", pipelined"
			}
			t.Run(name, func(t *testing.T) {
				eachFraming(t, func(t *testing.T, c *stmtConn) {
					var want []string
					if k.prepare != nil {
						k.prepare(c)
						want = append(want, "PREPARE")
					}
					ok := []byte{0x00, 0x00, 0x00, 0x02, 0x00, 0x00, 0x00}
					c.send(executeOf(5, "a"))
					if pipelined {
						c.send(append([]byte{mysql.COM_QUERY}, "SELECT 1"...))
						c.answer(k.answer(c)...)
						c.answer(ok)
					} else {
						c.answer(k.answer(c)...)
						c.query("SELECT 1")
					}
					c.query("SELECT 2")
					c.requireRecorded(1, append(want, "QUERY SELECT 1", "QUERY SELECT 2")...)
				})
			})
		}
	}
}

// A COM_STMT_BULK_EXECUTE is answered as an EXECUTE is, and may bring new
// definitions or leave them out. It is left out alone, whether or not the
// client waits for its answer, and what comes after it is not recorded with
// definitions from before it.
func TestRecordV2_ABulkExecuteIsLeftOutAlone(t *testing.T) {
	t.Parallel()
	bulk := []byte{0xfa, 5, 0, 0, 0, 0x80, 0, byte(mysql.FieldTypeVarString), 0, 0, 1, 'a', 0, 1, 'b'}
	for _, k := range []struct {
		name   string
		answer func(c *stmtConn) [][]byte
		// after is what an EXECUTE without definitions behind it may be
		// recorded as.
		after string
	}{
		{"OK", func(*stmtConn) [][]byte { return [][]byte{{0x00, 2, 0, 0x02, 0, 0, 0}} }, "EXECUTE 5: v/3 7"},
		{"an ERR", func(*stmtConn) [][]byte {
			return [][]byte{append([]byte{mysql.ERR, 0x26, 0x04}, "#23000Duplicate entry"...)}
		}, "EXECUTE 5: v/3 7"},
		{"rows without definitions", func(c *stmtConn) [][]byte { return c.result(1, nil, intRow(1), intRow(2)) }, "EXECUTE 5: v/3 7"},
		{"rows with new definitions", func(c *stmtConn) [][]byte {
			return c.result(1, [][]byte{stringColumn}, stringRow("a"), stringRow("b"))
		}, "EXECUTE 5: v/253 \x01\x02\x03"},
	} {
		for _, pipelined := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, pipelined=%v", k.name, pipelined), func(t *testing.T) {
				eachFraming(t, func(t *testing.T, c *stmtConn) {
					c.prepare(5, "INSERT INTO t VALUES (?) RETURNING v", 1)
					c.send(executeOf(5, 1))
					c.answer(c.result(1, [][]byte{intColumn}, intRow(1))...)
					row := intRow(7)
					if strings.Contains(k.after, "253") {
						row = stringRow("\x01\x02\x03")
					}
					c.send(bulk)
					if pipelined {
						c.send(executeOf(5, 7))
						c.answer(k.answer(c)...)
					} else {
						c.answer(k.answer(c)...)
						c.send(executeOf(5, 7))
					}
					c.answer(c.result(1, nil, row)...)
					c.query("SELECT 1")
					c.query("SELECT 2")
					got := recordedCommands(t, recordAll(t, c.h))
					// A recorder may keep the definitions of a bulk's answer,
					// or forget the statement's at it: the EXECUTE behind it
					// is then recorded as it was answered, or left out.
					without := []string{"PREPARE", "EXECUTE 5: v/3 1", "QUERY SELECT 1", "QUERY SELECT 2"}
					with := []string{"PREPARE", "EXECUTE 5: v/3 1", k.after, "QUERY SELECT 1", "QUERY SELECT 2"}
					g, n := strings.Join(got, "\n"), c.leftOut.count()
					withOK := g == strings.Join(with, "\n") && n == 1
					withoutOK := g == strings.Join(without, "\n") && n == 2
					if !withOK && !withoutOK {
						t.Errorf("recorded\n\t%s\nand left out %d, want\n\t%s\nwith the bulk execute left out, or that EXECUTE too",
							strings.Join(got, "\n\t"), n, strings.Join(with, "\n\t"))
					}
				})
			})
		}
	}
}

// A mock is read by others from the moment it is emitted: the EXECUTEs of a
// statement do not change its PREPARE's mock, or each other's, whose
// definitions theirs are taken from. (With -race, a write is found even where
// it changes nothing.)
func TestRecordV2_AnEmittedMockIsNotChangedByLaterExecutes(t *testing.T) {
	t.Parallel()
	eachFraming(t, func(t *testing.T, c *stmtConn) {
		seq := make(chan []byte, 8)
		mocks := make(chan *models.Mock, 8)
		read := make(chan []*models.Mock)
		snapshot := func(m *models.Mock) []byte {
			b, err := json.Marshal([]any{m.Spec.MySQLRequests, m.Spec.MySQLResponses})
			if err != nil {
				t.Error(err)
			}
			return b
		}
		c.h.sess.Mocks = mocks
		go func() { // what the mocks are written to disk by
			var all []*models.Mock
			for m := range mocks {
				all = append(all, m)
				seq <- snapshot(m)
			}
			read <- all
		}()
		done := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			done <- recordV2NoPanic(t, ctx, c.h.logger, c.h.sess)
			close(mocks)
		}()
		next := func(what string) []byte {
			select {
			case b := <-seq:
				return b
			case <-time.After(10 * time.Second):
				t.Fatalf("no mock for %s", what)
				return nil
			}
		}
		emitted := [][]byte{next("the login")}
		c.prepare(5, "SELECT ? AS v, 1 AS n", 1, stringColumn, intColumn)
		emitted = append(emitted, next("the PREPARE"))
		row := binary.LittleEndian.AppendUint32(stringRow("a"), 1)
		for range 2 {
			c.send(executeOf(5, "a"))
			c.answer(c.result(2, nil, row)...)
			emitted = append(emitted, next("an EXECUTE"))
		}
		c.h.closeStreams()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		for i, m := range <-read {
			if now := snapshot(m); string(now) != string(emitted[i]) {
				t.Errorf("mock %d (%s) changed after it was emitted, from\n\t%s\nto\n\t%s", i, m.Spec.Metadata["requestOperation"], emitted[i], now)
			}
		}
		if string(emitted[2]) != string(emitted[3]) {
			t.Errorf("two EXECUTEs answered alike are recorded as\n\t%s\nand\n\t%s", emitted[2], emitted[3])
		}
	})
}

// An answer recorded with the definitions it left out is numbered as the
// server numbers one that carries them. The number is a byte, which wraps: in
// a result of 300 rows, and of 300 columns.
func TestRecordV2_AResultRecordedWithItsDefinitionsIsNumberedOn(t *testing.T) {
	t.Parallel()
	for _, k := range []struct{ cols, rows int }{{1, 1}, {2, 300}, {300, 2}, {255, 1}, {256, 1}} {
		t.Run(fmt.Sprintf("%d columns, %d rows", k.cols, k.rows), func(t *testing.T) {
			eachFraming(t, func(t *testing.T, c *stmtConn) {
				var cols, rows [][]byte
				row := make([]byte, 1+(k.cols+7+2)/8)
				for i := range k.cols {
					cols = append(cols, mariaDBColumn(fmt.Sprintf("c%d", i), []byte{0}, 0x3f, 11, byte(mysql.FieldTypeLong)))
					row = binary.LittleEndian.AppendUint32(row, uint32(i))
				}
				for range k.rows {
					rows = append(rows, row)
				}
				c.prepare(5, "SELECT * FROM t WHERE id > ?", 1, cols...)
				c.send(executeOf(5, 0))
				c.answer(c.result(k.cols, nil, rows...)...)
				executes := mocksOf(recordAll(t, c.h), "COM_STMT_EXECUTE")
				if len(executes) != 1 || c.leftOut.count() != 0 {
					t.Fatalf("recorded %d EXECUTEs and left out %d exchanges, want 1 and none", len(executes), c.leftOut.count())
				}
				resp := executes[0].Spec.MySQLResponses[0]
				rs, ok := resp.Message.(*mysql.BinaryProtocolResultSet)
				if !ok || len(rs.Columns) != k.cols || len(rs.Rows) != k.rows || rs.FinalResponse == nil {
					t.Fatalf("recorded %T, want a result of %d columns and %d rows", resp.Message, k.cols, k.rows)
				}
				seq := resp.Header.Header.SequenceID
				if seq != 1 {
					t.Errorf("the answer starts at sequence ID %d, want 1", seq)
				}
				follows := func(what string, got byte) {
					if seq++; got != seq {
						t.Fatalf("%s has sequence ID %d, want %d", what, got, seq)
					}
				}
				for i, col := range rs.Columns {
					follows(fmt.Sprintf("column %d", i), col.Header.SequenceID)
				}
				if c.okEOF != (len(rs.EOFAfterColumns) == 0) {
					t.Fatalf("recorded % x behind the columns", rs.EOFAfterColumns)
				}
				if !c.okEOF {
					follows("the EOF behind the columns", rs.EOFAfterColumns[3])
				}
				for i, r := range rs.Rows {
					follows(fmt.Sprintf("row %d", i), r.Header.SequenceID)
				}
				follows("the end", rs.FinalResponse.Data[3])
			})
		})
	}
}

// The ID -1 names no statement once the one prepared last is gone, and the
// server refuses it (ERR 1243). That EXECUTE is left out alone. It is not
// recorded as one of the statement -1 named before.
func TestRecordV2_TheIDMinusOneNamesNoStatement(t *testing.T) {
	t.Parallel()
	refused := func(code uint16, text string) []byte {
		return append(binary.LittleEndian.AppendUint16([]byte{mysql.ERR}, code), text...)
	}
	ok := []byte{0x00, 0x00, 0x00, 0x02, 0x00, 0x00, 0x00}
	for _, k := range []struct {
		name    string
		command []byte
		answer  []byte // nil for none
		want    string
	}{
		{"after a PREPARE the server refused", append([]byte{mysql.COM_STMT_PREPARE}, "SELECT nope"...), refused(1054, "#42S22Unknown column"), "PREPARE: ERR 1054"},
		{"after its CLOSE by its ID", []byte{mysql.COM_STMT_CLOSE, 5, 0, 0, 0}, nil, "COM_STMT_CLOSE"},
		{"after its CLOSE by -1", []byte{mysql.COM_STMT_CLOSE, 0xff, 0xff, 0xff, 0xff}, nil, "COM_STMT_CLOSE"},
		{"after a COM_RESET_CONNECTION", []byte{mysql.COM_RESET_CONNECTION}, ok, "COM_RESET_CONNECTION"},
		{"after a COM_CHANGE_USER", append([]byte{mysql.COM_CHANGE_USER}, "app\x00\x00demo\x00\x2d\x00"...), ok, "COM_CHANGE_USER"},
	} {
		t.Run(k.name, func(t *testing.T) {
			eachFraming(t, func(t *testing.T, c *stmtConn) {
				c.prepare(5, "SELECT ? AS v", 1, intColumn)
				c.send(executeOf(lastStmtID, 7))
				c.answer(c.result(1, nil, intRow(7))...)
				c.send(k.command)
				if k.answer != nil {
					c.answer(k.answer)
				}
				c.send(executeOf(lastStmtID, 8))
				c.answer(refused(1243, "#HY000Unknown prepared statement handler (4294967295) given to mysqld_stmt_execute"))
				c.query("SELECT 1")
				c.requireRecorded(1, "PREPARE", "EXECUTE 5: v/3 7", k.want, "QUERY SELECT 1")
			})
		})
	}
}

// -1 is an unknown statement ID to a MySQL server, which refuses it (ERR
// 1243): its exchange is not recorded as the last statement's.
func TestRecordV2_AMySQLServerHasNoLastStatement(t *testing.T) {
	t.Parallel()
	c := loginTo(t, true, mysql.CLIENT_MYSQL, 0)
	column := mariaDBColumn("v", nil, 0x3f, 11, byte(mysql.FieldTypeLong))
	c.send(append([]byte{mysql.COM_STMT_PREPARE}, "SELECT 1 AS v"...))
	c.answer([]byte{0, 5, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0}, column)
	noParams := func(id uint32) []byte {
		return append(binary.LittleEndian.AppendUint32([]byte{mysql.COM_STMT_EXECUTE}, id), 0, 1, 0, 0, 0)
	}
	c.send(noParams(lastStmtID))
	c.answer(append([]byte{mysql.ERR, 0xdb, 0x04}, "#HY000Unknown prepared statement handler (4294967295) given to mysql_stmt_precheck"...))
	c.send(noParams(5))
	c.answer([]byte{1}, column, intRow(1), okEOFPayload)
	c.query("SELECT 2")
	c.requireRecorded(1, "PREPARE", "EXECUTE 5: v/3 1", "QUERY SELECT 2")
}

// A command left out after a capture hook missed bytes clears the state of the
// statement it names, by the ID -1 too.
func TestClearSkippedCommandState_OfTheLastStatement(t *testing.T) {
	t.Parallel()
	for _, cmd := range [][]byte{executeOf(lastStmtID, 1), {mysql.COM_STMT_RESET, 0xff, 0xff, 0xff, 0xff}} {
		ctx, logger := context.Background(), zap.NewNop()
		decodeCtx := &wire.DecodeContext{Mode: models.MODE_RECORD, LastOp: wire.NewLastOpMap(), ServerGreetings: wire.NewGreetings(),
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, ServerCaps: mariaDBLoginCaps, ClientCaps: mariaDBLoginCaps}
		decodeCtx.ServerGreetings.Store(nil, &mysql.HandshakeV10Packet{CapabilityFlags: mariaDBLoginCaps})
		for i, p := range [][]byte{
			append([]byte{mysql.COM_STMT_PREPARE}, "SELECT ?"...),
			{0x00, 5, 0, 0, 0, 0, 0, 1, 0, 0, 0, 0},
			{mysql.COM_STMT_SEND_LONG_DATA, 5, 0, 0, 0, 0, 0, 'x'},
		} {
			if _, err := wire.DecodePayload(ctx, logger, wrapPacket(p, byte(i%2)), nil, decodeCtx); err != nil {
				t.Fatal(err)
			}
		}
		if !decodeCtx.LongDataParams[5][0] {
			t.Fatal("the statement's long data is not known")
		}
		clearSkippedCommandState(decodeCtx, nil, wrapPacket(cmd, 0))
		if decodeCtx.LongDataParams[5][0] {
			t.Errorf("the long data of the statement prepared last is kept after a skipped %s of the ID -1", mysql.CommandStatusToString(cmd[0]))
		}
	}
}
