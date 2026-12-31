package models

import (
	"context"
	"encoding/base64"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestRawHasWrappedBase64Continuation_YAMLKeyBoundaries(t *testing.T) {
	tok := "ENC:string:k1:" + base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	b64Tok := base64.StdEncoding.EncodeToString([]byte("payload=" + tok))

	collectAllTokens := func(m *Mock) map[string]struct{} {
		got := collectPrefetchTokensFromMock(m)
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
					got[text[span[0]:span[1]]] = struct{}{}
				}
			}
		}
		return got
	}

	runPrefetchWithHits := func(t *testing.T, kind Kind, name string, raw []byte) (map[string]struct{}, int) {
		t.Helper()
		var gotTokens map[string]struct{}
		src := &r3MirrorRawSource{raw: raw}
		src.SetPayloadMutator(func(_ context.Context, _ *Mock) error { return nil })
		src.SetBatchPayloadPrefetcher(func(_ context.Context, batch []*Mock) error {
			gotTokens = make(map[string]struct{})
			for _, m := range batch {
				for tk := range collectAllTokens(m) {
					gotTokens[tk] = struct{}{}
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

	t.Run("wrapped_short_last_line_before_snake_case_key_opened_as_one_token", func(t *testing.T) {
		// Split across 3-byte wrapped lines ending in a 1..3 byte last line
		// right before a snake_case YAML key: short continuation lines must
		// still trigger fallback decoding so the full token is opened as one.
		tok2 := "ENC:string:k1:" + base64.RawURLEncoding.EncodeToString([]byte("fedcba9876543210fedcba9876543210"))
		for _, tailLen := range []int{1, 2, 3} {
			var lines []byte
			body := b64Tok
			if tailLen == 2 {
				// Also verify a 76-byte aligned first line followed by a
				// 2-byte last line right before snake_case_key.
				twoB64 := base64.StdEncoding.EncodeToString([]byte(tok + " " + tok2))
				wrappedTwo := twoB64[:76] + "\n            " + twoB64[76:len(twoB64)-2] + "\n            " + twoB64[len(twoB64)-2:]
				rawTwo := []byte(
					"version: api.keploy.io/v1beta1\n" +
						"kind: Generic\n" +
						"name: wrapped-two-short-tail\n" +
						"spec:\n" +
						"  genericrequests:\n" +
						"    - origin: client\n" +
						"      message:\n" +
						"        - type: binary\n" +
						"          data: |-\n" +
						"            " + wrappedTwo + "\n" +
						"      snake_case_key: 1\n",
				)
				var scratch []byte
				if !rawNeedsDecodeForTokenPrefetch(rawTwo, &scratch) {
					t.Fatalf("wrapped two-token short tail: rawNeedsDecodeForTokenPrefetch=false, want true")
				}
				gotTwo, hitsTwo := runPrefetchWithHits(t, GENERIC, "wrapped-two-short-tail", rawTwo)
				if _, ok := gotTwo[tok]; !ok {
					t.Fatalf("wrapped two-token short tail: dropped tok1; got=%v", gotTwo)
				}
				if _, ok := gotTwo[tok2]; !ok {
					t.Fatalf("wrapped two-token short tail: dropped tok2; got=%v", gotTwo)
				}
				if hitsTwo != 2 {
					t.Fatalf("wrapped two-token short tail: expected Pass-1 fallback decode (decHits=2), got %d", hitsTwo)
				}
			}
			prefix := body[:len(body)-tailLen]
			for i := 0; i < len(prefix); i += 3 {
				end := i + 3
				if end > len(prefix) {
					end = len(prefix)
				}
				if i > 0 {
					lines = append(lines, "\n            "...)
				}
				lines = append(lines, prefix[i:end]...)
			}
			lines = append(lines, "\n            "...)
			lines = append(lines, body[len(body)-tailLen:]...)
			raw := []byte(
				"version: api.keploy.io/v1beta1\n" +
					"kind: Generic\n" +
					"name: wrapped-short-tail\n" +
					"spec:\n" +
					"  genericrequests:\n" +
					"    - origin: client\n" +
					"      message:\n" +
					"        - type: binary\n" +
					"          data: |-\n" +
					"            " + string(lines) + "\n" +
					"      snake_case_key: 1\n",
			)
			var checkMock Mock
			if err := yaml.Unmarshal(raw, &checkMock); err != nil {
				t.Fatalf("tailLen=%d yaml.Unmarshal: %v", tailLen, err)
			}
			var scratch []byte
			if !rawNeedsDecodeForTokenPrefetch(raw, &scratch) {
				t.Fatalf("tailLen=%d: rawNeedsDecodeForTokenPrefetch=false, want true", tailLen)
			}
			got, hits := runPrefetchWithHits(t, GENERIC, "wrapped-short-tail", raw)
			if _, ok := got[tok]; !ok {
				t.Fatalf("tailLen=%d: wrapped token dropped; got=%v", tailLen, got)
			}
			if hits != 2 {
				t.Fatalf("tailLen=%d: expected Pass-1 fallback decode (decHits=2), got %d", tailLen, hits)
			}
		}
	})

	t.Run("token_line_ending_before_snake_case_key_no_extra_decode", func(t *testing.T) {
		raw := []byte(
			"version: api.keploy.io/v1beta1\n" +
				"kind: Generic\n" +
				"name: single-line-before-key\n" +
				"spec:\n" +
				"  genericrequests:\n" +
				"    - origin: client\n" +
				"      message:\n" +
				"        - type: binary\n" +
				"          data: " + b64Tok + "\n" +
				"      next_field_name: 7\n",
		)
		var scratch []byte
		if !rawNeedsDecodeForTokenPrefetch(raw, &scratch) {
			t.Fatalf("token-bearing payload returned false, want true")
		}
		got, hits := runPrefetchWithHits(t, GENERIC, "single-line-before-key", raw)
		if _, ok := got[tok]; !ok {
			t.Fatalf("single-line token dropped; got=%v", got)
		}
		if hits != 2 {
			t.Fatalf("token-bearing payload expected whole-message decode (decHits=2), got %d", hits)
		}
		// Unencrypted sibling before snake_case key must incur 0 extra decodes.
		plainB64 := base64.StdEncoding.EncodeToString([]byte("plain-payload-no-secret"))
		rawPlain := []byte(
			"version: api.keploy.io/v1beta1\n" +
				"kind: Generic\n" +
				"name: plain-before-key\n" +
				"spec:\n" +
				"  genericrequests:\n" +
				"    - origin: client\n" +
				"      message:\n" +
				"        - type: binary\n" +
				"          data: " + plainB64 + "\n" +
				"      next_field_name: 7\n",
		)
		if rawNeedsDecodeForTokenPrefetch(rawPlain, &scratch) {
			t.Fatalf("plain payload before snake_case key returned true, want false")
		}
		_, plainHits := runPrefetchWithHits(t, GENERIC, "plain-before-key", rawPlain)
		if plainHits != 1 {
			t.Fatalf("plain payload before snake_case key expected decHits=1, got %d", plainHits)
		}
	})

	t.Run("key_with_dash_no_extra_decode", func(t *testing.T) {
		raw := []byte(
			"version: api.keploy.io/v1beta1\n" +
				"kind: Generic\n" +
				"name: key-with-dash\n" +
				"spec:\n" +
				"  genericrequests:\n" +
				"    - origin: client\n" +
				"      message:\n" +
				"        - type: binary\n" +
				"          data: " + b64Tok + "\n" +
				"      key-with-dash: active\n",
		)
		got, hits := runPrefetchWithHits(t, GENERIC, "key-with-dash", raw)
		if _, ok := got[tok]; !ok {
			t.Fatalf("token dropped; got=%v", got)
		}
		if hits != 2 {
			t.Fatalf("token-bearing payload expected decHits=2, got %d", hits)
		}
	})

	t.Run("indented_key_no_extra_decode", func(t *testing.T) {
		raw := []byte(
			"version: api.keploy.io/v1beta1\n" +
				"kind: MySQL\n" +
				"name: indented-key\n" +
				"spec:\n" +
				"  mysqlrequests:\n" +
				"    - header:\n" +
				"        payload_length: 7\n" +
				"        sequence_id: 0\n" +
				"        nested-header_flag:\n" +
				"          warning_count: 0\n",
		)
		var scratch []byte
		if rawNeedsDecodeForTokenPrefetch(raw, &scratch) {
			t.Fatalf("rawNeedsDecodeForTokenPrefetch=true on indented keys, want false")
		}
		_, hits := runPrefetchWithHits(t, MySQL, "indented-key", raw)
		if hits != 1 {
			t.Fatalf("expected 0 extra Pass-1 decodes (decHits=1), got %d", hits)
		}
	})

	t.Run("list_item_dash_key_no_extra_decode", func(t *testing.T) {
		raw := []byte(
			"version: api.keploy.io/v1beta1\n" +
				"kind: Generic\n" +
				"name: list-item-key\n" +
				"spec:\n" +
				"  genericrequests:\n" +
				"    - origin: client\n" +
				"      message:\n" +
				"        - type: binary\n" +
				"          data: " + b64Tok + "\n" +
				"    - key: second\n" +
				"    - snake_key: third\n",
		)
		got, hits := runPrefetchWithHits(t, GENERIC, "list-item-key", raw)
		if _, ok := got[tok]; !ok {
			t.Fatalf("token dropped; got=%v", got)
		}
		if hits != 2 {
			t.Fatalf("token-bearing payload expected decHits=2, got %d", hits)
		}
	})

	t.Run("slow_path_with_backslash_and_crlf_key_boundaries", func(t *testing.T) {
		rawNoWrap := []byte(
			"version: api.keploy.io/v1beta1\r\n" +
				"kind: MySQL\r\n" +
				"name: mysql-backslash\r\n" +
				"spec:\r\n" +
				"  mysqlrequests:\r\n" +
				"    - header:\r\n" +
				"        payload_length: 7\r\n" +
				"        sequence_id: 0\r\n" +
				"      message:\r\n" +
				"        query: \"SELECT 'a\\\\b'\"\r\n" +
				"      warning_available: true\r\n" +
				"      warning_count: 0\r\n" +
				"      key-with-dash: ok\r\n" +
				"    - key: item\r\n",
		)
		var scratch []byte
		if rawNeedsDecodeForTokenPrefetch(rawNoWrap, &scratch) {
			t.Fatalf("slow path rawNeedsDecodeForTokenPrefetch=true on unencrypted YAML, want false")
		}
		_, hits := runPrefetchWithHits(t, MySQL, "mysql-backslash", rawNoWrap)
		if hits != 1 {
			t.Fatalf("slow path expected 0 extra Pass-1 decodes (decHits=1), got %d", hits)
		}

		split := len(b64Tok) - 2
		rawWrapped := []byte(
			"version: api.keploy.io/v1beta1\r\n" +
				"kind: Generic\r\n" +
				"name: slow-wrapped\r\n" +
				"spec:\r\n" +
				"  genericrequests:\r\n" +
				"    - origin: client\r\n" +
				"      message:\r\n" +
				"        - type: binary\r\n" +
				"          data: \"" + b64Tok[:split] + "\\n" + b64Tok[split:] + "\"\r\n" +
				"      snake_case_key: 1\r\n",
		)
		if !rawNeedsDecodeForTokenPrefetch(rawWrapped, &scratch) {
			t.Fatalf("slow path rawNeedsDecodeForTokenPrefetch=false on wrapped short tail, want true")
		}
		got, hits := runPrefetchWithHits(t, GENERIC, "slow-wrapped", rawWrapped)
		if _, ok := got[tok]; !ok {
			t.Fatalf("slow path wrapped token dropped; got=%v", got)
		}
		if hits != 2 {
			t.Fatalf("slow path expected Pass-1 fallback decode (decHits=2), got %d", hits)
		}
	})

	t.Run("colon_without_whitespace_is_not_yaml_key", func(t *testing.T) {
		raw := []byte("data: |-\n  E\n  NC:string:k1:abcdef\n")
		var scratch []byte
		if !rawNeedsDecodeForTokenPrefetch(raw, &scratch) {
			t.Fatalf("rawNeedsDecodeForTokenPrefetch=false on split ENC: token, want true")
		}
	})

	t.Run("single_line_yaml_binary_tag_all_three_base64_alignments_no_extra_decode", func(t *testing.T) {
		var scratch []byte
		for align, pad := range []string{"", "x", "xx"} {
			b64 := base64.StdEncoding.EncodeToString([]byte(pad + tok))
			raw := []byte(
				"version: api.keploy.io/v1beta1\n" +
					"kind: PostgresV3\n" +
					"name: pg-single-line-binary\n" +
					"spec:\n" +
					"  metadata:\n" +
					"    class: APP\n" +
					"  postgresV3:\n" +
					"    type: query\n" +
					"    query:\n" +
					"      bindValues:\n" +
					"        - !!binary " + b64 + "\n" +
					"        - !!binary MQ==\n" +
					"      bindFormats:\n" +
					"        - 0\n" +
					"        - 0\n",
			)
			var checkMock Mock
			if err := yaml.Unmarshal(raw, &checkMock); err != nil {
				t.Fatalf("align=%d yaml.Unmarshal: %v", align, err)
			}
			wantTokens := collectAllTokens(&checkMock)
			if _, ok := wantTokens[tok]; !ok {
				t.Fatalf("align=%d fixture missing token after yaml.Unmarshal: %v", align, wantTokens)
			}
			if !rawNeedsDecodeForTokenPrefetch(raw, &scratch) {
				t.Fatalf("align=%d: rawNeedsDecodeForTokenPrefetch=false on token-bearing !!binary, want true", align)
			}
			got, hits := runPrefetchWithHits(t, PostgresV3, "pg-single-line-binary", raw)
			if len(got) != len(wantTokens) {
				t.Fatalf("align=%d: token count mismatch vs decoded mock: got=%v want=%v", align, got, wantTokens)
			}
			if _, ok := got[tok]; !ok {
				t.Fatalf("align=%d: single-line !!binary token dropped; got=%v", align, got)
			}
			if hits != 2 {
				t.Fatalf("align=%d: token-bearing !!binary expected whole-message decode (decHits=2), got %d", align, hits)
			}
		}

		// Plain single-line !!binary without any ENC: token must also incur 0 extra decodes.
		plainB64 := base64.StdEncoding.EncodeToString([]byte(`{"customer":"alice","status":"open"}`))
		rawPlain := []byte(
			"version: api.keploy.io/v1beta1\n" +
				"kind: PostgresV3\n" +
				"name: pg-single-line-plain\n" +
				"spec:\n" +
				"  postgresV3:\n" +
				"    type: query\n" +
				"    query:\n" +
				"      bindValues:\n" +
				"        - !!binary " + plainB64 + "\n" +
				"        - !!binary MQ==\n",
		)
		if rawNeedsDecodeForTokenPrefetch(rawPlain, &scratch) {
			t.Fatalf("plain single-line !!binary returned true, want false")
		}
		_, hits := runPrefetchWithHits(t, PostgresV3, "pg-single-line-plain", rawPlain)
		if hits != 1 {
			t.Fatalf("plain single-line !!binary expected decHits=1, got %d", hits)
		}
	})

	t.Run("multiline_yaml_binary_block_across_break_triggers_fallback_and_opens_token", func(t *testing.T) {
		var scratch []byte
		b64 := base64.StdEncoding.EncodeToString([]byte("x" + tok))
		// Split right inside the base64 representation of "ENC:" so no single
		// line contains a 4-byte aligned ENC marker.
		wrapped := b64[:3] + "\n          " + b64[3:]
		for _, tc := range []struct {
			name string
			val  string
		}{
			{name: "literal_block", val: "!!binary |\n          " + wrapped + "\n"},
			{name: "folded_block", val: "!!binary >-\n          " + wrapped + "\n"},
			{name: "plain_wrapped", val: "!!binary " + wrapped + "\n"},
		} {
			raw := []byte(
				"version: api.keploy.io/v1beta1\n" +
					"kind: PostgresV3\n" +
					"name: multiline-binary-" + tc.name + "\n" +
					"spec:\n" +
					"  postgresV3:\n" +
					"    type: query\n" +
					"    query:\n" +
					"      bindValues:\n" +
					"        - " + tc.val +
					"      bindFormats:\n" +
					"        - 0\n",
			)
			var checkMock Mock
			if err := yaml.Unmarshal(raw, &checkMock); err != nil {
				t.Fatalf("%s yaml.Unmarshal: %v", tc.name, err)
			}
			if _, ok := collectAllTokens(&checkMock)[tok]; !ok {
				t.Fatalf("%s fixture missing token after yaml.Unmarshal", tc.name)
			}
			if !rawNeedsDecodeForTokenPrefetch(raw, &scratch) {
				t.Fatalf("%s: rawNeedsDecodeForTokenPrefetch=false on multiline !!binary, want true", tc.name)
			}
			got, hits := runPrefetchWithHits(t, PostgresV3, "multiline-binary-"+tc.name, raw)
			if _, ok := got[tok]; !ok {
				t.Fatalf("%s: multiline !!binary token across break dropped; got=%v", tc.name, got)
			}
			if hits != 2 {
				t.Fatalf("%s: expected Pass-1 fallback decode (decHits=2), got %d", tc.name, hits)
			}
		}
	})

	t.Run("backslash_line_end_and_hex_escape_x41_open_token_while_resp_crlf_skips_extra_decode", func(t *testing.T) {
		var scratch []byte
		// 1. Token split by backslash + line end inside a double-quoted YAML scalar.
		split := 10
		rawBSLineEnd := []byte(
			"version: api.keploy.io/v1beta1\n" +
				"kind: Generic\n" +
				"name: bs-line-end\n" +
				"spec:\n" +
				"  genericrequests:\n" +
				"    - origin: client\n" +
				"      message:\n" +
				"        - type: binary\n" +
				"          data: \"" + b64Tok[:split] + "\\\n            " + b64Tok[split:] + "\"\n",
		)
		if !rawNeedsDecodeForTokenPrefetch(rawBSLineEnd, &scratch) {
			t.Fatalf("backslash + line end returned false, want true")
		}
		gotBS, hitsBS := runPrefetchWithHits(t, GENERIC, "bs-line-end", rawBSLineEnd)
		if _, ok := gotBS[tok]; !ok {
			t.Fatalf("token split by backslash + line end dropped; got=%v", gotBS)
		}
		if hitsBS != 2 {
			t.Fatalf("backslash + line end expected decHits=2, got %d", hitsBS)
		}

		// 2. Token with \x41 ('A') hidden inside a double-quoted YAML scalar.
		tokWithA := "ENC:string:k1:A" + base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcde"))
		rawHexX41 := []byte(
			"version: api.keploy.io/v1beta1\n" +
				"kind: Generic\n" +
				"name: hex-x41-token\n" +
				"spec:\n" +
				"  genericrequests:\n" +
				"    - origin: client\n" +
				"      message:\n" +
				"        - type: string\n" +
				"          data: \"ENC:string:k1:\\x41" + tokWithA[len("ENC:string:k1:A"):] + "\"\n",
		)
		if !rawNeedsDecodeForTokenPrefetch(rawHexX41, &scratch) {
			t.Fatalf("token containing \\x41 returned false, want true")
		}
		gotX41, hitsX41 := runPrefetchWithHits(t, GENERIC, "hex-x41-token", rawHexX41)
		if _, ok := gotX41[tokWithA]; !ok {
			t.Fatalf("token with \\x41 escape dropped; got=%v", gotX41)
		}
		if hitsX41 != 2 {
			t.Fatalf("\\x41 token expected decHits=2, got %d", hitsX41)
		}

		// 3. Quoted text containing \r\n, \t, \", \\, and \. (e.g. RESP frames
		// and regex noise) must incur 0 extra Pass-1 decodes.
		rawRESP := []byte(
			"version: api.keploy.io/v1beta1\n" +
				"kind: Redis\n" +
				"name: redis-resp-crlf\n" +
				"spec:\n" +
				"  RequestBin:\n" +
				"    - origin: client\n" +
				"      message:\n" +
				"        - type: string\n" +
				"          data: \"*2\\r\\n$5\\r\\nhello\\r\\n$1\\r\\n3\\r\\n\"\n" +
				"  ResponseBin:\n" +
				"    - origin: server\n" +
				"      message:\n" +
				"        - type: string\n" +
				"          data: \"$12\\r\\n\\\"ok\\\"\\t\\\\done\\r\\n\"\n" +
				"noise:\n" +
				"  - ^user@shop-mail\\.com$\n",
		)
		if rawNeedsDecodeForTokenPrefetch(rawRESP, &scratch) {
			t.Fatalf("RESP quoted \\r\\n string returned true, want false")
		}
		_, hitsRESP := runPrefetchWithHits(t, REDIS, "redis-resp-crlf", rawRESP)
		if hitsRESP != 1 {
			t.Fatalf("RESP quoted \\r\\n string expected decHits=1 (0 extra Pass-1 decodes), got %d", hitsRESP)
		}
	})
}
