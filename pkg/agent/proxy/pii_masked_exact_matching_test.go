package proxy

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// TestPIIMaskedAnswer_NeverDisablesExactMatching verifies that serving an
// answer with masked personal-data fields never turns off ExactMatchingArmed,
// integrations.ExactMatching, or outside-recording guards on MockManager,
// heldScope, or scopedMockDb, and never serves another test's row.
func TestPIIMaskedAnswer_NeverDisablesExactMatching(t *testing.T) {
	t0 := time.Now().UTC().Truncate(time.Second)
	recAt := t0.Add(-5 * time.Minute)

	mAns := makeDynHTTPMock("ans-masked-1", http.MethodGet, "api.local", "/v1/me", "", "", `{"email":"Fake.Alice@Example.com"}`, recAt)
	mAns.Spec.Metadata[models.PIIMetadataKey] = "v1:abcd1234"
	mAns.Spec.Metadata[models.PIIFieldsMetadataKey] = "response.body.email"
	mAns.Noise = []string{`^Fake\.Alice@Example\.com$`}

	mOtherTest := makeDynHTTPMock("other-test-cust", http.MethodGet, "api.local", "/v1/orders?customer_id=cust-1500001", "", "", `{"customer":"cust-1500001"}`, recAt.Add(20*time.Second))

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SetExactMatching(true)
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: recAt, End: recAt.Add(10 * time.Second)},
		{TestCase: "test-2", Start: recAt.Add(15 * time.Second), End: recAt.Add(25 * time.Second)},
	})
	wireRecordedAllForTest(mm, []*models.Mock{mAns, mOtherTest})
	mm.SetMocksWithWindow([]*models.Mock{mAns}, []*models.Mock{mOtherTest}, models.BaseTime, recAt.Add(time.Hour))
	mm.ServeExactTest("test-1", []*models.Mock{mAns})

	// Serve the answer-masked mock inside open test-1.
	h := httpint.New(zap.NewNop())
	if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/v1/me", "", "", nil)); st != http.StatusOK {
		t.Fatalf("call 1 masked answer: status=%d, want 200", st)
	}

	// Exact matching must NEVER be switched off by a masked answer.
	if !mm.ExactMatchingArmed() {
		t.Fatalf("MockManager.ExactMatchingArmed() = false after masked answer; want true")
	}
	if !integrations.ExactMatching(mm) {
		t.Fatalf("integrations.ExactMatching(mm) = false after masked answer; want true")
	}
	if mm.ExactMatchingSuppressed() {
		t.Fatalf("MockManager.ExactMatchingSuppressed() = true after masked answer; want false")
	}

	held, release := mm.HoldToRound(integrations.CallRound{})
	defer release()
	if !integrations.ExactMatching(held) {
		t.Fatalf("heldScope ExactMatching = false after masked answer; want true")
	}
	if sup, ok := held.(integrations.ExactMatchingSuppressedReader); ok && sup.ExactMatchingSuppressed() {
		t.Fatalf("heldScope.ExactMatchingSuppressed() = true after masked answer; want false")
	}

	// DynamicValOptions exposes delivered fake matching automatically to every
	// protocol (HTTP, gRPC, HTTP/2, Redis, Generic, MySQL, PostgreSQL, MongoDB)
	// while still refusing clear-text customer IDs.
	dvOpts := integrations.DynamicValOptions(mm, recAt)
	if v, _, _ := dynamicval.MatchFieldValueVerdict("email", "Real.Alice@Corp.com", "Fake.Alice@Example.com", dvOpts); v != dynamicval.VerdictAppMinted {
		t.Fatalf("dynamicval plain delivered fake = %v, want VerdictAppMinted", v)
	}
	if v, _, _ := dynamicval.MatchFieldValueVerdict("email", "real.alice@corp.com", "fake.alice@example.com", dvOpts); v != dynamicval.VerdictAppMinted {
		t.Fatalf("dynamicval lower-cased delivered fake = %v, want VerdictAppMinted", v)
	}
	if v, _, _ := dynamicval.MatchFieldValueVerdict("email_hash", sha256Hex("Real.Alice@Corp.com"), sha256Hex("Fake.Alice@Example.com"), dvOpts); v != dynamicval.VerdictAppMinted {
		t.Fatalf("dynamicval sha256 delivered fake = %v, want VerdictAppMinted", v)
	}
	if v, _, _ := dynamicval.MatchFieldValueVerdict("customer_id", "cust-1001", "cust-1500001", dvOpts); v != dynamicval.VerdictDifferent {
		t.Fatalf("dynamicval recorded clear-text customer_id mismatch = %v, want VerdictDifferent", v)
	}
	if v, _, _ := dynamicval.MatchFieldValueVerdict("customer_id", "cust-1001", "cust-1002", dvOpts); v == dynamicval.VerdictAppMinted {
		t.Fatalf("dynamicval clear-text customer_id mismatch must never return VerdictAppMinted")
	}

	// 1-caller sequential test: first answer masked, then 200 sequential calls
	// for never-recorded customers MUST all refuse, while the open test's own
	// recordings are served once each and refused on any second call.
	mOwnSeq1 := makeDynHTTPMock("own-seq-1", http.MethodGet, "api.local", "/v1/orders?customer_id=cust-own-1", "", "", `{"customer":"cust-own-1"}`, recAt.Add(1*time.Second))
	mOwnSeq2 := makeDynHTTPMock("own-seq-2", http.MethodGet, "api.local", "/v1/orders?customer_id=cust-own-2", "", "", `{"customer":"cust-own-2"}`, recAt.Add(2*time.Second))
	mAnsSeq := makeDynHTTPMock("ans-seq-masked", http.MethodGet, "api.local", "/v1/me", "", "", `{"email":"Fake.Seq@Example.com"}`, recAt)
	mAnsSeq.Spec.Metadata[models.PIIMetadataKey] = "v1:abcd9999"
	mAnsSeq.Spec.Metadata[models.PIIFieldsMetadataKey] = "response.body.email"
	mAnsSeq.Noise = []string{`^Fake\.Seq@Example\.com$`}

	mmSeq := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mmSeq.Close)
	mmSeq.ResetForReplaySession()
	mmSeq.ArmSetFence()
	mmSeq.SetExactMatching(true)
	mmSeq.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-seq-1", Start: recAt, End: recAt.Add(10 * time.Second)},
		{TestCase: "test-seq-2", Start: recAt.Add(15 * time.Second), End: recAt.Add(25 * time.Second)},
	})
	mmSeq.SetMocksWithWindow([]*models.Mock{mAnsSeq, mOwnSeq1, mOwnSeq2}, []*models.Mock{mOtherTest}, models.BaseTime, recAt.Add(time.Hour))
	mmSeq.ServeExactTest("test-seq-1", []*models.Mock{mAnsSeq, mOwnSeq1, mOwnSeq2})

	if st, _, _ := sendDynamicRawHTTP(t, h, mmSeq, makeRawReq(http.MethodGet, "api.local", "/v1/me", "", "", nil)); st != http.StatusOK {
		t.Fatalf("seq masked answer: status=%d, want 200", st)
	}
	// Open test: 200 sequential never-recorded calls may consume at most the
	// open test's own 2 unused same-shape recordings (once each, never another
	// test's recording); all remaining calls must be refused.
	servedNever := 0
	for i := 0; i < 200; i++ {
		if st, b, _ := sendDynamicRawHTTP(t, h, mmSeq, makeRawReq(http.MethodGet, "api.local", fmt.Sprintf("/v1/orders?customer_id=cust-never-%04d", i), "", "", nil)); st == http.StatusOK {
			if strings.Contains(b, "cust-other-999") {
				t.Fatalf("sequential never-recorded call %d leaked foreign test recording: %q", i, b)
			}
			servedNever++
		}
	}
	if servedNever > 2 {
		t.Fatalf("sequential never-recorded calls served %d times, want <= 2 (open test's own unused count)", servedNever)
	}
	if rem, _ := mmSeq.GetPerTestMocksInWindow(); len(rem) != 2-servedNever {
		t.Fatalf("remaining own recordings=%d, want %d", len(rem), 2-servedNever)
	}

	// Between tests (outside open test): never-recorded calls MUST refuse 200/200.
	mmSeq.ServeExactPool("", nil)
	for i := 0; i < 20; i++ {
		if st, b, _ := sendDynamicRawHTTP(t, h, mmSeq, makeRawReq(http.MethodGet, "api.local", fmt.Sprintf("/v1/orders?customer_id=cust-between-%04d", i), "", "", nil)); st == http.StatusOK {
			t.Fatalf("between-tests never-recorded call %d must be refused, got 200 body=%q", i, b)
		}
	}
}

