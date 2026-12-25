package replay

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	httpInt "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// End-to-end overlap-window tests through Replayer.RunTestSet + real
// MockManager + real HTTP/1 strict parser (integrations/http.MockOutgoing).

func recordedHTTPPostMock(name, host, path, reqBody, respBody string, reqAt time.Time) *models.Mock {
	m := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"name": "Http",
				"type": "HttpClient",
			},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("POST"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        fmt.Sprintf("http://%s:18082%s", host, path),
				Header: map[string]string{
					"Host":            host,
					"Content-Type":    "application/json",
					"Content-Length":  strconv.Itoa(len(reqBody)),
					"User-Agent":      "Go-http-client/1.1",
					"Accept-Encoding": "gzip",
					"Connection":      "close",
				},
				Body:      reqBody,
				Timestamp: reqAt,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header: map[string]string{
					"Content-Type":   "application/json",
					"Content-Length": strconv.Itoa(len(respBody)),
				},
				Body:          respBody,
				StatusMessage: "OK",
				Timestamp:     reqAt.Add(2 * time.Millisecond),
			},
			ReqTimestampMock: reqAt,
			ResTimestampMock: reqAt.Add(2 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimePerTest,
			LifetimeDerived: true,
		},
	}
	return m
}

func (a *realExactHTTPInstr) callUpstreamPostThroughStrictHTTP(ctx context.Context, host, path, body string) (int, string, error) {
	clientConn, serverConn := net.Pipe()
	defer func() { _ = clientConn.Close() }()

	dst := &models.ConditionalDstCfg{Addr: host, Port: 18082}
	errCh := make(chan error, 1)
	go func() {
		defer func() { _ = serverConn.Close() }()
		errCh <- httpInt.New(zap.NewNop()).MockOutgoing(ctx, serverConn, dst, a.mm, models.OutgoingOptions{})
	}()

	_ = clientConn.SetDeadline(time.Now().Add(5 * time.Second))
	rawReq := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nUser-Agent: Go-http-client/1.1\r\nAccept-Encoding: gzip\r\nConnection: close\r\n\r\n%s", path, host, len(body), body)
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

// TestOverlapCandidates_100Concurrent10AtATime verifies 100 tests recorded 10
// at a time (reads and writes), under both KEPLOY_PROVEN=0 and KEPLOY_PROVEN=1,
// across (1) no mappings.yaml, (2) source: keploy test mappings.yaml, and
// (3) legacy single-owner mappings.yaml. Every test passes (100/100), zero
// tests receive another test's answer, and the report names overlap transfers
// in one line.
func TestOverlapCandidates_100Concurrent10AtATime(t *testing.T) {
	const (
		totalTests = 100
		batchSize  = 10
		host       = "overlap-upstream.local"
	)

	modes := []struct {
		name        string
		proven      string
		mappingMode string
	}{
		{name: "exact_default_no_mappings", proven: "0", mappingMode: "none"},
		{name: "exact_default_keploy_test_mappings", proven: "0", mappingMode: "keploy-test"},
		{name: "exact_default_record_single_owner_mappings", proven: "0", mappingMode: "keploy-record-single-owner"},
		{name: "proven_on_no_mappings", proven: "1", mappingMode: "none"},
		{name: "proven_on_record_single_owner_mappings", proven: "1", mappingMode: "keploy-record-single-owner"},
	}

	for _, tcMode := range modes {
		t.Run(tcMode.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, tcMode.proven)
			base := time.Date(2026, 12, 25, 3, 1, 0, 0, time.UTC)

			var instr *realExactHTTPInstr
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/item/", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					id := strings.TrimPrefix(r.URL.Path, "/item/")
					var status int
					var body string
					var err error
					if r.Method == http.MethodPost {
						status, body, err = instr.callUpstreamPostThroughStrictHTTP(r.Context(), host, "/write/"+id, `{"id":`+id+`}`)
					} else {
						status, body, err = instr.callUpstreamThroughStrictHTTP(r.Context(), host, "/read/"+id)
					}
					if err != nil {
						w.WriteHeader(http.StatusBadGateway)
						_, _ = io.WriteString(w, "upstream_refused:"+err.Error())
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(status)
					_, _ = io.WriteString(w, body)
				})
			})

			cases := make([]*models.TestCase, 0, totalTests)
			mocks := make([]*models.Mock, 0, totalTests)
			mappingTests := make([]models.MappedTestCase, 0, totalTests)

			for b := 0; b < totalTests/batchSize; b++ {
				batchStart := base.Add(time.Duration(b) * time.Second)
				var batchEntries []models.MockEntry
				for j := 0; j < batchSize; j++ {
					idx := b*batchSize + j + 1
					idStr := strconv.Itoa(idx)
					method := http.MethodGet
					if idx%2 == 0 {
						method = http.MethodPost
					}
					wantBody := fmt.Sprintf(`{"item":%d}`, idx)
					tc := tmplCase(idx, app.addr, method, "/item/"+idStr, nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, wantBody, nil))
					tc.HTTPReq.Timestamp = batchStart.Add(time.Duration(j) * time.Millisecond)
					tc.HTTPResp.Timestamp = batchStart.Add(50*time.Millisecond + time.Duration(j)*time.Millisecond)
					cases = append(cases, tc)

					mockAt := batchStart.Add(20*time.Millisecond + time.Duration(j)*time.Millisecond)
					mockName := fmt.Sprintf("mock-%d", idx)
					var mk *models.Mock
					if method == http.MethodPost {
						mk = recordedHTTPPostMock(mockName, host, "/write/"+idStr, `{"id":`+idStr+`}`, wantBody, mockAt)
					} else {
						mk = recordedHTTPMock(mockName, host, "/read/"+idStr, wantBody, mockAt)
					}
					mocks = append(mocks, mk)
					batchEntries = append(batchEntries, models.MockEntry{
						Name:             mockName,
						Kind:             string(models.HTTP),
						Timestamp:        mockAt.Unix(),
						ReqTimestampMock: mockAt.Format(time.RFC3339Nano),
						ResTimestampMock: mockAt.Add(2 * time.Millisecond).Format(time.RFC3339Nano),
					})
				}
				switch tcMode.mappingMode {
				case "keploy-test":
					for j := 0; j < batchSize; j++ {
						idx := b*batchSize + j + 1
						mappingTests = append(mappingTests, models.MappedTestCase{
							ID:    fmt.Sprintf("test-%d", idx),
							Mocks: []models.MockEntry{batchEntries[j]},
						})
					}
				case "keploy-record-single-owner":
					for j := 0; j < batchSize; j++ {
						idx := b*batchSize + j + 1
						var entries []models.MockEntry
						if j == 0 {
							entries = batchEntries
						}
						mappingTests = append(mappingTests, models.MappedTestCase{
							ID:    fmt.Sprintf("test-%d", idx),
							Mocks: entries,
						})
					}
				}
			}

			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &prMockDB{filtered: mocks}
			switch tcMode.mappingMode {
			case "none":
				h.r.mappingDB = &shMappingDB{prMappingDB: &prMappingDB{}, mapping: nil}
			case "keploy-test":
				h.r.mappingDB = &shMappingDB{prMappingDB: &prMappingDB{}, mapping: &models.Mapping{
					TestSetID: "test-set-0",
					Source:    models.MappingSourceKeployTest,
					TestCases: mappingTests,
				}}
			case "keploy-record-single-owner":
				h.r.mappingDB = &shMappingDB{prMappingDB: &prMappingDB{}, mapping: &models.Mapping{
					TestSetID: "test-set-0",
					Source:    "",
					TestCases: mappingTests,
				}}
			}

			instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			t.Cleanup(func() { instr.mm.Close() })
			instr.cases = cases
			h.r.instrumentation = instr
			h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

			h.run(t)

			passed := 0
			for i := 1; i <= totalTests; i++ {
				id := fmt.Sprintf("test-%d", i)
				res := h.result(t, id)
				if res.Status == models.TestStatusPassed {
					passed++
				} else {
					t.Errorf("%s failed: status=%s unconsumed=%+v unmatched=%+v body=%q",
						id, res.Status, res.FailureInfo.UnconsumedMocks, res.FailureInfo.UnmatchedCalls, res.Res.Body)
				}
				if len(res.FailureInfo.UnconsumedMocks) != 0 {
					t.Errorf("%s has unconsumed mocks %+v; want none", id, res.FailureInfo.UnconsumedMocks)
				}
			}
			if passed != totalTests {
				t.Fatalf("passed %d/%d, want %d/%d", passed, totalTests, totalTests, totalTests)
			}
			if h.report.report == nil {
				t.Fatal("missing TestReport")
			}
			if h.report.report.Status != string(models.TestSetStatusPassed) || h.report.report.Success != totalTests || h.report.report.Failure != 0 {
				t.Fatalf("report status=%s success=%d failure=%d; want PASSED %d/0",
					h.report.report.Status, h.report.report.Success, h.report.report.Failure, totalTests)
			}
			overlapLines := 0
			for _, w := range h.report.report.CaptureWarnings {
				if strings.Contains(w, "overlapping recorded tests:") {
					overlapLines++
				}
			}
			if overlapLines != 1 {
				t.Fatalf("CaptureWarnings = %+v; want 1 overlapping recorded tests notice line", h.report.report.CaptureWarnings)
			}
		})
	}
}

