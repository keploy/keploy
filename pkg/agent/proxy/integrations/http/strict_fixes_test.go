package http

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand"
	nethttp "net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"gopkg.in/yaml.v3"
)

// TestStrictHTTP_BackgroundRecordingsReachableAndRefusesDrift pins that under
// default strict exact matching, background recordings (@startup and worker:
// recordings, including Expect: 100-continue refusals) remain reachable via
// strict exact matching and refuse drifted values.
func TestStrictHTTP_BackgroundRecordingsReachableAndRefusesDrift(t *testing.T) {
	now := time.Date(2026, 12, 24, 6, 0, 0, 0, time.UTC)
	bgMock := &models.Mock{
		Name: "bg-worker-1",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: now,
			HTTPReq: &models.HTTPReq{
				Method: models.Method(nethttp.MethodPost),
				URL:    "http://worker.local/v1/sync",
				Header: map[string]string{"Host": "worker.local", "Content-Type": "application/json"},
				Body:   `{"tenant":"acme","seq":1}`,
			},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
	db := &backgroundExpectMockDb{
		mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
		bg:        []*models.Mock{bgMock},
	}
	u, _ := url.Parse("http://worker.local/v1/sync")
	h := &HTTP{Logger: zap.NewNop()}

	exactIn := &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{"Host": {"worker.local"}, "Content-Type": {"application/json"}},
		body:   []byte(`{"tenant":"acme","seq":1}`),
	}
	ok, stub, _, err := h.match(context.Background(), exactIn, db, nil, nil, nil, false, false, false, true, false)
	if err != nil || !ok || stub == nil || stub.Name != "bg-worker-1" {
		t.Fatalf("exact background request must match bg-worker-1; got ok=%v stub=%v err=%v", ok, stub, err)
	}

	driftedIn := &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{"Host": {"worker.local"}, "Content-Type": {"application/json"}},
		body:   []byte(`{"tenant":"acme","seq":2}`),
	}
	ok, stub, _, err = h.match(context.Background(), driftedIn, db, nil, nil, nil, false, false, false, true, false)
	if err != nil || ok || stub != nil {
		t.Fatalf("drifted background request (seq 1->2) must be refused; got ok=%v stub=%v err=%v", ok, stub, err)
	}
}

// TestStrictHTTP_Pass1AbsentHeaderFallbackOnlyOnAbsentHeaders pins that Pass-1
// absent-header fallback runs when strictServe misses solely due to an absent
// recorded non-credential header, and never runs when a body, path, query, or
// header value changed.
func TestStrictHTTP_Pass1AbsentHeaderFallbackOnlyOnAbsentHeaders(t *testing.T) {
	installPass1TestPolicy(t)
	t0 := time.Date(2026, 12, 24, 6, 0, 0, 0, time.UTC)
	mk := makeHTTPUnitMock(
		"pt-abs-1",
		nethttp.MethodPost,
		"http://api.local/v1/items",
		map[string]string{"Host": "api.local", "Content-Type": "application/json", "X-Apm-Span": "span-1"},
		`{"sku":"A1","qty":1}`,
		models.LifetimePerTest,
		t0,
	)
	db := &stubPass1ToleratorDb{perTest: []*models.Mock{mk}, tolerate: true}
	h := &HTTP{Logger: zap.NewNop()}
	u, _ := url.Parse("http://api.local/v1/items")

	// 1. Only non-credential header X-Apm-Span absent -> strictServe misses,
	// canRunAbsentHeaderFallback is true, and fallback serves pt-abs-1.
	absentIn := &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}},
		body:   []byte(`{"sku":"A1","qty":1}`),
	}
	ok, _, diag, err := h.match(context.Background(), absentIn, db, nil, nil, nil, false, false, false, true, false)
	if err != nil || ok {
		t.Fatalf("primary strict match expected miss on absent X-Apm-Span, got ok=%v err=%v", ok, err)
	}
	if !canRunAbsentHeaderFallback(diag, db) {
		t.Fatalf("canRunAbsentHeaderFallback must be true for absent-header strict miss; diag=%+v", diag)
	}
	fbCtx := context.WithValue(context.Background(), absentHeaderFallbackOnlyKey{}, true)
	ok, stub, _, err := h.match(fbCtx, absentIn, db, nil, nil, nil, false, false, false, true, false)
	if err != nil || !ok || stub == nil || stub.Name != "pt-abs-1" {
		t.Fatalf("absent-header fallback expected pt-abs-1, got ok=%v stub=%v err=%v", ok, stub, err)
	}

	// 2. Body value also drifted (qty 1->2) -> even with schemaNoiseStrict=false,
	// Pass-1 absent-header fallback MUST refuse the drifted body.
	driftedBodyIn := &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}},
		body:   []byte(`{"sku":"A1","qty":2}`),
	}
	ok, _, diag2, err := h.match(context.Background(), driftedBodyIn, db, nil, nil, nil, false, false, false, true, false)
	if err != nil || ok {
		t.Fatalf("primary strict match expected miss on drifted body, got ok=%v err=%v", ok, err)
	}
	if canRunAbsentHeaderFallback(diag2, db) {
		ok, stub, _, err = h.match(fbCtx, driftedBodyIn, db, nil, nil, nil, false, false, false, true, false)
		if err != nil || ok || stub != nil {
			t.Fatalf("absent-header fallback MUST refuse drifted body (qty 1->2); got ok=%v stub=%v err=%v", ok, stub, err)
		}
	}

	// 3. A strict-schema candidate (all headers present, 2 body diffs) placed
	// AFTER a 1-absent-header candidate still blocks fallback, matching v3.13.23.
	lenientFirst := makeHTTPUnitMock(
		"lenient-first",
		nethttp.MethodPost,
		"http://api.local/v1/items",
		map[string]string{"Host": "api.local", "Content-Type": "application/json", "X-Apm-Span": "span-1"},
		`{"sku":"A1","qty":1}`,
		models.LifetimePerTest,
		t0,
	)
	strictSecond := makeHTTPUnitMock(
		"strict-two-body-diffs",
		nethttp.MethodPost,
		"http://api.local/v1/items",
		map[string]string{"Host": "api.local", "Content-Type": "application/json"},
		`{"sku":"B9","qty":99}`,
		models.LifetimePerTest,
		t0.Add(time.Millisecond),
	)
	dbStrictBlocks := &stubPass1ToleratorDb{perTest: []*models.Mock{lenientFirst, strictSecond}, tolerate: true}
	ok, _, diag3, err := h.match(context.Background(), absentIn, dbStrictBlocks, nil, nil, nil, false, false, false, true, false)
	if err != nil || ok {
		t.Fatalf("strict-candidate-blocks primary match expected miss, got ok=%v err=%v", ok, err)
	}
	if canRunAbsentHeaderFallback(diag3, dbStrictBlocks) {
		t.Fatalf("strict schema candidate after lenient candidate must block fallback; diag=%+v", diag3)
	}

	// 4. A candidate with 1 missing protected header (Authorization) placed
	// BEFORE a candidate with 2 absent non-credential headers: strictClosest
	// picks the 1-diff protected candidate, yet zero strict SchemaMatch
	// survivors exist, so fallback runs, refuses the protected candidate, and
	// serves two-absent-hdrs.
	protectedFirst := makeHTTPUnitMock(
		"missing-protected-hdr",
		nethttp.MethodPost,
		"http://api.local/v1/items",
		map[string]string{"Host": "api.local", "Content-Type": "application/json", "Authorization": "Bearer secret"},
		`{"sku":"A1","qty":1}`,
		models.LifetimePerTest,
		t0,
	)
	twoAbsentSecond := makeHTTPUnitMock(
		"two-absent-hdrs",
		nethttp.MethodPost,
		"http://api.local/v1/items",
		map[string]string{"Host": "api.local", "Content-Type": "application/json", "X-Apm-Span": "s1", "X-Apm-Trace": "t1"},
		`{"sku":"A1","qty":1}`,
		models.LifetimePerTest,
		t0.Add(time.Millisecond),
	)
	dbProtectedFirst := &stubPass1ToleratorDb{perTest: []*models.Mock{protectedFirst, twoAbsentSecond}, tolerate: true}
	ok, _, diag4, err := h.match(context.Background(), absentIn, dbProtectedFirst, nil, nil, nil, false, false, false, true, false)
	if err != nil || ok {
		t.Fatalf("protected-first primary match expected miss, got ok=%v err=%v", ok, err)
	}
	if !canRunAbsentHeaderFallback(diag4, dbProtectedFirst) {
		t.Fatalf("zero strict schema survivors must allow absent-header fallback; diag=%+v", diag4)
	}
	ok, stub, _, err = h.match(fbCtx, absentIn, dbProtectedFirst, nil, nil, nil, false, false, false, true, false)
	if err != nil || !ok || stub == nil || stub.Name != "two-absent-hdrs" {
		t.Fatalf("absent-header fallback expected two-absent-hdrs, got ok=%v stub=%v err=%v", ok, stub, err)
	}

	// 5. Request-meaning header value drift (X-Amz-Target: ServiceA.Op -> ServiceB.Op)
	// with absent X-Apm-Span MUST be refused by Pass-1 absent-header fallback
	// under ExactMatching().
	aliceMock := makeHTTPUnitMock(
		"alice-target",
		nethttp.MethodPost,
		"http://api.local/v1/items",
		map[string]string{"Host": "api.local", "Content-Type": "application/json", "X-Amz-Target": "ServiceA.Op", "X-Apm-Span": "s1"},
		`{"sku":"A1","qty":1}`,
		models.LifetimePerTest,
		t0,
	)
	dbAlice := &stubPass1ToleratorDb{perTest: []*models.Mock{aliceMock}, tolerate: true}
	bobIn := &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}, "X-Amz-Target": {"ServiceB.Op"}},
		body:   []byte(`{"sku":"A1","qty":1}`),
	}
	if ok, stub, _, err := h.match(fbCtx, bobIn, dbAlice, nil, nil, nil, false, false, false, true, false); err != nil || ok || stub != nil {
		t.Fatalf("request-meaning header value drift (X-Amz-Target) must be refused by absent-header fallback; got ok=%v stub=%v err=%v", ok, stub, err)
	}

	// 6. Path drift (/v1/items -> /v1/other-items) with absent X-Apm-Span MUST
	// be refused by Pass-1 absent-header fallback.
	otherU, _ := url.Parse("http://api.local/v1/other-items")
	otherPathIn := &req{
		method: nethttp.MethodPost,
		url:    otherU,
		header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}},
		body:   []byte(`{"sku":"A1","qty":1}`),
	}
	if ok, stub, _, err := h.match(fbCtx, otherPathIn, db, nil, nil, nil, false, false, false, true, false); err != nil || ok || stub != nil {
		t.Fatalf("path drift must be refused by absent-header fallback; got ok=%v stub=%v err=%v", ok, stub, err)
	}

	// 7. Extra live request-meaning header (Range: bytes=0-10) with absent
	// X-Apm-Span MUST be refused by Pass-1 absent-header fallback.
	extraHdrIn := &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}, "Range": {"bytes=0-10"}},
		body:   []byte(`{"sku":"A1","qty":1}`),
	}
	if ok, stub, _, err := h.match(fbCtx, extraHdrIn, db, nil, nil, nil, false, false, false, true, false); err != nil || ok || stub != nil {
		t.Fatalf("extra live request-meaning header must be refused by absent-header fallback; got ok=%v stub=%v err=%v", ok, stub, err)
	}

	// 8. Variable-bearing mock (Spec.Variables) MUST NEVER be served via Pass-1
	// absent-header fallback (variables would go unchecked and unrendered).
	varOnlyMock := makeHTTPUnitMock(
		"var-bearing",
		nethttp.MethodPost,
		"http://api.local/v1/items",
		map[string]string{"Host": "api.local", "Content-Type": "application/json", "X-Apm-Span": "s1"},
		`{"sku":"A1","qty":1}`,
		models.LifetimePerTest,
		t0,
	)
	varOnlyMock.Spec.Variables = models.MockVariables{"sku_id": useV("A1", []string{"body.sku"})}
	dbVar := &stubPass1ToleratorDb{perTest: []*models.Mock{varOnlyMock}, tolerate: true}
	if ok, stub, _, err := h.match(fbCtx, absentIn, dbVar, nil, nil, nil, false, false, false, true, false); err != nil || ok || stub != nil {
		t.Fatalf("variable-bearing mock must be refused by absent-header fallback; got ok=%v stub=%v err=%v", ok, stub, err)
	}
}

