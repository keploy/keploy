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

	// Masked answer never disables exact matching; delivered fake values are
	// handled via bounded delivered-fake / own-unused-same-shape matching while
	// unrelated different values stay refused or bounded to the open test.
	mPII := makeDynHTTPMock("pii-1", http.MethodGet, "api.local", "/v1/user", "", "", `{"email":"masked@example.com"}`, recAt)
	mPII.Spec.Metadata["keployPII"] = "v1:hash"
	mPII.Spec.Metadata[models.PIIFieldsMetadataKey] = "resp.body.email"
	mPII.Noise = []string{`^masked@example\.com$`}
	mNext := makeDynHTTPMock("pii-2", http.MethodPost, "api.local", "/v1/submit", "application/json", `{"email":"orig@corp.com","tier":"gold"}`, `{"saved":true}`, recAt.Add(time.Second))
	mmPII := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mmPII.Close)
	mmPII.ResetForReplaySession()
	mmPII.ArmSetFence()
	mmPII.SetMocksWithWindow([]*models.Mock{mPII, mNext}, nil, models.BaseTime, recAt.Add(time.Hour))
	mmPII.ServeExactTest("test-pii", []*models.Mock{mPII, mNext})
	if st, _, _ := sendDynamicRawHTTP(t, h, mmPII, makeRawReq(http.MethodGet, "api.local", "/v1/user", "", "", nil)); st != http.StatusOK {
		t.Fatalf("PII mock call 1 must serve 200, got %d", st)
	}
	if mmPII.ExactMatchingSuppressed() || !mmPII.ExactMatchingArmed() {
		t.Fatalf("serving a masked answer must keep ExactMatchingArmed=true and ExactMatchingSuppressed=false")
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmPII, makeRawReq(http.MethodPost, "api.local", "/v1/submit", "application/json", `{"email":"masked@example.com","tier":"gold"}`, nil)); st != http.StatusOK || b != `{"saved":true}` {
		t.Fatalf("follow-up call carrying delivered fake email must serve own recording: status=%d body=%q", st, b)
	}
}

func TestStrictHTTP_ColdCacheRefusesPersonDiffAndAllowsColdCacheRead(t *testing.T) {
	t0 := time.Now().UTC().Truncate(time.Second)
	recAt := t0.Add(-5 * time.Minute)
	h := httpint.New(zap.NewNop())

	// Row 126 four-kinds.sh shape:
	// - person read: test-1 recorded alice/db & user:alice, test-2 recorded bob/db & user:bob.
	//   Sending bob/db or user:bob inside test-1 must refuse (502), never serve test-2.
	// - coldcache read: test-1 recorded alice/5, test-2 recorded alice/7.
	//   Sending alice/7 inside test-1 must serve test-2's equal recording (200).
	mPersonSlashT1 := makeDynHTTPMock("p-slash-t1", http.MethodGet, "slot.local", "/person_read_1?team=core&slot=alice%2Fdb", "", "", `{"name":"N-alice/db"}`, recAt.Add(1*time.Second))
	mPersonSlashT2 := makeDynHTTPMock("p-slash-t2", http.MethodGet, "slot.local", "/person_read_1?team=core&slot=bob%2Fdb", "", "", `{"name":"N-bob/db"}`, recAt.Add(11*time.Second))
	mPersonColonT1 := makeDynHTTPMock("p-colon-t1", http.MethodGet, "slot.local", "/person_read_2?team=core&slot=user%3Aalice", "", "", `{"name":"N-user:alice"}`, recAt.Add(2*time.Second))
	mPersonColonT2 := makeDynHTTPMock("p-colon-t2", http.MethodGet, "slot.local", "/person_read_2?team=core&slot=user%3Abob", "", "", `{"name":"N-user:bob"}`, recAt.Add(12*time.Second))
	mColdT1 := makeDynHTTPMock("cc-t1", http.MethodGet, "slot.local", "/coldcache_read_1?team=core&slot=alice%2F5", "", "", `{"name":"N-alice/5"}`, recAt.Add(3*time.Second))
	mColdT2 := makeDynHTTPMock("cc-t2", http.MethodGet, "slot.local", "/coldcache_read_1?team=core&slot=alice%2F7", "", "", `{"name":"N-alice/7"}`, recAt.Add(13*time.Second))

	allMocks := []*models.Mock{mPersonSlashT1, mPersonSlashT2, mPersonColonT1, mPersonColonT2, mColdT1, mColdT2}
	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	for _, m := range allMocks {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}
	disk.Finalize()

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: recAt, End: recAt.Add(8 * time.Second)},
		{TestCase: "test-2", Start: recAt.Add(10 * time.Second), End: recAt.Add(20 * time.Second)},
	})
	mm.SetColdCacheSource(disk.RangeKeysMeta)
	mm.SetColdCacheOwners(map[string]string{
		mPersonSlashT1.Name: "test-1",
		mPersonSlashT2.Name: "test-2",
		mPersonColonT1.Name: "test-1",
		mPersonColonT2.Name: "test-2",
		mColdT1.Name:        "test-1",
		mColdT2.Name:        "test-2",
	}, []string{"test-1", "test-2"}, nil, false)
	wireRecordedAllForTest(mm, allMocks)
	t1Mocks := []*models.Mock{mPersonSlashT1, mPersonColonT1, mColdT1}
	mm.SetMocksWithWindow(t1Mocks, nil, models.BaseTime, recAt.Add(time.Hour))
	mm.ServeExactTest("test-1", t1Mocks)

	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "slot.local", "/person_read_1?team=core&slot=bob%2Fdb", "", "", nil)); st != http.StatusBadGateway {
		t.Fatalf("person read alice/db -> bob/db must refuse 502 (never serve test-2), got %d %q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "slot.local", "/person_read_2?team=core&slot=user%3Abob", "", "", nil)); st != http.StatusBadGateway {
		t.Fatalf("person read user:alice -> user:bob must refuse 502 (never serve test-2), got %d %q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "slot.local", "/coldcache_read_1?team=core&slot=alice%2F7", "", "", nil)); st != http.StatusOK || b != `{"name":"N-alice/7"}` {
		t.Fatalf("coldcache read alice/5 -> alice/7 must serve test-2 (200), got %d %q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "slot.local", "/coldcache_read_1?team=core&slot=alice%2F5", "", "", nil)); st != http.StatusOK || b != `{"name":"N-alice/5"}` {
		t.Fatalf("coldcache read own alice/5 must serve test-1 (200), got %d %q", st, b)
	}
}