// TestOverlapCandidates_ReverseOrderAndWrongValueRefused verifies reverse
// replay order, strict refusal of a different value (zero cross-test wrong
// answers), and charging genuinely unconsumed recordings back to their listed
// test.
func TestOverlapCandidates_ReverseOrderAndWrongValueRefused(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	const host = "rev-upstream.local"
	base := time.Date(2026, 12, 25, 4, 0, 0, 0, time.UTC)

	var instr *realExactHTTPInstr
	app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
		mux.HandleFunc("/op/", func(w http.ResponseWriter, r *http.Request) {
			a.record(r)
			key := strings.TrimPrefix(r.URL.Path, "/op/")
			status, body, err := instr.callUpstreamThroughStrictHTTP(r.Context(), host, "/dep/"+key)
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = io.WriteString(w, "refused")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		})
	})

	tc1 := tmplCase(1, app.addr, http.MethodGet, "/op/alpha", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"k":"alpha"}`, nil))
	tc2 := tmplCase(2, app.addr, http.MethodGet, "/op/beta", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"k":"beta"}`, nil))
	tc3 := tmplCase(3, app.addr, http.MethodGet, "/op/wrong", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"k":"gamma"}`, nil))

	tc1.HTTPReq.Timestamp, tc1.HTTPResp.Timestamp = base, base.Add(100*time.Millisecond)
	tc2.HTTPReq.Timestamp, tc2.HTTPResp.Timestamp = base.Add(10*time.Millisecond), base.Add(110*time.Millisecond)
	tc3.HTTPReq.Timestamp, tc3.HTTPResp.Timestamp = base.Add(20*time.Millisecond), base.Add(120*time.Millisecond)

	m1 := recordedHTTPMock("mock-1", host, "/dep/alpha", `{"k":"alpha"}`, base.Add(30*time.Millisecond))
	m2 := recordedHTTPMock("mock-2", host, "/dep/beta", `{"k":"beta"}`, base.Add(40*time.Millisecond))
	m3 := recordedHTTPMock("mock-3", host, "/dep/gamma", `{"k":"gamma"}`, base.Add(50*time.Millisecond))

	cases := []*models.TestCase{tc2, tc1, tc3}
	h := newTmplHarness(t, &tmplConf{}, cases, nil)
	h.r.mockDB = &prMockDB{filtered: []*models.Mock{m1, m2, m3}}
	h.r.mappingDB = &shMappingDB{prMappingDB: &prMappingDB{}, mapping: &models.Mapping{
		TestSetID: "test-set-0",
		Source:    "",
		TestCases: []models.MappedTestCase{
			{ID: "test-1", Mocks: []models.MockEntry{
				{Name: "mock-1", Kind: string(models.HTTP)},
				{Name: "mock-2", Kind: string(models.HTTP)},
				{Name: "mock-3", Kind: string(models.HTTP)},
			}},
			{ID: "test-2", Mocks: nil},
			{ID: "test-3", Mocks: nil},
		},
	}}

	instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
	t.Cleanup(func() { instr.mm.Close() })
	instr.cases = cases
	h.r.instrumentation = instr
	h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

	h.run(t)

	if got := h.result(t, "test-2").Status; got != models.TestStatusPassed {
		t.Fatalf("test-2 status = %s, want PASSED", got)
	}
	if got := h.result(t, "test-3").Status; got != models.TestStatusFailed {
		t.Fatalf("test-3 status = %s, want FAILED (wrong value must be refused)", got)
	}
	res1 := h.result(t, "test-1")
	if res1.Status != models.TestStatusFailed {
		t.Fatalf("test-1 status = %s, want FAILED (mock-3 genuinely unconsumed by entire overlap group)", res1.Status)
	}
	var unconsumedNames []string
	for _, u := range res1.FailureInfo.UnconsumedMocks {
		unconsumedNames = append(unconsumedNames, u.Name)
	}
	if !slices.Equal(unconsumedNames, []string{"mock-3"}) {
		t.Fatalf("test-1 unconsumed = %v, want [mock-3] (mock-2 answered to test-2 must not be unconsumed)", unconsumedNames)
	}
}

// TestOverlapCandidates_NonOverlappingAndBoundaryTouchingUntouched verifies
// that tests that did not overlap (including exact boundary-touching
// A.End == B.Start) receive zero overlap candidates and zero overlap notices.
func TestOverlapCandidates_NonOverlappingAndBoundaryTouchingUntouched(t *testing.T) {
	t.Setenv(provenswitch.Env, "0")
	const host = "seq-upstream.local"
	base := time.Date(2026, 12, 25, 5, 0, 0, 0, time.UTC)

	var instr *realExactHTTPInstr
	app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
		mux.HandleFunc("/seq/", func(w http.ResponseWriter, r *http.Request) {
			a.record(r)
			key := strings.TrimPrefix(r.URL.Path, "/seq/")
			status, body, err := instr.callUpstreamThroughStrictHTTP(r.Context(), host, "/dep/"+key)
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		})
	})

	tc1 := tmplCase(1, app.addr, http.MethodGet, "/seq/1", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"v":1}`, nil))
	tc2 := tmplCase(2, app.addr, http.MethodGet, "/seq/2", nil, "", recorded(200, map[string]string{"Content-Type": "application/json"}, `{"v":2}`, nil))
	tc1.HTTPReq.Timestamp, tc1.HTTPResp.Timestamp = base, base.Add(100*time.Millisecond)
	tc2.HTTPReq.Timestamp, tc2.HTTPResp.Timestamp = base.Add(100*time.Millisecond), base.Add(200*time.Millisecond)

	m1 := recordedHTTPMock("mock-1", host, "/dep/1", `{"v":1}`, base.Add(100*time.Millisecond))
	m2 := recordedHTTPMock("mock-2", host, "/dep/2", `{"v":2}`, base.Add(150*time.Millisecond))

	cases := []*models.TestCase{tc1, tc2}
	h := newTmplHarness(t, &tmplConf{}, cases, nil)
	h.r.mockDB = &prMockDB{filtered: []*models.Mock{m1, m2}}
	h.r.mappingDB = &shMappingDB{prMappingDB: &prMappingDB{}, mapping: &models.Mapping{
		TestSetID: "test-set-0",
		Source:    "",
		TestCases: []models.MappedTestCase{
			{ID: "test-1", Mocks: []models.MockEntry{{Name: "mock-1", Kind: string(models.HTTP)}}},
			{ID: "test-2", Mocks: []models.MockEntry{{Name: "mock-2", Kind: string(models.HTTP)}}},
		},
	}}

	instr = newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
	t.Cleanup(func() { instr.mm.Close() })
	instr.cases = cases
	h.r.instrumentation = instr
	h.r.hookImpl = newHooks(prLogger(), h.r.config, instr, false)

	h.run(t)

	if len(instr.sentConcByTC["test-1"]) != 0 || len(instr.sentConcByTC["test-2"]) != 0 {
		t.Fatalf("non-overlapping boundary-touching tests received concurrent candidates: %+v", instr.sentConcByTC)
	}
	for _, w := range h.report.report.CaptureWarnings {
		if strings.Contains(w, "overlapping recorded tests:") {
			t.Fatalf("unexpected overlap warning on non-overlapping set: %q", w)
		}
	}
}

