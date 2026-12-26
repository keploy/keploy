package reportdb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.uber.org/zap"
)

func buildRichSpillResults() []models.TestResult {
	longReq := makeLongJSON(1)
	longResp := makeLongJSON(2)
	blockWithEmptyLines := "first line\n\nsecond line after blank\n   \nthird line after spaces\n\n"
	leadingBreakBody := "\n<!doctype html>\n<html>\n\n<body>500</body>\n</html>\n"
	ts := time.Date(2026, 12, 24, 10, 20, 30, 0, time.UTC)

	return []models.TestResult{
		{
			Kind:       models.HTTP,
			Name:       "test-set-0",
			Status:     models.TestStatusPassed,
			Started:    1700000001,
			Completed:  1700000002,
			TestCaseID: "test-1",
			TimeTaken:  "12ms",
			Req: models.HTTPReq{
				Method:     "POST",
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://127.0.0.1:8080/orders",
				URLParams:  map[string]string{},
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       longReq,
				Form: []models.FormData{
					{Key: "empty-field", Values: []string{}, Paths: []string{}},
				},
				Timestamp: ts,
			},
			Res: models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       longResp,
				Timestamp:  ts.Add(12 * time.Millisecond),
			},
			Noise: models.Noise{"header.Date": []string{}},
			Result: models.Result{
				StatusCode:    models.IntResult{Normal: true, Expected: 200, Actual: 200},
				HeadersResult: []models.HeaderResult{},
				BodyResult: []models.BodyResult{{
					Normal:   true,
					Type:     models.JSON,
					Expected: longResp,
					Actual:   longResp,
				}},
				DepResult: []models.DepResult{},
			},
			MockMismatches: &models.MockMismatchInfo{},
			Answers: []models.UnmatchedCall{{
				Protocol:      "HTTP",
				Destination:   "api.example.com:443",
				ActualSummary: "GET /price",
				Source:        &models.Origin{Comm: "app", Exe: "./app", PID: 4242},
			}},
		},
		{
			Kind:       models.HTTP,
			Name:       "test-set-0",
			Status:     models.TestStatusFailed,
			Started:    1700000003,
			Completed:  1700000004,
			TestCaseID: "test-2",
			TimeTaken:  "45ms",
			Req: models.HTTPReq{
				Method:        "POST",
				URL:           "http://127.0.0.1:8080/binary",
				Header:        map[string]string{},
				Form:          []models.FormData{},
				Body:          blockWithEmptyLines,
				BodyRaw:       models.BinaryBytes{0x00, 0xff, 0xfe, 0x80, 0x42},
				BodyUndecoded: true,
			},
			Res: models.HTTPResp{
				StatusCode: 500,
				Header:     map[string]string{},
				Body:       leadingBreakBody,
			},
			Result: models.Result{
				StatusCode: models.IntResult{Normal: false, Expected: 200, Actual: 500},
				HeadersResult: []models.HeaderResult{{
					Normal:   false,
					Expected: models.Header{Key: "X-Custom", Value: []string{}},
					Actual:   models.Header{Key: "X-Custom", Value: []string{"v"}},
				}},
				TrailerResult: []models.HeaderResult{
					{
						Normal:   false,
						Expected: models.Header{Key: "Grpc-Status", Value: []string{}},
						Actual:   models.Header{Key: "Grpc-Status", Value: []string{"0"}},
					},
					{
						Normal:   false,
						Expected: models.Header{Key: "X-Trailer-Act", Value: []string{"1"}},
						Actual:   models.Header{Key: "X-Trailer-Act", Value: []string{}},
					},
				},
				BodyResult: []models.BodyResult{{
					Normal:   false,
					Type:     models.Plain,
					Expected: blockWithEmptyLines,
					Actual:   leadingBreakBody,
				}},
				DepResult: []models.DepResult{{
					Name: "mock-1",
					Type: "HTTP",
					Meta: []models.DepMetaResult{},
				}},
			},
			FailureInfo: models.FailureInfo{
				UnmatchedCalls: []models.UnmatchedCall{{
					Protocol:      "Postgres",
					Destination:   "db:5432",
					ActualSummary: "SELECT 1",
					Source:        &models.Origin{Comm: "worker", Exe: "./worker", PID: 9999},
				}},
			},
		},
		{
			Kind:       models.GRPC_EXPORT,
			Name:       "test-set-0",
			Status:     models.TestStatusObsolete,
			TestCaseID: "test-3",
			TimeTaken:  "8ms",
			GrpcReq: models.GrpcReq{
				Headers: models.GrpcHeaders{
					PseudoHeaders:   map[string]string{":path": "/svc/Call"},
					OrdinaryHeaders: map[string]string{},
				},
				Body: models.GrpcLengthPrefixedMessage{DecodedData: "1: \"hello\""},
			},
			GrpcRes: models.GrpcResp{
				Headers: models.GrpcHeaders{
					PseudoHeaders:   map[string]string{},
					OrdinaryHeaders: map[string]string{"grpc-status": "0"},
				},
				Trailers: models.GrpcHeaders{
					PseudoHeaders:   map[string]string{},
					OrdinaryHeaders: map[string]string{},
				},
				Body: models.GrpcLengthPrefixedMessage{DecodedData: "1: \"world\""},
			},
			Result: models.Result{
				BodyResult: []models.BodyResult{},
			},
		},
	}
}

// TestResultSpillByteIdenticalReports verifies that InsertReport streaming
// directly from spilled TestResult rows produces byte-identical YAML and JSON
// output compared to origin/main's in-memory InsertReport and golden marshaling.
func TestResultSpillByteIdenticalReports(t *testing.T) {
	ctx := context.Background()
	rows := buildRichSpillResults()

	formats := []struct {
		name string
		fmt  yaml.Format
	}{
		{name: "yaml", fmt: yaml.FormatYAML},
		{name: "yaml_default", fmt: ""},
		{name: "json", fmt: yaml.FormatJSON},
	}

	makeHead := func() *models.TestReport {
		return &models.TestReport{
			Version:       models.GetVersion(),
			Name:          "test-set-0-report",
			Status:        string(models.TestSetStatusFailed),
			FailureReason: "mismatch\r\nin\ttest-2\x00",
			Success:       1,
			Failure:       1,
			Obsolete:      1,
			Total:         len(rows),
			TestSet:       "test-set-0",
			TimeTaken:     "65ms",
			CmdUsed:       "go\trun\r\n./cmd/app",
			AppLogs:       "line1\n\nline2\r\n\tindented\x07\n",
			UnclaimedCalls: []models.UnmatchedCall{{
				Protocol:      "HTTP",
				Destination:   "metrics:9090",
				ActualSummary: "POST /flush",
				Source:        &models.Origin{Comm: "app", Exe: "./app", PID: 77},
			}},
		}
	}

	for _, f := range formats {
		t.Run(f.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			t.Setenv("TMPDIR", tmpDir)

			// 1. Spilled store: low threshold forces spill on the first/second row.
			spilledDir := filepath.Join(t.TempDir(), "keploy", "reports")
			spilledDB := NewWithFormat(zap.NewNop(), spilledDir, f.fmt)
			spilledDB.SpillThresholdBytes = 128
			defer func() { _ = spilledDB.Close() }()

			for i := range rows {
				r := rows[i]
				if err := spilledDB.StageJudgedTestCaseResult(ctx, "test-run-0", "test-set-0", &r); err != nil {
					t.Fatalf("StageJudgedTestCaseResult(%d): %v", i, err)
				}
			}
			if err := spilledDB.FlushStagedTestCaseResults(ctx, "test-run-0", "test-set-0"); err != nil {
				t.Fatalf("FlushStagedTestCaseResults: %v", err)
			}
			if !spilledDB.IsTestSetSpilled("test-run-0", "test-set-0") {
				t.Fatal("expected test set to have spilled to disk")
			}

			spilledRep := makeHead() // Tests == nil -> streams directly from spill bucket
			if err := spilledDB.InsertReport(ctx, "test-run-0", "test-set-0", spilledRep); err != nil {
				t.Fatalf("spilled InsertReport: %v", err)
			}

			ext := f.fmt.FileExtension()
			spilledPath := filepath.Join(spilledDir, "test-run-0", spilledRep.Name+"."+ext)
			spilledBytes, err := os.ReadFile(spilledPath)
			if err != nil {
				t.Fatalf("ReadFile(spilled): %v", err)
			}

			// 2. Compare against goldenByteExpected with exact same CreatedAt.
			goldenRep := makeHead()
			goldenRep.CreatedAt = spilledRep.CreatedAt
			goldenRep.Tests = append([]models.TestResult(nil), rows...)
			wantBytes := goldenByteExpected(t, f.fmt, goldenRep)

			if !bytes.Equal(spilledBytes, wantBytes) {
				t.Fatalf("spilled InsertReport differs from golden (got %d bytes, want %d bytes)\n--- got ---\n%s\n--- want ---\n%s",
					len(spilledBytes), len(wantBytes), string(spilledBytes), string(wantBytes))
			}

			// 3. Verify GetReport round-trips all tests cleanly.
			gotRep, err := spilledDB.GetReport(ctx, "test-run-0", "test-set-0")
			if err != nil {
				t.Fatalf("GetReport: %v", err)
			}
			if len(gotRep.Tests) != len(rows) {
				t.Fatalf("GetReport len(Tests) = %d, want %d", len(gotRep.Tests), len(rows))
			}
		})
	}
}

