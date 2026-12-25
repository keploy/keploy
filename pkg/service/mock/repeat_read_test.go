package mock

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/mapdb"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// keploy alone names no read; a registered namer names them from each test's
// own recordings the agent holds, and only reads of at least two of them go
// to the agent.
func TestARegisteredNamerNamesEachTestsRepeatedReads(t *testing.T) {
	loaded := []*models.Mock{{Name: "mock-1"}, {Name: "mock-2"}, {Name: "mock-3"}, nil, {Name: "mock-5"}}
	table := map[string][]string{"o::TestA": {"mock-1", "mock-2", "mock-4"}, "o::TestB": {"mock-3", "mock-5"}}
	named := func() (got map[string][]models.RepeatRead) {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("namedRepeatReads panicked: %v", r)
			}
		}()
		got, err := namedRepeatReads(context.Background(), "o", httpint.RepeatReadNoise{}, table, loaded)
		if err != nil {
			t.Fatalf("namedRepeatReads unexpected error: %v", err)
		}
		return got
	}
	if got := named(); got != nil {
		t.Fatalf("keploy alone named %v", got)
	}
	var gotSet string
	var gotOwned map[string][]string
	unregister := RegisterRepeatReadNamer(func(set string, _ httpint.RepeatReadNoise, owned map[string][]*models.Mock) map[string][]models.RepeatRead {
		gotSet, gotOwned = set, map[string][]string{}
		for test, mks := range owned {
			for _, mk := range mks {
				gotOwned[test] = append(gotOwned[test], mk.Name)
			}
		}
		return map[string][]models.RepeatRead{
			"o::TestA": {
				{Name: "onboarding", Mocks: []string{"mock-1", "mock-2"}},
				{Name: "once", Mocks: []string{"mock-1"}},
				{Name: "", Mocks: []string{"mock-1", "mock-2"}},
				{Name: "not-held", Mocks: []string{"mock-1", "mock-4"}},
				{Name: "another-tests", Mocks: []string{"mock-1", "mock-3"}},
			},
			"o::TestB": {{Name: "list", Mocks: []string{"mock-3", "mock-5"}}},
		}
	})
	defer unregister()
	got := named()
	if gotSet != "o" || !reflect.DeepEqual(gotOwned, map[string][]string{"o::TestA": {"mock-1", "mock-2"}, "o::TestB": {"mock-3", "mock-5"}}) {
		t.Fatalf("the namer was handed %q %v", gotSet, gotOwned)
	}
	want := map[string][]models.RepeatRead{
		"o::TestA": {{Name: "onboarding", Mocks: []string{"mock-1", "mock-2"}}},
		"o::TestB": {{Name: "list", Mocks: []string{"mock-3", "mock-5"}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("named %v, want %v", got, want)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("a second namer registered")
			}
		}()
		RegisterRepeatReadNamer(func(string, httpint.RepeatReadNoise, map[string][]*models.Mock) map[string][]models.RepeatRead {
			return nil
		})
	}()
	unregister()
	if got := named(); got != nil {
		t.Fatalf("an unregistered namer named %v", got)
	}
	// An old registration's unregister leaves a newer one.
	again := RegisterRepeatReadNamer(func(string, httpint.RepeatReadNoise, map[string][]*models.Mock) map[string][]models.RepeatRead {
		return map[string][]models.RepeatRead{"o::TestB": {{Name: "list", Mocks: []string{"mock-3", "mock-5"}}}}
	})
	defer again()
	unregister()
	if got := named(); len(got) != 1 {
		t.Fatalf("an old unregister removed the newer namer: %v", got)
	}
	again()
	func() {
		defer func() {
			if recover() == nil {
				t.Error("a nil namer registered")
			}
		}()
		defer RegisterRepeatReadNamer(nil)()
	}()
}

