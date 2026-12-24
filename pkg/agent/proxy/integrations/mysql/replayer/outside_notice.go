package replayer

import (
	"bytes"
	"reflect"
	"sort"
	"sync"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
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
	rawPool  []*models.Mock
	poolOnce sync.Once
	pool     []*models.Mock
	ahead    []*models.Mock
	aheadSet map[string]struct{}

	queryOnce sync.Once
	byQuery   mysqlBucketIndex
	querySeed []string

	prepOnce sync.Once
	byPrep   mysqlBucketIndex
	prepSeed []string

	execOnce    sync.Once
	byExec      mysqlBucketIndex
	execSeed    []string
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

// normalizeMySQLOutsideBucket detects any descending suffix placed by the
// store's gapOrder (used recordings newest-first) within the same tier and
// returns a copy sorted in ascending recorded order alongside the names
// detected as already used.
func normalizeMySQLOutsideBucket(orig []*models.Mock) ([]*models.Mock, []string) {
	if len(orig) <= 1 {
		return orig, nil
	}
	var seedUsed []string
	for i := 1; i < len(orig); i++ {
		if orig[i] == nil || orig[i-1] == nil {
			continue
		}
		// Never treat a tier boundary (e.g. filtered per-test mock before
		// unfiltered session mock) as a gapOrder used-mock inversion.
		if orig[i].TestModeInfo.IsFiltered != orig[i-1].TestModeInfo.IsFiltered {
			continue
		}
		if mysqlOutsideOrderLess(orig[i], orig[i-1]) {
			start := i
			if i == 1 {
				start = 0
			}
			seedUsed = make([]string, 0, len(orig)-start)
			for j := start; j < len(orig); j++ {
				if orig[j] != nil && orig[j].Name != "" && orig[j].TestModeInfo.IsFiltered == orig[i].TestModeInfo.IsFiltered {
					seedUsed = append(seedUsed, orig[j].Name)
				}
			}
			break
		}
	}
	sorted := make([]*models.Mock, len(orig))
	copy(sorted, orig)
	sort.SliceStable(sorted, func(i, j int) bool {
		return mysqlOutsideOrderLess(sorted[i], sorted[j])
	})
	return sorted, seedUsed
}

func buildMySQLOutsideSnapshot(pool, ahead []*models.Mock) (*mysqlOutsideSnapshot, []string) {
	snap := &mysqlOutsideSnapshot{}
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
	return snap, nil
}

func (s *mysqlOutsideSnapshot) sortedPool() []*models.Mock {
	if s == nil || len(s.rawPool) == 0 {
		return nil
	}
	s.poolOnce.Do(func() {
		s.pool = make([]*models.Mock, len(s.rawPool))
		copy(s.pool, s.rawPool)
		sort.SliceStable(s.pool, func(i, j int) bool {
			return mysqlOutsideOrderLess(s.pool[i], s.pool[j])
		})
	})
	return s.pool
}

func (s *mysqlOutsideSnapshot) buildBuckets(keyFn func(*models.Mock) []string) (mysqlBucketIndex, []string) {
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
	var seedUsed []string
	for k, b := range idx.multi {
		sorted, su := normalizeMySQLOutsideBucket(b)
		idx.multi[k] = sorted
		seedUsed = append(seedUsed, su...)
	}
	return idx, seedUsed
}

func (s *mysqlOutsideSnapshot) ensureQuery(cache *mysqlOutsideCache) {
	if s == nil {
		return
	}
	s.queryOnce.Do(func() {
		s.byQuery, s.querySeed = s.buildBuckets(queryIndex.Keys)
		cache.mergeSeedUsed(s.querySeed)
	})
}

func (s *mysqlOutsideSnapshot) ensurePrepared(cache *mysqlOutsideCache) {
	if s == nil {
		return
	}
	s.prepOnce.Do(func() {
		s.byPrep, s.prepSeed = s.buildBuckets(preparedIndex.Keys)
		cache.mergeSeedUsed(s.prepSeed)
	})
}

func (s *mysqlOutsideSnapshot) ensureExecute(cache *mysqlOutsideCache) {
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
			s.byExec, s.execSeed = s.buildBuckets(executeIndex.Keys)
			cache.mergeSeedUsed(s.execSeed)
		}
	})
}

