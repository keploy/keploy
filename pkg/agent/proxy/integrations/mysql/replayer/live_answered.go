package replayer

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash"
	"io"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

// mysqlLiveAnsweredSlot is the store-scoped Keep/WhenRestaged slot tracking
// answers served by the open test's own recordings, filed under the LIVE
// request values that received them (never under the recorded request values).
type mysqlLiveAnsweredSlot struct{}

const maxLiveAnsweredPerTest = 65536

type liveInFlightKey struct {
	testKey  mysqlMaskedTestKey
	mockName string
}

type liveKeyWaitKey struct {
	testKey mysqlMaskedTestKey
	liveKey [32]byte
}

type liveConsumeEntry struct {
	done chan struct{}
}

type mysqlLiveAnsweredEntry struct {
	resp    *mysql.Response
	recKey  [32]byte
	recDB   string
	recUser string
	hasRec  bool
}

// mysqlLiveAnsweredState tracks, for the currently active open test on one
// store, the last answer given to each exact LIVE request by one of the test's
// own recordings (along with the recorded request key it paired with) and which
// LIVE request consumed each own mock name. Switching to a newer test or
// restaging clears both maps so state never leaks across tests, reruns, or
// stores; late callers from an older view number are ignored without wiping
// the newer open test.
type mysqlAuthCheckKey struct {
	db   string
	user string
}

type mysqlLiveAnsweredState struct {
	mu               sync.Mutex
	activeKey        mysqlMaskedTestKey
	byLiveKey        map[[32]byte]mysqlLiveAnsweredEntry
	spentMockLiveKey map[string][32]byte
	authZeroKnown    map[mysqlAuthCheckKey]bool
	inFlight         map[liveInFlightKey]map[*liveConsumeEntry]struct{}
	inFlightByLive   map[liveKeyWaitKey]map[*liveConsumeEntry]struct{}
}

func (s *mysqlLiveAnsweredState) clear() {
	s.mu.Lock()
	s.activeKey = mysqlMaskedTestKey{}
	s.byLiveKey = nil
	s.spentMockLiveKey = nil
	s.authZeroKnown = nil
	s.mu.Unlock()
}

func (s *mysqlLiveAnsweredState) clearIf(key mysqlMaskedTestKey) {
	s.mu.Lock()
	if s.activeKey == key {
		s.activeKey = mysqlMaskedTestKey{}
		s.byLiveKey = nil
		s.spentMockLiveKey = nil
		s.authZeroKnown = nil
	}
	s.mu.Unlock()
}

func isStaleTestKey(active, incoming mysqlMaskedTestKey) bool {
	return active.view != 0 && incoming.view != 0 && incoming.view < active.view
}

func (s *mysqlLiveAnsweredState) resetIfTestChangedLocked(key mysqlMaskedTestKey) (armRestage bool, stale bool) {
	if s.activeKey == key {
		return false, false
	}
	if isStaleTestKey(s.activeKey, key) {
		return false, true
	}
	s.activeKey = key
	s.byLiveKey = nil
	s.spentMockLiveKey = nil
	s.authZeroKnown = nil
	return true, false
}

func getMySQLLiveAnsweredState(mockDb integrations.MockMemDb) *mysqlLiveAnsweredState {
	if mockDb == nil {
		return nil
	}
	v, ok := integrations.Keep(mockDb, mysqlLiveAnsweredSlot{}, func() any {
		return &mysqlLiveAnsweredState{}
	})
	if !ok {
		return nil
	}
	st, _ := v.(*mysqlLiveAnsweredState)
	return st
}

