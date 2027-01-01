package proxy

import (
	"reflect"
	"sync"
	"unsafe"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

var _ integrations.ReadThroughMatcher = (*MockManager)(nil)
var _ integrations.ReadThroughMatcher = (*heldScope)(nil)
var _ integrations.ReadThroughMatcher = (*scopedMockDb)(nil)

// maxReadThroughMemoEntries bounds the side-table memo on MockManager so an
// adversarial or unusually large recording never grows the memo unboundedly.
const maxReadThroughMemoEntries = 4 * models.DefaultReadThroughMaxEntries

// maxReadThroughMemoBytes caps the total estimated bytes pinned via memo
// anchors so repeated restagings with distinct decoded mock payloads never
// retain unbounded heap in readThroughMemo.
const maxReadThroughMemoBytes = models.DefaultReadThroughMaxBytes

// maxReadThroughRetainedDigests bounds the digest-only side table that keeps
// conflict detection alive for byte-cap-evicted keys. A canonical read-through
// key is a 64-char SHA-256 hex string and its response digest another 64-char
// hex string, so an entry is a few hundred bytes of string plus map overhead
// and no mock payload: at the bound the table stays around 1 MiB, far below
// the byte budget it is deliberately not charged against.
const maxReadThroughRetainedDigests = models.DefaultReadThroughMaxEntries

// readThroughStaged carries a validated read-through mock along with its
// precomputed canonical key and response digest so setMocksWithWindowLocked
// never recomputes ReadThroughKey or ReadThroughResponseDigest under
// treesMu.Lock.
type readThroughStaged struct {
	mock   *models.Mock
	key    string
	digest string
}

// readThroughMemoKey identifies an immutable read-through mock payload across
// ShallowCopy stagings without adding any field to models.Mock (which stays in
// the 640 B size class). Because ShallowCopy copies Spec by value, every
// per-test copy of one resident recording shares the exact same slice backing
// arrays and pointer addresses for its request/response payloads and metadata
// map, whereas a separately decoded recording (including a same-named conflict
// in another list) has distinct addresses.
type readThroughMemoKey struct {
	kind       models.Kind
	metaPtr    uintptr
	metaLen    int
	reqPtr     uintptr
	reqLen     int
	respPtr    uintptr
	respLen    int
	httpStatus int
	lifetime   models.Lifetime
}

type readThroughMemoEntry struct {
	anchor *models.Mock // keeps backing slice/map/struct addresses pinned against GC reuse
	key    string
	digest string
	bytes  int64
	valid  bool
}

// readThroughMemo caches (ReadThroughKey, ReadThroughResponseDigest) by
// immutable payload identity under its own lock so extractReadThrough can run
// before treesMu.Lock. Bounded by both entry count (maxReadThroughMemoEntries)
// and estimated pinned payload bytes (maxReadThroughMemoBytes) with FIFO
// eviction, and cleared on set boundaries and ResetForReplaySession.
type readThroughMemo struct {
	mu         sync.Mutex
	entries    map[readThroughMemoKey]readThroughMemoEntry
	order      []readThroughMemoKey
	orderHead  int
	totalBytes int64
}

func (m *readThroughMemo) clear() {
	m.mu.Lock()
	m.entries = nil
	m.order = nil
	m.orderHead = 0
	m.totalBytes = 0
	m.mu.Unlock()
}

func (m *readThroughMemo) evict(mk *models.Mock) {
	if m == nil || mk == nil {
		return
	}
	memoKey, memoizable := makeReadThroughMemoKey(mk)
	if !memoizable {
		return
	}
	m.mu.Lock()
	if e, exists := m.entries[memoKey]; exists {
		m.totalBytes -= e.bytes
		delete(m.entries, memoKey)
	}
	m.mu.Unlock()
}

func makeReadThroughMemoKey(mk *models.Mock) (readThroughMemoKey, bool) {
	if mk == nil || mk.HasSpilledResponse() || mk.Spec.Fault != nil ||
		mk.IsUndelivered() || mk.IsAsync() || mk.RecordedAsState() {
		return readThroughMemoKey{}, false
	}
	k := readThroughMemoKey{
		kind:     mk.Kind,
		metaLen:  len(mk.Spec.Metadata),
		lifetime: mk.TestModeInfo.Lifetime,
	}
	if mk.Spec.Metadata != nil {
		k.metaPtr = reflect.ValueOf(mk.Spec.Metadata).Pointer()
	}
	switch mk.Kind {
	case models.Mongo:
		if len(mk.Spec.MongoRequests) == 0 || len(mk.Spec.MongoResponses) == 0 {
			return readThroughMemoKey{}, false
		}
		k.reqPtr = uintptr(unsafe.Pointer(unsafe.SliceData(mk.Spec.MongoRequests)))
		k.reqLen = len(mk.Spec.MongoRequests)
		k.respPtr = uintptr(unsafe.Pointer(unsafe.SliceData(mk.Spec.MongoResponses)))
		k.respLen = len(mk.Spec.MongoResponses)
	case models.HTTP:
		if mk.Spec.HTTPReq == nil || mk.Spec.HTTPResp == nil {
			return readThroughMemoKey{}, false
		}
		k.reqPtr = uintptr(unsafe.Pointer(mk.Spec.HTTPReq))
		k.reqLen = len(mk.Spec.HTTPReq.Body)
		k.respPtr = uintptr(unsafe.Pointer(mk.Spec.HTTPResp))
		k.respLen = len(mk.Spec.HTTPResp.Body)
		k.httpStatus = mk.Spec.HTTPResp.StatusCode
	case models.MySQL:
		if len(mk.Spec.MySQLRequests) == 0 || len(mk.Spec.MySQLResponses) == 0 {
			return readThroughMemoKey{}, false
		}
		k.reqPtr = uintptr(unsafe.Pointer(unsafe.SliceData(mk.Spec.MySQLRequests)))
		k.reqLen = len(mk.Spec.MySQLRequests)
		k.respPtr = uintptr(unsafe.Pointer(unsafe.SliceData(mk.Spec.MySQLResponses)))
		k.respLen = len(mk.Spec.MySQLResponses)
	default:
		return readThroughMemoKey{}, false
	}
	return k, true
}

func (m *readThroughMemo) lookupOrCompute(mk *models.Mock) (string, string, bool) {
	if m == nil {
		key, ok := models.ReadThroughKey(mk)
		if !ok {
			return "", "", false
		}
		return key, models.ReadThroughResponseDigest(mk), true
	}
	memoKey, memoizable := makeReadThroughMemoKey(mk)
	if !memoizable {
		key, ok := models.ReadThroughKey(mk)
		if !ok {
			return "", "", false
		}
		return key, models.ReadThroughResponseDigest(mk), true
	}
	m.mu.Lock()
	if e, hit := m.entries[memoKey]; hit {
		m.mu.Unlock()
		return e.key, e.digest, e.valid
	}
	m.mu.Unlock()

	key, ok := models.ReadThroughKey(mk)
	var digest string
	if ok {
		digest = models.ReadThroughResponseDigest(mk)
	}

	sz := estimateReadThroughMockBytes(mk)
	m.mu.Lock()
	if m.entries == nil {
		m.entries = make(map[readThroughMemoKey]readThroughMemoEntry, 64)
	}
	if _, exists := m.entries[memoKey]; !exists && sz <= maxReadThroughMemoBytes {
		for (len(m.entries) >= maxReadThroughMemoEntries || m.totalBytes+sz > maxReadThroughMemoBytes) && m.orderHead < len(m.order) {
			oldestKey := m.order[m.orderHead]
			m.order[m.orderHead] = readThroughMemoKey{}
			m.orderHead++
			if old, live := m.entries[oldestKey]; live {
				m.totalBytes -= old.bytes
				delete(m.entries, oldestKey)
			}
		}
		if m.orderHead >= 64 && m.orderHead*2 >= len(m.order) {
			rem := len(m.order) - m.orderHead
			copy(m.order, m.order[m.orderHead:])
			clear(m.order[rem:])
			m.order = m.order[:rem]
			m.orderHead = 0
		}
		if len(m.entries) < maxReadThroughMemoEntries && m.totalBytes+sz <= maxReadThroughMemoBytes {
			m.entries[memoKey] = readThroughMemoEntry{
				anchor: mk,
				key:    key,
				digest: digest,
				bytes:  sz,
				valid:  ok,
			}
			m.totalBytes += sz
			m.order = append(m.order, memoKey)
		}
	}
	m.mu.Unlock()
	return key, digest, ok
}

// readThroughStore holds the deduplicated, bounded session read-through tier
// on MockManager. Guarded by MockManager.treesMu (except memo, which has its
// own lock so extractReadThrough can run before treesMu.Lock).
type readThroughStore struct {
	byKey      map[string]*models.Mock
	byName     map[string]*models.Mock
	respDigest map[string]string
	// evictedDigest retains only the response digest of keys evicted by the
	// byte cap, so re-staging an evicted key with a different response is
	// still detected as a conflict. It holds no payload, is not charged
	// against the byte cap, and is FIFO-bounded to
	// maxReadThroughRetainedDigests entries by evictedOrder/evictedHead.
	// Entries for keys that were re-staged are harmless duplicates of the
	// live respDigest entry (the live path wins) and are recycled FIFO.
	evictedDigest map[string]string
	evictedOrder  []string
	evictedHead   int
	conflicted    map[string]struct{}
	order         []*models.Mock
	orderKeys     []string
	bytes         int64
	warnedCap     bool
	warnedByte    bool
	memo          readThroughMemo
}

func (s *readThroughStore) clearTables() {
	s.byKey = nil
	s.byName = nil
	s.respDigest = nil
	s.evictedDigest = nil
	s.evictedOrder = nil
	s.evictedHead = 0
	s.conflicted = nil
	s.order = nil
	s.orderKeys = nil
	s.bytes = 0
	s.warnedCap = false
	s.warnedByte = false
}

func (s *readThroughStore) clear() {
	s.clearTables()
	s.memo.clear()
}

// removeOrderLocked removes mk from the FIFO order and its parallel key slice
// while preserving the insertion order of the remaining entries.
func (s *readThroughStore) removeOrderLocked(mk *models.Mock) bool {
	for i, m := range s.order {
		if m != mk {
			continue
		}
		copy(s.order[i:], s.order[i+1:])
		last := len(s.order) - 1
		s.order[last] = nil
		s.order = s.order[:last]
		if i < len(s.orderKeys) {
			copy(s.orderKeys[i:], s.orderKeys[i+1:])
			s.orderKeys = s.orderKeys[:len(s.orderKeys)-1]
		}
		return true
	}
	return false
}

// evictOldestLocked drops the oldest entry from every index, subtracts its
// estimated bytes, and releases its memo anchor so the payload can be GC'd.
func (s *readThroughStore) evictOldestLocked() bool {
	if len(s.order) == 0 {
		return false
	}
	oldest := s.order[0]
	key := ""
	if len(s.orderKeys) > 0 {
		key = s.orderKeys[0]
	}
	copy(s.order[0:], s.order[1:])
	last := len(s.order) - 1
	s.order[last] = nil
	s.order = s.order[:last]
	if len(s.orderKeys) > 0 {
		copy(s.orderKeys[0:], s.orderKeys[1:])
		s.orderKeys = s.orderKeys[:len(s.orderKeys)-1]
	}
	if oldest == nil {
		return true
	}
	if key != "" && s.byKey[key] == oldest {
		delete(s.byKey, key)
		if digest, ok := s.respDigest[key]; ok {
			delete(s.respDigest, key)
			// Keep the digest so a later restage of this key can still be
			// recognized as a conflicting response. The digest alone is tiny
			// and payload-free, so it is retained outside the byte budget.
			s.retainDigestLocked(key, digest)
		}
	}
	if oldest.Name != "" && s.byName[oldest.Name] == oldest {
		delete(s.byName, oldest.Name)
	}
	s.bytes -= estimateReadThroughMockBytes(oldest)
	if s.bytes < 0 {
		s.bytes = 0
	}
	s.memo.evict(oldest)
	return true
}

// retainDigestLocked remembers key's response digest after its payload was
// evicted. evictedDigest is bounded to maxReadThroughRetainedDigests entries
// with FIFO eviction so a long, high-cardinality recording cannot grow it
// without limit; an entry is a key string, a 64-char digest and map overhead,
// never a mock payload. Once an entry is FIFO-recycled, conflict detection for
// that key lapses, which is the deliberate bounded-memory trade-off.
func (s *readThroughStore) retainDigestLocked(key, digest string) {
	if key == "" || digest == "" {
		return
	}
	if s.evictedDigest == nil {
		s.evictedDigest = make(map[string]string, 32)
	}
	if _, exists := s.evictedDigest[key]; !exists {
		s.evictedOrder = append(s.evictedOrder, key)
	}
	s.evictedDigest[key] = digest
	for len(s.evictedDigest) > maxReadThroughRetainedDigests && s.evictedHead < len(s.evictedOrder) {
		oldest := s.evictedOrder[s.evictedHead]
		s.evictedOrder[s.evictedHead] = ""
		s.evictedHead++
		delete(s.evictedDigest, oldest)
	}
	if s.evictedHead >= 64 && s.evictedHead*2 >= len(s.evictedOrder) {
		rem := len(s.evictedOrder) - s.evictedHead
		copy(s.evictedOrder, s.evictedOrder[s.evictedHead:])
		clear(s.evictedOrder[rem:])
		s.evictedOrder = s.evictedOrder[:rem]
		s.evictedHead = 0
	}
}

func (s *readThroughStore) debugLogLocked(logger *zap.Logger) {
	if logger == nil {
		return
	}
	logger.Debug("mockmanager: session read-through store size",
		zap.Int("entries", len(s.order)),
		zap.Int64("bytes", s.bytes),
		zap.Int("max_entries", models.DefaultReadThroughMaxEntries),
		zap.Int64("max_bytes", models.DefaultReadThroughMaxBytes))
}

func (s *readThroughStore) upsertKey(mk *models.Mock, key string, capEntries int, logger *zap.Logger) {
	if mk == nil || key == "" {
		return
	}
	s.upsertKeyWithDigest(mk, key, models.ReadThroughResponseDigest(mk), capEntries, logger)
}

func (s *readThroughStore) upsertKeyWithDigest(mk *models.Mock, key, digest string, capEntries int, logger *zap.Logger) {
	if mk == nil || key == "" {
		return
	}
	if s.byKey == nil {
		s.byKey = make(map[string]*models.Mock, 32)
		s.byName = make(map[string]*models.Mock, 32)
		s.respDigest = make(map[string]string, 32)
		s.conflicted = make(map[string]struct{})
	}
	if _, poisoned := s.conflicted[key]; poisoned {
		return
	}
	if digest == "" {
		digest = models.ReadThroughResponseDigest(mk)
	}
	if existing, exists := s.byKey[key]; exists {
		if s.respDigest[key] != digest {
			// Conflicting responses recorded for the same canonical key: fail
			// closed by evicting the key and blocking it from returning.
			delete(s.byKey, key)
			delete(s.respDigest, key)
			delete(s.evictedDigest, key)
			if existing != nil && existing.Name != "" {
				delete(s.byName, existing.Name)
			}
			if existing != nil && s.removeOrderLocked(existing) {
				s.bytes -= estimateReadThroughMockBytes(existing)
				if s.bytes < 0 {
					s.bytes = 0
				}
			}
			s.memo.evict(existing)
			s.conflicted[key] = struct{}{}
			if logger != nil {
				logger.Warn("mockmanager: conflicting read-through responses detected for the same canonical key; disabling key fail-closed",
					zap.String("kind", string(mk.Kind)),
					zap.String("existingMock", existing.Name),
					zap.String("conflictingMock", mk.Name),
					zap.String("next_step", "separate distinct servers onto distinct ports/databases or record dedicated per-test mocks for mutable responses"))
			}
		}
		return
	}
	if prev, wasEvicted := s.evictedDigest[key]; wasEvicted && prev != digest {
		// The only recorded response for this key was evicted under the byte
		// cap; re-staging the same key with a different response is still a
		// conflict, so fail closed exactly as if it were still resident.
		delete(s.evictedDigest, key)
		s.conflicted[key] = struct{}{}
		if logger != nil {
			logger.Warn("mockmanager: conflicting read-through responses detected for the same canonical key; disabling key fail-closed",
				zap.String("kind", string(mk.Kind)),
				zap.String("conflictingMock", mk.Name),
				zap.Bool("existingEvicted", true),
				zap.String("next_step", "separate distinct servers onto distinct ports/databases or record dedicated per-test mocks for mutable responses"))
		}
		return
	}
	if capEntries <= 0 {
		capEntries = models.DefaultReadThroughMaxEntries
	}
	sz := estimateReadThroughMockBytes(mk)
	if sz > models.DefaultReadThroughMaxBytes {
		if !s.warnedByte && logger != nil {
			s.warnedByte = true
			logger.Warn("mockmanager: read-through mock exceeds session store byte cap; refusing to stage",
				zap.String("mockName", mk.Name),
				zap.Int64("bytes", sz),
				zap.Int64("max_bytes", models.DefaultReadThroughMaxBytes),
				zap.String("next_step", "reduce the response size or split recording duration if more distinct read-through payloads must be retained per session"))
		}
		return
	}
	for s.bytes+sz > models.DefaultReadThroughMaxBytes && len(s.order) > 0 {
		s.evictOldestLocked()
	}
	if len(s.order) >= capEntries {
		if !s.warnedCap && logger != nil {
			s.warnedCap = true
			logger.Warn("mockmanager: session read-through tier reached entry cap; further unique read-through mocks will not be staged",
				zap.Int("entries", len(s.order)),
				zap.Int("max_entries", capEntries),
				zap.String("next_step", "reduce recording duration or split test sets if more than 4096 distinct cache-warming reads are needed per session"))
		}
		return
	}
	if s.bytes+sz > models.DefaultReadThroughMaxBytes {
		return
	}
	s.byKey[key] = mk
	s.respDigest[key] = digest
	if mk.Name != "" {
		s.byName[mk.Name] = mk
	}
	s.order = append(s.order, mk)
	s.orderKeys = append(s.orderKeys, key)
	s.bytes += sz
}

// estimateReadThroughMockBytes returns a fast, allocation-free estimate of the
// live heap retained by a read-through mock (HTTP, Mongo, or MySQL). Spilled
// responses are nil in memory and contribute zero payload bytes.
func estimateReadThroughMockBytes(m *models.Mock) int64 {
	if m == nil {
		return 0
	}
	n := int64(512) + int64(len(m.Name)+len(m.Kind)+len(m.Version))
	for k, v := range m.Spec.Metadata {
		n += int64(len(k)+len(v)) + 32
	}
	if r := m.Spec.HTTPReq; r != nil {
		n += 128 + int64(len(r.Method)+len(r.URL)+len(r.Body))
		for k, v := range r.Header {
			n += int64(len(k)+len(v)) + 32
		}
	}
	if r := m.Spec.HTTPResp; r != nil {
		n += 128 + int64(len(r.StatusMessage)+len(r.Body))
		for k, v := range r.Header {
			n += int64(len(k)+len(v)) + 32
		}
	}
	for _, mr := range m.Spec.MongoRequests {
		n += 64 + estimateMongoMessageBytes(mr.Message)
	}
	for _, mr := range m.Spec.MongoResponses {
		n += 64 + estimateMongoMessageBytes(mr.Message)
	}
	for _, mr := range m.Spec.MySQLRequests {
		n += 64 + estimateMySQLMessageBytes(mr.Message)
	}
	for _, mr := range m.Spec.MySQLResponses {
		n += 64 + int64(len(mr.Payload)) + estimateMySQLMessageBytes(mr.Message)
	}
	return n
}

func estimateMongoMessageBytes(msg any) int64 {
	switch v := msg.(type) {
	case *models.MongoOpMessage:
		if v == nil {
			return 0
		}
		var n int64
		for _, sec := range v.Sections {
			n += int64(len(sec)) + 16
		}
		return n
	case models.MongoOpMessage:
		var n int64
		for _, sec := range v.Sections {
			n += int64(len(sec)) + 16
		}
		return n
	case *models.MongoOpQuery:
		if v == nil {
			return 0
		}
		return int64(len(v.FullCollectionName) + len(v.Query) + len(v.ReturnFieldsSelector))
	case *models.MongoOpReply:
		if v == nil {
			return 0
		}
		var n int64
		for _, doc := range v.Documents {
			n += int64(len(doc)) + 16
		}
		return n
	case *models.MongoOpCompressed:
		if v == nil {
			return 0
		}
		return int64(len(v.CompressedData))
	case *models.MongoOpUnknown:
		if v == nil {
			return 0
		}
		return int64(len(v.Data))
	}
	return 0
}

func estimateMySQLMessageBytes(msg any) int64 {
	switch v := msg.(type) {
	case *mysql.QueryPacket:
		if v == nil {
			return 0
		}
		return int64(len(v.Query) + len(v.NullBitmap))
	case *mysql.TextResultSet:
		if v == nil {
			return 0
		}
		n := int64(len(v.EOFAfterColumns))
		if v.FinalResponse != nil {
			n += int64(len(v.FinalResponse.Data) + len(v.FinalResponse.Type))
		}
		for _, col := range v.Columns {
			if col != nil {
				n += 64 + int64(len(col.Name)+len(col.Table)+len(col.Schema))
			}
		}
		for _, row := range v.Rows {
			if row != nil {
				n += 32 + estimateMySQLRowValuesBytes(row.Values)
			}
		}
		return n
	case *mysql.BinaryProtocolResultSet:
		if v == nil {
			return 0
		}
		n := int64(len(v.EOFAfterColumns))
		if v.FinalResponse != nil {
			n += int64(len(v.FinalResponse.Data) + len(v.FinalResponse.Type))
		}
		for _, col := range v.Columns {
			if col != nil {
				n += 64 + int64(len(col.Name)+len(col.Table)+len(col.Schema))
			}
		}
		for _, row := range v.Rows {
			if row != nil {
				n += 32 + int64(len(row.RowNullBuffer)) + estimateMySQLRowValuesBytes(row.Values)
			}
		}
		return n
	case *mysql.GenericResponse:
		if v == nil {
			return 0
		}
		return int64(len(v.Data) + len(v.Type))
	}
	return 0
}

func estimateMySQLRowValuesBytes(vals []mysql.ColumnEntry) int64 {
	var n int64
	for _, ce := range vals {
		n += 32 + int64(len(ce.Name))
		switch val := ce.Value.(type) {
		case string:
			n += int64(len(val))
		case []byte:
			n += int64(len(val))
		}
	}
	return n
}

func hasReadThroughTag(mk *models.Mock) bool {
	return mk != nil && mk.Spec.Metadata != nil &&
		mk.Spec.Metadata[models.MetadataReadThroughKey] == models.MetadataReadThroughValue
}

// extractReadThrough partitions out read-through-tagged mocks from slice in,
// returning the remaining non-read-through mocks and appending valid
// read-through mocks (with precomputed canonical keys and response digests,
// memoized by payload identity in memo) to out. Any mock tagged
// readThrough="true" that fails ReadThroughKey (e.g. a hand-corrupted write
// mock) is dropped fail-closed rather than leaking into filtered/startup trees.
// Read-through mocks never enter per-test or session/config trees so per-test
// precedence and handshake pools stay intact.
func extractReadThrough(in []*models.Mock, out *[]readThroughStaged, memo *readThroughMemo) []*models.Mock {
	if len(in) == 0 {
		return in
	}
	hasRT := false
	for _, mk := range in {
		if hasReadThroughTag(mk) {
			hasRT = true
			break
		}
	}
	if !hasRT {
		return in
	}
	rest := make([]*models.Mock, 0, len(in))
	for _, mk := range in {
		if hasReadThroughTag(mk) {
			if key, digest, ok := memo.lookupOrCompute(mk); ok {
				*out = append(*out, readThroughStaged{mock: mk, key: key, digest: digest})
			}
			continue
		}
		rest = append(rest, mk)
	}
	return rest
}

// MatchReadThrough serves a deduplicated read-only session read-through mock
// strictly by exact canonical request key match (models.ReadThroughRequestKey).
//
// Invariants:
//   - Writes / non-read-only calls NEVER match (ReadThroughRequestKey returns false).
//   - Strictly exact match: different sort, projection, filter, path, or query
//     produces a different canonical key and returns (nil, false).
//   - Reusable: never deletes/evicts the matched entry so subsequent tests or
//     workers on a cold replay pod can also warm their caches from it.
//   - Records usage with Usage=models.Updated and ReadThrough=true so
//     RemoveUnusedMocks keeps it while mappings.yaml and per-test dependency
//     assertions never claim ownership of it.
func (m *MockManager) MatchReadThrough(live *models.Mock) (*models.Mock, bool) {
	if m == nil || live == nil {
		return nil, false
	}
	key, ok := models.ReadThroughRequestKey(live)
	if !ok {
		return nil, false
	}
	m.treesMu.RLock()
	mk := m.readThrough.byKey[key]
	m.treesMu.RUnlock()
	if mk == nil || m.stalePooled(mk) {
		return nil, false
	}
	served := mk.DeepCopy()
	if err := served.HydrateResponse(); err != nil {
		if m.logger != nil {
			m.logger.Warn("read-through mock response hydration failed",
				zap.String("mockName", mk.Name), zap.Error(err))
		}
		return nil, false
	}
	m.recordReadThroughHit(mk, true)
	return served, true
}

// isReadThroughMock reports whether mk belongs to the staged read-through tier.
// Fast-paths on metadata tag so ordinary mocks take zero locks, then verifies
// membership in m.readThrough.byName so hand-tagged unstaged mocks are rejected.
func (m *MockManager) isReadThroughMock(mk *models.Mock) bool {
	if m == nil || mk == nil {
		return false
	}
	if !hasReadThroughTag(mk) {
		return false
	}
	return m.isReadThroughMockName(mk.Name)
}

func (m *MockManager) isReadThroughMockName(name string) bool {
	if m == nil || name == "" {
		return false
	}
	m.treesMu.RLock()
	_, ok := m.readThrough.byName[name]
	m.treesMu.RUnlock()
	return ok
}

// recordReadThroughHit flags a reusable hit on a read-through mock without
// evicting it from the tier. observe must be false when called inside a
// consume path (exactConsumeIn / deleteStartupTier) whose caller already
// invokes observeServed, preventing double observation.
func (m *MockManager) recordReadThroughHit(mk *models.Mock, observe bool) {
	if mk == nil || mk.Name == "" {
		return
	}
	_ = m.flagMockAsUsed(models.MockState{
		Name:             mk.Name,
		Kind:             mk.Kind,
		Usage:            models.Updated,
		IsFiltered:       false,
		SortOrder:        mk.TestModeInfo.SortOrder,
		Type:             mk.Spec.Metadata["type"],
		DataPlane:        dataPlaneTyped(mk),
		ReadThrough:      true,
		Lifetime:         mk.TestModeInfo.Lifetime,
		ReqTimestampMock: models.FormatMockTimestamp(mk.Spec.ReqTimestampMock),
		ResTimestampMock: models.FormatMockTimestamp(mk.Spec.ResTimestampMock),
	}, mk.TestModeInfo.StagedSet)
	if observe {
		m.observeServed(mk, nil)
	}
}

func (h *heldScope) MatchReadThrough(live *models.Mock) (*models.Mock, bool) {
	if h.moved() {
		return nil, false
	}
	return h.MockManager.MatchReadThrough(live)
}
