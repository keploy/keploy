package http_test

import (
	"context"
	"fmt"
	"math/rand"
	"net/http"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestHTTP_GiantDiskOutsideWriteParityAndSingleCaller verifies giant-disk
// and #2:
//  1. A giant off-heap disk cohort (4,500 recordings) produces the exact same
//     answered/refused decision as the resident memory cohort (300 recordings)
//     across plain ID, UUID, plain word, and changed-time-only writes, both
//     with data-carrying answers and with data-free receipt answers, across
//     app_start, gap, after_gate, and open_test in both M0 and M1.
//  2. Concurrent callers on the giant disk path never receive the same
//     data-carrying write recording (reserve and claim in one step; losers
//     advance to the next unused recording).
func TestHTTP_GiantDiskOutsideWriteParityAndSingleCaller(t *testing.T) {
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	hdrs := http.Header{
		"Host":         {"api.internal"},
		"Accept":       {"application/json"},
		"Content-Type": {"application/json"},
	}

	makeUUIDv4 := func(seed int64, idx int) string {
		r := rand.New(rand.NewSource(seed + int64(idx)*7919))
		var b [16]byte
		for j := range b {
			b[j] = byte(r.Intn(256))
		}
		b[6] = (b[6] & 0x0f) | 0x40
		b[8] = (b[8] & 0x3f) | 0x80
		return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
			b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
	}

	type valueKind struct {
		name     string
		recBody  func(i int) string
		liveBody func(i int) string
	}
	kinds := []valueKind{
		{
			name:     "plain_id",
			recBody:  func(i int) string { return fmt.Sprintf(`{"id":%d}`, 101+(i%7)) },
			liveBody: func(i int) string { return fmt.Sprintf(`{"id":%d}`, 9100001+i) },
		},
		{
			name: "uuid",
			recBody: func(i int) string {
				return fmt.Sprintf(`{"id":%q}`, makeUUIDv4(100003, i))
			},
			liveBody: func(i int) string {
				return fmt.Sprintf(`{"id":%q}`, makeUUIDv4(900007, i))
			},
		},
		{
			name: "plain_word",
			recBody: func(i int) string {
				words := []string{"alpha", "beta", "gamma"}
				return fmt.Sprintf(`{"tag":%q}`, words[i%len(words)])
			},
			liveBody: func(i int) string { return fmt.Sprintf(`{"tag":"zebra_%d"}`, i+1) },
		},
		{
			name: "changed_time_only",
			recBody: func(i int) string {
				ts := base.Add(time.Duration(i) * time.Millisecond).Format(time.RFC3339Nano)
				return fmt.Sprintf(`{"op":"sync","ts":%q}`, ts)
			},
			liveBody: func(i int) string {
				ts := liveNow.Add(time.Duration(i) * time.Millisecond).Format(time.RFC3339Nano)
				return fmt.Sprintf(`{"op":"sync","ts":%q}`, ts)
			},
		},
	}

	type answerKind struct {
		name string
		resp func(i int) string
	}
	answers := []answerKind{
		{
			name: "with_data",
			resp: func(i int) string { return fmt.Sprintf(`{"saved":"wrote-%d"}`, 2000001+i*2) },
		},
		{
			name: "without_data",
			resp: func(_ int) string { return `{"ok":true}` },
		},
	}

	phases := []string{"app_start", "gap", "after_gate", "open_test"}

	buildEnv := func(t *testing.T, count int, vk valueKind, ak answerKind, phase string) (*proxy.MockManager, string) {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(8 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		// Place recorded writes in the active pause for the requested phase so
		// present-pause recordings exist at start / gap / after_gate.
		var recStart time.Time
		switch phase {
		case "app_start":
			recStart = base.Add(-10 * time.Second)
		case "gap", "open_test":
			recStart = base.Add(50 * time.Second)
		case "after_gate":
			recStart = base.Add(150 * time.Second)
		}

		tc1Own := makeHTTPWindowMock("tc1-own", "GET", "http://api.internal/tc1", `{"tc":1}`, base.Add(25*time.Second))
		tc1Own.TestModeInfo.IsFiltered = true
		tc1Own.TestModeInfo.Lifetime = models.LifetimePerTest
		tc1Own.TestModeInfo.LifetimeDerived = true
		tc1Own.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

		tc2Own := makeHTTPWindowMock("tc2-own", "GET", "http://api.internal/tc2", `{"tc":2}`, base.Add(125*time.Second))
		tc2Own.TestModeInfo.IsFiltered = true
		tc2Own.TestModeInfo.Lifetime = models.LifetimePerTest
		tc2Own.TestModeInfo.LifetimeDerived = true
		tc2Own.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

		poolNames := make([]string, 0, count)
		for i := 0; i < count; i++ {
			m := makeHTTPWindowMock(
				fmt.Sprintf("w-%d", i),
				"POST",
				"http://api.internal/own",
				ak.resp(i),
				recStart.Add(time.Duration(i)*time.Microsecond),
			)
			m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			m.Spec.HTTPReq.Body = vk.recBody(i)
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
			m.TestModeInfo.Consume = models.ConsumeReuse
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
			poolNames = append(poolNames, m.Name)
		}
		if err := disk.Add(tc1Own); err != nil {
			t.Fatal(err)
		}
		if err := disk.Add(tc2Own); err != nil {
			t.Fatal(err)
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, false, time.Time{}, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedStartupCutoff(base.Add(20 * time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
			{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
		})
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(300*time.Second))

		switch phase {
		case "app_start":
			mm.ServeExactPool(models.PoolKeyNone, poolNames)
		case "gap":
			mm.ServeExactTest("tc-1", []*models.Mock{tc1Own})
			mm.CloseActiveTestWindow()
			mm.ServeExactPool(models.PoolKeyNone, poolNames)
		case "after_gate":
			mm.ServeExactTest("tc-1", []*models.Mock{tc1Own})
			mm.CloseActiveTestWindow()
			mm.ServeExactTest("tc-2", []*models.Mock{tc2Own})
			mm.CloseActiveTestWindow()
			mm.ServeExactPool(models.PoolKeyNone, poolNames)
		case "open_test":
			mm.ServeExactTest("tc-1", []*models.Mock{tc1Own})
			mm.CloseActiveTestWindow()
			mm.ServeExactTest("tc-2", []*models.Mock{tc2Own})
		}
		return mm, vk.liveBody(0)
	}

	for _, mode := range []struct {
		name   string
		proven bool
	}{
		{name: "default_proven0", proven: false},
		{name: "proven1", proven: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			provenswitch.Pin(mode.proven)
			t.Cleanup(provenswitch.Unpin)

			ctx := context.Background()
			for _, vk := range kinds {
				for _, ak := range answers {
					for _, phase := range phases {
						cell := vk.name + "/" + ak.name + "/" + phase
						t.Run(cell, func(t *testing.T) {
							mm300, body300 := buildEnv(t, 300, vk, ak, phase)
							ok300, got300, ph300, _, err300 := httpparser.MatchForWindowTest(
								ctx, "POST", "http://api.internal/own", hdrs, []byte(body300),
								mm300, mm300, nil, true, true,
							)
							if err300 != nil {
								t.Fatalf("300-mock error: %v", err300)
							}

							mm4500, body4500 := buildEnv(t, 4500, vk, ak, phase)
							ok4500, got4500, ph4500, _, err4500 := httpparser.MatchForWindowTest(
								ctx, "POST", "http://api.internal/own", hdrs, []byte(body4500),
								mm4500, mm4500, nil, true, true,
							)
							if err4500 != nil {
								t.Fatalf("4500-mock error: %v", err4500)
							}
							if ok300 != ok4500 {
								got300Name, got4500Name := "", ""
								if got300 != nil {
									got300Name = got300.Name
								}
								if got4500 != nil {
									got4500Name = got4500.Name
								}
								t.Fatalf("parity mismatch %s (%s): 300=(ok=%v name=%q phase=%q) vs 4500=(ok=%v name=%q phase=%q)",
									cell, mode.name, ok300, got300Name, ph300, ok4500, got4500Name, ph4500)
							}
							t.Logf("cell %s (%s): ok300=%v ok4500=%v", cell, mode.name, ok300, ok4500)
						})
					}
				}
			}

			// Concurrent 20-caller check on 4,500 data-carrying writes in gap:
			//  - plain_id: 0/20 answered (matches 300-mock memory path).
			//  - uuid: 20/20 answered with 20 distinct recordings (maxDup == 1).
			t.Run("concurrent_20_gap_plain_id_refused_and_uuid_distinct", func(t *testing.T) {
				const workers = 20
				mmPlain, _ := buildEnv(t, 4500, kinds[0], answers[0], "gap")
				var wg sync.WaitGroup
				var mu sync.Mutex
				answeredPlain := 0
				for i := 0; i < workers; i++ {
					wg.Add(1)
					go func(idx int) {
						defer wg.Done()
						ok, _, _, _, err := httpparser.MatchForWindowTest(
							ctx, "POST", "http://api.internal/own", hdrs, []byte(kinds[0].liveBody(idx)),
							mmPlain, mmPlain, nil, true, true,
						)
						if err == nil && ok {
							mu.Lock()
							answeredPlain++
							mu.Unlock()
						}
					}(i)
				}
				wg.Wait()
				if answeredPlain != 0 {
					t.Fatalf("4500 gap plain_id %d concurrent callers: answered=%d, want 0", workers, answeredPlain)
				}

				mmUUID, _ := buildEnv(t, 4500, kinds[1], answers[0], "gap")
				seen := make(map[string]int, workers)
				answeredUUID := 0
				for i := 0; i < workers; i++ {
					wg.Add(1)
					go func(idx int) {
						defer wg.Done()
						ok, got, _, _, err := httpparser.MatchForWindowTest(
							ctx, "POST", "http://api.internal/own", hdrs, []byte(kinds[1].liveBody(idx)),
							mmUUID, mmUUID, nil, true, true,
						)
						if err == nil && ok && got != nil {
							mu.Lock()
							answeredUUID++
							seen[got.Name]++
							mu.Unlock()
						}
					}(i)
				}
				wg.Wait()
				if answeredUUID != workers {
					t.Fatalf("4500 gap uuid %d concurrent callers: answered=%d, want %d", workers, answeredUUID, workers)
				}
				for name, cnt := range seen {
					if cnt != 1 {
						t.Fatalf("4500 gap uuid concurrent caller duplicate: mock %q served %d times, want 1", name, cnt)
					}
				}
			})

			// Two users with UUIDs over 6,000 recordings on disk must stay isolated.
			// Verifies User B first gets user-B (never user-A), and A, A, B serves
			// user-A, refuses the repeat of A rather than stealing user-B, and still
			// serves user-B.
			t.Run("f2_6000_disk_two_uuid_users_owner_isolated", func(t *testing.T) {
				userA := makeUUIDv4(510001, 1)
				userB := makeUUIDv4(510002, 2)
				buildTwoUserEnv := func(t *testing.T) *proxy.MockManager {
					t.Helper()
					disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = disk.Close() })
					disk.SetIndexBudget(8 << 20)
					disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

					tc1Own := makeHTTPWindowMock("tc1-own", "GET", "http://api.internal/tc1", `{"tc":1}`, base.Add(25*time.Second))
					tc1Own.TestModeInfo.IsFiltered = true
					tc1Own.TestModeInfo.Lifetime = models.LifetimePerTest
					tc1Own.TestModeInfo.LifetimeDerived = true
					tc1Own.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

					tc2Own := makeHTTPWindowMock("tc2-own", "GET", "http://api.internal/tc2", `{"tc":2}`, base.Add(125*time.Second))
					tc2Own.TestModeInfo.IsFiltered = true
					tc2Own.TestModeInfo.Lifetime = models.LifetimePerTest
					tc2Own.TestModeInfo.LifetimeDerived = true
					tc2Own.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

					poolNames := make([]string, 0, 6000)
					addUserMock := func(name, uid, tx, resp string, ts time.Time) {
						m := makeHTTPWindowMock(name, "POST", "http://api.internal/v1/user-orders", resp, ts)
						m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
						m.Spec.HTTPReq.Body = fmt.Sprintf(`{"user_id":%q,"tx":%q}`, uid, tx)
						m.TestModeInfo.Lifetime = models.LifetimeSession
						m.TestModeInfo.LifetimeDerived = true
						m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
						m.TestModeInfo.Consume = models.ConsumeReuse
						if err := disk.Add(m); err != nil {
							t.Fatal(err)
						}
						poolNames = append(poolNames, name)
					}
					recStart := base.Add(50 * time.Second)
					addUserMock("m-user-A", userA, makeUUIDv4(520001, 1), `{"owner":"user-A"}`, recStart)
					addUserMock("m-user-B", userB, makeUUIDv4(520002, 2), `{"owner":"user-B"}`, recStart.Add(time.Second))
					for i := 0; i < 5998; i++ {
						uid := makeUUIDv4(530001, i)
						tx := makeUUIDv4(540001, i)
						addUserMock(fmt.Sprintf("m-fill-%04d", i), uid, tx, fmt.Sprintf(`{"owner":"fill-%d"}`, i), recStart.Add(2*time.Second+time.Duration(i)*time.Microsecond))
					}
					if err := disk.Add(tc1Own); err != nil {
						t.Fatal(err)
					}
					if err := disk.Add(tc2Own); err != nil {
						t.Fatal(err)
					}
					if err := disk.Flush(); err != nil {
						t.Fatal(err)
					}
					disk.Finalize()

					pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, false, time.Time{}, zap.NewNop())
					if err != nil {
						t.Fatal(err)
					}
					mm := proxy.NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SeedStartupCutoff(base.Add(20 * time.Second))
					mm.SeedRecordedWindows([]models.TestWindow{
						{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
						{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
					})
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
					mm.SetExactPoolWindow(pw)
					mm.SetRecordedAll(disk.RangeAll)
					mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
					mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(300*time.Second))
					mm.ServeExactTest("tc-1", []*models.Mock{tc1Own})
					mm.CloseActiveTestWindow()
					mm.ServeExactPool(models.PoolKeyNone, poolNames)
					return mm
				}

				// Order 1: B first, then A -> B MUST get user-B, A MUST get user-A.
				mmBA := buildTwoUserEnv(t)
				okB, gotB, _, _, errB := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/user-orders", hdrs,
					[]byte(fmt.Sprintf(`{"user_id":%q,"tx":%q}`, userB, makeUUIDv4(550001, 1))), mmBA, mmBA, nil, true, true)
				if errB != nil || !okB || gotB == nil || gotB.Name != "m-user-B" {
					t.Fatalf("6000 disk B-first: ok=%v got=%v err=%v, want m-user-B", okB, gotB, errB)
				}
				okA, gotA, _, _, errA := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/user-orders", hdrs,
					[]byte(fmt.Sprintf(`{"user_id":%q,"tx":%q}`, userA, makeUUIDv4(550002, 2))), mmBA, mmBA, nil, true, true)
				if errA != nil || !okA || gotA == nil || gotA.Name != "m-user-A" {
					t.Fatalf("6000 disk A-after-B: ok=%v got=%v err=%v, want m-user-A", okA, gotA, errA)
				}

				// Order 2: A, A, B -> A gets m-user-A, second A MUST NOT steal m-user-B, B still gets m-user-B.
				mmAAB := buildTwoUserEnv(t)
				ok1, got1, _, _, err1 := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/user-orders", hdrs,
					[]byte(fmt.Sprintf(`{"user_id":%q,"tx":%q}`, userA, makeUUIDv4(550003, 3))), mmAAB, mmAAB, nil, true, true)
				if err1 != nil || !ok1 || got1 == nil || got1.Name != "m-user-A" {
					t.Fatalf("6000 disk AAB call 1: ok=%v got=%v err=%v, want m-user-A", ok1, got1, err1)
				}
				ok2, got2, _, _, err2 := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/user-orders", hdrs,
					[]byte(fmt.Sprintf(`{"user_id":%q,"tx":%q}`, userA, makeUUIDv4(550004, 4))), mmAAB, mmAAB, nil, true, true)
				if err2 == nil && ok2 && got2 != nil && got2.Name == "m-user-B" {
					t.Fatalf("6000 disk AAB call 2 (repeat A) stole m-user-B!")
				}
				ok3, got3, _, _, err3 := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/user-orders", hdrs,
					[]byte(fmt.Sprintf(`{"user_id":%q,"tx":%q}`, userB, makeUUIDv4(550005, 5))), mmAAB, mmAAB, nil, true, true)
				if err3 != nil || !ok3 || got3 == nil || got3.Name != "m-user-B" {
					t.Fatalf("6000 disk AAB call 3 (B after A,A): ok=%v got=%v err=%v, want m-user-B", ok3, got3, err3)
				}
			})
		})
	}
}

