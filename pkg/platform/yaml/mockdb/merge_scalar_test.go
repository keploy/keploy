package mockdb

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestInsertMockRoundTripsLiteralMergeScalarInPlace(t *testing.T) {
	dir := t.TempDir()
	db := New(zap.NewNop(), dir, "")
	now := time.Now().UTC().Truncate(time.Second)

	m := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "mock-merge-key",
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"name": "Http",
				"type": "HTTP_CLIENT",
				"<<":   "meta-literal",
			},
			HTTPReq: &models.HTTPReq{
				Method:    models.Method("GET"),
				URL:       "http://example.test/api?%3C%3C=val",
				URLParams: map[string]string{"<<": "val"},
				Header:    map[string]string{"X-Op": "<<"},
				Timestamp: now,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "text/plain"},
				Body:       "<<",
				Timestamp:  now.Add(time.Millisecond),
			},
			ReqTimestampMock: now,
			ResTimestampMock: now.Add(time.Millisecond),
		},
	}

	if err := db.InsertMock(context.Background(), m, "test-set-0"); err != nil {
		t.Fatalf("InsertMock: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "test-set-0", "mocks.yaml"))
	if err != nil {
		t.Fatalf("ReadFile mocks.yaml: %v", err)
	}
	if !strings.Contains(string(raw), `"<<":`) {
		t.Fatalf("expected double-quoted merge key in mocks.yaml:\n%s", raw)
	}

	got, err := db.GetUnFilteredMocks(context.Background(), "test-set-0", time.Time{}, time.Time{}, nil, nil)
	if err != nil {
		t.Fatalf("GetUnFilteredMocks: %v\n%s", err, raw)
	}
	if len(got) != 1 {
		t.Fatalf("got %d mocks, want 1", len(got))
	}
	if got[0].Spec.HTTPReq.URLParams["<<"] != "val" {
		t.Errorf("URLParams[<<] = %q, want val", got[0].Spec.HTTPReq.URLParams["<<"])
	}
	if got[0].Spec.HTTPReq.Header["X-Op"] != "<<" {
		t.Errorf("Header[X-Op] = %q, want <<", got[0].Spec.HTTPReq.Header["X-Op"])
	}
	if got[0].Spec.HTTPResp.Body != "<<" {
		t.Errorf("Body = %q, want <<", got[0].Spec.HTTPResp.Body)
	}
	if got[0].Spec.Metadata["<<"] != "meta-literal" {
		t.Errorf("Metadata[<<] = %q, want meta-literal", got[0].Spec.Metadata["<<"])
	}
}
