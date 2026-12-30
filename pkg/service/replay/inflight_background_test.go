package replay

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	genericInt "go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	httpInt "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// inFlightExactInstr extends realExactHTTPInstr with Ahead pool serving and a
// POST helper so end-to-end RunTestSet tests exercise the real shipped exact
// serving plan, real proxy.MockManager (Ahead + Concurrent + exactClaims), and
// real strict HTTP matcher.
type inFlightExactInstr struct {
	*realExactHTTPInstr
	onGapPool func(ctx context.Context, gapIdx int, ahead []string)
	gapCount  int
}

func newInFlightExactInstr(base *prInstr, serves bool) *inFlightExactInstr {
	return &inFlightExactInstr{
		realExactHTTPInstr: newRealExactHTTPInstr(base, serves),
	}
}

func (a *inFlightExactInstr) UpdateMockParams(ctx context.Context, p models.MockFilterParams) error {
	if ex := p.Exact; ex != nil && !ex.Stage && ex.Test == "" {
		a.mu.Lock()
		pool := append([]string(nil), a.poolNames...)
		a.gapCount++
		gapIdx := a.gapCount
		a.mu.Unlock()
		ahead := a.lookupMocks(ex.Ahead)
		trailing := a.lookupMocks(ex.Trailing)
		a.mm.ServeExactPoolWithTrailing(models.PoolKeyNone, pool, ahead, trailing)
		if err := a.prInstr.UpdateMockParams(ctx, p); err != nil {
			return err
		}
		if a.onGapPool != nil {
			a.onGapPool(ctx, gapIdx, append([]string(nil), ex.Ahead...))
		}
		return nil
	}
	return a.realExactHTTPInstr.UpdateMockParams(ctx, p)
}

func (a *inFlightExactInstr) callPOSTThroughStrictHTTP(ctx context.Context, host, path, reqBody string) (int, string, error) {
	clientConn, serverConn := net.Pipe()
	defer func() { _ = clientConn.Close() }()

	dst := &models.ConditionalDstCfg{Addr: host, Port: 18082}
	errCh := make(chan error, 1)
	go func() {
		defer func() { _ = serverConn.Close() }()
		errCh <- httpInt.New(zap.NewNop()).MockOutgoing(ctx, serverConn, dst, a.mm, models.OutgoingOptions{})
	}()

	_ = clientConn.SetDeadline(time.Now().Add(5 * time.Second))
	rawReq := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nUser-Agent: Go-http-client/1.1\r\nConnection: close\r\n\r\n%s", path, host, len(reqBody), reqBody)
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

func makeTimedPOSTMock(name, host, path, reqBody, respBody string, reqAt, resAt time.Time) *models.Mock {
	return makeTimedPOSTMockWithContentTypes(name, host, path, "application/json", reqBody, "application/json", respBody, reqAt, resAt)
}

func makeTimedPOSTMockWithContentTypes(name, host, path, reqCT, reqBody, respCT, respBody string, reqAt, resAt time.Time) *models.Mock {
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "HttpClient",
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
			},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("POST"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://" + host + path,
				Header: map[string]string{
					"Host":           host,
					"Content-Type":   reqCT,
					"Content-Length": fmt.Sprintf("%d", len(reqBody)),
				},
				Body: reqBody,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				ProtoMajor: 1,
				ProtoMinor: 1,
				Header: map[string]string{
					"Content-Type":   respCT,
					"Content-Length": fmt.Sprintf("%d", len(respBody)),
				},
				Body: respBody,
			},
			ReqTimestampMock: reqAt,
			ResTimestampMock: resAt,
		},
		TestModeInfo: models.TestModeInfo{
			IsFiltered: true,
			Lifetime:   models.LifetimePerTest,
		},
	}
	m.DeriveLifetime()
	return m
}

