package replayer_test

import (
	"context"
	"fmt"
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

// TestPass2Window_B3_StuckInFlightBoundarySameResults verifies that deferring
// boundary eviction while a matcher call is in flight NEVER defers boundary
// restore of dirty served mocks: the next test MUST serve identical results to
// the unlimited retain path in both KEPLOY_PROVEN modes (B3).
func TestPass2Window_B3_StuckInFlightBoundarySameResults(t *testing.T) {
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

// TestPass2Window_B2_UnreadableSpillFailsClosed verifies that an unreadable
// spilled mock store surfaces a real error fail-closed on BOTH MySQL and DNS
// (GetStatelessMocksWithErr), never silently returning an empty DNS answer (B2).
func TestPass2Window_B2_UnreadableSpillFailsClosed(t *testing.T) {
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
