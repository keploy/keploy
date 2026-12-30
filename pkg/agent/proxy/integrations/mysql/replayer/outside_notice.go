package replayer

import (
	"bytes"
	"context"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	_ "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/vitesslog"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
	"vitess.io/vitess/go/vt/sqlparser"
)

// mysqlExactMatching reports whether strict exact matching is armed for db.
func mysqlExactMatching(db integrations.MockMemDb) bool {
	return integrations.ExactMatching(db)
}

type mysqlOutsideIdxKind uint8

const (
	mysqlOutsideIdxNone mysqlOutsideIdxKind = iota
	mysqlOutsideIdxQuery
	mysqlOutsideIdxPrepared
	mysqlOutsideIdxExecute
)

type mysqlOutsideCacheSlot struct{}

// mysqlOutsideSnapshot is an immutable OutsidePoolRevision-scoped index over
// one OutsideTestPool(db, models.MySQL) read. Every bucket is sorted in
// ascending recorded order (ReqTimestampMock, SortOrder, Name) and built lazily
// per command family reusing MySQL's existing queryKeys / preparedKeys /
// executeKeys / unnamedExecKeys functions.
// mysqlBucketIndex stores single-recording keys in a flat map without per-key
// slice allocations (the common case for 100,000 distinct start-up queries)
// and spills only multi-recording keys into a normalized ascending slice map.
type mysqlBucketIndex struct {
	single map[string]*models.Mock
	multi  map[string][]*models.Mock
}

type mysqlOutsideSnapshot struct {
	rawPool     []*models.Mock
	sortBuckets bool
	isUsed      func(string) bool
	poolOnce    sync.Once
	pool        []*models.Mock
	ahead       []*models.Mock
	aheadSet    map[string]struct{}

	queryOnce sync.Once
	byQuery   mysqlBucketIndex

	prepOnce       sync.Once
	byPrep         mysqlBucketIndex
	prepShapeMu    sync.Mutex
	prepShapeCache map[string][]*models.Mock

	execOnce      sync.Once
	byExec        mysqlBucketIndex
	execStmts     []string
	unnamedExec   bool
	execParamOnce sync.Once
	byExecParam   mysqlBucketIndex

	shapeOnce   sync.Once
	queryShapes *mysqlOutsideQueryShapeIndex

	redactedOnce   sync.Once
	cachedRedacted redactedPlaces
}

func mysqlOutsideOrderLess(a, b *models.Mock) bool {
	if a == nil || b == nil {
		return a != nil
	}
	ta, tb := a.Spec.ReqTimestampMock, b.Spec.ReqTimestampMock
	if !ta.Equal(tb) {
		return ta.Before(tb)
	}
	if a.TestModeInfo.SortOrder != b.TestModeInfo.SortOrder {
		return a.TestModeInfo.SortOrder < b.TestModeInfo.SortOrder
	}
	return a.Name < b.Name
}

// sortMySQLOutsideBucket returns a copy of orig sorted in ascending recorded
// order (ReqTimestampMock, SortOrder, Name) for unused recordings, followed by
// any store-used recordings in descending recorded order (latest placed first).
func sortMySQLOutsideBucket(orig []*models.Mock, isUsed func(string) bool) []*models.Mock {
	if len(orig) <= 1 {
		return orig
	}
	if isUsed == nil {
		sorted := make([]*models.Mock, len(orig))
		copy(sorted, orig)
		sort.SliceStable(sorted, func(i, j int) bool {
			return mysqlOutsideOrderLess(sorted[i], sorted[j])
		})
		return sorted
	}
	var unused, used []*models.Mock
	for _, m := range orig {
		if m != nil && isUsed(m.Name) {
			used = append(used, m)
		} else {
			unused = append(unused, m)
		}
	}
	if len(unused) > 1 {
		sort.SliceStable(unused, func(i, j int) bool {
			return mysqlOutsideOrderLess(unused[i], unused[j])
		})
	}
	if len(used) > 1 {
		sort.SliceStable(used, func(i, j int) bool {
			return mysqlOutsideOrderLess(used[j], used[i])
		})
	}
	if len(used) == 0 {
		return unused
	}
	if len(unused) == 0 {
		return used
	}
	out := make([]*models.Mock, 0, len(unused)+len(used))
	out = append(out, unused...)
	out = append(out, used...)
	return out
}

// fastSQLStatementIdentity matches sqlStatementIdentity(q) identically while
// skipping the shared LRU mutex and comment scanner when q is ASCII-trimmed
// and contains no comment introducer ('/', '-', '#').
func fastSQLStatementIdentity(q string) string {
	if q == "" {
		return ""
	}
	if q[0] > ' ' && q[0] < 0x80 && q[len(q)-1] > ' ' && q[len(q)-1] < 0x80 && !strings.ContainsAny(q, "/-#") {
		return q
	}
	return sqlStatementIdentity(q)
}

func buildMySQLOutsideSnapshot(pool, ahead []*models.Mock, sortBuckets bool, isUsed func(string) bool) *mysqlOutsideSnapshot {
	snap := &mysqlOutsideSnapshot{sortBuckets: sortBuckets, isUsed: isUsed}
	if len(ahead) > 0 {
		snap.ahead = make([]*models.Mock, 0, len(ahead))
		snap.aheadSet = make(map[string]struct{}, len(ahead))
		for _, am := range ahead {
			if am == nil {
				continue
			}
			snap.ahead = append(snap.ahead, am)
			if am.Name != "" {
				snap.aheadSet[am.Name] = struct{}{}
			}
		}
	}
	if len(pool) > 0 {
		snap.rawPool = pool
	}
	return snap
}

func (s *mysqlOutsideSnapshot) sortedPool() []*models.Mock {
	if s == nil || len(s.rawPool) == 0 {
		return nil
	}
	if !s.sortBuckets {
		return s.rawPool
	}
	s.poolOnce.Do(func() {
		s.pool = sortMySQLOutsideBucket(s.rawPool, s.isUsed)
	})
	return s.pool
}

func (s *mysqlOutsideSnapshot) buildQueryBuckets() mysqlBucketIndex {
	idx := mysqlBucketIndex{
		single: make(map[string]*models.Mock, len(s.rawPool)),
	}
	for _, m := range s.rawPool {
		if m == nil || m.Kind != models.MySQL {
			continue
		}
		var prevKey string
		for i := range m.Spec.MySQLRequests {
			r := &m.Spec.MySQLRequests[i]
			if r.Header == nil || r.Header.Type != comQuery {
				continue
			}
			qp, ok := r.Message.(*mysql.QueryPacket)
			if !ok || qp == nil {
				continue
			}
			k := queryIndexKey(fastSQLStatementIdentity(qp.Query))
			if i > 0 && k == prevKey {
				continue
			}
			prevKey = k
			if idx.multi != nil {
				if b, isMulti := idx.multi[k]; isMulti {
					idx.multi[k] = append(b, m)
					continue
				}
			}
			if first, exists := idx.single[k]; exists {
				if first == m {
					continue
				}
				if idx.multi == nil {
					idx.multi = make(map[string][]*models.Mock)
				}
				delete(idx.single, k)
				idx.multi[k] = []*models.Mock{first, m}
			} else {
				idx.single[k] = m
			}
		}
	}
	if s.sortBuckets {
		for k, b := range idx.multi {
			idx.multi[k] = sortMySQLOutsideBucket(b, s.isUsed)
		}
	}
	return idx
}

func (s *mysqlOutsideSnapshot) buildBuckets(keyFn func(*models.Mock) []string) mysqlBucketIndex {
	idx := mysqlBucketIndex{
		single: make(map[string]*models.Mock, len(s.rawPool)),
	}
	for _, m := range s.rawPool {
		if m == nil {
			continue
		}
		for _, k := range keyFn(m) {
			if idx.multi != nil {
				if b, isMulti := idx.multi[k]; isMulti {
					idx.multi[k] = append(b, m)
					continue
				}
			}
			if first, exists := idx.single[k]; exists {
				if idx.multi == nil {
					idx.multi = make(map[string][]*models.Mock)
				}
				delete(idx.single, k)
				idx.multi[k] = []*models.Mock{first, m}
			} else {
				idx.single[k] = m
			}
		}
	}
	if s.sortBuckets {
		for k, b := range idx.multi {
			idx.multi[k] = sortMySQLOutsideBucket(b, s.isUsed)
		}
	}
	return idx
}

func (s *mysqlOutsideSnapshot) ensureQuery() {
	if s == nil {
		return
	}
	s.queryOnce.Do(func() {
		s.byQuery = s.buildQueryBuckets()
	})
}

func (s *mysqlOutsideSnapshot) ensurePrepared() {
	if s == nil {
		return
	}
	s.prepOnce.Do(func() {
		s.byPrep = s.buildBuckets(preparedIndex.Keys)
	})
}

func (s *mysqlOutsideSnapshot) ensureExecute() {
	if s == nil {
		return
	}
	s.execOnce.Do(func() {
		for _, m := range s.rawPool {
			if m != nil && len(unnamedExecIndex.Keys(m)) > 0 {
				s.unnamedExec = true
				break
			}
		}
		if !s.unnamedExec {
			s.byExec = s.buildBuckets(executeIndex.Keys)
			stmts := make([]string, 0, len(s.byExec.single)+len(s.byExec.multi))
			for k := range s.byExec.single {
				if st := strings.TrimPrefix(k, keyExecute); st != "" {
					stmts = append(stmts, st)
				}
			}
			for k := range s.byExec.multi {
				if st := strings.TrimPrefix(k, keyExecute); st != "" {
					stmts = append(stmts, st)
				}
			}
			s.execStmts = stmts
		}
	})
}

func (s *mysqlOutsideSnapshot) hasOtherMatchingExecStmt(liveStmt string, allowReorder bool) bool {
	if s == nil || liveStmt == "" {
		return true
	}
	s.ensureExecute()
	if s.unnamedExec {
		return true
	}
	liveFold := foldKey(liveStmt)
	liveVerb := ""
	if allowReorder {
		liveVerb = firstASCIIWordUpper(liveStmt)
	}
	for _, st := range s.execStmts {
		if st == liveFold {
			continue
		}
		if sqlCouldDifferInDynamicTable(st, liveFold) {
			if pairs, ok := extractSQLDifferingTablePairs(st, liveFold); ok && len(pairs) > 0 {
				allStatic := true
				for _, tp := range pairs {
					if mysqlTablePairMayBeDynamic(tp[0], tp[1]) {
						allStatic = false
						break
					}
				}
				if !allStatic {
					return true
				}
			}
		}
		if allowReorder && liveVerb != "" && firstASCIIWordUpper(st) == liveVerb && sqlCouldDifferInReorderedWriteCols(st, liveFold) {
			return true
		}
	}
	return false
}

// mysqlTablePairMayBeDynamic reports whether two differing table names could
// plausibly be a dynamic table rename (dated/numbered/UUID/hex/weekday/month
// suffix or short random tag) rather than two static schema table names like
// list2357_flat_r vs list2357_nested_r whose differing segments are plain words.
func mysqlTablePairMayBeDynamic(a, b string) bool {
	if strings.EqualFold(a, b) {
		return false
	}
	la, lb := strings.ToLower(a), strings.ToLower(b)
	p := 0
	for p < len(la) && p < len(lb) && la[p] == lb[p] {
		p++
	}
	sa, sb := len(la), len(lb)
	for sa > p && sb > p && la[sa-1] == lb[sb-1] {
		sa--
		sb--
	}
	rawDA, rawDB := la[p:sa], lb[p:sb]
	// Expand p backward and sa/sb forward to identifier token delimiters
	// ('_', '-', '.') so shared leading/trailing letters in weekday, month, or
	// hex tokens are never sliced mid-word (e.g. events_tuesday vs
	// events_thursday -> "tuesday"/"thursday", events_january vs
	// events_february -> "january"/"february"), while static sibling words
	// (list2357_flat_r vs list2357_nested_r -> "flat"/"nested") stay isolated.
	isTableDelim := func(c byte) bool {
		return c == '_' || c == '-' || c == '.'
	}
	tp, tsa, tsb := p, sa, sb
	for tp > 0 && !isTableDelim(la[tp-1]) {
		tp--
	}
	for tsa < len(la) && !isTableDelim(la[tsa]) {
		tsa++
	}
	for tsb < len(lb) && !isTableDelim(lb[tsb]) {
		tsb++
	}
	da, db := la[tp:tsa], lb[tp:tsb]
	// Any digit in the differing part (dates, partitions, UUIDs, hex, counters)
	// stays eligible for full dynamic table evaluation.
	hasDigit := func(s string) bool {
		for i := 0; i < len(s); i++ {
			if s[i] >= '0' && s[i] <= '9' {
				return true
			}
		}
		return false
	}
	if hasDigit(da) || hasDigit(db) {
		return true
	}
	// If either full identifier is a plain ASCII word pair with no digits in
	// the differing portion, only keep weekday/month names or hex/random tags
	// (6+ pure hex chars) eligible; ordinary static words (flat vs nested)
	// cannot match as dynamic table names.
	isPlainLowerWord := func(s string) bool {
		if len(s) < 2 {
			return false
		}
		for i := 0; i < len(s); i++ {
			if (s[i] < 'a' || s[i] > 'z') && s[i] != '_' {
				return false
			}
		}
		return true
	}
	if !isPlainLowerWord(da) || !isPlainLowerWord(db) {
		return true
	}
	if (mysqlIsCalendarWordToken(da) && mysqlIsCalendarWordToken(db)) ||
		(mysqlIsCalendarWordToken(rawDA) && mysqlIsCalendarWordToken(rawDB)) {
		return true
	}
	// Pure hex tokens of length >= 6 (e.g. random hex suffix without digits)
	// stay eligible.
	isAllHex := func(s string) bool {
		if len(s) < 6 {
			return false
		}
		for i := 0; i < len(s); i++ {
			if s[i] < 'a' || s[i] > 'f' {
				return false
			}
		}
		return true
	}
	return isAllHex(da) || isAllHex(db) || isAllHex(rawDA) || isAllHex(rawDB)
}

