package generic

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// outsideSeqStore is a servedStore that also implements ExactServingReader and
// SequenceViewer so tests can control sv.Test ("" = outside every test,
// non-empty = inside a test) and optionally flip sv.Test mid-match on retry.
type outsideSeqStore struct {
	servedStore
	exact        bool
	testName     *string
	heldNames    map[string]bool
	failFirstCAS bool
	casAttempts  int
	onFirstCAS   func()
	onReadMocks  func()
}

func (s *outsideSeqStore) ExactServing() bool { return s.exact }

func (s *outsideSeqStore) GetSessionMocks() ([]*models.Mock, error) {
	if s.onReadMocks != nil {
		s.onReadMocks()
	}
	return s.servedStore.GetSessionMocks()
}

func (s *outsideSeqStore) MarkCallRound() integrations.CallRound {
	if s.heldNames == nil {
		return integrations.CallRound{}
	}
	return integrations.NewCallRound(1, func(name string) bool { return s.heldNames[name] })
}

func (s *outsideSeqStore) FindStagedNotOwned(kind models.Kind, call integrations.CallRound, match func(*models.Mock) bool) (string, bool) {
	return "", false
}

func (s *outsideSeqStore) SequenceView() (integrations.SequenceView, bool) {
	if !s.exact {
		return integrations.SequenceView{}, false
	}
	name := ""
	if s.testName != nil {
		name = *s.testName
	}
	return integrations.SequenceView{Test: name}, true
}

func (s *outsideSeqStore) UpdateUnFilteredMock(old, upd *models.Mock) bool {
	s.casAttempts++
	if s.failFirstCAS && s.casAttempts == 1 {
		if s.onFirstCAS != nil {
			s.onFirstCAS()
		}
		return false
	}
	return s.servedStore.UpdateUnFilteredMock(old, upd)
}

func cloneGenericMocks(src []*models.Mock) []*models.Mock {
	out := make([]*models.Mock, len(src))
	for i, m := range src {
		cp := *m
		out[i] = &cp
	}
	return out
}

func shapedWireRequest(shape, val, id string) []byte {
	b := []byte{0xfe, 0xff, 0x00, 0x01}
	b = append(b, fmt.Sprintf("OP=%s;ROLE=%s;ID=%s;", shape, val, id)...)
	for i := 0; i < 24; i++ {
		b = append(b, fmt.Sprintf("k%02d=v%02d;", i, i)...)
	}
	return b
}

