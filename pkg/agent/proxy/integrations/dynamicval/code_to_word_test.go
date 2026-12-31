package dynamicval

import (
	"math/rand"
	"strings"
	"testing"
)

// TestCodeReplacedBySingleCaseWord_Table27 verifies 28 pairs (15 refuse,
// 13 keep; separator tokens stay as in the released version) plus the 5 b64word codes,
// symmetry, TitleCase preservation, and hex/all-digit safety.
func TestCodeReplacedBySingleCaseWord_Table27(t *testing.T) {
	rows := []struct {
		id        int
		name      string
		field     string
		rec       string
		live      string
		want      Verdict
		checkSymm bool
	}{
		// 1-6: UPPER+digit b64word codes & reverse & code->code
		{1, "upper_digit_1KI6_to_shipped", "status", "1KI6", "shipped", VerdictDifferent, true},
		{2, "upper_digit_IE9TYNKL_to_shipped", "status", "IE9TYNKL", "shipped", VerdictDifferent, true},
		{3, "upper_digit_L9GXPE1D_to_shipped", "status", "L9GXPE1D", "shipped", VerdictDifferent, true},
		{4, "rev_shipped_to_1KI6", "status", "shipped", "1KI6", VerdictDifferent, true},
		{5, "rev_shipped_to_IE9TYNKL", "status", "shipped", "IE9TYNKL", VerdictDifferent, true},
		{6, "upper_digit_code_to_code", "code", "1KI6", "9XZ4", VerdictUnclear, true},

		// 7-10: Coupon codes (separators decide nothing and stay as in baseline)
		{7, "coupon_SAVE20_to_shipped", "coupon_code", "SAVE20", "shipped", VerdictDifferent, true},
		{8, "coupon_PROMO_9X2K_separator_kept", "coupon_code", "PROMO-9X2K", "none", VerdictUnclear, true},
		{9, "coupon_SAVE20_to_WINTER_same_case_close_len", "coupon_code", "SAVE20", "WINTER", VerdictUnclear, true},
		{10, "coupon_SAVE20_to_CANCELLED_len_gap_gt2", "coupon_code", "SAVE20", "CANCELLED", VerdictDifferent, true},

		// 11-14: base36-4 and base36-6
		{11, "base36_4_natural_all_letter_hit", "code", "k7m2", "abcd", VerdictUnclear, true},
		{12, "base36_4_to_shipped_len_gap_gt2", "code", "k7m2", "shipped", VerdictDifferent, true},
		{13, "base36_6_natural_all_letter_hit", "code", "k9x2m7", "qwerty", VerdictUnclear, true},
		{14, "base36_6_to_UPPER_SHIPPED_case_absent", "code", "k9x2m7", "SHIPPED", VerdictDifferent, true},

		// 15-18: Math.random().toString(36)
		{15, "toString36_11_to_10_all_letter", "nonce", "k9x2m7q4p1a", "fghjklmnpq", VerdictUnclear, true},
		{16, "toString36_12_to_10_all_letter", "nonce", "k9x2m7q4p1ab", "fghjklmnpq", VerdictUnclear, true},
		{17, "toString36_11_to_shipped", "nonce", "k9x2m7q4p1a", "shipped", VerdictDifferent, true},
		{18, "rev_shipped_to_toString36_11", "nonce", "shipped", "k9x2m7q4p1a", VerdictDifferent, true},

		// 19-20: NanoID (with separator kept; contiguous alnum refused)
		{19, "nanoid21_with_sep_kept", "id", "V1StGXR8_Z5jdHi6B-myT", "shipped", VerdictUnclear, true},
		{20, "nanoid10_with_sep_kept", "id", "V1StGXR8_Z", "shipped", VerdictUnclear, true},
		{28, "nanoid21_alnum_to_shipped", "id", "V1StGXR8aZ5jdHi6BxmyT", "shipped", VerdictDifferent, true},

		// 21-22: Base62-8
		{21, "base62_8_to_short_paid", "token", "9aB3xQ7m", "paid", VerdictDifferent, true},
		{22, "base62_8_to_close_len_shipped", "token", "9aB3xQ7m", "shipped", VerdictUnclear, true},

		// 23-25: K8s pod 5-char suffix
		{23, "pod5_natural_all_lower_hit", "pod_suffix", "xk2p9", "abcfg", VerdictUnclear, true},
		{24, "pod5_to_long_approved", "pod_suffix", "xk2p9", "approved", VerdictDifferent, true},
		{25, "pod5_to_UPPER_PENDING", "pod_suffix", "xk2p9", "PENDING", VerdictDifferent, true},

		// 26-27: Host fields
		{26, "host_with_dot_kept", "host", "web-01.internal", "localhost", VerdictUnclear, true},
		{27, "host_single_token_exempt", "host", "web-01", "localhost", VerdictUnclear, true},
	}

	opts := Options{}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			v, _, reason := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, opts)
			if v != tc.want {
				t.Fatalf("row #%d (%s %q -> %q): got %v (%q), want %v", tc.id, tc.field, tc.rec, tc.live, v, reason, tc.want)
			}
			if tc.checkSymm {
				vRev, _, reasonRev := MatchFieldValueVerdict(tc.field, tc.live, tc.rec, opts)
				if vRev != tc.want {
					t.Fatalf("row #%d reverse (%s %q -> %q): got %v (%q), want %v", tc.id, tc.field, tc.live, tc.rec, vRev, reasonRev, tc.want)
				}
			}
		})
	}

	// Extra b64word codes: 546V, SNS7P3VR -> shipped refused; code->code stays VerdictUnclear.
	for _, code := range []string{"1KI6", "546V", "IE9TYNKL", "L9GXPE1D", "SNS7P3VR"} {
		v, _, r := MatchFieldValueVerdict("status", code, "shipped", opts)
		if v != VerdictDifferent {
			t.Fatalf("b64word %q -> shipped: got %v (%q), want VerdictDifferent", code, v, r)
		}
		vRev, _, rRev := MatchFieldValueVerdict("status", "shipped", code, opts)
		if vRev != VerdictDifferent {
			t.Fatalf("b64word shipped -> %q: got %v (%q), want VerdictDifferent", code, vRev, rRev)
		}
	}
	if v, _, r := MatchFieldValueVerdict("status", "IE9TYNKL", "L9GXPE1D", opts); v != VerdictUnclear {
		t.Fatalf("code -> code (IE9TYNKL -> L9GXPE1D): got %v (%q), want VerdictUnclear", v, r)
	}

	// Edge cases: equal value, TitleCase, hex digits vs hex letters, digits vs word.
	if isCodeReplacedBySingleCaseWordPair("1KI6", "1KI6") {
		t.Fatalf("equal value 1KI6 == 1KI6 must never trigger code-to-word predicate")
	}
	if v, _, r := MatchFieldValueVerdict("status", "9aB3xQ7m", "Shipped", opts); v != VerdictUnclear {
		t.Fatalf("TitleCase Shipped must stay VerdictUnclear, got %v (%q)", v, r)
	}
	if v, _, r := MatchFieldValueVerdict("status", "4829", "paid", opts); v != VerdictDifferent {
		t.Fatalf("digits 4829 -> paid must refuse, got %v (%q)", v, r)
	}
	if v, _, r := MatchFieldValueVerdict("trace_hex", "4829", "cafe", opts); v != VerdictUnclear {
		t.Fatalf("hex digits 4829 -> cafe must stay VerdictUnclear (hasUpper||hasLower guard), got %v (%q)", v, r)
	}
	if v, _, r := MatchFieldValueVerdict("note", "1KI6", "hello world", opts); v != VerdictUnclear {
		t.Fatalf("multi-word free text must not enter single-case word check, got %v (%q)", v, r)
	}
}

