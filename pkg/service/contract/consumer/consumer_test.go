package consumer

import (
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestValidateMockAgainstTestsSortsReportKeys(t *testing.T) {
	s := &consumer{logger: zap.NewNop(), config: &config.Config{}}
	scores := map[string]map[string]map[string]models.SchemaInfo{
		"z-service": {
			"z-set": {
				"z-mock": {Score: 1, Data: models.OpenAPI{Info: models.Info{Title: "z-mock"}}},
				"a-mock": {Score: 1, Data: models.OpenAPI{Info: models.Info{Title: "a-mock"}}},
			},
			"a-set": {},
		},
		"a-service": {"a-set": {}},
	}

	summary, err := s.ValidateMockAgainstTests(scores, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := summary.ServicesSummary[0].Service; got != "a-service" {
		t.Fatalf("first service = %q, want a-service", got)
	}
	if got := summary.ServicesSummary[1].Service; got != "z-service" {
		t.Fatalf("second service = %q, want z-service", got)
	}
	status := summary.ServicesSummary[1].TestSets["z-set"]
	if len(status.Passed) != 2 || status.Passed[0] != "a-mock" || status.Passed[1] != "z-mock" {
		t.Fatalf("passed mocks = %#v, want sorted titles", status.Passed)
	}
}
