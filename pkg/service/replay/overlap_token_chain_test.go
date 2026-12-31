package replay

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/models/postgres"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestOverlapTokenChain_RunTestSet_EndToEnd proves Step (2b) through shipped
// RunTestSet when the app NEVER echoes the returned token in its own HTTP
// response (so Step 2a cannot solve the first call), both WITH mappings.yaml
// and WITHOUT mappings.yaml, in KEPLOY_PROVEN=0 and 1.
func TestOverlapTokenChain_RunTestSet_EndToEnd(t *testing.T) {
	const host = "auth.overlap-step2b.example"
	for _, proven := range []string{"0", "1"} {
		for _, withMap := range []bool{true, false} {
			name := fmt.Sprintf("proven=%s/withmap=%v", proven, withMap)
			t.Run(name, func(t *testing.T) {
				t.Setenv(provenswitch.Env, proven)
				base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
				ms := func(v float64) time.Time { return base.Add(time.Duration(v * float64(time.Millisecond))) }

				var instr *realExactHTTPInstr
				app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
					mux.HandleFunc("/checkout", func(w http.ResponseWriter, r *http.Request) {
						a.record(r)
						status, tokBody, err := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/oauth/token", `grant_type=client_credentials`)
						if err != nil || status != http.StatusOK {
							w.WriteHeader(http.StatusBadGateway)
							_, _ = io.WriteString(w, fmt.Sprintf("tok_err:%d:%v", status, err))
							return
						}
						status2, meBody, err2 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/me", tokBody)
						if err2 != nil || status2 != http.StatusOK {
							w.WriteHeader(http.StatusBadGateway)
							_, _ = io.WriteString(w, fmt.Sprintf("me_err:%d:%v", status2, err2))
							return
						}
						// Return ONLY meBody (never tokBody) so Step 2a cannot resolve /oauth/token.
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusOK)
						_, _ = io.WriteString(w, meBody)
					})
				})

				tok1 := "tok-iso-alpha-11111111"
				tok2 := "tok-iso-beta-22222222"
				t1 := tmplCase(1, app.addr, http.MethodGet, "/checkout?c=1", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"user":"alpha"}`, nil))
				t2 := tmplCase(2, app.addr, http.MethodGet, "/checkout?c=2", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"user":"beta"}`, nil))
				t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(100)
				t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(10), ms(120)

				mk := func(name, path, reqBody, respBody string, at, res time.Time) *models.Mock {
					m := recordedHTTPPostMock(name, host, path, reqBody, respBody, at)
					m.Spec.ReqTimestampMock = at
					m.Spec.ResTimestampMock = res
					return m
				}
				mocks := []*models.Mock{
					mk("mock-1", "/oauth/token", `grant_type=client_credentials`, `{"access_token":"`+tok2+`"}`, ms(15), ms(20)),
					mk("mock-2", "/oauth/token", `grant_type=client_credentials`, `{"access_token":"`+tok1+`"}`, ms(22), ms(27)),
					mk("mock-3", "/me", `{"access_token":"`+tok1+`"}`, `{"user":"alpha"}`, ms(30), ms(35)),
					mk("mock-4", "/me", `{"access_token":"`+tok2+`"}`, `{"user":"beta"}`, ms(105), ms(110)),
				}

				cases := []*models.TestCase{t1, t2}
				h := newTmplHarness(t, &tmplConf{}, cases, nil)
				h.r.mockDB = &prMockDB{filtered: mocks}
				if withMap {
					h.r.mappingDB = &shMappingDB{
						prMappingDB: &prMappingDB{},
						mapping: &models.Mapping{
							TestSetID: "test-set-0",
							Source:    models.MappingSourceKeployTest,
							TestCases: []models.MappedTestCase{
								{ID: t1.Name, Mocks: []models.MockEntry{{Name: "mock-1"}, {Name: "mock-3"}}},
								{ID: t2.Name, Mocks: []models.MockEntry{{Name: "mock-2"}, {Name: "mock-4"}}},
							},
						},
					}
				}
				instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
				t.Cleanup(func() { instr.mm.Close() })
				instr.cases = cases
				h.r.instrumentation = instr
				h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

				h.run(t)

				if proven == "1" {
					for _, tc := range cases {
						res := h.result(t, tc.Name)
						if res.Status != models.TestStatusPassed {
							t.Fatalf("withMap=%v %s failed: status=%s body=%q", withMap, tc.Name, res.Status, res.Res.Body)
						}
					}
				}
			})
		}
	}
}

// TestOverlapTokenChain_RunTestSet_SingleSelectedOnly replays ONLY test-2
// (whose /oauth/token mock-2 was recorded AFTER test-1's mock-1) of an
// overlapping pair, both with mappings.yaml and without mappings.yaml,
// never echoing the token in the app response.
func TestOverlapTokenChain_RunTestSet_SingleSelectedOnly(t *testing.T) {
	const host = "auth.overlap-single.example"
	for _, proven := range []string{"0", "1"} {
		for _, withMap := range []bool{true, false} {
			name := fmt.Sprintf("proven=%s/withmap=%v", proven, withMap)
			t.Run(name, func(t *testing.T) {
				t.Setenv(provenswitch.Env, proven)
				base := time.Date(2026, 12, 26, 10, 5, 0, 0, time.UTC)
				ms := func(v float64) time.Time { return base.Add(time.Duration(v * float64(time.Millisecond))) }

				var instr *realExactHTTPInstr
				var gotBody string
				app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
					mux.HandleFunc("/checkout", func(w http.ResponseWriter, r *http.Request) {
						a.record(r)
						status, tokBody, err := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/oauth/token", `grant_type=client_credentials`)
						if err != nil || status != http.StatusOK {
							w.WriteHeader(http.StatusBadGateway)
							_, _ = io.WriteString(w, fmt.Sprintf("tok_err:%d:%v", status, err))
							return
						}
						status2, meBody, err2 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/me", tokBody)
						if err2 != nil || status2 != http.StatusOK {
							w.WriteHeader(http.StatusBadGateway)
							_, _ = io.WriteString(w, fmt.Sprintf("me_err:%d:%v", status2, err2))
							return
						}
						gotBody = meBody
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusOK)
						_, _ = io.WriteString(w, meBody)
					})
				})

				tok1 := "tok-single-alpha-11111111"
				tok2 := "tok-single-beta-22222222"
				t1 := tmplCase(1, app.addr, http.MethodGet, "/checkout?c=1", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"user":"alpha"}`, nil))
				t2 := tmplCase(2, app.addr, http.MethodGet, "/checkout?c=2", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"user":"beta"}`, nil))
				t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(100)
				t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(10), ms(120)

				mk := func(name, path, reqBody, respBody string, at, res time.Time) *models.Mock {
					m := recordedHTTPPostMock(name, host, path, reqBody, respBody, at)
					m.Spec.ReqTimestampMock = at
					m.Spec.ResTimestampMock = res
					return m
				}
				// mock-1 (tok1) was recorded BEFORE mock-2 (tok2), both inside [10,100].
				// Selecting ONLY t2 (test-2) must still serve mock-2 (tok2) -> {"user":"beta"},
				// NEVER mock-1 (tok1) -> me_err:502!
				mocks := []*models.Mock{
					mk("mock-1", "/oauth/token", `grant_type=client_credentials`, `{"access_token":"`+tok1+`"}`, ms(15), ms(20)),
					mk("mock-2", "/oauth/token", `grant_type=client_credentials`, `{"access_token":"`+tok2+`"}`, ms(22), ms(27)),
					mk("mock-3", "/me", `{"access_token":"`+tok1+`"}`, `{"user":"alpha"}`, ms(30), ms(35)),
					mk("mock-4", "/me", `{"access_token":"`+tok2+`"}`, `{"user":"beta"}`, ms(105), ms(110)),
				}

				cases := []*models.TestCase{t1, t2}
				h := newTmplHarness(t, &tmplConf{}, cases, nil)
				h.r.config.Test.SelectedTests = map[string][]string{"test-set-0": {t2.Name}}
				h.r.mockDB = &prMockDB{filtered: mocks}
				if withMap {
					h.r.mappingDB = &shMappingDB{
						prMappingDB: &prMappingDB{},
						mapping: &models.Mapping{
							TestSetID: "test-set-0",
							Source:    models.MappingSourceKeployTest,
							TestCases: []models.MappedTestCase{
								{ID: t1.Name, Mocks: []models.MockEntry{{Name: "mock-1"}, {Name: "mock-3"}}},
								{ID: t2.Name, Mocks: []models.MockEntry{{Name: "mock-2"}, {Name: "mock-4"}}},
							},
						},
					}
				}
				instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
				t.Cleanup(func() { instr.mm.Close() })
				instr.cases = cases
				h.r.instrumentation = instr
				h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

				h.run(t)

				res := h.result(t, t2.Name)
				if proven == "1" {
					if res.Status != models.TestStatusPassed {
						t.Fatalf("withMap=%v %s failed: status=%s body=%q gotBody=%q unconsumed=%+v",
							withMap, t2.Name, res.Status, res.Res.Body, gotBody, res.FailureInfo.UnconsumedMocks)
					}
					if gotBody != `{"user":"beta"}` {
						t.Fatalf("withMap=%v: gotBody=%q, want %q", withMap, gotBody, `{"user":"beta"}`)
					}
				}
			})
		}
	}
}

// TestOverlapTokenChain_RunTestSet_OschainOuterOnlyNoMappings proves the exact
// Overlapping token-chain shape without mappings.yaml: outer [0,120] wraps neighbour
// [10,50]; neighbour's first call was recorded BEFORE outer's first call;
// neighbour makes no second call; outer makes its second call at [60,70]
// carrying outer's token after neighbour ended. Covers:
//  1. outer_only_selected (KEPLOY_PROVEN=0, standard --testcase selection):
//     only outer is selected without mappings.yaml and gets its own token.
//  2. full_set_proven_on (KEPLOY_PROVEN=1): both outer and neighbour run
//     without mappings.yaml and both pass with zero unconsumed mocks.
//  3. only_other_one_present: only neighbour's token and
//     /me are recorded; outer sends a different token to /me and must NOT
//     receive neighbour's /me answer.
func TestOverlapTokenChain_RunTestSet_OschainOuterOnlyNoMappings(t *testing.T) {
	const host = "auth.oschain-row51.example"
	base := time.Date(2026, 12, 26, 10, 7, 0, 0, time.UTC)
	ms := func(v float64) time.Time { return base.Add(time.Duration(v * float64(time.Millisecond))) }

	mk := func(name, path, reqBody, respBody string, at, res time.Time) *models.Mock {
		m := recordedHTTPPostMock(name, host, path, reqBody, respBody, at)
		m.Spec.ReqTimestampMock = at
		m.Spec.ResTimestampMock = res
		return m
	}

	tokOut := "tok-oschain-outer-11111111"
	tokNbr := "tok-oschain-nbr-22222222"

	t.Run("outer_only_selected", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "0")
		var instr *realExactHTTPInstr
		var gotBody string
		app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
			mux.HandleFunc("/outer", func(w http.ResponseWriter, r *http.Request) {
				a.record(r)
				status, tokBody, err := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/oauth/token", `grant_type=client_credentials`)
				if err != nil || status != http.StatusOK {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, fmt.Sprintf("tok_err:%d:%v", status, err))
					return
				}
				status2, meBody, err2 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/me", tokBody)
				if err2 != nil || status2 != http.StatusOK {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, fmt.Sprintf("me_err:%d:%v", status2, err2))
					return
				}
				gotBody = meBody
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, meBody)
			})
		})

		tOuter := tmplCase(1, app.addr, http.MethodGet, "/outer", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"result":"outer-ok"}`, nil))
		tNbr := tmplCase(2, app.addr, http.MethodGet, "/nbr", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"result":"nbr-ok"}`, nil))
		tOuter.HTTPReq.Timestamp, tOuter.HTTPResp.Timestamp = ms(0), ms(120)
		tNbr.HTTPReq.Timestamp, tNbr.HTTPResp.Timestamp = ms(10), ms(50)

		mocks := []*models.Mock{
			mk("mock-1", "/oauth/token", `grant_type=client_credentials`, `{"access_token":"`+tokNbr+`"}`, ms(12), ms(18)),
			mk("mock-2", "/oauth/token", `grant_type=client_credentials`, `{"access_token":"`+tokOut+`"}`, ms(15), ms(22)),
			mk("mock-3", "/me", `{"access_token":"`+tokOut+`"}`, `{"result":"outer-ok"}`, ms(60), ms(70)),
		}

		cases := []*models.TestCase{tOuter, tNbr}
		h := newTmplHarness(t, &tmplConf{}, cases, nil)
		h.r.config.Test.SelectedTests = map[string][]string{"test-set-0": {tOuter.Name}}
		h.r.mockDB = &prMockDB{filtered: mocks}
		instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
		t.Cleanup(func() { instr.mm.Close() })
		instr.cases = cases
		h.r.instrumentation = instr
		h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

		h.run(t)

		res := h.result(t, tOuter.Name)
		if res.Status != models.TestStatusPassed || gotBody != `{"result":"outer-ok"}` {
			t.Fatalf("token-chain outer_only_selected failed: status=%s body=%q gotBody=%q", res.Status, res.Res.Body, gotBody)
		}
	})

	t.Run("full_set_planner_proof_no_mappings", func(t *testing.T) {
		tOuter := tmplCase(1, "127.0.0.1:8080", http.MethodGet, "/outer", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"result":"outer-ok"}`, nil))
		tNbr := tmplCase(2, "127.0.0.1:8080", http.MethodGet, "/nbr", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"access_token":"`+tokNbr+`"}`, nil))
		tOuter.HTTPReq.Timestamp, tOuter.HTTPResp.Timestamp = ms(0), ms(120)
		tNbr.HTTPReq.Timestamp, tNbr.HTTPResp.Timestamp = ms(10), ms(50)

		mocks := []*models.Mock{
			mk("mock-1", "/oauth/token", `grant_type=client_credentials`, `{"access_token":"`+tokNbr+`"}`, ms(12), ms(18)),
			mk("mock-2", "/oauth/token", `grant_type=client_credentials`, `{"access_token":"`+tokOut+`"}`, ms(15), ms(22)),
			mk("mock-3", "/me", `{"access_token":"`+tokOut+`"}`, `{"result":"outer-ok"}`, ms(60), ms(70)),
		}

		cases := []*models.TestCase{tOuter, tNbr}
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidates("test-set-0", cases, nil, true, mocks, nil)

		op := r.exact.overlap
		op.ensureWinIndex()
		op.ensureMockIndex()
		wOuter := op.winIdxByTest[tOuter.Name]
		m1 := int(op.mockIdxByName["mock-1"])
		m2 := int(op.mockIdxByName["mock-2"])
		if got := op.forcedOwnerOf(m2); got != wOuter || !op.isForcedSoft(m2) {
			t.Fatalf("no-mappings token chain: mock-2 forcedOwner=%d soft=%v, want %d soft=true", got, op.isForcedSoft(m2), wOuter)
		}
		if got := op.forcedOwnerOf(m1); got != -1 {
			t.Fatalf("no-mappings token chain: mock-1 must remain open (-1), got %d", got)
		}
	})

	t.Run("only_other_one_present", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "0")
		var instr *realExactHTTPInstr
		var meStatus int
		var meBody string
		app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
			mux.HandleFunc("/outer", func(w http.ResponseWriter, r *http.Request) {
				a.record(r)
				status2, body2, err2 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/me", `{"account":"outer-only","access_token":"tok-outer-unrecorded-99999999"}`)
				meStatus = status2
				meBody = body2
				if err2 != nil || status2 != http.StatusOK {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, fmt.Sprintf("me_err:%d:%v", status2, err2))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, body2)
			})
		})

		tOuter := tmplCase(1, app.addr, http.MethodGet, "/outer", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"result":"outer-ok"}`, nil))
		tNbr := tmplCase(2, app.addr, http.MethodGet, "/nbr", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"result":"nbr-ok"}`, nil))
		tOuter.HTTPReq.Timestamp, tOuter.HTTPResp.Timestamp = ms(0), ms(120)
		tNbr.HTTPReq.Timestamp, tNbr.HTTPResp.Timestamp = ms(10), ms(50)

		// Only neighbour's chain is recorded; outer's own /me recording is absent.
		mocks := []*models.Mock{
			mk("mock-1", "/oauth/token", `grant_type=client_credentials`, `{"access_token":"`+tokNbr+`"}`, ms(12), ms(18)),
			mk("mock-nbr-me", "/me", `{"account":"nbr-only","access_token":"`+tokNbr+`"}`, `{"result":"nbr-secret"}`, ms(25), ms(35)),
		}

		cases := []*models.TestCase{tOuter, tNbr}
		h := newTmplHarness(t, &tmplConf{}, cases, nil)
		h.r.config.Test.SelectedTests = map[string][]string{"test-set-0": {tOuter.Name}}
		h.r.mockDB = &prMockDB{filtered: mocks}
		instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
		t.Cleanup(func() { instr.mm.Close() })
		instr.cases = cases
		h.r.instrumentation = instr
		h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

		h.run(t)

		res := h.result(t, tOuter.Name)
		if res.Status == models.TestStatusPassed || strings.Contains(meBody, "nbr-secret") {
			t.Fatalf("only_other_one_present must refuse neighbour's /me: status=%s meStatus=%d meBody=%q", res.Status, meStatus, meBody)
		}
		// Planner must also NOT falsely force mock-1 to outer when only neighbour's chain exists.
		op := h.r.exact.overlap
		op.ensureMockIndex()
		if got := op.forcedOwnerOf(int(op.mockIdxByName["mock-1"])); got != -1 {
			t.Fatalf("only_other_one_present must leave mock-1 open (-1), got forcedOwner=%d", got)
		}
	})
}

