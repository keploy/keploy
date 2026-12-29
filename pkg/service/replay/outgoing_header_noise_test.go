package replay

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg"
	httpMatcher "go.keploy.io/server/v3/pkg/matcher/http"
	"go.keploy.io/server/v3/pkg/models"
	agenthttp "go.keploy.io/server/v3/pkg/platform/http"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type excusedNamesProviderHooks struct {
	TestHooks
	names []string
}

func (h *excusedNamesProviderHooks) AbsentAgentHeaders(_ string, tc *models.TestCase) OpeningAbsentHeaders {
	if tc == nil {
		return OpeningAbsentHeaders{}
	}
	return OpeningAbsentHeaders{
		ExcusedAbsentHeaderNames: slices.Clone(h.names),
	}
}

func TestOpeningExcusedAbsentHeaderNamesForwardedInBothModes(t *testing.T) {
	t.Cleanup(func() { models.RegisterAbsentHeaderNamePolicy(nil) })
	models.RegisterAbsentHeaderNamePolicy(func(name string, _ []string) bool {
		return !models.IsProtectedHeader(name) && name != "x-access-key"
	})
	for _, proven := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			hooks := &excusedNamesProviderHooks{names: []string{"x-apm-span", "x-vendor-trace"}}
			instr := &recordingAckInstr{ack: pkg.FilterAck{AbsentPropagatedApplied: true, AbsentHeaderNames: true}}
			r := &Replayer{
				logger:          zap.NewNop(),
				config:          config.New(),
				hookImpl:        hooks,
				instrumentation: instr,
				instrument:      true,
			}
			tc := &models.TestCase{Name: "test-1"}
			open := r.openingOf(nil, "test-set-0", tc)
			if open.testID != "test-1" || !slices.Equal(open.excusedAbsentNames, []string{"x-apm-span", "x-vendor-trace"}) {
				t.Fatalf("openingOf got testID=%q names=%v", open.testID, open.excusedAbsentNames)
			}

			// Staging carries neither OpenTestID nor ExcusedAbsentHeaderNames.
			if err := r.SendMockFilterParamsToAgent(context.Background(), nil, models.BaseTime, time.Now(), nil, nil, false, recordedSetShape{}, nil); err != nil {
				t.Fatal(err)
			}
			if len(instr.sent) != 1 || instr.sent[0].OpenTestID != "" || len(instr.sent[0].ExcusedAbsentHeaderNames) != 0 {
				t.Fatalf("staging carried unexpected openTestId/excusedNames: %+v", instr.sent[0])
			}
			if r.absentHeaderNames.isUnsupported() {
				t.Fatal("absentHeaderNamesUnsupported = true when ack advertised capability")
			}

			// Non-proven per-test send copies both fields.
			t1 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
			if err := r.SendMockFilterParamsToAgent(context.Background(), []string{"m1"}, t1, t1.Add(time.Second), nil, nil, true, recordedSetShape{}, &open); err != nil {
				t.Fatal(err)
			}
			if instr.sent[1].OpenTestID != "test-1" || !slices.Equal(instr.sent[1].ExcusedAbsentHeaderNames, []string{"x-apm-span", "x-vendor-trace"}) {
				t.Fatalf("SendMockFilterParamsToAgent lost openTestId/excusedNames: %+v", instr.sent[1])
			}

			// Proven serveExactTest copies both fields; serveExactPool sends neither.
			plan := &exactPlan{
				owned: map[string][]string{"test-1": {"m1"}},
				ahead: map[string][]string{"test-2": {"m2"}},
			}
			if err := r.serveExactTest(context.Background(), plan, "test-1", open); err != nil {
				t.Fatal(err)
			}
			if instr.sent[2].OpenTestID != "test-1" || !slices.Equal(instr.sent[2].ExcusedAbsentHeaderNames, []string{"x-apm-span", "x-vendor-trace"}) {
				t.Fatalf("serveExactTest lost openTestId/excusedNames: %+v", instr.sent[2])
			}
			if err := r.serveExactPool(context.Background(), plan, "test-2"); err != nil {
				t.Fatal(err)
			}
			if instr.sent[3].OpenTestID != "" || len(instr.sent[3].ExcusedAbsentHeaderNames) != 0 {
				t.Fatalf("serveExactPool carried unexpected openTestId/excusedNames: %+v", instr.sent[3])
			}
		})
	}
}

