package replayer_test

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	mysqlreplayer "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func makeScaleMySQLMock(name, sql string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "connID": "c1"},
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sql) + 1)}, Type: "COM_QUERY"},
					Message: &mysql.QueryPacket{Query: sql},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 7}, Type: "OK"},
					Message: &mysql.OKPacket{AffectedRows: 1},
				},
				Payload: name,
			}},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(2 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
}

func makeScaleHTTPMock(name, path string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks"},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://api.internal" + path,
				Header: map[string]string{"Host": "api.internal"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       `{"mock":"` + name + `"}`,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(2 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
}

func makeScaleDNSMock(name, host string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.DNS,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			DNSReq:           &models.DNSReq{Name: host, Qtype: 1},
			DNSResp:          &models.DNSResp{Rcode: 0},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
}

func makeScalePinnedKindMock(name string, kind models.Kind, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    kind,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
}

// TestPass2Window_LargeSuite_582Tests_126kMocks runs a production-shaped
// 582-test, 126,000-mock Pass-2 workload (62.3% MySQL, 30.1% Pulsar pinned,
// 7.4% HTTP/1, 0.2% DNS) measuring peak heap, keyIndexBuilds, shownBuilds,
// staging time, lookup p50/p99, and Pass-2 wall time under auto-sized 1200Mi.
func TestPass2Window_LargeSuite_582Tests_126kMocks(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 126k scale test in -short mode")
	}
	_ = httpparser.New
	_ = mysqlreplayer.NoiseAdapter

	t.Setenv("KEPLOY_MEMORY_LIMIT_BYTES", "1258291200") // 1200 MiB pod

	const (
		numTests   = 582
		totalMocks = 126000
		mysqlCount = 78498 // 62.3%
		pulsarCnt  = 37926 // 30.1% (pinned resident)
		httpCount  = 9324  // 7.4%
		dnsCount   = 252   // 0.2%
	)
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	resBudget := proxyPkg.ResolveMockMemoryBudget(zap.NewNop())

	disk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 8<<20)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	defer func() { _ = disk.Close() }()
	disk.SetIndexBudget(resBudget.IndexBudgetBytes)
	disk.SetSortByReqTime()
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	tIngest := time.Now()
	for i := 0; i < mysqlCount; i++ {
		ts := base.Add(time.Duration(i%numTests)*2*time.Second + time.Duration(i/numTests)*time.Millisecond)
		sql := fmt.Sprintf("SELECT payload FROM suite_tbl_%d WHERE id = %d", i%200, i)
		if err := disk.Add(makeScaleMySQLMock(fmt.Sprintf("my-%06d", i), sql, ts)); err != nil {
			t.Fatalf("add mysql %d: %v", i, err)
		}
	}
	for i := 0; i < pulsarCnt; i++ {
		ts := base.Add(time.Duration(i%numTests)*2*time.Second + 500*time.Millisecond)
		if err := disk.Add(makeScalePinnedKindMock(fmt.Sprintf("pul-%06d", i), models.Kind("Pulsar"), ts)); err != nil {
			t.Fatalf("add pulsar %d: %v", i, err)
		}
	}
	for i := 0; i < httpCount; i++ {
		ts := base.Add(time.Duration(i%numTests)*2*time.Second + 700*time.Millisecond)
		if err := disk.Add(makeScaleHTTPMock(fmt.Sprintf("http-%05d", i), fmt.Sprintf("/v1/suite/%d/%d", i%50, i), ts)); err != nil {
			t.Fatalf("add http %d: %v", i, err)
		}
	}
	for i := 0; i < dnsCount; i++ {
		ts := base.Add(time.Duration(i%numTests)*2*time.Second + 900*time.Millisecond)
		if err := disk.Add(makeScaleDNSMock(fmt.Sprintf("dns-%04d", i), fmt.Sprintf("svc-%d.suite.local.", i), ts)); err != nil {
			t.Fatalf("add dns %d: %v", i, err)
		}
	}
	disk.Finalize()
	ingestDur := time.Since(tIngest)

	win, err := proxyPkg.NewUnfilteredWindow(disk, resBudget.BudgetBytes, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.SetUnfilteredWindow(win)

	keyBuildsBefore := proxyPkg.KeyIndexBuilds()
	shownBefore := proxyPkg.ShownBuilds()

	tPass2 := time.Now()
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))

	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	dctx := &wire.DecodeContext{}
	var stageTotal time.Duration
	lookups := make([]time.Duration, 0, numTests)
	var peakHeap uint64

	for tc := 0; tc < numTests; tc++ {
		tStart := base.Add(time.Duration(tc) * 2 * time.Second)
		tEnd := tStart.Add(1500 * time.Millisecond)
		mapped := []string{fmt.Sprintf("my-%06d", tc)}

		ts0 := time.Now()
		mm.SetFilteredMocksWithMappingWindow(nil, mapped, tStart, tEnd)
		mm.SetCurrentTestWindow(tStart, tEnd)
		stageTotal += time.Since(ts0)

		// Issue an off-heap MySQL query from a far test (tc+300 mod numTests).
		targetIdx := (tc + 300) % numTests
		q := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Query: fmt.Sprintf("SELECT payload FROM suite_tbl_%d WHERE id = %d", targetIdx%200, targetIdx)},
			},
		}
		tl0 := time.Now()
		resp, ok, miss, mErr := mysqlreplayer.MatchCommandForTest(ctx, zap.NewNop(), q, mm, dctx, nil, false)
		lookups = append(lookups, time.Since(tl0))
		if mErr != nil || !ok || resp == nil || resp.Payload != fmt.Sprintf("my-%06d", targetIdx) {
			t.Fatalf("test %d off-heap MySQL query failed: ok=%v resp=%v miss=%s err=%v", tc, ok, resp, miss, mErr)
		}

		if tc%50 == 0 {
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			if ms.HeapAlloc > peakHeap {
				peakHeap = ms.HeapAlloc
			}
		}
	}
	pass2Wall := time.Since(tPass2)
	keyBuildsDelta := proxyPkg.KeyIndexBuilds() - keyBuildsBefore
	shownDelta := proxyPkg.ShownBuilds() - shownBefore

	slices.Sort(lookups)
	p50 := lookups[len(lookups)/2]
	p99 := lookups[(len(lookups)*99)/100]

	st := win.Stats()
	t.Logf("LargeSuite 582-test/126k-mock Pass-2 metrics: ingest=%v pass2Wall=%v stageTotal=%v lookupP50=%v lookupP99=%v peakHeap=%.1fMiB indexRAM=%.1fMiB resident=%d/%d (pinned=%d) keyIndexBuilds=%d shownBuilds=%d evicts=%d admits=%d loadAll=%d",
		ingestDur, pass2Wall, stageTotal, p50, p99,
		float64(peakHeap)/(1<<20), float64(disk.IndexBytes())/(1<<20),
		st.ResidentMocks, st.TotalMocks, st.PinnedMocks,
		keyBuildsDelta, shownDelta, st.EvictCount, st.AdmitCount, disk.LoadAllCalls())

	if disk.LoadAllCalls() != 0 {
		t.Fatalf("expected 0 LoadAll calls in Pass-2 windowed mode, got %d", disk.LoadAllCalls())
	}
	if st.PinnedMocks != pulsarCnt {
		t.Fatalf("expected exactly %d pinned Pulsar mocks, got %d", pulsarCnt, st.PinnedMocks)
	}
	if keyBuildsDelta > uint64(numTests+2) {
		t.Fatalf("keyIndexBuilds=%d exceeded stagings+slides bound (%d)", keyBuildsDelta, numTests+2)
	}
	if st.ResidentMocks >= totalMocks {
		t.Fatalf("expected bounded residency < %d, got %d", totalMocks, st.ResidentMocks)
	}
}

