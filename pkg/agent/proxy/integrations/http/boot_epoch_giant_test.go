//go:build !race

package http_test

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestStartupBootEpoch_GiantCohortPrefersLatestBoot verifies that when a path
// cohort exceeds the giant threshold (>4096, deferred to UnfilteredWindow),
// both matchGiantLax (KEPLOY_PROVEN="") and matchGiantStrict (KEPLOY_PROVEN=1)
// still prefer boot 1's 200 (in chunk 2) over boot 0's 500 (in chunk 1).
func TestStartupBootEpoch_GiantCohortPrefersLatestBoot(t *testing.T) {
	base := time.Date(2026, 12, 9, 11, 35, 0, 0, time.UTC)
	cutoff := base.Add(10 * time.Minute)
	hdrs := http.Header{
		"Host":         {"config-service.internal"},
		"Accept":       {"application/json"},
		"Content-Type": {"application/json"},
	}
	ctx := context.Background()

	pool := make([]*models.Mock, 0, 4282)
	// Fill the 64KB resident window budget with earlier padding mocks so the
	// 4202-mock /v1/giant-boot cohort stays deferred on disk and routes through
	// matchGiantLax / matchGiantStrict.
	for i := 0; i < 80; i++ {
		pad := makeStartupBootMock(
			fmt.Sprintf("budget-pad-%03d", i), "GET", fmt.Sprintf("http://config-service.internal/pad/%d", i),
			200, strings.Repeat("x", 1024), 0, base.Add(time.Duration(i)*time.Millisecond), models.LifetimeSession, models.ConsumeReuse,
		)
		pad.Spec.Metadata["type"] = "mocks"
		pool = append(pool, pad)
	}
	giantBase := base.Add(time.Minute)
	boot0 := makeStartupBootMock(
		"giant-boot0-500", "POST", "http://config-service.internal/v1/giant-boot",
		500, `{"err":"boot0"}`, 0, giantBase.Add(1*time.Millisecond), models.LifetimeSession, models.ConsumeReuse,
	)
	boot0.Spec.Metadata["type"] = "mocks"
	boot0.Spec.HTTPReq.Header["Content-Type"] = "application/json"
	boot0.Spec.HTTPReq.Body = `{"target":"bootstrap"}`
	pool = append(pool, boot0)

	for i := 0; i < 4200; i++ {
		m := makeStartupBootMock(
			fmt.Sprintf("giant-pad-%05d", i), "POST", "http://config-service.internal/v1/giant-boot",
			200, `{"pad":true}`, 0, giantBase.Add(time.Duration(i+2)*time.Millisecond), models.LifetimeSession, models.ConsumeReuse,
		)
		m.Spec.Metadata["type"] = "mocks"
		m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
		m.Spec.HTTPReq.Body = fmt.Sprintf(`{"pad":%d}`, i)
		pool = append(pool, m)
	}

	boot1 := makeStartupBootMock(
		"giant-boot1-200", "POST", "http://config-service.internal/v1/giant-boot",
		200, `{"ok":"boot1"}`, 1, giantBase.Add(2*time.Minute), models.LifetimeSession, models.ConsumeReuse,
	)
	boot1.Spec.Metadata["type"] = "mocks"
	boot1.Spec.HTTPReq.Header["Content-Type"] = "application/json"
	boot1.Spec.HTTPReq.Body = `{"target":"bootstrap"}`
	pool = append(pool, boot1)

	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 64<<10)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(8 << 20)
			disk.SetSortByReqTime()
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			for _, m := range pool {
				if err := disk.Add(m.DeepCopy()); err != nil {
					t.Fatalf("disk.Add: %v", err)
				}
			}
			disk.Finalize()

			win, err := proxy.NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
			if err != nil {
				t.Fatalf("NewUnfilteredWindow: %v", err)
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetUnfilteredWindow(win)
			// Leave startup cutoff unseeded so UnfilteredWindow does not eagerly
			// LoadBefore the giant cohort into RAM; pad-000..079 saturate the
			// 64KB resident budget, forcing /v1/giant-boot onto matchGiantLax /
			// matchGiantStrict.
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, cutoff.Add(time.Hour))

			if win.Stats().ResidentMocks >= 4200 {
				t.Fatalf("cohort did not defer to giant path (resident=%d)", win.Stats().ResidentMocks)
			}

			ok, got, _, _, mErr := httpparser.MatchForWindowTest(ctx, "POST", "http://config-service.internal/v1/giant-boot", hdrs, []byte(`{"target":"bootstrap"}`), mm, mm, nil, true, true)
			if mErr != nil || !ok || got == nil {
				t.Fatalf("giant cohort match failed: ok=%v got=%v err=%v", ok, got, mErr)
			}
			if got.Name != "giant-boot1-200" || got.Spec.HTTPResp.StatusCode != 200 {
				t.Fatalf("giant cohort got %s (HTTP %d), want giant-boot1-200 (200)", got.Name, got.Spec.HTTPResp.StatusCode)
			}
		})
	}
}