// beginMySQLLiveConsume registers an in-flight consume of an own mock for the
// given LIVE request. Call the returned finish callback immediately after the
// store consume returns: finish(true) files the response and paired recorded
// request key under the LIVE request key and records which LIVE key took
// mock.Name; finish(false) only releases waiters. The callback is idempotent.
func beginMySQLLiveConsume(mockDb integrations.MockMemDb, req mysql.Request, decodeCtx *wire.DecodeContext, mock *models.Mock, resp *mysql.Response) func(consumed bool) {
	if mockDb == nil || mock == nil || mock.Name == "" || resp == nil {
		return nil
	}
	testKey, ok := activeMaskedPairTestKey(mockDb)
	if !ok {
		return nil
	}
	liveKey, ok := mysqlLiveCallKey(req, decodeCtx)
	if !ok {
		return nil
	}
	st := getMySQLLiveAnsweredState(mockDb)
	if st == nil {
		return nil
	}
	recKey, hasRec := mysqlRecordedCallKey(mock)
	recDB, recUser := mysqlRecordedDBAndUserWithConn(mockDb, mock, decodeCtx != nil && !decodeCtx.UsernameUnknown && strings.TrimSpace(decodeCtx.Username) != "")
	mockName := mock.Name
	entry := &liveConsumeEntry{done: make(chan struct{})}
	ifKey := liveInFlightKey{testKey: testKey, mockName: mockName}
	lkKey := liveKeyWaitKey{testKey: testKey, liveKey: liveKey}

	st.mu.Lock()
	if st.inFlight == nil {
		st.inFlight = make(map[liveInFlightKey]map[*liveConsumeEntry]struct{})
	}
	set := st.inFlight[ifKey]
	if set == nil {
		set = make(map[*liveConsumeEntry]struct{})
		st.inFlight[ifKey] = set
	}
	set[entry] = struct{}{}

	if st.inFlightByLive == nil {
		st.inFlightByLive = make(map[liveKeyWaitKey]map[*liveConsumeEntry]struct{})
	}
	lset := st.inFlightByLive[lkKey]
	if lset == nil {
		lset = make(map[*liveConsumeEntry]struct{})
		st.inFlightByLive[lkKey] = lset
	}
	lset[entry] = struct{}{}
	st.mu.Unlock()

	var once sync.Once
	return func(consumed bool) {
		once.Do(func() {
			var armRestage bool
			st.mu.Lock()
			if set := st.inFlight[ifKey]; set != nil {
				delete(set, entry)
				if len(set) == 0 {
					delete(st.inFlight, ifKey)
				}
			}
			if lset := st.inFlightByLive[lkKey]; lset != nil {
				delete(lset, entry)
				if len(lset) == 0 {
					delete(st.inFlightByLive, lkKey)
				}
			}
			if consumed {
				var stale bool
				armRestage, stale = st.resetIfTestChangedLocked(testKey)
				if !stale {
					if st.byLiveKey == nil {
						st.byLiveKey = make(map[[32]byte]mysqlLiveAnsweredEntry)
					}
					if st.spentMockLiveKey == nil {
						st.spentMockLiveKey = make(map[string][32]byte)
					}
					if prev, exists := st.byLiveKey[liveKey]; exists || len(st.byLiveKey) < maxLiveAnsweredPerTest {
						keepDB, keepUser := recDB, recUser
						if exists && prev.hasRec && hasRec && prev.recKey == recKey {
							if keepDB == "" {
								keepDB = prev.recDB
							}
							if keepUser == "" {
								keepUser = prev.recUser
							}
						}
						st.byLiveKey[liveKey] = mysqlLiveAnsweredEntry{
							resp:    resp,
							recKey:  recKey,
							recDB:   keepDB,
							recUser: keepUser,
							hasRec:  hasRec,
						}
					}
					if len(st.spentMockLiveKey) < maxLiveAnsweredPerTest {
						st.spentMockLiveKey[mockName] = liveKey
					}
				}
			}
			st.mu.Unlock()
			close(entry.done)
			if armRestage {
				integrations.WhenRestaged(mockDb, mysqlLiveAnsweredSlot{}, func() {
					st.clear()
				})
				if curKey, curOK := activeMaskedPairTestKey(mockDb); !curOK || curKey != testKey {
					st.clearIf(testKey)
				}
			}
		})
	}
}