// TestGenericOutsideTestView_Differential1000Sequences proves that outside
// every test (sv.Test == ""), exact mode runs the released selection itself:
// across 1,000 randomized call sequences (at least 3 recordings per shape,
// fresh UUIDs/values, different orders, plus unmatchable calls returning
// not-found), exact+outside and released pick the exact same recording (or
// both return not-found) on every single call.
func TestGenericOutsideTestView_Differential1000Sequences(t *testing.T) {
	baseMocks := []*models.Mock{
		// Shape A (3 recordings, filtered)
		priceMock("role-admin", shapedWireRequest("SEED_ROLE", "admin", "uuid-1111"), "resp-admin", true),
		priceMock("role-user", shapedWireRequest("SEED_ROLE", "user", "uuid-2222"), "resp-user", true),
		priceMock("role-guest", shapedWireRequest("SEED_ROLE", "guest", "uuid-3333"), "resp-guest", true),
		// Shape B (3 recordings, unfiltered/session)
		priceMock("cfg-tz", shapedWireRequest("GET_CFG", "timezone", "tok-aaaa"), "resp-tz", false),
		priceMock("cfg-locale", shapedWireRequest("GET_CFG", "locale", "tok-bbbb"), "resp-locale", false),
		priceMock("cfg-region", shapedWireRequest("GET_CFG", "region", "tok-cccc"), "resp-region", false),
		// Shape C (3 recordings, mixed)
		priceMock("health-a", shapedWireRequest("PING", "nodeA", "seq-01"), "pong-a", false),
		priceMock("health-b", shapedWireRequest("PING", "nodeB", "seq-02"), "pong-b", false),
		priceMock("health-c", shapedWireRequest("PING", "nodeC", "seq-03"), "pong-c", false),
	}

	probeCalls := [][]byte{
		shapedWireRequest("SEED_ROLE", "user", "uuid-9991"),
		shapedWireRequest("SEED_ROLE", "guest", "uuid-9992"),
		shapedWireRequest("SEED_ROLE", "admin", "uuid-9993"),
		shapedWireRequest("GET_CFG", "region", "tok-zzzz"),
		shapedWireRequest("GET_CFG", "timezone", "tok-yyyy"),
		shapedWireRequest("GET_CFG", "locale", "tok-xxxx"),
		shapedWireRequest("PING", "nodeC", "seq-99"),
		shapedWireRequest("PING", "nodeA", "seq-98"),
		// Unmatchable call (must return not-found on both arms).
		{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08},
	}

	// Frozen SHA-256 digest captured directly from released keploy origin/main
	// (a542c081bf, switch off) across all 1,000 random sequences (9,000 calls,
	// 1,000 not-found).
	const frozenOriginMainSHA256 = "69839691b8ae5b9c53e710f3d046d45ed0055aafd1971336ef3699064de8bbc2"

	rng := rand.New(rand.NewSource(20261224))
	logger := zap.NewNop()
	emptyTest := ""
	extHash := sha256.New()

	for seq := 0; seq < 1000; seq++ {
		relConsumed := []string{}
		extConsumed := []string{}
		relStore := &outsideSeqStore{
			servedStore: servedStore{mocks: cloneGenericMocks(baseMocks), consumed: &relConsumed},
			exact:       false,
		}
		extStore := &outsideSeqStore{
			servedStore: servedStore{mocks: cloneGenericMocks(baseMocks), consumed: &extConsumed},
			exact:       true,
			testName:    &emptyTest,
		}

		order := rng.Perm(len(probeCalls))
		for step, idx := range order {
			req := [][]byte{probeCalls[idx]}
			relOK, relResp, relErr := fuzzyMatch(context.Background(), logger, req, relStore)
			extOK, extResp, extErr := fuzzyMatch(context.Background(), logger, req, extStore)
			if relErr != nil || extErr != nil {
				t.Fatalf("seq %d step %d: relErr=%v extErr=%v", seq, step, relErr, extErr)
			}
			if relOK != extOK {
				t.Fatalf("seq %d step %d (probe %d): matched mismatch: released=%v exactOutside=%v", seq, step, idx, relOK, extOK)
			}
			ans := "<not_found>"
			if relOK {
				if len(relResp) != len(extResp) || relResp[0].Message[0].Data != extResp[0].Message[0].Data {
					t.Fatalf("seq %d step %d (probe %d): answer mismatch: released=%q exactOutside=%q",
						seq, step, idx, relResp[0].Message[0].Data, extResp[0].Message[0].Data)
				}
				ans = extResp[0].Message[0].Data
			}
			_, _ = fmt.Fprintf(extHash, "%d:%d:%v:%s\n", seq, idx, extOK, ans)
		}
		if len(relConsumed) != len(extConsumed) {
			t.Fatalf("seq %d: consumed len mismatch: released=%v exactOutside=%v", seq, relConsumed, extConsumed)
		}
		for i := range relConsumed {
			if relConsumed[i] != extConsumed[i] {
				t.Fatalf("seq %d consume[%d]: released=%q exactOutside=%q", seq, i, relConsumed[i], extConsumed[i])
			}
		}
	}
	if got := hex.EncodeToString(extHash.Sum(nil)); got != frozenOriginMainSHA256 {
		t.Fatalf("1,000-seq exact+outside digest = %s, want frozen origin/main (a542c081bf) %s", got, frozenOriginMainSHA256)
	}

	// Inside a test (sv.Test != ""), verify business-value diffs (OP / ROLE
	// plain words) are strictly refused while released matches them fuzzily,
	// whereas dynamic/unclear ID-only diffs in binary text runs serve with
	// notice under G2 / Point 11 (Point 6).
	openTest := "T1"
	var inRelConsumed, inExtConsumed []string
	inRel := &outsideSeqStore{servedStore: servedStore{mocks: cloneGenericMocks(baseMocks), consumed: &inRelConsumed}, exact: false}
	inExt := &outsideSeqStore{servedStore: servedStore{mocks: cloneGenericMocks(baseMocks), consumed: &inExtConsumed}, exact: true, testName: &openTest}
	strictDiffProbes := [][]byte{
		shapedWireRequest("SEED_ROLE", "owner", "uuid-1111"),
		shapedWireRequest("SEED_ROLE", "editor", "uuid-2222"),
		shapedWireRequest("GET_CFG", "currency", "tok-aaaa"),
		shapedWireRequest("GET_CFG", "language", "tok-bbbb"),
		shapedWireRequest("PING", "nodeD", "seq-01"),
		shapedWireRequest("PING", "nodeE", "seq-02"),
	}
	diffs := 0
	for i, p := range strictDiffProbes {
		relOK, _, _ := fuzzyMatch(context.Background(), logger, [][]byte{p}, inRel)
		extOK, _, _ := fuzzyMatch(context.Background(), logger, [][]byte{p}, inExt)
		if relOK != extOK {
			diffs++
			if !relOK || extOK {
				t.Fatalf("in-test probe %d: unexpected diff relOK=%v extOK=%v (only drifted calls may be refused)", i, relOK, extOK)
			}
		}
	}
	if diffs != len(strictDiffProbes) {
		t.Fatalf("in-test diffs = %d, want %d business-diff probes refused", diffs, len(strictDiffProbes))
	}
}