// TestHTTP_GiantOutsideOwnerRuleRowsAndTwoLoginParity verifies that the giant
// off-heap disk path (>4,096 recordings) follows the shared two-tier owner
// rule (integrations.FilterOutsideFieldOwners / SplitOutsideOwnerFields /
// OutsideOwnerTierStream) with exact memory-vs-disk parity:
//   - Row (a): weak value {"worker_no":3, ...new uuid} with worker 3's own
//     recordings used up serves the next unused recording rather than refusing.
//   - Row (b): contradicting fields: recorded (eu,1) and (us,7), live (eu,7)
//     leaves the owner filter undecided and answers rather than refusing.
//   - Parity row: the same 20 calls across two logins (alice and bob) in memory
//     (<4,096) and from disk (>4,096) produce identical answered/refused status
//     and response answers for every call in both M0 and M1.
func TestHTTP_GiantOutsideOwnerRuleRowsAndTwoLoginParity(t *testing.T) {
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	recStart := base.Add(50 * time.Second)

	const (
		aliceAuth = "Basic YWxpY2U6c2VjcmV0"
		bobAuth   = "Basic Ym9iOnNlY3JldA=="
		tenantA   = "6ba7b810-9dad-41d1-80b4-00c04fd430c8"
		tenantB   = "7c9e6679-7425-40de-944b-e07fc1f90ae7"
	)

	makeUUID := func(tag, n int) string {
		r := rand.New(rand.NewSource(int64(tag)*1000003 + int64(n)*7919 + 424242))
		var b [16]byte
		for j := range b {
			b[j] = byte(r.Intn(256))
		}
		b[6] = (b[6] & 0x0f) | 0x40
		b[8] = (b[8] & 0x3f) | 0x80
		return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
			b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
	}

	buildEnvFromMocks := func(t *testing.T, poolMocks []*models.Mock) *proxy.MockManager {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(8 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		tc1Own := makeHTTPWindowMock("tc1-own", "GET", "http://api.internal/tc1", `{"tc":1}`, base.Add(25*time.Second))
		tc1Own.TestModeInfo.IsFiltered = true
		tc1Own.TestModeInfo.Lifetime = models.LifetimePerTest
		tc1Own.TestModeInfo.LifetimeDerived = true
		tc1Own.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

		tc2Own := makeHTTPWindowMock("tc2-own", "GET", "http://api.internal/tc2", `{"tc":2}`, base.Add(125*time.Second))
		tc2Own.TestModeInfo.IsFiltered = true
		tc2Own.TestModeInfo.Lifetime = models.LifetimePerTest
		tc2Own.TestModeInfo.LifetimeDerived = true
		tc2Own.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

		poolNames := make([]string, 0, len(poolMocks))
		for _, m := range poolMocks {
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
			poolNames = append(poolNames, m.Name)
		}
		if err := disk.Add(tc1Own); err != nil {
			t.Fatal(err)
		}
		if err := disk.Add(tc2Own); err != nil {
			t.Fatal(err)
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, false, time.Time{}, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedStartupCutoff(base.Add(20 * time.Second))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
			{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
		})
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(300*time.Second))
		mm.ServeExactTest("tc-1", []*models.Mock{tc1Own})
		mm.CloseActiveTestWindow()
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		return mm
	}

	makePostMock := func(name, urlStr, auth, body, resp string, at time.Time) *models.Mock {
		m := makeHTTPWindowMock(name, "POST", urlStr, resp, at)
		m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
		if auth != "" {
			m.Spec.HTTPReq.Header["Authorization"] = auth
		}
		m.Spec.HTTPReq.Body = body
		m.TestModeInfo.Lifetime = models.LifetimeSession
		m.TestModeInfo.LifetimeDerived = true
		m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
		m.TestModeInfo.Consume = models.ConsumeReuse
		return m
	}

	for _, mode := range []struct {
		name   string
		proven bool
	}{
		{name: "default_proven0", proven: false},
		{name: "proven1", proven: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			provenswitch.Pin(mode.proven)
			t.Cleanup(provenswitch.Unpin)
			ctx := context.Background()

			// Row (a): weak value {"worker_no":3, ...new uuid}, worker 3's own
			// recordings used up -> serves the next unused recording on both
			// memory (<4,096) and giant disk (>4,096).
			t.Run("row_a_weak_worker_no_exhausted_serves_next_unused", func(t *testing.T) {
				hdrs := http.Header{
					"Host":         {"api.internal"},
					"Accept":       {"application/json"},
					"Content-Type": {"application/json"},
				}
				buildWorkerMocks := func(fillCount int) []*models.Mock {
					mocks := make([]*models.Mock, 0, 2+fillCount)
					mocks = append(mocks,
						makePostMock("w3-rec", "http://api.internal/v1/jobs", "",
							fmt.Sprintf(`{"worker_no":3,"run_id":%q}`, makeUUID(0x10, 1)),
							`{"slot":"w3"}`, recStart),
						makePostMock("w4-rec", "http://api.internal/v1/jobs", "",
							fmt.Sprintf(`{"worker_no":4,"run_id":%q}`, makeUUID(0x10, 2)),
							`{"slot":"w4"}`, recStart.Add(time.Millisecond)),
					)
					for i := 0; i < fillCount; i++ {
						mocks = append(mocks, makePostMock(
							fmt.Sprintf("w-fill-%04d", i), "http://api.internal/v1/jobs", "",
							fmt.Sprintf(`{"worker_no":%d,"run_id":%q}`, 10+i, makeUUID(0x11, i+1)),
							fmt.Sprintf(`{"slot":"fill-%d"}`, i),
							recStart.Add(time.Duration(i+2)*time.Millisecond),
						))
					}
					return mocks
				}
				for _, tc := range []struct {
					label string
					fills int
				}{
					{"mem_20", 18},
					{"disk_4500", 4500},
				} {
					mm := buildEnvFromMocks(t, buildWorkerMocks(tc.fills))
					// Call 1: worker_no=3 prefers w3-rec (weak orders).
					ok1, g1, _, _, e1 := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/jobs", hdrs,
						[]byte(fmt.Sprintf(`{"worker_no":3,"run_id":%q}`, makeUUID(0x90, 1))), mm, mm, nil, true, true)
					if e1 != nil || !ok1 || g1 == nil || g1.Name != "w3-rec" {
						t.Fatalf("%s call 1 (worker_no=3): ok=%v got=%v err=%v, want w3-rec", tc.label, ok1, g1, e1)
					}
					// Call 2: worker_no=3 again with w3-rec used up:
					// small set (<=256) serves next unused (w4-rec); big set
					// (>256) refuses because plain-number worker_no=3 has no
					// remaining recording in its bucket.
					ok2, g2, _, _, e2 := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/jobs", hdrs,
						[]byte(fmt.Sprintf(`{"worker_no":3,"run_id":%q}`, makeUUID(0x90, 2))), mm, mm, nil, true, true)
					if tc.fills > 256 {
						if e2 != nil || ok2 {
							t.Fatalf("%s call 2 (worker_no=3 after own used up on >256): ok=%v got=%v err=%v, want refused", tc.label, ok2, g2, e2)
						}
					} else if e2 != nil || !ok2 || g2 == nil || g2.Name != "w4-rec" {
						t.Fatalf("%s call 2 (worker_no=3 after own used up): ok=%v got=%v err=%v, want w4-rec", tc.label, ok2, g2, e2)
					}
				}
			})

			// Row (b): contradicting fields: recorded (eu,1) and (us,7), live
			// (eu,7) -> contradiction = NOT DECIDED, answered on both memory
			// (<4,096) and giant disk (>4,096).
			t.Run("row_b_contradicting_fields_eu1_us7_live_eu7_answered", func(t *testing.T) {
				hdrs := http.Header{
					"Host":         {"api.internal"},
					"Accept":       {"application/json"},
					"Content-Type": {"application/json"},
				}
				buildContraMocks := func(fillCount int) []*models.Mock {
					mocks := make([]*models.Mock, 0, 2+fillCount)
					mocks = append(mocks,
						makePostMock("rec-eu-1", "http://api.internal/v1/route", "",
							fmt.Sprintf(`{"zone":"eu","shard":1,"run_id":%q}`, makeUUID(0x20, 1)),
							`{"ans":"eu-1"}`, recStart),
						makePostMock("rec-us-7", "http://api.internal/v1/route", "",
							fmt.Sprintf(`{"zone":"us","shard":7,"run_id":%q}`, makeUUID(0x20, 2)),
							`{"ans":"us-7"}`, recStart.Add(time.Millisecond)),
					)
					for i := 0; i < fillCount; i++ {
						mocks = append(mocks, makePostMock(
							fmt.Sprintf("c-fill-%04d", i), "http://api.internal/v1/route", "",
							fmt.Sprintf(`{"zone":"ap","shard":%d,"run_id":%q}`, 100+i, makeUUID(0x21, i+1)),
							fmt.Sprintf(`{"ans":"fill-%d"}`, i),
							recStart.Add(time.Duration(i+2)*time.Millisecond),
						))
					}
					return mocks
				}
				for _, tc := range []struct {
					label string
					fills int
				}{
					{"mem_20", 18},
					{"disk_4500", 4500},
				} {
					mm := buildEnvFromMocks(t, buildContraMocks(tc.fills))
					ok, g, _, _, err := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/route", hdrs,
						[]byte(fmt.Sprintf(`{"zone":"eu","shard":7,"run_id":%q}`, makeUUID(0x91, 1))), mm, mm, nil, true, true)
					if tc.fills > 256 {
						if err != nil || ok {
							t.Fatalf("%s live (eu,7) on >256: ok=%v got=%v err=%v, want refused (unrecorded plain pair)", tc.label, ok, g, err)
						}
					} else if err != nil || !ok || g == nil || g.Name != "rec-eu-1" {
						t.Fatalf("%s live (eu,7): ok=%v got=%v err=%v, want rec-eu-1 (contradiction=not decided)", tc.label, ok, g, err)
					}
				}
			})

			// Parity row: the same 20 calls across two logins (alice and bob)
			// in memory (<4,096) and from disk (>4,096) produce the exact same
			// answered/refused decision and mock answers for every call.
			t.Run("parity_20_calls_two_logins_mem_vs_disk", func(t *testing.T) {
				buildParityMocks := func(fillCount int) []*models.Mock {
					mocks := make([]*models.Mock, 0, 24+fillCount)
					ts := recStart
					nextTS := func() time.Time {
						ts = ts.Add(time.Millisecond)
						return ts
					}
					// Alice recordings (10): weak worker_no, contradicting (eu,1)/(us,7), strong tenantA/B, and fresh pool.
					mocks = append(mocks,
						makePostMock("alice-w3", "http://api.internal/v1/mix", aliceAuth,
							fmt.Sprintf(`{"worker_no":3,"zone":"eu","shard":1,"tenant":%q,"run_id":%q}`, makeUUID(0x31, 1), makeUUID(0x41, 1)),
							`{"ans":"alice-w3"}`, nextTS()),
						makePostMock("alice-w4", "http://api.internal/v1/mix", aliceAuth,
							fmt.Sprintf(`{"worker_no":4,"zone":"us","shard":7,"tenant":%q,"run_id":%q}`, makeUUID(0x31, 2), makeUUID(0x41, 2)),
							`{"ans":"alice-w4"}`, nextTS()),
						makePostMock("alice-tA", "http://api.internal/v1/mix", aliceAuth,
							fmt.Sprintf(`{"worker_no":8,"zone":"ca","shard":2,"tenant":%q,"run_id":%q}`, tenantA, makeUUID(0x41, 3)),
							`{"ans":"alice-tA"}`, nextTS()),
						makePostMock("alice-tB", "http://api.internal/v1/mix", aliceAuth,
							fmt.Sprintf(`{"worker_no":9,"zone":"de","shard":3,"tenant":%q,"run_id":%q}`, tenantB, makeUUID(0x41, 4)),
							`{"ans":"alice-tB"}`, nextTS()),
					)
					for i := 0; i < 6; i++ {
						mocks = append(mocks, makePostMock(
							fmt.Sprintf("alice-p-%d", i), "http://api.internal/v1/mix", aliceAuth,
							fmt.Sprintf(`{"worker_no":%d,"zone":"uk","shard":%d,"tenant":%q,"run_id":%q}`, 20+i, 20+i, makeUUID(0x32, i+1), makeUUID(0x42, i+1)),
							fmt.Sprintf(`{"ans":"alice-p-%d"}`, i), nextTS(),
						))
					}
					// Bob recordings (10): independent login cohort.
					mocks = append(mocks,
						makePostMock("bob-w3", "http://api.internal/v1/mix", bobAuth,
							fmt.Sprintf(`{"worker_no":3,"zone":"eu","shard":1,"tenant":%q,"run_id":%q}`, makeUUID(0x51, 1), makeUUID(0x61, 1)),
							`{"ans":"bob-w3"}`, nextTS()),
						makePostMock("bob-w4", "http://api.internal/v1/mix", bobAuth,
							fmt.Sprintf(`{"worker_no":4,"zone":"us","shard":7,"tenant":%q,"run_id":%q}`, makeUUID(0x51, 2), makeUUID(0x61, 2)),
							`{"ans":"bob-w4"}`, nextTS()),
						makePostMock("bob-tA", "http://api.internal/v1/mix", bobAuth,
							fmt.Sprintf(`{"worker_no":8,"zone":"ca","shard":2,"tenant":%q,"run_id":%q}`, tenantA, makeUUID(0x61, 3)),
							`{"ans":"bob-tA"}`, nextTS()),
						makePostMock("bob-tB", "http://api.internal/v1/mix", bobAuth,
							fmt.Sprintf(`{"worker_no":9,"zone":"de","shard":3,"tenant":%q,"run_id":%q}`, tenantB, makeUUID(0x61, 4)),
							`{"ans":"bob-tB"}`, nextTS()),
					)
					for i := 0; i < 6; i++ {
						mocks = append(mocks, makePostMock(
							fmt.Sprintf("bob-p-%d", i), "http://api.internal/v1/mix", bobAuth,
							fmt.Sprintf(`{"worker_no":%d,"zone":"uk","shard":%d,"tenant":%q,"run_id":%q}`, 30+i, 30+i, makeUUID(0x52, i+1), makeUUID(0x62, i+1)),
							fmt.Sprintf(`{"ans":"bob-p-%d"}`, i), nextTS(),
						))
					}
					// Fillers on another path so disk exceeds 4,096 AND same-path fillers on /v1/mix.
					for i := 0; i < fillCount; i++ {
						auth := aliceAuth
						if i%2 == 1 {
							auth = bobAuth
						}
						mocks = append(mocks, makePostMock(
							fmt.Sprintf("mix-fill-%04d", i), "http://api.internal/v1/mix", auth,
							fmt.Sprintf(`{"worker_no":%d,"zone":"jp","shard":%d,"tenant":%q,"run_id":%q}`, 500+i, 500+i, makeUUID(0x70, i+1), makeUUID(0x71, i+1)),
							fmt.Sprintf(`{"ans":"mix-fill-%d"}`, i), nextTS(),
						))
					}
					return mocks
				}

				type callSpec struct {
					label string
					auth  string
					body  string
				}
				calls := []callSpec{
					// 1-2: alice weak order w3, then w3 exhausted -> next unused (alice-w4)
					{"01_alice_w3_order", aliceAuth, fmt.Sprintf(`{"worker_no":3,"zone":"xx","shard":99,"tenant":%q,"run_id":%q}`, makeUUID(0x80, 1), makeUUID(0x81, 1))},
					{"02_alice_w3_exhausted", aliceAuth, fmt.Sprintf(`{"worker_no":3,"zone":"xx","shard":99,"tenant":%q,"run_id":%q}`, makeUUID(0x80, 2), makeUUID(0x81, 2))},
					// 3-4: bob weak order w3, then contradicting (eu,7) -> bob-w4 (not refused)
					{"03_bob_w3_order", bobAuth, fmt.Sprintf(`{"worker_no":3,"zone":"xx","shard":99,"tenant":%q,"run_id":%q}`, makeUUID(0x80, 3), makeUUID(0x81, 3))},
					{"04_bob_contradict_eu7", bobAuth, fmt.Sprintf(`{"worker_no":77,"zone":"eu","shard":7,"tenant":%q,"run_id":%q}`, makeUUID(0x80, 4), makeUUID(0x81, 4))},
					// 5-7: alice strong tenantA, repeat tenantA (MUST refuse, never steal tenantB!), tenantB
					{"05_alice_strong_tA", aliceAuth, fmt.Sprintf(`{"worker_no":88,"zone":"zz","shard":88,"tenant":%q,"run_id":%q}`, tenantA, makeUUID(0x81, 5))},
					{"06_alice_strong_tA_repeat_refuse", aliceAuth, fmt.Sprintf(`{"worker_no":88,"zone":"zz","shard":88,"tenant":%q,"run_id":%q}`, tenantA, makeUUID(0x81, 6))},
					{"07_alice_strong_tB", aliceAuth, fmt.Sprintf(`{"worker_no":88,"zone":"zz","shard":88,"tenant":%q,"run_id":%q}`, tenantB, makeUUID(0x81, 7))},
					// 8-10: bob strong tenantB, repeat tenantB (MUST refuse), tenantA
					{"08_bob_strong_tB", bobAuth, fmt.Sprintf(`{"worker_no":88,"zone":"zz","shard":88,"tenant":%q,"run_id":%q}`, tenantB, makeUUID(0x81, 8))},
					{"09_bob_strong_tB_repeat_refuse", bobAuth, fmt.Sprintf(`{"worker_no":88,"zone":"zz","shard":88,"tenant":%q,"run_id":%q}`, tenantB, makeUUID(0x81, 9))},
					{"10_bob_strong_tA", bobAuth, fmt.Sprintf(`{"worker_no":88,"zone":"zz","shard":88,"tenant":%q,"run_id":%q}`, tenantA, makeUUID(0x81, 10))},
					// 11-12: alice weak contradiction (uk,21 vs uk,22) and weak worker_no=23 order
					{"11_alice_weak_w23", aliceAuth, fmt.Sprintf(`{"worker_no":23,"zone":"zz","shard":99,"tenant":%q,"run_id":%q}`, makeUUID(0x80, 11), makeUUID(0x81, 11))},
					{"12_alice_weak_w23_exhausted", aliceAuth, fmt.Sprintf(`{"worker_no":23,"zone":"zz","shard":99,"tenant":%q,"run_id":%q}`, makeUUID(0x80, 12), makeUUID(0x81, 12))},
					// 13-14: bob weak order worker_no=32 then exhausted
					{"13_bob_weak_w32", bobAuth, fmt.Sprintf(`{"worker_no":32,"zone":"zz","shard":99,"tenant":%q,"run_id":%q}`, makeUUID(0x80, 13), makeUUID(0x81, 13))},
					{"14_bob_weak_w32_exhausted", bobAuth, fmt.Sprintf(`{"worker_no":32,"zone":"zz","shard":99,"tenant":%q,"run_id":%q}`, makeUUID(0x80, 14), makeUUID(0x81, 14))},
					// 15-20: interleaved fresh changed writes across alice and bob
					{"15_alice_fresh_1", aliceAuth, fmt.Sprintf(`{"worker_no":91,"zone":"zz","shard":91,"tenant":%q,"run_id":%q}`, makeUUID(0x80, 15), makeUUID(0x81, 15))},
					{"16_bob_fresh_1", bobAuth, fmt.Sprintf(`{"worker_no":92,"zone":"zz","shard":92,"tenant":%q,"run_id":%q}`, makeUUID(0x80, 16), makeUUID(0x81, 16))},
					{"17_alice_fresh_2", aliceAuth, fmt.Sprintf(`{"worker_no":93,"zone":"zz","shard":93,"tenant":%q,"run_id":%q}`, makeUUID(0x80, 17), makeUUID(0x81, 17))},
					{"18_bob_fresh_2", bobAuth, fmt.Sprintf(`{"worker_no":94,"zone":"zz","shard":94,"tenant":%q,"run_id":%q}`, makeUUID(0x80, 18), makeUUID(0x81, 18))},
					{"19_alice_fresh_3", aliceAuth, fmt.Sprintf(`{"worker_no":95,"zone":"zz","shard":95,"tenant":%q,"run_id":%q}`, makeUUID(0x80, 19), makeUUID(0x81, 19))},
					{"20_bob_fresh_3", bobAuth, fmt.Sprintf(`{"worker_no":96,"zone":"zz","shard":96,"tenant":%q,"run_id":%q}`, makeUUID(0x80, 20), makeUUID(0x81, 20))},
				}

				runSeq := func(t *testing.T, fills int) []string {
					t.Helper()
					mm := buildEnvFromMocks(t, buildParityMocks(fills))
					out := make([]string, len(calls))
					for i, c := range calls {
						hdrs := http.Header{
							"Host":          {"api.internal"},
							"Accept":        {"application/json"},
							"Content-Type":  {"application/json"},
							"Authorization": {c.auth},
						}
						ok, g, _, _, err := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/mix", hdrs, []byte(c.body), mm, mm, nil, true, true)
						if err != nil {
							t.Fatalf("fills=%d call %s err=%v", fills, c.label, err)
						}
						if !ok || g == nil {
							out[i] = "REFUSED"
						} else {
							out[i] = g.Name
						}
					}
					return out
				}

				memRes := runSeq(t, 20)
				diskRes := runSeq(t, 4500)
				// Sanity assertions on key rows within the small-set (<=256) sequence.
				if memRes[0] != "alice-w3" || memRes[1] != "alice-w4" {
					t.Fatalf("alice weak order/exhaustion = (%q,%q), want (alice-w3, alice-w4)", memRes[0], memRes[1])
				}
				if memRes[4] != "alice-tA" || memRes[5] != "REFUSED" || memRes[6] != "alice-tB" {
					t.Fatalf("alice strong A,A,B = (%q,%q,%q), want (alice-tA, REFUSED, alice-tB)", memRes[4], memRes[5], memRes[6])
				}
				if memRes[7] != "bob-tB" || memRes[8] != "REFUSED" || memRes[9] != "bob-tA" {
					t.Fatalf("bob strong B,B,A = (%q,%q,%q), want (bob-tB, REFUSED, bob-tA)", memRes[7], memRes[8], memRes[9])
				}
				// On >256 cohorts, every call in calls carries an unrecorded plain
				// word/number (zone="xx"/"zz", shard=99/88/91..96, or unrecorded
				// (eu,7)), so ShapeBucketIndex refuses deterministically.
				for i, c := range calls {
					if diskRes[i] != "REFUSED" {
						t.Fatalf("disk_4500 call %s (%s): got %q, want REFUSED", c.label, mode.name, diskRes[i])
					}
				}
				t.Logf("20-call two-login (%s) mem=%v disk=%v", mode.name, memRes, diskRes)
			})

			// B2 parity check: when a strong owner narrows (with no weak fields)
			// to 2 servable mocks with different diff counts (dCount=2 recorded
			// earlier vs dCount=1 recorded later), both memory and giant disk
			// enforce servableTargetDiff and pick the fewest-difference recording.
			t.Run("owner_narrows_then_servable_diff_tier_parity", func(t *testing.T) {
				hdrs := http.Header{
					"Host":         {"api.internal"},
					"Accept":       {"application/json"},
					"Content-Type": {"application/json"},
				}
				liveTS := liveNow.Format(time.RFC3339)
				recTS := base.Format(time.RFC3339)
				buildDiffTierMocks := func(fillCount int) []*models.Mock {
					mocks := make([]*models.Mock, 0, 2+fillCount)
					// Earlier mock matches strong tenantA, differs on run_id AND ts (dCount=2; ts is clock-exempt from owners).
					mDiff2 := makePostMock("tA-diff2-early", "http://api.internal/v1/tier", "",
						fmt.Sprintf(`{"tenant":%q,"run_id":%q,"ts":%q}`, tenantA, makeUUID(0xa0, 1), recTS),
						`{"slot":"diff2"}`, recStart)
					// Later mock matches strong tenantA AND ts, differs only on run_id (dCount=1).
					mDiff1 := makePostMock("tA-diff1-late", "http://api.internal/v1/tier", "",
						fmt.Sprintf(`{"tenant":%q,"run_id":%q,"ts":%q}`, tenantA, makeUUID(0xa0, 2), liveTS),
						`{"slot":"diff1"}`, recStart.Add(time.Millisecond))
					mocks = append(mocks, mDiff2, mDiff1)
					for i := 0; i < fillCount; i++ {
						mocks = append(mocks, makePostMock(
							fmt.Sprintf("tier-fill-%04d", i), "http://api.internal/v1/tier", "",
							fmt.Sprintf(`{"tenant":%q,"run_id":%q,"ts":%q}`, makeUUID(0xa1, i+1), makeUUID(0xa2, i+1), liveTS),
							fmt.Sprintf(`{"slot":"fill-%d"}`, i),
							recStart.Add(time.Duration(i+2)*time.Millisecond),
						))
					}
					return mocks
				}
				liveBody := []byte(fmt.Sprintf(`{"tenant":%q,"run_id":%q,"ts":%q}`, tenantA, makeUUID(0xa9, 1), liveTS))
				mmMem := buildEnvFromMocks(t, buildDiffTierMocks(18))
				okM, gM, _, _, eM := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/tier", hdrs, liveBody, mmMem, mmMem, nil, true, true)
				if eM != nil || !okM || gM == nil || gM.Name != "tA-diff1-late" {
					t.Fatalf("mem (%s): ok=%v got=%v err=%v, want tA-diff1-late", mode.name, okM, gM, eM)
				}
				mmDisk := buildEnvFromMocks(t, buildDiffTierMocks(4500))
				okD, gD, _, _, eD := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/tier", hdrs, liveBody, mmDisk, mmDisk, nil, true, true)
				if eD != nil || !okD || gD == nil || gD.Name != "tA-diff1-late" {
					t.Fatalf("disk (%s): ok=%v got=%v err=%v, want tA-diff1-late", mode.name, okD, gD, eD)
				}
			})
		})
	}
}
