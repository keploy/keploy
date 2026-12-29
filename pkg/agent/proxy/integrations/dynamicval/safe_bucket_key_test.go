package dynamicval

import (
	"fmt"
	"math/rand"
	"testing"
	"time"
)

func testSafeKeyOptionsMatrix() []Options {
	recUTC := time.Date(2026, 12, 27, 10, 30, 0, 0, time.UTC)
	nowNextDay := time.Date(2026, 12, 28, 10, 30, 0, 0, time.UTC)
	nowYearRoll := time.Date(2027, 1, 2, 10, 30, 0, 0, time.UTC)
	ist := time.FixedZone("IST", 5*3600+30*60)
	pst := time.FixedZone("PST", -8*3600)
	return []Options{
		{RecordedAt: recUTC, Now: nowNextDay},
		{RecordedAt: recUTC, Now: nowNextDay, AppZone: ist},
		{RecordedAt: recUTC, Now: nowNextDay, AppZone: pst},
		{RecordedAt: recUTC, Now: nowNextDay, IndexIncomplete: true},
		{RecordedAt: recUTC, Now: nowNextDay, ObservedChanging: true},
		{RecordedAt: recUTC, Now: nowYearRoll},
		{RecordedAt: recUTC, Now: nowYearRoll, ObservedChanging: true},
		{RecordedAt: recUTC, Now: recUTC},
		{},
	}
}

func assertSafeKeyJudgeInvariant(t testing.TB, field, a, b string, keyOpts SafeDifferentKeyOptions) {
	t.Helper()
	ka, okA := SafeDifferentBucketKeyWithOptions(field, a, keyOpts)
	kb, okB := SafeDifferentBucketKeyWithOptions(field, b, keyOpts)
	if !okA || !okB || !ka.GuaranteedDifferent(kb) {
		return
	}
	for i, opts := range testSafeKeyOptionsMatrix() {
		v, k, reason := MatchFieldValueVerdict(field, a, b, opts)
		if v != VerdictDifferent {
			t.Fatalf("INVARIANT VIOLATION: field=%q a=%q b=%q keyOpts=%+v ka=%+v kb=%+v opts[%d]=%+v -> verdict=%v kind=%v reason=%q (want VerdictDifferent)",
				field, a, b, keyOpts, ka, kb, i, opts, v, k, reason)
		}
	}
}

