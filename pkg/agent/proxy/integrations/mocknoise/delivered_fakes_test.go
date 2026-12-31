package mocknoise

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/protocolbuffers/protoscope"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"google.golang.org/protobuf/encoding/protowire"
)

func testSHA256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestDeliveredFakes_PlainLowerSHA256URLAndIsolation(t *testing.T) {
	df := NewDeliveredFakes()
	if df.HasAny() || df.Version() != 0 {
		t.Fatalf("empty DeliveredFakes reported HasAny=%v Version=%d", df.HasAny(), df.Version())
	}

	// Bare keployPII stamp without masked fields must NOT populate DeliveredFakes.
	bare := &models.Mock{
		Name: "bare-stamp",
		Spec: models.MockSpec{
			Metadata: map[string]string{models.PIIMetadataKey: "v1:deadbeef"},
		},
	}
	if df.AddFromMock(bare) {
		t.Fatalf("bare stamp mock should not be added to DeliveredFakes")
	}
	if df.HasAny() {
		t.Fatalf("bare stamp must leave HasAny=false")
	}

	fakeEmail := "Fake.Alice@Example.com"
	ans := &models.Mock{
		Name: "masked-ans",
		Spec: models.MockSpec{
			Metadata: map[string]string{
				models.PIIMetadataKey:       "v1:deadbeef",
				models.PIIFieldsMetadataKey: "response.body.email",
			},
			HTTPReq: &models.HTTPReq{
				Header: map[string]string{"Authorization": "Bearer secret-req-token-12345"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       `{"email":"Fake.Alice@Example.com","code":"US"}`,
			},
		},
		// Includes both response fake, short 2-char token, and request-only bearer token.
		Noise: []string{
			`^Fake\.Alice@Example\.com$`,
			`^US$`,
			`^Bearer secret-req-token-12345$`,
		},
	}
	if !df.AddFromMock(ans) {
		t.Fatalf("expected AddFromMock to return true for masked answer")
	}
	if !df.HasAny() || df.Version() != 1 {
		t.Fatalf("expected HasAny=true and Version=1 after AddFromMock, got %v / %d", df.HasAny(), df.Version())
	}

	// Adding a 2nd masked answer bumps Version() so miss caches invalidate.
	ans2 := &models.Mock{
		Name: "masked-ans-2",
		Spec: models.MockSpec{
			Metadata: map[string]string{
				models.PIIMetadataKey:       "v1:deadbeef",
				models.PIIFieldsMetadataKey: "response.body.email",
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       `{"email":"Fake.Bob@Example.com"}`,
			},
		},
		Noise: []string{`^Fake\.Bob@Example\.com$`},
	}
	if !df.AddFromMock(ans2) || df.Version() != 2 {
		t.Fatalf("expected 2nd AddFromMock to bump Version to 2, got %d", df.Version())
	}

	wantMatches := []string{
		fakeEmail,
		strings.ToLower(fakeEmail),
		testSHA256Hex(fakeEmail),
		testSHA256Hex(strings.ToLower(fakeEmail)),
		strings.ToUpper(testSHA256Hex(fakeEmail)),
		url.QueryEscape(fakeEmail),
		"/v1/users/" + url.PathEscape(fakeEmail),
		"/v1/avatar/" + testSHA256Hex(fakeEmail),
		"mailto:" + fakeEmail,
		"Fake.Bob@Example.com",
	}
	for _, live := range wantMatches {
		if !df.ContainsLiveFake(live) {
			t.Errorf("ContainsLiveFake(%q) = false, want true", live)
		}
	}

	wantMisses := []string{
		"",
		"US",                            // < minDeliveredFakeExactLen (4): never excuses unrelated fields
		"Bearer secret-req-token-12345", // request-only Authorization token: never delivered in answer
		"other.user@example.com",
		"cust-1002",
		testSHA256Hex("other.user@example.com"),
		"Fake",
	}
	for _, live := range wantMisses {
		if df.ContainsLiveFake(live) {
			t.Errorf("ContainsLiveFake(%q) = true, want false", live)
		}
	}
}

func TestDeliveredFakes_LegacyAndRecordedFakeMatchDiff(t *testing.T) {
	df := NewDeliveredFakes()
	legacy := &models.Mock{
		Name: "legacy-masked",
		Spec: models.MockSpec{
			Metadata: map[string]string{
				models.PIIMetadataKey:       "v1:1111",
				models.PIIFieldsMetadataKey: "body.email",
			},
		},
	}
	if !df.AddFromMock(legacy) {
		t.Fatalf("expected legacy masked mock to return true")
	}
	if !df.HasAny() || !df.HasLegacy() {
		t.Fatalf("expected HasAny=true and HasLegacy=true")
	}

	recMock := &models.Mock{
		Name:  "rec-with-fake",
		Noise: []string{`^Recorded\.Fake@Example\.com$`},
	}
	if !df.MatchDiff("Recorded.Fake@Example.com", "unrelated-live-value", recMock) {
		t.Fatalf("MatchDiff should accept when recorded value is a fake in recMock.Noise")
	}
	if df.MatchDiff("cust-1001", "cust-1002", recMock) {
		t.Fatalf("MatchDiff must reject clear-text ID mismatch not in DeliveredFakes or recMock.Noise")
	}
}

func TestDeliveredFakes_TwoFakesRefusedAndSurroundingContextPreserved(t *testing.T) {
	df := NewDeliveredFakes()
	df.AddLiteral("Fake.Alice@Example.com")
	df.AddLiteral("Fake.Bob@Example.com")
	df.AddLiteral("US") // < minDeliveredFakeExactLen (4): ignored for both exact and hashes

	// Short literal (<4) must not enter exact or sha256Hex.
	if df.ContainsLiveFake("US") || df.ContainsLiveFake(testSHA256Hex("US")) {
		t.Fatalf("short <4 literal must not populate exact or sha256Hex")
	}

	// Two distinct delivered fakes (fakeA vs fakeB) represent two different
	// masked customers and must NEVER match each other.
	if df.MatchLiveDiff("Fake.Alice@Example.com", "Fake.Bob@Example.com") {
		t.Fatalf("MatchLiveDiff must refuse fakeA vs fakeB")
	}
	if df.MatchDiff("Fake.Alice@Example.com", "Fake.Bob@Example.com", &models.Mock{
		Name:  "rec-fake-a",
		Noise: []string{`^Fake\.Alice@Example\.com$`},
	}) {
		t.Fatalf("MatchDiff must refuse fakeA vs fakeB even when recMock.Noise holds fakeA")
	}

	// Exact fake against real recorded value is accepted.
	if !df.MatchLiveDiff("real.alice@corp.com", "Fake.Alice@Example.com") {
		t.Fatalf("MatchLiveDiff should accept real vs exact delivered fake")
	}

	// Embedded fake preserving exact surrounding prefix/suffix and non-alnum
	// boundaries is accepted.
	if !df.MatchLiveDiff("session:real.alice@corp.com:cart", "session:Fake.Alice@Example.com:cart") {
		t.Fatalf("MatchLiveDiff should accept embedded fake with identical surrounding context")
	}

	// Embedded fake with changed surrounding text (e.g. JSON with changed amount
	// or different suffix) MUST be refused.
	if df.MatchLiveDiff(`{"email":"real.alice@corp.com","amount":100}`, `{"email":"Fake.Alice@Example.com","amount":999}`) {
		t.Fatalf("MatchLiveDiff must refuse embedded fake when surrounding JSON amount differs")
	}
	if df.MatchLiveDiff("session:real.alice@corp.com:billing", "session:Fake.Alice@Example.com:cart") {
		t.Fatalf("MatchLiveDiff must refuse embedded fake when suffix differs")
	}

	// Embedded fake touching an ASCII letter or digit MUST be refused.
	if df.MatchLiveDiff("session:real.alice@corp.comX:cart", "session:Fake.Alice@Example.comX:cart") {
		t.Fatalf("MatchLiveDiff must refuse embedded fake touching an alphanumeric character")
	}

	// Recorded-fake path (recMock.Noise) MUST enforce word boundaries AND
	// matching surrounding context via MatchDiff (never ignoring liveVal).
	recMock := &models.Mock{
		Name:  "rec-embedded-fake",
		Noise: []string{`^fake@x\.com$`},
	}
	if !df.MatchDiff("session:fake@x.com:cart", "session:real@x.com:cart", recMock) {
		t.Fatalf("MatchDiff should accept recorded embedded fake when surrounding context matches")
	}
	if df.MatchDiff("session:fake@x.com:admin", "session:real@x.com:cart", recMock) {
		t.Fatalf("MatchDiff must refuse recorded embedded fake when suffix differs")
	}
	if df.MatchDiff("user=fake@x.com&amount=100", "user=bob@x.com&amount=999", recMock) {
		t.Fatalf("MatchDiff must refuse recorded embedded fake when surrounding amount differs")
	}
	if df.MatchDiff("Xfake@x.comY", "Xreal@x.comY", recMock) {
		t.Fatalf("MatchDiff must refuse recorded embedded fake touching word runes")
	}
	if MockMatchesRecordedFake(recMock, "Xfake@x.comY") {
		t.Fatalf("MockMatchesRecordedFake must refuse embedded literal touching word runes")
	}
}

func TestDeliveredFakes_ThousandEmailsSinglePassAndCached(t *testing.T) {
	const count = 1000
	var body strings.Builder
	body.WriteString(`{"users":[`)
	noise := make([]string, 0, count)
	for i := 0; i < count; i++ {
		if i > 0 {
			body.WriteByte(',')
		}
		email := fmt.Sprintf("fake.user%04d@example.com", i)
		fmt.Fprintf(&body, `{"id":%d,"email":%q}`, i, email)
		noise = append(noise, `^`+strings.ReplaceAll(email, `.`, `\.`)+`$`)
	}
	body.WriteString(`]}`)

	masked := &models.Mock{
		Name:  "masked-1000-emails",
		Kind:  models.HTTP,
		Noise: noise,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				models.PIIMetadataKey:       "v1:feedface",
				models.PIIFieldsMetadataKey: "response.body.users.email",
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       body.String(),
			},
		},
	}

	t0 := time.Now()
	entry, ok := ExtractAnswerFakeLiterals(masked)
	coldDur := time.Since(t0)
	if !ok || len(entry.Literals) != maxDeliveredFakesCount {
		t.Fatalf("ExtractAnswerFakeLiterals(1000 emails) = (%d, %v), want (%d, true)", len(entry.Literals), ok, maxDeliveredFakesCount)
	}

	// Repeated restaging of the same mock hits the fingerprint cache in O(1).
	t1 := time.Now()
	for i := 0; i < 100; i++ {
		e2, ok2 := ExtractAnswerFakeLiterals(masked)
		if !ok2 || len(e2.Literals) != maxDeliveredFakesCount {
			t.Fatalf("cached extraction %d failed", i)
		}
	}
	cachedPerCall := time.Since(t1) / 100
	// Measure an equivalent unmasked body scan baseline (single pass over body)
	// and verify cached extraction overhead stays well under the 1.10x bar.
	tBase := time.Now()
	for i := 0; i < 100; i++ {
		_ = buildResponseTokenSet([]string{masked.Spec.HTTPResp.Body})
	}
	basePerCall := time.Since(tBase) / 100
	ratio := float64(cachedPerCall) / float64(max(basePerCall, time.Nanosecond))
	t.Logf("1000-email answer extraction: cold=%v cached=%v/call baseline_scan=%v/call cached_vs_baseline_ratio=%.4fx (bar<=1.10x)",
		coldDur, cachedPerCall, basePerCall, ratio)
	if coldDur > 500*time.Millisecond {
		t.Fatalf("cold 1000-email extraction too slow: %v", coldDur)
	}
	if cachedPerCall > 2*time.Millisecond {
		t.Fatalf("cached 1000-email extraction too slow: %v/call", cachedPerCall)
	}
	if ratio > 1.10 {
		t.Fatalf("cached 1000-email extraction ratio %.4fx exceeds 1.10x bar", ratio)
	}

	// Unnamed mocks (Name == "") must bypass the fingerprint cache so two
	// unnamed test mocks with identical metadata, length, and 64-byte prefix
	// never collide.
	pad := strings.Repeat("0123456789", 7)
	u1 := &models.Mock{
		Kind:  models.HTTP,
		Noise: []string{`^Alpha\.One@Example\.com$`},
		Spec: models.MockSpec{
			Metadata: map[string]string{
				models.PIIMetadataKey:       "v1:aabbccdd",
				models.PIIFieldsMetadataKey: "body.email",
			},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"pad":"` + pad + `","email":"Alpha.One@Example.com"}`},
		},
	}
	u2 := &models.Mock{
		Kind:  models.HTTP,
		Noise: []string{`^Alpha\.One@Example\.com$`},
		Spec: models.MockSpec{
			Metadata: map[string]string{
				models.PIIMetadataKey:       "v1:aabbccdd",
				models.PIIFieldsMetadataKey: "body.email",
			},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"pad":"` + pad + `","email":"Other.Two@Example.com"}`},
		},
	}
	if _, ok1 := ExtractAnswerFakeLiterals(u1); !ok1 {
		t.Fatalf("unnamed mock u1 with matching answer fake must return ok=true")
	}
	if _, ok2 := ExtractAnswerFakeLiterals(u2); ok2 {
		t.Fatalf("unnamed mock u2 without matching answer fake must return ok=false (no cache collision)")
	}
}

