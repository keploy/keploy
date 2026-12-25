package http_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func e2eRedactURL(v string) string {
	r := []rune(v)
	for i, j := 0, len(r)-1; i < j; i, j = i+1, j-1 {
		r[i], r[j] = r[j], r[i]
	}
	return string(r)
}

func useE2EURLRedaction(t testing.TB) {
	t.Helper()
	httpparser.SetURLRedaction(func(_ httpparser.URLRedactionSite, live string) (string, bool) {
		return e2eRedactURL(live), true
	})
	t.Cleanup(func() { httpparser.SetURLRedaction(nil) })
}

type e2eRec struct {
	name, method, url string
	hidden            []string
	params            map[string]string
}

func e2eMock(r e2eRec, at time.Time, perTest bool) *models.Mock {
	m := makeHTTPWindowMock(r.name, r.method, r.url, `{"from":"`+r.name+`"}`, at)
	if r.params != nil {
		m.Spec.HTTPReq.URLParams = r.params
	} else if u, err := http.NewRequest("GET", r.url, nil); err == nil {
		m.Spec.HTTPReq.URLParams = map[string]string{}
		for k, vs := range u.URL.Query() {
			m.Spec.HTTPReq.URLParams[k] = strings.Join(vs, ", ")
		}
	}
	for _, h := range r.hidden {
		m.Noise = append(m.Noise, "^"+regexp.QuoteMeta(h)+"$")
	}
	if perTest {
		m.TestModeInfo = models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true}
	}
	return m
}

func e2eStore(t testing.TB, perTest bool, recs []e2eRec) *proxy.MockManager {
	t.Helper()
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	var pool []*models.Mock
	for i, r := range recs {
		pool = append(pool, e2eMock(r, base.Add(time.Duration(i+1)*100*time.Millisecond), perTest))
	}
	if perTest {
		mm.SetMocksWithWindow(pool, nil, base, base.Add(5*time.Second))
	} else {
		mm.SetMocksWithWindow(nil, pool, models.BaseTime, base.Add(2*time.Hour))
		mm.SetFilteredMocksWithMappingWindow(nil, nil, base, base.Add(5*time.Second))
	}
	return mm
}

// Verifies literal-before-redacted tiering, callback-verified matching without
// any-value wildcards, opposite-order multi-user disambiguation, unrecorded
// address rejection, nil-callback fail-closed behavior, and joined-URLParams
// repeated parameters through the real proxy.MockManager in both modes
// (KEPLOY_PROVEN="" and "1") and both pools (session and per-test).
func TestRedactedURL_MockManagerBothModesAndPools(t *testing.T) {
	api := "http://api.internal"
	live1, live2 := "sk_live_Aa11Bb22Cc33Dd44", "sk_live_Xx99Yy88Ww77Vv66"
	red1, red2 := e2eRedactURL(live1), e2eRedactURL(live2)
	redList := e2eRedactURL("list")
	redPage := e2eRedactURL("page-two")
	redU1, redU2 := e2eRedactURL("user:1"), e2eRedactURL("user:2")

	t.Run("callback_verified_cases", func(t *testing.T) {
		useE2EURLRedaction(t)
		type tc struct {
			name  string
			recs  []e2eRec
			calls []e2eRec
		}
		cases := []tc{
			{
				name: "literal_path_beats_earlier_redacted_path_distinct_secret",
				recs: []e2eRec{
					{name: "hidden", method: "GET", url: api + "/v1/keys/" + red1, hidden: []string{red1}},
					{name: "literal", method: "GET", url: api + "/v1/keys/list"},
				},
				calls: []e2eRec{
					{name: "literal", method: "GET", url: api + "/v1/keys/list"},
					{name: "hidden", method: "GET", url: api + "/v1/keys/" + live1},
				},
			},
			{
				name: "literal_path_beats_earlier_redacted_path_matching_same_live",
				recs: []e2eRec{
					{name: "hidden", method: "GET", url: api + "/v1/keys/" + redList, hidden: []string{redList}},
					{name: "literal", method: "GET", url: api + "/v1/keys/list"},
				},
				calls: []e2eRec{
					{name: "literal", method: "GET", url: api + "/v1/keys/list"},
				},
			},
			{
				name: "literal_query_beats_earlier_redacted_query_distinct_secret",
				recs: []e2eRec{
					{name: "hidden", method: "GET", url: api + "/v1/items?cursor=" + red1, hidden: []string{red1}},
					{name: "literal", method: "GET", url: api + "/v1/items?cursor=page-two"},
				},
				calls: []e2eRec{
					{name: "literal", method: "GET", url: api + "/v1/items?cursor=page-two"},
					{name: "hidden", method: "GET", url: api + "/v1/items?cursor=" + live1},
				},
			},
			{
				name: "literal_query_beats_earlier_redacted_query_matching_same_live",
				recs: []e2eRec{
					{name: "hidden", method: "GET", url: api + "/v1/items?cursor=" + redPage, hidden: []string{redPage}},
					{name: "literal", method: "GET", url: api + "/v1/items?cursor=page-two"},
				},
				calls: []e2eRec{
					{name: "literal", method: "GET", url: api + "/v1/items?cursor=page-two"},
				},
			},
			{
				name: "two_hidden_query_values_called_in_opposite_order",
				recs: []e2eRec{
					{name: "user1", method: "GET", url: api + "/kv?key=" + redU1, hidden: []string{redU1}},
					{name: "user2", method: "GET", url: api + "/kv?key=" + redU2, hidden: []string{redU2}},
				},
				calls: []e2eRec{
					{name: "user2", method: "GET", url: api + "/kv?key=user:2"},
					{name: "user1", method: "GET", url: api + "/kv?key=user:1"},
				},
			},
			{
				name: "two_hidden_path_values_called_in_opposite_order",
				recs: []e2eRec{
					{name: "user1", method: "GET", url: api + "/v1/keys/" + red1, hidden: []string{red1}},
					{name: "user2", method: "GET", url: api + "/v1/keys/" + red2, hidden: []string{red2}},
				},
				calls: []e2eRec{
					{name: "user2", method: "GET", url: api + "/v1/keys/" + live2},
					{name: "user1", method: "GET", url: api + "/v1/keys/" + live1},
				},
			},
			{
				name: "only_hidden_path_recorded_other_address_misses",
				recs: []e2eRec{
					{name: "hidden", method: "DELETE", url: api + "/v1/keys/" + red1, hidden: []string{red1}},
				},
				calls: []e2eRec{
					{name: "MISS", method: "DELETE", url: api + "/v1/keys/all"},
				},
			},
			{
				name: "repeated_hidden_param_with_joined_URLParams",
				recs: []e2eRec{
					{
						name:   "rep",
						method: "GET",
						url:    api + "/r?token=" + e2eRedactURL("realt1") + "&token=" + e2eRedactURL("realt2"),
						params: map[string]string{"token": e2eRedactURL("realt1, realt2")},
						hidden: []string{e2eRedactURL("realt1"), e2eRedactURL("realt2"), e2eRedactURL("realt1, realt2")},
					},
				},
				calls: []e2eRec{
					{name: "rep", method: "GET", url: api + "/r?token=realt1&token=realt2"},
				},
			},
		}

		for _, c := range cases {
			for _, proven := range []string{"", "1"} {
				for _, perTest := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/proven=%s/perTest=%v", c.name, proven, perTest), func(t *testing.T) {
						t.Setenv(provenswitch.Env, proven)
						mm := e2eStore(t, perTest, c.recs)
						for _, call := range c.calls {
							hd := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}}
							ok, stub, _, _, err := httpparser.MatchForWindowTest(context.Background(), call.method, call.url, hd, nil, mm, mm, nil, true, true)
							got := "MISS"
							if ok && stub != nil {
								got = stub.Name
							}
							if got != call.name {
								t.Fatalf("call %s %s: got %s (err=%v), want %s", call.method, call.url, got, err, call.name)
							}
						}
					})
				}
			}
		}
	})

	t.Run("nil_callback_fails_closed_and_matches_literal_standin", func(t *testing.T) {
		httpparser.SetURLRedaction(nil)
		// Use a short secret segment (non-dynamic) and a redacted query param
		// so Pass 2's >=20-char token heuristic does not confound the nil-callback check.
		const shortLive = "sk_live_Aa11"
		shortRed := e2eRedactURL(shortLive)
		const qLive = "my_sec_99"
		qRed := e2eRedactURL(qLive)

		for _, proven := range []string{"", "1"} {
			for _, perTest := range []bool{false, true} {
				t.Run(fmt.Sprintf("proven=%s/perTest=%v", proven, perTest), func(t *testing.T) {
					t.Setenv(provenswitch.Env, proven)
					mm := e2eStore(t, perTest, []e2eRec{
						{name: "hidden-path", method: "GET", url: api + "/v1/keys/" + shortRed, hidden: []string{shortRed}},
						{name: "hidden-query", method: "GET", url: api + "/v1/q?api_secret=" + qRed, hidden: []string{qRed}},
					})
					hd := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}}
					// Live secrets must MISS when no callback is registered.
					if ok, stub, _, _, _ := httpparser.MatchForWindowTest(context.Background(), "GET", api+"/v1/keys/"+shortLive, hd, nil, mm, mm, nil, true, true); ok || stub != nil {
						t.Fatalf("nil callback matched live path secret: %v", stub)
					}
					if ok, stub, _, _, _ := httpparser.MatchForWindowTest(context.Background(), "GET", api+"/v1/q?api_secret="+qLive, hd, nil, mm, mm, nil, true, true); ok || stub != nil {
						t.Fatalf("nil callback matched live query secret: %v", stub)
					}
					// Live equal to recorded stand-in matches literally.
					ok, stub, _, _, err := httpparser.MatchForWindowTest(context.Background(), "GET", api+"/v1/keys/"+shortRed, hd, nil, mm, mm, nil, true, true)
					if err != nil || !ok || stub == nil || stub.Name != "hidden-path" {
						t.Fatalf("nil callback literal path stand-in: ok=%v stub=%v err=%v; want hidden-path", ok, stub, err)
					}
					ok, stub, _, _, err = httpparser.MatchForWindowTest(context.Background(), "GET", api+"/v1/q?api_secret="+qRed, hd, nil, mm, mm, nil, true, true)
					if err != nil || !ok || stub == nil || stub.Name != "hidden-query" {
						t.Fatalf("nil callback literal query stand-in: ok=%v stub=%v err=%v; want hidden-query", ok, stub, err)
					}
				})
			}
		}
	})
}