// FuzzSafeDifferentBucketKey enforces the positive-list bucket-key invariant:
// whenever SafeDifferentBucketKey returns ok=true for both values and their
// keys guarantee inequality, MatchFieldValueVerdict MUST return
// VerdictDifferent across every clock, zone, completeness, and observed-changing
// combination.
func FuzzSafeDifferentBucketKey(f *testing.F) {
	seeds := []struct {
		field, a, b string
	}{
		// Safe plain numbers
		{"user_id", "1", "2"},
		{"amount", "19.99", "20.00"},
		{"store_id", "1500001", "1500002"},
		{"delta", "-42", "-43"},
		{"qty", "007", "8"},
		// Safe plain words
		{"status", "open", "closed"},
		{"role", "admin_user", "guest_user"},
		{"label", "hello world", "goodbye world"},
		// Safe plain emails
		{"email", "alice@example.com", "bob@example.com"},
		{"contact", "first.last@corp.example.org", "other.user@corp.example.org"},
		// Safe IBANs
		{"iban", "DE89370400440532013000", "GB29NWBK60161331926819"},
		// Cross-class edge cases
		{"code", "1234", "cafe"},
		{"field", "alice", "bob@example.com"},
		{"field", "order.created", "user.created"},
		// Unsafe everyday values that the shared judge keeps Unclear or AppMinted
		{"order_id", "order-1001", "order-1002"},
		{"email", "user1@example.com", "user2@example.com"},
		{"host", "3f2a9c1b7d4e", "9b1c7d2e4f60"},
		{"ip", "10.42.0.17", "10.42.0.23"},
		{"thread", "http-nio-8080-exec-1", "http-nio-8080-exec-2"},
		{"password", "$2a$10$abcdefghijklmnopqrstuv", "$2a$10$zyxwvutsrqponmlkjihgfe"},
		{"key", "sess:550e8400-e29b-41d4-a716-446655440001", "sess:6ba7b810-9dad-41d1-80b4-00c04fd430c8"},
		{"path", "/orders/550e8400-e29b-41d4-a716-446655440001", "/orders/6ba7b810-9dad-41d1-80b4-00c04fd430c8"},
		{"id", "184467440737095516", "184467440737095517"},
		{"", "101", "102"},
		{"pid", "4123", "4125"},
		{"client_port", "51001", "51002"},
		{"otp", "123456", "654321"},
		{"expires_in", "3598", "3597"},
		{"day_of_week", "5", "6"},
		{"hour", "10", "11"},
		{"day", "27", "28"},
		{"month", "12", "1"},
		{"weekday", "FRIDAY", "SATURDAY"},
		{"month_name", "December", "January"},
		{"title", "Daily report for Friday", "Daily report for Saturday"},
		{"email", "friday@example.com", "saturday@example.com"},
		{"batch_no", "202612270001", "202612280001"},
		{"batch_ts", "20261228103045", "20261228103046"},
		{"period", "202612", "202701"},
		{"year", "2026", "2027"},
		{"file", "INV-2026122801.pdf", "INV-2026122901.pdf"},
		{"score", "1798436000.123", "1798436001.456"},
		{"rate_key", "rate:42:29973933", "rate:42:29973934"},
		{"ids", "1,2,3", "3,2,1"},
		{"sort", "name,age", "age,name"},
		{"payload", `{"a":1,"b":2}`, `{"b":2,"a":1}`},
		{"token", "AbcDefGhiJklMnoPqrStUvWx", "ZyXwVuTsRqPoNmLkJiHgFeDc"},
		{"word", "abcdefabcdefabcd", "fedcbafedcbafedc"},
		{"word", "AbcDefGhiJklMnoPqrSt", "ZyXwVuTsRqPoNmLkJiHg"},
		{"note", "the quick brown fox jumps over", "a slow green dog sleeps under"},
		{"hostname", "worker", "server"},
		{"days_overdue", "3", "4"},
		{"tz_offset", "-330", "-300"},
		{"timezone", "UTC", "GMT"},
		{"duration_ms", "12", "15"},
		{"DurationSeconds", "10", "10.5"},
		{"time", "10", "10.5"},
		{"x-request-id", "alpha", "beta"},
		{"authorization", "alpha", "beta"},
		{"spaced", " 42 ", " 99 "},
		{"deployment_id", "1234567890", "1234567891"},
		{"date_num", "20261227", "20261228"},
	}
	for _, s := range seeds {
		f.Add(s.field, s.a, s.b)
	}
	f.Fuzz(func(t *testing.T, field, a, b string) {
		assertSafeKeyJudgeInvariant(t, field, a, b, SafeDifferentKeyOptions{})
		assertSafeKeyJudgeInvariant(t, field, a, b, SafeDifferentKeyOptions{CaseInsensitive: true})
	})
}

