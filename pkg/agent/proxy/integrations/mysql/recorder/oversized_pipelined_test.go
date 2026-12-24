package recorder

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

// pipelinedOnTheWire numbers a pipelined layout: every client byte (head,
// then the kit's commands) captured before any server byte (head's answers,
// then the kit's).
func pipelinedOnTheWire(client, server []byte) (c, d []fakeconn.Chunk) {
	seq := uint64(handshakeChunks)
	number := func(bufs [][]byte, dir fakeconn.Direction) []fakeconn.Chunk {
		out := make([]fakeconn.Chunk, len(bufs))
		for i, b := range bufs {
			seq++
			out[i] = fakeconn.Chunk{Dir: dir, ConnSeq: fakeconn.ConnSeqOf(seq), Bytes: b}
		}
		return out
	}
	c = number(chunked(client, 65536), fakeconn.FromClient)
	return c, number(chunked(server, 65536), fakeconn.FromDest)
}

func recordPipelined(t *testing.T, client, server []byte, lossless bool) recording {
	t.Helper()
	c, d := pipelinedOnTheWire(client, server)
	if !lossless {
		return recordChunks(t, c, d, true, 2*time.Minute)
	}
	return recordPushedWithSessionOpt(t, c, d, true, 2*time.Minute, true, nil, nil, "", func(s *supervisor.Session) { s.MarkLosslessRelay() })
}

func requireGoesOn(t *testing.T, rec recording, leftOut, mocks int) {
	t.Helper()
	if !rec.returned || rec.err != nil {
		t.Fatalf("RecordV2 returned=%v err=%.300v: the connection's recording must go on", rec.returned, rec.err)
	}
	if got, n := rec.leftOut.count(), rec.mgr.MocksLeftOut(); got != leftOut || n != int64(leftOut) {
		t.Fatalf("%d exchanges left out (%d counted), want %d", got, n, leftOut)
	}
	if got := queryMocks(rec.mocks); got != mocks {
		t.Fatalf("%d mocks recorded, want %d", got, mocks)
	}
}

// TestRecordV2_PipelinedLongDataOf16MiBOrMoreLeftOutAlone: a pipelined batch
// whose COM_STMT_SEND_LONG_DATA carries 17 MiB (MariaDB Connector/J sending
// a batch of large BLOBs) on a capture not proven lossless: that one command
// is left out, as main leaves it out, and every other exchange is recorded.
// Queued behind the held responses it tripped the hold's byte bound and
// stopped the connection's recording. Behind a lossless relay it is recorded.
func TestRecordV2_PipelinedLongDataOf16MiBOrMoreLeftOutAlone(t *testing.T) {
	t.Parallel()
	xs := kitTraffic(t, []int{7}, false)
	col := columnPayload(t, &mysql.ColumnDefinition41{Catalog: "def", Name: "1", OrgName: "1", FixedLength: 0x0c, CharacterSet: 0x3f, ColumnLength: 1, Type: byte(mysql.FieldTypeLongLong)})
	selectCmd := cannedCOMQuery(t, 0, "SELECT 1")
	selectReply := bytes.Join(resultSet(false, [][]byte{col}, [][]byte{textRowPayload("1")}), nil)
	data := bytes.Repeat([]byte{0xAB}, 17<<20)
	payload := make([]byte, 7+len(data))
	payload[0] = mysql.COM_STMT_SEND_LONG_DATA
	binary.LittleEndian.PutUint32(payload[1:], 1)
	copy(payload[7:], data)
	longData := splitPacket(payload, 0)
	s := layOut(xs)
	client := append(append(append([]byte{}, selectCmd...), longData...), s.client...)
	server := append(append([]byte{}, selectReply...), s.server...)

	t.Run("not proven lossless", func(t *testing.T) {
		requireGoesOn(t, recordPipelined(t, client, server, false), 1, 1+len(xs))
	})
	t.Run("lossless relay", func(t *testing.T) {
		requireGoesOn(t, recordPipelined(t, client, server, true), 0, 2+len(xs))
	})
}

// TestRecordV2_PipelinedPrepareOf16MiBOrMoreLeftOutWithItsStatement: a
// pipelined PREPARE whose query text is 17 MiB, on a capture not proven
// lossless, alone fills the hold: it is left out, and its statement is
// forgotten with it, so its EXECUTE is left out too rather than recorded
// against a PREPARE the recording does not hold. Behind a lossless relay both
// are recorded.
func TestRecordV2_PipelinedPrepareOf16MiBOrMoreLeftOutWithItsStatement(t *testing.T) {
	t.Parallel()
	xs := kitTraffic(t, []int{7}, false)
	query := "SELECT '" + strings.Repeat("p", 17<<20) + "'"
	prepare := splitPacket(append([]byte{mysql.COM_STMT_PREPARE}, query...), 0)
	s := layOut(xs)
	client := append(append(append([]byte{}, prepare...), stmtExecuteCommand(0, 1)...), s.client...)
	server := append(append(append([]byte{}, prepareOkShort(2, 1)...), okResponseWithAffectedRows(1, 1)...), s.server...)

	t.Run("not proven lossless", func(t *testing.T) {
		rec := recordPipelined(t, client, server, false)
		requireGoesOn(t, rec, 2, len(xs))
		for _, m := range rec.mocks {
			if len(m.Spec.MySQLRequests) > 0 {
				if _, ok := m.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket); ok {
					t.Fatalf("recorded the EXECUTE of a statement whose PREPARE was left out (%s)", describe(m))
				}
			}
		}
	})
	t.Run("lossless relay", func(t *testing.T) {
		requireGoesOn(t, recordPipelined(t, client, server, true), 0, 2+len(xs))
	})
}