// A replay under the switch hands the agent the reads the registered namer
// names, in the same push as the table (pushProvenTable ->
// namedRepeatReads): without them the agent serves each such read its exact
// count.
func TestAReplayPushesTheNamedRepeatedReadsWithTheTable(t *testing.T) {
	provenOn(t)
	repo := t.TempDir()
	t.Chdir(repo)
	keployDir := filepath.Join(repo, "keploy")
	require.NoError(t, os.MkdirAll(filepath.Join(keployDir, "set"), 0o755))
	mdb := mapdb.New(zap.NewNop(), keployDir, "")
	ctx := context.Background()
	require.NoError(t, mdb.UpsertBatch(ctx, "set", map[string][]models.MockEntry{"orders::TestPlace": {{Name: "mock-0"}, {Name: "mock-1"}}, "orders::TestNone": nil}))
	require.NoError(t, mdb.UpsertCases(ctx, "set", map[string]models.MappedTestCase{
		"orders::TestPlace": {At: runnerT0}, "orders::TestNone": {At: runnerT0},
	}, nil, nil))
	read := models.RepeatRead{Name: "GET /api/onboarding", Mocks: []string{"mock-0", "mock-1"}}
	var gotSet string
	var gotNoise httpint.RepeatReadNoise
	defer RegisterRepeatReadNamer(func(set string, noise httpint.RepeatReadNoise, _ map[string][]*models.Mock) map[string][]models.RepeatRead {
		gotSet, gotNoise = set, noise
		return map[string][]models.RepeatRead{"orders::TestPlace": {read}}
	})()
	rinstr := newInstr(t, agentUpFromSetup, false, models.AppError{AppErrorType: models.ErrAppStopped})
	rcfg := instrConfig(rinstr, utils.Native, "go test -p 1 -json ./...")
	rcfg.Path, rcfg.Mock.OnMiss = keployDir, "fail"
	// The set's own keploy.yml entry names Referer noise: the namer proves
	// reads under it, as the agent matches the set's calls.
	// The run turns the static list off: the namer compares Traceparent.
	rcfg.Test.GlobalNoise.Testsets = config.TestsetNoise{"set": {"header": {"Referer": {}}}}
	rcfg.Test.DisableAutoHeaderNoise = true
	utils.ErrCode = 0
	t.Cleanup(func() { utils.ErrCode = 0 })
	require.NoError(t, New(zap.NewNop(), rinstr, named("mock-0", "mock-1"), mdb, nil, nil, rcfg).Replay(ctx))
	require.Equal(t, "set", gotSet)
	callWith := func(header, value string) string {
		call, _, ok := httpint.RepeatReadOf(&models.Mock{Kind: models.HTTP, Spec: models.MockSpec{
			HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://crm.test/api/onboarding", Header: map[string]string{header: value}},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "{}"},
		}}, gotNoise)
		require.True(t, ok)
		return call
	}
	require.Equal(t, callWith("Referer", "/a"), callWith("Referer", "/b"), "the namer was not handed the set's header noise")
	require.NotEqual(t, callWith("Traceparent", "00-a"), callWith("Traceparent", "00-b"), "the namer was handed the static list test.disableAutoHeaderNoise turns off")
	require.Equal(t, []string{"mock-0", "mock-1"}, rinstr.table["orders::TestPlace"])
	require.Equal(t, map[string][]models.RepeatRead{"orders::TestPlace": {read}}, rinstr.repeats, "the replay pushes each test's named repeated reads")
}

