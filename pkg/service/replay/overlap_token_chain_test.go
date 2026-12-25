package replay

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func TestOverlapTokenChain_RulesAndExclusions(t *testing.T) {
	t.Setenv("KEPLOY_MOCK_FORMAT", "")
	base := time.Date(2026, 12, 25, 16, 0, 0, 0, time.UTC)
	ms := func(v float64) time.Time { return base.Add(time.Duration(v * float64(time.Millisecond))) }

	mkHTTP := func(name, method, url, auth, reqBody, respBody string, reqT, resT time.Time) *models.Mock {
		hdr := map[string]string{
			"Host":         "127.0.0.1:8097",
			"Content-Type": "application/json",
		}
		if auth != "" {
			hdr["Authorization"] = auth
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{"name": "Http", "type": "HTTP_CLIENT", "lifetime": "perTest"},
				HTTPReq: &models.HTTPReq{
					Method:    models.Method(method),
					URL:       url,
					Header:    hdr,
					Body:      reqBody,
					Timestamp: reqT,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       respBody,
					Timestamp:  resT,
				},
				ReqTimestampMock: reqT,
				ResTimestampMock: resT,
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
		}
	}

	// Helper to run overlapPlan with optional Step (2a) answer resolver that
	// simulates p1rel fixing the later /me and /items calls, leaving /token open.
	runPlan := func(
		t *testing.T,
		cases []*models.TestCase,
		mocks []*models.Mock,
		mappingCounts map[string][]models.MockEntry,
		answerResolver OverlapAnswerEvidenceResolver,
	) *exactPlan {
		t.Helper()
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("ts-tok", cases, "test", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		p.overlapAnswerEvidence = answerResolver
		r.exact = p
		r.planOverlapCandidatesWithCounts("ts-tok", cases, nil, true, mappingCounts, mocks, nil)
		return p
	}

	// 1. Real per-request token shape (node/python web1p: token 3 & token 17):
	// Two overlapping tests T1 and T2 both call identical POST /token (open),
	// then each makes GET /me?user=i and POST /items carrying Authorization: Bearer <tok>.
	// Step (2a) fixes /me and /items; Step (2b) MUST fix both /token calls via
	// the returned access_token in the later fixed requests!
	t.Run("per_request_token_resolves_both_with_and_without_mappings", func(t *testing.T) {
		for _, withMap := range []bool{false, true} {
			name := "nomap"
			if withMap {
				name = "withmap"
			}
			t.Run(name, func(t *testing.T) {
				t1 := tmplCase(1, "shop.test", http.MethodGet, "/token?from=1", nil, "", recorded(200, nil, `{"user":1}`, nil))
				t2 := tmplCase(2, "shop.test", http.MethodGet, "/token?from=2", nil, "", recorded(200, nil, `{"user":2}`, nil))
				t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(100)
				t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(5), ms(105)
				cases := []*models.TestCase{t1, t2}

				tok1 := "tok-0cfb0638a1b2c3d4e5f6"
				tok2 := "tok-963134d8f6e5d4c3b2a1"
				mTok1 := mkHTTP("mock-1", "POST", "/token", "", "grant_type=client_credentials", `{"access_token":"`+tok1+`","token_type":"Bearer","expires_in":3600}`, ms(10), ms(15))
				mTok2 := mkHTTP("mock-2", "POST", "/token", "", "grant_type=client_credentials", `{"access_token":"`+tok2+`","token_type":"Bearer","expires_in":3600}`, ms(12), ms(17))
				mMe1 := mkHTTP("mock-3", "GET", "/me?user=1", "Bearer "+tok1, "", `{"n":1501,"item":"1"}`, ms(30), ms(35))
				mMe2 := mkHTTP("mock-4", "GET", "/me?user=2", "Bearer "+tok2, "", `{"n":1502,"item":"2"}`, ms(32), ms(37))
				mPost1 := mkHTTP("mock-5", "POST", "/items", "Bearer "+tok1, `{"qty":1}`, `{"n":1503,"item":1}`, ms(50), ms(55))
				mPost2 := mkHTTP("mock-6", "POST", "/items", "Bearer "+tok2, `{"qty":1}`, `{"n":1504,"item":2}`, ms(52), ms(57))
				mocks := []*models.Mock{mTok1, mTok2, mMe1, mMe2, mPost1, mPost2}

				// Simulate Step (2a) fixing the 4 later calls (leaving /token open).
				step2a := func(openCalls []OverlapOpenCall, _ []OverlapFixedCall, _ []*models.TestCase) map[int32]int {
					out := map[int32]int{}
					for _, oc := range openCalls {
						switch oc.Mock.Name {
						case "mock-3", "mock-5":
							out[oc.MockIdx] = 0
						case "mock-4", "mock-6":
							out[oc.MockIdx] = 1
						}
					}
					return out
				}

				var mappingCounts map[string][]models.MockEntry
				if withMap {
					mappingCounts = map[string][]models.MockEntry{
						t1.Name: {{Name: "mock-1"}, {Name: "mock-3"}, {Name: "mock-5"}},
						t2.Name: {{Name: "mock-2"}, {Name: "mock-4"}, {Name: "mock-6"}},
					}
				}
				p := runPlan(t, cases, mocks, mappingCounts, step2a)
				p.overlap.ensureMockIndex()
				idx1 := p.overlap.mockIdxByName["mock-1"]
				idx2 := p.overlap.mockIdxByName["mock-2"]
				if got1 := p.overlap.forcedOwnerOf(int(idx1)); got1 != 0 {
					t.Fatalf("mock-1 (/token for T1) forcedOwner = %d; want 0", got1)
				}
				if got2 := p.overlap.forcedOwnerOf(int(idx2)); got2 != 1 {
					t.Fatalf("mock-2 (/token for T2) forcedOwner = %d; want 1", got2)
				}
			})
		}
	})

	// 2. Shared cached token (web3p shape): ONE /token call returns a token used
	// by BOTH T1 and T2 -> MUST BE REJECTED (0 wrong pointers).
	t.Run("shared_cached_token_rejected", func(t *testing.T) {
		t1 := tmplCase(1, "shop.test", http.MethodGet, "/token?from=1", nil, "", recorded(200, nil, `{"user":1}`, nil))
		t2 := tmplCase(2, "shop.test", http.MethodGet, "/token?from=2", nil, "", recorded(200, nil, `{"user":2}`, nil))
		t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(100)
		t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(5), ms(105)
		cases := []*models.TestCase{t1, t2}

		shared := "tok-d311379c4cb6488b95c2"
		mTok := mkHTTP("mock-1", "POST", "/token", "", "", `{"access_token":"`+shared+`"}`, ms(10), ms(15))
		mMe1 := mkHTTP("mock-2", "GET", "/me?user=1", "Bearer "+shared, "", `{"n":1133}`, ms(30), ms(35))
		mMe2 := mkHTTP("mock-3", "GET", "/me?user=2", "Bearer "+shared, "", `{"n":1134}`, ms(40), ms(45))
		mocks := []*models.Mock{mTok, mMe1, mMe2}

		step2a := func(openCalls []OverlapOpenCall, _ []OverlapFixedCall, _ []*models.TestCase) map[int32]int {
			out := map[int32]int{}
			for _, oc := range openCalls {
				switch oc.Mock.Name {
				case "mock-2":
					out[oc.MockIdx] = 0
				case "mock-3":
					out[oc.MockIdx] = 1
				}
			}
			return out
		}
		p := runPlan(t, cases, mocks, nil, step2a)
		p.overlap.ensureMockIndex()
		if got := p.overlap.forcedOwnerOf(int(p.overlap.mockIdxByName["mock-1"])); got >= 0 {
			t.Fatalf("shared cached token was falsely forced to %d; want -1", got)
		}
	})

	// 3. Open later call carrying the same token -> MUST BE REJECTED ("every
	// later call that carries it has the same owner").
	t.Run("unfixed_later_call_carrying_token_rejected", func(t *testing.T) {
		t1 := tmplCase(1, "shop.test", http.MethodGet, "/a", nil, "", recorded(200, nil, "1", nil))
		t2 := tmplCase(2, "shop.test", http.MethodGet, "/b", nil, "", recorded(200, nil, "2", nil))
		t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(100)
		t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(5), ms(105)
		cases := []*models.TestCase{t1, t2}

		tok := "tok-unfixed-later-12345"
		mTok := mkHTTP("mock-1", "POST", "/token", "", "", `{"access_token":"`+tok+`"}`, ms(10), ms(15))
		mFixed := mkHTTP("mock-2", "GET", "/me?user=1", "Bearer "+tok, "", `{"ok":1}`, ms(30), ms(35))
		mOpen := mkHTTP("mock-3", "GET", "/audit", "Bearer "+tok, "", `{"ok":true}`, ms(40), ms(45))
		mocks := []*models.Mock{mTok, mFixed, mOpen}

		step2a := func(openCalls []OverlapOpenCall, _ []OverlapFixedCall, _ []*models.TestCase) map[int32]int {
			out := map[int32]int{}
			for _, oc := range openCalls {
				if oc.Mock.Name == "mock-2" {
					out[oc.MockIdx] = 0
				}
			}
			return out
		}
		p := runPlan(t, cases, mocks, nil, step2a)
		p.overlap.ensureMockIndex()
		if got := p.overlap.forcedOwnerOf(int(p.overlap.mockIdxByName["mock-1"])); got >= 0 {
			t.Fatalf("token with unfixed later carrier was forced to %d; want -1", got)
		}
	})

	// 4. Negative guards: timing (B.ReqAt <= A.ResAt), length < 8, non-whole-token
	// substring, returned by >=2 calls, present in a test's inbound request,
	// date/timestamp/status exclusions, conflicting evidence for two tests, and
	// A outside owner's window.
	t.Run("all_negative_guards_reject", func(t *testing.T) {
		t1 := tmplCase(1, "shop.test", http.MethodPost, "/req?ref=tok-from-inbound-99", nil, `{"seed":"seed-in-body-99"}`, recorded(200, nil, "1", nil))
		t2 := tmplCase(2, "shop.test", http.MethodPost, "/req?ref=other", nil, `{"seed":"other"}`, recorded(200, nil, "2", nil))
		t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(100)
		t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(20), ms(120)
		cases := []*models.TestCase{t1, t2}

		subCases := []struct {
			name  string
			mocks []*models.Mock
			fix   map[string]int
		}{
			{
				name: "b_before_a_answered",
				mocks: []*models.Mock{
					mkHTTP("mock-1", "POST", "/token", "", "", `{"tok":"tok-before-123456"}`, ms(25), ms(40)),
					mkHTTP("mock-2", "GET", "/use", "Bearer tok-before-123456", "", `{}`, ms(35), ms(45)),
				},
				fix: map[string]int{"mock-2": 0},
			},
			{
				name: "too_short_7_chars",
				mocks: []*models.Mock{
					mkHTTP("mock-1", "POST", "/token", "", "", `{"tok":"abc1234"}`, ms(25), ms(30)),
					mkHTTP("mock-2", "GET", "/use", "Bearer abc1234", "", `{}`, ms(40), ms(45)),
				},
				fix: map[string]int{"mock-2": 0},
			},
			{
				name: "not_whole_token_substring",
				mocks: []*models.Mock{
					mkHTTP("mock-1", "POST", "/token", "", "", `{"tok":"abcd1234"}`, ms(25), ms(30)),
					mkHTTP("mock-2", "GET", "/use", "Bearer xabcd1234y", "", `{}`, ms(40), ms(45)),
				},
				fix: map[string]int{"mock-2": 0},
			},
			{
				name: "returned_by_two_calls",
				mocks: []*models.Mock{
					mkHTTP("mock-1", "POST", "/token", "", "", `{"tok":"tok-dup-12345678"}`, ms(25), ms(30)),
					mkHTTP("mock-2", "POST", "/token", "", "", `{"tok":"tok-dup-12345678"}`, ms(26), ms(31)),
					mkHTTP("mock-3", "GET", "/use", "Bearer tok-dup-12345678", "", `{}`, ms(40), ms(45)),
				},
				fix: map[string]int{"mock-3": 0},
			},
			{
				name: "stands_in_test_request",
				mocks: []*models.Mock{
					mkHTTP("mock-1", "POST", "/token", "", "", `{"tok":"tok-from-inbound-99","b":"seed-in-body-99"}`, ms(25), ms(30)),
					mkHTTP("mock-2", "GET", "/use", "Bearer tok-from-inbound-99", `{"b":"seed-in-body-99"}`, `{}`, ms(40), ms(45)),
				},
				fix: map[string]int{"mock-2": 0},
			},
			{
				name: "date_timestamp_and_status_excluded",
				mocks: []*models.Mock{
					mkHTTP("mock-1", "POST", "/token", "", "", `{"d":"2026-12-25","ts":"2026-12-25T16:00:00.123456789Z","ep":"1798207593","st":"authorized","st2":"completed","ct":"application/json"}`, ms(25), ms(30)),
					mkHTTP("mock-2", "GET", "/use?d=2026-12-25&ts=2026-12-25T16:00:00.123456789Z&ep=1798207593&st=authorized&st2=completed", "", `{"ct":"application/json"}`, `{}`, ms(40), ms(45)),
				},
				fix: map[string]int{"mock-2": 0},
			},
			{
				name: "conflicting_evidence_two_tests",
				mocks: []*models.Mock{
					mkHTTP("mock-1", "POST", "/token", "", "", `{"a":"tok-alpha-123456","b":"tok-beta-654321"}`, ms(25), ms(30)),
					mkHTTP("mock-2", "GET", "/use1", "Bearer tok-alpha-123456", "", `{}`, ms(40), ms(45)),
					mkHTTP("mock-3", "GET", "/use2", "Bearer tok-beta-654321", "", `{}`, ms(42), ms(47)),
				},
				fix: map[string]int{"mock-2": 0, "mock-3": 1},
			},
			{
				name: "a_outside_owner_window",
				mocks: []*models.Mock{
					// A is [5, 10 ms] -> only inside T1 [0,100], NOT inside T2 [20,120]!
					mkHTTP("mock-1", "POST", "/token", "", "", `{"tok":"tok-outwin-12345"}`, ms(5), ms(10)),
					mkHTTP("mock-2", "GET", "/use", "Bearer tok-outwin-12345", "", `{}`, ms(40), ms(45)),
				},
				fix: map[string]int{"mock-2": 1},
			},
		}

		for _, sc := range subCases {
			t.Run(sc.name, func(t *testing.T) {
				step2a := func(openCalls []OverlapOpenCall, _ []OverlapFixedCall, _ []*models.TestCase) map[int32]int {
					out := map[int32]int{}
					for _, oc := range openCalls {
						if owner, ok := sc.fix[oc.Mock.Name]; ok {
							out[oc.MockIdx] = owner
						}
					}
					return out
				}
				p := runPlan(t, cases, sc.mocks, nil, step2a)
				p.overlap.ensureMockIndex()
				if got := p.overlap.forcedOwnerOf(int(p.overlap.mockIdxByName["mock-1"])); got >= 0 {
					t.Fatalf("%s: mock-1 falsely forced to %d; want -1", sc.name, got)
				}
			})
		}

		t.Run("exact_8_chars_resolves", func(t *testing.T) {
			mocks := []*models.Mock{
				mkHTTP("mock-1", "POST", "/token", "", "", `{"tok":"abcd1234"}`, ms(25), ms(30)),
				mkHTTP("mock-2", "GET", "/use", "Bearer abcd1234", "", `{}`, ms(40), ms(45)),
			}
			step2a := func(openCalls []OverlapOpenCall, _ []OverlapFixedCall, _ []*models.TestCase) map[int32]int {
				out := map[int32]int{}
				for _, oc := range openCalls {
					if oc.Mock.Name == "mock-2" {
						out[oc.MockIdx] = 0
					}
				}
				return out
			}
			p := runPlan(t, cases, mocks, nil, step2a)
			p.overlap.ensureMockIndex()
			if got := p.overlap.forcedOwnerOf(int(p.overlap.mockIdxByName["mock-1"])); got != 0 {
				t.Fatalf("exact 8-char token forcedOwner = %d; want 0", got)
			}
		})
	})

	// 5. Multi-hop chain (A -> B -> C) + Step (1) re-run cascade + real on-disk
	// mocks.yaml round-trip (LeavePayloadOnDisk -> models.WithPayloads!).
	t.Run("multihop_chain_and_ondisk_payloads_trigger_step1_rerun", func(t *testing.T) {
		dir := t.TempDir()
		ctx := context.Background()
		t1 := tmplCase(1, "shop.test", http.MethodGet, "/flow?id=1", nil, "", recorded(200, nil, "1", nil))
		t2 := tmplCase(2, "shop.test", http.MethodGet, "/flow?id=2", nil, "", recorded(200, nil, "2", nil))
		t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(100)
		t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(5), ms(105)
		cases := []*models.TestCase{t1, t2}

		ys := mockdb.New(zap.NewNop(), dir, "mocks")
		raw := []*models.Mock{
			// A1 (open) returns tokA1 -> carried by B1 (open)
			mkHTTP("", "POST", "/stepA", "", "", `{"t":"tok-hopA-11111111"}`, ms(10), ms(15)),
			// A2 (open, no token chain) -> must be forced to T2 by Step 1 re-run!
			mkHTTP("", "POST", "/stepA", "", "", `{"t":"tok-hopA-22222222"}`, ms(12), ms(17)),
			// B1 (open) carries tokA1 and returns tokB1 -> carried by C1 (fixed to T1)
			mkHTTP("", "POST", "/stepB", "Bearer tok-hopA-11111111", "", `{"t":"tok-hopB-11111111"}`, ms(25), ms(30)),
			// C1 (fixed to T1) carries tokB1
			mkHTTP("", "GET", "/stepC?u=1", "Bearer tok-hopB-11111111", "", `{"done":1}`, ms(40), ms(45)),
		}
		for _, m := range raw {
			if err := ys.InsertMock(ctx, m, "ts-chain"); err != nil {
				t.Fatalf("InsertMock: %v", err)
			}
		}
		if err := ys.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		// Load via IndexTestSetMocks so payloads are parked on disk (LeavePayloadOnDisk)!
		set, err := ys.IndexTestSetMocks(models.WithOverlapRanges(ctx, models.OverlapRangesOf(cases)), "ts-chain", models.BaseTime, time.Now(), nil, nil)
		if err != nil {
			t.Fatalf("IndexTestSetMocks: %v", err)
		}
		loaded := append(append([]*models.Mock(nil), set.Filtered...), set.Unfiltered...)
		byReq := make(map[int64]string, len(loaded))
		for _, mk := range loaded {
			if !mk.PayloadOnDisk() {
				t.Fatalf("expected mock %s payload on disk from IndexTestSetMocks", mk.Name)
			}
			byReq[mk.Spec.ReqTimestampMock.UnixNano()] = mk.Name
		}
		nA1 := byReq[ms(10).UnixNano()]
		nA2 := byReq[ms(12).UnixNano()]
		nB1 := byReq[ms(25).UnixNano()]
		nC1 := byReq[ms(40).UnixNano()]

		step2a := func(openCalls []OverlapOpenCall, _ []OverlapFixedCall, _ []*models.TestCase) map[int32]int {
			out := map[int32]int{}
			for _, oc := range openCalls {
				if oc.Mock.Name == nC1 {
					out[oc.MockIdx] = 0
				}
			}
			return out
		}
		mappingCounts := map[string][]models.MockEntry{
			t1.Name: {{Name: nA1}, {Name: nB1}, {Name: nC1}},
			t2.Name: {{Name: nA2}},
		}
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("ts-chain", cases, "test", nil, set.Filtered, set.Unfiltered)
		p := newExactPlanWithExcluded(wm, worker, nil, set.Filtered, set.Unfiltered)
		p.overlapAnswerEvidence = step2a
		r.exact = p
		r.planOverlapCandidatesWithCounts("ts-chain", cases, nil, true, mappingCounts, set.Filtered, set.Unfiltered)

		p.overlap.ensureMockIndex()
		want := map[string]int32{nA1: 0, nB1: 0, nC1: 0, nA2: 1}
		for mName, wantOwner := range want {
			idx := p.overlap.mockIdxByName[mName]
			if got := p.overlap.forcedOwnerOf(int(idx)); got != wantOwner {
				t.Fatalf("%s forcedOwner = %d; want %d (multihop + Step 1 cascade + on-disk payload)", mName, got, wantOwner)
			}
		}
	})

	// 6. Cross-protocol (PostgreSQL v3): INSERT RETURNING UUID -> later SELECT WHERE token = UUID.
	t.Run("postgres_v3_returned_uuid_in_later_query", func(t *testing.T) {
		t1 := tmplCase(1, "shop.test", http.MethodPost, "/pg?id=1", nil, "", recorded(200, nil, "1", nil))
		t2 := tmplCase(2, "shop.test", http.MethodPost, "/pg?id=2", nil, "", recorded(200, nil, "2", nil))
		t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(100)
		t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(5), ms(105)
		cases := []*models.TestCase{t1, t2}

		uuid1 := "550e8400-e29b-41d4-a716-446655440001"
		uuid2 := "550e8400-e29b-41d4-a716-446655440002"
		mkPG := func(name, sql string, bind []models.PostgresV3Cell, rowVal string, reqT, resT time.Time) *models.Mock {
			var rows []models.PostgresV3Cells
			if rowVal != "" {
				rows = []models.PostgresV3Cells{{models.NewValueCell(rowVal)}}
			}
			return &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.PostgresV3,
				Name:    name,
				Spec: models.MockSpec{
					Metadata: map[string]string{"type": "mocks", "lifetime": "perTest"},
					PostgresV3: &models.PostgresV3Spec{
						Type: models.PostgresV3TypeQuery,
						Query: &models.PostgresV3QuerySpec{
							SQLNormalized: sql,
							BindValues:    bind,
							Response:      &models.PostgresV3Response{Rows: rows},
						},
					},
					ReqTimestampMock: reqT,
					ResTimestampMock: resT,
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
			}
		}
		m1 := mkPG("mock-1", "INSERT INTO sessions VALUES ($1) RETURNING id", nil, uuid1, ms(10), ms(15))
		m2 := mkPG("mock-2", "INSERT INTO sessions VALUES ($1) RETURNING id", nil, uuid2, ms(12), ms(17))
		m3 := mkPG("mock-3", "SELECT * FROM items WHERE session_id = $1 AND u = 1", models.PostgresV3Cells{models.NewValueCell(uuid1)}, "ok", ms(30), ms(35))
		m4 := mkPG("mock-4", "SELECT * FROM items WHERE session_id = $1 AND u = 2", models.PostgresV3Cells{models.NewValueCell(uuid2)}, "ok", ms(32), ms(37))
		mocks := []*models.Mock{m1, m2, m3, m4}

		step2a := func(openCalls []OverlapOpenCall, _ []OverlapFixedCall, _ []*models.TestCase) map[int32]int {
			out := map[int32]int{}
			for _, oc := range openCalls {
				switch oc.Mock.Name {
				case "mock-3":
					out[oc.MockIdx] = 0
				case "mock-4":
					out[oc.MockIdx] = 1
				}
			}
			return out
		}
		p := runPlan(t, cases, mocks, nil, step2a)
		p.overlap.ensureMockIndex()
		if got := p.overlap.forcedOwnerOf(int(p.overlap.mockIdxByName["mock-1"])); got != 0 {
			t.Fatalf("pg mock-1 forcedOwner = %d; want 0", got)
		}
		if got := p.overlap.forcedOwnerOf(int(p.overlap.mockIdxByName["mock-2"])); got != 1 {
			t.Fatalf("pg mock-2 forcedOwner = %d; want 1", got)
		}
	})

	// 7. Bounds guard: component exceeding overlapTokenMaxComponentCalls returns
	// nil cleanly (falls back to today, never refuses).
	t.Run("bounds_guard_exceeding_max_calls_returns_nil", func(t *testing.T) {
		openCalls := make([]OverlapOpenCall, overlapTokenMaxComponentCalls)
		fixedCalls := []OverlapFixedCall{{MockIdx: int32(overlapTokenMaxComponentCalls)}}
		if got := resolveOverlapTokenChain(openCalls, fixedCalls, nil); len(got) != 0 {
			t.Fatalf("exceeded component call bound returned %v; want nil/empty", got)
		}
	})

	// 8. Inbound request sources (odd form key, URL percent-encoding, JSON
	// escape, gRPC second chunk, earlier write read back): every one MUST reject
	// attributing A via that token.
	t.Run("inbound_sources_and_earlier_write_rejected", func(t *testing.T) {
		tok := "tok-inbound-src-12345678"
		makeBase := func() (*models.TestCase, *models.TestCase, []*models.Mock, OverlapAnswerEvidenceResolver) {
			t1 := tmplCase(1, "shop.test", http.MethodPost, "/go", nil, "", recorded(200, nil, "1", nil))
			t2 := tmplCase(2, "shop.test", http.MethodPost, "/go", nil, "", recorded(200, nil, "2", nil))
			t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(100)
			t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(5), ms(105)
			m1 := mkHTTP("mock-1", "POST", "/token", "", "", `{"access_token":"`+tok+`"}`, ms(20), ms(25))
			m2 := mkHTTP("mock-2", "GET", "/me", "Bearer "+tok, "", `{"user":1}`, ms(40), ms(45))
			step2a := func(openCalls []OverlapOpenCall, _ []OverlapFixedCall, _ []*models.TestCase) map[int32]int {
				out := map[int32]int{}
				for _, oc := range openCalls {
					if oc.Mock.Name == "mock-2" {
						out[oc.MockIdx] = 0
					}
				}
				return out
			}
			return t1, t2, []*models.Mock{m1, m2}, step2a
		}

		cases := []struct {
			name  string
			setup func(t1, t2 *models.TestCase, mocks *[]*models.Mock)
		}{
			{
				name: "form_odd_key",
				setup: func(t1, _ *models.TestCase, _ *[]*models.Mock) {
					t1.HTTPReq.Form = []models.FormData{{Key: tok, Values: []string{"1"}}}
				},
			},
			{
				name: "url_percent_encoded",
				setup: func(t1, _ *models.TestCase, _ *[]*models.Mock) {
					t1.HTTPReq.URL = "/go?next=%2F" + tok + "%2Fdone"
				},
			},
			{
				name: "json_escaped_body",
				setup: func(t1, _ *models.TestCase, _ *[]*models.Mock) {
					t1.HTTPReq.Body = `{"v":"tok\u002dinbound\u002dsrc\u002d12345678"}`
				},
			},
			{
				name: "grpc_second_chunk",
				setup: func(_, t2 *models.TestCase, _ *[]*models.Mock) {
					t2.GrpcReq.AdditionalMessages = []models.GrpcLengthPrefixedMessage{{DecodedData: `{"seed":"` + tok + `"}`}}
				},
			},
			{
				name: "written_earlier_and_read_back",
				setup: func(_, _ *models.TestCase, mocks *[]*models.Mock) {
					mWrite := mkHTTP("mock-0", "POST", "/store", "", `{"val":"`+tok+`"}`, `{"saved":true}`, ms(10), ms(12))
					*mocks = append([]*models.Mock{mWrite}, *mocks...)
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t1, t2, mocks, step2a := makeBase()
				tc.setup(t1, t2, &mocks)
				p := runPlan(t, []*models.TestCase{t1, t2}, mocks, nil, step2a)
				p.overlap.ensureMockIndex()
				if got := p.overlap.forcedOwnerOf(int(p.overlap.mockIdxByName["mock-1"])); got >= 0 {
					t.Fatalf("%s: mock-1 forcedOwner = %d; want < 0 (rejected)", tc.name, got)
				}
			})
		}
	})

	// 9. Incomplete knowledge (cut/over-cap body, one invalid UTF-8 byte,
	// malformed JSON answer, nil test, missing ResTimestampMock) -> conservative
	// bail-out (zero picks for the component, never partial or wrong).
	t.Run("incomplete_knowledge_bails_out_conservatively", func(t *testing.T) {
		tok := "tok-incomplete-99999999"
		makePair := func() (*models.TestCase, *models.TestCase, *models.Mock, *models.Mock) {
			t1 := tmplCase(1, "shop.test", http.MethodGet, "/go?u=1", nil, "", recorded(200, nil, "1", nil))
			t2 := tmplCase(2, "shop.test", http.MethodGet, "/go?u=2", nil, "", recorded(200, nil, "2", nil))
			t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(100)
			t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(5), ms(105)
			m1 := mkHTTP("mock-1", "POST", "/token", "", "", `{"access_token":"`+tok+`"}`, ms(10), ms(15))
			m2 := mkHTTP("mock-2", "GET", "/me", "Bearer "+tok, "", `{"user":1}`, ms(30), ms(35))
			return t1, t2, m1, m2
		}

		// 9a. 1 MB inbound test body (exceeds per-mock byte cap) -> bail out.
		{
			t1, t2, m1, m2 := makePair()
			t2.HTTPReq.Body = strings.Repeat("a", 1024*1024) + " " + tok
			got := resolveOverlapTokenChain(
				[]OverlapOpenCall{{MockIdx: 0, Mock: m1, FitTestIdxs: []int{0, 1}}},
				[]OverlapFixedCall{{MockIdx: 1, Mock: m2, TestIdx: 0}},
				[]*models.TestCase{t1, t2},
			)
			if len(got) != 0 {
				t.Fatalf("1MB inbound body returned %v; want nil", got)
			}
		}
		// 9b. One invalid UTF-8 byte in inbound body -> bail out.
		{
			t1, t2, m1, m2 := makePair()
			t1.HTTPReq.Body = "hello\xffworld"
			got := resolveOverlapTokenChain(
				[]OverlapOpenCall{{MockIdx: 0, Mock: m1, FitTestIdxs: []int{0, 1}}},
				[]OverlapFixedCall{{MockIdx: 1, Mock: m2, TestIdx: 0}},
				[]*models.TestCase{t1, t2},
			)
			if len(got) != 0 {
				t.Fatalf("invalid UTF-8 inbound body returned %v; want nil", got)
			}
		}
		// 9c. Malformed/cut JSON response on another call in component -> bail out.
		{
			t1, t2, m1, m2 := makePair()
			mBad := mkHTTP("mock-3", "POST", "/other", "", "", `{"access_token":"`+tok, ms(11), ms(16))
			got := resolveOverlapTokenChain(
				[]OverlapOpenCall{
					{MockIdx: 0, Mock: m1, FitTestIdxs: []int{0, 1}},
					{MockIdx: 2, Mock: mBad, FitTestIdxs: []int{0, 1}},
				},
				[]OverlapFixedCall{{MockIdx: 1, Mock: m2, TestIdx: 0}},
				[]*models.TestCase{t1, t2},
			)
			if len(got) != 0 {
				t.Fatalf("cut JSON response returned %v; want nil", got)
			}
		}
		// 9d. Missing ResTimestampMock on producer A -> rejected (never guesses B.reqAt > A.resAt).
		{
			t1, t2, m1, m2 := makePair()
			m1.Spec.ResTimestampMock = time.Time{}
			got := resolveOverlapTokenChain(
				[]OverlapOpenCall{{MockIdx: 0, Mock: m1, FitTestIdxs: []int{0, 1}}},
				[]OverlapFixedCall{{MockIdx: 1, Mock: m2, TestIdx: 0}},
				[]*models.TestCase{t1, t2},
			)
			if len(got) != 0 {
				t.Fatalf("missing ResTimestampMock returned %v; want nil", got)
			}
		}
		// 9e. Nil test in componentTests -> bail out.
		{
			t1, _, m1, m2 := makePair()
			got := resolveOverlapTokenChain(
				[]OverlapOpenCall{{MockIdx: 0, Mock: m1, FitTestIdxs: []int{0, 1}}},
				[]OverlapFixedCall{{MockIdx: 1, Mock: m2, TestIdx: 0}},
				[]*models.TestCase{t1, nil},
			)
			if len(got) != 0 {
				t.Fatalf("nil test returned %v; want nil", got)
			}
		}
		// 9f. 10,000 small strings in one response (exceeds token cap) -> bail out cleanly.
		{
			t1, t2, m1, m2 := makePair()
			var b strings.Builder
			for i := 0; i < 10000; i++ {
				fmt.Fprintf(&b, "tok-%08d ", i)
			}
			mBig := mkHTTP("mock-3", "GET", "/many", "", "", b.String(), ms(11), ms(16))
			mBig.Spec.HTTPResp.Header["Content-Type"] = "text/plain"
			got := resolveOverlapTokenChain(
				[]OverlapOpenCall{
					{MockIdx: 0, Mock: m1, FitTestIdxs: []int{0, 1}},
					{MockIdx: 2, Mock: mBig, FitTestIdxs: []int{0, 1}},
				},
				[]OverlapFixedCall{{MockIdx: 1, Mock: m2, TestIdx: 0}},
				[]*models.TestCase{t1, t2},
			)
			if len(got) != 0 {
				t.Fatalf("10,000-token response returned %v; want nil", got)
			}
		}
	})
}

// TestOverlapTokenChain_RunTestSet_EndToEnd verifies through Replayer.RunTestSet
// + real MockManager + real strict HTTP parser (KEPLOY_PROVEN=0 and 1) that two
// overlapping tests issuing identical POST /token calls (which return different
// access_tokens used in each test's later /me?user=i call) each receive their
// own token and pass cleanly even when windows overlap identically.
func TestOverlapTokenChain_RunTestSet_EndToEnd(t *testing.T) {
	const host = "overlap-token.local"
	for _, proven := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			base := time.Date(2026, 12, 25, 16, 10, 0, 0, time.UTC)
			ms := func(v float64) time.Time { return base.Add(time.Duration(v * float64(time.Millisecond))) }

			var instr *realExactHTTPInstr
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					from := r.URL.Query().Get("from")
					status, tokBody, err := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/oauth/token", `grant_type=client_credentials`)
					if err != nil || status != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("tok_err:%d:%v", status, err))
						return
					}
					// Use the token body in a second call to /me?user=<from>.
					status2, meBody, err2 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/me?user="+from, tokBody)
					if err2 != nil || status2 != http.StatusOK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("me_err:%d:%v", status2, err2))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, tokBody+"|"+meBody)
				})
			})

			tok1 := "tok-e2e-alpha-11111111"
			tok2 := "tok-e2e-beta-22222222"
			t1 := tmplCase(1, app.addr, http.MethodGet, "/token?from=1", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"access_token":"`+tok1+`"}|{"user":"1"}`, nil))
			t2 := tmplCase(2, app.addr, http.MethodGet, "/token?from=2", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"access_token":"`+tok2+`"}|{"user":"2"}`, nil))
			// Deliberately make T2's /token call happen BEFORE T1's /token call,
			// while T1 starts first and both windows cover both /token calls!
			// Without Step (2b), T1 runs first and grabs mock-1 (tok2) -> FAILS!
			t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(100)
			t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(5), ms(105)
			cases := []*models.TestCase{t1, t2}

			mk := func(name, path, reqBody, respBody string, at, res time.Time) *models.Mock {
				m := recordedHTTPPostMock(name, host, path, reqBody, respBody, at)
				m.Spec.ResTimestampMock = res
				return m
			}
			mocks := []*models.Mock{
				mk("mock-1", "/oauth/token", `grant_type=client_credentials`, `{"access_token":"`+tok2+`"}`, ms(10), ms(15)),
				mk("mock-2", "/oauth/token", `grant_type=client_credentials`, `{"access_token":"`+tok1+`"}`, ms(12), ms(17)),
				// /me?user=1 only fits T1? Put it at 30ms (inside both), and put /me?user=2 at 102ms (only inside T2!) so Step 1 forces mock-4->T2, leaving mock-3->T1?
				// Even cleaner: T1 has cap=2, T2 has cap=2; mock-3 at 2ms (only fits T1!) or mock-4 at 102ms (only fits T2!).
				// Wait: mock-4 at 102ms ONLY fits T2; mock-3 at 30ms fits both, so let's make mock-3 at 98ms and T2 [5,120] while T1 [0,100], and a 3rd call at 2ms only fits T1!
				// Simplest exact test: T1 [0, 100] cap=2, T2 [10, 120] cap=2.
				// mock-1 (tok2) at [15,20], mock-2 (tok1) at [22,27] — BOTH inside [10,100] (ambiguous to Step 1!).
				// mock-3 (/me?user=1 carrying tok1) at [30,35] — fits both, but mock-4 (/me?user=2 carrying tok2) at [105,110] ONLY fits T2!
				// Wait: Step 1 forces mock-4 -> T2! Then Step 2b sees tok2 in mock-4 (fixed to T2) -> forces mock-1 -> T2!
				// Then Step 1 re-runs (T2 now has 0 remaining cap!) -> forces BOTH mock-2 -> T1 AND mock-3 -> T1!
				mk("mock-3", "/me?user=1", `{"access_token":"`+tok1+`"}`, `{"user":"1"}`, ms(30), ms(35)),
				mk("mock-4", "/me?user=2", `{"access_token":"`+tok2+`"}`, `{"user":"2"}`, ms(105), ms(110)),
			}
			t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(100)
			t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(10), ms(120)
			mocks[0].Spec.ReqTimestampMock, mocks[0].Spec.ResTimestampMock = ms(15), ms(20)
			mocks[1].Spec.ReqTimestampMock, mocks[1].Spec.ResTimestampMock = ms(22), ms(27)

			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &prMockDB{filtered: mocks}
			h.r.mappingDB = &shMappingDB{
				prMappingDB: &prMappingDB{},
				mapping: &models.Mapping{
					TestSetID: "test-set-0",
					Source:    models.MappingSourceKeployTest,
					TestCases: []models.MappedTestCase{
						{ID: t1.Name, Mocks: []models.MockEntry{{Name: "mock-1"}, {Name: "mock-3"}}},
						{ID: t2.Name, Mocks: []models.MockEntry{{Name: "mock-2"}, {Name: "mock-4"}}},
					},
				},
			}
			instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			t.Cleanup(func() { instr.mm.Close() })
			instr.cases = cases
			h.r.instrumentation = instr
			h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

			h.run(t)

			for _, tc := range cases {
				res := h.result(t, tc.Name)
				if res.Status != models.TestStatusPassed {
					t.Fatalf("%s failed: status=%s body=%q unconsumed=%+v",
						tc.Name, res.Status, res.Res.Body, res.FailureInfo.UnconsumedMocks)
				}
			}
		})
	}
}