func runInFlightScenario(
	t *testing.T,
	proven string,
	cases []*models.TestCase,
	mocks []*models.Mock,
	mappingTests []models.MappedTestCase,
	mappingSource string,
	selected []string,
	onAppReq func(ctx context.Context, instr *inFlightExactInstr, path string) (int, string),
	onGapPool func(ctx context.Context, instr *inFlightExactInstr, gapIdx int, ahead []string),
) ([]models.TestResult, *inFlightExactInstr, *exactPlan) {
	t.Helper()
	t.Setenv(provenswitch.Env, proven)

	var instr *inFlightExactInstr
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code, body := onAppReq(r.Context(), instr, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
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

	h := newTmplHarness(t, &tmplConf{}, cases, func(c *config.Config) {
		if len(selected) > 0 {
			c.Test.SelectedTests = map[string][]string{"test-set-0": selected}
		}
	})
	h.r.mockDB = &prMockDB{filtered: mocks}
	if mappingTests != nil {
		h.r.mappingDB = &shMappingDB{
			prMappingDB: &prMappingDB{},
			mapping: &models.Mapping{
				TestSetID: "test-set-0",
				Source:    mappingSource,
				TestCases: mappingTests,
			},
		}
	}

	instr = newInFlightExactInstr(h.r.instrumentation.(*prInstr), true)
	instr.cases = cases
	if onGapPool != nil {
		instr.onGapPool = func(ctx context.Context, gapIdx int, ahead []string) {
			onGapPool(ctx, instr, gapIdx, ahead)
		}
	}
	h.r.instrumentation = instr
	h.r.hookImpl = &seenHooks{TestHooks: newHooks(prLogger(), h.r.config, instr, false)}

	h.run(t)
	var out []models.TestResult
	for _, tc := range cases {
		if len(selected) > 0 && !slices.Contains(selected, tc.Name) {
			continue
		}
		out = append(out, h.result(t, tc.Name))
	}
	return out, instr, h.r.exact
}

func TestInFlightBackgroundCalls_PrecedingAndOverlappedTests(t *testing.T) {
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }
	const upHost = "db.local"

	for _, proven := range []string{"", "1"} {
		modeName := "proven_default"
		if proven == "1" {
			modeName = "proven_1"
		}
		t.Run(modeName, func(t *testing.T) {
			t.Run("spans_replayed_in_preceding_test", func(t *testing.T) {
				t1 := recordedHTTPTestCase("test-1", "app.local", "/do-1", `{"ok":1}`, at(0), at(100))
				t2 := recordedHTTPTestCase("test-2", "app.local", "/do-2", `{"ok":2}`, at(200), at(300))
				t3 := recordedHTTPTestCase("test-3", "app.local", "/do-3", `{"ok":3}`, at(400), at(500))
				mOwn1 := makeTimedPOSTMock("own-1", upHost, "/own", `{"id":1}`, `{"own":1}`, at(20), at(40))
				mBg1 := makeTimedPOSTMock("bg-1", upHost, "/bg", `{"id":1}`, `{"bg":1}`, at(110), at(350)) // starts after t1, ends AFTER t2
				mOwn2 := makeTimedPOSTMock("own-2", upHost, "/own", `{"id":2}`, `{"own":2}`, at(220), at(240))
				mBg2 := makeTimedPOSTMock("bg-2", upHost, "/bg", `{"id":2}`, `{"bg":2}`, at(310), at(550)) // starts after t2, ends AFTER t3
				mOwn3 := makeTimedPOSTMock("own-3", upHost, "/own", `{"id":3}`, `{"own":3}`, at(420), at(440))

				fileMap := []models.MappedTestCase{
					{ID: "test-1", Mocks: []models.MockEntry{{Name: "own-1", Kind: "Http"}}},
					{ID: "test-2", Mocks: []models.MockEntry{{Name: "own-2", Kind: "Http"}}},
					{ID: "test-3", Mocks: []models.MockEntry{{Name: "own-3", Kind: "Http"}}},
				}

				var bg1Got, bg2Got string
				var bg1Err, bg2Err error
				results, _, _ := runInFlightScenario(
					t, proven,
					[]*models.TestCase{t1, t2, t3},
					[]*models.Mock{mOwn1, mBg1, mOwn2, mBg2, mOwn3},
					fileMap, models.MappingSourceKeployTest, nil,
					func(ctx context.Context, instr *inFlightExactInstr, path string) (int, string) {
						switch path {
						case "/do-1":
							_, _, _ = instr.callPOSTThroughStrictHTTP(ctx, upHost, "/own", `{"id":1}`)
							_, bg1Got, bg1Err = instr.callPOSTThroughStrictHTTP(ctx, upHost, "/bg", `{"id":1}`)
							return 200, `{"ok":1}`
						case "/do-2":
							_, _, _ = instr.callPOSTThroughStrictHTTP(ctx, upHost, "/own", `{"id":2}`)
							_, bg2Got, bg2Err = instr.callPOSTThroughStrictHTTP(ctx, upHost, "/bg", `{"id":2}`)
							return 200, `{"ok":2}`
						default:
							_, _, _ = instr.callPOSTThroughStrictHTTP(ctx, upHost, "/own", `{"id":3}`)
							return 200, `{"ok":3}`
						}
					},
					nil,
				)
				if bg1Err != nil || bg1Got != `{"bg":1}` {
					t.Fatalf("test-1 bg call: got (%q, %v), want (%q, nil)", bg1Got, bg1Err, `{"bg":1}`)
				}
				if bg2Err != nil || bg2Got != `{"bg":2}` {
					t.Fatalf("test-2 bg call: got (%q, %v), want (%q, nil)", bg2Got, bg2Err, `{"bg":2}`)
				}
				for _, res := range results {
					if res.Status != models.TestStatusPassed {
						t.Fatalf("test %s status = %v, want PASSED", res.TestCaseID, res.Status)
					}
				}
			})

			t.Run("ends_replayed_in_preceding_test", func(t *testing.T) {
				t1 := recordedHTTPTestCase("test-1", "app.local", "/do-1", `{"ok":1}`, at(0), at(100))
				t2 := recordedHTTPTestCase("test-2", "app.local", "/do-2", `{"ok":2}`, at(200), at(300))
				mOwn1 := makeTimedPOSTMock("own-1", upHost, "/own", `{"id":1}`, `{"own":1}`, at(20), at(40))
				mBg1 := makeTimedPOSTMock("bg-1", upHost, "/bg", `{"id":1}`, `{"bg":1}`, at(110), at(250)) // starts after t1, ends INSIDE t2
				mOwn2 := makeTimedPOSTMock("own-2", upHost, "/own", `{"id":2}`, `{"own":2}`, at(220), at(240))

				var bgGot string
				var bgErr error
				results, _, _ := runInFlightScenario(
					t, proven,
					[]*models.TestCase{t1, t2},
					[]*models.Mock{mOwn1, mBg1, mOwn2},
					nil, "", nil,
					func(ctx context.Context, instr *inFlightExactInstr, path string) (int, string) {
						if path == "/do-1" {
							_, _, _ = instr.callPOSTThroughStrictHTTP(ctx, upHost, "/own", `{"id":1}`)
							_, bgGot, bgErr = instr.callPOSTThroughStrictHTTP(ctx, upHost, "/bg", `{"id":1}`)
							return 200, `{"ok":1}`
						}
						_, _, _ = instr.callPOSTThroughStrictHTTP(ctx, upHost, "/own", `{"id":2}`)
						return 200, `{"ok":2}`
					},
					nil,
				)
				if bgErr != nil || bgGot != `{"bg":1}` {
					t.Fatalf("test-1 bg call: got (%q, %v), want (%q, nil)", bgGot, bgErr, `{"bg":1}`)
				}
				for _, res := range results {
					if res.Status != models.TestStatusPassed {
						t.Fatalf("test %s status = %v, want PASSED", res.TestCaseID, res.Status)
					}
				}
			})

			t.Run("overlapped_test_first_before_started_after", func(t *testing.T) {
				t1 := recordedHTTPTestCase("test-1", "app.local", "/do-1", `{"ok":1}`, at(0), at(100))
				t2 := recordedHTTPTestCase("test-2", "app.local", "/do-2", `{"ok":2}`, at(200), at(300))
				t3 := recordedHTTPTestCase("test-3", "app.local", "/do-3", `{"ok":3}`, at(400), at(500))
				// Equal request shape; bg-1 overlapped t2, bg-2 started after t2 and overlapped t3.
				mBg1 := makeTimedPOSTMock("bg-1", upHost, "/ping", `{"k":"same"}`, `{"v":1}`, at(110), at(250))
				mBg2 := makeTimedPOSTMock("bg-2", upHost, "/ping", `{"k":"same"}`, `{"v":2}`, at(310), at(450))

				var t2Got string
				var t2Err error
				_, _, _ = runInFlightScenario(
					t, proven,
					[]*models.TestCase{t1, t2, t3},
					[]*models.Mock{mBg1, mBg2},
					nil, "", nil,
					func(ctx context.Context, instr *inFlightExactInstr, path string) (int, string) {
						switch path {
						case "/do-1":
							return 200, `{"ok":1}`
						case "/do-2":
							_, t2Got, t2Err = instr.callPOSTThroughStrictHTTP(ctx, upHost, "/ping", `{"k":"same"}`)
							return 200, `{"ok":2}`
						default:
							return 200, `{"ok":3}`
						}
					},
					nil,
				)
				if t2Err != nil || t2Got != `{"v":1}` {
					t.Fatalf("test-2 should get overlapped bg-1 first: got (%q, %v), want (%q, nil)", t2Got, t2Err, `{"v":1}`)
				}
			})

			t.Run("single_claim_no_double_serve_prev_then_gap_and_next", func(t *testing.T) {
				t1 := recordedHTTPTestCase("test-1", "app.local", "/do-1", `{"ok":1}`, at(0), at(100))
				t2 := recordedHTTPTestCase("test-2", "app.local", "/do-2", `{"ok":2}`, at(200), at(300))
				mBg1 := makeTimedPOSTMock("bg-1", upHost, "/bg", `{"id":1}`, `{"bg":1}`, at(110), at(250))

				var mu sync.Mutex
				var t1Got, gapGot, t2Got string
				var t1Err, gapErr, t2Err error
				var gapCalled bool
				_, _, _ = runInFlightScenario(
					t, proven,
					[]*models.TestCase{t1, t2},
					[]*models.Mock{mBg1},
					nil, "", nil,
					func(ctx context.Context, instr *inFlightExactInstr, path string) (int, string) {
						if path == "/do-1" {
							_, t1Got, t1Err = instr.callPOSTThroughStrictHTTP(ctx, upHost, "/bg", `{"id":1}`)
							return 200, `{"ok":1}`
						}
						_, t2Got, t2Err = instr.callPOSTThroughStrictHTTP(ctx, upHost, "/bg", `{"id":1}`)
						return 200, `{"ok":2}`
					},
					func(ctx context.Context, instr *inFlightExactInstr, gapIdx int, ahead []string) {
						if len(ahead) == 0 {
							return
						}
						mu.Lock()
						if gapCalled {
							mu.Unlock()
							return
						}
						gapCalled = true
						mu.Unlock()
						_, gapGot, gapErr = instr.callPOSTThroughStrictHTTP(ctx, upHost, "/bg", `{"id":1}`)
					},
				)
				if t1Err != nil || t1Got != `{"bg":1}` {
					t.Fatalf("test-1 should consume bg-1 once: got (%q, %v)", t1Got, t1Err)
				}
				if gapErr == nil && gapGot == `{"bg":1}` {
					t.Fatalf("gap must NOT double-serve bg-1 after test-1 claimed it")
				}
				if t2Err == nil && t2Got == `{"bg":1}` {
					t.Fatalf("test-2 must NOT double-serve bg-1 after test-1 claimed it")
				}
			})

			t.Run("gap_after_overlapped_test_serves_once_and_never_double_serves", func(t *testing.T) {
				t1 := recordedHTTPTestCase("test-1", "app.local", "/do-1", `{"ok":1}`, at(0), at(100))
				t2 := recordedHTTPTestCase("test-2", "app.local", "/do-2", `{"ok":2}`, at(200), at(300))
				t3 := recordedHTTPTestCase("test-3", "app.local", "/do-3", `{"ok":3}`, at(400), at(500))
				mBg1 := makeTimedPOSTMock("bg-1", upHost, "/bg", `{"id":1}`, `{"bg":1}`, at(110), at(350)) // starts after t1, spans t2
				mBg2 := makeTimedPOSTMock("bg-2", upHost, "/bg", `{"id":2}`, `{"bg":2}`, at(310), at(450)) // starts after t2, ends in t3

				var mu sync.Mutex
				var gap2Got, t3Got, gap3Got string
				var gap2Err, t3Err, gap3Err error
				var t2Done, t3Done bool
				results, _, _ := runInFlightScenario(
					t, proven,
					[]*models.TestCase{t1, t2, t3},
					[]*models.Mock{mBg1, mBg2},
					nil, "", nil,
					func(ctx context.Context, instr *inFlightExactInstr, path string) (int, string) {
						switch path {
						case "/do-1":
							return 200, `{"ok":1}`
						case "/do-2":
							mu.Lock()
							t2Done = true
							mu.Unlock()
							return 200, `{"ok":2}`
						default:
							_, t3Got, t3Err = instr.callPOSTThroughStrictHTTP(ctx, upHost, "/bg", `{"id":1}`)
							mu.Lock()
							t3Done = true
							mu.Unlock()
							return 200, `{"ok":3}`
						}
					},
					func(ctx context.Context, instr *inFlightExactInstr, gapIdx int, ahead []string) {
						mu.Lock()
						afterT2 := t2Done && !t3Done
						afterT3 := t3Done
						mu.Unlock()
						if afterT2 {
							_, gap2Got, gap2Err = instr.callPOSTThroughStrictHTTP(ctx, upHost, "/bg", `{"id":1}`)
						} else if afterT3 {
							_, gap3Got, gap3Err = instr.callPOSTThroughStrictHTTP(ctx, upHost, "/bg", `{"id":1}`)
						}
					},
				)
				if gap2Err != nil || gap2Got != `{"bg":1}` {
					t.Fatalf("gap after test-2 should serve bg-1 once: got (%q, %v)", gap2Got, gap2Err)
				}
				if t3Err == nil && t3Got == `{"bg":1}` {
					t.Fatalf("test-3 must NOT double-serve bg-1 after gap after test-2 claimed it")
				}
				if gap3Err == nil && gap3Got == `{"bg":1}` {
					t.Fatalf("gap after test-3 must NOT double-serve bg-1 after gap after test-2 claimed it")
				}
				for _, res := range results {
					if res.Status != models.TestStatusPassed {
						t.Fatalf("test %s status = %v, want PASSED", res.TestCaseID, res.Status)
					}
				}
			})

			t.Run("multi_test_span_replayed_in_second_overlapped_test", func(t *testing.T) {
				t1 := recordedHTTPTestCase("test-1", "app.local", "/do-1", `{"ok":1}`, at(0), at(100))
				t2 := recordedHTTPTestCase("test-2", "app.local", "/do-2", `{"ok":2}`, at(200), at(300))
				t3 := recordedHTTPTestCase("test-3", "app.local", "/do-3", `{"ok":3}`, at(400), at(500))
				// Starts after t1, spans all of t2 and ends inside t3.
				mBg1 := makeTimedPOSTMock("bg-1", upHost, "/bg", `{"id":1}`, `{"bg":1}`, at(110), at(450))

				var t3Got string
				var t3Err error
				results, _, _ := runInFlightScenario(
					t, proven,
					[]*models.TestCase{t1, t2, t3},
					[]*models.Mock{mBg1},
					nil, "", nil,
					func(ctx context.Context, instr *inFlightExactInstr, path string) (int, string) {
						if path == "/do-3" {
							_, t3Got, t3Err = instr.callPOSTThroughStrictHTTP(ctx, upHost, "/bg", `{"id":1}`)
							return 200, `{"ok":3}`
						}
						if path == "/do-1" {
							return 200, `{"ok":1}`
						}
						return 200, `{"ok":2}`
					},
					nil,
				)
				if t3Err != nil || t3Got != `{"bg":1}` {
					t.Fatalf("test-3 (second overlapped test) should get bg-1: got (%q, %v)", t3Got, t3Err)
				}
				for _, res := range results {
					if res.Status != models.TestStatusPassed {
						t.Fatalf("test %s status = %v, want PASSED", res.TestCaseID, res.Status)
					}
				}
			})

			t.Run("single_test_selection_prev_only_and_next_only", func(t *testing.T) {
				t1 := recordedHTTPTestCase("test-1", "app.local", "/do-1", `{"ok":1}`, at(0), at(100))
				t2 := recordedHTTPTestCase("test-2", "app.local", "/do-2", `{"ok":2}`, at(200), at(300))
				mBg1 := makeTimedPOSTMock("bg-1", upHost, "/bg", `{"id":1}`, `{"bg":1}`, at(110), at(250))

				var gotPrev string
				var errPrev error
				_, _, _ = runInFlightScenario(
					t, proven,
					[]*models.TestCase{t1, t2},
					[]*models.Mock{mBg1},
					nil, "", []string{"test-1"},
					func(ctx context.Context, instr *inFlightExactInstr, path string) (int, string) {
						_, gotPrev, errPrev = instr.callPOSTThroughStrictHTTP(ctx, upHost, "/bg", `{"id":1}`)
						return 200, `{"ok":1}`
					},
					nil,
				)
				if errPrev != nil || gotPrev != `{"bg":1}` {
					t.Fatalf("selected prev-only test-1 should get bg-1: got (%q, %v)", gotPrev, errPrev)
				}

				t1b := recordedHTTPTestCase("test-1", "app.local", "/do-1", `{"ok":1}`, at(0), at(100))
				t2b := recordedHTTPTestCase("test-2", "app.local", "/do-2", `{"ok":2}`, at(200), at(300))
				mBg1b := makeTimedPOSTMock("bg-1", upHost, "/bg", `{"id":1}`, `{"bg":1}`, at(110), at(250))
				var gotNext string
				var errNext error
				_, _, _ = runInFlightScenario(
					t, proven,
					[]*models.TestCase{t1b, t2b},
					[]*models.Mock{mBg1b},
					nil, "", []string{"test-2"},
					func(ctx context.Context, instr *inFlightExactInstr, path string) (int, string) {
						_, gotNext, errNext = instr.callPOSTThroughStrictHTTP(ctx, upHost, "/bg", `{"id":1}`)
						return 200, `{"ok":2}`
					},
					nil,
				)
				if errNext != nil || gotNext != `{"bg":1}` {
					t.Fatalf("selected next-only test-2 should get bg-1: got (%q, %v)", gotNext, errNext)
				}
			})

			t.Run("only_other_recording_present_refused", func(t *testing.T) {
				t1 := recordedHTTPTestCase("test-1", "app.local", "/do-1", `{"ok":1}`, at(0), at(100))
				t2 := recordedHTTPTestCase("test-2", "app.local", "/do-2", `{"ok":2}`, at(200), at(300))
				mBg1 := makeTimedPOSTMock("bg-1", upHost, "/bg", `{"id":1}`, `{"bg":1}`, at(110), at(250))

				var got string
				var err error
				_, _, _ = runInFlightScenario(
					t, proven,
					[]*models.TestCase{t1, t2},
					[]*models.Mock{mBg1},
					nil, "", []string{"test-1"},
					func(ctx context.Context, instr *inFlightExactInstr, path string) (int, string) {
						_, got, err = instr.callPOSTThroughStrictHTTP(ctx, upHost, "/bg", `{"id":999}`)
						return 200, `{"ok":1}`
					},
					nil,
				)
				if err == nil && got == `{"bg":1}` {
					t.Fatalf("divergent id=999 must NOT be answered with bg-1 (id=1)")
				}
			})

			t.Run("unconsumed_overlapping_bg_does_not_fail_overlapped_test_early_missed", func(t *testing.T) {
				// A background recording that started outside every test and only
				// overlaps test-2 must never count as test-2's own unmatched call.
				t1 := recordedHTTPTestCase("test-1", "app.local", "/do-1", `{"ok":1}`, at(0), at(100))
				t2 := recordedHTTPTestCase("test-2", "app.local", "/do-2", `{"ok":2}`, at(200), at(300))
				mBg1 := makeTimedPOSTMock("bg-1", upHost, "/bg", `{"id":1}`, `{"bg":1}`, at(110), at(250))
				mOwn2 := makeTimedPOSTMock("own-2", upHost, "/own", `{"id":2}`, `{"own":2}`, at(220), at(240))

				results, _, plan := runInFlightScenario(
					t, proven,
					[]*models.TestCase{t1, t2},
					[]*models.Mock{mBg1, mOwn2},
					nil, "", nil,
					func(ctx context.Context, instr *inFlightExactInstr, path string) (int, string) {
						if path == "/do-2" {
							_, _, _ = instr.callPOSTThroughStrictHTTP(ctx, upHost, "/own", `{"id":2}`)
							return 200, `{"ok":2}`
						}
						return 200, `{"ok":1}`
					},
					nil,
				)
				for _, res := range results {
					if res.Status != models.TestStatusPassed {
						t.Fatalf("test %s status = %v, want PASSED", res.TestCaseID, res.Status)
					}
				}
				calls := []models.UnmatchedCall{
					{
						Kind:          models.MissInTest,
						Protocol:      "HTTP",
						ActualSummary: "POST /bg",
						ClosestMock:   "bg-1",
						MatchPhase:    models.MatchPhaseBody,
						FieldDiffs:    []models.MockFieldDiff{{Path: "body.id", Kind: models.DiffKindValueChanged, Expected: "1", Actual: "2"}},
					},
				}
				lookup := map[string]mockDisplayInfo{
					"bg-1": {protocol: "http", callKey: "http|POST|db.local|/bg"},
				}
				if got := recordedValueMismatchCountForTest(plan, "test-2", calls, nil, lookup); got != 0 {
					t.Fatalf("recordedValueMismatchCountForTest for overlapping bg-1 = %d, want 0", got)
				}
			})

			t.Run("message_delivery_unchanged_not_offered_to_prev_test", func(t *testing.T) {
				t1 := recordedHTTPTestCase("test-1", "app.local", "/do-1", `{"ok":1}`, at(0), at(100))
				t2 := recordedHTTPTestCase("test-2", "app.local", "/do-2", `{"ok":2}`, at(200), at(300))
				// SQS ReceiveMessage delivery (IsMessageDelivery == true):
				// set form-urlencoded / XML Content-Type before DeriveLifetime so
				// messageDeliveryState caches deliveryYes instead of deliveryNo;
				// must remain strictly owned by test-2, NOT offered to test-1.
				mDeliv := makeTimedPOSTMockWithContentTypes(
					"sqs-deliv", upHost, "/",
					"application/x-www-form-urlencoded", `Action=ReceiveMessage`,
					"text/xml", `<ReceiveMessageResponse><ReceiveMessageResult><Message><MessageId>m1</MessageId><Body>hi</Body></Message></ReceiveMessageResult></ReceiveMessageResponse>`,
					at(110), at(250),
				)
				if !models.IsMessageDelivery(mDeliv) {
					t.Fatal("test fixture sqs-deliv must satisfy models.IsMessageDelivery")
				}

				_, _, plan := runInFlightScenario(
					t, proven,
					[]*models.TestCase{t1, t2},
					[]*models.Mock{mDeliv},
					nil, "", nil,
					func(ctx context.Context, instr *inFlightExactInstr, path string) (int, string) {
						if path == "/do-2" {
							return 200, `{"ok":2}`
						}
						return 200, `{"ok":1}`
					},
					nil,
				)
				if cands := plan.concurrentServing("test-1"); len(cands) != 0 {
					t.Fatalf("message delivery mock must NOT be offered to test-1: got %v", cands)
				}
			})

			t.Run("ended_test_unused_recording_answers_in_gap_until_next_opens_once", func(t *testing.T) {
				t1 := recordedHTTPTestCase("test-1", "app.local", "/do-1", `{"ok":1}`, at(0), at(100))
				t2 := recordedHTTPTestCase("test-2", "app.local", "/do-2", `{"ok":2}`, at(200), at(300))
				mAfter1 := makeTimedPOSTMock("after-1", upHost, "/audit", `{"id":1}`, `{"audit":1}`, at(30), at(50))
				mOwn2 := makeTimedPOSTMock("own-2", upHost, "/audit", `{"id":2}`, `{"audit":2}`, at(230), at(250))

				var mu sync.Mutex
				var sawInPoolOrAhead, sawInTrailing, gap1Consumed, gap1SecondConsumed, gap2Consumed bool
				var t2DupGot string
				var t2DupErr error
				var t1Done, t2Done bool
				_, _, _ = runInFlightScenario(
					t, proven,
					[]*models.TestCase{t1, t2},
					[]*models.Mock{mAfter1, mOwn2},
					nil, "", nil,
					func(ctx context.Context, instr *inFlightExactInstr, path string) (int, string) {
						if path == "/do-1" {
							// App responds before its async post-response goroutine fires /audit id=1.
							mu.Lock()
							t1Done = true
							mu.Unlock()
							return 200, `{"ok":1}`
						}
						_, _, _ = instr.callPOSTThroughStrictHTTP(ctx, upHost, "/audit", `{"id":2}`)
						_, t2DupGot, t2DupErr = instr.callPOSTThroughStrictHTTP(ctx, upHost, "/audit", `{"id":1}`)
						mu.Lock()
						t2Done = true
						mu.Unlock()
						return 200, `{"ok":2}`
					},
					func(ctx context.Context, instr *inFlightExactInstr, gapIdx int, ahead []string) {
						mu.Lock()
						afterT1 := t1Done && !t2Done
						afterT2 := t2Done
						mu.Unlock()
						if afterT1 {
							pool, ah, _ := integrations.OutsideTestPool(instr.mm, models.HTTP)
							for _, mk := range append(pool, ah...) {
								if mk != nil && mk.Name == mAfter1.Name {
									sawInPoolOrAhead = true
								}
							}
							tr, ok := integrations.OutsideTrailingPool(instr.mm, models.HTTP)
							if ok {
								for _, mk := range tr {
									if mk != nil && mk.Name == mAfter1.Name {
										sawInTrailing = true
									}
								}
							}
							gap1Consumed = instr.mm.DeleteFilteredMock(*mAfter1)
							gap1SecondConsumed = instr.mm.DeleteFilteredMock(*mAfter1)
						} else if afterT2 {
							gap2Consumed = instr.mm.DeleteFilteredMock(*mAfter1)
						}
					},
				)
				if sawInPoolOrAhead {
					t.Fatalf("ended-test trailing %s must NOT appear in OutsideTestPool pool or ahead", mAfter1.Name)
				}
				if !sawInTrailing {
					t.Fatalf("gap after test-1 must expose unused %s via OutsideTrailingPool", mAfter1.Name)
				}
				if !gap1Consumed {
					t.Fatalf("gap after test-1 must allow consuming unused %s once", mAfter1.Name)
				}
				if gap1SecondConsumed {
					t.Fatalf("gap after test-1 must NOT double-consume %s", mAfter1.Name)
				}
				if t2DupErr == nil && t2DupGot == `{"audit":1}` {
					t.Fatalf("test-2 must NOT serve after-1 after gap after test-1 claimed it")
				}
				if gap2Consumed {
					t.Fatalf("gap after test-2 must NOT double-serve after-1 after gap after test-1 claimed it")
				}
			})

			t.Run("pre_request_arrival_miss_never_turns_next_test_red", func(t *testing.T) {
				sc := &setCalls{}
				t0 := at(1000)
				// test-1 ran and finished first, with its response recorded at t0.
				sc.noteResponseReceived("test-1", t0)
				_, _ = sc.takeOfSplitAt(nil, "test-1", t0)
				// test-2's request is sent at t0 + 3.12ms (with 0.2ms clock uncertainty).
				sc.noteRequestSent("test-2", t0.Add(3120*time.Microsecond), 200*time.Microsecond)
				// test-1's post-response call arrived at t0 + 2.69ms (strictly before
				// 3.12ms - 0.2ms = 2.92ms, and after test-1's response at t0) under
				// test-2's newly opened view.
				preCall := models.UnmatchedCall{
					Kind:        models.MissInTest,
					Protocol:    "Postgres",
					ClosestMock: "own-2",
					At:          t0.Add(2690 * time.Microsecond),
					ArrivalAt:   true,
				}
				// A call inside the reqSentAt clock uncertainty window
				// [3.12ms - 0.2ms, 3.12ms + 0.2ms) is not proven after the request
				// was sent and becomes a between-tests notice rather than turning
				// test-2 red.
				uncertainCall := models.UnmatchedCall{
					Kind:        models.MissInTest,
					Protocol:    "Postgres",
					ClosestMock: "own-2",
					At:          t0.Add(3050 * time.Microsecond),
					ArrivalAt:   true,
				}
				// An actual in-test call arriving AFTER test-2's request was sent
				// plus uncertainty MUST stay attributed to test-2.
				inTestCall := models.UnmatchedCall{
					Kind:        models.MissInTest,
					Protocol:    "Postgres",
					ClosestMock: "own-2",
					At:          t0.Add(3400 * time.Microsecond),
					ArrivalAt:   true,
				}
				rest, taken := sc.takeOfSplitAt([]models.UnmatchedCall{preCall, uncertainCall, inTestCall}, "test-2", t0.Add(3600*time.Microsecond))
				if len(rest) != 1 || !rest[0].At.Equal(inTestCall.At) {
					t.Fatalf("rest = %+v, want only in-test call at %v", rest, inTestCall.At)
				}
				if len(taken) != 2 {
					t.Fatalf("taken = %+v, want both pre-request and inside-uncertainty calls reclassified as Between", taken)
				}
				for _, tk := range taken {
					if !tk.Between || tk.MadeAfter != "test-1" || tk.MadeBefore != "test-2" || tk.Kind != models.MissOutsideTest {
						t.Fatalf("taken entry = %+v, want Between test-1..test-2 MissOutsideTest", tk)
					}
				}
			})

			t.Run("same_host_zero_uncertainty_exact_reqsent_boundary", func(t *testing.T) {
				sc := &setCalls{}
				t0 := at(1000)
				sc.noteResponseReceived("test-1", t0, 0)
				_, _ = sc.takeOfSplitAt(nil, "test-1", t0)
				// Same-host clock: offset=0, uncertainty=0.
				reqSent := t0.Add(2000 * time.Microsecond)
				sc.noteRequestSent("test-2", reqSent, 0)
				// 50 us before reqSent is a gap call -> Between notice.
				justBefore := models.UnmatchedCall{
					Kind:        models.MissInTest,
					Protocol:    "Postgres",
					ClosestMock: "own-2",
					At:          reqSent.Add(-50 * time.Microsecond),
					ArrivalAt:   true,
				}
				// At reqSent (or 1 us after) is in-test -> stays charged to test-2.
				atSend := models.UnmatchedCall{
					Kind:        models.MissInTest,
					Protocol:    "Postgres",
					ClosestMock: "own-2",
					At:          reqSent,
					ArrivalAt:   true,
				}
				rest, taken := sc.takeOfSplitAt([]models.UnmatchedCall{justBefore, atSend}, "test-2", reqSent.Add(500*time.Microsecond))
				if len(rest) != 1 || !rest[0].At.Equal(atSend.At) {
					t.Fatalf("rest = %+v, want only call at reqSent", rest)
				}
				if len(taken) != 1 || !taken[0].At.Equal(justBefore.At) || !taken[0].Between || taken[0].Kind != models.MissOutsideTest {
					t.Fatalf("taken = %+v, want only pre-reqSent call as Between notice", taken)
				}
			})

			t.Run("startup_write_in_flight_when_test1_opens_is_background", func(t *testing.T) {
				tc1 := &models.TestCase{
					Name: "test-1",
					Kind: models.HTTP,
					HTTPReq: models.HTTPReq{
						Timestamp: at(1000),
					},
					HTTPResp: models.HTTPResp{
						Timestamp: at(2000),
					},
				}
				startWrite := &models.Mock{
					Name: "start-write",
					Kind: models.PostgresV3,
					Spec: models.MockSpec{
						Metadata: map[string]string{
							"type":                     "data",
							models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
						},
						ReqTimestampMock: at(900),
						ResTimestampMock: at(1100),
					},
					TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
				}
				t1Own := &models.Mock{
					Name: "own-1",
					Kind: models.PostgresV3,
					Spec: models.MockSpec{
						Metadata: map[string]string{
							"type":                     "data",
							models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
						},
						ReqTimestampMock: at(1200),
						ResTimestampMock: at(1300),
					},
					TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
				}
				mappings := map[string][]models.MockEntry{
					"test-1": {
						{Name: "start-write", Kind: string(models.PostgresV3)},
						{Name: "own-1", Kind: string(models.PostgresV3)},
					},
				}
				r := &Replayer{
					exact:           newExactPlanWithExcluded(mappings, nil, nil, []*models.Mock{startWrite, t1Own}, nil),
					instrumentation: servesConcurrentInstr{serves: true},
				}
				r.planInFlightBackgroundCandidates([]*models.TestCase{tc1}, mappings, []*models.Mock{startWrite, t1Own})
				if !r.exact.isInFlightBackground("start-write") {
					t.Fatal("expected start-write to be marked in-flight background")
				}
				if r.exact.isInFlightBackground("own-1") {
					t.Fatal("expected own-1 not to be marked in-flight background")
				}
				inPool := false
				for _, n := range r.exact.pool {
					if n == "start-write" {
						inPool = true
						break
					}
				}
				if !inPool {
					t.Fatalf("expected start-write in startup pool, got %v", r.exact.pool)
				}
				if got := r.exact.startupInFlightAhead(); len(got) != 1 || got[0] != "start-write" {
					t.Fatalf("startupInFlightAhead = %v, want [start-write]", got)
				}
				if got := r.exact.poolAheadFor("test-1"); len(got) != 1 || got[0] != "start-write" {
					t.Fatalf("poolAheadFor(test-1) = %v, want [start-write]", got)
				}
				if got := r.exact.inFlightBgNamesFor("test-1"); len(got) != 1 || got[0] != "start-write" {
					t.Fatalf("inFlightBgNamesFor(test-1) = %v, want [start-write]", got)
				}
			})
		})
	}
}

