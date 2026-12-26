package replay

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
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
	"go.uber.org/zap"
)

// realExactHTTPInstr wires Replayer.RunTestSet directly to a real
// proxy.MockManager and real HTTP strict parser (integrations/http.MockOutgoing)
// so every test executes actual ExactServing views and actual strict HTTP
// matching with zero mocked matcher logic.
type realExactHTTPInstr struct {
	*prInstr
	mm              *proxyPkg.MockManager
	serves          bool
	enableColdCache bool
	stored          bool
	allByName       map[string]*models.Mock
	poolNames       []string

	mu            sync.Mutex
	sentConcByTC  map[string][]string
	sentOwnedByTC map[string][]string
}

func newRealExactHTTPInstr(base *prInstr, serves bool) *realExactHTTPInstr {
	return &realExactHTTPInstr{
		prInstr:       base,
		mm:            proxyPkg.NewMockManager(nil, nil, zap.NewNop()),
		serves:        serves,
		allByName:     make(map[string]*models.Mock),
		sentConcByTC:  make(map[string][]string),
		sentOwnedByTC: make(map[string][]string),
	}
}

func (a *realExactHTTPInstr) ServesConcurrent() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.serves && a.stored
}

func (a *realExactHTTPInstr) StoreMocks(ctx context.Context, filtered, unfiltered []*models.Mock) error {
	if err := a.prInstr.StoreMocks(ctx, filtered, unfiltered); err != nil {
		return err
	}
	a.mu.Lock()
	a.allByName = make(map[string]*models.Mock, len(filtered)+len(unfiltered))
	for _, list := range [][]*models.Mock{filtered, unfiltered} {
		for _, m := range list {
			if m != nil && m.Name != "" {
				a.allByName[m.Name] = m
			}
		}
	}
	a.stored = true
	a.mu.Unlock()
	allRecorded := make([]*models.Mock, 0, len(filtered)+len(unfiltered))
	for _, list := range [][]*models.Mock{filtered, unfiltered} {
		for _, m := range list {
			if m != nil {
				allRecorded = append(allRecorded, m.DeepCopy())
			}
		}
	}
	a.mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range allRecorded {
			cp := m.DeepCopy()
			if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
				break
			}
		}
		return nil
	})
	if a.enableColdCache {
		a.mm.SetColdCacheSource(func(kind models.Kind, keys []string, visit func(coreAgent.ColdCacheEntry) bool) error {
			want := make(map[string]bool, len(keys))
			for _, k := range keys {
				if k != "" {
					want[k] = true
				}
			}
			for _, m := range allRecorded {
				if m.Kind != kind {
					continue
				}
				rk, ok := models.ReadThroughRequestKey(m)
				if !ok || !want[rk] {
					continue
				}
				cp := m.DeepCopy()
				if !visit(coreAgent.ColdCacheEntry{
					Name:       cp.Name,
					RecordedAt: cp.Spec.ReqTimestampMock,
					Key:        rk,
					Load:       func() (*models.Mock, error) { return cp, nil },
				}) {
					break
				}
			}
			return nil
		})
	}
	a.mm.SetMocksWithWindow(filtered, unfiltered, models.BaseTime, time.Now())
	return nil
}

func (a *realExactHTTPInstr) lookupMocks(names []string) []*models.Mock {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]*models.Mock, 0, len(names))
	for _, n := range names {
		if m, ok := a.allByName[n]; ok {
			out = append(out, m)
		}
	}
	return out
}