func mysqlIsCalendarWordToken(s string) bool {
	switch strings.ToLower(strings.Trim(s, "_-")) {
	case "mon", "tue", "tues", "wed", "thu", "thur", "thurs", "fri", "sat", "sun",
		"monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday",
		"jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "sept", "oct", "nov", "dec",
		"january", "february", "march", "april", "june", "july", "august", "september", "october", "november", "december":
		return true
	}
	return false
}

func (s *mysqlOutsideSnapshot) lookupExecParam(key string) (*models.Mock, []*models.Mock) {
	if s == nil || key == "" {
		return nil, nil
	}
	s.execParamOnce.Do(func() {
		s.byExecParam = s.buildBuckets(executeParamIndex.Keys)
	})
	return s.byExecParam.lookup(key)
}

func (s *mysqlOutsideSnapshot) hasUnnamedExec(_ *mysqlOutsideCache) bool {
	if s == nil {
		return false
	}
	s.ensureExecute()
	return s.unnamedExec
}

var mysqlPrepShapeCacheHits atomic.Int64

// MySQLPrepShapeCacheHitsForTest returns the monotonic count of shared
// prepareShapeCandidates cache hits across callers.
func MySQLPrepShapeCacheHitsForTest() int64 {
	return mysqlPrepShapeCacheHits.Load()
}

// prepareShapeCandidates narrows a missed COM_STMT_PREPARE lookup by checking
// ONLY the distinct prepared SQL keys recorded in s.byPrep (O(distinct stmts)
// instead of walking every pinned PREPARE mock in fullPoolCandidates). Returns
// (cands, true) when narrowing is authoritative; len(cands)==0 proves no
// recorded COM_STMT_PREPARE in s can match liveStmt.
func (s *mysqlOutsideSnapshot) prepareShapeCandidates(liveStmt string, userBodyNoise map[string][]string) ([]*models.Mock, bool) {
	if s == nil || liveStmt == "" {
		return nil, false
	}
	if len(userBodyNoise) > 0 {
		return nil, false
	}
	s.ensurePrepared()
	s.prepShapeMu.Lock()
	defer s.prepShapeMu.Unlock()
	if s.prepShapeCache != nil {
		if cached, hit := s.prepShapeCache[liveStmt]; hit {
			mysqlPrepShapeCacheHits.Add(1)
			return cached, true
		}
	}
	liveMasked := maskSQLLiterals(liveStmt)
	var out []*models.Mock
	considerBucket := func(k string, first *models.Mock, list []*models.Mock) {
		if !strings.HasPrefix(k, keyPrepare) {
			return
		}
		recStmt := strings.TrimPrefix(k, keyPrepare)
		if recStmt == "" {
			return
		}
		matched := (liveMasked != "" && maskSQLLiterals(recStmt) == liveMasked) ||
			sqlCouldDifferInDynamicTable(recStmt, liveStmt) ||
			sqlCouldDifferInReorderedWriteCols(recStmt, liveStmt)
		if !matched {
			if first != nil && mysqlMockHasRequestMaskOrNoise(first) {
				matched = true
			} else {
				for _, m := range list {
					if m != nil && mysqlMockHasRequestMaskOrNoise(m) {
						matched = true
						break
					}
				}
			}
		}
		if !matched {
			return
		}
		if first != nil {
			out = append(out, first)
			return
		}
		const maxPerKey = 8
		if len(list) <= maxPerKey {
			out = append(out, list...)
			return
		}
		out = append(out, list[:maxPerKey]...)
	}
	for k, m := range s.byPrep.single {
		considerBucket(k, m, nil)
	}
	for k, list := range s.byPrep.multi {
		considerBucket(k, nil, list)
	}
	const maxPrepShapeCache = 256
	if s.prepShapeCache == nil {
		s.prepShapeCache = make(map[string][]*models.Mock, 16)
	} else if len(s.prepShapeCache) >= maxPrepShapeCache {
		clear(s.prepShapeCache)
	}
	s.prepShapeCache[liveStmt] = out
	return out, true
}

func (idx mysqlBucketIndex) lookup(key string) (*models.Mock, []*models.Mock) {
	if idx.multi != nil {
		if b, ok := idx.multi[key]; ok {
			return nil, b
		}
	}
	return idx.single[key], nil
}

func (s *mysqlOutsideSnapshot) lookup(kind mysqlOutsideIdxKind, key string, _ *mysqlOutsideCache) (*models.Mock, []*models.Mock) {
	if s == nil || key == "" {
		return nil, nil
	}
	switch kind {
	case mysqlOutsideIdxQuery:
		s.ensureQuery()
		return s.byQuery.lookup(queryIndexKey(key))
	case mysqlOutsideIdxPrepared:
		s.ensurePrepared()
		return s.byPrep.lookup(key)
	case mysqlOutsideIdxExecute:
		s.ensureExecute()
		return s.byExec.lookup(key)
	default:
		return nil, nil
	}
}

var mysqlDisableOutsideShapeIndex atomic.Bool

// SetDisableOutsideShapeIndexForTest toggles the outside-of-test query shape
// index on or off so tests can compare indexed and unindexed matching side by
// side on identical requests and pools.
func SetDisableOutsideShapeIndexForTest(disable bool) {
	mysqlDisableOutsideShapeIndex.Store(disable)
}

type mysqlOutsideQueryShapeDBSlot struct {
	firstVal string
	multi    bool
}

type mysqlOutsideQueryShapeBucket struct {
	template   string
	sampleSQL  string
	sampleMock *models.Mock
	mocks      []*models.Mock
	sortOnce   sync.Once
	sorted     []*models.Mock
	litCount   int

	hasNoise                bool
	allNoAttributes         bool
	allPlainOKNoData        bool
	uniformRawSlot0         bool
	prefix0                 string
	suffix0                 string
	slot0AllPlainNonDateInt bool
	allDBsMultiValSlot0     bool
	multiValSlot0ByDB       map[string]bool
	dbSlotTracker           map[string]*mysqlOutsideQueryShapeDBSlot
}

func (b *mysqlOutsideQueryShapeBucket) orderedMocks(sortBucket bool) []*models.Mock {
	if b == nil {
		return nil
	}
	if !sortBucket || len(b.mocks) <= 1 {
		return b.mocks
	}
	b.sortOnce.Do(func() {
		b.sorted = sortMySQLOutsideBucket(b.mocks, nil)
	})
	return b.sorted
}

type mysqlOutsideQueryShapeIndex struct {
	byTemplate         map[string]*mysqlOutsideQueryShapeBucket
	byMask             map[string][]*mysqlOutsideQueryShapeBucket
	byTableAgnostic    map[string][]*mysqlOutsideQueryShapeBucket
	byReorderKey       map[string][]*models.Mock
	buckets            []*mysqlOutsideQueryShapeBucket
	unparsed           []*models.Mock
	hasWholeQueryNoise bool
	cmdMySQLCount      int
}

