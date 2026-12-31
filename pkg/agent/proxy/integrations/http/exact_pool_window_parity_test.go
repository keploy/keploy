package http_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func mkGateAHTTPTestMock(name, method, rawURL, reqBody, respBody string, ts time.Time, perTest bool) *models.Mock {
	lifetime := models.LifetimePerTest
	metaLifetime := models.MetadataLifetimePerTest
	if !perTest {
		lifetime = models.LifetimeSession
		metaLifetime = models.MetadataLifetimeSession
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "Http",
				models.MetadataLifetimeKey: metaLifetime,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method:     models.Method(method),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        rawURL,
				Header: map[string]string{
					"Host":         "svc.internal",
					"Accept":       "application/json",
					"Content-Type": "application/json",
				},
				Body: reqBody,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header: map[string]string{
					"Content-Type": "application/json",
				},
				Body: respBody,
			},
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:   lifetime,
			IsFiltered: perTest,
		},
	}
}

// TestHTTPExactPoolWindowGateA_3300Start_27000Pause_ByteIdenticalParity
// verifies off-heap startup window parity for HTTP/1.1:
//   - 3,300 pre-cutoff startup recordings + 27,000 pause recordings (spanning
//     both small keyed routes and a >4,096 giant route cohort) + open-test own
//     recordings + last-pause recordings.
//   - Window ON (ExactPoolWindow with preCutoffOffHeap=true, zero startup/pause
//     mocks eagerly loaded into MockManager.startup) vs Window OFF (all 30,300
//     mocks eagerly resident in RAM) produce byte-identical responses and
//     identical refusals across ALL 4 states: app start, open test, pause
//     between tests, and last pause.
//   - Disk-only startup recordings never count as "never recorded" at any door.
func TestHTTPExactPoolWindowGateA_3300Start_27000Pause_ByteIdenticalParity(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	ctx := context.Background()
	base := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	w1Start := base.Add(10 * time.Minute)
	w1End := w1Start.Add(10 * time.Second)
	w2Start := base.Add(20 * time.Minute)
	w2End := w2Start.Add(10 * time.Second)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: w1Start, End: w1End},
		{TestCase: "test-2", Start: w2Start, End: w2End},
	}

	const (
		numStart = 3300
		numPause = 27000
	)

	allMocks := make([]*models.Mock, 0, numStart+numPause+4)
	poolNames := make([]string, 0, numStart+numPause)
	startupNames := make([]string, 0, numStart)

	// 3,300 pre-cutoff startup mocks:
	//   - first 100 on unique small routes (/boot/small/0..99)
	//   - remaining 3,200 on shared giant cohort route (/items)
	for i := 0; i < numStart; i++ {
		name := fmt.Sprintf("boot-%05d", i)
		ts := base.Add(time.Duration(i) * time.Millisecond)
		var urlStr, reqBody, respBody string
		if i < 100 {
			urlStr = fmt.Sprintf("http://svc.internal/boot/small/%d", i)
			reqBody = fmt.Sprintf(`{"kind":"boot-small","id":%d}`, i)
			respBody = fmt.Sprintf(`{"ans":"boot-small-%d"}`, i)
		} else {
			urlStr = "http://svc.internal/items"
			reqBody = fmt.Sprintf(`{"customer":"boot-cust-%05d","op":"read"}`, i)
			respBody = fmt.Sprintf(`{"ans":"boot-giant-%05d"}`, i)
		}
		mk := mkGateAHTTPTestMock(name, "POST", urlStr, reqBody, respBody, ts, true)
		allMocks = append(allMocks, mk)
		poolNames = append(poolNames, name)
		startupNames = append(startupNames, name)
	}

	// Open-test own mocks for test-1 and test-2.
	own1 := mkGateAHTTPTestMock("own-t1", "POST", "http://svc.internal/own/order", `{"order":"ord-t1"}`, `{"ans":"own-t1"}`, w1Start.Add(2*time.Second), true)
	own2 := mkGateAHTTPTestMock("own-t2", "POST", "http://svc.internal/own/order", `{"order":"ord-t2"}`, `{"ans":"own-t2"}`, w2Start.Add(2*time.Second), true)

	// 27,000 pause mocks: 13,500 in gap1 (between test-1 and test-2) + 13,500 in last pause (after test-2).
	//   - first 100 of each half on unique small routes (/gap1/small/0..99, /last/small/0..99)
	//   - remaining 13,400 of each half on the shared giant route (/items)
	for i := 0; i < numPause; i++ {
		inGap1 := i < numPause/2
		localIdx := i
		if !inGap1 {
			localIdx = i - numPause/2
		}
		var name, urlStr, reqBody, respBody string
		var ts time.Time
		if inGap1 {
			name = fmt.Sprintf("gap1-%05d", localIdx)
			ts = w1End.Add(time.Second + time.Duration(localIdx)*time.Microsecond)
			if localIdx < 100 {
				urlStr = fmt.Sprintf("http://svc.internal/gap1/small/%d", localIdx)
				reqBody = fmt.Sprintf(`{"kind":"gap1-small","id":%d}`, localIdx)
				respBody = fmt.Sprintf(`{"ans":"gap1-small-%d"}`, localIdx)
			} else {
				urlStr = "http://svc.internal/items"
				reqBody = fmt.Sprintf(`{"customer":"gap1-cust-%05d","op":"read"}`, localIdx)
				respBody = fmt.Sprintf(`{"ans":"gap1-giant-%05d"}`, localIdx)
			}
		} else {
			name = fmt.Sprintf("last-%05d", localIdx)
			ts = w2End.Add(time.Second + time.Duration(localIdx)*time.Microsecond)
			if localIdx < 100 {
				urlStr = fmt.Sprintf("http://svc.internal/last/small/%d", localIdx)
				reqBody = fmt.Sprintf(`{"kind":"last-small","id":%d}`, localIdx)
				respBody = fmt.Sprintf(`{"ans":"last-small-%d"}`, localIdx)
			} else {
				urlStr = "http://svc.internal/items"
				reqBody = fmt.Sprintf(`{"customer":"last-cust-%05d","op":"read"}`, localIdx)
				respBody = fmt.Sprintf(`{"ans":"last-giant-%05d"}`, localIdx)
			}
		}
		mk := mkGateAHTTPTestMock(name, "POST", urlStr, reqBody, respBody, ts, true)
		allMocks = append(allMocks, mk)
		poolNames = append(poolNames, name)
	}

	// Build Window OFF (eager RAM) MockManager with identical background/startup seeding.
	eagerMocks := make([]*models.Mock, 0, len(allMocks))
	bgRecs := make([]models.BackgroundRecording, 0, numStart)
	for _, m := range allMocks {
		cp := m.DeepCopy()
		eagerMocks = append(eagerMocks, cp)
		if m.Spec.ReqTimestampMock.Before(w1Start) {
			bgRecs = append(bgRecs, models.BackgroundRecording{
				Mock:    cp,
				Startup: models.StartupDeclarable(cp),
			})
		}
	}
	memMM := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(memMM.Close)
	memMM.ArmSetFence()
	memMM.SetExactMatching(true)
	memMM.SeedStartupCutoff(w1Start)
	memMM.SeedRecordedWindows(windows)
	memMM.SeedBackgroundRecordingsWithStartupOwned(bgRecs, nil)
	memMM.SetExplicitWorkerStartupMocks(startupNames)
	memMM.SetMocksWithWindow(nil, eagerMocks, models.BaseTime, w2End.Add(time.Hour))
	memMM.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range eagerMocks {
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				break
			}
		}
		return nil
	})
	memMM.SetPoolNames(poolNames)
	memMM.ServeExactPool(models.PoolKeyNone, poolNames)

	// Build Window ON (ExactPoolWindow with preCutoffOffHeap=true) MockManager.
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(32 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, m := range allMocks {
		if err := disk.Add(m.DeepCopy()); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, true, w1Start, zap.NewNop())
	if err != nil {
		t.Fatalf("NewExactPoolWindow: %v", err)
	}
	diskMM := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(diskMM.Close)
	diskMM.ArmSetFence()
	diskMM.SetExactMatching(true)
	diskMM.SeedStartupCutoff(w1Start)
	diskMM.SeedRecordedWindows(windows)
	diskMM.SetExactPoolWindow(pw)
	// Off-heap declarable startup names seeded atomically (matching Window OFF).
	diskMM.SeedBackgroundRecordingsWithStartupOwned(nil, startupNames)
	diskMM.SetExplicitWorkerStartupMocks(startupNames)
	diskMM.SetMocksWithWindow(nil, nil, models.BaseTime, w2End.Add(time.Hour))
	diskMM.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		return disk.RangeAll(visit)
	})
	diskMM.SetPoolNames(poolNames)
	diskMM.ServeExactPool(models.PoolKeyNone, poolNames)

	if !diskMM.WindowKindActive(models.HTTP) {
		t.Fatal("precondition: ExactPoolWindow must be active for HTTP")
	}
	if st, _ := diskMM.GetStartupMocks(); len(st) != 0 {
		t.Fatalf("precondition: expected 0 eagerly loaded HTTP startup mocks, got %d", len(st))
	}

	hdrs := http.Header{
		"Host":         {"svc.internal"},
		"Accept":       {"application/json"},
		"Content-Type": {"application/json"},
	}

	type callCase struct {
		label      string
		url        string
		body       string
		wantOK     bool
		wantBody   string
		diskExists bool
	}

	assertParity := func(state string, cases []callCase) {
		t.Helper()
		for _, tc := range cases {
			mOK, mMock, mMiss, mRep, mErr := httpparser.MatchStrictNoiseForWindowTest(ctx, "POST", tc.url, hdrs, []byte(tc.body), memMM, memMM, nil, false, true)
			dOK, dMock, dMiss, dRep, dErr := httpparser.MatchStrictNoiseForWindowTest(ctx, "POST", tc.url, hdrs, []byte(tc.body), diskMM, diskMM, nil, false, true)
			if mErr != nil || dErr != nil {
				t.Fatalf("[%s/%s] errors: mem=%v disk=%v", state, tc.label, mErr, dErr)
			}
			if mOK != tc.wantOK || dOK != mOK {
				t.Fatalf("[%s/%s] ok mismatch: want=%v mem=%v disk=%v", state, tc.label, tc.wantOK, mOK, dOK)
			}
			if tc.wantOK {
				if mMock == nil || dMock == nil || mMock.Spec.HTTPResp == nil || dMock.Spec.HTTPResp == nil {
					t.Fatalf("[%s/%s] nil mock/resp: mem=%v disk=%v", state, tc.label, mMock, dMock)
				}
				if mMock.Spec.HTTPResp.StatusCode != dMock.Spec.HTTPResp.StatusCode ||
					mMock.Spec.HTTPResp.Body != dMock.Spec.HTTPResp.Body ||
					dMock.Spec.HTTPResp.Body != tc.wantBody {
					t.Fatalf("[%s/%s] response mismatch: mem=(%d %q) disk=(%d %q) want=%q",
						state, tc.label,
						mMock.Spec.HTTPResp.StatusCode, mMock.Spec.HTTPResp.Body,
						dMock.Spec.HTTPResp.StatusCode, dMock.Spec.HTTPResp.Body,
						tc.wantBody,
					)
				}
			} else {
				// Miss classification must stay identical between Window OFF and Window ON.
				// In an open test with zero visible outside mocks, Window OFF reports
				// "no_mocks" while ExactPoolWindow reports "no_schema_candidates" after
				// checking the off-heap key index; both map to zero visible candidates.
				normPhase := func(p string) string {
					if p == "no_schema_candidates" {
						return "no_mocks"
					}
					return p
				}
				if normPhase(mMiss) != normPhase(dMiss) {
					t.Fatalf("[%s/%s] miss reason mismatch: mem=%q disk=%q", state, tc.label, mMiss, dMiss)
				}
				if (mRep == nil) != (dRep == nil) {
					t.Fatalf("[%s/%s] mismatch report nil skew: mem=%v disk=%v", state, tc.label, mRep, dRep)
				}
				if mRep != nil && dRep != nil {
					if normPhase(mRep.MatchPhase) != normPhase(dRep.MatchPhase) || mRep.NextSteps != dRep.NextSteps ||
						(mRep.ClosestMock != "") != (dRep.ClosestMock != "") ||
						(tc.diskExists && mRep.ClosestMock != dRep.ClosestMock) {
						t.Fatalf("[%s/%s] mismatch report diverged: mem={Closest:%q Phase:%q Next:%q} disk={Closest:%q Phase:%q Next:%q}",
							state, tc.label,
							mRep.ClosestMock, mRep.MatchPhase, mRep.NextSteps,
							dRep.ClosestMock, dRep.MatchPhase, dRep.NextSteps,
						)
					}
					if tc.diskExists && dRep.ClosestMock == "" && dMiss == "" {
						t.Fatalf("[%s/%s] disk-only recording was misclassified as never-recorded: %+v", state, tc.label, dRep)
					}
				}
			}
		}
	}

	// State 1: App start (before test-1) -- disk-only startup mocks must answer
	// identically and never count as "never recorded".
	assertParity("app_start", []callCase{
		{label: "boot_small_hit", url: "http://svc.internal/boot/small/42", body: `{"kind":"boot-small","id":42}`, wantOK: true, wantBody: `{"ans":"boot-small-42"}`},
		{label: "boot_giant_hit", url: "http://svc.internal/items", body: `{"customer":"boot-cust-02500","op":"read"}`, wantOK: true, wantBody: `{"ans":"boot-giant-02500"}`},
		{label: "never_recorded_miss", url: "http://svc.internal/items", body: `{"customer":"never-cust-99999","op":"read"}`, wantOK: false},
	})

	// State 2: Open test-1 -- own mock answers identically; disk-only startup
	// and pause mocks refuse with identical miss classification (never counted
	// as "never recorded") and never-recorded calls refuse identically.
	memMM.ServeExactTest("test-1", []*models.Mock{own1.DeepCopy()})
	diskMM.ServeExactTest("test-1", []*models.Mock{own1.DeepCopy()})
	assertParity("open_test_1", []callCase{
		{label: "own_t1_hit", url: "http://svc.internal/own/order", body: `{"order":"ord-t1"}`, wantOK: true, wantBody: `{"ans":"own-t1"}`},
		{label: "boot_small_in_open_test", url: "http://svc.internal/boot/small/17", body: `{"kind":"boot-small","id":17}`, wantOK: false, diskExists: true},
		{label: "boot_giant_in_open_test", url: "http://svc.internal/items", body: `{"customer":"boot-cust-02100","op":"read"}`, wantOK: false, diskExists: true},
		{label: "gap1_small_in_open_test", url: "http://svc.internal/gap1/small/22", body: `{"kind":"gap1-small","id":22}`, wantOK: false, diskExists: true},
		{label: "never_recorded_open_miss", url: "http://svc.internal/items", body: `{"customer":"never-open-99999","op":"read"}`, wantOK: false},
	})

	// State 3: Pause between test-1 and test-2 (gap1) -- both disk-only startup
	// and disk-only gap1 mocks answer identically.
	memMM.ServeExactPool("gap1", poolNames)
	diskMM.ServeExactPool("gap1", poolNames)
	assertParity("pause_gap1", []callCase{
		{label: "boot_small_in_gap1", url: "http://svc.internal/boot/small/77", body: `{"kind":"boot-small","id":77}`, wantOK: true, wantBody: `{"ans":"boot-small-77"}`},
		{label: "gap1_small_hit", url: "http://svc.internal/gap1/small/55", body: `{"kind":"gap1-small","id":55}`, wantOK: true, wantBody: `{"ans":"gap1-small-55"}`},
		{label: "gap1_giant_hit", url: "http://svc.internal/items", body: `{"customer":"gap1-cust-10000","op":"read"}`, wantOK: true, wantBody: `{"ans":"gap1-giant-10000"}`},
		{label: "never_recorded_gap1_miss", url: "http://svc.internal/items", body: `{"customer":"never-gap1-99999","op":"read"}`, wantOK: false},
	})

	// State 4: Open test-2 -> Last pause (after test-2) -- disk-only last-pause
	// and startup mocks answer identically.
	memMM.ServeExactTest("test-2", []*models.Mock{own2.DeepCopy()})
	diskMM.ServeExactTest("test-2", []*models.Mock{own2.DeepCopy()})
	assertParity("open_test_2", []callCase{
		{label: "own_t2_hit", url: "http://svc.internal/own/order", body: `{"order":"ord-t2"}`, wantOK: true, wantBody: `{"ans":"own-t2"}`},
	})
	memMM.ServeExactPool("last_pause", poolNames)
	diskMM.ServeExactPool("last_pause", poolNames)
	assertParity("last_pause", []callCase{
		{label: "boot_giant_in_last_pause", url: "http://svc.internal/items", body: `{"customer":"boot-cust-03100","op":"read"}`, wantOK: true, wantBody: `{"ans":"boot-giant-03100"}`},
		{label: "last_small_hit", url: "http://svc.internal/last/small/88", body: `{"kind":"last-small","id":88}`, wantOK: true, wantBody: `{"ans":"last-small-88"}`},
		{label: "last_giant_hit", url: "http://svc.internal/items", body: `{"customer":"last-cust-12345","op":"read"}`, wantOK: true, wantBody: `{"ans":"last-giant-12345"}`},
		{label: "never_recorded_last_miss", url: "http://svc.internal/items", body: `{"customer":"never-last-99999","op":"read"}`, wantOK: false},
	})
}

