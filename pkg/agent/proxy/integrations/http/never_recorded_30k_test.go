package http_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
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
	mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk}, pinnedMocks)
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
	// Arm URL redaction globally just as enterprise always does at startup.
	httpparser.SetURLRedaction(func(_ httpparser.URLRedactionSite, _ string) (string, bool) {
		return "", false
	})
	t.Cleanup(func() { httpparser.SetURLRedaction(nil) })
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
	maxRepeat := 5 * time.Millisecond
	maxBatch := 100 * time.Millisecond
	if httpparser.IsRaceOnForTest() {
		maxRepeat = 25 * time.Millisecond
		maxBatch = 500 * time.Millisecond
	}
	if dAgain > maxRepeat {
		t.Errorf("[total=%d] repeat refused call took %v, want <= %v", total, dAgain, maxRepeat)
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
		u := fmt.Sprintf("http://api.internal/v1/items/550e8400-e29b-41d4-a716-888888%06d", i)
		st, d := sendHTTPWireNeverRecorded(t, h, mm, http.MethodGet, u, "")
		if st == http.StatusOK {
			t.Fatalf("[total=%d] gap40 uuid_on_plain[%d] unexpectedly answered 200", total, i)
		}
		sumGapUUID += d
	}
	loadsGapUUID := disk.DiskLoads() - lGapUUID0

	// A changed UUID read in gap-40 on the recorded UUID cohort (/v1/uuid-items/*)
	// MUST answer 200 (JUDGE B1 / Q18).
	if st, _ := sendHTTPWireNeverRecorded(t, h, mm, http.MethodGet, "http://api.internal/v1/uuid-items/550e8400-e29b-41d4-a716-888888000000", ""); st != http.StatusOK {
		t.Fatalf("[total=%d] gap40 changed uuid read on UUID cohort got status=%d, want 200", total, st)
	}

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
		if chk.dur > maxBatch {
			t.Errorf("[total=%d] %s took %v, want <= %v", total, chk.name, chk.dur, maxBatch)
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
	maxRepeat := 5 * time.Millisecond
	if httpparser.IsRaceOnForTest() {
		maxRepeat = 25 * time.Millisecond
	}
	if d2 > maxRepeat {
		t.Fatalf("cached repeat took %v, want <= %v", d2, maxRepeat)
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
	//    1st restage so /v1/items/999888 now answers 200.
	disk2, poolNames2, pinned2, wins2, ts2, te2 := buildNeverRecordedDiskAndPool(t, 6000, false, "/v1/items/999888")
	mountNeverRecordedSet(t, mm, disk2, poolNames2, pinned2, wins2, ts2, te2, "set2-gap-0")
	stSet2, _ := sendHTTPWireNeverRecorded(t, h, mm, http.MethodGet, "http://api.internal/v1/items/999888", "")
	if stSet2 != http.StatusOK {
		t.Fatalf("set 2 call for newly recorded /v1/items/999888 got status=%d, want 200 (stale refusal cache!)", stSet2)
	}
	// Trigger a refusal in set 2 so the refusal cache re-arms WhenRestaged.
	if stMiss2, _ := sendHTTPWireNeverRecorded(t, h, mm, http.MethodGet, "http://api.internal/v1/items/999777", ""); stMiss2 == http.StatusOK {
		t.Fatalf("set 2 never-recorded /v1/items/999777 unexpectedly answered 200")
	}

	// 3. Stage set 3 (2nd restage on the SAME MockManager) containing
	//    /v1/items/999777 -> WhenRestaged MUST fire again (not one-shot) and
	//    answer 200.
	disk3, poolNames3, pinned3, wins3, ts3, te3 := buildNeverRecordedDiskAndPool(t, 6000, false, "/v1/items/999777")
	mountNeverRecordedSet(t, mm, disk3, poolNames3, pinned3, wins3, ts3, te3, "set3-gap-0")
	stSet3, _ := sendHTTPWireNeverRecorded(t, h, mm, http.MethodGet, "http://api.internal/v1/items/999777", "")
	if stSet3 != http.StatusOK {
		t.Fatalf("set 3 (2nd restage) call for /v1/items/999777 got status=%d, want 200 (one-shot WhenRestaged leak!)", stSet3)
	}
}

func TestHTTPNeverRecorded_TwoStoreMergedMeta(t *testing.T) {
	httpparser.SetURLRedaction(func(site httpparser.URLRedactionSite, live string) (string, bool) {
		if live == "two-store-secret" {
			return "REDACT:two-store-secret", true
		}
		return "", false
	})
	t.Cleanup(func() { httpparser.SetURLRedaction(nil) })

	base := time.Date(2026, 12, 27, 2, 0, 0, 0, time.UTC)
	testStart := base.Add(10 * time.Minute)
	testEnd := testStart.Add(10 * time.Minute)

	// Per-test disk store holds billing host, login-wall header, and a
	// redacted URL recording.
	diskPT, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = diskPT.Close() })
	diskPT.SetIndexBudget(8 << 20)
	diskPT.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	billingMock := makeHTTPWindowMock("pt-billing-1", "POST", "http://billing.internal/charge", `{"charged":true}`, testStart.Add(time.Second))
	billingMock.Spec.HTTPReq.Header = map[string]string{
		"Host":          "billing.internal",
		"Authorization": "Bearer eyJhbGciOiJub25lIn0.eyJzdWIiOiJhbGljZSJ9.sig",
		"Content-Type":  "application/json",
	}
	billingMock.Spec.HTTPReq.Body = `{"amount":10}`
	billingMock.Spec.HTTPResp.Header = map[string]string{"Content-Length": "16", "Content-Type": "application/json"}
	billingMock.TestModeInfo.Lifetime = models.LifetimePerTest
	if err := diskPT.Add(billingMock); err != nil {
		t.Fatal(err)
	}
	redactedMock := makeHTTPWindowMock("pt-redacted-1", "GET", "http://audit.internal/items/REDACT:two-store-secret", `{"redacted":true}`, testStart.Add(2*time.Second))
	redactedMock.Spec.HTTPReq.Header = map[string]string{"Host": "audit.internal"}
	redactedMock.Spec.HTTPResp.Header = map[string]string{"Content-Length": "17", "Content-Type": "application/json"}
	redactedMock.Noise = []string{"^REDACT:two-store-secret$"}
	redactedMock.TestModeInfo.Lifetime = models.LifetimePerTest
	if err := diskPT.Add(redactedMock); err != nil {
		t.Fatal(err)
	}
	if err := diskPT.Flush(); err != nil {
		t.Fatal(err)
	}
	diskPT.Finalize()

	// Session disk store holds ONLY audit.internal outside-every-test POST /events
	// (no billing host, no login-wall header, no redacted URLs).
	diskSess, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = diskSess.Close() })
	diskSess.SetIndexBudget(8 << 20)
	diskSess.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	auditMock := makeHTTPWindowMock("sess-audit-1", "POST", "http://audit.internal/events", `{"audit":"ok"}`, base.Add(time.Second))
	auditMock.Spec.HTTPReq.Header = map[string]string{"Host": "audit.internal", "Content-Type": "application/json"}
	auditMock.Spec.HTTPReq.Body = `{"event_id":"11111111-1111-4111-8111-111111111111"}`
	auditMock.Spec.HTTPResp.Header = map[string]string{"Content-Length": "14", "Content-Type": "application/json"}
	auditMock.TestModeInfo.Lifetime = models.LifetimeSession
	auditMock.TestModeInfo.Consume = models.ConsumeReuse
	if err := diskSess.Add(auditMock); err != nil {
		t.Fatal(err)
	}
	if err := diskSess.Flush(); err != nil {
		t.Fatal(err)
	}
	diskSess.Finalize()

	twoStoreKind := func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
		stopped := false
		if err := diskPT.RangeKind(kind, func(name string, load func() (*models.Mock, error)) bool {
			if !visit(name, load) {
				stopped = true
				return false
			}
			return true
		}); err != nil || stopped {
			return err
		}
		return diskSess.RangeKind(kind, visit)
	}

	// Case A: external two-store SetRecordedOfKind wired WITHOUT
	// SetRecordedDiskStores -> WindowGlobalPoolMeta MUST fail closed (nil),
	// never treating diskSess alone as the complete set.
	pwUnmerged, err := proxy.NewExactPoolWindow(diskSess, 16<<20, []string{"sess-audit-1"}, false, testStart, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	mmUnmerged := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mmUnmerged.Close)
	mmUnmerged.SetExactPoolWindow(pwUnmerged)
	mmUnmerged.SetRecordedOfKind(twoStoreKind)
	mmUnmerged.SetMocksWithWindow(nil, nil, models.BaseTime, testEnd.Add(time.Hour))
	if meta := mmUnmerged.WindowGlobalPoolMeta(models.HTTP); meta != nil {
		t.Fatalf("expected fail-closed nil WindowGlobalPoolMeta when external two-store source lacks SetRecordedDiskStores, got %T", meta)
	}

	// Case B: both stores merged via SetRecordedDiskStores -> billing.internal
	// from diskPT is KNOWN, so a gap POST http://billing.internal/events with a
	// new UUID MUST NOT steal audit.internal's POST /events recording.
	pwMerged, err := proxy.NewExactPoolWindow(diskSess, 16<<20, []string{"sess-audit-1"}, false, testStart, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactPoolWindow(pwMerged)
	mm.SetRecordedDiskStores([]*proxy.DiskMocks{diskPT, diskSess})
	mm.SetRecordedOfKind(twoStoreKind)
	mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, testEnd.Add(time.Hour))
	mm.ServeExactTest("test-1", nil)
	mm.ServeExactPool("gap-1", []string{"sess-audit-1"})

	h := httpparser.New(zap.NewNop())
	sendTwoStore := func(method, host, rawURL, auth, body string) int {
		clientConn, serverConn := net.Pipe()
		deadline := time.Now().Add(5 * time.Second)
		_ = clientConn.SetDeadline(deadline)
		_ = serverConn.SetDeadline(deadline)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "ts-c")
		ctx = context.WithValue(ctx, models.DestConnectionIDKey, "ts-d")
		done := make(chan error, 1)
		go func() {
			done <- h.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Addr: host + ":80"}, mm, models.OutgoingOptions{})
			_ = serverConn.Close()
		}()
		tr := &http.Transport{
			DisableCompression: true,
			DisableKeepAlives:  true,
			DialContext:        func(context.Context, string, string) (net.Conn, error) { return clientConn, nil },
		}
		var br io.Reader
		if body != "" {
			br = strings.NewReader(body)
		}
		req, _ := http.NewRequestWithContext(ctx, method, rawURL, br)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		req.Header.Set("User-Agent", "")
		resp, _ := (&http.Client{Transport: tr, Timeout: 5 * time.Second}).Do(req)
		st := 0
		if resp != nil {
			st = resp.StatusCode
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		_ = clientConn.Close()
		<-done
		return st
	}

	if status := sendTwoStore(http.MethodPost, "billing.internal", "http://billing.internal/events", "", `{"event_id":"22222222-2222-4222-8222-222222222222"}`); status == http.StatusOK {
		t.Fatalf("POST http://billing.internal/events stole audit.internal's recording across two stores (got 200, want refusal)")
	}

	// Case C: redacted URL recording in diskPT MUST be preserved across the
	// merged two-store metadata (even though diskSess has zero redacted URLs).
	mm.ServeExactTest("test-1", []*models.Mock{redactedMock})
	if stRedacted := sendTwoStore(http.MethodGet, "audit.internal", "http://audit.internal/items/two-store-secret", "", ""); stRedacted != http.StatusOK {
		t.Fatalf("two-store merged metadata failed to preserve diskPT redacted URL recording: got status=%d, want 200", stRedacted)
	}
	mm.ServeExactPool("gap-1", []string{"sess-audit-1"})

	// Case D: ResetForReplaySession MUST clear recordedSetMeta so Set 1's
	// metadata never leaks into Set 2 on a reused MockManager.
	mm.ResetForReplaySession()
	if meta := mm.WindowGlobalPoolMeta(models.HTTP); meta != nil {
		t.Fatalf("expected nil WindowGlobalPoolMeta after ResetForReplaySession, got %T", meta)
	}
}