func TestSendFilterWithAck_CapabilityHeaderPresentAndMissing(t *testing.T) {
	t.Run("present_header_sets_supported", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/agent/updatemockparams":
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set(models.AbsentHeaderNamesAckHeader, models.AbsentHeaderNamesAckV1)
				w.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(w).Encode(models.AgentResp{IsSuccess: true})
			case "/agent/excusedabsentheaders":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(models.ExcusedAbsentHeadersResp{
					Headers: []models.ExcusedAbsentHeader{{Name: "x-apm-span", Source: models.ExcusedAbsentHeaderSourceList, Host: "api.local"}},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		cfg := config.New()
		cfg.Agent.AgentURI = srv.URL + "/agent"
		client := agenthttp.New(zap.NewNop(), nil, cfg)

		ack, err := client.SendFilterWithAck(context.Background(), models.MockFilterParams{AfterTime: models.BaseTime})
		if err != nil {
			t.Fatal(err)
		}
		if !ack.AbsentHeaderNames {
			t.Fatal("FilterAck.AbsentHeaderNames = false, want true when header is v1")
		}
		drained, err := client.DrainExcusedAbsentHeaderNames(context.Background(), "test-1")
		if err != nil {
			t.Fatal(err)
		}
		want := []models.ExcusedAbsentHeader{{Name: "x-apm-span", Source: models.ExcusedAbsentHeaderSourceList, Host: "api.local"}}
		if !slices.Equal(drained, want) {
			t.Fatalf("DrainExcusedAbsentHeaderNames = %+v, want %+v", drained, want)
		}
	})

	t.Run("missing_header_marks_unsupported_and_404_drains_empty", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/agent/updatemockparams" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(w).Encode(models.AgentResp{IsSuccess: true})
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		cfg := config.New()
		cfg.Agent.AgentURI = srv.URL + "/agent"
		client := agenthttp.New(zap.NewNop(), nil, cfg)
		r := &Replayer{
			logger:          zap.NewNop(),
			config:          cfg,
			instrumentation: client,
			instrument:      true,
		}
		if err := r.SendMockFilterParamsToAgent(context.Background(), nil, models.BaseTime, time.Now(), nil, nil, false, recordedSetShape{}, nil); err != nil {
			t.Fatal(err)
		}
		if !r.absentHeaderNames.isUnsupported() {
			t.Fatal("missing X-Keploy-Absent-Header-Names header must mark AbsentHeaderNamesUnsupported=true")
		}
		drained, err := client.DrainExcusedAbsentHeaderNames(context.Background(), "test-1")
		if err != nil || len(drained) != 0 {
			t.Fatalf("404 on /excusedabsentheaders got (%+v, %v), want (nil, nil)", drained, err)
		}
	})

	t.Run("excused_names_only_without_rule1_does_not_set_absent_headers_not_applied", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/agent/updatemockparams" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(w).Encode(models.AgentResp{IsSuccess: true})
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		cfg := config.New()
		cfg.Agent.AgentURI = srv.URL + "/agent"
		client := agenthttp.New(zap.NewNop(), nil, cfg)
		r := &Replayer{
			logger:          zap.NewNop(),
			config:          cfg,
			instrumentation: client,
			instrument:      true,
		}
		t1 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
		open := testOpening{
			testID:             "test-1",
			excusedAbsentNames: []string{"x-apm-span"},
		}
		if err := r.SendMockFilterParamsToAgent(context.Background(), []string{"m1"}, t1, t1.Add(time.Second), nil, nil, true, recordedSetShape{}, &open); err != nil {
			t.Fatal(err)
		}
		if !r.absentHeaderNames.isUnsupported() {
			t.Fatal("missing X-Keploy-Absent-Header-Names header must set AbsentHeaderNamesUnsupported=true")
		}
		if got := r.absentNotApplied.reason(); got != "" {
			t.Fatalf("sending only ExcusedAbsentHeaderNames must NOT set AbsentHeadersNotApplied, got %q", got)
		}
	})
}

