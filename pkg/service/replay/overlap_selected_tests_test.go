package replay

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/proxy"
	genericInt "go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	mysqlReplayer "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	mysqlConnPhase "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/conn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// makeOrdersPairData builds n overlapping pairs of recorded tests and mocks:
//   - odd test  post-orders-(2k-1): [base+k*1s + 0ms,   base+k*1s + 101ms], 1 call mock-(3k-3) @ +11ms {"at":sec}   -> {"value":"<3k-2>"}
//   - even test post-orders-(2k):   [base+k*1s + 32ms,  base+k*1s + 253ms], 2 calls:
//   - mock-(3k-2) @ +63ms  {"at":sec}   -> {"value":"<3k-1>"} (inside both odd & even)
//   - mock-(3k-1) @ +203ms {"at":sec+1} -> {"value":"<3k>"}   (solely inside even)
func makeOrdersPairData(addr, host string, n int) ([]*models.TestCase, []*models.Mock) {
	base := time.Date(2026, 12, 25, 10, 29, 40, 879_471_581, time.UTC)
	cases := make([]*models.TestCase, 0, 2*n)
	mocks := make([]*models.Mock, 0, 3*n)
	for k := 0; k < n; k++ {
		t0 := base.Add(time.Duration(k) * time.Second)
		sec := t0.Unix()

		oddNum := 2*k + 1
		evenNum := 2*k + 2
		v1 := 3*k + 1
		v2 := 3*k + 2
		v3 := 3*k + 3

		oddBody := fmt.Sprintf(`{"answer":"%d"}`, v1)
		tcOdd := tmplCase(oddNum, addr, http.MethodPost, "/orders", map[string]string{
			"Content-Type": "application/json",
			"X-From":       fmt.Sprintf("%d", oddNum),
		}, `{"items":1}`, recorded(200, map[string]string{"Content-Type": "application/json"}, oddBody, nil))
		tcOdd.Name = fmt.Sprintf("post-orders-%d", oddNum)
		tcOdd.HTTPReq.Timestamp = t0
		tcOdd.HTTPResp.Timestamp = t0.Add(101 * time.Millisecond)

		evenBody := fmt.Sprintf(`{"answer":"%d %d"}`, v2, v3)
		tcEven := tmplCase(evenNum, addr, http.MethodPost, "/orders", map[string]string{
			"Content-Type": "application/json",
			"X-From":       fmt.Sprintf("%d", evenNum),
		}, `{"items":2}`, recorded(200, map[string]string{"Content-Type": "application/json"}, evenBody, nil))
		tcEven.Name = fmt.Sprintf("post-orders-%d", evenNum)
		tcEven.HTTPReq.Timestamp = t0.Add(32 * time.Millisecond)
		tcEven.HTTPResp.Timestamp = t0.Add(253 * time.Millisecond)

		cases = append(cases, tcOdd, tcEven)

		m0 := recordedHTTPPostMock(
			fmt.Sprintf("mock-%d", 3*k),
			host, "/marks",
			fmt.Sprintf(`{"at":%d}`, sec),
			fmt.Sprintf(`{"value":"%d"}`, v1),
			t0.Add(11*time.Millisecond),
		)
		m1 := recordedHTTPPostMock(
			fmt.Sprintf("mock-%d", 3*k+1),
			host, "/marks",
			fmt.Sprintf(`{"at":%d}`, sec),
			fmt.Sprintf(`{"value":"%d"}`, v2),
			t0.Add(63*time.Millisecond),
		)
		m2 := recordedHTTPPostMock(
			fmt.Sprintf("mock-%d", 3*k+2),
			host, "/marks",
			fmt.Sprintf(`{"at":%d}`, sec+1),
			fmt.Sprintf(`{"value":"%d"}`, v3),
			t0.Add(203*time.Millisecond),
		)
		mocks = append(mocks, m0, m1, m2)
	}
	return cases, mocks
}

// newOrdersTestApp creates an in-process HTTP server with a /orders handler:
// reads {"items":N}, calls POST /marks N times with the SAME live Unix second
// (deterministically reproducing the same-second path in real runs), and
// returns {"answer":"<v1> <v2>..."}.
func newOrdersTestApp(t *testing.T, host string, getInstr func() *realExactHTTPInstr, liveSec int64) *tmplApp {
	t.Helper()
	return newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
		mux.HandleFunc("/orders", func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(strings.NewReader(string(raw)))
			a.record(r)
			var req struct {
				Items int `json:"items"`
			}
			_ = json.Unmarshal(raw, &req)
			if req.Items <= 0 {
				req.Items = 1
			}
			vals := make([]string, 0, req.Items)
			for i := 0; i < req.Items; i++ {
				status, body, err := getInstr().callUpstreamPostThroughStrictHTTP(
					r.Context(), host, "/marks", fmt.Sprintf(`{"at":%d}`, liveSec),
				)
				if err != nil {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, "upstream_refused:"+err.Error())
					return
				}
				if status != http.StatusOK {
					w.WriteHeader(status)
					_, _ = io.WriteString(w, body)
					return
				}
				var out struct {
					Value string `json:"value"`
				}
				_ = json.Unmarshal([]byte(body), &out)
				vals = append(vals, out.Value)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, fmt.Sprintf(`{"answer":"%s"}`, strings.Join(vals, " ")))
		})
	})
}

func runOrdersHarnessWithIgnored(
	t *testing.T,
	cases []*models.TestCase,
	mocks []*models.Mock,
	selected []string,
	ignored []string,
	mapping *models.Mapping,
	instr *realExactHTTPInstr,
) *tmplHarness {
	t.Helper()
	h := newTmplHarness(t, &tmplConf{}, cases, nil)
	h.r.mockDB = &prMockDB{filtered: mocks}
	h.r.mappingDB = &shMappingDB{prMappingDB: &prMappingDB{}, mapping: mapping}
	if len(selected) > 0 {
		h.r.config.Test.SelectedTests = map[string][]string{"test-set-0": selected}
	}
	if len(ignored) > 0 {
		h.r.config.Test.IgnoredTests = map[string][]string{"test-set-0": ignored}
	}
	instr.cases = cases
	h.r.instrumentation = instr
	h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)
	h.run(t)
	return h
}

func runOrdersHarness(
	t *testing.T,
	cases []*models.TestCase,
	mocks []*models.Mock,
	selected []string,
	mapping *models.Mapping,
	instr *realExactHTTPInstr,
) *tmplHarness {
	return runOrdersHarnessWithIgnored(t, cases, mocks, selected, nil, mapping, instr)
}

func assertNoOutOfWindowOffered(t *testing.T, p *exactPlan, tc *models.TestCase, mockAt map[string]time.Time) {
	t.Helper()
	if p == nil {
		return
	}
	w := models.RecordedWindow(tc)
	offered := append(append([]string(nil), p.ownedServing(tc.Name)...), p.concurrentServing(tc.Name)...)
	for _, name := range offered {
		at, ok := mockAt[name]
		if !ok {
			continue
		}
		if at.Before(w.Start) || at.After(w.End) {
			t.Errorf("%s offered out-of-window mock %q (at=%s, window=[%s, %s]); full offered=%v",
				tc.Name, name, at.Format(time.RFC3339Nano), w.Start.Format(time.RFC3339Nano), w.End.Format(time.RFC3339Nano), offered)
		}
	}
}

// TestSelectedOverlap_OneOfPair_Orders verifies overlapping pairs (n=1 and n=5)
// where only the 2nd (or 1st) test of each pair is selected via selectedTests
// (partner test YAMLs still present on disk).
// Covers no mappings.yaml, source: keploy test mappings.yaml, and explicit
// record mappings.yaml.
func TestSelectedOverlap_OneOfPair_Orders(t *testing.T) {
	const host = "orders-marks.local"
	liveSec := time.Now().UTC().Unix()

	t.Run("rec_two_no_mappings", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "0")
		var instr *realExactHTTPInstr
		app := newOrdersTestApp(t, host, func() *realExactHTTPInstr { return instr }, liveSec)
		cases, mocks := makeOrdersPairData(app.addr, host, 1)
		mockAt := map[string]time.Time{}
		for _, m := range mocks {
			mockAt[m.Name] = m.Spec.ReqTimestampMock
		}

		// Verify planner level: post-orders-2 must NOT be offered mock-0.
		selCfg := &config.Config{}
		selCfg.Test.SelectedTests = map[string][]string{"test-set-0": {"post-orders-2"}}
		r := &Replayer{logger: zap.NewNop(), config: selCfg, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidates("test-set-0", cases, nil, true, mocks, nil)
		assertNoOutOfWindowOffered(t, p, cases[1], mockAt)

		// Verify full end-to-end replay with real MockManager + HTTP strict parser.
		baseInstr := &prInstr{}
		instr = newRealExactHTTPInstr(baseInstr, true)
		t.Cleanup(func() { instr.mm.Close() })
		h := runOrdersHarness(t, cases, mocks, []string{"post-orders-2"}, nil, instr)

		res := h.result(t, "post-orders-2")
		if res.Status != models.TestStatusPassed {
			t.Fatalf("post-orders-2 failed: status=%s body=%q want=%q",
				res.Status, res.Res.Body, `{"answer":"2 3"}`)
		}
	})

	t.Run("rec_two_keploy_test_mappings", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "0")
		var instr *realExactHTTPInstr
		app := newOrdersTestApp(t, host, func() *realExactHTTPInstr { return instr }, liveSec)
		cases, mocks := makeOrdersPairData(app.addr, host, 1)

		mp := &models.Mapping{
			TestSetID: "test-set-0",
			Source:    models.MappingSourceKeployTest,
			TestCases: []models.MappedTestCase{
				{ID: "post-orders-1", Mocks: []models.MockEntry{{Name: "mock-0", Kind: string(models.HTTP)}}},
				{ID: "post-orders-2", Mocks: []models.MockEntry{{Name: "mock-1", Kind: string(models.HTTP)}, {Name: "mock-2", Kind: string(models.HTTP)}}},
			},
		}
		baseInstr := &prInstr{}
		instr = newRealExactHTTPInstr(baseInstr, true)
		t.Cleanup(func() { instr.mm.Close() })
		h := runOrdersHarness(t, cases, mocks, []string{"post-orders-2"}, mp, instr)

		res := h.result(t, "post-orders-2")
		if res.Status != models.TestStatusPassed {
			t.Fatalf("post-orders-2 (source: keploy test) failed: status=%s body=%q want=%q",
				res.Status, res.Res.Body, `{"answer":"2 3"}`)
		}
	})

	t.Run("rec_two_explicit_record_mappings", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "0")
		var instr *realExactHTTPInstr
		app := newOrdersTestApp(t, host, func() *realExactHTTPInstr { return instr }, liveSec)
		cases, mocks := makeOrdersPairData(app.addr, host, 1)

		mp := &models.Mapping{
			TestSetID: "test-set-0",
			Source:    "",
			TestCases: []models.MappedTestCase{
				{ID: "post-orders-1", Mocks: []models.MockEntry{{Name: "mock-0", Kind: string(models.HTTP)}}},
				{ID: "post-orders-2", Mocks: []models.MockEntry{{Name: "mock-1", Kind: string(models.HTTP)}, {Name: "mock-2", Kind: string(models.HTTP)}}},
			},
		}
		baseInstr := &prInstr{}
		instr = newRealExactHTTPInstr(baseInstr, true)
		t.Cleanup(func() { instr.mm.Close() })
		h := runOrdersHarness(t, cases, mocks, []string{"post-orders-2"}, mp, instr)

		res := h.result(t, "post-orders-2")
		if res.Status != models.TestStatusPassed {
			t.Fatalf("post-orders-2 (explicit mappings.yaml) failed: status=%s body=%q want=%q",
				res.Status, res.Res.Body, `{"answer":"2 3"}`)
		}
	})

	t.Run("rec_small_even_selected", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "0")
		var instr *realExactHTTPInstr
		app := newOrdersTestApp(t, host, func() *realExactHTTPInstr { return instr }, liveSec)
		cases, mocks := makeOrdersPairData(app.addr, host, 5)
		selected := []string{"post-orders-2", "post-orders-4", "post-orders-6", "post-orders-8", "post-orders-10"}

		baseInstr := &prInstr{}
		instr = newRealExactHTTPInstr(baseInstr, true)
		t.Cleanup(func() { instr.mm.Close() })
		h := runOrdersHarness(t, cases, mocks, selected, nil, instr)

		for _, id := range selected {
			res := h.result(t, id)
			if res.Status != models.TestStatusPassed {
				t.Errorf("%s failed: status=%s body=%q", id, res.Status, res.Res.Body)
			}
		}
	})

	t.Run("rec_small_odd_selected_no_post_window_leak", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "0")
		cases, mocks := makeOrdersPairData("127.0.0.1:8080", host, 5)
		mockAt := map[string]time.Time{}
		for _, m := range mocks {
			mockAt[m.Name] = m.Spec.ReqTimestampMock
		}
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidates("test-set-0", cases, nil, true, mocks, nil)

		for k := 0; k < 5; k++ {
			tcOdd := cases[2*k]
			assertNoOutOfWindowOffered(t, p, tcOdd, mockAt)
		}
	})
}

// TestSelectedOverlap_OneOfTen verifies that when 10 overlapping tests form one
// connected overlap component and only 1 test (#5 or #10) is selected, NO
// out-of-window recordings from the 9 unselected tests leak into the selected
// test's candidates, and the selected test gets its own answers end-to-end.
func TestSelectedOverlap_OneOfTen(t *testing.T) {
	const host = "one-of-ten.local"
	liveSec := time.Now().UTC().Unix()

	buildTenChain := func(addr string) ([]*models.TestCase, []*models.Mock, map[string]time.Time) {
		// 10 overlapping tests forming one connected component:
		// T_k (k=1..10): [base+(k-1)*80ms, base+(k-1)*80ms + 110ms] (except T5 & T10
		// extend to +220ms and make 2 calls: call 1 in sec S, call 2 in sec S+1).
		// Every earlier test T_j (j < k-1) ends before T_k starts, and every later
		// test T_j (j > k+1) starts after T_k ends -- all in ONE overlap component!
		base := time.Date(2026, 12, 25, 10, 30, 0, 50_000_000, time.UTC)
		sec := base.Unix()
		cases := make([]*models.TestCase, 0, 10)
		mocks := make([]*models.Mock, 0, 12)
		mockAt := make(map[string]time.Time, 12)
		valSeq := 1
		for k := 1; k <= 10; k++ {
			start := base.Add(time.Duration(k-1) * 80 * time.Millisecond)
			if k == 5 || k == 10 {
				v1, v2 := valSeq, valSeq+1
				valSeq += 2
				tc := tmplCase(k, addr, http.MethodPost, "/orders", map[string]string{
					"Content-Type": "application/json",
					"X-From":       fmt.Sprintf("%d", k),
				}, `{"items":2}`, recorded(200, map[string]string{"Content-Type": "application/json"},
					fmt.Sprintf(`{"answer":"%d %d"}`, v1, v2), nil))
				tc.Name = fmt.Sprintf("test-%d", k)
				tc.HTTPReq.Timestamp = start
				tc.HTTPResp.Timestamp = start.Add(220 * time.Millisecond)
				cases = append(cases, tc)

				m1At := start.Add(20 * time.Millisecond)
				m2At := start.Add(65 * time.Millisecond)
				m1 := recordedHTTPPostMock(fmt.Sprintf("mock-%d-a", k), host, "/marks",
					fmt.Sprintf(`{"at":%d}`, sec), fmt.Sprintf(`{"value":"%d"}`, v1), m1At)
				m2 := recordedHTTPPostMock(fmt.Sprintf("mock-%d-b", k), host, "/marks",
					fmt.Sprintf(`{"at":%d}`, sec+1), fmt.Sprintf(`{"value":"%d"}`, v2), m2At)
				mocks = append(mocks, m1, m2)
				mockAt[m1.Name] = m1At
				mockAt[m2.Name] = m2At
				continue
			}
			v1 := valSeq
			valSeq++
			tc := tmplCase(k, addr, http.MethodPost, "/orders", map[string]string{
				"Content-Type": "application/json",
				"X-From":       fmt.Sprintf("%d", k),
			}, `{"items":1}`, recorded(200, map[string]string{"Content-Type": "application/json"},
				fmt.Sprintf(`{"answer":"%d"}`, v1), nil))
			tc.Name = fmt.Sprintf("test-%d", k)
			tc.HTTPReq.Timestamp = start
			tc.HTTPResp.Timestamp = start.Add(110 * time.Millisecond)
			cases = append(cases, tc)

			mAt := start.Add(10 * time.Millisecond)
			m := recordedHTTPPostMock(fmt.Sprintf("mock-%d", k), host, "/marks",
				fmt.Sprintf(`{"at":%d}`, sec), fmt.Sprintf(`{"value":"%d"}`, v1), mAt)
			mocks = append(mocks, m)
			mockAt[m.Name] = mAt
		}
		return cases, mocks, mockAt
	}

	for _, pick := range []struct {
		name   string
		testID string
		idx    int
	}{
		{name: "only_5_of_10", testID: "test-5", idx: 4},
		{name: "only_10_of_10", testID: "test-10", idx: 9},
	} {
		t.Run(pick.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, "0")
			var instr *realExactHTTPInstr
			app := newOrdersTestApp(t, host, func() *realExactHTTPInstr { return instr }, liveSec)
			cases, mocks, mockAt := buildTenChain(app.addr)

			selCfg := &config.Config{}
			selCfg.Test.SelectedTests = map[string][]string{"test-set-0": {pick.testID}}
			r := &Replayer{logger: zap.NewNop(), config: selCfg, instrumentation: servesConcurrent(true)}
			wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, mocks, nil)
			p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
			r.exact = p
			r.planOverlapCandidates("test-set-0", cases, nil, true, mocks, nil)
			if p.overlap == nil || len(p.overlap.compSize) != 1 || p.overlap.compSize[0] != 10 {
				t.Fatalf("expected 1 overlap component of size 10, got compSize=%v", p.overlap.compSize)
			}
			assertNoOutOfWindowOffered(t, p, cases[pick.idx], mockAt)

			if pick.testID == "test-5" {
				// T5 overlaps unselected T6 whose mock-6 lies inside T5's
				// window. Verify ExactServing.Concurrent slice order places
				// T5's own tier-1 recordings (mock-5-a, mock-5-b) strictly
				// ahead of unselected mock-6, with zero out-of-window
				// borrowings.
				cands := p.overlapCandidatesFor(pick.testID)
				if len(cands) < 2 || cands[0] != "mock-5-a" || cands[1] != "mock-5-b" {
					t.Fatalf("only_5_of_10: expected tier-1 prefix [mock-5-a mock-5-b], got %v", cands)
				}
				return
			}

			baseInstr := &prInstr{}
			instr = newRealExactHTTPInstr(baseInstr, true)
			t.Cleanup(func() { instr.mm.Close() })
			h := runOrdersHarness(t, cases, mocks, []string{pick.testID}, nil, instr)

			res := h.result(t, pick.testID)
			if res.Status != models.TestStatusPassed {
				t.Fatalf("%s failed: status=%s body=%q", pick.testID, res.Status, res.Res.Body)
			}
		})
	}
}

