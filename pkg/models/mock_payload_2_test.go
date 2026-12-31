package models

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// TestMockPayload_B1_B2_B3 reproduces the three remaining
// raw-scan prefetch blockers on real YAML/JSON documents through ForEachPayload
// and rawHasWrappedBase64Continuation:
//   - B1: blank lines (\n\n, whitespace-only blank lines, YAML backslash-LF
//     blank lines), escaped unicode/hex newlines (\u000a in JSON, \x0a in YAML
//     double-quoted scalars), and 1-3 byte wrapped base64 lines still return
//     false from rawHasWrappedBase64Continuation and silently drop KMS tokens.
//   - B2: repeated \r/\n escape runs in rawHasWrappedBase64Continuation loop 2
//     trigger quadratic O(N^2) rescanning because pos advances by bs+1 instead
//     of skipping the contiguous escape run.
//   - B3: %2F-separated ENC tokens in a query value without a leading '/' or
//     %2F (?q=<pctTok1>%2F<pctTok2>) greedily consume "/ENC" into a bogus
//     StdEncoding token and drop both pctTok1 and pctTok2.
func TestMockPayload_B1_B2_B3(t *testing.T) {
	tok1 := "ENC:string:k1:" + base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	tok2 := "ENC:string:k1:" + base64.RawURLEncoding.EncodeToString([]byte("fedcba9876543210fedcba9876543210"))
	tok1s := "ENC:string:k1:" + base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef0123456789ab"))
	tok2s := "ENC:string:k1:" + base64.RawURLEncoding.EncodeToString([]byte("fedcba9876543210fedcba987654"))

	runPrefetch := func(t *testing.T, kind Kind, name string, raw []byte, isJSON bool) map[string]struct{} {
		t.Helper()
		var gotTokens map[string]struct{}
		src := &r3MirrorRawSource{raw: raw, isJSON: isJSON}
		src.SetPayloadMutator(func(_ context.Context, _ *Mock) error { return nil })
		src.SetBatchPayloadPrefetcher(func(_ context.Context, batch []*Mock) error {
			gotTokens = make(map[string]struct{})
			for _, m := range batch {
				for tok := range collectPrefetchTokensFromMock(m) {
					gotTokens[tok] = struct{}{}
				}
			}
			return nil
		})
		stub := &Mock{Version: V1Beta1, Kind: kind, Name: name}
		stub.LeavePayloadOnDisk(src, PayloadAt{Offset: 0, Length: len(raw), Name: name})
		if _, err := ForEachPayload(context.Background(), []*Mock{stub}, 1<<20, func(_ int, _ *Mock) error {
			return nil
		}); err != nil {
			t.Fatalf("ForEachPayload failed: %v", err)
		}
		return gotTokens
	}

	assertHasAll := func(t *testing.T, got map[string]struct{}, want ...string) {
		t.Helper()
		for _, tok := range want {
			if _, ok := got[tok]; !ok {
				t.Fatalf("prefetch silently dropped token %q; got=%v", tok, got)
			}
		}
	}

	b64Two := base64.StdEncoding.EncodeToString([]byte(tok1s + "   " + tok2s))

	t.Run("B1a_yaml_blank_line_wrapped_b64_two_tokens", func(t *testing.T) {
		wrapped := b64Two[:76] + "\n\n" + b64Two[76:]
		doc := &Mock{
			Version: V1Beta1,
			Kind:    GENERIC,
			Name:    "b1a-yaml-blank-line",
			Spec: MockSpec{
				GenericRequests: []Payload{{
					Origin:  FromClient,
					Message: []OutputBinary{{Type: "binary", Data: wrapped}},
				}},
			},
		}
		raw, err := yaml.Marshal(doc)
		if err != nil {
			t.Fatalf("yaml.Marshal: %v", err)
		}
		var checkMock Mock
		if err := yaml.Unmarshal(raw, &checkMock); err != nil {
			t.Fatalf("fixture yaml.Unmarshal: %v", err)
		}
		assertHasAll(t, collectPrefetchTokensFromMock(&checkMock), tok1s, tok2s)
		got := runPrefetch(t, GENERIC, doc.Name, raw, false)
		assertHasAll(t, got, tok1s, tok2s)
	})

	t.Run("B1a_yaml_double_quoted_backslash_blank_line", func(t *testing.T) {
		raw := []byte(
			"version: api.keploy.io/v1beta1\n" +
				"kind: Generic\n" +
				"name: b1a-yaml-bs-blank\n" +
				"spec:\n" +
				"  genericrequests:\n" +
				"    - origin: client\n" +
				"      message:\n" +
				"        - type: binary\n" +
				"          data: \"" + b64Two[:76] + "\\\n  \\\n  " + b64Two[76:] + "\"\n",
		)
		var checkMock Mock
		if err := yaml.Unmarshal(raw, &checkMock); err != nil {
			t.Fatalf("fixture yaml.Unmarshal: %v", err)
		}
		assertHasAll(t, collectPrefetchTokensFromMock(&checkMock), tok1s, tok2s)
		got := runPrefetch(t, GENERIC, "b1a-yaml-bs-blank", raw, false)
		assertHasAll(t, got, tok1s, tok2s)
	})

	t.Run("B1b_json_u000a_wrapped_b64_two_tokens", func(t *testing.T) {
		doc := &Mock{
			Version: V1Beta1,
			Kind:    GENERIC,
			Name:    "b1b-json-u000a",
			Spec: MockSpec{
				GenericRequests: []Payload{{
					Origin:  FromClient,
					Message: []OutputBinary{{Type: "binary", Data: b64Two[:76] + "\n" + b64Two[76:]}},
				}},
			},
		}
		marshaled, err := json.Marshal(doc)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		raw := []byte(strings.ReplaceAll(string(marshaled), `\n`, `\u000a`))
		var checkMock Mock
		if err := json.Unmarshal(raw, &checkMock); err != nil {
			t.Fatalf("fixture json.Unmarshal: %v", err)
		}
		assertHasAll(t, collectPrefetchTokensFromMock(&checkMock), tok1s, tok2s)
		got := runPrefetch(t, GENERIC, doc.Name, raw, true)
		assertHasAll(t, got, tok1s, tok2s)
	})

	t.Run("B1b_yaml_x0a_wrapped_b64_two_tokens", func(t *testing.T) {
		raw := []byte(
			"version: api.keploy.io/v1beta1\n" +
				"kind: Generic\n" +
				"name: b1b-yaml-x0a\n" +
				"spec:\n" +
				"  genericrequests:\n" +
				"    - origin: client\n" +
				"      message:\n" +
				"        - type: binary\n" +
				"          data: \"" + b64Two[:76] + "\\x0a" + b64Two[76:] + "\"\n",
		)
		var checkMock Mock
		if err := yaml.Unmarshal(raw, &checkMock); err != nil {
			t.Fatalf("fixture yaml.Unmarshal: %v", err)
		}
		assertHasAll(t, collectPrefetchTokensFromMock(&checkMock), tok1s, tok2s)
		got := runPrefetch(t, GENERIC, "b1b-yaml-x0a", raw, false)
		assertHasAll(t, got, tok1s, tok2s)
	})

	t.Run("B1c_yaml_width3_wrapped_b64_lines", func(t *testing.T) {
		f1 := base64.StdEncoding.EncodeToString([]byte("req=" + tok1))
		f2Width3 := wrapWithSep(base64.StdEncoding.EncodeToString([]byte("x"+tok2)), 3, "\n            ")
		raw := []byte(
			"version: api.keploy.io/v1beta1\n" +
				"kind: Generic\n" +
				"name: b1c-yaml-width3\n" +
				"spec:\n" +
				"  genericrequests:\n" +
				"    - origin: client\n" +
				"      message:\n" +
				"        - type: binary\n" +
				"          data: " + f1 + "\n" +
				"  genericresponses:\n" +
				"    - origin: server\n" +
				"      message:\n" +
				"        - type: binary\n" +
				"          data: |-\n" +
				"            " + f2Width3 + "\n",
		)
		var checkMock Mock
		if err := yaml.Unmarshal(raw, &checkMock); err != nil {
			t.Fatalf("fixture yaml.Unmarshal: %v", err)
		}
		assertHasAll(t, collectPrefetchTokensFromMock(&checkMock), tok1, tok2)
		got := runPrefetch(t, GENERIC, "b1c-yaml-width3", raw, false)
		assertHasAll(t, got, tok1, tok2)
	})

	t.Run("B1c_json_width2_wrapped_b64_lines", func(t *testing.T) {
		f1 := base64.StdEncoding.EncodeToString([]byte("req=" + tok1))
		f2Width2 := wrapWithSep(base64.StdEncoding.EncodeToString([]byte("x"+tok2)), 2, "\n")
		doc := &Mock{
			Version: V1Beta1,
			Kind:    GENERIC,
			Name:    "b1c-json-width2",
			Spec: MockSpec{
				GenericRequests: []Payload{{
					Origin:  FromClient,
					Message: []OutputBinary{{Type: "binary", Data: f1}},
				}},
				GenericResponses: []Payload{{
					Origin:  FromServer,
					Message: []OutputBinary{{Type: "binary", Data: f2Width2}},
				}},
			},
		}
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		var checkMock Mock
		if err := json.Unmarshal(raw, &checkMock); err != nil {
			t.Fatalf("fixture json.Unmarshal: %v", err)
		}
		assertHasAll(t, collectPrefetchTokensFromMock(&checkMock), tok1, tok2)
		got := runPrefetch(t, GENERIC, doc.Name, raw, true)
		assertHasAll(t, got, tok1, tok2)
	})

	t.Run("B2_linear_time_on_repeated_escaped_newlines", func(t *testing.T) {
		raw := []byte(`{"data":"AAAA` + strings.Repeat(`\n`, 50000) + `"}`)
		var scratch []byte
		start := time.Now()
		got := rawNeedsDecodeForTokenPrefetch(raw, &scratch)
		elapsed := time.Since(start)
		if got {
			t.Fatalf("expected false on non-continuing repeated escaped newlines, got true")
		}
		// Linear O(N) over 100 KiB takes <1 ms plain (~5 ms under -race);
		// quadratic O(N^2) does ~2.5e9 steps and takes >1 s.
		if elapsed > 200*time.Millisecond {
			t.Fatalf("rawNeedsDecodeForTokenPrefetch quadratic blowup on 50k \\n escapes: took %v (want <= 200ms)", elapsed)
		}
	})

	pctTok1 := "ENC:string:k_prod:" + strings.Repeat("A", 40)
	pctTok2 := "ENC:string:k_prod:" + strings.Repeat("B", 40)

	t.Run("B3_query_pct2F_separated_tokens_without_leading_slash", func(t *testing.T) {
		rawURL := "http://svc.internal/search?q=" + url.QueryEscape(pctTok1) + "%2F" + url.QueryEscape(pctTok2)
		doc := &Mock{
			Version: V1Beta1,
			Kind:    HTTP,
			Name:    "b3-query-pct2f",
			Spec:    MockSpec{HTTPReq: &HTTPReq{Method: "GET", URL: rawURL}},
		}
		raw, err := yaml.Marshal(doc)
		if err != nil {
			t.Fatalf("yaml.Marshal: %v", err)
		}
		direct := carrierTokenSet(extractRawPrefetchCarrier(doc, raw))
		assertHasAll(t, direct, pctTok1, pctTok2)
		got := runPrefetch(t, HTTP, doc.Name, raw, false)
		assertHasAll(t, got, pctTok1, pctTok2)
	})
}
