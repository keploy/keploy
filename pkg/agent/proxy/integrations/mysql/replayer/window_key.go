package replayer

import (
	"context"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	// vitesslog must load before any vitess code logs: see that package.
	_ "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/vitesslog"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
	"vitess.io/vitess/go/vt/sqlparser"
)

const (
	winKeyQueryExact  = "Q\x00"
	winKeyQueryMask   = "QM\x00"
	winKeyQueryStruct = "QS\x00"
	winKeyExecExact   = "E\x00"
	winKeyExecMask    = "EM\x00"
	winKeyExecStruct  = "ES\x00"
)

func init() {
	integrations.RegisterWindowKeyExtractor(models.MySQL, extractMySQLWindowKeys)
	integrations.RegisterWindowIngestAccumulator(models.MySQL, func() integrations.WindowIngestAccumulator {
		return &mysqlPoolPlacesAccumulator{}
	})
}

type mysqlPoolPlacesAccumulator struct {
	sum placesSum
}

func (a *mysqlPoolPlacesAccumulator) Add(m *models.Mock) {
	a.sum.add(placesOf(m))
}

func (a *mysqlPoolPlacesAccumulator) Result() any {
	return a.sum.p
}

// extractMySQLWindowKeys classifies a MySQL mock for Pass-2 unfiltered disk
// windowing. Handshake, config, session, connection, PREPARE, CLOSE, RESET,
// utility commands, legacy-encoded packets, unnamed EXECUTEs, session-control
// statements, and @@var probes stay permanently pinned resident. Data COM_QUERY
// and named COM_STMT_EXECUTE mocks are indexed under {Q, QM, QS} / {E, EM, ES}
// matching matchQueryLive and matchStmtExecuteLive.
func extractMySQLWindowKeys(m *models.Mock) (windowKeys []string, pinned bool, protoFlags uint8) {
	if m == nil || len(m.Spec.MySQLRequests) == 0 {
		return nil, true, 0
	}
	if hasConfigTag(m) || m.TestModeInfo.Lifetime == models.LifetimeConnection {
		return nil, true, 0
	}
	if len(m.Spec.MySQLRequests) > 1 {
		return nil, true, 0
	}
	r := &m.Spec.MySQLRequests[0]
	if r.Header == nil {
		return nil, true, 0
	}
	switch r.Header.Type {
	case comQuery:
		qp, ok := r.Message.(*mysql.QueryPacket)
		if !ok || qp == nil {
			return nil, true, 0
		}
		if legacyRecordedQuery(qp) || isSessionControlStatement(qp.Query) || strings.Contains(qp.Query, "@@") {
			return nil, true, 0
		}
		if _, isSysVar := parseSingleSystemVarRead(qp.Query); isSysVar {
			return nil, true, 0
		}
		return mysqlQueryWindowKeys(qp.Query), false, 0

	case comStmtExecute:
		ep, ok := r.Message.(*mysql.StmtExecutePacket)
		if !ok || ep == nil || legacyRecorded(ep) {
			return nil, true, 0
		}
		q := r.StoredQuery()
		if q == "" {
			// Unnamed EXECUTE requires PREPARE correlation across pool; keep pinned.
			return nil, true, 0
		}
		return mysqlExecWindowKeys(q), false, 0

	default:
		// Handshake, COM_STMT_PREPARE, COM_STMT_CLOSE, COM_STMT_RESET,
		// COM_RESET_CONNECTION, COM_INIT_DB, COM_PING, COM_STATISTICS,
		// COM_DEBUG, COM_STMT_SEND_LONG_DATA, etc. stay pinned resident.
		return nil, true, 0
	}
}

func mysqlQueryWindowKeys(query string) []string {
	id := sqlStatementIdentity(query)
	if id == "" {
		return nil
	}
	keys := make([]string, 0, 3)
	keys = appendKey(keys, winKeyQueryExact+id)
	keys = appendKey(keys, winKeyQueryMask+maskSQLLiterals(id))
	if sqlparser.IsDML(id) {
		if sig, err := getQueryStructureCached(id); err == nil && sig != "" {
			keys = appendKey(keys, winKeyQueryStruct+sig)
		}
	}
	return keys
}

func mysqlExecWindowKeys(query string) []string {
	id := sqlStatementIdentity(query)
	if id == "" {
		return nil
	}
	keys := make([]string, 0, 3)
	keys = appendKey(keys, winKeyExecExact+foldKey(id))
	keys = appendKey(keys, winKeyExecMask+foldKey(maskSQLLiterals(id)))
	if sqlparser.IsDML(id) {
		if sig, err := getQueryStructureCached(id); err == nil && sig != "" {
			keys = appendKey(keys, winKeyExecStruct+sig)
		}
	}
	return keys
}

// liveMySQLWindowKeys computes the window backstop keys for a live MySQL
// command (COM_QUERY or COM_STMT_EXECUTE). Non-data commands and pinned classes
// return nil because their matching recordings are permanently resident.
func liveMySQLWindowKeys(req mysql.Request, decodeCtx *wire.DecodeContext) []string {
	if req.Header == nil {
		return nil
	}
	switch req.Header.Type {
	case comQuery:
		qp, ok := req.Message.(*mysql.QueryPacket)
		if !ok || qp == nil || readsLegacy(qp) || isSessionControlStatement(qp.Query) || strings.Contains(qp.Query, "@@") {
			return nil
		}
		if _, isSysVar := parseSingleSystemVarRead(qp.Query); isSysVar {
			return nil
		}
		return mysqlQueryWindowKeys(qp.Query)

	case comStmtExecute:
		ep, ok := req.Message.(*mysql.StmtExecutePacket)
		if !ok || ep == nil || decodeCtx == nil || decodeCtx.StmtIDToQuery == nil {
			return nil
		}
		q := strings.TrimSpace(decodeCtx.StmtIDToQuery[ep.StatementID])
		if q == "" {
			return nil
		}
		return mysqlExecWindowKeys(q)
	}
	return nil
}

// MatchQueryForReplayDiff drives MySQL's real command matcher against mockDb
// for cross-package end-to-end replay differential tests (§6.1).
func MatchQueryForReplayDiff(ctx context.Context, sql string, db integrations.MockMemDb) (bool, string, string, error) {
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sql) + 1)}, Type: comQuery},
			Message: &mysql.QueryPacket{Query: sql},
		},
	}
	resp, ok, miss, err := matchCommand(ctx, zap.NewNop(), req, db, &wire.DecodeContext{}, nil, nil)
	name := ""
	if resp != nil {
		name = resp.Payload
	}
	missText := ""
	if miss != nil {
		missText = "miss"
	}
	return ok, name, missText, err
}
