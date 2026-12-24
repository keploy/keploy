package proxy

import (
	"net/http"
	"testing"
	"time"

	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestStrictHTTP_RealColdCacheTwoUsersAndPIIRelaxation(t *testing.T) {
	t0 := time.Now().UTC().Truncate(time.Second)
	recAt := t0.Add(-5 * time.Minute)
	h := httpint.New(zap.NewNop())

	// Real cold-cache store: mocks recorded ONLY in test-1 for Alice/Bob on
	// host-a and Alice on host-b, queried during test-2 through the HTTP wire decoder.
	mAlice := makeDynHTTPMock("cc-alice", http.MethodGet, "host-a.local", "/v1/catalog/item", "", "", `{"owner":"alice","host":"a"}`, recAt.Add(1*time.Second))
	mAlice.Spec.HTTPReq.Header["Authorization"] = "Bearer alice-tok"
	mBob := makeDynHTTPMock("cc-bob", http.MethodGet, "host-a.local", "/v1/catalog/item", "", "", `{"owner":"bob","host":"a"}`, recAt.Add(2*time.Second))
	mBob.Spec.HTTPReq.Header["Authorization"] = "Bearer bob-tok"
	mHostB := makeDynHTTPMock("cc-hostb", http.MethodGet, "host-b.local", "/v1/catalog/item", "", "", `{"owner":"alice","host":"b"}`, recAt.Add(3*time.Second))
	mHostB.Spec.HTTPReq.Header["Authorization"] = "Bearer alice-tok"
	mOther := makeDynHTTPMock("t2-only", http.MethodGet, "host-a.local", "/v1/health", "", "", `{"ok":true}`, recAt.Add(15*time.Second))

	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	for _, m := range []*models.Mock{mAlice, mBob, mHostB, mOther} {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}
	disk.Finalize()

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: recAt, End: recAt.Add(8 * time.Second)},
		{TestCase: "test-2", Start: recAt.Add(10 * time.Second), End: recAt.Add(20 * time.Second)},
	})
	mm.SetColdCacheSource(disk.RangeKeysMeta)
	mm.SetColdCacheOwners(map[string]string{
		mAlice.Name: "test-1",
		mBob.Name:   "test-1",
		mHostB.Name: "test-1",
		mOther.Name: "test-2",
	}, []string{"test-1", "test-2"}, nil, false)
	mm.SetMocksWithWindow([]*models.Mock{mOther}, nil, models.BaseTime, recAt.Add(time.Hour))
	mm.ServeExactTest("test-2", []*models.Mock{mOther})

	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "host-a.local", "/v1/catalog/item", "", "", map[string]string{"Authorization": "Bearer alice-tok"})); st != http.StatusOK || b != `{"owner":"alice","host":"a"}` {
		t.Fatalf("cold cache Alice host-a: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "host-a.local", "/v1/catalog/item", "", "", map[string]string{"Authorization": "Bearer bob-tok"})); st != http.StatusOK || b != `{"owner":"bob","host":"a"}` {
		t.Fatalf("cold cache Bob host-a: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "host-a.local", "/v1/catalog/item", "", "", map[string]string{"Authorization": "Bearer carol-tok"})); st == http.StatusOK {
		t.Fatalf("cold cache Carol must be refused, got 200 body=%q", b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "host-b.local", "/v1/catalog/item", "", "", map[string]string{"Authorization": "Bearer alice-tok"})); st != http.StatusOK || b != `{"owner":"alice","host":"b"}` {
		t.Fatalf("cold cache Alice host-b: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "host-c.local", "/v1/catalog/item", "", "", map[string]string{"Authorization": "Bearer alice-tok"})); st == http.StatusOK {
		t.Fatalf("cold cache host-c must be refused, got 200 body=%q", b)
	}

	// Real S23 PII-masked answer relaxation through MockManager.
	mPII := makeDynHTTPMock("pii-1", http.MethodGet, "api.local", "/v1/user", "", "", `{"email":"masked@example.com"}`, recAt)
	mPII.Spec.Metadata["keployPII"] = "v1:hash"
	mPII.Spec.Metadata[models.PIIFieldsMetadataKey] = "resp.body.email"
	mNext := makeDynHTTPMock("pii-2", http.MethodPost, "api.local", "/v1/submit", "application/json", `{"email":"masked@example.com","tier":"gold"}`, `{"saved":true}`, recAt.Add(time.Second))
	mmPII := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mmPII.Close)
	mmPII.ResetForReplaySession()
	mmPII.ArmSetFence()
	mmPII.SetMocksWithWindow([]*models.Mock{mPII, mNext}, nil, models.BaseTime, recAt.Add(time.Hour))
	mmPII.ServeExactTest("test-pii", []*models.Mock{mPII, mNext})
	if st, _, _ := sendDynamicRawHTTP(t, h, mmPII, makeRawReq(http.MethodGet, "api.local", "/v1/user", "", "", nil)); st != http.StatusOK {
		t.Fatalf("PII mock call 1 must serve 200, got %d", st)
	}
	if !mmPII.ExactMatchingSuppressed() {
		t.Fatalf("serving a keployPII mock must arm ExactMatchingSuppressed() on MockManager")
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmPII, makeRawReq(http.MethodPost, "api.local", "/v1/submit", "application/json", `{"email":"live@example.com","tier":"silver"}`, nil)); st != http.StatusOK || b != `{"saved":true}` {
		t.Fatalf("follow-up call after PII-masked answer must relax to released selection: status=%d body=%q", st, b)
	}
}
