package proxy

import (
	"strconv"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func makeBootEpochHTTPMock(name, rawURL string, status int, epoch int, ts time.Time, tagEpoch bool) *models.Mock {
	md := map[string]string{"type": "mocks"}
	if tagEpoch {
		md[models.BootEpochMetadataKey] = strconv.Itoa(epoch)
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: md,
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    rawURL,
				Header: map[string]string{"Host": "config-service.internal"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: status,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       `{"status":` + strconv.Itoa(status) + `}`,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(5 * time.Millisecond),
		},
	}
}

// TestStartupBootEpoch_PrefersLastRecordedBootAndFallsBack verifies that the
// startup tier orders mocks from the LAST recorded boot first across every read
// door (GetStartupMocks, GetStartupMocksByKind, GetSessionMocks,
// RangeSessionMocksWithKey, and exactView backgroundOrder), preserves
// chronological order within each boot epoch, falls back to earlier boots when
// no later-boot mock matches, and keeps the ordering intact after RearmAppStart.
func TestStartupBootEpoch_PrefersLastRecordedBootAndFallsBack(t *testing.T) {
	base := time.Date(2026, 12, 9, 11, 17, 0, 0, time.UTC)

	for _, proven := range []string{"", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			boot0Err := makeBootEpochHTTPMock("mock-boot0-500", "http://config-service.internal/v1/bootstrap-config", 500, 0, base.Add(1*time.Second), true)
			boot0Only := makeBootEpochHTTPMock("mock-boot0-only", "http://config-service.internal/cold-init", 200, 0, base.Add(2*time.Second), true)
			boot1First := makeBootEpochHTTPMock("mock-boot1-200-a", "http://config-service.internal/v1/bootstrap-config", 200, 1, base.Add(10*time.Second), true)
			boot1Second := makeBootEpochHTTPMock("mock-boot1-200-b", "http://config-service.internal/v1/bootstrap-config", 200, 1, base.Add(11*time.Second), true)

			for _, staging := range []string{"initial_basetime", "explicit_three_tier"} {
				t.Run(staging, func(t *testing.T) {
					mm := NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(func() { mm.Close() })

					mocks := []*models.Mock{
						boot0Err.DeepCopy(),
						boot0Only.DeepCopy(),
						boot1First.DeepCopy(),
						boot1Second.DeepCopy(),
					}
					if staging == "initial_basetime" {
						mm.SetMocksWithWindow(mocks, nil, models.BaseTime, base.Add(time.Hour))
					} else {
						mm.SetMocksWithWindowThreeTier(nil, nil, mocks, models.BaseTime, base.Add(time.Hour))
					}

					checkOrder := func(label string) {
						t.Helper()
						want := []string{"mock-boot1-200-a", "mock-boot1-200-b", "mock-boot0-500", "mock-boot0-only"}

						checkSlice := func(door string, got []*models.Mock) {
							t.Helper()
							if len(got) != len(want) {
								t.Fatalf("%s %s: len=%d, want %d", label, door, len(got), len(want))
							}
							for i, w := range want {
								if got[i].Name != w {
									t.Fatalf("%s %s[%d] = %q (epoch=%d), want %q", label, door, i, got[i].Name, models.BootEpochOf(got[i]), w)
								}
							}
						}

						st, err := mm.GetStartupMocks()
						if err != nil {
							t.Fatalf("%s GetStartupMocks: %v", label, err)
						}
						checkSlice("GetStartupMocks", st)

						byKind, err := mm.GetStartupMocksByKind(models.HTTP)
						if err != nil {
							t.Fatalf("%s GetStartupMocksByKind: %v", label, err)
						}
						checkSlice("GetStartupMocksByKind", byKind)

						sess, err := mm.GetSessionMocks()
						if err != nil {
							t.Fatalf("%s GetSessionMocks: %v", label, err)
						}
						checkSlice("GetSessionMocks", sess)

						ix := &integrations.MockIndex{Keys: func(m *models.Mock) []string {
							if m != nil && m.Spec.HTTPReq != nil {
								return []string{m.Spec.HTTPReq.URL}
							}
							return nil
						}}
						var keyed []*models.Mock
						if err := mm.RangeSessionMocksWithKey(ix, "http://config-service.internal/v1/bootstrap-config", func(m *models.Mock) bool {
							keyed = append(keyed, m)
							return true
						}); err != nil {
							t.Fatalf("%s RangeSessionMocksWithKey: %v", label, err)
						}
						wantKeyed := []string{"mock-boot1-200-a", "mock-boot1-200-b", "mock-boot0-500"}
						if len(keyed) != len(wantKeyed) {
							t.Fatalf("%s RangeSessionMocksWithKey: len=%d, want %d", label, len(keyed), len(wantKeyed))
						}
						for i, w := range wantKeyed {
							if keyed[i].Name != w {
								t.Fatalf("%s RangeSessionMocksWithKey[%d] = %q, want %q", label, i, keyed[i].Name, w)
							}
						}
						// Fallback to boot 0 when boot 1 has no match.
						var fallback []*models.Mock
						if err := mm.RangeSessionMocksWithKey(ix, "http://config-service.internal/cold-init", func(m *models.Mock) bool {
							fallback = append(fallback, m)
							return true
						}); err != nil {
							t.Fatalf("%s RangeSessionMocksWithKey(cold-init): %v", label, err)
						}
						if len(fallback) != 1 || fallback[0].Name != "mock-boot0-only" {
							t.Fatalf("%s fallback(cold-init) = %v, want [mock-boot0-only]", label, fallback)
						}
					}

					checkOrder("first_instance")

					// Simulate an app restart before the first test: RearmAppStart must
					// re-stage the startup tier with boot 1 still strictly ahead of boot 0.
					if err := mm.RearmAppStart(); err != nil {
						t.Fatalf("RearmAppStart: %v", err)
					}
					checkOrder("restarted_instance")
				})
			}
		})
	}
}

