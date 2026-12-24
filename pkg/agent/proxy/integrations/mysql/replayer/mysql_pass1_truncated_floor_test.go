package replayer_test

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// pass1BoundExec is a COM_STMT_EXECUTE as this keploy records it: the
// statement's types sent (new-params-bound), so it is no legacy recording,
// which the window would pin resident.
func pass1BoundExec(param string) mysql.Request {
	return mysql.Request{PacketBundle: mysql.PacketBundle{
		Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16}, Type: "COM_STMT_EXECUTE"},
		Message: &mysql.StmtExecutePacket{Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 1, NewParamsBindFlag: 1,
			Parameters: []mysql.Parameter{{Type: uint16(mysql.FieldTypeVarString), Value: param}}},
	}}
}

// pass1Pad is 4 KiB of incompressible bulk, as a real result set carries,
// seeded by i: it makes the window's in-window floor shorter than a test's
// recordings.
func pass1Pad(i int) string {
	r := rand.New(rand.NewPCG(uint64(i)+7, 0x5851f42d4c957f2d))
	b := make([]byte, 2<<10)
	for j := range b {
		b[j] = byte(r.Uint32())
	}
	return hex.EncodeToString(b)
}

// TestMySQLPass1_TruncatedFloor_ExactExecuteBeyondFloorBeatsResidentFallback
// drives the Pass-1 (timestamp mode, strict window) MySQL matcher over a
// windowed pool whose active test window holds more mock bytes than the
// truncated eager floor: the first in-window COM_STMT_EXECUTE recordings of
// the live statement (other parameters, the FIFO fallback) are resident, the
// one recording of the live parameters sits beyond the floor, off-heap, and
// the statement's cohort (>64 mocks, over budget) is deferred for streaming.
// An unwindowed pool (KEPLOY_MOCK_WINDOW=off, and origin/main, which never
// windowed Pass-1) serves the exact recording; so must the windowed one.
func TestMySQLPass1_TruncatedFloor_ExactExecuteBeyondFloorBeatsResidentFallback(t *testing.T) {
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	winStart := base
	winEnd := base.Add(10 * time.Second)
	const stmtSQL = "SELECT payload FROM orders WHERE id = ?"
	newExec := func(name, param string, at time.Time, i int) *models.Mock {
		exec := pass1BoundExec(param)
		exec.SetStoredQuery(stmtSQL)
		m := diffMock(name, "c1", []mysql.Request{exec}, at, models.LifetimeSession, "mocks")
		m.Spec.Metadata["pad"] = pass1Pad(i)
		return m
	}

	var pool []*models.Mock
	pool = append(pool, diffPrepareMock("p1-prep-1", "c1", stmtSQL, 1, base.Add(-10*time.Second)))
	const totalExecs = 160
	for i := 0; i < totalExecs-1; i++ {
		pool = append(pool, newExec(fmt.Sprintf("exec-fallback-%03d", i), fmt.Sprintf("other-%03d", i), base.Add(time.Duration(i+1)*10*time.Millisecond), i))
	}
	pool = append(pool, newExec("exec-exact-offheap", "target-exact", base.Add(5*time.Second), totalExecs))

	unlimCopies := make([]*models.Mock, len(pool))
	for i, m := range pool {
		unlimCopies[i] = m.DeepCopy()
	}
	unlimitedMM := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer unlimitedMM.Close()
	unlimitedMM.SetMocksWithWindow(nil, unlimCopies, winStart, winEnd)
	unlimitedMM.SetCurrentTestWindow(winStart, winEnd)

	const budget = 64 << 10
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), budget)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	defer func() { _ = disk.Close() }()
	disk.SetIndexBudget(1 << 20)
	disk.SetSortByReqTime()
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, m := range pool {
		if err := disk.Add(m.DeepCopy()); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}
	disk.Finalize()
	win, err := proxy.NewUnfilteredWindow(disk, budget, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	win.SetTimestampStrict(true)
	windowedMM := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer windowedMM.Close()
	windowedMM.SetUnfilteredWindow(win)
	windowedMM.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
	windowedMM.SetMocksWithWindow(nil, nil, winStart, winEnd)
	windowedMM.SetCurrentTestWindow(winStart, winEnd)
	st := win.Stats()
	t.Logf("window after staging: total=%d resident=%d pinned=%d floor=[%d,%d) band=[%d,%d) residentBytes=%d", st.TotalMocks, st.ResidentMocks, st.PinnedMocks, st.FloorLo, st.FloorHi, st.BandLo, st.BandHi, st.ResidentBytes)

	resWin, err := windowedMM.GetSessionMocksInWindow(winStart, winEnd)
	if err != nil {
		t.Fatalf("GetSessionMocksInWindow: %v", err)
	}
	hasFallback, hasExact := false, false
	for _, mk := range resWin {
		if mk == nil {
			continue
		}
		hasFallback = hasFallback || strings.HasPrefix(mk.Name, "exec-fallback-")
		hasExact = hasExact || mk.Name == "exec-exact-offheap"
	}
	// Reported, not required: origin/main keeps the whole window resident
	// (and must serve the same); a WP9 build leaves the exact one off-heap.
	t.Logf("resident in window: %d of %d, fallback resident=%v exact resident=%v", len(resWin), st.TotalMocks, hasFallback, hasExact)

	dctx := &wire.DecodeContext{
		Mode:               models.MODE_TEST,
		LastOp:             wire.NewLastOpMap(),
		ServerGreetings:    wire.NewGreetings(),
		PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{},
		StmtIDToQuery:      map[uint32]string{1: stmtSQL},
		NextStmtID:         2,
	}
	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	liveReq := pass1BoundExec("target-exact")
	uResp, uOk, uMiss, uErr := replayer.MatchCommandForTest(ctx, zap.NewNop(), liveReq, unlimitedMM, dctx, nil, false)
	wResp, wOk, wMiss, wErr := replayer.MatchCommandForTest(ctx, zap.NewNop(), liveReq, windowedMM, dctx, nil, false)
	if uErr != nil || wErr != nil || !uOk || !wOk {
		t.Fatalf("match failed: unlim=(%v,%q,%v) win=(%v,%q,%v)", uOk, uMiss, uErr, wOk, wMiss, wErr)
	}
	t.Logf("served: unwindowed=%q windowed=%q giant-deferred=%v", uResp.Payload, wResp.Payload, integrations.HasDeferredGiantCohort(windowedMM, models.MySQL))
	if uResp.Payload != "exec-exact-offheap" {
		t.Fatalf("reference (unwindowed) served %q, want \"exec-exact-offheap\"", uResp.Payload)
	}
	if wResp.Payload != uResp.Payload {
		t.Fatalf("windowed Pass-1 served %q, the unwindowed pool %q: a resident in-window fallback shadowed the exact off-heap recording", wResp.Payload, uResp.Payload)
	}
	if disk.LoadAllCalls() != 0 {
		t.Fatalf("Pass-1 MySQL match triggered LoadAll=%d, want 0", disk.LoadAllCalls())
	}
}

