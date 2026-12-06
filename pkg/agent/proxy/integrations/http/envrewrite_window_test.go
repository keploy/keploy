package http_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

type streamEnvRewriteMatcher struct{}

func (streamEnvRewriteMatcher) MatchValue(recorded, live string, rewrites []models.EnvRewrite) ([]string, bool) {
	if recorded == live {
		return nil, false
	}
	cur := recorded
	var keys []string
	for _, rw := range rewrites {
		if rw.Recorded == "" {
			continue
		}
		if strings.Contains(cur, rw.Recorded) {
			next := strings.ReplaceAll(cur, rw.Recorded, rw.Replayed)
			if next != cur {
				cur = next
				keys = append(keys, rw.Key)
			}
		}
	}
	if len(keys) > 0 && cur == live {
		return keys, true
	}
	for _, rw := range rewrites {
		if rw.Recorded != "" && strings.ReplaceAll(recorded, rw.Recorded, rw.Replayed) == live {
			return []string{rw.Key}, true
		}
	}
	return nil, false
}

func (streamEnvRewriteMatcher) MatchEmptied(recorded string, rewrites []models.EnvRewrite) ([]string, bool) {
	if recorded == "" {
		return nil, false
	}
	for _, rw := range rewrites {
		if rw.Recorded == recorded && rw.Replayed == "" {
			return []string{rw.Key}, true
		}
	}
	return nil, false
}

func (m streamEnvRewriteMatcher) MatchJSONBody(recorded, live []byte, rewrites []models.EnvRewrite) bool {
	var rObj, lObj any
	if err := json.Unmarshal(recorded, &rObj); err != nil {
		return false
	}
	if err := json.Unmarshal(live, &lObj); err != nil {
		return false
	}
	var rewriteNode func(v any) any
	rewriteNode = func(v any) any {
		switch x := v.(type) {
		case string:
			cur := x
			for _, rw := range rewrites {
				if rw.Recorded != "" && strings.Contains(cur, rw.Recorded) {
					cur = strings.ReplaceAll(cur, rw.Recorded, rw.Replayed)
				}
			}
			return cur
		case map[string]any:
			out := make(map[string]any, len(x))
			for k, val := range x {
				out[k] = rewriteNode(val)
			}
			return out
		case []any:
			out := make([]any, len(x))
			for i, val := range x {
				out[i] = rewriteNode(val)
			}
			return out
		default:
			return v
		}
	}
	return reflect.DeepEqual(rewriteNode(rObj), lObj)
}

func buildHTTPWindowTestPair(t *testing.T, pool []*models.Mock, winStart, winEnd time.Time, budget int64, mappingMode bool) (unlimMM, winMM *proxy.MockManager, win *proxy.UnfilteredWindow, disk *proxy.DiskMocks) {
	t.Helper()
	unlimPool := make([]*models.Mock, len(pool))
	for i, m := range pool {
		unlimPool[i] = m.DeepCopy()
	}
	unlimMM = proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(unlimMM.Close)
	if mappingMode {
		unlimMM.SetMocksWithWindow(nil, unlimPool, models.BaseTime, winEnd.Add(2*time.Hour))
		unlimMM.SetFilteredMocksWithMappingWindow(nil, nil, winStart, winEnd)
	} else {
		// Mirror Agent's real timestamp-mode staging: FilterConfigMocksTierAwareNoDeepCopy
		// filters & orders the full unfiltered pool in window-off mode, while
		// UnfilteredWindow stamps identically on demand in windowed mode.
		filteredUnlim := pkg.FilterConfigMocksTierAwareNoDeepCopy(context.Background(), zap.NewNop(), unlimPool, winStart, winEnd, false, time.Time{}, true)
		unlimMM.SetMocksWithWindow(nil, filteredUnlim, winStart, winEnd)
	}

	var err error
	disk, err = proxy.NewDiskMocksWithBudget(zap.NewNop(), budget)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)
	disk.SetSortByReqTime()
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, m := range pool {
		if err := disk.Add(m.DeepCopy()); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}
	disk.Finalize()

	win, err = proxy.NewUnfilteredWindow(disk, budget, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	winMM = proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(winMM.Close)
	winMM.SetUnfilteredWindow(win)
	if mappingMode {
		winMM.SetMocksWithWindow(nil, nil, models.BaseTime, winEnd.Add(2*time.Hour))
		winMM.SetFilteredMocksWithMappingWindow(nil, nil, winStart, winEnd)
	} else {
		winMM.SetMocksWithWindow(nil, nil, models.BaseTime, winEnd.Add(2*time.Hour))
		winMM.SetFilteredMocksWithWindow(nil, winStart, winEnd)
	}
	return unlimMM, winMM, win, disk
}

func readProcSelfMemMiBHTTP() (rssAnonMiB, vmHWMMiB float64) {
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0, 0
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(line, "RssAnon:"); ok {
			var kb float64
			_, _ = fmt.Sscanf(strings.TrimSpace(v), "%f", &kb)
			rssAnonMiB = kb / 1024.0
		} else if v, ok := strings.CutPrefix(line, "VmHWM:"); ok {
			var kb float64
			_, _ = fmt.Sscanf(strings.TrimSpace(v), "%f", &kb)
			vmHWMMiB = kb / 1024.0
		}
	}
	return rssAnonMiB, vmHWMMiB
}

