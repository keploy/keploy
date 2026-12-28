package reportdb

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/safeyaml"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/platform/yaml/reportdb/internal/yamlstream"
	"go.keploy.io/server/v3/pkg/testutil/heapbound"
	"go.uber.org/zap"
	yamlLib "gopkg.in/yaml.v3"
)

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func decodeFullReferenceYAML(t *testing.T, data []byte) (*models.TestReport, error) {
	t.Helper()
	var doc models.TestReport
	dec := yamlLib.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	return &doc, nil
}

func decodeFullReferenceJSON(t *testing.T, data []byte) (*models.TestReport, error) {
	t.Helper()
	var doc models.TestReport
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	return &doc, nil
}

func TestStreamReadYAMLParity(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name string
		body string
	}{
		{
			name: "standard_multi_test",
			body: strings.Join([]string{
				"version: api.keploy.io/v1beta1",
				"name: test-set-0-report",
				"status: FAILED",
				"success: 1",
				"failure: 1",
				"total: 2",
				"time_taken: 1.5s",
				"tests:",
				"  - kind: Http",
				"    name: test-set-0",
				"    status: PASSED",
				"    test_case_id: test-1",
				"    req:",
				"      method: GET",
				"      url: http://localhost:8080/a",
				"      header:",
				"        Accept: application/json",
				"    resp:",
				"      status_code: 200",
				"      body: '{\"ok\":true}'",
				"  - kind: Http",
				"    name: test-set-0",
				"    status: FAILED",
				"    test_case_id: test-2",
				"    req:",
				"      method: POST",
				"      url: http://localhost:8080/b",
				"      body: \"line1\\nline2\"",
				"    resp:",
				"      status_code: 500",
				"      body: \"err\"",
				"test_set: test-set-0",
				"failure_reason: one failed",
				"app_logs: \"boot ok\\nrequest failed\"",
			}, "\n") + "\n",
		},
		{
			name: "empty_flow_tests_preserves_non_nil_slice",
			body: "version: api.keploy.io/v1beta1\nname: empty-report\nstatus: PASSED\ntests: []\ntest_set: test-set-0\n",
		},
		{
			name: "null_tests",
			body: "version: api.keploy.io/v1beta1\nname: null-report\nstatus: PASSED\ntests: null\ntest_set: test-set-0\n",
		},
		{
			name: "omitted_tests",
			body: "version: api.keploy.io/v1beta1\nname: no-tests\nstatus: PASSED\ntotal: 0\ntest_set: test-set-0\n",
		},
		{
			name: "root_null",
			body: "null\n",
		},
		{
			name: "unicode_line_separators_and_phantom_quotes",
			body: "version: api.keploy.io/v1beta1\n" +
				"name: \"yes\"\n" +
				"status: PASSED\n" +
				"tests:\n" +
				"  - kind: Http\n" +
				"    name: \"123\"\n" +
				"    status: PASSED\n" +
				"    test_case_id: test-ls\n" +
				"    resp:\n" +
				"      status_code: 200\n" +
				"      body: \"alpha\u2028beta\u2029gamma\u0085delta\"\n" +
				"      header:\n" +
				"        X-Bool: \"true\"\n" +
				"        X-Null: \"null\"\n" +
				"        X-Bang: ! \"!\"\n" +
				"test_set: \"no\"\n",
		},
		{
			name: "binary_tag_and_merge_and_explicit_keys",
			body: "version: api.keploy.io/v1beta1\n" +
				"name: exotic-report\n" +
				"status: PASSED\n" +
				"tests:\n" +
				"  - kind: Http\n" +
				"    name: test-set-0\n" +
				"    status: PASSED\n" +
				"    test_case_id: test-bin\n" +
				"    resp:\n" +
				"      status_code: 200\n" +
				"      body: !!binary |\n" +
				"        aGVsbG8gd29ybGQ=\n" +
				"      header:\n" +
				"        ? X-Explicit\n" +
				"        : val-1\n" +
				"? test_set\n" +
				": test-set-exotic\n" +
				"failure_reason: none\n",
		},
		{
			name: "flow_sequence_tests_with_tail_fields",
			body: "version: api.keploy.io/v1beta1\n" +
				"name: flow-report\n" +
				"status: FAILED\n" +
				"tests: [{kind: Http, name: test-set-0, status: PASSED, test_case_id: test-f1, resp: {status_code: 200, body: \"hi\"}}, {kind: Http, name: test-set-0, status: FAILED, test_case_id: test-f2, resp: {status_code: 500, body: \"boom\"}}]\n" +
				"test_set: test-set-flow\n" +
				"failure_reason: flow failed\n",
		},
		{
			name: "anchored_and_tagged_tests_with_tail_fields",
			body: "version: api.keploy.io/v1beta1\n" +
				"name: tagged-report\n" +
				"status: PASSED\n" +
				"tests: &all_tests !!seq\n" +
				"  - kind: Http\n" +
				"    name: test-set-0\n" +
				"    status: PASSED\n" +
				"    test_case_id: test-t1\n" +
				"    resp:\n" +
				"      status_code: 200\n" +
				"      body: \"ok\"\n" +
				"test_set: test-set-tagged\n" +
				"app_logs: \"tail logs\"\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ref, refErr := decodeFullReferenceYAML(t, []byte(tc.body))
			if refErr != nil {
				t.Fatalf("reference yaml.v3 decode failed: %v", refErr)
			}

			dir := writeReport(t, "test-run-0", "test-set-0", tc.body)
			rdb := New(zap.NewNop(), dir)

			got, err := rdb.GetReport(ctx, "test-run-0", "test-set-0")
			if err != nil {
				t.Fatalf("GetReport failed: %v", err)
			}
			if !reflect.DeepEqual(got, ref) {
				t.Fatalf("GetReport mismatch:\ngot:  %+v\nwant: %+v", got, ref)
			}

			// Verify StreamReport emits the exact sequence of tests and head.
			wantHead := *ref
			wantHead.Tests = nil
			var streamed []models.TestResult
			sHead, err := rdb.StreamReport(ctx, "test-run-0", "test-set-0", func(tr *models.TestResult) error {
				streamed = append(streamed, *tr)
				return nil
			})
			if err != nil {
				t.Fatalf("StreamReport failed: %v", err)
			}
			if !reflect.DeepEqual(sHead, &wantHead) {
				t.Fatalf("StreamReport head mismatch:\ngot:  %+v\nwant: %+v", sHead, &wantHead)
			}
			if len(streamed) != len(ref.Tests) {
				t.Fatalf("StreamReport emitted %d tests, want %d", len(streamed), len(ref.Tests))
			}
			for i := range streamed {
				if !reflect.DeepEqual(streamed[i], ref.Tests[i]) {
					t.Fatalf("StreamReport test[%d] mismatch:\ngot:  %+v\nwant: %+v", i, streamed[i], ref.Tests[i])
				}
			}
		})
	}
}

func TestStreamReadJSONParity(t *testing.T) {
	ctx := context.Background()

	// Check that JSON parity fixtures also use canonical json:"testCaseID".
	cases := []struct {
		name string
		body string
	}{
		{
			name: "tests_middle_key",
			body: `{
  "version": "api.keploy.io/v1beta1",
  "name": "test-set-0-report",
  "status": "FAILED",
  "success": 1,
  "failure": 1,
  "total": 2,
  "tests": [
    {"kind": "Http", "name": "test-set-0", "status": "PASSED", "testCaseID": "test-1", "resp": {"status_code": 200, "body": "a"}},
    {"kind": "Http", "name": "test-set-0", "status": "FAILED", "testCaseID": "test-2", "resp": {"status_code": 500, "body": "b"}}
  ],
  "testSet": "test-set-0",
  "failureReason": "test-2 failed"
}`,
		},
		{
			name: "tests_last_key",
			body: `{
  "version": "api.keploy.io/v1beta1",
  "name": "last-key-report",
  "status": "PASSED",
  "testSet": "test-set-last",
  "tests": [
    {"kind": "Http", "name": "test-set-last", "status": "PASSED", "testCaseID": "test-1", "resp": {"status_code": 200, "body": "{\"nested\":[1,2,{\"s\":\"}\"}]}"}}
  ]
}`,
		},
		{
			name: "empty_tests_array",
			body: `{"version":"api.keploy.io/v1beta1","name":"empty","status":"PASSED","tests":[],"testSet":"ts-0"}`,
		},
		{
			name: "null_tests",
			body: `{"version":"api.keploy.io/v1beta1","name":"null","status":"PASSED","tests":null,"testSet":"ts-0"}`,
		},
		{
			name: "root_null",
			body: `null`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ref, refErr := decodeFullReferenceJSON(t, []byte(tc.body))
			if refErr != nil {
				t.Fatalf("reference json.Unmarshal failed: %v", refErr)
			}

			dir := t.TempDir()
			runDir := filepath.Join(dir, "test-run-0")
			if err := os.MkdirAll(runDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(runDir, "test-set-0-report.json"), []byte(tc.body), 0o644); err != nil {
				t.Fatal(err)
			}

			rdb := NewWithFormat(zap.NewNop(), dir, yaml.FormatJSON)

			got, err := rdb.GetReport(ctx, "test-run-0", "test-set-0")
			if err != nil {
				t.Fatalf("GetReport JSON failed: %v", err)
			}
			if !reflect.DeepEqual(got, ref) {
				t.Fatalf("GetReport JSON mismatch:\ngot:  %+v\nwant: %+v", got, ref)
			}

			var streamed []models.TestResult
			head, err := rdb.StreamReport(ctx, "test-run-0", "test-set-0", func(tr *models.TestResult) error {
				streamed = append(streamed, *tr)
				return nil
			})
			if err != nil {
				t.Fatalf("StreamReport JSON failed: %v", err)
			}
			wantHead := *ref
			wantHead.Tests = nil
			if !reflect.DeepEqual(head, &wantHead) {
				t.Fatalf("StreamReport JSON head mismatch:\ngot:  %+v\nwant: %+v", head, &wantHead)
			}
			if len(streamed) != len(ref.Tests) {
				t.Fatalf("StreamReport JSON emitted %d tests, want %d", len(streamed), len(ref.Tests))
			}
		})
	}
}

