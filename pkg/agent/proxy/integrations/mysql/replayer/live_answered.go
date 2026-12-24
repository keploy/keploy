package replayer

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash"
	"math"
	"sort"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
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

type liveConsumeEntry struct {
	done chan struct{}
}

// mysqlLiveAnsweredState tracks, for the currently active open test on one
// store, the last answer given to each exact LIVE request by one of the test's
// own recordings and which LIVE request consumed each own mock name.
// Switching tests or restaging clears both maps so state never leaks across
// tests, reruns, or stores.
type mysqlLiveAnsweredState struct {
	mu               sync.Mutex
	activeKey        mysqlMaskedTestKey
	byLiveKey        map[[32]byte]*mysql.Response
	spentMockLiveKey map[string][32]byte
	inFlight         map[liveInFlightKey]map[*liveConsumeEntry]struct{}
}

func (s *mysqlLiveAnsweredState) clear() {
	s.mu.Lock()
	s.activeKey = mysqlMaskedTestKey{}
	s.byLiveKey = nil
	s.spentMockLiveKey = nil
	s.mu.Unlock()
}

func (s *mysqlLiveAnsweredState) resetIfTestChangedLocked(key mysqlMaskedTestKey) bool {
	if s.activeKey == key {
		return false
	}
	s.activeKey = key
	s.byLiveKey = nil
	s.spentMockLiveKey = nil
	return true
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
// store consume returns: finish(true) files the response under the LIVE request
// key and records which LIVE key took mockName; finish(false) only releases
// waiters. The callback is idempotent.
func beginMySQLLiveConsume(mockDb integrations.MockMemDb, req mysql.Request, decodeCtx *wire.DecodeContext, mockName string, resp *mysql.Response) func(consumed bool) {
	if mockDb == nil || mockName == "" || resp == nil {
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
	entry := &liveConsumeEntry{done: make(chan struct{})}
	ifKey := liveInFlightKey{testKey: testKey, mockName: mockName}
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
			if consumed {
				armRestage = st.resetIfTestChangedLocked(testKey)
				if st.byLiveKey == nil {
					st.byLiveKey = make(map[[32]byte]*mysql.Response)
				}
				if st.spentMockLiveKey == nil {
					st.spentMockLiveKey = make(map[string][32]byte)
				}
				if _, exists := st.byLiveKey[liveKey]; exists || len(st.byLiveKey) < maxLiveAnsweredPerTest {
					st.byLiveKey[liveKey] = resp
				}
				if len(st.spentMockLiveKey) < maxLiveAnsweredPerTest {
					st.spentMockLiveKey[mockName] = liveKey
				}
			}
			st.mu.Unlock()
			close(entry.done)
			if armRestage {
				integrations.WhenRestaged(mockDb, mysqlLiveAnsweredSlot{}, func() {
					st.clear()
				})
				if curKey, curOK := activeMaskedPairTestKey(mockDb); !curOK || curKey != testKey {
					st.clear()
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

// lookupMySQLLiveAnswered returns the last answer given to this exact LIVE
// request by an own recording in the currently open test (O(1) hash lookup).
func lookupMySQLLiveAnswered(mockDb integrations.MockMemDb, req mysql.Request, decodeCtx *wire.DecodeContext) (*mysql.Response, bool) {
	testKey, ok := activeMaskedPairTestKey(mockDb)
	if !ok {
		return nil, false
	}
	liveKey, ok := mysqlLiveCallKey(req, decodeCtx)
	if !ok {
		return nil, false
	}
	st := getMySQLLiveAnsweredState(mockDb)
	if st == nil {
		return nil, false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.activeKey != testKey {
		if st.activeKey != (mysqlMaskedTestKey{}) {
			st.activeKey = mysqlMaskedTestKey{}
			st.byLiveKey = nil
			st.spentMockLiveKey = nil
		}
		return nil, false
	}
	resp, found := st.byLiveKey[liveKey]
	return resp, found && resp != nil
}

func hasMySQLLiveAnswered(mockDb integrations.MockMemDb, req mysql.Request, decodeCtx *wire.DecodeContext) bool {
	_, ok := lookupMySQLLiveAnswered(mockDb, req, decodeCtx)
	return ok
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

// mysqlLiveCallKey builds a fixed-size collision-resistant fingerprint of the
// LIVE MySQL command's semantic content (SQL identity, exact literal/parameter
// values, read query attributes, schema, or send-long-data bytes).
func mysqlLiveCallKey(req mysql.Request, decodeCtx *wire.DecodeContext) ([32]byte, bool) {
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
	_, _ = h.Write([]byte(s))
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