// TestResultSpillRangerAndVerdictIDsMatchGetTestCaseResults verifies that
// RangeTestCaseResults and GetTestCaseVerdictIDs match GetTestCaseResults both
// below and above the spill threshold, including concurrent readers and
// post-hook verdict synchronization.
func TestResultSpillRangerAndVerdictIDsMatchGetTestCaseResults(t *testing.T) {
	ctx := context.Background()

	for _, spilled := range []bool{false, true} {
		name := "in_memory"
		threshold := int64(-1)
		if spilled {
			name = "spilled"
			threshold = 2048
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			db := New(zap.NewNop(), filepath.Join(t.TempDir(), "keploy", "reports"))
			db.SpillThresholdBytes = threshold
			defer func() { _ = db.Close() }()

			// Missing run / set errors match across all readers.
			if err := db.RangeTestCaseResults(ctx, "missing-run", "set-0", func(*models.TestResult) error { return nil }); err == nil {
				t.Fatal("expected error for missing run in RangeTestCaseResults")
			}
			if _, _, err := db.GetTestCaseVerdictIDs(ctx, "missing-run", "set-0"); err == nil {
				t.Fatal("expected error for missing run in GetTestCaseVerdictIDs")
			}

			statuses := []models.TestStatus{
				models.TestStatusPassed,
				models.TestStatusFailed,
				models.TestStatusObsolete,
				models.TestStatusIgnored,
				models.TestStatusPassed,
				models.TestStatusFailed,
			}
			body := strings.Repeat("payload-", 256)
			for i, st := range statuses {
				r := &models.TestResult{
					Kind:       models.HTTP,
					Name:       "test-set-0",
					Status:     st,
					TestCaseID: fmt.Sprintf("test-%d", i+1),
					Req:        models.HTTPReq{Method: "POST", URL: "http://127.0.0.1:8080/x", Body: body},
					Res:        models.HTTPResp{StatusCode: 200, Body: body},
				}
				if err := db.StageJudgedTestCaseResult(ctx, "run-1", "set-0", r); err != nil {
					t.Fatalf("StageJudgedTestCaseResult(%d): %v", i, err)
				}
			}
			if err := db.FlushStagedTestCaseResults(ctx, "run-1", "set-0"); err != nil {
				t.Fatalf("FlushStagedTestCaseResults: %v", err)
			}

			if db.IsTestSetSpilled("run-1", "set-0") != spilled {
				t.Fatalf("IsTestSetSpilled = %v, want %v", db.IsTestSetSpilled("run-1", "set-0"), spilled)
			}

			full, err := db.GetTestCaseResults(ctx, "run-1", "set-0")
			if err != nil {
				t.Fatalf("GetTestCaseResults: %v", err)
			}

			var ranged []models.TestResult
			if err := db.RangeTestCaseResults(ctx, "run-1", "set-0", func(r *models.TestResult) error {
				ranged = append(ranged, *r)
				return nil
			}); err != nil {
				t.Fatalf("RangeTestCaseResults: %v", err)
			}
			if len(ranged) != len(full) {
				t.Fatalf("ranged len = %d, want %d", len(ranged), len(full))
			}
			for i := range full {
				if ranged[i].TestCaseID != full[i].TestCaseID ||
					ranged[i].Status != full[i].Status ||
					ranged[i].Req.Body != full[i].Req.Body ||
					ranged[i].Res.Body != full[i].Res.Body {
					t.Fatalf("row %d mismatch between RangeTestCaseResults and GetTestCaseResults", i)
				}
			}

			// Verify ErrStopIteration stops cleanly after 2 rows.
			stoppedAt := 0
			if err := db.RangeTestCaseResults(ctx, "run-1", "set-0", func(*models.TestResult) error {
				stoppedAt++
				if stoppedAt == 2 {
					return ErrStopIteration
				}
				return nil
			}); err != nil {
				t.Fatalf("RangeTestCaseResults(ErrStopIteration): %v", err)
			}
			if stoppedAt != 2 {
				t.Fatalf("stoppedAt = %d, want 2", stoppedAt)
			}

			// Verify arbitrary callback error propagates.
			sentinel := errors.New("boom")
			if err := db.RangeTestCaseResults(ctx, "run-1", "set-0", func(*models.TestResult) error {
				return sentinel
			}); !errors.Is(err, sentinel) {
				t.Fatalf("RangeTestCaseResults error = %v, want %v", err, sentinel)
			}

			// Verify GetTestCaseVerdictIDs matches GetTestCaseResults.
			failedIDs, passedIDs, err := db.GetTestCaseVerdictIDs(ctx, "run-1", "set-0")
			if err != nil {
				t.Fatalf("GetTestCaseVerdictIDs: %v", err)
			}
			wantFailed := []string{"test-2", "test-6"}
			wantPassed := []string{"test-1", "test-5"}
			if strings.Join(failedIDs, ",") != strings.Join(wantFailed, ",") {
				t.Fatalf("failedIDs = %v, want %v", failedIDs, wantFailed)
			}
			if strings.Join(passedIDs, ",") != strings.Join(wantPassed, ",") {
				t.Fatalf("passedIDs = %v, want %v", passedIDs, wantPassed)
			}

			// Verify concurrent RangeTestCaseResults + ClearTestCaseResults is race-free.
			var wg sync.WaitGroup
			for g := 0; g < 4; g++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					_ = db.RangeTestCaseResults(ctx, "run-1", "set-0", func(*models.TestResult) error {
						return nil
					})
				}()
			}
			db.ClearTestCaseResults(ctx, "run-1", "set-0")
			wg.Wait()
		})
	}
}

// setTestTempDir redirects os.TempDir() on both Unix (TMPDIR) and Windows
// (TMP, TEMP, USERPROFILE) for the duration of t.
func setTestTempDir(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("TMPDIR", dir)
	if runtime.GOOS == "windows" {
		t.Setenv("TMP", dir)
		t.Setenv("TEMP", dir)
		t.Setenv("USERPROFILE", dir)
	}
}

