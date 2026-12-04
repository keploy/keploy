package agent

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// Compile-time guarantee that *proxyPkg.Proxy implements unfilteredWindowInstaller.
var _ unfilteredWindowInstaller = (*proxyPkg.Proxy)(nil)

// windowReplayProxy extends legacyReplayProxy with InstallUnfilteredWindow so
// Agent -> StoreMocksStream -> UpdateMockParams -> MockManager -> UnfilteredWindow
// is exercised end-to-end with a real MockManager.
type windowReplayProxy struct {
	*legacyReplayProxy
	installedWindow *proxyPkg.UnfilteredWindow
	installCalls    int
}

func newWindowReplayProxy() *windowReplayProxy {
	return &windowReplayProxy{
		legacyReplayProxy: &legacyReplayProxy{
			retainingMgrProxy: newRetainingMgrProxy(),
		},
	}
}

func (p *windowReplayProxy) InstallUnfilteredWindow(w *proxyPkg.UnfilteredWindow) {
	p.installCalls++
	p.installedWindow = w
	if w == nil {
		p.mm.SetUnfilteredWindowBacking(nil)
		return
	}
	w.SetSink(p.mm)
	w.SetIsFilteredFunc(p.mm.IsFilteredForWindowAdmit)
	p.mm.SetUnfilteredWindowBacking(w)
}

func (p *windowReplayProxy) ApplyUnfilteredMappingDelta(applyMapping bool, mockMapping []string) {
	p.mm.ApplyUnfilteredMappingDelta(applyMapping, mockMapping)
}

func makeWindowIntHTTPMock(name, path string, bodyLen int, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.V1Beta1,
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "config",
				models.MetadataLifetimeKey: models.MetadataLifetimeSession,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://svc.internal" + path,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       strings.Repeat("h", bodyLen),
			},
		},
	}
}

func makeWindowIntDNSMock(name, fqdn string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.V1Beta1,
		Name:    name,
		Kind:    models.DNS,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "config",
				models.MetadataLifetimeKey: models.MetadataLifetimeSession,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			DNSReq:           &models.DNSReq{Name: fqdn, Qtype: 1},
			DNSResp:          &models.DNSResp{Answers: []string{"10.0.0.1"}},
		},
	}
}

func makeWindowIntMySQLQueryMock(name, query string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.V1Beta1,
		Name:    name,
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "mocks",
				models.MetadataLifetimeKey: models.MetadataLifetimeSession,
				"connID":                   "c1",
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			MySQLRequests: []mysql.Request{
				{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 10, SequenceID: 0}, Type: mysql.CommandStatusToString(mysql.COM_QUERY)},
						Message: &mysql.QueryPacket{Command: byte(mysql.COM_QUERY), Query: query},
					},
				},
			},
		},
	}
}

func makeWindowIntMySQLPrepareMock(name, query string, stmtID uint32, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.V1Beta1,
		Name:    name,
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "mocks",
				models.MetadataLifetimeKey: models.MetadataLifetimeSession,
				"connID":                   "c1",
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			MySQLRequests: []mysql.Request{
				{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 10, SequenceID: 0}, Type: mysql.CommandStatusToString(mysql.COM_STMT_PREPARE)},
						Message: &mysql.StmtPreparePacket{Command: byte(mysql.COM_STMT_PREPARE), Query: query},
					},
				},
			},
			MySQLResponses: []mysql.Response{
				{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 12, SequenceID: 1}, Type: mysql.COM_STMT_PREPARE_OK},
						Message: &mysql.StmtPrepareOkPacket{StatementID: stmtID},
					},
				},
			},
		},
	}
}

func makeWindowIntGenericMock(name string, bodyLen int, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.V1Beta1,
		Name:    name,
		Kind:    models.GENERIC,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "config",
				models.MetadataLifetimeKey: models.MetadataLifetimeSession,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			GenericRequests: []models.Payload{
				{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "utf-8", Data: "req-" + name}}},
			},
			GenericResponses: []models.Payload{
				{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "utf-8", Data: strings.Repeat("g", bodyLen)}}},
			},
		},
	}
}

