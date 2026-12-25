package replayer

import (
	"context"
	"strings"
	"sync"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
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

// isMaskedLoginUser reports whether a recorded login username was replaced by
// secret masking (redaction placeholder or matching the recording's noise
// patterns). A masked login user is not a literal value to compare.
func isMaskedLoginUser(u string, noise []string) bool {
	u = strings.TrimSpace(u)
	if u == "" {
		return false
	}
	if u == "[REDACTED]" || u == "***" {
		return true
	}
	if len(noise) > 0 {
		if nc := util.NewNoiseChecker(noise); nc != nil && nc.IsNoisy(u) {
			return true
		}
	}
	return false
}

type mysqlConnUserSlot struct{}

type mysqlConnUserIndex struct {
	mu      sync.Mutex
	built   bool
	rev     uint64
	users   map[string]string // connID -> authenticated HandshakeResponse41.Username
	masked  map[string]bool   // connID -> HandshakeResponse41.Username was masked by secret masking
	changed map[string]bool   // connID -> COM_CHANGE_USER or conflicting users seen (fail closed)
}

func (idx *mysqlConnUserIndex) clear() {
	idx.mu.Lock()
	idx.built = false
	idx.rev = 0
	idx.users = nil
	idx.masked = nil
	idx.changed = nil
	idx.mu.Unlock()
}

func scanMySQLConnUsers(mockDb integrations.MockMemDb) (map[string]string, map[string]bool, map[string]bool) {
	users := make(map[string]string)
	masked := make(map[string]bool)
	changed := make(map[string]bool)
	recordUser := func(cid, u string, noise []string) {
		u = strings.TrimSpace(u)
		if u == "" {
			return
		}
		if isMaskedLoginUser(u, noise) {
			masked[cid] = true
			return
		}
		if prev, exists := users[cid]; exists && prev != u {
			changed[cid] = true
		} else {
			users[cid] = u
		}
	}
	scan := func(mocks []*models.Mock) {
		for _, m := range mocks {
			if m == nil || m.Kind != models.MySQL {
				continue
			}
			cid := strings.TrimSpace(m.Spec.Metadata["connID"])
			if cid == "" {
				continue
			}
			for _, mr := range m.Spec.MySQLRequests {
				switch pkt := mr.Message.(type) {
				case *mysql.HandshakeResponse41Packet:
					if pkt != nil {
						recordUser(cid, pkt.Username, m.Noise)
					}
				case mysql.HandshakeResponse41Packet:
					recordUser(cid, pkt.Username, m.Noise)
				case *mysql.ChangeUserPacket, mysql.ChangeUserPacket:
					changed[cid] = true
				}
			}
		}
	}
	if mocks, err := mockDb.GetPerTestMocksInWindow(); err == nil {
		scan(mocks)
	}
	if mocks, err := mockDb.GetSessionMocks(); err == nil { //nolint:staticcheck // Wave-2 union needed to see HandshakeResponse41 without GetStartupMocks
		scan(mocks)
	}
	return users, masked, changed
}

func recordedLoginUserForMock(mockDb integrations.MockMemDb, cand *models.Mock) (string, bool, bool) {
	if cand == nil {
		return "", false, false
	}
	if u := strings.TrimSpace(cand.Spec.Metadata["user"]); u != "" {
		if isMaskedLoginUser(u, cand.Noise) {
			return "", true, false
		}
		return u, false, false
	}
	if u := strings.TrimSpace(cand.Spec.Metadata["username"]); u != "" {
		if isMaskedLoginUser(u, cand.Noise) {
			return "", true, false
		}
		return u, false, false
	}
	cid := strings.TrimSpace(cand.Spec.Metadata["connID"])
	if cid == "" || mockDb == nil {
		return "", false, false
	}
	rev, hasRev := integrations.OutsidePoolRevision(mockDb, models.MySQL)
	canCache := hasRev && rev != 0 && integrations.KeptGeneration(rev)
	if !canCache {
		// Multi-process scoped views (KeptGeneration == false) or non-revisioned
		// stores never share a kept connID->user map across processes.
		users, masked, changed := scanMySQLConnUsers(mockDb)
		if changed[cid] {
			return "", false, true
		}
		return users[cid], masked[cid], false
	}
	v, ok := integrations.Keep(mockDb, mysqlConnUserSlot{}, func() any {
		return &mysqlConnUserIndex{}
	})
	if !ok {
		users, masked, changed := scanMySQLConnUsers(mockDb)
		if changed[cid] {
			return "", false, true
		}
		return users[cid], masked[cid], false
	}
	idx, ok := v.(*mysqlConnUserIndex)
	if !ok || idx == nil {
		return "", false, false
	}
	idx.mu.Lock()
	if idx.built && idx.rev == rev {
		ambig := idx.changed[cid]
		u := idx.users[cid]
		m := idx.masked[cid]
		idx.mu.Unlock()
		if ambig {
			return "", false, true
		}
		return u, m, false
	}
	idx.mu.Unlock()

	// Scan store outside idx.mu to avoid holding the index lock over store calls.
	users, masked, changed := scanMySQLConnUsers(mockDb)
	postRev, postHasRev := integrations.OutsidePoolRevision(mockDb, models.MySQL)
	if postHasRev && postRev == rev && integrations.KeptGeneration(postRev) {
		idx.mu.Lock()
		idx.users = users
		idx.masked = masked
		idx.changed = changed
		idx.rev = postRev
		idx.built = true
		idx.mu.Unlock()
		integrations.WhenRestaged(mockDb, mysqlConnUserSlot{}, func() { idx.clear() })
		// Re-check revision after arming WhenRestaged to close any restage race.
		if curRev, curHas := integrations.OutsidePoolRevision(mockDb, models.MySQL); !curHas || curRev != postRev {
			idx.clear()
		}
	}
	if changed[cid] {
		return "", false, true
	}
	return users[cid], masked[cid], false
}

// mysqlColdCacheIdentityMatches enforces strict tenant/database/user isolation
// for cold-cache READ fallback (Contract Rule 3):
//   - If decodeCtx reports DatabaseUnknown or UsernameUnknown, fail closed.
//   - If either side names a database, both must match case-insensitively.
//   - Login user comes from the connection's HandshakeResponse41 (mapped via
//     connID for recorded candidates, falling back to Metadata user/username
//     when present); if either side names a user, both must match exactly.
func mysqlColdCacheIdentityMatches(mockDb integrations.MockMemDb, decodeCtx *wire.DecodeContext, cand *models.Mock) bool {
	if cand == nil {
		return false
	}
	// Reject candidate recordings taken inside an unknown database. Plain READs
	// recorded inside a transaction (e.g. autocommit=0 SQLAlchemy / Spring
	// @Transactional) are allowed because tryMySQLColdCacheRead already
	// excludes every WRITE and locking SELECT (FOR UPDATE / FOR SHARE).
	if strings.EqualFold(strings.TrimSpace(cand.Spec.Metadata["databaseUnknown"]), "true") {
		return false
	}
	// Never cross-serve a recording carrying secret/regex or body noise masks
	// across tests (prevents masked auth/tenant confusion).
	if len(cand.Noise) > 0 || len(cand.Spec.ReqBodyNoise) > 0 {
		return false
	}
	liveDB := ""
	liveUser := ""
	if decodeCtx != nil {
		if decodeCtx.DatabaseUnknown || decodeCtx.UsernameUnknown {
			return false
		}
		liveDB = strings.TrimSpace(decodeCtx.Database)
		liveUser = strings.TrimSpace(decodeCtx.Username)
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
	candUser, candMasked, candAmbig := recordedLoginUserForMock(mockDb, cand)
	if candAmbig {
		return false
	}
	liveMasked := isMaskedLoginUser(liveUser, nil)
	if liveUser == "" && decodeCtx != nil && decodeCtx.Bound != nil {
		boundUser, boundMasked, boundAmbig := recordedLoginUserForMock(mockDb, decodeCtx.Bound)
		if boundAmbig {
			return false
		}
		liveUser = boundUser
		liveMasked = liveMasked || boundMasked
	}
	// A login user masked by secret masking on either side is not a literal
	// value to compare: never refuse when a single masked login fits.
	if !candMasked && !liveMasked && (candUser != "" || liveUser != "") {
		if liveUser == "" || candUser == "" || liveUser != candUser {
			return false
		}
	}
	return true
}

// tryMySQLColdCacheRead attempts an exact-match, non-consuming cold-cache READ
// fallback via integrations.ColdCacheReadPool strictly AFTER primary matching
// and OwnRepeat checks. Enforces all four mandatory parser contract rules:
//  1. READ-only: strictly gated on !mysqlCommandIsWrite (plain READs inside a
//     transaction / autocommit=0 are allowed; writes and FOR UPDATE/SHARE never).
//  2. Non-consuming & no mock retention across calls.
//  3. Database/user/tenant isolation (fail closed on mismatch or unknown DB/user).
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
	if mockDb == nil || !mysqlExactMatching(mockDb) || integrations.IsOutsideTest(mockDb) {
		return nil, false
	}
	if restaged != nil && restaged() {
		return nil, false
	}
	if decodeCtx != nil && (decodeCtx.DatabaseUnknown || decodeCtx.UsernameUnknown) {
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
	if decodeCtx != nil && (decodeCtx.DatabaseUnknown || decodeCtx.UsernameUnknown) {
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

	// Cold-cache READ requires exact unmasked equality: do not pass user body
	// noise that could excuse tenant/auth predicates across tests.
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
		if skippedAtCommandPhase(m) || mysqlResponseHasIncompleteExchange(m) {
			return true
		}
		if !mysqlColdCacheIdentityMatches(mockDb, decodeCtx, m) {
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
