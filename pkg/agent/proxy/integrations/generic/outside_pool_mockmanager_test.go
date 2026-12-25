package generic_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/agent/starts"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func mkGenericMock(name string, req []byte, resp string, lifetime models.Lifetime, metaLifetime string, filtered bool, ts time.Time) *models.Mock {
	meta := map[string]string{"type": "mocks"}
	if metaLifetime != "" {
		meta["lifetime"] = metaLifetime
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.GENERIC,
		Name:    name,
		Spec: models.MockSpec{
			Metadata:         meta,
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			GenericRequests: []models.Payload{{
				Origin:  models.FromClient,
				Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}},
			}},
			GenericResponses: []models.Payload{{
				Origin:  models.FromServer,
				Message: []models.OutputBinary{{Type: models.String, Data: resp}},
			}},
		},
		TestModeInfo: models.TestModeInfo{
			IsFiltered: filtered,
			Lifetime:   lifetime,
		},
	}
}

func cloneGenericPool(src []*models.Mock) []*models.Mock {
	out := make([]*models.Mock, len(src))
	for i, m := range src {
		cp := *m
		cp.Spec.Metadata = make(map[string]string, len(m.Spec.Metadata))
		for k, v := range m.Spec.Metadata {
			cp.Spec.Metadata[k] = v
		}
		cp.Spec.GenericRequests = append([]models.Payload(nil), m.Spec.GenericRequests...)
		cp.Spec.GenericResponses = append([]models.Payload(nil), m.Spec.GenericResponses...)
		out[i] = &cp
	}
	return out
}

// TestGenericOutsideTestPool_RealMockManager_StartupAndScopedMockReplay verifies
// outside-test pool consumption on the real proxy.MockManager:
//   - app start: at app start before test 1 (ServeExactPool), OutsideTestPool returns
//     LifetimePerTest mocks from m.filtered and startup mocks from m.startup;
//     fuzzyMatch consumes them cleanly via DeleteFilteredMock/UpdateUnFilteredMock
//     without busy-looping.
//   - scoped mock replay: in scoped keploy mock replay outside any scope (SetExactMatching +
//     SetScopedSuite, v == nil), OutsideTestPool returns filtered + startup
//     mocks and fuzzyMatch serves & consumes them cleanly without busy-looping.
func TestGenericOutsideTestPool_RealMockManager_StartupAndScopedMockReplay(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	logger := zap.NewNop()
	t0 := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)

	// 1. App start before test 1 under ServeExactPool with a LifetimePerTest
	// mock living in m.filtered and a startup mock in m.startup.
	mmStartup := proxy.NewMockManager(nil, nil, logger)
	defer mmStartup.Close()
	ptMock := mkGenericMock("later-test-pt", []byte("BOOT|svc=orders|step=1"), "pt-resp", models.LifetimePerTest, "per-test", true, t0.Add(10*time.Second))
	bootMock := mkGenericMock("boot-startup", []byte("INIT|svc=orders|ver=1"), "boot-resp", models.LifetimeSession, "session", false, t0)
	mmStartup.SetMocksWithWindow([]*models.Mock{ptMock}, []*models.Mock{bootMock}, models.BaseTime, t0.Add(time.Hour))
	mmStartup.ServeExactPool(models.PoolKeyNone, []string{bootMock.Name})

	ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("BOOT|svc=orders|step=1")}, mmStartup)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "pt-resp" {
		t.Fatalf("app-start real MockManager LifetimePerTest: ok=%v resp=%v err=%v, want pt-resp", ok, resp, err)
	}
	ok, resp, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("INIT|svc=orders|ver=1")}, mmStartup)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "boot-resp" {
		t.Fatalf("app-start real MockManager startup: ok=%v resp=%v err=%v, want boot-resp", ok, resp, err)
	}

	// 2. Scoped SDK mock replay outside any scope (v == nil) with
	// LifetimePerTest in m.filtered + startup in m.startup.
	mmScoped := proxy.NewMockManager(nil, nil, logger)
	defer mmScoped.Close()
	pt19 := mkGenericMock("scoped-pt", []byte("PING|node=alpha|v=1"), "scoped-pt-resp", models.LifetimePerTest, "per-test", true, t0.Add(5*time.Second))
	boot19 := mkGenericMock("scoped-boot", []byte("HELLO|node=alpha|v=1"), "scoped-boot-resp", models.LifetimeSession, "session", false, t0)
	mmScoped.SetMocksWithWindow([]*models.Mock{pt19}, []*models.Mock{boot19}, models.BaseTime, t0.Add(time.Hour))
	mmScoped.SetExactMatching(true)
	mmScoped.SetScopedSuite(true)

	ok, resp, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("PING|node=alpha|v=1")}, mmScoped)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "scoped-pt-resp" {
		t.Fatalf("scoped mock replay real MockManager LifetimePerTest: ok=%v resp=%v err=%v, want scoped-pt-resp", ok, resp, err)
	}
	ok, resp, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("HELLO|node=alpha|v=1")}, mmScoped)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "scoped-boot-resp" {
		t.Fatalf("scoped mock replay startup: ok=%v resp=%v err=%v, want scoped-boot-resp", ok, resp, err)
	}

	// 3. Startup-only reusable session mock placed exclusively in m.startup via
	// SetMocksWithWindowThreeTier under scoped mock replay (ExactServing=false,
	// ExactMatching=true): must be served cleanly on repeated calls without
	// missing or spinning, and next-test masked ahead recordings must NOT be
	// stolen by non-exact background calls.
	mm3 := proxy.NewMockManager(nil, nil, logger)
	defer mm3.Close()
	startupOnly := mkGenericMock("startup-tier-only", []byte("INIT_TIER3|svc=edge"), "tier3-ok", models.LifetimeSession, "session", false, t0)
	mm3.SetMocksWithWindowThreeTier(nil, nil, []*models.Mock{startupOnly}, t0, t0.Add(time.Hour))
	mm3.SetExactMatching(true)
	mm3.SetScopedSuite(true)

	for i := 0; i < 2; i++ {
		ok, resp, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("INIT_TIER3|svc=edge")}, mm3)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "tier3-ok" {
			t.Fatalf("startup-only three-tier mock call #%d: ok=%v resp=%v err=%v, want tier3-ok", i+1, ok, resp, err)
		}
	}

	// Next-test ahead recording with mock.Noise (both text and binary masked
	// pieces) must NEVER be stolen by a non-exact call arriving between tests
	// (only literal byte-for-byte equality wins).
	mmAhead := proxy.NewMockManager(nil, nil, logger)
	defer mmAhead.Close()
	aheadMasked := mkGenericMock("ahead-masked-next", []byte("AUTH|tok=lse_6754647392hwnlvgduizUSSJRYLUFX581872"), "ahead-secret-resp", models.LifetimePerTest, "per-test", true, t0.Add(10*time.Second))
	aheadMasked.Spec.GenericRequests[0].Message[0] = models.OutputBinary{Type: models.String, Data: "AUTH|tok=lse_6754647392hwnlvgduizUSSJRYLUFX581872"}
	aheadMasked.Noise = []string{`^AUTH\|tok=lse_6754647392hwnlvgduizUSSJRYLUFX581872$`}
	aheadBinMasked := mkGenericMock("ahead-bin-masked-next", []byte("BIN_SECRET_123456"), "ahead-bin-resp", models.LifetimePerTest, "per-test", true, t0.Add(11*time.Second))
	aheadBinMasked.Noise = []string{"^" + aheadBinMasked.Spec.GenericRequests[0].Message[0].Data + "$"}
	bgPool := mkGenericMock("bg-pool-auth", []byte("AUTH|tok=background_pool_default_token_1234567890"), "bg-pool-resp", models.LifetimeSession, "session", false, t0)
	mmAhead.SetMocksWithWindow([]*models.Mock{aheadMasked, aheadBinMasked}, []*models.Mock{bgPool}, models.BaseTime, t0.Add(time.Hour))
	mmAhead.ServeExactPool(models.PoolKeyNone, []string{bgPool.Name}, aheadMasked, aheadBinMasked)

	// Different token with identical length/shape must NOT steal aheadMasked.
	ok, resp, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("AUTH|tok=ghp_aB3dE5fG7hJ9kL1mN3pQ5rS7tU9vW1xY3zA5")}, mmAhead)
	if err != nil || (ok && len(resp) > 0 && resp[0].Message[0].Data == "ahead-secret-resp") {
		t.Fatalf("masked text ahead recording was stolen by non-exact call: ok=%v resp=%v err=%v", ok, resp, err)
	}
	// Different binary frame with identical byte length must NOT steal aheadBinMasked.
	ok, resp, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("BIN_OTHER__999999")}, mmAhead)
	if err != nil || (ok && len(resp) > 0 && resp[0].Message[0].Data == "ahead-bin-resp") {
		t.Fatalf("masked binary ahead recording was stolen by non-exact call: ok=%v resp=%v err=%v", ok, resp, err)
	}
	// Literal byte-for-byte match still answers from aheadMasked.
	ok, resp, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("AUTH|tok=lse_6754647392hwnlvgduizUSSJRYLUFX581872")}, mmAhead)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ahead-secret-resp" {
		t.Fatalf("literal exact ahead call: ok=%v resp=%v err=%v, want ahead-secret-resp", ok, resp, err)
	}
}

