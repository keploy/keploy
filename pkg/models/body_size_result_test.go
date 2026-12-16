package models

import (
	"encoding/json"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"gopkg.in/yaml.v3"
)

// A result whose body size was never compared (a gRPC result, an HTTP body
// the recording kept) is written with no body_size_result: written as
// {"normal": false, "expected": 0, "actual": 0} it read as a body size that
// did not match. One that was compared is written whatever it holds.
func TestResultWritesBodySizeOnlyWhenCompared(t *testing.T) {
	encoders := map[string]func(any) ([]byte, error){
		"json": json.Marshal,
		"bson": bson.Marshal,
		"yaml": yaml.Marshal,
	}
	for name, encode := range encoders {
		for _, r := range []struct {
			what  string
			value IntResult
			want  bool
		}{
			{"never compared", IntResult{}, true},
			{"sizes that differ", IntResult{Expected: 2 << 20, Actual: 3 << 20}, false},
			{"sizes that match", IntResult{Normal: true, Expected: 2 << 20, Actual: 2 << 20}, false},
		} {
			for _, v := range []any{Result{BodySizeResult: r.value}, RespCompare{BodySizeResult: r.value}} {
				b, err := encode(v)
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				out := string(b)
				if name == "bson" {
					out = bson.Raw(b).String()
				}
				if omitted := !strings.Contains(out, "body_size_result"); omitted != r.want {
					t.Fatalf("%s, %T, body size %s: body_size_result omitted=%v, want %v:\n%s", name, v, r.what, omitted, r.want, out)
				}
			}
		}
	}
}
