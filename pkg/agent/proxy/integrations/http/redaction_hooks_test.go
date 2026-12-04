package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// testRedactionHooks is a minimal in-package HTTPRedactionHooks double used to
// verify the OSS hook contract in both lax and strict modes without embedding
// external matching algorithms in OSS.
type testRedactionHooks struct {
	redactPath     func(liveEscapedPath string) (string, bool)
	preferHeaders  func(live http.Header, candidates []*models.Mock) []*models.Mock
	headerMatch    func(name, recVal, liveVal string, recIsNoise bool) bool
	queryParam     func(liveQuery url.Values, name, recVal, liveVal string, mockNoise []string, allowValRedact bool) bool
	queryValues    func(liveQuery url.Values, name string, recVals, liveVals []string, mask func(string) string, mockNoise []string, allowValRedact bool) bool
	malformedRaw   func(recRaw, liveRaw string, liveQuery url.Values, mockNoise []string) bool
	newLiveBody    func(liveCT string, liveBody []byte) LiveBodyMatcher
	redactForPrint func(contentType string, liveBody []byte) (string, bool)
	isRotating     func(pos, liveVal string) bool
	newStrictBody  func(recCT, liveCT string, recBody, liveBody []byte, mockNoise []string, allowValRedact, allowWholeValRedact bool) StrictBodyMatcher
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

func (h *testRedactionHooks) QueryParamMatches(liveQuery url.Values, name, recVal, liveVal string, mockNoise []string, allowValRedact bool) bool {
	if h.queryParam != nil {
		return h.queryParam(liveQuery, name, recVal, liveVal, mockNoise, allowValRedact)
	}
	return false
}

func (h *testRedactionHooks) QueryValuesMatch(liveQuery url.Values, name string, recVals, liveVals []string, mask func(string) string, mockNoise []string, allowValRedact bool) bool {
	if h.queryValues != nil {
		return h.queryValues(liveQuery, name, recVals, liveVals, mask, mockNoise, allowValRedact)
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

func (h *testRedactionHooks) RedactBodyForPrint(contentType string, liveBody []byte) (string, bool) {
	if h.redactForPrint != nil {
		return h.redactForPrint(contentType, liveBody)
	}
	return "", false
}

func (h *testRedactionHooks) IsRotatingValue(pos, liveVal string) bool {
	if h.isRotating != nil {
		return h.isRotating(pos, liveVal)
	}
	return false
}

func (h *testRedactionHooks) NewStrictBodyMatcher(recCT, liveCT string, recBody, liveBody []byte, mockNoise []string, allowValRedact, allowWholeValRedact bool) StrictBodyMatcher {
	if h.newStrictBody != nil {
		return h.newStrictBody(recCT, liveCT, recBody, liveBody, mockNoise, allowValRedact, allowWholeValRedact)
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

func makeTestHTTPMock(name, method, rawURL string, headers map[string]string, body string, noise []string, redacted ...string) *models.Mock {
	u, _ := parseRecordedURL(rawURL)
	params := map[string]string{}
	if u != nil && u.RawQuery != "" {
		for k, vs := range u.Query() {
			params[k] = strings.Join(vs, ", ")
		}
	}
	m := &models.Mock{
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
	m.SetRedacted(redacted)
	return m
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

func TestHTTPRedactionHooks_UnmarkedMockTriggersZeroHookCalls(t *testing.T) {
	// Even with hooks registered, an unmarked mock (len(m.Redacted) == 0) must
	// trigger 0 hook calls across lax, keyed, strict, and body-index paths.
	var calls atomic.Int64
	bump := func() { calls.Add(1) }
	withTestRedactionHooks(t, &testRedactionHooks{
		redactPath:    func(string) (string, bool) { bump(); return "", false },
		preferHeaders: func(_ http.Header, c []*models.Mock) []*models.Mock { bump(); return c },
		headerMatch:   func(string, string, string, bool) bool { bump(); return false },
		queryParam:    func(url.Values, string, string, string, []string, bool) bool { bump(); return false },
		queryValues: func(url.Values, string, []string, []string, func(string) string, []string, bool) bool {
			bump()
			return false
		},
		malformedRaw:   func(string, string, url.Values, []string) bool { bump(); return false },
		newLiveBody:    func(string, []byte) LiveBodyMatcher { bump(); return nil },
		redactForPrint: func(string, []byte) (string, bool) { bump(); return "", false },
		isRotating:     func(string, string) bool { bump(); return false },
		newStrictBody:  func(string, string, []byte, []byte, []string, bool, bool) StrictBodyMatcher { bump(); return nil },
	})

	h := &HTTP{Logger: zap.NewNop()}
	m1 := makeTestHTTPMock("m1", "POST", "http://api.example/v1/items/abc?token=t1",
		map[string]string{"Host": "api.example", "Authorization": "Bearer a", "Content-Type": "application/json"},
		`{"password":"secret"}`, nil)
	m2 := makeTestHTTPMock("m2", "POST", "http://api.example/v1/items/abc?token=t1",
		map[string]string{"Host": "api.example", "Authorization": "Bearer b", "Content-Type": "application/json"},
		`{"password":"secret"}`, nil)

	liveMatch := makeTestReq("POST", "http://api.example/v1/items/abc?token=t1",
		http.Header{"Host": {"api.example"}, "Authorization": {"Bearer a"}, "Content-Type": {"application/json"}},
		`{"password":"secret"}`)
	liveDiff := makeTestReq("POST", "http://api.example/v1/items/xyz?token=t2",
		http.Header{"Host": {"api.example"}, "Authorization": {"Bearer c"}, "Content-Type": {"application/json"}},
		`{"password":"other"}`)

	// Lax SchemaMatch + ExactBodyMatch + keyed passes.
	t.Setenv(provenswitch.Env, "")
	if _, err := h.SchemaMatch(context.Background(), liveMatch, []*models.Mock{m1, m2}, nil, nil, false); err != nil {
		t.Fatalf("SchemaMatch match: %v", err)
	}
	if _, err := h.SchemaMatch(context.Background(), liveDiff, []*models.Mock{m1, m2}, nil, nil, false); err != nil {
		t.Fatalf("SchemaMatch diff: %v", err)
	}
	_, _ = h.exactBodyMatch("application/json", liveDiff.body, []*models.Mock{m1, m2}, func(*models.Mock) bool { return true })

	db := keyedDB(m1, m2)
	if _, err := h.keyedExactBody(context.Background(), liveMatch, db, nil, nil, false, false); err != nil {
		t.Fatalf("keyedExactBody: %v", err)
	}
	if _, _, ok := h.keyedLaxRead(liveDiff, db, nil, nil); !ok {
		t.Fatal("keyedLaxRead should stay on keyed path for unmarked pool")
	}

	// Strict diff + sieve + strictIndex + strictOwned + keyedStrictRead.
	t.Setenv(provenswitch.Env, "1")
	_ = strictDiff(context.Background(), liveMatch, destination{host: "api.example"}, m1, strictNoise{})
	_ = strictDiff(context.Background(), liveDiff, destination{host: "api.example"}, m1, strictNoise{})

	sieve := newStrictSieve(liveDiff, strictNoise{})
	_ = sieve.mayBe(m1)

	ix := buildStrictIndex(1, nil, []*models.Mock{m1, m2}, strictNoise{})
	noSources := &noSourcesMockDB{}
	sum, printed := livePrint(noSources, strictNoise{}, liveMatch.body)
	lookup := strictBodyLookup{sum: sum, printed: printed, liveCT: "application/json", liveBody: liveMatch.body}
	if _, err := ix.positions(context.Background(), &sieve, &lookup); err != nil {
		t.Fatalf("strictIndex.positions: %v", err)
	}
	ownIx := buildStrictOwned([]*models.Mock{m1, m2}, strictNoise{})
	if _, err := ownIx.atBody(context.Background(), &sieve, []*models.Mock{m1, m2}, &lookup); err != nil {
		t.Fatalf("strictOwned.atBody: %v", err)
	}
	if _, _, err := h.keyedStrictRead(context.Background(), liveMatch, db, varScope{}, strictNoise{}, nil, nil, nil, false); err != nil {
		t.Fatalf("keyedStrictRead: %v", err)
	}

	if got := calls.Load(); got != 0 {
		t.Fatalf("unmarked mocks triggered %d redaction hook calls, want 0", got)
	}
}

func TestStatefulCursorNotNarrowedByRedactedHeaderPreference(t *testing.T) {
	// Session-tier repeated polls with refreshed bearer tokens must walk the
	// stateful cursor (r1 -> r2 -> r3) without PreferHeaderMatches narrowing
	// the cursor group down to a single recording.
	t.Setenv(provenswitch.Env, "")
	withTestRedactionHooks(t, &testRedactionHooks{
		preferHeaders: func(live http.Header, candidates []*models.Mock) []*models.Mock {
			want := "Bearer RED_" + strings.TrimPrefix(live.Get("Authorization"), "Bearer ")
			var out []*models.Mock
			for _, m := range candidates {
				if m.Spec.HTTPReq.Header["Authorization"] == want || m.Spec.HTTPReq.Header["Authorization"] == live.Get("Authorization") {
					out = append(out, m)
				}
			}
			if len(out) > 0 {
				return out
			}
			return candidates
		},
	})

	for _, tc := range []struct {
		name      string
		recTokens []string
		liveToks  []string
		redacted  []string
	}{
		{
			name:      "raw_unmarked",
			recTokens: []string{"Bearer tok-1", "Bearer tok-2", "Bearer tok-3"},
			liveToks:  []string{"Bearer tok-1", "Bearer tok-1", "Bearer tok-1"},
		},
		{
			name:      "redacted_marked",
			recTokens: []string{"Bearer RED_tok-1", "Bearer RED_tok-2", "Bearer RED_tok-3"},
			liveToks:  []string{"Bearer tok-1", "Bearer tok-1", "Bearer tok-1"},
			redacted:  []string{"header.authorization"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
			var mocks []*models.Mock
			for i, tok := range tc.recTokens {
				m := makeTestHTTPMock("r"+strconv.Itoa(i+1), "GET", "http://api.example/v1/poll",
					map[string]string{"Host": "api.example", "Authorization": tok}, "", nil, tc.redacted...)
				m.TestModeInfo.Lifetime = models.LifetimeSession
				m.TestModeInfo.Consume = models.ConsumeCursorSaturate
				m.Spec.ReqTimestampMock = base.Add(time.Duration(i) * time.Second)
				mocks = append(mocks, m)
			}
			db := keyedDB(mocks...)
			for i, want := range []string{"r1", "r2", "r3"} {
				in := makeTestReq("GET", "http://api.example/v1/poll",
					http.Header{"Host": {"api.example"}, "Authorization": {tc.liveToks[i]}}, "")
				served := matchKeyed(t, in, db)
				if served == nil || served.Name != want {
					t.Fatalf("call %d served %v, want %q", i+1, served, want)
				}
			}
		})
	}
}

func TestStrictBodyIndex_UnredactedZeroCallsAndRedactedPrintHit(t *testing.T) {
	// 1. A bucket with 4,000 unredacted mocks triggers 0 RedactBodyForPrint
	// calls and resolves in O(1) to the single matching body fingerprint.
	var printRedacts atomic.Int64
	withTestRedactionHooks(t, &testRedactionHooks{
		redactForPrint: func(_ string, liveBody []byte) (string, bool) {
			printRedacts.Add(1)
			s := string(liveBody)
			if strings.Contains(s, `"secret-pw"`) {
				return strings.ReplaceAll(s, `"secret-pw"`, `"RED_PW"`), true
			}
			return "", false
		},
	})

	const n = 4000
	unredacted := make([]*models.Mock, 0, n)
	for i := 0; i < n; i++ {
		unredacted = append(unredacted, makeTestHTTPMock("u-"+strconv.Itoa(i), "POST", "http://api.example/v1/items",
			map[string]string{"Host": "api.example", "Content-Type": "application/json"},
			`{"id":`+strconv.Itoa(i)+`,"name":"item"}`, nil))
	}
	ixUnred := buildStrictIndex(1, nil, unredacted, strictNoise{})
	noSources := &noSourcesMockDB{}
	liveUnred := makeTestReq("POST", "http://api.example/v1/items",
		http.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}},
		`{"id":3456,"name":"item"}`)
	sieve := newStrictSieve(liveUnred, strictNoise{})
	sum, printed := livePrint(noSources, strictNoise{}, liveUnred.body)
	if !printed {
		t.Fatal("livePrint must fingerprint body without bypass")
	}
	lookup := strictBodyLookup{sum: sum, printed: printed, liveCT: "application/json", liveBody: liveUnred.body}
	ps, err := ixUnred.positions(context.Background(), &sieve, &lookup)
	if err != nil {
		t.Fatalf("positions unredacted: %v", err)
	}
	if len(ps) != 1 || ixUnred.entries[ps[0]].Name != "u-3456" {
		t.Fatalf("positions unredacted = %v, want single hit u-3456", ps)
	}
	if got := printRedacts.Load(); got != 0 {
		t.Fatalf("unredacted 4,000-mock bucket called RedactBodyForPrint %d times, want 0", got)
	}

	// 2. A bucket containing a body-redacted mock indexes it in byPrint under
	// its redacted fingerprint and hits it cleanly via RedactBodyForPrint.
	redactedMock := makeTestHTTPMock("r-1", "POST", "http://api.example/v1/items",
		map[string]string{"Host": "api.example", "Content-Type": "application/json"},
		`{"id":42,"password":"RED_PW"}`, nil, "body.password")
	mixed := append(unredacted[:50], redactedMock)
	ixMixed := buildStrictIndex(2, nil, mixed, strictNoise{})
	liveRed := makeTestReq("POST", "http://api.example/v1/items",
		http.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}},
		`{"id":42,"password":"secret-pw"}`)
	sieveRed := newStrictSieve(liveRed, strictNoise{})
	sumRed, printedRed := livePrint(noSources, strictNoise{}, liveRed.body)
	lookupRed := strictBodyLookup{sum: sumRed, printed: printedRed, liveCT: "application/json", liveBody: liveRed.body}
	psRed, err := ixMixed.positions(context.Background(), &sieveRed, &lookupRed)
	if err != nil {
		t.Fatalf("positions mixed: %v", err)
	}
	if len(psRed) != 1 || ixMixed.entries[psRed[0]].Name != "r-1" {
		t.Fatalf("positions mixed = %v, want single hit r-1", psRed)
	}
	if got := printRedacts.Load(); got != 1 {
		t.Fatalf("mixed bucket called RedactBodyForPrint %d times, want 1", got)
	}
}

func TestHTTPRedactionHooks_BodyNoisePatternEnforcedBeforeRedaction(t *testing.T) {
	// keploy.yml body noise patterns MUST reject a live value that violates
	// the pattern even if the recorded field was redacted and the redaction
	// hook would otherwise accept it.
	withTestRedactionHooks(t, &testRedactionHooks{
		newStrictBody: func(_, _ string, _, _ []byte, _ []string, _, _ bool) StrictBodyMatcher {
			return &testStrictBodyMatcher{
				whole:     func() bool { return true },
				jsonLeaf:  func(_ []JSONPathStep, _, _ any) bool { return true },
				formField: func(_ string, _, _ []string) bool { return true },
				mpPart:    func(_ int, _, _ string, _, _ []byte) bool { return true },
			}
		},
	})

	noiseCfg := strictNoise{
		body: matcher.NewNoiseLookup(map[string][]string{
			"secret": {`^sk_live_[0-9]+$`},
		}),
	}

	// JSON
	jsonMock := makeTestHTTPMock("m-json", "POST", "http://api.example/v1/pay",
		map[string]string{"Host": "api.example", "Content-Type": "application/json"},
		`{"secret":"RED_abc"}`, nil, "body.secret")
	badJSON := makeTestReq("POST", "http://api.example/v1/pay",
		http.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}},
		`{"secret":"wrong_format"}`)
	goodJSON := makeTestReq("POST", "http://api.example/v1/pay",
		http.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}},
		`{"secret":"sk_live_12345"}`)

	if diffs := strictDiff(context.Background(), badJSON, destination{host: "api.example"}, jsonMock, noiseCfg); len(diffs) == 0 {
		t.Fatal("JSON: live value violating keploy.yml body noise pattern must produce a diff even when redacted")
	}
	if diffs := strictDiff(context.Background(), goodJSON, destination{host: "api.example"}, jsonMock, noiseCfg); len(diffs) != 0 {
		t.Fatalf("JSON: live value satisfying keploy.yml pattern should match, got diffs %+v", diffs)
	}

	// Form
	formMock := makeTestHTTPMock("m-form", "POST", "http://api.example/v1/pay",
		map[string]string{"Host": "api.example", "Content-Type": "application/x-www-form-urlencoded"},
		"secret=RED_abc", nil, "body.form.secret")
	badForm := makeTestReq("POST", "http://api.example/v1/pay",
		http.Header{"Host": {"api.example"}, "Content-Type": {"application/x-www-form-urlencoded"}},
		"secret=wrong_format")
	goodForm := makeTestReq("POST", "http://api.example/v1/pay",
		http.Header{"Host": {"api.example"}, "Content-Type": {"application/x-www-form-urlencoded"}},
		"secret=sk_live_99")

	if diffs := strictDiff(context.Background(), badForm, destination{host: "api.example"}, formMock, noiseCfg); len(diffs) == 0 {
		t.Fatal("form: live value violating keploy.yml body noise pattern must produce a diff")
	}
	if diffs := strictDiff(context.Background(), goodForm, destination{host: "api.example"}, formMock, noiseCfg); len(diffs) != 0 {
		t.Fatalf("form: live value satisfying keploy.yml pattern should match, got diffs %+v", diffs)
	}

	// Multipart
	mpRec := "--b1\r\nContent-Disposition: form-data; name=\"secret\"\r\n\r\nRED_abc\r\n--b1--\r\n"
	mpBad := "--b2\r\nContent-Disposition: form-data; name=\"secret\"\r\n\r\nwrong_format\r\n--b2--\r\n"
	mpGood := "--b2\r\nContent-Disposition: form-data; name=\"secret\"\r\n\r\nsk_live_77\r\n--b2--\r\n"
	mpMock := makeTestHTTPMock("m-mp", "POST", "http://api.example/v1/pay",
		map[string]string{"Host": "api.example", "Content-Type": "multipart/form-data; boundary=b1"},
		mpRec, nil, "body.multipart.secret")

	if diffs := strictDiff(context.Background(), makeTestReq("POST", "http://api.example/v1/pay",
		http.Header{"Host": {"api.example"}, "Content-Type": {"multipart/form-data; boundary=b2"}}, mpBad),
		destination{host: "api.example"}, mpMock, noiseCfg); len(diffs) == 0 {
		t.Fatal("multipart: live value violating keploy.yml body noise pattern must produce a diff")
	}
	if diffs := strictDiff(context.Background(), makeTestReq("POST", "http://api.example/v1/pay",
		http.Header{"Host": {"api.example"}, "Content-Type": {"multipart/form-data; boundary=b2"}}, mpGood),
		destination{host: "api.example"}, mpMock, noiseCfg); len(diffs) != 0 {
		t.Fatalf("multipart: live value satisfying keploy.yml pattern should match, got diffs %+v", diffs)
	}
}