// TestNamedRepeatReadsEnterpriseContract100Tests verifies the RepeatReadNamer
// contract across 100 tests on both in-memory (main) and on-disk (branch)
// mocks: identical RepeatRead names and mock lists, plus a single warning on
// an unreadable test.neverRepeat configuration (both under the default 16 MiB
// batch budget with a stateless namer and under forced per-test streaming with
// a warn-once-per-set namer).
func TestNamedRepeatReadsEnterpriseContract100Tests(t *testing.T) {
	dir := t.TempDir()
	set := "set-rr-100"
	setDir := filepath.Join(dir, set)
	require.NoError(t, os.MkdirAll(setDir, 0o755))

	const numTests = 100
	var sb strings.Builder
	table := make(map[string][]string, numTests)
	at := time.Date(2026, 10, 12, 10, 0, 0, 0, time.UTC)
	for i := 0; i < numTests; i++ {
		testID := fmt.Sprintf("pkg::TestCase%03d", i)
		m1 := fmt.Sprintf("mock-%03d-a", i)
		m2 := fmt.Sprintf("mock-%03d-b", i)
		m3 := fmt.Sprintf("mock-%03d-pay-a", i)
		m4 := fmt.Sprintf("mock-%03d-pay-b", i)
		table[testID] = []string{m1, m2, m3, m4}
		for idx, spec := range []struct {
			name, path, body string
		}{
			{m1, fmt.Sprintf("/api/items/%d", i), fmt.Sprintf(`{"item":%d}`, i)},
			{m2, fmt.Sprintf("/api/items/%d", i), fmt.Sprintf(`{"item":%d}`, i)},
			{m3, "/api/pay", `{"paid":true}`},
			{m4, "/api/pay", `{"paid":true}`},
		} {
			if i > 0 || idx > 0 {
				sb.WriteString("---\n")
			}
			ts := at.Add(time.Duration(i*10+idx) * time.Millisecond).Format(time.RFC3339Nano)
			fmt.Fprintf(&sb,
				"version: api.keploy.io/v1beta1\nkind: Http\nname: %s\nspec:\n  metadata:\n    type: mocks\n  req:\n    method: GET\n    proto_major: 1\n    proto_minor: 1\n    url: http://api.local%s\n    header:\n      Accept: application/json\n    body: ''\n    timestamp: %s\n  resp:\n    status_code: 200\n    header:\n      Content-Type: application/json\n    body: '%s'\n    timestamp: %s\n  reqTimestampMock: %s\n  resTimestampMock: %s\n",
				spec.name, spec.path, ts, spec.body, ts, ts, ts,
			)
		}
	}
	require.NoError(t, os.WriteFile(filepath.Join(setDir, "mocks.yaml"), []byte(sb.String()), 0o644))

	db := mockdb.New(zap.NewNop(), dir, "mocks")
	db.NoIndexCache = true
	ctx := context.Background()

	// Arm A: in-memory mocks (main's GetTestSetMocks path).
	memSet, err := db.GetTestSetMocks(ctx, set, models.BaseTime, time.Now(), map[string]bool{}, map[string]bool{})
	require.NoError(t, err)
	memLoaded := append(append([]*models.Mock(nil), memSet.Filtered...), memSet.Unfiltered...)
	require.Len(t, memLoaded, numTests*4)
	for _, mk := range memLoaded {
		require.False(t, mk.PayloadOnDisk())
	}

	// Arm B: on-disk indexed mocks (branch's IndexTestSetMocksWithFallbackBudget path).
	diskSet, err := db.IndexTestSetMocksWithFallbackBudget(ctx, set, models.BaseTime, time.Now(), map[string]bool{}, map[string]bool{}, fallbackPayloadMemoryBudget())
	require.NoError(t, err)
	diskLoaded := append(append([]*models.Mock(nil), diskSet.Filtered...), diskSet.Unfiltered...)
	require.Len(t, diskLoaded, numTests*4)
	for _, mk := range diskLoaded {
		require.True(t, mk.PayloadOnDisk())
	}

	// Enterprise-contract namer mirroring enterprise/pkg/service/repeatread.Namer.
	makeEnterpriseNamer := func(badConfig bool, warnOncePerSet bool, warns *int) RepeatReadNamer {
		warned := map[string]bool{}
		return func(setName string, noise httpint.RepeatReadNoise, owned map[string][]*models.Mock) map[string][]models.RepeatRead {
			if badConfig {
				if !warnOncePerSet || !warned[setName] {
					warned[setName] = true
					*warns++
				}
				return nil
			}
			out := map[string][]models.RepeatRead{}
			for test, mks := range owned {
				type grp struct {
					first     int
					mocks     []string
					answer    string
					oneAnswer bool
					method    string
					path      string
				}
				groups := map[string]*grp{}
				for idx, mk := range mks {
					call, ans, ok := httpint.RepeatReadOf(mk, noise)
					if !ok {
						continue
					}
					g := groups[call]
					if g == nil {
						u, err := models.ParseRequestURL(mk.Spec.HTTPReq.URL)
						if err != nil {
							continue
						}
						g = &grp{first: idx, answer: ans, oneAnswer: true, method: string(mk.Spec.HTTPReq.Method), path: u.Path}
						groups[call] = g
					}
					g.mocks = append(g.mocks, mk.Name)
					if ans != g.answer {
						g.oneAnswer = false
					}
				}
				var proven []*grp
				for _, g := range groups {
					if len(g.mocks) >= 2 && g.oneAnswer {
						proven = append(proven, g)
					}
				}
				sort.Slice(proven, func(a, b int) bool { return proven[a].first < proven[b].first })
				for k, g := range proven {
					if g.path == "/api/pay" {
						continue
					}
					out[test] = append(out[test], models.RepeatRead{
						Name:  fmt.Sprintf("%s %s (the test's repeated read %d of %d, no body), answered once more: recorded %d times with one answer", g.method, g.path, k+1, len(proven), len(g.mocks)),
						Mocks: g.mocks,
					})
				}
			}
			return out
		}
	}

	noise := httpint.NewRepeatReadNoise(models.OutgoingOptions{})

	// 1. Valid config: both arms produce identical names across all 100 tests.
	var warns int
	unreg := RegisterRepeatReadNamer(makeEnterpriseNamer(false, false, &warns))
	gotMem, err := namedRepeatReads(ctx, set, noise, table, memLoaded)
	require.NoError(t, err)
	gotDisk, err := namedRepeatReads(ctx, set, noise, table, diskLoaded)
	require.NoError(t, err)
	require.Len(t, gotMem, numTests)
	require.Equal(t, gotMem, gotDisk, "in-memory and on-disk arms must produce identical repeat-read names across all 100 tests")

	// Forced per-mock hydration still calls the stateless namer ONCE per set
	// and produces identical names across all 100 tests.
	origBudget := repeatReadHydrateBudget
	repeatReadHydrateBudget = 1
	gotDiskPerMock, err := namedRepeatReads(ctx, set, noise, table, diskLoaded)
	repeatReadHydrateBudget = origBudget
	require.NoError(t, err)
	require.Equal(t, gotMem, gotDiskPerMock, "forced per-mock hydration must produce identical repeat-read names across all 100 tests")
	unreg()

	// 2. Unreadable test.neverRepeat under BOTH default 16 MiB hydration budget
	// AND forced repeatReadHydrateBudget = 1: even a stateless enterprise namer
	// emits a single warning across 100 tests.
	memWarns, diskWarns, perMockWarns := 0, 0, 0
	unreg = RegisterRepeatReadNamer(makeEnterpriseNamer(true, false, &memWarns))
	resMem, err := namedRepeatReads(ctx, set, noise, table, memLoaded)
	require.NoError(t, err)
	require.Nil(t, resMem)
	unreg()

	unreg = RegisterRepeatReadNamer(makeEnterpriseNamer(true, false, &diskWarns))
	resDisk, err := namedRepeatReads(ctx, set, noise, table, diskLoaded)
	require.NoError(t, err)
	require.Nil(t, resDisk)
	unreg()

	repeatReadHydrateBudget = 1
	unreg = RegisterRepeatReadNamer(makeEnterpriseNamer(true, false, &perMockWarns))
	resPerMock, err := namedRepeatReads(ctx, set, noise, table, diskLoaded)
	repeatReadHydrateBudget = origBudget
	require.NoError(t, err)
	require.Nil(t, resPerMock)
	unreg()

	require.Equal(t, 1, memWarns, "in-memory arm should warn once")
	require.Equal(t, 1, diskWarns, "on-disk arm under default budget should warn once across 100 tests")
	require.Equal(t, 1, perMockWarns, "stateless namer must still warn once when repeatReadHydrateBudget=1")

	// 3. Unreadable test.neverRepeat under forced scope-splitting with
	// warn-once-per-set contract emits a single warning across 100 tests.
	streamWarns := 0
	origScopeBudget := repeatReadScopeBudget
	repeatReadScopeBudget = 1
	t.Cleanup(func() { repeatReadScopeBudget = origScopeBudget })
	unreg = RegisterRepeatReadNamer(makeEnterpriseNamer(true, true, &streamWarns))
	resStream, err := namedRepeatReads(ctx, set, noise, table, diskLoaded)
	require.NoError(t, err)
	require.Nil(t, resStream)
	unreg()
	require.Equal(t, 1, streamWarns, "warn-once-per-set namer should warn once even when scope budget splits batches")
}