// TestHTTPWindow_EnvRewrite_DifferentialParity verifies that active env
// rewrites stream off-heap HTTP mocks in bounded chunks instead of pinning
// models.HTTP resident, producing identical match outcomes to window-off across
// both KEPLOY_PROVEN="" and KEPLOY_PROVEN=1 for host rewrites, path prefix
// rewrites, header/body rewrites, timestamp-mode filtered-first ordering,
// explicit SortOrder, Lifetime, stateful cursors, misses, zero-resident HTTP,
// variable-only resident HTTP, and Expect: 100-continue refusals.
func TestHTTPWindow_EnvRewrite_DifferentialParity(t *testing.T) {
	t.Cleanup(func() { envrewrite.Register(nil, nil) })
	envrewrite.Register(streamEnvRewriteMatcher{}, nil)

	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	rewrites := []models.EnvRewrite{
		{Key: "HOST_ENV", Recorded: "prod.api.internal", Replayed: "replay.api.internal"},
		{Key: "TENANT_ENV", Recorded: "tenant-prod", Replayed: "tenant-replay"},
		{Key: "REGION_ENV", Recorded: "us-prod-1", Replayed: "us-replay-1"},
	}
	rwCtx := models.WithEnvRewrites(context.Background(), rewrites)

	mockName := func(m *models.Mock) string {
		if m == nil {
			return "<nil>"
		}
		return m.Name
	}

	for _, mode := range []string{"", "1"} {
		t.Run("PROVEN="+mode, func(t *testing.T) {
			t.Setenv(provenswitch.Env, mode)

			t.Run("HostPathHeaderBodyCursorAndMiss", func(t *testing.T) {
				pool := make([]*models.Mock, 0, 140)
				for i := 0; i < 120; i++ {
					pool = append(pool, makeHTTPWindowMock(
						fmt.Sprintf("pad-%03d", i),
						"GET",
						fmt.Sprintf("http://api.internal/pad/%d", i),
						strings.Repeat("x", 1024),
						base.Add(15*time.Minute+time.Duration(i)*time.Millisecond),
					))
				}

				// Off-heap rewritten-host mock (path unchanged -> keyed hit in lax,
				// strict destination miss in PROVEN=1; parity in both modes).
				hostMock := makeHTTPWindowMock("host-rewritten", "GET", "http://prod.api.internal/v1/host-only", `{"host":"ok"}`, base.Add(30*time.Minute))
				hostMock.Spec.HTTPReq.Header["Host"] = "prod.api.internal"
				pool = append(pool, hostMock)

				// Off-heap rewritten-header mock (path & host unchanged -> keyed hit
				// in BOTH PROVEN="" and PROVEN=1 without full-kind scanning).
				hdrOnlyMock := makeHTTPWindowMock("hdr-rewritten-keyed", "GET", "http://api.internal/v1/hdr-only", `{"hdr":"ok"}`, base.Add(32*time.Minute))
				hdrOnlyMock.Spec.HTTPReq.Header["X-Region"] = "us-prod-1"
				pool = append(pool, hdrOnlyMock)

				// Off-heap rewritten-path mock (path changed -> off-heap stream).
				pathMock := makeHTTPWindowMock("path-rewritten", "GET", "http://api.internal/tenant-prod/catalog", `{"cat":1}`, base.Add(35*time.Minute))
				pool = append(pool, pathMock)

				// Off-heap rewritten header + JSON body mock.
				hdrBodyMock := makeHTTPWindowMock("hdr-body-rewritten", "POST", "http://api.internal/tenant-prod/items", `{"created":7}`, base.Add(40*time.Minute))
				hdrBodyMock.Spec.HTTPReq.Header["Content-Type"] = "application/json"
				hdrBodyMock.Spec.HTTPReq.Header["X-Region"] = "us-prod-1"
				hdrBodyMock.Spec.HTTPReq.Body = `{"env":"tenant-prod","id":7}`
				pool = append(pool, hdrBodyMock)

				// 4-step stateful cursor with rewritten path (1 resident + 3 off-heap).
				cursorTimes := []time.Duration{
					5 * time.Millisecond,
					45 * time.Minute,
					46 * time.Minute,
					47 * time.Minute,
				}
				for i, d := range cursorTimes {
					pool = append(pool, makeHTTPWindowMock(
						fmt.Sprintf("env-cur-%d", i+1),
						"GET",
						"http://api.internal/tenant-prod/counter",
						fmt.Sprintf(`{"step":%d}`, i+1),
						base.Add(d),
					))
				}

				uMM, wMM, win, disk := buildHTTPWindowTestPair(t, pool, base, base.Add(time.Second), 24<<10, true)
				if win.Stats().ResidentMocks >= win.Stats().TotalMocks {
					t.Fatalf("precondition failed: resident=%d total=%d", win.Stats().ResidentMocks, win.Stats().TotalMocks)
				}

				// 1a. Rewritten host (exact parity with window-off in both modes).
				hostHdrs := http.Header{"Host": {"replay.api.internal"}, "Accept": {"application/json"}}
				uOk, uStub, uPh, _, uErr := httpparser.MatchForWindowTest(rwCtx, "GET", "http://replay.api.internal/v1/host-only", hostHdrs, nil, uMM, uMM, nil, true, true)
				wOk, wStub, wPh, _, wErr := httpparser.MatchForWindowTest(rwCtx, "GET", "http://replay.api.internal/v1/host-only", hostHdrs, nil, wMM, wMM, nil, true, true)
				if uErr != nil || wErr != nil || uOk != wOk || mockName(uStub) != mockName(wStub) || uPh != wPh {
					t.Fatalf("host rewrite parity mismatch: unlim=(%v,%s,%q,%v) win=(%v,%s,%q,%v)", uOk, mockName(uStub), uPh, uErr, wOk, mockName(wStub), wPh, wErr)
				}
				if mode == "" && (!wOk || mockName(wStub) != "host-rewritten") {
					t.Fatalf("lax mode expected host-rewritten hit, got (%v,%s)", wOk, mockName(wStub))
				}
				if !integrations.WindowKindActive(wMM, models.HTTP) {
					t.Fatalf("HTTP window was pinned on rewritten-host call")
				}

				// 1b. Rewritten header on unchanged path (keyed hit in BOTH modes).
				hdrOnlyHdrs := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}, "X-Region": {"us-replay-1"}}
				uOk, uStub, _, _, uErr = httpparser.MatchForWindowTest(rwCtx, "GET", "http://api.internal/v1/hdr-only", hdrOnlyHdrs, nil, uMM, uMM, nil, true, true)
				wOk, wStub, _, _, wErr = httpparser.MatchForWindowTest(rwCtx, "GET", "http://api.internal/v1/hdr-only", hdrOnlyHdrs, nil, wMM, wMM, nil, true, true)
				if uErr != nil || wErr != nil || !uOk || !wOk || mockName(uStub) != "hdr-rewritten-keyed" || mockName(wStub) != "hdr-rewritten-keyed" {
					t.Fatalf("header-only rewrite mismatch: unlim=(%v,%s,%v) win=(%v,%s,%v)", uOk, mockName(uStub), uErr, wOk, mockName(wStub), wErr)
				}
				if !integrations.WindowKindActive(wMM, models.HTTP) {
					t.Fatalf("HTTP window was pinned on rewritten-header keyed hit")
				}

				// 2. Rewritten path prefix (keyed miss -> bounded off-heap stream).
				resBeforePath := win.Stats().ResidentMocks
				baseHdrs := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}}
				uOk, uStub, _, _, uErr = httpparser.MatchForWindowTest(rwCtx, "GET", "http://api.internal/tenant-replay/catalog", baseHdrs, nil, uMM, uMM, nil, true, true)
				wOk, wStub, _, _, wErr = httpparser.MatchForWindowTest(rwCtx, "GET", "http://api.internal/tenant-replay/catalog", baseHdrs, nil, wMM, wMM, nil, true, true)
				if uErr != nil || wErr != nil || !uOk || !wOk || mockName(uStub) != "path-rewritten" || mockName(wStub) != "path-rewritten" {
					t.Fatalf("path rewrite mismatch: unlim=(%v,%s,%v) win=(%v,%s,%v)", uOk, mockName(uStub), uErr, wOk, mockName(wStub), wErr)
				}
				if !integrations.WindowKindActive(wMM, models.HTTP) {
					t.Fatalf("HTTP window was pinned on rewritten-path call")
				}
				if delta := win.Stats().ResidentMocks - resBeforePath; delta > 2 {
					t.Fatalf("rewritten-path call admitted %d mocks, want <= 1 single winner", delta)
				}

				// 3. Rewritten header + JSON body.
				postHdrs := http.Header{
					"Host":         {"api.internal"},
					"Accept":       {"application/json"},
					"Content-Type": {"application/json"},
					"X-Region":     {"us-replay-1"},
				}
				liveBody := []byte(`{"env":"tenant-replay","id":7}`)
				uOk, uStub, _, _, uErr = httpparser.MatchForWindowTest(rwCtx, "POST", "http://api.internal/tenant-replay/items", postHdrs, liveBody, uMM, uMM, nil, true, true)
				wOk, wStub, _, _, wErr = httpparser.MatchForWindowTest(rwCtx, "POST", "http://api.internal/tenant-replay/items", postHdrs, liveBody, wMM, wMM, nil, true, true)
				if uErr != nil || wErr != nil || !uOk || !wOk || mockName(uStub) != "hdr-body-rewritten" || mockName(wStub) != "hdr-body-rewritten" {
					t.Fatalf("header+body rewrite mismatch: unlim=(%v,%s,%v) win=(%v,%s,%v)", uOk, mockName(uStub), uErr, wOk, mockName(wStub), wErr)
				}
				if !integrations.WindowKindActive(wMM, models.HTTP) {
					t.Fatalf("HTTP window was pinned on rewritten header+body call")
				}

				// 4. Stateful cursor across rewritten-path off-heap mocks (1,2,3,4,4).
				for step := 1; step <= 5; step++ {
					want := fmt.Sprintf("env-cur-%d", step)
					if step > 4 {
						want = "env-cur-4"
					}
					uOk, uStub, _, _, uErr = httpparser.MatchForWindowTest(rwCtx, "GET", "http://api.internal/tenant-replay/counter", baseHdrs, nil, uMM, uMM, nil, true, true)
					wOk, wStub, _, _, wErr = httpparser.MatchForWindowTest(rwCtx, "GET", "http://api.internal/tenant-replay/counter", baseHdrs, nil, wMM, wMM, nil, true, true)
					if uErr != nil || wErr != nil || !uOk || !wOk || mockName(uStub) != want || mockName(wStub) != want {
						t.Fatalf("envrewrite cursor step %d mismatch: unlim=(%v,%s,%v) win=(%v,%s,%v) want=%s", step, uOk, mockName(uStub), uErr, wOk, mockName(wStub), wErr, want)
					}
				}

				// 5. Genuine miss keeps HTTP window active and matches window-off phase.
				uOk, _, uPhase, _, uErr := httpparser.MatchForWindowTest(rwCtx, "GET", "http://api.internal/tenant-replay/never-existed", baseHdrs, nil, uMM, uMM, nil, true, true)
				wOk, _, wPhase, _, wErr := httpparser.MatchForWindowTest(rwCtx, "GET", "http://api.internal/tenant-replay/never-existed", baseHdrs, nil, wMM, wMM, nil, true, true)
				if uErr != nil || wErr != nil || uOk || wOk || uPhase != wPhase {
					t.Fatalf("envrewrite miss mismatch: unlim=(%v,%q,%v) win=(%v,%q,%v)", uOk, uPhase, uErr, wOk, wPhase, wErr)
				}
				if !integrations.WindowKindActive(wMM, models.HTTP) {
					t.Fatalf("HTTP window was pinned after envrewrite miss")
				}
				if disk.LoadAllCalls() != 0 {
					t.Fatalf("expected 0 LoadAllCalls, got %d", disk.LoadAllCalls())
				}
				if win.Stats().ResidentMocks >= win.Stats().TotalMocks {
					t.Fatalf("expected resident mocks bounded below total: resident=%d total=%d", win.Stats().ResidentMocks, win.Stats().TotalMocks)
				}
			})

			t.Run("TimestampFilteredFirstAndSortOrderAndLifetime", func(t *testing.T) {
				pool := make([]*models.Mock, 0, 130)
				for i := 0; i < 120; i++ {
					pool = append(pool, makeHTTPWindowMock(
						fmt.Sprintf("ts-pad-%03d", i),
						"GET",
						fmt.Sprintf("http://api.internal/ts-pad/%d", i),
						strings.Repeat("x", 1024),
						base.Add(15*time.Minute+time.Duration(i)*time.Millisecond),
					))
				}
				// Earlier unfiltered session mock vs later in-window per-test mock:
				// in timestamp mode, the in-window filtered-partition mock sorts
				// strictly ahead of the unfiltered session mock!
				sessEarly := makeHTTPWindowMock("ts-sess-early", "GET", "http://api.internal/tenant-prod/order-test", `{"which":"session"}`, base.Add(-30*time.Minute))
				sessEarly.TestModeInfo.Lifetime = models.LifetimeSession
				sessEarly.TestModeInfo.Consume = models.ConsumeReuse
				inWinLate := makeHTTPWindowMock("ts-inwin-pertest", "GET", "http://api.internal/tenant-prod/order-test", `{"which":"inwin"}`, base.Add(500*time.Millisecond))
				inWinLate.TestModeInfo.Lifetime = models.LifetimePerTest
				inWinLate.TestModeInfo.Consume = models.ConsumeReuse
				pool = append(pool, sessEarly, inWinLate)

				// Explicit pre-set SortOrder: later GlobalIdx with smaller SortOrder
				// must beat earlier GlobalIdx with larger SortOrder!
				sortLateHighIdx := makeHTTPWindowMock("sort-winner", "GET", "http://api.internal/tenant-prod/sort-check", `{"sort":1}`, base.Add(50*time.Minute))
				sortLateHighIdx.TestModeInfo.SortOrder = 5
				sortLateHighIdx.TestModeInfo.Consume = models.ConsumeReuse
				sortEarlyLowIdx := makeHTTPWindowMock("sort-loser", "GET", "http://api.internal/tenant-prod/sort-check", `{"sort":2}`, base.Add(20*time.Minute))
				sortEarlyLowIdx.TestModeInfo.SortOrder = 500
				sortEarlyLowIdx.TestModeInfo.Consume = models.ConsumeReuse
				pool = append(pool, sortEarlyLowIdx, sortLateHighIdx)

				uMM, wMM, win, disk := buildHTTPWindowTestPair(t, pool, base, base.Add(time.Second), 24<<10, false)
				baseHdrs := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}}

				// Call 1: in-window per-test mock beats earlier session mock and is consumed.
				uOk1, uStub1, _, _, uErr1 := httpparser.MatchForWindowTest(rwCtx, "GET", "http://api.internal/tenant-replay/order-test", baseHdrs, nil, uMM, uMM, nil, false, false)
				wOk1, wStub1, _, _, wErr1 := httpparser.MatchForWindowTest(rwCtx, "GET", "http://api.internal/tenant-replay/order-test", baseHdrs, nil, wMM, wMM, nil, false, false)
				if uErr1 != nil || wErr1 != nil || !uOk1 || !wOk1 || mockName(uStub1) != mockName(wStub1) || mockName(wStub1) != "ts-inwin-pertest" {
					t.Fatalf("timestamp filtered-first call 1 mismatch: unlim=(%v,%s,%v) win=(%v,%s,%v)", uOk1, mockName(uStub1), uErr1, wOk1, mockName(wStub1), wErr1)
				}

				// Call 2: per-test mock was consumed, so off-heap earlier session mock now serves!
				uOk2, uStub2, _, _, uErr2 := httpparser.MatchForWindowTest(rwCtx, "GET", "http://api.internal/tenant-replay/order-test", baseHdrs, nil, uMM, uMM, nil, false, false)
				wOk2, wStub2, _, _, wErr2 := httpparser.MatchForWindowTest(rwCtx, "GET", "http://api.internal/tenant-replay/order-test", baseHdrs, nil, wMM, wMM, nil, false, false)
				if uErr2 != nil || wErr2 != nil || !uOk2 || !wOk2 || mockName(uStub2) != mockName(wStub2) || mockName(wStub2) != "ts-sess-early" {
					t.Fatalf("timestamp filtered-first call 2 mismatch: unlim=(%v,%s,%v) win=(%v,%s,%v)", uOk2, mockName(uStub2), uErr2, wOk2, mockName(wStub2), wErr2)
				}

				// Explicit SortOrder check on off-heap rewritten-path mocks.
				uOkS, uStubS, _, _, uErrS := httpparser.MatchForWindowTest(rwCtx, "GET", "http://api.internal/tenant-replay/sort-check", baseHdrs, nil, uMM, uMM, nil, false, false)
				wOkS, wStubS, _, _, wErrS := httpparser.MatchForWindowTest(rwCtx, "GET", "http://api.internal/tenant-replay/sort-check", baseHdrs, nil, wMM, wMM, nil, false, false)
				if uErrS != nil || wErrS != nil || !uOkS || !wOkS || mockName(uStubS) != "sort-winner" || mockName(wStubS) != "sort-winner" {
					t.Fatalf("SortOrder mismatch: unlim=(%v,%s,%v) win=(%v,%s,%v)", uOkS, mockName(uStubS), uErrS, wOkS, mockName(wStubS), wErrS)
				}

				if !integrations.WindowKindActive(wMM, models.HTTP) {
					t.Fatalf("HTTP window pinned during timestamp/SortOrder envrewrite calls")
				}
				if disk.LoadAllCalls() != 0 || win.Stats().ResidentMocks >= win.Stats().TotalMocks {
					t.Fatalf("unexpected bulk load: loadAll=%d resident=%d/%d", disk.LoadAllCalls(), win.Stats().ResidentMocks, win.Stats().TotalMocks)
				}
			})

			t.Run("ZeroResidentHTTPAndVarsOnlyResident", func(t *testing.T) {
				pool := make([]*models.Mock, 0, 520)
				pool = append(pool, makeHTTPWindowMock("offheap-env-target", "GET", "http://api.internal/tenant-prod/zero-res", `{"hit":true}`, base))
				if mode == "1" {
					vm := makeHTTPWindowMock("pinned-var-only", "GET", "http://api.internal/v1/var-other", `{"v":1}`, base.Add(10*time.Minute))
					vm.Spec.Variables = models.MockVariables{"tok": {Recorded: "abc", Use: []string{"header.X-Token"}}}
					pool = append(pool, vm)
				}
				dnsStart := base.Add(10 * time.Minute)
				for i := 0; i < 500; i++ {
					pool = append(pool, &models.Mock{
						Version: models.GetVersion(),
						Name:    fmt.Sprintf("dns-env-%04d", i),
						Kind:    models.DNS,
						Spec: models.MockSpec{
							Metadata:         map[string]string{"type": "mocks"},
							DNSReq:           &models.DNSReq{Name: fmt.Sprintf("e-%d.internal.", i)},
							DNSResp:          &models.DNSResp{Rcode: 0},
							ReqTimestampMock: dnsStart.Add(time.Duration(i) * time.Millisecond),
							ResTimestampMock: dnsStart.Add(time.Duration(i)*time.Millisecond + time.Millisecond),
						},
						TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession, Consume: models.ConsumeReuse},
					})
				}
				uMM, wMM, win, disk := buildHTTPWindowTestPair(t, pool, dnsStart, dnsStart.Add(500*time.Millisecond), 32<<10, true)
				baseHdrs := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}}
				uOk, uStub, _, _, uErr := httpparser.MatchForWindowTest(rwCtx, "GET", "http://api.internal/tenant-replay/zero-res", baseHdrs, nil, uMM, uMM, nil, true, true)
				wOk, wStub, _, _, wErr := httpparser.MatchForWindowTest(rwCtx, "GET", "http://api.internal/tenant-replay/zero-res", baseHdrs, nil, wMM, wMM, nil, true, true)
				if uErr != nil || wErr != nil || !uOk || !wOk || mockName(uStub) != "offheap-env-target" || mockName(wStub) != "offheap-env-target" {
					t.Fatalf("zero/vars-only resident envrewrite mismatch: unlim=(%v,%s,%v) win=(%v,%s,%v)", uOk, mockName(uStub), uErr, wOk, mockName(wStub), wErr)
				}
				if !integrations.WindowKindActive(wMM, models.HTTP) || disk.LoadAllCalls() != 0 {
					t.Fatalf("expected active window and 0 loadAll: active=%v loadAll=%d resident=%d", integrations.WindowKindActive(wMM, models.HTTP), disk.LoadAllCalls(), win.Stats().ResidentMocks)
				}
			})

			t.Run("RefusedExpectWithEarlierOffHeapEnvRewriteAccepted", func(t *testing.T) {
				pool := make([]*models.Mock, 0, 100)
				for i := 0; i < 80; i++ {
					pool = append(pool, makeHTTPWindowMock(
						fmt.Sprintf("pad-expenv-%03d", i),
						"GET",
						fmt.Sprintf("http://api.internal/pad-expenv/%d", i),
						strings.Repeat("x", 1024),
						base.Add(15*time.Minute+time.Duration(i)*time.Millisecond),
					))
				}
				acc := makeHTTPWindowMock("acc-env-early", "POST", "http://api.internal/tenant-prod/upload", `{"ok":true}`, base.Add(time.Hour))
				acc.Spec.HTTPReq.Header["Expect"] = "100-continue"
				acc.Spec.HTTPReq.Header["Content-Length"] = "16"
				acc.Spec.HTTPReq.Body = "0123456789abcdef"
				pool = append(pool, acc)

				refused := makeHTTPWindowMock("ref-env-late", "POST", "http://api.internal/tenant-replay/upload", `{"err":"denied"}`, base.Add(time.Hour+10*time.Second))
				refused.Spec.Metadata[models.MetadataExpectContinueRefused] = "true"
				refused.Spec.HTTPReq.Header["Expect"] = "100-continue"
				refused.Spec.HTTPReq.Header["Content-Length"] = "16"
				refused.Spec.HTTPResp.StatusCode = http.StatusForbidden
				pool = append(pool, refused)

				uMM, wMM, win, disk := buildHTTPWindowTestPair(t, pool, base, base.Add(time.Millisecond), 16<<10, true)
				rCtx := httpparser.WithExpectContinueRefusedOnlyForWindowTest(rwCtx)
				hdrs := http.Header{
					"Host":           {"api.internal"},
					"Accept":         {"application/json"},
					"Expect":         {"100-continue"},
					"Content-Length": {"16"},
				}
				uOk, uStub, _, _, uErr := httpparser.MatchForWindowTest(rCtx, "POST", "http://api.internal/tenant-replay/upload", hdrs, nil, uMM, uMM, nil, false, false)
				wOk, wStub, _, _, wErr := httpparser.MatchForWindowTest(rCtx, "POST", "http://api.internal/tenant-replay/upload", hdrs, nil, wMM, wMM, nil, false, false)
				if uErr != nil || wErr != nil || uOk || wOk {
					t.Fatalf("expected earlier off-heap envrewrite accepted mock to preempt refusal: unlim=(%v,%s,%v) win=(%v,%s,%v)", uOk, mockName(uStub), uErr, wOk, mockName(wStub), wErr)
				}
				if !integrations.WindowKindActive(wMM, models.HTTP) || disk.LoadAllCalls() != 0 || win.Stats().ResidentMocks >= win.Stats().TotalMocks {
					t.Fatalf("expected active bounded window: active=%v loadAll=%d resident=%d/%d", integrations.WindowKindActive(wMM, models.HTTP), disk.LoadAllCalls(), win.Stats().ResidentMocks, win.Stats().TotalMocks)
				}
			})

			if mode == "" {
				t.Run("CrossChunkEnvBodyUniqueVsTieAndByteEqualBeatsEnvBody", func(t *testing.T) {
					// Put 2200 mocks (> chunkSize=2048) so env-body matches span chunks:
					// - Endpoint /tie has two env-body matches (chunk 1 and chunk 2)
					//   and a byte-equal match in chunk 2 -> byte-equal must win!
					// - Endpoint /unique has one env-body match in chunk 2 -> wins!
					pool := make([]*models.Mock, 0, 2220)
					for i := 0; i < 2200; i++ {
						pool = append(pool, makeHTTPWindowMock(
							fmt.Sprintf("cc-pad-%04d", i),
							"GET",
							fmt.Sprintf("http://api.internal/cc-pad/%d", i),
							`{"p":1}`,
							base.Add(time.Duration(i)*time.Millisecond),
						))
					}
					env1 := makeHTTPWindowMock("cc-env-1", "POST", "http://api.internal/tenant-prod/tie", `{"w":"env1"}`, base.Add(10*time.Millisecond))
					env1.Spec.HTTPReq.Header["Content-Type"] = "application/json"
					env1.Spec.HTTPReq.Body = `{"env":"tenant-prod","v":1}`
					exactLate := makeHTTPWindowMock("cc-exact-late", "POST", "http://api.internal/tenant-prod/tie", `{"w":"exact"}`, base.Add(2195*time.Millisecond))
					exactLate.Spec.HTTPReq.Header["Content-Type"] = "application/json"
					exactLate.Spec.HTTPReq.Body = `{"env":"tenant-replay","v":1}`
					pool = append(pool, env1, exactLate)

					uMM, wMM, win, disk := buildHTTPWindowTestPair(t, pool, base, base.Add(5*time.Millisecond), 32<<10, true)
					postHdrs := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}, "Content-Type": {"application/json"}}
					body := []byte(`{"env":"tenant-replay","v":1}`)
					uOk, uStub, _, _, uErr := httpparser.MatchForWindowTest(rwCtx, "POST", "http://api.internal/tenant-replay/tie", postHdrs, body, uMM, uMM, nil, false, false)
					wOk, wStub, _, _, wErr := httpparser.MatchForWindowTest(rwCtx, "POST", "http://api.internal/tenant-replay/tie", postHdrs, body, wMM, wMM, nil, false, false)
					if uErr != nil || wErr != nil || !uOk || !wOk || mockName(uStub) != "cc-exact-late" || mockName(wStub) != "cc-exact-late" {
						t.Fatalf("byte-equal in later chunk must beat earlier env-body match: unlim=(%v,%s,%v) win=(%v,%s,%v)", uOk, mockName(uStub), uErr, wOk, mockName(wStub), wErr)
					}
					if !integrations.WindowKindActive(wMM, models.HTTP) || disk.LoadAllCalls() != 0 || win.Stats().ResidentMocks >= 500 {
						t.Fatalf("expected active bounded window: active=%v loadAll=%d resident=%d", integrations.WindowKindActive(wMM, models.HTTP), disk.LoadAllCalls(), win.Stats().ResidentMocks)
					}
				})
			}
		})
	}
}