func TestHTTPRedactionHooks_LegacyUnmarkedVsMarkedRotatingAndStatic(t *testing.T) {
	var hookCalls atomic.Int64
	withTestRedactionHooks(t, &testRedactionHooks{
		headerMatch: func(name, recVal, liveVal string, _ bool) bool {
			hookCalls.Add(1)
			return recVal == "RED_"+liveVal
		},
		isRotating: func(pos, liveVal string) bool {
			hookCalls.Add(1)
			switch pos {
			case "header.x-amz-security-token":
				return strings.HasPrefix(liveVal, "IQoJb3JpZ2lu")
			case "header.authorization":
				return strings.HasPrefix(liveVal, "Bearer eyJ")
			case "body.form.WebIdentityToken":
				return strings.HasPrefix(liveVal, "eyJ")
			case "body.items[0].token":
				return strings.HasPrefix(liveVal, "tok_")
			}
			return false
		},
		newStrictBody: func(_, _ string, _, _ []byte, _ []string, _, _ bool) StrictBodyMatcher {
			hookCalls.Add(1)
			return &testStrictBodyMatcher{
				jsonLeaf: func(path []JSONPathStep, rec, live any) bool {
					return scalarText(rec) == "RED_"+scalarText(live)
				},
				formField: func(_ string, recVals, liveVals []string) bool {
					return len(recVals) == 1 && len(liveVals) == 1 && recVals[0] == "RED_"+liveVals[0]
				},
			}
		},
	})

	// 1. Legacy unmarked recording (Mock.Noise only, no Mock.Redacted) replays
	// identically to main with 0 hook calls.
	legacy := makeTestHTTPMock("legacy", "POST", "http://api.example/v1/call",
		map[string]string{"Host": "api.example", "X-Api-Key": "OBF_key", "Content-Type": "application/json"},
		`{"password":"OBF_pw"}`, []string{"^OBF_key$", "^OBF_pw$"})
	liveLegacy := makeTestReq("POST", "http://api.example/v1/call",
		http.Header{"Host": {"api.example"}, "X-Api-Key": {"any-live-key"}, "Content-Type": {"application/json"}},
		`{"password":"any-live-password"}`)
	if diffs := strictDiff(context.Background(), liveLegacy, destination{host: "api.example"}, legacy, strictNoise{}); len(diffs) != 0 {
		t.Fatalf("legacy unmarked Mock.Noise recording failed: %+v", diffs)
	}
	if got := hookCalls.Load(); got != 0 {
		t.Fatalf("legacy unmarked recording invoked %d hooks, want 0", got)
	}

	// 2. Marked rotating headers and form body excuse valid rotating live
	// values and reject invalid/empty values.
	rotMock := makeTestHTTPMock("rot", "POST", "http://api.example/v1/sts",
		map[string]string{
			"Host":                 "api.example",
			"X-Amz-Security-Token": "RED_old_sts",
			"Authorization":        "Bearer RED_old_jwt",
			"Content-Type":         "application/x-www-form-urlencoded",
		},
		"Action=AssumeRoleWithWebIdentity&WebIdentityToken=RED_old_oidc",
		nil,
		"rotating.header.x-amz-security-token",
		"rotating.header.authorization",
		"rotating.body.form.WebIdentityToken",
	)
	rotGood := makeTestReq("POST", "http://api.example/v1/sts",
		http.Header{
			"Host":                 {"api.example"},
			"X-Amz-Security-Token": {"IQoJb3JpZ2lu_fresh"},
			"Authorization":        {"Bearer eyJfresh.jwt.sig"},
			"Content-Type":         {"application/x-www-form-urlencoded"},
		},
		"Action=AssumeRoleWithWebIdentity&WebIdentityToken=eyJfresh.oidc.sig")
	if diffs := strictDiff(context.Background(), rotGood, destination{host: "api.example"}, rotMock, strictNoise{}); len(diffs) != 0 {
		t.Fatalf("marked rotating request with valid rotating values failed: %+v", diffs)
	}

	rotBad := makeTestReq("POST", "http://api.example/v1/sts",
		http.Header{
			"Host":                 {"api.example"},
			"X-Amz-Security-Token": {""},
			"Authorization":        {"not-a-bearer"},
			"Content-Type":         {"application/x-www-form-urlencoded"},
		},
		"Action=AssumeRoleWithWebIdentity&WebIdentityToken=not-a-jwt")
	badDiffs := strictDiff(context.Background(), rotBad, destination{host: "api.example"}, rotMock, strictNoise{})
	if len(badDiffs) != 3 {
		t.Fatalf("marked rotating request with invalid values got %d diffs, want 3: %+v", len(badDiffs), badDiffs)
	}

	// 3. Marked static secrets (header.x-api-key, body.password) miss on
	// swapped value with a clear diff naming the field and keploy.yml test.globalNoise.
	staticMock := makeTestHTTPMock("static", "POST", "http://api.example/v1/login",
		map[string]string{"Host": "api.example", "X-Api-Key": "RED_key1", "Content-Type": "application/json"},
		`{"password":"RED_pw1"}`,
		[]string{"^RED_key1$", "^RED_pw1$"},
		"header.x-api-key", "body.password",
	)
	swapped := makeTestReq("POST", "http://api.example/v1/login",
		http.Header{"Host": {"api.example"}, "X-Api-Key": {"key2"}, "Content-Type": {"application/json"}},
		`{"password":"pw2"}`)
	staticDiffs := strictDiff(context.Background(), swapped, destination{host: "api.example"}, staticMock, strictNoise{})
	if len(staticDiffs) != 2 {
		t.Fatalf("marked static secret swap got %d diffs, want 2: %+v", len(staticDiffs), staticDiffs)
	}
	for _, d := range staticDiffs {
		if !strings.Contains(d.why, "keploy.yml test.globalNoise") {
			t.Errorf("diff %s missing keploy.yml test.globalNoise hint in why: %q", d.diff.Path, d.why)
		}
		if d.diff.Path == "header.x-api-key" && !strings.Contains(d.why, "x-api-key") {
			t.Errorf("header diff why does not name x-api-key: %q", d.why)
		}
		if d.diff.Path == "body.password" && !strings.Contains(d.why, "body.password") {
			t.Errorf("body diff why does not name body.password: %q", d.why)
		}
	}

	// 4. Exact-match priority in strictServeFits: exact unredacted match beats
	// a redacted/rotating match appearing earlier in the pool.
	redFit := makeTestHTTPMock("m-redacted", "GET", "http://api.example/v1/profile",
		map[string]string{"Host": "api.example", "Authorization": "Bearer RED_old"}, "",
		nil, "rotating.header.authorization")
	exactFit := makeTestHTTPMock("m-exact", "GET", "http://api.example/v1/profile",
		map[string]string{"Host": "api.example", "Authorization": "Bearer eyJexact.tok.sig"}, "", nil)
	liveProfile := makeTestReq("GET", "http://api.example/v1/profile",
		http.Header{"Host": {"api.example"}, "Authorization": {"Bearer eyJexact.tok.sig"}}, "")
	ordered := preferExactStrictFits(context.Background(), liveProfile, destination{host: "api.example"}, []*models.Mock{redFit, exactFit}, strictNoise{})
	if len(ordered) != 2 || ordered[0].Name != "m-exact" {
		t.Fatalf("preferExactStrictFits = %v, want m-exact first", mockNamesOf(ordered))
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
	mock := makeTestHTTPMock("m-a", "GET", "http://api.example/v1/items/RED_TOK_A/info", map[string]string{"Host": "api.example"}, "", nil, models.RedactedURLPath)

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
		queryParam: func(_ url.Values, name, recVal, liveVal string, mockNoise []string, allowValRedact bool) bool {
			if red, ok := redact(name, liveVal); ok && red == recVal {
				return true
			}
			if allowValRedact {
				if nc := util.NewNoiseChecker(mockNoise); nc != nil && nc.IsNoisy(recVal) {
					return "VAL_"+liveVal == recVal
				}
			}
			return false
		},
		queryValues: func(_ url.Values, name string, recVals, liveVals []string, _ func(string) string, _ []string, _ bool) bool {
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
	mockA := makeTestHTTPMock("m-a", "GET", "http://api.example/v1/verify?otp=RED_4821", map[string]string{"Host": "api.example"}, "", []string{"^RED_4821$"}, "url.query.otp")
	mockB := makeTestHTTPMock("m-b", "GET", "http://api.example/v1/verify?otp=RED_9310", map[string]string{"Host": "api.example"}, "", []string{"^RED_9310$"}, "url.query.otp")
	mockVal := makeTestHTTPMock("m-val", "GET", "http://api.example/v1/verify?code=VAL_4821", map[string]string{"Host": "api.example"}, "", []string{"^VAL_4821$"}, "url.query.code")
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

			// Propagated nameless query param: allowed only when marked & listed in Mock.Noise and matching live value.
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
	mockBare := makeTestHTTPMock("m-bare", "GET", "http://api.example/v1/s?%zz&u=1", map[string]string{"Host": "api.example"}, "", nil, models.RedactedURLRawQuery)
	mockMixed := makeTestHTTPMock("m-mixed", "GET", "http://api.example/v1/s?q=100%&otp=RED_4821", map[string]string{"Host": "api.example"}, "", []string{"^RED_4821$"}, models.RedactedURLRawQuery)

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
	// Verifies no blind header excuse on marked mocks and that header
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

	mockA := makeTestHTTPMock("m-a", "GET", "http://api.example/v1/me", map[string]string{"Host": "api.example", "X-Otp": "RED_4821"}, "", []string{"^RED_4821$"}, "header.x-otp")
	mockB := makeTestHTTPMock("m-b", "GET", "http://api.example/v1/me", map[string]string{"Host": "api.example", "X-Otp": "RED_9310"}, "", []string{"^RED_9310$"}, "header.x-otp")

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
	// Verifies multipart file vs field mismatch rejection, form wrong-value
	// refusal in both modes, raw leaf equality alongside redacted leaves, and
	// restriction of value redaction to marked positions.
	withTestRedactionHooks(t, &testRedactionHooks{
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
		newStrictBody: func(recCT, liveCT string, recBody, liveBody []byte, mockNoise []string, allowValRedact, allowWholeValRedact bool) StrictBodyMatcher {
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
					// Propagated nameless leaf allowed ONLY when exact-marked and listed in Mock.Noise.
					if allowValRedact && nc != nil && nc.IsNoisy(rs) && rs == "VAL_"+ls {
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
					return allowValRedact && nc != nil && nc.IsNoisy(recVals[0]) && recVals[0] == "VAL_"+liveVals[0]
				},
				mpPart: func(_ int, partName, _ string, recData, liveData []byte) bool {
					return partName == "otp" && string(recData) == "RED_"+string(liveData)
				},
			}
		},
	})

	h := &HTTP{Logger: zap.NewNop()}

	// 1. Form body wrong value refused in both lax and strict modes.
	formMock := makeTestHTTPMock("m-form", "POST", "http://api.example/v1/form",
		map[string]string{"Host": "api.example", "Content-Type": "application/x-www-form-urlencoded"},
		"otp=RED_4821&note=VAL_9911", []string{"^RED_4821$", "^VAL_9911$"},
		"body.form.otp", "body.form.note")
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

	// 2. JSON strict leaf-by-leaf: raw equal, marked value hook, and unmarked refusal.
	jsonMock := makeTestHTTPMock("m-json", "POST", "http://api.example/v1/login",
		map[string]string{"Host": "api.example", "Content-Type": "application/json"},
		`{"user":"alice","password":"RED_pw1","echo":"VAL_4821","plain":"VAL_7777"}`,
		[]string{"^RED_pw1$", "^VAL_4821$"},
		"body.password", "body.echo")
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
		t.Fatal("strictDiff JSON unmarked leaf must be refused")
	}
	if diffs := strictDiff(context.Background(), reqJSONWrong, destination{host: "api.example"}, jsonMock, strictNoise{}); len(diffs) == 0 {
		t.Fatal("strictDiff JSON wrong password must be refused")
	}

	// 3. Multipart file vs field mismatch refused in strict mode.
	mpRec := "--b1\r\nContent-Disposition: form-data; name=\"otp\"; filename=\"a.txt\"\r\n\r\nRED_4821\r\n--b1--\r\n"
	mpLiveField := "--b2\r\nContent-Disposition: form-data; name=\"otp\"\r\n\r\n4821\r\n--b2--\r\n"
	mpLiveFile := "--b2\r\nContent-Disposition: form-data; name=\"otp\"; filename=\"a.txt\"\r\n\r\n4821\r\n--b2--\r\n"
	mpMock := makeTestHTTPMock("m-mp", "POST", "http://api.example/v1/up",
		map[string]string{"Host": "api.example", "Content-Type": "multipart/form-data; boundary=b1"},
		mpRec, []string{"^RED_4821$"}, "body.multipart.otp")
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
	// regardless of candidate count M, and only calls Match on body-marked mocks.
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
			[]string{"^RED_" + strconv.Itoa(i) + "$"}, "body.password"))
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