// TestCodeReplacedBySingleCaseWord_AttackSheetRows verifies non-refusal of
// app-made values (UUIDs, dated paths, pod/host/pid, clocks, measured values),
// field-spelling parity, and field-name independence.
func TestCodeReplacedBySingleCaseWord_AttackSheetRows(t *testing.T) {
	opts := Options{}
	keepCases := []struct {
		name  string
		field string
		rec   string
		live  string
	}{
		{"fresh_uuid", "id", "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"},
		{"date_plus_uuid", "upload_key", "2026-12-30/11111111-1111-4111-8111-111111111111", "2026-12-31/22222222-2222-4222-8222-222222222222"},
		{"millis_plus_uuid", "req_id", "1735550000123-11111111-1111-4111-8111-111111111111", "1735550009456-22222222-2222-4222-8222-222222222222"},
		{"host_pod_pid", "worker", "host:api-7f8d9c4b5-xk2p9 pid:1423", "host:api-9a8b7c6d5-m4n2q pid:8891"},
		{"dated_upload_path", "path", "/uploads/2026/12/30/11111111-1111-4111-8111-111111111111.png", "/uploads/2026/12/31/22222222-2222-4222-8222-222222222222.png"},
		{"app_made_prefixed_id", "order_id", "ord-11111111-1111-4111-8111-111111111111", "ord-22222222-2222-4222-8222-222222222222"},
		{"pod_host_replay_machine", "host", "web-01", "localhost"},
		{"pod_name_k8s", "pod", "api-7f8d9c4b5-xk2p9", "api-9a8b7c6d5-m4n2q"},
		{"k8s_pod_vs_plain_host_pod_field", "pod", "payments-6b9d8c7f5-z8k2m", "macbook"},
		{"k8s_pod_vs_plain_host_pod_name_field", "pod_name", "payments-6b9d8c7f5-z8k2m", "macbook"},
		{"k8s_pod_vs_plain_host_worker_field", "worker", "payments-6b9d8c7f5-z8k2m", "macbook"},
		{"k8s_pod_vs_plain_host_rev", "pod", "macbook", "payments-6b9d8c7f5-z8k2m"},
		{"docker_12hex_vs_plain_host_pod_field", "pod", "9f8e7d6c5b4a", "macbook"},
		{"docker_12hex_vs_plain_host_pod_name_field", "pod_name", "9f8e7d6c5b4a", "macbook"},
		{"docker_12hex_vs_plain_host_worker_field", "worker", "9f8e7d6c5b4a", "macbook"},
		{"docker_12hex_vs_plain_host_rev", "worker", "macbook", "9f8e7d6c5b4a"},
		// K8s DaemonSet pods & all-digit Deployment tails vs plain hosts (even on empty/non-host fields)
		{"daemonset_agent_bcdfg_vs_macbook_pod", "pod", "agent-bcdfg", "macbook"},
		{"daemonset_agent_bcdfg_vs_macbook_empty", "", "agent-bcdfg", "macbook"},
		{"daemonset_agent_bcdfg_vs_LOCALHOST_locked_by", "locked_by", "agent-bcdfg", "LOCALHOST"},
		{"daemonset_agent_bcdfg_rev", "pod", "runner", "agent-bcdfg"},
		{"daemonset_fluentd_z8k2m_vs_localhost", "pod_name", "fluentd-z8k2m", "localhost"},
		{"daemonset_fluent_k7m2p_vs_runner_empty", "", "fluent-k7m2p", "runner"},
		{"daemonset_kube_proxy_z8k2m_vs_localhost", "worker", "kube-proxy-z8k2m", "localhost"},
		{"deployment_all_digit_tail_vs_macbook", "", "api-server-7b9d4c6f5-24567", "macbook"},
		// StatefulSet / numbered / -rpl- / thread / 64-hex container IDs on host/pod/server/lock/worker/thread fields
		{"statefulset_pg0_vs_localhost_pod", "pod", "pg-0", "localhost"},
		{"statefulset_pg0_vs_localhost_db_host", "db_host", "pg-0", "localhost"},
		{"statefulset_pg0_rev_db_host", "db_host", "localhost", "pg-0"},
		{"statefulset_web01_vs_localhost_pod_name", "pod_name", "web-01", "localhost"},
		{"statefulset_web01_vs_localhost_server", "server", "web-01", "localhost"},
		{"statefulset_web01_vs_localhost_locked_by", "locked_by", "web-01", "localhost"},
		{"statefulset_api0_vs_localhost_locked_by", "locked_by", "api-0", "localhost"},
		{"worker_numbered_vs_LOCALHOST", "worker", "worker-1", "LOCALHOST"},
		{"rpl_host_vs_localhost_pod", "pod", "my-svc-rpl-01", "localhost"},
		{"thread_pool_vs_main", "thread", "http-nio-8080-exec-1", "main"},
		{"docker_64hex_vs_macbook_container_id", "container_id", "9f8e7d6c5b4a9f8e7d6c5b4a9f8e7d6c5b4a9f8e7d6c5b4a9f8e7d6c5b4a9f8e", "macbook"},
		{"docker_64hex_vs_macbook_empty", "", "9f8e7d6c5b4a9f8e7d6c5b4a9f8e7d6c5b4a9f8e7d6c5b4a9f8e7d6c5b4a9f8e", "macbook"},
		{"upper_12hex_vs_macbook_pod", "pod", "9F8E7D6C5B4A", "macbook"},
		{"upper_12hex_vs_shipped_field_blind", "status", "9F8E7D6C5B4A", "shipped"},
		{"upper_64hex_vs_macbook_field_blind", "", "9F8E7D6C5B4A9F8E7D6C5B4A9F8E7D6C5B4A9F8E7D6C5B4A9F8E7D6C5B4A9F8E", "macbook"},
		{"sep_web_rpl_ab12cd", "", "web-rpl-ab12cd", "localhost"},
		{"sep_team_double_dash_bcdfg", "", "team--app-bcdfg", "localhost"},
		{"sep_thread_exec_12", "", "http-nio-8080-exec-12", "main"},
		{"sep_usr_4821_alice", "user_id", "USR-4821", "alice"},
		{"sep_123_rpl_01_shipped", "status", "123-rpl-01", "shipped"},
		{"sep_tier_1_enterprise", "plan", "tier-1", "enterprise"},
		{"clock_rfc3339", "created_at", "2026-12-30T10:00:00Z", "2026-12-30T10:05:12Z"},
		{"measured_latency", "elapsed", "14.2ms", "18.9ms"},
	}
	for _, tc := range keepCases {
		t.Run(tc.name, func(t *testing.T) {
			v, _, r := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, opts)
			if v == VerdictDifferent {
				t.Fatalf("%s (%s %q -> %q) was unexpectedly refused (%q)", tc.name, tc.field, tc.rec, tc.live, r)
			}
			vRev, _, rRev := MatchFieldValueVerdict(tc.field, tc.live, tc.rec, opts)
			if vRev == VerdictDifferent {
				t.Fatalf("%s reverse (%s %q -> %q) was unexpectedly refused (%q)", tc.name, tc.field, tc.live, tc.rec, rRev)
			}
		})
	}

	// Field-name independence: same field in both spellings (body.1 and 1) and
	// arbitrary field names (including host/pod/otel/owner) produce identical
	// verdict on pure alphanumeric codes.
	for _, field := range []string{"body.1", "1", "status", "x", "col_99", "payload_field", "pod", "host", "hostname", "locked_by", "k8s.pod.name", "owner", ""} {
		v, _, r := MatchFieldValueVerdict(field, "1KI6", "shipped", opts)
		if v != VerdictDifferent {
			t.Fatalf("field %q (1KI6 -> shipped): got %v (%q), want VerdictDifferent", field, v, r)
		}
		vKeep, _, rKeep := MatchFieldValueVerdict(field, "1KI6", "9XZ4", opts)
		if vKeep != VerdictUnclear {
			t.Fatalf("field %q (1KI6 -> 9XZ4): got %v (%q), want VerdictUnclear", field, vKeep, rKeep)
		}
	}

	// Bare separatorless alphanumeric code-to-word refusal is field-blind even
	// on former host/pod/lock fields (hostname, pod, locked_by: web01 -> localhost).
	for _, field := range []string{"hostname", "pod", "locked_by"} {
		v, _, r := MatchFieldValueVerdict(field, "web01", "localhost", opts)
		if v != VerdictDifferent {
			t.Fatalf("field %q (web01 -> localhost): got %v (%q), want VerdictDifferent", field, v, r)
		}
		vRev, _, rRev := MatchFieldValueVerdict(field, "localhost", "web01", opts)
		if vRev != VerdictDifferent {
			t.Fatalf("field %q reverse (localhost -> web01): got %v (%q), want VerdictDifferent", field, vRev, rRev)
		}
	}

	// CutPiece disables ONLY the code-to-word rule for pieces cut out of a
	// longer value (URL hosts, path segments, delimited parts, sentence words)
	// while preserving plain-word and known-value refusals.
	cutOpts := Options{CutPiece: true}
	for _, tc := range []struct{ field, rec, live string }{
		{"body.callback_url.host", "web01", "localhost"},
		{"body.callback_url.host", "localhost", "web01"},
		{"", "web1", "staging"},
		{"status", "1KI6", "shipped"},
	} {
		if v, _, r := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, cutOpts); v == VerdictDifferent {
			t.Fatalf("CutPiece=true %s (%q -> %q): unexpectedly refused (%q)", tc.field, tc.rec, tc.live, r)
		}
	}
	if v, _, r := MatchFieldValueVerdict("", "acme", "evil", cutOpts); v != VerdictDifferent {
		t.Fatalf("CutPiece=true plain-word domain (acme -> evil): got %v (%q), want VerdictDifferent", v, r)
	}
	knownCutOpts := Options{
		CutPiece:     true,
		IsKnownValue: func(s string) bool { return s == "web01" || s == "localhost" },
	}
	if v, _, r := MatchFieldValueVerdict("body.callback_url.host", "web01", "localhost", knownCutOpts); v != VerdictDifferent {
		t.Fatalf("CutPiece=true known value (web01 -> localhost): got %v (%q), want VerdictDifferent", v, r)
	}
}

