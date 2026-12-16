package models

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"gopkg.in/yaml.v3"
)

// The failed assertions survive the report's trip: written as YAML, read back
// and uploaded as JSON. A result with none writes no failed_assertions key.
func TestResultFailedAssertionsRoundTrip(t *testing.T) {
	failed := []FailedAssertion{
		{Type: HeaderEqual, Key: "X-Request-Id"},
		{Type: JsonContains},
		{Type: StatusCode},
	}
	report := TestReport{Name: "report-1", Tests: []TestResult{{
		Name:   "test-1",
		Status: TestStatusFailed,
		Result: Result{FailedAssertions: failed},
	}}}

	y, err := yaml.Marshal(&report)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(y), "failed_assertions:") || !strings.Contains(string(y), "key: X-Request-Id") {
		t.Fatalf("the YAML report does not carry the failed assertions:\n%s", y)
	}
	var read TestReport
	if err := yaml.Unmarshal(y, &read); err != nil {
		t.Fatal(err)
	}
	if got := read.Tests[0].Result.FailedAssertions; !reflect.DeepEqual(got, failed) {
		t.Fatalf("read back from YAML: %+v, want %+v", got, failed)
	}

	j, err := json.Marshal(read.Tests[0].Result)
	if err != nil {
		t.Fatal(err)
	}
	const wantJSON = `"failed_assertions":[{"type":"header_equal","key":"X-Request-Id"},{"type":"json_contains"},{"type":"status_code"}]`
	if !strings.Contains(string(j), wantJSON) {
		t.Fatalf("the uploaded JSON is %s, want it to hold %s", j, wantJSON)
	}
	var uploaded Result
	if err := json.Unmarshal(j, &uploaded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(uploaded.FailedAssertions, failed) {
		t.Fatalf("read back from JSON: %+v, want %+v", uploaded.FailedAssertions, failed)
	}

	b, err := bson.Marshal(Result{FailedAssertions: failed})
	if err != nil {
		t.Fatal(err)
	}
	var fromBSON Result
	if err := bson.Unmarshal(b, &fromBSON); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fromBSON.FailedAssertions, failed) {
		t.Fatalf("read back from BSON: %+v, want %+v", fromBSON.FailedAssertions, failed)
	}

	// None failed: nothing is written.
	for name, encode := range map[string]func(any) ([]byte, error){"json": json.Marshal, "yaml": yaml.Marshal} {
		out, err := encode(Result{})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(out), "failed_assertions") {
			t.Fatalf("%s: a result with no failed assertion wrote failed_assertions: %s", name, out)
		}
	}
	if out, err := bson.Marshal(Result{}); err != nil || strings.Contains(bson.Raw(out).String(), "failed_assertions") {
		t.Fatalf("bson: a result with no failed assertion wrote failed_assertions (err %v)", err)
	}
}