// TestRequestHeaderBucketNeverMutesResponseHeaderDiff verifies that adding a
// header to globalNoise.global.requestheader never suppresses a response header
// mismatch during HTTP test-case comparison.
func TestRequestHeaderBucketNeverMutesResponseHeaderDiff(t *testing.T) {
	tc := &models.TestCase{
		Name: "test-resp-strict",
		Kind: models.HTTP,
		HTTPResp: models.HTTPResp{
			StatusCode: 200,
			Header: map[string]string{
				"Content-Type":  "application/json",
				"X-Vendor-Span": "recorded-val",
			},
			Body: `{"ok":true}`,
		},
	}
	actual := &models.HTTPResp{
		StatusCode: 200,
		Header: map[string]string{
			"Content-Type":  "application/json",
			"X-Vendor-Span": "different-val",
		},
		Body: `{"ok":true}`,
	}
	noise := map[string]map[string][]string{
		"requestheader": {"x-vendor-span": {}},
	}
	ok, res := httpMatcher.Match(tc, actual, noise, false, true, zap.NewNop(), false)
	if ok {
		t.Fatalf("requestheader bucket must NEVER mute a response-header diff, got pass: %+v", res)
	}
}

type countingExcusedNamesInstr struct {
	recordingAckInstr
	calls   int
	entries []models.ExcusedAbsentHeader
}

func (c *countingExcusedNamesInstr) DrainExcusedAbsentHeaderNames(_ context.Context, _ string) ([]models.ExcusedAbsentHeader, error) {
	c.calls++
	return slices.Clone(c.entries), nil
}

// TestDrainExcusedAbsentHeaderNamesForTest_SkipsDefaultPathAndDrainsActivePaths
// verifies that default-path replays (empty per-test list and no requestheader
// bucket) issue zero GET /agent/excusedabsentheaders calls, while tests with a
// per-test list or global/test-set requestheader bucket still drain cleanly.
func TestDrainExcusedAbsentHeaderNamesForTest_SkipsDefaultPathAndDrainsActivePaths(t *testing.T) {
	want := []models.ExcusedAbsentHeader{{Name: "x-apm-span", Source: models.ExcusedAbsentHeaderSourceList, Host: "api.local"}}

	t.Run("default_path_makes_zero_calls", func(t *testing.T) {
		instr := &countingExcusedNamesInstr{entries: want}
		r := &Replayer{logger: zap.NewNop(), config: config.New(), instrumentation: instr, instrument: true}
		got := r.drainExcusedAbsentHeaderNamesForTest(context.Background(), "ts-0", "test-1", testOpening{testID: "test-1"})
		if instr.calls != 0 || len(got) != 0 {
			t.Fatalf("default path made %d drain calls (got %+v), want 0 calls", instr.calls, got)
		}
	})

	t.Run("per_test_list_drains", func(t *testing.T) {
		instr := &countingExcusedNamesInstr{entries: want}
		r := &Replayer{logger: zap.NewNop(), config: config.New(), instrumentation: instr, instrument: true}
		got := r.drainExcusedAbsentHeaderNamesForTest(context.Background(), "ts-0", "test-1", testOpening{testID: "test-1", excusedAbsentNames: []string{"x-apm-span"}})
		if instr.calls != 1 || !slices.Equal(got, want) {
			t.Fatalf("list path calls=%d got=%+v, want calls=1 entries=%+v", instr.calls, got, want)
		}
	})

	t.Run("global_requestheader_bucket_drains", func(t *testing.T) {
		cfg := config.New()
		cfg.Test.GlobalNoise.Global = map[string]map[string][]string{"requestheader": {"x-apm-span": {}}}
		instr := &countingExcusedNamesInstr{entries: want}
		r := &Replayer{logger: zap.NewNop(), config: cfg, instrumentation: instr, instrument: true}
		got := r.drainExcusedAbsentHeaderNamesForTest(context.Background(), "ts-0", "test-1", testOpening{testID: "test-1"})
		if instr.calls != 1 || !slices.Equal(got, want) {
			t.Fatalf("global bucket path calls=%d got=%+v, want calls=1 entries=%+v", instr.calls, got, want)
		}
	})

	t.Run("testset_requestheader_bucket_drains", func(t *testing.T) {
		cfg := config.New()
		cfg.Test.GlobalNoise.Testsets = map[string]map[string]map[string][]string{
			"ts-0": {"requestheader": {"x-apm-span@api.local": {}}},
		}
		instr := &countingExcusedNamesInstr{entries: want}
		r := &Replayer{logger: zap.NewNop(), config: cfg, instrumentation: instr, instrument: true}
		got := r.drainExcusedAbsentHeaderNamesForTest(context.Background(), "ts-0", "test-1", testOpening{testID: "test-1"})
		if instr.calls != 1 || !slices.Equal(got, want) {
			t.Fatalf("testset bucket path calls=%d got=%+v, want calls=1 entries=%+v", instr.calls, got, want)
		}
	})

	t.Run("unsupported_agent_skips_drain", func(t *testing.T) {
		instr := &countingExcusedNamesInstr{entries: want}
		r := &Replayer{logger: zap.NewNop(), config: config.New(), instrumentation: instr, instrument: true}
		r.absentHeaderNames.note(false)
		got := r.drainExcusedAbsentHeaderNamesForTest(context.Background(), "ts-0", "test-1", testOpening{testID: "test-1", excusedAbsentNames: []string{"x-apm-span"}})
		if instr.calls != 0 || len(got) != 0 {
			t.Fatalf("unsupported agent made %d drain calls (got %+v), want 0", instr.calls, got)
		}
	})

	t.Run("tolerate_absent_header_keys_drains", func(t *testing.T) {
		pass1Want := []models.ExcusedAbsentHeader{{Name: "x-apm-span", Source: models.ExcusedAbsentHeaderSourcePass1Tolerated, Host: "api.local"}}
		instr := &countingExcusedNamesInstr{entries: pass1Want}
		r := &Replayer{logger: zap.NewNop(), config: config.New(), instrumentation: instr, instrument: true}
		got := r.drainExcusedAbsentHeaderNamesForTest(context.Background(), "ts-0", "test-1", testOpening{testID: "test-1", tolerateAbsentHeaderKeys: true})
		if instr.calls != 1 || !slices.Equal(got, pass1Want) {
			t.Fatalf("tolerateAbsentHeaderKeys path calls=%d got=%+v, want calls=1 entries=%+v", instr.calls, got, pass1Want)
		}
	})
}