func (a *realExactHTTPInstr) UpdateMockParams(ctx context.Context, p models.MockFilterParams) error {
	if ex := p.Exact; ex != nil {
		switch {
		case ex.Stage:
			a.mu.Lock()
			a.poolNames = append([]string(nil), ex.Pool...)
			a.mu.Unlock()
			var bootWorker []string
			if len(ex.Worker) > 0 {
				for _, e := range ex.Worker {
					if e.Name != "" && e.Place == "" {
						bootWorker = append(bootWorker, e.Name)
					}
				}
				if len(bootWorker) > 0 {
					a.mm.ServeExactWorker(bootWorker)
				}
			}
			if a.enableColdCache {
				a.mm.SetColdCacheOwners(ex.Owners, ex.Order, bootWorker, false)
			}
			a.mm.ServeExactPool(models.PoolKeyNone, append([]string(nil), ex.Pool...))
		case ex.Test != "":
			a.mu.Lock()
			a.sentOwnedByTC[ex.Test] = append([]string(nil), ex.Owned...)
			a.sentConcByTC[ex.Test] = append([]string(nil), ex.Concurrent...)
			a.mu.Unlock()
			owned := a.lookupMocks(ex.Owned)
			cands := a.lookupMocks(ex.Concurrent)
			if len(cands) > 0 {
				a.mm.ServeExactTestConcurrent(ex.Test, owned, cands)
			} else {
				a.mm.ServeExactTest(ex.Test, owned)
			}
		default:
			a.mu.Lock()
			pool := append([]string(nil), a.poolNames...)
			a.mu.Unlock()
			a.mm.ServeExactPool(models.PoolKeyNone, pool)
		}
	}
	return a.prInstr.UpdateMockParams(ctx, p)
}

func (a *realExactHTTPInstr) GetConsumedMocks(context.Context) ([]models.MockState, error) {
	return a.mm.GetConsumedMocks(), nil
}

// callUpstreamThroughStrictHTTP sends a real HTTP/1.1 request through the real
// integrations/http.MockOutgoing parser against a.mm and returns the response
// status and body (or error on refusal/miss).
func (a *realExactHTTPInstr) callUpstreamThroughStrictHTTP(ctx context.Context, host, path string) (int, string, error) {
	clientConn, serverConn := net.Pipe()
	defer func() { _ = clientConn.Close() }()

	dst := &models.ConditionalDstCfg{Addr: host, Port: 18082}
	errCh := make(chan error, 1)
	go func() {
		defer func() { _ = serverConn.Close() }()
		errCh <- httpInt.New(zap.NewNop()).MockOutgoing(ctx, serverConn, dst, a.mm, models.OutgoingOptions{})
	}()

	_ = clientConn.SetDeadline(time.Now().Add(5 * time.Second))
	rawReq := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: Go-http-client/1.1\r\nAccept-Encoding: gzip\r\nConnection: close\r\n\r\n", path, host)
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

func recordedHTTPMock(name, host, path, body string, reqAt time.Time) *models.Mock {
	m := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":      "HTTP_CLIENT",
				"operation": "GET",
				"name":      "Http",
				"destAddr":  host,
				"lifetime":  "perTest",
			},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("GET"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        path,
				Header: map[string]string{
					"Host":            host,
					"User-Agent":      "Go-http-client/1.1",
					"Accept-Encoding": "gzip",
					"Connection":      "close",
				},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header: map[string]string{
					"Content-Type":   "application/json",
					"Content-Length": fmt.Sprintf("%d", len(body)),
				},
				Body: body,
			},
			ReqTimestampMock: reqAt,
			ResTimestampMock: reqAt.Add(2 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimePerTest,
			LifetimeDerived: true,
		},
	}
	return m
}

func recordedHTTPTestCase(name, addr, path, body string, reqAt, respAt time.Time) *models.TestCase {
	return &models.TestCase{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    name,
		HTTPReq: models.HTTPReq{
			Method:     models.Method("GET"),
			ProtoMajor: 1,
			ProtoMinor: 1,
			URL:        "http://" + addr + path,
			Header: map[string]string{
				"Host": addr,
			},
			Timestamp: reqAt,
		},
		HTTPResp: models.HTTPResp{
			StatusCode: 200,
			Header: map[string]string{
				"Content-Type": "application/json",
			},
			Body:      body,
			Timestamp: respAt,
		},
		Noise: map[string][]string{
			"header.Date":           {},
			"header.Content-Length": {},
		},
	}
}

type omittedRunOpts struct {
	provenEnv      string
	servesConc     bool
	recordedWith   []string
	mappingTests   []models.MappedTestCase
	itemUpstream   string // outbound path live app calls for /http/item/1 ("" = no outbound call)
	orderUpstream  string // outbound path live app calls for /http/order/2
	extraMocks     []*models.Mock
	selectedTests  []string
	verifyAfterRun func(t *testing.T, instr *realExactHTTPInstr)
}

