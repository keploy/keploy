package http

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// testRedactionHooks is a minimal in-package HTTPRedactionHooks double used to
// verify the OSS hook contract in both lax and strict modes without embedding
// enterprise matching algorithms in OSS.
type testRedactionHooks struct {
	redactPath    func(liveEscapedPath string) (string, bool)
	preferHeaders func(live http.Header, candidates []*models.Mock) []*models.Mock
	headerMatch   func(name, recVal, liveVal string, recIsNoise bool) bool
	queryParam    func(liveQuery url.Values, name, recVal, liveVal string, mockNoise []string) bool
	queryValues   func(liveQuery url.Values, name string, recVals, liveVals []string, mask func(string) string, mockNoise []string) bool
	malformedRaw  func(recRaw, liveRaw string, liveQuery url.Values, mockNoise []string) bool
	newLiveBody   func(liveCT string, liveBody []byte) LiveBodyMatcher
	livePrintSkip func(liveCT string, liveBody []byte) bool
	newStrictBody func(recCT, liveCT string, recBody, liveBody []byte, mockNoise []string) StrictBodyMatcher
}

func (h *testRedactionHooks) RedactURLPath(p string) (string, bool) {
	if h.redactPath != nil {
		return h.redactPath(p)
	}
	return "", false
}

func (h *testRedactionHooks) PreferHeaderMatches(live http.Header, cands []*models.Mock) []*models.Mock {
	if h.preferHeaders != nil {
		return h.preferHeaders(live, cands)
	}
	return cands
}

func (h *testRedactionHooks) HeaderValueMatches(name, recVal, liveVal string, recIsNoise bool) bool {
	if h.headerMatch != nil {
		return h.headerMatch(name, recVal, liveVal, recIsNoise)
	}
	return false
}

func (h *testRedactionHooks) QueryParamMatches(liveQuery url.Values, name, recVal, liveVal string, mockNoise []string) bool {
	if h.queryParam != nil {
		return h.queryParam(liveQuery, name, recVal, liveVal, mockNoise)
	}
	return false
}

func (h *testRedactionHooks) QueryValuesMatch(liveQuery url.Values, name string, recVals, liveVals []string, mask func(string) string, mockNoise []string) bool {
	if h.queryValues != nil {
		return h.queryValues(liveQuery, name, recVals, liveVals, mask, mockNoise)
	}
	return false
}

func (h *testRedactionHooks) MalformedRawQueryMatches(recRaw, liveRaw string, liveQuery url.Values, mockNoise []string) bool {
	if h.malformedRaw != nil {
		return h.malformedRaw(recRaw, liveRaw, liveQuery, mockNoise)
	}
	return recRaw == liveRaw
}

func (h *testRedactionHooks) NewLiveBodyMatcher(liveCT string, liveBody []byte) LiveBodyMatcher {
	if h.newLiveBody != nil {
		return h.newLiveBody(liveCT, liveBody)
	}
	return nil
}

func (h *testRedactionHooks) LivePrintBypass(liveCT string, liveBody []byte) bool {
	if h.livePrintSkip != nil {
		return h.livePrintSkip(liveCT, liveBody)
	}
	return false
}

func (h *testRedactionHooks) NewStrictBodyMatcher(recCT, liveCT string, recBody, liveBody []byte, mockNoise []string) StrictBodyMatcher {
	if h.newStrictBody != nil {
		return h.newStrictBody(recCT, liveCT, recBody, liveBody, mockNoise)
	}
	return nil
}

type funcLiveBodyMatcher struct {
	match func(*models.Mock) bool
}

func (f funcLiveBodyMatcher) Match(m *models.Mock) bool { return f.match(m) }

type testStrictBodyMatcher struct {
	whole     func() bool
	jsonLeaf  func(path []JSONPathStep, rec, live any) bool
	formField func(name string, recVals, liveVals []string) bool
	mpPart    func(index int, partName, fileName string, recData, liveData []byte) bool
}

func (s *testStrictBodyMatcher) WholeBodyMatches() bool {
	if s.whole != nil {
		return s.whole()
	}
	return false
}

func (s *testStrictBodyMatcher) JSONLeafMatches(path []JSONPathStep, rec, live any) bool {
	if s.jsonLeaf != nil {
		return s.jsonLeaf(path, rec, live)
	}
	return false
}

func (s *testStrictBodyMatcher) FormFieldMatches(name string, recVals, liveVals []string) bool {
	if s.formField != nil {
		return s.formField(name, recVals, liveVals)
	}
	return false
}

func (s *testStrictBodyMatcher) MultipartPartMatches(index int, partName, fileName string, recData, liveData []byte) bool {
	if s.mpPart != nil {
		return s.mpPart(index, partName, fileName, recData, liveData)
	}
	return false
}

