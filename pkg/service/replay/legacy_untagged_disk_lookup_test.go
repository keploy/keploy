package replay

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

// TestLegacyUntaggedDiskLookup_RepeatedEqualGETAdvancesPastOwnUsed verifies
// that pre-lifetime-tag repeated equal HTTP GET recordings (e.g. a rate
// refresh recorded in test-1 = 1.10, test-2 = 1.12, test-4 = 1.15) serve in
// exact order without staging the entire recording set into ex.Worker:
//   - test-1 calling in its window gets 1.10 and marks mock-rate-1 claimed;
//   - a late refresh in the gap after test-2 skips mock-rate-1 and gets 1.12;
//   - a late refresh arriving inside test-3 (which owns no /rates copy)
//     advances past already-claimed copies and gets the next unused answer;
//   - ex.Worker stays empty (0 full-set staging overhead).
func TestLegacyUntaggedDiskLookup_RepeatedEqualGETAdvancesPastOwnUsed(t *testing.T) {
	const depHost = "127.0.0.1:8097"
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

	t.Run("t1_in_window_gap_gets_1_12_and_t3_in_window_gets_1_15", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")

		m1 := makeStartupLegacyHTTPGetMock("mock-rate-1", depHost, "/rates", `{"rate":"1.10"}`, "", at(1050), at(1060))
		m2 := makeStartupLegacyHTTPGetMock("mock-rate-2", depHost, "/rates", `{"rate":"1.12"}`, "", at(2050), at(2060))
		m3 := makeStartupLegacyHTTPGetMock("mock-rate-3", depHost, "/rates", `{"rate":"1.15"}`, "", at(4050), at(4060))

		cases := []*models.TestCase{
			{
				Version: models.GetVersion(),
				Kind:    models.HTTP,
				Name:    "test-1",
				HTTPReq: models.HTTPReq{
					Method:    models.Method("GET"),
					URL:       "http://127.0.0.1:8080/t1",
					Header:    map[string]string{"Host": "127.0.0.1:8080"},
					Timestamp: at(1000),
				},
				HTTPResp: models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "text/plain"},
					Body:       `{"rate":"1.10"}`,
					Timestamp:  at(1200),
				},
			},
			{
				Version: models.GetVersion(),
				Kind:    models.HTTP,
				Name:    "test-2",
				HTTPReq: models.HTTPReq{
					Method:    models.Method("GET"),
					URL:       "http://127.0.0.1:8080/t2",
					Header:    map[string]string{"Host": "127.0.0.1:8080"},
					Timestamp: at(2000),
				},
				HTTPResp: models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "text/plain"},
					Body:       "ok-2",
					Timestamp:  at(2200),
				},
			},
			{
				Version: models.GetVersion(),
				Kind:    models.HTTP,
				Name:    "test-3",
				HTTPReq: models.HTTPReq{
					Method:    models.Method("GET"),
					URL:       "http://127.0.0.1:8080/t3",
					Header:    map[string]string{"Host": "127.0.0.1:8080"},
					Timestamp: at(3000),
				},
				HTTPResp: models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "text/plain"},
					Body:       `{"rate":"1.15"}`,
					Timestamp:  at(3200),
				},
			},
		}
		mappingTests := []models.MappedTestCase{
			{ID: "test-1", Mocks: []models.MockEntry{{Name: m1.Name, Kind: string(models.HTTP)}}},
			{ID: "test-2", Mocks: []models.MockEntry{{Name: m2.Name, Kind: string(models.HTTP)}}},
			{ID: "test-3", Mocks: nil},
			{ID: "test-4", Mocks: []models.MockEntry{{Name: m3.Name, Kind: string(models.HTTP)}}},
		}

		var (
			mu                   sync.Mutex
			t1Ans, gapAns, t3Ans string
			t1Err, gapErr, t3Err error
			agent                *startupManagedAgent
		)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.Header()["Date"] = nil
			switch r.URL.Path {
			case "/t1":
				_, body, err := callGETThroughStrictHTTP(r.Context(), agent.mm, depHost, "/rates")
				mu.Lock()
				t1Ans, t1Err = body, err
				mu.Unlock()
				if err != nil {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, body)
			case "/t2":
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "ok-2")
			case "/t3":
				_, body, err := callGETThroughStrictHTTP(r.Context(), agent.mm, depHost, "/rates")
				mu.Lock()
				t3Ans, t3Err = body, err
				mu.Unlock()
				if err != nil {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, body)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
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

		h := newTmplHarness(t, &tmplConf{}, cases, func(c *config.Config) {
			c.Test.StrictMockWindow = true
		})
		h.r.mockDB = &startupSplitMockDB{
			prMockDB:   &prMockDB{},
			unfiltered: []*models.Mock{m1, m2, m3},
		}
		h.r.mappingDB = &shMappingDB{
			prMappingDB: &prMappingDB{},
			mapping: &models.Mapping{
				TestSetID: "test-set-0",
				Source:    "recording",
				TestCases: mappingTests,
			},
		}
		agent = newStartupManagedAgent(t, h.r.instrumentation.(*prInstr), nil, func(ctx context.Context, mm *proxyPkg.MockManager, gapIdx int) {
			if gapIdx == 2 {
				_, body, err := callGETThroughStrictHTTP(ctx, mm, depHost, "/rates")
				mu.Lock()
				gapAns, gapErr = body, err
				mu.Unlock()
			}
		})
		h.r.instrumentation = agent
		h.r.hookImpl = &seenHooks{TestHooks: newHooks(prLogger(), h.r.config, agent, false)}

		h.run(t)

		if len(h.r.exact.staged()) != 0 {
			t.Fatalf("ex.Worker must stay empty (no full-set staging), got %d entries", len(h.r.exact.staged()))
		}
		mu.Lock()
		gotT1, errT1 := t1Ans, t1Err
		gotGap, errGap := gapAns, gapErr
		gotT3, errT3 := t3Ans, t3Err
		mu.Unlock()

		if errT1 != nil || gotT1 != `{"rate":"1.10"}` {
			t.Fatalf("test-1 in-window call = (%q, %v), want 1.10", gotT1, errT1)
		}
		if errGap != nil || gotGap != `{"rate":"1.12"}` {
			t.Fatalf("gap call after test-2 = (%q, %v), want 1.12 (must advance past mock-rate-1)", gotGap, errGap)
		}
		if errT3 != nil || gotT3 != `{"rate":"1.15"}` {
			t.Fatalf("test-3 in-window miss = (%q, %v), want 1.15 (must advance past mock-rate-1 and mock-rate-2)", gotT3, errT3)
		}
		for _, tc := range cases {
			res := h.result(t, tc.Name)
			if res.Status != models.TestStatusPassed {
				t.Fatalf("test %s status = %s, want PASSED", tc.Name, res.Status)
			}
		}
	})

	t.Run("stated_lifetime_and_proven_refuse_open_test_cross_test_lookup", func(t *testing.T) {
		for _, tc := range []struct {
			name           string
			proven         string
			statedLifetime string
		}{
			{name: "stated_per_test", proven: "", statedLifetime: models.MetadataLifetimePerTest},
			{name: "proven_on_untagged", proven: "1", statedLifetime: ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv(provenswitch.Env, tc.proven)
				mOther := makeStartupLegacyHTTPGetMock("mock-other", depHost, "/secret", "secret-val", tc.statedLifetime, at(2050), at(2060))
				cases := []*models.TestCase{
					{
						Version: models.GetVersion(),
						Kind:    models.HTTP,
						Name:    "test-1",
						HTTPReq: models.HTTPReq{
							Method:    models.Method("GET"),
							URL:       "http://127.0.0.1:8080/t1",
							Header:    map[string]string{"Host": "127.0.0.1:8080"},
							Timestamp: at(1000),
						},
						HTTPResp: models.HTTPResp{
							StatusCode: 200,
							Header:     map[string]string{"Content-Type": "text/plain"},
							Body:       "refused",
							Timestamp:  at(1200),
						},
					},
				}
				mappingTests := []models.MappedTestCase{
					{ID: "test-1", Mocks: nil},
					{ID: "test-2", Mocks: []models.MockEntry{{Name: mOther.Name, Kind: string(models.HTTP)}}},
				}

				var (
					mu      sync.Mutex
					gotCode int
					gotBody string
					gotErr  error
					agent   *startupManagedAgent
				)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					code, body, err := callGETThroughStrictHTTP(r.Context(), agent.mm, depHost, "/secret")
					mu.Lock()
					gotCode, gotBody, gotErr = code, body, err
					mu.Unlock()
					w.Header().Set("Content-Type", "text/plain")
					w.Header()["Date"] = nil
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, "refused")
				}))
				defer srv.Close()

				appHost := strings.TrimPrefix(srv.URL, "http://")
				cases[0].HTTPReq.URL = srv.URL + "/t1"
				cases[0].HTTPReq.Header["Host"] = appHost

				var filtered, unfiltered []*models.Mock
				if mOther.TestModeInfo.Lifetime == models.LifetimeSession {
					unfiltered = []*models.Mock{mOther}
				} else {
					filtered = []*models.Mock{mOther}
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
				agent = newStartupManagedAgent(t, h.r.instrumentation.(*prInstr), nil, nil)
				h.r.instrumentation = agent
				h.r.hookImpl = &seenHooks{TestHooks: newHooks(prLogger(), h.r.config, agent, false)}

				h.run(t)

				mu.Lock()
				c, b, e := gotCode, gotBody, gotErr
				mu.Unlock()
				if e == nil && c == 200 && b == "secret-val" {
					t.Fatalf("cross-test read unexpectedly succeeded: code=%d body=%q", c, b)
				}
			})
		}
	})
}