func TestStrictRotatingRankingPrefersOwnExactRedactedMatch(t *testing.T) {
	// Two recorded callers A and B on one path differing only in their rotating
	// JWT across Authorization header, JSON client_assertion, and form assertion.
	// Own exact redacted match (Tier 1) must outrank rotating excuse (Tier 2),
	// while a freshly minted JWT matches at Tier 2.
	t.Setenv(provenswitch.Env, "1")

	jwtA := "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ1c2VyLWEifQ.sigA"
	jwtB := "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ1c2VyLWIifQ.sigB"
	jwtFresh := "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJmcmVzaCJ9.sigC"
	redactJWT := func(v string) string {
		switch v {
		case jwtA:
			return "RED_JWT_A"
		case jwtB:
			return "RED_JWT_B"
		case "Bearer " + jwtA:
			return "Bearer RED_JWT_A"
		case "Bearer " + jwtB:
			return "Bearer RED_JWT_B"
		default:
			return "RED_JWT_OTHER"
		}
	}
	isJWT := func(v string) bool {
		v = strings.TrimPrefix(v, "Bearer ")
		return strings.Count(v, ".") == 2 && strings.HasPrefix(v, "eyJ")
	}

	withTestRedactionHooks(t, &testRedactionHooks{
		headerMatch: func(_ string, recVal, liveVal string, _ bool) bool {
			return redactJWT(liveVal) == recVal
		},
		isRotating: func(_ string, liveVal string) bool {
			return isJWT(liveVal)
		},
		newStrictBody: func(_, _ string, recBody, liveBody []byte, _ []string, _, _ bool) StrictBodyMatcher {
			return &testStrictBodyMatcher{
				whole: func() bool {
					replaced := strings.ReplaceAll(string(liveBody), jwtA, "RED_JWT_A")
					replaced = strings.ReplaceAll(replaced, jwtB, "RED_JWT_B")
					return replaced == string(recBody)
				},
				jsonLeaf: func(_ []JSONPathStep, rec, live any) bool {
					rs, rok := rec.(string)
					ls, lok := live.(string)
					return rok && lok && redactJWT(ls) == rs
				},
				formField: func(_ string, recVals, liveVals []string) bool {
					return len(recVals) == 1 && len(liveVals) == 1 && redactJWT(liveVals[0]) == recVals[0]
				},
			}
		},
	})

	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name  string
		mkRec func(name, tok string, at time.Time) *models.Mock
		mkReq func(tok string) *req
	}{
		{
			name: "authorization_header",
			mkRec: func(name, tok string, at time.Time) *models.Mock {
				m := makeTestHTTPMock(name, "GET", "http://api.example/v1/me",
					map[string]string{"Host": "api.example", "Authorization": redactJWT("Bearer " + tok)},
					"", nil, "rotating.header.authorization")
				m.Spec.ReqTimestampMock = at
				return m
			},
			mkReq: func(tok string) *req {
				return makeTestReq("GET", "http://api.example/v1/me",
					http.Header{"Host": {"api.example"}, "Authorization": {"Bearer " + tok}}, "")
			},
		},
		{
			name: "json_client_assertion",
			mkRec: func(name, tok string, at time.Time) *models.Mock {
				m := makeTestHTTPMock(name, "POST", "http://api.example/oauth/token",
					map[string]string{"Host": "api.example", "Content-Type": "application/json"},
					`{"client_assertion":"`+redactJWT(tok)+`"}`,
					nil, "rotating.body.client_assertion")
				m.Spec.ReqTimestampMock = at
				return m
			},
			mkReq: func(tok string) *req {
				return makeTestReq("POST", "http://api.example/oauth/token",
					http.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}},
					`{"client_assertion":"`+tok+`"}`)
			},
		},
		{
			name: "form_assertion",
			mkRec: func(name, tok string, at time.Time) *models.Mock {
				m := makeTestHTTPMock(name, "POST", "http://api.example/oauth/form",
					map[string]string{"Host": "api.example", "Content-Type": "application/x-www-form-urlencoded"},
					"assertion="+redactJWT(tok),
					nil, "rotating.body.form.assertion")
				m.Spec.ReqTimestampMock = at
				return m
			},
			mkReq: func(tok string) *req {
				return makeTestReq("POST", "http://api.example/oauth/form",
					http.Header{"Host": {"api.example"}, "Content-Type": {"application/x-www-form-urlencoded"}},
					"assertion="+tok)
			},
		},
	}

	h := &HTTP{Logger: zap.NewNop()}
	for _, tc := range cases {
		for _, consume := range []models.ConsumeMode{models.ConsumeReuse, models.ConsumeCursorSaturate} {
			t.Run(tc.name+"/"+consume.String(), func(t *testing.T) {
				mockA := tc.mkRec("A", jwtA, base)
				mockB := tc.mkRec("B", jwtB, base.Add(time.Second))
				mockA.TestModeInfo.Lifetime, mockA.TestModeInfo.Consume = models.LifetimeSession, consume
				mockB.TestModeInfo.Lifetime, mockB.TestModeInfo.Consume = models.LifetimeSession, consume
				db := &mockMemDb{mocks: []*models.Mock{mockA, mockB}, updateUnFilteredReturn: true}

				// Caller B arrives first: must receive B (Tier 1 beats A's Tier 2).
				ok, gotB, _, err := h.match(context.Background(), tc.mkReq(jwtB), db, nil, nil, nil, false, false, false, true, false)
				if err != nil || !ok || gotB == nil || gotB.Name != "B" {
					t.Fatalf("live B served (%v, %v, %v), want B", ok, gotB, err)
				}
				// Caller A arrives second: must receive A (Tier 1 beats B's Tier 2).
				ok, gotA, _, err := h.match(context.Background(), tc.mkReq(jwtA), db, nil, nil, nil, false, false, false, true, false)
				if err != nil || !ok || gotA == nil || gotA.Name != "A" {
					t.Fatalf("live A served (%v, %v, %v), want A", ok, gotA, err)
				}
				// Freshly minted JWT on a new run matches via Tier 2 rotating excuse.
				ok, gotFresh, _, err := h.match(context.Background(), tc.mkReq(jwtFresh), db, nil, nil, nil, false, false, false, true, false)
				if err != nil || !ok || gotFresh == nil {
					t.Fatalf("live fresh JWT served (%v, %v, %v), want served", ok, gotFresh, err)
				}
			})
		}
	}

	// Verify 3-tier order in preferExactStrictFits: Tier 0 (exact literal) >
	// Tier 1 (exact redacted) > Tier 2 (rotating excuse).
	tier2 := makeTestHTTPMock("m-rot", "GET", "http://api.example/v1/me",
		map[string]string{"Host": "api.example", "Authorization": "Bearer RED_JWT_A"},
		"", nil, "rotating.header.authorization")
	tier1 := makeTestHTTPMock("m-red", "GET", "http://api.example/v1/me",
		map[string]string{"Host": "api.example", "Authorization": "Bearer RED_JWT_B"},
		"", nil, "rotating.header.authorization")
	tier0 := makeTestHTTPMock("m-lit", "GET", "http://api.example/v1/me",
		map[string]string{"Host": "api.example", "Authorization": "Bearer " + jwtB},
		"", nil)
	liveB := makeTestReq("GET", "http://api.example/v1/me",
		http.Header{"Host": {"api.example"}, "Authorization": {"Bearer " + jwtB}}, "")
	ordered := preferExactStrictFits(context.Background(), liveB, destination{host: "api.example"}, []*models.Mock{tier2, tier1, tier0}, strictNoise{})
	gotNames := strings.Join(mockNamesOf(ordered), ",")
	if gotNames != "m-lit,m-red,m-rot" {
		t.Fatalf("preferExactStrictFits 3-tier order = %q, want %q", gotNames, "m-lit,m-red,m-rot")
	}
}