func TestStreamReadYAMLRejectsDuplicateKeys(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "duplicate_status",
			body: "version: api.keploy.io/v1beta1\nstatus: FAILED\nstatus: PASSED\ntests:\n  - test_case_id: test-1\n    status: PASSED\n",
		},
		{
			name: "duplicate_tests_sequence",
			body: "version: api.keploy.io/v1beta1\nstatus: PASSED\ntests:\n  - test_case_id: test-1\n    status: PASSED\ntests:\n  - test_case_id: test-2\n    status: PASSED\n",
		},
		{
			name: "duplicate_tests_null_then_sequence",
			body: "version: api.keploy.io/v1beta1\nstatus: PASSED\ntests: null\ntests:\n  - test_case_id: test-1\n    status: PASSED\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeReport(t, "test-run-0", "test-set-0", tc.body)
			rdb := New(zap.NewNop(), dir)
			if _, err := rdb.GetReport(context.Background(), "test-run-0", "test-set-0"); err == nil {
				t.Fatalf("GetReport accepted duplicate YAML keys (%s), want error matching yaml.v3", tc.name)
			}
			if _, err := rdb.StreamReport(context.Background(), "test-run-0", "test-set-0", nil); err == nil {
				t.Fatalf("StreamReport accepted duplicate YAML keys (%s), want error matching yaml.v3", tc.name)
			}
		})
	}
}

func TestStreamReportCallbackErrorPreserved(t *testing.T) {
	sentinel := errors.New("custom callback error")
	yamlBody := "version: api.keploy.io/v1beta1\nstatus: PASSED\ntests:\n  - test_case_id: test-1\n    status: PASSED\n"
	dir := writeReport(t, "test-run-0", "test-set-0", yamlBody)
	rdb := New(zap.NewNop(), dir)
	_, err := rdb.StreamReport(context.Background(), "test-run-0", "test-set-0", func(*models.TestResult) error {
		return sentinel
	})
	if !errors.Is(err, sentinel) || err != sentinel {
		t.Fatalf("YAML StreamReport callback err = %v, want exact sentinel", err)
	}
}

func TestBoundedFallbackDoesNotDuplicateAlreadyEmittedTests(t *testing.T) {
	ctx := context.Background()
	bigBody := strings.Repeat("b", 4096)

	t.Run("yaml_small_oversized_small", func(t *testing.T) {
		body := strings.Join([]string{
			"version: api.keploy.io/v1beta1",
			"name: fallback-multi",
			"status: PASSED",
			"tests:",
			"  - test_case_id: test-1",
			"    status: PASSED",
			"  - test_case_id: test-2",
			"    status: PASSED",
			"    resp:",
			"      status_code: 200",
			"      body: " + bigBody,
			"  - test_case_id: test-3",
			"    status: PASSED",
			"test_set: test-set-fb",
		}, "\n") + "\n"
		dir := writeReport(t, "test-run-0", "test-set-0", body)
		rdb := New(zap.NewNop(), dir)
		rdb.MaxItemBytes = 2048

		var seen []string
		head, err := rdb.StreamReport(ctx, "test-run-0", "test-set-0", func(tc *models.TestResult) error {
			seen = append(seen, tc.TestCaseID)
			return nil
		})
		if err != nil {
			t.Fatalf("StreamReport YAML fallback: %v", err)
		}
		if head.TestSet != "test-set-fb" {
			t.Fatalf("head.TestSet = %q, want test-set-fb", head.TestSet)
		}
		want := []string{"test-1", "test-2", "test-3"}
		if !reflect.DeepEqual(seen, want) {
			t.Fatalf("StreamReport YAML fallback emitted %v, want %v (no duplicates)", seen, want)
		}

		rep, err := rdb.GetReport(ctx, "test-run-0", "test-set-0")
		if err != nil {
			t.Fatalf("GetReport YAML fallback: %v", err)
		}
		if len(rep.Tests) != 3 {
			t.Fatalf("GetReport YAML fallback got %d tests, want 3", len(rep.Tests))
		}
	})

	t.Run("yaml_small_tests_then_oversized_tail_app_logs", func(t *testing.T) {
		body := strings.Join([]string{
			"version: api.keploy.io/v1beta1",
			"name: fallback-tail",
			"status: PASSED",
			"tests:",
			"  - test_case_id: test-1",
			"    status: PASSED",
			"  - test_case_id: test-2",
			"    status: PASSED",
			"test_set: test-set-tail",
			"app_logs: " + bigBody,
		}, "\n") + "\n"
		dir := writeReport(t, "test-run-0", "test-set-0", body)
		rdb := New(zap.NewNop(), dir)
		rdb.MaxItemBytes = 2048

		var seen []string
		head, err := rdb.StreamReport(ctx, "test-run-0", "test-set-0", func(tc *models.TestResult) error {
			seen = append(seen, tc.TestCaseID)
			return nil
		})
		if err != nil {
			t.Fatalf("StreamReport YAML oversized tail: %v", err)
		}
		want := []string{"test-1", "test-2"}
		if !reflect.DeepEqual(seen, want) || len(head.AppLogs) != len(bigBody) {
			t.Fatalf("StreamReport YAML oversized tail emitted %v (appLogs=%d), want %v", seen, len(head.AppLogs), want)
		}

		// StreamReport(nil) should also succeed via bounded fallback on <=512 MiB
		// files with an oversized head field.
		hOnly, err := rdb.StreamReport(ctx, "test-run-0", "test-set-0", nil)
		if err != nil {
			t.Fatalf("StreamReport(nil) YAML oversized tail: %v", err)
		}
		if hOnly.TestSet != "test-set-tail" || len(hOnly.AppLogs) != len(bigBody) || hOnly.Tests != nil {
			t.Fatalf("StreamReport(nil) YAML oversized tail got %+v", hOnly)
		}
	})

	t.Run("json_small_oversized_small", func(t *testing.T) {
		body := fmt.Sprintf(`{"version":"api.keploy.io/v1beta1","name":"fb-json","status":"PASSED","tests":[{"testCaseID":"test-1","status":"PASSED"},{"testCaseID":"test-2","status":"PASSED","resp":{"status_code":200,"body":"%s"}},{"testCaseID":"test-3","status":"PASSED"}],"testSet":"test-set-jfb"}`, bigBody)
		dir := t.TempDir()
		runDir := filepath.Join(dir, "test-run-0")
		if err := os.MkdirAll(runDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(runDir, "test-set-0-report.json"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		rdb := NewWithFormat(zap.NewNop(), dir, yaml.FormatJSON)
		rdb.MaxItemBytes = 2048

		var seen []string
		head, err := rdb.StreamReport(ctx, "test-run-0", "test-set-0", func(tc *models.TestResult) error {
			seen = append(seen, tc.TestCaseID)
			return nil
		})
		if err != nil {
			t.Fatalf("StreamReport JSON fallback: %v", err)
		}
		want := []string{"test-1", "test-2", "test-3"}
		if !reflect.DeepEqual(seen, want) || head.TestSet != "test-set-jfb" {
			t.Fatalf("StreamReport JSON fallback emitted %v (testSet=%q), want %v", seen, head.TestSet, want)
		}
	})
}

func TestStreamReadEmptyYAMLReturnsEOFDecodeError(t *testing.T) {
	dir := writeReport(t, "test-run-0", "test-set-0", "")
	rdb := New(zap.NewNop(), dir)
	if _, err := rdb.GetReport(context.Background(), "test-run-0", "test-set-0"); !errors.Is(err, io.EOF) {
		t.Fatalf("GetReport on empty YAML = %v, want wrapped io.EOF", err)
	}
}

func TestStreamReportStopIteration(t *testing.T) {
	body := strings.Join([]string{
		"version: api.keploy.io/v1beta1",
		"name: stop-report",
		"status: PASSED",
		"tests:",
		"  - test_case_id: test-1",
		"    status: PASSED",
		"  - test_case_id: test-2",
		"    status: PASSED",
		"  - test_case_id: test-3",
		"    status: PASSED",
		"test_set: test-set-0",
	}, "\n") + "\n"

	dir := writeReport(t, "test-run-0", "test-set-0", body)
	rdb := New(zap.NewNop(), dir)

	var seen []string
	_, err := rdb.StreamReport(context.Background(), "test-run-0", "test-set-0", func(tc *models.TestResult) error {
		seen = append(seen, tc.TestCaseID)
		if len(seen) == 2 {
			return ErrStopIteration
		}
		return nil
	})
	if err != nil {
		t.Fatalf("StreamReport with ErrStopIteration returned error: %v", err)
	}
	if len(seen) != 2 || seen[0] != "test-1" || seen[1] != "test-2" {
		t.Fatalf("StreamReport saw %v, want [test-1 test-2]", seen)
	}
}

func TestStreamReadItemCapAndFallback(t *testing.T) {
	ctx := context.Background()

	// Build a YAML item made of many small fields (each < 30 bytes) whose
	// cumulative size exceeds maxItem = 2048 bytes. This verifies the
	// cumulative item byte counter rather than only the single-scalar cap.
	var sb strings.Builder
	sb.WriteString("version: api.keploy.io/v1beta1\nname: cap-report\nstatus: PASSED\ntests:\n")
	sb.WriteString("  - kind: Http\n    name: test-set-0\n    status: PASSED\n    test_case_id: test-many\n    resp:\n      status_code: 200\n      header:\n")
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&sb, "        X-H-%03d: val-%03d-abcdefghij\n", i, i)
	}
	sb.WriteString("test_set: test-set-cap\n")
	yamlPayload := sb.String()

	// Direct streamYAMLReport with small maxItem=4096 must return ErrItemTooLarge.
	if _, _, err := streamYAMLReport(ctx, strings.NewReader(yamlPayload), 4096, func(*models.TestResult) error { return nil }); !errors.Is(err, ErrItemTooLarge) {
		t.Fatalf("streamYAMLReport(maxItem=4096) = %v, want ErrItemTooLarge", err)
	}

	// Same check for JSON: cumulative item cap triggers ErrItemTooLarge.
	var jsb strings.Builder
	jsb.WriteString(`{"version":"api.keploy.io/v1beta1","status":"PASSED","tests":[{"test_case_id":"test-many","status":"PASSED","resp":{"status_code":200,"header":{`)
	for i := 0; i < 200; i++ {
		if i > 0 {
			jsb.WriteByte(',')
		}
		fmt.Fprintf(&jsb, `"X-H-%03d":"val-%03d-abcdefghij"`, i, i)
	}
	jsb.WriteString(`}}}],"testSet":"test-set-jcap"}`)
	jsonPayload := jsb.String()

	if _, _, err := streamJSONReport(ctx, strings.NewReader(jsonPayload), 4096, func(*models.TestResult) error { return nil }); !errors.Is(err, ErrItemTooLarge) {
		t.Fatalf("streamJSONReport(maxItem=4096) = %v, want ErrItemTooLarge", err)
	}

	// JSON head total cap: many small head fields exceeding maxItem must fail.
	var hsb strings.Builder
	hsb.WriteString(`{"status":"PASSED"`)
	for i := 0; i < 300; i++ {
		fmt.Fprintf(&hsb, `,"extra_%03d":"value-%03d-abcdefghij"`, i, i)
	}
	hsb.WriteString(`,"tests":[]}`)
	if _, _, err := streamJSONReport(ctx, strings.NewReader(hsb.String()), 4096, func(*models.TestResult) error { return nil }); !errors.Is(err, ErrItemTooLarge) {
		t.Fatalf("streamJSONReport(oversized total head) = %v, want ErrItemTooLarge", err)
	}

	// Bounded fallback: on disk, when a file <= 512 MiB has a single item past
	// maxItem, streamReportWithLimit falls back cleanly and succeeds.
	dir := writeReport(t, "test-run-0", "test-set-0", yamlPayload)
	rdb := New(zap.NewNop(), dir)
	var count int
	fbHead, _, err := rdb.streamReportWithLimit(ctx, "test-run-0", "test-set-0", 0, 4096, func(*models.TestResult) error {
		count++
		return nil
	})
	if err != nil {
		t.Fatalf("streamReportWithLimit fallback failed: %v", err)
	}
	if count != 1 || fbHead.TestSet != "test-set-cap" {
		t.Fatalf("streamReportWithLimit fallback got count=%d head=%+v", count, fbHead)
	}
}