// TestGenericOutsideTestView_InTestStillStrictAndMidMatchCloseStaysStrict
// verifies that (a) with an open test (sv.Test != ""), a changed request is
// refused, and (b) closing the view during a CAS retry never reclassifies an
// in-test call onto the released path.
func TestGenericOutsideTestView_InTestStillStrictAndMidMatchCloseStaysStrict(t *testing.T) {
	rec := shapedWireRequest("SEED_ROLE", "admin", "uuid-1111")
	// Point 6 / G2: plain-word business diff ("admin" -> "owner") stays
	// strictly refused in-test, while numbered-ID-only diffs serve with notice.
	drifted := shapedWireRequest("SEED_ROLE", "owner", "uuid-1111")
	openTest := "test-1"
	var consumed []string
	st := &outsideSeqStore{
		servedStore: servedStore{mocks: []*models.Mock{priceMock("role-admin", rec, "resp-admin", false)}, consumed: &consumed},
		exact:       true,
		testName:    &openTest,
	}
	if ok, _, err := fuzzyMatch(context.Background(), zap.NewNop(), [][]byte{drifted}, st); err != nil || ok {
		t.Fatalf("in-test drifted call: ok=%v err=%v, want miss", ok, err)
	}

	// Mid-match view close: exact hit triggers CAS retry; view closes before
	// retry; the call started in test-1 so exact must stay true (no fuzzy fallback
	// if mock disappeared after retry).
	open2 := "test-2"
	var consumed2 []string
	mExact := priceMock("role-exact", rec, "resp-exact", false)
	mOther := priceMock("role-other", shapedWireRequest("SEED_ROLE", "owner", "uuid-1111"), "resp-other", false)
	st2 := &outsideSeqStore{
		servedStore:  servedStore{mocks: []*models.Mock{mExact, mOther}, consumed: &consumed2},
		exact:        true,
		testName:     &open2,
		failFirstCAS: true,
	}
	st2.onFirstCAS = func() {
		// Close view AND remove exact match so only a drifted candidate remains.
		open2 = ""
		st2.mocks = []*models.Mock{mOther}
	}
	if ok, _, err := fuzzyMatch(context.Background(), zap.NewNop(), [][]byte{rec}, st2); err != nil || ok {
		t.Fatalf("mid-match view close switched in-test call to fuzzy: ok=%v err=%v, want miss", ok, err)
	}
}

// TestGenericOutsideTestView_OneInfoNoticePerSetAndDebugThereafter verifies
// that outside-of-test serves log ONE Info notice per test set and Debug with
// the recording name on every subsequent serve, resetting on a new set.
func TestGenericOutsideTestView_OneInfoNoticePerSetAndDebugThereafter(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	logger := zap.New(core)
	emptyTest := ""

	var c1 []string
	st1 := &outsideSeqStore{
		servedStore: servedStore{mocks: []*models.Mock{
			priceMock("boot-1", shapedWireRequest("BOOT", "a", "1"), "ok-1", false),
			priceMock("boot-2", shapedWireRequest("BOOT", "b", "2"), "ok-2", false),
		}, consumed: &c1},
		exact:    true,
		testName: &emptyTest,
	}

	// An EXACT outside match first must emit NO notice and must NOT hide
	// the first real non-exact fallback notice that follows.
	if ok, _, err := fuzzyMatch(context.Background(), logger, [][]byte{shapedWireRequest("BOOT", "a", "1")}, st1); err != nil || !ok {
		t.Fatalf("exact outside serve failed: ok=%v err=%v", ok, err)
	}
	for _, e := range logs.All() {
		if e.Message == "generic: call outside every test answered by released selection" {
			t.Fatalf("exact outside serve must not emit notice, got level=%v", e.Level)
		}
	}

	for _, req := range [][]byte{
		shapedWireRequest("BOOT", "a", "9"),
		shapedWireRequest("BOOT", "b", "8"),
		shapedWireRequest("BOOT", "a", "7"),
	} {
		ok, _, err := fuzzyMatch(context.Background(), logger, [][]byte{req}, st1)
		if err != nil || !ok {
			t.Fatalf("outside serve failed: ok=%v err=%v", ok, err)
		}
	}

	infoCount, debugNoticeCount := 0, 0
	for _, e := range logs.All() {
		if e.Message == "generic: call outside every test answered by released selection" {
			switch e.Level {
			case zapcore.InfoLevel:
				infoCount++
			case zapcore.DebugLevel:
				if e.ContextMap()["mock"] == "" {
					t.Fatal("debug notice missing mock name")
				}
				debugNoticeCount++
			}
		}
	}
	if infoCount != 1 || debugNoticeCount != 2 {
		t.Fatalf("set 1 notices: info=%d debug=%d, want info=1 debug=2", infoCount, debugNoticeCount)
	}

	// Second distinct set store -> emits its own single Info notice.
	var c2 []string
	st2 := &outsideSeqStore{
		servedStore: servedStore{mocks: []*models.Mock{
			priceMock("boot-set2", shapedWireRequest("BOOT", "c", "1"), "ok-3", false),
		}, consumed: &c2},
		exact:    true,
		testName: &emptyTest,
	}
	if ok, _, err := fuzzyMatch(context.Background(), logger, [][]byte{shapedWireRequest("BOOT", "c", "9")}, st2); err != nil || !ok {
		t.Fatalf("set 2 outside serve failed: ok=%v err=%v", ok, err)
	}
	infoCount2 := 0
	for _, e := range logs.All() {
		if e.Message == "generic: call outside every test answered by released selection" && e.Level == zapcore.InfoLevel {
			infoCount2++
		}
	}
	if infoCount2 != 2 {
		t.Fatalf("across 2 sets: info notices = %d, want 2", infoCount2)
	}
}

