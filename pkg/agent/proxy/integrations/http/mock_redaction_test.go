package http

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestHTTPPackageReadsMockRedactionsThroughHelper guards against adding direct
// Mock.Noise reads outside mock_redaction.go so every consumer handles both
// legacy Mock.Noise patterns and explicit Mock.Redacted positions uniformly.
func TestHTTPPackageReadsMockRedactionsThroughHelper(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	fset := token.NewFileSet()
	isLearnLeafNoise := func(file string, x ast.Expr) bool {
		if file != "learn.go" && file != "background_mark.go" {
			return false
		}
		switch v := x.(type) {
		case *ast.Ident:
			return v.Name == "l" || v.Name == "rl" || v.Name == "r" || v.Name == "ref"
		case *ast.SelectorExpr:
			return v.Sel.Name == "Recorded"
		}
		return false
	}

	var violations []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if name == "mock_redaction.go" {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(".", name), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Noise" {
				return true
			}
			if isLearnLeafNoise(name, sel.X) {
				return true
			}
			pos := fset.Position(sel.Pos())
			violations = append(violations, pos.String())
			return true
		})
	}
	if len(violations) > 0 {
		t.Fatalf("direct .Noise read outside mock_redaction.go (use mockRedactedExactValues / mockRedactedNoiseChecker / mockLegacyNoise / renderMock): %s", strings.Join(violations, ", "))
	}
}

func TestMockRedactedHelpers_ZeroAllocUnmarked(t *testing.T) {
	if raceOn {
		t.Skip("allocation counts are not stable under -race")
	}
	plain := makeTestHTTPMock("plain", "POST", "http://api.example/v1/items?page=1",
		map[string]string{"Host": "api.example", "Content-Type": "application/json"},
		`{"id":42,"name":"widget"}`, nil)

	allocs := testing.AllocsPerRun(100, func() {
		if mockHasRedactedValues(plain) {
			t.Fatal("unmarked mock must report mockHasRedactedValues=false")
		}
		if mockLegacyNoise(plain) != nil {
			t.Fatal("unmarked mock must return nil legacy noise")
		}
		if mockLegacyNoiseChecker(plain) != nil {
			t.Fatal("unmarked mock must return nil legacy noise checker")
		}
		if mockRedactedExactValues(plain) != nil {
			t.Fatal("unmarked mock must return nil redacted exact values")
		}
		if mockRedactedNoiseChecker(plain) != nil {
			t.Fatal("unmarked mock must return nil redacted noise checker")
		}
		if mockMarksLeaf(plain, "body.id", "body.id") {
			t.Fatal("unmarked mock must report mockMarksLeaf=false")
		}
	})
	if allocs != 0 {
		t.Fatalf("unmarked mock helpers allocated %v times per run, want 0", allocs)
	}
}

