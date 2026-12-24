package reportdb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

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
				Timestamp:  ts,
			},
			Res: models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       longResp,
				Timestamp:  ts.Add(12 * time.Millisecond),
			},
			Noise: models.Noise{},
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
			spilledDB.SpillThresholdBytes = 2048
			defer func() { _ = spilledDB.Close() }()

			for i := range rows {
				r := rows[i]
				if err := spilledDB.InsertTestCaseResult(ctx, "test-run-0", "test-set-0", &r); err != nil {
					t.Fatalf("InsertTestCaseResult(%d): %v", i, err)
				}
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
				if err := db.InsertTestCaseResult(ctx, "run-1", "set-0", r); err != nil {
					t.Fatalf("InsertTestCaseResult(%d): %v", i, err)
				}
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

// TestResultSpillTempFileCleanupAndFallback verifies unlinked temp-file
// behavior on Unix, zero leftover files on Clear/Close, and graceful in-memory
// fallback when TMPDIR is unavailable.
func TestResultSpillTempFileCleanupAndFallback(t *testing.T) {
	ctx := context.Background()

	t.Run("unlinked_on_unix_and_cleaned_on_close", func(t *testing.T) {
		tmpDir := t.TempDir()
		t.Setenv("TMPDIR", tmpDir)

		db := New(zap.NewNop(), filepath.Join(t.TempDir(), "keploy", "reports"))
		db.SpillThresholdBytes = 1024

		body := strings.Repeat("x", 4096)
		for i := 0; i < 4; i++ {
			if err := db.InsertTestCaseResult(ctx, "run-1", "set-0", &models.TestResult{
				Kind:       models.HTTP,
				Status:     models.TestStatusPassed,
				TestCaseID: fmt.Sprintf("test-%d", i),
				Req:        models.HTTPReq{Method: "GET", URL: "http://localhost/", Body: body},
			}); err != nil {
				t.Fatalf("InsertTestCaseResult: %v", err)
			}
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
		t.Setenv("TMPDIR", missingDir)

		db := New(zap.NewNop(), filepath.Join(t.TempDir(), "keploy", "reports"))
		db.SpillThresholdBytes = 1024
		defer func() { _ = db.Close() }()

		body := strings.Repeat("y", 2048)
		for i := 0; i < 5; i++ {
			if err := db.InsertTestCaseResult(ctx, "run-1", "set-0", &models.TestResult{
				Kind:       models.HTTP,
				Status:     models.TestStatusPassed,
				TestCaseID: fmt.Sprintf("test-%d", i),
				Req:        models.HTTPReq{Method: "GET", URL: "http://localhost/", Body: body},
			}); err != nil {
				t.Fatalf("InsertTestCaseResult: %v", err)
			}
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
		if err := db.InsertTestCaseResult(ctx, "test-run-big", "test-set-big", r); err != nil {
			t.Fatalf("InsertTestCaseResult(%d): %v", i, err)
		}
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
