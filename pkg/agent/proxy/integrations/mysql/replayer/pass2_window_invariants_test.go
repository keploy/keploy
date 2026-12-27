package replayer_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	mysqlreplayer "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func runStuckInFlightBoundaryScenario(t *testing.T, windowed, stuck bool, twinAt time.Duration) []string {
	t.Helper()
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	const twinSQL = "SELECT v FROM rvtwin WHERE k = 1"
	var mocks []*models.Mock
	for j := 0; j < 3; j++ {
		mocks = append(mocks, makeScaleMySQLMock(fmt.Sprintf("twin-%d", j), twinSQL, base.Add(twinAt+time.Duration(j)*time.Second)))
	}
	for j := 0; j < 3000; j++ {
		mocks = append(mocks, makeScaleMySQLMock(fmt.Sprintf("fill-%04d", j), fmt.Sprintf("SELECT f FROM rvfill WHERE id = %d", j), base.Add(time.Duration(j)*100*time.Millisecond)))
	}
	mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	var win *proxyPkg.UnfilteredWindow
	if windowed {
		disk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 256<<10)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = disk.Close() }()
		disk.SetIndexBudget(8 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
		for _, m := range mocks {
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
		}
		disk.Finalize()
		win, err = proxyPkg.NewUnfilteredWindow(disk, 1<<20, nil, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mm.SetUnfilteredWindow(win)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
	} else {
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, base.Add(2*time.Hour))
	}
	var out []string
	call := func(tag string) {
		ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
		q := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(twinSQL) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Query: twinSQL},
		}}
		resp, ok, _, err := mysqlreplayer.MatchCommandForTest(ctx, zap.NewNop(), q, mm, &wire.DecodeContext{}, nil, false)
		name := ""
		if resp != nil {
			name = resp.Payload
		}
		out = append(out, fmt.Sprintf("%s ok=%v name=%s err=%v", tag, ok, name, err))
	}
	stage := func(i int) {
		s := base.Add(time.Duration(10+i) * time.Second)
		e := s.Add(500 * time.Millisecond)
		mapping := []string{fmt.Sprintf("fill-%04d", 100+i)}
		if !mm.SetFilteredMocksWithMappingWindow(nil, mapping, s, e) {
			mm.SetMocksWithWindow(nil, mocks, s, e)
			out = append(out, fmt.Sprintf("T%d restaged-full", i))
		}
		mm.SetCurrentTestWindow(s, e)
	}
	stage(0)
	call("T0 a")
	call("T0 b")
	var release func()
	if stuck {
		release = mm.BeginWindowCall()
	}
	stage(1)
	call("T1 a")
	if release != nil {
		release()
	}
	stage(2)
	call("T2 a")
	if win != nil && stuck {
		st := win.Stats()
		if st.EvictionDeferred < 1 {
			t.Errorf("expected EvictionDeferred >= 1 when call held across boundary, got %d", st.EvictionDeferred)
		}
		if st.InFlightCalls != 0 {
			t.Errorf("expected InFlightCalls == 0 after release, got %d", st.InFlightCalls)
		}
	}
	return out
}

// TestPass2Window_StuckInFlightBoundarySameResults verifies that deferring
// boundary eviction while a matcher call is in flight NEVER defers boundary
// restore of dirty served mocks: the next test MUST serve identical results to
// the unlimited retain path in both KEPLOY_PROVEN modes.
func TestPass2Window_StuckInFlightBoundarySameResults(t *testing.T) {
	for _, mode := range []string{"", "1"} {
		t.Run("PROVEN="+mode, func(t *testing.T) {
			t.Setenv(provenswitch.Env, mode)
			for _, twinAt := range []time.Duration{10 * time.Second, 30 * time.Second, 200 * time.Second} {
				for _, stuck := range []bool{false, true} {
					u := runStuckInFlightBoundaryScenario(t, false, stuck, twinAt)
					w := runStuckInFlightBoundaryScenario(t, true, stuck, twinAt)
					if fmt.Sprint(u) != fmt.Sprint(w) {
						t.Errorf("PROVEN=%s twinAt=%v stuck=%v: windowed served differently from unlimited:\n unlimited=%v\n windowed =%v", mode, twinAt, stuck, u, w)
					}
				}
			}
		})
	}
}