// waitMySQLLiveConsume waits for any concurrent own-mock consume of mockName
// in the active test to finish publishing its live-answered entry before a
// refused-consume retry evaluates Door (b).
func waitMySQLLiveConsume(mockDb integrations.MockMemDb, mockName string) {
	if mockDb == nil || mockName == "" {
		return
	}
	testKey, ok := activeMaskedPairTestKey(mockDb)
	if !ok {
		return
	}
	st := getMySQLLiveAnsweredState(mockDb)
	if st == nil {
		return
	}
	ifKey := liveInFlightKey{testKey: testKey, mockName: mockName}
	st.mu.Lock()
	set := st.inFlight[ifKey]
	var waitChs []chan struct{}
	if len(set) > 0 {
		waitChs = make([]chan struct{}, 0, len(set))
		for e := range set {
			waitChs = append(waitChs, e.done)
		}
	}
	st.mu.Unlock()
	for _, ch := range waitChs {
		<-ch
	}
}

func (s *mysqlLiveAnsweredState) waitInFlightLive(testKey mysqlMaskedTestKey, liveKey [32]byte) {
	lkKey := liveKeyWaitKey{testKey: testKey, liveKey: liveKey}
	s.mu.Lock()
	set := s.inFlightByLive[lkKey]
	var waitChs []chan struct{}
	if len(set) > 0 {
		waitChs = make([]chan struct{}, 0, len(set))
		for e := range set {
			waitChs = append(waitChs, e.done)
		}
	}
	s.mu.Unlock()
	for _, ch := range waitChs {
		<-ch
	}
}

// lookupMySQLLiveAnsweredEntry returns the last answer (and paired recorded
// request key) given to this exact LIVE request by an own recording in the
// currently open test. Any concurrent in-flight consume for the same LIVE key
// is awaited first so parallel calls never slip through the consume-to-file gap.
func lookupMySQLLiveAnsweredEntry(mockDb integrations.MockMemDb, req mysql.Request, decodeCtx *wire.DecodeContext) (mysqlLiveAnsweredEntry, bool) {
	testKey, ok := activeMaskedPairTestKey(mockDb)
	if !ok {
		return mysqlLiveAnsweredEntry{}, false
	}
	liveKey, ok := mysqlLiveCallKey(req, decodeCtx)
	if !ok {
		return mysqlLiveAnsweredEntry{}, false
	}
	st := getMySQLLiveAnsweredState(mockDb)
	if st == nil {
		return mysqlLiveAnsweredEntry{}, false
	}
	st.waitInFlightLive(testKey, liveKey)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.activeKey != testKey {
		if isStaleTestKey(st.activeKey, testKey) {
			return mysqlLiveAnsweredEntry{}, false
		}
		if st.activeKey != (mysqlMaskedTestKey{}) {
			st.activeKey = mysqlMaskedTestKey{}
			st.byLiveKey = nil
			st.spentMockLiveKey = nil
			st.authZeroKnown = nil
		}
		return mysqlLiveAnsweredEntry{}, false
	}
	entry, found := st.byLiveKey[liveKey]
	return entry, found && entry.resp != nil
}

func lookupMySQLLiveAnswered(mockDb integrations.MockMemDb, req mysql.Request, decodeCtx *wire.DecodeContext) (*mysql.Response, bool) {
	entry, ok := lookupMySQLLiveAnsweredEntry(mockDb, req, decodeCtx)
	return entry.resp, ok
}

func hasMySQLLiveAnswered(mockDb integrations.MockMemDb, req mysql.Request, decodeCtx *wire.DecodeContext) bool {
	_, ok := lookupMySQLLiveAnsweredEntry(mockDb, req, decodeCtx)
	return ok
}

// findPairedUnusedOwnMock returns the first unused own candidate in recorded
// order whose recorded request fingerprint equals entry.recKey and whose
// recorded database/user does not contradict entry (an unknown, absent, or
// masked database/user fits any in recorded order, while two known different
// values never pair — Points 20 and 21b).
func findPairedUnusedOwnMock(mockDb integrations.MockMemDb, cands []*models.Mock, testsOwn func(*models.Mock) bool, entry mysqlLiveAnsweredEntry) *models.Mock {
	resolveUser := entry.recUser != ""
	for _, cand := range cands {
		if cand == nil || len(cand.Spec.MySQLResponses) == 0 {
			continue
		}
		if testsOwn != nil && !testsOwn(cand) {
			continue
		}
		if candKey, ok := mysqlRecordedCallKey(cand); ok && candKey == entry.recKey {
			candDB, candUser := mysqlRecordedDBAndUserWithConn(mockDb, cand, resolveUser)
			if entry.recDB != "" && candDB != "" && entry.recDB != candDB {
				continue
			}
			if entry.recUser != "" && candUser != "" && entry.recUser != candUser {
				continue
			}
			return cand
		}
	}
	return nil
}