// TestOverlapCandidates_BoundaryTouchingDoesNotMaskCase2OrPolluteGroup verifies
// exact parity between overlapCandidatesFor, isOverlapShared, and
// inOverlapGroup when a boundary-touching window sits next to an overlapping pair.
func TestOverlapCandidates_BoundaryTouchingDoesNotMaskCase2OrPolluteGroup(t *testing.T) {
	base := time.Date(2026, 12, 25, 6, 0, 0, 0, time.UTC)

	t.Run("case2_not_masked_by_larger_boundary_touching_window", func(t *testing.T) {
		// A=[0,100] owns m; B=[50,200] overlaps A; C=[200,300] boundary-touches B.
		// m.at=200 lies inside B and C, while A and B strictly overlap.
		tcA := tmplCase(1, "127.0.0.1:1", http.MethodGet, "/a", nil, "", recorded(200, nil, "ok", nil))
		tcB := tmplCase(2, "127.0.0.1:1", http.MethodGet, "/b", nil, "", recorded(200, nil, "ok", nil))
		tcC := tmplCase(3, "127.0.0.1:1", http.MethodGet, "/c", nil, "", recorded(200, nil, "ok", nil))
		tcA.Name, tcB.Name, tcC.Name = "A", "B", "C"
		tcA.HTTPReq.Timestamp, tcA.HTTPResp.Timestamp = base, base.Add(100*time.Millisecond)
		tcB.HTTPReq.Timestamp, tcB.HTTPResp.Timestamp = base.Add(50*time.Millisecond), base.Add(200*time.Millisecond)
		tcC.HTTPReq.Timestamp, tcC.HTTPResp.Timestamp = base.Add(200*time.Millisecond), base.Add(300*time.Millisecond)

		m := recordedHTTPMock("m", "svc.local", "/op", "ok", base.Add(200*time.Millisecond))
		mappings := map[string][]models.MockEntry{"A": {{Name: "m"}}, "B": nil, "C": nil}
		r := &Replayer{
			logger:          zap.NewNop(),
			instrumentation: servesConcurrent(true),
			exact:           newExactPlanWithExcluded(mappings, nil, nil, []*models.Mock{m}),
		}
		r.planOverlapCandidates("test-set-0", []*models.TestCase{tcA, tcB, tcC}, nil, false, []*models.Mock{m})

		if candsB := r.exact.overlapCandidatesFor("B"); !slices.Equal(candsB, []string{"m"}) {
			t.Fatalf("overlapCandidatesFor(B) = %v, want [m]", candsB)
		}
		if candsC := r.exact.overlapCandidatesFor("C"); len(candsC) != 0 {
			t.Fatalf("overlapCandidatesFor(C) = %v, want empty (C does not overlap A or B)", candsC)
		}
		if !r.exact.isOverlapShared("m") {
			t.Fatal("isOverlapShared(m) = false, want true (must not be masked by boundary-touching C)")
		}
		if !r.exact.inOverlapGroup("m", "B") {
			t.Fatal("inOverlapGroup(m, B) = false, want true")
		}
		if r.exact.inOverlapGroup("m", "C") {
			t.Fatal("inOverlapGroup(m, C) = true, want false (boundary-touching C is not in overlap group)")
		}
	})

	t.Run("boundary_touching_neighbor_excluded_from_inOverlapGroup", func(t *testing.T) {
		// A=[0,100], B=[50,100] strictly overlap; C=[100,200] only touches at 100.
		tcA := tmplCase(1, "127.0.0.1:1", http.MethodGet, "/a", nil, "", recorded(200, nil, "ok", nil))
		tcB := tmplCase(2, "127.0.0.1:1", http.MethodGet, "/b", nil, "", recorded(200, nil, "ok", nil))
		tcC := tmplCase(3, "127.0.0.1:1", http.MethodGet, "/c", nil, "", recorded(200, nil, "ok", nil))
		tcA.Name, tcB.Name, tcC.Name = "A", "B", "C"
		tcA.HTTPReq.Timestamp, tcA.HTTPResp.Timestamp = base, base.Add(100*time.Millisecond)
		tcB.HTTPReq.Timestamp, tcB.HTTPResp.Timestamp = base.Add(50*time.Millisecond), base.Add(100*time.Millisecond)
		tcC.HTTPReq.Timestamp, tcC.HTTPResp.Timestamp = base.Add(100*time.Millisecond), base.Add(200*time.Millisecond)

		m := recordedHTTPMock("m", "svc.local", "/op", "ok", base.Add(100*time.Millisecond))
		mappings := map[string][]models.MockEntry{"A": {{Name: "m"}}, "B": nil, "C": nil}
		r := &Replayer{
			logger:          zap.NewNop(),
			instrumentation: servesConcurrent(true),
			exact:           newExactPlanWithExcluded(mappings, nil, nil, []*models.Mock{m}),
		}
		r.planOverlapCandidates("test-set-0", []*models.TestCase{tcA, tcB, tcC}, nil, false, []*models.Mock{m})

		if !r.exact.inOverlapGroup("m", "B") {
			t.Fatal("inOverlapGroup(m, B) = false, want true")
		}
		if r.exact.inOverlapGroup("m", "C") {
			t.Fatal("inOverlapGroup(m, C) = true, want false for boundary-touching C")
		}
	})
}