// TestOverlapTokenChain_RunTestSet_SharedCookieNotProof verifies shared cookies:
// a load-balancer Set-Cookie passed on by a shared HTTP client jar MUST NOT
// cause Step (2b) to swap two overlapping tests' /rate answers.
func TestOverlapTokenChain_RunTestSet_SharedCookieNotProof(t *testing.T) {
	const host = "alb.shared-jar.example"
	t.Setenv(provenswitch.Env, "1")
	base := time.Date(2026, 12, 26, 10, 10, 0, 0, time.UTC)
	ms := func(v float64) time.Time { return base.Add(time.Duration(v * float64(time.Millisecond))) }

	var instr *realExactHTTPInstr
	app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
		mux.HandleFunc("/checkout", func(w http.ResponseWriter, r *http.Request) {
			a.record(r)
			id := r.URL.Query().Get("id")
			status, rateBody, err := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/rate", `{"pair":"USD-INR"}`)
			if err != nil || status != http.StatusOK {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = io.WriteString(w, fmt.Sprintf("rate_err:%d:%v", status, err))
				return
			}
			status2, ordBody, err2 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/orders", `{"id":"`+id+`"}`)
			if err2 != nil || status2 != http.StatusOK {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = io.WriteString(w, fmt.Sprintf("ord_err:%d:%v", status2, err2))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"r":`+rateBody+`,"o":`+ordBody+`}`)
		})
	})

	t1 := tmplCase(1, app.addr, http.MethodGet, "/checkout?id=ord-1", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"r":{"rate":83.1},"o":{"order":"ord-11111111"}}`, nil))
	t2 := tmplCase(2, app.addr, http.MethodGet, "/checkout?id=ord-2", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"r":{"rate":84.2},"o":{"order":"ord-22222222"}}`, nil))
	t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(100)
	t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(5), ms(105)

	mkCookie := func(name, path, reqCookie, reqBody, setCookie, respBody string, at, res time.Time) *models.Mock {
		m := recordedHTTPPostMock(name, host, path, reqBody, respBody, at)
		m.Spec.ReqTimestampMock = at
		m.Spec.ResTimestampMock = res
		if reqCookie != "" {
			if m.Spec.HTTPReq.Header == nil {
				m.Spec.HTTPReq.Header = map[string]string{}
			}
			m.Spec.HTTPReq.Header["Cookie"] = "AWSALB=" + reqCookie
		}
		if setCookie != "" {
			if m.Spec.HTTPResp.Header == nil {
				m.Spec.HTTPResp.Header = map[string]string{}
			}
			m.Spec.HTTPResp.Header["Set-Cookie"] = "AWSALB=" + setCookie + "; Path=/"
		}
		return m
	}
	// A1 (t1, 10..20) sets AWSALB=alb-cookie-11111111;
	// A2 (t2, 12..18) sets AWSALB=alb-cookie-22222222;
	// B2 (t2, 21..30) sends newest jar cookie alb-cookie-11111111 and sets alb-cookie-33333333;
	// B1 (t1, 31..40) sends alb-cookie-33333333.
	mocks := []*models.Mock{
		mkCookie("mock-1", "/rate", "", `{"pair":"USD-INR"}`, "alb-cookie-11111111", `{"rate":83.1}`, ms(10), ms(20)),
		mkCookie("mock-2", "/rate", "", `{"pair":"USD-INR"}`, "alb-cookie-22222222", `{"rate":84.2}`, ms(12), ms(18)),
		mkCookie("mock-3", "/orders", "alb-cookie-11111111", `{"id":"ord-2"}`, "alb-cookie-33333333", `{"order":"ord-22222222"}`, ms(21), ms(30)),
		mkCookie("mock-4", "/orders", "alb-cookie-33333333", `{"id":"ord-1"}`, "", `{"order":"ord-11111111"}`, ms(31), ms(40)),
	}

	// Verify Step (2b) does NOT assign mock-1 (/rate) to test-2 despite the
	// shared AWSALB Set-Cookie / Cookie jar.
	set := newOverlapTokenChainSet(
		[]*models.TestCase{t1, t2},
		[]int64{t1.HTTPResp.Timestamp.UnixNano(), t2.HTTPResp.Timestamp.UnixNano()},
		mocks,
		[]bool{false, false, false, false},
		nil,
	)
	if set.Aborted() {
		t.Fatalf("unexpected abort: %s", set.FallbackReason())
	}
	if picks := set.ResolveRound([]OverlapTokenChainRoundCall{
		{MockIdx: 0, FitTestIdxs: []int{0, 1}, FixedTest: -1},
		{MockIdx: 1, FitTestIdxs: []int{0, 1}, FixedTest: -1},
		{MockIdx: 2, FixedTest: 1},
		{MockIdx: 3, FixedTest: 0},
	}); len(picks) != 0 {
		t.Fatalf("shared AWSALB cookie must not produce Step 2b picks, got %v", picks)
	}

	// Also verify end-to-end through shipped RunTestSet (strict HTTP ignores
	// AWSALB load-balancer cookies on matching, so both tests get their own rate).
	mocks[2].Spec.HTTPReq.Header["Cookie"] = ""
	mocks[3].Spec.HTTPReq.Header["Cookie"] = ""
	delete(mocks[2].Spec.HTTPReq.Header, "Cookie")
	delete(mocks[3].Spec.HTTPReq.Header, "Cookie")

	cases := []*models.TestCase{t1, t2}
	h := newTmplHarness(t, &tmplConf{}, cases, nil)
	h.r.mockDB = &prMockDB{filtered: mocks}
	h.r.mappingDB = &shMappingDB{
		prMappingDB: &prMappingDB{},
		mapping: &models.Mapping{
			TestSetID: "test-set-0",
			Source:    models.MappingSourceKeployTest,
			TestCases: []models.MappedTestCase{
				{ID: t1.Name, Mocks: []models.MockEntry{{Name: "mock-1"}, {Name: "mock-4"}}},
				{ID: t2.Name, Mocks: []models.MockEntry{{Name: "mock-2"}, {Name: "mock-3"}}},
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
			t.Fatalf("shared cookie swapped %s: status=%s body=%q", tc.Name, res.Status, res.Res.Body)
		}
	}
}

// TestOverlapTokenChain_RunTestSet_PostResponseAsyncAuditNotSwapped verifies
// Post-response/shared-response guards (all 3 variants: two-route with charge id in response, same-route
// with short remaining field + outside-window B_t, and only T selected).
func TestOverlapTokenChain_RunTestSet_PostResponseAsyncAuditNotSwapped(t *testing.T) {
	const host = "charges.async-audit.example"
	type variant struct {
		name         string
		sPath        string
		tPath        string
		sResp        string
		tResp        string
		onlySelectT  bool
		includeBtOut bool
	}
	variants := []variant{
		{
			name:         "two_routes_charge_id_in_response",
			sPath:        "/checkout",
			tPath:        "/renew",
			sResp:        `{"charge":"ch_SSSS1111"}`,
			tResp:        `{"charge":"ch_TTTT2222"}`,
			includeBtOut: true,
		},
		{
			name:         "same_route_short_remaining_no_id_in_response",
			sPath:        "/buy?u=1",
			tPath:        "/buy?u=2",
			sResp:        `{"remaining":95}`,
			tResp:        `{"remaining":90}`,
			includeBtOut: true,
		},
		{
			name:         "only_T_selected",
			sPath:        "/checkout",
			tPath:        "/renew",
			sResp:        `{"charge":"ch_SSSS1111"}`,
			tResp:        `{"charge":"ch_TTTT2222"}`,
			onlySelectT:  true,
			includeBtOut: true,
		},
	}
	for _, v := range variants {
		for _, proven := range []string{"0", "1"} {
			t.Run(v.name+"/proven="+proven, func(t *testing.T) {
				t.Setenv(provenswitch.Env, proven)
				base := time.Date(2026, 12, 26, 10, 15, 0, 0, time.UTC)
				ms := func(n float64) time.Time { return base.Add(time.Duration(n * float64(time.Millisecond))) }

				var instr *realExactHTTPInstr
				app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
					handler := func(w http.ResponseWriter, r *http.Request) {
						a.record(r)
						status, chargeBody, err := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/charges", `{"amount":1000}`)
						if err != nil || status != http.StatusOK {
							w.WriteHeader(http.StatusBadGateway)
							_, _ = io.WriteString(w, fmt.Sprintf("chg_err:%d:%v", status, err))
							return
						}
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusOK)
						if strings.Contains(v.sResp, "remaining") {
							if strings.Contains(chargeBody, "ch_SSSS1111") {
								_, _ = io.WriteString(w, `{"remaining":95}`)
							} else {
								_, _ = io.WriteString(w, `{"remaining":90}`)
							}
						} else {
							_, _ = io.WriteString(w, chargeBody)
						}
					}
					mux.HandleFunc("/checkout", handler)
					mux.HandleFunc("/renew", handler)
					mux.HandleFunc("/buy", handler)
				})

				tS := tmplCase(1, app.addr, http.MethodPost, v.sPath, nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, v.sResp, nil))
				tT := tmplCase(2, app.addr, http.MethodPost, v.tPath, nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, v.tResp, nil))
				tS.HTTPReq.Timestamp, tS.HTTPResp.Timestamp = ms(0), ms(50)
				tT.HTTPReq.Timestamp, tT.HTTPResp.Timestamp = ms(5), ms(120)

				mk := func(name, path, reqBody, respBody string, at, res time.Time) *models.Mock {
					m := recordedHTTPPostMock(name, host, path, reqBody, respBody, at)
					m.Spec.ReqTimestampMock = at
					m.Spec.ResTimestampMock = res
					return m
				}
				mocks := []*models.Mock{
					mk("mock-as", "/charges", `{"amount":1000}`, `{"charge":"ch_SSSS1111"}`, ms(10), ms(15)),
					mk("mock-at", "/charges", `{"amount":1000}`, `{"charge":"ch_TTTT2222"}`, ms(12), ms(20)),
					// S's async audit fires at 55..58ms (after S ended at 50ms, inside T [5,120]).
					mk("mock-bs", "/audit", `{"charge":"ch_SSSS1111"}`, `{"ok":true}`, ms(55), ms(58)),
				}
				if v.includeBtOut {
					// T's async audit fires at 125..128ms (outside both windows).
					mocks = append(mocks, mk("mock-bt", "/audit", `{"charge":"ch_TTTT2222"}`, `{"ok":true}`, ms(125), ms(128)))
				}

				cases := []*models.TestCase{tS, tT}
				h := newTmplHarness(t, &tmplConf{}, cases, nil)
				if v.onlySelectT {
					h.r.config.Test.SelectedTests = map[string][]string{"test-set-0": {tT.Name}}
				}
				h.r.mockDB = &prMockDB{filtered: mocks}
				h.r.mappingDB = &shMappingDB{
					prMappingDB: &prMappingDB{},
					mapping: &models.Mapping{
						TestSetID: "test-set-0",
						Source:    models.MappingSourceKeployTest,
						TestCases: []models.MappedTestCase{
							{ID: tS.Name, Mocks: []models.MockEntry{{Name: "mock-as"}}},
							{ID: tT.Name, Mocks: []models.MockEntry{{Name: "mock-at"}, {Name: "mock-bs"}}},
						},
					},
				}
				instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
				t.Cleanup(func() { instr.mm.Close() })
				instr.cases = cases
				h.r.instrumentation = instr
				h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

				h.run(t)

				checkCases := cases
				if v.onlySelectT {
					checkCases = []*models.TestCase{tT}
				}
				for _, tc := range checkCases {
					res := h.result(t, tc.Name)
					wantBody := v.sResp
					if tc.Name == tT.Name {
						wantBody = v.tResp
					}
					if strings.TrimSpace(res.Res.Body) != wantBody {
						t.Fatalf("%s proven=%s %s got swapped body=%q, want %q", v.name, proven, tc.Name, res.Res.Body, wantBody)
					}
				}
			})
		}
	}
}

// TestOverlapTokenChain_EverydayWordsHostsTablesExcluded proves that
// everyday words, hostnames, SQL table/column identifiers, status
// words, structural headers, and startup/session-cached tokens NEVER act as
// Step (2b) proof.
func TestOverlapTokenChain_EverydayWordsHostsTablesExcluded(t *testing.T) {
	base := time.Date(2026, 12, 26, 10, 20, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }

	t.Run("everyday_words_hosts_tables_and_versions_excluded", func(t *testing.T) {
		excluded := []string{
			"accounts", "sessions", "payments", "returning", "customer_id",
			"order_items", "processing", "completed", "authorized", "pending",
			"orders-svc", "orders-svc-02", "us-east-1a", "us-central1-a",
			"orders_2024", "orders2024", "orders_202412", "events_20241226",
			"gold-tier-3", "worker-node-12", "server-port-8080", "GoldTier2024",
			"cafe2024", "NODE0002",
			"api.service.local", "shop.test", "api2.service.local",
			"db1.internal", "10.0.0.12", "127.0.0.1", "Go-http-client",
			"x-www-form-urlencoded", "InternalServerError", "customerId",
			"us-east-1", "ap-south-1", "v1.2.3", "1.2.3-rc1",
		}
		for _, word := range excluded {
			if !isOverlapTokenExcluded(word) {
				t.Fatalf("isOverlapTokenExcluded(%q) = false, want true", word)
			}
		}
		allowed := []string{
			"tok-iso-alpha-11111111",
			"ch_3N9xK2L8mP4qR7sT",
			"tok-a1b2-c3d4",
			"k9Xm2pQ8vR4w",
			"550e8400-e29b-41d4-a716-446655440000",
			"65a1b2c3d4e5f60718293a4b",
			"01BX5ZZKBKACTAV9WEVGEMMVRZ",
			"83071234",
			"cursor_p2_99a1b2c3",
			"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.abc123def456",
		}
		for _, tok := range allowed {
			if isOverlapTokenExcluded(tok) {
				t.Fatalf("isOverlapTokenExcluded(%q) = true, want false", tok)
			}
		}
	})

	t.Run("sql_normalized_table_name_and_host_header_never_steal", func(t *testing.T) {
		t1 := &models.TestCase{Name: "test-1", HTTPReq: models.HTTPReq{URL: "/a", Timestamp: ms(0)}, HTTPResp: models.HTTPResp{Timestamp: ms(100)}}
		t2 := &models.TestCase{Name: "test-2", HTTPReq: models.HTTPReq{URL: "/b", Timestamp: ms(5)}, HTTPResp: models.HTTPResp{Timestamp: ms(120)}}

		// A1 returns a table name and a numbered host name; B2 has them in SQLNormalized and Host header.
		a1 := recordedHTTPPostMock("m1", "api.local", "/meta", "", `{"table":"accounts_v2","host":"api2.service.local"}`, ms(10))
		a1.Spec.ReqTimestampMock, a1.Spec.ResTimestampMock = ms(10), ms(15)
		b2HTTP := recordedHTTPPostMock("m2", "api2.service.local", "/items", `{"ok":1}`, `{"ok":1}`, ms(50))
		b2HTTP.Spec.HTTPReq.Header = map[string]string{"Host": "api2.service.local", "User-Agent": "Go-http-client/1.1"}
		b2HTTP.Spec.ReqTimestampMock, b2HTTP.Spec.ResTimestampMock = ms(50), ms(60)
		b2PG := &models.Mock{
			Name: "m3",
			Kind: models.PostgresV3,
			Spec: models.MockSpec{
				PostgresV3: &models.PostgresV3Spec{
					Query: &models.PostgresV3QuerySpec{
						SQLNormalized: "SELECT id FROM accounts_v2 WHERE id = $1",
						BindValues:    models.PostgresV3Cells{{Value: "42"}},
					},
				},
				ReqTimestampMock: ms(70),
				ResTimestampMock: ms(80),
			},
		}

		set := newOverlapTokenChainSet(
			[]*models.TestCase{t1, t2},
			[]int64{ms(100).UnixNano(), ms(120).UnixNano()},
			[]*models.Mock{a1, b2HTTP, b2PG},
			[]bool{false, false, false},
			nil,
		)
		if set.Aborted() {
			t.Fatalf("unexpected abort: %s", set.FallbackReason())
		}
		picks := set.ResolveRound([]OverlapTokenChainRoundCall{
			{MockIdx: 0, FitTestIdxs: []int{0, 1}, FixedTest: -1},
			{MockIdx: 1, FixedTest: 1},
			{MockIdx: 2, FixedTest: 1},
		})
		if len(picks) != 0 {
			t.Fatalf("expected 0 picks from Host/SQLNormalized, got %v", picks)
		}
	})

	t.Run("startup_cached_token_in_extra_context_blocks_theft", func(t *testing.T) {
		t1 := &models.TestCase{Name: "test-1", HTTPReq: models.HTTPReq{URL: "/a", Timestamp: ms(0)}, HTTPResp: models.HTTPResp{Timestamp: ms(100)}}
		t2 := &models.TestCase{Name: "test-2", HTTPReq: models.HTTPReq{URL: "/b", Timestamp: ms(5)}, HTTPResp: models.HTTPResp{Timestamp: ms(120)}}

		startup := recordedHTTPPostMock("boot-1", "cfg.local", "/boot", "", `{"tenant_tok":"tok-boot-cached-99999999"}`, ms(-500))
		startup.Spec.ReqTimestampMock, startup.Spec.ResTimestampMock = ms(-500), ms(-490)
		a1 := recordedHTTPPostMock("m1", "cfg.local", "/cfg", "", `{"tenant_tok":"tok-boot-cached-99999999"}`, ms(10))
		a1.Spec.ReqTimestampMock, a1.Spec.ResTimestampMock = ms(10), ms(15)
		b2 := recordedHTTPPostMock("m2", "api.local", "/use", `{"tok":"tok-boot-cached-99999999"}`, `{"ok":true}`, ms(60))
		b2.Spec.ReqTimestampMock, b2.Spec.ResTimestampMock = ms(60), ms(70)

		set := newOverlapTokenChainSet(
			[]*models.TestCase{t1, t2},
			[]int64{ms(100).UnixNano(), ms(120).UnixNano()},
			[]*models.Mock{a1, b2},
			[]bool{false, false},
			[]*models.Mock{startup},
		)
		picks := set.ResolveRound([]OverlapTokenChainRoundCall{
			{MockIdx: 0, FitTestIdxs: []int{0, 1}, FixedTest: -1},
			{MockIdx: 1, FixedTest: 1},
		})
		if len(picks) != 0 {
			t.Fatalf("startup-cached token must not steal open call, got %v", picks)
		}
	})
}

// TestOverlapTokenChain_IncompleteKnowledgeAndProtocols verifies incomplete payloads,
// and cc walk F1-F5: BodyRef/BodySkipped/BodyUndecoded/BodyRaw/PostgresV2/
// cut JSON/NDJSON/outliving calls, real Mongo OP_MSG minus $clusterTime,
// PostgresV3 {a,b} arrays + BindValues, MySQL value+pointer, base64 Generic.
func TestOverlapTokenChain_IncompleteKnowledgeAndProtocols(t *testing.T) {
	base := time.Date(2026, 12, 26, 10, 30, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }
	t1 := &models.TestCase{Name: "test-1", HTTPReq: models.HTTPReq{URL: "/a", Timestamp: ms(0)}, HTTPResp: models.HTTPResp{Timestamp: ms(100)}}
	t2 := &models.TestCase{Name: "test-2", HTTPReq: models.HTTPReq{URL: "/b", Timestamp: ms(5)}, HTTPResp: models.HTTPResp{Timestamp: ms(120)}}
	winEnds := []int64{ms(100).UnixNano(), ms(120).UnixNano()}

	t.Run("incomplete_bodies_abort_with_reason", func(t *testing.T) {
		// 1. Inbound BodyRef
		tcRef := &models.TestCase{
			Name:     "test-ref",
			HTTPReq:  models.HTTPReq{URL: "/up", BodyRef: models.BodyRef{Path: "assets/b1", Size: 2_000_000}, Timestamp: ms(0)},
			HTTPResp: models.HTTPResp{Timestamp: ms(100)},
		}
		m1 := recordedHTTPPostMock("m1", "api.local", "/a", "", `{"tok":"tok-ref-11111111"}`, ms(10))
		m1.Spec.ReqTimestampMock, m1.Spec.ResTimestampMock = ms(10), ms(15)
		s := newOverlapTokenChainSet([]*models.TestCase{tcRef, t2}, winEnds, []*models.Mock{m1}, []bool{false}, nil)
		if !s.Aborted() || s.FallbackReason() != "token_chain_incomplete_payload" {
			t.Fatalf("BodyRef: aborted=%v reason=%q, want token_chain_incomplete_payload", s.Aborted(), s.FallbackReason())
		}

		// 2. HTTPResp.BodySkipped
		mSkip := recordedHTTPPostMock("m-skip", "api.local", "/a", "", "", ms(10))
		mSkip.Spec.HTTPResp.BodySkipped = true
		mSkip.Spec.ReqTimestampMock, mSkip.Spec.ResTimestampMock = ms(10), ms(15)
		s = newOverlapTokenChainSet([]*models.TestCase{t1, t2}, winEnds, []*models.Mock{mSkip}, []bool{false}, nil)
		if !s.Aborted() || s.FallbackReason() != "token_chain_incomplete_payload" {
			t.Fatalf("BodySkipped: aborted=%v reason=%q", s.Aborted(), s.FallbackReason())
		}

		// 3. GRPCResp.BodySkipped
		mGRPC := &models.Mock{
			Name: "m-grpc",
			Kind: models.GRPC_EXPORT,
			Spec: models.MockSpec{
				GRPCResp:         &models.GrpcResp{BodySkipped: true},
				ReqTimestampMock: ms(10),
				ResTimestampMock: ms(15),
			},
		}
		s = newOverlapTokenChainSet([]*models.TestCase{t1, t2}, winEnds, []*models.Mock{mGRPC}, []bool{false}, nil)
		if !s.Aborted() || s.FallbackReason() != "token_chain_incomplete_payload" {
			t.Fatalf("GRPC BodySkipped: aborted=%v reason=%q", s.Aborted(), s.FallbackReason())
		}

		// 4. Cut JSON array '['
		mCutArr := recordedHTTPPostMock("m-arr", "api.local", "/a", "", `["tok-cut-11111111"`, ms(10))
		mCutArr.Spec.ReqTimestampMock, mCutArr.Spec.ResTimestampMock = ms(10), ms(15)
		s = newOverlapTokenChainSet([]*models.TestCase{t1, t2}, winEnds, []*models.Mock{mCutArr}, []bool{false}, nil)
		if !s.Aborted() || s.FallbackReason() != "token_chain_incomplete_payload" {
			t.Fatalf("Cut JSON array: aborted=%v reason=%q", s.Aborted(), s.FallbackReason())
		}

		// 5. PostgresV2 fails closed
		mPG2 := &models.Mock{
			Name: "m-pg2",
			Kind: models.Postgres,
			Spec: models.MockSpec{
				PostgresRequestsV2: []postgres.Request{{}},
				ReqTimestampMock:   ms(10),
				ResTimestampMock:   ms(15),
			},
		}
		s = newOverlapTokenChainSet([]*models.TestCase{t1, t2}, winEnds, []*models.Mock{mPG2}, []bool{false}, nil)
		if !s.Aborted() || s.FallbackReason() != "token_chain_incomplete_payload" {
			t.Fatalf("PostgresV2: aborted=%v reason=%q", s.Aborted(), s.FallbackReason())
		}
	})

	t.Run("ndjson_second_doc_breaks_uniqueness", func(t *testing.T) {
		a1 := recordedHTTPPostMock("m1", "api.local", "/s", "", `{"tok":"tok-ndjson-11111111"}`, ms(10))
		a1.Spec.ReqTimestampMock, a1.Spec.ResTimestampMock = ms(10), ms(15)
		a2 := recordedHTTPPostMock("m2", "api.local", "/s", "", "{\"ok\":1}\n{\"tok\":\"tok-ndjson-11111111\"}\n", ms(12))
		a2.Spec.ReqTimestampMock, a2.Spec.ResTimestampMock = ms(12), ms(18)
		b2 := recordedHTTPPostMock("m3", "api.local", "/u", `{"tok":"tok-ndjson-11111111"}`, `{"ok":1}`, ms(50))
		b2.Spec.ReqTimestampMock, b2.Spec.ResTimestampMock = ms(50), ms(60)
		s := newOverlapTokenChainSet([]*models.TestCase{t1, t2}, winEnds, []*models.Mock{a1, a2, b2}, []bool{false, false, false}, nil)
		if s.Aborted() {
			t.Fatalf("valid NDJSON should not abort: %s", s.FallbackReason())
		}
		if picks := s.ResolveRound([]OverlapTokenChainRoundCall{
			{MockIdx: 0, FitTestIdxs: []int{0, 1}, FixedTest: -1},
			{MockIdx: 1, FitTestIdxs: []int{0, 1}, FixedTest: -1},
			{MockIdx: 2, FixedTest: 1},
		}); len(picks) != 0 {
			t.Fatalf("NDJSON duplicate token must not pick, got %v", picks)
		}
	})

	t.Run("mongo_op_msg_works_and_ignores_clusterTime", func(t *testing.T) {
		mA := &models.Mock{
			Name: "mongo-a",
			Kind: models.Mongo,
			Spec: models.MockSpec{
				MongoResponses: []models.MongoResponse{{
					Message: models.MongoOpMessage{
						Sections: []string{`{ SectionSingle msg: {"ok":1,"$clusterTime":{"signature":{"hash":"hash-cluster-99999999"}},"cursor":{"firstBatch":[{"token":"tok-mongo-55443322"}]}} }`},
					},
				}},
				ReqTimestampMock: ms(10),
				ResTimestampMock: ms(15),
			},
		}
		mBClusterOnly := &models.Mock{
			Name: "mongo-b-ct",
			Kind: models.Mongo,
			Spec: models.MockSpec{
				MongoRequests: []models.MongoRequest{{
					Message: models.MongoOpMessage{
						Sections: []string{`{ SectionSingle msg: {"find":"orders","$clusterTime":{"signature":{"hash":"hash-cluster-99999999"}}} }`},
					},
				}},
				ReqTimestampMock: ms(50),
				ResTimestampMock: ms(55),
			},
		}
		mBToken := &models.Mock{
			Name: "mongo-b-tok",
			Kind: models.Mongo,
			Spec: models.MockSpec{
				MongoRequests: []models.MongoRequest{{
					Message: models.MongoOpMessage{
						Sections: []string{`{ SectionSingle msg: {"find":"orders","filter":{"token":"tok-mongo-55443322"}} }`},
					},
				}},
				ReqTimestampMock: ms(60),
				ResTimestampMock: ms(65),
			},
		}
		s := newOverlapTokenChainSet([]*models.TestCase{t1, t2}, winEnds, []*models.Mock{mA, mBClusterOnly, mBToken}, []bool{false, false, false}, nil)
		if s.Aborted() {
			t.Fatalf("real Mongo OP_MSG must not abort: %s", s.FallbackReason())
		}
		// $clusterTime carrier (owner 0) must be ignored; real token carrier (owner 1) must win.
		picks := s.ResolveRound([]OverlapTokenChainRoundCall{
			{MockIdx: 0, FitTestIdxs: []int{0, 1}, FixedTest: -1},
			{MockIdx: 1, FixedTest: 0},
			{MockIdx: 2, FixedTest: 1},
		})
		if picks[0] != 1 {
			t.Fatalf("Mongo OP_MSG picks=%v, want mock 0 -> test 1", picks)
		}
	})

	t.Run("postgres_text_array_does_not_abort_and_bind_value_resolves", func(t *testing.T) {
		mA := &models.Mock{
			Name: "pg-a",
			Kind: models.PostgresV3,
			Spec: models.MockSpec{
				PostgresV3: &models.PostgresV3Spec{
					Query: &models.PostgresV3QuerySpec{
						SQLNormalized: "INSERT INTO sessions RETURNING token, tags",
						Response: &models.PostgresV3Response{
							Rows: []models.PostgresV3Cells{
								{{Value: "tok-pg-arr-77889900"}, {Value: "{tagA,tagB}"}},
							},
						},
					},
				},
				ReqTimestampMock: ms(10),
				ResTimestampMock: ms(15),
			},
		}
		mB := &models.Mock{
			Name: "pg-b",
			Kind: models.PostgresV3,
			Spec: models.MockSpec{
				PostgresV3: &models.PostgresV3Spec{
					Query: &models.PostgresV3QuerySpec{
						SQLNormalized: "SELECT * FROM sessions WHERE token = $1",
						BindValues:    models.PostgresV3Cells{{Value: "tok-pg-arr-77889900"}},
					},
				},
				ReqTimestampMock: ms(50),
				ResTimestampMock: ms(55),
			},
		}
		s := newOverlapTokenChainSet([]*models.TestCase{t1, t2}, winEnds, []*models.Mock{mA, mB}, []bool{false, false}, nil)
		if s.Aborted() {
			t.Fatalf("Postgres text[] array must not abort: %s", s.FallbackReason())
		}
		picks := s.ResolveRound([]OverlapTokenChainRoundCall{
			{MockIdx: 0, FitTestIdxs: []int{0, 1}, FixedTest: -1},
			{MockIdx: 1, FixedTest: 1},
		})
		if picks[0] != 1 {
			t.Fatalf("PostgresV3 picks=%v, want mock 0 -> test 1", picks)
		}
	})

	t.Run("mysql_value_types_and_base64_generic_resolve", func(t *testing.T) {
		mMySQLA := &models.Mock{
			Name: "my-a",
			Kind: models.MySQL,
			Spec: models.MockSpec{
				MySQLResponses: []mysql.Response{{
					Message: mysql.TextResultSet{
						Rows: []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Value: "tok-mysql-val-11223344"}}}},
					},
				}},
				ReqTimestampMock: ms(10),
				ResTimestampMock: ms(15),
			},
		}
		mMySQLB := &models.Mock{
			Name: "my-b",
			Kind: models.MySQL,
			Spec: models.MockSpec{
				MySQLRequests: []mysql.Request{{
					Message: mysql.StmtExecutePacket{
						Parameters: []mysql.Parameter{{Value: "tok-mysql-val-11223344"}},
					},
				}},
				ReqTimestampMock: ms(50),
				ResTimestampMock: ms(55),
			},
		}
		mGenA := &models.Mock{
			Name: "gen-a",
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				GenericResponses: []models.Payload{{
					Message: []models.OutputBinary{{
						Type: "base64",
						Data: base64.StdEncoding.EncodeToString([]byte(`{"tok":"tok-gen-b64-66778899"}`)),
					}},
				}},
				ReqTimestampMock: ms(12),
				ResTimestampMock: ms(16),
			},
		}
		mGenB := &models.Mock{
			Name: "gen-b",
			Kind: models.GENERIC,
			Spec: models.MockSpec{
				GenericRequests: []models.Payload{{
					Message: []models.OutputBinary{{
						Type: "base64",
						Data: base64.StdEncoding.EncodeToString([]byte(`{"tok":"tok-gen-b64-66778899"}`)),
					}},
				}},
				ReqTimestampMock: ms(60),
				ResTimestampMock: ms(65),
			},
		}
		s := newOverlapTokenChainSet([]*models.TestCase{t1, t2}, winEnds, []*models.Mock{mMySQLA, mMySQLB, mGenA, mGenB}, []bool{false, false, false, false}, nil)
		if s.Aborted() {
			t.Fatalf("MySQL value + Generic base64 must not abort: %s", s.FallbackReason())
		}
		picks := s.ResolveRound([]OverlapTokenChainRoundCall{
			{MockIdx: 0, FitTestIdxs: []int{0, 1}, FixedTest: -1},
			{MockIdx: 1, FixedTest: 1},
			{MockIdx: 2, FitTestIdxs: []int{0, 1}, FixedTest: -1},
			{MockIdx: 3, FixedTest: 0},
		})
		if picks[0] != 1 || picks[2] != 0 {
			t.Fatalf("MySQL/Generic picks=%v, want 0->1 and 2->0", picks)
		}
	})
}

// TestOverlapTokenChain_AtomicRoundAndNoLend proves atomic per-round
// capacity check under hasCounts and delivery guards (IsMessageDelivery and
// IsAnswerPlaced never picked or cascaded).
func TestOverlapTokenChain_AtomicRoundAndNoLend(t *testing.T) {
	base := time.Date(2026, 12, 26, 10, 40, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }

	t.Run("contradictory_round_rolls_back_atomically", func(t *testing.T) {
		t1 := &models.TestCase{Name: "test-1", HTTPReq: models.HTTPReq{URL: "/a", Timestamp: ms(0)}, HTTPResp: models.HTTPResp{Timestamp: ms(100)}}
		t2 := &models.TestCase{Name: "test-2", HTTPReq: models.HTTPReq{URL: "/b", Timestamp: ms(5)}, HTTPResp: models.HTTPResp{Timestamp: ms(120)}}

		m1 := recordedHTTPPostMock("m1", "api.local", "/tok", "", `{"t":"tok-atom-11111111"}`, ms(10))
		m1.Spec.ReqTimestampMock, m1.Spec.ResTimestampMock = ms(10), ms(15)
		m2 := recordedHTTPPostMock("m2", "api.local", "/tok", "", `{"t":"tok-atom-22222222"}`, ms(12))
		m2.Spec.ReqTimestampMock, m2.Spec.ResTimestampMock = ms(12), ms(17)
		m3 := recordedHTTPPostMock("m3", "api.local", "/use", `{"a":"tok-atom-11111111","b":"tok-atom-22222222"}`, `{"ok":1}`, ms(105))
		m3.Spec.ReqTimestampMock, m3.Spec.ResTimestampMock = ms(105), ms(110)

		op := &overlapPlan{
			fromWindows: true,
			wins: []overlapWinSpan{
				{test: "test-1", start: ms(0).UnixNano(), end: ms(100).UnixNano()},
				{test: "test-2", start: ms(5).UnixNano(), end: ms(120).UnixNano()},
			},
			mocks: []overlapTimedMock{
				{name: "m1", at: ms(10).UnixNano(), reqAt: ms(10).UnixNano(), resAt: ms(15).UnixNano()},
				{name: "m2", at: ms(12).UnixNano(), reqAt: ms(12).UnixNano(), resAt: ms(17).UnixNano()},
				{name: "m3", at: ms(105).UnixNano(), reqAt: ms(105).UnixNano(), resAt: ms(110).UnixNano()},
			},
			compSize:     []int32{2},
			compWinStart: []int32{0},
			compWinEnd:   []int32{2},
			mockComp:     []int32{0, 0, 0},
		}
		// test-1 has cap 1, test-2 has cap 2 (m3 already uses 1 of test-2's 2 -> remCap[test-2]=1).
		// Both m1 and m2 carry tokens to m3 (test-2), exceeding remCap[test-2]==1 -> whole round MUST roll back!
		mappings := map[string][]models.MockEntry{
			"test-1": {{Name: "m1"}},
			"test-2": {{Name: "m2"}, {Name: "m3"}},
		}
		tcByName := map[string]*models.TestCase{"test-1": t1, "test-2": t2}
		op.initOverlapExactMatchWithContext("ts", tcByName, []*models.Mock{m1, m2, m3}, nil, mappings, nil, nil, newOverlapTokenChainSet, nil, defaultOverlapExactMatchBounds(), zap.NewNop())

		// Only m3 (Step 1) should be forced; neither m1 nor m2 may be partially committed!
		if op.forcedOwner != nil && (op.forcedOwner[0] >= 0 || op.forcedOwner[1] >= 0) {
			t.Fatalf("contradictory round committed partial pick: forcedOwner=%v", op.forcedOwner)
		}
	})

	t.Run("noLend_delivery_and_answer_placed_never_picked", func(t *testing.T) {
		t1 := &models.TestCase{Name: "test-1", HTTPReq: models.HTTPReq{URL: "/a", Timestamp: ms(0)}, HTTPResp: models.HTTPResp{Timestamp: ms(100)}}
		t2 := &models.TestCase{Name: "test-2", HTTPReq: models.HTTPReq{URL: "/b", Timestamp: ms(5)}, HTTPResp: models.HTTPResp{Timestamp: ms(120)}}

		const sqsTok = "sqs-job-token-99887766"
		sqsDeliv := recordedHTTPPostMock("sqs-1", "sqs.us-east-1.local", "/queue?Action=ReceiveMessage",
			`Action=ReceiveMessage&MaxNumberOfMessages=1`,
			`<ReceiveMessageResponse><ReceiveMessageResult><Message><Body>`+sqsTok+`</Body></Message></ReceiveMessageResult></ReceiveMessageResponse>`,
			ms(10))
		sqsDeliv.Spec.ReqTimestampMock, sqsDeliv.Spec.ResTimestampMock = ms(10), ms(15)
		if !models.IsMessageDelivery(sqsDeliv) {
			t.Fatal("test setup: sqsDeliv must satisfy models.IsMessageDelivery")
		}
		ack := recordedHTTPPostMock("sqs-ack", "api.local", "/ack", `{"tok":"`+sqsTok+`"}`, `{"ok":1}`, ms(60))
		ack.Spec.ReqTimestampMock, ack.Spec.ResTimestampMock = ms(60), ms(65)

		set := newOverlapTokenChainSet([]*models.TestCase{t1, t2}, []int64{ms(100).UnixNano(), ms(120).UnixNano()}, []*models.Mock{sqsDeliv, ack}, []bool{false, false}, nil)
		picks := set.ResolveRound([]OverlapTokenChainRoundCall{
			{MockIdx: 0, FitTestIdxs: []int{0, 1}, FixedTest: -1},
			{MockIdx: 1, FixedTest: 1},
		})
		if len(picks) != 0 {
			t.Fatalf("IsMessageDelivery must never be picked, got %v", picks)
		}

		// Also verify IsAnswerPlaced (e.g. Redis BRPOP) is never picked.
		const popTok = "brpop-job-token-55443322"
		unregister := models.RegisterAnswerPlaced(models.HTTP, func(m *models.Mock) bool {
			return m != nil && m.Spec.Metadata["operation"] == "Step2bAnswerPlacedPop"
		})
		t.Cleanup(unregister)
		mPop := recordedHTTPPostMock("pop-1", "redis.local", "/brpop", `{"q":"jobs"}`, `{"job":"`+popTok+`"}`, ms(12))
		mPop.Spec.Metadata["operation"] = "Step2bAnswerPlacedPop"
		mPop.Spec.ReqTimestampMock, mPop.Spec.ResTimestampMock = ms(12), ms(17)
		if !models.IsAnswerPlaced(mPop) {
			t.Fatal("test setup: mPop must satisfy models.IsAnswerPlaced")
		}
		ack2 := recordedHTTPPostMock("pop-ack", "api.local", "/ack", `{"tok":"`+popTok+`"}`, `{"ok":1}`, ms(62))
		ack2.Spec.ReqTimestampMock, ack2.Spec.ResTimestampMock = ms(62), ms(67)
		set2 := newOverlapTokenChainSet([]*models.TestCase{t1, t2}, []int64{ms(100).UnixNano(), ms(120).UnixNano()}, []*models.Mock{mPop, ack2}, []bool{false, false}, nil)
		if picks2 := set2.ResolveRound([]OverlapTokenChainRoundCall{
			{MockIdx: 0, FitTestIdxs: []int{0, 1}, FixedTest: -1},
			{MockIdx: 1, FixedTest: 1},
		}); len(picks2) != 0 {
			t.Fatalf("IsAnswerPlaced must never be picked, got %v", picks2)
		}
	})
}

// TestOverlapTokenChain_DatesNegativeOffsetsAndUnicode verifies date/offset exclusions
// (New York negative UTC offset fractional tails, SQL space timestamps,
// YYYY_MM_DD / DD-MM-YYYY), Unicode boundaries, and inverted clocks.
func TestOverlapTokenChain_DatesNegativeOffsetsAndUnicode(t *testing.T) {
	badDates := []string{
		"2026-12-26",
		"2026_12_26",
		"26-12-2026",
		"12-26-2026",
		"2026-12-26T00:05:12.123-05:00",
		"2026-12-26 00:05:12.123456-05:00",
		"2026-12-26 00:05:12-05",
		"12.123-05",
		"12.123456-05",
		"12.123456-0500",
		"12.123+0530",
		"00.123456789Z",
	}
	for _, d := range badDates {
		if !isOverlapTokenExcluded(d) {
			t.Fatalf("date/timestamp %q was NOT excluded", d)
		}
	}

	// Scan a full New York SQL timestamp string to verify no split fragment leaks.
	out := make(map[string]struct{})
	if reason := scanWholeTokens("ts=2026-12-26 00:05:12.123456-05:00 ny=2026-12-26T00:05:12.123-05:00", out); reason != "" {
		t.Fatalf("scanWholeTokens err: %s", reason)
	}
	if len(out) != 0 {
		t.Fatalf("negative-offset timestamp leaked tokens: %v", out)
	}

	// Unicode letter adjacent to ASCII digits must not yield substring token.
	clear(out)
	if reason := scanWholeTokens("\u00e9abcd12345678", out); reason != "" {
		t.Fatalf("scanWholeTokens unicode err: %s", reason)
	}
	if len(out) != 0 {
		t.Fatalf("non-ASCII word boundary leaked substring token: %v", out)
	}

	// Inverted clocks rejected cleanly.
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	inv := recordedHTTPPostMock("inv", "api.local", "/a", "", `{"tok":"tok-inv-11111111"}`, base)
	inv.Spec.ReqTimestampMock = base.Add(20 * time.Millisecond)
	inv.Spec.ResTimestampMock = base.Add(10 * time.Millisecond)
	if _, _, valid := overlapMockStrictReqResNano(inv); valid {
		t.Fatal("inverted reqAt > resAt must report valid=false")
	}
}

// BenchmarkOverlapTokenChain_50PageChain proves a 50-page cursor chain
// builds OverlapTokenChainSet ONCE and resolves all 49 hops purely in memory.
func BenchmarkOverlapTokenChain_50PageChain(b *testing.B) {
	const pages = 50
	base := time.Date(2026, 12, 26, 11, 0, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }

	t1 := &models.TestCase{Name: "test-1", HTTPReq: models.HTTPReq{URL: "/list?p=1", Timestamp: ms(0)}, HTTPResp: models.HTTPResp{Timestamp: ms(pages*20 + 20)}}
	t2 := &models.TestCase{Name: "test-2", HTTPReq: models.HTTPReq{URL: "/list?p=2", Timestamp: ms(5)}, HTTPResp: models.HTTPResp{Timestamp: ms(pages*20 + 100)}}
	winEnds := []int64{t1.HTTPResp.Timestamp.UnixNano(), t2.HTTPResp.Timestamp.UnixNano()}

	mocks := make([]*models.Mock, 0, pages)
	outsideMask := make([]bool, pages)
	for i := 0; i < pages; i++ {
		reqBody := `{"page":0}`
		if i > 0 {
			reqBody = fmt.Sprintf(`{"cursor":"cur-page-%04d-99a1b2c3"}`, i-1)
		}
		respBody := fmt.Sprintf(`{"next_cursor":"cur-page-%04d-99a1b2c3"}`, i)
		m := recordedHTTPPostMock(fmt.Sprintf("page-%d", i), "api.local", "/pages", reqBody, respBody, ms(10+i*20))
		m.Spec.ReqTimestampMock = ms(10 + i*20)
		m.Spec.ResTimestampMock = ms(15 + i*20)
		mocks = append(mocks, m)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for iter := 0; iter < b.N; iter++ {
		set := newOverlapTokenChainSet([]*models.TestCase{t1, t2}, winEnds, mocks, outsideMask, nil)
		if set.Aborted() {
			b.Fatalf("aborted: %s", set.FallbackReason())
		}
		fixed := make([]int, pages)
		for i := range fixed {
			fixed[i] = -1
		}
		fixed[pages-1] = 1
		resolved := 0
		for round := 0; round < pages; round++ {
			rc := make([]OverlapTokenChainRoundCall, pages)
			for i := 0; i < pages; i++ {
				if fixed[i] >= 0 {
					rc[i] = OverlapTokenChainRoundCall{MockIdx: int32(i), FixedTest: fixed[i]}
				} else {
					rc[i] = OverlapTokenChainRoundCall{MockIdx: int32(i), FitTestIdxs: []int{0, 1}, FixedTest: -1}
				}
			}
			picks := set.ResolveRound(rc)
			if len(picks) == 0 {
				break
			}
			for mIdx, owner := range picks {
				fixed[mIdx] = owner
				resolved++
			}
		}
		if resolved != pages-1 {
			b.Fatalf("resolved=%d, want %d", resolved, pages-1)
		}
	}
}

// BenchmarkOverlapTokenChain_2000Tests measures whole-recording Step (2b)
// build+resolve time and memory on a 2,000-test / 4,000-mock recording with
// 2 KB payloads (~8 MB total) and 10 overlapping pairs.
func BenchmarkOverlapTokenChain_2000Tests(b *testing.B) {
	const (
		numTests = 2000
		padBytes = 1800
	)
	base := time.Date(2026, 12, 26, 11, 30, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }
	pad := strings.Repeat("alpha beta gamma delta ", padBytes/23)

	tests := make([]*models.TestCase, 0, numTests)
	winEnds := make([]int64, 0, numTests)
	mocks := make([]*models.Mock, 0, numTests*2)
	outsideMask := make([]bool, 0, numTests*2)

	tCursor := 0
	for i := 0; i < numTests; i++ {
		st := tCursor
		en := tCursor + 100
		if i < 20 && i%2 == 1 {
			st = tCursor - 80
			en = tCursor + 40
		}
		tc := &models.TestCase{
			Name:     fmt.Sprintf("test-%04d", i+1),
			HTTPReq:  models.HTTPReq{URL: fmt.Sprintf("/item/%d", i+1), Timestamp: ms(st)},
			HTTPResp: models.HTTPResp{Body: fmt.Sprintf(`{"ok":true,"note":%q}`, pad), Timestamp: ms(en)},
		}
		tests = append(tests, tc)
		winEnds = append(winEnds, ms(en).UnixNano())

		tok := fmt.Sprintf("tok-bench-%08d", 10000000+i)
		m1 := recordedHTTPPostMock(fmt.Sprintf("m-%04d-a", i+1), "auth.local", "/oauth/token",
			`grant_type=client_credentials`,
			fmt.Sprintf(`{"access_token":%q,"service":"orders-svc-02","region":"us-east-1a","desc":%q}`, tok, pad),
			ms(st+10))
		m1.Spec.ReqTimestampMock, m1.Spec.ResTimestampMock = ms(st+10), ms(st+15)
		m2 := recordedHTTPPostMock(fmt.Sprintf("m-%04d-b", i+1), "api.local", "/me",
			fmt.Sprintf(`{"access_token":%q}`, tok),
			fmt.Sprintf(`{"user":"u-%d","tier":"gold-tier-3","desc":%q}`, i+1, pad),
			ms(st+50))
		m2.Spec.ReqTimestampMock, m2.Spec.ResTimestampMock = ms(st+50), ms(st+60)
		mocks = append(mocks, m1, m2)
		outsideMask = append(outsideMask, false, false)

		if i >= 20 || i%2 == 1 {
			tCursor += 120
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for iter := 0; iter < b.N; iter++ {
		set := newOverlapTokenChainSet(tests, winEnds, mocks, outsideMask, nil)
		if set.Aborted() {
			b.Fatalf("aborted: %s", set.FallbackReason())
		}
	}
}

// TestOverlapTokenChain_RunTestSet_EarlierNeighbourNoMappings verifies that a
// token-proven recording stays ahead of earlier unproven open recordings of the
// same exact group when mappings.yaml is absent (even when an unselected
// neighbour started earlier on the same endpoint), is never promoted into
// another endpoint's Tier 1, and rejects colon/slash non-token labels.
func TestOverlapTokenChain_RunTestSet_EarlierNeighbourNoMappings(t *testing.T) {
	const host = "127.0.0.1:8097"
	base := time.Date(2026, 12, 25, 23, 2, 37, 900_000_000, time.UTC)
	ms := func(v float64) time.Time { return base.Add(time.Duration(v * float64(time.Millisecond))) }

	mk := func(name, path, reqBody, respBody string, at, res time.Time) *models.Mock {
		m := recordedHTTPPostMock(name, host, path, reqBody, respBody, at)
		m.Spec.ReqTimestampMock = at
		m.Spec.ResTimestampMock = res
		return m
	}

	tokNbr := "tok9e3779b1q00001"
	tokOut := "tok3c6ef362q00002"

	for _, mode := range []string{"", "1"} {
		label := "default_proven_off"
		if mode == "1" {
			label = "proven_on"
		}
		t.Run("earlier_neighbour_outer_only_"+label, func(t *testing.T) {
			t.Setenv(provenswitch.Env, mode)
			var instr *realExactHTTPInstr
			var gotSecond string
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/ask/oschain_w", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					status1, body1, err1 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/oschain_w", `{"ref":"","sku":"sku-1"}`)
					if err1 != nil || status1 != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("step1_err:%d:%v", status1, err1))
						return
					}
					var resp1 struct {
						Answer string `json:"answer"`
					}
					if err := json.Unmarshal([]byte(body1), &resp1); err != nil || resp1.Answer == "" {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, "bad_step1:"+body1)
						return
					}
					req2 := fmt.Sprintf(`{"ref":%q,"sku":"sku-1"}`, resp1.Answer)
					status2, body2, err2 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/oschain_w", req2)
					if err2 != nil || status2 != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("step2_err:%d:%v:tok=%s", status2, err2, resp1.Answer))
						return
					}
					gotSecond = body2
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, body2)
				})
			})

			tNbr := tmplCase(1, app.addr, http.MethodGet, "/ask/oschain_w?k=1", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"done":"nbr"}`, nil))
			tOut := tmplCase(2, app.addr, http.MethodGet, "/ask/oschain_w?k=2", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"done":"outer"}`, nil))
			tNbr.HTTPReq.Timestamp, tNbr.HTTPResp.Timestamp = ms(1), ms(313)
			tOut.HTTPReq.Timestamp, tOut.HTTPResp.Timestamp = ms(11), ms(421)

			mocks := []*models.Mock{
				mk("mock-0", "/oschain_w", `{"ref":"","sku":"sku-1"}`, `{"answer":"`+tokNbr+`"}`, ms(291), ms(292)),
				mk("mock-1", "/oschain_w", `{"ref":"","sku":"sku-1"}`, `{"answer":"`+tokOut+`"}`, ms(300), ms(301)),
				mk("mock-2", "/oschain_w", `{"ref":"`+tokOut+`","sku":"sku-1"}`, `{"done":"outer"}`, ms(340), ms(342)),
			}

			cases := []*models.TestCase{tNbr, tOut}
			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.config.Test.SelectedTests = map[string][]string{"test-set-0": {tOut.Name}}
			h.r.mockDB = &prMockDB{filtered: mocks}
			instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			t.Cleanup(func() { instr.mm.Close() })
			instr.cases = cases
			h.r.instrumentation = instr
			h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

			h.run(t)

			res := h.result(t, tOut.Name)
			if res.Status != models.TestStatusPassed || gotSecond != `{"done":"outer"}` {
				t.Fatalf("mode=%q: outer test failed (deferred token-proven mock behind earlier open neighbour): status=%s body=%q gotSecond=%q",
					mode, res.Status, res.Res.Body, gotSecond)
			}
		})
	}

	t.Run("cross_endpoint_does_not_promote_other_token_proven_mock", func(t *testing.T) {
		t1 := &models.TestCase{
			Name:     "test-1",
			Kind:     models.HTTP,
			HTTPReq:  models.HTTPReq{Method: models.Method("POST"), URL: "http://app.local/checkout", Timestamp: ms(0)},
			HTTPResp: models.HTTPResp{StatusCode: 200, Body: `{"done":"t1-ans-88z9y7x6"}`, Timestamp: ms(200)},
		}
		t2 := &models.TestCase{
			Name:     "test-2",
			Kind:     models.HTTP,
			HTTPReq:  models.HTTPReq{Method: models.Method("GET"), URL: "http://app.local/status", Timestamp: ms(10)},
			HTTPResp: models.HTTPResp{StatusCode: 200, Body: `{"done":"t2-ans-99a1b2c3"}`, Timestamp: ms(120)},
		}
		t3 := &models.TestCase{
			Name:     "test-3",
			Kind:     models.HTTP,
			HTTPReq:  models.HTTPReq{Method: models.Method("GET"), URL: "http://app.local/status", Timestamp: ms(300)},
			HTTPResp: models.HTTPResp{StatusCode: 200, Body: `{"done":"t3-ans-77a6b5c4"}`, Timestamp: ms(350)},
		}
		mocks := []*models.Mock{
			mk("mock-t2-tok", "/oschain_w", `{"ref":"","sku":"sku-1"}`, `{"answer":"`+tokOut+`"}`, ms(20), ms(25)),
			mk("mock-t2-use", "/use", `{"ref":"`+tokOut+`","sku":"sku-1"}`, `{"done":"t2-ans-99a1b2c3"}`, ms(40), ms(45)),
			mk("mock-t1-late", "/oschain_w", `{"ref":"","sku":"sku-1"}`, `{"answer":"`+tokNbr+`"}`, ms(150), ms(155)),
			mk("mock-t1-use", "/use", `{"ref":"`+tokNbr+`","sku":"sku-1"}`, `{"done":"t1-ans-88z9y7x6"}`, ms(160), ms(165)),
			mk("mock-t3-use", "/use", `{"ref":"tok-t3-00112233","sku":"sku-1"}`, `{"done":"t3-ans-77a6b5c4"}`, ms(310), ms(315)),
		}
		cases := []*models.TestCase{t1, t2, t3}
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidatesWithCounts("test-set-0", cases, nil, true, nil, mocks)

		if gotOwner := p.overlap.forcedOwnerOf(0); gotOwner != 1 || !p.overlap.isForcedToken(0) {
			t.Fatalf("expected mock-t2-tok (idx 0) to be token-forced to t2 (idx 1), got owner=%d isForcedToken=%v",
				gotOwner, p.overlap.isForcedToken(0))
		}
		p.noteOverlapBegin(t1.Name)
		cands := p.overlapCandidatesFor(t1.Name)
		if len(cands) == 0 || cands[0] != "mock-t1-late" {
			t.Fatalf("t1 promoted t2's token-proven mock ahead of own mock-t1-late: got %v", cands)
		}
	})

	t.Run("colon_and_slash_non_token_segments_rejected", func(t *testing.T) {
		for _, nonTok := range []string{
			"orders-svc-02",
			"us-east-1a",
			"orders_2016",
			"gold-tier-3",
			"host1:svc2",
			"v1/node-02",
			"zone:us-east-1a",
			"prod/gold-tier-3",
			"rack12-node03",
			"k8s-node12",
			"db01-web02",
			"server01a",
			"region12east",
			"orders2024archive",
			"region12eastcoast",
			"customer42account",
			"3tier2024",
		} {
			if !isOverlapTokenExcluded(nonTok) {
				t.Fatalf("non-token %q was NOT excluded", nonTok)
			}
		}
		for _, realTok := range []string{
			"tok9e3779b1q00001",
			"tok3c6ef362q00002",
			"tok0663ead7cbbc5b",
			"550e8400-e29b-41d4-a716-446655440000",
			"sk_live_7f8e9d0c1b2a3f4e",
			"ab12cdef",
			"12abc345",
			"ord-8f3a9c1d",
		} {
			if isOverlapTokenExcluded(realTok) {
				t.Fatalf("real token %q was wrongly excluded", realTok)
			}
		}
	})

	// An exclusive pre-overlap recording (!mockUncertain) in the same
	// exact group MUST NOT be reordered behind a later overlapping
	// token-proven recording.
	t.Run("exclusive_pre_overlap_not_reordered_behind_token_proven", func(t *testing.T) {
		tOut := &models.TestCase{
			Name:     "test-1",
			Kind:     models.HTTP,
			HTTPReq:  models.HTTPReq{Method: models.Method("GET"), URL: "http://app.local/ask?k=1", Timestamp: ms(0)},
			HTTPResp: models.HTTPResp{StatusCode: 200, Body: `{"done":"outer"}`, Timestamp: ms(400)},
		}
		tNbr := &models.TestCase{
			Name:     "test-2",
			Kind:     models.HTTP,
			HTTPReq:  models.HTTPReq{Method: models.Method("GET"), URL: "http://app.local/ask?k=2", Timestamp: ms(80)},
			HTTPResp: models.HTTPResp{StatusCode: 200, Body: `{"done":"nbr"}`, Timestamp: ms(200)},
		}
		mocks := []*models.Mock{
			// Exclusive pre-overlap call of tOut (outside tNbr [80,200]): !mockUncertain.
			mk("mock-1-excl", "/oschain_w", `{"ref":"","sku":"sku-1"}`, `{"answer":"tok1111aaaa2222"}`, ms(20), ms(25)),
			// Overlapping call of tNbr.
			mk("mock-nbr", "/oschain_w", `{"ref":"","sku":"sku-1"}`, `{"answer":"`+tokNbr+`"}`, ms(90), ms(95)),
			// Overlapping call of tOut, token-proven via mock-3-anchor at [350,355].
			mk("mock-2-tok", "/oschain_w", `{"ref":"","sku":"sku-1"}`, `{"answer":"`+tokOut+`"}`, ms(100), ms(105)),
			mk("mock-3-anchor", "/oschain_w", `{"ref":"`+tokOut+`","sku":"sku-1"}`, `{"done":"outer"}`, ms(350), ms(355)),
		}
		cases := []*models.TestCase{tOut, tNbr}
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidatesWithCounts("test-set-0", cases, nil, true, nil, mocks)

		if gotOwner := p.overlap.forcedOwnerOf(2); gotOwner != 0 || !p.overlap.isForcedToken(2) {
			t.Fatalf("expected mock-2-tok (idx 2) token-forced to tOut (0), got owner=%d isForcedToken=%v",
				gotOwner, p.overlap.isForcedToken(2))
		}
		p.noteOverlapBegin(tOut.Name)
		cands := p.overlapCandidatesFor(tOut.Name)
		if len(cands) < 3 || cands[0] != "mock-1-excl" || cands[1] != "mock-2-tok" || cands[2] != "mock-3-anchor" {
			t.Fatalf("exclusive pre-overlap mock-1-excl reordered behind token-proven mock-2-tok: got %v", cands)
		}
	})

	// If an exact group has a non-unplanned second recording planned to
	// wIdx (who == wIdx) alongside a token-proven recording for wIdx, the
	// planned recording MUST NOT be dropped from out.
	t.Run("planned_second_call_not_dropped_when_token_proven_in_same_exact_group", func(t *testing.T) {
		tOut := &models.TestCase{
			Name:     "test-1",
			Kind:     models.HTTP,
			HTTPReq:  models.HTTPReq{Method: models.Method("GET"), URL: "http://app.local/ask?k=1", Timestamp: ms(0)},
			HTTPResp: models.HTTPResp{StatusCode: 200, Body: `{"done":"outer"}`, Timestamp: ms(400)},
		}
		tNbr := &models.TestCase{
			Name:     "test-2",
			Kind:     models.HTTP,
			HTTPReq:  models.HTTPReq{Method: models.Method("GET"), URL: "http://app.local/ask?k=2", Timestamp: ms(80)},
			HTTPResp: models.HTTPResp{StatusCode: 200, Body: `{"done":"nbr"}`, Timestamp: ms(200)},
		}
		mocks := []*models.Mock{
			mk("mock-1-planned", "/oschain_w", `{"ref":"","sku":"sku-1"}`, `{"answer":"tok1111aaaa2222"}`, ms(90), ms(95)),
			mk("mock-2-tok", "/oschain_w", `{"ref":"","sku":"sku-1"}`, `{"answer":"`+tokOut+`"}`, ms(100), ms(105)),
			mk("mock-3-anchor", "/oschain_w", `{"ref":"`+tokOut+`","sku":"sku-1"}`, `{"done":"outer"}`, ms(350), ms(355)),
		}
		cases := []*models.TestCase{tOut, tNbr}
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidatesWithCounts("test-set-0", cases, nil, true, nil, mocks)

		// Simulate a planned (non-unplanned) exact group where mock-1-planned
		// has exactPlanned[0] == 0 (wIdx == tOut) while mock-2-tok is token-forced.
		op := p.overlap
		eg0 := op.mockExactGroup[0]
		op.exactGroups[eg0].unplanned = false
		op.exactDirty[eg0] = false
		op.exactPlanned[0] = 0

		p.noteOverlapBegin(tOut.Name)
		cands := p.overlapCandidatesFor(tOut.Name)
		foundPlanned := false
		for _, c := range cands {
			if c == "mock-1-planned" {
				foundPlanned = true
				break
			}
		}
		if !foundPlanned {
			t.Fatalf("planned mock-1-planned (who == wIdx) was silently dropped from candidates: got %v", cands)
		}
	})

	// Set-wide inbound token collection must use per-test scratch maps so
	// > 2048 distinct inbound tokens across many tests never abort the index.
	t.Run("inbound_tokens_across_many_tests_not_capped_at_2048", func(t *testing.T) {
		const nTests = 300
		allTests := make([]*models.TestCase, 0, nTests)
		winEnds := make([]int64, 0, nTests)
		for i := 0; i < nTests; i++ {
			var sb strings.Builder
			sb.WriteString(`{"ids":[`)
			for k := 0; k < 10; k++ {
				if k > 0 {
					sb.WriteByte(',')
				}
				fmt.Fprintf(&sb, `"id%04d%02da1b2c3d4"`, i, k)
			}
			sb.WriteString(`]}`)
			st := ms(float64(i * 100))
			en := ms(float64(i*100 + 50))
			allTests = append(allTests, &models.TestCase{
				Name:     fmt.Sprintf("test-%d", i+1),
				Kind:     models.HTTP,
				HTTPReq:  models.HTTPReq{Method: models.Method("POST"), URL: "/batch", Body: sb.String(), Timestamp: st},
				HTTPResp: models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`, Timestamp: en},
			})
			winEnds = append(winEnds, en.UnixNano())
		}
		dummy := mk("mock-dummy", "/oschain_w", `{"ref":"","sku":"sku-1"}`, `{"answer":"`+tokOut+`"}`, ms(10), ms(15))
		set := newOverlapTokenChainSet(allTests, winEnds, []*models.Mock{dummy}, []bool{false}, nil)
		if set.Aborted() {
			t.Fatalf("3000 inbound tokens across 300 tests wrongly aborted set: reason=%q", set.FallbackReason())
		}
		if len(set.inboundTokens) < 3000 {
			t.Fatalf("inboundTokens len=%d, want >= 3000", len(set.inboundTokens))
		}
	})
}