// wasMySQLMockTakenByOtherLive reports whether own mockName was already
// consumed in this open test by a DIFFERENT LIVE request (e.g., a look-alike).
func wasMySQLMockTakenByOtherLive(mockDb integrations.MockMemDb, req mysql.Request, decodeCtx *wire.DecodeContext, mockName string) bool {
	if mockName == "" {
		return false
	}
	testKey, ok := activeMaskedPairTestKey(mockDb)
	if !ok {
		return false
	}
	liveKey, ok := mysqlLiveCallKey(req, decodeCtx)
	if !ok {
		return false
	}
	st := getMySQLLiveAnsweredState(mockDb)
	if st == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.activeKey != testKey {
		return false
	}
	takenKey, taken := st.spentMockLiveKey[mockName]
	return taken && takenKey != liveKey
}

// mysqlRecordedDBAndUser extracts the known recorded database (lowercased) and
// non-masked user (case-sensitive, matching MySQL username semantics and
// cold_cache_mysql.go's user-before-username precedence). Unknown, absent, or
// masked fields return "" so they pair with any known value.
func mysqlRecordedDBAndUser(m *models.Mock) (dbName, userName string) {
	if m == nil || m.Spec.Metadata == nil {
		return "", ""
	}
	if !strings.EqualFold(strings.TrimSpace(m.Spec.Metadata["databaseUnknown"]), "true") {
		dbName = strings.ToLower(strings.TrimSpace(m.Spec.Metadata["database"]))
	}
	u := strings.TrimSpace(m.Spec.Metadata["user"])
	if u == "" {
		u = strings.TrimSpace(m.Spec.Metadata["username"])
	}
	if u != "" && !isMaskedLoginUser(u, m.Noise) {
		userName = u
	}
	return dbName, userName
}

// mysqlRecordedDBAndUserWithConn extends mysqlRecordedDBAndUser by falling back
// to the connection's recorded HandshakeResponse41 username (via connID) only
// when resolveConnUser is true and metadata carried no user/username.
func mysqlRecordedDBAndUserWithConn(mockDb integrations.MockMemDb, m *models.Mock, resolveConnUser bool) (dbName, userName string) {
	dbName, userName = mysqlRecordedDBAndUser(m)
	if userName != "" || !resolveConnUser || mockDb == nil || m == nil || m.Spec.Metadata == nil {
		return dbName, userName
	}
	if strings.TrimSpace(m.Spec.Metadata["connID"]) == "" {
		return dbName, userName
	}
	u, masked, ambig := recordedLoginUserForMock(mockDb, m)
	if !masked && !ambig {
		userName = u
	}
	return dbName, userName
}

// mysqlLiveDBAndUser extracts the live connection's known database (lowercased)
// and non-masked login username (case-sensitive).
func mysqlLiveDBAndUser(decodeCtx *wire.DecodeContext) (liveDB, liveUser string) {
	if decodeCtx == nil {
		return "", ""
	}
	if !decodeCtx.DatabaseUnknown {
		liveDB = strings.ToLower(strings.TrimSpace(decodeCtx.Database))
	}
	if !decodeCtx.UsernameUnknown {
		u := strings.TrimSpace(decodeCtx.Username)
		if u != "" && !isMaskedLoginUser(u, nil) {
			liveUser = u
		}
	}
	return liveDB, liveUser
}