// A test-owned session-lifetime recording (such as a Generic Memcached
// exchange or a pre-tag untagged HTTP recording) must remain answerable in
// the gap after its test's response via trailingEligible so a late post-answer
// call is not refused before the next test opens.
func TestTrailingGapEligibleIncludesGenericAndUntaggedHTTP(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	genericMock := &models.Mock{
		Version: models.GetVersion(),
		Name:    "mock-generic-set",
		Kind:    models.GENERIC,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "mocks",
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
			},
			ReqTimestampMock: base.Add(10 * time.Millisecond),
			ResTimestampMock: base.Add(15 * time.Millisecond),
		},
	}
	genericMock.DeriveLifetime()

	untaggedHTTP := &models.Mock{
		Version: models.GetVersion(),
		Name:    "mock-old-http-post",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type": models.HTTPClient,
			},
			ReqTimestampMock: base.Add(20 * time.Millisecond),
			ResTimestampMock: base.Add(25 * time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://audit/events",
				Header: map[string]string{"Host": "audit"},
			},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "ok"},
		},
	}
	untaggedHTTP.DeriveLifetime()

	dnsMock := &models.Mock{
		Version: models.GetVersion(),
		Name:    "mock-dns",
		Kind:    models.DNS,
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(5 * time.Millisecond),
			ResTimestampMock: base.Add(6 * time.Millisecond),
		},
	}
	dnsMock.DeriveLifetime()

	tcs := []*models.TestCase{
		{
			Name:     "test-1",
			HTTPReq:  models.HTTPReq{Timestamp: base},
			HTTPResp: models.HTTPResp{Timestamp: base.Add(50 * time.Millisecond)},
		},
		{
			Name:     "test-2",
			HTTPReq:  models.HTTPReq{Timestamp: base.Add(200 * time.Millisecond)},
			HTTPResp: models.HTTPResp{Timestamp: base.Add(250 * time.Millisecond)},
		},
	}
	mappings := map[string][]models.MockEntry{
		"test-1": {
			{Name: genericMock.Name, Kind: string(models.GENERIC)},
			{Name: untaggedHTTP.Name, Kind: string(models.HTTP)},
			{Name: dnsMock.Name, Kind: string(models.DNS)},
		},
		"test-2": {},
	}
	stored := []*models.Mock{genericMock, untaggedHTTP, dnsMock}
	r := &Replayer{
		exact:           newExactPlan(mappings, nil, stored),
		instrumentation: servesConcurrentInstr{serves: true},
	}
	r.planInFlightBackgroundCandidates(tcs, mappings, stored)

	gotAhead := r.exact.trailingAhead["test-1"]
	if !slices.Contains(gotAhead, genericMock.Name) {
		t.Fatalf("trailingAhead[test-1] = %v; want %s included for Generic literal-exact late call", gotAhead, genericMock.Name)
	}
	gotTrail := r.exact.trailingEligible["test-1"]
	if !slices.Contains(gotTrail, untaggedHTTP.Name) {
		t.Fatalf("trailingEligible[test-1] = %v; want %s included for untagged HTTP late call", gotTrail, untaggedHTTP.Name)
	}
	if slices.Contains(gotTrail, genericMock.Name) {
		t.Fatalf("trailingEligible[test-1] = %v; Generic %s belongs in trailingAhead", gotTrail, genericMock.Name)
	}
	if slices.Contains(gotAhead, dnsMock.Name) || slices.Contains(gotTrail, dnsMock.Name) {
		t.Fatalf("protocol-phase DNS must not be in trailingAhead (%v) or trailingEligible (%v)", gotAhead, gotTrail)
	}
}

