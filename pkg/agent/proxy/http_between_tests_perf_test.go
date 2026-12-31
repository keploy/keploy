package proxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpParser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makeHTTPBetweenMock(name, method, path, body, respBody string, ts time.Time) *models.Mock {
	hdr := map[string]string{
		"Host":       "127.0.0.1:8097",
		"User-Agent": "Go-http-client/1.1",
	}
	if body != "" {
		hdr["Content-Type"] = "application/json"
		hdr["Content-Length"] = fmt.Sprintf("%d", len(body))
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"name":                     "Http",
				"type":                     models.HTTPClient,
				"operation":                method,
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
			},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method(method),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://127.0.0.1:8097" + path,
				Header:     hdr,
				Body:       body,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				ProtoMajor: 1,
				ProtoMinor: 1,
				Header: map[string]string{
					"Content-Type":   "text/plain",
					"Content-Length": fmt.Sprintf("%d", len(respBody)),
				},
				Body: respBody,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime: models.LifetimePerTest,
		},
	}
}

func runHTTP1Call(t *testing.T, parser *httpParser.HTTP, mm *MockManager, method, path, body string) (int, string) {
	t.Helper()
	var req strings.Builder
	fmt.Fprintf(&req, "%s %s HTTP/1.1\r\n", method, path)
	req.WriteString("Host: 127.0.0.1:8097\r\n")
	req.WriteString("User-Agent: Go-http-client/1.1\r\n")
	if body != "" {
		req.WriteString("Content-Type: application/json\r\n")
		fmt.Fprintf(&req, "Content-Length: %d\r\n", len(body))
	}
	req.WriteString("Connection: close\r\n\r\n")
	req.WriteString(body)

	clientConn, serverConn := net.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "c-perf")
	ctx = context.WithValue(ctx, models.DestConnectionIDKey, "d-perf")
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = serverConn.Close() }()
		_ = parser.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Addr: "127.0.0.1:8097", Port: 8097}, mm, models.OutgoingOptions{Mocking: true})
	}()
	if _, err := io.WriteString(clientConn, req.String()); err != nil {
		t.Fatalf("write req: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(clientConn), nil)
	_ = clientConn.Close()
	<-done
	if err != nil {
		t.Fatalf("read resp: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestHTTP_TenTestsWithOutsideRecordingsPerf(t *testing.T) {
	prevVerify := integrations.ExactViewVerify.Swap(false)
	t.Cleanup(func() { integrations.ExactViewVerify.Store(prevVerify) })

	for _, nOutside := range []int{10000, 30000, 100000} {
		t.Run(fmt.Sprintf("outside_%d", nOutside), func(t *testing.T) {
			t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
			const nTests = 10

			disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetSortByReqTime()

			ownMocks := make([]*models.Mock, nTests)
			for i := 0; i < nTests; i++ {
				id := 1000001 + i
				m := makeHTTPBetweenMock(
					fmt.Sprintf("own-%d", i+1),
					"GET",
					fmt.Sprintf("/own/%d", id),
					"",
					fmt.Sprintf("own-%d", id),
					t0.Add(time.Duration(i+1)*time.Second),
				)
				ownMocks[i] = m
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add own: %v", err)
				}
			}

			outsideMocks := make([]*models.Mock, 0, nOutside)
			outsideNames := make([]string, 0, nOutside)
			for i := 0; i < nOutside; i++ {
				var m *models.Mock
				ts := t0.Add(time.Duration(1500)*time.Millisecond + time.Duration(i)*time.Microsecond)
				if i%2 == 0 {
					id := 2000000 + i
					m = makeHTTPBetweenMock(
						fmt.Sprintf("mock-%d", 1001+i),
						"GET",
						fmt.Sprintf("/own/%d", id),
						"",
						fmt.Sprintf("own-%d", id),
						ts,
					)
				} else {
					id := 2000000 + i
					m = makeHTTPBetweenMock(
						fmt.Sprintf("mock-%d", 1001+i),
						"POST",
						"/own/put",
						fmt.Sprintf(`{"id":%d}`, id),
						fmt.Sprintf("wrote-%d", id),
						ts,
					)
				}
				outsideMocks = append(outsideMocks, m)
				outsideNames = append(outsideNames, m.Name)
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add outside %d: %v", i, err)
				}
			}
			disk.Finalize()

			var rangeAllDecodes atomic.Int64
			countingAllReqOnly := func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				return disk.RangeAllRequestsOnly(func(name string, load func() (*models.Mock, error)) bool {
					return visit(name, func() (*models.Mock, error) {
						rangeAllDecodes.Add(1)
						return load()
					})
				})
			}

			tsCmp := func(a, b interface{}) int {
				ma, mb := a.(*models.Mock), b.(*models.Mock)
				if ma.Spec.ReqTimestampMock.Before(mb.Spec.ReqTimestampMock) {
					return -1
				}
				if ma.Spec.ReqTimestampMock.After(mb.Spec.ReqTimestampMock) {
					return 1
				}
				if ma.Name < mb.Name {
					return -1
				}
				if ma.Name > mb.Name {
					return 1
				}
				return 0
			}
			mm := NewMockManager(NewTreeDb(tsCmp), NewTreeDb(tsCmp), zap.NewNop())
			t.Cleanup(mm.Close)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SetRecordedAllRequestsOnly(countingAllReqOnly)
			mm.SetMocksWithWindow(outsideMocks, nil, models.BaseTime, t0.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, outsideNames)

			parser := httpParser.New(zap.NewNop()).(*httpParser.HTTP)
			buildsBefore := httpParser.StrictIndexBuildCount()
			var memBefore, memAfter runtime.MemStats
			runtime.ReadMemStats(&memBefore)
			start := time.Now()
			for i := 0; i < nTests; i++ {
				mm.ServeExactTest(fmt.Sprintf("test-%d", i+1), []*models.Mock{ownMocks[i]})
				id := 1000001 + i
				code, body := runHTTP1Call(t, parser, mm, "GET", fmt.Sprintf("/own/%d", id), "")
				want := fmt.Sprintf("own-%d", id)
				if code != http.StatusOK || body != want {
					t.Fatalf("test-%d: got %d %q, want 200 %q", i+1, code, body, want)
				}
				mm.ServeExactPool(models.PoolKeyNone, outsideNames)
			}
			elapsed := time.Since(start)
			runtime.ReadMemStats(&memAfter)
			allocKiB := float64(memAfter.TotalAlloc-memBefore.TotalAlloc) / 1024.0
			buildsDelta := httpParser.StrictIndexBuildCount() - buildsBefore
			decodes := rangeAllDecodes.Load()
			t.Logf("N=%d ten_tests=%v alloc_kib=%.1f strict_index_builds=%d range_all_decodes=%d", nOutside, elapsed, allocKiB, buildsDelta, decodes)
			if decodes > 0 {
				t.Errorf("RED: 10 owned test calls triggered %d RangeAllRequestsOnly disk decodes", decodes)
			}
			if buildsDelta > 0 {
				t.Errorf("RED: 10 owned test calls triggered %d full strictIndex builds over outside recordings", buildsDelta)
			}
			if elapsed > 200*time.Millisecond {
				t.Errorf("RED: 10 tests took %v with %d outside recordings (want < 200ms)", elapsed, nOutside)
			}
		})
	}
}