func TestDeliveredFakes_GenericResponsesBase64BinaryAndTDSUTF16LE(t *testing.T) {
	encodeUTF16LE := func(s string) []byte {
		u := utf16.Encode([]rune(s))
		b := make([]byte, len(u)*2)
		for i, c := range u {
			binary.LittleEndian.PutUint16(b[i*2:], c)
		}
		return b
	}

	t.Run("redis_binary_base64_masked_answer", func(t *testing.T) {
		raw := []byte("$23\r\nFake.Redis@Example.com!\r\n")
		m := &models.Mock{
			Name:  "redis-b64-resp",
			Kind:  models.GENERIC,
			Noise: []string{`^Fake\.Redis@Example\.com!$`},
			Spec: models.MockSpec{
				Metadata: map[string]string{
					models.PIIMetadataKey:       "v1:a1b2c3d1",
					models.PIIFieldsMetadataKey: "email",
				},
				GenericResponses: []models.Payload{{
					Origin: models.FromServer,
					Message: []models.OutputBinary{{
						Type: "base64",
						Data: base64.StdEncoding.EncodeToString(raw),
					}},
				}},
			},
		}
		entry, ok := ExtractAnswerFakeLiterals(m)
		if !ok || len(entry.Literals) != 1 || entry.Literals[0] != "Fake.Redis@Example.com!" {
			t.Fatalf("ExtractAnswerFakeLiterals(Redis base64 GenericResponses) = (%+v, %v), want [Fake.Redis@Example.com!], true", entry, ok)
		}
	})

	t.Run("kafka_binary_base64_masked_answer", func(t *testing.T) {
		raw := append([]byte{0x00, 0x00, 0x00, 0x24, 0x00, 0x01, 0x00, 0x00}, []byte(`{"email":"Fake.Kafka@Example.com"}`)...)
		m := &models.Mock{
			Name:  "kafka-b64-resp",
			Kind:  models.GENERIC,
			Noise: []string{`^Fake\.Kafka@Example\.com$`},
			Spec: models.MockSpec{
				Metadata: map[string]string{
					models.PIIMetadataKey:       "v1:a1b2c3d2",
					models.PIIFieldsMetadataKey: "email",
				},
				GenericResponses: []models.Payload{{
					Origin: models.FromServer,
					Message: []models.OutputBinary{{
						Type: "base64",
						Data: base64.StdEncoding.EncodeToString(raw),
					}},
				}},
			},
		}
		entry, ok := ExtractAnswerFakeLiterals(m)
		if !ok || len(entry.Literals) != 1 || entry.Literals[0] != "Fake.Kafka@Example.com" {
			t.Fatalf("ExtractAnswerFakeLiterals(Kafka base64 GenericResponses) = (%+v, %v), want [Fake.Kafka@Example.com], true", entry, ok)
		}
	})

	t.Run("zookeeper_binary_type_masked_answer", func(t *testing.T) {
		raw := append([]byte{0x00, 0x00, 0x00, 0x1b, 0x04, 0x01}, []byte("+1-555-019-8841")...)
		m := &models.Mock{
			Name:  "zk-bin-resp",
			Kind:  models.GENERIC,
			Noise: []string{`^\+1-555-019-8841$`},
			Spec: models.MockSpec{
				Metadata: map[string]string{
					models.PIIMetadataKey:       "v1:a1b2c3d3",
					models.PIIFieldsMetadataKey: "phone",
				},
				GenericResponses: []models.Payload{{
					Origin: models.FromServer,
					Message: []models.OutputBinary{{
						Type: "binary",
						Data: base64.StdEncoding.EncodeToString(raw),
					}},
				}},
			},
		}
		entry, ok := ExtractAnswerFakeLiterals(m)
		if !ok || len(entry.Literals) != 1 || entry.Literals[0] != "+1-555-019-8841" {
			t.Fatalf("ExtractAnswerFakeLiterals(ZooKeeper binary GenericResponses) = (%+v, %v), want [+1-555-019-8841], true", entry, ok)
		}
	})

	t.Run("tds_utf16le_even_and_odd_offset_masked_answer", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			prefix []byte
		}{
			{"even_offset", []byte{0x04, 0x01, 0x00, 0x30, 0x00, 0x00, 0x01, 0x00}},
			{"odd_offset", []byte{0x04, 0x01, 0x00, 0x31, 0x00, 0x00, 0x01, 0x00, 0xd1}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				raw := append(append([]byte(nil), tc.prefix...), encodeUTF16LE("Fake.TDS@Example.com")...)
				m := &models.Mock{
					Name:  "generic-tds-" + tc.name,
					Kind:  models.GENERIC,
					Noise: []string{`^Fake\.TDS@Example\.com$`},
					Spec: models.MockSpec{
						Metadata: map[string]string{
							models.PIIMetadataKey:       "v1:a1b2c3d4",
							models.PIIFieldsMetadataKey: "email",
						},
						GenericResponses: []models.Payload{{
							Origin: models.FromServer,
							Message: []models.OutputBinary{{
								Type: "base64",
								Data: base64.StdEncoding.EncodeToString(raw),
							}},
						}},
					},
				}
				entry, ok := ExtractAnswerFakeLiterals(m)
				if !ok || len(entry.Literals) != 1 || entry.Literals[0] != "Fake.TDS@Example.com" {
					t.Fatalf("ExtractAnswerFakeLiterals(TDS %s) = (%+v, %v), want [Fake.TDS@Example.com], true", tc.name, entry, ok)
				}
			})
		}
	})

	t.Run("plain_text_looking_like_base64_stays_text", func(t *testing.T) {
		// Plain UTF-8 text that happens to be valid base64 of Fake.Text@Example.com
		// must NOT be base64-decoded; it stays literal text.
		looksLikeB64 := base64.StdEncoding.EncodeToString([]byte("Fake.Text@Example.com"))
		m := &models.Mock{
			Name:  "generic-plain-looks-like-b64",
			Kind:  models.GENERIC,
			Noise: []string{`^Fake\.Text@Example\.com$`},
			Spec: models.MockSpec{
				Metadata: map[string]string{
					models.PIIMetadataKey:       "v1:a1b2c3d5",
					models.PIIFieldsMetadataKey: "email",
				},
				GenericResponses: []models.Payload{{
					Origin: models.FromServer,
					Message: []models.OutputBinary{{
						Type: "utf-8",
						Data: looksLikeB64,
					}},
				}},
			},
		}
		if entry, ok := ExtractAnswerFakeLiterals(m); ok {
			t.Fatalf("plain utf-8 text looking like base64 must stay text and not decode, got (%+v, true)", entry)
		}
	})

	t.Run("broken_base64_treated_as_unknown_not_equal", func(t *testing.T) {
		// Corrupt base64 payload (even if raw string happens to embed a noise
		// literal) must NOT match raw text and must return unknown (ok=false).
		m := &models.Mock{
			Name:  "generic-broken-b64",
			Kind:  models.GENERIC,
			Noise: []string{`^Fake\.Broken@Example\.com$`},
			Spec: models.MockSpec{
				Metadata: map[string]string{
					models.PIIMetadataKey:       "v1:a1b2c3d6",
					models.PIIFieldsMetadataKey: "response.body.email",
				},
				GenericResponses: []models.Payload{{
					Origin: models.FromServer,
					Message: []models.OutputBinary{{
						Type: "base64",
						Data: "!!!not-valid-base64-Fake.Broken@Example.com===",
					}},
				}},
			},
		}
		if entry, ok := ExtractAnswerFakeLiterals(m); ok {
			t.Fatalf("broken base64 GenericResponses must be treated as unknown (ok=false), got (%+v, true)", entry)
		}
	})

	t.Run("base64_request_only_fake_stays_false", func(t *testing.T) {
		raw := []byte("plain_ok_status")
		m := &models.Mock{
			Name:  "generic-b64-req-only",
			Kind:  models.GENERIC,
			Noise: []string{`^Request\.Only@Example\.com$`},
			Spec: models.MockSpec{
				Metadata: map[string]string{
					models.PIIMetadataKey:       "v1:a1b2c3d7",
					models.PIIFieldsMetadataKey: "email",
				},
				GenericResponses: []models.Payload{{
					Origin: models.FromServer,
					Message: []models.OutputBinary{{
						Type: "base64",
						Data: base64.StdEncoding.EncodeToString(raw),
					}},
				}},
			},
		}
		if entry, ok := ExtractAnswerFakeLiterals(m); ok {
			t.Fatalf("request-only fake absent from decoded base64 GenericResponses must return ok=false, got (%+v, true)", entry)
		}
	})
}