// Verifies mismatch reports never leak live redacted URL values in either mode.
func TestRedactedURL_MismatchReportsNeverLeakLiveSecrets(t *testing.T) {
	useE2EURLRedaction(t)
	api := "http://api.internal"
	live1 := "sk_live_Aa11Bb22Cc33Dd44"
	red1 := e2eRedactURL(live1)

	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			for _, c := range []struct {
				what, rec, live string
				hidden, secrets []string
			}{
				{"path+query", api + "/v1/" + red1 + "/x?custom_cred=" + e2eRedactURL("plainliv1") + "&v=1", api + "/v1/" + live1 + "/x?custom_cred=plainliv1&v=2", []string{red1, e2eRedactURL("plainliv1")}, []string{live1, "plainliv1"}},
				{"path other tail", api + "/v1/" + e2eRedactURL("zyxwvuts9") + "/x", api + "/v1/zyxwvuts9/y", []string{e2eRedactURL("zyxwvuts9")}, []string{"zyxwvuts9"}},
				{"repeated query", api + "/v1/x?tag=" + e2eRedactURL("plainliv1") + "&tag=fixed", api + "/v1/x?tag=plainliv1&tag=other", []string{e2eRedactURL("plainliv1")}, []string{"plainliv1"}},
				{"userinfo", "http://svc:pwredact9@api.internal/v1/x?v=1", "http://svc:pwlive777@api.internal/v1/x?v=2", []string{"pwredact9"}, []string{"pwlive777"}},
			} {
				mm := e2eStore(t, false, []e2eRec{{name: "rec", method: "GET", url: c.rec, hidden: c.hidden}})
				hd := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}}
				ok, _, _, rep, _ := httpparser.MatchForWindowTest(context.Background(), "GET", c.live, hd, nil, mm, mm, nil, true, true)
				if ok {
					t.Fatalf("%s: expected miss, got hit", c.what)
				}
				j, _ := json.Marshal(rep)
				for _, s := range c.secrets {
					if strings.Contains(string(j), s) {
						t.Fatalf("%s: mismatch report leaked live secret %q: %s", c.what, s, j)
					}
				}
			}
		})
	}
}

// End-to-end HTTP/1.1 wire replay through a real http.Client over net.Pipe(),
// httpparser.New(...).MockOutgoing, and proxy.MockManager: two redacted
// recordings differing only in the hidden value, called in opposite order, in
// both KEPLOY_PROVEN="" and KEPLOY_PROVEN="1".
func TestRedactedURL_EndToEndWireReplayOppositeOrder(t *testing.T) {
	useE2EURLRedaction(t)
	const (
		sec1 = "sk_live_h1_e2e_user_one_11"
		sec2 = "sk_live_h1_e2e_user_two_22"
	)
	red1, red2 := e2eRedactURL(sec1), e2eRedactURL(sec2)

	sendWire := func(t *testing.T, mm *proxy.MockManager, rawURL string) (int, string) {
		t.Helper()
		clientConn, serverConn := net.Pipe()
		deadline := time.Now().Add(10 * time.Second)
		_ = clientConn.SetDeadline(deadline)
		_ = serverConn.SetDeadline(deadline)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "h1-client")
		ctx = context.WithValue(ctx, models.DestConnectionIDKey, "h1-dest")
		parser := httpparser.New(zap.NewNop())
		done := make(chan error, 1)
		go func() {
			done <- parser.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Addr: "api.internal:80"}, mm, models.OutgoingOptions{})
			_ = serverConn.Close()
		}()
		tr := &http.Transport{
			DisableCompression: true,
			DisableKeepAlives:  true,
			DialContext: func(context.Context, string, string) (net.Conn, error) {
				return clientConn, nil
			},
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			cancel()
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", "")
		resp, err := (&http.Client{Transport: tr, Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			cancel()
			_ = clientConn.Close()
			_ = serverConn.Close()
			<-done
			t.Fatalf("http.Client.Do(%s): %v", rawURL, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		_ = clientConn.Close()
		cancel()
		<-done
		return resp.StatusCode, string(b)
	}

	for _, proven := range []string{"", "1"} {
		for _, kind := range []string{"query", "path"} {
			t.Run("proven="+proven+"/"+kind, func(t *testing.T) {
				t.Setenv(provenswitch.Env, proven)
				api := "http://api.internal"
				var rec1URL, rec2URL, live1URL, live2URL string
				if kind == "query" {
					rec1URL = api + "/kv?key=" + red1
					rec2URL = api + "/kv?key=" + red2
					live1URL = api + "/kv?key=" + sec1
					live2URL = api + "/kv?key=" + sec2
				} else {
					rec1URL = api + "/v1/keys/" + red1 + "/value"
					rec2URL = api + "/v1/keys/" + red2 + "/value"
					live1URL = api + "/v1/keys/" + sec1 + "/value"
					live2URL = api + "/v1/keys/" + sec2 + "/value"
				}
				base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
				mk := func(name, u, body, hidden string, off time.Duration) *models.Mock {
					m := makeHTTPWindowMock(name, "GET", u, body, base.Add(off))
					m.Spec.HTTPReq.ProtoMajor = 1
					m.Spec.HTTPReq.ProtoMinor = 1
					m.Spec.HTTPReq.Header = map[string]string{
						"Host":       "api.internal",
						"Accept":     "application/json",
						"Connection": "close",
					}
					m.Spec.HTTPResp.ProtoMajor = 1
					m.Spec.HTTPResp.ProtoMinor = 1
					m.Spec.HTTPResp.Header["Content-Length"] = strconv.Itoa(len(body))
					m.Spec.HTTPResp.Header["Connection"] = "close"
					if parsed, err := http.NewRequest("GET", u, nil); err == nil {
						m.Spec.HTTPReq.URLParams = map[string]string{}
						for k, vs := range parsed.URL.Query() {
							m.Spec.HTTPReq.URLParams[k] = strings.Join(vs, ", ")
						}
					}
					m.Noise = []string{"^" + regexp.QuoteMeta(hidden) + "$"}
					m.TestModeInfo = models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true}
					return m
				}
				m1 := mk("wire-u1", rec1URL, `{"user":"one"}`, red1, 100*time.Millisecond)
				m2 := mk("wire-u2", rec2URL, `{"user":"two"}`, red2, 200*time.Millisecond)

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetMocksWithWindow([]*models.Mock{m1, m2}, nil, base, base.Add(5*time.Second))

				// Call user 2 FIRST, then user 1 (opposite of recorded order).
				code, body := sendWire(t, mm, live2URL)
				if code != 200 || body != `{"user":"two"}` {
					t.Fatalf("call user2 first: code=%d body=%q, want 200 {\"user\":\"two\"}", code, body)
				}
				code, body = sendWire(t, mm, live1URL)
				if code != 200 || body != `{"user":"one"}` {
					t.Fatalf("call user1 second: code=%d body=%q, want 200 {\"user\":\"one\"}", code, body)
				}
			})
		}
	}
}

func sendRawHTTP1Wire(t *testing.T, mm *proxy.MockManager, rawReq string) (int, string, error) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	deadline := time.Now().Add(10 * time.Second)
	_ = clientConn.SetDeadline(deadline)
	_ = serverConn.SetDeadline(deadline)
	parser := httpparser.New(zap.NewNop())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "h1-raw-client")
	ctx = context.WithValue(ctx, models.DestConnectionIDKey, "h1-raw-dest")
	done := make(chan error, 1)
	go func() {
		done <- parser.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Addr: "api.internal:80"}, mm, models.OutgoingOptions{})
		_ = serverConn.Close()
	}()
	if _, err := io.WriteString(clientConn, rawReq); err != nil {
		cancel()
		_ = clientConn.Close()
		_ = serverConn.Close()
		<-done
		return 0, "", err
	}
	resp, readErr := http.ReadResponse(bufio.NewReader(clientConn), nil)
	var code int
	var body string
	if readErr == nil && resp != nil {
		code = resp.StatusCode
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		body = string(b)
	}
	_ = clientConn.Close()
	cancel()
	<-done
	return code, body, readErr
}

