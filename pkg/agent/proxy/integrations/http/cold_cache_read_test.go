package http

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type stubColdCacheMemDb struct {
	integrations.MockMemDb
	pool      integrations.ColdCacheSet
	poolOK    bool
	recorded  []string
	poolCalls int
	lastKeys  []string
}

func (s *stubColdCacheMemDb) GetFilteredMocks() ([]*models.Mock, error)   { return nil, nil }
func (s *stubColdCacheMemDb) GetUnFilteredMocks() ([]*models.Mock, error) { return nil, nil }
func (s *stubColdCacheMemDb) UpdateUnFilteredMock(_, _ *models.Mock) bool { return false }
func (s *stubColdCacheMemDb) DeleteFilteredMock(_ models.Mock) bool       { return false }
func (s *stubColdCacheMemDb) DeleteUnFilteredMock(_ models.Mock) bool     { return false }
func (s *stubColdCacheMemDb) ColdCacheReadPool(_ models.Kind, keys []string) (integrations.ColdCacheSet, bool) {
	s.poolCalls++
	s.lastKeys = append([]string(nil), keys...)
	return s.pool, s.poolOK
}
func (s *stubColdCacheMemDb) RecordColdCacheRead(_ models.Kind, callShape, ownerTest, mockName string) bool {
	s.recorded = append(s.recorded, callShape+"|"+ownerTest+"|"+mockName)
	return len(s.recorded) == 1
}

