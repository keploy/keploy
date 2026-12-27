package http

import (
	"context"
	nethttp "net/http"
	"net/url"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type stubAbsentNamesMemDb struct {
	integrations.MockMemDb
	excusedNames map[string]bool
	rule1Excused map[string]bool
	rule1Refused map[string]bool
	bgRecs       []models.BackgroundRecording
	recorded     []models.ExcusedAbsentHeader
}

func (s *stubAbsentNamesMemDb) GetPerTestMocksInWindow() ([]*models.Mock, error) { return nil, nil }
func (s *stubAbsentNamesMemDb) GetSessionMocks() ([]*models.Mock, error)         { return nil, nil }
func (s *stubAbsentNamesMemDb) IsTestWindowActive() bool                         { return false }

func (s *stubAbsentNamesMemDb) BackgroundRecordings(kind models.Kind) []models.BackgroundRecording {
	if kind != models.HTTP {
		return nil
	}
	return s.bgRecs
}

func (s *stubAbsentNamesMemDb) AbsentOK(*models.Mock) func(key, recVal string) bool {
	if len(s.rule1Excused) == 0 {
		return nil
	}
	return func(key, _ string) bool {
		return s.rule1Excused[key]
	}
}
func (s *stubAbsentNamesMemDb) RecordServedAbsentExcused(*models.Mock, []string) {}

func (s *stubAbsentNamesMemDb) AbsentVerdict(*models.Mock) func(key, recVal string) integrations.AbsentHeaderVerdict {
	if len(s.rule1Refused) == 0 && len(s.rule1Excused) == 0 {
		return nil
	}
	return func(key, _ string) integrations.AbsentHeaderVerdict {
		if s.rule1Refused[key] {
			return integrations.AbsentVerdictRefused
		}
		if s.rule1Excused[key] {
			return integrations.AbsentVerdictExcused
		}
		return integrations.AbsentVerdictNotGoverned
	}
}

func (s *stubAbsentNamesMemDb) HasAbsentNames() bool {
	return len(s.excusedNames) > 0
}

func (s *stubAbsentNamesMemDb) AbsentNameOK(key string) bool {
	return s.excusedNames[key]
}

func (s *stubAbsentNamesMemDb) RecordExcusedAbsentHeaderNames(_ *models.Mock, exc []models.ExcusedAbsentHeader) {
	s.recorded = append(s.recorded, exc...)
}

func TestNewRequestNoise_RequestHeaderBucketNeverMergesIntoHeaderNoise(t *testing.T) {
	t.Cleanup(func() { models.RegisterAbsentHeaderNamePolicy(nil) })
	models.RegisterAbsentHeaderNamePolicy(func(name string, _ []string) bool {
		return name != "x-access-key"
	})
	opts := models.OutgoingOptions{
		DisableAutoHeaderNoise: true,
		NoiseConfig: map[string]map[string][]string{
			"header":        {"X-Resp-Or-Req": {}},
			"requestheader": {"X-Apm-Span": {}, "X-Host-Only@api.local:8080": {}, "X-Access-Key": {}},
		},
	}
	noise := NewRequestNoise(zap.NewNop(), opts)
	if _, merged := noise.Header["x-apm-span"]; merged {
		t.Fatal("requestheader entry leaked into RequestNoise.Header")
	}
	if _, merged := noise.Header["x-host-only@api.local:8080"]; merged {
		t.Fatal("scoped requestheader entry leaked into RequestNoise.Header")
	}
	if _, ok := noise.AbsentNames["x-apm-span"]; !ok {
		t.Fatalf("AbsentNames missing x-apm-span: %+v", noise.AbsentNames)
	}
	if noise.ExcusesAbsentHeader("x-access-key", "api.local:8080") {
		t.Fatal("ExcusesAbsentHeader must refuse policy-denied X-Access-Key")
	}
	if !noise.ExcusesAbsentHeader("x-host-only", "api.local:8080") {
		t.Fatal("ExcusesAbsentHeader failed for matching host:port")
	}
	if noise.ExcusesAbsentHeader("x-host-only", "other.local:8080") {
		t.Fatal("ExcusesAbsentHeader matched wrong host")
	}
}

func TestAnsweredOnlyForwardsAbsentNamesAndVerdictReadOnly(t *testing.T) {
	base := &stubAbsentNamesMemDb{
		excusedNames: map[string]bool{"x-vendor-span": true},
		rule1Refused: map[string]bool{"x-prop": true},
	}
	ao := answeredOnly{MockMemDb: base}
	mk := &models.Mock{Name: "m1"}

	if fn := integrations.AbsentNamesFor(ao); fn == nil || !fn("x-vendor-span") || fn("x-other") {
		t.Fatal("answeredOnly did not forward AbsentNameOK")
	}
	if vf := integrations.AbsentVerdictFor(ao, mk); vf == nil || vf("x-prop", "v") != integrations.AbsentVerdictRefused {
		t.Fatal("answeredOnly did not forward AbsentVerdict")
	}
	// Record must be a no-op so dry matching never mutates base state.
	integrations.RecordExcusedAbsentHeaderNames(ao, mk, []models.ExcusedAbsentHeader{{Name: "x-vendor-span", Source: models.ExcusedAbsentHeaderSourceList, Host: "api.local"}})
	if len(base.recorded) != 0 {
		t.Fatalf("answeredOnly RecordExcusedAbsentHeaderNames mutated base store: %+v", base.recorded)
	}
}

func TestClosestMockDiffDropsExcusedAbsentHeaderNames(t *testing.T) {
	t.Cleanup(func() { models.RegisterAbsentHeaderNamePolicy(nil) })
	models.RegisterAbsentHeaderNamePolicy(func(name string, _ []string) bool {
		return name == "x-bucket-name" || name == "x-r1-refused"
	})
	h := &HTTP{Logger: zap.NewNop()}
	mk := &models.Mock{
		Name: "m-closest",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: "POST",
				URL:    "http://api.local/v1/items",
				Header: map[string]string{
					"Host":          "api.local",
					"X-List-Name":   "v1",
					"X-Bucket-Name": "v2",
					"X-R1-Refused":  "v3",
					"X-Real-Miss":   "v4",
				},
				Body: `{"a":1}`,
			},
		},
	}
	db := &stubAbsentNamesMemDb{
		excusedNames: map[string]bool{"x-list-name": true, "x-r1-refused": true},
		rule1Refused: map[string]bool{"x-r1-refused": true},
	}
	bucket := models.ParseRequestHeaderNoise(map[string]map[string][]string{
		"requestheader": {"x-bucket-name@api.local": {}, "x-r1-refused": {}},
	})
	ctx := withAbsentHeaderBucket(context.Background(), bucket)
	u, _ := url.Parse("http://api.local/v1/items")
	req := &nethttp.Request{
		Method: "POST",
		Host:   "api.local",
		URL:    u,
		Header: nethttp.Header{"Host": {"api.local"}},
	}

	report := h.buildHTTPMismatchReport(ctx, req, []byte(`{"a":1}`), db, []*models.Mock{mk}, nil, nil, &matchDiag{phase: models.MatchPhaseSchema, candidates: 1, pool: []*models.Mock{mk}})
	if report == nil {
		t.Fatal("expected non-nil mismatch report")
	}
	paths := make(map[string]bool, len(report.FieldDiffs))
	for _, d := range report.FieldDiffs {
		paths[d.Path] = true
	}
	if paths["header.X-List-Name"] {
		t.Errorf("closest diff should drop per-test excused header X-List-Name: %+v", report.FieldDiffs)
	}
	if paths["header.X-Bucket-Name"] {
		t.Errorf("closest diff should drop bucket-excused header X-Bucket-Name: %+v", report.FieldDiffs)
	}
	if !paths["header.X-R1-Refused"] {
		t.Errorf("closest diff must KEEP Rule-1-refused header X-R1-Refused: %+v", report.FieldDiffs)
	}
	if !paths["header.X-Real-Miss"] {
		t.Errorf("closest diff must KEEP non-excused header X-Real-Miss: %+v", report.FieldDiffs)
	}
}

