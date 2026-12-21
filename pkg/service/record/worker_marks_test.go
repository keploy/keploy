package record

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/mapdb"
	"go.uber.org/zap"
)

// jwksRule is a user's rule for the app's JWKS fetch.
var jwksRule = models.WorkerMockRule{ID: "jwks", Kind: "Http", Match: map[string]string{"method": "GET", "path": "/.well-known/jwks.json"}}

func recordedHTTP(name, method, url string, at time.Time) *models.Mock {
	return &models.Mock{Name: name, Kind: models.HTTP, Spec: models.MockSpec{
		HTTPReq:          &models.HTTPReq{Method: models.Method(method), URL: url},
		ReqTimestampMock: at, ResTimestampMock: at.Add(time.Millisecond),
	}}
}

// In proven mode (now the sole default), worker-mock rules are not applied at
// record time because proven mode places the worker scope by its own rules.
func TestWorkerMarksDisabledInProvenMode(t *testing.T) {
	db := mapdb.New(zap.NewNop(), t.TempDir(), "mappings")
	if newWorkerMarks(nil, db, zap.NewNop()) != nil {
		t.Fatal("marks without rules")
	}
	if newWorkerMarks([]models.WorkerMockRule{jwksRule}, db, zap.NewNop()) != nil {
		t.Fatal("marks in proven mode, which places the worker scope itself")
	}
	var none *workerMarks
	none.add(recordedHTTP("m", "GET", "http://a/b", time.Now()))
	none.flush(context.Background(), db, "set-0", true)
	none.lost("set-0", "x")
}
