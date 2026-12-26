package replay

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	httpInt "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	agentsvc "go.keploy.io/server/v3/pkg/service/agent"
	"go.uber.org/zap"
)

type startupSplitMockDB struct {
	*prMockDB
	unfiltered []*models.Mock
}

func (m *startupSplitMockDB) GetUnFilteredMocks(context.Context, string, time.Time, time.Time, map[string]bool, map[string]bool) ([]*models.Mock, error) {
	out := make([]*models.Mock, 0, len(m.unfiltered))
	for _, mk := range m.unfiltered {
		out = append(out, mk.DeepCopy())
	}
	return out, nil
}

type startupExactProxy struct {
	*exactManagerProxy
}

func (p *startupExactProxy) GetConsumedMocks(_ context.Context) ([]models.MockState, error) {
	return p.mm.GetConsumedMocks(), nil
}

func (p *startupExactProxy) SetAppStartRecordingSource(src func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error) error {
	p.mm.SetAppStartRecordingSource(src)
	return nil
}

func (p *startupExactProxy) SetRecordedOfKind(src func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error) error {
	p.mm.SetRecordedOfKind(src)
	return nil
}

func (p *startupExactProxy) SetRecordedAll(src func(visit func(name string, load func() (*models.Mock, error)) bool) error) error {
	p.mm.SetRecordedAll(src)
	return nil
}

func (p *startupExactProxy) SetUnfilteredWindow(w *proxyPkg.UnfilteredWindow) error {
	p.mm.SetUnfilteredWindow(w)
	return nil
}

type startupManagedAgent struct {
	*managedAgent
	onStage func(ctx context.Context, mm *proxyPkg.MockManager)
	onGap   func(ctx context.Context, mm *proxyPkg.MockManager, gapIdx int)
	gapMu   sync.Mutex
	gapCnt  int
}

func newStartupManagedAgent(
	t *testing.T,
	instr *prInstr,
	onStage func(ctx context.Context, mm *proxyPkg.MockManager),
	onGap func(ctx context.Context, mm *proxyPkg.MockManager, gapIdx int),
) *startupManagedAgent {
	t.Helper()
	mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	prevIncoming := coreAgent.ActiveIncomingProxy
	t.Cleanup(func() {
		coreAgent.RegisterIncomingProxy(prevIncoming)
		proxyPkg.SetConnectionIdleRetention(0)
	})
	cfg := &config.Config{}
	cfg.Test.StrictMockWindow = true
	proxy := &startupExactProxy{
		exactManagerProxy: &exactManagerProxy{
			managerProxy: &managerProxy{mm: mm},
			inFlightCh:   make(chan struct{}),
		},
	}
	return &startupManagedAgent{
		managedAgent: &managedAgent{
			prInstr: instr,
			agent:   agentsvc.New(zap.NewNop(), idleExactHooks{}, proxy, nil, nil, cfg),
			mm:      mm,
			startup: map[time.Time][]string{},
		},
		onStage: onStage,
		onGap:   onGap,
	}
}

func (f *startupManagedAgent) UpdateMockParams(ctx context.Context, params models.MockFilterParams) error {
	if err := f.managedAgent.UpdateMockParams(ctx, params); err != nil {
		return err
	}
	if params.Exact != nil && params.Exact.Stage && f.onStage != nil {
		f.onStage(ctx, f.mm)
	}
	if params.Exact != nil && !params.Exact.Stage && params.Exact.Test == "" && f.onGap != nil {
		f.gapMu.Lock()
		f.gapCnt++
		idx := f.gapCnt
		f.gapMu.Unlock()
		f.onGap(ctx, f.mm, idx)
	}
	return nil
}

func (f *startupManagedAgent) GetConsumedMocks(ctx context.Context) ([]models.MockState, error) {
	return f.agent.GetConsumedMocks(ctx)
}