type stubTolerateOpeningHook struct {
	TestHooks
	tolerate bool
}

func (s stubTolerateOpeningHook) AbsentAgentHeaders(_ string, _ *models.TestCase) OpeningAbsentHeaders {
	return OpeningAbsentHeaders{
		TolerateAbsentHeaderKeys: s.tolerate,
	}
}

func TestOpeningAbsentHeaders_TolerateAbsentHeaderKeys_ThreadingAndAck(t *testing.T) {
	tc := &models.TestCase{Name: "test-1", Kind: models.HTTP}

	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			// Default CLI (no provider): TolerateAbsentHeaderKeys is always false.
			rDefault := &Replayer{logger: zap.NewNop(), config: config.New()}
			if open := rDefault.openingOf(nil, "ts-0", tc); open.tolerateAbsentHeaderKeys {
				t.Fatal("OSS CLI default (no provider) must NEVER set tolerateAbsentHeaderKeys")
			}

			// Provider returning TolerateAbsentHeaderKeys:true -> forwarded ONLY when KEPLOY_PROVEN="".
			rProv := &Replayer{logger: zap.NewNop(), config: config.New(), hookImpl: stubTolerateOpeningHook{tolerate: true}}
			open := rProv.openingOf(nil, "ts-0", tc)
			if proven == "" {
				if !open.tolerateAbsentHeaderKeys {
					t.Fatal("non-proven openingOf did not forward TolerateAbsentHeaderKeys from provider")
				}
			} else if open.tolerateAbsentHeaderKeys {
				t.Fatal("KEPLOY_PROVEN=1 openingOf MUST NEVER forward TolerateAbsentHeaderKeys")
			}
		})
	}

	// SendFilterWithAck reads X-Keploy-Tolerate-Absent-Header-Keys: v1.
	t.Run("filter_ack_header", func(t *testing.T) {
		for _, sendHdr := range []bool{true, false} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set(models.AbsentHeaderNamesAckHeader, models.AbsentHeaderNamesAckV1)
				if sendHdr {
					w.Header().Set(models.TolerateAbsentHeaderKeysAckHeader, models.TolerateAbsentHeaderKeysAckV1)
				}
				w.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(w).Encode(models.AgentResp{IsSuccess: true})
			}))
			t.Cleanup(srv.Close)

			cfg := config.New()
			cfg.Agent.AgentURI = srv.URL + "/agent"
			client := agenthttp.New(zap.NewNop(), nil, cfg)
			ack, err := client.SendFilterWithAck(context.Background(), models.MockFilterParams{AfterTime: models.BaseTime})
			if err != nil {
				t.Fatalf("SendFilterWithAck: %v", err)
			}
			if ack.TolerateAbsentHeaderKeys != sendHdr {
				t.Fatalf("sendHdr=%v: FilterAck.TolerateAbsentHeaderKeys=%v, want %v", sendHdr, ack.TolerateAbsentHeaderKeys, sendHdr)
			}
		}
	})
}

