package replay

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	genericInt "go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	httpInt "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// concurrentForwardingWrapperInstr mirrors k8s-proxy's *instrumentation.Instrumentation
// once ServesConcurrent() is forwarded to the underlying agent client.
type concurrentForwardingWrapperInstr struct {
	Instrumentation
	inner interface{ ServesConcurrent() bool }
}

func (w *concurrentForwardingWrapperInstr) ServesConcurrent() bool {
	if w == nil || w.inner == nil {
		return false
	}
	return w.inner.ServesConcurrent()
}

func callPOSTUpstreamThroughStrictHTTP(ctx context.Context, a *realExactHTTPInstr, host, path, reqBody string) (int, string, error) {
	clientConn, serverConn := net.Pipe()
	defer func() { _ = clientConn.Close() }()

	dst := &models.ConditionalDstCfg{Addr: host, Port: 18082}
	errCh := make(chan error, 1)
	go func() {
		defer func() { _ = serverConn.Close() }()
		errCh <- httpInt.New(zap.NewNop()).MockOutgoing(ctx, serverConn, dst, a.mm, models.OutgoingOptions{})
	}()

	_ = clientConn.SetDeadline(time.Now().Add(5 * time.Second))
	rawReq := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nUser-Agent: Go-http-client/1.1\r\nConnection: close\r\n\r\n%s",
		path, host, len(reqBody), reqBody)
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

func callGenericUpstreamThroughStrict(ctx context.Context, a *realExactHTTPInstr, host string, port uint, payload string) (string, error) {
	ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "1")
	ctx = context.WithValue(ctx, models.DestConnectionIDKey, "1")
	clientConn, serverConn := net.Pipe()
	defer func() { _ = clientConn.Close() }()

	dst := &models.ConditionalDstCfg{Addr: host, Port: port}
	errCh := make(chan error, 1)
	go func() {
		defer func() { _ = serverConn.Close() }()
		errCh <- genericInt.New(zap.NewNop()).MockOutgoing(ctx, serverConn, dst, a.mm, models.OutgoingOptions{})
	}()

	_ = clientConn.SetDeadline(time.Now().Add(5 * time.Second))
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

func recordedPOSTMock(name, host, path, reqBody, respBody string, reqAt time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":      "HTTP_CLIENT",
				"operation": "POST",
			},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("POST"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        fmt.Sprintf("http://%s:18082%s", host, path),
				Header: map[string]string{
					"Host":           host,
					"Content-Type":   "application/json",
					"Content-Length": fmt.Sprintf("%d", len(reqBody)),
					"User-Agent":     "Go-http-client/1.1",
				},
				Body: reqBody,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header: map[string]string{
					"Content-Type":   "application/json",
					"Content-Length": fmt.Sprintf("%d", len(respBody)),
				},
				Body: respBody,
			},
			ReqTimestampMock: reqAt,
			ResTimestampMock: reqAt.Add(5 * time.Millisecond),
		},
	}
}

func recordedGenericMock(name, reqPayload, respPayload string, reqAt time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.GENERIC,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type": "mocks",
			},
			GenericRequests: []models.Payload{
				{
					Origin: models.FromClient,
					Message: []models.OutputBinary{
						{Type: models.String, Data: reqPayload},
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
			ResTimestampMock: reqAt.Add(5 * time.Millisecond),
		},
	}
}

func recordedMySQLUpdateMock(name, sql string, reqAt time.Time) *models.Mock {
	// Minimal COM_QUERY payload (0x03 + SQL) encoded for MySQL mock metadata.
	raw := append([]byte{0x03}, []byte(sql)...)
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":             "mocks",
				"requestOperation": "COM_QUERY",
				"destAddr":         "mysql.internal:3306",
				"payload_b64":      base64.StdEncoding.EncodeToString(raw),
			},
			ReqTimestampMock: reqAt,
			ResTimestampMock: reqAt.Add(5 * time.Millisecond),
		},
	}
}

