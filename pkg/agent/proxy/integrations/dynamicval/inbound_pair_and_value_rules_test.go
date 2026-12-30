package dynamicval

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestInboundPairAndValueRules(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 15, 30, 123000000, time.UTC)
	now := time.Date(2026, 12, 25, 11, 16, 31, 456000000, time.UTC)

	t.Run("weak_inbound_pairs_scoping", func(t *testing.T) {
		recUUID := "550e8400-e29b-41d4-a716-446655440001"
		sentUUID := "7c9e6679-7425-40de-944b-e07fc1f90ae1"
		ks := NewKnownSet()
		ks.AddInbound("1")
		ks.AddInbound("2")
		ks.AddInboundFieldPair("order_id", "1", "2")
		ks.AddInbound("100")
		ks.AddInbound("200")
		ks.AddInboundFieldPair("invoice_id", "100", "200")
		ks.AddInbound("alpha")
		ks.AddInbound("beta")
		ks.AddInboundFieldPair("tag_ref", "alpha", "beta")
		ks.AddInbound("active")
		ks.AddInbound("paused")
		ks.AddInboundFieldPair("tag_ref", "active", "paused")
		ks.AddInbound("paid")
		ks.AddInbound("failed")
		ks.AddInboundFieldPair("status", "paid", "failed")
		ks.AddInbound("100000")
		ks.AddInbound("200000")
		ks.AddInboundFieldPair("order_id", "100000", "200000")
		ks.AddInbound(recUUID)
		ks.AddInbound(sentUUID)
		ks.AddInboundFieldPair("order_id", recUUID, sentUUID)
		ks.AddInbound("alice@example.com")
		ks.AddInbound("bob@example.com")
		ks.AddInboundFieldPair("email", "alice@example.com", "bob@example.com")
		ks.Freeze()

		opts := Options{
			RecordedAt:              recAt,
			Now:                     now,
			IsKnownValue:            ks.FromOutside,
			IsInboundPair:           ks.HasInboundPair,
			IsInboundFieldPair:      ks.HasInboundFieldPair,
			LookupInboundLiveHashes: ks.LookupInboundLiveHashes,
			LookupInboundRecHashes:  ks.LookupInboundRecHashes,
		}

		// Strong pairs (UUID, 6+ digit ID, email) stay VerdictAppMinted / KindID.
		for _, tc := range []struct{ field, rec, live string }{
			{"order_id", recUUID, sentUUID},
			{"order_id", "100000", "200000"},
			{"to", "alice@example.com", "bob@example.com"},
		} {
			v, k, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, opts)
			require.Equal(t, VerdictAppMinted, v, "strong field=%q msg=%q", tc.field, msg)
			require.Equal(t, KindID, k)
		}

		// Weak pairs (< 6 digits, plain word, < 6 chars) return false for
		// Options.IsInboundPairMatch (strong-only) and return VerdictUnclear /
		// KindNone ONLY in an id-like field, learned field, or composite URL/path.
		require.False(t, opts.IsInboundPairMatch("1", "2"))
		require.False(t, opts.IsInboundPairMatch("active", "paused"))
		require.False(t, opts.IsInboundPairMatch("/orders/1", "/orders/2"))
		require.False(t, opts.IsInboundPairMatch(`{"order_id":1,"quantity":1}`, `{"order_id":2,"quantity":2}`))
		require.True(t, opts.IsInboundPairMatch(recUUID, sentUUID))
		require.True(t, opts.IsInboundPairMatch("100000", "200000"))

		for _, tc := range []struct{ field, rec, live string }{
			{"order_id", "1", "2"},
			{"user_id", "1", "2"},
			{"invoice_id", "100", "200"},
			{"tag_ref", "alpha", "beta"},
			{"body.tag_ref", "alpha", "beta"},
			{"path", "/orders/1", "/orders/2"},
			{"url", "/orders/1", "/orders/2"},
			{"", "/orders/1", "/orders/2"},
			{"url", "http://svc/orders/1", "http://svc/orders/2"},
		} {
			v, k, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, opts)
			require.Equal(t, VerdictUnclear, v, "weak allowed field=%q %q->%q msg=%q", tc.field, tc.rec, tc.live, msg)
			require.Equal(t, KindNone, k)
			require.Equal(t, "same change as in the test's own request", msg)
			_, okLegacy := MatchFieldValue(tc.field, tc.rec, tc.live, opts)
			require.False(t, okLegacy)
		}

		// JSON payloads fall through to Step 9 recursive leaf inspection even
		// under an id-like field name ("key"): only order_id changing serves as
		// VerdictUnclear, while quantity changing stays VerdictDifferent.
		vJSONOK, kJSONOK, msgJSONOK := MatchFieldValueVerdict("key", `{"order_id":1,"quantity":1}`, `{"order_id":2,"quantity":1}`, opts)
		require.Equal(t, VerdictUnclear, vJSONOK, "json order_id-only under key msg=%q", msgJSONOK)
		require.Equal(t, KindNone, kJSONOK)
		vJSONBodyOK, _, msgJSONBodyOK := MatchFieldValueVerdict("body", `{"order_id":1,"quantity":1}`, `{"order_id":2,"quantity":1}`, opts)
		require.Equal(t, VerdictUnclear, vJSONBodyOK, "json order_id-only under body msg=%q", msgJSONBodyOK)

		// Token-set loop allows weak pair under its learned KV key (tag_ref)
		// while refusing disallowed KV keys (status=active -> status=paused).
		vTagKV, _, msgTagKV := MatchFieldValueVerdict("body", "tag_ref=active&x=1", "tag_ref=paused&x=1", opts)
		require.Equal(t, VerdictUnclear, vTagKV, "learned kv tag_ref msg=%q", msgTagKV)

		// Business fields (quantity, amount, price, page, limit, status),
		// non-id unrelated fields, JSON with business leaf diffs, and
		// disallowed query/KV params MUST stay VerdictDifferent.
		for _, tc := range []struct{ field, rec, live string }{
			{"quantity", "1", "2"},
			{"page", "1", "2"},
			{"limit", "1", "2"},
			{"price", "1", "2"},
			{"amount", "100", "200"},
			{"amount", "1", "2"},
			{"status", "paid", "failed"},
			{"", "1", "2"},
			{"other_field", "1", "2"},
			{"body", `{"order_id":1,"quantity":1}`, `{"order_id":2,"quantity":2}`},
			{"key", `{"order_id":1,"quantity":1}`, `{"order_id":2,"quantity":2}`},
			{"url", "/orders?quantity=1", "/orders?quantity=2"},
			{"url", "/orders?page=1", "/orders?page=2"},
			{"path", "/orders?quantity=1", "/orders?quantity=2"},
			{"", "/orders?page=1", "/orders?page=2"},
			{"body", "status=active&x=1", "status=paused&x=1"},
		} {
			v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, opts)
			require.Equal(t, VerdictDifferent, v, "disallowed field=%q %q->%q msg=%q", tc.field, tc.rec, tc.live, msg)
		}
		// Whole URL with disallowed business query param page=1->2 must stay VerdictDifferent.
		require.False(t, opts.IsInboundPairMatch("http://svc/items?user_id=1&page=1", "http://svc/items?user_id=1&page=2"))
		vURL, kURL, msgURL := MatchFieldValueVerdict("url", "http://svc/items?user_id=1&page=1", "http://svc/items?user_id=1&page=2", opts)
		require.Equal(t, VerdictDifferent, vURL, "msg=%q", msgURL)
		require.Equal(t, KindNone, kURL)
	})

	t.Run("measured_numbers_expanded_and_before_known", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddInbound("47")
		ks.AddInbound("1")
		ks.Freeze()
		opts := Options{
			RecordedAt:   recAt,
			Now:          now,
			IsKnownValue: ks.FromOutside,
		}

		pos := []struct{ field, rec, live string }{
			{"durationMs", "12", "47"},
			{"took", "1", "3"},
			{"execution_time", "12", "47"},
			{"cost_time", "8", "23"},
			{"responseTime", "14", "31"},
			{"response_time_ms", "14", "31"},
			{"processing_time", "5", "18"},
			{"process_time_seconds", "0.12", "0.34"},
			{"elapsed_time", "10", "25"},
			{"run_time_ms", "11", "22"},
			{"query_time_microseconds", "120", "450"},
			{"latency_milliseconds", "12", "47"},
			{"duration_nanoseconds", "12000", "45000"},
			{"uptime_seconds", "35", "52"},
			{"duration_seconds", "0.012", "0.047"},
			{"elapsed_sec", "1.2", "3.4"},
			{"elapsed_secs", "1.2", "3.4"},
			{"duration_s", "0.5", "1.2"},
			{"responsetime", "14", "31"},
			{"costtime", "8", "23"},
			{"heapUsed", "48213904", "51200456"},
			{"heap_used", "48213904", "51200456"},
			{"heapTotal", "65000000", "70000000"},
			{"heap_total", "65000000", "70000000"},
			{"external", "1200000", "1350000"},
			{"memory.external", "1200000", "1350000"},
			{"mem.external", "1200000", "1350000"},
			{"memory_external", "1200000", "1350000"},
			{"v8_external", "1200000", "1350000"},
			{"arrayBuffers", "65536", "131072"},
			{"array_buffers", "65536", "131072"},
			{"rss_bytes", "18345600", "19210400"},
			{"heap_kb", "48000", "51000"},
			{"memory_mb", "128", "144"},
			{"memory", "128", "256"},
			{"stats.memory", "128", "256"},
			{"memory_used", "64", "96"},
			{"memory_usage", "64", "96"},
			{"mem_used", "64", "96"},
			{"mem_usage", "64", "96"},
			{"memory_rss", "18345600", "19210400"},
			{"mem_rss", "18345600", "19210400"},
			{"heap_alloc", "48213904", "51200456"},
			{"heap_inuse", "48213904", "51200456"},
			{"heap_in_use", "48213904", "51200456"},
			{"heapAlloc", "48213904", "51200456"},
			{"heapInuse", "48213904", "51200456"},
			{"total_ms", "12", "47"},
			{"gc_pause_ms", "2", "5"},
			{"db_ms", "4", "11"},
			{"wait_ms", "3", "9"},
			{"connect_ms", "8", "15"},
			{"read_ns", "1200", "3400"},
			{"rtt_us", "150", "420"},
			{"renderMs", "14", "28"},
			{"load", "0.42", "1.15"},
			{"host.load", "0.42", "1.15"},
			{"load_avg", "0.42", "1.15"},
			{"loadAvg", "0.42", "1.15"},
			{"load_average", "0.42", "1.15"},
			{"loadAverage", "0.42", "1.15"},
			{"cpu_load", "0.25", "0.75"},
			{"cpuLoad", "0.25", "0.75"},
			{"system_load", "1.10", "2.30"},
			{"systemLoad", "1.10", "2.30"},
			{"sys_load", "1.10", "2.30"},
			{"load1", "0.42", "1.15"},
			{"load5", "0.50", "1.20"},
			{"load15", "0.60", "1.25"},
			{"load_1m", "0.42", "1.15"},
			{"load_5m", "0.50", "1.20"},
			{"load_15m", "0.60", "1.25"},
			{"duration", "0.000123", "9.8e-05"},
			{"DurationSeconds", "0.012", "0.047"},
			{"DurationSeconds", "0.000123", "9.8e-05"},
		}
		for _, tc := range pos {
			v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, opts)
			require.Equal(t, VerdictUnclear, v, "pos field=%q %q->%q msg=%q", tc.field, tc.rec, tc.live, msg)
		}

		neg := []struct{ field, rec, live string }{
			{"DurationSeconds", "3600", "900"},
			{"maxLatencyMs", "500", "2000"},
			{"max_latency", "200", "900"},
			{"min_latency", "10", "20"},
			{"limit_duration", "30", "60"},
			{"target_latency_ms", "100", "200"},
			{"threshold_duration", "50", "100"},
			{"budget_latency", "100", "200"},
			{"allowed_duration", "60", "120"},
			{"default_duration", "30", "60"},
			{"booking_duration", "60", "90"},
			{"meeting_duration", "30", "60"},
			{"videoDuration", "120", "300"},
			{"audio_duration", "180", "240"},
			{"trial_duration", "14", "30"},
			{"loan_duration", "12", "24"},
			{"session_duration", "3600", "7200"},
			{"lock_duration", "60", "120"},
			{"ban_duration", "24", "48"},
			{"course_duration", "10", "20"},
			{"subscription_duration", "30", "90"},
			{"time", "12", "47"},
			{"seconds", "12", "47"},
			{"timeout", "5000", "10000"},
			{"ttl", "300", "600"},
			{"cost", "12", "47"},
			{"heap", "128", "256"},
			{"bytes", "128", "256"},
			{"duration_ms", "-12", "-47"},
			{"is_external", "0", "1"},
			{"total_external", "10", "20"},
			{"count_external", "5", "8"},
			{"timeout_ms", "5000", "10000"},
			{"ttl_ms", "30000", "60000"},
			{"max_ms", "500", "1000"},
			{"retry_delay_ms", "100", "200"},
			{"interval_ms", "1000", "2000"},
			{"keepalive_ms", "15000", "30000"},
			{"backoff_ms", "200", "400"},
			{"sleep_ms", "50", "100"},
			{"debounce_ms", "150", "300"},
			{"throttle_ms", "250", "500"},
			{"poll_ms", "1000", "2000"},
			{"heartbeat_ms", "5000", "10000"},
			{"expire_ms", "60000", "120000"},
			{"expiry_ms", "60000", "120000"},
			{"window_ms", "10000", "20000"},
			{"max_memory", "512", "1024"},
			{"min_memory", "128", "256"},
			{"memory_limit", "512", "1024"},
			{"memory_budget", "512", "1024"},
			{"memory_threshold", "512", "1024"},
			{"default_memory", "256", "512"},
			{"allowed_memory", "512", "1024"},
			{"memory_target", "256", "512"},
			{"memory_quota", "512", "1024"},
			{"max_load", "4", "8"},
			{"min_load", "1", "2"},
			{"load_limit", "4", "8"},
			{"load_threshold", "4", "8"},
			{"load_budget", "4", "8"},
			{"load_target", "2", "4"},
			{"default_load", "1", "2"},
			{"payload", "100", "200"},
		}
		for _, tc := range neg {
			v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, opts)
			require.Equal(t, VerdictDifferent, v, "neg field=%q %q->%q msg=%q", tc.field, tc.rec, tc.live, msg)
		}
	})

	t.Run("codes_allowlist_nonce_and_short_hex", func(t *testing.T) {
		opts := Options{RecordedAt: recAt, Now: now}
		// Nonce / random / msg_random: up to 14 digits, any length.
		for _, tc := range []struct{ field, rec, live string }{
			{"Nonce", "8123", "54120"},
			{"random", "42", "4294967295"},
			{"msg_random", "7", "12345678901234"},
			{"MsgRandom", "100", "999999999"},
		} {
			v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, opts)
			require.Equal(t, VerdictUnclear, v, "nonce field=%q msg=%q", tc.field, msg)
		}
		// Hex vs all-digits from 4 characters in any field.
		for _, tc := range []struct{ field, rec, live string }{
			{"verificationCode", "3f9a2c", "482910"},
			{"verificationCode", "3f9a", "4829"},
			{"authcode", "ab12cd", "998877"},
			{"nonce", "3f9a2c", "482910"},
			{"amount", "3f9a2c", "482910"},
			{"pinCode", "3f9a2c", "482910"},
		} {
			v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, opts)
			require.Equal(t, VerdictUnclear, v, "hex-vs-digits field=%q msg=%q", tc.field, msg)
		}
		// Qualified bare "code" (body.code, t.code, user.code) and 2FACode.
		for _, tc := range []struct{ field, rec, live string }{
			{"body.code", "483920", "128374"},
			{"t.code", "483920", "128374"},
			{"user.code", "483920", "128374"},
			{"data.code", "483920", "128374"},
			{"req.body.code", "483920", "128374"},
			{"2FACode", "483920", "128374"},
			{"user.2FACode", "483920", "128374"},
		} {
			v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, opts)
			require.Equal(t, VerdictUnclear, v, "code pos field=%q msg=%q", tc.field, msg)
		}
		// Negatives: 3 chars, business code names.
		for _, tc := range []struct{ field, rec, live string }{
			{"verificationCode", "3f9", "482"},
			{"pinCode", "560001", "110001"},
			{"sort_code", "200415", "200416"},
			{"hsn_code", "8471", "8517"},
			{"merchant_category_code", "5411", "5812"},
			{"companyCode", "1000", "2000"},
			{"result_code", "0000", "5100"},
			{"country.code", "0091", "0044"},
			{"postal.code", "560001", "110001"},
			{"result.code", "0000", "5100"},
		} {
			v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, opts)
			require.Equal(t, VerdictDifferent, v, "neg field=%q msg=%q", tc.field, msg)
		}
	})

	t.Run("date_prefixed_counters_yyyymmddhhmm_hour_known_guard_and_short_time", func(t *testing.T) {
		opts := Options{RecordedAt: recAt, Now: now}

		// 11..14 digits with today's date in front (yyyyMMdd or yyMMdd + counter) & yyyyMMddHHmm.
		for _, tc := range []struct{ field, rec, live string }{
			{"order_no", "202612240001", "202612250001"},
			{"invoice_no", "20261224000123", "20261225000045"},
			{"short_order", "261224000123", "261225000045"},
			{"seq_11", "20261224001", "20261225001"},
			{"periodStart", "202612241015", "202612251116"},
		} {
			v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, opts)
			require.Equal(t, VerdictUnclear, v, "pos field=%q %q->%q msg=%q", tc.field, tc.rec, tc.live, msg)
		}
		// Same date with only counter moved MUST stay VerdictDifferent.
		for _, tc := range []struct{ field, rec, live string }{
			{"order_no", "202612240001", "202612240002"},
			{"invoice_no", "20261224000123", "20261224000124"},
			{"short_order", "261224000123", "261224000124"},
			{"order_no", "202612200001", "202612210001"}, // not today's clock
		} {
			v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, opts)
			require.Equal(t, VerdictDifferent, v, "neg field=%q %q->%q msg=%q", tc.field, tc.rec, tc.live, msg)
		}

		// Same-day yyyyMMddHHmm (kills mutant M09 disabling isCompactDateHourMinutePair).
		sameDayOpts := Options{
			RecordedAt: time.Date(2026, 12, 24, 10, 15, 0, 0, time.UTC),
			Now:        time.Date(2026, 12, 24, 11, 16, 0, 0, time.UTC),
		}
		vSameDayHM, _, msgSameDayHM := MatchFieldValueVerdict("periodStart", "202612241015", "202612241116", sameDayOpts)
		require.Equal(t, VerdictUnclear, vSameDayHM, "same-day yyyyMMddHHmm msg=%q", msgSameDayHM)

		// Hour rule MUST NOT apply to a KNOWN value that is not the current hour.
		ks := NewKnownSet()
		ks.AddInbound("ORD-2026122401")
		ks.AddInbound("ORD-2026122402")
		ks.AddInbound("2026122401")
		ks.AddInbound("2026122402")
		ks.AddInbound("2026122410")
		ks.AddInbound("2026122511")
		ks.AddInbound("ORD-2026122410")
		ks.AddInbound("ORD-2026122411")
		ks.Freeze()
		knownOpts := Options{
			RecordedAt:   recAt,
			Now:          now,
			IsKnownValue: ks.FromOutside,
		}
		vOrd, _, msgOrd := MatchFieldValueVerdict("order_ref", "ORD-2026122401", "ORD-2026122402", knownOpts)
		require.Equal(t, VerdictDifferent, vOrd, "known non-current hour order_ref msg=%q", msgOrd)
		vRef, _, msgRef := MatchFieldValueVerdict("reference", "2026122401", "2026122402", knownOpts)
		require.Equal(t, VerdictDifferent, vRef, "known non-current hour bare msg=%q", msgRef)
		// Same-day 5m replay (10:15 UTC -> 10:20 UTC) with embedded known non-current
		// hour MUST stay VerdictDifferent (cannot use two different UTC offsets).
		sameDayKnown5m := Options{
			RecordedAt:   time.Date(2026, 12, 24, 10, 15, 30, 0, time.UTC),
			Now:          time.Date(2026, 12, 24, 10, 20, 30, 0, time.UTC),
			IsKnownValue: ks.FromOutside,
		}
		vEmbNonCur, _, msgEmbNonCur := MatchFieldValueVerdict("payload", "id=ORD-2026122401&ok=1", "id=ORD-2026122402&ok=1", sameDayKnown5m)
		require.Equal(t, VerdictDifferent, vEmbNonCur, "same-day embedded known non-current hour msg=%q", msgEmbNonCur)
		// Same-day 1h replay (10:15 UTC -> 11:20 UTC) with embedded known CURRENT hour serves.
		sameDayKnown1h := Options{
			RecordedAt:   time.Date(2026, 12, 24, 10, 15, 30, 0, time.UTC),
			Now:          time.Date(2026, 12, 24, 11, 20, 30, 0, time.UTC),
			IsKnownValue: ks.FromOutside,
		}
		vEmbCur, _, msgEmbCur := MatchFieldValueVerdict("payload", "id=ORD-2026122410&ok=1", "id=ORD-2026122411&ok=1", sameDayKnown1h)
		require.Equal(t, VerdictUnclear, vEmbCur, "same-day embedded known current hour msg=%q", msgEmbCur)
		// Known CURRENT hour still serves as VerdictUnclear.
		vCurH, _, msgCurH := MatchFieldValueVerdict("hour_bucket", "2026122410", "2026122511", knownOpts)
		require.Equal(t, VerdictUnclear, vCurH, "known current hour msg=%q", msgCurH)

		// HHmmss, day_of_year, epoch day: exact clock match AND a time word in name.
		for _, tc := range []struct{ field, rec, live string }{
			{"time_hhmmss", "101530", "111631"},
			{"day_of_year", "358", "359"},
			{"epoch_day", "20811", "20812"},
			{"created_date", "20811", "20812"},
		} {
			v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, opts)
			require.Equal(t, VerdictUnclear, v, "short time pos field=%q msg=%q", tc.field, msg)
		}
		for _, tc := range []struct{ field, rec, live string }{
			{"amount", "101530", "111631"},      // no time word
			{"count", "358", "359"},             // no time word
			{"price", "20811", "20812"},         // no time word
			{"time_hhmmss", "101535", "111636"}, // off by 5s (not exact)
			{"day_of_year", "100", "101"},       // wrong day
			{"epoch_day", "20800", "20801"},     // wrong epoch day
		} {
			v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, opts)
			require.Equal(t, VerdictDifferent, v, "short time neg field=%q msg=%q", tc.field, msg)
		}
	})

	t.Run("liquibase_deployment_id_before_known", func(t *testing.T) {
		recLB := time.Date(2026, 12, 24, 10, 15, 0, 123000000, time.UTC)
		nowLB := time.Date(2026, 12, 25, 10, 15, 0, 456000000, time.UTC)
		recDep := fmt.Sprintf("%010d", recLB.UnixMilli()%10_000_000_000)
		liveDep := fmt.Sprintf("%010d", nowLB.UnixMilli()%10_000_000_000)
		require.Equal(t, "8107300123", recDep)
		require.Equal(t, "8193700456", liveDep)

		ks := NewKnownSet()
		ks.AddInbound(recDep)
		ks.Freeze()
		opts := Options{
			RecordedAt:   recLB,
			Now:          nowLB,
			IsKnownValue: ks.FromOutside,
		}
		v, _, msg := MatchFieldValueVerdict("DEPLOYMENT_ID", recDep, liveDep, opts)
		require.Equal(t, VerdictUnclear, v, "msg=%q", msg)
		require.Equal(t, "liquibase deployment id value", msg)

		// Non-matching 10-digit numbers stay VerdictDifferent.
		vBad, _, _ := MatchFieldValueVerdict("DEPLOYMENT_ID", "1234567890", "9876543210", opts)
		require.Equal(t, VerdictDifferent, vBad)
	})

	t.Run("timezone_and_utc_offset", func(t *testing.T) {
		opts := Options{RecordedAt: recAt, Now: now}
		for _, tc := range []struct{ field, rec, live string }{
			{"timezoneOffset", "-330", "0"},
			{"timezone_offset", "300", "240"},
			{"timezone_offset", "-330", "-240"},
			{"utc_offset", "-0500", "-0400"},
			{"timezone", "EST", "EDT"},
			{"timezone", "Asia/Kolkata", "UTC"},
			{"tz", "+05:30", "+00:00"},
			{"time_zone", "America/New_York", "Europe/London"},
		} {
			v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, opts)
			require.Equal(t, VerdictUnclear, v, "tz pos field=%q %q->%q msg=%q", tc.field, tc.rec, tc.live, msg)
		}
		for _, tc := range []struct{ field, rec, live string }{
			{"offset", "0", "20"},
			{"offset", "-330", "0"},
			{"page_offset", "0", "20"},
			{"timezone", "paid", "failed"},
			{"utc_offset", "99999", "88888"},
		} {
			v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, opts)
			require.Equal(t, VerdictDifferent, v, "tz neg field=%q %q->%q msg=%q", tc.field, tc.rec, tc.live, msg)
		}
	})

	t.Run("signed_15_to_19_digit_financial_fields", func(t *testing.T) {
		opts := Options{RecordedAt: recAt, Now: now}
		for _, field := range []string{"amount", "wei_amount", "balance", "account_balance", "price", "total", "value", "delta", "net_delta"} {
			v1, _, msg1 := MatchFieldValueVerdict(field, "-1000000000000000000", "-2000000000000000000", opts)
			require.Equal(t, VerdictDifferent, v1, "neg-neg field=%q msg=%q", field, msg1)
			v2, _, msg2 := MatchFieldValueVerdict(field, "-1000000000000000000", "2000000000000000000", opts)
			require.Equal(t, VerdictDifferent, v2, "neg-pos field=%q msg=%q", field, msg2)
			v3, _, msg3 := MatchFieldValueVerdict(field, "+1000000000000000", "+2000000000000000", opts)
			require.Equal(t, VerdictDifferent, v3, "pos16 field=%q msg=%q", field, msg3)
		}
		// Non-financial fields still return VerdictUnclear for signed 15-19 digit IDs.
		vID, _, msgID := MatchFieldValueVerdict("snowflake_id", "-4827364827364827364", "1928374655647382910", opts)
		require.Equal(t, VerdictUnclear, vID, "msg=%q", msgID)
	})

	t.Run("linear_paired_token_search_and_size_limit_before_hash", func(t *testing.T) {
		// 1. Size limit BEFORE hash: 4 MiB string must return false in sub-millisecond.
		ks := NewKnownSet()
		ks.AddInboundPair("550e8400-e29b-41d4-a716-446655440001", "7c9e6679-7425-40de-944b-e07fc1f90ae1")
		ks.Freeze()
		hashCalled := false
		bigOpts := Options{
			IsInboundPair: func(r, l string) bool {
				hashCalled = true
				return ks.HasInboundPair(r, l)
			},
		}
		bigA := strings.Repeat("a", 4*1024*1024)
		bigB := strings.Repeat("b", 4*1024*1024)
		require.False(t, bigOpts.IsInboundPairMatch(bigA, bigB))
		require.False(t, hashCalled, "IsInboundPair must NOT be called above 16 KiB size limit")

		// 2. 500 known paired IDs in one text: linear O(N) search passes quickly.
		const nIDs = 500
		ksBulk := NewKnownSet()
		var recKnownParts, liveKnownParts []string
		for i := 0; i < nIDs; i++ {
			rID := fmt.Sprintf("550e8400-e29b-41d4-a716-%012d", i+1)
			lID := fmt.Sprintf("7c9e6679-7425-40de-944b-%012d", i+1)
			ksBulk.AddInbound(rID)
			ksBulk.AddInbound(lID)
			ksBulk.AddInboundPair(rID, lID)
			recKnownParts = append(recKnownParts, rID)
			liveKnownParts = append(liveKnownParts, lID)
		}
		ksBulk.Freeze()
		recBulkKnown := strings.Join(recKnownParts, " ")
		liveBulkKnown := strings.Join(liveKnownParts, " ")
		var (
			bulkKnownCalls     int
			bulkPairCalls      int
			bulkFieldPairCalls int
			bulkLiveHashCalls  int
			bulkRecHashCalls   int
		)
		bulkOpts := Options{
			RecordedAt: recAt,
			Now:        now,
			IsKnownValue: func(v string) bool {
				bulkKnownCalls++
				return ksBulk.FromOutside(v)
			},
			IsInboundPair: func(r, l string) bool {
				bulkPairCalls++
				return ksBulk.HasInboundPair(r, l)
			},
			IsInboundFieldPair: func(f, r, l string) bool {
				bulkFieldPairCalls++
				return ksBulk.HasInboundFieldPair(f, r, l)
			},
			LookupInboundLiveHashes: func(rec string) [][32]byte {
				bulkLiveHashCalls++
				return ksBulk.LookupInboundLiveHashes(rec)
			},
			LookupInboundRecHashes: func(live string) [][32]byte {
				bulkRecHashCalls++
				return ksBulk.LookupInboundRecHashes(live)
			},
		}
		vBulk, _, msgBulk := MatchFieldValueVerdict("payload", recBulkKnown, liveBulkKnown, bulkOpts)
		require.Equal(t, VerdictUnclear, vBulk, "500 paired IDs must serve: msg=%q", msgBulk)
		// Linear O(N) callback work (never O(N^2) = 250,000 probes across 500 IDs).
		require.LessOrEqual(t, bulkKnownCalls, 4*nIDs, "500 paired IDs known probes=%d must stay linear O(N)", bulkKnownCalls)
		require.LessOrEqual(t, bulkLiveHashCalls, 2*nIDs, "500 paired IDs live-hash lookups=%d must stay linear O(N)", bulkLiveHashCalls)
		require.LessOrEqual(t, bulkRecHashCalls, 2*nIDs, "500 paired IDs rec-hash lookups=%d must stay linear O(N)", bulkRecHashCalls)
		require.LessOrEqual(t, bulkPairCalls, 2*nIDs, "500 paired IDs pair checks=%d must stay linear O(N)", bulkPairCalls)
		require.LessOrEqual(t, bulkFieldPairCalls, 2*nIDs, "500 paired IDs field-pair checks=%d must stay linear O(N)", bulkFieldPairCalls)

		// 3. 500 NEW (unknown) IDs in one text: with pairs wired vs without pairs
		// MUST perform zero pair/hash lookups, identical IsKnownValue counts, and
		// no extra heap allocations (deterministic counts, no wall-clock ratio).
		var recNewParts, liveNewParts []string
		for i := 0; i < nIDs; i++ {
			recNewParts = append(recNewParts, fmt.Sprintf("11111111-1111-4111-8111-%012d", i+1))
			liveNewParts = append(liveNewParts, fmt.Sprintf("22222222-2222-4222-8222-%012d", i+1))
		}
		recNewText := strings.Join(recNewParts, " ")
		liveNewText := strings.Join(liveNewParts, " ")
		var baseKnownCalls int
		baseNoPairs := Options{
			RecordedAt: recAt,
			Now:        now,
			IsKnownValue: func(v string) bool {
				baseKnownCalls++
				return ksBulk.FromOutside(v)
			},
		}
		bulkKnownCalls, bulkPairCalls, bulkFieldPairCalls, bulkLiveHashCalls, bulkRecHashCalls = 0, 0, 0, 0, 0
		const countCalls = 20
		for i := 0; i < countCalls; i++ {
			v, _, _ := MatchFieldValueVerdict("payload", recNewText, liveNewText, baseNoPairs)
			require.Equal(t, VerdictUnclear, v)
			v, _, _ = MatchFieldValueVerdict("payload", recNewText, liveNewText, bulkOpts)
			require.Equal(t, VerdictUnclear, v)
		}
		require.Equal(t, baseKnownCalls, bulkKnownCalls, "500 new IDs with pairs must make identical IsKnownValue calls")
		require.Zero(t, bulkPairCalls, "500 new IDs must make 0 IsInboundPair calls")
		require.Zero(t, bulkFieldPairCalls, "500 new IDs must make 0 IsInboundFieldPair calls")
		require.Zero(t, bulkLiveHashCalls, "500 new IDs must make 0 LookupInboundLiveHashes calls")
		require.Zero(t, bulkRecHashCalls, "500 new IDs must make 0 LookupInboundRecHashes calls")

		baseNoPairsRaw := Options{
			RecordedAt:   recAt,
			Now:          now,
			IsKnownValue: ksBulk.FromOutside,
		}
		bulkOptsRaw := Options{
			RecordedAt:              recAt,
			Now:                     now,
			IsKnownValue:            ksBulk.FromOutside,
			IsInboundPair:           ksBulk.HasInboundPair,
			IsInboundFieldPair:      ksBulk.HasInboundFieldPair,
			LookupInboundLiveHashes: ksBulk.LookupInboundLiveHashes,
			LookupInboundRecHashes:  ksBulk.LookupInboundRecHashes,
		}
		allocsBase := testing.AllocsPerRun(50, func() {
			v, _, _ := MatchFieldValueVerdict("payload", recNewText, liveNewText, baseNoPairsRaw)
			if v != VerdictUnclear {
				t.Fatalf("unexpected verdict %v", v)
			}
		})
		allocsPairs := testing.AllocsPerRun(50, func() {
			v, _, _ := MatchFieldValueVerdict("payload", recNewText, liveNewText, bulkOptsRaw)
			if v != VerdictUnclear {
				t.Fatalf("unexpected verdict %v", v)
			}
		})
		t.Logf("PAIRED_TOKEN_COUNTS_500_NEW_IDS: knownBase=%d knownPairs=%d pairCalls=%d liveHash=%d recHash=%d allocsBase=%.1f allocsPairs=%.1f race=%v",
			baseKnownCalls, bulkKnownCalls, bulkPairCalls, bulkLiveHashCalls, bulkRecHashCalls, allocsBase, allocsPairs, raceDetectorEnabled)
		require.LessOrEqual(t, allocsPairs, allocsBase, "500 new IDs with pairs must not allocate more than without pairs")
	})

	t.Run("short_kv_and_dot_boundary_regressions", func(t *testing.T) {
		// Cut-out short key=value piece (<6 bytes) must not refuse when
		// matching an unrelated request header value (Upgrade-Insecure-Requests: 1,
		// Content-Length: 47, etc.), while disallowed learned pairs stay Different.
		ksHdr := NewKnownSet()
		ksHdr.AddInbound("1")
		ksHdr.AddInbound("14")
		ksHdr.AddInbound("47")
		ksHdr.Freeze()
		optsHdr := Options{
			RecordedAt:   recAt,
			Now:          now,
			IsKnownValue: ksHdr.FromOutside,
		}
		for _, tc := range []struct {
			name, rec, live string
		}{
			{"logfmt_took_1_to_3", "level=info msg=done took=1 status=200", "level=info msg=done took=3 status=200"},
			{"logfmt_took_12_to_47", "level=info msg=done took=12 status=200", "level=info msg=done took=47 status=200"},
			{"logfmt_pid_1_to_48213", "level=info pid=1 msg=ready", "level=info pid=48213 msg=ready"},
			{"logfmt_hour_14_to_16", "level=info hour=14 msg=tick", "level=info hour=16 msg=tick"},
		} {
			v, _, msg := MatchFieldValueVerdict("body", tc.rec, tc.live, optsHdr)
			require.Equal(t, VerdictUnclear, v, "%s must not refuse on short header token (msg=%q)", tc.name, msg)
		}
		// Under a learned weak pair 1->2, /orders?page=1 -> /orders?page=2 stays Different.
		ksPair := NewKnownSet()
		ksPair.AddInbound("1")
		ksPair.AddInboundFieldPair("order_id", "1", "2")
		ksPair.AddInboundFieldPair("firstName", "ann", "bob")
		ksPair.Freeze()
		optsPair := Options{
			RecordedAt:         recAt,
			Now:                now,
			IsKnownValue:       ksPair.FromOutside,
			IsInboundPair:      ksPair.HasInboundPair,
			IsInboundFieldPair: ksPair.HasInboundFieldPair,
		}
		vPage, _, _ := MatchFieldValueVerdict("url", "/orders?page=1", "/orders?page=2", optsPair)
		require.Equal(t, VerdictDifferent, vPage, "disallowed page=1->2 under learned pair must stay Different")
		// Normalized inbound field name: firstName matches first_name.
		vNormField, _, msgNorm := MatchFieldValueVerdict("first_name", "ann", "bob", optsPair)
		require.Equal(t, VerdictUnclear, vNormField, "firstName pair should match first_name (msg=%q)", msgNorm)

		// Known non-current compact hour inside embedded payloads populated
		// ONLY via AddAnswerTokensFromText (no manual bare 10-digit seeding),
		// including trailing dot, single/multi-dot suffixes, and leading dot prefixes.
		ksOrd := NewKnownSet()
		ksOrd.AddAnswerTokensFromText(`{"order_ref":"ORD-2026122401","other":"ORD-2026122402"}`)
		ksOrd.Freeze()
		sameDayLater := recAt.Add(5 * time.Minute)
		for _, clockNow := range []time.Time{sameDayLater, now} {
			optsOrd := Options{
				RecordedAt:   recAt,
				Now:          clockNow,
				IsKnownValue: ksOrd.FromOutside,
			}
			for _, tc := range []struct {
				field, rec, live string
			}{
				{"query", "id=ORD-2026122401&ok=1", "id=ORD-2026122402&ok=1"},
				{"path", "/orders/ORD-2026122401/receipt", "/orders/ORD-2026122402/receipt"},
				{"body", `{"ref":"ORD-2026122401","ok":1}`, `{"ref":"ORD-2026122402","ok":1}`},
				{"text", "ref=ORD-2026122401.", "ref=ORD-2026122402."},
				{"path", "/downloads/ORD-2026122401.pdf", "/downloads/ORD-2026122402.pdf"},
				{"file", "ORD-2026122401.json", "ORD-2026122402.json"},
				{"query", "id=ORD-2026122401.pdf&ok=1", "id=ORD-2026122402.pdf&ok=1"},
				{"key", "orders.ORD-2026122401", "orders.ORD-2026122402"},
				{"key", "orders.ORD-2026122401.pdf", "orders.ORD-2026122402.pdf"},
				{"query", "id=ORD-2026122401.tar.gz&ok=1", "id=ORD-2026122402.tar.gz&ok=1"},
				{"query", "host=ORD-2026122401.svc.local&ok=1", "host=ORD-2026122402.svc.local&ok=1"},
			} {
				v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, optsOrd)
				require.Equal(t, VerdictDifferent, v, "known embedded %s %q->%q (now=%s) must stay Different (msg=%q)", tc.field, tc.rec, tc.live, clockNow, msg)
			}
			// Negative control: unknown dated filename stays Unclear.
			vUnk, _, msgUnk := MatchFieldValueVerdict("path", "/downloads/INV-2026122401.pdf", "/downloads/INV-2026122402.pdf", optsOrd)
			require.Equal(t, VerdictUnclear, vUnk, "unknown dated filename must stay Unclear (msg=%q)", msgUnk)
		}

		// Decimal floats and fractional Unix epochs must never be split at '.'
		// into known integer prefixes (preserves baseline monotonicity).
		ksNum := NewKnownSet()
		ksNum.AddInbound("1798107300")
		ksNum.AddInbound("123456")
		ksNum.Freeze()
		optsNum := Options{
			RecordedAt:   recAt,
			Now:          now,
			IsKnownValue: ksNum.FromOutside,
		}
		for _, tc := range []struct {
			name, rec, live string
		}{
			{"fractional_unix_epoch", "t=1798107300.123456 x=1", "t=1798193760.654321 x=1"},
			{"decimal_cost", "cost=123456.78 x=1", "cost=123457.90 x=1"},
			{"decimal_version", "ver=123456.1 x=1", "ver=123457.1 x=1"},
		} {
			v, _, msg := MatchFieldValueVerdict("body", tc.rec, tc.live, optsNum)
			require.Equal(t, VerdictUnclear, v, "%s must stay Unclear (msg=%q)", tc.name, msg)
		}
		// Plain letters-only pieces cut from dotted/hyphenated host or pod names
		// must not refuse when the other side has a 12-hex Docker container ID
		// (log text ending in EC2 hostname, bare hostname column, ShedLock
		// locked_by pod name vs container ID), while tenant:acme -> tenant:globex
		// stays Different.
		ksHost := NewKnownSet()
		ksHost.AddAnswer("internal")
		ksHost.AddInboundTokensFromText("http://orders-api/orders/42")
		ksHost.AddInboundTokensFromText("http://payments-v2/orders/42")
		ksHost.AddInbound("orders")
		ksHost.AddInbound("acme")
		ksHost.AddInbound("ORD-998877")
		ksHost.Freeze()
		optsHost := Options{RecordedAt: recAt, Now: now, IsKnownValue: ksHost.FromOutside}
		for _, tc := range []struct {
			name, field, rec, live string
		}{
			{"log_text_with_trailing_words", "body", "Order 42 done on ip-10-0-3-14.ec2.internal at 10:15", "Order 42 done on 3f2a9c1b7d4e at 10:16"},
			{"log_text_ending_in_ec2_host", "body", "Order 42 done on ip-10-0-3-14.ec2.internal", "Order 42 done on 3f2a9c1b7d4e"},
			{"bare_hostname_column", "hostname", "ip-10-0-3-14.ec2.internal", "3f2a9c1b7d4e"},
			{"shedlock_locked_by_k8s_to_docker", "locked_by", "orders-api-7c9d8b6f5-x2k4p", "3f2a9c1b7d4e"},
			{"shedlock_locked_by_docker_to_k8s", "locked_by", "3f2a9c1b7d4e", "orders-api-7c9d8b6f5-x2k4p"},
			{"shedlock_digit_deploy_k8s_to_docker", "locked_by", "payments-v2-7c9d8b6f5-x2k4p", "3f2a9c1b7d4e"},
			{"shedlock_digit_deploy_docker_to_k8s", "locked_by", "3f2a9c1b7d4e", "payments-v2-7c9d8b6f5-x2k4p"},
		} {
			vHost, _, msgHost := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, optsHost)
			require.Equal(t, VerdictUnclear, vHost, "%s must stay Unclear (msg=%q)", tc.name, msgHost)
		}
		vTenantSwap, _, _ := MatchFieldValueVerdict("key", "tenant:acme", "tenant:globex", optsHost)
		require.Equal(t, VerdictDifferent, vTenantSwap, "tenant:acme -> tenant:globex must stay Different")
		vKnownOrderVsContainer, _, _ := MatchFieldValueVerdict("key", "orders-ORD-998877", "3f2a9c1b7d4e", optsHost)
		require.Equal(t, VerdictDifferent, vKnownOrderVsContainer, "known order ID against container ID must stay Different")

		// Inbound-paired tokens with dot suffixes count consistently across
		// extractKnownTokens and countTokensOnePass.
		ksDotPair := NewKnownSet()
		ksDotPair.AddInbound("INV-998877")
		ksDotPair.AddInbound("INV-998878")
		ksDotPair.AddInboundPair("INV-998877", "INV-998878")
		ksDotPair.Freeze()
		optsDotPair := Options{
			RecordedAt:    recAt,
			Now:           now,
			IsKnownValue:  ksDotPair.FromOutside,
			IsInboundPair: ksDotPair.HasInboundPair,
		}
		vUnpairedDup, _, msgDup := MatchFieldValueVerdict(
			"query",
			"a=INV-998877.pdf&b=INV-998877.pdf&ts=1798107300",
			"a=INV-998878.pdf&b=OTHER-111111.pdf&ts=1798193760",
			optsDotPair,
		)
		require.Equal(t, VerdictDifferent, vUnpairedDup, "unpaired duplicate dot-suffixed inbound token must refuse (msg=%q)", msgDup)
		vPairedDot, _, msgPairedDot := MatchFieldValueVerdict(
			"query",
			"a=INV-998877.pdf&b=INV-998877.pdf&ts=1798107300",
			"a=INV-998878.pdf&b=INV-998878.pdf&ts=1798193760",
			optsDotPair,
		)
		require.Equal(t, VerdictUnclear, vPairedDot, "paired duplicate dot-suffixed inbound token must serve (msg=%q)", msgPairedDot)
		vTrailDot, _, msgTrail := MatchFieldValueVerdict(
			"text",
			"msg=Order INV-998877.&ts=1798107300",
			"msg=Order INV-998878.&ts=1798193760",
			optsDotPair,
		)
		require.Equal(t, VerdictUnclear, vTrailDot, "paired trailing-dot inbound token must serve (msg=%q)", msgTrail)

		// Business dot-prefixes before .code must stay Different.
		plainOpts := Options{RecordedAt: recAt, Now: now}
		for _, field := range []string{"response.code", "resp.code", "account.code", "item.code", "event.code"} {
			v, _, _ := MatchFieldValueVerdict(field, "0000", "5100", plainOpts)
			require.Equal(t, VerdictDifferent, v, "%s must stay Different", field)
		}

		// Config/pagination *_ms fields directly before the unit must stay Different,
		// while measured timings containing page/offset words (page_load_ms,
		// page_render_ms, offset_commit_ms) stay Unclear.
		for _, field := range []string{"keep_alive_ms", "keepAliveMs", "quantity_ms", "page_ms", "offset_ms"} {
			v, _, _ := MatchFieldValueVerdict(field, "100", "200", plainOpts)
			require.Equal(t, VerdictDifferent, v, "%s must stay Different", field)
		}
		for _, field := range []string{"page_load_ms", "page_render_ms", "offset_commit_ms"} {
			v, _, msg := MatchFieldValueVerdict(field, "100", "200", plainOpts)
			require.Equal(t, VerdictUnclear, v, "%s must stay Unclear (msg=%q)", field, msg)
		}

		// Plain non-timestamp numbers in fields ending in _time, Time, or taken
		// are Unclear whatever stands before them (including Go time.Duration
		// nanoseconds >= 1 s); bare "time" requires a decimal point or exponent
		// under 10 integer digits (integer "time" stays Different).
		for _, tc := range []struct{ field, rec, live string }{
			{"time_taken", "12", "9"},
			{"timeTaken", "41", "38"},
			{"taken", "7", "11"},
			{"total_time", "3.2", "2.9"},
			{"total_working_time", "14", "19"},
			{"load_time", "15", "22"},
			{"request_time", "0.012", "0.019"},
			{"renderTime", "8", "12"},
			{"wall_time", "120", "145"},
			{"cpu_time", "3", "5"},
			{"api_audit.time_taken", "12", "9"},
			{"time", "0.45", "0.51"},
			{"time", "9.8e-05", "1.2e-04"},
			{"response_time", "1234567890", "4123456"},
			{"response_time", "1234567890", "3512345"},
			{"execution_time", "12400000000", "3900000"},
			{"execution_time", "12345678901", "3512345"},
			{"time_taken", "1234567890", "3512345"},
			{"execution_time_nanos", "1234567890", "1345678901"},
		} {
			v, _, msg := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, plainOpts)
			require.Equal(t, VerdictUnclear, v, "%s %q->%q must be Unclear (msg=%q)", tc.field, tc.rec, tc.live, msg)
		}
		// Integer bare "time" stays Different.
		vIntTime, _, _ := MatchFieldValueVerdict("time", "12", "47", plainOpts)
		require.Equal(t, VerdictDifferent, vIntTime, "integer bare time must stay Different")

		// Known timestamp equal to a request header/body timestamp within 10 s of
		// each clock (e.g. Stripe webhook received_at or IoT created_at) is Unclear,
		// while known booking dates and known fixed timestamps stay Different
		// (including a known 10-digit past epoch inside an *_time field).
		recUnix := fmt.Sprintf("%d", recAt.Unix())
		liveUnix := fmt.Sprintf("%d", now.Unix())
		recRFC := recAt.Format(time.RFC3339)
		liveRFC := now.Format(time.RFC3339)
		ksClock := NewKnownSet()
		ksClock.AddInbound(recUnix)
		ksClock.AddInbound(recRFC)
		ksClock.AddInbound("2026-12-28")
		ksClock.AddInbound("2026-12-20T09:00:00Z")
		ksClock.AddInbound("1700000000")
		ksClock.Freeze()
		optsClock := Options{
			RecordedAt:   recAt,
			Now:          now,
			IsKnownValue: ksClock.FromOutside,
		}
		vStripe, _, msgStripe := MatchFieldValueVerdict("received_at", recUnix, liveUnix, optsClock)
		require.Equal(t, VerdictUnclear, vStripe, "known unix sec matching own clock within 10s must be Unclear (msg=%q)", msgStripe)
		vIoT, _, msgIoT := MatchFieldValueVerdict("created_at", recRFC, liveRFC, optsClock)
		require.Equal(t, VerdictUnclear, vIoT, "known RFC3339 matching own clock within 10s must be Unclear (msg=%q)", msgIoT)
		vBooking, _, _ := MatchFieldValueVerdict("booking_date", "2026-12-28", "2026-12-29", optsClock)
		require.Equal(t, VerdictDifferent, vBooking, "known booking date must stay Different")
		vFixedRFC, _, _ := MatchFieldValueVerdict("scheduled_at", "2026-12-20T09:00:00Z", "2026-12-21T09:00:00Z", optsClock)
		require.Equal(t, VerdictDifferent, vFixedRFC, "known fixed RFC3339 timestamp must stay Different")
		vFixedEpoch, _, _ := MatchFieldValueVerdict("scheduled_unix", "1700000000", "1700003600", optsClock)
		require.Equal(t, VerdictDifferent, vFixedEpoch, "known fixed unix epoch must stay Different")
		vFixedEpochInTimeField, _, _ := MatchFieldValueVerdict("event_time", "1700000000", "1700003600", optsClock)
		require.Equal(t, VerdictDifferent, vFixedEpochInTimeField, "known fixed 10-digit past epoch in event_time must stay Different")

		// Both-JSON text skips whole-string embedded known refusal so Step (9)
		// judges each leaf field-by-field: own-clock "now" beside a new UUID
		// serves (VerdictUnclear), while a changed known order ID stays Different.
		ksClockJSON := NewKnownSet()
		ksClockJSON.AddInbound(recUnix)
		ksClockJSON.AddInbound(recRFC)
		ksClockJSON.AddInbound("12")
		ksClockJSON.AddInbound("ORD-998877")
		ksClockJSON.Freeze()
		optsClockJSON := Options{
			RecordedAt:   recAt,
			Now:          now,
			IsKnownValue: ksClockJSON.FromOutside,
		}
		vJSONNowUnix, _, msgJNU := MatchFieldValueVerdict(
			"Detail",
			fmt.Sprintf(`{"id":"11111111-1111-4111-8111-111111111111","received_at":%s}`, recUnix),
			fmt.Sprintf(`{"id":"22222222-2222-4222-8222-222222222222","received_at":%s}`, liveUnix),
			optsClockJSON,
		)
		require.Equal(t, VerdictUnclear, vJSONNowUnix, "JSON text with new UUID + own-clock unix received_at must be Unclear (msg=%q)", msgJNU)
		vJSONNowRFC, _, msgJNR := MatchFieldValueVerdict(
			"Detail",
			fmt.Sprintf(`{"id":"11111111-1111-4111-8111-111111111111","created_at":%q}`, recRFC),
			fmt.Sprintf(`{"id":"22222222-2222-4222-8222-222222222222","created_at":%q}`, liveRFC),
			optsClockJSON,
		)
		require.Equal(t, VerdictUnclear, vJSONNowRFC, "JSON text with new UUID + own-clock RFC3339 created_at must be Unclear (msg=%q)", msgJNR)
		vJSONDur, _, msgJDur := MatchFieldValueVerdict(
			"payload",
			`{"type":"invoice.paid","duration_ms":12}`,
			`{"type":"invoice.paid","duration_ms":9}`,
			optsClockJSON,
		)
		require.Equal(t, VerdictUnclear, vJSONDur, "JSON text with duration_ms matching header token must be Unclear (msg=%q)", msgJDur)
		vJSONKnownOrder, _, _ := MatchFieldValueVerdict(
			"Detail",
			`{"id":"11111111-1111-4111-8111-111111111111","order_id":"ORD-998877"}`,
			`{"id":"22222222-2222-4222-8222-222222222222","order_id":"ORD-998878"}`,
			optsClockJSON,
		)
		require.Equal(t, VerdictDifferent, vJSONKnownOrder, "known order_id changed inside JSON text must stay Different")
	})
}