// TestUnfilteredWindowIntegration_BelowBudgetDoesNotActivate proves that when
// the unfiltered decoded pool fits within B - indexBytes, Step 4 does NOT
// activate and Stage 1's full-pool retain path runs identically.
func TestUnfilteredWindowIntegration_BelowBudgetDoesNotActivate(t *testing.T) {
	t.Setenv(proxyPkg.EnvMockResidentBudget, "256MiB")
	t.Setenv(proxyPkg.EnvMockWindow, "")

	ctx := context.Background()
	prevHooks := ActiveHooks
	ActiveHooks = &captureHook{}
	t.Cleanup(func() { ActiveHooks = prevHooks })

	core, logs := observer.New(zap.InfoLevel)
	p := newWindowReplayProxy()
	t.Cleanup(p.mm.Close)
	a := &Agent{
		logger: zap.New(core),
		Proxy:  p,
		config: &config.Config{
			Agent: config.Agent{Mode: models.MODE_TEST},
			Test:  config.Test{StrictMockWindow: true},
		},
	}
	t.Cleanup(func() { a.finalizeClientMocks(ctx, &ClientMockStorage{}) })

	base := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	const totalFiltered = 40
	const totalUnfiltered = 1200

	streamMocksViaPipe(t, a, totalFiltered, totalUnfiltered,
		func(i int) *models.Mock {
			return makeLegacyMongoDataMock(fmt.Sprintf("pt-%03d", i), i, 256, base.Add(time.Duration(i)*time.Second))
		},
		func(i int) *models.Mock {
			ts := base.Add(-10*time.Minute + time.Duration(i)*100*time.Millisecond)
			if i%4 == 0 {
				return makeWindowIntDNSMock(fmt.Sprintf("dns-%04d", i), fmt.Sprintf("svc-%03d.internal.", i/4), ts)
			}
			return makeWindowIntHTTPMock(fmt.Sprintf("http-%04d", i), fmt.Sprintf("/api/v1/item/%d", i), 256, ts)
		},
	)

	st := loadStorage(t, a)
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:              models.BaseTime,
		BeforeTime:             base.Add(time.Hour),
		FirstRecordedTestStart: base,
		UseMappingBased:        true,
		StrictMockWindow:       true,
		AgentOwnsConsumed:      true,
	}); err != nil {
		t.Fatalf("BaseTime UpdateMockParams: %v", err)
	}
	if st.getUnfilteredWindow() != nil || p.installedWindow != nil {
		t.Fatalf("expected Step-4 window NOT to activate below budget")
	}
	if st.unfilteredDisk.LoadAllCalls() != 1 {
		t.Fatalf("below-budget LoadAllCalls = %d, want 1", st.unfilteredDisk.LoadAllCalls())
	}

	for tc := 0; tc < 5; tc++ {
		start := base.Add(time.Duration(tc) * 2 * time.Second)
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:         start,
			BeforeTime:        start.Add(time.Second),
			MockMapping:       []string{fmt.Sprintf("pt-%03d", tc), fmt.Sprintf("http-%04d", tc*4+1)},
			UseMappingBased:   true,
			StrictMockWindow:  true,
			AgentOwnsConsumed: true,
		}); err != nil {
			t.Fatalf("test %d UpdateMockParams: %v", tc, err)
		}
	}
	if st.unfilteredDisk.LoadAllCalls() != 1 {
		t.Fatalf("below-budget retained LoadAllCalls = %d, want 1", st.unfilteredDisk.LoadAllCalls())
	}

	// Finalize to emit per-set summary and confirm windowActive=false.
	a.finalizeClientMocks(ctx, &ClientMockStorage{})
	foundSummary := false
	for _, entry := range logs.FilterMessage("mock residency set summary").All() {
		foundSummary = true
		ctxMap := entry.ContextMap()
		if active, _ := ctxMap["windowActive"].(bool); active {
			t.Fatalf("expected windowActive=false below budget, got true")
		}
	}
	if !foundSummary {
		t.Fatalf("expected 'mock residency set summary' log entry")
	}
}

