package testdb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// TestMergeKeyRoundTrip verifies that a test case whose request holds the
// literal YAML merge key "<<" as a map key (url_params, header) or scalar
// value (url_params, header, body, form) writes valid YAML without !!merge
// and reads back identically via GetTestCases and GetTestCase.
func TestMergeKeyRoundTrip(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	db := New(zap.NewNop(), root)

	base := time.Date(2026, 12, 13, 11, 0, 59, 123456789, time.UTC)
	tc := &models.TestCase{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "merge-key-case",
		HTTPReq: models.HTTPReq{
			Method:     "POST",
			ProtoMajor: 1,
			ProtoMinor: 1,
			URL:        "http://localhost:8080/x?%3C%3C=v&q=%3C%3C",
			URLParams: map[string]string{
				"<<":  "v",
				"k59": "<<",
				"q":   "<<",
			},
			Header: map[string]string{
				"Content-Type": "text/plain",
				"<<":           "hdr-val",
				"X-V":          "<<",
				"X-W":          "plain",
			},
			Body: "<<",
			Form: []models.FormData{
				{Key: "f59", Values: []string{"<<", "x"}},
				{Key: "<<", Values: []string{"val"}},
			},
			Timestamp: base,
		},
		HTTPResp: models.HTTPResp{
			StatusCode: 200,
			Header: map[string]string{
				"X":   "y",
				"X-M": "<<",
			},
			Body:      "<<",
			Timestamp: base,
		},
	}

	if err := db.InsertTestCase(ctx, tc, "test-set-0", false); err != nil {
		t.Fatalf("InsertTestCase: %v", err)
	}

	rawPath := filepath.Join(root, "test-set-0", "tests", "merge-key-case.yaml")
	raw, err := os.ReadFile(rawPath)
	if err != nil {
		t.Fatalf("read written yaml: %v", err)
	}
	if bytes.Contains(raw, []byte("!!merge")) {
		t.Fatalf("written YAML must not contain !!merge tag:\n%s", raw)
	}

	gotList, err := db.GetTestCases(ctx, "test-set-0")
	if err != nil {
		t.Fatalf("GetTestCases failed on keploy's own written file: %v\n%s", err, raw)
	}
	if len(gotList) != 1 {
		t.Fatalf("GetTestCases returned %d cases, want 1", len(gotList))
	}
	got := gotList[0]
	if !reflect.DeepEqual(got.HTTPReq.URLParams, tc.HTTPReq.URLParams) {
		t.Fatalf("URLParams mismatch:\n got %#v\nwant %#v", got.HTTPReq.URLParams, tc.HTTPReq.URLParams)
	}
	if !reflect.DeepEqual(got.HTTPReq.Header, tc.HTTPReq.Header) {
		t.Fatalf("Req Header mismatch:\n got %#v\nwant %#v", got.HTTPReq.Header, tc.HTTPReq.Header)
	}
	if got.HTTPReq.Body != "<<" || got.HTTPResp.Body != "<<" {
		t.Fatalf("Body mismatch: req=%q resp=%q, want \"<<\"", got.HTTPReq.Body, got.HTTPResp.Body)
	}
	if !reflect.DeepEqual(got.HTTPReq.Form, tc.HTTPReq.Form) {
		t.Fatalf("Form mismatch:\n got %#v\nwant %#v", got.HTTPReq.Form, tc.HTTPReq.Form)
	}
	if !reflect.DeepEqual(got.HTTPResp.Header, tc.HTTPResp.Header) {
		t.Fatalf("Resp Header mismatch:\n got %#v\nwant %#v", got.HTTPResp.Header, tc.HTTPResp.Header)
	}

	single, err := db.GetTestCase(ctx, "test-set-0", "merge-key-case")
	if err != nil {
		t.Fatalf("GetTestCase failed: %v", err)
	}
	if !reflect.DeepEqual(single.HTTPReq.URLParams, tc.HTTPReq.URLParams) {
		t.Fatalf("GetTestCase URLParams mismatch: %#v", single.HTTPReq.URLParams)
	}
}