type countingGiantMockDB struct {
	*proxy.MockManager
	streamedChunks int
	streamedMocks  int
}

func (c *countingGiantMockDB) StreamWindowOffHeapCohort(kind models.Kind, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	return c.MockManager.StreamWindowOffHeapCohort(kind, keys, chunkSize, func(chunk []*models.Mock) bool {
		c.streamedChunks++
		c.streamedMocks += len(chunk)
		return visit(chunk)
	})
}

func (c *countingGiantMockDB) StreamWindowOffHeapCohortPartitioned(
	kind models.Kind,
	keys []string,
	chunkSize int,
	deferName func(name string) bool,
	visitPrimary func(chunk []*models.Mock) bool,
	between func() bool,
	visitDeferred func(chunk []*models.Mock) bool,
) error {
	return c.MockManager.StreamWindowOffHeapCohortPartitioned(
		kind, keys, chunkSize, deferName,
		func(chunk []*models.Mock) bool {
			c.streamedChunks++
			c.streamedMocks += len(chunk)
			return visitPrimary(chunk)
		},
		between,
		func(chunk []*models.Mock) bool {
			c.streamedChunks++
			c.streamedMocks += len(chunk)
			return visitDeferred(chunk)
		},
	)
}

func makeGiantPollMock(name, method, rawURL string, status int, respBody, reqBody string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks"},
			HTTPReq: &models.HTTPReq{
				Method: models.Method(method),
				URL:    rawURL,
				Header: map[string]string{
					"Host":         "config-service.internal",
					"Accept":       "application/json",
					"Content-Type": "application/json",
				},
				Body: reqBody,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: status,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       respBody,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(5 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimeSession,
			LifetimeDerived: true,
			Consume:         models.ConsumeReuse,
		},
	}
}

