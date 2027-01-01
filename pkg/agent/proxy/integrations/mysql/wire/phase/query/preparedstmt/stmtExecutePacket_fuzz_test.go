package preparedstmt

import (
	"context"
	"encoding/binary"
	"testing"

	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// fuzzStmtExecuteMax bounds a COM_STMT_EXECUTE body. The decoder already
// rejects a parameter count the remaining bytes cannot hold; the cap keeps a
// fuzz input from spending the run on a multi-megabyte packet.
const fuzzStmtExecuteMax = 8 << 10

// FuzzDecodeStmtExecute: no COM_STMT_EXECUTE body panics the decoder. The
// seeds are a bound INT+string execute, the same execute reusing those
// types, a CLIENT_QUERY_ATTRIBUTES execute, and a packet shorter than the
// header. go test runs the seeds; go test -fuzz explores from them. A
// prepared statement is supplied for some inputs so the parameter path
// runs, and withheld for others so a missing statement id returns an error.
//
// nparams and types are separate fuzz arguments, not bytes of the packet:
// the packet's own bytes at those offsets are the NULL bitmap and the
// new_params_bind_flag, so reading the count or the bound types out of
// data would only ever exercise the zero-parameter path. types carries
// the Type/unsigned pairs of the statement's last bound execute, as
// DecodeStmtExecute's boundTypes argument.
func FuzzDecodeStmtExecute(f *testing.F) {
	boundTypes := []byte{byte(mysql.FieldTypeLong), 0, byte(mysql.FieldTypeVarString), 0}
	f.Add(executeIntString(7, true, 1001, "item-1"), uint32(0), true, false, uint8(2), boundTypes)
	f.Add(executeIntString(7, false, 1002, "item-2"), uint32(mysql.CLIENT_QUERY_ATTRIBUTES), true, true, uint8(2), boundTypes)
	f.Add(executeWithQueryAttrs(7, 1003, "item-3"), uint32(mysql.CLIENT_QUERY_ATTRIBUTES), true, false, uint8(2), boundTypes)
	f.Add([]byte{mysql.COM_STMT_EXECUTE}, uint32(0), false, false, uint8(0), []byte{})
	f.Fuzz(func(t *testing.T, data []byte, caps uint32, provideStmt bool, markLong bool, nparams uint8, types []byte) {
		if len(data) > fuzzStmtExecuteMax {
			return
		}
		var prepared map[uint32]*mysql.StmtPrepareOkPacket
		if provideStmt && len(data) >= 5 {
			prepared = map[uint32]*mysql.StmtPrepareOkPacket{
				binary.LittleEndian.Uint32(data[1:5]): {NumParams: uint16(nparams)},
			}
		}
		var bound []mysql.Parameter
		for i := 0; i+1 < len(types) && len(bound) < 256; i += 2 {
			bound = append(bound, mysql.Parameter{
				Type:     uint16(types[i]),
				Unsigned: types[i+1]&0x80 != 0,
			})
		}
		var long map[uint16]bool
		if markLong {
			long = map[uint16]bool{0: true}
		}
		p, err := DecodeStmtExecute(context.Background(), zap.NewNop(), data, prepared, caps, long, bound)
		if err != nil {
			return
		}
		if p == nil {
			t.Fatalf("nil packet for %x", data)
		}
		if p.ParameterCount < 0 || (p.ParameterCount > 0 && len(p.Parameters) != p.ParameterCount) {
			t.Fatalf("packet %x decoded %+v", data, p)
		}
		if p.ParameterCount > 0 && len(p.NullBitmap) != (p.ParameterCount+7)/8 {
			t.Fatalf("packet %x null bitmap %d for count %d", data, len(p.NullBitmap), p.ParameterCount)
		}
	})
}

// executeWithQueryAttrs is a COM_STMT_EXECUTE of stmtID binding an INT
// (LONG) and a VAR_STRING on the CLIENT_QUERY_ATTRIBUTES path: the
// PARAMETER_COUNT_AVAILABLE flag is set, a length-encoded parameter count
// follows the iteration count, and each type is followed by a (here empty)
// length-encoded parameter name.
func executeWithQueryAttrs(stmtID uint32, n int32, s string) []byte {
	p := []byte{mysql.COM_STMT_EXECUTE}
	p = binary.LittleEndian.AppendUint32(p, stmtID)
	p = append(p, mysql.PARAMETER_COUNT_AVAILABLE)
	p = binary.LittleEndian.AppendUint32(p, 1) // iteration count
	p = append(p, 2)                           // length-encoded parameter count
	p = append(p, 0x00)                        // NULL bitmap: no NULL
	p = append(p, 0x01)                        // new_params_bind_flag
	p = append(p, byte(mysql.FieldTypeLong), 0x00, 0x00)
	p = append(p, byte(mysql.FieldTypeVarString), 0x00, 0x00)
	p = binary.LittleEndian.AppendUint32(p, uint32(n))
	return append(append(p, byte(len(s))), s...)
}