// TestOverlapTokenChain_SkipsDeliveriesAndAnswerPlaced verifies that Step (2b)
// never picks message deliveries (IsMessageDelivery, e.g. SQS ReceiveMessage)
// or answer-placed pops (IsAnswerPlaced, e.g. Redis BRPOP), even when a later
// fixed request carries a unique token from the delivery body.
func TestOverlapTokenChain_SkipsDeliveriesAndAnswerPlaced(t *testing.T) {
	base := time.Date(2026, 12, 26, 3, 50, 0, 0, time.UTC)
	ms := func(v float64) time.Time { return base.Add(time.Duration(v * float64(time.Millisecond))) }

	t1 := tmplCase(1, "app.local", http.MethodGet, "/a", nil, "", recorded(200, nil, "ok", nil))
	t2 := tmplCase(2, "app.local", http.MethodGet, "/b", nil, "", recorded(200, nil, "ok", nil))
	t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(100)
	t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(10), ms(120)
	tests := []*models.TestCase{t1, t2}

	t.Run("sqs_message_delivery_never_picked", func(t *testing.T) {
		const msgTok = "sqs-job-token-99887766"
		mSQS := recordedHTTPPostMock("mock-sqs", "sqs.us-east-1.local", "/queue?Action=ReceiveMessage",
			`Action=ReceiveMessage&MaxNumberOfMessages=1`,
			`<ReceiveMessageResponse><ReceiveMessageResult><Message><Body>`+msgTok+`</Body></Message></ReceiveMessageResult></ReceiveMessageResponse>`,
			ms(20))
		mSQS.Spec.ResTimestampMock = ms(25)
		mSQS.TestModeInfo.Lifetime = models.LifetimePerTest
		if !models.IsMessageDelivery(mSQS) {
			t.Fatalf("test setup: expected mSQS to satisfy models.IsMessageDelivery")
		}
		mLater := recordedHTTPPostMock("mock-later", "api.local", "/ack", `{"tok":"`+msgTok+`"}`, `{"ok":true}`, ms(40))
		mLater.Spec.ResTimestampMock = ms(45)

		picks := resolveOverlapTokenChain(
			[]OverlapOpenCall{{MockIdx: 0, Mock: mSQS, FitTestIdxs: []int{0, 1}}},
			[]OverlapFixedCall{{MockIdx: 1, Mock: mLater, TestIdx: 1}},
			tests,
		)
		if len(picks) != 0 {
			t.Fatalf("expected Step 2b to skip IsMessageDelivery mock-sqs, got picks=%v", picks)
		}
	})

	t.Run("answer_placed_pop_never_picked", func(t *testing.T) {
		const popTok = "brpop-job-token-55443322"
		unregister := models.RegisterAnswerPlaced(models.HTTP, func(m *models.Mock) bool {
			return m != nil && m.Spec.Metadata["operation"] == "Step2bAnswerPlacedPop"
		})
		t.Cleanup(unregister)

		mPop := recordedHTTPPostMock("mock-pop", "redis.local", "/brpop", `{"q":"jobs"}`, `{"job":"`+popTok+`"}`, ms(20))
		mPop.Spec.Metadata["operation"] = "Step2bAnswerPlacedPop"
		mPop.Spec.ResTimestampMock = ms(25)
		if !models.IsAnswerPlaced(mPop) {
			t.Fatalf("test setup: expected mPop to satisfy models.IsAnswerPlaced")
		}
		mLater := recordedHTTPPostMock("mock-later", "api.local", "/ack", `{"tok":"`+popTok+`"}`, `{"ok":true}`, ms(40))
		mLater.Spec.ResTimestampMock = ms(45)

		picks := resolveOverlapTokenChain(
			[]OverlapOpenCall{{MockIdx: 0, Mock: mPop, FitTestIdxs: []int{0, 1}}},
			[]OverlapFixedCall{{MockIdx: 1, Mock: mLater, TestIdx: 1}},
			tests,
		)
		if len(picks) != 0 {
			t.Fatalf("expected Step 2b to skip IsAnswerPlaced mock-pop, got picks=%v", picks)
		}
	})
}