// TestSelectedOverlap_SmartSetWithPartnerRecordings_PartnerDeleted verifies
// that when partner test YAMLs are deleted from testCases while their
// recordings remain in mocks.yaml, kept tests still receive their own answers
// and never consume partner mocks.
func TestSelectedOverlap_SmartSetWithPartnerRecordings_PartnerDeleted(t *testing.T) {
	const host = "smart-with-partner.local"
	liveSec := time.Now().UTC().Unix()

	t.Run("even_kept_odd_deleted_all_mocks", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "0")
		var instr *realExactHTTPInstr
		app := newOrdersTestApp(t, host, func() *realExactHTTPInstr { return instr }, liveSec)
		allCases, allMocks := makeOrdersPairData(app.addr, host, 5)

		// Delete odd test YAMLs from testCases; keep all 15 mocks in mocks.yaml.
		keptCases := make([]*models.TestCase, 0, 5)
		for k := 0; k < 5; k++ {
			keptCases = append(keptCases, allCases[2*k+1])
		}

		baseInstr := &prInstr{}
		instr = newRealExactHTTPInstr(baseInstr, true)
		t.Cleanup(func() { instr.mm.Close() })
		h := runOrdersHarness(t, keptCases, allMocks, nil, nil, instr)

		for _, tc := range keptCases {
			res := h.result(t, tc.Name)
			if res.Status != models.TestStatusPassed {
				t.Errorf("%s failed: status=%s body=%q", tc.Name, res.Status, res.Res.Body)
			}
		}
	})

	t.Run("single_pair_odd_deleted_mock0_not_in_test2_owned", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "0")
		allCases, allMocks := makeOrdersPairData("127.0.0.1:8080", host, 1)
		keptCases := []*models.TestCase{allCases[1]} // post-orders-2 only; post-orders-1 deleted

		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("test-set-0", keptCases, "no-mappings", nil, allMocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, allMocks, nil)
		r.exact = p
		r.planOverlapCandidates("test-set-0", keptCases, nil, true, allMocks, nil)

		if got := p.ownedServing("post-orders-2"); !slices.Equal(got, []string{"mock-1", "mock-2"}) {
			t.Fatalf("ownedServing(post-orders-2) = %v, want [mock-1 mock-2]", got)
		}
		if got := p.concurrentServing("post-orders-2"); len(got) != 0 {
			t.Fatalf("concurrentServing(post-orders-2) = %v, want empty", got)
		}
	})
}

// TestSelectedOverlap_SmartSetWithoutPartnerRecordings verifies that a smart
// set containing ONLY the selected test and ONLY its own mocks stays 100% green.
func TestSelectedOverlap_SmartSetWithoutPartnerRecordings(t *testing.T) {
	const host = "smart-without-partner.local"
	liveSec := time.Now().UTC().Unix()
	t.Setenv(provenswitch.Env, "0")

	var instr *realExactHTTPInstr
	app := newOrdersTestApp(t, host, func() *realExactHTTPInstr { return instr }, liveSec)
	allCases, allMocks := makeOrdersPairData(app.addr, host, 1)

	keptCases := []*models.TestCase{allCases[1]}          // post-orders-2 only
	keptMocks := []*models.Mock{allMocks[1], allMocks[2]} // mock-1, mock-2 only

	baseInstr := &prInstr{}
	instr = newRealExactHTTPInstr(baseInstr, true)
	t.Cleanup(func() { instr.mm.Close() })
	h := runOrdersHarness(t, keptCases, keptMocks, nil, nil, instr)

	res := h.result(t, "post-orders-2")
	if res.Status != models.TestStatusPassed {
		t.Fatalf("post-orders-2 failed: status=%s body=%q want=%q",
			res.Status, res.Res.Body, `{"answer":"2 3"}`)
	}
}

// TestSelectedOverlap_SecondReplayOfSameSelection verifies that replaying the
// same selection twice (both two consecutive RunTestSet runs and a retry cycle
// on the same exactPlan) has zero stale state, zero cursor drift, and never
// leaks unselected partner recordings on either pass.
func TestSelectedOverlap_SecondReplayOfSameSelection(t *testing.T) {
	const host = "second-replay.local"
	liveSec := time.Now().UTC().Unix()

	t.Run("two_consecutive_runs", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "0")
		for run := 1; run <= 2; run++ {
			var instr *realExactHTTPInstr
			app := newOrdersTestApp(t, host, func() *realExactHTTPInstr { return instr }, liveSec+int64(run))
			cases, mocks := makeOrdersPairData(app.addr, host, 1)

			baseInstr := &prInstr{}
			instr = newRealExactHTTPInstr(baseInstr, true)
			t.Cleanup(func() { instr.mm.Close() })
			h := runOrdersHarness(t, cases, mocks, []string{"post-orders-2"}, nil, instr)

			res := h.result(t, "post-orders-2")
			if res.Status != models.TestStatusPassed {
				t.Fatalf("run %d: post-orders-2 failed: status=%s body=%q want=%q",
					run, res.Status, res.Res.Body, `{"answer":"2 3"}`)
			}
		}
	})

	t.Run("retry_cycle_same_plan", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "0")
		cases, mocks := makeOrdersPairData("127.0.0.1:8080", host, 1)

		selCfg := &config.Config{}
		selCfg.Test.SelectedTests = map[string][]string{"test-set-0": {"post-orders-2"}}
		r := &Replayer{logger: zap.NewNop(), config: selCfg, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidates("test-set-0", cases, nil, true, mocks, nil)

		want := []string{"mock-1", "mock-2"}
		for attempt := 1; attempt <= 2; attempt++ {
			p.noteOverlapBegin("post-orders-2")
			got := append(append([]string(nil), p.ownedServing("post-orders-2")...), p.concurrentServing("post-orders-2")...)
			if !slices.Equal(got, want) {
				t.Fatalf("attempt %d: offered %v, want %v (mock-0 from unselected partner must never leak)", attempt, got, want)
			}
			p.noteShares("post-orders-2", []models.MockState{{Name: "mock-1"}, {Name: "mock-2"}}, nil)
		}
	})
}

// TestSelectedOverlap_FullRunStolenInWindowStillUsesFinishedPartnerFallback is
// a control verifying that when ALL tests in an overlapping pair run and the
// first test finishes after stealing the second test's in-window recording, the
// second test still receives the finished partner's leftover recording via
// component fallback.
func TestSelectedOverlap_FullRunStolenInWindowStillUsesFinishedPartnerFallback(t *testing.T) {
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	tcA := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/events", nil, "", recorded(200, nil, "ok", nil))
	tcB := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/events", nil, "", recorded(200, nil, "ok", nil))
	tcA.HTTPReq.Timestamp, tcA.HTTPResp.Timestamp = base, base.Add(10*time.Millisecond)
	tcB.HTTPReq.Timestamp, tcB.HTTPResp.Timestamp = base.Add(5*time.Millisecond), base.Add(15*time.Millisecond)
	cases := []*models.TestCase{tcA, tcB}

	m1 := recordedHTTPPostMock("m1", "db.local", "/events", `{"id":"00000000-0000-4000-8000-000000000001"}`, `{"id":1}`, base.Add(2*time.Millisecond))
	m2 := recordedHTTPPostMock("m2", "db.local", "/events", `{"id":"00000000-0000-4000-8000-000000000002"}`, `{"id":2}`, base.Add(7*time.Millisecond))
	mocks := []*models.Mock{m1, m2}

	r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
	wm, worker, _ := r.windowOwnershipOf("ts", cases, "no-mappings", nil, mocks, nil)
	p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
	r.exact = p
	r.planOverlapCandidates("ts", cases, nil, true, mocks, nil)

	// A runs first, steals m2 (which was inside B's window), and finishes.
	p.noteOverlapBegin(tcA.Name)
	p.noteShares(tcA.Name, []models.MockState{{Name: "m2"}}, nil)

	// B runs second: its in-window m2 was stolen by finished A, so B must still
	// be offered A's leftover m1 via component fallback.
	p.noteOverlapBegin(tcB.Name)
	got := append(append([]string(nil), p.ownedServing(tcB.Name)...), p.concurrentServing(tcB.Name)...)
	if !slices.Contains(got, "m1") {
		t.Fatalf("B offered %v after finished A stole m2; want m1 via finished-partner fallback", got)
	}
}

// TestSelectedOverlap_ThreeTestPartialSelection_NoBorrowFromUnselected verifies
// that in a 3-test chain (T1 unselected, T2 selected, T3 selected) where
// finished T2 steals an in-window recording from T3 (so T3 has stolen > 0 and
// triggers component fallback), T3 may borrow finished T2's leftover recording
// but MUST NEVER borrow unselected T1's unconsumed recording.
func TestSelectedOverlap_ThreeTestPartialSelection_NoBorrowFromUnselected(t *testing.T) {
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }
	mkTC := func(i int, start, end int) *models.TestCase {
		tc := tmplCase(i, "127.0.0.1:8080", http.MethodPost, "/orders", nil, fmt.Sprintf(`{"n":%d}`, i), recorded(200, nil, "ok", nil))
		tc.HTTPReq.Timestamp, tc.HTTPResp.Timestamp = ms(start), ms(end)
		return tc
	}
	tc1 := mkTC(1, 0, 100)   // unselected
	tc2 := mkTC(2, 50, 150)  // selected
	tc3 := mkTC(3, 110, 200) // selected
	cases := []*models.TestCase{tc1, tc2, tc3}

	m1 := recordedHTTPPostMock("m1", "db.local", "/marks", `{"at":1798194580}`, `{"value":"1"}`, ms(10))  // solely in unselected T1
	m2 := recordedHTTPPostMock("m2", "db.local", "/marks", `{"at":1798194580}`, `{"value":"2"}`, ms(70))  // in T1 & T2
	m3 := recordedHTTPPostMock("m3", "db.local", "/marks", `{"at":1798194580}`, `{"value":"3"}`, ms(120)) // in T2 & T3
	m4 := recordedHTTPPostMock("m4", "db.local", "/marks", `{"at":1798194581}`, `{"value":"4"}`, ms(180)) // solely in T3
	mocks := []*models.Mock{m1, m2, m3, m4}

	r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
	wm, worker, _ := r.windowOwnershipOf("ts", cases, "no-mappings", nil, mocks, nil)
	p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
	r.exact = p
	r.planOverlapCandidates("ts", cases, nil, true, mocks, nil)

	// T1 does NOT run (unselected). T2 runs, steals m3 (inside T3's window), and finishes.
	p.noteOverlapBegin(tc2.Name)
	p.noteShares(tc2.Name, []models.MockState{{Name: "m3"}}, nil)

	// T3 runs: stolen == 1 (from finished T2), so component fallback may offer
	// m2 (covered by finished T2) but MUST NOT offer m1 (only covered by unselected T1).
	p.noteOverlapBegin(tc3.Name)
	got := append(append([]string(nil), p.ownedServing(tc3.Name)...), p.concurrentServing(tc3.Name)...)
	if slices.Contains(got, "m1") {
		t.Fatalf("T3 offered %v including m1 from unselected T1; m1 must never be borrowed", got)
	}
	if !slices.Contains(got, "m2") {
		t.Fatalf("T3 offered %v; expected leftover m2 from finished T2 via fallback", got)
	}
}

// TestSelectedOverlap_FullRunNestedEnclosingFinishedPartnerFallback verifies
// that when finished enclosing window A [0,100] steals B's [20,40] mock m2,
// leaving m1 @ 70ms covered by BOTH finished A and unfinished C [60,80] (so
// releasedOwner[m1] == C is unfinished), B still receives m1 via fallback
// because finished A covers m1.
func TestSelectedOverlap_FullRunNestedEnclosingFinishedPartnerFallback(t *testing.T) {
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }
	mkTC := func(i int, start, end int) *models.TestCase {
		tc := tmplCase(i, "127.0.0.1:8080", http.MethodPost, "/events", nil, fmt.Sprintf(`{"n":%d}`, i), recorded(200, nil, "ok", nil))
		tc.HTTPReq.Timestamp, tc.HTTPResp.Timestamp = ms(start), ms(end)
		return tc
	}
	tcA := mkTC(1, 0, 100) // enclosing, runs 1st and finishes
	tcB := mkTC(2, 20, 40) // runs 2nd
	tcC := mkTC(3, 60, 80) // runs 3rd (unfinished when B runs)
	cases := []*models.TestCase{tcA, tcB, tcC}

	m2 := recordedHTTPPostMock("m2", "db.local", "/events", `{"id":"00000000-0000-4000-8000-000000000002"}`, `{"id":2}`, ms(30))
	m1 := recordedHTTPPostMock("m1", "db.local", "/events", `{"id":"00000000-0000-4000-8000-000000000001"}`, `{"id":1}`, ms(70))
	mocks := []*models.Mock{m2, m1}

	r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
	wm, worker, _ := r.windowOwnershipOf("ts", cases, "no-mappings", nil, mocks, nil)
	p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
	r.exact = p
	r.planOverlapCandidates("ts", cases, nil, true, mocks, nil)

	// A runs first, steals m2 (inside B), and finishes; C has NOT run yet.
	p.noteOverlapBegin(tcA.Name)
	p.noteShares(tcA.Name, []models.MockState{{Name: "m2"}}, nil)

	// B runs second: releasedOwner[m1] is unfinished C, but finished A covers m1,
	// so B must still be offered m1 via component fallback.
	p.noteOverlapBegin(tcB.Name)
	got := append(append([]string(nil), p.ownedServing(tcB.Name)...), p.concurrentServing(tcB.Name)...)
	if !slices.Contains(got, "m1") {
		t.Fatalf("B offered %v after finished enclosing A stole m2; want m1 via finished-partner fallback", got)
	}
}

