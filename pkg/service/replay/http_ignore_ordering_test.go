package replay

import (
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestReplayHTTPCompare_IgnoreOrderingBothWays exercises both HTTP matcher call
// sites in Replayer (compareHTTPResp and compareHTTPRespForReplay) with an
// out-of-order JSON array response, proving that config.Test.IgnoreOrdering
// controls array-order sensitivity in both directions (true -> PASS,
// false -> FAIL).
func TestReplayHTTPCompare_IgnoreOrderingBothWays(t *testing.T) {
	tc := &models.TestCase{
		Name: "test-http-array-order",
		HTTPReq: models.HTTPReq{
			Method: "GET",
			URL:    "http://localhost:8080/items",
		},
		HTTPResp: models.HTTPResp{
			StatusCode: 200,
			Header:     map[string]string{"Content-Type": "application/json"},
			Body:       `{"items":[{"id":1,"name":"alpha"},{"id":2,"name":"beta"}]}`,
		},
	}
	reordered := &models.HTTPResp{
		StatusCode: 200,
		Header:     map[string]string{"Content-Type": "application/json"},
		Body:       `{"items":[{"id":2,"name":"beta"},{"id":1,"name":"alpha"}]}`,
	}

	for _, ignoreOrdering := range []bool{true, false} {
		name := "ignoreOrdering=true"
		if !ignoreOrdering {
			name = "ignoreOrdering=false"
		}
		t.Run(name, func(t *testing.T) {
			cfg := config.New()
			cfg.Test.IgnoreOrdering = ignoreOrdering
			r := &Replayer{
				logger: zap.NewNop(),
				config: cfg,
			}

			pass1, _ := r.compareHTTPResp(tc, reordered, "test-set-0", false)
			if pass1 != ignoreOrdering {
				t.Fatalf("compareHTTPResp(ignoreOrdering=%v) = %v, want %v", ignoreOrdering, pass1, ignoreOrdering)
			}

			pass2, _ := r.compareHTTPRespForReplay(tc, reordered, "test-set-0", false)
			if pass2 != ignoreOrdering {
				t.Fatalf("compareHTTPRespForReplay(ignoreOrdering=%v) = %v, want %v", ignoreOrdering, pass2, ignoreOrdering)
			}
		})
	}
}