// TestOverlapTokenChain_RunTestSet_SameTestEarlierEqualCallsNotReordered proves
// that when a test makes repeated equal calls inside an overlap and only a
// later answer's token is proven by Step (2b), its own earlier equal calls
// stay in recorded order (both overlapping and nested window layouts):
//   - empty lookup -> insert -> lookup returning uuid (followed by anchor using uuid)
//   - polling pending -> pending -> done with file id (followed by fetch of file id)
//   - two uploads where the first follow-up is inside the overlap and the second is anchored.
func TestOverlapTokenChain_RunTestSet_SameTestEarlierEqualCallsNotReordered(t *testing.T) {
	const host = "127.0.0.1:8098"
	base := time.Date(2026, 12, 26, 7, 30, 0, 0, time.UTC)
	ms := func(v float64) time.Time { return base.Add(time.Duration(v * float64(time.Millisecond))) }

	mkPost := func(name, path, reqBody, respBody string, at, res time.Time) *models.Mock {
		m := recordedHTTPPostMock(name, host, path, reqBody, respBody, at)
		m.Spec.ReqTimestampMock = at
		m.Spec.ResTimestampMock = res
		return m
	}

	type layout struct {
		name           string
		t1Start, t1End float64
		t2Start, t2End float64
	}
	layouts := []layout{
		{name: "overlapping", t1Start: 0, t1End: 313, t2Start: 10, t2End: 421},
		{name: "nested", t1Start: 10, t1End: 313, t2Start: 0, t2End: 421},
	}

	for _, lay := range layouts {
		t.Run("select_empty_insert_select_uuid_"+lay.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, "")
			var instr *realExactHTTPInstr
			var seenSteps []string
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/customers", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					s1, b1, e1 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/db/select", `{"email":"a@example.com"}`)
					if e1 != nil || s1 != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, "sel1_err")
						return
					}
					seenSteps = append(seenSteps, b1)
					if b1 != `{"rows":[]}` {
						w.WriteHeader(http.StatusConflict)
						_, _ = io.WriteString(w, `{"error":"already_exists"}`)
						return
					}
					s2, _, e2 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/db/insert", `{"email":"a@example.com"}`)
					if e2 != nil || s2 != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, "ins_err")
						return
					}
					s3, b3, e3 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/db/select", `{"email":"a@example.com"}`)
					if e3 != nil || s3 != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, "sel2_err")
						return
					}
					seenSteps = append(seenSteps, b3)
					var row struct {
						ID string `json:"id"`
					}
					if err := json.Unmarshal([]byte(b3), &row); err != nil || row.ID == "" {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, "bad_sel2")
						return
					}
					s4, _, e4 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/db/orders", fmt.Sprintf(`{"customer_id":%q}`, row.ID))
					if e4 != nil || s4 != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, "ord_err")
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"created":true}`)
				})
				mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"ok":true}`)
				})
			})

			uuid := "550e8400-e29b-41d4-a716-446655440000"
			t1 := tmplCase(1, app.addr, http.MethodGet, "/health", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"ok":true}`, nil))
			t2 := tmplCase(2, app.addr, http.MethodPost, "/customers", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"created":true}`, nil))
			t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(lay.t1Start), ms(lay.t1End)
			t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(lay.t2Start), ms(lay.t2End)

			mocks := []*models.Mock{
				mkPost("mock-m1", "/db/select", `{"email":"a@example.com"}`, `{"rows":[]}`, ms(100), ms(105)),
				mkPost("mock-m2", "/db/insert", `{"email":"a@example.com"}`, `{"inserted":1}`, ms(150), ms(155)),
				mkPost("mock-m3", "/db/select", `{"email":"a@example.com"}`, `{"id":"`+uuid+`"}`, ms(200), ms(205)),
				mkPost("mock-m4", "/db/orders", `{"customer_id":"`+uuid+`"}`, `{"order_ok":true}`, ms(330), ms(335)),
			}

			cases := []*models.TestCase{t1, t2}
			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.config.Test.SelectedTests = map[string][]string{"test-set-0": {t2.Name}}
			h.r.mockDB = &prMockDB{filtered: mocks}
			instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			t.Cleanup(func() { instr.mm.Close() })
			instr.cases = cases
			h.r.instrumentation = instr
			h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

			h.run(t)

			res := h.result(t, t2.Name)
			if res.Status != models.TestStatusPassed {
				t.Fatalf("layout=%s failed: status=%s body=%q seen=%v", lay.name, res.Status, res.Res.Body, seenSteps)
			}
		})

		t.Run("job_poll_pending_pending_done_"+lay.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, "")
			var instr *realExactHTTPInstr
			var polls []string
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/export", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					var fileID string
					for i := 0; i < 3; i++ {
						s, b, e := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/jobs/poll", `{"job":"export"}`)
						if e != nil || s != http.StatusOK {
							w.WriteHeader(http.StatusBadGateway)
							return
						}
						polls = append(polls, b)
						var st struct {
							Status string `json:"status"`
							FileID string `json:"file_id"`
						}
						_ = json.Unmarshal([]byte(b), &st)
						if st.Status == "done" {
							fileID = st.FileID
							break
						}
					}
					if len(polls) != 3 || fileID == "" {
						w.WriteHeader(http.StatusInternalServerError)
						_, _ = io.WriteString(w, fmt.Sprintf("wrong_polls:%d", len(polls)))
						return
					}
					s, b, e := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/files/fetch", fmt.Sprintf(`{"file_id":%q}`, fileID))
					if e != nil || s != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, b)
				})
				mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"ok":true}`)
				})
			})

			fileID := "f9a8b7c6d5e4f3a2"
			t1 := tmplCase(1, app.addr, http.MethodGet, "/health", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"ok":true}`, nil))
			t2 := tmplCase(2, app.addr, http.MethodPost, "/export", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"bytes":42}`, nil))
			t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(lay.t1Start), ms(lay.t1End)
			t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(lay.t2Start), ms(lay.t2End)

			mocks := []*models.Mock{
				mkPost("mock-p1", "/jobs/poll", `{"job":"export"}`, `{"status":"pending"}`, ms(80), ms(85)),
				mkPost("mock-p2", "/jobs/poll", `{"job":"export"}`, `{"status":"pending"}`, ms(140), ms(145)),
				mkPost("mock-p3", "/jobs/poll", `{"job":"export"}`, `{"status":"done","file_id":"`+fileID+`"}`, ms(200), ms(205)),
				mkPost("mock-fetch", "/files/fetch", `{"file_id":"`+fileID+`"}`, `{"bytes":42}`, ms(340), ms(345)),
			}

			cases := []*models.TestCase{t1, t2}
			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.config.Test.SelectedTests = map[string][]string{"test-set-0": {t2.Name}}
			h.r.mockDB = &prMockDB{filtered: mocks}
			instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			t.Cleanup(func() { instr.mm.Close() })
			instr.cases = cases
			h.r.instrumentation = instr
			h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

			h.run(t)

			res := h.result(t, t2.Name)
			if res.Status != models.TestStatusPassed {
				t.Fatalf("layout=%s failed: status=%s body=%q polls=%v", lay.name, res.Status, res.Res.Body, polls)
			}
		})

		t.Run("two_uploads_first_in_overlap_second_anchored_"+lay.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, "")
			var instr *realExactHTTPInstr
			var gotIDs []string
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/batch-upload", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					for _, name := range []string{"first.bin", "second.bin"} {
						s1, b1, e1 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/uploads", `{"kind":"blob"}`)
						if e1 != nil || s1 != http.StatusOK {
							w.WriteHeader(http.StatusBadGateway)
							return
						}
						var up struct {
							ID string `json:"id"`
						}
						_ = json.Unmarshal([]byte(b1), &up)
						gotIDs = append(gotIDs, up.ID)
						s2, _, e2 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/uploads/put", fmt.Sprintf(`{"id":%q,"file":%q}`, up.ID, name))
						if e2 != nil || s2 != http.StatusOK {
							w.WriteHeader(http.StatusBadGateway)
							_, _ = io.WriteString(w, "put_mismatch:"+up.ID+":"+name)
							return
						}
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"uploaded":2}`)
				})
				mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"ok":true}`)
				})
			})

			id1 := "upl9a1b2c3d4e5f1"
			id2 := "upl8f7e6d5c4b3a2"
			t1 := tmplCase(1, app.addr, http.MethodGet, "/health", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"ok":true}`, nil))
			t2 := tmplCase(2, app.addr, http.MethodPost, "/batch-upload", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"uploaded":2}`, nil))
			t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(lay.t1Start), ms(lay.t1End)
			t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(lay.t2Start), ms(lay.t2End)

			mocks := []*models.Mock{
				mkPost("mock-u1", "/uploads", `{"kind":"blob"}`, `{"id":"`+id1+`"}`, ms(80), ms(85)),
				mkPost("mock-put1", "/uploads/put", `{"id":"`+id1+`","file":"first.bin"}`, `{"ok":true}`, ms(120), ms(125)),
				mkPost("mock-u2", "/uploads", `{"kind":"blob"}`, `{"id":"`+id2+`"}`, ms(200), ms(205)),
				mkPost("mock-put2", "/uploads/put", `{"id":"`+id2+`","file":"second.bin"}`, `{"ok":true}`, ms(340), ms(345)),
			}

			cases := []*models.TestCase{t1, t2}
			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.config.Test.SelectedTests = map[string][]string{"test-set-0": {t2.Name}}
			h.r.mockDB = &prMockDB{filtered: mocks}
			instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			t.Cleanup(func() { instr.mm.Close() })
			instr.cases = cases
			h.r.instrumentation = instr
			h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

			h.run(t)

			res := h.result(t, t2.Name)
			if res.Status != models.TestStatusPassed {
				t.Fatalf("layout=%s failed: status=%s body=%q gotIDs=%v", lay.name, res.Status, res.Res.Body, gotIDs)
			}
		})

		t.Run("two_uploads_same_route_neighbour_first_in_overlap_"+lay.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, "")
			var instr *realExactHTTPInstr
			var gotIDs []string
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/batch-upload", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					for _, name := range []string{"first.bin", "second.bin"} {
						s1, b1, e1 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/uploads", `{"kind":"blob"}`)
						if e1 != nil || s1 != http.StatusOK {
							w.WriteHeader(http.StatusBadGateway)
							return
						}
						var up struct {
							ID string `json:"id"`
						}
						_ = json.Unmarshal([]byte(b1), &up)
						gotIDs = append(gotIDs, up.ID)
						s2, _, e2 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/uploads/put", fmt.Sprintf(`{"id":%q,"file":%q}`, up.ID, name))
						if e2 != nil || s2 != http.StatusOK {
							w.WriteHeader(http.StatusBadGateway)
							_, _ = io.WriteString(w, "put_mismatch:"+up.ID+":"+name)
							return
						}
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"uploaded":2}`)
				})
			})

			id1 := "upl9a1b2c3d4e5f1"
			id2 := "upl8f7e6d5c4b3a2"
			t1 := tmplCase(1, app.addr, http.MethodPost, "/batch-upload", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"uploaded":0}`, nil))
			t2 := tmplCase(2, app.addr, http.MethodPost, "/batch-upload", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"uploaded":2}`, nil))
			t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(lay.t1Start), ms(lay.t1End)
			t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(lay.t2Start), ms(lay.t2End)

			mocks := []*models.Mock{
				mkPost("mock-u1", "/uploads", `{"kind":"blob"}`, `{"id":"`+id1+`"}`, ms(80), ms(85)),
				mkPost("mock-put1", "/uploads/put", `{"id":"`+id1+`","file":"first.bin"}`, `{"ok":true}`, ms(120), ms(125)),
				mkPost("mock-u2", "/uploads", `{"kind":"blob"}`, `{"id":"`+id2+`"}`, ms(200), ms(205)),
				mkPost("mock-put2", "/uploads/put", `{"id":"`+id2+`","file":"second.bin"}`, `{"ok":true}`, ms(340), ms(345)),
			}

			cases := []*models.TestCase{t1, t2}
			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.config.Test.SelectedTests = map[string][]string{"test-set-0": {t2.Name}}
			h.r.mockDB = &prMockDB{filtered: mocks}
			instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			t.Cleanup(func() { instr.mm.Close() })
			instr.cases = cases
			h.r.instrumentation = instr
			h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

			h.run(t)

			res := h.result(t, t2.Name)
			if res.Status != models.TestStatusPassed {
				t.Fatalf("same-route layout=%s failed: status=%s body=%q gotIDs=%v", lay.name, res.Status, res.Res.Body, gotIDs)
			}
		})
	}
}