// TestPIIMaskedAnswer_DerivedFakeValuesServedAndClearIDRefused verifies the
// bounded handling when an app reads a fake email from a masked answer and
// sends it back plain, lower-cased, as sha256, in a URL, or cut/truncated,
// while refusing calls that carry a recorded clear-text ID of another row or
// exceed the open test's own recording count.
func TestPIIMaskedAnswer_DerivedFakeValuesServedAndClearIDRefused(t *testing.T) {
	t0 := time.Now().UTC().Truncate(time.Second)
	recAt := t0.Add(-5 * time.Minute)
	fakeEmail := "Fake.Alice@Example.com"
	fakeLower := strings.ToLower(fakeEmail)
	recOrigEmail := "Real.Alice@Corp.com"
	recOrigHash := sha256Hex(recOrigEmail)
	liveFakeHash := sha256Hex(fakeEmail)
	h := httpint.New(zap.NewNop())

	mAns := makeDynHTTPMock("read-user-masked", http.MethodGet, "api.local", "/v1/user", "", "",
		fmt.Sprintf(`{"email":%q}`, fakeEmail), recAt)
	mAns.Spec.Metadata[models.PIIMetadataKey] = "v1:deadbeef"
	mAns.Spec.Metadata[models.PIIFieldsMetadataKey] = "response.body.email"
	mAns.Noise = []string{`^Fake\.Alice@Example\.com$`}

	// 1) Plain fake email sent back (recorded call has original value, unmasked on downstream).
	mPlain := makeDynHTTPMock("dep2-plain", http.MethodPost, "api.local", "/v1/notify-plain", "application/json",
		fmt.Sprintf(`{"email":%q,"kind":"welcome"}`, recOrigEmail), `{"sent":"plain"}`, recAt.Add(1*time.Second))
	// 2) Lower-cased fake email sent back.
	mLower := makeDynHTTPMock("dep2-lower", http.MethodPost, "api.local", "/v1/notify-lower", "application/json",
		fmt.Sprintf(`{"email":%q,"kind":"lower"}`, strings.ToLower(recOrigEmail)), `{"sent":"lower"}`, recAt.Add(2*time.Second))
	// 3) SHA-256 of fake email sent back (unmasked hex digest).
	mHash := makeDynHTTPMock("dep2-sha256", http.MethodPost, "api.local", "/v1/notify-hash", "application/json",
		fmt.Sprintf(`{"email_hash":%q,"kind":"hash"}`, recOrigHash), `{"sent":"sha256"}`, recAt.Add(3*time.Second))
	// 4) Fake email & sha256 in a URL (query and path).
	mURLQuery := makeDynHTTPMock("dep2-url-q", http.MethodGet, "api.local",
		"/v1/profile?email="+url.QueryEscape(recOrigEmail), "", "", `{"profile":"query"}`, recAt.Add(4*time.Second))
	mURLPath := makeDynHTTPMock("dep2-url-p", http.MethodGet, "api.local",
		"/v1/avatar/"+recOrigHash, "", "", `{"avatar":"path"}`, recAt.Add(5*time.Second))
	// 5) Cut/truncated fake email sent back (own unused same-shape fallback, served once).
	mCut := makeDynHTTPMock("dep2-cut", http.MethodPost, "api.local", "/v1/notify-cut", "application/json",
		`{"email_prefix":"Real.Ali","kind":"cut"}`, `{"sent":"cut"}`, recAt.Add(6*time.Second))
	// 6) Clear-text customer ID check: recorded for cust-1001; live call for cust-1002 (recorded elsewhere) must REFUSE.
	mCust1 := makeDynHTTPMock("dep2-cust1", http.MethodPost, "api.local", "/v1/billing", "application/json",
		fmt.Sprintf(`{"customer_id":"cust-1001","email_hash":%q}`, recOrigHash), `{"billed":"cust-1001"}`, recAt.Add(7*time.Second))
	// 7) Distinct route (/orders/123 vs /users/999) and RequestMeaningHeader (GetItem vs PutItem) must NEVER collide.
	mOrders := makeDynHTTPMock("dep2-orders", http.MethodGet, "api.local", "/orders/123", "", "", `{"order":"123"}`, recAt.Add(8*time.Second))
	mRPCGet := makeDynHTTPMock("dep2-rpc-get", http.MethodPost, "api.local", "/rpc", "application/json",
		`{"email_prefix":"Real.Ali"}`, `{"op":"get"}`, recAt.Add(9*time.Second))
	mRPCGet.Spec.HTTPReq.Header["X-Amz-Target"] = "DynamoDB.GetItem"
	// 8) Array-embedded clear-text customer ID must NOT bypass clear-ID guard.
	mArrayCust1 := makeDynHTTPMock("dep2-arr-cust1", http.MethodPost, "api.local", "/v1/search", "application/json",
		`{"filters":[{"value":"cust-1001"}],"ids":["cust-1001"],"email_prefix":"Real.Ali"}`, `{"hits":"cust-1001"}`, recAt.Add(9500*time.Millisecond))

	ownMocks := []*models.Mock{mAns, mPlain, mLower, mHash, mURLQuery, mURLPath, mCut, mCust1, mOrders, mRPCGet, mArrayCust1}
	mCust2OtherTest := makeDynHTTPMock("other-cust2", http.MethodPost, "api.local", "/v1/billing", "application/json",
		fmt.Sprintf(`{"customer_id":"cust-1002","email_hash":%q}`, recOrigHash), `{"billed":"cust-1002"}`, recAt.Add(20*time.Second))
	mArrayCust2OtherTest := makeDynHTTPMock("other-arr-cust2", http.MethodPost, "api.local", "/v1/search", "application/json",
		`{"filters":[{"value":"cust-1002"}],"ids":["cust-1002"],"email_prefix":"Real.Bob"}`, `{"hits":"cust-1002"}`, recAt.Add(21*time.Second))

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SetExactMatching(true)
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: recAt, End: recAt.Add(10 * time.Second)},
		{TestCase: "test-2", Start: recAt.Add(15 * time.Second), End: recAt.Add(25 * time.Second)},
	})
	allMocks := append(append([]*models.Mock(nil), ownMocks...), mCust2OtherTest, mArrayCust2OtherTest)
	wireRecordedAllForTest(mm, allMocks)
	mm.SetMocksWithWindow(ownMocks, []*models.Mock{mCust2OtherTest, mArrayCust2OtherTest}, models.BaseTime, recAt.Add(time.Hour))
	mm.ServeExactTest("test-1", ownMocks)

	// Step 0: serve the masked answer.
	if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/v1/user", "", "", nil)); st != http.StatusOK {
		t.Fatalf("GET /v1/user: status=%d, want 200", st)
	}
	if !mm.ExactMatchingArmed() {
		t.Fatalf("ExactMatchingArmed() dropped to false after masked answer")
	}

	// 1) Plain fake email sent back.
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/notify-plain", "application/json",
		fmt.Sprintf(`{"email":%q,"kind":"welcome"}`, fakeEmail), nil)); st != http.StatusOK || b != `{"sent":"plain"}` {
		t.Fatalf("plain fake email: status=%d body=%q", st, b)
	}
	// 2) Lower-cased fake email sent back.
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/notify-lower", "application/json",
		fmt.Sprintf(`{"email":%q,"kind":"lower"}`, fakeLower), nil)); st != http.StatusOK || b != `{"sent":"lower"}` {
		t.Fatalf("lower-cased fake email: status=%d body=%q", st, b)
	}
	// 3) SHA-256 of fake email sent back (served once, second call refused).
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/notify-hash", "application/json",
		fmt.Sprintf(`{"email_hash":%q,"kind":"hash"}`, liveFakeHash), nil)); st != http.StatusOK || b != `{"sent":"sha256"}` {
		t.Fatalf("sha256 fake email: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/notify-hash", "application/json",
		fmt.Sprintf(`{"email_hash":%q,"kind":"hash"}`, liveFakeHash), nil)); st == http.StatusOK {
		t.Fatalf("second sha256 call after own recording spent must be refused, got 200 body=%q", b)
	}
	// 4) Fake email in URL query & sha256 in URL path.
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local",
		"/v1/profile?email="+url.QueryEscape(fakeEmail), "", "", nil)); st != http.StatusOK || b != `{"profile":"query"}` {
		t.Fatalf("fake email in URL query: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local",
		"/v1/avatar/"+liveFakeHash, "", "", nil)); st != http.StatusOK || b != `{"avatar":"path"}` {
		t.Fatalf("sha256 fake email in URL path: status=%d body=%q", st, b)
	}
	// 5) Cut/truncated fake email sent back (served once, second call refused).
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/notify-cut", "application/json",
		`{"email_prefix":"Fake.Ali","kind":"cut"}`, nil)); st != http.StatusOK || b != `{"sent":"cut"}` {
		t.Fatalf("cut fake email: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/notify-cut", "application/json",
		`{"email_prefix":"Fake.Ali","kind":"cut"}`, nil)); st == http.StatusOK {
		t.Fatalf("second cut call after own recording spent must be refused, got 200 body=%q", b)
	}
	// 6) Clear-text recorded customer ID mismatch (cust-1002 != cust-1001) MUST REFUSE even after masked answer!
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/billing", "application/json",
		fmt.Sprintf(`{"customer_id":"cust-1002","email_hash":%q}`, liveFakeHash), nil)); st == http.StatusOK {
		t.Fatalf("clear-text customer_id cust-1002 must NOT cross-serve cust-1001 or other test, got 200 body=%q", b)
	}
	// 7) Distinct route (/users/999 must NOT steal /orders/123) and RequestMeaningHeader (PutItem must NOT steal GetItem).
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/users/999", "", "", nil)); st == http.StatusOK {
		t.Fatalf("GET /users/999 must NOT steal GET /orders/123 after masked answer, got 200 body=%q", b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/rpc", "application/json",
		`{"email_prefix":"Fake.Ali"}`, map[string]string{"X-Amz-Target": "DynamoDB.PutItem"})); st == http.StatusOK {
		t.Fatalf("X-Amz-Target PutItem must NOT steal GetItem after masked answer, got 200 body=%q", b)
	}
	// 8) Array-embedded recorded clear-text ID (cust-1002 inside filters/ids) MUST REFUSE!
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/search", "application/json",
		`{"filters":[{"value":"cust-1002"}],"ids":["cust-1002"],"email_prefix":"Fake.Ali"}`, nil)); st == http.StatusOK {
		t.Fatalf("array-embedded recorded customer_id cust-1002 must refuse, got 200 body=%q", b)
	}
}