func TestSafeDifferentBucketKey_PositiveAndNegativeCatalog(t *testing.T) {
	// Values that MUST return ok=true (keep everyday equality indexing fast).
	mustSafe := []struct {
		name  string
		field string
		val   string
		class SafeDifferentKeyClass
	}{
		{"plain_int", "user_id", "1500001", SafeDifferentClassNumber},
		{"plain_neg_int", "delta", "-42", SafeDifferentClassNumber},
		{"plain_decimal", "amount", "19.99", SafeDifferentClassNumber},
		{"plain_word", "status", "active", SafeDifferentClassWord},
		{"plain_snake", "event_type", "order_created", SafeDifferentClassWord},
		{"plain_short_phrase", "greeting", "hello world", SafeDifferentClassWord},
		{"plain_email", "email", "alice@example.com", SafeDifferentClassEmail},
		{"plain_iban", "iban", "DE89370400440532013000", SafeDifferentClassIBAN},
	}
	for _, tc := range mustSafe {
		k, ok := SafeDifferentBucketKey(tc.field, tc.val)
		if !ok || k.Class != tc.class {
			t.Fatalf("%s (%q=%q): got (class=%v, ok=%v), want (class=%v, ok=true)",
				tc.name, tc.field, tc.val, k.Class, ok, tc.class)
		}
	}

	// Values that MUST return ok=false (never falsely refuse values the shared
	// judge keeps Unclear or AppMinted).
	mustUnsafe := []struct {
		name  string
		field string
		val   string
	}{
		{"numbered_text", "order_id", "order-1001"},
		{"numbered_email", "email", "user1@example.com"},
		{"docker_12hex", "host", "3f2a9c1b7d4e"},
		{"private_ip", "ip", "10.42.0.17"},
		{"thread_name", "worker_label", "http-nio-8080-exec-1"},
		{"bcrypt", "password_hash", "$2a$10$abcdefghijklmnopqrstuv"},
		{"wrapped_uuid_colon", "key", "sess:550e8400-e29b-41d4-a716-446655440001"},
		{"wrapped_uuid_path", "path", "/orders/550e8400-e29b-41d4-a716-446655440001"},
		{"long_18digit_id", "user_id", "184467440737095516"},
		{"unnamed_number", "", "1500001"},
		{"pid_field", "pid", "4123"},
		{"client_port_field", "client_port", "51001"},
		{"otp_field", "otp", "123456"},
		{"expires_in_field", "expires_in", "3598"},
		{"ttl_field", "ttl", "60"},
		{"nonce_field", "nonce", "987654"},
		{"measured_field", "latency_ms", "15"},
		{"duration_seconds", "DurationSeconds", "10"},
		{"bare_time", "time", "10"},
		{"day_of_week", "day_of_week", "5"},
		{"hour_field", "hour", "10"},
		{"day_field", "day", "27"},
		{"month_field", "month", "12"},
		{"weekday_word", "label", "FRIDAY"},
		{"month_word", "label", "December"},
		{"weekday_in_sentence", "title", "Daily report for Friday"},
		{"weekday_in_email", "email", "friday@example.com"},
		{"batch_12digit", "batch_no", "202612270001"},
		{"compact_14digit", "batch_ts", "20261228103045"},
		{"compact_yyyymm", "period", "202612"},
		{"compact_yyyymmdd", "code", "20261228"},
		{"calendar_year", "code", "2026"},
		{"liquibase_10digit", "deployment_id", "1234567890"},
		{"dated_filename", "file", "INV-2026122801.pdf"},
		{"fractional_epoch", "score", "1798436000.123"},
		{"minute_bucket_key", "key", "rate:42:29973933"},
		{"comma_num_list", "ids", "1,2,3"},
		{"json_text", "payload", `{"a":1,"b":2}`},
		{"five_word_prose", "description", "the quick brown fox jumps"},
		{"host_field_word", "hostname", "worker"},
		{"timezone_field_word", "timezone", "UTC"},
		{"days_overdue_field", "days_overdue", "3"},
		{"pure_hex_16_word", "label", "abcdefabcdefabcd"},
		{"mixed_case_20_word", "label", "AbcDefGhiJklMnoPqrSt"},
		{"leading_space_num", "user_id", " 42 "},
		{"empty_string", "status", ""},
		{"correlation_header", "x-request-id", "alpha"},
		{"credential_header", "authorization", "alpha"},
		{"dotted_event", "event", "order.created"},
	}
	for _, tc := range mustUnsafe {
		if k, ok := SafeDifferentBucketKey(tc.field, tc.val); ok {
			t.Fatalf("mustUnsafe %s (%q=%q): got ok=true class=%v (want ok=false)",
				tc.name, tc.field, tc.val, k.Class)
		}
	}

	// JSONRPCRootID option rejects plain numbers.
	if k, ok := SafeDifferentBucketKeyWithOptions("id", "42", SafeDifferentKeyOptions{JSONRPCRootID: true}); ok {
		t.Fatalf("JSONRPCRootID=true must reject number, got %+v", k)
	}

	// Canonical numeric equivalence: 1 == 1.0 == 01 == +1 and -0 == 0.
	k1, ok1 := SafeDifferentBucketKey("qty", "1")
	k2, ok2 := SafeDifferentBucketKey("qty", "1.00")
	k3, ok3 := SafeDifferentBucketKey("qty", "+01")
	if !ok1 || !ok2 || !ok3 || k1 != k2 || k1 != k3 {
		t.Fatalf("numeric canonicalization mismatch: %+v %+v %+v", k1, k2, k3)
	}
	kz1, okz1 := SafeDifferentBucketKey("qty", "0")
	kz2, okz2 := SafeDifferentBucketKey("qty", "-0.0")
	if !okz1 || !okz2 || kz1 != kz2 {
		t.Fatalf("zero canonicalization mismatch: %+v %+v", kz1, kz2)
	}
}