// TestOverlapCandidates_NonNumericSameTimestampDedup verifies that same-timestamp
// non-numeric mock names out of lexicographical order are sorted and deduplicated.
func TestOverlapCandidates_NonNumericSameTimestampDedup(t *testing.T) {
	base := time.Date(2026, 12, 25, 6, 30, 0, 0, time.UTC)
	tc1 := tmplCase(1, "127.0.0.1:1", http.MethodGet, "/1", nil, "", recorded(200, nil, "ok", nil))
	tc2 := tmplCase(2, "127.0.0.1:1", http.MethodGet, "/2", nil, "", recorded(200, nil, "ok", nil))
	tc1.HTTPReq.Timestamp, tc1.HTTPResp.Timestamp = base, base.Add(100*time.Millisecond)
	tc2.HTTPReq.Timestamp, tc2.HTTPResp.Timestamp = base.Add(10*time.Millisecond), base.Add(110*time.Millisecond)

	at := base.Add(50 * time.Millisecond)
	mB1 := recordedHTTPMock("beta", "svc.local", "/b", "b", at)
	mA := recordedHTTPMock("alpha", "svc.local", "/a", "a", at)
	mB2 := recordedHTTPMock("beta", "svc.local", "/b", "b", at)

	mappings := map[string][]models.MockEntry{
		"test-1": {{Name: "beta"}, {Name: "alpha"}},
		"test-2": nil,
	}
	stored := []*models.Mock{mB1, mA, mB2}
	r := &Replayer{
		logger:          zap.NewNop(),
		instrumentation: servesConcurrent(true),
		exact:           newExactPlanWithExcluded(mappings, nil, nil, stored),
	}
	r.planOverlapCandidates("test-set-0", []*models.TestCase{tc1, tc2}, nil, false, stored)

	got := r.exact.overlapCandidatesFor("test-2")
	if !slices.Equal(got, []string{"alpha", "beta"}) {
		t.Fatalf("overlapCandidatesFor(test-2) = %v, want deduplicated sorted [alpha beta]", got)
	}
}