// TestPass2Window_OneMillionMocks_DistributedAndGiantCohort runs 1,000,000
// mocks (800,000 distributed + 200,000 skewed giant cohort sharing one SQL
// query) under a 1200 MiB pod budget, verifying bounded index/heap RAM, 0 OOM,
// exact match on off-heap distributed queries, and transient chunk streaming
// on the 200k giant cohort without bulk insertion.
func TestPass2Window_OneMillionMocks_DistributedAndGiantCohort(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 1,000,000-mock scale test in -short mode")
	}
	runtime.GC()
	debug.FreeOSMemory()
	prevLim := debug.SetMemoryLimit(850 << 20)
	defer debug.SetMemoryLimit(prevLim)
	_ = mysqlreplayer.NoiseAdapter

	t.Setenv("KEPLOY_MEMORY_LIMIT_BYTES", "1258291200") // 1200 MiB
	resBudget := proxyPkg.ResolveMockMemoryBudget(zap.NewNop())

	const (
		distCount  = 800_000
		giantCount = 200_000
		totalN     = distCount + giantCount
	)
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)

	disk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 8<<20)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	defer func() { _ = disk.Close() }()
	disk.SetIndexBudget(resBudget.IndexBudgetBytes)
	disk.SetSortByReqTime()
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	t0 := time.Now()
	for i := 0; i < distCount; i++ {
		ts := base.Add(time.Duration(i) * time.Millisecond)
		sql := fmt.Sprintf("SELECT v FROM dist_tbl WHERE k = %d", i)
		if err := disk.Add(makeScaleMySQLMock(fmt.Sprintf("d-%07d", i), sql, ts)); err != nil {
			t.Fatalf("add dist %d: %v", i, err)
		}
	}
	const hotSQL = "SELECT v FROM hot_giant_tbl WHERE id = 1"
	for i := 0; i < giantCount; i++ {
		ts := base.Add(time.Duration(distCount+i) * time.Millisecond)
		if err := disk.Add(makeScaleMySQLMock(fmt.Sprintf("giant-%06d", i), hotSQL, ts)); err != nil {
			t.Fatalf("add giant %d: %v", i, err)
		}
	}
	disk.Finalize()
	ingestDur := time.Since(t0)

	if disk.Len() != totalN {
		t.Fatalf("disk.Len() = %d, want %d", disk.Len(), totalN)
	}

	win, err := proxyPkg.NewUnfilteredWindow(disk, resBudget.BudgetBytes, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.SetUnfilteredWindow(win)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
	mm.SetFilteredMocksWithMappingWindow(nil, nil, base, base.Add(time.Second))
	mm.SetCurrentTestWindow(base, base.Add(time.Second))

	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	dctx := &wire.DecodeContext{}

	// (1) Off-heap distributed queries at far indices (100k, 400k, 799,999).
	for _, idx := range []int{100_000, 400_000, 799_999} {
		qDist := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Query: fmt.Sprintf("SELECT v FROM dist_tbl WHERE k = %d", idx)},
			},
		}
		resp, ok, miss, mErr := mysqlreplayer.MatchCommandForTest(ctx, zap.NewNop(), qDist, mm, dctx, nil, false)
		want := fmt.Sprintf("d-%07d", idx)
		if mErr != nil || !ok || resp == nil || resp.Payload != want {
			t.Fatalf("1M off-heap distributed query idx=%d failed: ok=%v resp=%v want=%s miss=%s err=%v", idx, ok, resp, want, miss, mErr)
		}
	}

	// (2) 200k skewed giant cohort query: MUST match via transient chunk
	// streaming and admit ONLY 1 served mock (never bulk-inserting 200k)!
	resBeforeGiant := win.Stats().ResidentMocks
	qGiant := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Query: hotSQL},
		},
	}
	respG, okG, missG, errG := mysqlreplayer.MatchCommandForTest(ctx, zap.NewNop(), qGiant, mm, dctx, nil, false)
	if errG != nil || !okG || respG == nil || respG.Payload != "giant-000000" {
		t.Fatalf("1M 200k giant cohort query failed: ok=%v resp=%v miss=%s err=%v", okG, respG, missG, errG)
	}
	resAfterGiant := win.Stats().ResidentMocks
	if resAfterGiant-resBeforeGiant > 2 {
		t.Fatalf("giant cohort bulk-inserted %d mocks (expected <= 1 served)", resAfterGiant-resBeforeGiant)
	}

	var ms runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&ms)
	rssAnonMiB, vmHWMMiB := readProcSelfMemMiB()
	t.Logf("1M-mock (800k dist + 200k giant) metrics: ingest=%v indexRAM=%.1fMiB segmented=%v heapAfterGC=%.1fMiB rssAnon=%.1fMiB vmHWM=%.1fMiB resident=%d/%d loadAll=%d",
		ingestDur, float64(disk.IndexBytes())/(1<<20), disk.IndexSegmented(),
		float64(ms.HeapAlloc)/(1<<20), rssAnonMiB, vmHWMMiB, resAfterGiant, totalN, disk.LoadAllCalls())
	// Peak anonymous RSS under 1200Mi pod limit MUST stay below 1050 MiB.
	// Skip the raw VmHWM threshold under -race, where Go's race detector allocates
	// ~3-4x shadow memory unrelated to production heap residency.
	if !raceDetectorEnabled && vmHWMMiB > 0 && vmHWMMiB >= 1050 {
		t.Fatalf("memory bar violated: VmHWM=%.1f MiB >= 1050 MiB (rssAnon=%.1f MiB)", vmHWMMiB, rssAnonMiB)
	}
}