func TestMissReportMasksExplicitlyMarkedPositions(t *testing.T) {
	rec := makeTestHTTPMock("m-marked", "POST", "http://api.example/v1/verify?otp=426370&page=1",
		map[string]string{
			"Host":         "api.example",
			"Content-Type": "application/json",
			"X-Otp":        "426370",
		},
		`{"user":"alice","otp":"426370","items":[{"pin":"1111"}]}`,
		nil,
		"header.x-otp",
		"url.query.otp",
		"body.otp",
		"body.items[].pin",
	)
	other := makeTestHTTPMock("m-plain", "POST", "http://api.example/v1/verify?otp=000000&page=1",
		map[string]string{"Host": "api.example", "Content-Type": "application/json"},
		`{"user":"bob","otp":"000000","items":[{"pin":"2222"}]}`, nil)

	liveSecretOTP := "735102"
	liveSecretPin := "9264"
	liveBody := []byte(`{"user":"alice","otp":"735102","items":[{"pin":"9264"}]}`)
	liveReq := &http.Request{
		Method: "POST",
		URL:    &url.URL{Scheme: "http", Host: "api.example", Path: "/v1/verify", RawQuery: "otp=735102&page=1"},
		Header: http.Header{
			"Content-Type": {"application/json"},
			"X-Otp":        {liveSecretOTP},
		},
	}

	// poolPlaces must pick up marks from every mock in the pool even when
	// closest is an unmarked recording.
	places := poolPlaces(other, []*models.Mock{other, rec}, liveReq.URL.EscapedPath())
	diffs := []models.MockFieldDiff{
		{Path: "header.x-otp", Kind: models.DiffKindValueChanged, Expected: "426370", Actual: liveSecretOTP},
		{Path: "query.otp", Kind: models.DiffKindValueChanged, Expected: "426370", Actual: liveSecretOTP},
		{Path: "body.otp", Kind: models.DiffKindValueChanged, Expected: "426370", Actual: liveSecretOTP},
		{Path: "body.items[].pin", Kind: models.DiffKindValueChanged, Expected: "1111", Actual: liveSecretPin},
	}
	redactFieldDiffs(diffs, places, liveReq.URL.EscapedPath())
	for _, d := range diffs {
		if strings.Contains(d.Actual, liveSecretOTP) || strings.Contains(d.Actual, liveSecretPin) {
			t.Fatalf("diff %s leaked live secret: %+v", d.Path, d)
		}
		if d.Actual != valueRedacted || d.Expected != valueRedacted {
			t.Fatalf("diff %s = (%q -> %q), want redacted on both sides", d.Path, d.Expected, d.Actual)
		}
	}

	liveRendered := renderLiveRequest(liveReq, liveBody, places)
	if strings.Contains(liveRendered, liveSecretOTP) || strings.Contains(liveRendered, liveSecretPin) {
		t.Fatalf("rendered live request leaked secret:\n%s", liveRendered)
	}
	mockRendered := renderMock(rec)
	if strings.Contains(mockRendered, "426370") || strings.Contains(mockRendered, "1111") {
		t.Fatalf("rendered mock request leaked placeholder at marked place:\n%s", mockRendered)
	}

	// Propagated body mark masks the whole body in miss reports.
	prop := makeTestHTTPMock("m-prop", "POST", "http://api.example/v1/echo",
		map[string]string{"Host": "api.example", "Content-Type": "application/json"},
		`{"note":"426370"}`, nil, models.RedactedBodyPropagated)
	propPlaces := placesOf(prop)
	if !propPlaces.body {
		t.Fatal("body.propagated must mask whole body in redactedPlaces")
	}
	// Redacted URL path and raw query mask URL whole in miss reports.
	pathMarked := makeTestHTTPMock("m-path", "GET", "http://api.example/v1/tok/426370",
		map[string]string{"Host": "api.example"}, "", nil, models.RedactedURLPath)
	if !placesOf(pathMarked).urlUnread {
		t.Fatal("url.path must set urlUnread in redactedPlaces")
	}
}