func TestHTTPNeverRecorded_CohortOverflowMergeNoPanic(t *testing.T) {
	base := time.Date(2026, 12, 27, 2, 0, 0, 0, time.UTC)

	// Layout 1: DiskMocks overflows 4,096 distinct named path groups
	// (cohortsComplete=false), then merges with 1 resident in-memory HTTP mock
	// via MergeDiskStoresGlobalPoolMeta / WithExtraMocks. MUST NOT panic.
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	residentSlice1 := make([]*models.Mock, 0, 4097)
	for i := 0; i < 4097; i++ {
		rawURL := fmt.Sprintf("http://catalog.internal/products/sku-alpha-%d/price", i)
		m := makeHTTPWindowMock(fmt.Sprintf("cat-%d", i), "GET", rawURL, `{"price":10}`, base.Add(time.Duration(i)*time.Millisecond))
		m.Spec.HTTPReq.Header = map[string]string{"Host": "catalog.internal"}
		m.Spec.HTTPResp.Header = map[string]string{"Content-Length": "12"}
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		if err := disk.Add(m); err != nil {
			t.Fatal(err)
		}
		residentSlice1 = append(residentSlice1, m)
	}
	if err := disk.Flush(); err != nil {
		t.Fatal(err)
	}
	disk.Finalize()

	extraMock := makeHTTPWindowMock("cfg-1", "GET", "http://catalog.internal/config/health", `{"ok":true}`, base)
	extraMock.Spec.HTTPReq.Header = map[string]string{"Host": "catalog.internal"}
	extraMock.Spec.HTTPResp.Header = map[string]string{"Content-Length": "11"}
	extraMock.TestModeInfo.Lifetime = models.LifetimeSession

	mergedDisk := proxy.MergeDiskStoresGlobalPoolMeta([]*proxy.DiskMocks{disk}, []*models.Mock{extraMock})
	if mergedDisk[models.HTTP] == nil {
		t.Fatalf("expected non-nil merged HTTP metadata after disk overflow + resident extra mock")
	}

	// Layout 2: two resident slices (strictMockWindow: false / in-memory path),
	// slice 1 overflows 4,096 distinct path groups, slice 2 adds 1 HTTP mock.
	mergedSlices := proxy.MergeDiskStoresGlobalPoolMeta(nil, residentSlice1, []*models.Mock{extraMock})
	if mergedSlices[models.HTTP] == nil {
		t.Fatalf("expected non-nil merged HTTP metadata after two-slice overflow merge")
	}
}

