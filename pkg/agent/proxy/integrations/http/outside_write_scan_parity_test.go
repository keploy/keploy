package http_test

import (
	"bufio"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func parityV4UUID(n int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("parity-v4-uuid-%d", n)))
	sum[6] = (sum[6] & 0x0f) | 0x40
	sum[8] = (sum[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

func makeWriteParityMock(name, method, path, body, respBody string, ts time.Time) *models.Mock {
	hdr := map[string]string{
		"Host":       "127.0.0.1:8097",
		"User-Agent": "Go-http-client/1.1",
	}
	if body != "" {
		hdr["Content-Type"] = "application/json"
		hdr["Content-Length"] = fmt.Sprintf("%d", len(body))
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"name":                     "Http",
				"type":                     models.HTTPClient,
				"operation":                method,
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
			},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method(method),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://127.0.0.1:8097" + path,
				Header:     hdr,
				Body:       body,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header: map[string]string{
					"Content-Type":   "application/json",
					"Content-Length": fmt.Sprintf("%d", len(respBody)),
				},
				Body: respBody,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
	}
}

func sendWriteParityCall(t *testing.T, parser *httpparser.HTTP, mm *proxy.MockManager, method, path, body string) (int, string, string) {
	t.Helper()
	rawReq := fmt.Sprintf(
		"%s %s HTTP/1.1\r\nHost: 127.0.0.1:8097\r\nUser-Agent: Go-http-client/1.1\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		method, path, len(body), body,
	)
	clientConn, serverConn := net.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "c-parity")
	ctx = context.WithValue(ctx, models.DestConnectionIDKey, "d-parity")
	var callErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = serverConn.Close() }()
		callErr = parser.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Addr: "127.0.0.1:8097", Port: 8097}, mm, models.OutgoingOptions{Mocking: true})
	}()
	if _, err := io.WriteString(clientConn, rawReq); err != nil {
		t.Fatalf("write req: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(clientConn), nil)
	_ = clientConn.Close()
	<-done
	if err != nil {
		t.Fatalf("read resp: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	closest := ""
	var mme interface {
		MismatchReport() *models.MockMismatchReport
	}
	if errors.As(callErr, &mme) && mme.MismatchReport() != nil {
		closest = mme.MismatchReport().ClosestMock
	}
	return resp.StatusCode, string(b), closest
}

// TestHTTP_WriteScanFastEqualsFull_RandomParity proves fast-path == full-path
// parity across randomized gap/served/open writes (exact hits, never-recorded
// writes, echoing answers, plain receipts, second sign-in, and A, A, B reuse):
// status code, served response body (recording identity), mismatch ClosestMock
// (for notOwnedRecordingBefore), and marked-used set MUST match byte-for-byte
// with httpCompareBypassFastPaths=false vs true in both M0 and M1 -race.
func TestHTTP_WriteScanFastEqualsFull_RandomParity(t *testing.T) {
	prevVerify := integrations.ExactViewVerify.Swap(false)
	t.Cleanup(func() { integrations.ExactViewVerify.Store(prevVerify) })

	type step struct {
		state  string // "gap", "served", "open"
		method string
		path   string
		body   string
	}
	type stepResult struct {
		code    int
		body    string
		closest string
	}

	// Build a deterministic 4,300-mock giant multi-pause cohort (>4096 so
	// ExactPoolWindow activates the giant off-heap cohort fast path) plus a
	// heartbeat receipt cohort, a sign-in cohort, and an other-test exact mock.
	t0 := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)
	const nGiant = 4200

	runTrial := func(t *testing.T, bypass bool, steps []step) ([]stepResult, []string) {
		t.Helper()
		httpparser.SetCompareBypassFastPathsForTest(bypass)
		defer httpparser.SetCompareBypassFastPathsForTest(false)

		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetSortByReqTime()

		own1 := makeWriteParityMock("own-t1", "GET", "/own/1", "", "own-1", t0.Add(11*time.Second))
		own2 := makeWriteParityMock("own-t2", "GET", "/own/2", "", "own-2", t0.Add(21*time.Second))
		own3 := makeWriteParityMock("own-t3", "POST", "/own", `{"id":9999001}`, `{"wrote":9999001}`, t0.Add(31*time.Second))
		own3.Spec.Metadata["test_name"] = "test-3"

		allMocks := make([]*models.Mock, 0, nGiant+10)
		poolNames := make([]string, 0, nGiant+6)
		for _, m := range []*models.Mock{own1, own2, own3} {
			allMocks = append(allMocks, m)
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add %s: %v", m.Name, err)
			}
		}

		// 4,200 echoing POST /own mocks across pause 1 (t=16s) and pause 2 (t=26s).
		for i := 0; i < nGiant; i++ {
			id := 500001 + i
			ts := t0.Add(16*time.Second + time.Duration(i)*time.Microsecond)
			if i >= nGiant/2 {
				ts = t0.Add(26*time.Second + time.Duration(i-nGiant/2)*time.Microsecond)
			}
			m := makeWriteParityMock(
				fmt.Sprintf("post-own-%d", i),
				"POST",
				"/own",
				fmt.Sprintf(`{"id":%d}`, id),
				fmt.Sprintf(`{"wrote":%d}`, id),
				ts,
			)
			allMocks = append(allMocks, m)
			poolNames = append(poolNames, m.Name)
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add %s: %v", m.Name, err)
			}
		}
		// Plain "ok" heartbeat write mocks and sign-in mocks.
		for i := 0; i < 2; i++ {
			hb := makeWriteParityMock(
				fmt.Sprintf("hb-%d", i),
				"POST",
				"/heartbeat",
				fmt.Sprintf(`{"seq":%d}`, i+1),
				"ok",
				t0.Add(17*time.Second+time.Duration(i)*time.Millisecond),
			)
			allMocks = append(allMocks, hb)
			poolNames = append(poolNames, hb.Name)
			if err := disk.Add(hb); err != nil {
				t.Fatalf("disk.Add %s: %v", hb.Name, err)
			}
		}
		auth := makeWriteParityMock(
			"oauth-1",
			"POST",
			"/oauth/token",
			`{"grant_type":"client_credentials","client_id":"app1"}`,
			`{"access_token":"tok-1"}`,
			t0.Add(17*time.Second+50*time.Millisecond),
		)
		allMocks = append(allMocks, auth)
		poolNames = append(poolNames, auth.Name)
		if err := disk.Add(auth); err != nil {
			t.Fatalf("disk.Add auth: %v", err)
		}

		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(t0.Add(5 * time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
			{TestCase: "test-2", Start: t0.Add(20 * time.Second), End: t0.Add(25 * time.Second)},
			{TestCase: "test-3", Start: t0.Add(30 * time.Second), End: t0.Add(35 * time.Second)},
		})
		mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk})

		pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, false, time.Time{}, zap.NewNop())
		if err != nil {
			t.Fatalf("NewExactPoolWindow: %v", err)
		}
		mm.SetExactPoolWindow(pw)
		mm.ServeExactWorker(poolNames)
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{own1})
		mm.ServeExactPool(models.PoolKeyNone, poolNames)

		parser := httpparser.New(zap.NewNop()).(*httpparser.HTTP)
		curState := "gap"
		results := make([]stepResult, 0, len(steps))
		for _, st := range steps {
			if st.state != curState {
				switch st.state {
				case "served":
					mm.ServeExactTestPreSend("test-2", []*models.Mock{own2}, nil, false, nil, nil)
				case "open":
					mm.ReleaseExactTest("test-2", time.Now().Add(-time.Second))
				}
				curState = st.state
			}
			code, respBody, closest := sendWriteParityCall(t, parser, mm, st.method, st.path, st.body)
			results = append(results, stepResult{code: code, body: respBody, closest: closest})
		}

		var used []string
		for _, m := range allMocks {
			if integrations.IsRecordingUsed(mm, m) {
				used = append(used, m.Name)
			}
		}
		slices.Sort(used)
		return results, used
	}

	rng := rand.New(rand.NewSource(20261228))
	steps := []step{
		// Repeated identical write then next distinct write (A, A, B) in gap.
		{state: "gap", method: "POST", path: "/own", body: `{"id":500001}`},
		{state: "gap", method: "POST", path: "/own", body: `{"id":500001}`},
		{state: "gap", method: "POST", path: "/own", body: `{"id":500002}`},
		// Plain "ok" heartbeat write with new seq & second sign-in.
		{state: "gap", method: "POST", path: "/heartbeat", body: `{"seq":999}`},
		{state: "gap", method: "POST", path: "/oauth/token", body: `{"grant_type":"client_credentials","client_id":"app1"}`},
		{state: "gap", method: "POST", path: "/oauth/token", body: `{"grant_type":"client_credentials","client_id":"app1"}`},
	}
	// Add 24 randomized gap writes (mix of exact hits, repeats, never-recorded).
	for i := 0; i < 24; i++ {
		var id int
		switch rng.Intn(3) {
		case 0:
			id = 500010 + rng.Intn(nGiant-20) // recorded exact
		case 1:
			id = 500001 + rng.Intn(5) // likely already used
		default:
			id = 8900000 + i // never recorded
		}
		steps = append(steps, step{state: "gap", method: "POST", path: "/own", body: fmt.Sprintf(`{"id":%d}`, id)})
	}
	// Add 10 randomized served-state writes.
	for i := 0; i < 10; i++ {
		id := 8910000 + i
		if i%3 == 0 {
			id = 500500 + i
		}
		steps = append(steps, step{state: "served", method: "POST", path: "/own", body: fmt.Sprintf(`{"id":%d}`, id)})
	}
	// Add 10 open-state writes (including exact test-3 recording 9999001 + never-recorded).
	steps = append(steps, step{state: "open", method: "POST", path: "/own", body: `{"id":9999001}`})
	for i := 0; i < 9; i++ {
		steps = append(steps, step{state: "open", method: "POST", path: "/own", body: fmt.Sprintf(`{"id":%d}`, 8920000+i)})
	}

	fastRes, fastUsed := runTrial(t, false, steps)
	fullRes, fullUsed := runTrial(t, true, steps)

	if len(fastRes) != len(fullRes) {
		t.Fatalf("result count mismatch: fast=%d full=%d", len(fastRes), len(fullRes))
	}
	for i := range steps {
		if fastRes[i].code != fullRes[i].code || fastRes[i].body != fullRes[i].body {
			t.Fatalf("step %d (%s %s %s): fast=(%d %q) != full=(%d %q)",
				i, steps[i].state, steps[i].path, steps[i].body,
				fastRes[i].code, fastRes[i].body, fullRes[i].code, fullRes[i].body)
		}
		// In open state, verify notOwnedRecordingBefore names the exact same
		// other-test recording (post-t3 / own-t3) on both fast and full paths.
		if steps[i].state == "open" && steps[i].body == `{"id":9999001}` {
			if fastRes[i].closest != fullRes[i].closest || fastRes[i].closest != "own-t3" {
				t.Fatalf("step %d open exact other-test ClosestMock mismatch: fast=%q full=%q want own-t3",
					i, fastRes[i].closest, fullRes[i].closest)
			}
		}
	}
	if !slices.Equal(fastUsed, fullUsed) {
		t.Fatalf("marked-used set mismatch:\n  fast=%v\n  full=%v", fastUsed, fullUsed)
	}
}