// fastMaskAndExtractLiterals performs a single pass identical to
// maskSQLLiterals while also recording each masked literal's raw slice bounds.
func fastMaskAndExtractLiterals(sql string) (masked string, litStarts, litEnds []int, hasComment bool) {
	var b strings.Builder
	b.Grow(len(sql))
	for i := 0; i < len(sql); {
		c := sql[i]
		switch {
		case c == '`':
			j := scanQuoted(sql, i, '`')
			b.WriteString(sql[i:j])
			i = j
		case c == '"':
			j := scanQuoted(sql, i, '"')
			if j >= i+2 && sql[j-1] == '"' && precededBySQLKeywordFold(sql[:i], "INFILE") {
				litStarts = append(litStarts, i)
				litEnds = append(litEnds, j)
				b.WriteString("?s")
				i = j
				continue
			}
			b.WriteString(sql[i:j])
			i = j
		case c == '\'':
			j := scanQuoted(sql, i, c)
			litStarts = append(litStarts, i)
			litEnds = append(litEnds, j)
			b.WriteString("?s")
			i = j
		case c == '/' && i+1 < len(sql) && sql[i+1] == '*':
			hasComment = true
			if closeAt := strings.Index(sql[i+2:], "*/"); closeAt >= 0 {
				end := i + 2 + closeAt + 2
				b.WriteString(sql[i:end])
				i = end
				continue
			}
			b.WriteString(sql[i:])
			i = len(sql)
		case isSignedNumericLiteralStart(sql, i):
			j := scanSignedNumericLiteral(sql, i)
			if j < len(sql) && isIdentByte(sql[j]) {
				b.WriteByte(c)
				i++
				continue
			}
			litStarts = append(litStarts, i)
			litEnds = append(litEnds, j)
			b.WriteString("?n")
			i = j
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String(), litStarts, litEnds, hasComment
}

// tableAgnosticTemplateKey replaces every table name in a Vitess queryShape
// template with a positional sentinel (matching extractSQLDifferingTablePairs)
// while keeping database qualifiers, columns, joins, clauses, and literal
// placeholders intact.
func tableAgnosticTemplateKey(template string) (key string) {
	if template == "" {
		return ""
	}
	defer func() {
		if r := recover(); r != nil {
			key = ""
		}
	}()
	p := getReadOnlyParser()
	if p == nil {
		return ""
	}
	stmt, err := p.Parse(template)
	if err != nil {
		return ""
	}
	tableCount := 0
	rewritten := sqlparser.Rewrite(stmt, func(cursor *sqlparser.Cursor) bool {
		switch tn := cursor.Node().(type) {
		case sqlparser.TableName:
			if !tn.Name.IsEmpty() {
				repl := tn
				if !repl.Qualifier.IsEmpty() {
					repl.Qualifier = sqlparser.NewIdentifierCS(strings.ToLower(repl.Qualifier.String()))
				}
				repl.Name = sqlparser.NewIdentifierCS("__keploy_dyn_tbl_" + strconv.Itoa(tableCount))
				tableCount++
				cursor.Replace(repl)
			}
		case *sqlparser.TableName:
			if tn != nil && !tn.Name.IsEmpty() {
				repl := *tn
				if !repl.Qualifier.IsEmpty() {
					repl.Qualifier = sqlparser.NewIdentifierCS(strings.ToLower(repl.Qualifier.String()))
				}
				repl.Name = sqlparser.NewIdentifierCS("__keploy_dyn_tbl_" + strconv.Itoa(tableCount))
				tableCount++
				cursor.Replace(&repl)
			}
		}
		return true
	}, nil)
	if tableCount == 0 {
		return ""
	}
	return sqlparser.String(rewritten)
}

// mysqlReorderIndexKey returns the (verb, primary-table) index key when sql
// satisfies the pre-conditions of sqlCouldDifferInReorderedWriteCols.
func mysqlReorderIndexKey(sql string) string {
	if sql == "" {
		return ""
	}
	v := firstASCIIWordUpper(sql)
	switch v {
	case "UPDATE":
		if strings.IndexByte(sql, ',') < 0 && !hasWhereAnd(sql) {
			return ""
		}
	case "SELECT", "DELETE", "WITH":
		if !hasWhereAnd(sql) {
			return ""
		}
	case "INSERT", "REPLACE":
		if strings.IndexByte(sql, ',') < 0 || strings.IndexByte(sql, '(') < 0 {
			return ""
		}
	default:
		return ""
	}
	tbl := stripSQLTableName(firstSQLTableToken(sql))
	if tbl == "" {
		return ""
	}
	return v + "\x00" + strings.ToLower(tbl)
}

func mockHasWholeQueryNoise(m *models.Mock) bool {
	if m == nil {
		return false
	}
	for _, n := range m.Noise {
		ln := strings.ToLower(strings.TrimSpace(n))
		if ln == "body" || ln == "query" || ln == "body.query" || ln == "request.body" || ln == "body.query.template" {
			return true
		}
	}
	if len(m.Noise) > 0 {
		p := placesOf(m)
		if p.whole || p.statement {
			return true
		}
	}
	for k := range m.Spec.ReqBodyNoise {
		if k == "body.query" || k == "body.query.template" || k == "query" {
			return true
		}
	}
	return false
}

func (s *mysqlOutsideSnapshot) ensureQueryShapes() *mysqlOutsideQueryShapeIndex {
	if s == nil {
		return nil
	}
	s.shapeOnce.Do(func() {
		idx := &mysqlOutsideQueryShapeIndex{
			byTemplate:      make(map[string]*mysqlOutsideQueryShapeBucket, 16),
			byMask:          make(map[string][]*mysqlOutsideQueryShapeBucket, 16),
			byTableAgnostic: make(map[string][]*mysqlOutsideQueryShapeBucket, 16),
			byReorderKey:    make(map[string][]*models.Mock, 8),
		}
		type rawMaskProto struct {
			shape       *queryShape
			exactLitsOK bool
		}
		maskProtos := make(map[string]*rawMaskProto, 32)
		maskBucketSeen := make(map[string]map[*mysqlOutsideQueryShapeBucket]struct{}, 32)
		tableBucketSeen := make(map[string]map[*mysqlOutsideQueryShapeBucket]struct{}, 32)

		registerBucket := func(tpl, sampleSQL string, sampleMock *models.Mock, litCount int, rawMask string) *mysqlOutsideQueryShapeBucket {
			b := idx.byTemplate[tpl]
			if b == nil {
				b = &mysqlOutsideQueryShapeBucket{
					template:                tpl,
					sampleSQL:               sampleSQL,
					sampleMock:              sampleMock,
					litCount:                litCount,
					allNoAttributes:         true,
					allPlainOKNoData:        true,
					slot0AllPlainNonDateInt: litCount == 1,
					dbSlotTracker:           make(map[string]*mysqlOutsideQueryShapeDBSlot, 2),
				}
				idx.byTemplate[tpl] = b
				idx.buckets = append(idx.buckets, b)
				if taKey := tableAgnosticTemplateKey(tpl); taKey != "" {
					seen := tableBucketSeen[taKey]
					if seen == nil {
						seen = make(map[*mysqlOutsideQueryShapeBucket]struct{}, 2)
						tableBucketSeen[taKey] = seen
					}
					if _, dup := seen[b]; !dup {
						seen[b] = struct{}{}
						idx.byTableAgnostic[taKey] = append(idx.byTableAgnostic[taKey], b)
					}
				}
			}
			if rawMask != "" {
				seen := maskBucketSeen[rawMask]
				if seen == nil {
					seen = make(map[*mysqlOutsideQueryShapeBucket]struct{}, 2)
					maskBucketSeen[rawMask] = seen
				}
				if _, dup := seen[b]; !dup {
					seen[b] = struct{}{}
					idx.byMask[rawMask] = append(idx.byMask[rawMask], b)
				}
			}
			return b
		}

		for _, m := range s.rawPool {
			if m == nil || m.Kind != models.MySQL {
				continue
			}
			if !skippedAtCommandPhase(m) {
				idx.cmdMySQLCount++
			}
			if mockHasWholeQueryNoise(m) {
				idx.hasWholeQueryNoise = true
			}
			var qPacket *mysql.QueryPacket
			qCount := 0
			for i := range m.Spec.MySQLRequests {
				r := &m.Spec.MySQLRequests[i]
				if r.Header == nil || r.Header.Type != comQuery {
					continue
				}
				if qp, ok := r.Message.(*mysql.QueryPacket); ok && qp != nil {
					if qCount == 0 {
						qPacket = qp
					}
					qCount++
				}
			}
			if qCount == 0 {
				continue
			}
			if qCount > 1 || legacyRecordedQuery(qPacket) {
				idx.unparsed = append(idx.unparsed, m)
				continue
			}
			recSQL := qPacket.Query
			recID := fastSQLStatementIdentity(recSQL)
			if recID == "" {
				idx.unparsed = append(idx.unparsed, m)
				continue
			}
			if rk := mysqlReorderIndexKey(recID); rk != "" {
				idx.byReorderKey[rk] = append(idx.byReorderKey[rk], m)
			}
			rawMask, litStarts, litEnds, hasComment := fastMaskAndExtractLiterals(recID)
			proto, seenProto := maskProtos[rawMask]
			var shape *queryShape
			var fastLit0 string
			var fastLit0Valid bool
			if !seenProto {
				shape = extractQueryShape(recSQL)
				exactOK := false
				if shape != nil && shape.ok && !hasComment && len(litStarts) == len(shape.literals) {
					exactOK = true
					for k := range litStarts {
						if unquoteSQLLiteral(recID[litStarts[k]:litEnds[k]]) != unquoteSQLLiteral(shape.literals[k]) {
							exactOK = false
							break
						}
					}
				}
				proto = &rawMaskProto{shape: shape, exactLitsOK: exactOK}
				maskProtos[rawMask] = proto
				if exactOK && len(litStarts) == 1 {
					fastLit0 = unquoteSQLLiteral(recID[litStarts[0]:litEnds[0]])
					fastLit0Valid = true
				}
			} else if proto.exactLitsOK && !hasComment && proto.shape != nil && proto.shape.ok && len(litStarts) == len(proto.shape.literals) {
				shape = proto.shape
				if len(litStarts) == 1 {
					fastLit0 = unquoteSQLLiteral(recID[litStarts[0]:litEnds[0]])
					fastLit0Valid = true
				}
			} else {
				shape = extractQueryShape(recSQL)
			}
			if shape == nil || !shape.ok {
				idx.unparsed = append(idx.unparsed, m)
				continue
			}
			b := registerBucket(shape.template, recID, m, len(shape.literals), rawMask)
			firstInBucket := len(b.mocks) == 0
			b.mocks = append(b.mocks, m)
			if s.sortBuckets && !firstInBucket && mysqlOutsideOrderLess(m, b.sampleMock) {
				b.sampleMock = m
				b.sampleSQL = recID
			}
			if mysqlMockHasRequestMaskOrNoise(m) {
				b.hasNoise = true
			}
			if len(qPacket.Parameters) > 0 {
				b.allNoAttributes = false
			}
			if b.allPlainOKNoData && !mysqlMockIsPlainOKNoData(m) {
				b.allPlainOKNoData = false
			}
			if b.litCount == 1 {
				var lit0 string
				if fastLit0Valid {
					lit0 = fastLit0
				} else if len(shape.literals) == 1 {
					lit0 = unquoteSQLLiteral(shape.literals[0])
				}
				if b.slot0AllPlainNonDateInt && !isMySQLPlainNonDateInt(lit0) {
					b.slot0AllPlainNonDateInt = false
				}
				if firstInBucket {
					if fastLit0Valid && !hasComment && len(litStarts) == 1 {
						b.uniformRawSlot0 = true
						b.prefix0 = recID[:litStarts[0]]
						b.suffix0 = recID[litEnds[0]:]
					}
				} else if b.uniformRawSlot0 {
					if !fastLit0Valid || hasComment || len(litStarts) != 1 ||
						!strings.HasPrefix(recID, b.prefix0) ||
						!strings.HasSuffix(recID, b.suffix0) ||
						len(recID) < len(b.prefix0)+len(b.suffix0) {
						b.uniformRawSlot0 = false
					}
				}
				dbKey := strings.ToLower(strings.TrimSpace(m.Spec.Metadata["database"]))
				tr := b.dbSlotTracker[dbKey]
				if tr == nil {
					b.dbSlotTracker[dbKey] = &mysqlOutsideQueryShapeDBSlot{firstVal: lit0}
				} else if !tr.multi && tr.firstVal != lit0 {
					tr.multi = true
				}
			}
		}

		// Finalize per-DB multi-value flags; bucket slices sort lazily on first
		// non-fast-rejected read so 10k-recording buckets that fast-reject do
		// not pay O(N log N) sorting up front.
		for _, b := range idx.buckets {
			if b.litCount == 1 && len(b.dbSlotTracker) > 0 {
				allMulti := true
				b.multiValSlot0ByDB = make(map[string]bool, len(b.dbSlotTracker))
				for dbKey, tr := range b.dbSlotTracker {
					b.multiValSlot0ByDB[dbKey] = tr.multi
					if !tr.multi {
						allMulti = false
					}
				}
				b.allDBsMultiValSlot0 = allMulti
			}
			b.dbSlotTracker = nil
		}
		if s.sortBuckets {
			for rk, slice := range idx.byReorderKey {
				if len(slice) > 1 {
					idx.byReorderKey[rk] = sortMySQLOutsideBucket(slice, nil)
				}
			}
			if len(idx.unparsed) > 1 {
				idx.unparsed = sortMySQLOutsideBucket(idx.unparsed, nil)
			}
		}
		s.queryShapes = idx
	})
	return s.queryShapes
}

func (s *mysqlOutsideSnapshot) commandPhaseMySQLCount() int {
	if s == nil {
		return 0
	}
	if idx := s.ensureQueryShapes(); idx != nil {
		return idx.cmdMySQLCount
	}
	return 0
}

func (s *mysqlOutsideSnapshot) redactedPlaces() redactedPlaces {
	if s == nil || len(s.rawPool) == 0 {
		return redactedPlaces{}
	}
	s.redactedOnce.Do(func() {
		s.cachedRedacted = poolPlaces(s.rawPool)
	})
	return s.cachedRedacted
}

func (b *mysqlOutsideQueryShapeBucket) canFastRejectSameTemplateRead(
	mockDb integrations.MockMemDb,
	liveID string,
	liveMask string,
	liveShape *queryShape,
	liveReadsAttributes bool,
	isWrite bool,
	exactByQueryMissed bool,
	decodeCtx *wire.DecodeContext,
	userBodyNoise map[string][]string,
	outsideSecondLook bool,
	slEval *mysqlOutsideSecondLookEval,
) bool {
	if b == nil || len(b.mocks) < 16 || !exactByQueryMissed || liveReadsAttributes {
		return false
	}
	if isWrite && !b.allPlainOKNoData {
		return false
	}
	if b.hasNoise || !b.allNoAttributes || b.litCount != 1 || !b.slot0AllPlainNonDateInt || !b.uniformRawSlot0 {
		return false
	}
	if len(userBodyNoise) > 0 {
		return false
	}
	if liveShape == nil || !liveShape.ok || len(liveShape.literals) != 1 || liveShape.comments != "" {
		return false
	}
	if !strings.HasPrefix(liveID, b.prefix0) || !strings.HasSuffix(liveID, b.suffix0) || len(liveID) < len(b.prefix0)+len(b.suffix0) {
		return false
	}
	lv := unquoteSQLLiteral(liveShape.literals[0])
	if !isMySQLPlainNonDateInt(lv) || mysqlPlainIntSlotMayBeCalendarUnit(liveID, false, 0, lv, lv) {
		return false
	}
	if len(lookupMySQLShapeReqBodyNoise(mockDb, comQuery, liveMask, nil)) > 0 {
		return false
	}
	var roles []mysqlOutsideSlotRole
	var hasRowKey, rolesOK bool
	var liveDB string
	var liveDBInSet bool
	if mockDb != nil {
		if _, hasOCP := mockDb.(integrations.DynamicValObservedChangingProvider); hasOCP {
			return false
		}
		if !outsideSecondLook && !integrations.IsOutsideTest(mockDb) {
			if inbound, unread := integrations.InboundOriginOf(mockDb); unread || (inbound != nil && (inbound.FromOutside(lv) || len(inbound.LookupInboundRecHashes(lv)) > 0)) {
				return false
			}
		}
	}
	roles, hasRowKey, rolesOK = classifyMySQLOutsideSlotRoles(liveID, false)
	liveDB, _ = mysqlLiveDBAndUser(decodeCtx)
	if liveDB != "" {
		liveDBInSet = mysqlSetHasRecordedDB(mockDb, liveDB)
	}
	role := mysqlSlotRoleUnknown
	if rolesOK && len(roles) > 0 {
		role = roles[0]
	}
	if role == mysqlSlotRoleFilter && hasRowKey {
		return false
	}
	if !isWrite && outsideSecondLook && isMySQLAtAppStart(mockDb) {
		if !b.allDBsMultiValSlot0 {
			if liveDB == "" || !liveDBInSet || mysqlSQLAllTablesSchemaQualified(liveID) {
				return false
			}
			if !b.multiValSlot0ByDB[strings.ToLower(liveDB)] {
				return false
			}
		}
	}
	return true
}

func (s *mysqlOutsideSnapshot) queryShapeCandidates(
	mockDb integrations.MockMemDb,
	liveID string,
	live *liveQuery,
	liveReadsAttributes bool,
	isWrite bool,
	exactByQueryMissed bool,
	sameStatementOnly bool,
	outsideWriteStrict bool,
	outsideSecondLook bool,
	decodeCtx *wire.DecodeContext,
	userBodyNoise map[string][]string,
	slEval *mysqlOutsideSecondLookEval,
) (cands []*models.Mock, useShape bool) {
	if s == nil || mysqlDisableOutsideShapeIndex.Load() {
		return nil, false
	}
	idx := s.ensureQueryShapes()
	if idx == nil {
		return nil, false
	}
	if !outsideSecondLook && (idx.hasWholeQueryNoise || len(userBodyNoise) > 0) {
		return nil, false
	}
	var liveShape *queryShape
	if slEval != nil && slEval.liveShape != nil {
		liveShape = slEval.liveShape
	} else {
		liveShape = extractQueryShape(liveID)
	}
	if liveShape == nil || !liveShape.ok {
		if outsideSecondLook {
			// slEval.allowed always returns false when !liveShape.ok.
			return nil, true
		}
		return nil, false
	}
	liveMask := live.maskedLiterals()

	var slicesToMerge [][]*models.Mock
	seenBuckets := make(map[*mysqlOutsideQueryShapeBucket]struct{}, 4)

	// 1. Exact Vitess template bucket.
	if b := idx.byTemplate[liveShape.template]; b != nil {
		seenBuckets[b] = struct{}{}
		if !b.canFastRejectSameTemplateRead(
			mockDb, liveID, liveMask, liveShape, liveReadsAttributes, isWrite,
			exactByQueryMissed, decodeCtx, userBodyNoise,
			outsideSecondLook, slEval,
		) {
			slicesToMerge = append(slicesToMerge, b.orderedMocks(s.sortBuckets))
		}
	}

	// 2. Same literal-masked shape (catches unary-sign / whitespace variants).
	if !outsideSecondLook {
		for _, b := range idx.byMask[liveMask] {
			if _, dup := seenBuckets[b]; dup {
				continue
			}
			seenBuckets[b] = struct{}{}
			slicesToMerge = append(slicesToMerge, b.orderedMocks(s.sortBuckets))
		}
	}

	// 3. Dynamic renamed-table buckets (checked ONCE per distinct template).
	if taKey := tableAgnosticTemplateKey(liveShape.template); taKey != "" {
		for _, b := range idx.byTableAgnostic[taKey] {
			if _, dup := seenBuckets[b]; dup {
				continue
			}
			if b.litCount != len(liveShape.literals) && outsideSecondLook {
				continue
			}
			if sqlCouldDifferInDynamicTable(b.sampleSQL, liveID) {
				seenBuckets[b] = struct{}{}
				slicesToMerge = append(slicesToMerge, b.orderedMocks(s.sortBuckets))
			}
		}
	}

	// 4. Reordered write columns / WHERE AND (Pass 1 only).
	if !outsideSecondLook && (sameStatementOnly || outsideWriteStrict) {
		if rk := mysqlReorderIndexKey(liveID); rk != "" {
			if rMocks := idx.byReorderKey[rk]; len(rMocks) > 0 {
				slicesToMerge = append(slicesToMerge, rMocks)
			}
		}
	}

	// 5. Unparseable / multi-request / legacy recordings (Pass 1 only).
	if !outsideSecondLook && len(idx.unparsed) > 0 {
		slicesToMerge = append(slicesToMerge, idx.unparsed)
	}

	switch len(slicesToMerge) {
	case 0:
		return nil, true
	case 1:
		return slicesToMerge[0], true
	default:
		total := 0
		for _, sl := range slicesToMerge {
			total += len(sl)
		}
		merged := make([]*models.Mock, 0, total)
		seenMocks := make(map[*models.Mock]struct{}, total)
		for _, sl := range slicesToMerge {
			for _, m := range sl {
				if _, dup := seenMocks[m]; dup {
					continue
				}
				seenMocks[m] = struct{}{}
				merged = append(merged, m)
			}
		}
		if s.sortBuckets && len(merged) > 1 {
			merged = sortMySQLOutsideBucket(merged, nil)
		}
		return merged, true
	}
}

func (s *mysqlOutsideSnapshot) nearestRepresentative(liveStatement string) (mock *models.Mock, query string, prefix int) {
	if s == nil || liveStatement == "" {
		return nil, "", 0
	}
	idx := s.ensureQueryShapes()
	if idx == nil {
		return nil, "", 0
	}
	for _, b := range idx.buckets {
		if b == nil || b.sampleMock == nil || b.sampleSQL == "" {
			continue
		}
		if n := commonPrefixLen(liveStatement, b.sampleSQL); n > prefix {
			prefix, mock, query = n, b.sampleMock, queryMockSQL(b.sampleMock)
		}
	}
	for _, m := range idx.unparsed {
		q := queryMockSQL(m)
		if q == "" {
			continue
		}
		id := fastSQLStatementIdentity(q)
		if n := commonPrefixLen(liveStatement, id); n > prefix {
			prefix, mock, query = n, m, q
		}
	}
	return mock, query, prefix
}

type mysqlOutsideBuildCall struct {
	done    chan struct{}
	snap    *mysqlOutsideSnapshot
	outside bool
}

type mysqlOutsideCache struct {
	mu           sync.Mutex
	armed        bool
	stagingEpoch uint64
	hasRev       bool
	rev          uint64
	outside      bool
	snap         *mysqlOutsideSnapshot
	inFlight     map[uint64]*mysqlOutsideBuildCall
	used         map[string]struct{}
	deleted      map[string]struct{}
	hasMarks     atomic.Bool
	builds       int64
}

func (c *mysqlOutsideCache) dropAll() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.armed = false
	c.stagingEpoch = 0
	c.hasRev = false
	c.rev = 0
	c.outside = false
	c.snap = nil
	c.used = nil
	c.deleted = nil
	c.hasMarks.Store(false)
	c.mu.Unlock()
}

func (c *mysqlOutsideCache) armWhenRestaged(db integrations.MockMemDb) {
	integrations.WhenRestaged(db, mysqlOutsideCacheSlot{}, func() {
		c.dropAll()
	})
}

func (c *mysqlOutsideCache) retainedCount() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	n := len(c.used) + len(c.deleted)
	if c.snap != nil {
		n++
	}
	c.mu.Unlock()
	return n
}