// TestUnfilteredWindowIntegration_AboveBudgetKeyedOnlyWholeGroupSlideAndParity
// exercises the full Step-4 path end-to-end through Agent.StoreMocksStream +
// Agent.UpdateMockParams + MockManager + UnfilteredWindow in BOTH
// KEPLOY_PROVEN="" and KEPLOY_PROVEN=1:
//   - Zero LoadAll calls above budget
//   - Only DNS, HTTP/1, and MySQL keyed groups evict; HTTP/2, Generic, and
//     MySQL COM_STMT_PREPARE stay 100% pinned
//   - SlideWindow pins & admits current test's MockMapping mocks whole before
//     SetFilteredMocksWithMappingWindow so IsFiltered parity is exact
//   - On-miss DNS, HTTP/1, and MySQL queries admit the WHOLE key group with
//     DiskMocks.onLoad applied and chronological SortOrder preserved
//   - TouchServed promotes served groups in LRU
//   - KEPLOY_MOCK_WINDOW=off kill switch restores today's full pool cleanly
func TestUnfilteredWindowIntegration_AboveBudgetKeyedOnlyWholeGroupSlideAndParity(t *testing.T) {
	// Pool ~3,000 unfiltered mocks (~10+ MiB decoded) vs 4 MiB budget -> Step 4 activates!
	t.Setenv(proxyPkg.EnvMockResidentBudget, "4MiB")
	t.Setenv(proxyPkg.EnvMockWindow, "")

	ctx := context.Background()
	prevHooks := ActiveHooks
	ActiveHooks = &captureHook{}
	t.Cleanup(func() { ActiveHooks = prevHooks })

	core, logs := observer.New(zap.InfoLevel)
	p := newWindowReplayProxy()
	t.Cleanup(p.mm.Close)
	a := &Agent{
		logger: zap.New(core),
		Proxy:  p,
		config: &config.Config{
			Agent: config.Agent{Mode: models.MODE_TEST},
			Test:  config.Test{StrictMockWindow: true},
		},
	}
	t.Cleanup(func() { a.finalizeClientMocks(ctx, &ClientMockStorage{}) })

	base := time.Date(2026, 12, 5, 1, 0, 0, 0, time.UTC)
	const (
		dnsGroups   = 100 // 200 mocks (2 per fqdn)
		httpGroups  = 400 // 1,200 mocks (3 per path)
		mysqlGroups = 400 // 1,200 mocks (3 per query)
		pinnedHTTP2 = 100
		pinnedGen   = 100
		pinnedPrep  = 50
	)
	totalFiltered := 40
	totalUnfiltered := dnsGroups*2 + httpGroups*3 + mysqlGroups*3 + pinnedHTTP2 + pinnedGen + pinnedPrep // 2,850

	streamMocksViaPipe(t, a, totalFiltered, totalUnfiltered,
		func(i int) *models.Mock {
			return makeLegacyMongoDataMock(fmt.Sprintf("pt-%03d", i), i, 256, base.Add(time.Duration(i)*5*time.Second))
		},
		func(i int) *models.Mock {
			ts := base.Add(-20*time.Minute + time.Duration(i)*200*time.Millisecond)
			if i < dnsGroups*2 {
				g := i / 2
				r := i % 2
				return makeWindowIntDNSMock(fmt.Sprintf("dns-g%03d-r%d", g, r), fmt.Sprintf("svc-%03d.internal.", g), ts)
			}
			i -= dnsGroups * 2
			if i < httpGroups*3 {
				g := i / 3
				r := i % 3
				return makeWindowIntHTTPMock(fmt.Sprintf("http-g%03d-r%d", g, r), fmt.Sprintf("/api/orders/group%03d", g), 400, ts)
			}
			i -= httpGroups * 3
			if i < mysqlGroups*3 {
				g := i / 3
				r := i % 3
				return makeWindowIntMySQLQueryMock(fmt.Sprintf("mysql-g%03d-r%d", g, r), fmt.Sprintf("SELECT id FROM orders_%03d WHERE status = 1", g), ts)
			}
			i -= mysqlGroups * 3
			if i < pinnedHTTP2 {
				return makeLegacySessionHTTP2Mock(i, 400, ts)
			}
			i -= pinnedHTTP2
			if i < pinnedGen {
				return makeWindowIntGenericMock(fmt.Sprintf("gen-%03d", i), 400, ts)
			}
			i -= pinnedGen
			return makeWindowIntMySQLPrepareMock(fmt.Sprintf("prep-%03d", i), fmt.Sprintf("SELECT * FROM stmt_%03d WHERE id = ?", i), uint32(i+1), ts)
		},
	)

	st := loadStorage(t, a)
	if st.unfilteredDisk == nil {
		t.Fatalf("expected unfilteredDisk != nil")
	}

	// Register an onLoad hook on unfilteredDisk to prove Step-4 window decodes
	// apply DiskMocks.onLoad on every admission path.
	var onLoadHits atomic.Int64
	st.unfilteredDisk.SetOnLoad(func(m *models.Mock) {
		onLoadHits.Add(1)
		if m.Spec.Metadata == nil {
			m.Spec.Metadata = map[string]string{}
		}
		m.Spec.Metadata["step4_onload"] = "applied"
	})

	// Initial BaseTime staging -> Step 4 MUST activate with ZERO LoadAll!
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:              models.BaseTime,
		BeforeTime:             base.Add(2 * time.Hour),
		FirstRecordedTestStart: base,
		UseMappingBased:        true,
		StrictMockWindow:       true,
		AgentOwnsConsumed:      true,
	}); err != nil {
		t.Fatalf("BaseTime UpdateMockParams: %v", err)
	}

	win := st.getUnfilteredWindow()
	if win == nil || p.installedWindow != win {
		t.Fatalf("expected Step-4 UnfilteredWindow to activate above budget (est=%d)", st.unfilteredDisk.EstimatedDecodedBytes())
	}
	if st.unfilteredDisk.LoadAllCalls() != 0 {
		t.Fatalf("LoadAllCalls = %d, want 0 when Step-4 window activates", st.unfilteredDisk.LoadAllCalls())
	}
	ws0 := win.Stats()
	if ws0.EvictedTotal == 0 {
		t.Fatalf("expected EvictedTotal > 0 above tight budget, got 0 (stats=%+v)", ws0)
	}

	// Verify ALL pinned kinds (HTTP/2, Generic, MySQL PREPARE) are 100% resident!
	checkPinnedResident := func(label string) {
		t.Helper()
		unf, err := p.mm.GetUnFilteredMocks()
		if err != nil {
			t.Fatalf("%s: GetUnFilteredMocks: %v", label, err)
		}
		byName := make(map[string]*models.Mock, len(unf))
		for _, m := range unf {
			byName[m.Name] = m
		}
		for i := 0; i < pinnedHTTP2; i++ {
			name := fmt.Sprintf("sess-h2-%04d", i)
			if _, ok := byName[name]; !ok {
				t.Fatalf("%s: pinned HTTP/2 mock %q was evicted!", label, name)
			}
		}
		for i := 0; i < pinnedGen; i++ {
			name := fmt.Sprintf("gen-%03d", i)
			if _, ok := byName[name]; !ok {
				t.Fatalf("%s: pinned Generic mock %q was evicted!", label, name)
			}
		}
		for i := 0; i < pinnedPrep; i++ {
			name := fmt.Sprintf("prep-%03d", i)
			if _, ok := byName[name]; !ok {
				t.Fatalf("%s: pinned MySQL PREPARE mock %q was evicted!", label, name)
			}
		}
	}
	checkPinnedResident("after-BaseTime")

	// Run 15 mapped tests whose MockMapping references late (initially evicted)
	// HTTP/1, MySQL, and DNS mocks. SlideWindow must pin & admit their whole
	// groups BEFORE SetFilteredMocksWithMappingWindow flips IsFiltered!
	for tc := 0; tc < 15; tc++ {
		start := base.Add(time.Duration(tc) * 5 * time.Second)
		end := start.Add(2 * time.Second)
		mappedHTTP := fmt.Sprintf("http-g%03d-r1", httpGroups-1-tc)
		mappedMySQL := fmt.Sprintf("mysql-g%03d-r2", mysqlGroups-1-tc)
		mappedDNS := fmt.Sprintf("dns-g%03d-r0", dnsGroups-1-tc)
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:         start,
			BeforeTime:        end,
			MockMapping:       []string{fmt.Sprintf("pt-%03d", tc), mappedHTTP, mappedMySQL, mappedDNS},
			UseMappingBased:   true,
			StrictMockWindow:  true,
			AgentOwnsConsumed: true,
		}); err != nil {
			t.Fatalf("test %d UpdateMockParams: %v", tc, err)
		}

		// Verify exact IsFiltered == true on all 3 mapped unfiltered mocks
		// AND their whole key group was admitted!
		unf, err := p.mm.GetUnFilteredMocks()
		if err != nil {
			t.Fatalf("test %d GetUnFilteredMocks: %v", tc, err)
		}
		byName := make(map[string]*models.Mock, len(unf))
		for _, m := range unf {
			byName[m.Name] = m
		}
		for _, mappedName := range []string{mappedHTTP, mappedMySQL, mappedDNS} {
			mk, ok := byName[mappedName]
			if !ok {
				t.Fatalf("test %d: mapped mock %q not admitted by SlideWindow!", tc, mappedName)
			}
			if !mk.TestModeInfo.IsFiltered {
				t.Fatalf("test %d: mapped mock %q has IsFiltered=false, want true", tc, mappedName)
			}
			if mk.Spec.Metadata["step4_onload"] != "applied" {
				t.Fatalf("test %d: mapped mock %q missing onLoad metadata", tc, mappedName)
			}
		}
		// Whole HTTP group (r0, r1, r2) must be resident together.
		for r := 0; r < 3; r++ {
			sib := fmt.Sprintf("http-g%03d-r%d", httpGroups-1-tc, r)
			if _, ok := byName[sib]; !ok {
				t.Fatalf("test %d: sibling %q of mapped HTTP group missing (group split!)", tc, sib)
			}
		}
	}
	checkPinnedResident("after-15-mapped-tests")

	if st.unfilteredDisk.LoadAllCalls() != 0 {
		t.Fatalf("after 15 mapped tests LoadAllCalls = %d, want 0", st.unfilteredDisk.LoadAllCalls())
	}

	// On-miss DNS lookup for a middle evicted fqdn must admit whole 2-mock group.
	_, dnsHit := p.mm.GetStatelessMocks(models.DNS, "svc-050.internal.")
	if len(dnsHit) != 2 {
		t.Fatalf("on-miss DNS svc-050.internal. got %d mocks, want 2", len(dnsHit))
	}

	// On-miss HTTP/1 lookup via RangeSessionMocksWithKey must admit all 3 whole!
	httpIx := &integrations.MockIndex{
		Keys: func(m *models.Mock) []string {
			if m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
				return nil
			}
			const prefix = "http://svc.internal"
			if strings.HasPrefix(m.Spec.HTTPReq.URL, prefix) {
				return []string{string(m.Spec.HTTPReq.Method) + " " + strings.TrimPrefix(m.Spec.HTTPReq.URL, prefix)}
			}
			return nil
		},
		WindowGroup: func(key string) (models.Kind, string, bool) {
			parts := strings.SplitN(key, " ", 2)
			if len(parts) != 2 {
				return "", "", false
			}
			return models.HTTP, "http\x00i" + parts[0] + " " + strings.TrimPrefix(parts[1], "/"), true
		},
	}
	var httpVisited []*models.Mock
	if err := p.mm.RangeSessionMocksWithKey(httpIx, "GET /api/orders/group250", func(m *models.Mock) bool {
		httpVisited = append(httpVisited, m)
		return true
	}); err != nil {
		t.Fatalf("RangeSessionMocksWithKey(HTTP): %v", err)
	}
	if len(httpVisited) != 3 {
		t.Fatalf("on-miss HTTP group250 visited %d mocks, want 3 (whole group)", len(httpVisited))
	}
	if httpVisited[0].TestModeInfo.SortOrder >= httpVisited[1].TestModeInfo.SortOrder ||
		httpVisited[1].TestModeInfo.SortOrder >= httpVisited[2].TestModeInfo.SortOrder {
		t.Fatalf("on-miss HTTP group250 SortOrder not strictly ascending: %d, %d, %d",
			httpVisited[0].TestModeInfo.SortOrder, httpVisited[1].TestModeInfo.SortOrder, httpVisited[2].TestModeInfo.SortOrder)
	}
	if httpVisited[0].Spec.Metadata["step4_onload"] != "applied" {
		t.Fatalf("on-miss HTTP mock missing DiskMocks.onLoad hook")
	}
	// Simulate serving mock -> TouchServed promotes group in LRU.
	p.mm.MarkMockAsUsed(*httpVisited[0])

	// On-miss MySQL COM_QUERY lookup must admit all 3 whole!
	mysqlIx := &integrations.MockIndex{
		Keys: func(m *models.Mock) []string {
			if m.Kind != models.MySQL || len(m.Spec.MySQLRequests) == 0 {
				return nil
			}
			if qp, ok := m.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket); ok {
				return []string{qp.Query}
			}
			return nil
		},
		WindowGroup: func(key string) (models.Kind, string, bool) {
			return models.MySQL, "mysql:Q\x00" + key, true
		},
	}
	var mysqlVisited []*models.Mock
	q250 := "SELECT id FROM orders_250 WHERE status = 1"
	if err := p.mm.RangeSessionMocksWithKey(mysqlIx, q250, func(m *models.Mock) bool {
		mysqlVisited = append(mysqlVisited, m)
		return true
	}); err != nil {
		t.Fatalf("RangeSessionMocksWithKey(MySQL): %v", err)
	}
	if len(mysqlVisited) != 3 {
		t.Fatalf("on-miss MySQL group250 visited %d mocks, want 3 (whole group)", len(mysqlVisited))
	}

	// Verify per-set INFO summary reports windowActive=true, loadAllCalls=0,
	// windowBytes < EstimatedDecodedBytes, and windowOnMissAdmissions > 0.
	st.metrics.emitSummaryOnce(a.logger, st)
	summaryLogs := logs.FilterMessage("mock residency set summary").All()
	if len(summaryLogs) != 1 {
		t.Fatalf("expected 1 residency summary log, got %d", len(summaryLogs))
	}
	cm := summaryLogs[0].ContextMap()
	if active, _ := cm["windowActive"].(bool); !active {
		t.Fatalf("summary windowActive=%v, want true", cm["windowActive"])
	}
	if la, _ := cm["loadAllCalls"].(int64); la != 0 {
		t.Fatalf("summary loadAllCalls=%d, want 0", la)
	}
	if wb, _ := cm["windowBytes"].(int64); wb >= st.unfilteredDisk.EstimatedDecodedBytes() {
		t.Fatalf("summary windowBytes=%d not smaller than full estimated=%d", wb, st.unfilteredDisk.EstimatedDecodedBytes())
	}
	if oma, _ := cm["windowOnMissAdmissions"].(int64); oma < 2 {
		t.Fatalf("summary windowOnMissAdmissions=%d, want >= 2", oma)
	}

	// Kill switch KEPLOY_MOCK_WINDOW=off MUST disable Step 4 cleanly and restore
	// the full unfiltered pool on the next UpdateMockParams!
	t.Setenv(proxyPkg.EnvMockWindow, "off")
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:         base.Add(100 * time.Second),
		BeforeTime:        base.Add(102 * time.Second),
		MockMapping:       []string{"pt-001", "http-g001-r0"},
		UseMappingBased:   true,
		StrictMockWindow:  true,
		AgentOwnsConsumed: true,
	}); err != nil {
		t.Fatalf("kill-switch UpdateMockParams: %v", err)
	}
	if st.getUnfilteredWindow() != nil || p.installedWindow != nil {
		t.Fatalf("expected Step-4 window cleared after KEPLOY_MOCK_WINDOW=off")
	}
	fullUnf, err := p.mm.GetUnFilteredMocks()
	if err != nil {
		t.Fatalf("GetUnFilteredMocks after kill switch: %v", err)
	}
	if len(fullUnf) != totalUnfiltered {
		t.Fatalf("after kill switch unfiltered count = %d, want full %d", len(fullUnf), totalUnfiltered)
	}
	if onLoadHits.Load() == 0 {
		t.Fatalf("expected onLoadHits > 0")
	}
	t.Logf("KEPLOY_PROVEN=%v Step-4 integration PASS: estFull=%.1fMiB initialWin=%.1fMiB onMiss=%d onLoadHits=%d",
		provenswitch.On(),
		float64(st.unfilteredDisk.EstimatedDecodedBytes())/(1<<20),
		float64(ws0.PinnedBytes+ws0.ResidentEvictableBytes)/(1<<20),
		win.Stats().OnMissAdmissions,
		onLoadHits.Load(),
	)
}