// mysqlOwnAuthRank ranks a test's own recording by login user and database
// affinity against the live connection (Points 21b and 21e): 0 is same known
// login/db OR unknown/absent/masked (preserving recorded order across mid-stream
// pooled connections and fresh connections, matching v3.13.23), while only a
// known DIFFERENT login or database ranks later (1..3); it never refuses.
func mysqlOwnAuthRank(mockDb integrations.MockMemDb, m *models.Mock, decodeCtx *wire.DecodeContext) int {
	if m == nil || decodeCtx == nil {
		return 0
	}
	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	if liveDB == "" && liveUser == "" {
		return 0
	}
	recDB, recUser := mysqlRecordedDBAndUserWithConn(mockDb, m, liveUser != "")
	userRank := 0
	if liveUser != "" && recUser != "" && recUser != liveUser {
		userRank = 1
	}
	dbRank := 0
	if liveDB != "" && recDB != "" && recDB != liveDB {
		dbRank = 1
	}
	return userRank*2 + dbRank
}

// mysqlTestCanHaveZeroAuth reports whether the open test owns at least one
// MySQL recording with mysqlOwnAuthRank == 0 for the live connection's
// (database, username). It is consulted ONLY after a command hits a recording
// with authRank > 0 and is cached per (active test, db, user), keeping CI runs
// where every query uses one different login O(N) instead of O(N^2).
func mysqlTestCanHaveZeroAuth(mockDb integrations.MockMemDb, decodeCtx *wire.DecodeContext) bool {
	if mockDb == nil || decodeCtx == nil {
		return true
	}
	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	if liveDB == "" && liveUser == "" {
		return true
	}
	testKey, ok := activeMaskedPairTestKey(mockDb)
	if !ok {
		return true
	}
	st := getMySQLLiveAnsweredState(mockDb)
	if st == nil {
		return true
	}
	ck := mysqlAuthCheckKey{db: liveDB, user: liveUser}
	st.mu.Lock()
	if st.activeKey == testKey {
		if v, cached := st.authZeroKnown[ck]; cached {
			st.mu.Unlock()
			return v
		}
	}
	st.mu.Unlock()

	ownMocks, err := mockDb.GetPerTestMocksInWindow()
	if err != nil {
		return true
	}
	hasZero := false
	for _, m := range ownMocks {
		if m == nil || m.Kind != models.MySQL || skippedAtCommandPhase(m) {
			continue
		}
		if mysqlOwnAuthRank(mockDb, m, decodeCtx) == 0 {
			hasZero = true
			break
		}
	}

	var armRestage bool
	st.mu.Lock()
	var stale bool
	armRestage, stale = st.resetIfTestChangedLocked(testKey)
	if !stale {
		if st.authZeroKnown == nil {
			st.authZeroKnown = make(map[mysqlAuthCheckKey]bool)
		}
		if len(st.authZeroKnown) < 32 {
			st.authZeroKnown[ck] = hasZero
		}
	}
	st.mu.Unlock()
	if armRestage {
		integrations.WhenRestaged(mockDb, mysqlLiveAnsweredSlot{}, func() {
			st.clear()
		})
		if curKey, curOK := activeMaskedPairTestKey(mockDb); !curOK || curKey != testKey {
			st.clearIf(testKey)
		}
	}
	return hasZero
}

// orderSliceByOwnAuth stably orders candidates by mysqlOwnAuthRank (same known
// or unknown login/db first, then different known login/db, preserving recorded
// order within each rank). Returns cands unchanged with zero allocations when
// live auth is empty or ranks are already non-decreasing.
func orderSliceByOwnAuth[T any](mockDb integrations.MockMemDb, cands []T, mockOf func(T) *models.Mock, decodeCtx *wire.DecodeContext) []T {
	if len(cands) <= 1 || decodeCtx == nil {
		return cands
	}
	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	if liveDB == "" && liveUser == "" {
		return cands
	}
	prev := -1
	inOrder := true
	for _, c := range cands {
		r := mysqlOwnAuthRank(mockDb, mockOf(c), decodeCtx)
		if r < prev {
			inOrder = false
			break
		}
		prev = r
	}
	if inOrder {
		return cands
	}
	var buckets [4][]T
	for _, c := range cands {
		r := mysqlOwnAuthRank(mockDb, mockOf(c), decodeCtx)
		buckets[r] = append(buckets[r], c)
	}
	out := make([]T, 0, len(cands))
	for i := range buckets {
		out = append(out, buckets[i]...)
	}
	return out
}