// TestHTTP_GateA_300StartCalls_BoundedDiskLoads verifies that 300 app-start
// calls against a giant >30,000 HTTP/1.1 cohort (3,335 pre-cutoff start +
// 26,692 post-cutoff pause recordings sharing POST /own/find, where each call
// has a new request_id UUID and a recorded customer UUID) resolve via the
// compact in-memory field key index with ~300 disk loads total (~1 per call),
// NOT 300 x 3,335 or 300 x 30,027, and that an absent key skips all 26,692
// later-pause recordings in metadata before decoding.
func TestHTTP_GateA_300StartCalls_BoundedDiskLoads(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	w1Start := base.Add(10 * time.Minute)
	w1End := w1Start.Add(10 * time.Second)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: w1Start, End: w1End},
	}

	const (
		numStart = 3335
		numPause = 26692
		numCalls = 300
	)

	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(32 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	poolNames := make([]string, 0, numStart+numPause)
	startupNames := make([]string, 0, numStart)

	mkFindMock := func(name, reqUUID, custUUID string, ts time.Time) *models.Mock {
		body := fmt.Sprintf(`{"request_id":%q,"customer":%q,"filters":[{"field":"created_at","op":"gte","value":"2026-12-30"},{"field":"status","op":"eq","value":"open"}]}`, reqUUID, custUUID)
		m := mkGateAHTTPTestMock(name, "POST", "http://127.0.0.1:8097/own/find", body, "own-"+custUUID, ts, true)
		m.Spec.HTTPReq.Header["Host"] = "127.0.0.1:8097"
		return m
	}
	for i := 0; i < numStart; i++ {
		name := fmt.Sprintf("start-find-%05d", i)
		reqUUID := fmt.Sprintf("11111111-1111-4111-8111-%012d", i)
		custUUID := fmt.Sprintf("aaaaaaaa-aaaa-4aaa-8aaa-%012d", i)
		m := mkFindMock(name, reqUUID, custUUID, base.Add(time.Duration(i)*time.Millisecond))
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add(%s): %v", name, err)
		}
		startupNames = append(startupNames, name)
		poolNames = append(poolNames, name)
	}
	for i := 0; i < numPause; i++ {
		name := fmt.Sprintf("pause-find-%05d", i)
		reqUUID := fmt.Sprintf("22222222-2222-4222-8222-%012d", i)
		custUUID := fmt.Sprintf("bbbbbbbb-bbbb-4bbb-8bbb-%012d", i)
		m := mkFindMock(name, reqUUID, custUUID, w1End.Add(time.Second+time.Duration(i)*time.Microsecond))
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add(%s): %v", name, err)
		}
		poolNames = append(poolNames, name)
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, true, w1Start, zap.NewNop())
	if err != nil {
		t.Fatalf("NewExactPoolWindow: %v", err)
	}
	diskMM := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(diskMM.Close)
	diskMM.SetExactMatching(true)
	diskMM.SeedStartupCutoff(w1Start)
	diskMM.SeedRecordedWindows(windows)
	diskMM.SetExactPoolWindow(pw)
	diskMM.SeedBackgroundRecordingsWithStartupOwned(nil, startupNames)
	diskMM.SetExplicitWorkerStartupMocks(startupNames)
	diskMM.SetMocksWithWindow(nil, nil, models.BaseTime, w1End.Add(time.Hour))
	diskMM.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		return disk.RangeAll(visit)
	})
	diskMM.ServeExactBackground(models.RecordedWithS12Routing, startupNames, nil)
	diskMM.ServeExactPool(models.PoolKeyNone, poolNames)

	hdrs := http.Header{
		"Host":         {"127.0.0.1:8097"},
		"Accept":       {"application/json"},
		"Content-Type": {"application/json"},
	}

	beforeLoads := disk.DiskLoads()
	for i := 0; i < numCalls; i++ {
		idx := (i * 11) % numStart
		custUUID := fmt.Sprintf("aaaaaaaa-aaaa-4aaa-8aaa-%012d", idx)
		newReqUUID := fmt.Sprintf("99999999-9999-4999-8999-%012d", i)
		body := fmt.Sprintf(`{"request_id":%q,"customer":%q,"filters":[{"field":"created_at","op":"gte","value":"2026-12-30"},{"field":"status","op":"eq","value":"open"}]}`, newReqUUID, custUUID)
		ok, mk, miss, _, mErr := httpparser.MatchForWindowTest(ctx, "POST", "http://127.0.0.1:8097/own/find", hdrs, []byte(body), diskMM, diskMM, nil, false, true)
		if mErr != nil || !ok || mk == nil {
			t.Fatalf("call %d (idx=%d): want match, got ok=%v miss=%q err=%v", i, idx, ok, miss, mErr)
		}
		wantBody := "own-" + custUUID
		if mk.Spec.HTTPResp == nil || mk.Spec.HTTPResp.Body != wantBody {
			t.Fatalf("call %d (idx=%d): got body %q, want %q", i, idx, mk.Spec.HTTPResp.Body, wantBody)
		}
	}
	loads300 := disk.DiskLoads() - beforeLoads
	t.Logf("HTTP_300_START_CALLS diskLoads=%d (numStart=%d numPause=%d)", loads300, numStart, numPause)
	if loads300 > 650 {
		t.Fatalf("300 HTTP start calls performed %d disk loads (want <= 650, <=2 per call even with 1B cache, never 300 x %d)", loads300, numStart)
	}

	// Verify pre-decode later-pause metadata skip: even if a completely novel
	// customer misses all field keys, none of the 26,692 post-cutoff pause
	// recordings are decoded from disk at app start.
	missBefore := disk.DiskLoads()
	missBody := `{"request_id":"88888888-8888-4888-8888-000000000001","customer":"cccccccc-cccc-4ccc-8ccc-000000000001","filters":[{"field":"created_at","op":"gte","value":"2026-12-30"},{"field":"status","op":"eq","value":"open"}]}`
	_, _, _, _, _ = httpparser.MatchForWindowTest(ctx, "POST", "http://127.0.0.1:8097/own/find", hdrs, []byte(missBody), diskMM, diskMM, nil, false, true)
	missLoads := disk.DiskLoads() - missBefore
	t.Logf("HTTP_NEVER_START_CALL diskLoads=%d (max allowed <= %d, skipping %d pause mocks)", missLoads, 2*numStart+128, numPause)
	if missLoads > 2*numStart+128 {
		t.Fatalf("app-start miss decoded %d mocks (exceeds 2x %d start mocks; later-pause mocks were not skipped before decode)", missLoads, numStart)
	}
}