// TestPIIMaskedAnswer_200CallersAndParallelWorkerIsolation verifies:
//   - 200 concurrent callers after an answer-only masked mock never get foreign
//     rows and never double-serve the open test's own recordings;
//   - parallel scopedMockDb workers stay isolated (worker 1 gets delivered
//     fakes while worker 2 has none, and both keep ExactMatchingArmed()==true).
func TestPIIMaskedAnswer_200CallersAndParallelWorkerIsolation(t *testing.T) {
	t0 := time.Now().UTC().Truncate(time.Second)
	recAt := t0.Add(-5 * time.Minute)
	h := httpint.New(zap.NewNop())

	mAns := makeDynHTTPMock("ans-200", http.MethodGet, "api.local", "/v1/me", "", "", `{"email":"Fake.Bob@Example.com"}`, recAt)
	mAns.Spec.Metadata[models.PIIMetadataKey] = "v1:feedface"
	mAns.Spec.Metadata[models.PIIFieldsMetadataKey] = "response.body.email"
	mAns.Noise = []string{`^Fake\.Bob@Example\.com$`}

	mOther := makeDynHTTPMock("other-cust", http.MethodGet, "api.local", "/v1/items?customer_id=cust-999999", "", "", `{"owner":"cust-999999"}`, recAt.Add(30*time.Second))

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SetExactMatching(true)
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: recAt, End: recAt.Add(10 * time.Second)},
		{TestCase: "test-2", Start: recAt.Add(20 * time.Second), End: recAt.Add(40 * time.Second)},
	})
	mm.SetMocksWithWindow([]*models.Mock{mAns}, []*models.Mock{mOther}, models.BaseTime, recAt.Add(time.Hour))
	mm.ServeExactTest("test-1", []*models.Mock{mAns})

	if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/v1/me", "", "", nil)); st != http.StatusOK {
		t.Fatalf("masked answer call failed: %d", st)
	}

	const nCallers = 200
	var wg sync.WaitGroup
	errs := make([]string, nCallers)
	for i := 0; i < nCallers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", fmt.Sprintf("/v1/items?customer_id=never-%04d", idx), "", "", nil))
			if st == http.StatusOK {
				errs[idx] = fmt.Sprintf("caller %d got foreign 200 body=%q", idx, b)
			}
		}(i)
	}
	wg.Wait()
	for _, e := range errs {
		if e != "" {
			t.Fatal(e)
		}
	}

	// Parallel worker isolation on scopedMockDb.
	mmW := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mmW.Close)
	p := &Proxy{logger: zap.NewNop(), mockManager: mmW}
	mW1 := makeDynHTTPMock("w1-pii", http.MethodGet, "api.local", "/v1/me", "", "", `{"email":"Worker1@Example.com"}`, recAt)
	mW1.Spec.Metadata[models.PIIMetadataKey] = "v1:1111"
	mW1.Spec.Metadata[models.PIIFieldsMetadataKey] = "response.body.email"
	mW1.Noise = []string{`^Worker1@Example\.com$`}
	mW1Next := makeDynHTTPMock("w1-next", http.MethodPost, "api.local", "/v1/hash", "application/json",
		fmt.Sprintf(`{"email_hash":%q}`, sha256Hex("RealW1@Corp.com")), `{"ok":"w1"}`, recAt.Add(time.Second))
	mW2Next := makeDynHTTPMock("w2-next", http.MethodPost, "api.local", "/v1/hash", "application/json",
		fmt.Sprintf(`{"email_hash":%q}`, sha256Hex("RealW2@Corp.com")), `{"ok":"w2"}`, recAt.Add(2*time.Second))
	mmW.SetFilteredMocks([]*models.Mock{mW1, mW1Next, mW2Next})
	mmW.SetExactMatching(true)
	mmW.SetMockReplaySession(true)
	p.SetMappedUniverse([]string{mW1.Name, mW1Next.Name, mW2Next.Name})
	p.SetWorkerScope(101, []string{mW1.Name, mW1Next.Name})
	p.SetWorkerScope(202, []string{mW2Next.Name})

	w1 := &scopedMockDb{MockMemDb: mmW, src: p, chain: []uint32{101}}
	w2 := &scopedMockDb{MockMemDb: mmW, src: p, chain: []uint32{202}}
	if st, _, _ := sendDynamicRawHTTP(t, h, w1, makeRawReq(http.MethodGet, "api.local", "/v1/me", "", "", nil)); st != http.StatusOK {
		t.Fatalf("worker 1 masked answer failed: %d", st)
	}
	if !w1.ExactMatchingArmed() || !w2.ExactMatchingArmed() {
		t.Fatalf("both workers must keep ExactMatchingArmed() == true: w1=%v w2=%v", w1.ExactMatchingArmed(), w2.ExactMatchingArmed())
	}
	// Worker 1 can send sha256(Worker1@Example.com) and match its own w1-next.
	if st, b, _ := sendDynamicRawHTTP(t, h, w1, makeRawReq(http.MethodPost, "api.local", "/v1/hash", "application/json",
		fmt.Sprintf(`{"email_hash":%q}`, sha256Hex("Worker1@Example.com")), nil)); st != http.StatusOK || b != `{"ok":"w1"}` {
		t.Fatalf("worker 1 sha256 derived fake: status=%d body=%q", st, b)
	}
	// Worker 2 never got a masked answer -> sending worker 1's derived fake MUST be refused (isolation!).
	if st, b, _ := sendDynamicRawHTTP(t, h, w2, makeRawReq(http.MethodPost, "api.local", "/v1/hash", "application/json",
		fmt.Sprintf(`{"email_hash":%q}`, sha256Hex("Worker1@Example.com")), nil)); st == http.StatusOK {
		t.Fatalf("worker 2 must stay isolated and refuse worker 1's derived fake, got 200 body=%q", b)
	}
}