// TestHTTPWindow_ExpectContinueRefusedGiant_BoundedStream verifies that a
// refused Expect: 100-continue probe hitting a giant accepted cohort (>4096)
// streams off-heap earlier accepted candidates in bounded chunks without
// pinning models.HTTP resident, matching window-off for preemption, earlier
// refusal serving, and non-matching header discrimination.
func TestHTTPWindow_ExpectContinueRefusedGiant_BoundedStream(t *testing.T) {
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	mockName := func(m *models.Mock) string {
		if m == nil {
			return "<nil>"
		}
		return m.Name
	}

	for _, mode := range []string{"", "1"} {
		t.Run("PROVEN="+mode, func(t *testing.T) {
			t.Setenv(provenswitch.Env, mode)

			t.Run("EarlierGiantAcceptedPreemptsWithoutPin", func(t *testing.T) {
				pool := make([]*models.Mock, 0, 4281)
				for i := 0; i < 80; i++ {
					pool = append(pool, makeHTTPWindowMock(fmt.Sprintf("pad-g1-%03d", i), "GET", fmt.Sprintf("http://api.internal/pad-g1/%d", i), strings.Repeat("x", 1024), base.Add(time.Duration(i)*time.Millisecond)))
				}
				for i := 0; i < 4200; i++ {
					m := makeHTTPWindowMock(fmt.Sprintf("acc-g1-%05d", i), "POST", "http://api.internal/upload/giant-stream", `{"ok":true}`, base.Add(time.Hour+time.Duration(i+1)*time.Millisecond))
					m.Spec.HTTPReq.Header["Expect"] = "100-continue"
					m.Spec.HTTPReq.Header["Content-Length"] = "16"
					m.Spec.HTTPReq.Body = "0123456789abcdef"
					pool = append(pool, m)
				}
				refused := makeHTTPWindowMock("ref-g1-late", "POST", "http://api.internal/upload/giant-stream", `{"err":"denied"}`, base.Add(time.Hour+10*time.Second))
				refused.Spec.Metadata[models.MetadataExpectContinueRefused] = "true"
				refused.Spec.HTTPReq.Header["Expect"] = "100-continue"
				refused.Spec.HTTPReq.Header["Content-Length"] = "16"
				refused.Spec.HTTPResp.StatusCode = http.StatusForbidden
				pool = append(pool, refused)

				uMM, wMM, win, disk := buildHTTPWindowTestPair(t, pool, base, base.Add(time.Millisecond), 64<<10, true)
				rCtx := httpparser.WithExpectContinueRefusedOnlyForWindowTest(context.Background())
				hdrs := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}, "Expect": {"100-continue"}, "Content-Length": {"16"}}

				uOk, uStub, _, _, uErr := httpparser.MatchForWindowTest(rCtx, "POST", "http://api.internal/upload/giant-stream", hdrs, nil, uMM, uMM, nil, false, false)
				wOk, wStub, _, _, wErr := httpparser.MatchForWindowTest(rCtx, "POST", "http://api.internal/upload/giant-stream", hdrs, nil, wMM, wMM, nil, false, false)
				if uErr != nil || wErr != nil || uOk || wOk {
					t.Fatalf("expected preemption in both arms: unlim=(%v,%s,%v) win=(%v,%s,%v)", uOk, mockName(uStub), uErr, wOk, mockName(wStub), wErr)
				}
				if !integrations.WindowKindActive(wMM, models.HTTP) {
					t.Fatalf("HTTP window must stay active (not pinned) on giant Expect refusal")
				}
				if disk.LoadAllCalls() != 0 || win.Stats().ResidentMocks >= 500 {
					t.Fatalf("expected bounded resident count (<500) and loadAll=0, got resident=%d loadAll=%d", win.Stats().ResidentMocks, disk.LoadAllCalls())
				}
			})

			t.Run("EarlyRefusalBeforeGiantAcceptedServesWithoutPin", func(t *testing.T) {
				pool := make([]*models.Mock, 0, 4281)
				for i := 0; i < 80; i++ {
					pool = append(pool, makeHTTPWindowMock(fmt.Sprintf("pad-g2-%03d", i), "GET", fmt.Sprintf("http://api.internal/pad-g2/%d", i), strings.Repeat("x", 1024), base.Add(time.Duration(i)*time.Millisecond)))
				}
				refused := makeHTTPWindowMock("ref-g2-early", "POST", "http://api.internal/upload/giant-early", `{"err":"denied"}`, base.Add(time.Hour))
				refused.Spec.Metadata[models.MetadataExpectContinueRefused] = "true"
				refused.Spec.HTTPReq.Header["Expect"] = "100-continue"
				refused.Spec.HTTPReq.Header["Content-Length"] = "16"
				refused.Spec.HTTPResp.StatusCode = http.StatusForbidden
				pool = append(pool, refused)
				for i := 0; i < 4200; i++ {
					m := makeHTTPWindowMock(fmt.Sprintf("acc-g2-%05d", i), "POST", "http://api.internal/upload/giant-early", `{"ok":true}`, base.Add(time.Hour+time.Duration(i+1)*time.Millisecond))
					m.Spec.HTTPReq.Header["Expect"] = "100-continue"
					m.Spec.HTTPReq.Header["Content-Length"] = "16"
					m.Spec.HTTPReq.Body = "0123456789abcdef"
					pool = append(pool, m)
				}

				uMM, wMM, win, disk := buildHTTPWindowTestPair(t, pool, base, base.Add(time.Millisecond), 64<<10, true)
				rCtx := httpparser.WithExpectContinueRefusedOnlyForWindowTest(context.Background())
				hdrs := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}, "Expect": {"100-continue"}, "Content-Length": {"16"}}

				uOk, uStub, _, _, uErr := httpparser.MatchForWindowTest(rCtx, "POST", "http://api.internal/upload/giant-early", hdrs, nil, uMM, uMM, nil, false, false)
				wOk, wStub, _, _, wErr := httpparser.MatchForWindowTest(rCtx, "POST", "http://api.internal/upload/giant-early", hdrs, nil, wMM, wMM, nil, false, false)
				if uErr != nil || wErr != nil || !uOk || !wOk || mockName(uStub) != "ref-g2-early" || mockName(wStub) != "ref-g2-early" {
					t.Fatalf("expected ref-g2-early served in both arms: unlim=(%v,%s,%v) win=(%v,%s,%v)", uOk, mockName(uStub), uErr, wOk, mockName(wStub), wErr)
				}
				if !integrations.WindowKindActive(wMM, models.HTTP) || disk.LoadAllCalls() != 0 || win.Stats().ResidentMocks >= 500 {
					t.Fatalf("expected active bounded window: active=%v loadAll=%d resident=%d", integrations.WindowKindActive(wMM, models.HTTP), disk.LoadAllCalls(), win.Stats().ResidentMocks)
				}
			})

			t.Run("EarlierGiantDifferentHeaderDoesNotPreempt", func(t *testing.T) {
				pool := make([]*models.Mock, 0, 4281)
				for i := 0; i < 80; i++ {
					pool = append(pool, makeHTTPWindowMock(fmt.Sprintf("pad-g3-%03d", i), "GET", fmt.Sprintf("http://api.internal/pad-g3/%d", i), strings.Repeat("x", 1024), base.Add(time.Duration(i)*time.Millisecond)))
				}
				for i := 0; i < 4200; i++ {
					m := makeHTTPWindowMock(fmt.Sprintf("acc-g3-%05d", i), "POST", "http://api.internal/upload/giant-hdr", `{"ok":true}`, base.Add(time.Hour+time.Duration(i+1)*time.Millisecond))
					m.Spec.HTTPReq.Header["Expect"] = "100-continue"
					m.Spec.HTTPReq.Header["Content-Length"] = "16"
					m.Spec.HTTPReq.Header["X-Key"] = "other"
					m.Spec.HTTPReq.Body = "0123456789abcdef"
					pool = append(pool, m)
				}
				refused := makeHTTPWindowMock("ref-g3-target", "POST", "http://api.internal/upload/giant-hdr", `{"err":"denied"}`, base.Add(time.Hour+10*time.Second))
				refused.Spec.Metadata[models.MetadataExpectContinueRefused] = "true"
				refused.Spec.HTTPReq.Header["Expect"] = "100-continue"
				refused.Spec.HTTPReq.Header["Content-Length"] = "16"
				refused.Spec.HTTPReq.Header["X-Key"] = "target"
				refused.Spec.HTTPResp.StatusCode = http.StatusForbidden
				pool = append(pool, refused)

				uMM, wMM, win, disk := buildHTTPWindowTestPair(t, pool, base, base.Add(time.Millisecond), 64<<10, true)
				rCtx := httpparser.WithExpectContinueRefusedOnlyForWindowTest(context.Background())
				hdrs := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}, "Expect": {"100-continue"}, "Content-Length": {"16"}, "X-Key": {"target"}}

				uOk, uStub, _, _, uErr := httpparser.MatchForWindowTest(rCtx, "POST", "http://api.internal/upload/giant-hdr", hdrs, nil, uMM, uMM, nil, false, false)
				wOk, wStub, _, _, wErr := httpparser.MatchForWindowTest(rCtx, "POST", "http://api.internal/upload/giant-hdr", hdrs, nil, wMM, wMM, nil, false, false)
				if uErr != nil || wErr != nil || !uOk || !wOk || mockName(uStub) != "ref-g3-target" || mockName(wStub) != "ref-g3-target" {
					t.Fatalf("expected ref-g3-target served in both arms: unlim=(%v,%s,%v) win=(%v,%s,%v)", uOk, mockName(uStub), uErr, wOk, mockName(wStub), wErr)
				}
				if !integrations.WindowKindActive(wMM, models.HTTP) || disk.LoadAllCalls() != 0 || win.Stats().ResidentMocks >= 500 {
					t.Fatalf("expected active bounded window: active=%v loadAll=%d resident=%d", integrations.WindowKindActive(wMM, models.HTTP), disk.LoadAllCalls(), win.Stats().ResidentMocks)
				}
			})
		})
	}
}