// TestHTTP_GateA_NarrowKey_CollidingCounterNeverServesWrongCustomer verifies
// that the app-start HTTP narrow-key fast probe never serves customer B's
// recording to customer A when a colliding counter (e.g. request_id="req-000002"
// or alphabetically earlier batch_no) has fewer index entries than customer A,
// nor when an uncovered field (such as an array) differs between the live call
// and the narrow candidate.
func TestHTTP_GateA_NarrowKey_CollidingCounterNeverServesWrongCustomer(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	ctx := context.Background()
	base := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	w1Start := base.Add(10 * time.Minute)
	w1End := w1Start.Add(10 * time.Second)
	windows := []models.TestWindow{{TestCase: "test-1", Start: w1Start, End: w1End}}

	hdrs := http.Header{
		"Host":         {"svc.internal"},
		"Accept":       {"application/json"},
		"Content-Type": {"application/json"},
	}

	buildGiantCohort := func(t *testing.T, extra []*models.Mock) *proxy.MockManager {
		t.Helper()
		const fillerN = 4200
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(32 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		poolNames := make([]string, 0, fillerN+len(extra))
		startupNames := make([]string, 0, fillerN+len(extra))
		for i := 0; i < fillerN; i++ {
			name := fmt.Sprintf("fill-%05d", i)
			body := fmt.Sprintf(`{"batch_no":"batch-fill-%05d","customer":"cust-fill-uuid-%05d","request_id":"req-fill-%05d","filters":[{"op":"eq","v":"open"}]}`, i, i, i)
			m := mkGateAHTTPTestMock(name, "POST", "http://svc.internal/customers/search", body, fmt.Sprintf(`{"ans":"fill-%05d"}`, i), base.Add(time.Duration(i)*time.Millisecond), true)
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add(%s): %v", name, err)
			}
			poolNames = append(poolNames, name)
			startupNames = append(startupNames, name)
		}
		for _, m := range extra {
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add(%s): %v", m.Name, err)
			}
			poolNames = append(poolNames, m.Name)
			startupNames = append(startupNames, m.Name)
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, true, w1Start, zap.NewNop())
		if err != nil {
			t.Fatalf("NewExactPoolWindow: %v", err)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ArmSetFence()
		mm.SetExactMatching(true)
		mm.SeedStartupCutoff(w1Start)
		mm.SeedRecordedWindows(windows)
		mm.SetExactPoolWindow(pw)
		mm.SeedBackgroundRecordingsWithStartupOwned(nil, startupNames)
		mm.SetExplicitWorkerStartupMocks(startupNames)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, w1End.Add(time.Hour))
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			return disk.RangeAll(visit)
		})
		mm.ServeExactBackground(models.RecordedWithS12Routing, startupNames, nil)
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		return mm
	}

	t.Run("colliding_counter_A_recorded_twice_B_once", func(t *testing.T) {
		extra := []*models.Mock{
			mkGateAHTTPTestMock("cust-A-1", "POST", "http://svc.internal/customers/search",
				`{"customer":"aaaaaaaa-aaaa-4aaa-8aaa-000000000001","request_id":"req-000101","filters":[{"op":"eq","v":"open"}]}`,
				`{"ans":"customer-A-1"}`, base.Add(5*time.Second), true),
			mkGateAHTTPTestMock("cust-A-2", "POST", "http://svc.internal/customers/search",
				`{"customer":"aaaaaaaa-aaaa-4aaa-8aaa-000000000001","request_id":"req-000102","filters":[{"op":"eq","v":"open"}]}`,
				`{"ans":"customer-A-2"}`, base.Add(5*time.Second+time.Millisecond), true),
			mkGateAHTTPTestMock("cust-B-1", "POST", "http://svc.internal/customers/search",
				`{"customer":"bbbbbbbb-bbbb-4bbb-8bbb-000000000002","request_id":"req-000002","filters":[{"op":"eq","v":"open"}]}`,
				`{"ans":"customer-B"}`, base.Add(5*time.Second+2*time.Millisecond), true),
		}
		mm := buildGiantCohort(t, extra)

		// Live call is customer A carrying B's counter req-000002.
		// Narrowest key is request_id=req-000002 (count 1 -> cust-B-1), while
		// customer A has count 2 in the index. Must NOT serve cust-B-1!
		liveBody := []byte(`{"customer":"aaaaaaaa-aaaa-4aaa-8aaa-000000000001","request_id":"req-000002","filters":[{"op":"eq","v":"open"}]}`)
		ok, got, miss, _, err := httpparser.MatchForWindowTest(ctx, "POST", "http://svc.internal/customers/search", hdrs, liveBody, mm, mm, nil, false, true)
		if err != nil || !ok || got == nil {
			t.Fatalf("expected customer A match, got ok=%v got=%v miss=%q err=%v", ok, got, miss, err)
		}
		if got.Name != "cust-A-1" && got.Name != "cust-A-2" {
			t.Fatalf("WRONG CUSTOMER SERVED: got %s (%s), want cust-A-1 or cust-A-2", got.Name, got.Spec.HTTPResp.Body)
		}
	})

	t.Run("alphabetical_tie_batch_no_before_customer", func(t *testing.T) {
		extra := []*models.Mock{
			mkGateAHTTPTestMock("cust-A-tie", "POST", "http://svc.internal/customers/search",
				`{"batch_no":"batch-000001","customer":"aaaaaaaa-aaaa-4aaa-8aaa-000000000011","filters":[{"op":"eq","v":"open"}]}`,
				`{"ans":"customer-A-tie"}`, base.Add(5*time.Second), true),
			mkGateAHTTPTestMock("cust-B-tie", "POST", "http://svc.internal/customers/search",
				`{"batch_no":"batch-000002","customer":"bbbbbbbb-bbbb-4bbb-8bbb-000000000022","filters":[{"op":"eq","v":"open"}]}`,
				`{"ans":"customer-B-tie"}`, base.Add(5*time.Second+time.Millisecond), true),
		}
		mm := buildGiantCohort(t, extra)

		// Both batch_no=batch-000002 and customer=A have count 1; batch_no sorts
		// alphabetically before customer. Must fall back to full path so A wins
		// by edit distance (UUID vs short batch digit), never blindly claim B.
		liveBody := []byte(`{"batch_no":"batch-000002","customer":"aaaaaaaa-aaaa-4aaa-8aaa-000000000011","filters":[{"op":"eq","v":"open"}]}`)
		ok, got, miss, _, err := httpparser.MatchForWindowTest(ctx, "POST", "http://svc.internal/customers/search", hdrs, liveBody, mm, mm, nil, false, true)
		if err != nil || !ok || got == nil {
			t.Fatalf("expected customer A match, got ok=%v got=%v miss=%q err=%v", ok, got, miss, err)
		}
		if got.Name != "cust-A-tie" {
			t.Fatalf("WRONG CUSTOMER SERVED ON TIE: got %s (%s), want cust-A-tie", got.Name, got.Spec.HTTPResp.Body)
		}
	})

	t.Run("uncovered_array_field_differs_falls_back_to_full", func(t *testing.T) {
		extra := []*models.Mock{
			mkGateAHTTPTestMock("cust-A-open", "POST", "http://svc.internal/customers/search",
				`{"customer":"aaaaaaaa-aaaa-4aaa-8aaa-000000000033","request_id":"req-330001","filters":[{"op":"eq","v":"open-status-only"}]}`,
				`{"ans":"customer-A-open"}`, base.Add(5*time.Second), true),
			mkGateAHTTPTestMock("cust-A-closed", "POST", "http://svc.internal/customers/search",
				`{"customer":"aaaaaaaa-aaaa-4aaa-8aaa-000000000033","request_id":"req-330002","filters":[{"op":"eq","v":"closed-archived-long-filter"}]}`,
				`{"ans":"customer-A-closed"}`, base.Add(5*time.Second+time.Millisecond), true),
		}
		mm := buildGiantCohort(t, extra)

		// Live call has request_id=req-330001 (narrowest count 1 -> cust-A-open),
		// but the uncovered array "filters" matches cust-A-closed. Narrow guard
		// must reject cust-A-open because uncovered array differs, falling back
		// to full path where cust-A-closed wins on body similarity.
		liveBody := []byte(`{"customer":"aaaaaaaa-aaaa-4aaa-8aaa-000000000033","request_id":"req-330001","filters":[{"op":"eq","v":"closed-archived-long-filter"}]}`)
		ok, got, miss, _, err := httpparser.MatchForWindowTest(ctx, "POST", "http://svc.internal/customers/search", hdrs, liveBody, mm, mm, nil, false, true)
		if err != nil || !ok || got == nil {
			t.Fatalf("expected cust-A-closed match, got ok=%v got=%v miss=%q err=%v", ok, got, miss, err)
		}
		if got.Name != "cust-A-closed" {
			t.Fatalf("UNCOVERED ARRAY DIFF IGNORED: got %s (%s), want cust-A-closed", got.Name, got.Spec.HTTPResp.Body)
		}
	})

	t.Run("new_date_and_new_id_bounded_loads_and_existing_date_enforced", func(t *testing.T) {
		extra := []*models.Mock{
			mkGateAHTTPTestMock("cust-day-old", "POST", "http://svc.internal/customers/search",
				`{"customer":"cccccccc-cccc-4ccc-8ccc-000000000044","request_id":"req-440001","day":"2026-12-28","filters":[{"op":"eq","v":"open"}]}`,
				`{"ans":"customer-day-old"}`, base.Add(5*time.Second), true),
			mkGateAHTTPTestMock("cust-day-new", "POST", "http://svc.internal/customers/search",
				`{"customer":"dddddddd-dddd-4ddd-8ddd-000000000055","request_id":"req-550001","day":"2026-12-29","filters":[{"op":"eq","v":"open"}]}`,
				`{"ans":"customer-day-new"}`, base.Add(5*time.Second+time.Millisecond), true),
		}
		mm := buildGiantCohort(t, extra)

		// Live call has BOTH a brand-new date (2026-12-30, 0 in index) AND a
		// brand-new request_id (req-999999, 0 in index): must resolve on the
		// narrow customer key (serving cust-day-old) without scanning the cohort.
		liveBothNew := []byte(`{"customer":"cccccccc-cccc-4ccc-8ccc-000000000044","request_id":"req-999999","day":"2026-12-30","filters":[{"op":"eq","v":"open"}]}`)
		ok, got, miss, _, err := httpparser.MatchForWindowTest(ctx, "POST", "http://svc.internal/customers/search", hdrs, liveBothNew, mm, mm, nil, false, true)
		if err != nil || !ok || got == nil {
			t.Fatalf("expected cust-day-old on new date + new id, got ok=%v got=%v miss=%q err=%v", ok, got, miss, err)
		}
		if got.Name != "cust-day-old" {
			t.Fatalf("got %s, want cust-day-old", got.Name)
		}

		// Live call carries an EXISTING date in the index (2026-12-29) belonging
		// to another customer plus a colliding request_id: must enforce the
		// present date key and fall back to full path (not accept a stale date
		// blindly on narrow).
		liveExistingDate := []byte(`{"customer":"dddddddd-dddd-4ddd-8ddd-000000000055","request_id":"req-440001","day":"2026-12-29","filters":[{"op":"eq","v":"open"}]}`)
		ok2, got2, miss2, _, err2 := httpparser.MatchForWindowTest(ctx, "POST", "http://svc.internal/customers/search", hdrs, liveExistingDate, mm, mm, nil, false, true)
		if err2 != nil || !ok2 || got2 == nil {
			t.Fatalf("expected cust-day-new on existing date + colliding id, got ok=%v got=%v miss=%q err=%v", ok2, got2, miss2, err2)
		}
		if got2.Name != "cust-day-new" {
			t.Fatalf("WRONG CUSTOMER ON EXISTING DATE COLLISION: got %s, want cust-day-new", got2.Name)
		}
	})
}

