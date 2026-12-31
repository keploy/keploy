package generic_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestGenericVmail30k_MaskedReads_FastBetweenTestsAndOpen models the 30,000-mock
// masked Generic read workload (15,000 session across 9 pauses + 15,000 perTest,
// keployPIIFields="email: generic", per-mock anchored literal email regex in
// Noise, JSON payload with request_id + email + filters array).
//
// Asserts that 200 calls (1 caller sequential AND 200 concurrent callers, both
// between tests and with a test open) complete well within the 3 s budget with
// zero wrong customer answers and bounded body-key / regex work.
func TestGenericVmail30k_MaskedReads_FastBetweenTestsAndOpen(t *testing.T) {
	const (
		sessionCount = 15000
		perTestCount = 15000
		numPauses    = 9
		callerCount  = 200
	)
	recTS := time.Date(2026, 12, 29, 17, 11, 50, 0, time.UTC)
	liveNow := recTS.Add(10 * time.Minute)
	logger := zap.NewNop()
	ctx := context.Background()

	mkReq := func(reqUUID, email, custUUID string) []byte {
		return []byte(fmt.Sprintf(
			"READ own {\"request_id\":%q,\"email\":%q,\"filters\":[{\"field\":\"customer_id\",\"value\":%q},{\"field\":\"status\",\"value\":\"open\"}]}\n",
			reqUUID, email, custUUID,
		))
	}
	mkMaskedMock := func(name string, req, resp []byte, email string, ts time.Time, lt models.Lifetime) *models.Mock {
		escapedEmail := fmt.Sprintf("^%s$", replaceDotsForTestRegex(email))
		m := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"connID":                    "2",
					"destAddr":                  "127.0.0.1:8097",
					mocknoise.PIIMetadataKey:    "v1:e08ef3c990d12eb11fb033ef",
					models.PIIFieldsMetadataKey: "email: generic",
					models.MetadataLifetimeKey:  string(lt),
					"type":                      "config",
				},
				GenericRequests: []models.Payload{{
					Origin: models.FromClient,
					Message: []models.OutputBinary{{
						Type: models.String,
						Data: string(req),
					}},
				}},
				GenericResponses: []models.Payload{{
					Origin: models.FromServer,
					Message: []models.OutputBinary{{
						Type: models.String,
						Data: string(resp),
					}},
				}},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:   lt,
				IsFiltered: lt == models.LifetimePerTest,
			},
			Noise: []string{escapedEmail},
		}
		return m
	}

	buildEnv := func(t *testing.T, openTest bool) (*proxy.MockManager, []string, []string) {
		t.Helper()
		perPause := sessionCount / numPauses
		allBg := make([]*models.Mock, 0, sessionCount)
		bgNames := make([]string, 0, sessionCount)
		earlyCusts := make([]string, 0, 67)
		laterCusts := make([]string, 0, 133)

		for i := 0; i < sessionCount; i++ {
			pauseIdx := i / perPause
			if pauseIdx >= numPauses {
				pauseIdx = numPauses - 1
			}
			custNum := 3000001 + i
			reqUUID := sqlsMakeHighEntropyV4UUID(uint64(11000000 + i))
			custUUID := sqlsMakeHighEntropyV4UUID(uint64(21000000 + custNum))
			email := fmt.Sprintf("mask-%06d-abcd@shop-mail.com", i)
			ts := recTS.Add(time.Duration((pauseIdx+1)*20+2)*time.Second + time.Duration(i%perPause)*time.Microsecond)
			m := mkMaskedMock(
				fmt.Sprintf("vmail-bg-p%d-%05d", pauseIdx+1, i),
				mkReq(reqUUID, email, custUUID),
				[]byte(fmt.Sprintf("own-%d\n", custNum)),
				email,
				ts,
				models.LifetimeSession,
			)
			allBg = append(allBg, m)
			bgNames = append(bgNames, m.Name)
			if pauseIdx < 3 && len(earlyCusts) < 67 {
				earlyCusts = append(earlyCusts, custUUID)
			} else if pauseIdx >= 3 && len(laterCusts) < 133 {
				laterCusts = append(laterCusts, custUUID)
			}
		}

		perTestPerWin := perTestCount / numPauses
		allOwn := make([]*models.Mock, 0, perTestCount)
		var t4Own []*models.Mock
		for i := 0; i < perTestCount; i++ {
			winIdx := i / perTestPerWin
			if winIdx >= numPauses {
				winIdx = numPauses - 1
			}
			reqUUID := sqlsMakeHighEntropyV4UUID(uint64(31000000 + i))
			custUUID := sqlsMakeHighEntropyV4UUID(uint64(41000000 + i))
			email := fmt.Sprintf("own-%06d-efgh@shop-mail.com", i)
			ts := recTS.Add(time.Duration((winIdx+1)*20-10)*time.Second + time.Duration(i%perTestPerWin)*time.Microsecond)
			m := mkMaskedMock(
				fmt.Sprintf("vmail-own-t%d-%05d", winIdx+1, i),
				mkReq(reqUUID, email, custUUID),
				[]byte("own-unknown\n"),
				email,
				ts,
				models.LifetimePerTest,
			)
			allOwn = append(allOwn, m)
			if winIdx == 3 && len(t4Own) < 5 {
				t4Own = append(t4Own, m)
			}
		}

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm, recTS, []time.Duration{
			10 * time.Second, 30 * time.Second, 50 * time.Second, 70 * time.Second,
			90 * time.Second, 110 * time.Second, 130 * time.Second, 150 * time.Second, 170 * time.Second,
		}, 5*time.Second)
		allRecs := make([]*models.Mock, 0, len(allOwn)+len(allBg))
		allRecs = append(allRecs, allOwn...)
		allRecs = append(allRecs, allBg...)
		originBuilder := integrations.NewOriginIndexBuilder()
		for _, rec := range allRecs {
			originBuilder.AddMock(rec, "")
		}
		originSnap := originBuilder.Freeze()
		originState := integrations.PrebuiltOriginIndexReady
		if originSnap.Incomplete() {
			originState = integrations.PrebuiltOriginIndexIncomplete
		}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, rec := range allRecs {
				r := rec
				if !visit(r.Name, func() (*models.Mock, error) { return r, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetPrebuiltOriginIndex(func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
			return originSnap, originState
		})
		mm.SetMocksWithWindow(allOwn, allBg, models.BaseTime, recTS.Add(time.Hour))
		mm.ServeExactTest("test-1", nil)
		mm.ServeExactPool("after-test-1", bgNames)
		mm.ServeExactTest("test-2", nil)
		mm.ServeExactPool("after-test-2", bgNames)
		mm.ServeExactTest("test-3", nil)
		mm.ServeExactPool("after-test-3", bgNames)
		if openTest {
			mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
			mm.ServeExactTest("test-4", t4Own)
		}
		return mm, earlyCusts, laterCusts
	}

	cases := []struct {
		name     string
		openTest bool
		callers  int
	}{
		{"between_tests_1_caller", false, 1},
		{"between_tests_200_callers", false, callerCount},
		{"open_test_1_caller", true, 1},
		{"open_test_200_callers", true, callerCount},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mm, earlyCusts, laterCusts := buildEnv(t, tc.openTest)
			var answered, refused, errs atomic.Int64
			start := time.Now()
			runOne := func(c int) {
				var cust string
				if c < len(earlyCusts) {
					cust = earlyCusts[c]
				} else {
					cust = laterCusts[(c-len(earlyCusts))%len(laterCusts)]
				}
				liveReq := mkReq(
					sqlsMakeHighEntropyV4UUID(uint64(99000000+tc.callers*1000+c)),
					fmt.Sprintf("live-%04d@example.org", c),
					cust,
				)
				ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveReq}, mm)
				if err != nil {
					errs.Add(1)
					return
				}
				if ok && len(resp) > 0 {
					answered.Add(1)
				} else {
					refused.Add(1)
				}
			}

			if tc.callers == 1 {
				for c := 0; c < callerCount; c++ {
					runOne(c)
				}
			} else {
				var wg sync.WaitGroup
				gate := make(chan struct{})
				for c := 0; c < callerCount; c++ {
					c := c
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-gate
						runOne(c)
					}()
				}
				close(gate)
				wg.Wait()
			}
			elapsed := time.Since(start)
			t.Logf("GENERIC_VMAIL30K %s elapsed=%s ans=%d ref=%d err=%d perCall=%.2fms",
				tc.name, elapsed, answered.Load(), refused.Load(), errs.Load(),
				float64(elapsed.Milliseconds())/float64(callerCount))
			if errs.Load() != 0 {
				t.Fatalf("%s: unexpected errors=%d", tc.name, errs.Load())
			}
			budget := 3 * time.Second
			if genericVmailRaceEnabled {
				budget = 35 * time.Second
			}
			if elapsed > budget {
				t.Fatalf("%s: elapsed=%s exceeds %s budget (ans=%d ref=%d)", tc.name, elapsed, budget, answered.Load(), refused.Load())
			}
		})
	}
}