// TestStartupBootEpoch_BackgroundOrderPrefersLastBoot verifies that exactView's
// backgroundOrder (used under KEPLOY_PROVEN=1 when background rules are active)
// keeps higher boot epochs ahead of earlier boots instead of re-sorting boot 0
// back in front of boot 1 by ReqTimestampMock.
func TestStartupBootEpoch_BackgroundOrderPrefersLastBoot(t *testing.T) {
	base := time.Date(2026, 12, 9, 11, 17, 0, 0, time.UTC)
	boot0 := makeBootEpochHTTPMock("mock-boot0-500", "http://config-service.internal/v", 500, 0, base.Add(1*time.Second), true)
	boot1 := makeBootEpochHTTPMock("mock-boot1-200", "http://config-service.internal/v", 200, 1, base.Add(10*time.Second), true)
	boot2 := makeBootEpochHTTPMock("mock-boot2-200", "http://config-service.internal/v", 200, 2, base.Add(20*time.Second), true)

	v := &exactView{}
	got := v.backgroundOrder(nil, []*models.Mock{boot0, boot1, boot2}, func(*models.Mock) bool { return true })
	want := []string{"mock-boot2-200", "mock-boot1-200", "mock-boot0-500"}
	if len(got) != len(want) {
		t.Fatalf("backgroundOrder len=%d, want %d", len(got), len(want))
	}
	for i, w := range want {
		if got[i].Name != w {
			t.Fatalf("backgroundOrder[%d] = %q, want %q", i, got[i].Name, w)
		}
	}
}

// TestStartupBootEpoch_SessionTailDoesNotJumpAheadOfBootBand verifies through
// MockManager.SetMocksWithWindow (real initial BaseTime staging with a seeded
// startup cutoff) that a pre-cutoff reclassed session mock from boot 1 joins
// the boot-epoch band ahead of boot 0, while a post-cutoff session/config mock
// from a higher boot epoch stays in the session tail after the boot band.
func TestStartupBootEpoch_SessionTailDoesNotJumpAheadOfBootBand(t *testing.T) {
	base := time.Date(2026, 12, 9, 11, 17, 0, 0, time.UTC)
	cutoff := base.Add(2 * time.Minute)
	boot0 := makeBootEpochHTTPMock("mock-boot0", "http://config-service.internal/v", 500, 0, base.Add(1*time.Second), true)
	boot1 := makeBootEpochHTTPMock("mock-boot1", "http://config-service.internal/v", 200, 1, base.Add(10*time.Second), true)
	reclassedBoot1 := makeBootEpochHTTPMock("mock-reclassed-boot1", "http://config-service.internal/v", 200, 1, base.Add(20*time.Second), true)
	reclassedBoot1.Spec.Metadata["type"] = "config"
	laterConfig := makeBootEpochHTTPMock("mock-config-boot2", "http://config-service.internal/v", 200, 2, cutoff.Add(3*time.Minute), true)
	laterConfig.Spec.Metadata["type"] = "config"

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm.Close() })
	mm.SeedStartupCutoff(cutoff)
	mm.SetMocksWithWindow(
		[]*models.Mock{boot0, boot1},
		[]*models.Mock{reclassedBoot1, laterConfig},
		models.BaseTime,
		cutoff.Add(time.Hour),
	)

	got, err := mm.GetStartupMocks()
	if err != nil {
		t.Fatalf("GetStartupMocks: %v", err)
	}
	names := make([]string, 0, len(got))
	for _, m := range got {
		names = append(names, m.Name)
	}
	want := []string{"mock-boot1", "mock-reclassed-boot1", "mock-boot0", "mock-config-boot2"}
	if len(names) != len(want) {
		t.Fatalf("names=%v, want %v", names, want)
	}
	for i, w := range want {
		if names[i] != w {
			t.Fatalf("names[%d]=%q, want %q (all=%v)", i, names[i], w, names)
		}
	}
}

