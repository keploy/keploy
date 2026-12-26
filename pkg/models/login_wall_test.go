package models

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestLoginWall_CookieNormalizationAndTenantHeaders(t *testing.T) {
	for _, lb := range LoadBalancerCookieNames {
		if !IsLoadBalancerCookieName(lb) || !IsLoadBalancerCookieName(strings.ToUpper(lb)) {
			t.Fatalf("expected %q to be recognized as LB cookie", lb)
		}
	}
	if got := NormalizeLoginWallCookie("AWSALB=abc; AWSALBCORS=def; GCLB=xyz"); got != "" {
		t.Fatalf("LB-only cookies must normalize empty, got %q", got)
	}
	if got := NormalizeLoginWallCookie("AWSALB=abc; sid=userA; ARRAffinity=node1; pref=dark"); got != "sid=userA; pref=dark" {
		t.Fatalf("unexpected cookie normalization: got %q", got)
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
