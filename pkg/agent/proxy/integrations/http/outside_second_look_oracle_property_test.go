package http

import (
	"bytes"
	"context"
	"fmt"
	nethttp "net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestOutsideSecondLook_ReleasedOracleProperty200 generates 200 deterministic
// changed outside-of-test requests (varying path, method, query, JSON body
// keys added/removed/renamed/changed, missing required headers, content-type,
// and correlated echoed IDs) and compares selectOutsideRuleASecondLook against
// the released SchemaMatch -> PerformBodyMatch -> correlationMatch oracle.
//
// Invariants:
//   - Whenever the released oracle misses, our second look MUST miss too.
//   - Whenever the released oracle answers and neither (a) login/tenant proof
//     nor (b) known customer value holds, our second look MUST answer too.
//   - Whenever a correlated request field is echoed in the recorded response,
//     the served response MUST render the live value (never the stale recorded ID).
func TestOutsideSecondLook_ReleasedOracleProperty200(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	h := New(zap.NewNop()).(*HTTP)

	makeRec := func(name, method, rawURL string, hdrs map[string]string, body, resp string, corr []models.FieldCorrelation) *models.Mock {
		m := makeHTTPUnitMock(name, method, rawURL, hdrs, body, models.LifetimeSession, t0)
		m.Spec.HTTPResp.Body = resp
		m.Spec.Correlations = corr
		if u, err := url.Parse(rawURL); err == nil && len(u.Query()) > 0 {
			m.Spec.HTTPReq.URLParams = make(map[string]string, len(u.Query()))
			for k, vs := range u.Query() {
				m.Spec.HTTPReq.URLParams[k] = strings.Join(vs, ",")
			}
		}
		return m
	}

	recEvent := makeRec(
		"ev-1", nethttp.MethodPost, "http://api.local/v1/events",
		map[string]string{
			"Host":          "api.local",
			"Content-Type":  "application/json",
			"Authorization": "Bearer opaque-app-tok-111111",
		},
		`{"event":"started","version":"1.4"}`,
		`{"id":"ev-1"}`,
		nil,
	)
	recJob := makeRec(
		"job-1", nethttp.MethodPost, "http://api.local/v1/jobs",
		map[string]string{
			"Host":         "api.local",
			"Content-Type": "application/json",
		},
		`{"request_id":"11111111-1111-4111-8111-111111111111","worker":"w-1"}`,
		`{"request_id":"11111111-1111-4111-8111-111111111111","status":"ok"}`,
		[]models.FieldCorrelation{{
			RequestPath:   "body.request_id",
			ResponsePaths: []string{"body.request_id"},
			RecordedValue: "11111111-1111-4111-8111-111111111111",
		}},
	)
	recConfig := makeRec(
		"cfg-1", nethttp.MethodGet, "http://api.local/v1/config?region=us-east-1",
		map[string]string{
			"Host":      "api.local",
			"X-Api-Key": "opaque-key-999999",
		},
		"",
		`{"ok":true}`,
		nil,
	)

	type propCase struct {
		name         string
		recorded     []*models.Mock
		method       string
		rawURL       string
		headers      map[string]string
		body         string
		wantEchoLive string
	}

	cases := make([]propCase, 0, 200)

	// 1) 40 missing-key / completely-different-body JSON mutations on /v1/events (released PerformBodyMatch misses).
	for i := 0; i < 40; i++ {
		var body string
		switch i % 4 {
		case 0:
			body = fmt.Sprintf(`{"alert":"cache_cold","shard":%d}`, i)
		case 1:
			body = fmt.Sprintf(`{"event":"started","seq":%d}`, i) // missing "version"
		case 2:
			body = fmt.Sprintf(`{"version":"1.%d"}`, i) // missing "event"
		default:
			body = fmt.Sprintf(`{"other_%d":"val_%d"}`, i, i)
		}
		cases = append(cases, propCase{
			name:     fmt.Sprintf("diff_body_keys_%02d", i),
			recorded: []*models.Mock{recEvent},
			method:   nethttp.MethodPost,
			rawURL:   "http://api.local/v1/events",
			headers: map[string]string{
				"Host":          "api.local",
				"Content-Type":  "application/json",
				"Authorization": "Bearer opaque-app-tok-111111",
			},
			body: body,
		})
	}

	// 2) 30 missing required header mutations (Authorization or X-Api-Key omitted -> released SchemaMatch misses).
	for i := 0; i < 30; i++ {
		if i%2 == 0 {
			cases = append(cases, propCase{
				name:     fmt.Sprintf("missing_auth_hdr_%02d", i),
				recorded: []*models.Mock{recEvent},
				method:   nethttp.MethodPost,
				rawURL:   "http://api.local/v1/events",
				headers: map[string]string{
					"Host":         "api.local",
					"Content-Type": "application/json",
				},
				body: fmt.Sprintf(`{"event":"started","version":"2.%d"}`, i),
			})
		} else {
			cases = append(cases, propCase{
				name:     fmt.Sprintf("missing_apikey_hdr_%02d", i),
				recorded: []*models.Mock{recConfig},
				method:   nethttp.MethodGet,
				rawURL:   "http://api.local/v1/config?region=us-east-1",
				headers: map[string]string{
					"Host": "api.local",
				},
			})
		}
	}

	// 3) 30 wrong-path / wrong-method / wrong-content-type / wrong-query-key mutations (released misses).
	for i := 0; i < 30; i++ {
		switch i % 3 {
		case 0:
			cases = append(cases, propCase{
				name:     fmt.Sprintf("wrong_path_%02d", i),
				recorded: []*models.Mock{recEvent},
				method:   nethttp.MethodPost,
				rawURL:   fmt.Sprintf("http://api.local/v1/other%d", i),
				headers: map[string]string{
					"Host":          "api.local",
					"Content-Type":  "application/json",
					"Authorization": "Bearer opaque-app-tok-111111",
				},
				body: `{"event":"started","version":"1.4"}`,
			})
		case 1:
			cases = append(cases, propCase{
				name:     fmt.Sprintf("wrong_content_type_%02d", i),
				recorded: []*models.Mock{recEvent},
				method:   nethttp.MethodPost,
				rawURL:   "http://api.local/v1/events",
				headers: map[string]string{
					"Host":          "api.local",
					"Content-Type":  "text/plain",
					"Authorization": "Bearer opaque-app-tok-111111",
				},
				body: fmt.Sprintf("plain-%d", i),
			})
		default:
			cases = append(cases, propCase{
				name:     fmt.Sprintf("wrong_query_key_%02d", i),
				recorded: []*models.Mock{recConfig},
				method:   nethttp.MethodGet,
				rawURL:   fmt.Sprintf("http://api.local/v1/config?zone=z%d", i),
				headers: map[string]string{
					"Host":      "api.local",
					"X-Api-Key": "opaque-key-999999",
				},
			})
		}
	}

	// 4) 50 valid changed JSON writes (all recorded keys present, extra or changed non-protected field -> released answers, ours must answer).
	for i := 0; i < 50; i++ {
		var body string
		if i%2 == 0 {
			body = fmt.Sprintf(`{"event":"started","version":"2.%d"}`, i)
		} else {
			body = fmt.Sprintf(`{"event":"started","version":"2.%d","build":%d}`, i, 100+i)
		}
		cases = append(cases, propCase{
			name:     fmt.Sprintf("valid_changed_body_%02d", i),
			recorded: []*models.Mock{recEvent},
			method:   nethttp.MethodPost,
			rawURL:   "http://api.local/v1/events",
			headers: map[string]string{
				"Host":          "api.local",
				"Content-Type":  "application/json",
				"Authorization": "Bearer opaque-app-tok-111111",
			},
			body: body,
		})
	}

	// 5) 50 correlated echoed UUID restart writes (released answers with LIVE uuid rendered, never stale recorded uuid).
	for i := 0; i < 50; i++ {
		liveUUID := fmt.Sprintf("22222222-2222-4222-8222-%012d", i+1)
		cases = append(cases, propCase{
			name:     fmt.Sprintf("correlated_echo_restart_%02d", i),
			recorded: []*models.Mock{recJob},
			method:   nethttp.MethodPost,
			rawURL:   "http://api.local/v1/jobs",
			headers: map[string]string{
				"Host":         "api.local",
				"Content-Type": "application/json",
			},
			body:         fmt.Sprintf(`{"request_id":%q,"worker":"w-1"}`, liveUUID),
			wantEchoLive: liveUUID,
		})
	}

	if len(cases) != 200 {
		t.Fatalf("expected 200 property cases, got %d", len(cases))
	}

	releasedOracleAnswers := func(ctx context.Context, in *req, recs []*models.Mock) bool {
		laxCtx := withExactMatching(withOutsideTest(ctx, true), false)
		sm, err := h.SchemaMatch(laxCtx, in, recs, nil, nil, false)
		if err != nil {
			return false
		}
		if len(sm) == 0 {
			sm, err = h.SchemaMatch(laxCtx, in, recs, nil, nil, true)
			if err != nil || len(sm) == 0 {
				return false
			}
		}
		if len(in.body) > 0 && pkg.IsJSON(in.body) && bytes.HasPrefix(bytes.TrimSpace(in.body), []byte("{")) {
			bm, bErr := h.PerformBodyMatch(laxCtx, sm, in.body)
			if bErr != nil || len(bm) == 0 {
				return false
			}
		}
		return true
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, err := url.Parse(tc.rawURL)
			if err != nil {
				t.Fatalf("parse url: %v", err)
			}
			hdr := make(nethttp.Header, len(tc.headers))
			for k, v := range tc.headers {
				hdr.Set(k, v)
			}
			in := &req{
				method: tc.method,
				url:    u,
				header: hdr,
				body:   []byte(tc.body),
			}
			recs := make([]*models.Mock, len(tc.recorded))
			for i, m := range tc.recorded {
				recs[i] = m.ShallowCopy()
			}
			db := &outsideConsumeMockDb{
				mockMemDb: &mockMemDb{
					updateUnFilteredReturn: true,
					deleteFilteredReturn:   true,
				},
				session: recs,
			}
			// Pre-mark the recording as already served in replay (simulating
			// a second call / app restart after start 1 used the recording).
			if st := servedInReplayFor(db); st != nil {
				for _, m := range recs {
					st.recordServedWithDateSig(m.Name, "")
				}
			}
			ctx := context.Background()
			wantHit := releasedOracleAnswers(ctx, in, recs)
			strictN := h.newStrictNoiseFor(ctx, in, nil, nil, nil).withSources(db)
			got := h.selectOutsideRuleASecondLookFromStore(ctx, in, liveDestination(ctx, in), db, strictN, nil, nil, nil, true)

			if !wantHit && got != nil {
				t.Fatalf("oracle MISSED but second look answered %s (body=%q)", got.Name, got.Spec.HTTPResp.Body)
			}
			if wantHit && got == nil {
				t.Fatalf("oracle ANSWERED but second look missed")
			}
			if tc.wantEchoLive != "" && got != nil {
				if !strings.Contains(got.Spec.HTTPResp.Body, tc.wantEchoLive) {
					t.Fatalf("correlated echo response must contain live id %q, got %q", tc.wantEchoLive, got.Spec.HTTPResp.Body)
				}
			}
		})
	}
}

