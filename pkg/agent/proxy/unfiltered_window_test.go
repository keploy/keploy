package proxy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	_ "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	_ "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func makeWindowHTTPMock(name, method, url string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.V1Beta1,
		Kind:    models.HTTP,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "mocks",
				models.MetadataLifetimeKey: models.MetadataLifetimeSession,
			},
			HTTPReq: &models.HTTPReq{
				Method: models.Method(method),
				URL:    url,
				Body:   "",
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       `{"mock":"` + name + `"}`,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
	}
}

func makeWindowDNSMock(name, fqdn string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.V1Beta1,
		Kind:    models.DNS,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "mocks",
				models.MetadataLifetimeKey: models.MetadataLifetimeSession,
			},
			DNSReq: &models.DNSReq{
				Name:   fqdn,
				Qtype:  1,
				Qclass: 1,
			},
			DNSResp: &models.DNSResp{
				Rcode:   0,
				Answers: []string{fqdn + " 60 IN A 10.0.0.1"},
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
	}
}

func makeWindowMySQLQueryMock(name, query string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.V1Beta1,
		Kind:    models.MySQL,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "mocks",
				models.MetadataLifetimeKey: models.MetadataLifetimeSession,
				"connID":                   "c1",
			},
			MySQLRequests: []mysql.Request{
				{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 10, SequenceID: 0}, Type: mysql.CommandStatusToString(mysql.COM_QUERY)},
						Message: &mysql.QueryPacket{Command: byte(mysql.COM_QUERY), Query: query},
					},
				},
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
	}
}

func makeWindowMySQLPrepareMock(name, query string, stmtID uint32, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.V1Beta1,
		Kind:    models.MySQL,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "mocks",
				models.MetadataLifetimeKey: models.MetadataLifetimeSession,
				"connID":                   "c1",
			},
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
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
	}
}

func makeWindowPinnedGenericMock(name string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.V1Beta1,
		Kind:    models.GENERIC,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "mocks",
				models.MetadataLifetimeKey: models.MetadataLifetimeSession,
			},
			GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "utf-8", Data: "HELLO-" + name}}}},
			GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "utf-8", Data: "WORLD-" + name}}}},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
	}
}