// TestUnfilteredWindowIntegration_PinnedExceedsBudgetFallbackAndWarn proves B3:
// when pinned kinds alone exceed windowBudget, Step 4 logs WARN once and falls
// back cleanly to today's full-pool path without evicting any non-keyed kind.
func TestUnfilteredWindowIntegration_PinnedExceedsBudgetFallbackAndWarn(t *testing.T) {
	t.Setenv(proxyPkg.EnvMockResidentBudget, "2MiB")
	t.Setenv(proxyPkg.EnvMockWindow, "")

	ctx := context.Background()
	prevHooks := ActiveHooks
	ActiveHooks = &captureHook{}
	t.Cleanup(func() { ActiveHooks = prevHooks })

	core, logs := observer.New(zap.WarnLevel)
	p := newWindowReplayProxy()
	t.Cleanup(p.mm.Close)
	a := &Agent{
		logger: zap.New(core),
		Proxy:  p,
		config: &config.Config{
			Agent: config.Agent{Mode: models.MODE_TEST},
			Test:  config.Test{StrictMockWindow: true},
		},
	}
	t.Cleanup(func() { a.finalizeClientMocks(ctx, &ClientMockStorage{}) })

	base := time.Date(2026, 12, 5, 2, 0, 0, 0, time.UTC)
	const totalUnfiltered = 1500 // 100% pinned Generic + HTTP/2 (~4.5+ MiB > 2 MiB)

	streamMocksViaPipe(t, a, 20, totalUnfiltered,
		func(i int) *models.Mock {
			return makeLegacyMongoDataMock(fmt.Sprintf("pt-%03d", i), i, 128, base.Add(time.Duration(i)*time.Second))
		},
		func(i int) *models.Mock {
			ts := base.Add(-10*time.Minute + time.Duration(i)*100*time.Millisecond)
			if i%2 == 0 {
				return makeWindowIntGenericMock(fmt.Sprintf("gen-%04d", i), 512, ts)
			}
			return makeLegacySessionHTTP2Mock(i, 512, ts)
		},
	)

	st := loadStorage(t, a)
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:              models.BaseTime,
		BeforeTime:             base.Add(time.Hour),
		FirstRecordedTestStart: base,
		UseMappingBased:        true,
		StrictMockWindow:       true,
		AgentOwnsConsumed:      true,
	}); err != nil {
		t.Fatalf("BaseTime UpdateMockParams: %v", err)
	}

	if st.getUnfilteredWindow() != nil || p.installedWindow != nil {
		t.Fatalf("expected Step-4 NOT to activate when pinned mocks alone exceed windowBudget")
	}
	unf, err := p.mm.GetUnFilteredMocks()
	if err != nil {
		t.Fatalf("GetUnFilteredMocks: %v", err)
	}
	if len(unf) != totalUnfiltered {
		t.Fatalf("fallback unfiltered count = %d, want full %d", len(unf), totalUnfiltered)
	}
	warned := false
	for _, entry := range logs.All() {
		if strings.Contains(entry.Message, "pinned unfiltered mocks exceed resident memory budget") {
			warned = true
			break
		}
	}
	if !warned {
		t.Fatalf("expected WARN 'pinned unfiltered mocks exceed resident memory budget', got %d warn logs", logs.Len())
	}
}

