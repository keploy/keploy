package http_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func buildNeverRecordedDiskAndPool(t *testing.T, total int, includeRedacted bool, includeExtraPath string) (*proxy.DiskMocks, []string, []*models.Mock, []models.TestWindow, time.Time, time.Time) {
	t.Helper()
	base := time.Date(2026, 12, 27, 2, 0, 0, 0, time.UTC)
	testStart := base.Add(10 * time.Minute)
	testEnd := testStart.Add(10 * time.Minute)

	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	poolNames := make([]string, 0, total+2)
	// Keep plain-ID and UUID cohorts > 4,096 (giantCohortThreshold) even at 11k.
	nPlain := 5000
	nUUID := 4500
	if total >= 18000 {
		nPlain = total / 3
		nUUID = total / 3
	}
	if total >= 30000 {
		nPlain = 14000
		nUUID = 8000
	}

	var pinnedMocks []*models.Mock
	for i := 0; i < total; i++ {
		nm := fmt.Sprintf("rec-%05d", i)
		method := "GET"
		url := fmt.Sprintf("http://api.internal/v1/items/%d", 100000+i)
		reqBody := ""
		respBody := fmt.Sprintf(`{"item":%d}`, i)
		ts := testStart.Add(time.Duration(i+1) * time.Millisecond)
		lifetime := models.LifetimeSession

		switch {
		case i == 0:
			url = "http://api.internal/v1/boot/known"
			respBody = `{"known":true}`
			ts = base.Add(time.Second)
		case includeRedacted && i == 1:
			url = "http://api.internal/v1/items/REDACT:secret-token-42"
			respBody = `{"redacted_match":true}`
			ts = base.Add(2 * time.Second)
		case includeExtraPath != "" && i == 2:
			url = "http://api.internal" + includeExtraPath
			respBody = `{"set2_added":true}`
			ts = base.Add(3 * time.Second)
		case i >= nPlain && i < nPlain+nUUID:
			idx := i - nPlain
			url = fmt.Sprintf("http://api.internal/v1/uuid-items/550e8400-e29b-41d4-a716-%012d", idx)
			respBody = fmt.Sprintf(`{"uuid_item":%d}`, idx)
		case i >= nPlain+nUUID:
			idx := i - (nPlain + nUUID)
			method = "POST"
			url = "http://api.internal/v1/orders"
			reqBody = fmt.Sprintf(`{"order_id":%d,"sku":"sku-%d"}`, 200000+idx, idx)
			respBody = fmt.Sprintf(`{"order_id":%d,"status":"created"}`, 200000+idx)
			lifetime = models.LifetimePerTest
		}

		mk := makeHTTPWindowMock(nm, method, url, respBody, ts)
		mk.Spec.HTTPReq.Body = reqBody
		mk.Spec.HTTPReq.Header = map[string]string{
			"Host":   "api.internal",
			"Accept": "application/json",
		}
		if reqBody != "" {
			mk.Spec.HTTPReq.Header["Content-Type"] = "application/json"
		}
		if mk.Spec.HTTPResp.Header == nil {
			mk.Spec.HTTPResp.Header = map[string]string{}
		}
		mk.Spec.HTTPResp.Header["Content-Length"] = strconv.Itoa(len(respBody))
		mk.Spec.HTTPResp.Header["Content-Type"] = "application/json"
		if includeRedacted && i == 1 {
			mk.Noise = []string{"^REDACT:secret-token-42$"}
		}
		mk.TestModeInfo.Lifetime = lifetime
		mk.TestModeInfo.LifetimeDerived = true
		mk.TestModeInfo.Consume = models.ConsumeReuse
		if err := disk.Add(mk); err != nil {
			t.Fatal(err)
		}
		if includeRedacted && i == 1 {
			pinnedMocks = append(pinnedMocks, mk)
		}
		// Only session-lifetime mocks belong to the outside pool; per-test
		// POST /v1/orders mocks belong to tests (and remain on disk).
		if lifetime == models.LifetimeSession {
			poolNames = append(poolNames, nm)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatal(err)
	}
	disk.Finalize()

	wins := make([]models.TestWindow, 40)
	for wi := 0; wi < 40; wi++ {
		ws := testStart.Add(time.Duration(wi) * 15 * time.Second)
		wins[wi] = models.TestWindow{
			TestCase: fmt.Sprintf("test-%d", wi+1),
			Start:    ws,
			End:      ws.Add(10 * time.Second),
		}
	}
	return disk, poolNames, pinnedMocks, wins, testStart, testEnd
}

func mountNeverRecordedSet(t *testing.T, mm *proxy.MockManager, disk *proxy.DiskMocks, poolNames []string, pinnedMocks []*models.Mock, wins []models.TestWindow, testStart, testEnd time.Time, poolKey string) {
	t.Helper()
	pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, false, testStart, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	mm.SetExactPoolWindow(pw)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetRecordingSource(disk.RangeKeys)
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		return disk.RangeAll(visit)
	})
	mm.SetRecordedAllRequestsOnly(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		return disk.RangeAllRequestsOnly(visit)
	})
	mm.SeedRecordedWindows(wins)
	mm.SetMocksWithWindow(nil, pinnedMocks, models.BaseTime, testEnd.Add(time.Hour))
	mm.ServeExactPool(poolKey, poolNames)
}

