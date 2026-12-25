package dynamicval

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models"
)

// ── Time-bearing ID test builders ──────────────────────────────────────────

func makeTestObjectID(t time.Time, tail16Hex string) string {
	return fmt.Sprintf("%08x%s", uint32(t.UTC().Unix()), tail16Hex)
}

func makeTestUUIDv7(t time.Time, randA uint16, randB uint64) string {
	ms := uint64(t.UTC().UnixMilli())
	var b [16]byte
	b[0] = byte(ms >> 40)
	b[1] = byte(ms >> 32)
	b[2] = byte(ms >> 24)
	b[3] = byte(ms >> 16)
	b[4] = byte(ms >> 8)
	b[5] = byte(ms)
	b[6] = 0x70 | byte((randA>>8)&0x0f)
	b[7] = byte(randA)
	b[8] = 0x80 | byte((randB>>56)&0x3f)
	b[9] = byte(randB >> 48)
	b[10] = byte(randB >> 40)
	b[11] = byte(randB >> 32)
	b[12] = byte(randB >> 24)
	b[13] = byte(randB >> 16)
	b[14] = byte(randB >> 8)
	b[15] = byte(randB)
	h := hex.EncodeToString(b[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func makeTestUUIDv6(t time.Time, clockSeq uint16, node6 [6]byte) string {
	const gregorianToUnixTicks uint64 = 122192928000000000
	ticks := uint64(t.UTC().Unix())*1e7 + uint64(t.UTC().Nanosecond())/100 + gregorianToUnixTicks
	hi := uint32(ticks >> 28)
	mid := uint16((ticks >> 12) & 0xffff)
	lo := uint16(ticks & 0x0fff)
	var b [16]byte
	binary.BigEndian.PutUint32(b[0:4], hi)
	binary.BigEndian.PutUint16(b[4:6], mid)
	binary.BigEndian.PutUint16(b[6:8], 0x6000|lo)
	binary.BigEndian.PutUint16(b[8:10], 0x8000|(clockSeq&0x3fff))
	copy(b[10:16], node6[:])
	h := hex.EncodeToString(b[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func makeTestULID(t time.Time, rand16Crockford string) string {
	const alpha = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	ms := uint64(t.UTC().UnixMilli())
	var out [26]byte
	for i := 9; i >= 0; i-- {
		out[i] = alpha[ms&31]
		ms >>= 5
	}
	copy(out[10:], rand16Crockford[:16])
	return string(out[:])
}

func makeTestKSUID(t time.Time, seed uint64) string {
	const ksuidEpoch int64 = 1400000000
	const alpha = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	var buf [20]byte
	binary.BigEndian.PutUint32(buf[0:4], uint32(t.UTC().Unix()-ksuidEpoch))
	rng := rand.New(rand.NewSource(int64(seed)))
	for i := 4; i < 20; i++ {
		buf[i] = byte(rng.Intn(256))
	}
	var out [27]byte
	tmp := buf
	for i := 26; i >= 0; i-- {
		var rem uint32
		for j := 0; j < len(tmp); j++ {
			cur := (rem << 8) | uint32(tmp[j])
			tmp[j] = byte(cur / 62)
			rem = cur % 62
		}
		out[i] = alpha[rem]
	}
	return string(out[:])
}

// ── All 35 Permanent Review Pairs (Origin Rules + Type Rules) ──────────────

func TestAll35OriginAndTypeReviewPairs(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC)
	ksBase := NewKnownSet()
	ksBase.AddAnswer("prior_answer_id_99887766")
	ksBase.AddAnswer("user_alice_44556677")
	ksBase.AddInbound("inbound_req_77665544")
	ksBase.AddRecorded("rec-mock", "a1b2c3d4e5f60718293a4b5c")
	ksBase.AddRecorded("rec-mock", "iv_a1b2c3d4e5f60718293a4b5c")
	ksBase.AddRecorded("rec-mock", "550e8400-e29b-41d4-a716-446655440000")
	baseOpts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ksBase.FromOutside,
		IsKnownRecordedValue: ksBase.InRecordedSet,
	}

	// Pair 01: Escaped Mongo extended JSON (\"<oid>\") must NOT keep trailing backslash.
	t.Run("pair01_mongo_escaped_oid_and_uuid_known", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddAnswerTokensFromText(`{ SectionSingle msg: {\"_id\":{\"$oid\":\"65a1b2c3d4e5f60718293a4b\"},\"acct\":\"7c9e6679-7425-40de-944b-e07fc1f90ae7\"} }`)
		require.True(t, ks.ContainsAny("65a1b2c3d4e5f60718293a4b"))
		require.True(t, ks.ContainsAny("7c9e6679-7425-40de-944b-e07fc1f90ae7"))
		opts := Options{RecordedAt: recAt, Now: now, IsKnownValue: ks.ContainsSharedOrInbound, IsKnownRecordedValue: ks.ContainsAny}
		_, ok := MatchFieldValue("customer_id", makeTestObjectID(recAt, "bcf86cd799439011"), "65a1b2c3d4e5f60718293a4b", opts)
		require.False(t, ok)
		_, ok = MatchFieldValue("account_id", "550e8400-e29b-41d4-a716-446655440000", "7c9e6679-7425-40de-944b-e07fc1f90ae7", opts)
		require.False(t, ok)
	})

	// Pair 02: Value from open test's inbound request refused on recorded side.
	t.Run("pair02_inbound_request_uuid_refused", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddInboundTokensFromText("GET /accounts/3f2504e0-4f89-41d3-9a0c-0305e82c3301")
		opts := Options{RecordedAt: recAt, Now: now, FieldName: "account", IsKnownValue: ks.ContainsSharedOrInbound, IsKnownRecordedValue: ks.ContainsAny}
		_, ok := MatchValue("3f2504e0-4f89-41d3-9a0c-0305e82c3301", "9b2d7c14-5e0a-4f3b-8c61-d27a90e4b5f8", opts)
		require.False(t, ok)
	})

	// Pair 03: Value past 64 KiB (at byte 80,000 of 100 KB body) AND dashed-vs-dashless UUID found.
	t.Run("pair03_past_64KiB_and_dashed_vs_dashless_uuid", func(t *testing.T) {
		ks := NewKnownSet()
		body := strings.Repeat("x", 80000) + ` "7c9e6679-7425-40de-944b-e07fc1f90ae7" ` + strings.Repeat("y", 20000)
		ks.AddAnswerTokensFromText(body)
		require.True(t, ks.ContainsAny("7c9e6679-7425-40de-944b-e07fc1f90ae7"))
		require.True(t, ks.ContainsAny("7c9e6679742540de944be07fc1f90ae7"))
		opts := Options{RecordedAt: recAt, Now: now, IsKnownValue: ks.ContainsSharedOrInbound, IsKnownRecordedValue: ks.ContainsAny}
		_, ok := MatchFieldValue("customer_id", "f47ac10b-58cc-4372-a567-0e02b2c3d479", "7c9e6679-7425-40de-944b-e07fc1f90ae7", opts)
		require.False(t, ok)
		_, ok = MatchFieldValue("customer_id", "f47ac10b58cc4372a5670e02b2c3d479", "7c9e6679742540de944be07fc1f90ae7", opts)
		require.False(t, ok)
	})

	// Pair 04: Two tenants' API keys recorded in same set cannot be swapped.
	t.Run("pair04_cross_tenant_api_key_swap_refused", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddOutgoingRequest("sk_9f2K7pQxV3nB6mL1")
		ks.AddOutgoingRequest("sk_4tR8mWzL0cY5hJ2d")
		opts := Options{RecordedAt: recAt, Now: now, IsKnownValue: ks.ContainsSharedOrInbound, IsKnownRecordedValue: ks.ContainsAny}
		_, ok := MatchHeader("X-Api-Key", "sk_9f2K7pQxV3nB6mL1", "sk_4tR8mWzL0cY5hJ2d", opts)
		require.False(t, ok)
	})

	// Pair 05–07: German, Belgian, and UAE IBANs refused in every field (even trace_id),
	// and bare 16..32 hex refused in unnamed/generic fields.
	t.Run("pair05_07_ibans_and_bare_hex_refused", func(t *testing.T) {
		ibans := [][2]string{
			{"DE89370400440532013000", "DE75512108001245126199"},
			{"BE68539007547034", "BE71096123456769"},
			{"AE070331234567890123456", "AE460090000000123456789"},
		}
		for _, pair := range ibans {
			for _, field := range []string{"", "iban", "customer_id", "trace_id"} {
				_, ok := MatchFieldValue(field, pair[0], pair[1], baseOpts)
				require.False(t, ok, "IBAN %s vs %s must be refused in field %q", pair[0], pair[1], field)
			}
		}
		// Bare 16-32 hex in unnamed or business field is exact.
		_, ok := MatchValue("00f067aa0ba902b7", "99a1bb22cc33dd44", baseOpts)
		require.False(t, ok)
		_, ok = MatchFieldValue("customer_id", "4bf92f3577b34da6a3ce929d0e0e4736", "9a8b7c6d5e4f3021a9b8c7d6e5f40123", baseOpts)
		require.False(t, ok)
	})

	// Pair 08–10: Bare MD5, dashless UUID v3/v5, and 16-hex build tag refused.
	t.Run("pair08_10_md5_dashless_v3v5_and_build_tag_refused", func(t *testing.T) {
		// Bare MD5 in "md5" field AND unnamed field.
		_, ok := MatchFieldValue("md5", "5d41402abc4b2a76b9719d911017c592", "7d793037a0760186574b0282f2f435e7", baseOpts)
		require.False(t, ok)
		_, ok = MatchValue("5d41402abc4b2a76b9719d911017c592", "7d793037a0760186574b0282f2f435e7", baseOpts)
		require.False(t, ok)
		for _, field := range []string{"hash", "checksum", "digest", "fingerprint", "etag", "commit", "sha256"} {
			_, ok = MatchFieldValue(field, "5d41402abc4b2a76b9719d911017c592", "7d793037a0760186574b0282f2f435e7", Options{RecordedAt: recAt, Now: now, ObservedChanging: true})
			require.False(t, ok, "digest field %q must refuse hex", field)
		}
		// Dashless UUID v5 (and v3) refused EVERYWHERE, even in trace_id/token.
		for _, field := range []string{"", "id", "trace_id", "token"} {
			_, ok = MatchFieldValue(field, "c0ef600ce730593da90df87c85d74403", "42e62c2b917a5703a63a4636dfee9728", baseOpts)
			require.False(t, ok, "dashless UUID v5 must be refused in field %q", field)
			_, ok = MatchFieldValue(field, "a6edc9062f9f3fb2a373efac406f0ef2", "b7f2d1183a0e3cd19482fabc517e1fa3", baseOpts)
			require.False(t, ok, "dashless UUID v3 must be refused in field %q", field)
		}
		// 16-char build tag refused in unnamed/image field.
		_, ok = MatchFieldValue("image", "myapp:5f2b8c9d1e3a4b6c", "myapp:8a1c4e7f2b9d0e3a", baseOpts)
		require.False(t, ok)
		_, ok = MatchValue("myapp:5f2b8c9d1e3a4b6c", "myapp:8a1c4e7f2b9d0e3a", baseOpts)
		require.False(t, ok)
	})

	// Pair 11–12: Base64 of JSON with another user/role or last_id refused;
	// Base64 of readable text refused; Base64 of JSON with only volatile claims passes.
	t.Run("pair11_12_base64_json_and_text_refused", func(t *testing.T) {
		aliceJSON := base64.StdEncoding.EncodeToString([]byte(`{"user":"alice@bank.example","role":"viewer","tenant":"acme-retail"}`))
		bobJSON := base64.StdEncoding.EncodeToString([]byte(`{"user":"bob@bank.example","role":"admin","tenant":"globex-ops"}`))
		for _, field := range []string{"token", "state", "page_token"} {
			_, ok := MatchFieldValue(field, aliceJSON, bobJSON, baseOpts)
			require.False(t, ok, "Base64 JSON with different user/role must be refused in %q", field)
		}
		page1 := base64.StdEncoding.EncodeToString([]byte(`{"last_id":5012,"sort":"created_at"}`))
		page2 := base64.StdEncoding.EncodeToString([]byte(`{"last_id":9988,"sort":"created_at"}`))
		_, ok := MatchFieldValue("token", page1, page2, baseOpts)
		require.False(t, ok)
		_, ok = MatchFieldValue("page_token", page1, page2, baseOpts)
		require.False(t, ok)
		// Base64 of readable plain text refused.
		txt1 := base64.StdEncoding.EncodeToString([]byte("tenant=acme;user=alice;role=viewer"))
		txt2 := base64.StdEncoding.EncodeToString([]byte("tenant=globex;user=bob;role=admin"))
		_, ok = MatchFieldValue("token", txt1, txt2, baseOpts)
		require.False(t, ok)
		// Base64 of JSON where identity matches and only volatile claim changes -> accepted.
		same1 := base64.StdEncoding.EncodeToString([]byte(`{"user":"alice@bank.example","role":"viewer","iat":1798020000,"nonce":"n1"}`))
		same2 := base64.StdEncoding.EncodeToString([]byte(`{"user":"alice@bank.example","role":"viewer","iat":1798077600,"nonce":"n2"}`))
		k, ok := MatchFieldValue("token", same1, same2, baseOpts)
		require.True(t, ok)
		require.Equal(t, KindBase64Token, k)
	})

	// Pair 13–15: Digest, SharedKey, OAuth 1.0, Signature, and unknown parameterized schemes.
	t.Run("pair13_15_auth_schemes_identity_locked", func(t *testing.T) {
		// Digest different user/uri -> refused; same user/realm/uri rotating nonce/response -> pass.
		_, ok := MatchHeader("Authorization",
			`Digest username="alice", realm="bank", nonce="a1b2c3d4e5f60718", uri="/accounts", response="9f86d081884c7d659a2feaa0c55ad015"`,
			`Digest username="bob", realm="bank", nonce="9e8d7c6b5a4f3210", uri="/transfer", response="2c26b46b68ffc68ff99b453c1d304134"`, baseOpts)
		require.False(t, ok)
		k, ok := MatchHeader("Authorization",
			`Digest username="alice", realm="bank", nonce="a1b2c3d4e5f60718", uri="/accounts", response="9f86d081884c7d659a2feaa0c55ad015"`,
			`Digest username="alice", realm="bank", nonce="9e8d7c6b5a4f3210", uri="/accounts", response="2c26b46b68ffc68ff99b453c1d304134"`, baseOpts)
		require.True(t, ok)
		require.Equal(t, KindCredentialHeader, k)

		// SharedKey different account -> refused; same account rotating sig -> pass.
		_, ok = MatchHeader("Authorization", "SharedKey accountA:9kP2xR7vN4qT8wB1cF5hJQ==", "SharedKey accountB:8nQ3yS6wM5rU9xC2dG6jKA==", baseOpts)
		require.False(t, ok)
		k, ok = MatchHeader("Authorization", "SharedKey accountA:9kP2xR7vN4qT8wB1cF5hJQ==", "SharedKey accountA:8nQ3yS6wM5rU9xC2dG6jKA==", baseOpts)
		require.True(t, ok)
		require.Equal(t, KindCredentialHeader, k)

		// OAuth 1.0 different consumer key -> refused; same consumer/token rotating nonce/ts/sig -> pass.
		_, ok = MatchHeader("Authorization",
			`OAuth oauth_consumer_key="appA", oauth_nonce="9kP2xR7vN4qT8wB1", oauth_timestamp="1798020000", oauth_signature="9kP2xR7vN4qT8wB1cF5hJ3zQ2wE%3D"`,
			`OAuth oauth_consumer_key="appB", oauth_nonce="8nQ3yS6wM5rU9xC2", oauth_timestamp="1798077600", oauth_signature="8nQ3yS6wM5rU9xC2dG6jK4aR3xF%3D"`, baseOpts)
		require.False(t, ok)
		k, ok = MatchHeader("Authorization",
			`OAuth oauth_consumer_key="appA", oauth_nonce="9kP2xR7vN4qT8wB1", oauth_timestamp="1798020000", oauth_signature="9kP2xR7vN4qT8wB1cF5hJ3zQ2wE%3D"`,
			`OAuth oauth_consumer_key="appA", oauth_nonce="8nQ3yS6wM5rU9xC2", oauth_timestamp="1798077600", oauth_signature="8nQ3yS6wM5rU9xC2dG6jK4aR3xF%3D"`, baseOpts)
		require.True(t, ok)
		require.Equal(t, KindCredentialHeader, k)

		// HTTP Signature different keyId -> refused; same keyId rotating signature -> pass.
		_, ok = MatchHeader("Authorization",
			`Signature keyId="key-1", algorithm="rsa-sha256", headers="(request-target) host date", signature="9kP2xR7vN4qT8wB1cF5hJ3zQ2wE4rT6y="`,
			`Signature keyId="key-2", algorithm="rsa-sha256", headers="(request-target) host date", signature="8nQ3yS6wM5rU9xC2dG6jK4aR3xF5sU7z="`, baseOpts)
		require.False(t, ok)
		k, ok = MatchHeader("Authorization",
			`Signature keyId="key-1", algorithm="rsa-sha256", headers="(request-target) host date", signature="9kP2xR7vN4qT8wB1cF5hJ3zQ2wE4rT6y="`,
			`Signature keyId="key-1", algorithm="rsa-sha256", headers="(request-target) host date", signature="8nQ3yS6wM5rU9xC2dG6jK4aR3xF5sU7z="`, baseOpts)
		require.True(t, ok)
		require.Equal(t, KindCredentialHeader, k)

		// Unknown parameterized scheme -> refused.
		_, ok = MatchHeader("Authorization", `CustomScheme user="alice", sig="aaa"`, `CustomScheme user="bob", sig="bbb"`, baseOpts)
		require.False(t, ok)
	})

	// Pair 16–17: Plain words in cookies (state=CA vs NY) and credential headers (viewer vs admin) refused.
	t.Run("pair16_17_plain_words_in_cookie_and_cred_headers_refused", func(t *testing.T) {
		_, ok := MatchHeader("Cookie", "state=CA", "state=NY", baseOpts)
		require.False(t, ok)
		_, ok = MatchHeader("X-Auth-Token", "viewer", "admin", baseOpts)
		require.False(t, ok)
		_, ok = MatchHeader("Authorization", "Bearer viewer", "Bearer admin", baseOpts)
		require.False(t, ok)
		// Random token in Cookie state passes.
		k, ok := MatchHeader("Cookie", "state=kX9fQ2LmB7tRw3Zp", "state=dBjftJeZ4CVPmB92", baseOpts)
		require.True(t, ok)
		require.Equal(t, KindCredentialHeader, k)
	})

	// Pair 18: Two orders in one set do NOT make order_id changing.
	t.Run("pair18_order_id_snowflake_refused_without_same_call_observation", func(t *testing.T) {
		_, ok := MatchFieldValue("order_id", "1871234567890123456", "1869990000111122233", baseOpts)
		require.False(t, ok)
	})

	// Pair 19: Old entity ObjectIDs (2012 vs 2024) refused when RecordedAt/Now are in 2026;
	// fresh ObjectIDs/ULIDs/UUIDv7 minted near RecordedAt/Now pass; UUID v4 unaffected.
	t.Run("pair19_old_entity_objectids_refused_fresh_pass", func(t *testing.T) {
		_, ok := MatchFieldValue("tenant_id", "507f1f77bcf86cd799439011", "65a1b2c3d4e5f60718293a4b", baseOpts)
		require.False(t, ok, "2012 vs 2024 ObjectIDs must be refused for a 2026 recording")
		k, ok := MatchFieldValue("tenant_id", makeTestObjectID(recAt, "bcf86cd799439011"), makeTestObjectID(now, "d4e5f60718293a4b"), baseOpts)
		require.True(t, ok)
		require.Equal(t, KindObjectID, k)
		// Random UUID v4 has no embedded timestamp -> unaffected.
		k, ok = MatchFieldValue("request_id", "550e8400-e29b-41d4-a716-446655440000", "661f9511-f3ac-42e5-b827-557766551111", baseOpts)
		require.True(t, ok)
		require.Equal(t, KindUUID, k)
	})

	// Pair 20–21: order.state business text & stored payment_token/card_token/device_token/customer_token refused.
	t.Run("pair20_21_order_state_and_stored_payment_tokens_refused", func(t *testing.T) {
		_, ok := MatchFieldValue("order.state", "awaiting_payment_step2", "refund_blocked_by_risk1", baseOpts)
		require.False(t, ok)
		_, ok = MatchFieldValue("state", "awaiting_payment_step2", "refund_blocked_by_risk1", baseOpts)
		require.False(t, ok)
		for _, f := range []string{"payment_token", "card_token", "device_token", "customer_token", "stripe.payment_token"} {
			_, ok = MatchFieldValue(f, "tok_1N3T00LkdIwHu7ixt44h1F8k", "tok_1PqR8xLkdIwHu7ixZ9aB2cD4", baseOpts)
			require.False(t, ok, "stored entity token field %q must be refused", f)
		}
		// OAuth state with genuine random token passes.
		k, ok := MatchFieldValue("oauth.state", "K9mP2xR7vN4qT8wB1cF5hJ3z", "L8nQ3yS6wM5rU9xC2dG6jK4a", baseOpts)
		require.True(t, ok)
		require.NotEqual(t, KindNone, k)
	})

	// Pair 22: Booking date 1 day wrong refused when inbound request carried it.
	t.Run("pair22_inbound_booking_date_refused", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddInboundTokensFromText(`{"booking":"2027-01-10T14:00:00Z"}`)
		opts := Options{
			RecordedAt:           time.Date(2026, 12, 23, 2, 0, 0, 0, time.UTC),
			Now:                  time.Date(2026, 12, 24, 2, 0, 5, 0, time.UTC),
			IsKnownValue:         ks.ContainsSharedOrInbound,
			IsKnownRecordedValue: ks.ContainsAny,
		}
		_, ok := MatchFieldValue("booking", "2027-01-10T14:00:00Z", "2027-01-11T14:00:00Z", opts)
		require.False(t, ok)
	})

	// Pair 23: App-minted ID sent in two outgoing calls is NOT refused on recorded side.
	t.Run("pair23_app_minted_id_sent_in_two_outgoing_calls_passes", func(t *testing.T) {
		ks := NewKnownSet()
		// Both POST /orders and POST /payments sent this app-minted order_id, never in an answer or inbound request.
		ks.AddOutgoingRequestTokensFromText(`POST /orders {"order_id":"7c9e6679-7425-40de-944b-e07fc1f90ae7"}`)
		ks.AddOutgoingRequestTokensFromText(`POST /payments {"order_id":"7c9e6679-7425-40de-944b-e07fc1f90ae7"}`)
		opts := Options{
			RecordedAt:           recAt,
			Now:                  now,
			IsKnownValue:         ks.ContainsSharedOrInbound,
			IsKnownRecordedValue: ks.ContainsAny,
		}
		// Freshly minted live UUID passes!
		k, ok := MatchFieldValue("order_id", "7c9e6679-7425-40de-944b-e07fc1f90ae7", "3f2504e0-4f89-41d3-9a0c-0305e82c3301", opts)
		require.True(t, ok)
		require.Equal(t, KindUUID, k)
		// Swapping another recorded outgoing UUID on the live side is STILL refused!
		ks.AddOutgoingRequest("9b2d7c14-5e0a-4f3b-8c61-d27a90e4b5f8")
		_, ok = MatchFieldValue("order_id", "7c9e6679-7425-40de-944b-e07fc1f90ae7", "9b2d7c14-5e0a-4f3b-8c61-d27a90e4b5f8", opts)
		require.False(t, ok)
	})

	// Pair 24: Credential rotation from answers of the same token call passes.
	t.Run("pair24_credential_rotation_same_token_call_passes", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddAnswer("tok_A1b2C3d4E5f6G7h8I9j0")
		ks.AddAnswer("tok_Z9y8X7w6V5u4T3s2R1q0")
		opts := Options{
			RecordedAt:           recAt,
			Now:                  now,
			IsKnownValue:         ks.ContainsSharedOrInbound,
			IsKnownRecordedValue: ks.ContainsAny,
			IsCredentialRotation: func(r, l string) bool {
				return r == "tok_Z9y8X7w6V5u4T3s2R1q0" && l == "tok_A1b2C3d4E5f6G7h8I9j0"
			},
		}
		k, ok := MatchHeader("Authorization", "Bearer tok_Z9y8X7w6V5u4T3s2R1q0", "Bearer tok_A1b2C3d4E5f6G7h8I9j0", opts)
		require.True(t, ok)
		require.Equal(t, KindCredentialHeader, k)
		// Without IsCredentialRotation (e.g. different tenant), still refused!
		optsNoRot := opts
		optsNoRot.IsCredentialRotation = nil
		_, ok = MatchHeader("Authorization", "Bearer tok_Z9y8X7w6V5u4T3s2R1q0", "Bearer tok_A1b2C3d4E5f6G7h8I9j0", optsNoRot)
		require.False(t, ok)
	})

	// Pair 25–27: Base64URL RFC 7636 example, 40/64-hex in token/signature fields,
	// 8-hex x-request-id, and <epoch_ms>-<random> x-request-id.
	t.Run("pair25_27_base64url_hex_tokens_and_request_ids", func(t *testing.T) {
		for _, field := range []string{"nonce", "Idempotency-Key", "X-CSRF-Token"} {
			k, ok := MatchFieldValue(field, "kX9-fQ2_LmB7tRw3ZpNc8VdYhJ4sGuEaKqT6-MxWo5i", "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk", baseOpts)
			require.True(t, ok, "RFC 7636 Base64URL must pass in %q", field)
			require.NotEqual(t, KindNone, k)
		}
		// 40-hex & 64-hex random tokens in named token/nonce/signature/hmac fields pass.
		for _, field := range []string{"token", "nonce", "signature", "hmac", "idempotency_key"} {
			k, ok := MatchFieldValue(field, "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08", "2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae", baseOpts)
			require.True(t, ok, "64-hex token must pass in %q", field)
			require.Equal(t, KindHexID, k)
		}
		// 8-hex x-request-id (uuid[:8]) passes.
		k, ok := MatchHeader("x-request-id", "a1b2c3d4", "3f3a9f33", baseOpts)
		require.True(t, ok)
		require.Equal(t, KindCorrelationHeader, k)
		// <epoch_ms>-<random> 5 minutes later passes.
		fiveMinOpts := Options{RecordedAt: time.UnixMilli(1798020000123).UTC(), Now: time.UnixMilli(1798020300456).UTC()}
		k, ok = MatchHeader("x-request-id", "1798020000123-k3j5h2g9x1q", "1798020300456-p8w2m6n4z7r", fiveMinOpts)
		require.True(t, ok)
		require.NotEqual(t, KindNone, k)
	})

	// Pair 28: Presigned URLs (AWS SigV4, GCS V4 512-hex, Azure SAS).
	t.Run("pair28_presigned_urls_aws_gcs_azure", func(t *testing.T) {
		awsRec := "https://bucket.s3.us-east-1.amazonaws.com/key.pdf?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20261223%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20261223T100000Z&X-Amz-Expires=3600&X-Amz-SignedHeaders=host&X-Amz-Signature=9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"
		awsLive := "https://bucket.s3.us-east-1.amazonaws.com/key.pdf?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20261224%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20261224T020000Z&X-Amz-Expires=3600&X-Amz-SignedHeaders=host&X-Amz-Signature=2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae"
		k, ok := MatchValue(awsRec, awsLive, baseOpts)
		require.True(t, ok)
		require.Equal(t, KindCredentialHeader, k)
		// Standalone query params also pass.
		_, ok = MatchFieldValue("X-Amz-Signature", "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08", "2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae", baseOpts)
		require.True(t, ok)
		_, ok = MatchFieldValue("X-Amz-Credential", "AKIAIOSFODNN7EXAMPLE/20261223/us-east-1/s3/aws4_request", "AKIAIOSFODNN7EXAMPLE/20261224/us-east-1/s3/aws4_request", baseOpts)
		require.True(t, ok)
		// Wrong region or service in SigV4 URL -> refused!
		awsBadRegion := strings.Replace(awsLive, "us-east-1%2Fs3", "eu-west-1%2Fs3", 1)
		_, ok = MatchValue(awsRec, awsBadRegion, baseOpts)
		require.False(t, ok)

		// GCS V4 with 512-hex X-Goog-Signature.
		gcsSig1 := strings.Repeat("9f86d081884c7d65", 32)
		gcsSig2 := strings.Repeat("2c26b46b68ffc68f", 32)
		gcsRec := "https://storage.googleapis.com/my-bucket/obj?X-Goog-Algorithm=GOOG4-RSA-SHA256&X-Goog-Credential=svc%40proj.iam.gserviceaccount.com%2F20261223%2Fauto%2Fstorage%2Fgoog4_request&X-Goog-Date=20261223T100000Z&X-Goog-Expires=900&X-Goog-SignedHeaders=host&X-Goog-Signature=" + gcsSig1
		gcsLive := "https://storage.googleapis.com/my-bucket/obj?X-Goog-Algorithm=GOOG4-RSA-SHA256&X-Goog-Credential=svc%40proj.iam.gserviceaccount.com%2F20261224%2Fauto%2Fstorage%2Fgoog4_request&X-Goog-Date=20261224T020000Z&X-Goog-Expires=900&X-Goog-SignedHeaders=host&X-Goog-Signature=" + gcsSig2
		k, ok = MatchValue(gcsRec, gcsLive, baseOpts)
		require.True(t, ok)
		require.Equal(t, KindCredentialHeader, k)

		// Azure SAS presigned URL: st/se/sig rotate; permission (sp) change refused.
		azRec := "https://acct.blob.core.windows.net/c/blob?sv=2022-11-02&sp=r&sr=b&st=2026-12-23T10:00:00Z&se=2026-12-23T11:00:00Z&sig=9kP2xR7vN4qT8wB1cF5hJ3zQ2wE4rT6yU8iO0pA1sD0%3D"
		azLive := "https://acct.blob.core.windows.net/c/blob?sv=2022-11-02&sp=r&sr=b&st=2026-12-24T02:00:00Z&se=2026-12-24T03:00:00Z&sig=8nQ3yS6wM5rU9xC2dG6jK4aR3xF5sU7zV9jP1qB2tE0%3D"
		k, ok = MatchValue(azRec, azLive, baseOpts)
		require.True(t, ok)
		require.Equal(t, KindCredentialHeader, k)
		azPermEscalated := strings.Replace(azLive, "sp=r", "sp=rw", 1)
		_, ok = MatchValue(azRec, azPermEscalated, baseOpts)
		require.False(t, ok)
	})

	// Pair 29: Clock 2-second dead zone for rounded epoch seconds (+0.3s vs -0.2s passes, -4s vs +4s refused).
	t.Run("pair29_clock_2s_dead_zone", func(t *testing.T) {
		rAt := time.Unix(1798020005, 700*int64(time.Millisecond)).UTC()
		lAt := time.Unix(1798077605, 200*int64(time.Millisecond)).UTC()
		require.True(t, MatchTimestamp("1798020006", "1798077605", Options{RecordedAt: rAt, Now: lAt}))
		// -4s vs +4s still refused.
		require.False(t, MatchTimestamp("2026-12-23T09:59:56Z", "2026-12-24T02:00:04Z", baseOpts))
	})

	// Pair 30: Usual 'now' texts (SQL+UTC, Ruby local, Java Date.toString, yyyyMMddHHmmss, no-seconds ISO, fractional ms, compact/DMY dates).
	t.Run("pair30_usual_now_texts", func(t *testing.T) {
		pairs := [][2]string{
			{"2026-12-23 10:00:00 UTC", "2026-12-24 02:00:00 UTC"},
			{"2026-12-23 15:30:00 +0530", "2026-12-24 07:30:00 +0530"},
			{"Wed Dec 23 10:00:00 UTC 2026", "Thu Dec 24 02:00:00 UTC 2026"},
			{"Wed Dec 23 10:00:00 2026", "Thu Dec 24 02:00:00 2026"},
			{"Wed Dec 23 15:30:00 +0530 2026", "Thu Dec 24 07:30:00 +0530 2026"},
			{"20261223100000", "20261224020000"},
			{"20261223100000.123", "20261224020000.456"},
			{"2026-12-23T10:00Z", "2026-12-24T02:00Z"},
			{"1798020000123.456", "1798077600654.321"},
			{"20261223", "20261224"},
			{"23/12/2026", "24/12/2026"},
		}
		for _, p := range pairs {
			require.True(t, MatchTimestamp(p[0], p[1], baseOpts), "expected %q vs %q to match", p[0], p[1])
		}
	})

	// Pair 31: App's moved/frozen clock AND IST app running under UTC agent pod.
	t.Run("pair31_app_moved_clock_and_ist_on_utc_pod", func(t *testing.T) {
		movedRecAt := time.Date(2026, 12, 23, 10, 0, 5, 125e6, time.UTC)
		movedAppNow := time.Date(2026, 12, 23, 10, 0, 5, 460e6, time.UTC)
		require.True(t, MatchTimestamp("2026-12-23T10:00:05.123Z", "2026-12-23T10:00:05.456Z", Options{RecordedAt: movedRecAt, Now: movedAppNow}))

		// IST app (+05:30) running on UTC pod at 20:00Z (01:30 IST next day).
		istOpts := Options{
			RecordedAt: time.Date(2026, 12, 23, 20, 0, 0, 0, time.UTC),
			Now:        time.Date(2026, 12, 25, 20, 0, 0, 0, time.UTC),
		}
		require.True(t, MatchTimestamp("2026-12-24", "2026-12-26", istOpts))
		// Off-by-one-day bug still refused.
		require.False(t, MatchTimestamp("2026-12-24", "2026-12-25", istOpts))
	})

	// Pair 32: Entra ID (uti, aio, rh), Keycloak (session_state), Cognito (origin_jti, event_id) JWTs.
	t.Run("pair32_entra_keycloak_cognito_jwts", func(t *testing.T) {
		entra1 := makeTestJWT(t, map[string]any{"sub": "svc", "iss": "https://sts.windows.net/t/", "oid": "o1", "tid": "t1", "iat": 1798020000, "exp": 1798023600, "uti": "aB3dE6fG9hJ2kL5mN8pQAA", "aio": "k2BgYFh1", "rh": "0.AV0A1"}, 64)
		entra2 := makeTestJWT(t, map[string]any{"sub": "svc", "iss": "https://sts.windows.net/t/", "oid": "o1", "tid": "t1", "iat": 1798077600, "exp": 1798081200, "uti": "zY9xW8vU7tS6rQ5pO4nMBB", "aio": "m9ChZGi2", "rh": "0.AV0A2"}, 64)
		_, ok := MatchHeader("Authorization", "Bearer "+entra1, "Bearer "+entra2, baseOpts)
		require.True(t, ok)

		kc1 := makeTestJWT(t, map[string]any{"sub": "u1", "iss": "https://kc.local/realms/r", "iat": 1000, "session_state": "s-111"}, 64)
		kc2 := makeTestJWT(t, map[string]any{"sub": "u1", "iss": "https://kc.local/realms/r", "iat": 2000, "session_state": "s-222"}, 64)
		_, ok = MatchHeader("Authorization", "Bearer "+kc1, "Bearer "+kc2, baseOpts)
		require.True(t, ok)

		cog1 := makeTestJWT(t, map[string]any{"sub": "u1", "iss": "https://cognito-idp.us-east-1.amazonaws.com/pool", "iat": 1000, "origin_jti": "oj1", "event_id": "ev1"}, 64)
		cog2 := makeTestJWT(t, map[string]any{"sub": "u1", "iss": "https://cognito-idp.us-east-1.amazonaws.com/pool", "iat": 2000, "origin_jti": "oj2", "event_id": "ev2"}, 64)
		_, ok = MatchHeader("Authorization", "Bearer "+cog1, "Bearer "+cog2, baseOpts)
		require.True(t, ok)
	})

	// Pair 33: Epoch expiry on 30s replay passes on time field; zero RecordedAt gives explicit reason.
	t.Run("pair33_epoch_expiry_within_1min_and_zero_recorded_at_reason", func(t *testing.T) {
		shortOpts := Options{RecordedAt: time.Unix(1798020000, 0).UTC(), Now: time.Unix(1798020030, 0).UTC(), FieldName: "expires"}
		require.True(t, MatchTimestamp("1798023600", "1798023630", shortOpts))
		// Unnamed field on 30s replay still blocks distant 10-digit numeric IDs.
		shortUnnamed := Options{RecordedAt: time.Unix(1798020000, 0).UTC(), Now: time.Unix(1798020030, 0).UTC()}
		require.False(t, MatchTimestamp("1798023600", "1798023630", shortUnnamed))

		// zero RecordedAt on timestamp pair returns exact diagnostic.
		_, ok, reason := MatchValueWithReason("Wed, 23 Dec 2026 10:00:00 GMT", "Thu, 24 Dec 2026 02:00:00 GMT", Options{FieldName: "Date"})
		require.False(t, ok)
		require.Equal(t, "this recording has no time, record it again", reason)
	})

	// Pair 34: UUID v6 on same host AND Hibernate 32-hex pass.
	t.Run("pair34_uuid_v6_and_hibernate_32hex", func(t *testing.T) {
		// UUID v6 pair with identical 12-hex node (0242ac120002).
		k, ok := MatchValue("1f0e1a2b-3c4d-6e5f-9a3b-0242ac120002", "1f0e2b3c-5d6e-6f70-b1c4-0242ac120002", Options{})
		require.True(t, ok)
		require.Equal(t, KindUUID, k)
		// Same-host UUID v6 with embedded timestamps matching RecordedAt/Now.
		node := [6]byte{0x02, 0x42, 0xac, 0x12, 0x00, 0x02}
		v6Rec := makeTestUUIDv6(recAt, 0x1a2b, node)
		v6Live := makeTestUUIDv6(now, 0x2b3c, node)
		k, ok = MatchValue(v6Rec, v6Live, baseOpts)
		require.True(t, ok)
		require.Equal(t, KindUUID, k)
		// Hibernate uuid.hex sharing 17 of 32 chars passes in ID field.
		k, ok = MatchFieldValue("request_id", "402881e59a3c2b1f019b4a2c1d3e0000", "402881e59a3c2f07019b4a300a9c0000", baseOpts)
		require.True(t, ok)
		require.Equal(t, KindHexID, k)
	})

	// Pair 35: 16 MiB O(1) zero-copy guard, 292-year int64 overflow refusal, both values in refusal text.
	t.Run("pair35_16MiB_guard_292yr_overflow_and_refusal_values", func(t *testing.T) {
		// >292 years apart must NEVER overflow int64 absDuration!
		require.False(t, MatchTimestamp("0001-01-01T05:30:00Z", "1600-02-03T04:05:06Z", baseOpts))
		require.True(t, exceedsDuration(time.Duration(math.MinInt64), MaxRelativeTimeOffset))

		// MatchValueWithReason includes field AND both recorded & live values.
		_, ok, reason := MatchValueWithReason("order-v1", "order-v2", Options{FieldName: "order_code"})
		require.False(t, ok)
		require.Contains(t, reason, "order_code")
		require.Contains(t, reason, "order-v1")
		require.Contains(t, reason, "order-v2")

		// 16 MiB field pair rejected immediately with < 16 KiB allocated (NOT 930 MiB!).
		bigA := "A" + strings.Repeat("x", 16<<20)
		bigB := "B" + strings.Repeat("y", 16<<20)
		ks := NewKnownSet()
		ks.AddInbound("something")
		bigOpts := Options{RecordedAt: recAt, Now: now, FieldName: "payload", IsKnownValue: ks.ContainsSharedOrInbound, IsKnownRecordedValue: ks.ContainsAny}
		runtime.GC()
		var m0, m1 runtime.MemStats
		runtime.ReadMemStats(&m0)
		start := time.Now()
		_, ok, _ = MatchValueWithReason(bigA, bigB, bigOpts)
		dur := time.Since(start)
		runtime.ReadMemStats(&m1)
		require.False(t, ok)
		require.Less(t, dur, 20*time.Millisecond)
		require.Less(t, m1.TotalAlloc-m0.TotalAlloc, uint64(64*1024), "16 MiB refusal must not copy payload")
	})

	// Concurrent KnownSet Add* + Contains* under -race.
	t.Run("knownset_concurrent_race_safe", func(t *testing.T) {
		ks := NewKnownSet()
		var wg sync.WaitGroup
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for i := 0; i < 200; i++ {
					v := fmt.Sprintf("550e8400-e29b-41d4-a716-%06x%06x", id, i)
					ks.AddInbound(v)
					ks.AddAnswer(v)
					ks.AddOutgoingRequest(v)
					_ = ks.ContainsAny(v)
					_ = ks.ContainsSharedOrInbound(v)
					_ = ks.Len()
				}
			}(g)
		}
		wg.Wait()
	})
}

// ── models.FlakyHeaders Alignment Test ────────────────────────────────

func TestFlakyHeadersAlignment(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC)
	opts := Options{RecordedAt: recAt, Now: now}

	// Every header in models.FlakyHeaders / ProvenOnlyFlakyHeaders that is
	// intentionally NOT matched dynamically by MatchHeader is named here with
	// its reason so nothing can drift silently.
	intentionallyExcluded := map[string]string{
		"x-amz-content-sha256":          "payload hash — must be exact or verified against body hash",
		"x-ms-content-sha256":           "payload hash — must be exact or verified against body hash",
		"x-goog-request-params":         "routing parameters carrying resource/entity IDs — must be exact",
		"x-amz-signedheaders":           "signing config header list — exact",
		"x-amz-expires":                 "presigned expiry duration config — exact",
		"x-amz-user-agent":              "SDK version metadata — handled by presence-excused noise",
		"x-goog-api-client":             "SDK version metadata — handled by presence-excused noise",
		"x-ms-return-client-request-id": "boolean echo control flag — exact",
		"x-b3-sampled":                  "1-bit sampling flag — not a per-run random ID",
		"x-b3-flags":                    "1-bit debug flag — not a per-run random ID",
		"x-datadog-sampling-priority":   "small integer sampling flag — not a per-run random ID",
		"x-datadog-origin":              "origin service label — not a per-run random ID",
	}

	allFlaky := append(append([]string(nil), models.FlakyHeaders...), models.ProvenOnlyFlakyHeaders...)
	for _, h := range allFlaky {
		low := strings.ToLower(strings.TrimSpace(h))
		if reason, excluded := intentionallyExcluded[low]; excluded {
			require.NotEmpty(t, reason)
			require.False(t, dateHeaders[low] || correlationHeaders[low] || credentialHeaders[low],
				"excluded header %q should not be in MatchHeader allowlists", low)
			continue
		}
		covered := dateHeaders[low] || correlationHeaders[low] || credentialHeaders[low]
		require.True(t, covered, "models.FlakyHeaders entry %q must be covered by MatchHeader or listed in intentionallyExcluded", low)
	}

	// Spot-check newly added FlakyHeaders end-to-end through MatchHeader.
	flakyCases := []struct{ hdr, rec, live string }{
		{"amz-sdk-invocation-id", "550e8400-e29b-41d4-a716-446655440000", "661f9511-f3ac-42e5-b827-557766551111"},
		{"amz-sdk-request", "attempt=1; max=3", "attempt=2; max=3"},
		{"amz-sdk-retry", "0/0/500", "1/25/495"},
		{"baggage", "sentry-trace_id=4bf92f3577b34da6a3ce929d0e0e4736,sentry-env=prod", "sentry-trace_id=9a8b7c6d5e4f3021a9b8c7d6e5f40123,sentry-env=prod"},
		{"x-datadog-tags", "_dd.p.tid=65a1b2c3d4e5f607,_dd.p.dm=-0", "_dd.p.tid=76b2c3d4e5f60718,_dd.p.dm=-0"},
		{"x-ms-client-request-id", "550e8400-e29b-41d4-a716-446655440000", "661f9511-f3ac-42e5-b827-557766551111"},
		{"x-ms-date", "Wed, 23 Dec 2026 10:00:00 GMT", "Thu, 24 Dec 2026 02:00:00 GMT"},
		{"request-id", "a1b2c3d4", "3f3a9f33"},
		{"stripe-signature", "t=1798020000,v1=9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08", "t=1798077600,v1=2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae"},
		{"x-hub-signature-256", "sha256=9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08", "sha256=2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae"},
		{"x-hub-signature", "sha1=4539a186be225441c7d92501c2216713d1f08225", "sha1=a8ef25c7e31234567890abcdef1234567890abcd"},
		{"x-slack-request-timestamp", "1798020000", "1798077600"},
		{"x-slack-signature", "v0=9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08", "v0=2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae"},
		{"x-twilio-signature", "9kP2xR7vN4qT8wB1cF5hJ3zQ2wE=", "8nQ3yS6wM5rU9xC2dG6jK4aR3xF="},
		{"x-shopify-hmac-sha256", "9kP2xR7vN4qT8wB1cF5hJ3zQ2wE4rT6yU8iO0pA1sD0=", "8nQ3yS6wM5rU9xC2dG6jK4aR3xF5sU7zV9jP1qB2tE0="},
		{"webhook-timestamp", "1798020000", "1798077600"},
		{"webhook-signature", "v1,9kP2xR7vN4qT8wB1cF5hJ3zQ2wE4rT6yU8iO0pA1sD0=", "v1,8nQ3yS6wM5rU9xC2dG6jK4aR3xF5sU7zV9jP1qB2tE0="},
		{"webhook-id", "msg_550e8400-e29b-41d4-a716-446655440000", "msg_661f9511-f3ac-42e5-b827-557766551111"},
		{"x-amz-credential", "AKIAIOSFODNN7EXAMPLE/20261223/us-east-1/s3/aws4_request", "AKIAIOSFODNN7EXAMPLE/20261224/us-east-1/s3/aws4_request"},
		{"x-amz-signature", "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08", "2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae"},
	}
	for _, tc := range flakyCases {
		t.Run(tc.hdr, func(t *testing.T) {
			k, ok := MatchHeader(tc.hdr, tc.rec, tc.live, opts)
			require.True(t, ok, "header %s (%q vs %q) must pass", tc.hdr, tc.rec, tc.live)
			require.NotEqual(t, KindNone, k)
		})
	}
}

// ── 1,000,000 Random Pairs Per Type Check ─────

func TestRandomOneMillionPairsPerType(t *testing.T) {
	const N = 1_000_000
	if testing.Short() {
		t.Skip("skipping 1,000,000-pair random check under -short")
	}

	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC)
	ksBase := NewKnownSet()
	ksBase.AddAnswer("prior_answer_id_99887766")
	ksBase.AddAnswer("user_alice_44556677")
	ksBase.AddInbound("inbound_req_77665544")
	ksBase.AddRecorded("rec-mock", "a1b2c3d4e5f60718293a4b5c")
	ksBase.AddRecorded("rec-mock", "iv_a1b2c3d4e5f60718293a4b5c")
	ksBase.AddRecorded("rec-mock", "550e8400-e29b-41d4-a716-446655440000")
	baseOpts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ksBase.FromOutside,
		IsKnownRecordedValue: ksBase.InRecordedSet,
	}
	tokenOpts := Options{RecordedAt: recAt, Now: now, FieldName: "nonce"}
	sigOpts := Options{RecordedAt: recAt, Now: now, FieldName: "signature"}

	runType := func(name string, maxRefused int, fn func(rng *rand.Rand) (bool, string)) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var seed int64 = 122401
			for i := 0; i < len(name); i++ {
				seed = seed*31 + int64(name[i])
			}
			rng := rand.New(rand.NewSource(seed))
			refused := 0
			var samples []string
			for i := 0; i < N; i++ {
				ok, sample := fn(rng)
				if !ok {
					refused++
					if len(samples) < 3 {
						samples = append(samples, sample)
					}
				}
			}
			t.Logf("RANDOM_1M_ROW type=%s pairs=%d refused=%d refused_share=%.6f%% samples=%v", name, N, refused, float64(refused)*100/float64(N), samples)
			require.LessOrEqual(t, refused, maxRefused, "type %s refused %d / %d pairs (max allowed %d, samples=%v)", name, refused, N, maxRefused, samples)
		})
	}

	const hexChars = "0123456789abcdef"
	const b64URLChars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

	genUUIDv4 := func(rng *rand.Rand) string {
		var b [16]byte
		binary.LittleEndian.PutUint64(b[0:8], rng.Uint64())
		binary.LittleEndian.PutUint64(b[8:16], rng.Uint64())
		b[6] = (b[6] & 0x0f) | 0x40
		b[8] = (b[8] & 0x3f) | 0x80
		var out [36]byte
		hex.Encode(out[0:8], b[0:4])
		out[8] = '-'
		hex.Encode(out[9:13], b[4:6])
		out[13] = '-'
		hex.Encode(out[14:18], b[6:8])
		out[18] = '-'
		hex.Encode(out[19:23], b[8:10])
		out[23] = '-'
		hex.Encode(out[24:36], b[10:16])
		return string(out[:])
	}

	genRandomBytesB64URL := func(rng *rand.Rand, nBytes int) string {
		buf := make([]byte, nBytes)
		for i := 0; i < nBytes; i += 8 {
			v := rng.Uint64()
			for j := 0; j < 8 && i+j < nBytes; j++ {
				buf[i+j] = byte(v >> (8 * j))
			}
		}
		return base64.RawURLEncoding.EncodeToString(buf)
	}

	genHex := func(rng *rand.Rand, nChars int) string {
		buf := make([]byte, nChars)
		for i := 0; i < nChars; i += 16 {
			v := rng.Uint64()
			for j := 0; j < 16 && i+j < nChars; j++ {
				buf[i+j] = hexChars[(v>>(4*j))&0xf]
			}
		}
		return string(buf)
	}

	runType("uuid_v4", 10, func(rng *rand.Rand) (bool, string) {
		a, b := genUUIDv4(rng), genUUIDv4(rng)
		_, ok := MatchValue(a, b, baseOpts)
		if !ok {
			return false, a + "|" + b
		}
		return true, ""
	})

	runType("uuid_v7", 10, func(rng *rand.Rand) (bool, string) {
		a := makeTestUUIDv7(recAt, uint16(rng.Uint32()), rng.Uint64())
		b := makeTestUUIDv7(now, uint16(rng.Uint32()), rng.Uint64())
		_, ok := MatchValue(a, b, baseOpts)
		if !ok {
			return false, a + "|" + b
		}
		return true, ""
	})

	runType("uuid_v6_same_host", 10, func(rng *rand.Rand) (bool, string) {
		node := [6]byte{0x02, 0x42, 0xac, 0x12, 0x00, 0x02}
		a := makeTestUUIDv6(recAt.Add(time.Duration(rng.Intn(1000))*time.Millisecond), uint16(rng.Uint32()), node)
		b := makeTestUUIDv6(now.Add(time.Duration(rng.Intn(1000))*time.Millisecond), uint16(rng.Uint32()), node)
		_, ok := MatchValue(a, b, baseOpts)
		if !ok {
			return false, a + "|" + b
		}
		return true, ""
	})

	runType("ulid", 10, func(rng *rand.Rand) (bool, string) {
		var r1, r2 [16]byte
		for i := 0; i < 16; i++ {
			r1[i] = crockford[rng.Intn(32)]
			r2[i] = crockford[rng.Intn(32)]
		}
		a := makeTestULID(recAt, string(r1[:]))
		b := makeTestULID(now, string(r2[:]))
		_, ok := MatchValue(a, b, baseOpts)
		if !ok {
			return false, a + "|" + b
		}
		return true, ""
	})

	runType("objectid", 20, func(rng *rand.Rand) (bool, string) {
		a := makeTestObjectID(recAt, genHex(rng, 16))
		b := makeTestObjectID(now, genHex(rng, 16))
		_, ok := MatchValue(a, b, baseOpts)
		if !ok {
			return false, a + "|" + b
		}
		return true, ""
	})

	// ~3/1,000,000 random 16-byte draws decode to valid printable UTF-8 text
	// (including multi-byte Unicode printable runes) and are intentionally
	// refused by the Base64-of-text guard.
	runType("base64url_16B", 10, func(rng *rand.Rand) (bool, string) {
		a, b := genRandomBytesB64URL(rng, 16), genRandomBytesB64URL(rng, 16)
		_, ok := MatchValue(a, b, tokenOpts)
		if !ok {
			return false, a + "|" + b
		}
		return true, ""
	})

	runType("base64url_32B", 0, func(rng *rand.Rand) (bool, string) {
		a, b := genRandomBytesB64URL(rng, 32), genRandomBytesB64URL(rng, 32)
		_, ok := MatchValue(a, b, tokenOpts)
		if !ok {
			return false, a + "|" + b
		}
		return true, ""
	})

	runType("base64url_64B", 0, func(rng *rand.Rand) (bool, string) {
		a, b := genRandomBytesB64URL(rng, 64), genRandomBytesB64URL(rng, 64)
		_, ok := MatchValue(a, b, tokenOpts)
		if !ok {
			return false, a + "|" + b
		}
		return true, ""
	})

	// 21-char NanoIDs with 0 digits, 0 '-'/'_', and PascalCase/camelCase word
	// shape (~0.002% of random draws) are refused by the English-word guard.
	runType("nanoid_21", 25, func(rng *rand.Rand) (bool, string) {
		var a, b [21]byte
		for i := 0; i < 21; i++ {
			a[i] = b64URLChars[rng.Intn(64)]
			b[i] = b64URLChars[rng.Intn(64)]
		}
		as, bs := string(a[:]), string(b[:])
		_, ok := MatchValue(as, bs, tokenOpts)
		if !ok {
			return false, as + "|" + bs
		}
		return true, ""
	})

	runType("hex_40_token_field", 0, func(rng *rand.Rand) (bool, string) {
		a, b := genHex(rng, 40), genHex(rng, 40)
		_, ok := MatchValue(a, b, tokenOpts)
		if !ok {
			return false, a + "|" + b
		}
		return true, ""
	})

	runType("hex_64_signature_field", 0, func(rng *rand.Rand) (bool, string) {
		a, b := genHex(rng, 64), genHex(rng, 64)
		_, ok := MatchValue(a, b, sigOpts)
		if !ok {
			return false, a + "|" + b
		}
		return true, ""
	})

	runType("hex_8_x_request_id", 10, func(rng *rand.Rand) (bool, string) {
		a, b := genHex(rng, 8), genHex(rng, 8)
		if a == b {
			return true, ""
		}
		_, ok := MatchHeader("x-request-id", a, b, baseOpts)
		if !ok {
			return false, a + "|" + b
		}
		return true, ""
	})

	runType("rounded_epoch_sec_2s_dead_zone", 0, func(rng *rand.Rand) (bool, string) {
		recFracMs := rng.Intn(1000)
		liveFracMs := rng.Intn(1000)
		rAt := time.Unix(1798020005, int64(recFracMs)*int64(time.Millisecond)).UTC()
		lAt := time.Unix(1798077605, int64(liveFracMs)*int64(time.Millisecond)).UTC()
		rSec := int64(math.Round(float64(rAt.UnixMilli()) / 1000.0))
		lSec := int64(math.Round(float64(lAt.UnixMilli()) / 1000.0))
		rs, ls := fmt.Sprintf("%d", rSec), fmt.Sprintf("%d", lSec)
		if !MatchTimestamp(rs, ls, Options{RecordedAt: rAt, Now: lAt}) {
			return false, rs + "|" + ls
		}
		return true, ""
	})

	makeUUIDv1 := func(t time.Time, clockSeq uint16, node [6]byte) string {
		const gregorianToUnixTicks uint64 = 122192928000000000
		ticks := gregorianToUnixTicks + uint64(t.Unix())*1e7 + uint64(t.Nanosecond()/100)
		timeLow := uint32(ticks & 0xffffffff)
		timeMid := uint16((ticks >> 32) & 0xffff)
		timeHi := uint16((ticks>>48)&0x0fff) | 0x1000
		cs := (clockSeq & 0x3fff) | 0x8000
		return fmt.Sprintf("%08x-%04x-%04x-%04x-%02x%02x%02x%02x%02x%02x",
			timeLow, timeMid, timeHi, cs, node[0], node[1], node[2], node[3], node[4], node[5])
	}
	runType("uuid_v1", 10, func(rng *rand.Rand) (bool, string) {
		var n1, n2 [6]byte
		v1, v2 := rng.Uint64(), rng.Uint64()
		for i := 0; i < 6; i++ {
			n1[i] = byte(v1 >> (8 * i))
			n2[i] = byte(v2 >> (8 * i))
		}
		a := makeUUIDv1(recAt.Add(time.Duration(rng.Intn(1000))*time.Millisecond), uint16(rng.Uint32()), n1)
		b := makeUUIDv1(now.Add(time.Duration(rng.Intn(1000))*time.Millisecond), uint16(rng.Uint32()), n2)
		_, ok := MatchValue(a, b, baseOpts)
		if !ok {
			return false, a + "|" + b
		}
		return true, ""
	})

	runType("ksuid", 10, func(rng *rand.Rand) (bool, string) {
		a := makeTestKSUID(recAt.Add(time.Duration(rng.Intn(10))*time.Second), rng.Uint64())
		b := makeTestKSUID(now.Add(time.Duration(rng.Intn(10))*time.Second), rng.Uint64())
		_, ok := MatchValue(a, b, baseOpts)
		if !ok {
			return false, a + "|" + b
		}
		return true, ""
	})

	spanOpts := Options{RecordedAt: recAt, Now: now, FieldName: "span_id"}
	// ~0.108% (2*(10/16)^16 ≈ 1084/1M) of random 16-hex pairs contain an
	// all-digit 16-char string (indistinguishable from a 16-digit card/account
	// number) and ~31/1M land on a valid Mod-97 Belgian IBAN ("be" + 2 digits +
	// 12 hex digits); both are refused intentionally.
	runType("hex_16_span_id", 1300, func(rng *rand.Rand) (bool, string) {
		a, b := genHex(rng, 16), genHex(rng, 16)
		_, ok := MatchValue(a, b, spanOpts)
		if !ok {
			return false, a + "|" + b
		}
		return true, ""
	})

	traceOpts := Options{RecordedAt: recAt, Now: now, FieldName: "trace_id"}
	// ~1/1024 of random 32-hex pairs land on BOTH sides having nibble[12] in {3,5}
	// and nibble[16] in {8,9,a,b} (dashless UUID v3/v5 pair), refused intentionally.
	runType("hex_32_trace_id", 1200, func(rng *rand.Rand) (bool, string) {
		a, b := genHex(rng, 32), genHex(rng, 32)
		_, ok := MatchValue(a, b, traceOpts)
		if !ok {
			return false, a + "|" + b
		}
		return true, ""
	})
}

func TestOriginRules_HardeningAndBoundaries(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC)
	ksBase := NewKnownSet()
	ksBase.AddAnswer("prior_answer_id_99887766")
	ksBase.AddAnswer("user_alice_44556677")
	ksBase.AddInbound("inbound_req_77665544")
	ksBase.AddRecorded("rec-mock", "a1b2c3d4e5f60718293a4b5c")
	ksBase.AddRecorded("rec-mock", "iv_a1b2c3d4e5f60718293a4b5c")
	ksBase.AddRecorded("rec-mock", "550e8400-e29b-41d4-a716-446655440000")
	baseOpts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ksBase.FromOutside,
		IsKnownRecordedValue: ksBase.InRecordedSet,
	}

	t.Run("aws_sigv4_exact_key_date_sig_and_no_fallthrough", func(t *testing.T) {
		sigA := "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"
		sigB := "2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae"
		// Static AKIA key change MUST be refused even when not in KnownSet.
		_, ok := MatchHeader("Authorization",
			"AWS4-HMAC-SHA256 Credential=AKIAACCOUNT_A0000001/20261223/us-east-1/s3/aws4_request, SignedHeaders=host, Signature="+sigA,
			"AWS4-HMAC-SHA256 Credential=AKIAACCOUNT_B0000002/20261224/us-east-1/s3/aws4_request, SignedHeaders=host, Signature="+sigB,
			baseOpts)
		require.False(t, ok, "different static AKIA access key in SigV4 must be refused")

		// Non-hex signature words MUST be refused.
		_, ok = MatchHeader("Authorization",
			"AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261223/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=admin",
			"AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261224/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=viewer",
			baseOpts)
		require.False(t, ok, "non-hex SigV4 signature must be refused")

		// Unknown comma-separated parameter MUST be refused.
		_, ok = MatchHeader("Authorization",
			"AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261223/us-east-1/s3/aws4_request, SignedHeaders=host, Extra=foo, Signature="+sigA,
			"AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261224/us-east-1/s3/aws4_request, SignedHeaders=host, Extra=bar, Signature="+sigB,
			baseOpts)
		require.False(t, ok, "unknown SigV4 parameter must be refused")

		// Valid same AKIA + advancing signing date + fresh 64-hex sig PASSES.
		k, ok := MatchHeader("Authorization",
			"AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261223/us-east-1/s3/aws4_request, SignedHeaders=host, Signature="+sigA,
			"AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261224/us-east-1/s3/aws4_request, SignedHeaders=host, Signature="+sigB,
			baseOpts)
		require.True(t, ok)
		require.Equal(t, KindCredentialHeader, k)

		// Standalone X-Amz-Credential MUST NOT fall through to wrapped opaque token on swapped AKIA or region!
		_, ok = MatchHeader("X-Amz-Credential",
			"AKIA1F9K2M7P4Q8R3T6W/20261223/us-east-1/s3/aws4_request",
			"AKIA9X4C7V2B5N8M1L3J/20261223/us-east-1/s3/aws4_request",
			baseOpts)
		require.False(t, ok, "standalone X-Amz-Credential header must refuse swapped AKIA")
		_, ok = MatchFieldValue("X-Amz-Credential",
			"AKIA1F9K2M7P4Q8R3T6W/20261223/us-east-1/s3/aws4_request",
			"AKIA9X4C7V2B5N8M1L3J/20261223/us-east-1/s3/aws4_request",
			baseOpts)
		require.False(t, ok, "standalone X-Amz-Credential field must refuse swapped AKIA")

		// Zero RecordedAt refuses date-advancing X-Amz-Credential consistently with MatchTimestamp.
		_, ok = MatchFieldValue("X-Amz-Credential",
			"AKIAIOSFODNN7EXAMPLE/20261223/us-east-1/s3/aws4_request",
			"AKIAIOSFODNN7EXAMPLE/20261224/us-east-1/s3/aws4_request",
			Options{})
		require.False(t, ok, "zero RecordedAt must refuse date-advancing X-Amz-Credential")
	})

	t.Run("signed_dot_b64_and_short_b64_refused", func(t *testing.T) {
		// 2-part signed <base64url_json>.<sig> with differing user/role MUST be refused in BOTH token fields and cookies!
		recSigned := "eyJ1c2VyIjoiYWxpY2UiLCJyb2xlIjoidmlld2VyIiwidGVuYW50IjoiYWNtZSJ9.kX9fQ2LmB7tRw3Zp"
		liveSigned := "eyJ1c2VyIjoiYm9iIiwicm9sZSI6ImFkbWluIiwidGVuYW50IjoiZ2xvYmV4In0.dBjftJeZ4CVPmB92"
		_, ok := MatchFieldValue("token", recSigned, liveSigned, baseOpts)
		require.False(t, ok, "2-part signed base64url JSON with differing user/role must be refused in token field")
		_, ok = MatchHeader("Cookie", "session="+recSigned, "session="+liveSigned, baseOpts)
		require.False(t, ok, "2-part signed base64url JSON with differing user/role must be refused in Cookie")

		// Short Base64 (len 8..15) of plain words or JSON MUST be refused in credential headers & cookies!
		_, ok = MatchHeader("X-Auth-Token", "YWRtaW4=", "dmlld2Vy", baseOpts)
		require.False(t, ok, "short base64 words admin vs viewer must be refused")
		_, ok = MatchHeader("Cookie", "state=eyJ1IjoiYSJ9", "state=eyJ1IjoiYiJ9", baseOpts)
		require.False(t, ok, "short base64 JSON {u:a} vs {u:b} must be refused")
	})

	t.Run("colon_auth_schemes_and_digest_qop_and_basic_empty_pass", func(t *testing.T) {
		// AWS S3 v2 & custom HMAC <account>:<sig> schemes MUST keep account exact!
		_, ok := MatchHeader("Authorization", "AWS AKIA_TENANT_A:9kP2xR7vN4qT8wB1cF5hJQ==", "AWS AKIA_TENANT_B:8nQ3yS6wM5rU9xC2dG6jKA==", baseOpts)
		require.False(t, ok)
		_, ok = MatchHeader("Authorization", "HMAC acctA:9kP2xR7vN4qT8wB1cF5hJQ==", "HMAC acctB:8nQ3yS6wM5rU9xC2dG6jKA==", baseOpts)
		require.False(t, ok)
		k, ok := MatchHeader("Authorization", "AWS AKIA_TENANT_A:9kP2xR7vN4qT8wB1cF5hJQ==", "AWS AKIA_TENANT_A:8nQ3yS6wM5rU9xC2dG6jKA==", baseOpts)
		require.True(t, ok)
		require.Equal(t, KindCredentialHeader, k)

		// Digest qop downgrade (auth-int -> auth) MUST be refused.
		_, ok = MatchHeader("Authorization",
			`Digest username="alice", realm="api", nonce="a1b2c3d4e5f6", uri="/v1", qop=auth-int, nc=00000001, cnonce="11111111", response="9f86d081884c7d659a2feaa0c55ad015"`,
			`Digest username="alice", realm="api", nonce="9z8y7x6w5v4u", uri="/v1", qop=auth, nc=00000001, cnonce="22222222", response="2c26b46b68ffc68ff99b453c1d304134"`,
			baseOpts)
		require.False(t, ok, "Digest qop downgrade must be refused")

		// Basic auth with empty password on one side MUST be refused.
		emptyPass := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:"))
		nonEmptyPass := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:secret2"))
		_, ok = MatchHeader("Authorization", emptyPass, nonEmptyPass, baseOpts)
		require.False(t, ok, "Basic auth empty password must be refused")
	})

	t.Run("uppercase_words_camel_words_payment_token_cookie_and_iban_v3v5", func(t *testing.T) {
		_, ok := MatchFieldValue("state", "AWAITING_PAYMENT_STEP2", "REFUND_BLOCKED_BY_RISK1", baseOpts)
		require.False(t, ok, "uppercase snake_case state words must be refused")
		_, ok = MatchHeader("Cookie", "state=AWAITING_PAYMENT_STEP2", "state=REFUND_BLOCKED_BY_RISK1", baseOpts)
		require.False(t, ok)
		_, ok = MatchHeader("X-Auth-Token", "AdminUser1", "GuestView2", baseOpts)
		require.False(t, ok, "CamelCase+digit words must be refused in X-Auth-Token")
		_, ok = MatchHeader("X-Auth-Token", "role_admin_v1", "user_guest_v2", baseOpts)
		require.False(t, ok, "word_word_v1 must be refused in X-Auth-Token")
		_, ok = MatchHeader("Cookie", "payment_token=tok_1N3T00LkdIwHu7ixt44h1F8k", "payment_token=tok_1PqR8xLkdIwHu7ixZ9aB2cD4", baseOpts)
		require.False(t, ok, "stored payment_token cookie must be refused")
		_, ok = MatchHeader("Cookie", "state=DE89370400440532013000", "state=DE75512108001245126199", baseOpts)
		require.False(t, ok, "IBAN in Cookie must be refused")
		_, ok = MatchValue("De89370400440532013000", "De75512108001245126199", Options{RecordedAt: recAt, Now: now, FieldName: "token"})
		require.False(t, ok, "title-case country IBAN must be refused")
		// Dashless v5 vs dashless v3 MUST be refused even in trace_id.
		v5NoDash := "886313e13b8a53729b900c9aee199e5d"
		v3NoDash := "a3bb189e8bf938889912ace4e6543002"
		_, ok = MatchFieldValue("trace_id", v5NoDash, v3NoDash, baseOpts)
		require.False(t, ok, "dashless UUID v5 vs v3 must be refused")
		_, ok = MatchHeader("Cookie", "token="+v5NoDash, "token="+v3NoDash, baseOpts)
		require.False(t, ok, "dashless UUID v5 vs v3 in Cookie must be refused")
	})

	t.Run("credential_rotation_in_body_and_auth_header", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddAnswer("tok_rot_9f2K7pQxV3nB6mL1")
		ks.AddAnswer("tok_rot_4tR8mWzL0cY5hJ2d")
		ks.AddAnswer("Bearer tok_rot_9f2K7pQxV3nB6mL1")
		rotOpts := Options{
			RecordedAt:           recAt,
			Now:                  now,
			IsKnownValue:         ks.ContainsSharedOrInbound,
			IsKnownRecordedValue: ks.ContainsAny,
			IsCredentialRotation: func(a, b string) bool {
				return (a == "tok_rot_9f2K7pQxV3nB6mL1" && b == "tok_rot_4tR8mWzL0cY5hJ2d")
			},
		}
		k, ok := MatchFieldValue("access_token", "tok_rot_9f2K7pQxV3nB6mL1", "tok_rot_4tR8mWzL0cY5hJ2d", rotOpts)
		require.True(t, ok, "credential rotation must work in JSON body/query access_token field")
		require.NotEqual(t, KindNone, k)
		k, ok = MatchHeader("Authorization", "Bearer tok_rot_9f2K7pQxV3nB6mL1", "Bearer tok_rot_4tR8mWzL0cY5hJ2d", rotOpts)
		require.True(t, ok, "credential rotation must work when full Bearer header is in KnownSet and callback checks bare token")
		require.Equal(t, KindCredentialHeader, k)
	})

	t.Run("pre1970_uuid_v1_java_nosec_iso_and_baggage_amz_sdk_request", func(t *testing.T) {
		// Pre-1970 UUID v1 (gregorian ticks < 1970) MUST be refused.
		pre1970A := "12345678-1234-1100-8a1b-2c3d4e5f6a7b"
		pre1970B := "87654321-4321-1100-9b2c-3d4e5f6a7b8c"
		_, ok := MatchValue(pre1970A, pre1970B, baseOpts)
		require.False(t, ok, "pre-1970 UUID v1 must be refused")

		// Java OffsetDateTime/LocalDateTime :00 omitted vs non-zero seconds MUST pass!
		require.True(t, MatchTimestamp("2026-12-23T10:00Z", "2026-12-24T02:00:05Z", baseOpts))
		require.True(t, MatchTimestamp("2026-12-23T10:00", "2026-12-24T02:00:05", baseOpts))

		// baggage business diff MUST be refused; tracing baggage diff PASSES.
		_, ok = MatchHeader("baggage", "tenant=acme,sentry-trace_id=4bf92f3577b34da6a3ce929d0e0e4736", "tenant=globex,sentry-trace_id=9a8b7c6d5e4f3021a9b8c7d6e5f40123", baseOpts)
		require.False(t, ok, "business baggage diff must be refused")
		_, ok = MatchHeader("amz-sdk-request", "attempt=1; tenant=acme", "attempt=2; tenant=globex", baseOpts)
		require.False(t, ok, "unknown amz-sdk-request key must be refused")

		// Exact MaxJWTLen (16 KiB) boundary give-up stays fast and bounded.
		atCapA := strings.Repeat("a", MaxJWTLen)
		atCapB := strings.Repeat("b", MaxJWTLen)
		overCapA := strings.Repeat("a", MaxJWTLen+1)
		overCapB := strings.Repeat("b", MaxJWTLen+1)
		start := time.Now()
		_, ok = MatchValue(atCapA, atCapB, Options{RecordedAt: recAt, Now: now, FieldName: "token"})
		require.False(t, ok)
		_, ok = MatchValue(overCapA, overCapB, Options{RecordedAt: recAt, Now: now, FieldName: "token"})
		require.False(t, ok)
		require.Less(t, time.Since(start), 25*time.Millisecond, "MaxJWTLen boundary check must stay fast")
	})

	t.Run("listmonk_two_inserts_client_uuids_no_learned_noise", func(t *testing.T) {
		// Two recorded INSERT INTO subscribers(uuid,name,email) rows with
		// app-minted client UUIDs (present in outgoing requests only, never
		// in inbound requests or answers, and with zero learned noise).
		// At replay, a fresh client UUID v4 MUST be accepted while swapping
		// the other recorded subscriber's UUID MUST be refused.
		ks := NewKnownSet()
		recUUID1 := "550e8400-e29b-41d4-a716-446655440001"
		recUUID2 := "661f9511-f3ac-42e5-b827-557766550002"
		liveFresh := "772a0622-04bd-43f6-a938-668877660003"
		ks.AddOutgoingRequest(recUUID1)
		ks.AddOutgoingRequest(recUUID2)
		opts := Options{
			RecordedAt:           recAt,
			Now:                  now,
			FieldName:            "uuid",
			IsKnownValue:         ks.ContainsSharedOrInbound,
			IsKnownRecordedValue: ks.ContainsAny,
		}
		k, ok := MatchValue(recUUID1, liveFresh, opts)
		require.True(t, ok, "fresh app-minted client UUID in INSERT with no learned noise must pass")
		require.Equal(t, KindUUID, k)
		_, ok = MatchValue(recUUID1, recUUID2, opts)
		require.False(t, ok, "swapping another recorded subscriber's UUID must be refused")
	})

	t.Run("r2_adversarial_bypasses_and_rotation_propagation", func(t *testing.T) {
		// 1. Plain PascalCase >=20 chars, TitleCase phrases, 3+-digit phrases,
		// and word+digit entity IDs MUST be refused across fields and headers.
		wordPairs := [][2]string{
			{"CustomerOrderPending", "ShipmentInvoiceReady"},
			{"CustomerAccountSubscription", "MerchantBillingCancellation"},
			{"Order_Payment_Pending", "Refund_Blocked_Review"},
			{"Order-Payment-Pending", "Refund-Blocked-Review"},
			{"AWAITING_PAYMENT_2026", "REFUND_BLOCKED_2027"},
			{"AWAITING_PAYMENT_STEP_1", "REFUND_BLOCKED_BY_RISK_2"},
			{"ORDER_1001_CONFIRMED", "INVOICE_2002_SHIPPED"},
			{"Order_Pending_V1", "Refund_Failed_V2"},
			{"AwaitingPaymentStep1", "RefundBlockedByRisk2"},
			{"AwaitingPaymentStep01", "RefundBlockedByRisk02"},
			{"Admin123", "Guest456"},
			{"OrderV20", "GuestV30"},
			{"OrderItemV12", "GuestRoleV34"},
			{"AdminUser101", "GuestUser202"},
			{"Customer1001", "Merchant2002"},
			{"order-v12", "guest-v34"},
			{"user_1001", "user_1002"},
			{"ORD-100042", "ORD-100043"},
			{"role_admin_100", "role_guest_200"},
		}
		for _, p := range wordPairs {
			_, ok := MatchValue(p[0], p[1], Options{RecordedAt: recAt, Now: now, FieldName: "token"})
			require.False(t, ok, "token field must refuse business word pair %q vs %q", p[0], p[1])
			_, ok = MatchValue(p[0], p[1], Options{RecordedAt: recAt, Now: now, FieldName: "state"})
			require.False(t, ok, "state field must refuse business word pair %q vs %q", p[0], p[1])
			_, ok = MatchHeader("X-Auth-Token", p[0], p[1], baseOpts)
			require.False(t, ok, "X-Auth-Token must refuse business word pair %q vs %q", p[0], p[1])
			_, ok = MatchHeader("Authorization", "Bearer "+p[0], "Bearer "+p[1], baseOpts)
			require.False(t, ok, "Bearer must refuse business word pair %q vs %q", p[0], p[1])
			_, ok = MatchHeader("Cookie", "state="+p[0], "state="+p[1], baseOpts)
			require.False(t, ok, "Cookie state must refuse business word pair %q vs %q", p[0], p[1])
		}

		// 2. Rails '--', Express 's%3A', URL-encoded '%3D', prefixed tok_eyJ...,
		// and short ASCII KV Base64 payloads MUST be refused.
		_, ok := MatchHeader("Cookie",
			"session=eyJ1c2VyIjoiYWxpY2UiLCJyb2xlIjoidmlld2VyIn0=--9f86d081884c7d659a2feaa0c55ad015a3bf4f1b",
			"session=eyJ1c2VyIjoiYm9iIiwicm9sZSI6ImFkbWluIn0=--2c26b46b68ffc68ff99b453c1d30413413422d70",
			baseOpts)
		require.False(t, ok, "Rails '--' signed cookie with changed JSON claims must be refused")
		_, ok = MatchHeader("Cookie",
			"session=s%3AeyJ1c2VyIjoiYWxpY2UiLCJyb2xlIjoidmlld2VyIn0.kX9fQ2LmB7tRw3Zp",
			"session=s%3AeyJ1c2VyIjoiYm9iIiwicm9sZSI6ImFkbWluIn0.dBjftJeZ4CVPmB92",
			baseOpts)
		require.False(t, ok, "Express s%3A signed cookie with changed JSON claims must be refused")
		_, ok = MatchHeader("Cookie",
			"session=eyJ1c2VyIjoiYWxpY2UiLCJyb2xlIjoidmlld2VyIn0%3D.kX9fQ2LmB7tRw3Zp",
			"session=eyJ1c2VyIjoiYm9iIiwicm9sZSI6ImFkbWluIn0%3D.dBjftJeZ4CVPmB92",
			baseOpts)
		require.False(t, ok, "percent-encoded %3D Base64-JSON cookie must be refused")
		_, ok = MatchValue(
			"tok_eyJ1c2VyIjoiYWxpY2UiLCJyb2xlIjoidmlld2VyIiwidGVuYW50IjoiYWNtZS1jb3JwIn0",
			"tok_eyJ1c2VyIjoiYm9iIiwicm9sZSI6ImFkbWluIiwidGVuYW50IjoiZ2xvYmV4LWluYyJ9",
			Options{RecordedAt: recAt, Now: now, FieldName: "token"})
		require.False(t, ok, "prefixed tok_<base64url_json> with changed claims must be refused")
		_, ok = MatchHeader("X-Auth-Token", "aWQ9MTAwNDI=", "aWQ9MjAwOTk=", baseOpts)
		require.False(t, ok, "short Base64 ASCII KV (id=10042 vs id=20099) must be refused")

		// 3. Short correlation headers must not fall through for Base64 words or CamelCase+digits.
		_, ok = MatchHeader("X-CSRF-Token", "YWRtaW4=", "dmlld2Vy", baseOpts)
		require.False(t, ok, "X-CSRF-Token must refuse short Base64 words")
		_, ok = MatchHeader("Idempotency-Key", "AdminUser1", "GuestView2", baseOpts)
		require.False(t, ok, "Idempotency-Key must refuse CamelCase+digit words")

		// 4. Stored entity *_token cookies & fields refused; credit cards & dashed UUID v3/v5 refused in credentials.
		for _, ck := range []string{"order_token", "cart_token", "booking_token", "invoice_token", "coupon_token"} {
			_, ok = MatchHeader("Cookie", ck+"=kX9fQ2LmB7tRw3Zp8aBcDeFg", ck+"=dBjftJeZ4CVPmB92mNpQrStU", baseOpts)
			require.False(t, ok, "stored entity cookie %s must be refused", ck)
		}
		_, ok = MatchHeader("X-Auth-Token", "4532015112830366", "5425233430109903", baseOpts)
		require.False(t, ok, "16-digit credit card PAN must be refused in X-Auth-Token")
		_, ok = MatchHeader("X-Auth-Token", "4532-0151-1283-0366", "5425-2334-3010-9903", baseOpts)
		require.False(t, ok, "dashed credit card PAN must be refused in X-Auth-Token")
		_, ok = MatchHeader("X-Auth-Token", "a6edc906-2f9f-5fb2-a373-efac406f0ef2", "b7f2d118-3a0e-5cd1-9482-fabc517e1fa3", baseOpts)
		require.False(t, ok, "dashed UUID v5 must be refused in X-Auth-Token")
		_, ok = MatchHeader("Authorization", "Bearer 550e8400-e29b-41d4-a716-446655440001", "Bearer 550e8400-e29b-41d4-a716-446655440002", baseOpts)
		require.False(t, ok, "counting dashed UUID v4 must be refused in Bearer")

		// 5. IsCredentialRotation propagation across MatchIDOrToken step 2, matchAuthorizationHeader, and X-Amz-Credential.
		ks := NewKnownSet()
		ks.AddAnswer("550e8400-e29b-41d4-a716-446655440001")
		ks.AddAnswer("tok_rot_9a8b7c6d5e4f3a2b1c0d")
		ks.AddAnswer("ASIAIOSFODNN7EXAMPLE/20261223/us-east-1/s3/aws4_request")
		rotOpts := Options{
			RecordedAt:   recAt,
			Now:          now,
			FieldName:    "access_token",
			IsKnownValue: ks.Contains,
			IsCredentialRotation: func(r, l string) bool {
				return (r == "tok_550e8400-e29b-41d4-a716-446655440001" && l == "tok_772a0622-04bd-43f6-a938-668877660003") ||
					(r == "Bearer tok_rot_9a8b7c6d5e4f3a2b1c0d" && l == "Bearer tok_rot_1f2e3d4c5b6a79808182") ||
					(r == "ASIAIOSFODNN7EXAMPLE/20261223/us-east-1/s3/aws4_request" && l == "ASIAJ23456789EXAMPLE/20261224/us-east-1/s3/aws4_request")
			},
		}
		_, ok = MatchValue("tok_550e8400-e29b-41d4-a716-446655440001", "tok_772a0622-04bd-43f6-a938-668877660003", rotOpts)
		require.True(t, ok, "rotated prefixed structured ID in access_token must pass")
		_, ok = MatchHeader("Authorization", "Bearer tok_rot_9a8b7c6d5e4f3a2b1c0d", "Bearer tok_rot_1f2e3d4c5b6a79808182", rotOpts)
		require.True(t, ok, "full-header IsCredentialRotation must propagate into matchCredentialTokenPair")
		_, ok = MatchHeader("X-Amz-Credential", "ASIAIOSFODNN7EXAMPLE/20261223/us-east-1/s3/aws4_request", "ASIAJ23456789EXAMPLE/20261224/us-east-1/s3/aws4_request", rotOpts)
		require.True(t, ok, "rotated X-Amz-Credential header must pass")

		// 6. Stripe unknown params, Datadog non-_dd tags, Base64 HMAC text, ASIA shape, non-UTC midnight, colon DoS bound.
		sig64 := strings.Repeat("a", 64)
		_, ok = MatchHeader("Stripe-Signature", "t=1798020000,v1="+sig64+",tenant=acme", "t=1798020000,v1="+sig64+",tenant=globex", baseOpts)
		require.False(t, ok, "Stripe-Signature unknown param must be refused")
		_, ok = MatchHeader("X-Datadog-Tags", "_dd.p.tid=65a1b2c3d4e5f601,tenant=acme", "_dd.p.tid=76b2c3d4e5f60102,tenant=globex", baseOpts)
		require.False(t, ok, "X-Datadog-Tags business tag diff must be refused")
		_, ok = MatchHeader("X-Twilio-Signature", "eyJ1c2VyIjoiYWxpY2UiLCJyb2xlIjoidmlld2VyIn0=", "eyJ1c2VyIjoiYm9iIiwicm9sZSI6ImFkbWluIn0=", baseOpts)
		require.False(t, ok, "X-Twilio-Signature Base64-JSON must be refused")
		_, ok = MatchHeader("X-Amz-Credential", "ASIA_TENANT_A/20261223/us-east-1/s3/aws4_request", "ASIA_TENANT_B/20261224/us-east-1/s3/aws4_request", baseOpts)
		require.False(t, ok, "malformed ASIA key must be refused without IsCredentialRotation")
		istRecAt := time.Date(2026, 12, 23, 11, 0, 0, 0, time.UTC) // 16:30+05:30 Dec 23 (NOT Dec 24)
		istNow := time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)
		require.False(t, MatchTimestamp("2026-12-24T00:00:00+05:30", "2026-12-25T00:00:00+05:30", Options{RecordedAt: istRecAt, Now: istNow}), "explicit non-UTC midnight must not fall back to unrelated UTC offsets")
		colonBombA := strings.Repeat("a:", 4000) + "x"
		colonBombB := strings.Repeat("a:", 4000) + "y"
		start := time.Now()
		_, ok = MatchHeader("X-Api-Key", colonBombA, colonBombB, baseOpts)
		require.False(t, ok)
		require.Less(t, time.Since(start), 25*time.Millisecond, "colon-heavy input must stay O(N)")

		// 7. CamelCase business identifiers with 2-letter connectors,
		// tech acronyms, 5-consonant clusters, unlisted consonant acronyms,
		// or mid-word digits/years MUST be refused.
		camelBusinessPairs := [][2]string{
			{"StrengthsCheckPending", "LengthsCheckCompleted"},
			{"JwtTokenAdministrator", "SqlQueryUnprivileged"},
			{"HttpStatusUnauthorized", "RpcMethodForbiddenErr"},
			{"OrderIdPendingCheck1", "InvoiceNoApprovedOk2"},
			{"UserIsAdminAccount01", "ItemByGuestProfile02"},
			{"PayToMerchantAccount", "SendByCustomerWallet"},
			{"OrderV2PaymentPending", "CartV3RefundCompleted"},
			{"OAuth2AccessGranted1", "ApiKey2AccessDenied9"},
			{"MtlsClientAuthorized", "SmtpServerRestricted"},
			{"Order2026PaymentPending", "Invoice2027RefundDenied"},
			{"Order100PaymentPending", "Cart200RefundCompleted"},
			{"PayUSDInvoicePending1", "RefundEURCreditDone2"},
			{"SendSMSVerifyCodeOk1", "BlockMMSAlertItemNo2"},
			{"PaySGDInvoicePending1", "RefundHKDInvoiceDone2"},
			{"OpenTCPConnectionOk1", "CloseUDPConnectionNo2"},
			{"RdpSessionAuthorized", "VncSessionRestricted"},
			{"JwtAdmin1", "SqlGuest2"},
			{"OrderId1", "InvoiceNo2"},
		}
		for _, p := range camelBusinessPairs {
			_, ok = MatchValue(p[0], p[1], Options{RecordedAt: recAt, Now: now, FieldName: "token"})
			require.False(t, ok, "token field must refuse CamelCase business pair %q vs %q", p[0], p[1])
			_, ok = MatchHeader("X-Auth-Token", p[0], p[1], baseOpts)
			require.False(t, ok, "X-Auth-Token must refuse CamelCase business pair %q vs %q", p[0], p[1])
			_, ok = MatchHeader("Authorization", "Bearer "+p[0], "Bearer "+p[1], baseOpts)
			require.False(t, ok, "Bearer must refuse CamelCase business pair %q vs %q", p[0], p[1])
			_, ok = MatchHeader("Cookie", "session="+p[0], "session="+p[1], baseOpts)
			require.False(t, ok, "Cookie session must refuse CamelCase business pair %q vs %q", p[0], p[1])
			_, ok = MatchHeader("Idempotency-Key", p[0], p[1], baseOpts)
			require.False(t, ok, "Idempotency-Key must refuse CamelCase business pair %q vs %q", p[0], p[1])
			_, ok = MatchHeader("X-Request-Id", p[0], p[1], baseOpts)
			require.False(t, ok, "X-Request-Id must refuse CamelCase business pair %q vs %q", p[0], p[1])
		}
		// Short alnum words with low digit/alpha transition count on correlation headers MUST be refused.
		for _, p := range [][2]string{
			{"PlanTierA1", "UserRoleB2"},
			{"RegionEu1", "ZoneAp22"},
			{"OrderUk1", "InvoiceJp2"},
			{"USD100Ok", "EUR200No"},
		} {
			_, ok = MatchHeader("X-Request-Id", p[0], p[1], baseOpts)
			require.False(t, ok, "X-Request-Id must refuse low-transition word pair %q vs %q", p[0], p[1])
		}
		// Parameterized auth headers MUST validate timestamps and reject plain-word nonces/signatures.
		_, ok = MatchHeader("Authorization",
			`OAuth oauth_consumer_key="appA", oauth_nonce="n1", oauth_timestamp="admin", oauth_signature="sig1"`,
			`OAuth oauth_consumer_key="appA", oauth_nonce="n2", oauth_timestamp="guest", oauth_signature="sig2"`,
			baseOpts)
		require.False(t, ok, "OAuth non-timestamp oauth_timestamp must be refused")
		_, ok = MatchHeader("Authorization",
			`OAuth oauth_consumer_key="appA", oauth_nonce="n1", oauth_timestamp="1700000000", oauth_signature="sig1"`,
			`OAuth oauth_consumer_key="appA", oauth_nonce="n2", oauth_timestamp="9999999999", oauth_signature="sig2"`,
			baseOpts)
		require.False(t, ok, "OAuth out-of-window oauth_timestamp must be refused")
		_, ok = MatchHeader("Authorization",
			`Signature keyId="key-1", algorithm="rsa-sha256", headers="host", signature="admin"`,
			`Signature keyId="key-1", algorithm="rsa-sha256", headers="host", signature="guest"`,
			baseOpts)
		require.False(t, ok, "Signature plain-word signature must be refused")
		_, ok = MatchHeader("Authorization",
			`Hawk id="k1", ts="1700000000", nonce="n1", mac="m1"`,
			`Hawk id="k1", ts="9999999999", nonce="n2", mac="m2"`,
			baseOpts)
		require.False(t, ok, "Hawk out-of-window ts must be refused")
		_, ok = MatchHeader("Authorization",
			`Digest username="alice", realm="api", nonce="a1b2c3d4", uri="/v1", qop=auth, nc=admin, cnonce="11111111", response="9f86d081884c7d65"`,
			`Digest username="alice", realm="api", nonce="9z8y7x6w", uri="/v1", qop=auth, nc=guest, cnonce="22222222", response="2c26b46b68ffc68f"`,
			baseOpts)
		require.False(t, ok, "Digest non-hex nc must be refused")
		_, ok = MatchHeader("Authorization",
			`Signature keyId="key-1", algorithm="rsa-sha256", headers="host", signature="eyJ1c2VyIjoiYWxpY2UifQ=="`,
			`Signature keyId="key-1", algorithm="rsa-sha256", headers="host", signature="eyJ1c2VyIjoiYm9iIn0="`,
			baseOpts)
		require.False(t, ok, "Signature >=16B Base64-JSON must be refused")
		_, ok = MatchHeader("Authorization",
			`Digest username="alice", realm="api", nonce="00000001", uri="/v1", response="9f86d081884c7d65"`,
			`Digest username="alice", realm="api", nonce="00000002", uri="/v1", response="2c26b46b68ffc68f"`,
			baseOpts)
		require.False(t, ok, "Digest sequential low-entropy nonce must be refused")
		_, ok = MatchHeader("Authorization",
			`Digest username="alice", realm="api", nonce="11111111", uri="/v1", response="9f86d081884c7d65"`,
			`Digest username="alice", realm="api", nonce="22222222", uri="/v1", response="2c26b46b68ffc68f"`,
			baseOpts)
		require.False(t, ok, "Digest repeated-digit nonce must be refused")
		_, ok = MatchHeader("Authorization",
			`Signature keyId="key-1", algorithm="rsa-sha256", headers="host", signature="100000000001"`,
			`Signature keyId="key-1", algorithm="rsa-sha256", headers="host", signature="100000000002"`,
			baseOpts)
		require.False(t, ok, "Signature sequential numeric counter must be refused")
		// Standard Hawk 6-char alphanumeric nonces (e.g. @hapi/hawk "j4h3g2") must pass;
		// plain-word nonces stay refused.
		_, ok = MatchHeader("Authorization",
			`Hawk id="dh37fgj492je", ts="1798020000", nonce="j4h3g2", mac="9kP2xR7vN4qT8wB1cF5hJ3zQ2wE4rT6y="`,
			`Hawk id="dh37fgj492je", ts="1798077600", nonce="k9p2m7", mac="8nQ3yS6wM5rU9xC2dG6jK4aR3xF5sU7z="`,
			baseOpts)
		require.True(t, ok, "standard Hawk 6-char alphanumeric nonce must pass")
		_, ok = MatchHeader("Authorization",
			`Hawk id="dh37fgj492je", ts="1798020000", nonce="admin1", mac="9kP2xR7vN4qT8wB1cF5hJ3zQ2wE4rT6y="`,
			`Hawk id="dh37fgj492je", ts="1798077600", nonce="guest2", mac="8nQ3yS6wM5rU9xC2dG6jK4aR3xF5sU7z="`,
			baseOpts)
		require.False(t, ok, "Hawk plain-word nonce (admin1 vs guest2) must be refused")
		// Elastic APM traceparent correlation header must match valid W3C traceparents.
		_, ok = MatchHeader("elastic-apm-traceparent",
			"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
			"00-9a8b7c6d5e4f3021a9b8c7d6e5f40123-11a178bb1cb013c8-01",
			baseOpts)
		require.True(t, ok, "elastic-apm-traceparent must match valid traceparent")

		// 8. Rails 2-part plain-text cookie with Base64 signature, 3-part '--'
		// encrypted/signed Base64-JSON cookie, and 4-5 byte Base64 ASCII words
		// (prefixed, dot-segmented, Rails '--', Express s%3A) MUST be refused.
		_, ok = MatchHeader("Cookie",
			"session=dXNlcl9pZD0x--a2V5MTIzNDU2Nzg5MA==",
			"session=dXNlcl9pZD0y--b3RoZXI5ODc2NTQzMjE=",
			baseOpts)
		require.False(t, ok, "Rails 2-part Base64 text cookie with Base64 sig must be refused")
		_, ok = MatchHeader("Cookie",
			"session=eyJ1c2VyIjoiYWxpY2UifQ==--MTIzNDU2Nzg5MDEy--YWJjZGVmZ2hpamts",
			"session=eyJ1c2VyIjoiYm9iIn0=--OTg3NjU0MzIxMDk4--enp6enp6enp6enp6",
			baseOpts)
		require.False(t, ok, "Rails 3-part '--' Base64-JSON cookie must be refused")
		_, ok = MatchHeader("Cookie",
			"session=YWRtaW4=--9f86d081884c7d659a2feaa0c55ad015a3bf4f1b",
			"session=Z3Vlc3Q=--2c26b46b68ffc68ff99b453c1d30413413422d70",
			baseOpts)
		require.False(t, ok, "Rails 5-byte Base64 word cookie (admin vs guest) must be refused")
		_, ok = MatchHeader("X-Auth-Token",
			"YWRtaW4=.kX9fQ2LmB7tRw3Zp8aBc",
			"Z3Vlc3Q=.dBjftJeZ4CVPmB92mNpQ",
			baseOpts)
		require.False(t, ok, "dot-segmented 5-byte Base64 word token must be refused")
		_, ok = MatchHeader("Cookie",
			"session=s%3AdXNlcg%3D%3D.kX9fQ2LmB7tRw3Zp8aBc",
			"session=s%3Acm9vdA%3D%3D.dBjftJeZ4CVPmB92mNpQ",
			baseOpts)
		require.False(t, ok, "Express s%3A 4-byte Base64 word cookie (user vs root) must be refused")
		_, ok = MatchValue("tok_YWRtaW4=", "tok_Z3Vlc3Q=", Options{RecordedAt: recAt, Now: now, FieldName: "token"})
		require.False(t, ok, "5-byte prefixed Base64 text (tok_admin vs tok_guest) must be refused")
		_, ok = MatchHeader("X-Auth-Token", "tok_dXNlcg==", "tok_cm9vdA==", baseOpts)
		require.False(t, ok, "4-byte prefixed Base64 text (tok_user vs tok_root) must be refused")

		// 9. Short 4-5 char known delimited prefix (acct1 vs acct2) and
		// PAN / low-entropy numeric IDs on X-Request-Id MUST be refused.
		ksAcct := NewKnownSet()
		ksAcct.AddAnswer("acct1")
		_, ok = MatchValue("acct1_9f2K7pQxV3", "acct2_4tR8mWzL0c", Options{
			RecordedAt:   recAt,
			Now:          now,
			FieldName:    "token",
			IsKnownValue: ksAcct.Contains,
		})
		require.False(t, ok, "short known tenant prefix (acct1_) must block opaque token match")
		_, ok = MatchHeader("X-Request-Id", "4111111111111111", "5500000000000004", baseOpts)
		require.False(t, ok, "16-digit credit card PAN must be refused on X-Request-Id")
		_, ok = MatchHeader("X-Request-Id", "0000000000000100", "0000000000000200", baseOpts)
		require.False(t, ok, "low-entropy 16-hex counter must be refused on X-Request-Id")
	})
}

// TestPoint1_MatchValueVerdictAndObjectIDFallthrough covers Point 1:
//   - Third verdict VerdictUnclear via MatchValueVerdict / MatchFieldValueVerdict
//   - Legacy MatchValue / MatchFieldValue returning ok=true ONLY for VerdictAppMinted
//   - 24-hex ObjectID fallthrough when neither side is near the clock
//   - Password hashes, session keys, cuid, nanoid, Rails Active Storage, Hibernate
//     uuid.hex, MyBatis-Plus 19-digit snowflake, Sidekiq jid & AES-GCM nonce,
//     embedded tokens/codes/links in mail/SMS/pod IDs, missing RecordedAt,
//     IndexIncomplete=true
//   - Strict negative assertions: plain words, plain numbers, different sentences,
//     IBANs, distinct paths, and known values ALL stay VerdictDifferent.
func TestPoint1_MatchValueVerdictAndObjectIDFallthrough(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC)
	ksBase := NewKnownSet()
	ksBase.AddAnswer("prior_answer_id_99887766")
	ksBase.AddAnswer("user_alice_44556677")
	ksBase.AddInbound("inbound_req_77665544")
	ksBase.AddRecorded("rec-mock", "a1b2c3d4e5f60718293a4b5c")
	ksBase.AddRecorded("rec-mock", "iv_a1b2c3d4e5f60718293a4b5c")
	ksBase.AddRecorded("rec-mock", "550e8400-e29b-41d4-a716-446655440000")
	baseOpts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ksBase.FromOutside,
		IsKnownRecordedValue: ksBase.InRecordedSet,
	}

	// Build two realistic ASP.NET Core Identity v3 PasswordHash blobs (61 bytes,
	// prefix 0x01 0x00 0x00 0x00 -> Base64 "AQAAAA...").
	makeASPNetHash := func(seed byte) string {
		buf := make([]byte, 61)
		buf[0] = 0x01 // format marker v3
		buf[4] = 0x01 // PRF HMACSHA256
		buf[8] = 0x27
		buf[9] = 0x10 // 10000 iterations
		buf[12] = 0x10
		for i := 13; i < len(buf); i++ {
			buf[i] = byte((int(seed)*31 + i*17) & 0xff)
		}
		return base64.StdEncoding.EncodeToString(buf)
	}
	aspnetHash1 := makeASPNetHash(1)
	aspnetHash2 := makeASPNetHash(9)
	require.True(t, strings.HasPrefix(aspnetHash1, "AQAAAA"))
	require.True(t, strings.HasPrefix(aspnetHash2, "AQAAAA"))

	t.Run("24_hex_objectid_fallthrough_nonce_vs_jid_vs_fresh_vs_half_stale", func(t *testing.T) {
		// Random 24-hex whose first 8 hex bytes are NOT near 2026-12-23/24.
		hex24Rec := "a1b2c3d4e5f60718293a4b5c"
		hex24Live := "9f8e7d6c5b4a3210fedcba98"

		// AES-GCM 12-byte hex nonce in "nonce" field: falls through ObjectID
		// clock check to plain HexID -> VerdictAppMinted (and MatchFieldValue ok=true)!
		v, k, reason := MatchFieldValueVerdict("nonce", hex24Rec, hex24Live, baseOpts)
		require.Equal(t, VerdictAppMinted, v, "24-hex AES-GCM nonce must be VerdictAppMinted (reason=%q)", reason)
		require.Equal(t, KindHexID, k)
		require.Empty(t, reason)
		mk, ok := MatchFieldValue("nonce", hex24Rec, hex24Live, baseOpts)
		require.True(t, ok)
		require.Equal(t, KindHexID, mk)

		// Wrapped 24-hex non-clock nonce in "nonce" field also passes as KindPrefixedID.
		v, k, _ = MatchFieldValueVerdict("nonce", "iv_"+hex24Rec, "iv_"+hex24Live, baseOpts)
		require.Equal(t, VerdictAppMinted, v)
		require.Equal(t, KindPrefixedID, k)

		// Sidekiq 24-hex jid in "jid" field: legacy MatchFieldValue stays false,
		// MatchFieldValueVerdict returns VerdictUnclear.
		_, ok = MatchFieldValue("jid", hex24Rec, hex24Live, baseOpts)
		require.False(t, ok, "legacy MatchFieldValue must stay false for jid")
		v, k, reason = MatchFieldValueVerdict("jid", hex24Rec, hex24Live, baseOpts)
		require.Equal(t, VerdictUnclear, v)
		require.Equal(t, KindNone, k)
		require.NotEmpty(t, reason)

		// Fresh Mongo ObjectIDs near RecordedAt/Now still return VerdictAppMinted + KindObjectID.
		freshRec := makeTestObjectID(recAt, "bcf86cd799439011")
		freshLive := makeTestObjectID(now, "d4e5f60718293a4b")
		ksBase.AddRecorded("rec-mock", freshRec)
		v, k, _ = MatchFieldValueVerdict("_id", freshRec, freshLive, baseOpts)
		require.Equal(t, VerdictAppMinted, v)
		require.Equal(t, KindObjectID, k)

		// Half-fresh / half-stale ObjectID (one near clock, one old):
		// legacy MatchFieldValue stays false, MatchFieldValueVerdict returns
		// VerdictUnclear when unknown (default fallback is UNCLEAR) and
		// VerdictDifferent when the stale ID is known.
		v, k, _ = MatchFieldValueVerdict("nonce", freshRec, "507f1f77bcf86cd799439011", baseOpts)
		require.Equal(t, VerdictUnclear, v)
		require.Equal(t, KindNone, k)
		_, ok = MatchFieldValue("nonce", freshRec, "507f1f77bcf86cd799439011", baseOpts)
		require.False(t, ok)

		ksStale := NewKnownSet()
		ksStale.AddAnswer("507f1f77bcf86cd799439011")
		staleKnownOpts := baseOpts
		staleKnownOpts.IsKnownValue = ksStale.FromOutside
		staleKnownOpts.IsKnownRecordedValue = ksStale.InRecordedSet
		v, k, _ = MatchFieldValueVerdict("nonce", freshRec, "507f1f77bcf86cd799439011", staleKnownOpts)
		require.Equal(t, VerdictDifferent, v)
		require.Equal(t, KindNone, k)
	})

	t.Run("verdict_unclear_framework_values_and_embedded_text", func(t *testing.T) {
		unclearCases := []struct {
			name  string
			field string
			rec   string
			live  string
			opts  Options
		}{
			{
				name:  "bcrypt_encrypted_password",
				field: "encrypted_password",
				rec:   "$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy",
				live:  "$2a$10$9xK2mP7vN4qT8wB1cF5hJ3zQ2wE4rT6yU8iO0pA1sD2fG3hJ4kL5m",
				opts:  baseOpts,
			},
			{
				name:  "django_pbkdf2_sha256",
				field: "password",
				rec:   "pbkdf2_sha256$720000$aBcDeFgHiJkL$9kP2xR7vN4qT8wB1cF5hJ3zQ2wE4rT6yU8iO0pA1sD0=",
				live:  "pbkdf2_sha256$720000$xYzWvUtSrQpO$8nQ3yS6wM5rU9xC2dG6jK4aR3xF5sU7zV9jP1qB2tE0=",
				opts:  baseOpts,
			},
			{
				name:  "argon2id_password_hash",
				field: "password_hash",
				rec:   "$argon2id$v=19$m=65536,t=3,p=4$c29tZXNhbHQ$RdescudvJCsgt3ub+b+dWRWJTmaaJObG",
				live:  "$argon2id$v=19$m=65536,t=3,p=4$b3RoZXJzYWx0$X9fQ2LmB7tRw3ZpNc8VdYhJ4sGuEaKqT",
				opts:  baseOpts,
			},
			{
				name:  "aspnet_identity_password_hash",
				field: "PasswordHash",
				rec:   aspnetHash1,
				live:  aspnetHash2,
				opts:  baseOpts,
			},
			{
				name:  "django_session_key",
				field: "session_key",
				rec:   "4x9k2m7p8q3r5t1w6y0z2a4b6c8d9e1f",
				live:  "9z8y7x6w5v4u3t2s1r0q9p8o7n6m5l4k",
				opts:  baseOpts,
			},
			{
				name:  "laravel_session_id",
				field: "id",
				rec:   "K9mP2xR7vN4qT8wB1cF5hJ3zQ2wE4rT6yU8iO0pA",
				live:  "L8nQ3yS6wM5rU9xC2dG6jK4aR3xF5sU7zV9jP1qB",
				opts:  baseOpts,
			},
			{
				name:  "prisma_cuid_in_id",
				field: "id",
				rec:   "clx9k2m4p000008l5a1b2c3d4",
				live:  "clx9k2m4p000108l5e6f7g8h9",
				opts:  baseOpts,
			},
			{
				name:  "nanoid_in_id",
				field: "id",
				rec:   "V1StGXR8_Z5jdHi6B-myT",
				live:  "K8PqM2W9_A4kcFj7C-nzR",
				opts:  baseOpts,
			},
			{
				name:  "rails_active_storage_key",
				field: "key",
				rec:   "a1b2c3d4e5f6g7h8i9j0k1l2m3n4",
				live:  "z9y8x7w6v5u4t3s2r1q0p9o8n7m6",
				opts:  baseOpts,
			},
			{
				name:  "mybatis_plus_19digit_snowflake_in_id",
				field: "id",
				rec:   "1738921048192045056",
				live:  "1738921048192049999",
				opts:  baseOpts,
			},
			{
				name:  "hibernate_uuid_hex_in_id",
				field: "id",
				rec:   "402881e59a3c2b1f019b4a2c1d3e0000",
				live:  "402881e59a3c2f07019b4a300a9c0000",
				opts:  baseOpts,
			},
			{
				name:  "payu_hash_over_changing_value",
				field: "hash",
				rec:   "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
				live:  "2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae",
				opts:  baseOpts,
			},
			{
				name:  "password_reset_link_in_mail_body",
				field: "body",
				rec:   "Click https://app.example.com/reset?token=abc123def to reset",
				live:  "Click https://app.example.com/reset?token=xyz987uvw to reset",
				opts:  baseOpts,
			},
			{
				name:  "otp_code_in_sms_text",
				field: "message",
				rec:   "Your code is 482910",
				live:  "Your code is 739104",
				opts:  baseOpts,
			},
			{
				name:  "generated_pod_worker_id",
				field: "worker",
				rec:   "gen1234@pod-abc",
				live:  "gen5678@pod-xyz",
				opts:  baseOpts,
			},
			{
				name:  "generated_at_compound_right_side_digits",
				field: "worker",
				rec:   "worker_alpha@pid12345",
				live:  "worker_beta@pid67890",
				opts:  baseOpts,
			},
			{
				name:  "json_job_payload_with_new_jid",
				field: "payload",
				rec:   `{"job":"send_email","jid":"a1b2c3d4e5f60718293a4b5c","user":"alice"}`,
				live:  `{"job":"send_email","jid":"9f8e7d6c5b4a3210fedcba98","user":"alice"}`,
				opts:  baseOpts,
			},
			{
				name:  "missing_recorded_at_timestamp",
				field: "created_at",
				rec:   "2026-12-23T10:00:05Z",
				live:  "2026-12-24T02:00:05Z",
				opts:  Options{Now: now, IsKnownValue: ksBase.FromOutside, IsKnownRecordedValue: ksBase.InRecordedSet},
			},
			{
				name:  "index_incomplete_unknown_token",
				field: "custom_ref",
				rec:   "tok_abc123def",
				live:  "tok_xyz987uvw",
				opts:  Options{RecordedAt: recAt, Now: now, IndexIncomplete: true, IsKnownValue: ksBase.FromOutside, IsKnownRecordedValue: ksBase.InRecordedSet},
			},
		}

		for _, tc := range unclearCases {
			ksBase.AddRecorded("rec-"+tc.name, tc.rec)
		}

		for _, tc := range unclearCases {
			t.Run(tc.name, func(t *testing.T) {
				// Legacy MatchFieldValue MUST remain false (ok=true ONLY for VerdictAppMinted).
				_, ok := MatchFieldValue(tc.field, tc.rec, tc.live, tc.opts)
				require.False(t, ok, "legacy MatchFieldValue must stay false for %s", tc.name)

				v, k, reason := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, tc.opts)
				require.Equal(t, VerdictUnclear, v, "expected VerdictUnclear for %s (got %s, reason=%q)", tc.name, v, reason)
				require.Equal(t, KindNone, k)
				require.NotEmpty(t, reason)
				// Reason must be non-secret (never echo password hashes or tokens).
				require.NotContains(t, reason, tc.rec)
				require.NotContains(t, reason, tc.live)
			})
		}

		// Verify exact reasons for missing RecordedAt and IndexIncomplete.
		v, _, reason := MatchFieldValueVerdict("created_at", "2026-12-23T10:00:05Z", "2026-12-24T02:00:05Z", Options{Now: now})
		require.Equal(t, VerdictUnclear, v)
		require.Equal(t, "recording has no request time", reason)

		v, _, reason = MatchFieldValueVerdict("custom_ref", "tok_abc123def", "tok_xyz987uvw", Options{RecordedAt: recAt, Now: now, IndexIncomplete: true})
		require.Equal(t, VerdictUnclear, v)
		require.Equal(t, "origin index is incomplete", reason)
	})

	t.Run("plain_words_numbers_sentences_ibans_paths_and_known_values_stay_different", func(t *testing.T) {
		ks := NewKnownSet()
		ks.AddAnswer("9z8y7x6w5v4u3t2s1r0q9p8o7n6m5l4k")
		ks.AddInbound("xyz987uvw")
		ks.AddInbound("739104")
		knownOpts := Options{
			RecordedAt:           recAt,
			Now:                  now,
			IsKnownValue:         ks.ContainsSharedOrInbound,
			IsKnownRecordedValue: ks.ContainsAny,
		}
		incompleteOpts := Options{
			RecordedAt:      recAt,
			Now:             now,
			IndexIncomplete: true,
		}

		diffCases := []struct {
			name  string
			field string
			rec   string
			live  string
			opts  Options
		}{
			{"currency_words", "currency", "USD", "EUR", baseOpts},
			{"currency_words_incomplete", "currency", "USD", "EUR", incompleteOpts},
			{"status_words", "status", "paid", "refunded", baseOpts},
			{"status_words_incomplete", "status", "paid", "refunded", incompleteOpts},
			{"booleans", "enabled", "true", "false", baseOpts},
			{"enums", "state", "active", "inactive", baseOpts},
			{"human_names", "name", "Alice", "Bob", baseOpts},
			{"plain_integers", "amount", "100", "250", baseOpts},
			{"plain_integers_incomplete", "amount", "100", "250", incompleteOpts},
			{"plain_decimals", "rate", "3.14", "2.71", baseOpts},
			{"plain_signed_int", "delta", "-1", "5", baseOpts},
			{"http_status_codes", "status", "200", "404", baseOpts},
			{"valid_ibans", "iban", "DE89370400440532013000", "DE75512108001245126199", baseOpts},
			{"different_sentences", "message", "Welcome to Acme", "Account suspended", baseOpts},
			{"different_sentences_incomplete", "message", "Welcome to Acme", "Account suspended", incompleteOpts},
			{"different_names_in_greeting", "message", "Hello Alice", "Hello Bob", baseOpts},
			{"different_emails", "email", "alice@example.com", "bob@example.com", baseOpts},
			{"different_user_in_json_job", "payload", `{"job":"send_email","user":"alice"}`, `{"job":"send_email","user":"bob"}`, baseOpts},
			{"known_session_key", "session_key", "4x9k2m7p8q3r5t1w6y0z2a4b6c8d9e1f", "9z8y7x6w5v4u3t2s1r0q9p8o7n6m5l4k", knownOpts},
			{"known_embedded_reset_token", "body", "Click https://app.example.com/reset?token=abc123def to reset", "Click https://app.example.com/reset?token=xyz987uvw to reset", knownOpts},
			{"known_embedded_otp_code", "message", "Your code is 482910", "Your code is 739104", knownOpts},
			{"seen_clear_blocks_unclear", "session_key", "4x9k2m7p8q3r5t1w6y0z2a4b6c8d9e1f", "8a7b6c5d4e3f2a1b0c9d8e7f6a5b4c3d", Options{RecordedAt: recAt, Now: now, SeenClear: func(v string) bool { return v == "8a7b6c5d4e3f2a1b0c9d8e7f6a5b4c3d" }}},
			{"rec_clear_count_gt1_blocks_unclear", "custom_ref", "ref_4x9k2m7p", "ref_8a7b6c5d", Options{RecordedAt: recAt, Now: now, RecClearCount: func(string) int { return 2 }}},
			{"equal_values", "id", "same-value", "same-value", baseOpts},
			{"empty_value", "id", "", "abc123def456", baseOpts},
		}

		for _, tc := range diffCases {
			t.Run(tc.name, func(t *testing.T) {
				v, k, _ := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, tc.opts)
				require.Equal(t, VerdictDifferent, v, "expected VerdictDifferent for %s (%q vs %q)", tc.name, tc.rec, tc.live)
				require.Equal(t, KindNone, k)
			})
		}
	})

	t.Run("recognized_classes_and_credential_rotation_return_app_minted", func(t *testing.T) {
		v, k, reason := MatchFieldValueVerdict("id", "550e8400-e29b-41d4-a716-446655440000", "661f9511-f3ac-42e5-b827-557766551111", baseOpts)
		require.Equal(t, VerdictAppMinted, v)
		require.Equal(t, KindUUID, k)
		require.Empty(t, reason)

		ks := NewKnownSet()
		ks.AddAnswer("tok_rot_9f2K7pQxV3nB6mL1")
		ks.AddAnswer("tok_rot_4tR8mWzL0cY5hJ2d")
		rotOpts := Options{
			RecordedAt:           recAt,
			Now:                  now,
			IsKnownValue:         ks.ContainsSharedOrInbound,
			IsKnownRecordedValue: ks.ContainsAny,
			IsCredentialRotation: func(r, l string) bool {
				return r == "tok_rot_9f2K7pQxV3nB6mL1" && l == "tok_rot_4tR8mWzL0cY5hJ2d"
			},
		}
		v, k, reason = MatchFieldValueVerdict("access_token", "tok_rot_9f2K7pQxV3nB6mL1", "tok_rot_4tR8mWzL0cY5hJ2d", rotOpts)
		require.Equal(t, VerdictAppMinted, v)
		require.NotEqual(t, KindNone, k)
		require.Empty(t, reason)
	})
}

// TestPoint4_SlowRecordedCallTimestamps covers Point 4:
// A timestamp captured before a slow recorded call finished (negative recOffset,
// e.g. LiteLLM startTime 25s before INSERT) accepts any liveOffset in
// [recOffset - tol, +tol] (replay faster than recording, never slower), while
// future offsets (expiry/TTLs) keep strict ±10s tolerance.
func TestPoint4_SlowRecordedCallTimestamps(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC)
	// LiteLLM startTime: recorded at -25s before INSERT.
	recMinus25s := recAt.Add(-25 * time.Second).Format(time.RFC3339)
	recPlus1h := recAt.Add(3600 * time.Second).Format(time.RFC3339)
	ks := NewKnownSet()
	ks.AddAnswer("prior_answer_ts_99887766")
	ks.AddInbound("inbound_req_ts_77665544")
	ks.AddRecorded("rec-mock", recMinus25s)
	ks.AddRecorded("rec-mock", recPlus1h)
	opts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ks.FromOutside,
		IsKnownRecordedValue: ks.InRecordedSet,
	}

	// -25s -> 0s (mocked dependency finished instantly): ACCEPTED (VerdictAppMinted).
	live0s := now.Format(time.RFC3339)
	require.True(t, MatchTimestamp(recMinus25s, live0s, opts))
	v, k, reason := MatchFieldValueVerdict("startTime", recMinus25s, live0s, opts)
	require.Equal(t, VerdictAppMinted, v)
	require.Equal(t, KindTimestamp, k)
	require.Empty(t, reason)

	// -25s -> -10s (replay faster than recording): ACCEPTED (VerdictAppMinted).
	liveMinus10s := now.Add(-10 * time.Second).Format(time.RFC3339)
	require.True(t, MatchTimestamp(recMinus25s, liveMinus10s, opts))
	v, k, _ = MatchFieldValueVerdict("startTime", recMinus25s, liveMinus10s, opts)
	require.Equal(t, VerdictAppMinted, v)
	require.Equal(t, KindTimestamp, k)

	// -25s -> -40s (replay slower than recording beyond 10s tol):
	// MatchTimestamp returns false, and Verdict is VerdictUnclear (non-known
	// dates/times that do not fit MatchTimestamp return UNCLEAR).
	liveMinus40s := now.Add(-40 * time.Second).Format(time.RFC3339)
	require.False(t, MatchTimestamp(recMinus25s, liveMinus40s, opts))
	v, k, _ = MatchFieldValueVerdict("startTime", recMinus25s, liveMinus40s, opts)
	require.Equal(t, VerdictUnclear, v)
	require.Equal(t, KindNone, k)

	// Future expiry +3600s -> +7200s (changed TTL): MatchTimestamp returns false,
	// Verdict is VerdictUnclear.
	livePlus2h := now.Add(7200 * time.Second).Format(time.RFC3339)
	require.False(t, MatchTimestamp(recPlus1h, livePlus2h, opts))
	v, k, _ = MatchFieldValueVerdict("expires_at", recPlus1h, livePlus2h, opts)
	require.Equal(t, VerdictUnclear, v)
	require.Equal(t, KindNone, k)

	// Future expiry +3600s -> +3605s (within 10s tol): ACCEPTED (VerdictAppMinted).
	livePlus1h5s := now.Add(3605 * time.Second).Format(time.RFC3339)
	require.True(t, MatchTimestamp(recPlus1h, livePlus1h5s, opts))
	v, k, _ = MatchFieldValueVerdict("expires_at", recPlus1h, livePlus1h5s, opts)
	require.Equal(t, VerdictAppMinted, v)
	require.Equal(t, KindTimestamp, k)
}

// TestFallbackUnclear_UnrecognizedValuesAndOneMillionNanoidID verifies that:
//   - Unrecognized changing values (HTML emails, JSON text, prefixed IDs,
//     short codes, base64 JSON / JWT with fresh IDs) return VerdictUnclear
//   - Known values embedded inside each of those shapes still return VerdictDifferent
//   - 1,000,000 random nanoid(21) pairs in field "id" through MatchFieldValueVerdict
//     yield 0 VerdictDifferent.
func TestFallbackUnclear_UnrecognizedValuesAndOneMillionNanoidID(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)
	baseOpts := Options{RecordedAt: recAt, Now: now}

	// Build reusable HTML > 16 KiB padding (~24 KiB email template).
	htmlPad := strings.Repeat(`<div class="section"><p>Thank you for using Acme Workspace.</p></div>`, 360)
	require.Greater(t, len(htmlPad), MaxJWTLen)

	// Case 6 fixtures: Base64 JSON with a new order id, and JWT with a new user id in sub.
	newOrderB64Rec := base64.StdEncoding.EncodeToString([]byte(`{"orderId":"ord_9f2K7pQxV3nB6mL1","tenant":"acme"}`))
	newOrderB64Live := base64.StdEncoding.EncodeToString([]byte(`{"orderId":"ord_4tR8mWzL0cY5hJ2d","tenant":"acme"}`))
	knownOrderB64Live := base64.StdEncoding.EncodeToString([]byte(`{"orderId":"ord_known_answer_9999","tenant":"acme"}`))

	jwtSubRec := makeTestJWT(t, map[string]any{"sub": "550e8400-e29b-41d4-a716-446655440001", "role": "member", "iat": 1798020000}, 64)
	jwtSubLive := makeTestJWT(t, map[string]any{"sub": "661f9511-f3ac-42e5-b827-557766550002", "role": "member", "iat": 1798077600}, 64)
	jwtSubKnown := makeTestJWT(t, map[string]any{"sub": "772a0622-04bd-43f6-a938-668877660003", "role": "member", "iat": 1798077600}, 64)

	ks := NewKnownSet()
	ks.AddAnswer("tok_known_nanoid_9999")
	ks.AddAnswer("knownResetTok999")
	ks.AddAnswer("ord_known_nested_9999")
	ks.AddAnswer("ORD-1766570499999")
	ks.AddAnswer("K9X9Z9")
	ks.AddAnswer("ord_known_answer_9999")
	ks.AddAnswer("772a0622-04bd-43f6-a938-668877660003")
	ks.Freeze()

	knownOpts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ks.FromOutside,
		IsKnownRecordedValue: ks.InRecordedSet,
	}

	sixCases := []struct {
		name      string
		field     string
		rec       string
		live      string
		knownLive string
	}{
		{
			name:      "1_nanoid_21_in_id_column_single_digit",
			field:     "id",
			rec:       "abCdefGhIjKlMnOpQrS1u",
			live:      "zyXwvUtSrQpOnMlKjIh2g",
			knownLive: "tok_known_nanoid_9999",
		},
		{
			name:      "2a_password_reset_mail_repeated_link_3x",
			field:     "html",
			rec:       `<p>Reset: <a href="https://app.example.com/reset?token=recTok111aaa">https://app.example.com/reset?token=recTok111aaa</a></p><p>Link: https://app.example.com/reset?token=recTok111aaa</p>`,
			live:      `<p>Reset: <a href="https://app.example.com/reset?token=liveTok222bbb">https://app.example.com/reset?token=liveTok222bbb</a></p><p>Link: https://app.example.com/reset?token=liveTok222bbb</p>`,
			knownLive: `<p>Reset: <a href="https://app.example.com/reset?token=knownResetTok999">https://app.example.com/reset?token=knownResetTok999</a></p><p>Link: https://app.example.com/reset?token=knownResetTok999</p>`,
		},
		{
			name:      "2b_password_reset_mail_html_over_16KiB",
			field:     "html",
			rec:       `<html><body>` + htmlPad + `<a href="https://app.example.com/reset?token=recTok111aaa">Reset</a><p>https://app.example.com/reset?token=recTok111aaa</p></body></html>`,
			live:      `<html><body>` + htmlPad + `<a href="https://app.example.com/reset?token=liveTok222bbb">Reset</a><p>https://app.example.com/reset?token=liveTok222bbb</p></body></html>`,
			knownLive: `<html><body>` + htmlPad + `<a href="https://app.example.com/reset?token=knownResetTok999">Reset</a><p>https://app.example.com/reset?token=knownResetTok999</p></body></html>`,
		},
		{
			name:      "3_nested_event_json_as_text",
			field:     "payload",
			rec:       `{"eventId":"ev_9f2K7pQxV3","data":{"orderId":"ord_1111aaaa2222","status":"created"}}`,
			live:      `{"eventId":"ev_4tR8mWzL0c","data":{"orderId":"ord_3333cccc4444","status":"created"}}`,
			knownLive: `{"eventId":"ev_4tR8mWzL0c","data":{"orderId":"ord_known_nested_9999","status":"created"}}`,
		},
		{
			name:      "4_ord_prefix_plus_epoch_ms",
			field:     "order_no",
			rec:       "ORD-1766570400123",
			live:      "ORD-1766570405999",
			knownLive: "ORD-1766570499999",
		},
		{
			name:      "5_short_invite_referral_codes_under_12_chars",
			field:     "referral_code",
			rec:       "K7X9P2",
			live:      "M4R8Q1",
			knownLive: "K9X9Z9",
		},
		{
			name:      "6a_base64_json_with_new_order_id",
			field:     "cursor",
			rec:       newOrderB64Rec,
			live:      newOrderB64Live,
			knownLive: knownOrderB64Live,
		},
		{
			name:      "6b_jwt_with_new_user_id_in_sub",
			field:     "token",
			rec:       jwtSubRec,
			live:      jwtSubLive,
			knownLive: jwtSubKnown,
		},
	}

	// Build a filled origin index holding prior answers AND every recorded
	// outgoing request itself so every VerdictUnclear row runs with a real index.
	filledKS := NewKnownSet()
	filledAns := NewKnownSet()
	filledAns.AddAnswerTokensFromText(`{"tenant":"acme","email":"alice@example.com","role":"member"}`)
	filledKS.MergeMockOriginAtStream(nil, filledAns, recAt.Add(-2*time.Second).UnixNano(), recAt.Add(-time.Second).UnixNano(), false)
	filledReq := NewKnownSet()
	for _, tc := range sixCases {
		filledReq.AddRequestScalar(tc.rec)
		filledReq.AddRequestTokensFromText(tc.rec)
	}
	filledKS.MergeMockOriginAtStream(filledReq, nil, recAt.UnixNano(), recAt.Add(5*time.Millisecond).UnixNano(), false)
	filledKS.Freeze()
	filledOpts := baseOpts
	filledOpts.IsKnownValue = filledKS.FromOutside
	filledOpts.IsKnownRecordedValue = filledKS.InRecordedSet
	filledOpts.WasAnsweredBefore = filledKS.AnsweredBefore

	for _, tc := range sixCases {
		t.Run(tc.name, func(t *testing.T) {
			v, k, reason := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, filledOpts)
			require.Equal(t, VerdictUnclear, v, "%s must return VerdictUnclear with filled index (got %s, reason=%q)", tc.name, v, reason)
			require.Equal(t, KindNone, k)
			require.NotEmpty(t, reason)

			vk, kk, _ := MatchFieldValueVerdict(tc.field, tc.rec, tc.knownLive, knownOpts)
			require.Equal(t, VerdictDifferent, vk, "%s must return VerdictDifferent when embedded value is KNOWN (got %s)", tc.name, vk)
			require.Equal(t, KindNone, kk)
		})
	}

	// Plain-word / plain-number changes inside nested JSON, Base64 JSON, and JWT stay VerdictDifferent.
	t.Run("plain_word_or_number_changes_inside_nested_json_b64_jwt_stay_different", func(t *testing.T) {
		v, _, _ := MatchFieldValueVerdict("payload",
			`{"eventId":"ev_1111aaaa","data":{"amount":100,"status":"paid"}}`,
			`{"eventId":"ev_2222bbbb","data":{"amount":250,"status":"paid"}}`,
			filledOpts)
		require.Equal(t, VerdictDifferent, v)

		b64Alice := base64.StdEncoding.EncodeToString([]byte(`{"user":"alice","role":"viewer"}`))
		b64Bob := base64.StdEncoding.EncodeToString([]byte(`{"user":"bob","role":"admin"}`))
		v, _, _ = MatchFieldValueVerdict("cursor", b64Alice, b64Bob, filledOpts)
		require.Equal(t, VerdictDifferent, v)

		jwtAlice := makeTestJWT(t, map[string]any{"sub": "alice", "role": "viewer", "iat": 1798020000}, 64)
		jwtBob := makeTestJWT(t, map[string]any{"sub": "bob", "role": "viewer", "iat": 1798077600}, 64)
		v, _, _ = MatchFieldValueVerdict("token", jwtAlice, jwtBob, filledOpts)
		require.Equal(t, VerdictDifferent, v)
	})

	// 1,000,000 random nanoid(21) pairs in field "id" through MatchFieldValueVerdict
	// with a filled index: MUST NEVER return VerdictDifferent!
	t.Run("one_million_random_nanoid21_in_id_zero_different", func(t *testing.T) {
		if testing.Short() {
			t.Skip("skipping 1,000,000-pair nanoid(21) check under -short")
		}
		const N = 1_000_000
		const b64URLChars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
		rng := rand.New(rand.NewSource(122421))
		diffCount := 0
		var samples []string
		for i := 0; i < N; i++ {
			var a, b [21]byte
			for j := 0; j < 21; j++ {
				a[j] = b64URLChars[rng.Intn(64)]
				b[j] = b64URLChars[rng.Intn(64)]
			}
			as, bs := string(a[:]), string(b[:])
			if as == bs {
				continue
			}
			v, _, _ := MatchFieldValueVerdict("id", as, bs, filledOpts)
			if v == VerdictDifferent {
				diffCount++
				if len(samples) < 5 {
					samples = append(samples, as+"|"+bs)
				}
			}
		}
		t.Logf("RANDOM_1M_NANOID21_ID pairs=%d verdict_different=%d samples=%v", N, diffCount, samples)
		require.Zero(t, diffCount, "nanoid(21) in field id returned VerdictDifferent %d times (samples=%v)", diffCount, samples)
	})
}

// TestDatesAndTimesNonFitReturnUnclear verifies that non-known date/time pairs
// (e.g. end-of-day whereBetween and LocalDate.now().minusDays(30)) that do not
// fit MatchTimestamp return VerdictUnclear when unknown (with a filled index)
// and VerdictDifferent when KNOWN.
func TestDatesAndTimesNonFitReturnUnclear(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)
	reqKS := NewKnownSet()
	reqKS.AddAnswer("acme")
	reqKS.AddRequest("2026-12-23T23:59:59Z")
	reqKS.AddRequest("2026-11-23")
	reqKS.Freeze()
	opts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         reqKS.FromOutside,
		IsKnownRecordedValue: reqKS.InRecordedSet,
	}

	// End-of-day whereBetween: recorded at 10:00 (+14h ahead), replayed at 14:00 (+10h ahead).
	v, k, reason := MatchFieldValueVerdict("created_at", "2026-12-23T23:59:59Z", "2026-12-24T23:59:59Z", opts)
	require.Equal(t, VerdictUnclear, v, "end-of-day whereBetween must return VerdictUnclear (got %s, reason=%q)", v, reason)
	require.Equal(t, KindNone, k)
	require.False(t, MatchTimestamp("2026-12-23T23:59:59Z", "2026-12-24T23:59:59Z", opts))

	// LocalDate.now().minusDays(30): 2026-11-23 vs 2026-11-24.
	v, k, reason = MatchFieldValueVerdict("since_date", "2026-11-23", "2026-11-24", opts)
	require.Equal(t, VerdictUnclear, v, "minusDays(30) plain date must return VerdictUnclear (got %s, reason=%q)", v, reason)
	require.Equal(t, KindNone, k)
	require.False(t, MatchTimestamp("2026-11-23", "2026-11-24", opts))

	// Known dates (e.g. from inbound request) STILL return VerdictDifferent.
	ks := NewKnownSet()
	ks.AddInbound("2026-12-23T23:59:59Z")
	ks.AddInbound("2026-11-23")
	ks.Freeze()
	knownOpts := opts
	knownOpts.IsKnownValue = ks.FromOutside
	knownOpts.IsKnownRecordedValue = ks.InRecordedSet

	v, k, _ = MatchFieldValueVerdict("created_at", "2026-12-23T23:59:59Z", "2026-12-24T23:59:59Z", knownOpts)
	require.Equal(t, VerdictDifferent, v)
	require.Equal(t, KindNone, k)

	v, k, _ = MatchFieldValueVerdict("since_date", "2026-11-23", "2026-11-24", knownOpts)
	require.Equal(t, VerdictDifferent, v)
	require.Equal(t, KindNone, k)
}

// TestCreateListUse_AndStreamOverlap_KnownSet verifies KnownSet.AnsweredBefore:
//   - Create -> List -> Use: U1 minted in Test 1 INSERT (T+1s), returned by
//     Test 2 SELECT (T+10s), then sent in Test 2 payment POST (T+11s):
//   - Test 1 INSERT (RecordedAt=T+1s) -> VerdictAppMinted (and MatchValue=true)
//   - Test 2 payment POST (RecordedAt=T+11s) -> VerdictUnclear (and MatchValue=false)
//   - Stream overlap: SSE stream (T+0s..T+30s) returns U_stream, HTTP call at
//     T+5s sends U_stream -> VerdictUnclear (and MatchValue=false)
//   - Same-mock echo: POST (T+0s..T+10ms) sends U_post and echoes U_post in its
//     own response -> VerdictAppMinted (and MatchValue=true).
func TestCreateListUse_AndStreamOverlap_KnownSet(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	u1 := "a3f8c21e-9b4d-4e7a-8c1f-2d6e9a0b4c11"
	u2 := "b4f9d32f-8a3c-4f6b-9d2e-3e7f0b1c5d22"
	uStream := "c5a0e43a-7b2d-4e5c-a13f-4f8a1c2d6e33"
	uPostEcho := "d6b1f54b-6c1e-4d4d-b24a-5a9b2d3e7f44"

	ks := NewKnownSet()
	merge := func(reqVals, respVals []string, reqT, respT time.Time, isStream bool) {
		rq := NewKnownSet()
		for _, v := range reqVals {
			rq.AddRequest(v)
		}
		rs := NewKnownSet()
		for _, v := range respVals {
			rs.AddAnswer(v)
		}
		ks.MergeMockOriginAtStream(rq, rs, reqT.UnixNano(), respT.UnixNano(), isStream)
	}

	// Create -> List -> Use (non-streaming single-piece DB/HTTP answers)
	merge([]string{u1}, nil, t0.Add(1*time.Second), t0.Add(1*time.Second+5*time.Millisecond), false)   // Test 1 INSERT
	merge(nil, []string{u1}, t0.Add(10*time.Second), t0.Add(10*time.Second+5*time.Millisecond), false) // Test 2 SELECT
	merge([]string{u1}, nil, t0.Add(11*time.Second), t0.Add(11*time.Second+5*time.Millisecond), false) // Test 2 POST /pay

	// Real stream overlap (SSE open T+0s..T+30s; HTTP call at T+5s -> VerdictUnclear)
	merge(nil, []string{uStream}, t0, t0.Add(30*time.Second), true)
	merge([]string{uStream}, nil, t0.Add(5*time.Second), t0.Add(5*time.Second+5*time.Millisecond), false)

	// Single-piece long poll (SQS ReceiveMessage / HTTP long poll open T+0s..T+30s):
	// worker sends 3 look-alike messages at T+5s, T+6s, T+7s before the long poll ends -> VerdictAppMinted!
	uPoll1 := "e7c2a65c-7d2f-4e5e-935b-6b0c3e4f8a55"
	uPoll2 := "f8d3b76d-8e3a-4f6f-a46c-7c1d4f5a9b66"
	uPoll3 := "09e4c87e-9f4b-4a7a-b57d-8d2e5a6b0c77"
	merge(nil, []string{uPoll1, uPoll2, uPoll3}, t0, t0.Add(30*time.Second), false)
	merge([]string{uPoll1}, nil, t0.Add(5*time.Second), t0.Add(5*time.Second+5*time.Millisecond), false)
	merge([]string{uPoll2}, nil, t0.Add(6*time.Second), t0.Add(6*time.Second+5*time.Millisecond), false)
	merge([]string{uPoll3}, nil, t0.Add(7*time.Second), t0.Add(7*time.Second+5*time.Millisecond), false)

	// Same-mock echo (POST T+0s..T+10ms)
	merge([]string{uPostEcho}, []string{uPostEcho}, t0, t0.Add(10*time.Millisecond), false)

	ks.Freeze()

	baseOpts := Options{
		Now:                  now,
		IsKnownValue:         ks.FromOutside,
		IsKnownRecordedValue: ks.InRecordedSet,
		WasAnsweredBefore:    ks.AnsweredBefore,
	}

	// Test 1 INSERT at T+1s -> VerdictAppMinted.
	optsCreate := baseOpts
	optsCreate.RecordedAt = t0.Add(1 * time.Second)
	v, k, _ := MatchFieldValueVerdict("id", u1, u2, optsCreate)
	require.Equal(t, VerdictAppMinted, v)
	require.Equal(t, KindUUID, k)
	_, ok := MatchValue(u1, u2, optsCreate)
	require.True(t, ok)

	// Test 2 POST /pay at T+11s (after SELECT at T+10s) -> VerdictUnclear (NOT AppMinted!).
	optsUse := baseOpts
	optsUse.RecordedAt = t0.Add(11 * time.Second)
	v, k, reason := MatchFieldValueVerdict("order_id", u1, u2, optsUse)
	require.Equal(t, VerdictUnclear, v, "Create-List-Use must return VerdictUnclear (got %s, reason=%q)", v, reason)
	require.Equal(t, KindNone, k)
	_, ok = MatchValue(u1, u2, optsUse)
	require.False(t, ok, "legacy MatchValue must return false for Create-List-Use")

	// Stream overlap call at T+5s -> VerdictUnclear (NOT AppMinted!).
	optsStream := baseOpts
	optsStream.RecordedAt = t0.Add(5 * time.Second)
	v, k, reason = MatchFieldValueVerdict("event_id", uStream, u2, optsStream)
	require.Equal(t, VerdictUnclear, v, "in-flight stream overlap must return VerdictUnclear (got %s, reason=%q)", v, reason)
	require.Equal(t, KindNone, k)
	_, ok = MatchValue(uStream, u2, optsStream)
	require.False(t, ok, "legacy MatchValue must return false for stream overlap")

	// Same-mock echo POST at T+0s -> VerdictAppMinted!
	optsEcho := baseOpts
	optsEcho.RecordedAt = t0
	v, k, _ = MatchFieldValueVerdict("id", uPostEcho, u2, optsEcho)
	require.Equal(t, VerdictAppMinted, v)
	require.Equal(t, KindUUID, k)
	_, ok = MatchValue(uPostEcho, u2, optsEcho)
	require.True(t, ok)

	// Single-piece long poll (SQS ReceiveMessage / HTTP long poll open T+0s..T+30s)
	// ends AFTER the 3 look-alike sends at T+5s, T+6s, T+7s -> ALL 3 stay VerdictAppMinted!
	for i, uSent := range []string{uPoll1, uPoll2, uPoll3} {
		optsPoll := baseOpts
		optsPoll.RecordedAt = t0.Add(time.Duration(5+i) * time.Second)
		vp, kp, reasonP := MatchFieldValueVerdict("message_id", uSent, u2, optsPoll)
		require.Equal(t, VerdictAppMinted, vp, "long-poll send %d must stay VerdictAppMinted (got %s, reason=%q)", i+1, vp, reasonP)
		require.Equal(t, KindUUID, kp)
	}
}

func TestJWTAndBase64TokenSwap_SameEndpointAndAlgNoneRefused(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)
	makeJWT := func(hdrJSON, payJSON, sig string) string {
		h := base64.RawURLEncoding.EncodeToString([]byte(hdrJSON))
		p := base64.RawURLEncoding.EncodeToString([]byte(payJSON))
		return h + "." + p + "." + sig
	}
	hs256Hdr := `{"alg":"HS256","typ":"JWT"}`
	noneHdr := `{"alg":"none","typ":"JWT"}`
	sig1 := "aBcDeFgHiJkLmNoPqRsTuVwXyZ0123456789abcdef0"
	sig2 := "zYxWvUtSrQpOnMlKjIhGfEdCbA9876543210fedcba1"

	uTenantA := "2d8f4b1a-7c3e-4a91-8f2b-5e1c9a0d3b44"
	uTenantB := "7f1c9e3d-4a82-4b65-9c1d-8a3f2e7b6c99"

	t.Run("two_tenants_same_oauth_endpoint_jwt_swap_is_different", func(t *testing.T) {
		jwtA := makeJWT(hs256Hdr, `{"sub":"`+uTenantA+`","iat":1735000000,"exp":1735003600,"jti":"jti-a-1111"}`, sig1)
		jwtB := makeJWT(hs256Hdr, `{"sub":"`+uTenantB+`","iat":1735000100,"exp":1735003700,"jti":"jti-b-2222"}`, sig2)
		jwtARotated := makeJWT(hs256Hdr, `{"sub":"`+uTenantA+`","iat":1735000200,"exp":1735003800,"jti":"jti-a-3333"}`, sig2)

		ks := NewKnownSet()
		ks.AddTokenAnswer("http:POST:auth.svc:/oauth/token", jwtA)
		ks.AddTokenAnswer("http:POST:auth.svc:/oauth/token", jwtB)
		ks.AddTokenAnswer("http:POST:auth.svc:/oauth/token", jwtARotated)
		ks.AddAnswerTokensFromText(jwtA)
		ks.AddAnswerTokensFromText(jwtB)
		ks.AddAnswerTokensFromText(jwtARotated)
		ks.Freeze()

		opts := Options{
			RecordedAt:           recAt,
			Now:                  now,
			IsKnownValue:         ks.FromOutside,
			IsKnownRecordedValue: ks.InRecordedSet,
			IsCredentialRotation: ks.SameTokenAnswerOrigin,
		}
		require.True(t, ks.SameTokenAnswerOrigin(jwtA, jwtB))

		// Swapping Tenant A's JWT with Tenant B's JWT from the same /oauth/token MUST be VerdictDifferent.
		v, k, _ := MatchFieldValueVerdict("access_token", jwtA, jwtB, opts)
		require.Equal(t, VerdictDifferent, v, "cross-tenant JWT swap from same /oauth/token must be VerdictDifferent")
		require.Equal(t, KindNone, k)

		// Same tenant rotated JWT (same sub, rotated iat/exp/jti) from same /oauth/token stays VerdictAppMinted.
		vRot, kRot, _ := MatchFieldValueVerdict("access_token", jwtA, jwtARotated, opts)
		require.Equal(t, VerdictAppMinted, vRot, "same-tenant rotated JWT must stay VerdictAppMinted")
		require.Equal(t, KindJWT, kRot)
	})

	t.Run("two_tenants_same_oauth_endpoint_base64_json_token_swap_is_different", func(t *testing.T) {
		tokA := base64.StdEncoding.EncodeToString([]byte(`{"sub":"` + uTenantA + `","iat":1735000000,"jti":"tok-a-1"}`))
		tokB := base64.StdEncoding.EncodeToString([]byte(`{"sub":"` + uTenantB + `","iat":1735000100,"jti":"tok-b-2"}`))

		ks := NewKnownSet()
		ks.AddTokenAnswer("http:POST:auth.svc:/oauth/token", tokA)
		ks.AddTokenAnswer("http:POST:auth.svc:/oauth/token", tokB)
		ks.AddAnswerTokensFromText(tokA)
		ks.AddAnswerTokensFromText(tokB)
		ks.Freeze()

		opts := Options{
			RecordedAt:           recAt,
			Now:                  now,
			IsKnownValue:         ks.FromOutside,
			IsKnownRecordedValue: ks.InRecordedSet,
			IsCredentialRotation: ks.SameTokenAnswerOrigin,
		}
		v, k, _ := MatchFieldValueVerdict("access_token", tokA, tokB, opts)
		require.Equal(t, VerdictDifferent, v, "cross-tenant base64 JSON token swap must be VerdictDifferent")
		require.Equal(t, KindNone, k)
	})

	t.Run("hs256_vs_alg_none_and_short_sig_jwt_refused", func(t *testing.T) {
		opts := Options{RecordedAt: recAt, Now: now}

		jwtSigned := makeJWT(hs256Hdr, `{"sub":"alice","role":"viewer","iat":1735000000}`, sig1)
		jwtAlgNoneChanged := makeJWT(noneHdr, `{"sub":"bob","role":"admin","iat":1735000000}`, "")
		jwtAlgNoneSameClaims := makeJWT(noneHdr, `{"sub":"alice","role":"viewer","iat":1735000000}`, "")

		v1, _, _ := MatchFieldValueVerdict("authorization", jwtSigned, jwtAlgNoneChanged, opts)
		require.Equal(t, VerdictDifferent, v1, "HS256 vs alg:none with changed role/sub must be VerdictDifferent")

		v2, _, _ := MatchFieldValueVerdict("authorization", jwtSigned, jwtAlgNoneSameClaims, opts)
		require.Equal(t, VerdictDifferent, v2, "HS256 vs alg:none header downgrade must be VerdictDifferent")

		// Both sides short-sig (<16 chars) with KNOWN UUID sub swapped.
		ks := NewKnownSet()
		ks.AddAnswerTokensFromText(uTenantA)
		ks.AddAnswerTokensFromText(uTenantB)
		ks.Freeze()
		optsKnown := Options{
			RecordedAt:           recAt,
			Now:                  now,
			IsKnownValue:         ks.FromOutside,
			IsKnownRecordedValue: ks.InRecordedSet,
		}
		shortA := makeJWT(hs256Hdr, `{"sub":"`+uTenantA+`","iat":1735000000}`, "shortSig1")
		shortB := makeJWT(hs256Hdr, `{"sub":"`+uTenantB+`","iat":1735000100}`, "shortSig2")
		v3, _, _ := MatchFieldValueVerdict("token", shortA, shortB, optsKnown)
		require.Equal(t, VerdictDifferent, v3, "short-sig JWT with KNOWN sub swap must be VerdictDifferent")
	})

	t.Run("short_base64_json_under_16_chars_diff_is_different", func(t *testing.T) {
		opts := Options{RecordedAt: recAt, Now: now}
		b1 := base64.StdEncoding.EncodeToString([]byte(`{"id":1}`))     // len 12
		b2 := base64.StdEncoding.EncodeToString([]byte(`{"id":2}`))     // len 12
		b3 := base64.StdEncoding.EncodeToString([]byte(`{"id":10000}`)) // len 16
		require.Len(t, b1, 12)
		require.Len(t, b3, 16)
		v, _, _ := MatchFieldValueVerdict("cursor", b1, b2, opts)
		require.Equal(t, VerdictDifferent, v, "short base64 JSON with numeric id change must be VerdictDifferent")
		vMixed, _, _ := MatchFieldValueVerdict("cursor", b1, b3, opts)
		require.Equal(t, VerdictDifferent, vMixed, "mixed-length short/normal base64 JSON with numeric id change must be VerdictDifferent")
	})
}

func TestLikeWithLike_FilledIndex_SixCasesUnnamedJWTAndPercent40(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)

	makeJWT := func(payJSON, sig string) string {
		h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
		p := base64.RawURLEncoding.EncodeToString([]byte(payJSON))
		return h + "." + p + "." + sig
	}
	sig1 := "aBcDeFgHiJkLmNoPqRsTuVwXyZ0123456789abcdef0"
	sig2 := "zYxWvUtSrQpOnMlKjIhGfEdCbA9876543210fedcba1"

	uSubKnown := "2d8f4b1a-7c3e-4a91-8f2b-5e1c9a0d3b44"
	uOtherKnown := "7f1c9e3d-4a82-4b65-9c1d-8a3f2e7b6c99"
	uFresh1 := "3a7c9e1b-5d2f-4a88-9c1e-6f2a8b4d0e11"
	uFresh2 := "8b4d0e2c-6e3a-4b99-a2d3-7a3b9c5e1f22"

	// Recorded values for all 6 cases + unnamed JWT + repeated %40 mail link.
	pad := strings.Repeat("<p>Welcome to Acme workspace notifications.</p>\n", 500) // > 20 KiB
	recMail := "<html><body>" + pad +
		`<a href="https://app.acme.test/reset-password/rst_9fK2mP7xQ1?email=alice%40example.com">Reset</a>` +
		`<a href="https://app.acme.test/reset-password/rst_9fK2mP7xQ1?email=alice%40example.com">Link</a>` +
		`<a href="https://app.acme.test/reset-password/rst_9fK2mP7xQ1?email=alice%40example.com">Alt</a></body></html>`
	liveMail := "<html><body>" + pad +
		`<a href="https://app.acme.test/reset-password/rst_3nV8wL4cZ9?email=alice%40example.com">Reset</a>` +
		`<a href="https://app.acme.test/reset-password/rst_3nV8wL4cZ9?email=alice%40example.com">Link</a>` +
		`<a href="https://app.acme.test/reset-password/rst_3nV8wL4cZ9?email=alice%40example.com">Alt</a></body></html>`
	liveMailWrongEmail := "<html><body>" + pad +
		`<a href="https://app.acme.test/reset-password/rst_3nV8wL4cZ9?email=bob%40example.com">Reset</a>` +
		`<a href="https://app.acme.test/reset-password/rst_3nV8wL4cZ9?email=bob%40example.com">Link</a>` +
		`<a href="https://app.acme.test/reset-password/rst_3nV8wL4cZ9?email=bob%40example.com">Alt</a></body></html>`

	recJSONText := `{"tenant":"acme","event":"order.created","order_id":"ord_9fK2mP7x"}`
	liveJSONText := `{"tenant":"acme","event":"order.created","order_id":"ord_3nV8wL4c"}`

	recB64 := base64.StdEncoding.EncodeToString([]byte(`{"orderId":"` + uFresh1 + `","tenant":"acme"}`))
	liveB64 := base64.StdEncoding.EncodeToString([]byte(`{"orderId":"` + uFresh2 + `","tenant":"acme"}`))
	liveB64WrongTenant := base64.StdEncoding.EncodeToString([]byte(`{"orderId":"` + uFresh2 + `","tenant":"globex"}`))

	recJWTNewSub := makeJWT(`{"sub":"`+uFresh1+`","tenant":"acme","iat":1735000000,"exp":1735003600}`, sig1)
	liveJWTNewSub := makeJWT(`{"sub":"`+uFresh2+`","tenant":"acme","iat":1735000100,"exp":1735003700}`, sig2)

	recJWTUnnamed := makeJWT(`{"sub":"`+uSubKnown+`","tenant":"acme","iat":1735000000,"exp":1735003600}`, sig1)
	liveJWTUnnamed := makeJWT(`{"sub":"`+uSubKnown+`","tenant":"acme","iat":1735000100,"exp":1735003700}`, sig2)
	liveJWTUnnamedSwapped := makeJWT(`{"sub":"`+uOtherKnown+`","tenant":"acme","iat":1735000100,"exp":1735003700}`, sig2)

	recPrefixed := "ORD-1766554800123"
	livePrefixed := "ORD-1766641200987"
	recShortCode := "K7X9P2"
	liveShortCode := "M4R8Q1"
	recNanoID := "V1StGXR8_Z5jdHi6B-myT"
	liveNanoID := "aB3dEfGhIjKlMnOpQrStU"

	// Build a FILLED index holding prior answers (acme, alice@example.com, uSubKnown, uOtherKnown)
	// AND EVERY recorded outgoing request itself!
	ks := NewKnownSet()
	ans := NewKnownSet()
	ans.AddAnswerTokensFromText(`{"tenant":"acme","email":"alice@example.com","sub":"` + uSubKnown + `","other":"` + uOtherKnown + `"}`)
	ks.MergeMockOriginAtStream(nil, ans, t0.UnixNano(), t0.Add(5*time.Millisecond).UnixNano(), false)

	reqSet := NewKnownSet()
	for _, rec := range []string{recNanoID, recMail, recJSONText, recB64, recJWTNewSub, recJWTUnnamed, recPrefixed, recShortCode} {
		reqSet.AddRequestScalar(rec)
		reqSet.AddRequestTokensFromText(rec)
	}
	ks.MergeMockOriginAtStream(reqSet, nil, t0.Add(1*time.Second).UnixNano(), t0.Add(1*time.Second+5*time.Millisecond).UnixNano(), false)
	ks.Freeze()

	opts := Options{
		RecordedAt:           t0.Add(1 * time.Second),
		Now:                  now,
		IsKnownValue:         ks.FromOutside,
		IsKnownRecordedValue: ks.InRecordedSet,
		WasAnsweredBefore:    ks.AnsweredBefore,
	}

	unclearCases := []struct {
		name  string
		field string
		rec   string
		live  string
	}{
		{"nanoid_21_in_id_column", "id", recNanoID, liveNanoID},
		{"mail_html_over_16kib_with_repeated_percent40_links", "html", recMail, liveMail},
		{"json_text_with_new_order_id", "payload", recJSONText, liveJSONText},
		{"prefixed_ord_timestamp_id", "order_ref", recPrefixed, livePrefixed},
		{"short_invite_code", "invite_code", recShortCode, liveShortCode},
		{"base64_json_with_new_order_id_and_known_tenant", "data", recB64, liveB64},
		{"jwt_with_new_sub_and_known_tenant", "token", recJWTNewSub, liveJWTNewSub},
		{"unnamed_field_jwt_same_known_sub_rotated_iat_exp", "", recJWTUnnamed, liveJWTUnnamed},
	}
	for _, tc := range unclearCases {
		t.Run(tc.name, func(t *testing.T) {
			v, k, reason := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, opts)
			require.Equal(t, VerdictUnclear, v, "%s with filled index got (%s, %s, %q), want VerdictUnclear", tc.name, v, k, reason)
		})
	}

	// Negative checks with the same filled index: changing a KNOWN embedded value stays VerdictDifferent!
	vMailDiff, _, _ := MatchFieldValueVerdict("html", recMail, liveMailWrongEmail, opts)
	require.Equal(t, VerdictDifferent, vMailDiff, "changing known %40 email in mail HTML must return VerdictDifferent")

	vB64Diff, _, _ := MatchFieldValueVerdict("data", recB64, liveB64WrongTenant, opts)
	require.Equal(t, VerdictDifferent, vB64Diff, "changing tenant inside base64 JSON must return VerdictDifferent")

	vJWTDiff, _, _ := MatchFieldValueVerdict("", recJWTUnnamed, liveJWTUnnamedSwapped, opts)
	require.Equal(t, VerdictDifferent, vJWTDiff, "swapping known sub in unnamed JWT must return VerdictDifferent")
}

func TestPlainWordsStrictBothSides_RowsADAndOneMillionShortCodes(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)

	ks := NewKnownSet()
	ks.AddAnswer("acme")
	ks.AddRequest("TXN1798020000123")
	ks.AddRequest("ORDER1798020000123")
	ks.AddRequest("abcdef")
	ks.AddRequest("k7x9p2")
	ks.AddRequest("abc123")
	ks.AddRequest("uploads/2026/12/23/550e8400-e29b-41d4-a716-446655440000.png")
	ks.AddRequest("http://10.0.1.5:8080/cb")
	ks.Freeze()

	opts := Options{
		RecordedAt:           t0,
		Now:                  now,
		IsKnownValue:         ks.FromOutside,
		IsKnownRecordedValue: ks.InRecordedSet,
	}

	// Rows (a)-(d) MUST return VerdictUnclear with filled index.
	unclearRows := []struct {
		name  string
		field string
		rec   string
		live  string
	}{
		{"a_txn_plus_datenow", "ref", "TXN1798020000123", "TXN1798020999456"},
		{"a_order_plus_datenow", "ref", "ORDER1798020000123", "ORDER1798020999456"},
		{"b_invite_one_side_all_letters", "code", "abcdef", "k7x9p2"},
		{"b_invite_other_side_all_letters", "code", "k7x9p2", "abcdef"},
		{"b_invite_letters_then_digits", "code", "abc123", "xyz789"},
		{"c_dated_upload_path", "key", "uploads/2026/12/23/550e8400-e29b-41d4-a716-446655440000.png", "uploads/2026/12/24/7f1c9e3d-4a82-4b65-9c1d-8a3f2e7b6c99.png"},
		{"d_callback_pod_ip_url", "callbackUrl", "http://10.0.1.5:8080/cb", "http://10.0.2.9:8080/cb"},
	}
	for _, tc := range unclearRows {
		t.Run(tc.name, func(t *testing.T) {
			ksRow := NewKnownSet()
			ksRow.AddAnswer("acme")
			ksRow.AddRequest(tc.rec)
			ksRow.Freeze()
			rowOpts := Options{
				RecordedAt:           t0,
				Now:                  now,
				IsKnownValue:         ksRow.FromOutside,
				IsKnownRecordedValue: ksRow.InRecordedSet,
			}
			v, _, reason := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, rowOpts)
			require.Equal(t, VerdictUnclear, v, "%s got %s (%q), want VerdictUnclear", tc.name, v, reason)
		})
	}

	// Both sides plain words (letters with space, '_' or '-', including mixed-case
	// camelCase/PascalCase words and phrases) stay VerdictDifferent.
	for _, pair := range [][2]string{
		{"pending", "shipped"},
		{"IN_PROGRESS", "COMPLETED"},
		{"credit-card", "bank-transfer"},
		{"Alice Smith", "Bob Jones"},
		{"alice@example.com", "bob@example.com"},
		{"InProgress", "Completed"},
		{"OrderPlaced", "OrderCancelled"},
		{"readOnly", "readWrite"},
		{"PaymentSucceeded", "PaymentFailed"},
		{"OnHold", "InProgress"},
		{"GetUser", "GetOrder"},
		{"superAdmin", "viewer"},
		{"Status InProgress now", "Status Completed now"},
		{"order.created", "order.cancelled"},
		{"payment.OrderPlaced", "payment.OrderCancelled"},
	} {
		ksWord := NewKnownSet()
		ksWord.AddAnswer("acme")
		ksWord.AddRequest(pair[0])
		ksWord.Freeze()
		wordOpts := Options{
			RecordedAt:           t0,
			Now:                  now,
			IsKnownValue:         ksWord.FromOutside,
			IsKnownRecordedValue: ksWord.InRecordedSet,
		}
		v, _, _ := MatchFieldValueVerdict("status", pair[0], pair[1], wordOpts)
		require.Equal(t, VerdictDifferent, v, "both-plain-words (%q vs %q) must stay VerdictDifferent", pair[0], pair[1])
	}

	// Dotted non-event pairs (different first part, different part counts, or
	// digits in segments, such as host names and file names) stay VerdictUnclear.
	for _, pair := range [][2]string{
		{"hostA.example.com", "hostB.example.com"},
		{"report.pdf", "invoice.png"},
		{"order.v1.created", "order.v2.created"},
		{"order.created", "order.created.retry"},
	} {
		ksDot := NewKnownSet()
		ksDot.AddAnswer("acme")
		ksDot.AddRequest(pair[0])
		ksDot.Freeze()
		dotOpts := Options{
			RecordedAt:           t0,
			Now:                  now,
			IsKnownValue:         ksDot.FromOutside,
			IsKnownRecordedValue: ksDot.InRecordedSet,
		}
		v, _, _ := MatchFieldValueVerdict("target", pair[0], pair[1], dotOpts)
		require.Equal(t, VerdictUnclear, v, "non-event dotted pair (%q vs %q) must stay VerdictUnclear", pair[0], pair[1])
	}

	// 1,000,000 random 6-char & 8-char codes (including letters-only mixed case): at most 3.0% VerdictDifferent.
	rng := rand.New(rand.NewSource(20261224))
	const total = 1_000_000
	const base36 = "0123456789abcdefghijklmnopqrstuvwxyz"
	const upper32 = "0123456789ABCDEFGHJKLMNPQRSTVWXY"
	const mixedAlpha = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	gen := func(alphabet string, n int) string {
		var b [8]byte
		for i := 0; i < n; i++ {
			b[i] = alphabet[rng.Intn(len(alphabet))]
		}
		return string(b[:n])
	}
	for _, cfg := range []struct {
		name     string
		alphabet string
		length   int
		pairs    int
	}{
		{"base36_len6", base36, 6, total / 4},
		{"base36_len8", base36, 8, total / 4},
		{"upper32_len6", upper32, 6, total / 4},
		{"upper32_len8", upper32, 8, total / 4},
		{"mixed_alpha_len6", mixedAlpha, 6, total / 4},
		{"mixed_alpha_len8", mixedAlpha, 8, total / 4},
	} {
		t.Run("one_million_"+cfg.name, func(t *testing.T) {
			diffCount := 0
			for i := 0; i < cfg.pairs; i++ {
				r := gen(cfg.alphabet, cfg.length)
				l := gen(cfg.alphabet, cfg.length)
				if r == l {
					continue
				}
				if v, _, _ := MatchFieldValueVerdict("code", r, l, opts); v == VerdictDifferent {
					diffCount++
				}
			}
			pct := float64(diffCount) * 100.0 / float64(cfg.pairs)
			t.Logf("CODES_1M_ROW kind=%s pairs=%d different=%d pct=%.3f%%", cfg.name, cfg.pairs, diffCount, pct)
			if pct > 3.0 {
				t.Fatalf("%s different rate %.3f%% exceeds 3.0%% cap (%d/%d)", cfg.name, pct, diffCount, cfg.pairs)
			}
		})
	}
}

func TestEpochNumbers10And13Digits_AnyFieldName_AndSmallHardening(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)

	recEndMs := fmt.Sprintf("%d", time.Date(2026, 12, 23, 23, 59, 59, 999_000_000, time.UTC).UnixMilli())
	liveEndMs := fmt.Sprintf("%d", time.Date(2026, 12, 24, 23, 59, 59, 999_000_000, time.UTC).UnixMilli())
	recEndSec := fmt.Sprintf("%d", time.Date(2026, 12, 23, 23, 59, 59, 0, time.UTC).Unix())
	liveEndSec := fmt.Sprintf("%d", time.Date(2026, 12, 24, 23, 59, 59, 0, time.UTC).Unix())

	ks := NewKnownSet()
	ks.AddAnswer("acme")
	ks.AddRequest(recEndMs)
	ks.AddRequest(recEndSec)
	ks.Freeze()

	opts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ks.FromOutside,
		IsKnownRecordedValue: ks.InRecordedSet,
	}

	// 13-digit & 10-digit epoch (including fractional seconds like 1766620799.999999)
	// within 400 days -> VerdictUnclear regardless of field name.
	recEndSecFrac := recEndSec + ".999999"
	liveEndSecFrac := liveEndSec + ".999999"
	for _, field := range []string{"lte", "gte", "from", "to", ""} {
		vMs, _, _ := MatchFieldValueVerdict(field, recEndMs, liveEndMs, opts)
		require.Equal(t, VerdictUnclear, vMs, "13-digit epoch ms in field %q must return VerdictUnclear", field)
		vSec, _, _ := MatchFieldValueVerdict(field, recEndSec, liveEndSec, opts)
		require.Equal(t, VerdictUnclear, vSec, "10-digit epoch sec in field %q must return VerdictUnclear", field)
		vFrac, _, _ := MatchFieldValueVerdict(field, recEndSecFrac, liveEndSecFrac, opts)
		require.Equal(t, VerdictUnclear, vFrac, "fractional epoch sec in field %q must return VerdictUnclear", field)
	}
	// Out-of-400-day 10-digit plain number (int or fractional) stays VerdictDifferent.
	vOldNum, _, _ := MatchFieldValueVerdict("account_no", "1000000001", "1000000002", opts)
	require.Equal(t, VerdictDifferent, vOldNum)
	vOldFrac, _, _ := MatchFieldValueVerdict("account_no", "1000000001.5", "1000000002.5", opts)
	require.Equal(t, VerdictDifferent, vOldFrac)

	// Swapped known IDs inside a single delimited key (follow:A:B vs follow:B:A)
	// must be caught by piece-by-piece comparison -> VerdictDifferent.
	ksSwap := NewKnownSet()
	ksSwap.AddAnswer("usr_alpha_991122")
	ksSwap.AddAnswer("usr_beta_334455")
	ksSwap.AddRequest("follow:usr_alpha_991122:usr_beta_334455")
	ksSwap.Freeze()
	swapOpts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ksSwap.FromOutside,
		IsKnownRecordedValue: ksSwap.InRecordedSet,
	}
	vSwap, _, _ := MatchFieldValueVerdict("key", "follow:usr_alpha_991122:usr_beta_334455", "follow:usr_beta_334455:usr_alpha_991122", swapOpts)
	require.Equal(t, VerdictDifferent, vSwap, "swapped known IDs follow:A:B vs follow:B:A must return VerdictDifferent")
	// Same key prefix with one known ID unchanged and one fresh unknown ID stays VerdictUnclear.
	vSwapFresh, _, _ := MatchFieldValueVerdict("key", "follow:usr_alpha_991122:req_fresh_aaa111", "follow:usr_alpha_991122:req_fresh_bbb222", swapOpts)
	require.Equal(t, VerdictUnclear, vSwapFresh, "unchanged known ID + fresh unknown ID must stay VerdictUnclear")

	// Base64 of 16 bytes & raw non-printable 16-byte string probe KnownSet UUID text.
	buyerHex := "1122334455664777888899aabbccddee"
	sellerHex := "aa11223344554666877799aabbccddee"
	buyerRaw, _ := hex.DecodeString(buyerHex)
	sellerRaw, _ := hex.DecodeString(sellerHex)
	ksBin := NewKnownSet()
	ksBin.AddAnswer("11223344-5566-4777-8888-99aabbccddee")
	ksBin.AddAnswer("aa112233-4455-4666-8777-99aabbccddee")
	ksBin.Freeze()
	binOpts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ksBin.FromOutside,
		IsKnownRecordedValue: ksBin.InRecordedSet,
	}
	vB64Bin, _, _ := MatchFieldValueVerdict("id", base64.StdEncoding.EncodeToString(buyerRaw), base64.StdEncoding.EncodeToString(sellerRaw), binOpts)
	require.Equal(t, VerdictDifferent, vB64Bin, "base64(16B buyer) vs base64(16B seller) must return VerdictDifferent")
	vRawBin, _, _ := MatchFieldValueVerdict("id", string(buyerRaw), string(sellerRaw), binOpts)
	require.Equal(t, VerdictDifferent, vRawBin, "raw 16B buyer vs seller must return VerdictDifferent")
	// Embedded case-sensitive base64 16B UUID inside a composite string must keep original case for callKnownFn.
	vEmbeddedB64Bin, _, _ := MatchFieldValueVerdict("note",
		"buyer "+base64.StdEncoding.EncodeToString(buyerRaw),
		"buyer "+base64.StdEncoding.EncodeToString(sellerRaw),
		binOpts)
	require.Equal(t, VerdictDifferent, vEmbeddedB64Bin, "embedded base64 16B UUID swap must preserve case and return VerdictDifferent")

	// Small 1: > MaxJWTLen never invokes IsKnownValue with > MaxJWTLen slices.
	oversizedCalls := 0
	bigA := strings.Repeat("a", MaxJWTLen+4096) + ":tok_1111"
	bigB := strings.Repeat("a", MaxJWTLen+4096) + ":tok_2222"
	MatchFieldValueVerdict("body", bigA, bigB, Options{
		RecordedAt: recAt,
		Now:        now,
		IsKnownValue: func(s string) bool {
			if len(s) > MaxJWTLen {
				oversizedCalls++
			}
			return false
		},
	})
	require.Equal(t, 0, oversizedCalls, "callKnownFn must never pass >MaxJWTLen strings to IsKnownValue")

	// Small 2: Deep JSON (10 levels) and wide JSON (300 keys) catch short
	// numeric/word/bool diffs, while exceeding the 32-depth or 4,096-key cap
	// returns VerdictUnclear (never text refusal) unless a difference is
	// already proven before the limit.
	wrapDepth := func(levels int, inner string) string {
		s := inner
		for i := 0; i < levels; i++ {
			s = fmt.Sprintf(`{"l%d":%s}`, i, s)
		}
		return s
	}
	vDeep10, _, _ := MatchFieldValueVerdict("event", wrapDepth(10, `{"amount":100}`), wrapDepth(10, `{"amount":250}`), opts)
	require.Equal(t, VerdictDifferent, vDeep10, "10-level deep JSON amount 100->250 must return VerdictDifferent")

	vDeep35Num, _, _ := MatchFieldValueVerdict("event", wrapDepth(35, `{"amount":100}`), wrapDepth(35, `{"amount":250}`), opts)
	require.Equal(t, VerdictUnclear, vDeep35Num, "35-level (>32 limit) JSON diff beyond limit must return VerdictUnclear")

	vDeep35Word, _, _ := MatchFieldValueVerdict("event", wrapDepth(35, `{"currency":"USD"}`), wrapDepth(35, `{"currency":"EUR"}`), opts)
	require.Equal(t, VerdictUnclear, vDeep35Word, "35-level (>32 limit) JSON word diff beyond limit must return VerdictUnclear")

	deepUUIDRec := wrapDepth(35, `{"req_id":"3a7c9e1b-5d2f-4a88-9c1e-6f2a8b4d0e11"}`)
	deepUUIDLive := wrapDepth(35, `{"req_id":"8b4d0e2c-6e3a-4b99-a2d3-7a3b9c5e1f22"}`)
	ksDeep := NewKnownSet()
	ksDeep.AddAnswer("acme")
	ksDeep.AddRequestTokensFromText(deepUUIDRec)
	ksDeep.Freeze()
	optsDeep := Options{RecordedAt: recAt, Now: now, IsKnownValue: ksDeep.FromOutside, IsKnownRecordedValue: ksDeep.InRecordedSet}
	vDeep35UUID, _, _ := MatchFieldValueVerdict("event", deepUUIDRec, deepUUIDLive, optsDeep)
	require.Equal(t, VerdictUnclear, vDeep35UUID, "35-level (>32 limit) JSON with fresh UUIDs must return VerdictUnclear with filled index")

	// Proven difference before the 32-depth cap still returns VerdictDifferent.
	deepSiblingRec := fmt.Sprintf(`{"amount":100,"deep":%s}`, wrapDepth(35, `{"req_id":"3a7c9e1b-5d2f-4a88-9c1e-6f2a8b4d0e11"}`))
	deepSiblingLive := fmt.Sprintf(`{"amount":250,"deep":%s}`, wrapDepth(35, `{"req_id":"8b4d0e2c-6e3a-4b99-a2d3-7a3b9c5e1f22"}`))
	vDeepSiblingDiff, _, _ := MatchFieldValueVerdict("event", deepSiblingRec, deepSiblingLive, opts)
	require.Equal(t, VerdictDifferent, vDeepSiblingDiff, "proven diff before 32-depth limit must stay VerdictDifferent")

	buildWide := func(nKeys int, extra string) string {
		var sb strings.Builder
		sb.WriteByte('{')
		for i := 0; i < nKeys; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, `"k%d":"v%d"`, i, i)
		}
		if extra != "" {
			sb.WriteByte(',')
			sb.WriteString(extra)
		}
		sb.WriteByte('}')
		return sb.String()
	}
	vWide300, _, _ := MatchFieldValueVerdict("event", buildWide(300, `"amount":100`), buildWide(300, `"amount":250`), opts)
	require.Equal(t, VerdictDifferent, vWide300, "300-key JSON amount 100->250 must return VerdictDifferent")

	vWide4100, _, _ := MatchFieldValueVerdict("event", buildWide(4100, `"amount":100`), buildWide(4100, `"amount":250`), opts)
	require.Equal(t, VerdictUnclear, vWide4100, "4100-key (>4096 limit) JSON diff beyond limit must return VerdictUnclear")

	vWide4100Epoch, _, _ := MatchFieldValueVerdict("event", buildWide(4100, `"ts":1798020000`), buildWide(4100, `"ts":1798120800`), opts)
	require.Equal(t, VerdictUnclear, vWide4100Epoch, "4100-key (>4096 limit) JSON with fresh epoch must return VerdictUnclear")

	vWide4100UUID, _, _ := MatchFieldValueVerdict("event", buildWide(4100, `"req_id":"3a7c9e1b-5d2f-4a88-9c1e-6f2a8b4d0e11"`), buildWide(4100, `"req_id":"8b4d0e2c-6e3a-4b99-a2d3-7a3b9c5e1f22"`), opts)
	require.Equal(t, VerdictUnclear, vWide4100UUID, "4100-key (>4096 limit) JSON with fresh UUID must return VerdictUnclear")

	// Equal JSON over the 4,096-key and 32-depth limits: identical strings stay
	// equal (jsonTextHasDifferentLeaf reports false, no refusal on reordered/whitespace equal JSON).
	wideSame := buildWide(4100, `"amount":100`)
	require.False(t, jsonTextHasDifferentLeaf(wideSame, wideSame, opts, false, false, 0), "equal 4100-key JSON has no different leaf")
	require.False(t, jsonTextHasDifferentLeaf(deepUUIDRec, deepUUIDRec, opts, false, false, 0), "equal 35-depth JSON has no different leaf")
	vWideSameReformatted, _, _ := MatchFieldValueVerdict("event", wideSame, " "+wideSame, opts)
	require.Equal(t, VerdictUnclear, vWideSameReformatted, "equal content over 4096-key limit with whitespace diff must not refuse")

	// Proven difference before the 4,096-key cap still returns VerdictDifferent.
	wideSiblingRec := fmt.Sprintf(`{"amount":100,"wide":%s}`, buildWide(4100, `"req_id":"3a7c9e1b-5d2f-4a88-9c1e-6f2a8b4d0e11"`))
	wideSiblingLive := fmt.Sprintf(`{"amount":250,"wide":%s}`, buildWide(4100, `"req_id":"8b4d0e2c-6e3a-4b99-a2d3-7a3b9c5e1f22"`))
	vWideSiblingDiff, _, _ := MatchFieldValueVerdict("event", wideSiblingRec, wideSiblingLive, opts)
	require.Equal(t, VerdictDifferent, vWideSiblingDiff, "proven diff before 4096-key limit must stay VerdictDifferent")

	// Small 3: RecClearCount > 1 on a freshly minted UUID stays VerdictAppMinted.
	vUUIDRepeat, kUUIDRepeat, _ := MatchFieldValueVerdict("id",
		"550e8400-e29b-41d4-a716-446655440000",
		"661f9511-f3ac-42e5-b827-557766551111",
		Options{RecordedAt: recAt, Now: now, RecClearCount: func(string) int { return 2 }},
	)
	require.Equal(t, VerdictAppMinted, vUUIDRepeat, "fresh UUID with RecClearCount>1 must stay VerdictAppMinted")
	require.Equal(t, KindUUID, kUUIDRepeat)

	// Small 4: Refusal messages for credential/token/session/otp/pin fields never leak raw values.
	secretA := "sk_live_SUPER_SECRET_KEY_AAAA11112222"
	secretB := "sk_live_OTHER_SECRET_KEY_BBBB33334444"
	for _, field := range []string{"api_key", "authorization", "access_token", "password", "client_secret", "session_id", "sid", "otp", "pin"} {
		msg1 := RefusalMessageWithValues(field, secretA, secretB)
		require.Contains(t, msg1, field)
		require.NotContains(t, msg1, secretA)
		require.NotContains(t, msg1, secretB)
		msg2 := knownRefusalMessageWithValues(field, secretA, secretB)
		require.Contains(t, msg2, field)
		require.NotContains(t, msg2, secretA)
		require.NotContains(t, msg2, secretB)
	}
}

func TestDynamicVal_StaticEntityAndTableRows(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)

	// Build a populated origin index holding prior recorded answers plus the
	// recorded outgoing call scalar/tokens so every row runs with a real index
	// (FromOutside, InRecordedSet, and AnsweredBefore wired).
	buildFilledOpts := func(rec string) Options {
		ks := NewKnownSet()
		ans := NewKnownSet()
		ans.AddAnswerTokensFromText(`{"tenant":"acme","id":"known-carried-id-0001","role":"member"}`)
		ks.MergeMockOriginAtStream(nil, ans, recAt.Add(-2*time.Second).UnixNano(), recAt.Add(-time.Second).UnixNano(), false)
		if rec != "" {
			req := NewKnownSet()
			req.AddRequestScalar(rec)
			req.AddRequestTokensFromText(rec)
			ks.MergeMockOriginAtStream(req, nil, recAt.UnixNano(), recAt.Add(5*time.Millisecond).UnixNano(), false)
		}
		ks.Freeze()
		return Options{
			RecordedAt:           recAt,
			Now:                  now,
			IsKnownValue:         ks.FromOutside,
			IsKnownRecordedValue: ks.InRecordedSet,
			WasAnsweredBefore:    ks.AnsweredBefore,
		}
	}
	baseOpts := buildFilledOpts("")

	// Pairs that cannot be app-made MUST return VerdictDifferent across all parsers.
	diffRows := []struct {
		name  string
		field string
		rec   string
		live  string
	}{
		{"currency_usd", "price", "US$100.00", "US$250.00"},
		{"currency_eur", "price", "\u20ac10.50", "\u20ac20.50"},
		{"currency_inr", "price", "\u20b9100.00", "\u20b9250.00"},
		{"region_gcp", "region", "us-east1", "us-west1"},
		{"region_aws", "region", "us-east-1", "us-west-2"},
		{"region_aws_eu", "region", "us-east-1", "eu-west-1"},
		{"region_ap_eu", "region", "ap-south-1", "eu-central-1"},
		{"region_diff_with_zone", "region", "us-east-1a", "eu-west-1a"},
		{"region_prod", "region", "us-east1-prod", "us-west2-prod"},
		{"phrase_hello_goodbye", "label", "hello-world", "goodbye-world"},
		{"phrase_order_created_deleted", "event", "order-created", "order-deleted"},
		{"phrase_redirect_https", "mode", "redirect-https", "redirect-plain"},
		{"facility_code_upper", "facilityCode", "PHH_CBE", "PHH_GZBFM"},
		{"facility_code_upper_long", "facilityCode", "PHH_RPBAGHFM", "PHH_SHNFM"},
		{"group_id_upper", "group_id", "Kolkata_WestBengal_SFXSDD", "Kosamba_Gujarat_SFXEC"},
		{"plain_number_pair", "count", "123", "456"},
		{"plain_number_vs_word", "value", "42", "hello"},
		{"plain_number_len3_vs_hex", "id", "123", "a3f"},
		{"plain_number_signed_vs_hex", "id", "-4821390", "a3f90c12"},
		{"plain_number_decimal_vs_hex", "id", "4821.390", "a3f90c12"},
		{"plain_number_vs_nonhex", "id", "48213907", "hello123"},
		{"version_short", "version", "v1", "v2"},
		{"version_beta", "version", "v1beta1", "v1beta2"},
		{"version_rc", "version", "v2rc1", "v2rc2"},
		{"fiscal_quarter", "period", "2026Q1", "2026Q2"},
		{"plain_emails", "email", "alice@example.com", "bob@example.com"},
		{"tenantA_tenantB", "tenant", "tenantA", "tenantB"},
		{"tenantA_uuid_underscore", "key", "tenantA_550e8400-e29b-41d4-a716-446655440001", "tenantB_9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"},
		{"tenantA_uuid_txt", "key", "tenantA_550e8400-e29b-41d4-a716-446655440001.txt", "tenantB_9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d.txt"},
		{"tenantA_uuid_colon", "key", "tenantA:550e8400-e29b-41d4-a716-446655440001", "tenantB:9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"},
		{"word_vs_number_wrong", "sku", "SKU-0119", "SKU-WRONG"},
		{"word_vs_number_diff", "sku", "SKU-0000", "SKU-DIFF"},
		{"word_vs_number_bad", "sku", "SKU-0119", "SKU-BAD"},
		{"word_vs_number_wrong_1234", "sku", "SKU-WRONG", "SKU-1234"},
		{"word_vs_number_diff_1234", "sku", "SKU-DIFF", "SKU-1234"},
		{"word_vs_number_bad_1234", "sku", "SKU-BAD", "SKU-1234"},
		{"comma_numbers", "ids", "1,1,2", "1,2,2"},
		{"comma_numbers_len_diff", "ids", "1,1,2", "1,2"},
		{"comma_numbers_elem_diff", "ids", "1,2,3", "1,2,4"},
	}
	for _, tc := range diffRows {
		v, _, reason := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, buildFilledOpts(tc.rec))
		require.Equal(t, VerdictDifferent, v, "%s (%q vs %q) got %s (%q), want VerdictDifferent", tc.name, tc.rec, tc.live, v, reason)
		vRev, _, reasonRev := MatchFieldValueVerdict(tc.field, tc.live, tc.rec, buildFilledOpts(tc.live))
		require.Equal(t, v, vRev, "%s reverse (%q vs %q) got %s (%q), want %s", tc.name, tc.live, tc.rec, vRev, reasonRev, v)
	}

	// Everything numbered (a new number from the app is normal), named-month
	// dates, calendar partition names, masked tokens, comma-separated number
	// permutations, random prefixed hex/base36/nanoid IDs, and multi-segment
	// entity codes MUST stay VerdictUnclear (never refused).
	unclearKeep := []struct {
		name  string
		field string
		rec   string
		live  string
	}{
		{"numbered_order_dash", "order_id", "order-1001", "order-1002"},
		{"numbered_order_eu", "order_id", "order-1001-eu", "order-1002-eu"},
		{"numbered_hash_ticket", "ticket", "#100001", "#100002"},
		{"numbered_user", "user", "user1", "user2"},
		{"numbered_user_email", "email", "user1@example.com", "user2@example.com"},
		{"numbered_acct", "account", "acct_100", "acct_200"},
		{"numbered_sku_alnum", "sku", "SKU100A", "SKU200B"},
		{"numbered_sku_delim_letter", "sku", "SKU-100-A", "SKU-200-B"},
		{"numbered_order_delim_letter", "order_id", "order-1001-a", "order-1002-b"},
		{"numbered_order_concat", "order_no", "ORDER1000001", "ORDER1000002"},
		{"numbered_version_4digit", "id", "v1001", "v1002"},
		{"numbered_prefix_uuid", "key", "ord1_550e8400-e29b-41d4-a716-446655440001", "ord2_9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"},
		{"named_month_date_dmy", "date", "31-Dec-2026", "01-Jan-2027"},
		{"named_month_date_ymd", "date", "2026-Dec-31", "2027-Jan-01"},
		{"calendar_year_month", "period", "2026-01", "2026-02"},
		{"calendar_events_ym", "table", "events_2026_01", "events_2026_02"},
		{"masked_card_last4", "card", "****1234", "****5678"},
		{"masked_api_token", "token_hint", "sk_live_****1234", "sk_live_****5678"},
		{"comma_numbers_perm_3", "ids", "1,2,3", "3,2,1"},
		{"comma_numbers_perm_dups", "ids", "1,1,2", "2,1,1"},
		{"comma_numbers_perm_loc_ids", "location_ids", "10021065,237774", "237774,10021065"},
		{"date_prefixed_hex", "key", "2026-12-23-aabbcc", "2026-12-24-ddeeff"},
		{"date_prefixed_base36", "key", "20261223_xkmpqr", "20261224_wtrbnv"},
		{"counter_prefixed_base36", "key", "1001-xkmpqr", "1002-wtrbnv"},
		{"haikunator_random_name", "name", "happy-tiger-4821", "calm-fox-9103"},
		{"prefixed_hex_digits_vs_letters", "req_id", "req_123456", "req_abcdef"},
		{"prefixed_short_hex_cafe", "job_id", "job-4821", "job-cafe"},
		{"prefixed_upper_hex_cafe", "job_id", "JOB-4821", "JOB-CAFE"},
		{"prefixed_upper_hex_abcdef", "req_id", "REQ_123456", "REQ_ABCDEF"},
		{"prefixed_upper_hex_beef", "txn_id", "TXN-BEEF", "TXN-1234"},
		{"prefixed_base36_digits_vs_letters", "ord_id", "ord_049281", "ord_xkmpqr"},
		{"prefixed_base36_vowel_vs_digits", "ord_id", "ord_049281", "ord_kamupi"},
		{"prefixed_pod_digits_vs_letters", "pod", "pod-12345", "pod-xkpmr"},
		{"daemonset_pod_letters_only", "pod", "node-exporter-bcdfg", "node-exporter-hjklm"},
		{"region_prefixed_random_suffix", "node", "us-east1-xkmpqr", "us-east1-wtrbnv"},
		{"region_same_zone_aws", "zone", "us-east-1a", "us-east-1b"},
		{"region_same_zone_gcp", "zone", "us-east1-b", "us-east1-c"},
		{"region_same_random_base36", "worker", "us-east-1-kamupi", "us-east-1-tobrek"},
		{"region_same_random_base62", "worker", "us-east-1-Kx9aBc", "us-east-1-Qm4pZr"},
		{"region_same_random_mixed_letters", "worker", "us-east-1-KxAaBc", "us-east-1-QmYpZr"},
		{"bucket_region_random", "bucket", "bucket-us-east-1-kamupi", "bucket-us-east-1-tobrek"},
		{"hex8_digits_only", "id", "a3f90c12", "48213907"},
		{"hex7_digits_only_git_sha", "commit", "4821390", "a3f90c1"},
		{"hex6_digits_only", "id", "123456", "a3f90c"},
		{"hex4_digits_only", "id", "4829", "a3f9"},
		{"hex8_all_letters_vs_digits", "id", "deadbeef", "48213907"},
		{"hex8_upper_vs_digits", "id", "DEADBEEF", "48213907"},
		{"hex8_prefix_digits_only", "id", "prefix_a3f90c12", "prefix_48213907"},
		{"hex8_region_digits_only", "id", "us-east-1-a3f90c12", "us-east-1-48213907"},
		{"events_same_prefix_date", "table", "events_20261223", "events_20261224"},
		{"k8s_pod_name", "pod", "api-server-7b9d4c6f5-xk2p9", "api-server-7b9d4c6f5-12345"},
		{"worker_pod_at", "worker", "gen1234@pod-abc", "gen5678@pod-xyz"},
		{"random_code_alnum", "code", "abc123", "xyz789"},
		{"random_code_mixed", "code", "abcdef", "k7x9p2"},
		{"dotted_non_event", "target", "order.v1.created", "order.v2.created"},
	}
	for _, tc := range unclearKeep {
		v, _, reason := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, buildFilledOpts(tc.rec))
		require.Equal(t, VerdictUnclear, v, "%s (%q vs %q) got %s (%q), want VerdictUnclear", tc.name, tc.rec, tc.live, v, reason)
		vRev, _, reasonRev := MatchFieldValueVerdict(tc.field, tc.live, tc.rec, buildFilledOpts(tc.live))
		require.Equal(t, v, vRev, "%s reverse (%q vs %q) got %s (%q), want %s", tc.name, tc.live, tc.rec, vRev, reasonRev, v)
	}

	// Genuine app-made dynamic shapes (short IDs, equal-prefix UUIDs,
	// prefix_<random>, prefix-<random>, hashes, epoch millis) must not be
	// refused (stay VerdictAppMinted or VerdictUnclear).
	dynamicKeep := []struct {
		name  string
		field string
		rec   string
		live  string
	}{
		{"equal_prefix_uuid", "key", "user_550e8400-e29b-41d4-a716-446655440001", "user_9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"},
		{"payu_hash_field", "hash", "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08", "2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae"},
		{"ord_dash_millis", "order_no", "ORD-1766570400123", "ORD-1766570405999"},
		{"ord_concat_millis", "order_no", "ORD1766570400123", "ORD1766570405999"},
		{"short_nanoid_7", "id", "V1StGXR", "k9Lm2Qp"},
		{"short_hex_8", "id", "a3f90c12", "7b4e2d81"},
		{"short_base36_9", "id", "k8m2p9x4q", "r3v7n1c5z"},
		{"prefix_underscore_random", "id", "ord_a3f90c12", "ord_7b4e2d81"},
		{"prefix_dash_random", "id", "req-V1StGXR", "req-k9Lm2Qp"},
	}
	for _, tc := range dynamicKeep {
		v, _, reason := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, buildFilledOpts(tc.rec))
		require.NotEqual(t, VerdictDifferent, v, "%s (%q vs %q) must NOT be refused (got %s reason=%q)", tc.name, tc.rec, tc.live, v, reason)
		vRev, _, reasonRev := MatchFieldValueVerdict(tc.field, tc.live, tc.rec, buildFilledOpts(tc.live))
		require.Equal(t, v, vRev, "%s reverse (%q vs %q) got %s (%q), want %s", tc.name, tc.live, tc.rec, vRev, reasonRev, v)
	}

	// A pure reordering of a comma-separated list of short numbers stays
	// VerdictUnclear in both directions even when the IDs came from an earlier
	// answer or when the live order appeared in another recorded call.
	ksAnsPerm := NewKnownSet()
	ksAnsPerm.AddAnswer("10021065")
	ksAnsPerm.AddAnswer("237774")
	ksAnsPerm.AddRequestScalar("10021065,237774")
	ksAnsPerm.AddRequestTokensFromText("10021065,237774")
	ksAnsPerm.Freeze()
	ansPermOpts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ksAnsPerm.FromOutside,
		IsKnownRecordedValue: ksAnsPerm.InRecordedSet,
		WasAnsweredBefore:    ksAnsPerm.AnsweredBefore,
	}
	vAnsPerm, _, _ := MatchFieldValueVerdict("location_ids", "10021065,237774", "237774,10021065", ansPermOpts)
	require.Equal(t, VerdictUnclear, vAnsPerm, "answer-origin comma-separated number permutation must stay VerdictUnclear")
	vAnsPermRev, _, _ := MatchFieldValueVerdict("location_ids", "237774,10021065", "10021065,237774", ansPermOpts)
	require.Equal(t, VerdictUnclear, vAnsPermRev, "answer-origin comma-separated number permutation reverse must stay VerdictUnclear")

	// Live order present as a whole value in another recorded call still stays VerdictUnclear.
	ksOtherCallPerm := NewKnownSet()
	ksOtherCallPerm.AddRequestScalar("10021065,237774")
	ksOtherCallPerm.AddRequestScalar("237774,10021065")
	ksOtherCallPerm.AddRequestTokensFromText("10021065,237774")
	ksOtherCallPerm.AddRequestTokensFromText("237774,10021065")
	ksOtherCallPerm.Freeze()
	otherCallPermOpts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ksOtherCallPerm.FromOutside,
		IsKnownRecordedValue: ksOtherCallPerm.InRecordedSet,
		WasAnsweredBefore:    ksOtherCallPerm.AnsweredBefore,
	}
	vOtherPerm, _, _ := MatchFieldValueVerdict("location_ids", "10021065,237774", "237774,10021065", otherCallPermOpts)
	require.Equal(t, VerdictUnclear, vOtherPerm, "recorded-call comma-separated number permutation must stay VerdictUnclear")
	vOtherPermRev, _, _ := MatchFieldValueVerdict("location_ids", "237774,10021065", "10021065,237774", otherCallPermOpts)
	require.Equal(t, VerdictUnclear, vOtherPermRev, "recorded-call comma-separated number permutation reverse must stay VerdictUnclear")

	// Substituting a different ID in a comma-separated number list stays VerdictDifferent.
	vSubstList, _, _ := MatchFieldValueVerdict("location_ids", "10021065,237774", "10021065,999999", ansPermOpts)
	require.Equal(t, VerdictDifferent, vSubstList, "substituted comma-separated number list must stay VerdictDifferent")
	vSubstListRev, _, _ := MatchFieldValueVerdict("location_ids", "10021065,999999", "10021065,237774", ansPermOpts)
	require.Equal(t, VerdictDifferent, vSubstListRev, "substituted comma-separated number list reverse must stay VerdictDifferent")

	// 2,000 random nanoid(21) + 2,000 random base64url(22) pairs: ZERO VerdictDifferent.
	const nanoidAlpha = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz_-"
	rng := rand.New(rand.NewSource(20261224))
	genNanoid := func(n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = nanoidAlpha[rng.Intn(len(nanoidAlpha))]
		}
		return string(b)
	}
	genB64URL := func() string {
		raw := make([]byte, 16)
		for i := range raw {
			raw[i] = byte(rng.Intn(256))
		}
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	for i := 0; i < 2000; i++ {
		r1, l1 := genNanoid(21), genNanoid(21)
		if r1 != l1 {
			v, _, reason := MatchFieldValueVerdict("id", r1, l1, baseOpts)
			require.NotEqual(t, VerdictDifferent, v, "nanoid #%d (%q vs %q) refused: %q", i, r1, l1, reason)
		}
		r2, l2 := genB64URL(), genB64URL()
		if r2 != l2 {
			v, _, reason := MatchFieldValueVerdict("token", r2, l2, baseOpts)
			require.NotEqual(t, VerdictDifferent, v, "base64url #%d (%q vs %q) refused: %q", i, r2, l2, reason)
		}
	}
}

func TestDynamicVal_Random20kShortIDShapes(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)
	ks := NewKnownSet()
	ans := NewKnownSet()
	ans.AddAnswerTokensFromText(`{"tenant":"acme","id":"known-carried-id-0001","role":"member"}`)
	ks.MergeMockOriginAtStream(nil, ans, recAt.Add(-2*time.Second).UnixNano(), recAt.Add(-time.Second).UnixNano(), false)
	ks.Freeze()
	opts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ks.FromOutside,
		IsKnownRecordedValue: ks.InRecordedSet,
		WasAnsweredBefore:    ks.AnsweredBefore,
	}

	const (
		pairs       = 20_000
		hexAlpha    = "0123456789abcdef"
		base36Alpha = "0123456789abcdefghijklmnopqrstuvwxyz"
		base62Alpha = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
		podAlpha    = "bcdfghjklmnpqrstvwxz2456789"
	)
	shapes := []struct {
		name              string
		prefix            string
		alphabet          string
		length            int
		maxVerdictRefused int
		maxStaticRefused  int
		requireBothDigits bool
	}{
		{"hex8_plain", "", hexAlpha, 8, 30, 2, true},
		{"hex8_prefix", "prefix_", hexAlpha, 8, 2, 2, false},
		{"hex8_region", "us-east-1-", hexAlpha, 8, 2, 2, false},
		{"hex7_plain", "", hexAlpha, 7, 60, 2, true},
		{"hex7_prefix", "prefix_", hexAlpha, 7, 2, 2, false},
		{"hex7_region", "us-east-1-", hexAlpha, 7, 2, 2, false},
		{"base36_6_plain", "", base36Alpha, 6, 600, 2, false},
		{"base36_6_prefix", "prefix_", base36Alpha, 6, 400, 2, false},
		{"base36_6_region", "us-east-1-", base36Alpha, 6, 2, 2, false},
		{"base62_6_plain", "", base62Alpha, 6, 40, 2, false},
		{"base62_6_prefix", "prefix_", base62Alpha, 6, 20, 2, false},
		{"base62_6_region", "us-east-1-", base62Alpha, 6, 2, 2, false},
		{"daemonset_pod", "node-exporter-", podAlpha, 5, 2, 2, false},
	}

	for idx, sh := range shapes {
		sh := sh
		seed := int64(20261225 + idx*1009)
		t.Run(sh.name, func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			gen := func() string {
				b := make([]byte, sh.length)
				for i := range b {
					b[i] = sh.alphabet[rng.Intn(len(sh.alphabet))]
				}
				return sh.prefix + string(b)
			}
			refused := 0
			staticRefused := 0
			singleDigitHexRefused := 0
			var samples []string
			for i := 0; i < pairs; i++ {
				r, l := gen(), gen()
				if r == l {
					continue
				}
				if isStaticEntityOrCodePair(r, l) {
					staticRefused++
				}
				if v, _, _ := MatchFieldValueVerdict("id", r, l, opts); v == VerdictDifferent {
					refused++
					if sh.requireBothDigits && (!isAllDigits(r) || !isAllDigits(l)) {
						singleDigitHexRefused++
					}
					if len(samples) < 5 {
						samples = append(samples, r+"|"+l)
					}
				}
			}
			t.Logf("SHAPE=%s refused=%d/%d (%.4f%%) static_refused=%d/%d samples=%v",
				sh.name, refused, pairs, float64(refused)*100/float64(pairs), staticRefused, pairs, samples)
			require.LessOrEqual(t, staticRefused, sh.maxStaticRefused,
				"%s static rule refused %d/%d pairs (max %d)", sh.name, staticRefused, pairs, sh.maxStaticRefused)
			require.LessOrEqual(t, refused, sh.maxVerdictRefused,
				"%s refused %d/%d pairs (max %d, samples=%v)", sh.name, refused, pairs, sh.maxVerdictRefused, samples)
			require.Equal(t, 0, singleDigitHexRefused,
				"%s refused %d single-side-digits hex pairs", sh.name, singleDigitHexRefused)
		})
	}
}

func TestDynamicVal_DateFormatsAndClockDistance(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)
	nextMonthNow := time.Date(2027, 1, 5, 14, 0, 0, 0, time.UTC)

	buildOpts := func(rec string, rAt, nAt time.Time) Options {
		ks := NewKnownSet()
		ans := NewKnownSet()
		ans.AddAnswerTokensFromText(`{"tenant":"acme","id":"known-carried-id-0001"}`)
		ks.MergeMockOriginAtStream(nil, ans, rAt.Add(-2*time.Second).UnixNano(), rAt.Add(-time.Second).UnixNano(), false)
		if rec != "" {
			req := NewKnownSet()
			req.AddRequestScalar(rec)
			req.AddRequestTokensFromText(rec)
			ks.MergeMockOriginAtStream(req, nil, rAt.UnixNano(), rAt.Add(5*time.Millisecond).UnixNano(), false)
		}
		ks.Freeze()
		return Options{
			RecordedAt:           rAt,
			Now:                  nAt,
			IsKnownValue:         ks.FromOutside,
			IsKnownRecordedValue: ks.InRecordedSet,
			WasAnsweredBefore:    ks.AnsweredBefore,
		}
	}

	// Today in dot and named-month formats -> MatchTimestamp true and VerdictAppMinted (both ways).
	todayRows := []struct {
		name  string
		field string
		rec   string
		live  string
	}{
		{"dot_ymd_today", "date", "2026.12.23", "2026.12.24"},
		{"dot_dmy_today", "date", "23.12.2026", "24.12.2026"},
		{"named_dmy_today", "date", "23-Dec-2026", "24-Dec-2026"},
		{"named_ymd_today", "date", "2026-Dec-23", "2026-Dec-24"},
	}
	for _, tc := range todayRows {
		fwdOpts := buildOpts(tc.rec, recAt, now)
		require.True(t, MatchTimestamp(tc.rec, tc.live, fwdOpts), "%s MatchTimestamp forward", tc.name)
		v, k, reason := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, fwdOpts)
		require.Equal(t, VerdictAppMinted, v, "%s forward got %s (%q)", tc.name, v, reason)
		require.Equal(t, KindTimestamp, k)

		revOpts := buildOpts(tc.live, now, recAt)
		require.True(t, MatchTimestamp(tc.live, tc.rec, revOpts), "%s MatchTimestamp reverse", tc.name)
		vRev, kRev, reasonRev := MatchFieldValueVerdict(tc.field, tc.live, tc.rec, revOpts)
		require.Equal(t, VerdictAppMinted, vRev, "%s reverse got %s (%q)", tc.name, vRev, reasonRev)
		require.Equal(t, KindTimestamp, kRev)
	}

	// Non-today same-format dates, timestamps, and year-month periods return
	// VerdictUnclear at ANY distance to their own clock (both ways).
	unclearDateRows := []struct {
		name  string
		field string
		rec   string
		live  string
		rAt   time.Time
		nAt   time.Time
	}{
		{"start_of_last_month_cross_year", "period_start", "2026-11-01", "2026-12-01", time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC), time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)},
		{"minus_one_month_feb_boundary", "since_date", "2026-12-15", "2027-02-15", time.Date(2027, 1, 15, 10, 0, 0, 0, time.UTC), time.Date(2027, 3, 15, 10, 0, 0, 0, time.UTC)},
		{"end_of_quarter_cross_year", "quarter_end", "2026-12-31", "2027-03-31", time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC), time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC)},
		{"dot_ymd_minus30", "since_date", "2026.11.23", "2026.11.24", recAt, now},
		{"dot_dmy_minus30", "since_date", "23.11.2026", "24.11.2026", recAt, now},
		{"named_dmy_minus30", "since_date", "23-Nov-2026", "24-Nov-2026", recAt, now},
		{"named_ymd_minus30", "since_date", "2026-Nov-23", "2026-Nov-24", recAt, now},
		{"named_dmy_non_today", "date", "23-Dec-2026", "24-Dec-2026", time.Date(2027, 2, 1, 10, 0, 0, 0, time.UTC), time.Date(2027, 2, 2, 10, 0, 0, 0, time.UTC)},
		{"two_years_ahead_plain_date", "expires_on", "2028-12-23", "2028-12-24", recAt, now},
		{"two_years_ahead_rfc3339", "expires_at", "2028-12-23T10:00:00Z", "2028-12-24T14:00:00Z", recAt, now},
		{"last_month_period_dash", "period", "2026-11", "2026-12", recAt, nextMonthNow},
		{"last_month_period_dot", "period", "2026.11", "2026.12", recAt, nextMonthNow},
		{"last_month_period_slash", "period", "2026/11", "2026/12", recAt, nextMonthNow},
		{"two_years_ahead_month_period", "period", "2028-12", "2029-01", recAt, nextMonthNow},
		{"old_iso_diff_dist", "date", "2020-01-01", "2020-02-01", recAt, now},
		{"old_dob_iso_diff_dist", "dob", "1990-05-15", "1991-06-20", recAt, now},
		{"old_dot_ymd_diff_dist", "date", "2020.01.01", "2020.02.01", recAt, now},
		{"old_dot_dmy_diff_dist", "date", "01.01.2020", "01.02.2020", recAt, now},
		{"old_named_dmy_diff_dist", "date", "01-Jan-2020", "01-Feb-2020", recAt, now},
		{"old_named_ymd_diff_dist", "date", "2020-Jan-01", "2020-Feb-01", recAt, now},
		{"old_rfc3339_diff_dist", "created_at", "2025-01-01T00:00:00Z", "2025-06-01T00:00:00Z", recAt, now},
		{"old_year_month_dash_diff_dist", "period", "2020-01", "2020-02", recAt, now},
		{"old_year_month_dot_diff_dist", "period", "2020.01", "2020.02", recAt, now},
		{"old_year_month_slash_diff_dist", "period", "2020/01", "2020/02", recAt, now},
	}
	for _, tc := range unclearDateRows {
		fwdOpts := buildOpts(tc.rec, tc.rAt, tc.nAt)
		require.False(t, MatchTimestamp(tc.rec, tc.live, fwdOpts), "%s MatchTimestamp must stay false", tc.name)
		v, k, reason := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, fwdOpts)
		require.Equal(t, VerdictUnclear, v, "%s forward (%q vs %q) got %s (%q), want VerdictUnclear", tc.name, tc.rec, tc.live, v, reason)
		require.Equal(t, KindNone, k)

		revOpts := buildOpts(tc.live, tc.nAt, tc.rAt)
		vRev, kRev, reasonRev := MatchFieldValueVerdict(tc.field, tc.live, tc.rec, revOpts)
		require.Equal(t, VerdictUnclear, vRev, "%s reverse (%q vs %q) got %s (%q), want VerdictUnclear", tc.name, tc.live, tc.rec, vRev, reasonRev)
		require.Equal(t, KindNone, kRev)
	}

	// Recorded KnownSet never indexes dates, year-months, month names, or bare
	// 4-digit years across any recorded indexing path (answer, request, scalar,
	// text extraction, or legacy recorded).
	ksRecorded := NewKnownSet()
	excluded := []string{
		"2026-12-24", "2026-12-25",
		"24/12/2026", "25/12/2026",
		"12/24/2026", "12/25/2026",
		"1/2/2027", "12/2/2026", "2/12/2026",
		"24-12-2026", "25-12-2026",
		"12-25-2026", "1-2-2027",
		"2026/12/24", "2026/12/25", "2027/1/2",
		"2026.12.24", "2026.12.25", "2027.1.2",
		"24.12.2026", "25.12.2026", "1.2.2027",
		"1/2/2027 10:00:00",
		"24-Dec-2026", "25-Dec-2026",
		"2026-Dec-24", "2026-Dec-25",
		"2026-11", "2026-12",
		"2026.11", "2026.12",
		"2026/11", "2026/12",
		"2026Q4", "2027Q1",
		"2026-Q4", "2027-Q1",
		"2026W52", "2027W01",
		"2026-W52", "2027-W01",
		"January", "February", "March", "April", "May", "June",
		"July", "August", "September", "October", "November", "December",
		"Jan", "Feb", "Mar", "Apr", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec",
		"2026", "2027",
		"20261225", "202612", "202651",
	}
	ansRec := NewKnownSet()
	reqRec := NewKnownSet()
	for _, val := range excluded {
		ansRec.AddAnswer(val)
		ansRec.AddAnswerScalar(val)
		ansRec.AddAnswerTokensFromText(`{"v":"` + val + `","path":"reports/` + val + `/summary"}`)
		reqRec.AddRequest(val)
		reqRec.AddRequestScalar(val)
		reqRec.AddRequestTokensFromText(`{"v":"` + val + `"}`)
		ksRecorded.AddRecorded("mock-other", val)
		ksRecorded.AddRecordedTokensFromText("mock-other", `{"v":"`+val+`"}`)
	}
	// Far-from-clock 8-digit/6-digit numbers, invalid calendar dates, and normal strings remain indexed.
	mustStayIndexed := []string{
		"19991231",
		"20200101",
		"12345678",
		"202012",
		"order-static-9999",
		"99/99/2026",
		"13/25/2026",
		"02/30/2026",
		"02/29/2026",
	}
	for _, val := range mustStayIndexed {
		ansRec.AddAnswerScalar(val)
	}
	// Test SetRecordedAt called AFTER AddRecorded / AddAnswer (prunes near-clock
	// compact calendar tokens while preserving explicit inbound entries).
	ksRecorded.SetRecordedAt(recAt)
	for _, val := range excluded {
		require.False(t, ksRecorded.FromOutside(val), "post-Add SetRecordedAt must prune %q from FromOutside", val)
		require.False(t, ksRecorded.InRecordedSet(val), "post-Add SetRecordedAt must prune %q from InRecordedSet", val)
	}

	// Test AddAnswer -> SetRecordedAt -> Freeze (including inbound preservation).
	ksPost := NewKnownSet()
	ksPost.AddInbound("20261224")
	ksPost.AddAnswer("20261224")
	ksPost.AddAnswer("20261225")
	ksPost.AddAnswer("19991231")
	ksPost.SetRecordedAt(recAt)
	ksPost.Freeze()
	require.True(t, ksPost.FromOutside("20261224"), "pure inbound compact date must be preserved on SetRecordedAt")
	require.False(t, ksPost.InRecordedSet("20261224"), "recorded bit must be pruned on SetRecordedAt")
	require.False(t, ksPost.FromOutside("20261225"), "recorded-only near-clock compact date must be pruned on SetRecordedAt")
	require.False(t, ksPost.InRecordedSet("20261225"), "recorded-only near-clock compact date must be pruned on SetRecordedAt")
	require.True(t, ksPost.FromOutside("19991231"), "far-from-clock number must stay indexed")

	// Test SetRecordedAt -> MergeMockOrigin (synthetic order) -> Freeze.
	ksSynth := NewKnownSet()
	ksSynth.SetRecordedAt(recAt)
	reqSynth := NewKnownSet()
	reqSynth.AddRequest("20261224")
	respSynth := NewKnownSet()
	respSynth.AddAnswer("20261225")
	respSynth.AddAnswer("19991231")
	ksSynth.MergeMockOrigin(reqSynth, respSynth)
	ksSynth.Freeze()
	require.False(t, ksSynth.InRecordedSet("20261224"), "SetRecordedAt + MergeMockOrigin must exclude near-clock request compact date")
	require.False(t, ksSynth.FromOutside("20261225"), "SetRecordedAt + MergeMockOrigin must exclude near-clock answer compact date")
	require.True(t, ksSynth.FromOutside("19991231"), "far-from-clock answer number must stay indexed after MergeMockOrigin")

	// Test Monday 2027-01-04 recording with week-0 answer "202700".
	monJan4 := time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC)
	ksWeek0 := NewKnownSet()
	ansWeek0 := NewKnownSet()
	ansWeek0.AddAnswer("202700")
	ansWeek0.AddAnswer("202000")
	ksWeek0.MergeMockOriginAtStream(nil, ansWeek0, monJan4.Add(-2*time.Second).UnixNano(), monJan4.Add(-time.Second).UnixNano(), false)
	ksWeek0.Freeze()
	require.False(t, ksWeek0.FromOutside("202700"), "Monday 2027-01-04 recording must exclude near-clock week-0 value 202700")
	require.True(t, ksWeek0.FromOutside("202000"), "far-from-clock 202000 must remain indexed")

	// Also test AddRecorded with recordedAt set on ksRecorded directly.
	ksRecorded.Reset()
	ksRecorded.SetRecordedAt(recAt)
	for _, val := range excluded {
		ksRecorded.AddRecorded("mock-other", val)
		ksRecorded.AddRecordedTokensFromText("mock-other", `{"v":"`+val+`"}`)
	}
	ksRecorded.MergeMockOriginAtStream(reqRec, ansRec, recAt.Add(-2*time.Second).UnixNano(), recAt.Add(-time.Second).UnixNano(), false)
	for _, phase := range []string{"mutable", "frozen"} {
		if phase == "frozen" {
			ksRecorded.Freeze()
		}
		for _, val := range excluded {
			require.False(t, ksRecorded.FromOutside(val), "%s: %q must never enter recorded FromOutside", phase, val)
			require.False(t, ksRecorded.InRecordedSet(val), "%s: %q must never enter recorded InRecordedSet", phase, val)
		}
		for _, val := range mustStayIndexed {
			require.True(t, ksRecorded.FromOutside(val), "%s: %q must stay indexed in FromOutside", phase, val)
			require.True(t, ksRecorded.InRecordedSet(val), "%s: %q must stay indexed in InRecordedSet", phase, val)
		}
	}

	// AddInbound still indexes padded and unpadded slash/dash non-ISO dates.
	ksInboundDates := NewKnownSet()
	inboundDates := []string{"12/25/2026", "1/2/2027", "25-12-2026", "2026/12/25", "1.2.2027"}
	for _, val := range inboundDates {
		ksInboundDates.AddInbound(val)
	}
	for _, phase := range []string{"mutable", "frozen"} {
		if phase == "frozen" {
			ksInboundDates.Freeze()
		}
		for _, val := range inboundDates {
			require.True(t, ksInboundDates.FromOutside(val), "%s: AddInbound must still index %q", phase, val)
		}
	}

	// Cross-mock collision regression: when "2026-12", "2026.12.25",
	// "25-Dec-2026", "2026/12", "12/25/2026", "25-12-2026", or "2026/12/25"
	// appeared in another recorded answer and recorded request, the live value
	// is not treated as known.
	ksCross := NewKnownSet()
	otherAns := NewKnownSet()
	otherAns.AddAnswerTokensFromText(`{"months":["2026-11","2026-12","2026/11","2026/12"],"dot":"2026.12.25","named":"25-Dec-2026","us":"12/25/2026","usUnpadded":"1/2/2027","dmyDash":"25-12-2026","ymdSlash":"2026/12/25","month":"December","year":"2027"}`)
	otherAns.AddAnswerScalar("2026-12")
	otherAns.AddAnswerScalar("2026.12.25")
	otherAns.AddAnswerScalar("25-Dec-2026")
	otherAns.AddAnswerScalar("2026/12")
	otherAns.AddAnswerScalar("12/25/2026")
	otherAns.AddAnswerScalar("1/2/2027")
	otherAns.AddAnswerScalar("25-12-2026")
	otherAns.AddAnswerScalar("2026/12/25")
	otherReq := NewKnownSet()
	otherReq.AddRequestTokensFromText(`{"period":"2026-12","slash":"2026/12","dot":"2026.12.25","named":"25-Dec-2026","us":"12/25/2026","usUnpadded":"1/2/2027","dmyDash":"25-12-2026","ymdSlash":"2026/12/25"}`)
	otherReq.AddRequestScalar("2026-12")
	otherReq.AddRequestScalar("2026.12.25")
	otherReq.AddRequestScalar("25-Dec-2026")
	otherReq.AddRequestScalar("2026/12")
	otherReq.AddRequestScalar("12/25/2026")
	otherReq.AddRequestScalar("1/2/2027")
	otherReq.AddRequestScalar("25-12-2026")
	otherReq.AddRequestScalar("2026/12/25")
	ksCross.MergeMockOriginAtStream(otherReq, otherAns, recAt.Add(-2*time.Second).UnixNano(), recAt.Add(-time.Second).UnixNano(), false)
	ksCross.Freeze()

	crossOpts := func(rAt, nAt time.Time) Options {
		return Options{
			RecordedAt:           rAt,
			Now:                  nAt,
			IsKnownValue:         ksCross.FromOutside,
			IsKnownRecordedValue: ksCross.InRecordedSet,
			WasAnsweredBefore:    ksCross.AnsweredBefore,
		}
	}

	// Year-month "2026-11" vs "2026-12" and "2026/11" vs "2026/12" -> VerdictUnclear both ways.
	for _, pair := range [][2]string{{"2026-11", "2026-12"}, {"2026/11", "2026/12"}} {
		vFwd, _, rFwd := MatchFieldValueVerdict("period", pair[0], pair[1], crossOpts(recAt, nextMonthNow))
		require.Equal(t, VerdictUnclear, vFwd, "cross-mock %q vs %q forward got %s (%q)", pair[0], pair[1], vFwd, rFwd)
		vRev, _, rRev := MatchFieldValueVerdict("period", pair[1], pair[0], crossOpts(nextMonthNow, recAt))
		require.Equal(t, VerdictUnclear, vRev, "cross-mock %q vs %q reverse got %s (%q)", pair[1], pair[0], vRev, rRev)
	}

	// Slash/dash non-ISO dates when tomorrow's date is in another recorded mock -> VerdictUnclear both ways.
	day1 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	for _, pair := range [][2]string{
		{"12/24/2026", "12/25/2026"},
		{"12/24/2026", "1/2/2027"},
		{"24-12-2026", "25-12-2026"},
		{"2026/12/24", "2026/12/25"},
	} {
		vFwd, _, rFwd := MatchFieldValueVerdict("date", pair[0], pair[1], crossOpts(day1, day2))
		require.Equal(t, VerdictUnclear, vFwd, "cross-mock %q vs %q forward got %s (%q)", pair[0], pair[1], vFwd, rFwd)
		vRev, _, rRev := MatchFieldValueVerdict("date", pair[1], pair[0], crossOpts(day2, day1))
		require.Equal(t, VerdictUnclear, vRev, "cross-mock %q vs %q reverse got %s (%q)", pair[1], pair[0], vRev, rRev)
	}

	// Dot and named-month dates when tomorrow's date is in another recorded mock:
	// VerdictAppMinted when matching today's clock, VerdictUnclear otherwise (both ways).
	later1 := time.Date(2027, 2, 1, 10, 0, 0, 0, time.UTC)
	later2 := time.Date(2027, 2, 2, 10, 0, 0, 0, time.UTC)
	for _, pair := range [][2]string{{"2026.12.24", "2026.12.25"}, {"24-Dec-2026", "25-Dec-2026"}} {
		vAppFwd, kAppFwd, rAppFwd := MatchFieldValueVerdict("date", pair[0], pair[1], crossOpts(day1, day2))
		require.Equal(t, VerdictAppMinted, vAppFwd, "cross-mock today %q vs %q forward got %s (%q)", pair[0], pair[1], vAppFwd, rAppFwd)
		require.Equal(t, KindTimestamp, kAppFwd)
		vAppRev, kAppRev, rAppRev := MatchFieldValueVerdict("date", pair[1], pair[0], crossOpts(day2, day1))
		require.Equal(t, VerdictAppMinted, vAppRev, "cross-mock today %q vs %q reverse got %s (%q)", pair[1], pair[0], vAppRev, rAppRev)
		require.Equal(t, KindTimestamp, kAppRev)

		vUncFwd, _, rUncFwd := MatchFieldValueVerdict("date", pair[0], pair[1], crossOpts(later1, later2))
		require.Equal(t, VerdictUnclear, vUncFwd, "cross-mock non-today %q vs %q forward got %s (%q)", pair[0], pair[1], vUncFwd, rUncFwd)
		vUncRev, _, rUncRev := MatchFieldValueVerdict("date", pair[1], pair[0], crossOpts(later2, later1))
		require.Equal(t, VerdictUnclear, vUncRev, "cross-mock non-today %q vs %q reverse got %s (%q)", pair[1], pair[0], vUncRev, rUncRev)
	}

	// Missing RecordedAt on a year-month pair returns VerdictUnclear with the
	// standard missing-request-time reason.
	vNoRec, _, reasonNoRec := MatchFieldValueVerdict("period", "2026-11", "2026-12", Options{Now: nextMonthNow})
	require.Equal(t, VerdictUnclear, vNoRec)
	require.Equal(t, "recording has no request time", reasonNoRec)
}

func TestDynamicVal_TurnOfYearCalendarPeriods(t *testing.T) {
	buildOpts := func(rec string, rAt, nAt time.Time) Options {
		ks := NewKnownSet()
		ans := NewKnownSet()
		// Include next-year period tokens in another recorded answer so any
		// regression that indexes years/quarters/weeks/non-ISO dates fails here.
		ans.AddAnswerTokensFromText(`{"tenant":"acme","id":"known-carried-id-0001","year":"2027","quarter":"2027Q1","quarterDash":"2027-Q1","week":"2027W01","weekDash":"2027-W01","usDate":"12/25/2026","dmyDash":"25-12-2026","ymdSlash":"2026/12/25"}`)
		ks.MergeMockOriginAtStream(nil, ans, rAt.Add(-2*time.Second).UnixNano(), rAt.Add(-time.Second).UnixNano(), false)
		if rec != "" {
			req := NewKnownSet()
			req.AddRequestScalar(rec)
			req.AddRequestTokensFromText(rec)
			ks.MergeMockOriginAtStream(req, nil, rAt.UnixNano(), rAt.Add(5*time.Millisecond).UnixNano(), false)
		}
		ks.Freeze()
		return Options{
			RecordedAt:           rAt,
			Now:                  nAt,
			IsKnownValue:         ks.FromOutside,
			IsKnownRecordedValue: ks.InRecordedSet,
			WasAnsweredBefore:    ks.AnsweredBefore,
		}
	}

	type periodRow struct {
		name  string
		field string
		rec   string
		live  string
		want  Verdict
	}

	runRowsBothWays := func(t *testing.T, rAt, nAt time.Time, rows []periodRow) {
		t.Helper()
		for _, tc := range rows {
			fwdOpts := buildOpts(tc.rec, rAt, nAt)
			vFwd, kFwd, rFwd := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, fwdOpts)
			require.Equal(t, tc.want, vFwd, "%s forward (%q vs %q, field=%q) got %s (%q), want %s", tc.name, tc.rec, tc.live, tc.field, vFwd, rFwd, tc.want)
			require.Equal(t, KindNone, kFwd)

			revOpts := buildOpts(tc.live, nAt, rAt)
			vRev, kRev, rRev := MatchFieldValueVerdict(tc.field, tc.live, tc.rec, revOpts)
			require.Equal(t, tc.want, vRev, "%s reverse (%q vs %q, field=%q) got %s (%q), want %s", tc.name, tc.live, tc.rec, tc.field, vRev, rRev, tc.want)
			require.Equal(t, KindNone, kRev)
		}
	}

	// 1. 24 Dec 2026 <-> 2 Jan 2027 (turn of the year).
	t.Run("dec24_to_jan2", func(t *testing.T) {
		dec24 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		jan2 := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)

		rows := []periodRow{
			// Years: current, last (-1), next (+1).
			{"year_current", "year", "2026", "2027", VerdictUnclear},
			{"year_current_unnamed", "", "2026", "2027", VerdictUnclear},
			{"year_last", "fiscal_year", "2025", "2026", VerdictUnclear},
			{"year_next", "target_year", "2027", "2028", VerdictUnclear},

			// Compact and delimited year-months + MySQL YEARWEEK: current, last (-1), next (+1).
			{"compact_ym_current", "period", "202612", "202701", VerdictUnclear},
			{"compact_ym_last", "period", "202611", "202612", VerdictUnclear},
			{"compact_ym_next", "period", "202701", "202702", VerdictUnclear},
			{"mysql_yearweek_current", "yearweek", "202652", "202701", VerdictUnclear},
			{"mysql_yearweek_last", "yearweek", "202651", "202652", VerdictUnclear},
			{"dash_ym_current", "period", "2026-12", "2027-01", VerdictUnclear},
			{"slash_ym_current", "period", "2026/12", "2027/01", VerdictUnclear},
			{"dot_ym_current", "period", "2026.12", "2027.01", VerdictUnclear},

			// Quarters: compact, dash, slash, underscore, lowercase, last (-1), next (+1).
			{"quarter_compact", "quarter", "2026Q4", "2027Q1", VerdictUnclear},
			{"quarter_dash", "quarter", "2026-Q4", "2027-Q1", VerdictUnclear},
			{"quarter_slash", "quarter", "2026/Q4", "2027/Q1", VerdictUnclear},
			{"quarter_underscore", "quarter", "2026_Q4", "2027_Q1", VerdictUnclear},
			{"quarter_lower_compact", "quarter", "2026q4", "2027q1", VerdictUnclear},
			{"quarter_lower_dash", "quarter", "2026-q4", "2027-q1", VerdictUnclear},
			{"quarter_last", "quarter", "2026Q3", "2026Q4", VerdictUnclear},
			{"quarter_next", "quarter", "2027Q1", "2027Q2", VerdictUnclear},
			{"quarter_next_dash", "quarter", "2027-Q1", "2027-Q2", VerdictUnclear},
			// Separated quarters and week tokens stay VerdictUnclear (never newly refused).
			{"quarter_dash_last_year_run_c", "quarter", "2025-Q4", "2026-Q1", VerdictUnclear},
			{"quarter_dash_non_matching", "quarter", "2026-Q1", "2027-Q1", VerdictUnclear},
			{"quarter_mismatched_sep", "quarter", "2026Q4", "2027-Q1", VerdictUnclear},
			{"mixed_quarter_vs_week", "period", "2026Q4", "2027W01", VerdictUnclear},
			{"mixed_quarter_dash_vs_week_dash", "period", "2026-Q4", "2027-W01", VerdictUnclear},

			// Weeks: ISO and calendar year-turn, dash/slash/underscore, lowercase, last (-1), next (+1), and non-clock weeks.
			{"week_compact_w52_w01", "week", "2026W52", "2027W01", VerdictUnclear},
			{"week_dash_w52_w01", "week", "2026-W52", "2027-W01", VerdictUnclear},
			{"week_slash_w52_w01", "week", "2026/W52", "2027/W01", VerdictUnclear},
			{"week_underscore_w52_w01", "week", "2026_W52", "2027_W01", VerdictUnclear},
			{"week_lower_w52_w01", "week", "2026w52", "2027w01", VerdictUnclear},
			{"week_iso_w52_w53", "week", "2026W52", "2026W53", VerdictUnclear},
			{"week_dash_iso_w52_w53", "week", "2026-W52", "2026-W53", VerdictUnclear},
			{"week_last_w51_w52", "week", "2026W51", "2026W52", VerdictUnclear},
			{"week_next_w53_w01", "week", "2026W53", "2027W01", VerdictUnclear},
			{"week_non_clock_w10", "week", "2026W10", "2027W01", VerdictUnclear},
			{"week_dash_non_clock_w10", "week", "2026-W10", "2027-W01", VerdictUnclear},
			{"week_mismatched_offset_unclear", "week", "2026W51", "2027W01", VerdictUnclear},
			{"week_mismatched_sep_unclear", "week", "2026W52", "2027-W01", VerdictUnclear},

			// Bare month under explicit month/mm field names.
			{"bare_month_unpadded", "month", "12", "1", VerdictUnclear},
			{"bare_month_padded", "month", "12", "01", VerdictUnclear},
			{"bare_month_mm", "mm", "12", "1", VerdictUnclear},
			{"bare_month_birth_mm", "birth_mm", "12", "1", VerdictUnclear},
			{"bare_month_exp_mm", "exp_mm", "12", "01", VerdictUnclear},
			{"bare_month_start_mm", "start_mm", "12", "1", VerdictUnclear},
			{"bare_month_billing_month", "billing_month", "12", "1", VerdictUnclear},
			{"bare_month_camel", "billingMonth", "12", "01", VerdictUnclear},
			{"bare_month_number", "monthNumber", "12", "1", VerdictUnclear},
			{"bare_month_number_snake", "month_number", "12", "1", VerdictUnclear},
			{"bare_month_num", "monthNum", "12", "1", VerdictUnclear},
			{"bare_month_min", "minMonth", "12", "1", VerdictUnclear},
			{"bare_month_of_year", "month_of_year", "12", "1", VerdictUnclear},
			{"bare_month_last", "month", "11", "12", VerdictUnclear},
			{"bare_month_next", "mm", "1", "2", VerdictUnclear},

			// Bare day under explicit day/dd field names.
			{"bare_day_unpadded", "day", "24", "2", VerdictUnclear},
			{"bare_day_padded", "dd", "24", "02", VerdictUnclear},
			{"bare_day_date_dd", "date_dd", "24", "2", VerdictUnclear},
			{"bare_day_end_dd", "end_dd", "24", "02", VerdictUnclear},
			{"bare_day_due_day", "due_day", "24", "2", VerdictUnclear},
			{"bare_day_due_dash", "due-day", "24", "2", VerdictUnclear},
			{"bare_day_of_month", "day_of_month", "24", "2", VerdictUnclear},
			{"bare_day_yesterday", "day", "23", "1", VerdictUnclear},
			{"bare_day_tomorrow", "dd", "25", "3", VerdictUnclear},

			// Bare week under explicit week/iso_week field names.
			{"bare_week_unpadded", "week", "52", "1", VerdictUnclear},
			{"bare_week_padded", "iso_week", "52", "01", VerdictUnclear},
			{"bare_week_iso_52_53", "isoWeek", "52", "53", VerdictUnclear},
			{"bare_week_num", "weekNum", "52", "1", VerdictUnclear},
			{"bare_week_number", "weekNumber", "52", "1", VerdictUnclear},
			{"bare_week_no", "week_no", "52", "1", VerdictUnclear},
			{"bare_week_of_year", "week_of_year", "52", "1", VerdictUnclear},
			{"bare_week_last", "week", "51", "52", VerdictUnclear},
			{"bare_week_next", "iso_week", "53", "1", VerdictUnclear},

			// Calendar unit after min/max and bare Q4 -> Q1 in non-quarter fields.
			{"max_year", "maxYear", "2026", "2027", VerdictUnclear},
			{"bare_q_period", "period", "Q4", "Q1", VerdictUnclear},
			{"bare_q_unnamed", "", "Q4", "Q1", VerdictUnclear},

			// Positive period-range and year-to-date rows.
			{"year_last_3_years_from", "year", "2024", "2025", VerdictUnclear},
			{"compact_ym_ytd_first_month", "period", "202601", "202701", VerdictUnclear},
			{"mysql_yearweek_mode0_turn", "yearweek", "202651", "202701", VerdictUnclear},
			{"quarter_ytd_first_quarter", "quarter", "2026Q1", "2027Q1", VerdictUnclear},

			// Negative controls: MUST stay VerdictDifferent.
			{"neg_year_mismatched_offset", "year", "2025", "2027", VerdictDifferent},
			{"neg_year_beyond_10", "year", "2010", "2011", VerdictDifferent},
			{"neg_plain_numbers", "count", "100", "200", VerdictDifferent},
			{"neg_compact_ym_mismatched_offset", "period", "202611", "202701", VerdictDifferent},
			{"neg_compact_ym_beyond_24", "period", "202401", "202402", VerdictDifferent},
			{"neg_mysql_yearweek_stale", "yearweek", "202610", "202701", VerdictDifferent},
			{"neg_mysql_yearweek_wrong_offset", "yearweek", "202640", "202701", VerdictDifferent},
			{"neg_quarter_q2_to_q1", "quarter", "2026Q2", "2027Q1", VerdictDifferent},
			{"neg_quarter_mismatched_offset", "quarter", "2026Q3", "2027Q1", VerdictDifferent},
			{"neg_quarter_mismatched_case", "quarter", "2026Q4", "2027q1", VerdictDifferent},
			{"neg_bare_month_count", "count", "12", "1", VerdictDifferent},
			{"neg_bare_month_page", "page", "12", "1", VerdictDifferent},
			{"neg_bare_month_status_code", "status_code", "12", "1", VerdictDifferent},
			{"neg_bare_month_id", "id", "12", "1", VerdictDifferent},
			{"neg_bare_month_empty_field", "", "12", "1", VerdictDifferent},
			{"neg_bare_month_command", "command", "12", "1", VerdictDifferent},
			{"neg_bare_month_summary", "summary", "12", "1", VerdictDifferent},
			{"neg_bare_month_term_months", "term_months", "12", "1", VerdictDifferent},
			{"neg_bare_month_months_plural", "months", "12", "1", VerdictDifferent},
			{"neg_bare_month_total", "month_total", "12", "1", VerdictDifferent},
			{"neg_bare_month_limit", "month_limit", "12", "1", VerdictDifferent},
			{"neg_bare_month_width_mm", "width_mm", "12", "1", VerdictDifferent},
			{"neg_bare_month_rain_mm", "rain_mm", "12", "1", VerdictDifferent},
			{"neg_bare_month_height_mm", "height_mm", "12", "1", VerdictDifferent},
			{"neg_bare_month_size_mm", "size_mm", "12", "1", VerdictDifferent},
			{"neg_bare_month_monthly_total", "monthly_total", "12", "1", VerdictDifferent},
			{"neg_bare_day_address", "address", "24", "2", VerdictDifferent},
			{"neg_bare_day_middle", "middle", "24", "2", VerdictDifferent},
			{"neg_bare_day_padding", "padding", "24", "2", VerdictDifferent},
			{"neg_bare_day_odd", "odd", "24", "2", VerdictDifferent},
			{"neg_bare_day_of_week", "day_of_week", "24", "2", VerdictDifferent},
			{"neg_bare_day_trial_days", "trial_days", "24", "2", VerdictDifferent},
			{"neg_bare_day_days_plural", "days", "24", "2", VerdictDifferent},
			{"neg_bare_day_rate", "day_rate", "24", "2", VerdictDifferent},
			{"neg_bare_day_count", "day_count", "24", "2", VerdictDifferent},
			{"neg_bare_day_week_day", "week_day", "24", "2", VerdictDifferent},
			{"neg_bare_day_weekDay", "weekDay", "24", "2", VerdictDifferent},
			{"neg_bare_day_weekday", "weekday", "24", "2", VerdictDifferent},
			{"neg_bare_day_addr_dd", "addr_dd", "24", "2", VerdictDifferent},
			{"neg_bare_day_daily_limit", "daily_limit", "24", "2", VerdictDifferent},
			{"neg_bare_day_weekday_count", "weekday_count", "24", "2", VerdictDifferent},
			{"neg_bare_week_count", "count", "52", "1", VerdictDifferent},
			{"neg_bare_week_plural", "weeks", "52", "1", VerdictDifferent},
			{"neg_bare_week_ww", "ww", "52", "1", VerdictDifferent},
			{"neg_bare_week_price", "week_price", "52", "1", VerdictDifferent},
			{"neg_bare_month_wrong_offset", "month", "11", "1", VerdictDifferent},
			{"neg_bare_month_stale", "month", "6", "1", VerdictDifferent},
			{"neg_bare_day_stale", "day", "10", "2", VerdictDifferent},
			{"neg_bare_day_opposite_offset", "day", "23", "3", VerdictDifferent},
			{"neg_bare_day_two_day_stale", "day", "22", "2", VerdictDifferent},
			{"neg_bare_week_stale", "week", "10", "1", VerdictDifferent},
		}
		runRowsBothWays(t, dec24, jan2, rows)

		// Weekly report Run A (4 weeks ago), Run B (Python %Y-W%W), and d1/d2
		// week sequence stay VerdictUnclear (both ways).
		dec31 := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
		jan4 := time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC)
		jan5 := time.Date(2027, 1, 5, 10, 0, 0, 0, time.UTC)
		runRowsBothWays(t, dec24, dec31, []periodRow{
			{"run_a_four_weeks_ago", "week", "2026-W48", "2026-W49", VerdictUnclear},
			{"d1_d2_week_sequence", "week", "2026-W51", "2026-W53", VerdictUnclear},
		})
		runRowsBothWays(t, dec24, jan5, []periodRow{
			{"run_b_python_strftime_w", "week", "2026-W51", "2027-W01", VerdictUnclear},
		})
		runRowsBothWays(t, dec24, jan4, []periodRow{
			{"mysql_yearweek_iso_turn", "yearweek", "202652", "202701", VerdictUnclear},
		})

		// Same-day clocks MUST keep year/month/quarter/day turnover as VerdictDifferent.
		runRowsBothWays(t, dec24, dec24.Add(time.Hour), []periodRow{
			{"same_day_year", "year", "2026", "2027", VerdictDifferent},
			{"same_day_compact_ym", "period", "202612", "202701", VerdictDifferent},
			{"same_day_quarter", "quarter", "2026Q4", "2027Q1", VerdictDifferent},
			{"same_day_bare_month", "month", "12", "1", VerdictDifferent},
		})
		dec24Noon := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
		runRowsBothWays(t, dec24Noon, dec24Noon.Add(time.Minute), []periodRow{
			{"same_day_day_24_25", "day", "24", "25", VerdictDifferent},
			{"same_day_day_23_25", "day", "23", "25", VerdictDifferent},
		})
		dec31Early := time.Date(2026, 12, 31, 1, 0, 0, 0, time.UTC)
		runRowsBothWays(t, dec31Early, dec31Early.Add(time.Minute), []periodRow{
			{"same_day_dec31_year", "year", "2026", "2027", VerdictDifferent},
			{"same_day_dec31_compact_ym", "period", "202612", "202701", VerdictDifferent},
			{"same_day_dec31_mysql_yw", "yearweek", "202653", "202701", VerdictDifferent},
			{"same_day_dec31_quarter", "quarter", "2026Q4", "2027Q1", VerdictDifferent},
			{"same_day_dec31_month", "month", "12", "1", VerdictDifferent},
		})

		// Missing RecordedAt refuses plain numbers and compact quarters, while
		// weeks and separated quarters stay VerdictUnclear (Run D).
		for _, tc := range []struct{ field, rec, live string }{
			{"year", "2026", "2027"},
			{"period", "202612", "202701"},
			{"yearweek", "202652", "202701"},
			{"quarter", "2026Q4", "2027Q1"},
			{"month", "12", "1"},
			{"day", "24", "2"},
			{"week", "52", "1"},
		} {
			v, _, r := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, Options{Now: jan2})
			require.Equal(t, VerdictDifferent, v, "zero RecordedAt (%q vs %q, field=%q) got %s (%q)", tc.rec, tc.live, tc.field, v, r)
		}
		for _, tc := range []struct{ field, rec, live string }{
			{"quarter", "2026-Q4", "2027-Q1"},
			{"week", "2026W52", "2027W01"},
			{"week", "2026-W52", "2027-W01"},
		} {
			v, _, r := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, Options{Now: jan2})
			require.Equal(t, VerdictUnclear, v, "zero RecordedAt Run D (%q vs %q, field=%q) got %s (%q)", tc.rec, tc.live, tc.field, v, r)
		}

		// Rule 1 runs before the known check, so clock-matching calendar periods
		// return VerdictUnclear even when present in inbound; non-today inbound
		// dates stay VerdictDifferent.
		ksIn := NewKnownSet()
		ksIn.AddInbound("2027")
		ksIn.AddInbound("2027Q1")
		ksIn.AddInbound("12/25/2026")
		ksIn.Freeze()
		inOpts := Options{RecordedAt: dec24, Now: jan2, IsKnownValue: ksIn.FromOutside, IsKnownRecordedValue: ksIn.InRecordedSet}
		for _, tc := range []struct {
			field, rec, live string
			want             Verdict
		}{
			{"year", "2026", "2027", VerdictUnclear},
			{"quarter", "2026Q4", "2027Q1", VerdictUnclear},
			{"date", "12/24/2026", "12/25/2026", VerdictDifferent},
		} {
			v, _, r := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, inOpts)
			require.Equal(t, tc.want, v, "inbound known %q vs %q got %s (%q)", tc.rec, tc.live, v, r)
		}
	})

	// 2. 31 Dec 2026 23:30 in Asia/Kolkata (+05:30) and America/New_York (-05:00)
	//    -> 1 Jan 2027 and 2 Jan 2027 (both local Location and UTC-normalized).
	t.Run("dec31_2330_timezones", func(t *testing.T) {
		ist := time.FixedZone("Asia/Kolkata", 5*3600+30*60)
		est := time.FixedZone("America/New_York", -5*3600)

		tzCases := []struct {
			name    string
			recAt   time.Time
			nowAt   time.Time
			liveDay string
		}{
			{
				name:    "kolkata_local_to_jan1",
				recAt:   time.Date(2026, 12, 31, 23, 30, 0, 0, ist),
				nowAt:   time.Date(2027, 1, 1, 0, 30, 0, 0, ist),
				liveDay: "1",
			},
			{
				name:    "kolkata_utc_pod_to_jan1",
				recAt:   time.Date(2026, 12, 31, 23, 30, 0, 0, ist).UTC(),
				nowAt:   time.Date(2027, 1, 1, 0, 30, 0, 0, ist).UTC(),
				liveDay: "1",
			},
			{
				name:    "kolkata_local_to_jan2",
				recAt:   time.Date(2026, 12, 31, 23, 30, 0, 0, ist),
				nowAt:   time.Date(2027, 1, 2, 10, 0, 0, 0, ist),
				liveDay: "2",
			},
			{
				name:    "newyork_local_to_jan1",
				recAt:   time.Date(2026, 12, 31, 23, 30, 0, 0, est),
				nowAt:   time.Date(2027, 1, 1, 0, 30, 0, 0, est),
				liveDay: "1",
			},
			{
				name:    "newyork_utc_pod_to_jan1",
				recAt:   time.Date(2026, 12, 31, 23, 30, 0, 0, est).UTC(),
				nowAt:   time.Date(2027, 1, 1, 0, 30, 0, 0, est).UTC(),
				liveDay: "1",
			},
			{
				name:    "newyork_local_to_jan2",
				recAt:   time.Date(2026, 12, 31, 23, 30, 0, 0, est),
				nowAt:   time.Date(2027, 1, 2, 10, 0, 0, 0, est),
				liveDay: "2",
			},
		}
		for _, tc := range tzCases {
			t.Run(tc.name, func(t *testing.T) {
				runRowsBothWays(t, tc.recAt, tc.nowAt, []periodRow{
					{"year", "year", "2026", "2027", VerdictUnclear},
					{"compact_ym", "period", "202612", "202701", VerdictUnclear},
					{"mysql_yearweek", "yearweek", "202653", "202701", VerdictUnclear},
					{"dash_ym", "period", "2026-12", "2027-01", VerdictUnclear},
					{"quarter", "quarter", "2026Q4", "2027Q1", VerdictUnclear},
					{"quarter_dash", "quarter", "2026-Q4", "2027-Q1", VerdictUnclear},
					{"week", "week", "2026W53", "2027W01", VerdictUnclear},
					{"week_dash", "week", "2026-W53", "2027-W01", VerdictUnclear},
					{"bare_month", "month", "12", "1", VerdictUnclear},
					{"bare_mm", "mm", "12", "01", VerdictUnclear},
					{"bare_day", "day", "31", tc.liveDay, VerdictUnclear},
					{"bare_dd", "dd", "31", "0" + tc.liveDay, VerdictUnclear},
					{"bare_week", "iso_week", "53", "1", VerdictUnclear},
					{"neg_year_2025_2027", "year", "2025", "2027", VerdictDifferent},
					{"quarter_ytd_q1", "quarter", "2026Q1", "2027Q1", VerdictUnclear},
					{"neg_quarter_q2_q1", "quarter", "2026Q2", "2027Q1", VerdictDifferent},
					{"week_non_clock_w10_unclear", "week", "2026W10", "2027W01", VerdictUnclear},
					{"neg_bare_month_command", "command", "12", "1", VerdictDifferent},
					{"neg_bare_day_address", "address", "31", tc.liveDay, VerdictDifferent},
				})
			})
		}
	})

	// 3. 28 Feb 2026 <-> 1 Mar 2026 and leap year 29 Feb 2028 <-> 1 Mar 2028.
	t.Run("feb_to_mar_boundaries", func(t *testing.T) {
		feb28 := time.Date(2026, 2, 28, 12, 0, 0, 0, time.UTC)
		mar1 := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
		runRowsBothWays(t, feb28, mar1, []periodRow{
			{"compact_ym", "period", "202602", "202603", VerdictUnclear},
			{"compact_ym_last", "period", "202601", "202602", VerdictUnclear},
			{"compact_ym_next", "period", "202603", "202604", VerdictUnclear},
			{"dash_ym", "period", "2026-02", "2026-03", VerdictUnclear},
			{"bare_month_unpadded", "month", "2", "3", VerdictUnclear},
			{"bare_month_padded", "mm", "02", "03", VerdictUnclear},
			{"bare_month_billing", "billing_month", "2", "3", VerdictUnclear},
			{"bare_day_unpadded", "day", "28", "1", VerdictUnclear},
			{"bare_day_padded", "dd", "28", "01", VerdictUnclear},
			{"bare_day_due", "due_day", "28", "1", VerdictUnclear},
			{"bare_day_of_month", "day_of_month", "28", "1", VerdictUnclear},
			{"bare_day_yesterday", "day", "27", "28", VerdictUnclear},
			{"neg_compact_ym_skip", "period", "202602", "202604", VerdictDifferent},
			{"neg_bare_day_count", "count", "28", "1", VerdictDifferent},
			{"neg_bare_day_page", "page", "28", "1", VerdictDifferent},
			{"neg_bare_day_address", "address", "28", "1", VerdictDifferent},
			{"neg_bare_day_padding", "padding", "28", "1", VerdictDifferent},
			{"neg_bare_day_odd", "odd", "28", "1", VerdictDifferent},
			{"neg_bare_day_empty", "", "28", "1", VerdictDifferent},
			{"neg_bare_month_command", "command", "2", "3", VerdictDifferent},
			{"neg_bare_month_summary", "summary", "02", "03", VerdictDifferent},
			{"neg_bare_month_empty", "", "2", "3", VerdictDifferent},
		})

		feb29 := time.Date(2028, 2, 29, 12, 0, 0, 0, time.UTC)
		mar1Leap := time.Date(2028, 3, 1, 12, 0, 0, 0, time.UTC)
		runRowsBothWays(t, feb29, mar1Leap, []periodRow{
			{"leap_compact_ym", "period", "202802", "202803", VerdictUnclear},
			{"leap_bare_month_unpadded", "month", "2", "3", VerdictUnclear},
			{"leap_bare_month_padded", "mm", "02", "03", VerdictUnclear},
			{"leap_bare_day_unpadded", "day", "29", "1", VerdictUnclear},
			{"leap_bare_day_padded", "dd", "29", "01", VerdictUnclear},
			{"leap_bare_day_yesterday", "day", "28", "29", VerdictUnclear},
			{"leap_neg_day_count", "count", "29", "1", VerdictDifferent},
			{"leap_neg_day_address", "address", "29", "1", VerdictDifferent},
			{"leap_neg_month_command", "command", "2", "3", VerdictDifferent},
		})
	})
}

func TestDynamicVal_EmbeddedDelimitedDateKnownSet(t *testing.T) {
	day1 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	buildRollingOpts := func(recFrom, recTo string, rAt, nAt time.Time) (Options, *KnownSet) {
		ks := NewKnownSet()
		ans := NewKnownSet()
		ans.AddAnswerTokensFromText(`{"tenant":"acme","files":["acme_2026-12-24.csv","globex_2026-12-24.csv"],"backup":"backup_2026-12-24.tar.gz","url":"https://api.example.com/reports/2026-12-24/users/550e8400-e29b-41d4-a716-446655440000"}`)
		ans.AddAnswerScalar("acme_2026-12-24.csv")
		ans.AddAnswerScalar("globex_2026-12-24.csv")
		ans.AddAnswerScalar("backup_2026-12-24.tar.gz")
		ans.AddAnswerScalar("ord-20261224")
		req := NewKnownSet()
		body := fmt.Sprintf(`{"from":%q,"to":%q}`, recFrom, recTo)
		req.AddRequestTokensFromText(body)
		req.AddRequestScalar(recFrom)
		req.AddRequestScalar(recTo)
		ks.MergeMockOriginAtStream(nil, ans, rAt.Add(-2*time.Second).UnixNano(), rAt.Add(-time.Second).UnixNano(), false)
		ks.MergeMockOriginAtStream(req, nil, rAt.UnixNano(), rAt.Add(5*time.Millisecond).UnixNano(), false)
		ks.AddRecorded("mock-other", recFrom)
		ks.AddRecorded("mock-other", recTo)
		ks.AddRecordedTokensFromText("mock-other", body)
		ks.Freeze()
		return Options{
			RecordedAt:           rAt,
			Now:                  nAt,
			IsKnownValue:         ks.FromOutside,
			IsKnownRecordedValue: ks.InRecordedSet,
			WasAnsweredBefore:    ks.AnsweredBefore,
		}, ks
	}

	// Recorded dated filenames stay indexed in KnownSet so different-template
	// swaps (acme_2026-12-24.csv vs globex_2026-12-24.csv) are still refused.
	fwdOpts, ksFwd := buildRollingOpts("report-2026-12-23", "report-2026-12-24", day1, day2)
	require.True(t, ksFwd.FromOutside("acme_2026-12-24.csv"), "dated filename must stay indexed in KnownSet")
	require.True(t, ksFwd.FromOutside("globex_2026-12-24.csv"), "dated filename must stay indexed in KnownSet")
	require.True(t, ksFwd.InRecordedSet("report-2026-12-24"), "dated request value must stay indexed in KnownSet")

	// Rolling daily names in one request: recorded {"from":"report-2026-12-23","to":"report-2026-12-24"}
	// replayed one day later as {"from":"report-2026-12-24","to":"report-2026-12-25"} -> BOTH return VerdictUnclear (both ways).
	vFromFwd, _, rFromFwd := MatchFieldValueVerdict("from", "report-2026-12-23", "report-2026-12-24", fwdOpts)
	require.Equal(t, VerdictUnclear, vFromFwd, "rolling from forward got %s (%q)", vFromFwd, rFromFwd)
	vToFwd, _, rToFwd := MatchFieldValueVerdict("to", "report-2026-12-24", "report-2026-12-25", fwdOpts)
	require.Equal(t, VerdictUnclear, vToFwd, "rolling to forward got %s (%q)", vToFwd, rToFwd)

	revOpts, _ := buildRollingOpts("report-2026-12-24", "report-2026-12-25", day2, day1)
	vFromRev, _, rFromRev := MatchFieldValueVerdict("from", "report-2026-12-24", "report-2026-12-23", revOpts)
	require.Equal(t, VerdictUnclear, vFromRev, "rolling from reverse got %s (%q)", vFromRev, rFromRev)
	vToRev, _, rToRev := MatchFieldValueVerdict("to", "report-2026-12-25", "report-2026-12-24", revOpts)
	require.Equal(t, VerdictUnclear, vToRev, "rolling to reverse got %s (%q)", vToRev, rToRev)

	// Different tenant prefix with same date (acme_2026-12-24.csv vs globex_2026-12-24.csv) -> VerdictDifferent both ways!
	vTenantFwd, _, rTenantFwd := MatchFieldValueVerdict("file", "acme_2026-12-24.csv", "globex_2026-12-24.csv", fwdOpts)
	require.Equal(t, VerdictDifferent, vTenantFwd, "different tenant dated file forward must stay VerdictDifferent, got %s (%q)", vTenantFwd, rTenantFwd)
	vTenantRev, _, rTenantRev := MatchFieldValueVerdict("file", "globex_2026-12-24.csv", "acme_2026-12-24.csv", fwdOpts)
	require.Equal(t, VerdictDifferent, vTenantRev, "different tenant dated file reverse must stay VerdictDifferent, got %s (%q)", vTenantRev, rTenantRev)

	// Embedded date with underscore and dot suffix (backup_2026-12-23.tar.gz vs backup_2026-12-24.tar.gz) -> VerdictUnclear both ways.
	vBakFwd, _, rBakFwd := MatchFieldValueVerdict("file", "backup_2026-12-23.tar.gz", "backup_2026-12-24.tar.gz", fwdOpts)
	require.Equal(t, VerdictUnclear, vBakFwd, "backup forward got %s (%q)", vBakFwd, rBakFwd)
	vBakRev, _, rBakRev := MatchFieldValueVerdict("file", "backup_2026-12-24.tar.gz", "backup_2026-12-23.tar.gz", revOpts)
	require.Equal(t, VerdictUnclear, vBakRev, "backup reverse got %s (%q)", vBakRev, rBakRev)

	// Compact 8-digit ID without date delimiters (ord-20261224) stays indexed -> VerdictDifferent.
	vCompact, _, rCompact := MatchFieldValueVerdict("order_id", "ord-20261223", "ord-20261224", fwdOpts)
	require.Equal(t, VerdictDifferent, vCompact, "compact ord-20261224 must stay indexed and return VerdictDifferent, got %s (%q)", vCompact, rCompact)

	// Embedded UUID inside a dated URL is still indexed in KnownSet -> VerdictDifferent.
	vUUID, _, rUUID := MatchFieldValueVerdict("user_id", "550e8400-e29b-41d4-a716-446655440000", "661f9511-f3ac-42e5-b827-557766551111", fwdOpts)
	require.Equal(t, VerdictDifferent, vUUID, "UUID inside dated URL must remain indexed and return VerdictDifferent, got %s (%q)", vUUID, rUUID)

	// Both-today inbound date returns VerdictUnclear, while a non-today bare
	// inbound date stays VerdictDifferent.
	ksIn := NewKnownSet()
	ksIn.AddInbound("2026-12-24")
	ksIn.AddInbound("2026-11-24")
	ksIn.Freeze()
	inOpts := Options{RecordedAt: day1, Now: day2, IsKnownValue: ksIn.FromOutside, IsKnownRecordedValue: ksIn.InRecordedSet}
	vInToday, _, rInToday := MatchFieldValueVerdict("date", "2026-12-23", "2026-12-24", inOpts)
	require.Equal(t, VerdictUnclear, vInToday, "both-today inbound date must return VerdictUnclear, got %s (%q)", vInToday, rInToday)
	vInNonToday, _, rInNonToday := MatchFieldValueVerdict("date", "2026-11-23", "2026-11-24", inOpts)
	require.Equal(t, VerdictDifferent, vInNonToday, "non-today bare inbound date must stay VerdictDifferent, got %s (%q)", vInNonToday, rInNonToday)
}

func TestDynamicVal_EphemeralContainerAddressKnownFromDNS(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	// Direct IsKnownValue + WasAnsweredBefore returning true for both sides.
	alwaysKnownOpts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         func(string) bool { return true },
		IsKnownRecordedValue: func(string) bool { return true },
		WasAnsweredBefore:    func(string, time.Time) bool { return true },
	}

	unclearRows := []struct {
		name  string
		field string
		rec   string
		live  string
	}{
		{"private_ip_10", "host", "10.244.1.15", "10.244.2.27"},
		{"private_ip_10_port", "addr", "10.244.1.15:8080", "10.244.2.27:8080"},
		{"private_ip_172_port", "addr", "172.18.0.5:9090", "172.18.0.12:9090"},
		{"private_ip_192_168_port", "addr", "192.168.1.10:8080", "192.168.1.42:8080"},
		{"private_ip_cgnat_port", "addr", "100.64.1.5:8080", "100.64.2.9:8080"},
		{"private_ipv6_ula_port", "addr", "[fd00::1]:8080", "[fd00::2]:8080"},
		{"callback_url_private_ip", "callback_url", "http://10.244.1.15:8080/cb", "http://10.244.2.27:8080/cb"},
		{"callback_url_hook_ip", "webhook", "http://10.244.1.15:8080/hook", "http://10.244.2.27:8080/hook"},
		{"k8s_pod_hostname_worker", "peer", "worker-7f9b8c-bcdfg:9000", "worker-7f9b8c-klmnp:9000"},
		{"k8s_pod_hostname_api_bare", "peer", "api-7b9c8d6f54-x2k9m", "api-7b9c8d6f54-p4n7q"},
		{"k8s_pod_hostname_app", "peer", "app-7f9b8c-bcdfg:8080", "app-9f4b2c-klmnp:8080"},
		{"k8s_pod_dns_cluster_local", "peer", "10-244-1-15.default.pod.cluster.local:8080", "10-244-2-27.default.pod.cluster.local:8080"},
		{"callback_url_pod_dns", "callback_url", "http://10-244-1-15.default.pod.cluster.local:8080/hook", "http://10-244-2-27.default.pod.cluster.local:8080/hook"},
	}
	for _, tc := range unclearRows {
		vFwd, kFwd, rFwd := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, alwaysKnownOpts)
		require.Equal(t, VerdictUnclear, vFwd, "%s forward (%q vs %q) got %s (%q)", tc.name, tc.rec, tc.live, vFwd, rFwd)
		require.Equal(t, KindNone, kFwd)

		vRev, kRev, rRev := MatchFieldValueVerdict(tc.field, tc.live, tc.rec, alwaysKnownOpts)
		require.Equal(t, VerdictUnclear, vRev, "%s reverse (%q vs %q) got %s (%q)", tc.name, tc.live, tc.rec, vRev, rRev)
		require.Equal(t, KindNone, kRev)
	}

	// Recorded KnownSet skips ephemeral pod/container addresses from DNS/Consul
	// answers so callers querying KnownSet directly (e.g. callback URL checks)
	// do not refuse them, while static hosts and IDs stay indexed.
	ksDNS := NewKnownSet()
	ansDNS := NewKnownSet()
	ansDNS.AddAnswerTokensFromText(`{"service":"worker","address":"10.244.1.15","endpoint":"10.244.1.15:8080","pod":"worker-7f9b8c-bcdfg:9000","dns":"10-244-1-15.default.pod.cluster.local:8080","public":"api-a.example.com","user":"user_123"}`)
	ansDNS.AddAnswerScalar("10.244.1.15")
	ansDNS.AddAnswerScalar("10.244.1.15:8080")
	ansDNS.AddAnswerScalar("worker-7f9b8c-bcdfg:9000")
	ansDNS.AddAnswerScalar("api-a.example.com")
	ansDNS.AddAnswerScalar("user_123")
	ksDNS.MergeMockOriginAtStream(nil, ansDNS, recAt.Add(-2*time.Second).UnixNano(), recAt.Add(-time.Second).UnixNano(), false)
	ksDNS.Freeze()
	for _, ep := range []string{"10.244.1.15", "10.244.1.15:8080", "worker-7f9b8c-bcdfg:9000", "10-244-1-15.default.pod.cluster.local:8080"} {
		require.False(t, ksDNS.FromOutside(ep), "recorded DNS answer %q must not poison FromOutside", ep)
	}
	require.True(t, ksDNS.FromOutside("api-a.example.com"), "public static host must stay indexed")
	require.True(t, ksDNS.FromOutside("user_123"), "static server ID must stay indexed")

	// Negative controls with a REAL KnownSet (never a stub): pod names whose
	// Deployment/service prefix differs MUST return VerdictDifferent, even
	// though KnownSet skips ephemeral pod hostnames.
	ksRealPod := NewKnownSet()
	ansRealPod := NewKnownSet()
	ansRealPod.AddAnswerTokensFromText(`{"pods":["orders-6f7c9d8b5-x2x4z","orders-worker-6f7c9d8b5-x2x4z","payment-7f9b8c-bcdfg:8080","billing-7f9b8c-klmnp:8080"],"hosts":["api-a.example.com","api-b.example.com","api.stripe.com","api.paypal.com"],"ips":["8.8.8.8","1.1.1.1"],"ids":["user_123","user_456","cap-blk01-small","cap-blk01-large","iphone-15pro-black","iphone-15pro-white","ORD-2026Q1-00001","ORD-2026Q2-00002","ORD-7F9B8C-BCDFG","ORD-7F9B8C-KLMNP","worker-7f9b8c-24567","worker-7f9b8c-78942"]}`)
	for _, s := range []string{
		"orders-6f7c9d8b5-x2x4z", "orders-worker-6f7c9d8b5-x2x4z",
		"payment-7f9b8c-bcdfg:8080", "billing-7f9b8c-klmnp:8080",
		"api-a.example.com", "api-b.example.com",
		"api.stripe.com", "api.paypal.com",
		"http://api.stripe.com/cb", "http://api.paypal.com/cb",
		"8.8.8.8", "1.1.1.1",
		"http://10.244.1.15:8080/users/user_123", "http://10.244.2.27:8080/users/user_456",
		"cap-blk01-small", "cap-blk01-large",
		"iphone-15pro-black", "iphone-15pro-white",
		"ORD-2026Q1-00001", "ORD-2026Q2-00002",
		"ORD-7F9B8C-BCDFG", "ORD-7F9B8C-KLMNP",
		"worker-7f9b8c-24567", "worker-7f9b8c-78942",
		"user_123", "user_456",
	} {
		ansRealPod.AddAnswerScalar(s)
	}
	ksRealPod.MergeMockOriginAtStream(nil, ansRealPod, recAt.Add(-2*time.Second).UnixNano(), recAt.Add(-time.Second).UnixNano(), false)
	ksRealPod.Freeze()
	realPodOpts := Options{
		RecordedAt:           recAt,
		Now:                  now,
		IsKnownValue:         ksRealPod.FromOutside,
		IsKnownRecordedValue: ksRealPod.InRecordedSet,
		WasAnsweredBefore:    ksRealPod.AnsweredBefore,
	}

	// Same Deployment pod prefix with real KnownSet -> VerdictUnclear.
	vSamePod, _, rSamePod := MatchFieldValueVerdict("pod", "orders-6f7c9d8b5-x2x4z", "orders-6f7c9d8b5-klmnp", realPodOpts)
	require.Equal(t, VerdictUnclear, vSamePod, "same pod prefix got %s (%q)", vSamePod, rSamePod)

	// Mixed address kinds (private IP vs pod name) must NOT introduce a new
	// refusal when unknown (matches parent 0d86d2a98d), while staying
	// VerdictDifferent when known.
	vMixedUnknown, _, rMixedUnknown := MatchFieldValueVerdict("peer", "10.244.1.15:8080", "worker-7f9b8c-bcdfg:8080", realPodOpts)
	require.Equal(t, VerdictUnclear, vMixedUnknown, "unknown mixed IP vs pod must stay VerdictUnclear, got %s (%q)", vMixedUnknown, rMixedUnknown)
	vMixedKnown, _, rMixedKnown := MatchFieldValueVerdict("peer", "10.244.1.15:8080", "worker-7f9b8c-bcdfg:8080", alwaysKnownOpts)
	require.Equal(t, VerdictDifferent, vMixedKnown, "known mixed IP vs pod must stay VerdictDifferent, got %s (%q)", vMixedKnown, rMixedKnown)

	// Negative controls: static public hosts, public IPs, different service pod
	// prefixes (with real KnownSet!), differing URL paths, product SKUs/order
	// codes, and known server IDs MUST stay VerdictDifferent.
	diffRows := []struct {
		name  string
		field string
		rec   string
		live  string
	}{
		{"static_public_hosts", "host", "api-a.example.com", "api-b.example.com"},
		{"static_vendor_hosts", "host", "api.stripe.com", "api.paypal.com"},
		{"static_vendor_urls", "callback_url", "http://api.stripe.com/cb", "http://api.paypal.com/cb"},
		{"public_ips", "host", "8.8.8.8", "1.1.1.1"},
		{"private_vs_public_ip", "host", "10.244.1.15", "8.8.8.8"},
		{"different_deployment_orders_vs_worker", "pod", "orders-6f7c9d8b5-x2x4z", "orders-worker-6f7c9d8b5-x2x4z"},
		{"different_deployment_url", "callback_url", "http://orders-6f7c9d8b5-x2x4z:8080/hook", "http://orders-worker-6f7c9d8b5-x2x4z:8080/hook"},
		{"different_service_pod_prefix", "peer", "payment-7f9b8c-bcdfg:8080", "billing-7f9b8c-klmnp:8080"},
		{"url_with_different_path_id", "callback_url", "http://10.244.1.15:8080/users/user_123", "http://10.244.2.27:8080/users/user_456"},
		{"sku_cap_size", "sku", "cap-blk01-small", "cap-blk01-large"},
		{"sku_iphone_color", "sku", "iphone-15pro-black", "iphone-15pro-white"},
		{"order_code_upper_digits", "order_id", "ORD-2026Q1-00001", "ORD-2026Q2-00002"},
		{"order_code_upper_safe_alphabet", "order_id", "ORD-7F9B8C-BCDFG", "ORD-7F9B8C-KLMNP"},
		{"all_digit_tail_not_pod", "code", "worker-7f9b8c-24567", "worker-7f9b8c-78942"},
		{"known_server_ids", "user_id", "user_123", "user_456"},
	}
	for _, tc := range diffRows {
		vFwd, _, rFwd := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, realPodOpts)
		require.Equal(t, VerdictDifferent, vFwd, "%s forward (%q vs %q) got %s (%q)", tc.name, tc.rec, tc.live, vFwd, rFwd)

		vRev, _, rRev := MatchFieldValueVerdict(tc.field, tc.live, tc.rec, realPodOpts)
		require.Equal(t, VerdictDifferent, vRev, "%s reverse (%q vs %q) got %s (%q)", tc.name, tc.live, tc.rec, vRev, rRev)
	}
}

func TestDynamicVal_UnifiedCalendarRulesWholeRequests(t *testing.T) {
	ist := time.FixedZone("Asia/Kolkata", 5*3600+30*60)
	la := time.FixedZone("America/Los_Angeles", -8*3600)

	// buildWholeCallOpts builds a REAL KnownSet from the whole recorded request
	// (every field value + full JSON body) plus an earlier test's answer (plus
	// optional open-test inbound values), never a stub.
	buildWholeCallOpts := func(recFields map[string]string, priorAnswerJSON string, inboundVals []string, recAt, now time.Time) (Options, *KnownSet) {
		ks := NewKnownSet()
		if priorAnswerJSON != "" {
			ans := NewKnownSet()
			ans.AddAnswerTokensFromText(priorAnswerJSON)
			var parsed map[string]any
			if err := json.Unmarshal([]byte(priorAnswerJSON), &parsed); err == nil {
				for _, v := range parsed {
					if s, ok := v.(string); ok {
						ans.AddAnswerScalar(s)
					}
				}
			}
			ks.MergeMockOriginAtStream(nil, ans, recAt.Add(-10*time.Second).UnixNano(), recAt.Add(-9*time.Second).UnixNano(), false)
		}
		req := NewKnownSet()
		if raw, err := json.Marshal(recFields); err == nil {
			req.AddRequestTokensFromText(string(raw))
		}
		for _, v := range recFields {
			req.AddRequestScalar(v)
			req.AddRequestTokensFromText(v)
		}
		ks.MergeMockOriginAtStream(req, nil, recAt.UnixNano(), recAt.Add(5*time.Millisecond).UnixNano(), false)
		for _, in := range inboundVals {
			ks.AddInbound(in)
			ks.AddInboundTokensFromText(in)
		}
		ks.Freeze()
		return Options{
			RecordedAt:           recAt,
			Now:                  now,
			IsKnownValue:         ks.FromOutside,
			IsKnownRecordedValue: ks.InRecordedSet,
			WasAnsweredBefore:    ks.AnsweredBefore,
		}, ks
	}

	assertWholeRequestAccepted := func(t *testing.T, name string, recFields, liveFields map[string]string, priorAnswer string, inbound []string, recAt, now time.Time) {
		t.Helper()
		opts, _ := buildWholeCallOpts(recFields, priorAnswer, inbound, recAt, now)
		for field, rv := range recFields {
			lv := liveFields[field]
			if rv == lv {
				continue
			}
			v, _, reason := MatchFieldValueVerdict(field, rv, lv, opts)
			require.NotEqual(t, VerdictDifferent, v, "%s field %q (%q -> %q) must not be refused (got %s: %q)", name, field, rv, lv, v, reason)
		}
	}

	// Test across UTC, Asia/Kolkata, and America/Los_Angeles for all key clocks.
	zones := []struct {
		name string
		loc  *time.Location
	}{
		{"UTC", time.UTC},
		{"Asia_Kolkata", ist},
		{"America_Los_Angeles", la},
	}

	for _, z := range zones {
		t.Run(z.name, func(t *testing.T) {
			dec24 := time.Date(2026, 12, 24, 10, 0, 0, 0, z.loc)
			dec25 := time.Date(2026, 12, 25, 10, 0, 0, 0, z.loc)
			jan2 := time.Date(2027, 1, 2, 10, 0, 0, 0, z.loc)
			jan4 := time.Date(2027, 1, 4, 10, 0, 0, 0, z.loc)
			mar1 := time.Date(2027, 3, 1, 10, 0, 0, 0, z.loc)

			priorAns := `{"latest":"20261224","period":"202612","file":"sales_20261224.csv","exportDir":"exports/orders-2026-12-24/","query":"created:>=2026-12-24T00:00:00Z","reportURL":"http://10.0.0.5:9000/reports/report-2026-12-24.csv","oldId":"19991231","otherFile":"acme_20261224.csv","globexFile":"globex_20261224.csv"}`

			// 1. Last 6 months.
			assertWholeRequestAccepted(t, "last_6_months",
				map[string]string{"from": "202607", "to": "202612"},
				map[string]string{"from": "202608", "to": "202701"},
				priorAns, nil, dec24, jan2)

			// 2. Last 7 days.
			assertWholeRequestAccepted(t, "last_7_days",
				map[string]string{"from": "20261217", "to": "20261224"},
				map[string]string{"from": "20261226", "to": "20270102"},
				priorAns, nil, dec24, jan2)

			// 3. Last 3 years.
			assertWholeRequestAccepted(t, "last_3_years",
				map[string]string{"fromYear": "2024", "toYear": "2026"},
				map[string]string{"fromYear": "2025", "toYear": "2027"},
				priorAns, nil, dec24, jan2)

			// 4. Year to date.
			assertWholeRequestAccepted(t, "year_to_date",
				map[string]string{"from": "202601", "to": "202612"},
				map[string]string{"from": "202701", "to": "202701"},
				priorAns, nil, dec24, jan2)

			// 5. Month bounds (Jan 2 current month + Mar 1 previous month).
			assertWholeRequestAccepted(t, "month_bounds_jan2",
				map[string]string{"start": "20261201", "end": "20261231"},
				map[string]string{"start": "20270101", "end": "20270131"},
				priorAns, nil, dec24, jan2)
			assertWholeRequestAccepted(t, "month_bounds_mar1_prev",
				map[string]string{"start": "20261101", "end": "20261130"},
				map[string]string{"start": "20270201", "end": "20270228"},
				priorAns, nil, dec24, mar1)

			// 6. Current + previous month (202612 in same recorded request!).
			assertWholeRequestAccepted(t, "current_and_previous_month",
				map[string]string{"current": "202612", "previous": "202611"},
				map[string]string{"current": "202701", "previous": "202612"},
				priorAns, nil, dec24, jan2)

			// 7. Quarter + year and last 4 quarters.
			assertWholeRequestAccepted(t, "quarter_and_year",
				map[string]string{"year": "2026", "quarter": "4", "qtr": "Q4"},
				map[string]string{"year": "2027", "quarter": "1", "qtr": "Q1"},
				priorAns, nil, dec24, jan2)
			assertWholeRequestAccepted(t, "last_4_quarters",
				map[string]string{"from": "2026Q1", "to": "2026Q4"},
				map[string]string{"from": "2026Q2", "to": "2027Q1"},
				priorAns, nil, dec24, jan2)

			// 8. Yesterday to today (24 Dec -> 25 Dec, 20261224 in same request + prior answer).
			assertWholeRequestAccepted(t, "yesterday_to_today",
				map[string]string{"from": "20261223", "to": "20261224"},
				map[string]string{"from": "20261224", "to": "20261225"},
				priorAns, nil, dec24, dec25)

			// 9. Compact dated filename, dated folder with UUID, date+time in
			//    search query, private-address URL.
			assertWholeRequestAccepted(t, "compact_dated_filename",
				map[string]string{"file": "sales_20261224.csv"},
				map[string]string{"file": "sales_20270102.csv"},
				priorAns, nil, dec24, jan2)
			assertWholeRequestAccepted(t, "dated_folder_with_uuid",
				map[string]string{"key": "exports/orders-2026-12-24/550e8400-e29b-41d4-a716-446655440000.csv"},
				map[string]string{"key": "exports/orders-2027-01-02/661f9511-f3ac-42e5-b827-557766551111.csv"},
				priorAns, []string{"2026-12-24"}, dec24, jan2)
			assertWholeRequestAccepted(t, "search_query_date_time",
				map[string]string{
					"q":  "created:>=2026-12-23T00:00:00Z",
					"q2": "created:>=2026-12-23 00:00:00",
					"q3": "range:2026-12-23T00:00:00-2026-12-24T00:00:00",
				},
				map[string]string{
					"q":  "created:>=2026-12-24T00:00:00Z",
					"q2": "created:>=2026-12-24 00:00:00",
					"q3": "range:2026-12-24T00:00:00-2026-12-25T00:00:00",
				},
				priorAns, nil, dec24, dec25)
			assertWholeRequestAccepted(t, "private_addr_report_url",
				map[string]string{"url": "http://10.0.0.5:9000/reports/report-2026-12-23.csv"},
				map[string]string{"url": "http://10.0.0.5:9000/reports/report-2026-12-24.csv"},
				priorAns, nil, dec24, dec25)

			// 10. Inbound today date.
			assertWholeRequestAccepted(t, "inbound_today_date",
				map[string]string{"generated_on": "2026-12-24"},
				map[string]string{"generated_on": "2027-01-02"},
				priorAns, []string{"2026-12-24"}, dec24, jan2)

			// 11. English month names in same style and casing.
			assertWholeRequestAccepted(t, "month_names",
				map[string]string{"month": "December", "abbr": "Dec", "low": "december", "up": "DEC", "fromMonth": "July"},
				map[string]string{"month": "January", "abbr": "Jan", "low": "january", "up": "JAN", "fromMonth": "August"},
				priorAns, nil, dec24, jan2)

			// 12. MySQL mode 0 and Python %U / %W including week 0.
			assertWholeRequestAccepted(t, "weeks_mode0_and_pctU_jan4",
				map[string]string{"yearweek": "202651", "week": "51"},
				map[string]string{"yearweek": "202701", "week": "1"},
				priorAns, nil, dec24, jan4)
			assertWholeRequestAccepted(t, "weeks_pctW_week0_jan2",
				map[string]string{"yearweek": "202651", "week": "51"},
				map[string]string{"yearweek": "202700", "week": "0"},
				priorAns, nil, dec24, jan2)
		})
	}

	// Negative controls with REAL KnownSet across all points.
	dec24 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	jan2 := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
	priorAns := `{"oldId":"19991231","otherFile":"acme_20261224.csv","globexFile":"globex_20261224.csv","farFile":"sales_19991231.csv","farFile2":"sales_20050101.csv","exportDir":"exports/orders-2026-12-24/"}`
	negOpts, ksNeg := buildWholeCallOpts(map[string]string{
		"file":      "sales_19991231.csv",
		"key":       "exports/orders-2026-12-24/550e8400-e29b-41d4-a716-446655440000.csv",
		"order_id":  "20261224",
		"amount":    "2026",
		"old_order": "19991231",
	}, priorAns, nil, dec24, jan2)

	// Far-from-clock 8-digit number stays known in real KnownSet.
	require.True(t, ksNeg.FromOutside("19991231"))
	require.False(t, ksNeg.InRecordedSet("20261224"), "near-clock YYYYMMDD must not be known in recorded KnownSet")

	negRows := []struct {
		name  string
		field string
		rec   string
		live  string
		recAt time.Time
		now   time.Time
	}{
		// Same-day guard.
		{"same_day_quarters", "from", "2026Q1", "2026Q2", dec24, dec24.Add(time.Hour)},
		{"same_day_bare_quarter", "quarter", "1", "2", dec24, dec24.Add(time.Hour)},
		{"same_day_month_names", "month", "December", "January", dec24, dec24.Add(time.Hour)},
		// Mismatched month-name style/casing/offset.
		{"month_name_style_mismatch", "month", "December", "Jan", dec24, jan2},
		{"month_name_case_mismatch", "month", "December", "january", dec24, jan2},
		{"month_name_wrong_offset", "month", "December", "March", dec24, jan2},
		// Far-from-clock 8-digit numbers and templates.
		{"far_from_clock_8digit", "from", "19991231", "20050101", dec24, jan2},
		{"far_from_clock_filename", "file", "sales_19991231.csv", "sales_20050101.csv", dec24, jan2},
		{"diff_tenant_compact_file", "file", "acme_20261224.csv", "globex_20261224.csv", dec24, jan2},
		// Different dated folder prefix.
		{"diff_dated_folder_prefix", "key", "exports/orders-2026-12-24/550e8400-e29b-41d4-a716-446655440000.csv", "exports/invoices-2027-01-02/661f9511-f3ac-42e5-b827-557766551111.csv", dec24, jan2},
		// Non-calendar field exclusions (non-today compact dates stay refused).
		{"noncal_price_per_month", "price_per_month", "11", "12", dec24, jan2},
		{"noncal_max_per_day", "max_per_day", "24", "2", dec24, jan2},
		{"noncal_calls_per_week", "calls_per_week", "52", "1", dec24, jan2},
		{"noncal_order_id_ym", "order_id", "202612", "202701", dec24, jan2},
		{"noncal_order_id_ymd_nontoday", "order_id", "20261217", "20261226", dec24, jan2},
		{"noncal_so_no_ymd_nontoday", "so_no", "20261217", "20261226", dec24, jan2},
		{"noncal_invoice_number_ym", "invoice_number", "202612", "202701", dec24, jan2},
		{"noncal_amount_year", "amount", "2026", "2027", dec24, jan2},
		{"noncal_price_year", "price", "2026", "2027", dec24, jan2},
		{"noncal_cost_year", "cost", "2026", "2027", dec24, jan2},
		{"noncal_total_year", "total", "2026", "2027", dec24, jan2},
		{"noncal_limit_year", "limit", "2026", "2027", dec24, jan2},
		{"noncal_min_year", "min", "2026", "2027", dec24, jan2},
		{"noncal_max_items_year", "max_items", "2026", "2027", dec24, jan2},
		{"noncal_min_price_year", "min_price", "2026", "2027", dec24, jan2},
		{"noncal_max_count_year", "max_count", "2026", "2027", dec24, jan2},
		{"noncal_count_year", "count", "2026", "2027", dec24, jan2},
		{"noncal_rate_year", "rate", "2026", "2027", dec24, jan2},
		{"noncal_qty_year", "qty", "2026", "2027", dec24, jan2},
		// Previous-month-end overflow regression: Dec 31 vs Feb 28 when
		// recT is unambiguously in December (prev end = 30) and liveT is
		// unambiguously in March (prev end = 28) across all UTC offsets.
		{"bare_day_prev_month_mismatch", "day", "31", "28", time.Date(2026, 12, 31, 8, 0, 0, 0, time.UTC), time.Date(2027, 3, 1, 15, 0, 0, 0, time.UTC)},
	}
	for _, tc := range negRows {
		o := negOpts
		o.RecordedAt = tc.recAt
		o.Now = tc.now
		v, _, r := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, o)
		require.Equal(t, VerdictDifferent, v, "%s (%s: %q -> %q) must be VerdictDifferent, got %s (%q)", tc.name, tc.field, tc.rec, tc.live, v, r)
	}

	// Both-today YYYYMMDD in batch_id / order_id / so_no stays VerdictAppMinted
	// (matching parent 0d86d2a98d's MatchTimestamp rule).
	dec25 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	for _, field := range []string{"batch_id", "run_id", "batch_no", "batch_number", "order_id", "so_no"} {
		vYear, kYear, rYear := MatchFieldValueVerdict(field, "20261224", "20270102", negOpts)
		require.Equal(t, VerdictAppMinted, vYear, "%s both-today year-turn got %s (%q)", field, vYear, rYear)
		require.Equal(t, KindTimestamp, kYear)

		oDay := negOpts
		oDay.Now = dec25
		vDay, kDay, rDay := MatchFieldValueVerdict(field, "20261224", "20261225", oDay)
		require.Equal(t, VerdictAppMinted, vDay, "%s both-today next-day got %s (%q)", field, vDay, rDay)
		require.Equal(t, KindTimestamp, kDay)
	}

	// Previous-month-end regression: Feb 28 -> Apr 30 on 2027-03-31 -> 2027-05-31.
	mar31 := time.Date(2027, 3, 31, 10, 0, 0, 0, time.UTC)
	may31 := time.Date(2027, 5, 31, 10, 0, 0, 0, time.UTC)
	vPrevMonthEnd, _, rPrevMonthEnd := MatchFieldValueVerdict("day", "28", "30", Options{RecordedAt: mar31, Now: may31})
	require.Equal(t, VerdictUnclear, vPrevMonthEnd, "prev month-end 28 -> 30 on Mar 31 -> May 31 got %s (%q)", vPrevMonthEnd, rPrevMonthEnd)

	// US MM/DD/YYYY padded inbound today when day <= 12.
	jan4 := time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC)
	ksUSIn := NewKnownSet()
	ksUSIn.AddInbound("01/04/2027")
	ksUSIn.Freeze()
	vUSIn, _, rUSIn := MatchFieldValueVerdict("date", "01/02/2027", "01/04/2027", Options{
		RecordedAt:           jan2,
		Now:                  jan4,
		IsKnownValue:         ksUSIn.FromOutside,
		IsKnownRecordedValue: ksUSIn.InRecordedSet,
	})
	require.Equal(t, VerdictUnclear, vUSIn, "US padded inbound today 01/02/2027 -> 01/04/2027 got %s (%q)", vUSIn, rUSIn)

	// Dated folder + UUID with non-today inbound date stays VerdictDifferent.
	ksNonTodayIn := NewKnownSet()
	ksNonTodayIn.AddInbound("2026-11-24")
	ksNonTodayIn.Freeze()
	vNonTodayFolder, _, rNonTodayFolder := MatchFieldValueVerdict("key",
		"exports/orders-2026-11-24/550e8400-e29b-41d4-a716-446655440000.csv",
		"exports/orders-2026-12-03/661f9511-f3ac-42e5-b827-557766551111.csv",
		Options{
			RecordedAt:           dec24,
			Now:                  jan2,
			IsKnownValue:         ksNonTodayIn.FromOutside,
			IsKnownRecordedValue: ksNonTodayIn.InRecordedSet,
		})
	require.Equal(t, VerdictDifferent, vNonTodayFolder, "non-today inbound date inside folder must stay VerdictDifferent, got %s (%q)", vNonTodayFolder, rNonTodayFolder)

	// Speed sanity rows: 200 plain calls and a 60 KiB CSV with 2,000 moved
	// dates stay fast.
	plainOpts := negOpts
	start := time.Now()
	for i := 0; i < 200; i++ {
		v, _, _ := MatchFieldValueVerdict("status", "active", "inactive", plainOpts)
		require.Equal(t, VerdictDifferent, v)
	}
	require.Less(t, time.Since(start), 50*time.Millisecond, "200 plain calls must stay fast")

	var recCSVB, liveCSVB strings.Builder
	for i := 0; i < 2000; i++ {
		d1 := dec24.AddDate(0, 0, -(i % 90)).Format("2006-01-02")
		d2 := jan2.AddDate(0, 0, -(i % 90)).Format("2006-01-02")
		fmt.Fprintf(&recCSVB, "row_%04d,%s,item_%04d\n", i, d1, i)
		fmt.Fprintf(&liveCSVB, "row_%04d,%s,item_%04d\n", i, d2, i)
	}
	recCSV, liveCSV := recCSVB.String(), liveCSVB.String()
	ksCSV := NewKnownSet()
	ksCSV.AddAnswerTokensFromText(`{"tenant":"acme-corp","id":"550e8400-e29b-41d4-a716-446655440000"}`)
	ksCSV.Freeze()
	csvOpts := Options{
		RecordedAt:           dec24,
		Now:                  jan2,
		IsKnownValue:         ksCSV.FromOutside,
		IsKnownRecordedValue: ksCSV.InRecordedSet,
	}
	csvStart := time.Now()
	vCSV, _, rCSV := MatchFieldValueVerdict("body", recCSV, liveCSV, csvOpts)
	csvElapsed := time.Since(csvStart)
	require.Equal(t, VerdictUnclear, vCSV, "2,000 moved dates CSV got %s (%q)", vCSV, rCSV)
	require.Less(t, csvElapsed, 250*time.Millisecond, "2,000 moved dates CSV took %v", csvElapsed)
}

func TestDynamicVal_SameClockDistance(t *testing.T) {
	dec24 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	dec25 := time.Date(2026, 12, 25, 14, 30, 0, 0, time.UTC)
	dec25SameHour := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	jan2 := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
	jan4 := time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC)

	optsDay := Options{RecordedAt: dec24, Now: dec25}
	optsDay24h := Options{RecordedAt: dec24, Now: dec25SameHour}
	optsYear := Options{RecordedAt: dec24, Now: jan2}
	optsJan4 := Options{RecordedAt: dec24, Now: jan4}

	// Positive same-distance cases across all supported calendar forms,
	// including ISO/slash/dot/datetime forms under metric-prefixed date fields
	// (max_date, min_date, rate_date, price_date).
	posCases := []struct {
		name  string
		field string
		rec   string
		live  string
		opts  Options
	}{
		{"iso_today_1day", "date", "2026-12-24", "2026-12-25", optsDay},
		{"iso_yesterday_1day", "date", "2026-12-23", "2026-12-24", optsDay},
		{"iso_max_date", "max_date", "2026-12-24", "2026-12-25", optsDay},
		{"iso_min_date", "min_date", "2026-12-24", "2026-12-25", optsDay},
		{"iso_rate_date", "rate_date", "2026-12-24", "2026-12-25", optsDay},
		{"iso_price_date", "price_date", "2026-12-24", "2026-12-25", optsDay},
		{"iso_order_id_not_filtered", "order_id", "2026-12-24", "2026-12-25", optsDay},
		{"iso_datetime_today_1day", "ts", "2026-12-24T10:00:00Z", "2026-12-25T14:30:00Z", optsDay},
		{"iso_datetime_yesterday_1day", "ts", "2026-12-23T23:59:59Z", "2026-12-24T23:59:59Z", optsDay},
		{"sql_datetime_today_1day", "ts", "2026-12-24 10:00:00", "2026-12-25 14:30:00", optsDay},
		{"slash_ymd_today_1day", "date", "2026/12/24", "2026/12/25", optsDay},
		{"dmy_dash_today_1day", "date", "24-12-2026", "25-12-2026", optsDay},
		{"us_slash_today_1day", "date", "12/24/2026", "12/25/2026", optsDay},
		{"us_slash_padded_yearturn", "date", "12/24/2026", "01/02/2027", optsYear},
		{"us_slash_padded_day_le_12", "date", "01/02/2027", "01/04/2027", Options{RecordedAt: jan2, Now: jan4}},
		{"dot_ymd_today_1day", "date", "2026.12.24", "2026.12.25", optsDay},
		{"compact_ymd_today", "from", "20261224", "20261225", optsDay},
		{"compact_ymd_yesterday", "from", "20261223", "20261224", optsDay},
		{"compact_ymd_last_7_days", "from", "20261217", "20261226", optsYear},
		{"compact_ymd_month_start", "start", "20261201", "20270101", optsYear},
		{"compact_ym_last_6_months", "from", "202607", "202608", optsYear},
		{"compact_ym_ytd", "from", "202601", "202701", optsYear},
		{"delimited_ym", "period", "2026-12", "2027-01", optsYear},
		{"year_last_3", "fromYear", "2024", "2025", optsYear},
		{"quarter_last_4", "from", "2026Q1", "2026Q2", optsYear},
		{"bare_quarter", "quarter", "4", "1", optsYear},
		{"bare_q_in_period", "period", "Q4", "Q1", optsYear},
		{"bare_q_unnamed", "", "Q4", "Q1", optsYear},
		{"rfc3339_offset_month_start", "ts", "2026-12-01T00:00:00+05:30", "2027-01-01T00:00:00+05:30", optsYear},
		{"rfc3339_dst_shift", "ts", "2026-12-24T10:00:00-08:00", "2027-04-01T10:00:00-07:00", Options{
			RecordedAt: time.Date(2026, 12, 24, 18, 0, 0, 0, time.UTC),
			Now:        time.Date(2027, 4, 1, 17, 0, 0, 0, time.UTC),
		}},
		{"yearweek_mode0", "yearweek", "202651", "202701", optsJan4},
		{"month_name_full", "month", "December", "January", optsYear},
		{"month_name_abbr", "month", "Dec", "Jan", optsYear},
	}
	for _, tc := range posCases {
		o := tc.opts
		o.FieldName = tc.field
		require.True(t, SameClockDistance(tc.rec, tc.live, o), "%s (%s: %q -> %q) must be true", tc.name, tc.field, tc.rec, tc.live)
	}

	// Timezone-offset cases (India +05:30 and Los Angeles -08:00 with UTC agent):
	// SameClockDistance uses the same candidate offsets as matchConsistentClock,
	// so both recordings fit and recorded order picks the right recording in
	// both [today, yesterday] and [yesterday, today] orders.
	istRecAt := time.Date(2026, 12, 24, 20, 0, 0, 0, time.UTC) // 25 Dec 01:30 IST
	istNow := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)   // 26 Dec 15:30 IST
	optsIST := Options{FieldName: "date", RecordedAt: istRecAt, Now: istNow}
	require.True(t, SameClockDistance("2026-12-25", "2026-12-26", optsIST), "IST today 2026-12-25 -> 2026-12-26 must be true")
	require.True(t, SameClockDistance("2026-12-24", "2026-12-25", optsIST), "IST yesterday 2026-12-24 -> 2026-12-25 must be true")

	pstRecAt := time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC) // 24 Dec 17:00 PST
	pstNow := time.Date(2027, 1, 2, 18, 0, 0, 0, time.UTC)    // 2 Jan 10:00 PST
	optsPST := Options{FieldName: "date", RecordedAt: pstRecAt, Now: pstNow}
	require.True(t, SameClockDistance("2026-12-24", "2027-01-02", optsPST), "PST today 2026-12-24 -> 2027-01-02 must be true")
	require.True(t, SameClockDistance("2026-12-23", "2027-01-01", optsPST), "PST yesterday 2026-12-23 -> 2027-01-01 must be true")

	// Ordered store selection simulation: equal recordings and recordings
	// satisfying SameClockDistance stand at the same tier; earliest unused in
	// recorded order wins.
	selectFromStore := func(recorded []string, liveSeq []string, opts Options) []string {
		used := make([]bool, len(recorded))
		picked := make([]string, 0, len(liveSeq))
		for _, lv := range liveSeq {
			chosen := -1
			for i, rv := range recorded {
				if used[i] {
					continue
				}
				if rv == lv || SameClockDistance(rv, lv, opts) {
					chosen = i
					break
				}
			}
			require.GreaterOrEqual(t, chosen, 0, "no recording matched live %q", lv)
			used[chosen] = true
			picked = append(picked, recorded[chosen])
		}
		return picked
	}
	// India in both recorded orders.
	require.Equal(t, []string{"2026-12-25", "2026-12-24"},
		selectFromStore([]string{"2026-12-25", "2026-12-24"}, []string{"2026-12-26", "2026-12-25"}, optsIST))
	require.Equal(t, []string{"2026-12-24", "2026-12-25"},
		selectFromStore([]string{"2026-12-24", "2026-12-25"}, []string{"2026-12-25", "2026-12-26"}, optsIST))
	// Los Angeles in both recorded orders.
	require.Equal(t, []string{"2026-12-24", "2026-12-23"},
		selectFromStore([]string{"2026-12-24", "2026-12-23"}, []string{"2027-01-02", "2027-01-01"}, optsPST))
	require.Equal(t, []string{"2026-12-23", "2026-12-24"},
		selectFromStore([]string{"2026-12-23", "2026-12-24"}, []string{"2027-01-01", "2027-01-02"}, optsPST))

	// Real KnownSet built from an earlier recorded answer carrying fixed dates
	// "2026-12-23" and "2026-12-24": IsAnswerDate blocks SameClockDistance while
	// keeping FromOutside false so the verdict judge is unaffected.
	ksAnsDates := NewKnownSet()
	ansResp := NewKnownSet()
	ansResp.AddAnswerTokensFromText(`{"dates":["2026-12-23","2026-12-24"]}`)
	ksAnsDates.MergeMockOriginAtStream(nil, ansResp, dec24.Add(-2*time.Second).UnixNano(), dec24.Add(-time.Second).UnixNano(), false)
	ksAnsDates.Freeze()
	require.False(t, ksAnsDates.FromOutside("2026-12-23"))
	require.False(t, ksAnsDates.FromOutside("2026-12-24"))
	require.True(t, ksAnsDates.IsAnswerDate("2026-12-23"))
	require.True(t, ksAnsDates.IsAnswerDate("2026-12-24"))
	require.False(t, ksAnsDates.IsAnswerDate("2026-12-25"))
	require.Equal(t, []string{"2026-12-24", "2026-12-23"},
		selectFromStore([]string{"2026-12-23", "2026-12-24"}, []string{"2026-12-24", "2026-12-23"}, Options{
			FieldName:         "date",
			RecordedAt:        dec24,
			Now:               dec25SameHour,
			IsKnownValue:      ksAnsDates.FromOutside,
			IsKnownDate:       ksAnsDates.IsAnswerDate,
			WasAnsweredBefore: ksAnsDates.AnsweredBefore,
		}))

	// Echoed request date in a mock's own response must NOT trigger IsAnswerDate.
	ksEchoDates := NewKnownSet()
	reqEcho := NewKnownSet()
	reqEcho.AddRequestTokensFromText(`GET /items?date=2026-12-24`)
	respEcho := NewKnownSet()
	respEcho.AddAnswerTokensFromText(`{"date":"2026-12-24","items":[]}`)
	ksEchoDates.MergeMockOriginAtStream(reqEcho, respEcho, dec24.UnixNano(), dec24.Add(time.Second).UnixNano(), false)
	ksEchoDates.Freeze()
	require.False(t, ksEchoDates.IsAnswerDate("2026-12-24"))
	require.True(t, SameClockDistance("2026-12-23", "2026-12-24", Options{
		FieldName:    "date",
		RecordedAt:   dec24,
		Now:          dec25SameHour,
		IsKnownValue: ksEchoDates.FromOutside,
		IsKnownDate:  ksEchoDates.IsAnswerDate,
	}))

	// Negative cases: mismatched distance ([today vs yesterday]), equal strings,
	// same-day clock, known live value (inbound or real answer date), zero
	// RecordedAt, and non-calendar field names for calendar-period and compact
	// YYYYMMDD forms.
	ksKnown := NewKnownSet()
	ksKnown.AddInbound("2026-12-25")
	ksKnown.AddInbound("202701")
	ksKnown.Freeze()

	negCases := []struct {
		name  string
		field string
		rec   string
		live  string
		opts  Options
	}{
		{"mismatched_iso_yesterday_vs_today", "date", "2026-12-23", "2026-12-25", optsDay24h},
		{"mismatched_iso_today_vs_yesterday_dt", "ts", "2026-12-24T10:00:00Z", "2026-12-24T14:30:00Z", optsDay},
		{"mismatched_compact_ymd", "from", "20261223", "20261225", optsDay24h},
		{"mismatched_compact_ym", "from", "202611", "202701", optsYear},
		{"mismatched_year", "year", "2025", "2027", optsYear},
		{"mismatched_quarter", "quarter", "2026Q3", "2027Q1", optsYear},
		{"equal_strings", "date", "2026-12-24", "2026-12-24", optsDay},
		{"same_day_iso_date", "date", "2026-12-24", "2026-12-25", Options{RecordedAt: dec24, Now: dec24.Add(5 * time.Minute)}},
		{"same_day_iso_datetime", "ts", "2026-12-24T10:00:00Z", "2026-12-25T10:00:00Z", Options{RecordedAt: dec24, Now: dec24.Add(5 * time.Minute)}},
		{"same_day_quarter", "from", "2026Q1", "2026Q2", Options{RecordedAt: dec24, Now: dec24.Add(time.Hour)}},
		{"zero_recorded_at", "date", "2026-12-24", "2026-12-25", Options{Now: dec25}},
		{"known_live_iso_date", "date", "2026-12-24", "2026-12-25", Options{RecordedAt: dec24, Now: dec25, IsKnownValue: ksKnown.FromOutside}},
		{"known_live_ym", "period", "202612", "202701", Options{RecordedAt: dec24, Now: jan2, IsKnownValue: ksKnown.FromOutside}},
		{"answer_date_live_real_set", "date", "2026-12-23", "2026-12-24", Options{RecordedAt: dec24, Now: dec25SameHour, IsKnownValue: ksAnsDates.FromOutside, IsKnownDate: ksAnsDates.IsAnswerDate, WasAnsweredBefore: ksAnsDates.AnsweredBefore}},
		{"noncal_order_id", "order_id", "20261224", "20261225", optsDay},
		{"noncal_amount", "amount", "2026", "2027", optsYear},
		{"noncal_price_per_month", "price_per_month", "11", "12", optsYear},
		{"mismatched_format", "date", "2026-12-24", "20261225", optsDay},
		{"unrelated_tz_offsets", "ts", "2026-12-24T10:00:00-08:00", "2026-12-25T10:00:00+05:30", optsDay},
		{"plain_words", "status", "active", "inactive", optsDay},
	}
	for _, tc := range negCases {
		o := tc.opts
		o.FieldName = tc.field
		require.False(t, SameClockDistance(tc.rec, tc.live, o), "%s (%s: %q -> %q) must be false", tc.name, tc.field, tc.rec, tc.live)
	}
}

func TestDynamicVal_Parent0d86MonotonicityNoNewRefusals(t *testing.T) {
	dec24 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	dec25 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	jan2 := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
	jan4 := time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC)
	mar1 := time.Date(2027, 3, 1, 10, 0, 0, 0, time.UTC)
	mar31 := time.Date(2027, 3, 31, 10, 0, 0, 0, time.UTC)
	may31 := time.Date(2027, 5, 31, 10, 0, 0, 0, time.UTC)

	ks := NewKnownSet()
	ans := NewKnownSet()
	ans.AddAnswerTokensFromText(`{"batch":"20261224","period":"202612","file":"sales_20261224.csv","exportDir":"exports/orders-2026-12-24/","pod":"orders-6f7c9d8b5-x2x4z","ip":"10.244.1.15:8080"}`)
	for _, s := range []string{
		"20261224", "202612", "sales_20261224.csv",
		"exports/orders-2026-12-24/", "orders-6f7c9d8b5-x2x4z", "10.244.1.15:8080",
	} {
		ans.AddAnswerScalar(s)
	}
	ks.MergeMockOriginAtStream(nil, ans, dec24.Add(-2*time.Second).UnixNano(), dec24.Add(-time.Second).UnixNano(), false)
	ks.Freeze()

	baseOpts := func(recAt, now time.Time) Options {
		return Options{
			RecordedAt:           recAt,
			Now:                  now,
			IsKnownValue:         ks.FromOutside,
			IsKnownRecordedValue: ks.InRecordedSet,
			WasAnsweredBefore:    ks.AnsweredBefore,
		}
	}

	// Every pair served by parent 0d86d2a98d PLUS all 9 calendar/date/ephemeral
	// points must NEVER be newly refused (zero regressions).
	servedRows := []struct {
		name      string
		field     string
		rec       string
		live      string
		recAt     time.Time
		now       time.Time
		wantExact Verdict // VerdictDifferent means "any non-Different (AppMinted or Unclear)"
	}{
		// Parent-served today YYYYMMDD in id/no/number fields stays VerdictAppMinted.
		{"batch_id_today_next_day", "batch_id", "20261224", "20261225", dec24, dec25, VerdictAppMinted},
		{"batch_id_today_yearturn", "batch_id", "20261224", "20270102", dec24, jan2, VerdictAppMinted},
		{"run_id_today_yearturn", "run_id", "20261224", "20270102", dec24, jan2, VerdictAppMinted},
		{"batch_no_today_yearturn", "batch_no", "20261224", "20270102", dec24, jan2, VerdictAppMinted},
		{"batch_number_today_yearturn", "batch_number", "20261224", "20270102", dec24, jan2, VerdictAppMinted},
		{"order_id_today_yearturn", "order_id", "20261224", "20270102", dec24, jan2, VerdictAppMinted},
		{"so_no_today_yearturn", "so_no", "20261224", "20270102", dec24, jan2, VerdictAppMinted},
		// Parent-served bare Q4 -> Q1 outside quarter/qtr fields stays VerdictUnclear.
		{"period_q4_q1", "period", "Q4", "Q1", dec24, jan2, VerdictUnclear},
		{"unnamed_q4_q1", "", "Q4", "Q1", dec24, jan2, VerdictUnclear},
		{"term_q4_q1", "term", "Q4", "Q1", dec24, jan2, VerdictUnclear},
		{"label_q4_q1_lower", "label", "q4", "q1", dec24, jan2, VerdictUnclear},
		// Parent-served calendar unit + number/no and min/max + calendar unit stay VerdictUnclear.
		{"monthNumber_12_1", "monthNumber", "12", "1", dec24, jan2, VerdictUnclear},
		{"month_number_12_1", "month_number", "12", "1", dec24, jan2, VerdictUnclear},
		{"weekNumber_52_1", "weekNumber", "52", "1", dec24, jan2, VerdictUnclear},
		{"week_no_52_1", "week_no", "52", "1", dec24, jan2, VerdictUnclear},
		{"quarter_no_4_1", "quarter_no", "4", "1", dec24, jan2, VerdictUnclear},
		{"day_number_24_2", "day_number", "24", "2", dec24, jan2, VerdictUnclear},
		{"maxYear_2026_2027", "maxYear", "2026", "2027", dec24, jan2, VerdictUnclear},
		{"minMonth_12_1", "minMonth", "12", "1", dec24, jan2, VerdictUnclear},
		{"max_quarter_4_1", "max_quarter", "4", "1", dec24, jan2, VerdictUnclear},
		{"min_week_52_1", "min_week", "52", "1", dec24, jan2, VerdictUnclear},
		{"max_day_24_2", "max_day", "24", "2", dec24, jan2, VerdictUnclear},
		// Parent-served unknown mixed IP-vs-pod stays VerdictUnclear.
		{"unknown_mixed_ip_vs_pod", "peer", "10.244.1.15:8080", "worker-7f9b8c-bcdfg:8080", dec24, dec25, VerdictUnclear},
		{"unknown_mixed_ip_vs_pod_url", "callback_url", "http://10.244.1.15:8080/hook", "http://worker-7f9b8c-bcdfg:8080/hook", dec24, dec25, VerdictUnclear},
		// All 9 points served pairs.
		{"p1_last_6_months", "from", "202607", "202608", dec24, jan2, VerdictUnclear},
		{"p1_ytd_first_month", "from", "202601", "202701", dec24, jan2, VerdictUnclear},
		{"p1_english_month", "month", "December", "January", dec24, jan2, VerdictUnclear},
		{"p1_prev_month_end_day", "day", "28", "30", mar31, may31, VerdictUnclear},
		{"p2_last_7_days_ymd", "from", "20261217", "20261226", dec24, jan2, VerdictUnclear},
		{"p2_month_bounds_mar1", "end", "20261130", "20270228", dec24, mar1, VerdictUnclear},
		{"p3_compact_filename", "file", "sales_20261224.csv", "sales_20270102.csv", dec24, jan2, VerdictUnclear},
		{"p4_dated_folder_uuid", "key", "exports/orders-2026-12-24/550e8400-e29b-41d4-a716-446655440000.csv", "exports/orders-2027-01-02/661f9511-f3ac-42e5-b827-557766551111.csv", dec24, jan2, VerdictUnclear},
		{"p6_query_datetime", "q", "created:>=2026-12-23T00:00:00Z", "created:>=2026-12-24T00:00:00Z", dec24, dec25, VerdictUnclear},
		{"p6_query_range", "q", "range:2026-12-23T00:00:00-2026-12-24T00:00:00", "range:2026-12-24T00:00:00-2026-12-25T00:00:00", dec24, dec25, VerdictUnclear},
		{"p6_private_addr_url", "url", "http://10.0.0.5:9000/reports/report-2026-12-23.csv", "http://10.0.0.5:9000/reports/report-2026-12-24.csv", dec24, dec25, VerdictUnclear},
		{"p7_week0_jan2", "yearweek", "202651", "202700", dec24, jan2, VerdictUnclear},
		{"p7_mode0_jan4", "yearweek", "202651", "202701", dec24, jan4, VerdictUnclear},
		{"p9_same_pod_prefix", "pod", "orders-6f7c9d8b5-x2x4z", "orders-6f7c9d8b5-klmnp", dec24, dec25, VerdictUnclear},
	}
	for _, tc := range servedRows {
		v, _, r := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, baseOpts(tc.recAt, tc.now))
		require.NotEqual(t, VerdictDifferent, v, "%s (%s: %q -> %q) must not be refused (got %s: %q)", tc.name, tc.field, tc.rec, tc.live, v, r)
		if tc.wantExact != VerdictDifferent {
			require.Equal(t, tc.wantExact, v, "%s (%s: %q -> %q) got %s (%q)", tc.name, tc.field, tc.rec, tc.live, v, r)
		}
	}

	// Point 5 both-today inbound dates (ISO and US MM/DD/YYYY with day <= 12).
	ksIn := NewKnownSet()
	ksIn.AddInbound("2026-12-24")
	ksIn.AddInbound("01/04/2027")
	ksIn.Freeze()
	vISOIn, _, rISOIn := MatchFieldValueVerdict("date", "2026-12-24", "2027-01-02", Options{
		RecordedAt: dec24, Now: jan2, IsKnownValue: ksIn.FromOutside, IsKnownRecordedValue: ksIn.InRecordedSet,
	})
	require.Equal(t, VerdictUnclear, vISOIn, "inbound ISO today got %s (%q)", vISOIn, rISOIn)
	vUSIn, _, rUSIn := MatchFieldValueVerdict("date", "01/02/2027", "01/04/2027", Options{
		RecordedAt: jan2, Now: jan4, IsKnownValue: ksIn.FromOutside, IsKnownRecordedValue: ksIn.InRecordedSet,
	})
	require.Equal(t, VerdictUnclear, vUSIn, "inbound US today got %s (%q)", vUSIn, rUSIn)

	// Pod names of different Deployments: refused ONLY when the live Deployment
	// name is known from recorded answers and the index is complete.
	ksPod := NewKnownSet()
	reqPod := NewKnownSet()
	reqPod.AddRequestScalar("orders-api-6f7c9d8b5-x2x4z")
	reqPod.AddRequestScalar("http://orders-api-canary-6f7c9d8b5-x2x4z:8080/hook")
	ansPod := NewKnownSet()
	ansPod.AddAnswerTokensFromText(`{"service":"billing-7f9b8c-klmnp","echo":"orders-api-6f7c9d8b5-x2x4z"}`)
	ksPod.MergeMockOriginAtStream(reqPod, ansPod, dec24.Add(-2*time.Second).UnixNano(), dec24.Add(-time.Second).UnixNano(), false)
	ksPod.Freeze()

	require.True(t, ksPod.FromOutside("pod:billing"), "recorded DNS/service answer must store pod:billing marker")
	require.False(t, ksPod.FromOutside("billing-7f9b8c-klmnp"), "raw pod hostname must not be stored")
	require.False(t, ksPod.FromOutside("pod:orders-api"), "request-only or echoed pod hostname must not be FromOutside")

	podOpts := Options{
		RecordedAt:           dec24,
		Now:                  dec25,
		IsKnownValue:         ksPod.FromOutside,
		IsKnownRecordedValue: ksPod.InRecordedSet,
		WasAnsweredBefore:    ksPod.AnsweredBefore,
	}
	// (a) Unknown live Deployment (and request-only hostname + callback URL) -> VerdictUnclear.
	vUnknownPod, _, rUnknownPod := MatchFieldValueVerdict("hostname", "orders-api-6f7c9d8b5-x2x4z", "staging-orders-api-7c8d9f6b4-k2k5m", podOpts)
	require.Equal(t, VerdictUnclear, vUnknownPod, "unknown pod Deployment must be VerdictUnclear, got %s (%q)", vUnknownPod, rUnknownPod)
	vUnknownURL, _, rUnknownURL := MatchFieldValueVerdict("callback_url", "http://orders-api-canary-6f7c9d8b5-x2x4z:8080/hook", "http://orders-api-7c8d9f6b4-k2k5m:8080/hook", podOpts)
	require.Equal(t, VerdictUnclear, vUnknownURL, "unknown callback pod URL must be VerdictUnclear, got %s (%q)", vUnknownURL, rUnknownURL)
	vUnknownWorker, _, rUnknownWorker := MatchFieldValueVerdict("pod", "orders-6f7c9d8b5-x2x4z", "orders-worker-6f7c9d8b5-x2x4z", baseOpts(dec24, dec25))
	require.Equal(t, VerdictUnclear, vUnknownWorker, "unknown live orders-worker must be VerdictUnclear, got %s (%q)", vUnknownWorker, rUnknownWorker)

	// (b) Live Deployment known from recorded DNS/service answer -> VerdictDifferent.
	vKnownPod, _, rKnownPod := MatchFieldValueVerdict("pod", "payment-7f9b8c-bcdfg", "billing-7f9b8c-klmnp", podOpts)
	require.Equal(t, VerdictDifferent, vKnownPod, "known live pod Deployment must be VerdictDifferent, got %s (%q)", vKnownPod, rKnownPod)
	vKnownPodURL, _, rKnownPodURL := MatchFieldValueVerdict("url", "http://payment-7f9b8c-bcdfg:8080/api", "http://billing-7f9b8c-klmnp:8080/api", podOpts)
	require.Equal(t, VerdictDifferent, vKnownPodURL, "known live pod Deployment URL must be VerdictDifferent, got %s (%q)", vKnownPodURL, rKnownPodURL)

	// (c) Same known pair with IndexIncomplete: true -> VerdictUnclear.
	podIncompleteOpts := podOpts
	podIncompleteOpts.IndexIncomplete = true
	vIncompPod, _, rIncompPod := MatchFieldValueVerdict("pod", "payment-7f9b8c-bcdfg", "billing-7f9b8c-klmnp", podIncompleteOpts)
	require.Equal(t, VerdictUnclear, vIncompPod, "incomplete index pod Deployment must be VerdictUnclear, got %s (%q)", vIncompPod, rIncompPod)

	// Calendar field compounds with id suffix and metric+calendar suffix stay
	// served, while order_id, tenant_id, invoice_number, price_per_month stay
	// refused.
	calServed := []struct {
		field, rec, live string
	}{
		{"month_id", "202612", "202701"},
		{"period_id", "202612", "202701"},
		{"year_id", "2026", "2027"},
		{"week_id", "202652", "202701"},
		{"quarter_id", "2026Q4", "2027Q1"},
		{"date_id", "20261217", "20261226"},
		{"day_id", "20261217", "20261226"},
		{"rate_month", "202612", "202701"},
		{"price_month", "202612", "202701"},
		{"cost_month", "12", "1"},
	}
	for _, tc := range calServed {
		v, _, r := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, baseOpts(dec24, jan2))
		require.Equal(t, VerdictUnclear, v, "calendar field %s (%s -> %s) must be served, got %s (%q)", tc.field, tc.rec, tc.live, v, r)
	}
	calRefused := []struct {
		field, rec, live string
	}{
		{"order_id", "202612", "202701"},
		{"tenant_id", "202612", "202701"},
		{"invoice_number", "202612", "202701"},
		{"price_per_month", "12", "1"},
	}
	for _, tc := range calRefused {
		v, _, r := MatchFieldValueVerdict(tc.field, tc.rec, tc.live, baseOpts(dec24, jan2))
		require.Equal(t, VerdictDifferent, v, "non-calendar field %s (%s -> %s) must stay refused, got %s (%q)", tc.field, tc.rec, tc.live, v, r)
	}

	// Template rule pass-1 preservation and "date HH:MM" skipping in KnownSet.
	ksTmpl := NewKnownSet()
	ansTmpl := NewKnownSet()
	ansTmpl.AddAnswerScalar("2026-12-25 09:00")
	ansTmpl.AddAnswerTokensFromText(`{"slot":"2026-12-25 09:00","key":"customers/202412/statement-2026-12-24.pdf"}`)
	ansTmpl.AddAnswerScalar("customers/202412/statement-2026-12-24.pdf")
	ksTmpl.MergeMockOriginAtStream(nil, ansTmpl, dec24.Add(-2*time.Second).UnixNano(), dec24.Add(-time.Second).UnixNano(), false)
	ksTmpl.Freeze()
	require.False(t, ksTmpl.FromOutside("2026-12-25 09:00"), "date HH:MM must not be indexed in KnownSet")
	require.True(t, ksTmpl.IsAnswerDate("2026-12-25 09:00"), "date HH:MM must be tracked in answerDates")
	require.True(t, ksTmpl.FromOutside("customers/202412/statement-2026-12-24.pdf"))

	tmplOptsDay := Options{
		RecordedAt:           dec24,
		Now:                  dec25,
		IsKnownValue:         ksTmpl.FromOutside,
		IsKnownRecordedValue: ksTmpl.InRecordedSet,
	}
	vSlot, _, rSlot := MatchFieldValueVerdict("slot", "2026-12-25 09:00", "2026-12-26 09:00", tmplOptsDay)
	require.Equal(t, VerdictUnclear, vSlot, "slot date HH:MM must be VerdictUnclear, got %s (%q)", vSlot, rSlot)

	ksSlotInb := NewKnownSet()
	ksSlotInb.AddInbound("2026-12-25 09:00")
	ksSlotInb.Freeze()
	vSlotInb, _, rSlotInb := MatchFieldValueVerdict("slot", "2026-12-25 09:00", "2026-12-26 09:00", Options{
		RecordedAt:           dec24,
		Now:                  dec25,
		IsKnownValue:         ksSlotInb.FromOutside,
		IsKnownRecordedValue: ksSlotInb.InRecordedSet,
	})
	require.Equal(t, VerdictUnclear, vSlotInb, "inbound known slot date HH:MM must still match parent template rule, got %s (%q)", vSlotInb, rSlotInb)

	// Minute-precision "now" when an inbound JSON body carries the same minute
	// must stay VerdictUnclear on both same-day and next-day replays.
	ksCheckinInb := NewKnownSet()
	ksCheckinInb.AddInboundTokensFromText(`{"checkin_at":"2026-12-24 09:00"}`)
	ksCheckinInb.Freeze()
	require.False(t, ksCheckinInb.FromOutside("2026-12-24 09:00"), "inbound JSON tokenization must not glue date HH:MM without seconds")
	dec24Morning := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	dec24Afternoon := time.Date(2026, 12, 24, 16, 20, 0, 0, time.UTC)
	dec25Afternoon := time.Date(2026, 12, 25, 14, 30, 0, 0, time.UTC)
	vMinSame, _, rMinSame := MatchFieldValueVerdict("created_at", "2026-12-24 09:00", "2026-12-24 16:20", Options{
		RecordedAt:           dec24Morning,
		Now:                  dec24Afternoon,
		IsKnownValue:         ksCheckinInb.FromOutside,
		IsKnownRecordedValue: ksCheckinInb.InRecordedSet,
	})
	require.Equal(t, VerdictUnclear, vMinSame, "same-day minute-precision now with matching inbound JSON body must stay VerdictUnclear, got %s (%q)", vMinSame, rMinSame)
	vMinNext, _, rMinNext := MatchFieldValueVerdict("created_at", "2026-12-24 09:00", "2026-12-25 14:30", Options{
		RecordedAt:           dec24Morning,
		Now:                  dec25Afternoon,
		IsKnownValue:         ksCheckinInb.FromOutside,
		IsKnownRecordedValue: ksCheckinInb.InRecordedSet,
	})
	require.Equal(t, VerdictUnclear, vMinNext, "next-day minute-precision now with matching inbound JSON body must stay VerdictUnclear, got %s (%q)", vMinNext, rMinNext)

	tmplOptsYear := Options{
		RecordedAt:           dec24,
		Now:                  jan2,
		IsKnownValue:         ksTmpl.FromOutside,
		IsKnownRecordedValue: ksTmpl.InRecordedSet,
	}
	vEdge, _, rEdge := MatchFieldValueVerdict("key",
		"customers/202412/statement-2026-12-24.pdf",
		"customers/202412/statement-2027-01-02.pdf",
		tmplOptsYear)
	require.Equal(t, VerdictUnclear, vEdge, "24-month edge constant inside dated template must be VerdictUnclear, got %s (%q)", vEdge, rEdge)

	// AWS SigV4 credential scope must stay VerdictAppMinted (template rule off
	// for credential scope fields).
	vCred, kCred, rCred := MatchFieldValueVerdict("X-Amz-Credential",
		"AKIAIOSFODNN7EXAMPLE/20261224/us-east-1/s3/aws4_request",
		"AKIAIOSFODNN7EXAMPLE/20261225/us-east-1/s3/aws4_request",
		baseOpts(dec24, dec25))
	require.Equal(t, VerdictAppMinted, vCred, "X-Amz-Credential must stay VerdictAppMinted, got %s (%q)", vCred, rCred)
	require.Equal(t, KindCredentialHeader, kCred)
}

func TestDynamicVal_MonotoneAgainstFrozenBaseAndParent(t *testing.T) {
	type monoPair struct {
		Name string `json:"name"`
		Rec  string `json:"rec"`
		Live string `json:"live"`
	}
	type monoClock struct {
		Name  string    `json:"name"`
		RecAt time.Time `json:"recAt"`
		Now   time.Time `json:"now"`
	}
	type monoSpec struct {
		Fields []string    `json:"fields"`
		Pairs  []monoPair  `json:"pairs"`
		Clocks []monoClock `json:"clocks"`
		Modes  []string    `json:"modes"`
	}

	spec := monoSpec{
		Fields: []string{
			"", "date", "period", "month", "day", "week", "quarter", "qtr", "year",
			"from", "to", "start", "end", "slot", "key", "file", "url", "q",
			"hostname", "pod", "peer", "callback_url", "X-Amz-Credential",
			"X-Goog-Credential", "credential", "status", "yearweek", "fromYear",
			"price", "cost", "amount", "total", "limit", "max", "min", "count",
			"rate", "qty", "price_per_month", "max_per_day", "calls_per_week",
			"order_id", "tenant_id", "invoice_number", "batch_id", "run_id",
			"batch_no", "batch_number", "so_no", "max_items", "min_price", "max_count",
			"month_id", "period_id", "year_id", "week_id", "quarter_id", "date_id", "day_id",
			"monthNumber", "month_number", "weekNumber", "week_no", "quarter_no", "day_number",
			"maxYear", "minMonth", "max_quarter", "min_week", "max_day",
			"max_date", "min_date", "rate_month", "price_month", "cost_month", "rate_date", "price_date",
		},
		Pairs: []monoPair{
			{"year_next", "2026", "2027"},
			{"year_last3", "2024", "2025"},
			{"year_skip", "2025", "2027"},
			{"ym_compact_turn", "202612", "202701"},
			{"ym_compact_6m", "202607", "202608"},
			{"ym_compact_ytd", "202601", "202701"},
			{"ym_compact_edge", "202412", "202501"},
			{"ym_dash", "2026-12", "2027-01"},
			{"ym_slash", "2026/12", "2027/01"},
			{"ym_dot", "2026.12", "2027.01"},
			{"qtr_compact", "2026Q4", "2027Q1"},
			{"qtr_dash", "2026-Q4", "2027-Q1"},
			{"qtr_last4", "2026Q1", "2026Q2"},
			{"qtr_bare_upper", "Q4", "Q1"},
			{"qtr_bare_lower", "q4", "q1"},
			{"qtr_bare_num", "4", "1"},
			{"week_compact", "202652", "202701"},
			{"week_compact_w0", "202651", "202700"},
			{"week_iso_dash", "2026-W52", "2027-W01"},
			{"week_iso_compact", "2026W52", "2027W01"},
			{"week_bare", "52", "1"},
			{"month_bare_turn", "12", "1"},
			{"month_bare_prev", "11", "12"},
			{"day_bare_turn", "24", "2"},
			{"day_bare_next", "24", "25"},
			{"day_bare_ny", "31", "1"},
			{"month_name_full", "December", "January"},
			{"month_name_abbr", "Dec", "Jan"},
			{"month_name_lower", "december", "january"},
			{"month_name_upper", "DEC", "JAN"},
			{"ymd_compact_1d", "20261224", "20261225"},
			{"ymd_compact_turn", "20261224", "20270102"},
			{"ymd_compact_yest", "20261223", "20261224"},
			{"ymd_compact_7d", "20261217", "20261226"},
			{"ymd_compact_m1", "20261201", "20270101"},
			{"ymd_compact_ny", "20261231", "20270101"},
			{"ymd_compact_far", "19991231", "20050101"},
			{"iso_1d", "2026-12-24", "2026-12-25"},
			{"iso_turn", "2026-12-24", "2027-01-02"},
			{"iso_yest", "2026-12-23", "2026-12-24"},
			{"iso_ny", "2026-12-31", "2027-01-01"},
			{"slash_us_turn", "12/24/2026", "01/02/2027"},
			{"slash_dmy_turn", "24/12/2026", "02/01/2027"},
			{"dash_dmy_turn", "24-12-2026", "02-01-2027"},
			{"dot_ymd_turn", "2026.12.24", "2027.01.02"},
			{"named_dmy_turn", "24-Dec-2026", "02-Jan-2027"},
			{"date_hhmm_1d", "2026-12-25 09:00", "2026-12-26 09:00"},
			{"date_hhmm_turn", "2026-12-24 09:00", "2027-01-02 09:00"},
			{"date_hhmm_same_day_moved", "2026-12-24 09:00", "2026-12-24 16:20"},
			{"date_hhmm_next_day_moved", "2026-12-24 09:00", "2026-12-25 14:30"},
			{"rfc3339_1d", "2026-12-24T10:00:00Z", "2026-12-25T10:00:00Z"},
			{"sql_dt_1d", "2026-12-24 10:00:00", "2026-12-25 10:00:00"},
			{"tmpl_delim", "report-2026-12-24.csv", "report-2027-01-02.csv"},
			{"tmpl_compact", "sales_20261224.csv", "sales_20270102.csv"},
			{"tmpl_edge24m", "customers/202412/statement-2026-12-24.pdf", "customers/202412/statement-2027-01-02.pdf"},
			{"tmpl_folder_uuid", "exports/orders-2026-12-24/550e8400-e29b-41d4-a716-446655440000.csv", "exports/orders-2027-01-02/661f9511-f3ac-42e5-b827-557766551111.csv"},
			{"tmpl_query_dt", "created:>=2026-12-23T00:00:00Z", "created:>=2026-12-24T00:00:00Z"},
			{"tmpl_priv_url", "http://10.0.0.5:9000/reports/report-2026-12-23.csv", "http://10.0.0.5:9000/reports/report-2026-12-24.csv"},
			{"pod_same_dep", "orders-api-6f7c9d8b5-x2x4z", "orders-api-6f7c9d8b5-klmnp"},
			{"pod_diff_dep", "orders-api-6f7c9d8b5-x2x4z", "staging-orders-api-7c8d9f6b4-k2k5m"},
			{"pod_diff_url", "http://orders-api-canary-6f7c9d8b5-x2x4z:8080/hook", "http://orders-api-7c8d9f6b4-k2k5m:8080/hook"},
			{"ip_pair", "10.244.1.15:8080", "10.244.2.20:8080"},
			{"ip_vs_pod", "10.244.1.15:8080", "worker-7f9b8c-bcdfg:8080"},
			{"aws_cred_scope", "AKIAIOSFODNN7EXAMPLE/20261224/us-east-1/s3/aws4_request", "AKIAIOSFODNN7EXAMPLE/20261225/us-east-1/s3/aws4_request"},
		},
		Clocks: []monoClock{
			{"dec24_dec25", time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC), time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)},
			{"dec24_jan2", time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC), time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)},
			{"dec31_jan1", time.Date(2026, 12, 31, 23, 30, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 30, 0, 0, time.UTC)},
		},
		Modes: []string{"unknown", "rec_in_answer", "rec_in_request", "incomplete", "inbound_rec", "inbound_json_tokens", "live_in_answer"},
	}

	// Evaluate the full generated matrix on HEAD first (always runs, even
	// without git history).
	emptyKS := NewKnownSet()
	emptyKS.Freeze()
	ansSets := make([][]*KnownSet, len(spec.Clocks))
	reqSets := make([][]*KnownSet, len(spec.Clocks))
	liveAnsSets := make([][]*KnownSet, len(spec.Clocks))
	inbSets := make([]*KnownSet, len(spec.Pairs))
	inbJSONSets := make([]*KnownSet, len(spec.Pairs))
	for pi, p := range spec.Pairs {
		ksI := NewKnownSet()
		ksI.AddInbound(p.Rec)
		ksI.AddInboundTokensFromText(p.Rec)
		ksI.Freeze()
		inbSets[pi] = ksI

		ksIJ := NewKnownSet()
		ksIJ.AddInboundTokensFromText(`{"v":"` + p.Rec + `"}`)
		ksIJ.Freeze()
		inbJSONSets[pi] = ksIJ
	}
	for ci, cc := range spec.Clocks {
		ansSets[ci] = make([]*KnownSet, len(spec.Pairs))
		reqSets[ci] = make([]*KnownSet, len(spec.Pairs))
		liveAnsSets[ci] = make([]*KnownSet, len(spec.Pairs))
		for pi, p := range spec.Pairs {
			ksA := NewKnownSet()
			resp := NewKnownSet()
			resp.AddAnswerScalar(p.Rec)
			resp.AddAnswerTokensFromText(p.Rec)
			ksA.MergeMockOriginAtStream(nil, resp, cc.RecAt.Add(-2*time.Second).UnixNano(), cc.RecAt.Add(-time.Second).UnixNano(), false)
			ksA.Freeze()
			ansSets[ci][pi] = ksA

			ksR := NewKnownSet()
			req := NewKnownSet()
			req.AddRequestScalar(p.Rec)
			req.AddRequestTokensFromText(p.Rec)
			ksR.MergeMockOriginAtStream(req, nil, cc.RecAt.UnixNano(), cc.RecAt.Add(time.Second).UnixNano(), false)
			ksR.Freeze()
			reqSets[ci][pi] = ksR

			ksL := NewKnownSet()
			respL := NewKnownSet()
			respL.AddAnswerScalar(p.Live)
			respL.AddAnswerTokensFromText(p.Live)
			ksL.MergeMockOriginAtStream(nil, respL, cc.RecAt.Add(-2*time.Second).UnixNano(), cc.RecAt.Add(-time.Second).UnixNano(), false)
			ksL.Freeze()
			liveAnsSets[ci][pi] = ksL
		}
	}

	totalCases := len(spec.Clocks) * len(spec.Pairs) * len(spec.Modes) * len(spec.Fields)
	headVerdicts := make(map[string]string, totalCases)
	for ci, cc := range spec.Clocks {
		for pi, p := range spec.Pairs {
			for _, mode := range spec.Modes {
				opts := Options{RecordedAt: cc.RecAt, Now: cc.Now}
				switch mode {
				case "unknown":
					opts.IsKnownValue = emptyKS.FromOutside
					opts.IsKnownRecordedValue = emptyKS.InRecordedSet
					opts.WasAnsweredBefore = emptyKS.AnsweredBefore
				case "rec_in_answer":
					ks := ansSets[ci][pi]
					opts.IsKnownValue = ks.FromOutside
					opts.IsKnownRecordedValue = ks.InRecordedSet
					opts.WasAnsweredBefore = ks.AnsweredBefore
				case "rec_in_request":
					ks := reqSets[ci][pi]
					opts.IsKnownValue = ks.FromOutside
					opts.IsKnownRecordedValue = ks.InRecordedSet
					opts.WasAnsweredBefore = ks.AnsweredBefore
				case "incomplete":
					ks := ansSets[ci][pi]
					opts.IndexIncomplete = true
					opts.IsKnownValue = ks.FromOutside
					opts.IsKnownRecordedValue = ks.InRecordedSet
					opts.WasAnsweredBefore = ks.AnsweredBefore
				case "inbound_rec":
					ks := inbSets[pi]
					opts.IsKnownValue = ks.FromOutside
					opts.IsKnownRecordedValue = ks.InRecordedSet
				case "inbound_json_tokens":
					ks := inbJSONSets[pi]
					opts.IsKnownValue = ks.FromOutside
					opts.IsKnownRecordedValue = ks.InRecordedSet
				case "live_in_answer":
					ks := liveAnsSets[ci][pi]
					opts.IsKnownValue = ks.FromOutside
					opts.IsKnownRecordedValue = ks.InRecordedSet
					opts.WasAnsweredBefore = ks.AnsweredBefore
				}
				for _, field := range spec.Fields {
					v, _, _ := MatchFieldValueVerdict(field, p.Rec, p.Live, opts)
					key := cc.Name + "|" + p.Name + "|" + mode + "|" + field
					headVerdicts[key] = v.String()
				}
			}
		}
	}
	require.Equal(t, totalCases, len(headVerdicts))

	// Sanity assertions that always run even in git-less staging directories.
	for _, field := range []string{"month_id", "period_id", "rate_month", "price_month", "cost_month"} {
		require.Equal(t, VerdictUnclear.String(), headVerdicts["dec24_jan2|ym_compact_turn|rec_in_answer|"+field], field)
	}
	require.Equal(t, VerdictUnclear.String(), headVerdicts["dec24_dec25|pod_diff_dep|unknown|hostname"])
	require.Equal(t, VerdictUnclear.String(), headVerdicts["dec24_dec25|pod_diff_dep|rec_in_request|hostname"])
	require.Equal(t, VerdictDifferent.String(), headVerdicts["dec24_dec25|pod_diff_dep|live_in_answer|hostname"])
	require.Equal(t, VerdictUnclear.String(), headVerdicts["dec24_dec25|date_hhmm_1d|rec_in_answer|slot"])
	require.Equal(t, VerdictUnclear.String(), headVerdicts["dec24_jan2|tmpl_edge24m|rec_in_answer|key"])
	require.Equal(t, VerdictAppMinted.String(), headVerdicts["dec24_dec25|aws_cred_scope|unknown|X-Amz-Credential"])

	// When git history contains the frozen base and parent commits, compile and
	// run BOTH frozen copies over the exact same generated matrix and assert
	// zero unintended new refusals or app_minted downgrades.
	const (
		baseSHA   = "5eb9dc9eeb9428fe5e6e4230a46cf9cf89f62420"
		parentSHA = "0d86d2a98d6c4300fbfda4f7bb014a617ea300a7"
	)
	hasCommit := func(sha string) bool {
		return exec.Command("git", "cat-file", "-e", sha+"^{commit}").Run() == nil
	}
	if !hasCommit(baseSHA) || !hasCommit(parentSHA) {
		return
	}

	specBytes, err := json.Marshal(spec)
	require.NoError(t, err)

	const frozenDriverSrc = `package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"time"

	dv "frozenmono/dv"
)

type monoPair struct {
	Name string ` + "`json:\"name\"`" + `
	Rec  string ` + "`json:\"rec\"`" + `
	Live string ` + "`json:\"live\"`" + `
}

type monoClock struct {
	Name  string    ` + "`json:\"name\"`" + `
	RecAt time.Time ` + "`json:\"recAt\"`" + `
	Now   time.Time ` + "`json:\"now\"`" + `
}

type monoSpec struct {
	Fields []string    ` + "`json:\"fields\"`" + `
	Pairs  []monoPair  ` + "`json:\"pairs\"`" + `
	Clocks []monoClock ` + "`json:\"clocks\"`" + `
	Modes  []string    ` + "`json:\"modes\"`" + `
}

func main() {
	var spec monoSpec
	if err := json.NewDecoder(os.Stdin).Decode(&spec); err != nil {
		panic(err)
	}
	emptyKS := dv.NewKnownSet()
	emptyKS.Freeze()
	ansSets := make([][]*dv.KnownSet, len(spec.Clocks))
	reqSets := make([][]*dv.KnownSet, len(spec.Clocks))
	liveAnsSets := make([][]*dv.KnownSet, len(spec.Clocks))
	inbSets := make([]*dv.KnownSet, len(spec.Pairs))
	inbJSONSets := make([]*dv.KnownSet, len(spec.Pairs))
	for pi, p := range spec.Pairs {
		ksI := dv.NewKnownSet()
		ksI.AddInbound(p.Rec)
		ksI.AddInboundTokensFromText(p.Rec)
		ksI.Freeze()
		inbSets[pi] = ksI

		ksIJ := dv.NewKnownSet()
		ksIJ.AddInboundTokensFromText(` + "`{\"v\":\"`" + ` + p.Rec + ` + "`\"}`" + `)
		ksIJ.Freeze()
		inbJSONSets[pi] = ksIJ
	}
	for ci, cc := range spec.Clocks {
		ansSets[ci] = make([]*dv.KnownSet, len(spec.Pairs))
		reqSets[ci] = make([]*dv.KnownSet, len(spec.Pairs))
		liveAnsSets[ci] = make([]*dv.KnownSet, len(spec.Pairs))
		for pi, p := range spec.Pairs {
			ksA := dv.NewKnownSet()
			resp := dv.NewKnownSet()
			resp.AddAnswerScalar(p.Rec)
			resp.AddAnswerTokensFromText(p.Rec)
			ksA.MergeMockOriginAtStream(nil, resp, cc.RecAt.Add(-2*time.Second).UnixNano(), cc.RecAt.Add(-time.Second).UnixNano(), false)
			ksA.Freeze()
			ansSets[ci][pi] = ksA

			ksR := dv.NewKnownSet()
			req := dv.NewKnownSet()
			req.AddRequestScalar(p.Rec)
			req.AddRequestTokensFromText(p.Rec)
			ksR.MergeMockOriginAtStream(req, nil, cc.RecAt.UnixNano(), cc.RecAt.Add(time.Second).UnixNano(), false)
			ksR.Freeze()
			reqSets[ci][pi] = ksR

			ksL := dv.NewKnownSet()
			respL := dv.NewKnownSet()
			respL.AddAnswerScalar(p.Live)
			respL.AddAnswerTokensFromText(p.Live)
			ksL.MergeMockOriginAtStream(nil, respL, cc.RecAt.Add(-2*time.Second).UnixNano(), cc.RecAt.Add(-time.Second).UnixNano(), false)
			ksL.Freeze()
			liveAnsSets[ci][pi] = ksL
		}
	}
	w := bufio.NewWriterSize(os.Stdout, 1<<20)
	defer w.Flush()
	for ci, cc := range spec.Clocks {
		for pi, p := range spec.Pairs {
			for _, mode := range spec.Modes {
				opts := dv.Options{RecordedAt: cc.RecAt, Now: cc.Now}
				switch mode {
				case "unknown":
					opts.IsKnownValue = emptyKS.FromOutside
					opts.IsKnownRecordedValue = emptyKS.InRecordedSet
					opts.WasAnsweredBefore = emptyKS.AnsweredBefore
				case "rec_in_answer":
					ks := ansSets[ci][pi]
					opts.IsKnownValue = ks.FromOutside
					opts.IsKnownRecordedValue = ks.InRecordedSet
					opts.WasAnsweredBefore = ks.AnsweredBefore
				case "rec_in_request":
					ks := reqSets[ci][pi]
					opts.IsKnownValue = ks.FromOutside
					opts.IsKnownRecordedValue = ks.InRecordedSet
					opts.WasAnsweredBefore = ks.AnsweredBefore
				case "incomplete":
					ks := ansSets[ci][pi]
					opts.IndexIncomplete = true
					opts.IsKnownValue = ks.FromOutside
					opts.IsKnownRecordedValue = ks.InRecordedSet
					opts.WasAnsweredBefore = ks.AnsweredBefore
				case "inbound_rec":
					ks := inbSets[pi]
					opts.IsKnownValue = ks.FromOutside
					opts.IsKnownRecordedValue = ks.InRecordedSet
				case "inbound_json_tokens":
					ks := inbJSONSets[pi]
					opts.IsKnownValue = ks.FromOutside
					opts.IsKnownRecordedValue = ks.InRecordedSet
				case "live_in_answer":
					ks := liveAnsSets[ci][pi]
					opts.IsKnownValue = ks.FromOutside
					opts.IsKnownRecordedValue = ks.InRecordedSet
					opts.WasAnsweredBefore = ks.AnsweredBefore
				}
				for _, field := range spec.Fields {
					v, _, _ := dv.MatchFieldValueVerdict(field, p.Rec, p.Live, opts)
					fmt.Fprintf(w, "%s|%s|%s|%s=%s\n", cc.Name, p.Name, mode, field, v.String())
				}
			}
		}
	}
}
`

	runFrozen := func(sha, label string) map[string]string {
		dir := filepath.Join(t.TempDir(), label)
		dvDir := filepath.Join(dir, "dv")
		require.NoError(t, os.MkdirAll(dvDir, 0o755))
		for _, fname := range []string{"dynamicval.go", "known_set.go", "presigned.go", "timestamp.go"} {
			out, gerr := exec.Command("git", "show", sha+":pkg/agent/proxy/integrations/dynamicval/"+fname).Output()
			require.NoError(t, gerr, "git show %s:%s", sha, fname)
			require.NoError(t, os.WriteFile(filepath.Join(dvDir, fname), out, 0o600))
		}
		require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module frozenmono\n\ngo 1.23\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte(frozenDriverSrc), 0o600))

		cmd := exec.Command("go", "run", ".")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=off")
		cmd.Stdin = bytes.NewReader(specBytes)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		require.NoError(t, cmd.Run(), "frozen %s run failed: %s", label, stderr.String())

		res := make(map[string]string, totalCases)
		sc := bufio.NewScanner(&stdout)
		for sc.Scan() {
			k, v, ok := strings.Cut(sc.Text(), "=")
			if ok {
				res[k] = v
			}
		}
		require.NoError(t, sc.Err())
		require.Equal(t, totalCases, len(res), "frozen %s produced unexpected count", label)
		return res
	}

	baseVerdicts := runFrozen(baseSHA, "base")
	parentVerdicts := runFrozen(parentSHA, "parent")

	// Ruled parent-only exclusions that remain refused as in the merge base:
	// (1) non-calendar field names on calendar periods, (2) credential-scope
	// fields skipping template masking so X-Amz-Credential stays app_minted,
	// and (3) known live pod Deployment names differing from recorded.
	ruledParentRefusal := func(pairName, mode, field string) bool {
		if isNonCalendarFieldName(field) {
			return true
		}
		if isCredentialScopeFieldName(field) {
			return true
		}
		if mode == "live_in_answer" && (pairName == "pod_diff_dep" || pairName == "pod_diff_url") {
			return true
		}
		return false
	}

	for key, hv := range headVerdicts {
		bv := baseVerdicts[key]
		pv := parentVerdicts[key]
		if bv != VerdictDifferent.String() && hv == VerdictDifferent.String() {
			t.Fatalf("monotone violation vs base (%s): base=%s parent=%s head=%s", key, bv, pv, hv)
		}
		if (bv == VerdictAppMinted.String() || pv == VerdictAppMinted.String()) && hv != VerdictAppMinted.String() {
			t.Fatalf("app_minted downgrade (%s): base=%s parent=%s head=%s", key, bv, pv, hv)
		}
		if pv != VerdictDifferent.String() && hv == VerdictDifferent.String() {
			parts := strings.Split(key, "|")
			require.Len(t, parts, 4)
			if !ruledParentRefusal(parts[1], parts[2], parts[3]) {
				t.Fatalf("monotone violation vs parent (%s): base=%s parent=%s head=%s", key, bv, pv, hv)
			}
		}
	}
}
