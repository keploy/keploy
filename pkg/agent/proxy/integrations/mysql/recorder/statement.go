package recorder

import (
	"bytes"
	"context"
	"encoding/binary"

	mysqlUtils "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/utils"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// A command that names a prepared statement by its ID (COM_STMT_EXECUTE,
// COM_STMT_SEND_LONG_DATA, COM_STMT_RESET, COM_STMT_CLOSE) is recorded with
// the query the statement was prepared with on its connection
// (mysql.MetaQuery), so its mock is read without the COM_STMT_PREPARE's: a
// test set can lose that one (keploy #4810), and a statement the connection
// prepared before the recording began has none.
//
// The recorder reads a connection's packets in one goroutine with one
// decodeCtx, so decodeCtx.StmtIDToQuery is the connection's map of the
// statements it prepared, by ID.

// rememberPrepared notes the statement an exchange prepared: the query of the
// COM_STMT_PREPARE (cmd) under the ID its COM_STMT_PREPARE_OK (resp) gave it.
// Any other exchange notes nothing.
func rememberPrepared(decodeCtx *wire.DecodeContext, cmd, resp *mysql.PacketBundle) {
	if decodeCtx == nil || cmd == nil || resp == nil {
		return
	}
	stmtID, query, ok := mysql.Prepared(cmd.Message, resp.Message)
	if !ok {
		return
	}
	if decodeCtx.StmtIDToQuery == nil {
		decodeCtx.StmtIDToQuery = make(map[uint32]string)
	}
	decodeCtx.StmtIDToQuery[stmtID] = query
}

// stampStatementQuery records, on a command that names a prepared statement,
// the query the connection prepared that statement with, when it saw the
// statement prepared. A COM_STMT_CLOSE ends the statement, and its ID with it.
func stampStatementQuery(decodeCtx *wire.DecodeContext, cmd *mysql.PacketBundle) {
	if decodeCtx == nil || cmd == nil {
		return
	}
	stmtID, ok := mysql.StatementID(cmd.Message)
	if !ok {
		return
	}
	cmd.SetStoredQuery(decodeCtx.StmtIDToQuery[stmtID])
	if _, closes := cmd.Message.(*mysql.StmtClosePacket); closes {
		delete(decodeCtx.StmtIDToQuery, stmtID)
	}
}

// forgetPrepared forgets the statement sp named when its COM_STMT_PREPARE's
// exchange is left out (sp nil, a reply that is no COM_STMT_PREPARE_OK,
// forgets nothing). The wire decoder learns a statement from its
// COM_STMT_PREPARE_OK head, before the rest of the reply is read; kept, a
// later COM_STMT_EXECUTE of it would decode and be recorded, and it cannot
// replay without the PREPARE's mock. Forgotten, the statement is one the
// recording never saw prepared, as one prepared before the recording began
// is: its EXECUTE does not decode, so its exchange is left out with the test
// cases over it, and a command that names it is recorded without its query.
// A later PREPARE the server answers with the same ID makes it known again.
func forgetPrepared(decodeCtx *wire.DecodeContext, sp *mysql.StmtPrepareOkPacket) {
	if sp == nil {
		return
	}
	decodeCtx.ForgetColumns(sp.StatementID)
	delete(decodeCtx.PreparedStatements, sp.StatementID)
	delete(decodeCtx.StmtIDToQuery, sp.StatementID)
}

// statementOf is the statement a command names by its first field
// (COM_STMT_EXECUTE, COM_STMT_BULK_EXECUTE, COM_STMT_RESET), 0 for a command
// too short to name one.
func statementOf(decodeCtx *wire.DecodeContext, cmdBuf []byte) uint32 {
	if len(cmdBuf) < 9 {
		return 0
	}
	return decodeCtx.StatementID(binary.LittleEndian.Uint32(cmdBuf[5:9]))
}

// A MariaDB server sends a statement's column definitions with its
// COM_STMT_PREPARE's answer, and again with an EXECUTE's only when they changed
// (MARIADB_CLIENT_CACHE_METADATA): the byte after the column count says whether
// they follow. The recorder keeps the ones sent last, as the client does
// (DecodeContext.RememberColumns), and records an answer that leaves them out
// as one that carries them.

// columnsLeftOut returns the column count of an EXECUTE's answer that leaves
// its column definitions out (head is the answer's first packet).
func columnsLeftOut(decodeCtx *wire.DecodeContext, head []byte) (uint64, bool) {
	if !decodeCtx.MetadataFraming().MetadataFollows() || len(head) < 6 {
		return 0, false
	}
	switch head[4] {
	case mysql.OK, mysql.ERR, mysql.EOF, mysql.LocalInFile:
		return 0, false
	}
	count, isNull, n := mysqlUtils.ReadLengthEncodedInteger(head[4:])
	return count, !isNull && n > 0 && 4+n+1 == len(head) && head[4+n] == 0
}

// saysColumnsFollow is head, a column count that says its definitions do not
// follow, saying that they do.
func saysColumnsFollow(head []byte) []byte {
	head = bytes.Clone(head)
	head[len(head)-1] = 1
	return head
}

// putColumnsBack completes rs, read without its column definitions (which it
// has from an earlier answer), as the answer with them: the definitions are
// numbered right behind headSeq (the column-count packet's sequence ID), and
// every packet behind them is numbered on by their count, wrapping at 256.
func putColumnsBack(rs *mysql.BinaryProtocolResultSet, headSeq byte) {
	by := byte(len(rs.Columns))
	for i, col := range rs.Columns {
		if col != nil {
			col.Header.SequenceID = headSeq + 1 + byte(i)
		}
	}
	renumbered := func(packet []byte) []byte {
		if len(packet) < 4 {
			return packet
		}
		packet = bytes.Clone(packet)
		packet[3] += by
		return packet
	}
	rs.EOFAfterColumns = renumbered(rs.EOFAfterColumns)
	for _, row := range rs.Rows {
		row.Header.SequenceID += by
	}
	if rs.FinalResponse != nil {
		rs.FinalResponse.Data = renumbered(rs.FinalResponse.Data)
	}
}

// frameWithoutColumns reads the rest of an EXECUTE's answer whose column
// definitions the server left out and the recorder does not know, behind its
// column count, and reports the exchange as not recorded. Its rows cannot be
// read, but the answer frames itself, as a COM_STMT_FETCH's does
// (frameFetchReply): each binary row starts 0x00, and nothing else there does.
func frameWithoutColumns(ctx context.Context, logger *zap.Logger, sess *supervisor.Session, decodeCtx *wire.DecodeContext, seq *packetSeq) error {
	left := notRecorded("the %s response leaves out its column definitions (MariaDB's metadata cache), and the recording holds none for it", seq.what)
	eof, pending, err := afterDefinitions(ctx, logger, sess, decodeCtx, seq)
	if err != nil {
		return err
	}
	if opensCursor(eof) {
		return left
	}
	for {
		buf, err := nextPacket(ctx, logger, sess, seq, &pending, "row")
		if err != nil {
			return err
		}
		switch {
		case rowIsAnError(buf):
			return left
		case len(buf) > 4 && buf[4] == 0x00: // a row
		case fetchEnd(decodeCtx, buf):
			if terminatorMoreResults(buf) {
				return moreResults(ctx, logger, sess, decodeCtx, seq, seq.what)
			}
			return left
		default:
			return framingLostAt(logger, sess, "a packet in the %s response that is neither a row, its end nor an ERR", seq.what)
		}
	}
}