func readLinuxVmHWMBytes() int64 {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "VmHWM:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if kb, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
					return kb * 1024
				}
			}
		}
	}
	return 0
}

// TestUnfilteredWindowScale_300kAnd1M_MemoryBudget verifies Step-4 scaling at
// 300,000 and 1,000,000 keyed unfiltered mocks under explicit GOMEMLIMIT
// budgets matching 1200Mi (688MiB) and 2400Mi (1680MiB) pods.
// Gated behind KEPLOY_RUN_SCALE_TEST=1 so normal `go test ./...` stays fast.
func TestUnfilteredWindowScale_300kAnd1M_MemoryBudget(t *testing.T) {
	if os.Getenv("KEPLOY_RUN_SCALE_TEST") != "1" {
		t.Skip("set KEPLOY_RUN_SCALE_TEST=1 to run 300k/1M scale proof")
	}
	count := 300_000
	if raw := os.Getenv("KEPLOY_SCALE_MOCKS"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			count = n
		}
	}
	goMemMiB := int64(688)
	if raw := os.Getenv("KEPLOY_SCALE_GOMEMLIMIT_MIB"); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
			goMemMiB = n
		}
	}
	prevLim := debug.SetMemoryLimit(goMemMiB << 20)
	t.Cleanup(func() { debug.SetMemoryLimit(prevLim) })
	t.Setenv(proxyPkg.EnvMockResidentBudget, "")
	t.Setenv(proxyPkg.EnvMockWindow, "")

	ctx := context.Background()
	prevHooks := ActiveHooks
	ActiveHooks = &captureHook{}
	t.Cleanup(func() { ActiveHooks = prevHooks })

	p := newWindowReplayProxy()
	t.Cleanup(p.mm.Close)
	a := &Agent{
		logger: zap.NewNop(),
		Proxy:  p,
		config: &config.Config{
			Agent: config.Agent{Mode: models.MODE_TEST},
			Test:  config.Test{StrictMockWindow: true},
		},
	}
	t.Cleanup(func() { a.finalizeClientMocks(ctx, &ClientMockStorage{}) })

	base := time.Date(2026, 12, 5, 3, 0, 0, 0, time.UTC)
	const (
		filteredCount = 200
		pinnedCount   = 1000
		numTests      = 50
		numKeyGroups  = 5000 // 60–200 mocks/key typical of background polling/queries
	)
	tStore := time.Now()
	streamMocksViaPipe(t, a, filteredCount, count,
		func(i int) *models.Mock {
			return makeLegacyMongoDataMock(fmt.Sprintf("pt-%04d", i), i, 256, base.Add(time.Duration(i)*time.Second))
		},
		func(i int) *models.Mock {
			ts := base.Add(-30*time.Minute + time.Duration(i)*time.Millisecond)
			if i < pinnedCount/2 {
				return makeWindowIntMySQLPrepareMock(fmt.Sprintf("prep-%04d", i), fmt.Sprintf("SELECT * FROM s_%04d WHERE id=?", i), uint32(i+1), ts)
			}
			if i < pinnedCount {
				return makeLegacySessionHTTP2Mock(i, 256, ts)
			}
			g := (i / 10) % numKeyGroups
			switch i % 10 {
			case 0:
				return makeWindowIntDNSMock(fmt.Sprintf("m-%07d", i), fmt.Sprintf("svc-%04d.internal.", g), ts)
			case 1, 2, 3, 4:
				return makeWindowIntHTTPMock(fmt.Sprintf("m-%07d", i), fmt.Sprintf("/api/v1/bg/g%04d", g), 256, ts)
			default:
				return makeWindowIntMySQLQueryMock(fmt.Sprintf("m-%07d", i), fmt.Sprintf("SELECT val FROM bg_tbl_%04d WHERE k=1", g), ts)
			}
		},
	)
	storeDur := time.Since(tStore)
	postStore := readMemAfterGC()

	st := loadStorage(t, a)
	tBase := time.Now()
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:              models.BaseTime,
		BeforeTime:             base.Add(2 * time.Hour),
		FirstRecordedTestStart: base,
		UseMappingBased:        true,
		StrictMockWindow:       true,
		AgentOwnsConsumed:      true,
	}); err != nil {
		t.Fatalf("BaseTime UpdateMockParams: %v", err)
	}
	baseDur := time.Since(tBase)
	postBase := readMemAfterGC()

	win := st.getUnfilteredWindow()
	if win == nil {
		t.Fatalf("expected Step-4 window active at %d mocks / GOMEMLIMIT=%dMiB", count, goMemMiB)
	}
	if st.unfilteredDisk.LoadAllCalls() != 0 {
		t.Fatalf("LoadAllCalls = %d, want 0", st.unfilteredDisk.LoadAllCalls())
	}

	durs := make([]time.Duration, 0, numTests)
	var peakHeap uint64
	if postStore.HeapAlloc > peakHeap {
		peakHeap = postStore.HeapAlloc
	}
	if postBase.HeapAlloc > peakHeap {
		peakHeap = postBase.HeapAlloc
	}

	for tc := 0; tc < numTests; tc++ {
		start := base.Add(time.Duration(tc) * 2 * time.Second)
		end := start.Add(time.Second)
		mappedName := fmt.Sprintf("m-%07d", count-1-tc*17)
		t0 := time.Now()
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:         start,
			BeforeTime:        end,
			MockMapping:       []string{fmt.Sprintf("pt-%04d", tc), mappedName},
			UseMappingBased:   true,
			StrictMockWindow:  true,
			AgentOwnsConsumed: true,
		}); err != nil {
			t.Fatalf("test %d UpdateMockParams: %v", tc, err)
		}
		durs = append(durs, time.Since(t0))

		// Trigger on-miss DNS lookup on an evicted group.
		qname := fmt.Sprintf("svc-%04d.internal.", (numKeyGroups-1-tc*7)%numKeyGroups)
		_, dnsRes := p.mm.GetStatelessMocks(models.DNS, qname)
		if len(dnsRes) == 0 {
			t.Fatalf("test %d: on-miss DNS %s returned 0 mocks", tc, qname)
		}
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		if ms.HeapAlloc > peakHeap {
			peakHeap = ms.HeapAlloc
		}
	}

	slices.Sort(durs)
	p50 := durs[(len(durs)-1)*50/100]
	p95 := durs[(len(durs)-1)*95/100]
	ws := win.Stats()
	vmHWM := readLinuxVmHWMBytes()

	t.Logf("SCALE mocks=%d GOMEMLIMIT=%dMiB budget=%.1fMiB index=%.1fMiB meta=%.1fMiB winBytes=%.1fMiB evicted=%d loadAll=%d onMiss=%d store=%v base=%v p50=%v p95=%v postStoreHeap=%.1fMiB postBaseHeap=%.1fMiB peakHeap=%.1fMiB VmHWM=%.1fMiB",
		count, goMemMiB,
		float64(st.metrics.budget.BudgetBytes)/(1<<20),
		float64(st.unfilteredDisk.IndexBytes())/(1<<20),
		float64(ws.MetadataBytes)/(1<<20),
		float64(ws.PinnedBytes+ws.ResidentEvictableBytes)/(1<<20),
		ws.EvictedTotal,
		st.unfilteredDisk.LoadAllCalls(),
		ws.OnMissAdmissions,
		storeDur, baseDur, p50, p95,
		float64(postStore.HeapAlloc)/(1<<20),
		float64(postBase.HeapAlloc)/(1<<20),
		float64(peakHeap)/(1<<20),
		float64(vmHWM)/(1<<20),
	)

	if st.unfilteredDisk.LoadAllCalls() != 0 {
		t.Fatalf("scale LoadAllCalls = %d, want 0", st.unfilteredDisk.LoadAllCalls())
	}
	if peakHeap > uint64(goMemMiB)<<20 {
		t.Fatalf("peakHeap=%.1fMiB exceeded GOMEMLIMIT=%dMiB", float64(peakHeap)/(1<<20), goMemMiB)
	}
}
