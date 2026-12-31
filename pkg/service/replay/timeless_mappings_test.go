package replay

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type timelessMappingDB struct {
	mapping *models.Mapping
	startup []models.MockEntry
}

func (d *timelessMappingDB) Insert(_ context.Context, _ *models.Mapping) error {
	return nil
}

func (d *timelessMappingDB) GetStartup(_ context.Context, _ string) ([]models.MockEntry, error) {
	if d == nil {
		return nil, nil
	}
	return d.startup, nil
}

func (d *timelessMappingDB) Exists(_ context.Context, _ string) (bool, error) {
	return d != nil && d.mapping != nil, nil
}

func (d *timelessMappingDB) Get(_ context.Context, _ string) (map[string][]models.MockEntry, bool, error) {
	if d == nil || d.mapping == nil {
		return nil, false, nil
	}
	out := make(map[string][]models.MockEntry, len(d.mapping.TestCases))
	for _, tc := range d.mapping.TestCases {
		out[tc.ID] = tc.Mocks
	}
	return out, len(out) > 0, nil
}

func (d *timelessMappingDB) GetMapping(_ context.Context, _ string) (*models.Mapping, error) {
	if d == nil {
		return nil, nil
	}
	return d.mapping, nil
}

// TestTimelessMocks_AssignedFromKeployTestMappings proves both parts of
// timeless-mock replay:
//  1. With mappings.yaml (source: keploy test, source: keploy record, or no
//     source), recordings without timestamps belong to the test named in
//     mappings.yaml; timed recordings remain window-governed and mixed sets
//     preserve relative file order; another test's timeless mock is refused.
//  2. Without mappings.yaml, when ALL data-plane recordings lack timestamps,
//     they are served in recorded order as one-shot candidates across tests
//     while unrecorded calls are still refused; when only SOME recordings lack
//     timestamps, those stay outside every test and timed ones stay on windows.
func TestTimelessMocks_AssignedFromKeployTestMappings(t *testing.T) {
	const host = "svc.timeless-mapping.example"
	base := time.Date(2026, 12, 26, 7, 0, 0, 0, time.UTC)
	ms := func(v float64) time.Time { return base.Add(time.Duration(v * float64(time.Millisecond))) }

	mk := func(name, path, respBody string, at, res time.Time) *models.Mock {
		m := recordedHTTPMock(name, host, path, respBody, at)
		m.Spec.ReqTimestampMock = at
		m.Spec.ResTimestampMock = res
		return m
	}

	for _, mode := range []string{"", "1"} {
		label := "default_proven_off"
		if mode == "1" {
			label = "proven_on"
		}

		t.Run("all_timeless_keploy_test_source_"+label, func(t *testing.T) {
			t.Setenv(provenswitch.Env, mode)
			var instr *realExactHTTPInstr
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/widgets/", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					status, body, err := instr.callUpstreamThroughStrictHTTP(r.Context(), host, r.URL.Path)
					if err != nil || status != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("upstream_err:%d:%v", status, err))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, body)
				})
			})

			t1 := tmplCase(1, app.addr, http.MethodGet, "/widgets/1", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"widget":"alpha"}`, nil))
			t2 := tmplCase(2, app.addr, http.MethodGet, "/widgets/2", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"widget":"beta"}`, nil))
			t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(10), ms(40)
			t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(60), ms(90)

			mocks := []*models.Mock{
				mk("mock-1", "/widgets/1", `{"widget":"alpha"}`, time.Time{}, time.Time{}),
				mk("mock-2", "/widgets/2", `{"widget":"beta"}`, time.Time{}, time.Time{}),
			}

			cases := []*models.TestCase{t1, t2}
			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &prMockDB{filtered: mocks}
			h.r.mappingDB = &timelessMappingDB{
				mapping: &models.Mapping{
					TestSetID: "test-set-0",
					Source:    models.MappingSourceKeployTest,
					TestCases: []models.MappedTestCase{
						{ID: t1.Name, Mocks: []models.MockEntry{{Name: "mock-1", Kind: "Http"}}},
						{ID: t2.Name, Mocks: []models.MockEntry{{Name: "mock-2", Kind: "Http"}}},
					},
				},
			}
			instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			t.Cleanup(func() { instr.mm.Close() })
			instr.cases = cases
			h.r.instrumentation = instr
			h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

			h.run(t)

			for _, tc := range cases {
				res := h.result(t, tc.Name)
				if res.Status != models.TestStatusPassed {
					t.Fatalf("mode=%q %s failed: status=%s body=%q", mode, tc.Name, res.Status, res.Res.Body)
				}
			}
		})

		t.Run("mixed_timed_and_timeless_preserves_order_"+label, func(t *testing.T) {
			t.Setenv(provenswitch.Env, mode)
			var instr *realExactHTTPInstr
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/pair", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					s1, b1, e1 := instr.callUpstreamThroughStrictHTTP(r.Context(), host, "/step")
					if e1 != nil || s1 != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("step1_err:%d:%v", s1, e1))
						return
					}
					s2, b2, e2 := instr.callUpstreamThroughStrictHTTP(r.Context(), host, "/step")
					if e2 != nil || s2 != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("step2_err:%d:%v", s2, e2))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"a":`+b1+`,"b":`+b2+`}`)
				})
			})

			t1 := tmplCase(1, app.addr, http.MethodGet, "/pair", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"a":{"v":1},"b":{"v":2}}`, nil))
			t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(10), ms(60)

			// mock-1 has zeroed timestamps (from file); mock-2 has valid timestamps (from window).
			mocks := []*models.Mock{
				mk("mock-1", "/step", `{"v":1}`, time.Time{}, time.Time{}),
				mk("mock-2", "/step", `{"v":2}`, ms(30), ms(35)),
			}

			cases := []*models.TestCase{t1}
			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &prMockDB{filtered: mocks}
			h.r.mappingDB = &timelessMappingDB{
				mapping: &models.Mapping{
					TestSetID: "test-set-0",
					Source:    models.MappingSourceKeployTest,
					TestCases: []models.MappedTestCase{
						{
							ID: t1.Name,
							Mocks: []models.MockEntry{
								{Name: "mock-1", Kind: "Http"},
								{Name: "mock-2", Kind: "Http"},
							},
						},
					},
				},
			}
			instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			t.Cleanup(func() { instr.mm.Close() })
			instr.cases = cases
			h.r.instrumentation = instr
			h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

			h.run(t)

			res := h.result(t, t1.Name)
			if res.Status != models.TestStatusPassed {
				t.Fatalf("mode=%q mixed timed/timeless failed: status=%s body=%q", mode, res.Status, res.Res.Body)
			}
		})

		t.Run("nofile_all_timeless_served_in_order_and_refuses_unrecorded_"+label, func(t *testing.T) {
			t.Setenv(provenswitch.Env, mode)
			var instr *realExactHTTPInstr
			var unrecStatus int
			var unrecBody string
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/step", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					status, body, err := instr.callUpstreamThroughStrictHTTP(r.Context(), host, "/step")
					if err != nil || status != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("upstream_err:%d:%v", status, err))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, body)
				})
				mux.HandleFunc("/unrecorded", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					status, body, err := instr.callUpstreamThroughStrictHTTP(r.Context(), host, "/unrecorded")
					unrecStatus = status
					unrecBody = body
					if err != nil || status != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("refused:%d", status))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, body)
				})
			})

			t1 := tmplCase(1, app.addr, http.MethodGet, "/step", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"v":1}`, nil))
			t2 := tmplCase(2, app.addr, http.MethodGet, "/step", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"v":2}`, nil))
			t3 := tmplCase(3, app.addr, http.MethodGet, "/unrecorded", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"v":99}`, nil))
			t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(10), ms(40)
			t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(60), ms(90)
			t3.HTTPReq.Timestamp, t3.HTTPResp.Timestamp = ms(110), ms(140)

			// Intentionally stored out of numeric order to verify recorded-number order.
			mocks := []*models.Mock{
				mk("mock-2", "/step", `{"v":2}`, time.Time{}, time.Time{}),
				mk("mock-1", "/step", `{"v":1}`, time.Time{}, time.Time{}),
			}

			cases := []*models.TestCase{t1, t2, t3}
			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &prMockDB{filtered: mocks}
			h.r.mappingDB = nil
			instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			t.Cleanup(func() { instr.mm.Close() })
			instr.cases = cases
			h.r.instrumentation = instr
			h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

			h.run(t)

			for _, tc := range []*models.TestCase{t1, t2} {
				res := h.result(t, tc.Name)
				if res.Status != models.TestStatusPassed {
					t.Fatalf("mode=%q %s failed: status=%s body=%q", mode, tc.Name, res.Status, res.Res.Body)
				}
			}
			res3 := h.result(t, t3.Name)
			if res3.Status == models.TestStatusPassed || unrecStatus == http.StatusOK {
				t.Fatalf("mode=%q unrecorded call must be refused: status=%s upstreamStatus=%d body=%q", mode, res3.Status, unrecStatus, unrecBody)
			}
		})
	}

	t.Run("nofile_partial_timeless_stays_outside", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		var instr *realExactHTTPInstr
		var t2Body string
		app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
			mux.HandleFunc("/widgets/", func(w http.ResponseWriter, r *http.Request) {
				a.record(r)
				status, body, err := instr.callUpstreamThroughStrictHTTP(r.Context(), host, r.URL.Path)
				if r.URL.Path == "/widgets/2" {
					t2Body = body
				}
				if err != nil || status != http.StatusOK {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, fmt.Sprintf("refused:%d", status))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, body)
			})
		})

		t1 := tmplCase(1, app.addr, http.MethodGet, "/widgets/1", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"widget":"alpha"}`, nil))
		t2 := tmplCase(2, app.addr, http.MethodGet, "/widgets/2", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"widget":"beta"}`, nil))
		t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(10), ms(40)
		t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(60), ms(90)

		// mock-1 has timestamps; mock-2 has none. Without mappings.yaml,
		// partial timeless recordings stay outside every test.
		mocks := []*models.Mock{
			mk("mock-1", "/widgets/1", `{"widget":"alpha"}`, ms(20), ms(25)),
			mk("mock-2", "/widgets/2", `{"widget":"beta"}`, time.Time{}, time.Time{}),
		}
		cases := []*models.TestCase{t1, t2}
		h := newTmplHarness(t, &tmplConf{}, cases, nil)
		h.r.mockDB = &prMockDB{filtered: mocks}
		h.r.mappingDB = nil
		instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
		t.Cleanup(func() { instr.mm.Close() })
		instr.cases = cases
		h.r.instrumentation = instr
		h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

		h.run(t)

		if res1 := h.result(t, t1.Name); res1.Status != models.TestStatusPassed {
			t.Fatalf("timed test-1 must pass: status=%s body=%q", res1.Status, res1.Res.Body)
		}
		if res2 := h.result(t, t2.Name); res2.Status == models.TestStatusPassed || t2Body == `{"widget":"beta"}` {
			t.Fatalf("partial timeless mock without mappings.yaml must stay outside test-2: status=%s body=%q", res2.Status, t2Body)
		}
	})

	t.Run("timed_mocks_still_governed_by_windows", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		var instr *realExactHTTPInstr
		app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
			mux.HandleFunc("/widgets/", func(w http.ResponseWriter, r *http.Request) {
				a.record(r)
				status, body, err := instr.callUpstreamThroughStrictHTTP(r.Context(), host, r.URL.Path)
				if err != nil || status != http.StatusOK {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, fmt.Sprintf("upstream_err:%d:%v", status, err))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, body)
			})
		})

		t1 := tmplCase(1, app.addr, http.MethodGet, "/widgets/1", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"widget":"alpha"}`, nil))
		t2 := tmplCase(2, app.addr, http.MethodGet, "/widgets/2", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"widget":"beta"}`, nil))
		t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(10), ms(40)
		t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(60), ms(90)

		mocks := []*models.Mock{
			mk("mock-1", "/widgets/1", `{"widget":"alpha"}`, ms(20), ms(25)),
			mk("mock-2", "/widgets/2", `{"widget":"beta"}`, ms(70), ms(75)),
		}
		cases := []*models.TestCase{t1, t2}
		h := newTmplHarness(t, &tmplConf{}, cases, nil)
		h.r.mockDB = &prMockDB{filtered: mocks}
		h.r.mappingDB = &timelessMappingDB{
			mapping: &models.Mapping{
				TestSetID: "test-set-0",
				Source:    models.MappingSourceKeployTest,
				TestCases: []models.MappedTestCase{
					{ID: t1.Name, Mocks: []models.MockEntry{{Name: "mock-2", Kind: "Http"}}},
					{ID: t2.Name, Mocks: []models.MockEntry{{Name: "mock-1", Kind: "Http"}}},
				},
			},
		}
		instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
		t.Cleanup(func() { instr.mm.Close() })
		instr.cases = cases
		h.r.instrumentation = instr
		h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

		h.run(t)

		for _, tc := range cases {
			res := h.result(t, tc.Name)
			if res.Status != models.TestStatusPassed {
				t.Fatalf("timed mock %s failed when keployTestMappings disagreed: status=%s body=%q", tc.Name, res.Status, res.Res.Body)
			}
		}
	})

	t.Run("only_other_test_has_timeless_mock_refused", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		var instr *realExactHTTPInstr
		var t2Body string
		app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
			mux.HandleFunc("/secret", func(w http.ResponseWriter, r *http.Request) {
				a.record(r)
				status, body, err := instr.callUpstreamThroughStrictHTTP(r.Context(), host, "/secret")
				t2Body = body
				if err != nil || status != http.StatusOK {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, fmt.Sprintf("refused:%d", status))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, body)
			})
		})

		t1 := tmplCase(1, app.addr, http.MethodGet, "/secret", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"owner":"t1"}`, nil))
		t2 := tmplCase(2, app.addr, http.MethodGet, "/secret", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"owner":"t2"}`, nil))
		t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(10), ms(40)
		t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(60), ms(90)

		mocks := []*models.Mock{
			mk("mock-t1-only", "/secret", `{"owner":"t1"}`, time.Time{}, time.Time{}),
		}

		cases := []*models.TestCase{t1, t2}
		h := newTmplHarness(t, &tmplConf{}, cases, nil)
		h.r.config.Test.SelectedTests = map[string][]string{"test-set-0": {t2.Name}}
		h.r.mockDB = &prMockDB{filtered: mocks}
		h.r.mappingDB = &timelessMappingDB{
			mapping: &models.Mapping{
				TestSetID: "test-set-0",
				Source:    models.MappingSourceKeployTest,
				TestCases: []models.MappedTestCase{
					{ID: t1.Name, Mocks: []models.MockEntry{{Name: "mock-t1-only", Kind: "Http"}}},
				},
			},
		}
		instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
		t.Cleanup(func() { instr.mm.Close() })
		instr.cases = cases
		h.r.instrumentation = instr
		h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

		h.run(t)

		res := h.result(t, t2.Name)
		if res.Status == models.TestStatusPassed || t2Body == `{"owner":"t1"}` {
			t.Fatalf("test-2 wrongly received test-1's timeless mock: status=%s body=%q", res.Status, t2Body)
		}
	})

	t.Run("disable_mapping_mixed_does_not_assign_from_file", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		var instr *realExactHTTPInstr
		var t2Body string
		app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
			mux.HandleFunc("/widgets/", func(w http.ResponseWriter, r *http.Request) {
				a.record(r)
				status, body, err := instr.callUpstreamThroughStrictHTTP(r.Context(), host, r.URL.Path)
				if r.URL.Path == "/widgets/2" {
					t2Body = body
				}
				if err != nil || status != http.StatusOK {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, fmt.Sprintf("refused:%d", status))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, body)
			})
		})
		t1 := tmplCase(1, app.addr, http.MethodGet, "/widgets/1", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"widget":"alpha"}`, nil))
		t2 := tmplCase(2, app.addr, http.MethodGet, "/widgets/2", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"widget":"beta"}`, nil))
		t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(10), ms(40)
		t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(60), ms(90)
		mocks := []*models.Mock{
			mk("mock-1", "/widgets/1", `{"widget":"alpha"}`, ms(20), ms(25)),
			mk("mock-2", "/widgets/2", `{"widget":"beta"}`, time.Time{}, time.Time{}),
		}
		cases := []*models.TestCase{t1, t2}
		h := newTmplHarness(t, &tmplConf{}, cases, nil)
		h.r.config.DisableMapping = true
		h.r.mockDB = &prMockDB{filtered: mocks}
		h.r.mappingDB = &timelessMappingDB{
			mapping: &models.Mapping{
				TestSetID: "test-set-0",
				Source:    models.MappingSourceKeployTest,
				TestCases: []models.MappedTestCase{
					{ID: t1.Name, Mocks: []models.MockEntry{{Name: "mock-1", Kind: "Http"}}},
					{ID: t2.Name, Mocks: []models.MockEntry{{Name: "mock-2", Kind: "Http"}}},
				},
			},
		}
		instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
		t.Cleanup(func() { instr.mm.Close() })
		instr.cases = cases
		h.r.instrumentation = instr
		h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

		h.run(t)

		if res1 := h.result(t, t1.Name); res1.Status != models.TestStatusPassed {
			t.Fatalf("timed test-1 must pass: status=%s body=%q", res1.Status, res1.Res.Body)
		}
		if res2 := h.result(t, t2.Name); res2.Status == models.TestStatusPassed || t2Body == `{"widget":"beta"}` {
			t.Fatalf("disableMapping=true must not read mappings.yaml: status=%s body=%q", res2.Status, t2Body)
		}
	})

	for _, src := range []string{"", "keploy record"} {
		srcName := "no_source"
		if src != "" {
			srcName = "keploy_record_source"
		}
		t.Run("all_timeless_"+srcName, func(t *testing.T) {
			t.Setenv(provenswitch.Env, "")
			var instr *realExactHTTPInstr
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/widgets/", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					status, body, err := instr.callUpstreamThroughStrictHTTP(r.Context(), host, r.URL.Path)
					if err != nil || status != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("upstream_err:%d:%v", status, err))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, body)
				})
			})
			t1 := tmplCase(1, app.addr, http.MethodGet, "/widgets/1", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"widget":"alpha"}`, nil))
			t2 := tmplCase(2, app.addr, http.MethodGet, "/widgets/2", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"widget":"beta"}`, nil))
			t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(10), ms(40)
			t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(60), ms(90)
			mocks := []*models.Mock{
				mk("mock-1", "/widgets/1", `{"widget":"alpha"}`, time.Time{}, time.Time{}),
				mk("mock-2", "/widgets/2", `{"widget":"beta"}`, time.Time{}, time.Time{}),
			}
			cases := []*models.TestCase{t1, t2}
			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &prMockDB{filtered: mocks}
			h.r.mappingDB = &timelessMappingDB{
				mapping: &models.Mapping{
					TestSetID: "test-set-0",
					Source:    src,
					TestCases: []models.MappedTestCase{
						{ID: t1.Name, Mocks: []models.MockEntry{{Name: "mock-1", Kind: "Http"}}},
						{ID: t2.Name, Mocks: []models.MockEntry{{Name: "mock-2", Kind: "Http"}}},
					},
				},
			}
			instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			t.Cleanup(func() { instr.mm.Close() })
			instr.cases = cases
			h.r.instrumentation = instr
			h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

			h.run(t)

			for _, tc := range cases {
				res := h.result(t, tc.Name)
				if res.Status != models.TestStatusPassed {
					t.Fatalf("source=%q %s failed: status=%s body=%q", src, tc.Name, res.Status, res.Res.Body)
				}
			}
		})
	}

	t.Run("keploy_test_source_omitted_and_empty_test_gets_unowned_timeless_mocks", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		var instr *realExactHTTPInstr
		app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
			mux.HandleFunc("/widgets/", func(w http.ResponseWriter, r *http.Request) {
				a.record(r)
				status, body, err := instr.callUpstreamThroughStrictHTTP(r.Context(), host, r.URL.Path)
				if err != nil || status != http.StatusOK {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, fmt.Sprintf("upstream_err:%d:%v", status, err))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, body)
			})
		})

		t1 := tmplCase(1, app.addr, http.MethodGet, "/widgets/1", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"widget":"alpha"}`, nil))
		t2 := tmplCase(2, app.addr, http.MethodGet, "/widgets/2", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"widget":"beta"}`, nil))
		t3 := tmplCase(3, app.addr, http.MethodGet, "/widgets/3", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"widget":"gamma"}`, nil))
		t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(10), ms(40)
		t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(60), ms(90)
		t3.HTTPReq.Timestamp, t3.HTTPResp.Timestamp = ms(110), ms(140)

		mocks := []*models.Mock{
			mk("mock-1", "/widgets/1", `{"widget":"alpha"}`, time.Time{}, time.Time{}),
			mk("mock-2", "/widgets/2", `{"widget":"beta"}`, time.Time{}, time.Time{}),
			mk("mock-3", "/widgets/3", `{"widget":"gamma"}`, time.Time{}, time.Time{}),
		}
		cases := []*models.TestCase{t1, t2, t3}
		h := newTmplHarness(t, &tmplConf{}, cases, nil)
		h.r.mockDB = &prMockDB{filtered: mocks}
		// t1 is listed; t2 is omitted (e.g. failed on run 1); t3 has empty entry.
		h.r.mappingDB = &timelessMappingDB{
			mapping: &models.Mapping{
				TestSetID: "test-set-0",
				Source:    models.MappingSourceKeployTest,
				TestCases: []models.MappedTestCase{
					{ID: t1.Name, Mocks: []models.MockEntry{{Name: "mock-1", Kind: "Http"}}},
					{ID: t3.Name, Mocks: nil},
				},
			},
		}
		instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
		t.Cleanup(func() { instr.mm.Close() })
		instr.cases = cases
		h.r.instrumentation = instr
		h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

		h.run(t)

		for _, tc := range cases {
			res := h.result(t, tc.Name)
			if res.Status != models.TestStatusPassed {
				t.Fatalf("%s failed when omitted/empty in keploy test mappings.yaml: status=%s body=%q", tc.Name, res.Status, res.Res.Body)
			}
		}
	})

	t.Run("all_timeless_no_source_and_keploy_record_omitted_test_gets_unowned_mock", func(t *testing.T) {
		for _, src := range []string{"", "keploy record"} {
			t.Run("src="+src, func(t *testing.T) {
				t.Setenv(provenswitch.Env, "")
				var instr *realExactHTTPInstr
				app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
					mux.HandleFunc("/widgets/", func(w http.ResponseWriter, r *http.Request) {
						a.record(r)
						status, body, err := instr.callUpstreamThroughStrictHTTP(r.Context(), host, r.URL.Path)
						if err != nil || status != http.StatusOK {
							w.WriteHeader(http.StatusBadGateway)
							_, _ = io.WriteString(w, fmt.Sprintf("upstream_err:%d:%v", status, err))
							return
						}
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusOK)
						_, _ = io.WriteString(w, body)
					})
				})

				t1 := tmplCase(1, app.addr, http.MethodGet, "/widgets/1", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"widget":"alpha"}`, nil))
				t2 := tmplCase(2, app.addr, http.MethodGet, "/widgets/2", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"widget":"beta"}`, nil))
				t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(10), ms(40)
				t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(60), ms(90)

				mocks := []*models.Mock{
					mk("mock-1", "/widgets/1", `{"widget":"alpha"}`, time.Time{}, time.Time{}),
					mk("mock-2", "/widgets/2", `{"widget":"beta"}`, time.Time{}, time.Time{}),
				}
				cases := []*models.TestCase{t1, t2}
				h := newTmplHarness(t, &tmplConf{}, cases, nil)
				h.r.mockDB = &prMockDB{filtered: mocks}
				// t1 is mapped; t2 is omitted from mappings.yaml.
				h.r.mappingDB = &timelessMappingDB{
					mapping: &models.Mapping{
						TestSetID: "test-set-0",
						Source:    src,
						TestCases: []models.MappedTestCase{
							{ID: t1.Name, Mocks: []models.MockEntry{{Name: "mock-1", Kind: "Http"}}},
						},
					},
				}
				instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
				t.Cleanup(func() { instr.mm.Close() })
				instr.cases = cases
				h.r.instrumentation = instr
				h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

				h.run(t)

				for _, tc := range cases {
					res := h.result(t, tc.Name)
					if res.Status != models.TestStatusPassed {
						t.Fatalf("source=%q %s failed when omitted from mappings.yaml: status=%s body=%q", src, tc.Name, res.Status, res.Res.Body)
					}
				}
			})
		}
	})

	t.Run("nofile_all_timeless_staged_owners_opens_cold_cache", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		var instr *realExactHTTPInstr
		app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
			mux.HandleFunc("/config", func(w http.ResponseWriter, r *http.Request) {
				a.record(r)
				status, body, err := instr.callUpstreamThroughStrictHTTP(r.Context(), host, "/config")
				if err != nil || status != http.StatusOK {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, fmt.Sprintf("upstream_err:%d:%v", status, err))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, body)
			})
		})

		t1 := tmplCase(1, app.addr, http.MethodGet, "/config", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"env":"prod"}`, nil))
		t2 := tmplCase(2, app.addr, http.MethodGet, "/config", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"env":"prod"}`, nil))
		t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(10), ms(40)
		t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(60), ms(90)

		// Single timeless GET /config mock: t1 consumes it, t2 repeats it via
		// real ColdCacheReadPool (which only opens when stagedOwners() is non-empty).
		mocks := []*models.Mock{
			mk("mock-1", "/config", `{"env":"prod"}`, time.Time{}, time.Time{}),
		}
		cases := []*models.TestCase{t1, t2}
		h := newTmplHarness(t, &tmplConf{}, cases, nil)
		h.r.mockDB = &prMockDB{filtered: mocks}
		h.r.mappingDB = &timelessMappingDB{}
		instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
		instr.enableColdCache = true
		t.Cleanup(func() { instr.mm.Close() })
		instr.cases = cases
		h.r.instrumentation = instr
		h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

		h.run(t)

		if owners := h.r.exact.stagedOwners(); len(owners) == 0 || owners["mock-1"] != "" {
			t.Fatalf("stagedOwners() = %v, want mock-1 mapped to empty owner", owners)
		}
		for _, tc := range cases {
			res := h.result(t, tc.Name)
			if res.Status != models.TestStatusPassed {
				t.Fatalf("%s failed (cold-cache repeat on nofile all-timeless): status=%s body=%q", tc.Name, res.Status, res.Res.Body)
			}
		}
	})

	t.Run("timeless_startup_entry_promoted_to_optional_worker_scope", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		var instr *realExactHTTPInstr
		app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
			mux.HandleFunc("/call", func(w http.ResponseWriter, r *http.Request) {
				a.record(r)
				s1, b1, e1 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/boot-token", `{"client":"app"}`)
				if e1 != nil || s1 != http.StatusOK {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, fmt.Sprintf("boot_err:%d:%v", s1, e1))
					return
				}
				s2, b2, e2 := instr.callUpstreamThroughStrictHTTP(r.Context(), host, "/other")
				if e2 != nil || s2 != http.StatusOK {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, fmt.Sprintf("other_err:%d:%v", s2, e2))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `{"boot":`+b1+`,"other":`+b2+`}`)
			})
			mux.HandleFunc("/noboot", func(w http.ResponseWriter, r *http.Request) {
				a.record(r)
				s, b, e := instr.callUpstreamThroughStrictHTTP(r.Context(), host, "/other2")
				if e != nil || s != http.StatusOK {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, fmt.Sprintf("other2_err:%d:%v", s, e))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, b)
			})
		})
		t1 := tmplCase(1, app.addr, http.MethodGet, "/call", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"boot":{"token":"boot-ok"},"other":{"ok":true}}`, nil))
		t2 := tmplCase(2, app.addr, http.MethodGet, "/noboot", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"ok":2}`, nil))
		t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(10), ms(40)
		t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(60), ms(90)
		bootBody := `{"token":"boot-ok"}`
		bootMock := &models.Mock{
			Version: models.GetVersion(),
			Name:    "mock-boot",
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{"name": "Http", "type": "Http"},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method("POST"),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        "http://" + host + "/boot-token",
					Header: map[string]string{
						"Host":           host,
						"User-Agent":     "Go-http-client/1.1",
						"Content-Type":   "application/json",
						"Content-Length": "16",
					},
					Body: `{"client":"app"}`,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode:    200,
					StatusMessage: "OK",
					ProtoMajor:    1,
					ProtoMinor:    1,
					Header: map[string]string{
						"Content-Type":   "application/json",
						"Content-Length": fmt.Sprintf("%d", len(bootBody)),
					},
					Body: bootBody,
				},
			},
		}
		testMock1 := mk("mock-t1", "/other", `{"ok":true}`, time.Time{}, time.Time{})
		testMock2 := mk("mock-t2", "/other2", `{"ok":2}`, time.Time{}, time.Time{})
		cases := []*models.TestCase{t1, t2}
		h := newTmplHarness(t, &tmplConf{}, cases, nil)
		h.r.mockDB = &prMockDB{filtered: []*models.Mock{bootMock, testMock1, testMock2}}
		h.r.mappingDB = &timelessMappingDB{
			startup: []models.MockEntry{{Name: "mock-boot", Kind: "Http"}},
			mapping: &models.Mapping{
				TestSetID: "test-set-0",
				Source:    models.MappingSourceKeployTest,
				TestCases: []models.MappedTestCase{
					{ID: t1.Name, Mocks: []models.MockEntry{{Name: "mock-t1", Kind: "Http"}}},
					{ID: t2.Name, Mocks: []models.MockEntry{{Name: "mock-t2", Kind: "Http"}}},
				},
			},
		}
		instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
		t.Cleanup(func() { instr.mm.Close() })
		instr.cases = cases
		h.r.instrumentation = instr
		h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

		h.run(t)

		for _, tc := range cases {
			if res := h.result(t, tc.Name); res.Status != models.TestStatusPassed {
				t.Fatalf("%s failed with timeless POST startup mock: status=%s body=%q", tc.Name, res.Status, res.Res.Body)
			}
		}
	})

	t.Run("timeless_mock_listed_under_two_tests_served_to_both", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		var instr *realExactHTTPInstr
		app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
			mux.HandleFunc("/tenant/", func(w http.ResponseWriter, r *http.Request) {
				a.record(r)
				s1, b1, e1 := instr.callUpstreamThroughStrictHTTP(r.Context(), host, "/tenant-info")
				if e1 != nil || s1 != http.StatusOK {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, fmt.Sprintf("tenant_err:%d:%v", s1, e1))
					return
				}
				s2, b2, e2 := instr.callUpstreamThroughStrictHTTP(r.Context(), host, r.URL.Path)
				if e2 != nil || s2 != http.StatusOK {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, fmt.Sprintf("item_err:%d:%v", s2, e2))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `{"tenant":`+b1+`,"item":`+b2+`}`)
			})
		})

		t1 := tmplCase(1, app.addr, http.MethodGet, "/tenant/1", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"tenant":{"id":"acme"},"item":{"n":1}}`, nil))
		t2 := tmplCase(2, app.addr, http.MethodGet, "/tenant/2", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"tenant":{"id":"acme"},"item":{"n":2}}`, nil))
		t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(10), ms(40)
		t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(60), ms(90)

		mocks := []*models.Mock{
			mk("mock-shared", "/tenant-info", `{"id":"acme"}`, time.Time{}, time.Time{}),
			mk("mock-1", "/tenant/1", `{"n":1}`, time.Time{}, time.Time{}),
			mk("mock-2", "/tenant/2", `{"n":2}`, time.Time{}, time.Time{}),
		}
		cases := []*models.TestCase{t1, t2}
		h := newTmplHarness(t, &tmplConf{}, cases, nil)
		h.r.mockDB = &prMockDB{filtered: mocks}
		h.r.mappingDB = &timelessMappingDB{
			mapping: &models.Mapping{
				TestSetID: "test-set-0",
				Source:    models.MappingSourceKeployTest,
				TestCases: []models.MappedTestCase{
					{ID: t1.Name, Mocks: []models.MockEntry{{Name: "mock-shared", Kind: "Http"}, {Name: "mock-1", Kind: "Http"}}},
					{ID: t2.Name, Mocks: []models.MockEntry{{Name: "mock-shared", Kind: "Http"}, {Name: "mock-2", Kind: "Http"}}},
				},
			},
		}
		instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
		t.Cleanup(func() { instr.mm.Close() })
		instr.cases = cases
		h.r.instrumentation = instr
		h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

		h.run(t)

		if !slices.Contains(h.r.exact.owned[t1.Name], "mock-shared") || !slices.Contains(h.r.exact.owned[t2.Name], "mock-shared") {
			t.Fatalf("expected mock-shared assigned to both tests; t1=%v t2=%v", h.r.exact.owned[t1.Name], h.r.exact.owned[t2.Name])
		}
		for _, tc := range cases {
			if res := h.result(t, tc.Name); res.Status != models.TestStatusPassed {
				t.Fatalf("%s failed with shared timeless mapping: status=%s body=%q", tc.Name, res.Status, res.Res.Body)
			}
		}
	})
}