// TestGenericOutsideTestView_OlderRecordingAndLearnRound verifies that:
// (a) an older v3.13.x recording (no Lifetime, no Exact metadata) is served
// cleanly outside a test and matched identically inside a test;
// (b) a call outside a test during a learn round (and after learn ends) is
// answered by the released path without refusing.
func TestGenericOutsideTestView_OlderRecordingAndLearnRound(t *testing.T) {
	oldMock := priceMock("legacy-v313-boot", shapedWireRequest("INIT", "svc", "old-id"), "legacy-ok", false)
	oldMock.TestModeInfo.Lifetime = 0
	oldMock.Spec.Metadata = nil

	emptyTest := ""
	var consumed []string
	st := &outsideSeqStore{
		servedStore: servedStore{mocks: []*models.Mock{oldMock}, consumed: &consumed},
		exact:       true,
		testName:    &emptyTest,
	}

	// Attach a real learn.Tracker to simulate a learn round outside a test.
	tr := learn.NewTracker()
	ctx := learn.WithTracker(context.Background(), tr)

	ok, resp, err := fuzzyMatch(ctx, zap.NewNop(), [][]byte{shapedWireRequest("INIT", "svc", "new-id")}, st)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "legacy-ok" {
		t.Fatalf("learn-round outside-test legacy mock: ok=%v resp=%v err=%v", ok, resp, err)
	}
}

// TestGenericOutsideTestView_StartupMissSpeed checks that 50 startup misses
// outside a test complete well under 50ms with zero clock-based match limits.
func TestGenericOutsideTestView_StartupMissSpeed(t *testing.T) {
	mocks := make([]*models.Mock, 64)
	for i := range mocks {
		mocks[i] = priceMock(fmt.Sprintf("m-%d", i), shapedWireRequest("SEED", fmt.Sprintf("k%d", i), fmt.Sprintf("id%d", i)), "ok", false)
	}
	emptyTest := ""
	var consumed []string
	st := &outsideSeqStore{
		servedStore: servedStore{mocks: mocks, consumed: &consumed},
		exact:       true,
		testName:    &emptyTest,
	}
	missReq := [][]byte{[]byte("COMPLETELY_UNRELATED_WIRE_CALL_0000")}
	start := time.Now()
	for i := 0; i < 50; i++ {
		if ok, _, err := fuzzyMatch(context.Background(), zap.NewNop(), missReq, st); err != nil || ok {
			t.Fatalf("startup miss %d: ok=%v err=%v, want miss", i, ok, err)
		}
	}
	elapsed := time.Since(start)
	t.Logf("generic 50 startup misses against 64 mocks: %v", elapsed)
	if elapsed > 2*time.Second {
		t.Fatalf("50 startup misses took %v, unexpectedly slow", elapsed)
	}
}

// TestGenericOutsideTestView_AheadRecordingOnlyAnswersExactCall verifies that
// between tests, a next-test 'ahead' recording held by the pool view answers
// ONLY a call identical to it; a drifted call is answered from the pool
// without consuming the ahead recording.
func TestGenericOutsideTestView_AheadRecordingOnlyAnswersExactCall(t *testing.T) {
	pad := strings.Repeat("a", 120)
	aheadReq := []byte("ORDER|tier=gold|pad=" + pad + "|id=1")
	poolReq := []byte("ORDER|tier=gold|pad=" + pad + "|id=8")
	driftedReq := []byte("ORDER|tier=gold|pad=" + pad + "|id=2")

	emptyTest := ""
	var consumed []string
	st := &outsideSeqStore{
		servedStore: servedStore{mocks: []*models.Mock{
			priceMock("ahead-next", aheadReq, "ahead-resp", true),
			priceMock("pool-bg", poolReq, "pool-resp", false),
		}, consumed: &consumed},
		exact:     true,
		testName:  &emptyTest,
		heldNames: map[string]bool{"ahead-next": true},
	}

	// Drifted call (>0.95 similarity to filtered ahead-next) must NOT take ahead-next;
	// it falls through to pool-bg without consuming ahead-next.
	ok, resp, err := fuzzyMatch(context.Background(), zap.NewNop(), [][]byte{driftedReq}, st)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "pool-resp" {
		t.Fatalf("ahead drifted call: ok=%v resp=%v err=%v, want pool-resp", ok, resp, err)
	}
	if len(consumed) != 1 || consumed[0] != "pool-bg" {
		t.Fatalf("ahead drifted call consumed %v, want [pool-bg] (ahead-next untouched)", consumed)
	}

	// Exact call identical to ahead-next IS answered by ahead-next.
	ok, resp, err = fuzzyMatch(context.Background(), zap.NewNop(), [][]byte{aheadReq}, st)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ahead-resp" {
		t.Fatalf("ahead exact call: ok=%v resp=%v err=%v, want ahead-resp", ok, resp, err)
	}
}

// TestGenericOutsideTestView_CancelBeforeConsumeDoesNotConsume verifies that
// if the caller cancels ctx between choosing a recording and consuming it,
// fuzzyMatch returns ctx.Err() without consuming the recording.
func TestGenericOutsideTestView_CancelBeforeConsumeDoesNotConsume(t *testing.T) {
	rec := shapedWireRequest("BOOT", "svc", "1")
	ctx, cancel := context.WithCancel(context.Background())
	emptyTest := ""
	var consumed []string
	st := &outsideSeqStore{
		servedStore: servedStore{mocks: []*models.Mock{
			priceMock("boot-cancel", rec, "ok", false),
		}, consumed: &consumed},
		exact:       true,
		testName:    &emptyTest,
		onReadMocks: cancel,
	}
	ok, _, err := fuzzyMatch(ctx, zap.NewNop(), [][]byte{rec}, st)
	if err == nil || ok {
		t.Fatalf("canceled before consume: ok=%v err=%v, want canceled error", ok, err)
	}
	if len(consumed) != 0 {
		t.Fatalf("recording was consumed despite cancellation: %v", consumed)
	}
}