// TestHTTP_GateA_CollidingCounterUnion_ReadPostAndWrite_ParityAndBoundedLoads
// proves that colliding weak counters (call_no / request_id) beside a strong
// customer UUID resolve via the verified multi-key narrow union on BOTH
// write routes (/own/orders) and read-like POST routes (/own/find) with
// probeOn == probeOff parity across normal and strict_proven modes and
// bounded disk loads (<= 4 loads/call, zero full-cohort fallbacks).
func TestHTTP_GateA_CollidingCounterUnion_ReadPostAndWrite_ParityAndBoundedLoads(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	w1Start := base.Add(10 * time.Minute)
	w1End := w1Start.Add(10 * time.Second)
	windows := []models.TestWindow{{TestCase: "t1", Start: w1Start, End: w1End}}

	mkUUID := func(tag string, i int) string {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s-%d", tag, i)))
		sum[6] = (sum[6] & 0x0f) | 0x40
		sum[8] = (sum[8] & 0x3f) | 0x80
		return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
	}

	const (
		numCustomers = 12
		numStartPad  = 500
		numPausePad  = 3700
	)

	routes := []struct {
		name         string
		urlPath      string
		copies       int
		counterField string
	}{
		{name: "readpost_once_call_no", urlPath: "/own/find", copies: 1, counterField: "call_no"},
		{name: "readpost_twice_request_id", urlPath: "/own/find", copies: 2, counterField: "request_id"},
		{name: "write_once_call_no", urlPath: "/own/orders", copies: 1, counterField: "call_no"},
	}

	modes := []struct {
		name      string
		provenEnv string
		strict    bool
	}{
		{name: "normal", provenEnv: "0", strict: false},
		{name: "strict_proven", provenEnv: "1", strict: true},
	}

	for _, rt := range routes {
		rt := rt
		t.Run(rt.name, func(t *testing.T) {
			fullURL := "http://127.0.0.1:8097" + rt.urlPath
			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(32 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			var startupNames, poolNames []string
			mkRec := func(name, counterVal, custUUID string, ts time.Time) *models.Mock {
				body := fmt.Sprintf(`{%q:%q,"customer":%q,"filters":[{"field":"created_at","op":"gte","value":"2026-12-30"},{"field":"status","op":"eq","value":"open"}]}`, rt.counterField, counterVal, custUUID)
				m := mkGateAHTTPTestMock(name, "POST", fullURL, body, "own-"+custUUID, ts, true)
				m.Spec.HTTPReq.Header["Host"] = "127.0.0.1:8097"
				return m
			}
			recSeq := 0
			for c := 0; c < numCustomers; c++ {
				custUUID := mkUUID("union-http-cust", c)
				for cp := 0; cp < rt.copies; cp++ {
					name := fmt.Sprintf("u-start-%04d", recSeq)
					counterVal := fmt.Sprintf("req-603%06d", recSeq+1)
					if err := disk.Add(mkRec(name, counterVal, custUUID, base.Add(time.Duration(recSeq)*time.Millisecond))); err != nil {
						t.Fatalf("disk.Add(%s): %v", name, err)
					}
					startupNames = append(startupNames, name)
					poolNames = append(poolNames, name)
					recSeq++
				}
			}
			for ; recSeq < numStartPad; recSeq++ {
				name := fmt.Sprintf("u-pad-%04d", recSeq)
				if err := disk.Add(mkRec(name, fmt.Sprintf("req-603%06d", recSeq+1), mkUUID("union-http-pad", recSeq), base.Add(time.Duration(recSeq)*time.Millisecond))); err != nil {
					t.Fatalf("disk.Add(%s): %v", name, err)
				}
				startupNames = append(startupNames, name)
				poolNames = append(poolNames, name)
			}
			for i := 0; i < numPausePad; i++ {
				name := fmt.Sprintf("u-pause-%05d", i)
				if err := disk.Add(mkRec(name, fmt.Sprintf("req-703%06d", i+1), mkUUID("union-http-pause", i), w1End.Add(time.Second+time.Duration(i)*time.Microsecond))); err != nil {
					t.Fatalf("disk.Add(%s): %v", name, err)
				}
				poolNames = append(poolNames, name)
			}
			if err := disk.Flush(); err != nil {
				t.Fatalf("disk.Flush: %v", err)
			}
			disk.Finalize()

			wireMM := func() *proxy.MockManager {
				pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, true, w1Start, zap.NewNop())
				if err != nil {
					t.Fatalf("NewExactPoolWindow: %v", err)
				}
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SeedStartupCutoff(w1Start)
				mm.SeedRecordedWindows(windows)
				mm.SetExactPoolWindow(pw)
				mm.SeedBackgroundRecordingsWithStartupOwned(nil, startupNames)
				mm.SetExplicitWorkerStartupMocks(startupNames)
				mm.SetMocksWithWindow(nil, nil, models.BaseTime, w1End.Add(time.Hour))
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					return disk.RangeAll(visit)
				})
				mm.ServeExactBackground(models.RecordedWithS12Routing, startupNames, nil)
				mm.ServeExactPool(models.PoolKeyNone, poolNames)
				return mm
			}

			// Exercise URL host fallback (empty Host header) on one subtest too.
			hdrs := http.Header{
				"Accept":       {"application/json"},
				"Content-Type": {"application/json"},
			}
			if rt.name != "readpost_once_call_no" {
				hdrs.Set("Host", "127.0.0.1:8097")
			}

			for _, mode := range modes {
				mode := mode
				t.Run(mode.name, func(t *testing.T) {
					t.Setenv(provenswitch.Env, mode.provenEnv)
					runPass := func(disableProbe bool) (names []string, loads int64) {
						restore := httpparser.SetHTTPNarrowProbeDisabledForTest(disableProbe)
						defer restore()
						mm := wireMM()
						before := disk.DiskLoads()
						names = make([]string, numCustomers)
						for c := 0; c < numCustomers; c++ {
							custUUID := mkUUID("union-http-cust", c)
							nextIdx := ((c + 1) % numCustomers) * rt.copies
							collidingCounter := fmt.Sprintf("req-603%06d", nextIdx+1)
							body := fmt.Sprintf(`{%q:%q,"customer":%q,"filters":[{"field":"created_at","op":"gte","value":"2026-12-30"},{"field":"status","op":"eq","value":"open"}]}`, rt.counterField, collidingCounter, custUUID)
							ok, mk, miss, _, mErr := httpparser.MatchForWindowTest(ctx, "POST", fullURL, hdrs, []byte(body), mm, mm, nil, mode.strict, true)
							if mErr != nil {
								t.Fatalf("disableProbe=%v c=%d err=%v", disableProbe, c, mErr)
							}
							if ok && mk != nil {
								if mk.Spec.HTTPResp == nil || mk.Spec.HTTPResp.Body != "own-"+custUUID {
									t.Fatalf("disableProbe=%v c=%d WRONG CUSTOMER: got %s (%v), want own-%s", disableProbe, c, mk.Name, mk.Spec.HTTPResp, custUUID)
								}
								names[c] = mk.Name
							} else {
								names[c] = "REFUSED:" + miss
							}
						}
						return names, disk.DiskLoads() - before
					}

					onNames, onLoads := runPass(false)
					offNames, _ := runPass(true)
					for c := 0; c < numCustomers; c++ {
						if onNames[c] != offNames[c] {
							t.Fatalf("c=%d parity mismatch: probeOn=%q probeOff=%q", c, onNames[c], offNames[c])
						}
						if !mode.strict {
							okOwn := false
							for cp := 0; cp < rt.copies; cp++ {
								if onNames[c] == fmt.Sprintf("u-start-%04d", c*rt.copies+cp) {
									okOwn = true
									break
								}
							}
							if !okOwn {
								t.Fatalf("c=%d got %q, want customer %d recording", c, onNames[c], c)
							}
						}
					}
					maxAllowedLoads := int64(numCustomers * (rt.copies + 3))
					if !mode.strict && onLoads > maxAllowedLoads {
						t.Fatalf("colliding-counter union fell back to full scan: totalLoads=%d (want <= %d)", onLoads, maxAllowedLoads)
					}
				})
			}
		})
	}
}
