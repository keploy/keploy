package replayer

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	mysqlutils "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/utils"
	_ "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/vitesslog"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
	"vitess.io/vitess/go/vt/sqlparser"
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
	resp          *mysql.Response
	recKey        [32]byte
	recDB         string
	recUser       string
	hasRec        bool
	moved         bool
	movedPeriod   bool
	sawDiffBareOK bool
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
						sawDiffBareOK := exists && prev.sawDiffBareOK
						if exists && !sawDiffBareOK {
							if prevAff, ok1 := mysqlBareOKReceiptAffectedRows(prev.resp); ok1 {
								if curAff, ok2 := mysqlBareOKReceiptAffectedRows(resp); ok2 && curAff != prevAff {
									sawDiffBareOK = true
								}
							}
						}
						st.byLiveKey[liveKey] = mysqlLiveAnsweredEntry{
							resp:          resp,
							recKey:        recKey,
							recDB:         keepDB,
							recUser:       keepUser,
							hasRec:        hasRec,
							moved:         moved,
							movedPeriod:   movedPeriod,
							sawDiffBareOK: sawDiffBareOK,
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

type mysqlSetAuthBuildFlight struct {
	done chan struct{}
}

type mysqlSetAuthIndex struct {
	mu            sync.Mutex
	setKey        uint64
	liveSetKey    uint64
	built         bool
	inFlight      map[uint64]*mysqlSetAuthBuildFlight
	recordedDBs   map[string]struct{}
	recordedUsers map[string]struct{}
	recordedPorts map[string]struct{}
	liveDBs       map[string]struct{}
	liveUsers     map[string]struct{}
	foreignServed map[string]map[string]struct{}
}

func (idx *mysqlSetAuthIndex) resetLocked() {
	idx.built = false
	idx.setKey = 0
	idx.liveSetKey = 0
	idx.recordedDBs = nil
	idx.recordedUsers = nil
	idx.recordedPorts = nil
	idx.liveDBs = nil
	idx.liveUsers = nil
	idx.foreignServed = nil
}

func (idx *mysqlSetAuthIndex) invalidateIfStale(rootDb integrations.MockMemDb) bool {
	curKey := mysqlNoticeSetKey(rootDb)
	idx.mu.Lock()
	if !idx.built {
		if curKey == 0 || !integrations.KeptGeneration(curKey) || idx.liveSetKey != curKey {
			idx.resetLocked()
		}
		idx.mu.Unlock()
		return true
	}
	if curKey == 0 || !integrations.KeptGeneration(curKey) || curKey != idx.setKey {
		idx.resetLocked()
		idx.mu.Unlock()
		return true
	}
	idx.mu.Unlock()
	return false
}

func (idx *mysqlSetAuthIndex) armWhenRestaged(rootDb integrations.MockMemDb) {
	var inArm atomic.Bool
	inArm.Store(true)
	integrations.WhenRestaged(rootDb, mysqlSetAuthIndexSlot{}, func() {
		if !idx.invalidateIfStale(rootDb) && !inArm.Load() {
			idx.armWhenRestaged(rootDb)
		}
	})
	inArm.Store(false)
	idx.invalidateIfStale(rootDb)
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
	cacheable := setKey != 0 && integrations.KeptGeneration(setKey)
	for {
		idx.mu.Lock()
		if idx.built && ((setKey == 0 && idx.setKey == 0) || (cacheable && idx.setKey == setKey)) {
			idx.mu.Unlock()
			return
		}
		if cacheable {
			if f, waiting := idx.inFlight[setKey]; waiting {
				idx.mu.Unlock()
				<-f.done
				continue
			}
			if idx.inFlight == nil {
				idx.inFlight = make(map[uint64]*mysqlSetAuthBuildFlight, 2)
			}
			f := &mysqlSetAuthBuildFlight{done: make(chan struct{})}
			idx.inFlight[setKey] = f
			idx.mu.Unlock()
			defer func(key uint64, fl *mysqlSetAuthBuildFlight) {
				idx.mu.Lock()
				if cur, ok := idx.inFlight[key]; ok && cur == fl {
					delete(idx.inFlight, key)
				}
				close(fl.done)
				idx.mu.Unlock()
			}(setKey, f)
			break
		}
		idx.mu.Unlock()
		break
	}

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
	if usedIdx, keyErr := integrations.RangeRecordedSetByKeys(rootDb, models.MySQL, mysqlAuthIndexKeys, func(_ string, load func() (*models.Mock, error)) bool {
		if m, err := load(); err == nil && m != nil {
			recordMock(m)
		}
		return true
	}); usedIdx && keyErr == nil {
		if len(dbs) == 0 && len(users) == 0 {
			if ms, err := rootDb.GetStartupMocks(); err == nil {
				for _, m := range ms {
					recordMock(m)
				}
			}
			if ms, err := rootDb.GetPerTestMocksInWindow(); err == nil {
				for _, m := range ms {
					recordMock(m)
				}
			}
			if ms, err := rootDb.GetSessionScopedMocks(); err == nil {
				for _, m := range ms {
					recordMock(m)
				}
			}
		}
		if len(dbs) > 0 || len(users) > 0 {
			visited = true
		}
	}
	if !visited {
		_, _ = integrations.RangeRecordedSetRequestsOnly(rootDb, models.MySQL, func(_ string, load func() (*models.Mock, error)) bool {
			visited = true
			if m, err := load(); err == nil && m != nil {
				recordMock(m)
			}
			return true
		})
	}
	if !visited {
		_, _ = integrations.RangeAllRecordedSetRequestsOnly(rootDb, func(_ string, load func() (*models.Mock, error)) bool {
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

	afterKey := mysqlNoticeSetKey(rootDb)
	shouldArm := false
	idx.mu.Lock()
	if setKey != 0 && idx.liveSetKey != 0 && idx.liveSetKey != setKey {
		idx.liveDBs = nil
		idx.liveUsers = nil
		idx.foreignServed = nil
		idx.liveSetKey = setKey
	}
	if !cacheable || afterKey == setKey {
		idx.setKey = setKey
		idx.recordedDBs = dbs
		idx.recordedUsers = users
		idx.recordedPorts = ports
		idx.built = true
		shouldArm = cacheable
	}
	idx.mu.Unlock()
	if shouldArm {
		idx.armWhenRestaged(rootDb)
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
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	setKey := mysqlNoticeSetKey(rootDb)
	idx.mu.Lock()
	if setKey != 0 && idx.liveSetKey != 0 && idx.liveSetKey != setKey {
		idx.liveDBs = nil
		idx.liveUsers = nil
		idx.foreignServed = nil
	}
	if setKey != 0 {
		idx.liveSetKey = setKey
	}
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
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	setKey := mysqlNoticeSetKey(rootDb)
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.liveSetKey != 0 && (setKey == 0 || !integrations.KeptGeneration(setKey) || idx.liveSetKey != setKey) {
		return false
	}
	_, ok := idx.liveDBs[db]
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
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	setKey := mysqlNoticeSetKey(rootDb)
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.liveSetKey != 0 && (setKey == 0 || !integrations.KeptGeneration(setKey) || idx.liveSetKey != setKey) {
		return false
	}
	_, ok := idx.liveUsers[user]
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

// mysqlSingleLiveLoginInMultiUserSet reports whether the replay has so far
// shown at most one login user while the recording contains multiple login
// users (in that single-login case, login name says nothing and the open
// test's own recordings answer in recorded order).
func mysqlSingleLiveLoginInMultiUserSet(mockDb integrations.MockMemDb) bool {
	if mockDb == nil {
		return false
	}
	idx := getMySQLSetAuthIndex(mockDb)
	if idx == nil {
		return false
	}
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	setKey := mysqlNoticeSetKey(rootDb)
	idx.mu.Lock()
	liveCount := len(idx.liveUsers)
	if idx.liveSetKey != 0 && (setKey == 0 || !integrations.KeptGeneration(setKey) || idx.liveSetKey != setKey) {
		liveCount = 0
	}
	idx.mu.Unlock()
	if liveCount > 1 {
		return false
	}
	idx.ensureBuilt(mockDb)
	idx.mu.Lock()
	recCount := len(idx.recordedUsers)
	liveCount = len(idx.liveUsers)
	if idx.liveSetKey != 0 && (setKey == 0 || !integrations.KeptGeneration(setKey) || idx.liveSetKey != setKey) {
		liveCount = 0
	}
	idx.mu.Unlock()
	return recCount >= 2 && liveCount <= 1
}

type mysqlOutsideSlotRole uint8

const (
	mysqlSlotRoleUnknown mysqlOutsideSlotRole = iota
	mysqlSlotRoleRowKey                       // WHERE =/IN key or INSERT/UPDATE/DELETE row-identifying column
	mysqlSlotRoleFilter                       // non-equality WHERE filter (>, >=, <, <=, <>, !=, LIKE)
	mysqlSlotRolePayload                      // write payload value (SET expr or non-ID INSERT column)
)

func isMySQLRowKeyColumnName(col string) bool {
	c := strings.ToLower(strings.Trim(col, "`\" "))
	if c == "" {
		return false
	}
	switch c {
	case "id", "pk", "key", "k", "code", "uid", "uuid", "guid", "slug", "email", "username":
		return true
	}
	return strings.HasSuffix(c, "_id") || strings.HasSuffix(c, "_pk") || strings.HasSuffix(c, "_key")
}

type mysqlOutsideSlotRolesKey struct {
	sql      string
	prepared bool
}

type mysqlOutsideSlotRolesEntry struct {
	roles     []mysqlOutsideSlotRole
	hasRowKey bool
	ok        bool
}

const maxMySQLOutsideSlotRolesCache = 4096

var (
	mysqlOutsideSlotRolesMu    sync.RWMutex
	mysqlOutsideSlotRolesCache = make(map[mysqlOutsideSlotRolesKey]mysqlOutsideSlotRolesEntry, 64)
)

// classifyMySQLOutsideSlotRoles maps each positional literal (for COM_QUERY) or
// placeholder (for COM_STMT_EXECUTE) in sqlText to its row-identity role.
// Callers must treat the returned roles slice as read-only.
func classifyMySQLOutsideSlotRoles(sqlText string, prepared bool) (roles []mysqlOutsideSlotRole, hasRowKey bool, ok bool) {
	if sqlText == "" {
		return nil, false, false
	}
	cacheKey := mysqlOutsideSlotRolesKey{sql: sqlText, prepared: prepared}
	mysqlOutsideSlotRolesMu.RLock()
	if ent, hit := mysqlOutsideSlotRolesCache[cacheKey]; hit {
		mysqlOutsideSlotRolesMu.RUnlock()
		return ent.roles, ent.hasRowKey, ent.ok
	}
	mysqlOutsideSlotRolesMu.RUnlock()
	p := getReadOnlyParser()
	if p == nil {
		return nil, false, false
	}
	stmt, err := p.Parse(sqlText)
	if err != nil || stmt == nil {
		mysqlOutsideSlotRolesMu.Lock()
		if len(mysqlOutsideSlotRolesCache) >= maxMySQLOutsideSlotRolesCache {
			clear(mysqlOutsideSlotRolesCache)
		}
		mysqlOutsideSlotRolesCache[cacheKey] = mysqlOutsideSlotRolesEntry{}
		mysqlOutsideSlotRolesMu.Unlock()
		return nil, false, false
	}
	var nodes []sqlparser.SQLNode
	nodeRole := make(map[sqlparser.SQLNode]mysqlOutsideSlotRole, 8)
	markExpr := func(expr sqlparser.SQLNode, role mysqlOutsideSlotRole) {
		if expr == nil {
			return
		}
		_ = sqlparser.Walk(func(n sqlparser.SQLNode) (bool, error) {
			if prepared {
				if arg, ok := n.(*sqlparser.Argument); ok && arg != nil {
					if _, set := nodeRole[arg]; !set || role == mysqlSlotRoleRowKey {
						nodeRole[arg] = role
					}
				}
			} else {
				if lit, ok := n.(*sqlparser.Literal); ok && lit != nil {
					if _, set := nodeRole[lit]; !set || role == mysqlSlotRoleRowKey {
						nodeRole[lit] = role
					}
				}
			}
			return true, nil
		}, expr)
	}
	switch s := stmt.(type) {
	case *sqlparser.Insert:
		cols := make([]string, len(s.Columns))
		for i, c := range s.Columns {
			cols[i] = c.String()
		}
		if rows, ok := s.Rows.(sqlparser.Values); ok {
			for _, row := range rows {
				for ci, expr := range row {
					role := mysqlSlotRolePayload
					if ci < len(cols) && isMySQLRowKeyColumnName(cols[ci]) {
						role = mysqlSlotRoleRowKey
						hasRowKey = true
					}
					markExpr(expr, role)
				}
			}
		}
		if s.OnDup != nil {
			for _, u := range s.OnDup {
				if u != nil {
					markExpr(u.Expr, mysqlSlotRolePayload)
				}
			}
		}
	case *sqlparser.Update:
		for _, u := range s.Exprs {
			if u != nil {
				markExpr(u.Expr, mysqlSlotRolePayload)
			}
		}
		if s.Where != nil {
			markExpr(s.Where, mysqlSlotRoleRowKey)
			hasRowKey = true
		}
	case *sqlparser.Delete:
		if s.Where != nil {
			markExpr(s.Where, mysqlSlotRoleRowKey)
			hasRowKey = true
		}
	default:
		_ = sqlparser.Walk(func(n sqlparser.SQLNode) (bool, error) {
			if cmp, ok := n.(*sqlparser.ComparisonExpr); ok && cmp != nil {
				role := mysqlSlotRoleFilter
				switch cmp.Operator {
				case sqlparser.EqualOp, sqlparser.NullSafeEqualOp, sqlparser.InOp:
					role = mysqlSlotRoleRowKey
					hasRowKey = true
				}
				markExpr(cmp.Left, role)
				markExpr(cmp.Right, role)
			}
			return true, nil
		}, stmt)
	}
	_ = sqlparser.Walk(func(n sqlparser.SQLNode) (bool, error) {
		if prepared {
			if arg, ok := n.(*sqlparser.Argument); ok && arg != nil {
				nodes = append(nodes, arg)
			}
		} else {
			if lit, ok := n.(*sqlparser.Literal); ok && lit != nil {
				nodes = append(nodes, lit)
			}
		}
		return true, nil
	}, stmt)
	roles = make([]mysqlOutsideSlotRole, len(nodes))
	for i, n := range nodes {
		roles[i] = nodeRole[n]
	}
	mysqlOutsideSlotRolesMu.Lock()
	if len(mysqlOutsideSlotRolesCache) >= maxMySQLOutsideSlotRolesCache {
		clear(mysqlOutsideSlotRolesCache)
	}
	mysqlOutsideSlotRolesCache[cacheKey] = mysqlOutsideSlotRolesEntry{
		roles:     roles,
		hasRowKey: hasRowKey,
		ok:        true,
	}
	mysqlOutsideSlotRolesMu.Unlock()
	return roles, hasRowKey, true
}

func looksLikeMySQLUUID36(s string) bool {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return false
	}
	for i := 0; i < 36; i++ {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

// isMySQLPlainNonDateInt reports whether s is a 1..8 digit ASCII decimal
// integer that cannot be a 4-digit calendar year (1900..2199), a 6-digit
// compact YYYYMM/YYYYWW (1900..2199 prefix), or an 8-digit compact YYYYMMDD
// (1900..2199 prefix). With an empty field name and no inbound-pair or
// observed-changing override, dynamicval.MatchFieldValueVerdict always returns
// VerdictDifferent for any two distinct values satisfying this predicate.
func isMySQLPlainNonDateInt(s string) bool {
	n := len(s)
	if n == 0 || n > 8 {
		return false
	}
	for i := 0; i < n; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	if n == 4 || n == 6 || n == 8 {
		y := int(s[0]-'0')*1000 + int(s[1]-'0')*100 + int(s[2]-'0')*10 + int(s[3]-'0')
		if y >= 1900 && y <= 2199 {
			return false
		}
	}
	return true
}

// mysqlOutsideSlotDiffAllowed reports whether slot k differing from rv to lv
// is safe for the outside-of-test released fallback: row-identifying keys must
// match identically or pass the outside-recording changed-value guard; write
// payloads may differ freely only at app start (before the first test), while
// in between-test gaps differing write payloads must still pass dynamicval and
// the outside-recording changed-value guard; non-equality read filters (when
// the row key matched) may differ.
func mysqlOutsideSlotDiffAllowed(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	m *models.Mock,
	colName string,
	slotRole mysqlOutsideSlotRole,
	hasRowKey bool,
	isWrite bool,
	rv, lv string,
	cOpts dynamicval.Options,
) bool {
	if isWrite && slotRole == mysqlSlotRolePayload && isMySQLAtAppStart(mockDb) {
		return true
	}
	if !isWrite && slotRole == mysqlSlotRoleFilter && hasRowKey {
		return true
	}
	if cOpts.IsInboundPair == nil && !cOpts.ObservedChanging && cOpts.IsObservedChanging == nil &&
		isMySQLPlainNonDateInt(rv) && isMySQLPlainNonDateInt(lv) {
		return false
	}
	cOpts.FieldName = colName
	var tr mysqlUnclearTracker
	v, _ := evaluateMySQLCompoundOrIdentPairWithMode(ctx, colName, rv, lv, cOpts, false, false, &tr, nil)
	if v == dynamicval.VerdictAppMinted {
		return mysqlOutsideChangedAllowed(mockDb, m, v, tr.outsideGuardKind(), false, isWrite)
	}
	if isWrite && looksLikeMySQLUUID36(rv) && looksLikeMySQLUUID36(lv) {
		return mysqlOutsideChangedAllowed(mockDb, m, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, true)
	}
	if isWrite && !cOpts.Now.IsZero() && mysqlValueLooksLikeClockDateOrTime(rv) && mysqlValueLooksLikeClockDateOrTime(lv) &&
		(mysqlNearClockExactDistance(rv, lv, cOpts) ||
			!mysqlValueHasClockDistanceMismatch(mockDb, rv, lv, cOpts, true, true, false) ||
			mysqlAdmitLockTableClockTick(m, "", colName, rv, lv, cOpts) ||
			(slotRole == mysqlSlotRolePayload && !cOpts.RecordedAt.IsZero() && !dynamicval.OutsideToInsideClockMismatchWithOptions(rv, cOpts.RecordedAt, lv, cOpts.Now, cOpts))) {
		return mysqlOutsideChangedAllowed(mockDb, m, dynamicval.VerdictAppMinted, dynamicval.KindTimestamp, false, true)
	}
	if isWrite && v == dynamicval.VerdictUnclear {
		isLockCall := integrations.ClassifyLockShape(mysqlMockSQLText(m), "")
		if isMySQLAtAppStart(mockDb) && !isLockCall {
			return mysqlOutsideChangedAllowed(mockDb, m, v, tr.outsideGuardKind(), false, true, integrations.LockNameRefusalPolicy(isLockCall, colName))
		}
		qField := mysqlQualifyTableCol(mysqlSQLPrimaryTableName(mysqlMockSQLText(m)), colName)
		admitOpts := cOpts
		admitOpts.FieldName = qField
		if dynamicval.AdmitBareReceiptWriteDiffWithOptions(qField, rv, lv, admitOpts) {
			return mysqlOutsideChangedAllowed(mockDb, m, dynamicval.VerdictAppMinted, dynamicval.KindID, false, true, integrations.LockNameRefusalPolicy(isLockCall, colName))
		}
	}
	return false
}

const maxMySQLSingleSlotCacheEntries = 4096

type mysqlSingleSlotCacheSlot struct{}

type mysqlSingleSlotKey struct {
	reqType  string
	template string
	db       string
	slot     int
	paramLen int
}

type mysqlSingleSlotFlightKey struct {
	setKey uint64
	key    mysqlSingleSlotKey
}

type mysqlSingleSlotFlight struct {
	done chan struct{}
}

type mysqlSingleSlotCache struct {
	mu       sync.Mutex
	setKey   uint64
	entries  map[mysqlSingleSlotKey]bool
	inFlight map[mysqlSingleSlotFlightKey]*mysqlSingleSlotFlight
}

func (c *mysqlSingleSlotCache) invalidateIfStale(rootDb integrations.MockMemDb) bool {
	curKey := mysqlNoticeSetKey(rootDb)
	c.mu.Lock()
	if len(c.entries) == 0 && c.setKey == 0 {
		c.mu.Unlock()
		return true
	}
	if curKey == 0 || !integrations.KeptGeneration(curKey) || curKey != c.setKey {
		c.setKey = 0
		c.entries = nil
		c.mu.Unlock()
		return true
	}
	c.mu.Unlock()
	return false
}

func (c *mysqlSingleSlotCache) armWhenRestaged(rootDb integrations.MockMemDb) {
	var inArm atomic.Bool
	inArm.Store(true)
	integrations.WhenRestaged(rootDb, mysqlSingleSlotCacheSlot{}, func() {
		if !c.invalidateIfStale(rootDb) && !inArm.Load() {
			c.armWhenRestaged(rootDb)
		}
	})
	inArm.Store(false)
	c.invalidateIfStale(rootDb)
}

func getMySQLSingleSlotCache(mockDb integrations.MockMemDb) *mysqlSingleSlotCache {
	if mockDb == nil {
		return nil
	}
	target := unwrapMySQLRootMockDb(mockDb)
	if target == nil {
		target = mockDb
	}
	v, ok := integrations.Keep(target, mysqlSingleSlotCacheSlot{}, func() any {
		return &mysqlSingleSlotCache{}
	})
	if !ok {
		return nil
	}
	c, _ := v.(*mysqlSingleSlotCache)
	return c
}

func mysqlMockMatchesRecordedDB(mockDb integrations.MockMemDb, m *models.Mock, wantDB string) (recDB string, matchedWant bool) {
	recDB, _ = mysqlRecordedDBAndUserWithConn(mockDb, m, false)
	if wantDB == "" {
		return recDB, false
	}
	if recDB != "" {
		return recDB, strings.EqualFold(recDB, wantDB)
	}
	for i := range m.Spec.MySQLRequests {
		switch msg := m.Spec.MySQLRequests[i].Message.(type) {
		case *mysql.HandshakeResponse41Packet:
			if msg != nil {
				if db := strings.ToLower(printable(strings.TrimSpace(msg.Database))); db != "" && strings.EqualFold(db, wantDB) {
					return db, true
				}
			}
		case *mysql.InitDBPacket:
			if msg != nil {
				if db := strings.ToLower(strings.TrimSpace(msg.Schema)); db != "" && strings.EqualFold(db, wantDB) {
					return db, true
				}
			}
		}
	}
	return recDB, false
}

// mysqlSetHasSingleRecordedValueAtSlot reports whether the whole recorded set
// holds exactly ONE distinct recorded value at slotIdx for this statement
// template. When true (and the live value is not known from another recording),
// that slot does not choose between rows (e.g. WHERE env='prod' at startup).
// When the live database is renamed (absent from the recording), scoping uses
// the candidate's recorded database instead. Results are cached per set
// generation so repeated lookups avoid rescanning on-disk recordings.
func mysqlSetHasSingleRecordedValueAtSlot(
	mockDb integrations.MockMemDb,
	req mysql.Request,
	liveSQL string,
	liveStatementParams int,
	decodeCtx *wire.DecodeContext,
	slotIdx int,
) bool {
	return mysqlSetHasSingleRecordedValueAtSlotForCand(mockDb, req, liveSQL, liveStatementParams, decodeCtx, nil, slotIdx)
}

func mysqlSetHasSingleRecordedValueAtSlotForCand(
	mockDb integrations.MockMemDb,
	req mysql.Request,
	liveSQL string,
	liveStatementParams int,
	decodeCtx *wire.DecodeContext,
	cand *models.Mock,
	slotIdx int,
) bool {
	if mockDb == nil || req.Header == nil || liveSQL == "" || slotIdx < 0 {
		return false
	}
	var liveTpl string
	var actExec *mysql.StmtExecutePacket
	var liveID string
	paramLen := 0
	var tplKey string
	switch req.Header.Type {
	case comQuery:
		sh := extractQueryShape(liveSQL)
		if sh == nil || !sh.ok || slotIdx >= len(sh.literals) {
			return false
		}
		liveTpl = sh.template
		tplKey = liveTpl
	case comStmtExecute:
		actExec, _ = req.Message.(*mysql.StmtExecutePacket)
		if actExec == nil {
			return false
		}
		liveID = sqlStatementIdentity(liveSQL)
		if liveID == "" {
			return false
		}
		paramLen = len(executeOwnParameters(actExec, liveStatementParams))
		tplKey = strings.ToLower(liveID)
	default:
		return false
	}

	liveDB, _ := mysqlLiveDBAndUser(decodeCtx)
	candRecDB := ""
	if liveDB != "" && cand != nil {
		candRecDB, _ = mysqlRecordedDBAndUserWithConn(mockDb, cand, false)
	}
	scopeKey := liveDB
	if liveDB != "" && candRecDB != "" && !strings.EqualFold(liveDB, candRecDB) {
		scopeKey = liveDB + "\x00" + candRecDB
	}

	target := unwrapMySQLRootMockDb(mockDb)
	if target == nil {
		target = mockDb
	}
	cacheKey := mysqlSingleSlotKey{
		reqType:  req.Header.Type,
		template: tplKey,
		db:       scopeKey,
		slot:     slotIdx,
		paramLen: paramLen,
	}
	cache := getMySQLSingleSlotCache(target)
	var setKey uint64
	var cacheable bool
	if cache != nil {
		for {
			setKey = mysqlNoticeSetKey(target)
			cacheable = setKey != 0 && integrations.KeptGeneration(setKey)
			if !cacheable {
				break
			}
			fk := mysqlSingleSlotFlightKey{setKey: setKey, key: cacheKey}
			cache.mu.Lock()
			if cache.setKey != setKey {
				cache.setKey = setKey
				cache.entries = nil
			}
			if val, hit := cache.entries[cacheKey]; hit {
				cache.mu.Unlock()
				return val
			}
			if fl, waiting := cache.inFlight[fk]; waiting {
				cache.mu.Unlock()
				<-fl.done
				continue
			}
			if cache.inFlight == nil {
				cache.inFlight = make(map[mysqlSingleSlotFlightKey]*mysqlSingleSlotFlight, 4)
			}
			fl := &mysqlSingleSlotFlight{done: make(chan struct{})}
			cache.inFlight[fk] = fl
			cache.mu.Unlock()
			defer func(k mysqlSingleSlotFlightKey, f *mysqlSingleSlotFlight) {
				cache.mu.Lock()
				if cur, ok := cache.inFlight[k]; ok && cur == f {
					delete(cache.inFlight, k)
				}
				close(f.done)
				cache.mu.Unlock()
			}(fk, fl)
			break
		}
	}

	// If the set auth index is already built for this generation, resolve
	// whether liveDB appears in the recording without an extra scan.
	scopeResolved := liveDB == "" || strings.EqualFold(liveDB, candRecDB)
	resolvedDB := liveDB
	if !scopeResolved {
		if authIdx := getMySQLSetAuthIndex(target); authIdx != nil {
			authIdx.mu.Lock()
			if authIdx.built && ((setKey == 0 && authIdx.setKey == 0) || (cacheable && authIdx.setKey == setKey)) {
				scopeResolved = true
				if _, hasLive := authIdx.recordedDBs[liveDB]; hasLive {
					resolvedDB = liveDB
				} else {
					resolvedDB = candRecDB
				}
			}
			authIdx.mu.Unlock()
		}
	}

	type slotAccum struct {
		firstVal  string
		seenFirst bool
		multiple  bool
	}
	recordVal := func(acc *slotAccum, v string) {
		if !acc.seenFirst {
			acc.firstVal = v
			acc.seenFirst = true
		} else if v != acc.firstVal {
			acc.multiple = true
		}
	}
	var resolvedAcc slotAccum
	var liveAcc slotAccum
	var candAcc slotAccum
	liveDBSeen := false
	seenNames := make(map[string]struct{}, 32)

	extractSlotVal := func(m *models.Mock) (val string, matched bool, nonScalar bool) {
		switch req.Header.Type {
		case comQuery:
			recSQL := queryMockSQL(m)
			if recSQL == "" {
				return "", false, false
			}
			rsh := extractQueryShape(recSQL)
			if rsh == nil || !rsh.ok || rsh.template != liveTpl || slotIdx >= len(rsh.literals) {
				return "", false, false
			}
			return unquoteSQLLiteral(rsh.literals[slotIdx]), true, false
		case comStmtExecute:
			for j := range m.Spec.MySQLRequests {
				ep, ok := m.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket)
				if !ok || ep == nil {
					continue
				}
				recSQL := sqlStatementIdentity(m.Spec.MySQLRequests[j].StoredQuery())
				if recSQL == "" || !strings.EqualFold(recSQL, liveID) {
					break
				}
				nRec := recordedAttributesFrom(ep, actExec, true, paramLen)
				if slotIdx >= nRec || slotIdx >= len(ep.Parameters) {
					break
				}
				v, ok := rawMySQLParamScalarText(ep.Parameters[slotIdx].Value)
				if !ok {
					return "", true, true
				}
				return v, true, false
			}
		}
		return "", false, false
	}

	visitMock := func(m *models.Mock) bool {
		if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) == 0 {
			return true
		}
		if m.Name != "" {
			if _, dup := seenNames[m.Name]; dup {
				return true
			}
			seenNames[m.Name] = struct{}{}
		}
		if scopeResolved {
			if resolvedDB != "" {
				if recDB, _ := mysqlRecordedDBAndUserWithConn(mockDb, m, false); recDB != "" && !strings.EqualFold(recDB, resolvedDB) {
					return true
				}
			}
			v, matched, nonScalar := extractSlotVal(m)
			if !matched {
				return true
			}
			if nonScalar {
				resolvedAcc.multiple = true
				return false
			}
			recordVal(&resolvedAcc, v)
			return !resolvedAcc.multiple
		}
		recDB, isLive := mysqlMockMatchesRecordedDB(mockDb, m, liveDB)
		if isLive {
			liveDBSeen = true
		}
		matchLive := recDB == "" || strings.EqualFold(recDB, liveDB)
		matchCand := candRecDB == "" || recDB == "" || strings.EqualFold(recDB, candRecDB)
		if !matchLive && !matchCand {
			return true
		}
		v, matched, nonScalar := extractSlotVal(m)
		if !matched {
			return true
		}
		if matchLive {
			if nonScalar {
				liveAcc.multiple = true
			} else {
				recordVal(&liveAcc, v)
			}
		}
		if matchCand {
			if nonScalar {
				candAcc.multiple = true
			} else {
				recordVal(&candAcc, v)
			}
		}
		if liveDBSeen && liveAcc.multiple {
			return false
		}
		return true
	}

	finishResult := func() bool {
		var res bool
		if scopeResolved {
			res = resolvedAcc.seenFirst && !resolvedAcc.multiple
		} else if liveDBSeen {
			res = liveAcc.seenFirst && !liveAcc.multiple
		} else {
			res = candAcc.seenFirst && !candAcc.multiple
		}
		if cache != nil && cacheable && mysqlNoticeSetKey(target) == setKey {
			shouldArm := false
			cache.mu.Lock()
			if cache.setKey == setKey {
				needArm := len(cache.entries) == 0
				if cache.entries == nil {
					cache.entries = make(map[mysqlSingleSlotKey]bool, 16)
				}
				if _, exists := cache.entries[cacheKey]; exists || len(cache.entries) < maxMySQLSingleSlotCacheEntries {
					cache.entries[cacheKey] = res
				}
				shouldArm = needArm
			}
			cache.mu.Unlock()
			if shouldArm {
				cache.armWhenRestaged(target)
			}
		}
		return res
	}

	if req.Header != nil && req.Header.Type == comStmtExecute {
		slotKeys, _ := mysqlColdCacheRequestKeys(req, decodeCtx)
		if cand != nil {
			for _, ck := range mysqlColdCacheRequestKeysOfMock(cand) {
				if ck == mysqlConnHSKey || ck == mysqlConnInitDBKey || ck == mysqlConnChUserKey || ck == mysqlConnPrepKey {
					continue
				}
				dup := false
				for _, ek := range slotKeys {
					if ek == ck {
						dup = true
						break
					}
				}
				if !dup {
					slotKeys = append(slotKeys, ck)
				}
			}
		}
		if len(slotKeys) > 0 {
			if usedIdx, err := integrations.RangeRecordedSetByKeys(target, models.MySQL, slotKeys, func(_ string, load func() (*models.Mock, error)) bool {
				m, err := load()
				if err != nil {
					return true
				}
				return visitMock(m)
			}); usedIdx && err == nil {
				return finishResult()
			}
		}
	}
	if whole, err := integrations.RangeRecordedSet(target, models.MySQL, func(_ string, load func() (*models.Mock, error)) bool {
		m, err := load()
		if err != nil {
			return true
		}
		return visitMock(m)
	}); whole && err == nil {
		return finishResult()
	}
	if whole, err := integrations.RangeAllRecordedSet(target, func(_ string, load func() (*models.Mock, error)) bool {
		m, err := load()
		if err != nil {
			return true
		}
		return visitMock(m)
	}); whole && err == nil {
		return finishResult()
	}
	if list, err := mockDb.GetStartupMocks(); err == nil {
		for _, m := range list {
			if !visitMock(m) {
				return finishResult()
			}
		}
	}
	if list, err := mockDb.GetSessionScopedMocks(); err == nil {
		for _, m := range list {
			if !visitMock(m) {
				return finishResult()
			}
		}
	}
	if list, err := mockDb.GetPerTestMocksInWindow(); err == nil {
		for _, m := range list {
			if !visitMock(m) {
				return finishResult()
			}
		}
	}
	return finishResult()
}

type mysqlOutsideSingleSlotMemoKey struct {
	candRecDB string
	slotIdx   int
}

// mysqlOutsideSecondLookEval hoists per-call dynamicval options, live SQL
// parsing, slot-role classification, live known-value checks, and per-slot
// single-recorded-value memoization ONCE per call instead of repeating them
// for every candidate in the outside-of-test candidate loop.
type mysqlOutsideSecondLookEval struct {
	mockDb              integrations.MockMemDb
	req                 mysql.Request
	liveSQL             string
	liveSQLNorm         string
	liveStatementParams int
	decodeCtx           *wire.DecodeContext
	isWrite             bool
	userBodyNoise       map[string][]string

	heavyInit   bool
	baseOpts    dynamicval.Options
	hasKnown    bool
	liveDB      string
	liveDBInSet bool

	roles     []mysqlOutsideSlotRole
	hasRowKey bool
	rolesOK   bool
	fnames    sqlFieldNames

	// COM_QUERY precomputed fields
	liveShape    *queryShape
	liveLits     []string
	liveLitKnown []bool

	// COM_STMT_EXECUTE precomputed fields
	actExec         *mysql.StmtExecutePacket
	liveParams      []mysql.Parameter
	liveParamText   []string
	liveParamTextOK []bool
	liveParamKnown  []bool

	singleSlotMemo map[mysqlOutsideSingleSlotMemoKey]bool
	allowedCache   map[*models.Mock]bool
}

func newMySQLOutsideSecondLookEval(
	mockDb integrations.MockMemDb,
	req mysql.Request,
	liveSQL string,
	liveStatementParams int,
	decodeCtx *wire.DecodeContext,
	isWrite bool,
) *mysqlOutsideSecondLookEval {
	ev := &mysqlOutsideSecondLookEval{
		mockDb:              mockDb,
		req:                 req,
		liveSQL:             liveSQL,
		liveStatementParams: liveStatementParams,
		decodeCtx:           decodeCtx,
		isWrite:             isWrite,
	}
	if mockDb == nil || req.Header == nil {
		return ev
	}
	ev.liveDB, _ = mysqlLiveDBAndUser(decodeCtx)
	if liveSQL != "" {
		ev.fnames = extractSQLValueFieldNames(liveSQL)
	}
	switch req.Header.Type {
	case comQuery:
		ev.liveSQLNorm = fastSQLStatementIdentity(liveSQL)
		ev.roles, ev.hasRowKey, ev.rolesOK = classifyMySQLOutsideSlotRoles(liveSQL, false)
		ev.liveShape = extractQueryShape(liveSQL)
		if ev.liveShape != nil && ev.liveShape.ok && len(ev.liveShape.literals) > 0 {
			ev.liveLits = make([]string, len(ev.liveShape.literals))
			for k, raw := range ev.liveShape.literals {
				ev.liveLits[k] = unquoteSQLLiteral(raw)
			}
		}
	case comStmtExecute:
		ev.liveSQLNorm = fastSQLStatementIdentity(liveSQL)
		ev.roles, ev.hasRowKey, ev.rolesOK = classifyMySQLOutsideSlotRoles(liveSQL, true)
		ev.actExec, _ = req.Message.(*mysql.StmtExecutePacket)
		if ev.actExec != nil {
			ev.liveParams = executeOwnParameters(ev.actExec, liveStatementParams)
			if len(ev.liveParams) > 0 {
				ev.liveParamText = make([]string, len(ev.liveParams))
				ev.liveParamTextOK = make([]bool, len(ev.liveParams))
				for k := range ev.liveParams {
					if ls, ok := rawMySQLParamScalarText(ev.liveParams[k].Value); ok {
						ev.liveParamText[k] = ls
						ev.liveParamTextOK[k] = true
					}
				}
			}
		}
	}
	return ev
}

func (ev *mysqlOutsideSecondLookEval) ensureHeavyInit() {
	if ev == nil || ev.heavyInit || ev.mockDb == nil || ev.req.Header == nil {
		return
	}
	ev.heavyInit = true
	ev.baseOpts = newMySQLDynamicValBaseOpts(nil, ev.mockDb)
	ev.hasKnown = ev.baseOpts.IsKnownValue != nil || ev.baseOpts.IsKnownDate != nil || ev.baseOpts.HasInboundDay != nil
	if ev.liveDB != "" {
		ev.liveDBInSet = mysqlSetHasRecordedDB(ev.mockDb, ev.liveDB)
	}
	liveValKnown := func(v string) bool {
		if !ev.hasKnown || v == "" {
			return false
		}
		if ev.baseOpts.IsKnownValue != nil && ev.baseOpts.IsKnownValue(v) {
			return true
		}
		return mysqlLiveValueKnownFromInbound(ev.mockDb, ev.baseOpts, v)
	}
	switch ev.req.Header.Type {
	case comQuery:
		if len(ev.liveLits) > 0 {
			ev.liveLitKnown = make([]bool, len(ev.liveLits))
			for k, u := range ev.liveLits {
				ev.liveLitKnown[k] = liveValKnown(u)
			}
		}
	case comStmtExecute:
		if len(ev.liveParams) > 0 {
			ev.liveParamKnown = make([]bool, len(ev.liveParams))
			for k := range ev.liveParams {
				if ev.liveParamTextOK[k] {
					ev.liveParamKnown[k] = liveValKnown(ev.liveParamText[k])
				}
			}
		}
	}
}

func (ev *mysqlOutsideSecondLookEval) matchesCandidateShape(m *models.Mock) bool {
	if ev == nil || m == nil || ev.req.Header == nil || len(m.Spec.MySQLRequests) == 0 {
		return false
	}
	switch ev.req.Header.Type {
	case comQuery:
		recSQL := queryMockSQL(m)
		if recSQL == "" || ev.liveSQL == "" {
			return false
		}
		if fastSQLStatementIdentity(recSQL) == ev.liveSQLNorm {
			return true
		}
		if ev.liveShape == nil || !ev.liveShape.ok {
			return false
		}
		recShape := extractQueryShape(recSQL)
		if recShape == nil || !recShape.ok || len(ev.liveShape.literals) != len(recShape.literals) {
			return false
		}
		if recShape.template == ev.liveShape.template {
			return true
		}
		pairs, ok := extractSQLDifferingTablePairs(recShape.template, ev.liveShape.template)
		return ok && len(pairs) > 0
	case comStmtExecute:
		if ev.actExec == nil {
			return false
		}
		var expExec *mysql.StmtExecutePacket
		recSQL := ""
		for j := range m.Spec.MySQLRequests {
			if ep, ok := m.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); ok && ep != nil {
				expExec = ep
				recSQL = fastSQLStatementIdentity(m.Spec.MySQLRequests[j].StoredQuery())
				break
			}
		}
		if expExec == nil {
			return false
		}
		recParams := expExec.Parameters[:recordedAttributesFrom(expExec, ev.actExec, true, len(ev.liveParams))]
		if len(recParams) != len(ev.liveParams) {
			return false
		}
		if recSQL == "" || ev.liveSQLNorm == "" || recSQL == ev.liveSQLNorm {
			return true
		}
		pairs, ok := extractSQLDifferingTablePairs(recSQL, ev.liveSQLNorm)
		return ok && len(pairs) > 0
	default:
		return true
	}
}

func (ev *mysqlOutsideSecondLookEval) hasSingleRecordedValueInSet(m *models.Mock, slotIdx int) bool {
	if m == nil {
		return false
	}
	candRecDB := ""
	if ev.liveDB != "" {
		candRecDB, _ = mysqlRecordedDBAndUserWithConn(ev.mockDb, m, false)
	}
	mk := mysqlOutsideSingleSlotMemoKey{candRecDB: candRecDB, slotIdx: slotIdx}
	if ev.singleSlotMemo != nil {
		if res, hit := ev.singleSlotMemo[mk]; hit {
			return res
		}
	}
	res := mysqlSetHasSingleRecordedValueAtSlotForCand(ev.mockDb, ev.req, ev.liveSQL, ev.liveStatementParams, ev.decodeCtx, m, slotIdx)
	if ev.singleSlotMemo == nil {
		ev.singleSlotMemo = make(map[mysqlOutsideSingleSlotMemoKey]bool, 4)
	}
	ev.singleSlotMemo[mk] = res
	return res
}

func (ev *mysqlOutsideSecondLookEval) singleRecordedSlot(m *models.Mock, slotIdx int) bool {
	if !isMySQLAtAppStart(ev.mockDb) {
		return false
	}
	if !integrations.AllowSingleRecordedOutsideValue(ev.mockDb, m) {
		return false
	}
	if m == nil ||
		isMySQLOutsideUsedByEitherLedger(ev.mockDb, m.Name) ||
		isMySQLMockServedInReplay(ev.mockDb, m.Name) {
		return false
	}
	return ev.hasSingleRecordedValueInSet(m, slotIdx)
}

func (ev *mysqlOutsideSecondLookEval) allowedCached(m *models.Mock) (bool, bool) {
	if ev == nil || m == nil || ev.allowedCache == nil {
		return false, false
	}
	res, hit := ev.allowedCache[m]
	return res, hit
}

func (ev *mysqlOutsideSecondLookEval) allowed(ctx context.Context, m *models.Mock) bool {
	if ev == nil || m == nil || ev.req.Header == nil || len(m.Spec.MySQLRequests) == 0 {
		return false
	}
	if ev.allowedCache != nil {
		if res, hit := ev.allowedCache[m]; hit {
			return res
		}
	}
	res := ev.allowedUncached(ctx, m)
	if ev.allowedCache == nil {
		ev.allowedCache = make(map[*models.Mock]bool, 32)
	}
	if len(ev.allowedCache) < 512 {
		ev.allowedCache[m] = res
	}
	return res
}

// quickRejectPlainIntMismatch reports whether candidate m differs from the
// live COM_QUERY solely in plain non-date integer literals at slots where
// plain integer changes are unconditionally refused outside a test, allowing
// both liveValueKnown and allowedUncached to reject without triggering a
// set-wide buildOriginIndex scan on the first never-recorded start-up call.
func (ev *mysqlOutsideSecondLookEval) quickRejectPlainIntMismatch(m *models.Mock) bool {
	if ev == nil || m == nil || ev.req.Header == nil {
		return false
	}
	reqType := ev.req.Header.Type
	if reqType != comQuery && reqType != comStmtExecute {
		return false
	}
	if mysqlMockHasRequestMaskOrNoise(m) {
		return false
	}
	if !ev.isWrite && isMySQLAtAppStart(ev.mockDb) &&
		!isMySQLOutsideUsedByEitherLedger(ev.mockDb, m.Name) &&
		!isMySQLMockServedInReplay(ev.mockDb, m.Name) {
		return false
	}
	if ev.mockDb != nil {
		if _, hasOCP := ev.mockDb.(integrations.DynamicValObservedChangingProvider); hasOCP {
			return false
		}
	}
	if reqType == comStmtExecute {
		if ev.liveSQLNorm == "" || len(ev.liveParams) == 0 {
			return false
		}
		var expExec *mysql.StmtExecutePacket
		recSQL := ""
		for j := range m.Spec.MySQLRequests {
			if ep, ok := m.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); ok && ep != nil {
				expExec = ep
				recSQL = m.Spec.MySQLRequests[j].StoredQuery()
				break
			}
		}
		if expExec == nil || recSQL == "" || !strings.EqualFold(fastSQLStatementIdentity(recSQL), ev.liveSQLNorm) {
			return false
		}
		if len(expExec.Parameters) != len(ev.liveParams) {
			return false
		}
		roles, hasRowKey, rolesOK := classifyMySQLOutsideSlotRoles(ev.liveSQLNorm, true)
		sawDiff := false
		for k := range ev.liveParams {
			lv, lOK := rawMySQLParamScalarText(ev.liveParams[k].Value)
			rv, rOK := rawMySQLParamScalarText(expExec.Parameters[k].Value)
			if !lOK || !rOK {
				return false
			}
			if lv == rv {
				continue
			}
			sawDiff = true
			role := mysqlSlotRoleUnknown
			if rolesOK && k < len(roles) {
				role = roles[k]
			}
			if ev.isWrite && role == mysqlSlotRolePayload {
				return false
			}
			if !ev.isWrite && role == mysqlSlotRoleFilter && hasRowKey {
				return false
			}
			if !isMySQLPlainNonDateInt(rv) || !isMySQLPlainNonDateInt(lv) {
				return false
			}
			if mysqlPlainIntSlotMayBeCalendarUnit(ev.liveSQLNorm, true, k, rv, lv) {
				return false
			}
		}
		return sawDiff
	}
	if ev.liveShape == nil || !ev.liveShape.ok || len(ev.liveShape.literals) == 0 {
		return false
	}
	recSQL := queryMockSQL(m)
	if recSQL == "" {
		return false
	}
	recShape := extractQueryShape(recSQL)
	if recShape == nil || !recShape.ok || len(recShape.literals) != len(ev.liveShape.literals) || recShape.template != ev.liveShape.template {
		return false
	}
	roles, hasRowKey, rolesOK := classifyMySQLOutsideSlotRoles(ev.liveSQL, false)
	sawDiff := false
	for k := range ev.liveShape.literals {
		lv := unquoteSQLLiteral(ev.liveShape.literals[k])
		rv := unquoteSQLLiteral(recShape.literals[k])
		if lv == rv {
			continue
		}
		sawDiff = true
		role := mysqlSlotRoleUnknown
		if rolesOK && k < len(roles) {
			role = roles[k]
		}
		if ev.isWrite && role == mysqlSlotRolePayload {
			return false
		}
		if !ev.isWrite && role == mysqlSlotRoleFilter && hasRowKey {
			return false
		}
		if !isMySQLPlainNonDateInt(rv) || !isMySQLPlainNonDateInt(lv) {
			return false
		}
		if mysqlPlainIntSlotMayBeCalendarUnit(ev.liveSQL, false, k, rv, lv) {
			return false
		}
	}
	return sawDiff
}

// mysqlPlainIntSlotMayBeCalendarUnit is the single shared calendar/clock-unit
// guard consulted by every plain-integer shortcut so weekday, hour, month,
// day, week, quarter, minute, year, and YYYYMM/YYYYWW slots always yield to
// clock-distance matching.
func mysqlPlainIntSlotMayBeCalendarUnit(sqlText string, isParam bool, slotIdx int, rv, lv string) bool {
	if (len(rv) > 3 || len(lv) > 3) && (len(rv) != 4 || len(lv) != 4) && (len(rv) != 6 || len(lv) != 6) {
		return false
	}
	fnames := extractSQLValueFieldNames(sqlText)
	col := ""
	if isParam {
		if slotIdx >= 0 && slotIdx < len(fnames.paramCols) {
			col = fnames.paramCols[slotIdx]
		}
	} else {
		if slotIdx >= 0 && slotIdx < len(fnames.litCols) {
			col = fnames.litCols[slotIdx]
		}
	}
	return mysqlPlainIntPairMayBeCalendarUnit(rv, lv, col)
}

// mysqlPlainIntPairMayBeCalendarUnit reports whether two plain integer literal
// values (rec, live) could represent a calendar/clock unit (bare weekday, hour,
// month, day, day-of-year, week, quarter, minute, 4-digit year, compact
// YYYYMM/YYYYWW, or 6-digit HHmmss) so fast plain-integer rejection yields to
// clock-distance matching.
func mysqlPlainIntPairMayBeCalendarUnit(rv, lv, col string) bool {
	hasCalendarCol := func(c string) bool {
		if c == "" {
			return false
		}
		// Match only whole word tokens (split on '_', '.', '-', space, and
		// camelCase boundaries) so business IDs such as admin_id ("min"),
		// section_id ("sec"), monitor_id ("mon"), and thread_id ("hr") are
		// never misclassified as calendar units.
		isCalToken := func(tok string) bool {
			switch tok {
			case "weekday", "dow", "dayofweek", "week", "wk",
				"month", "mon", "hour", "hr", "minute", "min",
				"sec", "second", "day", "doy", "quarter", "qtr",
				"year", "yr", "time", "date", "period", "clock", "hms":
				return true
			}
			return false
		}
		n := len(c)
		i := 0
		for i < n {
			for i < n && (c[i] < 'a' || c[i] > 'z') && (c[i] < 'A' || c[i] > 'Z') {
				i++
			}
			if i >= n {
				break
			}
			j := i + 1
			for j < n && (c[j] >= 'a' && c[j] <= 'z') {
				j++
			}
			if j == i+1 && c[i] >= 'A' && c[i] <= 'Z' {
				for j < n && (c[j] >= 'A' && c[j] <= 'Z') {
					if j+1 < n && c[j+1] >= 'a' && c[j+1] <= 'z' {
						break
					}
					j++
				}
			}
			if isCalToken(strings.ToLower(c[i:j])) {
				return true
			}
			i = j
		}
		return false
	}
	if len(rv) <= 2 && len(lv) <= 2 {
		return hasCalendarCol(col)
	}
	if len(rv) <= 3 && len(lv) <= 3 {
		return col != "" && hasCalendarCol(col)
	}
	isPlausibleYearPrefix := func(s string) bool {
		if len(s) < 4 {
			return false
		}
		return (s[0] == '1' && s[1] == '9') || (s[0] == '2' && (s[1] == '0' || s[1] == '1'))
	}
	if len(rv) == 4 && len(lv) == 4 && isPlausibleYearPrefix(rv) && isPlausibleYearPrefix(lv) {
		return true
	}
	if len(rv) == 6 && len(lv) == 6 {
		if isPlausibleYearPrefix(rv) && isPlausibleYearPrefix(lv) {
			return true
		}
		if col != "" && hasCalendarCol(col) {
			return true
		}
	}
	return false
}

func (ev *mysqlOutsideSecondLookEval) allowedUncached(ctx context.Context, m *models.Mock) bool {
	if !ev.matchesCandidateShape(m) {
		return false
	}
	if ev.quickRejectPlainIntMismatch(m) {
		return false
	}
	ev.ensureHeavyInit()
	if ev.liveDB != "" && ev.liveDBInSet && !mysqlSQLAllTablesSchemaQualified(ev.liveSQL) {
		if recDB, _ := mysqlRecordedDBAndUserWithConn(ev.mockDb, m, false); recDB != "" && !strings.EqualFold(recDB, ev.liveDB) {
			return false
		}
	}
	cOpts := ev.baseOpts
	cOpts.RecordedAt = m.Spec.ReqTimestampMock
	cOpts.ClockZonePin = ev.baseOpts.ClockZonePin.Clone()
	switch ev.req.Header.Type {
	case comQuery:
		recSQL := queryMockSQL(m)
		if recSQL == "" || ev.liveSQL == "" {
			return false
		}
		recID := fastSQLStatementIdentity(recSQL)
		if recID == ev.liveSQLNorm {
			return true
		}
		if ev.liveShape == nil || !ev.liveShape.ok {
			return false
		}
		recShape := extractQueryShape(recSQL)
		if recShape == nil || !recShape.ok || len(ev.liveShape.literals) != len(recShape.literals) {
			return false
		}
		if recShape.template != ev.liveShape.template {
			pairs, ok := extractSQLDifferingTablePairs(recShape.template, ev.liveShape.template)
			if !ok || len(pairs) == 0 {
				return false
			}
			for _, tp := range pairs {
				var tr mysqlUnclearTracker
				v, _ := evaluateMySQLCompoundOrIdentPairWithMode(ctx, "body.query.template", tp[0], tp[1], cOpts, true, false, &tr, nil)
				if v != dynamicval.VerdictAppMinted || !mysqlOutsideChangedAllowed(ev.mockDb, m, v, tr.outsideGuardKind(), false, ev.isWrite) {
					return false
				}
			}
		}
		equalLitSlots := 0
		for j := range ev.liveShape.literals {
			if ev.liveShape.literals[j] == recShape.literals[j] {
				equalLitSlots++
			}
		}
		for k := range ev.liveShape.literals {
			if ev.liveShape.literals[k] == recShape.literals[k] {
				continue
			}
			rv := unquoteSQLLiteral(recShape.literals[k])
			lv := ev.liveLits[k]
			role := mysqlSlotRoleUnknown
			if ev.rolesOK && k < len(ev.roles) {
				role = ev.roles[k]
			}
			colName := ""
			if k < len(ev.fnames.litCols) {
				colName = ev.fnames.litCols[k]
			}
			allowSingle := !ev.isWrite || !isMySQLPlainNumber(rv) || !isMySQLPlainNumber(lv) ||
				(isMySQLAtAppStart(ev.mockDb) && equalLitSlots > 0 && len(rv) >= 9 && len(lv) >= 9)
			if mysqlMockSlotMarkedNoiseWithVal(m, true, k, rv, lv) &&
				mysqlLearnedMarkBlocksOutsideSlot(ev.mockDb, m, true, k, rv, lv, ev.userBodyNoise) {
				return false
			}
			if !ev.isWrite && (role != mysqlSlotRoleFilter || !ev.hasRowKey) &&
				!mysqlOutsideSlotMarkedAllowed(ev.mockDb, m, true, k, rv, lv, ev.userBodyNoise) &&
				looksLikeMySQLUUID36(rv) && looksLikeMySQLUUID36(lv) &&
				!ev.hasSingleRecordedValueInSet(m, k) {
				return false
			}
			if !mysqlOutsideSlotMarkedAllowed(ev.mockDb, m, true, k, rv, lv, ev.userBodyNoise) &&
				!mysqlOutsideSlotIsListOrderOnly(ctx, rv, lv) &&
				!mysqlOutsideSlotDiffAllowed(ctx, ev.mockDb, m, colName, role, ev.hasRowKey, ev.isWrite, rv, lv, cOpts) &&
				(!allowSingle || !ev.singleRecordedSlot(m, k)) {
				return false
			}
		}
		return true
	case comStmtExecute:
		if ev.actExec == nil {
			return false
		}
		var expExec *mysql.StmtExecutePacket
		recSQL := ""
		for j := range m.Spec.MySQLRequests {
			if ep, ok := m.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); ok && ep != nil {
				expExec = ep
				if q := m.Spec.MySQLRequests[j].StoredQuery(); q != "" {
					recSQL = fastSQLStatementIdentity(q)
				}
				break
			}
		}
		if expExec == nil {
			return false
		}
		recParams := expExec.Parameters[:recordedAttributesFrom(expExec, ev.actExec, true, len(ev.liveParams))]
		if len(recParams) != len(ev.liveParams) {
			return false
		}
		if recSQL != "" && ev.liveSQLNorm != "" && !strings.EqualFold(recSQL, ev.liveSQLNorm) {
			if !sqlCouldDifferInDynamicTable(recSQL, ev.liveSQLNorm) {
				return false
			}
			pairs, ok := extractSQLDifferingTablePairs(recSQL, ev.liveSQLNorm)
			if !ok || len(pairs) == 0 {
				return false
			}
			for _, tp := range pairs {
				var tr mysqlUnclearTracker
				v, _ := evaluateMySQLCompoundOrIdentPairWithMode(ctx, "body.query.template", tp[0], tp[1], cOpts, true, false, &tr, nil)
				if v != dynamicval.VerdictAppMinted || !mysqlOutsideChangedAllowed(ev.mockDb, m, v, tr.outsideGuardKind(), false, ev.isWrite) {
					return false
				}
			}
		}
		checkTypes := typesSentByBoth(expExec, ev.actExec)
		equalParamSlots := 0
		for j := range ev.liveParams {
			if sameMySQLParamExact(recParams[j], ev.liveParams[j], checkTypes) {
				equalParamSlots++
			}
		}
		for k := range ev.liveParams {
			if sameMySQLParamExact(recParams[k], ev.liveParams[k], checkTypes) {
				continue
			}
			rs, rOK := rawMySQLParamScalarText(recParams[k].Value)
			ls, lOK := ev.liveParamText[k], ev.liveParamTextOK[k]
			role := mysqlSlotRoleUnknown
			if ev.rolesOK && k < len(ev.roles) {
				role = ev.roles[k]
			}
			if !rOK || !lOK {
				if ev.isWrite && role == mysqlSlotRolePayload && isMySQLAtAppStart(ev.mockDb) {
					continue
				}
				return false
			}
			colName := ""
			if k < len(ev.fnames.paramCols) {
				colName = ev.fnames.paramCols[k]
			}
			allowSingle := !ev.isWrite || !isMySQLPlainNumber(rs) || !isMySQLPlainNumber(ls) ||
				(isMySQLAtAppStart(ev.mockDb) && equalParamSlots > 0 && len(rs) >= 9 && len(ls) >= 9)
			if mysqlMockSlotMarkedNoiseWithVal(m, false, k, rs, ls) &&
				mysqlLearnedMarkBlocksOutsideSlot(ev.mockDb, m, false, k, rs, ls, ev.userBodyNoise) {
				return false
			}
			if !ev.isWrite && (role != mysqlSlotRoleFilter || !ev.hasRowKey) &&
				!mysqlOutsideSlotMarkedAllowed(ev.mockDb, m, false, k, rs, ls, ev.userBodyNoise) &&
				looksLikeMySQLUUID36(rs) && looksLikeMySQLUUID36(ls) &&
				!ev.hasSingleRecordedValueInSet(m, k) {
				return false
			}
			if !mysqlOutsideSlotMarkedAllowed(ev.mockDb, m, false, k, rs, ls, ev.userBodyNoise) &&
				!mysqlOutsideSlotIsListOrderOnly(ctx, rs, ls) &&
				!mysqlOutsideSlotDiffAllowed(ctx, ev.mockDb, m, colName, role, ev.hasRowKey, ev.isWrite, rs, ls, cOpts) &&
				(!allowSingle || !ev.singleRecordedSlot(m, k)) {
				return false
			}
		}
		return true
	default:
		return true
	}
}

func mysqlMockSlotMarkedNoise(m *models.Mock, isQuery bool, slotIdx int) bool {
	if m == nil || slotIdx < 0 || len(m.Spec.ReqBodyNoise) == 0 {
		return false
	}
	idx := strconv.Itoa(slotIdx)
	var paths []string
	if isQuery {
		paths = []string{
			"body.query.literals." + idx,
			"query.literals." + idx,
		}
	} else {
		paths = []string{
			"body.params." + idx,
			"params." + idx,
			"body.parameters." + idx + ".value",
			"parameters." + idx + ".value",
		}
	}
	for _, p := range paths {
		if _, ok := m.Spec.ReqBodyNoise[p]; ok {
			return true
		}
	}
	return false
}

func (ev *mysqlOutsideSecondLookEval) liveValueKnown(m *models.Mock) bool {
	if ev == nil || m == nil || ev.req.Header == nil || len(m.Spec.MySQLRequests) == 0 {
		return false
	}
	if !ev.matchesCandidateShape(m) {
		return false
	}
	if ev.quickRejectPlainIntMismatch(m) {
		return false
	}
	ev.ensureHeavyInit()
	if !ev.hasKnown {
		return false
	}
	switch ev.req.Header.Type {
	case comQuery:
		if ev.liveShape == nil || !ev.liveShape.ok || len(ev.liveShape.literals) == 0 {
			return false
		}
		anyKnown := false
		for _, k := range ev.liveLitKnown {
			if k {
				anyKnown = true
				break
			}
		}
		if !anyKnown {
			return false
		}
		recSQL := queryMockSQL(m)
		if recSQL == "" {
			return false
		}
		recShape := extractQueryShape(recSQL)
		if recShape == nil || !recShape.ok || len(recShape.literals) != len(ev.liveShape.literals) {
			return false
		}
		for k := range ev.liveShape.literals {
			if !ev.liveLitKnown[k] {
				continue
			}
			if ev.liveShape.literals[k] != recShape.literals[k] {
				return true
			}
		}
	case comStmtExecute:
		if ev.actExec == nil || len(ev.liveParams) == 0 {
			return false
		}
		anyKnown := false
		for _, k := range ev.liveParamKnown {
			if k {
				anyKnown = true
				break
			}
		}
		if !anyKnown {
			return false
		}
		var expExec *mysql.StmtExecutePacket
		for j := range m.Spec.MySQLRequests {
			if ep, ok := m.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); ok && ep != nil {
				expExec = ep
				break
			}
		}
		if expExec == nil {
			return false
		}
		recParams := expExec.Parameters[:recordedAttributesFrom(expExec, ev.actExec, true, len(ev.liveParams))]
		if len(recParams) != len(ev.liveParams) {
			return false
		}
		checkTypes := typesSentByBoth(expExec, ev.actExec)
		for k := range ev.liveParams {
			if !ev.liveParamKnown[k] {
				continue
			}
			if !sameMySQLParamExact(recParams[k], ev.liveParams[k], checkTypes) {
				return true
			}
		}
	}
	return false
}

// mysqlOutsideSecondLookAllowed enforces same-thing isolation for BOTH reads
// and writes in the outside-of-test released fallback: same statement and table
// (apart from dated/app-made table names), and every row-identifying value
// equal (apart from dates, app-made parts, login/DB, non-key filters when key
// matches, write payload content, or a slot holding only one distinct recorded
// value across the set).
func mysqlOutsideSecondLookAllowed(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	req mysql.Request,
	liveSQL string,
	liveStatementParams int,
	m *models.Mock,
	decodeCtx *wire.DecodeContext,
	isWrite bool,
) bool {
	return newMySQLOutsideSecondLookEval(mockDb, req, liveSQL, liveStatementParams, decodeCtx, isWrite).allowed(ctx, m)
}

// mysqlOutsideSecondLookLiveValueKnown reports whether candidate m differs
// from the live command in a scalar value whose live value is known from
// another recording (inbound/origin index), so the outside-of-test second
// look refuses another customer/user/tenant's known value.
func mysqlOutsideSecondLookLiveValueKnown(
	mockDb integrations.MockMemDb,
	req mysql.Request,
	liveSQL string,
	liveStatementParams int,
	m *models.Mock,
) bool {
	return newMySQLOutsideSecondLookEval(mockDb, req, liveSQL, liveStatementParams, nil, false).liveValueKnown(m)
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
	if liveDB != "" && recDB != "" && recDB != liveDB {
		noticeMySQLAuthRenameOnce(logger, mockDb, "database", recDB, liveDB)
	}
	if liveUser != "" && recUser != "" && recUser != liveUser {
		noticeMySQLAuthRenameOnce(logger, mockDb, "user", recUser, liveUser)
	}
}

// mysqlUserViewProofFn is an optional test hook overriding the shared
// per-question UsersSeeDifferentDataOn proof in unit tests.
var mysqlUserViewProofFn func(mockDb integrations.MockMemDb, question, liveUser, recUser string) bool

func buildMySQLUserProofQuestion(
	mockDb integrations.MockMemDb,
	req *mysql.Request,
	decodeCtx *wire.DecodeContext,
	liveSQL string,
	m *models.Mock,
) models.DBUserProofQuestion {
	// DBUserViewProof indexes recordings by their recorded database name; prefer
	// the candidate's recorded database so renamed CI databases still hit the proof.
	proofDB := ""
	if m != nil {
		proofDB, _ = mysqlRecordedDBAndUserWithConn(mockDb, m, false)
	}
	if proofDB == "" {
		proofDB, _ = mysqlLiveDBAndUser(decodeCtx)
	}
	stmt := strings.TrimSpace(liveSQL)
	var params []string
	if req != nil && req.Header != nil {
		switch req.Header.Type {
		case comQuery:
			if qp, ok := req.Message.(*mysql.QueryPacket); ok && qp != nil && qp.Query != "" {
				stmt = qp.Query
			}
		case comStmtExecute:
			if ep, ok := req.Message.(*mysql.StmtExecutePacket); ok && ep != nil {
				params = models.FormatMySQLProofParams(ep.Parameters)
				if decodeCtx != nil {
					if q := strings.TrimSpace(decodeCtx.StmtIDToQuery[ep.StatementID]); q != "" {
						stmt = q
					}
				}
				if stmt == "" {
					stmt = strings.TrimSpace(req.StoredQuery())
				}
			}
		}
	}
	return models.DBUserProofQuestion{
		Kind:      models.MySQL,
		Database:  proofDB,
		Statement: stmt,
		Params:    params,
	}
}

func mysqlUsersSeeDifferentDataOn(
	mockDb integrations.MockMemDb,
	req *mysql.Request,
	decodeCtx *wire.DecodeContext,
	liveSQL string,
	m *models.Mock,
	liveUser, recUser string,
) bool {
	if mockDb == nil || liveUser == "" || recUser == "" || liveUser == recUser {
		return false
	}
	if mysqlUserViewProofFn != nil {
		return mysqlUserViewProofFn(mockDb, liveSQL, liveUser, recUser)
	}
	proof := integrations.DBUserViewProofFor(mockDb, models.MySQL)
	if proof == nil || proof.Incomplete() {
		return false
	}
	q := buildMySQLUserProofQuestion(mockDb, req, decodeCtx, liveSQL, m)
	return proof.UsersSeeDifferentDataOn(q, liveUser, recUser)
}

// mysqlOwnAuthRefusalDiff returns ("database" or "user", recorded, live) when
// an open test's OWN recording (or non-test startup recording) m must be
// refused for the live connection:
//   - for database: when both DB names appear in the recorded set and differ;
//   - for user: ONLY when recUser has been seen live in this replay AND
//     UsersSeeDifferentDataOn proves liveUser and recUser observe different
//     data for this question.
//
// Never returns a password.
func mysqlOwnAuthRefusalDiff(mockDb integrations.MockMemDb, m *models.Mock, decodeCtx *wire.DecodeContext) (field, recVal, liveVal string) {
	return mysqlOwnAuthRefusalDiffForCall(mockDb, m, decodeCtx, nil, "")
}

const maxMySQLSchemaQualCache = 4096

var (
	mysqlSchemaQualCacheMu sync.RWMutex
	mysqlSchemaQualCache   map[string]bool
)

// mysqlSQLAllTablesSchemaQualified reports whether sqlStr is independent of
// the connection's current default database: either a query/DML whose
// referenced tables all carry explicit schema qualifiers (e.g.
// "SELECT db_name FROM platform.tenants WHERE host = ?") or a table-less
// SELECT (e.g. "SELECT 1", "SELECT 1 FROM DUAL") that does not call
// DATABASE() or SCHEMA().
func mysqlSQLAllTablesSchemaQualified(sqlStr string) bool {
	trimmed := strings.TrimSpace(sqlStr)
	if trimmed == "" {
		return false
	}
	if !strings.Contains(trimmed, ".") {
		s := trimmed
		for strings.HasPrefix(s, "/*") {
			end := strings.Index(s[2:], "*/")
			if end < 0 {
				break
			}
			s = strings.TrimSpace(s[end+4:])
		}
		up := strings.ToUpper(s)
		if !strings.HasPrefix(up, "SELECT") && !strings.HasPrefix(up, "(SELECT") {
			return false
		}
		if strings.Contains(up, "FROM") && !strings.Contains(up, "DUAL") {
			return false
		}
	}
	mysqlSchemaQualCacheMu.RLock()
	if mysqlSchemaQualCache != nil {
		if v, ok := mysqlSchemaQualCache[trimmed]; ok {
			mysqlSchemaQualCacheMu.RUnlock()
			return v
		}
	}
	mysqlSchemaQualCacheMu.RUnlock()

	res := computeMySQLSQLAllTablesSchemaQualified(trimmed)

	mysqlSchemaQualCacheMu.Lock()
	if mysqlSchemaQualCache == nil {
		mysqlSchemaQualCache = make(map[string]bool, 64)
	} else if len(mysqlSchemaQualCache) >= maxMySQLSchemaQualCache {
		mysqlSchemaQualCache = make(map[string]bool, 64)
	}
	mysqlSchemaQualCache[trimmed] = res
	mysqlSchemaQualCacheMu.Unlock()
	return res
}

func computeMySQLSQLAllTablesSchemaQualified(sqlStr string) bool {
	p := getReadOnlyParser()
	if p == nil {
		return false
	}
	stmt, err := p.Parse(sqlStr)
	if err != nil || stmt == nil {
		return false
	}
	allowTableless := false
	switch stmt.(type) {
	case *sqlparser.Select, *sqlparser.Union:
		allowTableless = true
	case *sqlparser.Insert, *sqlparser.Update, *sqlparser.Delete:
	default:
		return false
	}
	ctes := map[string]struct{}{}
	_ = sqlparser.Walk(func(node sqlparser.SQLNode) (bool, error) {
		if cte, ok := node.(*sqlparser.CommonTableExpr); ok && cte != nil {
			if n := strings.ToLower(strings.TrimSpace(cte.ID.String())); n != "" {
				ctes[n] = struct{}{}
			}
		}
		return true, nil
	}, stmt)

	tableCount := 0
	unqualified := false
	_ = sqlparser.Walk(func(node sqlparser.SQLNode) (bool, error) {
		if unqualified {
			return false, nil
		}
		switch n := node.(type) {
		case *sqlparser.FuncExpr:
			if n != nil {
				fn := strings.ToLower(strings.TrimSpace(n.Name.String()))
				if fn == "database" || fn == "schema" {
					unqualified = true
					return false, nil
				}
			}
		case *sqlparser.AliasedTableExpr:
			if n != nil {
				if tn, ok := n.Expr.(sqlparser.TableName); ok && !tn.IsEmpty() {
					low := strings.ToLower(strings.TrimSpace(tn.Name.String()))
					if low == "dual" {
						return true, nil
					}
					if tn.Qualifier.IsEmpty() {
						if _, isCTE := ctes[low]; isCTE {
							return true, nil
						}
						unqualified = true
						return false, nil
					}
					tableCount++
				}
			}
		}
		return true, nil
	}, stmt)
	if unqualified {
		return false
	}
	return tableCount > 0 || allowTableless
}

func mysqlMockSQLText(m *models.Mock) string {
	if m == nil {
		return ""
	}
	for i := range m.Spec.MySQLRequests {
		rq := &m.Spec.MySQLRequests[i]
		if qp, ok := rq.Message.(*mysql.QueryPacket); ok && qp != nil && qp.Query != "" {
			return qp.Query
		}
		if pp, ok := rq.Message.(*mysql.StmtPreparePacket); ok && pp != nil && pp.Query != "" {
			return pp.Query
		}
		if q := rq.StoredQuery(); q != "" {
			return q
		}
	}
	return ""
}

func mysqlOwnAuthRefusalDiffForCall(
	mockDb integrations.MockMemDb,
	m *models.Mock,
	decodeCtx *wire.DecodeContext,
	req *mysql.Request,
	liveSQL string,
) (field, recVal, liveVal string) {
	if m == nil || decodeCtx == nil {
		return "", "", ""
	}
	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	if liveDB == "" && liveUser == "" {
		return "", "", ""
	}
	recDB, recUser := mysqlRecordedDBAndUserWithConn(mockDb, m, liveUser != "")
	if liveDB != "" && recDB != "" && recDB != liveDB && mysqlSetHasRecordedDB(mockDb, liveDB) {
		checkSQL := liveSQL
		if checkSQL == "" {
			checkSQL = mysqlMockSQLText(m)
		}
		if !mysqlSQLAllTablesSchemaQualified(checkSQL) {
			return "database", recDB, liveDB
		}
	}
	if liveUser != "" && recUser != "" && recUser != liveUser &&
		mysqlSetIsLiveUser(mockDb, recUser) &&
		mysqlUsersSeeDifferentDataOn(mockDb, req, decodeCtx, liveSQL, m, liveUser, recUser) {
		return "user", recUser, liveUser
	}
	return "", "", ""
}

func mysqlOwnAuthRefusalKnown(mockDb integrations.MockMemDb, m *models.Mock, decodeCtx *wire.DecodeContext) bool {
	field, _, _ := mysqlOwnAuthRefusalDiffForCall(mockDb, m, decodeCtx, nil, "")
	return field != ""
}

func mysqlOwnAuthRefusalKnownForCall(mockDb integrations.MockMemDb, m *models.Mock, decodeCtx *wire.DecodeContext, req *mysql.Request, liveSQL string) bool {
	field, _, _ := mysqlOwnAuthRefusalDiffForCall(mockDb, m, decodeCtx, req, liveSQL)
	return field != ""
}

// mysqlOtherAuthDiff returns ("database" or "user", recorded, live) when m
// belongs to another known database or user while the live database/user also
// appears in the recorded set (and for user, the recorded user has also been
// seen live in this replay). Never returns a password.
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
		if !mysqlSQLAllTablesSchemaQualified(mysqlMockSQLText(m)) {
			return "database", recDB, liveDB
		}
	}
	if liveUser != "" && recUser != "" && recUser != liveUser &&
		mysqlSetHasRecordedUser(mockDb, liveUser) &&
		mysqlSetIsLiveUser(mockDb, recUser) {
		return "user", recUser, liveUser
	}
	return "", "", ""
}

