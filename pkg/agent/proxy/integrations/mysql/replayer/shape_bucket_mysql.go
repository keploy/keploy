package replayer

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

var mysqlShapeBucketQueryCalls atomic.Int64
var mysqlShapeBucketSlowPathCalls atomic.Int64

// MySQLShapeBucketQueryCallsForTest returns the total number of
// ShapeBucketIndex.Query calls executed by the MySQL adapter.
func MySQLShapeBucketQueryCallsForTest() int64 {
	return mysqlShapeBucketQueryCalls.Load()
}

// MySQLShapeBucketSlowPathCallsForTest returns the total number of times
// mysqlRunShapeBucketQuery fell back to mysqlShapeBucketSlowPath after Query.
func MySQLShapeBucketSlowPathCallsForTest() int64 {
	return mysqlShapeBucketSlowPathCalls.Load()
}

// mysqlShapeBucketScope carries the pure view flags that influence whether a
// slot is safe to index for refusal (never any live value or pointer).
type mysqlShapeBucketScope struct {
	inOpenTest bool
	atAppStart bool
	shapeNoise map[string][]string
}

func mysqlSlotNoiseKeyPrefixMatches(key, prefix string) bool {
	rest, ok := strings.CutPrefix(key, prefix)
	if !ok || rest == "" {
		return false
	}
	if dot := strings.IndexByte(rest, '.'); dot >= 0 {
		return dot > 0 && mysqlAllDigitsASCII(rest[:dot])
	}
	return mysqlAllDigitsASCII(rest)
}

func mysqlIsValidReqBodyNoiseSlotKey(key string, isExec bool) bool {
	if !isExec {
		return mysqlSlotNoiseKeyPrefixMatches(key, "body.query.literals.") ||
			mysqlSlotNoiseKeyPrefixMatches(key, "query.literals.")
	}
	if mysqlSlotNoiseKeyPrefixMatches(key, "body.params.") ||
		mysqlSlotNoiseKeyPrefixMatches(key, "params.") {
		return true
	}
	if rest, ok := strings.CutPrefix(key, "body.parameters."); ok {
		if dot := strings.IndexByte(rest, '.'); dot > 0 && mysqlAllDigitsASCII(rest[:dot]) {
			tail := rest[dot+1:]
			return tail == "value" || strings.HasPrefix(tail, "value.")
		}
	}
	if rest, ok := strings.CutPrefix(key, "parameters."); ok {
		if dot := strings.IndexByte(rest, '.'); dot > 0 && mysqlAllDigitsASCII(rest[:dot]) {
			tail := rest[dot+1:]
			return tail == "value" || strings.HasPrefix(tail, "value.")
		}
	}
	return false
}

func mysqlShapeNoiseHasWholeQueryKey(shapeNoise map[string][]string, isExec bool) bool {
	for k := range shapeNoise {
		if !mysqlIsValidReqBodyNoiseSlotKey(k, isExec) {
			return true
		}
	}
	return false
}

func mysqlShapeNoiseCoversSlot(shapeNoise map[string][]string, isQuery bool, slotIdx int) bool {
	if len(shapeNoise) == 0 || slotIdx < 0 {
		return false
	}
	idx := strconv.Itoa(slotIdx)
	if isQuery {
		p1 := "body.query.literals." + idx
		p2 := "query.literals." + idx
		for k := range shapeNoise {
			if k == p1 || strings.HasPrefix(k, p1+".") || k == p2 || strings.HasPrefix(k, p2+".") {
				return true
			}
		}
		return false
	}
	p1 := "body.params." + idx
	p2 := "params." + idx
	p3 := "body.parameters." + idx + ".value"
	p4 := "parameters." + idx + ".value"
	for k := range shapeNoise {
		if k == p1 || strings.HasPrefix(k, p1+".") ||
			k == p2 || strings.HasPrefix(k, p2+".") ||
			k == p3 || strings.HasPrefix(k, p3+".") ||
			k == p4 || strings.HasPrefix(k, p4+".") {
			return true
		}
	}
	return false
}

func mysqlMockHasNonDateReqNoise(m *models.Mock, isQuery bool, liveSlots []integrations.ShapeBucketSlot) bool {
	if m == nil {
		return false
	}
	if len(m.Spec.ReqBodyNoise) > 0 {
		if mysqlShapeNoiseHasWholeQueryKey(m.Spec.ReqBodyNoise, !isQuery) {
			return true
		}
		for p, sl := range liveSlots {
			if sl.Class == integrations.ShapeBucketSlotDate {
				continue
			}
			if mysqlShapeNoiseCoversSlot(m.Spec.ReqBodyNoise, isQuery, p) {
				return true
			}
		}
	}
	if len(m.Noise) > 0 {
		noiseMap := make(map[string][]string, len(m.Noise))
		for _, n := range m.Noise {
			ln := strings.ToLower(strings.TrimSpace(n))
			if ln == "" {
				continue
			}
			if ln == "body" || ln == "query" || ln == "body.query" || ln == "request.body" {
				return true
			}
			noiseMap[ln] = nil
		}
		for p, sl := range liveSlots {
			if sl.Class == integrations.ShapeBucketSlotDate {
				continue
			}
			if mysqlShapeNoiseCoversSlot(noiseMap, isQuery, p) {
				return true
			}
		}
	}
	return false
}

func mysqlMockBelongsToOtherTest(
	m *models.Mock,
	outside bool,
	sched *models.WindowSchedule,
	hasOpenWin bool,
	openWin models.TestWindow,
) bool {
	if m == nil || sched == nil {
		return false
	}
	if m.TestModeInfo.Lifetime == models.LifetimeSession || m.TestModeInfo.Lifetime == models.LifetimeConnection {
		return false
	}
	at := models.PlaceOf(m)
	if at.IsZero() || !sched.Contains(at) {
		return false
	}
	if outside {
		return true
	}
	if hasOpenWin {
		return at.Before(openWin.Start) || at.After(openWin.End)
	}
	return false
}

func mysqlCurrentOpenTestWindow(
	mockDb integrations.MockMemDb,
	outside bool,
) (curPause int, sched *models.WindowSchedule, hasCurPause bool, hasOpenWin bool, openWin models.TestWindow) {
	if mockDb == nil {
		return 0, nil, false, false, models.TestWindow{}
	}
	curPause, sched, hasCurPause = integrations.CurrentPauseIndex(mockDb)
	if !outside {
		if ws, we, ok := mysqlActiveRecordedWindow(mockDb); ok {
			return curPause, sched, hasCurPause, true, models.TestWindow{Start: ws, End: we}
		}
		if hasCurPause && sched != nil && curPause >= 0 && curPause < sched.Len() {
			return curPause, sched, hasCurPause, true, sched.Window(curPause)
		}
	}
	return curPause, sched, hasCurPause, false, models.TestWindow{}
}

func mysqlMockBelongsToOtherTestForDB(mockDb integrations.MockMemDb, m *models.Mock, outside bool) bool {
	if mockDb == nil || m == nil {
		return false
	}
	_, sched, _, hasOpenWin, openWin := mysqlCurrentOpenTestWindow(mockDb, outside)
	if sched == nil {
		return false
	}
	return mysqlMockBelongsToOtherTest(m, outside, sched, hasOpenWin, openWin)
}

type mysqlClosedTestUUIDSlot struct{}

type mysqlMarkedHydrateKey struct {
	shapeKey string
	curPause int
	outside  bool
	name     string
}

type mysqlMarkedHydrateFlight struct {
	done chan struct{}
	m    *models.Mock
	err  error
}

type mysqlMarkedSliceKey struct {
	shapeKey  string
	curPause  int
	outside   bool
	firstName string
	lastName  string
	count     int
}

type mysqlClosedTestUUIDState struct {
	mu                 sync.RWMutex
	armed              bool
	builtKey           uint64
	byShapeTuple       map[string]map[[32]byte]struct{}
	markedByShape      map[string]map[string]struct{}
	bigShapeMovedDate  map[string]struct{}
	recIsWrite         map[string]bool
	markedHydrated     map[mysqlMarkedHydrateKey]*models.Mock
	markedHydrateFly   map[mysqlMarkedHydrateKey]*mysqlMarkedHydrateFlight
	markedSharedSlices map[mysqlMarkedSliceKey][]*models.Mock
}

func (s *mysqlClosedTestUUIDState) armWhenRestaged(mockDb integrations.MockMemDb) {
	s.mu.Lock()
	if s.armed {
		s.mu.Unlock()
		return
	}
	s.armed = true
	s.mu.Unlock()
	integrations.WhenRestaged(mockDb, mysqlClosedTestUUIDSlot{}, func() {
		s.mu.Lock()
		s.armed = false
		s.builtKey = 0
		s.byShapeTuple = nil
		s.markedByShape = nil
		s.bigShapeMovedDate = nil
		s.recIsWrite = nil
		s.markedHydrated = nil
		s.markedHydrateFly = nil
		s.markedSharedSlices = nil
		s.mu.Unlock()
	})
}

// mysqlRecordingIsWriteCached decides write vs read at most once per recorded
// mock per staged set and caches the boolean on mysqlClosedTestUUIDState under
// an RLock fast path so candidate loops never re-parse SQL per call.
func mysqlRecordingIsWriteCached(mockDb integrations.MockMemDb, m *models.Mock) bool {
	if m == nil {
		return false
	}
	if mockDb == nil || m.Name == "" {
		return models.ClassifyOutsideCall(m) == models.OutsideCallWrite
	}
	v, kept := integrations.Keep(mockDb, mysqlClosedTestUUIDSlot{}, func() any {
		return &mysqlClosedTestUUIDState{}
	})
	if !kept {
		return models.ClassifyOutsideCall(m) == models.OutsideCallWrite
	}
	st, _ := v.(*mysqlClosedTestUUIDState)
	if st == nil {
		return models.ClassifyOutsideCall(m) == models.OutsideCallWrite
	}
	curKey, curOK := mysqlKnownSetKey(mockDb)
	if !curOK || curKey == 0 || !integrations.KeptGeneration(curKey) {
		return models.ClassifyOutsideCall(m) == models.OutsideCallWrite
	}
	st.mu.RLock()
	if st.builtKey == curKey && st.recIsWrite != nil {
		if isW, hit := st.recIsWrite[m.Name]; hit {
			st.mu.RUnlock()
			return isW
		}
	}
	st.mu.RUnlock()

	isW := models.ClassifyOutsideCall(m) == models.OutsideCallWrite
	st.mu.Lock()
	shouldArm := !st.armed || st.builtKey != curKey
	if st.builtKey != curKey {
		st.byShapeTuple = nil
		st.markedByShape = nil
		st.bigShapeMovedDate = nil
		st.recIsWrite = nil
		st.markedHydrated = nil
		st.markedSharedSlices = nil
		st.builtKey = curKey
	}
	if st.recIsWrite == nil {
		st.recIsWrite = make(map[string]bool, 64)
	}
	if len(st.recIsWrite) < 65536 {
		st.recIsWrite[m.Name] = isW
	}
	st.mu.Unlock()
	if shouldArm {
		st.armWhenRestaged(mockDb)
	}
	return isW
}

func isMySQLShapeBigForMovedDateCheck(mockDb integrations.MockMemDb, shapeKey string) bool {
	if mockDb == nil || shapeKey == "" {
		return false
	}
	v, kept := integrations.Keep(mockDb, mysqlClosedTestUUIDSlot{}, func() any {
		return &mysqlClosedTestUUIDState{}
	})
	if !kept {
		return false
	}
	st, _ := v.(*mysqlClosedTestUUIDState)
	if st == nil {
		return false
	}
	curKey, curOK := mysqlKnownSetKey(mockDb)
	st.mu.RLock()
	if curOK && curKey != 0 && st.builtKey != 0 && st.builtKey != curKey {
		st.mu.RUnlock()
		return false
	}
	_, ok := st.bigShapeMovedDate[shapeKey]
	st.mu.RUnlock()
	return ok
}

func markMySQLShapeBigForMovedDateCheck(mockDb integrations.MockMemDb, shapeKey string) {
	if mockDb == nil || shapeKey == "" {
		return
	}
	v, kept := integrations.Keep(mockDb, mysqlClosedTestUUIDSlot{}, func() any {
		return &mysqlClosedTestUUIDState{}
	})
	if !kept {
		return
	}
	st, _ := v.(*mysqlClosedTestUUIDState)
	if st == nil {
		return
	}
	curKey, curOK := mysqlKnownSetKey(mockDb)
	shouldArm := false
	st.mu.Lock()
	if curOK && curKey != 0 && st.builtKey != curKey {
		st.byShapeTuple = nil
		st.markedByShape = nil
		st.bigShapeMovedDate = nil
		st.markedHydrated = nil
		st.markedSharedSlices = nil
		st.builtKey = curKey
		shouldArm = true
	}
	if st.bigShapeMovedDate == nil {
		st.bigShapeMovedDate = make(map[string]struct{}, 4)
	}
	st.bigShapeMovedDate[shapeKey] = struct{}{}
	st.mu.Unlock()
	if shouldArm {
		st.armWhenRestaged(mockDb)
	}
}

// hydrateMySQLShapeMarkedShared hydrates a noise-marked recording at most once
// per structural set generation and (shapeKey, curPause, outside, name) using
// single-flight so concurrent callers with distinct IDs decode the marked
// recording once even when tight pool budgets trigger eviction revision bumps.
func hydrateMySQLShapeMarkedShared(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	shapeKey string,
	curPause int,
	outside bool,
	name string,
	hydrateOne func(string) (*models.Mock, error),
) (*models.Mock, error) {
	if mockDb == nil || shapeKey == "" || name == "" || hydrateOne == nil {
		if hydrateOne == nil {
			return nil, nil
		}
		return hydrateOne(name)
	}
	v, kept := integrations.Keep(mockDb, mysqlClosedTestUUIDSlot{}, func() any {
		return &mysqlClosedTestUUIDState{}
	})
	if !kept {
		return hydrateOne(name)
	}
	st, _ := v.(*mysqlClosedTestUUIDState)
	if st == nil {
		return hydrateOne(name)
	}
	curKey, curOK := mysqlKnownSetKey(mockDb)
	if !curOK || curKey == 0 || !integrations.KeptGeneration(curKey) {
		return hydrateOne(name)
	}
	key := mysqlMarkedHydrateKey{
		shapeKey: shapeKey,
		curPause: curPause,
		outside:  outside,
		name:     name,
	}
	st.mu.RLock()
	if st.builtKey == curKey && st.markedHydrated != nil {
		if cached, ok := st.markedHydrated[key]; ok {
			st.mu.RUnlock()
			return cached, nil
		}
	}
	st.mu.RUnlock()

	st.mu.Lock()
	shouldArm := !st.armed || st.builtKey != curKey
	if st.builtKey != curKey {
		st.byShapeTuple = nil
		st.markedByShape = nil
		st.bigShapeMovedDate = nil
		st.recIsWrite = nil
		st.markedHydrated = nil
		st.markedSharedSlices = nil
		st.builtKey = curKey
	}
	if st.markedHydrated != nil {
		if cached, ok := st.markedHydrated[key]; ok {
			st.mu.Unlock()
			if shouldArm {
				st.armWhenRestaged(mockDb)
			}
			return cached, nil
		}
	}
	if fl := st.markedHydrateFly[key]; fl != nil {
		st.mu.Unlock()
		if shouldArm {
			st.armWhenRestaged(mockDb)
		}
		if ctx != nil {
			select {
			case <-fl.done:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		} else {
			<-fl.done
		}
		if fl.err != nil {
			return nil, fl.err
		}
		return fl.m, nil
	}
	if st.markedHydrateFly == nil {
		st.markedHydrateFly = make(map[mysqlMarkedHydrateKey]*mysqlMarkedHydrateFlight, 4)
	}
	fl := &mysqlMarkedHydrateFlight{done: make(chan struct{})}
	st.markedHydrateFly[key] = fl
	st.mu.Unlock()
	if shouldArm {
		st.armWhenRestaged(mockDb)
	}

	var (
		m   *models.Mock
		err error
	)
	completed := false
	defer func() {
		fl.m, fl.err = m, err
		st.mu.Lock()
		if st.markedHydrateFly[key] == fl {
			delete(st.markedHydrateFly, key)
		}
		if completed && err == nil && st.builtKey == curKey {
			if st.markedHydrated == nil {
				st.markedHydrated = make(map[mysqlMarkedHydrateKey]*models.Mock, 8)
			}
			if len(st.markedHydrated) < 512 {
				st.markedHydrated[key] = m
			}
		}
		close(fl.done)
		st.mu.Unlock()
	}()
	m, err = hydrateOne(name)
	completed = true
	return m, err
}

// shareMySQLMarkedReadSlice interns a read-only marked candidate slice per
// structural set generation and (shapeKey, curPause, outside) so concurrent
// callers share ONE slice with cap == len instead of allocating per caller.
func shareMySQLMarkedReadSlice(
	mockDb integrations.MockMemDb,
	shapeKey string,
	curPause int,
	outside bool,
	cands []*models.Mock,
) []*models.Mock {
	if mockDb == nil || shapeKey == "" || len(cands) == 0 {
		return cands
	}
	v, kept := integrations.Keep(mockDb, mysqlClosedTestUUIDSlot{}, func() any {
		return &mysqlClosedTestUUIDState{}
	})
	if !kept {
		return cands
	}
	st, _ := v.(*mysqlClosedTestUUIDState)
	if st == nil {
		return cands
	}
	curKey, curOK := mysqlKnownSetKey(mockDb)
	if !curOK || curKey == 0 || !integrations.KeptGeneration(curKey) {
		return cands
	}
	key := mysqlMarkedSliceKey{
		shapeKey:  shapeKey,
		curPause:  curPause,
		outside:   outside,
		firstName: cands[0].Name,
		lastName:  cands[len(cands)-1].Name,
		count:     len(cands),
	}
	st.mu.RLock()
	if st.builtKey == curKey && st.markedSharedSlices != nil {
		if existing, ok := st.markedSharedSlices[key]; ok && len(existing) == len(cands) {
			same := true
			for i := range cands {
				if existing[i] != cands[i] {
					same = false
					break
				}
			}
			if same {
				st.mu.RUnlock()
				return existing
			}
		}
	}
	st.mu.RUnlock()

	shared := make([]*models.Mock, len(cands))
	copy(shared, cands)
	shared = shared[:len(shared):len(shared)]
	st.mu.Lock()
	if st.builtKey == curKey {
		if st.markedSharedSlices == nil {
			st.markedSharedSlices = make(map[mysqlMarkedSliceKey][]*models.Mock, 4)
		}
		if len(st.markedSharedSlices) < 256 {
			st.markedSharedSlices[key] = shared
		}
	}
	st.mu.Unlock()
	return shared
}

func recordMySQLShapeMarkedName(mockDb integrations.MockMemDb, shapeKey, mockName string) {
	if mockDb == nil || shapeKey == "" || mockName == "" {
		return
	}
	v, kept := integrations.Keep(mockDb, mysqlClosedTestUUIDSlot{}, func() any {
		return &mysqlClosedTestUUIDState{}
	})
	if !kept {
		return
	}
	st, _ := v.(*mysqlClosedTestUUIDState)
	if st == nil {
		return
	}
	curKey, curOK := mysqlKnownSetKey(mockDb)
	shouldArm := false
	st.mu.Lock()
	if curOK && curKey != 0 && st.builtKey != curKey {
		st.byShapeTuple = nil
		st.markedByShape = nil
		st.builtKey = curKey
		shouldArm = true
	}
	if st.markedByShape == nil {
		st.markedByShape = make(map[string]map[string]struct{}, 4)
	}
	dst := st.markedByShape[shapeKey]
	if dst == nil {
		dst = make(map[string]struct{}, 8)
		st.markedByShape[shapeKey] = dst
	}
	dst[mockName] = struct{}{}
	st.mu.Unlock()
	if shouldArm {
		st.armWhenRestaged(mockDb)
	}
}

func isMySQLShapeMarkedName(mockDb integrations.MockMemDb, shapeKey, mockName string) bool {
	if mockDb == nil || shapeKey == "" || mockName == "" {
		return false
	}
	v, kept := integrations.Keep(mockDb, mysqlClosedTestUUIDSlot{}, func() any {
		return &mysqlClosedTestUUIDState{}
	})
	if !kept {
		return false
	}
	st, _ := v.(*mysqlClosedTestUUIDState)
	if st == nil {
		return false
	}
	curKey, curOK := mysqlKnownSetKey(mockDb)
	st.mu.RLock()
	if curOK && curKey != 0 && st.builtKey != 0 && st.builtKey != curKey {
		st.mu.RUnlock()
		return false
	}
	_, ok := st.markedByShape[shapeKey][mockName]
	st.mu.RUnlock()
	return ok
}

func mysqlNonDateSlotTupleHash(vals []string, isDate []bool) ([32]byte, bool) {
	h := sha256.New()
	var buf [8]byte
	wrote := false
	for i, raw := range vals {
		if i < len(isDate) && isDate[i] {
			continue
		}
		tr := strings.TrimSpace(raw)
		if tr == "" || mysqlValueLooksLikeClockDateOrTime(tr) {
			continue
		}
		binary.LittleEndian.PutUint32(buf[:4], uint32(i))
		binary.LittleEndian.PutUint32(buf[4:], uint32(len(tr)))
		_, _ = h.Write(buf[:])
		_, _ = h.Write([]byte(tr))
		wrote = true
	}
	var sum [32]byte
	if !wrote {
		return sum, false
	}
	h.Sum(sum[:0])
	return sum, true
}

func recordMySQLClosedTestMockUUIDs(mockDb integrations.MockMemDb, shapeKey string, m *models.Mock) {
	if mockDb == nil || shapeKey == "" || m == nil || len(m.Spec.MySQLRequests) == 0 {
		return
	}
	if mysqlMockHasRequestMaskOrNoise(m) {
		return
	}
	req := m.Spec.MySQLRequests[0]
	if req.Header == nil {
		return
	}
	var vals []string
	switch req.Header.Type {
	case comQuery:
		qp, _ := req.Message.(*mysql.QueryPacket)
		if qp == nil || qp.Query == "" {
			return
		}
		if sh := extractQueryShape(qp.Query); sh != nil && sh.ok {
			for _, lit := range sh.literals {
				vals = append(vals, unquoteSQLLiteral(lit))
			}
		}
	case comStmtExecute:
		ep, _ := req.Message.(*mysql.StmtExecutePacket)
		if ep == nil {
			return
		}
		for _, p := range ep.Parameters {
			if rv, isN, _, ok := mysqlExtractParamSlotRaw(p.Value); ok && !isN {
				vals = append(vals, rv)
			} else {
				vals = append(vals, "")
			}
		}
		if recSQL := strings.TrimSpace(req.StoredQuery()); recSQL != "" {
			if sh := extractQueryShape(recSQL); sh != nil && sh.ok {
				for _, lit := range sh.literals {
					vals = append(vals, unquoteSQLLiteral(lit))
				}
			}
		}
	default:
		return
	}
	tupleKey, hasTuple := mysqlNonDateSlotTupleHash(vals, nil)
	if !hasTuple {
		return
	}
	v, kept := integrations.Keep(mockDb, mysqlClosedTestUUIDSlot{}, func() any {
		return &mysqlClosedTestUUIDState{}
	})
	if !kept {
		return
	}
	st, _ := v.(*mysqlClosedTestUUIDState)
	if st == nil {
		return
	}
	curKey, curOK := mysqlKnownSetKey(mockDb)
	shouldArm := false
	st.mu.Lock()
	if curOK && curKey != 0 && st.builtKey != curKey {
		st.byShapeTuple = nil
		st.markedByShape = nil
		st.builtKey = curKey
		shouldArm = true
	}
	if st.byShapeTuple == nil {
		st.byShapeTuple = make(map[string]map[[32]byte]struct{}, 4)
	}
	tdst := st.byShapeTuple[shapeKey]
	if tdst == nil {
		tdst = make(map[[32]byte]struct{}, 8)
		st.byShapeTuple[shapeKey] = tdst
	}
	tdst[tupleKey] = struct{}{}
	st.mu.Unlock()
	if shouldArm {
		st.armWhenRestaged(mockDb)
	}
}

func mysqlShapeClosedTestHasLiveUUID(mockDb integrations.MockMemDb, shapeKey string, liveSlots []integrations.ShapeBucketSlot) bool {
	if mockDb == nil || shapeKey == "" || len(liveSlots) == 0 {
		return false
	}
	v, kept := integrations.Keep(mockDb, mysqlClosedTestUUIDSlot{}, func() any {
		return &mysqlClosedTestUUIDState{}
	})
	if !kept {
		return false
	}
	st, _ := v.(*mysqlClosedTestUUIDState)
	if st == nil {
		return false
	}
	curKey, curOK := mysqlKnownSetKey(mockDb)
	st.mu.RLock()
	if curOK && curKey != 0 && st.builtKey != 0 && st.builtKey != curKey {
		st.mu.RUnlock()
		return false
	}
	tdst := st.byShapeTuple[shapeKey]
	if len(tdst) == 0 {
		st.mu.RUnlock()
		return false
	}
	totalCompound := 0
	for _, sl := range liveSlots {
		if sl.IsNullOrAbsent {
			continue
		}
		tr := strings.TrimSpace(sl.Value)
		if !isAutoLearnRedactedPlaceholder(tr) && mysqlSlotValueIsListOrCompound(tr) {
			totalCompound++
		}
	}
	baseN := len(liveSlots) - 3*totalCompound
	if baseN <= 0 {
		baseN = len(liveSlots)
	}
	vals := make([]string, baseN)
	isDate := make([]bool, baseN)
	for i := 0; i < baseN; i++ {
		sl := liveSlots[i]
		if sl.IsNullOrAbsent {
			continue
		}
		if sl.Class == integrations.ShapeBucketSlotDate {
			isDate[i] = true
			continue
		}
		vals[i] = sl.Value
	}
	if tk, okTK := mysqlNonDateSlotTupleHash(vals, isDate); okTK {
		if _, ok := tdst[tk]; ok {
			st.mu.RUnlock()
			return true
		}
	}
	st.mu.RUnlock()
	return false
}

func mysqlLiveUUIDRecordedElsewhere(
	mockDb integrations.MockMemDb,
	_ *integrations.ShapeBucketIndex,
	shapeKey string,
	liveSlots []integrations.ShapeBucketSlot,
	_ integrations.ShapeBucketQueryOpts,
) bool {
	return mysqlShapeClosedTestHasLiveUUID(mockDb, shapeKey, liveSlots)
}

func isMySQLTenPlusDigitNumber(s string) bool {
	if len(s) < 10 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func mysqlReqIsNonExactForUnwindowed(
	mockDb integrations.MockMemDb,
	req mysql.Request,
	liveSQL string,
	decodeCtx *wire.DecodeContext,
	idx *integrations.ShapeBucketIndex,
	liveSlots []integrations.ShapeBucketSlot,
) bool {
	if req.Header != nil {
		switch req.Header.Type {
		case comStmtExecute:
			if mysqlSetHasNoExactExecParamKey(mockDb, req, decodeCtx) {
				return true
			}
		case comQuery:
			if mysqlSetHasNoExactQueryKey(mockDb, req, liveSQL) {
				return true
			}
		}
	}
	if idx == nil || !idx.Complete || idx.Truncated {
		return false
	}
	for p, sl := range liveSlots {
		if sl.IsNullOrAbsent || sl.Class != integrations.ShapeBucketSlotDate {
			continue
		}
		lt, okDate := parseMySQLCalendarDate(sl.Value)
		if !okDate {
			continue
		}
		lDay := int32(lt.UTC().Unix() / 86400)
		if hits, complete := idx.ProbeDateDayRangeComplete(p, lDay, lDay); complete && len(hits) == 0 {
			return true
		}
	}
	return false
}

func canonicalizeMySQLInGroupSlots(slots []integrations.ShapeBucketSlot, groups [][]int, offset int, isWrite bool) {
	for _, grp := range groups {
		if len(grp) < 2 {
			continue
		}
		items := make([]integrations.ShapeBucketSlot, len(grp))
		valid := true
		for i, gIdx := range grp {
			pos := offset + gIdx
			if pos < 0 || pos >= len(slots) {
				valid = false
				break
			}
			sl := slots[pos]
			tr := strings.TrimSpace(sl.Value)
			// For reordered IN lists, never sort a list by dates,
			// unsafe/marked/measured slots, app-minted/runtime values
			// (paths/URNs/ULID/ObjectID), 10+ digit numbers (epochs), or
			// new-per-run UUIDs on writes; instead mark ONLY the IN group
			// slots Unsafe so other columns still narrow through
			// ShapeBucketIndex and reordered items never hit positional
			// NeverRecorded refusals.
			if sl.Class == integrations.ShapeBucketSlotUnsafe ||
				sl.Class == integrations.ShapeBucketSlotDate ||
				isMySQLTenPlusDigitNumber(tr) ||
				(isWrite && sl.Class == integrations.ShapeBucketSlotUUID) ||
				(sl.Class != integrations.ShapeBucketSlotUUID && dynamicval.IsAppMintedOrRuntimeBucketValue(sl.FieldName, tr)) {
				valid = false
				break
			}
			items[i] = sl
		}
		if !valid {
			for _, gIdx := range grp {
				pos := offset + gIdx
				if pos >= 0 && pos < len(slots) {
					slots[pos] = integrations.ShapeBucketSlot{Class: integrations.ShapeBucketSlotUnsafe}
				}
			}
			continue
		}
		sort.Slice(items, func(i, j int) bool {
			if items[i].IsNullOrAbsent != items[j].IsNullOrAbsent {
				return !items[i].IsNullOrAbsent
			}
			if items[i].Class != items[j].Class {
				return items[i].Class < items[j].Class
			}
			return strings.ToLower(strings.TrimSpace(items[i].Value)) < strings.ToLower(strings.TrimSpace(items[j].Value))
		})
		for i, gIdx := range grp {
			slots[offset+gIdx] = items[i]
		}
	}
}

// mysqlShapeBucketKeyForLive builds the canonical, value-free, pointer-free
// shape key for a live MySQL COM_QUERY or COM_STMT_EXECUTE request.
func mysqlShapeBucketKeyForLive(
	req mysql.Request,
	liveSQL string,
	liveParams int,
	hasUserNoise bool,
	hasRedaction bool,
) (string, bool) {
	if req.Header == nil || hasUserNoise {
		return "", false
	}
	suffix := ""
	if hasRedaction {
		suffix = "|r1"
	}
	switch req.Header.Type {
	case comQuery:
		qp, _ := req.Message.(*mysql.QueryPacket)
		if qp == nil || len(qp.Parameters) > 0 {
			return "", false
		}
		sqlText := liveSQL
		if sqlText == "" {
			sqlText = qp.Query
		}
		if id := sqlStatementIdentity(sqlText); id != "" {
			sqlText = id
		}
		shape := extractQueryShape(sqlText)
		if shape == nil || !shape.ok {
			return "", false
		}
		return "q:" + foldKey(shape.template) + "#" + strconv.Itoa(len(shape.literals)) + suffix, true
	case comStmtExecute:
		ep, _ := req.Message.(*mysql.StmtExecutePacket)
		if ep == nil || liveSQL == "" {
			return "", false
		}
		paramCount := liveParams
		if paramCount < 0 {
			paramCount = len(ep.Parameters)
		}
		if paramCount > len(ep.Parameters) {
			return "", false
		}
		id := sqlStatementIdentity(liveSQL)
		if id == "" {
			id = fastSQLStatementIdentity(liveSQL)
		}
		if maskSQLLiterals(id) != id {
			shape := extractQueryShape(id)
			if shape == nil || !shape.ok {
				return "", false
			}
			return "e:" + foldKey(shape.template) + "#" + strconv.Itoa(paramCount) + ":" + strconv.Itoa(len(shape.literals)) + suffix, true
		}
		return "e:" + foldKey(id) + "#" + strconv.Itoa(paramCount) + suffix, true
	default:
		return "", false
	}
}

func mysqlShapeBucketLoginHash(dbName, userName string) uint64 {
	db := strings.ToLower(strings.TrimSpace(dbName))
	user := strings.TrimSpace(userName)
	if db == "" && user == "" {
		return 0
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(db))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(user))
	return h.Sum64()
}

func mysqlFormatRawBinary16UUID(b []byte) string {
	var buf [36]byte
	hex.Encode(buf[0:8], b[0:4])
	buf[8] = '-'
	hex.Encode(buf[9:13], b[4:6])
	buf[13] = '-'
	hex.Encode(buf[14:18], b[6:8])
	buf[18] = '-'
	hex.Encode(buf[19:23], b[8:10])
	buf[23] = '-'
	hex.Encode(buf[24:36], b[10:16])
	return string(buf[:])
}

func mysqlResponseEchoesValue(m *models.Mock, needle string) bool {
	if m == nil || needle == "" || len(needle) < 8 || m.HasSpilledResponse() {
		return false
	}
	needleFold := strings.ToLower(strings.TrimSpace(needle))
	if needleFold == "" {
		return false
	}
	containsFold := func(haystack string) bool {
		if len(haystack) < len(needleFold) {
			return false
		}
		return strings.Contains(strings.ToLower(haystack), needleFold)
	}
	for i := range m.Spec.MySQLResponses {
		resp := &m.Spec.MySQLResponses[i]
		if resp.Payload != "" && containsFold(resp.Payload) {
			return true
		}
		switch msg := resp.Message.(type) {
		case *mysql.OKPacket:
			if msg != nil && msg.Info != "" && containsFold(msg.Info) {
				return true
			}
		case mysql.OKPacket:
			if msg.Info != "" && containsFold(msg.Info) {
				return true
			}
		case *mysql.TextResultSet:
			if msg == nil {
				continue
			}
			for _, row := range msg.Rows {
				if row == nil {
					continue
				}
				for _, ce := range row.Values {
					if s, ok := ce.Value.(string); ok && containsFold(s) {
						return true
					}
					if b, ok := ce.Value.([]byte); ok && containsFold(string(b)) {
						return true
					}
				}
			}
		case *mysql.BinaryProtocolResultSet:
			if msg == nil {
				continue
			}
			for _, row := range msg.Rows {
				if row == nil {
					continue
				}
				for _, ce := range row.Values {
					if s, ok := ce.Value.(string); ok && containsFold(s) {
						return true
					}
					if b, ok := ce.Value.([]byte); ok && containsFold(string(b)) {
						return true
					}
				}
			}
		}
	}
	return false
}

func mysqlSlotValueIsListOrCompound(v string) bool {
	t := strings.TrimSpace(v)
	if len(t) < 2 {
		return false
	}
	if (t[0] == '{' && t[len(t)-1] == '}') || (t[0] == '[' && t[len(t)-1] == ']') {
		return true
	}
	return false
}

func mysqlLooksLikePrefixedSessionToken(v string) bool {
	t := strings.TrimSpace(v)
	if len(t) < 12 {
		return false
	}
	sep := strings.IndexAny(t, "_-:")
	if sep < 2 || sep > 12 || sep >= len(t)-8 {
		return false
	}
	prefix := strings.ToLower(t[:sep])
	switch prefix {
	case "sess", "session", "tok", "token", "req", "trace", "corr", "nonce", "csrf", "run", "job":
	default:
		return false
	}
	rest := t[sep+1:]
	if looksLikeMySQLUUID36(rest) || dynamicval.IsUUID(rest) || dynamicval.IsUUIDNoDash(rest) {
		return true
	}
	hasDigit := false
	hasAlpha := false
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if c >= '0' && c <= '9' {
			hasDigit = true
		} else if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			hasAlpha = true
		} else if c != '-' && c != '_' && c != ':' {
			return false
		}
	}
	return hasDigit && hasAlpha
}