// TestHTTPWindow_OneMillion_EnvRewrite_FitsBudget verifies that active env
// rewrites (both rewritten-host keyed hits and rewritten-path keyed misses)
// keep HTTP Pass-2 windowing active with zero LoadAll calls and bounded memory
// on a 1M-mock HTTP pool under MemoryMax=1200M. Defaults to 5,000 mocks in CI
// and scales to 1,000,000 when KEPLOY_PASS2_HTTP_1M=1000000 is set.
func TestHTTPWindow_OneMillion_EnvRewrite_FitsBudget(t *testing.T) {
	t.Cleanup(func() { envrewrite.Register(nil, nil) })
	envrewrite.Register(streamEnvRewriteMatcher{}, nil)

	n := 5000
	if raw := os.Getenv("KEPLOY_PASS2_HTTP_1M"); raw != "" {
		if _, err := fmt.Sscanf(raw, "%d", &n); err != nil || n < 100 {
			t.Fatalf("invalid KEPLOY_PASS2_HTTP_1M=%q", raw)
		}
	}

	budget := int64(256 << 10)
	indexBudget := int64(8 << 20)
	if n >= 100000 {
		budget = 64 << 20
		indexBudget = 96 << 20
	}

	var peakHeap atomic.Uint64
	stop := make(chan struct{})
	go func() {
		var ms runtime.MemStats
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
			runtime.ReadMemStats(&ms)
			if ms.HeapInuse > peakHeap.Load() {
				peakHeap.Store(ms.HeapInuse)
			}
		}
	}()
	defer close(stop)

	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 32<<20)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(indexBudget)
	disk.SetSortByReqTime()
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	t0 := time.Now()
	const payload = `{"status":"ok","data":"payload-0123456789abcdef0123456789abcdef0123456789abcdef"}`
	for i := 0; i < n-3; i++ {
		m := makeHTTPWindowMock(
			fmt.Sprintf("http-%07d", i),
			"GET",
			fmt.Sprintf("http://api.internal/v1/item/%d", i%100000),
			payload,
			base.Add(time.Duration(i)*time.Microsecond),
		)
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add(%d): %v", i, err)
		}
	}
	hdrHit := makeHTTPWindowMock(
		"env-hdr-hit",
		"GET",
		"http://api.internal/v1/env-hdr-hit",
		`{"kind":"hdr-hit"}`,
		base.Add(time.Duration(n-3)*time.Microsecond),
	)
	hdrHit.Spec.HTTPReq.Header["X-Region"] = "us-prod-1"
	if err := disk.Add(hdrHit); err != nil {
		t.Fatalf("disk.Add(hdrHit): %v", err)
	}
	hostHit := makeHTTPWindowMock(
		"env-host-hit",
		"GET",
		"http://prod.api.internal/v1/env-host-hit",
		`{"kind":"host-hit"}`,
		base.Add(time.Duration(n-2)*time.Microsecond),
	)
	hostHit.Spec.HTTPReq.Header["Host"] = "prod.api.internal"
	if err := disk.Add(hostHit); err != nil {
		t.Fatalf("disk.Add(hostHit): %v", err)
	}
	pathMiss := makeHTTPWindowMock(
		"env-path-miss",
		"GET",
		"http://api.internal/tenant-prod/env-path-miss",
		`{"kind":"path-miss"}`,
		base.Add(time.Duration(n-1)*time.Microsecond),
	)
	if err := disk.Add(pathMiss); err != nil {
		t.Fatalf("disk.Add(pathMiss): %v", err)
	}
	disk.Finalize()
	t.Logf("HTTP1M ingest n=%d took=%v indexRAM=%.1fMiB segmented=%v peakHeap=%.1fMiB",
		n, time.Since(t0), float64(disk.IndexBytes())/(1<<20), disk.IndexSegmented(), float64(peakHeap.Load())/(1<<20))

	rwCtx := models.WithEnvRewrites(context.Background(), []models.EnvRewrite{
		{Key: "HOST_ENV", Recorded: "prod.api.internal", Replayed: "replay.api.internal"},
		{Key: "TENANT_ENV", Recorded: "tenant-prod", Replayed: "tenant-replay"},
		{Key: "REGION_ENV", Recorded: "us-prod-1", Replayed: "us-replay-1"},
	})
	hdrHitHdrs := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}, "X-Region": {"us-replay-1"}}
	hostHdrs := http.Header{"Host": {"replay.api.internal"}, "Accept": {"application/json"}}
	pathHdrs := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}}

	for _, mode := range []string{"", "1"} {
		t.Run("PROVEN="+mode, func(t *testing.T) {
			t.Setenv(provenswitch.Env, mode)

			win, err := proxy.NewUnfilteredWindow(disk, budget, nil, zap.NewNop())
			if err != nil {
				t.Fatalf("NewUnfilteredWindow: %v", err)
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			mm.SetUnfilteredWindow(win)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
			mm.SetFilteredMocksWithMappingWindow(nil, nil, base, base.Add(time.Millisecond))

			resBefore := win.Stats().ResidentMocks

			// 1. Rewritten-header keyed hit (path unchanged -> O(1) cohort hit in both modes).
			tHit := time.Now()
			okH, stubH, _, _, errH := httpparser.MatchForWindowTest(rwCtx, "GET", "http://api.internal/v1/env-hdr-hit", hdrHitHdrs, nil, mm, mm, nil, false, false)
			hitDur := time.Since(tHit)
			if errH != nil || !okH || stubH == nil || stubH.Name != "env-hdr-hit" {
				t.Fatalf("rewritten-header hit failed: ok=%v stub=%v err=%v", okH, stubH, errH)
			}
			if !integrations.WindowKindActive(mm, models.HTTP) {
				t.Fatalf("HTTP window was pinned on rewritten-header call (mode=%q)", mode)
			}
			if mode == "" {
				okHost, stubHost, _, _, errHost := httpparser.MatchForWindowTest(rwCtx, "GET", "http://replay.api.internal/v1/env-host-hit", hostHdrs, nil, mm, mm, nil, false, false)
				if errHost != nil || !okHost || stubHost == nil || stubHost.Name != "env-host-hit" {
					t.Fatalf("rewritten-host hit failed: ok=%v stub=%v err=%v", okHost, stubHost, errHost)
				}
			}
			resAfterHit := win.Stats().ResidentMocks

			// 2. Rewritten-path keyed miss -> bounded off-heap kind streaming.
			tMiss := time.Now()
			okP, stubP, _, _, errP := httpparser.MatchForWindowTest(rwCtx, "GET", "http://api.internal/tenant-replay/env-path-miss", pathHdrs, nil, mm, mm, nil, false, false)
			missDur := time.Since(tMiss)
			if errP != nil || !okP || stubP == nil || stubP.Name != "env-path-miss" {
				t.Fatalf("rewritten-path stream failed: ok=%v stub=%v err=%v", okP, stubP, errP)
			}
			if !integrations.WindowKindActive(mm, models.HTTP) {
				t.Fatalf("HTTP window was pinned on rewritten-path call (mode=%q)", mode)
			}
			resAfterPath := win.Stats().ResidentMocks
			if delta := resAfterPath - resBefore; delta > 10 {
				t.Fatalf("envrewrite calls admitted %d mocks (before=%d afterHit=%d afterPath=%d), want <= 3 winners", delta, resBefore, resAfterHit, resAfterPath)
			}
			if disk.LoadAllCalls() != 0 {
				t.Fatalf("expected loadAll=0, got %d", disk.LoadAllCalls())
			}

			rssAnonMiB, vmHWMMiB := readProcSelfMemMiBHTTP()
			t.Logf("HTTP1M mode=%q n=%d hitDur=%v pathStreamDur=%v resident=%d/%d (before=%d afterHit=%d) peakHeap=%.1fMiB rssAnon=%.1fMiB vmHWM=%.1fMiB loadAll=%d windowActive=%v",
				mode, n, hitDur, missDur, resAfterPath, n, resBefore, resAfterHit,
				float64(peakHeap.Load())/(1<<20), rssAnonMiB, vmHWMMiB, disk.LoadAllCalls(), integrations.WindowKindActive(mm, models.HTTP))
			if n >= 1000000 && vmHWMMiB > 1050 {
				t.Fatalf("1M HTTP envrewrite VmHWM %.1f MiB exceeded 1050 MiB bar", vmHWMMiB)
			}
		})
	}
}
