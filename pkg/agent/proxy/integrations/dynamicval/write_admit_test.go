package dynamicval

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"testing"
	"time"
)

func makeTestULIDAt(t time.Time, tail string) string {
	const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	ms := uint64(t.UnixMilli())
	var out [26]byte
	for i := 9; i >= 0; i-- {
		out[i] = crockford[ms&31]
		ms >>= 5
	}
	for i := 0; i < 16; i++ {
		out[10+i] = tail[i]
	}
	return string(out[:])
}

func makeTestObjectIDAt(t time.Time, tail16Hex string) string {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], uint32(t.Unix()))
	return hex.EncodeToString(b[:]) + tail16Hex
}

func makeTestKSUIDAt(t time.Time, payload16 [16]byte) string {
	const base62 = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	const ksuidEpoch = 1400000000
	var raw [20]byte
	binary.BigEndian.PutUint32(raw[:4], uint32(t.Unix()-ksuidEpoch))
	copy(raw[4:], payload16[:])

	// Convert 20-byte big-endian integer to 27-char base62.
	var out [27]byte
	for i := range out {
		out[i] = '0'
	}
	num := make([]byte, 20)
	copy(num, raw[:])
	pos := 26
	for pos >= 0 {
		rem := 0
		nonZero := false
		for i := range num {
			cur := rem*256 + int(num[i])
			num[i] = byte(cur / 62)
			rem = cur % 62
			if num[i] != 0 {
				nonZero = true
			}
		}
		out[pos] = base62[rem]
		pos--
		if !nonZero {
			break
		}
	}
	return string(out[:])
}