// TestStartupBootEpoch_GiantCohortSingleBootFastPathStopsAtFirstChunk verifies
// that when no staged recording carries boot_epoch > 0 (every single-boot and
// legacy recording), giant-cohort HTTP matching stops after the first 2048-mock
// chunk on every call — in both KEPLOY_PROVEN modes and with both zero and
// seeded startup cutoffs — serving the exact baseline sequence.
func TestStartupBootEpoch_GiantCohortSingleBootFastPathStopsAtFirstChunk(t *testing.T) {
	base := time.Date(2026, 12, 9, 11, 35, 0, 0, time.UTC)
	gb := base.Add(time.Minute)
	hdrs := http.Header{
		"Host":         {"config-service.internal"},
		"Accept":       {"application/json"},
		"Content-Type": {"application/json"},
	}
	ctx := context.Background()

	const cohortSize = 4400
	const calls = 10
	pool := make([]*models.Mock, 0, cohortSize+80)
	for i := 0; i < 80; i++ {
		pool = append(pool, makeGiantPollMock(
			fmt.Sprintf("pad-%03d", i), "GET", fmt.Sprintf("http://config-service.internal/pad/%d", i),
			200, strings.Repeat("x", 1024), "", base.Add(time.Duration(i)*time.Millisecond),
		))
	}
	for i := 0; i < cohortSize; i++ {
		pool = append(pool, makeGiantPollMock(
			fmt.Sprintf("poll-%05d", i), "POST", "http://config-service.internal/v1/poll",
			200, fmt.Sprintf(`{"n":%d}`, i), `{"q":"state"}`, gb.Add(time.Duration(i)*time.Millisecond),
		))
	}

	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 64<<10)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(8 << 20)
			disk.SetSortByReqTime()
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			for _, m := range pool {
				if err := disk.Add(m.DeepCopy()); err != nil {
					t.Fatal(err)
				}
			}
			disk.Finalize()

			for _, cut := range []string{"zero", "seeded50"} {
				t.Run("cut="+cut, func(t *testing.T) {
					win, err := proxy.NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
					if err != nil {
						t.Fatal(err)
					}
					mm := proxy.NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SetUnfilteredWindow(win)
					if cut == "seeded50" {
						mm.SeedStartupCutoff(gb.Add(50 * time.Millisecond))
					}
					mm.SetMocksWithWindow(nil, nil, models.BaseTime, gb.Add(time.Hour))
					if win.Stats().ResidentMocks >= cohortSize {
						t.Fatalf("expected giant cohort deferred off-heap, got resident=%d", win.Stats().ResidentMocks)
					}
					pollKeys, _, _ := integrations.ExtractWindowKeys(pool[80])
					if maxEp, ok := integrations.MaxStartupBootEpochOf(mm, mm.StartupCutoff(), models.HTTP, pollKeys[0]); !ok || maxEp != 0 {
						t.Fatalf("MaxStartupBootEpochOf = (%d, %v), want (0, true)", maxEp, ok)
					}

					counting := &countingGiantMockDB{MockManager: mm}
					for i := 0; i < calls; i++ {
						ok, got, _, _, mErr := httpparser.MatchForWindowTest(ctx, "POST", "http://config-service.internal/v1/poll", hdrs, []byte(`{"q":"state"}`), counting, counting, nil, true, true)
						if mErr != nil || !ok || got == nil {
							t.Fatalf("call %d failed: ok=%v got=%v err=%v", i, ok, got, mErr)
						}
						want := fmt.Sprintf("poll-%05d", i)
						if got.Name != want {
							t.Fatalf("call %d got %s, want %s", i, got.Name, want)
						}
					}
					if counting.streamedChunks != calls {
						t.Fatalf("single-boot giant cohort streamed %d chunks across %d calls, want exactly %d (1 chunk/call)", counting.streamedChunks, calls, calls)
					}
					perCall := counting.streamedMocks / calls
					if perCall > 64 {
						t.Fatalf("single-boot giant cohort streamed %d mocks/call, want <= 64", perCall)
					}
				})
			}
		})
	}
}