func withTestRedactionHooks(t *testing.T, h HTTPRedactionHooks) {
	t.Helper()
	SetHTTPRedactionHooks(h)
	t.Cleanup(func() { SetHTTPRedactionHooks(nil) })
}

func makeTestHTTPMock(name, method, rawURL string, headers map[string]string, body string, noise []string) *models.Mock {
	u, _ := parseRecordedURL(rawURL)
	params := map[string]string{}
	if u != nil && u.RawQuery != "" {
		for k, vs := range u.Query() {
			params[k] = strings.Join(vs, ", ")
		}
	}
	return &models.Mock{
		Kind:  models.HTTP,
		Name:  name,
		Noise: noise,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method:    models.Method(method),
				URL:       rawURL,
				URLParams: params,
				Header:    headers,
				Body:      body,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       `{"mock":"` + name + `"}`,
			},
		},
	}
}

func makeTestReq(method, rawURL string, headers http.Header, body string) *req {
	u, _ := url.Parse(rawURL)
	if headers == nil {
		headers = http.Header{}
	}
	return &req{
		method: method,
		url:    u,
		header: headers,
		body:   []byte(body),
	}
}

func TestHTTPRedactionHooks_PathMatchingLaxAndStrict(t *testing.T) {
	withTestRedactionHooks(t, &testRedactionHooks{
		redactPath: func(liveEscapedPath string) (string, bool) {
			if strings.Contains(liveEscapedPath, "secret-tok-A") {
				return strings.ReplaceAll(liveEscapedPath, "secret-tok-A", "RED_TOK_A"), true
			}
			return "", false
		},
	})

	h := &HTTP{Logger: zap.NewNop()}
	mock := makeTestHTTPMock("m-a", "GET", "http://api.example/v1/items/RED_TOK_A/info", map[string]string{"Host": "api.example"}, "", nil)

	for _, proven := range []string{"0", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			ownReq := makeTestReq("GET", "http://api.example/v1/items/secret-tok-A/info", http.Header{"Host": {"api.example"}}, "")
			wrongReq := makeTestReq("GET", "http://api.example/v1/items/secret-tok-B/info", http.Header{"Host": {"api.example"}}, "")

			got, err := h.SchemaMatch(context.Background(), ownReq, []*models.Mock{mock}, nil, nil, false)
			if err != nil || len(got) != 1 {
				t.Fatalf("SchemaMatch own path: got=%d err=%v, want 1", len(got), err)
			}
			gotWrong, err := h.SchemaMatch(context.Background(), wrongReq, []*models.Mock{mock}, nil, nil, false)
			if err != nil || len(gotWrong) != 0 {
				t.Fatalf("SchemaMatch wrong path: got=%d err=%v, want 0", len(gotWrong), err)
			}

			// Strict diff + sieve + index
			sieveOwn := newStrictSieve(ownReq, strictNoise{})
			if !sieveOwn.mayBe(mock) {
				t.Fatal("strictSieve.mayBe rejected redacted own path")
			}
			sieveWrong := newStrictSieve(wrongReq, strictNoise{})
			if sieveWrong.mayBe(mock) {
				t.Fatal("strictSieve.mayBe accepted wrong path")
			}
			if diffs := strictDiff(context.Background(), ownReq, destination{host: "api.example"}, mock, strictNoise{}); len(diffs) != 0 {
				t.Fatalf("strictDiff own path: unexpected diffs %+v", diffs)
			}
			if diffs := strictDiff(context.Background(), wrongReq, destination{host: "api.example"}, mock, strictNoise{}); len(diffs) == 0 {
				t.Fatal("strictDiff wrong path: expected diff, got none")
			}
		})
	}
}

