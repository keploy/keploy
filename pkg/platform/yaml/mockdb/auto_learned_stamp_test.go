package mockdb

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestPersistMockNoise_RoundTripsPerFieldAutoLearnedStamp(t *testing.T) {
	dir := t.TempDir()
	setID := "test-set-0"
	if err := os.MkdirAll(filepath.Join(dir, setID), 0o755); err != nil {
		t.Fatal(err)
	}
	ys := New(zap.NewNop(), dir, "")

	orig := &models.Mock{
		Version: models.GetVersion(),
		Name:    "mock-0",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"name": "Http", "type": "mocks"},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("POST"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://svc/orders",
				Body:       `{"customer":"acme","region":"eu"}`,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       `{"ok":true}`,
			},
			ReqBodyNoise: map[string][]string{"body.customer": {}},
		},
	}
	if err := ys.InsertMock(context.Background(), orig, setID); err != nil {
		t.Fatalf("InsertMock: %v", err)
	}

	cloned := mocknoise.CloneWithLearnedNoise(orig, map[string][]string{"body.region": {}})
	states := map[string]models.MockState{
		"mock-0": {
			Name:             "mock-0",
			Kind:             models.HTTP,
			Usage:            models.Updated,
			ReqBodyNoise:     cloned.Spec.ReqBodyNoise,
			AutoLearnedNoise: cloned.Spec.Metadata[models.AutoLearnedNoiseMetaKey],
		},
	}
	if err := ys.PersistMockNoise(context.Background(), setID, states); err != nil {
		t.Fatalf("PersistMockNoise: %v", err)
	}

	reloaded, err := ys.GetUnFilteredMocks(context.Background(), setID, orig.Spec.ReqTimestampMock, orig.Spec.ResTimestampMock, nil, nil)
	if err != nil {
		t.Fatalf("GetUnFilteredMocks: %v", err)
	}
	if len(reloaded) != 1 {
		t.Fatalf("want 1 reloaded mock, got %d", len(reloaded))
	}
	got := reloaded[0]
	if !mocknoise.HasStampedAutoLearnedNoise(got, "body.region") {
		t.Fatalf("reloaded mock lost per-field auto-learned stamp on body.region: meta=%v rbn=%v", got.Spec.Metadata, got.Spec.ReqBodyNoise)
	}
	if mocknoise.HasStampedAutoLearnedNoise(got, "body.customer") {
		t.Fatalf("reloaded mock MUST NOT stamp legacy unstamped body.customer: meta=%v", got.Spec.Metadata)
	}
}