// TestResultSpillTempFileCleanupAndFallback verifies unlinked temp-file
// behavior on Unix, zero leftover files on Clear/Close, and graceful in-memory
// fallback when TMPDIR is unavailable.
func TestResultSpillTempFileCleanupAndFallback(t *testing.T) {
	ctx := context.Background()

	t.Run("unlinked_on_unix_and_cleaned_on_close", func(t *testing.T) {
		tmpDir := t.TempDir()
		setTestTempDir(t, tmpDir)

		db := New(zap.NewNop(), filepath.Join(t.TempDir(), "keploy", "reports"))
		db.SpillThresholdBytes = 1024

		body := strings.Repeat("x", 4096)
		for i := 0; i < 4; i++ {
			if err := db.StageJudgedTestCaseResult(ctx, "run-1", "set-0", &models.TestResult{
				Kind:       models.HTTP,
				Status:     models.TestStatusPassed,
				TestCaseID: fmt.Sprintf("test-%d", i),
				Req:        models.HTTPReq{Method: "GET", URL: "http://localhost/", Body: body},
			}); err != nil {
				t.Fatalf("StageJudgedTestCaseResult: %v", err)
			}
		}
		if err := db.FlushStagedTestCaseResults(ctx, "run-1", "set-0"); err != nil {
			t.Fatalf("FlushStagedTestCaseResults: %v", err)
		}
		if !db.IsTestSetSpilled("run-1", "set-0") {
			t.Fatal("expected set to be spilled")
		}

		if runtime.GOOS != "windows" {
			entries, err := os.ReadDir(tmpDir)
			if err != nil {
				t.Fatalf("ReadDir(TMPDIR): %v", err)
			}
			if len(entries) != 0 {
				t.Fatalf("expected unlinked spill file (0 visible entries in TMPDIR while open), got %d", len(entries))
			}
		}

		// Data is still readable through the open unlinked descriptor.
		count := 0
		if err := db.RangeTestCaseResults(ctx, "run-1", "set-0", func(r *models.TestResult) error {
			if r.Req.Body != body {
				return fmt.Errorf("body mismatch at %s", r.TestCaseID)
			}
			count++
			return nil
		}); err != nil {
			t.Fatalf("RangeTestCaseResults: %v", err)
		}
		if count != 4 {
			t.Fatalf("ranged %d rows, want 4", count)
		}

		// ClearTestCaseResults closes and removes the bucket cleanly.
		db.ClearTestCaseResults(ctx, "run-1", "set-0")
		if _, err := db.GetTestCaseResults(ctx, "run-1", "set-0"); err == nil {
			t.Fatal("expected not-found error after ClearTestCaseResults")
		}
		if err := db.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		entries, err := os.ReadDir(tmpDir)
		if err != nil {
			t.Fatalf("ReadDir(TMPDIR) after close: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("leaked %d temp file(s) in TMPDIR after close", len(entries))
		}
	})

	t.Run("missing_tmpdir_falls_back_to_memory_without_data_loss", func(t *testing.T) {
		missingDir := filepath.Join(t.TempDir(), "does-not-exist-subdir")
		setTestTempDir(t, missingDir)

		db := New(zap.NewNop(), filepath.Join(t.TempDir(), "keploy", "reports"))
		db.SpillThresholdBytes = 1024
		defer func() { _ = db.Close() }()

		body := strings.Repeat("y", 2048)
		for i := 0; i < 5; i++ {
			if err := db.StageJudgedTestCaseResult(ctx, "run-1", "set-0", &models.TestResult{
				Kind:       models.HTTP,
				Status:     models.TestStatusPassed,
				TestCaseID: fmt.Sprintf("test-%d", i),
				Req:        models.HTTPReq{Method: "GET", URL: "http://localhost/", Body: body},
			}); err != nil {
				t.Fatalf("StageJudgedTestCaseResult: %v", err)
			}
		}
		if err := db.FlushStagedTestCaseResults(ctx, "run-1", "set-0"); err != nil {
			t.Fatalf("FlushStagedTestCaseResults: %v", err)
		}
		if db.IsTestSetSpilled("run-1", "set-0") {
			t.Fatal("expected spill fallback to keep rows in memory when TMPDIR does not exist")
		}
		got, err := db.GetTestCaseResults(ctx, "run-1", "set-0")
		if err != nil {
			t.Fatalf("GetTestCaseResults: %v", err)
		}
		if len(got) != 5 {
			t.Fatalf("got %d rows after fallback, want 5", len(got))
		}
	})
}

// TestResultSpillBoundedHeap2624x16KiB verifies that inserting 2,624 x 16 KiB
// test results (each with distinct 16 KiB req/resp bodies, ~84 MiB raw payload
// + expected/actual copies) spills cleanly and keeps live Go heap bounded
// while supporting GetTestCaseVerdictIDs, RangeTestCaseResults, and streaming
// InsertReport.
func TestResultSpillBoundedHeap2624x16KiB(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)

	reportsDir := filepath.Join(t.TempDir(), "keploy", "reports")
	db := New(zap.NewNop(), reportsDir)
	db.SpillThresholdBytes = 4 << 20 // 4 MiB threshold for tight heap proof
	defer func() { _ = db.Close() }()

	runtime.GC()
	runtime.GC()
	var baseMem runtime.MemStats
	runtime.ReadMemStats(&baseMem)

	const (
		totalRows = 2624
		bodySize  = 16 << 10 // 16 KiB
	)
	pad := strings.Repeat("k", bodySize-32)
	for i := 0; i < totalRows; i++ {
		st := models.TestStatusPassed
		if i%10 == 0 {
			st = models.TestStatusFailed
		}
		// Distinct string per test so Go cannot share a single backing array.
		reqBody := fmt.Sprintf("req-%06d-%s", i, pad)
		resBody := fmt.Sprintf("res-%06d-%s", i, pad)
		r := &models.TestResult{
			Kind:       models.HTTP,
			Name:       "test-set-big",
			Status:     st,
			TestCaseID: fmt.Sprintf("test-%d", i+1),
			TimeTaken:  "2ms",
			Req:        models.HTTPReq{Method: "POST", URL: "http://127.0.0.1:8080/items", Body: reqBody},
			Res:        models.HTTPResp{StatusCode: 200, Body: resBody},
			Result: models.Result{
				StatusCode: models.IntResult{Normal: true, Expected: 200, Actual: 200},
				BodyResult: []models.BodyResult{{
					Normal:   st == models.TestStatusPassed,
					Type:     models.Plain,
					Expected: resBody,
					Actual:   resBody,
				}},
			},
		}
		if err := db.StageJudgedTestCaseResult(ctx, "test-run-big", "test-set-big", r); err != nil {
			t.Fatalf("StageJudgedTestCaseResult(%d): %v", i, err)
		}
	}
	if err := db.FlushStagedTestCaseResults(ctx, "test-run-big", "test-set-big"); err != nil {
		t.Fatalf("FlushStagedTestCaseResults: %v", err)
	}

	if !db.IsTestSetSpilled("test-run-big", "test-set-big") {
		t.Fatal("expected 2624 x 16 KiB set to spill")
	}

	runtime.GC()
	runtime.GC()
	var afterInsert runtime.MemStats
	runtime.ReadMemStats(&afterInsert)

	liveDelta := int64(afterInsert.HeapAlloc) - int64(baseMem.HeapAlloc)
	// Raw unique req+resp strings alone are 2624 * 32 KiB = 82 MiB (plus struct
	// overhead). Spilled live heap delta must stay well under 24 MiB.
	const maxAllowedLiveDelta = 24 << 20
	if liveDelta > maxAllowedLiveDelta {
		t.Fatalf("live heap delta after 2624 x 16 KiB spilled inserts = %.2f MiB, want <= %.2f MiB",
			float64(liveDelta)/(1<<20), float64(maxAllowedLiveDelta)/(1<<20))
	}

	failedIDs, passedIDs, err := db.GetTestCaseVerdictIDs(ctx, "test-run-big", "test-set-big")
	if err != nil {
		t.Fatalf("GetTestCaseVerdictIDs: %v", err)
	}
	wantFailed := (totalRows + 9) / 10
	wantPassed := totalRows - wantFailed
	if len(failedIDs) != wantFailed || len(passedIDs) != wantPassed {
		t.Fatalf("verdicts got failed=%d passed=%d, want failed=%d passed=%d",
			len(failedIDs), len(passedIDs), wantFailed, wantPassed)
	}

	seen := 0
	if err := db.RangeTestCaseResults(ctx, "test-run-big", "test-set-big", func(r *models.TestResult) error {
		if !strings.HasPrefix(r.Req.Body, fmt.Sprintf("req-%06d-", seen)) {
			return fmt.Errorf("row %d req body mismatch", seen)
		}
		seen++
		return nil
	}); err != nil {
		t.Fatalf("RangeTestCaseResults: %v", err)
	}
	if seen != totalRows {
		t.Fatalf("RangeTestCaseResults saw %d rows, want %d", seen, totalRows)
	}

	// Stream InsertReport directly from spilled bucket without materializing slice.
	rep := &models.TestReport{
		Version:   models.GetVersion(),
		TestSet:   "test-set-big",
		Status:    string(models.TestSetStatusFailed),
		Total:     totalRows,
		Success:   wantPassed,
		Failure:   wantFailed,
		TimeTaken: "5s",
	}
	if err := db.InsertReport(ctx, "test-run-big", "test-set-big", rep); err != nil {
		t.Fatalf("streaming InsertReport from spilled bucket: %v", err)
	}

	db.ClearTestCaseResults(ctx, "test-run-big", "test-set-big")
	if runtime.GOOS != "windows" {
		if entries, err := os.ReadDir(tmpDir); err != nil || len(entries) != 0 {
			t.Fatalf("TMPDIR after ClearTestCaseResults: entries=%d err=%v", len(entries), err)
		}
	}
}

// TestResultSpillTrailerResultNonNilEmptyRoundTrip verifies that spilling
// preserves non-nil empty Result.TrailerResult and
// Result.TrailerResult[i].{Expected,Actual}.Value slices across gob round-trip.
func TestResultSpillTrailerResultNonNilEmptyRoundTrip(t *testing.T) {
	ctx := context.Background()
	t.Setenv("TMPDIR", t.TempDir())

	db := New(zap.NewNop(), filepath.Join(t.TempDir(), "keploy", "reports"))
	db.SpillThresholdBytes = 1024
	defer func() { _ = db.Close() }()

	pad := strings.Repeat("t", 4096)
	rows := []models.TestResult{
		{
			Kind:       models.GRPC_EXPORT,
			Name:       "set-trailer",
			Status:     models.TestStatusFailed,
			TestCaseID: "test-1",
			Req:        models.HTTPReq{Body: pad},
			Result: models.Result{
				TrailerResult: []models.HeaderResult{
					{
						Normal:   false,
						Expected: models.Header{Key: "x-exp-empty", Value: []string{}},
						Actual:   models.Header{Key: "x-exp-empty", Value: []string{"live"}},
					},
					{
						Normal:   false,
						Expected: models.Header{Key: "x-act-empty", Value: []string{"rec"}},
						Actual:   models.Header{Key: "x-act-empty", Value: []string{}},
					},
					{
						Normal:   true,
						Expected: models.Header{Key: "x-both-nil", Value: nil},
						Actual:   models.Header{Key: "x-both-nil", Value: nil},
					},
				},
			},
		},
		{
			Kind:       models.GRPC_EXPORT,
			Name:       "set-trailer",
			Status:     models.TestStatusPassed,
			TestCaseID: "test-2",
			Req:        models.HTTPReq{Body: pad},
			Result: models.Result{
				TrailerResult: []models.HeaderResult{},
			},
		},
	}

	for i := range rows {
		if err := db.StageJudgedTestCaseResult(ctx, "run-tr", "set-trailer", &rows[i]); err != nil {
			t.Fatalf("StageJudgedTestCaseResult(%d): %v", i, err)
		}
	}
	if err := db.FlushStagedTestCaseResults(ctx, "run-tr", "set-trailer"); err != nil {
		t.Fatalf("FlushStagedTestCaseResults: %v", err)
	}
	if !db.IsTestSetSpilled("run-tr", "set-trailer") {
		t.Fatal("expected test set to spill")
	}

	checkRows := func(label string, got []models.TestResult) {
		t.Helper()
		if len(got) != 2 {
			t.Fatalf("%s: len=%d, want 2", label, len(got))
		}
		tr := got[0].Result.TrailerResult
		if len(tr) != 3 {
			t.Fatalf("%s: row 0 len(TrailerResult)=%d, want 3", label, len(tr))
		}
		if tr[0].Expected.Value == nil || len(tr[0].Expected.Value) != 0 {
			t.Fatalf("%s: row 0 TrailerResult[0].Expected.Value = %#v, want non-nil empty []string{}", label, tr[0].Expected.Value)
		}
		if tr[1].Actual.Value == nil || len(tr[1].Actual.Value) != 0 {
			t.Fatalf("%s: row 0 TrailerResult[1].Actual.Value = %#v, want non-nil empty []string{}", label, tr[1].Actual.Value)
		}
		if tr[2].Expected.Value != nil || tr[2].Actual.Value != nil {
			t.Fatalf("%s: row 0 TrailerResult[2] nil slices became non-nil: exp=%#v act=%#v", label, tr[2].Expected.Value, tr[2].Actual.Value)
		}
		if got[1].Result.TrailerResult == nil || len(got[1].Result.TrailerResult) != 0 {
			t.Fatalf("%s: row 1 TrailerResult = %#v, want non-nil empty []models.HeaderResult{}", label, got[1].Result.TrailerResult)
		}
	}

	gotAll, err := db.GetTestCaseResults(ctx, "run-tr", "set-trailer")
	if err != nil {
		t.Fatalf("GetTestCaseResults: %v", err)
	}
	checkRows("GetTestCaseResults", gotAll)

	var ranged []models.TestResult
	if err := db.RangeTestCaseResults(ctx, "run-tr", "set-trailer", func(r *models.TestResult) error {
		ranged = append(ranged, *r)
		return nil
	}); err != nil {
		t.Fatalf("RangeTestCaseResults: %v", err)
	}
	checkRows("RangeTestCaseResults", ranged)
}

