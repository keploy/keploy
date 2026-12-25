package dynamicval

import (
	"encoding/base64"
	"fmt"
	"math/rand"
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
		{"monthly_YYYY_dot_MM", "events_2026.11", "events_2026.12", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"monthly_YYYY_Jan", "events_2026_Nov", "events_2026_Dec", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"monthly_pYYYY_MM", "events_p2026_11", "events_p2026_12", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"monthly_pYYYY_MM_static_refused", "events_p2020_01", "events_p2020_02", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"monthly_pYYYY_MM_same_clock_static_refused", "events_p2020_01", "events_p2020_02", Options{RecordedAt: nov30, Now: nov30}, VerdictDifferent},
		{"monthly_pYYYY_MM_next_month_unclear", "events_p2026_12", "events_p2027_01", Options{RecordedAt: nov30, Now: dec01}, VerdictUnclear},
		{"monthly_yYYYYmMM", "events_y2026m11", "events_y2026m12", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"daily_yYYYYmMMdDD", "events_y2026m11d30", "events_y2026m12d01", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"daily_pYYYYMMDD", "events_p20261130", "events_p20261201", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"daily_pYYYY_MM_DD", "events_p2026_11_30", "events_p2026_12_01", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"pg_partman5_first_day_of_month", "events_p20261101", "events_p20261201", Options{RecordedAt: time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC), Now: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}, VerdictAppMinted},
		{"pg_partman5_first_day_of_week", "events_p20261130", "events_p20261207", Options{RecordedAt: time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC), Now: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)}, VerdictAppMinted},
		{"weekly_YYYYwWW", "events_2026w48", "events_2026w49", Options{RecordedAt: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC), Now: time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)}, VerdictAppMinted},
		{"weekly_YYYYwWW_static_old_refused", "events_2020w01", "events_2020w02", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"monthly_incomplete_origin_index_unclear", "events_2026_11", "events_2026_12", Options{RecordedAt: nov30, Now: dec01, IndexIncomplete: true}, VerdictUnclear},
		{"monthly_incomplete_origin_index_static_still_refused", "events_2020_01", "events_2020_02", Options{RecordedAt: nov30, Now: dec01, IndexIncomplete: true}, VerdictDifferent},
		{"monthly_last_month_same_distance_unclear", "events_2026_10", "events_2026_11", Options{RecordedAt: nov30, Now: dec01}, VerdictUnclear},
		{"monthly_two_years_ahead_same_distance_unclear", "events_2028_11", "events_2028_12", Options{RecordedAt: nov30, Now: dec01}, VerdictUnclear},
		{"monthly_different_distance_refused", "events_2026_10", "events_2026_09", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"date_dots_current_app_minted", "logs_2026.11.30", "logs_2026.12.01", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"date_dots_two_years_ahead_unclear", "logs_2028.11.30", "logs_2028.12.01", Options{RecordedAt: nov30, Now: dec01}, VerdictUnclear},
		{"date_dots_static_old_refused", "logs_2020.01.01", "logs_2020.01.02", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"date_month_name_current_app_minted", "backup_30-Nov-2026", "backup_01-Dec-2026", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"date_month_name_yesterday_same_distance_unclear", "backup_29-Nov-2026", "backup_30-Nov-2026", Options{RecordedAt: nov30, Now: dec01}, VerdictUnclear},
		{"date_month_name_static_old_refused", "backup_01-Jan-2020", "backup_02-Jan-2020", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"yearly_YYYY", "archive_2026", "archive_2027", Options{RecordedAt: dec31, Now: jan01}, VerdictAppMinted},
		{"yearly_last_year_same_distance_unclear", "archive_2025", "archive_2026", Options{RecordedAt: dec31, Now: jan01}, VerdictUnclear},
		{"static_month_refused", "events_2020_01", "events_2020_02", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"static_yyyymm_refused", "events_202001", "events_202002", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"static_yyyymmdd_refused", "events_20200101", "events_20200102", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"static_year_refused", "archive_2020", "archive_2021", Options{RecordedAt: dec31, Now: jan01}, VerdictDifferent},
		{"redis_nanoid_12_with_underscore", "cart_V1_tGXR8Z5jd", "cart_K8PqM2W9_4kc", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"redis_nanoid_12_stripped_rest", "V1_tGXR8Z5jd", "K8PqM2W9_4kc", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"redis_nanoid_21_with_underscore_dash", "cart_V1StGXR8_Z5jdHi6B-myT", "cart_K8PqM2W9_4kcRt7N-xYzA", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"redis_session_32_underscore_and_dash", "sess:aB3_cD4-eF5gH6iJ7kL8mN9pQ0rS1tUv", "sess:xY9-zW8_vU7tS6rQ5pN4mL3kJ2hG1fEd", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"redis_session_32_incomplete_index_unclear", "sess:aB3_cD4-eF5gH6iJ7kL8mN9pQ0rS1tUv", "sess:xY9-zW8_vU7tS6rQ5pN4mL3kJ2hG1fEd", Options{RecordedAt: nov30, Now: dec01, IndexIncomplete: true}, VerdictUnclear},
		{"redis_flask_43_underscore_and_dash", "sess:aB3_cD4-eF5gH6_iJ7kL8-mN9pQ0rS1tUvW2xY3zA4b", "sess:xY9-zW8_vU7tS6-rQ5pN4_mL3kJ2hG1fEdC0bA9zY8x", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"redis_flask_43_incomplete_index_unclear", "sess:aB3_cD4-eF5gH6_iJ7kL8-mN9pQ0rS1tUvW2xY3zA4b", "sess:xY9-zW8_vU7tS6-rQ5pN4_mL3kJ2hG1fEdC0bA9zY8x", Options{RecordedAt: nov30, Now: dec01, IndexIncomplete: true}, VerdictUnclear},
		{"redis_cart_43_middle_segment_with_underscore_dash", "cart:aB3_cD4-eF5gH6_iJ7kL8-mN9pQ0rS1tUvW2xY3zA4b:items", "cart:xY9-zW8_vU7tS6-rQ5pN4_mL3kJ2hG1fEdC0bA9zY8x:items", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"redis_session_32_unequal_underscore_counts_never_refused", "sess:aB3_cD4_eF5-gH6iJ7kL8mN9pQ0rS1tU", "sess:xY9-zW8_vU7tS6rQ5pN4mL3kJ2hG1fEd", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"redis_lowercase_base36_unequal_underscore_unclear", "room-a8f3_k2m9q1", "room-p9m2k6x4w1", Options{RecordedAt: nov30, Now: dec01}, VerdictUnclear},
		{"colon_prefix_diff_region_nanoid_refused", "prod:us_V1StGXR8_Z5jdHi6B-myT", "prod:eu_K8PqM2W9_4kcRt7N-xYzA", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"colon_prefix_diff_entity_nanoid_refused", "app:cart_V1StGXR8_Z5jdHi6B-myT", "app:room_K8PqM2W9_4kcRt7N-xYzA", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"colon_prefix_diff_upper_region_nanoid_refused", "app:US_V1StGXR8_Z5jdHi6B-myT", "app:EU_K8PqM2W9_4kcRt7N-xYzA", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"colon_prefix_trailing_env_nanoid_refused", "sess:V1StGXR8_Z5jdHi6B-myT_prod", "sess:K8PqM2W9_4kcRt7N-xYzA_staging", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"slash_prefix_diff_entity_nanoid_refused", "api/cart_V1StGXR8_Z5jdHi6B-myT", "api/room_K8PqM2W9_4kcRt7N-xYzA", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"multipart_version_dash_hex_refused", "api-v1-a1b2c3d4", "api-v2-e5f60789", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"multipart_trailing_version_refused", "tmp_a1b2c3_v1", "tmp_d4e5f6_v2", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"multipart_trailing_short_digit_refused", "tmp_a1b2c3_1", "tmp_d4e5f6_2", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"multipart_trailing_upper_region_refused", "tmp_a1b2c3_US", "tmp_d4e5f6_EU", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"multipart_middle_word_refused", "tmp_a1b2c3_cart_d4e5f6", "tmp_e5f607_room_1234ab", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"trailing_upper_region_after_nanoid_refused", "tmp_V1StGXR8_Z5jdHi6B-myT_US", "tmp_K8PqM2W9_4kcRt7N-xYzA_EU", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"trailing_title_word_after_nanoid_refused", "tmp_V1StGXR8_Z5jdHi6B-myT_Orders", "tmp_K8PqM2W9_4kcRt7N-xYzA_Users", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"trailing_tenant_prefix_after_nanoid_refused", "tmp_V1StGXR8_Z5jdHi6B-myT_tenantA", "tmp_K8PqM2W9_4kcRt7N-xYzA_tenantB", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"hyphen_upper_region_before_nanoid_refused", "app-US-V1StGXR8_Z5jdHi6B-myT", "app-EU-K8PqM2W9_4kcRt7N-xYzA", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"single_letter_tenant_arbitrary_32hex_refused", "tmp_orders_tenant_a_a1b2c3d4e5f607891234567890abcdef", "tmp_orders_tenant_b_fedcba09876543210987654321fedcba", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"len21_word_plus_16hex_refused", "tmp_cart_a1b2c3d4e5f60718", "tmp_room_9f8e7d6c5b4a3921", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"len21_7letter_plus_13hex_refused", "tmp_payment_a1b2c3d4e5f61", "tmp_invoice_9f8e7d6c5b4a2", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"len32_word_plus_ulid_refused", "cache:order_01ARZ3NDEKTSV4RRFFQ69G5FAV", "cache:users_01BX5ZZKBKACTAV9WEVGEMMVRZ", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"len32_word_plus_objectid_refused", "payment_507f1f77bcf86cd799439011", "invoice_658a2e88cde97de8aa54a122", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"len32_cart_nanoid_items_refused", "cache:cart_V1StGXR8_Z5jdHi6B-myT_items", "cache:room_K8PqM2W9_4kcRt7N-xYzA_users", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"len32_upper_word_plus_nanoid_refused", "tmp_ACCOUNTING_V1StGXR8_Z5jdHi6B-myT", "tmp_OPERATIONS_K8PqM2W9_4kcRt7N-xYzA", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"len32_title_word_plus_nanoid_refused", "tmp_Accounting_V1StGXR8_Z5jdHi6B-myT", "tmp_Operations_K8PqM2W9_4kcRt7N-xYzA", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"len32_nanoid_plus_upper_word_refused", "tmp_V1StGXR8_Z5jdHi6B-myT_ACCOUNTING", "tmp_K8PqM2W9_4kcRt7N-xYzA_OPERATIONS", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"len43_word_plus_32hex_refused", "accounting_a1b2c3d4e5f607891234567890abcdef", "operations_fedcba09876543210987654321fedcba", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"single_letter_tenant_nanoid_refused", "tmp_orders_tenant_a_V1StGXR8_Z5jdHi6B-myT", "tmp_orders_tenant_b_K8PqM2W9_4kcRt7N-xYzA", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"single_letter_tenant_ulid_refused", "tmp_orders_tenant_a_01ARZ3NDEKTSV4RRFFQ69G5FAV", "tmp_orders_tenant_b_01BX5ZZKBKACTAV9WEVGEMMVRZ", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"single_letter_tenant_short_hex_refused", "tenant_a_a1b2c3", "tenant_b_d4e5f6", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"middle_word_22char_hex_composite_refused", "tmp_a1b2c3d4_cart_e5f60789", "tmp_12345678_room_9abcdef0", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"middle_word_dashless_uuid_refused", "sess_550e8400e29b41d4a716446655440001_item_6ba7b8109dad41d180b400c04fd43002", "sess_7c9e6679742540de944be07fc1f90ae7_cart_9b1deb4d3b7d4bad9bdd2b0d7b3dcb6d", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"middle_word_ulid_refused", "sess_01ARZ3NDEKTSV4RRFFQ69G5FAV_item_01BX5ZZKBKACTAV9WEVGEMMVRZ", "sess_01CY6AAKCLBDUW0XFWGHNNWSA0_cart_01DZ7BBLDMCEVX1YGHIOOXTB12", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"version_prefix_nanoid_refused", "api-v1-V1StGXR8_Z5jdHi6B-myT", "api-v2-K8PqM2W9_4kcRt7N-xYzA", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"version_suffix_nanoid_refused", "tmp_V1StGXR8_Z5jdHi6B-myT_v1", "tmp_K8PqM2W9_4kcRt7N-xYzA_v2", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"short_digit_suffix_nanoid_refused", "tmp_V1StGXR8_Z5jdHi6B-myT_1", "tmp_K8PqM2W9_4kcRt7N-xYzA_2", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"old_week_plus_hex_refused", "2025W01_a1b2c3", "2025W02_d4e5f6", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"tenant_num_prefix_nanoid_refused", "tmp_1001_V1StGXR8_Z5jdHi6B-myT", "tmp_1002_K8PqM2W9_4kcRt7N-xYzA", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"underscore_uuid_table_served", "tmp_load_550e8400_e29b_41d4_a716_446655440000", "tmp_load_6ba7b810_9dad_41d1_80b4_00c04fd430c8", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"compact_nanoid_incomplete_index_unclear", "cart_V1_tGXR8Z5jd", "cart_K8PqM2W9_4kc", Options{RecordedAt: nov30, Now: dec01, IndexIncomplete: true}, VerdictUnclear},
		{"redis_app_cart_vs_room_refused", "app_cart_X", "app_room_Y", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"redis_app_cart_nanoid_vs_room_refused", "app_cart_V1StGXR8_Z5jdHi6B-myT", "app_room_K8PqM2W9_4kcRt7N-xYzA", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"cross_tenant_single_letter_uuid_refused", "tmp_orders_tenant_a_550e8400e29b41d4a716446655440000", "tmp_orders_tenant_b_6ba7b8109dad41d180b400c04fd430c8", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"redis_prod_us_vs_eu_refused", "prod:us_X", "prod:eu_Y", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"redis_colon_uuid_and_month_served", "sess:550e8400-e29b-41d4-a716-446655440001:2026_11", "sess:6ba7b810-9dad-41d1-80b4-00c04fd43002:2026_12", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"redis_underscore_multi_dashed_uuids_served", "sess_550e8400-e29b-41d4-a716-446655440001_item_6ba7b810-9dad-41d1-80b4-00c04fd43002", "sess_7c9e6679-7425-40de-944b-e07fc1f90ae7_item_9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"redis_underscore_multi_dashed_uuids_middle_word_refused", "sess_550e8400-e29b-41d4-a716-446655440001_item_6ba7b810-9dad-41d1-80b4-00c04fd43002", "sess_7c9e6679-7425-40de-944b-e07fc1f90ae7_cart_9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"redis_underscore_uuid_and_yyyymm_dash_served", "events_550e8400-e29b-41d4-a716-446655440001_2026-11", "events_6ba7b810-9dad-41d1-80b4-00c04fd43002_2026-12", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"redis_underscore_uuid_and_static_yyyymm_refused", "events_550e8400-e29b-41d4-a716-446655440001_2020-01", "events_6ba7b810-9dad-41d1-80b4-00c04fd43002_2020-02", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"trailing_word_after_uuid_refused", "tmp_550e8400-e29b-41d4-a716-446655440001_orders", "tmp_6ba7b810-9dad-41d1-80b4-00c04fd43002_users", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"trailing_env_after_nanoid_refused", "tmp_V1StGXR8_Z5jdHi6B-myT_prod", "tmp_K8PqM2W9_4kcRt7N-xYzA_staging", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"qualified_nanoid_schema_diff_table_refused", "tmp_V1StGXR8_Z5jdHi6B-myT.orders", "tmp_K8PqM2W9_4kcRt7N-xYzA.users", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"word_digit_10char_refused", "customers1", "inventory2", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"static_year_10char_refused", "orders2020", "events2021", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"upper_word_digit_10char_refused", "ORDER10001", "EVENT20002", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"camel_digit_11char_refused", "tenantA1234", "regionB5678", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"pascal_region_12char_refused", "OrderItem_US", "EventRule_EU", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"pascal_year_suffix_refused", "OrderItems_2020", "EventRules_2021", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"pascal_version_suffix_refused", "OrderItems_v1", "EventRules_v2", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"pascal_digit_suffix_refused", "OrderItem_1", "EventRule_2", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"camel_year_suffix_refused", "tenantA_2020", "regionB_2021", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"short_pascal_digit_refused", "UserId_1", "ItemNo_2", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"short_pascal_upper_acronym_digit_refused", "UserID_1", "ItemNO_2", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"short_pascal_tag_digit_refused", "OrderA_1", "EventB_2", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"mixed_hex_and_static_date_composite_refused", "events_A1b2C3d4_2020-01", "events_E5f60789_2020-02", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"mixed_token_and_static_date_composite_refused", "events_V1StGXR8_2020-01", "events_K8PqM2W9_2020-02", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"underscore_only_token_and_static_date_refused", "events_V1StGXR8_2020_01", "events_K8PqM2W9_2020_02", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"static_old_letter_marked_partitions_refused", "events_p19971103", "events_p20180524", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"static_old_iso_week_refused", "events_1998w43", "events_2021w19", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"multipart_compact_nanoid_stays_app_minted", "s_V1tGXR8Z5jd.t_Ab3Cd4Ef5Gh", "s_K8PqM2W94kc.t_Xy9Zw8Vu7Ts", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"base36_lowercase_suffix_unclear", "tmp_k3j9x2ab", "tmp_m8p2w4cd", Options{RecordedAt: nov30, Now: dec01}, VerdictUnclear},
		{"hex_6_suffix_unclear", "tmp_a1b2c3", "tmp_d4e5f6", Options{RecordedAt: nov30, Now: dec01}, VerdictUnclear},
		{"nanoid_7_digitless_mixed_case_unclear", "tmp_AbCdEfG", "tmp_XyZwVuT", Options{RecordedAt: nov30, Now: dec01}, VerdictUnclear},
		{"low_entropy_10char_refused", "aaaaaaaaa1", "bbbbbbbbb2", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"hex_10char_stays_unclear_not_nanoid", "tmp_a1b2c3d4e5", "tmp_f607891234", Options{RecordedAt: nov30, Now: dec01}, VerdictUnclear},
		{"hex_and_static_date_composite_refused", "events_a1b2c3d4_2020-01", "events_e5f60789_2020-02", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"short_version_title_refused", "OrderV1", "EventV2", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"short_v_prefix_refused", "v1Beta", "v2Prod", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"short_title_digit_refused", "Admin1", "Guest2", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"short_title_4digits_refused", "User1001", "Item2002", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"short_title_year_refused", "Order2020", "Event2021", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"short_random_token_bare_unclear", "aB3xY9z", "kM8pQ2w", Options{RecordedAt: nov30, Now: dec01}, VerdictUnclear},
		{"short_random_token_prefixed_unclear", "tok:aB3xY9z", "tok:kM8pQ2w", Options{RecordedAt: nov30, Now: dec01}, VerdictUnclear},
		{"nanoid_12_digitless_mixed_case", "cart_AbCdEfGh_IjK", "cart_XyZwVuTs-RqP", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"nanoid_21_trailing_single_lower", "cart_jxGgP_W5lUFlq2OTJZ9_f", "cart_AxWwFmXcr-d4OMVRQD4-u", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"temp_num_5_digits_unclear", "tmp_work_10482", "tmp_work_98213", Options{RecordedAt: nov30, Now: dec01}, VerdictUnclear},
		{"temp_num_8_digits_unclear", "pg_temp_12345678", "pg_temp_87654321", Options{RecordedAt: nov30, Now: dec01}, VerdictUnclear},
		{"short_num_4_digits_refused", "shard_1234", "shard_5678", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"short_num_3_digits_refused", "acct_100", "acct_200", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"version_refused", "orders_v1", "orders_v2", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"uuid_app_minted", "tmp_550e8400-e29b-41d4-a716-446655440001", "tmp_6ba7b810-9dad-41d1-80b4-00c04fd43002", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"uuidv7_same_day_app_minted", "tmp_01a2a4d8-9200-7abc-8def-1234567890ab", "tmp_01a2aa00-0e00-7def-9abc-fedcba987654", Options{RecordedAt: time.UnixMilli(0x01a2a4d89200).UTC(), Now: time.UnixMilli(0x01a2aa000e00).UTC()}, VerdictAppMinted},
		{"epoch_dash_random_app_minted", "req_1798020000123-k3j5h2g9x1q", "req_1798020300456-p8w2m6n4z7r", Options{RecordedAt: time.UnixMilli(1798020000123).UTC(), Now: time.UnixMilli(1798020300456).UTC()}, VerdictAppMinted},
		{"upper_word_edge_nanoid_refused", "app_US_V1StGXR8_Z5jdHi6B-myT", "app_EU_K8PqM2W9_4kcRt7N-xYzA", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
		{"same_region_different_random_suffix", "app_US_V1StGXR8_Z5jdHi6B-myT", "app_US_K8PqM2W9_4kcRt7N-xYzA", Options{RecordedAt: nov30, Now: dec01}, VerdictAppMinted},
		{"hex_8_alpha_digit_unclear", "tmp_a1b2c3d4", "tmp_e5f60789", Options{RecordedAt: nov30, Now: dec01}, VerdictUnclear},
		{"hex_8_one_side_all_digits_unclear", "tmp_49281736", "tmp_a1b2c3d4", Options{RecordedAt: nov30, Now: dec01}, VerdictUnclear},
		{"hex_8_static_calendar_vs_hex_refused", "tmp_20200101", "tmp_a1b2c3d4", Options{RecordedAt: nov30, Now: dec01}, VerdictDifferent},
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
			// Schema-prefix invariance: verdict("s.A", "s.B") == verdict("A", "B")
			// in both directions, across unquoted, quoted, and multi-level forms.
			sqlOpts := tc.opts
			sqlOpts.SQLName = true
			sqlGot, _ := MatchTableNameVerdict(tc.rec, tc.live, sqlOpts)
			revWant, _ := MatchTableNameVerdict(tc.live, tc.rec, sqlOpts)
			for _, wrap := range []func(string) string{
				func(s string) string { return "s." + s },
				func(s string) string { return "`s`.`" + s + "`" },
				func(s string) string { return "`s`." + s },
				func(s string) string { return `"s"."` + s + `"` },
				func(s string) string { return "[s].[" + s + "]" },
				func(s string) string { return "cat.s." + s },
			} {
				qr, ql := wrap(tc.rec), wrap(tc.live)
				if gv, gr := MatchTableNameVerdict(qr, ql, sqlOpts); gv != sqlGot {
					t.Fatalf("schema invariance fwd (%q, %q) = (%v, %q), want %v (bare %q, %q)",
						qr, ql, gv, gr, sqlGot, tc.rec, tc.live)
				}
				if rv, rr := MatchTableNameVerdict(ql, qr, sqlOpts); rv != revWant {
					t.Fatalf("schema invariance rev (%q, %q) = (%v, %q), want %v (bare %q, %q)",
						ql, qr, rv, rr, revWant, tc.live, tc.rec)
				}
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
	if !mem.Conflicts("tmp_10482", "tmp_99999") {
		t.Fatal("bound rec with different live must report conflict")
	}
	if !mem.Conflicts("tmp_20002", "tmp_98213") {
		t.Fatal("different rec with bound live must report conflict")
	}
	if mem.Conflicts("tmp_10482", "tmp_98213") {
		t.Fatal("exact recorded pair must not report conflict")
	}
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

	// Random 2,000-pair NanoID and base64url acceptance check across
	// 21, 32, 43, and 64 characters, bare as well as "sess:ID" and "cart:ID:items",
	// plus 12-char compact NanoIDs.
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-"
	rng := rand.New(rand.NewSource(42))
	genNano := func(n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = alphabet[rng.Intn(len(alphabet))]
		}
		return string(b)
	}
	genB64URL := func(n int) string {
		rawLen := (n*3 + 3) / 4
		raw := make([]byte, rawLen)
		for i := range raw {
			raw[i] = byte(rng.Intn(256))
		}
		return base64.RawURLEncoding.EncodeToString(raw)[:n]
	}
	for _, kind := range []struct {
		name string
		gen  func(int) string
	}{
		{"nanoid", genNano},
		{"base64url", genB64URL},
	} {
		for _, length := range []int{21, 32, 43, 64} {
			for _, shape := range []struct {
				name   string
				prefix string
				suffix string
			}{
				{"bare", "", ""},
				{"cart_underscore", "cart_", ""},
				{"sess", "sess:", ""},
				{"cart_items", "cart:", ":items"},
			} {
				t.Run(fmt.Sprintf("%s_%d_%s", kind.name, length, shape.name), func(t *testing.T) {
					refused := 0
					refusedIncomplete := 0
					var samples []string
					for i := 0; i < 2000; i++ {
						a := shape.prefix + kind.gen(length) + shape.suffix
						b := shape.prefix + kind.gen(length) + shape.suffix
						if v, r := MatchTableNameVerdict(a, b, Options{RecordedAt: nov30, Now: dec01}); v == VerdictDifferent {
							refused++
							if len(samples) < 6 {
								samples = append(samples, a+" vs "+b+" ("+r+")")
							}
						}
						if i < 200 {
							if v, r := MatchTableNameVerdict(a, b, Options{RecordedAt: nov30, Now: dec01, IndexIncomplete: true}); v == VerdictDifferent {
								refusedIncomplete++
								if len(samples) < 6 {
									samples = append(samples, "[inc] "+a+" vs "+b+" ("+r+")")
								}
							}
						}
					}
					if refused != 0 || refusedIncomplete != 0 {
						t.Fatalf("%s len=%d shape=%s false refusals = %d/2000 (incomplete=%d/200), want 0; samples=%v",
							kind.name, length, shape.name, refused, refusedIncomplete, samples)
					}
				})
			}
		}
	}
	refused12 := 0
	var sample12 []string
	for i := 0; i < 2000; i++ {
		a12, b12 := genNano(12), genNano(12)
		if v, r := MatchTableNameVerdict("cart_"+a12, "cart_"+b12, Options{RecordedAt: nov30, Now: dec01}); v == VerdictDifferent {
			refused12++
			if len(sample12) < 8 {
				sample12 = append(sample12, a12+" vs "+b12+" ("+r+")")
			}
		}
	}
	if refused12 > 50 {
		t.Fatalf("random 12-char NanoID false refusals = %d/2000, want <= 50; samples=%v", refused12, sample12)
	}
}
