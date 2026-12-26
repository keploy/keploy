package http

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	nethttp "net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makeHMACSHA256SigWithSlashes(t *testing.T, seed string, wantSlashes int) string {
	t.Helper()
	for i := 0; i < 50000; i++ {
		mac := hmac.New(sha256.New, []byte("secret-key-"+seed))
		_, _ = fmt.Fprintf(mac, "%s-%d", seed, i)
		sig := base64.StdEncoding.EncodeToString(mac.Sum(nil))
		if strings.Count(sig, "/") == wantSlashes {
			return sig
		}
	}
	t.Fatalf("failed to find HMAC-SHA256 base64 signature with %d slashes", wantSlashes)
	return ""
}

func makeHMACSHA1SigWithSlashes(t *testing.T, seed string, wantSlashes int, forbidDigits bool) string {
	t.Helper()
	for i := 0; i < 200000; i++ {
		mac := hmac.New(sha1.New, []byte("secret-key-"+seed))
		_, _ = fmt.Fprintf(mac, "%s-%d", seed, i)
		sig := base64.StdEncoding.EncodeToString(mac.Sum(nil))
		if strings.Count(sig, "/") != wantSlashes {
			continue
		}
		if forbidDigits && strings.ContainsAny(sig, "0123456789") {
			continue
		}
		return sig
	}
	t.Fatalf("failed to find HMAC-SHA1 base64 signature with %d slashes (forbidDigits=%v)", wantSlashes, forbidDigits)
	return ""
}

func makeRSALikeSigWithSlashes(t *testing.T, seed string, wantSlashes int) string {
	t.Helper()
	for i := 0; i < 50000; i++ {
		buf := make([]byte, 0, 256)
		for block := 0; block < 8; block++ {
			mac := hmac.New(sha256.New, []byte(fmt.Sprintf("rsa-%s-%d", seed, block)))
			_, _ = fmt.Fprintf(mac, "%s-%d-%d", seed, i, block)
			buf = append(buf, mac.Sum(nil)...)
		}
		sig := base64.StdEncoding.EncodeToString(buf)
		if strings.Count(sig, "/") == wantSlashes {
			return sig
		}
	}
	t.Fatalf("failed to find RSA-2048-sized base64 signature with %d slashes", wantSlashes)
	return ""
}

type mockReplayQueryTestDb struct {
	*outsideConsumeMockDb
	mockReplay bool
}

func (d *mockReplayQueryTestDb) MockReplaySession() bool {
	return d.mockReplay
}

func matchStrictQueryCase(t *testing.T, method, recURL, liveURL string, recAt time.Time, mockReplay bool) (bool, *models.Mock) {
	t.Helper()
	m := makeHTTPUnitMock("signed-query-mock", method, recURL,
		map[string]string{"Host": "api.local"}, "", models.LifetimePerTest, recAt)
	db := &mockReplayQueryTestDb{
		outsideConsumeMockDb: &outsideConsumeMockDb{
			mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
			perTest:   []*models.Mock{m},
			testName:  "test-query-slash-sig",
		},
		mockReplay: mockReplay,
	}
	h := &HTTP{Logger: zap.NewNop()}
	u, err := url.Parse(liveURL)
	if err != nil {
		t.Fatalf("parse liveURL %q: %v", liveURL, err)
	}
	in := &req{
		method: method,
		url:    u,
		header: nethttp.Header{"Host": {"api.local"}},
	}
	ok, stub, _, err := h.match(context.Background(), in, db, nil, nil, nil, false, false, false, true, false)
	if err != nil {
		t.Fatalf("match(%q -> %q) returned error: %v", recURL, liveURL, err)
	}
	return ok, stub
}