func TestStrictRotatingHeaderValidatedUnderProvenFlakyHeaderNoise(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	withTestRedactionHooks(t, &testRedactionHooks{
		isRotating: func(pos, liveVal string) bool {
			return pos == "header.x-amz-security-token" && len(liveVal) >= 16
		},
	})

	rec := makeTestHTTPMock("m-aws", "GET", "http://sts.example/v1/data",
		map[string]string{"Host": "sts.example", "X-Amz-Security-Token": "RED_AWS_SEC_TOKEN"},
		"", nil, "rotating.header.x-amz-security-token")

	h := &HTTP{Logger: zap.NewNop()}
	// Real ProvenFlakyHeaderNoise includes x-amz-security-token, yet a mock
	// explicitly marked rotating.header.x-amz-security-token must still validate
	// presence and rotating-credential shape.
	n := h.newStrictNoise(models.ProvenFlakyHeaderNoise(), nil, nil)
	liveDest := destination{host: "sts.example"}

	validReq := makeTestReq("GET", "http://sts.example/v1/data",
		http.Header{"Host": {"sts.example"}, "X-Amz-Security-Token": {"IQoJb3JpZ2luX2VjEFQaCXVzLWVhc3QtMQ"}}, "")
	if diffs := strictDiff(context.Background(), validReq, liveDest, rec, n); len(diffs) != 0 {
		t.Fatalf("valid rotating X-Amz-Security-Token rejected under ProvenFlakyHeaderNoise: %+v", diffs)
	}

	emptyReq := makeTestReq("GET", "http://sts.example/v1/data",
		http.Header{"Host": {"sts.example"}, "X-Amz-Security-Token": {""}}, "")
	if diffs := strictDiff(context.Background(), emptyReq, liveDest, rec, n); len(diffs) == 0 {
		t.Fatal("empty X-Amz-Security-Token must be rejected when marked rotating.header.x-amz-security-token")
	}

	missingReq := makeTestReq("GET", "http://sts.example/v1/data",
		http.Header{"Host": {"sts.example"}}, "")
	if diffs := strictDiff(context.Background(), missingReq, liveDest, rec, n); len(diffs) == 0 {
		t.Fatal("missing X-Amz-Security-Token must be rejected when marked rotating.header.x-amz-security-token")
	}

	// Explicit user declaration in keploy.yml test.globalNoise.header still wins.
	userNoise := NewRequestNoise(zap.NewNop(), models.OutgoingOptions{
		NoiseConfig: map[string]map[string][]string{
			"header": {"X-Amz-Security-Token": {}},
		},
	})
	userCtx := withUserHeaderNoise(context.Background(), userNoise.userHeader)
	userStrict := h.newStrictNoise(userNoise.Header, userNoise.Body, userNoise.URL).withUserHeaders(userCtx)
	if diffs := strictDiff(userCtx, missingReq, liveDest, rec, userStrict); len(diffs) != 0 {
		t.Fatalf("explicit user keploy.yml header noise must override rotating check: %+v", diffs)
	}
}

func TestStrictRedactedURLDiffReasons(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	withTestRedactionHooks(t, &testRedactionHooks{})
	liveDest := destination{host: "api.example"}

	// 1. Redacted URL path diff includes actionable globalNoise.global.url hint.
	pathRec := makeTestHTTPMock("m-path", "GET", "http://api.example/v1/tok/RED_A",
		map[string]string{"Host": "api.example"}, "", nil, models.RedactedURLPath)
	pathLive := makeTestReq("GET", "http://api.example/v1/tok/other", http.Header{"Host": {"api.example"}}, "")
	diffs := strictDiff(context.Background(), pathLive, liveDest, pathRec, strictNoise{})
	if len(diffs) != 1 || !strings.Contains(diffs[0].why, "test.globalNoise.global.url") {
		t.Fatalf("redacted path diff why = %+v, want actionable test.globalNoise.global.url hint", diffs)
	}

	// 2. Redacted query param diff names the parameter and globalNoise.global.url.
	qRec := makeTestHTTPMock("m-q", "GET", "http://api.example/v1/verify?token=RED_A",
		map[string]string{"Host": "api.example"}, "", nil, "url.query.token")
	qLive := makeTestReq("GET", "http://api.example/v1/verify?token=other", http.Header{"Host": {"api.example"}}, "")
	diffs = strictDiff(context.Background(), qLive, liveDest, qRec, strictNoise{})
	if len(diffs) != 1 || !strings.Contains(diffs[0].why, "token") || !strings.Contains(diffs[0].why, "test.globalNoise.global.url") {
		t.Fatalf("redacted query diff why = %+v, want parameter name and test.globalNoise.global.url hint", diffs)
	}

	// 3. Redacted malformed raw query diff includes globalNoise.global.url hint.
	rawRec := makeTestHTTPMock("m-rawq", "GET", "http://api.example/v1/verify?raw=RED_A;bad",
		map[string]string{"Host": "api.example"}, "", nil, models.RedactedURLRawQuery)
	rawLive := makeTestReq("GET", "http://api.example/v1/verify?raw=other;bad", http.Header{"Host": {"api.example"}}, "")
	diffs = strictDiff(context.Background(), rawLive, liveDest, rawRec, strictNoise{})
	if len(diffs) != 1 || !strings.Contains(diffs[0].why, "test.globalNoise.global.url") {
		t.Fatalf("redacted raw query diff why = %+v, want actionable test.globalNoise.global.url hint", diffs)
	}

	// 4. Strict miss report NextSteps offers header: {authorization: []} for a
	// marked non-SigV4 Bearer header, test.globalNoise.global.url for a marked
	// query parameter, and test.globalNoise.global.requestbody (never body) for
	// marked JSON/form body fields.
	authRec := makeTestHTTPMock("m-auth", "GET", "http://api.example/v1/me",
		map[string]string{"Host": "api.example", "Authorization": "Bearer RED_A"}, "", nil, "header.authorization")
	authLive := makeTestReq("GET", "http://api.example/v1/me",
		http.Header{"Host": {"api.example"}, "Authorization": {"Bearer other"}}, "")
	authDiffs := strictDiff(context.Background(), authLive, liveDest, authRec, strictNoise{})
	authHTTPReq := &http.Request{Method: "GET", URL: authLive.url, Header: authLive.header}
	authRep := strictMismatchReport(authHTTPReq, nil, "api.example", &matchDiag{closest: authRec, differs: authDiffs}, []string{"api.example"}, models.MatchPhaseStrict, 1, placesOf(authRec))
	if authRep == nil || !strings.Contains(authRep.NextSteps, "test.globalNoise.global.header") || !strings.Contains(authRep.NextSteps, "authorization: []") {
		t.Fatalf("marked non-SigV4 Authorization NextSteps = %q, want header: {authorization: []}", authRep.NextSteps)
	}

	qHTTPReq := &http.Request{Method: "GET", URL: qLive.url, Header: qLive.header}
	qDiffs := strictDiff(context.Background(), qLive, liveDest, qRec, strictNoise{})
	qRep := strictMismatchReport(qHTTPReq, nil, "api.example", &matchDiag{closest: qRec, differs: qDiffs}, []string{"api.example"}, models.MatchPhaseStrict, 1, placesOf(qRec))
	if qRep == nil || !strings.Contains(qRep.NextSteps, "test.globalNoise.global.url") || !strings.Contains(qRep.NextSteps, "query.token") {
		t.Fatalf("marked query param NextSteps = %q, want test.globalNoise.global.url hint naming query.token", qRep.NextSteps)
	}

	jsonRec := makeTestHTTPMock("m-json-why", "POST", "http://api.example/v1/login",
		map[string]string{"Host": "api.example", "Content-Type": "application/json"},
		`{"password":"RED_A"}`, nil, "body.password")
	jsonLive := makeTestReq("POST", "http://api.example/v1/login",
		http.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}}, `{"password":"other"}`)
	jsonDiffs := strictDiff(context.Background(), jsonLive, liveDest, jsonRec, strictNoise{})
	if len(jsonDiffs) != 1 || !strings.Contains(jsonDiffs[0].why, "test.globalNoise.global.requestbody") || !strings.Contains(jsonDiffs[0].why, "requestbody: {password: []}") {
		t.Fatalf("marked JSON body diff why = %+v, want requestbody bucket hint", jsonDiffs)
	}
}

func TestKeyedLaxRead_NormalCallsStayIndexedWithOnePathRedactedMock(t *testing.T) {
	// With 1,000 POST mocks including 1 path-redacted webhook mock, a normal
	// POST whose live path does not redact stays on the keyed path index
	// (0 whole-pool scans, 1 candidate read) while a live webhook call falls
	// back and matches the path-redacted mock.
	t.Setenv(provenswitch.Env, "")
	withTestRedactionHooks(t, &testRedactionHooks{
		redactPath: func(liveEscapedPath string) (string, bool) {
			if strings.Contains(liveEscapedPath, "/services/T01/B02/live-secret") {
				return "/services/T01/B02/RED_HOOK", true
			}
			return "", false
		},
	})

	const n = 1000
	mocks := make([]*models.Mock, 0, n)
	for i := 0; i < n-1; i++ {
		m := makeTestHTTPMock("post-"+strconv.Itoa(i), "POST",
			"http://api.example/v1/orders/"+strconv.Itoa(i),
			map[string]string{"Host": "api.example", "Content-Type": "application/json"},
			`{"id":`+strconv.Itoa(i)+`}`, nil)
		m.TestModeInfo.Lifetime = models.LifetimeSession
		mocks = append(mocks, m)
	}
	webhook := makeTestHTTPMock("slack-webhook", "POST",
		"http://hooks.example/services/T01/B02/RED_HOOK",
		map[string]string{"Host": "hooks.example", "Content-Type": "application/json"},
		`{"text":"hello"}`, nil, models.RedactedURLPath)
	webhook.TestModeInfo.Lifetime = models.LifetimeSession
	mocks = append(mocks, webhook)

	db := keyedDB(mocks...)
	h := &HTTP{Logger: zap.NewNop()}

	// Normal POST call: must use keyedLaxRead (0 wholeReads, 1 pass1 candidate).
	normalReq := makeTestReq("POST", "http://api.example/v1/orders/42",
		http.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}}, `{"id":42}`)
	rd, _, ok := h.keyedLaxRead(normalReq, db, nil, nil)
	if !ok {
		t.Fatal("keyedLaxRead fell back to full pool for normal POST unrelated to path redaction")
	}
	if len(rd.pass1) != 1 || rd.pass1[0].Name != "post-42" {
		t.Fatalf("keyedLaxRead pass1 = %v, want [post-42]", mockNamesOf(rd.pass1))
	}
	if db.wholeReads != 0 {
		t.Fatalf("normal POST performed %d whole-pool reads, want 0", db.wholeReads)
	}

	// Live webhook POST whose path redacts: keyedLaxRead falls back cleanly so
	// SchemaMatch finds the path-redacted webhook mock (both with and without
	// urlNoise).
	hookReq := makeTestReq("POST", "http://hooks.example/services/T01/B02/live-secret",
		http.Header{"Host": {"hooks.example"}, "Content-Type": {"application/json"}}, `{"text":"hello"}`)
	if _, _, ok := h.keyedLaxRead(hookReq, db, nil, nil); ok {
		t.Fatal("keyedLaxRead should fall back to full pool when live path redacts and a path-redacted mock exists")
	}
	if _, _, ok := h.keyedLaxRead(hookReq, db, nil, []string{`^/v1/ignored/`}); ok {
		t.Fatal("keyedLaxRead with urlNoise should fall back when live path redacts and a path-redacted mock exists")
	}
	served := matchKeyed(t, hookReq, db)
	if served == nil || served.Name != "slack-webhook" {
		t.Fatalf("webhook call served %v, want slack-webhook", served)
	}
}

func TestStrictMatch_PrefersLiteralOverRedactedCandidate(t *testing.T) {
	// In strict mode, when both a redacted candidate (listed first) and an
	// exact literal candidate fit a live request, strict matching must prefer
	// the exact literal candidate.
	t.Setenv(provenswitch.Env, "1")
	withTestRedactionHooks(t, &testRedactionHooks{
		headerMatch: func(name, recVal, liveVal string, _ bool) bool {
			return name == "x-api-key" && recVal == "RED_"+liveVal
		},
	})

	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	redactedMock := makeTestHTTPMock("m-redacted", "GET", "http://api.example/v1/items",
		map[string]string{"Host": "api.example", "X-Api-Key": "RED_secret-1"},
		"", nil, "header.x-api-key")
	redactedMock.Spec.ReqTimestampMock = base
	redactedMock.TestModeInfo.Lifetime, redactedMock.TestModeInfo.Consume = models.LifetimeSession, models.ConsumeReuse

	literalMock := makeTestHTTPMock("m-literal", "GET", "http://api.example/v1/items",
		map[string]string{"Host": "api.example", "X-Api-Key": "secret-1"},
		"", nil)
	literalMock.Spec.ReqTimestampMock = base.Add(time.Second)
	literalMock.TestModeInfo.Lifetime, literalMock.TestModeInfo.Consume = models.LifetimeSession, models.ConsumeReuse

	db := &mockMemDb{mocks: []*models.Mock{redactedMock, literalMock}, updateUnFilteredReturn: true}
	h := &HTTP{Logger: zap.NewNop()}
	in := makeTestReq("GET", "http://api.example/v1/items",
		http.Header{"Host": {"api.example"}, "X-Api-Key": {"secret-1"}}, "")

	ok, got, _, err := h.match(context.Background(), in, db, nil, nil, nil, false, false, false, true, false)
	if err != nil || !ok || got == nil || got.Name != "m-literal" {
		t.Fatalf("strict match served (%v, %v, %v), want m-literal over m-redacted", ok, got, err)
	}
}