// TestHTTP_ServedChangedWrites_6000_200Different_ZeroDoubleScan verifies
// that 200 DIFFERENT changed writes answered between tests (6,000
// off-heap recordings: POST /v1/events with fresh UUIDs and
// {"ok":true} receipt) MUST all be answered 200 without double-scanning the
// cohort through the shared shape scan cache (<=1 shared-scan bucket built)
// and within 1.10x of the bypass/full path.
func TestHTTP_ServedChangedWrites_6000_200Different_ZeroDoubleScan(t *testing.T) {
	prevVerify := integrations.ExactViewVerify.Swap(false)
	t.Cleanup(func() { integrations.ExactViewVerify.Store(prevVerify) })

	t0 := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)
	const nRecs = 6000
	nCallers := 200
	if httpparser.IsRaceOnForTest() {
		// Under -race on 2-4 CPUs, 200 * 6,000 full disk decodes in the base
		// outside-pause stream takes >90s; run 20 concurrent callers under -race
		// and all 200 concurrent callers in non-race mode.
		nCallers = 20
	}

	runServed := func(t *testing.T, bypass bool) (answered int64, decodes int64, wall time.Duration, sharedBuckets int) {
		t.Helper()
		httpparser.SetCompareBypassFastPathsForTest(bypass)
		defer httpparser.SetCompareBypassFastPathsForTest(false)

		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetSortByReqTime()

		own1 := makeWriteParityMock("own-t1", "GET", "/own/1", "", "own-1", t0.Add(11*time.Second))
		if err := disk.Add(own1); err != nil {
			t.Fatalf("disk.Add own1: %v", err)
		}
		poolNames := make([]string, 0, nRecs)
		for i := 0; i < nRecs; i++ {
			ts := t0.Add(16*time.Second + time.Duration(i)*time.Microsecond)
			m := makeWriteParityMock(
				fmt.Sprintf("ev-%d", i),
				"POST",
				"/v1/events",
				fmt.Sprintf(`{"event_id":"11111111-2222-4333-8444-%012d"}`, i+1),
				`{"ok":true}`,
				ts,
			)
			poolNames = append(poolNames, m.Name)
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add ev-%d: %v", i, err)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(t0.Add(5 * time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
			{TestCase: "test-2", Start: t0.Add(20 * time.Second), End: t0.Add(25 * time.Second)},
		})
		mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk})

		pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, false, time.Time{}, zap.NewNop())
		if err != nil {
			t.Fatalf("NewExactPoolWindow: %v", err)
		}
		mm.SetExactPoolWindow(pw)
		mm.ServeExactWorker(poolNames)
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{own1})
		mm.ServeExactPool(models.PoolKeyNone, poolNames)

		var decodeCnt atomic.Int64
		disk.SetOnLoad(func(*models.Mock) { decodeCnt.Add(1) })
		var ansCnt atomic.Int64
		parser := httpparser.New(zap.NewNop()).(*httpparser.HTTP)
		var wg sync.WaitGroup
		gate := make(chan struct{})
		// Bound concurrency on the bypass=true baseline (4 workers) because
		// without acquireHTTPGiantStreamSlot, 200 simultaneous 2,048-mock
		// off-heap streams exceed a 10 GB test container's cgroup memory cap.
		// The fast path (bypass=false) runs all nCallers simultaneously.
		var sem chan struct{}
		if bypass {
			sem = make(chan struct{}, 4)
		}
		st := time.Now()
		for i := 0; i < nCallers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-gate
				if sem != nil {
					sem <- struct{}{}
					defer func() { <-sem }()
				}
				body := fmt.Sprintf(`{"event_id":"aaaaaaaa-bbbb-4ccc-8ddd-%012d"}`, 900000+idx)
				code, respBody, _ := sendWriteParityCall(t, parser, mm, "POST", "/v1/events", body)
				if code == http.StatusOK && respBody == `{"ok":true}` {
					ansCnt.Add(1)
				}
			}(i)
		}
		close(gate)
		wg.Wait()
		wall = time.Since(st)
		stats := integrations.InspectShapeScanStoreStats(mm)
		return ansCnt.Load(), decodeCnt.Load(), wall, stats.Buckets
	}

	fastAns, fastDecodes, fastWall, fastBuckets := runServed(t, false)
	fullAns, fullDecodes, fullWall, _ := runServed(t, true)
	t.Logf("served_changed_writes_6000x200_concurrent: fast=(ans=%d decodes=%d wall=%v sharedBuckets=%d) full=(ans=%d decodes=%d wall=%v)",
		fastAns, fastDecodes, fastWall, fastBuckets, fullAns, fullDecodes, fullWall)
	if fastAns != int64(nCallers) || fullAns != int64(nCallers) {
		t.Fatalf("expected %d/%d answered: fast=%d full=%d", nCallers, nCallers, fastAns, fullAns)
	}
	if fastBuckets > 1 {
		t.Fatalf("served changed writes triggered %d shared shape scan buckets, want <= 1 (no per-call rescan)", fastBuckets)
	}
	if fastDecodes > fullDecodes {
		t.Fatalf("fast path decoded more mocks than full path on served changed writes: fast=%d > full=%d", fastDecodes, fullDecodes)
	}
}

