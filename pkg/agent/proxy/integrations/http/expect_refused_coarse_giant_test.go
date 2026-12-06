package http_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestHTTPWindow_RefusedOnly_CoarseGiant_OrderHook verifies an Expect:
// 100-continue refused-only probe whose exact cohort is small (resident) while
// its coarse dynamic-ID cohort is giant (>4096, deferred), so matchCascade
// routes through matchGiantLax with the refusal order hook (matchCtx). An
// earlier accepted upload on the exact path must preempt the later refusal in
// both the unlimited and windowed arms without surfacing errClaimPreempted.
func TestHTTPWindow_RefusedOnly_CoarseGiant_OrderHook(t *testing.T) {
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	pool := make([]*models.Mock, 0, 4300)
	for i := 0; i < 80; i++ {
		pool = append(pool, makeHTTPWindowMock(
			fmt.Sprintf("pad-%03d", i),
			"GET",
			fmt.Sprintf("http://api.internal/pad/%d", i),
			strings.Repeat("x", 1024),
			base.Add(time.Duration(i)*time.Millisecond),
		))
	}
	setExpect := func(m *models.Mock) {
		m.Spec.HTTPReq.Header["Expect"] = "100-continue"
		m.Spec.HTTPReq.Header["Content-Length"] = "16"
		m.Spec.HTTPReq.Body = "0123456789abcdef"
	}
	for i := 0; i < 4200; i++ {
		m := makeHTTPWindowMock(
			fmt.Sprintf("acc-g-%05d", i),
			"POST",
			fmt.Sprintf("http://api.internal/upload/%d", 100000+i),
			`{"ok":true}`,
			base.Add(time.Hour+time.Duration(i+1)*time.Millisecond),
		)
		setExpect(m)
		pool = append(pool, m)
	}
	accExact := makeHTTPWindowMock(
		"acc-exact",
		"POST",
		"http://api.internal/upload/777",
		`{"ok":"exact"}`,
		base.Add(time.Hour+5*time.Second),
	)
	setExpect(accExact)
	pool = append(pool, accExact)

	refused := makeHTTPWindowMock(
		"refused-late",
		"POST",
		"http://api.internal/upload/777",
		`{"err":"denied"}`,
		base.Add(time.Hour+10*time.Second),
	)
	refused.Spec.Metadata[models.MetadataExpectContinueRefused] = "true"
	refused.Spec.HTTPReq.Header["Expect"] = "100-continue"
	refused.Spec.HTTPReq.Header["Content-Length"] = "16"
	refused.Spec.HTTPResp.StatusCode = http.StatusForbidden
	pool = append(pool, refused)

	for _, mode := range []string{"", "1"} {
		label := "proven_unset"
		if mode == "1" {
			label = "proven_1"
		}
		t.Run(label, func(t *testing.T) {
			t.Setenv(provenswitch.Env, mode)
			unlim, winMM, win := buildExpectRefusedWindowPair(t, base, pool, base, base.Add(time.Millisecond), 64<<10)
			if !httpparser.HasExpectContinueRefusedForWindowTest(winMM) {
				t.Fatalf("windowed arm lost the pinned refused mock")
			}
			rCtx := httpparser.WithExpectContinueRefusedOnlyForWindowTest(context.Background())
			hdrs := http.Header{
				"Host":           {"api.internal"},
				"Accept":         {"application/json"},
				"Expect":         {"100-continue"},
				"Content-Length": {"16"},
			}
			uOk, uStub, _, _, uErr := httpparser.MatchForWindowTest(rCtx, "POST", "http://api.internal/upload/777", hdrs, nil, unlim, unlim, nil, true, false)
			wOk, wStub, _, _, wErr := httpparser.MatchForWindowTest(rCtx, "POST", "http://api.internal/upload/777", hdrs, nil, winMM, winMM, nil, true, false)
			name := func(m *models.Mock) string {
				if m == nil {
					return "<nil>"
				}
				return m.Name
			}
			t.Logf("unlim=(%v,%s,%v) win=(%v,%s,%v) resident=%d", uOk, name(uStub), uErr, wOk, name(wStub), wErr, win.Stats().ResidentMocks)
			if win.Stats().ResidentMocks >= 4200 {
				t.Fatalf("coarse cohort was admitted (resident=%d): test did not reach the giant path", win.Stats().ResidentMocks)
			}
			if uErr != nil || wErr != nil || uOk != wOk || name(uStub) != name(wStub) {
				t.Fatalf("arms differ: unlim=(%v,%s,%v) win=(%v,%s,%v)", uOk, name(uStub), uErr, wOk, name(wStub), wErr)
			}
			if uOk {
				t.Fatalf("earlier accepted acc-exact must preempt refused-late, got served %s", name(uStub))
			}
		})
	}
}

func buildExpectRefusedWindowPair(t *testing.T, base time.Time, pool []*models.Mock, winStart, winEnd time.Time, budget int64) (*proxy.MockManager, *proxy.MockManager, *proxy.UnfilteredWindow) {
	t.Helper()
	unlimPool := make([]*models.Mock, len(pool))
	for i, m := range pool {
		unlimPool[i] = m.DeepCopy()
	}
	unlim := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(unlim.Close)
	unlim.SetMocksWithWindow(nil, unlimPool, models.BaseTime, base.Add(2*time.Hour))
	unlim.SetFilteredMocksWithMappingWindow(nil, nil, winStart, winEnd)

	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), budget)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)
	disk.SetSortByReqTime()
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, m := range pool {
		if err := disk.Add(m.DeepCopy()); err != nil {
			t.Fatalf("disk.Add: %v", err)
		}
	}
	disk.Finalize()

	win, err := proxy.NewUnfilteredWindow(disk, budget, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	winMM := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(winMM.Close)
	winMM.SetUnfilteredWindow(win)
	winMM.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
	winMM.SetFilteredMocksWithMappingWindow(nil, nil, winStart, winEnd)
	return unlim, winMM, win
}