// TestStartupBootEpoch_PostCutoffSessionTailPreservesChronologyOnMidTestRestart
// verifies that a mid-test restart tagging post-cutoff session mocks with a
// higher boot epoch never triggers multi-boot re-ranking of the post-cutoff
// session tail or reverses chronological order among post-cutoff mocks.
func TestStartupBootEpoch_PostCutoffSessionTailPreservesChronologyOnMidTestRestart(t *testing.T) {
	base := time.Date(2026, 12, 9, 11, 0, 0, 0, time.UTC)
	cutoff := base.Add(2 * time.Minute)

	boot0 := makeBootEpochHTTPMock("boot0-startup", "http://config-service.internal/v", 200, 0, base.Add(1*time.Second), true)
	post1 := makeBootEpochHTTPMock("post-test1-boot0", "http://config-service.internal/v", 200, 0, cutoff.Add(10*time.Second), true)
	post1.Spec.Metadata["type"] = "config"
	post5 := makeBootEpochHTTPMock("post-test5-boot1", "http://config-service.internal/v", 200, 1, cutoff.Add(50*time.Second), true)
	post5.Spec.Metadata["type"] = "config"

	// Case 1: single-boot startup + mid-test restart in post-cutoff tail.
	mm1 := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm1.Close() })
	mm1.SeedStartupCutoff(cutoff)
	mm1.SetMocksWithWindow(
		[]*models.Mock{boot0},
		[]*models.Mock{post1, post5},
		models.BaseTime,
		cutoff.Add(time.Hour),
	)
	got1, err := mm1.GetStartupMocks()
	if err != nil {
		t.Fatalf("GetStartupMocks (single-boot): %v", err)
	}
	want1 := []string{"boot0-startup", "post-test1-boot0", "post-test5-boot1"}
	if len(got1) != len(want1) {
		t.Fatalf("single-boot len=%d, want %d", len(got1), len(want1))
	}
	for i, w := range want1 {
		if got1[i].Name != w {
			t.Fatalf("single-boot got[%d]=%q, want %q", i, got1[i].Name, w)
		}
	}

	// Case 2: multi-boot startup (boot0 + boot1) + mid-test restart in post-cutoff tail (post1=ep1, post5=ep2).
	boot1 := makeBootEpochHTTPMock("boot1-startup", "http://config-service.internal/v", 200, 1, base.Add(20*time.Second), true)
	postA := makeBootEpochHTTPMock("post-test1-boot1", "http://config-service.internal/v", 200, 1, cutoff.Add(10*time.Second), true)
	postA.Spec.Metadata["type"] = "config"
	postB := makeBootEpochHTTPMock("post-test5-boot2", "http://config-service.internal/v", 200, 2, cutoff.Add(50*time.Second), true)
	postB.Spec.Metadata["type"] = "config"

	mm2 := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm2.Close() })
	mm2.SeedStartupCutoff(cutoff)
	mm2.SetMocksWithWindow(
		[]*models.Mock{boot0, boot1},
		[]*models.Mock{postA, postB},
		models.BaseTime,
		cutoff.Add(time.Hour),
	)
	got2, err := mm2.GetStartupMocks()
	if err != nil {
		t.Fatalf("GetStartupMocks (multi-boot): %v", err)
	}
	want2 := []string{"boot1-startup", "boot0-startup", "post-test1-boot1", "post-test5-boot2"}
	if len(got2) != len(want2) {
		t.Fatalf("multi-boot len=%d, want %d", len(got2), len(want2))
	}
	for i, w := range want2 {
		if got2[i].Name != w {
			t.Fatalf("multi-boot got[%d]=%q, want %q", i, got2[i].Name, w)
		}
	}
}