func mysqlIsLikelyEpochDigits(s string) bool {
	t := strings.TrimSpace(s)
	n := len(t)
	if n != 10 && n != 13 && n != 16 && n != 19 {
		return false
	}
	for i := 0; i < n; i++ {
		if t[i] < '0' || t[i] > '9' {
			return false
		}
	}
	return (t[0] == '1' && t[1] >= '5') || (t[0] == '2' && t[1] == '0')
}

// classifyMySQLShapeBucketSlot classifies one MySQL SQL literal or prepared
// parameter into integrations.ShapeBucketSlot, matching MySQL outside-matching
// rules across reads, writes, dates, UUIDs, and data-carrying answers.
//
// In doubt, a slot is marked ShapeBucketSlotUnsafe so the index is never
// stricter than the real MySQL matcher.
func classifyMySQLShapeBucketSlot(
	sqlText string,
	isExec bool,
	slotIdx int,
	colName string,
	role mysqlOutsideSlotRole,
	hasRowKey bool,
	isWrite bool,
	isInsert bool,
	hasClockSlot bool,
	hasClockAnchor bool,
	hasUUIDSlot bool,
	isLive bool,
	answerHasData bool,
	answerEchoesSlot bool,
	markedNoise bool,
	isNull bool,
	isTimeType bool,
	rawVal string,
	scope mysqlShapeBucketScope,
) integrations.ShapeBucketSlot {
	slot := integrations.ShapeBucketSlot{
		FieldName:       colName,
		Value:           rawVal,
		Class:           integrations.ShapeBucketSlotPlain,
		IsNullOrAbsent:  isNull,
		CaseInsensitive: true,
		TrimBlank:       true,
	}
	if markedNoise {
		slot.Class = integrations.ShapeBucketSlotUnsafe
		return slot
	}
	if isNull {
		slot.Value = ""
		slot.Class = integrations.ShapeBucketSlotPlain
		return slot
	}
	trimmed := strings.TrimSpace(rawVal)
	if isAutoLearnRedactedPlaceholder(trimmed) {
		slot.Class = integrations.ShapeBucketSlotUnsafe
		return slot
	}
	if isTimeType || mysqlValueLooksLikeClockDateOrTime(trimmed) || mysqlIsLikelyEpochDigits(trimmed) {
		slot.Class = integrations.ShapeBucketSlotDate
		return slot
	}
	// JSON objects/arrays may match under list-order equivalence.
	if mysqlSlotValueIsListOrCompound(trimmed) {
		slot.Class = integrations.ShapeBucketSlotUnsafe
		return slot
	}
	// Non-equality WHERE filters (e.g. qty >= 5 beside WHERE id = 301) are
	// allowed to drift in MySQL's outside matcher when the row key fits.
	if role == mysqlSlotRoleFilter && hasRowKey {
		slot.Class = integrations.ShapeBucketSlotUnsafe
		return slot
	}
	// UUIDs (36-char string or 16-byte binary): always report
	// ShapeBucketSlotUUID so integrations.ShapeBucketIndex enforces view-level
	// UUID safety (reads/echoing/open-data safe; bare-OK/gap-data cursor) AND
	// hashes recorded UUIDs so a recorded UUID narrows to its own row first.
	if looksLikeMySQLUUID36(trimmed) || looksLikeMySQLRawBinary16(rawVal) {
		if scope.atAppStart && !isWrite {
			// App-start reads carrying a boot-generated UUID must never be
			// refused by ShapeBucketIndex (matches unindexed / baseline).
			slot.Class = integrations.ShapeBucketSlotUnsafe
			return slot
		}
		if looksLikeMySQLRawBinary16(rawVal) {
			slot.Value = mysqlFormatRawBinary16UUID([]byte(rawVal))
		}
		slot.Class = integrations.ShapeBucketSlotUUID
		return slot
	}
	// Calendar-unit integers (YEAR/MONTH/DAY/QUARTER/WEEK/weekday predicates)
	// stay ShapeBucketSlotPlain so ShapeBucketIndex marks them posUnsafe via
	// SafeDifferentBucketKey while keeping posPreferNumber hashes on reads
	// (exact value tried first) and posExactOnly hashes on writes (absent
	// weekday writes refused in O(1) via ProbeSlotValuePresence).
	// English weekday names on reads stay Unsafe; writes stay Plain.
	if !isWrite && isMySQLWeekdayName(trimmed) {
		slot.Class = integrations.ShapeBucketSlotUnsafe
		return slot
	}
	// Data-bearing writes (LastInsertID > 0) allow differing non-row-key
	// plain ints in outside_pause_guard (e.g. qty/counter/code/id); keep
	// 12-char hex identifiers, order-N IDs, and non-int scalars indexed so
	// never-recorded data-bearing ID writes refuse in O(log N) in both gap
	// and open states. Only checked on recordings (!isLive) so plain-OK writes
	// remain SAFE on the live side.
	if !isLive && isWrite && answerHasData && isMySQLPlainNonDateInt(trimmed) &&
		len(trimmed) < 12 &&
		((!scope.inOpenTest && (isInsert || role != mysqlSlotRoleRowKey)) ||
			(scope.inOpenTest && role != mysqlSlotRoleRowKey)) {
		slot.Class = integrations.ShapeBucketSlotUnsafe
		return slot
	}
	// Bare-OK heartbeat / lock-renewal writes whose non-row-key column is
	// admitted by the shared lock-owner admit list (e.g. SET locked_by=...)
	// must stay Unsafe so the index does not fast-reject a new pod/container
	// name before the sliding window checks the admit list on the real pair.
	if isWrite && !answerHasData && !hasUUIDSlot && colName != "" && role != mysqlSlotRoleRowKey {
		tbl := mysqlSQLPrimaryTableName(sqlText)
		qField := mysqlQualifyTableCol(tbl, colName)
		if dynamicval.AdmitBareReceiptWriteDiffWithOptions(qField, "pod-5c8d7f9b4-m7n2p", "pod-7d9f6c5b8-x2k4q", dynamicval.Options{FieldName: qField}) {
			slot.Class = integrations.ShapeBucketSlotUnsafe
			return slot
		}
	}
	// Heartbeat counters beside a clock slot (UPDATE ... SET seen_at=..., seq=17
	// WHERE worker='w1' or INSERT heartbeat with a separate anchor slot) are
	// allowed to vary ONLY when the column explicitly names a counter/sequence,
	// no UUID slot is present (a 3rd changed number beside UUID+date is refused),
	// and it is not a row-key column.
	if isWrite && hasClockSlot && !hasUUIDSlot && isMySQLPlainNonDateInt(trimmed) &&
		role != mysqlSlotRoleRowKey && !isMySQLRowKeyColumnName(colName) &&
		isMySQLHeartbeatCounterColumnName(colName) &&
		((!isInsert && hasRowKey) || (isInsert && hasClockAnchor)) {
		slot.Class = integrations.ShapeBucketSlotUnsafe
		return slot
	}
	// App-start renamed-worker heartbeat UPDATE (WHERE worker = 'w2' beside a
	// clock slot) is allowed once at app start. Never apply to lock/job
	// identity columns (e.g. shedlock WHERE name = 'job9'): another lock name
	// must be refused in every state including app start.
	if scope.atAppStart && !scope.inOpenTest && isWrite && !isInsert && hasRowKey && hasClockSlot && role == mysqlSlotRoleRowKey &&
		isMySQLWorkerIdentityColName(colName) {
		slot.Class = integrations.ShapeBucketSlotUnsafe
		return slot
	}
	// Measured values, counters, structured app-minted tokens, and prefixed
	// session tokens on bare-OK writes are unsafe to split buckets on.
	if dynamicval.IsMeasuredEqualValue(colName, trimmed) ||
		dynamicval.IsULID(trimmed) || dynamicval.IsKSUID(trimmed) ||
		dynamicval.IsHighEntropyOpaqueToken(trimmed) || dynamicval.IsBase64Token(trimmed) {
		slot.Class = integrations.ShapeBucketSlotUnsafe
		return slot
	}
	if !answerEchoesSlot && mysqlLooksLikePrefixedSessionToken(trimmed) {
		slot.Class = integrations.ShapeBucketSlotUnsafe
		return slot
	}
	return slot
}

func mysqlExtractParamSlotRaw(v any) (raw string, isNull bool, isTime bool, ok bool) {
	if v == nil {
		return "", true, false, true
	}
	switch x := v.(type) {
	case time.Time:
		if x.IsZero() {
			return "", true, false, true
		}
		return x.Format(time.RFC3339Nano), false, true, true
	case *time.Time:
		if x == nil || x.IsZero() {
			return "", true, false, true
		}
		return x.Format(time.RFC3339Nano), false, true, true
	case []byte:
		if len(x) == 16 && looksLikeMySQLRawBinary16(string(x)) {
			return string(x), false, false, true
		}
		return string(x), false, false, true
	}
	s, ok := rawMySQLParamScalarText(v)
	if !ok {
		return "", false, false, false
	}
	return s, false, false, true
}

func mysqlSlotsHaveClock(rawVals []string, isTimes []bool) (hasClock bool, nonClockCount int, hasUUID bool) {
	for i, rv := range rawVals {
		if (i < len(isTimes) && isTimes[i]) || mysqlValueLooksLikeClockDateOrTime(rv) || mysqlIsLikelyEpochDigits(rv) {
			hasClock = true
		} else if looksLikeMySQLUUID36(rv) || looksLikeMySQLRawBinary16(rv) {
			hasUUID = true
		} else if rv != "" {
			nonClockCount++
		}
	}
	return hasClock, nonClockCount, hasUUID
}

// mysqlMockHasRequestMaskOrNoise reports whether m carries request-side noise
// or masking (ReqBodyNoise, request-targeted Noise paths, redacted request
// places, or mocknoise.HasMaskedRequestValues). Recordings carrying only a bare
// keployPII stamp or response-only Noise/keployPIIFields return false so fast
// paths stay enabled.
func mysqlMockHasRequestMaskOrNoise(m *models.Mock) bool {
	if m == nil {
		return false
	}
	if len(m.Spec.ReqBodyNoise) > 0 {
		return true
	}
	if len(m.Noise) > 0 {
		for _, n := range m.Noise {
			ln := strings.ToLower(strings.TrimSpace(n))
			if ln == "body" || ln == "query" || ln == "body.query" || ln == "request.body" ||
				strings.HasPrefix(ln, "body.query.") || strings.HasPrefix(ln, "query.literals.") ||
				strings.HasPrefix(ln, "body.params.") || strings.HasPrefix(ln, "params.") ||
				strings.HasPrefix(ln, "body.parameters.") || strings.HasPrefix(ln, "parameters.") {
				return true
			}
		}
		if placesOf(m).redactsAny() {
			return true
		}
	}
	return mocknoise.HasMaskedRequestValues(m)
}

func mysqlRequestNoiseChecker(m *models.Mock) *util.NoiseChecker {
	if m == nil || len(m.Noise) == 0 || !mysqlMockHasRequestMaskOrNoise(m) {
		return nil
	}
	return util.NewNoiseChecker(m.Noise)
}

func mysqlPlaceRedactsSlot(p redactedPlaces, isQuery bool, slotIdx int) bool {
	if p.statement || p.whole {
		return true
	}
	if isQuery {
		return p.literals != nil && p.literals[slotIdx]
	}
	return p.everyParam || (p.params != nil && p.params[slotIdx])
}

// mysqlExtractExactNoiseLiteral decodes either a plain unanchored literal or
// an anchored exact regex of the form ^<regexp.QuoteMeta(lit)>$ (written by
// secret.MaskPIIMock / appendPIIMockNoise) back to lit, also reporting whether
// pat used the anchored ^...$ form. Any unescaped regex metacharacter,
// half-anchored pattern, or non-QuoteMeta escape (such as \d, \s, \w) returns
// ("", false, false) so unverified recordings fail closed when keployPIINoise
// proof is absent.
func mysqlExtractExactNoiseLiteral(pat string) (lit string, anchored bool, ok bool) {
	pat = strings.TrimSpace(pat)
	if pat == "" {
		return "", false, false
	}
	if strings.HasPrefix(pat, "^") && strings.HasSuffix(pat, "$") {
		if len(pat) < 3 {
			return "", false, false
		}
		bs := 0
		for i := len(pat) - 2; i >= 1 && pat[i] == '\\'; i-- {
			bs++
		}
		if bs%2 == 1 {
			return "", false, false
		}
		inner := pat[1 : len(pat)-1]
		var b strings.Builder
		b.Grow(len(inner))
		for i := 0; i < len(inner); i++ {
			c := inner[i]
			if c == '\\' {
				if i+1 >= len(inner) {
					return "", false, false
				}
				next := inner[i+1]
				if !isMySQLQuoteMetaByte(next) {
					return "", false, false
				}
				b.WriteByte(next)
				i++
				continue
			}
			if isMySQLQuoteMetaByte(c) {
				return "", false, false
			}
			b.WriteByte(c)
		}
		if b.Len() == 0 {
			return "", false, false
		}
		return b.String(), true, true
	}
	if strings.HasPrefix(pat, "^") || strings.HasSuffix(pat, "$") ||
		strings.ContainsAny(pat, "[]()*+?\\|{}") {
		return "", false, false
	}
	return pat, false, true
}

func isMySQLQuoteMetaByte(c byte) bool {
	switch c {
	case '\\', '.', '+', '*', '?', '(', ')', '|', '[', ']', '{', '}', '^', '$':
		return true
	}
	return false
}

// mysqlMockRequestContainsExactNoiseLiteral reports whether lit literally
// appears in m's recorded MySQL request metadata, query text, or parameter
// values.
func mysqlMockRequestContainsExactNoiseLiteral(m *models.Mock, lit string) bool {
	if m == nil || lit == "" {
		return false
	}
	valHas := func(v any) bool {
		switch x := v.(type) {
		case string:
			return strings.Contains(x, lit)
		case []byte:
			return strings.Contains(string(x), lit)
		default:
			return false
		}
	}
	for i := range m.Spec.MySQLRequests {
		req := &m.Spec.MySQLRequests[i]
		for _, mv := range req.Meta {
			if strings.Contains(mv, lit) {
				return true
			}
		}
		switch msg := req.Message.(type) {
		case *mysql.QueryPacket:
			if msg != nil {
				if strings.Contains(msg.Query, lit) {
					return true
				}
				for _, p := range msg.Parameters {
					if valHas(p.Value) {
						return true
					}
				}
			}
		case *mysql.StmtPreparePacket:
			if msg != nil && strings.Contains(msg.Query, lit) {
				return true
			}
		case *mysql.StmtExecutePacket:
			if msg != nil {
				for _, p := range msg.Parameters {
					if valHas(p.Value) {
						return true
					}
				}
			}
		}
	}
	return false
}

// mysqlMockResponseContainsExactNoiseLiteral reports whether lit literally
// appears in m's recorded MySQL response payload or result-set row values.
func mysqlMockResponseContainsExactNoiseLiteral(m *models.Mock, lit string) bool {
	if m == nil || lit == "" {
		return false
	}
	valHas := func(v any) bool {
		switch x := v.(type) {
		case string:
			return strings.Contains(x, lit)
		case []byte:
			return strings.Contains(string(x), lit)
		default:
			return false
		}
	}
	for i := range m.Spec.MySQLResponses {
		resp := &m.Spec.MySQLResponses[i]
		if resp.Payload != "" && strings.Contains(resp.Payload, lit) {
			return true
		}
		switch msg := resp.Message.(type) {
		case *mysql.TextResultSet:
			if msg != nil {
				for _, row := range msg.Rows {
					if row == nil {
						continue
					}
					for _, cv := range row.Values {
						if valHas(cv.Value) {
							return true
						}
					}
				}
			}
		case *mysql.BinaryProtocolResultSet:
			if msg != nil {
				for _, row := range msg.Rows {
					if row == nil {
						continue
					}
					for _, cv := range row.Values {
						if valHas(cv.Value) {
							return true
						}
					}
				}
			}
		}
	}
	return false
}

// mysqlMockRequestHasFieldOrCol reports whether m's recorded MySQL request SQL
// binds or compares a column matching name, or embeds a JSON key named name
// inside its request literal/parameter values. Used to prevent answer-only
// literal proofs from covering a PII field that is actually carried in the
// request (e.g. a secret-only Mock.Noise entry on password_hash when email is
// also a request column).
func mysqlMockRequestHasFieldOrCol(m *models.Mock, name string) bool {
	if m == nil {
		return false
	}
	want := strings.ToLower(strings.TrimSpace(name))
	if want == "" {
		return false
	}
	jsonNeedle := `"` + want + `"`
	checkText := func(v any) bool {
		switch x := v.(type) {
		case string:
			return strings.Contains(strings.ToLower(x), jsonNeedle)
		case []byte:
			return strings.Contains(strings.ToLower(string(x)), jsonNeedle)
		default:
			return false
		}
	}
	for i := range m.Spec.MySQLRequests {
		req := &m.Spec.MySQLRequests[i]
		sqlText := ""
		switch msg := req.Message.(type) {
		case *mysql.QueryPacket:
			if msg != nil {
				sqlText = msg.Query
				for _, p := range msg.Parameters {
					if checkText(p.Value) {
						return true
					}
				}
			}
		case *mysql.StmtPreparePacket:
			if msg != nil {
				sqlText = msg.Query
			}
		case *mysql.StmtExecutePacket:
			if msg != nil {
				sqlText = req.StoredQuery()
				for _, p := range msg.Parameters {
					if checkText(p.Value) {
						return true
					}
				}
			}
		}
		if sqlText != "" {
			if strings.Contains(strings.ToLower(sqlText), jsonNeedle) {
				return true
			}
			fnames := extractSQLValueFieldNames(sqlText)
			for _, c := range fnames.paramCols {
				if strings.EqualFold(strings.TrimSpace(c), want) {
					return true
				}
			}
			for _, c := range fnames.litCols {
				if strings.EqualFold(strings.TrimSpace(c), want) {
					return true
				}
			}
		}
	}
	return false
}

// mysqlNoisePatternMatchesPIIKind reports whether a literal (plain or anchored
// ^QuoteMeta$) Mock.Noise pattern plausibly represents a masked value of the
// given keployPIIFields kind. Non-literal regex patterns or unknown kinds
// return false so unverified recordings fail closed when keployPIINoise proof
// is absent.
func mysqlNoisePatternMatchesPIIKind(kind, pat string) bool {
	lit, _, ok := mysqlExtractExactNoiseLiteral(pat)
	if !ok {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "email", "mail", "e-mail":
		if strings.ContainsAny(lit, " \t\r\n") {
			return false
		}
		at := strings.IndexByte(lit, '@')
		return at > 0 && at < len(lit)-1 && strings.IndexByte(lit[at+1:], '.') > 0
	case "phone", "tel", "mobile":
		digits := 0
		for i := 0; i < len(lit); i++ {
			if lit[i] >= '0' && lit[i] <= '9' {
				digits++
			}
		}
		return digits >= 7
	case "ssn":
		digits := 0
		for i := 0; i < len(lit); i++ {
			if lit[i] >= '0' && lit[i] <= '9' {
				digits++
			}
		}
		return digits == 9
	case "ip", "ipv4", "ipv6":
		return strings.Count(lit, ".") == 3 || strings.Count(lit, ":") >= 2
	case "card", "credit_card", "cc", "pan":
		digits := 0
		for i := 0; i < len(lit); i++ {
			if lit[i] >= '0' && lit[i] <= '9' {
				digits++
			}
		}
		return digits >= 12 && digits <= 19
	default:
		return false
	}
}

type mysqlPIIFieldEntry struct {
	kind string
	col  string
}

// mysqlPIIFieldsCoverage parses a raw keployPIIFields header and reports the
// declared PII kind + leaf column/field name alongside whether the header is
// truncated ("and more", "...", "a field"), empty/unparseable, or lists any
// entry without a concrete field path. MySQL's recorder does not emit
// side-prefixed response labels, so entries like "email: response.email" stay
// treated as possible request fields.
func mysqlPIIFieldsCoverage(raw string) (reqEntries []mysqlPIIFieldEntry, truncated bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, true
	}
	lowerRaw := strings.ToLower(raw)
	if strings.Contains(lowerRaw, "and more") || strings.Contains(lowerRaw, "...") || strings.Contains(raw, "\u2026") {
		return nil, true
	}
	for _, part := range strings.Split(raw, ",") {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		lEntry := strings.ToLower(entry)
		if lEntry == "a field" || strings.HasPrefix(lEntry, "and ") || strings.Contains(lEntry, "...") || strings.Contains(entry, "\u2026") {
			return nil, true
		}
		idx := strings.IndexByte(entry, ':')
		if idx <= 0 {
			return nil, true
		}
		kindPart := strings.ToLower(strings.TrimSpace(entry[:idx]))
		pathPart := strings.TrimSpace(entry[idx+1:])
		lp := strings.ToLower(pathPart)
		if kindPart == "" || lp == "" || lp == "a field" || lp == "unknown" || strings.HasSuffix(lp, ".") || strings.ContainsAny(lp, "*?[]") {
			return nil, true
		}
		switch lp {
		case "request", "req", "response", "resp", "body", "query", "sql", "mysql", "mysql.query", "mysql.body", "mysql.param", "mysql.params", "mysql.parameters", "request.body", "request.query":
			return nil, true
		}
		colLeaf := lp
		if dot := strings.LastIndexByte(colLeaf, '.'); dot >= 0 {
			colLeaf = colLeaf[dot+1:]
		}
		reqEntries = append(reqEntries, mysqlPIIFieldEntry{kind: kindPart, col: colLeaf})
	}
	return reqEntries, false
}