func TestSchemaNoiseAndLearnerHonorExplicitRedactionMarks(t *testing.T) {
	// 1. JSON body with marked password + drifting ts: detection learns ONLY ts
	// (never password), and strict replay serves the call with a new ts.
	jsonMock := makeTestHTTPMock("m-json", "POST", "http://api.example/v1/login",
		map[string]string{"Host": "api.example", "Content-Type": "application/json"},
		`{"user":"al","password":"OBF_PASSWORD_1","ts":"2026-12-04T10:00:00Z"}`,
		nil, "body.password")
	liveJSON := []byte(`{"user":"al","password":"LIVE_PASSWORD_1","ts":"2026-12-05T11:00:00Z"}`)

	eng := mocknoise.New(httpNoiseAdapter{}, true, true)
	detected, ok := eng.Detect(jsonMock, liveJSON, nil)
	if !ok {
		t.Fatal("Detect returned ok=false on JSON body")
	}
	if _, learnedSecret := detected["body.password"]; learnedSecret {
		t.Fatalf("Detect wrongly learned redacted secret body.password: %v", detected)
	}
	if _, learnedTS := detected["body.ts"]; !learnedTS {
		t.Fatalf("Detect missed drifting body.ts: %v", detected)
	}

	// With ts configured as user body noise (or learned onto the mock), strict
	// filtering must accept the call carrying the live password.
	h := &HTTP{Logger: zap.NewNop()}
	strictLive := mocknoise.NewJSONBody(liveJSON)
	kept := h.filterStrictNoiseMatches([]*models.Mock{jsonMock}, strictLive, map[string][]string{"ts": {}})
	if len(kept) != 1 || kept[0].Name != "m-json" {
		t.Fatalf("filterStrictNoiseMatches dropped marked JSON mock: got %v", mockNamesOf(kept))
	}

	// 2. Form body with marked password + drifting nonce: detection learns ONLY
	// body.nonce (never body.password).
	formMock := makeTestHTTPMock("m-form", "POST", "http://api.example/oauth/token",
		map[string]string{"Host": "api.example", "Content-Type": "application/x-www-form-urlencoded"},
		"grant_type=password&nonce=a1b2&password=OBF_FORM_PW",
		nil, "body.form.password")
	liveForm := []byte("grant_type=password&nonce=z9y8&password=LIVE_FORM_PW")
	formDetected, ok := eng.Detect(formMock, liveForm, nil)
	if !ok {
		t.Fatal("Detect returned ok=false on form body")
	}
	if _, learnedSecret := formDetected["body.password"]; learnedSecret {
		t.Fatalf("Detect wrongly learned redacted form secret body.password: %v", formDetected)
	}
	if _, learnedNonce := formDetected["body.nonce"]; !learnedNonce {
		t.Fatalf("Detect missed drifting form field body.nonce: %v", formDetected)
	}

	// 3. Learner's httpKnown excuses marked body, header, and query leaves and
	// refuses to declare them for variable/echo extraction, while still flagging
	// unmarked drifting fields.
	learnMock := makeTestHTTPMock("m-learn", "POST", "http://api.example/v1/pay?access_token=OBF_QT&req_id=1",
		map[string]string{
			"Host":         "api.example",
			"Content-Type": "application/json",
			"X-Api-Key":    "OBF_KEY",
		},
		`{"password":"OBF_PW","request_id":"req-1"}`,
		nil,
		"body.password",
		"header.x-api-key",
		"url.query.access_token",
	)
	known := (learnNoise{}).known(learnMock).(httpKnown)

	for _, tc := range []struct {
		path, recVal, liveVal string
		wantExcused           bool
	}{
		{"body.password", "OBF_PW", "LIVE_PW", true},
		{"header.x-api-key", "OBF_KEY", "LIVE_KEY", true},
		{"url.query.access_token", "OBF_QT", "LIVE_QT", true},
		{"body.request_id", "req-1", "req-2", false},
	} {
		recLeaf := learn.Leaf{Path: tc.path, Noise: tc.path, Type: learn.String, Value: tc.recVal}
		liveLeaf := learn.Leaf{Path: tc.path, Noise: tc.path, Type: learn.String, Value: tc.liveVal}
		excused, _ := known.ExcusedPair(recLeaf, liveLeaf, true, true)
		if excused != tc.wantExcused {
			t.Errorf("ExcusedPair(%s) = %v, want %v", tc.path, excused, tc.wantExcused)
		}
		if tc.wantExcused && known.Declares(recLeaf) {
			t.Errorf("Declares(%s) = true on redacted leaf, want false", tc.path)
		}
	}
}

func TestMockRedactedNoiseChecker_LargeWholeBodyNoRegexpOrExpansion(t *testing.T) {
	bigBody := "token=" + strings.Repeat("a", 8<<20) + "&sig=tail"
	textMock := makeTestHTTPMock("m-big-text", "POST", "http://api.example/v1/upload",
		map[string]string{
			"Host":         "api.example",
			"Content-Type": "text/plain",
		},
		bigBody,
		nil,
		models.RedactedBody,
	)

	compilesBefore := util.NoiseCompiles()
	unanchoredBefore := util.UnanchoredCompiles()

	exact := mockRedactedExactValues(textMock)
	if len(exact) != 1 || exact[0] != bigBody {
		t.Fatalf("mockRedactedExactValues returned %d entries, want only the whole body", len(exact))
	}

	nc := mockRedactedNoiseChecker(textMock)
	if nc == nil {
		t.Fatal("mockRedactedNoiseChecker returned nil for whole-body-marked mock")
	}
	if !nc.IsNoisy(bigBody) {
		t.Fatal("IsNoisy failed to match 8 MiB recorded body")
	}
	if nc.IsNoisy("different-body") {
		t.Fatal("IsNoisy matched non-matching body")
	}
	if !nc.IsNoisyWithin("prefix " + bigBody + " suffix") {
		t.Fatal("IsNoisyWithin failed to match 8 MiB recorded body substring")
	}
	if nc.IsNoisyWithin("unrelated") {
		t.Fatal("IsNoisyWithin matched unrelated text")
	}

	// Large application/x-www-form-urlencoded whole-body-marked mocks must also
	// skip per-segment url.QueryEscape expansion because the whole body is
	// already in exact.
	bigForm := "token=" + strings.Repeat("b", 128<<10) + "&other=1"
	formMock := makeTestHTTPMock("m-big-form", "POST", "http://api.example/v1/form",
		map[string]string{
			"Host":         "api.example",
			"Content-Type": "application/x-www-form-urlencoded",
		},
		bigForm,
		nil,
		models.RedactedBody,
	)
	formExact := mockRedactedExactValues(formMock)
	if len(formExact) != 1 || formExact[0] != bigForm {
		t.Fatalf("mockRedactedExactValues on large whole-body form returned %d entries, want 1", len(formExact))
	}
	formNC := mockRedactedNoiseChecker(formMock)
	if formNC == nil || !formNC.IsNoisy(bigForm) || formNC.IsNoisy("other") {
		t.Fatal("form NoiseChecker failed exact whole-body matching")
	}

	if got := util.NoiseCompiles() - compilesBefore; got != 0 {
		t.Fatalf("expected 0 regex compiles for whole-body-marked mocks, got %d", got)
	}
	if got := util.UnanchoredCompiles() - unanchoredBefore; got != 0 {
		t.Fatalf("expected 0 unanchored regex compiles for whole-body-marked mocks, got %d", got)
	}
}