// frozenGenericRealMockManagerMainSHA256 is the SHA-256 digest captured from
// unmodified released origin/main (a542c081bf, switch off) across 1,000 random
// sequences on a real proxy.MockManager with a mixed corpus of consumable
// per-test, startup, reusable session, and next-test recordings + unmatchable calls.
const frozenGenericRealMockManagerMainSHA256 = "94872fffff84067393c23695cd192b81d686a2279d603bda5621feef83f753d3"

// TestGenericOutsideTestPool_Differential1000Sequences_MixedCorpus runs 1,000
// random call sequences on a real proxy.MockManager comparing OutsideTestPool
// against the frozen unmodified released origin/main (a542c081bf) oracle with
// per-test, startup, reusable session, and unmatchable calls.
func TestGenericOutsideTestPool_Differential1000Sequences_MixedCorpus(t *testing.T) {
	ctx, logger := context.Background(), zap.NewNop()
	t0 := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)

	pad := "tok01 tok02 tok03 tok04 tok05 tok06 tok07 tok08 tok09 tok10 tok11 tok12 tok13 tok14 tok15 tok16"
	baseMocks := []*models.Mock{
		mkGenericMock("pt-order-1", []byte("ORDER tier gold "+pad+" id 1"), "pt-order-1-resp", models.LifetimePerTest, "per-test", true, t0.Add(10*time.Second)),
		mkGenericMock("pt-order-2", []byte("ORDER tier silver "+pad+" id 2"), "pt-order-2-resp", models.LifetimePerTest, "per-test", true, t0.Add(11*time.Second)),
		mkGenericMock("pt-ship-1", []byte("SHIP zone us "+pad+" id 1"), "pt-ship-1-resp", models.LifetimePerTest, "per-test", true, t0.Add(12*time.Second)),
		mkGenericMock("startup-boot", []byte("BOOT svc gateway "+pad+" v 1"), "startup-boot-resp", models.LifetimeSession, "session", false, t0),
		mkGenericMock("session-health", []byte("HEALTH svc gateway "+pad+" v 1"), "session-health-resp", models.LifetimeSession, "session", false, t0.Add(1*time.Second)),
		mkGenericMock("session-cfg", []byte("CONFIG svc gateway "+pad+" v 1"), "session-cfg-resp", models.LifetimeSession, "session", false, t0.Add(2*time.Second)),
	}
	probes := [][]byte{
		[]byte("ORDER tier gold " + pad + " id 1"),   // exact pt-order-1 (consumed -> IsFiltered false)
		[]byte("ORDER tier gold " + pad + " id 9"),   // drifted pt-order-1 (>0.9 fuzzy)
		[]byte("ORDER tier silver " + pad + " id 2"), // exact pt-order-2
		[]byte("SHIP zone us " + pad + " id 1"),      // exact pt-ship-1
		[]byte("BOOT svc gateway " + pad + " v 1"),   // startup exact
		[]byte("BOOT svc gateway " + pad + " v 2"),   // startup drifted
		[]byte("HEALTH svc gateway " + pad + " v 1"), // reusable session exact
		[]byte("CONFIG svc gateway " + pad + " v 9"), // reusable session drifted
		[]byte("UNMATCHABLE_XYZ_NO_OVERLAP_0000"),    // not found
	}

	poolNames := make([]string, len(baseMocks))
	for i, m := range baseMocks {
		poolNames[i] = m.Name
	}

	rng := rand.New(rand.NewSource(20261224))
	digest := sha256.New()
	notFound := 0
	consumedPerTest := 0
	for seq := 0; seq < 1000; seq++ {
		mm := proxy.NewMockManager(nil, nil, logger)
		mm.SetMocksWithWindow(nil, cloneGenericPool(baseMocks), models.BaseTime, t0.Add(time.Hour))
		// App-start outside-test mode via ServeExactPool (real OutsideTestPool).
		mm.ServeExactPool(models.PoolKeyNone, poolNames)

		for step := 0; step < 9; step++ {
			pIdx := rng.Intn(len(probes))
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{probes[pIdx]}, mm)
			if err != nil {
				t.Fatalf("seq %d step %d: err=%v", seq, step, err)
			}
			ans := "<not-found>"
			if ok && len(resp) > 0 && len(resp[0].Message) > 0 {
				ans = resp[0].Message[0].Data
				if ans == "pt-order-1-resp" || ans == "pt-order-2-resp" || ans == "pt-ship-1-resp" {
					consumedPerTest++
				}
			} else {
				notFound++
			}
			_, _ = fmt.Fprintf(digest, "%d:%d:%d:%v:%s\n", seq, step, pIdx, ok, ans)
		}
		mm.Close()
	}
	gotDigest := hex.EncodeToString(digest.Sum(nil))
	if notFound == 0 || consumedPerTest == 0 {
		t.Fatalf("mixed corpus check failed: notFound=%d consumedPerTest=%d", notFound, consumedPerTest)
	}
	if gotDigest != frozenGenericRealMockManagerMainSHA256 {
		t.Fatalf("real MockManager mixed-corpus digest mismatch: got %s, want frozen origin/main %s", gotDigest, frozenGenericRealMockManagerMainSHA256)
	}

	// Verify between-tests: startup mock restored across stagings,
	// and ahead mock (held for next test) answers ONLY exact call, never drifted.
	mmBetween := proxy.NewMockManager(nil, nil, logger)
	defer mmBetween.Close()
	aheadMock := mkGenericMock("ahead-next-t2", []byte("NEXT tier vip "+pad+" id 1"), "ahead-resp", models.LifetimePerTest, "per-test", true, t0.Add(20*time.Second))
	poolBg := mkGenericMock("pool-bg-vip", []byte("NEXT tier vip "+pad+" id 8"), "pool-bg-resp", models.LifetimeSession, "session", false, t0.Add(2*time.Second))
	boot := mkGenericMock("boot-restore", []byte("BOOT svc api "+pad+" v 1"), "boot-restore-resp", models.LifetimeSession, "session", false, t0)
	mmBetween.SetMocksWithWindow([]*models.Mock{aheadMock}, []*models.Mock{boot, poolBg}, models.BaseTime, t0.Add(time.Hour))
	mmBetween.ServeExactPool(models.PoolKeyNone, []string{boot.Name, poolBg.Name}, aheadMock)

	// Drifted call near ahead-next-t2 must NOT consume ahead-next-t2; answered from pool-bg-vip.
	ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("NEXT tier vip " + pad + " id 2")}, mmBetween)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "pool-bg-resp" {
		t.Fatalf("between-tests drifted call: ok=%v resp=%v err=%v, want pool-bg-resp", ok, resp, err)
	}
	// Exact call to ahead-next-t2 IS answered by ahead-next-t2.
	ok, resp, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("NEXT tier vip " + pad + " id 1")}, mmBetween)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "ahead-resp" {
		t.Fatalf("between-tests exact ahead call: ok=%v resp=%v err=%v, want ahead-resp", ok, resp, err)
	}
	// Startup mock served at boot, then restored on next staging.
	ok, resp, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("BOOT svc api " + pad + " v 1")}, mmBetween)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "boot-restore-resp" {
		t.Fatalf("boot call: ok=%v resp=%v err=%v, want boot-restore-resp", ok, resp, err)
	}
	mmBetween.ServeExactPool(models.PoolKeyNone, []string{boot.Name, poolBg.Name})
	ok, resp, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("BOOT svc api " + pad + " v 1")}, mmBetween)
	if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "boot-restore-resp" {
		t.Fatalf("restored startup call between tests: ok=%v resp=%v err=%v, want boot-restore-resp", ok, resp, err)
	}
}

