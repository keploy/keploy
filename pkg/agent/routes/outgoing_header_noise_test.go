package routes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/pkg/service/agent"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type absentNamesExactProxy struct {
	absentExactProxy
}

func (p *absentNamesExactProxy) SetOpenTestAbsentHeaderNames(testID string, propagated, hopMinted map[string]string, mintedKeys, excusedNames []string) {
	p.mm.SetOpenTestAbsentHeaderNames(testID, propagated, hopMinted, mintedKeys, excusedNames)
}

func (p *absentNamesExactProxy) SetOpenTestAbsentHeaderRules(testID string, propagated, hopMinted map[string]string, mintedKeys, excusedNames []string, tolerateAbsentKeys bool) {
	p.mm.SetOpenTestAbsentHeaderRules(testID, propagated, hopMinted, mintedKeys, excusedNames, tolerateAbsentKeys)
}

func (p *absentNamesExactProxy) SetExplicitWorkerStartupMocks(names []string) {
	p.mm.SetExplicitWorkerStartupMocks(names)
}

func (p *absentNamesExactProxy) DrainExcusedAbsentHeaderNames(testID string) []models.ExcusedAbsentHeader {
	return p.mm.DrainExcusedAbsentHeaderNames(testID)
}

var (
	_ coreAgent.AbsentHeaderNamesSetter         = (*absentNamesExactProxy)(nil)
	_ coreAgent.AbsentHeaderKeysToleratorSetter = (*absentNamesExactProxy)(nil)
	_ coreAgent.ExplicitWorkerStartupSetter     = (*absentNamesExactProxy)(nil)
	_ coreAgent.ExcusedAbsentHeaderNamesReader  = (*absentNamesExactProxy)(nil)
)