func orderMySQLCandsByOwnAuth(mockDb integrations.MockMemDb, cands []*models.Mock, decodeCtx *wire.DecodeContext) []*models.Mock {
	return orderSliceByOwnAuth(mockDb, cands, func(m *models.Mock) *models.Mock { return m }, decodeCtx)
}

// mysqlRecordedCallKey builds the canonical fingerprint of a recorded MySQL
// mock's command/SQL/parameters (database and user are compared separately in
// findPairedUnusedOwnMock so databaseUnknown/absent metadata still pairs with
// known database metadata).
func mysqlRecordedCallKey(m *models.Mock) ([32]byte, bool) {
	var zero [32]byte
	if m == nil || len(m.Spec.MySQLRequests) == 0 {
		return zero, false
	}
	return mysqlCommandKey(m.Spec.MySQLRequests[0], nil, "", "")
}

// mysqlLiveCallKey builds a fixed-size collision-resistant fingerprint of the
// LIVE MySQL command's semantic content, including connection database, login
// user (case-sensitive), command type, SQL identity, exact literal/parameter
// values, read query attributes, schema, or send-long-data bytes. Two calls
// that differ in any of these are never treated as repeats of each other.
func mysqlLiveCallKey(req mysql.Request, decodeCtx *wire.DecodeContext) ([32]byte, bool) {
	var dbName, userName string
	if decodeCtx != nil {
		if !decodeCtx.DatabaseUnknown {
			dbName = strings.ToLower(strings.TrimSpace(decodeCtx.Database))
		}
		if !decodeCtx.UsernameUnknown {
			userName = strings.TrimSpace(decodeCtx.Username)
		}
	}
	return mysqlCommandKey(req, decodeCtx, dbName, userName)
}

func mysqlCommandKey(req mysql.Request, decodeCtx *wire.DecodeContext, dbName, userName string) ([32]byte, bool) {
	var zero [32]byte
	if req.Header == nil {
		return zero, false
	}
	cmdType := req.Header.Type
	if cmdType == "" || cmdType == "COM_STMT_CLOSE" || cmdType == "COM_STMT_RESET" {
		return zero, false
	}
	h := sha256.New()
	writeLiveStr(h, cmdType)
	writeLiveStr(h, dbName)
	writeLiveStr(h, userName)
	switch cmdType {
	case "COM_QUERY":
		qp, ok := req.Message.(*mysql.QueryPacket)
		if !ok || qp == nil {
			return zero, false
		}
		writeLiveStr(h, sqlStatementIdentity(qp.Query))
		if readsQueryAttributes(qp.Query) && len(qp.Parameters) > 0 {
			if names, ok := attributesRead(qp.Query); ok {
				writeLiveAttrMap(h, readAttributes(qp.Parameters, names))
			} else {
				writeLiveParams(h, qp.Parameters)
			}
		}
	case "COM_STMT_EXECUTE":
		ep, ok := req.Message.(*mysql.StmtExecutePacket)
		if !ok || ep == nil {
			return zero, false
		}
		stmtParams := -1
		var liveSQL string
		if decodeCtx != nil {
			if prep := decodeCtx.PreparedStatements[ep.StatementID]; prep != nil {
				stmtParams = int(prep.NumParams)
			}
			liveSQL = decodeCtx.StmtIDToQuery[ep.StatementID]
		}
		if liveSQL == "" {
			liveSQL = req.StoredQuery()
		}
		writeLiveStr(h, sqlStatementIdentity(liveSQL))
		if len(ep.Parameters) > 0 {
			params, attrs := executeBodyParameters(ep, stmtParams, liveSQL)
			writeLiveParams(h, params)
			writeLiveAttrMap(h, attrs)
		} else if len(ep.LegacyParameters) > 0 {
			writeLiveUint64(h, uint64(len(ep.LegacyParameters)))
			for _, lp := range ep.LegacyParameters {
				writeLiveStr(h, lp.Name)
				writeLiveParam(h, lp)
			}
		}
	case "COM_STMT_PREPARE":
		sp, ok := req.Message.(*mysql.StmtPreparePacket)
		if !ok || sp == nil {
			return zero, false
		}
		writeLiveStr(h, sqlStatementIdentity(sp.Query))
	case "COM_INIT_DB":
		ip, ok := req.Message.(*mysql.InitDBPacket)
		if !ok || ip == nil {
			return zero, false
		}
		writeLiveStr(h, ip.Schema)
	case "COM_STMT_SEND_LONG_DATA":
		sp, ok := req.Message.(*mysql.StmtSendLongDataPacket)
		if !ok || sp == nil {
			return zero, false
		}
		writeLiveUint64(h, uint64(sp.ParameterID))
		writeLiveBytes(h, sp.Data)
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum, true
}

func writeLiveUint64(h hash.Hash, v uint64) {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], v)
	_, _ = h.Write(buf[:])
}

