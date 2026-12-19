package reportdb

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/safeyaml"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/testutil/heapbound"
	"go.uber.org/zap"
	yamlLib "gopkg.in/yaml.v3"
)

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

			// Verify GetReportHead matches reference head with Tests == nil.
			head, err := rdb.GetReportHead(ctx, "test-run-0", "test-set-0")
			if err != nil {
				t.Fatalf("GetReportHead failed: %v", err)
			}
			wantHead := *ref
			wantHead.Tests = nil
			if !reflect.DeepEqual(head, &wantHead) {
				t.Fatalf("GetReportHead mismatch:\ngot:  %+v\nwant: %+v", head, &wantHead)
			}

			// Verify StreamReport emits the exact sequence of tests.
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

			head, err := rdb.GetReportHead(ctx, "test-run-0", "test-set-0")
			if err != nil {
				t.Fatalf("GetReportHead JSON failed: %v", err)
			}
			wantHead := *ref
			wantHead.Tests = nil
			if !reflect.DeepEqual(head, &wantHead) {
				t.Fatalf("GetReportHead JSON mismatch:\ngot:  %+v\nwant: %+v", head, &wantHead)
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
			if _, err := rdb.GetReportHead(context.Background(), "test-run-0", "test-set-0"); err == nil {
				t.Fatalf("GetReportHead accepted duplicate YAML keys (%s), want error matching yaml.v3", tc.name)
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

		// GetReportHead should also succeed via bounded fallback on <=512 MiB files
		// with an oversized head field.
		hOnly, err := rdb.GetReportHead(ctx, "test-run-0", "test-set-0")
		if err != nil {
			t.Fatalf("GetReportHead YAML oversized tail: %v", err)
		}
		if hOnly.TestSet != "test-set-tail" || len(hOnly.AppLogs) != len(bigBody) || hOnly.Tests != nil {
			t.Fatalf("GetReportHead YAML oversized tail got %+v", hOnly)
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

func TestStreamReadItemCapAndSkipTestsBypass(t *testing.T) {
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

	// Direct streamYAMLReport with small maxItem=2048 must return ErrItemTooLarge.
	if _, _, err := streamYAMLReport(ctx, strings.NewReader(yamlPayload), 2048, false, func(*models.TestResult) error { return nil }); !errors.Is(err, ErrItemTooLarge) {
		t.Fatalf("streamYAMLReport(maxItem=2048) = %v, want ErrItemTooLarge", err)
	}

	// With skipTests=true (GetReportHead mode), the same payload must succeed
	// without triggering ErrItemTooLarge, and must still parse trailing test_set.
	head, _, err := streamYAMLReport(ctx, strings.NewReader(yamlPayload), 2048, true, nil)
	if err != nil {
		t.Fatalf("streamYAMLReport(skipTests=true) failed: %v", err)
	}
	if head.TestSet != "test-set-cap" || head.Status != "PASSED" {
		t.Fatalf("streamYAMLReport(skipTests=true) head = %+v, want test_set=test-set-cap status=PASSED", head)
	}

	// Same check for JSON: cumulative item cap triggers ErrItemTooLarge, while
	// skipTests=true bypasses it and still re-arms the cap on trailing keys.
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

	if _, _, err := streamJSONReport(ctx, strings.NewReader(jsonPayload), 2048, false, func(*models.TestResult) error { return nil }); !errors.Is(err, ErrItemTooLarge) {
		t.Fatalf("streamJSONReport(maxItem=2048) = %v, want ErrItemTooLarge", err)
	}
	jHead, _, err := streamJSONReport(ctx, strings.NewReader(jsonPayload), 2048, true, nil)
	if err != nil {
		t.Fatalf("streamJSONReport(skipTests=true) failed: %v", err)
	}
	if jHead.TestSet != "test-set-jcap" || jHead.Status != "PASSED" {
		t.Fatalf("streamJSONReport(skipTests=true) head = %+v, want testSet=test-set-jcap status=PASSED", jHead)
	}

	// JSON ReadHead re-arm check: a huge tail field AFTER tests must still be
	// capped by maxItem once skipTests finishes skipping tests.
	hugeTail := `{"status":"PASSED","tests":[{"test_case_id":"t1","resp":{"body":"` + strings.Repeat("x", 4000) + `"}}],"appLogs":"` + strings.Repeat("y", 4000) + `"}`
	if _, _, err := streamJSONReport(ctx, strings.NewReader(hugeTail), 2048, true, nil); !errors.Is(err, ErrItemTooLarge) {
		t.Fatalf("streamJSONReport(skipTests=true) with oversized tail field = %v, want ErrItemTooLarge", err)
	}

	// Bounded fallback: on disk, when a file <= 512 MiB has a single item past
	// maxItem, streamReportWithLimit falls back cleanly and succeeds.
	dir := writeReport(t, "test-run-0", "test-set-0", yamlPayload)
	rdb := New(zap.NewNop(), dir)
	var count int
	fbHead, _, err := rdb.streamReportWithLimit(ctx, "test-run-0", "test-set-0", 0, 2048, false, func(*models.TestResult) error {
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

func TestSkipJSONArrayBytesDepthCap(t *testing.T) {
	const depth = 10050
	payload := strings.Repeat("[", depth) + strings.Repeat("]", depth)
	err := skipJSONArrayBytes(context.Background(), bufio.NewReader(strings.NewReader(payload)))
	if err == nil || !strings.Contains(err.Error(), "nesting depth") {
		t.Fatalf("skipJSONArrayBytes(depth=%d) = %v, want nesting depth error", depth, err)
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
		if _, _, err := streamYAMLReport(ctx, bufio.NewReader(gShort), DefaultMaxItemBytes, false, func(*models.TestResult) error { return nil }); !errors.Is(err, safeyaml.ErrSizeChanged) {
			t.Fatalf("truncated stream = %v, want safeyaml.ErrSizeChanged", err)
		}

		// Growth: expectedSize smaller than stream.
		gGrow := &fileGuardReader{
			ctx:          ctx,
			r:            strings.NewReader("status: PASSED\ntest_set: test-set-0\n"),
			expectedSize: 5,
		}
		if _, _, err := streamYAMLReport(ctx, bufio.NewReader(gGrow), DefaultMaxItemBytes, false, func(*models.TestResult) error { return nil }); !errors.Is(err, safeyaml.ErrSizeChanged) {
			t.Fatalf("grown stream = %v, want safeyaml.ErrSizeChanged", err)
		}
	})

	t.Run("context_canceled", func(t *testing.T) {
		dir := writeReport(t, "test-run-0", "test-set-0", "status: PASSED\ntests:\n  - test_case_id: t1\n")
		rdb := New(zap.NewNop(), dir)
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := rdb.GetReportHead(cctx, "test-run-0", "test-set-0"); !errors.Is(err, context.Canceled) {
			t.Fatalf("GetReportHead canceled = %v, want context.Canceled", err)
		}
	})

	if runtime.GOOS != "windows" {
		t.Run("fifo_and_symlink_escape_refused_by_head_and_stream", func(t *testing.T) {
			dir := t.TempDir()
			runDir := filepath.Join(dir, "test-run-0")
			if err := os.MkdirAll(runDir, 0o755); err != nil {
				t.Fatal(err)
			}
			fifoPath := filepath.Join(runDir, "fifo-set-report.yaml")
			mkfifo(t, fifoPath)

			rdb := New(zap.NewNop(), dir)
			if _, err := rdb.GetReportHead(ctx, "test-run-0", "fifo-set"); !errors.Is(err, safeyaml.ErrNotRegular) {
				t.Fatalf("GetReportHead(fifo) = %v, want ErrNotRegular", err)
			}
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
			if _, err := rdb.GetReportHead(ctx, "test-run-0", "link-set"); err == nil || !strings.Contains(err.Error(), "only inside") {
				t.Fatalf("GetReportHead(symlink out) = %v, want outside-recording refusal", err)
			}
			if _, err := rdb.StreamReport(ctx, "test-run-0", "link-set", func(*models.TestResult) error { return nil }); err == nil || !strings.Contains(err.Error(), "only inside") {
				t.Fatalf("StreamReport(symlink out) = %v, want outside-recording refusal", err)
			}
		})
	}
}

// TestStreamReportPast512MiBConstantHeap proves that reports larger than the
// historical 512 MiB cap are read cleanly in both YAML and JSON formats with
// flat O(1) live heap via GetReportHead and StreamReport.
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

		headTracker := heapbound.NewTracker()
		head, err := rdb.GetReportHead(ctx, "test-run-0", "test-set-0")
		if err != nil {
			t.Fatalf("GetReportHead(%d bytes): %v", sz, err)
		}
		headTracker.Record()
		if head.Status != "PASSED" || head.Total != numTests || head.TestSet != "test-set-big" || head.Tests != nil {
			t.Fatalf("unexpected GetReportHead: %+v", head)
		}
		headTracker.AssertPeak(t, "GetReportHead YAML >512 MiB", 32<<20)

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
		if seen != numTests || sHead.TestSet != "test-set-big" {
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

		headTracker := heapbound.NewTracker()
		head, err := rdb.GetReportHead(ctx, "test-run-0", "test-set-0")
		if err != nil {
			t.Fatalf("GetReportHead JSON(%d bytes): %v", sz, err)
		}
		headTracker.Record()
		if head.Status != "PASSED" || head.Total != numTests || head.TestSet != "test-set-big-json" || head.Tests != nil {
			t.Fatalf("unexpected GetReportHead JSON: %+v", head)
		}
		headTracker.AssertPeak(t, "GetReportHead JSON >512 MiB", 32<<20)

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
		if seen != numTests || sHead.TestSet != "test-set-big-json" {
			t.Fatalf("StreamReport JSON got seen=%d head=%+v", seen, sHead)
		}
		streamTracker.AssertPeak(t, "StreamReport JSON >512 MiB", 48<<20)
	})
}

// TestGetReportReadsPast512MiB verifies GetReport itself (not only
// GetReportHead/StreamReport) no longer refuses regular report files past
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
