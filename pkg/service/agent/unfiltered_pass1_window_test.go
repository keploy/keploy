package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	_ "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestUpdateMockParams_Pass1UnfilteredWindowEngagesWithoutLoadAll verifies that
// Pass-1 (UseMappingBased=false) replay over a large HTTP session/config mock
// pool engages UnfilteredWindow without calling unfDisk.LoadAll(), keeping
// resident unfiltered mocks bounded across BaseTime and per-test timestamp
// windows.
func TestUpdateMockParams_Pass1UnfilteredWindowEngagesWithoutLoadAll(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Pass-1 unfiltered window scale test in -short mode")
	}
	ctx := context.Background()
	prevHooks := ActiveHooks
	ActiveHooks = &captureHook{}
	t.Cleanup(func() { ActiveHooks = prevHooks })

	p := newRetainingMgrProxy()
	t.Cleanup(p.mm.Close)
	cfg := &config.Config{
		Agent: config.Agent{Mode: models.MODE_TEST},
		Test:  config.Test{StrictMockWindow: true},
	}
	a := &Agent{logger: zap.NewNop(), Proxy: p, config: cfg}
	t.Cleanup(func() { a.finalizeClientMocks(ctx, &ClientMockStorage{}) })

	base := time.Date(2026, 7, 1, 14, 0, 0, 0, time.UTC)
	const (
		unfilteredCount = 12_000
		filteredCount   = 10
	)
	pad := strings.Repeat("x", 512)
	streamMocksViaPipe(t, a, filteredCount, unfilteredCount,
		func(i int) *models.Mock {
			ts := base.Add(time.Duration(i)*10*time.Second + time.Millisecond)
			return &models.Mock{
				Version: "api.keploy.io/v1beta1",
				Name:    fmt.Sprintf("pt-%02d", i),
				Kind:    models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
					HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: fmt.Sprintf("http://svc:8080/pt/%d", i)},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
				},
			}
		},
		func(i int) *models.Mock {
			// Half type:config (legacy session style) and half lifetime:session,
			// all sharing timestamps inside Test 0's window.
			meta := map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimeSession}
			if i%2 == 0 {
				meta = map[string]string{"type": "config"}
			}
			ts := base.Add(time.Duration(i%20) * time.Millisecond)
			return &models.Mock{
				Version: "api.keploy.io/v1beta1",
				Name:    fmt.Sprintf("sess-%05d", i),
				Kind:    models.HTTP,
				Spec: models.MockSpec{
					Metadata:         meta,
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
					HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: fmt.Sprintf("http://svc:8080/items/%d", i%50)},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: pad},
				},
			}
		},
	)

	st := loadStorage(t, a)
	if st.unfilteredDisk == nil || st.unfilteredDisk.Len() != unfilteredCount {
		t.Fatalf("unfilteredDisk = %v, want %d mocks", st.unfilteredDisk, unfilteredCount)
	}

	// Pass-1 BaseTime staging (UseMappingBased=false).
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:              models.BaseTime,
		BeforeTime:             base.Add(2 * time.Hour),
		FirstRecordedTestStart: base,
		StrictMockWindow:       true,
		UseMappingBased:        false,
	}); err != nil {
		t.Fatalf("BaseTime UpdateMockParams: %v", err)
	}
	win := p.mm.ActiveUnfilteredWindow()
	if win == nil {
		t.Fatalf("expected UnfilteredWindow to engage on Pass-1 >32MiB session pool")
	}
	if st.unfilteredDisk.LoadAllCalls() != 0 {
		t.Fatalf("LoadAllCalls after BaseTime = %d, want 0", st.unfilteredDisk.LoadAllCalls())
	}

	// Run 5 Pass-1 test windows (including Test 0 covering all 12,000 timestamps).
	for ti := 0; ti < 5; ti++ {
		start := base.Add(time.Duration(ti) * 10 * time.Second)
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:        start,
			BeforeTime:       start.Add(5 * time.Second),
			StrictMockWindow: true,
			UseMappingBased:  false,
		}); err != nil {
			t.Fatalf("test %d UpdateMockParams: %v", ti, err)
		}
		stats := win.Stats()
		if stats.ResidentMocks >= unfilteredCount/2 {
			t.Fatalf("test %d ResidentMocks = %d >= %d (window failed to bound Pass-1 pool)", ti, stats.ResidentMocks, unfilteredCount/2)
		}
	}
	if st.unfilteredDisk.LoadAllCalls() != 0 {
		t.Fatalf("LoadAllCalls after 5 Pass-1 tests = %d, want 0", st.unfilteredDisk.LoadAllCalls())
	}
}