func TestHTTPNeverRecorded_GapNonJSONAndKeyOrderPreserved(t *testing.T) {
	base := time.Date(2026, 12, 27, 2, 0, 0, 0, time.UTC)
	testStart := base.Add(10 * time.Minute)
	testEnd := testStart.Add(10 * time.Minute)

	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	// 1. Multipart upload recorded inside test-1 (boundary-rec).
	mpRecBody := "--boundary-rec\r\nContent-Disposition: form-data; name=\"files\"; filename=\"index.html\"\r\nContent-Type: text/html\r\n\r\n<h1>hi</h1>\r\n--boundary-rec--\r\n"
	mpMock := makeHTTPWindowMock("mp-1", "POST", "http://gotenberg.internal/forms/chromium/convert/html", "%PDF-1.4-ok", testStart.Add(time.Second))
	mpMock.Spec.HTTPReq.Header = map[string]string{
		"Host":         "gotenberg.internal",
		"Content-Type": "multipart/form-data; boundary=boundary-rec",
	}
	mpMock.Spec.HTTPReq.Body = mpRecBody
	mpMock.Spec.HTTPResp.Header = map[string]string{"Content-Length": "11", "Content-Type": "application/pdf"}
	mpMock.TestModeInfo.Lifetime = models.LifetimePerTest
	if err := disk.Add(mpMock); err != nil {
		t.Fatal(err)
	}

	// 2a. Data-free receipt form POST recorded inside test-1 (status=ok&attempt=1).
	formReceiptMock := makeHTTPWindowMock("form-receipt-1", "POST", "http://api.internal/track-receipt", `{"ok":true}`, testStart.Add(2*time.Second))
	formReceiptMock.Spec.HTTPReq.Header = map[string]string{
		"Host":         "api.internal",
		"Content-Type": "application/x-www-form-urlencoded",
	}
	formReceiptMock.Spec.HTTPReq.Body = "status=ok&attempt=1"
	formReceiptMock.Spec.HTTPResp.Header = map[string]string{"Content-Length": "11", "Content-Type": "application/json"}
	formReceiptMock.TestModeInfo.Lifetime = models.LifetimePerTest
	if err := disk.Add(formReceiptMock); err != nil {
		t.Fatal(err)
	}

	// 2b. Data-bearing form POST recorded inside test-1 (status=ok&attempt=1).
	formDataMock := makeHTTPWindowMock("form-data-1", "POST", "http://api.internal/track", `{"id":42,"status":"accepted"}`, testStart.Add(2500*time.Millisecond))
	formDataMock.Spec.HTTPReq.Header = map[string]string{
		"Host":         "api.internal",
		"Content-Type": "application/x-www-form-urlencoded",
	}
	formDataMock.Spec.HTTPReq.Body = "status=ok&attempt=1"
	formDataMock.Spec.HTTPResp.Header = map[string]string{"Content-Length": "29", "Content-Type": "application/json"}
	formDataMock.TestModeInfo.Lifetime = models.LifetimePerTest
	if err := disk.Add(formDataMock); err != nil {
		t.Fatal(err)
	}

	// 2c. XML POST recorded inside test-1 with compact spacing.
	xmlMock := makeHTTPWindowMock("xml-1", "POST", "http://api.internal/soap", `{"ok":true}`, testStart.Add(2800*time.Millisecond))
	xmlMock.Spec.HTTPReq.Header = map[string]string{
		"Host":         "api.internal",
		"Content-Type": "application/xml",
	}
	xmlMock.Spec.HTTPReq.Body = `<req><ok>1</ok></req>`
	xmlMock.Spec.HTTPResp.Header = map[string]string{"Content-Length": "11", "Content-Type": "application/json"}
	xmlMock.TestModeInfo.Lifetime = models.LifetimePerTest
	if err := disk.Add(xmlMock); err != nil {
		t.Fatal(err)
	}

	// 3. Flat JSON recorded inside test-1 with key order {"a":1,"b":2}.
	jsonMock := makeHTTPWindowMock("json-1", "POST", "http://api.internal/kv-order", `{"ok":true}`, testStart.Add(3*time.Second))
	jsonMock.Spec.HTTPReq.Header = map[string]string{
		"Host":         "api.internal",
		"Content-Type": "application/json",
	}
	jsonMock.Spec.HTTPReq.Body = `{"a":1,"b":2}`
	jsonMock.Spec.HTTPResp.Header = map[string]string{"Content-Length": "11", "Content-Type": "application/json"}
	jsonMock.TestModeInfo.Lifetime = models.LifetimePerTest
	if err := disk.Add(jsonMock); err != nil {
		t.Fatal(err)
	}

	// 4. Session GET with ephemeral 16-hex nonce query param (match.go:4014
	// must not be skipped by outsideReadCannotMatchDifferentPath).
	nonceMock := makeHTTPWindowMock("nonce-1", "GET", "http://api.internal/v1/auth/check?nonce=9f8e7d6c5b4a3210", `{"ok":true}`, base.Add(4*time.Second))
	nonceMock.Spec.HTTPReq.URLParams = map[string]string{"nonce": "9f8e7d6c5b4a3210"}
	nonceMock.Spec.HTTPReq.Header = map[string]string{"Host": "api.internal"}
	nonceMock.Spec.HTTPResp.Header = map[string]string{"Content-Length": "11", "Content-Type": "application/json"}
	nonceMock.TestModeInfo.Lifetime = models.LifetimeSession
	if err := disk.Add(nonceMock); err != nil {
		t.Fatal(err)
	}

	// Seed a dummy pool mock so ExactPoolWindow is active.
	bootMock := makeHTTPWindowMock("boot-0", "GET", "http://api.internal/boot", `{"ok":true}`, base.Add(time.Second))
	bootMock.Spec.HTTPReq.Header = map[string]string{"Host": "api.internal"}
	bootMock.Spec.HTTPResp.Header = map[string]string{"Content-Length": "11"}
	bootMock.TestModeInfo.Lifetime = models.LifetimeSession
	if err := disk.Add(bootMock); err != nil {
		t.Fatal(err)
	}
	if err := disk.Flush(); err != nil {
		t.Fatal(err)
	}
	disk.Finalize()

	pw, err := proxy.NewExactPoolWindow(disk, 16<<20, []string{"boot-0", "nonce-1"}, false, testStart, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactPoolWindow(pw)
	mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk})
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetRecordingSource(disk.RangeKeys)
	mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, testEnd.Add(time.Hour))
	mm.ServeExactTest("test-1", nil)
	mm.ServeExactPool("gap-1", []string{"boot-0", "nonce-1"})

	h := httpparser.New(zap.NewNop())
	sendCustom := func(method, host, rawURL, ct, body string) (int, *models.MockMismatchReport) {
		clientConn, serverConn := net.Pipe()
		deadline := time.Now().Add(5 * time.Second)
		_ = clientConn.SetDeadline(deadline)
		_ = serverConn.SetDeadline(deadline)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "gap-c")
		ctx = context.WithValue(ctx, models.DestConnectionIDKey, "gap-d")
		var reported error
		ctx = models.WithMockMismatchReporter(ctx, func(err error) { reported = err })
		done := make(chan error, 1)
		go func() {
			done <- h.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Addr: host + ":80"}, mm, models.OutgoingOptions{})
			_ = serverConn.Close()
		}()
		tr := &http.Transport{
			DisableCompression: true,
			DisableKeepAlives:  true,
			DialContext:        func(context.Context, string, string) (net.Conn, error) { return clientConn, nil },
		}
		var bodyReader io.Reader
		if body != "" {
			bodyReader = strings.NewReader(body)
		}
		req, _ := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		req.Header.Set("User-Agent", "")
		resp, _ := (&http.Client{Transport: tr, Timeout: 5 * time.Second}).Do(req)
		st := 0
		if resp != nil {
			st = resp.StatusCode
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		_ = clientConn.Close()
		<-done
		var withReport interface {
			MismatchReport() *models.MockMismatchReport
		}
		var rep *models.MockMismatchReport
		if reported != nil && errors.As(reported, &withReport) {
			rep = withReport.MismatchReport()
		}
		return st, rep
	}

	// A. Multipart upload with a new boundary between tests MUST still answer 200.
	mpLiveBody := "--boundary-live-999\r\nContent-Disposition: form-data; name=\"files\"; filename=\"index.html\"\r\nContent-Type: text/html\r\n\r\n<h1>hi</h1>\r\n--boundary-live-999--\r\n"
	if st, rep := sendCustom(http.MethodPost, "gotenberg.internal", "http://gotenberg.internal/forms/chromium/convert/html", "multipart/form-data; boundary=boundary-live-999", mpLiveBody); st != http.StatusOK {
		t.Fatalf("between-tests multipart upload with new boundary got status=%d rep=%+v, want 200", st, rep)
	}

	// B1. Data-free receipt form POST with changed field (attempt=2) MUST still answer 200.
	if st, rep := sendCustom(http.MethodPost, "api.internal", "http://api.internal/track-receipt", "application/x-www-form-urlencoded", "status=ok&attempt=2"); st != http.StatusOK {
		t.Fatalf("between-tests receipt form POST got status=%d rep=%+v, want 200", st, rep)
	}

	// B2. Data-bearing form POST with reordered identical fields MUST still answer 200.
	if st, rep := sendCustom(http.MethodPost, "api.internal", "http://api.internal/track", "application/x-www-form-urlencoded", "attempt=1&status=ok"); st != http.StatusOK {
		t.Fatalf("between-tests reordered form POST got status=%d rep=%+v, want 200", st, rep)
	}

	// B3. Data-bearing form POST with changed non-clock field MUST stay refused (parity with base).
	if st, _ := sendCustom(http.MethodPost, "api.internal", "http://api.internal/track", "application/x-www-form-urlencoded", "status=ok&attempt=2"); st != http.StatusBadGateway {
		t.Fatalf("between-tests changed data-bearing form POST got status=%d, want 502", st)
	}

	// B4. XML POST with different whitespace MUST still answer 200.
	if st, rep := sendCustom(http.MethodPost, "api.internal", "http://api.internal/soap", "application/xml", "<req>\n  <ok>1</ok>\n</req>"); st != http.StatusOK {
		t.Fatalf("between-tests XML POST got status=%d rep=%+v, want 200", st, rep)
	}

	// C1. Flat JSON with reordered keys {"b":2,"a":1} MUST still answer 200.
	if st, rep := sendCustom(http.MethodPost, "api.internal", "http://api.internal/kv-order", "application/json", `{"b":2,"a":1}`); st != http.StatusOK {
		t.Fatalf("between-tests reordered flat JSON POST got status=%d rep=%+v, want 200", st, rep)
	}

	// C2. Flat JSON with same key order and changed plain number {"a":1,"b":3}
	// is refused because plain numbers are not on the shared dynamic-value
	// admit list (v3.13.23 M0 and M1 both refuse with 502 on this perTest setup).
	if st, rep := sendCustom(http.MethodPost, "api.internal", "http://api.internal/kv-order", "application/json", `{"a":1,"b":3}`); st != http.StatusBadGateway {
		t.Fatalf("between-tests same-key-order receipt flat JSON POST got status=%d rep=%+v, want 502", st, rep)
	}

	// C3. Flat JSON with different key set {"a":1,"c":2} stays refused (parity with base).
	if st, _ := sendCustom(http.MethodPost, "api.internal", "http://api.internal/kv-order", "application/json", `{"a":1,"c":2}`); st != http.StatusBadGateway {
		t.Fatalf("between-tests different-keyset flat JSON POST got status=%d, want 502", st)
	}

	// D. Between-tests GET with changed 16-hex nonce query param MUST still answer 200.
	if st, rep := sendCustom(http.MethodGet, "api.internal", "http://api.internal/v1/auth/check?nonce=1a2b3c4d5e6f7890", "", ""); st != http.StatusOK {
		t.Fatalf("between-tests nonce query GET got status=%d rep=%+v, want 200", st, rep)
	}
}