func TestHTTPRedactionHooks_QueryParamRefusesWrongValueBothModes(t *testing.T) {
	// Verifies wrong-value refusal for single and multi-valued query redaction in
	// both lax SchemaMatch and strict strictDiff.
	redact := func(name, live string) (string, bool) {
		if name == "otp" {
			return "RED_" + live, true
		}
		return "", false
	}
	withTestRedactionHooks(t, &testRedactionHooks{
		queryParam: func(_ url.Values, name, recVal, liveVal string, mockNoise []string) bool {
			if red, ok := redact(name, liveVal); ok && red == recVal {
				return true
			}
			if nc := util.NewNoiseChecker(mockNoise); nc != nil && nc.IsNoisy(recVal) {
				return "VAL_"+liveVal == recVal
			}
			return false
		},
		queryValues: func(_ url.Values, name string, recVals, liveVals []string, _ func(string) string, _ []string) bool {
			if len(recVals) != len(liveVals) {
				return false
			}
			mapped := make([]string, len(liveVals))
			for i, lv := range liveVals {
				if red, ok := redact(name, lv); ok {
					mapped[i] = red
				} else {
					mapped[i] = lv
				}
			}
			slices.Sort(mapped)
			rc := slices.Clone(recVals)
			slices.Sort(rc)
			return slices.Equal(rc, mapped)
		},
	})

	h := &HTTP{Logger: zap.NewNop()}
	mockA := makeTestHTTPMock("m-a", "GET", "http://api.example/v1/verify?otp=RED_4821", map[string]string{"Host": "api.example"}, "", []string{"^RED_4821$"})
	mockB := makeTestHTTPMock("m-b", "GET", "http://api.example/v1/verify?otp=RED_9310", map[string]string{"Host": "api.example"}, "", []string{"^RED_9310$"})
	mockVal := makeTestHTTPMock("m-val", "GET", "http://api.example/v1/verify?code=VAL_4821", map[string]string{"Host": "api.example"}, "", []string{"^VAL_4821$"})
	mockNoNoise := makeTestHTTPMock("m-non", "GET", "http://api.example/v1/verify?code=VAL_4821", map[string]string{"Host": "api.example"}, "", nil)

	for _, proven := range []string{"0", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			reqA := makeTestReq("GET", "http://api.example/v1/verify?otp=4821", http.Header{"Host": {"api.example"}}, "")
			reqWrong := makeTestReq("GET", "http://api.example/v1/verify?otp=7777", http.Header{"Host": {"api.example"}}, "")

			got, err := h.SchemaMatch(context.Background(), reqA, []*models.Mock{mockA, mockB}, nil, nil, false)
			if err != nil || len(got) != 1 || got[0].Name != "m-a" {
				t.Fatalf("SchemaMatch own query: got=%v err=%v, want [m-a]", mockNamesOf(got), err)
			}
			gotWrong, err := h.SchemaMatch(context.Background(), reqWrong, []*models.Mock{mockA, mockB}, nil, nil, false)
			if err != nil || len(gotWrong) != 0 {
				t.Fatalf("SchemaMatch wrong query must miss: got=%v err=%v", mockNamesOf(gotWrong), err)
			}
			if diffs := strictDiff(context.Background(), reqA, destination{host: "api.example"}, mockA, strictNoise{}); len(diffs) != 0 {
				t.Fatalf("strictDiff own query: unexpected diffs %+v", diffs)
			}
			if diffs := strictDiff(context.Background(), reqWrong, destination{host: "api.example"}, mockA, strictNoise{}); len(diffs) == 0 {
				t.Fatal("strictDiff wrong query must report diff")
			}

			// Propagated nameless query param: allowed only when listed in Mock.Noise and matching live value.
			reqCodeOwn := makeTestReq("GET", "http://api.example/v1/verify?code=4821", http.Header{"Host": {"api.example"}}, "")
			reqCodeWrong := makeTestReq("GET", "http://api.example/v1/verify?code=9999", http.Header{"Host": {"api.example"}}, "")

			if got, _ := h.SchemaMatch(context.Background(), reqCodeOwn, []*models.Mock{mockVal}, nil, nil, false); len(got) != 1 {
				t.Fatalf("SchemaMatch noise-listed value param own: got %d, want 1", len(got))
			}
			if got, _ := h.SchemaMatch(context.Background(), reqCodeWrong, []*models.Mock{mockVal}, nil, nil, false); len(got) != 0 {
				t.Fatalf("SchemaMatch noise-listed value param wrong: got %d, want 0", len(got))
			}
			if got, _ := h.SchemaMatch(context.Background(), reqCodeOwn, []*models.Mock{mockNoNoise}, nil, nil, false); len(got) != 0 {
				t.Fatalf("SchemaMatch non-noise value param must be refused: got %d, want 0", len(got))
			}
			if diffs := strictDiff(context.Background(), reqCodeWrong, destination{host: "api.example"}, mockVal, strictNoise{}); len(diffs) == 0 {
				t.Fatal("strictDiff wrong noise-listed query value must fail")
			}
			if diffs := strictDiff(context.Background(), reqCodeOwn, destination{host: "api.example"}, mockNoNoise, strictNoise{}); len(diffs) == 0 {
				t.Fatal("strictDiff non-noise query value must fail")
			}
		})
	}
}