// TestStartupBootEpoch_GiantMultiBootTieKeepsFirstAndLaxCursorExcludesBoot0
// verifies two multi-boot giant-cohort invariants:
//  1. When chunk 1 and chunk 2 contain equal-epoch (boot 1) candidates while
//     maxBootEpoch=2 forces scanning past chunk 1, betterStartupBootCandidate
//     keeps the earlier chunk-1 fit on ties (never replacing with chunk 2).
//  2. Under KEPLOY_PROVEN="" with a stateful CursorSaturate call inside a giant
//     off-heap cohort, resolveGiantLaxCursor excludes boot 0's 500 and advances
//     through boot 1's 200 and post-cutoff session recordings.
func TestStartupBootEpoch_GiantMultiBootTieKeepsFirstAndLaxCursorExcludesBoot0(t *testing.T) {
	base := time.Date(2026, 12, 9, 11, 35, 0, 0, time.UTC)
	gb := base.Add(time.Minute)
	cutoff := gb.Add(10 * time.Second)
	hdrs := http.Header{
		"Host":         {"config-service.internal"},
		"Accept":       {"application/json"},
		"Content-Type": {"application/json"},
	}
	ctx := context.Background()

	t.Run("tie_keeps_first_fit", func(t *testing.T) {
		for _, proven := range []string{"", "1"} {
			t.Run("proven="+proven, func(t *testing.T) {
				t.Setenv(provenswitch.Env, proven)
				disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 64<<10)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = disk.Close() })
				disk.SetIndexBudget(8 << 20)
				disk.SetSortByReqTime()
				disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

				for i := 0; i < 4400; i++ {
					m := makeGiantPollMock(
						fmt.Sprintf("pad-%05d", i), "POST", "http://config-service.internal/v1/tie",
						200, fmt.Sprintf(`{"n":%d}`, i), fmt.Sprintf(`{"q":"pad-%d"}`, i),
						gb.Add(time.Duration(i)*time.Millisecond+time.Microsecond),
					)
					if i == 4399 {
						// Unrelated endpoint/body with epoch 2 raises maxBootEpoch=2 so
						// matching /v1/tie with boot-1 candidates scans chunk 2 as well.
						m.Spec.Metadata[models.BootEpochMetadataKey] = "2"
					}
					if err := disk.Add(m); err != nil {
						t.Fatal(err)
					}
				}
				firstBoot1 := makeGiantPollMock("tie-boot1-first", "POST", "http://config-service.internal/v1/tie", 200, `{"v":"first"}`, `{"q":"tie"}`, gb.Add(100*time.Millisecond))
				firstBoot1.Spec.Metadata[models.BootEpochMetadataKey] = "1"
				secondBoot1 := makeGiantPollMock("tie-boot1-second", "POST", "http://config-service.internal/v1/tie", 200, `{"v":"second"}`, `{"q":"tie"}`, gb.Add(3000*time.Millisecond))
				secondBoot1.Spec.Metadata[models.BootEpochMetadataKey] = "1"
				if err := disk.Add(firstBoot1); err != nil {
					t.Fatal(err)
				}
				if err := disk.Add(secondBoot1); err != nil {
					t.Fatal(err)
				}
				disk.Finalize()

				win, err := proxy.NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
				if err != nil {
					t.Fatal(err)
				}
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetUnfilteredWindow(win)
				mm.SeedStartupCutoff(cutoff)
				mm.SetMocksWithWindow(nil, nil, models.BaseTime, cutoff.Add(time.Hour))

				ok, got, _, _, mErr := httpparser.MatchForWindowTest(ctx, "POST", "http://config-service.internal/v1/tie", hdrs, []byte(`{"q":"tie"}`), mm, mm, nil, true, true)
				if mErr != nil || !ok || got == nil {
					t.Fatalf("tie match failed: ok=%v got=%v err=%v", ok, got, mErr)
				}
				if got.Name != "tie-boot1-first" {
					t.Fatalf("equal-epoch giant tie got %s, want tie-boot1-first", got.Name)
				}
			})
		}
	})

	t.Run("giant_lax_cursor_multiboot", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		mk := func(name string, status int, body string, epoch int, ts time.Time) *models.Mock {
			m := makeGiantPollMock(name, "POST", "http://config-service.internal/v1/poll", status, body, `{"q":"boot"}`, ts)
			m.Spec.Metadata[models.BootEpochMetadataKey] = strconv.Itoa(epoch)
			m.TestModeInfo.Consume = models.ConsumeCursorSaturate
			return m
		}
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 64<<10)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(8 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
		for i := 0; i < 4300; i++ {
			if err := disk.Add(makeGiantPollMock(
				fmt.Sprintf("pad-%05d", i), "POST", "http://config-service.internal/v1/poll",
				200, fmt.Sprintf(`{"n":%d}`, i), fmt.Sprintf(`{"q":"pad-%d"}`, i),
				gb.Add(time.Duration(i)*time.Millisecond+time.Microsecond),
			)); err != nil {
				t.Fatal(err)
			}
		}
		for _, m := range []*models.Mock{
			mk("boot0-500", 500, `{"err":"boot0"}`, 0, gb.Add(1*time.Second)),
			mk("boot1-200", 200, `{"ok":"boot1"}`, 1, gb.Add(5*time.Second)),
			mk("post-s1", 200, `{"ok":"s1"}`, 1, cutoff.Add(2*time.Second)),
			mk("post-s2", 200, `{"ok":"s2"}`, 1, cutoff.Add(4*time.Second)),
		} {
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
		}
		disk.Finalize()

		win, err := proxy.NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetUnfilteredWindow(win)
		mm.SeedStartupCutoff(cutoff)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, cutoff.Add(time.Hour))

		call := func() string {
			ok, got, _, _, mErr := httpparser.MatchForWindowTest(ctx, "POST", "http://config-service.internal/v1/poll", hdrs, []byte(`{"q":"boot"}`), mm, mm, nil, true, true)
			if mErr != nil || !ok || got == nil {
				t.Fatalf("giant lax cursor call failed: ok=%v got=%v err=%v", ok, got, mErr)
			}
			return got.Name
		}
		wantSeq := []string{"boot1-200", "post-s1", "post-s2", "post-s2"}
		gotSeq := []string{call(), call()}
		mm.SetMocksWithWindow(nil, nil, cutoff, cutoff.Add(time.Hour))
		gotSeq = append(gotSeq, call(), call())
		for i, want := range wantSeq {
			if gotSeq[i] != want {
				t.Fatalf("giant lax cursor call %d got %q, want %q (full seq=%v)", i+1, gotSeq[i], want, gotSeq)
			}
		}
	})
}