func TestAdmitBareReceiptWriteDiff_Table(t *testing.T) {
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	staleAt := time.Date(2020, 6, 15, 10, 0, 0, 0, time.UTC)

	freshULIDRec := makeTestULIDAt(recAt, "A1B2C3D4E5F6G7H8")
	freshULIDLive := makeTestULIDAt(now, "Z9Y8X7W6V5T4S3R2")
	staleULIDRec := makeTestULIDAt(staleAt, "A1B2C3D4E5F6G7H8")
	staleULIDLive := makeTestULIDAt(staleAt.Add(time.Minute), "Z9Y8X7W6V5T4S3R2")

	freshOIDRec := makeTestObjectIDAt(recAt, "a1b2c3d4e5f60718")
	freshOIDLive := makeTestObjectIDAt(now, "9f8e7d6c5b4a3210")
	staleOIDRec := makeTestObjectIDAt(staleAt, "a1b2c3d4e5f60718")
	staleOIDLive := makeTestObjectIDAt(staleAt.Add(time.Minute), "9f8e7d6c5b4a3210")

	var ksuidP1, ksuidP2 [16]byte
	copy(ksuidP1[:], []byte{0x12, 0x34, 0x56, 0x78, 0x9a, 0xbc, 0xde, 0xf0, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88})
	copy(ksuidP2[:], []byte{0xfe, 0xdc, 0xba, 0x98, 0x76, 0x54, 0x32, 0x10, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x01})
	freshKSUIDRec := makeTestKSUIDAt(recAt, ksuidP1)
	freshKSUIDLive := makeTestKSUIDAt(now, ksuidP2)
	staleKSUIDRec := makeTestKSUIDAt(staleAt, ksuidP1)
	staleKSUIDLive := makeTestKSUIDAt(staleAt.Add(time.Minute), ksuidP2)

	cases := []struct {
		name  string
		field string
		rec   string
		live  string
		recAt time.Time
		now   time.Time
		want  bool
	}{
		// --- The 7 measured value kinds (all refused on ordinary fields) ---
		{
			name:  "kind1_order_number_refused",
			field: "order_id",
			rec:   "order-1001",
			live:  "order-1002",
			recAt: recAt,
			now:   now,
			want:  false,
		},
		{
			name:  "kind1_order_number_same_day_refused",
			field: "order",
			rec:   "order-8900001",
			live:  "order-8900100",
			recAt: recAt,
			now:   recAt.Add(time.Minute),
			want:  false,
		},
		{
			name:  "kind2_12hex_container_ordinary_field_refused",
			field: "host",
			rec:   "3f2a9c1b7d4e",
			live:  "9b1c7d2e4f60",
			recAt: recAt,
			now:   now,
			want:  false,
		},
		{
			name:  "kind2_12hex_container_unnamed_field_refused",
			field: "",
			rec:   "3f2a9c1b7d4e",
			live:  "9b1c7d2e4f60",
			recAt: recAt,
			now:   now,
			want:  false,
		},
		{
			name:  "kind3_private_ip_ordinary_field_refused",
			field: "ip",
			rec:   "10.42.0.17",
			live:  "10.42.0.23",
			recAt: recAt,
			now:   now,
			want:  false,
		},
		{
			name:  "kind4_sess_prefixed_uuid_refused",
			field: "session",
			rec:   "sess:550e8400-e29b-41d4-a716-446655440001",
			live:  "sess:660e8400-e29b-41d4-a716-446655440099",
			recAt: recAt,
			now:   now,
			want:  false,
		},
		{
			name:  "kind5_weekday_number_refused",
			field: "day_of_week",
			rec:   "5",
			live:  "6",
			recAt: recAt,
			now:   now,
			want:  false,
		},
		{
			name:  "kind5_weekday_name_refused",
			field: "weekday",
			rec:   "Saturday",
			live:  "Sunday",
			recAt: recAt,
			now:   now,
			want:  false,
		},
		{
			name:  "kind6_batch_number_refused",
			field: "batch",
			rec:   "202612270001",
			live:  "202612280001",
			recAt: recAt,
			now:   now,
			want:  false,
		},
		{
			name:  "kind7_birth_date_changed_refused",
			field: "birth_date",
			rec:   "1990-05-01",
			live:  "1990-05-02",
			recAt: recAt,
			now:   now,
			want:  false,
		},
		{
			name:  "kind7_birth_date_old_2019_refused",
			field: "day",
			rec:   "2026-12-26",
			live:  "2019-03-04",
			recAt: recAt,
			now:   now,
			want:  false,
		},

		// --- Positive admit list: UUID, ULID, ObjectID, KSUID ---
		{
			name:  "uuid_v4_dashed_admitted",
			field: "req_id",
			rec:   "550e8400-e29b-41d4-a716-446655440001",
			live:  "660e8400-e29b-41d4-a716-446655440099",
			recAt: recAt,
			now:   now,
			want:  true,
		},
		{
			name:  "uuid_v4_dashless_admitted",
			field: "req_id",
			rec:   "550e8400e29b41d4a716446655440001",
			live:  "660e8400e29b41d4a716446655440099",
			recAt: recAt,
			now:   now,
			want:  true,
		},
		{
			name:  "uuid_v5_deterministic_refused",
			field: "entity_id",
			rec:   "886313e1-3b8a-5372-9b90-0c9aee199e5d",
			live:  "2ed6657d-e927-568b-95e1-2665a8aea6a2",
			recAt: recAt,
			now:   now,
			want:  false,
		},
		{
			name:  "ulid_fresh_admitted",
			field: "event_id",
			rec:   freshULIDRec,
			live:  freshULIDLive,
			recAt: recAt,
			now:   now,
			want:  true,
		},
		{
			name:  "ulid_stale_entity_refused",
			field: "event_id",
			rec:   staleULIDRec,
			live:  staleULIDLive,
			recAt: recAt,
			now:   now,
			want:  false,
		},
		{
			name:  "objectid_fresh_admitted",
			field: "_id",
			rec:   freshOIDRec,
			live:  freshOIDLive,
			recAt: recAt,
			now:   now,
			want:  true,
		},
		{
			name:  "objectid_stale_historical_refused",
			field: "_id",
			rec:   staleOIDRec,
			live:  staleOIDLive,
			recAt: recAt,
			now:   now,
			want:  false,
		},
		{
			name:  "ksuid_fresh_admitted",
			field: "msg_id",
			rec:   freshKSUIDRec,
			live:  freshKSUIDLive,
			recAt: recAt,
			now:   now,
			want:  true,
		},
		{
			name:  "ksuid_stale_historical_refused",
			field: "msg_id",
			rec:   staleKSUIDRec,
			live:  staleKSUIDLive,
			recAt: recAt,
			now:   now,
			want:  false,
		},

		// --- Positive admit list: 16+ hex ---
		{
			name:  "hex_16_span_id_admitted",
			field: "span_id",
			rec:   "3f2a9c1b7d4e8051",
			live:  "9b1c7d2e4f60a382",
			recAt: recAt,
			now:   now,
			want:  true,
		},
		{
			name:  "hex_32_trace_id_admitted",
			field: "trace_id",
			rec:   "4bf92f3577b34da6a3ce929d0e0e4736",
			live:  "9c81a4e266d50fb1c4df182a7f3b9204",
			recAt: recAt,
			now:   now,
			want:  true,
		},
		{
			name:  "hex_64_nonce_admitted",
			field: "nonce",
			rec:   "4bf92f3577b34da6a3ce929d0e0e47369c81a4e266d50fb1c4df182a7f3b9204",
			live:  "8a12c4d6e8f0123456789abcdef01234fedcba9876543210abcdef1234567890",
			recAt: recAt,
			now:   now,
			want:  true,
		},
		{
			name:  "hex_15_short_refused",
			field: "span_id",
			rec:   "3f2a9c1b7d4e805",
			live:  "9b1c7d2e4f60a38",
			recAt: recAt,
			now:   now,
			want:  false,
		},
		{
			name:  "hex_16_all_digits_refused",
			field: "account_no",
			rec:   "1234567890123456",
			live:  "9876543210987654",
			recAt: recAt,
			now:   now,
			want:  false,
		},
		{
			name:  "hex_64_fixed_prefix_short_tail_refused",
			field: "nonce",
			rec:   "4bf92f3577b34da6a3ce929d0e0e47369c81a4e266d50fb1c4df182a7fa1b2c3",
			live:  "4bf92f3577b34da6a3ce929d0e0e47369c81a4e266d50fb1c4df182a7f9e8d7c",
			recAt: recAt,
			now:   now,
			want:  false,
		},
		{
			name:  "hex_64_denied_digest_field_refused",
			field: "sha256",
			rec:   "4bf92f3577b34da6a3ce929d0e0e47369c81a4e266d50fb1c4df182a7f3b9204",
			live:  "8a12c4d6e8f0123456789abcdef01234fedcba9876543210abcdef1234567890",
			recAt: recAt,
			now:   now,
			want:  false,
		},

		// --- Positive admit list: clock-fitting times & measured durations ---
		{
			name:  "time_rfc3339_fits_clock_admitted",
			field: "updated_at",
			rec:   "2026-12-26T10:00:00Z",
			live:  "2026-12-27T10:00:00Z",
			recAt: recAt,
			now:   now,
			want:  true,
		},
		{
			name:  "time_plain_today_date_fits_clock_admitted",
			field: "day",
			rec:   "2026-12-26",
			live:  "2026-12-27",
			recAt: recAt,
			now:   now,
			want:  true,
		},
		{
			name:  "time_plain_future_offset_today_plus_30d_admitted",
			field: "expires_on",
			rec:   "2027-01-25",
			live:  "2027-01-26",
			recAt: recAt,
			now:   now,
			want:  true,
		},
		{
			name:  "time_rfc3339_off_clock_refused",
			field: "updated_at",
			rec:   "2026-12-26T10:00:00Z",
			live:  "2019-03-04T10:00:00Z",
			recAt: recAt,
			now:   now,
			want:  false,
		},
		{
			name:  "measured_duration_admitted",
			field: "duration_ms",
			rec:   "12.4ms",
			live:  "15.1ms",
			recAt: recAt,
			now:   now,
			want:  true,
		},
		{
			name:  "measured_number_field_admitted",
			field: "duration_ms",
			rec:   "12",
			live:  "15",
			recAt: recAt,
			now:   now,
			want:  true,
		},
		{
			name:  "measured_prose_same_order_diff_duration_admitted",
			field: "msg",
			rec:   "Processed order-1001 in 12.4ms",
			live:  "Processed order-1001 in 15.1ms",
			recAt: recAt,
			now:   now,
			want:  true,
		},
		{
			name:  "measured_prose_changed_order_refused",
			field: "msg",
			rec:   "Processed order-1001 in 12.4ms",
			live:  "Processed order-1002 in 15.1ms",
			recAt: recAt,
			now:   now,
			want:  false,
		},
		{
			name:  "measured_prose_changed_customer_amount_refused",
			field: "msg",
			rec:   "charge alice $50 in 12ms",
			live:  "charge bob $99999 in 15ms",
			recAt: recAt,
			now:   now,
			want:  false,
		},
		{
			name:  "measured_prose_changed_tenant_size_refused",
			field: "msg",
			rec:   "Backup exported 45.2 MB for tenant-a",
			live:  "Backup exported 48.1 MB for tenant-b",
			recAt: recAt,
			now:   now,
			want:  false,
		},
		{
			name:  "measured_mismatched_unit_vs_bare_number_refused",
			field: "duration_ms",
			rec:   "12.4ms",
			live:  "15",
			recAt: recAt,
			now:   now,
			want:  false,
		},

		// --- Positive admit list: host/container owner of a known lock table ---
		{
			name:  "shedlock_locked_by_pod_to_12hex_admitted",
			field: "locked_by",
			rec:   "orders-7c9f6d8b9b-x2k4p",
			live:  "3f2a9c1b7d4e",
			recAt: recAt,
			now:   now,
			want:  true,
		},
		{
			name:  "shedlock_qualified_locked_by_workers_admitted",
			field: "shedlock.locked_by",
			rec:   "worker-1",
			live:  "worker-2",
			recAt: recAt,
			now:   now,
			want:  true,
		},
		{
			name:  "shedlock_locked_by_fqdn_admitted",
			field: "shedlock.locked_by",
			rec:   "ip-10-0-1-12.ec2.internal",
			live:  "ip-10-0-1-44.ec2.internal",
			recAt: recAt,
			now:   now,
			want:  true,
		},
		{
			name:  "quartz_instance_name_host_pid_admitted",
			field: "qrtz_locks.instance_name",
			rec:   "app-1@4821",
			live:  "app-2@9910",
			recAt: recAt,
			now:   now,
			want:  true,
		},
		{
			name:  "quartz_instance_name_auto_ts_admitted",
			field: "qrtz_scheduler_state.instance_name",
			rec:   "web-011703745123456",
			live:  "web-021703745999888",
			recAt: recAt,
			now:   now,
			want:  true,
		},
		{
			name:  "k8s_lease_holder_identity_admitted",
			field: "holder_identity",
			rec:   "orders-7c9f6d8b9b-x2k4p",
			live:  "orders-6b8d5c7f8c-m9q2r",
			recAt: recAt,
			now:   now,
			want:  true,
		},
		{
			name:  "shedlock_locked_by_order_number_refused",
			field: "locked_by",
			rec:   "order-1001",
			live:  "order-1002",
			recAt: recAt,
			now:   now,
			want:  false,
		},
		{
			name:  "shedlock_locked_by_email_refused",
			field: "locked_by",
			rec:   "alice@example.com",
			live:  "bob@example.com",
			recAt: recAt,
			now:   now,
			want:  false,
		},
		{
			name:  "non_lock_field_instance_name_pod_refused",
			field: "instance_name",
			rec:   "orders-7c9f6d8b9b-x2k4p",
			live:  "3f2a9c1b7d4e",
			recAt: recAt,
			now:   now,
			want:  false,
		},

		// --- Additional negative guards ---
		{
			name:  "plain_number_refused",
			field: "amount",
			rec:   "100",
			live:  "250",
			recAt: recAt,
			now:   now,
			want:  false,
		},
		{
			name:  "email_refused",
			field: "email",
			rec:   "alice@example.com",
			live:  "bob@example.com",
			recAt: recAt,
			now:   now,
			want:  false,
		},
		{
			name:  "secret_field_uuid_refused",
			field: "client_secret",
			rec:   "550e8400-e29b-41d4-a716-446655440001",
			live:  "660e8400-e29b-41d4-a716-446655440099",
			recAt: recAt,
			now:   now,
			want:  false,
		},
		{
			name:  "equal_values_refused",
			field: "req_id",
			rec:   "550e8400-e29b-41d4-a716-446655440001",
			live:  "550e8400-e29b-41d4-a716-446655440001",
			recAt: recAt,
			now:   now,
			want:  false,
		},
		{
			name:  "mismatched_kind_uuid_vs_plain_refused",
			field: "req_id",
			rec:   "550e8400-e29b-41d4-a716-446655440001",
			live:  "order-1002",
			recAt: recAt,
			now:   now,
			want:  false,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got := AdmitBareReceiptWriteDiffWithOptions(tc.field, tc.rec, tc.live, Options{
				FieldName:  tc.field,
				RecordedAt: tc.recAt,
				Now:        tc.now,
			})
			if got != tc.want {
				t.Fatalf("AdmitBareReceiptWriteDiffWithOptions(%q, %q, %q) = %v, want %v", tc.field, tc.rec, tc.live, got, tc.want)
			}
		})
	}

	// Verify the 4-argument wrapper directly with wall-clock anchoring.
	t.Run("four_arg_wrapper_smoke", func(t *testing.T) {
		nowWall := time.Now().UTC()
		recWall := nowWall.Add(-24 * time.Hour)
		if !AdmitBareReceiptWriteDiff("req_id", "550e8400-e29b-41d4-a716-446655440001", "660e8400-e29b-41d4-a716-446655440099", recWall) {
			t.Fatal("4-arg wrapper must admit UUID v4 pair")
		}
		if !AdmitBareReceiptWriteDiff("day", recWall.Format("2006-01-02"), nowWall.Format("2006-01-02"), recWall) {
			t.Fatal("4-arg wrapper must admit today calendar date fitting wall clock")
		}
		if AdmitBareReceiptWriteDiff("order", "order-1001", "order-1002", recWall) {
			t.Fatal("4-arg wrapper must refuse order-N")
		}
		if !AdmitBareReceiptWriteDiff("locked_by", "orders-7c9f6d8b9b-x2k4p", "3f2a9c1b7d4e", recWall) {
			t.Fatal("4-arg wrapper must admit ShedLock locked_by pod->12hex")
		}
		// Ensure random 16-byte nonces work.
		var r1, r2 [12]byte
		_, _ = rand.Read(r1[:])
		_, _ = rand.Read(r2[:])
		// Force non-historical top byte (0x01 -> year 1970) and mixed hex.
		r1[0], r1[1] = 0x01, 0xab
		r2[0], r2[1] = 0x02, 0xcd
		h1, h2 := hex.EncodeToString(r1[:]), hex.EncodeToString(r2[:])
		if !AdmitBareReceiptWriteDiff("nonce", h1, h2, recWall) {
			t.Fatalf("4-arg wrapper must admit random 24-hex non-historical nonce pair (%s, %s)", h1, h2)
		}
	})

	t.Run("appzone_cross_midnight_future_offset_date", func(t *testing.T) {
		ist := time.FixedZone("IST", 5*3600+30*60)
		// 2026-12-26 20:00 UTC is 2026-12-27 01:30 IST (+30d -> 2027-01-26).
		// 2026-12-27 20:00 UTC is 2026-12-28 01:30 IST (+30d -> 2027-01-27).
		rAt := time.Date(2026, 12, 26, 20, 0, 0, 0, time.UTC)
		nAt := time.Date(2026, 12, 27, 20, 0, 0, 0, time.UTC)
		if !AdmitBareReceiptWriteDiffWithOptions("expires_on", "2027-01-26", "2027-01-27", Options{
			FieldName:  "expires_on",
			RecordedAt: rAt,
			Now:        nAt,
			AppZone:    ist,
		}) {
			t.Fatal("AppZone cross-midnight today+30d expiry date must be admitted")
		}
		if AdmitBareReceiptWriteDiffWithOptions("birth_date", "1990-05-01", "1990-05-02", Options{
			FieldName:  "birth_date",
			RecordedAt: rAt,
			Now:        nAt,
			AppZone:    ist,
		}) {
			t.Fatal("AppZone must never admit fixed birth date")
		}
	})
}