// TestStrictHTTP_BackgroundRecordingsReachableWhenPrimaryPoolAllVariables pins
// that when every recording in the open test's primary pool declares
// Spec.Variables and none fits, background (@startup / worker:) recordings
// remain reachable.
func TestStrictHTTP_BackgroundRecordingsReachableWhenPrimaryPoolAllVariables(t *testing.T) {
	now := time.Date(2026, 12, 24, 6, 0, 0, 0, time.UTC)
	primaryVar := &models.Mock{
		Name: "pri-var-only",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: now,
			HTTPReq: &models.HTTPReq{
				Method: models.Method(nethttp.MethodGet),
				URL:    "http://api.local/v1/orders/ord-1",
				Header: map[string]string{"Host": "api.local"},
			},
			HTTPResp:  &models.HTTPResp{StatusCode: 200, Body: `{"id":"ord-1"}`},
			Variables: models.MockVariables{"order_id": useV("ord-1", []string{"url.path[2]"})},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}
	bgMock := &models.Mock{
		Name: "bg-health-1",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: now,
			HTTPReq: &models.HTTPReq{
				Method: models.Method(nethttp.MethodGet),
				URL:    "http://worker.local/v1/ping",
				Header: map[string]string{"Host": "worker.local"},
			},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"pong":true}`},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
	db := &backgroundExpectMockDb{
		mockMemDb: &mockMemDb{
			updateUnFilteredReturn: true,
			deleteFilteredReturn:   true,
			mocks:                  []*models.Mock{primaryVar},
		},
		bg: []*models.Mock{bgMock},
	}
	u, _ := url.Parse("http://worker.local/v1/ping")
	h := &HTTP{Logger: zap.NewNop()}
	in := &req{
		method: nethttp.MethodGet,
		url:    u,
		header: nethttp.Header{"Host": {"worker.local"}},
	}
	ok, stub, _, err := h.match(context.Background(), in, db, nil, nil, nil, false, false, false, true, false)
	if err != nil || !ok || stub == nil || stub.Name != "bg-health-1" {
		t.Fatalf("expected background mock bg-health-1 when primary pool is all-variables; got ok=%v stub=%v err=%v", ok, stub, err)
	}
}

// TestStrictHTTP_AbsentHeaderFallbackReportsEnvRewriteExcusals pins Fix #3:
// when a call wins through Pass-1 absent-header fallback while env rewrites are
// active, decodeHTTP collects and reports winning header env-rewrite excusals
// instead of dropping them via lax-mode early return.
func TestStrictHTTP_AbsentHeaderFallbackReportsEnvRewriteExcusals(t *testing.T) {
	installPass1TestPolicy(t)
	envrewrite.Register(stubFieldExcusalMatcher{}, nil)
	t.Cleanup(func() { envrewrite.Register(nil, nil) })
	t0 := time.Date(2026, 12, 24, 6, 0, 0, 0, time.UTC)
	mk := makeHTTPUnitMock(
		"pt-abs-env",
		nethttp.MethodGet,
		"http://api.local/v1/status",
		map[string]string{
			"Host":       "api.local",
			"X-Pod-Name": "pod-rec-alpha-91",
			"X-Apm-Span": "span-1",
		},
		"",
		models.LifetimePerTest,
		t0,
	)
	respBody := `{"ok":"abs-env"}`
	mk.Spec.HTTPResp = &models.HTTPResp{
		StatusCode:    200,
		StatusMessage: "OK",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header: map[string]string{
			"Content-Type":   "application/json",
			"Content-Length": strconv.Itoa(len(respBody)),
		},
		Body: respBody,
	}
	db := &stubPass1ToleratorDb{perTest: []*models.Mock{mk}, tolerate: true}
	h := newHTTP()
	rewrites := []models.EnvRewrite{
		{Key: "POD_NAME", Recorded: "pod-rec-alpha-91", Replayed: "pod-rep-beta-42", Kind: models.EnvRewriteKindPod},
	}
	liveRaw := "GET /v1/status HTTP/1.1\r\n" +
		"Host: api.local\r\n" +
		"X-Pod-Name: pod-rep-beta-42\r\n\r\n"

	var mu sync.Mutex
	var reports []*models.MockMismatchReport
	app, proxy := tcpPair(t)
	done := runDecode(t, proxy, func(ctx context.Context) error {
		ctx = models.WithEnvRewrites(ctx, rewrites)
		ctx = models.WithMockMismatchReporter(ctx, func(err error) {
			var withReport interface {
				MismatchReport() *models.MockMismatchReport
			}
			if errors.As(err, &withReport) {
				mu.Lock()
				reports = append(reports, withReport.MismatchReport())
				mu.Unlock()
			}
		})
		return h.decodeHTTP(ctx, []byte(liveRaw), proxy, &models.ConditionalDstCfg{Addr: "127.0.0.1:1"}, db, models.OutgoingOptions{})
	})
	_ = app.SetReadDeadline(time.Now().Add(30 * time.Second))
	resp, err := nethttp.ReadResponse(bufio.NewReader(app), nil)
	if err != nil {
		t.Fatalf("app got no answer: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading response body: %v", err)
	}
	_ = resp.Body.Close()
	_ = app.Close()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("decodeHTTP did not return once app closed connection")
	}
	if resp.StatusCode != 200 || string(body) != `{"ok":"abs-env"}` {
		t.Fatalf("got status=%d body=%q, want 200 abs-env", resp.StatusCode, string(body))
	}
	mu.Lock()
	defer mu.Unlock()
	var excused []*models.MockMismatchReport
	for _, r := range reports {
		if r.Answer == models.AnswerHeaderExcused {
			excused = append(excused, r)
		}
	}
	if len(excused) != 1 {
		t.Fatalf("got %d AnswerHeaderExcused reports (%+v), want 1", len(excused), excused)
	}
	if !slices.Contains(excused[0].Differs, "header.X-Pod-Name") && !slices.Contains(excused[0].Differs, "header.x-pod-name") {
		t.Fatalf("Differs = %v, want header.X-Pod-Name / header.x-pod-name", excused[0].Differs)
	}
	foundReason := false
	for _, fr := range excused[0].FieldReasons {
		if strings.Contains(fr.Why, "POD_NAME") {
			foundReason = true
		}
	}
	if !foundReason {
		t.Fatalf("FieldReasons = %+v, want POD_NAME", excused[0].FieldReasons)
	}
}

// TestStrictHTTP_AbsentHeaderFallbackUsesFullStrictDiff pins
// unified strictDiff enforcement:
//   - a corrupted Spec.Clocks header alongside an absent tolerated header is refused;
//   - a 64-bit JSON integer (>2^53) change with Mock.Noise alongside an absent
//     tolerated header is refused (no float64 rounding).
func TestStrictHTTP_AbsentHeaderFallbackUsesFullStrictDiff(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	installPass1TestPolicy(t)
	t0 := time.Date(2026, 12, 24, 6, 0, 0, 0, time.UTC)
	u, _ := url.Parse("http://api.local/v1/items")
	fbCtx := context.WithValue(context.Background(), absentHeaderFallbackOnlyKey{}, true)
	h := &HTTP{Logger: zap.NewNop()}

	// (a) Learned clock header corrupted (not RFC3339) + absent X-Apm-Span -> refused.
	clkMock := makeHTTPUnitMock(
		"clock-hdr",
		nethttp.MethodPost,
		"http://api.local/v1/items",
		map[string]string{
			"Host":         "api.local",
			"Content-Type": "application/json",
			"X-Ts":         "2026-12-24T06:00:00Z",
			"X-Apm-Span":   "span-1",
		},
		`{"sku":"A1"}`,
		models.LifetimePerTest,
		t0,
	)
	clkMock.Spec.Clocks = map[string]models.ClockOffset{"header.x-ts": {Form: "rfc3339"}}
	dbClk := &stubPass1ToleratorDb{perTest: []*models.Mock{clkMock}, tolerate: true}
	badClkIn := &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}, "X-Ts": {"not-a-timestamp"}},
		body:   []byte(`{"sku":"A1"}`),
	}
	if ok, stub, _, err := h.match(fbCtx, badClkIn, dbClk, nil, nil, nil, false, false, false, true, false); err != nil || ok || stub != nil {
		t.Fatalf("corrupted Spec.Clocks header must be refused by absent-header fallback; got ok=%v stub=%v err=%v", ok, stub, err)
	}

	// (b) 64-bit JSON integer (>2^53) drift with Mock.Noise + absent X-Apm-Span -> refused.
	int64Mock := makeHTTPUnitMock(
		"int64-body",
		nethttp.MethodPost,
		"http://api.local/v1/items",
		map[string]string{"Host": "api.local", "Content-Type": "application/json", "X-Apm-Span": "span-1"},
		`{"id":9007199254740992,"tag":"keep"}`,
		models.LifetimePerTest,
		t0,
	)
	int64Mock.Noise = []string{"header.X-Unrelated"}
	dbInt64 := &stubPass1ToleratorDb{perTest: []*models.Mock{int64Mock}, tolerate: true}
	driftedInt64In := &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}},
		body:   []byte(`{"id":9007199254740993,"tag":"keep"}`),
	}
	if ok, stub, _, err := h.match(fbCtx, driftedInt64In, dbInt64, nil, nil, nil, false, false, false, true, false); err != nil || ok || stub != nil {
		t.Fatalf("64-bit JSON int drift (9007199254740992->9007199254740993) must be refused; got ok=%v stub=%v err=%v", ok, stub, err)
	}
}

// TestStrictHTTP_LoginHeaders_TwoUsersRenewedExactAndFallback pins the
// login-header ruling for HTTP/1.1:
//   - Two users, same URL, two answers, both tokens renewed: each keeps their
//     own answer across repeated calls (fixed pair for the whole set);
//   - Exact value wins over rotated values;
//   - Third renewed token with no free recorded value falls back to recorded
//     order with exactly ONE notice per set (never logging raw token values);
//   - Missing login header stays a refusal (except x-amz-security-token whose
//     documented presence rule stays intact);
//   - Continuation/next/page/sync tokens (x-ms-continuation) still refuse on
//     value drift (explicit list, never "contains token").
type loginPairsMockMemDb struct {
	*mockMemDb
	pairs *models.HeaderPreferencePairs
}

func (d *loginPairsMockMemDb) HeaderPreferencePairs() *models.HeaderPreferencePairs { return d.pairs }

type loginPairsVarDb struct {
	*varDb
	pairs *models.HeaderPreferencePairs
}

func (d *loginPairsVarDb) HeaderPreferencePairs() *models.HeaderPreferencePairs { return d.pairs }

func TestStrictHTTP_LoginHeaders_TwoUsersRenewedExactAndFallback(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 6, 0, 0, 0, time.UTC)
	u, _ := url.Parse("http://api.local/v1/me")

	makeUserMock := func(name, hdrName, hdrVal, respBody string, lt models.Lifetime, consume models.ConsumeMode, ts time.Time) *models.Mock {
		m := makeHTTPUnitMock(
			name,
			nethttp.MethodGet,
			"http://api.local/v1/me",
			map[string]string{"Host": "api.local", hdrName: hdrVal},
			"",
			lt,
			ts,
		)
		m.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: respBody}
		m.TestModeInfo.Consume = consume
		return m
	}

	// 1. Two users, same URL, two answers, both X-Vault-Token renewed (reusable
	// session mocks + repeated interleaved calls).
	t.Run("two_users_both_tokens_renewed_keep_own_answers", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		h := &HTTP{Logger: zap.New(core)}
		aliceRec := makeUserMock("vault-alice", "X-Vault-Token", "hvs.rec-alice-secret", `{"user":"alice"}`, models.LifetimeSession, models.ConsumeReuse, t0)
		bobRec := makeUserMock("vault-bob", "X-Vault-Token", "hvs.rec-bob-secret", `{"user":"bob"}`, models.LifetimeSession, models.ConsumeReuse, t0.Add(time.Millisecond))
		db := &loginPairsMockMemDb{
			mockMemDb: &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{aliceRec, bobRec}},
			pairs:     models.NewHeaderPreferencePairs(),
		}

		call := func(tok string) *models.Mock {
			in := &req{
				method: nethttp.MethodGet,
				url:    u,
				header: nethttp.Header{"Host": {"api.local"}, "X-Vault-Token": {tok}},
			}
			ok, stub, _, err := h.match(context.Background(), in, db, nil, nil, nil, false, false, false, true, false)
			if err != nil || !ok || stub == nil {
				t.Fatalf("match(%q) failed: ok=%v stub=%v err=%v", tok, ok, stub, err)
			}
			return stub
		}

		// Interleaved renewed tokens: Alice -> alice, Bob -> bob, Alice -> alice, Bob -> bob.
		if got := call("hvs.live-alice-renewed").Name; got != "vault-alice" {
			t.Fatalf("alice call 1 = %q, want vault-alice", got)
		}
		if got := call("hvs.live-bob-renewed").Name; got != "vault-bob" {
			t.Fatalf("bob call 1 = %q, want vault-bob", got)
		}
		if got := call("hvs.live-alice-renewed").Name; got != "vault-alice" {
			t.Fatalf("alice call 2 = %q, want vault-alice", got)
		}
		if got := call("hvs.live-bob-renewed").Name; got != "vault-bob" {
			t.Fatalf("bob call 2 = %q, want vault-bob", got)
		}
		if logs.Len() != 1 {
			t.Fatalf("expected 1 changed-header notice per set for x-vault-token, got %d", logs.Len())
		}

		// Exact recorded value still wins even after pairings exist.
		if got := call("hvs.rec-bob-secret").Name; got != "vault-bob" {
			t.Fatalf("exact bob token = %q, want vault-bob", got)
		}

		// 3rd renewed token (Carol) with no free recorded value left: falls back
		// to recorded order (vault-alice) while keeping ONE notice for the whole
		// set and never logging any raw token value.
		if got := call("hvs.live-carol-extra").Name; got != "vault-alice" {
			t.Fatalf("carol fallback 1 = %q, want vault-alice (recorded order)", got)
		}
		if got := call("hvs.live-dave-extra").Name; got != "vault-alice" {
			t.Fatalf("dave fallback 2 = %q, want vault-alice (recorded order)", got)
		}
		if logs.Len() != 1 {
			t.Fatalf("expected exactly 1 changed-header notice per set, got %d", logs.Len())
		}
		entry := logs.All()[0]
		for _, field := range entry.Context {
			if strings.Contains(field.String, "hvs.") {
				t.Fatalf("fallback notice leaked raw token value: %+v", field)
			}
		}
	})

	// 1b. Two users with stateful cursor mocks on the same URL keep separate
	// cursors when both tokens are renewed (alice-1->alice-2, bob-1->bob-2).
	t.Run("two_users_stateful_cursors_isolated", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		a1 := makeUserMock("alice-1", "Authorization", "Bearer rec-a", `{"u":"a","n":1}`, models.LifetimeSession, models.ConsumeCursorSaturate, t0)
		b1 := makeUserMock("bob-1", "Authorization", "Bearer rec-b", `{"u":"b","n":1}`, models.LifetimeSession, models.ConsumeCursorSaturate, t0.Add(time.Millisecond))
		a2 := makeUserMock("alice-2", "Authorization", "Bearer rec-a", `{"u":"a","n":2}`, models.LifetimeSession, models.ConsumeCursorSaturate, t0.Add(2*time.Millisecond))
		b2 := makeUserMock("bob-2", "Authorization", "Bearer rec-b", `{"u":"b","n":2}`, models.LifetimeSession, models.ConsumeCursorSaturate, t0.Add(3*time.Millisecond))
		db := &loginPairsMockMemDb{
			mockMemDb: &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{a1, b1, a2, b2}},
			pairs:     models.NewHeaderPreferencePairs(),
		}

		call := func(tok string) string {
			in := &req{
				method: nethttp.MethodGet,
				url:    u,
				header: nethttp.Header{"Host": {"api.local"}, "Authorization": {tok}},
			}
			ok, stub, _, err := h.match(context.Background(), in, db, nil, nil, nil, false, false, false, true, false)
			if err != nil || !ok || stub == nil {
				t.Fatalf("match(%q) failed: ok=%v stub=%v err=%v", tok, ok, stub, err)
			}
			return stub.Name
		}
		if got := call("Bearer live-a"); got != "alice-1" {
			t.Fatalf("alice#1 = %q, want alice-1", got)
		}
		if got := call("Bearer live-b"); got != "bob-1" {
			t.Fatalf("bob#1 = %q, want bob-1", got)
		}
		if got := call("Bearer live-a"); got != "alice-2" {
			t.Fatalf("alice#2 = %q, want alice-2", got)
		}
		if got := call("Bearer live-b"); got != "bob-2" {
			t.Fatalf("bob#2 = %q, want bob-2", got)
		}
	})

	// 2. Missing login header stays a refusal (x-vault-token absent -> refused),
	// whereas x-amz-security-token keeps its documented presence rule.
	t.Run("missing_login_header_refused_and_amz_security_token_presence_preserved", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		vaultRec := makeUserMock("vault-req", "X-Vault-Token", "hvs.rec-only", `{"ok":1}`, models.LifetimeSession, models.ConsumeReuse, t0)
		dbVault := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{vaultRec}}
		missingIn := &req{
			method: nethttp.MethodGet,
			url:    u,
			header: nethttp.Header{"Host": {"api.local"}},
		}
		if ok, stub, _, err := h.match(context.Background(), missingIn, dbVault, nil, nil, nil, false, false, false, true, false); err != nil || ok || stub != nil {
			t.Fatalf("missing X-Vault-Token must be refused; got ok=%v stub=%v err=%v", ok, stub, err)
		}

		// x-amz-security-token absent still excused per documented FlakyPresenceExcusedHeaders rule.
		amzRec := makeUserMock("amz-sts", "X-Amz-Security-Token", "sts-tok-1", `{"ok":2}`, models.LifetimeSession, models.ConsumeReuse, t0)
		dbAmz := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{amzRec}}
		ok, stub, _, err := h.match(context.Background(), missingIn, dbAmz, flakyHeaderNoise(), nil, nil, false, false, false, true, false)
		if err != nil || !ok || stub == nil || stub.Name != "amz-sts" {
			t.Fatalf("absent x-amz-security-token must keep documented presence excusal; got ok=%v stub=%v err=%v", ok, stub, err)
		}
	})

	// 3. Request-meaning headers (such as Range / X-Amz-Target) MUST still
	// refuse on value change under the shared header rule.
	t.Run("request_meaning_header_value_change_still_refused", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		page1 := makeUserMock("page-1", "Range", "bytes=0-99", `{"page":1}`, models.LifetimeSession, models.ConsumeReuse, t0)
		db := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{page1}}
		page2In := &req{
			method: nethttp.MethodGet,
			url:    u,
			header: nethttp.Header{"Host": {"api.local"}, "Range": {"bytes=100-199"}},
		}
		if ok, stub, _, err := h.match(context.Background(), page2In, db, nil, nil, nil, false, false, false, true, false); err != nil || ok || stub != nil {
			t.Fatalf("Range value drift must be refused; got ok=%v stub=%v err=%v", ok, stub, err)
		}
	})

	// 4. Exact-value match reserves rec-a <-> rec-a so a second user whose
	// token renewed cannot steal Alice's reusable mock while Bob's is free.
	t.Run("exact_user_reserves_against_renewed_second_user", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		aliceRec := makeUserMock("exact-alice", "Authorization", "Bearer rec-alice", `{"user":"alice"}`, models.LifetimeSession, models.ConsumeReuse, t0)
		bobRec := makeUserMock("exact-bob", "Authorization", "Bearer rec-bob", `{"user":"bob"}`, models.LifetimeSession, models.ConsumeReuse, t0.Add(time.Millisecond))
		db := &loginPairsMockMemDb{
			mockMemDb: &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{aliceRec, bobRec}},
			pairs:     models.NewHeaderPreferencePairs(),
		}

		call := func(tok string) string {
			in := &req{
				method: nethttp.MethodGet,
				url:    u,
				header: nethttp.Header{"Host": {"api.local"}, "Authorization": {tok}},
			}
			ok, stub, _, err := h.match(context.Background(), in, db, nil, nil, nil, false, false, false, true, false)
			if err != nil || !ok || stub == nil {
				t.Fatalf("match(%q) failed: ok=%v stub=%v err=%v", tok, ok, stub, err)
			}
			return stub.Name
		}
		// Alice sends her exact recorded token first -> reserves rec-alice.
		if got := call("Bearer rec-alice"); got != "exact-alice" {
			t.Fatalf("alice exact = %q, want exact-alice", got)
		}
		// Bob sends a renewed token -> must NOT steal exact-alice; takes exact-bob.
		if got := call("Bearer live-bob-renewed"); got != "exact-bob" {
			t.Fatalf("bob renewed after alice exact = %q, want exact-bob", got)
		}
	})

	// 5. Variable-bearing mocks with two users on the same URL keep login-header
	// discrimination (exact value wins AND both tokens renewed stay isolated).
	t.Run("variable_bearing_mocks_keep_login_header_isolation", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		db := &loginPairsVarDb{varDb: &varDb{}, pairs: models.NewHeaderPreferencePairs()}
		uCreate, _ := url.Parse("http://api.local/v1/orders")
		uOrder, _ := url.Parse("http://api.local/v1/orders/ord-live")
		bindMock := varMock("create-order", nethttp.MethodPost, "http://api.local/v1/orders", `{"id":"ord-rec"}`, 200, `{"id":"ord-rec"}`,
			models.MockVariables{"orderId": bindV("ord-rec", "body.id", "body.id")})
		bindMock.Spec.HTTPReq.Header = map[string]string{"Host": "api.local", "Content-Type": "application/json"}
		bindMock.Spec.ReqTimestampMock = t0

		aliceVar := varMock("var-alice", nethttp.MethodGet, "http://api.local/v1/orders/ord-rec", "", 200, `{"owner":"alice"}`,
			models.MockVariables{"orderId": useV("ord-rec", []string{"url.path[2]"})})
		aliceVar.Spec.HTTPReq.Header = map[string]string{"Host": "api.local", "Authorization": "Bearer rec-alice"}
		aliceVar.TestModeInfo.Lifetime = models.LifetimeSession
		aliceVar.TestModeInfo.Consume = models.ConsumeReuse
		aliceVar.Spec.ReqTimestampMock = t0.Add(time.Millisecond)

		bobVar := varMock("var-bob", nethttp.MethodGet, "http://api.local/v1/orders/ord-rec", "", 200, `{"owner":"bob"}`,
			models.MockVariables{"orderId": useV("ord-rec", []string{"url.path[2]"})})
		bobVar.Spec.HTTPReq.Header = map[string]string{"Host": "api.local", "Authorization": "Bearer rec-bob"}
		bobVar.TestModeInfo.Lifetime = models.LifetimeSession
		bobVar.TestModeInfo.Consume = models.ConsumeReuse
		bobVar.Spec.ReqTimestampMock = t0.Add(2 * time.Millisecond)
		db.perTest = []*models.Mock{bindMock}
		db.session = []*models.Mock{aliceVar, bobVar}

		bindIn := &req{
			method: nethttp.MethodPost,
			url:    uCreate,
			header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}},
			body:   []byte(`{"id":"ord-live"}`),
		}
		if ok, stub, _, err := h.match(context.Background(), bindIn, db, nil, nil, nil, false, false, false, true, false); err != nil || !ok || stub == nil || stub.Name != "create-order" {
			t.Fatalf("bind call failed: ok=%v stub=%v err=%v", ok, stub, err)
		}

		callVar := func(tok string) string {
			in := &req{
				method: nethttp.MethodGet,
				url:    uOrder,
				header: nethttp.Header{"Host": {"api.local"}, "Authorization": {tok}},
			}
			ok, stub, _, err := h.match(context.Background(), in, db, nil, nil, nil, false, false, false, true, false)
			if err != nil || !ok || stub == nil {
				t.Fatalf("var match(%q) failed: ok=%v stub=%v err=%v", tok, ok, stub, err)
			}
			return stub.Name
		}
		// Exact Bob beats Alice even though Alice is first in recorded order.
		if got := callVar("Bearer rec-bob"); got != "var-bob" {
			t.Fatalf("var exact bob = %q, want var-bob", got)
		}
		// Renewed Alice gets var-alice (var-bob is already reserved by exact Bob).
		if got := callVar("Bearer live-alice"); got != "var-alice" {
			t.Fatalf("var renewed alice = %q, want var-alice", got)
		}
	})
}

type outsideTestMockDb struct {
	*mockMemDb
	testName   string
	loginPairs *models.HeaderPreferencePairs
}

var _ integrations.SequenceViewer = (*outsideTestMockDb)(nil)

func (d *outsideTestMockDb) SequenceView() (integrations.SequenceView, bool) {
	return integrations.SequenceView{Cursor: d.mockMemDb, Test: d.testName}, true
}

func (d *outsideTestMockDb) HeaderPreferencePairs() *models.HeaderPreferencePairs {
	return d.loginPairs
}

type outsideConsumeMockDb struct {
	*mockMemDb
	perTest    []*models.Mock
	session    []*models.Mock
	ahead      []*models.Mock
	testName   string
	loginPairs *models.HeaderPreferencePairs
}

var (
	_ integrations.SequenceViewer        = (*outsideConsumeMockDb)(nil)
	_ integrations.OutsideTestPoolReader = (*outsideConsumeMockDb)(nil)
)

func (d *outsideConsumeMockDb) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	return append([]*models.Mock(nil), d.perTest...), nil
}
func (d *outsideConsumeMockDb) GetSessionMocks() ([]*models.Mock, error) {
	return append([]*models.Mock(nil), d.session...), nil
}
func (d *outsideConsumeMockDb) OutsideTestPool(kind models.Kind) ([]*models.Mock, []*models.Mock, bool) {
	if d.testName != "" || len(d.ahead) == 0 {
		return nil, nil, false
	}
	pool := make([]*models.Mock, 0, len(d.perTest)+len(d.session))
	pool = append(pool, d.perTest...)
	pool = append(pool, d.session...)
	return pool, append([]*models.Mock(nil), d.ahead...), true
}
func (d *outsideConsumeMockDb) DeleteFilteredMock(m models.Mock) bool {
	for i, x := range d.perTest {
		if x.Name == m.Name {
			d.perTest = append(d.perTest[:i:i], d.perTest[i+1:]...)
			return true
		}
	}
	for i, x := range d.ahead {
		if x.Name == m.Name {
			d.ahead = append(d.ahead[:i:i], d.ahead[i+1:]...)
			return true
		}
	}
	return false
}
func (d *outsideConsumeMockDb) SequenceView() (integrations.SequenceView, bool) {
	return integrations.SequenceView{Cursor: d.mockMemDb, Test: d.testName}, true
}
func (d *outsideConsumeMockDb) HeaderPreferencePairs() *models.HeaderPreferencePairs {
	return d.loginPairs
}

// frozenReleasedOriginMainSHA256 is the SHA-256 digest of all 16,000
// (seq:idx:ok:mockName) answers produced by released origin/main
// (a542c081bfba95024bff90f2e96d635b3e006b3c, provenswitch.On()==false) on the
// exact seeded 1,000-sequence mixed corpus below (13,000 matched, 3,000 missed).
const (
	frozenReleasedOriginMainSHA256  = "a359f53909be9ee1847e4ee585909f7136fd7607ff8837572c48ee74613b267c"
	frozenReleasedOriginMainMatched = 13000
	frozenReleasedOriginMainMissed  = 3000
)

// TestStrictHTTP_OutsideTestView_Differential1000RandomSequences proves the
// outside-of-test differential parity rule:
//   - Outside every test (SequenceView.Test == ""), HTTP runs the released
//     selection itself (laxPasses + SchemaMatch + released Flaky* noise) and
//     matches the FROZEN answers computed from released origin/main @ a542c081bf
//     in default mode across all 1,000 random sequences / 16,000 calls
//     (mixing consumable per-test mocks, startup/reusable, 4-call stateful
//     saturation, correlations, legacy v3.13.23 YAML, and unmatched "not found");
//   - Emits ONE Info notice per set (only on non-exact fallback) and Debug
//     with mock name thereafter;
//   - Inside an open test (SequenceView.Test != ""), strict exact matching
//     refuses drifted payloads and reports the differing field with its reason.
func TestStrictHTTP_OutsideTestView_Differential1000RandomSequences(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 7, 0, 0, 0, time.UTC)

	// Real legacy v3.13.23 YAML recordings (no TestModeInfo, no Variables,
	// no Clocks, no Origin, no ReqBodyNoise).
	const legacyYAML = `
- version: api.keploy.io/v1beta1
  kind: Http
  name: legacy-cfg-1
  spec:
    metadata:
      type: HttpClient
    httpreq:
      method: GET
      proto_major: 1
      proto_minor: 1
      url: http://api.local/v1/legacy-config
      header:
        Host: api.local
      body: ""
    httpresp:
      status_code: 200
      proto_major: 1
      proto_minor: 1
      body: '{"rev":1}'
    reqtimestampmock: 2026-12-24T07:00:00.013Z
    restimestampmock: 2026-12-24T07:00:00.014Z
- version: api.keploy.io/v1beta1
  kind: Http
  name: legacy-cfg-2
  spec:
    metadata:
      type: HttpClient
    httpreq:
      method: GET
      proto_major: 1
      proto_minor: 1
      url: http://api.local/v1/legacy-config
      header:
        Host: api.local
      body: ""
    httpresp:
      status_code: 200
      proto_major: 1
      proto_minor: 1
      body: '{"rev":2}'
    reqtimestampmock: 2026-12-24T07:00:00.015Z
    restimestampmock: 2026-12-24T07:00:00.016Z
- version: api.keploy.io/v1beta1
  kind: Http
  name: legacy-cfg-3
  spec:
    metadata:
      type: HttpClient
    httpreq:
      method: GET
      proto_major: 1
      proto_minor: 1
      url: http://api.local/v1/legacy-config
      header:
        Host: api.local
      body: ""
    httpresp:
      status_code: 200
      proto_major: 1
      proto_minor: 1
      body: '{"rev":3}'
    reqtimestampmock: 2026-12-24T07:00:00.017Z
    restimestampmock: 2026-12-24T07:00:00.018Z
`
	var legacyTemplate []*models.Mock
	if err := yaml.Unmarshal([]byte(legacyYAML), &legacyTemplate); err != nil {
		t.Fatalf("unmarshal legacy v3.13.23 YAML: %v", err)
	}
	if len(legacyTemplate) != 3 {
		t.Fatalf("expected 3 legacy YAML mocks, got %d", len(legacyTemplate))
	}
	for _, lm := range legacyTemplate {
		if lm == nil || lm.Spec.HTTPReq == nil || lm.Spec.HTTPResp == nil {
			t.Fatalf("legacy YAML mock missing HTTPReq/HTTPResp: %+v", lm)
		}
	}

	makePools := func() (perTest []*models.Mock, session []*models.Mock) {
		mk := func(name, method, rawURL string, hdrs map[string]string, body string, lt models.Lifetime, idx int) *models.Mock {
			m := makeHTTPUnitMock(name, method, rawURL, hdrs, body, lt, t0.Add(time.Duration(idx)*time.Millisecond))
			m.TestModeInfo.Consume = models.ConsumeReuse
			return m
		}
		mkStateful := func(name string, idx int, respBody string) *models.Mock {
			m := makeHTTPUnitMock(name, nethttp.MethodGet, "http://api.local/v1/poll", map[string]string{"Host": "api.local"}, "", models.LifetimeSession, t0.Add(time.Duration(idx)*time.Millisecond))
			m.Spec.HTTPResp.Body = respBody
			m.TestModeInfo.Consume = models.ConsumeCursorSaturate
			return m
		}
		mkCorr := func(name, action, recUUID string, idx int) *models.Mock {
			m := makeHTTPUnitMock(name, nethttp.MethodPost, "http://api.local/v1/corr",
				map[string]string{"Host": "api.local", "Content-Type": "application/json"},
				fmt.Sprintf(`{"action":"%s","reqId":"%s"}`, action, recUUID),
				models.LifetimeSession, t0.Add(time.Duration(idx)*time.Millisecond))
			m.Spec.HTTPResp.Body = fmt.Sprintf(`{"action":"%s","echoId":"%s"}`, action, recUUID)
			m.Spec.Correlations = []models.FieldCorrelation{
				{RequestPath: "body.reqId", ResponsePaths: []string{"body.echoId"}, RecordedValue: recUUID},
			}
			m.TestModeInfo.Consume = models.ConsumeReuse
			return m
		}
		perTest = []*models.Mock{
			mk("pt-once-1", nethttp.MethodPost, "http://api.local/v1/jobs", map[string]string{"Host": "api.local", "Content-Type": "application/json"}, `{"job":"a"}`, models.LifetimePerTest, 40),
			mk("pt-once-2", nethttp.MethodPost, "http://api.local/v1/jobs", map[string]string{"Host": "api.local", "Content-Type": "application/json"}, `{"job":"b"}`, models.LifetimePerTest, 41),
		}
		session = []*models.Mock{
			mk("role-admin", nethttp.MethodPost, "http://api.local/v1/roles", map[string]string{"Host": "api.local", "Content-Type": "application/json"}, `{"role":"admin","id":"11111111-1111-4111-8111-111111111111","scope":"all"}`, models.LifetimeSession, 1),
			mk("role-editor", nethttp.MethodPost, "http://api.local/v1/roles", map[string]string{"Host": "api.local", "Content-Type": "application/json"}, `{"role":"editor","id":"22222222-2222-4222-8222-222222222222","scope":"write"}`, models.LifetimeSession, 2),
			mk("role-viewer", nethttp.MethodPost, "http://api.local/v1/roles", map[string]string{"Host": "api.local", "Content-Type": "application/json"}, `{"role":"viewer","id":"33333333-3333-4333-8333-333333333333","scope":"read"}`, models.LifetimeSession, 3),
			mk("item-101", nethttp.MethodGet, "http://api.local/v1/items/101", map[string]string{"Host": "api.local"}, "", models.LifetimeSession, 4),
			mk("item-202", nethttp.MethodGet, "http://api.local/v1/items/202", map[string]string{"Host": "api.local"}, "", models.LifetimeSession, 5),
			mk("item-303", nethttp.MethodGet, "http://api.local/v1/items/303", map[string]string{"Host": "api.local"}, "", models.LifetimeSession, 6),
			mk("tel-boot", nethttp.MethodPost, "http://api.local/v1/telemetry", map[string]string{"Host": "api.local", "Content-Type": "application/json"}, `{"event":"boot","pid":1001}`, models.LifetimeSession, 7),
			mk("tel-ready", nethttp.MethodPost, "http://api.local/v1/telemetry", map[string]string{"Host": "api.local", "Content-Type": "application/json"}, `{"event":"ready","port":8080,"workers":4}`, models.LifetimeSession, 8),
			mk("tel-flush", nethttp.MethodPost, "http://api.local/v1/telemetry", map[string]string{"Host": "api.local", "Content-Type": "application/json"}, `{"event":"flush","dropped":0,"batch":"b1"}`, models.LifetimeSession, 9),
			mk("health-db", nethttp.MethodGet, "http://api.local/v1/health?component=db", map[string]string{"Host": "api.local"}, "", models.LifetimeSession, 10),
			mk("health-cache", nethttp.MethodGet, "http://api.local/v1/health?component=cache", map[string]string{"Host": "api.local"}, "", models.LifetimeSession, 11),
			mk("health-queue", nethttp.MethodGet, "http://api.local/v1/health?component=queue", map[string]string{"Host": "api.local"}, "", models.LifetimeSession, 12),
			mkStateful("poll-1", 20, `{"step":1}`),
			mkStateful("poll-2", 21, `{"step":2}`),
			mkStateful("poll-3", 22, `{"step":3}`),
			mkCorr("corr-a", "init", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", 30),
			mkCorr("corr-b", "sync", "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", 31),
			mkCorr("corr-c", "done", "cccccccc-cccc-4ccc-8ccc-cccccccccccc", 32),
		}
		for _, lm := range legacyTemplate {
			cp := *lm
			session = append(session, &cp)
		}
		return perTest, session
	}

	rng := rand.New(rand.NewSource(20261224))
	core, logs := observer.New(zap.DebugLevel)
	hStrict := &HTTP{Logger: zap.New(core)}
	setPairs := models.NewHeaderPreferencePairs()
	relNoise := requestNoiseForMode(zap.NewNop(), models.OutgoingOptions{}, false)

	newUUID := func() string {
		return fmt.Sprintf("%08x-%04x-4%03x-8%03x-%012x",
			rng.Uint32(), rng.Uint32()&0xffff, rng.Uint32()&0xfff, rng.Uint32()&0xfff, rng.Uint64()&0xffffffffffff)
	}

	sum := sha256.New()
	matchedN, missedN := 0, 0
	for seq := 0; seq < 1000; seq++ {
		pt, sess := makePools()
		aheadNext := makeHTTPUnitMock("ahead-next-role", nethttp.MethodPost, "http://api.local/v1/roles",
			map[string]string{"Host": "api.local", "Content-Type": "application/json"},
			`{"role":"next-test-only","id":"00000000-0000-4000-8000-000000000099","scope":"exclusive"}`,
			models.LifetimePerTest, t0.Add(time.Minute))
		dbOutside := &outsideConsumeMockDb{
			mockMemDb:  &mockMemDb{updateUnFilteredReturn: true},
			perTest:    pt,
			session:    sess,
			ahead:      []*models.Mock{aheadNext},
			testName:   "", // outside every test!
			loginPairs: setPairs,
		}
		calls := []*req{
			func() *req {
				u, _ := url.Parse("http://api.local/v1/roles")
				return &req{method: nethttp.MethodPost, url: u, header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}}, body: []byte(fmt.Sprintf(`{"role":"viewer","id":"%s","scope":"read"}`, newUUID()))}
			}(),
			func() *req {
				u, _ := url.Parse("http://api.local/v1/roles")
				return &req{method: nethttp.MethodPost, url: u, header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}}, body: []byte(fmt.Sprintf(`{"role":"admin","id":"%s","scope":"all"}`, newUUID()))}
			}(),
			func() *req {
				u, _ := url.Parse("http://api.local/v1/roles")
				return &req{method: nethttp.MethodPost, url: u, header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}}, body: []byte(fmt.Sprintf(`{"role":"editor","id":"%s","scope":"write"}`, newUUID()))}
			}(),
			func() *req {
				u, _ := url.Parse(fmt.Sprintf("http://api.local/v1/items/%d", 1000+rng.Intn(9000)))
				return &req{method: nethttp.MethodGet, url: u, header: nethttp.Header{"Host": {"api.local"}}}
			}(),
			func() *req {
				u, _ := url.Parse("http://api.local/v1/telemetry")
				return &req{method: nethttp.MethodPost, url: u, header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}}, body: []byte(fmt.Sprintf(`{"event":"ready","port":8080,"workers":%d}`, 1+rng.Intn(16)))}
			}(),
			func() *req {
				u, _ := url.Parse("http://api.local/v1/health?component=cache")
				return &req{method: nethttp.MethodGet, url: u, header: nethttp.Header{"Host": {"api.local"}}}
			}(),
			func() *req {
				u, _ := url.Parse("http://api.local/v1/poll")
				return &req{method: nethttp.MethodGet, url: u, header: nethttp.Header{"Host": {"api.local"}}}
			}(),
			func() *req {
				u, _ := url.Parse("http://api.local/v1/poll")
				return &req{method: nethttp.MethodGet, url: u, header: nethttp.Header{"Host": {"api.local"}}}
			}(),
			func() *req {
				u, _ := url.Parse("http://api.local/v1/poll")
				return &req{method: nethttp.MethodGet, url: u, header: nethttp.Header{"Host": {"api.local"}}}
			}(),
			func() *req {
				u, _ := url.Parse("http://api.local/v1/poll")
				return &req{method: nethttp.MethodGet, url: u, header: nethttp.Header{"Host": {"api.local"}}}
			}(),
			func() *req {
				u, _ := url.Parse("http://api.local/v1/corr")
				return &req{method: nethttp.MethodPost, url: u, header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}}, body: []byte(fmt.Sprintf(`{"action":"sync","reqId":"%s"}`, newUUID()))}
			}(),
			func() *req {
				u, _ := url.Parse("http://api.local/v1/jobs")
				return &req{method: nethttp.MethodPost, url: u, header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}}, body: []byte(`{"job":"a"}`)}
			}(),
			func() *req {
				u, _ := url.Parse("http://api.local/v1/jobs")
				return &req{method: nethttp.MethodPost, url: u, header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}}, body: []byte(`{"job":"b"}`)}
			}(),
			func() *req {
				u, _ := url.Parse("http://api.local/v1/jobs")
				return &req{method: nethttp.MethodPost, url: u, header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}}, body: []byte(`{"job":"c"}`)}
			}(),
			func() *req {
				u, _ := url.Parse("http://api.local/v1/legacy-config")
				return &req{method: nethttp.MethodGet, url: u, header: nethttp.Header{"Host": {"api.local"}}}
			}(),
			func() *req {
				u, _ := url.Parse("http://api.local/v1/unrecorded-route")
				return &req{method: nethttp.MethodGet, url: u, header: nethttp.Header{"Host": {"api.local"}}}
			}(),
		}
		rng.Shuffle(len(calls), func(i, j int) { calls[i], calls[j] = calls[j], calls[i] })

		for idx, in := range calls {
			in.headerValueOnly = relNoise.HeaderValueOnly
			gotOK, gotStub, _, gotErr := hStrict.match(context.Background(), in, dbOutside, relNoise.Header, nil, nil, true, false, false, true, true)
			if gotErr != nil {
				t.Fatalf("seq=%d strict-outside err=%v", seq, gotErr)
			}
			gotName := ""
			if gotStub != nil {
				gotName = gotStub.Name
			}
			if gotOK {
				matchedN++
			} else {
				missedN++
			}
			_, _ = fmt.Fprintf(sum, "%d:%d:%v:%s\n", seq, idx, gotOK, gotName)
		}
		if len(dbOutside.ahead) != 1 || dbOutside.ahead[0].Name != "ahead-next-role" {
			t.Fatalf("seq=%d: non-equal outside-test calls must NEVER consume next-test ahead recording; remaining=%d", seq, len(dbOutside.ahead))
		}
	}
	gotDigest := hex.EncodeToString(sum.Sum(nil))
	if matchedN != frozenReleasedOriginMainMatched || missedN != frozenReleasedOriginMainMissed || gotDigest != frozenReleasedOriginMainSHA256 {
		t.Fatalf("outside-test answers diverged from frozen released origin/main @ a542c081bf:\n  got:  sha256=%s matched=%d missed=%d\n  want: sha256=%s matched=%d missed=%d",
			gotDigest, matchedN, missedN, frozenReleasedOriginMainSHA256, frozenReleasedOriginMainMatched, frozenReleasedOriginMainMissed)
	}

	// Verify ONE Info notice per set (emitted only on non-exact fallback)
	// and Debug (with mock name) thereafter.
	infoCount, debugCount := 0, 0
	for _, entry := range logs.All() {
		if entry.Message == "http: call outside every test answered by released selection" {
			switch entry.Level {
			case zap.InfoLevel:
				infoCount++
			case zap.DebugLevel:
				debugCount++
			}
		}
	}
	if infoCount != 1 {
		t.Fatalf("expected exactly 1 Info notice per set, got %d", infoCount)
	}
	if debugCount == 0 {
		t.Fatalf("expected subsequent outside-test serves at Debug, got 0")
	}

	// Verify inside an open test (SequenceView.Test != ""), a drifted business
	// role value is STILL REFUSED by strict exact matching and diag names the differing field.
	ptIn, sessIn := makePools()
	dbInside := &outsideConsumeMockDb{
		mockMemDb:  &mockMemDb{updateUnFilteredReturn: true},
		perTest:    ptIn,
		session:    sessIn,
		testName:   "test-1",
		loginPairs: setPairs,
	}
	uRole, _ := url.Parse("http://api.local/v1/roles")
	driftedRole := &req{
		method: nethttp.MethodPost,
		url:    uRole,
		header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}},
		body:   []byte(`{"role":"viewer","id":"11111111-1111-4111-8111-111111111111","scope":"all"}`),
	}
	okIn, stubIn, diagIn, errIn := hStrict.match(context.Background(), driftedRole, dbInside, nil, nil, nil, true, false, false, true, true)
	if errIn != nil || okIn || stubIn != nil {
		t.Fatalf("inside open test, drifted role value must still be refused; got ok=%v stub=%v err=%v", okIn, stubIn, errIn)
	}
	if diagIn == nil || len(diagIn.differs) == 0 || diagIn.differs[0].diff.Path != "body.role" {
		t.Fatalf("inside open test refusal must list differing field body.role, got diag=%+v", diagIn)
	}
}

type consumedAndSkippedDb struct {
	*mockMemDb
	consumed   []*models.Mock
	skipped    []*models.Mock
	loginPairs *models.HeaderPreferencePairs
}

func (d *consumedAndSkippedDb) ConsumedTestMocks() []*models.Mock    { return d.consumed }
func (d *consumedAndSkippedDb) SkippedReadsAnswered() []*models.Mock { return d.skipped }
func (d *consumedAndSkippedDb) HeaderPreferencePairs() *models.HeaderPreferencePairs {
	return d.loginPairs
}

// TestStrictHTTP_LoginHeaders_ExtraCallAndRepeatReadIsolation pins
// finding: Alice's consumed/skipped/chained mocks must NEVER match Bob in
// extraCallOf (preventing AnswerRepeatRead cross-user leaks), skippedReadsOf,
// or once-chain chainNext.
func TestStrictHTTP_LoginHeaders_ExtraCallAndRepeatReadIsolation(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	t0 := time.Date(2026, 12, 24, 7, 0, 0, 0, time.UTC)
	alice1 := makeHTTPUnitMock("alice-me-1", nethttp.MethodGet, "http://api.local/v1/me",
		map[string]string{"Host": "api.local", "Authorization": "Bearer rec-alice"}, "", models.LifetimePerTest, t0)
	alice2 := makeHTTPUnitMock("alice-me-2", nethttp.MethodGet, "http://api.local/v1/me",
		map[string]string{"Host": "api.local", "Authorization": "Bearer rec-alice"}, "", models.LifetimePerTest, t0.Add(time.Millisecond))
	pairs := models.NewHeaderPreferencePairs()
	// Bind Alice's live token to rec-alice.
	_, _ = pairs.RankHeaderCandidates("api.local", []models.HeaderRankCandidate{{
		OwnedByOpenTest: true,
		LoginDiffs: []models.HeaderLoginDiff{
			{Header: "authorization", Recorded: "Bearer rec-alice", Live: "Bearer live-alice"},
		},
	}})
	db := &consumedAndSkippedDb{
		mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{alice1}},
		consumed:   []*models.Mock{alice1, alice2},
		skipped:    []*models.Mock{alice1},
		loginPairs: pairs,
	}
	h := &HTTP{Logger: zap.NewNop()}
	u, _ := url.Parse("http://api.local/v1/me")

	// Bob (unrecorded live-bob) must NOT match Alice's consumed/skipped mocks.
	bobIn := &req{method: nethttp.MethodGet, url: u, header: nethttp.Header{"Host": {"api.local"}, "Authorization": {"Bearer live-bob"}}}
	if n, _, matched := h.extraCallOf(context.Background(), bobIn, db, nil, nil, nil, false, false, false, true); n != 0 || len(matched) != 0 {
		t.Fatalf("Bob must not match Alice's consumed mocks in extraCallOf: n=%d matched=%v", n, matched)
	}
	if sk := h.skippedReadsOf(context.Background(), bobIn, db, nil, nil, nil, false, false, false, true); len(sk) != 0 {
		t.Fatalf("Bob must not match Alice's skipped reads: %v", sk)
	}
	// chainNext must also refuse Bob for Alice's bound recording.
	strictN := h.newStrictNoiseFor(context.Background(), bobIn, nil, nil, nil).withSources(db)
	if served, err := h.chainNext(context.Background(), bobIn, db, chainCall{next: "alice-me-1", series: "s1", call: "GET /v1/me"}, strictN, func() bool { return false }); err != nil || served != nil {
		t.Fatalf("chainNext must refuse Bob for Alice's paired mock: served=%v err=%v", served, err)
	}

	// Alice (live-alice) still sees her own 2 repeated reads and skipped read.
	aliceIn := &req{method: nethttp.MethodGet, url: u, header: nethttp.Header{"Host": {"api.local"}, "Authorization": {"Bearer live-alice"}}}
	if n, _, matched := h.extraCallOf(context.Background(), aliceIn, db, nil, nil, nil, false, false, false, true); n != 2 || len(matched) != 2 {
		t.Fatalf("Alice must still match her own consumed mocks: n=%d len(matched)=%d", n, len(matched))
	}
	if sk := h.skippedReadsOf(context.Background(), aliceIn, db, nil, nil, nil, false, false, false, true); len(sk) != 1 || sk[0] != "alice-me-1" {
		t.Fatalf("Alice skippedReadsOf = %v, want [alice-me-1]", sk)
	}

	// Bidirectional liveToRec conflict: Alice (already paired to rec-alice)
	// must NOT take an UNBOUND bob-chain mock via chainNext or extraCallOf.
	bobChain := makeHTTPUnitMock("bob-chain-1", nethttp.MethodGet, "http://api.local/v1/me",
		map[string]string{"Host": "api.local", "Authorization": "Bearer rec-bob-unbound"}, "", models.LifetimeSession, t0.Add(2*time.Millisecond))
	dbBobChain := &consumedAndSkippedDb{
		mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{bobChain}},
		consumed:   []*models.Mock{bobChain},
		loginPairs: pairs,
	}
	strictAlice := h.newStrictNoiseFor(context.Background(), aliceIn, nil, nil, nil).withSources(dbBobChain)
	if served, err := h.chainNext(context.Background(), aliceIn, dbBobChain, chainCall{next: "bob-chain-1", series: "s2", call: "GET /v1/me"}, strictAlice, func() bool { return false }); err != nil || served != nil {
		t.Fatalf("chainNext must refuse paired Alice for unbound Bob mock: served=%v err=%v", served, err)
	}
	if n, _, matched := h.extraCallOf(context.Background(), aliceIn, dbBobChain, nil, nil, nil, false, false, false, true); n != 0 || len(matched) != 0 {
		t.Fatalf("extraCallOf must refuse paired Alice for unbound Bob mock: n=%d matched=%v", n, matched)
	}

	// Unbound Carol MUST fall through chainNext without reserving
	// live-carol <-> rec-carol; exact Carol served via chainNext reserves
	// exact rec-carol so Dave cannot subsequently steal rec-carol.
	carolChain := makeHTTPUnitMock("carol-chain-1", nethttp.MethodGet, "http://api.local/v1/me",
		map[string]string{"Host": "api.local", "Authorization": "Bearer rec-carol"}, "", models.LifetimeSession, t0.Add(3*time.Millisecond))
	dbCarol := &consumedAndSkippedDb{
		mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{carolChain}},
		loginPairs: pairs,
	}
	carolIn := &req{method: nethttp.MethodGet, url: u, header: nethttp.Header{"Host": {"api.local"}, "Authorization": {"Bearer live-carol"}}}
	strictCarol := h.newStrictNoiseFor(context.Background(), carolIn, nil, nil, nil).withSources(dbCarol)
	if served, err := h.chainNext(context.Background(), carolIn, dbCarol, chainCall{next: "carol-chain-1", series: "s3", call: "GET /v1/me"}, strictCarol, func() bool { return false }); err != nil || served != nil {
		t.Fatalf("chainNext for unbound Carol must fall through to pool ranking: served=%v err=%v", served, err)
	}
	if pairs.IsRecordedTakenByOther("api.local", "authorization", "Bearer rec-carol", "Bearer live-dave") {
		t.Fatalf("chainNext fallthrough for unbound Carol must not leave rec-carol reserved")
	}
	carolExactIn := &req{method: nethttp.MethodGet, url: u, header: nethttp.Header{"Host": {"api.local"}, "Authorization": {"Bearer rec-carol"}}}
	strictCarolExact := h.newStrictNoiseFor(context.Background(), carolExactIn, nil, nil, nil).withSources(dbCarol)
	if served, err := h.chainNext(context.Background(), carolExactIn, dbCarol, chainCall{next: "carol-chain-1", series: "s3", call: "GET /v1/me"}, strictCarolExact, func() bool { return false }); err != nil || served == nil || served.Name != "carol-chain-1" {
		t.Fatalf("chainNext for exact Carol failed: served=%v err=%v", served, err)
	}
	if !pairs.IsRecordedTakenByOther("api.local", "authorization", "Bearer rec-carol", "Bearer live-dave") {
		t.Fatalf("chainNext must reserve exact rec-carol against live-dave")
	}
}

// TestStrictHTTP_OutsideTestView_ReleasedFlakyNoiseAndLearnRoundFallback pins
// outside-test released noise and learn-round fallback through decodeHTTP over
// a real net.Pipe:
//   - requestNoiseForMode(..., false) uses released Flaky* header noise
//     (includes x-amz-content-sha256 presence-excused and authorization value-only);
//   - A real legacy v3.13.23 YAML recording with X-Amz-Content-Sha256 (omitted
//     live) is served outside every test by decodeHTTP;
//   - In a learn round (opts.Learn==true) outside every test, a drifted startup
//     UUID misses the learn step and falls back to the released selection itself.
func TestStrictHTTP_OutsideTestView_ReleasedFlakyNoiseAndLearnRoundFallback(t *testing.T) {
	relNoise := requestNoiseForMode(zap.NewNop(), models.OutgoingOptions{}, false)
	if _, ok := relNoise.Header["x-amz-content-sha256"]; !ok {
		t.Fatalf("released noise must excuse x-amz-content-sha256 presence")
	}
	if _, ok := relNoise.HeaderValueOnly["authorization"]; !ok {
		t.Fatalf("released noise must include authorization in HeaderValueOnly")
	}
	exactNoise := requestNoiseForMode(zap.NewNop(), models.OutgoingOptions{}, true)
	if _, ok := exactNoise.Header["x-amz-content-sha256"]; ok {
		t.Fatalf("exact noise must not excuse x-amz-content-sha256 presence")
	}

	// Real old v3.13.23 YAML recording with X-Amz-Content-Sha256 and a startup UUID.
	const legacyAWSYAML = `
version: api.keploy.io/v1beta1
kind: Http
name: legacy-aws-startup
spec:
  metadata:
    type: HttpClient
  httpreq:
    method: POST
    proto_major: 1
    proto_minor: 1
    url: http://aws.local/v1/bootstrap
    header:
      Host: aws.local
      Content-Type: application/json
      X-Amz-Content-Sha256: e3b0c44298fc1c149afbf4c8996fb924
    body: '{"bootId":"11111111-1111-4111-8111-111111111111"}'
  httpresp:
    status_code: 200
    proto_major: 1
    proto_minor: 1
    header:
      Content-Type: application/json
      Content-Length: "16"
    body: '{"booted":"yes"}'
  reqtimestampmock: 2026-12-24T07:00:00Z
  restimestampmock: 2026-12-24T07:00:00.001Z
`
	var legacyMock models.Mock
	if err := yaml.Unmarshal([]byte(legacyAWSYAML), &legacyMock); err != nil {
		t.Fatalf("unmarshal legacy YAML: %v", err)
	}
	if legacyMock.Spec.HTTPReq == nil || legacyMock.Spec.HTTPResp == nil {
		t.Fatalf("legacy AWS YAML mock missing HTTPReq/HTTPResp: %+v", legacyMock)
	}
	// Fix exact Content-Length for clean ReadResponse.
	legacyMock.Spec.HTTPResp.Header["Content-Length"] = strconv.Itoa(len(legacyMock.Spec.HTTPResp.Body))

	runDecodeCase := func(t *testing.T, opts models.OutgoingOptions) {
		t.Helper()
		cp := legacyMock
		db := &outsideTestMockDb{
			mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{&cp}},
			testName:   "", // outside every test
			loginPairs: models.NewHeaderPreferencePairs(),
		}
		h := &HTTP{Logger: zap.NewNop()}
		liveBody := `{"bootId":"99999999-9999-4999-8999-999999999999"}`
		liveRaw := fmt.Sprintf("POST /v1/bootstrap HTTP/1.1\r\nHost: aws.local\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(liveBody), liveBody)

		app, proxy := tcpPair(t)
		done := runDecode(t, proxy, func(ctx context.Context) error {
			return h.decodeHTTP(ctx, []byte(liveRaw), proxy, &models.ConditionalDstCfg{Addr: "127.0.0.1:1"}, db, opts)
		})
		_ = app.SetReadDeadline(time.Now().Add(10 * time.Second))
		resp, err := nethttp.ReadResponse(bufio.NewReader(app), nil)
		if err != nil {
			t.Fatalf("decodeHTTP(learn=%v) returned no answer: %v", opts.Learn, err)
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		_ = resp.Body.Close()
		_ = app.Close()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("decodeHTTP did not exit after app closed")
		}
		if resp.StatusCode != 200 || string(body) != `{"booted":"yes"}` {
			t.Fatalf("decodeHTTP(learn=%v) got status=%d body=%q, want 200 booted", opts.Learn, resp.StatusCode, string(body))
		}
	}

	t.Run("replay_outside_test_legacy_aws_header", func(t *testing.T) {
		runDecodeCase(t, models.OutgoingOptions{})
	})
	t.Run("learn_round_outside_test_fallback", func(t *testing.T) {
		runDecodeCase(t, models.OutgoingOptions{Learn: true})
	})
	t.Run("learn_round_moved_view_blocks_outside_fallback", func(t *testing.T) {
		cp := legacyMock
		db := &movedOutsideTestMockDb{
			outsideTestMockDb: &outsideTestMockDb{
				mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{&cp}},
				testName:   "", // live view switched to pool view after in-test call missed
				loginPairs: models.NewHeaderPreferencePairs(),
			},
			viewMoved: true,
		}
		h := &HTTP{Logger: zap.NewNop()}
		liveBody := `{"bootId":"99999999-9999-4999-8999-999999999999"}`
		liveRaw := fmt.Sprintf("POST /v1/bootstrap HTTP/1.1\r\nHost: aws.local\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(liveBody), liveBody)
		app, proxy := tcpPair(t)
		done := runDecode(t, proxy, func(ctx context.Context) error {
			return h.decodeHTTP(ctx, []byte(liveRaw), proxy, &models.ConditionalDstCfg{Addr: "127.0.0.1:1"}, db, models.OutgoingOptions{Learn: true})
		})
		_ = app.SetReadDeadline(time.Now().Add(2 * time.Second))
		resp, err := nethttp.ReadResponse(bufio.NewReader(app), nil)
		_ = app.Close()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("decodeHTTP did not exit after app closed")
		}
		if err == nil && resp != nil && resp.StatusCode == 200 {
			_ = resp.Body.Close()
			t.Fatalf("moved-view learn-round call must NOT fall back to outside-test released selection (got 200)")
		}
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
	})
}

type movedOutsideTestMockDb struct {
	*outsideTestMockDb
	viewMoved bool
}

func (d *movedOutsideTestMockDb) CallViewMoved() bool { return d.viewMoved }

// TestStrictHTTP_MatchGiantStrict_LoginHeaderScansPastChunk1 pins giant-cohort
// fast-path scanning: in a multi-chunk giant cohort (>2048 mocks), a Chunk-1
// rotated login-header fit must NOT stop early so a Chunk-2 exact login-header
// fit still wins.
func TestStrictHTTP_MatchGiantStrict_LoginHeaderScansPastChunk1(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 7, 0, 0, 0, time.UTC)
	u, _ := url.Parse("http://giant.local/v1/data")
	const chunk1Size = 2048
	perTest := make([]*models.Mock, 0, chunk1Size+1)
	// Chunk 1 index 0: rotated login-header fit (rec-other).
	rot := makeHTTPUnitMock("giant-rotated", nethttp.MethodGet, "http://giant.local/v1/data",
		map[string]string{"Host": "giant.local", "Authorization": "Bearer rec-other"}, "", models.LifetimePerTest, t0)
	perTest = append(perTest, rot)
	for i := 1; i < chunk1Size; i++ {
		filler := makeHTTPUnitMock(fmt.Sprintf("filler-%d", i), nethttp.MethodGet, fmt.Sprintf("http://giant.local/v1/other/%d", i),
			map[string]string{"Host": "giant.local"}, "", models.LifetimePerTest, t0.Add(time.Duration(i)*time.Microsecond))
		perTest = append(perTest, filler)
	}
	// Chunk 2 index 2048: exact login-header fit (rec-exact).
	exact := makeHTTPUnitMock("giant-exact", nethttp.MethodGet, "http://giant.local/v1/data",
		map[string]string{"Host": "giant.local", "Authorization": "Bearer rec-exact"}, "", models.LifetimePerTest, t0.Add(time.Second))
	perTest = append(perTest, exact)

	db := &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true}
	h := &HTTP{Logger: zap.NewNop()}
	in := &req{method: nethttp.MethodGet, url: u, header: nethttp.Header{"Host": {"giant.local"}, "Authorization": {"Bearer rec-exact"}}}
	strictN := h.newStrictNoiseFor(context.Background(), in, nil, nil, nil).withSources(db)
	matched, served, _, _, err := h.matchGiantStrict(context.Background(), in, db, perTest, perTest, perTest, "", false, strictN, true, func(*models.Mock) bool { return true })
	if err != nil || !matched || served == nil {
		t.Fatalf("matchGiantStrict failed: matched=%v served=%v err=%v", matched, served, err)
	}
	if served.Name != "giant-exact" {
		t.Fatalf("matchGiantStrict served %q, want giant-exact from Chunk 2", served.Name)
	}
}

// TestStrictHTTP_LoginHeaders_VariableGovernedHeaderExempt pins
// findings: a login header bound/used by Spec.Variables (plain, |bearer,
// |jwt.sub, or #1 word syntax) is governed by the variable pass and must NOT
// enter loginHeaderDiffsFor / HeaderPreferencePairs or split sameLoginHeaderValues.
func TestStrictHTTP_LoginHeaders_VariableGovernedHeaderExempt(t *testing.T) {
	u, _ := url.Parse("http://api.local/v1/me")
	in := &req{method: nethttp.MethodGet, url: u, header: nethttp.Header{"Host": {"api.local"}, "Authorization": {"Bearer live-minted"}}}
	var n strictNoise
	for _, place := range []string{
		"header.authorization",
		"header.Authorization|bearer",
		"header.Authorization|jwt.sub",
		"header.Authorization#1",
	} {
		m1 := varMock("var-hdr-1", nethttp.MethodGet, "http://api.local/v1/me", "", 200, `{"ok":1}`,
			models.MockVariables{"tok": useV("Bearer rec-1", []string{place})})
		m1.Spec.HTTPReq.Header = map[string]string{"Host": "api.local", "Authorization": "Bearer rec-1"}
		m2 := varMock("var-hdr-2", nethttp.MethodGet, "http://api.local/v1/me", "", 200, `{"ok":2}`,
			models.MockVariables{"tok": useV("Bearer rec-2", []string{place})})
		m2.Spec.HTTPReq.Header = map[string]string{"Host": "api.local", "Authorization": "Bearer rec-2"}
		if diffs := loginHeaderDiffsFor(in, m1, n); len(diffs) != 0 {
			t.Fatalf("place=%q: variable-governed Authorization must be exempt from loginHeaderDiffsFor; got %+v", place, diffs)
		}
		if !sameLoginHeaderValues(m1, m2, n) {
			t.Fatalf("place=%q: variable-governed Authorization must not split sameLoginHeaderValues", place)
		}
	}
}

// TestStrictHTTP_MultipartRelatedBoundaryAndPartDiff pins multipart/related boundary handling:
// multipart/related bodies (e.g. GCS/Drive uploads) ignore per-request random
// boundary strings and compare metadata JSON (key-order insensitive) and binary
// parts strictly, refusing real part drift.
func TestStrictHTTP_MultipartRelatedBoundaryAndPartDiff(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	makeRelated := func(boundary, metaJSON, payload string) (string, string) {
		ct := "multipart/related; boundary=" + boundary
		body := "--" + boundary + "\r\n" +
			"Content-Type: application/json; charset=UTF-8\r\n" +
			"Content-ID: <meta>\r\n\r\n" +
			metaJSON + "\r\n" +
			"--" + boundary + "\r\n" +
			"Content-Type: application/octet-stream\r\n" +
			"Content-ID: <blob>\r\n\r\n" +
			payload + "\r\n" +
			"--" + boundary + "--\r\n"
		return ct, body
	}
	recCT, recBody := makeRelated("rec-boundary-1111", `{"name":"doc.bin","size":5}`, "HELLO")
	m := makeHTTPUnitMock("gcs-upload", nethttp.MethodPost, "http://storage.local/upload/v1/b/mybucket/o",
		map[string]string{"Host": "storage.local", "Content-Type": recCT}, recBody, models.LifetimeSession, t0)
	m.TestModeInfo.Consume = models.ConsumeReuse
	db := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{m}}
	h := &HTTP{Logger: zap.NewNop()}
	u, _ := url.Parse("http://storage.local/upload/v1/b/mybucket/o")

	// Different boundary + rotated Content-ID + reordered JSON metadata keys -> SERVED.
	liveCT := "multipart/related; boundary=live-boundary-9999"
	liveBody := "--live-boundary-9999\r\n" +
		"Content-Type: application/json; charset=UTF-8\r\n" +
		"Content-ID: <meta-rotated-999>\r\n\r\n" +
		`{"size":5,"name":"doc.bin"}` + "\r\n" +
		"--live-boundary-9999\r\n" +
		"Content-Type: application/octet-stream\r\n" +
		"Content-ID: <blob-rotated-999>\r\n\r\n" +
		"HELLO\r\n" +
		"--live-boundary-9999--\r\n"
	in := &req{method: nethttp.MethodPost, url: u, header: nethttp.Header{"Host": {"storage.local"}, "Content-Type": {liveCT}}, body: []byte(liveBody)}
	if ok, stub, _, err := h.match(context.Background(), in, db, nil, nil, nil, false, false, false, true, false); err != nil || !ok || stub == nil || stub.Name != "gcs-upload" {
		t.Fatalf("multipart/related with rotated boundary and Content-ID must match; got ok=%v stub=%v err=%v", ok, stub, err)
	}

	// Changed binary payload -> REFUSED.
	driftCT, driftBody := makeRelated("live-boundary-8888", `{"name":"doc.bin","size":5}`, "WORLD")
	inDrift := &req{method: nethttp.MethodPost, url: u, header: nethttp.Header{"Host": {"storage.local"}, "Content-Type": {driftCT}}, body: []byte(driftBody)}
	if ok, stub, _, err := h.match(context.Background(), inDrift, db, nil, nil, nil, false, false, false, true, false); err != nil || ok || stub != nil {
		t.Fatalf("multipart/related with changed binary part must be refused; got ok=%v stub=%v err=%v", ok, stub, err)
	}

	// Learn-round shape parity: 2-part multipart/related (JSON metadata
	// with reordered keys + binary payload) with rotated boundaries and
	// Content-IDs must yield identical positional part[0]/part[1] Fixed and Leaves.
	var ln learnNoise
	shRec := ln.shape(recordedParts(m), "storage.local")
	shLive := ln.shape(liveParts(context.Background(), in), "storage.local")
	if shRec.Fixed["body"] != "multipart" || shLive.Fixed["body"] != "multipart" {
		t.Fatalf("expected multipart learn shape for 2-part multipart/related, got rec=%q live=%q", shRec.Fixed["body"], shLive.Fixed["body"])
	}
	if shRec.Fixed["body.part[0].mediaType"] != "application/json" || shRec.Fixed["body.part[1].mediaType"] != "application/octet-stream" {
		t.Fatalf("unexpected multipart/related part media types: %+v", shRec.Fixed)
	}
	if shRec.Leaves["body.part[0].name"].Value != "doc.bin" || shLive.Leaves["body.part[0].name"].Value != "doc.bin" {
		t.Fatalf("expected JSON leaf body.part[0].name=doc.bin on both sides; rec=%+v live=%+v", shRec.Leaves, shLive.Leaves)
	}
	if shRec.Leaves["body.part[1]"].Value != "HELLO" || shLive.Leaves["body.part[1]"].Value != "HELLO" {
		t.Fatalf("expected part[1] payload HELLO on both sides; rec=%+v live=%+v", shRec.Leaves, shLive.Leaves)
	}
	// Also verify unnamed multipart/related parts (no Content-ID, no FormName) use part[0]/part[1].
	unnamedBody := "--b1\r\nContent-Type: application/json\r\n\r\n{\"k\":\"v\"}\r\n--b1\r\nContent-Type: application/octet-stream\r\n\r\nDATA\r\n--b1--\r\n"
	unnamedMock := makeHTTPUnitMock("gcs-unnamed", nethttp.MethodPost, "http://storage.local/upload",
		map[string]string{"Host": "storage.local", "Content-Type": "multipart/related; boundary=b1"}, unnamedBody, models.LifetimeSession, t0)
	shUnnamed := ln.shape(recordedParts(unnamedMock), "storage.local")
	if shUnnamed.Fixed["body"] != "multipart" || shUnnamed.Leaves["body.part[0].k"].Value != "v" || shUnnamed.Leaves["body.part[1]"].Value != "DATA" {
		t.Fatalf("expected unnamed multipart/related part[0]/part[1] leaves; fixed=%+v leaves=%+v", shUnnamed.Fixed, shUnnamed.Leaves)
	}

	// Mismatch report secret redaction: both Mock.Noise-redacted
	// multipart/related parts (Content-ID and unnamed part[0]) and sensitive
	// JSON keys inside a multipart/related JSON part MUST redact live secrets.
	recSecCT, recSecBody := makeRelated("b-sec-rec", `{"secret":"OBFUSCATED_TOKEN_1","keep":"ok"}`, "OBFUSCATED_BLOB_1")
	recSecMock := makeHTTPUnitMock("gcs-secret", nethttp.MethodPost, "http://storage.local/upload/secret",
		map[string]string{"Host": "storage.local", "Content-Type": recSecCT}, recSecBody, models.LifetimeSession, t0)
	recSecMock.Noise = []string{"^OBFUSCATED_TOKEN_1$", "^OBFUSCATED_BLOB_1$"}
	places := redactedPlacesOf(recSecMock.Spec.HTTPReq, recSecMock.Noise)
	liveSecCT, liveSecBody := makeRelated("b-sec-live", `{"secret":"LIVE_SUPER_SECRET_999","keep":"ok"}`, "LIVE_BLOB_SECRET_888")
	rendered := redactBody(liveSecBody, liveSecCT, places)
	if strings.Contains(rendered, "LIVE_SUPER_SECRET_999") || strings.Contains(rendered, "LIVE_BLOB_SECRET_888") {
		t.Fatalf("multipart/related mismatch rendering leaked live secret: %s", rendered)
	}
	// Also verify unnamed JSON multipart/related part redacts sensitive keys even without Mock.Noise.
	unnamedSecBody := "--b2\r\nContent-Type: application/json\r\n\r\n{\"password\":\"LIVE_PASS_777\",\"user\":\"alice\"}\r\n--b2\r\nContent-Type: application/octet-stream\r\n\r\nOK\r\n--b2--\r\n"
	renderedUnnamed := redactBody(unnamedSecBody, "multipart/related; boundary=b2", placesOf(nil))
	if strings.Contains(renderedUnnamed, "LIVE_PASS_777") {
		t.Fatalf("unnamed multipart/related JSON part leaked sensitive key value: %s", renderedUnnamed)
	}
}

type keepRepeatDb struct {
	*mockMemDb
	perTest []*models.Mock
	kept    map[string]bool
	used    map[string]bool
}

func (d *keepRepeatDb) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	return append([]*models.Mock(nil), d.perTest...), nil
}
func (d *keepRepeatDb) GetSessionMocks() ([]*models.Mock, error) { return nil, nil }
func (d *keepRepeatDb) MarkMockAsUsed(m models.Mock) bool {
	if d.used == nil {
		d.used = map[string]bool{}
	}
	d.used[m.Name] = true
	return true
}
func (d *keepRepeatDb) DeleteFilteredMock(m models.Mock) bool {
	for i, x := range d.perTest {
		if x.Name == m.Name {
			d.perTest = append(d.perTest[:i:i], d.perTest[i+1:]...)
			return true
		}
	}
	return false
}
func (d *keepRepeatDb) KeepForRepeats(name string) {
	if d.kept == nil {
		d.kept = map[string]bool{}
	}
	d.kept[name] = true
}
func (d *keepRepeatDb) KeptForRepeats() func(name string) bool {
	if len(d.kept) == 0 {
		return nil
	}
	return func(name string) bool { return d.kept[name] }
}

var _ integrations.RepeatKeeper = (*keepRepeatDb)(nil)

// TestStrictHTTP_ExactRepeatAndNeverMessageDelivery pins exact repeat and message-delivery isolation:
// a per-test stateful recording (ConsumeCursorSaturate + StatesLifetime) is
// answered again on exact-equality repeats in the same test, while drifted
// calls are refused and SQS ReceiveMessage deliveries are single-consume only.
func TestStrictHTTP_ExactRepeatAndNeverMessageDelivery(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	h := &HTTP{Logger: zap.NewNop()}
	u, _ := url.Parse("http://api.local/v1/account")

	// (a) Regular per-test stateful read -> kept for exact repeats.
	m := makeHTTPUnitMock("pt-read", nethttp.MethodGet, "http://api.local/v1/account",
		map[string]string{"Host": "api.local"}, "", models.LifetimePerTest, t0)
	m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
	m.TestModeInfo.Consume = models.ConsumeCursorSaturate
	db := &keepRepeatDb{mockMemDb: &mockMemDb{updateUnFilteredReturn: true}, perTest: []*models.Mock{m}}

	in := &req{method: nethttp.MethodGet, url: u, header: nethttp.Header{"Host": {"api.local"}}}
	if ok, stub, _, err := h.match(context.Background(), in, db, nil, nil, nil, false, false, false, true, false); err != nil || !ok || stub == nil {
		t.Fatalf("call 1 failed: ok=%v stub=%v err=%v", ok, stub, err)
	}
	if !db.kept["pt-read"] {
		t.Fatalf("expected pt-read to be kept for exact repeats")
	}
	if ok, stub, _, err := h.match(context.Background(), in, db, nil, nil, nil, false, false, false, true, false); err != nil || !ok || stub == nil {
		t.Fatalf("exact repeat call 2 must still be answered: ok=%v stub=%v err=%v", ok, stub, err)
	}
	// Drifted call 3 (different query param / request-meaning header) must be refused.
	uDrift, _ := url.Parse("http://api.local/v1/account?view=full")
	inDrift := &req{method: nethttp.MethodGet, url: uDrift, header: nethttp.Header{"Host": {"api.local"}}}
	if ok, stub, _, err := h.match(context.Background(), inDrift, db, nil, nil, nil, false, false, false, true, false); err != nil || ok || stub != nil {
		t.Fatalf("drifted call must be refused: ok=%v stub=%v err=%v", ok, stub, err)
	}

	// (b) SQS ReceiveMessage delivery -> NEVER kept, 2nd call refused.
	uSQS, _ := url.Parse("http://sqs.local/")
	sqsMock := makeHTTPUnitMock("sqs-recv-1", nethttp.MethodPost, "http://sqs.local/",
		map[string]string{"Host": "sqs.local", "X-Amz-Target": "AmazonSQS.ReceiveMessage", "Content-Type": "application/x-amz-json-1.0"},
		`{"QueueUrl":"http://sqs.local/q1"}`, models.LifetimePerTest, t0)
	sqsMock.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
	sqsMock.TestModeInfo.Consume = models.ConsumeCursorSaturate
	sqsMock.Spec.HTTPResp.Body = `{"Messages":[{"MessageId":"m1","Body":"hi"}]}`
	dbSQS := &keepRepeatDb{mockMemDb: &mockMemDb{updateUnFilteredReturn: true}, perTest: []*models.Mock{sqsMock}}
	sqsIn := &req{
		method: nethttp.MethodPost,
		url:    uSQS,
		header: nethttp.Header{"Host": {"sqs.local"}, "X-Amz-Target": {"AmazonSQS.ReceiveMessage"}, "Content-Type": {"application/x-amz-json-1.0"}},
		body:   []byte(`{"QueueUrl":"http://sqs.local/q1"}`),
	}
	if ok, stub, _, err := h.match(context.Background(), sqsIn, dbSQS, nil, nil, nil, false, false, false, true, false); err != nil || !ok || stub == nil {
		t.Fatalf("sqs call 1 failed: ok=%v stub=%v err=%v", ok, stub, err)
	}
	if dbSQS.kept["sqs-recv-1"] {
		t.Fatalf("SQS ReceiveMessage delivery must NEVER be kept for repeats")
	}
	if ok, stub, _, err := h.match(context.Background(), sqsIn, dbSQS, nil, nil, nil, false, false, false, true, false); err != nil || ok || stub != nil {
		t.Fatalf("SQS ReceiveMessage 2nd call must be refused after consumption: ok=%v stub=%v err=%v", ok, stub, err)
	}
}

// TestStrictHTTP_OutsideTestNoticeOnlyOnNonExact pins outside-test notice emission on non-exact matches only:
// an exact-match call outside a test emits NO Info notice and does NOT hide
// the first real non-exact fallback serve in the same set.
func TestStrictHTTP_OutsideTestNoticeOnlyOnNonExact(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	exactMock := makeHTTPUnitMock("startup-health", nethttp.MethodGet, "http://api.local/health",
		map[string]string{"Host": "api.local"}, "", models.LifetimeSession, t0)
	exactMock.TestModeInfo.Consume = models.ConsumeReuse
	roleMock := makeHTTPUnitMock("startup-role", nethttp.MethodPost, "http://api.local/v1/roles",
		map[string]string{"Host": "api.local", "Content-Type": "application/json"},
		`{"role":"admin","id":"11111111-1111-4111-8111-111111111111"}`, models.LifetimeSession, t0.Add(time.Millisecond))
	roleMock.TestModeInfo.Consume = models.ConsumeReuse

	core, logs := observer.New(zap.DebugLevel)
	h := &HTTP{Logger: zap.New(core)}
	db := &outsideTestMockDb{
		mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{exactMock, roleMock}},
		testName:   "",
		loginPairs: models.NewHeaderPreferencePairs(),
	}
	countInfo := func() int {
		n := 0
		for _, e := range logs.All() {
			if e.Level == zap.InfoLevel && e.Message == "http: call outside every test answered by released selection" {
				n++
			}
		}
		return n
	}

	// Call 1: exact health check -> must emit 0 Info notices.
	uHealth, _ := url.Parse("http://api.local/health")
	inHealth := &req{method: nethttp.MethodGet, url: uHealth, header: nethttp.Header{"Host": {"api.local"}}}
	if ok, stub, _, err := h.match(context.Background(), inHealth, db, nil, nil, nil, true, false, false, true, true); err != nil || !ok || stub == nil {
		t.Fatalf("exact outside-test call failed: ok=%v stub=%v err=%v", ok, stub, err)
	}
	if got := countInfo(); got != 0 {
		t.Fatalf("exact outside-test serve must emit 0 Info notices, got %d", got)
	}

	// Call 2: drifted startup UUID -> MUST emit the 1 Info notice (not hidden!).
	uRole, _ := url.Parse("http://api.local/v1/roles")
	inRole := &req{method: nethttp.MethodPost, url: uRole, header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}}, body: []byte(`{"role":"admin","id":"99999999-9999-4999-8999-999999999999"}`)}
	if ok, stub, _, err := h.match(context.Background(), inRole, db, nil, nil, nil, true, false, false, true, true); err != nil || !ok || stub == nil {
		t.Fatalf("drifted outside-test call 1 failed: ok=%v stub=%v err=%v", ok, stub, err)
	}
	if got := countInfo(); got != 1 {
		t.Fatalf("first non-exact outside-test serve must emit 1 Info notice, got %d", got)
	}

	// Call 3: second drifted startup UUID -> still 1 Info notice total.
	if ok, stub, _, err := h.match(context.Background(), inRole, db, nil, nil, nil, true, false, false, true, true); err != nil || !ok || stub == nil {
		t.Fatalf("drifted outside-test call 2 failed: ok=%v stub=%v err=%v", ok, stub, err)
	}
	if got := countInfo(); got != 1 {
		t.Fatalf("second non-exact outside-test serve must keep Info count=1, got %d", got)
	}

	// Call 4 (fresh set): call served ONLY via released-only flaky header noise
	// (x-amz-content-sha256 absent live) MUST emit the 1-per-set Info notice.
	core2, logs2 := observer.New(zap.DebugLevel)
	h2 := &HTTP{Logger: zap.New(core2)}
	awsMock := makeHTTPUnitMock("startup-aws", nethttp.MethodPut, "http://s3.local/bucket/obj",
		map[string]string{"Host": "s3.local", "X-Amz-Content-Sha256": "UNSIGNED-PAYLOAD"}, "abc", models.LifetimeSession, t0)
	awsMock.TestModeInfo.Consume = models.ConsumeReuse
	db2 := &outsideTestMockDb{
		mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{awsMock}},
		testName:   "",
		loginPairs: models.NewHeaderPreferencePairs(),
	}
	relNoise := requestNoiseForMode(zap.NewNop(), models.OutgoingOptions{}, false)
	uAWS, _ := url.Parse("http://s3.local/bucket/obj")
	inAWS := &req{method: nethttp.MethodPut, url: uAWS, header: nethttp.Header{"Host": {"s3.local"}}, body: []byte("abc"), headerValueOnly: relNoise.HeaderValueOnly}
	if ok, stub, _, err := h2.match(context.Background(), inAWS, db2, relNoise.Header, nil, nil, true, false, false, true, true); err != nil || !ok || stub == nil {
		t.Fatalf("outside-test released flaky-header call failed: ok=%v stub=%v err=%v", ok, stub, err)
	}
	info2 := 0
	for _, e := range logs2.All() {
		if e.Level == zap.InfoLevel && e.Message == "http: call outside every test answered by released selection" {
			info2++
		}
	}
	if info2 != 1 {
		t.Fatalf("outside-test call served only via released flaky-header noise must emit 1 Info notice, got %d", info2)
	}
}

// TestStrictHTTP_CancelBeforeClaimDoesNotConsume pins canceled context
// non-consumption across EVERY HTTP consume door (claim, serveVariables,
// claimLearned, and consumeWith): a canceled ctx never consumes a recording.
func TestStrictHTTP_CancelBeforeClaimDoesNotConsume(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	m := makeHTTPUnitMock("pt-cancel", nethttp.MethodPost, "http://api.local/v1/pay",
		map[string]string{"Host": "api.local"}, `{"amt":10}`, models.LifetimePerTest, t0)
	db := &keepRepeatDb{mockMemDb: &mockMemDb{updateUnFilteredReturn: true}, perTest: []*models.Mock{m}}
	h := &HTTP{Logger: zap.NewNop()}

	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if served, claimed, err := h.claim(cctx, m, db, nil, nil); !errors.Is(err, context.Canceled) || claimed || served != nil {
		t.Fatalf("canceled claim = (%v, %v, %v), want (nil, false, context.Canceled)", served, claimed, err)
	}
	if served, prob, retry, err := h.serveVariables(cctx, &varHit{mock: m}, db, nil); !errors.Is(err, context.Canceled) || served != nil || prob != nil || retry {
		t.Fatalf("canceled serveVariables = (%v, %v, %v, %v), want context.Canceled", served, prob, retry, err)
	}
	if served, claimed, why, err := h.claimLearned(cctx, m, db, pairing{}, nil, nil); !errors.Is(err, context.Canceled) || claimed || served != nil || why != "" {
		t.Fatalf("canceled claimLearned = (%v, %v, %q, %v), want context.Canceled", served, claimed, why, err)
	}
	if h.consumeWith(cctx, m, db, func(*models.MockSpec) {}) {
		t.Fatal("canceled consumeWith must return false")
	}
	if len(db.perTest) != 1 || db.perTest[0].Name != "pt-cancel" {
		t.Fatalf("canceled consume doors must NOT consume per-test mock; remaining=%d", len(db.perTest))
	}
}

// TestStrictHTTP_SharedTraceHeadersNeverRefuse pins shared trace header handling:
// all six distributed tracer header families (Jaeger uber-trace-id, Elastic
// APM elastic-apm-traceparent, Datadog x-datadog-*, GCP x-cloud-trace-context,
// AWS X-Ray x-amzn-trace-id, Zipkin b3) live in shared models.FlakyHeaders and
// never cause a refusal on changed values or absence.
func TestStrictHTTP_SharedTraceHeadersNeverRefuse(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	noise := NewRequestNoise(zap.NewNop(), models.OutgoingOptions{})
	h := &HTTP{Logger: zap.NewNop()}
	u, _ := url.Parse("http://api.local/v1/traced")

	traceHeaders := map[string]string{
		"Host":                    "api.local",
		"Uber-Trace-Id":           "1111:2222:0:1",
		"Elastic-Apm-Traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		"X-Datadog-Trace-Id":      "123456789",
		"X-Datadog-Parent-Id":     "987654321",
		"X-Datadog-Tags":          "_dd.p.dm=-1",
		"X-Cloud-Trace-Context":   "105445aa7843bc8bf206b120001000/1;o=1",
		"X-Amzn-Trace-Id":         "Root=1-5759e988-bd862e3fe1be46a994272793",
		"B3":                      "80f198ee56343ba864fe8b2a57d3eff7-e457b5a2e4d86bd1-1",
	}
	m := makeHTTPUnitMock("traced-1", nethttp.MethodGet, "http://api.local/v1/traced", traceHeaders, "", models.LifetimeSession, t0)
	m.TestModeInfo.Consume = models.ConsumeReuse
	db := &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{m}}

	// (a) Every trace header rotated to a fresh value -> SERVED.
	rotated := nethttp.Header{
		"Host":                    {"api.local"},
		"Uber-Trace-Id":           {"aaaa:bbbb:0:1"},
		"Elastic-Apm-Traceparent": {"00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-bbbbbbbbbbbbbbbb-01"},
		"X-Datadog-Trace-Id":      {"555555555"},
		"X-Datadog-Parent-Id":     {"666666666"},
		"X-Datadog-Tags":          {"_dd.p.dm=-0"},
		"X-Cloud-Trace-Context":   {"999999aa7843bc8bf206b120001000/2;o=1"},
		"X-Amzn-Trace-Id":         {"Root=1-9999e988-bd862e3fe1be46a994272793"},
		"B3":                      {"ffffffffffffffffffffffffffffffff-1111111111111111-1"},
	}
	inRot := &req{method: nethttp.MethodGet, url: u, header: rotated, headerValueOnly: noise.HeaderValueOnly}
	if ok, stub, _, err := h.match(context.Background(), inRot, db, noise.Header, nil, nil, false, false, false, true, false); err != nil || !ok || stub == nil {
		t.Fatalf("rotated shared trace headers must match; got ok=%v stub=%v err=%v", ok, stub, err)
	}

	// (b) All trace headers omitted live -> SERVED.
	inAbsent := &req{method: nethttp.MethodGet, url: u, header: nethttp.Header{"Host": {"api.local"}}, headerValueOnly: noise.HeaderValueOnly}
	if ok, stub, _, err := h.match(context.Background(), inAbsent, db, noise.Header, nil, nil, false, false, false, true, false); err != nil || !ok || stub == nil {
		t.Fatalf("absent shared trace headers must match; got ok=%v stub=%v err=%v", ok, stub, err)
	}
}

// TestStrictHTTP_Speed200And2000LookAlikes pins 200 and 2000 look-alike speed bounds:
// realistic nested JSON bodies ("variables", "filter") across 200 and 2,000
// look-alike recordings match cleanly and fast via the body-print sieve,
// filing/decoding each bucket at most once and visiting 1 candidate per call.
func TestStrictHTTP_Speed200And2000LookAlikes(t *testing.T) {
	verifyOff(t)
	t0 := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	u, _ := url.Parse("http://graphql.local/v1/query")
	mkLive := func(idx int) *req {
		// Reordered JSON keys inside nested variables/filter to exercise structural bodyPrint.
		liveBody := []byte(fmt.Sprintf(`{"variables":{"filter":{"tags":["a","b","item-%d"],"region":"us-east-1","status":"open"},"page":%d,"tenant":"t-%d"},"operationName":"ListOrders"}`, idx, idx%50, idx))
		return &req{method: nethttp.MethodPost, url: u, header: nethttp.Header{"Host": {"graphql.local"}, "Content-Type": {"application/json"}}, body: liveBody}
	}
	for _, n := range []int{200, 2000} {
		mocks := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			body := fmt.Sprintf(`{"operationName":"ListOrders","variables":{"tenant":"t-%d","page":%d,"filter":{"status":"open","region":"us-east-1","tags":["a","b","item-%d"]}}}`, i, i%50, i)
			m := makeHTTPUnitMock(fmt.Sprintf("gql-%d", i), nethttp.MethodPost, "http://graphql.local/v1/query",
				map[string]string{"Host": "graphql.local", "Content-Type": "application/json"},
				body, models.LifetimePerTest, t0.Add(time.Duration(i)*time.Millisecond))
			mocks[i] = m
		}
		db := newOwnGenDb(mocks, nil)
		h := &HTTP{Logger: zap.NewNop()}

		beforeFilings := strictBodyFilings.Load()
		// Two warmup calls: bodyFilings files a bucket on its 2nd call so single-call
		// endpoints pay zero filing overhead.
		for w := 0; w < 2; w++ {
			if ok, stub, _, err := h.matchOf(context.Background(), mkLive(w), db, db, nil, nil, nil, false, false, false, true, false); err != nil || !ok || stub == nil || stub.Name != fmt.Sprintf("gql-%d", w) {
				t.Fatalf("n=%d warmup %d failed: ok=%v stub=%v err=%v", n, w, ok, stub, err)
			}
		}
		filings := strictBodyFilings.Load() - beforeFilings
		if filings != 1 {
			t.Fatalf("n=%d: expected exactly 1 body bucket filing, got %d", n, filings)
		}
		checkIdx := n / 2
		visits := strictVisitsOf(func() {
			if ok, stub, _, err := h.matchOf(context.Background(), mkLive(checkIdx), db, db, nil, nil, nil, false, false, false, true, false); err != nil || !ok || stub == nil || stub.Name != fmt.Sprintf("gql-%d", checkIdx) {
				t.Fatalf("n=%d visit-check failed: ok=%v stub=%v err=%v", n, ok, stub, err)
			}
		})
		if visits != 1 {
			t.Fatalf("n=%d: expected 1 candidate visit via bodyPrint sieve, got %d", n, visits)
		}

		// Steady-state measurement over 50 distinct look-alike calls.
		const iters = 50
		start := time.Now()
		for i := 0; i < iters; i++ {
			idx := 2 + i
			ok, stub, _, err := h.matchOf(context.Background(), mkLive(idx), db, db, nil, nil, nil, false, false, false, true, false)
			if err != nil || !ok || stub == nil || stub.Name != fmt.Sprintf("gql-%d", idx) {
				t.Fatalf("n=%d iter=%d failed: ok=%v stub=%v err=%v", n, i, ok, stub, err)
			}
		}
		perCall := time.Since(start) / iters
		if gotFilings := strictBodyFilings.Load() - beforeFilings; gotFilings != 1 {
			t.Fatalf("n=%d: bucket re-filed during steady-state calls (%d filings)", n, gotFilings)
		}
		t.Logf("LOOKALIKE_SPEED n=%d per_call=%s filings=%d visits=%d", n, perCall, filings, visits)
	}
}

// TestStrictHTTP_MockNoiseStrictInsideAndOutsideTest pins mockNoiseStrict inside and outside tests:
// mockNoiseStrict (--mock-noise-strict) keeps the exact v3.13.23 effect both
// outside a test (released selection respects schemaNoiseStrict=true vs false)
// and inside a test (strict exact comparison refuses unmarked drift and accepts
// learned/configured noise under both settings).
func TestStrictHTTP_MockNoiseStrictInsideAndOutsideTest(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	u, _ := url.Parse("http://api.local/v1/orders")
	h := &HTTP{Logger: zap.NewNop()}
	mkRec := func() *models.Mock {
		m := makeHTTPUnitMock("ord-1", nethttp.MethodPost, "http://api.local/v1/orders",
			map[string]string{"Host": "api.local", "Content-Type": "application/json"},
			`{"item":"book","qty":1}`, models.LifetimeSession, t0)
		m.TestModeInfo.Consume = models.ConsumeReuse
		return m
	}
	driftedIn := &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}},
		body:   []byte(`{"item":"book","qty":99}`),
	}

	// Outside a test: schemaNoiseStrict=false allows schema-matched drift as in v3.13.23;
	// schemaNoiseStrict=true refuses unmarked drift as in v3.13.23.
	outDbLenient := &outsideTestMockDb{
		mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{mkRec()}},
		testName:   "",
		loginPairs: models.NewHeaderPreferencePairs(),
	}
	if ok, stub, _, err := h.match(context.Background(), driftedIn, outDbLenient, nil, nil, nil, false, false, false, true, false); err != nil || !ok || stub == nil {
		t.Fatalf("outside-test schemaNoiseStrict=false must answer as in v3.13.23: ok=%v stub=%v err=%v", ok, stub, err)
	}
	outDbStrict := &outsideTestMockDb{
		mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{mkRec()}},
		testName:   "",
		loginPairs: models.NewHeaderPreferencePairs(),
	}
	if ok, stub, _, err := h.match(context.Background(), driftedIn, outDbStrict, nil, nil, nil, false, false, true, true, false); err != nil || ok || stub != nil {
		t.Fatalf("outside-test schemaNoiseStrict=true must refuse unmarked drift as in v3.13.23: ok=%v stub=%v err=%v", ok, stub, err)
	}

	// Inside a test: unmarked drift is refused under both schemaNoiseStrict=false and true;
	// configured userBodyNoise is excused under both.
	for _, strictOpt := range []bool{false, true} {
		inDb := &outsideTestMockDb{
			mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{mkRec()}},
			testName:   "test-1",
			loginPairs: models.NewHeaderPreferencePairs(),
		}
		if ok, stub, _, err := h.match(context.Background(), driftedIn, inDb, nil, nil, nil, false, false, strictOpt, true, false); err != nil || ok || stub != nil {
			t.Fatalf("in-test schemaNoiseStrict=%v must refuse unmarked drift: ok=%v stub=%v err=%v", strictOpt, ok, stub, err)
		}
		if ok, stub, _, err := h.match(context.Background(), driftedIn, inDb, nil, map[string][]string{"qty": {}}, nil, false, false, strictOpt, true, false); err != nil || !ok || stub == nil {
			t.Fatalf("in-test schemaNoiseStrict=%v must accept configured body noise: ok=%v stub=%v err=%v", strictOpt, ok, stub, err)
		}
	}
}

type exactMatchingMockReplayDb struct {
	*mockMemDb
	armed bool
}

func (d *exactMatchingMockReplayDb) ExactMatchingArmed() bool { return d.armed }

var _ integrations.ExactMatchingReader = (*exactMatchingMockReplayDb)(nil)

// TestStrictHTTP_MockReplayExactMatchingArmed pins mock replay exact matching armed behavior:
// keploy mock replay without SDK (ExactMatchingArmed=true, no exact view)
// refuses 1-byte drift naming the differing field, while serving exact calls
// and calls with declared changing noise; with SDK (SequenceView Test==""),
// calls outside every test still use released selection.
func TestStrictHTTP_MockReplayExactMatchingArmed(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	u, _ := url.Parse("http://api.local/v1/items")
	h := &HTTP{Logger: zap.NewNop()}
	rec := makeHTTPUnitMock("mr-1", nethttp.MethodPost, "http://api.local/v1/items",
		map[string]string{"Host": "api.local", "Content-Type": "application/json"},
		`{"sku":"ABC","count":1}`, models.LifetimeSession, t0)
	rec.TestModeInfo.Consume = models.ConsumeReuse

	// (a) Mock replay WITHOUT SDK: ExactMatchingArmed=true, no SequenceView.
	mrDb := &exactMatchingMockReplayDb{
		mockMemDb: &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{rec}},
		armed:     true,
	}
	if !exactMatchingFor(mrDb) {
		t.Fatalf("exactMatchingFor must be true when ExactMatchingArmed() is true without an outside-test view")
	}
	driftedIn := &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}},
		body:   []byte(`{"sku":"ABC","count":2}`),
	}
	ok, stub, diag, err := h.match(context.Background(), driftedIn, mrDb, nil, nil, nil, false, false, false, true, false)
	if err != nil || ok || stub != nil || diag == nil {
		t.Fatalf("1-byte drift in mock replay without SDK must be refused with diag: ok=%v stub=%v diag=%v err=%v", ok, stub, diag, err)
	}
	if !hasField(differs(diag), "body.count") {
		t.Fatalf("mock replay refusal must name differing field body.count; got %v", differs(diag))
	}
	// Configured changing value (keploy.yml noise) is accepted.
	if ok, stub, _, err := h.match(context.Background(), driftedIn, mrDb, nil, map[string][]string{"count": {}}, nil, false, false, false, true, false); err != nil || !ok || stub == nil {
		t.Fatalf("mock replay with declared changing field must serve: ok=%v stub=%v err=%v", ok, stub, err)
	}

	// (b) Mock replay WITH SDK: outside test (SequenceView Test=="") uses released selection in default mode.
	t.Run("sdk_outside_test", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		sdkOutDb := &outsideTestMockDb{
			mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{rec}},
			testName:   "",
			loginPairs: models.NewHeaderPreferencePairs(),
		}
		if exactMatchingFor(sdkOutDb) {
			t.Fatalf("exactMatchingFor must be false outside a test when SDK view is installed")
		}
		if ok, stub, _, err := h.match(context.Background(), driftedIn, sdkOutDb, nil, nil, nil, false, false, false, true, false); err != nil || !ok || stub == nil {
			t.Fatalf("mock replay with SDK outside test must answer via released selection: ok=%v stub=%v err=%v", ok, stub, err)
		}
	})

	// (c) Released CLI (SetExactMatching(false)): ExactMatchingArmed=false must relax to released selection in every mode.
	t.Run("released_cli_disarmed", func(t *testing.T) {
		disarmedDb := &exactMatchingMockReplayDb{
			mockMemDb: &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{rec}},
			armed:     false,
		}
		if exactMatchingFor(disarmedDb) {
			t.Fatalf("exactMatchingFor must be false when ExactMatchingArmed() is false (released CLI)")
		}
		if ok, stub, _, err := h.match(context.Background(), driftedIn, disarmedDb, nil, nil, nil, false, false, false, true, false); err != nil || !ok || stub == nil {
			t.Fatalf("disarmed store (SetExactMatching(false)) must answer via released selection: ok=%v stub=%v err=%v", ok, stub, err)
		}
	})

	// (d) Call after a PII-masked answer: ExactMatchingSuppressed=true must relax to released selection even when ExactMatchingArmed=true.
	supDb := &piiSuppressedMockDb{
		exactMatchingMockReplayDb: &exactMatchingMockReplayDb{
			mockMemDb: &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{rec}},
			armed:     true,
		},
		suppressed: true,
	}
	if exactMatchingFor(supDb) {
		t.Fatalf("exactMatchingFor must be false when ExactMatchingSuppressed() is true (after PII-masked answer)")
	}
	if ok, stub, _, err := h.match(context.Background(), driftedIn, supDb, nil, nil, nil, false, false, false, true, false); err != nil || !ok || stub == nil {
		t.Fatalf("PII-suppressed store must answer via released selection: ok=%v stub=%v err=%v", ok, stub, err)
	}
}

type piiSuppressedMockDb struct {
	*exactMatchingMockReplayDb
	suppressed bool
}

func (d *piiSuppressedMockDb) ExactMatchingSuppressed() bool { return d.suppressed }

// TestStrictHTTP_SingleExactDecisionForMismatchReport pins that under default
// strict mode, buildHTTPMismatchReportOf derives ONE exact decision from
// exactMatchingFor(db) and uses it for asRecordedForDiff, schemaTypeDiffs,
// ClosestOnAnotherRoute, and withRoutePlacesFor (exact inside a test, released
// outside a test).
func TestStrictHTTP_SingleExactDecisionForMismatchReport(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	h := &HTTP{Logger: zap.NewNop()}

	// (a) Variable-bearing closest mock with path variable + body diff:
	// inside a test (exact==true), asRecordedForDiff masks the variable place
	// so body.id is NOT reported as a diff and withRoutePlacesFor populates
	// VariablePlaces = ["url.path[1]"].
	recVar := makeHTTPUnitMock("var-1", nethttp.MethodPost, "http://api.local/orders/rec-id-1",
		map[string]string{"Host": "api.local", "Content-Type": "application/json"},
		`{"id":"rec-id-1","qty":1}`, models.LifetimeSession, t0)
	recVar.Spec.Variables = models.MockVariables{
		"orderId": {Recorded: "rec-id-1", Use: []string{"url.path[1]", "body.id"}},
	}
	inTestDb := &outsideTestMockDb{
		mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{recVar}},
		testName:   "test-1",
		loginPairs: models.NewHeaderPreferencePairs(),
	}
	liveReqIn := &nethttp.Request{
		Method: nethttp.MethodPost,
		URL:    &url.URL{Path: "/orders/live-id-9"},
		Host:   "api.local",
		Header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}},
	}
	repIn := h.buildHTTPMismatchReportRouted(context.Background(), liveReqIn, []byte(`{"id":"live-id-9","qty":2}`), inTestDb, []*models.Mock{recVar}, nil, nil, nil, true, nil)
	if !slices.Contains(repIn.VariablePlaces, "url.path[1]") {
		t.Fatalf("inside test (exact=true) must populate VariablePlaces; got %v", repIn.VariablePlaces)
	}
	for _, fd := range repIn.FieldDiffs {
		if fd.Path == "body.id" {
			t.Fatalf("inside test (exact=true) asRecordedForDiff must not report variable place body.id as a diff; FieldDiffs=%+v", repIn.FieldDiffs)
		}
	}

	// (b) Numeric path segment difference (/items/100 vs /items/200) with
	// autoURLDynamic=true: inside a test (exact=true), ClosestOnAnotherRoute
	// MUST be true (exact does not relax numeric segments); outside a test
	// (OutsideTestView=true, exact=false), ClosestOnAnotherRoute MUST be false
	// (matching released autoURLDynamic) and VariablePlaces stays empty.
	recNum := makeHTTPUnitMock("num-1", nethttp.MethodGet, "http://api.local/items/100",
		map[string]string{"Host": "api.local"}, "", models.LifetimeSession, t0)
	recNum.Spec.Variables = models.MockVariables{
		"itemId": {Recorded: "100", Use: []string{"url.path[1]"}},
	}
	liveNumReq := &nethttp.Request{
		Method: nethttp.MethodGet,
		URL:    &url.URL{Path: "/items/200"},
		Host:   "api.local",
		Header: nethttp.Header{"Host": {"api.local"}},
	}
	repNumIn := h.buildHTTPMismatchReportRouted(context.Background(), liveNumReq, nil, inTestDb, []*models.Mock{recNum}, nil, nil, nil, true, nil)
	if !repNumIn.ClosestOnAnotherRoute {
		t.Fatalf("inside test (exact=true) numeric path drift /items/100 -> /items/200 must set ClosestOnAnotherRoute=true")
	}
	outTestDb := &outsideTestMockDb{
		mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{recNum}},
		testName:   "",
		loginPairs: models.NewHeaderPreferencePairs(),
	}
	repNumOut := h.buildHTTPMismatchReportRouted(context.Background(), liveNumReq, nil, outTestDb, []*models.Mock{recNum}, nil, nil, nil, true, nil)
	if repNumOut.ClosestOnAnotherRoute {
		t.Fatalf("outside test (exact=false) numeric path /items/100 -> /items/200 with autoURLDynamic=true must set ClosestOnAnotherRoute=false")
	}
	if len(repNumOut.VariablePlaces) != 0 {
		t.Fatalf("outside test (exact=false) must not attach VariablePlaces; got %v", repNumOut.VariablePlaces)
	}
}

// TestStrictHTTP_SingleDecisionPinnedAcrossMidCallViewFlip pins that once
// exactForCall is pinned on ctx at call start (withExactMatching), a live
// store whose SequenceView flips mid-call (outside->in-test or in-test->outside)
// NEVER flips matchCascade, SchemaMatch, or buildHTTPMismatchReportOf.
// Also pins multipart/related learn-path parity.
func TestStrictHTTP_SingleDecisionPinnedAcrossMidCallViewFlip(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	u, _ := url.Parse("http://api.local/v1/items/100")
	h := &HTTP{Logger: zap.NewNop()}
	rec := makeHTTPUnitMock("m-1", nethttp.MethodPost, "http://api.local/v1/items/100",
		map[string]string{"Host": "api.local", "Content-Type": "application/json"},
		`{"qty":1}`, models.LifetimeSession, t0)
	rec.TestModeInfo.Consume = models.ConsumeReuse
	rec.Spec.Variables = models.MockVariables{"itemId": {Recorded: "100", Use: []string{"url.path[2]"}}}

	driftedIn := &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}},
		body:   []byte(`{"qty":99}`),
	}

	// (a) Call pinned outside-test (exact=false), while store view already flipped to test-1:
	// must STAY released (answering drifted body + autoURLDynamic ClosestOnAnotherRoute=false).
	flippedInDb := &outsideTestMockDb{
		mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{rec}},
		testName:   "test-1",
		loginPairs: models.NewHeaderPreferencePairs(),
	}
	outCtx := withExactMatching(context.Background(), false)
	if ok, stub, _, err := h.match(outCtx, driftedIn, flippedInDb, nil, nil, nil, true, false, false, true, false); err != nil || !ok || stub == nil {
		t.Fatalf("pinned exact=false must stay released even if store view flipped to test-1: ok=%v stub=%v err=%v", ok, stub, err)
	}
	liveNumReq := &nethttp.Request{
		Method: nethttp.MethodPost,
		URL:    &url.URL{Path: "/v1/items/200"},
		Host:   "api.local",
		Header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}},
	}
	repOut := h.buildHTTPMismatchReportRouted(outCtx, liveNumReq, []byte(`{"qty":99}`), flippedInDb, []*models.Mock{rec}, nil, nil, nil, true, nil)
	if repOut.ClosestOnAnotherRoute || len(repOut.VariablePlaces) != 0 {
		t.Fatalf("pinned exact=false mismatch report must stay released; ClosestOnAnotherRoute=%v VariablePlaces=%v", repOut.ClosestOnAnotherRoute, repOut.VariablePlaces)
	}

	// (b) Call pinned in-test (exact=true), while store view already flipped to pool (Test==""):
	// must STAY strict (refusing drifted body + strict ClosestOnAnotherRoute=true + VariablePlaces).
	flippedOutDb := &outsideTestMockDb{
		mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, mocks: []*models.Mock{rec}},
		testName:   "",
		loginPairs: models.NewHeaderPreferencePairs(),
	}
	inCtx := withExactMatching(context.Background(), true)
	if ok, stub, _, err := h.match(inCtx, driftedIn, flippedOutDb, nil, nil, nil, true, false, false, true, false); err != nil || ok || stub != nil {
		t.Fatalf("pinned exact=true must stay strict even if store view flipped to pool: ok=%v stub=%v err=%v", ok, stub, err)
	}
	repIn := h.buildHTTPMismatchReportRouted(inCtx, liveNumReq, []byte(`{"qty":99}`), flippedOutDb, []*models.Mock{rec}, nil, nil, nil, true, nil)
	if !repIn.ClosestOnAnotherRoute || !slices.Contains(repIn.VariablePlaces, "url.path[2]") {
		t.Fatalf("pinned exact=true mismatch report must stay strict; ClosestOnAnotherRoute=%v VariablePlaces=%v", repIn.ClosestOnAnotherRoute, repIn.VariablePlaces)
	}

	// (c) Multipart/related learn-path parity: skip raw-boundary plain/live prints.
	mpMock := makeHTTPUnitMock("mp-rel", nethttp.MethodPost, "http://api.local/upload",
		map[string]string{"Host": "api.local", "Content-Type": "multipart/related; boundary=B1"},
		"--B1\r\nContent-Type: application/json\r\n\r\n{\"a\":1}\r\n--B1--\r\n", models.LifetimePerTest, t0)
	rp := recordedParts(mpMock)
	var ln learnNoise
	if _, ok := learnPlainPrint(mpMock, rp, ln); ok {
		t.Fatal("learnPlainPrint must return ok=false for multipart/related so boundary bytes are not hashed")
	}
	if _, ok := ln.learnLivePrint(rp); ok {
		t.Fatal("learnLivePrint must return ok=false for multipart/related so boundary bytes are not hashed")
	}
}

// TestStrictHTTP_OutsideTestPoolAheadExactOnlyNeverStolen pins outside-test ahead-recording exact-only isolation:
// between tests when OutsideTestPool separates pool from the next test's
// in-flight ("ahead") recordings, a non-equal background call on the same
// route NEVER consumes ahead and is answered from pool via released selection,
// while an exact-equal call to ahead IS answered by ahead with zero Info notice.
func TestStrictHTTP_OutsideTestPoolAheadExactOnlyNeverStolen(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	u, _ := url.Parse("http://api.local/v1/orders")

	aheadMock := makeHTTPUnitMock("ahead-next-1", nethttp.MethodPost, "http://api.local/v1/orders",
		map[string]string{"Host": "api.local", "Content-Type": "application/json"},
		`{"sku":"NEXT-EXACT","qty":7}`, models.LifetimePerTest, t0.Add(time.Second))
	poolMock := makeHTTPUnitMock("pool-bg-1", nethttp.MethodPost, "http://api.local/v1/orders",
		map[string]string{"Host": "api.local", "Content-Type": "application/json"},
		`{"sku":"BG-POLL","qty":1}`, models.LifetimeSession, t0)
	poolMock.TestModeInfo.Consume = models.ConsumeReuse

	core, logs := observer.New(zap.DebugLevel)
	h := &HTTP{Logger: zap.New(core)}
	db := &outsideConsumeMockDb{
		mockMemDb:  &mockMemDb{updateUnFilteredReturn: true},
		session:    []*models.Mock{poolMock},
		ahead:      []*models.Mock{aheadMock},
		testName:   "",
		loginPairs: models.NewHeaderPreferencePairs(),
	}

	// (a) Non-equal background call on the same route/schema -> must answer
	// from pool-bg-1 via released selection and NEVER consume ahead-next-1.
	bgDrift := &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}},
		body:   []byte(`{"sku":"BG-POLL","qty":2}`),
	}
	if ok, stub, _, err := h.match(context.Background(), bgDrift, db, nil, nil, nil, true, false, false, true, true); err != nil || !ok || stub == nil || stub.Name != "pool-bg-1" {
		t.Fatalf("non-equal outside-test call must answer from pool-bg-1, got ok=%v stub=%v err=%v", ok, stub, err)
	}
	if len(db.ahead) != 1 || db.ahead[0].Name != "ahead-next-1" {
		t.Fatalf("non-equal outside-test call must NEVER consume ahead-next-1; remaining=%d", len(db.ahead))
	}

	// (b) Exact-equal call to ahead-next-1 -> answered by ahead-next-1 directly
	// without emitting any additional outside-test Info notice.
	infoBefore := 0
	for _, e := range logs.All() {
		if e.Level == zap.InfoLevel && e.Message == "http: call outside every test answered by released selection" {
			infoBefore++
		}
	}
	exactAhead := &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{"Host": {"api.local"}, "Content-Type": {"application/json"}},
		body:   []byte(`{"sku":"NEXT-EXACT","qty":7}`),
	}
	if ok, stub, _, err := h.match(context.Background(), exactAhead, db, nil, nil, nil, true, false, false, true, true); err != nil || !ok || stub == nil || stub.Name != "ahead-next-1" {
		t.Fatalf("exact-equal call to ahead must answer with ahead-next-1, got ok=%v stub=%v err=%v", ok, stub, err)
	}
	if len(db.ahead) != 0 {
		t.Fatalf("exact-equal call must consume ahead-next-1; remaining=%d", len(db.ahead))
	}
	infoAfter := 0
	for _, e := range logs.All() {
		if e.Level == zap.InfoLevel && e.Message == "http: call outside every test answered by released selection" {
			infoAfter++
		}
	}
	if infoAfter != infoBefore {
		t.Fatalf("exact ahead answer must not emit an outside-test Info notice: before=%d after=%d", infoBefore, infoAfter)
	}

	// (c) Login-header separation on ahead: if otPool has
	// Authorization: Bearer bg-token and otAhead has Authorization: Bearer
	// next-user-token on the exact same route, a bg-token call MUST answer
	// from otPool, leave otAhead untouched, and NOT poison HeaderPreferencePairs.
	uMe, _ := url.Parse("http://api.local/v1/me")
	aheadAuth := makeHTTPUnitMock("ahead-auth-1", nethttp.MethodGet, "http://api.local/v1/me",
		map[string]string{"Host": "api.local", "Authorization": "Bearer next-user-token"}, "", models.LifetimePerTest, t0.Add(2*time.Second))
	poolAuth := makeHTTPUnitMock("pool-auth-1", nethttp.MethodGet, "http://api.local/v1/me",
		map[string]string{"Host": "api.local", "Authorization": "Bearer bg-token"}, "", models.LifetimeSession, t0)
	poolAuth.TestModeInfo.Consume = models.ConsumeReuse
	authPairs := models.NewHeaderPreferencePairs()
	dbAuth := &outsideConsumeMockDb{
		mockMemDb:  &mockMemDb{updateUnFilteredReturn: true},
		session:    []*models.Mock{poolAuth},
		ahead:      []*models.Mock{aheadAuth},
		testName:   "",
		loginPairs: authPairs,
	}
	bgAuthCall := &req{
		method: nethttp.MethodGet,
		url:    uMe,
		header: nethttp.Header{"Host": {"api.local"}, "Authorization": {"Bearer bg-token"}},
	}
	if ok, stub, _, err := h.match(context.Background(), bgAuthCall, dbAuth, nil, nil, nil, true, false, false, true, true); err != nil || !ok || stub == nil || stub.Name != "pool-auth-1" {
		t.Fatalf("bg-token call must answer from pool-auth-1 (not steal ahead-auth-1): ok=%v stub=%v err=%v", ok, stub, err)
	}
	if len(dbAuth.ahead) != 1 || dbAuth.ahead[0].Name != "ahead-auth-1" {
		t.Fatalf("bg-token call must NOT consume ahead-auth-1; remaining=%d", len(dbAuth.ahead))
	}
	if authPairs.IsRecordedTakenByOther("api.local", "authorization", "Bearer next-user-token", "Bearer different-token") {
		t.Fatal("bg-token call must NOT poison HeaderPreferencePairs with next-user-token")
	}
}

func TestStrictHTTP_MultipartRelatedRedactedAndNoisedWholeJSONPart(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")
	u, _ := url.Parse("http://upload.local/v1/files")
	h := &HTTP{Logger: zap.NewNop()}

	// Recorded multipart/related where the whole application/json part was
	// obfuscated to [REDACTED] (not valid JSON); live sends real JSON.
	recBody := "--b1\r\nContent-Type: application/json\r\nContent-ID: <meta>\r\n\r\n[REDACTED]\r\n--b1\r\nContent-Type: application/octet-stream\r\nContent-ID: <blob>\r\n\r\nPAYLOAD\r\n--b1--\r\n"
	liveBody := "--b2\r\nContent-Type: application/json\r\nContent-ID: <meta>\r\n\r\n{\"name\":\"doc\",\"size\":7}\r\n--b2\r\nContent-Type: application/octet-stream\r\nContent-ID: <blob>\r\n\r\nPAYLOAD\r\n--b2--\r\n"

	rec := makeHTTPUnitMock("mp-redacted-json", nethttp.MethodPost, "http://upload.local/v1/files",
		map[string]string{"Host": "upload.local", "Content-Type": "multipart/related; boundary=b1"},
		recBody, models.LifetimePerTest, time.Now())
	rec.Noise = []string{"[REDACTED]"}
	in := &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{"Host": {"upload.local"}, "Content-Type": {"multipart/related; boundary=b2"}},
		body:   []byte(liveBody),
	}
	n := h.newStrictNoiseFor(context.Background(), in, nil, nil, nil)
	if diffs := strictDiff(context.Background(), in, liveDestination(context.Background(), in), rec, n); len(diffs) != 0 {
		t.Fatalf("redacted whole application/json part in multipart/related must be excused, got diffs=%+v", diffs)
	}

	// Whole application/json part covered by body noise on <meta> (even when
	// recorded JSON is unparseable or changed) must be excused.
	recNoised := makeHTTPUnitMock("mp-noised-json", nethttp.MethodPost, "http://upload.local/v1/files",
		map[string]string{"Host": "upload.local", "Content-Type": "multipart/related; boundary=b1"},
		"--b1\r\nContent-Type: application/json\r\nContent-ID: <meta>\r\n\r\nnot-json-at-all\r\n--b1\r\nContent-Type: application/octet-stream\r\nContent-ID: <blob>\r\n\r\nPAYLOAD\r\n--b1--\r\n",
		models.LifetimePerTest, time.Now())
	nBody := h.newStrictNoiseFor(context.Background(), in, nil, map[string][]string{"<meta>": {}}, nil)
	if diffs := strictDiff(context.Background(), in, liveDestination(context.Background(), in), recNoised, nBody); len(diffs) != 0 {
		t.Fatalf("body-noised whole application/json part must be excused, got diffs=%+v", diffs)
	}

	// Negative control: without redaction or noise, unparseable/changed JSON
	// part must still be refused.
	if diffs := strictDiff(context.Background(), in, liveDestination(context.Background(), in), recNoised, n); len(diffs) == 0 {
		t.Fatal("unredacted, unnoised changed JSON part must still be refused")
	}
}

func TestStrictHTTP_OnceChainUnboundLoginHeaderFallsThroughToPoolExact(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")
	u, _ := url.Parse("http://api.local/v1/profile")
	t0 := time.Date(2026, 12, 24, 9, 55, 0, 0, time.UTC)

	alice2 := makeHTTPUnitMock("alice-2", nethttp.MethodGet, "http://api.local/v1/profile",
		map[string]string{"Host": "api.local", "Authorization": "Bearer rec-alice"}, "", models.LifetimePerTest, t0)
	bob2 := makeHTTPUnitMock("bob-2", nethttp.MethodGet, "http://api.local/v1/profile",
		map[string]string{"Host": "api.local", "Authorization": "Bearer live-bob"}, "", models.LifetimePerTest, t0.Add(time.Second))

	pairs := models.NewHeaderPreferencePairs()
	db := &outsideConsumeMockDb{
		mockMemDb:  &mockMemDb{updateUnFilteredReturn: true},
		perTest:    []*models.Mock{alice2, bob2},
		testName:   "test-1",
		loginPairs: pairs,
	}
	h := &HTTP{Logger: zap.NewNop()}

	// Bob reuses a shared keep-alive connection whose once-chain points to
	// unbound alice-2. chainNext must fall through (not steal alice-2 and not
	// bind live-bob <-> rec-alice), letting full-pool matching serve exact bob-2.
	bobReq := &req{
		method: nethttp.MethodGet,
		url:    u,
		header: nethttp.Header{"Host": {"api.local"}, "Authorization": {"Bearer live-bob"}},
	}
	n := h.newStrictNoiseFor(context.Background(), bobReq, nil, nil, nil)
	gotChain, err := h.chainNext(context.Background(), bobReq, db, chainCall{next: "alice-2", series: "s1", call: "GET /v1/profile"}, n, func() bool { return true })
	if err != nil {
		t.Fatalf("chainNext returned unexpected error: %v", err)
	}
	if gotChain != nil {
		t.Fatalf("chainNext must fall through on unbound login header, got %s", gotChain.Name)
	}
	if pairs.IsRecordedTakenByOther("api.local", "authorization", "Bearer rec-alice", "Bearer another") {
		t.Fatal("chainNext fallthrough must roll back tentative login-header reservation")
	}
	if ok, stub, _, err := h.match(context.Background(), bobReq, db, nil, nil, nil, true, false, false, true, true); err != nil || !ok || stub == nil || stub.Name != "bob-2" {
		t.Fatalf("full-pool match must serve exact bob-2, got ok=%v stub=%v err=%v", ok, stub, err)
	}

	// Positive control: once live-alice-renewed <-> rec-alice IS already paired,
	// chainNext serves alice-2 cleanly.
	_, _ = pairs.RankHeaderCandidates("api.local", []models.HeaderRankCandidate{{
		OwnedByOpenTest: true,
		LoginDiffs: []models.HeaderLoginDiff{
			{Header: "authorization", Recorded: "Bearer rec-alice", Live: "Bearer live-alice-renewed"},
		},
	}})
	if !pairs.AllPaired("api.local", []models.HeaderLoginDiff{{Header: "authorization", Recorded: "Bearer rec-alice", Live: "Bearer live-alice-renewed"}}) {
		t.Fatal("expected initial Alice pairing to be established")
	}
	aliceRenewed := &req{
		method: nethttp.MethodGet,
		url:    u,
		header: nethttp.Header{"Host": {"api.local"}, "Authorization": {"Bearer live-alice-renewed"}},
	}
	gotAlice, err := h.chainNext(context.Background(), aliceRenewed, db, chainCall{next: "alice-2", series: "s1", call: "GET /v1/profile"}, n, func() bool { return true })
	if err != nil || gotAlice == nil || gotAlice.Name != "alice-2" {
		t.Fatalf("chainNext must serve alice-2 for already-paired Alice, got %v err=%v", gotAlice, err)
	}
}
