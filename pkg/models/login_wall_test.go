package models

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"
)

func makeLoginWallTestJWT(sub, jti string) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	pay := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"iss":"https://auth.example","sub":%q,"jti":%q}`, sub, jti)))
	return "Bearer " + hdr + "." + pay + ".sig"
}

func TestLoginWall_CookieNormalizationAndTenantHeaders(t *testing.T) {
	for _, lb := range LoadBalancerCookieNames {
		if !IsLoadBalancerCookieName(lb) || !IsLoadBalancerCookieName(strings.ToUpper(lb)) {
			t.Fatalf("expected %q to be recognized as LB cookie", lb)
		}
	}
	if got := NormalizeLoginWallCookie("AWSALB=abc; AWSALBCORS=def; GCLB=xyz"); got != "" {
		t.Fatalf("LB-only cookies must normalize empty, got %q", got)
	}
	if got := NormalizeLoginWallCookie("AWSALB=abc; sid=userA; ARRAffinity=node1; _ga=GA1.2.111; _gid=GA1.2.222; pref=dark"); got != "pref=dark; sid=userA" {
		t.Fatalf("unexpected cookie normalization: got %q", got)
	}
	if got := NormalizeLoginWallCookie("pref=dark; _ga_XYZ=999; BIGipServerPool1=node2; sid=userA; _fbp=fb.1.2"); got != "pref=dark; sid=userA" {
		t.Fatalf("cookie reorder + analytics/BIGip strip mismatch: got %q", got)
	}
	if !IsAnalyticsCookieName("_ga") || !IsAnalyticsCookieName("_GA_12345") || !IsAnalyticsCookieName("_hjSessionUser_1") || IsAnalyticsCookieName("sid") {
		t.Fatal("analytics cookie classification mismatch")
	}
	if IsLoginWallHeader("x-amz-security-token") {
		t.Fatal("x-amz-security-token must be excluded from login wall")
	}
	if !IsLoginWallHeader("authorization") || !IsLoginWallHeader("cookie") || !IsLoginWallHeader("x-tenant") {
		t.Fatal("authorization, cookie, and x-tenant must be login wall headers")
	}
	if !IsTenantWallHeader("X-Tenant-ID") || IsTenantWallHeader("authorization") {
		t.Fatal("tenant header classification mismatch")
	}
}

func TestLoginWall_RenewalOverlapTwoUsersAndTenantRename(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	t.Run("non_overlapping_renewal_allows_own_refuses_other_test", func(t *testing.T) {
		var ws []TestWindow
		for i := 1; i <= 10; i++ {
			s := t0.Add(time.Duration(i*10) * time.Second)
			ws = append(ws, TestWindow{TestCase: fmt.Sprintf("test-%d", i), Start: s, End: s.Add(5 * time.Second)})
		}
		idx := NewLoginWallIndex(NewWindowSchedule(ws))
		for i := 1; i <= 10; i++ {
			tok := "Bearer ya29-token-1"
			if i >= 6 {
				tok = "Bearer ya29-token-2"
			}
			idx.AddRecording("api.example.com", t0.Add(time.Duration(i*10+2)*time.Second), map[string]string{
				"authorization": tok,
			}, nil)
		}
		idx.Finalize()

		// Own recording in test-6: non-overlapping -> allowed (served with notice).
		if refused, _ := idx.Evaluate(LoginWallQuery{
			Host:            "api.example.com",
			OpenTest:        "test-6",
			OwnedByOpenTest: true,
			LiveLower:       map[string]string{"authorization": "Bearer ya29-token-1"},
			RecLower:        map[string]string{"authorization": "Bearer ya29-token-2"},
		}); refused {
			t.Fatal("non-overlapping renewal must NOT refuse own recording")
		}
		// Another test's recording: always refused.
		if refused, hdrs := idx.Evaluate(LoginWallQuery{
			Host:            "api.example.com",
			OpenTest:        "test-6",
			OwnedByOpenTest: false,
			LiveLower:       map[string]string{"authorization": "Bearer ya29-token-1"},
			RecLower:        map[string]string{"authorization": "Bearer ya29-token-2"},
		}); !refused || len(hdrs) != 1 || hdrs[0] != "authorization" {
			t.Fatalf("other test recording with different login must be refused, got refused=%v hdrs=%v", refused, hdrs)
		}
	})

	t.Run("overlapping_sequential_renewal_3plus_tests_allows_own", func(t *testing.T) {
		var ws []TestWindow
		for i := 1; i <= 10; i++ {
			s := t0.Add(time.Duration(i*2) * time.Second)
			ws = append(ws, TestWindow{TestCase: fmt.Sprintf("test-%d", i), Start: s, End: s.Add(5 * time.Second)})
		}
		idx := NewLoginWallIndex(NewWindowSchedule(ws))
		for i := 1; i <= 10; i++ {
			tok := "Bearer ya29-token-1"
			if i >= 6 {
				tok = "Bearer ya29-token-2"
			}
			idx.AddRecording("api.example.com", t0.Add(time.Duration(i*2+1)*time.Second), map[string]string{
				"authorization": tok,
			}, nil)
		}
		idx.Finalize()

		// Tests overlap continuously, T1 in 1-5 and T2 in 6-10 strictly sequential (>= 3 each):
		// own recording stays allowed.
		if refused, _ := idx.Evaluate(LoginWallQuery{
			Host:            "api.example.com",
			OpenTest:        "test-6",
			OwnedByOpenTest: true,
			LiveLower:       map[string]string{"authorization": "Bearer ya29-token-1"},
			RecLower:        map[string]string{"authorization": "Bearer ya29-token-2"},
		}); refused {
			t.Fatal("strictly sequential >=3-test overlapping renewal must NOT refuse own recording")
		}
	})

	t.Run("overlapping_two_users_interleaved_refuses_own", func(t *testing.T) {
		var ws []TestWindow
		for i := 1; i <= 8; i++ {
			s := t0.Add(time.Duration(i*2) * time.Second)
			ws = append(ws, TestWindow{TestCase: fmt.Sprintf("test-%d", i), Start: s, End: s.Add(5 * time.Second)})
		}
		idx := NewLoginWallIndex(NewWindowSchedule(ws))
		for i := 1; i <= 8; i++ {
			tok := "Bearer user-alice"
			if i%2 == 0 {
				tok = "Bearer user-bob"
			}
			idx.AddRecording("api.example.com", t0.Add(time.Duration(i*2+1)*time.Second), map[string]string{
				"authorization": tok,
			}, nil)
		}
		idx.Finalize()

		if refused, hdrs := idx.Evaluate(LoginWallQuery{
			Host:            "api.example.com",
			OpenTest:        "test-2",
			OwnedByOpenTest: true,
			LiveLower:       map[string]string{"authorization": "Bearer user-alice"},
			RecLower:        map[string]string{"authorization": "Bearer user-bob"},
		}); !refused || len(hdrs) != 1 || hdrs[0] != "authorization" {
			t.Fatalf("interleaved overlapping two users must refuse own recording, got refused=%v hdrs=%v", refused, hdrs)
		}
	})

	t.Run("overlapping_two_users_one_call_each_refuses_own", func(t *testing.T) {
		ws := []TestWindow{
			{TestCase: "test-1", Start: t0, End: t0.Add(5 * time.Second)},
			{TestCase: "test-2", Start: t0.Add(2 * time.Second), End: t0.Add(7 * time.Second)},
		}
		idx := NewLoginWallIndex(NewWindowSchedule(ws))
		idx.AddRecording("api.example.com", t0.Add(1*time.Second), map[string]string{"authorization": "Bearer user-alice"}, nil)
		idx.AddRecording("api.example.com", t0.Add(4*time.Second), map[string]string{"authorization": "Bearer user-bob"}, nil)
		idx.Finalize()

		// Fewer than 3 tests per value -> NOT a sequential renewal -> refused.
		if refused, _ := idx.Evaluate(LoginWallQuery{
			Host:            "api.example.com",
			OpenTest:        "test-2",
			OwnedByOpenTest: true,
			LiveLower:       map[string]string{"authorization": "Bearer user-alice"},
			RecLower:        map[string]string{"authorization": "Bearer user-bob"},
		}); !refused {
			t.Fatal("two users with 1 call each overlapping must refuse own recording")
		}
	})

	t.Run("live_login_in_open_test_inbound_refuses_even_without_overlap", func(t *testing.T) {
		ws := []TestWindow{
			{TestCase: "test-1", Start: t0, End: t0.Add(2 * time.Second)},
			{TestCase: "test-2", Start: t0.Add(10 * time.Second), End: t0.Add(12 * time.Second)},
		}
		idx := NewLoginWallIndex(NewWindowSchedule(ws))
		idx.AddRecording("api.example.com", t0.Add(1*time.Second), map[string]string{"authorization": "Bearer user-alice"}, nil)
		idx.AddRecording("api.example.com", t0.Add(11*time.Second), map[string]string{"authorization": "Bearer user-bob"}, nil)
		idx.Finalize()

		if refused, hdrs := idx.Evaluate(LoginWallQuery{
			Host:                  "api.example.com",
			OpenTest:              "test-2",
			OwnedByOpenTest:       true,
			LiveLower:             map[string]string{"authorization": "Bearer user-alice"},
			RecLower:              map[string]string{"authorization": "Bearer user-bob"},
			LiveInOpenTestInbound: func(raw, norm string) bool { return raw == "Bearer user-alice" },
		}); !refused || FormatLoginWallRefusalReason(hdrs) != "recording refused: login header authorization differs" {
			t.Fatalf("inbound-passed live login must refuse own recording with header-only reason, got refused=%v hdrs=%v", refused, hdrs)
		}
	})

	t.Run("tenant_wall_and_ci_rename_and_per_host_isolation", func(t *testing.T) {
		idx := NewLoginWallIndex(nil)
		idx.AddRecording("api.example.com", t0, map[string]string{"x-tenant": "acme"}, nil)
		idx.AddRecording("api.example.com", t0.Add(time.Second), map[string]string{"x-tenant": "beta"}, nil)
		idx.Finalize()

		// Live tenant in set -> hard wall even on own recording.
		if refused, hdrs := idx.Evaluate(LoginWallQuery{
			Host:            "api.example.com",
			OpenTest:        "test-2",
			OwnedByOpenTest: true,
			LiveLower:       map[string]string{"x-tenant": "acme"},
			RecLower:        map[string]string{"x-tenant": "beta"},
		}); !refused || len(hdrs) != 1 || hdrs[0] != "x-tenant" {
			t.Fatalf("known tenant in set must hard-wall, got refused=%v hdrs=%v", refused, hdrs)
		}
		// Live tenant NOT in set (CI rename acme-ci) -> allowed.
		if refused, _ := idx.Evaluate(LoginWallQuery{
			Host:            "api.example.com",
			OpenTest:        "test-2",
			OwnedByOpenTest: true,
			LiveLower:       map[string]string{"x-tenant": "acme-ci"},
			RecLower:        map[string]string{"x-tenant": "beta"},
		}); refused {
			t.Fatal("renamed CI tenant absent from set must NOT be refused")
		}
		// Different host -> per-host isolation, not walled.
		if refused, _ := idx.Evaluate(LoginWallQuery{
			Host:            "other.example.com",
			OpenTest:        "test-2",
			OwnedByOpenTest: true,
			LiveLower:       map[string]string{"x-tenant": "acme"},
			RecLower:        map[string]string{"x-tenant": "beta"},
		}); refused {
			t.Fatal("different host must NOT inherit another host's wall")
		}
	})

	t.Run("lb_cookie_swap_never_refuses_while_session_cookie_walls", func(t *testing.T) {
		idx := NewLoginWallIndex(nil)
		idx.AddRecording("api.example.com", t0, map[string]string{"cookie": "AWSALB=node1; sid=sessA"}, nil)
		idx.AddRecording("api.example.com", t0.Add(time.Second), map[string]string{"cookie": "AWSALB=node2; sid=sessB"}, nil)
		idx.Finalize()

		// Same session cookie, swapped AWSALB -> allowed.
		if refused, _ := idx.Evaluate(LoginWallQuery{
			Host:            "api.example.com",
			OwnedByOpenTest: false,
			LiveLower:       map[string]string{"cookie": "AWSALB=node2; sid=sessA"},
			RecLower:        map[string]string{"cookie": "AWSALB=node1; sid=sessA"},
		}); refused {
			t.Fatal("swapped AWSALB with same session cookie must NOT refuse")
		}
		// Different session cookie -> refused on non-owned recording.
		if refused, hdrs := idx.Evaluate(LoginWallQuery{
			Host:            "api.example.com",
			OwnedByOpenTest: false,
			LiveLower:       map[string]string{"cookie": "AWSALB=node1; sid=sessA"},
			RecLower:        map[string]string{"cookie": "AWSALB=node1; sid=sessB"},
		}); !refused || len(hdrs) != 1 || hdrs[0] != "cookie" {
			t.Fatalf("different session cookie must refuse, got refused=%v hdrs=%v", refused, hdrs)
		}
	})
}

func TestLoginWall_ClassifyReadOrderAndInTestRenewal(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	t.Run("mid_test_token_and_cookie_renewal_in_single_short_test_beats_repeat", func(t *testing.T) {
		ws := []TestWindow{{TestCase: "test-1", Start: t0, End: t0.Add(10 * time.Second)}}
		idx := NewLoginWallIndex(NewWindowSchedule(ws))
		idx.AddRecording("api.example.com", t0.Add(1*time.Second), map[string]string{"authorization": "Bearer tok-1", "cookie": "sid=s1; _ga=GA1.1"}, nil)
		idx.AddRecording("api.example.com", t0.Add(3*time.Second), map[string]string{"authorization": "Bearer tok-2", "cookie": "sid=s2; _ga=GA1.2"}, nil)
		idx.Finalize()

		// Unused own call 2 (tok-2, strictly later, tok-1 never comes back) -> Tier 2 (OwnRenewal),
		// beating used call 1 (tok-1) at Tier 3 (OwnRepeatSame).
		tier2, _ := idx.ClassifyLoginReadCandidate(LoginReadQuery{
			Host:            "api.example.com",
			OpenTest:        "test-1",
			OwnedByOpenTest: true,
			LiveLower:       map[string]string{"authorization": "Bearer tok-1", "cookie": "sid=s1; _ga=GA1.9"},
			RecLower:        map[string]string{"authorization": "Bearer tok-2", "cookie": "sid=s2; _ga=GA1.2"},
		})
		if tier2 != LoginReadTierOwnRenewal {
			t.Fatalf("mid-test renewal unused mock tier = %v, want %v", tier2, LoginReadTierOwnRenewal)
		}
		tier3, _ := idx.ClassifyLoginReadCandidate(LoginReadQuery{
			Host:            "api.example.com",
			OpenTest:        "test-1",
			OwnedByOpenTest: true,
			Used:            true,
			LiveLower:       map[string]string{"authorization": "Bearer tok-1", "cookie": "sid=s1; _ga=GA1.9"},
			RecLower:        map[string]string{"authorization": "Bearer tok-1", "cookie": "sid=s1; _ga=GA1.1"},
		})
		if tier3 != LoginReadTierOwnRepeatSame {
			t.Fatalf("used same-login repeat tier = %v, want %v", tier3, LoginReadTierOwnRepeatSame)
		}
		if tier2 >= tier3 {
			t.Fatalf("renewal tier (%v) must outrank repeat tier (%v)", tier2, tier3)
		}
	})

	t.Run("two_jwt_users_in_same_test_never_renewal", func(t *testing.T) {
		ws := []TestWindow{{TestCase: "test-1", Start: t0, End: t0.Add(10 * time.Second)}}
		jwtA := makeLoginWallTestJWT("alice", "j1")
		jwtB := makeLoginWallTestJWT("bob", "j2")
		idx := NewLoginWallIndex(NewWindowSchedule(ws))
		idx.AddRecording("api.example.com", t0.Add(1*time.Second), map[string]string{"authorization": jwtA}, nil)
		idx.AddRecording("api.example.com", t0.Add(3*time.Second), map[string]string{"authorization": jwtB}, nil)
		idx.Finalize()

		tier, hdrs := idx.ClassifyLoginReadCandidate(LoginReadQuery{
			Host:            "api.example.com",
			OpenTest:        "test-1",
			OwnedByOpenTest: true,
			LiveLower:       map[string]string{"authorization": jwtA},
			RecLower:        map[string]string{"authorization": jwtB},
		})
		if tier != LoginReadTierRefused || len(hdrs) != 1 || hdrs[0] != "authorization" {
			t.Fatalf("different JWT sub in same test must be refused, got tier=%v hdrs=%v", tier, hdrs)
		}
	})

	t.Run("overlapping_retry_repeats_own_while_other_user_unused_refused", func(t *testing.T) {
		ws := []TestWindow{
			{TestCase: "test-B", Start: t0, End: t0.Add(5 * time.Second)},
			{TestCase: "test-A", Start: t0.Add(1 * time.Second), End: t0.Add(6 * time.Second)},
		}
		for _, tc := range []struct {
			name string
			hdr  string
			valB string
			valA string
		}{
			{"token", "authorization", "Bearer tok-B", "Bearer tok-A"},
			{"cookie", "cookie", "AWSALB=n1; sid=sess-B; _ga=GA1.1", "AWSALB=n2; sid=sess-A; _ga=GA1.2"},
			{"tenant", "x-tenant", "tenant-B", "tenant-A"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				idx := NewLoginWallIndex(NewWindowSchedule(ws))
				idx.AddRecording("api.example.com", t0.Add(1*time.Second), map[string]string{tc.hdr: tc.valB}, nil)
				idx.AddRecording("api.example.com", t0.Add(3*time.Second), map[string]string{tc.hdr: tc.valA}, nil)
				idx.Finalize()

				// Unused overlapping A recording -> refused for B's retry.
				tierA, _ := idx.ClassifyLoginReadCandidate(LoginReadQuery{
					Host:            "api.example.com",
					OpenTest:        "test-B",
					OwnedByOpenTest: true,
					Concurrent:      true,
					LiveLower:       map[string]string{tc.hdr: tc.valB},
					RecLower:        map[string]string{tc.hdr: tc.valA},
				})
				if tierA != LoginReadTierRefused {
					t.Fatalf("%s: unused other-user overlapping recording must be refused, got tier=%v", tc.name, tierA)
				}
				// Used B recording previously served to B -> Tier 3 repeat for READ.
				tierBRead, _ := idx.ClassifyLoginReadCandidate(LoginReadQuery{
					Host:            "api.example.com",
					OpenTest:        "test-B",
					OwnedByOpenTest: true,
					Concurrent:      true,
					Used:            true,
					ServedToLiveKey: true,
					LiveLower:       map[string]string{tc.hdr: tc.valB},
					RecLower:        map[string]string{tc.hdr: tc.valB},
				})
				if tierBRead != LoginReadTierOwnRepeatSame {
					t.Fatalf("%s: used own concurrent repeat must get Tier 3, got %v", tc.name, tierBRead)
				}
				// WRITE must never repeat through Tier 3.
				tierBWrite, _ := idx.ClassifyLoginReadCandidate(LoginReadQuery{
					Host:            "api.example.com",
					OpenTest:        "test-B",
					OwnedByOpenTest: true,
					Concurrent:      true,
					Used:            true,
					ServedToLiveKey: true,
					IsWrite:         true,
					LiveLower:       map[string]string{tc.hdr: tc.valB},
					RecLower:        map[string]string{tc.hdr: tc.valB},
				})
				if tierBWrite != LoginReadTierRefused {
					t.Fatalf("%s: write must never repeat through Tier 3, got %v", tc.name, tierBWrite)
				}
			})
		}
	})

	t.Run("polling_same_login_unused_beats_repeat_and_fresh_token_unchanged", func(t *testing.T) {
		ws := []TestWindow{{TestCase: "test-1", Start: t0, End: t0.Add(10 * time.Second)}}
		idx := NewLoginWallIndex(NewWindowSchedule(ws))
		idx.AddRecording("api.example.com", t0.Add(1*time.Second), map[string]string{"authorization": "Bearer tok-1"}, nil)
		idx.AddRecording("api.example.com", t0.Add(2*time.Second), map[string]string{"authorization": "Bearer tok-1"}, nil)
		idx.Finalize()

		tierUnused, _ := idx.ClassifyLoginReadCandidate(LoginReadQuery{
			Host:            "api.example.com",
			OpenTest:        "test-1",
			OwnedByOpenTest: true,
			LiveLower:       map[string]string{"authorization": "Bearer tok-1"},
			RecLower:        map[string]string{"authorization": "Bearer tok-1"},
		})
		if tierUnused != LoginReadTierOwnUnusedSame {
			t.Fatalf("unused same-login polling call tier = %v, want Tier 1", tierUnused)
		}
		// Fresh token unseen in recording -> Tier 1 on own unused (unchanged behavior).
		tierFresh, _ := idx.ClassifyLoginReadCandidate(LoginReadQuery{
			Host:            "api.example.com",
			OpenTest:        "test-1",
			OwnedByOpenTest: true,
			LiveLower:       map[string]string{"authorization": "Bearer brand-new-replay-tok"},
			RecLower:        map[string]string{"authorization": "Bearer tok-1"},
		})
		if tierFresh != LoginReadTierOwnUnusedSame {
			t.Fatalf("fresh replay token not in recording tier = %v, want Tier 1", tierFresh)
		}
	})

	t.Run("sliding_session_cookie_set_cookie_chain_links_transitively_without_leaking_other_users", func(t *testing.T) {
		var ws []TestWindow
		for i := 1; i <= 10; i++ {
			s := t0.Add(time.Duration(i*5) * time.Second)
			ws = append(ws, TestWindow{TestCase: fmt.Sprintf("test-%d", i), Start: s, End: s.Add(2 * time.Second)})
		}
		idx := NewLoginWallIndex(NewWindowSchedule(ws))
		// Custom non-LB sliding cookie rotated on every background /status response: v1 -> v2 -> ... -> v10.
		for i := 1; i <= 9; i++ {
			reqH := map[string]string{"authorization": "Bearer app-tok", "cookie": fmt.Sprintf("x_slide_sid=v%d", i)}
			respH := map[string]string{"set-cookie": fmt.Sprintf("x_slide_sid=v%d; Path=/; Expires=Sat, 26 Dec 2026 12:00:00 GMT; HttpOnly", i+1)}
			idx.AddRecording("api.example.com", t0.Add(time.Duration(i*5-1)*time.Second), reqH, nil)
			idx.AddCookieRenewalResponse("api.example.com", reqH, respH, nil)
		}
		// Tests 1..10 recorded /me with v1..v10; another unrelated user B has x_slide_sid=otherUserB.
		for i := 1; i <= 10; i++ {
			idx.AddRecording("api.example.com", t0.Add(time.Duration(i*5+1)*time.Second), map[string]string{
				"authorization": "Bearer app-tok",
				"cookie":        fmt.Sprintf("x_slide_sid=v%d", i),
			}, nil)
		}
		idx.AddRecording("api.example.com", t0.Add(60*time.Second), map[string]string{
			"authorization": "Bearer app-tok",
			"cookie":        "x_slide_sid=otherUserB",
		}, nil)
		idx.Finalize()

		// Replay: background polling already advanced live cookie to v10 when test-1 runs (recorded v1).
		if !idx.SameCookieLogin("api.example.com", "x_slide_sid=v10", "x_slide_sid=v1") {
			t.Fatal("v10 and v1 linked by Set-Cookie chain must count as same login")
		}
		if refused, _ := idx.Evaluate(LoginWallQuery{
			Host:            "api.example.com",
			OpenTest:        "test-1",
			OwnedByOpenTest: true,
			LiveLower:       map[string]string{"authorization": "Bearer app-tok", "cookie": "x_slide_sid=v10"},
			RecLower:        map[string]string{"authorization": "Bearer app-tok", "cookie": "x_slide_sid=v1"},
		}); refused {
			t.Fatal("sliding cookie v10 linked via Set-Cookie chain to v1 must NOT refuse test-1")
		}
		tier1, _ := idx.ClassifyLoginReadCandidate(LoginReadQuery{
			Host:            "api.example.com",
			OpenTest:        "test-1",
			OwnedByOpenTest: true,
			LiveLower:       map[string]string{"authorization": "Bearer app-tok", "cookie": "x_slide_sid=v10"},
			RecLower:        map[string]string{"authorization": "Bearer app-tok", "cookie": "x_slide_sid=v1"},
		})
		if tier1 != LoginReadTierOwnUnusedSame {
			t.Fatalf("sliding cookie v10 -> v1 tier = %v, want Tier 1", tier1)
		}
		// Unrelated user B with SAME app Authorization token MUST stay hard-walled!
		if idx.SameCookieLogin("api.example.com", "x_slide_sid=v10", "x_slide_sid=otherUserB") {
			t.Fatal("unrelated user cookie MUST NOT link to v1..v10 chain")
		}
		if refused, hdrs := idx.Evaluate(LoginWallQuery{
			Host:            "api.example.com",
			OpenTest:        "test-1",
			OwnedByOpenTest: false,
			LiveLower:       map[string]string{"authorization": "Bearer app-tok", "cookie": "x_slide_sid=v10"},
			RecLower:        map[string]string{"authorization": "Bearer app-tok", "cookie": "x_slide_sid=otherUserB"},
		}); !refused || len(hdrs) != 1 || hdrs[0] != "cookie" {
			t.Fatalf("unrelated user B cookie must remain hard-walled, got refused=%v hdrs=%v", refused, hdrs)
		}
	})

	t.Run("workload_serviceaccount_tokens_never_refused_while_user_tokens_stay_walled", func(t *testing.T) {
		mkJWT := func(sub, iss, aud string) string {
			h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`))
			p := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"` + sub + `","iss":"` + iss + `","aud":"` + aud + `"}`))
			return h + "." + p + ".sig"
		}
		saA := mkJWT("system:serviceaccount:prod:api", "https://cluster-a.k8s", "sts.amazonaws.com")
		saB := mkJWT("system:serviceaccount:ci:runner", "https://cluster-b.k8s", "https://vault.local")
		userAlice := mkJWT("alice@corp", "https://idp.test", "api")
		userBob := mkJWT("bob@corp", "https://idp.test", "api")

		if !BothWorkloadTokens(saA, saB) || !BothWorkloadTokens("Bearer "+saA, "Bearer "+saB) {
			t.Fatal("two system:serviceaccount: tokens must return true for BothWorkloadTokens")
		}
		if BothWorkloadTokens(saA, userBob) || BothWorkloadTokens(userAlice, userBob) {
			t.Fatal("non-serviceaccount user tokens must return false for BothWorkloadTokens")
		}
		if HasDifferentReadableLoginUser("authorization", "Bearer "+saA, "Bearer "+saB) {
			t.Fatal("two workload tokens must NOT trigger HasDifferentReadableLoginUser")
		}
		if !HasDifferentReadableLoginUser("authorization", "Bearer "+userAlice, "Bearer "+userBob) {
			t.Fatal("two different human user JWTs MUST still trigger HasDifferentReadableLoginUser")
		}
		// ClassifyLoginReadCandidate must admit two workload SA tokens even when
		// the caller's HasDifferentReadableUser callback flags them (HTTP/1.1),
		// both for unused (Tier 2 renewal) and repeated reads (Tier 3), while
		// refusing human user JWTs.
		idxWL := NewLoginWallIndex(nil)
		idxWL.AddRecording("svc.local", time.Now(), map[string]string{"authorization": "Bearer " + saA, "x-tenant-id": "acme"}, nil)
		idxWL.Finalize()
		flagAllDiff := func(_, recRaw, liveRaw string) bool { return recRaw != liveRaw }
		if tier, hdrs := idxWL.ClassifyLoginReadCandidate(LoginReadQuery{
			Host:                     "svc.local",
			OpenTest:                 "t1",
			OwnedByOpenTest:          true,
			LiveLower:                map[string]string{"authorization": "Bearer " + saB, "x-tenant-id": "acme"},
			RecLower:                 map[string]string{"authorization": "Bearer " + saA, "x-tenant-id": "acme"},
			HasDifferentReadableUser: flagAllDiff,
		}); tier != LoginReadTierOwnRenewal || len(hdrs) != 0 {
			t.Fatalf("workload SA tokens unused want Tier 2 renewal, got tier=%v hdrs=%v", tier, hdrs)
		}
		if tier, hdrs := idxWL.ClassifyLoginReadCandidate(LoginReadQuery{
			Host:                     "svc.local",
			OpenTest:                 "t1",
			OwnedByOpenTest:          true,
			Used:                     true,
			LiveLower:                map[string]string{"authorization": "Bearer " + saB, "x-tenant-id": "acme"},
			RecLower:                 map[string]string{"authorization": "Bearer " + saA, "x-tenant-id": "acme"},
			HasDifferentReadableUser: flagAllDiff,
		}); tier != LoginReadTierOwnRepeatSame || len(hdrs) != 0 {
			t.Fatalf("workload SA tokens repeated read want Tier 3 repeat, got tier=%v hdrs=%v", tier, hdrs)
		}
		if tier, _ := idxWL.ClassifyLoginReadCandidate(LoginReadQuery{
			Host:                     "svc.local",
			OpenTest:                 "t1",
			OwnedByOpenTest:          true,
			LiveLower:                map[string]string{"authorization": "Bearer " + userBob, "x-tenant-id": "acme"},
			RecLower:                 map[string]string{"authorization": "Bearer " + userAlice, "x-tenant-id": "acme"},
			HasDifferentReadableUser: flagAllDiff,
		}); tier != LoginReadTierRefused {
			t.Fatalf("human user JWTs Bob vs Alice must be refused, got tier=%v", tier)
		}
	})

	t.Run("request_person_identity_and_filter_candidates_header_idtoken_obo_and_workload_exempt", func(t *testing.T) {
		mkJWT := func(sub, email, jti string) string {
			h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
			p := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"iss":"https://login.example.test","sub":%q,"email":%q,"jti":%q}`, sub, email, jti)))
			return h + "." + p + ".sig"
		}
		aliceRec := mkJWT("00u1a4c8d3", "alice@example.test", "j1")
		bobRec := mkJWT("00u2b7k9q1", "bob@example.test", "j2")
		bobFresh := mkJWT("00u2b7k9q1", "bob@example.test", "j3")
		charlie := mkJWT("00u3c9m1z9", "charlie@example.test", "j4")
		saA := mkJWT("system:serviceaccount:shop:api", "", "j5")
		saB := mkJWT("system:serviceaccount:shop:worker", "", "j6")

		// 1. Header Bearer JWT
		pAliceH := RequestPersonIdentity(map[string]string{"Authorization": "Bearer " + aliceRec}, `{"client":"shop-web"}`)
		pBobH := RequestPersonIdentity(map[string]string{"Authorization": "Bearer " + bobRec}, `{"client":"shop-web"}`)
		pBobFreshH := RequestPersonIdentity(map[string]string{"Authorization": "Bearer " + bobFresh}, `{"client":"shop-web"}`)
		if pAliceH == "" || pBobH == "" || pAliceH == pBobH || pBobH != pBobFreshH {
			t.Fatalf("header person mismatch: alice=%q bob=%q bobFresh=%q", pAliceH, pBobH, pBobFreshH)
		}
		if idxs, matched := FilterPersonCandidates(pBobFreshH, []string{pAliceH, pBobH}); !matched || len(idxs) != 1 || idxs[0] != 1 {
			t.Fatalf("header bob-first want [1] matched=true, got %v matched=%v", idxs, matched)
		}

		// 2. JSON id_token body
		pAliceID := RequestPersonIdentity(nil, `{"id_token":"`+aliceRec+`","client":"shop-web"}`)
		pBobID := RequestPersonIdentity(nil, `{"id_token":"`+bobRec+`","client":"shop-web"}`)
		pBobFreshID := RequestPersonIdentity(nil, `{"id_token":"`+bobFresh+`","client":"shop-web"}`)
		if pAliceID == "" || pBobID == "" || pAliceID == pBobID || pBobID != pBobFreshID {
			t.Fatalf("id_token person mismatch: alice=%q bob=%q bobFresh=%q", pAliceID, pBobID, pBobFreshID)
		}
		if idxs, matched := FilterPersonCandidates(pBobFreshID, []string{pAliceID, pBobID}); !matched || len(idxs) != 1 || idxs[0] != 1 {
			t.Fatalf("id_token bob-first want [1] matched=true, got %v matched=%v", idxs, matched)
		}

		// 3. OBO form assertion (with shared Basic client auth header too)
		basicClient := map[string]string{"Authorization": "Basic Y2xpZW50OnNlY3JldA=="}
		pAliceOBO := RequestPersonIdentity(basicClient, "grant_type=urn%3Aietf%3Aparams%3Aoauth%3Agrant-type%3Ajwt-bearer&assertion="+aliceRec)
		pBobOBO := RequestPersonIdentity(basicClient, "grant_type=urn%3Aietf%3Aparams%3Aoauth%3Agrant-type%3Ajwt-bearer&assertion="+bobRec)
		pBobFreshOBO := RequestPersonIdentity(basicClient, "grant_type=urn%3Aietf%3Aparams%3Aoauth%3Agrant-type%3Ajwt-bearer&assertion="+bobFresh)
		if pAliceOBO == "" || pBobOBO == "" || pAliceOBO == pBobOBO || pBobOBO != pBobFreshOBO {
			t.Fatalf("obo person mismatch: alice=%q bob=%q bobFresh=%q", pAliceOBO, pBobOBO, pBobFreshOBO)
		}
		if idxs, matched := FilterPersonCandidates(pBobFreshOBO, []string{pAliceOBO, "", pBobOBO}); !matched || len(idxs) != 2 || idxs[0] != 2 || idxs[1] != 1 {
			t.Fatalf("obo bob-first want [2, 1] matched=true, got %v matched=%v", idxs, matched)
		}

		// 4. Unrecorded person (charlie) drops nothing
		pCharlie := RequestPersonIdentity(map[string]string{"Authorization": "Bearer " + charlie}, "")
		if idxs, matched := FilterPersonCandidates(pCharlie, []string{pAliceH, pBobH}); matched || len(idxs) != 2 || idxs[0] != 0 || idxs[1] != 1 {
			t.Fatalf("unrecorded person want unchanged [0, 1] matched=false, got %v matched=%v", idxs, matched)
		}

		// 5. Kubernetes workload SA tokens return "" (never filtered by person rule)
		if p := RequestPersonIdentity(map[string]string{"Authorization": "Bearer " + saA}, "WebIdentityToken="+saB); p != "" {
			t.Fatalf("workload SA tokens must return empty person identity, got %q", p)
		}

		// 6. Masked Authorization: Basic header + readable JSON id_token MUST match live unmasked Basic + id_token.
		pBobMaskedHdr := RequestPersonIdentity(map[string]string{"Authorization": "[KEPLOY-REDACTED:auth]"}, `{"id_token":"`+bobRec+`"}`)
		pBobLiveBasic := RequestPersonIdentity(basicClient, `{"id_token":"`+bobFresh+`"}`)
		if pBobMaskedHdr == "" || pBobMaskedHdr != pBobLiveBasic {
			t.Fatalf("masked Basic + id_token must match live Basic + id_token: rec=%q live=%q", pBobMaskedHdr, pBobLiveBasic)
		}

		// 7. Google sign-in credential=<jwt> form field and nested JSON {"auth":{"id_token":...}}
		pAliceCred := RequestPersonIdentity(nil, "credential="+aliceRec+"&g_csrf_token=1")
		pBobCred := RequestPersonIdentity(nil, "credential="+bobRec+"&g_csrf_token=2")
		pBobCredFresh := RequestPersonIdentity(nil, "credential="+bobFresh+"&g_csrf_token=3")
		if pAliceCred == "" || pBobCred == "" || pAliceCred == pBobCred || pBobCred != pBobCredFresh {
			t.Fatalf("credential form field person mismatch: alice=%q bob=%q fresh=%q", pAliceCred, pBobCred, pBobCredFresh)
		}
		pAliceNested := RequestPersonIdentity(nil, `{"auth":{"id_token":"`+aliceRec+`"},"client":"web"}`)
		pBobNested := RequestPersonIdentity(nil, `{"auth":{"id_token":"`+bobRec+`"},"client":"web"}`)
		if pAliceNested == "" || pBobNested == "" || pAliceNested == pBobNested || pBobNested != pBobFreshID {
			t.Fatalf("nested id_token person mismatch: alice=%q bob=%q", pAliceNested, pBobNested)
		}

		// 8. idToken/accessToken camelCase, Django user_id, Laravel numeric sub, Firebase uid, and non-JWT "token":"v1.2.3"
		mkRawJWT := func(payloadJSON string) string {
			h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256"}`))
			p := base64.RawURLEncoding.EncodeToString([]byte(payloadJSON))
			return h + "." + p + ".sig"
		}
		djA := mkRawJWT(`{"user_id":7,"jti":"1"}`)
		djB := mkRawJWT(`{"user_id":8,"jti":"2"}`)
		laA := mkRawJWT(`{"sub":7,"jti":"1"}`)
		laB := mkRawJWT(`{"sub":8,"jti":"2"}`)
		fbA := mkRawJWT(`{"sub":"firebase-sa@proj.iam","uid":"alice-uid"}`)
		fbB := mkRawJWT(`{"sub":"firebase-sa@proj.iam","uid":"bob-uid"}`)
		if pa, pb := RequestPersonIdentity(nil, `{"idToken":"`+aliceRec+`"}`), RequestPersonIdentity(nil, `{"idToken":"`+bobRec+`"}`); pa == "" || pb == "" || pa == pb {
			t.Fatalf("camelCase idToken must distinguish users: %q vs %q", pa, pb)
		}
		if pa, pb := RequestPersonIdentity(nil, `{"token":"v1.2.3","accessToken":"`+aliceRec+`"}`), RequestPersonIdentity(nil, `{"token":"v1.2.3","accessToken":"`+bobRec+`"}`); pa == "" || pb == "" || pa == pb {
			t.Fatalf("version-shaped token must not hide real accessToken JWT: %q vs %q", pa, pb)
		}
		if pa, pb := RequestPersonIdentity(nil, `{"access_token":"`+djA+`"}`), RequestPersonIdentity(nil, `{"access_token":"`+djB+`"}`); pa == "" || pb == "" || pa == pb {
			t.Fatalf("Django numeric user_id JWT must distinguish users: %q vs %q", pa, pb)
		}
		if pa, pb := RequestPersonIdentity(nil, `{"access_token":"`+laA+`"}`), RequestPersonIdentity(nil, `{"access_token":"`+laB+`"}`); pa == "" || pb == "" || pa == pb {
			t.Fatalf("Laravel numeric sub JWT must distinguish users: %q vs %q", pa, pb)
		}
		if pa, pb := RequestPersonIdentity(nil, `{"token":"`+fbA+`"}`), RequestPersonIdentity(nil, `{"token":"`+fbB+`"}`); pa == "" || pb == "" || pa == pb {
			t.Fatalf("Firebase custom token uid must distinguish users: %q vs %q", pa, pb)
		}

		// 9. Unmasked Bearer <alice> + shared body JWT must keep Alice and Bob distinct;
		// token must take precedence over client_assertion in form/JSON body.
		sharedApp := mkJWT("https://idp.example", "app-client-1", "a1")
		if pa, pb := RequestPersonIdentity(map[string]string{"Authorization": "Bearer " + aliceRec}, `{"client_assertion":"`+sharedApp+`"}`),
			RequestPersonIdentity(map[string]string{"Authorization": "Bearer " + bobRec}, `{"client_assertion":"`+sharedApp+`"}`); pa == "" || pb == "" || pa == pb {
			t.Fatalf("Bearer header person must not be hidden by shared body JWT: %q vs %q", pa, pb)
		}
		if pa, pb := RequestPersonIdentity(nil, "client_assertion="+sharedApp+"&token="+aliceRec),
			RequestPersonIdentity(nil, "client_assertion="+sharedApp+"&token="+bobRec); pa == "" || pb == "" || pa == pb {
			t.Fatalf("body token must take precedence over client_assertion: %q vs %q", pa, pb)
		}
	})

	t.Run("background_user_wrapping_non_overlapping_tests_refused_while_sequential_renewals_allowed", func(t *testing.T) {
		base := time.Date(2026, 12, 26, 4, 31, 48, 0, time.UTC)
		var wins []TestWindow
		for i := 0; i < 8; i++ {
			st := base.Add(time.Duration(4900+i*350) * time.Millisecond)
			wins = append(wins, TestWindow{
				TestCase: fmt.Sprintf("get-renew-%d", i+1),
				Start:    st,
				End:      st.Add(200 * time.Millisecond),
			})
		}
		idx := NewLoginWallIndex(NewWindowSchedule(wins))
		annHdr := map[string]string{"authorization": "Bearer tok-49915e0d-ann"}
		bobHdr := map[string]string{"authorization": "Bearer tok-81b637d8-bob"}
		// Background user ann before test 1, between tests, and after test 8.
		idx.AddRecording("login.test:8443", base.Add(490*time.Millisecond), annHdr, nil)
		idx.AddRecording("login.test:8443", base.Add(5370*time.Millisecond), annHdr, nil)
		idx.AddRecording("login.test:8443", base.Add(13770*time.Millisecond), annHdr, nil)
		for i := 0; i < 8; i++ {
			idx.AddRecording("login.test:8443", wins[i].Start.Add(50*time.Millisecond), bobHdr, nil)
		}
		idx.Finalize()

		if refused, hdrs := idx.Evaluate(LoginWallQuery{
			Host:            "login.test:8443",
			OpenTest:        "get-renew-1",
			OwnedByOpenTest: true,
			LiveLower:       annHdr,
			RecLower:        bobHdr,
		}); !refused || len(hdrs) != 1 || hdrs[0] != "authorization" {
			t.Fatalf("background user ann must be refused on bob owned mock, got refused=%v hdrs=%v", refused, hdrs)
		}

		// Background user stopping before last test (overlapping timeline, outsideTest mismatch) still refused.
		idxEarly := NewLoginWallIndex(NewWindowSchedule(wins))
		idxEarly.AddRecording("login.test:8443", base.Add(490*time.Millisecond), annHdr, nil)
		idxEarly.AddRecording("login.test:8443", base.Add(5370*time.Millisecond), annHdr, nil)
		for i := 0; i < 8; i++ {
			idxEarly.AddRecording("login.test:8443", wins[i].Start.Add(50*time.Millisecond), bobHdr, nil)
		}
		idxEarly.Finalize()
		if refused, _ := idxEarly.Evaluate(LoginWallQuery{
			Host:            "login.test:8443",
			OpenTest:        "get-renew-1",
			OwnedByOpenTest: true,
			LiveLower:       annHdr,
			RecLower:        bobHdr,
		}); !refused {
			t.Fatal("background user overlapping bob tests must be refused even if stopping before last test")
		}

		// Alternating users across non-overlapping tests (ann, bob, ann, bob) must be refused.
		idxAlt := NewLoginWallIndex(NewWindowSchedule(wins[:4]))
		idxAlt.AddRecording("login.test:8443", wins[0].Start.Add(50*time.Millisecond), annHdr, nil)
		idxAlt.AddRecording("login.test:8443", wins[1].Start.Add(50*time.Millisecond), bobHdr, nil)
		idxAlt.AddRecording("login.test:8443", wins[2].Start.Add(50*time.Millisecond), annHdr, nil)
		idxAlt.AddRecording("login.test:8443", wins[3].Start.Add(50*time.Millisecond), bobHdr, nil)
		idxAlt.Finalize()
		if refused, _ := idxAlt.Evaluate(LoginWallQuery{
			Host:            "login.test:8443",
			OpenTest:        "get-renew-2",
			OwnedByOpenTest: true,
			LiveLower:       annHdr,
			RecLower:        bobHdr,
		}); !refused {
			t.Fatal("alternating non-overlapping users ann/bob must be refused")
		}

		// Controls: sequential renewal (non-overlapping and overlapping) and startup-to-test renewal stay allowed.
		idxSeq := NewLoginWallIndex(NewWindowSchedule(wins[:6]))
		tok1 := map[string]string{"authorization": "Bearer tok-seq-1"}
		tok2 := map[string]string{"authorization": "Bearer tok-seq-2"}
		for i := 0; i < 3; i++ {
			idxSeq.AddRecording("login.test:8443", wins[i].Start.Add(50*time.Millisecond), tok1, nil)
		}
		for i := 3; i < 6; i++ {
			idxSeq.AddRecording("login.test:8443", wins[i].Start.Add(50*time.Millisecond), tok2, nil)
		}
		idxSeq.Finalize()
		if refused, hdrs := idxSeq.Evaluate(LoginWallQuery{
			Host:            "login.test:8443",
			OpenTest:        "get-renew-4",
			OwnedByOpenTest: true,
			LiveLower:       tok1,
			RecLower:        tok2,
		}); refused {
			t.Fatalf("sequential non-overlapping renewal must stay allowed, got refused hdrs=%v", hdrs)
		}

		idxBoot := NewLoginWallIndex(NewWindowSchedule(wins[:3]))
		idxBoot.AddRecording("login.test:8443", base.Add(100*time.Millisecond), tok1, nil)
		for i := 0; i < 3; i++ {
			idxBoot.AddRecording("login.test:8443", wins[i].Start.Add(50*time.Millisecond), tok2, nil)
		}
		idxBoot.Finalize()
		if refused, hdrs := idxBoot.Evaluate(LoginWallQuery{
			Host:            "login.test:8443",
			OpenTest:        "get-renew-1",
			OwnedByOpenTest: true,
			LiveLower:       tok1,
			RecLower:        tok2,
		}); refused {
			t.Fatalf("startup-only token renewing into tests must stay allowed, got refused hdrs=%v", hdrs)
		}
	})
}