func TestHTTPRedactionHooks_MalformedBarePieceFailClosedBothModes(t *testing.T) {
	// Verifies benign malformed bare piece (?%zz&u=1) matches own call,
	// misses different user (?%zz&u=2), and refuses differing bare piece
	// (?%yy&u=1) or differing key (?%zz&v=1) in both lax and strict modes.
	withTestRedactionHooks(t, &testRedactionHooks{
		malformedRaw: func(recRaw, liveRaw string, _ url.Values, _ []string) bool {
			if recRaw == liveRaw {
				return true
			}
			recSegs := strings.Split(recRaw, "&")
			liveSegs := strings.Split(liveRaw, "&")
			if len(recSegs) != len(liveSegs) {
				return false
			}
			for i := range recSegs {
				if recSegs[i] == liveSegs[i] {
					continue
				}
				rk, rv, rHasEq := strings.Cut(recSegs[i], "=")
				lk, lv, lHasEq := strings.Cut(liveSegs[i], "=")
				if !rHasEq || !lHasEq || rk != lk {
					return false
				}
				if rk == "otp" && rv == "RED_"+lv {
					continue
				}
				return false
			}
			return true
		},
	})

	h := &HTTP{Logger: zap.NewNop()}
	mockBare := makeTestHTTPMock("m-bare", "GET", "http://api.example/v1/s?%zz&u=1", map[string]string{"Host": "api.example"}, "", nil)
	mockMixed := makeTestHTTPMock("m-mixed", "GET", "http://api.example/v1/s?q=100%&otp=RED_4821", map[string]string{"Host": "api.example"}, "", []string{"^RED_4821$"})

	for _, proven := range []string{"0", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			ownBare := makeTestReq("GET", "http://api.example/v1/s?%zz&u=1", http.Header{"Host": {"api.example"}}, "")
			wrongUser := makeTestReq("GET", "http://api.example/v1/s?%zz&u=2", http.Header{"Host": {"api.example"}}, "")
			wrongBare := makeTestReq("GET", "http://api.example/v1/s?%yy&u=1", http.Header{"Host": {"api.example"}}, "")
			wrongKey := makeTestReq("GET", "http://api.example/v1/s?%zz&v=1", http.Header{"Host": {"api.example"}}, "")

			if got, _ := h.SchemaMatch(context.Background(), ownBare, []*models.Mock{mockBare}, nil, nil, false); len(got) != 1 {
				t.Fatalf("lax own bare malformed query: got %d, want 1", len(got))
			}
			if got, _ := h.SchemaMatch(context.Background(), wrongUser, []*models.Mock{mockBare}, nil, nil, false); len(got) != 0 {
				t.Fatalf("lax wrong user on bare malformed query: got %d, want 0", len(got))
			}
			if got, _ := h.SchemaMatch(context.Background(), wrongBare, []*models.Mock{mockBare}, nil, nil, false); len(got) != 0 {
				t.Fatalf("lax differing bare malformed piece must miss: got %d, want 0", len(got))
			}
			if got, _ := h.SchemaMatch(context.Background(), wrongKey, []*models.Mock{mockBare}, nil, nil, false); len(got) != 0 {
				t.Fatalf("lax differing key on malformed query must miss: got %d, want 0", len(got))
			}

			if diffs := strictDiff(context.Background(), ownBare, destination{host: "api.example"}, mockBare, strictNoise{}); len(diffs) != 0 {
				t.Fatalf("strict own bare malformed query: unexpected diffs %+v", diffs)
			}
			if diffs := strictDiff(context.Background(), wrongUser, destination{host: "api.example"}, mockBare, strictNoise{}); len(diffs) == 0 {
				t.Fatal("strict wrong user on bare malformed query must diff")
			}
			if diffs := strictDiff(context.Background(), wrongBare, destination{host: "api.example"}, mockBare, strictNoise{}); len(diffs) == 0 {
				t.Fatal("strict differing bare malformed piece must diff")
			}

			// Mixed benign malformed + redacted secret piece
			ownMixed := makeTestReq("GET", "http://api.example/v1/s?q=100%&otp=4821", http.Header{"Host": {"api.example"}}, "")
			wrongMixed := makeTestReq("GET", "http://api.example/v1/s?q=100%&otp=9999", http.Header{"Host": {"api.example"}}, "")
			if got, _ := h.SchemaMatch(context.Background(), ownMixed, []*models.Mock{mockMixed}, nil, nil, false); len(got) != 1 {
				t.Fatalf("lax mixed malformed+redacted own: got %d, want 1", len(got))
			}
			if got, _ := h.SchemaMatch(context.Background(), wrongMixed, []*models.Mock{mockMixed}, nil, nil, false); len(got) != 0 {
				t.Fatalf("lax mixed malformed+redacted wrong: got %d, want 0", len(got))
			}
			if diffs := strictDiff(context.Background(), ownMixed, destination{host: "api.example"}, mockMixed, strictNoise{}); len(diffs) != 0 {
				t.Fatalf("strict mixed malformed+redacted own: unexpected diffs %+v", diffs)
			}
			if diffs := strictDiff(context.Background(), wrongMixed, destination{host: "api.example"}, mockMixed, strictNoise{}); len(diffs) == 0 {
				t.Fatal("strict mixed malformed+redacted wrong must diff")
			}
		})
	}
}