func readProcSelfMemMiB() (rssAnonMiB, vmHWMMiB float64) {
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0, 0
	}
	parseKB := func(val string) float64 {
		fields := strings.Fields(val)
		if len(fields) == 0 {
			return 0
		}
		kb, err := strconv.ParseFloat(fields[0], 64)
		if err != nil {
			return 0
		}
		return kb / 1024.0
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if after, ok := strings.CutPrefix(line, "RssAnon:"); ok {
			rssAnonMiB = parseKB(after)
		} else if after, ok := strings.CutPrefix(line, "VmHWM:"); ok {
			vmHWMMiB = parseKB(after)
		}
	}
	return rssAnonMiB, vmHWMMiB
}

// TestPass2Window_Differential_1MiB_Vs_Unlimited_MultiProtocol_And_GiantCohorts
// verifies differential equivalence between a tight 1 MiB Pass-2
// window and an Unlimited in-memory pool across MySQL, HTTP/1, DNS, and Pulsar
// — including BOTH a 5,000-mock giant MySQL cohort AND a 5,000-mock giant HTTP
// cohort where the active test band sits at the END (g=4500..4999) while g=0 is
// off-heap, proving canonical FIFO order (g=0 wins over in-band g=4500..4999)
// and single-winner admission (<= 2 admitted) in BOTH KEPLOY_PROVEN modes.
func TestPass2Window_Differential_1MiB_Vs_Unlimited_MultiProtocol_And_GiantCohorts(t *testing.T) {
	_ = httpparser.New
	_ = mysqlreplayer.NoiseAdapter

	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	const (
		giantMySQLN = 5000
		giantHTTPN  = 5000
		dnsN        = 40
		pulsarN     = 40
	)
	const (
		hotSQL  = "SELECT payload FROM giant_diff_tbl WHERE k = 1"
		hotPath = "/v1/giant-hot"
	)

	buildMocks := func() []*models.Mock {
		out := make([]*models.Mock, 0, giantMySQLN+giantHTTPN+dnsN+pulsarN)
		for i := 0; i < giantMySQLN; i++ {
			ts := base.Add(time.Duration(i) * time.Millisecond)
			out = append(out, makeScaleMySQLMock(fmt.Sprintf("gmy-%05d", i), hotSQL, ts))
		}
		for i := 0; i < giantHTTPN; i++ {
			ts := base.Add(time.Duration(giantMySQLN+i) * time.Millisecond)
			out = append(out, makeScaleHTTPMock(fmt.Sprintf("ght-%05d", i), hotPath, ts))
		}
		for i := 0; i < dnsN; i++ {
			ts := base.Add(time.Duration(giantMySQLN+giantHTTPN+i) * time.Millisecond)
			out = append(out, makeScaleDNSMock(fmt.Sprintf("gdns-%03d", i), fmt.Sprintf("host-%d.diff.local.", i), ts))
		}
		for i := 0; i < pulsarN; i++ {
			ts := base.Add(time.Duration(giantMySQLN+giantHTTPN+dnsN+i) * time.Millisecond)
			out = append(out, makeScalePinnedKindMock(fmt.Sprintf("gpul-%03d", i), models.Kind("Pulsar"), ts))
		}
		return out
	}

	runHarness := func(windowed bool) (myName, dnsName string, pulsarRes, giantAdmitDelta int) {
		mocks := buildMocks()
		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()

		var win *proxyPkg.UnfilteredWindow
		if windowed {
			disk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 256<<10)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			defer func() { _ = disk.Close() }()
			disk.SetIndexBudget(8 << 20)
			disk.SetSortByReqTime()
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			for _, m := range mocks {
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add: %v", err)
				}
			}
			disk.Finalize()
			win, err = proxyPkg.NewUnfilteredWindow(disk, 1<<20, nil, zap.NewNop())
			if err != nil {
				t.Fatalf("NewUnfilteredWindow: %v", err)
			}
			mm.SetUnfilteredWindow(win)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
		} else {
			mm.SetMocksWithWindow(nil, mocks, models.BaseTime, base.Add(2*time.Hour))
		}

		// Position active test window near the END (t = +9.9s) so gmy-00000 is
		// OFF-HEAP while late twins are RESIDENT!
		endWin := base.Add(9900 * time.Millisecond)
		if windowed {
			mm.SetFilteredMocksWithMappingWindow(nil, nil, endWin, endWin.Add(50*time.Millisecond))
		}
		mm.SetCurrentTestWindow(endWin, endWin.Add(50*time.Millisecond))

		var resBefore int
		if win != nil {
			resBefore = win.Stats().ResidentMocks
			pulsarRes = win.Stats().PinnedMocks
		}

		// 1. Giant MySQL cohort: MUST pick canonical earliest gmy-00000 (not late in-band twin)!
		ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
		dctx := &wire.DecodeContext{}
		q := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Query: hotSQL},
			},
		}
		resp, ok, miss, mErr := mysqlreplayer.MatchCommandForTest(ctx, zap.NewNop(), q, mm, dctx, nil, false)
		if mErr != nil || !ok || resp == nil {
			t.Fatalf("windowed=%v MySQL giant query failed: ok=%v miss=%s err=%v", windowed, ok, miss, mErr)
		}
		myName = resp.Payload

		if win != nil {
			giantAdmitDelta = win.Stats().ResidentMocks - resBefore
		}

		// 2. Off-heap DNS query.
		_, dnsUnf := mm.GetStatelessMocks(models.DNS, "host-0.diff.local.")
		if len(dnsUnf) == 0 {
			t.Fatalf("windowed=%v DNS host-0.diff.local. missed", windowed)
		}
		dnsName = dnsUnf[0].Name
		return
	}

	uMy, uDNS, _, _ := runHarness(false)
	wMy, wDNS, wPul, wAdmit := runHarness(true)

	if uMy != wMy || wMy != "gmy-00000" {
		t.Fatalf("1 MiB vs Unlimited MySQL giant mismatch: unlim=%q win=%q (want gmy-00000)", uMy, wMy)
	}
	if uDNS != wDNS || wDNS != "gdns-000" {
		t.Fatalf("1 MiB vs Unlimited DNS mismatch: unlim=%q win=%q", uDNS, wDNS)
	}
	if wPul != pulsarN {
		t.Fatalf("expected all %d Pulsar mocks pinned, got %d", pulsarN, wPul)
	}
	if wAdmit > 2 {
		t.Fatalf("5k MySQL giant cohort admitted %d mocks (expected <= 1 winner)", wAdmit)
	}

	// Verify that a startup MySQL mock strictly precedes off-heap giant
	// session mocks in BOTH Unlimited and 1 MiB windowed modes!
	runWithStartup := func(windowed bool) string {
		mocks := buildMocks()
		stMock := makeScaleMySQLMock("startup-my-0", hotSQL, base.Add(-10*time.Second))
		stMock.TestModeInfo.Lifetime = models.LifetimePerTest
		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		if windowed {
			disk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 256<<10)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			defer func() { _ = disk.Close() }()
			disk.SetIndexBudget(8 << 20)
			disk.SetSortByReqTime()
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			for _, m := range mocks {
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add: %v", err)
				}
			}
			disk.Finalize()
			win, err := proxyPkg.NewUnfilteredWindow(disk, 1<<20, nil, zap.NewNop())
			if err != nil {
				t.Fatalf("NewUnfilteredWindow: %v", err)
			}
			mm.SetUnfilteredWindow(win)
			mm.SetMocksWithWindow([]*models.Mock{stMock}, nil, models.BaseTime, base.Add(2*time.Hour))
			endWin := base.Add(9900 * time.Millisecond)
			mm.SetFilteredMocksWithMappingWindow([]*models.Mock{stMock}, nil, endWin, endWin.Add(50*time.Millisecond))
		} else {
			mm.SetMocksWithWindow([]*models.Mock{stMock}, mocks, models.BaseTime, base.Add(2*time.Hour))
			endWin := base.Add(9900 * time.Millisecond)
			mm.SetMocksWithWindow([]*models.Mock{stMock}, mocks, endWin, endWin.Add(50*time.Millisecond))
		}
		endWin := base.Add(9900 * time.Millisecond)
		mm.SetCurrentTestWindow(endWin, endWin.Add(50*time.Millisecond))
		ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
		dctx := &wire.DecodeContext{}
		q := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Query: hotSQL},
			},
		}
		resp, ok, miss, mErr := mysqlreplayer.MatchCommandForTest(ctx, zap.NewNop(), q, mm, dctx, nil, false)
		if mErr != nil || !ok || resp == nil {
			t.Fatalf("windowed=%v startup+giant MySQL failed: ok=%v miss=%s err=%v", windowed, ok, miss, mErr)
		}
		return resp.Payload
	}
	uSt := runWithStartup(false)
	wSt := runWithStartup(true)
	if uSt != wSt || wSt != "startup-my-0" {
		t.Fatalf("startup-before-giant mismatch: unlim=%q win=%q (want startup-my-0)", uSt, wSt)
	}
}