// mysqlPIIKindsCoveredByNoise reports whether every PII entry in reqEntries is
// covered per-place by a distinct literal pattern in noisePatterns:
//   - Either the pattern directly matches the declared PII kind format (e.g.
//     anchored or plain fake email for kind "email"), OR
//   - For an answer-only anchored ^<QuoteMeta>$ literal emitted without
//     keployPIINoise (e.g. one3kana- PIISTAMP=answer), the literal stands
//     verbatim in m's MySQL response, does NOT stand in m's request, and NO
//     request column/JSON field carries the listed PII column or kind name.
//
// A request-side redacted secret (e.g. password_hash) can never count as proof
// that another PII place (e.g. email) is covered.
func mysqlPIIKindsCoveredByNoise(m *models.Mock, reqEntries []mysqlPIIFieldEntry, noisePatterns []string) bool {
	if len(reqEntries) == 0 {
		return true
	}
	if len(noisePatterns) < len(reqEntries) {
		return false
	}
	used := make([]bool, len(noisePatterns))
	for _, entry := range reqEntries {
		matched := false
		for i, pat := range noisePatterns {
			if used[i] {
				continue
			}
			if mysqlNoisePatternMatchesPIIKind(entry.kind, pat) {
				used[i] = true
				matched = true
				break
			}
			if lit, anchored, ok := mysqlExtractExactNoiseLiteral(pat); ok && anchored &&
				mysqlMockResponseContainsExactNoiseLiteral(m, lit) &&
				!mysqlMockRequestContainsExactNoiseLiteral(m, lit) &&
				!mysqlMockRequestHasFieldOrCol(m, entry.col) &&
				!mysqlMockRequestHasFieldOrCol(m, entry.kind) {
				used[i] = true
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// mysqlMockAllowsPerSlotNoiseIndexing reports whether m carries explicit,
// proven value-level Mock.Noise patterns (no whole-query/statement redaction,
// no ReqBodyNoise, no blanked/overflow stamp, no truncated keployPIIFields,
// no mixed keployRedaction+PII without keployPIINoise, and no partial
// Mock.Noise without keployPIINoise covering all PII-masked request places) so
// individual masked non-UUID slots (e.g. password_hash or JSON email) can be
// marked Unsafe while unmasked sibling identity slots (customer/id) remain
// O(1)-indexed.
func mysqlMockAllowsPerSlotNoiseIndexing(m *models.Mock) bool {
	if m == nil || len(m.Noise) == 0 || len(m.Spec.ReqBodyNoise) > 0 {
		return false
	}
	md := m.Spec.Metadata
	hasPIINoiseProof := false
	hasRedaction := false
	if len(md) > 0 {
		if strings.EqualFold(strings.TrimSpace(md[mocknoise.PIIMetadataKey]), mocknoise.PIIBlankedStamp) {
			return false
		}
		if strings.Contains(md["keployPIIUnmasked"], "number-too-large-dropped") {
			return false
		}
		hasPIINoiseProof = strings.TrimSpace(md[mocknoise.PIINoiseMetadataKey]) != ""
		redVal := strings.TrimSpace(md[mocknoise.RedactionMetadataKey])
		hasRedaction = redVal != "" && !strings.EqualFold(redVal, "none")
	}
	nonEmptyNoise := make([]string, 0, len(m.Noise))
	for _, n := range m.Noise {
		tn := strings.TrimSpace(n)
		if tn == "" {
			continue
		}
		ln := strings.ToLower(tn)
		if ln == "body" || ln == "query" || ln == "body.query" || ln == "request.body" ||
			strings.HasPrefix(ln, "body.query.") || strings.HasPrefix(ln, "query.literals.") ||
			strings.HasPrefix(ln, "body.params.") || strings.HasPrefix(ln, "params.") ||
			strings.HasPrefix(ln, "body.parameters.") || strings.HasPrefix(ln, "parameters.") {
			return false
		}
		nonEmptyNoise = append(nonEmptyNoise, tn)
	}
	if len(nonEmptyNoise) == 0 {
		return false
	}
	hasPIIMasked := models.MockHasPIIMaskedValues(m)
	// Secret redaction (keployRedaction) never populates keployPIINoise; fail
	// closed whenever redaction competes with PII masking or masks request
	// values (answer-only redaction with HasMaskedRequestValues==false stays fast).
	if hasRedaction && (hasPIIMasked || mocknoise.HasMaskedRequestValues(m)) {
		return false
	}
	if !hasPIINoiseProof {
		rawPIIFields := ""
		if len(md) > 0 {
			rawPIIFields = strings.TrimSpace(md[mocknoise.PIIFieldsMetadataKey])
		}
		if hasPIIMasked {
			reqKinds, truncated := mysqlPIIFieldsCoverage(rawPIIFields)
			if truncated {
				return false
			}
			if !mysqlPIIKindsCoveredByNoise(m, reqKinds, nonEmptyNoise) {
				return false
			}
		} else if rawPIIFields != "" {
			if _, truncated := mysqlPIIFieldsCoverage(rawPIIFields); truncated {
				return false
			}
		}
	}
	p := placesOf(m)
	return !p.whole && !p.statement && !p.everyParam
}

// extractMySQLShapeBucketRec extracts ShapeBucketExtracted for one recorded
// MySQL mock (COM_QUERY or COM_STMT_EXECUTE) for integrations.ShapeBucketIndex.
func extractMySQLShapeBucketRec(m *models.Mock, scope mysqlShapeBucketScope) integrations.ShapeBucketExtracted {
	return extractMySQLShapeBucketRecOpts(m, scope, false)
}

func extractMySQLShapeBucketRecOpts(m *models.Mock, scope mysqlShapeBucketScope, extractMarkedReadSlots bool) integrations.ShapeBucketExtracted {
	if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) == 0 {
		return integrations.ShapeBucketExtracted{Undecided: true}
	}
	recDB, recUser := mysqlRecordedDBAndUser(m)
	loginHash := mysqlShapeBucketLoginHash(recDB, recUser)
	if m.HasSpilledResponse() {
		return integrations.ShapeBucketExtracted{
			AnswerHasData: true,
			LoginHash:     loginHash,
			Undecided:     true,
		}
	}
	var pRed redactedPlaces
	if len(m.Noise) > 0 {
		pRed = placesOf(m)
	}
	allowPerSlotNoise := mysqlMockAllowsPerSlotNoiseIndexing(m)
	if !extractMarkedReadSlots && !allowPerSlotNoise && (pRed.redactsAny() || mocknoise.HasMaskedRequestValues(m)) {
		return integrations.ShapeBucketExtracted{LoginHash: loginHash, Undecided: true}
	}
	req := m.Spec.MySQLRequests[0]
	if req.Header == nil {
		return integrations.ShapeBucketExtracted{LoginHash: loginHash, Undecided: true}
	}
	isWrite := models.ClassifyOutsideCall(m) == models.OutsideCallWrite
	answerHasData := !isWrite || !mysqlMockIsPlainOKNoData(m)

	var flags integrations.ShapeBucketRecFlags
	if answerHasData {
		flags |= integrations.ShapeBucketRecHasData
	}
	if m.TestModeInfo.Lifetime == models.LifetimeSession || m.Spec.Metadata["type"] == "config" {
		flags |= integrations.ShapeBucketRecConfig
	}
	if !m.TestModeInfo.IsFiltered {
		flags |= integrations.ShapeBucketRecOutside
	}

	// For reads, any individual recording carrying request-body or request-slot
	// noise stays Undecided in ShapeBucketIndex so a few noise-marked reads
	// cost only those few extra looks without disabling the index or creating
	// variable arity for the remaining unmarked cohort.
	if !extractMarkedReadSlots && !isWrite && len(m.Spec.ReqBodyNoise) > 0 {
		return integrations.ShapeBucketExtracted{
			AnswerHasData: answerHasData,
			LoginHash:     loginHash,
			Flags:         flags,
			Undecided:     true,
		}
	}

	// Whole-query noise (and request-slot noise on reads when building the
	// index) disables safe slot bucketing for this individual recording only.
	for _, n := range m.Noise {
		ln := strings.ToLower(strings.TrimSpace(n))
		if ln == "body" || ln == "query" || ln == "body.query" || ln == "request.body" ||
			(!extractMarkedReadSlots && !isWrite && (strings.HasPrefix(ln, "body.query.") || strings.HasPrefix(ln, "query.literals.") ||
				strings.HasPrefix(ln, "body.params.") || strings.HasPrefix(ln, "params.") ||
				strings.HasPrefix(ln, "body.parameters.") || strings.HasPrefix(ln, "parameters."))) {
			return integrations.ShapeBucketExtracted{
				AnswerHasData: answerHasData,
				LoginHash:     loginHash,
				Flags:         flags,
				Undecided:     true,
			}
		}
	}

	switch req.Header.Type {
	case comQuery:
		qp, _ := req.Message.(*mysql.QueryPacket)
		if qp == nil || len(qp.Parameters) > 0 {
			return integrations.ShapeBucketExtracted{AnswerHasData: answerHasData, LoginHash: loginHash, Flags: flags, Undecided: true}
		}
		sqlText := qp.Query
		if id := sqlStatementIdentity(sqlText); id != "" {
			sqlText = id
		}
		shape := extractQueryShape(sqlText)
		if shape == nil || !shape.ok {
			return integrations.ShapeBucketExtracted{AnswerHasData: answerHasData, LoginHash: loginHash, Flags: flags, Undecided: true}
		}
		fnames := extractSQLValueFieldNames(sqlText)
		roles, hasRowKey, rolesOK := classifyMySQLOutsideSlotRoles(sqlText, false)
		trimmedSQL := strings.TrimSpace(sqlText)
		isInsert := hasLeadingKeywordFold(trimmedSQL, "INSERT") || hasLeadingKeywordFold(trimmedSQL, "REPLACE")

		rawVals := make([]string, len(shape.literals))
		isNulls := make([]bool, len(shape.literals))
		for k, lit := range shape.literals {
			if strings.EqualFold(strings.TrimSpace(lit), "NULL") {
				isNulls[k] = true
				continue
			}
			rawVals[k] = unquoteSQLLiteral(lit)
		}
		hasClock, nonClockCount, hasUUID := mysqlSlotsHaveClock(rawVals, nil)
		hasAnchor := nonClockCount >= 2
		slots := make([]integrations.ShapeBucketSlot, len(shape.literals))
		markedArr := make([]bool, len(shape.literals))
		for k := range shape.literals {
			colName := ""
			if k < len(fnames.litCols) {
				colName = fnames.litCols[k]
			}
			role := mysqlSlotRoleUnknown
			if rolesOK && k < len(roles) {
				role = roles[k]
			}
			rv := rawVals[k]
			ownMarked := mysqlPlaceRedactsSlot(pRed, true, k) || mysqlMockSlotMarkedNoiseWithVal(m, true, k, rv, rv)
			if !ownMarked && len(m.Noise) > 0 && mysqlSlotValueIsListOrCompound(strings.TrimSpace(rv)) {
				if nc := mysqlRequestNoiseChecker(m); nc != nil && nc.IsNoisyWithin(rv) {
					ownMarked = true
				}
			}
			if !extractMarkedReadSlots && ownMarked {
				isUUIDSlot := looksLikeMySQLUUID36(strings.TrimSpace(rv)) || looksLikeMySQLRawBinary16(rv)
				if isUUIDSlot || !allowPerSlotNoise {
					if isUUIDSlot || !isWrite || mysqlSlotValueIsListOrCompound(rv) {
						return integrations.ShapeBucketExtracted{AnswerHasData: answerHasData, LoginHash: loginHash, Flags: flags, Undecided: true}
					}
				}
			}
			marked := ownMarked ||
				(!integrations.IsLockNameField(colName) && !looksLikeMySQLUUID36(strings.TrimSpace(rv)) && !looksLikeMySQLRawBinary16(rv) && mysqlShapeNoiseCoversSlot(scope.shapeNoise, true, k))
			markedArr[k] = ownMarked
			echoes := false
			if isWrite && !isNulls[k] && mysqlSlotCanEchoID(rv) {
				needle := rv
				if looksLikeMySQLRawBinary16(rv) {
					needle = mysqlFormatRawBinary16UUID([]byte(rv))
				}
				echoes = mysqlResponseEchoesValue(m, needle)
				if echoes {
					answerHasData = true
					flags |= integrations.ShapeBucketRecHasData | integrations.ShapeBucketRecEchoesID
				}
			}
			slots[k] = classifyMySQLShapeBucketSlot(
				sqlText, false, k, colName, role, hasRowKey,
				isWrite, isInsert, hasClock, hasAnchor, hasUUID,
				false, answerHasData, echoes, marked, isNulls[k], false, rv, scope,
			)
		}
		canonicalizeMySQLInGroupSlots(slots, fnames.litInGroups, 0, isWrite)
		slots = appendMySQLCompoundJSONUUIDSlots(slots, rawVals, isNulls, markedArr, m, isWrite, false, scope, &answerHasData, &flags)
		return integrations.ShapeBucketExtracted{
			Slots:         slots,
			AnswerHasData: answerHasData,
			LoginHash:     loginHash,
			Flags:         flags,
		}

	case comStmtExecute:
		ep, _ := req.Message.(*mysql.StmtExecutePacket)
		if ep == nil {
			return integrations.ShapeBucketExtracted{AnswerHasData: answerHasData, LoginHash: loginHash, Flags: flags, Undecided: true}
		}
		sqlText := req.StoredQuery()
		if sqlText == "" {
			return integrations.ShapeBucketExtracted{AnswerHasData: answerHasData, LoginHash: loginHash, Flags: flags, Undecided: true}
		}
		fnames := extractSQLValueFieldNames(sqlText)
		roles, hasRowKey, rolesOK := classifyMySQLOutsideSlotRoles(sqlText, true)
		trimmedSQL := strings.TrimSpace(sqlText)
		isInsert := hasLeadingKeywordFold(trimmedSQL, "INSERT") || hasLeadingKeywordFold(trimmedSQL, "REPLACE")

		var litShape *queryShape
		var litRoles []mysqlOutsideSlotRole
		litHasRowKey, litRolesOK := false, false
		if id := sqlStatementIdentity(sqlText); id != "" && maskSQLLiterals(id) != id {
			if sh := extractQueryShape(id); sh != nil && sh.ok && len(sh.literals) > 0 {
				litShape = sh
				litRoles, litHasRowKey, litRolesOK = classifyMySQLOutsideSlotRoles(id, false)
			}
		}
		litN := 0
		if litShape != nil {
			litN = len(litShape.literals)
		}
		totalN := len(ep.Parameters) + litN
		rawVals := make([]string, totalN)
		isNulls := make([]bool, totalN)
		isTimes := make([]bool, totalN)
		for k, p := range ep.Parameters {
			rv, isN, isT, ok := mysqlExtractParamSlotRaw(p.Value)
			if !ok {
				return integrations.ShapeBucketExtracted{AnswerHasData: answerHasData, LoginHash: loginHash, Flags: flags, Undecided: true}
			}
			rawVals[k] = rv
			isNulls[k] = isN
			isTimes[k] = isT
		}
		for k := 0; k < litN; k++ {
			lit := litShape.literals[k]
			if strings.EqualFold(strings.TrimSpace(lit), "NULL") {
				isNulls[len(ep.Parameters)+k] = true
				continue
			}
			rawVals[len(ep.Parameters)+k] = unquoteSQLLiteral(lit)
		}
		hasClock, nonClockCount, hasUUID := mysqlSlotsHaveClock(rawVals, isTimes)
		hasAnchor := nonClockCount >= 2
		slots := make([]integrations.ShapeBucketSlot, totalN)
		markedArr := make([]bool, totalN)
		for k := range ep.Parameters {
			colName := ""
			if k < len(fnames.paramCols) {
				colName = fnames.paramCols[k]
			}
			role := mysqlSlotRoleUnknown
			if rolesOK && k < len(roles) {
				role = roles[k]
			}
			rv := rawVals[k]
			ownMarked := mysqlPlaceRedactsSlot(pRed, false, k) || mysqlMockSlotMarkedNoiseWithVal(m, false, k, rv, rv)
			if !ownMarked && len(m.Noise) > 0 && mysqlSlotValueIsListOrCompound(strings.TrimSpace(rv)) {
				if nc := mysqlRequestNoiseChecker(m); nc != nil && nc.IsNoisyWithin(rv) {
					ownMarked = true
				}
			}
			if !extractMarkedReadSlots && ownMarked {
				isUUIDSlot := looksLikeMySQLUUID36(strings.TrimSpace(rv)) || looksLikeMySQLRawBinary16(rv)
				if isUUIDSlot || !allowPerSlotNoise {
					if isUUIDSlot || !isWrite || mysqlSlotValueIsListOrCompound(rv) {
						return integrations.ShapeBucketExtracted{AnswerHasData: answerHasData, LoginHash: loginHash, Flags: flags, Undecided: true}
					}
				}
			}
			marked := ownMarked ||
				(!integrations.IsLockNameField(colName) && !looksLikeMySQLUUID36(strings.TrimSpace(rv)) && !looksLikeMySQLRawBinary16(rv) && mysqlShapeNoiseCoversSlot(scope.shapeNoise, false, k))
			markedArr[k] = ownMarked
			echoes := false
			if isWrite && !isNulls[k] && mysqlSlotCanEchoID(rv) {
				needle := rv
				if looksLikeMySQLRawBinary16(rv) {
					needle = mysqlFormatRawBinary16UUID([]byte(rv))
				}
				echoes = mysqlResponseEchoesValue(m, needle)
				if echoes {
					answerHasData = true
					flags |= integrations.ShapeBucketRecHasData | integrations.ShapeBucketRecEchoesID
				}
			}
			slots[k] = classifyMySQLShapeBucketSlot(
				sqlText, true, k, colName, role, hasRowKey,
				isWrite, isInsert, hasClock, hasAnchor, hasUUID,
				false, answerHasData, echoes, marked, isNulls[k], isTimes[k], rv, scope,
			)
		}
		for k := 0; k < litN; k++ {
			colName := ""
			if k < len(fnames.litCols) {
				colName = fnames.litCols[k]
			}
			role := mysqlSlotRoleUnknown
			if litRolesOK && k < len(litRoles) {
				role = litRoles[k]
			}
			idxPos := len(ep.Parameters) + k
			rv := rawVals[idxPos]
			ownMarked := mysqlPlaceRedactsSlot(pRed, true, k) || mysqlMockSlotMarkedNoiseWithVal(m, true, k, rv, rv)
			if !ownMarked && len(m.Noise) > 0 && mysqlSlotValueIsListOrCompound(strings.TrimSpace(rv)) {
				if nc := mysqlRequestNoiseChecker(m); nc != nil && nc.IsNoisyWithin(rv) {
					ownMarked = true
				}
			}
			if !extractMarkedReadSlots && ownMarked {
				isUUIDSlot := looksLikeMySQLUUID36(strings.TrimSpace(rv)) || looksLikeMySQLRawBinary16(rv)
				if isUUIDSlot || !allowPerSlotNoise {
					if isUUIDSlot || !isWrite || mysqlSlotValueIsListOrCompound(rv) {
						return integrations.ShapeBucketExtracted{AnswerHasData: answerHasData, LoginHash: loginHash, Flags: flags, Undecided: true}
					}
				}
			}
			marked := ownMarked ||
				(!integrations.IsLockNameField(colName) && !looksLikeMySQLUUID36(strings.TrimSpace(rv)) && !looksLikeMySQLRawBinary16(rv) && mysqlShapeNoiseCoversSlot(scope.shapeNoise, true, k))
			markedArr[idxPos] = ownMarked
			slots[idxPos] = classifyMySQLShapeBucketSlot(
				sqlText, false, k, colName, role, litHasRowKey,
				isWrite, isInsert, hasClock, hasAnchor, hasUUID,
				false, answerHasData, false, marked, isNulls[idxPos], false, rv, scope,
			)
		}
		canonicalizeMySQLInGroupSlots(slots, fnames.paramInGroups, 0, isWrite)
		canonicalizeMySQLInGroupSlots(slots, fnames.litInGroups, len(ep.Parameters), isWrite)
		slots = appendMySQLCompoundJSONUUIDSlots(slots, rawVals, isNulls, markedArr, m, isWrite, false, scope, &answerHasData, &flags)
		return integrations.ShapeBucketExtracted{
			Slots:         slots,
			AnswerHasData: answerHasData,
			LoginHash:     loginHash,
			Flags:         flags,
		}

	default:
		return integrations.ShapeBucketExtracted{AnswerHasData: answerHasData, LoginHash: loginHash, Flags: flags, Undecided: true}
	}
}

// extractMySQLShapeBucketLive extracts the live-call slot list and login hash
// matching extractMySQLShapeBucketRec for integrations.ShapeBucketIndex.Query.
func extractMySQLShapeBucketLive(
	req mysql.Request,
	liveSQL string,
	liveParams int,
	decodeCtx *wire.DecodeContext,
	isWrite bool,
	scope mysqlShapeBucketScope,
) ([]integrations.ShapeBucketSlot, uint64, bool) {
	if req.Header == nil {
		return nil, 0, false
	}
	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	loginHash := mysqlShapeBucketLoginHash(liveDB, liveUser)

	switch req.Header.Type {
	case comQuery:
		qp, _ := req.Message.(*mysql.QueryPacket)
		if qp == nil || len(qp.Parameters) > 0 {
			return nil, 0, false
		}
		sqlText := liveSQL
		if sqlText == "" {
			sqlText = qp.Query
		}
		if id := sqlStatementIdentity(sqlText); id != "" {
			sqlText = id
		}
		shape := extractQueryShape(sqlText)
		if shape == nil || !shape.ok {
			return nil, 0, false
		}
		fnames := extractSQLValueFieldNames(sqlText)
		roles, hasRowKey, rolesOK := classifyMySQLOutsideSlotRoles(sqlText, false)
		trimmedSQL := strings.TrimSpace(sqlText)
		isInsert := hasLeadingKeywordFold(trimmedSQL, "INSERT") || hasLeadingKeywordFold(trimmedSQL, "REPLACE")

		rawVals := make([]string, len(shape.literals))
		isNulls := make([]bool, len(shape.literals))
		for k, lit := range shape.literals {
			if strings.EqualFold(strings.TrimSpace(lit), "NULL") {
				isNulls[k] = true
				continue
			}
			rawVals[k] = unquoteSQLLiteral(lit)
		}
		hasClock, nonClockCount, hasUUID := mysqlSlotsHaveClock(rawVals, nil)
		hasAnchor := nonClockCount >= 2
		slots := make([]integrations.ShapeBucketSlot, len(shape.literals))
		for k := range shape.literals {
			colName := ""
			if k < len(fnames.litCols) {
				colName = fnames.litCols[k]
			}
			role := mysqlSlotRoleUnknown
			if rolesOK && k < len(roles) {
				role = roles[k]
			}
			marked := !integrations.IsLockNameField(colName) && !looksLikeMySQLUUID36(strings.TrimSpace(rawVals[k])) && !looksLikeMySQLRawBinary16(rawVals[k]) && mysqlShapeNoiseCoversSlot(scope.shapeNoise, true, k)
			// On the live side (isLive=true), we don't yet know whether recorded
			// answers carry data; keep UUID as ShapeBucketSlotUUID and plain
			// integers as ShapeBucketSlotPlain so idx.posUnsafe (built from the
			// recordings) decides safety per position.
			slots[k] = classifyMySQLShapeBucketSlot(
				sqlText, false, k, colName, role, hasRowKey,
				isWrite, isInsert, hasClock, hasAnchor, hasUUID,
				true, false, false, marked, isNulls[k], false, rawVals[k], scope,
			)
		}
		canonicalizeMySQLInGroupSlots(slots, fnames.litInGroups, 0, isWrite)
		slots = appendMySQLCompoundJSONUUIDSlots(slots, rawVals, isNulls, nil, nil, isWrite, true, scope, nil, nil)
		return slots, loginHash, true

	case comStmtExecute:
		ep, _ := req.Message.(*mysql.StmtExecutePacket)
		if ep == nil || liveSQL == "" {
			return nil, 0, false
		}
		n := liveParams
		if n < 0 {
			n = len(ep.Parameters)
		}
		if n > len(ep.Parameters) {
			return nil, 0, false
		}
		fnames := extractSQLValueFieldNames(liveSQL)
		roles, hasRowKey, rolesOK := classifyMySQLOutsideSlotRoles(liveSQL, true)
		trimmedSQL := strings.TrimSpace(liveSQL)
		isInsert := hasLeadingKeywordFold(trimmedSQL, "INSERT") || hasLeadingKeywordFold(trimmedSQL, "REPLACE")

		var litShape *queryShape
		var litRoles []mysqlOutsideSlotRole
		litHasRowKey, litRolesOK := false, false
		if id := sqlStatementIdentity(liveSQL); id != "" && maskSQLLiterals(id) != id {
			if sh := extractQueryShape(id); sh != nil && sh.ok && len(sh.literals) > 0 {
				litShape = sh
				litRoles, litHasRowKey, litRolesOK = classifyMySQLOutsideSlotRoles(id, false)
			}
		}
		litN := 0
		if litShape != nil {
			litN = len(litShape.literals)
		}
		totalN := n + litN
		rawVals := make([]string, totalN)
		isNulls := make([]bool, totalN)
		isTimes := make([]bool, totalN)
		for k := 0; k < n; k++ {
			rv, isN, isT, ok := mysqlExtractParamSlotRaw(ep.Parameters[k].Value)
			if !ok {
				return nil, 0, false
			}
			rawVals[k] = rv
			isNulls[k] = isN
			isTimes[k] = isT
		}
		for k := 0; k < litN; k++ {
			lit := litShape.literals[k]
			if strings.EqualFold(strings.TrimSpace(lit), "NULL") {
				isNulls[n+k] = true
				continue
			}
			rawVals[n+k] = unquoteSQLLiteral(lit)
		}
		hasClock, nonClockCount, hasUUID := mysqlSlotsHaveClock(rawVals, isTimes)
		hasAnchor := nonClockCount >= 2
		slots := make([]integrations.ShapeBucketSlot, totalN)
		for k := 0; k < n; k++ {
			colName := ""
			if k < len(fnames.paramCols) {
				colName = fnames.paramCols[k]
			}
			role := mysqlSlotRoleUnknown
			if rolesOK && k < len(roles) {
				role = roles[k]
			}
			marked := !integrations.IsLockNameField(colName) && !looksLikeMySQLUUID36(strings.TrimSpace(rawVals[k])) && !looksLikeMySQLRawBinary16(rawVals[k]) && mysqlShapeNoiseCoversSlot(scope.shapeNoise, false, k)
			slots[k] = classifyMySQLShapeBucketSlot(
				liveSQL, true, k, colName, role, hasRowKey,
				isWrite, isInsert, hasClock, hasAnchor, hasUUID,
				true, false, false, marked, isNulls[k], isTimes[k], rawVals[k], scope,
			)
		}
		for k := 0; k < litN; k++ {
			colName := ""
			if k < len(fnames.litCols) {
				colName = fnames.litCols[k]
			}
			role := mysqlSlotRoleUnknown
			if litRolesOK && k < len(litRoles) {
				role = litRoles[k]
			}
			idxPos := n + k
			marked := !integrations.IsLockNameField(colName) && !looksLikeMySQLUUID36(strings.TrimSpace(rawVals[idxPos])) && !looksLikeMySQLRawBinary16(rawVals[idxPos]) && mysqlShapeNoiseCoversSlot(scope.shapeNoise, true, k)
			slots[idxPos] = classifyMySQLShapeBucketSlot(
				liveSQL, false, k, colName, role, litHasRowKey,
				isWrite, isInsert, hasClock, hasAnchor, hasUUID,
				true, false, false, marked, isNulls[idxPos], false, rawVals[idxPos], scope,
			)
		}
		canonicalizeMySQLInGroupSlots(slots, fnames.paramInGroups, 0, isWrite)
		canonicalizeMySQLInGroupSlots(slots, fnames.litInGroups, n, isWrite)
		slots = appendMySQLCompoundJSONUUIDSlots(slots, rawVals, isNulls, nil, nil, isWrite, true, scope, nil, nil)
		return slots, loginHash, true

	default:
		return nil, 0, false
	}
}

// Keep fmt imported only if needed by future diagnostics.
var _ = fmt.Sprintf

// mysqlShapeBucketMinRAMBucket is the minimum resident candidate bucket size
// before RAM paths build a ShapeBucketIndex (overridable in tests).
var mysqlShapeBucketMinRAMBucket atomic.Int32

func init() {
	mysqlShapeBucketMinRAMBucket.Store(16)
}

func mysqlShapeBucketSlotVariance(m *models.Mock) (vals []string, valid []bool, totalSlots int) {
	if m == nil || len(m.Spec.MySQLRequests) == 0 || m.Spec.MySQLRequests[0].Header == nil {
		return nil, nil, 0
	}
	switch m.Spec.MySQLRequests[0].Header.Type {
	case comQuery:
		rs := extractQueryShape(queryMockSQL(m))
		if rs == nil || !rs.ok || len(rs.literals) == 0 {
			return nil, nil, 0
		}
		vals = make([]string, len(rs.literals))
		valid = make([]bool, len(rs.literals))
		for i, lit := range rs.literals {
			vals[i] = unquoteSQLLiteral(lit)
			valid[i] = true
		}
		return vals, valid, len(rs.literals)
	case comStmtExecute:
		var ep *mysql.StmtExecutePacket
		for j := range m.Spec.MySQLRequests {
			if p, ok := m.Spec.MySQLRequests[j].Message.(*mysql.StmtExecutePacket); ok && p != nil {
				ep = p
				break
			}
		}
		if ep == nil || len(ep.Parameters) == 0 {
			return nil, nil, 0
		}
		vals = make([]string, len(ep.Parameters))
		valid = make([]bool, len(ep.Parameters))
		for i := range ep.Parameters {
			if s, ok := rawMySQLParamScalarText(ep.Parameters[i].Value); ok {
				vals[i] = s
				valid[i] = true
			}
		}
		return vals, valid, len(ep.Parameters)
	default:
		return nil, nil, 0
	}
}

// mysqlShapeHasDataForLogin returns the single per-(login, shape) bit
// computed once during ShapeBucketIndex build (one key: user + database +
// shape; no cross-login AllAnswersHaveData flag).
func mysqlShapeHasDataForLogin(idx *integrations.ShapeBucketIndex, loginHash uint64) bool {
	if idx == nil {
		return false
	}
	hasData, _ := idx.LoginAnswerHasData(loginHash)
	return hasData
}

func mysqlProbeOutOfBucketWritePeer(
	mockDb integrations.MockMemDb,
	idx *integrations.ShapeBucketIndex,
	shapeKey string,
	startRecIdx uint32,
	skipIdxs []uint32,
	effLoginHash uint64,
	outside bool,
	allowAnyPause bool,
	hasCurPause bool,
	curPause int,
	sched *models.WindowSchedule,
	hasOpenWin bool,
	openWin models.TestWindow,
	hydrateOne func(name string) (*models.Mock, error),
) (*models.Mock, error) {
	if idx == nil || idx.NumRecs < 2 || hydrateOne == nil {
		return nil, nil
	}
	const maxHydratedProbes = 64
	hydratedProbes := 0
	for offset := 1; offset < idx.NumRecs && hydratedProbes < maxHydratedProbes; offset++ {
		peerIdx := uint32((int(startRecIdx) + offset) % idx.NumRecs)
		if peerIdx == startRecIdx {
			continue
		}
		inBucket := false
		for _, ci := range skipIdxs {
			if ci == peerIdx {
				inBucket = true
				break
			}
		}
		if inBucket {
			continue
		}
		peerName := idx.RecName(peerIdx)
		if peerName == "" || isMySQLShapeMarkedName(mockDb, shapeKey, peerName) {
			continue
		}
		pMeta, okP := idx.RecMeta(peerIdx)
		if okP {
			if pMeta.LoginHash != effLoginHash {
				continue
			}
			if !allowAnyPause && hasCurPause && pMeta.PauseIdx >= 0 {
				if outside && int(pMeta.PauseIdx) != curPause {
					continue
				}
				if !outside && int(pMeta.PauseIdx) > curPause+1 {
					continue
				}
			}
		}
		hydratedProbes++
		peer, perr := hydrateOne(peerName)
		if perr != nil {
			return nil, perr
		}
		if peer == nil || mysqlMockHasRequestMaskOrNoise(peer) {
			continue
		}
		if outside && mysqlOutsideWriteBelongsToAnyTest(mockDb, peer) {
			continue
		}
		if !outside && mysqlMockBelongsToOtherTest(peer, outside, sched, hasOpenWin, openWin) {
			continue
		}
		if !allowAnyPause && !outside && hasCurPause && hasOpenWin && okP && int(pMeta.PauseIdx) == curPause+1 {
			at := models.PlaceOf(peer)
			if !openWin.Start.IsZero() && !openWin.End.IsZero() && (at.Before(openWin.Start) || at.After(openWin.End)) {
				continue
			}
		}
		return peer, nil
	}
	return nil, nil
}

func loadMySQLShapeBucketIndex(ctx context.Context, db integrations.MockMemDb, cfg integrations.ShapeBucketConfig) (*integrations.ShapeBucketIndex, bool) {
	if db == nil || !integrations.ExactMatching(db) || integrations.MockReplaySession(db) || integrations.OwnRepeat(db) {
		return nil, false
	}
	idx, _, err := integrations.GetOrBuildShapeBucketIndex(ctx, db, cfg)
	if err != nil || idx == nil || !idx.Complete || idx.Truncated || idx.NumRecs <= 64 {
		return nil, false
	}
	return idx, true
}

type mysqlShapeBucketOutcome uint8

const (
	mysqlShapeBucketSlowPath mysqlShapeBucketOutcome = iota
	mysqlShapeBucketNeverRecorded
	mysqlShapeBucketNarrowed
	mysqlShapeBucketServed
	mysqlShapeBucketRefused
)

type mysqlShapeBucketResult struct {
	outcome    mysqlShapeBucketOutcome
	candidates []*models.Mock
	served     *models.Mock
	noConsume  bool
}

func mysqlShapeBucketWinKeysTag(keys []string) string {
	if len(keys) == 0 {
		return ""
	}
	h := fnv.New64a()
	wrote := false
	for _, k := range keys {
		// Q\x00 carries the exact live SQL literal text (different per caller)
		// and must NEVER enter viewTag. Only hash value-free template, shape,
		// and coarse keys (QM, QS, QC, E, EM, ES, EC).
		if strings.HasPrefix(k, "Q\x00") {
			continue
		}
		_, _ = h.Write([]byte(k))
		_, _ = h.Write([]byte{0})
		wrote = true
	}
	if !wrote {
		return ""
	}
	return "|k=" + strconv.FormatUint(h.Sum64(), 16)
}

func mysqlShapeBucketKeyForRec(m *models.Mock, hasRedaction bool) (string, bool) {
	if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) == 0 {
		return "", false
	}
	r := m.Spec.MySQLRequests[0]
	if r.Header == nil {
		return "", false
	}
	suffix := ""
	if hasRedaction {
		suffix = "|r1"
	}
	switch r.Header.Type {
	case comQuery:
		qp, _ := r.Message.(*mysql.QueryPacket)
		if qp == nil || len(qp.Parameters) > 0 {
			return "", false
		}
		sqlText := qp.Query
		if id := sqlStatementIdentity(sqlText); id != "" {
			sqlText = id
		}
		shape := extractQueryShape(sqlText)
		if shape == nil || !shape.ok {
			return "", false
		}
		return "q:" + foldKey(shape.template) + "#" + strconv.Itoa(len(shape.literals)) + suffix, true
	case comStmtExecute:
		ep, _ := r.Message.(*mysql.StmtExecutePacket)
		if ep == nil {
			return "", false
		}
		q := r.StoredQuery()
		if q == "" {
			return "", false
		}
		id := sqlStatementIdentity(q)
		if id == "" {
			id = fastSQLStatementIdentity(q)
		}
		if maskSQLLiterals(id) != id {
			shape := extractQueryShape(id)
			if shape == nil || !shape.ok {
				return "", false
			}
			return "e:" + foldKey(shape.template) + "#" + strconv.Itoa(len(ep.Parameters)) + ":" + strconv.Itoa(len(shape.literals)) + suffix, true
		}
		return "e:" + foldKey(id) + "#" + strconv.Itoa(len(ep.Parameters)) + suffix, true
	default:
		return "", false
	}
}

func mysqlShapeBucketCommonEligible(
	mockDb integrations.MockMemDb,
	req mysql.Request,
	liveReadsAttributes bool,
	noiseEngine *mocknoise.Engine,
	userBodyNoise map[string][]string,
	opts matchOptions,
) bool {
	if mockDb == nil || !mysqlExactMatching(mockDb) || integrations.MockReplaySession(mockDb) || integrations.OwnRepeat(mockDb) {
		return false
	}
	if opts.fullScan || opts.wholeWalk || opts.probed != nil || opts.examined != nil || opts.exactOnly {
		return false
	}
	if liveReadsAttributes || len(userBodyNoise) > 0 || (noiseEngine != nil && noiseEngine.DetectionEnabled()) {
		return false
	}
	if isMySQLOutsideStrictBypassed(mockDb) || mysqlGiantExactBypassForTest.Load() {
		return false
	}
	if _, hasOCP := mockDb.(integrations.DynamicValObservedChangingProvider); hasOCP {
		return false
	}
	if req.Header == nil || (req.Header.Type != comQuery && req.Header.Type != comStmtExecute) {
		return false
	}
	return true
}

func mysqlRunShapeBucketQuery(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	req mysql.Request,
	liveSQL string,
	liveParams int,
	decodeCtx *wire.DecodeContext,
	isWrite bool,
	outside bool,
	openTestName string,
	outsideSecondLook bool,
	outsideSecondLookEval **mysqlOutsideSecondLookEval,
	subKind uint8,
	viewTag string,
	streamFn func(ctx context.Context, shapeKey string, hasRedaction bool, visit func(m *models.Mock) bool) error,
	streamResidentFn func(ctx context.Context, shapeKey string, hasRedaction bool, visit func(m *models.Mock) bool) error,
	hydrateOne func(name string) (*models.Mock, error),
) mysqlShapeBucketResult {
	var userBodyNoise map[string][]string
	if gate != nil {
		userBodyNoise = gate.userBodyNoise
	}
	hasRedaction := false
	shapeKey, ok := mysqlShapeBucketKeyForLive(req, liveSQL, liveParams, false, hasRedaction)
	if !ok || shapeKey == "" {
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	// Check per-shape learned request-body noise for writes. For reads, any
	// individual noise-marked recording is kept as Undecided inside
	// ShapeBucketIndex so a few noise-marked reads cost only those few extra
	// looks instead of forcing every caller onto the slow path.
	var shapeNoise map[string][]string
	if isWrite {
		if req.Header.Type == comQuery {
			if id := sqlStatementIdentity(liveSQL); id != "" {
				shapeNoise = lookupMySQLShapeReqBodyNoise(mockDb, comQuery, maskSQLLiterals(id), nil)
				if len(shapeNoise) > 0 && mysqlShapeNoiseHasWholeQueryKey(shapeNoise, false) {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
				}
			}
		} else if liveSQL != "" {
			shapeNoise = lookupMySQLShapeReqBodyNoise(mockDb, comStmtExecute, foldKey(liveSQL), nil)
			if len(shapeNoise) > 0 && mysqlShapeNoiseHasWholeQueryKey(shapeNoise, true) {
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
			}
		}
	}

	atAppStart := (outside && isMySQLAtAppStart(mockDb)) ||
		isMySQLBeforeFirstTest(mockDb, openTestName)
	scope := mysqlShapeBucketScope{
		inOpenTest: !outside,
		atAppStart: atAppStart,
		shapeNoise: shapeNoise,
	}
	liveSlots, loginHash, liveOK := extractMySQLShapeBucketLive(req, liveSQL, liveParams, decodeCtx, isWrite, scope)
	if !liveOK || len(liveSlots) == 0 {
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	if !outside {
		if inbound, unread := integrations.InboundOriginOf(mockDb); unread {
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
		} else if inbound != nil {
			for _, sl := range liveSlots {
				if sl.IsNullOrAbsent || sl.Value == "" {
					continue
				}
				if inbound.FromOutside(sl.Value) || len(inbound.LookupInboundRecHashes(sl.Value)) > 0 {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
				}
			}
		}
	}
	tag := viewTag
	if atAppStart {
		tag += "|start"
	}
	var residentStream func(bctx context.Context, visit func(m *models.Mock) bool) error
	if streamResidentFn != nil {
		residentStream = func(bctx context.Context, visit func(m *models.Mock) bool) error {
			return streamResidentFn(bctx, shapeKey, hasRedaction, visit)
		}
	}
	var isHidden func(m *models.Mock) bool
	if outside && !atAppStart {
		rootDb := unwrapMySQLRootMockDb(mockDb)
		if rootDb == nil {
			rootDb = mockDb
		}
		sched := integrations.RecordedWindowScheduleOf(rootDb)
		isHidden = func(m *models.Mock) bool {
			if m == nil {
				return true
			}
			if m.TestModeInfo.Lifetime == models.LifetimeSession || m.TestModeInfo.Lifetime == models.LifetimeConnection {
				return false
			}
			at := models.PlaceOf(m)
			return (sched != nil && !at.IsZero() && sched.Contains(at)) ||
				(sched == nil && m.TestModeInfo.Lifetime == models.LifetimePerTest)
		}
	}
	// Equal-call precedence: an equal call finds its exact recording
	// by exact request key BEFORE any ShapeBucketIndex build or mark handling,
	// even when that recording carries noise marks.
	if !atAppStart && hydrateOne != nil {
		if exactCands := tryMySQLExactKeyBeforeShapeBucket(ctx, mockDb, req, liveSQL, liveParams, decodeCtx, isWrite, outside, loginHash, isHidden, hydrateOne); len(exactCands) > 0 {
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketNarrowed, candidates: exactCands}
		}
	}
	rootForBK := unwrapMySQLRootMockDb(mockDb)
	if rootForBK == nil {
		rootForBK = mockDb
	}
	bkSched := integrations.RecordedWindowScheduleOf(rootForBK)
	rawShapeStream := func(bctx context.Context, visit func(m *models.Mock) bool) error {
		return streamFn(bctx, shapeKey, hasRedaction, visit)
	}
	var bkCfg integrations.BodyKeyConfig
	useBodyKey := !isWrite && streamFn != nil && mysqlLiveSlotsHaveCompound(liveSlots)
	shapeStream := rawShapeStream
	if useBodyKey {
		bkCfg = mysqlBodyKeyConfig(logger, shapeKey, tag, isWrite, isHidden, bkSched, rawShapeStream)
		shapeStream = integrations.WrapStreamWithBodyKeyBuilder(mockDb, bkCfg)
	}
	var activeWRB *mysqlWriteUUIDRepeatBuilder
	if isWrite && lookupMySQLWriteUUIDRepeatMeta(mockDb, shapeKey, tag) == nil {
		origStream := shapeStream
		shapeStream = func(bctx context.Context, visit func(m *models.Mock) bool) error {
			wrb := newMySQLWriteUUIDRepeatBuilder()
			activeWRB = wrb
			completed := true
			err := origStream(bctx, func(m *models.Mock) bool {
				if m != nil && isHidden != nil && isHidden(m) {
					ex := extractMySQLShapeBucketRec(m, scope)
					if ex.Undecided || len(ex.Slots) == 0 {
						wrb.MarkIncomplete()
					} else {
						wrb.Observe(m, ex.Slots)
					}
				}
				if !visit(m) {
					completed = false
					return false
				}
				return true
			})
			activeWRB = nil
			if err == nil && completed && wrb.recCount > 0 {
				storeMySQLWriteUUIDRepeatMeta(mockDb, shapeKey, tag, wrb.Finalize())
			}
			return err
		}
	}
	var ansEqualFn func(a, b *models.Mock) bool
	var prepAnsFn func(m *models.Mock) (*models.Mock, bool)
	var slotVarFn func(m *models.Mock) ([]string, []bool, int)
	if isWrite {
		ansEqualFn = mysqlAnswersEqualApartFromTimes
		prepAnsFn = mysqlPrepareAnswerForCompare
		slotVarFn = mysqlShapeBucketSlotVariance
	}
	idx, okIdx := loadMySQLShapeBucketIndex(ctx, mockDb, integrations.ShapeBucketConfig{
		Kind:           models.MySQL,
		SubKind:        subKind,
		IsWrite:        isWrite,
		UUIDSafeInView: !atAppStart,
		Shape:          shapeKey,
		ViewTag:        tag,
		Stream:         shapeStream,
		StreamResident: residentStream,
		IsHidden:       isHidden,
		AnswersEqual:   ansEqualFn,
		PrepareAnswer:  prepAnsFn,
		SlotVariance:   slotVarFn,
		Extract: func(m *models.Mock) integrations.ShapeBucketExtracted {
			if m != nil && m.Name != "" && mysqlMockHasRequestMaskOrNoise(m) {
				recordMySQLShapeMarkedName(mockDb, shapeKey, m.Name)
			}
			ex := extractMySQLShapeBucketRec(m, scope)
			if isWrite {
				ex.SkipAnswerAndSlotMeta = m == nil || mysqlMockHasRequestMaskOrNoise(m) || mysqlOutsideWriteBelongsToAnyTestSetWide(mockDb, m)
			}
			if activeWRB != nil {
				if ex.Undecided || len(ex.Slots) == 0 {
					activeWRB.MarkIncomplete()
				} else {
					activeWRB.Observe(m, ex.Slots)
				}
			}
			return ex
		},
	})
	if !okIdx {
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	liveDBMeta, liveUserMeta := mysqlLiveDBAndUser(decodeCtx)
	dbOnlyLoginHash := uint64(0)
	if liveDBMeta != "" && liveUserMeta != "" {
		dbOnlyLoginHash = mysqlShapeBucketLoginHash(liveDBMeta, "")
	}
	metaLoginDiffers := func(metaLH uint64) bool {
		if metaLH == loginHash {
			return false
		}
		if loginHash != 0 && (metaLH == 0 || (dbOnlyLoginHash != 0 && metaLH == dbOnlyLoginHash)) {
			return false
		}
		return true
	}
	markMySQLShapeBigForMovedDateCheck(mockDb, shapeKey)

	now := integrations.AppClockNow(mockDb, time.Now())
	curPause, sched, hasCurPause, hasOpenWin, openWin := mysqlCurrentOpenTestWindow(mockDb, outside)
	appZone := integrations.AppZoneOf(ctx)
	baseOpts := dynamicval.Options{
		Now:     now,
		AppZone: appZone,
	}

	isLockTable := isMySQLLockTableSQL(liveSQL)
	refuseUnclearMode := integrations.ShapeBucketRefuseUnclearAlways
	if atAppStart && (!isWrite || !isLockTable) {
		refuseUnclearMode = integrations.ShapeBucketRefuseUnclearOnlyWithChangedDate
	} else if atAppStart && isWrite {
		// Allow renamed-worker heartbeats at app start, but keep strict refusal
		// on non-worker lock identity updates (e.g. shedlock WHERE name = 'job9').
		hasWorkerRowKey := false
		if liveSQL != "" {
			lf := extractSQLValueFieldNames(liveSQL)
			lroles, _, lrolesOK := classifyMySQLOutsideSlotRoles(liveSQL, req.Header != nil && req.Header.Type == comStmtExecute)
			cols := lf.litCols
			if req.Header != nil && req.Header.Type == comStmtExecute {
				cols = lf.paramCols
			}
			if lrolesOK {
				for idx, r := range lroles {
					if r == mysqlSlotRoleRowKey && idx < len(cols) && isMySQLWorkerIdentityColName(cols[idx]) {
						hasWorkerRowKey = true
						break
					}
				}
			}
		}
		if hasWorkerRowKey {
			refuseUnclearMode = integrations.ShapeBucketRefuseUnclearOnlyWithChangedDate
		}
	}
	qOpts := integrations.ShapeBucketQueryOpts{
		Now:               now,
		AppZone:           appZone,
		LoginHash:         loginHash,
		CurPause:          curPause,
		HasCurPause:       hasCurPause,
		ExcludeOutside:    false,
		BeforeFirstTest:   atAppStart,
		RefuseUnclear:     refuseUnclearMode,
		RefuseUnknownUUID: isWrite && !outside,
		BaseDynamicOpts:   baseOpts,
	}
	if isWrite && !atAppStart && idx.Complete && !idx.Truncated {
		if wMeta := lookupMySQLWriteUUIDRepeatMeta(mockDb, shapeKey, tag); wMeta != nil {
			wholeShapeKey := strings.TrimSuffix(shapeKey, "|r1")
			if mysqlWriteUUIDRepeatRefusesWithWholeLoosen(ctx, mockDb, req, liveSQL, decodeCtx, wholeShapeKey, scope, wMeta, idx, liveSlots, qOpts) {
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
			}
		}
	}
	res := idx.Query(liveSlots, qOpts)
	if res.NeverRecorded && atAppStart && !isWrite && qOpts.RefuseUnclear != integrations.ShapeBucketRefuseUnclearOff {
		// At app start, a read carrying both a moved date and a changing
		// non-UUID request ID must still narrow through the single-flight
		// ShapeBucketIndex on its constant key slots rather than bouncing to
		// the per-caller slow path.
		qOpts.RefuseUnclear = integrations.ShapeBucketRefuseUnclearOff
		res = idx.Query(liveSlots, qOpts)
	}
	if res.NeverRecorded && mysqlLiveSlotsHaveVirtualJSONScalar(liveSlots) {
		// Virtual top-level JSON scalar slots ("jkeys:...") narrow matching
		// recordings in O(1) (e.g. "customer":"c-042" beside an undecided
		// items[] array), but must NEVER refuse on miss: re-query with scalar
		// virtual slots downgraded to Unsafe so the full matcher decides.
		retrySlots := make([]integrations.ShapeBucketSlot, len(liveSlots))
		copy(retrySlots, liveSlots)
		for p := 0; p+2 < len(retrySlots); p++ {
			if strings.HasPrefix(retrySlots[p].Value, "jkeys:") {
				retrySlots[p] = integrations.ShapeBucketSlot{Class: integrations.ShapeBucketSlotUnsafe}
				retrySlots[p+1] = integrations.ShapeBucketSlot{Class: integrations.ShapeBucketSlotUnsafe}
				retrySlots[p+2] = integrations.ShapeBucketSlot{Class: integrations.ShapeBucketSlotUnsafe}
				p += 2
			}
		}
		res = idx.Query(retrySlots, qOpts)
	}
	if res.NeverRecorded && !isWrite && mysqlLiveHasCalendarSlot(req, liveSQL, liveParams, liveSlots) {
		// Calendar-unit integers (day_of_week/month/hour) stay Plain so exact
		// values narrow on Look 1, but a moved-clock value absent from the
		// recordings (e.g. day_of_week 7 -> 1) must not be refused by
		// RefuseUnclear before tryGiant checks clock-fit. Update qOpts itself
		// so giant-bucket ClaimNextOrderedDetailed uses the same mode.
		qOpts.RefuseUnclear = integrations.ShapeBucketRefuseUnclearOff
		res = idx.Query(liveSlots, qOpts)
	}
	qCalls := mysqlShapeBucketQueryCalls.Add(1)
	if logger != nil && (qCalls == 1 || qCalls == 10 || qCalls == 100 || qCalls == 200 || qCalls%500 == 0) {
		outcome := "narrowed"
		if res.UseSlowPath {
			outcome = "slow_path"
		} else if res.NeverRecorded {
			outcome = "never_recorded"
		} else if res.GiantBucket {
			outcome = "giant_bucket"
		}
		logger.Info("mysql shape_bucket_index Query calls",
			zap.Int64("query_calls", qCalls),
			zap.String("view", tag),
			zap.String("outcome", outcome),
			zap.Int("recs", idx.NumRecs),
			zap.Bool("write", isWrite),
		)
	}
	const mysqlBigShapeNoWalkMin = 256
	const mysqlBigShapeWindowCap = 64
	bigShapeNoWalk := !atAppStart && idx.NumRecs > mysqlBigShapeNoWalkMin && hydrateOne != nil
	if res.UseSlowPath {
		allSlotsUnsafe := idx.NumSlots == 0
		if !allSlotsUnsafe {
			allSlotsUnsafe = true
			for p := 0; p < idx.NumSlots; p++ {
				if !idx.PosUnsafe(p) {
					allSlotsUnsafe = false
					break
				}
			}
		}
		if allSlotsUnsafe && !isWrite && len(liveSlots) == 1 && liveSlots[0].Class == integrations.ShapeBucketSlotUUID {
			allSlotsUnsafe = false
		}
		if !atAppStart && bigShapeNoWalk && idx.Complete && !idx.Truncated && streamFn != nil && idx.NumRecs > 0 && allSlotsUnsafe && len(liveSlots) > 0 {
			isQueryReq := req.Header != nil && req.Header.Type == comQuery
			baseSlotCount := len(liveSlots)
			for p := range liveSlots {
				if strings.HasPrefix(liveSlots[p].Value, "jkeys:") {
					baseSlotCount = p
					break
				}
			}
			var calReadSlots []int
			if !isWrite {
				for p := 0; p < baseSlotCount; p++ {
					if mysqlGiantReadSlotIsCalendar(req, liveSQL, liveParams, p, liveSlots[p]) {
						calReadSlots = append(calReadSlots, p)
					}
				}
			}
			return mysqlRunScalarWindowBatchedFallback(
				ctx, mockDb, decodeCtx, idx, shapeKey, tag, now, appZone, isWrite, isQueryReq, outside,
				scope, liveSlots, baseSlotCount, calReadSlots, baseOpts, false, qOpts, streamFn, isHidden, hasRedaction, hydrateOne, userBodyNoise,
			)
		}
		allPureVolatile := len(liveSlots) > 0
		for p := 0; p < len(liveSlots) && allPureVolatile; p++ {
			if isJSONContainerString(liveSlots[p].Value) ||
				!mysqlGiantReadSlotIsCalendarOrBootUUID(req, liveSQL, liveParams, p, liveSlots[p], true) {
				allPureVolatile = false
			}
		}
		if atAppStart && !isWrite && allPureVolatile && idx.Complete && !idx.Truncated && hydrateOne != nil && idx.NumRecs >= 16 {
			// Every slot in this app-start read shape is changing (e.g. a new
			// request ID and another day). Probe a bounded prefix of Pause 0
			// same-login recordings from the single-flight index so 12+
			// concurrent startup callers avoid scanning all 1,000+ recordings
			// per call; fall back to SlowPath only if none hydrate.
			const appStartProbeCap = 16
			narrowed := make([]*models.Mock, 0, appStartProbeCap)
			for i := uint32(0); i < uint32(idx.NumRecs) && len(narrowed) < appStartProbeCap; i++ {
				meta, okMeta := idx.RecMeta(i)
				if okMeta {
					if loginHash != 0 && meta.LoginHash != 0 && meta.LoginHash != loginHash {
						continue
					}
					if hasCurPause && meta.PauseIdx >= 0 && int(meta.PauseIdx) != curPause {
						continue
					}
				}
				name := idx.RecName(i)
				if name == "" || isMySQLShapeMarkedName(mockDb, shapeKey, name) {
					continue
				}
				m, herr := hydrateOne(name)
				if herr != nil {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
				}
				if m != nil && !mysqlMockHasRequestMaskOrNoise(m) {
					narrowed = append(narrowed, m)
				}
			}
			if len(narrowed) > 0 {
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketNarrowed, candidates: narrowed}
			}
		}
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	if res.NeverRecorded {
		if !isWrite {
			if eaMock := pickMySQLAllDistinctEqualAnswerRead(ctx, mockDb, req, liveSQL, liveParams, decodeCtx, nil); eaMock != nil && len(eaMock.Spec.MySQLResponses) > 0 {
				var eaUserBodyNoise map[string][]string
				if gate != nil {
					eaUserBodyNoise = gate.userBodyNoise
				}
				if newMySQLMayServeGate(mockDb, req, liveSQL, liveParams, eaUserBodyNoise, nil).Allow(eaMock) {
					if hydrateOne == nil {
						return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
					}
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketServed, served: eaMock, noConsume: true}
				}
			}
		}
		if atAppStart && (!isWrite || !isLockTable) {
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
		}
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketNeverRecorded}
	}
	if hydrateOne == nil {
		// Probe-only mode (NeverRecorded pre-check): do not hydrate or claim.
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	if !res.GiantBucket && len(res.Candidates) > 0 {
		isQueryReq := req.Header != nil && req.Header.Type == comQuery
		if isWrite {
			// Partition unmarked exact-slot matches from non-date noise-marked
			// undecided candidates so a marked recording never hijacks a write
			// whose ID is recorded elsewhere in the set, and never lets a
			// marked recording of another test answer while a test is open.
			candList := make([]uint32, 0, len(res.Candidates))
			unmarkedWriteCands := make([]uint32, 0, len(res.Candidates))
			hasMarkedWriteCand := false
			sawUnwindowedWrite := false
			sawSpentDataWrite := false
			skippedLaterPausePre := 0
			_, liveLoginHasOwn := idx.LoginAnswerHasData(loginHash)
			if loginHash == 0 && decodeCtx != nil && (decodeCtx.DatabaseUnknown || decodeCtx.UsernameUnknown) {
				liveLoginHasOwn = false
			}
			sg, hasSG := mockDb.(integrations.StagingGenerations)
			isSpent := func(name string) bool {
				if name == "" {
					return false
				}
				return isMySQLOutsideUsedByEitherLedger(mockDb, name) ||
					isMySQLMockServedInReplay(mockDb, name) ||
					mysqlStoreOutsideUsed(mockDb, name) ||
					(hasSG && sg.MockSpent(name))
			}
			for _, recIdx := range res.Candidates {
				name := idx.RecName(recIdx)
				if name == "" {
					continue
				}
				// In an open test with a complete, non-truncated index, skip
				// strictly later-pause non-config, non-owned recordings before
				// hydrating so later-pause writes refuse in 0 disk loads instead
				// of bouncing to SlowPath when hydrateOne hides them.
				if !outside && hasCurPause && idx.Complete && !idx.Truncated {
					if meta, okMeta := idx.RecMeta(recIdx); okMeta && meta.PauseIdx > 0 &&
						int(meta.PauseIdx) > curPause+1 &&
						meta.Flags&integrations.ShapeBucketRecConfig == 0 &&
						!integrations.OwnedByOpenTest(mockDb, &models.Mock{Name: name}) {
						skippedLaterPausePre++
						continue
					}
				}
				m, herr := hydrateOne(name)
				if herr != nil {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
				}
				if m == nil {
					if meta, okMeta := idx.RecMeta(recIdx); okMeta && liveLoginHasOwn && meta.LoginHash == loginHash && mysqlShapeHasDataForLogin(idx, loginHash) && isSpent(name) {
						sawSpentDataWrite = true
						continue
					}
					if !isMySQLShapeMarkedName(mockDb, shapeKey, name) {
						sawUnwindowedWrite = true
					}
					continue
				}
				if mysqlMockHasRequestMaskOrNoise(m) &&
					mysqlMockBelongsToOtherTest(m, outside, sched, hasOpenWin, openWin) {
					continue
				}
				candList = append(candList, recIdx)
				if mysqlMockHasNonDateReqNoise(m, isQueryReq, liveSlots) {
					hasMarkedWriteCand = true
				} else {
					unmarkedWriteCands = append(unmarkedWriteCands, recIdx)
				}
			}
			if hasMarkedWriteCand {
				recordedElsewhere := len(unmarkedWriteCands) > 0 || sawUnwindowedWrite
				if !recordedElsewhere && !atAppStart {
					recordedElsewhere = mysqlLiveUUIDRecordedElsewhere(mockDb, idx, shapeKey, liveSlots, qOpts)
				}
				if recordedElsewhere {
					candList = unmarkedWriteCands
				}
			}
			if len(candList) == 0 {
				if sawSpentDataWrite && !sawUnwindowedWrite && !atAppStart {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
				}
				if !outside && hasCurPause && skippedLaterPausePre > 0 && !sawUnwindowedWrite {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
				}
				if sawUnwindowedWrite && !mysqlShapeHasDataForLogin(idx, loginHash) && outside && idx.Complete && !idx.Truncated && bigShapeNoWalk {
					if chosenMock, _, okBR := resolveMySQLWholeSetExactBareReceiptWriteMock(ctx, logger, req, mockDb, decodeCtx, outside, nil, nil); okBR && chosenMock != nil && len(chosenMock.Spec.MySQLResponses) > 0 {
						return mysqlShapeBucketResult{outcome: mysqlShapeBucketServed, served: chosenMock, noConsume: true}
					}
				}
				if sawUnwindowedWrite && !mysqlReqIsNonExactForUnwindowed(mockDb, req, liveSQL, decodeCtx, idx, liveSlots) {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
				}
				if !atAppStart {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
				}
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
			}
			liveID := ""
			if req.Header != nil && req.Header.Type == comQuery {
				liveID = sqlStatementIdentity(liveSQL)
				if liveID == "" {
					if qp, okQ := req.Message.(*mysql.QueryPacket); okQ && qp != nil {
						liveID = sqlStatementIdentity(qp.Query)
					}
				}
			}
			isExactWrite := func(m *models.Mock) bool {
				if m == nil || len(m.Spec.MySQLRequests) == 0 || req.Header == nil {
					return false
				}
				recReq := m.Spec.MySQLRequests[0]
				if req.Header.Type == comQuery {
					qp, okQ := recReq.Message.(*mysql.QueryPacket)
					return okQ && qp != nil && liveID != "" && sqlStatementIdentity(qp.Query) == liveID
				}
				if req.Header.Type == comStmtExecute {
					lep, okL := req.Message.(*mysql.StmtExecutePacket)
					rep, okR := recReq.Message.(*mysql.StmtExecutePacket)
					if !okL || !okR || lep == nil || rep == nil || len(lep.Parameters) != len(rep.Parameters) {
						return false
					}
					if liveSQL != "" {
						recID := sqlStatementIdentity(recReq.StoredQuery())
						if recID == "" || recID != sqlStatementIdentity(liveSQL) {
							return false
						}
					}
					for i := range lep.Parameters {
						lv, lNull, _, lOK := mysqlExtractParamSlotRaw(lep.Parameters[i].Value)
						rv, rNull, _, rOK := mysqlExtractParamSlotRaw(rep.Parameters[i].Value)
						if !lOK || !rOK || lNull != rNull || lv != rv {
							return false
						}
					}
					return true
				}
				return false
			}
			skippedLaterPause := 0
			sawCandidate := false
			var otherPauseExact []uint32
			type sbCand struct {
				recIdx uint32
				meta   integrations.ShapeBucketRecMeta
				okMeta bool
				name   string
				m      *models.Mock
			}
			eligible := make([]sbCand, 0, len(candList))
			var spentCands []*models.Mock
			var spentExact *models.Mock
			// Pass 1: check every eligible candidate for an exact write before
			// running changed-write refusal, so an earlier non-exact candidate
			// (e.g. U0-0) never refuses when a later bucket peer (U0-1) is an
			// exact match. Keep spent peers in spentCands so strong owner-field
			// filtering still sees exhausted owners and never hands a call to a
			// different customer's unspent recording, and track spentExact so an
			// exact re-call of an already-served write still narrows to it.
			for _, recIdx := range candList {
				meta, okMeta := idx.RecMeta(recIdx)
				if liveLoginHasOwn && okMeta && metaLoginDiffers(meta.LoginHash) {
					continue
				}
				if hasCurPause && okMeta && meta.PauseIdx >= 0 {
					if outside && int(meta.PauseIdx) != curPause {
						if len(otherPauseExact) < mysqlBigShapeWindowCap {
							otherPauseExact = append(otherPauseExact, recIdx)
						}
						continue
					}
					if !outside && int(meta.PauseIdx) > curPause+1 {
						skippedLaterPause++
						continue
					}
				}
				name := idx.RecName(recIdx)
				if name == "" {
					continue
				}
				m, herr := hydrateOne(name)
				if herr != nil {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
				}
				if m == nil {
					sawUnwindowedWrite = true
					continue
				}
				sawCandidate = true
				if outside && mysqlOutsideWriteBelongsToAnyTest(mockDb, m) {
					continue
				}
				// Bare-OK and timestamp-only no-data writes stay repeatable via
				// OutsidePauseAsToday even when the matching rows were already
				// served; data-bearing writes keep spent candidates for
				// owner-field proof and exact-match fallback.
				recLoginHash := loginHash
				if okMeta {
					recLoginHash = meta.LoginHash
				}
				recHasData := mysqlShapeHasDataForLogin(idx, recLoginHash)
				if recHasData && isSpent(name) {
					if spentExact == nil && (!hasSG || !sg.MockSpent(name)) && isExactWrite(m) {
						spentExact = m
					}
					spentCands = append(spentCands, m)
					continue
				}
				if isExactWrite(m) {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketNarrowed, candidates: []*models.Mock{m}}
				}
				eligible = append(eligible, sbCand{recIdx: recIdx, meta: meta, okMeta: okMeta, name: name, m: m})
			}
			if spentExact != nil {
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketNarrowed, candidates: []*models.Mock{spentExact}}
			}
			if len(eligible) > 0 {
				allCands := make([]*models.Mock, 0, len(eligible)+len(spentCands)+1)
				for _, ec := range eligible {
					allCands = append(allCands, ec.m)
				}
				allCands = append(allCands, spentCands...)
				ec := eligible[0]
				effLoginHash := loginHash
				if ec.okMeta {
					effLoginHash = ec.meta.LoginHash
				}
				// When ShapeBucketIndex narrowed a 1-copy bucket to a single
				// candidate, probe one unmarked out-of-bucket peer from idx so
				// DecideOutsideChangedCall sees >= 2 recordings. Check
				// res.Candidates (not post-strip candList) and skip marked
				// recordings so stripped marked peers are never re-injected;
				// multi-copy buckets (len >= 2) need 0 extra loads because
				// ShapeBucketIndex carries per-login answer diversity and
				// whole-shape slot variance directly on idx.
				if len(allCands) < 2 && idx.NumRecs >= 2 {
					peer, perr := mysqlProbeOutOfBucketWritePeer(
						mockDb, idx, shapeKey, ec.recIdx, res.Candidates, effLoginHash,
						outside, false, hasCurPause, curPause, sched, hasOpenWin, openWin, hydrateOne,
					)
					if perr != nil {
						return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
					}
					if peer != nil {
						allCands = append(allCands, peer)
					}
				}
				wholeShapeHasData := mysqlShapeHasDataForLogin(idx, effLoginHash)
				wholeShapeSlotVaries := idx.LoginSlotVaries(effLoginHash)
				var pm *models.Mock
				var pauseRef bool
				if outside {
					pm, pauseRef = pickMySQLOutsideChangedWriteMockWithPauseHint(
						ctx, mockDb, gate, allCands, liveSQL, req, liveParams, decodeCtx, outsideSecondLookEval, wholeShapeHasData, wholeShapeSlotVaries,
					)
				} else {
					var outcome mysqlOutsidePauseOutcome
					pm, outcome = decideMySQLOutsidePauseMockWithHint(
						ctx, mockDb, gate, allCands, liveSQL, req, liveParams, decodeCtx, true, true, outsideSecondLookEval, wholeShapeHasData, wholeShapeSlotVaries,
					)
					pauseRef = outcome == mysqlOutsidePauseRefused
					if pm == nil && outcome == mysqlOutsidePauseFallbackReleased {
						return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
					}
				}
				if pm != nil {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketServed, served: pm}
				}
				if pauseRef {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
				}
			}
			for _, recIdx := range otherPauseExact {
				name := idx.RecName(recIdx)
				if name == "" {
					continue
				}
				recLoginHash := loginHash
				if oMeta, okO := idx.RecMeta(recIdx); okO {
					if liveLoginHasOwn && metaLoginDiffers(oMeta.LoginHash) {
						continue
					}
					recLoginHash = oMeta.LoginHash
				}
				recHasData := mysqlShapeHasDataForLogin(idx, recLoginHash)
				if recHasData && isSpent(name) {
					continue
				}
				m, herr := hydrateOne(name)
				if herr != nil {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
				}
				if m == nil {
					sawUnwindowedWrite = true
					continue
				}
				if outside && mysqlOutsideWriteBelongsToAnyTest(mockDb, m) {
					continue
				}
				if isExactWrite(m) {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketNarrowed, candidates: []*models.Mock{m}}
				}
			}
			if !sawCandidate && sawUnwindowedWrite && !mysqlReqIsNonExactForUnwindowed(mockDb, req, liveSQL, decodeCtx, idx, liveSlots) {
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
			}
			if !outside && hasCurPause && skippedLaterPause > 0 && !sawCandidate {
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
			}
			if !atAppStart && (sawCandidate || bigShapeNoWalk) {
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
			}
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
		}
		calMarkedRetryDone := false
		for !res.GiantBucket && len(res.Candidates) > 0 {
			out := make([]*models.Mock, 0, len(res.Candidates))
			var unmarkedOut []*models.Mock
			anyUnmarked := false
			hasMarkedNonDate := false
			sawUnwindowed := false
			for _, recIdx := range res.Candidates {
				name := idx.RecName(recIdx)
				if name == "" {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
				}
				var m *models.Mock
				var herr error
				if !atAppStart && isMySQLShapeMarkedName(mockDb, shapeKey, name) {
					m, herr = hydrateMySQLShapeMarkedShared(ctx, mockDb, shapeKey, curPause, outside, name, hydrateOne)
				} else {
					m, herr = hydrateOne(name)
				}
				if herr != nil {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
				}
				if m == nil {
					// In big-shape ExactPoolWindow replay, hydrateOne returns
					// (nil, nil) when a recording belongs to another pause outside
					// the active window. Skip it ONLY when the live call is proven
					// non-exact (e.g. moved date); a byte-equal call must stay
					// visible across pauses.
					if bigShapeNoWalk && mysqlReqIsNonExactForUnwindowed(mockDb, req, liveSQL, decodeCtx, idx, liveSlots) {
						if !isMySQLShapeMarkedName(mockDb, shapeKey, name) {
							sawUnwindowed = true
						}
						continue
					}
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
				}
				isMarked := mysqlMockHasRequestMaskOrNoise(m)
				if !isMarked {
					anyUnmarked = true
				}
				// With a test open (or outside), a noise-marked recording belonging
				// to another test window never answers anything.
				if isMarked && mysqlMockBelongsToOtherTest(m, outside, sched, hasOpenWin, openWin) {
					continue
				}
				out = append(out, m)
				if mysqlMockHasNonDateReqNoise(m, isQueryReq, liveSlots) {
					hasMarkedNonDate = true
				} else {
					unmarkedOut = append(unmarkedOut, m)
				}
			}
			// If a read carries a calendar unit (day_of_week/month/hour) and ONLY
			// noise-marked recordings came back, a single marked recording in
			// idx.Undecided hid NeverRecorded and skipped the moved-calendar retry.
			// Re-query once with RefuseUnclearOff so unmarked recordings of the
			// same key still surface; if that retry still returns only marked
			// peers, narrow to those marked peers directly without SlowPath.
			if !anyUnmarked && !calMarkedRetryDone &&
				qOpts.RefuseUnclear != integrations.ShapeBucketRefuseUnclearOff &&
				mysqlLiveHasCalendarSlot(req, liveSQL, liveParams, liveSlots) {
				calMarkedRetryDone = true
				qOpts.RefuseUnclear = integrations.ShapeBucketRefuseUnclearOff
				res = idx.Query(liveSlots, qOpts)
				if res.UseSlowPath {
					mysqlShapeBucketSlowPathCalls.Add(1)
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
				}
				if res.NeverRecorded {
					if !atAppStart {
						return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
					}
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
				}
				if res.GiantBucket {
					break
				}
				continue
			}
			// A noise mark on a non-date/ID slot lets a marked recording answer a
			// never-recorded ID, never an ID recorded elsewhere in the set (even
			// when that recording is hidden in a closed test window, outside the
			// active pause window, or filtered out by an unfitting date). Strip
			// non-date-marked peers whenever the ID is recorded elsewhere.
			if hasMarkedNonDate {
				recordedElsewhere := len(unmarkedOut) > 0 || sawUnwindowed
				if !recordedElsewhere && !atAppStart {
					recordedElsewhere = mysqlLiveUUIDRecordedElsewhere(mockDb, idx, shapeKey, liveSlots, qOpts)
				}
				if recordedElsewhere {
					out = unmarkedOut
				}
			}
			if len(out) == 0 {
				if !atAppStart {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
				}
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
			}
			if !anyUnmarked && !atAppStart {
				out = shareMySQLMarkedReadSlice(mockDb, shapeKey, curPause, outside, out)
			}
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketNarrowed, candidates: out}
		}
	}
	if res.GiantBucket {
		// At app start on a giant write cohort (e.g. >4,096 distinct JSON
		// payloads falling into one unbucketable giant bucket), sampling only
		// the first 2 recordings in arbitrary order either serves a foreign
		// customer in normal mode or refuses an exact match in strict mode.
		// Fall back to the full matcher (or pre-verified narrow cohort) instead.
		if atAppStart && isWrite {
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
		}
		var calReadSlots []int
		var compoundSlots []int
		var indexedCompoundReadSlots []int
		hasCalWeekdayNameSlot := false
		needScalarBatchedFallback := false
		// Count non-null, non-redacted compound JSON slots in the base prefix
		// so each raw compound slot p maps cleanly to its fixed 3-slot virtual
		// group [virtBase, virtBase+1, virtBase+2] appended by
		// appendMySQLCompoundJSONUUIDSlots.
		totalCompound := 0
		for _, sl := range liveSlots {
			if sl.IsNullOrAbsent {
				continue
			}
			tr := strings.TrimSpace(sl.Value)
			if !isAutoLearnRedactedPlaceholder(tr) && mysqlSlotValueIsListOrCompound(tr) {
				totalCompound++
			}
		}
		baseSlotCount := len(liveSlots) - 3*totalCompound
		if baseSlotCount < 0 {
			baseSlotCount = len(liveSlots)
		}
		compoundOrd := 0
		for p, sl := range liveSlots {
			if p >= baseSlotCount {
				// Virtual compound-JSON UUID slots appended by
				// appendMySQLCompoundJSONUUIDSlots are already accounted for
				// by their owning base slot (< baseSlotCount) via either
				// indexedCompoundReadSlots or compoundSlots.
				break
			}
			if idx.PosDroppedForSize(p) {
				if !isWrite {
					mysqlShapeBucketSlowPathCalls.Add(1)
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
				}
				continue
			}
			if sl.Class == integrations.ShapeBucketSlotUnsafe || idx.PosUnsafe(p) {
				tr := strings.TrimSpace(sl.Value)
				if !sl.IsNullOrAbsent && !isAutoLearnRedactedPlaceholder(tr) && mysqlSlotValueIsListOrCompound(tr) {
					virtBase := baseSlotCount + compoundOrd*3
					compoundOrd++
					indexedByVirtual := virtBase+2 < len(liveSlots) &&
						virtBase+2 < idx.NumSlots &&
						!idx.PosDroppedForSize(virtBase+1) &&
						!idx.PosDroppedForSize(virtBase+2) &&
						liveSlots[virtBase].Class == integrations.ShapeBucketSlotPlain &&
						liveSlots[virtBase+1].Class == integrations.ShapeBucketSlotUUID &&
						(!idx.PosUnsafe(virtBase+1) || idx.PosPreferUUID(virtBase+1)) &&
						(liveSlots[virtBase+2].IsNullOrAbsent || !idx.PosUnsafe(virtBase+2) || idx.PosPreferUUID(virtBase+2))
					if indexedByVirtual {
						if !isWrite {
							indexedCompoundReadSlots = append(indexedCompoundReadSlots, p)
						}
						continue
					}
					compoundSlots = append(compoundSlots, p)
					continue
				}
				if mysqlSlotValueIsListOrCompound(tr) {
					compoundSlots = append(compoundSlots, p)
					continue
				}
				if !isWrite {
					if !mysqlGiantReadSlotIsCalendarOrBootUUID(req, liveSQL, liveParams, p, sl, atAppStart) {
						if sl.Class == integrations.ShapeBucketSlotUUID {
							mysqlShapeBucketSlowPathCalls.Add(1)
							return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
						}
						needScalarBatchedFallback = true
						continue
					}
					if mysqlGiantReadSlotIsCalendar(req, liveSQL, liveParams, p, sl) {
						calReadSlots = append(calReadSlots, p)
						if isMySQLWeekdayName(strings.TrimSpace(sl.Value)) {
							hasCalWeekdayNameSlot = true
						}
					}
				}
			}
		}
		if !isWrite && len(compoundSlots) > 0 {
			if atAppStart || !bigShapeNoWalk || !idx.Complete || idx.Truncated || streamFn == nil {
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
			}
			if useBodyKey && hydrateOne != nil {
				sgBK, hasSGBK := mockDb.(integrations.StagingGenerations)
				isSpentBK := func(name string) bool {
					if name == "" {
						return false
					}
					return isMySQLOutsideUsedByEitherLedger(mockDb, name) ||
						isMySQLMockServedInReplay(mockDb, name) ||
						mysqlStoreOutsideUsed(mockDb, name) ||
						(hasSGBK && sgBK.MockSpent(name))
				}
				if bkCands, bkHandled := tryMySQLBodyKeyNarrow(
					ctx, logger, mockDb, bkCfg,
					req, liveSQL, liveParams, loginHash,
					isSpentBK, isHidden, hydrateOne,
				); bkHandled {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketNarrowed, candidates: bkCands}
				}
			}
			return mysqlRunCompoundJSONBatchedFallback(
				ctx, mockDb, idx, shapeKey, tag, now, appZone, false, outside,
				scope, liveSlots, compoundSlots, streamFn, isHidden, hasRedaction, hydrateOne,
			)
		}
		if !isWrite && needScalarBatchedFallback {
			if !atAppStart && bigShapeNoWalk && idx.Complete && !idx.Truncated && streamFn != nil {
				isQueryReq := req.Header != nil && req.Header.Type == comQuery
				return mysqlRunScalarWindowBatchedFallback(
					ctx, mockDb, decodeCtx, idx, shapeKey, tag, now, appZone, false, isQueryReq, outside,
					scope, liveSlots, baseSlotCount, calReadSlots, baseOpts, res.OwnedByRecordedUUID, qOpts, streamFn, isHidden, hasRedaction, hydrateOne, userBodyNoise,
				)
			}
			if !atAppStart {
				mysqlShapeBucketSlowPathCalls.Add(1)
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
			}
		}
		if isWrite && (idx.AllAnswersHaveData || mysqlShapeHasDataForLogin(idx, loginHash)) && len(compoundSlots) > 0 && !atAppStart && bigShapeNoWalk && idx.Complete && !idx.Truncated && streamFn != nil {
			bfRes := mysqlRunCompoundJSONBatchedFallback(
				ctx, mockDb, idx, shapeKey, tag, now, appZone, true, outside,
				scope, liveSlots, compoundSlots, streamFn, isHidden, hasRedaction, hydrateOne,
			)
			switch bfRes.outcome {
			case mysqlShapeBucketNarrowed, mysqlShapeBucketSlowPath:
				return bfRes
			case mysqlShapeBucketRefused:
				if !outside || idx.AllEchoID {
					return bfRes
				}
			}
		}
		if isWrite && !atAppStart && bigShapeNoWalk {
			// Writes with a new weekday (number or English weekday name,
			// fitting or misfitting) are always refused by dynamicval. Check
			// ProbeSlotValuePresence in O(1) before scanning the giant bucket.
			if pres := idx.ProbeSlotValuePresence(liveSlots, qOpts); pres.Usable {
				for p, st := range pres.States {
					if st == integrations.ShapeBucketSlotPresenceAbsent && p < len(liveSlots) &&
						mysqlWriteSlotIsHardRefusalWeekday(liveSlots[p]) {
						return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
					}
				}
			}
		}
		if isWrite && !atAppStart && !now.IsZero() && bigShapeNoWalk {
			// When a live write carries a calendar-only date more than 400 days
			// from now (far outside any clock shift or fixed-offset date window)
			// and the complete index proves zero recordings exist within +/-1 day,
			// refuse directly without loading recordings.
			const farCalendarCutoff = 400 * 24 * time.Hour
			for slotPos, sl := range liveSlots {
				if sl.IsNullOrAbsent || sl.Class != integrations.ShapeBucketSlotDate {
					continue
				}
				lt, okDate := parseMySQLCalendarDate(sl.Value)
				if !okDate {
					continue
				}
				dNow := lt.Sub(now)
				if dNow < 0 {
					dNow = -dNow
				}
				if dNow <= farCalendarCutoff {
					continue
				}
				lDay := int32(lt.UTC().Unix() / 86400)
				if hits, complete := idx.ProbeDateDayRangeComplete(slotPos, lDay-1, lDay+1); complete && len(hits) == 0 {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
				}
			}
		}
		sg, hasSG := mockDb.(integrations.StagingGenerations)
		isSpent := func(name string) bool {
			if name == "" {
				return false
			}
			return isMySQLOutsideUsedByEitherLedger(mockDb, name) ||
				isMySQLMockServedInReplay(mockDb, name) ||
				mysqlStoreOutsideUsed(mockDb, name) ||
				(hasSG && sg.MockSpent(name))
		}
		var picked *models.Mock
		var served *models.Mock
		_, giantLiveLoginHasOwn := idx.LoginAnswerHasData(loginHash)
		if loginHash == 0 && decodeCtx != nil && (decodeCtx.DatabaseUnknown || decodeCtx.UsernameUnknown) {
			giantLiveLoginHasOwn = false
		}
		giantSawDataLogin := false
		var seenCalWeekdayNames map[string]struct{}
		skippedLaterPause := 0
		sawCandidate := false
		sawUnwindowed := false
		sawCompoundMismatch := false
		var markedReadCands []*models.Mock
		allowAnyPause := false
		pickLatestPresent := false
		maxLooks := 0
		if bigShapeNoWalk {
			maxLooks = mysqlBigShapeWindowCap
		}
		tryGiant := func(recIdx uint32, name string, meta integrations.ShapeBucketRecMeta) (integrations.ShapeBucketClaimStatus, error) {
			if isWrite && giantLiveLoginHasOwn && metaLoginDiffers(meta.LoginHash) {
				return integrations.ShapeBucketClaimSkipCaller, nil
			}
			if !allowAnyPause && hasCurPause && meta.PauseIdx >= 0 {
				if outside && int(meta.PauseIdx) != curPause {
					return integrations.ShapeBucketClaimSkipCaller, nil
				}
				// Inside an open test, recordings in T_cur's own window
				// can share PauseIdx == curPause+1 with the immediately
				// following pause; skip strictly later pauses (> curPause+1)
				// without hydration and let decideMySQLOutsidePauseMock
				// check openWin vs later-pause on PauseIdx == curPause+1.
				if !outside && int(meta.PauseIdx) > curPause+1 {
					skippedLaterPause++
					return integrations.ShapeBucketClaimSkipCaller, nil
				}
			}
			var m *models.Mock
			var herr error
			if !isWrite && !atAppStart && isMySQLShapeMarkedName(mockDb, shapeKey, name) {
				m, herr = hydrateMySQLShapeMarkedShared(ctx, mockDb, shapeKey, curPause, outside, name, hydrateOne)
			} else {
				m, herr = hydrateOne(name)
			}
			if herr != nil {
				return integrations.ShapeBucketClaimStop, herr
			}
			if m == nil {
				if !isMySQLShapeMarkedName(mockDb, shapeKey, name) {
					sawUnwindowed = true
				}
				return integrations.ShapeBucketClaimSkipCaller, nil
			}
			if mysqlMockHasRequestMaskOrNoise(m) &&
				mysqlMockBelongsToOtherTest(m, outside, sched, hasOpenWin, openWin) {
				return integrations.ShapeBucketClaimSkipCaller, nil
			}
			if !allowAnyPause && !outside && hasCurPause && int(meta.PauseIdx) == curPause+1 {
				at := models.PlaceOf(m)
				if !hasOpenWin || openWin.Start.IsZero() || openWin.End.IsZero() || at.IsZero() || at.Before(openWin.Start) || at.After(openWin.End) {
					skippedLaterPause++
					return integrations.ShapeBucketClaimSkipCaller, nil
				}
			}
			sawCandidate = true
			if !isWrite {
				// Never pick a noise-marked read unchecked inside tryGiant
				// Filter by unmarked scalar slots right
				// here and collect up to 64 fitting marked reads for full
				// comparison once per call (if >64 looks hit WindowEnded,
				// route to ONE shared batched pass, never per-caller SlowPath).
				if mysqlMockHasRequestMaskOrNoise(m) {
					isQueryReq := req.Header != nil && req.Header.Type == comQuery
					if !pickLatestPresent && len(markedReadCands) < mysqlBigShapeWindowCap &&
						mysqlMarkedReadFitsUnmarkedSlotsWithDb(mockDb, m, isQueryReq, scope, liveSlots, baseSlotCount, calReadSlots, baseOpts, userBodyNoise) {
						markedReadCands = append(markedReadCands, m)
					}
					return integrations.ShapeBucketClaimSkipCaller, nil
				}
				if len(calReadSlots) > 0 {
					recEx := extractMySQLShapeBucketRec(m, scope)
					if !mysqlGiantReadCalendarSlotsFit(recEx.Slots, liveSlots, calReadSlots, m, baseOpts, &seenCalWeekdayNames) {
						return integrations.ShapeBucketClaimSkipCaller, nil
					}
				}
				for _, cp := range indexedCompoundReadSlots {
					recRaw, okRaw := mysqlExtractCompoundSlotString(m, cp)
					if !okRaw {
						sawCompoundMismatch = true
						return integrations.ShapeBucketClaimSkipCaller, nil
					}
					liveRaw := strings.TrimSpace(liveSlots[cp].Value)
					if !strings.EqualFold(recRaw, liveRaw) {
						var a, b any
						if json.Unmarshal([]byte(recRaw), &a) != nil || json.Unmarshal([]byte(liveRaw), &b) != nil || !reflect.DeepEqual(a, b) {
							sawCompoundMismatch = true
							return integrations.ShapeBucketClaimSkipCaller, nil
						}
					}
				}
				if !newMySQLMayServeGate(mockDb, req, liveSQL, liveParams, userBodyNoise, nil).Allow(m) {
					return integrations.ShapeBucketClaimSkipCaller, nil
				}
				picked = m
				if pickLatestPresent {
					return integrations.ShapeBucketClaimSkipCaller, nil
				}
				return integrations.ShapeBucketClaimWonKeepUnspent, nil
			}
			if outside && mysqlOutsideWriteBelongsToAnyTest(mockDb, m) {
				return integrations.ShapeBucketClaimSkipCaller, nil
			}
			// Judge with MySQL's own matcher AND win the authoritative store
			// claim BEFORE returning ShapeBucketClaimWon. Always supply a
			// same-login witness peer when idx.NumRecs >= 2 so
			// DecideOutsideChangedCall / DecideInOpenTestOutsideChangedCall
			// evaluates the real multi-recording pause & no-data rules rather
			// than returning OutsidePauseFallbackReleased on a singleton slice.
			cands := []*models.Mock{m}
			effLoginHash := meta.LoginHash
			if idx.NumRecs >= 2 {
				peer, perr := mysqlProbeOutOfBucketWritePeer(
					mockDb, idx, shapeKey, recIdx, nil, effLoginHash,
					outside, allowAnyPause, hasCurPause, curPause, sched, hasOpenWin, openWin, hydrateOne,
				)
				if perr != nil {
					return integrations.ShapeBucketClaimStop, perr
				}
				if peer != nil {
					cands = append(cands, peer)
				}
			}
			wholeShapeHasData := mysqlShapeHasDataForLogin(idx, effLoginHash)
			wholeShapeSlotVaries := idx.LoginSlotVaries(effLoginHash)
			if wholeShapeHasData && !mysqlOutsideAuthDiffers(mockDb, m, decodeCtx) {
				giantSawDataLogin = true
			}
			var pm *models.Mock
			if outside {
				pm, _ = pickMySQLOutsideChangedWriteMockWithPauseHint(
					ctx, mockDb, gate, cands, liveSQL, req, liveParams, decodeCtx, outsideSecondLookEval, wholeShapeHasData, wholeShapeSlotVaries,
				)
			} else {
				pm, _ = decideMySQLOutsidePauseMockWithHint(
					ctx, mockDb, gate, cands, liveSQL, req, liveParams, decodeCtx, true, true, outsideSecondLookEval, wholeShapeHasData, wholeShapeSlotVaries,
				)
			}
			if pm != nil {
				served = pm
				return integrations.ShapeBucketClaimWon, nil
			}
			return integrations.ShapeBucketClaimSkipCaller, nil
		}
		firstQOpts := qOpts
		if hasCurPause && (outside || !isWrite) {
			firstQOpts.PresentPauseOnly = true
		}
		wrapQOpts := qOpts
		wrapQOpts.PresentPauseOnly = false
		var (
			claimRes integrations.ShapeBucketClaimResult
			claimErr error
		)
		if !isWrite {
			claimRes, claimErr = idx.ClaimNextOrderedDetailed(
				ctx,
				res.BucketSig,
				liveSlots,
				firstQOpts,
				integrations.ShapeBucketClaimOpts{RepeatableRead: true, MaxLooks: maxLooks},
				isSpent,
				tryGiant,
			)
			if !claimRes.Won && claimErr == nil && picked == nil && hasCurPause &&
				(claimRes.Outcome == integrations.ShapeBucketClaimOutcomeAllSpent ||
					claimRes.Outcome == integrations.ShapeBucketClaimOutcomeSkippedAll ||
					(len(calReadSlots) > 0 && claimRes.Outcome == integrations.ShapeBucketClaimOutcomeWindowEnded)) {
				// Present pause has no unspent matching read left: repeat the
				// LAST matching recording in the present pause (unused present
				// -> last used present -> older) before wrapping to older pauses.
				pickLatestPresent = true
				claimRes, claimErr = idx.ClaimNextOrderedDetailed(
					ctx,
					res.BucketSig,
					liveSlots,
					firstQOpts,
					integrations.ShapeBucketClaimOpts{RepeatableRead: true, MaxLooks: 0},
					nil,
					tryGiant,
				)
				pickLatestPresent = false
			}
			if !claimRes.Won && claimErr == nil && picked == nil &&
				(claimRes.Outcome == integrations.ShapeBucketClaimOutcomeAllSpent ||
					claimRes.Outcome == integrations.ShapeBucketClaimOutcomeNoCandidates ||
					claimRes.Outcome == integrations.ShapeBucketClaimOutcomeSkippedAll ||
					(hasCurPause && len(calReadSlots) > 0 && claimRes.Outcome == integrations.ShapeBucketClaimOutcomeWindowEnded)) {
				// Present pause has no matching read at all: wrap once to
				// older pauses in recorded order as a repeatable read.
				allowAnyPause = true
				claimRes, claimErr = idx.ClaimNextOrderedDetailed(
					ctx,
					res.BucketSig,
					liveSlots,
					wrapQOpts,
					integrations.ShapeBucketClaimOpts{RepeatableRead: true, MaxLooks: maxLooks},
					nil,
					tryGiant,
				)
			}
		} else {
			claimRes, claimErr = idx.ClaimNextOrderedDetailed(
				ctx,
				res.BucketSig,
				liveSlots,
				firstQOpts,
				integrations.ShapeBucketClaimOpts{MaxLooks: maxLooks},
				isSpent,
				tryGiant,
			)
			giantHasData := mysqlShapeHasDataForLogin(idx, loginHash) || (!giantLiveLoginHasOwn && giantSawDataLogin)
			if !giantHasData && !claimRes.Won && claimErr == nil && served == nil &&
				(claimRes.Outcome == integrations.ShapeBucketClaimOutcomeAllSpent ||
					claimRes.Outcome == integrations.ShapeBucketClaimOutcomeNoCandidates ||
					claimRes.Outcome == integrations.ShapeBucketClaimOutcomeSkippedAll ||
					(outside && claimRes.Outcome == integrations.ShapeBucketClaimOutcomeWindowEnded) ||
					(!outside && claimRes.Outcome == integrations.ShapeBucketClaimOutcomeWindowEnded && !sawCandidate && skippedLaterPause > 0)) {
				// Present pause (or pauses <= curPause+1 in an open test) has no
				// unspent matching bare-OK writes left: wrap once to the front
				// in recorded order via non-consuming repeatable lookup so lock
				// renewals keep answering past the recorded count. In an open
				// test keep allowAnyPause=false so strictly later pauses
				// (> curPause+1) are never served.
				allowAnyPause = outside
				skippedLaterPause = 0
				claimRes, claimErr = idx.ClaimNextOrderedDetailed(
					ctx,
					res.BucketSig,
					liveSlots,
					wrapQOpts,
					integrations.ShapeBucketClaimOpts{RepeatableRead: true, MaxLooks: maxLooks},
					nil,
					tryGiant,
				)
			}
		}
		if claimErr != nil {
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
		}
		if isWrite && claimRes.Won && served != nil {
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketServed, served: served}
		}
		if !isWrite && (claimRes.Won || picked != nil) && picked != nil {
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketNarrowed, candidates: []*models.Mock{picked}}
		}
		if !isWrite && sawCompoundMismatch {
			// A virtual-UUID-indexed compound JSON read whose raw JSON
			// differed (e.g. fresh request_id beside a recorded customer UUID,
			// clock-shifted date inside JSON, reordered nested list, or
			// noise-marked sibling field) must never be hard-refused by the
			// strict reflect.DeepEqual check in tryGiant: try the shared
			// BodyKeyIndex first (O(1) bounded loads) before handing off to
			// batched fallback / full matcher so dynamicval decides.
			if useBodyKey && hydrateOne != nil && !atAppStart && bigShapeNoWalk && idx.Complete && !idx.Truncated && streamFn != nil {
				if bkCands, bkHandled := tryMySQLBodyKeyNarrow(
					ctx, logger, mockDb, bkCfg,
					req, liveSQL, liveParams, loginHash,
					isSpent, isHidden, hydrateOne,
				); bkHandled {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketNarrowed, candidates: bkCands}
				}
			}
			if !atAppStart && bigShapeNoWalk && idx.Complete && !idx.Truncated && streamFn != nil {
				return mysqlRunCompoundJSONBatchedFallback(
					ctx, mockDb, idx, shapeKey, tag, now, appZone, false, outside,
					scope, liveSlots, indexedCompoundReadSlots, streamFn, isHidden, hasRedaction, hydrateOne,
				)
			}
			mysqlShapeBucketSlowPathCalls.Add(1)
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
		}
		if !isWrite && claimRes.Outcome != integrations.ShapeBucketClaimOutcomeWindowEnded && len(markedReadCands) > 0 {
			// Compare ONLY the marked recordings in recorded
			// order via match.go (never walking the unmarked cohort on SlowPath),
			// stripping non-date-marked peers if the live UUID is recorded elsewhere.
			isQueryReq := req.Header != nil && req.Header.Type == comQuery
			hasMarkedNonDate := false
			var dateOnlyMarked []*models.Mock
			for _, mm := range markedReadCands {
				if mysqlMockHasNonDateReqNoise(mm, isQueryReq, liveSlots) {
					hasMarkedNonDate = true
				} else {
					dateOnlyMarked = append(dateOnlyMarked, mm)
				}
			}
			candsOut := markedReadCands
			if hasMarkedNonDate {
				recordedElsewhere := sawUnwindowed
				if !recordedElsewhere && !atAppStart {
					recordedElsewhere = mysqlLiveUUIDRecordedElsewhere(mockDb, idx, shapeKey, liveSlots, qOpts)
				}
				if recordedElsewhere {
					candsOut = dateOnlyMarked
				}
			}
			if len(candsOut) == 0 {
				if !atAppStart {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
				}
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
			}
			if !atAppStart {
				candsOut = shareMySQLMarkedReadSlice(mockDb, shapeKey, curPause, outside, candsOut)
			}
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketNarrowed, candidates: candsOut}
		}
		if claimRes.Outcome == integrations.ShapeBucketClaimOutcomeWindowEnded {
			// WindowEnded is never a refusal:
			// every caller reaching look 64 continues via the shared batched
			// fallback pass (or full slow path when streaming is unavailable).
			if isWrite && (idx.AllAnswersHaveData || mysqlShapeHasDataForLogin(idx, loginHash)) && len(compoundSlots) > 0 {
				if atAppStart || !bigShapeNoWalk || !idx.Complete || idx.Truncated || streamFn == nil {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
				}
				bfRes := mysqlRunCompoundJSONBatchedFallback(
					ctx, mockDb, idx, shapeKey, tag, now, appZone, true, outside,
					scope, liveSlots, compoundSlots, streamFn, isHidden, hasRedaction, hydrateOne,
				)
				if bfRes.outcome != mysqlShapeBucketRefused || !outside || idx.AllEchoID {
					return bfRes
				}
			}
			// For mixed English weekday names (not indexed by posPreferNumber),
			// fall back to the slow path if multiple distinct weekday names were
			// observed in the window so a later weekday block is never missed.
			if !isWrite && hasCalWeekdayNameSlot && len(seenCalWeekdayNames) >= 2 {
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
			}
			if !atAppStart && bigShapeNoWalk && idx.Complete && !idx.Truncated && streamFn != nil {
				isQueryReq := req.Header != nil && req.Header.Type == comQuery
				winStreamFn := streamFn
				// When the complete index already proved
				// zero unmarked recordings match a non-date safe slot (e.g.
				// 300 noise-marked reads on a 15k-read shape), stream ONLY
				// noise-marked recordings via RangeRecordedSetByKeys instead
				// of scanning all 15k unmarked recordings from disk.
				if !isWrite && !hasRedaction && len(calReadSlots) == 0 && len(scope.shapeNoise) > 0 {
					if pres := idx.ProbeSlotValuePresence(liveSlots, qOpts); pres.Usable {
						unmarkedImpossible := false
						for p, st := range pres.States {
							if st == integrations.ShapeBucketSlotPresenceAbsent && p < baseSlotCount &&
								liveSlots[p].Class != integrations.ShapeBucketSlotDate {
								unmarkedImpossible = true
								break
							}
						}
						if unmarkedImpossible {
							rootDb := unwrapMySQLRootMockDb(mockDb)
							if rootDb == nil {
								rootDb = mockDb
							}
							winStreamFn = func(bctx context.Context, sk string, hr bool, visit func(m *models.Mock) bool) error {
								seen := make(map[string]struct{}, 64)
								usedIdx, rerr := integrations.RangeRecordedSetByKeys(rootDb, models.MySQL, []string{mysqlReqBodyNoiseKey, mysqlWholeMockNoiseKey}, func(name string, load func() (*models.Mock, error)) bool {
									if bctx != nil && bctx.Err() != nil {
										return false
									}
									if name != "" {
										if _, dup := seen[name]; dup {
											return true
										}
										seen[name] = struct{}{}
									}
									m, lerr := load()
									if lerr != nil || m == nil {
										return true
									}
									if rk, ok := mysqlShapeBucketKeyForRec(m, hr); ok && rk == sk {
										return visit(m)
									}
									return true
								})
								if rerr != nil {
									return rerr
								}
								if usedIdx {
									return nil
								}
								return streamFn(bctx, sk, hr, visit)
							}
						}
					}
				}
				return mysqlRunScalarWindowBatchedFallback(
					ctx, mockDb, decodeCtx, idx, shapeKey, tag, now, appZone, isWrite, isQueryReq, outside,
					scope, liveSlots, baseSlotCount, calReadSlots, baseOpts, res.OwnedByRecordedUUID, qOpts, winStreamFn, isHidden, hasRedaction, hydrateOne, userBodyNoise,
				)
			}
			mysqlShapeBucketSlowPathCalls.Add(1)
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
		}
		if isWrite && !outside && hasCurPause && skippedLaterPause > 0 && !sawCandidate && !claimRes.Won {
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
		}
		if isWrite && !atAppStart && giantLiveLoginHasOwn && !claimRes.Won && mysqlShapeHasDataForLogin(idx, loginHash) {
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
		}
		if bigShapeNoWalk {
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
		}
		// Small shapes (<= 256) and app start fall back cleanly to the slow
		// path so every candidate is judged as today.
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	if bigShapeNoWalk {
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
	}
	return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
}