type countingBatchSource struct {
	mut            models.PayloadMutator
	batchMut       models.BatchPayloadMutator
	payloads       map[string]*models.Mock
	decodedCount   int
	batchCalls     int
	batchCounts    []int
	batchDiskBytes []int
}

func (s *countingBatchSource) SetPayloadMutator(m models.PayloadMutator)           { s.mut = m }
func (s *countingBatchSource) PayloadMutator() models.PayloadMutator               { return s.mut }
func (s *countingBatchSource) SetBatchPayloadMutator(m models.BatchPayloadMutator) { s.batchMut = m }
func (s *countingBatchSource) BatchPayloadMutator() models.BatchPayloadMutator     { return s.batchMut }

func (s *countingBatchSource) LoadPayload(_ context.Context, at models.PayloadAt) (*models.Mock, error) {
	m, ok := s.payloads[at.Name]
	if !ok {
		return nil, fmt.Errorf("missing mock %q", at.Name)
	}
	s.decodedCount++
	return m.ShallowCopy(), nil
}

func (s *countingBatchSource) LoadPayloadBatch(ctx context.Context, ats []models.PayloadAt) ([]*models.Mock, error) {
	s.batchCalls++
	s.batchCounts = append(s.batchCounts, len(ats))
	totalBytes := 0
	for _, at := range ats {
		totalBytes += at.Length
	}
	s.batchDiskBytes = append(s.batchDiskBytes, totalBytes)
	out := make([]*models.Mock, len(ats))
	for i, at := range ats {
		m, err := s.LoadPayload(ctx, at)
		if err != nil {
			return nil, err
		}
		out[i] = m
	}
	return out, nil
}