func TestUpdateMockParams_ExcusedAbsentHeaderNames_RoutesAndCapabilityHeader(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			px := &absentNamesExactProxy{absentExactProxy: absentExactProxy{mm: mm}}
			svc := agent.New(zap.NewNop(), noConnsHooks{}, px, nil, nil, config.New())
			t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
			mk1 := &models.Mock{
				Version: "api.keploy.io/v1beta1",
				Name:    "m1",
				Kind:    models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": models.HTTPClient},
					HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://api.local/v1/x"},
					HTTPResp:         &models.HTTPResp{StatusCode: 200},
					ReqTimestampMock: t0,
					ResTimestampMock: t0.Add(time.Millisecond),
				},
			}
			mk1.TestModeInfo.Lifetime, mk1.TestModeInfo.LifetimeDerived = models.LifetimePerTest, true
			if err := svc.StoreMocks(context.Background(), []*models.Mock{mk1}, nil); err != nil {
				t.Fatal(err)
			}
			core, logs := observer.New(zapcore.WarnLevel)
			rt := &Agent{logger: zap.New(core), svc: svc}

			post := func(body string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, "/agent/updatemockparams", strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				rr := httptest.NewRecorder()
				rt.UpdateMockParams(rr, req)
				return rr
			}

			// 1. Staging with ExcusedAbsentHeaderNames returns 422.
			stagingWithList := `{"filterParams":{"afterTime":"2000-01-01T00:00:00Z","excusedAbsentHeaderNames":["x-apm-span"]}}`
			if proven == "1" {
				stagingWithList = `{"filterParams":{"exact":{"stage":true},"excusedAbsentHeaderNames":["x-apm-span"]}}`
			}
			if rr := post(stagingWithList); rr.Code != http.StatusUnprocessableEntity {
				t.Fatalf("staging with excusedAbsentHeaderNames status = %d, want 422 (body=%s)", rr.Code, rr.Body.String())
			}

			// 2. Pool call with ExcusedAbsentHeaderNames returns 422 (proven exact serving).
			if proven == "1" {
				poolWithList := `{"filterParams":{"exact":{"ahead":["m1"]},"excusedAbsentHeaderNames":["x-apm-span"]}}`
				if rr := post(poolWithList); rr.Code != http.StatusUnprocessableEntity {
					t.Fatalf("pool call with excusedAbsentHeaderNames status = %d, want 422 (body=%s)", rr.Code, rr.Body.String())
				}
			}

			// 3. Clean staging call succeeds with X-Keploy-Absent-Header-Names: v1.
			cleanStaging := `{"filterParams":{"afterTime":"2000-01-01T00:00:00Z"}}`
			if proven == "1" {
				cleanStaging = `{"filterParams":{"exact":{"stage":true}}}`
			}
			rrStage := post(cleanStaging)
			if rrStage.Code != http.StatusOK {
				t.Fatalf("clean staging status = %d, want 200 (body=%s)", rrStage.Code, rrStage.Body.String())
			}
			if got := rrStage.Header().Get(models.AbsentHeaderNamesAckHeader); got != models.AbsentHeaderNamesAckV1 {
				t.Fatalf("staging ack header %s = %q, want %q", models.AbsentHeaderNamesAckHeader, got, models.AbsentHeaderNamesAckV1)
			}

			// 4a. With no AbsentHeaderNamePolicy registered, every name is dropped
			// fail-closed (200 OK + Warn naming the test, nothing installed).
			models.RegisterAbsentHeaderNamePolicy(nil)
			t.Cleanup(func() { models.RegisterAbsentHeaderNamePolicy(nil) })
			openUnreg := `{"filterParams":{"openTestId":"test-unreg","afterTime":"2026-10-01T10:00:00Z","beforeTime":"2026-10-01T10:01:00Z","mockMapping":["m1"],"excusedAbsentHeaderNames":["X-Apm-Span","X-Access-Key"]}}`
			if proven == "1" {
				openUnreg = `{"filterParams":{"openTestId":"test-unreg","exact":{"test":"test-unreg","owned":["m1"]},"excusedAbsentHeaderNames":["X-Apm-Span","X-Access-Key"]}}`
			}
			if rr := post(openUnreg); rr.Code != http.StatusOK {
				t.Fatalf("unregistered policy excusedAbsentHeaderNames status = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
			}
			if logs.Len() != 1 {
				t.Fatalf("expected 1 Warn log when unregistered policy drops names, got %d", logs.Len())
			}
			if mm.AbsentNameOK("x-apm-span") || mm.AbsentNameOK("x-access-key") {
				t.Fatal("unregistered policy must refuse all excusedAbsentHeaderNames")
			}

			// Install a test policy that allows x-apm-span and refuses Authorization,
			// X-Access-Key, and all other names. Reset the route's warn tracker via a
			// fresh Agent so Warn-once-per-run behavior is measured cleanly below.
			models.RegisterAbsentHeaderNamePolicy(func(name string, _ []string) bool {
				return name == "x-apm-span"
			})
			core, logs = observer.New(zapcore.WarnLevel)
			rt = &Agent{logger: zap.New(core), svc: svc}

			// 4b. Valid-token disallowed headers on a test-opening call are dropped with
			// a single Warn per run naming the test (200 OK) so version skew never aborts
			// a test set, while malformed header names still return 422.
			openProtected := `{"filterParams":{"openTestId":"test-p","afterTime":"2026-10-01T10:00:00Z","beforeTime":"2026-10-01T10:01:00Z","mockMapping":["m1"],"excusedAbsentHeaderNames":["Authorization","X-Access-Key","X-Apm-Span"]}}`
			if proven == "1" {
				openProtected = `{"filterParams":{"openTestId":"test-p","exact":{"test":"test-p","owned":["m1"]},"excusedAbsentHeaderNames":["Authorization","X-Access-Key","X-Apm-Span"]}}`
			}
			rrProt := post(openProtected)
			if rrProt.Code != http.StatusOK {
				t.Fatalf("disallowed excusedAbsentHeaderNames status = %d, want 200 (body=%s)", rrProt.Code, rrProt.Body.String())
			}
			if logs.Len() != 1 {
				t.Fatalf("expected 1 Warn log on first drop, got %d: %v", logs.Len(), logs.All())
			}
			if gotTest := logs.All()[0].ContextMap()["test"]; gotTest != "test-p" {
				t.Fatalf("Warn log test field = %v, want test-p", gotTest)
			}
			for _, denied := range []string{"authorization", "x-access-key"} {
				if mm.AbsentNameOK(denied) {
					t.Fatalf("disallowed header %q was installed on MockManager", denied)
				}
			}
			if !mm.AbsentNameOK("x-apm-span") {
				t.Fatal("companion allowed header x-apm-span was not installed")
			}

			// Repeating the same disallowed names on a second test emits no duplicate Warn.
			openProtectedRepeat := `{"filterParams":{"openTestId":"test-p2","afterTime":"2026-10-01T10:00:00Z","beforeTime":"2026-10-01T10:01:00Z","mockMapping":["m1"],"excusedAbsentHeaderNames":["Authorization","X-Access-Key","X-Apm-Span"]}}`
			if proven == "1" {
				openProtectedRepeat = `{"filterParams":{"openTestId":"test-p2","exact":{"test":"test-p2","owned":["m1"]},"excusedAbsentHeaderNames":["Authorization","X-Access-Key","X-Apm-Span"]}}`
			}
			if rr := post(openProtectedRepeat); rr.Code != http.StatusOK {
				t.Fatalf("repeat disallowed status = %d, want 200", rr.Code)
			}
			if logs.Len() != 1 {
				t.Fatalf("expected Warn once per run for repeated dropped names, got %d logs", logs.Len())
			}
			// Dropping a brand-new disallowed name alongside an already-warned name warns once with only the new name.
			openProtectedNew := `{"filterParams":{"openTestId":"test-p3","afterTime":"2026-10-01T10:00:00Z","beforeTime":"2026-10-01T10:01:00Z","mockMapping":["m1"],"excusedAbsentHeaderNames":["X-Access-Key","X-New-Denied","X-Apm-Span"]}}`
			if proven == "1" {
				openProtectedNew = `{"filterParams":{"openTestId":"test-p3","exact":{"test":"test-p3","owned":["m1"]},"excusedAbsentHeaderNames":["X-Access-Key","X-New-Denied","X-Apm-Span"]}}`
			}
			if rr := post(openProtectedNew); rr.Code != http.StatusOK {
				t.Fatalf("new disallowed status = %d, want 200", rr.Code)
			}
			if logs.Len() != 2 {
				t.Fatalf("expected 2 total Warn logs after new disallowed name, got %d", logs.Len())
			}
			if gotTest := logs.All()[1].ContextMap()["test"]; gotTest != "test-p3" {
				t.Fatalf("second Warn log test field = %v, want test-p3", gotTest)
			}

			openMalformed := `{"filterParams":{"openTestId":"test-bad","afterTime":"2026-10-01T10:00:00Z","beforeTime":"2026-10-01T10:01:00Z","mockMapping":["m1"],"excusedAbsentHeaderNames":["bad header"]}}`
			if proven == "1" {
				openMalformed = `{"filterParams":{"openTestId":"test-bad","exact":{"test":"test-bad","owned":["m1"]},"excusedAbsentHeaderNames":["bad header"]}}`
			}
			if rr := post(openMalformed); rr.Code != http.StatusUnprocessableEntity {
				t.Fatalf("malformed excusedAbsentHeaderNames status = %d, want 422", rr.Code)
			}

			// 5. Valid test-opening call installs snapshot and returns X-Keploy-Absent-Header-Names: v1.
			openValid := `{"filterParams":{"openTestId":"test-1","afterTime":"2026-10-01T10:00:00Z","beforeTime":"2026-10-01T10:01:00Z","mockMapping":["m1"],"excusedAbsentHeaderNames":["X-Apm-Span"]}}`
			if proven == "1" {
				openValid = `{"filterParams":{"openTestId":"test-1","exact":{"test":"test-1","owned":["m1"]},"excusedAbsentHeaderNames":["X-Apm-Span"]}}`
			}
			rrOpen := post(openValid)
			if rrOpen.Code != http.StatusOK {
				t.Fatalf("valid open status = %d, want 200 (body=%s)", rrOpen.Code, rrOpen.Body.String())
			}
			if got := rrOpen.Header().Get(models.AbsentHeaderNamesAckHeader); got != models.AbsentHeaderNamesAckV1 {
				t.Fatalf("open ack header %s = %q, want %q", models.AbsentHeaderNamesAckHeader, got, models.AbsentHeaderNamesAckV1)
			}
			if !mm.AbsentNameOK("x-apm-span") {
				t.Fatal("open test did not install excusedAbsentHeaderNames onto MockManager")
			}

			// 6. Record an excusal for test-1 and drain it over HTTP.
			mm.RecordExcusedAbsentHeaderNames(&models.Mock{Name: "m1"}, []models.ExcusedAbsentHeader{
				{Name: "x-apm-span", Source: models.ExcusedAbsentHeaderSourceList, Host: "api.local"},
			})
			reqDrain := httptest.NewRequest(http.MethodGet, "/agent/excusedabsentheaders?test=test-1", nil)
			rrDrain := httptest.NewRecorder()
			rt.HandleExcusedAbsentHeaders(rrDrain, reqDrain)
			if rrDrain.Code != http.StatusOK {
				t.Fatalf("GET /excusedabsentheaders status = %d, want 200", rrDrain.Code)
			}
			var resp models.ExcusedAbsentHeadersResp
			if err := json.NewDecoder(rrDrain.Body).Decode(&resp); err != nil {
				t.Fatalf("decode excusedabsentheaders: %v", err)
			}
			want := []models.ExcusedAbsentHeader{{Name: "x-apm-span", Source: models.ExcusedAbsentHeaderSourceList, Host: "api.local"}}
			if !slices.Equal(resp.Headers, want) {
				t.Fatalf("drained headers = %+v, want %+v", resp.Headers, want)
			}

			// 7. Subsequent staging/pool call clears the open-test snapshot and still sends the capability header.
			rrClear := post(cleanStaging)
			if rrClear.Code != http.StatusOK {
				t.Fatalf("clear staging status = %d, want 200", rrClear.Code)
			}
			if got := rrClear.Header().Get(models.AbsentHeaderNamesAckHeader); got != models.AbsentHeaderNamesAckV1 {
				t.Fatalf("clear staging ack header = %q, want %q", got, models.AbsentHeaderNamesAckV1)
			}
			if mm.AbsentNameOK("x-apm-span") {
				t.Fatal("staging call did not clear previously installed excusedAbsentHeaderNames")
			}
		})
	}
}