func TestStrictBodyIndex_RotatingBodyNotPinnedByPrint(t *testing.T) {
	// A mock with a rotating body mark (rotating.body.*) must not be indexed by
	// its recorded body print (plainPrint returns false so it lands in b.rest),
	// ensuring a freshly minted JWT body still finds the recording in an
	// indexed strict-mode pool.
	t.Setenv(provenswitch.Env, "1")
	jwtFresh := "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJmcmVzaC1ydW4ifQ.sigFresh"
	withTestRedactionHooks(t, &testRedactionHooks{
		isRotating: func(pos, liveVal string) bool {
			return pos == "body.client_assertion" && strings.Count(liveVal, ".") == 2 && strings.HasPrefix(liveVal, "eyJ")
		},
		redactForPrint: func(_ string, liveBody []byte) (string, bool) {
			return strings.ReplaceAll(string(liveBody), jwtFresh, "RED_JWT_DIFFERENT_PRINT"), true
		},
	})

	rotMock := makeTestHTTPMock("m-rot-body", "POST", "http://api.example/oauth/token",
		map[string]string{"Host": "api.example", "Content-Type": "application/json"},
		`{"grant_type":"client_credentials","client_assertion":"RED_JWT_RECORDED"}`,
		nil, "rotating.body.client_assertion")
	rotMock.TestModeInfo.Lifetime, rotMock.TestModeInfo.Consume = models.LifetimeSession, models.ConsumeReuse

	if _, ok := plainPrint(rotMock); ok {
		t.Fatal("plainPrint returned ok=true for mock with rotating.body.* mark, want false so bucket files it in rest")
	}

	otherMock := makeTestHTTPMock("m-other", "POST", "http://api.example/oauth/token",
		map[string]string{"Host": "api.example", "Content-Type": "application/json"},
		`{"grant_type":"refresh_token"}`, nil)
	otherMock.TestModeInfo.Lifetime, otherMock.TestModeInfo.Consume = models.LifetimeSession, models.ConsumeReuse

	db := keyedDB(otherMock, rotMock)
	in := makeTestReq("POST", "http://api.example/oauth/token",
		http.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}},
		`{"grant_type":"client_credentials","client_assertion":"`+jwtFresh+`"}`)

	served := matchKeyed(t, in, db)
	if served == nil || served.Name != "m-rot-body" {
		t.Fatalf("indexed strict match for freshly minted rotating JWT body served %v, want m-rot-body", served)
	}
}

func TestStatefulCursorSessionTierPollsWithRefreshedBearerToken(t *testing.T) {
	// Default mode (KEPLOY_PROVEN unset), session tier with DeriveLifetime():
	// repeated polls across GET, POST, and POST-with-password where bearer token
	// was refreshed after poll 1 at record and kept at replay must walk r1,r2,r3.
	t.Setenv(provenswitch.Env, "")
	withTestRedactionHooks(t, &testRedactionHooks{
		preferHeaders: func(live http.Header, candidates []*models.Mock) []*models.Mock {
			want := "Bearer RED_" + strings.TrimPrefix(live.Get("Authorization"), "Bearer ")
			var out []*models.Mock
			for _, m := range candidates {
				if m.Spec.HTTPReq.Header["Authorization"] == want {
					out = append(out, m)
				}
			}
			if len(out) > 0 {
				return out
			}
			return candidates
		},
		newLiveBody: func(_ string, liveBody []byte) LiveBodyMatcher {
			red := strings.ReplaceAll(string(liveBody), `"Summer2024xQ"`, `"RED_Summer2024xQ"`)
			return funcLiveBodyMatcher{match: func(m *models.Mock) bool {
				return m.Spec.HTTPReq.EffectiveBody() == red
			}}
		},
	})

	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		method   string
		recBody  string
		liveBody string
		marks    []string
	}{
		{
			name:   "GET_empty_body",
			method: "GET",
			marks:  []string{"header.authorization"},
		},
		{
			name:     "POST_json_body",
			method:   "POST",
			recBody:  `{"job":7}`,
			liveBody: `{"job":7}`,
			marks:    []string{"header.authorization"},
		},
		{
			name:     "POST_json_with_redacted_password",
			method:   "POST",
			recBody:  `{"job":7,"password":"RED_Summer2024xQ"}`,
			liveBody: `{"job":7,"password":"Summer2024xQ"}`,
			marks:    []string{"header.authorization", "body.password"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recToks := []string{"Bearer RED_tok-1", "Bearer RED_tok-2", "Bearer RED_tok-2"}
			var mocks []*models.Mock
			for i, tok := range recToks {
				hdr := map[string]string{"Host": "api.example", "Accept": "application/json", "Authorization": tok}
				if tc.recBody != "" {
					hdr["Content-Type"] = "application/json"
				}
				m := makeTestHTTPMock("r"+strconv.Itoa(i+1), tc.method, "http://api.example/v1/jobs/status",
					hdr, tc.recBody, nil, tc.marks...)
				m.Spec.Metadata = map[string]string{"type": models.HTTPClient}
				m.DeriveLifetime()
				m.Spec.ReqTimestampMock = base.Add(time.Duration(i) * time.Second)
				mocks = append(mocks, m)
			}
			db := keyedDB(mocks...)
			for i, want := range []string{"r1", "r2", "r3"} {
				hdr := http.Header{"Host": {"api.example"}, "Accept": {"application/json"}, "Authorization": {"Bearer tok-1"}}
				if tc.liveBody != "" {
					hdr.Set("Content-Type", "application/json")
				}
				in := makeTestReq(tc.method, "http://api.example/v1/jobs/status", hdr, tc.liveBody)
				served := matchKeyed(t, in, db)
				if served == nil || served.Name != want {
					t.Fatalf("poll %d served %v, want %q", i+1, served, want)
				}
			}
		})
	}
}

func TestStrictStaticMarkedHeaderNeverExcusedByRotatingShape(t *testing.T) {
	// A header marked static (header.authorization / header.x-api-key, NOT
	// rotating.header.*) must never be excused by IsRotatingValue even when the
	// live request supplies a valid rotating-credential shape (3-segment JWT or
	// AWS SigV4).
	t.Setenv(provenswitch.Env, "1")
	var rotCalls atomic.Int64
	withTestRedactionHooks(t, &testRedactionHooks{
		headerMatch: func(_, recVal, liveVal string, _ bool) bool {
			return false
		},
		isRotating: func(_, _ string) bool {
			rotCalls.Add(1)
			return true
		},
	})

	liveDest := destination{host: "api.example"}
	jwtLive := "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ1c2VyIn0.sig"
	sigV4Live := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261204/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=" + strings.Repeat("a", 64)

	authRec := makeTestHTTPMock("m-static-auth", "GET", "http://api.example/v1/data",
		map[string]string{"Host": "api.example", "Authorization": "Bearer RED_STATIC_KEY"},
		"", nil, "header.authorization")
	for _, liveVal := range []string{"Bearer " + jwtLive, sigV4Live} {
		in := makeTestReq("GET", "http://api.example/v1/data",
			http.Header{"Host": {"api.example"}, "Authorization": {liveVal}}, "")
		if diffs := strictDiff(context.Background(), in, liveDest, authRec, strictNoise{}); len(diffs) == 0 {
			t.Fatalf("static header.authorization was wrongly excused by live value %q", liveVal)
		}
	}

	keyRec := makeTestHTTPMock("m-static-key", "GET", "http://api.example/v1/data",
		map[string]string{"Host": "api.example", "X-Api-Key": "RED_STATIC_KEY"},
		"", nil, "header.x-api-key")
	keyIn := makeTestReq("GET", "http://api.example/v1/data",
		http.Header{"Host": {"api.example"}, "X-Api-Key": {jwtLive}}, "")
	if diffs := strictDiff(context.Background(), keyIn, liveDest, keyRec, strictNoise{}); len(diffs) == 0 {
		t.Fatal("static header.x-api-key was wrongly excused by rotating JWT shape")
	}
	if got := rotCalls.Load(); got != 0 {
		t.Fatalf("IsRotatingValue called %d times on static-marked headers, want 0", got)
	}
}

func TestExactBodyMatch_KeptRotatingPerTestMockAdvancesOnMintedJWT(t *testing.T) {
	// Default mode, per-test tier: two calls with minted JSON client_assertion
	// JWTs. Call 1 serves r1 and keeps r1 for byte-identical repeats; Call 2
	// with a fresh JWT must skip kept r1 in the rotating-body branch and serve r2.
	t.Setenv(provenswitch.Env, "")
	jwt1 := "eyJhbGciOiJSUzI1NiJ9.eyJqdGkiOiIxIn0.sig1"
	jwt2 := "eyJhbGciOiJSUzI1NiJ9.eyJqdGkiOiIyIn0.sig2"

	withTestRedactionHooks(t, &testRedactionHooks{
		newLiveBody: func(_ string, liveBody []byte) LiveBodyMatcher {
			isJWT := strings.Contains(string(liveBody), "eyJ")
			return funcLiveBodyMatcher{match: func(m *models.Mock) bool {
				return isJWT && m.HasRotatingBodyPath("client_assertion")
			}}
		},
		redactForPrint: func(_ string, liveBody []byte) (string, bool) {
			s := string(liveBody)
			if strings.Contains(s, jwt1) {
				return strings.ReplaceAll(s, jwt1, "RED_JWT_1"), true
			}
			if strings.Contains(s, jwt2) {
				return strings.ReplaceAll(s, jwt2, "RED_JWT_2"), true
			}
			return "", false
		},
	})

	h := &HTTP{Logger: zap.NewNop()}
	r1 := makeTestHTTPMock("r1", "POST", "http://api.example/oauth/token",
		map[string]string{"Host": "api.example", "Content-Type": "application/json"},
		`{"client_assertion":"RED_JWT_1"}`, nil, "rotating.body.client_assertion")
	r2 := makeTestHTTPMock("r2", "POST", "http://api.example/oauth/token",
		map[string]string{"Host": "api.example", "Content-Type": "application/json"},
		`{"client_assertion":"RED_JWT_2"}`, nil, "rotating.body.client_assertion")

	held := func(*models.Mock) bool { return true }
	// r1 is kept after Call 1. A fresh minted JWT (not r1's exact redaction)
	// must skip kept r1 and pick r2.
	kept := func(name string) bool { return name == "r1" }
	ok, got := h.exactBodyMatchWithKept("application/json", []byte(`{"client_assertion":"`+jwt2+`"}`), []*models.Mock{r1, r2}, held, kept)
	if !ok || got == nil || got.Name != "r2" {
		t.Fatalf("second minted JWT call served (%v, %v), want r2", ok, got)
	}
	// An exact repeat of r1's own JWT still matches kept r1 via exact redaction.
	ok, got = h.exactBodyMatchWithKept("application/json", []byte(`{"client_assertion":"`+jwt1+`"}`), []*models.Mock{r1, r2}, held, kept)
	if !ok || got == nil || got.Name != "r1" {
		t.Fatalf("exact repeat of r1 JWT served (%v, %v), want r1", ok, got)
	}
}

func TestDisableStatefulMocks_RotatesOverSchemaMatched(t *testing.T) {
	// With disableStatefulMocks (statefulMocks == false), header preference
	// must not narrow schemaMatched so served-order rotation still walks r1,r2,r3.
	t.Setenv(provenswitch.Env, "")
	var prefCalls atomic.Int64
	withTestRedactionHooks(t, &testRedactionHooks{
		preferHeaders: func(live http.Header, candidates []*models.Mock) []*models.Mock {
			prefCalls.Add(1)
			want := "Bearer RED_" + strings.TrimPrefix(live.Get("Authorization"), "Bearer ")
			for _, m := range candidates {
				if m.Spec.HTTPReq.Header["Authorization"] == want {
					return []*models.Mock{m}
				}
			}
			return candidates
		},
	})

	r1 := makeTestHTTPMock("r1", "GET", "http://api.example/v1/poll",
		map[string]string{"Host": "api.example", "Authorization": "Bearer RED_tok-1"}, "", nil, "header.authorization")
	r2 := makeTestHTTPMock("r2", "GET", "http://api.example/v1/poll",
		map[string]string{"Host": "api.example", "Authorization": "Bearer RED_tok-2"}, "", nil, "header.authorization")
	r3 := makeTestHTTPMock("r3", "GET", "http://api.example/v1/poll",
		map[string]string{"Host": "api.example", "Authorization": "Bearer RED_tok-2"}, "", nil, "header.authorization")

	// Simulate served-order rotation (UpdateUnFilteredMock moving the served
	// recording to the back of the slice) when statefulMocks is false.
	pool := []*models.Mock{r1, r2, r3}
	h := &HTTP{Logger: zap.NewNop()}
	var got []string
	for range 3 {
		db := &mockMemDb{mocks: pool, updateUnFilteredReturn: true}
		in := makeTestReq("GET", "http://api.example/v1/poll",
			http.Header{"Host": {"api.example"}, "Authorization": {"Bearer tok-1"}}, "")
		ok, stub, _, err := h.match(context.Background(), in, db, nil, nil, nil, false, false, false, false, false)
		if err != nil || !ok || stub == nil {
			t.Fatalf("match failed: ok=%v stub=%v err=%v", ok, stub, err)
		}
		got = append(got, stub.Name)
		// Rotate served mock to the end, mirroring MockManager SortOrder bump.
		pool = append(pool[1:], pool[0])
	}
	if strings.Join(got, ",") != "r1,r2,r3" {
		t.Fatalf("disableStatefulMocks served %v, want [r1 r2 r3]", got)
	}
	if prefCalls.Load() != 0 {
		t.Fatalf("PreferHeaderMatches called %d times with statefulMocks=false, want 0", prefCalls.Load())
	}
}