// TestGenericRealMockManager_OutsidePoolConsumeOnceRevisionStableAndStrictContent
// verifies on the real proxy.MockManager:
//  1. Outside a test via keeping doors (UpdateUnFilteredMock / MarkMockAsUsed),
//     3 recorded polls answer 10 replay polls in recorded order with the last
//     answer repeating (poll-1, poll-2, poll-3, poll-3 x 7), and store
//     OutsidePoolRevision stays constant across all 10 calls.
//  2. Under exact matching, changed content under an equal key/command is
//     compared strictly and refused rather than served silently.
//  3. Restaging a new test set resets the per-set outside-notice state (verified
//     with an observed logger) and advances OutsidePoolRevision cleanly.
func TestGenericRealMockManager_OutsidePoolConsumeOnceRevisionStableAndStrictContent(t *testing.T) {
	ctx, logger := context.Background(), zap.NewNop()
	t0 := time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)

	// 1: 3 recorded polls -> 10 replay polls outside a test: all 10 answered
	// in recorded order, last answer repeats, OutsidePoolRevision stays stable.
	mm := proxy.NewMockManager(nil, nil, logger)
	defer mm.Close()
	p1 := mkGenericMock("boot-poll-1", []byte("POLL flags:checkout"), "poll-1", models.LifetimePerTest, "per-test", true, t0)
	p2 := mkGenericMock("boot-poll-2", []byte("POLL flags:checkout"), "poll-2", models.LifetimePerTest, "per-test", true, t0.Add(time.Millisecond))
	p3 := mkGenericMock("boot-poll-3", []byte("POLL flags:checkout"), "poll-3", models.LifetimePerTest, "per-test", true, t0.Add(2*time.Millisecond))
	mm.SetMocksWithWindow(nil, []*models.Mock{p1, p2, p3}, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{p1.Name, p2.Name, p3.Name})

	rev0, hasRev := integrations.OutsidePoolRevision(mm, models.GENERIC)
	if !hasRev {
		t.Fatal("real MockManager must implement OutsidePoolRevisionReader")
	}
	wantPolls := []string{"poll-1", "poll-2", "poll-3", "poll-3", "poll-3", "poll-3", "poll-3", "poll-3", "poll-3", "poll-3"}
	for i, want := range wantPolls {
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("POLL flags:checkout")}, mm)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want {
			t.Fatalf("outside poll %d: ok=%v resp=%v err=%v, want %s", i+1, ok, resp, err, want)
		}
		if revNow, _ := integrations.OutsidePoolRevision(mm, models.GENERIC); revNow != rev0 {
			t.Fatalf("OutsidePoolRevision changed on poll %d: %d -> %d (must stay stable)", i+1, rev0, revNow)
		}
	}
	if builds := generic.OutsideCacheBuildsForTest(mm); builds != 1 {
		t.Fatalf("generic outside cache builds across 10 start-up polls = %d, want 1", builds)
	}
	// Enter test-1 and return to the gap: all 4 gap polls must repeat poll-3
	// (never backwards 3, 2, 1, 1) with exactly 1 cache refresh for the gap.
	mm.ServeExactTest("test-1", nil)
	mm.ServeExactPool(models.PoolKeyNone, []string{p1.Name, p2.Name, p3.Name})
	for i := 0; i < 4; i++ {
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("POLL flags:checkout")}, mm)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "poll-3" {
			t.Fatalf("gap poll %d after test-1: ok=%v resp=%v err=%v, want poll-3", i+1, ok, resp, err)
		}
	}
	if builds := generic.OutsideCacheBuildsForTest(mm); builds != 2 {
		t.Fatalf("generic outside cache builds after entering gap = %d, want 2", builds)
	}

	// 2: Strict content compare under equal key/command in exact mode.
	mmExact := proxy.NewMockManager(nil, nil, logger)
	defer mmExact.Close()
	kv := mkGenericMock("kv-set", []byte("SET acct:42 value_alpha"), "OK", models.LifetimeSession, "session", false, t0)
	js := mkGenericMock("json-key", []byte(`{"key":"acct:42","content":"alpha"}`), "OK-JSON", models.LifetimeSession, "session", false, t0.Add(time.Millisecond))
	mmExact.SetMocksWithWindow(nil, []*models.Mock{kv, js}, models.BaseTime, t0.Add(time.Hour))
	mmExact.ServeExactTest("T-strict-content", []*models.Mock{kv, js})

	if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("SET acct:42 value_beta")}, mmExact); err != nil || ok {
		t.Fatalf("equal key with changed value must be refused: ok=%v err=%v", ok, err)
	}
	if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(`{"key":"acct:42","content":"beta"}`)}, mmExact); err != nil || ok {
		t.Fatalf("equal JSON key with changed content must be refused: ok=%v err=%v", ok, err)
	}

	// 3: Restaging a new test set resets the per-set outside-notice state
	// (verified with an observed logger) and advances OutsidePoolRevision.
	core, logs := observer.New(zapcore.DebugLevel)
	obsLogger := zap.New(core)
	pad := "tok01 tok02 tok03 tok04 tok05 tok06 tok07 tok08 tok09 tok10"
	bg1 := mkGenericMock("bg-set1", []byte("STATUS svc gateway "+pad+" v 1"), "bg-1", models.LifetimeSession, "session", false, t0)
	mmNotice := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mmNotice.Close()
	mmNotice.SetMocksWithWindow(nil, []*models.Mock{bg1}, models.BaseTime, t0.Add(time.Hour))
	mmNotice.ServeExactPool(models.PoolKeyNone, []string{bg1.Name})
	revSet1, _ := integrations.OutsidePoolRevision(mmNotice, models.GENERIC)
	// Two drifted outside calls in Set 1 -> exactly 1 Info notice.
	for i := 0; i < 2; i++ {
		ok, _, err := generic.FuzzyMatchForTest(ctx, obsLogger, [][]byte{[]byte("STATUS svc gateway " + pad + " v 9")}, mmNotice)
		if err != nil || !ok {
			t.Fatalf("set 1 drifted outside call %d: ok=%v err=%v", i+1, ok, err)
		}
	}
	if got := logs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
		t.Fatalf("set 1 outside Info notice count = %d, want 1", got)
	}
	// Restage Set 2: OutsidePoolRevision advances and Set 2 emits a fresh Info notice.
	bg2 := mkGenericMock("bg-set2", []byte("STATUS svc gateway "+pad+" v 1"), "bg-2", models.LifetimeSession, "session", false, t0.Add(time.Second))
	mmNotice.ResetForReplaySession()
	mmNotice.SetMocksWithWindow(nil, []*models.Mock{bg2}, models.BaseTime, t0.Add(2*time.Hour))
	mmNotice.ServeExactPool(models.PoolKeyNone, []string{bg2.Name})
	if revSet2, _ := integrations.OutsidePoolRevision(mmNotice, models.GENERIC); revSet2 == revSet1 {
		t.Fatalf("OutsidePoolRevision did not advance after restaging new set: still %d", revSet2)
	}
	if ok, _, err := generic.FuzzyMatchForTest(ctx, obsLogger, [][]byte{[]byte("STATUS svc gateway " + pad + " v 9")}, mmNotice); err != nil || !ok {
		t.Fatalf("set 2 drifted outside call: ok=%v err=%v", ok, err)
	}
	if got := logs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 2 {
		t.Fatalf("after restaging set 2, total outside Info notices = %d, want 2 (per-set notice state must reset)", got)
	}

	// 4: Two hosts / two tenants / two tokens loaded from real recorder-format
	// mocks.yaml via mockdb (order swapped, one repeated, unrecorded refused).
	dir := t.TempDir()
	setDir := filepath.Join(dir, "test-set-0")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatalf("mkdir setDir: %v", err)
	}
	yamlMocks := fmt.Sprintf(`version: api.keploy.io/v1beta1
kind: Generic
name: yaml-tenant-acme
spec:
    metadata:
        type: config
    genericrequests:
        - origin: client
          message:
            - type: string
              data: "CALL host=svc-a tenant=acme tok=tokA body=ping"
    genericresponses:
        - origin: server
          message:
            - type: string
              data: "resp-acme"
    reqtimestampmock: %s
    restimestampmock: %s
---
version: api.keploy.io/v1beta1
kind: Generic
name: yaml-tenant-beta
spec:
    metadata:
        type: config
    genericrequests:
        - origin: client
          message:
            - type: string
              data: "CALL host=svc-b tenant=beta tok=tokB body=ping"
    genericresponses:
        - origin: server
          message:
            - type: string
              data: "resp-beta"
    reqtimestampmock: %s
    restimestampmock: %s
`, t0.Format(time.RFC3339Nano), t0.Add(time.Millisecond).Format(time.RFC3339Nano),
		t0.Add(2*time.Millisecond).Format(time.RFC3339Nano), t0.Add(3*time.Millisecond).Format(time.RFC3339Nano))
	if err := os.WriteFile(filepath.Join(setDir, "mocks.yaml"), []byte(yamlMocks), 0o644); err != nil {
		t.Fatalf("write mocks.yaml: %v", err)
	}
	loaded, err := mockdb.New(zap.NewNop(), dir, "mocks").GetUnFilteredMocks(ctx, "test-set-0", time.Time{}, time.Time{}, nil, nil)
	if err != nil || len(loaded) != 2 {
		t.Fatalf("mockdb GetUnFilteredMocks: len=%d err=%v, want 2", len(loaded), err)
	}

	mmTwo := proxy.NewMockManager(nil, nil, logger)
	defer mmTwo.Close()
	mmTwo.SetMocksWithWindow(nil, loaded, models.BaseTime, t0.Add(time.Hour))
	mmTwo.ServeExactTest("T-two-tenants", nil)

	// Swapped order (B then A), then repeat B, then unrecorded tenant C refused.
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("CALL host=svc-b tenant=beta tok=tokB body=ping")}, mmTwo); err != nil || !ok || resp[0].Message[0].Data != "resp-beta" {
		t.Fatalf("swapped tenant B: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("CALL host=svc-a tenant=acme tok=tokA body=ping")}, mmTwo); err != nil || !ok || resp[0].Message[0].Data != "resp-acme" {
		t.Fatalf("swapped tenant A: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("CALL host=svc-b tenant=beta tok=tokB body=ping")}, mmTwo); err != nil || !ok || resp[0].Message[0].Data != "resp-beta" {
		t.Fatalf("repeated tenant B: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("CALL host=svc-c tenant=gamma tok=tokC body=ping")}, mmTwo); err != nil || ok {
		t.Fatalf("unrecorded tenant C must be refused: ok=%v err=%v", ok, err)
	}
}

// TestGenericOutsideTestPool_Startup1000Calls100kRecordings measures 1,000
// start-up calls against 100,000 staged Generic recordings on the real
// proxy.MockManager and verifies OutsidePoolRevision caching keeps cache
// builds to exactly 1 with zero per-call pool scans.
func TestGenericOutsideTestPool_Startup1000Calls100kRecordings(t *testing.T) {
	ctx, logger := context.Background(), zap.NewNop()
	t0 := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	const totalRecs = 100000
	const liveCalls = 1000
	mocks := make([]*models.Mock, totalRecs)
	poolNames := make([]string, totalRecs)
	for i := 0; i < totalRecs; i++ {
		name := fmt.Sprintf("gen-boot-%06d", i)
		req := fmt.Sprintf("BOOT_CFG svc=edge key=k%06d v=1", i)
		resp := fmt.Sprintf("ok-%06d", i)
		mocks[i] = mkGenericMock(name, []byte(req), resp, models.LifetimeSession, "session", false, t0.Add(time.Duration(i)*time.Microsecond))
		poolNames[i] = name
	}

	mm := proxy.NewMockManager(nil, nil, logger)
	defer mm.Close()
	mm.SetMocksWithWindow(nil, mocks, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, poolNames)

	start := time.Now()
	for i := 0; i < liveCalls; i++ {
		idx := (i * 97) % totalRecs
		req := []byte(fmt.Sprintf("BOOT_CFG svc=edge key=k%06d v=1", idx))
		want := fmt.Sprintf("ok-%06d", idx)
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, mm)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want {
			t.Fatalf("call %d (idx %d): ok=%v resp=%v err=%v, want %s", i, idx, ok, resp, err, want)
		}
	}
	elapsed := time.Since(start)
	builds := generic.OutsideCacheBuildsForTest(mm)
	t.Logf("GENERIC_STARTUP_1000x100000 elapsed=%v builds=%d", elapsed, builds)
	if builds != 1 {
		t.Fatalf("generic outside cache builds = %d, want 1", builds)
	}
}

// TestGenericOutsideCache_WhenRestagedDropsNoisePromotionCrossTreeAnd1kInTest
// verifies on the real proxy.MockManager:
//  1. Per-set outside caches drop immediately on every restage and Close()
//     via WhenRestaged (OutsideCacheRetainedForTest == 0 before any next call).
//  2. Restaged held calls (RestagedGeneration) bypass the shared cache and
//     never clobber the active set's cached snapshot.
//  3. Multi-piece and single-piece mock.Noise obfuscated recordings still match
//     outside a test on the real MockManager.
//  4. Filtered mocks promoted to unfiltered (IsFiltered: true -> false) enter
//     the 0.4 unfiltered similarity tier for subsequent outside calls.
//  5. Cross-tree timestamp inversion (startup ts=5s, unfiltered ts=1s) serves
//     earliest unused u1 first without false seedUsed skipping.
func TestGenericOutsideCache_WhenRestagedDropsNoisePromotionCrossTreeAnd1kInTest(t *testing.T) {
	ctx, logger := context.Background(), zap.NewNop()
	t0 := time.Date(2026, 12, 24, 13, 0, 0, 0, time.UTC)

	// 1 + 2: WhenRestaged drops per-set cache across 3 sets + Close(), and a
	// restaged held call never clobbers the live set's cache.
	mm := proxy.NewMockManager(nil, nil, logger)
	s1 := mkGenericMock("set1-boot", []byte("PING set1"), "pong-1", models.LifetimeSession, "session", false, t0)
	mm.SetMocksWithWindow(nil, []*models.Mock{s1}, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{s1.Name})

	heldRound := integrations.MarkCallRound(mm)
	heldDB, moved := mm.HoldToRound(heldRound)

	if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("PING set1")}, mm); err != nil || !ok || resp[0].Message[0].Data != "pong-1" {
		t.Fatalf("set 1 outside call: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if got := generic.OutsideCacheRetainedForTest(mm); got == 0 {
		t.Fatalf("set 1 expected retained outside cache > 0, got %d", got)
	}

	// Restage Set 2 via ResetForReplaySession + SetMocksWithWindow -> cache
	// drops immediately on WhenRestaged before any Set 2 call.
	mm.ResetForReplaySession()
	s2 := mkGenericMock("set2-boot", []byte("PING set2"), "pong-2", models.LifetimeSession, "session", false, t0.Add(time.Second))
	mm.SetMocksWithWindow(nil, []*models.Mock{s2}, models.BaseTime, t0.Add(2*time.Hour))
	if got := generic.OutsideCacheRetainedForTest(mm); got != 0 {
		t.Fatalf("after Set 2 restage, retained outside cache = %d, want 0", got)
	}
	mm.ServeExactPool(models.PoolKeyNone, []string{s2.Name})
	if revHeld, hasRev := integrations.OutsidePoolRevision(heldDB, models.GENERIC); !hasRev || integrations.KeptGeneration(revHeld) {
		t.Fatalf("expected restaged held handle to report non-keepable generation, got rev=%d hasRev=%v", revHeld, hasRev)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("PING set2")}, mm); err != nil || !ok || resp[0].Message[0].Data != "pong-2" {
		t.Fatalf("set 2 outside call: ok=%v resp=%v err=%v", ok, resp, err)
	}
	buildsBeforeHeld := generic.OutsideCacheBuildsForTest(mm)

	// Stale held handle from Set 1 (RestagedGeneration) misses and must NOT
	// clobber Set 2's cached snapshot or trigger a rebuild on the next live call.
	if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("PING set1")}, heldDB); err != nil || ok {
		t.Fatalf("restaged held call must miss: ok=%v err=%v", ok, err)
	}
	if !moved() {
		t.Fatal("expected held call from set 1 to observe restage after read")
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("PING set2")}, mm); err != nil || !ok || resp[0].Message[0].Data != "pong-2" {
		t.Fatalf("set 2 call after stale held call: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if buildsAfter := generic.OutsideCacheBuildsForTest(mm); buildsAfter != buildsBeforeHeld {
		t.Fatalf("stale held call clobbered live cache: builds %d -> %d", buildsBeforeHeld, buildsAfter)
	}

	// Restage Set 3 directly via SetMocksWithWindow -> cache drops immediately.
	s3 := mkGenericMock("set3-boot", []byte("PING set3"), "pong-3", models.LifetimeSession, "session", false, t0.Add(2*time.Second))
	mm.SetMocksWithWindow(nil, []*models.Mock{s3}, models.BaseTime, t0.Add(3*time.Hour))
	if got := generic.OutsideCacheRetainedForTest(mm); got != 0 {
		t.Fatalf("after SetMocksWithWindow restage, retained outside cache = %d, want 0", got)
	}
	mm.ServeExactPool(models.PoolKeyNone, []string{s3.Name})
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("PING set3")}, mm); err != nil || !ok || resp[0].Message[0].Data != "pong-3" {
		t.Fatalf("set 3 outside call: ok=%v resp=%v err=%v", ok, resp, err)
	}
	mm.Close()
	if got := generic.OutsideCacheRetainedForTest(mm); got != 0 {
		t.Fatalf("after Close(), retained outside cache = %d, want 0", got)
	}

	// 3: mock.Noise obfuscated recordings outside a test (multi-piece & split).
	mmNoise := proxy.NewMockManager(nil, nil, logger)
	defer mmNoise.Close()
	noisyMulti := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.GENERIC,
		Name:    "noisy-multi-piece",
		Noise:   []string{`^\[REDACTED\]$`},
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "config"},
			ReqTimestampMock: t0,
			ResTimestampMock: t0.Add(time.Millisecond),
			GenericRequests: []models.Payload{
				{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: "AUTH "}}},
				{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: "[REDACTED]"}}},
			},
			GenericResponses: []models.Payload{
				{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: "auth-ok"}}},
			},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
	noisySplit := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.GENERIC,
		Name:    "noisy-split-live",
		Noise:   []string{`^SECRET[0-9]+$`},
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "config"},
			ReqTimestampMock: t0.Add(2 * time.Millisecond),
			ResTimestampMock: t0.Add(3 * time.Millisecond),
			GenericRequests: []models.Payload{
				{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: "TOKEN "}}},
				{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: "SECRET1234"}}},
			},
			GenericResponses: []models.Payload{
				{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: "tok-ok"}}},
			},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
	mmNoise.SetMocksWithWindow(nil, []*models.Mock{noisyMulti, noisySplit}, models.BaseTime, t0.Add(time.Hour))
	mmNoise.ServeExactPool(models.PoolKeyNone, []string{noisyMulti.Name, noisySplit.Name})

	if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("AUTH "), []byte("live-secret-99")}, mmNoise); err != nil || !ok || resp[0].Message[0].Data != "auth-ok" {
		t.Fatalf("outside 2-piece noisy mock: ok=%v resp=%v err=%v", ok, resp, err)
	}
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("TOKEN LIVE999999")}, mmNoise); err != nil || !ok || resp[0].Message[0].Data != "tok-ok" {
		t.Fatalf("outside split-frame noisy mock: ok=%v resp=%v err=%v", ok, resp, err)
	}

	// 4: Filtered mock promoted (IsFiltered: true -> false) moves from 0.9 to
	// 0.4 unfiltered similarity tier for subsequent outside calls.
	mmPromo := proxy.NewMockManager(nil, nil, logger)
	defer mmPromo.Close()
	promo := mkGenericMock("promo-filt", []byte("CMD tok01 tok02 tok03 tok04 tok05 tok06 tok07 tok08 tok09 tok10"), "promo-resp", models.LifetimeSession, "session", true, t0)
	mmPromo.SetMocksWithWindow([]*models.Mock{promo}, nil, models.BaseTime, t0.Add(time.Hour))
	mmPromo.ServeExactPool(models.PoolKeyNone, []string{promo.Name})

	// Before promotion, a ~0.67 Jaccard drifted call fails the 0.9 filtered tier.
	drifted := []byte("CMD tok01 tok02 tok03 tok04 tok05 tok06 tok07 tok08 diffA diffB")
	if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{drifted}, mmPromo); err != nil || ok {
		t.Fatalf("unpromoted filtered mock must reject 0.67-similarity call: ok=%v err=%v", ok, err)
	}
	// Exact call serves from filtered tier and promotes IsFiltered: true -> false.
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("CMD tok01 tok02 tok03 tok04 tok05 tok06 tok07 tok08 tok09 tok10")}, mmPromo); err != nil || !ok || resp[0].Message[0].Data != "promo-resp" {
		t.Fatalf("exact filtered call for promotion: ok=%v resp=%v err=%v", ok, resp, err)
	}
	// After promotion, the same 0.67-similarity call is served in the 0.4 tier.
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{drifted}, mmPromo); err != nil || !ok || resp[0].Message[0].Data != "promo-resp" {
		t.Fatalf("promoted mock must answer 0.67-similarity call in 0.4 tier: ok=%v resp=%v err=%v", ok, resp, err)
	}

	// 5: Cross-tree timestamp inversion (startup ts=5s, unfiltered ts=1s) must
	// serve earliest unused u1 first, then s1Cross, then repeat s1Cross.
	mmCross := proxy.NewMockManager(nil, nil, logger)
	defer mmCross.Close()
	u1 := mkGenericMock("cross-u1", []byte("POLL cross-tree"), "resp-u1", models.LifetimeSession, "session", false, t0.Add(time.Second))
	s1Cross := mkGenericMock("cross-s1", []byte("POLL cross-tree"), "resp-s1", models.LifetimeSession, "session", false, t0.Add(5*time.Second))
	mmCross.SetMocksWithWindowThreeTier(nil, []*models.Mock{u1}, []*models.Mock{s1Cross}, models.BaseTime, t0.Add(time.Hour))
	mmCross.ServeExactPool(models.PoolKeyNone, []string{u1.Name, s1Cross.Name})

	for i, want := range []string{"resp-u1", "resp-s1", "resp-s1"} {
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("POLL cross-tree")}, mmCross)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want {
			t.Fatalf("cross-tree call %d: ok=%v resp=%v err=%v, want %s", i+1, ok, resp, err, want)
		}
	}
}