// TestSelectedOverlap_OrdersDefaults_WithMappingsAndNoise verifies overlapping
// orders recorded with default auto-replay (mappings.yaml with
// source: keploy test + learned noise body.at on mocks):
//   - selectedTests (post-orders-2 only): gets "2 3", not "1 2"
//     because leaked mock-0 matches strictly via body.at noise and sorts
//     before mock-1/mock-2 by recordedBefore (94/99 wrong in orders-defaults).
//   - ignoredTests (post-orders-1 ignored): identical failure ("1 2" vs "2 3").
//   - partner deleted (post-orders-1 removed, mock-0 kept): PASSES ("2 3").
func TestSelectedOverlap_OrdersDefaults_WithMappingsAndNoise(t *testing.T) {
	const host = "orders-defaults.local"
	liveSec := time.Now().UTC().Unix()

	makeDefaultsPair := func(addr string) ([]*models.TestCase, []*models.Mock, *models.Mapping) {
		cases, mocks := makeOrdersPairData(addr, host, 1)
		for _, m := range mocks {
			m.Spec.ReqBodyNoise = map[string][]string{"body.at": {}}
		}
		mp := &models.Mapping{
			TestSetID: "test-set-0",
			Source:    models.MappingSourceKeployTest,
			TestCases: []models.MappedTestCase{
				{ID: "post-orders-1", Mocks: []models.MockEntry{{Name: "mock-0", Kind: string(models.HTTP)}}},
				{ID: "post-orders-2", Mocks: []models.MockEntry{{Name: "mock-1", Kind: string(models.HTTP)}, {Name: "mock-2", Kind: string(models.HTTP)}}},
			},
		}
		return cases, mocks, mp
	}

	t.Run("selectedTests_even_only", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "0")
		var instr *realExactHTTPInstr
		app := newOrdersTestApp(t, host, func() *realExactHTTPInstr { return instr }, liveSec)
		cases, mocks, mp := makeDefaultsPair(app.addr)

		baseInstr := &prInstr{}
		instr = newRealExactHTTPInstr(baseInstr, true)
		t.Cleanup(func() { instr.mm.Close() })
		h := runOrdersHarnessWithIgnored(t, cases, mocks, []string{"post-orders-2"}, nil, mp, instr)

		res := h.result(t, "post-orders-2")
		if res.Status != models.TestStatusPassed {
			t.Fatalf("orders-defaults selectedTests post-orders-2 failed: status=%s body=%q want=%q",
				res.Status, res.Res.Body, `{"answer":"2 3"}`)
		}
	})

	t.Run("ignoredTests_odd_ignored", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "0")
		var instr *realExactHTTPInstr
		app := newOrdersTestApp(t, host, func() *realExactHTTPInstr { return instr }, liveSec)
		cases, mocks, mp := makeDefaultsPair(app.addr)

		baseInstr := &prInstr{}
		instr = newRealExactHTTPInstr(baseInstr, true)
		t.Cleanup(func() { instr.mm.Close() })
		h := runOrdersHarnessWithIgnored(t, cases, mocks, nil, []string{"post-orders-1"}, mp, instr)

		res := h.result(t, "post-orders-2")
		if res.Status != models.TestStatusPassed {
			t.Fatalf("orders-defaults ignoredTests post-orders-2 failed: status=%s body=%q want=%q",
				res.Status, res.Res.Body, `{"answer":"2 3"}`)
		}
	})

	t.Run("only_test_1_ignored", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "0")
		var instr *realExactHTTPInstr
		app := newOrdersTestApp(t, host, func() *realExactHTTPInstr { return instr }, liveSec)
		cases, mocks := makeOrdersPairData(app.addr, host, 3) // 3 pairs (6 tests), 9 mocks
		for _, m := range mocks {
			m.Spec.ReqBodyNoise = map[string][]string{"body.at": {}}
		}
		mappedCases := make([]models.MappedTestCase, 0, len(cases))
		for k := 0; k < 3; k++ {
			mappedCases = append(mappedCases,
				models.MappedTestCase{
					ID:    fmt.Sprintf("post-orders-%d", 2*k+1),
					Mocks: []models.MockEntry{{Name: fmt.Sprintf("mock-%d", 3*k), Kind: string(models.HTTP)}},
				},
				models.MappedTestCase{
					ID: fmt.Sprintf("post-orders-%d", 2*k+2),
					Mocks: []models.MockEntry{
						{Name: fmt.Sprintf("mock-%d", 3*k+1), Kind: string(models.HTTP)},
						{Name: fmt.Sprintf("mock-%d", 3*k+2), Kind: string(models.HTTP)},
					},
				},
			)
		}
		mp := &models.Mapping{
			TestSetID: "test-set-0",
			Source:    models.MappingSourceKeployTest,
			TestCases: mappedCases,
		}

		baseInstr := &prInstr{}
		instr = newRealExactHTTPInstr(baseInstr, true)
		t.Cleanup(func() { instr.mm.Close() })
		h := runOrdersHarnessWithIgnored(t, cases, mocks, nil, []string{"post-orders-1"}, mp, instr)

		if res1 := h.result(t, "post-orders-1"); res1.Status != models.TestStatusIgnored {
			t.Fatalf("post-orders-1 status=%s, want IGNORED", res1.Status)
		}
		for i := 2; i <= 6; i++ {
			id := fmt.Sprintf("post-orders-%d", i)
			res := h.result(t, id)
			if res.Status != models.TestStatusPassed {
				t.Errorf("%s failed when only post-orders-1 ignored: status=%s body=%q", id, res.Status, res.Res.Body)
			}
		}
	})

	t.Run("partner_deleted_mocks_kept", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "0")
		var instr *realExactHTTPInstr
		app := newOrdersTestApp(t, host, func() *realExactHTTPInstr { return instr }, liveSec)
		cases, mocks, mp := makeDefaultsPair(app.addr)

		baseInstr := &prInstr{}
		instr = newRealExactHTTPInstr(baseInstr, true)
		t.Cleanup(func() { instr.mm.Close() })
		h := runOrdersHarnessWithIgnored(t, []*models.TestCase{cases[1]}, mocks, nil, nil, mp, instr)

		res := h.result(t, "post-orders-2")
		if res.Status != models.TestStatusPassed {
			t.Fatalf("orders-defaults partner deleted post-orders-2 failed: status=%s body=%q want=%q",
				res.Status, res.Res.Body, `{"answer":"2 3"}`)
		}
	})
}

// TestSelectedOverlap_SmartSetOmittedOwnerInMappings_NoConcurrentLeak verifies
// that when an explicit mappings.yaml (!fromWindows, e.g. smart-set
// composeMappingFromCases) still lists a Failed/omitted test T1 that is absent
// from testCases, T1's recordings never leak into surviving overlapping tests
// T2/T3 via overlapCandidatesFor.
func TestSelectedOverlap_SmartSetOmittedOwnerInMappings_NoConcurrentLeak(t *testing.T) {
	const host = "smartset-omitted-owner.local"
	liveSec := time.Now().UTC().Unix()
	base := time.Date(2026, 12, 25, 10, 35, 0, 100_000_000, time.UTC)
	sec := base.Unix()
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }

	t.Setenv(provenswitch.Env, "0")
	var instr *realExactHTTPInstr
	app := newOrdersTestApp(t, host, func() *realExactHTTPInstr { return instr }, liveSec)

	tc2 := tmplCase(2, app.addr, http.MethodPost, "/orders", map[string]string{
		"Content-Type": "application/json",
		"X-From":       "2",
	}, `{"items":2}`, recorded(200, map[string]string{"Content-Type": "application/json"}, `{"answer":"2 3"}`, nil))
	tc2.Name = "post-orders-2"
	tc2.HTTPReq.Timestamp = ms(30)
	tc2.HTTPResp.Timestamp = ms(250)

	tc3 := tmplCase(3, app.addr, http.MethodPost, "/orders", map[string]string{
		"Content-Type": "application/json",
		"X-From":       "3",
	}, `{"items":1}`, recorded(200, map[string]string{"Content-Type": "application/json"}, `{"answer":"4"}`, nil))
	tc3.Name = "post-orders-3"
	tc3.HTTPReq.Timestamp = ms(40)
	tc3.HTTPResp.Timestamp = ms(120)

	keptCases := []*models.TestCase{tc2, tc3}

	mockP := recordedHTTPPostMock("mock-p", host, "/marks",
		fmt.Sprintf(`{"at":%d}`, sec), `{"value":"1"}`, ms(55))
	mock1 := recordedHTTPPostMock("mock-1", host, "/marks",
		fmt.Sprintf(`{"at":%d}`, sec), `{"value":"2"}`, ms(65))
	mock3 := recordedHTTPPostMock("mock-3", host, "/marks",
		fmt.Sprintf(`{"at":%d}`, sec+2), `{"value":"4"}`, ms(80))
	mock2 := recordedHTTPPostMock("mock-2", host, "/marks",
		fmt.Sprintf(`{"at":%d}`, sec+1), `{"value":"3"}`, ms(200))
	mocks := []*models.Mock{mockP, mock1, mock3, mock2}

	mp := &models.Mapping{
		TestSetID: "test-set-0",
		Source:    "",
		TestCases: []models.MappedTestCase{
			{ID: "post-orders-1", Mocks: []models.MockEntry{{Name: "mock-p", Kind: string(models.HTTP)}}},
			{ID: "post-orders-2", Mocks: []models.MockEntry{
				{Name: "mock-1", Kind: string(models.HTTP)},
				{Name: "mock-2", Kind: string(models.HTTP)},
			}},
			{ID: "post-orders-3", Mocks: []models.MockEntry{{Name: "mock-3", Kind: string(models.HTTP)}}},
		},
	}

	// Planner check: omitted T1's mock-p must not appear in T2 or T3 overlap candidates.
	r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
	explicit := map[string][]models.MockEntry{
		"post-orders-1": {{Name: "mock-p", Kind: string(models.HTTP)}},
		"post-orders-2": {{Name: "mock-1", Kind: string(models.HTTP)}, {Name: "mock-2", Kind: string(models.HTTP)}},
		"post-orders-3": {{Name: "mock-3", Kind: string(models.HTTP)}},
	}
	p := newExactPlanWithExcluded(explicit, nil, nil, mocks, nil)
	r.exact = p
	r.planOverlapCandidates("test-set-0", keptCases, nil, false, mocks, nil)
	if cands := p.overlapCandidatesFor("post-orders-2"); slices.Contains(cands, "mock-p") {
		t.Fatalf("overlapCandidatesFor(post-orders-2) = %v leaked omitted T1 mock-p", cands)
	}
	if cands := p.overlapCandidatesFor("post-orders-3"); slices.Contains(cands, "mock-p") {
		t.Fatalf("overlapCandidatesFor(post-orders-3) = %v leaked omitted T1 mock-p", cands)
	}

	// End-to-end replay check.
	baseInstr := &prInstr{}
	instr = newRealExactHTTPInstr(baseInstr, true)
	t.Cleanup(func() { instr.mm.Close() })
	h := runOrdersHarnessWithIgnored(t, keptCases, mocks, nil, nil, mp, instr)

	if conc := instr.sentConcByTC["post-orders-2"]; slices.Contains(conc, "mock-p") {
		t.Fatalf("ExactServing.Concurrent(post-orders-2) = %v leaked omitted T1 mock-p", conc)
	}
	if res2 := h.result(t, "post-orders-2"); res2.Status != models.TestStatusPassed {
		t.Fatalf("post-orders-2 failed: status=%s body=%q want=%q", res2.Status, res2.Res.Body, `{"answer":"2 3"}`)
	}
	if res3 := h.result(t, "post-orders-3"); res3.Status != models.TestStatusPassed {
		t.Fatalf("post-orders-3 failed: status=%s body=%q want=%q", res3.Status, res3.Res.Body, `{"answer":"4"}`)
	}
}

// TestSelectedOverlap_NestedUnselectedPartner_TwoTier verifies that for outer
// T2 [32ms, 253ms] owning mock-1 @ 63ms (sec S) and mock-2 @ 203ms (sec S+1)
// enclosing nested T3 [105ms, 150ms] owning mock-3 @ 110ms (sec S):
//   - the planner and MockManager stage T2's own tier-1 recordings
//     [mock-1, mock-2] strictly ahead of T3's in-window mock-3 (both with and
//     without body.at noise), and
//   - in a full run without explicit forcing, inner-first ordering runs T3
//     before T2 so both tests receive their own recorded answers end-to-end.
func TestSelectedOverlap_NestedUnselectedPartner_TwoTier(t *testing.T) {
	const host = "nested-partner.local"
	base := time.Date(2026, 12, 25, 10, 45, 0, 100_000_000, time.UTC)
	sec := base.Unix()
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }

	buildNested := func(addr string, withNoise bool) ([]*models.TestCase, []*models.Mock) {
		tc2 := tmplCase(2, addr, http.MethodPost, "/orders", map[string]string{
			"Content-Type": "application/json",
			"X-From":       "2",
		}, `{"items":2}`, recorded(200, map[string]string{"Content-Type": "application/json"}, `{"answer":"2 3"}`, nil))
		tc2.Name = "post-orders-2"
		tc2.HTTPReq.Timestamp = ms(32)
		tc2.HTTPResp.Timestamp = ms(253)

		tc3 := tmplCase(3, addr, http.MethodPost, "/orders", map[string]string{
			"Content-Type": "application/json",
			"X-From":       "3",
		}, `{"items":1}`, recorded(200, map[string]string{"Content-Type": "application/json"}, `{"answer":"99"}`, nil))
		tc3.Name = "post-orders-3"
		tc3.HTTPReq.Timestamp = ms(105)
		tc3.HTTPResp.Timestamp = ms(150)

		m1 := recordedHTTPPostMock("mock-1", host, "/marks", fmt.Sprintf(`{"at":%d}`, sec), `{"value":"2"}`, ms(63))
		m3 := recordedHTTPPostMock("mock-3", host, "/marks", fmt.Sprintf(`{"at":%d}`, sec), `{"value":"99"}`, ms(110))
		m2 := recordedHTTPPostMock("mock-2", host, "/marks", fmt.Sprintf(`{"at":%d}`, sec+1), `{"value":"3"}`, ms(203))
		mocks := []*models.Mock{m1, m3, m2}
		if withNoise {
			for _, m := range mocks {
				m.Spec.ReqBodyNoise = map[string][]string{"body.at": {}}
			}
		}
		return []*models.TestCase{tc2, tc3}, mocks
	}

	for _, tc := range []struct {
		name      string
		withNoise bool
	}{
		{name: "planner_staging_order_without_noise", withNoise: false},
		{name: "planner_staging_order_with_noise", withNoise: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cases, mocks := buildNested("127.0.0.1:8080", tc.withNoise)
			r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
			wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, mocks, nil)
			p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
			r.exact = p
			r.planOverlapCandidates("test-set-0", cases, nil, true, mocks, nil)
			cands := p.overlapCandidatesFor("post-orders-2")
			if len(cands) != 3 || cands[0] != "mock-1" || cands[1] != "mock-2" || cands[2] != "mock-3" {
				t.Fatalf("%s: expected Concurrent order [mock-1 mock-2 mock-3], got %v", tc.name, cands)
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetMocksWithWindow(mocks, nil, models.BaseTime, base.Add(time.Hour))
			byName := map[string]*models.Mock{}
			for _, m := range mocks {
				byName[m.Name] = m
			}
			orderedMocks := []*models.Mock{byName[cands[0]], byName[cands[1]], byName[cands[2]]}
			mm.ServeExactTestConcurrent("post-orders-2", nil, orderedMocks)
			staged, _ := mm.GetPerTestMocksInWindow()
			if len(staged) != 3 || staged[0].Name != "mock-1" || staged[1].Name != "mock-2" || staged[2].Name != "mock-3" {
				var got []string
				for _, sm := range staged {
					got = append(got, sm.Name)
				}
				t.Fatalf("%s: MockManager must preserve tier-1-first slice order [mock-1 mock-2 mock-3], got %v", tc.name, got)
			}
		})
	}

	t.Run("full_run_recorded_start_order_T2_before_T3", func(t *testing.T) {
		// Step (3) executes in recorded start order [post-orders-2, post-orders-3]
		// while MockManager stages T2's own [mock-1, mock-2] ahead of T3's mock-3.
		cases, mocks := buildNested("127.0.0.1:8080", false)
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidates("test-set-0", cases, nil, true, mocks, nil)
		ord := p.orderOverlapTests(cases)
		if len(ord) != 2 || ord[0].Name != "post-orders-2" || ord[1].Name != "post-orders-3" {
			t.Fatalf("orderOverlapTests = [%s %s], want recorded start order [post-orders-2 post-orders-3]", ord[0].Name, ord[1].Name)
		}
	})
}