func TestAdmitBareReceiptWriteDiff_TimestampOffsetAndLockTime(t *testing.T) {
	recAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	nowNextDayShifted := time.Date(2026, 12, 28, 10, 2, 0, 0, time.UTC) // +1d and +2m (>10s offset tol)
	ist := time.FixedZone("IST", 5*3600+30*60)

	cases := []struct {
		name    string
		field   string
		rec     string
		live    string
		recAt   time.Time
		now     time.Time
		appZone *time.Location
		want    bool
	}{
		// --- Addition (a): full timestamp with identical time-of-day and exact calendar-day shift ---
		{
			name:  "ts_offset_naive_fixed_noon_next_day_admitted",
			field: "updated_at",
			rec:   "2026-12-27 12:00:00.000",
			live:  "2026-12-28 12:00:00.000",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  true,
		},
		{
			name:  "ts_offset_rfc3339_utc_next_day_admitted",
			field: "scheduled_at",
			rec:   "2026-12-27T12:00:00Z",
			live:  "2026-12-28T12:00:00Z",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  true,
		},
		{
			name:  "ts_offset_rfc3339_explicit_zone_cross_utc_midnight_admitted",
			field: "scheduled_at",
			rec:   "2026-12-27T12:00:00+05:30",
			live:  "2026-12-28T12:00:00+05:30",
			recAt: time.Date(2026, 12, 26, 20, 0, 0, 0, time.UTC),
			now:   time.Date(2026, 12, 27, 20, 5, 0, 0, time.UTC),
			want:  true,
		},
		{
			name:  "ts_offset_future_30d_same_time_of_day_admitted",
			field: "expires_at",
			rec:   "2027-01-26 12:00:00.000",
			live:  "2027-01-27 12:00:00.000",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  true,
		},
		{
			name:    "ts_offset_naive_appzone_cross_midnight_admitted",
			field:   "expires_at",
			rec:     "2027-01-26 09:30:00.000",
			live:    "2027-01-27 09:30:00.000",
			recAt:   time.Date(2026, 12, 26, 20, 0, 0, 0, time.UTC),
			now:     time.Date(2026, 12, 27, 20, 5, 0, 0, time.UTC),
			appZone: ist,
			want:    true,
		},
		{
			name:  "ts_offset_birth_date_timestamp_refused",
			field: "birth_date",
			rec:   "1990-05-01 12:00:00.000",
			live:  "1990-05-02 12:00:00.000",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  false,
		},
		{
			name:  "ts_offset_other_day_plus_3d_refused",
			field: "updated_at",
			rec:   "2026-12-27 12:00:00.000",
			live:  "2026-12-30 12:00:00.000",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  false,
		},
		{
			name:  "ts_offset_old_2019_day_refused",
			field: "updated_at",
			rec:   "2026-12-27 12:00:00.000",
			live:  "2019-03-04 12:00:00.000",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  false,
		},
		{
			name:  "ts_offset_different_time_of_day_refused",
			field: "updated_at",
			rec:   "2026-12-27 12:00:00.000",
			live:  "2026-12-28 12:00:01.000",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  false,
		},
		{
			name:  "ts_offset_same_utc_day_explicit_z_refused",
			field: "updated_at",
			rec:   "2026-12-27T12:00:00Z",
			live:  "2026-12-28T12:00:00Z",
			recAt: time.Date(2026, 12, 27, 2, 0, 0, 0, time.UTC),
			now:   time.Date(2026, 12, 27, 22, 0, 0, 0, time.UTC),
			want:  false,
		},
		{
			name:  "ts_offset_mismatched_zone_offset_refused",
			field: "updated_at",
			rec:   "2026-12-27T12:00:00Z",
			live:  "2026-12-28T12:00:00+05:30",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  false,
		},

		// --- Addition (b): time columns of a KNOWN lock table (with table), <= 10m apart ---
		{
			name:  "lock_time_shedlock_locked_at_frozen_plus_30s_admitted",
			field: "shedlock.locked_at",
			rec:   "2026-12-27 11:00:00.000",
			live:  "2026-12-27 11:00:30.500",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  true,
		},
		{
			name:  "lock_time_shedlock_lock_until_frozen_minus_30s_admitted",
			field: "shedlock.lock_until",
			rec:   "2026-12-27 11:01:00.000",
			live:  "2026-12-27 11:00:30.000",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  true,
		},
		{
			name:  "lock_time_schema_qualified_exact_10m_plus_admitted",
			field: "public.shedlock.locked_at",
			rec:   "2026-12-27 11:00:00.000",
			live:  "2026-12-27 11:10:00.000",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  true,
		},
		{
			name:  "lock_time_quoted_sql_exact_10m_minus_admitted",
			field: `"shedlock"."lock_until"`,
			rec:   "2026-12-27 11:00:00.000",
			live:  "2026-12-27 10:50:00.000",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  true,
		},
		{
			name:  "lock_time_slash_qualified_shedlock_admitted",
			field: "shedlock/locked_at",
			rec:   "2026-12-27 11:00:00.000",
			live:  "2026-12-27 11:00:30.000",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  true,
		},
		{
			name:  "lock_time_rest_path_locks_job1_locked_at_admitted",
			field: "locks/job1.locked_at",
			rec:   "2026-12-27 11:00:00.000",
			live:  "2026-12-27 11:00:30.500",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  true,
		},
		{
			name:  "lock_time_rest_path_locks_job1_lock_until_admitted",
			field: "locks/job1.lock_until",
			rec:   "2026-12-27 11:01:00.000",
			live:  "2026-12-27 11:01:30.500",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  true,
		},
		{
			name:  "lock_time_colon_key_shedlock_job1_locked_at_admitted",
			field: "shedlock:job1.locked_at",
			rec:   "2026-12-27 11:00:00.000",
			live:  "2026-12-27 11:00:30.500",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  true,
		},
		{
			name:  "lock_time_ordinary_rest_path_orders_job1_locked_at_refused",
			field: "orders/job1.locked_at",
			rec:   "2026-12-27 11:00:00.000",
			live:  "2026-12-27 11:00:30.500",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  false,
		},
		{
			name:  "lock_time_generic_route_own_locked_at_refused",
			field: "own.locked_at",
			rec:   "2026-12-27 11:00:00.000",
			live:  "2026-12-27 11:00:30.500",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  false,
		},
		{
			name:  "lock_time_quartz_last_checkin_time_epoch_ms_admitted",
			field: "qrtz_scheduler_state.last_checkin_time",
			rec:   "1798365600000",
			live:  "1798365630000",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  true,
		},
		{
			name:  "lock_time_k8s_leases_renew_time_rfc3339_admitted",
			field: "leases.renew_time",
			rec:   "2026-12-27T11:00:00Z",
			live:  "2026-12-27T11:00:45Z",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  true,
		},
		{
			name:  "lock_time_k8s_leases_spec_renew_time_nested_admitted",
			field: "leases.spec.renew_time",
			rec:   "2026-12-27T11:00:00Z",
			live:  "2026-12-27T11:00:45Z",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  true,
		},
		{
			name:  "lock_time_k8s_leases_spec_acquire_time_nested_admitted",
			field: "leases.spec.acquire_time",
			rec:   "2026-12-27T11:00:00Z",
			live:  "2026-12-27T11:02:00Z",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  true,
		},
		{
			name:  "lock_owner_rest_path_locks_job1_owner_admitted",
			field: "locks/job1.owner",
			rec:   "worker-1",
			live:  "worker-2",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  true,
		},
		{
			name:  "lock_time_k8s_leases_acquire_time_rfc3339_admitted",
			field: "k8s_leases.acquire_time",
			rec:   "2026-12-27T11:00:00Z",
			live:  "2026-12-27T11:02:00Z",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  true,
		},
		{
			name:  "lock_time_distributed_locks_expires_at_admitted",
			field: "distributed_locks.expires_at",
			rec:   "2026-12-27 11:05:00.000",
			live:  "2026-12-27 11:07:00.000",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  true,
		},
		{
			name:  "lock_time_job_locks_heartbeat_at_admitted",
			field: "job_locks.heartbeat_at",
			rec:   "2026-12-27 11:00:00.000",
			live:  "2026-12-27 11:03:00.000",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  true,
		},

		// --- Must stay refused for Addition (b) ---
		{
			name:  "lock_time_11_minutes_forward_refused",
			field: "shedlock.locked_at",
			rec:   "2026-12-27 11:00:00.000",
			live:  "2026-12-27 11:11:00.000",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  false,
		},
		{
			name:  "lock_time_11_minutes_backward_refused",
			field: "shedlock.lock_until",
			rec:   "2026-12-27 11:00:00.000",
			live:  "2026-12-27 10:49:00.000",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  false,
		},
		{
			name:  "lock_time_10m01s_refused",
			field: "shedlock.locked_at",
			rec:   "2026-12-27 11:00:00.000",
			live:  "2026-12-27 11:10:01.000",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  false,
		},
		{
			name:  "lock_time_quartz_11_minutes_refused",
			field: "qrtz_scheduler_state.last_checkin_time",
			rec:   "1798365600000",
			live:  "1798366260000",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  false,
		},
		{
			name:  "ordinary_table_locked_at_refused",
			field: "orders.locked_at",
			rec:   "2026-12-27 11:00:00.000",
			live:  "2026-12-27 11:00:30.000",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  false,
		},
		{
			name:  "ordinary_table_lock_until_refused",
			field: "users.lock_until",
			rec:   "2026-12-27 11:01:00.000",
			live:  "2026-12-27 11:01:30.000",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  false,
		},
		{
			name:  "ordinary_table_last_checkin_time_refused",
			field: "sessions.last_checkin_time",
			rec:   "1798365600000",
			live:  "1798365630000",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  false,
		},
		{
			name:  "unqualified_locked_at_without_table_refused",
			field: "locked_at",
			rec:   "2026-12-27 11:00:00.000",
			live:  "2026-12-27 11:00:30.000",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  false,
		},
		{
			name:  "unqualified_lock_until_without_table_refused",
			field: "lock_until",
			rec:   "2026-12-27 11:01:00.000",
			live:  "2026-12-27 11:01:30.000",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  false,
		},
		{
			name:  "unqualified_last_checkin_time_without_table_refused",
			field: "last_checkin_time",
			rec:   "1798365600000",
			live:  "1798365630000",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  false,
		},
		{
			name:  "lock_table_birth_date_timestamp_within_10m_refused",
			field: "shedlock.locked_at",
			rec:   "1990-05-01 11:00:00.000",
			live:  "1990-05-01 11:00:30.000",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  false,
		},
		{
			name:  "lock_table_other_day_refused",
			field: "shedlock.locked_at",
			rec:   "2026-12-27 11:00:00.000",
			live:  "2026-12-29 11:00:00.000",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  false,
		},
		{
			name:  "lock_table_non_time_column_name_refused",
			field: "shedlock.name",
			rec:   "job1",
			live:  "job2",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  false,
		},
		{
			name:  "lock_table_weekday_refused",
			field: "shedlock.day_of_week",
			rec:   "5",
			live:  "6",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  false,
		},
		{
			name:  "lock_table_weekday_word_in_time_col_refused",
			field: "shedlock.locked_at",
			rec:   "Sunday",
			live:  "Monday",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  false,
		},
		{
			name:  "lock_table_other_column_birth_date_refused",
			field: "shedlock.birth_date",
			rec:   "1990-05-01",
			live:  "1990-05-02",
			recAt: recAt,
			now:   nowNextDayShifted,
			want:  false,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got := AdmitBareReceiptWriteDiffWithOptions(tc.field, tc.rec, tc.live, Options{
				FieldName:  tc.field,
				RecordedAt: tc.recAt,
				Now:        tc.now,
				AppZone:    tc.appZone,
			})
			if got != tc.want {
				t.Fatalf("AdmitBareReceiptWriteDiffWithOptions(%q, %q, %q) = %v, want %v", tc.field, tc.rec, tc.live, got, tc.want)
			}
		})
	}
}

