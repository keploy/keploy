package replayer

import (
	"errors"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

func TestServedView_UnmodifiedLargeResultSetSkipsMarshal(t *testing.T) {
	const rows = 2000
	rowList := make([]*mysql.TextRow, rows)
	payload := strings.Repeat("abcdefghij0123456789", 5)
	for i := range rowList {
		rowList[i] = &mysql.TextRow{
			Values: []mysql.ColumnEntry{
				{Type: mysql.FieldTypeString, Name: "v", Value: payload},
			},
		}
	}
	reqPkt := mysql.PacketBundle{
		Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 18, SequenceID: 0}, Type: "COM_QUERY"},
		Message: &mysql.QueryPacket{Query: "SELECT v FROM big"},
	}
	respPkt := mysql.PacketBundle{
		Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 120, SequenceID: 1}, Type: "MySQLTextResultSet"},
		Message: &mysql.TextResultSet{
			Columns: []*mysql.ColumnDefinition41{{Name: "v", Type: byte(mysql.FieldTypeString)}},
			Rows:    rowList,
		},
	}
	m := &models.Mock{
		Name: "mysql-large",
		Kind: models.MySQL,
		Spec: models.MockSpec{
			MySQLRequests:  []mysql.Request{{PacketBundle: reqPkt}},
			MySQLResponses: []mysql.Response{{PacketBundle: respPkt}},
		},
	}

	// Exact serve-path shape from match.go:5480: responseCopy shares Header and
	// Message pointers with m.Spec.MySQLResponses[0].PacketBundle.
	responseCopy := &mysql.Response{PacketBundle: m.Spec.MySQLResponses[0].PacketBundle}
	written := &responseCopy.PacketBundle

	fn, key, asRec := servedView(m, &reqPkt, written)
	if !asRec || fn != nil || key != "" {
		t.Fatalf("servedView unmodified = (%v, %q, %v), want (nil, \"\", true)", fn != nil, key, asRec)
	}

	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_, _, ok := servedView(m, &reqPkt, written)
			if !ok {
				b.Fatal("expected asRecorded=true")
			}
		}
	})
	bytesPerOp := res.AllocedBytesPerOp()
	t.Logf("servedView large 2000-row resultset: %d B/op (%d allocs/op)", bytesPerOp, res.AllocsPerOp())
	if bytesPerOp > 32*1024 {
		t.Fatalf("servedView allocated %d B/op (> 32 KiB) for unmodified response -- expected pointer-identity fast path without json.Marshal", bytesPerOp)
	}

	// Modified answer must still fail closed (asRecorded=false, fn=nil).
	diffResp := mysql.PacketBundle{
		Header:  respPkt.Header,
		Message: &mysql.OKPacket{AffectedRows: 1},
	}
	if fn, key, asRec := servedView(m, &reqPkt, &diffResp); fn != nil || key != "" || asRec {
		t.Fatalf("servedView modified answer = (%v, %q, %v), want fail-closed (nil, \"\", false)", fn != nil, key, asRec)
	}

	// Renumbered COM_STMT_PREPARE answer must still report asRecorded=true.
	prepReq := mysql.PacketBundle{
		Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 10, SequenceID: 0}, Type: "COM_STMT_PREPARE"},
		Message: &mysql.StmtPreparePacket{Query: "SELECT ?"},
	}
	prepRecResp := mysql.PacketBundle{
		Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 12, SequenceID: 1}, Type: "COM_STMT_PREPARE_OK"},
		Message: &mysql.StmtPrepareOkPacket{StatementID: 1, NumColumns: 1, NumParams: 1},
	}
	prepWritten := mysql.PacketBundle{
		Header:  prepRecResp.Header,
		Message: &mysql.StmtPrepareOkPacket{StatementID: 99, NumColumns: 1, NumParams: 1},
	}
	prepMock := &models.Mock{
		Name: "mysql-prep",
		Kind: models.MySQL,
		Spec: models.MockSpec{
			MySQLRequests:  []mysql.Request{{PacketBundle: prepReq}},
			MySQLResponses: []mysql.Response{{PacketBundle: prepRecResp}},
		},
	}
	if fn, key, asRec := servedView(prepMock, &prepReq, &prepWritten); fn != nil || key != "" || !asRec {
		t.Fatalf("servedView renumbered prepare = (%v, %q, %v), want (nil, \"\", true)", fn != nil, key, asRec)
	}
}

func TestEnsureMySQLMockHydrated_FailClosed(t *testing.T) {
	wantPayload := strings.Repeat("mysql-serve-guard-", 200)
	fullResp := []mysql.Response{
		{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Type: "MySQLTextResultSet"},
				Message: &mysql.TextResultSet{
					Columns: []*mysql.ColumnDefinition41{{Name: "v", Type: byte(mysql.FieldTypeString)}},
					Rows: []*mysql.TextRow{
						{Values: []mysql.ColumnEntry{{Type: mysql.FieldTypeString, Name: "v", Value: wantPayload}}},
					},
				},
			},
		},
	}

	okMock := &models.Mock{Name: "mysql-spilled-ok", Kind: models.MySQL}
	okMock.SetResponsePayloadHydrator(func() (models.SpilledResponse, error) {
		return models.SpilledResponse{MySQL: fullResp}, nil
	})
	got, err := ensureMySQLMockHydrated(okMock)
	if err != nil {
		t.Fatalf("ensureMySQLMockHydrated(ok): %v", err)
	}
	if got == okMock || len(got.Spec.MySQLResponses) != 1 {
		t.Fatalf("expected hydrated ShallowCopy with 1 response, got same=%v len=%d", got == okMock, len(got.Spec.MySQLResponses))
	}
	rs, ok := got.Spec.MySQLResponses[0].Message.(*mysql.TextResultSet)
	if !ok || len(rs.Rows) != 1 || rs.Rows[0].Values[0].Value != wantPayload {
		t.Fatalf("hydrated payload mismatch")
	}
	if !okMock.HasSpilledResponse() || len(okMock.Spec.MySQLResponses) != 0 {
		t.Fatalf("ensureMySQLMockHydrated mutated original spilled mock")
	}

	// Failing hydrator must return an error (refuse), never an empty response.
	failMock := &models.Mock{Name: "mysql-spilled-fail", Kind: models.MySQL}
	boom := errors.New("disk read error")
	failMock.SetResponsePayloadHydrator(func() (models.SpilledResponse, error) {
		return models.SpilledResponse{}, boom
	})
	gotFail, err := ensureMySQLMockHydrated(failMock)
	if !errors.Is(err, boom) || gotFail != nil {
		t.Fatalf("ensureMySQLMockHydrated(fail) = (%v, %v), want (nil, wrapped %v)", gotFail, err, boom)
	}
}