// TestBackgroundCall_DoesNotExcuseOpenTestAbsentVerdictOrNames verifies that
// backgroundCall clears n.absentVerdict and n.absentNames alongside n.absent so
// neither Rule 1 open-test verdicts nor per-test ExcusedAbsentHeaderNames leak
// into HTTP/1 background-miss classification.
func TestBackgroundCall_DoesNotExcuseOpenTestAbsentVerdictOrNames(t *testing.T) {
	h := &HTTP{Logger: zap.NewNop()}
	u, _ := url.Parse("http://worker.local/v1/heartbeat")
	liveInput := &req{
		method: "POST",
		url:    u,
		header: nethttp.Header{"Host": {"worker.local"}},
		body:   []byte(`{"ok":true}`),
	}

	makeBgMock := func(hdrKey, hdrVal string) *models.Mock {
		return &models.Mock{
			Name: "worker:bg-1",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: "POST",
					URL:    "http://worker.local/v1/heartbeat",
					Header: map[string]string{
						"Host": "worker.local",
						hdrKey: hdrVal,
					},
					Body: `{"ok":true}`,
				},
			},
		}
	}

	t.Run("rule1_propagated_not_excused_via_absentVerdict", func(t *testing.T) {
		bgMock := makeBgMock("X-Propagated-Trace", "trace-1")
		db := &stubAbsentNamesMemDb{
			rule1Excused: map[string]bool{"x-propagated-trace": true},
			bgRecs:       []models.BackgroundRecording{{Mock: bgMock}},
		}
		ok, _, _ := h.backgroundCall(context.Background(), liveInput, db, db, integrations.CallRound{}, false, nil, nil, nil)
		if ok {
			t.Fatal("backgroundCall returned ok=true; n.absentVerdict leaked open-test Rule 1 excusal into background miss classification")
		}
	})

	t.Run("per_test_excused_names_not_excused_via_absentNames", func(t *testing.T) {
		bgMock := makeBgMock("X-Vendor-Span", "span-1")
		db := &stubAbsentNamesMemDb{
			excusedNames: map[string]bool{"x-vendor-span": true},
			bgRecs:       []models.BackgroundRecording{{Mock: bgMock}},
		}
		ok, _, _ := h.backgroundCall(context.Background(), liveInput, db, db, integrations.CallRound{}, false, nil, nil, nil)
		if ok {
			t.Fatal("backgroundCall returned ok=true; n.absentNames leaked open-test ExcusedAbsentHeaderNames into background miss classification")
		}
	})
}

