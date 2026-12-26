package contract

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/matcher/schema"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestNullBodyKeepsItsContractVerdict scores contracts generated from a null
// response body against each other shape a body can take. A null does not say
// what type the endpoint returns, so writing it as a nullable string must not
// fail a check that a null passed when it was written as a bare object, nor
// pass one that failed.
func TestNullBodyKeepsItsContractVerdict(t *testing.T) {
	generate := func(respBody string) models.OpenAPI {
		doc, err := (&contract{}).HTTPDocToOpenAPI(zap.NewNop(), httpDocWith("POST", `{"q":1}`, respBody))
		require.NoError(t, err)
		return doc
	}
	// released is a contract as keploy releases wrote it for a null body.
	released := generate(`null`)
	for _, item := range released.Paths {
		for code, resp := range item.Post.Responses {
			resp.Content = map[string]models.MediaType{"application/json": {Schema: models.Schema{Type: "object"}}}
			item.Post.Responses[code] = resp
		}
	}

	for _, tt := range []struct {
		name       string
		mock, test models.OpenAPI
		want       float64
	}{
		{"null and null", generate(`null`), generate(`null`), 1},
		{"released null and null", released, generate(`null`), 1},
		{"null and released null", generate(`null`), released, 1},
		{"null mock, object test", generate(`null`), generate(`{"id":1}`), 1},
		{"null mock, empty object test", generate(`null`), generate(`{}`), 1},
		{"null mock, no body in the test", generate(`null`), generate(``), 1},
		{"no body in the mock, null test", generate(``), generate(`null`), 1},
		{"object mock, null test", generate(`{"id":1}`), generate(`null`), 0},
		{"string mock, null test", generate(`"x"`), generate(`null`), 0},
		{"null mock, string test", generate(`null`), generate(`"x"`), 0},
		{"array mock, null test", generate(`[1]`), generate(`null`), 0},
		{"null mock, array test", generate(`null`), generate(`[1]`), 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			score, pass, err := schema.Match(tt.mock, tt.test, "test-set-0", "mock-set-0", zap.NewNop(), models.IdentifyMode)
			require.NoError(t, err)
			require.True(t, pass, "the test reaches the mock's endpoint, so it is a candidate")
			require.Equal(t, tt.want, score)
		})
	}
}