// TestSelectedOverlap_FirstTestTimeoutDefaultMode_FallbackWorks verifies that
// in default mode (KEPLOY_PROVEN=0), when first test T1 consumes an in-window
// mock of T2, leaves its own mock-0 unused, and aborts with no HTTP answer
// (same early-end path as a timeout), drainBeforeFiling still records T1's
// consumed mocks and marks T1 finished in overlapPlan so T2 borrows mock-0 via
// finished-partner fallback and passes.
func TestSelectedOverlap_FirstTestTimeoutDefaultMode_FallbackWorks(t *testing.T) {
	const host = "timeout-fallback.local"
	t.Setenv(provenswitch.Env, "0")
	liveSec := time.Now().UTC().Unix()
	base := time.Date(2026, 12, 25, 10, 50, 0, 100_000_000, time.UTC)
	sec := base.Unix()
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }

	var instr *realExactHTTPInstr
	app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
		mux.HandleFunc("/orders", func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(strings.NewReader(string(raw)))
			a.record(r)
			if r.Header.Get("X-Abort") == "1" {
				// T1 consumes mock-1 (recorded inside T2's window with sec+1)
				// and leaves mock-0 (sec) unused, then closes the connection
				// without sending an HTTP response (triggers early-end drain).
				_, _, _ = instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/marks", fmt.Sprintf(`{"at":%d}`, sec+1))
				if hj, ok := w.(http.Hijacker); ok {
					if conn, _, err := hj.Hijack(); err == nil {
						_ = conn.Close()
						return
					}
				}
				return
			}
			// T2 makes 2 calls at current liveSec expecting mock-2 and fallback mock-0.
			vals := make([]string, 0, 2)
			for i := 0; i < 2; i++ {
				st, body, err := instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/marks", fmt.Sprintf(`{"at":%d}`, liveSec))
				if err != nil || st != http.StatusOK {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, fmt.Sprintf("call_%d_failed:%v", i+1, err))
					return
				}
				var out struct {
					Value string `json:"value"`
				}
				_ = json.Unmarshal([]byte(body), &out)
				vals = append(vals, out.Value)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, fmt.Sprintf(`{"answer":"%s"}`, strings.Join(vals, " ")))
		})
	})

	tc1 := tmplCase(1, app.addr, http.MethodPost, "/orders", map[string]string{
		"Content-Type": "application/json",
		"X-Abort":      "1",
	}, `{"items":1}`, recorded(200, map[string]string{"Content-Type": "application/json"}, `{"answer":"1"}`, nil))
	tc1.Name = "post-orders-1"
	tc1.HTTPReq.Timestamp = ms(0)
	tc1.HTTPResp.Timestamp = ms(101)

	tc2 := tmplCase(2, app.addr, http.MethodPost, "/orders", map[string]string{
		"Content-Type": "application/json",
		"X-Abort":      "0",
	}, `{"items":2}`, recorded(200, map[string]string{"Content-Type": "application/json"}, `{"answer":"3 1"}`, nil))
	tc2.Name = "post-orders-2"
	tc2.HTTPReq.Timestamp = ms(32)
	tc2.HTTPResp.Timestamp = ms(253)

	m0 := recordedHTTPPostMock("mock-0", host, "/marks", fmt.Sprintf(`{"at":%d}`, sec), `{"value":"1"}`, ms(11))
	m1 := recordedHTTPPostMock("mock-1", host, "/marks", fmt.Sprintf(`{"at":%d}`, sec+1), `{"value":"2"}`, ms(63))
	m2 := recordedHTTPPostMock("mock-2", host, "/marks", fmt.Sprintf(`{"at":%d}`, sec+2), `{"value":"3"}`, ms(203))

	baseInstr := &prInstr{}
	instr = newRealExactHTTPInstr(baseInstr, true)
	t.Cleanup(func() { instr.mm.Close() })
	h := runOrdersHarness(t, []*models.TestCase{tc1, tc2}, []*models.Mock{m0, m1, m2}, nil, nil, instr)

	if res1 := h.result(t, "post-orders-1"); res1.Status != models.TestStatusFailed {
		t.Fatalf("post-orders-1 status=%s, want FAILED (aborted/no answer)", res1.Status)
	}
	res2 := h.result(t, "post-orders-2")
	if res2.Status != models.TestStatusPassed {
		t.Fatalf("post-orders-2 failed after T1 early-end in default mode: status=%s body=%q want=%q (conc=%v)",
			res2.Status, res2.Res.Body, `{"answer":"3 1"}`, instr.sentConcByTC["post-orders-2"])
	}
}

// TestSelectedOverlap_FullRunFinishedPartnerUnused_T2GetsOwn verifies that
// under window-derived ownership (both with no mappings.yaml and with
// source: keploy test + learned noise), when finished T1 leaves an outside-
// window recording (mock-0b) unused without consuming anything inside T2's
// window, the shapeInWinStolen theft gate stays closed: T2 never receives
// mock-0b in ExactServing.Concurrent and answers "2 3".
func TestSelectedOverlap_FullRunFinishedPartnerUnused_T2GetsOwn(t *testing.T) {
	const host = "finished-unused.local"
	liveSec := time.Now().UTC().Unix()
	base := time.Date(2026, 12, 25, 10, 55, 0, 100_000_000, time.UTC)
	sec := base.Unix()
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }

	for _, mode := range []struct {
		name      string
		withNoise bool
	}{
		{name: "no_mappings", withNoise: false},
		{name: "keploy_test_mappings_with_noise", withNoise: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			var instr *realExactHTTPInstr
			app := newOrdersTestApp(t, host, func() *realExactHTTPInstr { return instr }, liveSec)

			// T1 [0, 101ms] recorded 2 calls (mock-0 @ 11ms and mock-0b @ 20ms
			// outside T2's window), but during replay makes only 1 call,
			// leaving mock-0b unused. T2 [32, 253ms] owns mock-1 @ 63ms
			// (sec S -> "2") and mock-2 @ 203ms (sec S+1 -> "3"). Because T1
			// stole nothing from T2's window, component fallback stays closed
			// and T2 never receives mock-0b, answering "2 3".
			tc1 := tmplCase(1, app.addr, http.MethodPost, "/orders", map[string]string{
				"Content-Type": "application/json",
				"X-From":       "1",
			}, `{"items":1}`, recorded(200, map[string]string{"Content-Type": "application/json"}, `{"answer":"1"}`, nil))
			tc1.Name = "post-orders-1"
			tc1.HTTPReq.Timestamp = ms(0)
			tc1.HTTPResp.Timestamp = ms(101)

			tc2 := tmplCase(2, app.addr, http.MethodPost, "/orders", map[string]string{
				"Content-Type": "application/json",
				"X-From":       "2",
			}, `{"items":2}`, recorded(200, map[string]string{"Content-Type": "application/json"}, `{"answer":"2 3"}`, nil))
			tc2.Name = "post-orders-2"
			tc2.HTTPReq.Timestamp = ms(32)
			tc2.HTTPResp.Timestamp = ms(253)

			m0 := recordedHTTPPostMock("mock-0", host, "/marks", fmt.Sprintf(`{"at":%d}`, sec), `{"value":"1"}`, ms(11))
			m0b := recordedHTTPPostMock("mock-0b", host, "/marks", fmt.Sprintf(`{"at":%d}`, sec), `{"value":"99"}`, ms(20))
			m1 := recordedHTTPPostMock("mock-1", host, "/marks", fmt.Sprintf(`{"at":%d}`, sec), `{"value":"2"}`, ms(63))
			m2 := recordedHTTPPostMock("mock-2", host, "/marks", fmt.Sprintf(`{"at":%d}`, sec+1), `{"value":"3"}`, ms(203))
			mocks := []*models.Mock{m0, m0b, m1, m2}

			var mp *models.Mapping
			if mode.withNoise {
				for _, m := range mocks {
					m.Spec.ReqBodyNoise = map[string][]string{"body.at": {}}
				}
				mp = &models.Mapping{
					TestSetID: "test-set-0",
					Source:    models.MappingSourceKeployTest,
					TestCases: []models.MappedTestCase{
						{ID: "post-orders-1", Mocks: []models.MockEntry{
							{Name: "mock-0", Kind: string(models.HTTP)},
							{Name: "mock-0b", Kind: string(models.HTTP)},
						}},
						{ID: "post-orders-2", Mocks: []models.MockEntry{
							{Name: "mock-1", Kind: string(models.HTTP)},
							{Name: "mock-2", Kind: string(models.HTTP)},
						}},
					},
				}
			}

			baseInstr := &prInstr{}
			instr = newRealExactHTTPInstr(baseInstr, true)
			t.Cleanup(func() { instr.mm.Close() })
			h := runOrdersHarnessWithIgnored(t, []*models.TestCase{tc1, tc2}, mocks, nil, nil, mp, instr)

			if conc := instr.sentConcByTC["post-orders-2"]; slices.Contains(conc, "mock-0b") {
				t.Fatalf("post-orders-2 leaked finished T1 outside-window unused mock-0b with nothing stolen: %v", conc)
			}
			if res1 := h.result(t, "post-orders-1"); res1.Status != models.TestStatusPassed {
				t.Fatalf("post-orders-1 failed: status=%s body=%q", res1.Status, res1.Res.Body)
			}
			res2 := h.result(t, "post-orders-2")
			if res2.Status != models.TestStatusPassed {
				t.Fatalf("post-orders-2 failed when finished T1 left mock-0b unused: status=%s body=%q want=%q",
					res2.Status, res2.Res.Body, `{"answer":"2 3"}`)
			}
		})
	}
}

// callUpstreamThroughGeneric sends raw wire bytes through the real
// integrations/generic.MockOutgoing parser against a.mm and returns the reply.
func (a *realExactHTTPInstr) callUpstreamThroughGeneric(ctx context.Context, host string, port uint, reqBytes []byte) ([]byte, error) {
	clientConn, serverConn := net.Pipe()
	defer func() { _ = clientConn.Close() }()

	dst := &models.ConditionalDstCfg{Addr: host, Port: port}
	gctx := context.WithValue(ctx, models.ClientConnectionIDKey, "c1")
	gctx = context.WithValue(gctx, models.DestConnectionIDKey, "d1")
	errCh := make(chan error, 1)
	go func() {
		defer func() { _ = serverConn.Close() }()
		errCh <- genericInt.New(zap.NewNop()).MockOutgoing(gctx, serverConn, dst, a.mm, models.OutgoingOptions{})
	}()

	_ = clientConn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := clientConn.Write(reqBytes); err != nil {
		return nil, err
	}
	buf := make([]byte, 4096)
	n, readErr := clientConn.Read(buf)
	_ = clientConn.Close()
	<-errCh
	if readErr != nil && n == 0 {
		return nil, readErr
	}
	return buf[:n], nil
}

type withUnfilteredMockDB struct {
	*prMockDB
	unfiltered []*models.Mock
}

func (d *withUnfilteredMockDB) GetUnFilteredMocks(context.Context, string, time.Time, time.Time, map[string]bool, map[string]bool) ([]*models.Mock, error) {
	return d.unfiltered, nil
}

