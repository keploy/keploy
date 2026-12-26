package replay

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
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