// TestCodeReplacedBySingleCaseWord_MonteCarlo1M proves zero added replay flakes
// across 1,000,000 random pairs for base36, upper32, K8s pod-5, and nanoid(21),
// plus <3% for base62 (len 4/6/8) and <1% for real float64 Math.random().toString(36).
func TestCodeReplacedBySingleCaseWord_MonteCarlo1M(t *testing.T) {
	const (
		totalPairs = 1_000_000
		fullCheck  = 5_000
	)
	const (
		alphaBase36  = "abcdefghijklmnopqrstuvwxyz0123456789"
		alphaUpper32 = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
		alphaBase62  = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
		alphaNanoID  = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-"
	)

	randToken := func(rng *rand.Rand, alphabet string, n int) string {
		var b [32]byte
		al := len(alphabet)
		for i := 0; i < n; i++ {
			b[i] = alphabet[rng.Intn(al)]
		}
		return string(b[:n])
	}

	// Real float64 Math.random().toString(36).slice(2) generator (matches JS V8
	// fraction base-36 encoding, spanning lengths 9..12 including len-9 tail).
	randJSBase36 := func(rng *rand.Rand) string {
		// 53-bit mantissa in [0, 1) encoded in base 36, trimming trailing zeros.
		const digits = "0123456789abcdefghijklmnopqrstuvwxyz"
		x := rng.Float64()
		var b [12]byte
		n := 0
		for i := 0; i < 12; i++ {
			x *= 36
			d := int(x)
			if d >= 36 {
				d = 35
			}
			b[i] = digits[d]
			x -= float64(d)
			n = i + 1
		}
		s := strings.TrimRight(string(b[:n]), "0")
		if len(s) < 2 {
			return "a0"
		}
		return s
	}

	families := []struct {
		name       string
		maxRatePct float64
		gen        func(*rand.Rand) string
	}{
		{"base36_len4", 0.0, func(r *rand.Rand) string { return randToken(r, alphaBase36, 4) }},
		{"base36_len6", 0.0, func(r *rand.Rand) string { return randToken(r, alphaBase36, 6) }},
		{"base36_len8", 0.0, func(r *rand.Rand) string { return randToken(r, alphaBase36, 8) }},
		{"pod_suffix_len5", 0.0, func(r *rand.Rand) string { return randToken(r, alphaBase36, 5) }},
		{"upper32_len6", 0.0, func(r *rand.Rand) string { return randToken(r, alphaUpper32, 6) }},
		{"upper32_len8", 0.0, func(r *rand.Rand) string { return randToken(r, alphaUpper32, 8) }},
		{"nanoid_len21", 0.0, func(r *rand.Rand) string { return randToken(r, alphaNanoID, 21) }},
		{"base62_len4", 3.0, func(r *rand.Rand) string { return randToken(r, alphaBase62, 4) }},
		{"base62_len6", 3.0, func(r *rand.Rand) string { return randToken(r, alphaBase62, 6) }},
		{"base62_len8", 3.0, func(r *rand.Rand) string { return randToken(r, alphaBase62, 8) }},
		{"js_float64_toString36", 1.0, randJSBase36},
	}

	for idx, fam := range families {
		t.Run(fam.name, func(t *testing.T) {
			rng := rand.New(rand.NewSource(20261230 + int64(idx)*1009))
			var refusedPred int
			for i := 0; i < totalPairs; i++ {
				a := fam.gen(rng)
				b := fam.gen(rng)
				if a == b {
					continue
				}
				if isCodeReplacedBySingleCaseWordPair(a, b) {
					refusedPred++
				}
			}
			ratePct := float64(refusedPred) * 100.0 / float64(totalPairs)
			t.Logf("MonteCarlo %s (%d pairs): predicate_refused=%d (%.4f%%, cap=%.2f%%)",
				fam.name, totalPairs, refusedPred, ratePct, fam.maxRatePct)
			if fam.maxRatePct == 0.0 && refusedPred != 0 {
				t.Fatalf("%s: expected 0 added refusals over %d pairs, got %d (%.4f%%)", fam.name, totalPairs, refusedPred, ratePct)
			}
			if ratePct > fam.maxRatePct {
				t.Fatalf("%s: added refusal rate %.4f%% exceeds cap %.2f%%", fam.name, ratePct, fam.maxRatePct)
			}

			// Spot-check full MatchFieldValueVerdict on 5,000 pairs per family.
			var fullRefused int
			for i := 0; i < fullCheck; i++ {
				a := fam.gen(rng)
				b := fam.gen(rng)
				if a == b {
					continue
				}
				if v, _, _ := MatchFieldValueVerdict("code", a, b, Options{}); v == VerdictDifferent {
					fullRefused++
				}
			}
			fullPct := float64(fullRefused) * 100.0 / float64(fullCheck)
			t.Logf("Full verdict %s (%d pairs): VerdictDifferent=%d (%.3f%%)", fam.name, fullCheck, fullRefused, fullPct)
			if fam.name == "nanoid_len21" && fullRefused != 0 {
				t.Fatalf("nanoid_len21 full verdict refused %d/%d", fullRefused, fullCheck)
			}
		})
	}
}
