package wire

import (
	"slices"

	"go.keploy.io/server/v3/pkg/models/mysql"
)

// LastStatement is the statement ID -1. A MariaDB server reads it as the
// statement the connection prepared last, so a client can send a statement's
// COM_STMT_EXECUTE behind its COM_STMT_PREPARE, before it knows the ID.
const LastStatement uint32 = 0xffffffff

// StatementID is the statement a command that names id names: the one the
// connection prepared last for LastStatement, id itself for any other, and for
// LastStatement when there is no such statement or the server is no MariaDB
// server (its greeting sets CLIENT_MYSQL), to which -1 is an unknown ID.
func (d *DecodeContext) StatementID(id uint32) uint32 {
	if id == LastStatement && d.lastStmt != nil && d.ServerCaps&mysql.CLIENT_MYSQL == 0 {
		return *d.lastStmt
	}
	return id
}

// Prepared notes id as the statement the connection prepared last. The
// definitions known for an earlier statement of that ID are not its.
func (d *DecodeContext) Prepared(id uint32) {
	d.lastStmt = &id
	delete(d.stmtColumns, id)
}

// ForgetLastStatement leaves the connection with no statement prepared last: at
// a COM_STMT_PREPARE, until its answer names one (a refused PREPARE takes the
// one before it away too), at the last statement's COM_STMT_CLOSE, and at a
// COM_RESET_CONNECTION or COM_CHANGE_USER. A COM_STMT_RESET keeps it.
func (d *DecodeContext) ForgetLastStatement() { d.lastStmt = nil }

// closed forgets a statement its COM_STMT_CLOSE closed.
func (d *DecodeContext) closed(id uint32) {
	if d.lastStmt != nil && *d.lastStmt == id {
		d.lastStmt = nil
	}
	delete(d.stmtColumns, id)
}

// RememberColumns keeps cols as the column definitions the server sent last
// for statement id: those a later answer to it that leaves them out (MariaDB's
// metadata cache) means. It keeps copies. A COM_STMT_PREPARE's definitions are
// in its mock too, which is read elsewhere from the moment it is emitted.
func (d *DecodeContext) RememberColumns(id uint32, cols []*mysql.ColumnDefinition41) {
	if !d.MetadataFraming().MetadataFollows() {
		return
	}
	if d.stmtColumns == nil {
		d.stmtColumns = make(map[uint32][]*mysql.ColumnDefinition41)
	}
	d.stmtColumns[id] = numberedFrom(cols, 0)
}

// Columns returns copies of the definitions kept for statement id, numbered as
// an answer that carries them numbers them (from 2, behind its column count),
// and whether any are kept.
func (d *DecodeContext) Columns(id uint32) ([]*mysql.ColumnDefinition41, bool) {
	cols, ok := d.stmtColumns[id]
	return numberedFrom(cols, 2), ok
}

// ForgetColumns forgets the definitions kept for statement id: the server may
// have sent others in an answer that was not read to its end.
func (d *DecodeContext) ForgetColumns(id uint32) { delete(d.stmtColumns, id) }

// ForgetAllColumns is ForgetColumns for every statement.
func (d *DecodeContext) ForgetAllColumns() { clear(d.stmtColumns) }

func numberedFrom(cols []*mysql.ColumnDefinition41, first byte) []*mysql.ColumnDefinition41 {
	out := make([]*mysql.ColumnDefinition41, len(cols))
	for i, c := range cols {
		if c == nil {
			continue
		}
		cp := *c
		cp.Header.SequenceID = first + byte(i)
		cp.ExtendedMetadata = slices.Clone(c.ExtendedMetadata)
		cp.Filler = slices.Clone(c.Filler)
		out[i] = &cp
	}
	return out
}