func isMySQLBeforeFirstTest(mockDb integrations.MockMemDb, openTestName string) bool {
	if mockDb == nil || openTestName != "" {
		return false
	}
	if cr := integrations.MarkCallRound(mockDb); cr.Read() {
		if cr.BeforeFirstTest() {
			return true
		}
		if cr.InTest() || cr.Test() != "" {
			return false
		}
	}
	if b, ok := mockDb.(integrations.BeforeFirstTestChecker); ok && b.BeforeFirstTest() {
		return true
	}
	if root := unwrapMySQLRootMockDb(mockDb); root != nil && root != mockDb {
		if b, ok := root.(integrations.BeforeFirstTestChecker); ok && b.BeforeFirstTest() {
			return true
		}
	}
	if !mockDb.IsTestWindowActive() {
		placer, ok := mockDb.(integrations.RunPlacer)
		if (!ok || placer == nil) && unwrapMySQLRootMockDb(mockDb) != nil {
			placer, ok = unwrapMySQLRootMockDb(mockDb).(integrations.RunPlacer)
		}
		if ok && placer != nil && placer.RunPlace().Reached == 0 {
			return true
		}
	}
	return false
}

func isMySQLWeekdayName(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday",
		"mon", "tue", "wed", "thu", "fri", "sat", "sun":
		return true
	}
	return false
}