func TestPoolAheadForExcludesTrailingAndKeepsInFlightBg(t *testing.T) {
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

	t1Own := makeTimedPOSTMock("t1-own-marked", "db.local", "/audit", `{"id":1}`, `{"ok":1}`, at(20), at(40))
	bg1 := makeTimedPOSTMock("bg-1", "db.local", "/bg", `{"id":1}`, `{"bg":1}`, at(110), at(250))
	t2Own := makeTimedPOSTMock("t2-own", "db.local", "/audit", `{"id":2}`, `{"ok":2}`, at(220), at(240))

	tcs := []*models.TestCase{
		{Name: "test-1", Kind: models.HTTP, HTTPReq: models.HTTPReq{Timestamp: at(0)}, HTTPResp: models.HTTPResp{Timestamp: at(100)}},
		{Name: "test-2", Kind: models.HTTP, HTTPReq: models.HTTPReq{Timestamp: at(200)}, HTTPResp: models.HTTPResp{Timestamp: at(300)}},
	}
	mappings := map[string][]models.MockEntry{
		"test-1": {{Name: t1Own.Name, Kind: string(models.HTTP)}},
		"test-2": {
			{Name: bg1.Name, Kind: string(models.HTTP)},
			{Name: t2Own.Name, Kind: string(models.HTTP)},
		},
	}
	stored := []*models.Mock{t1Own, bg1, t2Own}
	r := &Replayer{
		exact:           newExactPlan(mappings, nil, stored),
		instrumentation: servesConcurrentInstr{serves: true},
	}
	r.planInFlightBackgroundCandidates(tcs, mappings, stored)
	r.exact.begun = map[string]bool{"test-1": true}
	r.exact.lastEndedTest = "test-1"

	ahead := r.exact.poolAheadFor("test-2")
	if !slices.Contains(ahead, bg1.Name) {
		t.Fatalf("poolAheadFor(test-2) = %v; want in-flight background %s preserved", ahead, bg1.Name)
	}
	if slices.Contains(ahead, t1Own.Name) {
		t.Fatalf("poolAheadFor(test-2) = %v; must NOT mix ended-test trailing %s into Ahead", ahead, t1Own.Name)
	}
	trailing := r.exact.poolTrailingFor("test-2")
	if !slices.Contains(trailing, t1Own.Name) {
		t.Fatalf("poolTrailingFor(test-2) = %v; want ended-test trailing %s", trailing, t1Own.Name)
	}
	if slices.Contains(trailing, bg1.Name) {
		t.Fatalf("poolTrailingFor(test-2) = %v; must NOT duplicate in-flight %s from Ahead", trailing, bg1.Name)
	}
}

