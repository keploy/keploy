package http

import (
	"context"
	"errors"
	"fmt"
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
	mPIIResp := makeMock("m-pii-resp", http.MethodGet, "svc-a.local", "/v1/config", "Bearer alice-token", `{"ok":1}`)
	// the released version HTTP/1.1 response-only masking writes literal "response.*"
	// (written by the PII masker); abbreviated "resp." fails closed.
	mPIIResp.Spec.Metadata = map[string]string{piiFieldsMetadataKey: "email: response.body"}
	if !coldCacheCandidateAllowed(mPIIResp) {
		t.Fatalf("response-only PII-masked mock must stay eligible for cold-cache read")
	}
	mPIIRespAbbrev := makeMock("m-pii-resp-abbrev", http.MethodGet, "svc-a.local", "/v1/config", "Bearer alice-token", `{"ok":1}`)
	mPIIRespAbbrev.Spec.Metadata = map[string]string{piiFieldsMetadataKey: "resp.body.email"}
	if coldCacheCandidateAllowed(mPIIRespAbbrev) {
		t.Fatalf("abbreviated resp. PII metadata must fail closed for cold-cache read")
	}
	mPIIReq := makeMock("m-pii-req", http.MethodGet, "svc-a.local", "/v1/config", "Bearer alice-token", `{"ok":1}`)
	mPIIReq.Spec.Metadata = map[string]string{piiFieldsMetadataKey: "email: request.url"}
	if coldCacheCandidateAllowed(mPIIReq) {
		t.Fatalf("request-side PII-masked mock must not be eligible for cold-cache read")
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
		mPIICand.Spec.Metadata["keployPIIFields"] = "email: request.url"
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

func TestColdCacheReadHelper_PersonDiffRefusedAndColdCacheAllowed(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	h := &HTTP{Logger: zap.NewNop()}
	makeRouteMock := func(name, pathWithQuery, resp string) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "HttpClient"},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method(http.MethodGet),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        "http://127.0.0.1:8097" + pathWithQuery,
					Header:     map[string]string{"Host": "127.0.0.1:8097", "User-Agent": "Go-http-client/1.1"},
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

	personCases := []struct {
		name      string
		route     string
		ownSlot   string
		otherSlot string
	}{
		{"slash_alice_bob_db", "/person_read_1", "alice/db", "bob/db"},
		{"colon_user_alice_bob", "/person_read_2", "user:alice", "user:bob"},
		{"slash_dave_erin_db", "/person_read_3", "dave/db", "erin/db"},
		{"colon_user_grace_heidi", "/person_read_4", "user:grace", "user:heidi"},
		{"slash_judy_mallory_cache", "/person_read_5", "judy/cache", "mallory/cache"},
	}
	for _, tc := range personCases {
		t.Run("refuse_"+tc.name, func(t *testing.T) {
			ownMock := makeRouteMock("own-"+tc.name, tc.route+"?team=core&slot="+url.QueryEscape(tc.ownSlot), `{"name":"own"}`)
			otherMock := makeRouteMock("other-"+tc.name, tc.route+"?team=core&slot="+url.QueryEscape(tc.otherSlot), `{"name":"other"}`)
			db := &stubColdCacheMemDb{
				poolOK: true,
				pool: integrations.ColdCacheSet{
					OpenTest: "tc-1",
					Pivot:    1,
					Candidates: []integrations.ColdCacheCandidate{{
						Name:      otherMock.Name,
						OwnerTest: "tc-2",
						Load:      func() (*models.Mock, error) { return otherMock, nil },
					}},
				},
			}
			u, _ := url.Parse("http://127.0.0.1:8097" + tc.route + "?team=core&slot=" + url.QueryEscape(tc.otherSlot))
			liveReq := &req{
				method: http.MethodGet,
				url:    u,
				header: http.Header{"Host": {"127.0.0.1:8097"}, "User-Agent": {"Go-http-client/1.1"}},
			}
			diag := &matchDiag{closest: ownMock}
			if got, ok := h.tryColdCacheRead(context.Background(), liveReq, nil, db, nil, nil, nil, diag, nil, nil); ok || got != nil {
				t.Fatalf("%s: person diff (%s -> %s) must be refused by cold cache, got %v", tc.name, tc.ownSlot, tc.otherSlot, got.Name)
			}
		})
	}

	allowCases := []struct {
		name      string
		route     string
		ownSlot   string
		otherSlot string
	}{
		{"coldcache_alice_5_to_7", "/coldcache_read_1", "alice/5", "alice/7"},
		{"slot_alice_db_to_cache", "/slot_read_1", "alice/db", "alice/cache"},
		{"words_weekly_to_monthly", "/words_read_1", "weekly", "monthly"},
	}
	for _, tc := range allowCases {
		t.Run("allow_"+tc.name, func(t *testing.T) {
			ownMock := makeRouteMock("own-"+tc.name, tc.route+"?team=core&slot="+url.QueryEscape(tc.ownSlot), `{"name":"own"}`)
			otherMock := makeRouteMock("other-"+tc.name, tc.route+"?team=core&slot="+url.QueryEscape(tc.otherSlot), `{"name":"other"}`)
			db := &stubColdCacheMemDb{
				poolOK: true,
				pool: integrations.ColdCacheSet{
					OpenTest: "tc-1",
					Pivot:    1,
					Candidates: []integrations.ColdCacheCandidate{{
						Name:      otherMock.Name,
						OwnerTest: "tc-2",
						Load:      func() (*models.Mock, error) { return otherMock, nil },
					}},
				},
			}
			u, _ := url.Parse("http://127.0.0.1:8097" + tc.route + "?team=core&slot=" + url.QueryEscape(tc.otherSlot))
			liveReq := &req{
				method: http.MethodGet,
				url:    u,
				header: http.Header{"Host": {"127.0.0.1:8097"}, "User-Agent": {"Go-http-client/1.1"}},
			}
			diag := &matchDiag{closest: ownMock}
			if _, enabled := integrations.ColdCacheReadPool(db, models.HTTP, []string{"probe"}); enabled {
				got, ok := h.tryColdCacheRead(context.Background(), liveReq, nil, db, nil, nil, nil, diag, nil, nil)
				if !ok || got == nil || got.Name != otherMock.Name {
					t.Fatalf("%s: non-person cold cache (%s -> %s) must still serve, got ok=%v mock=%v", tc.name, tc.ownSlot, tc.otherSlot, ok, got)
				}
			}
		})
	}
}

type partialAppStartColdCacheDb struct {
	integrations.MockMemDb
	recGen uint64
	p0     *models.Mock
	t2     *models.Mock
	kept   map[any]any
}

func (d *partialAppStartColdCacheDb) RecordedSetGen() uint64 { return d.recGen }
func (d *partialAppStartColdCacheDb) Keep(slot any, build func() any) (any, bool) {
	if d.kept == nil {
		d.kept = make(map[any]any)
	}
	if v, ok := d.kept[slot]; ok {
		return v, true
	}
	v := build()
	d.kept[slot] = v
	return v, true
}
func (d *partialAppStartColdCacheDb) WhenRestaged(func()) func() { return func() {} }
func (d *partialAppStartColdCacheDb) RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if kind == models.HTTP && d.p0 != nil {
		visit(d.p0.Name, func() (*models.Mock, error) { return d.p0, nil })
	}
	// Simulates app-start RangeRecordedSet hiding Test 2 -> whole=false.
	return false, nil
}
func (d *partialAppStartColdCacheDb) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	for _, mk := range []*models.Mock{d.p0, d.t2} {
		m := mk
		if m != nil && !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
			break
		}
	}
	return true, nil
}