// TestResultSpillPostHookVerdictReconciliation verifies that after InsertReport
// persists post-hook status flips (FAILED->PASSED, FAILED->IGNORED,
// PASSED->FAILED, and unsent refused/not-found rows), RangeTestCaseResults,
// GetTestCaseResults, GetTestCaseVerdictIDs, and GetTestCaseMustPassVerdicts
// all return the synced post-hook verdicts and match the non-spilled in-memory
// path identically (including when InsertReport reorders rows).
func TestResultSpillPostHookVerdictReconciliation(t *testing.T) {
	ctx := context.Background()

	type snapshot struct {
		rangedStatuses []models.TestStatus
		fullStatuses   []models.TestStatus
		verdictFailed  []string
		verdictPassed  []string
		mpFailed       []string
		mpPassed       []string
		mpDeletable    []string
		mpUnsent       []string
	}

	runCase := func(t *testing.T, spilled bool, reorder bool) snapshot {
		t.Helper()
		t.Setenv("TMPDIR", t.TempDir())
		db := New(zap.NewNop(), filepath.Join(t.TempDir(), "keploy", "reports"))
		if spilled {
			db.SpillThresholdBytes = 1024
		} else {
			db.SpillThresholdBytes = -1
		}
		defer func() { _ = db.Close() }()

		pad := strings.Repeat("p", 2048)
		preHook := []models.TestResult{
			{
				Kind:       models.HTTP,
				TestCaseID: "test-1", // FAILED -> PASSED (rescued)
				Status:     models.TestStatusFailed,
				Req:        models.HTTPReq{Body: pad},
			},
			{
				Kind:       models.HTTP,
				TestCaseID: "test-2", // FAILED -> IGNORED (quarantined)
				Status:     models.TestStatusFailed,
				Req:        models.HTTPReq{Body: pad},
			},
			{
				Kind:       models.HTTP,
				TestCaseID: "test-3", // PASSED -> FAILED (flipped)
				Status:     models.TestStatusPassed,
				Req:        models.HTTPReq{Body: pad},
			},
			{
				Kind:             models.HTTP,
				TestCaseID:       "test-4", // FAILED (refused unsent) -> stays FAILED
				Status:           models.TestStatusFailed,
				Req:              models.HTTPReq{Body: pad},
				TemplateFailures: []models.TemplateFailure{{Where: "header X-Id", Refused: true}},
			},
			{
				Kind:        models.HTTP,
				TestCaseID:  "test-5", // FAILED (not-found unsent) -> stays FAILED
				Status:      models.TestStatusFailed,
				Req:         models.HTTPReq{Body: pad},
				FailureInfo: models.FailureInfo{NotFound: "not on disk"},
			},
			{
				Kind:             models.HTTP,
				TestCaseID:       "test-6", // FAILED (refused unsent) -> IGNORED
				Status:           models.TestStatusFailed,
				Req:              models.HTTPReq{Body: pad},
				TemplateFailures: []models.TemplateFailure{{Where: "header X-Id-2", Refused: true}},
			},
		}
		for i := range preHook {
			if err := db.StageJudgedTestCaseResult(ctx, "run-1", "set-0", &preHook[i]); err != nil {
				t.Fatalf("StageJudgedTestCaseResult(%d): %v", i, err)
			}
		}
		if err := db.FlushStagedTestCaseResults(ctx, "run-1", "set-0"); err != nil {
			t.Fatalf("FlushStagedTestCaseResults: %v", err)
		}
		if db.IsTestSetSpilled("run-1", "set-0") != spilled {
			t.Fatalf("IsTestSetSpilled = %v, want %v", db.IsTestSetSpilled("run-1", "set-0"), spilled)
		}

		// Simulate BeforeTestResult mutating the post-hook TestResult slice.
		postHook, err := db.GetTestCaseResults(ctx, "run-1", "set-0")
		if err != nil {
			t.Fatalf("pre-hook GetTestCaseResults: %v", err)
		}
		// Copy so the in-memory arm also proves reconciliation works even when
		// the report slice does not alias bucket.mem.
		postHookCopy := append([]models.TestResult(nil), postHook...)
		postHookCopy[0].Status = models.TestStatusPassed  // test-1: FAILED -> PASSED
		postHookCopy[1].Status = models.TestStatusIgnored // test-2: FAILED -> IGNORED
		postHookCopy[2].Status = models.TestStatusFailed  // test-3: PASSED -> FAILED
		postHookCopy[5].Status = models.TestStatusIgnored // test-6: FAILED -> IGNORED
		if reorder {
			// Reverse order to exercise ID-keyed reconciliation fallback.
			for i, j := 0, len(postHookCopy)-1; i < j; i, j = i+1, j-1 {
				postHookCopy[i], postHookCopy[j] = postHookCopy[j], postHookCopy[i]
			}
		}

		rep := &models.TestReport{
			Version: models.GetVersion(),
			TestSet: "set-0",
			Status:  string(models.TestSetStatusFailed),
			Total:   len(postHookCopy),
			Tests:   postHookCopy,
		}
		if err := db.InsertReport(ctx, "run-1", "set-0", rep); err != nil {
			t.Fatalf("InsertReport: %v", err)
		}

		var snap snapshot
		if err := db.RangeTestCaseResults(ctx, "run-1", "set-0", func(r *models.TestResult) error {
			snap.rangedStatuses = append(snap.rangedStatuses, r.Status)
			return nil
		}); err != nil {
			t.Fatalf("RangeTestCaseResults: %v", err)
		}
		full, err := db.GetTestCaseResults(ctx, "run-1", "set-0")
		if err != nil {
			t.Fatalf("post-hook GetTestCaseResults: %v", err)
		}
		for i := range full {
			snap.fullStatuses = append(snap.fullStatuses, full[i].Status)
		}
		snap.verdictFailed, snap.verdictPassed, err = db.GetTestCaseVerdictIDs(ctx, "run-1", "set-0")
		if err != nil {
			t.Fatalf("GetTestCaseVerdictIDs: %v", err)
		}
		snap.mpFailed, snap.mpPassed, snap.mpDeletable, snap.mpUnsent, err = db.GetTestCaseMustPassVerdicts(ctx, "run-1", "set-0")
		if err != nil {
			t.Fatalf("GetTestCaseMustPassVerdicts: %v", err)
		}
		return snap
	}

	for _, reorder := range []bool{false, true} {
		name := "in_order"
		if reorder {
			name = "reordered"
		}
		t.Run(name, func(t *testing.T) {
			memSnap := runCase(t, false, reorder)
			spilledSnap := runCase(t, true, reorder)

			wantStatuses := []models.TestStatus{
				models.TestStatusPassed,
				models.TestStatusIgnored,
				models.TestStatusFailed,
				models.TestStatusFailed,
				models.TestStatusFailed,
				models.TestStatusIgnored,
			}
			for label, got := range map[string][]models.TestStatus{
				"mem.Range":     memSnap.rangedStatuses,
				"mem.Get":       memSnap.fullStatuses,
				"spilled.Range": spilledSnap.rangedStatuses,
				"spilled.Get":   spilledSnap.fullStatuses,
			} {
				if len(got) != len(wantStatuses) {
					t.Fatalf("%s len=%d, want %d", label, len(got), len(wantStatuses))
				}
				for i := range wantStatuses {
					if got[i] != wantStatuses[i] {
						t.Fatalf("%s[%d] = %q, want %q", label, i, got[i], wantStatuses[i])
					}
				}
			}

			join := func(ss []string) string { return strings.Join(ss, ",") }
			if join(spilledSnap.verdictFailed) != join(memSnap.verdictFailed) ||
				join(spilledSnap.verdictPassed) != join(memSnap.verdictPassed) ||
				join(spilledSnap.mpFailed) != join(memSnap.mpFailed) ||
				join(spilledSnap.mpPassed) != join(memSnap.mpPassed) ||
				join(spilledSnap.mpDeletable) != join(memSnap.mpDeletable) ||
				join(spilledSnap.mpUnsent) != join(memSnap.mpUnsent) {
				t.Fatalf("spilled verdicts differ from in-memory:\nspilled=%+v\nmem=%+v", spilledSnap, memSnap)
			}

			wantDeletable := "test-3"
			if join(spilledSnap.mpDeletable) != wantDeletable {
				t.Fatalf("mpDeletable = %v, want [%s]", spilledSnap.mpDeletable, wantDeletable)
			}
			wantUnsent := "test-4,test-5"
			if reorder {
				wantUnsent = "test-5,test-4"
			}
			if join(spilledSnap.mpUnsent) != wantUnsent {
				t.Fatalf("mpUnsent = %v, want [%s]", spilledSnap.mpUnsent, wantUnsent)
			}
			if join(spilledSnap.mpPassed) != "test-1" {
				t.Fatalf("mpPassed = %v, want [test-1]", spilledSnap.mpPassed)
			}
		})
	}
}