func TestDeliveredFakes_IsDerivedFromLiveFake(t *testing.T) {
	var nilDF *DeliveredFakes
	if nilDF.IsDerivedFromLiveFake("8841") {
		t.Fatal("nil receiver must return false")
	}
	emptyDF := NewDeliveredFakes()
	if emptyDF.IsDerivedFromLiveFake("8841") {
		t.Fatal("empty DeliveredFakes must return false")
	}

	df := NewDeliveredFakes()
	df.AddLiteral("+1-555-019-8841")
	df.AddLiteral("+14155559922")
	df.AddLiteral("Fake.Alice@Example.com")
	df.AddLiteral("cust-1001@example.com")
	df.AddLiteral("Jane Doe")

	// SHA-256 of "fake.alice@example.com"
	h := sha256.Sum256([]byte("fake.alice@example.com"))
	hexHash := hex.EncodeToString(h[:])

	cases := []struct {
		name string
		val  string
		want bool
	}{
		{name: "formatted_phone_last4", val: "8841", want: true},
		{name: "formatted_phone_digits_suffix", val: "0198841", want: true},
		{name: "e164_unformatted_phone_last4", val: "9922", want: true},
		{name: "e164_unformatted_phone_prefix", val: "141555", want: true},
		{name: "email_local_part", val: "Fake.Alice", want: true},
		{name: "email_domain", val: "Example.com", want: true},
		{name: "email_word_token", val: "alice", want: true},
		{name: "first_name", val: "Jane", want: true},
		{name: "url_escaped_local_part", val: "Fake.Alice%40Example.com", want: true},
		{name: "truncated_sha256_prefix_16", val: hexHash[:16], want: true},
		{name: "truncated_sha256_suffix_12", val: hexHash[len(hexHash)-12:], want: true},
		{name: "too_short_3_chars", val: "884", want: false},
		{name: "too_short_hex_7_chars", val: hexHash[:7], want: false},
		{name: "unrelated_customer_id", val: "cust-c", want: false},
		{name: "unrelated_4_digits", val: "1234", want: false},
		{name: "unbounded_partial_prefix_no_false_positive", val: "cust-1", want: false},
		{name: "unbounded_substring_no_false_positive", val: "xamp", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := df.IsDerivedFromLiveFake(tc.val); got != tc.want {
				t.Fatalf("IsDerivedFromLiveFake(%q) = %v, want %v", tc.val, got, tc.want)
			}
		})
	}
}