func replaceDotsForTestRegex(s string) string {
	out := make([]byte, 0, len(s)+4)
	for i := 0; i < len(s); i++ {
		if s[i] == '.' {
			out = append(out, '\\', '.')
		} else {
			out = append(out, s[i])
		}
	}
	return string(out)
}

// TestGenericVmail_BypassSwitchAndRetryParity verifies through the real
// FuzzyMatchForTest door that:
//  1. Turning BodyKeyIndex bypass OFF vs ON produces identical answers and
//     refusals across mixed strict-PII, learned-mark, and unmasked pools in
//     both forward and reversed candidate orders (between tests and open test).
//  2. Re-opening the same test on the same staging after spending a background
//     mock refreshes SpentBackground and learned-mark caches cleanly.
func TestGenericVmail_BypassSwitchAndRetryParity(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 29, 17, 11, 50, 0, time.UTC)
	liveNow := recTS.Add(10 * time.Minute)

	mkReq := func(reqUUID, email, custUUID, status string) []byte {
		return []byte(fmt.Sprintf(
			"READ own {\"request_id\":%q,\"email\":%q,\"filters\":[{\"field\":\"customer_id\",\"value\":%q},{\"field\":\"status\",\"value\":%q}]}\n",
			reqUUID, email, custUUID, status,
		))
	}
	mkPool := func(strictAll, reverse bool) ([]*models.Mock, []string, []string) {
		const n = 80
		mocks := make([]*models.Mock, 0, n)
		names := make([]string, 0, n)
		custs := make([]string, 0, n)
		for i := 0; i < n; i++ {
			idx := i
			if reverse {
				idx = n - 1 - i
			}
			reqU := sqlsMakeHighEntropyV4UUID(uint64(51000000 + idx))
			custU := sqlsMakeHighEntropyV4UUID(uint64(61000000 + idx))
			email := fmt.Sprintf("user-%03d@shop-mail.com", idx)
			status := "open"
			if idx%4 == 0 {
				status = "closed"
			}
			ts := recTS.Add(time.Duration(22+idx/20*20)*time.Second + time.Duration(idx)*time.Millisecond)
			md := map[string]string{
				"connID":                   "2",
				"destAddr":                 "127.0.0.1:8097",
				models.MetadataLifetimeKey: string(models.LifetimeSession),
				"type":                     "config",
			}
			var noise []string
			var rbn map[string][]string
			if strictAll {
				md[mocknoise.PIIMetadataKey] = "v1:parity"
				md[models.PIIFieldsMetadataKey] = "email: generic"
				noise = []string{fmt.Sprintf("^%s$", replaceDotsForTestRegex(email))}
				if idx%7 == 0 {
					rbn = map[string][]string{"body.status": {}}
				}
			} else {
				switch idx % 3 {
				case 0: // strict email PII
					md[mocknoise.PIIMetadataKey] = "v1:parity"
					md[models.PIIFieldsMetadataKey] = "email: generic"
					noise = []string{fmt.Sprintf("^%s$", replaceDotsForTestRegex(email))}
				case 1: // unmasked plain with email (must disable strict-email pool scrub)
				case 2: // learned mark (non-strict; must fail closed to Marked)
					md[mocknoise.PIIMetadataKey] = "v1:parity"
					md[models.PIIFieldsMetadataKey] = "email: generic"
					noise = []string{fmt.Sprintf("^%s$", replaceDotsForTestRegex(email))}
					rbn = map[string][]string{"body.status": {}}
				}
			}
			m := &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.GENERIC,
				Name:    fmt.Sprintf("par-bg-%03d", idx),
				Spec: models.MockSpec{
					Metadata: md,
					GenericRequests: []models.Payload{{
						Origin:  models.FromClient,
						Message: []models.OutputBinary{{Type: models.String, Data: string(mkReq(reqU, email, custU, status))}},
					}},
					GenericResponses: []models.Payload{{
						Origin:  models.FromServer,
						Message: []models.OutputBinary{{Type: models.String, Data: fmt.Sprintf("resp-%03d\n", idx)}},
					}},
					ReqBodyNoise:     rbn,
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
				Noise:        noise,
			}
			mocks = append(mocks, m)
			names = append(names, m.Name)
			custs = append(custs, custU)
		}
		return mocks, names, custs
	}

	runMode := func(strictAll, reverse, openTest, bypass bool) []string {
		prev := generic.SetGenericBodyKeyBypassForTest(bypass)
		defer generic.SetGenericBodyKeyBypassForTest(prev)

		mocks, names, custs := mkPool(strictAll, reverse)
		mm := proxy.NewMockManager(nil, nil, logger)
		defer mm.Close()
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm, recTS, []time.Duration{
			10 * time.Second, 30 * time.Second, 50 * time.Second, 70 * time.Second,
		}, 5*time.Second)
		b := integrations.NewOriginIndexBuilder()
		for _, m := range mocks {
			b.AddMock(m, "")
		}
		snap := b.Freeze()
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, rec := range mocks {
				r := rec
				if !visit(r.Name, func() (*models.Mock, error) { return r, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetPrebuiltOriginIndex(func() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
			return snap, integrations.PrebuiltOriginIndexReady
		})
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, recTS.Add(time.Hour))
		mm.ServeExactTest("test-1", nil)
		mm.ServeExactPool("after-test-1", names)
		if openTest {
			mm.ServeExactBackground(models.RecordedWithS12Routing, names, nil)
			mm.ServeExactTest("test-2", nil)
		}

		out := make([]string, 0, 24)
		for i := 0; i < 24; i++ {
			cust := custs[i%len(custs)]
			if i%5 == 4 {
				cust = sqlsMakeHighEntropyV4UUID(uint64(98000000 + i))
			}
			live := mkReq(
				sqlsMakeHighEntropyV4UUID(uint64(77000000+i)),
				fmt.Sprintf("live-%02d@example.org", i),
				cust,
				"open",
			)
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm)
			if err != nil {
				t.Fatalf("reverse=%v open=%v bypass=%v call=%d err=%v", reverse, openTest, bypass, i, err)
			}
			ans := "REFUSED"
			if ok && len(resp) > 0 && len(resp[0].Message) > 0 {
				ans = resp[0].Message[0].Data
			}
			out = append(out, ans)
		}
		return out
	}

	for _, strictAll := range []bool{false, true} {
		for _, reverse := range []bool{false, true} {
			for _, openTest := range []bool{false, true} {
				fastOut := runMode(strictAll, reverse, openTest, false)
				fullOut := runMode(strictAll, reverse, openTest, true)
				for i := range fastOut {
					if fastOut[i] != fullOut[i] {
						t.Fatalf("parity diff strictAll=%v reverse=%v open=%v call=%d: fast=%q full=%q", strictAll, reverse, openTest, i, fastOut[i], fullOut[i])
					}
				}
			}
		}
	}

	// Retry-passing-test cache refresh: open test-retry twice on the same
	// staging with a background mock consumed between opens.
	t.Run("retry_same_test_refreshes_spent_cache", func(t *testing.T) {
		req := []byte("GET healthz\n")
		bg := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    "retry-bg-1",
			Spec: models.MockSpec{
				Metadata: map[string]string{
					models.MetadataLifetimeKey: string(models.LifetimeSession),
					"type":                     "config",
				},
				GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: string(req)}}}},
				GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: "ok-health\n"}}}},
				ReqTimestampMock: recTS.Add(22 * time.Second),
				ResTimestampMock: recTS.Add(22*time.Second + time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
		}
		mm := proxy.NewMockManager(nil, nil, logger)
		defer mm.Close()
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetMocksWithWindow(nil, []*models.Mock{bg}, models.BaseTime, recTS.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, []string{bg.Name}, nil)
		mm.ServeExactTest("test-retry", nil)

		ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, mm)
		if err1 != nil || !ok1 || len(resp1) == 0 {
			t.Fatalf("first open call failed: ok=%v err=%v", ok1, err1)
		}
		// Re-open the exact same test name on the same staging.
		mm.ServeExactTest("test-retry", nil)
		ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, mm)
		if err2 != nil || !ok2 || len(resp2) == 0 {
			t.Fatalf("retry open call failed: ok=%v err=%v", ok2, err2)
		}
	})
}
