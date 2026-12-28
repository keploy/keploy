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
	"runtime/metrics"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	yamlLib "gopkg.in/yaml.v3"
)

func sanitizeReportForYAML(report models.TestReport) models.TestReport {
	sanitizeHeadForYAML(&report)
	copied := false
	for i := range report.Tests {
		answers, a := models.PersistedCalls(report.Tests[i].Answers)
		misses, m := models.PersistedCalls(report.Tests[i].FailureInfo.UnmatchedCalls)
		if !a && !m {
			continue
		}
		if !copied {
			report.Tests, copied = append([]models.TestResult(nil), report.Tests...), true
		}
		report.Tests[i].Answers, report.Tests[i].FailureInfo.UnmatchedCalls = answers, misses
	}
	return report
}

func goldenByteExpected(t *testing.T, format yaml.Format, rep *models.TestReport) []byte {
	t.Helper()
	sanitized := sanitizeReportForYAML(*rep)
	if format == yaml.FormatJSON {
		b, err := json.MarshalIndent(&sanitized, "", "  ")
		if err != nil {
			t.Fatalf("json.MarshalIndent: %v", err)
		}
		return b
	}
	b, err := yamlLib.Marshal(&sanitized)
	if err != nil {
		t.Fatalf("yaml.Marshal: %v", err)
	}
	if format == yaml.FormatYAML {
		b = append([]byte(utils.GetVersionAsComment()), b...)
	}
	return b
}

