package replayer

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

// mysqlMayServeGateCalls counts every non-byte-equal candidate evaluation that
// passes through the single final Commit 6D MayServe choke point in
// mysql/replayer (INBOX 13:18 #1).
var mysqlMayServeGateCalls atomic.Int64

// MySQLMayServeGateCallsForTest exposes the runtime MayServe choke-point call
// counter for door tests.
func MySQLMayServeGateCallsForTest() int64 {
	return mysqlMayServeGateCalls.Load()
}

// mysqlMayServeGate is the single per-call Commit 6D MayServe choke point for
// mysql/replayer. All non-byte-equal serve doors ask Allow(candidate) before
// claiming or serving a recording; false leaves candidate unconsumed so the
// caller continues to the next candidate and refuses only when none remain.
type mysqlMayServeGate struct {
	mockDb              integrations.MockMemDb
	req                 mysql.Request
	liveSQL             string
	liveStatementParams int
	userBodyNoise       map[string][]string
	shapeMocks          []*models.Mock

	liveReady   bool
	liveEntries []integrations.ClearIDEntry
	lookup      *integrations.LearnedMarkRule5Lookup
}

func newMySQLMayServeGate(
	mockDb integrations.MockMemDb,
	req mysql.Request,
	liveSQL string,
	liveStatementParams int,
	userBodyNoise map[string][]string,
	shapeMocks []*models.Mock,
) *mysqlMayServeGate {
	return &mysqlMayServeGate{
		mockDb:              mockDb,
		req:                 req,
		liveSQL:             liveSQL,
		liveStatementParams: liveStatementParams,
		userBodyNoise:       userBodyNoise,
		shapeMocks:          shapeMocks,
	}
}

func (g *mysqlMayServeGate) ensureLiveEntries() []integrations.ClearIDEntry {
	if g == nil {
		return nil
	}
	if !g.liveReady {
		g.liveReady = true
		g.liveEntries = extractMySQLMayServeEntries(g.req, g.liveSQL, g.liveStatementParams)
	}
	return g.liveEntries
}

func (g *mysqlMayServeGate) isUserNoisePlace(field string) bool {
	if g == nil || len(g.userBodyNoise) == 0 || g.req.Header == nil || field == "" {
		return false
	}
	reqType := g.req.Header.Type
	baseField := mysqlMayServeBaseSlotField(field)
	if mysqlUserNoiseCoversClearField(g.userBodyNoise, reqType, baseField) {
		return true
	}
	if baseField != field && mysqlUserNoiseCoversClearField(g.userBodyNoise, reqType, field) {
		return true
	}
	return false
}

// Allow reports whether candidate may be served for this live call under the
// shared Commit 6D MayServe gate. Exact byte-equal matches fast-exit true with
// zero lookup cost and zero allocations. Non-byte-equal candidates always
// increment the runtime gate counter and consult LearnedMarkRule5Lookup.MayServe
// without consuming candidate.
func (g *mysqlMayServeGate) Allow(candidate *models.Mock) bool {
	if g == nil || candidate == nil || g.req.Header == nil {
		return true
	}
	if g.req.Header.Type != comQuery && g.req.Header.Type != comStmtExecute {
		return true
	}
	if mysqlMayServeRequestByteEqual(g.req, g.liveSQL, g.liveStatementParams, candidate) {
		return true
	}
	liveEntries := g.ensureLiveEntries()
	if len(liveEntries) == 0 {
		return true
	}
	candEntries := extractMySQLMayServeEntriesFromMock(candidate)
	if aligned := alignMySQLReorderedEntries(g.req, g.liveSQL, liveEntries, candidate); aligned != nil {
		liveEntries = aligned
	}
	if mysqlMayServeEntriesEqual(candEntries, liveEntries) {
		return true
	}
	mysqlMayServeGateCalls.Add(1)
	if g.lookup == nil {
		var userNoiseFn func(string) bool
		if len(g.userBodyNoise) > 0 {
			userNoiseFn = g.isUserNoisePlace
		}
		g.lookup = integrations.NewLearnedMarkRule5Lookup(
			g.mockDb,
			models.MySQL,
			g.shapeMocks,
			extractMySQLMayServeEntriesFromMock,
			integrations.DeliveredPIIMaskedFakes(g.mockDb),
			userNoiseFn,
		)
	}
	isBareWrite := mysqlMockIsPlainOKNoData(candidate) && g.liveSQL != "" && !sqlIsReadOnly(g.liveSQL)
	g.lookup.SetBareReceiptWrite(isBareWrite)
	return g.lookup.MayServe(candidate, liveEntries)
}

