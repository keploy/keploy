package replayer

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

func TestMySQL_BgWriteIndexKeepsSpilledResponse(t *testing.T) {
	okResp := []mysql.Response{{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{
				Header: &mysql.Header{PayloadLength: 7, SequenceID: 1},
				Type:   "OK",
			},
			Message: &mysql.OKPacket{
				Header:       mysql.OK,
				AffectedRows: 1,
				LastInsertID: 0,
				StatusFlags:  0x0002,
			},
		},
	}}
	m := &models.Mock{
		Name: "spilled-bg-call",
		Kind: models.MySQL,
		Spec: models.MockSpec{
			Metadata: map[string]string{"database": "shop", "type": "mocks"},
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{
						Header: &mysql.Header{PayloadLength: 32, SequenceID: 0},
						Type:   comQuery,
					},
					Message: &mysql.QueryPacket{
						Command: mysql.COM_QUERY,
						Query:   "CALL refresh_large_cache('bg-main')",
					},
				},
			}},
		},
	}
	m.SetResponsePayloadHydrator(func() (models.SpilledResponse, error) {
		return models.SpilledResponse{MySQL: okResp}, nil
	})
	if !m.HasSpilledResponse() || len(m.Spec.MySQLResponses) != 0 {
		t.Fatalf("precondition: want spilled mock with empty in-memory responses")
	}
	if _, ok := mysqlWriteShapeOfMock(m, nil); !ok {
		t.Fatalf("mysqlWriteShapeOfMock dropped background write whose response is spilled on disk")
	}
	if okp, ok := mysqlPureOKReceipt(m); !ok || okp == nil {
		t.Fatalf("mysqlPureOKReceipt failed to hydrate spilled OK response")
	}
}