// TestPIIMaskedAnswer_MissingFieldsClearedByApp_PostClusterStatusShape verifies
// the real-world missing-fields + app-made UUID + equal-read-repeat + notice
// behavior after a masked answer:
//  1. A masked answer rewrites an entity name; the app's follow-up write omits/
//     clears recorded JSON fields (capture_mode, daemonset_enabled) -> served
//     once from the open test's own unused recording, then refused on 2nd call.
//  2. A follow-up write carrying a new app-made UUID in order_id beside a cut
//     phone_last4="8841" -> served once, then refused on 2nd call.
//  3. A follow-up GET with two new app-made UUID path segments + cut query ->
//     served once AND a second identical read finds its own last answer.
func TestPIIMaskedAnswer_MissingFieldsClearedByApp_PostClusterStatusShape(t *testing.T) {
	t0 := time.Now().UTC().Truncate(time.Second)
	recAt := t0.Add(-5 * time.Minute)

	mAns := makeDynHTTPMock("ans-cluster-masked", http.MethodGet, "api.local", "/v1/cluster-owner", "", "",
		`{"name":"FakeClusterOwner","phone":"+1-555-019-8841"}`, recAt)
	mAns.Spec.Metadata[models.PIIMetadataKey] = "v1:cafe0001"
	mAns.Spec.Metadata[models.PIIFieldsMetadataKey] = "response.body.name,response.body.phone"
	mAns.Noise = []string{`^FakeClusterOwner$`, `^\+1-555-019-8841$`}

	mStatusOwn := makeDynHTTPMock("own-cluster-status", http.MethodPost, "api.local", "/v1/cluster-status", "application/json",
		`{"cluster_id":"c-1","status":"ready","capture_mode":"ebpf","daemonset_enabled":true}`,
		`{"ok":"cluster-status-updated"}`, recAt.Add(time.Second))
	mStatusOther := makeDynHTTPMock("other-cluster-status", http.MethodPost, "api.local", "/v1/cluster-status", "application/json",
		`{"cluster_id":"c-other-2","status":"ready","capture_mode":"ebpf","daemonset_enabled":true}`,
		`{"ok":"foreign-cluster"}`, recAt.Add(20*time.Second))

	mOrderUUID := makeDynHTTPMock("own-order-uuid", http.MethodPost, "api.local", "/v1/notify-order", "application/json",
		`{"order_id":"550e8400-e29b-41d4-a716-446655440000","phone_last4":"1234"}`,
		`{"ok":"order-notified"}`, recAt.Add(2*time.Second))

	mTwoUUIDRead := makeDynHTTPMock("own-two-uuid-read", http.MethodGet, "api.local",
		"/users/550e8400-e29b-41d4-a716-446655440000/orders/6ba7b810-9dad-41d1-80b4-00c04fd430c8?prefix=RealOwn", "", "",
		`{"ok":"two-uuid-read"}`, recAt.Add(3*time.Second))

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SetExactMatching(true)
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: recAt, End: recAt.Add(10 * time.Second)},
		{TestCase: "test-2", Start: recAt.Add(15 * time.Second), End: recAt.Add(25 * time.Second)},
	})
	own := []*models.Mock{mAns, mStatusOwn, mOrderUUID, mTwoUUIDRead}
	wireRecordedAllForTest(mm, append(append([]*models.Mock(nil), own...), mStatusOther))
	mm.SetMocksWithWindow(own, []*models.Mock{mStatusOther}, models.BaseTime, recAt.Add(time.Hour))
	mm.ServeExactTest("test-1", own)

	h := httpint.New(zap.NewNop())

	// Serve masked answer first.
	if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/v1/cluster-owner", "", "", nil)); st != http.StatusOK {
		t.Fatalf("masked answer status=%d, want 200", st)
	}

	// 1a. Foreign recorded cluster_id with cleared fields MUST REFUSE.
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/cluster-status", "application/json",
		`{"cluster_id":"c-other-2","status":"ready"}`, nil)); st == http.StatusOK {
		t.Fatalf("foreign cluster_id with cleared fields must refuse, got 200 body=%q", b)
	}

	// 1b. Own cluster_id with capture_mode & daemonset_enabled CLEARED/OMITTED
	// -> 1st call SERVED (200), 2nd call REFUSED (502).
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/cluster-status", "application/json",
		`{"cluster_id":"c-1","status":"ready"}`, nil)); st != http.StatusOK || b != `{"ok":"cluster-status-updated"}` {
		t.Fatalf("missing/cleared fields call 1: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/cluster-status", "application/json",
		`{"cluster_id":"c-1","status":"ready"}`, nil)); st == http.StatusOK {
		t.Fatalf("missing/cleared fields call 2 must refuse, got 200 body=%q", b)
	}

	// 2. App-made new UUID in order_id beside cut phone_last4="8841"
	// -> 1st call SERVED (200), 2nd call REFUSED (502).
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/notify-order", "application/json",
		`{"order_id":"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d","phone_last4":"8841"}`, nil)); st != http.StatusOK || b != `{"ok":"order-notified"}` {
		t.Fatalf("new UUID order_id + cut phone_last4 call 1: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/notify-order", "application/json",
		`{"order_id":"1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed","phone_last4":"8841"}`, nil)); st == http.StatusOK {
		t.Fatalf("new UUID order_id + cut phone_last4 call 2 must refuse, got 200 body=%q", b)
	}

	// 3. Two new app-made UUID path segments + cut query: 1st call SERVED,
	// AND 2nd identical read finds its own last answer via recordLiveServedRead.
	twoUUIDPath := "/users/9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d/orders/1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed?prefix=FakeClu"
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", twoUUIDPath, "", "", nil)); st != http.StatusOK || b != `{"ok":"two-uuid-read"}` {
		t.Fatalf("two-UUID path + cut query read 1: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", twoUUIDPath, "", "", nil)); st != http.StatusOK || b != `{"ok":"two-uuid-read"}` {
		t.Fatalf("identical repeat read after fallback must return its own last answer, got status=%d body=%q", st, b)
	}
}
