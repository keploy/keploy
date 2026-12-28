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
				const (
					userA = "11111111-1111-4111-8111-111111111111"
					userB = "22222222-2222-4222-8222-222222222222"
				)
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
					addUserMock("m-user-A", userA, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", `{"owner":"user-A"}`, recStart)
					addUserMock("m-user-B", userB, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", `{"owner":"user-B"}`, recStart.Add(time.Second))
					for i := 0; i < 5998; i++ {
						uid := fmt.Sprintf("%08x-3333-4333-8333-%012x", i+100, i+100)
						tx := fmt.Sprintf("%08x-4444-4444-8444-%012x", i+100, i+100)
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
					[]byte(fmt.Sprintf(`{"user_id":%q,"tx":"dddddddd-dddd-4ddd-8ddd-dddddddddddd"}`, userB)), mmBA, mmBA, nil, true, true)
				if errB != nil || !okB || gotB == nil || gotB.Name != "m-user-B" {
					t.Fatalf("6000 disk B-first: ok=%v got=%v err=%v, want m-user-B", okB, gotB, errB)
				}
				okA, gotA, _, _, errA := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/user-orders", hdrs,
					[]byte(fmt.Sprintf(`{"user_id":%q,"tx":"eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"}`, userA)), mmBA, mmBA, nil, true, true)
				if errA != nil || !okA || gotA == nil || gotA.Name != "m-user-A" {
					t.Fatalf("6000 disk A-after-B: ok=%v got=%v err=%v, want m-user-A", okA, gotA, errA)
				}

				// Order 2: A, A, B -> A gets m-user-A, second A MUST NOT steal m-user-B, B still gets m-user-B.
				mmAAB := buildTwoUserEnv(t)
				ok1, got1, _, _, err1 := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/user-orders", hdrs,
					[]byte(fmt.Sprintf(`{"user_id":%q,"tx":"cccccccc-cccc-4ccc-8ccc-cccccccccccc"}`, userA)), mmAAB, mmAAB, nil, true, true)
				if err1 != nil || !ok1 || got1 == nil || got1.Name != "m-user-A" {
					t.Fatalf("6000 disk AAB call 1: ok=%v got=%v err=%v, want m-user-A", ok1, got1, err1)
				}
				ok2, got2, _, _, err2 := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/user-orders", hdrs,
					[]byte(fmt.Sprintf(`{"user_id":%q,"tx":"ffffffff-ffff-4fff-8fff-ffffffffffff"}`, userA)), mmAAB, mmAAB, nil, true, true)
				if err2 == nil && ok2 && got2 != nil && got2.Name == "m-user-B" {
					t.Fatalf("6000 disk AAB call 2 (repeat A) stole m-user-B!")
				}
				ok3, got3, _, _, err3 := httpparser.MatchForWindowTest(ctx, "POST", "http://api.internal/v1/user-orders", hdrs,
					[]byte(fmt.Sprintf(`{"user_id":%q,"tx":"99999999-9999-4999-8999-999999999999"}`, userB)), mmAAB, mmAAB, nil, true, true)
				if err3 != nil || !ok3 || got3 == nil || got3.Name != "m-user-B" {
					t.Fatalf("6000 disk AAB call 3 (B after A,A): ok=%v got=%v err=%v, want m-user-B", ok3, got3, err3)
				}
			})
		})
	}
}