func TestUnfilteredWindow_KeyedOnlyEvictionAndWholeGroupOnMiss(t *testing.T) {
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = disk.Close() }()

	// Seed:
	// - 1 pinned Generic mock + 1 pinned MySQL COM_STMT_PREPARE mock
	// - 12 HTTP key groups (each with 3 recordings -> whole-group invariant!)
	// - 8 DNS key groups (each with 2 recordings)
	// - 8 MySQL COM_QUERY key groups (each with 2 recordings)
	if err := disk.Add(makeWindowPinnedGenericMock("pinned-generic-1", base)); err != nil {
		t.Fatal(err)
	}
	if err := disk.Add(makeWindowMySQLPrepareMock("pinned-mysql-prep-1", "SELECT id FROM users WHERE id = ?", 7, base.Add(time.Second))); err != nil {
		t.Fatal(err)
	}
	for g := range 12 {
		for r := range 3 {
			ts := base.Add(time.Duration(g*10+r) * time.Second)
			name := fmt.Sprintf("http-g%d-r%d", g, r)
			if err := disk.Add(makeWindowHTTPMock(name, "GET", fmt.Sprintf("http://svc.local/api/group%d/items", g), ts)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for g := range 8 {
		for r := range 2 {
			ts := base.Add(time.Duration(200+g*10+r) * time.Second)
			name := fmt.Sprintf("dns-g%d-r%d", g, r)
			if err := disk.Add(makeWindowDNSMock(name, fmt.Sprintf("svc-%d.internal.", g), ts)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for g := range 8 {
		for r := range 2 {
			ts := base.Add(time.Duration(400+g*10+r) * time.Second)
			name := fmt.Sprintf("mysql-g%d-r%d", g, r)
			if err := disk.Add(makeWindowMySQLQueryMock(name, fmt.Sprintf("SELECT col_%d FROM tbl_%d", g, g), ts)); err != nil {
				t.Fatal(err)
			}
		}
	}
	disk.Finalize()

	// Verify DiskMocks.onLoad is applied on every on-miss decode path!
	var onLoadTagCalls atomic.Int64
	disk.SetOnLoad(func(m *models.Mock) {
		if m != nil {
			onLoadTagCalls.Add(1)
			if m.Spec.Metadata == nil {
				m.Spec.Metadata = map[string]string{}
			}
			m.Spec.Metadata["onload_applied"] = "yes"
		}
	})

	mgr := NewMockManager(nil, nil, zap.NewNop())

	// Choose a tight budget (~60 KiB): fits pinned mocks (~6 KiB) + only a few
	// key groups, forcing later HTTP, DNS, and MySQL groups to start evicted!
	const tightBudget = 60 * 1024
	win, initialResident, activated, err := BuildUnfilteredWindow(disk, mgr, tightBudget, 5*time.Second, zap.NewNop(), nil)
	if err != nil {
		t.Fatalf("BuildUnfilteredWindow: %v", err)
	}
	if !activated || win == nil {
		t.Fatalf("expected UnfilteredWindow to activate above tightBudget")
	}
	if !win.Active() {
		t.Fatalf("expected win.Active() == true with evicted groups on disk")
	}
	if disk.LoadAllCalls() != 0 {
		t.Fatalf("BuildUnfilteredWindow must never call LoadAll, got %d", disk.LoadAllCalls())
	}

	// Stage initial resident slice into MockManager and attach backing.
	mgr.SetUnFilteredMocks(initialResident)
	mgr.SetUnfilteredWindowBacking(win)

	// 1. Pinned Generic + MySQL COM_STMT_PREPARE mocks MUST be resident.
	gotGeneric, _ := mgr.GetUnFilteredMocksByKind(models.GENERIC)
	if len(gotGeneric) != 1 || gotGeneric[0].Name != "pinned-generic-1" {
		t.Fatalf("pinned Generic mock missing: %+v", gotGeneric)
	}
	gotMySQL, _ := mgr.GetUnFilteredMocksByKind(models.MySQL)
	foundPrep := false
	for _, m := range gotMySQL {
		if m.Name == "pinned-mysql-prep-1" {
			foundPrep = true
		}
	}
	if !foundPrep {
		t.Fatalf("pinned MySQL COM_STMT_PREPARE mock missing from initial resident pool")
	}

	// 2. Evicted DNS group (svc-7.internal.) MUST resolve whole on miss via
	//    GetStatelessMocks and carry onLoad metadata.
	evDNS, _, _ := win.NonResidentForKind(models.DNS)
	if evDNS == 0 {
		t.Fatalf("expected evicted DNS mocks under tight budget")
	}
	_, dnsMocks := mgr.GetStatelessMocks(models.DNS, "svc-7.internal")
	if len(dnsMocks) != 2 {
		t.Fatalf("on-miss DNS group len = %d, want 2 (whole group)", len(dnsMocks))
	}
	for _, dm := range dnsMocks {
		if dm.Spec.Metadata["onload_applied"] != "yes" {
			t.Fatalf("DNS mock %s missing DiskMocks.onLoad mutation", dm.Name)
		}
	}
	// Second lookup hits RAM (no extra on-miss admission).
	beforeAdmissions := win.Stats().OnMissAdmissions
	_, dnsMocks2 := mgr.GetStatelessMocks(models.DNS, "svc-7.internal.")
	if len(dnsMocks2) != 2 || win.Stats().OnMissAdmissions != beforeAdmissions {
		t.Fatalf("second DNS lookup should hit RAM: len=%d admissions=%d->%d", len(dnsMocks2), beforeAdmissions, win.Stats().OnMissAdmissions)
	}

	// 3. Evicted HTTP/1 group (group 11, 3 recordings) MUST admit ALL 3 WHOLE
	//    via RangeSessionMocksWithKey with exact S_true IsFiltered and SortOrder!
	win.SetIsFilteredFunc(func(mk *models.Mock) bool { return mk != nil && mk.Name == "http-g11-r1" })
	httpIx := &integrations.MockIndex{
		Keys: func(m *models.Mock) []string {
			if m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
				return nil
			}
			idx := strings.Index(m.Spec.HTTPReq.URL, "/api/")
			if idx < 0 {
				return nil
			}
			return []string{"p" + string(m.Spec.HTTPReq.Method) + " " + m.Spec.HTTPReq.URL[idx:]}
		},
		WindowGroup: func(key string) (models.Kind, string, bool) {
			return models.HTTP, "http\x00iGET api/group11/items", true
		},
	}
	var visitedHTTP []*models.Mock
	if err := mgr.RangeSessionMocksWithKey(httpIx, "pGET /api/group11/items", func(mk *models.Mock) bool {
		visitedHTTP = append(visitedHTTP, mk)
		return true
	}); err != nil {
		t.Fatalf("RangeSessionMocksWithKey(HTTP): %v", err)
	}
	if len(visitedHTTP) != 3 {
		t.Fatalf("on-miss HTTP group visited %d mocks, want 3 (whole group)", len(visitedHTTP))
	}
	for i, hm := range visitedHTTP {
		wantName := fmt.Sprintf("http-g11-r%d", i)
		if hm.Name != wantName {
			t.Errorf("HTTP group[%d] name=%q, want %q (order must match recorded)", i, hm.Name, wantName)
		}
		if hm.Spec.Metadata["onload_applied"] != "yes" {
			t.Errorf("HTTP mock %s missing DiskMocks.onLoad mutation", hm.Name)
		}
		wantFlt := hm.Name == "http-g11-r1"
		if hm.TestModeInfo.IsFiltered != wantFlt {
			t.Errorf("HTTP mock %s IsFiltered=%v, want %v", hm.Name, hm.TestModeInfo.IsFiltered, wantFlt)
		}
	}

	// 4. Evicted MySQL COM_QUERY group (group 7, 2 recordings) MUST admit WHOLE
	//    via RangeSessionMocksWithKey.
	evMySQL, _, _ := win.NonResidentForKind(models.MySQL)
	if evMySQL == 0 {
		t.Fatalf("expected evicted MySQL COM_QUERY mocks under tight budget")
	}
	// Query group key is registered by mysql/replayer; resolve directly via a mock.
	sampleMySQL := makeWindowMySQLQueryMock("tmp", "SELECT col_7 FROM tbl_7", base)
	mysqlGroupKey, ok := integrations.WindowGroupKey(sampleMySQL)
	if !ok {
		t.Fatalf("expected MySQL COM_QUERY mock to have a WindowGroupKey")
	}
	mysqlIx := &integrations.MockIndex{
		Keys: func(m *models.Mock) []string {
			gk, ok := integrations.WindowGroupKey(m)
			if !ok {
				return nil
			}
			return []string{gk}
		},
		WindowGroup: func(key string) (models.Kind, string, bool) {
			return models.MySQL, key, true
		},
	}
	var visitedMySQL []*models.Mock
	if err := mgr.RangeSessionMocksWithKey(mysqlIx, mysqlGroupKey, func(mk *models.Mock) bool {
		visitedMySQL = append(visitedMySQL, mk)
		return true
	}); err != nil {
		t.Fatalf("RangeSessionMocksWithKey(MySQL): %v", err)
	}
	if len(visitedMySQL) != 2 {
		t.Fatalf("on-miss MySQL group visited %d mocks, want 2 (whole group)", len(visitedMySQL))
	}

	// 5. SlideWindow pins mapped mocks even outside time window, and
	//    ShrinkToMinimum evicts non-pinned groups cleanly.
	if err := win.SlideWindow(base.Add(200*time.Second), base.Add(205*time.Second), map[string]bool{"http-g10-r0": true}, false); err != nil {
		t.Fatalf("SlideWindow: %v", err)
	}
	if err := win.SlideWindow(base.Add(210*time.Second), base.Add(215*time.Second), map[string]bool{"http-g10-r0": true}, true); err != nil {
		t.Fatalf("SlideWindow(underPressure): %v", err)
	}
	if win.Stats().FailSafeShrinks == 0 {
		t.Fatalf("expected FailSafeShrinks > 0 under pressure")
	}
}

func TestUnfilteredWindow_PinnedExceedsBudgetFallsBackAndWarns(t *testing.T) {
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = disk.Close() }()

	for i := range 20 {
		if err := disk.Add(makeWindowPinnedGenericMock(fmt.Sprintf("gen-%d", i), base.Add(time.Duration(i)*time.Second))); err != nil {
			t.Fatal(err)
		}
	}
	disk.Finalize()

	core, logs := observer.New(zap.WarnLevel)
	logger := zap.New(core)
	mgr := NewMockManager(nil, nil, logger)

	// Budget of 10 KiB < 20 pinned mocks (~60 KiB): B3 requires fallback + WARN.
	win, initial, activated, err := BuildUnfilteredWindow(disk, mgr, 10*1024, 5*time.Second, logger, nil)
	if err != nil {
		t.Fatalf("BuildUnfilteredWindow: %v", err)
	}
	if activated || win != nil || initial != nil {
		t.Fatalf("expected fallback (activated=false, win=nil), got activated=%v win=%v", activated, win)
	}
	if logs.FilterMessageSnippet("pinned unfiltered mocks exceed resident memory budget").Len() != 1 {
		t.Fatalf("expected exactly 1 WARN on pinned > budget, got %d", logs.Len())
	}
}

type fakeMismatchErr struct {
	report *models.MockMismatchReport
}

func (e *fakeMismatchErr) Error() string                              { return "mock not found" }
func (e *fakeMismatchErr) MismatchReport() *models.MockMismatchReport { return e.report }

func TestUnfilteredWindow_MismatchReporterAnnotatesWindowMiss(t *testing.T) {
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = disk.Close() }()

	for g := range 25 {
		if err := disk.Add(makeWindowHTTPMock(fmt.Sprintf("http-%d", g), "GET", fmt.Sprintf("http://svc.local/r/%d", g), base.Add(time.Duration(g)*time.Second))); err != nil {
			t.Fatal(err)
		}
	}
	disk.Finalize()

	var recordedMisses atomic.Int64
	mgr := NewMockManager(nil, nil, zap.NewNop())
	win, initial, activated, err := BuildUnfilteredWindow(disk, mgr, 16*1024, 5*time.Second, zap.NewNop(), func(kind models.Kind, evicted int) {
		if kind == models.HTTP && evicted > 0 {
			recordedMisses.Add(1)
		}
	})
	if err != nil || !activated {
		t.Fatalf("BuildUnfilteredWindow: activated=%v err=%v", activated, err)
	}
	mgr.SetUnFilteredMocks(initial)
	mgr.SetUnfilteredWindowBacking(win)

	errCh := make(chan error, 4)
	p := &Proxy{
		logger:      zap.NewNop(),
		mockManager: mgr,
		errChannel:  errCh,
	}
	mismatchErr := &fakeMismatchErr{
		report: &models.MockMismatchReport{
			Protocol:      "HTTP",
			ActualSummary: "GET /unmatched",
		},
	}
	p.sendMockNotFoundErrorFrom(context.Background(), mismatchErr, 0, 0, &models.ConditionalDstCfg{Addr: "svc.local:80"})

	select {
	case rawErr := <-errCh:
		var pe models.ParserError
		if !errors.As(rawErr, &pe) {
			t.Fatalf("expected models.ParserError, got %T (%v)", rawErr, rawErr)
		}
		if pe.MismatchReport == nil || !strings.Contains(pe.MismatchReport.NextSteps, "a background mock was outside the memory window") {
			t.Fatalf("expected window-miss annotation in NextSteps, got %+v", pe.MismatchReport)
		}
		if !strings.Contains(pe.MismatchReport.NextSteps, "MiB") ||
			!strings.Contains(pe.MismatchReport.NextSteps, "increase the replay agent memory limit") {
			t.Fatalf("expected MiB + replay memory limit hint, got %q", pe.MismatchReport.NextSteps)
		}
		if pe.Err == nil || !strings.Contains(pe.Err.Error(), "outside the memory window") {
			t.Fatalf("expected window-miss reason in ParserError.Err, got %v", pe.Err)
		}
		if !errors.Is(pe.Err, mismatchErr) {
			t.Fatalf("expected errors.Is(pe.Err, mismatchErr) to preserve error chain, got %v", pe.Err)
		}
	default:
		t.Fatalf("expected ParserError on errChannel")
	}
	if recordedMisses.Load() != 1 || win.Stats().WindowMisses != 1 {
		t.Fatalf("expected recordedMisses=1 WindowMisses=1, got %d / %d", recordedMisses.Load(), win.Stats().WindowMisses)
	}
}

func TestUnfilteredWindow_ServedEvictReAdmitNoZombieAndDetachDrain(t *testing.T) {
	base := time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)
	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = disk.Close() }()

	for g := range 20 {
		ts := base.Add(time.Duration(g) * time.Minute)
		_ = disk.Add(makeWindowDNSMock(fmt.Sprintf("dns-z-%02d", g), fmt.Sprintf("z-%02d.local.", g), ts))
	}
	_ = disk.Flush()
	disk.Finalize()

	mgr := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	defer mgr.Close()

	// Tight budget (~20 KB) fits only ~5 DNS groups at a time.
	win, initial, activated, err := BuildUnfilteredWindow(disk, mgr, 20<<10, 30*time.Second, zap.NewNop(), nil)
	if err != nil || !activated {
		t.Fatalf("BuildUnfilteredWindow: activated=%v err=%v", activated, err)
	}
	mgr.SetUnFilteredMocks(initial)
	mgr.SetUnfilteredWindowBacking(win)

	// Serve group 19 (admitting it into LRU), then shrink to evict it.
	if _, got := mgr.GetStatelessMocks(models.DNS, "z-19.local."); len(got) != 1 {
		t.Fatalf("expected z-19 on-miss admission, got %d", len(got))
	}
	win.TouchServed("dns-z-19")
	win.ShrinkToMinimum()

	// Re-admit group 19 via SlideWindow (unserved) and verify a subsequent
	// ShrinkToMinimum CAN still evict it (no permanently pinned zombie group!).
	if err := win.SlideWindow(base.Add(19*time.Minute), base.Add(19*time.Minute+time.Second), nil, false); err != nil {
		t.Fatalf("SlideWindow(19m): %v", err)
	}
	win.ShrinkToMinimum()
	st := win.Stats()
	if st.ResidentEvictableBytes > win.evictBudget/8 {
		t.Fatalf("after ShrinkToMinimum residentEvictableBytes=%d > target=%d (zombie group leaked!)",
			st.ResidentEvictableBytes, win.evictBudget/8)
	}

	// Clearing the window backing detaches win cleanly so late lookups are no-ops.
	mgr.SetUnfilteredWindowBacking(nil)
	if admitted, err := win.LookupStatelessDNS("z-10.local."); err != nil || len(admitted) != 0 {
		t.Fatalf("expected detached window lookup to be no-op, got len=%d err=%v", len(admitted), err)
	}
}