// TestSelectedOverlap_MultiProtocol_EndToEnd verifies selection isolation,
// finished-partner fallback gating, and tier-1-first slice staging across:
//   - MySQL end-to-end via real mysql/replayer + real MockManager, and
//   - PostgreSQL (PostgresV3), Redis (REDIS), and MongoDB (Mongo) native
//     overlap-planner models plus wire replay via real integrations/generic
//     and real MockManager.
func TestSelectedOverlap_MultiProtocol_EndToEnd(t *testing.T) {
	// Use .879s sub-second offset so +63ms/+110ms fall in sec S and +203ms
	// genuinely crosses into sec S+1 (matching real recorded second ticks).
	base := time.Date(2026, 12, 25, 11, 0, 0, 879_471_581, time.UTC)
	sec := base.Unix()
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }

	t.Run("mysql_selected_and_nested_partner_two_tier", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "0")
		var instr *realExactHTTPInstr

		const mysqlAddr = "mysql.local:3306"
		const serverCaps uint32 = mysql.CLIENT_PROTOCOL_41 | mysql.CLIENT_SECURE_CONNECTION | mysql.CLIENT_PLUGIN_AUTH | mysql.CLIENT_DEPRECATE_EOF | mysql.CLIENT_CONNECT_WITH_DB
		hr41 := &mysql.HandshakeResponse41Packet{
			CapabilityFlags: serverCaps,
			MaxPacketSize:   1 << 24,
			CharacterSet:    0x21,
			Username:        "app",
			AuthResponse:    bytes.Repeat([]byte{0xAB}, 20),
			Database:        "orders",
			AuthPluginName:  string(mysql.Native),
		}
		hsMock := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    "mysql-hs",
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":     "config",
					"connID":   "c1",
					"destAddr": mysqlAddr,
				},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{SequenceID: 1},
							Type:   mysql.HandshakeResponse41,
						},
						Message: hr41,
					},
				}},
				MySQLResponses: []mysql.Response{
					{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{SequenceID: 0},
								Type:   mysql.AuthStatusToString(mysql.HandshakeV10),
							},
							Message: &mysql.HandshakeV10Packet{
								ProtocolVersion: 0x0a,
								ServerVersion:   "8.0.36",
								ConnectionID:    7,
								AuthPluginData:  bytes.Repeat([]byte{0x11}, 20),
								CapabilityFlags: serverCaps,
								CharacterSet:    0x21,
								StatusFlags:     0x02,
								AuthPluginName:  string(mysql.Native),
							},
						},
					},
					{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{SequenceID: 2},
								Type:   mysql.StatusToString(mysql.OK),
							},
							Message: &mysql.OKPacket{Header: mysql.OK, StatusFlags: 2},
						},
					},
				},
				ReqTimestampMock: ms(-100),
				ResTimestampMock: ms(-90),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:        models.LifetimeSession,
				LifetimeDerived: true,
			},
		}

		mkMySQLMock := func(name, sqlText string, insertID uint64, at time.Time) *models.Mock {
			return &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.MySQL,
				Name:    name,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						"type":                     "MySQL",
						models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
						"connID":                   "c1",
						"destAddr":                 mysqlAddr,
					},
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{SequenceID: 0},
								Type:   "COM_QUERY",
							},
							Message: &mysql.QueryPacket{Command: 0x03, Query: sqlText},
						},
					}},
					MySQLResponses: []mysql.Response{{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{
								Header: &mysql.Header{SequenceID: 1},
								Type:   mysql.StatusToString(mysql.OK),
							},
							Message: &mysql.OKPacket{
								Header:       mysql.OK,
								AffectedRows: 1,
								LastInsertID: insertID,
								StatusFlags:  2,
							},
						},
					}},
					ReqTimestampMock: at,
					ResTimestampMock: at.Add(2 * time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{
					Lifetime:        models.LifetimePerTest,
					LifetimeDerived: true,
				},
			}
		}

		readMySQLPkt := func(c net.Conn) ([]byte, error) {
			var hdr [4]byte
			if _, err := io.ReadFull(c, hdr[:]); err != nil {
				return nil, err
			}
			n := int(hdr[0]) | int(hdr[1])<<8 | int(hdr[2])<<16
			buf := make([]byte, n)
			if _, err := io.ReadFull(c, buf); err != nil {
				return nil, err
			}
			return buf, nil
		}
		sendMySQLPkt := func(c net.Conn, seq uint8, payload []byte) error {
			pkt := make([]byte, 4, 4+len(payload))
			binary.LittleEndian.PutUint32(pkt, uint32(len(payload)))
			pkt[3] = seq
			_, err := c.Write(append(pkt, payload...))
			return err
		}

		app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
			mux.HandleFunc("/orders", func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(strings.NewReader(string(raw)))
				a.record(r)
				var req struct {
					Items int `json:"items"`
				}
				_ = json.Unmarshal(raw, &req)
				clientConn, serverConn := net.Pipe()
				defer func() { _ = clientConn.Close() }()
				rctx := context.WithValue(r.Context(), models.ClientConnectionIDKey, "c1")
				done := make(chan error, 1)
				go func() {
					defer func() { _ = serverConn.Close() }()
					done <- mysqlReplayer.Replay(rctx, zap.NewNop(), serverConn, &models.ConditionalDstCfg{Addr: mysqlAddr}, instr.mm, models.OutgoingOptions{})
				}()
				_ = clientConn.SetDeadline(time.Now().Add(5 * time.Second))
				if _, err := readMySQLPkt(clientConn); err != nil {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, "mysql_greet_err:"+err.Error())
					_ = clientConn.Close()
					<-done
					return
				}
				hrPayload, err := mysqlConnPhase.EncodeHandshakeResponse41(rctx, zap.NewNop(), hr41)
				if err != nil {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, "mysql_hr41_err:"+err.Error())
					_ = clientConn.Close()
					<-done
					return
				}
				if err := sendMySQLPkt(clientConn, 1, hrPayload); err != nil {
					w.WriteHeader(http.StatusBadGateway)
					_ = clientConn.Close()
					<-done
					return
				}
				if okPkt, err := readMySQLPkt(clientConn); err != nil || len(okPkt) == 0 || okPkt[0] != mysql.OK {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, fmt.Sprintf("mysql_auth_err:%v", err))
					_ = clientConn.Close()
					<-done
					return
				}
				vals := make([]string, 0, req.Items)
				for i := 0; i < req.Items; i++ {
					callAt := time.Now().UTC().Add(time.Duration(i) * time.Second).Format(time.RFC3339)
					queryText := fmt.Sprintf("INSERT INTO orders (at) VALUES ('%s')", callAt)
					qPayload := append([]byte{0x03}, []byte(queryText)...)
					if err := sendMySQLPkt(clientConn, 0, qPayload); err != nil {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, "mysql_send_err:"+err.Error())
						_ = clientConn.Close()
						<-done
						return
					}
					respPkt, err := readMySQLPkt(clientConn)
					if err != nil || len(respPkt) < 3 || respPkt[0] != mysql.OK {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, fmt.Sprintf("mysql_query_%d_miss:%v:vals=%v", i+1, err, vals))
						_ = clientConn.Close()
						<-done
						return
					}
					// OK packet layout: [0x00][affectedRows (1 byte)][lastInsertID (1 byte < 251)]...
					vals = append(vals, fmt.Sprintf("%d", respPkt[2]))
				}
				_ = clientConn.Close()
				<-done
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, fmt.Sprintf(`{"answer":"%s"}`, strings.Join(vals, " ")))
			})
		})

		ts1 := time.Unix(sec, 0).UTC().Format(time.RFC3339)
		ts2 := time.Unix(sec+1, 0).UTC().Format(time.RFC3339)
		tc1 := tmplCase(1, app.addr, http.MethodPost, "/orders", map[string]string{"Content-Type": "application/json", "X-From": "1"}, `{"items":1}`,
			recorded(200, map[string]string{"Content-Type": "application/json"}, `{"answer":"1"}`, nil))
		tc1.Name = "mysql-1"
		tc1.HTTPReq.Timestamp, tc1.HTTPResp.Timestamp = ms(0), ms(101)

		tc2 := tmplCase(2, app.addr, http.MethodPost, "/orders", map[string]string{"Content-Type": "application/json", "X-From": "2"}, `{"items":2}`,
			recorded(200, map[string]string{"Content-Type": "application/json"}, `{"answer":"2 3"}`, nil))
		tc2.Name = "mysql-2"
		tc2.HTTPReq.Timestamp, tc2.HTTPResp.Timestamp = ms(32), ms(253)

		tc3 := tmplCase(3, app.addr, http.MethodPost, "/orders", map[string]string{"Content-Type": "application/json", "X-From": "3"}, `{"items":1}`,
			recorded(200, map[string]string{"Content-Type": "application/json"}, `{"answer":"99"}`, nil))
		tc3.Name = "mysql-3"
		tc3.HTTPReq.Timestamp, tc3.HTTPResp.Timestamp = ms(105), ms(150)

		m0 := mkMySQLMock("mysql-m0", fmt.Sprintf("INSERT INTO orders (at) VALUES ('%s')", ts1), 1, ms(11))
		m1 := mkMySQLMock("mysql-m1", fmt.Sprintf("INSERT INTO orders (at) VALUES ('%s')", ts1), 2, ms(63))
		m3 := mkMySQLMock("mysql-m3", fmt.Sprintf("INSERT INTO orders (at) VALUES ('%s')", ts1), 99, ms(110))
		m2 := mkMySQLMock("mysql-m2", fmt.Sprintf("INSERT INTO orders (at) VALUES ('%s')", ts2), 3, ms(203))
		mocks := []*models.Mock{m0, m1, m3, m2}

		baseInstr := &prInstr{}
		instr = newRealExactHTTPInstr(baseInstr, true)
		t.Cleanup(func() { instr.mm.Close() })
		h := newTmplHarness(t, &tmplConf{}, []*models.TestCase{tc1, tc2, tc3}, nil)
		h.r.config.Test.SelectedTests = map[string][]string{"test-set-0": {"mysql-2"}}
		h.r.mockDB = &withUnfilteredMockDB{prMockDB: &prMockDB{filtered: mocks}, unfiltered: []*models.Mock{hsMock}}
		h.r.mappingDB = &prMappingDB{}
		instr.cases = []*models.TestCase{tc1, tc2, tc3}
		h.r.instrumentation = instr
		h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)
		h.run(t)

		if conc := instr.sentConcByTC["mysql-2"]; slices.Contains(conc, "mysql-m0") {
			t.Fatalf("mysql-2 leaked unselected T1 out-of-window mock mysql-m0: %v", conc)
		}
		if res := h.result(t, "mysql-2"); res.Status != models.TestStatusPassed {
			rem, _ := instr.mm.GetPerTestMocksInWindow()
			var remDesc []string
			for _, rm := range rem {
				remDesc = append(remDesc, rm.Name)
			}
			t.Fatalf("mysql-2 failed: status=%s body=%q want=%q conc=%v rem=%v", res.Status, res.Res.Body, `{"answer":"2 3"}`, instr.sentConcByTC["mysql-2"], remDesc)
		}
	})

	// Generic wire E2E (PostgreSQL, Redis, MongoDB) + native overlap-planner
	// verification for PostgresV3, REDIS, and Mongo model kinds.
	mkGenericMock := func(name, protoTag, reqText, respText string, at time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"name":                     protoTag,
					"type":                     "Generic",
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				},
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: models.String, Data: reqText}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: models.String, Data: respText}},
				}},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(2 * time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:        models.LifetimePerTest,
				LifetimeDerived: true,
			},
		}
	}

	ts1 := time.Unix(sec, 0).UTC().Format(time.RFC3339)
	ts2 := time.Unix(sec+1, 0).UTC().Format(time.RFC3339)

	for _, proto := range []struct {
		name     string
		port     uint
		reqForTS func(ts string) string
		nativeMk func(name, ts string, at time.Time) *models.Mock
	}{
		{
			name: "postgres",
			port: 5432,
			reqForTS: func(ts string) string {
				return fmt.Sprintf("INSERT INTO orders SET at=%s", ts)
			},
			nativeMk: func(name, ts string, at time.Time) *models.Mock {
				return &models.Mock{
					Version: models.GetVersion(),
					Kind:    models.PostgresV3,
					Name:    name,
					Spec: models.MockSpec{
						Metadata: map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
						PostgresV3: &models.PostgresV3Spec{
							Type: models.PostgresV3TypeQuery,
							Query: &models.PostgresV3QuerySpec{
								SQLNormalized: "INSERT INTO orders (at) VALUES ($1)",
								BindValues:    models.PostgresV3Cells{{Value: ts}},
							},
						},
						ReqTimestampMock: at,
						ResTimestampMock: at.Add(2 * time.Millisecond),
					},
					TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
				}
			},
		},
		{
			name: "redis",
			port: 6379,
			reqForTS: func(ts string) string {
				return fmt.Sprintf("*3\r\n$3\r\nSET\r\n$6\r\norders\r\n$%d\r\n%s\r\n", len(ts), ts)
			},
			nativeMk: func(name, ts string, at time.Time) *models.Mock {
				return &models.Mock{
					Version: models.GetVersion(),
					Kind:    models.REDIS,
					Name:    name,
					Spec: models.MockSpec{
						Metadata: map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
						GenericRequests: []models.Payload{{
							Origin:  models.FromClient,
							Message: []models.OutputBinary{{Type: models.String, Data: fmt.Sprintf("*3\r\n$3\r\nSET\r\n$6\r\norders\r\n$%d\r\n%s\r\n", len(ts), ts)}},
						}},
						ReqTimestampMock: at,
						ResTimestampMock: at.Add(2 * time.Millisecond),
					},
					TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
				}
			},
		},
		{
			name: "mongodb",
			port: 27017,
			reqForTS: func(ts string) string {
				return fmt.Sprintf(`{"insert":"orders","documents":[{"at":"%s"}]}`, ts)
			},
			nativeMk: func(name, ts string, at time.Time) *models.Mock {
				return &models.Mock{
					Version: models.GetVersion(),
					Kind:    models.Mongo,
					Name:    name,
					Spec: models.MockSpec{
						Metadata: map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
						MongoRequests: []models.MongoRequest{{
							Header: &models.MongoHeader{Opcode: 2013},
							Message: &models.MongoOpMessage{
								Sections: []string{fmt.Sprintf(`{"insert":"orders","documents":[{"at":"%s"}]}`, ts)},
							},
						}},
						ReqTimestampMock: at,
						ResTimestampMock: at.Add(2 * time.Millisecond),
					},
					TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
				}
			},
		},
	} {
		t.Run(proto.name+"_selected_and_nested_partner_two_tier", func(t *testing.T) {
			t.Setenv(provenswitch.Env, "0")
			var instr *realExactHTTPInstr
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/orders", func(w http.ResponseWriter, r *http.Request) {
					raw, _ := io.ReadAll(r.Body)
					r.Body = io.NopCloser(strings.NewReader(string(raw)))
					a.record(r)
					var req struct {
						Items int `json:"items"`
					}
					_ = json.Unmarshal(raw, &req)
					vals := make([]string, 0, req.Items)
					for i := 0; i < req.Items; i++ {
						callTS := time.Now().UTC().Add(time.Duration(i) * time.Second).Format(time.RFC3339)
						liveWire := []byte(proto.reqForTS(callTS))
						reply, err := instr.callUpstreamThroughGeneric(r.Context(), proto.name+".local", proto.port, liveWire)
						if err != nil {
							w.WriteHeader(http.StatusBadGateway)
							_, _ = io.WriteString(w, fmt.Sprintf("%s_call_%d_miss:%v:vals=%v", proto.name, i+1, err, vals))
							return
						}
						vals = append(vals, strings.TrimSpace(string(reply)))
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, fmt.Sprintf(`{"answer":"%s"}`, strings.Join(vals, " ")))
				})
			})

			tc1 := tmplCase(1, app.addr, http.MethodPost, "/orders", map[string]string{"Content-Type": "application/json", "X-From": "1"}, `{"items":1}`,
				recorded(200, map[string]string{"Content-Type": "application/json"}, `{"answer":"1"}`, nil))
			tc1.Name = proto.name + "-1"
			tc1.HTTPReq.Timestamp, tc1.HTTPResp.Timestamp = ms(0), ms(101)

			tc2 := tmplCase(2, app.addr, http.MethodPost, "/orders", map[string]string{"Content-Type": "application/json", "X-From": "2"}, `{"items":2}`,
				recorded(200, map[string]string{"Content-Type": "application/json"}, `{"answer":"2 3"}`, nil))
			tc2.Name = proto.name + "-2"
			tc2.HTTPReq.Timestamp, tc2.HTTPResp.Timestamp = ms(32), ms(253)

			tc3 := tmplCase(3, app.addr, http.MethodPost, "/orders", map[string]string{"Content-Type": "application/json", "X-From": "3"}, `{"items":1}`,
				recorded(200, map[string]string{"Content-Type": "application/json"}, `{"answer":"99"}`, nil))
			tc3.Name = proto.name + "-3"
			tc3.HTTPReq.Timestamp, tc3.HTTPResp.Timestamp = ms(105), ms(150)

			cases := []*models.TestCase{tc1, tc2, tc3}

			// 1. Verify native protocol kind planner (no out-of-window leak + tier-1 prefix).
			nativeMocks := []*models.Mock{
				proto.nativeMk(proto.name+"-n0", ts1, ms(11)),
				proto.nativeMk(proto.name+"-n1", ts1, ms(63)),
				proto.nativeMk(proto.name+"-n3", ts1, ms(110)),
				proto.nativeMk(proto.name+"-n2", ts2, ms(203)),
			}
			cfg := &config.Config{}
			cfg.Test.SelectedTests = map[string][]string{"test-set-0": {tc2.Name}}
			r := &Replayer{logger: zap.NewNop(), config: cfg, instrumentation: servesConcurrent(true)}
			wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, nativeMocks, nil)
			p := newExactPlanWithExcluded(wm, worker, nil, nativeMocks, nil)
			r.exact = p
			r.planOverlapCandidates("test-set-0", cases, nil, true, nativeMocks, nil)
			nativeConc := p.concurrentServing(tc2.Name)
			if slices.Contains(nativeConc, proto.name+"-n0") {
				t.Fatalf("%s native planner leaked unselected T1 mock-n0: %v", proto.name, nativeConc)
			}
			if len(nativeConc) < 2 || nativeConc[0] != proto.name+"-n1" || nativeConc[1] != proto.name+"-n2" {
				t.Fatalf("%s native planner tier-1 prefix = %v, want [n1 n2] ahead of n3",
					proto.name, nativeConc)
			}

			// 2. End-to-end replay through real integrations/generic + real MockManager.
			genMocks := []*models.Mock{
				mkGenericMock(proto.name+"-m0", proto.name, proto.reqForTS(ts1), "1", ms(11)),
				mkGenericMock(proto.name+"-m1", proto.name, proto.reqForTS(ts1), "2", ms(63)),
				mkGenericMock(proto.name+"-m3", proto.name, proto.reqForTS(ts1), "99", ms(110)),
				mkGenericMock(proto.name+"-m2", proto.name, proto.reqForTS(ts2), "3", ms(203)),
			}
			baseInstr := &prInstr{}
			instr = newRealExactHTTPInstr(baseInstr, true)
			t.Cleanup(func() { instr.mm.Close() })
			h := runOrdersHarness(t, cases, genMocks, []string{tc2.Name}, nil, instr)

			if conc := instr.sentConcByTC[tc2.Name]; slices.Contains(conc, proto.name+"-m0") {
				t.Fatalf("%s E2E leaked unselected T1 out-of-window mock-m0: %v", proto.name, conc)
			}
			if res := h.result(t, tc2.Name); res.Status != models.TestStatusPassed {
				t.Fatalf("%s E2E failed: status=%s body=%q want=%q", proto.name, res.Status, res.Res.Body, `{"answer":"2 3"}`)
			}
		})
	}
}

