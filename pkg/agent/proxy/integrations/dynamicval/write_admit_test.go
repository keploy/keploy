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