// TestRunTestSet_OmittedConcurrentAndGapOrdering exercises the complete
// concurrent-forwarding wrapper path (mirroring k8s-proxy forwarding
// ServesConcurrent()) together with between-test gap ordering of test-claimed
// pool recordings (ordered last, never hidden).
func TestRunTestSet_OmittedConcurrentAndGapOrdering(t *testing.T) {
	const upstreamHost = "api.omitted-conc.internal"
	for _, proven := range []string{"", "1"} {
		t.Run("overlapping_omitted_two_writes_each_both_pass/proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			var baseInstr *realExactHTTPInstr
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/mapped", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"ok":true}`)
				})
				mux.HandleFunc("/order-a", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					c1, b1, e1 := callPOSTUpstreamThroughStrictHTTP(r.Context(), baseInstr, upstreamHost, "/orders", `{"order":"a"}`)
					c2, b2, e2 := callPOSTUpstreamThroughStrictHTTP(r.Context(), baseInstr, upstreamHost, "/order-items", `{"item":"a"}`)
					if e1 != nil || c1 != http.StatusOK || e2 != nil || c2 != http.StatusOK {
						http.Error(w, "a write miss", http.StatusInternalServerError)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, fmt.Sprintf(`{"first":%s,"second":%s}`, b1, b2))
				})
				mux.HandleFunc("/order-b", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					c1, b1, e1 := callPOSTUpstreamThroughStrictHTTP(r.Context(), baseInstr, upstreamHost, "/orders", `{"order":"b"}`)
					c2, b2, e2 := callPOSTUpstreamThroughStrictHTTP(r.Context(), baseInstr, upstreamHost, "/order-items", `{"item":"b"}`)
					if e1 != nil || c1 != http.StatusOK || e2 != nil || c2 != http.StatusOK {
						http.Error(w, "b write miss", http.StatusInternalServerError)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, fmt.Sprintf(`{"first":%s,"second":%s}`, b1, b2))
				})
			})
			base := time.Date(2026, 12, 27, 8, 0, 0, 0, time.UTC)
			tcMapped := recordedHTTPTestCase("mapped-1", app.addr, "/mapped", `{"ok":true}`, base, base.Add(10*time.Millisecond))
			tcA := recordedHTTPTestCase("omitted-a", app.addr, "/order-a", `{"first":{"id":"a1"},"second":{"id":"a2"}}`, base.Add(100*time.Millisecond), base.Add(130*time.Millisecond))
			tcB := recordedHTTPTestCase("omitted-b", app.addr, "/order-b", `{"first":{"id":"b1"},"second":{"id":"b2"}}`, base.Add(105*time.Millisecond), base.Add(135*time.Millisecond))
			cases := []*models.TestCase{tcMapped, tcA, tcB}
			mA1 := recordedPOSTMock("mock-a1", upstreamHost, "/orders", `{"order":"a"}`, `{"id":"a1"}`, base.Add(108*time.Millisecond))
			mA2 := recordedPOSTMock("mock-a2", upstreamHost, "/order-items", `{"item":"a"}`, `{"id":"a2"}`, base.Add(110*time.Millisecond))
			mB1 := recordedPOSTMock("mock-b1", upstreamHost, "/orders", `{"order":"b"}`, `{"id":"b1"}`, base.Add(115*time.Millisecond))
			mB2 := recordedPOSTMock("mock-b2", upstreamHost, "/order-items", `{"item":"b"}`, `{"id":"b2"}`, base.Add(120*time.Millisecond))

			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &prMockDB{filtered: []*models.Mock{mA1, mA2, mB1, mB2}}
			h.r.mappingDB = &shMappingDB{
				prMappingDB: &prMappingDB{},
				mapping: &models.Mapping{
					TestSetID: "test-set-0",
					TestCases: []models.MappedTestCase{{ID: "mapped-1", Mocks: []models.MockEntry{}}},
				},
			}
			baseInstr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			baseInstr.cases = cases
			wrapper := &concurrentForwardingWrapperInstr{Instrumentation: baseInstr, inner: baseInstr}
			h.r.instrumentation = wrapper
			h.r.hookImpl = &seenHooks{TestHooks: newHooks(prLogger(), h.r.config, wrapper, false)}
			h.run(t)

			assertStatus(t, h, "mapped-1", models.TestStatusPassed, "mapped test must pass")
			assertStatus(t, h, "omitted-a", models.TestStatusPassed, "overlapping omitted-a with 2 writes must pass")
			assertStatus(t, h, "omitted-b", models.TestStatusPassed, "overlapping omitted-b with 2 writes must pass")
		})

		t.Run("overlapping_omitted_swapped_order_one_write_each_both_pass/proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			var baseInstr *realExactHTTPInstr
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/mapped", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"ok":true}`)
				})
				mux.HandleFunc("/write-a", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					code, body, err := callPOSTUpstreamThroughStrictHTTP(r.Context(), baseInstr, upstreamHost, "/write-a", `{"op":"a"}`)
					if err != nil || code != http.StatusOK {
						http.Error(w, "a write miss", http.StatusInternalServerError)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, body)
				})
				mux.HandleFunc("/write-b", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					code, body, err := callPOSTUpstreamThroughStrictHTTP(r.Context(), baseInstr, upstreamHost, "/write-b", `{"op":"b"}`)
					if err != nil || code != http.StatusOK {
						http.Error(w, "b write miss", http.StatusInternalServerError)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, body)
				})
			})
			base := time.Date(2026, 12, 27, 8, 5, 0, 0, time.UTC)
			tcMapped := recordedHTTPTestCase("mapped-1", app.addr, "/mapped", `{"ok":true}`, base, base.Add(10*time.Millisecond))
			tcA := recordedHTTPTestCase("omitted-a", app.addr, "/write-a", `{"res":"a"}`, base.Add(100*time.Millisecond), base.Add(130*time.Millisecond))
			tcB := recordedHTTPTestCase("omitted-b", app.addr, "/write-b", `{"res":"b"}`, base.Add(105*time.Millisecond), base.Add(135*time.Millisecond))
			cases := []*models.TestCase{tcMapped, tcA, tcB}
			// Swapped order: B's write occurred at 110ms before A's write at 115ms.
			mB := recordedPOSTMock("mock-write-b", upstreamHost, "/write-b", `{"op":"b"}`, `{"res":"b"}`, base.Add(110*time.Millisecond))
			mA := recordedPOSTMock("mock-write-a", upstreamHost, "/write-a", `{"op":"a"}`, `{"res":"a"}`, base.Add(115*time.Millisecond))

			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &prMockDB{filtered: []*models.Mock{mB, mA}}
			h.r.mappingDB = &shMappingDB{
				prMappingDB: &prMappingDB{},
				mapping: &models.Mapping{
					TestSetID: "test-set-0",
					TestCases: []models.MappedTestCase{{ID: "mapped-1", Mocks: []models.MockEntry{}}},
				},
			}
			baseInstr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			baseInstr.cases = cases
			wrapper := &concurrentForwardingWrapperInstr{Instrumentation: baseInstr, inner: baseInstr}
			h.r.instrumentation = wrapper
			h.r.hookImpl = &seenHooks{TestHooks: newHooks(prLogger(), h.r.config, wrapper, false)}
			h.run(t)

			assertStatus(t, h, "mapped-1", models.TestStatusPassed, "mapped test must pass")
			assertStatus(t, h, "omitted-a", models.TestStatusPassed, "overlapping omitted-a in swapped write order must pass")
			assertStatus(t, h, "omitted-b", models.TestStatusPassed, "overlapping omitted-b in swapped write order must pass")
		})

		t.Run("omitted_consumed_write_ordered_last_not_hidden_in_gap/proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			var baseInstr *realExactHTTPInstr
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/mapped", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"ok":true}`)
				})
				mux.HandleFunc("/write", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					code, body, err := callPOSTUpstreamThroughStrictHTTP(r.Context(), baseInstr, upstreamHost, "/upstream/audit", `{"event":"login"}`)
					if err != nil || code != http.StatusOK {
						http.Error(w, "write miss", http.StatusInternalServerError)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, body)
				})
			})
			base := time.Date(2026, 12, 27, 8, 10, 0, 0, time.UTC)
			tcMapped := recordedHTTPTestCase("mapped-1", app.addr, "/mapped", `{"ok":true}`, base, base.Add(10*time.Millisecond))
			tcWrite := recordedHTTPTestCase("omitted-write", app.addr, "/write", `{"seq":1}`, base.Add(50*time.Millisecond), base.Add(80*time.Millisecond))
			tcMapped2 := recordedHTTPTestCase("mapped-2", app.addr, "/mapped", `{"ok":true}`, base.Add(150*time.Millisecond), base.Add(160*time.Millisecond))
			cases := []*models.TestCase{tcMapped, tcWrite, tcMapped2}
			mockFirst := recordedPOSTMock("mock-audit-1", upstreamHost, "/upstream/audit", `{"event":"login"}`, `{"seq":1}`, base.Add(60*time.Millisecond))
			mockSecond := recordedPOSTMock("mock-audit-2", upstreamHost, "/upstream/audit", `{"event":"login"}`, `{"seq":2}`, base.Add(70*time.Millisecond))

			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &prMockDB{filtered: []*models.Mock{mockFirst, mockSecond}}
			h.r.mappingDB = &shMappingDB{
				prMappingDB: &prMappingDB{},
				mapping: &models.Mapping{
					TestSetID: "test-set-0",
					TestCases: []models.MappedTestCase{
						{ID: "mapped-1", Mocks: []models.MockEntry{}},
						{ID: "mapped-2", Mocks: []models.MockEntry{}},
					},
				},
			}
			baseInstr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			baseInstr.cases = cases
			wrapper := &concurrentForwardingWrapperInstr{Instrumentation: baseInstr, inner: baseInstr}
			h.r.instrumentation = wrapper
			h.r.hookImpl = &seenHooks{TestHooks: newHooks(prLogger(), h.r.config, wrapper, false)}
			h.run(t)

			assertStatus(t, h, "mapped-1", models.TestStatusPassed, "mapped-1 must pass")
			assertStatus(t, h, "omitted-write", models.TestStatusPassed, "omitted-write must claim mock-audit-1")
			assertStatus(t, h, "mapped-2", models.TestStatusPassed, "mapped-2 must pass")

			// Gap call 1 must receive unclaimed mock-audit-2 before claimed mock-audit-1.
			code1, body1, err1 := callPOSTUpstreamThroughStrictHTTP(context.Background(), baseInstr, upstreamHost, "/upstream/audit", `{"event":"login"}`)
			if err1 != nil || code1 != http.StatusOK || !strings.Contains(body1, `"seq":2`) {
				t.Fatalf("gap call 1 got code=%d body=%q err=%v, want seq:2", code1, body1, err1)
			}
			// Gap call 2 on untagged reusable POST must still be answered (never
			// hidden or refused after the unclaimed recording is served).
			code2, body2, err2 := callPOSTUpstreamThroughStrictHTTP(context.Background(), baseInstr, upstreamHost, "/upstream/audit", `{"event":"login"}`)
			if err2 != nil || code2 != http.StatusOK || (!strings.Contains(body2, `"seq":1`) && !strings.Contains(body2, `"seq":2`)) {
				t.Fatalf("gap call 2 got code=%d body=%q err=%v, want 200 OK reusable POST answer (never hidden)", code2, body2, err2)
			}
		})

		t.Run("omitted_consumed_generic_and_untagged_post_still_answered_in_gap/proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			var baseInstr *realExactHTTPInstr
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/mapped", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"ok":true}`)
				})
				mux.HandleFunc("/omitted", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					gResp, gErr := callGenericUpstreamThroughStrict(r.Context(), baseInstr, "cache.internal", 11211, "get session_key\r\n")
					code, pResp, pErr := callPOSTUpstreamThroughStrictHTTP(r.Context(), baseInstr, upstreamHost, "/oauth/token", `{"grant":"client_credentials"}`)
					if gErr != nil || !strings.Contains(gResp, "VALUE session_key") || pErr != nil || code != http.StatusOK {
						http.Error(w, "omitted call miss", http.StatusInternalServerError)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, pResp)
				})
			})
			base := time.Date(2026, 12, 27, 8, 15, 0, 0, time.UTC)
			tcMapped := recordedHTTPTestCase("mapped-1", app.addr, "/mapped", `{"ok":true}`, base, base.Add(10*time.Millisecond))
			tcOmitted := recordedHTTPTestCase("omitted-1", app.addr, "/omitted", `{"token":"tok-1"}`, base.Add(50*time.Millisecond), base.Add(80*time.Millisecond))
			cases := []*models.TestCase{tcMapped, tcOmitted}
			mGen := recordedGenericMock("mock-gen-1", "get session_key\r\n", "VALUE session_key 0 2\r\nok\r\nEND\r\n", base.Add(60*time.Millisecond))
			mTok := recordedPOSTMock("mock-oauth-1", upstreamHost, "/oauth/token", `{"grant":"client_credentials"}`, `{"token":"tok-1"}`, base.Add(65*time.Millisecond))

			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &prMockDB{filtered: []*models.Mock{mGen, mTok}}
			h.r.mappingDB = &shMappingDB{
				prMappingDB: &prMappingDB{},
				mapping: &models.Mapping{
					TestSetID: "test-set-0",
					TestCases: []models.MappedTestCase{{ID: "mapped-1", Mocks: []models.MockEntry{}}},
				},
			}
			baseInstr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			baseInstr.cases = cases
			wrapper := &concurrentForwardingWrapperInstr{Instrumentation: baseInstr, inner: baseInstr}
			h.r.instrumentation = wrapper
			h.r.hookImpl = &seenHooks{TestHooks: newHooks(prLogger(), h.r.config, wrapper, false)}
			h.run(t)

			assertStatus(t, h, "mapped-1", models.TestStatusPassed, "mapped-1 must pass")
			assertStatus(t, h, "omitted-1", models.TestStatusPassed, "omitted-1 must pass")

			// Background refresher in the post-test gap must still be answered for
			// both the sole Generic recording and the sole untagged POST /oauth/token.
			gResp, gErr := callGenericUpstreamThroughStrict(context.Background(), baseInstr, "cache.internal", 11211, "get session_key\r\n")
			if gErr != nil || !strings.Contains(gResp, "VALUE session_key") {
				t.Fatalf("gap Generic refresh got resp=%q err=%v, want VALUE session_key", gResp, gErr)
			}
			code, pResp, pErr := callPOSTUpstreamThroughStrictHTTP(context.Background(), baseInstr, upstreamHost, "/oauth/token", `{"grant":"client_credentials"}`)
			if pErr != nil || code != http.StatusOK || !strings.Contains(pResp, `"tok-1"`) {
				t.Fatalf("gap untagged POST /oauth/token got code=%d body=%q err=%v, want tok-1", code, pResp, pErr)
			}
		})

		t.Run("omitted_consumed_generic_two_mocks_ordered_last_in_gap/proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			var baseInstr *realExactHTTPInstr
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/mapped", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"ok":true}`)
				})
				mux.HandleFunc("/omitted-gen", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					gResp, gErr := callGenericUpstreamThroughStrict(r.Context(), baseInstr, "cache.internal", 11211, "get session_key\r\n")
					if gErr != nil || !strings.Contains(gResp, "gen1") {
						http.Error(w, "generic miss", http.StatusInternalServerError)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"val":"gen1"}`)
				})
			})
			base := time.Date(2026, 12, 27, 8, 17, 0, 0, time.UTC)
			tcMapped := recordedHTTPTestCase("mapped-1", app.addr, "/mapped", `{"ok":true}`, base, base.Add(10*time.Millisecond))
			tcOmitted := recordedHTTPTestCase("omitted-gen", app.addr, "/omitted-gen", `{"val":"gen1"}`, base.Add(50*time.Millisecond), base.Add(80*time.Millisecond))
			cases := []*models.TestCase{tcMapped, tcOmitted}
			mGen1 := recordedGenericMock("mock-gen-1", "get session_key\r\n", "VALUE session_key 0 4\r\ngen1\r\nEND\r\n", base.Add(60*time.Millisecond))
			mGen2 := recordedGenericMock("mock-gen-2", "get session_key\r\n", "VALUE session_key 0 4\r\ngen2\r\nEND\r\n", base.Add(70*time.Millisecond))

			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &prMockDB{filtered: []*models.Mock{mGen1, mGen2}}
			h.r.mappingDB = &shMappingDB{
				prMappingDB: &prMappingDB{},
				mapping: &models.Mapping{
					TestSetID: "test-set-0",
					TestCases: []models.MappedTestCase{{ID: "mapped-1", Mocks: []models.MockEntry{}}},
				},
			}
			baseInstr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			baseInstr.cases = cases
			wrapper := &concurrentForwardingWrapperInstr{Instrumentation: baseInstr, inner: baseInstr}
			h.r.instrumentation = wrapper
			h.r.hookImpl = &seenHooks{TestHooks: newHooks(prLogger(), h.r.config, wrapper, false)}
			h.run(t)

			assertStatus(t, h, "mapped-1", models.TestStatusPassed, "mapped-1 must pass")
			assertStatus(t, h, "omitted-gen", models.TestStatusPassed, "omitted-gen must claim mock-gen-1")

			// Post-test gap call 1 must receive unclaimed mock-gen-2 before claimed mock-gen-1.
			g1, gErr1 := callGenericUpstreamThroughStrict(context.Background(), baseInstr, "cache.internal", 11211, "get session_key\r\n")
			if gErr1 != nil || !strings.Contains(g1, "gen2") {
				t.Fatalf("gap generic call 1 got resp=%q err=%v, want gen2 (unclaimed before claimed gen1)", g1, gErr1)
			}
			// Post-test gap call 2 must still be answered (never hidden).
			g2, gErr2 := callGenericUpstreamThroughStrict(context.Background(), baseInstr, "cache.internal", 11211, "get session_key\r\n")
			if gErr2 != nil || (!strings.Contains(g2, "gen1") && !strings.Contains(g2, "gen2")) {
				t.Fatalf("gap generic call 2 got resp=%q err=%v, want answered (claimed generic never hidden)", g2, gErr2)
			}
		})

		t.Run("retry_omitted_mysql_update_and_drifted_body/proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			var baseInstr *realExactHTTPInstr
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/mapped", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"ok":true}`)
				})
				mux.HandleFunc("/signin", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					// Verify omitted test sees the MySQL UPDATE mock in its exact view and can claim it.
					inWin, err := baseInstr.mm.GetFilteredMocksInWindow()
					if err != nil {
						http.Error(w, "window err", http.StatusInternalServerError)
						return
					}
					var found *models.Mock
					for _, m := range inWin {
						if m != nil && m.Kind == models.MySQL && m.Name == "mock-mysql-signin-upd" {
							found = m
							break
						}
					}
					if found == nil || !baseInstr.mm.DeleteFilteredMock(*found) {
						http.Error(w, "mysql update miss", http.StatusInternalServerError)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"signed_in":true}`)
				})
			})
			base := time.Date(2026, 12, 27, 8, 20, 0, 0, time.UTC)
			tcMapped := recordedHTTPTestCase("mapped-1", app.addr, "/mapped", `{"ok":true}`, base, base.Add(10*time.Millisecond))
			tcSignin := recordedHTTPTestCase("post-signin-1", app.addr, "/signin", `{"signed_in":true}`, base.Add(50*time.Millisecond), base.Add(80*time.Millisecond))
			cases := []*models.TestCase{tcMapped, tcSignin}
			mUpd := recordedMySQLUpdateMock("mock-mysql-signin-upd", "UPDATE users SET last_login = NOW() WHERE id = 1", base.Add(60*time.Millisecond))
			mGapUpd := recordedMySQLUpdateMock("mock-mysql-gap-upd", "UPDATE users SET last_login = NOW() WHERE id = 1", base.Add(70*time.Millisecond))

			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.config.Test.SelectedTests = map[string][]string{"test-set-0": {"post-signin-1"}}
			h.r.mockDB = &prMockDB{filtered: []*models.Mock{mUpd, mGapUpd}}
			h.r.mappingDB = &shMappingDB{
				prMappingDB: &prMappingDB{},
				mapping: &models.Mapping{
					TestSetID: "test-set-0",
					TestCases: []models.MappedTestCase{{ID: "mapped-1", Mocks: []models.MockEntry{}}},
				},
			}
			baseInstr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			baseInstr.cases = cases
			wrapper := &concurrentForwardingWrapperInstr{Instrumentation: baseInstr, inner: baseInstr}
			h.r.instrumentation = wrapper
			h.r.hookImpl = &seenHooks{TestHooks: newHooks(prLogger(), h.r.config, wrapper, false)}
			h.run(t)

			assertStatus(t, h, "post-signin-1", models.TestStatusPassed, "retried omitted post-signin-1 must claim its MySQL UPDATE")
			// Post-test gap must order unclaimed mock-mysql-gap-upd before claimed mock-mysql-signin-upd.
			mysqlPool, _, ok := baseInstr.mm.OutsideTestPool(models.MySQL)
			if !ok || len(mysqlPool) != 2 || mysqlPool[0].Name != "mock-mysql-gap-upd" || mysqlPool[1].Name != "mock-mysql-signin-upd" {
				var names []string
				for _, m := range mysqlPool {
					names = append(names, m.Name)
				}
				t.Fatalf("post-test MySQL gap pool = %v (ok=%v), want [mock-mysql-gap-upd mock-mysql-signin-upd]", names, ok)
			}
		})

		t.Run("omitted_overlapping_single_recording_exclusive_and_only_b_selected/proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			var baseInstr *realExactHTTPInstr
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/mapped", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"ok":true}`)
				})
				mux.HandleFunc("/once", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					code, body, err := callPOSTUpstreamThroughStrictHTTP(r.Context(), baseInstr, upstreamHost, "/upstream/once", `{"k":1}`)
					if err != nil || code != http.StatusOK {
						http.Error(w, "once miss", http.StatusInternalServerError)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, body)
				})
			})
			base := time.Date(2026, 12, 27, 8, 25, 0, 0, time.UTC)
			tcMapped := recordedHTTPTestCase("mapped-1", app.addr, "/mapped", `{"ok":true}`, base, base.Add(10*time.Millisecond))
			tcA := recordedHTTPTestCase("omitted-a", app.addr, "/once", `{"once":1}`, base.Add(100*time.Millisecond), base.Add(130*time.Millisecond))
			tcB := recordedHTTPTestCase("omitted-b", app.addr, "/once", `{"once":1}`, base.Add(105*time.Millisecond), base.Add(135*time.Millisecond))
			cases := []*models.TestCase{tcMapped, tcA, tcB}
			mOnce := recordedPOSTMock("mock-once", upstreamHost, "/upstream/once", `{"k":1}`, `{"once":1}`, base.Add(110*time.Millisecond))

			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &prMockDB{filtered: []*models.Mock{mOnce}}
			h.r.mappingDB = &shMappingDB{
				prMappingDB: &prMappingDB{},
				mapping: &models.Mapping{
					TestSetID: "test-set-0",
					TestCases: []models.MappedTestCase{{ID: "mapped-1", Mocks: []models.MockEntry{}}},
				},
			}
			baseInstr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			baseInstr.cases = cases
			wrapper := &concurrentForwardingWrapperInstr{Instrumentation: baseInstr, inner: baseInstr}
			h.r.instrumentation = wrapper
			h.r.hookImpl = &seenHooks{TestHooks: newHooks(prLogger(), h.r.config, wrapper, false)}
			h.run(t)

			assertStatus(t, h, "mapped-1", models.TestStatusPassed, "mapped-1 must pass")
			assertStatus(t, h, "omitted-a", models.TestStatusPassed, "first overlapping omitted test claims mock-once")
			assertStatus(t, h, "omitted-b", models.TestStatusFailed, "second overlapping omitted test must not double-claim mock-once")
		})

		t.Run("omitted_drifted_body_refused_and_zero_call_stays_in_pool/proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			var baseInstr *realExactHTTPInstr
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/mapped", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"ok":true}`)
				})
				mux.HandleFunc("/drifted", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					code, body, err := callPOSTUpstreamThroughStrictHTTP(r.Context(), baseInstr, upstreamHost, "/upstream/pay", `{"amount":999}`)
					if err != nil || code != http.StatusOK {
						http.Error(w, "drifted write refused", http.StatusInternalServerError)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, body)
				})
				mux.HandleFunc("/zero", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"zero":true}`)
				})
			})
			base := time.Date(2026, 12, 27, 8, 30, 0, 0, time.UTC)
			tcMapped := recordedHTTPTestCase("mapped-1", app.addr, "/mapped", `{"ok":true}`, base, base.Add(10*time.Millisecond))
			tcDrifted := recordedHTTPTestCase("omitted-drifted", app.addr, "/drifted", `{"paid":10}`, base.Add(50*time.Millisecond), base.Add(80*time.Millisecond))
			tcZero := recordedHTTPTestCase("omitted-zero", app.addr, "/zero", `{"zero":true}`, base.Add(100*time.Millisecond), base.Add(130*time.Millisecond))
			cases := []*models.TestCase{tcMapped, tcDrifted, tcZero}
			mPay := recordedPOSTMock("mock-pay", upstreamHost, "/upstream/pay", `{"amount":10}`, `{"paid":10}`, base.Add(60*time.Millisecond))
			mBG := recordedPOSTMock("mock-bg-in-window", upstreamHost, "/upstream/bg", `{"ping":1}`, `{"pong":1}`, base.Add(110*time.Millisecond))

			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &prMockDB{filtered: []*models.Mock{mPay, mBG}}
			h.r.mappingDB = &shMappingDB{
				prMappingDB: &prMappingDB{},
				mapping: &models.Mapping{
					TestSetID: "test-set-0",
					TestCases: []models.MappedTestCase{{ID: "mapped-1", Mocks: []models.MockEntry{}}},
				},
			}
			baseInstr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			baseInstr.cases = cases
			wrapper := &concurrentForwardingWrapperInstr{Instrumentation: baseInstr, inner: baseInstr}
			h.r.instrumentation = wrapper
			h.r.hookImpl = &seenHooks{TestHooks: newHooks(prLogger(), h.r.config, wrapper, false)}
			h.run(t)

			assertStatus(t, h, "mapped-1", models.TestStatusPassed, "mapped-1 must pass")
			assertStatus(t, h, "omitted-drifted", models.TestStatusFailed, "drifted POST body must stay refused")
			assertStatus(t, h, "omitted-zero", models.TestStatusPassed, "zero-call omitted test must pass")
			code, body, err := callPOSTUpstreamThroughStrictHTTP(context.Background(), baseInstr, upstreamHost, "/upstream/bg", `{"ping":1}`)
			if err != nil || code != http.StatusOK || !strings.Contains(body, `"pong":1`) {
				t.Fatalf("post-test gap call for unconsumed mock-bg-in-window got code=%d body=%q err=%v, want pong:1", code, body, err)
			}
		})
	}
}