// TestSelectedOverlap_SpanningUnfinishedWithLateFinished_BorrowExact verifies
// that when test 0 spans [0, 10000ms] and remains unfinished (e.g. deferred
// SSE or unselected test) while test 4999 [9990ms, 10000ms] finishes leaving
// an unused recording, a mid-component test whose in-window mock was stolen
// borrows test 4999's leftover in O(log N) without borrowing from unfinished
// tests, and retrying test 4999 clears its finished state cleanly.
func TestSelectedOverlap_SpanningUnfinishedWithLateFinished_BorrowExact(t *testing.T) {
	const nShort = 5000
	base := time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC)

	run := func(t *testing.T, spanSelected bool, spanMockOffset time.Duration) {
		t.Helper()
		cases := make([]*models.TestCase, 0, nShort+1)
		mocks := make([]*models.Mock, 0, nShort+1)

		tcSpan := tmplCase(0, "127.0.0.1:8080", http.MethodPost, "/span", nil, "", recorded(200, nil, "ok", nil))
		tcSpan.Name = "test-span"
		tcSpan.HTTPReq.Timestamp = base
		tcSpan.HTTPResp.Timestamp = base.Add(10_000 * time.Millisecond)
		cases = append(cases, tcSpan)
		mSpan := recordedHTTPPostMock("mock-span", "audit.local", "/track", `{"event":"click"}`, `{"ok":true}`, base.Add(spanMockOffset))
		mocks = append(mocks, mSpan)

		for i := 0; i < nShort; i++ {
			start := base.Add(time.Duration(i*2) * time.Millisecond)
			end := start.Add(10 * time.Millisecond)
			tc := tmplCase(i+1, "127.0.0.1:8080", http.MethodPost, "/req", nil, "", recorded(200, nil, "ok", nil))
			tc.Name = fmt.Sprintf("test-%d", i+1)
			tc.HTTPReq.Timestamp = start
			tc.HTTPResp.Timestamp = end
			cases = append(cases, tc)

			mk := recordedHTTPPostMock(fmt.Sprintf("mock-%d", i+1), "audit.local", "/track", `{"event":"click"}`, `{"ok":true}`, start.Add(5*time.Millisecond))
			mocks = append(mocks, mk)
		}

		cfg := &config.Config{}
		if !spanSelected {
			cfg.Test.SelectedTests = map[string][]string{"span-late-fin": {"test-1000", "test-1001", "test-5000"}}
		}

		r := &Replayer{logger: zap.NewNop(), config: cfg, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("span-late-fin", cases, "no-mappings", nil, mocks)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks)
		r.exact = p
		r.planOverlapCandidates("span-late-fin", cases, nil, true, mocks)

		// test-5000 (last window [9998ms, 10008ms]) finishes without consuming
		// mock-5000, while test-span [0, 10000ms] stays unfinished.
		// test-1000 steals mock-1001 from test-1001's window [2000ms, 2010ms],
		// opening fallback for test-1001.
		p.noteOverlapBegin("test-5000")
		p.noteOverlapDone("test-5000", nil)
		p.noteOverlapBegin("test-1000")
		p.noteOverlapDone("test-1000", []models.MockState{{Name: "mock-1001"}})

		p.noteOverlapBegin("test-1001")
		cands := p.overlapCandidatesFor("test-1001")
		if !slices.Contains(cands, "mock-5000") {
			t.Fatalf("expected test-1001 to borrow finished test-5000 leftover mock-5000, got len=%d tail=%v", len(cands), cands)
		}
		if slices.Contains(cands, "mock-span") {
			t.Fatalf("test-1001 must NOT borrow unfinished test-span recording mock-span: len=%d", len(cands))
		}
		if slices.Contains(cands, "mock-500") {
			t.Fatalf("test-1001 must NOT borrow non-overlapping earlier unfinished test-500 recording mock-500: len=%d", len(cands))
		}
		if slices.Contains(cands, "mock-2500") {
			t.Fatalf("test-1001 must NOT borrow unfinished test-2500 recording mock-2500: len=%d", len(cands))
		}

		// Retrying test-5000 clears its finished state in the segment tree so
		// test-1001 can no longer borrow mock-5000.
		p.noteOverlapBegin("test-5000")
		candsAfterRetry := p.overlapCandidatesFor("test-1001")
		if slices.Contains(candsAfterRetry, "mock-5000") {
			t.Fatalf("after retrying test-5000, test-1001 must NOT borrow mock-5000: len=%d", len(candsAfterRetry))
		}
	}

	t.Run("unselected_spanning_test", func(t *testing.T) {
		run(t, false, 1*time.Millisecond)
	})
	t.Run("selected_spanning_test_post_window_mock", func(t *testing.T) {
		run(t, true, 9000*time.Millisecond)
	})
}

// TestSelectedOverlap_FallbackSkipsOtherForcedUnselected verifies that when
// component fallback is open for T2 (shapeInWinStolen > 0) and an outside-
// window recording is covered by a finished enclosing partner T1 yet forced
// to another unfinished test T3:
//   - when T3 is unselected or ignored, fallback hides T3's forced recording
//     while still borrowing T1's unforced leftover;
//   - when T3 is selected, the recording remains reachable so a reordered test
//     needing a lazy call is not refused.
func TestSelectedOverlap_FallbackSkipsOtherForcedUnselected(t *testing.T) {
	base := time.Date(2026, 12, 25, 11, 20, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }

	run := func(t *testing.T, cfg *config.Config, wantForced bool) {
		t.Helper()
		tc1 := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/outer", nil, "", recorded(200, nil, "ok", nil))
		tc1.Name = "test-1"
		tc1.HTTPReq.Timestamp, tc1.HTTPResp.Timestamp = ms(0), ms(100)

		tc3 := tmplCase(3, "127.0.0.1:8080", http.MethodPost, "/inner", nil, "", recorded(200, nil, "ok", nil))
		tc3.Name = "test-3"
		tc3.HTTPReq.Timestamp, tc3.HTTPResp.Timestamp = ms(10), ms(30)

		tc2 := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/late", nil, "", recorded(200, nil, "ok", nil))
		tc2.Name = "test-2"
		tc2.HTTPReq.Timestamp, tc2.HTTPResp.Timestamp = ms(60), ms(100)

		cases := []*models.TestCase{tc1, tc3, tc2}
		m1 := recordedHTTPPostMock("mock-t1", "svc.local", "/marks", `{"at":1}`, `{"value":"1"}`, ms(5))
		mForced := recordedHTTPPostMock("mock-forced-t3", "svc.local", "/marks", `{"at":1}`, `{"value":"3"}`, ms(20))
		m2 := recordedHTTPPostMock("mock-t2", "svc.local", "/marks", `{"at":1}`, `{"value":"2"}`, ms(70))
		mocks := []*models.Mock{m1, mForced, m2}

		counts := map[string][]models.MockEntry{
			"test-1": {{Name: "mock-t1", Kind: string(models.HTTP)}},
			"test-3": {{Name: "mock-forced-t3", Kind: string(models.HTTP)}},
			"test-2": {{Name: "mock-t2", Kind: string(models.HTTP)}},
		}

		r := &Replayer{logger: zap.NewNop(), config: cfg, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidatesWithCounts("test-set-0", cases, nil, true, counts, mocks, nil)

		op := p.overlap
		op.ensureWinIndex()
		op.ensureMockIndex()
		mForcedIdx := int(op.mockIdxByName["mock-forced-t3"])
		w3 := op.winIdxByTest["test-3"]
		if got := op.forcedOwnerOf(mForcedIdx); got != w3 {
			t.Fatalf("expected mock-forced-t3 to be forced to test-3 (%d), got %d", w3, got)
		}

		// test-1 finishes and steals mock-t2 inside test-2's window, leaving
		// mock-t1 unused. test-3 stays unfinished.
		p.noteOverlapBegin("test-1")
		p.noteOverlapDone("test-1", []models.MockState{{Name: "mock-t2"}})

		p.noteOverlapBegin("test-2")
		cands := p.overlapCandidatesFor("test-2")
		if !slices.Contains(cands, "mock-t1") {
			t.Fatalf("expected test-2 fallback to borrow finished test-1 leftover mock-t1, got %v", cands)
		}
		gotForced := slices.Contains(cands, "mock-forced-t3")
		if gotForced != wantForced {
			t.Fatalf("test-2 fallback mock-forced-t3 present=%v, want %v (cands=%v)", gotForced, wantForced, cands)
		}
	}

	t.Run("unselected_forced_owner_stays_hidden", func(t *testing.T) {
		cfg := &config.Config{}
		cfg.Test.SelectedTests = map[string][]string{"test-set-0": {"test-1", "test-2"}}
		run(t, cfg, false)
	})

	t.Run("ignored_forced_owner_stays_hidden", func(t *testing.T) {
		cfg := &config.Config{}
		cfg.Test.IgnoredTests = map[string][]string{"test-set-0": {"test-3"}}
		run(t, cfg, false)
	})

	t.Run("selected_forced_owner_reachable_under_finished_partner", func(t *testing.T) {
		run(t, &config.Config{}, true)
	})
}

// TestSelectedOverlap_RetryPassingCycle_ResetsOverlapState verifies that
// rewindConsumedForRetryCycle clears stale finished and consumedBy state from
// cycle 0 so cycle 1 starts with clean overlap planning and never lets T1
// borrow T2's recordings before T2 has run in cycle 1.
func TestSelectedOverlap_RetryPassingCycle_ResetsOverlapState(t *testing.T) {
	base := time.Date(2026, 12, 25, 11, 25, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }

	tc1 := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/orders", nil, "", recorded(200, nil, "ok", nil))
	tc1.Name = "post-orders-1"
	tc1.HTTPReq.Timestamp, tc1.HTTPResp.Timestamp = ms(0), ms(101)

	tc2 := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/orders", nil, "", recorded(200, nil, "ok", nil))
	tc2.Name = "post-orders-2"
	tc2.HTTPReq.Timestamp, tc2.HTTPResp.Timestamp = ms(32), ms(253)

	cases := []*models.TestCase{tc1, tc2}
	m0 := recordedHTTPPostMock("mock-0", "retry.local", "/marks", `{"at":1}`, `{"value":"1"}`, ms(11))
	m1 := recordedHTTPPostMock("mock-1", "retry.local", "/marks", `{"at":1}`, `{"value":"2"}`, ms(63))
	m2 := recordedHTTPPostMock("mock-2", "retry.local", "/marks", `{"at":1}`, `{"value":"3"}`, ms(203))
	mocks := []*models.Mock{m0, m1, m2}

	r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
	wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, mocks, nil)
	p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
	r.exact = p
	r.planOverlapCandidates("test-set-0", cases, nil, true, mocks, nil)

	// Cycle 0: T1 steals mock-1, then T2 borrows T1's leftover mock-0 and
	// leaves mock-2 unused.
	p.noteOverlapBegin("post-orders-1")
	p.noteOverlapDone("post-orders-1", []models.MockState{{Name: "mock-1"}})
	p.noteOverlapBegin("post-orders-2")
	p.noteOverlapDone("post-orders-2", []models.MockState{{Name: "mock-0"}})

	// Rewind for RetryPassing cycle 1.
	total := models.NewConsumedHistory(0)
	total.Set(models.MockState{Name: "mock-1"})
	total.Set(models.MockState{Name: "mock-0"})
	_ = r.rewindConsumedForRetryCycle(total, nil, map[string]models.MockState{})

	// Cycle 1: T1 runs first -- must see its own mock-0, egFreeBits restored,
	// and must NOT see stale finished[T2] or borrow T2's outside-window mock-2.
	op := p.overlap
	op.ensureMockIndex()
	for _, nm := range []string{"mock-0", "mock-1"} {
		mIdx := op.mockIdxByName[nm]
		egID := op.mockExactGroup[mIdx]
		pos := op.mockExactPos[mIdx]
		if op.egFreeBits[egID][pos>>6]&(uint64(1)<<(uint(pos)&63)) == 0 {
			t.Fatalf("cycle 1 %s bit in egFreeBits remained cleared after rewind", nm)
		}
	}
	p.noteOverlapBegin("post-orders-1")
	cands1 := p.overlapCandidatesFor("post-orders-1")
	if !slices.Contains(cands1, "mock-0") {
		t.Fatalf("cycle 1 post-orders-1 missing own mock-0 after rewind: %v", cands1)
	}
	if slices.Contains(cands1, "mock-2") {
		t.Fatalf("cycle 1 post-orders-1 borrowed stale cycle-0 T2 mock-2 after rewind: %v", cands1)
	}
}

// TestSelectedOverlap_SlimDiskMocks_IndexTestSetMocks_FallbackGating writes a
// real mocks.yaml via mockdb.InsertMock and reloads slim disk-backed stubs via
// IndexTestSetMocks(WithOverlapRanges), proving fallback gating and finished-
// partner borrowing work identically on slim recordings.
func TestSelectedOverlap_SlimDiskMocks_IndexTestSetMocks_FallbackGating(t *testing.T) {
	base := time.Date(2026, 12, 25, 11, 30, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }

	tc1 := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/orders", nil, "", recorded(200, nil, "ok", nil))
	tc1.Name = "post-orders-1"
	tc1.HTTPReq.Timestamp, tc1.HTTPResp.Timestamp = ms(0), ms(101)

	tc2 := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/orders", nil, "", recorded(200, nil, "ok", nil))
	tc2.Name = "post-orders-2"
	tc2.HTTPReq.Timestamp, tc2.HTTPResp.Timestamp = ms(32), ms(253)

	cases := []*models.TestCase{tc1, tc2}

	dir := t.TempDir()
	ctx := context.Background()
	ys := mockdb.New(zap.NewNop(), dir, "mocks")
	for _, spec := range []struct {
		at   time.Time
		body string
	}{
		{at: ms(11), body: `{"at":1}`},
		{at: ms(63), body: `{"at":1}`},
		{at: ms(203), body: `{"at":2}`},
	} {
		mk := recordedHTTPPostMock("", "slim.local", "/marks", spec.body, `{"value":"ok"}`, spec.at)
		if err := ys.InsertMock(ctx, mk, "test-set-0"); err != nil {
			t.Fatalf("InsertMock: %v", err)
		}
	}
	if err := ys.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	set, err := ys.IndexTestSetMocks(models.WithOverlapRanges(ctx, models.OverlapRangesOf(cases)), "test-set-0", models.BaseTime, base.Add(time.Hour), nil, nil)
	if err != nil {
		t.Fatalf("IndexTestSetMocks: %v", err)
	}
	loaded := append(append([]*models.Mock(nil), set.Filtered...), set.Unfiltered...)
	var m0Name, m1Name string
	for _, mk := range loaded {
		switch mk.Spec.ReqTimestampMock.UnixNano() {
		case ms(11).UnixNano():
			m0Name = mk.Name
		case ms(63).UnixNano():
			m1Name = mk.Name
		}
	}
	if m0Name == "" || m1Name == "" {
		t.Fatalf("failed to locate indexed slim mocks: m0=%q m1=%q", m0Name, m1Name)
	}

	// Unselected T1: T2 must NOT borrow T1's outside-window m0.
	unselCfg := &config.Config{}
	unselCfg.Test.SelectedTests = map[string][]string{"test-set-0": {"post-orders-2"}}
	rUnsel := &Replayer{logger: zap.NewNop(), config: unselCfg, instrumentation: servesConcurrent(true)}
	wmU, workerU, _ := rUnsel.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, set.Filtered, set.Unfiltered)
	pU := newExactPlanWithExcluded(wmU, workerU, nil, set.Filtered, set.Unfiltered)
	rUnsel.exact = pU
	rUnsel.planOverlapCandidates("test-set-0", cases, nil, true, set.Filtered, set.Unfiltered)
	pU.noteOverlapBegin("post-orders-2")
	if cands := pU.overlapCandidatesFor("post-orders-2"); slices.Contains(cands, m0Name) {
		t.Fatalf("slim mocks: post-orders-2 leaked unselected T1 mock %s: %v", m0Name, cands)
	}

	// Finished T1 stole m1 inside T2's window: T2 MUST borrow T1's unused m0.
	r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
	wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, set.Filtered, set.Unfiltered)
	p := newExactPlanWithExcluded(wm, worker, nil, set.Filtered, set.Unfiltered)
	r.exact = p
	r.planOverlapCandidates("test-set-0", cases, nil, true, set.Filtered, set.Unfiltered)
	p.noteOverlapBegin("post-orders-1")
	p.noteOverlapDone("post-orders-1", []models.MockState{{Name: m1Name}})
	p.noteOverlapBegin("post-orders-2")
	if cands := p.overlapCandidatesFor("post-orders-2"); !slices.Contains(cands, m0Name) {
		t.Fatalf("slim mocks: post-orders-2 failed to borrow finished T1 leftover %s after theft: %v", m0Name, cands)
	}
}