// TestSendFilter_DropsProtectedExcusedAbsentHeaderNamesWithWarn verifies that
// replay drops policy-disallowed names (including Authorization, X-Access-Key,
// and grpc-trace-bin) with a warning log before sending /updatemockparams while
// still forwarding allowed names cleanly, and drops every name fail-closed when
// no policy is registered.
func TestSendFilter_DropsProtectedExcusedAbsentHeaderNamesWithWarn(t *testing.T) {
	t.Cleanup(func() { models.RegisterAbsentHeaderNamePolicy(nil) })

	// With no policy registered, even ordinary names are dropped fail-closed.
	models.RegisterAbsentHeaderNamePolicy(nil)
	unregInstr := &recordingAckInstr{ack: pkg.FilterAck{AbsentPropagatedApplied: true, AbsentHeaderNames: true}}
	rUnreg := &Replayer{
		logger:          zap.NewNop(),
		config:          config.New(),
		instrumentation: unregInstr,
		instrument:      true,
	}
	t1 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	openUnreg := testOpening{
		testID:             "test-unreg",
		excusedAbsentNames: []string{"x-apm-span", "X-Access-Key"},
	}
	if err := rUnreg.SendMockFilterParamsToAgent(context.Background(), []string{"m1"}, t1, t1.Add(time.Second), nil, nil, true, recordedSetShape{}, &openUnreg); err != nil {
		t.Fatalf("SendMockFilterParamsToAgent (unregistered): %v", err)
	}
	if len(unregInstr.sent) != 1 || len(unregInstr.sent[0].ExcusedAbsentHeaderNames) != 0 {
		t.Fatalf("unregistered policy forwarded ExcusedAbsentHeaderNames = %v, want empty", unregInstr.sent[0].ExcusedAbsentHeaderNames)
	}

	models.RegisterAbsentHeaderNamePolicy(func(name string, _ []string) bool {
		return name == "x-apm-span" || name == "x-vendor-trace"
	})
	core, logs := observer.New(zapcore.WarnLevel)
	instr := &recordingAckInstr{ack: pkg.FilterAck{AbsentPropagatedApplied: true, AbsentHeaderNames: true}}
	r := &Replayer{
		logger:          zap.New(core),
		config:          config.New(),
		instrumentation: instr,
		instrument:      true,
	}
	open := testOpening{
		testID:             "test-filter",
		excusedAbsentNames: []string{"Authorization", "X-Access-Key", "x-apm-span", "grpc-trace-bin", "x-vendor-trace"},
	}
	if err := r.SendMockFilterParamsToAgent(context.Background(), []string{"m1"}, t1, t1.Add(time.Second), nil, nil, true, recordedSetShape{}, &open); err != nil {
		t.Fatalf("SendMockFilterParamsToAgent: %v", err)
	}
	if len(instr.sent) != 1 {
		t.Fatalf("sent %d filters, want 1", len(instr.sent))
	}
	want := []string{"x-apm-span", "x-vendor-trace"}
	if !slices.Equal(instr.sent[0].ExcusedAbsentHeaderNames, want) {
		t.Fatalf("forwarded ExcusedAbsentHeaderNames = %v, want %v", instr.sent[0].ExcusedAbsentHeaderNames, want)
	}
	if logs.Len() != 3 {
		t.Fatalf("expected 3 warn logs for dropped disallowed headers, got %d: %v", logs.Len(), logs.All())
	}
}