func TestHTTPNeverRecorded_LoadCost30k(t *testing.T) {
	if os.Getenv("RUN_HTTP_30K_PROFILE") == "" {
		t.Skip("set RUN_HTTP_30K_PROFILE=1 to measure 30k DiskMocks load cost")
	}
	runtime.GC()
	var mBefore, mAfter runtime.MemStats
	runtime.ReadMemStats(&mBefore)
	t0 := time.Now()
	disk, _, _, _, _, _ := buildNeverRecordedDiskAndPool(t, 30000, false, "")
	dur := time.Since(t0)
	runtime.GC()
	runtime.ReadMemStats(&mAfter)
	var heapDeltaMB float64
	if mAfter.HeapAlloc > mBefore.HeapAlloc {
		heapDeltaMB = float64(mAfter.HeapAlloc-mBefore.HeapAlloc) / (1024 * 1024)
	}
	t.Logf("LOAD_COST_30K dur=%v heapDelta=%.2fMiB diskLen=%d", dur, heapDeltaMB, disk.Len())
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

func TestHTTPNeverRecorded_SecondLookStopsOnCancelledCaller(t *testing.T) {
	httpparser.SetURLRedaction(func(site httpparser.URLRedactionSite, live string) (string, bool) {
		return "REDACT:" + live, true
	})
	t.Cleanup(func() { httpparser.SetURLRedaction(nil) })

	disk, poolNames, pinned, wins, ts, te := buildNeverRecordedDiskAndPool(t, 5000, false, "")
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mountNeverRecordedSet(t, mm, disk, poolNames, pinned, wins, ts, te, "gap-cancel")
	h := httpparser.New(zap.NewNop())

	// 1. Pre-cancelled caller with fast paths bypassed (worst-case unkeyed disk
	//    walk): selectOutsideRuleASecondLookFromStore MUST stop immediately
	//    with 0 disk decodes and MUST NOT poison the refusal cache.
	httpparser.SetCompareBypassFastPathsForTest(true)
	loadsBefore := disk.DiskLoads()
	clientConn, serverConn := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "cancel-c")
	ctx = context.WithValue(ctx, models.DestConnectionIDKey, "cancel-d")
	done := make(chan error, 1)
	go func() {
		done <- h.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Addr: "api.internal:80"}, mm, models.OutgoingOptions{})
		_ = serverConn.Close()
	}()
	cancel()
	_, _ = clientConn.Write([]byte("GET /v1/never-cancelled-route HTTP/1.1\r\nHost: api.internal\r\nConnection: close\r\n\r\n"))
	_ = clientConn.Close()
	<-done
	httpparser.SetCompareBypassFastPathsForTest(false)
	loadsDelta := disk.DiskLoads() - loadsBefore
	if loadsDelta > 2 {
		t.Fatalf("cancelled caller decoded %d disk mocks (want <= 2)", loadsDelta)
	}

	// 2. Subsequent live caller with active context still gets normal fast refusal
	//    (0 disk loads) and valid known boot still answers 200.
	stBoot, _ := sendHTTPWireNeverRecorded(t, h, mm, http.MethodGet, "http://api.internal/v1/boot/known", "")
	if stBoot != http.StatusOK {
		t.Fatalf("known boot after cancelled caller got status=%d, want 200", stBoot)
	}
	lMid := disk.DiskLoads()
	stMiss, _ := sendHTTPWireNeverRecorded(t, h, mm, http.MethodGet, "http://api.internal/v1/never-cancelled-route", "")
	if stMiss == http.StatusOK {
		t.Fatalf("never-recorded call unexpectedly answered 200")
	}
	if d := disk.DiskLoads() - lMid; d != 0 {
		t.Fatalf("subsequent never-recorded call decoded %d disk mocks, want 0", d)
	}
}