// TestGenericInTest_1000CallsSpeedAndZeroOutsideCacheBuilds verifies 1,000
// consuming in-test Generic calls on the real proxy.MockManager never build or
// retain an outside-pool cache and logs timing for A/B comparison.
func TestGenericInTest_1000CallsSpeedAndZeroOutsideCacheBuilds(t *testing.T) {
	ctx, logger := context.Background(), zap.NewNop()
	t0 := time.Date(2026, 12, 24, 13, 30, 0, 0, time.UTC)
	const n = 1000
	mocks := make([]*models.Mock, n)
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("gen-intest-%04d", i)
		req := fmt.Sprintf("RPC_CALL id=%04d tenant=acme", i)
		mocks[i] = mkGenericMock(name, []byte(req), fmt.Sprintf("ok-%04d", i), models.LifetimePerTest, "per-test", true, t0.Add(time.Duration(i)*time.Millisecond))
	}
	mm := proxy.NewMockManager(nil, nil, logger)
	defer mm.Close()
	mm.SetMocksWithWindow(mocks, nil, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactTest("T-1000", mocks)

	start := time.Now()
	for i := 0; i < n; i++ {
		req := []byte(fmt.Sprintf("RPC_CALL id=%04d tenant=acme", i))
		want := fmt.Sprintf("ok-%04d", i)
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, mm)
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want {
			t.Fatalf("in-test call %d: ok=%v resp=%v err=%v, want %s", i, ok, resp, err, want)
		}
	}
	elapsed := time.Since(start)
	builds := generic.OutsideCacheBuildsForTest(mm)
	t.Logf("GENERIC_INTEST_1000 elapsed=%v outsideBuilds=%d", elapsed, builds)
	if builds != 0 {
		t.Fatalf("in-test Generic calls must not build outside cache, got %d", builds)
	}
}