func TestEffectiveMaxItemBytesConfigAndEnvOverride(t *testing.T) {
	rdb := New(zap.NewNop(), t.TempDir())
	t.Setenv(EnvReportMaxItemBytes, "")
	if got := rdb.effectiveMaxItemBytes(); got != DefaultMaxItemBytes {
		t.Fatalf("default effectiveMaxItemBytes() = %d, want %d", got, DefaultMaxItemBytes)
	}

	rdb.MaxItemBytes = 4 << 20
	if got := rdb.effectiveMaxItemBytes(); got != 4<<20 {
		t.Fatalf("config effectiveMaxItemBytes() = %d, want %d", got, 4<<20)
	}

	t.Setenv(EnvReportMaxItemBytes, "8388608")
	if got := rdb.effectiveMaxItemBytes(); got != 8<<20 {
		t.Fatalf("env effectiveMaxItemBytes() = %d, want %d", got, 8<<20)
	}

	// Invalid/non-positive env values fall back cleanly to config/default.
	t.Setenv(EnvReportMaxItemBytes, "not-a-number")
	if got := rdb.effectiveMaxItemBytes(); got != 4<<20 {
		t.Fatalf("invalid env effectiveMaxItemBytes() = %d, want config %d", got, 4<<20)
	}
	t.Setenv(EnvReportMaxItemBytes, "-5")
	if got := rdb.effectiveMaxItemBytes(); got != 4<<20 {
		t.Fatalf("negative env effectiveMaxItemBytes() = %d, want config %d", got, 4<<20)
	}
}