func TestHTTPRedactionHooks_HeadersNoBlindExcuseAndPreference(t *testing.T) {
	// Verifies no blind header excuse when hooks are active and that header
	// redaction distinguishes users and rejects unrecorded live header values.
	withTestRedactionHooks(t, &testRedactionHooks{
		preferHeaders: func(live http.Header, candidates []*models.Mock) []*models.Mock {
			lv := live.Get("X-Otp")
			want := "RED_" + lv
			var out []*models.Mock
			for _, m := range candidates {
				if m.Spec.HTTPReq.Header["X-Otp"] == want {
					out = append(out, m)
				}
			}
			if len(out) > 0 {
				return out
			}
			return candidates
		},
		headerMatch: func(name, recVal, liveVal string, recIsNoise bool) bool {
			if name == "x-otp" {
				return recVal == "RED_"+liveVal
			}
			return recIsNoise && recVal == "VAL_"+liveVal
		},
	})

	mockA := makeTestHTTPMock("m-a", "GET", "http://api.example/v1/me", map[string]string{"Host": "api.example", "X-Otp": "RED_4821"}, "", []string{"^RED_4821$"})
	mockB := makeTestHTTPMock("m-b", "GET", "http://api.example/v1/me", map[string]string{"Host": "api.example", "X-Otp": "RED_9310"}, "", []string{"^RED_9310$"})

	// Strict: own matches, other user and unrecorded value MUST NOT be blindly excused.
	reqA := makeTestReq("GET", "http://api.example/v1/me", http.Header{"Host": {"api.example"}, "X-Otp": {"4821"}}, "")
	reqC := makeTestReq("GET", "http://api.example/v1/me", http.Header{"Host": {"api.example"}, "X-Otp": {"0000"}}, "")

	if diffs := strictDiff(context.Background(), reqA, destination{host: "api.example"}, mockA, strictNoise{}); len(diffs) != 0 {
		t.Fatalf("strictDiff own header: unexpected diffs %+v", diffs)
	}
	if diffs := strictDiff(context.Background(), reqA, destination{host: "api.example"}, mockB, strictNoise{}); len(diffs) == 0 {
		t.Fatal("strictDiff wrong user's mock must not blindly excuse redacted header")
	}
	if diffs := strictDiff(context.Background(), reqC, destination{host: "api.example"}, mockA, strictNoise{}); len(diffs) == 0 {
		t.Fatal("strictDiff unrecorded live header must be refused")
	}

	// Lax header preference narrows multi-candidate set to the matching user.
	hooks := loadHTTPRedactionHooks()
	pref := hooks.PreferHeaderMatches(reqA.header, []*models.Mock{mockB, mockA})
	if len(pref) != 1 || pref[0].Name != "m-a" {
		t.Fatalf("PreferHeaderMatches: got %v, want [m-a]", mockNamesOf(pref))
	}
}

