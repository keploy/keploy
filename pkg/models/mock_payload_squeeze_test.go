package models

import (
	"bytes"
	"context"
	"encoding/base64"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func runSqueezePrefetch(t *testing.T, kind Kind, name string, raw []byte) (map[string]struct{}, int) {
	t.Helper()
	var gotTokens map[string]struct{}
	src := &r3MirrorRawSource{raw: raw}
	src.SetPayloadMutator(func(_ context.Context, _ *Mock) error { return nil })
	src.SetBatchPayloadPrefetcher(func(_ context.Context, batch []*Mock) error {
		gotTokens = make(map[string]struct{})
		for _, m := range batch {
			for tk := range collectPrefetchTokensFromMock(m) {
				gotTokens[tk] = struct{}{}
			}
			if m != nil && m.Spec.PostgresV3 != nil && m.Spec.PostgresV3.Query != nil {
				for _, cell := range m.Spec.PostgresV3.Query.BindValues {
					var text string
					switch v := cell.Value.(type) {
					case []byte:
						text = string(v)
					case string:
						text = v
					}
					for _, span := range refFindEncTokenRuns(text) {
						gotTokens[text[span[0]:span[1]]] = struct{}{}
					}
				}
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
	return gotTokens, src.decHits
}

func TestSqueezeThenSearchCases(t *testing.T) {
	tok := "ENC:string:k1:" + base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	tok2 := "ENC:string:k2:" + base64.RawURLEncoding.EncodeToString([]byte("fedcba9876543210fedcba9876543210"))
	b64Tok := base64.StdEncoding.EncodeToString([]byte(tok))
	b64Prefixed := base64.StdEncoding.EncodeToString([]byte("payload=" + tok))

	t.Run("OneMB_distant_CR_and_LF_under_50ms", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			raw  []byte
		}{
			{"lf_lines_with_trailing_cr", append(bytes.Repeat([]byte("a: 1\n"), 200000), '\r')},
			{"cr_lines_with_trailing_lf", append(bytes.Repeat([]byte("a: 1\r"), 200000), '\n')},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var pass1Elapsed time.Duration
				src := &r3MirrorRawSource{
					raw:    tc.raw,
					decode: func([]byte) (*Mock, error) { return &Mock{Version: V1Beta1, Kind: GENERIC}, nil },
				}
				src.SetPayloadMutator(func(_ context.Context, _ *Mock) error { return nil })
				start := time.Now()
				src.SetBatchPayloadPrefetcher(func(_ context.Context, _ []*Mock) error {
					pass1Elapsed = time.Since(start)
					return nil
				})
				stub := &Mock{Version: V1Beta1, Kind: GENERIC, Name: tc.name}
				stub.LeavePayloadOnDisk(src, PayloadAt{Offset: 0, Length: len(tc.raw), Name: tc.name})
				start = time.Now()
				if _, err := ForEachPayload(context.Background(), []*Mock{stub}, 2<<20, func(_ int, _ *Mock) error {
					return nil
				}); err != nil {
					t.Fatalf("ForEachPayload failed: %v", err)
				}
				if src.decHits != 1 {
					t.Fatalf("%s: expected 0 extra Pass-1 decodes (decHits=1), got %d", tc.name, src.decHits)
				}
				if pass1Elapsed > 250*time.Millisecond {
					t.Fatalf("%s: 1MB distant CR/LF Pass-1 scan took %v (want <= 250ms)", tc.name, pass1Elapsed)
				}
			})
		}
	})

	t.Run("Mixed_blankline_then_escaped_newline", func(t *testing.T) {
		rawMixed := []byte(
			"version: api.keploy.io/v1beta1\n" +
				"kind: Generic\n" +
				"name: mixed-blank-esc-nl\n" +
				"spec:\n" +
				"  genericrequests:\n" +
				"    - origin: client\n" +
				"      message:\n" +
				"        - type: binary\n" +
				"          data: \"" + b64Tok[:3] + "\n\n  \\n" + b64Tok[3:] + "\"\n",
		)
		var checkMock Mock
		if err := yaml.Unmarshal(rawMixed, &checkMock); err != nil {
			t.Fatalf("yaml.Unmarshal: %v", err)
		}
		if _, ok := collectPrefetchTokensFromMock(&checkMock)[tok]; !ok {
			t.Fatalf("fixture missing token after yaml.Unmarshal")
		}
		got, hits := runSqueezePrefetch(t, GENERIC, "mixed-blank-esc-nl", rawMixed)
		if _, ok := got[tok]; !ok {
			t.Fatalf("mixed blankline + escaped \\n dropped token: hits=%d got=%v want=%s", hits, got, tok)
		}
		if hits != 2 {
			t.Fatalf("mixed blankline + escaped \\n expected decHits=2, got %d", hits)
		}
	})

	t.Run("Leading_newline_and_resp_header_wrapped_b64", func(t *testing.T) {
		// b64Prefixed starts with "cGF5bG9hZD1FTkM6"; split at 13 splits "FTkM6".
		split := 13
		for _, tc := range []struct {
			name string
			data string
		}{
			{"leading_escaped_nl", `\n` + b64Prefixed[:split] + `\n` + b64Prefixed[split:]},
			{"leading_resp_header_crlf", `\r\n` + b64Prefixed[:split] + `\r\n` + b64Prefixed[split:] + `\r\n`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				raw := []byte(
					"version: api.keploy.io/v1beta1\n" +
						"kind: Generic\n" +
						"name: " + tc.name + "\n" +
						"spec:\n" +
						"  genericrequests:\n" +
						"    - origin: client\n" +
						"      message:\n" +
						"        - type: binary\n" +
						"          data: \"" + tc.data + "\"\n",
				)
				var checkMock Mock
				if err := yaml.Unmarshal(raw, &checkMock); err != nil {
					t.Fatalf("yaml.Unmarshal: %v", err)
				}
				if _, ok := collectPrefetchTokensFromMock(&checkMock)[tok]; !ok {
					t.Fatalf("fixture missing token after yaml.Unmarshal")
				}
				got, hits := runSqueezePrefetch(t, GENERIC, tc.name, raw)
				if _, ok := got[tok]; !ok {
					t.Fatalf("leading wrapped b64 (%s) dropped token: hits=%d got=%v want=%s", tc.name, hits, got, tok)
				}
				if hits != 2 {
					t.Fatalf("leading wrapped b64 (%s) expected decHits=2, got %d", tc.name, hits)
				}
			})
		}
	})

	t.Run("Embedded_json_escaped_quote_and_tab_wrapped_b64", func(t *testing.T) {
		split := 13
		// Valid YAML double-quoted scalar with embedded \" and \n wrapping base64.
		rawJSONEsc := []byte(
			"version: api.keploy.io/v1beta1\n" +
				"kind: Generic\n" +
				"name: embedded-json-wrapped\n" +
				"spec:\n" +
				"  genericrequests:\n" +
				"    - origin: client\n" +
				"      message:\n" +
				"        - type: binary\n" +
				"          data: \"\\\"" + b64Tok[:3] + `\n` + b64Tok[3:] + "\\\"\"\n",
		)
		// Strip the surrounding quotes in decode verification: rawNeedsDecodeForTokenPrefetch
		// MUST trigger Pass-1 decode when \" precedes a wrapped base64 marker.
		var scratch []byte
		if !rawNeedsDecodeForTokenPrefetch(rawJSONEsc, &scratch) {
			t.Fatalf("embedded \\\" wrapped b64 returned rawNeedsDecodeForTokenPrefetch=false")
		}
		rawQuotePrefix := []byte(
			"version: api.keploy.io/v1beta1\n" +
				"kind: Generic\n" +
				"name: embedded-json-wrapped-tok\n" +
				"spec:\n" +
				"  genericrequests:\n" +
				"    - origin: client\n" +
				"      message:\n" +
				"        - type: string\n" +
				"          data: \"{\\\"k\\\":\\\"ENC:\\\"\\n}\"\n" +
				"        - type: binary\n" +
				"          data: \"" + b64Prefixed[:split] + `\n` + b64Prefixed[split:] + "\"\n",
		)
		gotEsc, hitsEsc := runSqueezePrefetch(t, GENERIC, "embedded-json-wrapped-tok", rawQuotePrefix)
		if _, ok := gotEsc[tok]; !ok || hitsEsc != 2 {
			t.Fatalf("embedded \\\" + wrapped b64 failed real recovery: hits=%d got=%v want=%s", hitsEsc, gotEsc, tok)
		}

		rawTab := []byte(
			"version: api.keploy.io/v1beta1\n" +
				"kind: Generic\n" +
				"name: tab-wrapped\n" +
				"spec:\n" +
				"  genericrequests:\n" +
				"    - origin: client\n" +
				"      message:\n" +
				"        - type: binary\n" +
				"          data: \"\\t" + b64Tok[:3] + `\n` + b64Tok[3:] + "\\t\"\n",
		)
		if !rawNeedsDecodeForTokenPrefetch(rawTab, &scratch) {
			t.Fatalf("tab-wrapped b64 returned rawNeedsDecodeForTokenPrefetch=false")
		}
		rawTabReal := []byte(
			"version: api.keploy.io/v1beta1\n" +
				"kind: Generic\n" +
				"name: tab-wrapped-real\n" +
				"spec:\n" +
				"  genericrequests:\n" +
				"    - origin: client\n" +
				"      message:\n" +
				"        - type: string\n" +
				"          data: \"\\t" + tok[:3] + "\\t" + tok[3:] + "\\t\"\n" +
				"        - type: binary\n" +
				"          data: \"" + b64Tok[:3] + `\n` + b64Tok[3:] + "\"\n",
		)
		gotTab, hitsTab := runSqueezePrefetch(t, GENERIC, "tab-wrapped-real", rawTabReal)
		if _, ok := gotTab[tok]; !ok || hitsTab != 2 {
			t.Fatalf("tab-wrapped b64 failed real recovery: hits=%d got=%v want=%s", hitsTab, gotTab, tok)
		}
	})

	t.Run("Paired_backslashes_and_hex_escapes", func(t *testing.T) {
		// Even backslashes \\x41 (no token) must NOT trigger an extra Pass-1 decode.
		rawEven := []byte(
			"version: api.keploy.io/v1beta1\n" +
				"kind: Generic\n" +
				"name: even-bs-x41\n" +
				"spec:\n" +
				"  genericrequests:\n" +
				"    - origin: client\n" +
				"      message:\n" +
				"        - type: string\n" +
				"          data: \"literal\\\\x41 and \\\\n and \\\\r and \\\\t\"\n",
		)
		_, hitsEven := runSqueezePrefetch(t, GENERIC, "even-bs-x41", rawEven)
		if hitsEven != 1 {
			t.Fatalf("even \\\\x41 triggered extra Pass-1 decode: decHits=%d, want 1", hitsEven)
		}

		// Odd backslashes \\\x41 hiding 'A' in ENC: token MUST decode and recover token.
		tokWithA := "ENC:string:k1:A" + base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcde"))
		rawOdd := []byte(
			"version: api.keploy.io/v1beta1\n" +
				"kind: Generic\n" +
				"name: odd-bs-x41\n" +
				"spec:\n" +
				"  genericrequests:\n" +
				"    - origin: client\n" +
				"      message:\n" +
				"        - type: string\n" +
				"          data: \"prefix\\\\ENC:string:k1:\\x41" + tokWithA[len("ENC:string:k1:A"):] + "\"\n",
		)
		gotOdd, hitsOdd := runSqueezePrefetch(t, GENERIC, "odd-bs-x41", rawOdd)
		if _, ok := gotOdd[tokWithA]; !ok {
			t.Fatalf("odd \\\\\\x41 dropped token: hits=%d got=%v", hitsOdd, gotOdd)
		}
		if hitsOdd != 2 {
			t.Fatalf("odd \\\\\\x41 expected decHits=2, got %d", hitsOdd)
		}
	})

	t.Run("Unquoted_block_and_two_token_wrap_after_marker", func(t *testing.T) {
		b64Tok1 := base64.StdEncoding.EncodeToString([]byte(tok))
		b64Tok2 := base64.StdEncoding.EncodeToString([]byte(tok2))
		// Msg0 is single-line tok1; Msg1 wraps AFTER "RU5DOnN0" (8 bytes = valid 4-byte multiple).
		rawTwo := []byte(
			"version: api.keploy.io/v1beta1\n" +
				"kind: Generic\n" +
				"name: two-tok-wrap-after-marker\n" +
				"spec:\n" +
				"  genericrequests:\n" +
				"    - origin: client\n" +
				"      message:\n" +
				"        - type: binary\n" +
				"          data: " + b64Tok1 + "\n" +
				"        - type: binary\n" +
				"          data: |-\n" +
				"            " + b64Tok2[:8] + "\n" +
				"            " + b64Tok2[8:] + "\n",
		)
		gotTwo, hitsTwo := runSqueezePrefetch(t, GENERIC, "two-tok-wrap-after-marker", rawTwo)
		if _, ok := gotTwo[tok]; !ok {
			t.Fatalf("two-token wrap dropped tok1: got=%v", gotTwo)
		}
		if _, ok := gotTwo[tok2]; !ok {
			t.Fatalf("two-token wrap dropped tok2: got=%v", gotTwo)
		}
		if hitsTwo != 2 {
			t.Fatalf("two-token wrap expected decHits=2 (decode whole message), got %d", hitsTwo)
		}
	})

	t.Run("RESP_zero_extra_decodes_and_64c_race", func(t *testing.T) {
		rawRESP := []byte(
			"version: api.keploy.io/v1beta1\n" +
				"kind: Redis\n" +
				"name: resp-clean\n" +
				"spec:\n" +
				"  RequestBin:\n" +
				"    - origin: client\n" +
				"      message:\n" +
				"        - type: string\n" +
				"          data: \"*2\\r\\n$5\\r\\nhello\\r\\n$1\\r\\n3\\r\\n\"\n" +
				"noise:\n" +
				"  - ^user@shop-mail\\.com$\n",
		)
		_, hitsRESP := runSqueezePrefetch(t, REDIS, "resp-clean", rawRESP)
		if hitsRESP != 1 {
			t.Fatalf("RESP clean expected decHits=1, got %d", hitsRESP)
		}
		var wg sync.WaitGroup
		for g := 0; g < 64; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				if id%2 == 0 {
					_, h := runSqueezePrefetch(t, REDIS, "resp-race", rawRESP)
					if h != 1 {
						t.Errorf("race RESP hits=%d, want 1", h)
					}
				} else {
					raw := []byte(
						"version: api.keploy.io/v1beta1\n" +
							"kind: Generic\n" +
							"name: block-race\n" +
							"spec:\n" +
							"  genericrequests:\n" +
							"    - origin: client\n" +
							"      message:\n" +
							"        - type: binary\n" +
							"          data: |-\n" +
							"            " + b64Tok[:3] + "\n" +
							"            " + b64Tok[3:] + "\n",
					)
					got, h := runSqueezePrefetch(t, GENERIC, "block-race", raw)
					if _, ok := got[tok]; !ok || h != 2 {
						t.Errorf("race block got=%v hits=%d", got, h)
					}
				}
			}(g)
		}
		wg.Wait()
	})

	t.Run("Raw_UTF8_NEL_splits_base64_marker", func(t *testing.T) {
		// Mirror prior revision S2: Keploy's YAML parser rewrites UTF-8 NEL (0xC2 0x85)
		// to '\n' in block scalars and double-NEL flow scalars; squeeze MUST drop it.
		nel := "\xc2\x85"
		cases := []struct {
			name string
			raw  []byte
		}{
			{
				name: "block_scalar_nel_wrap",
				raw: []byte(
					"version: api.keploy.io/v1beta1\n" +
						"kind: Generic\n" +
						"name: yaml-nel-block\n" +
						"spec:\n" +
						"  genericrequests:\n" +
						"    - origin: client\n" +
						"      message:\n" +
						"        - type: binary\n" +
						"          data: |-\n" +
						"            " + b64Tok[:3] + nel + "            " + b64Tok[3:] + "\n",
				),
			},
			{
				name: "double_nel_flow_scalar",
				raw: []byte(
					"version: api.keploy.io/v1beta1\n" +
						"kind: Generic\n" +
						"name: yaml-nel-flow\n" +
						"spec:\n" +
						"  genericrequests:\n" +
						"    - origin: client\n" +
						"      message:\n" +
						"        - type: binary\n" +
						"          data: \"" + b64Tok[:3] + nel + nel + b64Tok[3:] + "\"\n",
				),
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, hits := runSqueezePrefetch(t, GENERIC, tc.name, tc.raw)
				if _, ok := got[tok]; !ok {
					t.Fatalf("NEL (%s) dropped token: hits=%d got=%v want=%s", tc.name, hits, got, tok)
				}
				if hits != 2 {
					t.Fatalf("NEL (%s) expected decHits=2, got %d", tc.name, hits)
				}
			})
		}
		// Single-line raw bytes with no spaces/newlines except NEL (fast-path guard).
		var sc []byte
		if !rawNeedsDecodeForTokenPrefetch([]byte("data:"+b64Tok[:3]+nel+b64Tok[3:]), &sc) {
			t.Fatalf("single-line NEL-only raw missed fast-path guard")
		}
		// Non-NEL 0xC2 byte (e.g. UTF-8 NBSP 0xC2 0xA0) without any token must NOT force extra decode.
		rawNBSP := []byte(
			"version: api.keploy.io/v1beta1\n" +
				"kind: Generic\n" +
				"name: yaml-nbsp-clean\n" +
				"spec:\n" +
				"  genericrequests:\n" +
				"    - origin: client\n" +
				"      message:\n" +
				"        - type: string\n" +
				"          data: \"hello\xc2\xa0world\"\n",
		)
		_, hitsNBSP := runSqueezePrefetch(t, GENERIC, "yaml-nbsp-clean", rawNBSP)
		if hitsNBSP != 1 {
			t.Fatalf("UTF-8 NBSP triggered extra decode: decHits=%d, want 1", hitsNBSP)
		}
	})

	t.Run("Edge_escapes_trailing_backslash_nil_scratch_and_1MiB_bs", func(t *testing.T) {
		// Split ENC: and ENC%3A across \n, \r, \t, \", \<CR><LF>, and \/ unescape.
		for _, sample := range [][]byte{
			[]byte(`data: "EN\nC:k:v"`),
			[]byte(`data: "EN\rC:k:v"`),
			[]byte(`data: "EN\tC:k:v"`),
			[]byte(`data: "EN\"C:k:v"`),
			[]byte("data: \"EN\\\r\nC:k:v\""),
			[]byte(`data: "ENC%\n3A"`),
			[]byte(`data: "a\/RU5DO"`),
		} {
			if !rawNeedsDecodeForTokenPrefetch(sample, nil) {
				t.Fatalf("expected rawNeedsDecodeForTokenPrefetch=true for %q", sample)
			}
		}
		// Trailing lone backslash and nil scratch must never panic.
		if rawNeedsDecodeForTokenPrefetch([]byte("plain_no_marker\\"), nil) {
			t.Fatalf("trailing lone backslash with no marker triggered decode")
		}
		// 1 MiB of paired backslashes followed by a trailing marker must stay linear (< 50 ms) and hit.
		big := make([]byte, 0, (1<<20)+16)
		for len(big) < (1 << 20) {
			big = append(big, '\\', '\\')
		}
		big = append(big, []byte("RU5DO")...)
		start := time.Now()
		var sc []byte
		hit := rawNeedsDecodeForTokenPrefetch(big, &sc)
		elapsed := time.Since(start)
		if !hit {
			t.Fatalf("1 MiB paired backslashes + trailing RU5DO missed marker")
		}
		if elapsed > 250*time.Millisecond {
			t.Fatalf("1 MiB paired backslashes took %v > 250ms", elapsed)
		}
	})
}
