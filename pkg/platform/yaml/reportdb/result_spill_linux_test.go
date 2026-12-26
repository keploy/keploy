//go:build linux

package reportdb

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestResultSpill_TmpfsFallbackAndDiskFullRollback(t *testing.T) {
	t.Run("tmpfs_tempdir_falls_back_to_reports_folder_disk", func(t *testing.T) {
		tmpDir := t.TempDir()
		reportsDir := filepath.Join(t.TempDir(), "keploy", "reports")
		if err := os.MkdirAll(reportsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMPDIR", tmpDir)

		restore := SetSpillStatfsForTest(
			func(dir string) (bool, int64, int64, bool) {
				if filepath.Clean(dir) == filepath.Clean(tmpDir) {
					return true, 4 << 30, 8 << 30, true // primary TMPDIR is tmpfs
				}
				return false, 4 << 30, 8 << 30, true // reports folder is real disk
			},
			func(*os.File) (int64, int64, bool) { return 4 << 30, 8 << 30, true },
		)
		defer restore()

		db := New(zap.NewNop(), reportsDir)
		db.SpillThresholdBytes = 1024
		defer func() { _ = db.Close() }()

		body := strings.Repeat("F", 8192)
		if err := db.StageJudgedTestCaseResult(context.Background(), "run-fb", "set-fb", &models.TestResult{
			Kind:       models.HTTP,
			TestCaseID: "test-1",
			Status:     models.TestStatusPassed,
			Req:        models.HTTPReq{Body: body},
			Res:        models.HTTPResp{Body: body},
		}); err != nil {
			t.Fatalf("StageJudgedTestCaseResult: %v", err)
		}
		if err := db.FlushStagedTestCaseResults(context.Background(), "run-fb", "set-fb"); err != nil {
			t.Fatalf("FlushStagedTestCaseResults: %v", err)
		}
		if !db.IsTestSetSpilled("run-fb", "set-fb") {
			t.Fatal("expected spill to succeed on reports folder fallback disk")
		}
		// Unlinked hidden spill file must never appear in reportsDir listing.
		entries, err := os.ReadDir(reportsDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected 0 visible spill files in reportsDir, got %d", len(entries))
		}
		got, err := db.GetTestCaseResults(context.Background(), "run-fb", "set-fb")
		if err != nil || len(got) != 1 || got[0].Res.Body != body {
			t.Fatalf("GetTestCaseResults mismatch: len=%d err=%v", len(got), err)
		}
	})

	t.Run("all_tmpfs_stays_in_memory_with_zero_data_loss", func(t *testing.T) {
		tmpDir := t.TempDir()
		reportsDir := filepath.Join(t.TempDir(), "keploy", "reports")
		if err := os.MkdirAll(reportsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMPDIR", tmpDir)

		statfsCalls := 0
		restore := SetSpillStatfsForTest(
			func(string) (bool, int64, int64, bool) {
				statfsCalls++
				return true, 4 << 30, 8 << 30, true
			},
			nil,
		)
		defer restore()

		db := New(zap.NewNop(), reportsDir)
		db.SpillThresholdBytes = 1024
		db.EnableResultSpill("run-mem", "set-mem")
		defer func() { _ = db.Close() }()

		body := strings.Repeat("M", 8192)
		if err := db.InsertTestCaseResult(context.Background(), "run-mem", "set-mem", &models.TestResult{
			Kind:       models.HTTP,
			TestCaseID: "test-1",
			Status:     models.TestStatusPassed,
			Req:        models.HTTPReq{Body: body},
			Res:        models.HTTPResp{Body: body},
		}); err != nil {
			t.Fatal(err)
		}
		if statfsCalls == 0 {
			t.Fatal("expected spill attempt to query statfs before refusing tmpfs")
		}
		if db.IsTestSetSpilled("run-mem", "set-mem") {
			t.Fatal("must stay in memory when both TMPDIR and reports folder are tmpfs")
		}
		got, err := db.GetTestCaseResults(context.Background(), "run-mem", "set-mem")
		if err != nil || len(got) != 1 || got[0].Res.Body != body {
			t.Fatalf("in-memory fallback mismatch: len=%d err=%v", len(got), err)
		}
	})

	t.Run("mid_set_disk_full_rolls_spilled_rows_back_to_memory_and_closes_file", func(t *testing.T) {
		tmpDir := t.TempDir()
		reportsDir := filepath.Join(t.TempDir(), "keploy", "reports")
		if err := os.MkdirAll(reportsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMPDIR", tmpDir)

		restore := SetSpillStatfsForTest(
			func(string) (bool, int64, int64, bool) { return false, 4 << 30, 8 << 30, true },
			func(*os.File) (int64, int64, bool) { return 4 << 30, 8 << 30, true },
		)
		defer restore()

		db := New(zap.NewNop(), reportsDir)
		db.SpillThresholdBytes = 1024
		db.EnableResultSpill("run-full", "set-full")
		// Allow first 2 rows to spill, then simulate ENOSPC on the 3rd row.
		db.maxSpillFileBytes = 20 * 1024
		defer func() { _ = db.Close() }()

		bodies := make([]string, 4)
		for i := range bodies {
			bodies[i] = fmt.Sprintf("row-%d-%s", i, strings.Repeat("D", 7000))
			if err := db.InsertTestCaseResult(context.Background(), "run-full", "set-full", &models.TestResult{
				Kind:       models.HTTP,
				TestCaseID: fmt.Sprintf("test-%d", i+1),
				Status:     models.TestStatusPassed,
				Req:        models.HTTPReq{Body: bodies[i]},
				Res:        models.HTTPResp{Body: bodies[i]},
			}); err != nil {
				t.Fatalf("InsertTestCaseResult(%d): %v", i, err)
			}
			if i <= 1 && !db.IsTestSetSpilled("run-full", "set-full") {
				t.Fatalf("expected set to be spilled after row %d before disk-full", i)
			}
		}

		if db.IsTestSetSpilled("run-full", "set-full") {
			t.Fatal("disk-full rollback must close spill handle and clear spilled state")
		}
		got, err := db.GetTestCaseResults(context.Background(), "run-full", "set-full")
		if err != nil {
			t.Fatalf("GetTestCaseResults after rollback: %v", err)
		}
		if len(got) != len(bodies) {
			t.Fatalf("len(got) = %d, want %d", len(got), len(bodies))
		}
		for i, want := range bodies {
			if got[i].Req.Body != want || got[i].Res.Body != want {
				t.Fatalf("row %d body lost after disk-full rollback", i)
			}
		}
	})
}

func TestPaceSpillPageCache_ThrottlesPressureChecksAndPreservesEvictionBase(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "pace-throttle-*.spill")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()

	var checks int
	high := false
	spillPressureHookMu.Lock()
	prev := spillPressureHook
	spillPressureHook = func() bool {
		checks++
		return high
	}
	spillPressureHookMu.Unlock()
	defer func() {
		spillPressureHookMu.Lock()
		spillPressureHook = prev
		spillPressureHookMu.Unlock()
	}()

	var evictedOff, pressureCheckedOff int64
	// Simulate 1,000 sequential 32 KiB writes (~32 MiB) under low cgroup pressure.
	const step = 32 << 10
	for i := int64(1); i <= 1000; i++ {
		paceSpillPageCache(f, i*step, &evictedOff, &pressureCheckedOff)
	}
	// Must only check pressure once per spillPageEvictStep (8 MiB), not per write.
	if checks > 5 {
		t.Fatalf("expected <= 5 throttled pressure checks across 32 MiB of writes, got %d", checks)
	}
	if evictedOff != 0 {
		t.Fatalf("expected evictedOff to remain 0 below 128 MiB under low pressure, got %d", evictedOff)
	}

	// Once pressure turns high on the next 8 MiB boundary, eviction must start
	// from offset 0 and advance evictedOff to writtenEnd.
	high = true
	nextEnd := pressureCheckedOff + spillPageEvictStep
	paceSpillPageCache(f, nextEnd, &evictedOff, &pressureCheckedOff)
	if evictedOff != nextEnd {
		t.Fatalf("expected evictedOff=%d once pressure became high, got %d", nextEnd, evictedOff)
	}
}
