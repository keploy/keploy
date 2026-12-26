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