// TestMySQLPass1_TruncatedFloor_TxSpanOwnerSeesOffHeapCommit replays, over a
// windowed Pass-1 pool (timestamp mode, recorded windows seeded) whose
// truncated eager floor ends before the test's transactions, the
// first query after START TRANSACTION of a test whose transaction outlives a
// short concurrent test. Two connections ran the same SELECT inside the
// short test's window: c-in in a transaction wholly inside it, c-out in one
// that began there and committed 70ms later, inside the open (outer) window
// only. The transaction span rule (ownerRank, txSpanOf) gives c-out's
// recording to the outer test only when it sees c-out's later INSERT and
// COMMIT, which sit beyond the floor, off-heap. The unwindowed pool
// (KEPLOY_MOCK_WINDOW=off, and origin/main, which never windowed Pass-1)
// serves c-out's recording; so must the windowed one.
func TestMySQLPass1_TruncatedFloor_TxSpanOwnerSeesOffHeapCommit(t *testing.T) {
	const (
		beginSQL = "START TRANSACTION"
		custSQL  = "SELECT id FROM customers WHERE id = 'cust-hot'"
		insOut   = "INSERT INTO orders (id) VALUES ('ord-out')"
		insIn    = "INSERT INTO orders (id) VALUES ('ord-in')"
		commit   = "COMMIT"
	)
	recs := []connRec{
		{"in-begin/tx", "c-in", beginSQL, 11 * time.Millisecond, 0},
		{"in-cust/tx", "c-in", custSQL, 12 * time.Millisecond, 0},
		{"in-ins/tx", "c-in", insIn, 15 * time.Millisecond, 0},
		{"in-commit/on", "c-in", commit, 18 * time.Millisecond, 0},
		{"out-begin/tx", "c-out", beginSQL, 13 * time.Millisecond, 0},
		{"out-cust/tx", "c-out", custSQL, 14 * time.Millisecond, 0},
		{"out-ins/tx", "c-out", insOut, 84 * time.Millisecond, 0},
		{"out-commit/on", "c-out", commit, 86 * time.Millisecond, 0},
	}
	pool, _ := connPool(recs)
	// Recordings of a keploy that stated no lifetime: MySQL data in the
	// session pool, which Pass-1 windows.
	for _, m := range pool {
		if m.TestModeInfo.Lifetime == models.LifetimePerTest {
			m.TestModeInfo.Lifetime = models.LifetimeSession
		}
	}
	// Reads of another connection early in the outer window fill the
	// truncated floor, so every transaction recording sits beyond it.
	for i := 0; i < 48; i++ {
		m := diffMock(fmt.Sprintf("pad-%02d/on", i), "c-pad", []mysql.Request{queryReq(fmt.Sprintf("SELECT note FROM notes WHERE n = %d", i))},
			diffBase.Add(time.Duration(100+i*150)*time.Microsecond), models.LifetimeSession, "mocks")
		connAnswer(m)
		m.Spec.Metadata["pad"] = pass1Pad(1000 + i)
		pool = append(pool, m)
	}
	windows := []models.TestWindow{
		{TestCase: "outer", Start: diffBase, End: diffBase.Add(100 * time.Millisecond)},
		{TestCase: "inner", Start: diffBase.Add(10 * time.Millisecond), End: diffBase.Add(20 * time.Millisecond)},
		{TestCase: "u2", Start: diffBase.Add(80 * time.Millisecond), End: diffBase.Add(90 * time.Millisecond)},
	}
	winStart, winEnd := windows[0].Start, windows[0].End

	unlimCopies := make([]*models.Mock, len(pool))
	for i, m := range pool {
		unlimCopies[i] = m.DeepCopy()
	}
	unlimitedMM := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer unlimitedMM.Close()
	unlimitedMM.SeedRecordedWindows(windows)
	unlimitedMM.SetMocksWithWindow(nil, unlimCopies, winStart, winEnd)
	unlimitedMM.SetCurrentTestWindow(winStart, winEnd)

	const budget = 64 << 10
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), budget)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	defer func() { _ = disk.Close() }()
	disk.SetIndexBudget(1 << 20)
	disk.SetSortByReqTime()
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, m := range pool {
		if err := disk.Add(m.DeepCopy()); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}
	disk.Finalize()
	win, err := proxy.NewUnfilteredWindow(disk, budget, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	win.SetTimestampStrict(true)
	windowedMM := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer windowedMM.Close()
	windowedMM.SetUnfilteredWindow(win)
	windowedMM.SeedRecordedWindows(windows)
	windowedMM.SetMocksWithWindow(nil, nil, models.BaseTime, diffBase.Add(time.Hour))
	windowedMM.SetMocksWithWindow(nil, nil, winStart, winEnd)
	windowedMM.SetCurrentTestWindow(winStart, winEnd)
	st := win.Stats()
	t.Logf("window after staging: total=%d resident=%d pinned=%d floor=[%d,%d) residentBytes=%d", st.TotalMocks, st.ResidentMocks, st.PinnedMocks, st.FloorLo, st.FloorHi, st.ResidentBytes)
	resWin, err := windowedMM.GetSessionMocksInWindow(winStart, winEnd)
	if err != nil {
		t.Fatalf("GetSessionMocksInWindow: %v", err)
	}
	commitResident := false
	for _, mk := range resWin {
		commitResident = commitResident || (mk != nil && mk.Name == "out-commit/on")
	}
	// Reported, not required: origin/main keeps the whole window resident.
	t.Logf("resident in window: %d of %d, out-commit resident=%v", len(resWin), st.TotalMocks, commitResident)

	replay := func(db integrations.MockMemDb) []string {
		ctx, dctx := connLive("L1")
		var got []string
		for _, sql := range []string{beginSQL, custSQL, "INSERT INTO orders (id) VALUES ('live-out')", commit} {
			resp, ok, _, err := replayer.MatchWithEngineForTest(ctx, zap.NewNop(), connReq(sql), db, dctx, nil)
			if err != nil {
				t.Fatalf("%q: %v", sql, err)
			}
			if !ok || resp == nil {
				got = append(got, "miss")
				continue
			}
			got = append(got, resp.Payload)
		}
		return got
	}
	want := []string{"out-begin/tx", "out-cust/tx", "out-ins/tx", "out-commit/on"}
	u, w := replay(unlimitedMM), replay(windowedMM)
	t.Logf("served: unwindowed=%v windowed=%v", u, w)
	for i := 1; i < len(want); i++ {
		if u[i] != want[i] {
			t.Fatalf("reference (unwindowed) call %d served %q, want %q (all: %v)", i, u[i], want[i], u)
		}
		if w[i] != u[i] {
			t.Fatalf("windowed Pass-1 call %d served %q, the unwindowed pool %q: the transaction span read only resident recordings (all: windowed=%v unwindowed=%v)", i, w[i], u[i], w, u)
		}
	}
	if disk.LoadAllCalls() != 0 {
		t.Fatalf("Pass-1 MySQL match triggered LoadAll=%d, want 0", disk.LoadAllCalls())
	}
}