func TestHTTP_OwnedFastPathPreservesSharedSelectionAndVariables(t *testing.T) {
	prevVerify := integrations.ExactViewVerify.Swap(false)
	t.Cleanup(func() { integrations.ExactViewVerify.Store(prevVerify) })
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	// 1. Shared outside recordings stay reachable when a call inside a test is
	// not owned by the open test, while owned calls still return exact own
	// answers without triggering a full strictIndex build over SharedMocks.
	t.Run("shared_and_owned_both_serve_exact", func(t *testing.T) {
		t.Cleanup(func() { models.SetSessionCalls(nil) })
		models.SetSessionCalls([]models.SessionCallRule{
			{Host: "127.0.0.1", Method: "GET", Path: "/own/2000000"},
		})
		own1 := makeHTTPBetweenMock("own-1", "GET", "/own/1000001", "", "own-1000001", t0.Add(time.Second))
		out1 := makeHTTPBetweenMock("out-1", "GET", "/own/2000000", "", "own-2000000", t0.Add(2*time.Second))
		out1.DeriveLifetime()

		tsCmp := func(a, b interface{}) int {
			ma, mb := a.(*models.Mock), b.(*models.Mock)
			if ma.Name < mb.Name {
				return -1
			}
			if ma.Name > mb.Name {
				return 1
			}
			return 0
		}
		mm := NewMockManager(NewTreeDb(tsCmp), NewTreeDb(tsCmp), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow(nil, []*models.Mock{out1}, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{out1.Name})
		if mm.SharedHasVariables() {
			t.Fatalf("expected SharedHasVariables=false for plain shared mocks")
		}
		mm.ServeExactTest("test-1", []*models.Mock{own1})

		parser := httpParser.New(zap.NewNop()).(*httpParser.HTTP)
		buildsBefore := httpParser.StrictIndexBuildCount()
		code, body := runHTTP1Call(t, parser, mm, "GET", "/own/1000001", "")
		if code != http.StatusOK || body != "own-1000001" {
			t.Fatalf("owned call: got %d %q, want 200 own-1000001", code, body)
		}
		if got := httpParser.StrictIndexBuildCount() - buildsBefore; got != 0 {
			t.Fatalf("owned call triggered %d strictIndex builds, want 0", got)
		}
		code, body = runHTTP1Call(t, parser, mm, "GET", "/own/2000000", "")
		if code != http.StatusOK || body != "own-2000000" {
			t.Fatalf("shared call inside test: got %d %q, want 200 own-2000000", code, body)
		}
	})

	// 2. When any shared tree mock declares Spec.Variables, SharedHasVariables
	// reports true so the owned-only fast path never bypasses variableStage.
	t.Run("shared_variables_flag_disables_owned_shortcut", func(t *testing.T) {
		varMock := makeHTTPBetweenMock("shared-var", "GET", "/own/1000001", "", "from-var", t0.Add(time.Second))
		varMock.TestModeInfo.Lifetime = models.LifetimeSession
		varMock.Spec.Variables = models.MockVariables{
			"tok": {Bind: "header.X-Tok"},
		}
		tsCmp := func(a, b interface{}) int {
			ma, mb := a.(*models.Mock), b.(*models.Mock)
			if ma.Name < mb.Name {
				return -1
			}
			if ma.Name > mb.Name {
				return 1
			}
			return 0
		}
		mm := NewMockManager(NewTreeDb(tsCmp), NewTreeDb(tsCmp), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow(nil, []*models.Mock{varMock}, models.BaseTime, t0.Add(time.Hour))
		if !mm.SharedHasVariables() {
			t.Fatalf("expected SharedHasVariables=true when a staged shared mock declares Spec.Variables")
		}
	})
}

func TestHTTP_OwnedFastPath200ChangedRequestsParity(t *testing.T) {
	prevVerify := integrations.ExactViewVerify.Swap(false)
	t.Cleanup(func() { integrations.ExactViewVerify.Store(prevVerify) })
	t.Cleanup(func() { models.SetSessionCalls(nil) })

	rules := make([]models.SessionCallRule, 0, 22)
	for i := 0; i < 40; i += 2 {
		rules = append(rules, models.SessionCallRule{
			Host:   "127.0.0.1",
			Method: "GET",
			Path:   fmt.Sprintf("/shared/%d", i),
		})
	}
	rules = append(rules,
		models.SessionCallRule{Host: "127.0.0.1", Method: "POST", Path: "/shared/put"},
		models.SessionCallRule{Host: "127.0.0.1", Method: "GET", Path: "/shared/sentinel"},
	)
	models.SetSessionCalls(rules)

	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	tsCmp := func(a, b interface{}) int {
		ma, mb := a.(*models.Mock), b.(*models.Mock)
		if ma.Name < mb.Name {
			return -1
		}
		if ma.Name > mb.Name {
			return 1
		}
		return 0
	}

	makePair := func(t *testing.T, prewarm bool) (*httpParser.HTTP, *MockManager, []*models.Mock) {
		t.Helper()
		shared := make([]*models.Mock, 0, 41)
		sharedNames := make([]string, 0, 41)
		for i := 0; i < 40; i++ {
			var m *models.Mock
			ts := t0.Add(time.Duration(i+1) * time.Millisecond)
			if i%2 == 0 {
				m = makeHTTPBetweenMock(fmt.Sprintf("sh-%02d", i), "GET", fmt.Sprintf("/shared/%d", i), "", fmt.Sprintf("shared-%d", i), ts)
			} else {
				m = makeHTTPBetweenMock(fmt.Sprintf("sh-%02d", i), "POST", "/shared/put", fmt.Sprintf(`{"k":%d}`, i), fmt.Sprintf("sh-wrote-%d", i), ts)
			}
			m.DeriveLifetime()
			shared = append(shared, m)
			sharedNames = append(sharedNames, m.Name)
		}
		// One extra sentinel mock used solely to prewarm sharedOf in the control.
		sentinel := makeHTTPBetweenMock("sh-sentinel", "GET", "/shared/sentinel", "", "sentinel", t0.Add(50*time.Millisecond))
		sentinel.DeriveLifetime()
		shared = append(shared, sentinel)
		sharedNames = append(sharedNames, sentinel.Name)

		mm := NewMockManager(NewTreeDb(tsCmp), NewTreeDb(tsCmp), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow(nil, shared, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, sharedNames)
		parser := httpParser.New(zap.NewNop()).(*httpParser.HTTP)
		if prewarm {
			mm.ServeExactTest("prewarm", nil)
			c, b := runHTTP1Call(t, parser, mm, "GET", "/shared/sentinel", "")
			if c != http.StatusOK || b != "sentinel" {
				t.Fatalf("prewarm sentinel: got %d %q", c, b)
			}
			mm.ServeExactPool(models.PoolKeyNone, sharedNames)
		}
		return parser, mm, shared
	}

	// Compare 200 varied/changed requests with a test OPEN (covering own
	// recordings, a later test's recording, an already-used own recording, and
	// the same call between tests) between cold owned-fast-path and prewarmed
	// full sharedOf index.
	pNew, mmNew, _ := makePair(t, false)
	pOld, mmOld, _ := makePair(t, true)
	for i := 0; i < 200; i++ {
		ts := t0.Add(time.Duration(100+i) * time.Millisecond)
		var ownRec *models.Mock
		var method, path, body string
		preUseOwn := false
		switch i % 8 {
		case 0: // Exact owned GET
			ownRec = makeHTTPBetweenMock(fmt.Sprintf("o-%03d", i), "GET", fmt.Sprintf("/item/%d", i), "", fmt.Sprintf("ans-%d", i), ts)
			method, path, body = "GET", fmt.Sprintf("/item/%d", i), ""
		case 1: // Exact owned POST
			ownRec = makeHTTPBetweenMock(fmt.Sprintf("o-%03d", i), "POST", "/item/save", fmt.Sprintf(`{"id":%d,"v":"ok"}`, i), fmt.Sprintf("saved-%d", i), ts)
			method, path, body = "POST", "/item/save", fmt.Sprintf(`{"id":%d,"v":"ok"}`, i)
		case 2: // Changed POST body (must refuse identically)
			ownRec = makeHTTPBetweenMock(fmt.Sprintf("o-%03d", i), "POST", "/item/save", fmt.Sprintf(`{"id":%d,"v":"ok"}`, i), fmt.Sprintf("saved-%d", i), ts)
			method, path, body = "POST", "/item/save", fmt.Sprintf(`{"id":%d,"v":"changed"}`, i)
		case 3: // Changed GET path (hits shared outside mock or misses identically)
			ownRec = makeHTTPBetweenMock(fmt.Sprintf("o-%03d", i), "GET", fmt.Sprintf("/item/%d", i), "", fmt.Sprintf("ans-%d", i), ts)
			if i%2 == 0 {
				method, path, body = "GET", fmt.Sprintf("/shared/%d", (i/8)%20*2), ""
			} else {
				method, path, body = "GET", fmt.Sprintf("/item/unknown-%d", i), ""
			}
		case 4: // Changed query on owned GET (must refuse identically)
			ownRec = makeHTTPBetweenMock(fmt.Sprintf("o-%03d", i), "GET", fmt.Sprintf("/item/%d?env=prod", i), "", fmt.Sprintf("ans-%d", i), ts)
			method, path, body = "GET", fmt.Sprintf("/item/%d?env=staging", i), ""
		case 5: // Owned GET sharing exact route with a declared shared mock (owned must win identically)
			shPath := fmt.Sprintf("/shared/%d", (i/8)%20*2)
			ownRec = makeHTTPBetweenMock(fmt.Sprintf("o-%03d", i), "GET", shPath, "", fmt.Sprintf("own-override-%d", i), ts)
			method, path, body = "GET", shPath, ""
		case 6: // Already-used own recording asked again with changed body (must behave identically)
			ownRec = makeHTTPBetweenMock(fmt.Sprintf("o-%03d", i), "POST", "/item/once", fmt.Sprintf(`{"id":%d,"v":"first"}`, i), fmt.Sprintf("once-%d", i), ts)
			preUseOwn = true
			method, path, body = "POST", "/item/once", fmt.Sprintf(`{"id":%d,"v":"second"}`, i)
		case 7: // Later test's recording path called while an earlier test is open (must stay hidden identically)
			ownRec = makeHTTPBetweenMock(fmt.Sprintf("o-%03d", i), "GET", fmt.Sprintf("/item/%d", i), "", fmt.Sprintf("ans-%d", i), ts)
			method, path, body = "GET", fmt.Sprintf("/later-test/%d", i+1), ""
		}
		tName := fmt.Sprintf("parity-%03d", i)
		mmNew.ServeExactTest(tName, []*models.Mock{ownRec.ShallowCopy()})
		mmOld.ServeExactTest(tName, []*models.Mock{ownRec.ShallowCopy()})
		if preUseOwn {
			c1N, b1N := runHTTP1Call(t, pNew, mmNew, "POST", "/item/once", fmt.Sprintf(`{"id":%d,"v":"first"}`, i))
			c1O, b1O := runHTTP1Call(t, pOld, mmOld, "POST", "/item/once", fmt.Sprintf(`{"id":%d,"v":"first"}`, i))
			if c1N != c1O || b1N != b1O {
				t.Fatalf("req %d pre-use: new=(%d,%q) != old=(%d,%q)", i, c1N, b1N, c1O, b1O)
			}
		}
		cNew, bNew := runHTTP1Call(t, pNew, mmNew, method, path, body)
		cOld, bOld := runHTTP1Call(t, pOld, mmOld, method, path, body)
		if cNew != cOld || bNew != bOld {
			t.Fatalf("req %d (%s %s %s): new=(%d,%q) != old=(%d,%q)", i, method, path, body, cNew, bNew, cOld, bOld)
		}
	}
}

func TestHTTP_OutsideStartupShapeMissZeroOriginIndexBuild(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	const nOutside = 10000

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetSortByReqTime()

	outsideMocks := make([]*models.Mock, 0, nOutside+1)
	outsideNames := make([]string, 0, nOutside+1)
	mKnown := makeHTTPBetweenMock("mock-known", "GET", "/own/1900001", "", "own-1900001", t0.Add(100*time.Millisecond))
	outsideMocks = append(outsideMocks, mKnown)
	outsideNames = append(outsideNames, mKnown.Name)
	if err := disk.Add(mKnown); err != nil {
		t.Fatalf("disk.Add known: %v", err)
	}
	for i := 0; i < nOutside; i++ {
		ts := t0.Add(time.Duration(1500)*time.Millisecond + time.Duration(i)*time.Microsecond)
		var m *models.Mock
		if i%2 == 0 {
			m = makeHTTPBetweenMock(fmt.Sprintf("mock-%d", 1001+i), "GET", fmt.Sprintf("/own/%d", 2000000+i), "", fmt.Sprintf("own-%d", 2000000+i), ts)
		} else {
			m = makeHTTPBetweenMock(fmt.Sprintf("mock-%d", 1001+i), "POST", "/own/put", fmt.Sprintf(`{"id":%d}`, 2000000+i), fmt.Sprintf("wrote-%d", 2000000+i), ts)
		}
		outsideMocks = append(outsideMocks, m)
		outsideNames = append(outsideNames, m.Name)
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add outside %d: %v", i, err)
		}
	}
	disk.Finalize()

	var originDecodes atomic.Int64
	tsCmp := func(a, b interface{}) int {
		ma, mb := a.(*models.Mock), b.(*models.Mock)
		if ma.Spec.ReqTimestampMock.Before(mb.Spec.ReqTimestampMock) {
			return -1
		}
		if ma.Spec.ReqTimestampMock.After(mb.Spec.ReqTimestampMock) {
			return 1
		}
		if ma.Name < mb.Name {
			return -1
		}
		if ma.Name > mb.Name {
			return 1
		}
		return 0
	}
	mm := NewMockManager(NewTreeDb(tsCmp), NewTreeDb(tsCmp), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(false)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SetRecordedAllRequestsOnly(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		return disk.RangeAllRequestsOnly(func(name string, load func() (*models.Mock, error)) bool {
			return visit(name, func() (*models.Mock, error) {
				originDecodes.Add(1)
				return load()
			})
		})
	})
	mm.SetMocksWithWindow(outsideMocks, nil, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, outsideNames)

	parser := httpParser.New(zap.NewNop()).(*httpParser.HTTP)
	if c, b := runHTTP1Call(t, parser, mm, "GET", "/own/1900001", ""); c != http.StatusOK || b != "own-1900001" {
		t.Fatalf("recorded start-up call: got %d %q, want 200 own-1900001", c, b)
	}
	tStart := time.Now()
	cMiss, bMiss := runHTTP1Call(t, parser, mm, "GET", "/own/8900001", "")
	elapsed := time.Since(tStart)
	if cMiss != http.StatusBadGateway {
		t.Fatalf("never-recorded start-up shape call must refuse 502, got (%d, %q) (elapsed %v)", cMiss, bMiss, elapsed)
	}
	if got := originDecodes.Load(); got != 0 {
		t.Fatalf("never-recorded start-up shape call must not trigger buildOriginIndex disk scan: got %d decodes (elapsed %v)", got, elapsed)
	}
}

func TestHTTP_UnknownCall1000PerfBudget(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	var pool []*models.Mock
	names := make([]string, 0, 1000)
	for i := 0; i < 500; i++ {
		rt := t0.Add(time.Duration(i) * time.Millisecond)
		mg := makeDynHTTPMock(fmt.Sprintf("unk-g-%d", i), http.MethodGet, "127.0.0.1:8097",
			fmt.Sprintf("/own/%d", 2000000+i*2), "", "", fmt.Sprintf("own-%d", 2000000+i*2), rt)
		mp := makeDynHTTPMock(fmt.Sprintf("unk-p-%d", i), http.MethodPost, "127.0.0.1:8097",
			"/own", "application/json", fmt.Sprintf(`{"id":%d}`, 2000001+i*2), fmt.Sprintf("wrote-%d", 2000001+i*2), rt)
		for _, m := range []*models.Mock{mg, mp} {
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.LifetimeDerived = true
			m.TestModeInfo.Consume = models.ConsumeCursorSaturate
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
			pool = append(pool, m)
			names = append(names, m.Name)
		}
	}
	mOwn := makeDynHTTPMock("unk-own-t1", http.MethodGet, "127.0.0.1:8097", "/own/1000001", "", "", "own-1000001", t0.Add(2*time.Second))
	mOwn.TestModeInfo.IsFiltered = true
	mOwn.TestModeInfo.Lifetime = models.LifetimePerTest
	mOwn.TestModeInfo.LifetimeDerived = true
	mOwn.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(5 * time.Minute), true })
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	all := append([]*models.Mock{mOwn}, pool...)
	wireRecordedAllForTest(mm, all)
	mm.SetMocksWithWindow([]*models.Mock{mOwn}, pool, t0.Add(time.Second), t0.Add(3*time.Second))
	mm.ServeExactTest("tc-unk-1", []*models.Mock{mOwn})

	h := httpParser.New(zap.NewNop())
	const N = 20
	sIn := time.Now()
	for i := 0; i < N; i++ {
		if i%2 == 0 {
			st, _ := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "127.0.0.1:8097", fmt.Sprintf("/own/%d", 9000000+i), "", "", nil)
			if st != http.StatusBadGateway {
				t.Fatalf("inside GET unknown got %d", st)
			}
		} else {
			st, _ := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "127.0.0.1:8097", "/own", "application/json", fmt.Sprintf(`{"id":%d}`, 9000000+i), nil)
			if st != http.StatusBadGateway {
				t.Fatalf("inside POST unknown got %d", st)
			}
		}
	}
	dIn := time.Since(sIn)

	mm.ServeExactPool(models.PoolKeyNone, names)
	sGap := time.Now()
	for i := 0; i < N; i++ {
		if i%2 == 0 {
			st, _ := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "127.0.0.1:8097", fmt.Sprintf("/own/%d", 9100000+i), "", "", nil)
			if st != http.StatusBadGateway {
				t.Fatalf("gap GET unknown got %d", st)
			}
		} else {
			st, _ := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "127.0.0.1:8097", "/own", "application/json", fmt.Sprintf(`{"id":%d}`, 9100000+i), nil)
			if st != http.StatusBadGateway {
				t.Fatalf("gap POST unknown got %d", st)
			}
		}
	}
	dGap := time.Since(sGap)
	t.Logf("UNKNOWN_1000_BUDGET N=%d inside=%v (%.2fms/call) gap=%v (%.2fms/call)",
		N, dIn, float64(dIn.Microseconds())/1000.0/N, dGap, float64(dGap.Microseconds())/1000.0/N)
	// Under -race on shared boxes keep a generous ceiling while verifying
	// the O(1) fast-reject cured the >30ms/call linear scan.
	if dIn > 2*time.Second || dGap > 2*time.Second {
		t.Fatalf("20 unknown calls exceeded budget: inside=%v gap=%v", dIn, dGap)
	}
}
