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
		m1.Spec.ReqBodyNoise = map[string][]string{"user": {"alice"}}
		m2 := makeExactHTTPMock("m-bob", http.MethodPost, "127.0.0.1:8097", "/items", "application/json",
			`{"user":"bob","item":"book"}`, `{"ok":2}`, t0.Add(time.Second))
		m2.Spec.ReqBodyNoise = map[string][]string{"user": {"bob"}}
		m3 := makeExactHTTPMock("m-hex", http.MethodPost, "127.0.0.1:8097", "/items", "application/json",
			`{"user":"a1b2c3d4","item":"1234"}`, `{"ok":3}`, t0.Add(2*time.Second))
		m3.Spec.ReqBodyNoise = map[string][]string{"user": {"a1b2c3d4"}, "item": {"1234"}}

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
