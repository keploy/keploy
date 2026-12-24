package replayer_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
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

type cohortCountingDB struct {
	*proxy.MockManager
	rawStreams  atomic.Int64
	fullStreams atomic.Int64
	decodesAt   atomic.Int64
}

func (c *cohortCountingDB) BaseMockDb() integrations.MockMemDb { return c.MockManager }

func (c *cohortCountingDB) StreamWindowOffHeapCohort(kind models.Kind, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	c.fullStreams.Add(1)
	return c.MockManager.StreamWindowOffHeapCohort(kind, keys, chunkSize, visit)
}

func (c *cohortCountingDB) StreamWindowDiskCohortRaw(kind models.Kind, keys []string, chunkSize int, visit func(globalIdx int, mk *models.Mock) bool) error {
	c.rawStreams.Add(1)
	return c.MockManager.StreamWindowDiskCohortRaw(kind, keys, chunkSize, visit)
}

func (c *cohortCountingDB) WindowDecodeOffHeapAt(globalIdx int) (*models.Mock, error) {
	c.decodesAt.Add(1)
	return c.MockManager.WindowDecodeOffHeapAt(globalIdx)
}

// TestMySQLCohortIndex_SameStatement1000Calls_2500SharedRecordings_DecodesOnce
// verifies that executing the same hot MySQL statement 1,000 times against
// 2,500 shared off-heap recordings decodes the cohort from disk ONCE, keeps
// the compact index (keys, positions), hydrates only the winning mock per
// call, and serves byte-for-byte identical answers.
func TestMySQLCohortIndex_SameStatement1000Calls_2500SharedRecordings_DecodesOnce(t *testing.T) {
	const (
		sharedCount = 2500
		liveCalls   = 1000
		hotQuery    = "SELECT * FROM items WHERE id = ?"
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

	prep := diffPrepareMock("prep-hot", "c1", hotQuery, 1, base.Add(-2*time.Second))
	if err := disk.Add(prep); err != nil {
		t.Fatalf("add prep: %v", err)
	}
	sentinel := diffMock("map-sentinel", "c1", []mysql.Request{queryReq("SELECT 1")}, base.Add(time.Hour), models.LifetimeSession, "sentinel")
	if err := disk.Add(sentinel); err != nil {
		t.Fatalf("add sentinel: %v", err)
	}

	pad := pass1Pad(77)
	for i := 0; i < sharedCount; i++ {
		ts := base.Add(time.Duration(i) * time.Millisecond)
		exec := pass1BoundExec(fmt.Sprintf("item-%d", i))
		exec.SetStoredQuery(hotQuery)
		m := diffMock(fmt.Sprintf("sh-%05d", i), "c1", []mysql.Request{exec}, ts, models.LifetimeSession, fmt.Sprintf("row-%d", i))
		m.Spec.Metadata["pad"] = pad
		if err := disk.Add(m); err != nil {
			t.Fatalf("add %d: %v", i, err)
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
	winStart, winEnd := base.Add(time.Hour), base.Add(time.Hour+time.Minute)
	if !mm.SetFilteredMocksWithMappingWindow(nil, []string{"map-sentinel"}, winStart, winEnd) {
		t.Fatal("SetFilteredMocksWithMappingWindow failed")
	}
	mm.SetCurrentTestWindow(winStart, winEnd)

	cdb := &cohortCountingDB{MockManager: mm}
	dctx := &wire.DecodeContext{
		PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumColumns: 1, NumParams: 1}},
		StmtIDToQuery:      map[uint32]string{1: hotQuery},
	}

	for i := 0; i < liveCalls; i++ {
		target := (i*7 + 13) % sharedCount
		resp, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), pass1BoundExec(fmt.Sprintf("item-%d", target)), cdb, dctx, nil)
		if err != nil || !ok || resp == nil {
			t.Fatalf("call %d (item-%d): ok=%v resp=%v err=%v", i, target, ok, resp, err)
		}
		if want := fmt.Sprintf("sh-%05d", target); resp.Payload != want {
			t.Fatalf("call %d: got payload %q, want %q", i, resp.Payload, want)
		}
	}

	if got := cdb.rawStreams.Load(); got != 1 {
		t.Fatalf("StreamWindowDiskCohortRaw called %d times across %d calls, want 1 (decode once per cohort)", got, liveCalls)
	}
	if got := cdb.fullStreams.Load(); got != 0 {
		t.Fatalf("StreamWindowOffHeapCohort called %d times, want 0 (cached cohort index handles giant cohort)", got)
	}
	if got := cdb.decodesAt.Load(); got == 0 || got > liveCalls {
		t.Fatalf("WindowDecodeOffHeapAt called %d times, want in [1, %d] (at most one single-mock decode per call)", got, liveCalls)
	}
}