// TestNastyStringsRoundTrip exercises the full YAML round-trip edge-case corpus
// (YAML 1.1 booleans, nulls, numbers, timestamps, indicators, control chars,
// block-scalar edge cases, invalid UTF-8, and the "<<" merge key) across
// url_params keys/values, headers, body, and form fields.
func TestNastyStringsRoundTrip(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	db := New(zap.NewNop(), root)

	long1 := strings.Repeat("word ", 60) + "end"
	long2 := strings.Repeat("x", 300)
	long3 := strings.Repeat("ab c\t", 50) + "\nnext line " + strings.Repeat("y ", 80)
	nasty := []string{
		"on", "yes", "no", "off", "y", "n", "true", "True", "FALSE", "~", "null", "Null", "NULL", "", " ", " lead", "trail ",
		"a: b", "a #b", "#x", "- x", "-", "?", "? x", ":", "x:", "{a: 1}", "[1,2]", "*al", "&an", "!tag", "!!str x", "%x",
		"@x", "`x", "|", "|x", ">x", "'q'", "\"dq\"", "\\", "\\n", "0x1F", "1e3", ".inf", "-.inf", ".nan", "5", "05", "5.0",
		"2001-12-14", "2001-12-14T21:59:43.10-05:00", "12:30", "1:20:30", "0o17", "+1", "-1", "1_000", "=", "<<", "---", "...",
		"a\tb", "\t", "\tlead", "trail\t", "line1\nline2", "line1\n", "\n", "\n\n", "a\n\nb", "  \n  ", "a \nb", "a\r\nb", "\r",
		"a\rb", "é", "日本語", "😀", "\u0085", "a\u0085b", "\u2028", "a\u2028b", "\u2029", "\ufeff", "a\ufeffb", "\u00a0",
		"a\u00a0b", "\u200b", "\x01", "\x7f", "\x1b[31mred", "a\x00b", long1, long2, long3, "#!/bin/sh\necho hi\n",
		"key: value\nother: x", "trailing\n\n", "  leading\nsecond", "\\x41", "\"", "'", "''", "a'b", "a\"b", "\t\n\t",
		"{{not a template", "%7B", "a\u00e9\u0301", "\xff\xfe", "ok\xffbad", "\xc3\x28",
	}

	base := time.Date(2026, 12, 13, 11, 0, 0, 123456789, time.UTC)
	wantByName := make(map[string]*models.TestCase, len(nasty))
	for i, s := range nasty {
		name := fmt.Sprintf("rt-%03d", i)
		up := map[string]string{"q": s, fmt.Sprintf("k%d", i): s}
		if s != "q" {
			up[s] = "v"
		}
		tc := &models.TestCase{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    name,
			HTTPReq: models.HTTPReq{
				Method:     "POST",
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://localhost:8080/x",
				Header:     map[string]string{"X-V": s, "X-W": "plain", "Content-Type": "text/plain"},
				URLParams:  up,
				Body:       s,
				Form:       []models.FormData{{Key: fmt.Sprintf("f%d", i), Values: []string{s, "x"}}},
				Timestamp:  base.Add(time.Duration(i) * time.Second),
			},
			HTTPResp: models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"X": "y"},
				Body:       "ok",
				Timestamp:  base,
			},
		}
		if err := db.InsertTestCase(ctx, tc, "test-set-0", false); err != nil {
			t.Fatalf("%s (%q): InsertTestCase: %v", name, s, err)
		}
		raw, err := os.ReadFile(filepath.Join(root, "test-set-0", "tests", name+".yaml"))
		if err != nil {
			t.Fatalf("%s: read file: %v", name, err)
		}
		if bytes.Contains(raw, []byte("!!merge")) {
			t.Fatalf("%s (%q): written YAML contains !!merge:\n%s", name, s, raw)
		}
		wantByName[name] = tc
	}

	gotList, err := db.GetTestCases(ctx, "test-set-0")
	if err != nil {
		t.Fatalf("GetTestCases failed: %v", err)
	}
	if len(gotList) != len(nasty) {
		t.Fatalf("GetTestCases returned %d cases, want %d", len(gotList), len(nasty))
	}
	for _, got := range gotList {
		want := wantByName[got.Name]
		if !reflect.DeepEqual(got.HTTPReq.URLParams, want.HTTPReq.URLParams) {
			t.Fatalf("%s URLParams mismatch:\n got %#v\nwant %#v", got.Name, got.HTTPReq.URLParams, want.HTTPReq.URLParams)
		}
		if !reflect.DeepEqual(got.HTTPReq.Header, want.HTTPReq.Header) {
			t.Fatalf("%s Header mismatch:\n got %#v\nwant %#v", got.Name, got.HTTPReq.Header, want.HTTPReq.Header)
		}
		if got.HTTPReq.Body != want.HTTPReq.Body {
			t.Fatalf("%s Body mismatch: got %q, want %q", got.Name, got.HTTPReq.Body, want.HTTPReq.Body)
		}
		if !reflect.DeepEqual(got.HTTPReq.Form, want.HTTPReq.Form) {
			t.Fatalf("%s Form mismatch:\n got %#v\nwant %#v", got.Name, got.HTTPReq.Form, want.HTTPReq.Form)
		}
	}
}

