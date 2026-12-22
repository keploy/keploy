package models

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// The recorder's mark that a test needed a live connection travels on the
// agent's test-case stream as JSON, written as the test case itself or, for a
// body that is not UTF-8, as its body objects (TestCaseJSON): both carry it
// under live_connection, and a test case without it writes no such key.
// Mutation: drop the field's json tag or its omitempty and a row fails.
func TestTheLiveConnectionMarkRidesATestCasesJSON(t *testing.T) {
	use := &LiveConnectionUse{Kind: LiveConnectionReverseHTTP1, Link: LiveLinkContent, Path: "POST /hooks/sync"}
	for _, row := range []struct {
		name string
		mark *LiveConnectionUse
		body string
	}{
		{"marked", use, "{}"},
		{"marked, body objects", use, "\x1f\x8b\x08\x00"},
		{"unmarked", nil, "{}"},
	} {
		t.Run(row.name, func(t *testing.T) {
			tc := &TestCase{Kind: HTTP, Name: "test-1", HTTPReq: HTTPReq{Method: "POST", Body: row.body}, LiveConnection: row.mark}
			data, err := json.Marshal(TestCaseJSON(tc, true))
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(string(data), `"live_connection"`); got != (row.mark != nil) {
				t.Fatalf("the JSON holds live_connection: %v; want %v: %s", got, row.mark != nil, data)
			}
			var back TestCase
			if err := json.Unmarshal(data, &back); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(back.LiveConnection, row.mark) {
				t.Fatalf("read back %+v; want %+v", back.LiveConnection, row.mark)
			}
		})
	}
}
