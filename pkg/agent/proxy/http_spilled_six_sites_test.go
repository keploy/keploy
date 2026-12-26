package proxy

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestHTTP_SpilledResponse_SixSites_EndToEnd verifies via real DiskMocks
// spilling (Spec.HTTPResp == nil, HasSpilledResponse() == true) and real
// MockManager + HTTP.MockOutgoing that shipped spilled responses never break
// in-test repeat reads, multi-login isolation, or dynamic GET repeat echoes.
func TestHTTP_SpilledResponse_SixSites_EndToEnd(t *testing.T) {
	ts := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	pad := strings.Repeat("p", 16<<10)

	// Site 1 (decode.go:807): GraphQL read-only POST repeated inside one open
	// test under default strict mode must hydrate and answer 200 on the 2nd
	// call instead of skipping the consumed spilled recording (502).
	t.Run("site1_decode_graphql_post_repeat_spilled", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		gqlReqBody := `{"query":"{ viewer { id } }"}`
		gqlRespBody := `{"data":{"viewer":{"id":"u-42","pad":"` + pad + `"}}}`

		src := r3Mock("gql-viewer-1", ts.Add(time.Second), http.MethodPost, "/graphql", gqlReqBody, gqlRespBody)
		src.Spec.HTTPReq.Header["Content-Type"] = "application/json"
		src.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
		src.TestModeInfo.Lifetime = models.LifetimePerTest
		src.TestModeInfo.LifetimeDerived = true
		src.TestModeInfo.IsFiltered = true

		d := newStoreWith(t, 0, src)
		defer func() { _ = d.Close() }()
		if got := d.SpilledResponses(); got != 1 {
			t.Fatalf("SpilledResponses = %d, want 1", got)
		}
		loaded, err := d.LoadAll()
		if err != nil || len(loaded) != 1 || !loaded[0].HasSpilledResponse() || loaded[0].Spec.HTTPResp != nil {
			t.Fatalf("expected 1 spilled mock, got len=%d err=%v", len(loaded), err)
		}

		p := startedDrainProxy(t, 10)
		p.learnTracker = learn.NewTracker()
		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		wireRecordedAllForTest(mm, loaded)
		mm.SetMocksWithWindow(loaded, nil, models.BaseTime, ts.Add(time.Hour))
		mm.ServeExactTest("test-1", loaded)

		wireReq := fmt.Sprintf("POST /graphql HTTP/1.1\r\nHost: deps.example\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(gqlReqBody), gqlReqBody)
		code1, body1 := r3Send(t, p, mm, models.OutgoingOptions{}, wireReq)
		if code1 != http.StatusOK || body1 != gqlRespBody {
			t.Fatalf("call 1: status=%d len=%d, want 200 len=%d", code1, len(body1), len(gqlRespBody))
		}
		code2, body2 := r3Send(t, p, mm, models.OutgoingOptions{}, wireReq)
		if code2 != http.StatusOK || body2 != gqlRespBody {
			t.Fatalf("call 2 (spilled GraphQL repeat): status=%d len=%d, want 200 len=%d", code2, len(body2), len(gqlRespBody))
		}
	})

	// Site 2 (strict.go:995): Owned spilled GET in test-1 + unused startup
	// recording on the same route. Alice calls once (consumes Alice's spilled
	// mock), then Alice calls a second time: strict.go:995 must recognize
	// Alice's consumed spilled mock via hasHTTPResponseOrSpilled and refuse to
	// steal the non-owned startup recording, so decode.go repeats Alice.
	// Also verifies Bob seen live -> Alice -> Alice with Bob's second recording
	// unused never steals Bob's recording.
	t.Run("site2_strict_alice_bob_spilled_no_steal", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		aliceTok := makeNoonTestJWT("alice", ts.Add(time.Hour).Unix())
		bobTok := makeNoonTestJWT("bob", ts.Add(time.Hour).Unix())
		aliceBody := `{"user":"alice","pad":"` + pad + `"}`
		bobBody := `{"user":"bob","pad":"` + pad + `"}`
		startupBody := `{"user":"startup","pad":"` + pad + `"}`

		mAlice := r3Mock("me-alice", ts.Add(time.Second), http.MethodGet, "/users/me", "", aliceBody)
		delete(mAlice.Spec.HTTPReq.Header, "Content-Type")
		mAlice.Spec.HTTPReq.URL = "http://deps.example:80/users/me"
		mAlice.Spec.HTTPReq.Header["Host"] = "deps.example:80"
		mAlice.Spec.HTTPReq.Header["Authorization"] = aliceTok
		mAlice.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
		mAlice.TestModeInfo.Lifetime = models.LifetimePerTest
		mAlice.TestModeInfo.LifetimeDerived = true
		mAlice.TestModeInfo.IsFiltered = true

		mBob1 := r3Mock("me-bob-1", ts.Add(2*time.Second), http.MethodGet, "/users/me", "", bobBody)
		delete(mBob1.Spec.HTTPReq.Header, "Content-Type")
		mBob1.Spec.HTTPReq.URL = "http://deps.example:80/users/me"
		mBob1.Spec.HTTPReq.Header["Host"] = "deps.example:80"
		mBob1.Spec.HTTPReq.Header["Authorization"] = bobTok
		mBob1.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
		mBob1.TestModeInfo.Lifetime = models.LifetimePerTest
		mBob1.TestModeInfo.LifetimeDerived = true
		mBob1.TestModeInfo.IsFiltered = true

		mBob2 := r3Mock("me-bob-2", ts.Add(3*time.Second), http.MethodGet, "/users/me", "", bobBody)
		delete(mBob2.Spec.HTTPReq.Header, "Content-Type")
		mBob2.Spec.HTTPReq.URL = "http://deps.example:80/users/me"
		mBob2.Spec.HTTPReq.Header["Host"] = "deps.example:80"
		mBob2.Spec.HTTPReq.Header["Authorization"] = bobTok
		mBob2.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
		mBob2.TestModeInfo.Lifetime = models.LifetimePerTest
		mBob2.TestModeInfo.LifetimeDerived = true
		mBob2.TestModeInfo.IsFiltered = true

		mStartup := r3Mock("me-startup", ts.Add(-5*time.Second), http.MethodGet, "/users/me", "", startupBody)
		delete(mStartup.Spec.HTTPReq.Header, "Content-Type")
		mStartup.Spec.HTTPReq.URL = "http://deps.example:80/users/me"
		mStartup.Spec.HTTPReq.Header["Host"] = "deps.example:80"
		mStartup.Spec.HTTPReq.Header["Authorization"] = aliceTok
		mStartup.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
		mStartup.TestModeInfo.Lifetime = models.LifetimeSession
		mStartup.TestModeInfo.LifetimeDerived = true

		d := newStoreWith(t, 0, mAlice, mBob1, mBob2, mStartup)
		defer func() { _ = d.Close() }()
		if got := d.SpilledResponses(); got != 4 {
			t.Fatalf("SpilledResponses = %d, want 4", got)
		}
		loaded, err := d.LoadAll()
		if err != nil || len(loaded) != 4 {
			t.Fatalf("LoadAll: len=%d err=%v", len(loaded), err)
		}
		var ownedLoaded, startupLoaded []*models.Mock
		for _, m := range loaded {
			if !m.HasSpilledResponse() || m.Spec.HTTPResp != nil {
				t.Fatalf("mock %s not spilled", m.Name)
			}
			if m.Name == mStartup.Name {
				startupLoaded = append(startupLoaded, m)
			} else {
				ownedLoaded = append(ownedLoaded, m)
			}
		}

		p := startedDrainProxy(t, 10)
		p.learnTracker = learn.NewTracker()
		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		wireRecordedAllForTest(mm, loaded)
		mm.SetMocksWithWindow(ownedLoaded, startupLoaded, models.BaseTime, ts.Add(time.Hour))
		mm.ServeExactTest("test-1", ownedLoaded)

		aliceReq := fmt.Sprintf("GET /users/me HTTP/1.1\r\nHost: deps.example:80\r\nAuthorization: %s\r\n\r\n", aliceTok)
		bobReq := fmt.Sprintf("GET /users/me HTTP/1.1\r\nHost: deps.example:80\r\nAuthorization: %s\r\n\r\n", bobTok)

		// Bob is seen live (consumes mBob1; mBob2 remains unused).
		if code, body := r3Send(t, p, mm, models.OutgoingOptions{}, bobReq); code != http.StatusOK || body != bobBody {
			t.Fatalf("bob call 1: status=%d len=%d, want 200 bob", code, len(body))
		}
		// Alice consumes mAlice (spilled).
		if code, body := r3Send(t, p, mm, models.OutgoingOptions{}, aliceReq); code != http.StatusOK || body != aliceBody {
			t.Fatalf("alice call 1: status=%d len=%d, want 200 alice", code, len(body))
		}
		// Alice repeats: must get Alice again, NEVER steal unused mStartup or mBob2.
		if code, body := r3Send(t, p, mm, models.OutgoingOptions{}, aliceReq); code != http.StatusOK || body != aliceBody {
			t.Fatalf("alice call 2 (spilled): status=%d gotBob=%v gotStartup=%v len=%d, want 200 alice (never Bob or startup)", code, strings.Contains(body, `"bob"`), strings.Contains(body, `"startup"`), len(body))
		}
		// Bob's second call still gets Bob.
		if code, body := r3Send(t, p, mm, models.OutgoingOptions{}, bobReq); code != http.StatusOK || body != bobBody {
			t.Fatalf("bob call 2 after alice repeat: status=%d len=%d, want 200 bob", code, len(body))
		}
	})

	// Sites 4 & 5 (strict_dynamicval.go:3840, :3960): Dynamic GET repeat inside
	// one open test with a spilled response echoing the live reqId UUID.
	// Call 1 consumes the spilled mock with UUID-2; call 2 sends UUID-3 and
	// must hit strictDynamicRepeatRead, hydrate the spilled response, AND echo
	// UUID-3 into the returned body.
	t.Run("site4_and_5_dynamic_get_repeat_spilled_with_echo", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		recUUID := "11111111-1111-4111-8111-111111111111"
		liveUUID1 := "22222222-2222-4222-8222-222222222222"
		liveUUID2 := "33333333-3333-4333-8333-333333333333"
		recRespBody := fmt.Sprintf(`{"reqId":"%s","status":"ok","pad":"%s"}`, recUUID, pad)

		src := r3Mock("dyn-get-spilled", ts.Add(time.Second), http.MethodGet, "/items?reqId="+recUUID, "", recRespBody)
		delete(src.Spec.HTTPReq.Header, "Content-Type")
		src.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
		src.TestModeInfo.Lifetime = models.LifetimePerTest
		src.TestModeInfo.LifetimeDerived = true
		src.TestModeInfo.IsFiltered = true

		d := newStoreWith(t, 0, src)
		defer func() { _ = d.Close() }()
		if got := d.SpilledResponses(); got != 1 {
			t.Fatalf("SpilledResponses = %d, want 1", got)
		}
		loaded, err := d.LoadAll()
		if err != nil || len(loaded) != 1 || !loaded[0].HasSpilledResponse() || loaded[0].Spec.HTTPResp != nil {
			t.Fatalf("expected 1 spilled mock, got len=%d err=%v", len(loaded), err)
		}

		p := startedDrainProxy(t, 10)
		p.learnTracker = learn.NewTracker()
		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		wireRecordedAllForTest(mm, loaded)
		mm.SetMocksWithWindow(loaded, nil, models.BaseTime, ts.Add(time.Hour))
		mm.ServeExactTest("test-1", loaded)

		req1 := fmt.Sprintf("GET /items?reqId=%s HTTP/1.1\r\nHost: deps.example\r\n\r\n", liveUUID1)
		code1, body1 := r3Send(t, p, mm, models.OutgoingOptions{}, req1)
		if code1 != http.StatusOK || !strings.Contains(body1, liveUUID1) {
			t.Fatalf("call 1: status=%d hasUUID1=%v len=%d, want 200 with echoed %s", code1, strings.Contains(body1, liveUUID1), len(body1), liveUUID1)
		}

		req2 := fmt.Sprintf("GET /items?reqId=%s HTTP/1.1\r\nHost: deps.example\r\n\r\n", liveUUID2)
		code2, body2 := r3Send(t, p, mm, models.OutgoingOptions{}, req2)
		if code2 != http.StatusOK {
			t.Fatalf("call 2 (spilled dynamic GET repeat): status=%d, want 200", code2)
		}
		if !strings.Contains(body2, liveUUID2) {
			t.Fatalf("call 2 (spilled dynamic GET repeat): echoed UUID %s missing from hydrated response body (hasRecUUID=%v len=%d)", liveUUID2, strings.Contains(body2, recUUID), len(body2))
		}
	})
}