// TestOverlapCandidates_ReconcileMergesUnmadeSyncsAlreadyFailedAndTracksUnread
// verifies set-end reconciliation preserves existing non-overlap unmade calls,
// reports mutated=true for already-FAILED tests whose DepResult/UnconsumedMocks
// change, updates depMissingTests/unexercisedMocksByTest, and preserves
// testMocksUnknown when all expected mocks are overlap-shared.
func TestOverlapCandidates_ReconcileMergesUnmadeSyncsAlreadyFailedAndTracksUnread(t *testing.T) {
	base := time.Date(2026, 12, 25, 6, 45, 0, 0, time.UTC)
	tc1 := tmplCase(1, "127.0.0.1:1", http.MethodGet, "/1", nil, "", recorded(200, nil, "ok", nil))
	tc2 := tmplCase(2, "127.0.0.1:1", http.MethodGet, "/2", nil, "", recorded(200, nil, "ok", nil))
	tc1.HTTPReq.Timestamp, tc1.HTTPResp.Timestamp = base, base.Add(100*time.Millisecond)
	tc2.HTTPReq.Timestamp, tc2.HTTPResp.Timestamp = base.Add(10*time.Millisecond), base.Add(110*time.Millisecond)

	mOverlap := recordedHTTPMock("mock-ov", "svc.local", "/ov", "ov", base.Add(50*time.Millisecond))
	mappings := map[string][]models.MockEntry{
		"test-1": {{Name: "mock-ov", Kind: string(models.HTTP)}},
		"test-2": nil,
	}
	r := &Replayer{
		logger:                 zap.NewNop(),
		config:                 &config.Config{},
		instrumentation:        servesConcurrent(true),
		exact:                  newExactPlanWithExcluded(mappings, nil, nil, []*models.Mock{mOverlap}),
		mockMismatchFailures:   NewTestFailureStore(),
		unexercisedMocksByTest: map[string][]string{},
	}
	r.planOverlapCandidates("test-set-0", []*models.TestCase{tc1, tc2}, nil, false, []*models.Mock{mOverlap})

	// Seed an existing non-overlap unmade outgoing call for test-1.
	r.mockMismatchFailures.SetUnmadeOutgoingCalls("test-set-0", "test-1", []TestFailure{{
		TestSetID:      "test-set-0",
		TestID:         "test-1",
		MismatchReport: &models.MockMismatchReport{ClosestMock: "mock-non-overlap"},
	}})

	t.Run("default_mode_merges_unmade_and_updates_depMissingTests", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "0")
		results := []models.TestResult{{TestCaseID: "test-1", Status: models.TestStatusPassed}}
		depMissing := map[string]models.TestStatus{}
		lookup := map[string]mockDisplayInfo{"mock-ov": {protocol: "HTTP", target: "GET /ov", testDriven: true}}
		_, mutated := r.reconcileOverlapUnconsumed(
			"test-set-0", results, mappings, map[string][]string{}, true, true,
			map[string]bool{}, map[string]models.Kind{"mock-ov": models.HTTP}, lookup, depMissing,
		)
		if !mutated {
			t.Fatal("mutated = false, want true when DepResult was added to PASSED test")
		}
		if len(results[0].Result.DepResult) != 1 {
			t.Fatalf("DepResult len = %d, want 1", len(results[0].Result.DepResult))
		}
		if _, ok := depMissing["test-1"]; !ok {
			t.Fatal("depMissingTests missing test-1 for genuinely unconsumed overlap mock")
		}
		unmade := r.mockMismatchFailures.GetUnmadeOutgoingCalls()
		if len(unmade) != 2 {
			t.Fatalf("unmade outgoing calls = %d, want 2 (existing non-overlap row must be preserved)", len(unmade))
		}
	})

	t.Run("already_failed_test_reports_mutated_for_reportDB_sync", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		results := []models.TestResult{{TestCaseID: "test-1", Status: models.TestStatusFailed}}
		lookup := map[string]mockDisplayInfo{"mock-ov": {protocol: "HTTP", target: "GET /ov", testDriven: true}}
		_, mutated := r.reconcileOverlapUnconsumed(
			"test-set-0", results, mappings, map[string][]string{}, true, true,
			map[string]bool{}, map[string]models.Kind{"mock-ov": models.HTTP}, lookup, nil,
		)
		if !mutated {
			t.Fatal("mutated = false for already-FAILED test with new UnconsumedMocks/DepResult; reportDB would stay stale")
		}
		if len(results[0].FailureInfo.UnconsumedMocks) != 1 || results[0].FailureInfo.UnconsumedMocks[0].Name != "mock-ov" {
			t.Fatalf("UnconsumedMocks = %+v, want [mock-ov]", results[0].FailureInfo.UnconsumedMocks)
		}
	})

	t.Run("all_overlap_expected_still_marks_testMocksUnknown_on_fetch_error", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		allCount := len(eligibleExpectedEntries(mappings["test-1"], map[string]models.Kind{"mock-ov": models.HTTP}, nil))
		if !testMocksUnknown(true, allCount, errors.New("agent unreachable")) {
			t.Fatal("testMocksUnknown returned false when all expected mocks are overlap-shared")
		}
	})
}