func (c *mysqlOutsideCache) isDeleted(name string) bool {
	if c == nil || name == "" || !c.hasMarks.Load() {
		return false
	}
	c.mu.Lock()
	_, ok := c.deleted[name]
	c.mu.Unlock()
	return ok
}

func (c *mysqlOutsideCache) markUsed(name string) {
	if c == nil || name == "" {
		return
	}
	c.mu.Lock()
	if c.used == nil {
		c.used = make(map[string]struct{})
	}
	c.used[name] = struct{}{}
	c.hasMarks.Store(true)
	c.mu.Unlock()
}

func (c *mysqlOutsideCache) markDeleted(name string) {
	if c == nil || name == "" {
		return
	}
	c.mu.Lock()
	if c.deleted == nil {
		c.deleted = make(map[string]struct{})
	}
	c.deleted[name] = struct{}{}
	c.hasMarks.Store(true)
	c.mu.Unlock()
}

func (c *mysqlOutsideCache) buildCount() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	n := c.builds
	c.mu.Unlock()
	return n
}

func mysqlOutsideSnapshotUsed(db integrations.MockMemDb, name string) bool {
	if name == "" {
		return false
	}
	return integrations.IsOutsidePoolUsed(db, name) ||
		integrations.OutsideUsedBetween(db, name) ||
		integrations.PoolOwnedClaimed(db, name)
}

// yieldOrdered yields a sorted-ascending bucket with unused recordings first
// (in ascending recorded order) and already-used recordings last (in
// descending recorded order, newest first), skipping delete-door-spent slots.
// Consults the cache's local marks alongside IsOutsidePoolUsed,
// OutsideUsedBetween, and MySQL's replay-served ledger so recordings consumed
// inside an earlier test window are immediately ordered behind unused
// recordings even when the cached snapshot was built before that test ran.
func (c *mysqlOutsideCache) yieldOrdered(db integrations.MockMemDb, sorted []*models.Mock, yield func(*models.Mock) bool) bool {
	if len(sorted) == 0 {
		return true
	}
	hasLocal := c != nil && c.hasMarks.Load()
	if len(sorted) == 1 {
		m := sorted[0]
		if m == nil {
			return true
		}
		if hasLocal && c.isDeleted(m.Name) {
			return true
		}
		return yield(m)
	}
	var unused []*models.Mock
	var used []*models.Mock
	var localUsed, localDel map[string]struct{}
	if hasLocal {
		c.mu.Lock()
		localUsed = c.used
		localDel = c.deleted
		for _, m := range sorted {
			if m == nil {
				continue
			}
			if _, del := localDel[m.Name]; del {
				continue
			}
			if _, u := localUsed[m.Name]; u || mysqlOutsideSnapshotUsed(db, m.Name) {
				used = append(used, m)
				continue
			}
			unused = append(unused, m)
		}
		c.mu.Unlock()
	} else {
		for _, m := range sorted {
			if m == nil {
				continue
			}
			if mysqlOutsideSnapshotUsed(db, m.Name) {
				used = append(used, m)
				continue
			}
			unused = append(unused, m)
		}
	}
	var changedUsed []*models.Mock
	if len(unused) > 0 {
		unused, changedUsed = mysqlOutsideFilterChangedUsed(db, unused)
	}
	for _, m := range unused {
		if !yield(m) {
			return false
		}
	}
	// Yield changed-ledger used mocks in recorded chronological order after
	// unused mocks so callers that reverse used candidates for repeat-last
	// (such as filterMySQLOutsideUnownedCands) do not double-reverse them.
	for _, m := range changedUsed {
		if !yield(m) {
			return false
		}
	}
	for i := len(used) - 1; i >= 0; i-- {
		if !yield(used[i]) {
			return false
		}
	}
	return true
}

func getMySQLOutsideSnapshot(db integrations.MockMemDb) (*mysqlOutsideSnapshot, bool, *mysqlOutsideCache) {
	if !integrations.IsOutsideTest(db) {
		return nil, false, nil
	}
	rev, hasRev := integrations.OutsidePoolRevision(db, models.MySQL)
	canCache := hasRev && rev != 0 && integrations.KeptGeneration(rev)
	if canCache {
		if kept, ok := integrations.Keep(db, mysqlOutsideCacheSlot{}, func() any {
			return &mysqlOutsideCache{}
		}); ok {
			cache := kept.(*mysqlOutsideCache)
			cache.mu.Lock()
			if cache.hasRev && cache.rev == rev {
				snap, outside := cache.snap, cache.outside
				cache.mu.Unlock()
				return snap, outside, cache
			}
			if inflight := cache.inFlight[rev]; inflight != nil {
				cache.mu.Unlock()
				<-inflight.done
				return inflight.snap, inflight.outside, cache
			}
			call := &mysqlOutsideBuildCall{done: make(chan struct{})}
			if cache.inFlight == nil {
				cache.inFlight = make(map[uint64]*mysqlOutsideBuildCall)
			}
			cache.inFlight[rev] = call
			needArm := !cache.armed
			if needArm {
				cache.armed = true
			}
			cache.mu.Unlock()
			completed := false
			defer func() {
				if !completed {
					cache.mu.Lock()
					delete(cache.inFlight, rev)
					cache.mu.Unlock()
					close(call.done)
				}
			}()

			if needArm {
				cache.armWhenRestaged(db)
			}

			pool, ahead, ok := integrations.OutsideTestPool(db, models.MySQL)
			var snap *mysqlOutsideSnapshot
			var storeUsed map[string]struct{}
			if ok {
				snap = buildMySQLOutsideSnapshot(pool, ahead, true, nil)
				for _, m := range pool {
					if m != nil && mysqlOutsideSnapshotUsed(db, m.Name) {
						if storeUsed == nil {
							storeUsed = make(map[string]struct{})
						}
						storeUsed[m.Name] = struct{}{}
					}
				}
			}
			postRev, postHasRev := integrations.OutsidePoolRevision(db, models.MySQL)
			epoch := mysqlOutsideNoticeEpoch(db)
			cache.mu.Lock()
			delete(cache.inFlight, rev)
			if postHasRev && postRev != 0 && postRev == rev && integrations.KeptGeneration(postRev) {
				if !cache.hasRev || cache.rev != rev || epoch != cache.stagingEpoch {
					cache.used = storeUsed
					cache.deleted = nil
					cache.stagingEpoch = epoch
				}
				cache.hasMarks.Store(len(cache.used) > 0 || len(cache.deleted) > 0)
				cache.hasRev = true
				cache.rev = rev
				cache.outside = ok
				cache.snap = snap
				if ok {
					cache.builds++
				}
			}
			cache.mu.Unlock()
			call.snap = snap
			call.outside = ok
			completed = true
			close(call.done)
			return snap, ok, cache
		}
	}
	// When the store cannot cache the pool revision (rev == 0, non-keepable
	// generation such as ElsewhereGeneration/RestagedGeneration, or exact
	// serving off), keep nothing on the store: partition unused (ascending
	// recorded order) before store-used (latest placed first) directly from
	// OutsideTestPool so every scope stays isolated with 1,2,3,3,3 ordering.
	pool, ahead, ok := integrations.OutsideTestPool(db, models.MySQL)
	var snap *mysqlOutsideSnapshot
	if ok {
		_, canPoolUsed := db.(integrations.OutsidePoolUsedChecker)
		_, canBetweenUsed := db.(integrations.OutsideUsedBetweenReader)
		if canPoolUsed || canBetweenUsed {
			snap = buildMySQLOutsideSnapshot(pool, ahead, true, func(name string) bool {
				return mysqlOutsideSnapshotUsed(db, name)
			})
		} else {
			snap = buildMySQLOutsideSnapshot(pool, ahead, false, nil)
		}
	}
	return snap, ok, nil
}