type funcTieredLiveBodyMatcher struct {
	exact func(*models.Mock) bool
	match func(*models.Mock) bool
}

func (f funcTieredLiveBodyMatcher) MatchExact(m *models.Mock) bool {
	return f.exact != nil && f.exact(m)
}

func (f funcTieredLiveBodyMatcher) Match(m *models.Mock) bool {
	return f.match != nil && f.match(m)
}

func TestTieredLiveBodyMatcher_ExactRedactionBeatsEarlierRotatingExcuse(t *testing.T) {
	// Default mode (KEPLOY_PROVEN unset): two recordings A and B on the same
	// path both mark rotating.body.client_assertion. When matcher implements
	// TieredLiveBodyMatcher, Pass 1 (MatchExact) lets caller B's own recorded
	// credential beat A's rotating excuse, while a third caller C with a
	// freshly minted JWT falls through to Pass 2 and skips kept mocks.
	t.Setenv(provenswitch.Env, "")

	jwtA := "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ1c2VyLWEifQ.sigA"
	jwtB := "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ1c2VyLWIifQ.sigB"
	jwtC := "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ1c2VyLWMifQ.sigC"

	redactBody := func(body []byte) (string, bool) {
		s := string(body)
		switch {
		case strings.Contains(s, jwtA):
			return strings.ReplaceAll(s, jwtA, "RED_JWT_A"), true
		case strings.Contains(s, jwtB):
			return strings.ReplaceAll(s, jwtB, "RED_JWT_B"), true
		case strings.Contains(s, jwtC):
			return strings.ReplaceAll(s, jwtC, "RED_JWT_C"), true
		default:
			return "", false
		}
	}

	withTestRedactionHooks(t, &testRedactionHooks{
		newLiveBody: func(_ string, liveBody []byte) LiveBodyMatcher {
			red, redOK := redactBody(liveBody)
			isJWT := strings.Contains(string(liveBody), "eyJ")
			return funcTieredLiveBodyMatcher{
				exact: func(m *models.Mock) bool {
					return redOK && m.Spec.HTTPReq.EffectiveBody() == red
				},
				match: func(m *models.Mock) bool {
					return isJWT && m.HasRotatingBodyPath("client_assertion")
				},
			}
		},
		redactForPrint: func(_ string, liveBody []byte) (string, bool) {
			return redactBody(liveBody)
		},
	})

	h := &HTTP{Logger: zap.NewNop()}
	recA := makeTestHTTPMock("rec-A", "POST", "http://api.example/oauth/token",
		map[string]string{"Host": "api.example", "Content-Type": "application/json"},
		`{"client_assertion":"RED_JWT_A"}`, nil, "rotating.body.client_assertion")
	recB := makeTestHTTPMock("rec-B", "POST", "http://api.example/oauth/token",
		map[string]string{"Host": "api.example", "Content-Type": "application/json"},
		`{"client_assertion":"RED_JWT_B"}`, nil, "rotating.body.client_assertion")
	recA.TestModeInfo.Lifetime, recA.TestModeInfo.Consume = models.LifetimeSession, models.ConsumeReuse
	recB.TestModeInfo.Lifetime, recB.TestModeInfo.Consume = models.LifetimeSession, models.ConsumeReuse

	held := func(*models.Mock) bool { return true }
	candidates := []*models.Mock{recA, recB}

	// 1. Caller B calls first: Pass 1 (MatchExact) must pick rec-B even though
	// rec-A is first in candidates and matches via rotating excuse in Pass 2.
	ok, got := h.exactBodyMatchWithKept("application/json", []byte(`{"client_assertion":"`+jwtB+`"}`), candidates, held, nil)
	if !ok || got == nil || got.Name != "rec-B" {
		t.Fatalf("caller B served (%v, %v), want rec-B via Pass 1 MatchExact", ok, got)
	}

	// Verify end-to-end through h.match in default mode as well.
	db := &mockMemDb{mocks: []*models.Mock{recA, recB}, updateUnFilteredReturn: true}
	reqB := makeTestReq("POST", "http://api.example/oauth/token",
		http.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}},
		`{"client_assertion":"`+jwtB+`"}`)
	ok, got, _, err := h.match(context.Background(), reqB, db, nil, nil, nil, false, false, false, true, false)
	if err != nil || !ok || got == nil || got.Name != "rec-B" {
		t.Fatalf("default-mode match for caller B served (%v, %v, %v), want rec-B", ok, got, err)
	}

	// 2. Caller C with a freshly minted JWT while rec-A is kept: Pass 1 finds
	// no exact match, Pass 2 skips kept rec-A and advances to rec-B.
	kept := func(name string) bool { return name == "rec-A" }
	ok, got = h.exactBodyMatchWithKept("application/json", []byte(`{"client_assertion":"`+jwtC+`"}`), candidates, held, kept)
	if !ok || got == nil || got.Name != "rec-B" {
		t.Fatalf("caller C minted JWT with rec-A kept served (%v, %v), want rec-B", ok, got)
	}

	// 3. Exact repeat of caller A's own JWT still matches kept rec-A in Pass 1.
	ok, got = h.exactBodyMatchWithKept("application/json", []byte(`{"client_assertion":"`+jwtA+`"}`), candidates, held, kept)
	if !ok || got == nil || got.Name != "rec-A" {
		t.Fatalf("exact repeat of caller A with rec-A kept served (%v, %v), want rec-A", ok, got)
	}

	// 4. If held(rec-B) refuses rec-B (pattern guard), Pass 1 must not serve it
	// and falls back to Pass 2 for rec-A.
	refuseB := func(m *models.Mock) bool { return m.Name != "rec-B" }
	ok, got = h.exactBodyMatchWithKept("application/json", []byte(`{"client_assertion":"`+jwtB+`"}`), candidates, refuseB, nil)
	if !ok || got == nil || got.Name != "rec-A" {
		t.Fatalf("held refusal on rec-B served (%v, %v), want fallback to rec-A", ok, got)
	}
}