func makeStartupLegacyHTTPGetMock(name, host, path, respBody, statedLifetime string, reqAt, resAt time.Time) *models.Mock {
	meta := map[string]string{
		"type":      models.HTTPClient,
		"operation": "GET",
	}
	if statedLifetime != "" {
		meta[models.MetadataLifetimeKey] = statedLifetime
	}
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: meta,
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("GET"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://" + host + path,
				Header: map[string]string{
					"Host": host,
				},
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
			ReqTimestampMock: reqAt,
			ResTimestampMock: resAt,
		},
	}
	m.DeriveLifetime()
	return m
}

func callGETThroughStrictHTTP(ctx context.Context, mm *proxyPkg.MockManager, host, path string) (int, string, error) {
	clientConn, serverConn := net.Pipe()
	defer func() { _ = clientConn.Close() }()

	dst := &models.ConditionalDstCfg{Addr: host, Port: 8097}
	errCh := make(chan error, 1)
	go func() {
		defer func() { _ = serverConn.Close() }()
		errCh <- httpInt.New(zap.NewNop()).MockOutgoing(ctx, serverConn, dst, mm, models.OutgoingOptions{})
	}()

	_ = clientConn.SetDeadline(time.Now().Add(5 * time.Second))
	rawReq := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: Go-http-client/1.1\r\nConnection: close\r\n\r\n", path, host)
	if _, err := io.WriteString(clientConn, rawReq); err != nil {
		return 0, "", err
	}
	resp, err := http.ReadResponse(bufio.NewReader(clientConn), nil)
	if err != nil {
		<-errCh
		return 0, "", err
	}
	bodyBytes, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	_ = clientConn.Close()
	<-errCh
	if readErr != nil {
		return resp.StatusCode, "", readErr
	}
	return resp.StatusCode, string(bodyBytes), nil
}