func TestStreamReadSecurityContracts(t *testing.T) {
	ctx := context.Background()

	t.Run("size_changed_growth_and_truncation", func(t *testing.T) {
		// Truncation: expectedSize larger than stream.
		gShort := &fileGuardReader{
			ctx:          ctx,
			r:            strings.NewReader("status: PASSED\n"),
			expectedSize: 100,
		}
		if _, _, err := streamYAMLReport(ctx, bufio.NewReader(gShort), DefaultMaxItemBytes, func(*models.TestResult) error { return nil }); !errors.Is(err, safeyaml.ErrSizeChanged) {
			t.Fatalf("truncated stream = %v, want safeyaml.ErrSizeChanged", err)
		}

		// Growth: expectedSize smaller than stream.
		gGrow := &fileGuardReader{
			ctx:          ctx,
			r:            strings.NewReader("status: PASSED\ntest_set: test-set-0\n"),
			expectedSize: 5,
		}
		if _, _, err := streamYAMLReport(ctx, bufio.NewReader(gGrow), DefaultMaxItemBytes, func(*models.TestResult) error { return nil }); !errors.Is(err, safeyaml.ErrSizeChanged) {
			t.Fatalf("grown stream = %v, want safeyaml.ErrSizeChanged", err)
		}
	})

	t.Run("context_canceled", func(t *testing.T) {
		dir := writeReport(t, "test-run-0", "test-set-0", "status: PASSED\ntests:\n  - test_case_id: t1\n")
		rdb := New(zap.NewNop(), dir)
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := rdb.StreamReport(cctx, "test-run-0", "test-set-0", nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("StreamReport canceled = %v, want context.Canceled", err)
		}
	})

	if runtime.GOOS != "windows" {
		t.Run("fifo_and_symlink_escape_refused_by_stream", func(t *testing.T) {
			dir := t.TempDir()
			runDir := filepath.Join(dir, "test-run-0")
			if err := os.MkdirAll(runDir, 0o755); err != nil {
				t.Fatal(err)
			}
			fifoPath := filepath.Join(runDir, "fifo-set-report.yaml")
			mkfifo(t, fifoPath)

			rdb := New(zap.NewNop(), dir)
			if _, err := rdb.StreamReport(ctx, "test-run-0", "fifo-set", func(*models.TestResult) error { return nil }); !errors.Is(err, safeyaml.ErrNotRegular) {
				t.Fatalf("StreamReport(fifo) = %v, want ErrNotRegular", err)
			}

			outFile := filepath.Join(t.TempDir(), "outside.yaml")
			if err := os.WriteFile(outFile, []byte("status: PASSED\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			linkPath := filepath.Join(runDir, "link-set-report.yaml")
			if err := os.Symlink(outFile, linkPath); err != nil {
				t.Skipf("symlink unavailable: %v", err)
			}
			if _, err := rdb.StreamReport(ctx, "test-run-0", "link-set", func(*models.TestResult) error { return nil }); err == nil || !strings.Contains(err.Error(), "only inside") {
				t.Fatalf("StreamReport(symlink out) = %v, want outside-recording refusal", err)
			}
		})
	}
}

// TestStreamReportPast512MiBConstantHeap proves that reports larger than the
// historical 512 MiB cap are read cleanly in both YAML and JSON formats with
// flat O(1) live heap via StreamReport.
func TestStreamReportPast512MiBConstantHeap(t *testing.T) {
	if raceEnabled {
		t.Skip("too slow under the race runtime, and it races nothing")
	}

	const (
		bodyBytes = 256 << 10 // 256 KiB per field -> ~768 KiB per test (res + expected + actual)
		numTests  = 720       // ~553 MiB on disk (> 512 MiB)
	)
	body := strings.Repeat("k", bodyBytes)

	writeLargeYAML := func(t *testing.T, path string) int64 {
		t.Helper()
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		bw := bufio.NewWriterSize(f, 256<<10)
		_, _ = io.WriteString(bw, "version: api.keploy.io/v1beta1\nname: test-set-0-report\nstatus: PASSED\n")
		_, _ = fmt.Fprintf(bw, "success: %d\nfailure: 0\ntotal: %d\ntests:\n", numTests, numTests)
		for i := 0; i < numTests; i++ {
			_, _ = fmt.Fprintf(bw, "  - kind: Http\n    name: test-set-0\n    status: PASSED\n    test_case_id: test-%d\n", i)
			_, _ = io.WriteString(bw, "    resp:\n      status_code: 200\n      body: ")
			_, _ = io.WriteString(bw, body)
			_, _ = io.WriteString(bw, "\n    result:\n      body_result:\n        - normal: true\n          type: PLAIN\n          expected: ")
			_, _ = io.WriteString(bw, body)
			_, _ = io.WriteString(bw, "\n          actual: ")
			_, _ = io.WriteString(bw, body)
			_, _ = io.WriteString(bw, "\n")
		}
		_, _ = io.WriteString(bw, "test_set: test-set-big\n")
		if err := bw.Flush(); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if st.Size() <= 512<<20 {
			t.Fatalf("YAML report size = %d bytes, want > 512 MiB", st.Size())
		}
		return st.Size()
	}

	writeLargeJSON := func(t *testing.T, path string) int64 {
		t.Helper()
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		bw := bufio.NewWriterSize(f, 256<<10)
		_, _ = fmt.Fprintf(bw, `{"version":"api.keploy.io/v1beta1","name":"test-set-0-report","status":"PASSED","success":%d,"failure":0,"total":%d,"tests":[`, numTests, numTests)
		for i := 0; i < numTests; i++ {
			if i > 0 {
				_ = bw.WriteByte(',')
			}
			_, _ = fmt.Fprintf(bw, `{"kind":"Http","name":"test-set-0","status":"PASSED","testCaseID":"test-%d","resp":{"status_code":200,"body":"`, i)
			_, _ = io.WriteString(bw, body)
			_, _ = io.WriteString(bw, `"},"result":{"body_result":[{"normal":true,"type":"PLAIN","expected":"`)
			_, _ = io.WriteString(bw, body)
			_, _ = io.WriteString(bw, `","actual":"`)
			_, _ = io.WriteString(bw, body)
			_, _ = io.WriteString(bw, `"}]}}`)
		}
		_, _ = io.WriteString(bw, `],"testSet":"test-set-big-json"}`)
		if err := bw.Flush(); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if st.Size() <= 512<<20 {
			t.Fatalf("JSON report size = %d bytes, want > 512 MiB", st.Size())
		}
		return st.Size()
	}

	ctx := context.Background()

	t.Run("yaml_past_512MiB", func(t *testing.T) {
		dir := t.TempDir()
		runDir := filepath.Join(dir, "test-run-0")
		if err := os.MkdirAll(runDir, 0o755); err != nil {
			t.Fatal(err)
		}
		sz := writeLargeYAML(t, filepath.Join(runDir, "test-set-0-report.yaml"))
		rdb := New(zap.NewNop(), dir)

		streamTracker := heapbound.NewTracker()
		var seen int
		sHead, err := rdb.StreamReport(ctx, "test-run-0", "test-set-0", func(tc *models.TestResult) error {
			if tc.TestCaseID != fmt.Sprintf("test-%d", seen) || len(tc.Res.Body) != bodyBytes {
				return fmt.Errorf("unexpected test[%d]: id=%q bodyLen=%d", seen, tc.TestCaseID, len(tc.Res.Body))
			}
			seen++
			if seen%180 == 0 {
				streamTracker.Record()
			}
			return nil
		})
		if err != nil {
			t.Fatalf("StreamReport(%d bytes): %v", sz, err)
		}
		streamTracker.Record()
		if seen != numTests || sHead.TestSet != "test-set-big" || sHead.Tests != nil {
			t.Fatalf("StreamReport got seen=%d head=%+v", seen, sHead)
		}
		streamTracker.AssertPeak(t, "StreamReport YAML >512 MiB", 48<<20)
	})

	t.Run("json_past_512MiB", func(t *testing.T) {
		dir := t.TempDir()
		runDir := filepath.Join(dir, "test-run-0")
		if err := os.MkdirAll(runDir, 0o755); err != nil {
			t.Fatal(err)
		}
		sz := writeLargeJSON(t, filepath.Join(runDir, "test-set-0-report.json"))
		rdb := NewWithFormat(zap.NewNop(), dir, yaml.FormatJSON)

		streamTracker := heapbound.NewTracker()
		var seen int
		sHead, err := rdb.StreamReport(ctx, "test-run-0", "test-set-0", func(tc *models.TestResult) error {
			if tc.TestCaseID != fmt.Sprintf("test-%d", seen) || len(tc.Res.Body) != bodyBytes {
				return fmt.Errorf("unexpected JSON test[%d]: id=%q bodyLen=%d", seen, tc.TestCaseID, len(tc.Res.Body))
			}
			seen++
			if seen%180 == 0 {
				streamTracker.Record()
			}
			return nil
		})
		if err != nil {
			t.Fatalf("StreamReport JSON(%d bytes): %v", sz, err)
		}
		streamTracker.Record()
		if seen != numTests || sHead.TestSet != "test-set-big-json" || sHead.Tests != nil {
			t.Fatalf("StreamReport JSON got seen=%d head=%+v", seen, sHead)
		}
		streamTracker.AssertPeak(t, "StreamReport JSON >512 MiB", 48<<20)
	})
}

// TestGetReportReadsPast512MiB verifies GetReport itself (not only
// StreamReport) no longer refuses regular report files past
// 512 MiB. Comment padding keeps the test fast and low-memory while exceeding
// 512 MiB on disk.
func TestGetReportReadsPast512MiB(t *testing.T) {
	if raceEnabled {
		t.Skip("too slow under the race runtime, and it races nothing")
	}
	dir := t.TempDir()
	runDir := filepath.Join(dir, "test-run-0")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	reportPath := filepath.Join(runDir, "test-set-0-report.yaml")
	f, err := os.Create(reportPath)
	if err != nil {
		t.Fatal(err)
	}
	bw := bufio.NewWriterSize(f, 256<<10)
	commentLine := "# " + strings.Repeat("p", 1021) + "\n" // 1024 bytes per line
	const targetBytes = (513 << 20)
	for written := 0; written < targetBytes; written += len(commentLine) {
		if _, werr := io.WriteString(bw, commentLine); werr != nil {
			_ = f.Close()
			t.Fatal(werr)
		}
	}
	if _, err := io.WriteString(bw, "version: api.keploy.io/v1beta1\nname: big-pad-report\nstatus: PASSED\nsuccess: 1\ntotal: 1\ntests:\n  - test_case_id: test-1\n    status: PASSED\ntest_set: test-set-0\n"); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := bw.Flush(); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(reportPath)
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() <= 512<<20 {
		t.Fatalf("report size = %d, want > 512 MiB", st.Size())
	}

	rdb := New(zap.NewNop(), dir)
	got, err := rdb.GetReport(context.Background(), "test-run-0", "test-set-0")
	if err != nil {
		t.Fatalf("GetReport(%d bytes): %v", st.Size(), err)
	}
	if got.Status != "PASSED" || len(got.Tests) != 1 || got.Tests[0].TestCaseID != "test-1" || got.TestSet != "test-set-0" {
		t.Fatalf("GetReport(>512 MiB) unexpected result: %+v", got)
	}
}

func TestAdversarial58CasesParity(t *testing.T) {
	ctx := context.Background()
	const itemYAML = "    - kind: Http\n      name: s\n      status: PASSED\n      test_case_id: test-1\n"
	buildLOL := func(levels int) string {
		var b strings.Builder
		b.WriteString("lol0: &a0 \"lol\"\n")
		for i := 1; i <= levels; i++ {
			fmt.Fprintf(&b, "lol%d: &a%d [", i, i)
			for j := 0; j < 10; j++ {
				if j > 0 {
					b.WriteByte(',')
				}
				fmt.Fprintf(&b, "*a%d", i-1)
			}
			b.WriteString("]\n")
		}
		return b.String()
	}

	cases := []struct{ name, ext, body string }{
		// Aliases, merge keys, and alias bombs
		{"b1-alias-head-scalar", "yaml", "status: &s PASSED\nfailure_reason: *s\ntests:\n" + itemYAML + "test_set: set-0\n"},
		{"b2-alias-within-one-item", "yaml", "status: PASSED\ntests:\n    - test_case_id: &id t1\n      name: *id\n      status: PASSED\n"},
		{"b3-merge-key-within-one-item", "yaml", "tests:\n    - test_case_id: t1\n      zz: &m {status: PASSED, name: n}\n      <<: *m\n"},
		{"b4-merge-key-across-items", "yaml", "status: PASSED\ntests:\n    - &base {kind: Http, status: PASSED, test_case_id: t1}\n    - <<: *base\n      test_case_id: t2\n"},
		{"b5-root-merge-key", "yaml", "zz: &b {status: PASSED, name: x}\n<<: *b\ntests:\n" + itemYAML},
		{"b6-head-anchor-used-in-item", "yaml", "status: &s PASSED\ntests:\n    - test_case_id: t1\n      status: *s\n"},
		{"b7-item-anchor-used-in-later-item", "yaml", "tests:\n    - test_case_id: &a t1\n      status: PASSED\n    - test_case_id: t2\n      name: *a\n"},
		{"b8-item-anchor-used-in-tail-head", "yaml", "tests:\n    - test_case_id: &a t1\n      status: PASSED\ntest_set: *a\n"},
		{"b9-tests-value-is-alias", "yaml", "zz: &t\n    - test_case_id: t1\n      status: PASSED\ntests: *t\n"},
		{"b10-alias-item", "yaml", "zz: &it {test_case_id: t1, status: PASSED}\ntests:\n    - *it\n    - *it\n"},
		{"b11-alias-key", "yaml", "zz: &k tests\n*k :\n" + itemYAML},
		{"b12-root-merge-of-tests", "yaml", "zz: &t {tests: [{test_case_id: t1, status: PASSED}]}\n<<: *t\n"},
		{"b13-lol9-unknown-head-key", "yaml", buildLOL(9) + "status: PASSED\ntests:\n" + itemYAML},
		{"b14-lol9-into-head-field", "yaml", buildLOL(9) + "capture_warnings: *a9\ntests:\n" + itemYAML},
		{"b15-lol9-into-item-field", "yaml", buildLOL(9) + "tests:\n    - test_case_id: t1\n      req: {header: {x: y}, body: b}\n      zz: *a9\n"},
		{"b16-lol6-defined-in-item-used-in-item", "yaml", "tests:\n    - test_case_id: t1\n" + strings.ReplaceAll(buildLOL(6), "lol", "      lol") + "      name: x\n      noise: {zz: *a6}\n"},
		{"b17-unknown-alias-head", "yaml", "status: *nope\ntests:\n" + itemYAML},
		{"b18-unknown-alias-item", "yaml", "tests:\n    - test_case_id: t1\n      name: *nope\n"},
		// Tags, nulls, binary keys, duplicate keys, flow/block styles
		{"c1-null-seq-item-dash", "yaml", "tests:\n    - test_case_id: a\n      status: PASSED\n    -\n"},
		{"c2-null-seq-item-tilde", "yaml", "tests:\n    - ~\n    - test_case_id: a\n      status: PASSED\n    - null\n"},
		{"c3-bang-tag-plain-int-head", "yaml", "status: PASSED\nsuccess: ! 5\ntests:\n" + itemYAML},
		{"c4-bang-tag-plain-null-list", "yaml", "real_listed: [!, ! null, ! x]\ntests:\n" + itemYAML},
		{"c5-bang-tag-in-item", "yaml", "tests:\n    - test_case_id: t1\n      status: PASSED\n      resp: {status_code: ! 200}\n"},
		{"c6-bang-tag-quoted", "yaml", "status: ! \"PASSED\"\ntests:\n" + itemYAML},
		{"c7-binary-key-tests", "yaml", "!!binary dGVzdHM=:\n    - test_case_id: t1\n      status: PASSED\n"},
		{"c8-yaml-dup-tests", "yaml", "tests:\n    - test_case_id: t1\ntests:\n    - test_case_id: t2\n"},
		{"c9-yaml-dup-tests-null-first", "yaml", "tests: null\ntests:\n    - test_case_id: t2\n"},
		{"c10-yaml-dup-tests-quoted", "yaml", "tests:\n    - test_case_id: t1\n\"tests\":\n    - test_case_id: t2\n"},
		{"c11-json-dup-tests", "json", `{"status":"PASSED","tests":[{"testCaseID":"t1"}],"tests":[{"testCaseID":"t2"}]}`},
		{"c12-json-tests-then-null", "json", `{"tests":[{"testCaseID":"t1"}],"tests":null}`},
		{"c13-json-tests-case-variant", "json", `{"tests":[{"testCaseID":"t1"}],"Tests":[{"testCaseID":"t2"}]}`},
		{"c14-json-head-case-variant-order", "json", `{"status":"A","Status":"B","tests":[]}`},
		{"c15-json-null-item", "json", `{"tests":[null,{"testCaseID":"t1"}]}`},
		{"c16-root-tagged-str-null", "yaml", "!!str null\n"},
		{"c17-multidoc-malformed-tail", "yaml", "status: PASSED\ntests:\n" + itemYAML + "---\n@bad\n"},
		{"c18-docend-malformed-tail", "yaml", "status: PASSED\ntests:\n" + itemYAML + "...\n@bad\n"},
		{"c19-multidoc-valid-tail", "yaml", "status: PASSED\ntests:\n" + itemYAML + "---\nstatus: FAILED\n"},
		{"c20-tests-custom-tag", "yaml", "tests: !foo\n" + itemYAML},
		{"c21-tests-quoted-key", "yaml", "\"tests\":\n" + itemYAML},
		{"c22-tests-str-tag-key", "yaml", "!!str tests:\n" + itemYAML},
		{"c23-flow-root", "yaml", "{status: PASSED, tests: [{test_case_id: t1}, {test_case_id: t2}], test_set: s}\n"},
		{"c24-root-anchor", "yaml", "&r\nstatus: PASSED\ntests:\n" + itemYAML},
		{"c25-null-tagged-item", "yaml", "tests:\n    - !!null\n    - test_case_id: a\n"},
		{"c26-tests-tagged-null", "yaml", "tests: !!null\nstatus: PASSED\n"},
		{"c27-item-tag-map", "yaml", "tests:\n    - !!map {test_case_id: a}\n    - !foo {test_case_id: b}\n"},
		{"c28-json-trailing-garbage", "json", `{"tests":[]} x`},
		{"c29-json-dup-tests-skip-shape", "json", `{"tests":[{"testCaseID":"t1"}],"status":"S","tests":[{"testCaseID":"t2"}],"name":"n"}`},
		// Head-only rejection parity
		{"d1-scalar-item", "yaml", "status: PASSED\ntests:\n    - just-a-string\n"},
		{"d2-bad-started", "yaml", "status: PASSED\ntests:\n    - test_case_id: t1\n      started: notanumber\n"},
		{"d3-dup-item-key", "yaml", "status: PASSED\ntests:\n    - test_case_id: t1\n      test_case_id: t2\n"},
		{"d4-unknown-alias-in-item", "yaml", "status: PASSED\ntests:\n    - test_case_id: *nope\n"},
		{"d5-json-unquoted-value", "json", `{"status":"PASSED","tests":[{"kind": Http}]}`},
		{"d6-json-missing-colon", "json", `{"status":"PASSED","tests":[{"kind" "Http"}]}`},
		{"d7-json-array-item", "json", `{"status":"PASSED","tests":[[1,2]]}`},
		{"d8-json-bad-literal", "json", `{"status":"PASSED","tests":[tru]}`},
		{"d9-json-bad-number", "json", `{"status":"PASSED","tests":[{"started":"x"}]}`},
		{"d10-yaml-seq-item", "yaml", "status: PASSED\ntests:\n    - [a, b]\n"},
		{"d11-item-wrong-type-status-map", "yaml", "status: PASSED\ntests:\n    - status: {a: b}\n"},
		// Additional merge/escape/long-scalar parity cases
		{"y3-root-merge-seq-second-has-tests", "yaml", "a: &a {x: 1}\nb: &b {tests: [{test_case_id: t1}]}\n<<: [*a, *b]\n"},
		{"j1-escaped-tests-dup", "json", `{"tests":[{"testCaseID":"t1"}],"t\u0065sts":[{"testCaseID":"t2"}]}`},
		{"j3-head-key-escapes", "json", `{"a\"b":1,"\u0000":2,"\u2028":3,"st\u0061tus":"E","tests":[]}`},
		{"j13-prescan-escaped-quote-key", "json", `{"a\"tests":1,"tests":[{"testCaseID":"t1"}],"status":"S"}`},
		{"long-scalar-distinct-keys-over-256", "yaml", "status: PASSED\ntests:\n    - test_case_id: t1\n      " + strings.Repeat("k", 260) + "a: 1\n      " + strings.Repeat("k", 260) + "b: 2\n"},
		{"long-scalar-space-padded-key", "yaml", "status: PASSED\ntests:\n    - test_case_id: t1\n      status" + strings.Repeat(" ", 300) + "x: 1\n"},
		{"long-scalar-invalid-int-after-spaces", "yaml", "status: PASSED\ntests:\n    - test_case_id: t1\n      started: 12" + strings.Repeat(" ", 300) + "x\n"},
		{"long-scalar-valid-int-sci", "yaml", "status: PASSED\ntests:\n    - test_case_id: t1\n      started: 1" + strings.Repeat("0", 300) + "e-300\n"},
		// Head anchor shadowing & >4096 item-anchor cap overflow
		{"s1-head-anchor-shadowed-by-item-used-in-later-item", "yaml", "name: &s headname\nstatus: PASSED\ntests:\n    - test_case_id: t1\n      name: &s itemname\n    - test_case_id: t2\n      name: *s\n"},
		{"s2-head-anchor-shadowed-by-item-used-in-tail-head", "yaml", "status: &s PASSED\ntests:\n    - test_case_id: t1\n      status: &s FAILED\nfailure_reason: *s\n"},
		{"s3-head-anchor-shadowed-flow-tests", "yaml", "name: &s headname\ntests: [{test_case_id: t1, name: &s itemname}, {test_case_id: t2, name: *s}]\n"},
		{"s4-head-anchor-shadowed-same-item-ok", "yaml", "name: &s headname\ntests:\n    - test_case_id: t1\n      name: &s itemname\n      test_case_path: *s\n"},
		{"s5-tail-redefines-then-uses-ok", "yaml", "tests:\n    - test_case_id: &s t1\nname: &s tailname\nfailure_reason: *s\n"},
		{"s6-item-anchor-cap-4096-then-alias", "yaml", buildManyItemAnchorsYAML(4100, false)},
		{"s7-cap-then-head-shadow", "yaml", buildManyItemAnchorsYAML(4100, true)},
		{"s8-tests-seq-anchor-shadow", "yaml", "name: &t headname\ntests: &t\n    - test_case_id: t1\nfailure_reason: *t\n"},
		{"s9-tests-seq-anchor-alias-unknown-field", "yaml", "tests: &t\n    - test_case_id: t1\nzz_unknown: *t\n"},
		{"n1-null-tests-anchored-then-alias", "yaml", "tests: &n ~\nname: *n\n"},
		{"n2-empty-tests-anchored-then-alias", "yaml", "tests: &n\nname: *n\n"},
		{"n3-null-tests-tagged-anchored", "yaml", "tests: &n !!null\nfailure_reason: *n\n"},
		{"n4-null-head-anchored-alias-item", "yaml", "name: &n ~\ntests:\n    - test_case_id: t1\n      name: *n\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			reportsDir := filepath.Join(root, "reports")
			runDir := filepath.Join(reportsDir, "run-0")
			if err := os.MkdirAll(runDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(runDir, "set-0-report."+tc.ext), []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}

			var want models.TestReport
			var wantErr error
			if tc.ext == "json" {
				wantErr = json.Unmarshal([]byte(tc.body), &want)
			} else {
				wantErr = yamlLib.NewDecoder(strings.NewReader(tc.body)).Decode(&want)
			}

			rdb := New(zap.NewNop(), reportsDir)
			gotFull, errFull := rdb.GetReport(ctx, "run-0", "set-0")
			var gotStreamTests []models.TestResult
			gotStreamHead, errStream := rdb.StreamReport(ctx, "run-0", "set-0", func(tr *models.TestResult) error {
				gotStreamTests = append(gotStreamTests, *tr)
				return nil
			})

			if wantErr != nil {
				if errFull == nil {
					t.Fatalf("GetReport accepted invalid %s (reference err: %v)", tc.name, wantErr)
				}
				if errStream == nil {
					t.Fatalf("StreamReport accepted invalid %s (reference err: %v)", tc.name, wantErr)
				}
				return
			}
			if errFull != nil {
				t.Fatalf("GetReport rejected valid %s: %v", tc.name, errFull)
			}
			if errStream != nil {
				t.Fatalf("StreamReport rejected valid %s: %v", tc.name, errStream)
			}
			if !reflect.DeepEqual(&want, gotFull) {
				t.Fatalf("GetReport mismatch on %s:\nwant=%#v\ngot =%#v", tc.name, &want, gotFull)
			}
			wantStream := want
			if len(wantStream.Tests) == 0 {
				wantStream.Tests = nil
			}
			gotStreamHead.Tests = gotStreamTests
			if !reflect.DeepEqual(&wantStream, gotStreamHead) {
				t.Fatalf("StreamReport mismatch on %s:\nwant=%#v\ngot =%#v", tc.name, &wantStream, gotStreamHead)
			}
			// Direct no-fallback stream must never silently misread (must either match exactly or return an error).
			if tc.ext == "yaml" {
				var noFBTests []models.TestResult
				noFBHead, _, errNoFB := streamYAMLReport(ctx, strings.NewReader(tc.body), DefaultMaxItemBytes, func(tr *models.TestResult) error {
					noFBTests = append(noFBTests, *tr)
					return nil
				})
				if errNoFB == nil {
					noFBHead.Tests = noFBTests
					if !reflect.DeepEqual(&wantStream, noFBHead) {
						t.Fatalf("no-fallback streamYAMLReport silently misread %s:\nwant=%#v\ngot =%#v", tc.name, &wantStream, noFBHead)
					}
				}
			}
		})
	}
}

func buildManyItemAnchorsYAML(n int, withHeadShadow bool) string {
	var sb strings.Builder
	if withHeadShadow {
		sb.WriteString("name: &x headname\n")
	}
	sb.WriteString("status: PASSED\ntests:\n")
	for i := 0; i < n; i++ {
		fmt.Fprintf(&sb, "    - test_case_id: &a%d t%d\n      status: PASSED\n", i, i)
	}
	if withHeadShadow {
		sb.WriteString("    - test_case_id: shadow\n      name: &x itemname\n    - test_case_id: use\n      name: *x\n")
	} else {
		fmt.Fprintf(&sb, "    - test_case_id: last\n      name: *a%d\n", n-1)
	}
	return sb.String()
}

func TestBoundedCommentsAnchorsTagsAndNodeCost(t *testing.T) {
	ctx := context.Background()

	t.Run("huge_comment_stays_low_memory", func(t *testing.T) {
		doc := "status: PASSED\ntests:\n  # " + strings.Repeat("c", 8<<20) + "\n  - test_case_id: t1\n    status: PASSED\ntest_set: s-comment\n"
		head, _, err := streamYAMLReport(ctx, strings.NewReader(doc), 64<<10, nil)
		if err != nil {
			t.Fatalf("streamYAMLReport huge comment: %v", err)
		}
		if head.TestSet != "s-comment" {
			t.Fatalf("TestSet = %q, want s-comment", head.TestSet)
		}
	})

	t.Run("huge_anchor_and_tag_refused", func(t *testing.T) {
		bigAnchor := "status: PASSED\ntests:\n  - &" + strings.Repeat("a", 128<<10) + " test_case_id: t1\n"
		if _, _, err := streamYAMLReport(ctx, strings.NewReader(bigAnchor), DefaultMaxItemBytes, func(*models.TestResult) error { return nil }); !errors.Is(err, ErrItemTooLarge) {
			t.Fatalf("huge anchor err = %v, want ErrItemTooLarge", err)
		}
		bigTag := "status: PASSED\ntests:\n  - !" + strings.Repeat("t", 128<<10) + " test_case_id: t1\n"
		if _, _, err := streamYAMLReport(ctx, strings.NewReader(bigTag), DefaultMaxItemBytes, func(*models.TestResult) error { return nil }); !errors.Is(err, ErrItemTooLarge) {
			t.Fatalf("huge tag err = %v, want ErrItemTooLarge", err)
		}
	})

	t.Run("huge_whitespace_and_linebreak_runs_refused", func(t *testing.T) {
		const capBytes = 64 << 10
		const runBytes = 512 << 10
		cases := []struct {
			name string
			doc  string
		}{
			{"plain_space_run", "status: PASSED\ntests:\n  - test_case_id: a" + strings.Repeat(" ", runBytes) + "b\n"},
			{"plain_trailing_space_run", "status: PASSED\ntests:\n  - test_case_id: a" + strings.Repeat(" ", runBytes) + "\n"},
			{"plain_newline_run", "status: PASSED\ntests:\n  - test_case_id: a" + strings.Repeat("\n", runBytes) + "    b\n"},
			{"quoted_space_run", "status: PASSED\ntests:\n  - test_case_id: \"a" + strings.Repeat(" ", runBytes) + "b\"\n"},
			{"quoted_newline_run", "status: PASSED\ntests:\n  - test_case_id: \"a" + strings.Repeat("\n", runBytes) + "b\"\n"},
			{"block_newline_run", "status: PASSED\ntests:\n  - test_case_id: |-\n      a" + strings.Repeat("\n", runBytes) + "test_set: s\n"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cr := &countingReader{r: strings.NewReader(tc.doc)}
				if _, _, err := streamYAMLReport(ctx, cr, capBytes, func(*models.TestResult) error { return nil }); !errors.Is(err, ErrItemTooLarge) {
					t.Fatalf("%s err = %v, want ErrItemTooLarge", tc.name, err)
				}
				if cr.n > capBytes+(64<<10) {
					t.Fatalf("%s read %d bytes before refusing (cap=%d); whitespace/break buffer was not bounded early", tc.name, cr.n, capBytes)
				}
			})
		}
		t.Run("block_base_plus_newlines_run", func(t *testing.T) {
			const blockCap = 128 << 10
			doc := "status: PASSED\ntests:\n  - test_case_id: |-\n      " + strings.Repeat("a", 120<<10) + "\n" + strings.Repeat("\n", 120<<10) + "test_set: s\n"
			cr := &countingReader{r: strings.NewReader(doc)}
			if _, _, err := streamYAMLReport(ctx, cr, blockCap, func(*models.TestResult) error { return nil }); !errors.Is(err, ErrItemTooLarge) {
				t.Fatalf("block_base_plus_newlines_run err = %v, want ErrItemTooLarge", err)
			}
			if cr.n > blockCap+(32<<10) {
				t.Fatalf("block_base_plus_newlines_run read %d bytes before refusing (cap=%d); baseLen not counted in block breaks", cr.n, blockCap)
			}
		})
		t.Run("oversized_first_token_refused_early", func(t *testing.T) {
			const firstCap = 64 << 10
			const bigRun = 512 << 10
			for _, tc := range []struct {
				name string
				doc  string
			}{
				{"first_key_space_run", "k" + strings.Repeat(" ", bigRun) + "x: 1\n"},
				{"root_scalar_long", `"` + strings.Repeat("a", bigRun) + `"` + "\n"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					cr := &countingReader{r: strings.NewReader(tc.doc)}
					if _, _, err := streamYAMLReport(ctx, cr, firstCap, func(*models.TestResult) error { return nil }); !errors.Is(err, ErrItemTooLarge) {
						t.Fatalf("%s err = %v, want ErrItemTooLarge", tc.name, err)
					}
					if cr.n > firstCap+(64<<10) {
						t.Fatalf("%s read %d bytes before refusing (cap=%d); initial token was not bounded", tc.name, cr.n, firstCap)
					}
				})
			}
		})
		t.Run("block_leading_break_cap", func(t *testing.T) {
			// Scalar payload equals cap exactly, then the trailing line break
			// pushes len(s)+len(leading_break) past cap under strip chomping (|-).
			const blockCap = 4 << 10
			doc := "|-\n  " + strings.Repeat("a", blockCap) + "\n"
			cr := &countingReader{r: strings.NewReader(doc)}
			sp := yamlstream.NewParser(cr)
			defer sp.Close()
			sp.SetMaxScalarBytes(blockCap)
			var gotErr error
			for {
				ev, err := sp.NextEvent()
				if err != nil {
					gotErr = err
					break
				}
				if ev.Type == yamlstream.StreamEndEvent {
					break
				}
			}
			if !errors.Is(gotErr, yamlstream.ErrScalarTooLarge) {
				t.Fatalf("block_leading_break_cap err = %v, want ErrScalarTooLarge", gotErr)
			}
			if cr.n > blockCap+(16<<10) {
				t.Fatalf("block_leading_break_cap read %d bytes (cap=%d)", cr.n, blockCap)
			}
		})
	})

	t.Run("json_head_value_arm_after_leading_spaces", func(t *testing.T) {
		const capBytes = 4 << 10
		// 5500 spaces before "k" fits in key budget (4 KiB + 2 KiB chunk = 6 KiB),
		// then decoding the 2 KiB value crosses 6 KiB from key-start unless armItem
		// re-arms at the value offset.
		raw := `{"status":"PASSED",` + strings.Repeat(" ", 5500) + `"k":"` + strings.Repeat("v", 2000) + `","tests":[]}`
		head, _, err := streamJSONReport(ctx, strings.NewReader(raw), capBytes, func(*models.TestResult) error { return nil })
		if err != nil {
			t.Fatalf("json_head_value_arm_after_leading_spaces unexpected err: %v", err)
		}
		if head.Status != "PASSED" {
			t.Fatalf("Status = %q, want PASSED", head.Status)
		}
	})

	t.Run("item_anchor_byte_budget_overflow", func(t *testing.T) {
		// 100 items with 50 KiB anchor names (~5 MiB > 4 MiB byte budget) must
		// trigger itemAnchorTracker overflow even though count < 4096.
		pad := strings.Repeat("a", 50<<10)
		tracker := newItemAnchorTracker()
		for i := 0; i < 100; i++ {
			tracker.record(fmt.Sprintf("%s_%03d", pad, i))
		}
		if !tracker.overflow {
			t.Fatalf("100 x 50 KiB anchor names must trip byte-budget overflow")
		}
		if tracker.nameBytes > maxTrackedItemAnchorBytes {
			t.Fatalf("tracker.nameBytes = %d exceeds budget %d", tracker.nameBytes, maxTrackedItemAnchorBytes)
		}
		if !tracker.mayHaveSeen("unrecorded-after-overflow") {
			t.Fatalf("overflow tracker must conservatively report mayHaveSeen=true")
		}

		var sb strings.Builder
		sb.WriteString("status: PASSED\ntests:\n")
		for i := 0; i < 100; i++ {
			fmt.Fprintf(&sb, "  - test_case_id: &%s_%03d t%d\n    status: PASSED\n", pad, i, i)
		}
		fmt.Fprintf(&sb, "  - test_case_id: last\n    name: *%s_099\n", pad)
		doc := sb.String()

		root := t.TempDir()
		runDir := filepath.Join(root, "run-0")
		if err := os.MkdirAll(runDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(runDir, "set-0-report.yaml"), []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}

		rdb := New(zap.NewNop(), root)
		var got []models.TestResult
		if _, err := rdb.StreamReport(ctx, "run-0", "set-0", func(tr *models.TestResult) error {
			got = append(got, *tr)
			return nil
		}); err != nil {
			t.Fatalf("StreamReport with byte-budget anchor overflow fallback err: %v", err)
		}
		if len(got) != 101 || got[100].Name != "t99" {
			t.Fatalf("got len=%d last.Name=%q, want 101 / t99", len(got), got[len(got)-1].Name)
		}

		if _, _, errNoFB := streamYAMLReport(ctx, strings.NewReader(doc), DefaultMaxItemBytes, func(*models.TestResult) error { return nil }); !errors.Is(errNoFB, errCrossItemAnchor) {
			t.Fatalf("streamYAMLReport without fallback err = %v, want errCrossItemAnchor", errNoFB)
		}
	})

	t.Run("yaml_item_span_only_cap_via_comments", func(t *testing.T) {
		const capBytes = 64 << 10
		doc := "status: PASSED\ntests:\n  - test_case_id: t1\n    # " + strings.Repeat("c", 128<<10) + "\n    status: PASSED\ntest_set: s\n"
		if _, _, err := streamYAMLReport(ctx, strings.NewReader(doc), capBytes, func(*models.TestResult) error { return nil }); !errors.Is(err, ErrItemTooLarge) {
			t.Fatalf("yaml item span-only cap err = %v, want ErrItemTooLarge", err)
		}
	})

	t.Run("json_head_buffer_total_cap", func(t *testing.T) {
		const capBytes = 4 << 10
		chunk := strings.Repeat("h", 1500)
		// Each single header value fits under capBytes, but their sum exceeds capBytes.
		raw := fmt.Sprintf(`{"k1":"%s","k2":"%s","k3":"%s","tests":[]}`, chunk, chunk, chunk)
		if _, _, err := streamJSONReport(ctx, strings.NewReader(raw), capBytes, func(*models.TestResult) error { return nil }); !errors.Is(err, ErrItemTooLarge) {
			t.Fatalf("json head total cap err = %v, want ErrItemTooLarge", err)
		}

		// Escaped control-char key expands 6x when serialized to headBuf and
		// must be charged accurately by the precheck.
		escKey := strings.Repeat(`\u0001`, 700) // raw decoded len=700, escaped JSON len=4202 > 4096
		escDoc := fmt.Sprintf(`{"%s":"v","tests":[]}`, escKey)
		if _, _, err := streamJSONReport(ctx, strings.NewReader(escDoc), capBytes, func(*models.TestResult) error { return nil }); !errors.Is(err, ErrItemTooLarge) {
			t.Fatalf("json escaped head key cap err = %v, want ErrItemTooLarge", err)
		}

		// Early refusal: a 512 KiB stream of small header keys must be refused
		// as soon as headBuf reaches capBytes without scanning the whole input.
		var sb strings.Builder
		sb.WriteByte('{')
		for i := 0; i < 4000; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, `"k%04d":"%s"`, i, strings.Repeat("x", 120))
		}
		sb.WriteString(`,"tests":[]}`)
		cr := &countingReader{r: strings.NewReader(sb.String())}
		if _, _, err := streamJSONReport(ctx, cr, capBytes, func(*models.TestResult) error { return nil }); !errors.Is(err, ErrItemTooLarge) {
			t.Fatalf("json head early refusal err = %v, want ErrItemTooLarge", err)
		}
		if cr.n > capBytes+(32<<10) {
			t.Fatalf("json head early refusal read %d bytes (cap=%d)", cr.n, capBytes)
		}
	})

	t.Run("real_node_cost_caps_tiny_scalar_tree", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("status: PASSED\ntests:\n  - test_case_id: t1\n    extra: [")
		for i := 0; i < 20000; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteByte('x')
		}
		sb.WriteString("]\ntest_set: s\n")
		if _, _, err := streamYAMLReport(ctx, strings.NewReader(sb.String()), 2<<20, func(*models.TestResult) error { return nil }); !errors.Is(err, ErrItemTooLarge) {
			t.Fatalf("tiny scalar tree err = %v, want ErrItemTooLarge", err)
		}
	})
}