func TestDeliveredFakes_LegacyPIIFieldsResponseExtraction(t *testing.T) {
	cases := []struct {
		name      string
		mock      *models.Mock
		wantLit   string
		wantDeriv string
	}{
		{
			name: "http_response_body_phone",
			mock: &models.Mock{
				Name: "http-legacy-phone",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:9f2d8358eef0",
						models.PIIFieldsMetadataKey: "phone: response.body.phone",
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Body:       `{"id":2,"phone":"+919202260202"}`,
					},
				},
			},
			wantLit:   "+919202260202",
			wantDeriv: "0202",
		},
		{
			name: "http2_phone",
			mock: &models.Mock{
				Name: "h2-legacy-phone",
				Kind: models.HTTP2,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:9f2d8358eef1",
						models.PIIFieldsMetadataKey: "phone: http2.phone",
					},
					HTTP2Resp: &models.HTTP2Resp{
						StatusCode: 200,
						Body:       `{"id":2,"phone":"+919202260202"}`,
					},
				},
			},
			wantLit:   "+919202260202",
			wantDeriv: "0202",
		},
		{
			name: "mysql_column_phone",
			mock: &models.Mock{
				Name: "mysql-legacy-phone",
				Kind: models.MySQL,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:9f2d8358eef2",
						models.PIIFieldsMetadataKey: "phone: mysql.phone",
					},
					MySQLResponses: []mysql.Response{{
						Message: &mysql.TextResultSet{
							Columns: []*mysql.ColumnDefinition41{
								{Name: "id"},
								{Name: "phone"},
							},
							Rows: []*mysql.TextRow{{
								Values: []mysql.ColumnEntry{
									{Value: "2"},
									{Value: "+919202260202"},
								},
							}},
						},
					}},
				},
			},
			wantLit:   "+919202260202",
			wantDeriv: "0202",
		},
		{
			name: "postgresv3_column_phone",
			mock: &models.Mock{
				Name: "pg3-legacy-phone",
				Kind: models.PostgresV3,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:9f2d8358eef3",
						models.PIIFieldsMetadataKey: "phone: postgresv3.phone",
					},
					PostgresV3: &models.PostgresV3Spec{
						Type: models.PostgresV3TypeQuery,
						Query: &models.PostgresV3QuerySpec{
							Response: &models.PostgresV3Response{
								RowDescription: []models.PostgresV3ColumnDescriptor{
									{Name: "id"},
									{Name: "phone"},
								},
								Rows: []models.PostgresV3Cells{{
									{Value: "2"},
									{Value: "+919202260202"},
								}},
							},
						},
					},
				},
			},
			wantLit:   "+919202260202",
			wantDeriv: "0202",
		},
		{
			name: "mongo_cursor_firstBatch_phone",
			mock: &models.Mock{
				Name: "mongo-legacy-phone",
				Kind: models.Mongo,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:9f2d8358eef4",
						models.PIIFieldsMetadataKey: "phone: mongo.cursor.firstBatch[].phone",
					},
					MongoResponses: []models.MongoResponse{{
						Message: &models.MongoOpMessage{
							Sections: []string{`{"cursor":{"firstBatch":[{"_id":2,"phone":"+919202260202"}]}}`},
						},
					}},
				},
			},
			wantLit:   "+919202260202",
			wantDeriv: "0202",
		},
		{
			name: "redis_resp_json_phone",
			mock: &models.Mock{
				Name: "redis-legacy-phone",
				Kind: models.REDIS,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:9f2d8358eef5",
						models.PIIFieldsMetadataKey: "phone: redis",
					},
					GenericResponses: []models.Payload{{
						Message: []models.OutputBinary{{
							Type: "utf-8",
							Data: "$32\r\n{\"id\":2,\"phone\":\"+919202260202\"}\r\n",
						}},
					}},
				},
			},
			wantLit:   "+919202260202",
			wantDeriv: "0202",
		},
		{
			name: "grpc_decoded_phone_shape",
			mock: &models.Mock{
				Name: "grpc-legacy-phone",
				Kind: models.GRPC_EXPORT,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:9f2d8358eef6",
						models.PIIFieldsMetadataKey: "phone: grpc",
					},
					GRPCResp: &models.GrpcResp{
						Body: models.GrpcLengthPrefixedMessage{
							DecodedData: `{"name":"2","root":"+919202260202"}`,
						},
					},
				},
			},
			wantLit:   "+919202260202",
			wantDeriv: "0202",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entry, ok := ExtractAnswerFakeLiterals(tc.mock)
			if !ok || !entry.Legacy {
				t.Fatalf("ExtractAnswerFakeLiterals = (%+v, %v), want Legacy=true, ok=true", entry, ok)
			}
			if len(entry.Literals) == 0 || entry.Literals[0] != tc.wantLit {
				t.Fatalf("ExtractAnswerFakeLiterals literals = %v, want [%q]", entry.Literals, tc.wantLit)
			}
			df := NewDeliveredFakes()
			df.AddEntry(entry)
			if !df.ContainsLiveFake(tc.wantLit) {
				t.Fatalf("ContainsLiveFake(%q) = false, want true", tc.wantLit)
			}
			if !df.IsDerivedFromLiveFake(tc.wantDeriv) {
				t.Fatalf("IsDerivedFromLiveFake(%q) = false, want true", tc.wantDeriv)
			}
			if df.IsDerivedFromLiveFake("cust-c") {
				t.Fatalf("IsDerivedFromLiveFake(cust-c) = true, want false")
			}
		})
	}
}

