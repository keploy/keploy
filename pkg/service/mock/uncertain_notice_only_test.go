package mock

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

func TestConsumedReadsIgnoresNoticeOnlyCarriers(t *testing.T) {
	var cr consumedReads
	cr.add([]models.MockState{
		{Name: "mock-1", Usage: models.Deleted},
		{Name: "mock-1", Usage: models.Updated, NoticeOnly: true},
		{Name: "", Usage: models.Updated, NoticeOnly: true},
	})
	if len(cr.states) != 1 || cr.states[0].Name != "mock-1" || cr.states[0].Usage != models.Deleted {
		t.Fatalf("consumedReads must ignore NoticeOnly carriers without overwriting real state: got %+v", cr.states)
	}
}