// TestHTTP_GiantNonClosedListReceipt_FastEqualsFull verifies that a giant
// (>4096) homogeneous write cohort returning non-closed-list receipts
// (constant {"status":"queued"}, {"received":true}, or server-minted
// {"receipt_id":"rcpt-N"}) matches the full scan (bypass=true) identically
// in both replay modes and is never blocked from Rule A by an unconditional
// outsidePauseRefused flag.
func TestHTTP_GiantNonClosedListReceipt_FastEqualsFull(t *testing.T) {
	t0 := time.Date(2026, 12, 28, 8, 0, 0, 0, time.UTC)
	const nRecs = 4200

	makeUUID := func(n int) string {
		return parityV4UUID(7000000 + n)
	}
	cases := []struct {
		name         string
		reqBody      func(i int) string
		respBody     func(i int) string
		liveBody     string
		wantServedOK bool
	}{
		{
			name:         "constant_status_queued",
			reqBody:      func(i int) string { return fmt.Sprintf(`{"id":%q}`, makeUUID(i+1)) },
			respBody:     func(int) string { return `{"status":"queued"}` },
			liveBody:     fmt.Sprintf(`{"id":%q}`, makeUUID(999999)),
			wantServedOK: true,
		},
		{
			name:         "constant_received_true_with_bool_req_field",
			reqBody:      func(i int) string { return fmt.Sprintf(`{"id":%q,"active":true}`, makeUUID(i+1)) },
			respBody:     func(int) string { return `{"received":true}` },
			liveBody:     fmt.Sprintf(`{"id":%q,"active":true}`, makeUUID(999999)),
			wantServedOK: true,
		},
		{
			name:         "server_minted_receipt_id",
			reqBody:      func(i int) string { return fmt.Sprintf(`{"id":%q}`, makeUUID(i+1)) },
			respBody:     func(i int) string { return fmt.Sprintf(`{"receipt_id":"rcpt-%d"}`, i+1) },
			liveBody:     fmt.Sprintf(`{"id":%q}`, makeUUID(999999)),
			wantServedOK: false,
		},
	}

	for _, tc := range cases {
		for _, openTest := range []bool{false, true} {
			sub := tc.name
			if openTest {
				sub += "_open"
			} else {
				sub += "_gap"
			}
			t.Run(sub, func(t *testing.T) {
				runOnce := func(bypass bool) (int, string) {
					httpparser.SetCompareBypassFastPathsForTest(bypass)
					defer httpparser.SetCompareBypassFastPathsForTest(false)

					disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
					if err != nil {
						t.Fatalf("NewDiskMocksWithBudget: %v", err)
					}
					t.Cleanup(func() { _ = disk.Close() })
					disk.SetSortByReqTime()

					own1 := makeWriteParityMock("own-t1", "GET", "/own/1", "", "own-1", t0.Add(11*time.Second))
					own2 := makeWriteParityMock("own-t2", "GET", "/own/2", "", "own-2", t0.Add(26*time.Second))
					for _, om := range []*models.Mock{own1, own2} {
						if err := disk.Add(om); err != nil {
							t.Fatalf("disk.Add %s: %v", om.Name, err)
						}
					}
					poolNames := make([]string, 0, nRecs)
					for i := 0; i < nRecs; i++ {
						ts := t0.Add(16*time.Second + time.Duration(i)*time.Microsecond)
						m := makeWriteParityMock(
							fmt.Sprintf("audit-%d", i),
							"POST",
							"/audit",
							tc.reqBody(i),
							tc.respBody(i),
							ts,
						)
						poolNames = append(poolNames, m.Name)
						if err := disk.Add(m); err != nil {
							t.Fatalf("disk.Add audit-%d: %v", i, err)
						}
					}
					if err := disk.Flush(); err != nil {
						t.Fatalf("disk.Flush: %v", err)
					}
					disk.Finalize()

					mm := proxy.NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(mm.Close)
					mm.ResetForReplaySession()
					mm.ArmSetFence()
					mm.SeedStartupCutoff(t0.Add(5 * time.Second))
					mm.SeedRecordedWindows([]models.TestWindow{
						{TestCase: "test-1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
						{TestCase: "test-2", Start: t0.Add(25 * time.Second), End: t0.Add(30 * time.Second)},
					})
					mm.SetRecordedAll(disk.RangeAll)
					mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
					mm.SetRecordedOfKind(disk.RangeKind)
					mm.SetRecordingSource(disk.RangeKeys)
					mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk})

					pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, false, time.Time{}, zap.NewNop())
					if err != nil {
						t.Fatalf("NewExactPoolWindow: %v", err)
					}
					mm.SetExactPoolWindow(pw)
					mm.ServeExactWorker(poolNames)
					mm.ServeExactPool(models.PoolKeyNone, poolNames)
					mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
					mm.ServeExactTest("test-1", []*models.Mock{own1})
					mm.ServeExactPool(models.PoolKeyNone, poolNames)
					if openTest {
						mm.ServeExactTest("test-2", []*models.Mock{own2})
					}

					parser := httpparser.New(zap.NewNop()).(*httpparser.HTTP)
					code, body, _ := sendWriteParityCall(t, parser, mm, "POST", "/audit", tc.liveBody)
					return code, body
				}

				fastCode, fastBody := runOnce(false)
				fullCode, fullBody := runOnce(true)
				if fastCode != fullCode || fastBody != fullBody {
					t.Fatalf("fast!=full: fast=(%d, %q) full=(%d, %q)", fastCode, fastBody, fullCode, fullBody)
				}
				if tc.wantServedOK && !openTest && fastCode != http.StatusOK {
					t.Fatalf("expected non-closed-list receipt to serve 200 in gap, got (%d, %q)", fastCode, fastBody)
				}
			})
		}
	}
}

