package proxy

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestStrictHTTP_WordSkeletonRankingAndReclaimSafetyNet(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	t0 := now.Add(-10 * time.Minute)
	liveTS1 := now.Add(100 * time.Millisecond).Format(time.RFC3339Nano)
	liveTS2 := now.Add(200 * time.Millisecond).Format(time.RFC3339Nano)
	liveTS3 := now.Add(300 * time.Millisecond).Format(time.RFC3339Nano)

	makeAuditMock := func(name, note, respVal string, at time.Time, marked bool) *models.Mock {
		body := fmt.Sprintf(`{"at":"%s","note":"%s"}`, at.Format(time.RFC3339Nano), note)
		m := makeExactHTTPMock(name, http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json", body, fmt.Sprintf(`{"value":"%s"}`, respVal), at)
		if marked {
			m.Spec.ReqBodyNoise = map[string][]string{
				"body.at":   {},
				"body.note": {},
			}
		}
		return m
	}

	newStagedMM := func(t *testing.T, perTest, unfiltered []*models.Mock) *MockManager {
		t.Helper()
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow(perTest, unfiltered, models.BaseTime, t0.Add(time.Hour))
		return mm
	}

	// (A) Scheduler first, then request 100ms later, WITH noise marks:
	// masked fixed-word skeleton beats own-test preference so scheduler takes
	// its own heartbeat recording and leaves the test's order recording intact.
	t.Run("partA_marked_scheduler_first_then_request_each_gets_own", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		mSched := makeAuditMock("mock-sched-1", "heartbeat 1, trace 9a4f8a60fc71e310", "90001", t0, true)
		mSched.TestModeInfo.Lifetime = models.LifetimeSession
		mSched.TestModeInfo.Consume = models.ConsumeReuse
		mReq := makeAuditMock("mock-req-1", "order q000001q placed, trace 3a1554e8e7442e02", "90005", t0.Add(2*time.Second), true)

		mm := newStagedMM(t, []*models.Mock{mReq}, []*models.Mock{mSched})
		mm.SetPoolNames([]string{mSched.Name})
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: t0.Add(time.Second), End: t0.Add(5 * time.Second)},
		})
		mm.ServeExactWorker([]string{mSched.Name})
		mm.ServeExactTest("tc-1", []*models.Mock{mReq})

		// Scheduler fires first during tc-1.
		stS, bodyS, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
				fmt.Sprintf(`{"at":"%s","note":"heartbeat 19, trace 88a19d8e7e30bcae"}`, liveTS1)))
		if stS != http.StatusOK || bodyS != `{"value":"90001"}` {
			t.Fatalf("scheduler must pick its own heartbeat mock (90001), got status=%d body=%q", stS, bodyS)
		}

		// Request fires 100ms later and gets its own order mock (90005).
		stR, bodyR, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
				fmt.Sprintf(`{"at":"%s","note":"order q000001q placed, trace 2582ac157a293a41"}`, liveTS2)))
		if stR != http.StatusOK || bodyR != `{"value":"90005"}` {
			t.Fatalf("request must get its own order mock (90005), got status=%d body=%q", stR, bodyR)
		}
	})

	// (A2) Same scheduler-first race WITHOUT noise marks: fixed-word skeleton
	// still steers scheduler to its own heartbeat recording and leaves the
	// test's own order recording intact.
	t.Run("partA_unmarked_scheduler_first_then_request_each_gets_own", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		mSched := makeAuditMock("mock-sched-u1", "heartbeat 1, trace 9a4f8a60fc71e310", "90001", t0, false)
		mSched.TestModeInfo.Lifetime = models.LifetimeSession
		mSched.TestModeInfo.Consume = models.ConsumeReuse
		mReq := makeAuditMock("mock-req-u1", "order q000001q placed, trace 3a1554e8e7442e02", "90005", t0.Add(2*time.Second), false)

		mm := newStagedMM(t, []*models.Mock{mReq}, []*models.Mock{mSched})
		mm.SetPoolNames([]string{mSched.Name})
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: t0.Add(time.Second), End: t0.Add(5 * time.Second)},
		})
		mm.ServeExactWorker([]string{mSched.Name})
		mm.ServeExactTest("tc-1", []*models.Mock{mReq})

		stS, bodyS, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
				fmt.Sprintf(`{"at":"%s","note":"heartbeat 19, trace 88a19d8e7e30bcae"}`, liveTS1)))
		if stS != http.StatusOK || bodyS != `{"value":"90001"}` {
			t.Fatalf("unmarked scheduler must pick its own heartbeat mock (90001), got status=%d body=%q", stS, bodyS)
		}

		stR, bodyR, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
				fmt.Sprintf(`{"at":"%s","note":"order q000001q placed, trace 2582ac157a293a41"}`, liveTS2)))
		if stR != http.StatusOK || bodyR != `{"value":"90005"}` {
			t.Fatalf("unmarked request must get its own order mock (90005), got status=%d body=%q", stR, bodyR)
		}
	})

	// (B) When scheduler exhausts its own recordings and steals the open test's
	// recording (different fixed words), the open test reclaims its own recording
	// ONCE with one Info notice; a further duplicate call is refused.
	t.Run("partB_owner_reclaims_stolen_mock_once_with_one_notice", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		h := httpint.New(zap.New(core))
		mReq := makeAuditMock("mock-own-5", "order q000001q placed, trace 3a1554e8e7442e02", "90005", t0.Add(2*time.Second), true)

		mm := newStagedMM(t, []*models.Mock{mReq}, nil)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: t0.Add(time.Second), End: t0.Add(5 * time.Second)},
		})
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.ServeExactTest("tc-1", []*models.Mock{mReq})

		// Scheduler has no mocks of its own left and steals mock-own-5.
		stS, bodyS, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
				fmt.Sprintf(`{"at":"%s","note":"heartbeat 44, trace deadbeef12345678"}`, liveTS1)))
		if stS != http.StatusOK || bodyS != `{"value":"90005"}` {
			t.Fatalf("scheduler fallback expected 90005, got status=%d body=%q", stS, bodyS)
		}

		// Request arrives with matching fixed words -> reclaims mock-own-5 once!
		stR, bodyR, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
				fmt.Sprintf(`{"at":"%s","note":"order q000001q placed, trace 2582ac157a293a41"}`, liveTS2)))
		if stR != http.StatusOK || bodyR != `{"value":"90005"}` {
			t.Fatalf("owner must reclaim word-stolen mock once, got status=%d body=%q", stR, bodyR)
		}

		// One Info notice emitted.
		reclaimNotices := 0
		for _, entry := range logs.All() {
			if strings.Contains(entry.Message, "earlier call with different words claimed it") {
				reclaimNotices++
			}
		}
		if reclaimNotices != 1 {
			t.Fatalf("expected 1 reclaim Info notice, got %d", reclaimNotices)
		}

		// A second reclaim of the same recording MUST be refused (limit d: once per recording).
		stR2, _, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
				fmt.Sprintf(`{"at":"%s","note":"order q000001q placed, trace 9988776655443322"}`, liveTS3)))
		if stR2 == http.StatusOK {
			t.Fatalf("second reclaim of same recording must be refused, got 200")
		}
	})

	// Guard row: the same write asked TWICE by the test itself with equal words
	// MUST refuse the second call (limit a: first call had equal words, not other words).
	t.Run("guard_same_write_twice_by_test_second_refused", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		mReq := makeAuditMock("mock-guard-1", "order q000001q placed, trace 3a1554e8e7442e02", "90005", t0.Add(2*time.Second), true)

		mm := newStagedMM(t, []*models.Mock{mReq}, nil)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: t0.Add(time.Second), End: t0.Add(5 * time.Second)},
		})
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.ServeExactTest("tc-1", []*models.Mock{mReq})

		// First call with equal words succeeds.
		st1, body1, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
				`{"at":"2026-12-26T04:10:00.100Z","note":"order q000001q placed, trace 1111222233334444"}`))
		if st1 != http.StatusOK || body1 != `{"value":"90005"}` {
			t.Fatalf("first call must succeed, got status=%d body=%q", st1, body1)
		}

		// Second call with equal words MUST be refused (not reclaimed!).
		st2, _, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
				`{"at":"2026-12-26T04:10:00.200Z","note":"order q000001q placed, trace 5555666677778888"}`))
		if st2 == http.StatusOK {
			t.Fatalf("second equal-word write by test itself must be refused, got 200")
		}
	})

	// Random prose texts: ranking never refuses when all recordings have different words.
	t.Run("random_prose_text_stays_green", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		m1 := makeAuditMock("mock-rand-1", "quick brown fox jumps", "101", t0.Add(2*time.Second), true)
		mm := newStagedMM(t, []*models.Mock{m1}, nil)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-rand", Start: t0.Add(time.Second), End: t0.Add(5 * time.Second)},
		})
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.ServeExactTest("tc-rand", []*models.Mock{m1})

		st, body, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
				`{"at":"2026-12-26T04:10:00.100Z","note":"silent blue whale swims"}`))
		if st != http.StatusOK || body != `{"value":"101"}` {
			t.Fatalf("random prose text must stay green (ranking never refuses), got status=%d body=%q", st, body)
		}
	})

	// Cross-login and other-test recordings must NEVER be reclaimed.
	t.Run("cross_login_and_other_test_never_reclaimed", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		mAlice := makeAuditMock("mock-alice", "order q000001q placed, trace 3a1554e8e7442e02", "90005", t0.Add(2*time.Second), true)
		mAlice.Spec.HTTPReq.Header["Authorization"] = "Bearer alice-tok"

		mm := newStagedMM(t, []*models.Mock{mAlice}, nil)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: t0.Add(time.Second), End: t0.Add(5 * time.Second)},
		})
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.ServeExactTest("tc-1", []*models.Mock{mAlice})

		// Alice's scheduler steals mock-alice with different words.
		schedBody := `{"at":"2026-12-26T04:10:00.100Z","note":"heartbeat 44, trace deadbeef12345678"}`
		rawAliceSched := []byte(fmt.Sprintf("POST /audit_log HTTP/1.1\r\nHost: 127.0.0.1:8097\r\nUser-Agent: Go-http-client/1.1\r\nContent-Type: application/json\r\nAuthorization: Bearer alice-tok\r\nContent-Length: %d\r\n\r\n%s", len(schedBody), schedBody))
		stS, _, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{}, rawAliceSched)
		if stS != http.StatusOK {
			t.Fatalf("alice scheduler expected 200, got %d", stS)
		}

		// Bob tries to reclaim Alice's mock -> MUST be refused (limit c: same login)!
		reqBody := `{"at":"2026-12-26T04:10:00.200Z","note":"order q000001q placed, trace 2582ac157a293a41"}`
		rawBob := []byte(fmt.Sprintf("POST /audit_log HTTP/1.1\r\nHost: 127.0.0.1:8097\r\nUser-Agent: Go-http-client/1.1\r\nContent-Type: application/json\r\nAuthorization: Bearer bob-tok\r\nContent-Length: %d\r\n\r\n%s", len(reqBody), reqBody))
		stBob, _, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{}, rawBob)
		if stBob == http.StatusOK {
			t.Fatalf("different Authorization login must NEVER reclaim mock, got 200")
		}

		// Another test tc-2 tries to reclaim tc-1's mock -> MUST be refused (limit c: own or no-test only)!
		mm.ServeExactTest("tc-2", nil)
		rawAliceReq := []byte(fmt.Sprintf("POST /audit_log HTTP/1.1\r\nHost: 127.0.0.1:8097\r\nUser-Agent: Go-http-client/1.1\r\nContent-Type: application/json\r\nAuthorization: Bearer alice-tok\r\nContent-Length: %d\r\n\r\n%s", len(reqBody), reqBody))
		stOtherTest, _, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{}, rawAliceReq)
		if stOtherTest == http.StatusOK {
			t.Fatalf("another test must NEVER reclaim tc-1's mock, got 200")
		}
	})

	// Unmarked owner reclaim: works when body.at and body.note are NOT noise-marked,
	// and NEVER reclaims when a fixed date differs (fixm@1d) or for queue deliveries.
	t.Run("partB_unmarked_reclaim_and_negative_fixed_date_and_queue_guards", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		mUnmarked := makeAuditMock("mock-own-unmarked", "order q000001q placed, trace 3a1554e8e7442e02", "90011", t0.Add(2*time.Second), false)
		mm := newStagedMM(t, []*models.Mock{mUnmarked}, nil)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-u", Start: t0.Add(time.Second), End: t0.Add(5 * time.Second)},
		})
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.ServeExactTest("tc-u", []*models.Mock{mUnmarked})

		// Scheduler steals unmarked own mock with different words.
		stS, bodyS, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
				fmt.Sprintf(`{"at":"%s","note":"heartbeat 44, trace deadbeef12345678"}`, liveTS1)))
		if stS != http.StatusOK || bodyS != `{"value":"90011"}` {
			t.Fatalf("unmarked scheduler steal expected 90011, got status=%d body=%q", stS, bodyS)
		}

		// Fixed-date mismatch (2025-01-15 vs now) must NOT reclaim.
		stBadDate, _, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
				`{"at":"2025-01-15T00:00:00.000Z","note":"order q000001q placed, trace 2582ac157a293a41"}`))
		if stBadDate == http.StatusOK {
			t.Fatalf("fixed-date mismatch must NEVER reclaim mock, got 200")
		}

		// Valid clock + equal fixed words reclaims once.
		stR, bodyR, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
				fmt.Sprintf(`{"at":"%s","note":"order q000001q placed, trace 2582ac157a293a41"}`, liveTS2)))
		if stR != http.StatusOK || bodyR != `{"value":"90011"}` {
			t.Fatalf("unmarked owner must reclaim once, got status=%d body=%q", stR, bodyR)
		}

		// Queue delivery mock must NEVER be reclaimed.
		mQ := makeAuditMock("mock-queue-1", "order q000001q placed, trace 3a1554e8e7442e02", "90099", t0.Add(2*time.Second), true)
		mQ.Spec.HTTPReq.Header["X-Amz-Target"] = "AmazonSQS.ReceiveMessage"
		mQ.Spec.HTTPResp.Body = `{"Messages":[{"MessageId":"msg-1","Body":"90099"}]}`
		if !models.IsMessageDelivery(mQ) {
			t.Fatalf("test setup bug: expected models.IsMessageDelivery(mQ) == true")
		}
		makeSQSReq := func(body string) []byte {
			return []byte(fmt.Sprintf(
				"POST /audit_log HTTP/1.1\r\nHost: 127.0.0.1:8097\r\nUser-Agent: Go-http-client/1.1\r\nContent-Type: application/json\r\nX-Amz-Target: AmazonSQS.ReceiveMessage\r\nContent-Length: %d\r\n\r\n%s",
				len(body), body,
			))
		}
		mmQ := newStagedMM(t, []*models.Mock{mQ}, nil)
		mmQ.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-q", Start: t0.Add(time.Second), End: t0.Add(5 * time.Second)},
		})
		mmQ.ServeExactPool(models.PoolKeyNone, nil)
		mmQ.ServeExactTest("tc-q", []*models.Mock{mQ})
		stQS, _, _ := sendRawHTTPWithOpts(t, h, mmQ, models.OutgoingOptions{},
			makeSQSReq(fmt.Sprintf(`{"at":"%s","note":"heartbeat 44, trace deadbeef12345678"}`, liveTS1)))
		if stQS != http.StatusOK {
			t.Fatalf("queue mock initial claim expected 200, got %d", stQS)
		}
		stQR, _, _ := sendRawHTTPWithOpts(t, h, mmQ, models.OutgoingOptions{},
			makeSQSReq(fmt.Sprintf(`{"at":"%s","note":"order q000001q placed, trace 2582ac157a293a41"}`, liveTS2)))
		if stQR == http.StatusOK {
			t.Fatalf("queue delivery mock must NEVER be reclaimed, got 200")
		}
	})

	// Random hex/short codes (bulktext200 guard): random codes with no >=4-letter
	// non-hex real words must NEVER reorder recorded-order serving.
	t.Run("bulktext_random_codes_preserve_recorded_order", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		m1 := makeAuditMock("mock-code-1", "cafe deadbeef abcd xyz 1234", "1", t0.Add(time.Second), false)
		m2 := makeAuditMock("mock-code-2", "face feedbeef efgh uvw 5678", "2", t0.Add(2*time.Second), false)
		mm := newStagedMM(t, []*models.Mock{m1, m2}, nil)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-bulk", Start: t0, End: t0.Add(5 * time.Second)},
		})
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.ServeExactTest("tc-bulk", []*models.Mock{m1, m2})

		st1, b1, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
				fmt.Sprintf(`{"at":"%s","note":"face feedbeef qrs 9999"}`, liveTS1)))
		if st1 != http.StatusOK || b1 != `{"value":"1"}` {
			t.Fatalf("random hex/short codes must preserve recorded order (want 1), got status=%d body=%q", st1, b1)
		}
		st2, b2, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
				fmt.Sprintf(`{"at":"%s","note":"cafe deadbeef tuv 8888"}`, liveTS2)))
		if st2 != http.StatusOK || b2 != `{"value":"2"}` {
			t.Fatalf("second random hex/short code call must take mock 2, got status=%d body=%q", st2, b2)
		}
	})

	// --mock-noise-strict=true and marked sensitive/secret body fields must NEVER
	// pass reclaim.
	t.Run("noise_strict_and_marked_secret_never_reclaimed", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		mStrict := makeAuditMock("mock-strict-1", "order q000001q placed, trace 3a1554e8e7442e02", "90051", t0.Add(2*time.Second), true)
		mmS := newStagedMM(t, []*models.Mock{mStrict}, nil)
		mmS.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-strict", Start: t0.Add(time.Second), End: t0.Add(5 * time.Second)},
		})
		mmS.ServeExactPool(models.PoolKeyNone, nil)
		mmS.ServeExactTest("tc-strict", []*models.Mock{mStrict})

		// First steal with noiseStrict off.
		stS1, _, _ := sendRawHTTPWithOpts(t, h, mmS, models.OutgoingOptions{},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
				fmt.Sprintf(`{"at":"%s","note":"heartbeat 11, trace deadbeef12345678"}`, liveTS1)))
		if stS1 != http.StatusOK {
			t.Fatalf("initial steal expected 200, got %d", stS1)
		}
		// Reclaim attempt with MockNoiseStrict=true must refuse.
		stS2, _, _ := sendRawHTTPWithOpts(t, h, mmS, models.OutgoingOptions{MockNoiseStrict: true},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
				fmt.Sprintf(`{"at":"%s","note":"order q000001q placed, trace 2582ac157a293a41"}`, liveTS2)))
		if stS2 == http.StatusOK {
			t.Fatalf("MockNoiseStrict=true must NEVER reclaim, got 200")
		}

		// Marked sensitive field (body.api_key) changing must NEVER pass reclaim.
		mSec := makeExactHTTPMock("mock-sec-1", http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
			fmt.Sprintf(`{"at":"%s","note":"order q000001q placed, trace 3a1554e8e7442e02","api_key":"k-orig-1"}`, t0.Add(2*time.Second).Format(time.RFC3339Nano)),
			`{"value":"90052"}`, t0.Add(2*time.Second))
		mSec.Spec.ReqBodyNoise = map[string][]string{"body.at": {}, "body.note": {}, "body.api_key": {}}
		mmSec := newStagedMM(t, []*models.Mock{mSec}, nil)
		mmSec.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-sec", Start: t0.Add(time.Second), End: t0.Add(5 * time.Second)},
		})
		mmSec.ServeExactPool(models.PoolKeyNone, nil)
		mmSec.ServeExactTest("tc-sec", []*models.Mock{mSec})
		stSec1, _, _ := sendRawHTTPWithOpts(t, h, mmSec, models.OutgoingOptions{},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
				fmt.Sprintf(`{"at":"%s","note":"heartbeat 12, trace deadbeef12345678","api_key":"k-orig-1"}`, liveTS1)))
		if stSec1 != http.StatusOK {
			t.Fatalf("secret test initial steal expected 200, got %d", stSec1)
		}
		stSec2, _, _ := sendRawHTTPWithOpts(t, h, mmSec, models.OutgoingOptions{},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
				fmt.Sprintf(`{"at":"%s","note":"order q000001q placed, trace 2582ac157a293a41","api_key":"k-other-2"}`, liveTS2)))
		if stSec2 == http.StatusOK {
			t.Fatalf("changed marked api_key must NEVER pass reclaim, got 200")
		}
	})

	// When a test window captured both a scheduler heartbeat mock and a
	// random-prose own write mock, a second scheduler heartbeat after the first
	// own heartbeat is spent must use the worker heartbeat mock (not steal the
	// unspent random-prose own mock), under both KEPLOY_PROVEN=0 and =1.
	t.Run("spent_own_heartbeat_does_not_hide_worker_for_second_tick", func(t *testing.T) {
		for _, proven := range []string{"0", "1"} {
			t.Run("proven="+proven, func(t *testing.T) {
				t.Setenv("KEPLOY_PROVEN", proven)
				h := httpint.New(zap.NewNop())
				mWorker := makeAuditMock("mock-worker-hb", "heartbeat 1, trace 9a4f8a60fc71e310", "90001", t0, true)
				mWorker.TestModeInfo.Lifetime = models.LifetimeSession
				mWorker.TestModeInfo.Consume = models.ConsumeReuse
				mOwnHB := makeAuditMock("mock-own-hb", "heartbeat 17, trace ee51de2817ae8877", "90086", t0.Add(2*time.Second), true)
				mOwnRand := makeAuditMock("mock-own-rand", "bvldddt ezmwqgm rpsilqi", "90087", t0.Add(2*time.Second+20*time.Millisecond), true)

				mm := newStagedMM(t, []*models.Mock{mOwnHB, mOwnRand}, []*models.Mock{mWorker})
				mm.SetPoolNames([]string{mWorker.Name})
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "tc-35", Start: t0.Add(time.Second), End: t0.Add(5 * time.Second)},
				})
				mm.ServeExactWorker([]string{mWorker.Name})
				mm.ServeExactTest("tc-35", []*models.Mock{mOwnHB, mOwnRand})

				// Scheduler tick 1 consumes own heartbeat mock (90086).
				st1, b1, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{},
					makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
						fmt.Sprintf(`{"at":"%s","note":"heartbeat 118, trace 1111222233334444"}`, liveTS1)))
				if st1 != http.StatusOK || b1 != `{"value":"90086"}` {
					t.Fatalf("scheduler tick 1 want 90086, got status=%d body=%q", st1, b1)
				}
				// Scheduler tick 2 must pick worker heartbeat (90001), NOT steal mOwnRand (90087).
				st2, b2, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{},
					makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
						fmt.Sprintf(`{"at":"%s","note":"heartbeat 119, trace 5555666677778888"}`, liveTS2)))
				if st2 != http.StatusOK || b2 != `{"value":"90001"}` {
					t.Fatalf("scheduler tick 2 must pick worker 90001 (not steal 90087), got status=%d body=%q", st2, b2)
				}
				// Request's own random-prose write still gets its own mock (90087).
				st3, b3, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{},
					makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
						fmt.Sprintf(`{"at":"%s","note":"quiet forest wind"}`, liveTS3)))
				if st3 != http.StatusOK || b3 != `{"value":"90087"}` {
					t.Fatalf("request random-prose write must get own 90087, got status=%d body=%q", st3, b3)
				}
			})
		}
	})

	// Short-word (<4 chars) or uncomparable (cmp==0) candidate must NEVER jump
	// ahead of an earlier recording with equal matched real-word count.
	t.Run("short_word_and_uncomparable_candidate_preserve_recorded_order", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		m1 := makeExactHTTPMock("m-alice", http.MethodPost, "127.0.0.1:8097", "/items", "application/json",
			`{"user":"alice","item":"book"}`, `{"ok":1}`, t0)
		m1.Spec.ReqBodyNoise = map[string][]string{"body.user": nil}
		m2 := makeExactHTTPMock("m-bob", http.MethodPost, "127.0.0.1:8097", "/items", "application/json",
			`{"user":"bob","item":"book"}`, `{"ok":2}`, t0.Add(time.Second))
		m2.Spec.ReqBodyNoise = map[string][]string{"body.user": nil}
		m3 := makeExactHTTPMock("m-hex", http.MethodPost, "127.0.0.1:8097", "/items", "application/json",
			`{"user":"a1b2c3d4","item":"1234"}`, `{"ok":3}`, t0.Add(2*time.Second))
		m3.Spec.ReqBodyNoise = map[string][]string{"body.user": nil, "body.item": nil}

		mm := newStagedMM(t, []*models.Mock{m1, m2, m3}, nil)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-short", Start: t0.Add(-time.Second), End: t0.Add(10 * time.Second)},
		})
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.ServeExactTest("tc-short", []*models.Mock{m1, m2, m3})

		st, body, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/items", "application/json",
				`{"user":"charlie","item":"book"}`))
		if st != http.StatusOK || body != `{"ok":1}` {
			t.Fatalf("short-word/cmp==0 candidate must not overtake m1, got status=%d body=%q", st, body)
		}
	})

	// Embedded RFC3339 fixed timestamp inside a noise-marked prose field must
	// NEVER pass Part B reclaim when its date/time does not move with the clock.
	t.Run("reclaim_rejects_embedded_fixed_rfc3339_timestamp_mismatch", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		mOwn := makeAuditMock("mock-own-emb-ts", "invoice due 2025-01-15T12:00:00Z for customer", "88001", t0, true)
		mm := newStagedMM(t, []*models.Mock{mOwn}, nil)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-emb-ts", Start: t0.Add(-time.Second), End: t0.Add(10 * time.Second)},
		})
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.ServeExactTest("tc-emb-ts", []*models.Mock{mOwn})

		// First call with different words claims mOwn.
		st1, _, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
				fmt.Sprintf(`{"at":"%s","note":"heartbeat 1, trace deadbeef12345678"}`, liveTS1)))
		if st1 != http.StatusOK {
			t.Fatalf("initial steal expected 200, got %d", st1)
		}
		// Second call with matching words but changed fixed RFC3339 timestamp must be refused.
		st2, _, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
				fmt.Sprintf(`{"at":"%s","note":"invoice due 2025-01-16T12:00:00Z for customer"}`, liveTS2)))
		if st2 == http.StatusOK {
			t.Fatalf("changed embedded fixed RFC3339 timestamp must NEVER pass reclaim, got 200")
		}
	})
}