func TestHTTPRedactionHooks_FormAndBodyStrictAndLaxRefuseWrongAndNonNoise(t *testing.T) {
	// Verifies livePrint bypass, multipart file vs field mismatch rejection,
	// form wrong-value refusal in both modes, raw leaf equality alongside
	// redacted leaves, and restriction of value redaction to Mock.Noise leaves.
	withTestRedactionHooks(t, &testRedactionHooks{
		livePrintSkip: func(liveCT string, liveBody []byte) bool {
			return strings.Contains(liveCT, "json") && bytes.Contains(liveBody, []byte(`"password"`))
		},
		newLiveBody: func(liveCT string, liveBody []byte) LiveBodyMatcher {
			liveStr := string(liveBody)
			lf, _ := url.ParseQuery(liveStr)
			return funcLiveBodyMatcher{match: func(m *models.Mock) bool {
				recStr := m.Spec.HTTPReq.EffectiveBody()
				if strings.Contains(liveCT, "x-www-form-urlencoded") || strings.Contains(m.Spec.HTTPReq.Header["Content-Type"], "x-www-form-urlencoded") {
					rf, err := url.ParseQuery(recStr)
					if err != nil || len(rf) != len(lf) {
						return false
					}
					nc := util.NewNoiseChecker(m.Noise)
					for k, rv := range rf {
						lv := lf[k]
						if len(rv) != len(lv) {
							return false
						}
						if rv[0] == lv[0] {
							continue
						}
						if k == "otp" && rv[0] == "RED_"+lv[0] {
							continue
						}
						if nc != nil && nc.IsNoisy(rv[0]) && rv[0] == "VAL_"+lv[0] {
							continue
						}
						return false
					}
					return true
				}
				return false
			}}
		},
		newStrictBody: func(recCT, liveCT string, recBody, liveBody []byte, mockNoise []string) StrictBodyMatcher {
			nc := util.NewNoiseChecker(mockNoise)
			return &testStrictBodyMatcher{
				whole: func() bool {
					return false
				},
				jsonLeaf: func(path []JSONPathStep, rec, live any) bool {
					key := ""
					if len(path) > 0 {
						key = path[len(path)-1].Key
					}
					rs, ls := scalarText(rec), scalarText(live)
					if key == "password" && rs == "RED_"+ls {
						return true
					}
					// Propagated nameless leaf allowed ONLY when listed in Mock.Noise.
					if nc != nil && nc.IsNoisy(rs) && rs == "VAL_"+ls {
						return true
					}
					return false
				},
				formField: func(name string, recVals, liveVals []string) bool {
					if len(recVals) != 1 || len(liveVals) != 1 {
						return false
					}
					if name == "otp" && recVals[0] == "RED_"+liveVals[0] {
						return true
					}
					return nc != nil && nc.IsNoisy(recVals[0]) && recVals[0] == "VAL_"+liveVals[0]
				},
				mpPart: func(_ int, partName, _ string, recData, liveData []byte) bool {
					return partName == "otp" && string(recData) == "RED_"+string(liveData)
				},
			}
		},
	})

	h := &HTTP{Logger: zap.NewNop()}

	// 1. livePrint returns (0, false) when LivePrintBypass says true, and
	// still fingerprints when LivePrintBypass says false.
	noSources := &noSourcesMockDB{}
	if _, printed := livePrint(noSources, strictNoise{}, "application/json", []byte(`{"password":"secret"}`)); printed {
		t.Fatal("livePrint must bypass body bucket when LivePrintBypass returns true")
	}
	if _, printed := livePrint(noSources, strictNoise{}, "application/json", []byte(`{"user":"alice"}`)); !printed {
		t.Fatal("livePrint should still fingerprint body when LivePrintBypass returns false")
	}

	// 2. Form body wrong value refused in both lax and strict modes.
	formMock := makeTestHTTPMock("m-form", "POST", "http://api.example/v1/form",
		map[string]string{"Host": "api.example", "Content-Type": "application/x-www-form-urlencoded"},
		"otp=RED_4821&note=VAL_9911", []string{"^RED_4821$", "^VAL_9911$"})
	formNoNoise := makeTestHTTPMock("m-form-nn", "POST", "http://api.example/v1/form",
		map[string]string{"Host": "api.example", "Content-Type": "application/x-www-form-urlencoded"},
		"note=VAL_9911", nil)

	for _, proven := range []string{"0", "1"} {
		t.Run("form/proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			own := []byte("otp=4821&note=9911")
			wrong := []byte("otp=4821&note=0000")

			if ok, _ := h.exactBodyMatch("application/x-www-form-urlencoded", own, []*models.Mock{formMock}, func(*models.Mock) bool { return true }); !ok {
				t.Fatal("lax exactBodyMatch form own must match")
			}
			if ok, _ := h.exactBodyMatch("application/x-www-form-urlencoded", wrong, []*models.Mock{formMock}, func(*models.Mock) bool { return true }); ok {
				t.Fatal("lax exactBodyMatch form wrong value must be refused")
			}
			if ok, _ := h.exactBodyMatch("application/x-www-form-urlencoded", []byte("note=9911"), []*models.Mock{formNoNoise}, func(*models.Mock) bool { return true }); ok {
				t.Fatal("lax exactBodyMatch form non-noise leaf must be refused")
			}

			reqOwn := makeTestReq("POST", "http://api.example/v1/form", http.Header{"Host": {"api.example"}, "Content-Type": {"application/x-www-form-urlencoded"}}, string(own))
			reqWrong := makeTestReq("POST", "http://api.example/v1/form", http.Header{"Host": {"api.example"}, "Content-Type": {"application/x-www-form-urlencoded"}}, string(wrong))
			reqNonNoise := makeTestReq("POST", "http://api.example/v1/form", http.Header{"Host": {"api.example"}, "Content-Type": {"application/x-www-form-urlencoded"}}, "note=9911")

			if diffs := strictDiff(context.Background(), reqOwn, destination{host: "api.example"}, formMock, strictNoise{}); len(diffs) != 0 {
				t.Fatalf("strictDiff form own: unexpected diffs %+v", diffs)
			}
			if diffs := strictDiff(context.Background(), reqWrong, destination{host: "api.example"}, formMock, strictNoise{}); len(diffs) == 0 {
				t.Fatal("strictDiff form wrong value must diff")
			}
			if diffs := strictDiff(context.Background(), reqNonNoise, destination{host: "api.example"}, formNoNoise, strictNoise{}); len(diffs) == 0 {
				t.Fatal("strictDiff form non-noise leaf must diff")
			}
		})
	}

	// 3. JSON strict leaf-by-leaf: raw equal, noise-listed value hook, and non-noise refusal.
	jsonMock := makeTestHTTPMock("m-json", "POST", "http://api.example/v1/login",
		map[string]string{"Host": "api.example", "Content-Type": "application/json"},
		`{"user":"alice","password":"RED_pw1","echo":"VAL_4821","plain":"VAL_7777"}`,
		[]string{"^RED_pw1$", "^VAL_4821$"})
	reqJSONOwn := makeTestReq("POST", "http://api.example/v1/login", http.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}},
		`{"user":"alice","password":"pw1","echo":"4821","plain":"VAL_7777"}`)
	reqJSONNonNoise := makeTestReq("POST", "http://api.example/v1/login", http.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}},
		`{"user":"alice","password":"pw1","echo":"4821","plain":"7777"}`)
	reqJSONWrong := makeTestReq("POST", "http://api.example/v1/login", http.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}},
		`{"user":"alice","password":"pw2","echo":"4821","plain":"VAL_7777"}`)

	if diffs := strictDiff(context.Background(), reqJSONOwn, destination{host: "api.example"}, jsonMock, strictNoise{}); len(diffs) != 0 {
		t.Fatalf("strictDiff JSON own: unexpected diffs %+v", diffs)
	}
	if diffs := strictDiff(context.Background(), reqJSONNonNoise, destination{host: "api.example"}, jsonMock, strictNoise{}); len(diffs) == 0 {
		t.Fatal("strictDiff JSON non-noise leaf must be refused")
	}
	if diffs := strictDiff(context.Background(), reqJSONWrong, destination{host: "api.example"}, jsonMock, strictNoise{}); len(diffs) == 0 {
		t.Fatal("strictDiff JSON wrong password must be refused")
	}

	// 4. Multipart file vs field mismatch refused in strict mode.
	mpRec := "--b1\r\nContent-Disposition: form-data; name=\"otp\"; filename=\"a.txt\"\r\n\r\nRED_4821\r\n--b1--\r\n"
	mpLiveField := "--b2\r\nContent-Disposition: form-data; name=\"otp\"\r\n\r\n4821\r\n--b2--\r\n"
	mpLiveFile := "--b2\r\nContent-Disposition: form-data; name=\"otp\"; filename=\"a.txt\"\r\n\r\n4821\r\n--b2--\r\n"
	mpMock := makeTestHTTPMock("m-mp", "POST", "http://api.example/v1/up",
		map[string]string{"Host": "api.example", "Content-Type": "multipart/form-data; boundary=b1"},
		mpRec, []string{"^RED_4821$"})
	if diffs := strictDiff(context.Background(), makeTestReq("POST", "http://api.example/v1/up",
		http.Header{"Host": {"api.example"}, "Content-Type": {"multipart/form-data; boundary=b2"}}, mpLiveFile),
		destination{host: "api.example"}, mpMock, strictNoise{}); len(diffs) != 0 {
		t.Fatalf("strictDiff multipart own file: unexpected diffs %+v", diffs)
	}
	if diffs := strictDiff(context.Background(), makeTestReq("POST", "http://api.example/v1/up",
		http.Header{"Host": {"api.example"}, "Content-Type": {"multipart/form-data; boundary=b2"}}, mpLiveField),
		destination{host: "api.example"}, mpMock, strictNoise{}); len(diffs) == 0 {
		t.Fatal("strictDiff multipart file vs field mismatch must be refused")
	}
}