type timelessMockDB struct {
	*prMockDB
	unfiltered []*models.Mock
}

func (d *timelessMockDB) GetUnFilteredMocks(context.Context, string, time.Time, time.Time, map[string]bool, map[string]bool) ([]*models.Mock, error) {
	if d.prMockDB != nil && d.failReads.Load() {
		return nil, errPRMockReads
	}
	return d.unfiltered, nil
}

type timelessLifecycleInstr struct {
	*realExactHTTPInstr
	onAfterStage func(ctx context.Context)
	onAfterGap   func(ctx context.Context, gapIndex int)
	gapCount     int
}

func (a *timelessLifecycleInstr) UpdateMockParams(ctx context.Context, p models.MockFilterParams) error {
	if err := a.realExactHTTPInstr.UpdateMockParams(ctx, p); err != nil {
		return err
	}
	if ex := p.Exact; ex != nil {
		switch {
		case ex.Stage:
			if a.onAfterStage != nil {
				a.onAfterStage(ctx)
			}
		case ex.Test == "":
			a.gapCount++
			if a.onAfterGap != nil {
				a.onAfterGap(ctx, a.gapCount)
			}
		}
	}
	return nil
}

// TestTimelessMocks_LifecycleOrderingStaleMappingAndPartialNotice covers
// undated pool ordering across app start, tests, and gaps, stale mappings.yaml
// entries, and partly timed set notices.
func TestTimelessMocks_LifecycleOrderingStaleMappingAndPartialNotice(t *testing.T) {
	const host = "svc.timeless-lifecycle.example"
	base := time.Date(2026, 12, 26, 7, 0, 0, 0, time.UTC)
	ms := func(v float64) time.Time { return base.Add(time.Duration(v * float64(time.Millisecond))) }

	mkUndatedNoLifetime := func(name, method, path, reqBody, respBody string) *models.Mock {
		reqHeader := map[string]string{
			"Host":            host,
			"User-Agent":      "Go-http-client/1.1",
			"Accept-Encoding": "gzip",
			"Connection":      "close",
		}
		if method == http.MethodPost {
			reqHeader = map[string]string{
				"Host":           host,
				"User-Agent":     "Go-http-client/1.1",
				"Content-Type":   "application/json",
				"Content-Length": fmt.Sprintf("%d", len(reqBody)),
			}
		}
		m := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"operation": method,
					"name":      "Http",
					"destAddr":  host,
				},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method(method),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        path,
					Header:     reqHeader,
					Body:       reqBody,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode:    200,
					StatusMessage: "OK",
					ProtoMajor:    1,
					ProtoMinor:    1,
					Header: map[string]string{
						"Content-Type":   "application/json",
						"Content-Length": fmt.Sprintf("%d", len(respBody)),
					},
					Body: respBody,
				},
			},
		}
		m.DeriveLifetime()
		return m
	}

	for _, mode := range []string{"", "1"} {
		label := "default_proven_off"
		if mode == "1" {
			label = "proven_on"
		}

		t.Run("app_start_then_test1_uses_unused_undated_mock_"+label, func(t *testing.T) {
			t.Setenv(provenswitch.Env, mode)
			var instr *timelessLifecycleInstr
			var bootBody string
			var bootStatus int
			var bootErr error

			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/config", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					status, body, err := instr.callUpstreamThroughStrictHTTP(r.Context(), host, "/config")
					if err != nil || status != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("upstream_err:%d:%v", status, err))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, body)
				})
			})

			t1 := tmplCase(1, app.addr, http.MethodGet, "/config", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"v":2}`, nil))
			t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(10), ms(40)

			mocks := []*models.Mock{
				mkUndatedNoLifetime("mock-1", http.MethodGet, "/config", "", `{"v":1}`),
				mkUndatedNoLifetime("mock-2", http.MethodGet, "/config", "", `{"v":2}`),
			}
			cases := []*models.TestCase{t1}
			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &timelessMockDB{prMockDB: &prMockDB{}, unfiltered: mocks}
			h.r.mappingDB = nil
			baseInstr := newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			baseInstr.cases = cases
			instr = &timelessLifecycleInstr{
				realExactHTTPInstr: baseInstr,
				onAfterStage: func(ctx context.Context) {
					bootStatus, bootBody, bootErr = baseInstr.callUpstreamThroughStrictHTTP(ctx, host, "/config")
				},
			}
			t.Cleanup(func() { instr.mm.Close() })
			h.r.instrumentation = instr
			h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

			h.run(t)

			if bootErr != nil || bootStatus != http.StatusOK || bootBody != `{"v":1}` {
				t.Fatalf("mode=%q app start got status=%d body=%q err=%v, want 200 {\"v\":1}", mode, bootStatus, bootBody, bootErr)
			}
			res := h.result(t, t1.Name)
			if res.Status != models.TestStatusPassed || res.Res.Body != `{"v":2}` {
				t.Fatalf("mode=%q test-1 got status=%s body=%q, want PASSED {\"v\":2}", mode, res.Status, res.Res.Body)
			}
		})

		t.Run("test1_then_gap_then_test2_walks_all_three_undated_mocks_"+label, func(t *testing.T) {
			t.Setenv(provenswitch.Env, mode)
			var instr *timelessLifecycleInstr
			var gapBody string
			var gapStatus int
			var gapErr error

			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/config", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					status, body, err := instr.callUpstreamThroughStrictHTTP(r.Context(), host, "/config")
					if err != nil || status != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("upstream_err:%d:%v", status, err))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, body)
				})
			})

			t1 := tmplCase(1, app.addr, http.MethodGet, "/config", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"v":1}`, nil))
			t2 := tmplCase(2, app.addr, http.MethodGet, "/config", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"v":3}`, nil))
			t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(10), ms(40)
			t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(60), ms(90)

			mocks := []*models.Mock{
				mkUndatedNoLifetime("mock-1", http.MethodGet, "/config", "", `{"v":1}`),
				mkUndatedNoLifetime("mock-2", http.MethodGet, "/config", "", `{"v":2}`),
				mkUndatedNoLifetime("mock-3", http.MethodGet, "/config", "", `{"v":3}`),
			}
			cases := []*models.TestCase{t1, t2}
			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &timelessMockDB{prMockDB: &prMockDB{}, unfiltered: mocks}
			h.r.mappingDB = nil
			baseInstr := newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			baseInstr.cases = cases
			instr = &timelessLifecycleInstr{
				realExactHTTPInstr: baseInstr,
				onAfterGap: func(ctx context.Context, gapIndex int) {
					if gapIndex == 1 {
						gapStatus, gapBody, gapErr = baseInstr.callUpstreamThroughStrictHTTP(ctx, host, "/config")
					}
				},
			}
			t.Cleanup(func() { instr.mm.Close() })
			h.r.instrumentation = instr
			h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

			h.run(t)

			res1 := h.result(t, t1.Name)
			if res1.Status != models.TestStatusPassed || res1.Res.Body != `{"v":1}` {
				t.Fatalf("mode=%q test-1 got status=%s body=%q, want PASSED {\"v\":1}", mode, res1.Status, res1.Res.Body)
			}
			if gapErr != nil || gapStatus != http.StatusOK || gapBody != `{"v":2}` {
				t.Fatalf("mode=%q gap between tests got status=%d body=%q err=%v, want 200 {\"v\":2}", mode, gapStatus, gapBody, gapErr)
			}
			res2 := h.result(t, t2.Name)
			if res2.Status != models.TestStatusPassed || res2.Res.Body != `{"v":3}` {
				t.Fatalf("mode=%q test-2 got status=%s body=%q, want PASSED {\"v\":3}", mode, res2.Status, res2.Res.Body)
			}
		})

		t.Run("app_start_and_test1_single_undated_mock_still_served_"+label, func(t *testing.T) {
			t.Setenv(provenswitch.Env, mode)
			var instr *timelessLifecycleInstr
			var bootBody string
			var bootStatus int
			var bootErr error

			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/config", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					status, body, err := instr.callUpstreamThroughStrictHTTP(r.Context(), host, "/config")
					if err != nil || status != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("upstream_err:%d:%v", status, err))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, body)
				})
			})

			t1 := tmplCase(1, app.addr, http.MethodGet, "/config", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"v":1}`, nil))
			t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(10), ms(40)

			mocks := []*models.Mock{
				mkUndatedNoLifetime("mock-1", http.MethodGet, "/config", "", `{"v":1}`),
			}
			cases := []*models.TestCase{t1}
			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &timelessMockDB{prMockDB: &prMockDB{}, unfiltered: mocks}
			h.r.mappingDB = nil
			baseInstr := newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			baseInstr.cases = cases
			instr = &timelessLifecycleInstr{
				realExactHTTPInstr: baseInstr,
				onAfterStage: func(ctx context.Context) {
					bootStatus, bootBody, bootErr = baseInstr.callUpstreamThroughStrictHTTP(ctx, host, "/config")
				},
			}
			t.Cleanup(func() { instr.mm.Close() })
			h.r.instrumentation = instr
			h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

			h.run(t)

			if bootErr != nil || bootStatus != http.StatusOK || bootBody != `{"v":1}` {
				t.Fatalf("mode=%q app start got status=%d body=%q err=%v, want 200 {\"v\":1}", mode, bootStatus, bootBody, bootErr)
			}
			res := h.result(t, t1.Name)
			if res.Status != models.TestStatusPassed || res.Res.Body != `{"v":1}` {
				t.Fatalf("mode=%q single mock must still answer test-1: status=%s body=%q", mode, res.Status, res.Res.Body)
			}
		})

		t.Run("app_start_test1_gap_test2_four_distinct_answers_"+label, func(t *testing.T) {
			t.Setenv(provenswitch.Env, mode)
			var instr *timelessLifecycleInstr
			var bootBody, gapBody string
			var bootStatus, gapStatus int
			var bootErr, gapErr error

			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/config", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					status, body, err := instr.callUpstreamThroughStrictHTTP(r.Context(), host, "/config")
					if err != nil || status != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("upstream_err:%d:%v", status, err))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, body)
				})
			})

			t1 := tmplCase(1, app.addr, http.MethodGet, "/config", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"v":2}`, nil))
			t2 := tmplCase(2, app.addr, http.MethodGet, "/config", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"v":4}`, nil))
			t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(10), ms(40)
			t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(60), ms(90)

			mocks := []*models.Mock{
				mkUndatedNoLifetime("mock-1", http.MethodGet, "/config", "", `{"v":1}`),
				mkUndatedNoLifetime("mock-2", http.MethodGet, "/config", "", `{"v":2}`),
				mkUndatedNoLifetime("mock-3", http.MethodGet, "/config", "", `{"v":3}`),
				mkUndatedNoLifetime("mock-4", http.MethodGet, "/config", "", `{"v":4}`),
			}
			cases := []*models.TestCase{t1, t2}
			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &timelessMockDB{prMockDB: &prMockDB{}, unfiltered: mocks}
			h.r.mappingDB = nil
			baseInstr := newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			baseInstr.cases = cases
			instr = &timelessLifecycleInstr{
				realExactHTTPInstr: baseInstr,
				onAfterStage: func(ctx context.Context) {
					bootStatus, bootBody, bootErr = baseInstr.callUpstreamThroughStrictHTTP(ctx, host, "/config")
				},
				onAfterGap: func(ctx context.Context, gapIndex int) {
					if gapIndex == 1 {
						gapStatus, gapBody, gapErr = baseInstr.callUpstreamThroughStrictHTTP(ctx, host, "/config")
					}
				},
			}
			t.Cleanup(func() { instr.mm.Close() })
			h.r.instrumentation = instr
			h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

			h.run(t)

			if bootErr != nil || bootStatus != http.StatusOK || bootBody != `{"v":1}` {
				t.Fatalf("mode=%q app start got status=%d body=%q err=%v, want 200 {\"v\":1}", mode, bootStatus, bootBody, bootErr)
			}
			if res1 := h.result(t, t1.Name); res1.Status != models.TestStatusPassed || res1.Res.Body != `{"v":2}` {
				t.Fatalf("mode=%q test-1 got status=%s body=%q, want PASSED {\"v\":2}", mode, res1.Status, res1.Res.Body)
			}
			if gapErr != nil || gapStatus != http.StatusOK || gapBody != `{"v":3}` {
				t.Fatalf("mode=%q gap got status=%d body=%q err=%v, want 200 {\"v\":3}", mode, gapStatus, gapBody, gapErr)
			}
			if res2 := h.result(t, t2.Name); res2.Status != models.TestStatusPassed || res2.Res.Body != `{"v":4}` {
				t.Fatalf("mode=%q test-2 got status=%s body=%q, want PASSED {\"v\":4}", mode, res2.Status, res2.Res.Body)
			}
		})
	}

	t.Run("stale_mapping_entry_does_not_exclude_test_from_undated_pool", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		var instr *realExactHTTPInstr
		app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
			mux.HandleFunc("/ok", func(w http.ResponseWriter, r *http.Request) {
				a.record(r)
				status, body, err := instr.callUpstreamThroughStrictHTTP(r.Context(), host, "/ok")
				if err != nil || status != http.StatusOK {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, fmt.Sprintf("ok_err:%d:%v", status, err))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, body)
			})
			mux.HandleFunc("/pay", func(w http.ResponseWriter, r *http.Request) {
				a.record(r)
				status, body, err := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/pay", `{"amt":42}`)
				if err != nil || status != http.StatusOK {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, fmt.Sprintf("pay_err:%d:%v", status, err))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, body)
			})
		})

		t1 := tmplCase(1, app.addr, http.MethodGet, "/ok", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"ok":1}`, nil))
		t3 := tmplCase(3, app.addr, http.MethodGet, "/pay", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"paid":true}`, nil))
		t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(10), ms(40)
		t3.HTTPReq.Timestamp, t3.HTTPResp.Timestamp = ms(60), ms(90)

		mocks := []*models.Mock{
			mkUndatedNoLifetime("mock-1", http.MethodGet, "/ok", "", `{"ok":1}`),
			mkUndatedNoLifetime("mock-9b", http.MethodPost, "/pay", `{"amt":42}`, `{"paid":true}`),
		}
		cases := []*models.TestCase{t1, t3}
		h := newTmplHarness(t, &tmplConf{}, cases, nil)
		h.r.mockDB = &timelessMockDB{prMockDB: &prMockDB{}, unfiltered: mocks}
		h.r.mappingDB = &timelessMappingDB{
			mapping: &models.Mapping{
				TestSetID: "test-set-0",
				Source:    models.MappingSourceKeployTest,
				TestCases: []models.MappedTestCase{
					{ID: t1.Name, Mocks: []models.MockEntry{{Name: "mock-1", Kind: "Http"}}},
					{ID: t3.Name, Mocks: []models.MockEntry{{Name: "mock-9", Kind: "Http"}}},
				},
			},
		}
		instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
		t.Cleanup(func() { instr.mm.Close() })
		instr.cases = cases
		h.r.instrumentation = instr
		h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

		h.run(t)

		if res1 := h.result(t, t1.Name); res1.Status != models.TestStatusPassed {
			t.Fatalf("test-1 failed: status=%s body=%q", res1.Status, res1.Res.Body)
		}
		if res3 := h.result(t, t3.Name); res3.Status != models.TestStatusPassed || res3.Res.Body != `{"paid":true}` {
			t.Fatalf("test-3 with stale mapping entry mock-9 must receive stored mock-9b: status=%s body=%q", res3.Status, res3.Res.Body)
		}
	})

	t.Run("partly_timed_set_emits_single_notice_naming_undated_mocks", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		var instr *realExactHTTPInstr
		app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
			mux.HandleFunc("/a", func(w http.ResponseWriter, r *http.Request) {
				a.record(r)
				status, body, err := instr.callUpstreamThroughStrictHTTP(r.Context(), host, "/a")
				if err != nil || status != http.StatusOK {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, fmt.Sprintf("a_err:%d:%v", status, err))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, body)
			})
			mux.HandleFunc("/b", func(w http.ResponseWriter, r *http.Request) {
				a.record(r)
				status, body, err := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/b", `{"x":1}`)
				if err != nil || status != http.StatusOK {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, fmt.Sprintf("refused:%d", status))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, body)
			})
		})

		t1 := tmplCase(1, app.addr, http.MethodGet, "/a", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"a":1}`, nil))
		t2 := tmplCase(2, app.addr, http.MethodGet, "/b", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"b":2}`, nil))
		t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(10), ms(40)
		t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(60), ms(90)

		mockA := recordedHTTPMock("mock-a", host, "/a", `{"a":1}`, ms(20))
		mockA.Spec.ResTimestampMock = ms(25)
		mockB := mkUndatedNoLifetime("mock-b", http.MethodPost, "/b", `{"x":1}`, `{"b":2}`)

		cases := []*models.TestCase{t1, t2}
		h := newTmplHarness(t, &tmplConf{}, cases, nil)
		core, logs := observer.New(zap.WarnLevel)
		h.r.logger = zap.New(core)
		h.r.mockDB = &timelessMockDB{prMockDB: &prMockDB{filtered: []*models.Mock{mockA}}, unfiltered: []*models.Mock{mockB}}
		h.r.mappingDB = nil
		instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
		t.Cleanup(func() { instr.mm.Close() })
		instr.cases = cases
		h.r.instrumentation = instr
		h.r.hookImpl = newHooks(h.r.logger, h.r.config, instr, false)

		h.run(t)

		if res1 := h.result(t, t1.Name); res1.Status != models.TestStatusPassed {
			t.Fatalf("timed test-1 must pass: status=%s body=%q", res1.Status, res1.Res.Body)
		}
		if res2 := h.result(t, t2.Name); res2.Status == models.TestStatusPassed {
			t.Fatalf("partly timed undated mock-b stays outside test-2 without mappings.yaml")
		}

		var matched []observer.LoggedEntry
		for _, entry := range logs.All() {
			if strings.Contains(entry.Message, "mappings.yaml") && strings.Contains(entry.Message, "timestamp") {
				matched = append(matched, entry)
			}
		}
		if len(matched) != 1 {
			t.Fatalf("expected exactly 1 partly-timed notice log, got %d (all warns=%v)", len(matched), logs.All())
		}
		ctxMap := matched[0].ContextMap()
		if gotCount := ctxMap["timelessMocks"]; gotCount != int64(1) {
			t.Fatalf("notice timelessMocks = %v (%T), want 1", gotCount, gotCount)
		}
		recs, _ := ctxMap["recordings"].([]interface{})
		if len(recs) != 1 || recs[0] != "mock-b" {
			t.Fatalf("notice recordings = %v, want [mock-b]", ctxMap["recordings"])
		}
		if nextStep, _ := ctxMap["next_step"].(string); !strings.Contains(nextStep, "mappings.yaml") {
			t.Fatalf("notice next_step = %q, want reference to mappings.yaml", nextStep)
		}
	})

	t.Run("partly_timed_set_notice_caps_names_and_reports_omitted_count", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		var instr *realExactHTTPInstr
		app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
			mux.HandleFunc("/a", func(w http.ResponseWriter, r *http.Request) {
				a.record(r)
				status, body, err := instr.callUpstreamThroughStrictHTTP(r.Context(), host, "/a")
				if err != nil || status != http.StatusOK {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, body)
			})
		})

		t1 := tmplCase(1, app.addr, http.MethodGet, "/a", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"a":1}`, nil))
		t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(10), ms(40)

		mockA := recordedHTTPMock("mock-a", host, "/a", `{"a":1}`, ms(20))
		mockA.Spec.ResTimestampMock = ms(25)
		unfilt := make([]*models.Mock, 0, 12)
		for i := 1; i <= 12; i++ {
			unfilt = append(unfilt, mkUndatedNoLifetime(fmt.Sprintf("mock-%d", i), http.MethodPost, fmt.Sprintf("/u/%d", i), `{}`, `{"ok":true}`))
		}

		cases := []*models.TestCase{t1}
		h := newTmplHarness(t, &tmplConf{}, cases, nil)
		core, logs := observer.New(zap.WarnLevel)
		h.r.logger = zap.New(core)
		h.r.mockDB = &timelessMockDB{prMockDB: &prMockDB{filtered: []*models.Mock{mockA}}, unfiltered: unfilt}
		h.r.mappingDB = nil
		instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
		t.Cleanup(func() { instr.mm.Close() })
		instr.cases = cases
		h.r.instrumentation = instr
		h.r.hookImpl = newHooks(h.r.logger, h.r.config, instr, false)

		h.run(t)

		var matched []observer.LoggedEntry
		for _, entry := range logs.All() {
			if strings.Contains(entry.Message, "mappings.yaml") && strings.Contains(entry.Message, "timestamp") {
				matched = append(matched, entry)
			}
		}
		if len(matched) != 1 {
			t.Fatalf("expected 1 partly-timed notice log, got %d", len(matched))
		}
		ctxMap := matched[0].ContextMap()
		if gotCount := ctxMap["timelessMocks"]; gotCount != int64(12) {
			t.Fatalf("notice timelessMocks = %v, want 12", gotCount)
		}
		recs, _ := ctxMap["recordings"].([]interface{})
		if len(recs) != 10 {
			t.Fatalf("notice recordings len = %d (%v), want 10", len(recs), recs)
		}
		if omitted := ctxMap["omittedRecordings"]; omitted != int64(2) {
			t.Fatalf("notice omittedRecordings = %v, want 2", omitted)
		}
	})

	t.Run("dated_recording_claimed_in_test_keeps_existing_gap_order", func(t *testing.T) {
		// Guardrail: a dated recording claimed inside a test must never be
		// treated as an undated claim in between-test pool views (OutsideUsedBetween
		// and cursorIndexInView stay untouched on dated sets).
		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		r1 := recordedHTTPMock("dated-hb-1", host, "/hb", `{"hb":1}`, ms(20))
		r1.Spec.ResTimestampMock = ms(25)
		r2 := recordedHTTPMock("dated-hb-2", host, "/hb", `{"hb":2}`, ms(500))
		r2.Spec.ResTimestampMock = ms(505)
		mm.SetMocksWithWindow([]*models.Mock{r1, r2}, nil, models.BaseTime, ms(1000))
		mm.ServeExactTest("test-1", []*models.Mock{r1})
		if !mm.DeleteFilteredMock(*r1) {
			t.Fatal("test-1 failed to consume dated-hb-1")
		}
		mm.ServeExactPool(models.PoolKeyNone, []string{"dated-hb-1", "dated-hb-2"})
		if mm.OutsideUsedBetween("dated-hb-1") {
			t.Fatal("dated-hb-1 claimed in test-1 must NOT report OutsideUsedBetween=true")
		}
		if idx := mm.MockCursorIndex("served\x00dated-hb-1", 2); idx != 0 {
			t.Fatalf("dated-hb-1 cursor index in pool = %d, want 0", idx)
		}
	})
}

// TestTimelessMocks_PerTestGateStartupKeepsOrderAndBetweenTestsMovesLast
// verifies that undated LifetimePerTest recordings consumed only before the
// first test opens (e.g. by a readiness gate or app-start probe) stay in
// recorded order for the first test, while between-test consumes after the
// first test opens still move behind unused candidates, and message deliveries
// still move behind unused candidates even when consumed at app start.
func TestTimelessMocks_PerTestGateStartupKeepsOrderAndBetweenTestsMovesLast(t *testing.T) {
	const host = "inventory.timeless-pertest.example"
	base := time.Date(2026, 12, 26, 8, 0, 0, 0, time.UTC)
	ms := func(v float64) time.Time { return base.Add(time.Duration(v * float64(time.Millisecond))) }

	mkUndatedHTTPPerTest := func(name, path, respBody string) *models.Mock {
		m := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":      "HTTP_CLIENT",
					"operation": http.MethodGet,
					"name":      "Http",
					"destAddr":  host,
					"lifetime":  models.MetadataLifetimePerTest,
				},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method(http.MethodGet),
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
					StatusCode:    200,
					StatusMessage: "OK",
					ProtoMajor:    1,
					ProtoMinor:    1,
					Header: map[string]string{
						"Content-Type":   "application/json",
						"Content-Length": fmt.Sprintf("%d", len(respBody)),
					},
					Body: respBody,
				},
			},
		}
		m.DeriveLifetime()
		if m.TestModeInfo.Lifetime != models.LifetimePerTest {
			t.Fatalf("expected %s lifetime=perTest, got %s", name, m.TestModeInfo.Lifetime)
		}
		return m
	}

	mkUndatedMySQLPerTest := func(name, query, answerTag string) *models.Mock {
		m := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":      "mocks",
					"operation": "COM_QUERY",
					"destAddr":  "db.timeless-pertest.example:3306",
					"lifetime":  models.MetadataLifetimePerTest,
					"answer":    answerTag,
				},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
						Message: &mysql.QueryPacket{Query: query},
					},
				}},
			},
		}
		m.DeriveLifetime()
		if m.TestModeInfo.Lifetime != models.LifetimePerTest {
			t.Fatalf("expected MySQL %s lifetime=perTest, got %s", name, m.TestModeInfo.Lifetime)
		}
		return m
	}

	for _, mode := range []string{"", "1"} {
		label := "default_proven_off"
		if mode == "1" {
			label = "proven_on"
		}

		t.Run("http_pertest_gate_before_first_test_keeps_recorded_order_"+label, func(t *testing.T) {
			t.Setenv(provenswitch.Env, mode)
			var instr *timelessLifecycleInstr
			var gateBody string
			var gateStatus int
			var gateErr error

			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/ready", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					status, body, err := instr.callUpstreamThroughStrictHTTP(r.Context(), host, "/status")
					if err != nil || status != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("upstream_err:%d:%v", status, err))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, body)
				})
			})

			t1 := tmplCase(1, app.addr, http.MethodGet, "/ready", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"pending":3}`, nil))
			t2 := tmplCase(2, app.addr, http.MethodGet, "/ready", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"pending":4}`, nil))
			t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(10), ms(40)
			t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(60), ms(90)

			mocks := []*models.Mock{
				mkUndatedHTTPPerTest("mock-1", "/status", `{"pending":3}`),
				mkUndatedHTTPPerTest("mock-2", "/status", `{"pending":4}`),
			}
			cases := []*models.TestCase{t1, t2}
			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &prMockDB{filtered: mocks}
			h.r.mappingDB = nil
			baseInstr := newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			baseInstr.cases = cases
			instr = &timelessLifecycleInstr{
				realExactHTTPInstr: baseInstr,
				onAfterStage: func(ctx context.Context) {
					gateStatus, gateBody, gateErr = baseInstr.callUpstreamThroughStrictHTTP(ctx, host, "/status")
				},
			}
			t.Cleanup(func() { instr.mm.Close() })
			h.r.instrumentation = instr
			h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

			h.run(t)

			if gateErr != nil || gateStatus != http.StatusOK || gateBody != `{"pending":3}` {
				t.Fatalf("mode=%q gate got status=%d body=%q err=%v, want 200 {\"pending\":3}", mode, gateStatus, gateBody, gateErr)
			}
			if res1 := h.result(t, t1.Name); res1.Status != models.TestStatusPassed || res1.Res.Body != `{"pending":3}` {
				t.Fatalf("mode=%q test-1 got status=%s body=%q, want PASSED {\"pending\":3}", mode, res1.Status, res1.Res.Body)
			}
			if res2 := h.result(t, t2.Name); res2.Status != models.TestStatusPassed || res2.Res.Body != `{"pending":4}` {
				t.Fatalf("mode=%q test-2 got status=%s body=%q, want PASSED {\"pending\":4}", mode, res2.Status, res2.Res.Body)
			}
		})

		t.Run("http_pertest_gate_double_poll_before_first_test_keeps_recorded_order_"+label, func(t *testing.T) {
			t.Setenv(provenswitch.Env, mode)
			var instr *timelessLifecycleInstr
			var gate1Body, gate2Body string
			var gate1Status, gate2Status int
			var gate1Err, gate2Err error

			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/ready", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					status, body, err := instr.callUpstreamThroughStrictHTTP(r.Context(), host, "/status")
					if err != nil || status != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("upstream_err:%d:%v", status, err))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, body)
				})
			})

			t1 := tmplCase(1, app.addr, http.MethodGet, "/ready", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"pending":3}`, nil))
			t2 := tmplCase(2, app.addr, http.MethodGet, "/ready", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"pending":4}`, nil))
			t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(10), ms(40)
			t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(60), ms(90)

			mocks := []*models.Mock{
				mkUndatedHTTPPerTest("mock-1", "/status", `{"pending":3}`),
				mkUndatedHTTPPerTest("mock-2", "/status", `{"pending":4}`),
			}
			cases := []*models.TestCase{t1, t2}
			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &prMockDB{filtered: mocks}
			h.r.mappingDB = nil
			baseInstr := newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			baseInstr.cases = cases
			instr = &timelessLifecycleInstr{
				realExactHTTPInstr: baseInstr,
				onAfterStage: func(ctx context.Context) {
					gate1Status, gate1Body, gate1Err = baseInstr.callUpstreamThroughStrictHTTP(ctx, host, "/status")
					gate2Status, gate2Body, gate2Err = baseInstr.callUpstreamThroughStrictHTTP(ctx, host, "/status")
				},
			}
			t.Cleanup(func() { instr.mm.Close() })
			h.r.instrumentation = instr
			h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

			h.run(t)

			if gate1Err != nil || gate1Status != http.StatusOK || gate1Body != `{"pending":3}` {
				t.Fatalf("mode=%q gate poll 1 got status=%d body=%q err=%v, want 200 {\"pending\":3}", mode, gate1Status, gate1Body, gate1Err)
			}
			if gate2Err != nil || gate2Status != http.StatusOK || gate2Body != `{"pending":4}` {
				t.Fatalf("mode=%q gate poll 2 got status=%d body=%q err=%v, want 200 {\"pending\":4}", mode, gate2Status, gate2Body, gate2Err)
			}
			if res1 := h.result(t, t1.Name); res1.Status != models.TestStatusPassed || res1.Res.Body != `{"pending":3}` {
				t.Fatalf("mode=%q test-1 after double gate poll got status=%s body=%q, want PASSED {\"pending\":3}", mode, res1.Status, res1.Res.Body)
			}
			if res2 := h.result(t, t2.Name); res2.Status != models.TestStatusPassed || res2.Res.Body != `{"pending":4}` {
				t.Fatalf("mode=%q test-2 after double gate poll got status=%s body=%q, want PASSED {\"pending\":4}", mode, res2.Status, res2.Res.Body)
			}
		})

		t.Run("http_pertest_used_between_tests_moves_behind_unused_"+label, func(t *testing.T) {
			t.Setenv(provenswitch.Env, mode)
			var instr *timelessLifecycleInstr
			var gapBody string
			var gapStatus int
			var gapErr error

			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/ready", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					status, body, err := instr.callUpstreamThroughStrictHTTP(r.Context(), host, "/status")
					if err != nil || status != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("upstream_err:%d:%v", status, err))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, body)
				})
			})

			t1 := tmplCase(1, app.addr, http.MethodGet, "/ready", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"pending":1}`, nil))
			t2 := tmplCase(2, app.addr, http.MethodGet, "/ready", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"pending":3}`, nil))
			t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(10), ms(40)
			t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(60), ms(90)

			mocks := []*models.Mock{
				mkUndatedHTTPPerTest("mock-1", "/status", `{"pending":1}`),
				mkUndatedHTTPPerTest("mock-2", "/status", `{"pending":2}`),
				mkUndatedHTTPPerTest("mock-3", "/status", `{"pending":3}`),
			}
			cases := []*models.TestCase{t1, t2}
			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &prMockDB{filtered: mocks}
			h.r.mappingDB = nil
			baseInstr := newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			baseInstr.cases = cases
			instr = &timelessLifecycleInstr{
				realExactHTTPInstr: baseInstr,
				onAfterGap: func(ctx context.Context, gapIndex int) {
					if gapIndex == 1 {
						gapStatus, gapBody, gapErr = baseInstr.callUpstreamThroughStrictHTTP(ctx, host, "/status")
					}
				},
			}
			t.Cleanup(func() { instr.mm.Close() })
			h.r.instrumentation = instr
			h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

			h.run(t)

			if res1 := h.result(t, t1.Name); res1.Status != models.TestStatusPassed || res1.Res.Body != `{"pending":1}` {
				t.Fatalf("mode=%q test-1 got status=%s body=%q, want PASSED {\"pending\":1}", mode, res1.Status, res1.Res.Body)
			}
			if gapErr != nil || gapStatus != http.StatusOK || gapBody != `{"pending":2}` {
				t.Fatalf("mode=%q gap between tests got status=%d body=%q err=%v, want 200 {\"pending\":2}", mode, gapStatus, gapBody, gapErr)
			}
			if res2 := h.result(t, t2.Name); res2.Status != models.TestStatusPassed || res2.Res.Body != `{"pending":3}` {
				t.Fatalf("mode=%q test-2 must skip between-test mock-2 and get {\"pending\":3}: status=%s body=%q", mode, res2.Status, res2.Res.Body)
			}
		})

		t.Run("mysql_pertest_gate_before_first_test_keeps_recorded_order_"+label, func(t *testing.T) {
			t.Setenv(provenswitch.Env, mode)
			var instr *timelessLifecycleInstr
			var gatePicked string
			var gateErr error
			var offeredInTest1 []string

			consumeFirstMySQL := func() (string, []string, error) {
				offered, err := instr.mm.GetFilteredMocksByKind(models.MySQL)
				if err != nil {
					return "", nil, err
				}
				names := make([]string, 0, len(offered))
				for _, mk := range offered {
					names = append(names, mk.Name)
				}
				if len(offered) == 0 {
					return "", names, fmt.Errorf("no mysql mocks offered")
				}
				picked := offered[0]
				if !instr.mm.DeleteFilteredMock(*picked) {
					return "", names, fmt.Errorf("DeleteFilteredMock(%s) refused", picked.Name)
				}
				return picked.Spec.Metadata["answer"], names, nil
			}

			callIdx := 0
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/db-check", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					callIdx++
					ans, names, err := consumeFirstMySQL()
					if callIdx == 1 {
						offeredInTest1 = names
					}
					if err != nil {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("mysql_err:%v", err))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, ans)
				})
			})

			t1 := tmplCase(1, app.addr, http.MethodGet, "/db-check", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"count":1}`, nil))
			t2 := tmplCase(2, app.addr, http.MethodGet, "/db-check", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"count":2}`, nil))
			t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(10), ms(40)
			t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(60), ms(90)

			mocks := []*models.Mock{
				mkUndatedMySQLPerTest("mock-1", "SELECT count(*) FROM jobs", `{"count":1}`),
				mkUndatedMySQLPerTest("mock-2", "SELECT count(*) FROM jobs", `{"count":2}`),
			}
			cases := []*models.TestCase{t1, t2}
			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &prMockDB{filtered: mocks}
			h.r.mappingDB = nil
			baseInstr := newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			baseInstr.cases = cases
			instr = &timelessLifecycleInstr{
				realExactHTTPInstr: baseInstr,
				onAfterStage: func(_ context.Context) {
					gatePicked, _, gateErr = consumeFirstMySQL()
				},
			}
			t.Cleanup(func() { instr.mm.Close() })
			h.r.instrumentation = instr
			h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

			h.run(t)

			if gateErr != nil || gatePicked != `{"count":1}` {
				t.Fatalf("mode=%q mysql gate got answer=%q err=%v, want {\"count\":1}", mode, gatePicked, gateErr)
			}
			if len(offeredInTest1) < 2 || offeredInTest1[0] != "mock-1" || offeredInTest1[1] != "mock-2" {
				t.Fatalf("mode=%q mysql test-1 offered order=%v, want [mock-1 mock-2 ...]", mode, offeredInTest1)
			}
			if res1 := h.result(t, t1.Name); res1.Status != models.TestStatusPassed || res1.Res.Body != `{"count":1}` {
				t.Fatalf("mode=%q mysql test-1 got status=%s body=%q, want PASSED {\"count\":1}", mode, res1.Status, res1.Res.Body)
			}
			if res2 := h.result(t, t2.Name); res2.Status != models.TestStatusPassed || res2.Res.Body != `{"count":2}` {
				t.Fatalf("mode=%q mysql test-2 got status=%s body=%q, want PASSED {\"count\":2}", mode, res2.Status, res2.Res.Body)
			}
		})

		t.Run("mysql_pertest_used_between_tests_moves_behind_unused_"+label, func(t *testing.T) {
			t.Setenv(provenswitch.Env, mode)
			var instr *timelessLifecycleInstr
			var gapPicked string
			var gapErr error
			var offeredInTest2 []string

			consumeFirstMySQL := func() (string, []string, error) {
				offered, err := instr.mm.GetFilteredMocksByKind(models.MySQL)
				if err != nil {
					return "", nil, err
				}
				names := make([]string, 0, len(offered))
				for _, mk := range offered {
					names = append(names, mk.Name)
				}
				if len(offered) == 0 {
					return "", names, fmt.Errorf("no mysql mocks offered")
				}
				picked := offered[0]
				if !instr.mm.DeleteFilteredMock(*picked) {
					return "", names, fmt.Errorf("DeleteFilteredMock(%s) refused", picked.Name)
				}
				return picked.Spec.Metadata["answer"], names, nil
			}

			callIdx := 0
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/db-check", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					callIdx++
					ans, names, err := consumeFirstMySQL()
					if callIdx == 2 {
						offeredInTest2 = names
					}
					if err != nil {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("mysql_err:%v", err))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, ans)
				})
			})

			t1 := tmplCase(1, app.addr, http.MethodGet, "/db-check", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"count":1}`, nil))
			t2 := tmplCase(2, app.addr, http.MethodGet, "/db-check", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"count":3}`, nil))
			t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(10), ms(40)
			t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(60), ms(90)

			mocks := []*models.Mock{
				mkUndatedMySQLPerTest("mock-1", "SELECT count(*) FROM jobs", `{"count":1}`),
				mkUndatedMySQLPerTest("mock-2", "SELECT count(*) FROM jobs", `{"count":2}`),
				mkUndatedMySQLPerTest("mock-3", "SELECT count(*) FROM jobs", `{"count":3}`),
			}
			cases := []*models.TestCase{t1, t2}
			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &prMockDB{filtered: mocks}
			h.r.mappingDB = nil
			baseInstr := newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			baseInstr.cases = cases
			instr = &timelessLifecycleInstr{
				realExactHTTPInstr: baseInstr,
				onAfterGap: func(_ context.Context, gapIndex int) {
					if gapIndex == 1 {
						gapPicked, _, gapErr = consumeFirstMySQL()
					}
				},
			}
			t.Cleanup(func() { instr.mm.Close() })
			h.r.instrumentation = instr
			h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

			h.run(t)

			if res1 := h.result(t, t1.Name); res1.Status != models.TestStatusPassed || res1.Res.Body != `{"count":1}` {
				t.Fatalf("mode=%q mysql test-1 got status=%s body=%q, want PASSED {\"count\":1}", mode, res1.Status, res1.Res.Body)
			}
			if gapErr != nil || gapPicked != `{"count":2}` {
				t.Fatalf("mode=%q mysql gap got answer=%q err=%v, want {\"count\":2}", mode, gapPicked, gapErr)
			}
			if len(offeredInTest2) == 0 || offeredInTest2[0] != "mock-3" {
				t.Fatalf("mode=%q mysql test-2 offered order=%v, want mock-3 first", mode, offeredInTest2)
			}
			if res2 := h.result(t, t2.Name); res2.Status != models.TestStatusPassed || res2.Res.Body != `{"count":3}` {
				t.Fatalf("mode=%q mysql test-2 got status=%s body=%q, want PASSED {\"count\":3}", mode, res2.Status, res2.Res.Body)
			}
		})
	}

	t.Run("delivery_pertest_at_app_start_still_moves_behind_unused", func(t *testing.T) {
		mkDelivery := func(name, msgID string) *models.Mock {
			body := fmt.Sprintf(`<ReceiveMessageResponse><ReceiveMessageResult><Message><MessageId>%s</MessageId><Body>hi</Body></Message></ReceiveMessageResult></ReceiveMessageResponse>`, msgID)
			m := &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.HTTP,
				Name:    name,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						"type":      "HTTP_CLIENT",
						"operation": http.MethodPost,
						"name":      "Http",
						"destAddr":  "sqs.us-east-1.amazonaws.com",
						"lifetime":  models.MetadataLifetimePerTest,
					},
					HTTPReq: &models.HTTPReq{
						Method:     models.Method(http.MethodPost),
						ProtoMajor: 1,
						ProtoMinor: 1,
						URL:        "/123456789012/jobs",
						Header: map[string]string{
							"Host":         "sqs.us-east-1.amazonaws.com",
							"Content-Type": "application/x-www-form-urlencoded",
						},
						Body: "Action=ReceiveMessage&Version=2012-11-05",
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Header:     map[string]string{"Content-Type": "text/xml"},
						Body:       body,
					},
				},
			}
			m.DeriveLifetime()
			if !models.IsMessageDelivery(m) {
				t.Fatalf("expected %s to classify as message delivery", name)
			}
			return m
		}

		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		d1 := mkDelivery("deliv-1", "m1")
		d2 := mkDelivery("deliv-2", "m2")
		mm.SetFilteredMocks([]*models.Mock{d1, d2})
		mm.ServeExactPool(models.PoolKeyNone, []string{"deliv-1", "deliv-2"})
		if !mm.DeleteFilteredMock(*d1) {
			t.Fatal("app start failed to consume deliv-1")
		}
		mm.ServeExactTestConcurrent("test-1", nil, []*models.Mock{d1, d2})
		offered, err := mm.GetFilteredMocksByKind(models.HTTP)
		if err != nil {
			t.Fatalf("GetFilteredMocksByKind: %v", err)
		}
		// A message delivery consumed at app start is hidden rather than
		// re-offered behind unused deliveries (baseline answers empty here
		// too, row of 28 Dec), so test-1 sees only the remaining unused
		// delivery deliv-2.
		if len(offered) != 1 || offered[0].Name != "deliv-2" {
			names := make([]string, 0, len(offered))
			for _, mk := range offered {
				names = append(names, mk.Name)
			}
			t.Fatalf("delivery consumed at app start must not be re-offered: offered=%v, want [deliv-2]", names)
		}
	})

	t.Run("all_candidates_used_between_tests_keep_recorded_order", func(t *testing.T) {
		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(func() { mm.Close() })
		m1 := mkUndatedHTTPPerTest("mock-1", "/status", `{"pending":1}`)
		m2 := mkUndatedHTTPPerTest("mock-2", "/status", `{"pending":2}`)
		mm.SetFilteredMocks([]*models.Mock{m1, m2})
		mm.ServeExactPool(models.PoolKeyNone, []string{"mock-1", "mock-2"})
		// Open and close an initial test so subsequent pool consumes happen
		// between tests (after the first test fired), not at app start.
		mm.ServeExactTest("test-0", nil)
		mm.ServeExactPool(models.PoolKeyNone, []string{"mock-1", "mock-2"})
		if !mm.MarkMockAsUsed(*m1) || !mm.MarkMockAsUsed(*m2) {
			t.Fatal("between-test consumes of mock-1 and mock-2 must succeed")
		}
		mm.ServeExactTestConcurrent("test-1", nil, []*models.Mock{m1, m2})
		offered, err := mm.GetFilteredMocksByKind(models.HTTP)
		if err != nil {
			t.Fatalf("GetFilteredMocksByKind: %v", err)
		}
		if len(offered) < 2 || offered[0].Name != "mock-1" || offered[1].Name != "mock-2" {
			names := make([]string, 0, len(offered))
			for _, mk := range offered {
				names = append(names, mk.Name)
			}
			t.Fatalf("when all candidates were used between tests, want recorded order [mock-1 mock-2], got %v", names)
		}
	})
}
