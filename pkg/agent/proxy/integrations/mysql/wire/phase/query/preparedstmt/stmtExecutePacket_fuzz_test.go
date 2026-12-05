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
// types, and a packet shorter than the header. go test runs the seeds;
// go test -fuzz explores from them. A prepared statement is supplied for
// some inputs so the parameter path runs, and withheld for others so a
// missing statement id returns an error.
func FuzzDecodeStmtExecute(f *testing.F) {
	f.Add(executeIntString(7, true, 1001, "item-1"), uint32(0), true, false)
	f.Add(executeIntString(7, false, 1002, "item-2"), uint32(mysql.CLIENT_QUERY_ATTRIBUTES), true, true)
	f.Add([]byte{mysql.COM_STMT_EXECUTE}, uint32(0), false, false)
	f.Fuzz(func(t *testing.T, data []byte, caps uint32, provideStmt bool, markLong bool) {
		if len(data) > fuzzStmtExecuteMax {
			return
		}
		var prepared map[uint32]*mysql.StmtPrepareOkPacket
		var bound []mysql.Parameter
		if provideStmt && len(data) >= 5 {
			id := binary.LittleEndian.Uint32(data[1:5])
			var nparams uint16
			if len(data) > 10 {
				nparams = uint16(data[10] % 16)
			}
			prepared = map[uint32]*mysql.StmtPrepareOkPacket{
				id: {StatementID: id, NumParams: nparams},
			}
			if nparams > 0 && len(data) > 12 {
				bound = []mysql.Parameter{{
					Type:     uint16(data[11]),
					Unsigned: data[12]&0x80 != 0,
				}}
			}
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