// TestOverlapCandidates_OutsideWindowAndStartupUntouched verifies that calls
// outside every test window and start-up doors stay untouched.
func TestOverlapCandidates_OutsideWindowAndStartupUntouched(t *testing.T) {
	base := time.Date(2026, 12, 25, 7, 0, 0, 0, time.UTC)
	tc1 := tmplCase(1, "127.0.0.1:1", http.MethodGet, "/a", nil, "", recorded(200, nil, "ok", nil))
	tc2 := tmplCase(2, "127.0.0.1:1", http.MethodGet, "/b", nil, "", recorded(200, nil, "ok", nil))
	tc1.HTTPReq.Timestamp, tc1.HTTPResp.Timestamp = base.Add(10*time.Second), base.Add(11*time.Second)
	tc2.HTTPReq.Timestamp, tc2.HTTPResp.Timestamp = base.Add(10*time.Second+500*time.Millisecond), base.Add(11*time.Second+500*time.Millisecond)

	startup := recordedHTTPMock("mock-startup", "svc.local", "/boot", "boot", base.Add(1*time.Second))
	between := recordedHTTPMock("mock-outside", "svc.local", "/bg", "bg", base.Add(20*time.Second))
	m1 := recordedHTTPMock("mock-1", "svc.local", "/a", "a", base.Add(10*time.Second+600*time.Millisecond))
	m2 := recordedHTTPMock("mock-2", "svc.local", "/b", "b", base.Add(10*time.Second+700*time.Millisecond))

	mappings := map[string][]models.MockEntry{
		"test-1": {{Name: "mock-1"}, {Name: "mock-2"}},
		"test-2": nil,
	}
	worker := []models.MockEntry{{Name: "mock-outside"}}
	stored := []*models.Mock{startup, m1, m2, between}

	r := &Replayer{
		logger:          zap.NewNop(),
		instrumentation: servesConcurrent(true),
		exact:           newExactPlanWithExcluded(mappings, worker, nil, stored),
	}
	r.planOverlapCandidates("test-set-0", []*models.TestCase{tc1, tc2}, nil, false, stored)

	if r.exact.isOverlapShared("mock-startup") || r.exact.isOverlapShared("mock-outside") {
		t.Fatalf("startup or outside-window mock was marked overlapShared")
	}
	t2Cands := r.exact.overlapCandidatesFor("test-2")
	for _, n := range t2Cands {
		if n == "mock-startup" || n == "mock-outside" {
			t.Fatalf("startup or outside-window mock %q leaked into overlapCandidatesFor", n)
		}
	}
	if !slices.Equal(t2Cands, []string{"mock-1", "mock-2"}) {
		t.Fatalf("test-2 overlapCandidatesFor = %v, want [mock-1 mock-2]", t2Cands)
	}
	if !slices.Contains(r.exact.pool, "mock-startup") {
		t.Fatalf("startup mock left pool: %v", r.exact.pool)
	}
}

// TestOverlapCandidates_Scale5000PlusOneSpanningTest verifies 5,000 tests plus
// one spanning 10-minute test completes quickly without quadratic blowup.
func TestOverlapCandidates_Scale5000PlusOneSpanningTest(t *testing.T) {
	const shortCount = 5000
	base := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)

	cases := make([]*models.TestCase, 0, shortCount+1)
	mocks := make([]*models.Mock, 0, shortCount*2+2)
	mappings := make(map[string][]models.MockEntry, shortCount+1)

	longTC := tmplCase(0, "127.0.0.1:1", http.MethodGet, "/stream", nil, "", recorded(200, nil, "ok", nil))
	longTC.Name = "test-long"
	longTC.HTTPReq.Timestamp = base
	longTC.HTTPResp.Timestamp = base.Add(600 * time.Second)
	cases = append(cases, longTC)

	longMocks := make([]models.MockEntry, 0, 2)
	for k := 0; k < 2; k++ {
		mk := recordedHTTPMock(fmt.Sprintf("mock-long-%d", k), "svc.local", "/long", "ok", base.Add(time.Duration(k+1)*time.Millisecond))
		mocks = append(mocks, mk)
		longMocks = append(longMocks, models.MockEntry{Name: mk.Name})
	}
	mappings["test-long"] = longMocks

	for i := 0; i < shortCount; i++ {
		start := base.Add(time.Duration(i*100+10) * time.Millisecond)
		end := start.Add(50 * time.Millisecond)
		tc := tmplCase(i+1, "127.0.0.1:1", http.MethodGet, "/s", nil, "", recorded(200, nil, "ok", nil))
		tc.HTTPReq.Timestamp = start
		tc.HTTPResp.Timestamp = end
		cases = append(cases, tc)

		entries := make([]models.MockEntry, 0, 2)
		for k := 0; k < 2; k++ {
			mk := recordedHTTPMock(fmt.Sprintf("mock-%d-%d", i+1, k), "svc.local", "/s", "ok", start.Add(time.Duration(10+k*5)*time.Millisecond))
			mocks = append(mocks, mk)
			entries = append(entries, models.MockEntry{Name: mk.Name})
		}
		mappings[tc.Name] = entries
	}

	t0 := time.Now()
	plan := newExactPlanWithExcluded(mappings, nil, nil, mocks)
	plan.noteWindowOverlaps(cases, mocks)
	tBase := time.Since(t0)

	t1 := time.Now()
	r := &Replayer{
		logger:          zap.NewNop(),
		instrumentation: servesConcurrent(true),
		exact:           plan,
	}
	r.planOverlapCandidates("test-set-scale", cases, nil, false, mocks)
	tOverlap := time.Since(t1)

	longCands := plan.overlapCandidatesFor("test-long")
	t.Logf("scale 5000+1 spanning: basePlan=%v planOverlapCandidates=%v longCands=%d",
		tBase, tOverlap, len(longCands))

	if len(longCands) != shortCount*2 {
		t.Fatalf("test-long overlapCandidatesFor = %d, want %d", len(longCands), shortCount*2)
	}
	if !plan.isOverlapShared("mock-1-0") || !plan.isOverlapShared("mock-5000-1") {
		t.Fatalf("expected short-test mocks under spanning test to be overlapShared")
	}
	if tOverlap > 2*time.Second {
		t.Fatalf("planOverlapCandidates took %v on 5000+1 spanning tests; expected well under 2s", tOverlap)
	}
}

