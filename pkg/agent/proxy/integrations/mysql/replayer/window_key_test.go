package replayer

import (
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

func TestMySQLWindowKey_QueryAndNamedExecuteEvictableWhileLifecyclePinned(t *testing.T) {
	qMock := &models.Mock{
		Version: models.V1Beta1,
		Kind:    models.MySQL,
		Name:    "mysql-q1",
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "connID": "c1"},
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 10}, Type: comQuery},
					Message: &mysql.QueryPacket{Command: byte(mysql.COM_QUERY), Query: "SELECT id FROM shipments WHERE id = 1"},
				},
			}},
		},
	}
	qg, qok := integrations.WindowGroupKey(qMock)
	if !qok || qg == "" {
		t.Fatalf("expected COM_QUERY mock to have evictable window group, got (%q,%v)", qg, qok)
	}
	for _, k := range queryIndex.Keys(qMock) {
		kind, gotG, ok := integrations.WindowGroupForLookup(queryIndex, k)
		if !ok || kind != models.MySQL || gotG != qg {
			t.Fatalf("queryIndex key %q -> (%q,%q,%v), want (MySQL,%q,true)", k, kind, gotG, ok, qg)
		}
	}

	// Named COM_STMT_EXECUTE (with StoredQuery) is evictable and maps via executeIndex.
	execBundle := mysql.PacketBundle{
		Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 10}, Type: comStmtExecute},
		Message: &mysql.StmtExecutePacket{StatementID: 3},
	}
	execBundle.SetStoredQuery("SELECT * FROM shipments WHERE id = ?")
	eMock := &models.Mock{
		Version: models.V1Beta1,
		Kind:    models.MySQL,
		Name:    "mysql-e1",
		Spec: models.MockSpec{
			Metadata:      map[string]string{"type": "mocks", "connID": "c1"},
			MySQLRequests: []mysql.Request{{PacketBundle: execBundle}},
		},
	}
	eg, eok := integrations.WindowGroupKey(eMock)
	if !eok || eg == "" {
		t.Fatalf("expected named COM_STMT_EXECUTE mock to have evictable window group, got (%q,%v)", eg, eok)
	}
	for _, k := range executeIndex.Keys(eMock) {
		kind, gotG, ok := integrations.WindowGroupForLookup(executeIndex, k)
		if !ok || kind != models.MySQL || gotG != eg {
			t.Fatalf("executeIndex key %q -> (%q,%q,%v), want (MySQL,%q,true)", k, kind, gotG, ok, eg)
		}
	}

	// Unnamed COM_STMT_EXECUTE, COM_STMT_PREPARE, COM_STMT_CLOSE, and config mocks MUST stay pinned.
	unnamedExec := &models.Mock{
		Version: models.V1Beta1,
		Kind:    models.MySQL,
		Name:    "mysql-e-unnamed",
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "connID": "c1"},
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 10}, Type: comStmtExecute},
					Message: &mysql.StmtExecutePacket{StatementID: 3},
				},
			}},
		},
	}
	if _, ok := integrations.WindowGroupKey(unnamedExec); ok {
		t.Fatalf("unnamed COM_STMT_EXECUTE must stay pinned")
	}

	prepMock := &models.Mock{
		Version: models.V1Beta1,
		Kind:    models.MySQL,
		Name:    "mysql-prep",
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "connID": "c1"},
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 10}, Type: comStmtPrepare},
					Message: &mysql.StmtPreparePacket{Command: byte(mysql.COM_STMT_PREPARE), Query: "SELECT 1"},
				},
			}},
		},
	}
	if _, ok := integrations.WindowGroupKey(prepMock); ok {
		t.Fatalf("COM_STMT_PREPARE must stay pinned")
	}

	closeMock := &models.Mock{
		Version: models.V1Beta1,
		Kind:    models.MySQL,
		Name:    "mysql-close",
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "connID": "c1"},
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 5}, Type: comStmtClose},
					Message: &mysql.StmtClosePacket{StatementID: 3},
				},
			}},
		},
	}
	if _, ok := integrations.WindowGroupKey(closeMock); ok {
		t.Fatalf("COM_STMT_CLOSE must stay pinned")
	}
}