func TestServeExactTest_ForwardsTolerateAbsentHeaderKeysOnlyWhenNonProven(t *testing.T) {
	t.Cleanup(func() { models.RegisterAbsentHeaderNamePolicy(nil) })
	models.RegisterAbsentHeaderNamePolicy(func(name string, _ []string) bool {
		return !models.IsProtectedHeader(name)
	})

	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			instr := &recordingAckInstr{ack: pkg.FilterAck{
				AbsentPropagatedApplied:  true,
				AbsentHeaderNames:        true,
				TolerateAbsentHeaderKeys: true,
			}}
			r := &Replayer{
				logger:          zap.NewNop(),
				config:          config.New(),
				hookImpl:        stubTolerateOpeningHook{tolerate: true},
				instrumentation: instr,
				instrument:      true,
			}
			plan := &exactPlan{
				owned: map[string][]string{"test-1": {"m1"}},
				ahead: map[string][]string{"test-2": {"m2"}},
			}
			open := testOpening{
				testID:                   "test-1",
				tolerateAbsentHeaderKeys: true,
			}
			if err := r.serveExactTest(context.Background(), plan, "test-1", open); err != nil {
				t.Fatalf("serveExactTest: %v", err)
			}
			if len(instr.sent) != 1 {
				t.Fatalf("sent %d filters, want 1", len(instr.sent))
			}
			wantTolerate := proven == ""
			if instr.sent[0].TolerateAbsentHeaderKeys != wantTolerate {
				t.Fatalf("serveExactTest sent TolerateAbsentHeaderKeys=%v, want %v", instr.sent[0].TolerateAbsentHeaderKeys, wantTolerate)
			}
			if err := r.serveExactPool(context.Background(), plan, "test-2"); err != nil {
				t.Fatalf("serveExactPool: %v", err)
			}
			if len(instr.sent) != 2 || instr.sent[1].TolerateAbsentHeaderKeys {
				t.Fatalf("serveExactPool unexpectedly sent TolerateAbsentHeaderKeys=true: %+v", instr.sent)
			}
		})
	}
}

// TestFilterExcusedAbsentHeaderNames_NormalizesDropsMalformedAndCaps verifies
// that provider-supplied names with surrounding whitespace are normalized,
// malformed token names (e.g. spaces inside) and policy-disallowed names
// (such as X-Access-Key) are dropped with a warn, duplicates collapse, and
// count/byte caps are enforced so the output always passes
// ValidateAbsentAgentHeaders without 422ing /updatemockparams.
func TestFilterExcusedAbsentHeaderNames_NormalizesDropsMalformedAndCaps(t *testing.T) {
	t.Cleanup(func() { models.RegisterAbsentHeaderNamePolicy(nil) })
	models.RegisterAbsentHeaderNamePolicy(func(name string, _ []string) bool {
		return !models.IsProtectedHeader(name) && name != "x-access-key"
	})
	core, logs := observer.New(zapcore.WarnLevel)
	r := &Replayer{logger: zap.New(core)}

	in := []string{
		" X-Vendor-Span ",
		"x vendor",
		"x-vendor-span",
		"Authorization",
		"X-Access-Key",
		"   ",
		"x-good-2",
	}
	kept := r.filterExcusedAbsentHeaderNames("t-n4", in)
	want := []string{"x-vendor-span", "x-good-2"}
	if !slices.Equal(kept, want) {
		t.Fatalf("kept = %q, want %q", kept, want)
	}
	if err := (models.MockFilterParams{OpenTestID: "t-n4", ExcusedAbsentHeaderNames: kept}).ValidateAbsentAgentHeaders(); err != nil {
		t.Fatalf("ValidateAbsentAgentHeaders rejected filtered list %q: %v", kept, err)
	}
	if logs.Len() != 4 {
		t.Fatalf("expected 4 warn logs (malformed, Authorization, X-Access-Key, blank), got %d: %v", logs.Len(), logs.All())
	}

	// Count cap: 150 distinct valid names -> capped at MaxAbsentAgentHeaderCount and still valid.
	many := make([]string, 0, models.MaxAbsentAgentHeaderCount+20)
	for i := 0; i < models.MaxAbsentAgentHeaderCount+20; i++ {
		many = append(many, fmt.Sprintf("x-cap-%03d", i))
	}
	keptMany := r.filterExcusedAbsentHeaderNames("t-cap", many)
	if len(keptMany) != models.MaxAbsentAgentHeaderCount {
		t.Fatalf("len(keptMany) = %d, want %d", len(keptMany), models.MaxAbsentAgentHeaderCount)
	}
	if err := (models.MockFilterParams{OpenTestID: "t-cap", ExcusedAbsentHeaderNames: keptMany}).ValidateAbsentAgentHeaders(); err != nil {
		t.Fatalf("ValidateAbsentAgentHeaders rejected count-capped list: %v", err)
	}
}