func TestSafeDifferentBucketKey_ExhaustiveJudgeInvariantMatrix(t *testing.T) {
	fields := []string{
		"", "id", "user_id", "amount", "status", "email", "iban", "host", "hostname",
		"pid", "client_port", "otp", "nonce", "expires_in", "ttl", "latency_ms",
		"duration_ms", "DurationSeconds", "time", "day", "day_of_week", "month",
		"hour", "minute", "days_overdue", "tz_offset", "timezone", "x-request-id",
		"authorization", "thread", "worker", "batch_no", "code", "label", "title",
	}
	vals := []string{
		"", "0", "-0", "+0", "1", "1.0", "2", "-42", "19.99", "20.00", "1234", "1500001", "1500002",
		"2026", "2027", "202612", "202701", "20261227", "20261228", "1234567890", "202612270001",
		"184467440737095516", "1798436000.123",
		"open", "closed", "cafe", "beef", "active_user", "guest_user", "hello world", "goodbye world",
		"FRIDAY", "SATURDAY", "December", "January", "Daily report for Friday", "Daily report for Saturday",
		"UTC", "GMT", "abcdefabcdefabcd", "fedcbafedcbafedc", "AbcDefGhiJklMnoPqrSt", "ZyXwVuTsRqPoNmLkJiHg",
		"the quick brown fox jumps", "a slow green dog sleeps",
		"alice@example.com", "bob@example.com", "friday@example.com", "saturday@example.com",
		"user1@example.com", "user2@example.com",
		"DE89370400440532013000", "GB29NWBK60161331926819",
		"order-1001", "order-1002", "3f2a9c1b7d4e", "9b1c7d2e4f60", "10.42.0.17", "10.42.0.23",
		"sess:550e8400-e29b-41d4-a716-446655440001", "sess:6ba7b810-9dad-41d1-80b4-00c04fd430c8",
		"550e8400-e29b-41d4-a716-446655440001", "6ba7b810-9dad-41d1-80b4-00c04fd430c8",
		"order.created", "user.created", "1,2,3", "3,2,1", `{"a":1}`, `{"a":2}`, " 42 ", " 99 ",
	}
	for _, field := range fields {
		for i := 0; i < len(vals); i++ {
			for j := i + 1; j < len(vals); j++ {
				assertSafeKeyJudgeInvariant(t, field, vals[i], vals[j], SafeDifferentKeyOptions{})
				assertSafeKeyJudgeInvariant(t, field, vals[i], vals[j], SafeDifferentKeyOptions{CaseInsensitive: true})
			}
		}
	}
}