type mysqlSessionShapeCacheSlot struct{}

var mysqlSessionShapeFastRejectCount atomic.Uint64

type mysqlSessionShapeKey struct {
	view    uint64
	structG uint64
	sessRev uint64
}

type mysqlSessionShapeEntry struct {
	gen  mysqlSessionShapeKey
	snap *mysqlOutsideSnapshot
}

type mysqlSessionShapeFlight struct {
	done chan struct{}
	gen  mysqlSessionShapeKey
	snap *mysqlOutsideSnapshot
}

type mysqlSessionShapeCache struct {
	mu       sync.Mutex
	armed    bool
	byTest   map[string]mysqlSessionShapeEntry
	hooked   map[string]bool
	inFlight map[string]*mysqlSessionShapeFlight
}

func (c *mysqlSessionShapeCache) dropTest(testName string) {
	if c == nil || testName == "" {
		return
	}
	c.mu.Lock()
	delete(c.byTest, testName)
	delete(c.hooked, testName)
	delete(c.inFlight, testName)
	c.mu.Unlock()
}

func (c *mysqlSessionShapeCache) dropAll() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.armed = false
	c.byTest = nil
	c.hooked = nil
	c.inFlight = nil
	c.mu.Unlock()
}

// getMySQLSessionShapeSnapshot caches a query-shape index over the open test's
// session/worker view for in-test COM_QUERY shape-keyed misses so repeated
// never-recorded calls inside an open test do not rescan the entire session
// pool on every miss. The snapshot belongs strictly to openTestName (never
// shared across tests) and is dropped on AtViewEnd and WhenRestaged.
var mysqlSessionShapeBuildCount atomic.Int64

// MySQLSessionShapeBuildCountForTest returns the cumulative number of
// getMySQLSessionShapeSnapshot rebuilds for counter regression tests.
func MySQLSessionShapeBuildCountForTest() int64 {
	return mysqlSessionShapeBuildCount.Load()
}

func mysqlSessionShapeKeyFor(db integrations.MockMemDb) (mysqlSessionShapeKey, bool) {
	if db == nil {
		return mysqlSessionShapeKey{}, false
	}
	type sessRevReader interface {
		SessionStructuralRevisionByKind(models.Kind) uint64
	}
	var sessRev uint64
	if sr, ok := db.(sessRevReader); ok {
		sessRev = sr.SessionStructuralRevisionByKind(models.MySQL)
	} else if root := unwrapMySQLRootMockDb(db); root != nil {
		if sr, ok := root.(sessRevReader); ok {
			sessRev = sr.SessionStructuralRevisionByKind(models.MySQL)
		}
	}
	if sg, okSG := db.(integrations.StructuralStagingGenerationReader); okSG {
		if _, okVE := db.(integrations.ViewEnd); okVE {
			if sGen := sg.StructuralStagingGeneration(); sGen != 0 {
				var vGen uint64
				if sh, okSh := integrations.SharedGenerationOf(db, models.MySQL); okSh {
					vGen = sh.View
				}
				return mysqlSessionShapeKey{view: vGen, structG: sGen, sessRev: sessRev}, true
			}
		}
	}
	if sh, okSh := integrations.SharedGenerationOf(db, models.MySQL); okSh && (sh.View != 0 || sh.Store != 0) {
		return mysqlSessionShapeKey{view: sh.View, structG: sh.Store, sessRev: sessRev}, true
	}
	return mysqlSessionShapeKey{}, false
}

func getMySQLSessionShapeSnapshot(db integrations.MockMemDb, openTestName string) *mysqlOutsideSnapshot {
	if db == nil || openTestName == "" || integrations.OwnRepeat(db) {
		return nil
	}
	gen, canCache := mysqlSessionShapeKeyFor(db)
	var cache *mysqlSessionShapeCache
	var myFlight *mysqlSessionShapeFlight
	if canCache {
		if kept, ok := integrations.Keep(db, mysqlSessionShapeCacheSlot{}, func() any {
			return &mysqlSessionShapeCache{}
		}); ok {
			cache = kept.(*mysqlSessionShapeCache)
			needArm := false
			needViewHook := false
			var waitFlight *mysqlSessionShapeFlight
			cache.mu.Lock()
			if entry, ok := cache.byTest[openTestName]; ok && entry.snap != nil && entry.gen == gen {
				snap := entry.snap
				cache.mu.Unlock()
				return snap
			}
			if f := cache.inFlight[openTestName]; f != nil && f.gen == gen {
				waitFlight = f
				cache.mu.Unlock()
			} else {
				if !cache.armed {
					cache.armed = true
					needArm = true
				}
				if !cache.hooked[openTestName] {
					if cache.hooked == nil {
						cache.hooked = make(map[string]bool, 4)
					}
					cache.hooked[openTestName] = true
					needViewHook = true
				}
				if cache.inFlight == nil {
					cache.inFlight = make(map[string]*mysqlSessionShapeFlight, 4)
				}
				myFlight = &mysqlSessionShapeFlight{
					done: make(chan struct{}),
					gen:  gen,
				}
				cache.inFlight[openTestName] = myFlight
				cache.mu.Unlock()
			}
			if waitFlight != nil {
				<-waitFlight.done
				return waitFlight.snap
			}
			if needViewHook {
				if ve, ok := db.(integrations.ViewEnd); ok {
					if !ve.AtViewEnd(func() { cache.dropTest(openTestName) }) {
						cache.dropTest(openTestName)
						canCache = false
					}
				}
			}
			if needArm {
				integrations.WhenRestaged(db, mysqlSessionShapeCacheSlot{}, cache.dropAll)
			}
		}
	}
	var builtSnap *mysqlOutsideSnapshot
	if myFlight != nil {
		defer func() {
			myFlight.snap = builtSnap
			cache.mu.Lock()
			if cache.inFlight[openTestName] == myFlight {
				delete(cache.inFlight, openTestName)
			}
			cache.mu.Unlock()
			close(myFlight.done)
		}()
	}
	var sess []*models.Mock
	if sr, ok := db.(integrations.SharedReads); ok {
		sharedPT, sharedSess, sok := sr.SharedMocks()
		if !sok {
			return nil
		}
		if len(sharedPT) == 0 {
			sess = sharedSess
		} else if len(sharedSess) == 0 {
			sess = sharedPT
		} else {
			seen := make(map[*models.Mock]struct{}, len(sharedPT))
			sess = make([]*models.Mock, 0, len(sharedPT)+len(sharedSess))
			for _, m := range sharedPT {
				if m == nil {
					continue
				}
				if _, dup := seen[m]; dup {
					continue
				}
				seen[m] = struct{}{}
				sess = append(sess, m)
			}
			for _, m := range sharedSess {
				if m == nil {
					continue
				}
				if _, dup := seen[m]; dup {
					continue
				}
				seen[m] = struct{}{}
				sess = append(sess, m)
			}
		}
	} else {
		startup, err := db.GetStartupMocks()
		if err != nil {
			return nil
		}
		scoped, err := db.GetSessionScopedMocks()
		if err != nil {
			return nil
		}
		if len(startup) == 0 {
			sess = scoped
		} else if len(scoped) == 0 {
			sess = startup
		} else {
			seen := make(map[*models.Mock]struct{}, len(startup))
			sess = make([]*models.Mock, 0, len(startup)+len(scoped))
			for _, m := range startup {
				if m == nil {
					continue
				}
				if _, dup := seen[m]; dup {
					continue
				}
				seen[m] = struct{}{}
				sess = append(sess, m)
			}
			for _, m := range scoped {
				if m == nil {
					continue
				}
				if _, dup := seen[m]; dup {
					continue
				}
				sess = append(sess, m)
			}
		}
	}
	if len(sess) < 16 {
		return nil
	}
	mysqlSessionShapeBuildCount.Add(1)
	snap := buildMySQLOutsideSnapshot(sess, nil, false, nil)
	builtSnap = snap
	if cache != nil && canCache {
		if afterGen, afterOK := mysqlSessionShapeKeyFor(db); afterOK && afterGen == gen {
			cache.mu.Lock()
			if cache.hooked[openTestName] {
				if cache.byTest == nil {
					cache.byTest = make(map[string]mysqlSessionShapeEntry, 4)
				}
				if len(cache.byTest) >= 64 {
					clear(cache.byTest)
				}
				cache.byTest[openTestName] = mysqlSessionShapeEntry{gen: gen, snap: snap}
			}
			cache.mu.Unlock()
		}
	}
	return snap
}

type mysqlWholeNoiseSlot struct{}

type mysqlWholeNoiseState struct {
	mu       sync.Mutex
	armed    bool
	built    bool
	builtKey uint64
	hasNoise bool
}

// mysqlSetHasWholeMockNoise reports whether any MySQL recording in mockDb
// carries top-level mock.Noise entries, using only the request-keyed
// mysqlWholeMockNoiseKey bucket when supported (0 decodes when none exist).
func mysqlSetHasWholeMockNoise(mockDb integrations.MockMemDb) (hasNoise bool, keyedOK bool) {
	if mockDb == nil {
		return false, false
	}
	v, kept := integrations.Keep(mockDb, mysqlWholeNoiseSlot{}, func() any {
		return &mysqlWholeNoiseState{}
	})
	var st *mysqlWholeNoiseState
	if kept {
		st, _ = v.(*mysqlWholeNoiseState)
	}
	curKey, curOK := mysqlKnownSetKey(mockDb)
	if st != nil {
		st.mu.Lock()
		if st.built && curOK && curKey != 0 && curKey == st.builtKey && integrations.KeptGeneration(curKey) {
			hn := st.hasNoise
			st.mu.Unlock()
			return hn, true
		}
		st.mu.Unlock()
	}
	found := false
	var loadErr error
	usedIdx, keyErr := integrations.RangeRecordedSetByKeys(mockDb, models.MySQL, []string{mysqlWholeMockNoiseKey}, func(_ string, load func() (*models.Mock, error)) bool {
		m, lerr := load()
		if lerr != nil {
			loadErr = lerr
			return false
		}
		if m == nil {
			return true
		}
		if mysqlMockHasRequestMaskOrNoise(m) {
			found = true
			return false
		}
		return true
	})
	if !usedIdx || keyErr != nil || loadErr != nil {
		return false, false
	}
	if st != nil && curOK && curKey != 0 && integrations.KeptGeneration(curKey) {
		if afterKey, afterOK := mysqlKnownSetKey(mockDb); afterOK && afterKey == curKey {
			shouldArm := false
			st.mu.Lock()
			if !st.built || st.builtKey != curKey {
				st.hasNoise = found
				st.builtKey = curKey
				st.built = true
				if !st.armed {
					st.armed = true
					shouldArm = true
				}
			} else {
				found = st.hasNoise
			}
			st.mu.Unlock()
			if shouldArm {
				integrations.WhenRestaged(mockDb, mysqlWholeNoiseSlot{}, func() {
					st.mu.Lock()
					st.armed = false
					st.built = false
					st.builtKey = 0
					st.hasNoise = false
					st.mu.Unlock()
				})
			}
		}
	}
	return found, true
}

const maxMySQLGiantMultiValEntries = 512

type mysqlGiantMultiValSlot struct{}

type mysqlGiantMultiValKey struct {
	template string
	db       string
}

type mysqlGiantMultiValState struct {
	mu       sync.Mutex
	armed    bool
	builtKey uint64
	entries  map[mysqlGiantMultiValKey]bool
}