// TestNamedRepeatReadsCompactsLargeResponsesOver20MiB verifies that a set with
// > 20 MiB of on-disk HTTP response bodies (exceeding the 16 MiB hydrate budget)
// hydrates in bounded chunks, compacts large responses (> 4 KiB) to salted
// SHA-256 digests, preserves exact repeat-read parity (including matching vs
// differing large responses, repeated vs unique large request bodies, and
// streamed responses), and invokes a stateless namer exactly ONCE per set.
func TestNamedRepeatReadsCompactsLargeResponsesOver20MiB(t *testing.T) {
	dir := t.TempDir()
	set := "set-rr-20m"
	setDir := filepath.Join(dir, set)
	require.NoError(t, os.MkdirAll(setDir, 0o755))

	const numTests = 100
	// 100 tests * 4 mocks * ~56 KiB = ~22.4 MiB (> 16 MiB hydrate budget).
	respPad := strings.Repeat("A", 56<<10)
	reqPadRepeated := strings.Repeat("R", 8<<10)
	reqPadUnique := strings.Repeat("U", 8<<10)

	var sb strings.Builder
	table := make(map[string][]string, numTests)
	at := time.Date(2026, 10, 12, 10, 0, 0, 0, time.UTC)
	for i := 0; i < numTests; i++ {
		testID := fmt.Sprintf("pkg::TestLarge%03d", i)
		m1 := fmt.Sprintf("mock-%03d-same-a", i)
		m2 := fmt.Sprintf("mock-%03d-same-b", i)
		m3 := fmt.Sprintf("mock-%03d-diff-a", i)
		m4 := fmt.Sprintf("mock-%03d-diff-b", i)
		table[testID] = []string{m1, m2, m3, m4}

		sameBody := fmt.Sprintf("%s-%03d", respPad, i)
		diffBodyA := fmt.Sprintf("%s-diffA-%03d", respPad, i)
		diffBodyB := fmt.Sprintf("%s-diffB-%03d", respPad, i)
		reqBodySame := fmt.Sprintf("%s-%03d", reqPadRepeated, i)
		reqBodyUniqA := fmt.Sprintf("%s-uA-%03d", reqPadUnique, i)
		reqBodyUniqB := fmt.Sprintf("%s-uB-%03d", reqPadUnique, i)

		for idx, spec := range []struct {
			name, path, reqBody, respBody string
		}{
			{m1, fmt.Sprintf("/api/big/%d", i), reqBodySame, sameBody},
			{m2, fmt.Sprintf("/api/big/%d", i), reqBodySame, sameBody},
			{m3, fmt.Sprintf("/api/diff/%d", i), reqBodyUniqA, diffBodyA},
			{m4, fmt.Sprintf("/api/diff/%d", i), reqBodyUniqB, diffBodyB},
		} {
			if i > 0 || idx > 0 {
				sb.WriteString("---\n")
			}
			ts := at.Add(time.Duration(i*10+idx) * time.Millisecond).Format(time.RFC3339Nano)
			fmt.Fprintf(&sb,
				"version: api.keploy.io/v1beta1\nkind: Http\nname: %s\nspec:\n  metadata:\n    type: mocks\n  req:\n    method: POST\n    proto_major: 1\n    proto_minor: 1\n    url: http://api.local%s\n    header:\n      Content-Type: text/plain\n    body: '%s'\n    timestamp: %s\n  resp:\n    status_code: 200\n    header:\n      Content-Type: text/plain\n    body: '%s'\n    timestamp: %s\n  reqTimestampMock: %s\n  resTimestampMock: %s\n",
				spec.name, spec.path, spec.reqBody, ts, spec.respBody, ts, ts, ts,
			)
		}
	}
	rawBytes := []byte(sb.String())
	require.Greater(t, len(rawBytes), 20<<20, "corpus must exceed 20 MiB (> 16 MiB hydrate budget)")
	require.NoError(t, os.WriteFile(filepath.Join(setDir, "mocks.yaml"), rawBytes, 0o644))

	db := mockdb.New(zap.NewNop(), dir, "mocks")
	db.NoIndexCache = true
	ctx := context.Background()

	memSet, err := db.GetTestSetMocks(ctx, set, models.BaseTime, time.Now(), map[string]bool{}, map[string]bool{})
	require.NoError(t, err)
	memLoaded := append(append([]*models.Mock(nil), memSet.Filtered...), memSet.Unfiltered...)

	diskSet, err := db.IndexTestSetMocksWithFallbackBudget(ctx, set, models.BaseTime, time.Now(), map[string]bool{}, map[string]bool{}, fallbackPayloadMemoryBudget())
	require.NoError(t, err)
	diskLoaded := append(append([]*models.Mock(nil), diskSet.Filtered...), diskSet.Unfiltered...)
	require.Len(t, diskLoaded, numTests*4)
	for _, mk := range diskLoaded {
		require.True(t, mk.PayloadOnDisk())
	}

	noise := httpint.NewRepeatReadNoise(models.OutgoingOptions{})
	var memCalls, diskCalls int
	namerFor := func(calls *int) RepeatReadNamer {
		return func(_ string, n httpint.RepeatReadNoise, owned map[string][]*models.Mock) map[string][]models.RepeatRead {
			*calls++
			out := map[string][]models.RepeatRead{}
			for test, mks := range owned {
				type grp struct {
					first     int
					mocks     []string
					answer    string
					oneAnswer bool
					reqBody   string
				}
				groups := map[string]*grp{}
				for idx, mk := range mks {
					call, ans, ok := httpint.RepeatReadOf(mk, n)
					if !ok {
						continue
					}
					g := groups[call]
					if g == nil {
						g = &grp{first: idx, answer: ans, oneAnswer: true, reqBody: mk.Spec.HTTPReq.Body}
						groups[call] = g
					}
					g.mocks = append(g.mocks, mk.Name)
					if ans != g.answer {
						g.oneAnswer = false
					}
				}
				for _, g := range groups {
					if len(g.mocks) >= 2 && g.oneAnswer {
						out[test] = append(out[test], models.RepeatRead{
							Name:  fmt.Sprintf("len=%d", len(g.reqBody)),
							Mocks: g.mocks,
						})
					}
				}
			}
			return out
		}
	}

	unreg := RegisterRepeatReadNamer(namerFor(&memCalls))
	gotMem, err := namedRepeatReads(ctx, set, noise, table, memLoaded)
	unreg()
	require.NoError(t, err)

	unreg = RegisterRepeatReadNamer(namerFor(&diskCalls))
	gotDisk, err := namedRepeatReads(ctx, set, noise, table, diskLoaded)
	unreg()
	require.NoError(t, err)

	require.Equal(t, 1, memCalls)
	require.Equal(t, 1, diskCalls, "> 20 MiB response set must compact and invoke RepeatReadNamer once per set")
	require.Len(t, gotDisk, numTests)
	require.Equal(t, gotMem, gotDisk)
}