func TestOverlapCandidates_SelectedTestSubsetLoadsOverlappingMocks(t *testing.T) {
	base := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	tc1 := tmplCase(1, "127.0.0.1:1", http.MethodGet, "/1", nil, "", recorded(200, nil, "ok", nil))
	tc2 := tmplCase(2, "127.0.0.1:1", http.MethodGet, "/2", nil, "", recorded(200, nil, "ok", nil))
	tc3 := tmplCase(3, "127.0.0.1:1", http.MethodGet, "/3", nil, "", recorded(200, nil, "ok", nil))
	tc1.HTTPReq.Timestamp, tc1.HTTPResp.Timestamp = base, base.Add(100*time.Millisecond)
	tc2.HTTPReq.Timestamp, tc2.HTTPResp.Timestamp = base.Add(20*time.Millisecond), base.Add(120*time.Millisecond)
	tc3.HTTPReq.Timestamp, tc3.HTTPResp.Timestamp = base.Add(500*time.Millisecond), base.Add(600*time.Millisecond)

	expected := map[string][]models.MockEntry{
		"test-1": {{Name: "mock-1"}, {Name: "mock-2"}},
		"test-2": nil,
		"test-3": {{Name: "mock-3"}},
	}
	need := map[string]bool{}
	expandSelectedOverlapMocks([]*models.TestCase{tc1, tc2, tc3}, map[string]bool{"test-2": true}, expected, need)

	if !need["mock-1"] || !need["mock-2"] {
		t.Fatalf("overlap mocks of test-1 not added to mocksWeNeed: %+v", need)
	}
	if need["mock-3"] {
		t.Fatalf("non-overlapping test-3 mock leaked into mocksWeNeed: %+v", need)
	}
}