// TestOverlapTokenChain_RunTestSet_SingleSelectedOnly replays ONLY ONE test of
// an overlapping pair (with and without mappings.yaml, KEPLOY_PROVEN=0 and 1)
// and verifies the selected test receives its own chained token answer (never
// the unselected neighbour's answer).
func TestOverlapTokenChain_RunTestSet_SingleSelectedOnly(t *testing.T) {
	const host = "auth-single.local"
	base := time.Date(2026, 12, 26, 3, 55, 0, 0, time.UTC)
	ms := func(v float64) time.Time { return base.Add(time.Duration(v * float64(time.Millisecond))) }

	for _, proven := range []string{"0", "1"} {
		for _, withMap := range []bool{false, true} {
			label := fmt.Sprintf("proven=%s/withmap=%v", proven, withMap)
			t.Run(label, func(t *testing.T) {
				t.Setenv(provenswitch.Env, proven)
				var instr *realExactHTTPInstr
				app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
					mux.HandleFunc("/checkout", func(w http.ResponseWriter, r *http.Request) {
						a.record(r)
						who := r.URL.Query().Get("from")
						s1, tokBody, e1 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/oauth/token", `grant_type=client_credentials`)
						if e1 != nil || s1 != http.StatusOK {
							w.WriteHeader(http.StatusBadGateway)
							_, _ = io.WriteString(w, fmt.Sprintf("token err %d/%v", s1, e1))
							return
						}
						s2, meBody, e2 := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/me?user="+who, tokBody)
						if e2 != nil || s2 != http.StatusOK {
							w.WriteHeader(http.StatusBadGateway)
							_, _ = io.WriteString(w, fmt.Sprintf("me err %d/%v", s2, e2))
							return
						}
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusOK)
						_, _ = io.WriteString(w, tokBody+"|"+meBody)
					})
				})

				const (
					tok1 = "tok-single-alpha-11111111"
					tok2 = "tok-single-beta-22222222"
				)
				wantBody2 := `{"access_token":"` + tok2 + `"}|{"user":"2"}`
				t1 := tmplCase(1, app.addr, http.MethodGet, "/checkout?from=1", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"access_token":"`+tok1+`"}|{"user":"1"}`, nil))
				t2 := tmplCase(2, app.addr, http.MethodGet, "/checkout?from=2", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, wantBody2, nil))
				t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(100)
				t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(10), ms(120)
				cases := []*models.TestCase{t1, t2}

				mk := func(name, path, reqBody, respBody string, at, res time.Time) *models.Mock {
					m := recordedHTTPPostMock(name, host, path, reqBody, respBody, at)
					m.Spec.ResTimestampMock = res
					return m
				}
				// mock-1 (tok1) was recorded BEFORE mock-2 (tok2), both inside [10,100].
				// Selecting ONLY t2 (test-2) must still serve mock-2 (tok2) to t2, NEVER mock-1 (tok1)!
				mocks := []*models.Mock{
					mk("mock-1", "/oauth/token", `grant_type=client_credentials`, `{"access_token":"`+tok1+`"}`, ms(15), ms(20)),
					mk("mock-2", "/oauth/token", `grant_type=client_credentials`, `{"access_token":"`+tok2+`"}`, ms(22), ms(27)),
					mk("mock-3", "/me?user=1", `{"access_token":"`+tok1+`"}`, `{"user":"1"}`, ms(30), ms(35)),
					mk("mock-4", "/me?user=2", `{"access_token":"`+tok2+`"}`, `{"user":"2"}`, ms(105), ms(110)),
				}

				h := newTmplHarness(t, &tmplConf{}, cases, nil)
				h.r.config.Test.SelectedTests = map[string][]string{"test-set-0": {t2.Name}}
				h.r.mockDB = &prMockDB{filtered: mocks}
				if withMap {
					h.r.mappingDB = &shMappingDB{
						prMappingDB: &prMappingDB{},
						mapping: &models.Mapping{
							TestSetID: "test-set-0",
							Source:    models.MappingSourceKeployTest,
							TestCases: []models.MappedTestCase{
								{ID: t1.Name, Mocks: []models.MockEntry{{Name: "mock-1"}, {Name: "mock-3"}}},
								{ID: t2.Name, Mocks: []models.MockEntry{{Name: "mock-2"}, {Name: "mock-4"}}},
							},
						},
					}
				}
				instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
				t.Cleanup(func() { instr.mm.Close() })
				instr.cases = cases
				h.r.instrumentation = instr
				h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

				h.run(t)

				res := h.result(t, t2.Name)
				if res.Status != models.TestStatusPassed || res.Res.Body != wantBody2 {
					t.Fatalf("%s (%s): status=%s body=%q want=%q unconsumed=%+v",
						t2.Name, label, res.Status, res.Res.Body, wantBody2, res.FailureInfo.UnconsumedMocks)
				}
			})
		}
	}
}