func writeLiveStr(h hash.Hash, s string) {
	writeLiveUint64(h, uint64(len(s)))
	_, _ = io.WriteString(h, s)
}

func writeLiveBytes(h hash.Hash, b []byte) {
	writeLiveUint64(h, uint64(len(b)))
	_, _ = h.Write(b)
}

func writeLiveParams(h hash.Hash, params []mysql.Parameter) {
	writeLiveUint64(h, uint64(len(params)))
	for i := range params {
		writeLiveParam(h, params[i])
	}
}

func writeLiveAttrMap(h hash.Hash, attrs map[string]mysql.Parameter) {
	writeLiveUint64(h, uint64(len(attrs)))
	if len(attrs) == 0 {
		return
	}
	names := make([]string, 0, len(attrs))
	for k := range attrs {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		writeLiveStr(h, k)
		writeLiveParam(h, attrs[k])
	}
}

func writeLiveParam(h hash.Hash, p mysql.Parameter) {
	writeLiveUint64(h, uint64(p.Type))
	if p.Unsigned {
		_, _ = h.Write([]byte{1})
	} else {
		_, _ = h.Write([]byte{0})
	}
	switch v := p.Value.(type) {
	case nil:
		_, _ = h.Write([]byte{0})
	case string:
		_, _ = h.Write([]byte{1})
		writeLiveStr(h, v)
	case []byte:
		_, _ = h.Write([]byte{2})
		writeLiveBytes(h, v)
	case int:
		_, _ = h.Write([]byte{3})
		writeLiveUint64(h, uint64(int64(v)))
	case int8:
		_, _ = h.Write([]byte{3})
		writeLiveUint64(h, uint64(int64(v)))
	case int16:
		_, _ = h.Write([]byte{3})
		writeLiveUint64(h, uint64(int64(v)))
	case int32:
		_, _ = h.Write([]byte{3})
		writeLiveUint64(h, uint64(int64(v)))
	case int64:
		_, _ = h.Write([]byte{3})
		writeLiveUint64(h, uint64(v))
	case uint:
		_, _ = h.Write([]byte{4})
		writeLiveUint64(h, uint64(v))
	case uint8:
		_, _ = h.Write([]byte{4})
		writeLiveUint64(h, uint64(v))
	case uint16:
		_, _ = h.Write([]byte{4})
		writeLiveUint64(h, uint64(v))
	case uint32:
		_, _ = h.Write([]byte{4})
		writeLiveUint64(h, uint64(v))
	case uint64:
		_, _ = h.Write([]byte{4})
		writeLiveUint64(h, v)
	case float32:
		_, _ = h.Write([]byte{5})
		writeLiveUint64(h, math.Float64bits(float64(v)))
	case float64:
		_, _ = h.Write([]byte{5})
		writeLiveUint64(h, math.Float64bits(v))
	case bool:
		_, _ = h.Write([]byte{6})
		if v {
			_, _ = h.Write([]byte{1})
		} else {
			_, _ = h.Write([]byte{0})
		}
	case time.Time:
		_, _ = h.Write([]byte{7})
		writeLiveStr(h, v.UTC().Format(time.RFC3339Nano))
	default:
		_, _ = h.Write([]byte{8})
		writeLiveStr(h, fmt.Sprintf("%T:%v", v, v))
	}
}