// TestStartupBootEpoch_GiantCohortIgnoresPostCutoffAndUnrelatedEpochs verifies
// that a giant untagged HTTP cohort keeps its 1-chunk/call (2048 mocks/call)
// fast path even when:
//  1. the same endpoint has a post-cutoff boot_epoch=1 recording (e.g. a
//     container restarted after test 1 began);
//  2. another endpoint carries a boot_epoch=1 recording (under both zero and
//     seeded startup cutoffs); or
//  3. an unrelated non-HTTP kind carries an unkeyed boot_epoch=2 recording.
func TestStartupBootEpoch_GiantCohortIgnoresPostCutoffAndUnrelatedEpochs(t *testing.T) {
	base := time.Date(2026, 12, 9, 11, 35, 0, 0, time.UTC)
	gb := base.Add(time.Minute)
	hdrs := http.Header{
		"Host":         {"config-service.internal"},
		"Accept":       {"application/json"},
		"Content-Type": {"application/json"},
	}
	ctx := context.Background()

	const cohortSize = 4400
	const calls = 6
	basePool := make([]*models.Mock, 0, cohortSize+80)
	for i := 0; i < 80; i++ {
		basePool = append(basePool, makeGiantPollMock(
			fmt.Sprintf("pad-%03d", i), "GET", fmt.Sprintf("http://config-service.internal/pad/%d", i),
			200, strings.Repeat("x", 1024), "", base.Add(time.Duration(i)*time.Millisecond),
		))
	}
	for i := 0; i < cohortSize; i++ {
		basePool = append(basePool, makeGiantPollMock(
			fmt.Sprintf("poll-%05d", i), "POST", "http://config-service.internal/v1/poll",
			200, fmt.Sprintf(`{"n":%d}`, i), `{"q":"state"}`, gb.Add(time.Duration(i)*time.Millisecond),
		))
	}
	pollKeys, _, _ := integrations.ExtractWindowKeys(basePool[80])

	type scenario struct {
		name     string
		cutoff   time.Time
		inMemory bool
		extra    func() *models.Mock
	}
	scenarios := []scenario{
		{
			name:   "post_cutoff_same_endpoint",
			cutoff: gb.Add(50 * time.Millisecond),
			extra: func() *models.Mock {
				m := makeGiantPollMock("poll-post-boot1", "POST", "http://config-service.internal/v1/poll", 200, `{"n":99999}`, `{"q":"post"}`, gb.Add(time.Duration(cohortSize+1000)*time.Millisecond))
				m.Spec.Metadata[models.BootEpochMetadataKey] = "1"
				return m
			},
		},
		{
			name:   "unrelated_endpoint_zero_cutoff",
			cutoff: time.Time{},
			extra: func() *models.Mock {
				m := makeGiantPollMock("other-boot1", "GET", "http://config-service.internal/v1/other", 200, `{}`, "", gb.Add(10*time.Millisecond))
				m.Spec.Metadata[models.BootEpochMetadataKey] = "1"
				return m
			},
		},
		{
			name:     "in_memory_unrelated_endpoint_zero_cutoff",
			cutoff:   time.Time{},
			inMemory: true,
			extra: func() *models.Mock {
				m := makeGiantPollMock("mem-other-boot1", "GET", "http://config-service.internal/v1/other-mem", 200, `{}`, "", gb.Add(10*time.Millisecond))
				m.Spec.Metadata[models.BootEpochMetadataKey] = "1"
				return m
			},
		},
		{
			name:   "unrelated_endpoint_seeded_cutoff",
			cutoff: gb.Add(50 * time.Millisecond),
			extra: func() *models.Mock {
				m := makeGiantPollMock("other-post-boot1", "GET", "http://config-service.internal/v1/other", 200, `{}`, "", gb.Add(time.Duration(cohortSize+1000)*time.Millisecond))
				m.Spec.Metadata[models.BootEpochMetadataKey] = "1"
				return m
			},
		},
		{
			name:   "unrelated_kind_zero_cutoff",
			cutoff: time.Time{},
			extra: func() *models.Mock {
				return &models.Mock{
					Version: models.GetVersion(),
					Name:    "mongo-boot2",
					Kind:    models.Mongo,
					Spec: models.MockSpec{
						Metadata:         map[string]string{models.BootEpochMetadataKey: "2"},
						ReqTimestampMock: gb.Add(5 * time.Millisecond),
						ResTimestampMock: gb.Add(6 * time.Millisecond),
					},
					TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
				}
			},
		},
	}

	for _, sc := range scenarios {
		for _, proven := range []string{"", "1"} {
			t.Run(fmt.Sprintf("%s/proven=%s", sc.name, proven), func(t *testing.T) {
				t.Setenv(provenswitch.Env, proven)
				disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 64<<10)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = disk.Close() })
				disk.SetIndexBudget(8 << 20)
				disk.SetSortByReqTime()
				disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
				for _, m := range basePool {
					if err := disk.Add(m.DeepCopy()); err != nil {
						t.Fatal(err)
					}
				}
				var memExtras []*models.Mock
				if sc.inMemory {
					memExtras = []*models.Mock{sc.extra()}
				} else {
					if err := disk.Add(sc.extra()); err != nil {
						t.Fatal(err)
					}
				}
				disk.Finalize()

				win, err := proxy.NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
				if err != nil {
					t.Fatal(err)
				}
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetUnfilteredWindow(win)
				if !sc.cutoff.IsZero() {
					mm.SeedStartupCutoff(sc.cutoff)
				}
				mm.SetMocksWithWindow(memExtras, nil, models.BaseTime, gb.Add(time.Hour))
				if win.Stats().ResidentMocks >= cohortSize {
					t.Fatalf("expected giant cohort deferred off-heap, got resident=%d", win.Stats().ResidentMocks)
				}
				if maxEp, ok := integrations.MaxStartupBootEpochOf(mm, mm.StartupCutoff(), models.HTTP, pollKeys[0]); !ok || maxEp != 0 {
					t.Fatalf("MaxStartupBootEpochOf = (%d, %v), want (0, true)", maxEp, ok)
				}

				counting := &countingGiantMockDB{MockManager: mm}
				for i := 0; i < calls; i++ {
					ok, got, _, _, mErr := httpparser.MatchForWindowTest(ctx, "POST", "http://config-service.internal/v1/poll", hdrs, []byte(`{"q":"state"}`), counting, counting, nil, true, true)
					if mErr != nil || !ok || got == nil {
						t.Fatalf("call %d failed: ok=%v got=%v err=%v", i, ok, got, mErr)
					}
					want := fmt.Sprintf("poll-%05d", i)
					if got.Name != want {
						t.Fatalf("call %d got %s, want %s", i, got.Name, want)
					}
				}
				if counting.streamedChunks != calls {
					t.Fatalf("%s streamed %d chunks across %d calls, want exactly %d (1 chunk/call)", sc.name, counting.streamedChunks, calls, calls)
				}
				perCall := counting.streamedMocks / calls
				if perCall > 64 {
					t.Fatalf("%s streamed %d mocks/call, want <= 64", sc.name, perCall)
				}
			})
		}
	}
}

