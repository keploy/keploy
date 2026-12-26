package replayer

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	mysqlutils "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/utils"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

const (
	mysqlServerMoreResultsExists  = 0x0008
	mysqlServerStatusCursorExists = 0x0040
	mysqlPartialExchangeMask      = mysqlServerMoreResultsExists | mysqlServerStatusCursorExists
)

func mysqlRawPacketHasIncompleteFlags(b []byte) bool {
	if len(b) < 9 {
		return false
	}
	if status, ok := mysqlutils.TerminatorStatus(b); ok {
		return status&mysqlPartialExchangeMask != 0
	}
	if b[4] == 0x00 {
		// OK packet: header(4) + 0x00(1) + lenenc(affected_rows) + lenenc(last_insert_id) + status_flags(2).
		p := b[5:]
		skipLenEnc := func(s []byte) ([]byte, bool) {
			if len(s) == 0 {
				return nil, false
			}
			switch s[0] {
			case 0xfc:
				if len(s) < 3 {
					return nil, false
				}
				return s[3:], true
			case 0xfd:
				if len(s) < 4 {
					return nil, false
				}
				return s[4:], true
			case 0xfe:
				if len(s) < 9 {
					return nil, false
				}
				return s[9:], true
			default:
				return s[1:], true
			}
		}
		var ok bool
		if p, ok = skipLenEnc(p); !ok {
			return false
		}
		if p, ok = skipLenEnc(p); !ok || len(p) < 2 {
			return false
		}
		return binary.LittleEndian.Uint16(p[:2])&mysqlPartialExchangeMask != 0
	}
	return false
}

func mysqlGenericResponseHasIncompleteFlags(gr *mysql.GenericResponse) bool {
	if gr == nil {
		return false
	}
	return mysqlRawPacketHasIncompleteFlags(gr.Data)
}

// mysqlResponseHasIncompleteExchange reports whether m is a COM_STMT_FETCH or
// carries SERVER_STATUS_CURSOR_EXISTS / SERVER_MORE_RESULTS_EXISTS so it is
// never lent from startup, background, or another test (Point 44).
func mysqlResponseHasIncompleteExchange(m *models.Mock) bool {
	if m == nil {
		return false
	}
	for _, rq := range m.Spec.MySQLRequests {
		if rq.Header != nil && rq.Header.Type == "COM_STMT_FETCH" {
			return true
		}
	}
	for _, rs := range m.Spec.MySQLResponses {
		switch msg := rs.Message.(type) {
		case *mysql.OKPacket:
			if msg != nil && msg.StatusFlags&mysqlPartialExchangeMask != 0 {
				return true
			}
		case *mysql.EOFPacket:
			if msg != nil && msg.StatusFlags&mysqlPartialExchangeMask != 0 {
				return true
			}
		case *mysql.TextResultSet:
			if msg != nil && (mysqlRawPacketHasIncompleteFlags(msg.EOFAfterColumns) || mysqlGenericResponseHasIncompleteFlags(msg.FinalResponse)) {
				return true
			}
		case *mysql.BinaryProtocolResultSet:
			if msg != nil && (mysqlRawPacketHasIncompleteFlags(msg.EOFAfterColumns) || mysqlGenericResponseHasIncompleteFlags(msg.FinalResponse)) {
				return true
			}
		}
	}
	return false
}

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
	resp        *mysql.Response
	recKey      [32]byte
	recDB       string
	recUser     string
	hasRec      bool
	moved       bool
	movedPeriod bool
}

type mysqlAuthPair struct {
	db   string
	user string
}

type mysqlRecKeyAuthSummary struct {
	firstUser string
	firstDB   string
	multiUser bool
	multiDB   bool
	pairs     []mysqlAuthPair
}

type mysqlAuthCheckInfo struct {
	minRank   int
	multiUser bool
	multiDB   bool
}

type mysqlPrepCacheKey struct {
	db    string
	user  string
	query string
}

type mysqlPrepCacheEntry struct {
	mock *models.Mock
	resp *mysql.Response
}

const maxMySQLPrepCachePerTest = 128

// mysqlLiveAnsweredState tracks, for the currently active open test on one
// store, the last answer given to each exact LIVE request by one of the test's
// own recordings (along with the recorded request key it paired with), which
// LIVE request consumed each own mock name, the per-test auth summary map
// keyed by recorded request key, and the lazily built per-test own-mock index.
// Switching to a newer test or restaging clears all per-test state so nothing
// leaks across tests, reruns, or stores; late callers from an older view number
// are ignored without wiping the newer open test.
type mysqlLiveAnsweredState struct {
	mu                sync.Mutex
	activeKey         mysqlMaskedTestKey
	byLiveKey         map[[32]byte]mysqlLiveAnsweredEntry
	spentMockLiveKey  map[string][32]byte
	spentMockDateKey  map[string]string
	authByRecKey      map[[32]byte]*mysqlRecKeyAuthSummary
	authByRecKeyBuilt bool
	ownIdx            *mysqlOwnTestIndex
	ownIdxBuilt       bool
	prepCache         map[mysqlPrepCacheKey]mysqlPrepCacheEntry
	closeCache        map[mysqlPrepCacheKey]*models.Mock
	takenByOtherWords []*models.Mock
	reclaimedOnce     map[string]struct{}
	inFlight          map[liveInFlightKey]map[*liveConsumeEntry]struct{}
	inFlightByLive    map[liveKeyWaitKey]map[*liveConsumeEntry]struct{}
}

func (s *mysqlLiveAnsweredState) clear() {
	s.mu.Lock()
	s.activeKey = mysqlMaskedTestKey{}
	s.byLiveKey = nil
	s.spentMockLiveKey = nil
	s.spentMockDateKey = nil
	s.authByRecKey = nil
	s.authByRecKeyBuilt = false
	s.ownIdx = nil
	s.ownIdxBuilt = false
	s.prepCache = nil
	s.closeCache = nil
	s.takenByOtherWords = nil
	s.reclaimedOnce = nil
	s.mu.Unlock()
}