func TestUnmarkedSiblingFourDigitCollisionRejected(t *testing.T) {
	// Stub redaction hooks simulate a 4-digit collision where Redact("9317") ==
	// "4821" in addition to Redact("live-sec") == "RED_SEC". When a mock marks
	// one field but leaves a sibling unmarked, neither strict mode nor default
	// mode may invoke redaction hooks on the unmarked sibling or excuse it.
	collides := func(rec, live string) bool {
		return (rec == "RED_SEC" && live == "live-sec") ||
			(rec == "Bearer RED_SEC" && live == "Bearer live-sec") ||
			(rec == "4821" && live == "9317")
	}

	t.Run("header_unmarked_sibling", func(t *testing.T) {
		var headerHookCalls []string
		var preferCalls atomic.Int64
		withTestRedactionHooks(t, &testRedactionHooks{
			headerMatch: func(name, recVal, liveVal string, _ bool) bool {
				headerHookCalls = append(headerHookCalls, name)
				return collides(recVal, liveVal)
			},
			preferHeaders: func(_ http.Header, candidates []*models.Mock) []*models.Mock {
				preferCalls.Add(1)
				return candidates
			},
		})

		rec := makeTestHTTPMock("m-hdr-sib", "GET", "http://api.example/v1/account",
			map[string]string{
				"Host":          "api.example",
				"Authorization": "Bearer RED_SEC",
				"X-Branch-Pin":  "4821",
			}, "", nil, "header.authorization")
		live := makeTestReq("GET", "http://api.example/v1/account",
			http.Header{
				"Host":          {"api.example"},
				"Authorization": {"Bearer live-sec"},
				"X-Branch-Pin":  {"9317"},
			}, "")

		// Strict mode (KEPLOY_PROVEN=1): rejects unmarked X-Branch-Pin and never
		// calls HeaderValueMatches for it.
		t.Setenv(provenswitch.Env, "1")
		diffs := strictDiff(context.Background(), live, destination{host: "api.example"}, rec, strictNoise{})
		if len(diffs) != 1 || diffs[0].diff.Path != "header.x-branch-pin" {
			t.Fatalf("strictDiff = %+v, want single diff on unmarked header.x-branch-pin", diffs)
		}
		if slices.Contains(headerHookCalls, "x-branch-pin") {
			t.Fatalf("HeaderValueMatches wrongly called on unmarked sibling header: %v", headerHookCalls)
		}
		h := &HTTP{Logger: zap.NewNop()}
		db := &mockMemDb{mocks: []*models.Mock{rec}, updateUnFilteredReturn: true}
		if ok, _, _, err := h.match(context.Background(), live, db, nil, nil, nil, false, false, false, true, false); err != nil || ok {
			t.Fatalf("strict match wrongly accepted unmarked sibling header collision: ok=%v err=%v", ok, err)
		}

		// Default mode (KEPLOY_PROVEN=""): mocks with no header marks never
		// invoke PreferHeaderMatches.
		t.Setenv(provenswitch.Env, "")
		noHdrMark1 := makeTestHTTPMock("m-nohdr-1", "POST", "http://api.example/v1/account",
			map[string]string{"Host": "api.example", "Content-Type": "application/json", "X-Branch-Pin": "4821"},
			`{"password":"RED_SEC"}`, nil, "body.password")
		noHdrMark2 := makeTestHTTPMock("m-nohdr-2", "POST", "http://api.example/v1/account",
			map[string]string{"Host": "api.example", "Content-Type": "application/json", "X-Branch-Pin": "9999"},
			`{"password":"RED_SEC"}`, nil, "body.password")
		noHdrDB := &mockMemDb{mocks: []*models.Mock{noHdrMark1, noHdrMark2}, updateUnFilteredReturn: true}
		noHdrLive := makeTestReq("POST", "http://api.example/v1/account",
			http.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}, "X-Branch-Pin": {"9317"}},
			`{"password":"RED_SEC"}`)
		_, _, _, _ = h.match(context.Background(), noHdrLive, noHdrDB, nil, nil, nil, false, false, false, true, false)
		if c := preferCalls.Load(); c != 0 {
			t.Fatalf("PreferHeaderMatches called %d times with zero header-marked mocks, want 0", c)
		}
	})

	t.Run("query_unmarked_sibling", func(t *testing.T) {
		var queryHookCalls []string
		withTestRedactionHooks(t, &testRedactionHooks{
			queryParam: func(_ url.Values, name, recVal, liveVal string, _ []string, _ bool) bool {
				queryHookCalls = append(queryHookCalls, name)
				return collides(recVal, liveVal)
			},
			queryValues: func(_ url.Values, name string, recVals, liveVals []string, _ func(string) string, _ []string, _ bool) bool {
				queryHookCalls = append(queryHookCalls, name)
				return len(recVals) == 1 && len(liveVals) == 1 && collides(recVals[0], liveVals[0])
			},
		})

		rec := makeTestHTTPMock("m-q-sib", "GET", "http://api.example/v1/check?token=RED_SEC&pin=4821",
			map[string]string{"Host": "api.example"}, "", nil, "url.query.token")
		live := makeTestReq("GET", "http://api.example/v1/check?token=live-sec&pin=9317",
			http.Header{"Host": {"api.example"}}, "")

		h := &HTTP{Logger: zap.NewNop()}
		for _, mode := range []string{"", "1"} {
			queryHookCalls = nil
			t.Setenv(provenswitch.Env, mode)
			if mode == "1" {
				diffs := strictDiff(context.Background(), live, destination{host: "api.example"}, rec, strictNoise{})
				if len(diffs) != 1 || diffs[0].diff.Path != "query.pin" {
					t.Fatalf("mode=%q strictDiff = %+v, want single diff on unmarked query.pin", mode, diffs)
				}
			} else {
				matched, err := h.SchemaMatch(context.Background(), live, []*models.Mock{rec}, nil, nil, true)
				if err != nil || len(matched) != 0 {
					t.Fatalf("mode=%q SchemaMatch wrongly accepted unmarked sibling query collision: matched=%v err=%v", mode, mockNamesOf(matched), err)
				}
			}
			db := &mockMemDb{mocks: []*models.Mock{rec}, updateUnFilteredReturn: true}
			if ok, _, _, err := h.match(context.Background(), live, db, nil, nil, nil, true, false, false, true, false); err != nil || ok {
				t.Fatalf("mode=%q match wrongly accepted unmarked sibling query collision: ok=%v err=%v", mode, ok, err)
			}
			if slices.Contains(queryHookCalls, "pin") {
				t.Fatalf("mode=%q query redaction hook wrongly called on unmarked sibling query param: %v", mode, queryHookCalls)
			}
		}
	})

	t.Run("json_body_unmarked_sibling", func(t *testing.T) {
		var leafCalls []string
		var liveMatcherCalls atomic.Int64
		withTestRedactionHooks(t, &testRedactionHooks{
			newLiveBody: func(_ string, _ []byte) LiveBodyMatcher {
				liveMatcherCalls.Add(1)
				return funcLiveBodyMatcher{match: func(*models.Mock) bool { return true }}
			},
			newStrictBody: func(_, _ string, _, _ []byte, _ []string, _, _ bool) StrictBodyMatcher {
				return &testStrictBodyMatcher{
					whole: func() bool { return false },
					jsonLeaf: func(path []JSONPathStep, rec, live any) bool {
						var keys []string
						for _, s := range path {
							if s.Index < 0 {
								keys = append(keys, s.Key)
							}
						}
						leafCalls = append(leafCalls, strings.Join(keys, "."))
						rs, rok := rec.(string)
						ls, lok := live.(string)
						return rok && lok && collides(rs, ls)
					},
				}
			},
		})

		// Strict mode (KEPLOY_PROVEN=1): body.password is marked, body.pin is
		// unmarked. Even though Redact("9317") == "4821", body.pin must fail
		// and JSONLeafMatches must never be invoked for "pin".
		t.Setenv(provenswitch.Env, "1")
		rec := makeTestHTTPMock("m-json-sib", "POST", "http://api.example/v1/verify",
			map[string]string{"Host": "api.example", "Content-Type": "application/json"},
			`{"password":"RED_SEC","pin":"4821"}`, nil, "body.password")
		live := makeTestReq("POST", "http://api.example/v1/verify",
			http.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}},
			`{"password":"live-sec","pin":"9317"}`)
		diffs := strictDiff(context.Background(), live, destination{host: "api.example"}, rec, strictNoise{})
		if len(diffs) != 1 || diffs[0].diff.Path != "body.pin" {
			t.Fatalf("strictDiff = %+v, want single diff on unmarked body.pin", diffs)
		}
		if slices.Contains(leafCalls, "pin") {
			t.Fatalf("JSONLeafMatches wrongly called on unmarked sibling field pin: %v", leafCalls)
		}
		h := &HTTP{Logger: zap.NewNop()}
		db := &mockMemDb{mocks: []*models.Mock{rec}, updateUnFilteredReturn: true}
		if ok, _, _, err := h.match(context.Background(), live, db, nil, nil, nil, false, false, false, true, false); err != nil || ok {
			t.Fatalf("strict match wrongly accepted unmarked JSON sibling collision: ok=%v err=%v", ok, err)
		}

		// Default mode (KEPLOY_PROVEN=""): mock marks header.authorization only
		// (unmarked body). ExactBodyMatch must not call NewLiveBodyMatcher and
		// must reject the colliding body.
		t.Setenv(provenswitch.Env, "")
		noBodyMark := makeTestHTTPMock("m-json-unmarked-body", "POST", "http://api.example/v1/verify",
			map[string]string{"Host": "api.example", "Content-Type": "application/json", "Authorization": "Bearer RED_SEC"},
			`{"pin":"4821"}`, nil, "header.authorization")
		ok, got := h.ExactBodyMatch([]byte(`{"pin":"9317"}`), []*models.Mock{noBodyMark})
		if ok || got != nil {
			t.Fatalf("default-mode ExactBodyMatch wrongly accepted unmarked body collision: (%v, %v)", ok, got)
		}
		if c := liveMatcherCalls.Load(); c != 0 {
			t.Fatalf("NewLiveBodyMatcher called %d times with zero body-marked candidates, want 0", c)
		}
	})

	t.Run("multipart_part_unmarked_sibling", func(t *testing.T) {
		var partCalls []string
		var liveMatcherCalls atomic.Int64
		withTestRedactionHooks(t, &testRedactionHooks{
			newLiveBody: func(_ string, _ []byte) LiveBodyMatcher {
				liveMatcherCalls.Add(1)
				return funcLiveBodyMatcher{match: func(*models.Mock) bool { return true }}
			},
			newStrictBody: func(_, _ string, _, _ []byte, _ []string, _, _ bool) StrictBodyMatcher {
				return &testStrictBodyMatcher{
					whole: func() bool { return false },
					mpPart: func(_ int, partName, _ string, recData, liveData []byte) bool {
						partCalls = append(partCalls, partName)
						return collides(string(recData), string(liveData))
					},
				}
			},
		})

		ct := "multipart/form-data; boundary=BOUND"
		mkMultipart := func(sec, pin string) string {
			return "--BOUND\r\n" +
				"Content-Disposition: form-data; name=\"secret\"\r\n\r\n" + sec + "\r\n" +
				"--BOUND\r\n" +
				"Content-Disposition: form-data; name=\"pin\"\r\n\r\n" + pin + "\r\n" +
				"--BOUND--\r\n"
		}

		// Strict mode (KEPLOY_PROVEN=1): body.multipart.secret is marked,
		// sibling part pin is unmarked.
		t.Setenv(provenswitch.Env, "1")
		rec := makeTestHTTPMock("m-mp-sib", "POST", "http://api.example/v1/upload",
			map[string]string{"Host": "api.example", "Content-Type": ct},
			mkMultipart("RED_SEC", "4821"), nil, "body.multipart.secret")
		live := makeTestReq("POST", "http://api.example/v1/upload",
			http.Header{"Host": {"api.example"}, "Content-Type": {ct}},
			mkMultipart("live-sec", "9317"))
		diffs := strictDiff(context.Background(), live, destination{host: "api.example"}, rec, strictNoise{})
		if len(diffs) != 1 || diffs[0].diff.Path != "body.pin" {
			t.Fatalf("strictDiff = %+v, want single diff on unmarked multipart part body.pin", diffs)
		}
		if slices.Contains(partCalls, "pin") {
			t.Fatalf("MultipartPartMatches wrongly called on unmarked sibling part pin: %v", partCalls)
		}
		h := &HTTP{Logger: zap.NewNop()}
		db := &mockMemDb{mocks: []*models.Mock{rec}, updateUnFilteredReturn: true}
		if ok, _, _, err := h.match(context.Background(), live, db, nil, nil, nil, false, false, false, true, false); err != nil || ok {
			t.Fatalf("strict match wrongly accepted unmarked multipart sibling collision: ok=%v err=%v", ok, err)
		}

		// Default mode (KEPLOY_PROVEN=""): mock marks header.authorization only
		// (no body mark). ExactBodyMatch must not invoke NewLiveBodyMatcher.
		t.Setenv(provenswitch.Env, "")
		noBodyMark := makeTestHTTPMock("m-mp-unmarked-body", "POST", "http://api.example/v1/upload",
			map[string]string{"Host": "api.example", "Content-Type": ct, "Authorization": "Bearer RED_SEC"},
			mkMultipart("same", "4821"), nil, "header.authorization")
		ok, got := h.ExactBodyMatch([]byte(mkMultipart("same", "9317")), []*models.Mock{noBodyMark})
		if ok || got != nil {
			t.Fatalf("default-mode ExactBodyMatch wrongly accepted unmarked multipart body collision: (%v, %v)", ok, got)
		}
		if c := liveMatcherCalls.Load(); c != 0 {
			t.Fatalf("NewLiveBodyMatcher called %d times with zero body-marked multipart candidates, want 0", c)
		}
	})
}

func TestRedactedAndNoiseCompositionPairs(t *testing.T) {
	// Verify composition of explicit Mock.Redacted marks with both declared
	// keploy.yml noise (patternless and pattern-guarded) and learned
	// ReqBodyNoise on the same header, JSON body field, and query parameter.
	h := &HTTP{Logger: zap.NewNop()}
	dest := destination{host: "api.example"}

	t.Run("header_declared_and_learned", func(t *testing.T) {
		withTestRedactionHooks(t, &testRedactionHooks{
			headerMatch: func(name, recVal, liveVal string, _ bool) bool {
				return name == "x-api-key" && recVal == "RED_KEY" && (liveVal == "sk_live_1" || liveVal == "bad_key")
			},
		})

		// 1. Declared patternless user header noise excuses differing/missing
		// header in both strict and default modes.
		rec := makeTestHTTPMock("m-hdr-comp", "GET", "http://api.example/v1/data",
			map[string]string{"Host": "api.example", "X-Api-Key": "RED_KEY"}, "", nil, "header.x-api-key")
		userNoise := NewRequestNoise(zap.NewNop(), models.OutgoingOptions{
			NoiseConfig: map[string]map[string][]string{
				"header": {"X-Api-Key": {}},
			},
		})
		userCtx := withUserHeaderNoise(context.Background(), userNoise.userHeader)
		diffLive := makeTestReq("GET", "http://api.example/v1/data",
			http.Header{"Host": {"api.example"}, "X-Api-Key": {"totally-other"}}, "")

		t.Setenv(provenswitch.Env, "1")
		nPatternless := h.newStrictNoise(userNoise.Header, nil, nil).withUserHeaders(userCtx)
		if diffs := strictDiff(userCtx, diffLive, dest, rec, nPatternless); len(diffs) != 0 {
			t.Fatalf("declared patternless header noise + redaction mark failed strictDiff: %+v", diffs)
		}
		t.Setenv(provenswitch.Env, "")
		if matched, err := h.SchemaMatch(userCtx, diffLive, []*models.Mock{rec}, userNoise.Header, nil, false); err != nil || len(matched) != 1 {
			t.Fatalf("declared patternless header noise + redaction mark failed default SchemaMatch: matched=%v err=%v", mockNamesOf(matched), err)
		}

		// 2. Declared pattern-guarded header noise enforces the pattern on the
		// live value even when the redaction hook would have matched it.
		t.Setenv(provenswitch.Env, "1")
		nGuarded := h.newStrictNoise(map[string][]string{"X-Api-Key": {`^sk_[a-z0-9_]+$`}}, nil, nil)
		goodLive := makeTestReq("GET", "http://api.example/v1/data",
			http.Header{"Host": {"api.example"}, "X-Api-Key": {"sk_999"}}, "")
		if diffs := strictDiff(context.Background(), goodLive, dest, rec, nGuarded); len(diffs) != 0 {
			t.Fatalf("declared pattern-guarded header noise rejected matching live value: %+v", diffs)
		}
		badLive := makeTestReq("GET", "http://api.example/v1/data",
			http.Header{"Host": {"api.example"}, "X-Api-Key": {"bad_key"}}, "")
		if diffs := strictDiff(context.Background(), badLive, dest, rec, nGuarded); len(diffs) == 0 {
			t.Fatal("declared pattern-guarded header noise must reject live value outside pattern even if redaction hook matches")
		}

		// 3. Learned header noise on the same marked header excuses drift when
		// unguarded, but never bypasses a declared pattern guard.
		learnedRec := rec.DeepCopy()
		learnedRec.Spec.ReqBodyNoise = map[string][]string{"header.x-api-key": {}}
		if diffs := strictDiff(context.Background(), diffLive, dest, learnedRec, strictNoise{}); len(diffs) != 0 {
			t.Fatalf("learned header noise + redaction mark failed strictDiff: %+v", diffs)
		}
		if diffs := strictDiff(context.Background(), badLive, dest, learnedRec, nGuarded); len(diffs) == 0 {
			t.Fatal("learned header noise + redaction mark must not bypass declared pattern guard")
		}
	})

	t.Run("json_body_declared_and_learned", func(t *testing.T) {
		withTestRedactionHooks(t, &testRedactionHooks{
			newLiveBody: func(_ string, _ []byte) LiveBodyMatcher {
				return funcLiveBodyMatcher{match: func(*models.Mock) bool { return true }}
			},
			newStrictBody: func(_, _ string, _, _ []byte, _ []string, _, _ bool) StrictBodyMatcher {
				return &testStrictBodyMatcher{
					whole: func() bool { return false },
					jsonLeaf: func(_ []JSONPathStep, rec, live any) bool {
						rs, rok := rec.(string)
						ls, lok := live.(string)
						return rok && lok && rs == "RED_PW" && (ls == "pw_123" || ls == "bad_pw")
					},
				}
			},
		})

		rec := makeTestHTTPMock("m-body-comp", "POST", "http://api.example/v1/login",
			map[string]string{"Host": "api.example", "Content-Type": "application/json"},
			`{"user":"alice","password":"RED_PW"}`, nil, "body.password")
		rec.TestModeInfo.Lifetime, rec.TestModeInfo.Consume = models.LifetimeSession, models.ConsumeReuse

		// 1. Declared patternless body noise excuses unrecognized values in
		// strict mode and default strict-noise filtering.
		t.Setenv(provenswitch.Env, "1")
		nPatternless := h.newStrictNoise(nil, map[string][]string{"password": {}}, nil)
		otherLive := makeTestReq("POST", "http://api.example/v1/login",
			http.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}},
			`{"user":"alice","password":"unrecognized-val"}`)
		if diffs := strictDiff(context.Background(), otherLive, dest, rec, nPatternless); len(diffs) != 0 {
			t.Fatalf("declared patternless body noise + redaction mark failed strictDiff: %+v", diffs)
		}
		t.Setenv(provenswitch.Env, "")
		kept := h.filterStrictNoiseMatches([]*models.Mock{rec}, mocknoise.NewJSONBody(otherLive.body), map[string][]string{"password": {}})
		if len(kept) != 1 {
			t.Fatalf("declared patternless body noise + redaction mark dropped mock in filterStrictNoiseMatches: %v", mockNamesOf(kept))
		}

		// 2. Declared pattern-guarded body noise enforces the pattern in BOTH
		// strict mode and default mode (via PatternDrift / held) even when the
		// redaction hook returns true.
		bodyGuard := map[string][]string{"password": {`^pw_[0-9]+$`}}
		goodLive := makeTestReq("POST", "http://api.example/v1/login",
			http.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}},
			`{"user":"alice","password":"pw_123"}`)
		badLive := makeTestReq("POST", "http://api.example/v1/login",
			http.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}},
			`{"user":"alice","password":"bad_pw"}`)

		for _, mode := range []string{"1", ""} {
			t.Setenv(provenswitch.Env, mode)
			schemaStrict := mode == ""
			dbGood := &mockMemDb{mocks: []*models.Mock{rec.DeepCopy()}, updateUnFilteredReturn: true}
			if ok, _, _, err := h.match(context.Background(), goodLive, dbGood, nil, bodyGuard, nil, false, false, schemaStrict, true, false); err != nil || !ok {
				t.Fatalf("mode=%q declared pattern-guarded body noise rejected matching value: ok=%v err=%v", mode, ok, err)
			}
			dbBad := &mockMemDb{mocks: []*models.Mock{rec.DeepCopy()}, updateUnFilteredReturn: true}
			if ok, _, _, err := h.match(context.Background(), badLive, dbBad, nil, bodyGuard, nil, false, false, schemaStrict, true, false); err != nil || ok {
				t.Fatalf("mode=%q declared pattern-guarded body noise must reject value outside pattern even when hook matches: ok=%v err=%v", mode, ok, err)
			}
		}

		// 3. Learned body noise on the same marked field excuses same-type
		// drift, still rejects type changes, and never bypasses pattern guards.
		t.Setenv(provenswitch.Env, "1")
		learnedRec := rec.DeepCopy()
		learnedRec.Spec.ReqBodyNoise = map[string][]string{"body.password": {}}
		if diffs := strictDiff(context.Background(), otherLive, dest, learnedRec, strictNoise{}); len(diffs) != 0 {
			t.Fatalf("learned body noise + redaction mark failed strictDiff: %+v", diffs)
		}
		typeChangeLive := makeTestReq("POST", "http://api.example/v1/login",
			http.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}},
			`{"user":"alice","password":12345}`)
		if diffs := strictDiff(context.Background(), typeChangeLive, dest, learnedRec, strictNoise{}); len(diffs) == 0 {
			t.Fatal("learned body noise + redaction mark must still reject JSON type change")
		}
		nBodyGuard := h.newStrictNoise(nil, bodyGuard, nil)
		if diffs := strictDiff(context.Background(), badLive, dest, learnedRec, nBodyGuard); len(diffs) == 0 {
			t.Fatal("learned body noise + redaction mark must not bypass declared pattern guard")
		}
	})

	t.Run("query_param_declared_and_learned", func(t *testing.T) {
		withTestRedactionHooks(t, &testRedactionHooks{
			queryParam: func(_ url.Values, name, recVal, liveVal string, _ []string, _ bool) bool {
				return name == "token" && recVal == "RED_TOK" && liveVal == "live_secret_tok"
			},
		})

		rec := makeTestHTTPMock("m-q-comp", "GET", "http://api.example/v1/items?token=RED_TOK&page=1",
			map[string]string{"Host": "api.example"}, "", nil, "url.query.token")
		rec.TestModeInfo.Lifetime, rec.TestModeInfo.Consume = models.LifetimeSession, models.ConsumeReuse

		// 1. Declared URL noise composes with redaction marks in BOTH strict
		// and default modes: URL noise masks covered drift, hook matches
		// redacted live values not covered by URL noise, and values matching
		// neither are rejected.
		urlNoise := []string{`^(RED_TOK|dyn_[0-9]+)$`}
		noiseLive := makeTestReq("GET", "http://api.example/v1/items?token=dyn_42&page=1",
			http.Header{"Host": {"api.example"}}, "")
		hookLive := makeTestReq("GET", "http://api.example/v1/items?token=live_secret_tok&page=1",
			http.Header{"Host": {"api.example"}}, "")
		missLive := makeTestReq("GET", "http://api.example/v1/items?token=wrong_val&page=1",
			http.Header{"Host": {"api.example"}}, "")

		for _, mode := range []string{"1", ""} {
			t.Setenv(provenswitch.Env, mode)
			dbNoise := &mockMemDb{mocks: []*models.Mock{rec.DeepCopy()}, updateUnFilteredReturn: true}
			if ok, _, _, err := h.match(context.Background(), noiseLive, dbNoise, nil, nil, urlNoise, false, false, false, true, false); err != nil || !ok {
				t.Fatalf("mode=%q declared URL noise + redaction mark rejected URL-noise-covered value: ok=%v err=%v", mode, ok, err)
			}
			dbHook := &mockMemDb{mocks: []*models.Mock{rec.DeepCopy()}, updateUnFilteredReturn: true}
			if ok, _, _, err := h.match(context.Background(), hookLive, dbHook, nil, nil, urlNoise, false, false, false, true, false); err != nil || !ok {
				t.Fatalf("mode=%q declared URL noise + redaction mark rejected hook-matched value: ok=%v err=%v", mode, ok, err)
			}
			dbMiss := &mockMemDb{mocks: []*models.Mock{rec.DeepCopy()}, updateUnFilteredReturn: true}
			if ok, _, _, err := h.match(context.Background(), missLive, dbMiss, nil, nil, urlNoise, false, false, false, true, false); err != nil || ok {
				t.Fatalf("mode=%q declared URL noise + redaction mark wrongly accepted mismatched value: ok=%v err=%v", mode, ok, err)
			}
		}

		// 2. Learned query noise on the same marked query param excuses drift
		// in strict mode.
		t.Setenv(provenswitch.Env, "1")
		learnedRec := rec.DeepCopy()
		learnedRec.Spec.ReqBodyNoise = map[string][]string{"url.query.token": {}}
		if diffs := strictDiff(context.Background(), missLive, dest, learnedRec, strictNoise{}); len(diffs) != 0 {
			t.Fatalf("learned query noise + redaction mark failed strictDiff: %+v", diffs)
		}
	})
}