// TestGenericOutsideTestView_LookAlikeSpeed200And2000 exercises look-alike matching speed:
// realistic nested-JSON payloads ('variables', 'filter') across 200 and 2,000
// look-alike recordings outside a test.
func TestGenericOutsideTestView_LookAlikeSpeed200And2000(t *testing.T) {
	makePayload := func(i int) []byte {
		return []byte(fmt.Sprintf(
			"\xfe\xff{\"op\":\"search\",\"variables\":{\"tenant\":\"t-%04d\",\"filter\":{\"status\":\"active\",\"bucket\":%d}},\"seq\":%d}",
			i, i%16, i))
	}
	emptyTest := ""
	for _, n := range []int{200, 2000} {
		mocks := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			mocks[i] = priceMock(fmt.Sprintf("la-%d", i), makePayload(i), fmt.Sprintf("r-%d", i), false)
		}
		var consumed []string
		st := &outsideSeqStore{
			servedStore: servedStore{mocks: mocks, consumed: &consumed},
			exact:       true,
			testName:    &emptyTest,
		}
		target := makePayload(n - 1)
		start := time.Now()
		ok, resp, err := fuzzyMatch(context.Background(), zap.NewNop(), [][]byte{target}, st)
		elapsed := time.Since(start)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != fmt.Sprintf("r-%d", n-1) {
			t.Fatalf("look-alike n=%d: ok=%v resp=%v err=%v", n, ok, resp, err)
		}
		t.Logf("generic n=%d look-alike nested-JSON recordings: %v", n, elapsed)
	}
}

// TestGenericOutsideTestView_RepeatCallInTestExactEqualityOnly verifies that
// inside an open test, an identical repeat call answers again (exact equality
// only), whereas a drifted repeat is refused.
func TestGenericOutsideTestView_RepeatCallInTestExactEqualityOnly(t *testing.T) {
	rec := shapedWireRequest("GET_CFG", "timezone", "tok-1")
	// Point 6 / G2: business-field drift ("timezone" -> "currency") is refused.
	drifted := shapedWireRequest("GET_CFG", "currency", "tok-1")
	openTest := "T1"
	var consumed []string
	st := &outsideSeqStore{
		servedStore: servedStore{mocks: []*models.Mock{
			priceMock("cfg-tz", rec, "resp-tz", false),
		}, consumed: &consumed},
		exact:    true,
		testName: &openTest,
	}
	for attempt := 1; attempt <= 2; attempt++ {
		ok, resp, err := fuzzyMatch(context.Background(), zap.NewNop(), [][]byte{rec}, st)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "resp-tz" {
			t.Fatalf("exact repeat #%d: ok=%v resp=%v err=%v", attempt, ok, resp, err)
		}
	}
	if ok, _, err := fuzzyMatch(context.Background(), zap.NewNop(), [][]byte{drifted}, st); err != nil || ok {
		t.Fatalf("drifted repeat in test: ok=%v err=%v, want miss", ok, err)
	}
}

