package http

import (
	"context"
	"encoding/base64"
	"encoding/json"
	nethttp "net/http"
	"net/url"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makePersonOrderTestJWT(sub, email, jti string) string {
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	hdr := enc(map[string]any{"alg": "HS256", "typ": "JWT", "kid": "k1"})
	pay := enc(map[string]any{
		"iss":   "https://login.example.test",
		"aud":   "shop-web",
		"sub":   sub,
		"email": email,
		"iat":   1798269244,
		"exp":   1798272844,
		"jti":   jti,
	})
	return hdr + "." + pay + ".sig_" + jti
}

func makePersonOrderTestJWE(seed string) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RSA-OAEP","enc":"A256GCM","kid":"k2"}`))
	p1 := base64.RawURLEncoding.EncodeToString([]byte("cek-" + seed + "-0123456789abcdef0123456789abcdef"))
	p2 := base64.RawURLEncoding.EncodeToString([]byte("iv-" + seed + "-0123"))
	p3 := base64.RawURLEncoding.EncodeToString([]byte("ct-" + seed + "-0123456789abcdef0123456789abcdef"))
	p4 := base64.RawURLEncoding.EncodeToString([]byte("tag-" + seed + "-012345"))
	return hdr + "." + p1 + "." + p2 + "." + p3 + "." + p4
}

func makePersonOrderTestOpaque(seed string) string {
	return base64.RawURLEncoding.EncodeToString([]byte("opaque-session-token-" + seed + "-0123456789abcdef"))
}