// TestStartupReadWithoutLifetimeRecordedInsideTest exercises the real Replayer,
// real Agent (on-disk unfiltered store + exact-staging subsetting), real
// MockManager startup tree, and real HTTP/1.1 parser for an application that
// reads a setting at startup before test-1 when the setting's only recording was
// captured inside test-7.
//
// For pre-lifetime-tag recordings (no metadata.lifetime) in default mode
// (!KEPLOY_PROVEN), the startup read must be answered from mock-7 (matching
// released Keploy), every test must pass, and mock-7 must be reported consumed
// so mock pruning retains it while dropping unused padded recordings.
// Recordings with an explicit metadata.lifetime: perTest, and runs under
// KEPLOY_PROVEN=1, must refuse the startup read.
func TestStartupReadWithoutLifetimeRecordedInsideTest(t *testing.T) {
	const depHost = "127.0.0.1:8097"
	base := time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC)
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

	type scenario struct {
		name           string
		proven         string
		statedLifetime string
		padCount       int
		residentBudget string
		inGap          bool
		wantServed     bool
	}
	scenarios := []scenario{
		{
			name:       "untagged_recording_answered_at_startup_and_kept_by_prune",
			proven:     "",
			wantServed: true,
		},
		{
			name:           "untagged_recording_with_3000_pad_mocks_and_1MiB_budget",
			proven:         "",
			padCount:       3000,
			residentBudget: "1MiB",
			wantServed:     true,
		},
		{
			name:       "untagged_late_call_between_tests_answered_with_own_recording",
			proven:     "",
			inGap:      true,
			wantServed: true,
		},
		{
			name:           "stated_per_test_lifetime_refused_at_startup",
			proven:         "",
			statedLifetime: models.MetadataLifetimePerTest,
			wantServed:     false,
		},
		{
			name:           "stated_per_test_lifetime_refused_in_gap",
			proven:         "",
			statedLifetime: models.MetadataLifetimePerTest,
			inGap:          true,
			wantServed:     false,
		},
		{
			name:       "untagged_recording_under_proven_switch_refused_at_startup",
			proven:     "1",
			wantServed: false,
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, sc.proven)
			if sc.residentBudget != "" {
				t.Setenv("KEPLOY_MOCK_RESIDENT_BUDGET", sc.residentBudget)
			}

			var cases []*models.TestCase
			var mocks []*models.Mock
			var mappingTests []models.MappedTestCase

			for i := 1; i <= 8; i++ {
				tStart := at(i * 1000)
				tEnd := at(i*1000 + 200)
				ownPath := fmt.Sprintf("/own/%d", i)
				ownBody := fmt.Sprintf("own-%d", i)
				ownMockName := fmt.Sprintf("mock-own-%d", i)

				wantResp := ownBody
				if i == 7 {
					wantResp = ownBody + "|flag-on"
				}
				cases = append(cases, &models.TestCase{
					Version: models.GetVersion(),
					Kind:    models.HTTP,
					Name:    fmt.Sprintf("test-%d", i),
					HTTPReq: models.HTTPReq{
						Method:    models.Method("GET"),
						URL:       fmt.Sprintf("http://127.0.0.1:8080/t/%d", i),
						Header:    map[string]string{"Host": "127.0.0.1:8080"},
						Timestamp: tStart,
					},
					HTTPResp: models.HTTPResp{
						StatusCode: 200,
						Header:     map[string]string{"Content-Type": "text/plain"},
						Body:       wantResp,
						Timestamp:  tEnd,
					},
				})

				mocks = append(mocks, makeStartupLegacyHTTPGetMock(
					ownMockName, depHost, ownPath, ownBody, sc.statedLifetime,
					at(i*1000+20), at(i*1000+30),
				))
				entries := []models.MockEntry{{Name: ownMockName, Kind: string(models.HTTP)}}

				if i == 7 {
					// Recorded ONLY inside test-7, never before test-1.
					mocks = append(mocks, makeStartupLegacyHTTPGetMock(
						"mock-7", depHost, "/settings/flag", "flag-on", sc.statedLifetime,
						at(i*1000+50), at(i*1000+60),
					))
					entries = append(entries, models.MockEntry{Name: "mock-7", Kind: string(models.HTTP)})
				}
				if i == 8 && sc.padCount > 0 {
					padBase := at(i*1000 + 80)
					for p := 0; p < sc.padCount; p++ {
						padName := fmt.Sprintf("mock-pad-%04d", p)
						ts := padBase.Add(time.Duration(p) * 68 * time.Nanosecond)
						mocks = append(mocks, makeStartupLegacyHTTPGetMock(
							padName, depHost, fmt.Sprintf("/pad/%d", p), fmt.Sprintf("pad-val-%d", p), sc.statedLifetime,
							ts, ts.Add(10*time.Nanosecond),
						))
						entries = append(entries, models.MockEntry{Name: padName, Kind: string(models.HTTP)})
					}
				}
				mappingTests = append(mappingTests, models.MappedTestCase{
					ID:    fmt.Sprintf("test-%d", i),
					Mocks: entries,
				})
			}

			var (
				mu          sync.Mutex
				bootSetting string
				bootCode    int
				bootErr     error
				bootCalled  bool
				agent       *startupManagedAgent
			)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				id := strings.TrimPrefix(r.URL.Path, "/t/")
				code, body, err := callGETThroughStrictHTTP(r.Context(), agent.mm, depHost, "/own/"+id)
				if err != nil || code != 200 {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = fmt.Fprintf(w, "dep-err=%v code=%d", err, code)
					return
				}
				if id == "7" {
					mu.Lock()
					flag := bootSetting
					mu.Unlock()
					body = body + "|" + flag
				}
				w.Header().Set("Content-Type", "text/plain")
				w.Header()["Date"] = nil
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, body)
			}))
			defer srv.Close()

			appHost := strings.TrimPrefix(srv.URL, "http://")
			for _, tc := range cases {
				u := tc.HTTPReq.URL
				if idx := strings.Index(u, "://"); idx >= 0 {
					rest := u[idx+3:]
					if slash := strings.Index(rest, "/"); slash >= 0 {
						tc.HTTPReq.URL = srv.URL + rest[slash:]
					}
				}
				tc.HTTPReq.Header["Host"] = appHost
			}

			var filtered, unfiltered []*models.Mock
			for _, mk := range mocks {
				if mk.TestModeInfo.Lifetime == models.LifetimeSession || mk.TestModeInfo.Lifetime == models.LifetimeConnection {
					unfiltered = append(unfiltered, mk)
				} else {
					filtered = append(filtered, mk)
				}
			}

			h := newTmplHarness(t, &tmplConf{}, cases, func(c *config.Config) {
				c.Test.StrictMockWindow = true
			})
			h.r.mockDB = &startupSplitMockDB{prMockDB: &prMockDB{filtered: filtered}, unfiltered: unfiltered}
			h.r.mappingDB = &shMappingDB{
				prMappingDB: &prMappingDB{},
				mapping: &models.Mapping{
					TestSetID: "test-set-0",
					Source:    "recording",
					TestCases: mappingTests,
				},
			}

			fireRead := func(ctx context.Context, mm *proxyPkg.MockManager) {
				code, body, err := callGETThroughStrictHTTP(ctx, mm, depHost, "/settings/flag")
				mu.Lock()
				bootCalled = true
				bootCode = code
				bootSetting = body
				bootErr = err
				mu.Unlock()
			}
			var onStage func(ctx context.Context, mm *proxyPkg.MockManager)
			var onGap func(ctx context.Context, mm *proxyPkg.MockManager, gapIdx int)
			if sc.inGap {
				onGap = func(ctx context.Context, mm *proxyPkg.MockManager, gapIdx int) {
					if gapIdx == 1 {
						fireRead(ctx, mm)
					}
				}
			} else {
				onStage = fireRead
			}
			agent = newStartupManagedAgent(t, h.r.instrumentation.(*prInstr), onStage, onGap)
			h.r.instrumentation = agent
			h.r.hookImpl = &seenHooks{TestHooks: newHooks(prLogger(), h.r.config, agent, false)}

			h.run(t)

			mu.Lock()
			called, code, setting, err := bootCalled, bootCode, bootSetting, bootErr
			mu.Unlock()
			if !called {
				t.Fatal("read callback never ran (neither startup staging nor first gap)")
			}

			if _, ok := agent.startupAt(models.BaseTime); !ok {
				t.Fatal("agent was never staged at startup (BaseTime)")
			}

			if !sc.wantServed {
				if err == nil && code == 200 && setting == "flag-on" {
					t.Fatalf("read unexpectedly succeeded: code=%d body=%q", code, setting)
				}
				return
			}

			if err != nil || code != 200 || setting != "flag-on" {
				t.Fatalf("read failed: code=%d body=%q err=%v", code, setting, err)
			}
			for _, tc := range cases {
				res := h.result(t, tc.Name)
				if res.Status != models.TestStatusPassed {
					t.Fatalf("test %s status = %s, want PASSED (bodyResult=%+v)", tc.Name, res.Status, res.Result.BodyResult)
				}
			}

			persistent := agent.mm.GetPersistentConsumed()
			consumedNames := make(map[string]bool, len(persistent))
			for name := range persistent {
				consumedNames[name] = true
			}
			if !consumedNames["mock-7"] {
				t.Fatalf("mock-7 not recorded as consumed after startup read; pruning would drop it (consumed=%v)", consumedNames)
			}
			for i := 1; i <= 8; i++ {
				ownName := fmt.Sprintf("mock-own-%d", i)
				if !consumedNames[ownName] {
					t.Fatalf("%s not recorded as consumed", ownName)
				}
			}
			if sc.padCount > 0 {
				var padConsumed []string
				for name := range consumedNames {
					if strings.HasPrefix(name, "mock-pad-") {
						padConsumed = append(padConsumed, name)
					}
				}
				if len(padConsumed) > 0 {
					t.Fatalf("unused padded mocks unexpectedly marked consumed (%d): %v", len(padConsumed), padConsumed[:min(5, len(padConsumed))])
				}
				if len(consumedNames) != 9 {
					t.Fatalf("consumed count = %d, want 9 (8 own + mock-7)", len(consumedNames))
				}
			}
		})
	}
}
