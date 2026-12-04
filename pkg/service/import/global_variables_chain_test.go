package postmanimport

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
)

func postmanVars(kv ...string) []map[string]interface{} {
	vars := make([]map[string]interface{}, 0, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		vars = append(vars, map[string]interface{}{"key": kv[i], "value": kv[i+1]})
	}
	return vars
}

// A variable that refers to a variable that refers to another has to resolve
// fully, whatever order Go walks the map in.
func TestExtractGlobalVariablesResolvesChains(t *testing.T) {
	pi := NewPostmanImporter(context.Background(), zap.NewNop())
	vars := postmanVars(
		"a", "{{b}}/a",
		"b", "{{c}}/b",
		"c", "{{d}}/c",
		"d", "root",
	)
	want := map[string]string{
		"a": "root/c/b/a",
		"b": "root/c/b",
		"c": "root/c",
		"d": "root",
	}

	for run := 0; run < 100; run++ {
		got := pi.extractGlobalVariables(vars)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("run %d: got %v, want %v", run, got, want)
		}
	}
}

// A reference that closes a cycle must be left unresolved instead of being
// followed forever.
func TestExtractGlobalVariablesLeavesCycles(t *testing.T) {
	pi := NewPostmanImporter(context.Background(), zap.NewNop())
	done := make(chan map[string]string, 1)
	go func() {
		done <- pi.extractGlobalVariables(postmanVars(
			"a", "{{b}}",
			"b", "{{a}}",
			"self", "{{self}}",
			"unknown", "{{nope}}",
		))
	}()

	var got map[string]string
	select {
	case got = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("extractGlobalVariables did not finish: a cycle was followed")
	}

	for _, key := range []string{"a", "b", "self", "unknown"} {
		if !strings.Contains(got[key], "{{") {
			t.Errorf("%s = %q, want its unresolved reference left as written", key, got[key])
		}
	}
}