func TestFormatRepeatReadHydrateErrReportsExactFailingTest(t *testing.T) {
	slotA := &repeatReadTestSlot{name: "pkg::TestA"}
	slotB := &repeatReadTestSlot{name: "pkg::TestB"}
	pending := []repeatReadPendingMock{
		{slot: slotA, mockIdx: 0, mock: &models.Mock{Name: "mock-a1"}},
		{slot: slotB, mockIdx: 0, mock: &models.Mock{Name: "mock-b1"}},
	}

	// Refusal targeting mock-b1 must report TestB, not TestA (batch[0]).
	refusalErr := &models.MockPayloadRefusal{Mock: "mock-b1", Err: fmt.Errorf("key missing")}
	got := formatRepeatReadHydrateErr("set-1", pending, refusalErr)
	require.Contains(t, got.Error(), `mock "mock-b1"`)
	require.Contains(t, got.Error(), `test "pkg::TestB"`)
	require.NotContains(t, got.Error(), `pkg::TestA`)

	// Payload-source error naming mock-b1 must report TestB, not TestA.
	srcErr := fmt.Errorf("failed to read back mock %q from mocks.yaml: corrupt", "mock-b1")
	got = formatRepeatReadHydrateErr("set-1", pending, srcErr)
	require.Contains(t, got.Error(), `mock "mock-b1"`)
	require.Contains(t, got.Error(), `test "pkg::TestB"`)
	require.NotContains(t, got.Error(), `pkg::TestA`)

	// Batch-wide error across multiple tests must report the set, not TestA.
	got = formatRepeatReadHydrateErr("set-1", pending, context.Canceled)
	require.Contains(t, got.Error(), `set "set-1"`)
	require.NotContains(t, got.Error(), `pkg::TestA`)
}