func makeWireMock(name, method, rawURL, body string, at time.Time, perTest bool) *models.Mock {
	m := makeHTTPWindowMock(name, method, rawURL, body, at)
	m.Spec.HTTPReq.ProtoMajor = 1
	m.Spec.HTTPReq.ProtoMinor = 1
	m.Spec.HTTPReq.Header = map[string]string{
		"Host":       "api.internal",
		"Accept":     "application/json",
		"Connection": "close",
	}
	m.Spec.HTTPResp.ProtoMajor = 1
	m.Spec.HTTPResp.ProtoMinor = 1
	m.Spec.HTTPResp.Header["Content-Length"] = strconv.Itoa(len(body))
	m.Spec.HTTPResp.Header["Connection"] = "close"
	if parsed, err := http.NewRequest(method, rawURL, nil); err == nil {
		m.Spec.HTTPReq.URLParams = map[string]string{}
		for k, vs := range parsed.URL.Query() {
			m.Spec.HTTPReq.URLParams[k] = strings.Join(vs, ", ")
		}
	}
	if perTest {
		m.TestModeInfo = models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true}
	} else {
		m.TestModeInfo = models.TestModeInfo{Lifetime: models.LifetimeSession}
	}
	return m
}

// Verifies hostile edge cases: %2F segment boundaries, exact-serving background
// literal precedence, multi-boot literal precedence, header/BodyRaw/JSON/noise
// ambiguity, nil-callback SigV4 parity, giant cohorts, and wire 502 on ambiguity.
func TestRedactedURL_HostileEdgeCases(t *testing.T) {
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	hd := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}, "Connection": {"close"}}

	t.Run("encoded_slash_route_boundaries_wire", func(t *testing.T) {
		useE2EURLRedaction(t)
		redSec := e2eRedactURL("my_secret")
		redSlash := e2eRedactURL("foo/bar")
		for _, proven := range []string{"", "1"} {
			t.Run("proven="+proven, func(t *testing.T) {
				t.Setenv(provenswitch.Env, proven)
				mFour := makeWireMock("rec-sub-all", "GET", "http://api.internal/v1/keys/"+redSec+"/all", `{"from":"rec-subresource-all"}`, base.Add(10*time.Millisecond), true)
				mFour.Noise = []string{"^" + regexp.QuoteMeta(redSec) + "$"}
				mOne := makeWireMock("rec-one-seg", "GET", "http://api.internal/v1/keys/"+strings.ReplaceAll(redSlash, "/", "%2F"), `{"from":"rec-single-seg"}`, base.Add(20*time.Millisecond), true)
				mOne.Noise = []string{"^" + regexp.QuoteMeta(redSlash) + "$"}

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetMocksWithWindow([]*models.Mock{mFour, mOne}, nil, base, base.Add(5*time.Second))

				// 3-segment %2F must NEVER match 4-segment /v1/keys/<red>/all.
				code, body, err := sendRawHTTP1Wire(t, mm, "GET /v1/keys/my_secret%2Fall HTTP/1.1\r\nHost: api.internal\r\nAccept: application/json\r\nConnection: close\r\n\r\n")
				if err != nil || code != 502 {
					t.Fatalf("cross-segment %%2F: code=%d body=%q err=%v; want 502", code, body, err)
				}
				// Legitimate single segment containing %2F matches its single-segment mock.
				code, body, err = sendRawHTTP1Wire(t, mm, "GET /v1/keys/foo%2Fbar HTTP/1.1\r\nHost: api.internal\r\nAccept: application/json\r\nConnection: close\r\n\r\n")
				if err != nil || code != 200 || body != `{"from":"rec-single-seg"}` {
					t.Fatalf("single-segment %%2F: code=%d body=%q err=%v; want 200 rec-single-seg", code, body, err)
				}
			})
		}
	})

	t.Run("exact_serving_background_literal_not_stolen_by_pertest_redacted_wire", func(t *testing.T) {
		useE2EURLRedaction(t)
		t.Setenv(provenswitch.Env, "1")
		redList := e2eRedactURL("list")
		ptRed := makeWireMock("pt-redacted", "GET", "http://api.internal/v1/keys/"+redList, `{"from":"pt-redacted"}`, base.Add(100*time.Millisecond), true)
		ptRed.Noise = []string{"^" + regexp.QuoteMeta(redList) + "$"}
		bgLit := makeWireMock("bg-literal", "GET", "http://api.internal/v1/keys/list", `{"from":"bg-literal"}`, base.Add(-time.Second), false)

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: base, End: base.Add(5 * time.Second)}})
		mm.SetMocksWithWindow([]*models.Mock{ptRed}, []*models.Mock{bgLit}, models.BaseTime, base.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, []string{bgLit.Name}, nil)
		mm.ServeExactPool(models.PoolKeyNone, []string{bgLit.Name})
		var staged []*models.Mock
		for _, mk := range mm.StagedMocks() {
			if mk.Name == ptRed.Name {
				staged = append(staged, mk)
			}
		}
		mm.ServeExactTest("test-1", staged)

		code, body, err := sendRawHTTP1Wire(t, mm, "GET /v1/keys/list HTTP/1.1\r\nHost: api.internal\r\nAccept: application/json\r\nConnection: close\r\n\r\n")
		if err != nil || code != 200 || body != `{"from":"bg-literal"}` {
			t.Fatalf("background literal call: code=%d body=%q err=%v; want 200 bg-literal", code, body, err)
		}
		// ptRed must remain unconsumed for its own matching call.
		code, body, err = sendRawHTTP1Wire(t, mm, "GET /v1/keys/"+redList+" HTTP/1.1\r\nHost: api.internal\r\nAccept: application/json\r\nConnection: close\r\n\r\n")
		if err != nil || code != 200 || body != `{"from":"pt-redacted"}` {
			t.Fatalf("pt-redacted still unconsumed: code=%d body=%q err=%v; want 200 pt-redacted", code, body, err)
		}
	})

	t.Run("multiboot_literal_session_beats_pertest_redacted_in_default_mode", func(t *testing.T) {
		useE2EURLRedaction(t)
		t.Setenv(provenswitch.Env, "")
		redCur := e2eRedactURL("page-two")
		ptRed := makeWireMock("pt-red-query", "GET", "http://api.internal/v1/items?cursor="+redCur, `{"from":"pt-red"}`, base.Add(200*time.Millisecond), true)
		ptRed.Noise = []string{"^" + regexp.QuoteMeta(redCur) + "$"}
		boot0 := makeWireMock("boot0-lit", "GET", "http://api.internal/v1/items?cursor=page-two", `{"from":"boot0"}`, base.Add(-2*time.Second), false)
		boot0.Spec.Metadata = map[string]string{models.BootEpochMetadataKey: "0"}
		boot1 := makeWireMock("boot1-lit", "GET", "http://api.internal/v1/items?cursor=page-two", `{"from":"boot1"}`, base.Add(-time.Second), false)
		boot1.Spec.Metadata = map[string]string{models.BootEpochMetadataKey: "1"}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SeedStartupCutoff(base)
		mm.SetMocksWithWindow([]*models.Mock{ptRed}, []*models.Mock{boot0, boot1}, base, base.Add(5*time.Second))

		matched, got, _, _, err := httpparser.MatchForWindowTest(context.Background(), "GET", "http://api.internal/v1/items?cursor=page-two", hd, nil, mm, mm, nil, true, true)
		if err != nil || !matched || got == nil || got.Name != "boot1-lit" {
			t.Fatalf("multiboot literal vs pertest redacted: matched=%v got=%v err=%v; want boot1-lit", matched, got, err)
		}
	})

	t.Run("ambiguous_headers_bodyraw_json_and_wire_502", func(t *testing.T) {
		useE2EURLRedaction(t)
		redA := e2eRedactURL("alpha")
		redB := e2eRedactURL("beta")
		for _, proven := range []string{"", "1"} {
			t.Run("302_headers_proven="+proven, func(t *testing.T) {
				t.Setenv(provenswitch.Env, proven)
				m1 := makeWireMock("redir-a", "GET", "http://api.internal/auth?a="+redA+"&b=beta", "", base.Add(10*time.Millisecond), false)
				m1.Spec.HTTPResp.StatusCode = 302
				m1.Spec.HTTPResp.Header["Location"] = "https://app.internal/alice"
				m1.Noise = []string{"^" + regexp.QuoteMeta(redA) + "$"}
				m2 := makeWireMock("redir-b", "GET", "http://api.internal/auth?a=alpha&b="+redB, "", base.Add(20*time.Millisecond), false)
				m2.Spec.HTTPResp.StatusCode = 302
				m2.Spec.HTTPResp.Header["Location"] = "https://app.internal/bob"
				m2.Noise = []string{"^" + regexp.QuoteMeta(redB) + "$"}

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2}, base, base.Add(5*time.Second))
				matched, got, _, _, err := httpparser.MatchForWindowTest(context.Background(), "GET", "http://api.internal/auth?a=alpha&b=beta", hd, nil, mm, mm, nil, true, true)
				if matched || got != nil || err == nil {
					t.Fatalf("302 header ambiguity: matched=%v got=%v err=%v; want fail closed", matched, got, err)
				}
				// Wire must return clean HTTP 502, NOT unexpected EOF.
				code, _, readErr := sendRawHTTP1Wire(t, mm, "GET /auth?a=alpha&b=beta HTTP/1.1\r\nHost: api.internal\r\nAccept: application/json\r\nConnection: close\r\n\r\n")
				if readErr != nil || code != 502 {
					t.Fatalf("wire ambiguity: code=%d readErr=%v; want 502 with nil readErr", code, readErr)
				}
			})

			t.Run("bodyraw_resp_proven="+proven, func(t *testing.T) {
				t.Setenv(provenswitch.Env, proven)
				m1 := makeWireMock("raw-a", "GET", "http://api.internal/raw?a="+redA+"&b=beta", "", base.Add(10*time.Millisecond), false)
				m1.Spec.HTTPResp.Body = ""
				m1.Spec.HTTPResp.BodyUndecoded = true
				m1.Spec.HTTPResp.BodyRaw = models.BinaryBytes("alice-bytes")
				m1.Noise = []string{"^" + regexp.QuoteMeta(redA) + "$"}
				m2 := makeWireMock("raw-b", "GET", "http://api.internal/raw?a=alpha&b="+redB, "", base.Add(20*time.Millisecond), false)
				m2.Spec.HTTPResp.Body = ""
				m2.Spec.HTTPResp.BodyUndecoded = true
				m2.Spec.HTTPResp.BodyRaw = models.BinaryBytes("bob-bytes")
				m2.Noise = []string{"^" + regexp.QuoteMeta(redB) + "$"}

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2}, base, base.Add(5*time.Second))
				matched, got, _, _, err := httpparser.MatchForWindowTest(context.Background(), "GET", "http://api.internal/raw?a=alpha&b=beta", hd, nil, mm, mm, nil, true, true)
				if matched || got != nil || err == nil {
					t.Fatalf("BodyRaw ambiguity: matched=%v got=%v err=%v; want fail closed", matched, got, err)
				}
			})
		}

		t.Run("default_mode_json_keyorder_and_drifted_body_ambiguity", func(t *testing.T) {
			t.Setenv(provenswitch.Env, "")
			m1 := makeWireMock("json-a", "POST", "http://api.internal/j?a="+redA+"&b=beta", `{"from":"A"}`, base.Add(10*time.Millisecond), false)
			m1.Spec.HTTPReq.Body = `{"x":1,"ts":"old-1"}`
			m1.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			m1.Noise = []string{"^" + regexp.QuoteMeta(redA) + "$"}
			m2 := makeWireMock("json-b", "POST", "http://api.internal/j?a=alpha&b="+redB, `{"from":"B"}`, base.Add(20*time.Millisecond), false)
			m2.Spec.HTTPReq.Body = `{"x":1,"ts":"old-1"}`
			m2.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			m2.Noise = []string{"^" + regexp.QuoteMeta(redB) + "$"}

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetMocksWithWindow(nil, []*models.Mock{m1, m2}, base, base.Add(5*time.Second))
			jhd := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}, "Connection": {"close"}, "Content-Type": {"application/json"}}
			for _, body := range []string{`{"ts":"old-1","x":1}`, `{"x":1,"ts":"new-2"}`} {
				matched, got, _, _, err := httpparser.MatchForWindowTest(context.Background(), "POST", "http://api.internal/j?a=alpha&b=beta", jhd, []byte(body), mm, mm, nil, true, true)
				if matched || got != nil || err == nil {
					t.Fatalf("JSON ambiguity (%s): matched=%v got=%v err=%v; want fail closed", body, matched, got, err)
				}
			}
		})
	})

	t.Run("nil_callback_sigv4_unrelated_noise_parity", func(t *testing.T) {
		recURL := "http://api.internal/obj?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAOLD/20261210/us-east-1/s3/aws4_request&X-Amz-Date=20261210T000000Z&X-Amz-Expires=300&X-Amz-SignedHeaders=host&X-Amz-Signature=aaaa"
		liveURL := "http://api.internal/obj?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIANEW/20261210/us-west-2/s3/aws4_request&X-Amz-Date=20261210T000000Z&X-Amz-Expires=300&X-Amz-SignedHeaders=host&X-Amz-Signature=bbbb"
		for _, withCB := range []bool{false, true} {
			t.Run(fmt.Sprintf("withCB=%v", withCB), func(t *testing.T) {
				if withCB {
					useE2EURLRedaction(t)
				} else {
					httpparser.SetURLRedaction(nil)
				}
				t.Setenv(provenswitch.Env, "")
				m := makeWireMock("sigv4-hdr-noise", "GET", recURL, `{"ok":true}`, base.Add(10*time.Millisecond), false)
				m.Noise = []string{"^unrelated-header-secret$"}
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetMocksWithWindow(nil, []*models.Mock{m}, base, base.Add(5*time.Second))

				matched, got, _, _, err := httpparser.MatchForWindowTest(context.Background(), "GET", liveURL, hd, nil, mm, mm, []string{"AKIA[A-Z0-9]+", "us-(east-1|west-2)", "[a-f]{4}"}, true, true)
				if err != nil || !matched || got == nil || got.Name != "sigv4-hdr-noise" {
					t.Fatalf("SigV4 unrelated noise withCB=%v: matched=%v got=%v err=%v; want sigv4-hdr-noise", withCB, matched, got, err)
				}
			})
		}
	})

	t.Run("reordered_json_literal_beats_redacted_url_mock_in_default_mode", func(t *testing.T) {
		useE2EURLRedaction(t)
		t.Setenv(provenswitch.Env, "")
		redCur := e2eRedactURL("page-two")
		mRed := makeWireMock("single-red-json", "POST", "http://api.internal/v1/items?cursor="+redCur, `{"from":"redacted"}`, base.Add(10*time.Millisecond), true)
		mRed.Spec.HTTPReq.Body = `{"x":1,"ts":"old-1"}`
		mRed.Spec.HTTPReq.Header["Content-Type"] = "application/json"
		mRed.Noise = []string{"^" + regexp.QuoteMeta(redCur) + "$"}

		mLit := makeWireMock("single-lit-json", "POST", "http://api.internal/v1/items?cursor=page-two", `{"from":"literal"}`, base.Add(20*time.Millisecond), false)
		mLit.Spec.HTTPReq.Body = `{"x":1,"ts":"old-1"}`
		mLit.Spec.HTTPReq.Header["Content-Type"] = "application/json"

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow([]*models.Mock{mRed}, []*models.Mock{mLit}, base, base.Add(5*time.Second))
		jhd := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}, "Connection": {"close"}, "Content-Type": {"application/json"}}
		matched, got, _, _, err := httpparser.MatchForWindowTest(context.Background(), "POST", "http://api.internal/v1/items?cursor=page-two", jhd, []byte(`{"ts":"old-1","x":1}`), mm, mm, nil, true, true)
		if err != nil || !matched || got == nil || got.Name != "single-lit-json" {
			t.Fatalf("reordered JSON literal vs redacted: matched=%v got=%v err=%v; want single-lit-json", matched, got, err)
		}
	})

	t.Run("form_reordered_and_timestamp_and_nil_urlparams_and_bodynoise_literal_beats_redacted", func(t *testing.T) {
		useE2EURLRedaction(t)
		t.Setenv(provenswitch.Env, "")
		redCur := e2eRedactURL("page-two")

		// 1. Form-encoded reordered params: b=2&a=1.
		fRed := makeWireMock("form-red", "POST", "http://api.internal/v1/form?cursor="+redCur, `{"from":"red"}`, base.Add(10*time.Millisecond), true)
		fRed.Spec.HTTPReq.Body = "a=1&b=2"
		fRed.Spec.HTTPReq.Header["Content-Type"] = "application/x-www-form-urlencoded"
		fRed.Noise = []string{"^" + regexp.QuoteMeta(redCur) + "$"}
		fLit := makeWireMock("form-lit", "POST", "http://api.internal/v1/form?cursor=page-two", `{"from":"lit"}`, base.Add(20*time.Millisecond), false)
		fLit.Spec.HTTPReq.Body = "a=1&b=2"
		fLit.Spec.HTTPReq.Header["Content-Type"] = "application/x-www-form-urlencoded"
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow([]*models.Mock{fRed}, []*models.Mock{fLit}, base, base.Add(5*time.Second))
		fhd := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}, "Connection": {"close"}, "Content-Type": {"application/x-www-form-urlencoded"}}
		matched, got, _, _, err := httpparser.MatchForWindowTest(context.Background(), "POST", "http://api.internal/v1/form?cursor=page-two", fhd, []byte("b=2&a=1"), mm, mm, nil, true, true)
		if err != nil || !matched || got == nil || got.Name != "form-lit" {
			t.Fatalf("form reordered: matched=%v got=%v err=%v; want form-lit", matched, got, err)
		}

		// 2. Form-encoded Unix timestamp.
		ftRed := makeWireMock("form-ts-red", "POST", "http://api.internal/v1/formts?cursor="+redCur, `{"from":"red"}`, base.Add(10*time.Millisecond), true)
		ftRed.Spec.HTTPReq.Body = "a=1&ts=1734912000"
		ftRed.Spec.HTTPReq.Header["Content-Type"] = "application/x-www-form-urlencoded"
		ftRed.Noise = []string{"^" + regexp.QuoteMeta(redCur) + "$"}
		ftLit := makeWireMock("form-ts-lit", "POST", "http://api.internal/v1/formts?cursor=page-two", `{"from":"lit"}`, base.Add(20*time.Millisecond), false)
		ftLit.Spec.HTTPReq.Body = "a=1&ts=1734912000"
		ftLit.Spec.HTTPReq.Header["Content-Type"] = "application/x-www-form-urlencoded"
		mm2 := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm2.Close)
		mm2.SetMocksWithWindow([]*models.Mock{ftRed}, []*models.Mock{ftLit}, base, base.Add(5*time.Second))
		matched, got, _, _, err = httpparser.MatchForWindowTest(context.Background(), "POST", "http://api.internal/v1/formts?cursor=page-two", fhd, []byte("a=1&ts=1734912999"), mm2, mm2, nil, true, true)
		if err != nil || !matched || got == nil || got.Name != "form-ts-lit" {
			t.Fatalf("form unix timestamp: matched=%v got=%v err=%v; want form-ts-lit", matched, got, err)
		}

		// 3. Reordered JSON with URLParams==nil + body noise on redacted mock vs un-noised literal.
		bnRed := makeWireMock("bodynoise-red", "POST", "http://api.internal/v1/bn?cursor="+redCur, `{"from":"red"}`, base.Add(10*time.Millisecond), true)
		bnRed.Spec.HTTPReq.URLParams = nil
		bnRed.Spec.HTTPReq.Body = `{"x":1,"secret":"RED_BODY_SECRET"}`
		bnRed.Spec.HTTPReq.Header["Content-Type"] = "application/json"
		bnRed.Noise = []string{"^" + regexp.QuoteMeta(redCur) + "$", `^RED_BODY_SECRET$`}
		bnLit := makeWireMock("bodynoise-lit", "POST", "http://api.internal/v1/bn?cursor=page-two", `{"from":"lit"}`, base.Add(20*time.Millisecond), false)
		bnLit.Spec.HTTPReq.URLParams = nil
		bnLit.Spec.HTTPReq.Body = `{"x":1,"secret":"plain-val"}`
		bnLit.Spec.HTTPReq.Header["Content-Type"] = "application/json"
		mm3 := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm3.Close)
		mm3.SetMocksWithWindow([]*models.Mock{bnRed}, []*models.Mock{bnLit}, base, base.Add(5*time.Second))
		jhd := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}, "Connection": {"close"}, "Content-Type": {"application/json"}}
		matched, got, _, _, err = httpparser.MatchForWindowTest(context.Background(), "POST", "http://api.internal/v1/bn?cursor=page-two", jhd, []byte(`{"secret":"plain-val","x":1}`), mm3, mm3, nil, true, true)
		if err != nil || !matched || got == nil || got.Name != "bodynoise-lit" {
			t.Fatalf("nil URLParams + bodynoise vs literal: matched=%v got=%v err=%v; want bodynoise-lit", matched, got, err)
		}
	})

	t.Run("sigv4_sts_token_redacted_with_unredacted_credential_keeps_urlnoise_parity", func(t *testing.T) {
		useE2EURLRedaction(t)
		t.Setenv(provenswitch.Env, "")
		redSTS := e2eRedactURL("LIVE_STS_TOK")
		recURL := "https://s3.us-east-1.amazonaws.com/bucket/key?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20261210%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20261210T000000Z&X-Amz-Expires=300&X-Amz-Security-Token=" + redSTS + "&X-Amz-SignedHeaders=host&X-Amz-Signature=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		liveURL := "https://s3.us-east-1.amazonaws.com/bucket/key?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAOTHERCREDENTIAL1%2F20261210%2Fus-west-2%2Fs3%2Faws4_request&X-Amz-Date=20261210T000000Z&X-Amz-Expires=300&X-Amz-Security-Token=LIVE_STS_TOK&X-Amz-SignedHeaders=host&X-Amz-Signature=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		m := makeWireMock("sigv4-sts-noise", "GET", recURL, `{"ok":true}`, base.Add(10*time.Millisecond), false)
		m.Noise = []string{"^" + regexp.QuoteMeta(redSTS) + "$"}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow(nil, []*models.Mock{m}, base, base.Add(5*time.Second))
		hd := http.Header{"Host": {"s3.us-east-1.amazonaws.com"}, "Accept": {"application/json"}, "Connection": {"close"}}
		matched, got, _, _, err := httpparser.MatchForWindowTest(context.Background(), "GET", liveURL, hd, nil, mm, mm, []string{"AKIA[A-Z0-9]+", "us-(east-1|west-2)", "[a-f0-9]{64}"}, true, true)
		if err != nil || !matched || got == nil || got.Name != "sigv4-sts-noise" {
			t.Fatalf("SigV4 redacted STS token + unredacted cred: matched=%v got=%v err=%v; want sigv4-sts-noise", matched, got, err)
		}
	})

	t.Run("correlation_ambiguity_and_variable_stage_tiering_and_ambiguity", func(t *testing.T) {
		useE2EURLRedaction(t)
		jhd := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}, "Connection": {"close"}, "Content-Type": {"application/json"}}

		// 1. Correlation ambiguity in PROVEN=0.
		t.Setenv(provenswitch.Env, "")
		redA := e2eRedactURL("alpha_corr")
		redB := e2eRedactURL("beta_corr")
		c1 := makeWireMock("corr-amb-1", "POST", "http://api.internal/v1/corr?a="+redA+"&b=beta_corr", `{"r":1}`, base.Add(10*time.Millisecond), false)
		c1.Spec.HTTPReq.Body = `{"nonce":"old-1","op":"go"}`
		c1.Spec.HTTPReq.Header["Content-Type"] = "application/json"
		c1.Spec.Correlations = []models.FieldCorrelation{{RequestPath: "body.nonce", ResponsePaths: []string{"body.nonce"}}}
		c1.Noise = []string{"^" + regexp.QuoteMeta(redA) + "$"}
		c2 := makeWireMock("corr-amb-2", "POST", "http://api.internal/v1/corr?a=alpha_corr&b="+redB, `{"r":2}`, base.Add(20*time.Millisecond), false)
		c2.Spec.HTTPReq.Body = `{"nonce":"old-2","op":"go"}`
		c2.Spec.HTTPReq.Header["Content-Type"] = "application/json"
		c2.Spec.Correlations = []models.FieldCorrelation{{RequestPath: "body.nonce", ResponsePaths: []string{"body.nonce"}}}
		c2.Noise = []string{"^" + regexp.QuoteMeta(redB) + "$"}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow(nil, []*models.Mock{c1, c2}, base, base.Add(5*time.Second))
		matched, got, _, _, err := httpparser.MatchWithCorrelationForWindowTest(context.Background(), "POST", "http://api.internal/v1/corr?a=alpha_corr&b=beta_corr", jhd, []byte(`{"nonce":"live-9","op":"go"}`), mm, mm, nil, true, true)
		if matched || got != nil || err == nil || !strings.Contains(err.Error(), "ambiguous") {
			t.Fatalf("correlation ambiguity: matched=%v got=%v err=%v; want ambiguous error", matched, got, err)
		}

		// 2. VariableStage literal vs redacted + plain literal vs variable redacted + ambiguity in PROVEN=1.
		t.Setenv(provenswitch.Env, "1")
		redSeg := e2eRedactURL("list_var")
		vRed := makeWireMock("var-red", "POST", "http://api.internal/v1/keys/"+redSeg, `{"echo":"rec-id","from":"var-red"}`, base.Add(10*time.Millisecond), false)
		vRed.Spec.HTTPReq.Body = `{"req_id":"rec-id"}`
		vRed.Spec.HTTPReq.Header["Content-Type"] = "application/json"
		vRed.Noise = []string{"^" + regexp.QuoteMeta(redSeg) + "$"}
		vRed.Spec.Variables = map[string]models.MockVariable{"rid": {Recorded: "rec-id", Bind: "body.req_id", Answer: []string{"body.echo"}, Echo: true}}

		vLit := makeWireMock("var-lit", "POST", "http://api.internal/v1/keys/list_var", `{"echo":"rec-id","from":"var-lit"}`, base.Add(20*time.Millisecond), false)
		vLit.Spec.HTTPReq.Body = `{"req_id":"rec-id"}`
		vLit.Spec.HTTPReq.Header["Content-Type"] = "application/json"
		vLit.Spec.Variables = map[string]models.MockVariable{"rid": {Recorded: "rec-id", Bind: "body.req_id", Answer: []string{"body.echo"}, Echo: true}}

		mmV1 := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmV1.Close)
		mmV1.SetMocksWithWindow(nil, []*models.Mock{vRed, vLit}, base, base.Add(5*time.Second))
		matched, got, _, _, err = httpparser.MatchForWindowTest(context.Background(), "POST", "http://api.internal/v1/keys/list_var", jhd, []byte(`{"req_id":"live-id-1"}`), mmV1, mmV1, nil, true, true)
		if err != nil || !matched || got == nil || got.Name != "var-lit" {
			t.Fatalf("variableStage var-red vs var-lit: matched=%v got=%v err=%v; want var-lit", matched, got, err)
		}

		pLit := makeWireMock("plain-lit", "POST", "http://api.internal/v1/keys/list_var", `{"from":"plain-lit"}`, base.Add(20*time.Millisecond), false)
		pLit.Spec.HTTPReq.Body = `{"req_id":"rec-id"}`
		pLit.Spec.HTTPReq.Header["Content-Type"] = "application/json"
		mmV2 := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmV2.Close)
		mmV2.SetMocksWithWindow(nil, []*models.Mock{vRed, pLit}, base, base.Add(5*time.Second))
		matched, got, _, _, err = httpparser.MatchForWindowTest(context.Background(), "POST", "http://api.internal/v1/keys/list_var", jhd, []byte(`{"req_id":"rec-id"}`), mmV2, mmV2, nil, true, true)
		if err != nil || !matched || got == nil || got.Name != "plain-lit" {
			t.Fatalf("variableStage var-red vs plain-lit: matched=%v got=%v err=%v; want plain-lit", matched, got, err)
		}

		vAmb1 := makeWireMock("var-amb-1", "POST", "http://api.internal/v1/vamb?a="+redA+"&b=beta_corr", `{"echo":"rec-id","r":1}`, base.Add(10*time.Millisecond), false)
		vAmb1.Spec.HTTPReq.Body = `{"req_id":"rec-id"}`
		vAmb1.Spec.HTTPReq.Header["Content-Type"] = "application/json"
		vAmb1.Noise = []string{"^" + regexp.QuoteMeta(redA) + "$"}
		vAmb1.Spec.Variables = map[string]models.MockVariable{"rid": {Recorded: "rec-id", Bind: "body.req_id", Answer: []string{"body.echo"}, Echo: true}}
		vAmb2 := makeWireMock("var-amb-2", "POST", "http://api.internal/v1/vamb?a=alpha_corr&b="+redB, `{"echo":"rec-id","r":2}`, base.Add(20*time.Millisecond), false)
		vAmb2.Spec.HTTPReq.Body = `{"req_id":"rec-id"}`
		vAmb2.Spec.HTTPReq.Header["Content-Type"] = "application/json"
		vAmb2.Noise = []string{"^" + regexp.QuoteMeta(redB) + "$"}
		vAmb2.Spec.Variables = map[string]models.MockVariable{"rid": {Recorded: "rec-id", Bind: "body.req_id", Answer: []string{"body.echo"}, Echo: true}}
		mmV3 := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmV3.Close)
		mmV3.SetMocksWithWindow(nil, []*models.Mock{vAmb1, vAmb2}, base, base.Add(5*time.Second))
		matched, got, _, _, err = httpparser.MatchForWindowTest(context.Background(), "POST", "http://api.internal/v1/vamb?a=alpha_corr&b=beta_corr", jhd, []byte(`{"req_id":"live-id-1"}`), mmV3, mmV3, nil, true, true)
		if matched || got != nil || err == nil || !strings.Contains(err.Error(), "ambiguous") {
			t.Fatalf("variableStage ambiguity: matched=%v got=%v err=%v; want ambiguous error", matched, got, err)
		}

		// 3. Real wire: ownCall with per-test redacted variable mock must NOT hide literal background mock.
		ptVarRed := makeWireMock("pt-var-red", "POST", "http://api.internal/v1/keys/"+redSeg, `{"echo":"rec-id","from":"pt-var-red"}`, base.Add(100*time.Millisecond), true)
		ptVarRed.Spec.HTTPReq.Body = `{"req_id":"rec-id"}`
		ptVarRed.Spec.HTTPReq.Header["Content-Type"] = "application/json"
		ptVarRed.Noise = []string{"^" + regexp.QuoteMeta(redSeg) + "$"}
		ptVarRed.Spec.Variables = map[string]models.MockVariable{"rid": {Recorded: "rec-id", Bind: "body.req_id", Answer: []string{"body.echo"}, Echo: true}}

		bgLit := makeWireMock("bg-lit-var", "POST", "http://api.internal/v1/keys/list_var", `{"from":"bg-lit"}`, base.Add(-time.Second), false)
		bgLit.Spec.HTTPReq.Body = `{"req_id":"rec-id"}`
		bgLit.Spec.HTTPReq.Header["Content-Type"] = "application/json"

		mmW := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmW.Close)
		mmW.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: base, End: base.Add(5 * time.Second)}})
		mmW.SetMocksWithWindow([]*models.Mock{ptVarRed}, []*models.Mock{bgLit}, models.BaseTime, base.Add(time.Hour))
		mmW.ServeExactBackground(models.RecordedWithS12Routing, []string{bgLit.Name}, nil)
		mmW.ServeExactPool(models.PoolKeyNone, []string{bgLit.Name})
		var staged []*models.Mock
		for _, mk := range mmW.StagedMocks() {
			if mk.Name == ptVarRed.Name {
				staged = append(staged, mk)
			}
		}
		mmW.ServeExactTest("test-1", staged)
		reqBody := `{"req_id":"rec-id"}`
		rawReq := fmt.Sprintf("POST /v1/keys/list_var HTTP/1.1\r\nHost: api.internal\r\nAccept: application/json\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(reqBody), reqBody)
		code, body, wireErr := sendRawHTTP1Wire(t, mmW, rawReq)
		if wireErr != nil || code != 200 || body != `{"from":"bg-lit"}` {
			t.Fatalf("ownCall var-red vs bg-lit wire: code=%d body=%q err=%v; want 200 bg-lit", code, body, wireErr)
		}
	})

	// Regression tests for learnedMatchOf (%2F boundaries, literal-over-redacted
	// tiering, and ambiguity 502 with Spec.ReqBodyNoise) and default-mode Pass-2
	// redacted mock yielding to literal Spec.ReqBodyNoise/userBodyNoise mock.
	t.Run("learnedMatchOf_reqbodynoise_enforces_encoded_slash_tiering_and_ambiguity", func(t *testing.T) {
		useE2EURLRedaction(t)
		t.Setenv(provenswitch.Env, "1")
		redSec := e2eRedactURL("my_secret")
		redA := e2eRedactURL("learn_a")
		redB := e2eRedactURL("learn_b")

		// 1. %2F route-boundary crossing must be rejected even when mock has Spec.ReqBodyNoise.
		m4Seg := makeWireMock("learn-4seg", "GET", "http://api.internal/v1/keys/"+redSec+"/all", `{"from":"4seg"}`, base.Add(10*time.Millisecond), false)
		m4Seg.Spec.HTTPReq.Header["X-Trace"] = "rec-0"
		m4Seg.Noise = []string{"^" + regexp.QuoteMeta(redSec) + "$"}
		m4Seg.Spec.ReqBodyNoise = map[string][]string{"header.x-trace": nil}
		mm1 := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm1.Close)
		mm1.SetMocksWithWindow(nil, []*models.Mock{m4Seg}, base, base.Add(5*time.Second))
		code, body, err := sendRawHTTP1Wire(t, mm1, "GET /v1/keys/my_secret%2Fall HTTP/1.1\r\nHost: api.internal\r\nAccept: application/json\r\nX-Trace: live-1\r\nConnection: close\r\n\r\n")
		if err != nil || code != 502 {
			t.Fatalf("learnedMatchOf %%2F crossing: code=%d body=%q err=%v; want 502", code, body, err)
		}

		// 2. Literal mock beats earlier redacted mock even when redacted mock has Spec.ReqBodyNoise.
		mRed := makeWireMock("learn-red", "GET", "http://api.internal/v1/keys/"+redA, `{"from":"learn-red"}`, base.Add(10*time.Millisecond), false)
		mRed.Spec.HTTPReq.Header["X-Trace"] = "rec-1"
		mRed.Noise = []string{"^" + regexp.QuoteMeta(redA) + "$"}
		mRed.Spec.ReqBodyNoise = map[string][]string{"header.x-trace": nil}
		mLit := makeWireMock("learn-lit", "GET", "http://api.internal/v1/keys/learn_a", `{"from":"learn-lit"}`, base.Add(20*time.Millisecond), false)
		mLit.Spec.HTTPReq.Header["X-Trace"] = "rec-1"
		mLit.Spec.ReqBodyNoise = map[string][]string{"header.x-trace": nil}
		mm2 := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm2.Close)
		mm2.SetMocksWithWindow(nil, []*models.Mock{mRed, mLit}, base, base.Add(5*time.Second))
		code, body, err = sendRawHTTP1Wire(t, mm2, "GET /v1/keys/learn_a HTTP/1.1\r\nHost: api.internal\r\nAccept: application/json\r\nX-Trace: live-2\r\nConnection: close\r\n\r\n")
		if err != nil || code != 200 || body != `{"from":"learn-lit"}` {
			t.Fatalf("learnedMatchOf literal vs redacted: code=%d body=%q err=%v; want 200 learn-lit", code, body, err)
		}

		// 3. Equal-tier redacted mocks with Spec.ReqBodyNoise must fail closed with wire 502.
		mAmb1 := makeWireMock("learn-amb-1", "GET", "http://api.internal/v1/amb/"+redA+"/learn_b", `{"from":"amb1"}`, base.Add(10*time.Millisecond), false)
		mAmb1.Spec.HTTPReq.Header["X-Trace"] = "rec-2"
		mAmb1.Noise = []string{"^" + regexp.QuoteMeta(redA) + "$"}
		mAmb1.Spec.ReqBodyNoise = map[string][]string{"header.x-trace": nil}
		mAmb2 := makeWireMock("learn-amb-2", "GET", "http://api.internal/v1/amb/learn_a/"+redB, `{"from":"amb2"}`, base.Add(20*time.Millisecond), false)
		mAmb2.Spec.HTTPReq.Header["X-Trace"] = "rec-2"
		mAmb2.Noise = []string{"^" + regexp.QuoteMeta(redB) + "$"}
		mAmb2.Spec.ReqBodyNoise = map[string][]string{"header.x-trace": nil}
		mm3 := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm3.Close)
		mm3.SetMocksWithWindow(nil, []*models.Mock{mAmb1, mAmb2}, base, base.Add(5*time.Second))
		code, body, err = sendRawHTTP1Wire(t, mm3, "GET /v1/amb/learn_a/learn_b HTTP/1.1\r\nHost: api.internal\r\nAccept: application/json\r\nX-Trace: live-3\r\nConnection: close\r\n\r\n")
		if err != nil || code != 502 {
			t.Fatalf("learnedMatchOf ambiguity: code=%d body=%q err=%v; want 502", code, body, err)
		}
	})

	t.Run("default_mode_pass2_redacted_yields_to_literal_reqbodynoise", func(t *testing.T) {
		useE2EURLRedaction(t)
		t.Setenv(provenswitch.Env, "")
		redCur := e2eRedactURL("page-two")
		jhd := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}, "Content-Type": {"application/json"}, "Connection": {"close"}}

		mRed := makeWireMock("pass2-red", "POST", "http://api.internal/v1/p2?cursor="+redCur, `{"from":"pass2-red"}`, base.Add(10*time.Millisecond), true)
		mRed.Spec.HTTPReq.Body = `{"x":1,"ts":"RED_TS"}`
		mRed.Spec.HTTPReq.Header["Content-Type"] = "application/json"
		mRed.Noise = []string{"^" + regexp.QuoteMeta(redCur) + "$", "^RED_TS$"}

		mLit := makeWireMock("reqnoise-lit", "POST", "http://api.internal/v1/p2?cursor=page-two", `{"from":"reqnoise-lit"}`, base.Add(20*time.Millisecond), true)
		mLit.Spec.HTTPReq.Body = `{"x":1,"ts":"old-1"}`
		mLit.Spec.HTTPReq.Header["Content-Type"] = "application/json"
		mLit.Spec.ReqBodyNoise = map[string][]string{"body.ts": nil}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow([]*models.Mock{mRed, mLit}, nil, base, base.Add(5*time.Second))
		matched, got, _, _, err := httpparser.MatchForWindowTest(context.Background(), "POST", "http://api.internal/v1/p2?cursor=page-two", jhd, []byte(`{"x":1,"ts":"new-2"}`), mm, mm, nil, true, true)
		if err != nil || !matched || got == nil || got.Name != "reqnoise-lit" {
			t.Fatalf("Pass-2 redacted vs literal ReqBodyNoise: matched=%v got=%v err=%v; want reqnoise-lit", matched, got, err)
		}
	})

	t.Run("sr1_b1_b2_b3_b4_b5_regressions", func(t *testing.T) {
		useE2EURLRedaction(t)
		jhd := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}, "Content-Type": {"application/json"}, "Connection": {"close"}}

		// B1: SchemaMatch repeated redacted query params in URL when URLParams holds a joined redacted string.
		t.Run("b1_repeated_url_query_fallback_when_urlparams_joined", func(t *testing.T) {
			t.Setenv(provenswitch.Env, "")
			red1, red2 := e2eRedactURL("realt1"), e2eRedactURL("realt2")
			redJoined := e2eRedactURL("realt1, realt2")
			m := makeWireMock("rep-q", "GET", "http://api.internal/r?token="+red1+"&token="+red2, `{"from":"rep-q"}`, base.Add(10*time.Millisecond), false)
			m.Spec.HTTPReq.URLParams = map[string]string{"token": redJoined}
			m.Noise = []string{"^" + regexp.QuoteMeta(red1) + "$", "^" + regexp.QuoteMeta(red2) + "$", "^" + regexp.QuoteMeta(redJoined) + "$"}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetMocksWithWindow(nil, []*models.Mock{m}, base, base.Add(5*time.Second))
			// Reversed order on live request: joined URLParams fails, URL fallback must succeed.
			matched, got, _, _, err := httpparser.MatchForWindowTest(context.Background(), "GET", "http://api.internal/r?token=realt2&token=realt1", hd, nil, mm, mm, nil, true, true)
			if err != nil || !matched || got == nil || got.Name != "rep-q" {
				t.Fatalf("B1 repeated URL query fallback: matched=%v got=%v err=%v; want rep-q", matched, got, err)
			}
		})

		// B2: keyedExactBody must not let 1-slot redacted query byte-equal mock steal from (or fail ambiguous over) 0-slot literal ReqBodyNoise mock.
		t.Run("b2_keyed_exact_body_defers_redacted_query_to_literal_reqbodynoise", func(t *testing.T) {
			t.Setenv(provenswitch.Env, "")
			redSec1 := e2eRedactURL("live_sec")
			redSec2 := e2eRedactURL("live_other")
			mLit := makeWireMock("b2-lit", "POST", "http://api.internal/api/orders?api_secret=live_sec&tag=live_other", `{"from":"b2-lit"}`, base.Add(10*time.Millisecond), true)
			mLit.Spec.HTTPReq.Body = `{"item":"book","ts":"1000"}`
			mLit.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			mLit.Spec.ReqBodyNoise = map[string][]string{"body.ts": nil}

			mRed1 := makeWireMock("b2-red1", "POST", "http://api.internal/api/orders?api_secret="+redSec1+"&tag=live_other", `{"from":"b2-red1"}`, base.Add(20*time.Millisecond), true)
			mRed1.Spec.HTTPReq.Body = `{"item":"book","ts":"2000"}`
			mRed1.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			mRed1.Noise = []string{"^" + regexp.QuoteMeta(redSec1) + "$"}

			mRed2 := makeWireMock("b2-red2", "POST", "http://api.internal/api/orders?api_secret=live_sec&tag="+redSec2, `{"from":"b2-red2"}`, base.Add(30*time.Millisecond), true)
			mRed2.Spec.HTTPReq.Body = `{"item":"book","ts":"2000"}`
			mRed2.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			mRed2.Noise = []string{"^" + regexp.QuoteMeta(redSec2) + "$"}

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetMocksWithWindow([]*models.Mock{mRed1, mRed2, mLit}, nil, base, base.Add(5*time.Second))
			matched, got, _, _, err := httpparser.MatchForWindowTest(context.Background(), "POST", "http://api.internal/api/orders?api_secret=live_sec&tag=live_other", jhd, []byte(`{"item":"book","ts":"2000"}`), mm, mm, nil, true, true)
			if err != nil || !matched || got == nil || got.Name != "b2-lit" {
				t.Fatalf("B2 keyedExactBody redacted query vs literal ReqBodyNoise: matched=%v got=%v err=%v; want b2-lit", matched, got, err)
			}
		})

		// B3a: learnedMatchOf with %2F in liveEscaped must NOT drop 0-slot literal mock (Noise: nil).
		t.Run("b3a_learned_match_encoded_slash_keeps_literal_over_redacted", func(t *testing.T) {
			t.Setenv(provenswitch.Env, "1")
			redSec := e2eRedactURL("live-secret")
			mRed := makeWireMock("b3a-red", "GET", "http://api.internal/files/dir%2Fsub/"+redSec, `{"from":"b3a-red"}`, base.Add(10*time.Millisecond), false)
			mRed.Spec.HTTPReq.Header["X-Trace"] = "rec-1"
			mRed.Noise = []string{"^" + regexp.QuoteMeta(redSec) + "$"}
			mRed.Spec.ReqBodyNoise = map[string][]string{"header.x-trace": nil}

			mLit := makeWireMock("b3a-lit", "GET", "http://api.internal/files/dir%2Fsub/live-secret", `{"from":"b3a-lit"}`, base.Add(20*time.Millisecond), false)
			mLit.Spec.HTTPReq.Header["X-Trace"] = "rec-1"
			mLit.Spec.ReqBodyNoise = map[string][]string{"header.x-trace": nil}

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetMocksWithWindow(nil, []*models.Mock{mRed, mLit}, base, base.Add(5*time.Second))
			code, body, err := sendRawHTTP1Wire(t, mm, "GET /files/dir%2Fsub/live-secret HTTP/1.1\r\nHost: api.internal\r\nAccept: application/json\r\nX-Trace: live-2\r\nConnection: close\r\n\r\n")
			if err != nil || code != 200 || body != `{"from":"b3a-lit"}` {
				t.Fatalf("B3a learnedMatchOf %%2F literal vs redacted: code=%d body=%q err=%v; want 200 b3a-lit", code, body, err)
			}
		})

		// B4: httpURLRedactedSlots + sameRoute with %20 + Spec.Variables must match mVar alone AND still count the redacted segment so plain literal beats variable+redacted.
		t.Run("b4_percent20_with_variable_still_counts_redacted_slots", func(t *testing.T) {
			t.Setenv(provenswitch.Env, "1")
			redTok := e2eRedactURL("live tok")
			makeVar := func() *models.Mock {
				mVar := makeWireMock("b4-var-red", "GET", "http://api.internal/users/u-rec/items/"+strings.ReplaceAll(redTok, " ", "%20"), `{"echo":"u-rec","from":"b4-var-red"}`, base.Add(10*time.Millisecond), false)
				mVar.Noise = []string{"^" + regexp.QuoteMeta(redTok) + "$"}
				mVar.Spec.Variables = map[string]models.MockVariable{"uid": {Recorded: "u-rec", Bind: "url.path[1]", Answer: []string{"body.echo"}, Echo: true}}
				return mVar
			}
			// 1. mVar alone MUST match live %20 redacted path via sameRoute per-segment unescape.
			mmAlone := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mmAlone.Close)
			mmAlone.SetMocksWithWindow(nil, []*models.Mock{makeVar()}, base, base.Add(5*time.Second))
			mmAlone.SetExactMatching(true)
			codeAlone, bodyAlone, errAlone := sendRawHTTP1Wire(t, mmAlone, "GET /users/u-live/items/live%20tok HTTP/1.1\r\nHost: api.internal\r\nAccept: application/json\r\nConnection: close\r\n\r\n")
			if errAlone != nil || codeAlone != 200 || bodyAlone != `{"echo":"u-live","from":"b4-var-red"}` {
				t.Fatalf("B4 mVar alone with %%20 redacted segment: code=%d body=%q err=%v; want 200 echo u-live", codeAlone, bodyAlone, errAlone)
			}

			// 2. With plain literal mock alongside mVar, plain literal (0 slots) beats mVar (1 slot).
			mLit := makeWireMock("b4-plain-lit", "GET", "http://api.internal/users/u-live/items/live%20tok", `{"from":"b4-plain-lit"}`, base.Add(20*time.Millisecond), false)
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetMocksWithWindow(nil, []*models.Mock{makeVar(), mLit}, base, base.Add(5*time.Second))
			mm.SetExactMatching(true)
			code, body, err := sendRawHTTP1Wire(t, mm, "GET /users/u-live/items/live%20tok HTTP/1.1\r\nHost: api.internal\r\nAccept: application/json\r\nConnection: close\r\n\r\n")
			if err != nil || code != 200 || body != `{"from":"b4-plain-lit"}` {
				t.Fatalf("B4 %%20 + variable redacted slots: code=%d body=%q err=%v; want 200 b4-plain-lit", code, body, err)
			}
		})

		// B5: Canonical reordered JSON 0-slot literal peer beats 1-slot redacted Pass-1 byte-equal mock.
		t.Run("b5_reordered_json_literal_beats_redacted_pass1_byte_equal", func(t *testing.T) {
			t.Setenv(provenswitch.Env, "")
			redSec := e2eRedactURL("live_sec")
			mRed := makeWireMock("b5-red", "POST", "http://api.internal/api/canon?api_secret="+redSec, `{"from":"b5-red"}`, base.Add(10*time.Millisecond), true)
			mRed.Spec.HTTPReq.Body = `{"b":2,"a":1}`
			mRed.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			mRed.Noise = []string{"^" + regexp.QuoteMeta(redSec) + "$"}

			mLit := makeWireMock("b5-lit", "POST", "http://api.internal/api/canon?api_secret=live_sec", `{"from":"b5-lit"}`, base.Add(20*time.Millisecond), true)
			mLit.Spec.HTTPReq.Body = `{"a":1,"b":2}`
			mLit.Spec.HTTPReq.Header["Content-Type"] = "application/json"

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetMocksWithWindow([]*models.Mock{mRed, mLit}, nil, base, base.Add(5*time.Second))
			matched, got, _, _, err := httpparser.MatchForWindowTest(context.Background(), "POST", "http://api.internal/api/canon?api_secret=live_sec", jhd, []byte(`{"b":2,"a":1}`), mm, mm, nil, true, true)
			if err != nil || !matched || got == nil || got.Name != "b5-lit" {
				t.Fatalf("B5 canonical JSON literal vs redacted Pass-1: matched=%v got=%v err=%v; want b5-lit", matched, got, err)
			}
		})
	})
}