type noSourcesMockDB struct{ mockMemDb }

func (*noSourcesMockDB) DeclaresSources() bool { return false }

func TestSchemaMatch_NoHookZeroParsedOfAndFlatPerCandidateAllocs(t *testing.T) {
	// Verifies that with no redaction hooks registered, SchemaMatch over M noisy
	// mocks (2 distinct Mock.Noise patterns each) never calls parsedOf(mock) and
	// does not allocate a NoiseChecker per candidate.
	SetHTTPRedactionHooks(nil)
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	h := &HTTP{Logger: zap.NewNop()}
	ctx := context.Background()

	const m = 600
	mocks := make([]*models.Mock, 0, m)
	for i := 0; i < m; i++ {
		tok := "RED" + strconv.Itoa(1000000+i) + "zQxW"
		raw := "http://api.x.io/v1/items?page=1&token=" + tok
		mocks = append(mocks, &models.Mock{
			Kind:  models.HTTP,
			Name:  "mock-" + strconv.Itoa(i),
			Noise: []string{"^" + tok + "$", "^RID" + strconv.Itoa(i) + "x$"},
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method:    "GET",
					URL:       raw,
					URLParams: map[string]string{"page": "1", "token": tok},
					Header:    map[string]string{"Accept": "*/*"},
				},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
			},
		})
	}
	u, _ := url.Parse("http://api.x.io/v1/items?page=1&token=livetok123456789")
	in := &req{method: "GET", url: u, header: http.Header{"Accept": []string{"*/*"}}}

	// Warm recordedPaths memo.
	_, _ = h.SchemaMatch(ctx, in, mocks, nil, nil, false)

	parsesBefore := recordedParsings.Load()
	_, err := h.SchemaMatch(ctx, in, mocks, nil, nil, false)
	if err != nil {
		t.Fatalf("SchemaMatch error: %v", err)
	}
	if delta := recordedParsings.Load() - parsesBefore; delta != 0 {
		t.Fatalf("SchemaMatch with no hooks called parsedOf %d times across %d candidates, want 0", delta, m)
	}
	if !raceOn {
		allocs := testing.AllocsPerRun(10, func() {
			_, _ = h.SchemaMatch(ctx, in, mocks, nil, nil, false)
		})
		// Each candidate with a differing query param runs strings.Split + maskAndSort
		// (~4-6 allocs/candidate). Pin strictly below 12 allocs/candidate so no
		// per-candidate NoiseChecker or parsedOf regression can creep back in.
		perCand := allocs / float64(m)
		t.Logf("SchemaMatch no-hook M=%d: %.1f allocs total (%.2f allocs/candidate)", m, allocs, perCand)
		if perCand > 12 {
			t.Fatalf("SchemaMatch no-hook allocated %.2f allocs/candidate (> 12 budget)", perCand)
		}
	}
}