// countingStreamDB wraps MockManager to count full-cohort off-heap streams and
// optionally inject an error into StreamWindowOffHeapInWindow.
type countingStreamDB struct {
	*proxy.MockManager
	fullStreams int
	inWinCalls  int
	inWinErr    error
}

func (c *countingStreamDB) BaseMockDb() integrations.MockMemDb { return c.MockManager }

func (c *countingStreamDB) StreamWindowOffHeapCohort(kind models.Kind, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	c.fullStreams++
	return c.MockManager.StreamWindowOffHeapCohort(kind, keys, chunkSize, visit)
}

func (c *countingStreamDB) StreamWindowOffHeapInWindow(kind models.Kind, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	c.inWinCalls++
	if c.inWinErr != nil {
		return c.inWinErr
	}
	return c.MockManager.StreamWindowOffHeapInWindow(kind, chunkSize, visit)
}

// TestMySQLPass2_GiantCohort_WindowPassSettlesWithoutOffHeapStream verifies
// that a hot MySQL prepared statement with >4096 recordings across many tests
// settles inside windowPass in Pass-2 (mapping mode, where the active window
// is already resident) with zero full-cohort off-heap disk streams.
func TestMySQLPass2_GiantCohort_WindowPassSettlesWithoutOffHeapStream(t *testing.T) {
	const (
		numTests     = 250
		execsPerTest = 20
		hotQuery     = "SELECT * FROM items WHERE id = ?"
	)
	base := time.Date(2026, 7, 1, 14, 0, 0, 0, time.UTC)
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 256<<10)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)
	disk.SetSortByReqTime()
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	prep := diffPrepareMock("prep-hot", "c1", hotQuery, 1, base.Add(-time.Second))
	if err := disk.Add(prep); err != nil {
		t.Fatalf("disk.Add(prep): %v", err)
	}

	var midWindowNames []string
	midTest := numTests / 2
	midStart := base.Add(time.Duration(midTest) * 10 * time.Second)
	midEnd := midStart.Add(5 * time.Second)
	for ti := 0; ti < numTests; ti++ {
		tStart := base.Add(time.Duration(ti) * 10 * time.Second)
		for ei := 0; ei < execsPerTest; ei++ {
			id := ti*execsPerTest + ei
			name := fmt.Sprintf("exec-%05d", id)
			ts := tStart.Add(time.Duration(ei) * 10 * time.Millisecond)
			exec := pass1BoundExec(fmt.Sprintf("item-%d", id))
			exec.SetStoredQuery(hotQuery)
			m := diffMock(name, "c1", []mysql.Request{exec}, ts, models.LifetimeSession, fmt.Sprintf("row-%d", id))
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add(%s): %v", name, err)
			}
			if ti == midTest {
				midWindowNames = append(midWindowNames, name)
			}
		}
	}
	disk.Finalize()
	win, err := proxy.NewUnfilteredWindow(disk, 256<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetUnfilteredWindow(win)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
	if !mm.SetFilteredMocksWithMappingWindow(nil, midWindowNames, midStart, midEnd) {
		t.Fatal("SetFilteredMocksWithMappingWindow failed")
	}
	mm.SetCurrentTestWindow(midStart, midEnd)

	cdb := &countingStreamDB{MockManager: mm}
	dctx := &wire.DecodeContext{
		PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumColumns: 1, NumParams: 1}},
		StmtIDToQuery:      map[uint32]string{1: hotQuery},
	}
	for ei := 0; ei < execsPerTest; ei++ {
		id := midTest*execsPerTest + ei
		resp, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), pass1BoundExec(fmt.Sprintf("item-%d", id)), cdb, dctx, nil)
		if err != nil || !ok || resp == nil {
			t.Fatalf("exec %d: ok=%v resp=%v err=%v", id, ok, resp, err)
		}
		if want := fmt.Sprintf("exec-%05d", id); resp.Payload != want {
			t.Fatalf("exec %d served %q, want %q", id, resp.Payload, want)
		}
	}
	if cdb.fullStreams != 0 {
		t.Fatalf("Pass-2 giant MySQL cohort triggered %d full off-heap streams, want 0 (windowPass must settle from resident window)", cdb.fullStreams)
	}
}