func TestOverlapEvidenceAndTokenSets_SinglePayloadPass(t *testing.T) {
	base := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	ms := func(v int) time.Time { return base.Add(time.Duration(v) * time.Millisecond) }

	mkHTTP := func(name, url, reqBody, respBody string, reqAt, resAt time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: reqAt,
				ResTimestampMock: resAt,
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    url,
					Header: map[string]string{"Content-Type": "application/json"},
					Body:   reqBody,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       respBody,
				},
			},
		}
	}

	// Two overlapping pairs: exercises both Step (2a) recorded-answer evidence
	// (orderId echoed in HTTP response) and Step (2b) token-chain evidence
	// (token returned by /init carried by /use), backed by LeavePayloadOnDisk.
	t1 := makePlaceTestCase("t1", "POST", "http://app/checkout", "", `{"orderId":"ord-99001"}`, nil, ms(0), ms(120))
	t2 := makePlaceTestCase("t2", "POST", "http://app/checkout", "", `{"orderId":"ord-99002"}`, nil, ms(20), ms(100))
	t3 := makePlaceTestCase("t3", "POST", "http://app/checkout", "", `{"orderId":"ord-99003"}`, nil, ms(300), ms(420))
	t4 := makePlaceTestCase("t4", "POST", "http://app/checkout", "", `{"orderId":"ord-99004"}`, nil, ms(320), ms(400))

	fullMocks := []*models.Mock{
		mkHTTP("m-tok-1", "http://svc/init", `{"req":"1"}`, `{"token":"tok9a8b7c6d5e4f1"}`, ms(25), ms(27)),
		mkHTTP("m-use-1", "http://svc/use", `{"token":"tok9a8b7c6d5e4f1"}`, `{"orderId":"ord-99001"}`, ms(105), ms(110)),
		mkHTTP("m-tok-2", "http://svc/init", `{"req":"2"}`, `{"token":"tok1f2e3d4c5b6a7"}`, ms(30), ms(35)),
		mkHTTP("m-use-2", "http://svc/use", `{"token":"tok1f2e3d4c5b6a7"}`, `{"orderId":"ord-99002"}`, ms(60), ms(65)),
		mkHTTP("m-tok-3", "http://svc/init", `{"req":"3"}`, `{"token":"tok3a4b5c6d7e8f9"}`, ms(325), ms(327)),
		mkHTTP("m-use-3", "http://svc/use", `{"token":"tok3a4b5c6d7e8f9"}`, `{"orderId":"ord-99003"}`, ms(405), ms(410)),
		mkHTTP("m-tok-4", "http://svc/init", `{"req":"4"}`, `{"token":"tok7c8d9e0f1a2b3"}`, ms(330), ms(335)),
		mkHTTP("m-use-4", "http://svc/use", `{"token":"tok7c8d9e0f1a2b3"}`, `{"orderId":"ord-99004"}`, ms(360), ms(365)),
	}

	src := &countingBatchSource{payloads: make(map[string]*models.Mock, len(fullMocks))}
	onDiskMocks := make([]*models.Mock, len(fullMocks))
	for i, m := range fullMocks {
		src.payloads[m.Name] = m.ShallowCopy()
		stub := m.ShallowCopy()
		stub.LeavePayloadOnDisk(src, models.PayloadAt{Name: m.Name, Offset: int64(i), Length: 128})
		onDiskMocks[i] = stub
	}

	cases := []*models.TestCase{t1, t2, t3, t4}
	r := &Replayer{
		logger:          zap.NewNop(),
		config:          &config.Config{},
		instrumentation: servesConcurrentInstr{serves: true},
	}
	wm, worker, _ := r.windowOwnershipOf("ts-single-pass", cases, "no-mappings", nil, onDiskMocks, nil)
	r.exact = newExactPlanWithExcluded(wm, worker, nil, onDiskMocks, nil)
	r.planOverlapCandidatesWithCounts("ts-single-pass", cases, nil, true, nil, onDiskMocks)

	if src.decodedCount != len(fullMocks) {
		t.Fatalf("decoded %d mock payloads across Step 2a + Step 2b, want %d (single pass)", src.decodedCount, len(fullMocks))
	}
	got1 := append(append([]string(nil), r.exact.ownedServing("t1")...), r.exact.concurrentServing("t1")...)
	if len(got1) < 2 || got1[0] != "m-tok-1" || got1[1] != "m-use-1" {
		t.Fatalf("t1 candidates = %v, want [m-tok-1 m-use-1] first", got1)
	}
	got2 := append(append([]string(nil), r.exact.ownedServing("t2")...), r.exact.concurrentServing("t2")...)
	if len(got2) < 2 || got2[0] != "m-tok-2" || got2[1] != "m-use-2" {
		t.Fatalf("t2 candidates = %v, want [m-tok-2 m-use-2] first", got2)
	}
}