// mysqlGiantCohortHasMultiPlainIntSlot0 peeks at most one tiny chunk from a
// deferred giant off-heap cohort to confirm that at least two distinct plain
// non-date integer literals exist for liveTpl (in liveDB when scoped), caching
// the boolean per (setKey, template, db) so repeated misses decode 0 mocks.
func mysqlGiantCohortHasMultiPlainIntSlot0(
	mockDb integrations.MockMemDb,
	mysqlWinKeys []string,
	liveTpl string,
	liveDB string,
	checkDB bool,
) bool {
	if mockDb == nil || len(mysqlWinKeys) == 0 || liveTpl == "" {
		return false
	}
	setKey, hasSetKey := mysqlKnownSetKey(mockDb)
	var st *mysqlGiantMultiValState
	ck := mysqlGiantMultiValKey{template: liveTpl, db: strings.ToLower(strings.TrimSpace(liveDB))}
	if !checkDB {
		ck.db = ""
	}
	if hasSetKey && setKey != 0 && integrations.KeptGeneration(setKey) {
		if v, kept := integrations.Keep(mockDb, mysqlGiantMultiValSlot{}, func() any {
			return &mysqlGiantMultiValState{}
		}); kept {
			st, _ = v.(*mysqlGiantMultiValState)
			if st != nil {
				st.mu.Lock()
				if st.builtKey == setKey && st.entries != nil {
					if hit, ok := st.entries[ck]; ok {
						st.mu.Unlock()
						return hit
					}
				}
				st.mu.Unlock()
			}
		}
	}

	firstVal := ""
	seenFirst := false
	multi := false
	peeked := 0
	const maxPeek = 16
	_ = integrations.StreamWindowOffHeapCohort(mockDb, models.MySQL, mysqlWinKeys, maxPeek, func(chunk []*models.Mock) bool {
		for _, m := range chunk {
			peeked++
			if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) != 1 {
				if peeked >= maxPeek {
					return false
				}
				continue
			}
			if mysqlMockHasRequestMaskOrNoise(m) {
				return false
			}
			qp, ok := m.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket)
			if !ok || qp == nil || len(qp.Parameters) > 0 {
				if peeked >= maxPeek {
					return false
				}
				continue
			}
			if checkDB {
				recDB := strings.ToLower(strings.TrimSpace(m.Spec.Metadata["database"]))
				if recDB != "" && recDB != ck.db {
					if peeked >= maxPeek {
						return false
					}
					continue
				}
			}
			rs := extractQueryShape(fastSQLStatementIdentity(qp.Query))
			if rs == nil || !rs.ok || rs.template != liveTpl || len(rs.literals) != 1 || rs.comments != "" {
				if peeked >= maxPeek {
					return false
				}
				continue
			}
			rv := unquoteSQLLiteral(rs.literals[0])
			if !isMySQLPlainNonDateInt(rv) {
				return false
			}
			if !seenFirst {
				firstVal = rv
				seenFirst = true
			} else if rv != firstVal {
				multi = true
				return false
			}
			if peeked >= maxPeek {
				return false
			}
		}
		return false
	})

	if st != nil && hasSetKey && setKey != 0 && integrations.KeptGeneration(setKey) {
		if afterKey, afterOK := mysqlKnownSetKey(mockDb); afterOK && afterKey == setKey {
			shouldArm := false
			st.mu.Lock()
			if st.builtKey != setKey {
				st.builtKey = setKey
				st.entries = make(map[mysqlGiantMultiValKey]bool, 8)
			}
			if st.entries == nil {
				st.entries = make(map[mysqlGiantMultiValKey]bool, 8)
			}
			if len(st.entries) < maxMySQLGiantMultiValEntries {
				st.entries[ck] = multi
			}
			if !st.armed {
				st.armed = true
				shouldArm = true
			}
			st.mu.Unlock()
			if shouldArm {
				integrations.WhenRestaged(mockDb, mysqlGiantMultiValSlot{}, func() {
					st.mu.Lock()
					st.armed = false
					st.builtKey = 0
					st.entries = nil
					st.mu.Unlock()
				})
			}
		}
	}
	return multi
}

type mysqlGiantPlainOKSlot struct{}

type mysqlGiantPlainOKFlight struct {
	done chan struct{}
	res  bool
}

type mysqlGiantPlainOKState struct {
	mu       sync.Mutex
	armed    bool
	builtKey uint64
	entries  map[mysqlGiantMultiValKey]bool
	inFlight map[mysqlGiantMultiValKey]*mysqlGiantPlainOKFlight
}

// mysqlGiantCohortAllPlainOKNoData verifies with single-flight caching per
// (setKey, query/stmt) whether every matching recording in the deferred giant
// off-heap cohort has a plain-OK (LastInsertID == 0, no row data) response.
// Any data-carrying response (such as AUTO_INCREMENT LastInsertID != 0)
// short-circuits immediately and returns false, keeping giant off-heap write
// fast-rejection strictly identical to resident canFastRejectSameTemplateRead.
func mysqlGiantCohortAllPlainOKNoData(
	mockDb integrations.MockMemDb,
	mysqlWinKeys []string,
	isExec bool,
	keyText string,
) bool {
	if mockDb == nil || len(mysqlWinKeys) == 0 || keyText == "" {
		return false
	}
	setKey, hasSetKey := mysqlKnownSetKey(mockDb)
	ck := mysqlGiantMultiValKey{template: "NDQ\x00" + keyText}
	if isExec {
		ck.template = "NDE\x00" + foldKey(keyText)
	}
	var st *mysqlGiantPlainOKState
	var myFlight *mysqlGiantPlainOKFlight
	if hasSetKey && setKey != 0 && integrations.KeptGeneration(setKey) {
		if v, kept := integrations.Keep(mockDb, mysqlGiantPlainOKSlot{}, func() any {
			return &mysqlGiantPlainOKState{}
		}); kept {
			st, _ = v.(*mysqlGiantPlainOKState)
			if st != nil {
				st.mu.Lock()
				if st.builtKey != setKey {
					st.builtKey = setKey
					st.entries = make(map[mysqlGiantMultiValKey]bool, 8)
					st.inFlight = make(map[mysqlGiantMultiValKey]*mysqlGiantPlainOKFlight, 4)
				}
				if hit, ok := st.entries[ck]; ok {
					st.mu.Unlock()
					return hit
				}
				if f, ok := st.inFlight[ck]; ok {
					st.mu.Unlock()
					<-f.done
					return f.res
				}
				if st.inFlight == nil {
					st.inFlight = make(map[mysqlGiantMultiValKey]*mysqlGiantPlainOKFlight, 4)
				}
				myFlight = &mysqlGiantPlainOKFlight{done: make(chan struct{})}
				st.inFlight[ck] = myFlight
				st.mu.Unlock()
			}
		}
	}

	allPlainOK := true
	seenAny := false
	streamErr := integrations.StreamWindowOffHeapCohort(mockDb, models.MySQL, mysqlWinKeys, 256, func(chunk []*models.Mock) bool {
		for _, m := range chunk {
			if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) == 0 {
				continue
			}
			if isExec {
				var expExec *mysql.StmtExecutePacket
				recSQL := ""
				for j := range m.Spec.MySQLRequests {
					if ep, ok := m.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); ok && ep != nil {
						expExec = ep
						recSQL = m.Spec.MySQLRequests[j].StoredQuery()
						break
					}
				}
				if expExec == nil || recSQL == "" || !strings.EqualFold(fastSQLStatementIdentity(recSQL), keyText) {
					continue
				}
			} else {
				qp, ok := m.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket)
				if !ok || qp == nil {
					continue
				}
				rs := extractQueryShape(fastSQLStatementIdentity(qp.Query))
				if rs == nil || !rs.ok || rs.template != keyText {
					continue
				}
			}
			seenAny = true
			if !mysqlMockIsPlainOKNoData(m) {
				allPlainOK = false
				return false
			}
		}
		return true
	})
	res := streamErr == nil && seenAny && allPlainOK

	if st != nil && myFlight != nil {
		myFlight.res = res
		shouldArm := false
		st.mu.Lock()
		delete(st.inFlight, ck)
		if afterKey, afterOK := mysqlKnownSetKey(mockDb); afterOK && afterKey == setKey && integrations.KeptGeneration(setKey) {
			if st.builtKey != setKey {
				st.builtKey = setKey
				st.entries = make(map[mysqlGiantMultiValKey]bool, 8)
			}
			if st.entries == nil {
				st.entries = make(map[mysqlGiantMultiValKey]bool, 8)
			}
			if len(st.entries) < maxMySQLGiantMultiValEntries {
				st.entries[ck] = res
			}
			if !st.armed {
				st.armed = true
				shouldArm = true
			}
		}
		st.mu.Unlock()
		close(myFlight.done)
		if shouldArm {
			integrations.WhenRestaged(mockDb, mysqlGiantPlainOKSlot{}, func() {
				st.mu.Lock()
				st.armed = false
				st.builtKey = 0
				st.entries = nil
				st.inFlight = nil
				st.mu.Unlock()
			})
		}
	}
	return res
}

// canFastRejectGiantMySQLQuery reports whether a live COM_QUERY with a
// deferred giant off-heap cohort can be proven non-matching in O(1) via
// request-keyed checks without streaming tens of thousands of off-heap mocks.
func canFastRejectGiantMySQLQuery(
	mockDb integrations.MockMemDb,
	req mysql.Request,
	liveID string,
	live *liveQuery,
	liveReadsAttributes bool,
	isWrite bool,
	decodeCtx *wire.DecodeContext,
	userBodyNoise map[string][]string,
	outsideSecondLook bool,
	slEval *mysqlOutsideSecondLookEval,
	mysqlWinKeys []string,
) bool {
	if mockDb == nil || liveID == "" || liveReadsAttributes || len(userBodyNoise) > 0 {
		return false
	}
	atAppStart := isMySQLAtAppStart(mockDb)
	var liveShape *queryShape
	if slEval != nil && slEval.liveShape != nil {
		liveShape = slEval.liveShape
	} else {
		liveShape = extractQueryShape(liveID)
	}
	if liveShape == nil || !liveShape.ok || len(liveShape.literals) != 1 || liveShape.comments != "" {
		return false
	}
	lv := unquoteSQLLiteral(liveShape.literals[0])
	if !isMySQLPlainNonDateInt(lv) || mysqlPlainIntSlotMayBeCalendarUnit(liveID, false, 0, lv, lv) {
		return false
	}
	// If an exact recording of liveID exists anywhere in the set, do not skip.
	if anyExact, _ := mysqlSetExactRecordedMatchForDB(mockDb, req, decodeCtx); anyExact {
		return false
	}
	if !live.ready {
		live.fill(liveID)
	}
	if len(lookupMySQLShapeReqBodyNoise(mockDb, comQuery, live.maskedLiterals(), nil)) > 0 {
		return false
	}
	hasWholeNoise, noiseKeyedOK := mysqlSetHasWholeMockNoise(mockDb)
	if !noiseKeyedOK || hasWholeNoise {
		return false
	}
	if isWrite && !mysqlGiantCohortAllPlainOKNoData(mockDb, mysqlWinKeys, false, liveShape.template) {
		return false
	}
	var roles []mysqlOutsideSlotRole
	var hasRowKey, rolesOK bool
	var liveDB string
	var liveDBInSet bool
	if mockDb != nil {
		if _, hasOCP := mockDb.(integrations.DynamicValObservedChangingProvider); hasOCP {
			return false
		}
		if !outsideSecondLook && !integrations.IsOutsideTest(mockDb) {
			if inbound, unread := integrations.InboundOriginOf(mockDb); unread || (inbound != nil && (inbound.FromOutside(lv) || len(inbound.LookupInboundRecHashes(lv)) > 0)) {
				return false
			}
		}
	}
	roles, hasRowKey, rolesOK = classifyMySQLOutsideSlotRoles(liveID, false)
	liveDB, _ = mysqlLiveDBAndUser(decodeCtx)
	if liveDB != "" {
		liveDBInSet = mysqlSetHasRecordedDB(mockDb, liveDB)
	}
	role := mysqlSlotRoleUnknown
	if rolesOK && len(roles) > 0 {
		role = roles[0]
	}
	if role == mysqlSlotRoleFilter && hasRowKey {
		return false
	}
	if !isWrite && outsideSecondLook && atAppStart {
		checkDB := liveDB != "" && liveDBInSet && !mysqlSQLAllTablesSchemaQualified(liveID)
		if !mysqlGiantCohortHasMultiPlainIntSlot0(mockDb, mysqlWinKeys, liveShape.template, liveDB, checkDB) {
			return false
		}
	}
	return true
}

