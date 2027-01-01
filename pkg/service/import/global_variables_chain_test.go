package postmanimport

import (
	"context"
	"reflect"
	"testing"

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

// A reference that closes a cycle is left exactly as written, and the variables
// on the cycle keep their recorded text instead of growing or swapping.
func TestExtractGlobalVariablesLeavesCycles(t *testing.T) {
	pi := NewPostmanImporter(context.Background(), zap.NewNop())

	cases := []struct {
		name string
		kv   []string
		want map[string]string
	}{
		{
			name: "two step cycle keeps both values as written",
			kv:   []string{"a", "{{b}}", "b", "{{a}}"},
			want: map[string]string{"a": "{{b}}", "b": "{{a}}"},
		},
		{
			name: "self reference with a prefix",
			kv:   []string{"a", "x{{a}}"},
			want: map[string]string{"a": "x{{a}}"},
		},
		{
			name: "doubled self reference does not grow",
			kv:   []string{"a", "{{a}}{{a}}"},
			want: map[string]string{"a": "{{a}}{{a}}"},
		},
		{
			name: "prefix into a cycle",
			kv:   []string{"a", "/v1{{b}}", "b", "{{a}}"},
			want: map[string]string{"a": "/v1{{b}}", "b": "{{a}}"},
		},
		{
			name: "unknown reference is kept",
			kv:   []string{"a", "{{nope}}"},
			want: map[string]string{"a": "{{nope}}"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := pi.extractGlobalVariables(postmanVars(c.kv...))
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}