// mysqlForeignUserShadowLedgerApplies reports whether serving m for liveUser
// inside an open test must advance only liveUser's shadow ledger without
// consuming m for recUser: true when liveUser is a known recorded user, differs
// from m's recorded user, and m's recorded user has not yet been seen live.
func mysqlForeignUserShadowLedgerApplies(mockDb integrations.MockMemDb, m *models.Mock, decodeCtx *wire.DecodeContext) bool {
	if mockDb == nil || m == nil || decodeCtx == nil {
		return false
	}
	_, liveUser := mysqlLiveDBAndUser(decodeCtx)
	if liveUser == "" {
		return false
	}
	_, recUser := mysqlRecordedDBAndUserWithConn(mockDb, m, true)
	if recUser == "" || recUser == liveUser {
		return false
	}
	return mysqlSetHasRecordedUser(mockDb, liveUser) && !mysqlSetIsLiveUser(mockDb, recUser)
}

func isMySQLForeignUserServed(mockDb integrations.MockMemDb, liveUser, mockName string) bool {
	if mockDb == nil || liveUser == "" || mockName == "" {
		return false
	}
	idx := getMySQLSetAuthIndex(mockDb)
	if idx == nil {
		return false
	}
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	setKey := mysqlNoticeSetKey(rootDb)
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if setKey != 0 && idx.liveSetKey != 0 && idx.liveSetKey != setKey {
		return false
	}
	_, ok := idx.foreignServed[liveUser][mockName]
	return ok
}