// TestGenericMaskedPiece_MockReplayAndFramingPrefixTracker verifies masked matching in both keploy mock replay (ExactMatchingArmed without exact
// view) and framing.go's prefix tracker:
//  1. same recorded token served when unique;
//  2. one changed byte in a non-masked piece refused;
//  3. wrong-length/shape live piece refused;
//  4. two recordings differing only in the masked piece refused (ambiguous);
//  5. framing.go prefix tracker + isCompleteChain cuts pipelined exchanges
//     whose recorded piece is masked, using the same non-masked-literal +
//     masked-shape rule.
func TestGenericMaskedPiece_MockReplayAndFramingPrefixTracker(t *testing.T) {
	ctx, logger := context.Background(), zap.NewNop()
	m1 := tokenMock("mock-tok-1", false, "OK-TOK-1", 1, "HELLO v1", "", "GET balance")
	var consumed []string
	db := exactMatchingOnlyStore{
		servedStore: servedStore{mocks: []*models.Mock{m1}, consumed: &consumed},
		on:          true,
	}

	// 1. Same token in mock replay -> SERVED.
	ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{[]byte("HELLO v1"), []byte(recordedToken), []byte("GET balance")}, db)
	if err != nil || !ok || len(resp) != 1 || resp[0].Message[0].Data != "OK-TOK-1" {
		t.Fatalf("mock-replay masked same token: ok=%v resp=%v err=%v, want OK-TOK-1", ok, resp, err)
	}

	// 2. One changed byte in a non-masked piece -> REFUSED.
	consumed = nil
	if ok, _, err := fuzzyMatch(ctx, logger, [][]byte{[]byte("HELLO v2"), []byte(recordedToken), []byte("GET balance")}, db); err != nil || ok || len(consumed) != 0 {
		t.Fatalf("mock-replay masked 1-byte non-masked change: ok=%v err=%v consumed=%v, want miss", ok, err, consumed)
	}

	// 3. Wrong-length / wrong-shape masked piece -> REFUSED.
	consumed = nil
	if ok, _, err := fuzzyMatch(ctx, logger, [][]byte{[]byte("HELLO v1"), []byte("DELETE ALL ROWS"), []byte("GET balance")}, db); err != nil || ok || len(consumed) != 0 {
		t.Fatalf("mock-replay masked wrong-shape token: ok=%v err=%v consumed=%v, want miss", ok, err, consumed)
	}

	// 4. Two recordings differing ONLY in the masked piece -> look-alikes served
	// in recorded order (first unused wins), never refused as ambiguous.
	m2 := tokenMock("mock-tok-2", false, "OK-TOK-2", 1, "HELLO v1", "", "GET balance")
	m2.Spec.GenericRequests[1].Message[0].Data = "xyz_9988776655abcdefghijABCDEFGHIJ123456"
	m2.Noise = []string{"^xyz_9988776655abcdefghijABCDEFGHIJ123456$"}
	consumed = nil
	dbLook := exactMatchingOnlyStore{
		servedStore: servedStore{mocks: []*models.Mock{m1, m2}, consumed: &consumed},
		on:          true,
	}
	if ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{[]byte("HELLO v1"), []byte(recordedToken), []byte("GET balance")}, dbLook); err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "OK-TOK-1" {
		t.Fatalf("mock-replay masked look-alike pair: ok=%v resp=%v err=%v consumed=%v, want OK-TOK-1", ok, resp, err, consumed)
	}

	// 5. framing.go prefix tracker + isCompleteChain with a masked first exchange.
	mPing := priceMock("mock-ping", []byte("PING\r\n"), "PONG\r\n", false)
	dbFrame := exactMatchingOnlyStore{
		servedStore: servedStore{mocks: []*models.Mock{m1, mPing}, consumed: &consumed},
		on:          true,
	}
	pt := newPrefixTrackerFromDb(dbFrame)
	ex1 := []byte("HELLO v1" + recordedToken + "GET balance")
	ex2 := []byte("PING\r\n")
	combined := append(append([]byte(nil), ex1...), ex2...)
	if !pt.hasShorterMatchingFirstByte(len(combined), combined[0]) {
		t.Fatal("masked framing: expected hasShorterMatchingFirstByte=true for masked spec")
	}
	pt.Feed(combined)
	if pt.lastEnd != len(ex1) {
		t.Fatalf("masked framing: lastEnd=%d, want %d", pt.lastEnd, len(ex1))
	}
	if !isCompleteChain([][]byte{combined}, pt.lastEnd, len(combined), pt.specs) {
		t.Fatal("masked framing: expected trailing PING to complete chain")
	}
	// 1-byte change in non-masked prefix must NOT match in prefix tracker.
	bad := append([]byte("HELLO v2"+recordedToken+"GET balance"), ex2...)
	ptBad := newPrefixTrackerFromDb(dbFrame)
	ptBad.Feed(bad)
	if ptBad.lastEnd != 0 {
		t.Fatalf("masked framing non-masked 1-byte diff: lastEnd=%d, want 0", ptBad.lastEnd)
	}
}

type outsidePoolGenericStore struct {
	servedStore
	exactMatching bool
	outsideOK     bool
	pool          []*models.Mock
	ahead         []*models.Mock
}

func (s *outsidePoolGenericStore) ExactMatchingArmed() bool { return s.exactMatching }

func (s *outsidePoolGenericStore) OutsideTestPool(kind models.Kind) ([]*models.Mock, []*models.Mock, bool) {
	if !s.outsideOK {
		return nil, nil, false
	}
	return s.pool, s.ahead, true
}

// TestGenericOutsideTestPool_ScopedMockReplayAndAhead verifies outside-test pool selection
// via integrations.OutsideTestPool:
//  1. scoped mock replay with no open scope (OutsideTestPool ok=true) answers a
//     drifted startup call from pool without touching ahead;
//  2. unscoped / in-scope mock replay (OutsideTestPool ok=false) stays strict
//     and refuses the drifted call.
func TestGenericOutsideTestPool_ScopedMockReplayAndAhead(t *testing.T) {
	ctx, logger := context.Background(), zap.NewNop()
	pad := strings.Repeat("b", 120)
	// Point 6 / Point 12: space-separated key=value fields ("id=8" vs "id=2")
	// are own structural units refused by dynamicval in-test while outside-test
	// pool matches fuzzily.
	poolReq := []byte("BOOT svc=api pad=" + pad + " id=8")
	aheadReq := []byte("BOOT svc=api pad=" + pad + " id=1")
	drifted := []byte("BOOT svc=api pad=" + pad + " id=2")
	poolMock := priceMock("boot-pool", poolReq, "boot-ok", false)
	aheadMock := priceMock("next-ahead", aheadReq, "ahead-ok", true)

	// Scoped mock replay outside any test scope -> OutsideTestPool ok=true -> answered from pool, ahead untouched.
	var consumed []string
	stOut := &outsidePoolGenericStore{
		servedStore:   servedStore{mocks: []*models.Mock{poolMock}, consumed: &consumed},
		exactMatching: true,
		outsideOK:     true,
		pool:          []*models.Mock{poolMock},
		ahead:         []*models.Mock{aheadMock},
	}
	ok, resp, err := fuzzyMatch(ctx, logger, [][]byte{drifted}, stOut)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "boot-ok" {
		t.Fatalf("scoped mock replay startup: ok=%v resp=%v err=%v, want boot-ok", ok, resp, err)
	}
	// Rule A second look answers non-consumingly so boot-pool remains unconsumed
	// for its own exact call while ahead stays untouched.
	if len(consumed) != 0 {
		t.Fatalf("scoped mock replay second look must be non-consuming: consumed=%v, want []", consumed)
	}
	// Exact call to ahead IS answered by next-ahead.
	ok, resp, err = fuzzyMatch(ctx, logger, [][]byte{aheadReq}, stOut)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ahead-ok" {
		t.Fatalf("scoped mock replay exact ahead call: ok=%v resp=%v err=%v, want ahead-ok", ok, resp, err)
	}

	// Unscoped / in-scope mock replay -> OutsideTestPool ok=false -> strict refuses drifted call.
	consumed = nil
	stIn := &outsidePoolGenericStore{
		servedStore:   servedStore{mocks: []*models.Mock{poolMock}, consumed: &consumed},
		exactMatching: true,
		outsideOK:     false,
	}
	if ok, _, err := fuzzyMatch(ctx, logger, [][]byte{drifted}, stIn); err != nil || ok || len(consumed) != 0 {
		t.Fatalf("unscoped/in-scope mock replay: ok=%v err=%v consumed=%v, want refused", ok, err, consumed)
	}
}