func callGenericThroughRealParser(ctx context.Context, mm integrations.MockMemDb, payload string) (string, error) {
	clientConn, serverConn := net.Pipe()
	defer func() { _ = clientConn.Close() }()

	callCtx := context.WithValue(ctx, models.ClientConnectionIDKey, "1")
	callCtx = context.WithValue(callCtx, models.DestConnectionIDKey, "1")
	dst := &models.ConditionalDstCfg{Addr: "127.0.0.1", Port: 11211}
	errCh := make(chan error, 1)
	go func() {
		defer func() { _ = serverConn.Close() }()
		errCh <- genericInt.New(zap.NewNop()).MockOutgoing(callCtx, serverConn, dst, mm, models.OutgoingOptions{})
	}()

	_ = clientConn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.WriteString(clientConn, payload); err != nil {
		return "", err
	}
	buf := make([]byte, 256)
	n, readErr := clientConn.Read(buf)
	_ = clientConn.Close()
	<-errCh
	if readErr != nil && n == 0 {
		return "", readErr
	}
	return string(buf[:n]), nil
}

func makeGenericSetMock(name, reqPayload, respPayload string, reqAt, resAt time.Time) *models.Mock {
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.GENERIC,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "mocks",
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
			},
			GenericRequests: []models.Payload{
				{
					Origin: models.FromClient,
					Message: []models.OutputBinary{
						{Type: "binary", Data: base64.StdEncoding.EncodeToString([]byte(reqPayload))},
					},
				},
			},
			GenericResponses: []models.Payload{
				{
					Origin: models.FromServer,
					Message: []models.OutputBinary{
						{Type: models.String, Data: respPayload},
					},
				},
			},
			ReqTimestampMock: reqAt,
			ResTimestampMock: resAt,
		},
		TestModeInfo: models.TestModeInfo{
			IsFiltered: true,
		},
	}
	m.DeriveLifetime()
	return m
}