// TestStartupBootEpoch_ExactBackgroundOrderGuardsPostCutoffByStartupCutoff
// verifies through the real MockManager -> installExactWith -> ServeExactBackground
// -> ServeExactTest -> GetSessionMocks wiring that exactView.backgroundOrder
// only ranks pre-cutoff startup mocks by descending boot epoch and never lets a
// post-cutoff higher-epoch mock jump ahead of pre-cutoff startup mocks or
// reverse post-cutoff chronology.
func TestStartupBootEpoch_ExactBackgroundOrderGuardsPostCutoffByStartupCutoff(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	base := time.Date(2026, 12, 9, 11, 0, 0, 0, time.UTC)
	cutoff := base.Add(2 * time.Minute)

	// Keep Metadata["type"]="mocks" (not "config") so IsProtocolPhase()==false
	// and all four background-pool recordings are ordered by backgroundOrder's
	// pool sort rather than bypassed into the protocol-phase prefix.
	boot0 := makeBootEpochHTTPMock("boot0-startup", "http://config-service.internal/v", 500, 0, base.Add(1*time.Second), true)
	boot1 := makeBootEpochHTTPMock("boot1-startup", "http://config-service.internal/v", 200, 1, base.Add(10*time.Second), true)
	post1 := makeBootEpochHTTPMock("post-cutoff-boot1", "http://config-service.internal/v", 200, 1, cutoff.Add(5*time.Second), true)
	post2 := makeBootEpochHTTPMock("post-cutoff-boot2", "http://config-service.internal/v", 200, 2, cutoff.Add(30*time.Second), true)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm.Close() })
	mm.SeedStartupCutoff(cutoff)
	mm.SetMocksWithWindow(nil, []*models.Mock{boot0, boot1, post1, post2}, models.BaseTime, cutoff.Add(time.Hour))
	mm.ServeExactBackground(models.RecordedWithS12Routing, []string{"boot0-startup", "boot1-startup", "post-cutoff-boot1", "post-cutoff-boot2"}, nil)
	mm.ServeExactTest("test-1", nil)

	got, err := mm.GetSessionMocks()
	if err != nil {
		t.Fatalf("GetSessionMocks: %v", err)
	}
	want := []string{"boot1-startup", "boot0-startup", "post-cutoff-boot1", "post-cutoff-boot2"}
	if len(got) != len(want) {
		t.Fatalf("GetSessionMocks len=%d, want %d", len(got), len(want))
	}
	for i, w := range want {
		if got[i].Name != w {
			t.Fatalf("GetSessionMocks[%d]=%q, want %q", i, got[i].Name, w)
		}
	}
}

// TestStartupBootEpoch_ScopedMockDbForwardsStartupCutoff verifies that
// scopedMockDb forwards the underlying MockManager's startup cutoff through
// integrations.StartupCutoffOf.
func TestStartupBootEpoch_ScopedMockDbForwardsStartupCutoff(t *testing.T) {
	cutoff := time.Date(2026, 12, 9, 11, 10, 0, 0, time.UTC)
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(func() { mm.Close() })
	mm.SeedStartupCutoff(cutoff)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, cutoff.Add(time.Hour))

	var scoped integrations.MockMemDb = &scopedMockDb{MockMemDb: mm}
	got := integrations.StartupCutoffOf(scoped)
	if !got.Equal(cutoff) {
		t.Fatalf("StartupCutoffOf(scopedMockDb) = %v, want %v", got, cutoff)
	}
}