func TestMockRedactedExactValues_WholeBodyDoesNotExcuseSiblings(t *testing.T) {
	cases := []struct {
		name string
		ct   string
		body string
	}{
		{
			name: "json_collapsed_small",
			ct:   "application/json",
			body: `{"order":"8861","password":"OBF_PASSWORD"}`,
		},
		{
			name: "form_ct_json_collapsed_small",
			ct:   "application/x-www-form-urlencoded",
			body: `{"order":"8861","password":"OBF_PASSWORD"}`,
		},
		{
			name: "form_collapsed_small",
			ct:   "application/x-www-form-urlencoded",
			body: "order=8861&password=OBF_PASSWORD",
		},
		{
			name: "text_plain_form_like_collapsed",
			ct:   "text/plain",
			body: "order=8861&password=OBF_PASSWORD",
		},
		{
			name: "no_ct_form_like_collapsed",
			ct:   "",
			body: "order=8861&password=OBF_PASSWORD",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hdrs := map[string]string{"Host": "api.example"}
			if tc.ct != "" {
				hdrs["Content-Type"] = tc.ct
			}
			m := makeTestHTTPMock("m-"+tc.name, "POST", "http://api.example/v1/o", hdrs, tc.body, nil, models.RedactedBody)
			exact := mockRedactedExactValues(m)
			if len(exact) != 1 || exact[0] != tc.body {
				t.Fatalf("whole-body collapsed mock emitted %v, want only [%q]", exact, tc.body)
			}
			nc := mockRedactedNoiseChecker(m)
			if nc == nil || !nc.IsNoisy(tc.body) {
				t.Fatal("whole-body NoiseChecker failed to match full body")
			}
			if nc.IsNoisy("8861") || nc.IsNoisy("order=8861") || nc.IsNoisy("OBF_PASSWORD") {
				t.Fatalf("whole-body NoiseChecker must not excuse individual leaves (8861=%v, order=8861=%v, pw=%v)",
					nc.IsNoisy("8861"), nc.IsNoisy("order=8861"), nc.IsNoisy("OBF_PASSWORD"))
			}
		})
	}

	// Non-collapsed explicit form mark on text/plain or empty Content-Type still
	// extracts ONLY the explicitly marked form key via looksLikeFormEncoded.
	for _, ct := range []string{"text/plain", ""} {
		hdrs := map[string]string{"Host": "api.example"}
		if ct != "" {
			hdrs["Content-Type"] = ct
		}
		m := makeTestHTTPMock("m-explicit-form", "POST", "http://api.example/v1/o", hdrs,
			"order=8861&password=OBF_PASSWORD", nil, models.RedactedBodyFormPrefix+"password")
		nc := mockRedactedNoiseChecker(m)
		if nc == nil {
			t.Fatalf("ct=%q: expected non-nil NoiseChecker", ct)
		}
		if !nc.IsNoisy("OBF_PASSWORD") || !nc.IsNoisy("password=OBF_PASSWORD") {
			t.Fatalf("ct=%q: explicitly marked form key was not included in exact noise", ct)
		}
		if nc.IsNoisy("8861") || nc.IsNoisy("order=8861") {
			t.Fatalf("ct=%q: unmarked sibling 'order' must not be excused", ct)
		}
	}
}

type stubWholeBodyExtractorHooks struct {
	testRedactionHooks
	extract func(mock *models.Mock, ct, recBody, liveBody string) ([]string, bool)
}

func (s *stubWholeBodyExtractorHooks) WholeBodyRedactedExactValues(mock *models.Mock, ct, recBody, liveBody string) ([]string, bool) {
	if s.extract == nil {
		return nil, false
	}
	return s.extract(mock, ct, recBody, liveBody)
}