func makeLongJSON(i int) string {
	var b strings.Builder
	fmt.Fprintf(&b, `{"id":%d,"unicode":"café 日本語 🚀","items":[`, i)
	for k := 0; k < 25; k++ {
		if k > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"k":%d,"v":"val-%d-%d","p":%d.25}`, k, i, k, k%97)
	}
	b.WriteString(`]}`)
	return b.String()
}

func TestInsertReportByteIdenticalGoldens(t *testing.T) {
	longReq := makeLongJSON(1)
	longResp := makeLongJSON(2)
	blockWithEmptyLines := "first line\n\nsecond line after blank\n   \nthird line after spaces\n\n"
	leadingBreakBody := "\n<!doctype html>\n<html>\n\n<body>500</body>\n</html>\n"
	leadingSpaceBody := "  indented line\n\nnext line\n"
	leadingTabBody := "\t{\n\n\t\t\"a\": 1\n\t}\n"

	richTests := []models.TestResult{
		{
			Kind:       models.HTTP,
			Name:       "test-set-0",
			Status:     models.TestStatusPassed,
			TestCaseID: "test-1",
			TimeTaken:  "12ms",
			Req: models.HTTPReq{
				Method:     "POST",
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://127.0.0.1:8080/orders",
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       longReq,
			},
			Res: models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       longResp,
			},
			Result: models.Result{
				StatusCode: models.IntResult{Normal: true, Expected: 200, Actual: 200},
				BodyResult: []models.BodyResult{{
					Normal:   true,
					Type:     models.JSON,
					Expected: longResp,
					Actual:   longResp,
				}},
			},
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
			TestCaseID: "test-2",
			TimeTaken:  "45ms",
			Req: models.HTTPReq{
				Method: "GET",
				URL:    "http://127.0.0.1:8080/blocks",
				Body:   blockWithEmptyLines,
			},
			Res: models.HTTPResp{
				StatusCode: 500,
				Body:       leadingBreakBody,
			},
			Result: models.Result{
				StatusCode: models.IntResult{Normal: false, Expected: 200, Actual: 500},
				BodyResult: []models.BodyResult{
					{Normal: false, Type: models.Plain, Expected: leadingSpaceBody, Actual: leadingTabBody},
					{Normal: false, Type: models.Plain, Expected: blockWithEmptyLines, Actual: leadingBreakBody},
				},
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
	}

	cases := []struct {
		name string
		rep  func() *models.TestReport
	}{
		{
			name: "block_scalars_empty_lines_and_keys_after_tests",
			rep: func() *models.TestReport {
				return &models.TestReport{
					Version:       models.GetVersion(),
					Name:          "test-set-0-report",
					Status:        string(models.TestSetStatusFailed),
					FailureReason: "mismatch\r\nin\ttest-2\x00",
					Success:       1,
					Failure:       1,
					Ignored:       0,
					Total:         2,
					Tests:         append([]models.TestResult(nil), richTests...),
					TestSet:       "test-set-0",
					CreatedAt:     1700000000,
					TimeTaken:     "57ms",
					CmdUsed:       "go\trun\r\n./cmd/app",
					AppLogs:       "line1\n\nline2\r\n\tindented\x07\n",
					CaptureWarnings: []string{
						"udp dns cap hit",
					},
					RealListed:  []string{"api.stripe.com:443"},
					RealFailure: "never answered",
					UnclaimedCalls: []models.UnmatchedCall{{
						Protocol:      "HTTP",
						Destination:   "metrics:9090",
						ActualSummary: "POST /flush",
						Source:        &models.Origin{Comm: "app", Exe: "./app", PID: 77},
					}},
					SetAnswers: []models.UnmatchedCall{{
						Protocol:      "HTTP",
						Destination:   "auth:8080",
						ActualSummary: "GET /jwks",
						Source:        &models.Origin{Comm: "app", Exe: "./app", PID: 88},
					}},
				}
			},
		},
		{
			name: "zero_tests_nil_slice",
			rep: func() *models.TestReport {
				return &models.TestReport{
					Version:   models.GetVersion(),
					Name:      "test-set-empty-report",
					Status:    string(models.TestSetStatusPassed),
					Total:     0,
					Tests:     nil,
					TestSet:   "test-set-empty",
					CreatedAt: 1700000001,
					TimeTaken: "1ms",
					AppLogs:   "boot ok\n\nready\n",
				}
			},
		},
		{
			name: "zero_tests_empty_nonnil_slice",
			rep: func() *models.TestReport {
				return &models.TestReport{
					Version:   models.GetVersion(),
					Name:      "test-set-empty2-report",
					Status:    string(models.TestSetStatusPassed),
					Total:     0,
					Tests:     []models.TestResult{},
					TestSet:   "test-set-empty2",
					CreatedAt: 1700000002,
					TimeTaken: "1ms",
				}
			},
		},
	}

	formats := []struct {
		name string
		fmt  yaml.Format
	}{
		{name: "yaml", fmt: yaml.FormatYAML},
		{name: "yaml_default_empty_format", fmt: ""},
		{name: "json", fmt: yaml.FormatJSON},
	}

	for _, tc := range cases {
		for _, f := range formats {
			t.Run(tc.name+"/"+f.name, func(t *testing.T) {
				rep := tc.rep()
				var streamed bytes.Buffer
				if err := writeReportStream(context.Background(), &streamed, f.fmt, rep); err != nil {
					t.Fatalf("writeReportStream: %v", err)
				}
				want := goldenByteExpected(t, f.fmt, rep)
				if !bytes.Equal(streamed.Bytes(), want) {
					t.Fatalf("streamed bytes differ from golden (got %d bytes, want %d bytes)\n--- got ---\n%s\n--- want ---\n%s",
						streamed.Len(), len(want), streamed.String(), string(want))
				}

				// Also verify full InsertReport -> disk file matches golden
				// (using the CreatedAt that InsertReport stamped onto rep) and
				// round-trips cleanly through GetReport.
				dir := filepath.Join(t.TempDir(), "keploy", "reports")
				db := NewWithFormat(zap.NewNop(), dir, f.fmt)
				repDisk := tc.rep()
				if err := db.InsertReport(context.Background(), "test-run-0", repDisk.TestSet, repDisk); err != nil {
					t.Fatalf("InsertReport: %v", err)
				}
				ext := f.fmt.FileExtension()
				diskPath := filepath.Join(dir, "test-run-0", repDisk.Name+"."+ext)
				diskBytes, err := os.ReadFile(diskPath)
				if err != nil {
					t.Fatalf("ReadFile(%s): %v", diskPath, err)
				}
				wantDisk := goldenByteExpected(t, f.fmt, repDisk)
				if !bytes.Equal(diskBytes, wantDisk) {
					t.Fatalf("on-disk InsertReport bytes differ from golden (got %d bytes, want %d bytes)", len(diskBytes), len(wantDisk))
				}
				got, err := db.GetReport(context.Background(), "test-run-0", repDisk.TestSet)
				if err != nil {
					t.Fatalf("GetReport: %v", err)
				}
				if got.TestSet != repDisk.TestSet || len(got.Tests) != len(repDisk.Tests) {
					t.Fatalf("round-trip mismatch: got TestSet=%q len(Tests)=%d, want %q %d",
						got.TestSet, len(got.Tests), repDisk.TestSet, len(repDisk.Tests))
				}
			})
		}
	}
}

func buildSyntheticReport(n int, bodyBytes int) *models.TestReport {
	reqBody := strings.Repeat("a", bodyBytes)
	expBody := strings.Repeat("b", bodyBytes)
	actBody := strings.Repeat("c", bodyBytes)
	hdr := map[string]string{"Content-Type": "application/json"}
	tests := make([]models.TestResult, n)
	for i := range tests {
		tests[i] = models.TestResult{
			Kind:       models.HTTP,
			Name:       "test-set-0",
			Status:     models.TestStatusPassed,
			TestCaseID: fmt.Sprintf("test-%d", i+1),
			TimeTaken:  "2ms",
			Req: models.HTTPReq{
				Method:     "POST",
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://127.0.0.1:8080/items",
				Header:     hdr,
				Body:       reqBody,
			},
			Res: models.HTTPResp{
				StatusCode: 200,
				Header:     hdr,
				Body:       actBody,
			},
			Result: models.Result{
				StatusCode: models.IntResult{Normal: true, Expected: 200, Actual: 200},
				BodyResult: []models.BodyResult{{
					Normal:   true,
					Type:     models.JSON,
					Expected: expBody,
					Actual:   actBody,
				}},
			},
		}
	}
	return &models.TestReport{
		Version:   models.GetVersion(),
		Name:      "test-set-0-report",
		Status:    string(models.TestSetStatusPassed),
		Success:   n,
		Total:     n,
		Tests:     tests,
		TestSet:   "test-set-0",
		TimeTaken: "1s",
	}
}

// gcSamplingWriter discards written bytes while forcing exact STW GC samples
// at fixed byte intervals so mid-stream live heap is measured without
// concurrent mark-black floating-garbage noise from the caller's test slice.
type gcSamplingWriter struct {
	written      int64
	sampleEvery  int64
	nextSampleAt int64
	peakLive     uint64
}

func (w *gcSamplingWriter) Write(p []byte) (int, error) {
	w.written += int64(len(p))
	if w.sampleEvery > 0 && w.written >= w.nextSampleAt {
		w.nextSampleAt = w.written + w.sampleEvery
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		if ms.HeapAlloc > w.peakLive {
			w.peakLive = ms.HeapAlloc
		}
	}
	return len(p), nil
}

// TestInsertReportLiveHeapBoundedAcrossScales verifies that streaming
// InsertReport adds at most one item + 1 MiB of live heap at 100, 1000 and
// 10000 tests for both YAML and JSON formats, and that on-disk InsertReport
// retains no extra live heap across scales.
func TestInsertReportLiveHeapBoundedAcrossScales(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping scale memory test in -short mode")
	}

	const bodyBytes = 4096 // ~16 KiB serialized per item
	const oneItemBytes = 64 << 10
	const boundBytes = oneItemBytes + (1 << 20) // 1 item + 1 MiB

	for _, format := range []yaml.Format{yaml.FormatYAML, yaml.FormatJSON} {
		t.Run(string(format), func(t *testing.T) {
			for _, n := range []int{100, 1000, 10000} {
				rep := buildSyntheticReport(n, bodyBytes)

				// 1. Exact mid-stream live heap of writeReportStream (zero
				// concurrent mark-phase floating garbage).
				runtime.GC()
				runtime.GC()
				var baseMS runtime.MemStats
				runtime.ReadMemStats(&baseMS)

				sampleEvery := int64(n) * 4096 // ~4 samples across the stream
				if sampleEvery < 64<<10 {
					sampleEvery = 64 << 10
				}
				sw := &gcSamplingWriter{
					sampleEvery:  sampleEvery,
					nextSampleAt: sampleEvery,
					peakLive:     baseMS.HeapAlloc,
				}
				if err := writeReportStream(context.Background(), sw, format, rep); err != nil {
					t.Fatalf("writeReportStream(format=%s, n=%d): %v", format, n, err)
				}
				runtime.KeepAlive(rep)

				var streamAdded int64
				if sw.peakLive > baseMS.HeapAlloc {
					streamAdded = int64(sw.peakLive - baseMS.HeapAlloc)
				}
				t.Logf("stream format=%s n=%d written=%.1f MiB base_live=%.2f MiB peak_live=%.2f MiB added=%.2f MiB (bound=%.2f MiB)",
					format, n,
					float64(sw.written)/(1<<20),
					float64(baseMS.HeapAlloc)/(1<<20),
					float64(sw.peakLive)/(1<<20),
					float64(streamAdded)/(1<<20),
					float64(boundBytes)/(1<<20))
				if streamAdded > boundBytes {
					t.Errorf("writeReportStream(format=%s, n=%d) added %.2f MiB live heap, exceeds %.2f MiB (1 item + 1 MiB)",
						format, n, float64(streamAdded)/(1<<20), float64(boundBytes)/(1<<20))
				}

				// 2. Full on-disk InsertReport stays bounded across 100/1000/10000
				// (vs >330 MiB on base) and writes the exact streamed byte count.
				dir := filepath.Join(t.TempDir(), "keploy", "reports")
				db := NewWithFormat(zap.NewNop(), dir, format)

				runtime.GC()
				runtime.GC()
				sample := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
				metrics.Read(sample)
				baseLive := sample[0].Value.Uint64()

				var peakLive atomic.Uint64
				peakLive.Store(baseLive)
				stop := make(chan struct{})
				done := make(chan struct{})
				go func() {
					defer close(done)
					s := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
					tick := time.NewTicker(2 * time.Millisecond)
					defer tick.Stop()
					for {
						select {
						case <-stop:
							return
						case <-tick.C:
							metrics.Read(s)
							live := s[0].Value.Uint64()
							for {
								cur := peakLive.Load()
								if live <= cur || peakLive.CompareAndSwap(cur, live) {
									break
								}
							}
						}
					}
				}()

				err := db.InsertReport(context.Background(), "test-run-0", "test-set-0", rep)
				close(stop)
				<-done
				if err != nil {
					t.Fatalf("InsertReport(format=%s, n=%d): %v", format, n, err)
				}
				runtime.KeepAlive(rep)

				fi, err := os.Stat(filepath.Join(dir, "test-run-0", rep.Name+"."+format.FileExtension()))
				if err != nil {
					t.Fatalf("Stat written report: %v", err)
				}
				if fi.Size() < sw.written-32 || fi.Size() > sw.written+32 {
					t.Errorf("on-disk report size = %d, expected ~%d", fi.Size(), sw.written)
				}

				var diskAdded int64
				if p := peakLive.Load(); p > baseLive {
					diskAdded = int64(p - baseLive)
				}
				t.Logf("disk format=%s n=%d file=%.1f MiB base_live=%.2f MiB peak_gc_live=%.2f MiB added=%.2f MiB",
					format, n,
					float64(fi.Size())/(1<<20),
					float64(baseLive)/(1<<20),
					float64(peakLive.Load())/(1<<20),
					float64(diskAdded)/(1<<20))
				// Concurrent GC mark-black floating garbage during a 20 MiB scan
				// is a few MiB (vs >330 MiB on whole-report marshal).
				const maxConcurrentGCOverhead = 8 << 20
				if diskAdded > maxConcurrentGCOverhead {
					t.Errorf("InsertReport(format=%s, n=%d) peak GC live delta %.2f MiB exceeds %.2f MiB",
						format, n, float64(diskAdded)/(1<<20), float64(maxConcurrentGCOverhead)/(1<<20))
				}
			}
		})
	}
}

type cancelAfterNBytesWriter struct {
	limit  int
	n      int
	cancel context.CancelFunc
}

func (w *cancelAfterNBytesWriter) Write(p []byte) (int, error) {
	w.n += len(p)
	if w.n >= w.limit && w.cancel != nil {
		w.cancel()
		w.cancel = nil
	}
	return len(p), nil
}

func TestWriteReportStreamHonorsContextCancellation(t *testing.T) {
	rep := buildSyntheticReport(200, 512)
	for _, format := range []yaml.Format{yaml.FormatYAML, yaml.FormatJSON} {
		t.Run(string(format), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cw := &cancelAfterNBytesWriter{limit: 4096, cancel: cancel}
			err := writeReportStream(ctx, cw, format, rep)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("writeReportStream(format=%s) err = %v, want context.Canceled", format, err)
			}
		})
	}
}