// TestPass2Window_UnreadableSpillFailsClosed verifies that an unreadable
// spilled mock store surfaces a real error fail-closed on BOTH MySQL and DNS
// (GetStatelessMocksWithErr), never silently returning an empty DNS answer.
func TestPass2Window_UnreadableSpillFailsClosed(t *testing.T) {
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	var mocks []*models.Mock
	mocks = append(mocks, makeScaleDNSMock("far-dns", "far.rv.local.", base.Add(time.Second)))
	mocks = append(mocks, makeScaleMySQLMock("far-my", "SELECT far FROM rvfar", base.Add(2*time.Second)))
	for j := 0; j < 3000; j++ {
		mocks = append(mocks, makeScaleMySQLMock(fmt.Sprintf("fill-%04d", j), fmt.Sprintf("SELECT f FROM rvfill WHERE id = %d", j), base.Add(time.Hour+time.Duration(j)*100*time.Millisecond)))
	}
	run := func(windowed, breakStore bool) (dnsNames []string, dnsErr error, myOK bool, myName string, myErr error) {
		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		var disk *proxyPkg.DiskMocks
		if windowed {
			var err error
			disk, err = proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 256<<10)
			if err != nil {
				t.Fatal(err)
			}
			disk.SetIndexBudget(8 << 20)
			disk.SetSortByReqTime()
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			for _, m := range mocks {
				if err := disk.Add(m); err != nil {
					t.Fatal(err)
				}
			}
			disk.Finalize()
			win, err := proxyPkg.NewUnfilteredWindow(disk, 1<<20, nil, zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			mm.SetUnfilteredWindow(win)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(3*time.Hour))
		} else {
			mm.SetMocksWithWindow(nil, mocks, models.BaseTime, base.Add(3*time.Hour))
		}
		s := base.Add(time.Hour + 200*time.Second)
		e := s.Add(time.Second)
		if !mm.SetFilteredMocksWithMappingWindow(nil, []string{"fill-2000"}, s, e) {
			mm.SetMocksWithWindow(nil, mocks, s, e)
		}
		mm.SetCurrentTestWindow(s, e)
		if breakStore && disk != nil {
			_ = disk.Close()
		}
		f, u, dErr := mm.GetStatelessMocksWithErr(models.DNS, "far.rv.local.")
		dnsErr = dErr
		for _, m := range append(f, u...) {
			dnsNames = append(dnsNames, m.Name)
		}
		ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
		sql := "SELECT far FROM rvfar"
		q := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sql) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Query: sql},
		}}
		resp, ok, _, err := mysqlreplayer.MatchCommandForTest(ctx, zap.NewNop(), q, mm, &wire.DecodeContext{}, nil, false)
		if resp != nil {
			myName = resp.Payload
		}
		if disk != nil && !breakStore {
			_ = disk.Close()
		}
		return dnsNames, dnsErr, ok, myName, err
	}

	uD, uDE, _, uN, uE := run(false, false)
	wD, wDE, _, wN, wE := run(true, false)
	bD, bDE, bOK, bN, bE := run(true, true)
	if uDE != nil || wDE != nil || uE != nil || wE != nil {
		t.Fatalf("unexpected error on readable store: uDE=%v wDE=%v uE=%v wE=%v", uDE, wDE, uE, wE)
	}
	if fmt.Sprint(uD) != fmt.Sprint(wD) || uN != wN {
		t.Fatalf("windowed differs from unlimited: dns=(%v vs %v) mysql=(%q vs %q)", uD, wD, uN, wN)
	}
	if bE == nil || bOK {
		t.Fatalf("MySQL failed open on unreadable store: ok=%v name=%q err=%v", bOK, bN, bE)
	}
	if bDE == nil || len(bD) != 0 {
		t.Fatalf("DNS failed open on unreadable store: names=%v err=%v (want non-nil error and empty slice)", bD, bDE)
	}
}

type coarseGuardSpyMockDb struct {
	*proxyPkg.MockManager
	win                *proxyPkg.UnfilteredWindow
	coarseCalls        atomic.Int64
	unguardedCoarse    atomic.Int64
	evictedMidCoarse   atomic.Int64
	evictTestCounter   atomic.Int64
	triggerMidEviction bool
}

func (s *coarseGuardSpyMockDb) EnsureWindowCohort(kind models.Kind, keys ...string) error {
	isCoarse := false
	for _, k := range keys {
		if strings.HasPrefix(k, "QC\x00") || strings.HasPrefix(k, "EC\x00") {
			isCoarse = true
			break
		}
	}
	if isCoarse {
		s.coarseCalls.Add(1)
		if s.win.Stats().InFlightCalls <= 0 {
			s.unguardedCoarse.Add(1)
		}
		if s.triggerMidEviction {
			before := s.win.Stats().EvictCount
			n := s.evictTestCounter.Add(1)
			s.MockManager.ServeExactTest(fmt.Sprintf("mid-coarse-evict-%d", n), nil)
			if s.win.Stats().EvictCount > before {
				s.evictedMidCoarse.Add(1)
			}
		}
	}
	return s.MockManager.EnsureWindowCohort(kind, keys...)
}

