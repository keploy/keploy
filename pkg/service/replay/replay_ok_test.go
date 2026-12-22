package replay

import (
	"testing"

	"go.uber.org/zap"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
)

// --schema-match compares responses by their JSON schema: a changed value, an
// added field, or a reorder of same-shaped elements passes, while a missing
// field or type change fails.
func TestSchemaMatchComparesSchema(t *testing.T) {
	expected := func() *models.TestCase {
		return &models.TestCase{Name: "get-items", HTTPResp: models.HTTPResp{
			StatusCode: 200,
			Header:     map[string]string{"Content-Type": "application/json"},
			Body:       `{"total":2,"items":[{"id":1,"name":"a"},{"id":2,"name":"b"}]}`,
		}}
	}
	for _, tc := range []struct {
		name, body string
		wantPass   bool
	}{
		{"a value that changed", `{"total":3,"items":[{"id":1,"name":"a"},{"id":2,"name":"b"}]}`, true},
		{"a field that was added", `{"total":2,"items":[{"id":1,"name":"a"},{"id":2,"name":"b"}],"next":"x"}`, true},
		{"a reorder of same-shaped elements", `{"total":2,"items":[{"id":2,"name":"b"},{"id":1,"name":"a"}]}`, true},
		{"a field that was removed", `{"items":[{"id":1,"name":"a"},{"id":2,"name":"b"}]}`, false},
		{"a type that changed", `{"total":"two","items":[{"id":1,"name":"a"},{"id":2,"name":"b"}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Test.SchemaMatch = true
			actual := func() *models.HTTPResp {
				return &models.HTTPResp{StatusCode: 200, Header: map[string]string{"Content-Type": "application/json"}, Body: tc.body}
			}

			r := &Replayer{logger: zap.NewNop(), config: cfg}
			for _, compare := range []func() bool{
				func() bool { pass, _ := r.compareHTTPResp(expected(), actual(), "set", false); return pass },
				func() bool { pass, _ := r.compareHTTPRespForReplay(expected(), actual(), "set", true); return pass },
			} {
				if got := compare(); got != tc.wantPass {
					t.Fatalf("--schema-match returned %v, want %v", got, tc.wantPass)
				}
			}
		})
	}
}
