package replayer

import (
	"strings"
	"sync"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

// mysqlMaskedPairSlot is the store-scoped Keep/WhenRestaged slot for per-test
// masked (placeholder <-> liveValue) pair tracking.
type mysqlMaskedPairSlot struct{}

type mysqlMaskedTestKey struct {
	view uint64
	test string
}

type mysqlMaskedPair struct {
	rec  string
	live string
}

type maskedQueryCand struct {
	mock   *models.Mock
	resp   *mysql.Response
	recSQL string
}

type maskedExecCand struct {
	mock          *models.Mock
	resp          *mysql.Response
	expMsg        *mysql.StmtExecutePacket
	expectedQuery string
}

// mysqlMaskedPairState records (recordedPlaceholder <-> liveValue) pairs seen
// during the currently active test on a single store. Switching to another
// test or restaging wipes the tables so pairs never leak across tests,
// reruns, or stores.
type mysqlMaskedPairState struct {
	mu        sync.Mutex
	activeKey mysqlMaskedTestKey
	recToLive map[string]map[string]struct{}
	liveToRec map[string]map[string]struct{}
}

func (s *mysqlMaskedPairState) clear() {
	s.mu.Lock()
	s.activeKey = mysqlMaskedTestKey{}
	s.recToLive = nil
	s.liveToRec = nil
	s.mu.Unlock()
}

// hasAnyForTest reports in O(1) whether any masked pair has been recorded in
// the currently active test.
func (s *mysqlMaskedPairState) hasAnyForTest(key mysqlMaskedTestKey) bool {
	s.mu.Lock()
	ok := s.activeKey == key && len(s.recToLive) > 0
	s.mu.Unlock()
	return ok
}

// hasAnyLiveValue reports in O(len(liveVals)) whether any live value in
// liveVals already has a remembered masked pair in the active test.
func (s *mysqlMaskedPairState) hasAnyLiveValue(key mysqlMaskedTestKey, liveVals []string) bool {
	if len(liveVals) == 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeKey != key || len(s.liveToRec) == 0 {
		return false
	}
	for _, lv := range liveVals {
		if lv != "" && len(s.liveToRec[lv]) > 0 {
			return true
		}
	}
	return false
}

func (s *mysqlMaskedPairState) record(key mysqlMaskedTestKey, pairs []mysqlMaskedPair) bool {
	if len(pairs) == 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	reset := s.activeKey != key
	if reset {
		s.activeKey = key
		s.recToLive = make(map[string]map[string]struct{})
		s.liveToRec = make(map[string]map[string]struct{})
	}
	if s.recToLive == nil {
		s.recToLive = make(map[string]map[string]struct{})
	}
	if s.liveToRec == nil {
		s.liveToRec = make(map[string]map[string]struct{})
	}
	for _, p := range pairs {
		if p.rec == "" || p.live == "" {
			continue
		}
		rs := s.recToLive[p.rec]
		if rs == nil {
			rs = make(map[string]struct{})
			s.recToLive[p.rec] = rs
		}
		rs[p.live] = struct{}{}
		ls := s.liveToRec[p.live]
		if ls == nil {
			ls = make(map[string]struct{})
			s.liveToRec[p.live] = ls
		}
		ls[p.rec] = struct{}{}
	}
	return reset
}

// score counts how many masked pairs in pairs match a unique 1:1 pair already
// observed in the open test (knownMatches) and how many conflict with another
// value observed for either side (knownConflicts). Unseen pairs contribute 0
// to both counts.
func (s *mysqlMaskedPairState) score(key mysqlMaskedTestKey, pairs []mysqlMaskedPair) (knownMatches, knownConflicts int) {
	if len(pairs) == 0 {
		return 0, 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeKey != key {
		if s.activeKey != (mysqlMaskedTestKey{}) {
			s.activeKey = mysqlMaskedTestKey{}
			s.recToLive = nil
			s.liveToRec = nil
		}
		return 0, 0
	}
	for _, p := range pairs {
		if p.rec == "" || p.live == "" {
			continue
		}
		rSet := s.recToLive[p.rec]
		lSet := s.liveToRec[p.live]
		if len(rSet) == 0 && len(lSet) == 0 {
			continue
		}
		_, recHasLive := rSet[p.live]
		_, liveHasRec := lSet[p.rec]
		if recHasLive && liveHasRec && len(rSet) == 1 && len(lSet) == 1 {
			knownMatches++
		} else {
			knownConflicts++
		}
	}
	return knownMatches, knownConflicts
}

func mysqlStoreViewKept(mockDb integrations.MockMemDb) bool {
	if mockDb == nil || integrations.MockReplaySession(mockDb) {
		return false
	}
	if rev, ok := integrations.OutsidePoolRevision(mockDb, models.MySQL); ok && !integrations.KeptGeneration(rev) {
		return false
	}
	return true
}

func activeMaskedPairTestKey(mockDb integrations.MockMemDb) (mysqlMaskedTestKey, bool) {
	if mockDb == nil || integrations.IsOutsideTest(mockDb) || !mysqlStoreViewKept(mockDb) {
		return mysqlMaskedTestKey{}, false
	}
	if ol, ok := mockDb.(integrations.OwnedLister); ok {
		if view, _, ok := ol.OwnedRecordings(); ok && view != 0 {
			return mysqlMaskedTestKey{view: view}, true
		}
	}
	if tr, ok := mockDb.(interface{ ExactTestServed() string }); ok {
		if test := tr.ExactTestServed(); test != "" {
			return mysqlMaskedTestKey{test: test}, true
		}
	}
	return mysqlMaskedTestKey{}, false
}

func getMySQLMaskedPairState(mockDb integrations.MockMemDb) *mysqlMaskedPairState {
	if mockDb == nil {
		return nil
	}
	v, ok := integrations.Keep(mockDb, mysqlMaskedPairSlot{}, func() any {
		return &mysqlMaskedPairState{}
	})
	if !ok {
		return nil
	}
	st, _ := v.(*mysqlMaskedPairState)
	return st
}

func extractMaskedQueryPairs(recSQL, liveSQL string, noise []string) []mysqlMaskedPair {
	if len(noise) == 0 {
		return nil
	}
	nc := util.NewNoiseChecker(noise)
	if nc == nil {
		return nil
	}
	recLits, recOK := readSQLLiterals(recSQL)
	liveLits, liveOK := readSQLLiterals(liveSQL)
	if recOK && liveOK && len(recLits.parsed) == len(liveLits.parsed) {
		var pairs []mysqlMaskedPair
		for i, rl := range recLits.parsed {
			ll := liveLits.parsed[i]
			if rl != "" && ll != "" && nc.IsNoisy(rl) {
				pairs = append(pairs, mysqlMaskedPair{rec: rl, live: ll})
			}
		}
		return pairs
	}
	if recSQL != "" && liveSQL != "" && nc.IsNoisy(recSQL) {
		return []mysqlMaskedPair{{rec: recSQL, live: liveSQL}}
	}
	return nil
}

func maskedParamToString(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case []byte:
		return string(x), true
	default:
		return "", false
	}
}

func extractMaskedExecPairs(expMsg, actMsg *mysql.StmtExecutePacket, expectedQuery string, liveExec liveExecStatement, liveStatementParams int, noise []string) []mysqlMaskedPair {
	if expMsg == nil || actMsg == nil || len(noise) == 0 {
		return nil
	}
	nc := util.NewNoiseChecker(noise)
	if nc == nil {
		return nil
	}
	eq, aq := sqlStatementIdentity(expectedQuery), liveExec.identity
	expParams, actParams := expMsg.Parameters, actMsg.Parameters
	if !liveExec.readsAttributes && !readsQueryAttributes(expectedQuery) {
		same := eq != "" && strings.EqualFold(eq, aq)
		expParams = expMsg.Parameters[:recordedAttributesFrom(expMsg, actMsg, same, liveStatementParams)]
		actParams = executeOwnParameters(actMsg, liveStatementParams)
	}
	var pairs []mysqlMaskedPair
	if len(expParams) == len(actParams) {
		for i := range expParams {
			rs, rOK := maskedParamToString(expParams[i].Value)
			ls, lOK := maskedParamToString(actParams[i].Value)
			if rOK && lOK && rs != "" && ls != "" && nc.IsNoisy(rs) {
				pairs = append(pairs, mysqlMaskedPair{rec: rs, live: ls})
			}
		}
	}
	if len(pairs) == 0 && legacyRecorded(expMsg) && len(actMsg.LegacyParameters) == len(expMsg.Parameters) {
		for i, ep := range expMsg.Parameters {
			rs, rOK := maskedParamToString(ep.Value)
			ls, lOK := maskedParamToString(actMsg.LegacyParameters[i].Value)
			if rOK && lOK && rs != "" && ls != "" && nc.IsNoisy(rs) {
				pairs = append(pairs, mysqlMaskedPair{rec: rs, live: ls})
			}
		}
	}
	return pairs
}

// pickMaskedQueryCand selects among multiple COM_QUERY masked look-alike
// candidates: prefers a candidate with clean known-pair matches in the open
// test (highest knownMatches, ties broken by recorded order), otherwise falls
// back to the first unused recording in recorded order. noteMySQLMaskedServe
// emits the single per-set Info notice for masked serves.
func pickMaskedQueryCand(mockDb integrations.MockMemDb, msGate *mysqlMayServeGate, cands []maskedQueryCand, fallbackResp *mysql.Response, fallbackMock *models.Mock, liveSQL string) (*mysql.Response, *models.Mock) {
	if msGate != nil {
		if fallbackMock != nil && !msGate.Allow(fallbackMock) {
			fallbackMock = nil
			fallbackResp = nil
		}
		if len(cands) > 0 {
			filtered := make([]maskedQueryCand, 0, len(cands))
			for _, c := range cands {
				if msGate.Allow(c.mock) {
					filtered = append(filtered, c)
				}
			}
			cands = filtered
		}
	}
	if len(cands) == 0 {
		return fallbackResp, fallbackMock
	}
	if len(cands) == 1 {
		return cands[0].resp, cands[0].mock
	}
	if key, hasKey := activeMaskedPairTestKey(mockDb); hasKey {
		if st := getMySQLMaskedPairState(mockDb); st != nil {
			bestIdx := -1
			bestMatches := 0
			bestConc := true
			for i, c := range cands {
				matches, conflicts := st.score(key, extractMaskedQueryPairs(c.recSQL, liveSQL, c.mock.Noise))
				conc := c.mock != nil && c.mock.TestModeInfo.Concurrent
				if matches > 0 && conflicts == 0 && (bestIdx < 0 || (!conc && bestConc) || (conc == bestConc && matches > bestMatches)) {
					bestIdx = i
					bestMatches = matches
					bestConc = conc
				}
			}
			if bestIdx >= 0 {
				return cands[bestIdx].resp, cands[bestIdx].mock
			}
		}
	}
	if fallbackMock != nil && fallbackResp != nil {
		return fallbackResp, fallbackMock
	}
	return cands[0].resp, cands[0].mock
}

// pickMaskedExecCand selects among multiple COM_STMT_EXECUTE masked look-alike
// candidates: prefers a candidate with clean known-pair matches in the open
// test (highest knownMatches, ties broken by recorded order), otherwise falls
// back to the first unused recording in recorded order. noteMySQLMaskedServe
// emits the single per-set Info notice.
func pickMaskedExecCand(mockDb integrations.MockMemDb, msGate *mysqlMayServeGate, cands []maskedExecCand, actMsg *mysql.StmtExecutePacket, liveExec liveExecStatement, liveStatementParams int) (*mysql.Response, *models.Mock) {
	if msGate != nil && len(cands) > 0 {
		filtered := make([]maskedExecCand, 0, len(cands))
		for _, c := range cands {
			if msGate.Allow(c.mock) {
				filtered = append(filtered, c)
			}
		}
		cands = filtered
	}
	if len(cands) == 0 {
		return nil, nil
	}
	if len(cands) == 1 {
		return cands[0].resp, cands[0].mock
	}
	if key, hasKey := activeMaskedPairTestKey(mockDb); hasKey {
		if st := getMySQLMaskedPairState(mockDb); st != nil {
			bestIdx := -1
			bestMatches := 0
			bestConc := true
			for i, c := range cands {
				matches, conflicts := st.score(key, extractMaskedExecPairs(c.expMsg, actMsg, c.expectedQuery, liveExec, liveStatementParams, c.mock.Noise))
				conc := c.mock != nil && c.mock.TestModeInfo.Concurrent
				if matches > 0 && conflicts == 0 && (bestIdx < 0 || (!conc && bestConc) || (conc == bestConc && matches > bestMatches)) {
					bestIdx = i
					bestMatches = matches
					bestConc = conc
				}
			}
			if bestIdx >= 0 {
				return cands[bestIdx].resp, cands[bestIdx].mock
			}
		}
	}
	return cands[0].resp, cands[0].mock
}

// recordMySQLMaskedPairs records the (recordedPlaceholder <-> liveValue) pairs
// observed when an open test consumes a recording carrying mock.Noise.
func recordMySQLMaskedPairs(mockDb integrations.MockMemDb, req mysql.Request, matchedMock *models.Mock, liveExec liveExecStatement, liveStatementParams int, stmtQueryFn func(*mysql.PacketBundle, string, uint32) (string, error)) {
	if matchedMock == nil || len(matchedMock.Noise) == 0 || req.Header == nil {
		return
	}
	key, hasKey := activeMaskedPairTestKey(mockDb)
	if !hasKey {
		return
	}
	st := getMySQLMaskedPairState(mockDb)
	if st == nil {
		return
	}
	var pairs []mysqlMaskedPair
	switch req.Header.Type {
	case comQuery:
		qp, _ := req.Message.(*mysql.QueryPacket)
		if qp == nil {
			return
		}
		liveSQL := sqlStatementIdentity(qp.Query)
		for i := range matchedMock.Spec.MySQLRequests {
			recQP, _ := matchedMock.Spec.MySQLRequests[i].Message.(*mysql.QueryPacket)
			if recQP == nil {
				continue
			}
			if p := extractMaskedQueryPairs(sqlStatementIdentity(recQP.Query), liveSQL, matchedMock.Noise); len(p) > 0 {
				pairs = p
				break
			}
		}
	case comStmtExecute:
		actMsg, _ := req.Message.(*mysql.StmtExecutePacket)
		if actMsg == nil {
			return
		}
		for i := range matchedMock.Spec.MySQLRequests {
			mr := &matchedMock.Spec.MySQLRequests[i]
			expMsg, _ := mr.Message.(*mysql.StmtExecutePacket)
			if expMsg == nil {
				continue
			}
			var expectedQuery string
			if stmtQueryFn != nil {
				if q, err := stmtQueryFn(&mr.PacketBundle, matchedMock.Spec.Metadata["connID"], expMsg.StatementID); err == nil {
					expectedQuery = q
				}
			}
			if p := extractMaskedExecPairs(expMsg, actMsg, expectedQuery, liveExec, liveStatementParams, matchedMock.Noise); len(p) > 0 {
				pairs = p
				break
			}
		}
	default:
		return
	}
	if len(pairs) == 0 {
		return
	}
	for _, p := range pairs {
		if p.rec != p.live {
			// Emit the shared marked-field diff notice (field name only;
			// non-date values are never stored) for >=5-word differing masked
			// text right after consume succeeds.
			integrations.RecordMarkedFieldDiffNotice(mockDb, "mysql", matchedMock.Name, "query", p.rec, p.live, 1, 1)
		}
	}
	if st.record(key, pairs) {
		integrations.WhenRestaged(mockDb, mysqlMaskedPairSlot{}, func() {
			st.clear()
		})
	}
}

// extractMaskedCandidatePairs extracts (recordedPlaceholder <-> liveValue)
// pairs from a candidate mock carrying mock.Noise for scoring known masked
// pairs during excused/UNCLEAR candidate selection.
func extractMaskedCandidatePairs(req mysql.Request, cand *models.Mock, liveSQL string, gate *strictGate) []mysqlMaskedPair {
	if cand == nil || len(cand.Noise) == 0 || req.Header == nil {
		return nil
	}
	switch req.Header.Type {
	case comQuery:
		qp, _ := req.Message.(*mysql.QueryPacket)
		if qp == nil {
			return nil
		}
		liveID := sqlStatementIdentity(qp.Query)
		for i := range cand.Spec.MySQLRequests {
			recQP, _ := cand.Spec.MySQLRequests[i].Message.(*mysql.QueryPacket)
			if recQP == nil {
				continue
			}
			if p := extractMaskedQueryPairs(sqlStatementIdentity(recQP.Query), liveID, cand.Noise); len(p) > 0 {
				return p
			}
		}
	case comStmtExecute:
		actMsg, _ := req.Message.(*mysql.StmtExecutePacket)
		if actMsg == nil {
			return nil
		}
		liveExec := newLiveExecStatement(liveSQL)
		liveParams := len(actMsg.Parameters)
		if gate != nil && gate.liveParams >= 0 {
			liveParams = gate.liveParams
		}
		for i := range cand.Spec.MySQLRequests {
			mr := &cand.Spec.MySQLRequests[i]
			expMsg, _ := mr.Message.(*mysql.StmtExecutePacket)
			if expMsg == nil {
				continue
			}
			expQuery := ""
			if gate != nil {
				expQuery = gate.queries[cand]
			}
			if expQuery == "" {
				expQuery = mr.StoredQuery()
			}
			if p := extractMaskedExecPairs(expMsg, actMsg, expQuery, liveExec, liveParams, cand.Noise); len(p) > 0 {
				return p
			}
		}
	}
	return nil
}

// queryHasEmptyMaskedLiteral reports whether any recorded SQL literal matched
// by noise corresponds to an empty (or whitespace-only) live SQL literal.
// This ensures COM_QUERY candidates with empty live masked values are refused
// even when another column in the same statement carries a dynamic/UNCLEAR value.
func queryHasEmptyMaskedLiteral(recSQL, liveSQL string, noise []string) bool {
	if len(noise) == 0 {
		return false
	}
	nc := util.NewNoiseChecker(noise)
	if nc == nil {
		return false
	}
	recLits, recOK := readSQLLiterals(recSQL)
	liveLits, liveOK := readSQLLiterals(liveSQL)
	if recOK && liveOK && len(recLits.parsed) == len(liveLits.parsed) {
		for i, rl := range recLits.parsed {
			if rl != "" && nc.IsNoisy(rl) && !maskedMySQLParamMatch(rl, liveLits.parsed[i]) {
				return true
			}
		}
		return false
	}
	if recSQL != "" && nc.IsNoisy(recSQL) && !maskedMySQLParamMatch(recSQL, liveSQL) {
		return true
	}
	return false
}

// isLiteralMaskedCandidate reports whether cand matches every masked field
// literally (either cand has no Noise rules at all, or every masked field's
// recorded value literally equals the live value). Literal matches take
// priority ahead of known masked pairs and recorded order.
func isLiteralMaskedCandidate(req mysql.Request, cand *models.Mock, liveSQL string, gate *strictGate) bool {
	if cand == nil || len(cand.Noise) == 0 {
		return true
	}
	pairs := extractMaskedCandidatePairs(req, cand, liveSQL, gate)
	for _, p := range pairs {
		if p.rec != p.live {
			return false
		}
	}
	return true
}