// TestMySQLCohortIndex_FallbackAndConcurrentRace verifies non-exact fallback
// (byExact miss -> full in-memory cohort scan without re-decoding disk),
// Pass-1 truncated floor, and race-free concurrent queries sharing one index.
func TestMySQLCohortIndex_FallbackAndConcurrentRace(t *testing.T) {
	const sharedCount = 2500
	base := time.Date(2026, 7, 1, 14, 0, 0, 0, time.UTC)
	pad := pass1Pad(99)

	buildPool := func() []*models.Mock {
		out := make([]*models.Mock, 0, sharedCount)
		for i := 0; i < sharedCount; i++ {
			ts := base.Add(time.Duration(i) * time.Millisecond)
			m := diffMock(
				fmt.Sprintf("q-%05d", i),
				"c1",
				[]mysql.Request{queryReq(fmt.Sprintf("SELECT * FROM events WHERE seq = %d", i))},
				ts,
				models.LifetimeSession,
				fmt.Sprintf("ev-%d", i),
			)
			m.Spec.Metadata["pad"] = pad
			out = append(out, m)
		}
		return out
	}

	// Unwindowed reference pool.
	refMM := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(refMM.Close)
	refMM.SetMocksWithWindow(nil, buildPool(), base, base.Add(time.Hour))
	refMM.SetCurrentTestWindow(base, base.Add(time.Hour))

	// Windowed pool with small budget (Pass-1 truncated floor).
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 256<<10)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)
	disk.SetSortByReqTime()
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, m := range buildPool() {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add: %v", err)
		}
	}
	disk.Finalize()
	win, err := proxy.NewUnfilteredWindow(disk, 256<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	winMM := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(winMM.Close)
	winMM.SetUnfilteredWindow(win)
	winMM.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
	winMM.SetMocksWithWindow(nil, nil, base, base.Add(time.Hour))
	winMM.SetCurrentTestWindow(base, base.Add(time.Hour))
	cdb := &cohortCountingDB{MockManager: winMM}

	// 1. Drifted literal query (not in byExact -> exercises full in-memory
	//    cohort scan fallback) must match unwindowed reference byte-for-byte.
	driftedReq := queryReq("SELECT * FROM events WHERE seq = 999999")
	refResp, refOK, _, refErr := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), driftedReq, refMM, &wire.DecodeContext{}, nil)
	winResp, winOK, _, winErr := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), driftedReq, cdb, &wire.DecodeContext{}, nil)
	if refErr != nil || winErr != nil || !refOK || !winOK || refResp == nil || winResp == nil || refResp.Payload != winResp.Payload {
		t.Fatalf("drifted fallback mismatch: ref=(%v,%v,%v) win=(%v,%v,%v)", refOK, refResp, refErr, winOK, winResp, winErr)
	}

	// 2. Concurrent exact queries sharing the cached cohort index under -race.
	var wg sync.WaitGroup
	errCh := make(chan error, 8*25)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			for k := 0; k < 25; k++ {
				id := 500 + gid*100 + k
				req := queryReq(fmt.Sprintf("SELECT * FROM events WHERE seq = %d", id))
				resp, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, cdb, &wire.DecodeContext{}, nil)
				if err != nil || !ok || resp == nil || resp.Payload != fmt.Sprintf("q-%05d", id) {
					errCh <- fmt.Errorf("goroutine %d id %d: ok=%v resp=%v err=%w", gid, id, ok, resp, err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatal(e)
	}
	if got := cdb.fullStreams.Load(); got != 0 {
		t.Fatalf("StreamWindowOffHeapCohort called %d times, want 0", got)
	}
}