func TestSameDynamicRoleSessionName(t *testing.T) {
	uuidBytesA := []byte{0x55, 0x0e, 0x84, 0x00, 0xe2, 0x9b, 0x41, 0xd4, 0xa7, 0x16, 0x44, 0x66, 0x55, 0x44, 0x00, 0x00}
	uuidBytesB := []byte{0x66, 0x1f, 0x95, 0x11, 0xf3, 0xac, 0x42, 0xe5, 0xb8, 0x27, 0x55, 0x77, 0x66, 0x55, 0x11, 0x11}
	uuidBytesSynA := []byte{0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x41, 0x11, 0x81, 0x11, 0x00, 0x00, 0x00, 0x00, 0x00, 0x01}
	uuidBytesSynB := []byte{0x22, 0x22, 0x22, 0x22, 0x22, 0x22, 0x42, 0x22, 0x82, 0x22, 0x00, 0x00, 0x00, 0x00, 0x00, 0x02}

	b64StdA := base64.StdEncoding.EncodeToString(uuidBytesA)
	b64StdB := base64.StdEncoding.EncodeToString(uuidBytesB)
	b64RawStdA := base64.RawStdEncoding.EncodeToString(uuidBytesA)
	b64RawStdB := base64.RawStdEncoding.EncodeToString(uuidBytesB)
	b64URLA := base64.URLEncoding.EncodeToString(uuidBytesA)
	b64URLB := base64.URLEncoding.EncodeToString(uuidBytesB)
	b64RawURLA := base64.RawURLEncoding.EncodeToString(uuidBytesA)
	b64RawURLB := base64.RawURLEncoding.EncodeToString(uuidBytesB)
	b64SynA := base64.RawURLEncoding.EncodeToString(uuidBytesSynA)
	b64SynB := base64.RawURLEncoding.EncodeToString(uuidBytesSynB)

	cases := []struct {
		name string
		rec  string
		live string
		want bool
	}{
		// Positive: exact matches.
		{name: "exact_static", rec: "billing-svc", live: "billing-svc", want: true},
		{name: "exact_sdk", rec: "botocore-session-1700000000", live: "botocore-session-1700000000", want: true},

		// Positive: AWS Go / Java / Rust / JS / botocore SDK session names.
		{name: "aws_sdk_go_epoch_sec", rec: "aws-sdk-go-1700000000", live: "aws-sdk-go-1700000999", want: true},
		{name: "aws_go_sdk_epoch_ns", rec: "aws-go-sdk-1700000000123456789", live: "aws-go-sdk-1700000999987654321", want: true},
		{name: "aws_go_sdk_epoch_ns_h2", rec: "aws-go-sdk-1798258291360126694", live: "aws-go-sdk-1798258879123456789", want: true},
		{name: "botocore_epoch_sec", rec: "botocore-session-1700000000", live: "botocore-session-1778513766", want: true},
		{name: "aws_sdk_java_epoch_ms", rec: "aws-sdk-java-1700000000123", live: "aws-sdk-java-1700000999456", want: true},
		{name: "aws_sdk_rust_epoch_ms", rec: "aws-sdk-rust-1700000000123", live: "aws-sdk-rust-1700000999456", want: true},
		{name: "aws_sdk_js_epoch_ms", rec: "aws-sdk-js-1700000000123", live: "aws-sdk-js-1700000999456", want: true},
		{name: "short_prefix_epoch_sec", rec: "s-1700000000", live: "s-1700000999", want: true},
		{name: "epoch_microseconds", rec: "svc-1700000000123456", live: "svc-1700000999654321", want: true},

		// Positive: ISO / RFC3339 / compact timestamps & dates.
		{name: "prefixed_compact_utc", rec: "svc-20261224T100000Z", live: "svc-20261225T113000Z", want: true},
		{name: "infix_compact_utc", rec: "app-20260324T101500Z-web", live: "app-20260325T112000Z-web", want: true},
		{name: "prefixed_iso_date", rec: "billing-svc-2026-12-24", live: "billing-svc-2026-12-25", want: true},
		{name: "prefixed_rfc3339_z", rec: "billing-svc-2026-12-24T10:00:00Z", live: "billing-svc-2026-12-25T11:30:00Z", want: true},
		{name: "prefixed_rfc3339_frac_offset", rec: "billing-svc-2026-12-24T10:00:00.123456+05:30", live: "billing-svc-2026-12-25T11:30:00.654321-07:00", want: true},
		{name: "prefixed_compact_14digits", rec: "job-20261224100000", live: "job-20261225113000", want: true},

		// Positive: prefixed UUID, base64-UUID, and short hex (>= 6 chars).
		{name: "prefixed_uuid_dash", rec: "svc-550e8400-e29b-41d4-a716-446655440000", live: "svc-661f9511-f3ac-42e5-b827-557766551111", want: true},
		{name: "prefixed_uuid_underscore", rec: "svc_550e8400-e29b-41d4-a716-446655440000", live: "svc_661f9511-f3ac-42e5-b827-557766551111", want: true},
		{name: "prefixed_uuid_colon", rec: "svc:550e8400-e29b-41d4-a716-446655440000", live: "svc:661f9511-f3ac-42e5-b827-557766551111", want: true},
		{name: "prefixed_hex32_uuid", rec: "svc-550e8400e29b41d4a716446655440000", live: "svc-661f9511f3ac42e5b827557766551111", want: true},
		{name: "prefixed_b64_std_uuid", rec: "svc-" + b64StdA, live: "svc-" + b64StdB, want: true},
		{name: "prefixed_b64_rawurl_uuid", rec: "svc-" + b64RawURLA, live: "svc-" + b64RawURLB, want: true},
		{name: "prefixed_short_hex_8", rec: "session-a1b2c3d4", live: "session-e5f60718", want: true},
		{name: "prefixed_short_hex_6", rec: "session-a1b2c3", live: "session-d4e5f6", want: true},
		{name: "prefixed_long_hex_16", rec: "session-a1b2c3d4e5f60718", live: "session-9f8e7d6c5b4a3210", want: true},

		// Positive: Kubernetes pod suffixes.
		{name: "k8s_same_rs_diff_pod", rec: "shop-api-7d9f8b6c5d-x2x4z", live: "shop-api-7d9f8b6c5d-9k3m1", want: true},
		{name: "k8s_diff_rs_diff_pod", rec: "shop-api-7d9f8b6c5d-x2x4z", live: "shop-api-6f4c9d8b7e-p9q2r", want: true},
		{name: "k8s_non_hex_rs_hash", rec: "shop-api-5d8b9g7f4k-x2x4z", live: "shop-api-6c9m4p8r2t-kxmzp", want: true},
		{name: "k8s_single_pod_suffix", rec: "worker-x2x4z", live: "worker-9k3m1", want: true},

		// Positive: standalone dynamic tokens.
		{name: "standalone_uuid", rec: "550e8400-e29b-41d4-a716-446655440000", live: "661f9511-f3ac-42e5-b827-557766551111", want: true},
		{name: "standalone_uuid_http1_syn", rec: "11111111-1111-4111-8111-000000000001", live: "22222222-2222-4222-8222-000000000002", want: true},
		{name: "standalone_b64_std_uuid", rec: b64StdA, live: b64StdB, want: true},
		{name: "standalone_b64_rawstd_uuid", rec: b64RawStdA, live: b64RawStdB, want: true},
		{name: "standalone_b64_url_uuid", rec: b64URLA, live: b64URLB, want: true},
		{name: "standalone_b64_rawurl_uuid", rec: b64RawURLA, live: b64RawURLB, want: true},
		{name: "standalone_b64_syn_uuid", rec: b64SynA, live: b64SynB, want: true},
		{name: "standalone_epoch_sec", rec: "1700000000", live: "1700000999", want: true},
		{name: "standalone_epoch_ms", rec: "1700000000123", live: "1700000999456", want: true},
		{name: "standalone_compact_utc", rec: "20261224T100000Z", live: "20261225T113000Z", want: true},
		{name: "standalone_rfc3339", rec: "2026-12-24T10:00:00Z", live: "2026-12-25T11:30:00Z", want: true},
		{name: "standalone_iso_date", rec: "2026-12-24", live: "2026-12-25", want: true},

		// Negative: empty / whitespace / masked values.
		{name: "both_empty", rec: "", live: "", want: false},
		{name: "rec_empty", rec: "", live: "aws-sdk-go-1700000000", want: false},
		{name: "live_empty", rec: "aws-sdk-go-1700000000", live: "", want: false},
		{name: "whitespace_only", rec: "   ", live: "   ", want: false},
		{name: "masked_redacted_same", rec: "[KEPLOY-REDACTED:session]", live: "[KEPLOY-REDACTED:session]", want: false},
		{name: "masked_stars_same", rec: "svc-***", live: "svc-***", want: false},
		{name: "masked_angle_live", rec: "aws-sdk-go-1700000000", live: "<masked>", want: false},
		{name: "masked_bracket_rec", rec: "[masked]", live: "aws-sdk-go-1700000000", want: false},

		// Negative: different static prefixes.
		{name: "diff_prefix_epoch", rec: "tenant-acme-1700000000", live: "tenant-globex-1700000000", want: false},
		{name: "diff_prefix_epoch_ns", rec: "tenant-a-1798258291360126694", live: "tenant-b-1798258879123456789", want: false},
		{name: "diff_prefix_iso_date", rec: "billing-svc-2026-12-24", live: "orders-svc-2026-12-24", want: false},
		{name: "diff_prefix_short_hex", rec: "alice-a1b2c3d4", live: "bob-e5f60718", want: false},
		{name: "diff_prefix_k8s_pod", rec: "shop-api-7d9f8b6c5d-x2x4z", live: "orders-api-6f4c9d8b7e-p9q2r", want: false},
		{name: "diff_suffix_around_ts", rec: "app-20260324T101500Z-web", live: "app-20260325T112000Z-admin", want: false},

		// Negative: plain word changes, short numeric IDs, account IDs.
		{name: "plain_word_tenant", rec: "tenant-acme", live: "tenant-globex", want: false},
		{name: "plain_word_alpha_beta", rec: "alpha", live: "beta", want: false},
		{name: "plain_word_prod_staging", rec: "prod", live: "staging", want: false},
		{name: "plain_word_hex_letters", rec: "session-facade", live: "session-decade", want: false},
		{name: "plain_word_5char_suffix", rec: "svc-alpha", live: "svc-gamma", want: false},
		{name: "plain_word_node_counter", rec: "svc-node1", live: "svc-node2", want: false},
		{name: "plain_word_region_counter", rec: "svc-east1", live: "svc-west2", want: false},
		{name: "short_tenant_digit", rec: "tenant-7", live: "tenant-8", want: false},
		{name: "short_6_digits", rec: "shop-123456", live: "shop-654321", want: false},
		{name: "account_12_digits", rec: "acct-123456789012", live: "acct-999999999999", want: false},
		{name: "short_hex_under_6", rec: "session-a1b2c", live: "session-d3e4f", want: false},

		// Negative: mixed static vs dynamic and mismatched dynamic types.
		{name: "static_vs_uuid", rec: "admin", live: "550e8400-e29b-41d4-a716-446655440000", want: false},
		{name: "prefixed_static_vs_uuid", rec: "svc-admin", live: "svc-550e8400-e29b-41d4-a716-446655440000", want: false},
		{name: "prefixed_static_vs_epoch", rec: "svc-prod", live: "svc-1700000000", want: false},
		{name: "uuid_vs_timestamp", rec: "550e8400-e29b-41d4-a716-446655440000", live: "2026-12-24T10:00:00Z", want: false},
		{name: "k8s_pod_vs_plain_word", rec: "shop-api-7d9f8b6c5d-x2x4z", live: "shop-api-7d9f8b6c5d-alpha", want: false},
		{name: "cross_role_s3_reader_writer", rec: "acme-s3reader-prod1", live: "acme-s3writer-prod2", want: false},
		{name: "cross_env_v2_billing_payment", rec: "app-v2billing-east1", live: "app-v2payment-west2", want: false},
		{name: "cross_user_after_rs_hash", rec: "svc-a1b2c3d4-user1", live: "svc-a1b2c3d4-user2", want: false},
		{name: "unpadded_22char_non_rfc_uuid_words", rec: "Region1-UserAlice-AppA", live: "Region2-UserBob-OtherQ", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SameDynamicRoleSessionName(tc.rec, tc.live); got != tc.want {
				t.Fatalf("SameDynamicRoleSessionName(%q, %q) = %v, want %v", tc.rec, tc.live, got, tc.want)
			}
			// Symmetric check for all cases.
			if gotRev := SameDynamicRoleSessionName(tc.live, tc.rec); gotRev != tc.want {
				t.Fatalf("SameDynamicRoleSessionName(%q, %q) [reversed] = %v, want %v", tc.live, tc.rec, gotRev, tc.want)
			}
		})
	}
}