func mysqlSlotCanEchoID(rv string) bool {
	if looksLikeMySQLUUID36(rv) || looksLikeMySQLRawBinary16(rv) {
		return true
	}
	t := strings.TrimSpace(rv)
	return len(t) >= 4 && !mysqlValueLooksLikeClockDateOrTime(t)
}

// mysqlStreamWholeRecordedSetForShape streams every non-private recording of
// shapeKey across the entire staged set using RangeAllRecordedSetByKeys (with
// RangeAllRecordedSet fallback when the key index is unavailable). Returns
// usedWhole=true when the store answered via the whole staged set. Any context
// cancellation or per-recording load error aborts the stream and is returned
// so GetOrBuildShapeBucketIndex never publishes a partial index.
func mysqlStreamAppStartWindowCohortForShape(
	bctx context.Context,
	mockDb integrations.MockMemDb,
	mysqlWinKeys []string,
	shapeKey string,
	hasRedaction bool,
	visit func(m *models.Mock) bool,
	streamResidentFn func(bctx context.Context, shapeKey string, hasRedaction bool, visit func(m *models.Mock) bool) error,
) error {
	seenWin := make(map[string]struct{}, 64)
	stopped := false
	if err := integrations.StreamWindowOffHeapCohort(mockDb, models.MySQL, mysqlWinKeys, 512, func(chunk []*models.Mock) bool {
		for _, m := range chunk {
			if bctx != nil && bctx.Err() != nil {
				stopped = true
				return false
			}
			if m == nil {
				continue
			}
			if m.Name != "" {
				if _, dup := seenWin[m.Name]; dup {
					continue
				}
				seenWin[m.Name] = struct{}{}
			}
			if rk, ok := mysqlShapeBucketKeyForRec(m, hasRedaction); ok && rk == shapeKey {
				if !visit(m) {
					stopped = true
					return false
				}
			}
		}
		return true
	}); err != nil {
		return err
	}
	if bctx != nil && bctx.Err() != nil {
		return bctx.Err()
	}
	if stopped {
		return nil
	}
	return streamResidentFn(bctx, shapeKey, hasRedaction, func(m *models.Mock) bool {
		if m != nil && m.Name != "" {
			if _, dup := seenWin[m.Name]; dup {
				return true
			}
		}
		return visit(m)
	})
}

func mysqlStreamWholeRecordedSetForShape(
	bctx context.Context,
	mockDb integrations.MockMemDb,
	shapeKeys []string,
	shapeKey string,
	hasRedaction bool,
	visit func(m *models.Mock) bool,
) (usedWhole bool, err error) {
	if mockDb == nil || shapeKey == "" {
		return false, nil
	}
	if bctx != nil && bctx.Err() != nil {
		return false, bctx.Err()
	}
	seen := make(map[string]struct{}, 64)
	var loadErr error
	accept := func(name string, load func() (*models.Mock, error)) bool {
		if bctx != nil && bctx.Err() != nil {
			loadErr = bctx.Err()
			return false
		}
		if name != "" {
			if _, dup := seen[name]; dup {
				return true
			}
			seen[name] = struct{}{}
		}
		m, lerr := load()
		if lerr != nil {
			loadErr = lerr
			return false
		}
		if m == nil || m.Kind != models.MySQL {
			return true
		}
		if m.TestModeInfo.Lifetime == models.LifetimePerTest &&
			!integrations.InBackground(mockDb, m.Name) &&
			!integrations.IsWorkerScopeMock(mockDb, m.Name) &&
			!integrations.IsOutsideEveryTestRecording(mockDb, m) {
			if rk, ok := mysqlShapeBucketKeyForRec(m, hasRedaction); ok && rk == shapeKey {
				recordMySQLClosedTestMockUUIDs(mockDb, shapeKey, m)
			}
			return true
		}
		if rk, ok := mysqlShapeBucketKeyForRec(m, hasRedaction); ok && rk == shapeKey {
			return visit(m)
		}
		return true
	}
	if len(shapeKeys) > 0 {
		if isMySQLAtAppStart(mockDb) {
			usedStart, serr := integrations.RangeAppStartByKeys(mockDb, models.MySQL, shapeKeys, accept)
			if loadErr != nil {
				return false, loadErr
			}
			if serr != nil && !errors.Is(serr, integrations.ErrNotAtAppStart) {
				return false, serr
			}
			if bctx != nil && bctx.Err() != nil {
				return false, bctx.Err()
			}
			if serr == nil && usedStart {
				return true, nil
			}
		}
		usedIdx, rerr := integrations.RangeAllRecordedSetByKeys(mockDb, models.MySQL, shapeKeys, accept)
		if loadErr != nil {
			return false, loadErr
		}
		if rerr != nil {
			return false, rerr
		}
		if bctx != nil && bctx.Err() != nil {
			return false, bctx.Err()
		}
		if usedIdx {
			return true, nil
		}
	}
	whole, rerr := integrations.RangeAllRecordedSet(mockDb, accept)
	if loadErr != nil {
		return false, loadErr
	}
	if rerr != nil {
		return false, rerr
	}
	if bctx != nil && bctx.Err() != nil {
		return false, bctx.Err()
	}
	return whole, nil
}

type mysqlShapeBucketPrepWantedSlot struct{}

type mysqlShapeBucketPrepWanted struct {
	mu   sync.RWMutex
	keys map[string]struct{}
}

func mysqlShapeBucketPrepWantedFor(mockDb integrations.MockMemDb) *mysqlShapeBucketPrepWanted {
	if mockDb == nil {
		return nil
	}
	v, ok := integrations.Keep(mockDb, mysqlShapeBucketPrepWantedSlot{}, func() any {
		return &mysqlShapeBucketPrepWanted{keys: make(map[string]struct{}, 4)}
	})
	if !ok {
		return nil
	}
	s, _ := v.(*mysqlShapeBucketPrepWanted)
	if s == nil {
		return nil
	}
	integrations.WhenRestaged(mockDb, mysqlShapeBucketPrepWantedSlot{}, func() {
		s.mu.Lock()
		clear(s.keys)
		s.mu.Unlock()
	})
	return s
}

func mysqlMarkShapeBucketPrepWanted(mockDb integrations.MockMemDb, shapeKey string) {
	if mockDb == nil || shapeKey == "" {
		return
	}
	s := mysqlShapeBucketPrepWantedFor(mockDb)
	if s == nil {
		return
	}
	s.mu.RLock()
	_, ok := s.keys[shapeKey]
	s.mu.RUnlock()
	if ok {
		return
	}
	s.mu.Lock()
	s.keys[shapeKey] = struct{}{}
	s.mu.Unlock()
}

func mysqlIsShapeBucketPrepWanted(mockDb integrations.MockMemDb, shapeKey string) bool {
	if mockDb == nil || shapeKey == "" {
		return false
	}
	s := mysqlShapeBucketPrepWantedFor(mockDb)
	if s == nil {
		return false
	}
	s.mu.RLock()
	_, ok := s.keys[shapeKey]
	s.mu.RUnlock()
	return ok
}