func runOmittedCandidateScenario(t *testing.T, opts omittedRunOpts) (*tmplHarness, *realExactHTTPInstr) {
	t.Helper()
	t.Setenv(provenswitch.Env, opts.provenEnv)

	const upstreamHost = "127.0.0.1:18082"
	var instr *realExactHTTPInstr
	app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
		mux.HandleFunc("/http/item/1", func(w http.ResponseWriter, r *http.Request) {
			a.record(r)
			if opts.itemUpstream == "" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `{"ok":true}`)
				return
			}
			code, body, err := instr.callUpstreamThroughStrictHTTP(r.Context(), upstreamHost, opts.itemUpstream)
			if err != nil || code != http.StatusOK {
				http.Error(w, fmt.Sprintf("upstream miss: code=%d err=%v", code, err), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, fmt.Sprintf(`{"item":%s}`, body))
		})
		mux.HandleFunc("/http/order/2", func(w http.ResponseWriter, r *http.Request) {
			a.record(r)
			code, body, err := instr.callUpstreamThroughStrictHTTP(r.Context(), upstreamHost, opts.orderUpstream)
			if err != nil || code != http.StatusOK {
				http.Error(w, fmt.Sprintf("upstream miss: code=%d err=%v", code, err), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, fmt.Sprintf(`{"order":%s}`, body))
		})
	})

	baseAt := time.Date(2026, 12, 24, 1, 58, 29, 130_000_000, time.UTC)
	itemBody := `{"item":{"id":"1","kind":"item"}}`
	if opts.itemUpstream == "" {
		itemBody = `{"ok":true}`
	}
	tc1 := recordedHTTPTestCase("get-http-item-by-id-1", app.addr, "/http/item/1", itemBody, baseAt, baseAt.Add(10*time.Millisecond))
	tc2 := recordedHTTPTestCase("get-http-order-by-id-1", app.addr, "/http/order/2", `{"order":{"id":"2","kind":"order"}}`, baseAt.Add(800*time.Millisecond), baseAt.Add(810*time.Millisecond))
	cases := []*models.TestCase{tc1, tc2}

	// Real v3.13.23 --static-dedup shape: mock-0 recorded inside test 1's window
	// but unmapped; mock-2 recorded inside test 2's window and mapped.
	mock0 := recordedHTTPMock("mock-0", upstreamHost, "/upstream/item/1", `{"id":"1","kind":"item"}`, baseAt.Add(2*time.Millisecond))
	mock2 := recordedHTTPMock("mock-2", upstreamHost, "/upstream/order/2", `{"id":"2","kind":"order"}`, baseAt.Add(802*time.Millisecond))
	filtered := []*models.Mock{mock0, mock2}
	filtered = append(filtered, opts.extraMocks...)

	mappingTests := opts.mappingTests
	if mappingTests == nil {
		// Default: test 1 OMITTED from mappings.yaml, test 2 MAPPED (exact v3.13.23 shape).
		mappingTests = []models.MappedTestCase{
			{
				ID: "get-http-order-by-id-1",
				Mocks: []models.MockEntry{
					{
						Name:             "mock-2",
						Kind:             string(models.HTTP),
						Timestamp:        mock2.Spec.ReqTimestampMock.Unix(),
						ReqTimestampMock: models.FormatMockTimestamp(mock2.Spec.ReqTimestampMock),
						ResTimestampMock: models.FormatMockTimestamp(mock2.Spec.ResTimestampMock),
					},
				},
			},
		}
	}

	h := newTmplHarness(t, &tmplConf{}, cases, func(c *config.Config) {
		if len(opts.selectedTests) > 0 {
			c.Test.SelectedTests = map[string][]string{"test-set-0": opts.selectedTests}
		}
	})
	h.r.mockDB = &prMockDB{filtered: filtered}
	h.r.mappingDB = &shMappingDB{
		prMappingDB: &prMappingDB{},
		mapping: &models.Mapping{
			TestSetID:    "test-set-0",
			TestCases:    mappingTests,
			RecordedWith: opts.recordedWith,
		},
	}

	instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), opts.servesConc)
	instr.cases = cases
	h.r.instrumentation = instr
	h.r.hookImpl = &seenHooks{TestHooks: newHooks(prLogger(), h.r.config, instr, false)}
	h.run(t)
	if opts.verifyAfterRun != nil {
		opts.verifyAfterRun(t, instr)
	}
	return h, instr
}