func TestOverlapAloneRoute_DiskBackedOverlapRanges(t *testing.T) {
	base := time.Date(2026, 12, 26, 9, 30, 0, 0, time.UTC)
	ms := func(v int) time.Time { return base.Add(time.Duration(v) * time.Millisecond) }

	leaveOnDisk := func(cases []*models.TestCase, mocks []*models.Mock, useRanges bool) []*models.Mock {
		var ranges []models.OverlapTimeRange
		if useRanges {
			ranges = overlapRangesWithAloneRoutes(cases)
		}
		src := &countingBatchSource{payloads: make(map[string]*models.Mock, len(mocks))}
		out := make([]*models.Mock, len(mocks))
		for i, m := range mocks {
			src.payloads[m.Name] = m.ShallowCopy()
			stub := m.ShallowCopy()
			needShape := useRanges && models.InOverlapRanges(ranges, m.Spec.ReqTimestampMock)
			stub.LeavePayloadOnDiskForOverlap(src, models.PayloadAt{Name: m.Name, Offset: int64(i), Length: 128}, needShape)
			out[i] = stub
		}
		return out
	}

	t.Run("auditw_disk_backed_does_not_invert_route_exclusion", func(t *testing.T) {
		exp1 := makePlaceTestCase("exp-1", "POST", "http://app/auditexp", "", `{"id":"102"}`, nil, ms(0), ms(100))
		imp1 := makePlaceTestCase("imp-1", "POST", "http://app/auditimp", "", `{"id":"101"}`, nil, ms(20), ms(60))
		exp2 := makePlaceTestCase("exp-2", "POST", "http://app/auditexp", "", `{"id":"202"}`, nil, ms(400), ms(500))
		imp2 := makePlaceTestCase("imp-2", "POST", "http://app/auditimp", "", `{"id":"201"}`, nil, ms(420), ms(460))
		impAlone := makePlaceTestCase("imp-alone", "POST", "http://app/auditimp", "", `{"id":"103"}`, nil, ms(200), ms(220))
		cases := []*models.TestCase{exp1, imp1, impAlone, exp2, imp2}

		m1 := makePlacePGV3InsertMock("m1", "INSERT INTO audit VALUES($1) RETURNING id", "101", ms(50), ms(52))
		m2 := makePlacePGV3InsertMock("m2", "INSERT INTO audit VALUES($1) RETURNING id", "102", ms(90), ms(92))
		m3 := makePlacePGV3InsertMock("m3", "INSERT INTO audit VALUES($1) RETURNING id", "103", ms(210), ms(212))
		m4 := makePlacePGV3InsertMock("m4", "INSERT INTO audit VALUES($1) RETURNING id", "201", ms(450), ms(452))
		m5 := makePlacePGV3InsertMock("m5", "INSERT INTO audit VALUES($1) RETURNING id", "202", ms(490), ms(492))
		diskMocks := leaveOnDisk(cases, []*models.Mock{m1, m2, m3, m4, m5}, true)

		if _, _, _, _, ok := diskMocks[2].OverlapKeysWithCoarse(); !ok {
			t.Fatalf("alone-window mock m3 missing overlap keys on disk under overlapRangesWithAloneRoutes")
		}

		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrentInstr{serves: true}}
		wm, worker, _ := r.windowOwnershipOf("ts-auditw-disk", cases, "no-mappings", nil, diskMocks, nil)
		r.exact = newExactPlanWithExcluded(wm, worker, nil, diskMocks, nil)
		r.planOverlapCandidatesWithCounts("ts-auditw-disk", cases, nil, true, nil, diskMocks)

		gotExp := append(append([]string(nil), r.exact.ownedServing("exp-1")...), r.exact.concurrentServing("exp-1")...)
		if len(gotExp) < 1 || gotExp[0] != "m2" {
			t.Fatalf("exp-1 offered %v, want own m2 ahead of imp's m1", gotExp)
		}
		// Verify imp-1 was NOT wrongly excluded from releasedOwner when m3 is on disk.
		if gotImp := append(append([]string(nil), r.exact.ownedServing("imp-1")...), r.exact.concurrentServing("imp-1")...); len(gotImp) < 1 || gotImp[0] != "m1" {
			t.Fatalf("imp-1 offered %v, want own m1 first", gotImp)
		}
	})

	t.Run("probe2w_disk_backed_excludes_zero_call_healthz_route", func(t *testing.T) {
		ord := makePlaceTestCase("ord-1", "POST", "http://app/orders/101", "", `{"ok":true}`, nil, ms(0), ms(100))
		hz := makePlaceTestCase("hz-1", "GET", "http://app/healthz", "", `{"ok":true}`, nil, ms(20), ms(60))
		ordAlone := makePlaceTestCase("ord-alone", "POST", "http://app/orders/102", "", `{"ok":true}`, nil, ms(200), ms(220))
		hzAlone := makePlaceTestCase("hz-alone", "GET", "http://app/healthz", "", `{"ok":true}`, nil, ms(300), ms(320))
		cases := []*models.TestCase{ord, hz, ordAlone, hzAlone}

		m1 := makePlacePGV3InsertMock("m1", "SELECT val FROM items WHERE id=$1", "v1", ms(40), ms(42))
		m2 := makePlacePGV3InsertMock("m2", "SELECT val FROM items WHERE id=$1", "v2", ms(80), ms(82))
		m3 := makePlacePGV3InsertMock("m3", "SELECT val FROM items WHERE id=$1", "v3", ms(210), ms(212))
		diskMocks := leaveOnDisk(cases, []*models.Mock{m1, m2, m3}, true)

		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrentInstr{serves: true}}
		wm, worker, _ := r.windowOwnershipOf("ts-probe2w-disk", cases, "no-mappings", nil, diskMocks, nil)
		r.exact = newExactPlanWithExcluded(wm, worker, nil, diskMocks, nil)
		r.planOverlapCandidatesWithCounts("ts-probe2w-disk", cases, nil, true, nil, diskMocks)

		gotOrd := append(append([]string(nil), r.exact.ownedServing("ord-1")...), r.exact.concurrentServing("ord-1")...)
		if len(gotOrd) < 2 || gotOrd[0] != "m1" || gotOrd[1] != "m2" {
			t.Fatalf("ord-1 offered %v, want [m1 m2] in recorded order", gotOrd)
		}
	})

	t.Run("missing_disk_shape_keys_in_alone_window_fails_closed", func(t *testing.T) {
		exp1 := makePlaceTestCase("exp-1", "POST", "http://app/auditexp", "", `{"id":"102"}`, nil, ms(0), ms(100))
		imp1 := makePlaceTestCase("imp-1", "POST", "http://app/auditimp", "", `{"id":"101"}`, nil, ms(20), ms(60))
		exp2 := makePlaceTestCase("exp-2", "POST", "http://app/auditexp", "", `{"id":"202"}`, nil, ms(400), ms(500))
		imp2 := makePlaceTestCase("imp-2", "POST", "http://app/auditimp", "", `{"id":"201"}`, nil, ms(420), ms(460))
		impAlone := makePlaceTestCase("imp-alone", "POST", "http://app/auditimp", "", `{"id":"103"}`, nil, ms(200), ms(220))
		cases := []*models.TestCase{exp1, imp1, impAlone, exp2, imp2}

		m1 := makePlacePGV3InsertMock("m1", "INSERT INTO audit VALUES($1) RETURNING id", "101", ms(50), ms(52))
		m2 := makePlacePGV3InsertMock("m2", "INSERT INTO audit VALUES($1) RETURNING id", "102", ms(90), ms(92))
		m3 := makePlacePGV3InsertMock("m3", "INSERT INTO audit VALUES($1) RETURNING id", "103", ms(210), ms(212))
		m4 := makePlacePGV3InsertMock("m4", "INSERT INTO audit VALUES($1) RETURNING id", "201", ms(450), ms(452))
		m5 := makePlacePGV3InsertMock("m5", "INSERT INTO audit VALUES($1) RETURNING id", "202", ms(490), ms(492))

		// Simulate old OverlapRangesOf (m1,m2,m4,m5 get keys; standalone m3 on disk does NOT).
		src := &countingBatchSource{payloads: map[string]*models.Mock{"m1": m1, "m2": m2, "m3": m3, "m4": m4, "m5": m5}}
		d1, d2, d3, d4, d5 := m1.ShallowCopy(), m2.ShallowCopy(), m3.ShallowCopy(), m4.ShallowCopy(), m5.ShallowCopy()
		d1.LeavePayloadOnDiskForOverlap(src, models.PayloadAt{Name: "m1"}, true)
		d2.LeavePayloadOnDiskForOverlap(src, models.PayloadAt{Name: "m2"}, true)
		d3.LeavePayloadOnDiskForOverlap(src, models.PayloadAt{Name: "m3"}, false)
		d4.LeavePayloadOnDiskForOverlap(src, models.PayloadAt{Name: "m4"}, true)
		d5.LeavePayloadOnDiskForOverlap(src, models.PayloadAt{Name: "m5"}, true)
		diskMocks := []*models.Mock{d1, d2, d3, d4, d5}

		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrentInstr{serves: true}}
		wm, worker, _ := r.windowOwnershipOf("ts-auditw-failclosed", cases, "no-mappings", nil, diskMocks, nil)
		r.exact = newExactPlanWithExcluded(wm, worker, nil, diskMocks, nil)
		r.planOverlapCandidatesWithCounts("ts-auditw-failclosed", cases, nil, true, nil, diskMocks)

		gotExp := append(append([]string(nil), r.exact.ownedServing("exp-1")...), r.exact.concurrentServing("exp-1")...)
		if len(gotExp) < 1 || gotExp[0] != "m2" {
			t.Fatalf("fail-closed exp-1 offered %v, want own m2 ahead of imp's m1", gotExp)
		}
		if r.exact.overlap != nil {
			op := r.exact.overlap
			rha, _, _ := op.computeAloneRouteShapes(diskMocks, op.compWinStart, op.compWinEnd, op.compSize)
			if rha["POST /auditimp"] {
				t.Fatalf("routeHasAlone must drop POST /auditimp when alone-window mock on disk lacks shape keys")
			}
		}
	})
}