// TestResultSpillCancelledContextReadsAllRows verifies that both
// GetTestCaseResults and GetTestCaseResultsShallow ignore context cancellation
// and return every spilled row cleanly.
func TestResultSpillCancelledContextReadsAllRows(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	db := New(zap.NewNop(), filepath.Join(t.TempDir(), "keploy", "reports"))
	db.SpillThresholdBytes = 1024
	defer func() { _ = db.Close() }()

	rows := buildRichSpillResults()
	for i := range rows {
		r := rows[i]
		if err := db.StageJudgedTestCaseResult(context.Background(), "run-cancel", "set-cancel", &r); err != nil {
			t.Fatalf("StageJudgedTestCaseResult(%d): %v", i, err)
		}
	}
	if err := db.FlushStagedTestCaseResults(context.Background(), "run-cancel", "set-cancel"); err != nil {
		t.Fatalf("FlushStagedTestCaseResults: %v", err)
	}
	if !db.IsTestSetSpilled("run-cancel", "set-cancel") {
		t.Fatal("expected set to spill")
	}

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	gotFull, err := db.GetTestCaseResults(cancelledCtx, "run-cancel", "set-cancel")
	if err != nil {
		t.Fatalf("GetTestCaseResults(cancelledCtx): %v", err)
	}
	if len(gotFull) != len(rows) {
		t.Fatalf("GetTestCaseResults(cancelledCtx) len=%d, want %d", len(gotFull), len(rows))
	}
	for i := range rows {
		if gotFull[i].TestCaseID != rows[i].TestCaseID ||
			gotFull[i].Req.Body != rows[i].Req.Body ||
			gotFull[i].Res.Body != rows[i].Res.Body ||
			gotFull[i].GrpcReq.Body.DecodedData != rows[i].GrpcReq.Body.DecodedData ||
			gotFull[i].GrpcRes.Body.DecodedData != rows[i].GrpcRes.Body.DecodedData {
			t.Fatalf("row %d body mismatch under cancelled context", i)
		}
	}

	gotShallow, _, release, err := db.GetTestCaseResultsShallow(cancelledCtx, "run-cancel", "set-cancel")
	if err != nil {
		t.Fatalf("GetTestCaseResultsShallow(cancelledCtx): %v", err)
	}
	defer release()
	if len(gotShallow) != len(rows) {
		t.Fatalf("GetTestCaseResultsShallow(cancelledCtx) len=%d, want %d", len(gotShallow), len(rows))
	}
	for i := range rows {
		if gotShallow[i].TestCaseID != rows[i].TestCaseID {
			t.Fatalf("shallow row %d id = %q, want %q", i, gotShallow[i].TestCaseID, rows[i].TestCaseID)
		}
		if hasAnyBody(&gotShallow[i]) {
			t.Fatalf("shallow row %d still holds body strings in memory", i)
		}
	}
}

// TestResultSpillStagerShallowReadAndStreamingInsertReport exercises
// StageJudgedTestCaseResult (including replacement preserving first-seen
// order), TakeStagedTestCaseResult, FlushStagedTestCaseResults,
// GetTestCaseResultsShallow, and lease-backed streaming InsertReport in both
// YAML and JSON formats.
func TestResultSpillStagerShallowReadAndStreamingInsertReport(t *testing.T) {
	ctx := context.Background()
	rows := buildRichSpillResults()

	for _, f := range []struct {
		name string
		fmt  yaml.Format
	}{
		{name: "yaml", fmt: yaml.FormatYAML},
		{name: "json", fmt: yaml.FormatJSON},
	} {
		t.Run(f.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			t.Setenv("TMPDIR", tmpDir)

			reportsDir := filepath.Join(t.TempDir(), "keploy", "reports")
			db := NewWithFormat(zap.NewNop(), reportsDir, f.fmt)
			db.SpillThresholdBytes = 1024
			defer func() { _ = db.Close() }()

			// Cycle 1: stage test-1 (preliminary copy), test-2, test-3.
			prelim := rows[0]
			prelim.Req.Body = strings.Repeat("stale-cycle-1-", 256)
			if err := db.StageJudgedTestCaseResult(ctx, "run-stage", "set-stage", &prelim); err != nil {
				t.Fatalf("StageJudgedTestCaseResult(prelim): %v", err)
			}
			r1 := rows[1]
			if err := db.StageJudgedTestCaseResult(ctx, "run-stage", "set-stage", &r1); err != nil {
				t.Fatalf("StageJudgedTestCaseResult(test-2): %v", err)
			}
			r2 := rows[2]
			if err := db.StageJudgedTestCaseResult(ctx, "run-stage", "set-stage", &r2); err != nil {
				t.Fatalf("StageJudgedTestCaseResult(test-3): %v", err)
			}

			// Cycle 2: replace test-1 in-place (preserving first-seen order),
			// and take test-2 before inserting a follow-up row for test-2.
			final0 := rows[0]
			if err := db.StageJudgedTestCaseResult(ctx, "run-stage", "set-stage", &final0); err != nil {
				t.Fatalf("StageJudgedTestCaseResult(final test-1): %v", err)
			}
			if err := db.TakeStagedTestCaseResult(ctx, "run-stage", "set-stage", rows[1].TestCaseID); err != nil {
				t.Fatalf("TakeStagedTestCaseResult(test-2): %v", err)
			}
			if err := db.FlushStagedTestCaseResults(ctx, "run-stage", "set-stage"); err != nil {
				t.Fatalf("FlushStagedTestCaseResults: %v", err)
			}

			if !db.IsTestSetSpilled("run-stage", "set-stage") {
				t.Fatal("expected staged set to spill during loop")
			}

			shallow, attach, release, err := db.GetTestCaseResultsShallow(ctx, "run-stage", "set-stage")
			if err != nil {
				t.Fatalf("GetTestCaseResultsShallow: %v", err)
			}
			defer release()

			// Committed order: test-2 (taken first), then flushed test-1, test-3.
			if len(shallow) != 3 ||
				shallow[0].TestCaseID != "test-2" ||
				shallow[1].TestCaseID != "test-1" ||
				shallow[2].TestCaseID != "test-3" {
				t.Fatalf("unexpected committed order: %v", []string{shallow[0].TestCaseID, shallow[1].TestCaseID, shallow[2].TestCaseID})
			}
			for i := range shallow {
				if hasAnyBody(&shallow[i]) {
					t.Fatalf("shallow row %d (%s) retained body in memory", i, shallow[i].TestCaseID)
				}
			}

			// Reorder shallow back to run order (test-1, test-2, test-3), just
			// like RunTestSet's runOrder.sort does before InsertReport.
			reordered := []models.TestResult{shallow[1], shallow[0], shallow[2]}

			rep := &models.TestReport{
				Version:   models.GetVersion(),
				Name:      "set-stage-report",
				Status:    string(models.TestSetStatusFailed),
				Success:   1,
				Failure:   1,
				Obsolete:  1,
				Total:     len(reordered),
				TestSet:   "set-stage",
				TimeTaken: "65ms",
				Tests:     reordered,
			}
			if err := db.InsertReport(attach(ctx), "run-stage", "set-stage", rep); err != nil {
				t.Fatalf("InsertReport(with lease): %v", err)
			}

			// Verify InsertReport did not retain hydrated bodies on rep.Tests.
			for i := range rep.Tests {
				if hasAnyBody(&rep.Tests[i]) {
					t.Fatalf("rep.Tests[%d] was mutated with hydrated bodies during streaming InsertReport", i)
				}
			}

			ext := f.fmt.FileExtension()
			gotBytes, err := os.ReadFile(filepath.Join(reportsDir, "run-stage", rep.Name+"."+ext))
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}

			golden := *rep
			golden.Tests = append([]models.TestResult(nil), rows...)
			wantBytes := goldenByteExpected(t, f.fmt, &golden)
			if !bytes.Equal(gotBytes, wantBytes) {
				t.Fatalf("lease-streamed %s report differs from golden (got %d, want %d)\n--- got ---\n%s\n--- want ---\n%s",
					f.name, len(gotBytes), len(wantBytes), string(gotBytes), string(wantBytes))
			}

			release()
			db.ClearTestCaseResults(ctx, "run-stage", "set-stage")
			if runtime.GOOS != "windows" {
				if entries, err := os.ReadDir(tmpDir); err != nil || len(entries) != 0 {
					t.Fatalf("TMPDIR after release+clear: entries=%d err=%v", len(entries), err)
				}
			}
		})
	}
}

// TestResultSpillMidSpillWriteFailureFallback verifies that a mid-spill ENOSPC
// write failure leaves the failing row and all subsequent rows intact in
// memory with zero data loss and produces byte-identical YAML and JSON reports.
func TestResultSpillMidSpillWriteFailureFallback(t *testing.T) {
	ctx := context.Background()
	rows := buildRichSpillResults()
	// Append two more rows so both the transition and post-spill append paths
	// are exercised after the simulated ENOSPC cap triggers.
	extra1 := rows[0]
	extra1.TestCaseID = "test-4"
	extra1.Req.Body = strings.Repeat("extra-4-req-", 256)
	extra1.Res.Body = strings.Repeat("extra-4-res-", 256)
	extra1.Result.BodyResult = []models.BodyResult{{
		Normal:   true,
		Type:     models.Plain,
		Expected: extra1.Res.Body,
		Actual:   extra1.Res.Body,
	}}
	extra2 := rows[1]
	extra2.TestCaseID = "test-5"
	allRows := append(append([]models.TestResult(nil), rows...), extra1, extra2)

	for _, f := range []struct {
		name string
		fmt  yaml.Format
	}{
		{name: "yaml", fmt: yaml.FormatYAML},
		{name: "json", fmt: yaml.FormatJSON},
	} {
		t.Run(f.name, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			reportsDir := filepath.Join(t.TempDir(), "keploy", "reports")
			db := NewWithFormat(zap.NewNop(), reportsDir, f.fmt)
			db.SpillThresholdBytes = 1024
			// Allow row 0 to spill cleanly, then fail on a subsequent spill
			// record to deterministically simulate mid-spill ENOSPC.
			writesSeen := 0
			db.writeSpillHook = func(off int64, n int) error {
				writesSeen++
				if writesSeen >= 2 {
					return errors.New("no space left on device")
				}
				return nil
			}
			defer func() { _ = db.Close() }()

			for i := range allRows {
				r := allRows[i]
				if err := db.StageJudgedTestCaseResult(ctx, "run-enospc", "set-enospc", &r); err != nil {
					t.Fatalf("StageJudgedTestCaseResult(%d): %v", i, err)
				}
			}
			if err := db.FlushStagedTestCaseResults(ctx, "run-enospc", "set-enospc"); err != nil {
				t.Fatalf("FlushStagedTestCaseResults: %v", err)
			}

			if writesSeen < 2 {
				t.Fatalf("expected first row to spill before ENOSPC triggered rollback (writesSeen=%d)", writesSeen)
			}
			if db.IsTestSetSpilled("run-enospc", "set-enospc") {
				t.Fatal("expected mid-spill ENOSPC rollback to move rows back to memory and close the spill file")
			}

			// Verify GetTestCaseResults returns every row intact.
			got, err := db.GetTestCaseResults(ctx, "run-enospc", "set-enospc")
			if err != nil {
				t.Fatalf("GetTestCaseResults: %v", err)
			}
			if len(got) != len(allRows) {
				t.Fatalf("got %d rows, want %d", len(got), len(allRows))
			}
			for i := range allRows {
				if got[i].TestCaseID != allRows[i].TestCaseID ||
					got[i].Req.Body != allRows[i].Req.Body ||
					got[i].Res.Body != allRows[i].Res.Body {
					t.Fatalf("row %d mismatch after mid-spill ENOSPC fallback", i)
				}
			}

			// Verify shallow read + streaming InsertReport produces byte-identical output.
			shallow, attach, release, err := db.GetTestCaseResultsShallow(ctx, "run-enospc", "set-enospc")
			if err != nil {
				t.Fatalf("GetTestCaseResultsShallow: %v", err)
			}
			defer release()

			rep := &models.TestReport{
				Version:   models.GetVersion(),
				Name:      "set-enospc-report",
				Status:    string(models.TestSetStatusFailed),
				Total:     len(shallow),
				TestSet:   "set-enospc",
				TimeTaken: "100ms",
				Tests:     shallow,
			}
			if err := db.InsertReport(attach(ctx), "run-enospc", "set-enospc", rep); err != nil {
				t.Fatalf("InsertReport: %v", err)
			}

			ext := f.fmt.FileExtension()
			gotBytes, err := os.ReadFile(filepath.Join(reportsDir, "run-enospc", rep.Name+"."+ext))
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
			golden := *rep
			golden.Tests = allRows
			wantBytes := goldenByteExpected(t, f.fmt, &golden)
			if !bytes.Equal(gotBytes, wantBytes) {
				t.Fatalf("ENOSPC fallback %s report differs from golden (got %d, want %d)", f.name, len(gotBytes), len(wantBytes))
			}
		})
	}
}

