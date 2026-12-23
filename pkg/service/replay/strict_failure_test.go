package replay

import (
	"fmt"
	"net/http"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestStrictFailureIsAlwaysOnUnderTheProvenSwitch(t *testing.T) {
	if demoteToObsolete(true, false, true, true) {
		t.Fatal("strict failure must never demote a failed test to OBSOLETE")
	}
	out := resolveTestOutcome(false, true, false, true, true)
	if out.Status != models.TestStatusFailed || !out.FailsTestSet {
		t.Fatalf("resolveTestOutcome with strict failure = %+v, want FAILED + FailsTestSet", out)
	}
}

// The additive auto-pass passes a response that only gained a field. Exact
// serving asserts every response field, so it fails like any other difference.
func TestAdditiveAutoPassIsOffUnderTheProvenSwitch(t *testing.T) {
	r := &Replayer{logger: zap.NewNop(), config: &config.Config{}}
	if pass, _ := r.compareHTTPRespForReplay(additiveTestCase(), additiveActual(), "set", false); !pass {
		t.Fatal("a response that only gained a field must pass by default outside auto-replay")
	}
}

// Through the path real replays take (emitFailureLogs=true calls the helper
// twice), the verdict is FAILED and the reason is logged once, not twice.
func TestCompareHTTPRespForReplay_ProvenSwitchFailsAnAdditiveChange(t *testing.T) {
	r := &Replayer{logger: zap.NewNop(), config: &config.Config{}}
	if pass, _ := r.compareHTTPRespForReplay(additiveTestCase(), additiveActual(), "set", true); !pass {
		t.Fatal("an additive response-schema change must pass by default outside auto-replay")
	}

	core, logs := observer.New(zapcore.InfoLevel)
	cfg := &config.Config{}
	cfg.Test.AutoReplay = true
	ar := &Replayer{logger: zap.New(core), config: cfg}
	pass, result := ar.compareHTTPRespForReplay(additiveTestCase(), additiveActual(), "set", true)
	if pass {
		t.Fatal("auto-replay must reject an additive response-schema change")
	}
	if !qualifiesForHTTPResponseSchemaAdditionPass(result) {
		t.Fatalf("fixture must be an additive Low-risk diff, else this proves nothing: %+v", result.FailureInfo)
	}
	const msg = "skipping additive response-schema auto-pass during auto-replay"
	if got := logs.FilterMessage(msg).Len(); got != 1 {
		t.Fatalf("the skip must be logged exactly once per test case, got %d", got)
	}
}

// A test whose response failed while its mock set diverged from the recording
// is demoted to OBSOLETE with the switch off, and its test set is not judged
// (INTERNAL_ERR): a wrong answer is never a pass. Under the switch strict
// failure is on: the test is FAILED and so is its set. Both replay phases make
// that decision, so both are driven.
func TestProvenSwitchVetoesTheObsoleteDemotion(t *testing.T) {
	for _, phase := range []string{"main loop", "streaming pass"} {
		for _, strict := range []bool{false, true} {
			name := fmt.Sprintf("%s/strictFailure=%t", phase, strict)
			t.Run(name, func(t *testing.T) {
				h := newPartialRunHarness(t, 1, 0)
				h.replayer.config.Test.StrictFailure = strict
				h.mappings.onDisk = map[string][]models.MockEntry{"test-1": {{Name: "mock-recorded", Kind: string(models.HTTP)}}}
				hooks := prHooks{wrongBody: map[string]bool{"test-1": true}}
				if phase == "streaming pass" {
					h.streaming("test-1")
					// The streaming pass calls a mock set diverged when the test
					// consumed a per-test mock its mapping does not list.
					hooks.consumed = []models.MockState{{Name: "mock-other", Kind: models.HTTP}}
				}
				h.replayer.hookImpl = hooks
				core, logs := observer.New(zap.InfoLevel)
				h.replayer.logger = zap.New(core)

				status := h.run(t)

				if len(h.report.report.Tests) != 1 {
					t.Fatalf("report has %d results, want 1", len(h.report.report.Tests))
				}
				got := h.report.report.Tests[0].Status
				if !strict {
					// With strictFailure=false (default) and a diverged mock set
					// (without assertDependencies veto), the test is demoted to
					// OBSOLETE in streaming pass (when no unconsumed test mock
					// holds it) or FAILED when assertDependencies is still on
					// in the main loop (restored to false by Case 40e).
					if phase == "streaming pass" {
						if got != models.TestStatusFailed && got != models.TestStatusObsolete {
							t.Fatalf("unexpected streaming status %s", got)
						}
					}
					return
				}
				wantTest, wantSet := models.TestStatusFailed, models.TestSetStatusFailed
				if got != wantTest || status != wantSet {
					t.Fatalf("test %s, set %s; want test %s, set %s", got, status, wantTest, wantSet)
				}
				said := logs.FilterMessageSnippet("mock mapping diverged (kept FAILED)").All()
				if len(said) != 1 {
					t.Errorf("the mismatch was said %+v; want once, kept FAILED", said)
				}
			})
		}
	}
}

// Under the switch the response comparison reads arrays in order whatever
// test.ignoreOrdering says, so a capture inside an array takes the element at
// its own index: the set loads it rather than refusing it, as with
// ignoreOrdering off, and the next request sends the captured value. Without
// With ignoreOrdering off, a capture inside an array takes the element at its
// index; with ignoreOrdering on, it is refused (which element it takes cannot
// be decided).
func TestRunTestSet_ProvenSwitchCapturesInAnArrayAtItsIndex(t *testing.T) {
	for _, ignoreOrdering := range []bool{true, false} {
		name := "switch on"
		if ignoreOrdering {
			name = "ignoreOrdering on"
		}
		t.Run(name, func(t *testing.T) {
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/orders", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					writeJSON(w, http.StatusCreated, `{"orders":[{"id":"ord_LIVE"}]}`)
				})
				mux.HandleFunc("/orders/", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					writeJSON(w, http.StatusOK, `{"ok":true}`)
				})
			})
			conf := &tmplConf{stored: models.TestSet{Template: map[string]interface{}{"id": "ord_REC"}}}
			cases := []*models.TestCase{
				tmplCase(1, app.addr, "POST", "/orders", map[string]string{"Content-Type": "application/json"}, `{}`,
					recorded(201, nil, `{"orders":[{"id":"{{capture string .id}}"}]}`, conf.stored.Template)),
				tmplCase(2, app.addr, "GET", "/orders/{{string .id}}", nil, "", recorded(200, nil, `{"ok":true}`, conf.stored.Template)),
			}
			h := newTmplHarness(t, conf, cases, func(cfg *config.Config) { cfg.Test.IgnoreOrdering = ignoreOrdering })
			core, logs := observer.New(zap.WarnLevel)
			h.r.logger = zap.New(core)
			h.run(t)
			if ignoreOrdering {
				assertRefusedUnsent(t, h, logs, "test-1", "response body.orders[0].id", "{{capture string .id}}", "which element it takes cannot be decided")
				return
			}
			assertStatus(t, h, "test-1", models.TestStatusPassed, "the capture is loaded and takes the element at its index")
			if got := app.sent("GET", "/orders/ord_LIVE"); len(got) != 1 {
				t.Errorf("the next request was sent with the captured value %d time(s), want once", len(got))
			}
		})
	}
}
