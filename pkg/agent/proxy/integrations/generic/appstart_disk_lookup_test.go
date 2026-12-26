package generic_test

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestGeneric_AppStartDiskLookupBeforeSimilarity verifies the
// shared exact app-start disk lookup (exact-before-similarity, prune-keep, gap-isolation, ordered polls) backed by real DiskMocks
// (SetRecordedOfKind + SetRecordingSource) across both KEPLOY_PROVEN="" and
// KEPLOY_PROVEN=1 and both pool (ServeExactPool) and worker-names
// (ServeExactBackground) outside-test serving modes.
func TestGeneric_AppStartDiskLookupBeforeSimilarity(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	mkStrMock := func(name, req, resp string, at time.Time, filtered bool, lt models.Lifetime) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: models.String, Data: req}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: models.String, Data: resp}},
				}},
			},
			TestModeInfo: models.TestModeInfo{
				IsFiltered: filtered,
				Lifetime:   lt,
			},
		}
	}

	setupOutside := func(t *testing.T, proven string, workerMode bool, staged, diskMocks []*models.Mock, afterFirstTest bool) *proxy.MockManager {
		t.Helper()
		t.Setenv("KEPLOY_PROVEN", proven)
		dm, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 0)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = dm.Close() })
		for _, m := range diskMocks {
			if err := dm.Add(m); err != nil {
				t.Fatalf("disk.Add(%s): %v", m.Name, err)
			}
		}
		dm.Finalize()

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(recAt)
		if proven == "1" {
			mm.SetExactMatching(true)
		}
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetRecordedOfKind(dm.RangeKind)
		mm.SetRecordingSource(dm.RangeKeys)
		mm.SetMocksWithWindow(nil, staged, models.BaseTime, recAt.Add(time.Hour))
		names := make([]string, 0, len(staged))
		for _, m := range staged {
			names = append(names, m.Name)
		}
		if workerMode {
			mm.ServeExactWorker(names)
		}
		if afterFirstTest {
			// Advance past test-1 so BeforeFirstTest() is false (between tests).
			mm.ServeExactTest("test-1", nil)
		}
		mm.ServeExactPool(models.PoolKeyNone, names)
		return mm
	}

	modes := []struct {
		name       string
		proven     string
		workerMode bool
	}{
		{"proven_unset_pool", "", false},
		{"proven_unset_worker", "", true},
		{"proven_1_pool", "1", false},
		{"proven_1_worker", "1", true},
	}

	for _, md := range modes {
		md := md
		t.Run(md.name, func(t *testing.T) {
			// app-start disk: similar recording staged in RAM (user:10234), exact recording ONLY on disk (user:10235).
			// Asking for user:10235 at app start MUST return VAL_10235 from disk, NOT VAL_10234 from RAM.
			t.Run("exact_disk_similar_ram_exact_disk_user_10234_10235", func(t *testing.T) {
				ramMock := mkStrMock("ram-user-10234", "GET user:10234\r\n", "VAL_10234\r\n", recAt, false, models.LifetimeSession)
				diskMock := mkStrMock("disk-user-10235", "GET user:10235\r\n", "VAL_10235\r\n", recAt.Add(5*time.Second), false, models.LifetimeSession)
				mm := setupOutside(t, md.proven, md.workerMode, []*models.Mock{ramMock}, []*models.Mock{ramMock, diskMock}, false)

				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("GET user:10235\r\n")}, mm)
				if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "VAL_10235\r\n" {
					t.Fatalf("app-start disk: want VAL_10235 from disk before similar RAM user:10234, got ok=%v resp=%+v err=%v", ok, resp, err)
				}
			})

			// app-start disk: similar recording staged in RAM (settings:beta) refused by guard, exact recording ONLY on disk (settings:main).
			// Asking for settings:main at app start MUST still look up disk and return MAIN_CFG.
			t.Run("guard_disk_similar_ram_refused_exact_disk_settings_main", func(t *testing.T) {
				ramMock := mkStrMock("ram-settings-beta", "GET settings:beta\r\n", "BETA_CFG\r\n", recAt, false, models.LifetimeSession)
				diskMock := mkStrMock("disk-settings-main", "GET settings:main\r\n", "MAIN_CFG\r\n", recAt.Add(5*time.Second), false, models.LifetimeSession)
				mm := setupOutside(t, md.proven, md.workerMode, []*models.Mock{ramMock}, []*models.Mock{ramMock, diskMock}, false)

				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("GET settings:main\r\n")}, mm)
				if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "MAIN_CFG\r\n" {
					t.Fatalf("app-start disk: want MAIN_CFG from disk even when staged settings:beta is similar/refused, got ok=%v resp=%+v err=%v", ok, resp, err)
				}
			})

			// gap: between tests (after first test, BeforeFirstTest()==false), shared app-start
			// disk lookup MUST NOT perform any disk reads (strictly before-first-test only).
			t.Run("guard_disk_between_tests_no_appstart_disk_lookup", func(t *testing.T) {
				ramBoot := mkStrMock("ram-boot-hdr", "HELLO_BOOT\r\n", "HELLO_OK\r\n", recAt, false, models.LifetimeSession)
				diskOnly := mkStrMock("disk-start-ok", "START_OK_HANDSHAKE\r\n", "START_OK_ACK\r\n", recAt.Add(5*time.Second), false, models.LifetimeSession)
				mm := setupOutside(t, md.proven, md.workerMode, []*models.Mock{ramBoot}, []*models.Mock{ramBoot, diskOnly}, true)

				if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("START_OK_HANDSHAKE\r\n")}, mm); err == nil && ok {
					t.Fatalf("gap: gap between tests MUST NOT perform app-start disk lookup, got resp=%+v", resp)
				}
			})

			// ordered-polls: two equal status-poll reads ONLY on disk (RUNNING then DONE) MUST advance in recorded order and repeat DONE.
			t.Run("ordered_polls_disk_reads_advance_in_recorded_order_and_repeat_last", func(t *testing.T) {
				ramBoot := mkStrMock("ram-boot-hdr", "HELLO_BOOT\r\n", "HELLO_OK\r\n", recAt, false, models.LifetimeSession)
				disk1 := mkStrMock("disk-poll-1", "GET status:ready\r\n", "RUNNING\r\n", recAt.Add(2*time.Second), false, models.LifetimeSession)
				disk2 := mkStrMock("disk-poll-2", "GET status:ready\r\n", "DONE\r\n", recAt.Add(3*time.Second), false, models.LifetimeSession)
				mm := setupOutside(t, md.proven, md.workerMode, []*models.Mock{ramBoot}, []*models.Mock{ramBoot, disk1, disk2}, false)

				want := []string{"RUNNING\r\n", "DONE\r\n", "DONE\r\n"}
				for i, w := range want {
					ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("GET status:ready\r\n")}, mm)
					if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != w {
						t.Fatalf("disk poll call %d: want %q, got ok=%v resp=%+v err=%v", i+1, w, ok, resp, err)
					}
				}
			})

			// prune-keep: a recording answered from disk at app start MUST be recorded as consumed/used
			// in MockManager so --remove-unused-mocks never deletes it.
			t.Run("prune_keep_disk_hit_marked_used_for_remove_unused_mocks", func(t *testing.T) {
				ramBoot := mkStrMock("ram-boot-hdr", "HELLO_BOOT\r\n", "HELLO_OK\r\n", recAt, false, models.LifetimeSession)
				diskStartOK := mkStrMock("disk-start-ok-keep", "START_OK_KEEP\r\n", "START_OK_KEPT\r\n", recAt.Add(5*time.Second), false, models.LifetimeSession)
				mm := setupOutside(t, md.proven, md.workerMode, []*models.Mock{ramBoot}, []*models.Mock{ramBoot, diskStartOK}, false)

				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("START_OK_KEEP\r\n")}, mm)
				if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != "START_OK_KEPT\r\n" {
					t.Fatalf("prune-keep: want START_OK_KEPT from disk, got ok=%v resp=%+v err=%v", ok, resp, err)
				}
				consumed := mm.GetConsumedMocks()
				found := false
				for _, cm := range consumed {
					if cm.Name == diskStartOK.Name {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("prune-keep: disk-served mock %q MUST appear in MockManager.GetConsumedMocks() so --remove-unused-mocks keeps it; got %d consumed", diskStartOK.Name, len(consumed))
				}
			})

			// disk write: similar write in RAM (item:10234), exact write ONLY on disk (item:10235).
			// Call 1 MUST answer OK_10235 from disk and count used; Call 2 MUST NOT reuse the spent write.
			t.Run("prune_keep_disk_write_before_ram_similarity_consumed_and_not_reused", func(t *testing.T) {
				ramWrite := mkStrMock("ram-write-10234", "INSERT INTO items VALUES (10234, 'a')\r\n", "OK_10234\r\n", recAt, false, models.LifetimeSession)
				diskWrite := mkStrMock("disk-write-10235", "INSERT INTO items VALUES (10235, 'b')\r\n", "OK_10235\r\n", recAt.Add(5*time.Second), false, models.LifetimeSession)
				mm := setupOutside(t, md.proven, md.workerMode, []*models.Mock{ramWrite}, []*models.Mock{ramWrite, diskWrite}, false)

				ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("INSERT INTO items VALUES (10235, 'b')\r\n")}, mm)
				if err1 != nil || !ok1 || len(resp1) == 0 || resp1[0].Message[0].Data != "OK_10235\r\n" {
					t.Fatalf("disk write call 1: want OK_10235 from disk, got ok=%v resp=%+v err=%v", ok1, resp1, err1)
				}
				ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte("INSERT INTO items VALUES (10235, 'b')\r\n")}, mm)
				if err2 == nil && ok2 {
					t.Fatalf("disk write call 2: spent disk write MUST NOT answer again, got resp=%+v", resp2)
				}
			})
		})
	}
}