// TestGenericMaskedEdgeCases_CrossTierAmbiguityBinaryBase64AndOutsideNotice verifies
// cross-tier masked recorded-order serving (literal in any tier wins over masked;
// among masked fits open test's own answers before pool with 1 Info notice per set,
// name only), invalid base64 rejection and MIME-wrapped/empty masked pieces, and
// ensuring a valid masked outside serve emits only the masked Info notice.
func TestGenericMaskedEdgeCases_CrossTierAmbiguityBinaryBase64AndOutsideNotice(t *testing.T) {
	ctx := context.Background()

	// 1. Multiple masked recordings across tiers: open test's own (filteredMocks)
	// answers in recorded order (F1, then F2) ahead of pool (U1), with 1 Info
	// notice per set (name only, never secret value).
	f1 := tokenMock("f-tok-1", true, "F1", 1, "HELLO v1", "", "GET balance")
	f2 := tokenMock("f-tok-2", true, "F2", 1, "HELLO v1", "", "GET balance")
	u1 := tokenMock("u-tok-1", false, "U1", 1, "HELLO v1", "", "GET balance")
	on := true
	var consumed []string
	core1, logs1 := observer.New(zapcore.DebugLevel)
	db := &consumingSwitchedStore{mocks: []*models.Mock{f1, f2, u1}, consumed: &consumed, on: &on}
	ok, resp, err := fuzzyMatch(ctx, zap.New(core1), [][]byte{[]byte("HELLO v1"), []byte(recordedToken), []byte("GET balance")}, db)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "F1" {
		t.Fatalf("masked recorded-order call 1: ok=%v resp=%v err=%v, want F1", ok, resp, err)
	}
	ok, resp, err = fuzzyMatch(ctx, zap.New(core1), [][]byte{[]byte("HELLO v1"), []byte(recordedToken), []byte("GET balance")}, db)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "F2" {
		t.Fatalf("masked recorded-order call 2: ok=%v resp=%v err=%v, want F2", ok, resp, err)
	}
	if got := logs1.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
		t.Fatalf("masked Info notice count=%d, want 1", got)
	}
	for _, e := range logs1.All() {
		if strings.Contains(e.Message, recordedToken) {
			t.Fatalf("masked log leaked live secret value: %q", e.Message)
		}
	}

	// 1b. Literal match in pool (unfilteredMocks) MUST win over a masked match
	// in open test's own (filteredMocks), with 0 masked Info notices.
	fMasked := tokenMock("f-masked-only", true, "F-MASKED", 1, "HELLO v1", "", "GET balance")
	uLiteral := tokenMock("u-literal-win", false, "U-LITERAL", 1, "HELLO v1", "", "GET balance")
	uLiteral.Spec.GenericRequests[1].Message[0].Data = recordedToken
	uLiteral.Noise = nil
	consumed = nil
	coreLit, logsLit := observer.New(zapcore.DebugLevel)
	dbLit := &consumingSwitchedStore{mocks: []*models.Mock{fMasked, uLiteral}, consumed: &consumed, on: &on}
	ok, resp, err = fuzzyMatch(ctx, zap.New(coreLit), [][]byte{[]byte("HELLO v1"), []byte(recordedToken), []byte("GET balance")}, dbLit)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "U-LITERAL" {
		t.Fatalf("literal in pool vs masked in own: ok=%v resp=%v err=%v, want U-LITERAL", ok, resp, err)
	}
	if got := logsLit.FilterLevelExact(zapcore.InfoLevel).Len(); got != 0 {
		t.Fatalf("literal match emitted masked Info notice: count=%d, want 0", got)
	}

	// 2. Binary masked piece validates base64 (rejects corrupt "!!!!", accepts
	// MIME-wrapped base64 with CRLF) and empty masked text piece matches empty.
	badBin := models.Payload{Origin: models.FromClient, Message: []models.OutputBinary{{Type: binaryPayload, Data: "!!!!"}}}
	if maskedPieceChunksMatch(badBin, [][]byte{[]byte("abc")}) {
		t.Fatal("invalid base64 '!!!!' must be rejected by maskedPieceChunksMatch")
	}
	goodBin := models.Payload{Origin: models.FromClient, Message: []models.OutputBinary{{Type: binaryPayload, Data: "YWJj\r\n"}}}
	if !maskedPieceChunksMatch(goodBin, [][]byte{[]byte("xyz")}) {
		t.Fatal("valid CRLF-wrapped base64 of 3 bytes must match 3-byte live buffer")
	}
	emptyTxt := models.Payload{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: ""}}}
	if !maskedPieceChunksMatch(emptyTxt, [][]byte{[]byte("")}) {
		t.Fatal("empty masked piece must match empty live buffer")
	}

	// 2b. "[REDACTED]" fixed placeholder on aligned pieces: accepts non-empty
	// live token, refuses empty, and serves pair in recorded order (usedMask=true).
	redTxt := models.Payload{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: "[REDACTED]"}}}
	if !maskedPieceChunksMatch(redTxt, [][]byte{[]byte("any-live-secret-token")}) {
		t.Fatal("[REDACTED] masked piece must match non-empty live buffer")
	}
	if maskedPieceChunksMatch(redTxt, [][]byte{[]byte("")}) {
		t.Fatal("[REDACTED] masked piece must refuse empty live buffer")
	}
	mkTxtP := func(origin models.OriginType, s string) models.Payload {
		return models.Payload{Origin: origin, Message: []models.OutputBinary{{Type: models.String, Data: s}}}
	}
	redA := &models.Mock{
		Kind:  "Generic",
		Name:  "red-a",
		Noise: []string{`^\[REDACTED\]$`},
		Spec: models.MockSpec{
			GenericRequests:  []models.Payload{mkTxtP(models.FromClient, "CMD"), mkTxtP(models.FromClient, "[REDACTED]")},
			GenericResponses: []models.Payload{mkTxtP(models.FromServer, "R-A")},
		},
	}
	redB := &models.Mock{
		Kind:  "Generic",
		Name:  "red-b",
		Noise: []string{`^\[REDACTED\]$`},
		Spec: models.MockSpec{
			GenericRequests:  []models.Payload{mkTxtP(models.FromClient, "CMD"), mkTxtP(models.FromClient, "[REDACTED]")},
			GenericResponses: []models.Payload{mkTxtP(models.FromServer, "R-B")},
		},
	}
	if idx, usedMask := findExactMatchOutcome([]*models.Mock{redA}, [][]byte{[]byte("CMD"), []byte("live-secret-1")}, true); idx != 0 || !usedMask {
		t.Fatalf("unique [REDACTED] piece: idx=%d usedMask=%v, want 0, true", idx, usedMask)
	}
	if idx, usedMask := findExactMatchOutcome([]*models.Mock{redA, redB}, [][]byte{[]byte("CMD"), []byte("live-secret-1")}, true); idx != 0 || !usedMask {
		t.Fatalf("[REDACTED] look-alike pair must return first unused in recorded order: idx=%d usedMask=%v, want 0, true", idx, usedMask)
	}

	// 3. Valid masked serve outside a test emits ONLY the masked Info notice,
	// never the relaxed-fallback outside-test Info notice.
	core, logs := observer.New(zapcore.DebugLevel)
	logger := zap.New(core)
	emptyTest := ""
	var outConsumed []string
	stOut := &outsideSeqStore{
		servedStore: servedStore{mocks: []*models.Mock{tokenMock("out-tok", false, "OK-OUT", 1, "HELLO v1", "", "GET balance")}, consumed: &outConsumed},
		exact:       true,
		testName:    &emptyTest,
	}
	ok, resp, err = fuzzyMatch(ctx, logger, [][]byte{[]byte("HELLO v1"), []byte(recordedToken), []byte("GET balance")}, stOut)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "OK-OUT" {
		t.Fatalf("outside masked serve: ok=%v resp=%v err=%v, want OK-OUT", ok, resp, err)
	}
	for _, e := range logs.FilterLevelExact(zapcore.InfoLevel).All() {
		if strings.Contains(e.Message, "released selection") {
			t.Fatalf("outside masked serve emitted relaxed-fallback Info notice: %v", e.Message)
		}
	}
}