type fakeGenProcEntry struct {
	parent uint32
	birth  time.Time
	prog   string
}

type fakeGenProc struct {
	byPID map[uint32]fakeGenProcEntry
}

func (f *fakeGenProc) Parent(pid uint32) (uint32, bool) {
	e, ok := f.byPID[pid]
	return e.parent, ok
}

func (f *fakeGenProc) Birth(pid uint32) (time.Time, bool) {
	e, ok := f.byPID[pid]
	return e.birth, ok
}

func (f *fakeGenProc) Program(pid uint32) string {
	return f.byPID[pid].prog
}

// TestGenericOutsideTestPool_TwoProcessesMockReplayNoCrossProcessMix verifies
// through the real proxy.MockManager and starts.Default SetTable (Boots svc1#1
// + svc2#1 + Runner) that two processes in keploy mock replay never mix
// outside-test cached answers across both call orders, repeats, and when the
// test runner calls first.
func TestGenericOutsideTestPool_TwoProcessesMockReplayNoCrossProcessMix(t *testing.T) {
	ctx, logger := context.Background(), zap.NewNop()
	t0 := time.Date(2026, 12, 24, 14, 50, 0, 0, time.UTC)

	runOrder := func(t *testing.T, name string, order []string) {
		t.Helper()
		orig := starts.Default
		fp := &fakeGenProc{byPID: map[uint32]fakeGenProcEntry{
			100: {parent: 1, birth: t0, prog: "suite.test"},
			101: {parent: 100, birth: t0.Add(10 * time.Millisecond), prog: "svc1"},
			102: {parent: 100, birth: t0.Add(20 * time.Millisecond), prog: "svc2"},
		}}
		starts.Default = starts.New(fp, 0)
		defer func() { starts.Default = orig }()

		starts.Default.SetTable("/suite", map[string]models.SetTable{
			"e2e/two-proc": {
				Runner: []string{"boot-runner-1"},
				Boots: map[string][]string{
					"svc1#1": {"boot-svc1-1", "boot-svc1-2"},
					"svc2#1": {"boot-svc2-1"},
				},
			},
		})
		starts.Default.Begin(100, "e2e/two-proc", "/suite/e2e/two-proc", true, t0.Add(5*time.Millisecond))

		runnerReq := []byte("RUNNER_SETUP key=init")
		req := []byte("GET_CONFIG key=shared")
		r1 := mkGenericMock("boot-runner-1", runnerReq, "ans-runner-1", models.LifetimeSession, "session", false, t0)
		s1a := mkGenericMock("boot-svc1-1", req, "ans-svc1-1", models.LifetimeSession, "session", false, t0.Add(time.Millisecond))
		s1b := mkGenericMock("boot-svc1-2", req, "ans-svc1-2", models.LifetimeSession, "session", false, t0.Add(2*time.Millisecond))
		s2a := mkGenericMock("boot-svc2-1", req, "ans-svc2-1", models.LifetimeSession, "session", false, t0.Add(3*time.Millisecond))

		mm := proxy.NewMockManager(nil, nil, logger)
		defer mm.Close()
		mm.SetMocksWithWindow(nil, []*models.Mock{r1, s1a, s1b, s2a}, models.BaseTime, t0.Add(time.Hour))
		mm.SetExactMatching(true)
		p := &proxy.Proxy{}

		callAs := func(pid uint32, payload []byte, want string) {
			t.Helper()
			view := p.WorkerViewForTest(pid, mm)
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{payload}, view)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want {
				t.Fatalf("%s pid=%d: ok=%v resp=%v err=%v, want %s", name, pid, ok, resp, err, want)
			}
		}

		svc1Calls := 0
		for _, step := range order {
			switch step {
			case "runner":
				callAs(100, runnerReq, "ans-runner-1")
			case "svc1":
				svc1Calls++
				if svc1Calls == 1 {
					callAs(101, req, "ans-svc1-1")
				} else {
					callAs(101, req, "ans-svc1-2")
				}
			case "svc2":
				callAs(102, req, "ans-svc2-1")
			}
		}
	}

	runOrder(t, "svc1_then_svc2_and_repeats", []string{"svc1", "svc2", "svc1", "svc2", "svc1"})
	runOrder(t, "svc2_then_svc1_and_repeats", []string{"svc2", "svc1", "svc2", "svc1", "svc1"})
	runOrder(t, "runner_first_then_svc1_then_svc2", []string{"runner", "svc1", "svc2", "runner", "svc1", "svc2"})

	// Scoped mock replay (no snapshot index cached, !canCache) with
	// 3 recordings split cross-tree (p1 t=1s and p2 t=2s in unfiltered, p3 t=3s
	// in startup) called 5 times MUST give 1, 2, 3, 3, 3 (never 3, 1, 2, 2, 2).
	t.Run("scoped_mock_replay_cross_tree_5_reads_1_2_3_3_3", func(t *testing.T) {
		orig := starts.Default
		fp := &fakeGenProc{byPID: map[uint32]fakeGenProcEntry{
			100: {parent: 1, birth: t0, prog: "suite.test"},
			101: {parent: 100, birth: t0.Add(10 * time.Millisecond), prog: "svc1"},
		}}
		starts.Default = starts.New(fp, 0)
		defer func() { starts.Default = orig }()

		starts.Default.SetTable("/suite", map[string]models.SetTable{
			"e2e/pt40": {
				Boots: map[string][]string{
					"svc1#1": {"pt40-1", "pt40-2", "pt40-3"},
				},
			},
		})
		starts.Default.Begin(100, "e2e/pt40", "/suite/e2e/pt40", true, t0.Add(5*time.Millisecond))

		req := []byte("POLL_STATE key=cross-tree")
		p1 := mkGenericMock("pt40-1", req, "ans-1", models.LifetimeSession, "session", false, t0.Add(1*time.Second))
		p2 := mkGenericMock("pt40-2", req, "ans-2", models.LifetimeSession, "session", false, t0.Add(2*time.Second))
		p3 := mkGenericMock("pt40-3", req, "ans-3", models.LifetimePerTest, "startup", false, t0.Add(3*time.Second))
		p3.TestModeInfo.Lifetime = models.LifetimeSession
		p3.Spec.Metadata["type"] = "startup"

		mm := proxy.NewMockManager(nil, nil, logger)
		defer mm.Close()
		mm.SetMocksWithWindowThreeTier(nil, []*models.Mock{p1, p2}, []*models.Mock{p3}, models.BaseTime, t0.Add(time.Hour))
		mm.SetExactMatching(true)
		p := &proxy.Proxy{}

		want := []string{"ans-1", "ans-2", "ans-3", "ans-3", "ans-3"}
		for i, w := range want {
			view := p.WorkerViewForTest(101, mm)
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, view)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != w {
				t.Fatalf("call %d/5: ok=%v resp=%v err=%v, want %s", i+1, ok, resp, err, w)
			}
		}
	})

	// ElsewhereGeneration (non-kept revision on heldScope):
	// When a held call crosses into ElsewhereGeneration after T1 opens, it keeps
	// nothing on MockManager.Keep and still follows exact store usage order:
	// unused cross-tree serves ans-1, after 1 used serves ans-2, and after all
	// 3 are used serves ans-3 (never double-reversing back to oldest ans-1).
	t.Run("elsewhere_generation_5_reads_1_2_3_3_3", func(t *testing.T) {
		req := []byte("POLL_STATE key=elsewhere")
		mkEls := func() (*models.Mock, *models.Mock, *models.Mock) {
			p1 := mkGenericMock("el-1", req, "ans-1", models.LifetimeSession, "config", false, t0.Add(1*time.Second))
			p2 := mkGenericMock("el-2", req, "ans-2", models.LifetimeSession, "config", false, t0.Add(2*time.Second))
			p3 := mkGenericMock("el-3", req, "ans-3", models.LifetimeSession, "config", false, t0.Add(3*time.Second))
			return p1, p2, p3
		}
		for _, tc := range []struct {
			name    string
			preUses int
			want    string
		}{
			{"0_used_cross_tree_serves_1", 0, "ans-1"},
			{"1_used_serves_2", 1, "ans-2"},
			{"3_used_repeats_3_not_1", 3, "ans-3"},
		} {
			p1, p2, p3 := mkEls()
			mm := proxy.NewMockManager(nil, nil, logger)
			mm.SetMocksWithWindowThreeTier(nil, []*models.Mock{p1, p2}, []*models.Mock{p3}, models.BaseTime, t0.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, []string{p1.Name, p2.Name, p3.Name})
			for i := 0; i < tc.preUses; i++ {
				if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, mm); err != nil || !ok {
					mm.Close()
					t.Fatalf("%s pre-use %d failed: ok=%v err=%v", tc.name, i+1, ok, err)
				}
			}
			buildsBefore := generic.OutsideCacheBuildsForTest(mm)
			round := integrations.MarkCallRound(mm)
			heldDB, _ := integrations.HoldToRound(mm, round)
			mm.ServeExactTest("T1", nil)
			mm.ServeExactPool(models.PoolKeyNone, []string{p1.Name, p2.Name, p3.Name})
			if rev, hasRev := integrations.OutsidePoolRevision(heldDB, models.GENERIC); !hasRev || integrations.KeptGeneration(rev) {
				mm.Close()
				t.Fatalf("%s expected non-keepable ElsewhereGeneration, got rev=%d hasRev=%v", tc.name, rev, hasRev)
			}
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, heldDB)
			buildsAfter := generic.OutsideCacheBuildsForTest(mm)
			mm.Close()
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != tc.want {
				t.Fatalf("%s elsewhere call: ok=%v resp=%v err=%v, want %s", tc.name, ok, resp, err, tc.want)
			}
			if buildsAfter != buildsBefore {
				t.Fatalf("%s elsewhere call polluted shared cache builds: %d -> %d", tc.name, buildsBefore, buildsAfter)
			}
		}
	})

	// Worker recordings between tests (LifetimePerTest) count as used, not gone:
	// 3 recorded -> 10 live gives 1,2,3,3,3,3,3,3,3,3; and a restarted package
	// via RestartExactKey (without re-staging) clears 'used' marks and starts at 1.
	t.Run("worker_between_tests_3_recorded_10_live_and_restarted_package_resets_to_1", func(t *testing.T) {
		req := []byte("WORKER_TICK worker=bg")
		w1 := mkGenericMock("gen-wk-1", req, "ans-1", models.LifetimePerTest, "mocks", true, t0.Add(1*time.Second))
		w2 := mkGenericMock("gen-wk-2", req, "ans-2", models.LifetimePerTest, "mocks", true, t0.Add(2*time.Second))
		w3 := mkGenericMock("gen-wk-3", req, "ans-3", models.LifetimePerTest, "mocks", true, t0.Add(3*time.Second))

		mm := proxy.NewMockManager(nil, nil, logger)
		defer mm.Close()
		mm.SetMocksWithWindow([]*models.Mock{w1, w2, w3}, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactWorker([]string{w1.Name, w2.Name, w3.Name})
		mm.ServeExactPool("", nil)

		want10 := []string{"ans-1", "ans-2", "ans-3", "ans-3", "ans-3", "ans-3", "ans-3", "ans-3", "ans-3", "ans-3"}
		for i, w := range want10 {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, mm)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != w {
				t.Fatalf("worker between-tests call %d/10: ok=%v resp=%v err=%v, want %s", i+1, ok, resp, err, w)
			}
		}

		// Real RestartExactKey (same staging epoch, bumps OutsidePoolRevision)
		// clears cached 'used' marks -> call 1 starts at ans-1 again!
		mm.RestartExactKey("pkg-worker", []string{w1.Name, w2.Name, w3.Name})
		for i, w := range []string{"ans-1", "ans-2", "ans-3"} {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, mm)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != w {
				t.Fatalf("RestartExactKey call %d/3: ok=%v resp=%v err=%v, want %s", i+1, ok, resp, err, w)
			}
		}
	})

	// Real Generic recorder format (Metadata["type"]="config", IsProtocolPhase()==true):
	// 3 startup calls -> gap after test-1 stays on ans-3 -> RestartExactKey resets to ans-1.
	t.Run("real_config_type_generic_gap_repeats_3_and_restart_resets_to_1", func(t *testing.T) {
		req := []byte("CFG_POLL svc=edge")
		c1 := mkGenericMock("gen-cfg-1", req, "cfg-1", models.LifetimeSession, "config", false, t0.Add(1*time.Second))
		c2 := mkGenericMock("gen-cfg-2", req, "cfg-2", models.LifetimeSession, "config", false, t0.Add(2*time.Second))
		c3 := mkGenericMock("gen-cfg-3", req, "cfg-3", models.LifetimeSession, "config", false, t0.Add(3*time.Second))

		mm := proxy.NewMockManager(nil, nil, logger)
		defer mm.Close()
		mm.SetMocksWithWindow(nil, []*models.Mock{c1, c2, c3}, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{c1.Name, c2.Name, c3.Name})

		for i, w := range []string{"cfg-1", "cfg-2", "cfg-3", "cfg-3"} {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, mm)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != w {
				t.Fatalf("config startup call %d/4: ok=%v resp=%v err=%v, want %s", i+1, ok, resp, err, w)
			}
		}
		// Enter test-1 and return to gap: must stay on cfg-3 (never restart at cfg-1).
		mm.ServeExactTest("test-cfg-1", nil)
		mm.ServeExactPool(models.PoolKeyNone, []string{c1.Name, c2.Name, c3.Name})
		for i := 0; i < 3; i++ {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, mm)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "cfg-3" {
				t.Fatalf("config gap call %d/3 after test-1: ok=%v resp=%v err=%v, want cfg-3", i+1, ok, resp, err)
			}
		}
		// RestartExactKey resets st.keptBetween -> starts at cfg-1 again.
		mm.RestartExactKey("pkg-cfg", []string{c1.Name, c2.Name, c3.Name})
		for i, w := range []string{"cfg-1", "cfg-2", "cfg-3"} {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{req}, mm)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != w {
				t.Fatalf("config RestartExactKey call %d/3: ok=%v resp=%v err=%v, want %s", i+1, ok, resp, err, w)
			}
		}
	})

	// Real MockManager + ServeExactTest masked look-alike priority & per-set notice reset:
	// literal in pool beats masked in own; masked pair serves in recorded order with
	// 1 Info notice in Set 1, and Set 2 restage resets to 1 Info notice again.
	t.Run("real_mockmanager_masked_lookalike_literal_priority_and_set2_notice_reset", func(t *testing.T) {
		liveTok := "live_0123456789abcdefghijABCDEFGHIJ123456"
		recTokA := "redA_9876543210zyxwvutsrqZYXWVUTSRQ654321"
		recTokB := "redB_1122334455mnopqrstuvMNOPQRSTUV998877"
		mkTok := func(name, tok, ans string, filtered bool, ts time.Time) *models.Mock {
			m := mkGenericMock(name, []byte("HELLO v1"), ans, models.LifetimePerTest, "mocks", filtered, ts)
			m.Spec.GenericRequests = []models.Payload{
				{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: "HELLO v1"}}},
				{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: tok}}},
			}
			if tok != liveTok {
				m.Noise = []string{"^" + tok + "$"}
			}
			return m
		}

		// A. Literal in pool beats masked in open test's own (0 Info notices).
		coreA, obsA := observer.New(zapcore.InfoLevel)
		logA := zap.New(coreA)
		mmLit := proxy.NewMockManager(nil, nil, logA)
		ownMasked := mkTok("mm-own-masked", recTokA, "OWN-MASKED", true, t0)
		poolLit := mkTok("mm-pool-lit", liveTok, "POOL-LITERAL", false, t0.Add(time.Second))
		poolLit.TestModeInfo.Lifetime = models.LifetimeSession
		poolLit.Spec.Metadata["type"] = "config"
		mmLit.SetMocksWithWindow([]*models.Mock{ownMasked}, []*models.Mock{poolLit}, models.BaseTime, t0.Add(time.Hour))
		mmLit.ServeExactTest("T-lit", []*models.Mock{ownMasked})
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logA, [][]byte{[]byte("HELLO v1"), []byte(liveTok)}, mmLit)
		mmLit.Close()
		if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "POOL-LITERAL" {
			t.Fatalf("real MockManager literal vs masked: ok=%v resp=%v err=%v, want POOL-LITERAL", ok, resp, err)
		}
		if obsA.Len() != 0 {
			t.Fatalf("literal win must emit 0 Info notices, got %d: %v", obsA.Len(), obsA.All())
		}

		// B. Two masked writes -> served in recorded order (M1, M2), 3rd misses,
		// with 1 Info notice in Set 1; Set 2 restage resets notice budget to 1 Info notice again.
		coreB, obsB := observer.New(zapcore.InfoLevel)
		logB := zap.New(coreB)
		mmSet := proxy.NewMockManager(nil, nil, logB)
		defer mmSet.Close()
		m1 := mkTok("mm-m1", recTokA, "M1", true, t0)
		m2 := mkTok("mm-m2", recTokB, "M2", true, t0.Add(time.Second))
		mmSet.SetMocksWithWindow([]*models.Mock{m1, m2}, nil, models.BaseTime, t0.Add(time.Hour))
		mmSet.ServeExactTest("T-set1", []*models.Mock{m1, m2})
		for i, want := range []string{"M1", "M2"} {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logB, [][]byte{[]byte("HELLO v1"), []byte(liveTok)}, mmSet)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want {
				t.Fatalf("Set 1 masked call %d: ok=%v resp=%v err=%v, want %s", i+1, ok, resp, err, want)
			}
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, logB, [][]byte{[]byte("HELLO v1"), []byte(liveTok)}, mmSet); err != nil || ok {
			t.Fatalf("Set 1 masked 3rd call (exhausted): ok=%v err=%v, want miss", ok, err)
		}
		if obsB.Len() != 1 {
			t.Fatalf("Set 1 masked pair must emit exactly 1 Info notice, got %d: %v", obsB.Len(), obsB.All())
		}

		// Set 2 restage resets per-set notice budget -> 1 new Info notice (total 2).
		m3 := mkTok("mm-m3", recTokA, "M3", true, t0.Add(2*time.Second))
		m4 := mkTok("mm-m4", recTokB, "M4", true, t0.Add(3*time.Second))
		mmSet.SetMocksWithWindow([]*models.Mock{m3, m4}, nil, models.BaseTime, t0.Add(2*time.Hour))
		mmSet.ServeExactTest("T-set2", []*models.Mock{m3, m4})
		for i, want := range []string{"M3", "M4"} {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logB, [][]byte{[]byte("HELLO v1"), []byte(liveTok)}, mmSet)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != want {
				t.Fatalf("Set 2 masked call %d: ok=%v resp=%v err=%v, want %s", i+1, ok, resp, err, want)
			}
		}
		if obsB.Len() != 2 {
			t.Fatalf("Set 2 restage must emit 1 new Info notice (total 2), got %d: %v", obsB.Len(), obsB.All())
		}
	})
}