func (s *mysqlLiveAnsweredState) clearIf(key mysqlMaskedTestKey) {
	s.mu.Lock()
	if s.activeKey == key {
		s.activeKey = mysqlMaskedTestKey{}
		s.byLiveKey = nil
		s.spentMockLiveKey = nil
		s.spentMockDateKey = nil
		s.authByRecKey = nil
		s.authByRecKeyBuilt = false
		s.ownIdx = nil
		s.ownIdxBuilt = false
		s.prepCache = nil
		s.closeCache = nil
		s.takenByOtherWords = nil
		s.reclaimedOnce = nil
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
	s.spentMockDateKey = nil
	s.authByRecKey = nil
	s.authByRecKeyBuilt = false
	s.ownIdx = nil
	s.ownIdxBuilt = false
	s.prepCache = nil
	s.closeCache = nil
	s.takenByOtherWords = nil
	s.reclaimedOnce = nil
	return true, false
}

func lookupMySQLPrepCache(mockDb integrations.MockMemDb, db, user, rawQuery string) (mysqlPrepCacheEntry, bool) {
	if mockDb == nil || rawQuery == "" {
		return mysqlPrepCacheEntry{}, false
	}
	testKey, ok := activeMaskedPairTestKey(mockDb)
	if !ok {
		return mysqlPrepCacheEntry{}, false
	}
	st := getMySQLLiveAnsweredState(mockDb)
	if st == nil {
		return mysqlPrepCacheEntry{}, false
	}
	k := mysqlPrepCacheKey{db: db, user: user, query: rawQuery}
	st.mu.Lock()
	if st.activeKey != testKey || !st.ownIdxBuilt || st.ownIdx == nil || st.ownIdx.hasPrep {
		st.mu.Unlock()
		return mysqlPrepCacheEntry{}, false
	}
	ent, hit := st.prepCache[k]
	st.mu.Unlock()
	return ent, hit && ent.mock != nil && ent.resp != nil
}

func storeMySQLPrepCache(mockDb integrations.MockMemDb, db, user, rawQuery string, m *models.Mock, resp *mysql.Response) {
	if mockDb == nil || rawQuery == "" || m == nil || resp == nil {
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
	k := mysqlPrepCacheKey{db: db, user: user, query: rawQuery}
	st.mu.Lock()
	armRestage, stale := st.resetIfTestChangedLocked(testKey)
	if !stale && len(st.prepCache) < maxMySQLPrepCachePerTest {
		if st.prepCache == nil {
			st.prepCache = make(map[mysqlPrepCacheKey]mysqlPrepCacheEntry, 4)
		}
		st.prepCache[k] = mysqlPrepCacheEntry{mock: m, resp: resp}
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
}

func lookupMySQLCloseCache(mockDb integrations.MockMemDb, db, user, closeQuery string) (*models.Mock, bool) {
	if mockDb == nil || closeQuery == "" {
		return nil, false
	}
	testKey, ok := activeMaskedPairTestKey(mockDb)
	if !ok {
		return nil, false
	}
	st := getMySQLLiveAnsweredState(mockDb)
	if st == nil {
		return nil, false
	}
	k := mysqlPrepCacheKey{db: db, user: user, query: closeQuery}
	st.mu.Lock()
	if st.activeKey != testKey || !st.ownIdxBuilt || st.ownIdx == nil || st.ownIdx.hasClose {
		st.mu.Unlock()
		return nil, false
	}
	m, hit := st.closeCache[k]
	st.mu.Unlock()
	return m, hit && m != nil
}

func storeMySQLCloseCache(mockDb integrations.MockMemDb, db, user, closeQuery string, m *models.Mock) {
	if mockDb == nil || closeQuery == "" || m == nil {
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
	k := mysqlPrepCacheKey{db: db, user: user, query: closeQuery}
	st.mu.Lock()
	armRestage, stale := st.resetIfTestChangedLocked(testKey)
	if !stale && len(st.closeCache) < maxMySQLPrepCachePerTest {
		if st.closeCache == nil {
			st.closeCache = make(map[mysqlPrepCacheKey]*models.Mock, 4)
		}
		st.closeCache[k] = m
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

// mysqlExecAllRecordedParamsNull reports whether a COM_STMT_EXECUTE packet has
// at least one statement parameter (excluding trailing query attributes) and
// every one of them is NULL. Pure-Python mysql-connector-python on MySQL 8
// produces this shape when recording prepared statements, hiding the real
// values; each such recording is served once in recorded order and is never
// repeated or lent.
func mysqlExecAllRecordedParamsNull(ep *mysql.StmtExecutePacket) bool {
	if ep == nil || len(ep.Parameters) == 0 {
		return false
	}
	own := executeOwnParameters(ep, -1)
	if len(own) == 0 {
		return false
	}
	for _, p := range own {
		if p.Value != nil {
			return false
		}
	}
	return true
}

// mysqlMockAllRecordedParamsNull reports whether mock is a COM_STMT_EXECUTE
// recording whose statement parameters are all NULL.
func mysqlMockAllRecordedParamsNull(mock *models.Mock) bool {
	if mock == nil || mock.Kind != models.MySQL {
		return false
	}
	for i := range mock.Spec.MySQLRequests {
		if ep, ok := mock.Spec.MySQLRequests[i].Message.(*mysql.StmtExecutePacket); ok && ep != nil {
			return mysqlExecAllRecordedParamsNull(ep)
		}
	}
	return false
}

// beginMySQLLiveConsume registers an in-flight consume of an own mock for the
// given LIVE request. Call the returned finish callback immediately after the
// store consume returns: finish(true) files the response and paired recorded
// request key under the LIVE request key and records which LIVE key took
// mock.Name; finish(false) only releases waiters. The callback is idempotent.
func beginMySQLLiveConsume(mockDb integrations.MockMemDb, req mysql.Request, decodeCtx *wire.DecodeContext, mock *models.Mock, resp *mysql.Response) func(consumed bool) {
	if mockDb == nil || mock == nil || mock.Name == "" || resp == nil || mysqlMockAllRecordedParamsNull(mock) {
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
	liveRecKey, hasLiveRec := mysqlCommandKey(req, decodeCtx, "", "")
	recDB, recUser := mysqlRecordedDBAndUserWithConn(mockDb, mock, decodeCtx != nil && !decodeCtx.UsernameUnknown && strings.TrimSpace(decodeCtx.Username) != "")
	liveDateKey, hasLiveDate := mysqlLiveDateSlotKey(req, "")
	moved := hasRec && (!hasLiveRec || recKey != liveRecKey)
	movedPeriod := moved && hasLiveDate && mysqlMockUsedPeriodBoundary(mockDb, mock, req)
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
							resp:        resp,
							recKey:      recKey,
							recDB:       keepDB,
							recUser:     keepUser,
							hasRec:      hasRec,
							moved:       moved,
							movedPeriod: movedPeriod,
						}
					}
					if len(st.spentMockLiveKey) < maxLiveAnsweredPerTest {
						st.spentMockLiveKey[mockName] = liveKey
					}
					if hasLiveDate {
						if st.spentMockDateKey == nil {
							st.spentMockDateKey = make(map[string]string)
						}
						if len(st.spentMockDateKey) < maxLiveAnsweredPerTest {
							st.spentMockDateKey[mockName] = liveDateKey
						}
					}
					if st.ownIdx != nil {
						st.ownIdx.markConsumed(mockName)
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
// refused-consume retry evaluates Door (b), or stops early when ctx is done.
func waitMySQLLiveConsume(ctx context.Context, mockDb integrations.MockMemDb, mockName string) {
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
		if ctx == nil {
			<-ch
			continue
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return
		}
	}
}

func (s *mysqlLiveAnsweredState) waitInFlightLive(ctx context.Context, testKey mysqlMaskedTestKey, liveKey [32]byte) {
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
		if ctx == nil {
			<-ch
			continue
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return
		}
	}
}

// lookupMySQLLiveAnsweredEntry returns the last answer (and paired recorded
// request key) given to this exact LIVE request by an own recording in the
// currently open test. Any concurrent in-flight consume for the same LIVE key
// is awaited first (bounded by ctx) so parallel calls never slip through the
// consume-to-file gap.
func lookupMySQLLiveAnsweredEntry(ctx context.Context, mockDb integrations.MockMemDb, req mysql.Request, decodeCtx *wire.DecodeContext) (mysqlLiveAnsweredEntry, bool) {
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
	st.waitInFlightLive(ctx, testKey, liveKey)
	if ctx != nil && ctx.Err() != nil {
		return mysqlLiveAnsweredEntry{}, false
	}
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
			st.spentMockDateKey = nil
			st.authByRecKey = nil
			st.authByRecKeyBuilt = false
			st.ownIdx = nil
			st.ownIdxBuilt = false
		}
		return mysqlLiveAnsweredEntry{}, false
	}
	entry, found := st.byLiveKey[liveKey]
	return entry, found && entry.resp != nil
}

func lookupMySQLLiveAnswered(ctx context.Context, mockDb integrations.MockMemDb, req mysql.Request, decodeCtx *wire.DecodeContext) (*mysql.Response, bool) {
	entry, ok := lookupMySQLLiveAnsweredEntry(ctx, mockDb, req, decodeCtx)
	return entry.resp, ok
}

func hasMySQLLiveAnswered(ctx context.Context, mockDb integrations.MockMemDb, req mysql.Request, decodeCtx *wire.DecodeContext) bool {
	_, ok := lookupMySQLLiveAnsweredEntry(ctx, mockDb, req, decodeCtx)
	return ok
}

// mysqlActiveRecordedWindow returns the open test's recorded [start, end]
// window under exact serving (SequenceViewOf) or window serving
// (CurrentTestWindow). Returns false when no test window is active.
func mysqlActiveRecordedWindow(mockDb integrations.MockMemDb) (time.Time, time.Time, bool) {
	if mockDb == nil {
		return time.Time{}, time.Time{}, false
	}
	if sv, ok := integrations.SequenceViewOf(mockDb); ok && !sv.Start.IsZero() && !sv.End.IsZero() {
		return sv.Start, sv.End, true
	}
	ws, we := mockDb.CurrentTestWindow()
	if !ws.IsZero() && !we.IsZero() {
		return ws, we, true
	}
	return time.Time{}, time.Time{}, false
}

// mysqlMockInRecordedWindow reports whether m's recorded request timestamp
// lies within [winStart, winEnd]. Undated mocks or zero windows return true.
func mysqlMockInRecordedWindow(m *models.Mock, winStart, winEnd time.Time) bool {
	if m == nil || winStart.IsZero() || winEnd.IsZero() {
		return true
	}
	req := m.Spec.ReqTimestampMock
	if req.IsZero() {
		return true
	}
	return !req.Before(winStart) && !req.After(winEnd)
}

// findPairedUnusedOwnMock returns the first unused own candidate in recorded
// order whose recorded request fingerprint equals entry.recKey and whose
// recorded database/user does not contradict entry (an unknown, absent, or
// masked database/user fits any in recorded order, while two known different
// values never pair). When an active recorded test window contains at least
// one unused own candidate in cands, out-of-window concurrent fallback
// candidates are never preferred over unused in-window recordings.
func findPairedUnusedOwnMock(mockDb integrations.MockMemDb, cands []*models.Mock, testsOwn func(*models.Mock) bool, entry mysqlLiveAnsweredEntry) *models.Mock {
	resolveUser := entry.recUser != ""
	winStart, winEnd, hasWin := mysqlActiveRecordedWindow(mockDb)
	requireInWin := false
	if hasWin {
		for _, cand := range cands {
			if cand == nil || len(cand.Spec.MySQLResponses) == 0 {
				continue
			}
			if testsOwn != nil && !testsOwn(cand) {
				continue
			}
			if mysqlMockInRecordedWindow(cand, winStart, winEnd) {
				requireInWin = true
				break
			}
		}
	}
	var concFallback *models.Mock
	for _, cand := range cands {
		if cand == nil || len(cand.Spec.MySQLResponses) == 0 {
			continue
		}
		if testsOwn != nil && !testsOwn(cand) {
			continue
		}
		if requireInWin && !mysqlMockInRecordedWindow(cand, winStart, winEnd) {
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
			if !cand.TestModeInfo.Concurrent {
				return cand
			}
			if concFallback == nil {
				concFallback = cand
			}
		}
	}
	return concFallback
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

// mysqlSpentMockServedDateKey returns the canonical calendar-day slot key of
// the LIVE request that consumed own mock m in the currently open test,
// falling back to m's own recorded calendar-day slot key when no live entry
// was cached. Used by Door (d) so a spent recording never answers a different
// calendar day.
func mysqlSpentMockServedDateKey(mockDb integrations.MockMemDb, m *models.Mock) (string, bool) {
	if m == nil {
		return "", false
	}
	if mockDb != nil && m.Name != "" {
		if testKey, ok := activeMaskedPairTestKey(mockDb); ok {
			if st := getMySQLLiveAnsweredState(mockDb); st != nil {
				st.mu.Lock()
				var dk string
				var found bool
				if st.activeKey == testKey && st.spentMockDateKey != nil {
					dk, found = st.spentMockDateKey[m.Name]
				}
				st.mu.Unlock()
				if found {
					return dk, true
				}
			}
		}
	}
	return mysqlMockRecordedDateSlotKey(m)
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

// mysqlSetAuthIndex caches the distinct recorded database names, login users,
// and destination ports across the staged set (computed once per set) along
// with live database/user names already observed during replay. This enables
// the rename rule: refuse for another database/user only when the live name
// also appears in the recording; otherwise treat as a rename (with one notice)
// and rank recorded names already in use live last.
type mysqlSetAuthIndexSlot struct{}

type mysqlSetAuthIndex struct {
	mu            sync.Mutex
	setKey        uint64
	built         bool
	recordedDBs   map[string]struct{}
	recordedUsers map[string]struct{}
	recordedPorts map[string]struct{}
	liveDBs       map[string]struct{}
	liveUsers     map[string]struct{}
}

func (idx *mysqlSetAuthIndex) resetLocked() {
	idx.built = false
	idx.setKey = 0
	idx.recordedDBs = nil
	idx.recordedUsers = nil
	idx.recordedPorts = nil
	idx.liveDBs = nil
	idx.liveUsers = nil
}

func getMySQLSetAuthIndex(mockDb integrations.MockMemDb) *mysqlSetAuthIndex {
	if mockDb == nil {
		return nil
	}
	target := unwrapMySQLRootMockDb(mockDb)
	if target == nil {
		target = mockDb
	}
	v, ok := integrations.Keep(target, mysqlSetAuthIndexSlot{}, func() any {
		return &mysqlSetAuthIndex{}
	})
	if !ok {
		return nil
	}
	idx, _ := v.(*mysqlSetAuthIndex)
	return idx
}

func (idx *mysqlSetAuthIndex) ensureBuilt(mockDb integrations.MockMemDb) {
	if idx == nil || mockDb == nil {
		return
	}
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	setKey := mysqlNoticeSetKey(rootDb)
	idx.mu.Lock()
	if idx.built && (setKey == 0 || idx.setKey == setKey) {
		idx.mu.Unlock()
		return
	}
	idx.mu.Unlock()

	dbs := make(map[string]struct{}, 4)
	users := make(map[string]struct{}, 4)
	ports := make(map[string]struct{}, 4)

	recordMock := func(m *models.Mock) {
		if m == nil || m.Kind != models.MySQL {
			return
		}
		if m.Spec.Metadata != nil {
			if !strings.EqualFold(strings.TrimSpace(m.Spec.Metadata["databaseUnknown"]), "true") {
				if db := strings.ToLower(strings.TrimSpace(m.Spec.Metadata["database"])); db != "" {
					dbs[db] = struct{}{}
				}
			}
			u := strings.TrimSpace(m.Spec.Metadata["user"])
			if u == "" {
				u = strings.TrimSpace(m.Spec.Metadata["username"])
			}
			if u != "" && !isMaskedLoginUser(u, m.Noise) {
				users[u] = struct{}{}
			}
			if p := strings.TrimSpace(m.Spec.Metadata["destPort"]); p != "" {
				ports[p] = struct{}{}
			}
		}
		for i := range m.Spec.MySQLRequests {
			switch msg := m.Spec.MySQLRequests[i].Message.(type) {
			case *mysql.HandshakeResponse41Packet:
				if msg != nil {
					if db := strings.ToLower(printable(strings.TrimSpace(msg.Database))); db != "" {
						dbs[db] = struct{}{}
					}
					if u := strings.TrimSpace(msg.Username); u != "" && !isMaskedLoginUser(u, m.Noise) {
						users[u] = struct{}{}
					}
				}
			case *mysql.InitDBPacket:
				if msg != nil {
					if db := strings.ToLower(strings.TrimSpace(msg.Schema)); db != "" {
						dbs[db] = struct{}{}
					}
				}
			}
		}
	}

	visited := false
	_, _ = integrations.RangeRecordedSet(rootDb, models.MySQL, func(_ string, load func() (*models.Mock, error)) bool {
		visited = true
		if m, err := load(); err == nil && m != nil {
			recordMock(m)
		}
		return true
	})
	if !visited {
		_, _ = integrations.RangeAllRecordedSet(rootDb, func(_ string, load func() (*models.Mock, error)) bool {
			visited = true
			if m, err := load(); err == nil && m != nil && m.Kind == models.MySQL {
				recordMock(m)
			}
			return true
		})
	}
	if !visited {
		if ms, err := rootDb.GetPerTestMocksInWindow(); err == nil {
			for _, m := range ms {
				recordMock(m)
			}
		}
		if ms, err := rootDb.GetStartupMocks(); err == nil {
			for _, m := range ms {
				recordMock(m)
			}
		}
		if ms, err := rootDb.GetSessionScopedMocks(); err == nil {
			for _, m := range ms {
				recordMock(m)
			}
		}
		if pool, _, ok := integrations.OutsideTestPool(rootDb, models.MySQL); ok {
			for _, m := range pool {
				recordMock(m)
			}
		}
	}

	idx.mu.Lock()
	if setKey != 0 && idx.setKey != 0 && idx.setKey != setKey {
		idx.liveDBs = nil
		idx.liveUsers = nil
	}
	idx.setKey = setKey
	idx.recordedDBs = dbs
	idx.recordedUsers = users
	idx.recordedPorts = ports
	idx.built = true
	idx.mu.Unlock()
	if setKey != 0 {
		idx.armWhenRestaged(rootDb, setKey)
	}
}

func (idx *mysqlSetAuthIndex) armWhenRestaged(rootDb integrations.MockMemDb, setKey uint64) {
	var inArm atomic.Bool
	inArm.Store(true)
	integrations.WhenRestaged(rootDb, mysqlSetAuthIndexSlot{}, func() {
		if cur := mysqlNoticeSetKey(rootDb); cur != 0 && cur == setKey && integrations.KeptGeneration(cur) {
			if !inArm.Load() {
				idx.armWhenRestaged(rootDb, setKey)
			}
			return
		}
		idx.mu.Lock()
		if idx.setKey == setKey {
			idx.resetLocked()
		}
		idx.mu.Unlock()
	})
	inArm.Store(false)
	if cur := mysqlNoticeSetKey(rootDb); cur == 0 || cur != setKey || !integrations.KeptGeneration(cur) {
		idx.mu.Lock()
		if idx.setKey == setKey {
			idx.resetLocked()
		}
		idx.mu.Unlock()
	}
}

func noteMySQLLiveAuth(mockDb integrations.MockMemDb, liveDB, liveUser string) {
	liveDB = strings.ToLower(strings.TrimSpace(liveDB))
	liveUser = strings.TrimSpace(liveUser)
	if (liveDB == "" && liveUser == "") || mockDb == nil || isProbeMockDb(mockDb) {
		return
	}
	idx := getMySQLSetAuthIndex(mockDb)
	if idx == nil {
		return
	}
	idx.ensureBuilt(mockDb)
	idx.mu.Lock()
	if liveDB != "" {
		if idx.liveDBs == nil {
			idx.liveDBs = make(map[string]struct{}, 4)
		}
		idx.liveDBs[liveDB] = struct{}{}
	}
	if liveUser != "" && !isMaskedLoginUser(liveUser, nil) {
		if idx.liveUsers == nil {
			idx.liveUsers = make(map[string]struct{}, 4)
		}
		idx.liveUsers[liveUser] = struct{}{}
	}
	idx.mu.Unlock()
}

func mysqlSetHasRecordedDB(mockDb integrations.MockMemDb, db string) bool {
	db = strings.ToLower(strings.TrimSpace(db))
	if db == "" || mockDb == nil {
		return false
	}
	idx := getMySQLSetAuthIndex(mockDb)
	if idx == nil {
		return false
	}
	idx.ensureBuilt(mockDb)
	idx.mu.Lock()
	_, ok := idx.recordedDBs[db]
	idx.mu.Unlock()
	return ok
}

func mysqlSetHasRecordedUser(mockDb integrations.MockMemDb, user string) bool {
	user = strings.TrimSpace(user)
	if user == "" || mockDb == nil {
		return false
	}
	idx := getMySQLSetAuthIndex(mockDb)
	if idx == nil {
		return false
	}
	idx.ensureBuilt(mockDb)
	idx.mu.Lock()
	_, ok := idx.recordedUsers[user]
	idx.mu.Unlock()
	return ok
}

func mysqlSetHasMultipleRecordedUsers(mockDb integrations.MockMemDb) bool {
	if mockDb == nil {
		return false
	}
	idx := getMySQLSetAuthIndex(mockDb)
	if idx == nil {
		return false
	}
	idx.ensureBuilt(mockDb)
	idx.mu.Lock()
	n := len(idx.recordedUsers)
	idx.mu.Unlock()
	return n >= 2
}

func mysqlSetHasMultipleRecordedDBs(mockDb integrations.MockMemDb) bool {
	if mockDb == nil {
		return false
	}
	idx := getMySQLSetAuthIndex(mockDb)
	if idx == nil {
		return false
	}
	idx.ensureBuilt(mockDb)
	idx.mu.Lock()
	n := len(idx.recordedDBs)
	idx.mu.Unlock()
	return n >= 2
}

func mysqlSetIsLiveDB(mockDb integrations.MockMemDb, db string) bool {
	db = strings.ToLower(strings.TrimSpace(db))
	if db == "" || mockDb == nil {
		return false
	}
	idx := getMySQLSetAuthIndex(mockDb)
	if idx == nil {
		return false
	}
	idx.mu.Lock()
	_, ok := idx.liveDBs[db]
	idx.mu.Unlock()
	return ok
}

func mysqlSetIsLiveUser(mockDb integrations.MockMemDb, user string) bool {
	user = strings.TrimSpace(user)
	if user == "" || mockDb == nil {
		return false
	}
	idx := getMySQLSetAuthIndex(mockDb)
	if idx == nil {
		return false
	}
	idx.mu.Lock()
	_, ok := idx.liveUsers[user]
	idx.mu.Unlock()
	return ok
}

func noticeMySQLAuthRenameOnce(logger *zap.Logger, mockDb integrations.MockMemDb, field, recVal, liveVal string) {
	if logger == nil || mockDb == nil || isProbeMockDb(mockDb) || recVal == "" || liveVal == "" || recVal == liveVal {
		return
	}
	key := "authrename:" + field + ":" + recVal + "->" + liveVal
	if markMySQLDynamicNoticeOnce(logger, mockDb, key) {
		logger.Info("mysql replay notice: renamed "+field+" matched against recording",
			zap.String("field", field),
			zap.String("recorded", recVal),
			zap.String("live", liveVal))
	}
}

func mysqlNoticeIfRenamedServed(logger *zap.Logger, mockDb integrations.MockMemDb, m *models.Mock, decodeCtx *wire.DecodeContext) {
	if logger == nil || mockDb == nil || m == nil || decodeCtx == nil || isProbeMockDb(mockDb) {
		return
	}
	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	if liveDB == "" && liveUser == "" {
		return
	}
	recDB, recUser := mysqlRecordedDBAndUserWithConn(mockDb, m, liveUser != "")
	if liveDB != "" && recDB != "" && recDB != liveDB && !mysqlSetHasRecordedDB(mockDb, liveDB) {
		noticeMySQLAuthRenameOnce(logger, mockDb, "database", recDB, liveDB)
	}
	if liveUser != "" && recUser != "" && recUser != liveUser && !mysqlSetHasRecordedUser(mockDb, liveUser) {
		noticeMySQLAuthRenameOnce(logger, mockDb, "user", recUser, liveUser)
	}
}

// mysqlOtherAuthDiff returns ("database" or "user", recorded, live) when m
// belongs to another known database or user while the live database/user also
// appears in the recorded set. Never returns a password.
func mysqlOtherAuthDiff(mockDb integrations.MockMemDb, m *models.Mock, decodeCtx *wire.DecodeContext) (field, recVal, liveVal string) {
	if m == nil || decodeCtx == nil {
		return "", "", ""
	}
	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	if liveDB == "" && liveUser == "" {
		return "", "", ""
	}
	recDB, recUser := mysqlRecordedDBAndUserWithConn(mockDb, m, liveUser != "")
	if liveDB != "" && recDB != "" && recDB != liveDB && mysqlSetHasRecordedDB(mockDb, liveDB) {
		return "database", recDB, liveDB
	}
	if liveUser != "" && recUser != "" && recUser != liveUser && mysqlSetHasRecordedUser(mockDb, liveUser) {
		return "user", recUser, liveUser
	}
	return "", "", ""
}

// mysqlOwnAuthIsOtherKnown reports whether m carries a KNOWN different login
// user or database than the live connection AND the live name also appears in
// the recorded set (never true for Unknown/absent/masked or for a renamed
// database/user that occurs nowhere in the recording).
func mysqlOwnAuthIsOtherKnown(mockDb integrations.MockMemDb, m *models.Mock, decodeCtx *wire.DecodeContext) bool {
	field, _, _ := mysqlOtherAuthDiff(mockDb, m, decodeCtx)
	return field != ""
}

// mysqlMockMatchesLiveCommandIgnoringAuth reports whether m records the exact
// same COM_QUERY or COM_STMT_EXECUTE statement and parameter values as req
// (ignoring login user and database). It returns the resolved recorded SQL
// string when matched so miss reports can identify the recording cleanly.
func mysqlMockMatchesLiveCommandIgnoringAuth(
	m *models.Mock,
	req mysql.Request,
	liveStatement string,
	liveExec liveExecStatement,
	liveStatementParams int,
	statementQuery func(*mysql.PacketBundle, string, uint32) (string, error),
) (string, bool) {
	if m == nil || m.Kind != models.MySQL || req.Header == nil || len(m.Spec.MySQLRequests) == 0 {
		return "", false
	}
	var rec *mysql.Request
	for i := range m.Spec.MySQLRequests {
		r := &m.Spec.MySQLRequests[i]
		if r.Header != nil && r.Header.Type == req.Header.Type {
			rec = r
			break
		}
	}
	if rec == nil {
		return "", false
	}
	switch req.Header.Type {
	case comQuery:
		if liveStatement == "" {
			return "", false
		}
		qp, ok := rec.Message.(*mysql.QueryPacket)
		if !ok || qp == nil || qp.Query == "" {
			return "", false
		}
		if sqlStatementIdentity(qp.Query) != liveStatement {
			return "", false
		}
		return qp.Query, true
	case comStmtExecute:
		if liveExec.identity == "" {
			return "", false
		}
		ep, ok := rec.Message.(*mysql.StmtExecutePacket)
		if !ok || ep == nil {
			return "", false
		}
		recSQL := ""
		if statementQuery != nil {
			if q, err := statementQuery(&rec.PacketBundle, m.Spec.Metadata["connID"], ep.StatementID); err == nil {
				recSQL = q
			}
		}
		if recSQL == "" {
			recSQL = rec.StoredQuery()
		}
		if recSQL == "" || sqlStatementIdentity(recSQL) != liveExec.identity {
			return "", false
		}
		if !executeParamsMatchExact(m, req, liveStatementParams) {
			return "", false
		}
		return recSQL, true
	default:
		return "", false
	}
}

// mysqlAuthFieldRank computes the 0..2 affinity rank of one auth field
// (database or user) consistently for both candidate ranking and per-call
// minimum-rank computation:
//   - Same known value (rec == live): 0
//   - Unknown recorded value (rec == ""): 1 when multi, else 0
//   - Different known value (rec != live):
//   - If live appears in the recorded set (not a rename): 2
//   - If live is renamed (absent from recording) and rec is in use live: 2 (last)
//   - If live is renamed and rec is NOT in use live: 1 (ahead of live-seen, behind unknown)
func mysqlAuthFieldRank(recVal, liveVal string, multi, liveInSet, recIsLive bool) int {
	if liveVal == "" || recVal == liveVal {
		return 0
	}
	if recVal == "" {
		if multi {
			return 1
		}
		return 0
	}
	if liveInSet || recIsLive {
		return 2
	}
	return 1
}

// mysqlOwnAuthRankWithMulti implements login/database candidate ordering.
// Combined rank is userRank*3 + dbRank in 0..8; it never refuses.
func mysqlOwnAuthRankWithMulti(mockDb integrations.MockMemDb, m *models.Mock, decodeCtx *wire.DecodeContext, multiUser, multiDB bool) int {
	if m == nil || decodeCtx == nil {
		return 0
	}
	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	if liveDB == "" && liveUser == "" {
		return 0
	}
	recDB, recUser := mysqlRecordedDBAndUserWithConn(mockDb, m, liveUser != "")
	userRank := mysqlAuthFieldRank(recUser, liveUser, multiUser,
		liveUser != "" && mysqlSetHasRecordedUser(mockDb, liveUser),
		recUser != "" && mysqlSetIsLiveUser(mockDb, recUser))
	dbRank := mysqlAuthFieldRank(recDB, liveDB, multiDB,
		liveDB != "" && mysqlSetHasRecordedDB(mockDb, liveDB),
		recDB != "" && mysqlSetIsLiveDB(mockDb, recDB))
	return userRank*3 + dbRank
}

// mysqlOwnAuthRankForCall ranks a test's own recording by login/DB affinity
// using ONLY the open test's recordings of the SAME call (recKey) so an
// unrelated statement on a second DB/login never reorders a call whose own
// recordings hold only one known DB/login.
func mysqlOwnAuthRankForCall(mockDb integrations.MockMemDb, m *models.Mock, req mysql.Request, decodeCtx *wire.DecodeContext) int {
	if m == nil || decodeCtx == nil {
		return 0
	}
	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	if liveDB == "" && liveUser == "" {
		return 0
	}
	recDB, recUser := mysqlRecordedDBAndUserWithConn(mockDb, m, liveUser != "")
	// Fast path: same known user and same known DB always rank 0 without any scan.
	if (liveUser == "" || recUser == liveUser) && (liveDB == "" || recDB == liveDB) {
		return 0
	}
	info := mysqlCallAuthInfo(mockDb, req, decodeCtx)
	return mysqlOwnAuthRankWithMulti(mockDb, m, decodeCtx, info.multiUser, info.multiDB)
}

func computeAuthInfoFromSummary(mockDb integrations.MockMemDb, summary *mysqlRecKeyAuthSummary, liveDB, liveUser string) mysqlAuthCheckInfo {
	if summary == nil || len(summary.pairs) == 0 {
		return mysqlAuthCheckInfo{}
	}
	liveUserInSet := liveUser != "" && mysqlSetHasRecordedUser(mockDb, liveUser)
	liveDBInSet := liveDB != "" && mysqlSetHasRecordedDB(mockDb, liveDB)
	minRank := 8
	for _, p := range summary.pairs {
		userRank := mysqlAuthFieldRank(p.user, liveUser, summary.multiUser, liveUserInSet, p.user != "" && mysqlSetIsLiveUser(mockDb, p.user))
		dbRank := mysqlAuthFieldRank(p.db, liveDB, summary.multiDB, liveDBInSet, p.db != "" && mysqlSetIsLiveDB(mockDb, p.db))
		if r := userRank*3 + dbRank; r < minRank {
			minRank = r
			if minRank == 0 {
				break
			}
		}
	}
	return mysqlAuthCheckInfo{
		minRank:   minRank,
		multiUser: summary.multiUser,
		multiDB:   summary.multiDB,
	}
}

// mysqlCallAuthInfo returns the cached Point 31 auth summary (lowest rank,
// multiUser, multiDB) computed ONLY over the open test's own MySQL recordings
// of the same call key (mysqlCommandKey(req, decodeCtx, "", "")). On the first
// call in an open test that misses the same-user/same-DB shortcut, it builds
// st.authByRecKey in ONE single pass over GetPerTestMocksInWindow() outside
// st.mu (Point 39), making every subsequent exact call O(1) even when
// recorded database/login is unknown or CI replays under another login.
func mysqlCallAuthInfo(mockDb integrations.MockMemDb, req mysql.Request, decodeCtx *wire.DecodeContext) mysqlAuthCheckInfo {
	if mockDb == nil || decodeCtx == nil || isProbeMockDb(mockDb) {
		return mysqlAuthCheckInfo{}
	}
	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	if liveDB == "" && liveUser == "" {
		return mysqlAuthCheckInfo{}
	}
	recKey, hasKey := mysqlCommandKey(req, decodeCtx, "", "")
	if !hasKey {
		return mysqlAuthCheckInfo{}
	}
	testKey, ok := activeMaskedPairTestKey(mockDb)
	if !ok {
		return mysqlAuthCheckInfo{}
	}
	st := getMySQLLiveAnsweredState(mockDb)
	if st == nil {
		return mysqlAuthCheckInfo{}
	}
	st.mu.Lock()
	if st.activeKey == testKey && st.authByRecKeyBuilt {
		summary := st.authByRecKey[recKey]
		st.mu.Unlock()
		return computeAuthInfoFromSummary(mockDb, summary, liveDB, liveUser)
	}
	st.mu.Unlock()

	ownMocks, err := mockDb.GetPerTestMocksInWindow()
	if err != nil {
		return mysqlAuthCheckInfo{}
	}
	built := make(map[[32]byte]*mysqlRecKeyAuthSummary, len(ownMocks))
	for _, m := range ownMocks {
		if m == nil || m.Kind != models.MySQL || (len(m.Spec.MySQLRequests) != 1 && skippedAtCommandPhase(m)) {
			continue
		}
		mk, mkOK := mysqlRecordedCallKey(m)
		if !mkOK {
			continue
		}
		// Always resolve handshake login via connID when building the shared
		// per-test summary so a first call with empty liveUser never leaves
		// multiUser=false for a later call with a known liveUser.
		recDB, recUser := mysqlRecordedDBAndUserWithConn(mockDb, m, true)
		sum := built[mk]
		if sum == nil {
			sum = &mysqlRecKeyAuthSummary{}
			built[mk] = sum
		}
		if recUser != "" {
			if sum.firstUser == "" {
				sum.firstUser = recUser
			} else if recUser != sum.firstUser {
				sum.multiUser = true
			}
		}
		if recDB != "" {
			if sum.firstDB == "" {
				sum.firstDB = recDB
			} else if recDB != sum.firstDB {
				sum.multiDB = true
			}
		}
		pair := mysqlAuthPair{db: recDB, user: recUser}
		seen := false
		for _, ep := range sum.pairs {
			if ep == pair {
				seen = true
				break
			}
		}
		if !seen {
			sum.pairs = append(sum.pairs, pair)
		}
	}

	var armRestage bool
	var summary *mysqlRecKeyAuthSummary
	st.mu.Lock()
	var stale bool
	armRestage, stale = st.resetIfTestChangedLocked(testKey)
	if !stale {
		if !st.authByRecKeyBuilt {
			st.authByRecKey = built
			st.authByRecKeyBuilt = true
		}
		summary = st.authByRecKey[recKey]
	} else {
		summary = built[recKey]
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
	return computeAuthInfoFromSummary(mockDb, summary, liveDB, liveUser)
}

// mysqlCallMinAuthRank returns the lowest Point 31 auth rank (0..8) among the
// open test's own recordings of the same call.
func mysqlCallMinAuthRank(mockDb integrations.MockMemDb, req mysql.Request, decodeCtx *wire.DecodeContext) int {
	return mysqlCallAuthInfo(mockDb, req, decodeCtx).minRank
}

// orderSliceByOwnAuth stably orders candidates with own non-Concurrent
// recordings strictly ahead of Concurrent neighbour recordings, and within each
// tier by login/DB affinity rank (putting live-seen DBs/users last on rename).
func orderSliceByOwnAuth[T any](mockDb integrations.MockMemDb, cands []T, mockOf func(T) *models.Mock, decodeCtx *wire.DecodeContext) []T {
	if len(cands) <= 1 {
		return cands
	}
	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	hasAuth := decodeCtx != nil && (liveDB != "" || liveUser != "")
	multiUser := liveUser != "" && mysqlSetHasMultipleRecordedUsers(mockDb)
	multiDB := liveDB != "" && mysqlSetHasMultipleRecordedDBs(mockDb)
	var firstUser, firstDB string
	hasConc := false
	hasNonConc := false
	for _, c := range cands {
		m := mockOf(c)
		if m != nil && m.TestModeInfo.Concurrent {
			hasConc = true
		} else {
			hasNonConc = true
		}
		if hasAuth && (!multiUser || !multiDB) {
			recDB, recUser := mysqlRecordedDBAndUserWithConn(mockDb, m, liveUser != "")
			if recUser != "" {
				if firstUser == "" {
					firstUser = recUser
				} else if recUser != firstUser {
					multiUser = true
				}
			}
			if recDB != "" {
				if firstDB == "" {
					firstDB = recDB
				} else if recDB != firstDB {
					multiDB = true
				}
			}
		}
	}
	if !hasAuth && (!hasConc || !hasNonConc) {
		return cands
	}
	rankOf := func(c T) int {
		m := mockOf(c)
		r := 0
		if hasAuth {
			r = mysqlOwnAuthRankWithMulti(mockDb, m, decodeCtx, multiUser, multiDB)
		}
		if m != nil && m.TestModeInfo.Concurrent {
			r += 9
		}
		return r
	}
	prev := -1
	inOrder := true
	for _, c := range cands {
		r := rankOf(c)
		if r < prev {
			inOrder = false
			break
		}
		prev = r
	}
	if inOrder {
		return cands
	}
	var buckets [18][]T
	for _, c := range cands {
		r := rankOf(c)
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
		writeLiveStr(h, foldKey(sqlStatementIdentity(liveSQL)))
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

var mysqlSHA256BufPool = sync.Pool{
	New: func() any {
		return new([512]byte)
	},
}

func writeLiveUint64(h hash.Hash, v uint64) {
	bp := mysqlSHA256BufPool.Get().(*[512]byte)
	binary.LittleEndian.PutUint64(bp[:8], v)
	_, _ = h.Write(bp[:8])
	mysqlSHA256BufPool.Put(bp)
}

func writeSHA256String(h hash.Hash, s string) {
	if len(s) == 0 {
		return
	}
	bp := mysqlSHA256BufPool.Get().(*[512]byte)
	for i := 0; i < len(s); i += len(bp) {
		n := copy(bp[:], s[i:])
		_, _ = h.Write(bp[:n])
	}
	mysqlSHA256BufPool.Put(bp)
}

func writeLiveStr(h hash.Hash, s string) {
	writeLiveUint64(h, uint64(len(s)))
	writeSHA256String(h, s)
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
	// Normalize all numeric Go types (int/uint/float32/float64) into one
	// canonical hash form matching paramValueEqual so a Node mysql2 DOUBLE
	// reloaded as YAML int (or float32 reloaded as float64) hashes into the
	// same exact bucket; Step 1 confirms typesSentByBoth + paramValueEqual.
	writeCanonFloat := func(f float64, isFloat32 bool) {
		if !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f {
			if f == 0 {
				f = 0
			}
			if f >= -9223372036854775808.0 && f < 9223372036854775808.0 {
				_, _ = h.Write([]byte{3})
				writeLiveUint64(h, uint64(int64(f)))
				return
			}
			if f >= 9223372036854775808.0 && f < 18446744073709551616.0 {
				_, _ = h.Write([]byte{4})
				writeLiveUint64(h, uint64(f))
				return
			}
		}
		_, _ = h.Write([]byte{5})
		if isFloat32 || p.Type == uint16(mysql.FieldTypeFloat) {
			writeLiveUint64(h, uint64(math.Float32bits(float32(f))))
			return
		}
		writeLiveUint64(h, math.Float64bits(f))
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
		if uint64(v) <= math.MaxInt64 {
			_, _ = h.Write([]byte{3})
			writeLiveUint64(h, uint64(v))
		} else {
			_, _ = h.Write([]byte{4})
			writeLiveUint64(h, uint64(v))
		}
	case uint8:
		_, _ = h.Write([]byte{3})
		writeLiveUint64(h, uint64(v))
	case uint16:
		_, _ = h.Write([]byte{3})
		writeLiveUint64(h, uint64(v))
	case uint32:
		_, _ = h.Write([]byte{3})
		writeLiveUint64(h, uint64(v))
	case uint64:
		if v <= math.MaxInt64 {
			_, _ = h.Write([]byte{3})
			writeLiveUint64(h, v)
		} else {
			_, _ = h.Write([]byte{4})
			writeLiveUint64(h, v)
		}
	case float32:
		writeCanonFloat(float64(v), true)
	case float64:
		writeCanonFloat(v, false)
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