// TestNamedRepeatReadsDropsHTTPReqBodyRawAndBoundsRetainedSize verifies that
// undecodable request bodies stored in HTTPReq.BodyRaw (e.g. snappy-compressed
// Prometheus remote-write requests) are dropped on the hydrated copy passed to
// RepeatReadNamer, keeping held BodyRaw bytes at 0 and retained slot bytes
// bounded without mutating the original mock or changing repeat-read results.
func TestNamedRepeatReadsDropsHTTPReqBodyRawAndBoundsRetainedSize(t *testing.T) {
	dir := t.TempDir()
	set := "set-rr-bodyraw-snappy"
	setDir := filepath.Join(dir, set)
	require.NoError(t, os.MkdirAll(setDir, 0o755))

	const numTests = 50
	// 50 tests * 2 mocks * 220 KiB raw snappy-like bytes = ~22 MiB raw BodyRaw
	// (> 16 MiB hydrate budget and > 16 MiB scope budget).
	rawPayload := make([]byte, 220<<10)
	for i := range rawPayload {
		rawPayload[i] = byte((i*37 + 0x80) & 0xff)
	}
	rawB64 := base64.StdEncoding.EncodeToString(rawPayload)

	var sb strings.Builder
	table := make(map[string][]string, numTests)
	at := time.Date(2026, 10, 12, 10, 0, 0, 0, time.UTC)
	for i := 0; i < numTests; i++ {
		testID := fmt.Sprintf("prom::TestRemoteWrite%03d", i)
		m1 := fmt.Sprintf("mock-rw-%03d-a", i)
		m2 := fmt.Sprintf("mock-rw-%03d-b", i)
		table[testID] = []string{m1, m2}
		for idx, name := range []string{m1, m2} {
			if i > 0 || idx > 0 {
				sb.WriteString("---\n")
			}
			ts := at.Add(time.Duration(i*10+idx) * time.Millisecond).Format(time.RFC3339Nano)
			fmt.Fprintf(&sb,
				"version: api.keploy.io/v1beta1\nkind: Http\nname: %s\nspec:\n  metadata:\n    type: mocks\n  req:\n    method: POST\n    proto_major: 1\n    proto_minor: 1\n    url: http://prom.local/api/v1/write?tenant=%d\n    header:\n      Content-Encoding: snappy\n      Content-Type: application/x-protobuf\n      X-Prometheus-Remote-Write-Version: 0.1.0\n    body: ''\n    body_raw: %s\n    body_undecoded: true\n    timestamp: %s\n  resp:\n    status_code: 204\n    header: {}\n    body: ''\n    timestamp: %s\n  reqTimestampMock: %s\n  resTimestampMock: %s\n",
				name, i, rawB64, ts, ts, ts, ts,
			)
		}
	}
	yamlBytes := []byte(sb.String())
	require.Greater(t, len(yamlBytes), 20<<20, "corpus must exceed 20 MiB")
	require.NoError(t, os.WriteFile(filepath.Join(setDir, "mocks.yaml"), yamlBytes, 0o644))

	db := mockdb.New(zap.NewNop(), dir, "mocks")
	db.NoIndexCache = true
	ctx := context.Background()

	memSet, err := db.GetTestSetMocks(ctx, set, models.BaseTime, time.Now(), map[string]bool{}, map[string]bool{})
	require.NoError(t, err)
	memLoaded := append(append([]*models.Mock(nil), memSet.Filtered...), memSet.Unfiltered...)
	require.Len(t, memLoaded, numTests*2)
	for _, mk := range memLoaded {
		require.Len(t, mk.Spec.HTTPReq.BodyRaw, len(rawPayload), "decoded in-memory mock must carry full BodyRaw")
	}

	diskSet, err := db.IndexTestSetMocksWithFallbackBudget(ctx, set, models.BaseTime, time.Now(), map[string]bool{}, map[string]bool{}, fallbackPayloadMemoryBudget())
	require.NoError(t, err)
	diskLoaded := append(append([]*models.Mock(nil), diskSet.Filtered...), diskSet.Unfiltered...)
	require.Len(t, diskLoaded, numTests*2)
	for _, mk := range diskLoaded {
		require.True(t, mk.PayloadOnDisk())
	}

	noise := httpint.NewRepeatReadNoise(models.OutgoingOptions{})
	var memCalls, diskCalls int
	var heldBodyRawBytes int64
	namerFor := func(calls *int, trackBodyRaw bool) RepeatReadNamer {
		return func(_ string, n httpint.RepeatReadNoise, owned map[string][]*models.Mock) map[string][]models.RepeatRead {
			*calls++
			out := map[string][]models.RepeatRead{}
			for test, mks := range owned {
				groups := map[string][]string{}
				ansByCall := map[string]string{}
				sameAns := map[string]bool{}
				for _, mk := range mks {
					if trackBodyRaw && mk != nil && mk.Spec.HTTPReq != nil {
						heldBodyRawBytes += int64(len(mk.Spec.HTTPReq.BodyRaw))
					}
					call, ans, ok := httpint.RepeatReadOf(mk, n)
					if !ok {
						continue
					}
					if _, exists := ansByCall[call]; !exists {
						ansByCall[call] = ans
						sameAns[call] = true
					} else if ansByCall[call] != ans {
						sameAns[call] = false
					}
					groups[call] = append(groups[call], mk.Name)
				}
				for call, names := range groups {
					if len(names) >= 2 && sameAns[call] {
						out[test] = append(out[test], models.RepeatRead{
							Name:  "POST /api/v1/write",
							Mocks: names,
						})
					}
				}
			}
			return out
		}
	}

	unreg := RegisterRepeatReadNamer(namerFor(&memCalls, false))
	gotMem, err := namedRepeatReads(ctx, set, noise, table, memLoaded)
	unreg()
	require.NoError(t, err)

	unreg = RegisterRepeatReadNamer(namerFor(&diskCalls, true))
	gotDisk, err := namedRepeatReads(ctx, set, noise, table, diskLoaded)
	unreg()
	require.NoError(t, err)

	require.Equal(t, 1, memCalls)
	require.Equal(t, 1, diskCalls, "compacted BodyRaw set must invoke RepeatReadNamer once per set")
	require.Zero(t, heldBodyRawBytes, "hydrated copies passed to RepeatReadNamer must drop HTTPReq.BodyRaw")
	require.Len(t, gotDisk, numTests)
	require.Equal(t, gotMem, gotDisk)

	// Direct unit check on compactHTTPRespForRepeatRead and finalizeRepeatReadSlot:
	// original mock retains BodyRaw (shallow copy only), compacted copy drops it
	// even when HTTPResp is nil, and retained slot bytes stay small.
	var nonce [16]byte
	orig := &models.Mock{
		Kind: models.HTTP,
		Name: "mock-nil-resp",
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method:        "POST",
				URL:           "http://prom.local/api/v1/write",
				BodyRaw:       models.BinaryBytes(append([]byte(nil), rawPayload...)),
				BodyUndecoded: true,
			},
		},
	}
	compacted := compactHTTPRespForRepeatRead(nonce, orig)
	require.Nil(t, compacted.Spec.HTTPReq.BodyRaw, "compacted copy must drop HTTPReq.BodyRaw even when HTTPResp is nil")
	require.Len(t, orig.Spec.HTTPReq.BodyRaw, len(rawPayload), "original mock must not be mutated")

	ownBytes, deltaBytes := finalizeRepeatReadSlot(nonce, []*models.Mock{compacted}, []int{0}, map[[32]byte]string{}, map[[32]byte]bool{})
	require.Less(t, ownBytes, int64(4<<10), "retained ownBytes must stay tiny after dropping BodyRaw")
	require.Less(t, deltaBytes, int64(4<<10), "retained deltaBytes must stay tiny after dropping BodyRaw")
}
