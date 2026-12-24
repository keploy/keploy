package replayer

import (
	"context"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func init() {
	models.RegisterRequestKeys(models.MySQL, mysqlColdCacheRequestKeysOfMock)
}

// mysqlColdCacheRequestKeysOfMock registers the request keys under which
// DiskMocks.RangeKeys indexes MySQL recordings for request-keyed
// ColdCacheReadPool lookups (matching mysqlColdCacheRequestKeys).
func mysqlColdCacheRequestKeysOfMock(m *models.Mock) []string {
	if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) != 1 {
		return nil
	}
	keys, _ := mysqlColdCacheRequestKeys(m.Spec.MySQLRequests[0], nil)
	return keys
}

// mysqlColdCacheRequestKeys builds request keys and a non-secret call shape
// for integrations.ColdCacheReadPool from a live read-only MySQL command.
func mysqlColdCacheRequestKeys(req mysql.Request, decodeCtx *wire.DecodeContext) (keys []string, callShape string) {
	if req.Header == nil {
		return nil, ""
	}
	switch req.Header.Type {
	case comQuery:
		qp, ok := req.Message.(*mysql.QueryPacket)
		if !ok || qp == nil {
			return nil, ""
		}
		id := sqlStatementIdentity(qp.Query)
		if id == "" {
			return nil, ""
		}
		return []string{queryIndexKey(id)}, sqlLogShape(qp.Query)
	case comStmtExecute:
		ep, ok := req.Message.(*mysql.StmtExecutePacket)
		if !ok || ep == nil {
			return nil, ""
		}
		var q string
		if decodeCtx != nil {
			q = decodeCtx.StmtIDToQuery[ep.StatementID]
		}
		if q == "" {
			q = req.StoredQuery()
		}
		id := sqlStatementIdentity(q)
		if id == "" {
			return nil, ""
		}
		return []string{keyExecute + foldKey(id)}, sqlLogShape(q)
	default:
		return nil, ""
	}
}

// mysqlColdCacheIdentityMatches enforces strict tenant/database/user isolation
// for cold-cache READ fallback (Contract Rule 3):
//   - If decodeCtx reports DatabaseUnknown, fail closed.
//   - If either side names a database, both must match case-insensitively.
//   - If candidate metadata names a database user ("user" or "username"), a
//     live connection without that exact recorded user is refused.
func mysqlColdCacheIdentityMatches(decodeCtx *wire.DecodeContext, cand *models.Mock) bool {
	if cand == nil {
		return false
	}
	// Reject candidate recordings taken inside an unknown database or open
	// transaction (recorded in Metadata by the MySQL recorder).
	if strings.EqualFold(strings.TrimSpace(cand.Spec.Metadata["databaseUnknown"]), "true") ||
		strings.EqualFold(strings.TrimSpace(cand.Spec.Metadata["inTx"]), "true") {
		return false
	}
	// S22 Rule 3: never cross-serve a recording carrying secret/regex or body
	// noise masks across tests (prevents masked auth/tenant confusion).
	if len(cand.Noise) > 0 || len(cand.Spec.ReqBodyNoise) > 0 {
		return false
	}
	liveDB := ""
	if decodeCtx != nil {
		if decodeCtx.DatabaseUnknown {
			return false
		}
		liveDB = strings.TrimSpace(decodeCtx.Database)
	}
	candDB := strings.TrimSpace(cand.Spec.Metadata["database"])
	if candDB != "" || liveDB != "" {
		if !strings.EqualFold(liveDB, candDB) {
			return false
		}
	}
	candPort := strings.TrimSpace(cand.Spec.Metadata["destPort"])
	livePort := ""
	if decodeCtx != nil {
		livePort = strings.TrimSpace(decodeCtx.DestPort)
	}
	if candPort != "" && livePort != "" && candPort != livePort {
		return false
	}
	candUser := strings.TrimSpace(cand.Spec.Metadata["user"])
	if candUser == "" {
		candUser = strings.TrimSpace(cand.Spec.Metadata["username"])
	}
	if candUser != "" {
		// DecodeContext does not carry a separate verified MySQL user field;
		// fail closed whenever a candidate is scoped to a specific user unless
		// live connection metadata explicitly proves the same user.
		liveUser := ""
		if decodeCtx != nil && decodeCtx.Bound != nil {
			liveUser = strings.TrimSpace(decodeCtx.Bound.Spec.Metadata["user"])
			if liveUser == "" {
				liveUser = strings.TrimSpace(decodeCtx.Bound.Spec.Metadata["username"])
			}
		}
		if liveUser == "" || liveUser != candUser {
			return false
		}
	}
	return true
}

// tryMySQLColdCacheRead attempts an exact-match, non-consuming cold-cache READ
// fallback via integrations.ColdCacheReadPool strictly AFTER primary matching
// and OwnRepeat checks. Enforces all four mandatory parser contract rules:
//  1. READ-only: strictly gated on !mysqlCommandIsWrite and !InTx.
//  2. Non-consuming & no mock retention across calls.
//  3. Database/user/tenant isolation (fail closed on mismatch or unknown DB).
//  4. Records hits via integrations.RecordColdCacheRead (notice + prune keep).
func tryMySQLColdCacheRead(
	ctx context.Context,
	logger *zap.Logger,
	req mysql.Request,
	mockDb integrations.MockMemDb,
	decodeCtx *wire.DecodeContext,
	noiseEngine *mocknoise.Engine,
	userBodyNoise map[string][]string,
	restaged func() bool,
) (*mysql.Response, bool) {
	if mockDb == nil || !integrations.ExactMatching(mockDb) || integrations.IsOutsideTest(mockDb) {
		return nil, false
	}
	if restaged != nil && restaged() {
		return nil, false
	}
	if decodeCtx != nil && (decodeCtx.InTx || decodeCtx.DatabaseUnknown) {
		return nil, false
	}
	if mysqlCommandIsWrite(req, decodeCtx) {
		return nil, false
	}
	keys, callShape := mysqlColdCacheRequestKeys(req, decodeCtx)
	if len(keys) == 0 {
		return nil, false
	}
	set, ok := integrations.ColdCacheReadPool(mockDb, models.MySQL, keys)
	if !ok || len(set.Candidates) == 0 {
		return nil, false
	}
	return matchMySQLColdCacheSet(ctx, logger, req, mockDb, decodeCtx, noiseEngine, userBodyNoise, set, callShape, restaged)
}