type outsideUsedHuntMockDb struct {
	*outsideConsumeMockDb
	used  map[string]bool
	disk  []*models.Mock
	kept  map[any]any
	epoch uint64
}

func (d *outsideUsedHuntMockDb) StagingEpoch() uint64 {
	if d.epoch == 0 {
		return 1
	}
	return d.epoch
}

func (d *outsideUsedHuntMockDb) Keep(slot any, mk func() any) (any, bool) {
	if d.kept == nil {
		d.kept = make(map[any]any)
	}
	if v, ok := d.kept[slot]; ok {
		return v, true
	}
	v := mk()
	d.kept[slot] = v
	return v, true
}

func (d *outsideUsedHuntMockDb) OutsideUsedBetween(name string) bool {
	return d.used != nil && d.used[name]
}

func (d *outsideUsedHuntMockDb) RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if kind != models.HTTP {
		return true, nil
	}
	for _, m := range d.disk {
		mc := m
		if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
			break
		}
	}
	return true, nil
}

func TestOutsideSecondLook_UsedCloser_JSONArray_SpilledResponse_And_Ordering(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	h := New(zap.NewNop()).(*HTTP)
	ctx := context.Background()

	mkRec := func(name, path, reqBody, respBody string, at time.Time) *models.Mock {
		m := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "mocks", "lifetime": models.MetadataLifetimeSession},
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://api.local" + path,
					Header: map[string]string{"Content-Type": "application/json"},
					Body:   reqBody,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       respBody,
				},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
		}
		m.TestModeInfo.Lifetime = models.LifetimeSession
		m.TestModeInfo.Consume = models.ConsumeReuse
		return m
	}

	// JSON-RPC POST / where eth_blockNumber (id=1) is already used and
	// eth_getBalance (id=2) is unused. Live eth_blockNumber (id=3) must NOT be
	// forced onto unused eth_getBalance by filterOutsideChangedWriteCandidates;
	// filter must return nil so second look picks eth_blockNumber.
	t.Run("used_closer_jsonrpc_falls_back_to_second_look", func(t *testing.T) {
		mBlock := mkRec("rpc-block", "/", `{"jsonrpc":"2.0","method":"eth_blockNumber","params":[],"id":1}`, `{"jsonrpc":"2.0","id":1,"result":"0x10"}`, t0)
		mBal := mkRec("rpc-bal", "/", `{"jsonrpc":"2.0","method":"eth_getBalance","params":["0xabc","latest"],"id":2}`, `{"jsonrpc":"2.0","id":2,"result":"0x99"}`, t0.Add(time.Second))
		db := &outsideUsedHuntMockDb{
			outsideConsumeMockDb: &outsideConsumeMockDb{
				mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
				session:   []*models.Mock{mBlock, mBal},
			},
			used: map[string]bool{mBlock.Name: true},
		}
		// Mark mBlock as actually served in replay via servedInReplayFor so
		// pickFromTier's used-write filter executes the real production path.
		st := servedInReplayFor(db)
		if st == nil {
			t.Fatal("test setup: expected non-nil servedInReplayFor tracker")
		}
		st.recordServedWithDateSig(mBlock.Name, "")
		u, _ := url.Parse("http://api.local/")
		in := &req{
			method: "POST",
			url:    u,
			header: nethttp.Header{"Content-Type": {"application/json"}},
			body:   []byte(`{"jsonrpc":"2.0","method":"eth_blockNumber","params":[],"id":3}`),
		}
		n := h.newStrictNoiseFor(ctx, in, nil, nil, nil).withSources(db)
		filtered := h.filterOutsideChangedWriteCandidates(ctx, in, liveDestination(ctx, in), db, n, []*models.Mock{mBlock, mBal})
		if len(filtered) != 0 {
			t.Fatalf("filterOutsideChangedWriteCandidates must return nil when used eth_blockNumber is closer than unused eth_getBalance, got %s", filtered[0].Name)
		}
		picked := h.selectOutsideRuleASecondLook(ctx, in, liveDestination(ctx, in), db, n, []*models.Mock{mBlock, mBal}, nil)
		if picked == nil || picked.Name != "rpc-block" {
			t.Fatalf("second look must serve rpc-block, got %v", picked)
		}
	})

	// Second notify write on "ops" channel after "ops" was already served must
	// pick "ops" (1 diff) and never fall onto unused "billing" (2 diffs).
	t.Run("used_closer_notify_channel_falls_back_to_second_look", func(t *testing.T) {
		mOps := mkRec("notify-ops", "/v1/notify", `{"channel":"ops","text":"boot-1"}`, `{"sent":"ops"}`, t0)
		mBill := mkRec("notify-billing", "/v1/notify", `{"channel":"billing","text":"invoice-1"}`, `{"sent":"billing"}`, t0.Add(time.Second))
		db := &outsideUsedHuntMockDb{
			outsideConsumeMockDb: &outsideConsumeMockDb{
				mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
				session:   []*models.Mock{mOps, mBill},
			},
			used: map[string]bool{mOps.Name: true},
		}
		st := servedInReplayFor(db)
		if st == nil {
			t.Fatal("test setup: expected non-nil servedInReplayFor tracker")
		}
		st.recordServedWithDateSig(mOps.Name, "")
		u, _ := url.Parse("http://api.local/v1/notify")
		in := &req{
			method: "POST",
			url:    u,
			header: nethttp.Header{"Content-Type": {"application/json"}},
			body:   []byte(`{"channel":"ops","text":"boot-2"}`),
		}
		n := h.newStrictNoiseFor(ctx, in, nil, nil, nil).withSources(db)
		filtered := h.filterOutsideChangedWriteCandidates(ctx, in, liveDestination(ctx, in), db, n, []*models.Mock{mOps, mBill})
		if len(filtered) != 0 {
			t.Fatalf("filter must return nil when used ops is closer than unused billing, got %s", filtered[0].Name)
		}
		picked := h.selectOutsideRuleASecondLook(ctx, in, liveDestination(ctx, in), db, n, []*models.Mock{mOps, mBill}, nil)
		if picked == nil || picked.Name != "notify-ops" {
			t.Fatalf("second look must serve notify-ops, got %v", picked)
		}
	})

	// POST /v1/events where "started" is used and unused "ready" requires
	// extra key "port". Live "started" with new ts must fail PerformBodyMatch on
	// "ready" inside filterOutsideChangedWriteCandidates and fall through to
	// second look picking "started".
	t.Run("unused_missing_key_falls_back_to_used_started", func(t *testing.T) {
		mStart := mkRec("ev-start", "/v1/events", `{"event":"started","ts":"2026-12-26T10:00:00Z"}`, `{"ok":"started"}`, t0)
		mReady := mkRec("ev-ready", "/v1/events", `{"event":"ready","ts":"2026-12-26T10:00:01Z","port":8080}`, `{"ok":"ready"}`, t0.Add(time.Second))
		db := &outsideUsedHuntMockDb{
			outsideConsumeMockDb: &outsideConsumeMockDb{
				mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
				session:   []*models.Mock{mStart, mReady},
			},
			used: map[string]bool{mStart.Name: true},
		}
		u, _ := url.Parse("http://api.local/v1/events")
		in := &req{
			method: "POST",
			url:    u,
			header: nethttp.Header{"Content-Type": {"application/json"}},
			body:   []byte(`{"event":"started","ts":"2026-12-26T12:00:00Z"}`),
		}
		n := h.newStrictNoiseFor(ctx, in, nil, nil, nil).withSources(db)
		filtered := h.filterOutsideChangedWriteCandidates(ctx, in, liveDestination(ctx, in), db, n, []*models.Mock{mStart, mReady})
		if len(filtered) != 0 {
			t.Fatalf("filter must reject unused ev-ready missing key port, got %s", filtered[0].Name)
		}
		picked := h.selectOutsideRuleASecondLook(ctx, in, liveDestination(ctx, in), db, n, []*models.Mock{mStart, mReady}, nil)
		if picked == nil || picked.Name != "ev-start" {
			t.Fatalf("second look must serve ev-start, got %v", picked)
		}
	})

	// Changed JSON array body must be refused (502) just like released
	// PerformBodyMatch, never served by single-recording repeat.
	t.Run("changed_json_array_refused", func(t *testing.T) {
		mArr := mkRec("batch-1", "/v1/batch", `[{"id":1}]`, `{"batch":"b-1"}`, t0)
		db := &outsideConsumeMockDb{
			mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
			session:   []*models.Mock{mArr},
		}
		if st := servedInReplayFor(db); st != nil {
			st.recordServedWithDateSig(mArr.Name, "")
		}
		u, _ := url.Parse("http://api.local/v1/batch")
		in := &req{
			method: "POST",
			url:    u,
			header: nethttp.Header{"Content-Type": {"application/json"}},
			body:   []byte(`[{"id":2}]`),
		}
		n := h.newStrictNoiseFor(ctx, in, nil, nil, nil).withSources(db)
		picked := h.selectOutsideRuleASecondLook(ctx, in, liveDestination(ctx, in), db, n, []*models.Mock{mArr}, nil)
		if picked != nil {
			t.Fatalf("changed JSON array must be refused (nil), got %s", picked.Name)
		}
	})

	// Repeated outside write whose response is spilled to disk (>= 8 KB,
	// Spec.HTTPResp == nil, HasSpilledResponse() == true) must be hydrated and
	// served cleanly.
	t.Run("spilled_response_hydrated_and_served", func(t *testing.T) {
		bigBody := `{"cfg":"` + strings.Repeat("x", 16384) + `"}`
		mSpill := mkRec("boot-big", "/v1/bootstrap", `{"instance":"a","started_at":"2026-12-26T10:00:00Z"}`, bigBody, t0)
		fullResp := mSpill.Spec.HTTPResp
		mSpill.Spec.HTTPResp = nil
		mSpill.SetResponseHydrator(func() (*models.HTTPResp, []models.MongoResponse, error) {
			cp := *fullResp
			return &cp, nil, nil
		})
		if !mSpill.HasSpilledResponse() {
			t.Fatal("test setup: expected HasSpilledResponse() == true")
		}
		db := &outsideConsumeMockDb{
			mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
			session:   []*models.Mock{mSpill},
		}
		if st := servedInReplayFor(db); st != nil {
			st.recordServedWithDateSig(mSpill.Name, "")
		}
		u, _ := url.Parse("http://api.local/v1/bootstrap")
		in := &req{
			method: "POST",
			url:    u,
			header: nethttp.Header{"Content-Type": {"application/json"}},
			body:   []byte(`{"instance":"b","started_at":"2026-12-26T12:00:00Z"}`),
		}
		n := h.newStrictNoiseFor(ctx, in, nil, nil, nil).withSources(db)
		picked := h.selectOutsideRuleASecondLookFromStore(ctx, in, liveDestination(ctx, in), db, n, nil, nil, nil, true)
		if picked == nil || picked.Spec.HTTPResp == nil || picked.Spec.HTTPResp.Body != bigBody {
			t.Fatalf("spilled >=8KB outside write must hydrate and return full body, got %v", picked)
		}
	})

	// App-start disk streaming: when 1 boot HTTP mock is already staged in
	// session/pool, a second app-start HTTP call recorded inside test 1 on disk
	// must still be found by streaming RangeRecordedSet(models.HTTP, ...).
	t.Run("AppStart_streams_disk_set_even_when_boot_mock_staged", func(t *testing.T) {
		mBoot := mkRec("boot-health", "/v1/health", `{"check":"ok"}`, `{"status":"up"}`, t0)
		mDisk := mkRec("t1-startup-cfg", "/v1/config", `{"service":"billing"}`, `{"mode":"prod"}`, t0.Add(2*time.Second))
		db := &outsideUsedHuntMockDb{
			outsideConsumeMockDb: &outsideConsumeMockDb{
				mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
				session:   []*models.Mock{mBoot},
			},
			disk: []*models.Mock{mBoot, mDisk},
		}
		u, _ := url.Parse("http://api.local/v1/config")
		in := &req{
			method: "POST",
			url:    u,
			header: nethttp.Header{"Content-Type": {"application/json"}},
			body:   []byte(`{"service":"billing"}`),
		}
		n := h.newStrictNoiseFor(ctx, in, nil, nil, nil).withSources(db)
		picked := h.selectOutsideRuleASecondLookFromStore(ctx, in, liveDestination(ctx, in), db, n, nil, nil, nil, true)
		if picked == nil || picked.Name != "t1-startup-cfg" || picked.Spec.HTTPResp.Body != `{"mode":"prod"}` {
			t.Fatalf("app-start disk streaming with boot mock staged: got %v, want t1-startup-cfg", picked)
		}
	})

	// Renamed env/service/namespace in body answers N+1 outside writes.
	t.Run("renamed_env_service_namespace_answers_n_plus_1", func(t *testing.T) {
		mLog := mkRec("loki-1", "/v1/logs", `{"env":"prod","service":"billing-prod","namespace":"prod-ns","msg":"boot"}`, `{}`, t0)
		mLog.Spec.HTTPResp.StatusCode = 204
		mLog.Spec.HTTPResp.Body = ""
		db := &outsideUsedHuntMockDb{
			outsideConsumeMockDb: &outsideConsumeMockDb{
				mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
				session:   []*models.Mock{mLog},
			},
			used: map[string]bool{mLog.Name: true},
		}
		u, _ := url.Parse("http://api.local/v1/logs")
		in := &req{
			method: "POST",
			url:    u,
			header: nethttp.Header{"Content-Type": {"application/json"}},
			body:   []byte(`{"env":"ci","service":"billing-ci","namespace":"ci-ns","msg":"extra"}`),
		}
		n := h.newStrictNoiseFor(ctx, in, nil, nil, nil).withSources(db)
		picked := h.selectOutsideRuleASecondLookFromStore(ctx, in, liveDestination(ctx, in), db, n, nil, nil, nil, true)
		if picked == nil || picked.Name != "loki-1" {
			t.Fatalf("renamed env/service/namespace on N+1 write must answer loki-1, got %v", picked)
		}
	})

	// Late gap call: m1 ({"id":1}, body.id marked noise) is USED in
	// gap 1's pool, m2 ({"id":2}, body.id marked noise) is UNUSED in gap 2
	// (outside every recorded test window, not yet in ServeExactPool). Live
	// POST /metrics {"id":2} must claim exact-literal m2, NOT used m1.
	t.Run("unbegun_gap_exact_literal_beats_used_marked_write", func(t *testing.T) {
		m1 := mkRec("gap1-m1", "/metrics", `{"id":1}`, `{"n":1}`, t0.Add(6*time.Second))
		m1.Spec.ReqBodyNoise = map[string][]string{"body.id": {""}}
		m2 := mkRec("gap2-m2", "/metrics", `{"id":2}`, `{"n":2}`, t0.Add(16*time.Second))
		m2.Spec.ReqBodyNoise = map[string][]string{"body.id": {""}}
		db := &unbegunGapExactMockDb{
			outsideUsedHuntMockDb: &outsideUsedHuntMockDb{
				outsideConsumeMockDb: &outsideConsumeMockDb{
					mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
					session:   []*models.Mock{m1},
				},
				used: map[string]bool{m1.Name: true},
				disk: []*models.Mock{m1, m2},
			},
			inPool: map[string]bool{m1.Name: true},
			wins: []models.TestWindow{
				{TestCase: "tc-1", Start: t0, End: t0.Add(5 * time.Second)},
				{TestCase: "tc-2", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
			},
		}
		u, _ := url.Parse("http://api.local/metrics")
		in := &req{
			method: "POST",
			url:    u,
			header: nethttp.Header{"Content-Type": {"application/json"}},
			body:   []byte(`{"id":2}`),
		}
		n := h.newStrictNoiseFor(ctx, in, nil, map[string][]string{"body.id": {""}}, nil).withSources(db)
		served, _, err := h.tryServeExactLiteralFromSet(ctx, in, liveDestination(ctx, in), db, n, nil, true, false)
		if err != nil {
			t.Fatalf("tryServeExactLiteralFromSet err: %v", err)
		}
		if served == nil || served.Name != "gap2-m2" {
			t.Fatalf("unbegun gap exact literal must serve gap2-m2, got %v", served)
		}
	})

	// Outside-of-test READ with equal request: never step backward to an older
	// recording (used or unused leftover from an earlier test); advance to the
	// next unused newer recording, or repeat the newest already-given one.
	t.Run("outside_read_never_steps_back_to_older_leftover_or_used", func(t *testing.T) {
		mkGet := func(name, resp string, ts time.Time) *models.Mock {
			return &models.Mock{
				Version: models.GetVersion(),
				Name:    name,
				Kind:    models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: ts,
					HTTPReq: &models.HTTPReq{
						Method: models.Method("GET"),
						URL:    "http://api.local/flag",
						Header: map[string]string{"Host": "api.local"},
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Body:       resp,
					},
				},
			}
		}

		// Shape A: test 2 recorded off twice (m1 used, m2 unused leftover),
		// test 3 recorded on (m3 used). Gap poll after test 3 must stay on m3.
		m1 := mkGet("m1-off-used", `{"flag":"off"}`, t0.Add(1*time.Second))
		m2 := mkGet("m2-off-leftover", `{"flag":"off"}`, t0.Add(2*time.Second))
		m3 := mkGet("m3-on-used", `{"flag":"on"}`, t0.Add(3*time.Second))
		dbA := &outsideUsedHuntMockDb{
			outsideConsumeMockDb: &outsideConsumeMockDb{
				mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
				session:   []*models.Mock{m2, m3, m1},
			},
			used: map[string]bool{m1.Name: true, m3.Name: true},
		}
		for i := 0; i < 3; i++ {
			got := h.ruleAPickWithNonConsumingMark(dbA, []*models.Mock{m2, m3, m1})
			if got == nil || got.Name != m3.Name {
				t.Fatalf("shape A poll %d: got %v, want %s", i+1, got, m3.Name)
			}
		}

		// Shape B: 150 used, 200 used -> third poll must return 200, never 150.
		// If a newer unused 300 exists after 200 -> poll advances to 300, then 300.
		r150 := mkGet("r1-150", `{"v":150}`, t0.Add(1*time.Second))
		r200 := mkGet("r2-200", `{"v":200}`, t0.Add(2*time.Second))
		r300 := mkGet("r3-300", `{"v":300}`, t0.Add(3*time.Second))
		dbB := &outsideUsedHuntMockDb{
			outsideConsumeMockDb: &outsideConsumeMockDb{
				mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
				session:   []*models.Mock{r150, r200},
			},
			used: map[string]bool{r150.Name: true, r200.Name: true},
		}
		if got := h.ruleAPickWithNonConsumingMark(dbB, []*models.Mock{r150, r200}); got == nil || got.Name != r200.Name {
			t.Fatalf("shape B (150,200 used): got %v, want %s", got, r200.Name)
		}
		if got := h.ruleAPickWithNonConsumingMark(dbB, []*models.Mock{r150, r200, r300}); got == nil || got.Name != r300.Name {
			t.Fatalf("shape B (advance to 300): got %v, want %s", got, r300.Name)
		}
		if got := h.ruleAPickWithNonConsumingMark(dbB, []*models.Mock{r150, r200, r300}); got == nil || got.Name != r300.Name {
			t.Fatalf("shape B (saturate on 300): got %v, want %s", got, r300.Name)
		}

		// Shape C: startup polling with none given yet -> 1, 2, 3, 3, 3.
		s1 := mkGet("s1", `{"s":1}`, t0.Add(1*time.Second))
		s2 := mkGet("s2", `{"s":2}`, t0.Add(2*time.Second))
		s3 := mkGet("s3", `{"s":3}`, t0.Add(3*time.Second))
		dbC := &outsideUsedHuntMockDb{
			outsideConsumeMockDb: &outsideConsumeMockDb{
				mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
				session:   []*models.Mock{s1, s2, s3},
			},
			used: map[string]bool{},
		}
		wantSeq := []string{"s1", "s2", "s3", "s3", "s3"}
		for i, want := range wantSeq {
			got := h.ruleAPickWithNonConsumingMark(dbC, []*models.Mock{s1, s2, s3})
			if got == nil || got.Name != want {
				t.Fatalf("shape C poll %d: got %v, want %s", i+1, got, want)
			}
		}
	})
}