func TestWholeBodyRedactedLeafExtractor_PerLeafExcusalAndUndecodableRefusal(t *testing.T) {
	SetHTTPRedactionHooks(&stubWholeBodyExtractorHooks{
		extract: func(_ *models.Mock, ct, recBody, _ string) ([]string, bool) {
			if strings.HasPrefix(strings.TrimSpace(recBody), "{") {
				doc, err := decodeJSONNumbers(recBody)
				if err != nil {
					return nil, false
				}
				if m, ok := doc.(map[string]interface{}); ok {
					if pw, ok := m["password"].(string); ok {
						return []string{pw}, true
					}
				}
				return nil, true
			}
			if looksLikeFormEncoded(recBody) {
				var out []string
				for _, seg := range strings.Split(recBody, "&") {
					if strings.HasPrefix(seg, "password=") || seg == "tag=OBF_TAG_SECRET" {
						out = append(out, seg)
						if _, v, ok := strings.Cut(seg, "="); ok {
							out = append(out, v)
						}
					}
				}
				return out, true
			}
			return nil, false
		},
	})
	t.Cleanup(func() { SetHTTPRedactionHooks(nil) })

	h := &HTTP{Logger: zap.NewNop()}

	// 1. Collapsed JSON with rotating passwords selects each order uniquely in
	// lax per-leaf matching while ExactBodyMatch remains strict (rejects swapped
	// secrets).
	jsonMocks := make([]*models.Mock, 0, 10)
	for i := 0; i < 10; i++ {
		id := strconv.Itoa(2000 + i)
		body := `{"order":"` + id + `","password":"OBF_PW_` + id + `"}`
		jsonMocks = append(jsonMocks, makeTestHTTPMock("m"+id, "POST", "http://api.example/v1/o",
			map[string]string{"Host": "api.example", "Content-Type": "application/json"},
			body, nil, models.RedactedBody))
	}
	for i := 0; i < 10; i++ {
		id := strconv.Itoa(2000 + i)
		live := []byte(`{"order":"` + id + `","password":"ROT_NEW_` + id + `"}`)
		if exactOK, _ := h.ExactBodyMatch(live, jsonMocks); exactOK {
			t.Fatalf("ExactBodyMatch must not match swapped password for order %s", id)
		}
		ok, got := h.matchMarkedRedactedLeaves(live, jsonMocks)
		if !ok || got == nil || got.Name != "m"+id {
			t.Fatalf("collapsed JSON rotating call %s: got (%v, %v), want (true, m%s)", id, ok, got, id)
		}
	}
	if ok, got := h.matchMarkedRedactedLeaves([]byte(`{"order":"9999","password":"ROT_NEW"}`), jsonMocks); ok {
		t.Fatalf("collapsed JSON unrecorded order matched %v, want false", got.Name)
	}

	// 2. Collapsed form AND explicit text/plain form select each order uniquely.
	for _, tc := range []struct {
		name string
		ct   string
		mark string
	}{
		{"collapsed_form", "application/x-www-form-urlencoded", models.RedactedBody},
		{"explicit_text_form", "text/plain", models.RedactedBodyFormPrefix + "password"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			formMocks := make([]*models.Mock, 0, 10)
			for i := 0; i < 10; i++ {
				id := strconv.Itoa(2000 + i)
				body := "order=" + id + "&password=OBF_PW_" + id + "&pad=xxxx"
				formMocks = append(formMocks, makeTestHTTPMock("m"+id, "POST", "http://api.example/v1/o",
					map[string]string{"Host": "api.example", "Content-Type": tc.ct},
					body, nil, tc.mark))
			}
			for i := 0; i < 10; i++ {
				id := strconv.Itoa(2000 + i)
				live := []byte("order=" + id + "&password=ROT_NEW_" + id + "&pad=xxxx")
				if exactOK, _ := h.ExactBodyMatch(live, formMocks); exactOK {
					t.Fatalf("%s ExactBodyMatch must not match swapped password for order %s", tc.name, id)
				}
				ok, got := h.matchMarkedRedactedLeaves(live, formMocks)
				if !ok || got == nil || got.Name != "m"+id {
					t.Fatalf("%s rotating call %s: got (%v, %v), want (true, m%s)", tc.name, id, ok, got, id)
				}
			}
			if ok, got := h.matchMarkedRedactedLeaves([]byte("order=9999&password=ROT_NEW&pad=xxxx"), formMocks); ok {
				t.Fatalf("%s unrecorded order matched %v, want false", tc.name, got.Name)
			}
		})
	}

	// 3. Undecodable opaque collapsed whole-body mocks refuse rather than answer another order.
	opaqueMocks := []*models.Mock{
		makeTestHTTPMock("m-xml-1", "POST", "http://api.example/v1/o",
			map[string]string{"Host": "api.example", "Content-Type": "application/xml"},
			"<req><order>1001</order><password>OBF_1</password></req>", nil, models.RedactedBody),
		makeTestHTTPMock("m-xml-2", "POST", "http://api.example/v1/o",
			map[string]string{"Host": "api.example", "Content-Type": "application/xml"},
			"<req><order>1002</order><password>OBF_2</password></req>", nil, models.RedactedBody),
	}
	if ok, got := h.matchMarkedRedactedLeaves([]byte("<req><order>1002</order><password>SWAPPED</password></req>"), opaqueMocks); ok {
		t.Fatalf("undecodable collapsed whole-body mocks matched %v, want false", got.Name)
	}

	// 4. Precision-preserving >2^53 int64 order IDs never collapse under float64.
	int64Mocks := []*models.Mock{
		makeTestHTTPMock("m9007199254740992", "POST", "http://api.example/v1/o",
			map[string]string{"Host": "api.example", "Content-Type": "application/json"},
			`{"order":9007199254740992,"password":"OBF_PW_1"}`, nil, models.RedactedBody),
		makeTestHTTPMock("m9007199254740900", "POST", "http://api.example/v1/o",
			map[string]string{"Host": "api.example", "Content-Type": "application/json"},
			`{"order":9007199254740900,"password":"OBF_PW_2"}`, nil, models.RedactedBody),
	}
	if ok, got := h.matchMarkedRedactedLeaves([]byte(`{"order":9007199254740993,"password":"SWAPPED"}`), int64Mocks); ok {
		t.Fatalf("unrecorded >2^53 int64 order matched %v, want false", got.Name)
	}
	if ok, got := h.matchMarkedRedactedLeaves([]byte(`{"order":9007199254740992,"password":"SWAPPED"}`), int64Mocks); !ok || got == nil || got.Name != "m9007199254740992" {
		t.Fatalf("recorded >2^53 int64 order got (%v, %v), want (true, m9007199254740992)", ok, got)
	}

	// 5. Duplicate-discriminator ambiguity must refuse (matchCount > 1 returns false).
	dupFormMocks := []*models.Mock{
		makeTestHTTPMock("m-dup-1", "POST", "http://api.example/v1/o",
			map[string]string{"Host": "api.example", "Content-Type": "text/plain"},
			"order=5001&password=OBF_PW_A", nil, models.RedactedBodyFormPrefix+"password"),
		makeTestHTTPMock("m-dup-2", "POST", "http://api.example/v1/o",
			map[string]string{"Host": "api.example", "Content-Type": "text/plain"},
			"order=5001&password=OBF_PW_B", nil, models.RedactedBodyFormPrefix+"password"),
	}
	if ok, got := h.matchMarkedRedactedLeaves([]byte("order=5001&password=SWAPPED"), dupFormMocks); ok {
		t.Fatalf("ambiguous duplicate-order form mocks matched %v, want false", got.Name)
	}

	// 6. Mixed literal + redacted values under the same repeated form key.
	mixedFormMocks := []*models.Mock{
		makeTestHTTPMock("m-tag-public", "POST", "http://api.example/v1/o",
			map[string]string{"Host": "api.example", "Content-Type": "application/x-www-form-urlencoded"},
			"tag=public&tag=OBF_TAG_SECRET", nil, models.RedactedBody),
		makeTestHTTPMock("m-tag-private", "POST", "http://api.example/v1/o",
			map[string]string{"Host": "api.example", "Content-Type": "application/x-www-form-urlencoded"},
			"tag=private&tag=OBF_TAG_SECRET", nil, models.RedactedBody),
	}
	if ok, got := h.matchMarkedRedactedLeaves([]byte("tag=public&tag=NEW_SECRET"), mixedFormMocks); !ok || got == nil || got.Name != "m-tag-public" {
		t.Fatalf("mixed repeated form key got (%v, %v), want (true, m-tag-public)", ok, got)
	}
	if ok, got := h.matchMarkedRedactedLeaves([]byte("tag=other&tag=NEW_SECRET"), mixedFormMocks); ok {
		t.Fatalf("mismatched mixed repeated form key matched %v, want false", got.Name)
	}
}