// BenchmarkOverlapCandidates_Scale5000PlusOneSpanning measures both plan-only
// and full-lifecycle (plan + 5,001 per-test candidate lookups + deferral +
// set-end reconciliation + MockManager serving & repeated reads on test-long)
// time and heap memory for 5,000 tests + 1 spanning 10-minute test.
func BenchmarkOverlapCandidates_Scale5000PlusOneSpanning(b *testing.B) {
	const shortCount = 5000
	base := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)

	cases := make([]*models.TestCase, 0, shortCount+1)
	mocks := make([]*models.Mock, 0, shortCount*2+2)
	mappings := make(map[string][]models.MockEntry, shortCount+1)
	mockByName := make(map[string]*models.Mock, shortCount*2+2)
	consumers := make(map[string][]string, shortCount*2+2)
	kindByName := make(map[string]models.Kind, shortCount*2+2)

	longTC := tmplCase(0, "127.0.0.1:1", http.MethodGet, "/stream", nil, "", recorded(200, nil, "ok", nil))
	longTC.Name = "test-long"
	longTC.HTTPReq.Timestamp = base
	longTC.HTTPResp.Timestamp = base.Add(600 * time.Second)
	cases = append(cases, longTC)

	longMocks := make([]models.MockEntry, 0, 2)
	for k := 0; k < 2; k++ {
		mk := recordedHTTPMock(fmt.Sprintf("mock-long-%d", k), "svc.local", "/long", "ok", base.Add(time.Duration(k+1)*time.Millisecond))
		mocks = append(mocks, mk)
		mockByName[mk.Name] = mk
		kindByName[mk.Name] = models.HTTP
		consumers[mk.Name] = []string{"test-long"}
		longMocks = append(longMocks, models.MockEntry{Name: mk.Name, Kind: string(models.HTTP)})
	}
	mappings["test-long"] = longMocks

	for i := 0; i < shortCount; i++ {
		start := base.Add(time.Duration(i*100+10) * time.Millisecond)
		end := start.Add(50 * time.Millisecond)
		tc := tmplCase(i+1, "127.0.0.1:1", http.MethodGet, "/s", nil, "", recorded(200, nil, "ok", nil))
		tc.HTTPReq.Timestamp = start
		tc.HTTPResp.Timestamp = end
		cases = append(cases, tc)

		entries := make([]models.MockEntry, 0, 2)
		for k := 0; k < 2; k++ {
			mk := recordedHTTPMock(fmt.Sprintf("mock-%d-%d", i+1, k), "svc.local", "/s", "ok", start.Add(time.Duration(10+k*5)*time.Millisecond))
			mocks = append(mocks, mk)
			mockByName[mk.Name] = mk
			kindByName[mk.Name] = models.HTTP
			consumers[mk.Name] = []string{tc.Name}
			entries = append(entries, models.MockEntry{Name: mk.Name, Kind: string(models.HTTP)})
		}
		mappings[tc.Name] = entries
	}

	b.Run("fromWindows_plan_baseline", func(b *testing.B) {
		r := &Replayer{logger: zap.NewNop(), instrumentation: servesConcurrent(true)}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			wm, worker, _ := r.windowOwnershipOf("test-set-scale", cases, "no-mappings", nil, mocks)
			p := newExactPlanWithExcluded(wm, worker, nil, mocks)
			p.noteAhead(wm, cases)
			p.noteWindowOverlaps(cases, mocks)
			p.order, p.mainPass = passOrder(cases)
		}
	})

	b.Run("fromWindows_plan_overlap", func(b *testing.B) {
		r := &Replayer{logger: zap.NewNop(), instrumentation: servesConcurrent(true)}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			wm, worker, _ := r.windowOwnershipOf("test-set-scale", cases, "no-mappings", nil, mocks)
			p := newExactPlanWithExcluded(wm, worker, nil, mocks)
			p.noteAhead(wm, cases)
			p.noteWindowOverlaps(cases, mocks)
			p.order, p.mainPass = passOrder(cases)
			r.exact = p
			r.planOverlapCandidates("test-set-scale", cases, nil, true, mocks)
		}
	})

	b.Run("withMappings_plan_baseline", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			p := newExactPlanWithExcluded(mappings, nil, nil, mocks)
			p.noteAhead(mappings, cases)
			p.noteWindowOverlaps(cases, mocks)
			p.order, p.mainPass = passOrder(cases)
		}
	})

	b.Run("withMappings_plan_overlap", func(b *testing.B) {
		r := &Replayer{logger: zap.NewNop(), instrumentation: servesConcurrent(true)}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			p := newExactPlanWithExcluded(mappings, nil, nil, mocks)
			p.noteAhead(mappings, cases)
			p.noteWindowOverlaps(cases, mocks)
			p.order, p.mainPass = passOrder(cases)
			r.exact = p
			r.planOverlapCandidates("test-set-scale", cases, nil, false, mocks)
		}
	})

	b.Run("full_lifecycle_baseline", func(b *testing.B) {
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			wm, worker, _ := r.windowOwnershipOf("test-set-scale", cases, "no-mappings", nil, mocks)
			p := newExactPlanWithExcluded(wm, worker, nil, mocks)
			p.noteAhead(wm, cases)
			p.noteWindowOverlaps(cases, mocks)
			p.order, p.mainPass = passOrder(cases)
			mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
			mm.SetMocksWithWindow(mocks, nil, base, base.Add(600*time.Second))
			mm.ServeExactPool(models.PoolKeyNone, nil)
			for _, tc := range cases {
				_ = p.concurrentServing(tc.Name)
			}
			mm.ServeExactTest("test-1", mocks[2:])
			for _, m := range mocks[2:] {
				mm.DeleteFilteredMock(*m.ShallowCopy())
			}
			mm.ServeExactPool(models.PoolKeyNone, nil)
			mm.ServeExactTest("test-long", mocks[:2])
			for k := 0; k < 20; k++ {
				_, _ = mm.GetPerTestMocksInWindow()
			}
			mm.Close()
		}
	})

	b.Run("full_lifecycle_overlap", func(b *testing.B) {
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			wm, worker, _ := r.windowOwnershipOf("test-set-scale", cases, "no-mappings", nil, mocks)
			p := newExactPlanWithExcluded(wm, worker, nil, mocks)
			p.noteAhead(wm, cases)
			p.noteWindowOverlaps(cases, mocks)
			p.order, p.mainPass = passOrder(cases)
			r.exact = p
			r.planOverlapCandidates("test-set-scale", cases, nil, true, mocks)
			mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
			mm.SetMocksWithWindow(mocks, nil, base, base.Add(600*time.Second))
			mm.ServeExactPool(models.PoolKeyNone, nil)
			results := make([]models.TestResult, len(cases))
			for idx, tc := range cases {
				_ = p.withoutOverlapSharedEntries(wm[tc.Name])
				_ = p.concurrentServing(tc.Name)
				results[idx] = models.TestResult{TestCaseID: tc.Name, Status: models.TestStatusPassed}
			}
			// Simulate all 5,000 short tests claiming their mocks before test-long opens.
			mm.ServeExactTest("test-1", mocks[2:])
			for _, m := range mocks[2:] {
				mm.DeleteFilteredMock(*m.ShallowCopy())
			}
			mm.ServeExactPool(models.PoolKeyNone, nil)
			longCands := p.concurrentServing("test-long")
			longCandObjs := make([]*models.Mock, 0, len(longCands))
			for _, name := range longCands {
				if mk := mockByName[name]; mk != nil {
					longCandObjs = append(longCandObjs, mk)
				}
			}
			mm.ServeExactTestConcurrent("test-long", mocks[:2], longCandObjs)
			for k := 0; k < 20; k++ {
				_, _ = mm.GetPerTestMocksInWindow()
			}
			_, _ = r.reconcileOverlapUnconsumed("test-set-scale", results, wm, consumers, true, true, nil, kindByName, nil, nil)
			mm.Close()
		}
	})
}