// matchMySQLColdCacheSet walks set in priority order (set.ForEachOrdered),
// loading each candidate lazily, enforcing READ-only + tenant/DB/user isolation
// + exact request equality, failing closed on any Load() error or restage, never
// consuming or retaining the loaded *models.Mock, and recording hits via
// integrations.RecordColdCacheRead.
func matchMySQLColdCacheSet(
	ctx context.Context,
	logger *zap.Logger,
	req mysql.Request,
	mockDb integrations.MockMemDb,
	decodeCtx *wire.DecodeContext,
	noiseEngine *mocknoise.Engine,
	userBodyNoise map[string][]string,
	set integrations.ColdCacheSet,
	callShape string,
	restaged func() bool,
) (*mysql.Response, bool) {
	if decodeCtx != nil && (decodeCtx.InTx || decodeCtx.DatabaseUnknown) {
		return nil, false
	}
	if mysqlCommandIsWrite(req, decodeCtx) {
		return nil, false
	}
	if req.Header == nil || len(set.Candidates) == 0 {
		return nil, false
	}

	var liveQueryObj liveQuery
	var liveExecObj liveExecStatement
	liveStatementParams := -1
	liveStmtQuery := ""
	switch req.Header.Type {
	case comQuery:
		qp, _ := req.Message.(*mysql.QueryPacket)
		if qp == nil {
			return nil, false
		}
		liveQueryObj = liveQuery{identity: sqlStatementIdentity(qp.Query)}
	case comStmtExecute:
		ep, _ := req.Message.(*mysql.StmtExecutePacket)
		if ep == nil {
			return nil, false
		}
		if decodeCtx != nil {
			if prep := decodeCtx.PreparedStatements[ep.StatementID]; prep != nil {
				liveStatementParams = int(prep.NumParams)
			}
			liveStmtQuery = strings.TrimSpace(decodeCtx.StmtIDToQuery[ep.StatementID])
		}
		if liveStmtQuery == "" {
			liveStmtQuery = strings.TrimSpace(req.StoredQuery())
		}
		liveExecObj = newLiveExecStatement(liveStmtQuery)
		if liveExecObj.identity == "" {
			return nil, false
		}
	default:
		return nil, false
	}

	// S22 cold-cache READ requires exact unmasked equality: do not pass user
	// body noise that could excuse tenant/auth predicates across tests.
	gate := newStrictGate(nil, logger, req.Header.Type, &req.PacketBundle, liveStatementParams, liveStmtQuery, nil)

	var (
		matchedResp *mysql.Response
		winner      integrations.ColdCacheCandidate
		found       bool
		loadFailed  bool
	)

	set.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
		if (ctx != nil && ctx.Err() != nil) || (restaged != nil && restaged()) {
			return false
		}
		m, err := c.Load()
		if err != nil {
			// Contract rule: fail closed on Load() error; never fall through
			// to a lower-priority candidate.
			loadFailed = true
			return false
		}
		if restaged != nil && restaged() {
			return false
		}
		if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) != 1 || len(m.Spec.MySQLResponses) == 0 {
			return true
		}
		if skippedAtCommandPhase(m) {
			return true
		}
		if !mysqlColdCacheIdentityMatches(decodeCtx, m) {
			return true
		}
		rec := m.Spec.MySQLRequests[0]
		if rec.Header == nil || rec.Header.Type != req.Header.Type {
			return true
		}
		if !gate.allows(m) {
			return true
		}
		switch req.Header.Type {
		case comQuery:
			exact, _, _ := matchQueryLive(logger, rec.PacketBundle, req.PacketBundle, &liveQueryObj, func(b mysql.PacketBundle) string {
				if qp, ok := b.Message.(*mysql.QueryPacket); ok && qp != nil {
					return qp.Query
				}
				return ""
			})
			if !exact {
				return true
			}
			if !gate.allowsLiterals(m) {
				return true
			}
		case comStmtExecute:
			recQuery := strings.TrimSpace(rec.StoredQuery())
			if recQuery == "" {
				return true
			}
			exact, _, _ := matchStmtExecuteLive(logger, rec.PacketBundle, req.PacketBundle, recQuery, liveExecObj, liveStatementParams, m.Name, nil)
			if !exact {
				return true
			}
		default:
			return true
		}
		// Copy response value; NEVER retain *models.Mock across calls and
		// NEVER consume m through any delete/update/used door.
		respCopy := m.Spec.MySQLResponses[0]
		matchedResp = &respCopy
		winner = c
		found = true
		return false
	})

	if loadFailed || !found || matchedResp == nil || (restaged != nil && restaged()) {
		return nil, false
	}
	if first := integrations.RecordColdCacheRead(mockDb, models.MySQL, callShape, winner.OwnerTest, winner.Name); first && logger != nil {
		logger.Info("mysql replay notice: cold-cache READ "+integrations.FormatColdCacheReadMessage(winner.OwnerTest),
			zap.String("statement", callShape),
			zap.String("mockName", winner.Name),
			zap.String("ownerTest", winner.OwnerTest))
	}
	return matchedResp, true
}