// TestLegacyUntaggedDiskLookup_10kPadBoundedBudgetZeroWorkerStaging proves that
// with 10,000 untagged pad recordings under a tight 1 MiB resident budget:
//   - ex.Worker stays empty (0 recordings staged into worker memory);
//   - startup lookup finds the target recording past entry #10,000 cleanly;
//   - gap lookup finds a second target recording cleanly;
//   - pruning retains ONLY the consumed target + own recordings and 0 of the
//     10,000 unused pad recordings.
func TestLegacyUntaggedDiskLookup_10kPadBoundedBudgetZeroWorkerStaging(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	t.Setenv("KEPLOY_MOCK_RESIDENT_BUDGET", "1MiB")

	const depHost = "127.0.0.1:8097"
	const padCount = 10000
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

	cases := []*models.TestCase{
		{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    "test-1",
			HTTPReq: models.HTTPReq{
				Method:    models.Method("GET"),
				URL:       "http://127.0.0.1:8080/t1",
				Header:    map[string]string{"Host": "127.0.0.1:8080"},
				Timestamp: at(1000),
			},
			HTTPResp: models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "text/plain"},
				Body:       "own-1|boot-ok",
				Timestamp:  at(1200),
			},
		},
		{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    "test-2",
			HTTPReq: models.HTTPReq{
				Method:    models.Method("GET"),
				URL:       "http://127.0.0.1:8080/t2",
				Header:    map[string]string{"Host": "127.0.0.1:8080"},
				Timestamp: at(2000),
			},
			HTTPResp: models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "text/plain"},
				Body:       "own-2|gap-ok",
				Timestamp:  at(2200),
			},
		},
	}

	mocks := make([]*models.Mock, 0, padCount+4)
	t1Entries := []models.MockEntry{{Name: "mock-own-1", Kind: string(models.HTTP)}}
	mocks = append(mocks, makeStartupLegacyHTTPGetMock("mock-own-1", depHost, "/own/1", "own-1", "", at(1020), at(1030)))

	t2Entries := make([]models.MockEntry, 0, padCount+3)
	mocks = append(mocks, makeStartupLegacyHTTPGetMock("mock-own-2", depHost, "/own/2", "own-2", "", at(2020), at(2030)))
	t2Entries = append(t2Entries, models.MockEntry{Name: "mock-own-2", Kind: string(models.HTTP)})

	padBase := at(2040)
	for p := 0; p < padCount; p++ {
		padName := fmt.Sprintf("mock-pad-%05d", p)
		ts := padBase.Add(time.Duration(p) * 10 * time.Nanosecond)
		mocks = append(mocks, makeStartupLegacyHTTPGetMock(padName, depHost, fmt.Sprintf("/pad/%d", p), fmt.Sprintf("pad-%d", p), "", ts, ts.Add(time.Nanosecond)))
		t2Entries = append(t2Entries, models.MockEntry{Name: padName, Kind: string(models.HTTP)})
	}
	// Place both targets AFTER all 10,000 pad recordings.
	mocks = append(mocks, makeStartupLegacyHTTPGetMock("mock-boot-target", depHost, "/cfg/boot", "boot-ok", "", at(2150), at(2160)))
	t2Entries = append(t2Entries, models.MockEntry{Name: "mock-boot-target", Kind: string(models.HTTP)})
	mocks = append(mocks, makeStartupLegacyHTTPGetMock("mock-gap-target", depHost, "/cfg/gap", "gap-ok", "", at(2170), at(2180)))
	t2Entries = append(t2Entries, models.MockEntry{Name: "mock-gap-target", Kind: string(models.HTTP)})

	var (
		mu              sync.Mutex
		bootVal, gapVal string
		bootErr, gapErr error
		agent           *startupManagedAgent
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header()["Date"] = nil
		if r.URL.Path == "/t1" {
			_, own, err := callGETThroughStrictHTTP(r.Context(), agent.mm, depHost, "/own/1")
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			mu.Lock()
			bv := bootVal
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, own+"|"+bv)
			return
		}
		_, own, err := callGETThroughStrictHTTP(r.Context(), agent.mm, depHost, "/own/2")
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		mu.Lock()
		gv := gapVal
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, own+"|"+gv)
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

	h := newTmplHarness(t, &tmplConf{}, cases, func(c *config.Config) {
		c.Test.StrictMockWindow = true
	})
	h.r.mockDB = &startupSplitMockDB{prMockDB: &prMockDB{}, unfiltered: mocks}
	h.r.mappingDB = &shMappingDB{
		prMappingDB: &prMappingDB{},
		mapping: &models.Mapping{
			TestSetID: "test-set-0",
			Source:    "recording",
			TestCases: []models.MappedTestCase{
				{ID: "test-1", Mocks: t1Entries},
				{ID: "test-2", Mocks: t2Entries},
			},
		},
	}
	agent = newStartupManagedAgent(
		t,
		h.r.instrumentation.(*prInstr),
		func(ctx context.Context, mm *proxyPkg.MockManager) {
			_, body, err := callGETThroughStrictHTTP(ctx, mm, depHost, "/cfg/boot")
			mu.Lock()
			bootVal, bootErr = body, err
			mu.Unlock()
		},
		func(ctx context.Context, mm *proxyPkg.MockManager, gapIdx int) {
			if gapIdx == 1 {
				_, body, err := callGETThroughStrictHTTP(ctx, mm, depHost, "/cfg/gap")
				mu.Lock()
				gapVal, gapErr = body, err
				mu.Unlock()
			}
		},
	)
	h.r.instrumentation = agent
	h.r.hookImpl = &seenHooks{TestHooks: newHooks(prLogger(), h.r.config, agent, false)}

	h.run(t)

	if len(h.r.exact.staged()) != 0 {
		t.Fatalf("ex.Worker must stay empty on 10k untagged set, got %d", len(h.r.exact.staged()))
	}
	mu.Lock()
	bv, be := bootVal, bootErr
	gv, ge := gapVal, gapErr
	mu.Unlock()
	if be != nil || bv != "boot-ok" {
		t.Fatalf("10k startup lookup = (%q, %v), want boot-ok", bv, be)
	}
	if ge != nil || gv != "gap-ok" {
		t.Fatalf("10k gap lookup = (%q, %v), want gap-ok", gv, ge)
	}
	for _, tc := range cases {
		res := h.result(t, tc.Name)
		if res.Status != models.TestStatusPassed {
			t.Fatalf("test %s status = %s, want PASSED", tc.Name, res.Status)
		}
	}

	consumed := agent.mm.GetPersistentConsumed()
	for _, want := range []string{"mock-own-1", "mock-own-2", "mock-boot-target", "mock-gap-target"} {
		if _, ok := consumed[want]; !ok {
			t.Fatalf("expected %s in GetPersistentConsumed", want)
		}
	}
	if len(consumed) != 4 {
		t.Fatalf("consumed count = %d, want 4 (0 of 10,000 pad mocks consumed)", len(consumed))
	}
}