func markMySQLForeignUserServed(mockDb integrations.MockMemDb, liveUser, mockName string) {
	if mockDb == nil || liveUser == "" || mockName == "" || isProbeMockDb(mockDb) {
		return
	}
	idx := getMySQLSetAuthIndex(mockDb)
	if idx == nil {
		return
	}
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	setKey := mysqlNoticeSetKey(rootDb)
	idx.mu.Lock()
	if setKey != 0 && idx.liveSetKey != 0 && idx.liveSetKey != setKey {
		idx.liveDBs = nil
		idx.liveUsers = nil
		idx.foreignServed = nil
	}
	if setKey != 0 {
		idx.liveSetKey = setKey
	}
	if idx.foreignServed == nil {
		idx.foreignServed = make(map[string]map[string]struct{}, 4)
	}
	m := idx.foreignServed[liveUser]
	if m == nil {
		m = make(map[string]struct{}, 16)
		idx.foreignServed[liveUser] = m
	}
	if len(m) < maxMySQLReplayServedTracked {
		m[mockName] = struct{}{}
	}
	idx.mu.Unlock()
}

// mysqlOutsideAuthDiffers reports whether an outside-of-test call carries a
// different database or login user than m (including a renamed CI login such
// as svc_orders_v2 vs recorded svc_orders), so the two-ledger rule keeps m
// free for the exact recorded login.
func mysqlOutsideAuthDiffers(mockDb integrations.MockMemDb, m *models.Mock, decodeCtx *wire.DecodeContext) bool {
	if m == nil || decodeCtx == nil {
		return false
	}
	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	if liveDB == "" && liveUser == "" {
		return false
	}
	recDB, recUser := mysqlRecordedDBAndUserWithConn(mockDb, m, liveUser != "")
	if liveDB != "" && recDB != "" && !strings.EqualFold(recDB, liveDB) {
		return true
	}
	if liveUser != "" && recUser != "" && recUser != liveUser {
		return true
	}
	return false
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
	userRank := 0
	if liveUser != "" && recUser != liveUser && !mysqlSingleLiveLoginInMultiUserSet(mockDb) {
		userRank = mysqlAuthFieldRank(recUser, liveUser, multiUser,
			mysqlSetHasRecordedUser(mockDb, liveUser),
			recUser != "" && mysqlSetIsLiveUser(mockDb, recUser))
	}
	dbRank := 0
	if liveDB != "" && recDB != liveDB {
		dbRank = mysqlAuthFieldRank(recDB, liveDB, multiDB,
			mysqlSetHasRecordedDB(mockDb, liveDB),
			recDB != "" && mysqlSetIsLiveDB(mockDb, recDB))
	}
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
	ignoreUserRank := mysqlSingleLiveLoginInMultiUserSet(mockDb)
	minRank := 8
	for _, p := range summary.pairs {
		userRank := 0
		if !ignoreUserRank {
			userRank = mysqlAuthFieldRank(p.user, liveUser, summary.multiUser, liveUserInSet, p.user != "" && mysqlSetIsLiveUser(mockDb, p.user))
		}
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

// mysqlOutsideWriteCallerKey builds a per-caller identity key for an outside
// write (COM_QUERY or COM_STMT_EXECUTE) by normalizing only clock-date/time
// scalar literals and parameters to a canonical placeholder while keeping SQL
// shape, database, user, and every non-clock value verbatim. Two calls from
// the same worker with moving timestamps share one key; a different worker or
// different payload value produces a distinct key.
func mysqlOutsideWriteCallerKey(req mysql.Request, decodeCtx *wire.DecodeContext, dbName, userName string) ([32]byte, bool) {
	var zero [32]byte
	if req.Header == nil {
		return zero, false
	}
	cmdType := req.Header.Type
	if cmdType != comQuery && cmdType != comStmtExecute {
		return zero, false
	}
	h := sha256.New()
	writeLiveStr(h, cmdType)
	writeLiveStr(h, dbName)
	writeLiveStr(h, userName)
	switch cmdType {
	case comQuery:
		qp, ok := req.Message.(*mysql.QueryPacket)
		if !ok || qp == nil {
			return zero, false
		}
		norm := sqlStatementIdentity(qp.Query)
		if norm == "" {
			return zero, false
		}
		if sh := extractQueryShape(norm); sh != nil && sh.ok {
			writeLiveStr(h, sh.template)
			writeLiveUint64(h, uint64(len(sh.literals)))
			for _, lit := range sh.literals {
				raw := unquoteSQLLiteral(lit)
				if raw != "" && mysqlValueLooksLikeClockDateOrTime(raw) {
					writeLiveStr(h, "\x01<clock>")
				} else {
					writeLiveStr(h, lit)
				}
			}
		} else {
			writeLiveStr(h, norm)
		}
	case comStmtExecute:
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
		norm := foldKey(sqlStatementIdentity(liveSQL))
		if norm == "" {
			return zero, false
		}
		writeLiveStr(h, norm)
		params := executeOwnParameters(ep, stmtParams)
		writeLiveUint64(h, uint64(len(params)))
		for _, p := range params {
			if s, sOK := rawMySQLParamScalarText(p.Value); sOK && s != "" && mysqlValueLooksLikeClockDateOrTime(s) {
				writeLiveStr(h, "\x01<clock>")
			} else {
				writeLiveParam(h, p)
			}
		}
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