// mysqlGiantExecCohortHasMultiPlainIntSlot0 peeks at most one tiny chunk from
// a deferred giant COM_STMT_EXECUTE off-heap cohort to confirm that at least
// two distinct plain non-date integer parameter values exist for liveExecID
// (in liveDB when scoped), caching the result per (setKey, stmt, db).
func mysqlGiantExecCohortHasMultiPlainIntSlot0(
	mockDb integrations.MockMemDb,
	mysqlWinKeys []string,
	liveExecID string,
	liveDB string,
	checkDB bool,
) bool {
	if mockDb == nil || len(mysqlWinKeys) == 0 || liveExecID == "" {
		return false
	}
	setKey, hasSetKey := mysqlKnownSetKey(mockDb)
	var st *mysqlGiantMultiValState
	ck := mysqlGiantMultiValKey{template: "E\x00" + foldKey(liveExecID), db: strings.ToLower(strings.TrimSpace(liveDB))}
	if !checkDB {
		ck.db = ""
	}
	if hasSetKey && setKey != 0 && integrations.KeptGeneration(setKey) {
		if v, kept := integrations.Keep(mockDb, mysqlGiantMultiValSlot{}, func() any {
			return &mysqlGiantMultiValState{}
		}); kept {
			st, _ = v.(*mysqlGiantMultiValState)
			if st != nil {
				st.mu.Lock()
				if st.builtKey == setKey && st.entries != nil {
					if hit, ok := st.entries[ck]; ok {
						st.mu.Unlock()
						return hit
					}
				}
				st.mu.Unlock()
			}
		}
	}

	firstVal := ""
	seenFirst := false
	multi := false
	peeked := 0
	const maxPeek = 16
	_ = integrations.StreamWindowOffHeapCohort(mockDb, models.MySQL, mysqlWinKeys, maxPeek, func(chunk []*models.Mock) bool {
		for _, m := range chunk {
			peeked++
			if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) != 1 {
				if peeked >= maxPeek {
					return false
				}
				continue
			}
			if mysqlMockHasRequestMaskOrNoise(m) {
				return false
			}
			r := &m.Spec.MySQLRequests[0]
			if r.Header == nil || r.Header.Type != comStmtExecute {
				if peeked >= maxPeek {
					return false
				}
				continue
			}
			ep, ok := r.Message.(*mysql.StmtExecutePacket)
			if !ok || ep == nil || legacyRecorded(ep) {
				return false
			}
			rq := r.StoredQuery()
			if rq == "" || !strings.EqualFold(sqlStatementIdentity(rq), liveExecID) {
				if peeked >= maxPeek {
					return false
				}
				continue
			}
			if checkDB {
				recDB := strings.ToLower(strings.TrimSpace(m.Spec.Metadata["database"]))
				if recDB != "" && recDB != ck.db {
					if peeked >= maxPeek {
						return false
					}
					continue
				}
			}
			if len(ep.Parameters) != 1 {
				return false
			}
			rv, rOK := rawMySQLParamScalarText(ep.Parameters[0].Value)
			if !rOK || !isMySQLPlainNonDateInt(rv) {
				return false
			}
			if !seenFirst {
				firstVal = rv
				seenFirst = true
			} else if rv != firstVal {
				multi = true
				return false
			}
			if peeked >= maxPeek {
				return false
			}
		}
		return false
	})

	if st != nil && hasSetKey && setKey != 0 && integrations.KeptGeneration(setKey) {
		if afterKey, afterOK := mysqlKnownSetKey(mockDb); afterOK && afterKey == setKey {
			shouldArm := false
			st.mu.Lock()
			if st.builtKey != setKey {
				st.builtKey = setKey
				st.entries = make(map[mysqlGiantMultiValKey]bool, 8)
			}
			if st.entries == nil {
				st.entries = make(map[mysqlGiantMultiValKey]bool, 8)
			}
			if len(st.entries) < maxMySQLGiantMultiValEntries {
				st.entries[ck] = multi
			}
			if !st.armed {
				st.armed = true
				shouldArm = true
			}
			st.mu.Unlock()
			if shouldArm {
				integrations.WhenRestaged(mockDb, mysqlGiantMultiValSlot{}, func() {
					st.mu.Lock()
					st.armed = false
					st.builtKey = 0
					st.entries = nil
					st.mu.Unlock()
				})
			}
		}
	}
	return multi
}

// canFastRejectGiantMySQLExec reports whether a live COM_STMT_EXECUTE with a
// deferred giant off-heap cohort can be proven non-matching in O(1) via
// parameter-keyed checks without streaming tens of thousands of off-heap mocks.
func canFastRejectGiantMySQLExec(
	mockDb integrations.MockMemDb,
	req mysql.Request,
	liveExecID string,
	liveReadsAttributes bool,
	liveExecParams int,
	isWrite bool,
	decodeCtx *wire.DecodeContext,
	userBodyNoise map[string][]string,
	outsideSecondLook bool,
	mysqlWinKeys []string,
) bool {
	if mockDb == nil || liveExecID == "" || liveReadsAttributes || len(userBodyNoise) > 0 {
		return false
	}
	atAppStart := isMySQLAtAppStart(mockDb)
	ep, ok := req.Message.(*mysql.StmtExecutePacket)
	if !ok || ep == nil {
		return false
	}
	liveParams := executeOwnParameters(ep, liveExecParams)
	if len(liveParams) != 1 {
		return false
	}
	lv, lOK := rawMySQLParamScalarText(liveParams[0].Value)
	if !lOK || !isMySQLPlainNonDateInt(lv) || mysqlPlainIntSlotMayBeCalendarUnit(liveExecID, true, 0, lv, lv) {
		return false
	}
	if anyExact, _ := mysqlSetExactRecordedMatchForDB(mockDb, req, decodeCtx); anyExact {
		return false
	}
	if len(lookupMySQLShapeReqBodyNoise(mockDb, comStmtExecute, foldKey(liveExecID), nil)) > 0 {
		return false
	}
	hasWholeNoise, noiseKeyedOK := mysqlSetHasWholeMockNoise(mockDb)
	if !noiseKeyedOK || hasWholeNoise {
		return false
	}
	if isWrite && !mysqlGiantCohortAllPlainOKNoData(mockDb, mysqlWinKeys, true, liveExecID) {
		return false
	}
	if _, hasOCP := mockDb.(integrations.DynamicValObservedChangingProvider); hasOCP {
		return false
	}
	if !outsideSecondLook && !integrations.IsOutsideTest(mockDb) {
		if inbound, unread := integrations.InboundOriginOf(mockDb); unread || (inbound != nil && (inbound.FromOutside(lv) || len(inbound.LookupInboundRecHashes(lv)) > 0)) {
			return false
		}
	}
	roles, hasRowKey, rolesOK := classifyMySQLOutsideSlotRoles(liveExecID, true)
	role := mysqlSlotRoleUnknown
	if rolesOK && len(roles) > 0 {
		role = roles[0]
	}
	if role == mysqlSlotRoleFilter && hasRowKey {
		return false
	}
	liveDB, _ := mysqlLiveDBAndUser(decodeCtx)
	liveDBInSet := liveDB != "" && mysqlSetHasRecordedDB(mockDb, liveDB)
	if !isWrite && outsideSecondLook && atAppStart {
		checkDB := liveDB != "" && liveDBInSet && !mysqlSQLAllTablesSchemaQualified(liveExecID)
		if !mysqlGiantExecCohortHasMultiPlainIntSlot0(mockDb, mysqlWinKeys, liveExecID, liveDB, checkDB) {
			return false
		}
	}
	return true
}

const maxMySQLOutsideRefusalEntries = 2048

type mysqlOutsideRefusalSlot struct{}

type mysqlOutsideRefusalKey struct {
	poolRev     uint64
	setKey      uint64
	stateEpoch  uint64
	atAppStart  bool
	inTx        bool
	dbUnknown   bool
	userUnknown bool
	cmdKey      [32]byte
	liveDB      string
	liveUser    string
	boundName   string
}

type mysqlOutsideRefusalCache struct {
	stateEpoch atomic.Uint64
	mu         sync.Mutex
	armed      bool
	entries    map[mysqlOutsideRefusalKey]*mockMiss
}

func getMySQLOutsideRefusalCache(db integrations.MockMemDb) *mysqlOutsideRefusalCache {
	if db == nil {
		return nil
	}
	root := unwrapMySQLRootMockDb(db)
	if root == nil {
		root = db
	}
	v, ok := integrations.Keep(root, mysqlOutsideRefusalSlot{}, func() any {
		return &mysqlOutsideRefusalCache{}
	})
	if !ok {
		return nil
	}
	c, _ := v.(*mysqlOutsideRefusalCache)
	return c
}

func bumpMySQLOutsideRefusalEpoch(db integrations.MockMemDb) {
	if c := getMySQLOutsideRefusalCache(db); c != nil {
		c.stateEpoch.Add(1)
	}
}

func buildMySQLOutsideRefusalKey(
	db integrations.MockMemDb,
	req mysql.Request,
	decodeCtx *wire.DecodeContext,
	atAppStart bool,
) (mysqlOutsideRefusalKey, bool) {
	if db == nil || req.Header == nil {
		return mysqlOutsideRefusalKey{}, false
	}
	if req.Header.Type != comQuery && req.Header.Type != comStmtExecute {
		return mysqlOutsideRefusalKey{}, false
	}
	rev, hasRev := integrations.OutsidePoolRevision(db, models.MySQL)
	if !hasRev || rev == 0 || !integrations.KeptGeneration(rev) {
		return mysqlOutsideRefusalKey{}, false
	}
	setKey, hasSet := mysqlKnownSetKey(db)
	if !hasSet || setKey == 0 || !integrations.KeptGeneration(setKey) {
		return mysqlOutsideRefusalKey{}, false
	}
	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	cmdKey, ok := mysqlCommandKey(req, decodeCtx, liveDB, liveUser)
	if !ok {
		return mysqlOutsideRefusalKey{}, false
	}
	var inTx, dbUnknown, userUnknown bool
	var boundName string
	if decodeCtx != nil {
		inTx = decodeCtx.InTx
		dbUnknown = decodeCtx.DatabaseUnknown
		userUnknown = decodeCtx.UsernameUnknown
		if decodeCtx.Bound != nil {
			boundName = decodeCtx.Bound.Name
		}
	}
	c := getMySQLOutsideRefusalCache(db)
	if c == nil {
		return mysqlOutsideRefusalKey{}, false
	}
	return mysqlOutsideRefusalKey{
		poolRev:     rev,
		setKey:      setKey,
		stateEpoch:  c.stateEpoch.Load(),
		atAppStart:  atAppStart,
		inTx:        inTx,
		dbUnknown:   dbUnknown,
		userUnknown: userUnknown,
		cmdKey:      cmdKey,
		liveDB:      strings.ToLower(strings.TrimSpace(liveDB)),
		liveUser:    liveUser,
		boundName:   boundName,
	}, true
}

func lookupMySQLOutsideRefusal(
	db integrations.MockMemDb,
	req mysql.Request,
	decodeCtx *wire.DecodeContext,
	atAppStart bool,
) (*mockMiss, bool, mysqlOutsideRefusalKey, bool) {
	k, ok := buildMySQLOutsideRefusalKey(db, req, decodeCtx, atAppStart)
	if !ok {
		return nil, false, mysqlOutsideRefusalKey{}, false
	}
	c := getMySQLOutsideRefusalCache(db)
	if c == nil {
		return nil, false, mysqlOutsideRefusalKey{}, false
	}
	c.mu.Lock()
	m, hit := c.entries[k]
	c.mu.Unlock()
	if !hit {
		return nil, false, k, true
	}
	if m == nil {
		return nil, true, k, true
	}
	cp := *m
	return &cp, true, k, true
}

func storeMySQLOutsideRefusal(
	db integrations.MockMemDb,
	req mysql.Request,
	decodeCtx *wire.DecodeContext,
	atAppStart bool,
	preKey mysqlOutsideRefusalKey,
	miss *mockMiss,
) {
	curKey, ok := buildMySQLOutsideRefusalKey(db, req, decodeCtx, atAppStart)
	if !ok || curKey != preKey {
		return
	}
	c := getMySQLOutsideRefusalCache(db)
	if c == nil {
		return
	}
	var stored *mockMiss
	if miss != nil {
		cp := *miss
		stored = &cp
	}
	shouldArm := false
	c.mu.Lock()
	if c.stateEpoch.Load() != preKey.stateEpoch {
		c.mu.Unlock()
		return
	}
	if c.entries == nil {
		c.entries = make(map[mysqlOutsideRefusalKey]*mockMiss, 16)
	}
	if len(c.entries) >= maxMySQLOutsideRefusalEntries {
		clear(c.entries)
	}
	c.entries[preKey] = stored
	if !c.armed {
		c.armed = true
		shouldArm = true
	}
	c.mu.Unlock()
	if shouldArm {
		root := unwrapMySQLRootMockDb(db)
		if root == nil {
			root = db
		}
		integrations.WhenRestaged(root, mysqlOutsideRefusalSlot{}, func() {
			c.stateEpoch.Add(1)
			c.mu.Lock()
			c.armed = false
			c.entries = nil
			c.mu.Unlock()
		})
	}
}