func TestDifferentialParityRawYAMLAndJSON(t *testing.T) {
	ctx := context.Background()
	seeds := []int64{101, 202, 303, 404}
	casesPerSeed := 150
	if testing.Short() {
		casesPerSeed = 40
	}

	for _, seed := range seeds {
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			root := t.TempDir()
			reportsDir := filepath.Join(root, "reports")
			runDir := filepath.Join(reportsDir, "run-0")
			if err := os.MkdirAll(runDir, 0o755); err != nil {
				t.Fatal(err)
			}
			rdb := New(zap.NewNop(), reportsDir)

			for i := 0; i < casesPerSeed; i++ {
				ext := "yaml"
				var doc string
				if i%4 == 0 {
					ext = "json"
					var b strings.Builder
					if rng.Intn(4) == 0 {
						b.WriteString(`{"status":"A","Status":"B"`)
					} else {
						b.WriteString(`{"status":"PASSED"`)
					}
					if rng.Intn(6) == 0 {
						if rng.Intn(2) == 0 {
							b.WriteString(`,"tests":[{"testCaseID":"a"}],"Tests":[{"testCaseID":"b"}],"testSet":"s"}`)
						} else {
							b.WriteString(`,"tests":[{"testCaseID":"a"}],"tests":null,"testSet":"s"}`)
						}
					} else {
						b.WriteString(`,"tests":[`)
						n := rng.Intn(4)
						for j := 0; j < n; j++ {
							if j > 0 {
								b.WriteByte(',')
							}
							switch rng.Intn(6) {
							case 0:
								fmt.Fprintf(&b, `{"testCaseID":"tc-%d","status":"PASSED","req":{"body":"val-%d"}}`, j, rng.Intn(100))
							case 1:
								fmt.Fprintf(&b, `{"testCaseID":"tc-%d","started":%d}`, j, rng.Intn(5000))
							case 2:
								b.WriteString(`null`)
							case 3:
								b.WriteString(`"not-an-object"`)
							case 4:
								fmt.Fprintf(&b, `{"testCaseID":"tc-%d","started":"bad"}`, j)
							default:
								fmt.Fprintf(&b, `{"testCaseID":"tc-%d","resp":{"body":"%s"}}`, j, strings.Repeat("z", 400))
							}
						}
						b.WriteString(`],"testSet":"s-json"}`)
					}
					doc = b.String()
				} else {
					var b strings.Builder
					if rng.Intn(4) == 0 {
						b.WriteString("# comment\n")
					}
					switch rng.Intn(5) {
					case 0:
						b.WriteString("status: &st PASSED\n")
					case 1:
						b.WriteString("status: ! ~\n")
					case 2:
						b.WriteString("status: !!str FAILED\n")
					case 3:
						b.WriteString("zz: &m {status: PASSED}\n<<: *m\n")
					default:
						b.WriteString("status: PASSED\n")
					}
					testsKey := "tests"
					switch rng.Intn(10) {
					case 0:
						testsKey = "!!binary dGVzdHM="
					case 1:
						testsKey = "!!binary not-valid-tests"
					case 2:
						testsKey = "! tests"
					}
					b.WriteString(testsKey + ":\n")
					n := rng.Intn(4)
					for j := 0; j < n; j++ {
						switch rng.Intn(11) {
						case 0:
							fmt.Fprintf(&b, "  - test_case_id: &id%d tc-%d\n    name: *id%d\n    status: PASSED\n", j, j, j)
						case 1:
							fmt.Fprintf(&b, "  - &base%d\n    test_case_id: tc-%d\n    status: PASSED\n  - <<: *base%d\n    name: merged-%d\n", j, j, j, j)
						case 2:
							b.WriteString("  - null\n")
						case 3:
							fmt.Fprintf(&b, "  - test_case_id: ! tc-%d\n    started: ! 123\n", j)
						case 4:
							fmt.Fprintf(&b, "  - test_case_id: tc-%d\n    status: PASSED\n    status: FAILED\n", j)
						case 5:
							b.WriteString("  - not-a-mapping\n")
						case 6:
							fmt.Fprintf(&b, "  - test_case_id: tc-%d\n    started: notanumber\n", j)
						case 7:
							b.WriteString("  - test_case_id: *missing_anchor\n")
						case 8:
							// Redefine head anchor name &st inside an item and alias it in a later item.
							fmt.Fprintf(&b, "  - test_case_id: tc-%d\n    name: &st item-st-%d\n  - test_case_id: tc-%d-b\n    name: *st\n", j, j, j)
						case 9:
							// Redefine head anchor name &st inside an item; tail head may alias *st.
							fmt.Fprintf(&b, "  - test_case_id: tc-%d\n    status: &st FAILED\n", j)
						default:
							fmt.Fprintf(&b, "  - test_case_id: tc-%d\n    req:\n      body: %q\n", j, strings.Repeat("y", 320))
						}
					}
					if rng.Intn(10) == 0 {
						b.WriteString("tests:\n  - test_case_id: dup\n")
					}
					if rng.Intn(4) == 0 {
						b.WriteString("failure_reason: *st\n")
					}
					b.WriteString("test_set: s-yaml\n")
					doc = b.String()
				}

				_ = os.Remove(filepath.Join(runDir, "set-0-report.yaml"))
				_ = os.Remove(filepath.Join(runDir, "set-0-report.json"))
				if err := os.WriteFile(filepath.Join(runDir, "set-0-report."+ext), []byte(doc), 0o600); err != nil {
					t.Fatal(err)
				}

				var want models.TestReport
				var wantErr error
				if ext == "json" {
					wantErr = json.Unmarshal([]byte(doc), &want)
				} else {
					wantErr = yamlLib.NewDecoder(strings.NewReader(doc)).Decode(&want)
				}

				gotFull, errFull := rdb.GetReport(ctx, "run-0", "set-0")
				var gotStream []models.TestResult
				gotHead, errStream := rdb.StreamReport(ctx, "run-0", "set-0", func(tr *models.TestResult) error {
					gotStream = append(gotStream, *tr)
					return nil
				})

				if wantErr != nil {
					if errFull == nil || errStream == nil {
						t.Fatalf("seed %d iter %d (%s): accepted invalid doc (full=%v stream=%v; ref=%v):\n%s",
							seed, i, ext, errFull, errStream, wantErr, doc)
					}
					continue
				}
				if errFull != nil || errStream != nil {
					t.Fatalf("seed %d iter %d (%s): rejected valid doc (full=%v stream=%v):\n%s",
						seed, i, ext, errFull, errStream, doc)
				}
				if !reflect.DeepEqual(&want, gotFull) {
					t.Fatalf("seed %d iter %d (%s): GetReport mismatch:\n%s", seed, i, ext, doc)
				}
				wantStream := want
				if len(wantStream.Tests) == 0 {
					wantStream.Tests = nil
				}
				gotHead.Tests = gotStream
				if !reflect.DeepEqual(&wantStream, gotHead) {
					t.Fatalf("seed %d iter %d (%s): StreamReport mismatch:\n%s", seed, i, ext, doc)
				}
			}
		})
	}
}