type unbegunGapExactMockDb struct {
	*outsideUsedHuntMockDb
	inPool map[string]bool
	wins   []models.TestWindow
}

func (d *unbegunGapExactMockDb) ExactServing() bool { return true }
func (d *unbegunGapExactMockDb) RecordedWindowSchedule() *models.WindowSchedule {
	return models.NewWindowSchedule(d.wins)
}
func (d *unbegunGapExactMockDb) InPool(m *models.Mock) (bool, bool) {
	if m == nil {
		return false, false
	}
	return d.inPool[m.Name], true
}
func (d *unbegunGapExactMockDb) OwnedByTest(*models.Mock) (bool, bool) { return false, true }
func (d *unbegunGapExactMockDb) InTestWindow(time.Time) bool           { return false }
func (d *unbegunGapExactMockDb) InRecordedTestWindow(at time.Time) (bool, bool) {
	for _, w := range d.wins {
		if !at.Before(w.Start) && !at.After(w.End) {
			return true, true
		}
	}
	return false, true
}
func (d *unbegunGapExactMockDb) SameRecordedTestWindow(a, b time.Time) (bool, bool) {
	for _, w := range d.wins {
		inA := !a.Before(w.Start) && !a.After(w.End)
		inB := !b.Before(w.Start) && !b.After(w.End)
		if inA && inB {
			return true, true
		}
	}
	return false, true
}