func TestStrictHTTP_SignedQueryWithSlashesJudgedWholeFirst(t *testing.T) {
	recAt := time.Now().UTC().Add(-2 * time.Hour)
	recTS := strconv.FormatInt(recAt.UnixMilli(), 10)
	liveTS := strconv.FormatInt(time.Now().UTC().UnixMilli(), 10)
	recExp := strconv.FormatInt(recAt.Add(15*time.Minute).Unix(), 10)
	liveExp := strconv.FormatInt(time.Now().UTC().Add(15*time.Minute).Unix(), 10)
	recISO := recAt.Format("2006-01-02T15:04:05Z")
	liveISO := time.Now().UTC().Format("2006-01-02T15:04:05Z")

	// Construct a canonical 44-char Base64 signature whose prefix before '/'
	// is a 27-char alphanumeric segment starting with '1' (KSUID shape) to
	// guard against segment-level structured-ID false rejection.
	ksuidPrefixSig := "1aB2cD3eF4gH5jK6mN7pQ8rS9tU/vW0xY1zA2bC3dE0="
	if dec, err := base64.StdEncoding.DecodeString(ksuidPrefixSig); err != nil || len(dec) != 32 {
		t.Fatalf("invalid test vector ksuidPrefixSig: err=%v len=%d", err, len(dec))
	}
	leadingDoubleSlashSig := "/aB3//cD9+eF2gH7jK4mN8pQ1rS5tU0vW6xY3zA9bC0="
	if dec, err := base64.StdEncoding.DecodeString(leadingDoubleSlashSig); err != nil || len(dec) != 32 {
		t.Fatalf("invalid test vector leadingDoubleSlashSig: err=%v len=%d", err, len(dec))
	}

	t.Run("dingtalk_sign_equal_slash_count", func(t *testing.T) {
		recSig := makeHMACSHA256SigWithSlashes(t, "dt-eq-rec", 1)
		liveSig := makeHMACSHA256SigWithSlashes(t, "dt-eq-live", 1)
		recURL := "http://api.local/robot/send?access_token=abc1234567890&timestamp=" + recTS + "&sign=" + url.QueryEscape(recSig)
		liveURL := "http://api.local/robot/send?access_token=abc1234567890&timestamp=" + liveTS + "&sign=" + url.QueryEscape(liveSig)
		ok, stub := matchStrictQueryCase(t, nethttp.MethodPost, recURL, liveURL, recAt, false)
		if !ok || stub == nil {
			t.Fatalf("DingTalk sign with 1 slash on both sides must match; rec=%q live=%q", recSig, liveSig)
		}
	})

	t.Run("dingtalk_sign_unequal_slash_count", func(t *testing.T) {
		recSig := makeHMACSHA256SigWithSlashes(t, "dt-uneq-rec", 1)
		liveSig := makeHMACSHA256SigWithSlashes(t, "dt-uneq-live", 2)
		recURL := "http://api.local/robot/send?access_token=abc1234567890&timestamp=" + recTS + "&sign=" + url.QueryEscape(recSig)
		liveURL := "http://api.local/robot/send?access_token=abc1234567890&timestamp=" + liveTS + "&sign=" + url.QueryEscape(liveSig)
		ok, stub := matchStrictQueryCase(t, nethttp.MethodPost, recURL, liveURL, recAt, false)
		if !ok || stub == nil {
			t.Fatalf("DingTalk sign with 1 vs 2 slashes must match; rec=%q live=%q", recSig, liveSig)
		}
	})

	t.Run("dingtalk_sign_zero_vs_one_slash", func(t *testing.T) {
		recSig := makeHMACSHA256SigWithSlashes(t, "dt-01-rec", 0)
		liveSig := makeHMACSHA256SigWithSlashes(t, "dt-01-live", 1)
		recURL := "http://api.local/robot/send?access_token=abc1234567890&timestamp=" + recTS + "&sign=" + url.QueryEscape(recSig)
		liveURL := "http://api.local/robot/send?access_token=abc1234567890&timestamp=" + liveTS + "&sign=" + url.QueryEscape(liveSig)
		ok, stub := matchStrictQueryCase(t, nethttp.MethodPost, recURL, liveURL, recAt, false)
		if !ok || stub == nil {
			t.Fatalf("DingTalk sign with 0 vs 1 slash must match; rec=%q live=%q", recSig, liveSig)
		}
	})

	t.Run("dingtalk_sign_leading_double_slash_and_ksuid_like_chunk", func(t *testing.T) {
		recURL := "http://api.local/robot/send?access_token=abc1234567890&timestamp=" + recTS + "&sign=" + url.QueryEscape(ksuidPrefixSig)
		liveURL := "http://api.local/robot/send?access_token=abc1234567890&timestamp=" + liveTS + "&sign=" + url.QueryEscape(leadingDoubleSlashSig)
		ok, stub := matchStrictQueryCase(t, nethttp.MethodPost, recURL, liveURL, recAt, false)
		if !ok || stub == nil {
			t.Fatalf("DingTalk sign with KSUID-like prefix chunk and leading/double slashes must match")
		}
	})

	t.Run("s3_v2_signature_unequal_slashes_and_zero_digits", func(t *testing.T) {
		recSig := makeHMACSHA1SigWithSlashes(t, "s3v2-rec", 1, true)
		liveSig := makeHMACSHA1SigWithSlashes(t, "s3v2-live", 2, false)
		recURL := "http://api.local/bucket/object.bin?AWSAccessKeyId=AKIAIOSFODNN7EXAMPLE&Expires=" + recExp + "&Signature=" + url.QueryEscape(recSig)
		liveURL := "http://api.local/bucket/object.bin?AWSAccessKeyId=AKIAIOSFODNN7EXAMPLE&Expires=" + liveExp + "&Signature=" + url.QueryEscape(liveSig)
		ok, stub := matchStrictQueryCase(t, nethttp.MethodGet, recURL, liveURL, recAt, false)
		if !ok || stub == nil {
			t.Fatalf("S3 V2 Signature with 1 (no-digit) vs 2 slashes must match; rec=%q live=%q", recSig, liveSig)
		}
	})

	t.Run("alibaba_rpc_signature_with_slashes", func(t *testing.T) {
		recSig := makeHMACSHA1SigWithSlashes(t, "ali-rec", 1, false)
		liveSig := makeHMACSHA1SigWithSlashes(t, "ali-live", 2, false)
		recURL := "http://api.local/?Action=DescribeInstances&AccessKeyId=LTAI5tTestKey&SignatureNonce=11111111-2222-4333-8444-555555555555&Timestamp=" + url.QueryEscape(recISO) + "&Signature=" + url.QueryEscape(recSig)
		liveURL := "http://api.local/?Action=DescribeInstances&AccessKeyId=LTAI5tTestKey&SignatureNonce=aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee&Timestamp=" + url.QueryEscape(liveISO) + "&Signature=" + url.QueryEscape(liveSig)
		ok, stub := matchStrictQueryCase(t, nethttp.MethodGet, recURL, liveURL, recAt, false)
		if !ok || stub == nil {
			t.Fatalf("Alibaba RPC Signature with slashes must match; rec=%q live=%q", recSig, liveSig)
		}
	})

	t.Run("gcs_v2_rsa_signature_with_multiple_slashes", func(t *testing.T) {
		recSig := makeRSALikeSigWithSlashes(t, "gcs-rec", 4)
		liveSig := makeRSALikeSigWithSlashes(t, "gcs-live", 6)
		recURL := "http://api.local/bucket/item.json?GoogleAccessId=svc@proj.iam.gserviceaccount.com&Expires=" + recExp + "&Signature=" + url.QueryEscape(recSig)
		liveURL := "http://api.local/bucket/item.json?GoogleAccessId=svc@proj.iam.gserviceaccount.com&Expires=" + liveExp + "&Signature=" + url.QueryEscape(liveSig)
		ok, stub := matchStrictQueryCase(t, nethttp.MethodGet, recURL, liveURL, recAt, false)
		if !ok || stub == nil {
			t.Fatalf("GCS V2 RSA Signature with 4 vs 6 slashes must match")
		}
	})

	t.Run("arbitrary_param_name_base64_signature_with_slashes", func(t *testing.T) {
		recSig := makeHMACSHA256SigWithSlashes(t, "arb-rec", 1)
		liveSig := makeHMACSHA256SigWithSlashes(t, "arb-live", 2)
		recURL := "http://api.local/v1/hook?ts=" + recTS + "&s=" + url.QueryEscape(recSig)
		liveURL := "http://api.local/v1/hook?ts=" + liveTS + "&s=" + url.QueryEscape(liveSig)
		ok, stub := matchStrictQueryCase(t, nethttp.MethodPost, recURL, liveURL, recAt, false)
		if !ok || stub == nil {
			t.Fatalf("Base64 signature under non-signature query param name 's' must match; rec=%q live=%q", recSig, liveSig)
		}
	})

	t.Run("arbitrary_param_name_base64_signature_zero_digits", func(t *testing.T) {
		recSig := makeHMACSHA1SigWithSlashes(t, "arbnodig-rec", 1, true)
		liveSig := makeHMACSHA1SigWithSlashes(t, "arbnodig-live", 1, true)
		recURL := "http://api.local/v1/hook?ts=" + recTS + "&foo=" + url.QueryEscape(recSig)
		liveURL := "http://api.local/v1/hook?ts=" + liveTS + "&foo=" + url.QueryEscape(liveSig)
		ok, stub := matchStrictQueryCase(t, nethttp.MethodPost, recURL, liveURL, recAt, false)
		if !ok || stub == nil {
			t.Fatalf("zero-digit Base64 signature under arbitrary query param 'foo' must match; rec=%q live=%q", recSig, liveSig)
		}
	})

	t.Run("preserved_dynamic_path_segments_in_query", func(t *testing.T) {
		recURL := "http://api.local/v1/list?prefix=" + url.QueryEscape("keploy.io/dedup-archive/11111111-2222-4333-8444-555555555555/")
		liveURL := "http://api.local/v1/list?prefix=" + url.QueryEscape("keploy.io/dedup-archive/aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee/")
		ok, stub := matchStrictQueryCase(t, nethttp.MethodGet, recURL, liveURL, recAt, false)
		if !ok || stub == nil {
			t.Fatalf("query path with dynamic UUID segment must still match")
		}
	})

	t.Run("preserved_dated_folder_path_in_query", func(t *testing.T) {
		today := time.Now().UTC()
		yesterday := today.AddDate(0, 0, -1)
		recURL := "http://api.local/v1/list?prefix=" + url.QueryEscape(fmt.Sprintf("logs/%04d/%02d/%02d/events", yesterday.Year(), yesterday.Month(), yesterday.Day()))
		liveURL := "http://api.local/v1/list?prefix=" + url.QueryEscape(fmt.Sprintf("logs/%04d/%02d/%02d/events", today.Year(), today.Month(), today.Day()))
		ok, stub := matchStrictQueryCase(t, nethttp.MethodGet, recURL, liveURL, yesterday, false)
		if !ok || stub == nil {
			t.Fatalf("query path with dated folder segments must still match")
		}
	})

	t.Run("negative_plain_query_path_short_id_refused", func(t *testing.T) {
		recURL := "http://api.local/v1/fetch?path=" + url.QueryEscape("/orders/1")
		liveURL := "http://api.local/v1/fetch?path=" + url.QueryEscape("/orders/2")
		ok, stub := matchStrictQueryCase(t, nethttp.MethodGet, recURL, liveURL, recAt, false)
		if ok || stub != nil {
			t.Fatalf("plain query path /orders/1 vs /orders/2 must stay refused")
		}
	})

	t.Run("negative_plain_query_path_16_plus_chars_with_digits_refused", func(t *testing.T) {
		recURL := "http://api.local/v1/fetch?path=" + url.QueryEscape("/v1/orders/10001")
		liveURL := "http://api.local/v1/fetch?path=" + url.QueryEscape("/v1/orders/10002")
		ok, stub := matchStrictQueryCase(t, nethttp.MethodGet, recURL, liveURL, recAt, false)
		if ok || stub != nil {
			t.Fatalf("plain 16+ char query path /v1/orders/10001 vs /v1/orders/10002 must stay refused")
		}
	})

	t.Run("negative_plain_query_path_unequal_segments_refused", func(t *testing.T) {
		recURL := "http://api.local/v1/fetch?path=" + url.QueryEscape("/v1/items/a")
		liveURL := "http://api.local/v1/fetch?path=" + url.QueryEscape("/v1/items/a/b")
		ok, stub := matchStrictQueryCase(t, nethttp.MethodGet, recURL, liveURL, recAt, false)
		if ok || stub != nil {
			t.Fatalf("plain query path /v1/items/a vs /v1/items/a/b must stay refused")
		}
	})

	t.Run("negative_plain_query_path_slash_on_one_side_refused", func(t *testing.T) {
		recURL := "http://api.local/v1/fetch?path=orders"
		liveURL := "http://api.local/v1/fetch?path=" + url.QueryEscape("orders/1")
		ok, stub := matchStrictQueryCase(t, nethttp.MethodGet, recURL, liveURL, recAt, false)
		if ok || stub != nil {
			t.Fatalf("plain query path orders vs orders/1 must stay refused")
		}
	})

	t.Run("negative_base64_json_with_slashes_changed_claim_refused", func(t *testing.T) {
		recTok := base64.StdEncoding.EncodeToString([]byte(`{"role":"admin","q":"???"}`))
		liveTok := base64.StdEncoding.EncodeToString([]byte(`{"role":"viewer","q":"???"}`))
		if !strings.Contains(recTok, "/") || !strings.Contains(liveTok, "/") {
			t.Fatalf("expected both Base64-JSON vectors to contain '/': rec=%q live=%q", recTok, liveTok)
		}
		recURL := "http://api.local/v1/hook?tok=" + url.QueryEscape(recTok)
		liveURL := "http://api.local/v1/hook?tok=" + url.QueryEscape(liveTok)
		ok, stub := matchStrictQueryCase(t, nethttp.MethodGet, recURL, liveURL, recAt, false)
		if ok || stub != nil {
			t.Fatalf("Base64-JSON with changed claim and '/' must stay refused")
		}
	})

	t.Run("negative_base64_readable_ascii_with_slashes_refused", func(t *testing.T) {
		recTok := base64.StdEncoding.EncodeToString([]byte("role:admin?x=1&y=???"))
		liveTok := base64.StdEncoding.EncodeToString([]byte("role:viewer?x=1&y=???"))
		if !strings.Contains(recTok, "/") || !strings.Contains(liveTok, "/") {
			t.Fatalf("expected both Base64-ASCII vectors to contain '/': rec=%q live=%q", recTok, liveTok)
		}
		recURL := "http://api.local/v1/hook?tok=" + url.QueryEscape(recTok)
		liveURL := "http://api.local/v1/hook?tok=" + url.QueryEscape(liveTok)
		ok, stub := matchStrictQueryCase(t, nethttp.MethodGet, recURL, liveURL, recAt, false)
		if ok || stub != nil {
			t.Fatalf("Base64 readable ASCII text with '/' must stay refused; rec=%q live=%q", recTok, liveTok)
		}
	})

	t.Run("negative_denied_digest_param_with_base64_slashes_refused", func(t *testing.T) {
		recSig := makeHMACSHA256SigWithSlashes(t, "dig-rec", 1)
		liveSig := makeHMACSHA256SigWithSlashes(t, "dig-live", 2)
		recURL := "http://api.local/v1/object?digest=" + url.QueryEscape(recSig)
		liveURL := "http://api.local/v1/object?digest=" + url.QueryEscape(liveSig)
		ok, stub := matchStrictQueryCase(t, nethttp.MethodGet, recURL, liveURL, recAt, false)
		if ok || stub != nil {
			t.Fatalf("denied digest query param carrying changing Base64 must stay refused")
		}
	})

	t.Run("negative_denied_digest_equal_slash_long_segments_and_zero_slash_refused", func(t *testing.T) {
		// Equal slash count with >=16-char segments on both sides must be
		// judged whole and refused, never split into two long chunks.
		eqRec := "Y5Zz5JAto8KOPJvPln1/T3HNYMJbX8Ja9R5v9Kvl2jg="
		eqLive := "odLrA7gyDbN1Rf8jy7k/R0qqtMSULmiRdYQO7bFm3N0="
		recURL := "http://api.local/v1/object?digest=" + url.QueryEscape(eqRec)
		liveURL := "http://api.local/v1/object?digest=" + url.QueryEscape(eqLive)
		ok, stub := matchStrictQueryCase(t, nethttp.MethodGet, recURL, liveURL, recAt, false)
		if ok || stub != nil {
			t.Fatalf("denied digest param with equal-slash >=16-char Base64 halves must stay refused")
		}
		// Zero-slash 64-hex SHA256 under ?sha256= must also stay refused.
		recHex := "http://api.local/v1/object?sha256=e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
		liveHex := "http://api.local/v1/object?sha256=2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"
		ok, stub = matchStrictQueryCase(t, nethttp.MethodGet, recHex, liveHex, recAt, false)
		if ok || stub != nil {
			t.Fatalf("denied sha256 param with changing 64-hex digest must stay refused")
		}
	})

	t.Run("negative_shared_prefix_base64_equal_slashes_refused", func(t *testing.T) {
		recShared := "AAAAAAAAAAAA1234567/T3HNYMJbX8Ja9R5v9Kvl2jg="
		liveShared := "AAAAAAAAAAAA9876543/R0qqtMSULmiRdYQO7bFm3N0="
		recURL := "http://api.local/v1/hook?s=" + url.QueryEscape(recShared)
		liveURL := "http://api.local/v1/hook?s=" + url.QueryEscape(liveShared)
		ok, stub := matchStrictQueryCase(t, nethttp.MethodPost, recURL, liveURL, recAt, false)
		if ok || stub != nil {
			t.Fatalf("shared-prefix Base64 with equal slashes must be judged whole and refused")
		}
		// Zero-slash, zero-plus padded Base64 with shared prefix must also
		// fail closed rather than falling through to opaque token fallback.
		recNoSlash := "AAAAAAAAAAAA12345678T3HNYMJbX8Ja9R5v9Kvl2jg="
		liveNoSlash := "AAAAAAAAAAAA98765432R0qqtMSULmiRdYQO7bFm3N0="
		recURL2 := "http://api.local/v1/hook?s=" + url.QueryEscape(recNoSlash)
		liveURL2 := "http://api.local/v1/hook?s=" + url.QueryEscape(liveNoSlash)
		ok, stub = matchStrictQueryCase(t, nethttp.MethodPost, recURL2, liveURL2, recAt, false)
		if ok || stub != nil {
			t.Fatalf("shared-prefix 0-slash padded Base64 must fail closed and stay refused")
		}
	})

	t.Run("tenant_slash_path_with_random_suffix_never_crosses_and_serves_own", func(t *testing.T) {
		// Cross-tenant: only alice recorded, bobby asks -> MUST REFUSE.
		aliceRec := "http://api.local/v1/get?path=" + url.QueryEscape("users/alice/K9mN2pQ7rS4tU8vW1xY3")
		bobbyLive := "http://api.local/v1/get?path=" + url.QueryEscape("users/bobby/A3bC6dE9fG2hJ5kM8nP1")
		if ok, stub := matchStrictQueryCase(t, nethttp.MethodGet, aliceRec, bobbyLive, recAt, false); ok || stub != nil {
			t.Fatalf("cross-tenant path users/alice/<rand> must refuse users/bobby/<rand>")
		}
		// Cross-tenant admin vs guest and billing vs shipping -> MUST REFUSE.
		for _, pair := range [][2]string{
			{"/v1/admin/K9mN2pQ7rS4tU8vW1xY3AB", "/v1/guest/A3bC6dE9fG2hJ5kM8nP1CD"},
			{"billing/invoices/K9mN2pQ7rS4tU8vW1xY", "shipping/receipts/A3bC6dE9fG2hJ5kM8n"},
			{"users/alice/Y5Zz5JAto8/KOPJvPln+jg=", "users/bobby/odLrA7gyDb/miRdYQ/N0="},
		} {
			rU := "http://api.local/v1/get?path=" + url.QueryEscape(pair[0])
			lU := "http://api.local/v1/get?path=" + url.QueryEscape(pair[1])
			if ok, stub := matchStrictQueryCase(t, nethttp.MethodGet, rU, lU, recAt, false); ok || stub != nil {
				t.Fatalf("cross-tenant slash path %q vs %q must stay refused", pair[0], pair[1])
			}
		}
		// Same-tenant: only bobby recorded, bobby asks with new random suffix -> MUST MATCH.
		bobbyRec := "http://api.local/v1/get?path=" + url.QueryEscape("users/bobby/M7nP4qR9sT2uV6wX1yZ3")
		if ok, stub := matchStrictQueryCase(t, nethttp.MethodGet, bobbyRec, bobbyLive, recAt, false); !ok || stub == nil {
			t.Fatalf("same-tenant path users/bobby/<rand1> must match users/bobby/<rand2>")
		}
		// Both alice and bobby in one test, asked in reverse order (bobby first, then alice):
		// each must get their own recording, never the other's.
		mAlice := makeHTTPUnitMock("mock-alice", nethttp.MethodGet, aliceRec,
			map[string]string{"Host": "api.local"}, "", models.LifetimePerTest, recAt)
		mBobby := makeHTTPUnitMock("mock-bobby", nethttp.MethodGet, bobbyRec,
			map[string]string{"Host": "api.local"}, "", models.LifetimePerTest, recAt.Add(time.Second))
		db := &mockReplayQueryTestDb{
			outsideConsumeMockDb: &outsideConsumeMockDb{
				mockMemDb: &mockMemDb{updateUnFilteredReturn: true, deleteFilteredReturn: true},
				perTest:   []*models.Mock{mAlice, mBobby},
				testName:  "test-alice-bobby-both",
			},
		}
		h := &HTTP{Logger: zap.NewNop()}
		uBobby, _ := url.Parse(bobbyLive)
		okB, stubB, _, err := h.match(context.Background(), &req{method: nethttp.MethodGet, url: uBobby, header: nethttp.Header{"Host": {"api.local"}}}, db, nil, nil, nil, false, false, false, true, false)
		if err != nil || !okB || stubB == nil || stubB.Name != "mock-bobby" {
			t.Fatalf("bobby asked first must get mock-bobby; got ok=%v stub=%v err=%v", okB, stubB, err)
		}
		uAlice, _ := url.Parse("http://api.local/v1/get?path=" + url.QueryEscape("users/alice/Z9yX6wV3uT0sR7qP4nM1"))
		okA, stubA, _, err := h.match(context.Background(), &req{method: nethttp.MethodGet, url: uAlice, header: nethttp.Header{"Host": {"api.local"}}}, db, nil, nil, nil, false, false, false, true, false)
		if err != nil || !okA || stubA == nil || stubA.Name != "mock-alice" {
			t.Fatalf("alice asked second must get mock-alice; got ok=%v stub=%v err=%v", okA, stubA, err)
		}

		// Same cross-tenant path under an opaque-token query param (?token= and ?sign=):
		// must still refuse Alice -> Bob and serve own recording for same-tenant ALL-CAPS too.
		for _, qp := range []string{"token", "sign"} {
			rT := "http://api.local/v1/get?" + qp + "=" + url.QueryEscape("users/alice/K9mN2pQ7rS4tU8vW1xY3")
			lT := "http://api.local/v1/get?" + qp + "=" + url.QueryEscape("users/bobby/A3bC6dE9fG2hJ5kM8nP1")
			if ok, stub := matchStrictQueryCase(t, nethttp.MethodGet, rT, lT, recAt, false); ok || stub != nil {
				t.Fatalf("cross-tenant path under ?%s= must stay refused", qp)
			}
		}
		for _, pair := range [][2]string{
			{"v1/K9mN2pQ7rS4tU8vW1xY4", "v2/A3bC6dE9fG2hJ5kM8nP0"},
			{"us/K9mN2pQ7rS4tU8vW1xY4", "eu/A3bC6dE9fG2hJ5kM8nP0"},
			{"u1/K9mN2pQ7rS4tU8vW1xY4", "u2/A3bC6dE9fG2hJ5kM8nP0"},
			{"1001/K9mN2pQ7rS4tU8vW1xY", "1002/A3bC6dE9fG2hJ5kM8nP"},
			{"ALICE/K9mN2pQ7rS4tU8vW1x", "BOBBY/A3bC6dE9fG2hJ5kM8n"},
			{"user1/Y5Zz5JAto8+KOPJvPln+g=", "user2/odLrA7gyDb+miRdYQ+N00="},
			{"TenantA/Y5Zz5JAto8+KOPJvPln+jg==", "TenantB/odLrA7gyDb+miRdYQ+N00g=="},
			{"AliceSmith/Y5Zz5JAto8+KOPJvPlng=", "BobJones/odLrA7gyDb+miRdYQ+N000="},
			{"US+Alice+Bob+Carol+Order120=", "EU+David+Eve+Frank+Quote454="},
			{"US/CA/TX/Order1/Item2/Abc40=", "EU/FR/DE/Quote2/Cart3/Xyz84="},
			{"customer_order_pending1=", "refund_blocked_by_risk2="},
			{"user=alice12345678", "user=bobby98765432"},
			{"ALICE/NHvS+Fy9lJ0XVQC8aACTs=", "bobby/v9VOwgbI+Un9ocGCe5syc="},
			{"ACME/LvavZ+KkAxipf2FGWRs3J8rweY=", "TenantB/pVXnXQKTZKdLf+GLNDLwnwQ="},
			{"1001/zYFCo+q9p8gCI71tN2lZZ8nUC8=", "alice/oHkDy+36LXMVprtFG5YvxSUdA="},
			{"u1/pZ0UKjpc6iTarMle4saS+IcA=", "alice/rRB5ZRbNADCHP2Wjuw+y0="},
			{"US/K9mN2pQ7rS4tU8vW1xY4", "eu/M7nP4qR9sT2uV6wX1yZ4"},
			{"Bob/K9mN2pQ7rS4tU8vW1xY4", "MAX/M7nP4qR9sT2uV6wX1yZ4"},
			{"/alice/APuvIsKuHjtvE+9DQY2M=", "bobby/rXdYqJ0qQ8Nvl+s2IjyxM="},
			{"Y5Zz5JAto8+KOPJvPln+j/users=", "odLrA7gyDb+miRdYQ+N00/items="},
			{"Y5Zz5JAto8+KOPJvPl/billing==", "odLrA7gyDb+miRdYQ+/staging=="},
			{"org10000/nimXczccvv4x5+FD24=", "org20000/w3dgXHS48td+ScDg7E="},
			{"users/alice/pF1Qc+jlKeznCwAvEPA=", "v9VOwgbI+Un9ocGCe5syc123454="},
			{"users/alice/pF1Qc+jlKeznCwAvEPA=", "QTDqKZCE/KYUDZ+9VaQYTswx3P9hG1A="},
		} {
			for _, qp := range []string{"path", "s", "token"} {
				rU := "http://api.local/v1/get?" + qp + "=" + url.QueryEscape(pair[0])
				lU := "http://api.local/v1/get?" + qp + "=" + url.QueryEscape(pair[1])
				if ok, stub := matchStrictQueryCase(t, nethttp.MethodGet, rU, lU, recAt, false); ok || stub != nil {
					t.Fatalf("cross-tenant/word path %q vs %q under ?%s= must stay refused", pair[0], pair[1], qp)
				}
			}
		}
		acmeRec := "http://api.local/v1/get?path=" + url.QueryEscape("ACMECORP/M7nP4qR9sT2uV6wX1yZ3")
		acmeLive := "http://api.local/v1/get?path=" + url.QueryEscape("ACMECORP/A3bC6dE9fG2hJ5kM8nP1")
		if ok, stub := matchStrictQueryCase(t, nethttp.MethodGet, acmeRec, acmeLive, recAt, false); !ok || stub == nil {
			t.Fatalf("same-tenant ALL-CAPS path ACMECORP/<rand1> must match ACMECORP/<rand2>")
		}

		// Own-path with equal readable prefix/suffix and Base64 signature carrying '+' and '/'
		// must match across all 16 own-path shapes (both whole-value and independent signature parts).
		for _, pair := range [][2]string{
			{"bobby/v9VOwgbI+Un9ocGCe5syc=", "bobby/rXdYqJ0qQ8Nvl+s2IjyxM="},
			{"/bobby/XdYqJ0qQ8Nvl+s2IjyxM=", "/bobby/9VOwgbI+Un9ocGCe5syc="},
			{"TenantB/pVXnXQKTZKdLf+GLNDLwnwQ=", "TenantB/LvavZ+KkAxipf2FGWRs3J8o="},
			{"eu/pVXnXQKTZKdLf+GLNDLwnwg==", "eu/LvavZ+KkAxipf2FGWRs3J8g=="},
			{"MAX/pVXnXQKTZKdLf+GLNDLwnwQ=", "MAX/LvavZ+KkAxipf2FGWRs3J8o="},
			{"org20000/w3dgXHS48td+ScDg7E=", "org20000/nimXczccvv4x5+FD24="},
			{"users/alice/pF1Qc+jlKeznCwAvEPA=", "users/alice/rXdYqJ0qQ8Nvl+s2Ijyx"},
			{"odLrA7gyDb+miRdYQ+N00/items=", "rXdYqJ0qQ8Nvl+s2IjyxM/items="},
			{"odLrA7gyDb+miRdYQ+/staging==", "rXdYqJ0qQ8Nvl+s2Ij/staging=="},
			{"bobby/QTDqKZCE/VC8P+9d3/ngzCHDfJI=", "bobby/1YZZ/COBS/8U5n+XWWqfdHAxwss="},
			{"/bobby/42wTholc+2x/QqYjwenXrg==", "/bobby/S5JRbhj+DSH+3D/d8/1GiA=="},
			{"users/alice/QTDqKZCE/VC8P+9d3/ngzCHDfJI=", "users/alice/1YZZ/COBS/8U5n+XWWqfdHAxwss="},
			{"QTDqKZCE/VC8P+9d3/ngzCHDfJI/items=", "1YZZ/COBS/8U5n+XWWqfdHAxwss/items="},
			{"42wTholc+2x/QqYjwenXrg/staging==", "S5JRbhj+DSH+3D/d8/1GiA/staging=="},
		} {
			rU := "http://api.local/v1/get?path=" + url.QueryEscape(pair[0])
			lU := "http://api.local/v1/get?path=" + url.QueryEscape(pair[1])
			if ok, stub := matchStrictQueryCase(t, nethttp.MethodGet, rU, lU, recAt, false); !ok || stub == nil {
				t.Fatalf("own-path equal human edge %q vs %q must match", pair[0], pair[1])
			}
		}
		// Residual extra human segment, prefixed Base64-JSON/Basic creds, IBANs,
		// long alpha+digit tags, and short repeated uppercase tags must stay refused.
		for _, pair := range [][2]string{
			{"users/alice/bob/v9VOwgbI+Un9ocGCe5syc=", "users/alice/rXdYqJ0qQ8Nvl+s2IjyxM="},
			{"users/alice/TenantB/pF1Qc+jlKeznCwAvEPA=", "users/alice/v9VOwgbI+Un9ocGCe5syc123454="},
			{"users/alice/org10000/nimXczccvv4x5+FD24=", "users/alice/v9VOwgbI+Un9ocGCe5syc123454="},
			{"users/alice/1001/zYFCo+q9p8gCI71tN2lZZ8nUC8=", "users/alice/v9VOwgbI+Un9ocGCe5syc123454="},
			{"users/alice/v1/Y5Zz5JAto8+KOPJvPln+jg00=", "users/alice/v9VOwgbI+Un9ocGCe5syc123454="},
			{"users/bobby/eyJ1c2VyIjoiYWxpY2UiLCJyb2xlIjoiYWRtaW4ifQ==", "users/bobby/eyJyb2xlIjoiZ3Vlc3QiLCJ1c2VyIjoiYm9iIn0="},
			{"bob/YWxpY2U6U3VwZXJTZWNyZXQ5OQ==", "bob/YWRtaW46T3RoZXJQYXNzMTIzNA=="},
			{"bobby/eyJyb2xlIjoiYWRtaW4iLCJxIjoiPz8/IiwiayI6IjAxMjM0NTY3ODlhYmNkZSJ9", "bobby/eyJrIjoiOTg3NjU0MzIxMHd4eXoxIiwicSI6Ij8/PyIsInJvbGUiOiJndWVzdCJ9"},
			{"DE89370400440532013000/kL9+mN8pQ7rS6tU4=", "GB29NWBK60161331926819/xY9+zW8vU7tS6rQ4="},
			{"u10000/kL9+mN8pQ7rS6tU5vW4xY3zA2bC1dE0fG1hI=", "u20000/Xy9+zW8vU7tS6rQ5pO4nM3lK2jI1hG0fE2dA="},
			{"id10000/kL9+mN8pQ7rS6tU5vW4xY3zA2bC1dE0fG1h=", "id20000/Xy9+zW8vU7tS6rQ5pO4nM3lK2jI1hG0fE2d="},
			{"AAA/kL9+mN8pQ7rS6tU5vW4xY3zA2bC1dE0fG1hI=", "BBB/Xy9+zW8vU7tS6rQ5pO4nM3lK2jI1hG0fE2dA="},
		} {
			for _, qp := range []string{"path", "payload", "ref"} {
				extraRec := "http://api.local/v1/get?" + qp + "=" + url.QueryEscape(pair[0])
				extraLive := "http://api.local/v1/get?" + qp + "=" + url.QueryEscape(pair[1])
				if ok, stub := matchStrictQueryCase(t, nethttp.MethodGet, extraRec, extraLive, recAt, false); ok || stub != nil {
					t.Fatalf("guarded path %q vs %q under ?%s= must stay refused", pair[0], pair[1], qp)
				}
			}
		}
	})

	t.Run("multi_delimiter_hmac_sha1_and_16B_mac_under_arbitrary_param_match", func(t *testing.T) {
		for _, pair := range [][2]string{
			{"QTDqKZCE/VC8P+9d3/ngzCHDfJI=", "1YZZ/COBS/8U5n+XWWqfdHAxwss="},
			{"42wTholc+2x/QqYjwenXrg==", "S5JRbhj+DSH+3D/d8/1GiA=="},
		} {
			rU := "http://api.local/v1/hook?ts=" + recTS + "&s=" + url.QueryEscape(pair[0])
			lU := "http://api.local/v1/hook?ts=" + liveTS + "&s=" + url.QueryEscape(pair[1])
			if ok, stub := matchStrictQueryCase(t, nethttp.MethodPost, rU, lU, recAt, false); !ok || stub == nil {
				t.Fatalf("multi-delimiter Base64 signature %q vs %q under ?s= must match", pair[0], pair[1])
			}
		}
	})

	t.Run("negative_plain_paths_and_word_expressions_with_plus_or_equals_refused", func(t *testing.T) {
		cases := [][2]string{
			{"/v1/TenantA/orders12", "/v2/TenantB/orders34"},
			{"v1/TenantA/item12345", "v2/TenantB/item67890"},
			{"alice+sales/orders/a", "bob+billing/orders/b"},
			{"v1/users/alice/profile==", "v2/users/bobbb/setting=="},
			{"customer+order+pending", "refund+blocked+by+risk"},
			{"customer_order_pending==", "refund_blocked_by_risk=="},
			{"alice+Bob+Carol/item", "david+Eve+Frank/cart"},
			{"UserA+UserB/orders/1", "TeamX+TeamY/quotes/2"},
			{"order+Alice+Bob+1234", "quote+Carol+Dan+5678"},
		}
		for _, c := range cases {
			recURL := "http://api.local/v1/fetch?path=" + url.QueryEscape(c[0])
			liveURL := "http://api.local/v1/fetch?path=" + url.QueryEscape(c[1])
			ok, stub := matchStrictQueryCase(t, nethttp.MethodGet, recURL, liveURL, recAt, false)
			if ok || stub != nil {
				t.Fatalf("plain path/word query %q vs %q must stay refused", c[0], c[1])
			}
		}
	})

	t.Run("negative_mock_replay_refuses_changing_signature", func(t *testing.T) {
		recSig := makeHMACSHA256SigWithSlashes(t, "mr-rec", 1)
		liveSig := makeHMACSHA256SigWithSlashes(t, "mr-live", 2)
		recURL := "http://api.local/robot/send?sign=" + url.QueryEscape(recSig)
		liveURL := "http://api.local/robot/send?sign=" + url.QueryEscape(liveSig)
		ok, stub := matchStrictQueryCase(t, nethttp.MethodPost, recURL, liveURL, recAt, true)
		if ok || stub != nil {
			t.Fatalf("mock replay mode must still refuse changing query signature")
		}
	})

	t.Run("url_fragment_base64_signature_with_slashes_matches_and_plain_path_refuses", func(t *testing.T) {
		recSig := makeHMACSHA256SigWithSlashes(t, "frag-rec", 1)
		liveSig := makeHMACSHA256SigWithSlashes(t, "frag-live", 2)
		recURL := "http://api.local/v1/cb?target=" + url.QueryEscape("https://cb.local/done#"+recSig)
		liveURL := "http://api.local/v1/cb?target=" + url.QueryEscape("https://cb.local/done#"+liveSig)
		ok, stub := matchStrictQueryCase(t, nethttp.MethodGet, recURL, liveURL, recAt, false)
		if !ok || stub == nil {
			t.Fatalf("embedded URL fragment carrying Base64 signature with unequal slashes must match")
		}

		recPlain := "http://api.local/v1/cb?target=" + url.QueryEscape("https://cb.local/done#/orders/1")
		livePlain := "http://api.local/v1/cb?target=" + url.QueryEscape("https://cb.local/done#/orders/2")
		ok, stub = matchStrictQueryCase(t, nethttp.MethodGet, recPlain, livePlain, recAt, false)
		if ok || stub != nil {
			t.Fatalf("embedded URL fragment carrying plain path #/orders/1 vs #/orders/2 must stay refused")
		}
	})
}