func mysqlOutsideCacheBuilds(db integrations.MockMemDb) int64 {
	if kept, ok := integrations.Keep(db, mysqlOutsideCacheSlot{}, func() any {
		return &mysqlOutsideCache{}
	}); ok {
		return kept.(*mysqlOutsideCache).buildCount()
	}
	return 0
}

func mysqlOutsideCacheRetained(db integrations.MockMemDb) int {
	if kept, ok := integrations.Keep(db, mysqlOutsideCacheSlot{}, func() any {
		return &mysqlOutsideCache{}
	}); ok {
		return kept.(*mysqlOutsideCache).retainedCount()
	}
	return 0
}

// mysqlOutsidePool takes the single call-start outside-of-test decision for db
// using the OutsidePoolRevision-cached snapshot when supported so repeated
// start-up or gap calls do not scan the store's pool on every call.
func mysqlOutsidePool(db integrations.MockMemDb) (snap *mysqlOutsideSnapshot, cache *mysqlOutsideCache, outside, useOutsidePool bool) {
	if _, has := db.(integrations.OutsideTestPoolReader); has {
		s, ok, c := getMySQLOutsideSnapshot(db)
		return s, c, ok, ok
	}
	return nil, nil, integrations.OutsideTestView(db), false
}

// maskedMySQLValueMatch checks whether live fits a recorded value rec covered
// by mock.Noise under exact matching: preserves all recorded mock.Noise
// semantics (including obfuscation placeholders of any length, timestamps with
// spaces, multi-word values, and emails with varying separators) while refusing
// an empty live value against a non-empty recorded value.
func maskedMySQLValueMatch(rec, live string) bool {
	if rec != "" && live == "" {
		return false
	}
	return true
}

func maskedMySQLParamMatch(recVal, liveVal interface{}) bool {
	switch rv := recVal.(type) {
	case string:
		switch lv := liveVal.(type) {
		case string:
			return maskedMySQLValueMatch(rv, lv)
		case []byte:
			return maskedMySQLValueMatch(rv, string(lv))
		default:
			return false
		}
	case []byte:
		switch lv := liveVal.(type) {
		case []byte:
			return maskedMySQLValueMatch(string(rv), string(lv))
		case string:
			return maskedMySQLValueMatch(string(rv), lv)
		default:
			return false
		}
	default:
		// Non-string scalar parameter covered by mock.Noise (e.g. masked numeric token).
		return reflect.TypeOf(recVal) == reflect.TypeOf(liveVal)
	}
}

// queryMaskedLiteralsFit checks whether a structure-matched COM_QUERY under
// exact matching satisfies masked-literal rules and reports whether the match
// actually relied on a mock.Noise-masked literal (usedMask=true).
// Literal-matched queries that only drifted in globalNoise/req_body_noise
// return (true, false) so they do not emit a masked-match notice.
func queryMaskedLiteralsFit(recSQL, liveSQL string, nc *util.NoiseChecker) (ok bool, usedMask bool) {
	if nc == nil {
		return true, false
	}
	recLits, recOK := readSQLLiterals(recSQL)
	liveLits, liveOK := readSQLLiterals(liveSQL)
	if recOK && liveOK && len(recLits.parsed) == len(liveLits.parsed) {
		for i, rl := range recLits.parsed {
			ll := liveLits.parsed[i]
			if rl == ll {
				continue
			}
			if nc.IsNoisy(rl) {
				if !maskedMySQLValueMatch(rl, ll) {
					return false, true
				}
				usedMask = true
			}
		}
		return true, usedMask
	}
	if recSQL != liveSQL && nc.IsNoisy(recSQL) {
		return maskedMySQLValueMatch(recSQL, liveSQL), true
	}
	return true, false
}

// sldExactBytes reports whether mock's recorded COM_STMT_SEND_LONG_DATA packet
// carries the exact same payload bytes as live.
func sldExactBytes(mock *models.Mock, live *mysql.PacketBundle) bool {
	if mock == nil || live == nil {
		return false
	}
	actSLD, ok := live.Message.(*mysql.StmtSendLongDataPacket)
	if !ok || actSLD == nil {
		return false
	}
	for _, mr := range mock.Spec.MySQLRequests {
		if expSLD, ok := mr.Message.(*mysql.StmtSendLongDataPacket); ok && expSLD != nil {
			if expSLD.ParameterID == actSLD.ParameterID && bytes.Equal(expSLD.Data, actSLD.Data) {
				return true
			}
		}
	}
	return false
}

// sldAllowsExact verifies that a recorded COM_STMT_SEND_LONG_DATA candidate
// matches live's ParameterID and Data under exact serving:
//   - exact ParameterID + bytes match passes immediately (no notice);
//   - differing ParameterID is always refused;
//   - learned/configured body noise excuses drift (no notice);
//   - binary payload (!utf8.Valid on either side, including a UTF-8 chunk split
//     mid-character) is treated as UNCLEAR (served in recorded order with one
//     per-set notice, matching S24 and EXECUTE BLOB handling);
//   - valid UTF-8 diffs delegate to dynamicval: VerdictAppMinted serves without
//     notice, and any other differing cut chunk is treated as UNCLEAR (served
//     with one per-set notice) rather than refusing on a partial chunk.
func sldAllowsExact(ctx context.Context, mock *models.Mock, live *mysql.PacketBundle, gate *strictGate, baseOpts *dynamicval.Options) (allowed bool, needsNotice bool, reason string) {
	if sldExactBytes(mock, live) {
		return true, false, ""
	}
	if mock == nil || live == nil {
		return false, false, ""
	}
	actSLD, ok := live.Message.(*mysql.StmtSendLongDataPacket)
	if !ok || actSLD == nil {
		return false, false, ""
	}
	var expSLD *mysql.StmtSendLongDataPacket
	for _, mr := range mock.Spec.MySQLRequests {
		if p, ok := mr.Message.(*mysql.StmtSendLongDataPacket); ok && p != nil {
			expSLD = p
			break
		}
	}
	if expSLD == nil || expSLD.ParameterID != actSLD.ParameterID {
		return false, false, ""
	}
	if gate != nil && gate.allowsDrift(mock) {
		return true, false, ""
	}
	if !utf8.Valid(expSLD.Data) || !utf8.Valid(actSLD.Data) {
		return true, true, "binary_long_data"
	}
	if baseOpts != nil {
		opts := *baseOpts
		opts.RecordedAt = mock.Spec.ReqTimestampMock
		opts.ClockZonePin = baseOpts.ClockZonePin.Clone()
		if opts.AppZone == nil {
			opts.AppZone = mysqlAppZoneOf(ctx)
		}
		v, r := evaluateMySQLCompoundOrIdentPair(ctx, "data", string(expSLD.Data), string(actSLD.Data), opts, false)
		if v == dynamicval.VerdictAppMinted {
			return true, false, ""
		}
		if v == dynamicval.VerdictUnclear {
			return true, true, r
		}
	}
	// A cut COM_STMT_SEND_LONG_DATA chunk never refuses on its own: serve
	// with one per-set notice as Unclear (same-ParameterID chunk boundaries
	// may split values across packets).
	return true, true, "long_data_chunk_unclear"
}

type mysqlOutsideNoticeSlot struct{}

type mysqlOutsideNoticeState struct {
	mu          sync.Mutex
	hasNotified bool
	lastEpoch   uint64
}

func (s *mysqlOutsideNoticeState) claim(epoch uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hasNotified && s.lastEpoch == epoch {
		return false
	}
	s.hasNotified = true
	s.lastEpoch = epoch
	return true
}

type mysqlFallbackNoticeKey struct {
	kind   uint8
	store  any
	epoch  uint64
	cursor any
}

var mysqlFallbackNotice = struct {
	mu   sync.Mutex
	seen map[mysqlFallbackNoticeKey]struct{}
}{
	seen: make(map[mysqlFallbackNoticeKey]struct{}),
}

func mysqlPointerKey(v any) any {
	if v == nil {
		return nil
	}
	rv := reflect.ValueOf(v)
	if rv.IsValid() && rv.Kind() == reflect.Pointer {
		return v
	}
	return nil
}

func claimMySQLFallbackNotice(db integrations.MockMemDb, epoch uint64) bool {
	store := mysqlPointerKey(db)
	key := mysqlFallbackNoticeKey{kind: 3, store: store, epoch: epoch}
	if epoch != 0 {
		key.kind = 1
	} else if sv, ok := integrations.SequenceViewOf(db); ok && sv.Cursor != nil {
		if ck := mysqlPointerKey(sv.Cursor); ck != nil {
			key = mysqlFallbackNoticeKey{kind: 2, store: store, cursor: ck}
		}
	}
	mysqlFallbackNotice.mu.Lock()
	defer mysqlFallbackNotice.mu.Unlock()
	if len(mysqlFallbackNotice.seen) >= 256 {
		mysqlFallbackNotice.seen = make(map[mysqlFallbackNoticeKey]struct{})
	}
	if _, already := mysqlFallbackNotice.seen[key]; already {
		return false
	}
	mysqlFallbackNotice.seen[key] = struct{}{}
	return true
}

func mysqlOutsideNoticeEpoch(db integrations.MockMemDb) uint64 {
	if call := integrations.MarkCallRound(db); call.Read() {
		if ep := call.Epoch(); ep != 0 {
			return ep
		}
	}
	if ep, ok := integrations.StagingEpochOf(db); ok && ep != 0 {
		return ep
	}
	if r, ok := db.(integrations.StagedStartupReader); ok {
		if gen := r.StagedStartupGeneration(); gen != 0 {
			return gen
		}
	}
	return 0
}

type mysqlMaskedNoticeSlot struct{}

var mysqlFallbackMaskedNotice = struct {
	mu   sync.Mutex
	seen map[mysqlFallbackNoticeKey]struct{}
}{
	seen: make(map[mysqlFallbackNoticeKey]struct{}),
}

func claimMySQLFallbackMaskedNotice(db integrations.MockMemDb, epoch uint64) bool {
	store := mysqlPointerKey(db)
	key := mysqlFallbackNoticeKey{kind: 3, store: store, epoch: epoch}
	if epoch != 0 {
		key.kind = 1
	} else if sv, ok := integrations.SequenceViewOf(db); ok && sv.Cursor != nil {
		if ck := mysqlPointerKey(sv.Cursor); ck != nil {
			key = mysqlFallbackNoticeKey{kind: 2, store: store, cursor: ck}
		}
	}
	mysqlFallbackMaskedNotice.mu.Lock()
	defer mysqlFallbackMaskedNotice.mu.Unlock()
	if len(mysqlFallbackMaskedNotice.seen) >= 256 {
		mysqlFallbackMaskedNotice.seen = make(map[mysqlFallbackNoticeKey]struct{})
	}
	if _, already := mysqlFallbackMaskedNotice.seen[key]; already {
		return false
	}
	mysqlFallbackMaskedNotice.seen[key] = struct{}{}
	return true
}

// noteMySQLMaskedServe emits ONE Info notice per test set (recording name
// only, never values) the first time a MySQL command is answered through a
// masked recording, and logs subsequent masked matches at Debug.
func noteMySQLMaskedServe(logger *zap.Logger, db integrations.MockMemDb, mockName string) {
	if logger == nil {
		return
	}
	epoch := mysqlOutsideNoticeEpoch(db)
	var first bool
	if kept, ok := integrations.Keep(db, mysqlMaskedNoticeSlot{}, func() any {
		return &mysqlOutsideNoticeState{}
	}); ok {
		first = kept.(*mysqlOutsideNoticeState).claim(epoch)
	} else {
		first = claimMySQLFallbackMaskedNotice(db, epoch)
	}
	if first {
		logger.Info("mysql: command matched through masked value (one notice per test set; further matches logged at debug)",
			zap.String("mock", mockName))
		return
	}
	logger.Debug("mysql: command matched through masked value",
		zap.String("mock", mockName))
}

// noteMySQLOutsideServe emits ONE Info notice per test set the first time an
// outside-of-test MySQL command is answered by the released selection under
// exact matching, and logs every subsequent serve at Debug with the mock name.
func noteMySQLOutsideServe(logger *zap.Logger, db integrations.MockMemDb, mockName string) {
	if logger == nil {
		return
	}
	epoch := mysqlOutsideNoticeEpoch(db)
	var first bool
	if kept, ok := integrations.Keep(db, mysqlOutsideNoticeSlot{}, func() any {
		return &mysqlOutsideNoticeState{}
	}); ok {
		first = kept.(*mysqlOutsideNoticeState).claim(epoch)
	} else {
		first = claimMySQLFallbackNotice(db, epoch)
	}
	if first {
		logger.Info("mysql: call outside every test answered by released selection",
			zap.String("mock", mockName))
		return
	}
	logger.Debug("mysql: call outside every test answered by released selection",
		zap.String("mock", mockName))
}