// Row 1: Old v3.13.23 --static-dedup recording with test 1 omitted from
// mappings.yaml replays GREEN under strict matching (both KEPLOY_PROVEN unset
// and =1), while test 2 continues to use its mapped mock.
func TestRunTestSet_OmittedTest1OldStaticDedupPassesStrict(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			h, instr := runOmittedCandidateScenario(t, omittedRunOpts{
				provenEnv:     proven,
				servesConc:    true,
				itemUpstream:  "/upstream/item/1",
				orderUpstream: "/upstream/order/2",
			})
			assertStatus(t, h, "get-http-item-by-id-1", models.TestStatusPassed,
				"omitted test 1 must be answered via non-required Concurrent candidate")
			assertStatus(t, h, "get-http-order-by-id-1", models.TestStatusPassed,
				"mapped test 2 must stay green")
			if got := instr.sentConcByTC["get-http-item-by-id-1"]; len(got) != 1 || got[0] != "mock-0" {
				t.Fatalf("omitted test 1 Concurrent candidates = %v, want [mock-0]", got)
			}
			if got := instr.sentOwnedByTC["get-http-item-by-id-1"]; len(got) != 0 {
				t.Fatalf("omitted test 1 Owned = %v, want empty (candidate must never be required)", got)
			}
		})
	}
}

// Row 2: Same omitted-test-1 recording, but the live app sends ONE really
// different value (/upstream/item/999 instead of /upstream/item/1). Strict
// matching must REFUSE the candidate and turn test 1 RED.
func TestRunTestSet_OmittedTest1DifferentValueFailsStrict(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			h, _ := runOmittedCandidateScenario(t, omittedRunOpts{
				provenEnv:     proven,
				servesConc:    true,
				itemUpstream:  "/upstream/item/999",
				orderUpstream: "/upstream/order/2",
			})
			assertStatus(t, h, "get-http-item-by-id-1", models.TestStatusFailed,
				"omitted test 1 making a call with a different value must be refused by strict matching")
			assertStatus(t, h, "get-http-order-by-id-1", models.TestStatusPassed,
				"mapped test 2 must stay green")
		})
	}
}

// Row 3: Recording where test 1 has an explicit empty entry (`mocks: []`) in
// mappings.yaml degrades gracefully to unmapped in-window candidates (matching
// released agent.go fallback when len(MockMapping) == 0), while a test with a
// non-empty mapping entry stays strictly unchanged and receives zero unmapped
// candidates.
func TestRunTestSet_NoOmittedTestsExplicitEmptyStaysStrictlyUnchanged(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			explicitEmpty := []models.MappedTestCase{
				{ID: "get-http-item-by-id-1", Mocks: []models.MockEntry{}},
				{ID: "get-http-order-by-id-1", Mocks: []models.MockEntry{{Name: "mock-2", Kind: string(models.HTTP)}}},
			}
			h, instr := runOmittedCandidateScenario(t, omittedRunOpts{
				provenEnv:     proven,
				servesConc:    true,
				mappingTests:  explicitEmpty,
				itemUpstream:  "/upstream/item/1",
				orderUpstream: "/upstream/order/2",
			})
			assertStatus(t, h, "get-http-item-by-id-1", models.TestStatusPassed,
				"explicit empty mapping entry must degrade gracefully to unmapped in-window candidates")
			if got := instr.sentConcByTC["get-http-item-by-id-1"]; len(got) != 1 || got[0] != "mock-0" {
				t.Fatalf("explicit empty test Concurrent candidates = %v, want [mock-0]", got)
			}
			if got := instr.sentConcByTC["get-http-order-by-id-1"]; len(got) != 0 {
				t.Fatalf("non-empty mapped test 2 received unexpected Concurrent candidates %v", got)
			}
			assertStatus(t, h, "get-http-order-by-id-1", models.TestStatusPassed,
				"mapped test 2 must stay green")
		})
	}
}