func TestExactBodyMatch_LiveBodyPreparedOncePerRequest(t *testing.T) {
	// Verifies exactBodyMatch prepares per-request live body state via
	// NewLiveBodyMatcher exactly once per request outside the candidate loop,
	// regardless of candidate count M.
	var prepareCalls atomic.Int64
	var matchCalls atomic.Int64
	var liveJSONDecodes atomic.Int64

	withTestRedactionHooks(t, &testRedactionHooks{
		newLiveBody: func(_ string, liveBody []byte) LiveBodyMatcher {
			prepareCalls.Add(1)
			liveJSONDecodes.Add(1)
			var liveDoc map[string]any
			_ = json.Unmarshal(liveBody, &liveDoc)
			return funcLiveBodyMatcher{match: func(m *models.Mock) bool {
				matchCalls.Add(1)
				return m.Name == "mock-last"
			}}
		},
	})

	h := &HTTP{Logger: zap.NewNop()}
	const m = 500
	mocks := make([]*models.Mock, 0, m)
	for i := 0; i < m; i++ {
		name := "mock-" + strconv.Itoa(i)
		if i == m-1 {
			name = "mock-last"
		}
		mocks = append(mocks, makeTestHTTPMock(name, "POST", "http://api.x.io/v1/orders",
			map[string]string{"Content-Type": "application/json"},
			`{"id":`+strconv.Itoa(i)+`,"password":"RED_`+strconv.Itoa(i)+`"}`,
			[]string{"^RED_" + strconv.Itoa(i) + "$"}))
	}

	ok, got := h.ExactBodyMatch([]byte(`{"id":999,"password":"pw"}`), mocks)
	if !ok || got == nil || got.Name != "mock-last" {
		t.Fatalf("ExactBodyMatch: got (%v, %v), want (true, mock-last)", ok, got)
	}
	if p := prepareCalls.Load(); p != 1 {
		t.Fatalf("NewLiveBodyMatcher called %d times for %d candidates, want exactly 1", p, m)
	}
	if d := liveJSONDecodes.Load(); d != 1 {
		t.Fatalf("live body decoded %d times for %d candidates, want 1", d, m)
	}
	if c := matchCalls.Load(); c != m {
		t.Fatalf("LiveBodyMatcher.Match called %d times, want %d", c, m)
	}
}