func BenchmarkRedactedURL_Pool2000(b *testing.B) {
	for _, withRedaction := range []bool{false, true} {
		for _, proven := range []string{"", "1"} {
			for _, k := range []int{0, 5, 50} {
				b.Run(fmt.Sprintf("redaction=%v/proven=%s/pool=2000/hidden=%d", withRedaction, proven, k), func(b *testing.B) {
					if withRedaction {
						useE2EURLRedaction(b)
					} else {
						httpparser.SetURLRedaction(nil)
					}
					b.Setenv(provenswitch.Env, proven)
					var recs []e2eRec
					for i := 0; i < 2000; i++ {
						r := e2eRec{name: fmt.Sprintf("m%05d", i), method: "GET", url: fmt.Sprintf("http://api.internal/v1/res%d/items", i)}
						for j := 0; j < k; j++ {
							r.hidden = append(r.hidden, fmt.Sprintf("tok_%06d_%04d_AbCdEfGhIjKlMnOpQrSt", i, j))
						}
						recs = append(recs, r)
					}
					mm := e2eStore(b, false, recs)
					hd := http.Header{"Host": {"api.internal"}, "Accept": {"application/json"}}
					for w := 0; w < 3; w++ {
						_, _, _, _, _ = httpparser.MatchForWindowTest(context.Background(), "GET", "http://api.internal/v1/res1500/items", hd, nil, mm, mm, nil, true, true)
					}
					b.ReportAllocs()
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						_, _, _, _, _ = httpparser.MatchForWindowTest(context.Background(), "GET", "http://api.internal/v1/res1500/items", hd, nil, mm, mm, nil, true, true)
					}
				})
			}
		}
	}
}