func TestUnfilteredWindow_ConcurrentRaceFree(t *testing.T) {
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = disk.Close() }()

	for g := range 30 {
		ts := base.Add(time.Duration(g) * time.Second)
		_ = disk.Add(makeWindowDNSMock(fmt.Sprintf("dns-%d", g), fmt.Sprintf("h-%d.local.", g), ts))
		_ = disk.Add(makeWindowHTTPMock(fmt.Sprintf("http-%d", g), "GET", fmt.Sprintf("http://svc.local/p/%d", g), ts))
	}
	disk.Finalize()

	mgr := NewMockManager(nil, nil, zap.NewNop())
	win, initial, activated, err := BuildUnfilteredWindow(disk, mgr, 32*1024, 2*time.Second, zap.NewNop(), nil)
	if err != nil || !activated {
		t.Fatalf("BuildUnfilteredWindow: activated=%v err=%v", activated, err)
	}
	mgr.SetUnFilteredMocks(initial)
	mgr.SetUnfilteredWindowBacking(win)

	var wg sync.WaitGroup
	for w := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 25 {
				g := (id*7 + i) % 30
				_, _ = mgr.GetStatelessMocks(models.DNS, fmt.Sprintf("h-%d.local", g))
				win.TouchServed(fmt.Sprintf("http-%d", g))
				_, _, _ = win.NonResidentForKind(models.HTTP)
			}
		}(w)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 10 {
			_ = win.SlideWindow(base.Add(time.Duration(i*3)*time.Second), base.Add(time.Duration(i*3+2)*time.Second), map[string]bool{fmt.Sprintf("http-%d", i): true}, i%4 == 3)
		}
	}()
	wg.Wait()
}