// tryMySQLShapeBucketGiantPreparedNeverRecorded checks whether a prepared
// COM_STMT_EXECUTE shape that has already missed tryMySQLGiantExactPick once
// is proven NeverRecorded by ShapeBucketIndex, so concurrent never-recorded
// callers skip tryMySQLGiantExactPick's 64-mock chunk stream (0 disk loads)
// while equal-calls COM_STMT_EXECUTE never build or pay for ShapeBucketIndex.
func tryMySQLShapeBucketGiantPreparedNeverRecorded(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	req mysql.Request,
	liveSQL string,
	liveParams int,
	liveReadsAttributes bool,
	decodeCtx *wire.DecodeContext,
	noiseEngine *mocknoise.Engine,
	userBodyNoise map[string][]string,
	opts matchOptions,
	outside bool,
	startupTier []*models.Mock,
	resSessionTier []*models.Mock,
	mysqlWinKeys []string,
) bool {
	if req.Header == nil || req.Header.Type != comStmtExecute {
		return false
	}
	shapeKey, ok := mysqlShapeBucketKeyForLive(req, liveSQL, liveParams, false, false)
	if !ok || !mysqlIsShapeBucketPrepWanted(mockDb, shapeKey) {
		return false
	}
	if !mysqlShapeBucketCommonEligible(mockDb, req, liveReadsAttributes, noiseEngine, userBodyNoise, opts) || len(mysqlWinKeys) == 0 {
		return false
	}
	isWrite := mysqlCommandIsWrite(req, decodeCtx)
	subKind := uint8(0)
	viewTag := "out|disk"
	if !outside {
		subKind = 1
		viewTag = "open|disk"
	}
	shapeKeys := mysqlShapeRecordedSetKeys(req, liveSQL, decodeCtx)
	resByName := make(map[string]*models.Mock, len(startupTier)+len(resSessionTier))
	for _, m := range startupTier {
		if m != nil && m.Name != "" {
			resByName[m.Name] = m
		}
	}
	for _, m := range resSessionTier {
		if m != nil && m.Name != "" {
			if _, exists := resByName[m.Name]; !exists {
				resByName[m.Name] = m
			}
		}
	}
	streamResidentFn := func(bctx context.Context, sk string, hasRedaction bool, visit func(m *models.Mock) bool) error {
		seen := make(map[string]struct{}, len(resByName))
		for _, m := range startupTier {
			if bctx != nil && bctx.Err() != nil {
				return bctx.Err()
			}
			if m == nil {
				continue
			}
			if m.Name != "" {
				seen[m.Name] = struct{}{}
			}
			if rk, ok := mysqlShapeBucketKeyForRec(m, hasRedaction); ok && rk == sk {
				if !visit(m) {
					return nil
				}
			}
		}
		for _, m := range resSessionTier {
			if bctx != nil && bctx.Err() != nil {
				return bctx.Err()
			}
			if m == nil {
				continue
			}
			if m.Name != "" {
				if _, dup := seen[m.Name]; dup {
					continue
				}
				seen[m.Name] = struct{}{}
			}
			if rk, ok := mysqlShapeBucketKeyForRec(m, hasRedaction); ok && rk == sk {
				if !visit(m) {
					return nil
				}
			}
		}
		return nil
	}
	streamFn := func(bctx context.Context, sk string, hasRedaction bool, visit func(m *models.Mock) bool) error {
		if outside && isMySQLAtAppStart(mockDb) && integrations.WindowKindActive(mockDb, models.MySQL) {
			return mysqlStreamAppStartWindowCohortForShape(bctx, mockDb, mysqlWinKeys, sk, hasRedaction, visit, streamResidentFn)
		}
		usedWhole, rerr := mysqlStreamWholeRecordedSetForShape(bctx, mockDb, shapeKeys, sk, hasRedaction, visit)
		if rerr != nil {
			return rerr
		}
		if usedWhole {
			return nil
		}
		return streamResidentFn(bctx, sk, hasRedaction, visit)
	}
	sbRes := mysqlRunShapeBucketQuery(ctx, logger, mockDb, nil, req, liveSQL, liveParams, decodeCtx, isWrite, outside, opts.openTestName, opts.outsideSecondLook, opts.outsideSecondLookEval, subKind, viewTag, streamFn, streamResidentFn, nil)
	return sbRes.outcome == mysqlShapeBucketNeverRecorded
}