// TestResultSpillUniqueMemoryAccountingAndInRowDedup verifies that
// estimateResultBodyBytes deduplicates shared backing pointers and that
// spilled records deduplicate identical strings both on disk and on hydrate.
func TestResultSpillUniqueMemoryAccountingAndInRowDedup(t *testing.T) {
	reqBody := strings.Repeat("Q", 4096)
	resBody := strings.Repeat("A", 8192)
	// Separate allocation with identical content for Actual.
	actualCopy := string([]byte(resBody))

	row := models.TestResult{
		Kind:       models.HTTP,
		TestCaseID: "test-dedup",
		Status:     models.TestStatusPassed,
		Req:        models.HTTPReq{Body: reqBody},
		Res:        models.HTTPResp{Body: resBody},
		Result: models.Result{
			BodyResult: []models.BodyResult{{
				Normal:   true,
				Type:     models.Plain,
				Expected: resBody, // shares backing pointer with Res.Body
				Actual:   resBody, // shares backing pointer with Res.Body
			}},
		},
	}

	gotEst := estimateResultBodyBytes(&row)
	wantEst := int64(len(reqBody) + len(resBody))
	if gotEst != wantEst {
		t.Fatalf("estimateResultBodyBytes = %d, want %d (aliased strings must not be double-counted)", gotEst, wantEst)
	}

	// Replace Actual with a distinct allocation carrying identical bytes:
	// encodeBodyRecord must still deduplicate it in-row so only 2 strings are
	// written and hydrated Expected/Actual/Res.Body share one backing pointer.
	row.Result.BodyResult[0].Actual = actualCopy
	rec, ok := encodeBodyRecord(nil, &row)
	if !ok {
		t.Fatal("encodeBodyRecord returned ok=false")
	}
	if len(rec) > len(reqBody)+len(resBody)+64 {
		t.Fatalf("encoded body record len = %d, want <= %d (in-row dedup failed)", len(rec), len(reqBody)+len(resBody)+64)
	}

	t.Setenv("TMPDIR", t.TempDir())
	db := New(zap.NewNop(), filepath.Join(t.TempDir(), "keploy", "reports"))
	db.SpillThresholdBytes = 1024
	defer func() { _ = db.Close() }()

	if err := db.StageJudgedTestCaseResult(context.Background(), "run-dedup", "set-dedup", &row); err != nil {
		t.Fatalf("StageJudgedTestCaseResult: %v", err)
	}
	if err := db.FlushStagedTestCaseResults(context.Background(), "run-dedup", "set-dedup"); err != nil {
		t.Fatalf("FlushStagedTestCaseResults: %v", err)
	}
	got, err := db.GetTestCaseResults(context.Background(), "run-dedup", "set-dedup")
	if err != nil {
		t.Fatalf("GetTestCaseResults: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("len(got) = %d, want 1", len(got))
	}
	h := got[0]
	if h.Req.Body != reqBody || h.Res.Body != resBody || h.Result.BodyResult[0].Expected != resBody || h.Result.BodyResult[0].Actual != resBody {
		t.Fatal("hydrated bodies mismatch")
	}
	if unsafe.StringData(h.Res.Body) != unsafe.StringData(h.Result.BodyResult[0].Expected) ||
		unsafe.StringData(h.Res.Body) != unsafe.StringData(h.Result.BodyResult[0].Actual) {
		t.Fatal("expected hydrated Res.Body, Expected, and Actual to share one Go string backing pointer")
	}
}

// TestInsertTestCaseResultOptInSpillAndEmptyBucket verifies that direct
// InsertTestCaseResult stays resident by default (preserving shared string
// pointers for wrappers that only expose the ReportDB interface), initiates a
// spill past the threshold once EnableResultSpill is called for the set, and
// that calling EnableResultSpill never creates an empty bucket when no rows
// are inserted.
func TestInsertTestCaseResultOptInSpillAndEmptyBucket(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	reportsDir := filepath.Join(t.TempDir(), "keploy", "reports")
	if err := os.MkdirAll(reportsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	db := New(zap.NewNop(), reportsDir)
	db.SpillThresholdBytes = 1024
	defer func() { _ = db.Close() }()

	reqBody := strings.Repeat("R", 4096)
	resBody := strings.Repeat("S", 4096)

	// Without opt-in, InsertTestCaseResult must not initiate a spill and must
	// preserve Go's original shared string backing pointers.
	for i := 0; i < 4; i++ {
		r := &models.TestResult{
			Kind:       models.HTTP,
			TestCaseID: fmt.Sprintf("test-%d", i+1),
			Status:     models.TestStatusPassed,
			Req:        models.HTTPReq{Body: reqBody},
			Res:        models.HTTPResp{Body: resBody},
		}
		if err := db.InsertTestCaseResult(context.Background(), "run-default", "set-default", r); err != nil {
			t.Fatalf("InsertTestCaseResult(%d): %v", i, err)
		}
	}
	if db.IsTestSetSpilled("run-default", "set-default") {
		t.Fatal("default InsertTestCaseResult without opt-in must not initiate a spill")
	}
	got, err := db.GetTestCaseResults(context.Background(), "run-default", "set-default")
	if err != nil {
		t.Fatalf("GetTestCaseResults: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("len(got) = %d, want 4", len(got))
	}
	if unsafe.StringData(got[0].Req.Body) != unsafe.StringData(reqBody) ||
		unsafe.StringData(got[0].Res.Body) != unsafe.StringData(resBody) {
		t.Fatal("non-spilled GetTestCaseResults must preserve original shared string backing pointers")
	}

	// Opting in before any row is inserted must NOT create an empty bucket:
	// GetTestCaseResults must still report "found no test results".
	db.EnableResultSpill("run-append-spill", "set-stream")
	if _, err := db.GetTestCaseResults(context.Background(), "run-append-spill", "set-stream"); err == nil || !strings.Contains(err.Error(), "found no test results") {
		t.Fatalf("GetTestCaseResults on opted-in empty set = %v, want found no test results", err)
	}

	for i := 0; i < 4; i++ {
		r := &models.TestResult{
			Kind:       models.HTTP,
			TestCaseID: fmt.Sprintf("test-%d", i+1),
			Status:     models.TestStatusPassed,
			Req:        models.HTTPReq{Body: reqBody},
			Res:        models.HTTPResp{Body: resBody},
		}
		if err := db.InsertTestCaseResult(context.Background(), "run-append-spill", "set-stream", r); err != nil {
			t.Fatalf("InsertTestCaseResult(%d): %v", i, err)
		}
	}
	if !db.IsTestSetSpilled("run-append-spill", "set-stream") {
		t.Fatal("opted-in InsertTestCaseResult past threshold must initiate a spill")
	}
	gotSpilled, err := db.GetTestCaseResults(context.Background(), "run-append-spill", "set-stream")
	if err != nil {
		t.Fatalf("GetTestCaseResults(spilled): %v", err)
	}
	if len(gotSpilled) != 4 || gotSpilled[3].Req.Body != reqBody || gotSpilled[3].Res.Body != resBody {
		t.Fatalf("hydrated append-spilled rows mismatch: len=%d", len(gotSpilled))
	}
}

// TestInsertTestCaseResultOntoAlreadySpilledBucket verifies that once
// StageJudgedTestCaseResult has opened a spill file for a set, a direct
// InsertTestCaseResult (e.g. an immediate IGNORED/no-answer row) offloads onto
// the same spill handle and preserves row order and hydrated bodies.
func TestInsertTestCaseResultOntoAlreadySpilledBucket(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	db := New(zap.NewNop(), filepath.Join(t.TempDir(), "keploy", "reports"))
	db.SpillThresholdBytes = 1024
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	const runID, setID = "run-append-spilled", "set-append-spilled"

	r1Body := "staged-1-" + strings.Repeat("a", 2048)
	r2Body := "staged-2-" + strings.Repeat("b", 2048)
	directBody := "direct-3-" + strings.Repeat("c", 2048)

	for _, tc := range []struct {
		id   string
		body string
	}{
		{"test-1", r1Body},
		{"test-2", r2Body},
	} {
		r := &models.TestResult{
			Kind:       models.HTTP,
			TestCaseID: tc.id,
			Status:     models.TestStatusPassed,
			Req:        models.HTTPReq{Body: tc.body},
			Res:        models.HTTPResp{Body: "resp-" + tc.id},
		}
		if err := db.StageJudgedTestCaseResult(ctx, runID, setID, r); err != nil {
			t.Fatalf("StageJudgedTestCaseResult(%s): %v", tc.id, err)
		}
	}
	if !db.IsTestSetSpilled(runID, setID) {
		t.Fatal("expected staged rows to spill before direct insert")
	}

	direct := &models.TestResult{
		Kind:       models.HTTP,
		TestCaseID: "test-3",
		Status:     models.TestStatusIgnored,
		Req:        models.HTTPReq{Body: directBody},
		Res:        models.HTTPResp{Body: "resp-test-3"},
	}
	if err := db.InsertTestCaseResult(ctx, runID, setID, direct); err != nil {
		t.Fatalf("InsertTestCaseResult(direct): %v", err)
	}
	if err := db.FlushStagedTestCaseResults(ctx, runID, setID); err != nil {
		t.Fatalf("FlushStagedTestCaseResults: %v", err)
	}

	got, err := db.GetTestCaseResults(ctx, runID, setID)
	if err != nil {
		t.Fatalf("GetTestCaseResults: %v", err)
	}
	wantIDs := []string{"test-3", "test-1", "test-2"}
	wantBodies := []string{directBody, r1Body, r2Body}
	if len(got) != len(wantIDs) {
		t.Fatalf("len(got) = %d, want %d", len(got), len(wantIDs))
	}
	for i := range wantIDs {
		if got[i].TestCaseID != wantIDs[i] {
			t.Fatalf("got[%d].TestCaseID = %q, want %q", i, got[i].TestCaseID, wantIDs[i])
		}
		if got[i].Req.Body != wantBodies[i] {
			t.Fatalf("got[%d].Req.Body mismatch (got len=%d want len=%d)", i, len(got[i].Req.Body), len(wantBodies[i]))
		}
		if got[i].Res.Body != "resp-"+wantIDs[i] {
			t.Fatalf("got[%d].Res.Body = %q, want %q", i, got[i].Res.Body, "resp-"+wantIDs[i])
		}
	}
}

// TestResultSpillBatchedInitialSpillRollbackMidBatch verifies that when the
// coalesced 256 KiB initial spill fails mid-way (after at least one batch has
// flushed to disk), already-flushed rows are rolled back from disk, unflushed
// rows keep their untouched in-memory bodies, the spill file is closed, and
// zero data is lost.
func TestResultSpillBatchedInitialSpillRollbackMidBatch(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	db := New(zap.NewNop(), filepath.Join(t.TempDir(), "keploy", "reports"))
	db.SpillThresholdBytes = 600 * 1024
	flushes := 0
	db.writeSpillHook = func(off int64, n int) error {
		flushes++
		if flushes >= 2 {
			return errors.New("no space left on device")
		}
		return nil
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	const runID, setID = "run-batch-rb", "set-batch-rb"
	const count = 42
	wantReq := make([]string, count)
	wantRes := make([]string, count)
	for i := 0; i < count; i++ {
		wantReq[i] = fmt.Sprintf("batch-req-%03d-%s", i, strings.Repeat("Q", 8000))
		wantRes[i] = fmt.Sprintf("batch-res-%03d-%s", i, strings.Repeat("A", 8000))
		r := &models.TestResult{
			Kind:       models.HTTP,
			TestCaseID: fmt.Sprintf("test-%03d", i),
			Status:     models.TestStatusPassed,
			Req:        models.HTTPReq{Body: wantReq[i]},
			Res:        models.HTTPResp{Body: wantRes[i]},
		}
		if err := db.StageJudgedTestCaseResult(ctx, runID, setID, r); err != nil {
			t.Fatalf("StageJudgedTestCaseResult(%d): %v", i, err)
		}
	}
	if err := db.FlushStagedTestCaseResults(ctx, runID, setID); err != nil {
		t.Fatalf("FlushStagedTestCaseResults: %v", err)
	}
	if flushes < 2 {
		t.Fatalf("expected at least 2 batched flush attempts (got %d)", flushes)
	}
	if db.IsTestSetSpilled(runID, setID) {
		t.Fatal("mid-batch rollback must close spill file and leave set unspilled")
	}
	got, err := db.GetTestCaseResults(ctx, runID, setID)
	if err != nil {
		t.Fatalf("GetTestCaseResults: %v", err)
	}
	if len(got) != count {
		t.Fatalf("len(got) = %d, want %d", len(got), count)
	}
	for i := 0; i < count; i++ {
		if got[i].Req.Body != wantReq[i] || got[i].Res.Body != wantRes[i] {
			t.Fatalf("row %d body mismatch after mid-batch rollback", i)
		}
	}
}

// TestResultSpillSeqReaderOversizedAndNonAliasedPublicReads exercises
// spillSeqReader across 512 KiB buffer refills, an oversized (>512 KiB)
// record, duplicate TestCaseIDs, both in-order and reordered lease streaming,
// and verifies RangeTestCaseResults yields owned non-aliased strings.
func TestResultSpillSeqReaderOversizedAndNonAliasedPublicReads(t *testing.T) {
	ctx := context.Background()
	t.Setenv("TMPDIR", t.TempDir())
	reportsDir := filepath.Join(t.TempDir(), "keploy", "reports")
	db := NewWithFormat(zap.NewNop(), reportsDir, yaml.FormatJSON)
	db.SpillThresholdBytes = 1024
	defer func() { _ = db.Close() }()

	const runID, setID = "run-seq", "set-seq"
	db.EnableResultSpill(runID, setID)

	rows := make([]models.TestResult, 0, 32)
	for i := 0; i < 32; i++ {
		pad := 20 * 1024
		if i == 15 {
			// Exceeds spillReadBufSize (512 KiB) to exercise overflow path.
			pad = 600 * 1024
		}
		req := fmt.Sprintf("seq-req-%02d-%s", i, strings.Repeat("R", pad))
		res := fmt.Sprintf("seq-res-%02d-%s", i, strings.Repeat("S", pad))
		id := fmt.Sprintf("test-%02d", i)
		if i == 20 {
			// Duplicate TestCaseID to verify fallback queue ordering.
			id = "test-19"
		}
		r := models.TestResult{
			Kind:       models.HTTP,
			TestCaseID: id,
			Status:     models.TestStatusPassed,
			Req:        models.HTTPReq{Body: req},
			Res:        models.HTTPResp{Body: res},
			Result: models.Result{
				StatusCode: models.IntResult{Normal: true, Expected: 200, Actual: 200},
				BodyResult: []models.BodyResult{{Normal: true, Type: models.Plain, Expected: res, Actual: res}},
			},
		}
		rows = append(rows, r)
		if err := db.InsertTestCaseResult(ctx, runID, setID, &r); err != nil {
			t.Fatalf("InsertTestCaseResult(%d): %v", i, err)
		}
	}
	if !db.IsTestSetSpilled(runID, setID) {
		t.Fatal("expected set to spill")
	}

	// RangeTestCaseResults must yield independent owned strings across buffer refills.
	var ranged []models.TestResult
	if err := db.RangeTestCaseResults(ctx, runID, setID, func(r *models.TestResult) error {
		ranged = append(ranged, *r)
		return nil
	}); err != nil {
		t.Fatalf("RangeTestCaseResults: %v", err)
	}
	if len(ranged) != len(rows) {
		t.Fatalf("ranged len = %d, want %d", len(ranged), len(rows))
	}
	for i := range rows {
		if ranged[i].Req.Body != rows[i].Req.Body || ranged[i].Res.Body != rows[i].Res.Body {
			t.Fatalf("ranged[%d] body corrupted or aliased across buffer refill", i)
		}
		if len(ranged[i].Result.BodyResult) != 1 || ranged[i].Result.BodyResult[0].Expected != rows[i].Res.Body {
			t.Fatalf("ranged[%d] BodyResult mismatch", i)
		}
	}

	// Lease-backed streaming InsertReport: in-order fast path AND reordered fallback path.
	shallow, attach, release, err := db.GetTestCaseResultsShallow(ctx, runID, setID)
	if err != nil {
		t.Fatalf("GetTestCaseResultsShallow: %v", err)
	}
	defer release()

	inOrderRep := &models.TestReport{
		Version: models.GetVersion(),
		Name:    "seq-inorder-report",
		Status:  string(models.TestSetStatusPassed),
		Success: len(shallow),
		Total:   len(shallow),
		TestSet: setID,
		Tests:   shallow,
	}
	if err := db.InsertReport(attach(ctx), runID, setID, inOrderRep); err != nil {
		t.Fatalf("InsertReport(in-order): %v", err)
	}
	gotInOrder, err := os.ReadFile(filepath.Join(reportsDir, runID, inOrderRep.Name+".json"))
	if err != nil {
		t.Fatalf("ReadFile(in-order): %v", err)
	}
	goldenInOrder := *inOrderRep
	goldenInOrder.Tests = rows
	if !bytes.Equal(gotInOrder, goldenByteExpected(t, yaml.FormatJSON, &goldenInOrder)) {
		t.Fatal("in-order lease-streamed JSON report differs from golden")
	}

	// Reorder rows (putting oversized row 15 first and keeping duplicate test-19 pair in order).
	reorderedShallow := make([]models.TestResult, 0, len(shallow))
	reorderedGolden := make([]models.TestResult, 0, len(rows))
	reorderedShallow = append(reorderedShallow, shallow[15], shallow[0])
	reorderedGolden = append(reorderedGolden, rows[15], rows[0])
	for i := 1; i < len(shallow); i++ {
		if i == 15 {
			continue
		}
		reorderedShallow = append(reorderedShallow, shallow[i])
		reorderedGolden = append(reorderedGolden, rows[i])
	}
	reorderedRep := &models.TestReport{
		Version: models.GetVersion(),
		Name:    "seq-reordered-report",
		Status:  string(models.TestSetStatusPassed),
		Success: len(reorderedShallow),
		Total:   len(reorderedShallow),
		TestSet: setID,
		Tests:   reorderedShallow,
	}
	if err := db.InsertReport(attach(ctx), runID, setID, reorderedRep); err != nil {
		t.Fatalf("InsertReport(reordered): %v", err)
	}
	gotReordered, err := os.ReadFile(filepath.Join(reportsDir, runID, reorderedRep.Name+".json"))
	if err != nil {
		t.Fatalf("ReadFile(reordered): %v", err)
	}
	goldenReordered := *reorderedRep
	goldenReordered.Tests = reorderedGolden
	if !bytes.Equal(gotReordered, goldenByteExpected(t, yaml.FormatJSON, &goldenReordered)) {
		t.Fatal("reordered lease-streamed JSON report differs from golden")
	}
}

func TestAppendIndentedJSONMatchesStdlibIndent(t *testing.T) {
	cases := []string{
		`{}`,
		`[]`,
		`{"emptyArr":[],"emptyObj":{},"nested":{"a":[1,2,true,false,null]}}`,
		`{"quote":"a\"b\\c\\\"d\\\\","braces":"{[ :, ]}","unicode":"\u003cscript\u003e","big":"` + strings.Repeat("x", 32768) + `"}`,
		`{"k": [ { } , [ ] , "end\\"]}`,
	}
	for i, tc := range cases {
		var want bytes.Buffer
		want.WriteString("    ")
		if err := json.Indent(&want, []byte(tc), "    ", "  "); err != nil {
			t.Fatalf("case %d json.Indent: %v", i, err)
		}
		got := appendIndentedJSON(nil, []byte(tc), "    ", "  ")
		if !bytes.Equal(got, want.Bytes()) {
			t.Fatalf("case %d mismatch:\ngot:\n%s\nwant:\n%s", i, string(got), want.String())
		}
	}
}

func TestSyncTestCaseVerdictsAndCallUnmatchedPreserveSpilledBodies(t *testing.T) {
	ctx := context.Background()
	reportsDir := t.TempDir()
	db := New(zap.NewNop(), reportsDir)
	db.SpillThresholdBytes = 1024
	defer func() { _ = db.Close() }()

	const runID, setID = "run-strict-sync", "set-overlap"
	db.EnableResultSpill(runID, setID)

	bigBodyA := strings.Repeat("A", 4096)
	bigBodyB := strings.Repeat("B", 4096)
	row1 := models.TestResult{
		Kind:       models.HTTP,
		Name:       setID,
		TestCaseID: "test-1",
		Status:     models.TestStatusPassed,
		Res:        models.HTTPResp{StatusCode: 200, Body: bigBodyA},
	}
	row2 := models.TestResult{
		Kind:       models.HTTP,
		Name:       setID,
		TestCaseID: "test-2",
		Status:     models.TestStatusPassed,
		Res:        models.HTTPResp{StatusCode: 200, Body: bigBodyB},
	}
	if err := db.InsertTestCaseResult(ctx, runID, setID, &row1); err != nil {
		t.Fatalf("InsertTestCaseResult(1): %v", err)
	}
	if err := db.InsertTestCaseResult(ctx, runID, setID, &row2); err != nil {
		t.Fatalf("InsertTestCaseResult(2): %v", err)
	}

	hasUnmatched, err := db.HasCallUnmatchedFailure(ctx, runID, setID)
	if err != nil || hasUnmatched {
		t.Fatalf("initial HasCallUnmatchedFailure = (%v, %v), want (false, nil)", hasUnmatched, err)
	}

	shallow, attach, release, err := db.GetTestCaseResultsShallow(ctx, runID, setID)
	if err != nil {
		t.Fatalf("GetTestCaseResultsShallow: %v", err)
	}
	defer release()
	if len(shallow) != 2 {
		t.Fatalf("shallow len = %d, want 2", len(shallow))
	}

	// Simulate post-loop verdict flip (overlap / unmatched call) on shallow rows.
	shallow[1].Status = models.TestStatusFailed
	shallow[1].FailureInfo.Category = []models.FailureCategory{models.CallUnmatched}
	db.SyncTestCaseVerdicts(runID, setID, shallow)

	failedIDs, passedIDs, err := db.GetTestCaseVerdictIDs(ctx, runID, setID)
	if err != nil {
		t.Fatalf("GetTestCaseVerdictIDs: %v", err)
	}
	if len(failedIDs) != 1 || failedIDs[0] != "test-2" || len(passedIDs) != 1 || passedIDs[0] != "test-1" {
		t.Fatalf("verdicts = failed %v passed %v, want [test-2] [test-1]", failedIDs, passedIDs)
	}
	hasUnmatched, err = db.HasCallUnmatchedFailure(ctx, runID, setID)
	if err != nil || !hasUnmatched {
		t.Fatalf("post-sync HasCallUnmatchedFailure = (%v, %v), want (true, nil)", hasUnmatched, err)
	}

	// Spilled bodies AND updated lightweight metadata (FailureInfo.Category)
	// must remain intact in GetTestCaseResults, RangeTestCaseResults, and
	// streamed InsertReport.
	full, err := db.GetTestCaseResults(ctx, runID, setID)
	if err != nil {
		t.Fatalf("GetTestCaseResults: %v", err)
	}
	if len(full) != 2 || full[0].Res.Body != bigBodyA || full[1].Res.Body != bigBodyB {
		t.Fatalf("spilled bodies lost after SyncTestCaseVerdicts")
	}
	if full[1].Status != models.TestStatusFailed || len(full[1].FailureInfo.Category) != 1 || full[1].FailureInfo.Category[0] != models.CallUnmatched {
		t.Fatalf("full[1] = (status=%v, cat=%v), want (FAILED, [CallUnmatched])", full[1].Status, full[1].FailureInfo.Category)
	}
	var rangedCallUnmatched bool
	if err := db.RangeTestCaseResults(ctx, runID, setID, func(r *models.TestResult) error {
		if r.TestCaseID == "test-2" && r.Status == models.TestStatusFailed && len(r.FailureInfo.Category) == 1 && r.FailureInfo.Category[0] == models.CallUnmatched {
			rangedCallUnmatched = true
		}
		return nil
	}); err != nil || !rangedCallUnmatched {
		t.Fatalf("RangeTestCaseResults callUnmatched=%v err=%v, want true nil", rangedCallUnmatched, err)
	}

	rep := &models.TestReport{
		Version: models.GetVersion(),
		Name:    setID + "-report",
		Status:  string(models.TestSetStatusFailed),
		Success: 1,
		Failure: 1,
		Total:   2,
		TestSet: setID,
		Tests:   shallow,
	}
	if err := db.InsertReport(attach(ctx), runID, setID, rep); err != nil {
		t.Fatalf("InsertReport: %v", err)
	}
	readBack, err := db.GetReport(ctx, runID, setID)
	if err != nil {
		t.Fatalf("GetReport: %v", err)
	}
	if len(readBack.Tests) != 2 || readBack.Tests[0].Res.Body != bigBodyA || readBack.Tests[1].Res.Body != bigBodyB {
		t.Fatalf("streamed report lost spilled bodies after SyncTestCaseVerdicts")
	}

	// Verify FlushStagedTestCaseResultsInOrder preserves runOrder and
	// callUnmatched on staged rows even when verdictsSynced is already true.
	const setOrd = "set-ordered-stage"
	db.EnableResultSpill(runID, setOrd)
	sB := models.TestResult{
		Kind:       models.HTTP,
		Name:       setOrd,
		TestCaseID: "test-b",
		Status:     models.TestStatusFailed,
		FailureInfo: models.FailureInfo{
			Category: []models.FailureCategory{models.CallUnmatched},
		},
		Res: models.HTTPResp{StatusCode: 500, Body: bigBodyB},
	}
	sA := models.TestResult{
		Kind:       models.HTTP,
		Name:       setOrd,
		TestCaseID: "test-a",
		Status:     models.TestStatusPassed,
		Res:        models.HTTPResp{StatusCode: 200, Body: bigBodyA},
	}
	if err := db.StageJudgedTestCaseResult(ctx, runID, setOrd, &sB); err != nil {
		t.Fatalf("StageJudged(b): %v", err)
	}
	if err := db.StageJudgedTestCaseResult(ctx, runID, setOrd, &sA); err != nil {
		t.Fatalf("StageJudged(a): %v", err)
	}
	db.SyncTestCaseVerdicts(runID, setOrd, nil)
	if err := db.FlushStagedTestCaseResultsInOrder(ctx, runID, setOrd, map[string]int{"test-a": 0, "test-b": 1}); err != nil {
		t.Fatalf("FlushStagedTestCaseResultsInOrder: %v", err)
	}
	ordRows, err := db.GetTestCaseResults(ctx, runID, setOrd)
	if err != nil {
		t.Fatalf("GetTestCaseResults(ordered): %v", err)
	}
	if len(ordRows) != 2 || ordRows[0].TestCaseID != "test-a" || ordRows[1].TestCaseID != "test-b" {
		t.Fatalf("ordered flush IDs = %v, want [test-a test-b]", ordRows)
	}
	hasUnmatched, err = db.HasCallUnmatchedFailure(ctx, runID, setOrd)
	if err != nil || !hasUnmatched {
		t.Fatalf("staged flush HasCallUnmatchedFailure = (%v, %v), want (true, nil)", hasUnmatched, err)
	}
}