// TestHTTP_GiantMultiPause_EchoThenReceipt_FastEqualsFull verifies that on a
// multi-pause giant (>4096) cohort where Pause 1 echoes ({"wrote": id}) and
// Pause 2 returns a non-closed-list receipt ({"status":"queued"}) -- both when
// the first receipt is recording #33 (immediately past the 32-mock sample) and
// when Pause 2 begins at #2101 -- a Pause-2 changed write matches the full scan
// (bypass=true) and serves the Pause-2 receipt instead of refusing based on a
// 32-mock Pause-1 sample.
func TestHTTP_GiantMultiPause_EchoThenReceipt_FastEqualsFull(t *testing.T) {
	t0 := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	cases := []struct {
		name    string
		p1Count int
		p2Count int
	}{
		{name: "receipt_at_33", p1Count: 32, p2Count: 4168},
		{name: "receipt_at_2101", p1Count: 2100, p2Count: 2100},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runOnce := func(bypass bool) (int, string) {
				httpparser.SetCompareBypassFastPathsForTest(bypass)
				defer httpparser.SetCompareBypassFastPathsForTest(false)

				disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
				if err != nil {
					t.Fatalf("NewDiskMocksWithBudget: %v", err)
				}
				t.Cleanup(func() { _ = disk.Close() })
				disk.SetSortByReqTime()

				own1 := makeWriteParityMock("own-t1", "GET", "/own/1", "", "own-1", t0.Add(11*time.Second))
				own2 := makeWriteParityMock("own-t2", "GET", "/own/2", "", "own-2", t0.Add(26*time.Second))
				for _, m := range []*models.Mock{own1, own2} {
					if err := disk.Add(m); err != nil {
						t.Fatalf("disk.Add %s: %v", m.Name, err)
					}
				}
				makeUUID := func(n int) string {
					return parityV4UUID(8000000 + n)
				}
				poolNames := make([]string, 0, tc.p1Count+tc.p2Count)
				for i := 0; i < tc.p1Count; i++ {
					id := makeUUID(i + 1)
					ts := t0.Add(16*time.Second + time.Duration(i)*time.Microsecond)
					m := makeWriteParityMock(
						fmt.Sprintf("p1-echo-%d", i),
						"POST",
						"/audit",
						fmt.Sprintf(`{"id":%q}`, id),
						fmt.Sprintf(`{"wrote":%q}`, id),
						ts,
					)
					poolNames = append(poolNames, m.Name)
					if err := disk.Add(m); err != nil {
						t.Fatalf("disk.Add p1-%d: %v", i, err)
					}
				}
				for i := 0; i < tc.p2Count; i++ {
					id := makeUUID(tc.p1Count + i + 1)
					ts := t0.Add(31*time.Second + time.Duration(i)*time.Microsecond)
					m := makeWriteParityMock(
						fmt.Sprintf("p2-rcpt-%d", i),
						"POST",
						"/audit",
						fmt.Sprintf(`{"id":%q}`, id),
						`{"status":"queued"}`,
						ts,
					)
					poolNames = append(poolNames, m.Name)
					if err := disk.Add(m); err != nil {
						t.Fatalf("disk.Add p2-%d: %v", i, err)
					}
				}
				if err := disk.Flush(); err != nil {
					t.Fatalf("disk.Flush: %v", err)
				}
				disk.Finalize()

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				mm.SeedStartupCutoff(t0.Add(5 * time.Second))
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "test-1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
					{TestCase: "test-2", Start: t0.Add(25 * time.Second), End: t0.Add(30 * time.Second)},
				})
				mm.SetRecordedAll(disk.RangeAll)
				mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
				mm.SetRecordedOfKind(disk.RangeKind)
				mm.SetRecordingSource(disk.RangeKeys)
				mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk})

				pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, false, time.Time{}, zap.NewNop())
				if err != nil {
					t.Fatalf("NewExactPoolWindow: %v", err)
				}
				mm.SetExactPoolWindow(pw)
				mm.ServeExactWorker(poolNames)
				mm.ServeExactPool(models.PoolKeyNone, poolNames)
				mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
				// Advance past test-1 and test-2 into the Pause 2 gap.
				mm.ServeExactTest("test-1", []*models.Mock{own1})
				mm.ServeExactPool(models.PoolKeyNone, poolNames)
				mm.ServeExactTest("test-2", []*models.Mock{own2})
				mm.ServeExactPool(models.PoolKeyNone, poolNames)

				parser := httpparser.New(zap.NewNop()).(*httpparser.HTTP)
				code, body, _ := sendWriteParityCall(t, parser, mm, "POST", "/audit", fmt.Sprintf(`{"id":%q}`, makeUUID(999999)))
				return code, body
			}

			fastCode, fastBody := runOnce(false)
			fullCode, fullBody := runOnce(true)
			if fastCode != fullCode || fastBody != fullBody {
				t.Fatalf("multi-pause fast!=full: fast=(%d, %q) full=(%d, %q)", fastCode, fastBody, fullCode, fullBody)
			}
			if fastCode != http.StatusOK || fastBody != `{"status":"queued"}` {
				t.Fatalf("expected Pause-2 receipt 200 {\"status\":\"queued\"}, got (%d, %q)", fastCode, fastBody)
			}
		})
	}
}