// TestMySQLCoarseFallbackHoldsWindowGuardAndRaceSafe verifies that MySQL's
// coarse fallback cohort load in matchCommandWith holds BeginWindowCall across
// EnsureWindowCohort and retry so exact-view boundary eviction defers rather
// than evicting mid-load, and passes cleanly under -race.
func TestMySQLCoarseFallbackHoldsWindowGuardAndRaceSafe(t *testing.T) {
	base := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)

	var mocks []*models.Mock
	// Populate enough session MySQL mocks across distinct tables so admitting
	// several cohorts pushes ResidentBytes well above the 256 KiB budget.
	for tbl := 0; tbl < 12; tbl++ {
		for j := 0; j < 200; j++ {
			sql := fmt.Sprintf("SELECT v FROM rvfill_%02d WHERE id = %d", tbl, j)
			mk := makeScaleMySQLMock(fmt.Sprintf("fill-%02d-%04d", tbl, j), sql, base.Add(time.Duration(tbl*200+j)*time.Millisecond))
			mk.TestModeInfo.Lifetime = models.LifetimeSession
			mocks = append(mocks, mk)
		}
	}
	// Coarse-only fallback target on table rvcoarse: recorded with two WHERE
	// predicates; live query uses a different predicate shape on the same table
	// so primary exact/masked keys miss and matchCommandWith triggers QC\x00.
	coarseRec := makeScaleMySQLMock("coarse-target-0", "SELECT v FROM rvcoarse WHERE a = 1 AND b = 2", base.Add(time.Hour))
	coarseRec.TestModeInfo.Lifetime = models.LifetimeSession
	mocks = append(mocks, coarseRec)

	disk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 256<<10)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)
	disk.SetSortByReqTime()
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, mk := range mocks {
		if err := disk.Add(mk); err != nil {
			t.Fatalf("disk.Add: %v", err)
		}
	}
	disk.Finalize()

	win, err := proxyPkg.NewUnfilteredWindow(disk, 256<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetUnfilteredWindow(win)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.ServeExactTest("t-init", nil)

	// Push ResidentBytes > 256 KiB by querying several filler tables first.
	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c-coarse")
	for tbl := 1; tbl <= 5; tbl++ {
		sql := fmt.Sprintf("SELECT v FROM rvfill_%02d WHERE id = 0", tbl)
		q := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sql) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Query: sql},
		}}
		_, _, _, _ = mysqlreplayer.MatchCommandForTest(ctx, zap.NewNop(), q, mm, &wire.DecodeContext{}, nil, false)
	}
	if win.Stats().ResidentBytes <= 256<<10 {
		t.Fatalf("expected ResidentBytes > 256 KiB before coarse fallback, got %d", win.Stats().ResidentBytes)
	}

	spy := &coarseGuardSpyMockDb{
		MockManager:        mm,
		win:                win,
		triggerMidEviction: true,
	}
	liveCoarseSQL := "SELECT v FROM rvcoarse WHERE c = 999"
	qCoarse := mysql.Request{PacketBundle: mysql.PacketBundle{
		Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(liveCoarseSQL) + 1)}, Type: "COM_QUERY"},
		Message: &mysql.QueryPacket{Query: liveCoarseSQL},
	}}
	_, _, _, _ = mysqlreplayer.MatchCommandForTest(ctx, zap.NewNop(), qCoarse, spy, &wire.DecodeContext{}, nil, false)

	if spy.coarseCalls.Load() == 0 {
		t.Fatalf("expected coarse fallback EnsureWindowCohort (QC\\x00) to be invoked")
	}
	if spy.unguardedCoarse.Load() > 0 {
		t.Fatalf("coarse fallback EnsureWindowCohort ran with InFlightCalls == 0 (%d times)", spy.unguardedCoarse.Load())
	}
	if spy.evictedMidCoarse.Load() > 0 {
		t.Fatalf("EvictOverBudget evicted while MySQL coarse fallback load was in progress (%d times)", spy.evictedMidCoarse.Load())
	}
	if win.Stats().InFlightCalls != 0 {
		t.Fatalf("InFlightCalls leaked after MatchCommandForTest: got %d, want 0", win.Stats().InFlightCalls)
	}

	// Concurrent -race stress: MySQL coarse fallback queries alongside ServeExactTest evictions.
	spy.triggerMidEviction = false
	var wg sync.WaitGroup
	for g := 0; g < 3; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			cctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, fmt.Sprintf("c-race-%d", id))
			for i := 0; i < 8; i++ {
				sql := fmt.Sprintf("SELECT v FROM rvcoarse WHERE c = %d", id*100+i)
				q := mysql.Request{PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sql) + 1)}, Type: "COM_QUERY"},
					Message: &mysql.QueryPacket{Query: sql},
				}}
				_, _, _, _ = mysqlreplayer.MatchCommandForTest(cctx, zap.NewNop(), q, spy, &wire.DecodeContext{}, nil, false)
			}
		}(g)
	}
	for i := 0; i < 12; i++ {
		mm.ServeExactTest(fmt.Sprintf("t-race-coarse-%d", i), nil)
	}
	wg.Wait()
	mm.ServeExactTest("t-race-coarse-done", nil)
	if spy.unguardedCoarse.Load() > 0 {
		t.Fatalf("concurrent coarse fallback observed InFlightCalls == 0 (%d times)", spy.unguardedCoarse.Load())
	}
	if win.Stats().InFlightCalls != 0 {
		t.Fatalf("InFlightCalls leaked after concurrent stress: got %d, want 0", win.Stats().InFlightCalls)
	}
}