// TestSelectedOverlap_PreWindowGroupedAndUncapped verifies that pre-window
// non-delivery recordings of an earlier-started overlapping test are offered
// dead-last to an inner test running first ONLY when the outer owner is
// selected and unfinished (covering grouped distinct-exact calls like
// DynamoDB GetItem / two-scope OAuth, two outer tests sharing a grouped token
// absent from the inner window, and >16 distinct ungrouped pre-window calls),
// while staying hidden when the outer test is unselected or ignored.
func TestSelectedOverlap_PreWindowGroupedAndUncapped(t *testing.T) {
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }

	t.Run("grouped_two_scope_oauth_selected_vs_unselected", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			cfg      *config.Config
			wantFlag bool
		}{
			{name: "outer_selected", cfg: &config.Config{}, wantFlag: true},
			{name: "outer_unselected", cfg: func() *config.Config {
				c := &config.Config{}
				c.Test.SelectedTests = map[string][]string{"test-set-0": {"inner-C"}}
				return c
			}(), wantFlag: false},
			{name: "outer_ignored", cfg: func() *config.Config {
				c := &config.Config{}
				c.Test.IgnoredTests = map[string][]string{"test-set-0": {"outer-O"}}
				return c
			}(), wantFlag: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tcO := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/report", nil, "", recorded(200, nil, "ok", nil))
				tcO.Name = "outer-O"
				tcO.HTTPReq.Timestamp, tcO.HTTPResp.Timestamp = ms(0), ms(400)

				tcC := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/me", nil, "", recorded(200, nil, "ok", nil))
				tcC.Name = "inner-C"
				tcC.HTTPReq.Timestamp, tcC.HTTPResp.Timestamp = ms(60), ms(200)

				cases := []*models.TestCase{tcO, tcC}
				mScopeA := recordedHTTPPostMock("mock-scope-a", "auth.local", "/oauth/token", `{"scope":"flags"}`, `{"token":"A"}`, ms(5))
				mScopeB1 := recordedHTTPPostMock("mock-scope-b1", "auth.local", "/oauth/token", `{"scope":"orders"}`, `{"token":"B1"}`, ms(300))
				mScopeB2 := recordedHTTPPostMock("mock-scope-b2", "auth.local", "/oauth/token", `{"scope":"orders"}`, `{"token":"B2"}`, ms(100))
				mocks := []*models.Mock{mScopeA, mScopeB2, mScopeB1}

				r := &Replayer{logger: zap.NewNop(), config: tc.cfg, instrumentation: servesConcurrent(true)}
				wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, mocks, nil)
				p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
				r.exact = p
				r.planOverlapCandidates("test-set-0", cases, nil, true, mocks, nil)

				p.noteOverlapBegin("inner-C")
				cands := p.overlapCandidatesFor("inner-C")
				got := slices.Contains(cands, "mock-scope-a")
				if got != tc.wantFlag {
					t.Fatalf("inner-C mock-scope-a present=%v, want %v (cands=%v)", got, tc.wantFlag, cands)
				}
				if tc.wantFlag && len(cands) > 0 && cands[len(cands)-1] != "mock-scope-a" {
					t.Fatalf("expected mock-scope-a dead-last in inner-C candidates, got %v", cands)
				}
			})
		}
	})

	t.Run("two_outers_grouped_token_absent_from_inner", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			cfg       *config.Config
			wantToken bool
		}{
			{name: "outers_selected", cfg: &config.Config{}, wantToken: true},
			{name: "outers_unselected", cfg: func() *config.Config {
				c := &config.Config{}
				c.Test.SelectedTests = map[string][]string{"test-set-0": {"inner-C"}}
				return c
			}(), wantToken: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tcO1 := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/o1", nil, "", recorded(200, nil, "ok", nil))
				tcO1.Name = "outer-O1"
				tcO1.HTTPReq.Timestamp, tcO1.HTTPResp.Timestamp = ms(0), ms(110)

				tcO2 := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/o2", nil, "", recorded(200, nil, "ok", nil))
				tcO2.Name = "outer-O2"
				tcO2.HTTPReq.Timestamp, tcO2.HTTPResp.Timestamp = ms(2), ms(100)

				tcC := tmplCase(3, "127.0.0.1:8080", http.MethodPost, "/c", nil, "", recorded(200, nil, "ok", nil))
				tcC.Name = "inner-C"
				tcC.HTTPReq.Timestamp, tcC.HTTPResp.Timestamp = ms(25), ms(90)

				cases := []*models.TestCase{tcO1, tcO2, tcC}
				mTok1 := recordedHTTPPostMock("mock-tok-1", "auth.local", "/oauth/token", `{"grant":"cc"}`, `{"token":"1"}`, ms(5))
				mTok2 := recordedHTTPPostMock("mock-tok-2", "auth.local", "/oauth/token", `{"grant":"cc"}`, `{"token":"2"}`, ms(6))
				mAudit := recordedHTTPPostMock("mock-audit", "audit.local", "/events", `{"ev":"c"}`, `{"ok":true}`, ms(80))
				mocks := []*models.Mock{mTok1, mTok2, mAudit}

				r := &Replayer{logger: zap.NewNop(), config: tc.cfg, instrumentation: servesConcurrent(true)}
				wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, mocks, nil)
				p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
				r.exact = p
				r.planOverlapCandidates("test-set-0", cases, nil, true, mocks, nil)

				p.noteOverlapBegin("inner-C")
				cands := p.overlapCandidatesFor("inner-C")
				tokCount := 0
				for _, n := range cands {
					if n == "mock-tok-1" || n == "mock-tok-2" {
						tokCount++
					}
				}
				wantCount := 0
				if tc.wantToken {
					wantCount = 2
				}
				if tokCount != wantCount {
					t.Fatalf("inner-C token candidate count=%d, want %d (cands=%v)", tokCount, wantCount, cands)
				}
			})
		}
	})

	t.Run("twenty_distinct_ungrouped_pre_window_calls_uncapped", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			cfg     *config.Config
			wantTok bool
		}{
			{name: "outer_selected", cfg: &config.Config{}, wantTok: true},
			{name: "outer_unselected", cfg: func() *config.Config {
				c := &config.Config{}
				c.Test.SelectedTests = map[string][]string{"test-set-0": {"inner-C"}}
				return c
			}(), wantTok: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tcO := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/outer", nil, "", recorded(200, nil, "ok", nil))
				tcO.Name = "outer-O"
				tcO.HTTPReq.Timestamp, tcO.HTTPResp.Timestamp = ms(0), ms(400)

				tcC := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/inner", nil, "", recorded(200, nil, "ok", nil))
				tcC.Name = "inner-C"
				tcC.HTTPReq.Timestamp, tcC.HTTPResp.Timestamp = ms(60), ms(200)

				cases := []*models.TestCase{tcO, tcC}
				mocks := make([]*models.Mock, 0, 22)
				for i := 1; i <= 19; i++ {
					mocks = append(mocks, recordedHTTPPostMock(
						fmt.Sprintf("mock-pre-%02d", i),
						"svc.local",
						fmt.Sprintf("/pre/%02d", i),
						`{"step":1}`,
						`{"ok":true}`,
						ms(i),
					))
				}
				mocks = append(mocks, recordedHTTPPostMock("mock-tok-20", "auth.local", "/oauth/token", `{"grant":"cc"}`, `{"token":"20"}`, ms(20)))
				mocks = append(mocks, recordedHTTPPostMock("mock-c-1", "orders.local", "/orders", `{"id":1}`, `{"ok":true}`, ms(100)))
				mocks = append(mocks, recordedHTTPPostMock("mock-o-2", "orders.local", "/orders", `{"id":2}`, `{"ok":true}`, ms(300)))

				r := &Replayer{logger: zap.NewNop(), config: tc.cfg, instrumentation: servesConcurrent(true)}
				wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, mocks, nil)
				p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
				r.exact = p
				r.planOverlapCandidates("test-set-0", cases, nil, true, mocks, nil)

				p.noteOverlapBegin("inner-C")
				cands := p.overlapCandidatesFor("inner-C")
				got := slices.Contains(cands, "mock-tok-20")
				if got != tc.wantTok {
					t.Fatalf("inner-C mock-tok-20 present=%v, want %v (len=%d cands=%v)", got, tc.wantTok, len(cands), cands)
				}
			})
		}
	})
}

// TestSelectedOverlap_PreWindowExactGroupNotSuppressedByInWindow verifies that
// an in-window recording does not suppress pre-window recordings of the same
// exact group (or another component's exact group) when:
//  1. two clients differ only by Authorization header (omitted from exactHash),
//  2. the in-window recording was already consumed by another overlapping test,
//  3. the in-window recording is forced to an unselected/ignored test, or
//  4. a boundary-touching adjacent component's recording sits at w.end.
func TestSelectedOverlap_PreWindowExactGroupNotSuppressedByInWindow(t *testing.T) {
	base := time.Date(2026, 12, 26, 1, 0, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }

	t.Run("two_auth_headers_pre_and_in_window", func(t *testing.T) {
		tcO := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/outer", nil, "", recorded(200, nil, "ok", nil))
		tcO.Name = "outer-O"
		tcO.HTTPReq.Timestamp, tcO.HTTPResp.Timestamp = ms(0), ms(100)

		tcC := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/inner", nil, "", recorded(200, nil, "ok", nil))
		tcC.Name = "inner-C"
		tcC.HTTPReq.Timestamp, tcC.HTTPResp.Timestamp = ms(40), ms(80)

		mA := recordedHTTPPostMock("mock-auth-A", "auth.local", "/oauth/token", `{"grant":"cc"}`, `{"token":"tok-A"}`, ms(10))
		mA.Spec.HTTPReq.Header["Authorization"] = "Basic QTpB"
		mB := recordedHTTPPostMock("mock-auth-B", "auth.local", "/oauth/token", `{"grant":"cc"}`, `{"token":"tok-B"}`, ms(50))
		mB.Spec.HTTPReq.Header["Authorization"] = "Basic QjpC"

		cases := []*models.TestCase{tcO, tcC}
		mocks := []*models.Mock{mA, mB}

		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidates("test-set-0", cases, nil, true, mocks, nil)

		p.noteOverlapBegin("inner-C")
		cands := p.overlapCandidatesFor("inner-C")
		if !slices.Contains(cands, "mock-auth-B") || !slices.Contains(cands, "mock-auth-A") {
			t.Fatalf("inner-C must receive both mock-auth-B (in-window) and mock-auth-A (pre-window), got %v", cands)
		}
		if slices.Index(cands, "mock-auth-B") > slices.Index(cands, "mock-auth-A") {
			t.Fatalf("in-window mock-auth-B must rank before pre-window mock-auth-A, got %v", cands)
		}
	})

	t.Run("consumed_in_window_mock_still_offers_pre_window", func(t *testing.T) {
		tcO := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/outer", nil, "", recorded(200, nil, "ok", nil))
		tcO.Name = "outer-O"
		tcO.HTTPReq.Timestamp, tcO.HTTPResp.Timestamp = ms(0), ms(100)

		tcB := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/mid", nil, "", recorded(200, nil, "ok", nil))
		tcB.Name = "mid-B"
		tcB.HTTPReq.Timestamp, tcB.HTTPResp.Timestamp = ms(20), ms(60)

		tcC := tmplCase(3, "127.0.0.1:8080", http.MethodPost, "/inner", nil, "", recorded(200, nil, "ok", nil))
		tcC.Name = "inner-C"
		tcC.HTTPReq.Timestamp, tcC.HTTPResp.Timestamp = ms(40), ms(80)

		m1 := recordedHTTPPostMock("mock-pre-1", "auth.local", "/oauth/token", `{"grant":"cc"}`, `{"token":"tok-1"}`, ms(10))
		m2 := recordedHTTPPostMock("mock-mid-2", "auth.local", "/oauth/token", `{"grant":"cc"}`, `{"token":"tok-2"}`, ms(50))

		cases := []*models.TestCase{tcO, tcB, tcC}
		mocks := []*models.Mock{m1, m2}

		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidates("test-set-0", cases, nil, true, mocks, nil)

		// mid-B runs first and consumes mock-mid-2; inner-C runs before outer-O
		// finishes and still needs outer-O's free pre-window mock-pre-1.
		p.noteOverlapBegin("mid-B")
		p.noteOverlapDone("mid-B", []models.MockState{{Name: "mock-mid-2"}})

		p.noteOverlapBegin("inner-C")
		cands := p.overlapCandidatesFor("inner-C")
		if !slices.Contains(cands, "mock-pre-1") {
			t.Fatalf("inner-C must still receive outer-O pre-window mock-pre-1 after mid-B consumed mock-mid-2, got %v", cands)
		}
		if slices.Contains(cands, "mock-mid-2") {
			t.Fatalf("inner-C must not receive consumed mock-mid-2, got %v", cands)
		}
	})

	t.Run("unselected_forced_in_window_still_offers_pre_window", func(t *testing.T) {
		tcO := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/outer", nil, "", recorded(200, nil, "ok", nil))
		tcO.Name = "outer-O"
		tcO.HTTPReq.Timestamp, tcO.HTTPResp.Timestamp = ms(0), ms(100)

		tcC := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/inner", nil, "", recorded(200, nil, "ok", nil))
		tcC.Name = "inner-C"
		tcC.HTTPReq.Timestamp, tcC.HTTPResp.Timestamp = ms(40), ms(80)

		tcU := tmplCase(3, "127.0.0.1:8080", http.MethodPost, "/unsel", nil, "", recorded(200, nil, "ok", nil))
		tcU.Name = "unsel-U"
		tcU.HTTPReq.Timestamp, tcU.HTTPResp.Timestamp = ms(45), ms(55)

		m1 := recordedHTTPPostMock("mock-pre-1", "auth.local", "/oauth/token", `{"grant":"cc"}`, `{"token":"tok-1"}`, ms(10))
		m2 := recordedHTTPPostMock("mock-unsel-2", "auth.local", "/oauth/token", `{"grant":"cc"}`, `{"token":"tok-2"}`, ms(50))

		cases := []*models.TestCase{tcO, tcC, tcU}
		mocks := []*models.Mock{m1, m2}

		cfg := &config.Config{}
		cfg.Test.SelectedTests = map[string][]string{"test-set-0": {"outer-O", "inner-C"}}

		counts := map[string][]models.MockEntry{
			"outer-O": {{Name: "mock-pre-1", Kind: string(models.HTTP)}},
			"unsel-U": {{Name: "mock-unsel-2", Kind: string(models.HTTP)}},
			"inner-C": nil,
		}

		r := &Replayer{logger: zap.NewNop(), config: cfg, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidatesWithCounts("test-set-0", cases, nil, true, counts, mocks, nil)

		// Verify Step 1 exact-count forcing organically assigned mock-unsel-2
		// to unselected unsel-U so it is hidden from inner-C inside [40, 80].
		op := p.overlap
		op.ensureWinIndex()
		op.ensureMockIndex()
		m2Idx := int(op.mockIdxByName["mock-unsel-2"])
		wU := op.winIdxByTest["unsel-U"]
		if got := op.forcedOwnerOf(m2Idx); got != wU {
			t.Fatalf("expected mock-unsel-2 to be Step-1-forced to unsel-U (%d), got %d", wU, got)
		}

		p.noteOverlapBegin("inner-C")
		cands := p.overlapCandidatesFor("inner-C")
		if !slices.Contains(cands, "mock-pre-1") {
			t.Fatalf("inner-C must still receive outer-O pre-window mock-pre-1 when in-window mock-unsel-2 is hidden, got %v", cands)
		}
		if slices.Contains(cands, "mock-unsel-2") {
			t.Fatalf("inner-C must not receive unselected forced mock-unsel-2, got %v", cands)
		}
	})

	t.Run("boundary_touching_component_does_not_suppress_pre_window", func(t *testing.T) {
		// Component c0 spans [0, 200] with outer-O [0, 200] (m1a at t=10,
		// m1b at t=50 in eg0 of c0) and inner-C [40, 200]. Component c1 starts
		// at t=200 (strict overlap starts a new component when start == prevEnd)
		// with next-N1 [200, 300], next-N2 [220, 280], and m2a at t=200 sitting
		// on inner-C's right boundary.
		tcO := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/outer", nil, "", recorded(200, nil, "ok", nil))
		tcO.Name = "outer-O"
		tcO.HTTPReq.Timestamp, tcO.HTTPResp.Timestamp = ms(0), ms(200)

		tcC := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/inner", nil, "", recorded(200, nil, "ok", nil))
		tcC.Name = "inner-C"
		tcC.HTTPReq.Timestamp, tcC.HTTPResp.Timestamp = ms(40), ms(200)

		tcN1 := tmplCase(3, "127.0.0.1:8080", http.MethodPost, "/next1", nil, "", recorded(200, nil, "ok", nil))
		tcN1.Name = "next-N1"
		tcN1.HTTPReq.Timestamp, tcN1.HTTPResp.Timestamp = ms(200), ms(300)

		tcN2 := tmplCase(4, "127.0.0.1:8080", http.MethodPost, "/next2", nil, "", recorded(200, nil, "ok", nil))
		tcN2.Name = "next-N2"
		tcN2.HTTPReq.Timestamp, tcN2.HTTPResp.Timestamp = ms(220), ms(280)

		m1a := recordedHTTPPostMock("mock-c0-pre-1", "auth.local", "/oauth/token", `{"grant":"cc"}`, `{"token":"tok-c0-1"}`, ms(10))
		m1a.Spec.HTTPReq.Header["Authorization"] = "Basic QTpB"
		m1b := recordedHTTPPostMock("mock-c0-in-2", "auth.local", "/oauth/token", `{"grant":"cc"}`, `{"token":"tok-c0-2"}`, ms(50))
		m1b.Spec.HTTPReq.Header["Authorization"] = "Basic QjpC"
		m2a := recordedHTTPPostMock("mock-c1-edge-1", "orders.local", "/orders", `{"id":1}`, `{"ok":true}`, ms(200))
		m2b := recordedHTTPPostMock("mock-c1-edge-2", "orders.local", "/orders", `{"id":1}`, `{"ok":true}`, ms(250))

		cases := []*models.TestCase{tcO, tcC, tcN1, tcN2}
		mocks := []*models.Mock{m1a, m1b, m2a, m2b}

		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidates("test-set-0", cases, nil, true, mocks, nil)

		p.noteOverlapBegin("inner-C")
		cands := p.overlapCandidatesFor("inner-C")
		if !slices.Contains(cands, "mock-c0-pre-1") || !slices.Contains(cands, "mock-c0-in-2") {
			t.Fatalf("inner-C must still receive outer-O pre-window mock-c0-pre-1 beside mock-c0-in-2 and boundary mock-c1-edge-1, got %v", cands)
		}
	})
}

// TestSelectedOverlap_InWindowSoftForcedBeforePreWindow reproduces the
// interaction where an inner test's in-window recording r2 is soft-picked by
// Step 2a answer evidence for an unfinished outer test O that also recorded an
// earlier pre-window call r0 of the same exact group. In-window soft-forced r2
// must always rank strictly ahead of outer-O's pre-window r0 so inner C gets
// [r1, r2, r0] (or [r1, r2] on SQL) instead of [r1, r0, r2].
func TestSelectedOverlap_InWindowSoftForcedBeforePreWindow(t *testing.T) {
	base := time.Date(2026, 12, 26, 2, 0, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }

	// Pair 1 (0..100ms) and Pair 2 (200..300ms) provide the two agreeing tests
	// required by Step 2a answer-place evidence: GET /wallet/events returns
	// the balance produced by r2 while POST /wallet/spend returns {"ok":true}.
	tcO1 := tmplCase(1, "127.0.0.1:8080", http.MethodGet, "/wallet/events", nil, "", recorded(200, nil, `{"balance":"80.00"}`, nil))
	tcO1.Name = "outer-O1"
	tcO1.HTTPReq.Timestamp, tcO1.HTTPResp.Timestamp = ms(0), ms(100)

	tcC1 := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/wallet/spend", nil, `{"amt":40}`, recorded(200, nil, `{"ok":true}`, nil))
	tcC1.Name = "inner-C1"
	tcC1.HTTPReq.Timestamp, tcC1.HTTPResp.Timestamp = ms(40), ms(80)

	tcO2 := tmplCase(3, "127.0.0.1:8080", http.MethodGet, "/wallet/events", nil, "", recorded(200, nil, `{"balance":"55.50"}`, nil))
	tcO2.Name = "outer-O2"
	tcO2.HTTPReq.Timestamp, tcO2.HTTPResp.Timestamp = ms(200), ms(300)

	tcC2 := tmplCase(4, "127.0.0.1:8080", http.MethodPost, "/wallet/spend", nil, `{"amt":24.5}`, recorded(200, nil, `{"ok":true}`, nil))
	tcC2.Name = "inner-C2"
	tcC2.HTTPReq.Timestamp, tcC2.HTTPResp.Timestamp = ms(240), ms(280)

	r0a := recordedHTTPPostMock("r0-a", "wallet.local", "/balance", `{"id":7}`, `{"balance":"120.00"}`, ms(5))
	r1a := recordedHTTPPostMock("r1-a", "wallet.local", "/balance", `{"id":7}`, `{"balance":"120.00"}`, ms(45))
	r2a := recordedHTTPPostMock("r2-a", "wallet.local", "/balance", `{"id":7}`, `{"balance":"80.00"}`, ms(60))

	r0b := recordedHTTPPostMock("r0-b", "wallet.local", "/balance", `{"id":7}`, `{"balance":"80.00"}`, ms(205))
	r1b := recordedHTTPPostMock("r1-b", "wallet.local", "/balance", `{"id":7}`, `{"balance":"80.00"}`, ms(245))
	r2b := recordedHTTPPostMock("r2-b", "wallet.local", "/balance", `{"id":7}`, `{"balance":"55.50"}`, ms(260))

	cases := []*models.TestCase{tcO1, tcC1, tcO2, tcC2}
	mocks := []*models.Mock{r0a, r1a, r2a, r0b, r1b, r2b}

	r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
	wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, mocks, nil)
	p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
	r.exact = p
	r.planOverlapCandidates("test-set-0", cases, nil, true, mocks, nil)

	op := p.overlap
	op.ensureWinIndex()
	op.ensureMockIndex()
	r2aIdx := int(op.mockIdxByName["r2-a"])
	if got := op.forcedOwnerOf(r2aIdx); got != op.winIdxByTest["outer-O1"] || !op.isForcedSoft(r2aIdx) {
		t.Fatalf("expected Step 2a soft pick r2-a -> outer-O1, got owner=%d soft=%v", got, op.isForcedSoft(r2aIdx))
	}

	p.noteOverlapBegin("inner-C1")
	cands := p.overlapCandidatesFor("inner-C1")
	want := []string{"r1-a", "r2-a", "r0-a"}
	if !slices.Equal(cands, want) {
		t.Fatalf("inner-C1 candidates = %v, want exact %v (in-window soft-forced r2-a must precede pre-window r0-a)", cands, want)
	}
}