func TestStrictHTTP_PersonOrderingAtOutsideDoorsAndInsideCredential(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	aliceRecJWT := makePersonOrderTestJWT("00u1a4c8d3", "alice@example.test", "rec-alice-1")
	aliceLiveJWT := makePersonOrderTestJWT("00u1a4c8d3", "alice@example.test", "live-alice-2")
	zoeRecOpaque := makePersonOrderTestOpaque("rec-1")
	zoeLiveOpaque := makePersonOrderTestOpaque("live-2")
	zoeRecJWE := makePersonOrderTestJWE("rec-1")
	zoeLiveJWE := makePersonOrderTestJWE("live-2")

	// 1. filterMocksByRequestPerson: nameless caller (zoe) prefers nameless
	// recording over named recording (alice) -- covers exact_keyed, match,
	// strict_fast_index, and inside-test ae_credential/ao_credential (Part 3).
	t.Run("filterMocksByRequestPerson_nameless_prefers_nameless_and_never_refuses", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		for _, tc := range []struct {
			name     string
			path     string
			ct       string
			aliceHdr map[string]string
			zoeHdr   map[string]string
			liveHdr  nethttp.Header
			aliceB   string
			zoeB     string
			liveB    string
		}{
			{
				name:     "ao_credential",
				path:     "http://127.0.0.1:19090/login-credential-ao-both/session",
				ct:       "application/x-www-form-urlencoded",
				aliceHdr: map[string]string{"Host": "127.0.0.1:19090", "Content-Type": "application/x-www-form-urlencoded"},
				zoeHdr:   map[string]string{"Host": "127.0.0.1:19090", "Content-Type": "application/x-www-form-urlencoded"},
				liveHdr:  nethttp.Header{"Host": {"127.0.0.1:19090"}, "Content-Type": {"application/x-www-form-urlencoded"}},
				aliceB:   "credential=" + aliceRecJWT + "&g_csrf_token=3f2a9c1d7e",
				zoeB:     "credential=" + zoeRecOpaque + "&g_csrf_token=3f2a9c1d7e",
				liveB:    "credential=" + zoeLiveOpaque + "&g_csrf_token=3f2a9c1d7e",
			},
			{
				name:     "ae_credential",
				path:     "http://127.0.0.1:19090/login-credential-ae-both/session",
				ct:       "application/x-www-form-urlencoded",
				aliceHdr: map[string]string{"Host": "127.0.0.1:19090", "Content-Type": "application/x-www-form-urlencoded"},
				zoeHdr:   map[string]string{"Host": "127.0.0.1:19090", "Content-Type": "application/x-www-form-urlencoded"},
				liveHdr:  nethttp.Header{"Host": {"127.0.0.1:19090"}, "Content-Type": {"application/x-www-form-urlencoded"}},
				aliceB:   "credential=" + aliceRecJWT + "&g_csrf_token=3f2a9c1d7e",
				zoeB:     "credential=" + zoeRecJWE + "&g_csrf_token=3f2a9c1d7e",
				liveB:    "credential=" + zoeLiveJWE + "&g_csrf_token=3f2a9c1d7e",
			},
			{
				name:     "ao_header_same_body",
				path:     "http://127.0.0.1:19090/login-header-ao-start/session",
				ct:       "application/json",
				aliceHdr: map[string]string{"Host": "127.0.0.1:19090", "Content-Type": "application/json", "Authorization": "Bearer " + aliceRecJWT},
				zoeHdr:   map[string]string{"Host": "127.0.0.1:19090", "Content-Type": "application/json", "Authorization": "Bearer " + zoeRecOpaque},
				liveHdr:  nethttp.Header{"Host": {"127.0.0.1:19090"}, "Content-Type": {"application/json"}, "Authorization": {"Bearer " + zoeLiveOpaque}},
				aliceB:   `{"client":"shop-web"}`,
				zoeB:     `{"client":"shop-web"}`,
				liveB:    `{"client":"shop-web"}`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mAlice := makeHTTPUnitMock("alice", nethttp.MethodPost, tc.path, tc.aliceHdr, tc.aliceB, models.LifetimeSession, t0)
				mZoe := makeHTTPUnitMock("zoe", nethttp.MethodPost, tc.path, tc.zoeHdr, tc.zoeB, models.LifetimeSession, t0.Add(time.Second))
				u, _ := url.Parse(tc.path)
				inZoe := &req{method: nethttp.MethodPost, url: u, header: tc.liveHdr, body: []byte(tc.liveB)}

				got, matched := h.filterMocksByRequestPerson(inZoe, []*models.Mock{mAlice, mZoe})
				if !matched || len(got) != 1 || got[0].Name != "zoe" {
					t.Fatalf("zoe (nameless) should prefer zoe over alice; got matched=%v names=%v", matched, mockNames(got))
				}

				// Order-only guarantee: when only named recordings exist, never refuse.
				onlyNamed, _ := h.filterMocksByRequestPerson(inZoe, []*models.Mock{mAlice})
				if len(onlyNamed) != 1 || onlyNamed[0].Name != "alice" {
					t.Fatalf("nameless caller with only named recording must not refuse; got %v", mockNames(onlyNamed))
				}
			})
		}

		// Exact-body guard: if live nameless request has byte-equal body ONLY
		// with the named recording (and not the nameless one), do not override.
		u, _ := url.Parse("http://127.0.0.1:19090/login-exact/session")
		mAlice := makeHTTPUnitMock("alice", nethttp.MethodPost, u.String(),
			map[string]string{"Host": "127.0.0.1:19090", "Authorization": "Bearer " + aliceRecJWT},
			`{"client":"shop-web","special":"exact"}`, models.LifetimeSession, t0)
		mZoe := makeHTTPUnitMock("zoe", nethttp.MethodPost, u.String(),
			map[string]string{"Host": "127.0.0.1:19090", "Authorization": "Bearer " + zoeRecOpaque},
			`{"client":"shop-web","special":"other"}`, models.LifetimeSession, t0.Add(time.Second))
		inExact := &req{
			method: nethttp.MethodPost,
			url:    u,
			header: nethttp.Header{"Host": {"127.0.0.1:19090"}, "Authorization": {"Bearer " + zoeLiveOpaque}},
			body:   []byte(`{"client":"shop-web","special":"exact"}`),
		}
		got, matched := h.filterMocksByRequestPerson(inExact, []*models.Mock{mAlice, mZoe})
		if matched || len(got) != 2 {
			t.Fatalf("exact body match on named recording must not be overridden; got matched=%v len=%d", matched, len(got))
		}
	})

	// 2. Door 1: filterOutsideChangedWriteCandidates (first pick at app start, otherfirst).
	t.Run("door1_first_pick_outside_write_otherfirst", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		path := "http://127.0.0.1:19090/login-idtoken-ao-start/session"
		mAlice := makeHTTPUnitMock("alice-start", nethttp.MethodPost, path,
			map[string]string{"Host": "127.0.0.1:19090", "Content-Type": "application/json"},
			`{"id_token":"`+aliceRecJWT+`","client":"shop-web"}`, models.LifetimeSession, t0)
		mAlice.Spec.HTTPResp.Body = `{"user":"alice@example.test"}`
		mZoe := makeHTTPUnitMock("zoe-start", nethttp.MethodPost, path,
			map[string]string{"Host": "127.0.0.1:19090", "Content-Type": "application/json"},
			`{"id_token":"`+zoeRecOpaque+`","client":"shop-web"}`, models.LifetimeSession, t0.Add(time.Second))
		mZoe.Spec.HTTPResp.Body = `{"user":"zoe@example.test"}`

		db := &oneLoginCITestDB{
			outsideConsumeMockDb: &outsideConsumeMockDb{
				mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
				loginPairs: models.NewHeaderPreferencePairs(),
			},
			sessionMocks: []*models.Mock{mAlice, mZoe},
			allRecorded:  []*models.Mock{mAlice, mZoe},
		}
		u, _ := url.Parse(path)
		inZoe := &req{
			method: nethttp.MethodPost,
			url:    u,
			header: nethttp.Header{"Host": {"127.0.0.1:19090"}, "Content-Type": {"application/json"}},
			body:   []byte(`{"id_token":"` + zoeLiveOpaque + `","client":"shop-web"}`),
		}
		n := h.newStrictNoiseFor(context.Background(), inZoe, nil, nil, nil)
		live := liveDestination(context.Background(), inZoe)

		cands := h.filterOutsideChangedWriteCandidates(context.Background(), inZoe, live, db, n, []*models.Mock{mAlice, mZoe})
		if len(cands) == 0 || cands[0].Name != "zoe-start" {
			t.Fatalf("door1: zoe (nameless) arriving first must pick zoe-start; got %v", mockNames(cands))
		}
	})

	// 3. Door 2: selectOutsideRuleASecondLook (second look at app start).
	t.Run("door2_second_look_outside_rule_a", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		path := "http://127.0.0.1:19090/login-obo-ae-start/session"
		mAlice := makeHTTPUnitMock("alice-obo", nethttp.MethodPost, path,
			map[string]string{"Host": "127.0.0.1:19090", "Content-Type": "application/x-www-form-urlencoded"},
			"grant_type=urn%3Aietf%3Aparams%3Aoauth%3Agrant-type%3Ajwt-bearer&assertion="+aliceRecJWT+"&scope=orders.read",
			models.LifetimeSession, t0)
		mAlice.Spec.HTTPResp.Body = `{"user":"alice@example.test"}`
		mZoe := makeHTTPUnitMock("zoe-obo", nethttp.MethodPost, path,
			map[string]string{"Host": "127.0.0.1:19090", "Content-Type": "application/x-www-form-urlencoded"},
			"grant_type=urn%3Aietf%3Aparams%3Aoauth%3Agrant-type%3Ajwt-bearer&assertion="+zoeRecJWE+"&scope=orders.read",
			models.LifetimeSession, t0.Add(time.Second))
		mZoe.Spec.HTTPResp.Body = `{"user":"zoe@example.test"}`

		db := &oneLoginCITestDB{
			outsideConsumeMockDb: &outsideConsumeMockDb{
				mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
				loginPairs: models.NewHeaderPreferencePairs(),
			},
			sessionMocks: []*models.Mock{mAlice, mZoe},
			allRecorded:  []*models.Mock{mAlice, mZoe},
		}
		u, _ := url.Parse(path)
		inZoe := &req{
			method: nethttp.MethodPost,
			url:    u,
			header: nethttp.Header{"Host": {"127.0.0.1:19090"}, "Content-Type": {"application/x-www-form-urlencoded"}},
			body:   []byte("grant_type=urn%3Aietf%3Aparams%3Aoauth%3Agrant-type%3Ajwt-bearer&assertion=" + zoeLiveJWE + "&scope=orders.read"),
		}
		n := h.newStrictNoiseFor(context.Background(), inZoe, nil, nil, nil)
		live := liveDestination(context.Background(), inZoe)

		pickedZoe := h.selectOutsideRuleASecondLook(context.Background(), inZoe, live, db, n, []*models.Mock{mAlice, mZoe}, nil)
		if pickedZoe == nil || pickedZoe.Name != "zoe-obo" {
			t.Fatalf("door2: zoe (nameless) must pick zoe-obo; got %v", pickedZoe)
		}

		// Reverse recording order (zoe first, alice second): alice must still pick alice-obo.
		mZoeFirst := mZoe.ShallowCopy()
		mZoeFirst.Name = "zoe-obo-first"
		mZoeFirst.Spec.ReqTimestampMock = t0
		mAliceSecond := mAlice.ShallowCopy()
		mAliceSecond.Name = "alice-obo-second"
		mAliceSecond.Spec.ReqTimestampMock = t0.Add(time.Second)
		dbRev := &oneLoginCITestDB{
			outsideConsumeMockDb: &outsideConsumeMockDb{
				mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
				loginPairs: models.NewHeaderPreferencePairs(),
			},
			sessionMocks: []*models.Mock{mZoeFirst, mAliceSecond},
			allRecorded:  []*models.Mock{mZoeFirst, mAliceSecond},
		}
		inAlice := &req{
			method: nethttp.MethodPost,
			url:    u,
			header: nethttp.Header{"Host": {"127.0.0.1:19090"}, "Content-Type": {"application/x-www-form-urlencoded"}},
			body:   []byte("grant_type=urn%3Aietf%3Aparams%3Aoauth%3Agrant-type%3Ajwt-bearer&assertion=" + aliceLiveJWT + "&scope=orders.read"),
		}
		pickedAlice := h.selectOutsideRuleASecondLook(context.Background(), inAlice, live, dbRev, n, []*models.Mock{mZoeFirst, mAliceSecond}, nil)
		if pickedAlice == nil || pickedAlice.Name != "alice-obo-second" {
			t.Fatalf("door2: alice must pick alice-obo-second even when zoe recorded first; got %v", pickedAlice)
		}
	})

	// 4. Door 3: selectOutsideChangedWriteReceiptFallback (kept answer after restart, start2).
	t.Run("door3_kept_answer_after_restart_start2", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		path := "http://127.0.0.1:19090/login-credential-ao-start/session"
		mAlice := makeHTTPUnitMock("alice-start2", nethttp.MethodPost, path,
			map[string]string{"Host": "127.0.0.1:19090", "Content-Type": "application/x-www-form-urlencoded"},
			"credential="+aliceRecJWT+"&g_csrf_token=3f2a9c1d7e", models.LifetimeSession, t0)
		mAlice.Spec.HTTPResp.Body = `{"user":"alice@example.test"}`
		mZoe := makeHTTPUnitMock("zoe-start2", nethttp.MethodPost, path,
			map[string]string{"Host": "127.0.0.1:19090", "Content-Type": "application/x-www-form-urlencoded"},
			"credential="+zoeRecOpaque+"&g_csrf_token=3f2a9c1d7e", models.LifetimeSession, t0.Add(time.Second))
		mZoe.Spec.HTTPResp.Body = `{"user":"zoe@example.test"}`

		db := &oneLoginCITestDB{
			outsideConsumeMockDb: &outsideConsumeMockDb{
				mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
				loginPairs: models.NewHeaderPreferencePairs(),
			},
			sessionMocks: []*models.Mock{mAlice, mZoe},
			allRecorded:  []*models.Mock{mAlice, mZoe},
		}
		u, _ := url.Parse(path)
		inZoe := &req{
			method: nethttp.MethodPost,
			url:    u,
			header: nethttp.Header{"Host": {"127.0.0.1:19090"}, "Content-Type": {"application/x-www-form-urlencoded"}},
			body:   []byte("credential=" + zoeLiveOpaque + "&g_csrf_token=3f2a9c1d7e"),
		}
		n := h.newStrictNoiseFor(context.Background(), inZoe, nil, nil, nil)
		live := liveDestination(context.Background(), inZoe)

		pickedZoe := h.selectOutsideChangedWriteReceiptFallback(context.Background(), inZoe, live, db, n, []*models.Mock{mAlice, mZoe})
		if pickedZoe == nil || pickedZoe.Name != "zoe-start2" {
			t.Fatalf("door3 (start2): zoe (nameless) must pick zoe-start2, not alice-start2; got %v", pickedZoe)
		}

		// Also verify header-based login at start2 through outside second look
		// (same body {"client":"shop-web"}, Authorization Bearer differs).
		hPath := "http://127.0.0.1:19090/login-header-ao-start/session"
		mAliceH := makeHTTPUnitMock("alice-hdr-start2", nethttp.MethodPost, hPath,
			map[string]string{"Host": "127.0.0.1:19090", "Content-Type": "application/json", "Authorization": "Bearer " + aliceRecJWT},
			`{"client":"shop-web"}`, models.LifetimeSession, t0)
		mZoeH := makeHTTPUnitMock("zoe-hdr-start2", nethttp.MethodPost, hPath,
			map[string]string{"Host": "127.0.0.1:19090", "Content-Type": "application/json", "Authorization": "Bearer " + zoeRecOpaque},
			`{"client":"shop-web"}`, models.LifetimeSession, t0.Add(time.Second))
		hu, _ := url.Parse(hPath)
		inZoeH := &req{
			method: nethttp.MethodPost,
			url:    hu,
			header: nethttp.Header{"Host": {"127.0.0.1:19090"}, "Content-Type": {"application/json"}, "Authorization": {"Bearer " + zoeLiveOpaque}},
			body:   []byte(`{"client":"shop-web"}`),
		}
		dbH := &oneLoginCITestDB{
			outsideConsumeMockDb: &outsideConsumeMockDb{
				mockMemDb:  &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
				loginPairs: models.NewHeaderPreferencePairs(),
			},
			sessionMocks: []*models.Mock{mAliceH, mZoeH},
			allRecorded:  []*models.Mock{mAliceH, mZoeH},
		}
		pickedZoeH := h.selectOutsideRuleASecondLook(context.Background(), inZoeH, live, dbH, n, []*models.Mock{mAliceH, mZoeH}, nil)
		if pickedZoeH == nil || pickedZoeH.Name != "zoe-hdr-start2" {
			t.Fatalf("door2 header (start2): zoe (nameless) must pick zoe-hdr-start2; got %v", pickedZoeH)
		}
	})

	// 5. Cursor isolation: zo_header / ze_header at start2 must never advance
	// from zoe's nameless recording onto alice's named recording.
	t.Run("cursor_group_isolates_nameless_from_named_zo_header", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		hPath := "http://127.0.0.1:19090/login-header-zo-start/session"
		mZoe := makeHTTPUnitMock("zoe-hdr-1", nethttp.MethodPost, hPath,
			map[string]string{"Host": "127.0.0.1:19090", "Content-Type": "application/json", "Authorization": "Bearer " + zoeRecOpaque},
			`{"client":"shop-web"}`, models.LifetimeSession, t0)
		mZoe.TestModeInfo.Consume = models.ConsumeCursorSaturate
		mAlice := makeHTTPUnitMock("alice-hdr-2", nethttp.MethodPost, hPath,
			map[string]string{"Host": "127.0.0.1:19090", "Content-Type": "application/json", "Authorization": "Bearer " + aliceRecJWT},
			`{"client":"shop-web"}`, models.LifetimeSession, t0.Add(time.Second))
		mAlice.TestModeInfo.Consume = models.ConsumeCursorSaturate

		group, _, _ := h.cursorGroup(mZoe, h.cachedMockPerson(mZoe), []*models.Mock{mZoe, mAlice}, nil, time.Time{})
		if len(group) != 1 || group[0].Name != "zoe-hdr-1" {
			t.Fatalf("cursorGroup for nameless zoe must exclude named alice; got %v", mockNames(group))
		}

		// Two nameless mocks still share their cursor group normally.
		mZoe2 := makeHTTPUnitMock("zoe-hdr-2", nethttp.MethodPost, hPath,
			map[string]string{"Host": "127.0.0.1:19090", "Content-Type": "application/json", "Authorization": "Bearer " + zoeLiveOpaque},
			`{"client":"shop-web"}`, models.LifetimeSession, t0.Add(2*time.Second))
		mZoe2.TestModeInfo.Consume = models.ConsumeCursorSaturate
		group2, _, _ := h.cursorGroup(mZoe, h.cachedMockPerson(mZoe), []*models.Mock{mZoe, mZoe2}, nil, time.Time{})
		if len(group2) != 2 {
			t.Fatalf("cursorGroup for two nameless mocks must keep both; got %v", mockNames(group2))
		}
	})
}

func mockNames(ms []*models.Mock) []string {
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		if m != nil {
			out = append(out, m.Name)
		}
	}
	return out
}