func TestDeliveredFakes_GRPCProtoscopeNestedWireFakePhoneExtraction(t *testing.T) {
	// Construct exact protobuf wire bytes for Mixin{name, root} with phone
	// strings that protoscope heuristically prints as nested wire blocks
	// ("2: { ... }") instead of quoted literals ("2: {\"+91...\"}").
	mkProtoscope := func(id, phone string) string {
		var raw []byte
		raw = protowire.AppendTag(raw, 1, protowire.BytesType)
		raw = protowire.AppendString(raw, id)
		raw = protowire.AppendTag(raw, 2, protowire.BytesType)
		raw = protowire.AppendString(raw, phone)
		return protoscope.Write(raw, protoscope.WriterOptions{})
	}

	cases := []struct {
		name      string
		id        string
		phone     string
		wantDeriv string
	}{
		{name: "test5_4487", id: "5", phone: "+919104414487", wantDeriv: "4487"},
		{name: "test11_3386", id: "11", phone: "+919852853386", wantDeriv: "3386"},
		{name: "test12_1063", id: "12", phone: "+919104411063", wantDeriv: "1063"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			decoded := mkProtoscope(tc.id, tc.phone)
			m := &models.Mock{
				Name: "grpc-protoscope-" + tc.name,
				Kind: models.GRPC_EXPORT,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:9f2d8358eef6",
						models.PIIFieldsMetadataKey: "phone: grpc",
					},
					GRPCResp: &models.GrpcResp{
						Body: models.GrpcLengthPrefixedMessage{
							DecodedData: decoded,
						},
					},
				},
			}
			entry, ok := ExtractAnswerFakeLiterals(m)
			if !ok || !entry.Legacy {
				t.Fatalf("ExtractAnswerFakeLiterals = (%+v, %v), want Legacy=true ok=true (decoded=%q)", entry, ok, decoded)
			}
			df := NewDeliveredFakes()
			df.AddEntry(entry)
			if !df.ContainsLiveFake(tc.phone) {
				t.Fatalf("ContainsLiveFake(%q) = false (literals=%v, decoded=%q)", tc.phone, entry.Literals, decoded)
			}
			if !df.IsDerivedFromLiveFake(tc.wantDeriv) {
				t.Fatalf("IsDerivedFromLiveFake(%q) = false (literals=%v, decoded=%q)", tc.wantDeriv, entry.Literals, decoded)
			}
		})
	}
}