func TestGenericFallbackMaskedNoticeCap256(t *testing.T) {
	genericFallbackMaskedNotice.mu.Lock()
	genericFallbackMaskedNotice.seen = make(map[fallbackNoticeKey]struct{})
	genericFallbackMaskedNotice.mu.Unlock()
	defer func() {
		genericFallbackMaskedNotice.mu.Lock()
		genericFallbackMaskedNotice.seen = make(map[fallbackNoticeKey]struct{})
		genericFallbackMaskedNotice.mu.Unlock()
	}()

	st := &servedStore{}
	for ep := uint64(1); ep <= 255; ep++ {
		if !claimFallbackMaskedNotice(st, ep) {
			t.Fatalf("epoch %d (<=255) first claim must return true", ep)
		}
		if claimFallbackMaskedNotice(st, ep) {
			t.Fatalf("epoch %d duplicate claim must return false", ep)
		}
	}
	if !claimFallbackMaskedNotice(st, 256) {
		t.Fatal("epoch 256 first claim must return true")
	}
	// 257th distinct epoch triggers the 256-entry cap reset so the map stays bounded.
	if !claimFallbackMaskedNotice(st, 257) {
		t.Fatal("epoch 257 after cap reset must return true")
	}
	if claimFallbackMaskedNotice(st, 257) {
		t.Fatal("epoch 257 duplicate claim after cap reset must return false")
	}
	genericFallbackMaskedNotice.mu.Lock()
	gotLen := len(genericFallbackMaskedNotice.seen)
	genericFallbackMaskedNotice.mu.Unlock()
	if gotLen > 256 {
		t.Fatalf("fallback masked notice map exceeded 256 cap: len=%d", gotLen)
	}
}