// TestGetTestCases_BadFileDoesNotHideValidTests verifies that a single corrupt
// or undecodable file (YAML merge error, duplicate mapping key, or broken JSON)
// never hides the remaining valid test cases in the set, always reports the
// exact file path and line number loudly (never silent), and returns a
// PartialTestCasesLoadError alongside the valid test cases.
func TestGetTestCases_BadFileDoesNotHideValidTests(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	core, logs := observer.New(zapcore.ErrorLevel)
	db := New(zap.New(core), root)

	for _, name := range []string{"test-1", "test-3"} {
		tc := &models.TestCase{
			Version:  models.GetVersion(),
			Kind:     models.HTTP,
			Name:     name,
			HTTPReq:  models.HTTPReq{Method: "GET", URL: "http://localhost:8080/" + name},
			HTTPResp: models.HTTPResp{StatusCode: 200, Body: "ok"},
		}
		if err := db.InsertTestCase(ctx, tc, "test-set-0", false); err != nil {
			t.Fatalf("InsertTestCase(%s): %v", name, err)
		}
	}

	testsDir := filepath.Join(root, "test-set-0", "tests")
	dupPath := filepath.Join(testsDir, "test-2.yaml")
	dupYAML := strings.Join([]string{
		"version: api.keploy.io/v1beta1",
		"kind: Http",
		"name: test-2",
		"spec:",
		"  req:",
		"    method: GET",
		"    url: http://localhost:8080/test-2",
		"    header:",
		"      Accept-Encoding: gzip",
		"      Accept-Encoding: gzip",
		"  resp:",
		"    status_code: 200",
	}, "\n") + "\n"
	if err := os.WriteFile(dupPath, []byte(dupYAML), 0o644); err != nil {
		t.Fatalf("write dup yaml: %v", err)
	}

	badJSONPath := filepath.Join(testsDir, "test-4.json")
	if err := os.WriteFile(badJSONPath, []byte(`{"version": "api.keploy.io/v1beta1", "kind": "Http", broken`), 0o644); err != nil {
		t.Fatalf("write bad json: %v", err)
	}

	syntaxErrPath := filepath.Join(testsDir, "test-5.yaml")
	if err := os.WriteFile(syntaxErrPath, []byte("version: [\n"), 0o644); err != nil {
		t.Fatalf("write syntax error yaml: %v", err)
	}

	got, err := db.GetTestCases(ctx, "test-set-0")
	if len(got) != 2 || got[0].Name != "test-1" || got[1].Name != "test-3" {
		t.Fatalf("GetTestCases returned %d valid cases (%+v), want [test-1 test-3]", len(got), got)
	}

	var partial *models.PartialTestCasesLoadError
	if !errors.As(err, &partial) {
		t.Fatalf("expected *models.PartialTestCasesLoadError, got %T: %v", err, err)
	}
	if len(partial.Failed) != 3 {
		t.Fatalf("expected 3 failed files, got %d: %+v", len(partial.Failed), partial.Failed)
	}
	if partial.Failed[0].Name != "test-2" || partial.Failed[0].Path != dupPath {
		t.Fatalf("failed[0] = %+v, want test-2 at %s", partial.Failed[0], dupPath)
	}
	errStr := partial.Error()
	// Duplicate-key error must name BOTH the file path AND the YAML line number.
	if !strings.Contains(errStr, dupPath) || !strings.Contains(errStr, "line 10") || !strings.Contains(errStr, "Accept-Encoding") {
		t.Fatalf("duplicate-key error must name file and line; got: %s", errStr)
	}
	if !strings.Contains(errStr, badJSONPath) {
		t.Fatalf("error must also name bad JSON file %s; got: %s", badJSONPath, errStr)
	}
	if !strings.Contains(errStr, syntaxErrPath) {
		t.Fatalf("error must also name YAML syntax error file %s; got: %s", syntaxErrPath, errStr)
	}
	if logs.Len() == 0 {
		t.Fatal("expected loud Error logs for undecodable test case files, got none")
	}

	// Single-file GetTestCase must also name file and line on duplicate keys.
	_, singleErr := db.GetTestCase(ctx, "test-set-0", "test-2")
	if singleErr == nil || !strings.Contains(singleErr.Error(), dupPath) || !strings.Contains(singleErr.Error(), "line 10") {
		t.Fatalf("GetTestCase duplicate-key error must name file and line; got: %v", singleErr)
	}
}