func (s *mysqlOutsideSnapshot) hasUnnamedExec(cache *mysqlOutsideCache) bool {
	if s == nil {
		return false
	}
	s.ensureExecute(cache)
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

func (s *mysqlOutsideSnapshot) lookup(kind mysqlOutsideIdxKind, key string, cache *mysqlOutsideCache) (*models.Mock, []*models.Mock) {
	if s == nil || key == "" {
		return nil, nil
	}
	switch kind {
	case mysqlOutsideIdxQuery:
		s.ensureQuery(cache)
		return s.byQuery.lookup(key)
	case mysqlOutsideIdxPrepared:
		s.ensurePrepared(cache)
		return s.byPrep.lookup(key)
	case mysqlOutsideIdxExecute:
		s.ensureExecute(cache)
		return s.byExec.lookup(key)
	default:
		return nil, nil
	}
}

type mysqlOutsideCache struct {
	mu           sync.Mutex
	hasRev       bool
	rev          uint64
	outside      bool
	stagingEpoch uint64
	snap         *mysqlOutsideSnapshot
	used         map[string]struct{}
	deleted      map[string]struct{}
	builds       int64
}

func (c *mysqlOutsideCache) mergeSeedUsed(names []string) {
	if c == nil || len(names) == 0 {
		return
	}
	c.mu.Lock()
	if c.used == nil {
		c.used = make(map[string]struct{}, len(names))
	}
	for _, name := range names {
		if name != "" {
			c.used[name] = struct{}{}
		}
	}
	c.mu.Unlock()
}

func (c *mysqlOutsideCache) isUsed(name string) bool {
	if c == nil || name == "" {
		return false
	}
	c.mu.Lock()
	_, ok := c.used[name]
	c.mu.Unlock()
	return ok
}

func (c *mysqlOutsideCache) isDeleted(name string) bool {
	if c == nil || name == "" {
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
func (c *mysqlOutsideCache) yieldOrdered(sorted []*models.Mock, yield func(*models.Mock) bool) bool {
	if len(sorted) == 0 {
		return true
	}
	var used []*models.Mock
	for _, m := range sorted {
		if m == nil {
			continue
		}
		if c.isDeleted(m.Name) {
			continue
		}
		if c.isUsed(m.Name) {
			used = append(used, m)
			continue
		}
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
	var cache *mysqlOutsideCache
	if hasRev {
		if kept, ok := integrations.Keep(db, mysqlOutsideCacheSlot{}, func() any {
			return &mysqlOutsideCache{}
		}); ok {
			cache = kept.(*mysqlOutsideCache)
			cache.mu.Lock()
			if cache.hasRev && cache.rev == rev {
				snap, outside := cache.snap, cache.outside
				cache.mu.Unlock()
				return snap, outside, cache
			}
			cache.mu.Unlock()
		}
	}
	pool, ahead, ok := integrations.OutsideTestPool(db, models.MySQL)
	var snap *mysqlOutsideSnapshot
	var seedUsed []string
	if ok {
		snap, seedUsed = buildMySQLOutsideSnapshot(pool, ahead)
	}
	if cache != nil {
		epoch := mysqlOutsideNoticeEpoch(db)
		cache.mu.Lock()
		if epoch != cache.stagingEpoch {
			cache.used = nil
			cache.stagingEpoch = epoch
		}
		if !cache.hasRev || cache.rev != rev {
			cache.deleted = nil
		}
		if len(seedUsed) > 0 {
			if cache.used == nil {
				cache.used = make(map[string]struct{}, len(seedUsed))
			}
			for _, name := range seedUsed {
				cache.used[name] = struct{}{}
			}
		}
		cache.rev = rev
		cache.hasRev = true
		cache.outside = ok
		cache.snap = snap
		if ok {
			cache.builds++
		}
		cache.mu.Unlock()
	}
	return snap, ok, cache
}

func noteMySQLOutsideUsed(db integrations.MockMemDb, name string) {
	if name == "" {
		return
	}
	if kept, ok := integrations.Keep(db, mysqlOutsideCacheSlot{}, func() any {
		return &mysqlOutsideCache{}
	}); ok {
		kept.(*mysqlOutsideCache).markUsed(name)
	}
}

func noteMySQLOutsideDeleted(db integrations.MockMemDb, name string) {
	if name == "" {
		return
	}
	if kept, ok := integrations.Keep(db, mysqlOutsideCacheSlot{}, func() any {
		return &mysqlOutsideCache{}
	}); ok {
		kept.(*mysqlOutsideCache).markDeleted(name)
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
// return (true, false) so they never trigger masked-literal ambiguity refusal.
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
	if r, ok := db.(integrations.StagedStartupReader); ok {
		if gen := r.StagedStartupGeneration(); gen != 0 {
			return gen
		}
	}
	return 0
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