func tryMySQLShapeBucketGiant(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	req mysql.Request,
	liveSQL string,
	liveParams int,
	liveReadsAttributes bool,
	decodeCtx *wire.DecodeContext,
	noiseEngine *mocknoise.Engine,
	userBodyNoise map[string][]string,
	opts matchOptions,
	outside bool,
	startupTier []*models.Mock,
	resSessionTier []*models.Mock,
	mysqlWinKeys []string,
) mysqlShapeBucketResult {
	if !mysqlShapeBucketCommonEligible(mockDb, req, liveReadsAttributes, noiseEngine, userBodyNoise, opts) {
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	if len(mysqlWinKeys) == 0 {
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	isWrite := mysqlCommandIsWrite(req, decodeCtx)
	subKind := uint8(0)
	viewTag := "out|disk"
	if !outside {
		subKind = 1
		viewTag = "open|disk"
	}
	shapeKeys := mysqlShapeRecordedSetKeys(req, liveSQL, decodeCtx)
	resByName := make(map[string]*models.Mock, len(startupTier)+len(resSessionTier))
	for _, m := range startupTier {
		if m != nil && m.Name != "" {
			resByName[m.Name] = m
		}
	}
	for _, m := range resSessionTier {
		if m != nil && m.Name != "" {
			if _, exists := resByName[m.Name]; !exists {
				resByName[m.Name] = m
			}
		}
	}
	streamResidentFn := func(bctx context.Context, shapeKey string, hasRedaction bool, visit func(m *models.Mock) bool) error {
		seen := make(map[string]struct{}, len(resByName))
		for _, m := range startupTier {
			if bctx != nil && bctx.Err() != nil {
				return bctx.Err()
			}
			if m == nil {
				continue
			}
			if m.Name != "" {
				seen[m.Name] = struct{}{}
			}
			if rk, ok := mysqlShapeBucketKeyForRec(m, hasRedaction); ok && rk == shapeKey {
				if !visit(m) {
					return nil
				}
			}
		}
		for _, m := range resSessionTier {
			if bctx != nil && bctx.Err() != nil {
				return bctx.Err()
			}
			if m == nil {
				continue
			}
			if m.Name != "" {
				if _, dup := seen[m.Name]; dup {
					continue
				}
				seen[m.Name] = struct{}{}
			}
			if rk, ok := mysqlShapeBucketKeyForRec(m, hasRedaction); ok && rk == shapeKey {
				if !visit(m) {
					return nil
				}
			}
		}
		return nil
	}
	streamFn := func(bctx context.Context, shapeKey string, hasRedaction bool, visit func(m *models.Mock) bool) error {
		if outside && isMySQLAtAppStart(mockDb) && integrations.WindowKindActive(mockDb, models.MySQL) {
			return mysqlStreamAppStartWindowCohortForShape(bctx, mockDb, mysqlWinKeys, shapeKey, hasRedaction, visit, streamResidentFn)
		}
		usedWhole, rerr := mysqlStreamWholeRecordedSetForShape(bctx, mockDb, shapeKeys, shapeKey, hasRedaction, visit)
		if rerr != nil {
			return rerr
		}
		if usedWhole {
			return nil
		}
		return streamResidentFn(bctx, shapeKey, hasRedaction, visit)
	}
	hydrateOne := func(name string) (*models.Mock, error) {
		if m, ok := resByName[name]; ok {
			return m, nil
		}
		return integrations.HydrateWindowMockByName(mockDb, models.MySQL, mysqlWinKeys, name)
	}
	return mysqlRunShapeBucketQuery(ctx, logger, mockDb, gate, req, liveSQL, liveParams, decodeCtx, isWrite, outside, opts.openTestName, opts.outsideSecondLook, opts.outsideSecondLookEval, subKind, viewTag, streamFn, streamResidentFn, hydrateOne)
}

func mysqlGiantReadSlotIsCalendar(
	req mysql.Request,
	liveSQL string,
	liveParams int,
	slotIdx int,
	sl integrations.ShapeBucketSlot,
) bool {
	v := strings.TrimSpace(sl.Value)
	if v == "" {
		return false
	}
	if isMySQLWeekdayName(v) {
		return true
	}
	if !isMySQLPlainNonDateInt(v) {
		return false
	}
	isExec := req.Header != nil && req.Header.Type == comStmtExecute
	if !isExec {
		return mysqlPlainIntSlotMayBeCalendarUnit(liveSQL, false, slotIdx, v, v)
	}
	nParams := liveParams
	if ep, ok := req.Message.(*mysql.StmtExecutePacket); ok && ep != nil {
		if nParams < 0 || nParams > len(ep.Parameters) {
			nParams = len(ep.Parameters)
		}
	}
	if nParams >= 0 && slotIdx < nParams {
		return mysqlPlainIntSlotMayBeCalendarUnit(liveSQL, true, slotIdx, v, v)
	}
	if nParams >= 0 {
		return mysqlPlainIntSlotMayBeCalendarUnit(liveSQL, false, slotIdx-nParams, v, v)
	}
	return false
}

func mysqlGiantReadSlotIsCalendarOrBootUUID(
	req mysql.Request,
	liveSQL string,
	liveParams int,
	slotIdx int,
	sl integrations.ShapeBucketSlot,
	atAppStart bool,
) bool {
	v := strings.TrimSpace(sl.Value)
	if v == "" {
		return false
	}
	if atAppStart && (sl.Class == integrations.ShapeBucketSlotUUID || looksLikeMySQLUUID36(v) || looksLikeMySQLRawBinary16(v)) {
		return true
	}
	return mysqlGiantReadSlotIsCalendar(req, liveSQL, liveParams, slotIdx, sl)
}

func mysqlLiveHasCalendarSlot(
	req mysql.Request,
	liveSQL string,
	liveParams int,
	liveSlots []integrations.ShapeBucketSlot,
) bool {
	for p, sl := range liveSlots {
		if sl.IsNullOrAbsent || sl.Class == integrations.ShapeBucketSlotDate || sl.Class == integrations.ShapeBucketSlotUUID {
			continue
		}
		if mysqlGiantReadSlotIsCalendar(req, liveSQL, liveParams, p, sl) {
			return true
		}
	}
	return false
}

func mysqlGiantReadCalendarSlotsFit(
	recSlots []integrations.ShapeBucketSlot,
	liveSlots []integrations.ShapeBucketSlot,
	calReadSlots []int,
	m *models.Mock,
	baseOpts dynamicval.Options,
	seenWeekdayNames *map[string]struct{},
) bool {
	if len(recSlots) != len(liveSlots) {
		return false
	}
	for _, p := range calReadSlots {
		if p < 0 || p >= len(liveSlots) {
			continue
		}
		rv := strings.TrimSpace(recSlots[p].Value)
		lv := strings.TrimSpace(liveSlots[p].Value)
		if isMySQLWeekdayName(lv) && rv != "" {
			if *seenWeekdayNames == nil {
				*seenWeekdayNames = make(map[string]struct{}, 7)
			}
			(*seenWeekdayNames)[strings.ToLower(rv)] = struct{}{}
		}
		if strings.EqualFold(rv, lv) {
			continue
		}
		if rv == "" || lv == "" {
			return false
		}
		recAt := models.PlaceOf(m)
		if recAt.IsZero() || baseOpts.Now.IsZero() {
			return false
		}
		cOpts := baseOpts
		cOpts.RecordedAt = recAt
		cOpts.FieldName = liveSlots[p].FieldName
		cOpts.ClockZonePinReadOnly = true
		v, _, _ := dynamicval.MatchFieldValueVerdict(cOpts.FieldName, rv, lv, cOpts)
		if v == dynamicval.VerdictDifferent {
			return false
		}
	}
	return true
}

func mysqlWriteSlotIsHardRefusalWeekday(sl integrations.ShapeBucketSlot) bool {
	if sl.IsNullOrAbsent {
		return false
	}
	v := strings.TrimSpace(sl.Value)
	if v == "" {
		return false
	}
	if isMySQLWeekdayName(v) {
		return true
	}
	if !isMySQLPlainNonDateInt(v) || len(v) > 2 {
		return false
	}
	return mysqlColNameIsWeekday(sl.FieldName)
}

func mysqlExtractCompoundSlotString(m *models.Mock, slotIdx int) (string, bool) {
	if m == nil || slotIdx < 0 || len(m.Spec.MySQLRequests) == 0 {
		return "", false
	}
	req := m.Spec.MySQLRequests[0]
	if req.Header == nil {
		return "", false
	}
	switch req.Header.Type {
	case comQuery:
		qp, _ := req.Message.(*mysql.QueryPacket)
		if qp == nil || qp.Query == "" {
			return "", false
		}
		ls := extractQueryShape(qp.Query)
		if ls == nil || !ls.ok || slotIdx >= len(ls.literals) {
			return "", false
		}
		return strings.TrimSpace(unquoteSQLLiteral(ls.literals[slotIdx])), true
	case comStmtExecute:
		ep, _ := req.Message.(*mysql.StmtExecutePacket)
		if ep == nil {
			return "", false
		}
		params := executeOwnParameters(ep, -1)
		if slotIdx < len(params) {
			raw, isNull, _, ok := mysqlExtractParamSlotRaw(params[slotIdx].Value)
			if !ok || isNull {
				return "", false
			}
			return strings.TrimSpace(raw), true
		}
		recSQL := strings.TrimSpace(req.StoredQuery())
		if recSQL != "" {
			if ls := extractQueryShape(recSQL); ls != nil && ls.ok {
				litIdx := slotIdx - len(params)
				if litIdx >= 0 && litIdx < len(ls.literals) {
					return strings.TrimSpace(unquoteSQLLiteral(ls.literals[litIdx])), true
				}
			}
		}
	}
	return "", false
}

type mysqlCompoundWaveSlot struct {
	raw    string
	ok     bool
	pairs  [][2]string
	capped bool
}

type mysqlCompoundWaveRec struct {
	mu    sync.Mutex
	refs  int
	slots map[int]mysqlCompoundWaveSlot
}

var mysqlCompoundWaveRecCache = struct {
	mu sync.RWMutex
	m  map[*models.Mock]*mysqlCompoundWaveRec
}{
	m: make(map[*models.Mock]*mysqlCompoundWaveRec, 8),
}

// mysqlCompoundWaveRecSlot extracts and caches a recording's compound slot
// string and identity UUID pairs once per wave across all concurrent callers.
// Entries live strictly for the duration of visit(m) in batchedStream and are
// deleted on return (zero persistent memory retained).
func mysqlCompoundWaveRecSlot(m *models.Mock, slotIdx int) (mysqlCompoundWaveSlot, bool) {
	mysqlCompoundWaveRecCache.mu.RLock()
	entry := mysqlCompoundWaveRecCache.m[m]
	mysqlCompoundWaveRecCache.mu.RUnlock()
	if entry == nil {
		return mysqlCompoundWaveSlot{}, false
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.slots != nil {
		if sl, ok := entry.slots[slotIdx]; ok {
			return sl, true
		}
	}
	raw, ok := mysqlExtractCompoundSlotString(m, slotIdx)
	sl := mysqlCompoundWaveSlot{raw: raw, ok: ok}
	if ok {
		sl.pairs, sl.capped = mysqlExtractAllJSONIdentityUUIDsForWave(raw)
	}
	if entry.slots == nil {
		entry.slots = make(map[int]mysqlCompoundWaveSlot, 2)
	}
	entry.slots[slotIdx] = sl
	return sl, true
}

func mysqlMatchUUIDPairsForKey(pairs [][2]string, wantKey, wantUUID string, isArr bool) (matched bool, firstRec string, ok bool) {
	if isArr {
		for _, p := range pairs {
			if p[0] != wantKey {
				continue
			}
			ok = true
			if firstRec == "" {
				firstRec = p[1]
			}
			if strings.EqualFold(p[1], wantUUID) {
				matched = true
				return matched, firstRec, ok
			}
		}
		return matched, firstRec, ok
	}
	for _, p := range pairs {
		if p[0] != wantKey {
			continue
		}
		return strings.EqualFold(p[1], wantUUID), p[1], true
	}
	return false, "", false
}

func mysqlRunCompoundJSONBatchedFallback(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	idx *integrations.ShapeBucketIndex,
	shapeKey string,
	viewTag string,
	now time.Time,
	appZone *time.Location,
	isWrite bool,
	outside bool,
	scope mysqlShapeBucketScope,
	liveSlots []integrations.ShapeBucketSlot,
	compoundSlots []int,
	streamFn func(bctx context.Context, shapeKey string, hasRedaction bool, visit func(m *models.Mock) bool) error,
	isHidden func(m *models.Mock) bool,
	hasRedaction bool,
	hydrateOne func(name string) (*models.Mock, error),
) mysqlShapeBucketResult {
	_ = idx
	_ = scope
	type liveJSONUUIDReq struct {
		slotIdx int
		key     string
		uuid    string
		isArr   bool
	}
	var liveReqs []liveJSONUUIDReq
	for _, p := range compoundSlots {
		if p < 0 || p >= len(liveSlots) {
			continue
		}
		for _, kv := range mysqlExtractAllJSONTopLevelIdentityUUIDs(strings.TrimSpace(liveSlots[p].Value)) {
			liveReqs = append(liveReqs, liveJSONUUIDReq{
				slotIdx: p,
				key:     kv[0],
				uuid:    kv[1],
				isArr:   strings.Contains(kv[0], "[]"),
			})
		}
	}
	if len(liveReqs) == 0 {
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}

	batchedStream := func(bctx context.Context, visit func(m *models.Mock) bool) error {
		return streamFn(bctx, shapeKey, hasRedaction, func(m *models.Mock) bool {
			if m == nil {
				return visit(m)
			}
			mysqlCompoundWaveRecCache.mu.Lock()
			entry := mysqlCompoundWaveRecCache.m[m]
			if entry == nil {
				entry = &mysqlCompoundWaveRec{}
				mysqlCompoundWaveRecCache.m[m] = entry
			}
			entry.refs++
			mysqlCompoundWaveRecCache.mu.Unlock()
			defer func() {
				mysqlCompoundWaveRecCache.mu.Lock()
				entry.refs--
				if entry.refs <= 0 {
					delete(mysqlCompoundWaveRecCache.m, m)
				}
				mysqlCompoundWaveRecCache.mu.Unlock()
			}()
			return visit(m)
		})
	}

	// Each caller's matchFn is invoked sequentially by the single leader
	// goroutine for every streamed recording. Enforce isHidden, check EVERY
	// top-level non-unsafe UUID key (so shared tenant_id + unique order_id
	// narrows cleanly), track per-key multi-UUID evidence for single-UUID
	// read cohorts, and fall back to SlowPath instead of truncating if >64
	// match. Login/rename checks remain enforced authoritatively by match.go
	// on the narrowed candidates so renamed or omitted user metadata is never
	// falsely refused here.
	matchedCount := 0
	capHit := false
	const capCandidates = 64
	firstMismatchName := make([]string, len(liveReqs))
	firstMismatchUUID := make([]string, len(liveReqs))
	sawMultiUUID := make([]bool, len(liveReqs))
	_, sched, _, hasOpenWin, openWin := mysqlCurrentOpenTestWindow(mockDb, outside)
	matchFn := func(m *models.Mock) bool {
		if m == nil {
			return false
		}
		if isHidden != nil && isHidden(m) {
			return false
		}
		if isWrite && outside && mysqlOutsideWriteBelongsToAnyTest(mockDb, m) {
			return false
		}
		if mysqlMockHasRequestMaskOrNoise(m) {
			if mysqlMockBelongsToOtherTest(m, outside, sched, hasOpenWin, openWin) {
				return false
			}
			if matchedCount >= capCandidates {
				capHit = true
				return false
			}
			matchedCount++
			return true
		}
		var cachedSlotIdx = -1
		var cachedSlot mysqlCompoundWaveSlot
		anyConflict := false
		for i, lr := range liveReqs {
			if cachedSlotIdx != lr.slotIdx {
				cachedSlotIdx = lr.slotIdx
				if sl, hit := mysqlCompoundWaveRecSlot(m, lr.slotIdx); hit {
					cachedSlot = sl
				} else {
					raw, ok := mysqlExtractCompoundSlotString(m, lr.slotIdx)
					cachedSlot = mysqlCompoundWaveSlot{raw: raw, ok: ok, capped: true}
				}
			}
			if !cachedSlot.ok {
				continue
			}
			var recU string
			var okU, matchedU bool
			if !cachedSlot.capped {
				matchedU, recU, okU = mysqlMatchUUIDPairsForKey(cachedSlot.pairs, lr.key, lr.uuid, lr.isArr)
			} else if lr.isArr {
				matchedU, recU, okU = mysqlMatchJSONArrayIdentityUUIDForKey(cachedSlot.raw, lr.key, lr.uuid)
			} else {
				_, recU, okU = mysqlExtractJSONTopLevelIdentityUUIDForKey(cachedSlot.raw, lr.key)
				matchedU = okU && strings.EqualFold(recU, lr.uuid)
			}
			if !okU || recU == "" {
				continue
			}
			if !matchedU {
				anyConflict = true
				if firstMismatchUUID[i] == "" {
					firstMismatchUUID[i] = recU
					firstMismatchName[i] = m.Name
				} else if !strings.EqualFold(recU, firstMismatchUUID[i]) {
					sawMultiUUID[i] = true
				}
			}
		}
		if anyConflict {
			return false
		}
		if matchedCount >= capCandidates {
			capHit = true
			return false
		}
		matchedCount++
		return true
	}

	batchTag := viewTag + ":jsonread"
	if isWrite {
		batchTag = viewTag + ":jsonwrite"
	}
	batchRes, err := integrations.RunShapeBucketBatchedFallback(
		ctx, mockDb, models.MySQL, shapeKey, batchTag,
		[32]byte{}, now, appZone, nil, batchedStream, matchFn,
	)
	if err != nil || capHit {
		mysqlShapeBucketSlowPathCalls.Add(1)
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	if batchRes.NothingThere {
		if !isWrite {
			anyMultiConflict := false
			singleName := ""
			for i := range liveReqs {
				if sawMultiUUID[i] {
					anyMultiConflict = true
				}
				if singleName == "" && firstMismatchName[i] != "" {
					singleName = firstMismatchName[i]
				}
			}
			if !anyMultiConflict && singleName != "" && hydrateOne != nil {
				if m, herr := hydrateOne(singleName); herr == nil && m != nil {
					return mysqlShapeBucketResult{outcome: mysqlShapeBucketNarrowed, candidates: []*models.Mock{m}}
				}
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
			}
		}
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
	}
	if len(batchRes.CandidateNames) == 0 || hydrateOne == nil {
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	out := make([]*models.Mock, 0, len(batchRes.CandidateNames))
	for _, name := range batchRes.CandidateNames {
		if name == "" {
			continue
		}
		m, herr := hydrateOne(name)
		if herr != nil || m == nil {
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
		}
		out = append(out, m)
	}
	if len(out) == 0 {
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	return mysqlShapeBucketResult{outcome: mysqlShapeBucketNarrowed, candidates: out}
}

type mysqlScalarWindowCacheSlot struct{}

type mysqlExactKeyReadSlot struct{}

type mysqlExactKeyReadFlight struct {
	done     chan struct{}
	mockName string
	absent   bool
}

// mysqlExactKeyReadCache stores ONLY mock names (never *models.Mock) and
// coalesces concurrent exact-key read lookups so 200 concurrent callers on a
// 15k-copy exact key (e.g. same_between JSON lists) perform ONE single-mock
// RangeRecordedSetByKeys lookup and hydrate that single mock by name.
type mysqlExactKeyReadCache struct {
	mu       sync.Mutex
	armed    bool
	gen      uint64
	names    map[[32]byte]string // "" means proved absent in this view
	inFlight map[[32]byte]*mysqlExactKeyReadFlight
}

func (c *mysqlExactKeyReadCache) arm(db integrations.MockMemDb) {
	c.mu.Lock()
	if c.armed {
		c.mu.Unlock()
		return
	}
	c.armed = true
	c.mu.Unlock()
	integrations.WhenRestaged(db, mysqlExactKeyReadSlot{}, func() {
		c.mu.Lock()
		c.armed = false
		c.gen = 0
		c.names = nil
		c.mu.Unlock()
	})
}

func mysqlExactKeyReadCacheKey(
	exactKey string,
	outside bool,
	hasCurPause bool,
	curPause int,
	hasOpenWin bool,
	openWin models.TestWindow,
	loginHash uint64,
) [32]byte {
	h := sha256.New()
	_, _ = h.Write([]byte(exactKey))
	_, _ = h.Write([]byte{0})
	var buf [35]byte
	if outside {
		buf[0] = 1
	}
	if hasOpenWin {
		buf[1] = 1
		binary.LittleEndian.PutUint64(buf[2:10], uint64(openWin.Start.UnixNano()))
		binary.LittleEndian.PutUint64(buf[10:18], uint64(openWin.End.UnixNano()))
	}
	binary.LittleEndian.PutUint64(buf[18:26], loginHash)
	if hasCurPause {
		buf[26] = 1
		binary.LittleEndian.PutUint64(buf[27:35], uint64(curPause))
	}
	_, _ = h.Write(buf[:])
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

// tryMySQLExactKeyBeforeShapeBucket looks up a recording matching the exact
// live request key (queryIndexKey for COM_QUERY, executeParamKey for
// COM_STMT_EXECUTE) via RangeRecordedSetByKeys BEFORE building or querying
// ShapeBucketIndex. For reads (!isWrite):
//   - A zero-decode key scan counts matching names first; giant exact groups
//     (>64 copies, e.g. 4,500+ outbox polls across gaps) return nil immediately
//     with zero mock decodes so ShapeBucketIndex serves current-gap unused
//     recordings in recorded order.
//   - Small exact groups (<=64 copies) skip used recordings, prefer the
//     present pause, and repeat the last spent copy only after all copies are
//     used; only a sole copy (len==1) is cached in mysqlExactKeyReadCache so
//     multi-copy polls advance A1, A2, A3 instead of pinning A1.
func tryMySQLExactKeyBeforeShapeBucket(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	req mysql.Request,
	liveSQL string,
	liveParams int,
	decodeCtx *wire.DecodeContext,
	isWrite bool,
	outside bool,
	loginHash uint64,
	isHidden func(m *models.Mock) bool,
	hydrateOne func(name string) (*models.Mock, error),
) []*models.Mock {
	if mockDb == nil || req.Header == nil || liveSQL == "" {
		return nil
	}
	id := sqlStatementIdentity(liveSQL)
	if id == "" {
		return nil
	}
	var exactKey string
	var stmtFold string
	switch req.Header.Type {
	case comQuery:
		qp, ok := req.Message.(*mysql.QueryPacket)
		if !ok || qp == nil || len(qp.Parameters) > 0 {
			return nil
		}
		exactKey = queryIndexKey(id)
	case comStmtExecute:
		ep, ok := req.Message.(*mysql.StmtExecutePacket)
		if !ok || ep == nil {
			return nil
		}
		stmtFold = foldKey(id)
		pk, okPK := executeParamKey(stmtFold, executeOwnParameters(ep, liveParams))
		if !okPK || pk == "" {
			return nil
		}
		exactKey = pk
	default:
		return nil
	}
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	curPause, sched, hasCurPause, hasOpenWin, openWin := mysqlCurrentOpenTestWindow(mockDb, outside)

	var (
		readCache  *mysqlExactKeyReadCache
		readGen    uint64
		readKey    [32]byte
		readFlight *mysqlExactKeyReadFlight
	)
	if !isWrite && hydrateOne != nil {
		readKey = mysqlExactKeyReadCacheKey(exactKey, outside, hasCurPause, curPause, hasOpenWin, openWin, loginHash)
		if gen, okGen := mysqlKnownSetKey(rootDb); okGen && gen != 0 && integrations.KeptGeneration(gen) {
			if raw, kept := integrations.Keep(rootDb, mysqlExactKeyReadSlot{}, func() any {
				return &mysqlExactKeyReadCache{}
			}); kept {
				if rc, okRC := raw.(*mysqlExactKeyReadCache); okRC && rc != nil {
					readCache = rc
					readGen = gen
					rc.arm(rootDb)
					for {
						rc.mu.Lock()
						if rc.gen != gen {
							rc.gen = gen
							rc.names = nil
						}
						if rc.names != nil {
							if cachedName, hit := rc.names[readKey]; hit {
								rc.mu.Unlock()
								if cachedName == "" {
									return nil
								}
								if m, herr := hydrateOne(cachedName); herr == nil && m != nil {
									return []*models.Mock{m}
								}
								return nil
							}
						}
						if fl := rc.inFlight[readKey]; fl != nil {
							rc.mu.Unlock()
							if ctx == nil {
								<-fl.done
							} else {
								select {
								case <-fl.done:
								case <-ctx.Done():
									return nil
								}
							}
							if fl.absent {
								return nil
							}
							if fl.mockName != "" {
								if m, herr := hydrateOne(fl.mockName); herr == nil && m != nil {
									return []*models.Mock{m}
								}
								return nil
							}
							continue
						}
						if rc.inFlight == nil {
							rc.inFlight = make(map[[32]byte]*mysqlExactKeyReadFlight, 8)
						}
						readFlight = &mysqlExactKeyReadFlight{done: make(chan struct{})}
						rc.inFlight[readKey] = readFlight
						rc.mu.Unlock()
						break
					}
					defer func() {
						readCache.mu.Lock()
						if readCache.inFlight[readKey] == readFlight {
							delete(readCache.inFlight, readKey)
						}
						close(readFlight.done)
						readCache.mu.Unlock()
					}()
				}
			}
		}
	}

	sg, hasSG := mockDb.(integrations.StagingGenerations)
	isUsed := func(name string) bool {
		return name != "" && (isMySQLOutsideUsedByEitherLedger(mockDb, name) ||
			isMySQLMockServedInReplay(mockDb, name) ||
			mysqlStoreOutsideUsed(mockDb, name) ||
			(hasSG && sg.MockSpent(name)))
	}
	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	validExactMock := func(m *models.Mock) bool {
		if m == nil || m.Kind != models.MySQL || len(m.Spec.MySQLRequests) == 0 {
			return false
		}
		if isHidden != nil && isHidden(m) {
			return false
		}
		if isWrite && outside && mysqlOutsideWriteBelongsToAnyTest(mockDb, m) {
			return false
		}
		if mysqlMockBelongsToOtherTest(m, outside, sched, hasOpenWin, openWin) {
			return false
		}
		r := m.Spec.MySQLRequests[0]
		if r.Header == nil || r.Header.Type != req.Header.Type {
			return false
		}
		if req.Header.Type == comQuery {
			rqp, ok := r.Message.(*mysql.QueryPacket)
			if !ok || rqp == nil || sqlStatementIdentity(rqp.Query) != id {
				return false
			}
		} else if foldKey(sqlStatementIdentity(r.StoredQuery())) != stmtFold {
			return false
		}
		if liveDB != "" || liveUser != "" {
			recDB, recUser := mysqlRecordedDBAndUserWithConn(mockDb, m, liveUser != "")
			if recDB != "" && liveDB != "" && recDB != liveDB {
				return false
			}
			if recUser != "" && liveUser != "" && recUser != liveUser {
				return false
			}
		} else if loginHash != 0 {
			recDB, recUser := mysqlRecordedDBAndUser(m)
			if recLogin := mysqlShapeBucketLoginHash(recDB, recUser); recLogin != 0 && recLogin != loginHash {
				return false
			}
		}
		return true
	}

	if !isWrite {
		const maxExactReadKeys = 64
		seen := make(map[string]struct{}, 8)
		readNames := make([]string, 0, 8)
		tooManyReads := false
		usedIdx, err := integrations.RangeRecordedSetByKeys(rootDb, models.MySQL, []string{exactKey}, func(name string, _ func() (*models.Mock, error)) bool {
			if ctx != nil && ctx.Err() != nil {
				return false
			}
			if name == "" {
				return true
			}
			if _, dup := seen[name]; dup {
				return true
			}
			seen[name] = struct{}{}
			if !outside {
				if inPool, known := integrations.InPool(rootDb, &models.Mock{Name: name}); known && !inPool &&
					!integrations.InBackground(rootDb, name) && !integrations.IsWorkerScopeMock(rootDb, name) {
					return true
				}
			}
			readNames = append(readNames, name)
			if len(readNames) > maxExactReadKeys {
				tooManyReads = true
				return false
			}
			return true
		})
		if err != nil || !usedIdx {
			return nil
		}
		if tooManyReads || len(readNames) == 0 {
			if readCache != nil && readFlight != nil {
				readFlight.absent = true
				readCache.mu.Lock()
				if readCache.gen == readGen {
					if readCache.names == nil {
						readCache.names = make(map[[32]byte]string, 8)
					}
					if len(readCache.names) < 256 {
						readCache.names[readKey] = ""
					}
				}
				readCache.mu.Unlock()
			}
			return nil
		}
		var (
			curGapMocks       []*models.Mock
			curGapUnused      *models.Mock
			anyGapUnused      *models.Mock
			anyGapUnusedPause = -1
			curGapSpent       *models.Mock
			lastSpent         *models.Mock
			lastSpentPause    = -1
		)
		for _, name := range readNames {
			if ctx != nil && ctx.Err() != nil {
				return nil
			}
			m, herr := hydrateOne(name)
			if herr != nil || !validExactMock(m) {
				continue
			}
			rp := -1
			inCurPause := hasCurPause && curPause > 0 && sched != nil
			if inCurPause {
				if pIdx, okRP := integrations.RecordingPauseIndex(sched, m); okRP {
					rp = pIdx
					inCurPause = pIdx == curPause
				} else {
					inCurPause = false
				}
			}
			if inCurPause {
				curGapMocks = append(curGapMocks, m)
				if !isUsed(m.Name) {
					if curGapUnused == nil {
						curGapUnused = m
					}
				} else if curGapSpent == nil || !m.Spec.ReqTimestampMock.Before(curGapSpent.Spec.ReqTimestampMock) {
					curGapSpent = m
				}
				continue
			}
			if !isUsed(m.Name) {
				if anyGapUnused == nil || (rp >= 0 && rp > anyGapUnusedPause) {
					anyGapUnused = m
					anyGapUnusedPause = rp
				}
				if !hasCurPause || curPause <= 0 || sched == nil {
					break
				}
			} else if lastSpent == nil || (rp >= 0 && rp > lastSpentPause) ||
				(rp == lastSpentPause && !m.Spec.ReqTimestampMock.Before(lastSpent.Spec.ReqTimestampMock)) {
				lastSpent = m
				lastSpentPause = rp
			}
		}
		if len(curGapMocks) > 1 {
			return curGapMocks
		}
		// Strict K+1 order: unused present -> last used present -> unused older -> last used older.
		found := curGapUnused
		if found == nil {
			found = curGapSpent
		}
		if found == nil {
			found = anyGapUnused
		}
		if found == nil {
			found = lastSpent
		}
		if found == nil {
			if readCache != nil && readFlight != nil {
				readFlight.absent = true
				readCache.mu.Lock()
				if readCache.gen == readGen {
					if readCache.names == nil {
						readCache.names = make(map[[32]byte]string, 8)
					}
					if len(readCache.names) < 256 {
						readCache.names[readKey] = ""
					}
				}
				readCache.mu.Unlock()
			}
			return nil
		}
		// Only cache a sole exact recording (len(readNames)==1) so multi-copy
		// reads (A1, A2, A3) never pin a spent copy in cache.
		if len(readNames) == 1 && readCache != nil && readFlight != nil && found.Name != "" {
			readFlight.mockName = found.Name
			readCache.mu.Lock()
			if readCache.gen == readGen {
				if readCache.names == nil {
					readCache.names = make(map[[32]byte]string, 8)
				}
				if len(readCache.names) < 256 {
					readCache.names[readKey] = found.Name
				}
			}
			readCache.mu.Unlock()
		}
		return []*models.Mock{found}
	}

	const maxWriteSpentSkips = 32
	var found *models.Mock
	spentSkipped := 0
	seen := make(map[string]struct{}, 4)
	usedIdx, err := integrations.RangeRecordedSetByKeys(rootDb, models.MySQL, []string{exactKey}, func(name string, load func() (*models.Mock, error)) bool {
		if ctx != nil && ctx.Err() != nil {
			return false
		}
		if name != "" {
			if _, dup := seen[name]; dup {
				return true
			}
			seen[name] = struct{}{}
			if isUsed(name) {
				spentSkipped++
				return spentSkipped < maxWriteSpentSkips
			}
			if !outside {
				if inPool, known := integrations.InPool(rootDb, &models.Mock{Name: name}); known && !inPool &&
					!integrations.InBackground(rootDb, name) && !integrations.IsWorkerScopeMock(rootDb, name) {
					return true
				}
			}
		}
		if hydrateOne != nil && name != "" {
			hm, herr := hydrateOne(name)
			if herr != nil || hm == nil || !validExactMock(hm) {
				return true
			}
			found = hm
			return false
		}
		m, lerr := load()
		if lerr != nil || !validExactMock(m) {
			return true
		}
		found = m
		return false
	})
	if err != nil || !usedIdx || found == nil {
		return nil
	}
	return []*models.Mock{found}
}

func mysqlSlotInIntSlice(xs []int, p int) bool {
	for _, x := range xs {
		if x == p {
			return true
		}
	}
	return false
}

// mysqlMarkedReadFitsUnmarkedSlots reports whether a noise-marked read mock
// agrees with liveSlots on every UNMARKED safe scalar slot (UUID/Plain/Number)
// and does not VerdictDifferent on any unmarked date/calendar slot. Whole-mock
// noise, list/compound slots, and unsafe slots stay open for match.go.
func mysqlMarkedReadFitsUnmarkedSlots(
	m *models.Mock,
	isQueryReq bool,
	scope mysqlShapeBucketScope,
	liveSlots []integrations.ShapeBucketSlot,
	baseSlotCount int,
	calReadSlots []int,
	baseOpts dynamicval.Options,
) bool {
	return mysqlMarkedReadFitsUnmarkedSlotsWithDb(nil, m, isQueryReq, scope, liveSlots, baseSlotCount, calReadSlots, baseOpts, nil)
}

func mysqlMarkedReadFitsUnmarkedSlotsWithDb(
	mockDb integrations.MockMemDb,
	m *models.Mock,
	isQueryReq bool,
	scope mysqlShapeBucketScope,
	liveSlots []integrations.ShapeBucketSlot,
	baseSlotCount int,
	calReadSlots []int,
	baseOpts dynamicval.Options,
	userBodyNoise map[string][]string,
) bool {
	if baseSlotCount <= 0 || baseSlotCount > len(liveSlots) {
		baseSlotCount = len(liveSlots)
	}
	recEx := extractMySQLShapeBucketRecOpts(m, scope, true)
	if recEx.Undecided || len(recEx.Slots) < baseSlotCount {
		return true
	}
	pRed := placesOf(m)
	maskedMatcher := mocknoise.NewMaskedValueMatcher(m)
	for p := 0; p < baseSlotCount; p++ {
		ls := liveSlots[p]
		rs := recEx.Slots[p]
		if mysqlPlaceRedactsSlot(pRed, isQueryReq, p) ||
			mysqlMockSlotMarkedNoiseWithVal(m, isQueryReq, p, rs.Value, ls.Value) {
			if mysqlLearnedMarkBlocksOutsideSlot(mockDb, m, isQueryReq, p, rs.Value, ls.Value, userBodyNoise) {
				return false
			}
			continue
		}
		if ls.IsNullOrAbsent != rs.IsNullOrAbsent {
			return false
		}
		if ls.IsNullOrAbsent {
			continue
		}
		rv := strings.TrimSpace(rs.Value)
		lv := strings.TrimSpace(ls.Value)
		if strings.EqualFold(rv, lv) {
			continue
		}
		if maskedMatcher != nil {
			fieldPath := ls.FieldName
			if fieldPath == "" {
				fieldPath = rs.FieldName
			}
			mRes := maskedMatcher.Match(fieldPath, rv, lv)
			if mRes.Matched {
				if mysqlLearnedMarkBlocksOutsideSlot(mockDb, m, isQueryReq, p, rs.Value, ls.Value, userBodyNoise) {
					return false
				}
				continue
			}
			if mRes.Masked {
				return false
			}
		}
		if mysqlSlotValueIsListOrCompound(rv) || mysqlSlotValueIsListOrCompound(lv) {
			continue
		}
		isCal := mysqlSlotInIntSlice(calReadSlots, p)
		if ls.Class == integrations.ShapeBucketSlotDate || rs.Class == integrations.ShapeBucketSlotDate || isCal {
			recAt := models.PlaceOf(m)
			if recAt.IsZero() || baseOpts.Now.IsZero() {
				continue
			}
			cOpts := baseOpts
			cOpts.RecordedAt = recAt
			cOpts.FieldName = ls.FieldName
			cOpts.ClockZonePinReadOnly = true
			v, _, _ := dynamicval.MatchFieldValueVerdict(cOpts.FieldName, rv, lv, cOpts)
			if v == dynamicval.VerdictDifferent {
				return false
			}
			continue
		}
		if ls.Class == integrations.ShapeBucketSlotUnsafe || rs.Class == integrations.ShapeBucketSlotUnsafe {
			continue
		}
		if ls.Class == integrations.ShapeBucketSlotUUID || rs.Class == integrations.ShapeBucketSlotUUID {
			return false
		}
		cOpts := baseOpts
		cOpts.RecordedAt = models.PlaceOf(m)
		cOpts.FieldName = ls.FieldName
		cOpts.ClockZonePinReadOnly = true
		v, _, _ := dynamicval.MatchFieldValueVerdict(cOpts.FieldName, rv, lv, cOpts)
		if v == dynamicval.VerdictDifferent {
			return false
		}
	}
	return true
}

type mysqlScalarWindowFlight struct {
	done      chan struct{}
	nothing   bool
	candNames []string
}

type mysqlScalarWindowCache struct {
	mu        sync.Mutex
	armed     bool
	gen       uint64
	nothing   map[[32]byte]bool
	readCands map[[32]byte][]string
	inFlight  map[[32]byte]*mysqlScalarWindowFlight
}

func (c *mysqlScalarWindowCache) arm(db integrations.MockMemDb) {
	c.mu.Lock()
	if c.armed {
		c.mu.Unlock()
		return
	}
	c.armed = true
	c.mu.Unlock()
	integrations.WhenRestaged(db, mysqlScalarWindowCacheSlot{}, func() {
		c.mu.Lock()
		c.armed = false
		c.gen = 0
		c.nothing = nil
		c.readCands = nil
		c.mu.Unlock()
	})
}

type mysqlWindowBatchRecScopeKey struct {
	inOpenTest    bool
	atAppStart    bool
	hasShapeNoise bool
}

type mysqlWindowBatchRecKey struct {
	m     *models.Mock
	scope mysqlWindowBatchRecScopeKey
}

type mysqlWindowBatchRecEntry struct {
	ex            integrations.ShapeBucketExtracted
	isMarked      bool
	redPlaces     redactedPlaces
	slotMarked    []bool
	nc            *util.NoiseChecker
	maskedMatcher *mocknoise.MaskedValueMatcher
	jsonIDPairs   [][][2]string
}

var mysqlWindowBatchRecCache = struct {
	mu sync.Mutex
	m  map[mysqlWindowBatchRecKey]mysqlWindowBatchRecEntry
}{
	m: make(map[mysqlWindowBatchRecKey]mysqlWindowBatchRecEntry, 8),
}

func mysqlBuildWindowBatchRecEntry(m *models.Mock, scope mysqlShapeBucketScope, isQueryReq bool) mysqlWindowBatchRecEntry {
	ex := extractMySQLShapeBucketRecOpts(m, scope, true)
	isMarked := mysqlMockHasRequestMaskOrNoise(m)
	entry := mysqlWindowBatchRecEntry{
		ex:       ex,
		isMarked: isMarked,
	}
	if len(ex.Slots) > 0 {
		for p, rs := range ex.Slots {
			trimmed := strings.TrimSpace(rs.Value)
			if trimmed == "" || !mysqlSlotValueIsListOrCompound(trimmed) {
				continue
			}
			pairs, multiArr := mysqlExtractCanonicalJSONIdentityUUIDs(trimmed)
			if !multiArr && len(pairs) > 0 && len(pairs) <= 2 {
				if entry.jsonIDPairs == nil {
					entry.jsonIDPairs = make([][][2]string, len(ex.Slots))
				}
				entry.jsonIDPairs[p] = pairs
			}
		}
	}
	if isMarked && m != nil {
		entry.redPlaces = placesOf(m)
		if len(ex.Slots) > 0 {
			nc := util.NewNoiseChecker(m.Noise)
			entry.nc = nc
			entry.slotMarked = make([]bool, len(ex.Slots))
			for p, rs := range ex.Slots {
				if mysqlPlaceRedactsSlot(entry.redPlaces, isQueryReq, p) ||
					(nc != nil && rs.Value != "" && (nc.IsNoisy(rs.Value) || nc.IsNoisyWithin(rs.Value))) ||
					(len(m.Spec.ReqBodyNoise) > 0 && mysqlMockSlotMarkedNoiseWithVal(m, isQueryReq, p, rs.Value, rs.Value)) {
					entry.slotMarked[p] = true
				}
			}
		}
		entry.maskedMatcher = mocknoise.NewMaskedValueMatcher(m)
	}
	return entry
}

func mysqlExtractShapeBucketRecBatchedEntry(m *models.Mock, scope mysqlShapeBucketScope, isQueryReq bool) mysqlWindowBatchRecEntry {
	k := mysqlWindowBatchRecKey{
		m: m,
		scope: mysqlWindowBatchRecScopeKey{
			inOpenTest:    scope.inOpenTest,
			atAppStart:    scope.atAppStart,
			hasShapeNoise: len(scope.shapeNoise) > 0,
		},
	}
	mysqlWindowBatchRecCache.mu.Lock()
	if entry, ok := mysqlWindowBatchRecCache.m[k]; ok {
		mysqlWindowBatchRecCache.mu.Unlock()
		return entry
	}
	mysqlWindowBatchRecCache.mu.Unlock()
	return mysqlBuildWindowBatchRecEntry(m, scope, isQueryReq)
}

func mysqlScalarWindowExactLiveKey(
	shapeKey, viewTag string,
	isWrite, outside bool,
	now time.Time,
	hasCurPause bool,
	curPause int,
	hasOpenWin bool,
	openWin models.TestWindow,
	loginHash uint64,
	liveSlots []integrations.ShapeBucketSlot,
	baseSlotCount int,
) [32]byte {
	h := sha256.New()
	_, _ = h.Write([]byte(shapeKey))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(viewTag))
	_, _ = h.Write([]byte{0})
	var flags [4]byte
	if isWrite {
		flags[0] = 1
	}
	if outside {
		flags[1] = 1
	}
	if hasOpenWin {
		flags[2] = 1
	}
	if hasCurPause {
		flags[3] = 1
	}
	_, _ = h.Write(flags[:])
	var metaBuf [16]byte
	binary.LittleEndian.PutUint64(metaBuf[0:8], loginHash)
	if hasCurPause {
		binary.LittleEndian.PutUint64(metaBuf[8:16], uint64(curPause))
	}
	_, _ = h.Write(metaBuf[:])
	if !now.IsZero() {
		_, _ = h.Write([]byte(now.UTC().Format("2006-01-02T15")))
	}
	if hasOpenWin {
		var buf [16]byte
		binary.LittleEndian.PutUint64(buf[0:8], uint64(openWin.Start.UnixNano()))
		binary.LittleEndian.PutUint64(buf[8:16], uint64(openWin.End.UnixNano()))
		_, _ = h.Write(buf[:])
	}
	for p := 0; p < baseSlotCount; p++ {
		sl := liveSlots[p]
		var sb [2]byte
		if sl.IsNullOrAbsent {
			sb[0] = 1
		}
		sb[1] = byte(sl.Class)
		_, _ = h.Write(sb[:])
		_, _ = h.Write([]byte(sl.FieldName))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(strings.ToLower(strings.TrimSpace(sl.Value))))
		_, _ = h.Write([]byte{0})
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}

// mysqlRunScalarWindowBatchedFallback runs ONE shared batched streaming pass
// via integrations.RunShapeBucketBatchedFallback whenever a non-compound giant
// bucket reaches look 64 (ShapeBucketClaimOutcomeWindowEnded). It never
// refuses at look 64: a recorded call sitting behind 64+ non-matching peers
// (including >64 noise-marked reads) is narrowed to matching candidates (<=64),
// and refused ONLY when the complete bucket contains zero matching recordings.
func mysqlRunScalarWindowBatchedFallback(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	decodeCtx *wire.DecodeContext,
	idx *integrations.ShapeBucketIndex,
	shapeKey string,
	viewTag string,
	now time.Time,
	appZone *time.Location,
	isWrite bool,
	isQueryReq bool,
	outside bool,
	scope mysqlShapeBucketScope,
	liveSlots []integrations.ShapeBucketSlot,
	baseSlotCount int,
	calReadSlots []int,
	baseOpts dynamicval.Options,
	ownedByRecordedUUID bool,
	qOpts integrations.ShapeBucketQueryOpts,
	streamFn func(bctx context.Context, shapeKey string, hasRedaction bool, visit func(m *models.Mock) bool) error,
	isHidden func(m *models.Mock) bool,
	hasRedaction bool,
	hydrateOne func(name string) (*models.Mock, error),
	userBodyNoise map[string][]string,
) mysqlShapeBucketResult {
	if baseSlotCount <= 0 || baseSlotCount > len(liveSlots) {
		baseSlotCount = len(liveSlots)
	}
	curPause, sched, hasCurPause, hasOpenWin, openWin := mysqlCurrentOpenTestWindow(mockDb, outside)
	exactLiveKey := mysqlScalarWindowExactLiveKey(shapeKey, viewTag, isWrite, outside, now, hasCurPause, curPause, hasOpenWin, openWin, qOpts.LoginHash, liveSlots, baseSlotCount)

	hydrateResult := func(names []string) mysqlShapeBucketResult {
		if len(names) == 0 || hydrateOne == nil {
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
		}
		out := make([]*models.Mock, 0, len(names))
		for _, name := range names {
			if name == "" {
				continue
			}
			m, herr := hydrateMySQLShapeMarkedShared(ctx, mockDb, shapeKey, curPause, outside, name, hydrateOne)
			if herr != nil || m == nil {
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
			}
			out = append(out, m)
		}
		if len(out) == 0 {
			return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
		}
		if !isWrite {
			hasMarkedNonDate := false
			var kept []*models.Mock
			for _, mm := range out {
				if mysqlMockHasRequestMaskOrNoise(mm) && mysqlMockHasNonDateReqNoise(mm, isQueryReq, liveSlots) {
					hasMarkedNonDate = true
				} else {
					kept = append(kept, mm)
				}
			}
			if hasMarkedNonDate {
				recordedElsewhere := len(kept) > 0
				if !recordedElsewhere {
					recordedElsewhere = mysqlLiveUUIDRecordedElsewhere(mockDb, idx, shapeKey, liveSlots, qOpts)
				}
				if recordedElsewhere {
					out = kept
				}
			}
			if len(out) == 0 {
				return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
			}
			out = shareMySQLMarkedReadSlice(mockDb, shapeKey, curPause, outside, out)
		}
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketNarrowed, candidates: out}
	}

	// Coalesce identical live calls (e.g. 200 concurrent callers hitting the
	// same refused moved-weekday read or 200 callers polling tenant-7 behind
	// 300 marked reads) so Wave 1 proves NothingThere or (for reads) finds
	// candidate names once and all identical callers return immediately with
	// 0 extra disk loads or streaming scans.
	var (
		winCache  *mysqlScalarWindowCache
		winGen    uint64
		winFlight *mysqlScalarWindowFlight
	)
	if rootDb := unwrapMySQLRootMockDb(mockDb); rootDb != nil {
		if gen, okGen := mysqlKnownSetKey(rootDb); okGen && gen != 0 && integrations.KeptGeneration(gen) {
			if raw, kept := integrations.Keep(rootDb, mysqlScalarWindowCacheSlot{}, func() any {
				return &mysqlScalarWindowCache{}
			}); kept {
				if wc, okWC := raw.(*mysqlScalarWindowCache); okWC && wc != nil {
					winCache = wc
					winGen = gen
					wc.arm(rootDb)
					for {
						wc.mu.Lock()
						if wc.gen != gen {
							wc.gen = gen
							wc.nothing = nil
							wc.readCands = nil
						}
						if wc.nothing != nil && wc.nothing[exactLiveKey] {
							wc.mu.Unlock()
							return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
						}
						if !isWrite && wc.readCands != nil {
							if cached := wc.readCands[exactLiveKey]; len(cached) > 0 {
								wc.mu.Unlock()
								return hydrateResult(cached)
							}
						}
						if fl := wc.inFlight[exactLiveKey]; fl != nil {
							wc.mu.Unlock()
							if ctx == nil {
								<-fl.done
							} else {
								select {
								case <-fl.done:
								case <-ctx.Done():
									return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
								}
							}
							if fl.nothing {
								return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
							}
							if !isWrite && len(fl.candNames) > 0 {
								return hydrateResult(fl.candNames)
							}
							continue
						}
						if wc.inFlight == nil {
							wc.inFlight = make(map[[32]byte]*mysqlScalarWindowFlight, 8)
						}
						winFlight = &mysqlScalarWindowFlight{done: make(chan struct{})}
						wc.inFlight[exactLiveKey] = winFlight
						wc.mu.Unlock()
						break
					}
					defer func() {
						winCache.mu.Lock()
						if winCache.inFlight[exactLiveKey] == winFlight {
							delete(winCache.inFlight, exactLiveKey)
						}
						close(winFlight.done)
						winCache.mu.Unlock()
					}()
				}
			}
		}
	}

	var calSlotSet map[int]bool
	if !isWrite && len(calReadSlots) > 0 {
		calSlotSet = make(map[int]bool, len(calReadSlots))
		for _, p := range calReadSlots {
			calSlotSet[p] = true
		}
	}
	batchedStream := func(bctx context.Context, visit func(m *models.Mock) bool) error {
		scopeKey := mysqlWindowBatchRecScopeKey{
			inOpenTest:    scope.inOpenTest,
			atAppStart:    scope.atAppStart,
			hasShapeNoise: len(scope.shapeNoise) > 0,
		}
		return streamFn(bctx, shapeKey, hasRedaction, func(m *models.Mock) bool {
			if m == nil {
				return visit(m)
			}
			rk := mysqlWindowBatchRecKey{m: m, scope: scopeKey}
			entry := mysqlBuildWindowBatchRecEntry(m, scope, isQueryReq)
			mysqlWindowBatchRecCache.mu.Lock()
			mysqlWindowBatchRecCache.m[rk] = entry
			mysqlWindowBatchRecCache.mu.Unlock()
			defer func() {
				mysqlWindowBatchRecCache.mu.Lock()
				delete(mysqlWindowBatchRecCache.m, rk)
				mysqlWindowBatchRecCache.mu.Unlock()
			}()
			return visit(m)
		})
	}
	allSlotsUnsafe := idx != nil
	if idx != nil {
		for p := 0; p < idx.NumSlots; p++ {
			if !idx.PosUnsafe(p) {
				allSlotsUnsafe = false
				break
			}
		}
	}
	allUndecidedShape := idx != nil && (idx.NumSlots == 0 || allSlotsUnsafe)
	var liveJSONIDPairs [][][2]string
	if !isWrite {
		for p := 0; p < baseSlotCount; p++ {
			trimmed := strings.TrimSpace(liveSlots[p].Value)
			if trimmed == "" || !mysqlSlotValueIsListOrCompound(trimmed) {
				continue
			}
			pairs, multiArr := mysqlExtractCanonicalJSONIdentityUUIDs(trimmed)
			if !multiArr && len(pairs) > 0 && len(pairs) <= 2 {
				if liveJSONIDPairs == nil {
					liveJSONIDPairs = make([][][2]string, baseSlotCount)
				}
				liveJSONIDPairs[p] = pairs
			}
		}
	}
	matchedCount := 0
	exactMatched := 0
	curPauseMatched := 0
	otherPauseMatched := 0
	spentWriteWitness := 0
	capHit := false
	const (
		capCandidates      = 64
		capExactCandidates = 16
		capCurPause        = 48
		capOtherPause      = 16
	)
	batchLiveLoginHasOwn := false
	if idx != nil {
		if qOpts.LoginHash != 0 || decodeCtx == nil || (!decodeCtx.DatabaseUnknown && !decodeCtx.UsernameUnknown) {
			_, batchLiveLoginHasOwn = idx.LoginAnswerHasData(qOpts.LoginHash)
		}
	}
	matchFn := func(m *models.Mock) bool {
		if m == nil {
			return false
		}
		if isHidden != nil && isHidden(m) {
			return false
		}
		if batchLiveLoginHasOwn {
			if qOpts.LoginHash == 0 {
				recDB, recUser := mysqlRecordedDBAndUserWithConn(mockDb, m, true)
				if mysqlShapeBucketLoginHash(recDB, recUser) != 0 {
					return false
				}
			} else if mysqlOutsideAuthDiffers(mockDb, m, decodeCtx) {
				return false
			}
		}
		if isWrite && outside && mysqlOutsideWriteBelongsToAnyTest(mockDb, m) {
			return false
		}
		entry := mysqlExtractShapeBucketRecBatchedEntry(m, scope, isQueryReq)
		isMarked := entry.isMarked
		if isMarked && mysqlMockBelongsToOtherTest(m, outside, sched, hasOpenWin, openWin) {
			return false
		}
		recEx := entry.ex
		if recEx.Undecided || len(recEx.Slots) < baseSlotCount {
			if matchedCount >= capCandidates {
				capHit = true
				return false
			}
			matchedCount++
			return true
		}
		allExact := true
		for p := 0; p < baseSlotCount; p++ {
			ls := liveSlots[p]
			rs := recEx.Slots[p]
			if !isWrite && p < len(liveJSONIDPairs) && len(liveJSONIDPairs[p]) > 0 &&
				p < len(entry.jsonIDPairs) && len(entry.jsonIDPairs[p]) > 0 {
				jsonMismatch := false
				for _, rkv := range entry.jsonIDPairs[p] {
					for _, lkv := range liveJSONIDPairs[p] {
						if rkv[0] != lkv[0] || strings.EqualFold(rkv[1], lkv[1]) {
							continue
						}
						if isMarked && ((entry.nc != nil && (entry.nc.IsNoisy(rkv[1]) || entry.nc.IsNoisyWithin(rkv[1]))) ||
							(entry.maskedMatcher != nil && entry.maskedMatcher.Match(rkv[0], rkv[1], lkv[1]).Matched)) {
							continue
						}
						jsonMismatch = true
						break
					}
					if jsonMismatch {
						break
					}
				}
				if jsonMismatch {
					return false
				}
			}
			if isMarked && p < len(entry.slotMarked) && entry.slotMarked[p] {
				if mysqlLearnedMarkBlocksOutsideSlot(mockDb, m, isQueryReq, p, rs.Value, ls.Value, userBodyNoise) {
					return false
				}
				allExact = false
				continue
			}
			if ls.IsNullOrAbsent != rs.IsNullOrAbsent {
				return false
			}
			if ls.IsNullOrAbsent {
				continue
			}
			rv := strings.TrimSpace(rs.Value)
			lv := strings.TrimSpace(ls.Value)
			if strings.EqualFold(rv, lv) {
				continue
			}
			allExact = false
			if isMarked && entry.maskedMatcher != nil && entry.maskedMatcher.Match(ls.FieldName, rv, lv).Matched {
				continue
			}
			if mysqlSlotValueIsListOrCompound(rv) || mysqlSlotValueIsListOrCompound(lv) {
				continue
			}
			if ls.Class == integrations.ShapeBucketSlotDate || rs.Class == integrations.ShapeBucketSlotDate {
				recAt := models.PlaceOf(m)
				if recAt.IsZero() || baseOpts.Now.IsZero() {
					continue
				}
				cOpts := baseOpts
				cOpts.RecordedAt = recAt
				cOpts.FieldName = ls.FieldName
				cOpts.ClockZonePinReadOnly = true
				v, _, _ := dynamicval.MatchFieldValueVerdict(cOpts.FieldName, rv, lv, cOpts)
				if v == dynamicval.VerdictDifferent {
					return false
				}
				continue
			}
			if calSlotSet[p] {
				recAt := models.PlaceOf(m)
				if recAt.IsZero() || baseOpts.Now.IsZero() {
					continue
				}
				cOpts := baseOpts
				cOpts.RecordedAt = recAt
				cOpts.FieldName = ls.FieldName
				cOpts.ClockZonePinReadOnly = true
				v, _, _ := dynamicval.MatchFieldValueVerdict(cOpts.FieldName, rv, lv, cOpts)
				if v == dynamicval.VerdictDifferent {
					return false
				}
				continue
			}
			if isWrite && idx != nil && ls.Class == integrations.ShapeBucketSlotUUID {
				recDB, recUser := mysqlRecordedDBAndUser(m)
				recLH := mysqlShapeBucketLoginHash(recDB, recUser)
				if !mysqlShapeHasDataForLogin(idx, qOpts.LoginHash) && !mysqlShapeHasDataForLogin(idx, recLH) {
					continue
				}
			}
			if isWrite && len(scope.shapeNoise) > 0 && mysqlShapeNoiseCoversSlot(scope.shapeNoise, isQueryReq, p) {
				continue
			}
			if !isWrite && (ls.Class == integrations.ShapeBucketSlotUUID || rs.Class == integrations.ShapeBucketSlotUUID) {
				return false
			}
			cOpts := baseOpts
			cOpts.RecordedAt = models.PlaceOf(m)
			cOpts.FieldName = ls.FieldName
			cOpts.ClockZonePinReadOnly = true
			v, _, _ := dynamicval.MatchFieldValueVerdict(cOpts.FieldName, rv, lv, cOpts)
			if v == dynamicval.VerdictDifferent {
				return false
			}
		}
		if !allUndecidedShape && !isMarked {
			if matchedCount >= capCandidates {
				capHit = true
				return false
			}
			matchedCount++
			return true
		}
		isUsed := m.Name != "" &&
			(isMySQLOutsideUsedByEitherLedger(mockDb, m.Name) ||
				isMySQLMockServedInReplay(mockDb, m.Name) ||
				mysqlStoreOutsideUsed(mockDb, m.Name))
		if isWrite && isUsed {
			if spentWriteWitness >= 1 {
				return false
			}
			spentWriteWitness++
			return true
		}
		if allExact {
			if exactMatched >= capExactCandidates {
				return false
			}
			exactMatched++
			matchedCount++
			return true
		}
		if !isWrite && isUsed {
			if spentWriteWitness >= 1 {
				return false
			}
			spentWriteWitness++
			return true
		}
		inCurPause := !hasCurPause
		if hasCurPause && sched != nil {
			if rp, okRP := integrations.RecordingPauseIndex(sched, m); okRP && rp == curPause {
				inCurPause = true
			}
		}
		if inCurPause {
			if curPauseMatched >= capCurPause || matchedCount >= capCandidates {
				return false
			}
			curPauseMatched++
			matchedCount++
			return true
		}
		if otherPauseMatched >= capOtherPause || matchedCount >= capCandidates {
			return false
		}
		otherPauseMatched++
		matchedCount++
		return true
	}

	batchTag := viewTag + ":winread"
	if isWrite {
		batchTag = viewTag + ":winwrite"
	}
	batchRes, err := integrations.RunShapeBucketBatchedFallback(
		ctx, mockDb, models.MySQL, shapeKey, batchTag,
		exactLiveKey, now, appZone, nil, batchedStream, matchFn,
	)
	if err != nil || capHit {
		mysqlShapeBucketSlowPathCalls.Add(1)
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	if batchRes.NothingThere {
		if winCache != nil && winFlight != nil {
			winFlight.nothing = true
			winCache.mu.Lock()
			if winCache.gen == winGen {
				if winCache.nothing == nil {
					winCache.nothing = make(map[[32]byte]bool, 8)
				}
				if len(winCache.nothing) < 256 {
					winCache.nothing[exactLiveKey] = true
				}
			}
			winCache.mu.Unlock()
		}
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketRefused}
	}
	if !isWrite && len(batchRes.CandidateNames) > 0 && winCache != nil && winFlight != nil {
		copied := append([]string(nil), batchRes.CandidateNames...)
		winFlight.candNames = copied
		winCache.mu.Lock()
		if winCache.gen == winGen {
			if winCache.readCands == nil {
				winCache.readCands = make(map[[32]byte][]string, 8)
			}
			if len(winCache.readCands) < 256 {
				winCache.readCands[exactLiveKey] = copied
			}
		}
		winCache.mu.Unlock()
	}
	return hydrateResult(batchRes.CandidateNames)
}

const maxMySQLUnsafeJSONUUIDKeyCache = 4096

var (
	mysqlUnsafeJSONUUIDKeyCache      sync.Map // string -> bool
	mysqlUnsafeJSONUUIDKeyCacheCount atomic.Int32
)

func isMySQLUnsafeJSONUUIDKeyUncached(key string) bool {
	if key == "" {
		return true
	}
	if dynamicval.IsCorrelationHeader(key) ||
		dynamicval.IsOpaqueTokenFieldName(key) ||
		dynamicval.IsCredentialFieldName(key) ||
		dynamicval.IsDeniedDigestFieldName(key) {
		return true
	}
	low := strings.ToLower(strings.TrimSpace(key))
	switch low {
	case "nonce", "trace", "trace_id", "traceid", "span", "span_id", "spanid",
		"request_id", "requestid", "req_id", "reqid",
		"correlation_id", "correlationid", "idempotency_key", "idempotencykey",
		"session_id", "sessionid", "sid", "token":
		return true
	}
	return false
}

func isMySQLUnsafeJSONUUIDKey(key string) bool {
	if key == "" {
		return true
	}
	if v, ok := mysqlUnsafeJSONUUIDKeyCache.Load(key); ok {
		return v.(bool)
	}
	unsafe := isMySQLUnsafeJSONUUIDKeyUncached(key)
	if mysqlUnsafeJSONUUIDKeyCacheCount.Add(1) <= maxMySQLUnsafeJSONUUIDKeyCache {
		if _, loaded := mysqlUnsafeJSONUUIDKeyCache.LoadOrStore(key, unsafe); loaded {
			mysqlUnsafeJSONUUIDKeyCacheCount.Add(-1)
		}
	} else {
		mysqlUnsafeJSONUUIDKeyCacheCount.Add(-1)
	}
	return unsafe
}

// appendMySQLCompoundJSONUUIDSlots appends a fixed-arity group of 3 virtual
// slots (key-schema guard, uuid0, uuid1) for every non-null compound JSON slot
// so mixed payloads (0, 1, 2 UUID keys or multi-element arrays on the same
// table) never vary slot arity and never disable indexing of sibling columns.
// Single/dual top-level scalar or single-element array UUIDs (e.g.
// '{"id":"<uuid>","items":[...]}' or '{"ids":["<uuid>"]}') populate
// ShapeBucketSlotUUID; 0-UUID, >2-UUID, or multi-element UUID array payloads
// populate ShapeBucketSlotUnsafe so multi-element arrays route cleanly to
// mysqlRunCompoundJSONBatchedFallback with order-insensitive set matching.
func appendMySQLCompoundJSONUUIDSlots(
	slots []integrations.ShapeBucketSlot,
	rawVals []string,
	isNulls []bool,
	markedNoise []bool,
	m *models.Mock,
	isWrite bool,
	isLive bool,
	scope mysqlShapeBucketScope,
	answerHasData *bool,
	flags *integrations.ShapeBucketRecFlags,
) []integrations.ShapeBucketSlot {
	unsafeVirtual := integrations.ShapeBucketSlot{Class: integrations.ShapeBucketSlotUnsafe}
	absentVirtual := integrations.ShapeBucketSlot{IsNullOrAbsent: true, Class: integrations.ShapeBucketSlotPlain}
	for k := 0; k < len(rawVals); k++ {
		if k < len(isNulls) && isNulls[k] {
			continue
		}
		trimmed := strings.TrimSpace(rawVals[k])
		if isAutoLearnRedactedPlaceholder(trimmed) || !mysqlSlotValueIsListOrCompound(trimmed) {
			continue
		}
		slotMasked := k < len(markedNoise) && markedNoise[k]
		if slotMasked && (m == nil || !mysqlMockAllowsPerSlotNoiseIndexing(m)) {
			slots = append(slots, unsafeVirtual, unsafeVirtual, unsafeVirtual)
			continue
		}
		pairs, multiArr := mysqlExtractCanonicalJSONIdentityUUIDs(trimmed)
		if slotMasked {
			if multiArr || len(pairs) == 0 || len(pairs) > 2 {
				slots = append(slots, unsafeVirtual, unsafeVirtual, unsafeVirtual)
				continue
			}
			nc := util.NewNoiseChecker(m.Noise)
			if nc == nil {
				slots = append(slots, unsafeVirtual, unsafeVirtual, unsafeVirtual)
				continue
			}
			anyPairNoisy := false
			for _, kv := range pairs {
				if nc.IsNoisy(kv[1]) || nc.IsNoisyWithin(kv[1]) {
					anyPairNoisy = true
					break
				}
			}
			if anyPairNoisy {
				slots = append(slots, unsafeVirtual, unsafeVirtual, unsafeVirtual)
				continue
			}
		}
		if multiArr || len(pairs) > 2 {
			slots = append(slots, unsafeVirtual, unsafeVirtual, unsafeVirtual)
			continue
		}
		if len(pairs) == 0 {
			// When a compound JSON object has no top-level UUID (e.g.
			// {"customer":"c-042","items":[...]}), extract up to 2
			// deterministic top-level stable scalar strings so
			// ShapeBucketIndex narrows to the matching customer/entity in O(1)
			// while never refusing on miss ("jkeys:" virtual slots downgrade to
			// Unsafe if Query returns NeverRecorded).
			spairs := mysqlExtractTopLevelStableJSONScalars(trimmed)
			if len(spairs) == 0 {
				slots = append(slots, unsafeVirtual, unsafeVirtual, unsafeVirtual)
				continue
			}
			var sigB strings.Builder
			sigB.WriteString("jkeys:")
			sigB.WriteString(strconv.Itoa(k))
			sigB.WriteByte(':')
			for i, kv := range spairs {
				if i > 0 {
					sigB.WriteByte(',')
				}
				sigB.WriteString(kv[0])
			}
			slots = append(slots, integrations.ShapeBucketSlot{
				Value:           sigB.String(),
				Class:           integrations.ShapeBucketSlotPlain,
				CaseInsensitive: false,
				TrimBlank:       false,
			})
			for _, kv := range spairs {
				slots = append(slots, integrations.ShapeBucketSlot{
					FieldName:       kv[0],
					Value:           kv[1],
					Class:           integrations.ShapeBucketSlotPlain,
					CaseInsensitive: true,
					TrimBlank:       true,
				})
			}
			if len(spairs) == 1 {
				slots = append(slots, absentVirtual)
			}
			continue
		}
		if len(pairs) > 1 {
			sort.Slice(pairs, func(i, j int) bool {
				return pairs[i][0] < pairs[j][0]
			})
		}
		var sigB strings.Builder
		sigB.WriteString("jkey:")
		sigB.WriteString(strconv.Itoa(k))
		sigB.WriteByte(':')
		for i, kv := range pairs {
			if i > 0 {
				sigB.WriteByte(',')
			}
			sigB.WriteString(kv[0])
		}
		slots = append(slots, integrations.ShapeBucketSlot{
			Value:           sigB.String(),
			Class:           integrations.ShapeBucketSlotPlain,
			CaseInsensitive: false,
			TrimBlank:       false,
		})
		for _, kv := range pairs {
			keyName := strings.TrimSuffix(kv[0], "[]")
			uuidVal := kv[1]
			if !isLive && isWrite && m != nil && answerHasData != nil && flags != nil {
				if mysqlResponseEchoesValue(m, uuidVal) {
					*answerHasData = true
					*flags |= integrations.ShapeBucketRecHasData | integrations.ShapeBucketRecEchoesID
				}
			}
			cls := integrations.ShapeBucketSlotUUID
			if scope.atAppStart && !isWrite {
				cls = integrations.ShapeBucketSlotUnsafe
			}
			slots = append(slots, integrations.ShapeBucketSlot{
				FieldName:       keyName,
				Value:           uuidVal,
				Class:           cls,
				CaseInsensitive: true,
				TrimBlank:       true,
			})
		}
		if len(pairs) == 1 {
			slots = append(slots, absentVirtual)
		}
	}
	return slots
}

func mysqlLiveSlotsHaveVirtualJSONScalar(slots []integrations.ShapeBucketSlot) bool {
	for _, sl := range slots {
		if !sl.IsNullOrAbsent && strings.HasPrefix(sl.Value, "jkeys:") {
			return true
		}
	}
	return false
}

// mysqlExtractTopLevelStableJSONScalars scans a top-level JSON object for
// stable non-empty string scalar fields (e.g. "customer":"c-042") suitable for
// non-refusing O(1) narrowing beside an undecided nested array. Returns at most
// 2 pairs sorted deterministically by key name.
func mysqlExtractTopLevelStableJSONScalars(s string) [][2]string {
	n := len(s)
	if n < 7 || n > 8192 || s[0] != '{' || s[n-1] != '}' {
		return nil
	}
	skipWS := func(i int) int {
		for i < n && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
			i++
		}
		return i
	}
	readSimpleStr := func(i int) (string, int, bool, bool) {
		if i >= n || s[i] != '"' {
			return "", i, false, false
		}
		start := i + 1
		i++
		hasEsc := false
		for i < n {
			c := s[i]
			if c == '\\' {
				hasEsc = true
				i += 2
				continue
			}
			if c == '"' {
				return s[start:i], i + 1, hasEsc, true
			}
			i++
		}
		return "", i, hasEsc, false
	}
	skipVal := func(i int) (int, bool) {
		i = skipWS(i)
		if i >= n {
			return i, false
		}
		switch s[i] {
		case '"':
			_, next, _, ok := readSimpleStr(i)
			return next, ok
		case '{', '[':
			depth := 0
			inStr := false
			for i < n {
				c := s[i]
				if inStr {
					if c == '\\' {
						i += 2
						continue
					}
					if c == '"' {
						inStr = false
					}
					i++
					continue
				}
				switch c {
				case '"':
					inStr = true
				case '{', '[':
					depth++
				case '}', ']':
					depth--
					if depth == 0 {
						return i + 1, true
					}
				}
				i++
			}
			return i, false
		default:
			for i < n && s[i] != ',' && s[i] != '}' && s[i] != ']' && s[i] != ' ' && s[i] != '\t' && s[i] != '\r' && s[i] != '\n' {
				i++
			}
			return i, true
		}
	}
	var pairs [][2]string
	i := skipWS(1)
	for i < n-1 {
		i = skipWS(i)
		if i >= n-1 || s[i] == '}' {
			break
		}
		if s[i] == ',' {
			i++
			continue
		}
		k, afterK, kEsc, okK := readSimpleStr(i)
		if !okK {
			return nil
		}
		i = skipWS(afterK)
		if i >= n || s[i] != ':' {
			return nil
		}
		i = skipWS(i + 1)
		if i < n && s[i] == '"' {
			v, afterV, vEsc, okV := readSimpleStr(i)
			if !okV {
				return nil
			}
			i = afterV
			trV := strings.TrimSpace(v)
			if !kEsc && !vEsc && len(k) >= 1 && len(k) <= 64 && len(trV) >= 1 && len(trV) <= 128 &&
				!isMySQLUnsafeJSONUUIDKey(k) &&
				!isAutoLearnRedactedPlaceholder(trV) &&
				!looksLikeMySQLUUID36(trV) &&
				!mysqlValueLooksLikeClockDateOrTime(trV) &&
				!dynamicval.IsAppMintedOrRuntimeBucketValue(k, trV) &&
				!isMySQLTenPlusDigitNumber(trV) {
				pairs = append(pairs, [2]string{k, trV})
			}
			continue
		}
		afterV, okV := skipVal(i)
		if !okV {
			return nil
		}
		i = afterV
	}
	if len(pairs) == 0 {
		return nil
	}
	if len(pairs) > 1 {
		sort.Slice(pairs, func(a, b int) bool {
			return pairs[a][0] < pairs[b][0]
		})
	}
	if len(pairs) > 2 {
		pairs = pairs[:2]
	}
	return pairs
}

// mysqlExtractCanonicalJSONIdentityUUIDs returns every top-level non-unsafe
// identity UUID ("key":"uuid", "key":["uuid"], or bare ["uuid"]) suitable for
// deterministic ShapeBucketIndex virtual slots. If any array contains >=2
// UUID elements (requiring order-insensitive set matching), multiArr is true.
func mysqlExtractCanonicalJSONIdentityUUIDs(s string) (pairs [][2]string, multiArr bool) {
	seenKey := make(map[string]int, 4)
	mysqlWalkJSONTopLevelIdentityUUIDs(s, "", func(k, v string) bool {
		if strings.Contains(k, ".") {
			return true
		}
		if idx, exists := seenKey[k]; exists {
			_ = idx
			multiArr = true
			return false
		}
		seenKey[k] = len(pairs)
		pairs = append(pairs, [2]string{k, v})
		return len(pairs) < 8
	})
	if multiArr {
		return nil, true
	}
	return pairs, false
}

// mysqlExtractAllJSONIdentityUUIDsForWave extracts up to 64 identity UUID
// pairs in one pass for transient wave-level reuse across concurrent callers.
// If more than 64 identity UUIDs are present, capped is true so callers fall
// back directly to key-targeted walking with zero parity drift.
func mysqlExtractAllJSONIdentityUUIDsForWave(s string) (pairs [][2]string, capped bool) {
	const maxWavePairs = 64
	mysqlWalkJSONTopLevelIdentityUUIDs(s, "", func(k, v string) bool {
		if len(pairs) >= maxWavePairs {
			capped = true
			return false
		}
		pairs = append(pairs, [2]string{k, v})
		return true
	})
	return pairs, capped
}

// mysqlExtractAllJSONTopLevelIdentityUUIDs scans top-level "key":"value" pairs,
// "key":["uuid",...] arrays, and bare ["uuid",...] arrays without allocating a
// map/slice tree, returning every non-unsafe identity UUID.
func mysqlExtractAllJSONTopLevelIdentityUUIDs(s string) [][2]string {
	var out [][2]string
	mysqlWalkJSONTopLevelIdentityUUIDs(s, "", func(k, v string) bool {
		out = append(out, [2]string{k, v})
		return len(out) < 16
	})
	return out
}

func mysqlExtractJSONTopLevelIdentityUUIDForKey(s, wantKey string) (string, string, bool) {
	var foundK, foundV string
	found := false
	mysqlWalkJSONTopLevelIdentityUUIDs(s, wantKey, func(k, v string) bool {
		foundK, foundV, found = k, v, true
		return false
	})
	return foundK, foundV, found
}

// mysqlMatchJSONArrayIdentityUUIDForKey reports whether the JSON array at
// wantKey (e.g. "ids[]" or "[]") contains wantUUID (case-insensitive), plus
// a representative recorded UUID when at least one UUID was present.
func mysqlMatchJSONArrayIdentityUUIDForKey(s, wantKey, wantUUID string) (matched bool, firstRec string, ok bool) {
	mysqlWalkJSONTopLevelIdentityUUIDs(s, wantKey, func(_, v string) bool {
		ok = true
		if firstRec == "" {
			firstRec = v
		}
		if strings.EqualFold(v, wantUUID) {
			matched = true
			return false
		}
		return true
	})
	return matched, firstRec, ok
}

func mysqlWalkJSONTopLevelIdentityUUIDs(s, wantKey string, yield func(k, v string) bool) {
	n := len(s)
	if n < 40 {
		return
	}
	isObj := s[0] == '{' && s[n-1] == '}'
	isArr := s[0] == '[' && s[n-1] == ']'
	if !isObj && !isArr {
		return
	}
	skipWS := func(i int) int {
		for i < n && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
			i++
		}
		return i
	}
	readStr := func(i int) (string, int, bool) {
		if i >= n || s[i] != '"' {
			return "", i, false
		}
		start := i + 1
		i++
		for i < n {
			c := s[i]
			if c == '\\' {
				i += 2
				continue
			}
			if c == '"' {
				return s[start:i], i + 1, true
			}
			i++
		}
		return "", i, false
	}
	skipVal := func(i int) (int, bool) {
		i = skipWS(i)
		if i >= n {
			return i, false
		}
		switch s[i] {
		case '"':
			_, next, ok := readStr(i)
			return next, ok
		case '{', '[':
			depth := 0
			inStr := false
			for i < n {
				c := s[i]
				if inStr {
					if c == '\\' {
						i += 2
						continue
					}
					if c == '"' {
						inStr = false
					}
					i++
					continue
				}
				switch c {
				case '"':
					inStr = true
				case '{', '[':
					depth++
				case '}', ']':
					depth--
					if depth == 0 {
						return i + 1, true
					}
				}
				i++
			}
			return i, false
		default:
			for i < n && s[i] != ',' && s[i] != '}' && s[i] != ']' && s[i] != ' ' && s[i] != '\t' && s[i] != '\r' && s[i] != '\n' {
				i++
			}
			return i, true
		}
	}
	const maxJSONWalkDepth = 6
	var walkObj func(i int, prefix string, depth int) (int, bool, bool)
	var walkArr func(i int, arrKey string, depth int) (int, bool, bool)

	walkArr = func(i int, arrKey string, depth int) (int, bool, bool) {
		if i >= n || s[i] != '[' {
			return i, false, false
		}
		i++
		for i < n {
			i = skipWS(i)
			if i >= n {
				return i, false, false
			}
			if s[i] == ']' {
				return i + 1, true, true
			}
			if s[i] == ',' {
				i++
				continue
			}
			if s[i] == '"' {
				v, afterV, okV := readStr(i)
				if !okV {
					return afterV, false, false
				}
				if (wantKey == "" || wantKey == arrKey) && looksLikeMySQLUUID36(v) {
					if !yield(arrKey, v) {
						return afterV, true, false
					}
				}
				i = afterV
				continue
			}
			if s[i] == '{' && depth < maxJSONWalkDepth && (wantKey == "" || strings.HasPrefix(wantKey, arrKey+".")) {
				afterV, okV, cont := walkObj(i, arrKey, depth+1)
				if !okV || !cont {
					return afterV, okV, false
				}
				i = afterV
				continue
			}
			if s[i] == '[' && depth < maxJSONWalkDepth && (wantKey == "" || strings.HasPrefix(wantKey, arrKey+"[]")) {
				afterV, okV, cont := walkArr(i, arrKey+"[]", depth+1)
				if !okV || !cont {
					return afterV, okV, false
				}
				i = afterV
				continue
			}
			afterV, okV := skipVal(i)
			if !okV {
				return afterV, false, false
			}
			i = afterV
		}
		return i, false, false
	}

	walkObj = func(i int, prefix string, depth int) (int, bool, bool) {
		if i >= n || s[i] != '{' {
			return i, false, false
		}
		i++
		for i < n {
			i = skipWS(i)
			if i >= n {
				return i, false, false
			}
			if s[i] == '}' {
				return i + 1, true, true
			}
			if s[i] == ',' {
				i++
				continue
			}
			k, next, ok := readStr(i)
			if !ok {
				return next, false, false
			}
			i = skipWS(next)
			if i >= n || s[i] != ':' {
				return i, false, false
			}
			i = skipWS(i + 1)
			fullKey := k
			if prefix != "" {
				fullKey = prefix + "." + k
			}
			if i < n && s[i] == '"' {
				v, afterV, okV := readStr(i)
				if !okV {
					return afterV, false, false
				}
				if (wantKey == "" || fullKey == wantKey) && !isMySQLUnsafeJSONUUIDKey(k) && looksLikeMySQLUUID36(v) {
					if !yield(fullKey, v) {
						return afterV, true, false
					}
				}
				i = afterV
				continue
			}
			if i < n && s[i] == '[' && !isMySQLUnsafeJSONUUIDKey(k) && depth < maxJSONWalkDepth {
				arrKey := fullKey + "[]"
				if wantKey == "" || wantKey == arrKey || strings.HasPrefix(wantKey, arrKey+".") || strings.HasPrefix(wantKey, arrKey+"[]") {
					afterV, okV, cont := walkArr(i, arrKey, depth+1)
					if !okV || !cont {
						return afterV, okV, false
					}
					i = afterV
					continue
				}
			}
			if i < n && s[i] == '{' && !isMySQLUnsafeJSONUUIDKey(k) && depth < maxJSONWalkDepth {
				if wantKey == "" || strings.HasPrefix(wantKey, fullKey+".") {
					afterV, okV, cont := walkObj(i, fullKey, depth+1)
					if !okV || !cont {
						return afterV, okV, false
					}
					i = afterV
					continue
				}
			}
			afterV, okV := skipVal(i)
			if !okV {
				return afterV, false, false
			}
			i = afterV
		}
		return i, false, false
	}

	if isArr {
		if wantKey == "" || wantKey == "[]" || strings.HasPrefix(wantKey, "[].") || strings.HasPrefix(wantKey, "[][]") {
			_, _, _ = walkArr(0, "[]", 0)
		}
		return
	}
	_, _, _ = walkObj(0, "", 0)
}

func mysqlColNameIsWeekday(col string) bool {
	if col == "" {
		return false
	}
	low := strings.ToLower(strings.TrimSpace(col))
	if idx := strings.LastIndexAny(low, ".` "); idx >= 0 && idx+1 < len(low) {
		low = low[idx+1:]
	}
	low = strings.Trim(low, "`\"'")
	if low == "day_of_week" || low == "dayofweek" || low == "weekday" ||
		low == "dow" || low == "isodow" || low == "wday" ||
		low == "day_of_week_iso" || low == "weekday_iso" || low == "dow_iso" {
		return true
	}
	// Check whole-word tokens for prefixed weekday columns (e.g. run_dow, event_weekday).
	var words []string
	n := len(col)
	for i := 0; i < n; {
		for i < n && (col[i] < 'a' || col[i] > 'z') && (col[i] < 'A' || col[i] > 'Z') {
			i++
		}
		if i >= n {
			break
		}
		j := i + 1
		for j < n && (col[j] >= 'a' && col[j] <= 'z') {
			j++
		}
		if j == i+1 && col[i] >= 'A' && col[i] <= 'Z' {
			for j < n && (col[j] >= 'A' && col[j] <= 'Z') {
				if j+1 < n && col[j+1] >= 'a' && col[j+1] <= 'z' {
					break
				}
				j++
			}
		}
		words = append(words, strings.ToLower(col[i:j]))
		i = j
	}
	for k, w := range words {
		switch w {
		case "weekday", "dayofweek", "dow", "isodow", "wday":
			return true
		case "day":
			if k+2 < len(words) && words[k+1] == "of" && words[k+2] == "week" {
				return true
			}
		}
	}
	return false
}

func tryMySQLShapeBucketRAM(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	gate *strictGate,
	req mysql.Request,
	liveSQL string,
	liveParams int,
	liveReadsAttributes bool,
	decodeCtx *wire.DecodeContext,
	noiseEngine *mocknoise.Engine,
	userBodyNoise map[string][]string,
	opts matchOptions,
	outside bool,
	ramBucket []*models.Mock,
) mysqlShapeBucketResult {
	if !integrations.WindowKindActive(mockDb, models.MySQL) && len(ramBucket) < int(mysqlShapeBucketMinRAMBucket.Load()) {
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	if !mysqlShapeBucketCommonEligible(mockDb, req, liveReadsAttributes, noiseEngine, userBodyNoise, opts) {
		return mysqlShapeBucketResult{outcome: mysqlShapeBucketSlowPath}
	}
	isWrite := mysqlCommandIsWrite(req, decodeCtx)
	subKind := uint8(2)
	viewTag := "out|ram"
	if !outside {
		subKind = 3
		viewTag = "open|ram"
	}
	shapeKeys := mysqlShapeRecordedSetKeys(req, liveSQL, decodeCtx)
	winKeys := liveMySQLWindowKeys(req, decodeCtx)
	var byName map[string]*models.Mock
	ensureByName := func() map[string]*models.Mock {
		if byName != nil {
			return byName
		}
		byName = make(map[string]*models.Mock, len(ramBucket))
		for _, m := range ramBucket {
			if m != nil && m.Name != "" {
				if _, exists := byName[m.Name]; !exists {
					byName[m.Name] = m
				}
			}
		}
		return byName
	}
	streamFn := func(bctx context.Context, shapeKey string, hasRedaction bool, visit func(m *models.Mock) bool) error {
		usedWhole, rerr := mysqlStreamWholeRecordedSetForShape(bctx, mockDb, shapeKeys, shapeKey, hasRedaction, visit)
		if rerr != nil {
			return rerr
		}
		if usedWhole {
			return nil
		}
		// On stores without SetRecordedAll, an inline-literal COM_STMT_EXECUTE
		// ramBucket holds only one exact SQL text rather than the full template
		// shape; fall back to SlowPath so sibling literal variants are never
		// cached under a partial shape index.
		if req.Header != nil && req.Header.Type == comStmtExecute {
			if id := sqlStatementIdentity(liveSQL); id != "" && maskSQLLiterals(id) != id {
				return errMySQLShapeIncompleteRAM
			}
		}
		for _, m := range ramBucket {
			if bctx != nil && bctx.Err() != nil {
				return bctx.Err()
			}
			if m == nil {
				continue
			}
			if rk, ok := mysqlShapeBucketKeyForRec(m, hasRedaction); ok && rk == shapeKey {
				if !visit(m) {
					return nil
				}
			}
		}
		return nil
	}
	hydrateOne := func(name string) (*models.Mock, error) {
		if m := ensureByName()[name]; m != nil {
			return m, nil
		}
		if len(winKeys) > 0 {
			return integrations.HydrateWindowMockByName(mockDb, models.MySQL, winKeys, name)
		}
		return nil, nil
	}
	return mysqlRunShapeBucketQuery(ctx, logger, mockDb, gate, req, liveSQL, liveParams, decodeCtx, isWrite, outside, opts.openTestName, opts.outsideSecondLook, opts.outsideSecondLookEval, subKind, viewTag, streamFn, nil, hydrateOne)
}

var errMySQLShapeIncompleteRAM = errors.New("mysql shape bucket whole recorded set unavailable")

type mysqlGiantStructNoMatchSlot struct{}

type mysqlGiantStructNoMatchCache struct {
	mu       sync.Mutex
	armed    bool
	gen      uint64
	entries  map[string]bool
	inFlight map[string]chan struct{}
}

// mysqlGiantStructOnlyNoCandidate reports whether a giant off-heap cohort
// matched ONLY on an AST structure / coarse window key (zero giant cohort on
// exact or masked SQL) holds zero recordings whose SQL can match liveSQL via
// masked literals, dynamic table rename, or reordered write columns. Checked
// at most once per (staging generation, command, liveSQL) across all callers,
// scanning the whole staged cohort (never caller-view filtered) without
// holding cache.mu across store calls.
func mysqlGiantStructOnlyNoCandidate(
	mockDb integrations.MockMemDb,
	req mysql.Request,
	liveSQL string,
	decodeCtx *wire.DecodeContext,
	mysqlWinKeys []string,
	userBodyNoise map[string][]string,
) bool {
	if mockDb == nil || req.Header == nil || liveSQL == "" || len(userBodyNoise) > 0 || len(mysqlWinKeys) < 3 {
		return false
	}
	cmdType := req.Header.Type
	if cmdType != comQuery && cmdType != comStmtExecute {
		return false
	}
	// Only apply when neither exact (index 0) nor masked (index 1) has a giant
	// off-heap cohort; exact/masked cohorts belong to ShapeBucketIndex.
	if integrations.HasDeferredGiantCohort(mockDb, models.MySQL, mysqlWinKeys[0], mysqlWinKeys[1]) {
		return false
	}
	hasWholeNoise, noiseOK := mysqlSetHasWholeMockNoise(mockDb)
	if !noiseOK || hasWholeNoise {
		return false
	}
	liveID := sqlStatementIdentity(liveSQL)
	if liveID == "" {
		return false
	}
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	cacheKey := cmdType + "\x00" + foldKey(liveID)
	genBefore, hasGen := integrations.RecordedSetGenOf(rootDb)
	var cache *mysqlGiantStructNoMatchCache
	if v, ok := integrations.Keep(rootDb, mysqlGiantStructNoMatchSlot{}, func() any {
		return &mysqlGiantStructNoMatchCache{
			entries:  make(map[string]bool, 16),
			inFlight: make(map[string]chan struct{}, 4),
		}
	}); ok {
		if c, okC := v.(*mysqlGiantStructNoMatchCache); okC && c != nil {
			needArm := false
			c.mu.Lock()
			if !c.armed {
				c.armed = true
				needArm = true
			}
			c.mu.Unlock()
			if needArm {
				integrations.WhenRestaged(rootDb, mysqlGiantStructNoMatchSlot{}, func() {
					c.mu.Lock()
					clear(c.entries)
					c.gen = 0
					c.armed = false
					c.mu.Unlock()
				})
			}
			cache = c
		}
	}
	var doneCh chan struct{}
	if cache != nil {
		for {
			cache.mu.Lock()
			if hasGen && genBefore != 0 && cache.gen == genBefore {
				if noMatch, hit := cache.entries[cacheKey]; hit {
					cache.mu.Unlock()
					return noMatch
				}
			}
			if waitCh, busy := cache.inFlight[cacheKey]; busy {
				cache.mu.Unlock()
				<-waitCh
				continue
			}
			doneCh = make(chan struct{})
			cache.inFlight[cacheKey] = doneCh
			cache.mu.Unlock()
			break
		}
		defer func() {
			cache.mu.Lock()
			delete(cache.inFlight, cacheKey)
			cache.mu.Unlock()
			close(doneCh)
		}()
	}

	canCache := cache != nil && hasGen && genBefore != 0 && integrations.KeptGeneration(genBefore) && !integrations.CallViewMoved(mockDb)
	publish := func(noMatch bool) {
		if !canCache || integrations.CallViewMoved(mockDb) {
			return
		}
		if genAfter, okAfter := integrations.RecordedSetGenOf(rootDb); !okAfter || genAfter != genBefore {
			return
		}
		cache.mu.Lock()
		if cache.gen != genBefore {
			clear(cache.entries)
			cache.gen = genBefore
		} else if len(cache.entries) >= 256 {
			clear(cache.entries)
		}
		cache.entries[cacheKey] = noMatch
		cache.mu.Unlock()
	}

	// Fast 0-load check: if neither the shape bucket nor the normalized coarse
	// bucket (which already accounts for dynamic table names and reordered DML
	// columns) has any recording in the recorded set, no recording can match.
	probeKeys := mysqlShapeRecordedSetKeys(req, liveSQL, decodeCtx)
	if isDMLIdentity(liveID) {
		if pk := mysqlWindowParsedKeysCached(liveID, true); pk.coarseKey != "" {
			prefix := mysqlCoarseKeyPrefix + "q:"
			if cmdType == comStmtExecute {
				prefix = mysqlCoarseKeyPrefix + "e:"
			}
			probeKeys = appendKey(probeKeys, prefix+pk.coarseKey)
		}
	}
	if len(probeKeys) > 0 {
		anyKeyHit := false
		usedIdx, rerr := integrations.RangeAllRecordedSetByKeys(rootDb, models.MySQL, probeKeys, func(_ string, _ func() (*models.Mock, error)) bool {
			anyKeyHit = true
			return false
		})
		if rerr == nil && usedIdx && !anyKeyHit {
			publish(true)
			return true
		}
	}

	// Same column names on a different static table can still share coarseKey;
	// do ONE shared scan over the whole staged structural off-heap cohort
	// (ignoring caller view filters) checking distinct SQL.
	liveMasked := maskSQLLiterals(liveID)
	liveFold := foldKey(liveID)
	seenSQL := make(map[string]struct{}, 16)
	foundPossible := false
	sErr := integrations.StreamWindowOffHeapCohortStaged(
		rootDb,
		models.MySQL,
		mysqlWinKeys[2:],
		256,
		func(chunk []*models.Mock) bool {
			for _, m := range chunk {
				if m == nil || len(m.Spec.MySQLRequests) == 0 {
					continue
				}
				if mysqlMockHasRequestMaskOrNoise(m) {
					foundPossible = true
					return false
				}
				r := &m.Spec.MySQLRequests[0]
				if r.Header == nil || r.Header.Type != cmdType {
					continue
				}
				var recQ string
				if cmdType == comQuery {
					if qp, _ := r.Message.(*mysql.QueryPacket); qp != nil {
						recQ = qp.Query
					}
				} else {
					recQ = r.StoredQuery()
				}
				if recQ == "" {
					foundPossible = true
					return false
				}
				recID := sqlStatementIdentity(recQ)
				if recID == "" {
					continue
				}
				if _, seen := seenSQL[recID]; seen {
					continue
				}
				seenSQL[recID] = struct{}{}
				if (liveMasked != "" && maskSQLLiterals(recID) == liveMasked) ||
					sqlCouldDifferInDynamicTable(recID, liveID) ||
					sqlCouldDifferInReorderedWriteCols(recID, liveID) ||
					foldKey(recID) == liveFold {
					foundPossible = true
					return false
				}
			}
			return true
		},
	)
	noMatch := sErr == nil && !foundPossible
	if sErr == nil {
		publish(noMatch)
	}
	return noMatch
}

type mysqlCoarseSubsetCacheSlot struct{}

type mysqlCoarseSubsetCache struct {
	mu      sync.RWMutex
	gen     uint64
	armed   bool
	entries map[string]bool
}

// mysqlCoarseKeyHasNoExtraRecordedNames reports whether every recording indexed
// under coarseKey is already covered by req's primary shape keys, using
// metadata-only RangeAllRecordedSetByKeys (0 disk loads). When true, retrying
// matchCommandWithCore with coarseKey cannot expose any new off-heap candidate
// beyond pass 1; when uncertain or capped, returns false so pass 2 still runs
// with the full candidate list untouched.
func mysqlCoarseKeyHasNoExtraRecordedNames(
	mockDb integrations.MockMemDb,
	req mysql.Request,
	decodeCtx *wire.DecodeContext,
	coarseKey string,
) bool {
	if mockDb == nil || req.Header == nil || coarseKey == "" {
		return false
	}
	var coarseDiskKey, liveSQL string
	switch req.Header.Type {
	case comQuery:
		val, ok := strings.CutPrefix(coarseKey, winKeyQueryCoarse)
		if !ok || val == "" {
			return false
		}
		coarseDiskKey = mysqlCoarseKeyPrefix + "q:" + val
		if qp, _ := req.Message.(*mysql.QueryPacket); qp != nil {
			liveSQL = qp.Query
		}
	case comStmtExecute:
		val, ok := strings.CutPrefix(coarseKey, winKeyExecCoarse)
		if !ok || val == "" {
			return false
		}
		coarseDiskKey = mysqlCoarseKeyPrefix + "e:" + val
		if ep, _ := req.Message.(*mysql.StmtExecutePacket); ep != nil {
			if decodeCtx != nil && decodeCtx.StmtIDToQuery != nil {
				liveSQL = strings.TrimSpace(decodeCtx.StmtIDToQuery[ep.StatementID])
			}
			if liveSQL == "" {
				liveSQL = strings.TrimSpace(req.StoredQuery())
			}
		}
	default:
		return false
	}
	shapeKeys := mysqlShapeRecordedSetKeys(req, liveSQL, decodeCtx)
	if len(shapeKeys) == 0 {
		return false
	}
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	genBefore, okGen := integrations.RecordedSetGenOf(rootDb)
	cacheKey := shapeKeys[0] + "\x00" + coarseDiskKey
	var cache *mysqlCoarseSubsetCache
	if okGen && genBefore != 0 && integrations.KeptGeneration(genBefore) {
		if raw, kept := integrations.Keep(rootDb, mysqlCoarseSubsetCacheSlot{}, func() any {
			return &mysqlCoarseSubsetCache{entries: make(map[string]bool, 16)}
		}); kept {
			if c, okC := raw.(*mysqlCoarseSubsetCache); okC && c != nil {
				cache = c
				c.mu.RLock()
				if c.gen == genBefore {
					if hit, okHit := c.entries[cacheKey]; okHit {
						c.mu.RUnlock()
						return hit
					}
				}
				c.mu.RUnlock()
			}
		}
	}

	const maxTrackedNames = 65536
	shapeNames := make(map[string]struct{}, 64)
	capped := false
	usedShape, errShape := integrations.RangeAllRecordedSetByKeys(rootDb, models.MySQL, shapeKeys, func(name string, _ func() (*models.Mock, error)) bool {
		if name == "" {
			return true
		}
		if len(shapeNames) >= maxTrackedNames {
			capped = true
			return false
		}
		shapeNames[name] = struct{}{}
		return true
	})
	if errShape != nil || !usedShape || capped {
		return false
	}

	hasExtra := false
	usedCoarse, errCoarse := integrations.RangeAllRecordedSetByKeys(rootDb, models.MySQL, []string{coarseDiskKey}, func(name string, _ func() (*models.Mock, error)) bool {
		if name == "" {
			return true
		}
		if _, ok := shapeNames[name]; !ok {
			hasExtra = true
			return false
		}
		return true
	})
	if errCoarse != nil || !usedCoarse {
		return false
	}

	noExtra := !hasExtra
	if cache != nil && okGen && genBefore != 0 {
		if genAfter, okAfter := integrations.RecordedSetGenOf(rootDb); okAfter && genAfter == genBefore {
			cache.mu.Lock()
			if cache.gen != genBefore {
				clear(cache.entries)
				cache.gen = genBefore
			} else if len(cache.entries) >= 256 {
				clear(cache.entries)
			}
			cache.entries[cacheKey] = noExtra
			needArm := !cache.armed
			if needArm {
				cache.armed = true
			}
			cache.mu.Unlock()
			if needArm {
				integrations.WhenRestaged(rootDb, mysqlCoarseSubsetCacheSlot{}, func() {
					cache.mu.Lock()
					clear(cache.entries)
					cache.gen = 0
					cache.armed = false
					cache.mu.Unlock()
				})
			}
		}
	}
	return noExtra
}