func TestOverlapEvidenceAndTokenSets_AbortIsolation(t *testing.T) {
	base := time.Date(2026, 12, 26, 9, 45, 0, 0, time.UTC)
	ms := func(v int) time.Time { return base.Add(time.Duration(v) * time.Millisecond) }

	// Two certain standalone tests (t0, t1) establish (INSERT, POST /orders, $.orderId)
	// with agree == 2; open overlapping pair (t2, t3) tests ResolveRound on ev.
	t0 := makePlaceTestCase("t0", "POST", "http://app/orders", "", `{"orderId":"ord-5000"}`, nil, ms(0), ms(20))
	t1 := makePlaceTestCase("t1", "POST", "http://app/orders", "", `{"orderId":"ord-5001"}`, nil, ms(40), ms(60))
	t2 := makePlaceTestCase("t2", "POST", "http://app/orders", "", `{"orderId":"ord-5002"}`, nil, ms(100), ms(200))
	t3 := makePlaceTestCase("t3", "POST", "http://app/orders", "", `{"orderId":"ord-5003"}`, nil, ms(120), ms(180))
	tests := []*models.TestCase{t0, t1, t2, t3}
	winEnds := []int64{ms(20).UnixNano(), ms(60).UnixNano(), ms(200).UnixNano(), ms(180).UnixNano()}

	m0 := makePlacePGV3InsertMock("m0", "INSERT INTO orders VALUES($1) RETURNING id", "ord-5000", ms(5), ms(7))
	m1 := makePlacePGV3InsertMock("m1", "INSERT INTO orders VALUES($1) RETURNING id", "ord-5001", ms(45), ms(47))
	m2 := makePlacePGV3InsertMock("m2", "INSERT INTO orders VALUES($1) RETURNING id", "ord-5002", ms(130), ms(132))
	m3 := makePlacePGV3InsertMock("m3", "INSERT INTO orders VALUES($1) RETURNING id", "ord-5003", ms(150), ms(152))

	mkStub := func(src models.PayloadSource, m *models.Mock) *models.Mock {
		cp := m.ShallowCopy()
		cp.LeavePayloadOnDiskForOverlap(src, models.PayloadAt{Name: m.Name}, true)
		return cp
	}

	t.Run("extra_context_error_aborts_only_token_set", func(t *testing.T) {
		goodSrc := &countingBatchSource{payloads: map[string]*models.Mock{"m0": m0, "m1": m1, "m2": m2, "m3": m3}}
		badSrc := &countingBatchSource{payloads: map[string]*models.Mock{}} // missing "extra-bad" -> error

		owned := []*models.Mock{mkStub(goodSrc, m0), mkStub(goodSrc, m1), mkStub(goodSrc, m2), mkStub(goodSrc, m3)}
		extraBad := makePlacePGV3InsertMock("extra-bad", "INSERT INTO logs VALUES($1)", "999", ms(400), ms(401))
		extra := []*models.Mock{mkStub(badSrc, extraBad)}
		allCalls := []OverlapAnswerEvidenceCallInput{
			{MockIdx: 0, Mock: owned[0], FitTests: []int{0}, PossibleTests: []int{0}},
			{MockIdx: 1, Mock: owned[1], FitTests: []int{1}, PossibleTests: []int{1}},
			{MockIdx: 2, Mock: owned[2], FitTests: []int{2, 3}, PossibleTests: []int{2, 3}},
			{MockIdx: 3, Mock: owned[3], FitTests: []int{2, 3}, PossibleTests: []int{2, 3}},
		}

		ev, tok := buildOverlapEvidenceAndTokenSets(context.Background(), tests, winEnds, allCalls, owned, make([]bool, len(owned)), extra)
		if !tok.Aborted() {
			t.Fatalf("expected tok to abort on extraContextMocks payload error")
		}
		if ev.Aborted() {
			t.Fatalf("extraContextMocks payload error must not abort valid Step 2a ev set")
		}
		picks := ev.ResolveRound([]OverlapAnswerEvidenceRoundCall{
			{MockIdx: 2, PossibleTests: []int{2, 3}},
			{MockIdx: 3, PossibleTests: []int{2, 3}},
		})
		if picks[2] != 2 || picks[3] != 3 {
			t.Fatalf("ev.ResolveRound picks = %v, want mock 2->2 and mock 3->3", picks)
		}
	})

	t.Run("non_allcalls_error_aborts_only_token_set", func(t *testing.T) {
		goodSrc := &countingBatchSource{payloads: map[string]*models.Mock{"m0": m0, "m1": m1, "m2": m2, "m3": m3}}
		badSrc := &countingBatchSource{payloads: map[string]*models.Mock{}} // missing "non-call" -> error
		nonCall := makePlacePGV3InsertMock("non-call", "INSERT INTO bg VALUES($1)", "888", ms(80), ms(81))

		owned := []*models.Mock{mkStub(goodSrc, m0), mkStub(goodSrc, m1), mkStub(badSrc, nonCall), mkStub(goodSrc, m2), mkStub(goodSrc, m3)}
		allCalls := []OverlapAnswerEvidenceCallInput{
			{MockIdx: 0, Mock: owned[0], FitTests: []int{0}, PossibleTests: []int{0}},
			{MockIdx: 1, Mock: owned[1], FitTests: []int{1}, PossibleTests: []int{1}},
			{MockIdx: 3, Mock: owned[3], FitTests: []int{2, 3}, PossibleTests: []int{2, 3}},
			{MockIdx: 4, Mock: owned[4], FitTests: []int{2, 3}, PossibleTests: []int{2, 3}},
		}

		ev, tok := buildOverlapEvidenceAndTokenSets(context.Background(), tests, winEnds, allCalls, owned, make([]bool, len(owned)), nil)
		if !tok.Aborted() {
			t.Fatalf("expected tok to abort on non-allCalls payload error")
		}
		if ev.Aborted() {
			t.Fatalf("non-allCalls payload error must not abort valid Step 2a ev set")
		}
	})

	t.Run("preaborted_tok_skips_non_allcalls_hydration", func(t *testing.T) {
		src := &countingBatchSource{payloads: map[string]*models.Mock{"m0": m0, "m1": m1, "m2": m2, "m3": m3}}
		nonCall := makePlacePGV3InsertMock("non-call", "INSERT INTO bg VALUES($1)", "888", ms(80), ms(81))
		src.payloads["non-call"] = nonCall

		testsWithNil := []*models.TestCase{t0, t1, nil, t2, t3}
		winEndsNil := []int64{ms(20).UnixNano(), ms(60).UnixNano(), 0, ms(200).UnixNano(), ms(180).UnixNano()}
		owned := []*models.Mock{mkStub(src, m0), mkStub(src, nonCall), mkStub(src, m1)}
		allCalls := []OverlapAnswerEvidenceCallInput{
			{MockIdx: 0, Mock: owned[0], FitTests: []int{0}, PossibleTests: []int{0}},
			{MockIdx: 2, Mock: owned[2], FitTests: []int{1}, PossibleTests: []int{1}},
		}

		ev, tok := buildOverlapEvidenceAndTokenSets(context.Background(), testsWithNil, winEndsNil, allCalls, owned, make([]bool, len(owned)), nil)
		if !tok.Aborted() {
			t.Fatalf("expected tok to abort on nil test entry")
		}
		if ev.Aborted() {
			t.Fatalf("ev must succeed when tok pre-aborts")
		}
		if src.decodedCount != len(allCalls) {
			t.Fatalf("decoded %d mocks when tok pre-aborted, want %d (skip non-allCalls)", src.decodedCount, len(allCalls))
		}
	})
}