// Row 4: Omitted test 1 legitimately made NO outgoing call while an unmapped
// background/start-up call fell inside its window. Because candidates are never
// required and never removed from exactPlan.pool, test 1 stays GREEN AND the
// unmapped mock remains servable from the pool outside the test.
func TestRunTestSet_OmittedZeroCallTestPassesAndLeavesMockInPool(t *testing.T) {
	h, _ := runOmittedCandidateScenario(t, omittedRunOpts{
		provenEnv:     "",
		servesConc:    true,
		itemUpstream:  "", // test 1 makes zero outgoing calls
		orderUpstream: "/upstream/order/2",
		verifyAfterRun: func(t *testing.T, instr *realExactHTTPInstr) {
			t.Helper()
			// Outside any test (pool view restored after test 2), mock-0 must
			// still be in the pool and answer a background call.
			code, body, err := instr.callUpstreamThroughStrictHTTP(context.Background(), "127.0.0.1:18082", "/upstream/item/1")
			if err != nil || code != http.StatusOK || !strings.Contains(body, `"id":"1"`) {
				t.Fatalf("pool call for unconsumed mock-0 failed: code=%d body=%q err=%v", code, body, err)
			}
		},
	})
	assertStatus(t, h, "get-http-item-by-id-1", models.TestStatusPassed,
		"omitted zero-call test must not fail when an unmapped background call fell in its window")
	assertStatus(t, h, "get-http-order-by-id-1", models.TestStatusPassed,
		"mapped test 2 must stay green")
}