func TestDeliveredFakes_NoCrossSetCacheCollisionReusedMock0(t *testing.T) {
	// Two distinct test sets reusing the same mock name ("mock-0") with equal
	// prefixes or equal row counts MUST never return Set 1's masked literal for
	// Set 2 across HTTP (>64B and BodyRaw), MySQL, PostgresV3, and Mongo.
	pad := strings.Repeat("a", 96)

	type pair struct {
		name  string
		set1  *models.Mock
		set2  *models.Mock
		lit1  string
		lit2  string
		last1 string
		last2 string
	}

	cases := []pair{
		{
			name: "http_body_after_64_bytes",
			set1: &models.Mock{
				Name: "mock-0",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:set1",
						models.PIIFieldsMetadataKey: "phone: response.body.phone",
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Body:       fmt.Sprintf(`{"pad":%q,"phone":"+919100001111"}`, pad),
					},
				},
			},
			set2: &models.Mock{
				Name: "mock-0",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:set2",
						models.PIIFieldsMetadataKey: "phone: response.body.phone",
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Body:       fmt.Sprintf(`{"pad":%q,"phone":"+919200002222"}`, pad),
					},
				},
			},
			lit1: "+919100001111", lit2: "+919200002222", last1: "1111", last2: "2222",
		},
		{
			name: "http_body_raw",
			set1: &models.Mock{
				Name: "mock-0",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:set1",
						models.PIIFieldsMetadataKey: "phone: response.body.phone",
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						BodyRaw:    []byte(fmt.Sprintf(`{"pad":%q,"phone":"+919100003333"}`, pad)),
					},
				},
			},
			set2: &models.Mock{
				Name: "mock-0",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:set2",
						models.PIIFieldsMetadataKey: "phone: response.body.phone",
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						BodyRaw:    []byte(fmt.Sprintf(`{"pad":%q,"phone":"+919200004444"}`, pad)),
					},
				},
			},
			lit1: "+919100003333", lit2: "+919200004444", last1: "3333", last2: "4444",
		},
		{
			name: "mysql_single_row_reused_mock0",
			set1: &models.Mock{
				Name: "mock-0",
				Kind: models.MySQL,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:set1",
						models.PIIFieldsMetadataKey: "phone: mysql.phone",
					},
					MySQLResponses: []mysql.Response{{
						PacketBundle: mysql.PacketBundle{
							Message: &mysql.TextResultSet{
								Columns: []*mysql.ColumnDefinition41{{Name: "phone"}},
								Rows:    []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Name: "phone", Value: "+919100005555"}}}},
							},
						},
					}},
				},
			},
			set2: &models.Mock{
				Name: "mock-0",
				Kind: models.MySQL,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:set2",
						models.PIIFieldsMetadataKey: "phone: mysql.phone",
					},
					MySQLResponses: []mysql.Response{{
						PacketBundle: mysql.PacketBundle{
							Message: &mysql.TextResultSet{
								Columns: []*mysql.ColumnDefinition41{{Name: "phone"}},
								Rows:    []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Name: "phone", Value: "+919200006666"}}}},
							},
						},
					}},
				},
			},
			lit1: "+919100005555", lit2: "+919200006666", last1: "5555", last2: "6666",
		},
		{
			name: "postgres_v3_single_row_reused_mock0",
			set1: &models.Mock{
				Name: "mock-0",
				Kind: models.PostgresV3,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:set1",
						models.PIIFieldsMetadataKey: "phone: postgresv3.phone",
					},
					PostgresV3: &models.PostgresV3Spec{
						Type: models.PostgresV3TypeQuery,
						Query: &models.PostgresV3QuerySpec{
							Response: &models.PostgresV3Response{
								RowDescription: []models.PostgresV3ColumnDescriptor{{Name: "phone"}},
								Rows:           []models.PostgresV3Cells{{{Value: "+919100007777"}}},
							},
						},
					},
				},
			},
			set2: &models.Mock{
				Name: "mock-0",
				Kind: models.PostgresV3,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:set2",
						models.PIIFieldsMetadataKey: "phone: postgresv3.phone",
					},
					PostgresV3: &models.PostgresV3Spec{
						Type: models.PostgresV3TypeQuery,
						Query: &models.PostgresV3QuerySpec{
							Response: &models.PostgresV3Response{
								RowDescription: []models.PostgresV3ColumnDescriptor{{Name: "phone"}},
								Rows:           []models.PostgresV3Cells{{{Value: "+919200008888"}}},
							},
						},
					},
				},
			},
			lit1: "+919100007777", lit2: "+919200008888", last1: "7777", last2: "8888",
		},
		{
			name: "mongo_op_reply_reused_mock0",
			set1: &models.Mock{
				Name: "mock-0",
				Kind: models.Mongo,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:set1",
						models.PIIFieldsMetadataKey: "phone: mongo.phone",
					},
					MongoResponses: []models.MongoResponse{{
						Message: &models.MongoOpReply{
							Documents: []string{fmt.Sprintf(`{"pad":%q,"phone":"+919100009991"}`, pad)},
						},
					}},
				},
			},
			set2: &models.Mock{
				Name: "mock-0",
				Kind: models.Mongo,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.PIIMetadataKey:       "v1:set2",
						models.PIIFieldsMetadataKey: "phone: mongo.phone",
					},
					MongoResponses: []models.MongoResponse{{
						Message: &models.MongoOpReply{
							Documents: []string{fmt.Sprintf(`{"pad":%q,"phone":"+919200009992"}`, pad)},
						},
					}},
				},
			},
			lit1: "+919100009991", lit2: "+919200009992", last1: "9991", last2: "9992",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e1, ok1 := ExtractAnswerFakeLiterals(tc.set1)
			if !ok1 {
				t.Fatalf("set1 ExtractAnswerFakeLiterals failed")
			}
			e2, ok2 := ExtractAnswerFakeLiterals(tc.set2)
			if !ok2 {
				t.Fatalf("set2 ExtractAnswerFakeLiterals failed")
			}
			df1 := NewDeliveredFakes()
			df1.AddEntry(e1)
			df2 := NewDeliveredFakes()
			df2.AddEntry(e2)
			if !df1.ContainsLiveFake(tc.lit1) || !df1.IsDerivedFromLiveFake(tc.last1) {
				t.Fatalf("set1 missing own fake %q (got %v)", tc.lit1, e1.Literals)
			}
			if !df2.ContainsLiveFake(tc.lit2) || !df2.IsDerivedFromLiveFake(tc.last2) {
				t.Fatalf("set2 missing own fake %q (got %v, poisoned by set1)", tc.lit2, e2.Literals)
			}
			if df2.ContainsLiveFake(tc.lit1) {
				t.Fatalf("set2 contaminated with set1 fake %q (got %v)", tc.lit1, e2.Literals)
			}
		})
	}
}