// TestStrictHTTP_BulkSimilarLinesPreservesRecordedOrder verifies that high-
// cardinality generated-text routes (e.g., 200 log/shipping lines differing in
// generated names/months/sessions, or 40 random 3-word phrases) stay in exact
// recorded order even when a live call's generated name or phrase happens to
// collide with a later recording, while fixed-template routes (audit.tx with
// 2 templates and audit.txrandom with 21 repeated heartbeats alongside 40
// random lines) still separate templates by fixed words.
func TestStrictHTTP_BulkSimilarLinesPreservesRecordedOrder(t *testing.T) {
	firstNames := []string{
		"Yasmin", "Igor", "Christian", "Omar", "Sharon", "Miguel", "Eleanor", "Lilian",
		"Aaron", "Adrian", "Beatrice", "Caleb", "Diana", "Edward", "Fiona", "Gabriel",
		"Hannah", "Isaac", "Julia", "Kenneth", "Laura", "Marcus", "Nadia", "Oliver",
		"Patricia", "Quentin", "Rachel", "Samuel", "Tessa", "Ulrich", "Valerie", "Walter",
		"Xavier", "Yolanda", "Zachary", "Ada", "Amy", "Ian", "Leo", "Eva",
		"Arthur", "Bianca", "Cedric", "Daphne", "Elias", "Freya", "Gideon", "Helena",
		"Ivan", "Jasmine", "Kieran", "Lydia", "Martin", "Naomi", "Oscar", "Phoebe",
		"Ruben", "Simone", "Tobias", "Ursula", "Victor", "Wendy", "Yusuf", "Zara",
		"Albert", "Brenda", "Carlos", "Denise", "Ernest", "Felicity", "George", "Harriet",
		"Imran", "Joanna", "Kelvin", "Louise", "Malcolm", "Natalie", "Owen", "Penelope",
		"Rafael", "Sabrina", "Thomas", "Vanessa", "William", "Yvette", "Amina", "Bruno",
		"Clara", "Damian", "Esther", "Francis", "Gloria", "Hector", "Ingrid", "Jonas",
		"Katrina", "Lorenzo", "Miriam", "Nathan", "Ophelia", "Patrick", "Regina", "Stefan",
		"Tabitha", "Ulysses", "Veronica", "Winston", "Ximena", "Yosef", "Alistair", "Bridget",
		"Conrad", "Delilah", "Emilio", "Frances", "Gregory", "Heidi", "Ismael", "Jolene",
		"Konrad", "Lorena", "Matteo", "Noreen", "Orlando", "Priscilla", "Roderick", "Sylvia",
		"Tristan", "Umar", "Vivian", "Wesley", "Xander", "Yael", "Alfonso", "Beatrix",
		"Cyprian", "Desiree", "Ezekiel", "Florian", "Giselle", "Horatio", "Isadora", "Joaquin",
	}
	months := []string{
		"January", "February", "March", "April", "May", "June",
		"July", "August", "September", "October", "November", "December",
	}
	baseT := time.Now().UTC().Add(-2 * time.Minute)
	liveBase := time.Now().UTC()

	newStagedMM := func(t *testing.T, perTest, unfiltered []*models.Mock) *MockManager {
		t.Helper()
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow(perTest, unfiltered, models.BaseTime, baseT.Add(time.Hour))
		return mm
	}

	runBulk := func(t *testing.T, n int, recText func(i int) string, liveText func(i int) string) {
		t.Helper()
		h := httpint.New(zap.NewNop())
		mocks := make([]*models.Mock, 0, n)
		for i := 0; i < n; i++ {
			ts := baseT.Add(time.Duration(i) * time.Millisecond)
			body := fmt.Sprintf(`{"body":%q,"made":%q}`, recText(i), ts.Format(time.RFC3339Nano))
			resp := fmt.Sprintf(`{"id":%d}`, i+1)
			mocks = append(mocks, makeExactHTTPMock(
				fmt.Sprintf("mock-%d", i),
				http.MethodPost, "127.0.0.1:8097", "/events", "application/json",
				body, resp, ts,
			))
		}
		mm := newStagedMM(t, mocks, nil)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-bulk", Start: baseT.Add(-time.Second), End: baseT.Add(time.Minute)},
		})
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.ServeExactTest("tc-bulk", mocks)

		right, wrong, refused := 0, 0, 0
		for i := 0; i < n; i++ {
			ts := liveBase.Add(time.Duration(i) * time.Millisecond)
			body := fmt.Sprintf(`{"body":%q,"made":%q}`, liveText(i), ts.Format(time.RFC3339Nano))
			st, got, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{},
				makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/events", "application/json", body))
			want := fmt.Sprintf(`{"id":%d}`, i+1)
			switch {
			case st != http.StatusOK:
				refused++
			case got == want:
				right++
			default:
				wrong++
			}
		}
		if right != n || wrong != 0 || refused != 0 {
			t.Fatalf("bulk recorded-order mismatch: right=%d/%d wrong=%d refused=%d", right, n, wrong, refused)
		}
	}

	t.Run("bulkloglines200", func(t *testing.T) {
		runBulk(t, 200,
			func(i int) string {
				return fmt.Sprintf("User %s logged in from the mobile app with session r%da%db%d", firstNames[i%len(firstNames)], i, (i*7)%97, (i*13)%89)
			},
			func(i int) string {
				// Shifted name schedule guarantees frequent collisions with later recordings (including index 0 -> index 5).
				return fmt.Sprintf("User %s logged in from the mobile app with session l%dx%dy%d", firstNames[(i+5)%len(firstNames)], i+1000, (i*11)%97, (i*17)%89)
			},
		)
	})

	t.Run("bulklognumber200", func(t *testing.T) {
		runBulk(t, 200,
			func(i int) string {
				return fmt.Sprintf("Import finished for %s, %d rows written to the archive", firstNames[i%len(firstNames)], 10000+i*137)
			},
			func(i int) string {
				return fmt.Sprintf("Import finished for %s, %d rows written to the archive", firstNames[(i+7)%len(firstNames)], 20000+i*193)
			},
		)
	})

	t.Run("bulklogship200", func(t *testing.T) {
		runBulk(t, 200,
			func(i int) string {
				return fmt.Sprintf("Dear %s, thank you for your order %d with our shop. We packed it today and handed it over to the carrier this afternoon. It should reach you on %d %s at the latest.",
					firstNames[i%len(firstNames)], 100000+i*313, 1+(i%28), months[i%len(months)])
			},
			func(i int) string {
				return fmt.Sprintf("Dear %s, thank you for your order %d with our shop. We packed it today and handed it over to the carrier this afternoon. It should reach you on %d %s at the latest.",
					firstNames[(i+9)%len(firstNames)], 500000+i*419, 1+((i+3)%28), months[(i+9)%len(months)])
			},
		)
	})

	t.Run("bulkphrase40", func(t *testing.T) {
		adjs := []string{"Rustic", "Smooth", "Gentle", "Sturdy", "Bright", "Polished", "Woven", "Brushed"}
		mats := []string{"Linen", "Copper", "Glass", "Oak", "Bamboo", "Walnut", "Marble", "Cotton"}
		items := []string{"Shelf", "Blanket", "Bottle", "Clock", "Lantern", "Kettle", "Basket", "Pillow"}
		runBulk(t, 40,
			func(i int) string {
				return fmt.Sprintf("%s %s %s #%d", adjs[i%len(adjs)], mats[(i/len(adjs))%len(mats)], items[(i*3)%len(items)], 100+i)
			},
			func(i int) string {
				// Shifted by 11 so every live phrase collides on its 3-word skeleton
				// (differing only in the trailing number so equal-leaf exact match does not apply).
				j := (i + 11) % 40
				return fmt.Sprintf("%s %s %s #%d", adjs[j%len(adjs)], mats[(j/len(adjs))%len(mats)], items[(j*3)%len(items)], 900+i)
			},
		)
	})

	t.Run("audit_txrandom_61_mocks_heartbeat_still_dominates", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		mocks := make([]*models.Mock, 0, 61)
		// Place a random-word recording FIRST (index 0), followed by 39 more
		// distinct random-word recordings and 21 repeated heartbeat recordings.
		for i := 0; i < 40; i++ {
			ts := baseT.Add(time.Duration(i) * time.Millisecond)
			w1 := fmt.Sprintf("rand%s", firstNames[i%len(firstNames)])
			w2 := fmt.Sprintf("word%s", firstNames[(i+13)%len(firstNames)])
			w3 := fmt.Sprintf("tokn%s", firstNames[(i+29)%len(firstNames)])
			body := fmt.Sprintf(`{"at":%q,"note":"%s %s %s"}`, ts.Format(time.RFC3339Nano), w1, w2, w3)
			mocks = append(mocks, makeExactHTTPMock(
				fmt.Sprintf("rand-%d", i),
				http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
				body, fmt.Sprintf(`{"kind":"rand","id":%d}`, i), ts,
			))
		}
		for i := 0; i < 21; i++ {
			ts := baseT.Add(time.Duration(40+i) * time.Millisecond)
			body := fmt.Sprintf(`{"at":%q,"note":"heartbeat %d, trace %016x"}`, ts.Format(time.RFC3339Nano), i+1, uint64(0x1000+i*17))
			mocks = append(mocks, makeExactHTTPMock(
				fmt.Sprintf("hb-%d", i),
				http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
				body, fmt.Sprintf(`{"kind":"hb","id":%d}`, i), ts,
			))
		}
		mm := newStagedMM(t, mocks, nil)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-audit-rand", Start: baseT.Add(-time.Second), End: baseT.Add(time.Minute)},
		})
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.ServeExactTest("tc-audit-rand", mocks)

		liveBody := fmt.Sprintf(`{"at":%q,"note":"heartbeat 99, trace deadbeefcafebabe"}`, liveBase.Format(time.RFC3339Nano))
		st, got, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json", liveBody))
		if st != http.StatusOK || !strings.Contains(got, `"kind":"hb"`) {
			t.Fatalf("audit.txrandom live heartbeat must still match heartbeat over earlier random line, got status=%d body=%q", st, got)
		}
	})

	t.Run("audit_tx_62_mocks_fixed_templates_still_separate", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		mocks := make([]*models.Mock, 0, 62)
		for i := 0; i < 22; i++ {
			ts := baseT.Add(time.Duration(i) * time.Millisecond)
			body := fmt.Sprintf(`{"at":%q,"note":"heartbeat %d, trace %016x"}`, ts.Format(time.RFC3339Nano), i+1, uint64(0x2000+i*19))
			mocks = append(mocks, makeExactHTTPMock(
				fmt.Sprintf("hb-%d", i),
				http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
				body, fmt.Sprintf(`{"kind":"hb","id":%d}`, i), ts,
			))
		}
		for i := 0; i < 40; i++ {
			ts := baseT.Add(time.Duration(22+i) * time.Millisecond)
			body := fmt.Sprintf(`{"at":%q,"note":"order q%06dq placed, trace %016x"}`, ts.Format(time.RFC3339Nano), i+1, uint64(0x3000+i*23))
			mocks = append(mocks, makeExactHTTPMock(
				fmt.Sprintf("ord-%d", i),
				http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
				body, fmt.Sprintf(`{"kind":"ord","id":%d}`, i), ts,
			))
		}
		mm := newStagedMM(t, mocks, nil)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-audit-tx", Start: baseT.Add(-time.Second), End: baseT.Add(time.Minute)},
		})
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.ServeExactTest("tc-audit-tx", mocks)

		liveOrd := fmt.Sprintf(`{"at":%q,"note":"order q000099q placed, trace 9988776655443322"}`, liveBase.Format(time.RFC3339Nano))
		st, got, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json", liveOrd))
		if st != http.StatusOK || !strings.Contains(got, `"kind":"ord"`) {
			t.Fatalf("audit.tx live order must still match order over earlier heartbeat, got status=%d body=%q", st, got)
		}
	})

	// Non-ExactServing (no mappings.yaml / ServeExactTest not called): shrinking
	// unspent pool tail on Calls 185-200 must keep full-set cardinality so Calls
	// 194-199 never jump out of recorded order when len(unspent) < 8.
	t.Run("non_exact_serving_shrinking_tail_bulklognumber200", func(t *testing.T) {
		const n = 200
		mocks := make([]*models.Mock, 0, n)
		for i := 0; i < n; i++ {
			ts := baseT.Add(time.Duration(i) * time.Millisecond)
			text := fmt.Sprintf("Import finished for %s, %d rows written to the archive", firstNames[i%len(firstNames)], 10000+i*137)
			body := fmt.Sprintf(`{"body":%q,"made":%q}`, text, ts.Format(time.RFC3339Nano))
			mocks = append(mocks, makeDynHTTPMock(
				fmt.Sprintf("mock-ne-%d", i),
				http.MethodPost, "127.0.0.1:8097", "/events", "application/json",
				body, fmt.Sprintf(`{"id":%d}`, i+1), ts,
			))
		}
		h := httpint.New(zap.NewNop())
		mm := newStagedMM(t, mocks, nil)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		wireRecordedAllForTest(mm, mocks)
		right, wrong, refused := 0, 0, 0
		for i := 0; i < n; i++ {
			ts := liveBase.Add(time.Duration(i) * time.Millisecond)
			// Ensure Calls 194-199 collide directly with another remaining tail mock!
			nameIdx := (i + 7) % len(firstNames)
			if i >= 194 && i < 199 {
				nameIdx = (i + 1) % len(firstNames)
			}
			text := fmt.Sprintf("Import finished for %s, %d rows written to the archive", firstNames[nameIdx], 20000+i*193)
			body := fmt.Sprintf(`{"body":%q,"made":%q}`, text, ts.Format(time.RFC3339Nano))
			st, got := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "127.0.0.1:8097", "/events", "application/json", body, nil)
			want := fmt.Sprintf(`{"id":%d}`, i+1)
			switch {
			case st != http.StatusOK:
				refused++
			case got == want:
				right++
			default:
				wrong++
			}
		}
		if right != n || wrong != 0 || refused != 0 {
			t.Fatalf("non-exact shrinking-tail bulklognumber200 mismatch: right=%d/%d wrong=%d refused=%d", right, n, wrong, refused)
		}
	})

	// Mixed own+worker route: open test owns 20 distinct random-prose mocks
	// while the worker pool holds 21 repeated heartbeats. Full-set cardinality
	// sees both own and worker mocks, so a live heartbeat picks a worker
	// heartbeat instead of stealing own mock 0.
	t.Run("mixed_own_random_and_worker_heartbeats_preserves_heartbeat_match", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		ownMocks := make([]*models.Mock, 0, 20)
		for i := 0; i < 20; i++ {
			ts := baseT.Add(time.Duration(i) * time.Millisecond)
			w1 := fmt.Sprintf("ownr%s", firstNames[i%len(firstNames)])
			w2 := fmt.Sprintf("word%s", firstNames[(i+17)%len(firstNames)])
			w3 := fmt.Sprintf("tokn%s", firstNames[(i+31)%len(firstNames)])
			body := fmt.Sprintf(`{"at":%q,"note":"%s %s %s"}`, ts.Format(time.RFC3339Nano), w1, w2, w3)
			ownMocks = append(ownMocks, makeExactHTTPMock(
				fmt.Sprintf("own-rand-%d", i),
				http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
				body, fmt.Sprintf(`{"kind":"own","id":%d}`, i), ts,
			))
		}
		workerMocks := make([]*models.Mock, 0, 21)
		workerNames := make([]string, 0, 21)
		for i := 0; i < 21; i++ {
			ts := baseT.Add(time.Duration(20+i) * time.Millisecond)
			body := fmt.Sprintf(`{"at":%q,"note":"heartbeat %d, trace %016x"}`, ts.Format(time.RFC3339Nano), i+1, uint64(0x4000+i*29))
			wm := makeExactHTTPMock(
				fmt.Sprintf("wrk-hb-%d", i),
				http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json",
				body, fmt.Sprintf(`{"kind":"hb","id":%d}`, i), ts,
			)
			wm.TestModeInfo.Lifetime = models.LifetimeSession
			wm.TestModeInfo.Consume = models.ConsumeReuse
			workerMocks = append(workerMocks, wm)
			workerNames = append(workerNames, wm.Name)
		}
		mm := newStagedMM(t, ownMocks, workerMocks)
		mm.SetPoolNames(workerNames)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-mixed-audit", Start: baseT.Add(-time.Second), End: baseT.Add(time.Minute)},
		})
		mm.ServeExactWorker(workerNames)
		mm.ServeExactTest("tc-mixed-audit", ownMocks)

		liveHB := fmt.Sprintf(`{"at":%q,"note":"heartbeat 99, trace deadbeefcafebabe"}`, liveBase.Format(time.RFC3339Nano))
		st, got, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/audit_log", "application/json", liveHB))
		if st != http.StatusOK || !strings.Contains(got, `"kind":"hb"`) {
			t.Fatalf("live heartbeat must pick worker heartbeat over 20 own random mocks, got status=%d body=%q", st, got)
		}
	})
}