// TestStartupBootEpoch_GiantMultiBootEarlyStopAndCorrelationFastPath verifies:
//  1. On a multi-boot giant cohort whose highest pre-cutoff boot epoch is 1
//     (with a higher post-cutoff epoch-2 mock later on the same endpoint),
//     finding a boot-1 fit in chunk 1 stops immediately at 1 chunk (2048 mocks).
//  2. On a single-boot giant cohort under KEPLOY_PROVEN="" with mockCorrelation
//     enabled, a Tier-2 sameCallBodies match in chunk 1 continues scanning so a
//     Tier-1 correlation match in chunk 2 still wins.
func TestStartupBootEpoch_GiantMultiBootEarlyStopAndCorrelationFastPath(t *testing.T) {
	base := time.Date(2026, 12, 9, 11, 35, 0, 0, time.UTC)
	gb := base.Add(time.Minute)
	cutoff := gb.Add(10 * time.Second)
	hdrs := http.Header{
		"Host":         {"config-service.internal"},
		"Accept":       {"application/json"},
		"Content-Type": {"application/json"},
	}
	ctx := context.Background()

	t.Run("multiboot_early_stop_at_max_epoch", func(t *testing.T) {
		for _, proven := range []string{"", "1"} {
			t.Run("proven="+proven, func(t *testing.T) {
				t.Setenv(provenswitch.Env, proven)
				disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 64<<10)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = disk.Close() })
				disk.SetIndexBudget(8 << 20)
				disk.SetSortByReqTime()
				disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

				for i := 0; i < 4400; i++ {
					m := makeGiantPollMock(
						fmt.Sprintf("early-pad-%05d", i), "POST", "http://config-service.internal/v1/early",
						200, fmt.Sprintf(`{"n":%d}`, i), fmt.Sprintf(`{"q":"pad-%d"}`, i),
						gb.Add(time.Duration(i)*time.Millisecond+time.Microsecond),
					)
					if err := disk.Add(m); err != nil {
						t.Fatal(err)
					}
				}
				// Pre-cutoff boot-1 fit placed in chunk 1.
				boot1 := makeGiantPollMock("early-boot1-chunk1", "POST", "http://config-service.internal/v1/early", 200, `{"v":"b1"}`, `{"q":"target"}`, gb.Add(100*time.Millisecond))
				boot1.Spec.Metadata[models.BootEpochMetadataKey] = "1"
				if err := disk.Add(boot1); err != nil {
					t.Fatal(err)
				}
				// Post-cutoff boot-2 mock on the same endpoint must NOT raise the
				// pre-cutoff max boot epoch above 1.
				postBoot2 := makeGiantPollMock("early-post-boot2", "POST", "http://config-service.internal/v1/early", 200, `{"v":"b2"}`, `{"q":"other"}`, cutoff.Add(30*time.Second))
				postBoot2.Spec.Metadata[models.BootEpochMetadataKey] = "2"
				if err := disk.Add(postBoot2); err != nil {
					t.Fatal(err)
				}
				disk.Finalize()

				win, err := proxy.NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
				if err != nil {
					t.Fatal(err)
				}
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetUnfilteredWindow(win)
				mm.SeedStartupCutoff(cutoff)
				mm.SetMocksWithWindow(nil, nil, models.BaseTime, cutoff.Add(time.Hour))

				earlyKeys, _, _ := integrations.ExtractWindowKeys(boot1)
				if maxEp, ok := integrations.MaxStartupBootEpochOf(mm, mm.StartupCutoff(), models.HTTP, earlyKeys[0]); !ok || maxEp != 1 {
					t.Fatalf("MaxStartupBootEpochOf = (%d, %v), want (1, true)", maxEp, ok)
				}

				counting := &countingGiantMockDB{MockManager: mm}
				ok, got, _, _, mErr := httpparser.MatchForWindowTest(ctx, "POST", "http://config-service.internal/v1/early", hdrs, []byte(`{"q":"target"}`), counting, counting, nil, true, true)
				if mErr != nil || !ok || got == nil {
					t.Fatalf("early-stop match failed: ok=%v got=%v err=%v", ok, got, mErr)
				}
				if got.Name != "early-boot1-chunk1" {
					t.Fatalf("early-stop match got %s, want early-boot1-chunk1", got.Name)
				}
				if counting.streamedChunks == 0 || counting.streamedChunks > 4 {
					t.Fatalf("multi-boot max-epoch fit streamed %d chunks, want 1..4", counting.streamedChunks)
				}
			})
		}
	})

	t.Run("single_boot_tier2_fast_path_preserves_later_correlation", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 64<<10)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(8 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		for i := 0; i < 4400; i++ {
			m := makeGiantPollMock(
				fmt.Sprintf("corr-pad-%05d", i), "POST", "http://config-service.internal/v1/corr",
				200, fmt.Sprintf(`{"n":%d}`, i), fmt.Sprintf(`{"pad":%d}`, i),
				gb.Add(time.Duration(i)*time.Millisecond+time.Microsecond),
			)
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
		}
		// Chunk 1: non-correlated sameCallBodies candidate (different nonce, excused as noise).
		tier2 := makeGiantPollMock("corr-tier2-chunk1", "POST", "http://config-service.internal/v1/corr", 200, `{"winner":"tier2"}`, `{"kind":"order","nonce":"rec-1","status":"same"}`, gb.Add(100*time.Millisecond))
		tier2.Spec.ReqBodyNoise = map[string][]string{"body.nonce": nil}
		if err := disk.Add(tier2); err != nil {
			t.Fatal(err)
		}
		// Chunk 2: Tier-1 correlated candidate on body.nonce.
		tier1 := makeGiantPollMock("corr-tier1-chunk2", "POST", "http://config-service.internal/v1/corr", 200, `{"winner":"tier1","nonce":"rec-2"}`, `{"kind":"order","nonce":"rec-2","status":"same"}`, gb.Add(3000*time.Millisecond))
		tier1.Spec.Correlations = []models.FieldCorrelation{{RequestPath: "body.nonce", ResponsePaths: []string{"body.nonce"}}}
		if err := disk.Add(tier1); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		win, err := proxy.NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetUnfilteredWindow(win)
		mm.SeedStartupCutoff(cutoff)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, cutoff.Add(time.Hour))

		liveBody := []byte(`{"kind":"order","nonce":"live-99","status":"same"}`)
		ok, got, _, _, mErr := httpparser.MatchWithCorrelationForWindowTest(ctx, "POST", "http://config-service.internal/v1/corr", hdrs, liveBody, mm, mm, nil, true, true)
		if mErr != nil || !ok || got == nil {
			t.Fatalf("correlation giant match failed: ok=%v got=%v err=%v", ok, got, mErr)
		}
		if got.Name != "corr-tier1-chunk2" {
			t.Fatalf("correlation giant match got %s, want corr-tier1-chunk2 (Tier-1 correlation in chunk 2 must beat Tier-2 in chunk 1)", got.Name)
		}
	})

	t.Run("unkeyed_config_http_epoch_forces_scan_in_strict", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 64<<10)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(8 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		for i := 0; i < 4400; i++ {
			m := makeGiantPollMock(
				fmt.Sprintf("uk-pad-%05d", i), "POST", "http://config-service.internal/v1/unkeyed-boot",
				200, fmt.Sprintf(`{"n":%d}`, i), fmt.Sprintf(`{"pad":%d}`, i),
				gb.Add(time.Duration(i)*time.Millisecond+time.Microsecond),
			)
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
		}
		// Chunk 1: boot-0 fit.
		boot0 := makeGiantPollMock("unkeyed-boot0-chunk1", "POST", "http://config-service.internal/v1/unkeyed-boot", 500, `{"v":0}`, `{"q":"cfg"}`, gb.Add(100*time.Millisecond))
		boot0.Spec.Metadata[models.BootEpochMetadataKey] = "0"
		if err := disk.Add(boot0); err != nil {
			t.Fatal(err)
		}
		// Chunk 2: pinned type:config HTTP mock (nil window keys -> indexed only
		// under unkeyedByKind[models.HTTP]) carrying boot_epoch=1.
		boot1 := makeGiantPollMock("unkeyed-boot1-chunk2", "POST", "http://config-service.internal/v1/unkeyed-boot", 200, `{"v":1}`, `{"q":"cfg"}`, gb.Add(3000*time.Millisecond))
		boot1.Spec.Metadata["type"] = "config"
		boot1.Spec.Metadata[models.BootEpochMetadataKey] = "1"
		if err := disk.Add(boot1); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		win, err := proxy.NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetUnfilteredWindow(win)
		mm.SeedStartupCutoff(cutoff)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, cutoff.Add(time.Hour))
		// Slide past initial staging so m.startup does not hoist pinned
		// type:config boot1 ahead of off-heap chunk 1; boot1 stays in the
		// session tier at its chronological SortOrder in chunk 2.
		mm.SetMocksWithWindow(nil, nil, cutoff, cutoff.Add(time.Hour))

		counting := &countingGiantMockDB{MockManager: mm}
		ok, got, _, _, mErr := httpparser.MatchForWindowTest(ctx, "POST", "http://config-service.internal/v1/unkeyed-boot", hdrs, []byte(`{"q":"cfg"}`), counting, counting, nil, true, true)
		if mErr != nil || !ok || got == nil {
			t.Fatalf("unkeyed config strict giant match failed: ok=%v got=%v err=%v", ok, got, mErr)
		}
		if got.Name != "unkeyed-boot1-chunk2" {
			t.Fatalf("unkeyed config strict giant match got %s, want unkeyed-boot1-chunk2", got.Name)
		}
		if counting.streamedChunks < 2 {
			t.Fatalf("unkeyed config strict giant match streamed %d chunks, want >= 2", counting.streamedChunks)
		}
	})
}