// TestAppStartHTTPColdCacheFallsBackToAllRecordedWhenRangePartial verifies
// that when RangeRecordedSet returns whole=false at app start (because later
// test recordings are hidden), HTTP's exact-set snapshot builder falls back to
// RangeAllRecordedSet so Test 2's recordings are indexed and Test 1 never
// serves a look-alike due to a partial app-start disk index.
func TestAppStartHTTPColdCacheFallsBackToAllRecordedWhenRangePartial(t *testing.T) {
	p0 := &models.Mock{
		Version: models.GetVersion(),
		Name:    "http-p0-boot",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks"},
			HTTPReq: &models.HTTPReq{
				Method: http.MethodGet,
				URL:    "http://127.0.0.1:8097/items/boot-id",
				Header: map[string]string{"Host": "127.0.0.1:8097"},
			},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "boot"},
		},
	}
	t2 := &models.Mock{
		Version: models.GetVersion(),
		Name:    "http-t2-other",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks"},
			HTTPReq: &models.HTTPReq{
				Method: http.MethodGet,
				URL:    "http://127.0.0.1:8097/items/test2-only-id",
				Header: map[string]string{"Host": "127.0.0.1:8097"},
			},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "t2"},
		},
	}
	db := &partialAppStartColdCacheDb{recGen: 7, p0: p0, t2: t2}
	h := New(zap.NewNop()).(*HTTP)
	_, snap, ok := h.getOrBuildExactSetSnapshotForNoise(db, strictNoise{}, "")
	if !ok || snap == nil {
		t.Fatalf("getOrBuildExactSetSnapshotForNoise failed: ok=%v snap=%v", ok, snap)
	}
	if !snap.coversDisk {
		t.Fatalf("expected coversDisk=true after RangeAllRecordedSet fallback")
	}
	fpT2, _, fpOK := recordedExactRequestFingerprintWithNoise(t2, strictNoise{})
	if !fpOK {
		t.Fatalf("failed to fingerprint t2")
	}
	if names := snap.byFP[fpT2]; len(names) == 0 || names[0] != t2.Name {
		t.Fatalf("Test 2 recording missing from HTTP exact-set snapshot built at app start: got %v, want [%s]", names, t2.Name)
	}
}

