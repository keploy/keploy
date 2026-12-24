package dynamicval

import (
	"testing"
	"time"
)

func TestMatchTableNameVerdictAndPairMemory(t *testing.T) {
	nov30 := time.Date(2026, 11, 30, 23, 0, 0, 0, time.UTC)
	dec01 := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
	dec31 := time.Date(2026, 12, 31, 23, 0, 0, 0, time.UTC)
	jan01 := time.Date(2027, 1, 1, 1, 0, 0, 0, time.UTC)

	cases := []struct {
		name      string
		rec, live string
		opts      Options
		want      Verdict
	}{
		{"exact", "orders", "orders", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"monthly_YYYY_MM", "events_2026_11", "events_2026_12", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"monthly_YYYYMM", "t_order_202611", "t_order_202612", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"monthly_YYYY-MM", "events_2026-11", "events_2026-12", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"yearly_YYYY", "archive_2026", "archive_2027", Options{RecordedAt: dec31, Now: jan01}, VerdictAppMinted},
		{"static_month_refused", "events_2020_01", "events_2020_02", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"static_yyyymm_refused", "events_202001", "events_202002", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"static_yyyymmdd_refused", "events_20200101", "events_20200102", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"static_year_refused", "archive_2020", "archive_2021", Options{RecordedAt: dec31, Now: jan01}, VerdictDifferent},
		{"redis_nanoid_12_with_underscore", "cart_V1_tGXR8Z5jd", "cart_K8PqM2W9_4kc", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"redis_nanoid_12_stripped_rest", "V1_tGXR8Z5jd", "K8PqM2W9_4kc", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"redis_nanoid_21_with_underscore_dash", "cart_V1StGXR8_Z5jdHi6B-myT", "cart_K8PqM2W9_4kcRt7N-xYzA", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"redis_app_cart_vs_room_refused", "app_cart_X", "app_room_Y", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"redis_app_cart_nanoid_vs_room_refused", "app_cart_V1StGXR8_Z5jdHi6B-myT", "app_room_K8PqM2W9_4kcRt7N-xYzA", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"cross_tenant_single_letter_uuid_refused", "tmp_orders_tenant_a_550e8400e29b41d4a716446655440000", "tmp_orders_tenant_b_6ba7b8109dad41d180b400c04fd430c8", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"redis_prod_us_vs_eu_refused", "prod:us_X", "prod:eu_Y", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"redis_colon_uuid_and_month_served", "sess:550e8400-e29b-41d4-a716-446655440001:2026_11", "sess:6ba7b810-9dad-41d1-80b4-00c04fd43002:2026_12", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"temp_num_5_digits_unclear", "tmp_work_10482", "tmp_work_98213", Options{RecordedAt: nov30, Now: dec01}, VerdictUnclear},
		{"temp_num_8_digits_unclear", "pg_temp_12345678", "pg_temp_87654321", Options{RecordedAt: nov30, Now: dec01}, VerdictUnclear},
		{"short_num_4_digits_refused", "shard_1234", "shard_5678", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"short_num_3_digits_refused", "acct_100", "acct_200", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"version_refused", "orders_v1", "orders_v2", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"uuid_app_minted", "tmp_550e8400-e29b-41d4-a716-446655440001", "tmp_6ba7b810-9dad-41d1-80b4-00c04fd43002", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"uuidv7_same_day_app_minted", "tmp_01a2a4d8-9200-7abc-8def-1234567890ab", "tmp_01a2aa00-0e00-7def-9abc-fedcba987654", Options{RecordedAt: time.UnixMilli(0x01a2a4d89200).UTC(), Now: time.UnixMilli(0x01a2aa000e00).UTC()}, VerdictAppMinted},
		{"epoch_dash_random_app_minted", "req_1798020000123-k3j5h2g9x1q", "req_1798020300456-p8w2m6n4z7r", Options{RecordedAt: time.UnixMilli(1798020000123).UTC(), Now: time.UnixMilli(1798020300456).UTC()}, VerdictAppMinted},
		{"upper_word_edge_nanoid_refused", "app_US_V1StGXR8_Z5jdHi6B-myT", "app_EU_K8PqM2W9_4kcRt7N-xYzA", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"hex_8_alpha_digit_unclear", "tmp_a1b2c3d4", "tmp_e5f60789", Options{RecordedAt: nov30, Now: dec01}, VerdictUnclear},
		{"hex_pure_alpha_refused", "tmp_deadbeef", "tmp_cafebabe", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"hex_short_refused", "tmp_a1b2", "tmp_c3d4", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"unrelated_refused", "users", "admins", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"known_value_refused", "tmp_work_10482", "tmp_work_98213", Options{
			RecordedAt:   nov30,
			Now:          dec01,
			IsKnownValue: func(s string) bool { return s == "98213" },
		}, VerdictDifferent},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := MatchTableNameVerdict(tc.rec, tc.live, tc.opts)
			if got != tc.want {
				t.Fatalf("MatchTableNameVerdict(%q, %q) = (%v, %q), want %v", tc.rec, tc.live, got, reason, tc.want)
			}
		})
	}

	var mem TableNamePairMemory
	if mem.Matches("tmp_10482", "tmp_98213") {
		t.Fatal("empty memory must not match")
	}
	mem.Record("tmp_10482", "tmp_98213")
	if !mem.Matches("tmp_10482", "tmp_98213") {
		t.Fatal("recorded pair must match")
	}
	if mem.Matches("tmp_10482", "tmp_99999") {
		t.Fatal("unrecorded live name must not match")
	}
	// Bijective conflict check: rebinding live name tmp_98213 to tmp_20002
	// invalidates the previous tmp_10482 -> tmp_98213 mapping.
	mem.Record("tmp_20002", "tmp_98213")
	if mem.Matches("tmp_10482", "tmp_98213") {
		t.Fatal("conflicting old rec->live pair must no longer match")
	}
	if !mem.Matches("tmp_20002", "tmp_98213") {
		t.Fatal("rebound rec->live pair must match")
	}
	mem.Clear()
	if mem.Matches("tmp_20002", "tmp_98213") {
		t.Fatal("cleared memory must not match")
	}
}