type defaultPathProdCapsDB struct{ integrations.MockMemDb }

func (defaultPathProdCapsDB) HasAbsentNames() bool {
	return false
}

func (defaultPathProdCapsDB) AbsentNameOK(string) bool {
	return false
}

func (defaultPathProdCapsDB) RecordExcusedAbsentHeaderNames(*models.Mock, []models.ExcusedAbsentHeader) {
}
func (defaultPathProdCapsDB) AbsentVerdict(*models.Mock) func(string, string) integrations.AbsentHeaderVerdict {
	return nil
}

type defaultPathProdCapsOnDB struct{ defaultPathProdCapsDB }

func (defaultPathProdCapsOnDB) HasAbsentNames() bool { return true }

type defaultPathPlainDB struct{ integrations.MockMemDb }

// TestDefaultPathAbsentNameCostAfterFix verifies that on the JSON-body
// path not covered by the text/plain 102-alloc row, hasExcusedAbsentHeaderNamesForHTTP
// and recordServedAbsentExcusedForHTTP allocate zero times when production
// capabilities are present with no active absent-names list or bucket.
func TestDefaultPathAbsentNameCostAfterFix(t *testing.T) {
	if raceOn {
		t.Skip("allocation counts without -race only")
	}
	mk := &models.Mock{Name: "m", Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Header: map[string]string{
		"Host": "api.local", "Content-Type": "application/json", "Accept": "*/*", "User-Agent": "go", "X-Request-Id": "1", "Traceparent": "00-1",
	}}}}
	u, _ := url.Parse("http://api.local/v1/x")
	in := &req{method: "POST", url: u, header: nethttp.Header{
		"Host": {"api.local"}, "Content-Type": {"application/json"}, "Accept": {"*/*"}, "User-Agent": {"go"}, "X-Request-Id": {"2"}, "Traceparent": {"00-2"},
	}}
	ctx := context.Background()
	res := map[string][2]float64{}
	for _, c := range []struct {
		name string
		db   integrations.MockMemDb
	}{{"prod-caps-no-list", defaultPathProdCapsDB{}}, {"active-names-control", defaultPathProdCapsOnDB{}}, {"no-capability", defaultPathPlainDB{}}} {
		has := testing.AllocsPerRun(200, func() { _ = hasExcusedAbsentHeaderNamesForHTTP(ctx, c.db, mk, in, nil) })
		rec := testing.AllocsPerRun(200, func() { recordServedAbsentExcusedForHTTP(ctx, c.db, mk, in, nil, false) })
		res[c.name] = [2]float64{has, rec}
	}
	if res["prod-caps-no-list"] != res["no-capability"] {
		t.Fatalf("default path with production capabilities costs %v vs %v without", res["prod-caps-no-list"], res["no-capability"])
	}
	if res["active-names-control"][0] == 0 {
		t.Fatalf("control: probe cannot observe names-check allocation cost")
	}
}