// TestStartupBootEpoch_MaxStartupBootEpochTracksAndResets verifies that
// MockManager.MaxStartupBootEpoch reports 0 on single-boot/untagged pools,
// enforces startup-cutoff and per-key filtering across in-memory staging
// (including SetFilteredMocks / SetUnFilteredMocks) and DiskMocks /
// UnfilteredWindow, unwraps through scopedMockDb, and resets on set boundary.
func TestStartupBootEpoch_MaxStartupBootEpochTracksAndResets(t *testing.T) {
	base := time.Date(2026, 12, 9, 11, 15, 0, 0, time.UTC)
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	single := makeBootEpochHTTPMock("single", "http://config-service.internal/v", 200, 0, base, false)
	mm.SetMocksWithWindow(nil, []*models.Mock{single}, models.BaseTime, base.Add(time.Hour))
	if ep, ok := integrations.MaxStartupBootEpochOf(mm, time.Time{}, models.HTTP); !ok || ep != 0 {
		t.Fatalf("single-boot MaxStartupBootEpochOf = (%d, %v), want (0, true)", ep, ok)
	}

	multi := makeBootEpochHTTPMock("multi-b2", "http://config-service.internal/v", 200, 2, base.Add(time.Second), true)
	undated := makeBootEpochHTTPMock("undated-b3", "http://config-service.internal/v", 200, 3, time.Time{}, true)
	mm.SetMocksWithWindow(nil, []*models.Mock{single, multi, undated}, models.BaseTime, base.Add(time.Hour))
	var scoped integrations.MockMemDb = &scopedMockDb{MockMemDb: mm}
	// Cutoff before multi (base+500ms): neither multi (base+1s) nor undated qualifies.
	if ep, ok := integrations.MaxStartupBootEpochOf(scoped, base.Add(500*time.Millisecond), models.HTTP); !ok || ep != 0 {
		t.Fatalf("pre-multi cutoff MaxStartupBootEpochOf = (%d, %v), want (0, true)", ep, ok)
	}
	// Cutoff after multi (base+2s): multi (epoch 2) qualifies; undated (epoch 3) does not.
	if ep, ok := integrations.MaxStartupBootEpochOf(scoped, base.Add(2*time.Second), models.HTTP); !ok || ep != 2 {
		t.Fatalf("post-multi cutoff scoped MaxStartupBootEpochOf = (%d, %v), want (2, true)", ep, ok)
	}
	// Zero cutoff: undated epoch 3 also qualifies.
	if ep, ok := integrations.MaxStartupBootEpochOf(scoped, time.Time{}, models.HTTP); !ok || ep != 3 {
		t.Fatalf("zero cutoff scoped MaxStartupBootEpochOf = (%d, %v), want (3, true)", ep, ok)
	}

	mm.ResetForReplaySession()
	mm.SetMocksWithWindow(nil, []*models.Mock{single}, models.BaseTime, base.Add(time.Hour))
	if ep, ok := integrations.MaxStartupBootEpochOf(mm, time.Time{}, models.HTTP); !ok || ep != 0 {
		t.Fatalf("post-reset single-boot MaxStartupBootEpochOf = (%d, %v), want (0, true)", ep, ok)
	}
	// Staging a new epoch-bearing set after ResetForReplaySession must report
	// only the new set's epoch (1), never prior set 1's stale epoch (2 or 3).
	set2Ep1 := makeBootEpochHTTPMock("set2-b1", "http://config-service.internal/v", 200, 1, base.Add(time.Second), true)
	mm.SetMocksWithWindow(nil, []*models.Mock{set2Ep1}, models.BaseTime, base.Add(time.Hour))
	if ep, ok := integrations.MaxStartupBootEpochOf(mm, time.Time{}, models.HTTP); !ok || ep != 1 {
		t.Fatalf("post-reset set-2 zero-cutoff MaxStartupBootEpochOf = (%d, %v), want (1, true)", ep, ok)
	}
	if ep, ok := integrations.MaxStartupBootEpochOf(mm, base.Add(2*time.Second), models.HTTP); !ok || ep != 1 {
		t.Fatalf("post-reset set-2 seeded-cutoff MaxStartupBootEpochOf = (%d, %v), want (1, true)", ep, ok)
	}
	mm.ResetForReplaySession()
	mm.SetMocksWithWindow(nil, []*models.Mock{single}, models.BaseTime, base.Add(time.Hour))

	// Legacy SetFilteredMocks and SetUnFilteredMocks must also record boot epochs.
	mmFilt := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mmFilt.Close)
	mmFilt.SetFilteredMocks([]*models.Mock{multi.DeepCopy()})
	if ep, ok := integrations.MaxStartupBootEpochOf(mmFilt, base.Add(2*time.Second), models.HTTP); !ok || ep != 2 {
		t.Fatalf("SetFilteredMocks MaxStartupBootEpochOf = (%d, %v), want (2, true)", ep, ok)
	}
	if ep, ok := integrations.MaxStartupBootEpochOf(mmFilt, base.Add(500*time.Millisecond), models.HTTP); !ok || ep != 0 {
		t.Fatalf("SetFilteredMocks pre-multi cutoff MaxStartupBootEpochOf = (%d, %v), want (0, true)", ep, ok)
	}

	mmUnfilt := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mmUnfilt.Close)
	mmUnfilt.SetUnFilteredMocks([]*models.Mock{multi.DeepCopy()})
	if ep, ok := integrations.MaxStartupBootEpochOf(mmUnfilt, base.Add(2*time.Second), models.HTTP); !ok || ep != 2 {
		t.Fatalf("SetUnFilteredMocks MaxStartupBootEpochOf = (%d, %v), want (2, true)", ep, ok)
	}

	// UnfilteredWindow tracks per-key + cutoff boot epochs from DiskMocks.
	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 64<<10)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)
	disk.SetSortByReqTime()
	disk.SetWindowKeyExtractor(func(m *models.Mock) ([]string, bool, uint8) {
		if m != nil && m.Spec.HTTPReq != nil {
			return []string{"k:" + m.Spec.HTTPReq.URL}, false, 0
		}
		return nil, true, 0
	})
	otherURL := makeBootEpochHTTPMock("other-b4", "http://config-service.internal/other", 200, 4, base.Add(200*time.Millisecond), true)
	if err := disk.Add(single.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	if err := disk.Add(multi.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	if err := disk.Add(otherURL.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	disk.Finalize()
	win, err := NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	mm.SetUnfilteredWindow(win)
	// Querying /v ignores /other's epoch 4 even with zero cutoff.
	if ep, ok := integrations.MaxStartupBootEpochOf(mm, time.Time{}, models.HTTP, "k:http://config-service.internal/v"); !ok || ep != 2 {
		t.Fatalf("UnfilteredWindow keyed /v zero-cutoff MaxStartupBootEpochOf = (%d, %v), want (2, true)", ep, ok)
	}
	// Cutoff before multi (base+500ms) yields 0 for /v even though /other has epoch 4 at base+200ms.
	if ep, ok := integrations.MaxStartupBootEpochOf(mm, base.Add(500*time.Millisecond), models.HTTP, "k:http://config-service.internal/v"); !ok || ep != 0 {
		t.Fatalf("UnfilteredWindow keyed /v pre-multi cutoff MaxStartupBootEpochOf = (%d, %v), want (0, true)", ep, ok)
	}
	// Querying /other sees epoch 4 before base+500ms.
	if ep, ok := integrations.MaxStartupBootEpochOf(mm, base.Add(500*time.Millisecond), models.HTTP, "k:http://config-service.internal/other"); !ok || ep != 4 {
		t.Fatalf("UnfilteredWindow keyed /other MaxStartupBootEpochOf = (%d, %v), want (4, true)", ep, ok)
	}
}

// TestStartupBootEpoch_BootEpochIndexBoundsMultiStageAndUnkeyedKind verifies:
//  1. Lowering earliestReq when a pre-cutoff recording arrives AFTER a
//     post-cutoff recording of the same epoch (both inline single-epoch and
//     spilled multi-epoch buckets, in MockManager and DiskMocks/UnfilteredWindow).
//  2. Multi-staging within the same test set (staging 2 adds a higher epoch).
//  3. Unkeyed/pinned HTTP mocks (type:config -> nil window keys) stay visible
//     to keyed HTTP queries while unkeyed non-HTTP kinds stay isolated.
//  4. Shared DiskMocks.bootEpochSnapshot copies on write if DiskMocks.Add is
//     called after a window already borrowed the finalized snapshot.
func TestStartupBootEpoch_BootEpochIndexBoundsMultiStageAndUnkeyedKind(t *testing.T) {
	base := time.Date(2026, 12, 9, 11, 20, 0, 0, time.UTC)
	cutoff := base.Add(2 * time.Minute)

	// 1. Inline single-epoch and spilled multi-epoch earliestReq lowering +
	// multi-staging in MockManager.
	mmStage := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mmStage.Close)
	mmStage.SeedStartupCutoff(cutoff)

	postEp1 := makeBootEpochHTTPMock("post-ep1", "http://config-service.internal/v", 200, 1, cutoff.Add(10*time.Second), true)
	keyVs, _, _ := integrations.ExtractWindowKeys(postEp1)
	if len(keyVs) == 0 {
		t.Fatal("expected HTTP window keys for postEp1")
	}
	keyV := keyVs[0]
	mmStage.SetMocksWithWindow(nil, []*models.Mock{postEp1}, models.BaseTime, cutoff.Add(time.Hour))
	if ep, ok := integrations.MaxStartupBootEpochOf(mmStage, cutoff, models.HTTP, keyV); !ok || ep != 0 {
		t.Fatalf("after post-cutoff ep1: MaxStartupBootEpochOf = (%d, %v), want (0, true)", ep, ok)
	}
	preEp1 := makeBootEpochHTTPMock("pre-ep1", "http://config-service.internal/v", 200, 1, base.Add(10*time.Second), true)
	mmStage.SetMocksWithWindow(nil, []*models.Mock{preEp1}, cutoff, cutoff.Add(time.Minute))
	if ep, ok := integrations.MaxStartupBootEpochOf(mmStage, cutoff, models.HTTP, keyV); !ok || ep != 1 {
		t.Fatalf("after pre-cutoff ep1 lowers earliestReq: MaxStartupBootEpochOf = (%d, %v), want (1, true)", ep, ok)
	}
	// Stage a second positive epoch (spilling keyV from compactBootBound into
	// byKeyMulti): post-cutoff first, then pre-cutoff.
	postEp2 := makeBootEpochHTTPMock("post-ep2", "http://config-service.internal/v", 200, 2, cutoff.Add(20*time.Second), true)
	mmStage.SetMocksWithWindow(nil, []*models.Mock{postEp2}, cutoff.Add(time.Minute), cutoff.Add(2*time.Minute))
	if ep, ok := integrations.MaxStartupBootEpochOf(mmStage, cutoff, models.HTTP, keyV); !ok || ep != 1 {
		t.Fatalf("after post-cutoff ep2: MaxStartupBootEpochOf = (%d, %v), want (1, true)", ep, ok)
	}
	preEp2 := makeBootEpochHTTPMock("pre-ep2", "http://config-service.internal/v", 200, 2, base.Add(20*time.Second), true)
	mmStage.SetMocksWithWindow(nil, []*models.Mock{preEp2}, cutoff.Add(2*time.Minute), cutoff.Add(3*time.Minute))
	if ep, ok := integrations.MaxStartupBootEpochOf(mmStage, cutoff, models.HTTP, keyV); !ok || ep != 2 {
		t.Fatalf("after pre-cutoff ep2 lowers spilled earliestReq: MaxStartupBootEpochOf = (%d, %v), want (2, true)", ep, ok)
	}

	// Verify direct bootEpochIndex inline + spilled lowering as well (independent
	// of window key extractor registration).
	idx := &bootEpochIndex{}
	idx.add(1, cutoff.Add(10*time.Second), models.HTTP, []string{"k1"})
	if ep := idx.maxBefore(cutoff, models.HTTP, "k1"); ep != 0 {
		t.Fatalf("inline post-cutoff k1 = %d, want 0", ep)
	}
	idx.add(1, base.Add(10*time.Second), models.HTTP, []string{"k1"})
	if ep := idx.maxBefore(cutoff, models.HTTP, "k1"); ep != 1 {
		t.Fatalf("inline lowered pre-cutoff k1 = %d, want 1", ep)
	}
	idx.add(2, cutoff.Add(20*time.Second), models.HTTP, []string{"k1"})
	if ep := idx.maxBefore(cutoff, models.HTTP, "k1"); ep != 1 {
		t.Fatalf("spilled post-cutoff ep2 k1 = %d, want 1", ep)
	}
	idx.add(2, base.Add(20*time.Second), models.HTTP, []string{"k1"})
	if ep := idx.maxBefore(cutoff, models.HTTP, "k1"); ep != 2 {
		t.Fatalf("spilled lowered pre-cutoff ep2 k1 = %d, want 2", ep)
	}
	if ep := idx.maxBefore(cutoff, models.HTTP, "k2"); ep != 0 {
		t.Fatalf("unseen key k2 = %d, want 0", ep)
	}
	// Inline single-epoch undated keyed entry must not qualify before a non-zero
	// cutoff, qualifies under zero cutoff, and lowers once a dated entry arrives.
	idx.add(3, time.Time{}, models.HTTP, []string{"k-undated"})
	if ep := idx.maxBefore(cutoff, models.HTTP, "k-undated"); ep != 0 {
		t.Fatalf("inline undated k-undated with non-zero cutoff = %d, want 0", ep)
	}
	if ep := idx.maxBefore(time.Time{}, models.HTTP, "k-undated"); ep != 3 {
		t.Fatalf("inline undated k-undated with zero cutoff = %d, want 3", ep)
	}
	idx.add(3, base.Add(5*time.Second), models.HTTP, []string{"k-undated"})
	if ep := idx.maxBefore(cutoff, models.HTTP, "k-undated"); ep != 3 {
		t.Fatalf("inline undated->dated k-undated with cutoff = %d, want 3", ep)
	}

	// 2. Unkeyed/pinned HTTP mock (type:config -> nil window keys) must remain
	// visible to keyed HTTP queries, while an unkeyed Mongo mock stays isolated.
	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 64<<10)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)
	disk.SetSortByReqTime()
	disk.SetWindowKeyExtractor(func(m *models.Mock) ([]string, bool, uint8) {
		if m != nil && m.Kind == models.HTTP && m.Spec.Metadata["type"] == "config" {
			return nil, true, 0
		}
		if m != nil && m.Kind == models.HTTP && m.Spec.HTTPReq != nil {
			return []string{"k:" + m.Spec.HTTPReq.URL}, false, 0
		}
		return nil, true, 0
	})
	pinnedHTTP := makeBootEpochHTTPMock("pinned-cfg-b1", "http://config-service.internal/v", 200, 1, base.Add(100*time.Millisecond), true)
	pinnedHTTP.Spec.Metadata["type"] = "config"
	unkeyedMongo := &models.Mock{
		Version: models.GetVersion(),
		Name:    "mongo-b3",
		Kind:    models.Mongo,
		Spec: models.MockSpec{
			Metadata:         map[string]string{models.BootEpochMetadataKey: "3"},
			ReqTimestampMock: base.Add(50 * time.Millisecond),
			ResTimestampMock: base.Add(60 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
	if err := disk.Add(pinnedHTTP); err != nil {
		t.Fatal(err)
	}
	if err := disk.Add(unkeyedMongo); err != nil {
		t.Fatal(err)
	}
	disk.Finalize()
	win, err := NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetUnfilteredWindow(win)
	if ep, ok := integrations.MaxStartupBootEpochOf(mm, base.Add(time.Second), models.HTTP, "k:http://config-service.internal/v"); !ok || ep != 1 {
		t.Fatalf("keyed HTTP query with pinned HTTP epoch 1 and Mongo epoch 3 = (%d, %v), want (1, true)", ep, ok)
	}

	// 3. Shared bootEpochSnapshot copies on write if DiskMocks.Add runs after
	// NewUnfilteredWindow borrowed the snapshot.
	laterEp5 := makeBootEpochHTTPMock("later-ep5", "http://config-service.internal/v", 200, 5, base.Add(200*time.Millisecond), true)
	if err := disk.Add(laterEp5); err != nil {
		t.Fatal(err)
	}
	disk.Finalize()
	if ep := win.MaxStartupBootEpoch(base.Add(time.Second), models.HTTP, "k:http://config-service.internal/v"); ep != 1 {
		t.Fatalf("earlier window snapshot mutated after subsequent DiskMocks.Add: got %d, want 1", ep)
	}
	win2, err := NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	if ep := win2.MaxStartupBootEpoch(base.Add(time.Second), models.HTTP, "k:http://config-service.internal/v"); ep != 5 {
		t.Fatalf("new window snapshot after subsequent DiskMocks.Add: got %d, want 5", ep)
	}
}

// TestStartupBootEpoch_StagingChurnStaysLinear verifies that recording positive
// boot epochs across thousands of distinct-key per-test stagings updates the
// MockManager boot-epoch index in O(1) without cloning previously indexed keys.
func TestStartupBootEpoch_StagingChurnStaysLinear(t *testing.T) {
	base := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base)

	const stagings = 1000
	const perStaging = 5
	for i := 0; i < stagings; i++ {
		ws := base.Add(time.Duration(i) * time.Second)
		ms := make([]*models.Mock, perStaging)
		for j := range ms {
			m := makeBootEpochHTTPMock(
				"churn-"+strconv.Itoa(i*perStaging+j),
				"http://config-service.internal/orders/"+strconv.Itoa(i*perStaging+j),
				200, 1, ws.Add(time.Duration(j+1)*time.Millisecond), true,
			)
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			ms[j] = m
		}
		mm.SetMocksWithWindow(ms, nil, ws, ws.Add(time.Second))
	}

	firstKeys, _, _ := integrations.ExtractWindowKeys(makeBootEpochHTTPMock("k0", "http://config-service.internal/orders/0", 200, 1, base, true))
	lastKeys, _, _ := integrations.ExtractWindowKeys(makeBootEpochHTTPMock("kN", "http://config-service.internal/orders/"+strconv.Itoa(stagings*perStaging-1), 200, 1, base, true))
	unseenKeys, _, _ := integrations.ExtractWindowKeys(makeBootEpochHTTPMock("kUnseen", "http://config-service.internal/other-endpoint", 200, 1, base, true))
	if len(firstKeys) == 0 || len(lastKeys) == 0 || len(unseenKeys) == 0 {
		t.Fatal("expected non-empty HTTP window keys")
	}
	mm.bootEpochs.mu.RLock()
	indexedKeys := len(mm.bootEpochs.idx.byKey)
	mm.bootEpochs.mu.RUnlock()
	if indexedKeys < stagings*perStaging {
		t.Fatalf("indexed distinct keys = %d, want >= %d", indexedKeys, stagings*perStaging)
	}
	if ep, ok := integrations.MaxStartupBootEpochOf(mm, time.Time{}, models.HTTP, firstKeys[0]); !ok || ep != 1 {
		t.Fatalf("first churn key epoch = (%d, %v), want (1, true)", ep, ok)
	}
	if ep, ok := integrations.MaxStartupBootEpochOf(mm, time.Time{}, models.HTTP, lastKeys[0]); !ok || ep != 1 {
		t.Fatalf("last churn key epoch = (%d, %v), want (1, true)", ep, ok)
	}
	if ep, ok := integrations.MaxStartupBootEpochOf(mm, time.Time{}, models.HTTP, unseenKeys[0]); !ok || ep != 0 {
		t.Fatalf("unseen key epoch = (%d, %v), want (0, true)", ep, ok)
	}

	// Adding one more distinct-key boot_epoch=1 mock with 5,000 keys already
	// indexed must perform O(1) allocations (never cloning the existing map).
	extraBatches := make([][]*models.Mock, 60)
	for i := range extraBatches {
		extraBatches[i] = []*models.Mock{makeBootEpochHTTPMock(
			"churn-extra-"+strconv.Itoa(i),
			"http://config-service.internal/orders/"+strconv.Itoa(stagings*perStaging+i),
			200, 1, base.Add(time.Hour), true,
		)}
	}
	extraIdx := 0
	allocs := testing.AllocsPerRun(50, func() {
		batch := extraBatches[extraIdx%len(extraBatches)]
		extraIdx++
		mm.swapMu.Lock()
		mm.noteBootEpochsLocked(batch)
		mm.swapMu.Unlock()
	})
	if allocs > 20 {
		t.Fatalf("noteBootEpochsLocked with %d indexed keys did %.1f allocs/op (want <= 20, O(1) without cloning)", stagings*perStaging, allocs)
	}
}