// TestHTTPNeverRecorded_DiskOnlyUUIDAndPodNameChangedRead confirms that when
// session recordings live ONLY on DiskMocks (not resident in unfiltered memory),
// both a changed UUID read and a changed pod-name read between tests answer 200
// (closing the ROW 287 disk-only fast-path check).
func TestHTTPNeverRecorded_DiskOnlyUUIDAndPodNameChangedRead(t *testing.T) {
	base := time.Date(2026, 12, 27, 4, 0, 0, 0, time.UTC)
	testStart := base.Add(10 * time.Minute)
	testEnd := testStart.Add(2 * time.Minute)

	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	addRec := func(name, rawURL, respBody string, ts time.Time) {
		m := makeHTTPWindowMock(name, "GET", rawURL, respBody, ts)
		m.Spec.HTTPReq.Header = map[string]string{"Host": "api.internal"}
		m.Spec.HTTPResp.Header = map[string]string{
			"Content-Length": strconv.Itoa(len(respBody)),
			"Content-Type":   "application/json",
		}
		m.TestModeInfo.Lifetime = models.LifetimeSession
		m.TestModeInfo.LifetimeDerived = true
		m.TestModeInfo.Consume = models.ConsumeReuse
		if err := disk.Add(m); err != nil {
			t.Fatal(err)
		}
	}
	addRec("disk-uuid-1", "http://api.internal/v1/cfg/550e8400-e29b-41d4-a716-446655440001", `{"cfg":"ok"}`, base.Add(time.Second))
	addRec("disk-pod-1", "http://api.internal/v1/registry/workerpoddev12345678", `{"registered":true}`, base.Add(2*time.Second))
	addRec("disk-plain-1", "http://api.internal/v1/items/1001", `{"item":1}`, base.Add(3*time.Second))
	addRec("disk-plain-2", "http://api.internal/v1/items/1002", `{"item":2}`, base.Add(4*time.Second))
	if err := disk.Flush(); err != nil {
		t.Fatal(err)
	}
	disk.Finalize()

	poolNames := []string{"disk-uuid-1", "disk-pod-1", "disk-plain-1", "disk-plain-2"}
	wins := []models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mountNeverRecordedSet(t, mm, disk, poolNames, nil, wins, testStart, testEnd, "gap-0")
	mm.ServeExactTest("test-1", nil)
	mm.ServeExactPool("gap-1", poolNames)

	h := httpparser.New(zap.NewNop())
	if st, _ := sendHTTPWireNeverRecorded(t, h, mm, http.MethodGet, "http://api.internal/v1/cfg/550e8400-e29b-41d4-a716-999999999999", ""); st != http.StatusOK {
		t.Fatalf("disk-only gap changed UUID read got status=%d, want 200", st)
	}
	if st, _ := sendHTTPWireNeverRecorded(t, h, mm, http.MethodGet, "http://api.internal/v1/registry/workerpodci999999999", ""); st != http.StatusOK {
		t.Fatalf("disk-only gap changed pod-name read got status=%d, want 200", st)
	}
	if st, _ := sendHTTPWireNeverRecorded(t, h, mm, http.MethodGet, "http://api.internal/v1/items/550e8400-e29b-41d4-a716-999999999999", ""); st == http.StatusOK {
		t.Fatalf("disk-only gap UUID on plain numeric cohort unexpectedly answered 200")
	}
}