func TestOverlapPayloadBatch_ByteCap1MiB(t *testing.T) {
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	ms := func(v int) time.Time { return base.Add(time.Duration(v) * time.Millisecond) }

	t0 := makePlaceTestCase("t0", "POST", "http://app/orders", "", `{"orderId":"ord-5000"}`, nil, ms(0), ms(20))
	t1 := makePlaceTestCase("t1", "POST", "http://app/orders", "", `{"orderId":"ord-5001"}`, nil, ms(40), ms(60))
	t2 := makePlaceTestCase("t2", "POST", "http://app/orders", "", `{"orderId":"ord-5002"}`, nil, ms(100), ms(200))
	t3 := makePlaceTestCase("t3", "POST", "http://app/orders", "", `{"orderId":"ord-5003"}`, nil, ms(120), ms(180))
	tests := []*models.TestCase{t0, t1, t2, t3}
	winEnds := []int64{ms(20).UnixNano(), ms(60).UnixNano(), ms(200).UnixNano(), ms(180).UnixNano()}

	mkSizedStub := func(src models.PayloadSource, m *models.Mock, diskLen int) *models.Mock {
		cp := m.ShallowCopy()
		cp.LeavePayloadOnDiskForOverlap(src, models.PayloadAt{Name: m.Name, Length: diskLen}, true)
		return cp
	}

	t.Run("64x1MiB_caps_every_batch_at_1MiB_across_all_three_builders", func(t *testing.T) {
		const n = 64
		const oneMiB = 1 * 1024 * 1024
		payloads := make(map[string]*models.Mock, n)
		raw := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			name := fmt.Sprintf("m-%02d", i)
			m := makePlacePGV3InsertMock(name, "INSERT INTO orders VALUES($1) RETURNING id", fmt.Sprintf("ord-%04d", 6000+i), ms(5+i), ms(6+i))
			payloads[name] = m
			raw[i] = m
		}

		// 1. Combined buildOverlapEvidenceAndTokenSets
		srcCombined := &countingBatchSource{payloads: payloads}
		stubs := make([]*models.Mock, n)
		calls := make([]OverlapAnswerEvidenceCallInput, n)
		for i, m := range raw {
			stubs[i] = mkSizedStub(srcCombined, m, oneMiB)
			calls[i] = OverlapAnswerEvidenceCallInput{MockIdx: int32(i), Mock: stubs[i], FitTests: []int{0}, PossibleTests: []int{0}}
		}
		ev, tok := buildOverlapEvidenceAndTokenSets(context.Background(), tests, winEnds, calls, stubs, make([]bool, n), nil)
		if ev == nil || ev.Aborted() || tok == nil || tok.Aborted() {
			t.Fatalf("combined build unexpectedly aborted: ev=%v tok=%v", ev != nil && ev.Aborted(), tok != nil && tok.Aborted())
		}
		if srcCombined.batchCalls != n {
			t.Fatalf("combined 64x1MiB batchCalls=%d, want %d (1 mock per 1 MiB batch)", srcCombined.batchCalls, n)
		}
		for bi, b := range srcCombined.batchDiskBytes {
			if b > oneMiB {
				t.Fatalf("combined batch %d hydrated %d bytes > cap %d", bi, b, oneMiB)
			}
		}

		// 2. Standalone newOverlapAnswerEvidenceSet
		srcEv := &countingBatchSource{payloads: payloads}
		callsEv := make([]OverlapAnswerEvidenceCallInput, n)
		for i, m := range raw {
			callsEv[i] = OverlapAnswerEvidenceCallInput{MockIdx: int32(i), Mock: mkSizedStub(srcEv, m, oneMiB), FitTests: []int{0}, PossibleTests: []int{0}}
		}
		evOnly := newOverlapAnswerEvidenceSetWithConfig(context.Background(), tests, callsEv, defaultOverlapAnswerPlaceConfig())
		if evOnly == nil || evOnly.Aborted() {
			t.Fatalf("standalone ev unexpectedly aborted")
		}
		if srcEv.batchCalls != n {
			t.Fatalf("standalone ev 64x1MiB batchCalls=%d, want %d", srcEv.batchCalls, n)
		}

		// 3. Standalone newOverlapTokenChainSet
		srcTok := &countingBatchSource{payloads: payloads}
		stubsTok := make([]*models.Mock, n)
		for i, m := range raw {
			stubsTok[i] = mkSizedStub(srcTok, m, oneMiB)
		}
		tokOnly := newOverlapTokenChainSet(tests, winEnds, stubsTok, make([]bool, n), nil)
		if tokOnly == nil || tokOnly.Aborted() {
			t.Fatalf("standalone tok unexpectedly aborted")
		}
		if srcTok.batchCalls != n {
			t.Fatalf("standalone tok 64x1MiB batchCalls=%d, want %d", srcTok.batchCalls, n)
		}
	})

	t.Run("oversized_mock_over_1MiB_goes_alone_and_halves_pack", func(t *testing.T) {
		sizes := []int{512 * 1024, 2 * 1024 * 1024, 512 * 1024, 512 * 1024}
		payloads := make(map[string]*models.Mock, len(sizes))
		src := &countingBatchSource{payloads: payloads}
		stubs := make([]*models.Mock, len(sizes))
		calls := make([]OverlapAnswerEvidenceCallInput, len(sizes))
		for i, sz := range sizes {
			name := fmt.Sprintf("mix-%d", i)
			m := makePlacePGV3InsertMock(name, "INSERT INTO orders VALUES($1)", fmt.Sprintf("ord-%d", 7000+i), ms(5+i), ms(6+i))
			payloads[name] = m
			stubs[i] = mkSizedStub(src, m, sz)
			calls[i] = OverlapAnswerEvidenceCallInput{MockIdx: int32(i), Mock: stubs[i], FitTests: []int{0}, PossibleTests: []int{0}}
		}
		ev, tok := buildOverlapEvidenceAndTokenSets(context.Background(), tests, winEnds, calls, stubs, make([]bool, len(stubs)), nil)
		if ev == nil || ev.Aborted() || tok == nil || tok.Aborted() {
			t.Fatalf("mixed-size build unexpectedly aborted")
		}
		// Expected batches: [512KiB], [2MiB alone], [512KiB + 512KiB = 1MiB].
		wantCounts := []int{1, 1, 2}
		if len(src.batchCounts) != len(wantCounts) {
			t.Fatalf("batchCounts=%v, want %v", src.batchCounts, wantCounts)
		}
		for i, want := range wantCounts {
			if src.batchCounts[i] != want {
				t.Fatalf("batch %d count=%d, want %d (all=%v)", i, src.batchCounts[i], want, src.batchCounts)
			}
		}
	})

	t.Run("small_mocks_keep_full_128_count_batch", func(t *testing.T) {
		const n = 200
		payloads := make(map[string]*models.Mock, n)
		src := &countingBatchSource{payloads: payloads}
		stubs := make([]*models.Mock, n)
		calls := make([]OverlapAnswerEvidenceCallInput, n)
		for i := 0; i < n; i++ {
			name := fmt.Sprintf("sm-%03d", i)
			m := makePlacePGV3InsertMock(name, "INSERT INTO orders VALUES($1)", fmt.Sprintf("ord-%04d", 8000+i), ms(5+i), ms(6+i))
			payloads[name] = m
			stubs[i] = mkSizedStub(src, m, 1024)
			calls[i] = OverlapAnswerEvidenceCallInput{MockIdx: int32(i), Mock: stubs[i], FitTests: []int{0}, PossibleTests: []int{0}}
		}
		ev, tok := buildOverlapEvidenceAndTokenSets(context.Background(), tests, winEnds, calls, stubs, make([]bool, n), nil)
		if ev == nil || ev.Aborted() || tok == nil || tok.Aborted() {
			t.Fatalf("small-mock build unexpectedly aborted")
		}
		wantCounts := []int{128, 72}
		if len(src.batchCounts) != len(wantCounts) || src.batchCounts[0] != 128 || src.batchCounts[1] != 72 {
			t.Fatalf("small mocks batchCounts=%v, want %v", src.batchCounts, wantCounts)
		}
	})

	t.Run("identical_ev_picks_under_1MiB_split_vs_in_memory", func(t *testing.T) {
		m0 := makePlacePGV3InsertMock("m0", "INSERT INTO orders VALUES($1) RETURNING id", "ord-5000", ms(5), ms(7))
		m1 := makePlacePGV3InsertMock("m1", "INSERT INTO orders VALUES($1) RETURNING id", "ord-5001", ms(45), ms(47))
		m2 := makePlacePGV3InsertMock("m2", "INSERT INTO orders VALUES($1) RETURNING id", "ord-5002", ms(130), ms(132))
		m3 := makePlacePGV3InsertMock("m3", "INSERT INTO orders VALUES($1) RETURNING id", "ord-5003", ms(150), ms(152))
		inMem := []*models.Mock{m0, m1, m2, m3}
		inMemCalls := []OverlapAnswerEvidenceCallInput{
			{MockIdx: 0, Mock: m0, FitTests: []int{0}, PossibleTests: []int{0}},
			{MockIdx: 1, Mock: m1, FitTests: []int{1}, PossibleTests: []int{1}},
			{MockIdx: 2, Mock: m2, FitTests: []int{2, 3}, PossibleTests: []int{2, 3}},
			{MockIdx: 3, Mock: m3, FitTests: []int{2, 3}, PossibleTests: []int{2, 3}},
		}
		evMem, _ := buildOverlapEvidenceAndTokenSets(context.Background(), tests, winEnds, inMemCalls, inMem, make([]bool, 4), nil)

		src := &countingBatchSource{payloads: map[string]*models.Mock{"m0": m0, "m1": m1, "m2": m2, "m3": m3}}
		disk := []*models.Mock{
			mkSizedStub(src, m0, 700*1024),
			mkSizedStub(src, m1, 700*1024),
			mkSizedStub(src, m2, 700*1024),
			mkSizedStub(src, m3, 700*1024),
		}
		diskCalls := []OverlapAnswerEvidenceCallInput{
			{MockIdx: 0, Mock: disk[0], FitTests: []int{0}, PossibleTests: []int{0}},
			{MockIdx: 1, Mock: disk[1], FitTests: []int{1}, PossibleTests: []int{1}},
			{MockIdx: 2, Mock: disk[2], FitTests: []int{2, 3}, PossibleTests: []int{2, 3}},
			{MockIdx: 3, Mock: disk[3], FitTests: []int{2, 3}, PossibleTests: []int{2, 3}},
		}
		evDisk, _ := buildOverlapEvidenceAndTokenSets(context.Background(), tests, winEnds, diskCalls, disk, make([]bool, 4), nil)

		round := []OverlapAnswerEvidenceRoundCall{
			{MockIdx: 2, PossibleTests: []int{2, 3}},
			{MockIdx: 3, PossibleTests: []int{2, 3}},
		}
		picksMem := evMem.ResolveRound(round)
		picksDisk := evDisk.ResolveRound(round)
		if picksMem[2] != 2 || picksMem[3] != 3 || picksDisk[2] != picksMem[2] || picksDisk[3] != picksMem[3] {
			t.Fatalf("byte-capped picks mismatch: mem=%v disk=%v", picksMem, picksDisk)
		}
		if src.batchCalls != 4 {
			t.Fatalf("expected 4 single-mock batches for 4x700KiB, got %d", src.batchCalls)
		}
	})
}