func TestUpdateMockParams_TolerateAbsentHeaderKeys_RoutesAndCapabilityHeader(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			px := &absentNamesExactProxy{absentExactProxy: absentExactProxy{mm: mm}}
			svc := agent.New(zap.NewNop(), noConnsHooks{}, px, nil, nil, config.New())
			t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
			mk1 := &models.Mock{
				Version: "api.keploy.io/v1beta1",
				Name:    "m1",
				Kind:    models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": models.HTTPClient},
					HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://api.local/v1/x"},
					HTTPResp:         &models.HTTPResp{StatusCode: 200},
					ReqTimestampMock: t0,
					ResTimestampMock: t0.Add(time.Millisecond),
				},
			}
			mk1.TestModeInfo.Lifetime, mk1.TestModeInfo.LifetimeDerived = models.LifetimePerTest, true
			if err := svc.StoreMocks(context.Background(), []*models.Mock{mk1}, nil); err != nil {
				t.Fatal(err)
			}
			rt := &Agent{logger: zap.NewNop(), svc: svc}

			post := func(body string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, "/agent/updatemockparams", strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				rr := httptest.NewRecorder()
				rt.UpdateMockParams(rr, req)
				return rr
			}

			// 1. Staging with tolerateAbsentHeaderKeys:true MUST return 422 without ack headers.
			stagingWithFlag := `{"filterParams":{"afterTime":"2000-01-01T00:00:00Z","tolerateAbsentHeaderKeys":true}}`
			if proven == "1" {
				stagingWithFlag = `{"filterParams":{"exact":{"stage":true},"tolerateAbsentHeaderKeys":true}}`
			}
			if rr := post(stagingWithFlag); rr.Code != http.StatusUnprocessableEntity {
				t.Fatalf("staging with tolerateAbsentHeaderKeys status = %d, want 422 (body=%s)", rr.Code, rr.Body.String())
			} else if rr.Header().Get(models.TolerateAbsentHeaderKeysAckHeader) != "" {
				t.Fatalf("refused 422 staging call must not emit ack header")
			}

			// 2. Empty filter (no window, no mapping, no exact test) with tolerateAbsentHeaderKeys:true -> 422.
			if rr := post(`{"filterParams":{"tolerateAbsentHeaderKeys":true}}`); rr.Code != http.StatusUnprocessableEntity {
				t.Fatalf("empty filter with tolerateAbsentHeaderKeys status = %d, want 422 (body=%s)", rr.Code, rr.Body.String())
			}

			// 3. Pool call in exact serving with tolerateAbsentHeaderKeys:true -> 422.
			if proven == "1" {
				if rr := post(`{"filterParams":{"exact":{"ahead":["m1"]},"tolerateAbsentHeaderKeys":true}}`); rr.Code != http.StatusUnprocessableEntity {
					t.Fatalf("pool call with tolerateAbsentHeaderKeys status = %d, want 422 (body=%s)", rr.Code, rr.Body.String())
				}
			}

			// 4. Clean staging succeeds and advertises X-Keploy-Tolerate-Absent-Header-Keys: v1.
			cleanStaging := `{"filterParams":{"afterTime":"2000-01-01T00:00:00Z","backgroundMocks":["w1"],"workerRuleMocks":["wr1"]}}`
			if proven == "1" {
				cleanStaging = `{"filterParams":{"exact":{"stage":true}}}`
			}
			rrStage := post(cleanStaging)
			if rrStage.Code != http.StatusOK {
				t.Fatalf("clean staging status = %d, want 200 (body=%s)", rrStage.Code, rrStage.Body.String())
			}
			if got := rrStage.Header().Get(models.TolerateAbsentHeaderKeysAckHeader); got != models.TolerateAbsentHeaderKeysAckV1 {
				t.Fatalf("staging ack header %s = %q, want %q", models.TolerateAbsentHeaderKeysAckHeader, got, models.TolerateAbsentHeaderKeysAckV1)
			}
			if proven == "" {
				if !mm.IsExplicitWorkerOrStartup("w1") || !mm.IsExplicitWorkerOrStartup("wr1") {
					t.Fatal("staging did not seed explicit worker/startup mock names")
				}
				if mm.IsExplicitWorkerOrStartup("unnamed-session") {
					t.Fatal("unnamed session mock must not be marked explicit worker/startup")
				}
			}

			// 5. Valid test-opening call installs TolerateAbsentHeaderKeys ONLY when KEPLOY_PROVEN="".
			openWithFlag := `{"filterParams":{"openTestId":"test-1","afterTime":"2026-10-01T10:00:00Z","beforeTime":"2026-10-01T10:01:00Z","mockMapping":["m1"],"tolerateAbsentHeaderKeys":true}}`
			if proven == "1" {
				openWithFlag = `{"filterParams":{"openTestId":"test-1","exact":{"test":"test-1","owned":["m1"]},"tolerateAbsentHeaderKeys":true}}`
			}
			rrOpen := post(openWithFlag)
			if rrOpen.Code != http.StatusOK {
				t.Fatalf("open with tolerateAbsentHeaderKeys status = %d, want 200 (body=%s)", rrOpen.Code, rrOpen.Body.String())
			}
			if got := rrOpen.Header().Get(models.TolerateAbsentHeaderKeysAckHeader); got != models.TolerateAbsentHeaderKeysAckV1 {
				t.Fatalf("open ack header %s = %q, want %q", models.TolerateAbsentHeaderKeysAckHeader, got, models.TolerateAbsentHeaderKeysAckV1)
			}
			if proven == "" {
				if !mm.TolerateAbsentHeaderKeys() {
					t.Fatal("non-proven open test did not enable TolerateAbsentHeaderKeys on MockManager")
				}
			} else if mm.TolerateAbsentHeaderKeys() {
				t.Fatal("KEPLOY_PROVEN=1 MUST NEVER enable TolerateAbsentHeaderKeys")
			}

			// 6. CloseActiveTestWindow clears TolerateAbsentHeaderKeys.
			if proven == "" {
				mm.CloseActiveTestWindow()
				if mm.TolerateAbsentHeaderKeys() {
					t.Fatal("CloseActiveTestWindow must clear TolerateAbsentHeaderKeys")
				}
				// Re-open with flag, then open next test WITHOUT flag -> cleared!
				if rr := post(openWithFlag); rr.Code != http.StatusOK || !mm.TolerateAbsentHeaderKeys() {
					t.Fatalf("re-open failed: code=%d tolerate=%v", rr.Code, mm.TolerateAbsentHeaderKeys())
				}
				openNextWithoutFlag := `{"filterParams":{"openTestId":"test-2","afterTime":"2026-10-01T10:02:00Z","beforeTime":"2026-10-01T10:03:00Z","mockMapping":["m1"]}}`
				if rr := post(openNextWithoutFlag); rr.Code != http.StatusOK {
					t.Fatalf("open next test status = %d, want 200", rr.Code)
				}
				if mm.TolerateAbsentHeaderKeys() {
					t.Fatal("opening next test without flag must clear TolerateAbsentHeaderKeys")
				}
				// Re-open with flag, then staging call -> cleared!
				if rr := post(openWithFlag); rr.Code != http.StatusOK || !mm.TolerateAbsentHeaderKeys() {
					t.Fatalf("re-open before staging failed: code=%d tolerate=%v", rr.Code, mm.TolerateAbsentHeaderKeys())
				}
				if rr := post(cleanStaging); rr.Code != http.StatusOK {
					t.Fatalf("staging clear status = %d, want 200", rr.Code)
				}
				if mm.TolerateAbsentHeaderKeys() {
					t.Fatal("staging call must clear TolerateAbsentHeaderKeys")
				}
			}
		})
	}
}