// Row 5: Guard rails — recordedWith s12-routing skipped, non-concurrent agent
// skipped, non-data-plane / idle / out-of-window mocks excluded, selected-test
// subset still loads unmapped candidates, and overlapping omitted tests consume
// each candidate at most once.
func TestRunTestSet_OmittedTestCandidateGuardsAndOverlap(t *testing.T) {
	t.Run("s12_routing_recording_is_not_repaired", func(t *testing.T) {
		h, instr := runOmittedCandidateScenario(t, omittedRunOpts{
			provenEnv:     "",
			servesConc:    true,
			recordedWith:  []string{models.RecordedWithS12Routing},
			itemUpstream:  "/upstream/item/1",
			orderUpstream: "/upstream/order/2",
		})
		assertStatus(t, h, "get-http-item-by-id-1", models.TestStatusFailed,
			"s12-routing sets must not receive omitted-test candidates")
		if got := instr.sentConcByTC["get-http-item-by-id-1"]; len(got) != 0 {
			t.Fatalf("s12-routing test got candidates %v, want none", got)
		}
	})

	t.Run("agent_without_concurrent_header_gets_no_concurrent_field", func(t *testing.T) {
		h, instr := runOmittedCandidateScenario(t, omittedRunOpts{
			provenEnv:     "",
			servesConc:    false,
			itemUpstream:  "/upstream/item/1",
			orderUpstream: "/upstream/order/2",
		})
		assertStatus(t, h, "get-http-item-by-id-1", models.TestStatusFailed,
			"agent without ExactConcurrentHeader must not receive ex.Concurrent")
		if got := instr.sentConcByTC["get-http-item-by-id-1"]; len(got) != 0 {
			t.Fatalf("non-concurrent agent received %v, want none", got)
		}
	})

	t.Run("excluded_and_out_of_window_mocks_never_offered", func(t *testing.T) {
		baseAt := time.Date(2026, 12, 24, 1, 58, 29, 130_000_000, time.UTC)
		dnsMock := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.DNS,
			Name:    "dns-in-window",
			Spec: models.MockSpec{
				ReqTimestampMock: baseAt.Add(3 * time.Millisecond),
				ResTimestampMock: baseAt.Add(4 * time.Millisecond),
			},
		}
		outOfWindow := recordedHTTPMock("mock-after-window", "127.0.0.1:18082", "/upstream/item/1", `{"id":"1"}`, baseAt.Add(400*time.Millisecond))
		h, instr := runOmittedCandidateScenario(t, omittedRunOpts{
			provenEnv:     "",
			servesConc:    true,
			itemUpstream:  "/upstream/item/1",
			orderUpstream: "/upstream/order/2",
			extraMocks:    []*models.Mock{dnsMock, outOfWindow},
		})
		assertStatus(t, h, "get-http-item-by-id-1", models.TestStatusPassed, "in-window data-plane mock-0 answers")
		if got := instr.sentConcByTC["get-http-item-by-id-1"]; len(got) != 1 || got[0] != "mock-0" {
			t.Fatalf("candidates = %v, want ONLY [mock-0] (DNS and out-of-window excluded)", got)
		}
	})

	t.Run("selected_subset_only_omitted_test1_passes", func(t *testing.T) {
		h, _ := runOmittedCandidateScenario(t, omittedRunOpts{
			provenEnv:     "",
			servesConc:    true,
			itemUpstream:  "/upstream/item/1",
			orderUpstream: "/upstream/order/2",
			selectedTests: []string{"get-http-item-by-id-1"},
		})
		assertStatus(t, h, "get-http-item-by-id-1", models.TestStatusPassed,
			"selected omitted test 1 must still load and serve unmapped mock-0")
	})

	t.Run("overlapping_omitted_tests_consume_candidate_once", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		const upstreamHost = "127.0.0.1:18082"
		var instr *realExactHTTPInstr
		app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
			mux.HandleFunc("/http/overlap", func(w http.ResponseWriter, r *http.Request) {
				a.record(r)
				code, body, err := instr.callUpstreamThroughStrictHTTP(r.Context(), upstreamHost, "/upstream/once")
				if err != nil || code != http.StatusOK {
					http.Error(w, fmt.Sprintf("miss: code=%d err=%v", code, err), http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, body)
			})
			mux.HandleFunc("/http/mapped", func(w http.ResponseWriter, r *http.Request) {
				a.record(r)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `{"ok":true}`)
			})
		})
		baseAt := time.Date(2026, 12, 24, 1, 58, 29, 130_000_000, time.UTC)
		tcA := recordedHTTPTestCase("omitted-a", app.addr, "/http/overlap", `{"once":1}`, baseAt, baseAt.Add(20*time.Millisecond))
		tcB := recordedHTTPTestCase("omitted-b", app.addr, "/http/overlap", `{"once":1}`, baseAt.Add(5*time.Millisecond), baseAt.Add(25*time.Millisecond))
		tcC := recordedHTTPTestCase("mapped-c", app.addr, "/http/mapped", `{"ok":true}`, baseAt.Add(100*time.Millisecond), baseAt.Add(110*time.Millisecond))
		cases := []*models.TestCase{tcA, tcB, tcC}
		mockOnce := recordedHTTPMock("mock-once", upstreamHost, "/upstream/once", `{"once":1}`, baseAt.Add(10*time.Millisecond))

		h := newTmplHarness(t, &tmplConf{}, cases, nil)
		h.r.mockDB = &prMockDB{filtered: []*models.Mock{mockOnce}}
		h.r.mappingDB = &shMappingDB{
			prMappingDB: &prMappingDB{},
			mapping: &models.Mapping{
				TestSetID: "test-set-0",
				TestCases: []models.MappedTestCase{{ID: "mapped-c", Mocks: []models.MockEntry{}}},
			},
		}
		instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
		instr.cases = cases
		h.r.instrumentation = instr
		h.r.hookImpl = &seenHooks{TestHooks: newHooks(prLogger(), h.r.config, instr, false)}
		h.run(t)

		assertStatus(t, h, "omitted-a", models.TestStatusPassed, "first overlapping omitted test consumes candidate")
		assertStatus(t, h, "omitted-b", models.TestStatusFailed, "second overlapping omitted test cannot double-consume same candidate")
		assertStatus(t, h, "mapped-c", models.TestStatusPassed, "mapped test stays green")
	})

	t.Run("renamed_test_receives_orphan_owner_candidate_without_stealing_active_owner", func(t *testing.T) {
		for _, proven := range []string{"", "1"} {
			t.Run("proven="+proven, func(t *testing.T) {
				// mappings.yaml lists mock-0 under old test name "test-1" which
				// was renamed to "get-http-item-by-id-1" in the test file only.
				// mock-2 stays owned by surviving "get-http-order-by-id-1".
				mappingWithRenamedOwner := []models.MappedTestCase{
					{
						ID:    "test-1",
						Mocks: []models.MockEntry{{Name: "mock-0", Kind: string(models.HTTP)}},
					},
					{
						ID:    "get-http-order-by-id-1",
						Mocks: []models.MockEntry{{Name: "mock-2", Kind: string(models.HTTP)}},
					},
				}
				h, instr := runOmittedCandidateScenario(t, omittedRunOpts{
					provenEnv:     proven,
					servesConc:    true,
					mappingTests:  mappingWithRenamedOwner,
					itemUpstream:  "/upstream/item/1",
					orderUpstream: "/upstream/order/2",
				})
				assertStatus(t, h, "get-http-item-by-id-1", models.TestStatusPassed,
					"renamed test must receive orphan-owned in-window candidate mock-0")
				assertStatus(t, h, "get-http-order-by-id-1", models.TestStatusPassed,
					"surviving mapped test must keep its own mock-2")
				if got := instr.sentConcByTC["get-http-item-by-id-1"]; len(got) != 1 || got[0] != "mock-0" {
					t.Fatalf("renamed test Concurrent candidates = %v, want [mock-0]", got)
				}
				// Divergent live request on the renamed test must still be refused.
				hBad, _ := runOmittedCandidateScenario(t, omittedRunOpts{
					provenEnv:     proven,
					servesConc:    true,
					mappingTests:  mappingWithRenamedOwner,
					itemUpstream:  "/upstream/item/999",
					orderUpstream: "/upstream/order/2",
				})
				assertStatus(t, hBad, "get-http-item-by-id-1", models.TestStatusFailed,
					"renamed test making a divergent call must still be refused")
			})
		}
	})
}