// TestMySQLPass1_TruncatedFloor_TxSpanDiskReadErrorPropagates verifies that a
// disk read error inside txSpanMocks (StreamWindowOffHeapInWindow) is returned
// to the caller rather than silently falling back to resident-only ownership.
func TestMySQLPass1_TruncatedFloor_TxSpanDiskReadErrorPropagates(t *testing.T) {
	const (
		beginSQL = "START TRANSACTION"
		custSQL  = "SELECT * FROM customers WHERE id = 1"
		commit   = "COMMIT"
	)
	recs := []connRec{
		{"err-begin/tx", "c-err", beginSQL, 11 * time.Millisecond, 0},
		{"err-cust/tx", "c-err", custSQL, 12 * time.Millisecond, 0},
		{"err-commit/on", "c-err", commit, 86 * time.Millisecond, 0},
	}
	pool, _ := connPool(recs)
	for _, m := range pool {
		if m.TestModeInfo.Lifetime == models.LifetimePerTest {
			m.TestModeInfo.Lifetime = models.LifetimeSession
		}
	}
	for i := 0; i < 40; i++ {
		pad := diffMock(fmt.Sprintf("pad-err-%02d/on", i), "c-pad", []mysql.Request{queryReq(fmt.Sprintf("SELECT note FROM notes WHERE n = %d", i))},
			diffBase.Add(time.Duration(20000+i*150)*time.Microsecond), models.LifetimeSession, "mocks")
		connAnswer(pad)
		pad.Spec.Metadata["pad"] = pass1Pad(2000 + i)
		pool = append(pool, pad)
	}
	winStart, winEnd := diffBase, diffBase.Add(100*time.Millisecond)
	windows := []models.TestWindow{
		{TestCase: "outer", Start: winStart, End: winEnd},
		{TestCase: "inner", Start: diffBase.Add(10 * time.Millisecond), End: diffBase.Add(20 * time.Millisecond)},
	}

	const budget = 64 << 10
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), budget)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(1 << 20)
	disk.SetSortByReqTime()
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, m := range pool {
		if err := disk.Add(m.DeepCopy()); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}
	disk.Finalize()
	win, err := proxy.NewUnfilteredWindow(disk, budget, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	win.SetTimestampStrict(true)
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetUnfilteredWindow(win)
	mm.SeedRecordedWindows(windows)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, diffBase.Add(time.Hour))
	mm.SetMocksWithWindow(nil, nil, winStart, winEnd)
	mm.SetCurrentTestWindow(winStart, winEnd)

	sentinel := errors.New("synthetic disk read failure in txSpan")
	cdb := &countingStreamDB{MockManager: mm, inWinErr: sentinel}
	ctx, dctx := connLive("L-err")
	dctx.InTx = true
	_, _, _, err = replayer.MatchWithEngineForTest(ctx, zap.NewNop(), connReq(custSQL), cdb, dctx, nil)
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected txSpan disk read error %v to propagate, got err=%v inWinCalls=%d", sentinel, err, cdb.inWinCalls)
	}
}