func TestColdCacheRead_RefusesStatefulVaryingAnswersAllowsStableSameAnswer(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)
	h := &HTTP{Logger: zap.NewNop()}
	mkTick := func(name, urlPath, auth, respBody, dateHdr string, at time.Time) *models.Mock {
		reqHdr := map[string]string{"Host": "127.0.0.1:9097", "User-Agent": "Go-http-client/1.1"}
		if auth != "" {
			reqHdr["Authorization"] = auth
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "HTTP_CLIENT", "lifetime": "perTest"},
				HTTPReq: &models.HTTPReq{
					Method:     models.Method(http.MethodGet),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        "http://127.0.0.1:9097" + urlPath,
					Header:     reqHdr,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"Content-Type": "application/json", "Date": dateHdr},
					Body:       respBody,
				},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
		}
	}

	t.Run("stateful_counter_varying_answers_refused", func(t *testing.T) {
		// Mirror stateful_prune: get-tick-1..7 recorded GET /next returning
		// {"n":1}..{"n":7}. When get-tick-8 misses its pruned recording,
		// tryColdCacheRead must refuse instead of serving {"n":7}.
		cands := make([]integrations.ColdCacheCandidate, 0, 7)
		for i := 7; i >= 1; i-- {
			m := mkTick(
				fmt.Sprintf("mock-%d", i-1),
				"/next",
				"",
				fmt.Sprintf(`{"n":%d}`, i),
				fmt.Sprintf("Tue, 29 Dec 2026 20:05:5%d GMT", i),
				t0.Add(time.Duration(i)*time.Second),
			)
			cands = append(cands, integrations.ColdCacheCandidate{
				Name:      m.Name,
				OwnerTest: fmt.Sprintf("get-tick-%d", i),
				Load:      func() (*models.Mock, error) { return m, nil },
			})
		}
		db := &stubColdCacheMemDb{
			poolOK: true,
			pool: integrations.ColdCacheSet{
				OpenTest:   "get-tick-8",
				Pivot:      len(cands),
				Candidates: cands,
			},
		}
		u, _ := url.Parse("http://127.0.0.1:9097/next")
		liveReq := &req{
			method: http.MethodGet,
			url:    u,
			header: http.Header{"Host": {"127.0.0.1:9097"}, "User-Agent": {"Go-http-client/1.1"}},
		}
		if got, ok := h.tryColdCacheRead(context.Background(), liveReq, nil, db, nil, nil, nil, nil, nil, nil); ok || got != nil {
			body := ""
			if got != nil && got.Spec.HTTPResp != nil {
				body = got.Spec.HTTPResp.Body
			}
			t.Fatalf("stateful GET /next with varying answers must be refused by cold cache, got mock=%q body=%q", got.Name, body)
		}
	})

	t.Run("stable_cache_identical_answers_allowed", func(t *testing.T) {
		cands := make([]integrations.ColdCacheCandidate, 0, 3)
		for i := 3; i >= 1; i-- {
			m := mkTick(
				fmt.Sprintf("cfg-%d", i),
				"/config",
				"",
				`{"version":"v1"}`,
				fmt.Sprintf("Tue, 29 Dec 2026 20:05:5%d GMT", i),
				t0.Add(time.Duration(i)*time.Second),
			)
			cands = append(cands, integrations.ColdCacheCandidate{
				Name:      m.Name,
				OwnerTest: fmt.Sprintf("test-%d", i),
				Load:      func() (*models.Mock, error) { return m, nil },
			})
		}
		db := &stubColdCacheMemDb{
			poolOK: true,
			pool: integrations.ColdCacheSet{
				OpenTest:   "test-4",
				Pivot:      len(cands),
				Candidates: cands,
			},
		}
		u, _ := url.Parse("http://127.0.0.1:9097/config")
		liveReq := &req{
			method: http.MethodGet,
			url:    u,
			header: http.Header{"Host": {"127.0.0.1:9097"}, "User-Agent": {"Go-http-client/1.1"}},
		}
		got, ok := h.tryColdCacheRead(context.Background(), liveReq, nil, db, nil, nil, nil, nil, nil, nil)
		if !ok || got == nil || got.Spec.HTTPResp == nil || got.Spec.HTTPResp.Body != `{"version":"v1"}` {
			t.Fatalf("stable cold-cache GET /config must be served, got ok=%v mock=%v", ok, got)
		}
	})

	t.Run("masked_login_varying_answers_refused", func(t *testing.T) {
		m2 := mkTick("masked-2", "/next", "Bearer [REDACTED]", `{"n":2}`, "Tue, 29 Dec 2026 20:05:52 GMT", t0.Add(2*time.Second))
		m1 := mkTick("masked-1", "/next", "Bearer [REDACTED]", `{"n":1}`, "Tue, 29 Dec 2026 20:05:51 GMT", t0.Add(time.Second))
		db := &stubColdCacheMemDb{
			poolOK: true,
			pool: integrations.ColdCacheSet{
				OpenTest: "get-tick-3",
				Pivot:    2,
				Candidates: []integrations.ColdCacheCandidate{
					{Name: m2.Name, OwnerTest: "get-tick-2", Load: func() (*models.Mock, error) { return m2, nil }},
					{Name: m1.Name, OwnerTest: "get-tick-1", Load: func() (*models.Mock, error) { return m1, nil }},
				},
			},
		}
		u, _ := url.Parse("http://127.0.0.1:9097/next")
		liveReq := &req{
			method: http.MethodGet,
			url:    u,
			header: http.Header{
				"Host":          {"127.0.0.1:9097"},
				"User-Agent":    {"Go-http-client/1.1"},
				"Authorization": {"Bearer live-secret"},
			},
		}
		if got, ok := h.tryColdCacheRead(context.Background(), liveReq, nil, db, nil, nil, nil, nil, nil, nil); ok || got != nil {
			t.Fatalf("masked-login stateful GET /next must be refused by cold cache, got mock=%v", got)
		}
	})
}