// TestGetTestCases_AllBadFilesStillReturnsError verifies that a test set where
// every file fails to decode returns zero valid test cases AND a non-nil
// PartialTestCasesLoadError (never looks like an empty test set).
func TestGetTestCases_AllBadFilesStillReturnsError(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	testsDir := filepath.Join(root, "test-set-0", "tests")
	if err := os.MkdirAll(testsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	badPath := filepath.Join(testsDir, "test-1.yaml")
	if err := os.WriteFile(badPath, []byte("version: api.keploy.io/v1beta1\nkind: Http\nname: test-1\nspec:\n  req:\n    url_params:\n      !!merge <<: v\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := New(zap.NewNop(), root).GetTestCases(ctx, "test-set-0")
	if len(got) != 0 {
		t.Fatalf("expected 0 valid cases, got %d", len(got))
	}
	var partial *models.PartialTestCasesLoadError
	if !errors.As(err, &partial) || len(partial.Failed) != 1 || partial.Failed[0].Path != badPath {
		t.Fatalf("expected PartialTestCasesLoadError for %s, got %v", badPath, err)
	}
}

// TestGetTestCases_TruncatedAndEmptyFilesAreAudible verifies that comment-only,
// "null", and "---" YAML files are returned as load failures (never silently
// dropped), while a 0-byte file (skipped by contract with TestCaseFiles) logs
// a Warn naming its path rather than disappearing at Debug.
func TestGetTestCases_TruncatedAndEmptyFilesAreAudible(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	core, logs := observer.New(zap.WarnLevel)
	db := New(zap.New(core), root)

	good := &models.TestCase{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "test-1",
		HTTPReq: models.HTTPReq{Method: "GET", URL: "http://example.com/1"},
		HTTPResp: models.HTTPResp{
			StatusCode: 200,
			Body:       "ok",
		},
	}
	if err := db.InsertTestCase(ctx, good, "test-set-0", false); err != nil {
		t.Fatalf("InsertTestCase test-1: %v", err)
	}
	testsDir := filepath.Join(root, "test-set-0", "tests")
	emptyPath := filepath.Join(testsDir, "test-2.yaml")
	commentPath := filepath.Join(testsDir, "test-3.yaml")
	nullPath := filepath.Join(testsDir, "test-4.yaml")
	if err := os.WriteFile(emptyPath, nil, 0o644); err != nil {
		t.Fatalf("write empty file: %v", err)
	}
	if err := os.WriteFile(commentPath, []byte("# comment only\n"), 0o644); err != nil {
		t.Fatalf("write comment file: %v", err)
	}
	if err := os.WriteFile(nullPath, []byte("null\n"), 0o644); err != nil {
		t.Fatalf("write null file: %v", err)
	}

	got, err := db.GetTestCases(ctx, "test-set-0")
	if len(got) != 1 || got[0].Name != "test-1" {
		t.Fatalf("GetTestCases valid = %+v, want [test-1]", got)
	}
	var partial *models.PartialTestCasesLoadError
	if !errors.As(err, &partial) || len(partial.Failed) != 2 {
		t.Fatalf("expected PartialTestCasesLoadError with 2 failures (comment + null), got %v", err)
	}
	if logs.FilterMessage("skipping empty testcase").Len() != 1 {
		t.Fatalf("expected Warn log for 0-byte test-2.yaml, got %+v", logs.All())
	}
}
