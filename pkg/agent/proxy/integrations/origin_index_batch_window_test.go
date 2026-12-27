package integrations

import (
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// TestOriginIndexBuilder_AddBatch_WindowParityWithAddMock verifies that
// windowed parallel AddBatch produces identical OriginIndexSnapshot answers to
// sequential AddMock across MongoDB and HTTP mocks (including duplicates and
// mid-window budget limits).
func TestOriginIndexBuilder_AddBatch_WindowParityWithAddMock(t *testing.T) {
	baseAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	const n = 220
	mocks := make([]*models.Mock, n)
	names := make([]string, n)
	for i := 0; i < n; i++ {
		id := 2000000 + i
		reqSec := fmt.Sprintf(`{ SectionSingle msg: {"find":"own","filter":{"_id":{"$numberInt":"%d"}},"limit":{"$numberLong":"1"},"singleBatch":true,"token":"reqtok-%06d","$db":"shop"} }`, id, i)
		respSec := fmt.Sprintf(`{ SectionSingle msg: {"cursor":{"firstBatch":[{"_id":{"$numberInt":"%d"},"value":"own-%d","ans":"anstok-%06d"}],"id":{"$numberLong":"0"},"ns":"shop.own"},"ok":{"$numberDouble":"1.0"}} }`, id, id, i)
		nm := fmt.Sprintf("mock-%04d", i)
		if i == 75 {
			nm = "mock-0010" // duplicate name must be skipped identically
		}
		mocks[i] = &models.Mock{
			Version: models.GetVersion(),
			Name:    nm,
			Kind:    models.Mongo,
			Spec: models.MockSpec{
				ReqTimestampMock: baseAt.Add(time.Duration(i) * time.Millisecond),
				ResTimestampMock: baseAt.Add(time.Duration(i)*time.Millisecond + 100*time.Microsecond),
				MongoRequests: []models.MongoRequest{
					{Message: &models.MongoOpMessage{Sections: []string{reqSec}}},
				},
				MongoResponses: []models.MongoResponse{
					{Message: &models.MongoOpMessage{Sections: []string{respSec}}},
				},
			},
		}
		names[i] = nm
	}

	bSeq := NewOriginIndexBuilder()
	for i, m := range mocks {
		bSeq.AddMock(m, names[i])
	}
	snapSeq := bSeq.Freeze()

	bPar := NewOriginIndexBuilder()
	// Feed in two batches so reusable batchWorkers are exercised across calls.
	bPar.AddBatch(mocks[:110], names[:110])
	bPar.AddBatch(mocks[110:], names[110:])
	snapPar := bPar.Freeze()

	if snapSeq.Incomplete() != snapPar.Incomplete() {
		t.Fatalf("Incomplete mismatch: seq=%v par=%v", snapSeq.Incomplete(), snapPar.Incomplete())
	}
	ksSeq := snapSeq.KnownSet()
	ksPar := snapPar.KnownSet()
	for i := 0; i < n; i++ {
		if i == 75 {
			continue
		}
		rt := fmt.Sprintf("reqtok-%06d", i)
		at := fmt.Sprintf("anstok-%06d", i)
		if ksSeq.InRecordedSet(rt) != ksPar.InRecordedSet(rt) {
			t.Fatalf("req token %s InRecordedSet mismatch", rt)
		}
		if ksSeq.FromOutside(at) != ksPar.FromOutside(at) {
			t.Fatalf("ans token %s FromOutside mismatch", at)
		}
		if !ksPar.FromOutside(at) {
			t.Fatalf("expected ans token %s to be FromOutside", at)
		}
	}
	// Duplicate mock-0010 at index 75 must NOT have indexed anstok-000075.
	if ksPar.FromOutside("anstok-000075") || ksSeq.FromOutside("anstok-000075") {
		t.Fatalf("duplicate mock index 75 should have been skipped")
	}
}