func TestAdmitBareReceiptWriteDiff_B1LockTableScopeAndB4ZeroOffsetZones(t *testing.T) {
	recAt := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	nowNextDayShifted := time.Date(2026, 12, 28, 10, 2, 0, 0, time.UTC)

	t.Run("B1_nested_child_and_business_lease_fields_refused", func(t *testing.T) {
		ownerCases := []struct {
			name  string
			field string
			rec   string
			live  string
			want  bool
		}{
			{"dot_child_locks_orders_owner_refused", "locks.orders.owner", "worker-1", "worker-2", false},
			{"dot_child_locks_orders_host_refused", "locks.orders.host", "ip-10-0-1-12.ec2.internal", "ip-10-0-1-44.ec2.internal", false},
			{"deep_rest_leases_api_customers_host_refused", "leases/api/customers.host", "worker-1", "worker-2", false},
			{"deep_rest_locks_orders_items_owner_refused", "locks/orders/items.owner", "worker-1", "worker-2", false},
			{"business_car_leases_owner_refused", "car_leases.owner", "worker-1", "worker-2", false},
			{"valid_leases_spec_owner_admitted", "leases.spec.owner", "worker-1", "worker-2", true},
			{"valid_locks_job1_owner_admitted", "locks/job1.owner", "worker-1", "worker-2", true},
			{"valid_schema_shedlock_owner_admitted", "public.shedlock.owner", "worker-1", "worker-2", true},
		}
		for _, tc := range ownerCases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				gotWrite := AdmitBareReceiptWriteDiffWithOptions(tc.field, tc.rec, tc.live, Options{
					FieldName:  tc.field,
					RecordedAt: recAt,
					Now:        nowNextDayShifted,
				})
				if gotWrite != tc.want {
					t.Fatalf("AdmitBareReceiptWriteDiffWithOptions(%q) = %v, want %v", tc.field, gotWrite, tc.want)
				}
				gotAppMade := IsAppMadePerStartValue(tc.field, tc.live)
				if gotAppMade != tc.want {
					t.Fatalf("IsAppMadePerStartValue(%q, %q) = %v, want %v", tc.field, tc.live, gotAppMade, tc.want)
				}
			})
		}

		timeCases := []struct {
			name  string
			field string
			rec   string
			live  string
			want  bool
		}{
			{"dot_child_locks_orders_expires_at_refused", "locks.orders.expires_at", "2026-12-27 11:00:00.000", "2026-12-27 11:00:30.000", false},
			{"dot_child_locks_orders_locked_at_refused", "locks.orders.locked_at", "2026-12-27 11:00:00.000", "2026-12-27 11:00:30.000", false},
			{"deep_rest_leases_api_customers_renew_time_refused", "leases/api/customers.renew_time", "2026-12-27T11:00:00Z", "2026-12-27T11:00:30Z", false},
			{"business_car_leases_expires_at_refused", "car_leases.expires_at", "2026-12-27 11:00:00.000", "2026-12-27 11:00:30.000", false},
			{"generic_leases_expires_at_refused", "leases.expires_at", "2026-12-27 11:00:00.000", "2026-12-27 11:00:30.000", false},
			{"generic_locks_expires_at_refused", "locks.expires_at", "2026-12-27 11:00:00.000", "2026-12-27 11:00:30.000", false},
			{"arbitrary_suffix_door_locks_expires_at_refused", "door_locks.expires_at", "2026-12-27 11:00:00.000", "2026-12-27 11:00:30.000", false},
			{"valid_leases_my_lock_spec_renew_time_admitted", "leases/my-lock.spec.renew_time", "2026-12-27T11:00:00Z", "2026-12-27T11:00:30Z", true},
			{"valid_distributed_locks_expires_at_admitted", "distributed_locks.expires_at", "2026-12-27 11:00:00.000", "2026-12-27 11:00:30.000", true},
			{"valid_distributed_leases_expires_at_admitted", "distributed_leases.expires_at", "2026-12-27 11:00:00.000", "2026-12-27 11:00:30.000", true},
			{"valid_leader_leases_expires_at_admitted", "leader_leases.expires_at", "2026-12-27 11:00:00.000", "2026-12-27 11:00:30.000", true},
			{"valid_k8s_leases_expires_at_admitted", "k8s_leases.expires_at", "2026-12-27 11:00:00.000", "2026-12-27 11:00:30.000", true},
		}
		for _, tc := range timeCases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				got := AdmitBareReceiptWriteDiffWithOptions(tc.field, tc.rec, tc.live, Options{
					FieldName:  tc.field,
					RecordedAt: recAt,
					Now:        nowNextDayShifted,
				})
				if got != tc.want {
					t.Fatalf("AdmitBareReceiptWriteDiffWithOptions(%q) = %v, want %v", tc.field, got, tc.want)
				}
			})
		}
	})

	t.Run("B4_utc_zero_offset_equivalence_and_synthetic_mst_rejected", func(t *testing.T) {
		zoneCases := []struct {
			name  string
			field string
			rec   string
			live  string
			recAt time.Time
			now   time.Time
			want  bool
		}{
			{
				name:  "lock_time_Z_vs_plus0000_admitted",
				field: "shedlock.locked_at",
				rec:   "2026-12-27T11:00:00Z",
				live:  "2026-12-27T11:00:30+00:00",
				recAt: recAt,
				now:   nowNextDayShifted,
				want:  true,
			},
			{
				name:  "lock_time_plus0000_vs_Z_admitted",
				field: "shedlock.locked_at",
				rec:   "2026-12-27T11:00:00+00:00",
				live:  "2026-12-27T11:00:30Z",
				recAt: recAt,
				now:   nowNextDayShifted,
				want:  true,
			},
			{
				name:  "lock_time_plus0000_vs_minus0000_admitted",
				field: "shedlock.locked_at",
				rec:   "2026-12-27T11:00:00+00:00",
				live:  "2026-12-27T11:00:30-00:00",
				recAt: recAt,
				now:   nowNextDayShifted,
				want:  true,
			},
			{
				name:  "date_offset_Z_vs_plus0000_admitted",
				field: "scheduled_at",
				rec:   "2026-12-27T12:00:00Z",
				live:  "2026-12-28T12:00:00+00:00",
				recAt: recAt,
				now:   nowNextDayShifted,
				want:  true,
			},
			{
				name:  "date_offset_UTC_vs_GMT_admitted",
				field: "scheduled_at",
				rec:   "2026-12-27 12:00:00 UTC",
				live:  "2026-12-28 12:00:00 GMT",
				recAt: recAt,
				now:   nowNextDayShifted,
				want:  true,
			},
			{
				name:  "date_offset_GMT_plus0_admitted",
				field: "scheduled_at",
				rec:   "2026-12-27 12:00:00 GMT+0",
				live:  "2026-12-28 12:00:00 GMT+0",
				recAt: recAt,
				now:   nowNextDayShifted,
				want:  true,
			},
			{
				name:  "date_offset_GMT_minus00_vs_UTC_admitted",
				field: "scheduled_at",
				rec:   "2026-12-27 12:00:00 GMT-00",
				live:  "2026-12-28 12:00:00 UTC",
				recAt: recAt,
				now:   nowNextDayShifted,
				want:  true,
			},
			{
				name:  "lock_time_GMT_plus0_admitted",
				field: "shedlock.locked_at",
				rec:   "2026-12-27 11:00:00 GMT+0",
				live:  "2026-12-27 11:00:30 GMT+0",
				recAt: recAt,
				now:   nowNextDayShifted,
				want:  true,
			},
			{
				name:  "lock_time_GMT_minus0_vs_GMT_plus00_admitted",
				field: "shedlock.locked_at",
				rec:   "2026-12-27 11:00:00 GMT-0",
				live:  "2026-12-27 11:00:30 GMT+00",
				recAt: recAt,
				now:   nowNextDayShifted,
				want:  true,
			},
			{
				name:  "http_date_GMT_plus0_admitted",
				field: "scheduled_at",
				rec:   "Sun, 27 Dec 2026 12:00:00 GMT+0",
				live:  "Mon, 28 Dec 2026 12:00:00 GMT+0",
				recAt: recAt,
				now:   nowNextDayShifted,
				want:  true,
			},
			{
				name:  "date_offset_synthetic_IST_same_IST_day_refused",
				field: "scheduled_at",
				rec:   "2026-12-27 12:00:00 IST",
				live:  "2026-12-28 12:00:00 IST",
				recAt: time.Date(2026, 12, 26, 20, 0, 0, 0, time.UTC),
				now:   time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC),
				want:  false,
			},
			{
				name:  "date_offset_synthetic_EST_same_EST_day_refused",
				field: "scheduled_at",
				rec:   "2026-12-27 12:00:00 EST",
				live:  "2026-12-28 12:00:00 EST",
				recAt: time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC),
				now:   time.Date(2026, 12, 28, 3, 0, 0, 0, time.UTC),
				want:  false,
			},
			{
				name:  "lock_time_synthetic_EST_vs_PST_refused",
				field: "shedlock.locked_at",
				rec:   "2026-12-27 11:00:00 EST",
				live:  "2026-12-27 11:00:30 PST",
				recAt: recAt,
				now:   nowNextDayShifted,
				want:  false,
			},
			{
				name:  "lock_time_UTC_vs_synthetic_EST_refused",
				field: "shedlock.locked_at",
				rec:   "2026-12-27 11:00:00 UTC",
				live:  "2026-12-27 11:00:30 EST",
				recAt: recAt,
				now:   nowNextDayShifted,
				want:  false,
			},
			{
				name:  "date_offset_fixed_minus0500_across_us_dst_admitted",
				field: "scheduled_at",
				rec:   "2026-03-07T12:00:00-05:00",
				live:  "2026-03-08T12:00:00-05:00",
				recAt: time.Date(2026, 3, 7, 17, 0, 0, 0, time.UTC),
				now:   time.Date(2026, 3, 8, 17, 5, 0, 0, time.UTC),
				want:  true,
			},
		}
		for _, tc := range zoneCases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				got := AdmitBareReceiptWriteDiffWithOptions(tc.field, tc.rec, tc.live, Options{
					FieldName:  tc.field,
					RecordedAt: tc.recAt,
					Now:        tc.now,
				})
				if got != tc.want {
					t.Fatalf("AdmitBareReceiptWriteDiffWithOptions(%q, %q, %q) = %v, want %v", tc.field, tc.rec, tc.live, got, tc.want)
				}
			})
		}
	})
}
