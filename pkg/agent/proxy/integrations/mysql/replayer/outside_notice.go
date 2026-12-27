package replayer

import (
	"bytes"
	"context"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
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

	prepOnce sync.Once
	byPrep   mysqlBucketIndex

	execOnce    sync.Once
	byExec      mysqlBucketIndex
	execStmts   []string
	unnamedExec bool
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
			return true
		}
		if allowReorder && liveVerb != "" && firstASCIIWordUpper(st) == liveVerb {
			return true
		}
	}
	return false
}

func (s *mysqlOutsideSnapshot) hasUnnamedExec(_ *mysqlOutsideCache) bool {
	if s == nil {
		return false
	}
	s.ensureExecute()
	return s.unnamedExec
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

// yieldOrdered yields a sorted-ascending bucket with unused recordings first
// (in ascending recorded order) and already-used recordings last (in
// descending recorded order, newest first), skipping delete-door-spent slots.
// Acquires c.mu at most once per call (zero locks when no marks exist).
func (c *mysqlOutsideCache) yieldOrdered(sorted []*models.Mock, yield func(*models.Mock) bool) bool {
	if len(sorted) == 0 {
		return true
	}
	if c == nil || !c.hasMarks.Load() {
		for _, m := range sorted {
			if m == nil {
				continue
			}
			if !yield(m) {
				return false
			}
		}
		return true
	}
	var unused []*models.Mock
	var used []*models.Mock
	c.mu.Lock()
	for _, m := range sorted {
		if m == nil {
			continue
		}
		if _, del := c.deleted[m.Name]; del {
			continue
		}
		if _, u := c.used[m.Name]; u {
			used = append(used, m)
			continue
		}
		unused = append(unused, m)
	}
	c.mu.Unlock()
	for _, m := range unused {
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
	canCache := hasRev && rev != 0 && integrations.KeptGeneration(rev) && integrations.ExactServing(db)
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
					if m != nil && (integrations.IsOutsidePoolUsed(db, m.Name) || integrations.PoolOwnedClaimed(db, m.Name)) {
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
		if _, canCheckUsed := db.(integrations.OutsidePoolUsedChecker); canCheckUsed {
			snap = buildMySQLOutsideSnapshot(pool, ahead, true, func(name string) bool {
				return integrations.IsOutsidePoolUsed(db, name) || integrations.PoolOwnedClaimed(db, name)
			})
		} else {
			snap = buildMySQLOutsideSnapshot(pool, ahead, false, nil)
		}
	}
	return snap, ok, nil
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