func sendHTTPWireNeverRecordedWithReport(t *testing.T, h integrations.Integrations, mm *proxy.MockManager, method, rawURL, body string) (int, time.Duration, *models.MockMismatchReport) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	deadline := time.Now().Add(10 * time.Second)
	_ = clientConn.SetDeadline(deadline)
	_ = serverConn.SetDeadline(deadline)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "nr-c")
	ctx = context.WithValue(ctx, models.DestConnectionIDKey, "nr-d")
	var reported error
	ctx = models.WithMockMismatchReporter(ctx, func(err error) { reported = err })

	done := make(chan error, 1)
	t0 := time.Now()
	go func() {
		done <- h.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Addr: "api.internal:80"}, mm, models.OutgoingOptions{})
		_ = serverConn.Close()
	}()

	tr := &http.Transport{
		DisableCompression: true,
		DisableKeepAlives:  true,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
	}
	var bodyReader io.Reader
	if body != "" {
		bodyReader = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		cancel()
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, rErr := (&http.Client{Transport: tr, Timeout: 10 * time.Second}).Do(req)
	status := 0
	if rErr == nil && resp != nil {
		status = resp.StatusCode
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	_ = clientConn.Close()
	cancel()
	<-done
	dur := time.Since(t0)
	var withReport interface {
		MismatchReport() *models.MockMismatchReport
	}
	var rep *models.MockMismatchReport
	if reported != nil && errors.As(reported, &withReport) {
		rep = withReport.MismatchReport()
	}
	return status, dur, rep
}

func sendHTTPWireNeverRecorded(t *testing.T, h integrations.Integrations, mm *proxy.MockManager, method, rawURL, body string) (int, time.Duration) {
	st, dur, _ := sendHTTPWireNeverRecordedWithReport(t, h, mm, method, rawURL, body)
	return st, dur
}

func runNeverRecordedSuiteForSize(t *testing.T, total int) {
	t.Helper()
	httpparser.SetURLRedaction(func(site httpparser.URLRedactionSite, live string) (string, bool) {
		return "REDACT:" + live, true
	})
	t.Cleanup(func() { httpparser.SetURLRedaction(nil) })

	disk, poolNames, pinned, wins, testStart, testEnd := buildNeverRecordedDiskAndPool(t, total, false, "")
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mountNeverRecordedSet(t, mm, disk, poolNames, pinned, wins, testStart, testEnd, "gap-0")
	h := httpparser.New(zap.NewNop())

	measure20 := func(label string, d *proxy.DiskMocks, idBase int, shapePrefix string) (time.Duration, int64) {
		l0 := d.DiskLoads()
		var sum time.Duration
		for i := 0; i < 10; i++ {
			st, dur := sendHTTPWireNeverRecorded(t, h, mm, http.MethodGet, fmt.Sprintf("http://api.internal/v1/items/%d", idBase+i), "")
			if st == http.StatusOK {
				t.Fatalf("[%s] plain-id[%d] unexpectedly answered 200", label, i)
			}
			sum += dur
		}
		for i := 0; i < 10; i++ {
			st, dur := sendHTTPWireNeverRecorded(t, h, mm, http.MethodGet, fmt.Sprintf("http://api.internal/v1/%s-%d", shapePrefix, i), "")
			if st == http.StatusOK {
				t.Fatalf("[%s] shape[%d] unexpectedly answered 200", label, i)
			}
			sum += dur
		}
		return sum, d.DiskLoads() - l0
	}

	// 1. Known start-up call answers 200.
	if st, dur := sendHTTPWireNeverRecorded(t, h, mm, http.MethodGet, "http://api.internal/v1/boot/known", ""); st != http.StatusOK {
		t.Fatalf("[total=%d] known boot call: status=%d want=200 (dur=%v)", total, st, dur)
	}

	// 2. Start outside: first never-recorded + repeat (< 1ms target, 0 disk loads).
	l0 := disk.DiskLoads()
	stFirst, dFirst := sendHTTPWireNeverRecorded(t, h, mm, http.MethodGet, "http://api.internal/v1/items/9999001", "")
	l1 := disk.DiskLoads()
	stAgain, dAgain := sendHTTPWireNeverRecorded(t, h, mm, http.MethodGet, "http://api.internal/v1/items/9999001", "")
	l2 := disk.DiskLoads()
	if stFirst == http.StatusOK || stAgain == http.StatusOK {
		t.Fatalf("[total=%d] expected refusal on never-recorded plain ID, got first=%d again=%d", total, stFirst, stAgain)
	}
	if l2-l1 != 0 {
		t.Errorf("[total=%d] repeat refused call decoded %d disk mocks, want 0", total, l2-l1)
	}
	if dAgain > 5*time.Millisecond {
		t.Errorf("[total=%d] repeat refused call took %v, want <= 5ms", total, dAgain)
	}

	// 3. Start outside: 20 diff (10 plain + 10 shape), 20 diff NEW UUIDs, 20 diff NEW POSTs.
	startOutDur, startOutLoads := measure20("start-out", disk, 9999100, "start-unknown")

	lUUID0 := disk.DiskLoads()
	var sumUUIDPlain time.Duration
	for i := 0; i < 20; i++ {
		u := fmt.Sprintf("http://api.internal/v1/items/550e8400-e29b-41d4-a716-999999%06d", i)
		st, d := sendHTTPWireNeverRecorded(t, h, mm, http.MethodGet, u, "")
		if st == http.StatusOK {
			t.Fatalf("[total=%d] uuid_on_plain[%d] unexpectedly answered 200", total, i)
		}
		sumUUIDPlain += d
	}
	loadsUUIDPlain := disk.DiskLoads() - lUUID0

	lPost0 := disk.DiskLoads()
	var sumPost time.Duration
	for i := 0; i < 20; i++ {
		body := fmt.Sprintf(`{"order_id":%d,"sku":"never-sku-%d"}`, 8888000+i, i)
		st, d := sendHTTPWireNeverRecorded(t, h, mm, http.MethodPost, fmt.Sprintf("http://api.internal/v1/never-post-route-%d", i), body)
		if st == http.StatusOK {
			t.Fatalf("[total=%d] start post_never[%d] unexpectedly answered 200", total, i)
		}
		sumPost += d
	}
	loadsPost := disk.DiskLoads() - lPost0

	// 4. Start inside test-1: 20 diff + repeat.
	mm.ServeExactTest("test-1", nil)
	startInDur, startInLoads := measure20("start-in", disk, 7777100, "start-in-unknown")
	lInRep0 := disk.DiskLoads()
	_, dInRep := sendHTTPWireNeverRecorded(t, h, mm, http.MethodGet, "http://api.internal/v1/items/7777100", "")
	loadsInRep := disk.DiskLoads() - lInRep0

	// 5. After test 40 (gap-40 outside + test-40 inside): 20 diff plain+shape + 20 diff NEW UUIDs on UUID cohort.
	for ti := 2; ti <= 40; ti++ {
		mm.ServeExactTest(fmt.Sprintf("test-%d", ti), nil)
	}
	after40InDur, after40InLoads := measure20("after40-in", disk, 6666500, "after40-in-unknown")

	mm.ServeExactPool("gap-40", poolNames)
	after40OutDur, after40OutLoads := measure20("after40-out", disk, 6666100, "after40-out-unknown")

	lGapUUID0 := disk.DiskLoads()
	var sumGapUUID time.Duration
	for i := 0; i < 20; i++ {
		u := fmt.Sprintf("http://api.internal/v1/uuid-items/550e8400-e29b-41d4-a716-888888%06d", i)
		st, d := sendHTTPWireNeverRecorded(t, h, mm, http.MethodGet, u, "")
		if st == http.StatusOK {
			t.Fatalf("[total=%d] gap40 uuid[%d] unexpectedly answered 200", total, i)
		}
		sumGapUUID += d
	}
	loadsGapUUID := disk.DiskLoads() - lGapUUID0

	// 20 different NEW POSTs on the giant single-path POST /v1/orders cohort in gap-40.
	lGapPost0 := disk.DiskLoads()
	var sumGapPost time.Duration
	for i := 0; i < 20; i++ {
		body := fmt.Sprintf(`{"order_id":%d,"sku":"never-sku-%d"}`, 8888000+i, i)
		st, d := sendHTTPWireNeverRecorded(t, h, mm, http.MethodPost, "http://api.internal/v1/orders", body)
		if st == http.StatusOK {
			t.Fatalf("[total=%d] gap40 post[%d] unexpectedly answered 200", total, i)
		}
		sumGapPost += d
	}
	loadsGapPost := disk.DiskLoads() - lGapPost0

	// 6. Second set on SAME MockManager with identical rec-00000..rec-NNNNN names.
	disk2, poolNames2, pinned2, wins2, ts2, te2 := buildNeverRecordedDiskAndPool(t, total, false, "")
	mountNeverRecordedSet(t, mm, disk2, poolNames2, pinned2, wins2, ts2, te2, "set2-gap-0")
	if st, _ := sendHTTPWireNeverRecorded(t, h, mm, http.MethodGet, "http://api.internal/v1/boot/known", ""); st != http.StatusOK {
		t.Fatalf("[total=%d] set2 known boot: status=%d want=200", total, st)
	}
	set2OutDur, set2OutLoads := measure20("set2-out", disk2, 5555100, "set2-out-unknown")
	mm.ServeExactTest("test-1", nil)
	set2InDur, set2InLoads := measure20("set2-in", disk2, 4444100, "set2-in-unknown")

	t.Logf("NEVER_RECORDED_SUMMARY total=%d first=%v(loads=%d) repeat=%v(loads=%d) start_out=%v(loads=%d) start_in=%v(loads=%d,rep=%v/%d) uuid_plain=%v(loads=%d) post_out=%v(loads=%d) after40_out=%v(loads=%d) after40_in=%v(loads=%d) after40_uuid=%v(loads=%d) after40_post=%v(loads=%d) set2_out=%v(loads=%d) set2_in=%v(loads=%d)",
		total, dFirst, l1-l0, dAgain, l2-l1,
		startOutDur, startOutLoads,
		startInDur, startInLoads, dInRep, loadsInRep,
		sumUUIDPlain, loadsUUIDPlain,
		sumPost, loadsPost,
		after40OutDur, after40OutLoads,
		after40InDur, after40InLoads,
		sumGapUUID, loadsGapUUID,
		sumGapPost, loadsGapPost,
		set2OutDur, set2OutLoads,
		set2InDur, set2InLoads,
	)

	for _, chk := range []struct {
		name  string
		dur   time.Duration
		loads int64
		maxL  int64
	}{
		{"start_out", startOutDur, startOutLoads, 64},
		{"start_in", startInDur, startInLoads, 64},
		{"uuid_plain", sumUUIDPlain, loadsUUIDPlain, 64},
		{"post_out", sumPost, loadsPost, 128},
		{"after40_out", after40OutDur, after40OutLoads, 64},
		{"after40_in", after40InDur, after40InLoads, 64},
		{"after40_uuid", sumGapUUID, loadsGapUUID, 64},
		{"after40_post", sumGapPost, loadsGapPost, 64},
		{"set2_out", set2OutDur, set2OutLoads, 64},
		{"set2_in", set2InDur, set2InLoads, 64},
	} {
		if chk.loads > chk.maxL {
			t.Errorf("[total=%d] %s decoded %d disk mocks, want <= %d", total, chk.name, chk.loads, chk.maxL)
		}
		if chk.dur > 100*time.Millisecond {
			t.Errorf("[total=%d] %s took %v, want <= 100ms", total, chk.name, chk.dur)
		}
	}
	if loadsInRep != 0 {
		t.Errorf("[total=%d] inside-test repeat decoded %d disk mocks, want 0", total, loadsInRep)
	}
}

func TestHTTPNeverRecorded_NeverRecorded_Budget(t *testing.T) {
	if os.Getenv("RUN_HTTP_30K_PROFILE") != "" {
		t.Run("11000", func(t *testing.T) { runNeverRecordedSuiteForSize(t, 11000) })
		t.Run("30000", func(t *testing.T) { runNeverRecordedSuiteForSize(t, 30000) })
		return
	}
	runNeverRecordedSuiteForSize(t, 11000)
}

func TestHTTPNeverRecorded_NeverRecorded_RedactedURLPreserved(t *testing.T) {
	httpparser.SetURLRedaction(func(site httpparser.URLRedactionSite, live string) (string, bool) {
		if live == "secret-token-42" {
			return "REDACT:secret-token-42", true
		}
		return "", false
	})
	t.Cleanup(func() { httpparser.SetURLRedaction(nil) })

	disk, poolNames, pinned, wins, testStart, testEnd := buildNeverRecordedDiskAndPool(t, 6000, true, "")
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mountNeverRecordedSet(t, mm, disk, poolNames, pinned, wins, testStart, testEnd, "gap-0")
	h := httpparser.New(zap.NewNop())

	// Even though /v1/items/* is a giant cohort (>4,096), the set contains 1
	// redacted URL recording (/v1/items/REDACT:secret-token-42), so
	// httpSetMayHaveRedactedURL MUST stay true and serve 200 with zero false refusal.
	st, _ := sendHTTPWireNeverRecorded(t, h, mm, http.MethodGet, "http://api.internal/v1/items/secret-token-42", "")
	if st != http.StatusOK {
		t.Fatalf("redacted URL call on giant cohort got status=%d, want 200", st)
	}
}

func TestHTTPNeverRecorded_NeverRecorded_RefusalReportParityAndSetReset(t *testing.T) {
	httpparser.SetURLRedaction(func(site httpparser.URLRedactionSite, live string) (string, bool) {
		return "REDACT:" + live, true
	})
	t.Cleanup(func() { httpparser.SetURLRedaction(nil) })

	disk1, poolNames1, pinned1, wins1, ts1, te1 := buildNeverRecordedDiskAndPool(t, 6000, false, "")
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mountNeverRecordedSet(t, mm, disk1, poolNames1, pinned1, wins1, ts1, te1, "gap-0")
	h := httpparser.New(zap.NewNop())

	// 1. Two identical refusals in set 1: second hits cache (<1ms, 0 disk loads)
	//    and MUST emit a byte-for-byte identical mismatch report.
	st1, _, r1 := sendHTTPWireNeverRecordedWithReport(t, h, mm, http.MethodGet, "http://api.internal/v1/items/999888", "")
	lMid := disk1.DiskLoads()
	st2, d2, r2 := sendHTTPWireNeverRecordedWithReport(t, h, mm, http.MethodGet, "http://api.internal/v1/items/999888", "")
	lAfter := disk1.DiskLoads()
	if st1 == http.StatusOK || st2 == http.StatusOK {
		t.Fatalf("expected refusal, got st1=%d st2=%d", st1, st2)
	}
	if lAfter-lMid != 0 {
		t.Fatalf("cached repeat decoded %d disk mocks, want 0", lAfter-lMid)
	}
	if d2 > 5*time.Millisecond {
		t.Fatalf("cached repeat took %v, want <= 5ms", d2)
	}
	if r1 == nil || r2 == nil {
		t.Fatalf("expected non-nil mismatch reports, got r1=%v r2=%v", r1, r2)
	}
	if r1.MatchPhase != r2.MatchPhase || r1.ClosestMock != r2.ClosestMock ||
		r1.Diff != r2.Diff || r1.NextSteps != r2.NextSteps ||
		r1.CandidateCount != r2.CandidateCount || r1.Reason != r2.Reason {
		t.Fatalf("cached refusal report drifted:\nfirst:  %+v\nrepeat: %+v", r1, r2)
	}

	// 2. Stage set 2 on the SAME MockManager with identical rec-00000.. names,
	//    this time containing /v1/items/999888 -> cache MUST have cleared on
	//    restage so /v1/items/999888 now answers 200.
	disk2, poolNames2, pinned2, wins2, ts2, te2 := buildNeverRecordedDiskAndPool(t, 6000, false, "/v1/items/999888")
	mountNeverRecordedSet(t, mm, disk2, poolNames2, pinned2, wins2, ts2, te2, "set2-gap-0")
	stSet2, _ := sendHTTPWireNeverRecorded(t, h, mm, http.MethodGet, "http://api.internal/v1/items/999888", "")
	if stSet2 != http.StatusOK {
		t.Fatalf("set 2 call for newly recorded /v1/items/999888 got status=%d, want 200 (stale refusal cache!)", stSet2)
	}
}

func TestHTTPNeverRecorded_NeverRecorded_ConcurrentRaceAndRestage(t *testing.T) {
	httpparser.SetURLRedaction(func(site httpparser.URLRedactionSite, live string) (string, bool) {
		return "REDACT:" + live, true
	})
	t.Cleanup(func() { httpparser.SetURLRedaction(nil) })

	disk, poolNames, pinned, wins, ts, te := buildNeverRecordedDiskAndPool(t, 5000, false, "")
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mountNeverRecordedSet(t, mm, disk, poolNames, pinned, wins, ts, te, "gap-0")
	h := httpparser.New(zap.NewNop())

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				if (id+j)%3 == 0 {
					st, _ := sendHTTPWireNeverRecorded(t, h, mm, http.MethodGet, "http://api.internal/v1/boot/known", "")
					if st != http.StatusOK {
						t.Errorf("worker %d known boot got %d, want 200", id, st)
					}
				} else {
					st, _ := sendHTTPWireNeverRecorded(t, h, mm, http.MethodGet, fmt.Sprintf("http://api.internal/v1/items/%d", 999500+id%2), "")
					if st == http.StatusOK {
						t.Errorf("worker %d never-recorded got 200", id)
					}
				}
			}
		}(g)
	}
	wg.Wait()
}