// TestSelectedOverlap_PreWindowNoUnselectedLeakAndLinearReverseScale verifies
// that pre-window exact-group lending:
//  1. never leaks an unselected non-overlapping earlier partner's recording
//     (unsel-A [10,50] nested under selected outer-O [0,1000] into inner-C [500,600]),
//  2. stays O(N) with zero unselected leaks on half-selected Scale5000, and
//  3. stays O(N) (never O(N^2)) on reverse-order Scale5000.
func TestSelectedOverlap_PreWindowNoUnselectedLeakAndLinearReverseScale(t *testing.T) {
	base := time.Date(2026, 12, 26, 2, 10, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }

	t.Run("unselected_earlier_partner_never_leaks", func(t *testing.T) {
		tcO := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/outer", nil, "", recorded(200, nil, "ok", nil))
		tcO.Name = "outer-O"
		tcO.HTTPReq.Timestamp, tcO.HTTPResp.Timestamp = ms(0), ms(1000)

		tcU := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/unsel", nil, "", recorded(200, nil, "ok", nil))
		tcU.Name = "unsel-A"
		tcU.HTTPReq.Timestamp, tcU.HTTPResp.Timestamp = ms(10), ms(50)

		tcC := tmplCase(3, "127.0.0.1:8080", http.MethodPost, "/inner", nil, "", recorded(200, nil, "ok", nil))
		tcC.Name = "inner-C"
		tcC.HTTPReq.Timestamp, tcC.HTTPResp.Timestamp = ms(500), ms(600)

		mU := recordedHTTPPostMock("mock-A", "svc.local", "/marks", `{"at":1}`, `{"value":"A"}`, ms(20))
		mC := recordedHTTPPostMock("mock-C", "svc.local", "/marks", `{"at":1}`, `{"value":"C"}`, ms(550))

		cases := []*models.TestCase{tcO, tcU, tcC}
		mocks := []*models.Mock{mU, mC}

		cfg := &config.Config{}
		cfg.Test.SelectedTests = map[string][]string{"test-set-0": {"outer-O", "inner-C"}}

		r := &Replayer{logger: zap.NewNop(), config: cfg, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidates("test-set-0", cases, nil, true, mocks, nil)

		p.noteOverlapBegin("inner-C")
		cands := p.overlapCandidatesFor("inner-C")
		if slices.Contains(cands, "mock-A") {
			t.Fatalf("inner-C leaked unselected earlier partner mock-A: %v", cands)
		}
		if !slices.Contains(cands, "mock-C") {
			t.Fatalf("inner-C missing own mock-C: %v", cands)
		}
	})

	t.Run("half_selected_and_reverse_scale5000_linear", func(t *testing.T) {
		const nShort = 5000
		cases := make([]*models.TestCase, 0, nShort+1)
		mocks := make([]*models.Mock, 0, nShort+1)

		tcSpan := tmplCase(0, "127.0.0.1:8080", http.MethodPost, "/span", nil, "", recorded(200, nil, "ok", nil))
		tcSpan.Name = "test-span"
		tcSpan.HTTPReq.Timestamp = base
		tcSpan.HTTPResp.Timestamp = base.Add(10_000 * time.Millisecond)
		cases = append(cases, tcSpan)
		mocks = append(mocks, recordedHTTPPostMock("mock-span", "audit.local", "/track", `{"event":"click"}`, `{"ok":true}`, base.Add(1*time.Millisecond)))

		selHalf := make([]string, 0, nShort/2+1)
		selHalf = append(selHalf, "test-span")
		for i := 0; i < nShort; i++ {
			start := base.Add(time.Duration(i*2) * time.Millisecond)
			end := start.Add(10 * time.Millisecond)
			tc := tmplCase(i+1, "127.0.0.1:8080", http.MethodPost, "/req", nil, "", recorded(200, nil, "ok", nil))
			tc.Name = fmt.Sprintf("test-%d", i+1)
			tc.HTTPReq.Timestamp, tc.HTTPResp.Timestamp = start, end
			cases = append(cases, tc)
			mocks = append(mocks, recordedHTTPPostMock(fmt.Sprintf("mock-%d", i+1), "audit.local", "/track", `{"event":"click"}`, `{"ok":true}`, start.Add(5*time.Millisecond)))
			if i+1 > nShort/2 {
				selHalf = append(selHalf, tc.Name)
			}
		}

		// 1. Half-selected: test-1..test-2500 unselected; test-3000 must not
		// leak unselected mocks or blow up.
		cfgHalf := &config.Config{}
		cfgHalf.Test.SelectedTests = map[string][]string{"scale-half": selHalf}
		rHalf := &Replayer{logger: zap.NewNop(), config: cfgHalf, instrumentation: servesConcurrent(true)}
		wmH, workerH, _ := rHalf.windowOwnershipOf("scale-half", cases, "no-mappings", nil, mocks, nil)
		pH := newExactPlanWithExcluded(wmH, workerH, nil, mocks, nil)
		rHalf.exact = pH
		rHalf.planOverlapCandidates("scale-half", cases, nil, true, mocks, nil)
		pH.noteOverlapBegin("test-3000")
		cands3000 := pH.overlapCandidatesFor("test-3000")
		if len(cands3000) > 20 {
			t.Fatalf("half-selected test-3000 returned %d candidates (quadratic leak), want <= 20", len(cands3000))
		}
		if slices.Contains(cands3000, "mock-500") || slices.Contains(cands3000, "mock-1500") {
			t.Fatalf("half-selected test-3000 leaked unselected mocks: %v", cands3000)
		}

		// 2. Full run in reverse order (test-5000 down to test-1): total
		// candidates across all 5000 tests must stay linear O(N), not O(N^2).
		rRev := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wmR, workerR, _ := rRev.windowOwnershipOf("scale-rev", cases, "no-mappings", nil, mocks, nil)
		pR := newExactPlanWithExcluded(wmR, workerR, nil, mocks, nil)
		rRev.exact = pR
		rRev.planOverlapCandidates("scale-rev", cases, nil, true, mocks, nil)
		totalCands := 0
		for i := nShort; i >= 1; i-- {
			nm := fmt.Sprintf("test-%d", i)
			pR.noteOverlapBegin(nm)
			cands := pR.overlapCandidatesFor(nm)
			totalCands += len(cands)
			pR.noteOverlapDone(nm, []models.MockState{{Name: fmt.Sprintf("mock-%d", i)}})
		}
		if totalCands > 100_000 {
			t.Fatalf("reverse-order Scale5000 emitted %d total candidates (quadratic blowup), want <= 100000", totalCands)
		}
	})
}

// TestSelectedOverlap_MySQLColdCacheDoesNotLendInWindowEqualInsert verifies
// that when an inner MySQL test runs first with a cold settings cache, the
// planner lends outer-O's pre-window settings SELECT (absent from inner-C's
// window) while NOT lending outer-O's pre-window equal INSERT from conn 1
// when inner-C already has its own free in-window INSERT on conn 2 (both
// COM_QUERY and COM_STMT_EXECUTE).
func TestSelectedOverlap_MySQLColdCacheDoesNotLendInWindowEqualInsert(t *testing.T) {
	base := time.Date(2026, 12, 26, 2, 20, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }

	mkMySQLQuery := func(name, connID, sqlText string, insertID uint64, at time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "MySQL",
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
					"connID":                   connID,
					"database":                 "shop",
					"user":                     "app_user",
					"destAddr":                 "mysql.local:3306",
				},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{SequenceID: 0},
							Type:   "COM_QUERY",
						},
						Message: &mysql.QueryPacket{Command: 0x03, Query: sqlText},
					},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{SequenceID: 1},
							Type:   "MySQLOK",
						},
						Message: &mysql.OKPacket{AffectedRows: 1, LastInsertID: insertID, StatusFlags: 0x0001},
					},
				}},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
		}
	}

	mkMySQLStmtExec := func(name, connID string, stmtID uint32, insertID uint64, at time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "MySQL",
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
					"connID":                   connID,
					"database":                 "shop",
					"user":                     "app_user",
					"destAddr":                 "mysql.local:3306",
				},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{SequenceID: 0},
							Type:   "COM_STMT_EXECUTE",
						},
						Message: &mysql.StmtExecutePacket{
							StatementID: stmtID,
							Parameters: []mysql.Parameter{
								{Type: 0x03, Value: int32(7)},
								{Type: 0x03, Value: int32(1)},
							},
						},
					},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{SequenceID: 1},
							Type:   "MySQLOK",
						},
						Message: &mysql.OKPacket{AffectedRows: 1, LastInsertID: insertID, StatusFlags: 0x0001},
					},
				}},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
		}
	}

	for _, mode := range []string{"COM_QUERY", "COM_STMT_EXECUTE"} {
		t.Run(mode, func(t *testing.T) {
			tcO := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/order", nil, "", recorded(200, nil, `{"id":101}`, nil))
			tcO.Name = "outer-O"
			tcO.HTTPReq.Timestamp, tcO.HTTPResp.Timestamp = ms(0), ms(100)

			tcC := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/order", nil, "", recorded(200, nil, `{"id":102}`, nil))
			tcC.Name = "inner-C"
			tcC.HTTPReq.Timestamp, tcC.HTTPResp.Timestamp = ms(40), ms(80)

			mSettings := mkMySQLQuery("mock-settings-O", "c1", "SELECT k, v FROM settings", 0, ms(10))
			var mInsO, mInsC *models.Mock
			if mode == "COM_QUERY" {
				mInsO = mkMySQLQuery("mock-ins-O", "c1", "INSERT INTO orders (product_id, qty) VALUES (7, 1)", 101, ms(15))
				mInsC = mkMySQLQuery("mock-ins-C", "c2", "INSERT INTO orders (product_id, qty) VALUES (7, 1)", 102, ms(50))
			} else {
				mInsO = mkMySQLStmtExec("mock-ins-O", "c1", 1, 101, ms(15))
				mInsC = mkMySQLStmtExec("mock-ins-C", "c2", 1, 102, ms(50))
			}

			cases := []*models.TestCase{tcO, tcC}
			mocks := []*models.Mock{mSettings, mInsO, mInsC}

			r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
			wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, mocks, nil)
			p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
			r.exact = p
			r.planOverlapCandidates("test-set-0", cases, nil, true, mocks, nil)

			// 1. While outer-O is unfinished, inner-C receives its own in-window
			// mock-ins-C FIRST, and pre-window recordings are NOT hidden behind
			// it (no pre-window hiding without proven same owner).
			p.noteOverlapBegin("inner-C")
			cands := p.overlapCandidatesFor("inner-C")
			if !slices.Contains(cands, "mock-settings-O") {
				t.Fatalf("%s: inner-C must receive pre-window cached mock-settings-O, got %v", mode, cands)
			}
			if len(cands) == 0 || cands[0] != "mock-ins-C" {
				t.Fatalf("%s: inner-C must receive own in-window mock-ins-C first, got %v", mode, cands)
			}
			// 2. In recorded start order [outer-O, inner-C], once outer-O runs
			// and finishes its own calls, inner-C receives only mock-ins-C.
			ord := p.orderOverlapTests(cases)
			if len(ord) != 2 || ord[0].Name != "outer-O" || ord[1].Name != "inner-C" {
				t.Fatalf("%s: orderOverlapTests = [%s %s], want recorded start order [outer-O inner-C]", mode, ord[0].Name, ord[1].Name)
			}
			p.noteOverlapBegin("outer-O")
			p.noteOverlapDone("outer-O", []models.MockState{{Name: "mock-settings-O"}, {Name: "mock-ins-O"}})
			candsAfter := p.overlapCandidatesFor("inner-C")
			if slices.Contains(candsAfter, "mock-ins-O") {
				t.Fatalf("%s: after outer-O finishes in recorded start order, inner-C must not see mock-ins-O, got %v", mode, candsAfter)
			}
		})
	}
}