func TestLegacyUntaggedDeletedOwnerAndEmptyMappingEntry(t *testing.T) {
	base := time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC)
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }
	const upHost = "auth.local"

	t.Run("untagged_post_from_deleted_test_answers_surviving_test", func(t *testing.T) {
		for _, proven := range []string{"", "1"} {
			t.Run("proven="+proven, func(t *testing.T) {
				// Pre-2026-10-15 recording: no metadata.lifetime key -> LifetimeSession in v3.13.23.
				tokMock := makeTimedPOSTMock("mock-tok-1", upHost, "/oauth/token", `{"grant":"client_credentials"}`, `{"access_token":"tok1"}`, at(20), at(40))
				delete(tokMock.Spec.Metadata, models.MetadataLifetimeKey)
				tokMock.TestModeInfo.LifetimeDerived = false
				tokMock.TestModeInfo.Lifetime = 0
				tokMock.DeriveLifetime()

				ownB := makeTimedPOSTMock("mock-b", upHost, "/b", `{"k":"b"}`, `{"b":1}`, at(220), at(240))
				delete(ownB.Spec.Metadata, models.MetadataLifetimeKey)
				ownB.TestModeInfo.LifetimeDerived = false
				ownB.TestModeInfo.Lifetime = 0
				ownB.DeriveLifetime()

				// test-1 was deleted from test cases, only test-2 survives; mappings.yaml still lists test-1.
				t2 := recordedHTTPTestCase("test-2", "app.local", "/b", `{"ok":2}`, at(200), at(300))
				fileMap := []models.MappedTestCase{
					{ID: "test-1", Mocks: []models.MockEntry{{Name: "mock-tok-1", Kind: "Http"}}},
					{ID: "test-2", Mocks: []models.MockEntry{{Name: "mock-b", Kind: "Http"}}},
				}

				var tokGot string
				var tokErr error
				results, _, _ := runInFlightScenario(
					t, proven,
					[]*models.TestCase{t2},
					[]*models.Mock{tokMock, ownB},
					fileMap, "", nil,
					func(ctx context.Context, instr *inFlightExactInstr, path string) (int, string) {
						_, tokGot, tokErr = instr.callPOSTThroughStrictHTTP(ctx, upHost, "/oauth/token", `{"grant":"client_credentials"}`)
						_, _, _ = instr.callPOSTThroughStrictHTTP(ctx, upHost, "/b", `{"k":"b"}`)
						return 200, `{"ok":2}`
					},
					nil,
				)
				if tokErr != nil || tokGot != `{"access_token":"tok1"}` {
					t.Fatalf("legacy untagged token POST from deleted test-1: got (%q, %v), want token", tokGot, tokErr)
				}
				if len(results) != 1 || results[0].Status != models.TestStatusPassed {
					t.Fatalf("test-2 status = %+v, want PASSED", results)
				}
			})
		}
	})

	t.Run("empty_mapping_entry_falls_back_to_own_window_writes", func(t *testing.T) {
		for _, proven := range []string{"", "1"} {
			t.Run("proven="+proven, func(t *testing.T) {
				t1 := recordedHTTPTestCase("test-1", "app.local", "/do-1", `{"ok":1}`, at(0), at(100))
				t2 := recordedHTTPTestCase("test-2", "app.local", "/do-2", `{"ok":2}`, at(200), at(300))
				m1 := makeTimedPOSTMock("mock-1", upHost, "/items", `{"id":1}`, `{"item":1}`, at(20), at(40))
				m2 := makeTimedPOSTMock("mock-2", upHost, "/orders", `{"id":2}`, `{"order":2}`, at(220), at(240))
				fileMap := []models.MappedTestCase{
					{ID: "test-1", Mocks: []models.MockEntry{{Name: "mock-1", Kind: "Http"}}},
					{ID: "test-2", Mocks: []models.MockEntry{}},
				}

				var orderGot string
				var orderErr error
				results, _, _ := runInFlightScenario(
					t, proven,
					[]*models.TestCase{t1, t2},
					[]*models.Mock{m1, m2},
					fileMap, "", nil,
					func(ctx context.Context, instr *inFlightExactInstr, path string) (int, string) {
						if path == "/do-1" {
							_, _, _ = instr.callPOSTThroughStrictHTTP(ctx, upHost, "/items", `{"id":1}`)
							return 200, `{"ok":1}`
						}
						_, orderGot, orderErr = instr.callPOSTThroughStrictHTTP(ctx, upHost, "/orders", `{"id":2}`)
						return 200, `{"ok":2}`
					},
					nil,
				)
				if orderErr != nil || orderGot != `{"order":2}` {
					t.Fatalf("empty-mapped test-2 in-window write: got (%q, %v), want order", orderGot, orderErr)
				}
				for _, res := range results {
					if res.Status != models.TestStatusPassed {
						t.Fatalf("test %s status = %v, want PASSED", res.TestCaseID, res.Status)
					}
				}
			})
		}
	})

	t.Run("tagged_per_test_post_from_deleted_test_stays_refused", func(t *testing.T) {
		tokTagged := makeTimedPOSTMock("mock-tok-tagged", upHost, "/oauth/token", `{"grant":"client_credentials"}`, `{"access_token":"tok1"}`, at(20), at(40))
		ownB := makeTimedPOSTMock("mock-b-tagged", upHost, "/b", `{"k":"b"}`, `{"b":1}`, at(220), at(240))
		t2 := recordedHTTPTestCase("test-2", "app.local", "/b", `{"ok":2}`, at(200), at(300))
		fileMap := []models.MappedTestCase{
			{ID: "test-1", Mocks: []models.MockEntry{{Name: "mock-tok-tagged", Kind: "Http"}}},
			{ID: "test-2", Mocks: []models.MockEntry{{Name: "mock-b-tagged", Kind: "Http"}}},
		}
		var tokGot string
		var tokErr error
		_, _, _ = runInFlightScenario(
			t, "",
			[]*models.TestCase{t2},
			[]*models.Mock{tokTagged, ownB},
			fileMap, "", nil,
			func(ctx context.Context, instr *inFlightExactInstr, path string) (int, string) {
				_, tokGot, tokErr = instr.callPOSTThroughStrictHTTP(ctx, upHost, "/oauth/token", `{"grant":"client_credentials"}`)
				_, _, _ = instr.callPOSTThroughStrictHTTP(ctx, upHost, "/b", `{"k":"b"}`)
				return 200, `{"ok":2}`
			},
			nil,
		)
		if tokErr == nil && tokGot == `{"access_token":"tok1"}` {
			t.Fatalf("modern perTest-tagged POST from deleted test-1 must stay refused, got %q", tokGot)
		}
	})
}