func TestIsWrappedOrBareStructuredID(t *testing.T) {
	yes := []string{
		"550e8400-e29b-41d4-a716-446655440001",
		"550e8400e29b41d4a716446655440001",
		"sess:550e8400-e29b-41d4-a716-446655440001",
		"/orders/550e8400-e29b-41d4-a716-446655440001",
		"order:550e8400-e29b-41d4-a716-446655440001",
		"idem:550e8400-e29b-41d4-a716-446655440001",
		"{550e8400-e29b-41d4-a716-446655440001}",
		"wrote-550e8400-e29b-41d4-a716-446655440001",
		"item_550e8400-e29b-41d4-a716-446655440001",
		"01ARZ3NDEKTSV4RRFFQ69G5FAV",
		"doc:01ARZ3NDEKTSV4RRFFQ69G5FAV",
		"507f1f77bcf86cd799439011",
		"mongo/507f1f77bcf86cd799439011",
	}
	for _, s := range yes {
		if !IsWrappedOrBareStructuredID(s) {
			t.Fatalf("IsWrappedOrBareStructuredID(%q) = false, want true", s)
		}
	}
	no := []string{
		"",
		"order-1001",
		"alice@example.com",
		"1500001",
		"active_user",
		"10.42.0.17",
	}
	for _, s := range no {
		if IsWrappedOrBareStructuredID(s) {
			t.Fatalf("IsWrappedOrBareStructuredID(%q) = true, want false", s)
		}
	}
}

func TestIsWrappedOrBareStructuredID_100kRandomUUIDsULIDsHexIDs(t *testing.T) {
	rng := rand.New(rand.NewSource(20261229))
	const hexChars = "0123456789abcdef"
	const ulidChars = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

	makeRandUUID := func(withDash bool, forceDateTail bool) string {
		var b [16]byte
		for i := range b {
			b[i] = byte(rng.Intn(256))
		}
		b[6] = (b[6] & 0x0f) | 0x40
		b[8] = (b[8] & 0x3f) | 0x80
		s := fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
			uint32(b[0])<<24|uint32(b[1])<<16|uint32(b[2])<<8|uint32(b[3]),
			uint16(b[4])<<8|uint16(b[5]),
			uint16(b[6])<<8|uint16(b[7]),
			uint16(b[8])<<8|uint16(b[9]),
			uint64(b[10])<<40|uint64(b[11])<<32|uint64(b[12])<<24|uint64(b[13])<<16|uint64(b[14])<<8|uint64(b[15]),
		)
		if forceDateTail {
			s = s[:24] + "20261228" + s[32:]
		}
		if !withDash {
			s = s[0:8] + s[9:13] + s[14:18] + s[19:23] + s[24:36]
		}
		return s
	}

	makeRandULID := func() string {
		var buf [26]byte
		buf[0] = '0'
		buf[1] = '1'
		for i := 2; i < 26; i++ {
			buf[i] = ulidChars[rng.Intn(len(ulidChars))]
		}
		return string(buf[:])
	}

	makeRandHexID := func() string {
		lengths := []int{16, 20, 24, 32}
		n := lengths[rng.Intn(len(lengths))]
		buf := make([]byte, n)
		for i := 0; i < n; i++ {
			buf[i] = hexChars[rng.Intn(16)]
		}
		buf[0], buf[1], buf[2], buf[3], buf[4], buf[5] = 'a', '3', 'f', '7', 'c', '9'
		return string(buf)
	}

	checked := 0
	for i := 0; checked < 100000; i++ {
		var v string
		switch {
		case checked < 40000:
			v = makeRandUUID(true, checked%250 == 0)
		case checked < 60000:
			v = makeRandUUID(false, checked%250 == 0)
		case checked < 80000:
			v = makeRandULID()
			if !IsULID(v) {
				continue
			}
		default:
			v = makeRandHexID()
			if !IsHexID(v) {
				continue
			}
		}
		checked++
		if !IsWrappedOrBareStructuredID(v) {
			t.Fatalf("iter %d: IsWrappedOrBareStructuredID(%q) = false, want true", checked, v)
		}
		if k, ok := SafeDifferentBucketKey("id", v); ok {
			t.Fatalf("iter %d: SafeDifferentBucketKey(id, %q) returned ok=true class=%v (structured ID must never be classified as static safe key)", checked, v, k.Class)
		}
	}
}