func TestHTTPRedactionHooks_AllowValRedactCollapsedVsExactMarks(t *testing.T) {
	// Collapsed container marks ("body", "url.rawquery") must pass
	// allowValRedact=false to NewStrictBodyMatcher, QueryParamMatches, and
	// QueryValuesMatch so hooks refuse nameless value redaction on unmarked
	// sibling fields, while exact field/query marks ("body.pin",
	// "url.query.pin", "rotating.url.query.pin") pass allowValRedact=true.
	var (
		gotStrictBody  [][2]bool
		gotQueryParam  []bool
		gotQueryValues []bool
	)
	withTestRedactionHooks(t, &testRedactionHooks{
		newStrictBody: func(_, _ string, _, _ []byte, _ []string, allowValRedact, allowWholeValRedact bool) StrictBodyMatcher {
			gotStrictBody = append(gotStrictBody, [2]bool{allowValRedact, allowWholeValRedact})
			return &testStrictBodyMatcher{
				whole:    func() bool { return false },
				jsonLeaf: func(_ []JSONPathStep, _, _ any) bool { return false },
			}
		},
		queryParam: func(_ url.Values, _, _, _ string, _ []string, allowValRedact bool) bool {
			gotQueryParam = append(gotQueryParam, allowValRedact)
			return true
		},
		queryValues: func(_ url.Values, _ string, _, _ []string, _ func(string) string, _ []string, allowValRedact bool) bool {
			gotQueryValues = append(gotQueryValues, allowValRedact)
			return true
		},
	})

	h := &HTTP{Logger: zap.NewNop()}
	dest := destination{host: "api.example"}

	// 1. NewStrictBodyMatcher:
	// - collapsed "body" => (false, false)
	// - collapsed "body" + "body.propagated" => (false, true)
	// - exact "body.pin" => (true, false)
	bodyCollapsed := makeTestHTTPMock("m-body-collapsed", "POST", "http://api.example/v1/verify",
		map[string]string{"Host": "api.example", "Content-Type": "application/json"},
		`{"pin":"RED_4821"}`, []string{"^RED_4821$"}, models.RedactedBody)
	bodyCollapsedProp := makeTestHTTPMock("m-body-collapsed-prop", "POST", "http://api.example/v1/verify",
		map[string]string{"Host": "api.example", "Content-Type": "text/plain"},
		"RED_4821", []string{"^RED_4821$"}, models.RedactedBody, models.RedactedBodyPropagated)
	bodyExact := makeTestHTTPMock("m-body-exact", "POST", "http://api.example/v1/verify",
		map[string]string{"Host": "api.example", "Content-Type": "application/json"},
		`{"pin":"RED_4821"}`, []string{"^RED_4821$"}, "body.pin")
	liveBody := makeTestReq("POST", "http://api.example/v1/verify",
		http.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}},
		`{"pin":"4821"}`)
	livePlain := makeTestReq("POST", "http://api.example/v1/verify",
		http.Header{"Host": {"api.example"}, "Content-Type": {"text/plain"}},
		"4821")

	t.Setenv(provenswitch.Env, "1")
	gotStrictBody = nil
	_ = strictDiff(context.Background(), liveBody, dest, bodyCollapsed, strictNoise{})
	if !slices.Equal(gotStrictBody, [][2]bool{{false, false}}) {
		t.Fatalf("NewStrictBodyMatcher with [body] got %v, want [[false false]]", gotStrictBody)
	}
	gotStrictBody = nil
	_ = strictDiff(context.Background(), livePlain, dest, bodyCollapsedProp, strictNoise{})
	if !slices.Equal(gotStrictBody, [][2]bool{{false, true}}) {
		t.Fatalf("NewStrictBodyMatcher with [body, body.propagated] got %v, want [[false true]]", gotStrictBody)
	}
	gotStrictBody = nil
	_ = strictDiff(context.Background(), liveBody, dest, bodyExact, strictNoise{})
	if !slices.Equal(gotStrictBody, [][2]bool{{true, false}}) {
		t.Fatalf("NewStrictBodyMatcher with [body.pin] got %v, want [[true false]]", gotStrictBody)
	}

	// 2. QueryParamMatches & QueryValuesMatch in both strict (strictDiff) and
	// lax (SchemaMatch) modes: collapsed "url.rawquery" => false, exact
	// "url.query.pin" / "rotating.url.query.pin" => true.
	queryCases := []struct {
		name  string
		marks []string
		want  bool
	}{
		{name: "collapsed_rawquery", marks: []string{models.RedactedURLRawQuery}, want: false},
		{name: "exact_query", marks: []string{"url.query.pin"}, want: true},
		{name: "rotating_exact_query", marks: []string{"rotating.url.query.pin"}, want: true},
	}

	liveSingle := makeTestReq("GET", "http://api.example/v1/verify?pin=4821",
		http.Header{"Host": {"api.example"}}, "")
	liveMulti := makeTestReq("GET", "http://api.example/v1/verify?pin=4821&pin=9310",
		http.Header{"Host": {"api.example"}}, "")

	for _, tc := range queryCases {
		t.Run(tc.name, func(t *testing.T) {
			recSingle := makeTestHTTPMock("m-q1-"+tc.name, "GET", "http://api.example/v1/verify?pin=RED_4821",
				map[string]string{"Host": "api.example"}, "", []string{"^RED_4821$"}, tc.marks...)
			recMulti := makeTestHTTPMock("m-q2-"+tc.name, "GET", "http://api.example/v1/verify?pin=RED_4821&pin=RED_9310",
				map[string]string{"Host": "api.example"}, "", []string{"^RED_4821$", "^RED_9310$"}, tc.marks...)

			// Strict mode (strictDiff)
			t.Setenv(provenswitch.Env, "1")
			gotQueryParam = nil
			_ = strictDiff(context.Background(), liveSingle, dest, recSingle, strictNoise{})
			if !slices.Equal(gotQueryParam, []bool{tc.want}) {
				t.Fatalf("strict QueryParamMatches marks=%v got allowValRedact=%v, want [%v]", tc.marks, gotQueryParam, tc.want)
			}
			gotQueryValues = nil
			_ = strictDiff(context.Background(), liveMulti, dest, recMulti, strictNoise{})
			if !slices.Equal(gotQueryValues, []bool{tc.want}) {
				t.Fatalf("strict QueryValuesMatch marks=%v got allowValRedact=%v, want [%v]", tc.marks, gotQueryValues, tc.want)
			}

			// Lax mode (SchemaMatch)
			t.Setenv(provenswitch.Env, "")
			gotQueryParam = nil
			if _, err := h.SchemaMatch(context.Background(), liveSingle, []*models.Mock{recSingle}, nil, nil, false); err != nil {
				t.Fatalf("lax SchemaMatch single: %v", err)
			}
			if !slices.Equal(gotQueryParam, []bool{tc.want}) {
				t.Fatalf("lax QueryParamMatches marks=%v got allowValRedact=%v, want [%v]", tc.marks, gotQueryParam, tc.want)
			}
			gotQueryValues = nil
			if _, err := h.SchemaMatch(context.Background(), liveMulti, []*models.Mock{recMulti}, nil, nil, false); err != nil {
				t.Fatalf("lax SchemaMatch multi: %v", err)
			}
			if !slices.Equal(gotQueryValues, []bool{tc.want}) {
				t.Fatalf("lax QueryValuesMatch marks=%v got allowValRedact=%v, want [%v]", tc.marks, gotQueryValues, tc.want)
			}
		})
	}
}
