package mapdb

import (
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func goldenMapping() *models.Mapping {
	at := time.Date(2026, 10, 22, 9, 0, 0, 123456000, time.UTC)
	entry := func(name, kind string, ms int) models.MockEntry {
		req := at.Add(time.Duration(ms) * time.Millisecond)
		return models.MockEntry{Name: name, Kind: kind, Timestamp: req.Unix(),
			ReqTimestampMock: models.FormatMockTimestamp(req), ResTimestampMock: models.FormatMockTimestamp(req.Add(time.Millisecond))}
	}
	worker := entry("mock-2", "SQS", 10)
	placed := entry("mock-5", "SQS", 2050)
	placed.Place = "post-url-1"
	return &models.Mapping{
		Version:   string(models.V1Beta1),
		Kind:      models.MappingKind,
		TestSetID: "test-set-0",
		TestCases: []models.MappedTestCase{
			{ID: "post-url-0", Mocks: []models.MockEntry{entry("mock-3", "Mongo", 1010)}},
			{ID: "post-url-1", Mocks: []models.MockEntry{entry("mock-6", "Mongo", 2010), entry("mock-7", "Mongo", 2020)}},
		},
		Startup: []models.MockEntry{entry("mock-0", "Mongo", 1)},
		Worker:  []models.MockEntry{worker, placed},
	}
}