func TestGenericLateSetAnsweredInGapOnceAndMutatedRefused(t *testing.T) {
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

	exactReq := "set user:42:profile 0 60 11\r\nhello-world\r\n"
	mutatedReq := "set user:42:profile 0 60 11\r\nhello-worlD\r\n"
	wantResp := "STORED\r\n"

	for _, proven := range []string{"", "1"} {
		modeName := "proven_default"
		if proven == "1" {
			modeName = "proven_1"
		}
		t.Run(modeName, func(t *testing.T) {
			t1 := recordedHTTPTestCase("test-1", "app.local", "/do-1", `{"ok":1}`, at(0), at(100))
			t2 := recordedHTTPTestCase("test-2", "app.local", "/do-2", `{"ok":2}`, at(200), at(300))
			mLateSet := makeGenericSetMock("gen-late-set-1", exactReq, wantResp, at(30), at(50))
			mOwn2 := makeGenericSetMock("gen-own-2", "set user:99:profile 0 60 3\r\nbye\r\n", wantResp, at(230), at(250))

			var mu sync.Mutex
			var mutatedGot, exactGot, repeatGot string
			var mutatedErr, exactErr, repeatErr error
			var t1Done, t2Done bool
			_, _, _ = runInFlightScenario(
				t, proven,
				[]*models.TestCase{t1, t2},
				[]*models.Mock{mLateSet, mOwn2},
				nil, "", nil,
				func(ctx context.Context, instr *inFlightExactInstr, path string) (int, string) {
					if path == "/do-1" {
						mu.Lock()
						t1Done = true
						mu.Unlock()
						return 200, `{"ok":1}`
					}
					mu.Lock()
					t2Done = true
					mu.Unlock()
					return 200, `{"ok":2}`
				},
				func(ctx context.Context, instr *inFlightExactInstr, gapIdx int, ahead []string) {
					mu.Lock()
					afterT1 := t1Done && !t2Done
					mu.Unlock()
					if !afterT1 {
						return
					}
					// 1-byte mutated late Generic Set must be refused (literal exact only).
					mutatedGot, mutatedErr = callGenericThroughRealParser(ctx, instr.mm, mutatedReq)
					// Byte-for-byte identical late Generic Set must be answered once.
					exactGot, exactErr = callGenericThroughRealParser(ctx, instr.mm, exactReq)
					// Second identical call must NOT double-serve.
					repeatGot, repeatErr = callGenericThroughRealParser(ctx, instr.mm, exactReq)
				},
			)
			if mutatedErr == nil && mutatedGot == wantResp {
				t.Fatalf("1-byte mutated late Generic Set must be refused, got %q", mutatedGot)
			}
			if exactErr != nil || exactGot != wantResp {
				t.Fatalf("identical late Generic Set in gap after test-1: got (%q, %v), want (%q, nil)", exactGot, exactErr, wantResp)
			}
			if repeatErr == nil && repeatGot == wantResp {
				t.Fatalf("second identical late Generic Set must NOT double-serve")
			}
		})
	}
}