func TestColdCacheReadHelper_TwoUsersTwoHostsAndWriteGuard(t *testing.T) {
	t0 := time.Now().UTC().Truncate(time.Second)
	makeMock := func(name, method, host, path, auth, resp string) *models.Mock {
		hdr := map[string]string{"Host": host, "User-Agent": "Go-http-client/1.1"}
		if auth != "" {
			hdr["Authorization"] = auth
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "HttpClient"},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method(method),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        "http://" + host + path,
					Header:     hdr,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       resp,
				},
				ReqTimestampMock: t0,
				ResTimestampMock: t0.Add(time.Millisecond),
			},
		}
	}

	// Verify strict identity/credential header equality (two users, masked
	// credentials, missing credentials, and tenant headers never cross-serve).
	aliceRec := map[string]string{"Host": "svc-a.local", "Authorization": "Bearer alice-token", "Cookie": "sid=alice"}
	aliceLive := http.Header{"Host": {"svc-a.local"}, "User-Agent": {"Go-http-client/1.1"}, "Authorization": {"Bearer alice-token"}, "Cookie": {"sid=alice"}}
	bobLive := http.Header{"Host": {"svc-a.local"}, "User-Agent": {"Go-http-client/1.1"}, "Authorization": {"Bearer bob-token"}, "Cookie": {"sid=bob"}}
	noAuthLive := http.Header{"Host": {"svc-a.local"}, "User-Agent": {"Go-http-client/1.1"}}
	maskedRec := map[string]string{"Host": "svc-a.local", "Authorization": "[REDACTED]"}

	if !coldCacheCredentialHeadersEqual(aliceRec, aliceLive) {
		t.Fatalf("identical alice credentials must match")
	}
	if coldCacheCredentialHeadersEqual(aliceRec, bobLive) {
		t.Fatalf("alice and bob credentials must never match in cold cache")
	}
	if coldCacheCredentialHeadersEqual(aliceRec, noAuthLive) {
		t.Fatalf("authenticated recording must never answer unauthenticated call")
	}
	if coldCacheCredentialHeadersEqual(maskedRec, aliceLive) {
		t.Fatalf("redacted credential must never match live bearer token in cold cache")
	}
	for _, hdr := range []string{"X-User", "X-Forwarded-User", "X-Remote-User", "X-Tenant"} {
		recHdr := map[string]string{hdr: "alice"}
		liveSame := http.Header{hdr: {"alice"}}
		liveDiff := http.Header{hdr: {"bob"}}
		if !coldCacheCredentialHeadersEqual(recHdr, liveSame) {
			t.Fatalf("identical %s must match in cold cache", hdr)
		}
		if coldCacheCredentialHeadersEqual(recHdr, liveDiff) {
			t.Fatalf("different %s must never match in cold cache", hdr)
		}
	}

	// Verify tryColdCacheRead refuses POST writes before consulting pool.
	h := &HTTP{Logger: zap.NewNop()}
	u, _ := url.Parse("http://svc-a.local/v1/config")
	postReq := &req{method: http.MethodPost, url: u, header: aliceLive}
	db := &stubColdCacheMemDb{
		poolOK: true,
		pool: integrations.ColdCacheSet{
			Candidates: []integrations.ColdCacheCandidate{{
				Name:      "m-alice-post",
				OwnerTest: "tc-1",
				Load: func() (*models.Mock, error) {
					return makeMock("m-alice-post", http.MethodPost, "svc-a.local", "/v1/config", "Bearer alice-token", `{"ok":1}`), nil
				},
			}},
		},
	}
	if got, ok := h.tryColdCacheRead(context.Background(), postReq, nil, db, nil, nil, nil, nil, nil, nil); ok || got != nil || db.poolCalls != 0 {
		t.Fatalf("POST write must never consult cold-cache pool: ok=%v poolCalls=%d", ok, db.poolCalls)
	}

	// Verify tryColdCacheRead refuses exhausted stateful walk / moved round / load error.
	getReq := &req{method: http.MethodGet, url: u, header: aliceLive}
	if got, ok := h.tryColdCacheRead(context.Background(), getReq, nil, db, nil, nil, nil, &matchDiag{answered: &answeredSequence{}}, nil, nil); ok || got != nil {
		t.Fatalf("exhausted stateful walk must not use cold cache")
	}
	if got, ok := h.tryColdCacheRead(context.Background(), getReq, nil, db, nil, nil, nil, nil, &learnMiss{moved: true}, nil); ok || got != nil {
		t.Fatalf("moved round must not use cold cache")
	}
	if coldCacheMissAllowsLookup(&learnMiss{closest: &models.Mock{}, res: learn.Result{Reason: models.MissUnmockedCall}}) {
		t.Fatalf("lmiss with closest route candidate must not allow cold-cache lookup")
	}
	if coldCacheMissAllowsLookup(&learnMiss{res: learn.Result{Reason: models.MissRequestChanged}}) {
		t.Fatalf("lmiss with non-unmocked reason must not allow cold-cache lookup")
	}
	if !coldCacheMissAllowsLookup(&learnMiss{res: learn.Result{Reason: models.MissUnmockedCall}}) {
		t.Fatalf("clean unmocked lmiss must allow cold-cache lookup")
	}
	mPlain := makeMock("m-plain", http.MethodGet, "svc-a.local", "/v1/config", "Bearer alice-token", `{"ok":1}`)
	if !coldCacheCandidateAllowed(mPlain) {
		t.Fatalf("clean unmasked mock must be eligible for cold-cache read")
	}
	mPII := makeMock("m-pii", http.MethodGet, "svc-a.local", "/v1/config", "Bearer alice-token", `{"ok":1}`)
	mPII.Spec.Metadata = map[string]string{piiFieldsMetadataKey: "resp.body.email"}
	if coldCacheCandidateAllowed(mPII) {
		t.Fatalf("PII-masked mock must not be eligible for cold-cache read")
	}
	mNoisy := makeMock("m-noisy", http.MethodGet, "svc-a.local", "/v1/config", "Bearer alice-token", `{"ok":1}`)
	mNoisy.Noise = []string{"header.authorization"}
	if coldCacheCandidateAllowed(mNoisy) {
		t.Fatalf("noisy mock must not be eligible for cold-cache read")
	}

	// When ColdCacheReadPool is enabled on the backing store, verify Alice/Bob,
	// host-A/host-B, load-error stop, and RecordColdCacheRead end-to-end.
	mAliceA := makeMock("m-alice-a", http.MethodGet, "svc-a.local", "/v1/config", "Bearer alice-token", `{"user":"alice","host":"a"}`)
	mAliceA.Spec.HTTPReq.Header["Cookie"] = "sid=alice"
	mBobA := makeMock("m-bob-a", http.MethodGet, "svc-a.local", "/v1/config", "Bearer bob-token", `{"user":"bob","host":"a"}`)
	mBobA.Spec.HTTPReq.Header["Cookie"] = "sid=bob"
	db.pool = integrations.ColdCacheSet{
		OpenTest: "tc-2",
		Pivot:    2,
		Candidates: []integrations.ColdCacheCandidate{
			{Name: mAliceA.Name, OwnerTest: "tc-1", RecordedAt: t0, Load: func() (*models.Mock, error) { return mAliceA, nil }},
			{Name: mBobA.Name, OwnerTest: "tc-1", RecordedAt: t0.Add(time.Second), Load: func() (*models.Mock, error) { return mBobA, nil }},
		},
	}
	if _, enabled := integrations.ColdCacheReadPool(db, models.HTTP, []string{"probe"}); enabled {
		got, ok := h.tryColdCacheRead(context.Background(), getReq, nil, db, map[string][]string{"authorization": {}}, nil, nil, nil, nil, nil)
		if !ok || got == nil || got.Spec.HTTPResp.Body != `{"user":"alice","host":"a"}` {
			t.Fatalf("alice cold-cache GET failed: ok=%v got=%v", ok, got)
		}
		if len(db.recorded) != 1 || db.recorded[0] != "GET /v1/config|tc-1|m-alice-a" {
			t.Fatalf("RecordColdCacheRead = %v, want GET /v1/config|tc-1|m-alice-a", db.recorded)
		}
		// Wrong host must be refused.
		uB, _ := url.Parse("http://svc-b.local/v1/config")
		hostBReq := &req{method: http.MethodGet, url: uB, header: http.Header{"Host": {"svc-b.local"}, "User-Agent": {"Go-http-client/1.1"}, "Authorization": {"Bearer alice-token"}, "Cookie": {"sid=alice"}}}
		if gotB, okB := h.tryColdCacheRead(context.Background(), hostBReq, nil, db, nil, nil, nil, nil, nil, nil); okB || gotB != nil {
			t.Fatalf("wrong host cold-cache GET must be refused, got %v", gotB)
		}
		// Load error must stop immediately and never fall through.
		dbErr := &stubColdCacheMemDb{
			poolOK: true,
			pool: integrations.ColdCacheSet{
				OpenTest: "tc-2",
				Pivot:    2,
				Candidates: []integrations.ColdCacheCandidate{
					{Name: mAliceA.Name, OwnerTest: "tc-1", Load: func() (*models.Mock, error) { return mAliceA, nil }},
					{Name: "broken", OwnerTest: "tc-1", Load: func() (*models.Mock, error) { return nil, errors.New("corrupt disk entry") }},
				},
			},
		}
		if gotE, okE := h.tryColdCacheRead(context.Background(), getReq, nil, dbErr, nil, nil, nil, nil, nil, nil); okE || gotE != nil {
			t.Fatalf("load error must stop cold-cache search without falling through, got %v", gotE)
		}
		// PII-masked or secret-redacted candidates (m.Noise / keployPII) must
		// never be served across tests from cold cache (prevents cross-user leak
		// when user identity sits in a redacted path segment).
		mRedacted := makeHTTPUnitMock("m-redacted", http.MethodGet, "http://svc-a.local/users/[REDACTED]/profile",
			map[string]string{"Host": "svc-a.local", "User-Agent": "Go-http-client/1.1"}, "", models.LifetimePerTest, t0)
		mRedacted.Spec.HTTPResp.Body = `{"user":"alice"}`
		mRedacted.Noise = []string{`^\[REDACTED\]$`}
		mPIICand := makeHTTPUnitMock("m-pii", http.MethodGet, "http://svc-a.local/users/bob/profile",
			map[string]string{"Host": "svc-a.local", "User-Agent": "Go-http-client/1.1"}, "", models.LifetimePerTest, t0)
		mPIICand.Spec.HTTPResp.Body = `{"user":"alice"}`
		mPIICand.Spec.Metadata["keployPII"] = "v1:hash"
		dbMasked := &stubColdCacheMemDb{
			poolOK: true,
			pool: integrations.ColdCacheSet{
				OpenTest: "tc-2",
				Pivot:    2,
				Candidates: []integrations.ColdCacheCandidate{
					{Name: mRedacted.Name, OwnerTest: "tc-1", Load: func() (*models.Mock, error) { return mRedacted, nil }},
					{Name: mPIICand.Name, OwnerTest: "tc-1", Load: func() (*models.Mock, error) { return mPIICand, nil }},
				},
			},
		}
		uProf, _ := url.Parse("http://svc-a.local/users/bob/profile")
		profReq := &req{method: http.MethodGet, url: uProf, header: http.Header{"Host": {"svc-a.local"}, "User-Agent": {"Go-http-client/1.1"}}}
		if gotM, okM := h.tryColdCacheRead(context.Background(), profReq, nil, dbMasked, nil, nil, nil, nil, nil, nil); okM || gotM != nil {
			t.Fatalf("redacted/PII candidate must never serve from cold cache, got %v", gotM)
		}
		// Learn-step changed call (lmiss.closest != nil or non-unmocked reason)
		// must never be masked by cold cache.
		lmChanged := &learnMiss{closest: mAliceA}
		if gotL, okL := h.tryColdCacheRead(context.Background(), getReq, nil, db, nil, nil, nil, nil, lmChanged, nil); okL || gotL != nil {
			t.Fatalf("learn-step changed call must never serve from cold cache, got %v", gotL)
		}
	}
}