// mysqlMayServeRequestByteEqual reports whether live req and candidate carry
// identical scalar query text or identical prepared statement parameters with
// zero allocations, avoiding ClearIDEntry extraction on exact matches.
func mysqlMayServeRequestByteEqual(req mysql.Request, liveSQL string, liveStatementParams int, candidate *models.Mock) bool {
	if candidate == nil || len(candidate.Spec.MySQLRequests) == 0 || req.Header == nil {
		return false
	}
	r0 := &candidate.Spec.MySQLRequests[0]
	if r0.Header == nil || r0.Header.Type != req.Header.Type {
		return false
	}
	switch req.Header.Type {
	case comQuery:
		lq := liveSQL
		if lq == "" {
			if qp, ok := req.Message.(*mysql.QueryPacket); ok && qp != nil {
				lq = qp.Query
			}
		}
		rq := queryMockSQL(candidate)
		return lq != "" && rq != "" && lq == rq
	case comStmtExecute:
		lpkt, _ := req.Message.(*mysql.StmtExecutePacket)
		rpkt, _ := r0.Message.(*mysql.StmtExecutePacket)
		if lpkt == nil || rpkt == nil {
			return false
		}
		lps := lpkt.Parameters
		if liveStatementParams >= 0 {
			lps = executeOwnParameters(lpkt, liveStatementParams)
		}
		rps := rpkt.Parameters
		if liveStatementParams >= 0 && len(rps) > liveStatementParams {
			rps = executeOwnParameters(rpkt, liveStatementParams)
		}
		if len(lps) != len(rps) {
			return false
		}
		for i := range lps {
			if !sameMySQLParamExact(rps[i], lps[i], false) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func mysqlMayServeBaseSlotField(field string) string {
	for _, prefix := range []string{"param.", "lit."} {
		if strings.HasPrefix(field, prefix) {
			rest := field[len(prefix):]
			if dot := strings.IndexByte(rest, '.'); dot > 0 {
				return field[:len(prefix)+dot]
			}
			return field
		}
	}
	return field
}

func mysqlMayServeEntriesEqual(a, b []integrations.ClearIDEntry) bool {
	if len(a) != len(b) {
		return false
	}
	allExact := true
	for i := range a {
		if a[i] != b[i] {
			if a[i].Field == b[i].Field && mysqlCommaTokenListMultisetEqual(a[i].Value, b[i].Value) {
				continue
			}
			allExact = false
			break
		}
	}
	if allExact {
		return true
	}
	counts := make(map[integrations.ClearIDEntry]int, len(a))
	for _, e := range a {
		counts[e]++
	}
	for _, e := range b {
		n := counts[e]
		if n <= 0 {
			return false
		}
		if n == 1 {
			delete(counts, e)
		} else {
			counts[e] = n - 1
		}
	}
	return len(counts) == 0
}

func mysqlCommaTokenListMultisetEqual(a, b string) bool {
	if !strings.Contains(a, ",") || !strings.Contains(b, ",") {
		return false
	}
	ta := strings.Split(a, ",")
	tb := strings.Split(b, ",")
	if len(ta) != len(tb) || len(ta) < 2 {
		return false
	}
	counts := make(map[string]int, len(ta))
	for _, s := range ta {
		t := strings.TrimSpace(s)
		if t == "" {
			return false
		}
		counts[t]++
	}
	for _, s := range tb {
		t := strings.TrimSpace(s)
		if t == "" {
			return false
		}
		n := counts[t]
		if n <= 0 {
			return false
		}
		if n == 1 {
			delete(counts, t)
		} else {
			counts[t] = n - 1
		}
	}
	return len(counts) == 0
}

// alignMySQLReorderedEntries remaps positional param.j/lit.j entries from a
// column-reordered live statement into candidate's positional param.i/lit.i
// indices when both statements share the exact same column set in a different
// order.
func alignMySQLReorderedEntries(req mysql.Request, liveSQL string, liveEntries []integrations.ClearIDEntry, candidate *models.Mock) []integrations.ClearIDEntry {
	if candidate == nil || req.Header == nil || liveSQL == "" || len(liveEntries) == 0 {
		return nil
	}
	recSQL := mysqlMockSQLText(candidate)
	if recSQL == "" || recSQL == liveSQL {
		return nil
	}
	liveNames := extractSQLValueFieldNames(liveSQL)
	recNames := extractSQLValueFieldNames(recSQL)
	var liveCols, recCols []string
	var prefix string
	switch req.Header.Type {
	case comStmtExecute:
		liveCols = liveNames.paramCols
		recCols = recNames.paramCols
		prefix = "param."
	case comQuery:
		liveCols = liveNames.litCols
		recCols = recNames.litCols
		prefix = "lit."
	default:
		return nil
	}
	if len(liveCols) < 2 || len(liveCols) != len(recCols) {
		return nil
	}
	sameOrder := true
	for i := range liveCols {
		if !strings.EqualFold(liveCols[i], recCols[i]) {
			sameOrder = false
			break
		}
	}
	if sameOrder {
		return nil
	}
	recIdxByCol := make(map[string]int, len(recCols))
	for i, c := range recCols {
		lc := strings.ToLower(strings.TrimSpace(c))
		if lc == "" {
			return nil
		}
		if _, dup := recIdxByCol[lc]; dup {
			return nil
		}
		recIdxByCol[lc] = i
	}
	remap := make([]int, len(liveCols))
	for j, c := range liveCols {
		lc := strings.ToLower(strings.TrimSpace(c))
		ri, ok := recIdxByCol[lc]
		if !ok {
			return nil
		}
		remap[j] = ri
	}
	out := make([]integrations.ClearIDEntry, len(liveEntries))
	for idx, e := range liveEntries {
		if strings.HasPrefix(e.Field, prefix) {
			rest := e.Field[len(prefix):]
			tail := ""
			numStr := rest
			if dot := strings.IndexByte(rest, '.'); dot >= 0 {
				numStr = rest[:dot]
				tail = rest[dot:]
			}
			if j, err := strconv.Atoi(numStr); err == nil && j >= 0 && j < len(remap) {
				e.Field = prefix + strconv.Itoa(remap[j]) + tail
			}
		}
		out[idx] = e
	}
	return out
}

func extractMySQLMayServeEntries(req mysql.Request, liveSQL string, liveStatementParams int) []integrations.ClearIDEntry {
	if req.Header == nil {
		return nil
	}
	var raw []integrations.ClearIDEntry
	switch req.Header.Type {
	case comStmtExecute:
		pkt, _ := req.Message.(*mysql.StmtExecutePacket)
		if pkt == nil {
			return nil
		}
		nParams := liveStatementParams
		if nParams < 0 && liveSQL != "" {
			if c := countSQLPlaceholders(sqlStatementIdentity(liveSQL)); c > 0 {
				nParams = c
			}
		}
		raw = extractMySQLExecClearEntries(pkt, nParams)
	case comQuery:
		q := liveSQL
		if q == "" {
			if qp, ok := req.Message.(*mysql.QueryPacket); ok && qp != nil {
				q = qp.Query
			}
		}
		if q == "" {
			return nil
		}
		raw = extractMySQLQueryClearEntries(sqlStatementIdentity(q))
	default:
		return nil
	}
	return expandMySQLMayServeEntries(raw)
}

// extractMySQLMayServeEntriesFromMock is a package-level extractor passed to
// Commit 6D MayServe / LearnedMarkRule5Lookup so openOwnShapesCache hits O(1)
// across calls by stable function PC.
func extractMySQLMayServeEntriesFromMock(m *models.Mock) []integrations.ClearIDEntry {
	raw := extractMySQLClearEntriesFromMock(m)
	return expandMySQLMayServeEntries(raw)
}

func expandMySQLMayServeEntries(raw []integrations.ClearIDEntry) []integrations.ClearIDEntry {
	if len(raw) == 0 {
		return nil
	}
	hasJSON := false
	for _, e := range raw {
		if isJSONContainerString(e.Value) {
			hasJSON = true
			break
		}
	}
	if !hasJSON {
		return raw
	}
	out := make([]integrations.ClearIDEntry, 0, len(raw)*2)
	for _, e := range raw {
		if e.Field == "" || e.Value == "" {
			continue
		}
		if isJSONContainerString(e.Value) {
			var doc any
			dec := json.NewDecoder(strings.NewReader(e.Value))
			dec.UseNumber()
			if err := dec.Decode(&doc); err == nil {
				before := len(out)
				out = appendMySQLMayServeJSONLeaves(out, e.Field, doc, 0)
				if len(out) > before {
					continue
				}
			}
		}
		out = append(out, e)
	}
	return out
}

func appendMySQLMayServeJSONLeaves(out []integrations.ClearIDEntry, prefix string, v any, depth int) []integrations.ClearIDEntry {
	if depth > 12 || len(out) >= 256 || v == nil {
		return out
	}
	switch x := v.(type) {
	case map[string]any:
		if len(x) == 0 {
			return out
		}
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			child := prefix + "." + k
			out = appendMySQLMayServeJSONLeaves(out, child, x[k], depth+1)
		}
	case []any:
		// Omit array index so MayServe's 1-to-1 multiset list cancellation
		// pairs reordered/superset list items uniformly across list_objects
		// and list_strings shapes.
		for _, elem := range x {
			out = appendMySQLMayServeJSONLeaves(out, prefix, elem, depth+1)
		}
	case string:
		if s := strings.TrimSpace(x); s != "" {
			out = append(out, integrations.ClearIDEntry{Field: prefix, Value: s})
		}
	case json.Number:
		if s := strings.TrimSpace(x.String()); s != "" {
			out = append(out, integrations.ClearIDEntry{Field: prefix, Value: s})
		}
	case bool:
		out = append(out, integrations.ClearIDEntry{Field: prefix, Value: strconv.FormatBool(x)})
	}
	return out
}