// TestMySQLCohortIndex_PreservesAnsweredStatusForTxAgrees verifies Point 67:
// cached cohort stubs preserve MySQL server status flags (serverStatusInTrans)
// so txAgrees inside matchCommand selects the in-transaction recording over an
// earlier non-transactional recording identically to the unwindowed pool.
func TestMySQLCohortIndex_PreservesAnsweredStatusForTxAgrees(t *testing.T) {
	const (
		sharedCount = 2500
		hotQuery    = "SELECT * FROM accounts WHERE id = 42"
	)
	base := time.Date(2026, 7, 1, 14, 0, 0, 0, time.UTC)
	pad := pass1Pad(123)

	buildPool := func() []*models.Mock {
		out := make([]*models.Mock, 0, sharedCount+2)
		for i := 0; i < sharedCount; i++ {
			ts := base.Add(time.Duration(i) * time.Millisecond)
			m := diffMock(fmt.Sprintf("pad-%05d", i), "c-pad", []mysql.Request{queryReq(fmt.Sprintf("SELECT * FROM accounts WHERE id = %d", 100+i))}, ts, models.LifetimeSession, "pad")
			m.Spec.Metadata["pad"] = pad
			out = append(out, m)
		}
		// Earlier non-transactional recording (StatusFlags = 0x0002 autocommit, InTx = false)
		nonTx := diffMock("acct-nontx", "c1", []mysql.Request{queryReq(hotQuery)}, base.Add(3*time.Second), models.LifetimeSession, "nontx")
		nonTx.Spec.Metadata["pad"] = pad
		nonTx.Spec.MySQLResponses = []mysql.Response{{Payload: "nontx-resp", PacketBundle: mysql.PacketBundle{Message: &mysql.OKPacket{StatusFlags: 0x0002}}}}
		// Later in-transaction recording (StatusFlags = 0x0001 SERVER_STATUS_IN_TRANS)
		inTx := diffMock("acct-intx", "c2", []mysql.Request{queryReq(hotQuery)}, base.Add(4*time.Second), models.LifetimeSession, "intx")
		inTx.Spec.Metadata["pad"] = pad
		inTx.Spec.MySQLResponses = []mysql.Response{{Payload: "intx-resp", PacketBundle: mysql.PacketBundle{Message: &mysql.OKPacket{StatusFlags: 0x0001}}}}
		out = append(out, nonTx, inTx)
		return out
	}

	winStart, winEnd := base, base.Add(time.Hour)
	refMM := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(refMM.Close)
	refMM.SetMocksWithWindow(nil, buildPool(), winStart, winEnd)
	refMM.SetCurrentTestWindow(winStart, winEnd)

	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 256<<10)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)
	disk.SetSortByReqTime()
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, m := range buildPool() {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add: %v", err)
		}
	}
	disk.Finalize()
	win, err := proxy.NewUnfilteredWindow(disk, 256<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	winMM := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(winMM.Close)
	winMM.SetUnfilteredWindow(win)
	winMM.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
	winMM.SetMocksWithWindow(nil, nil, winStart, winEnd)
	winMM.SetCurrentTestWindow(winStart, winEnd)

	dctx := &wire.DecodeContext{InTx: true}
	refResp, refOK, _, refErr := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), queryReq(hotQuery), refMM, dctx, nil)
	winResp, winOK, _, winErr := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), queryReq(hotQuery), winMM, dctx, nil)
	if refErr != nil || winErr != nil || !refOK || !winOK || refResp == nil || winResp == nil {
		t.Fatalf("match failed: ref=(%v,%v,%v) win=(%v,%v,%v)", refOK, refResp, refErr, winOK, winResp, winErr)
	}
	if refResp.Payload != "intx-resp" || winResp.Payload != refResp.Payload {
		t.Fatalf("txAgrees stub mismatch: ref=%q win=%q want %q", refResp.Payload, winResp.Payload, "intx-resp")
	}
}
