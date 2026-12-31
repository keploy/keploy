package models

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/url"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func makeValidRawURLToken(rng *rand.Rand, typeTag, keyID string, payloadLen int) string {
	if payloadLen < minEncEnvelopeBytes {
		payloadLen = minEncEnvelopeBytes
	}
	raw := make([]byte, payloadLen)
	for i := range raw {
		raw[i] = byte(rng.Intn(256))
	}
	b64 := base64.RawURLEncoding.EncodeToString(raw)
	if typeTag == "" {
		return "ENC:" + keyID + ":" + b64
	}
	return "ENC:" + typeTag + ":" + keyID + ":" + b64
}

func makeValidStdLegacyToken(rng *rand.Rand, keyID string, payloadLen int) string {
	if payloadLen < minEncEnvelopeBytes {
		payloadLen = minEncEnvelopeBytes
	}
	raw := make([]byte, payloadLen)
	for i := range raw {
		raw[i] = byte(rng.Intn(256))
	}
	// Guarantee at least one '+' or '/' in StdEncoding so legacy alphabet is exercised.
	raw[0] = 0xfb
	raw[1] = 0xff
	raw[2] = 0xfe
	b64 := base64.StdEncoding.EncodeToString(raw)
	return "ENC:" + keyID + ":" + b64
}

func refIsTokenKeyIDByte(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-'
}

func refIsTokenTypeTag(tag string) bool {
	switch tag {
	case "string", "number", "boolean", "null":
		return true
	}
	return false
}

func refIsTokenPayloadByte(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '/' || c == '=' || c == '_' || c == '-'
}

// refFindEncTokenRuns mirrors the secret token scanner
// findEncTokenRuns independently of production matchRawEncTokenEnd so parity
// tests never compare the production scanner against itself.
func refFindEncTokenRuns(s string) [][2]int {
	const prefix = "ENC:"
	var runs [][2]int
	for i := 0; i < len(s); {
		k := strings.Index(s[i:], prefix)
		if k < 0 {
			break
		}
		start := i + k
		p := start + len(prefix)
		j := p
		for j < len(s) && refIsTokenKeyIDByte(s[j]) {
			j++
		}
		if j == p || j >= len(s) || s[j] != ':' {
			i = p
			continue
		}
		end := -1
		if refIsTokenTypeTag(s[p:j]) {
			kStart := j + 1
			kEnd := kStart
			for kEnd < len(s) && refIsTokenKeyIDByte(s[kEnd]) {
				kEnd++
			}
			if kEnd > kStart && kEnd < len(s) && s[kEnd] == ':' {
				pStart := kEnd + 1
				pEnd := pStart
				for pEnd < len(s) && refIsTokenPayloadByte(s[pEnd]) {
					pEnd++
				}
				if pEnd > pStart {
					end = pEnd
				}
			}
		}
		if end < 0 {
			pStart := j + 1
			pEnd := pStart
			for pEnd < len(s) && refIsTokenPayloadByte(s[pEnd]) {
				pEnd++
			}
			if pEnd > pStart {
				end = pEnd
			}
		}
		if end < 0 {
			i = p
			continue
		}
		runs = append(runs, [2]int{start, end})
		i = end
	}
	return runs
}

func isValidRefEncToken(s string) bool {
	if !strings.HasPrefix(s, "ENC:") {
		return false
	}
	rest := s[4:]
	parts := strings.SplitN(rest, ":", 3)
	var b64 string
	switch {
	case len(parts) == 3 && refIsTokenTypeTag(parts[0]):
		b64 = parts[2]
	case len(parts) >= 2:
		b64 = parts[1]
	default:
		return false
	}
	if dec, err := base64.RawURLEncoding.DecodeString(b64); err == nil && len(dec) >= minEncEnvelopeBytes {
		return true
	}
	if dec, err := base64.StdEncoding.DecodeString(b64); err == nil && len(dec) >= minEncEnvelopeBytes {
		return true
	}
	return false
}

// collectReferenceTokens mirrors the replay batch token extractor
// collectMockTokens for HTTP (URL path segments, URL query, headers, JSON/XML/
// SQL/form/plain bodies) and gRPC text payloads so randomized parity tests
// verify extractRawPrefetchCarrier misses zero tokens across all encodings.
func collectReferenceTokens(m *Mock) map[string]struct{} {
	got := make(map[string]struct{})
	addExact := func(v string) {
		if isValidRefEncToken(v) {
			got[v] = struct{}{}
		}
	}
	addText := func(s string) {
		for _, r := range refFindEncTokenRuns(s) {
			addExact(s[r[0]:r[1]])
		}
	}
	var walkJSON func(v interface{})
	walkJSON = func(v interface{}) {
		switch x := v.(type) {
		case string:
			addExact(x)
		case map[string]interface{}:
			for _, elem := range x {
				walkJSON(elem)
			}
		case []interface{}:
			for _, elem := range x {
				walkJSON(elem)
			}
		}
	}
	addBody := func(body string) {
		if body == "" {
			return
		}
		if isValidRefEncToken(body) && !strings.ContainsAny(body, "\r\n") {
			addExact(body)
			return
		}
		if strings.Contains(body, "ENC:") {
			var parsed interface{}
			if err := json.Unmarshal([]byte(body), &parsed); err == nil {
				walkJSON(parsed)
				return
			}
			addText(body)
			return
		}
		if strings.Contains(body, "ENC%3A") && strings.Contains(body, "=") {
			for _, pair := range strings.Split(body, "&") {
				eq := strings.IndexByte(pair, '=')
				if eq < 0 {
					continue
				}
				if dec, err := url.QueryUnescape(pair[eq+1:]); err == nil {
					addExact(dec)
				}
			}
		}
	}
	if m.Spec.HTTPReq != nil {
		for _, v := range m.Spec.HTTPReq.Header {
			addExact(v)
		}
		if u, err := ParseRequestURL(m.Spec.HTTPReq.URL); err == nil {
			for _, seg := range strings.Split(u.Path, "/") {
				addExact(seg)
			}
			for _, vals := range u.Query() {
				for _, v := range vals {
					addExact(v)
				}
			}
		}
		addBody(m.Spec.HTTPReq.Body)
	}
	if m.Spec.HTTPResp != nil {
		for _, v := range m.Spec.HTTPResp.Header {
			addExact(v)
		}
		addBody(m.Spec.HTTPResp.Body)
	}
	if m.Spec.GRPCReq != nil {
		for _, v := range m.Spec.GRPCReq.Headers.OrdinaryHeaders {
			addExact(v)
		}
		addText(m.Spec.GRPCReq.Body.DecodedData)
	}
	return got
}

func carrierTokenSet(carrier *Mock) map[string]struct{} {
	got := make(map[string]struct{})
	if carrier != nil && carrier.Spec.HTTPReq != nil {
		for _, v := range carrier.Spec.HTTPReq.Header {
			got[v] = struct{}{}
		}
	}
	return got
}

// TestExtractRawPrefetchCarrier_MidPathURLSegment pins B1: a sealed secret in
// the middle of a URL path (/v1/sessions/ENC:.../orders or .../api where the
// trailing segment has 4-byte-aligned base64 length) must be extracted cleanly
// without swallowing "/orders" or "/api".
func TestExtractRawPrefetchCarrier_MidPathURLSegment(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	// Construct an alphanumeric-only 40-char RawURLEncoding payload (30 raw bytes
	// of 0x00 -> "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA") followed by "/api"
	// (4 chars, so concatenated length 44 is valid StdEncoding!) AND "/orders".
	alnum30 := strings.Repeat("A", 40)
	tokAlnum := "ENC:string:k_prod:" + alnum30
	tokRandom := makeValidRawURLToken(rng, "string", "k_prod", 48)
	tokQuery := makeValidRawURLToken(rng, "string", "k_query", 36)

	for _, tc := range []struct {
		name    string
		rawURL  string
		wantTok []string
	}{
		{
			name:    "mid_path_orders",
			rawURL:  "http://svc.internal/v1/sessions/" + tokRandom + "/orders",
			wantTok: []string{tokRandom},
		},
		{
			name:    "mid_path_alnum_4byte_aligned_api",
			rawURL:  "http://svc.internal/v1/sessions/" + tokAlnum + "/api",
			wantTok: []string{tokAlnum},
		},
		{
			name:    "mid_path_plus_pct_query",
			rawURL:  "http://svc.internal/v1/sessions/" + tokRandom + "/orders?token=" + url.QueryEscape(tokQuery) + "&limit=10",
			wantTok: []string{tokRandom, tokQuery},
		},
		{
			name:    "pct_encoded_mid_path",
			rawURL:  "http://svc.internal/v1/sessions/" + url.QueryEscape(tokRandom) + "/orders",
			wantTok: []string{tokRandom},
		},
		{
			name:    "pct_encoded_mid_path_alnum_4byte_aligned_api",
			rawURL:  "http://svc.internal/v1/sessions%2F" + url.QueryEscape(tokAlnum) + "%2Fapi",
			wantTok: []string{tokAlnum},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &Mock{
				Name: tc.name,
				Kind: HTTP,
				Spec: MockSpec{
					HTTPReq: &HTTPReq{Method: "GET", URL: tc.rawURL},
				},
			}
			raw, err := yaml.Marshal(m)
			if err != nil {
				t.Fatalf("yaml.Marshal: %v", err)
			}
			got := carrierTokenSet(extractRawPrefetchCarrier(m, raw))
			if len(got) != len(tc.wantTok) {
				t.Fatalf("extracted %d tokens %v, want %d %v", len(got), got, len(tc.wantTok), tc.wantTok)
			}
			for _, w := range tc.wantTok {
				if _, ok := got[w]; !ok {
					t.Fatalf("missing expected token %q; got=%v", w, got)
				}
			}
		})
	}
}

// TestExtractRawPrefetchCarrier_RandomParityWithCollectMockTokens generates
// 500 seeded random mocks mixing URL path segments, URL queries, form bodies,
// JSON bodies (including ENC:-shaped JSON keys), XML bodies, SQL text, HTTP
// headers, gRPC text, legacy StdEncoding tokens, and invalid stray ENC: text,
// marshals each to YAML, and asserts extractRawPrefetchCarrier matches the
// reference collectMockTokens set on every mock.
func TestExtractRawPrefetchCarrier_RandomParityWithCollectMockTokens(t *testing.T) {
	rng := rand.New(rand.NewSource(20261230))
	typeTags := []string{"string", "number", "boolean", "null", ""}
	suffixSegs := []string{"orders", "api", "v2/items", "profile.json", "check?a=1"}

	for i := 0; i < 500; i++ {
		keyID := fmt.Sprintf("key_%d", rng.Intn(5))
		tag := typeTags[rng.Intn(len(typeTags))]
		newTok := func() string {
			if rng.Intn(6) == 0 {
				return makeValidStdLegacyToken(rng, keyID, 28+rng.Intn(40))
			}
			return makeValidRawURLToken(rng, tag, keyID, 28+rng.Intn(40))
		}

		var rawURL string
		switch rng.Intn(5) {
		case 0:
			segTok := makeValidRawURLToken(rng, tag, keyID, 28+rng.Intn(32))
			rawURL = fmt.Sprintf("http://svc.local/v1/sessions/%s/%s", segTok, suffixSegs[rng.Intn(len(suffixSegs))])
		case 1:
			qTok := newTok()
			rawURL = fmt.Sprintf("http://svc.local/v1/items?auth=%s&page=%d", url.QueryEscape(qTok), i)
		case 2:
			segTok := makeValidRawURLToken(rng, tag, keyID, 28+rng.Intn(24))
			qTok := makeValidRawURLToken(rng, tag, keyID, 28+rng.Intn(24))
			rawURL = fmt.Sprintf("http://svc.local/u/%s/orders?sig=%s&mode=fast", segTok, url.QueryEscape(qTok))
		case 3:
			rawURL = fmt.Sprintf("http://svc.local/v1/plain/%d?note=ENC:not_a_token", i)
		default:
			rawURL = fmt.Sprintf("http://svc.local/v1/items/%d", i)
		}

		hdr := map[string]string{"X-Req-ID": fmt.Sprintf("req-%d", i)}
		if rng.Intn(2) == 0 {
			hdr["X-Secret"] = newTok()
		}

		var body string
		switch rng.Intn(6) {
		case 0: // JSON with encrypted values + an ENC:-shaped JSON key that must be skipped
			encKey := makeValidRawURLToken(rng, "string", "k_key", 32)
			obj := map[string]interface{}{
				"secret": newTok(),
				"nested": []interface{}{newTok(), "ENC:short:bad"},
				encKey:   "value-under-enc-key",
			}
			b, _ := json.Marshal(obj)
			body = string(b)
		case 1: // URL-encoded form body
			body = fmt.Sprintf("grant_type=client_credentials&client_secret=%s&scope=read", url.QueryEscape(newTok()))
		case 2: // XML body
			body = fmt.Sprintf("<envelope><token>%s</token><note>ENC:bogus</note><sig>%s</sig></envelope>", newTok(), newTok())
		case 3: // SQL text body
			body = fmt.Sprintf("INSERT INTO audit(id, secret, note) VALUES (%d, '%s', 'ENC:foo:bar')", i, newTok())
		case 4: // Whole-body single token
			body = newTok()
		default: // Plain text without secrets
			body = fmt.Sprintf("plain payload %d ENC:invalid:short", i)
		}

		m := &Mock{
			Name: fmt.Sprintf("rand-parity-%03d", i),
			Kind: HTTP,
			Spec: MockSpec{
				HTTPReq: &HTTPReq{
					Method: "POST",
					URL:    rawURL,
					Header: hdr,
					Body:   body,
				},
				HTTPResp: &HTTPResp{
					StatusCode: 200,
					Header:     map[string]string{"X-Resp-Tok": newTok()},
					Body:       fmt.Sprintf(`{"ok":true,"echo":"%s"}`, newTok()),
				},
			},
		}
		if rng.Intn(4) == 0 {
			m.Spec.GRPCReq = &GrpcReq{
				Headers: GrpcHeaders{OrdinaryHeaders: map[string]string{"authorization": newTok()}},
				Body:    GrpcLengthPrefixedMessage{DecodedData: "secret=" + newTok() + ";ok=1"},
			}
		}

		rawYAML, err := yaml.Marshal(m)
		if err != nil {
			t.Fatalf("seed %d yaml.Marshal: %v", i, err)
		}
		want := collectReferenceTokens(m)
		got := carrierTokenSet(extractRawPrefetchCarrier(m, rawYAML))

		for tok := range want {
			if _, ok := got[tok]; !ok {
				t.Fatalf("mock %d (%s): raw scan MISSED token %q\nurl=%s\nbody=%s\ngot=%v", i, m.Name, tok, rawURL, body, got)
			}
		}
		for tok := range got {
			if _, ok := want[tok]; !ok {
				t.Fatalf("mock %d (%s): raw scan emitted unexpected token %q\nurl=%s\nbody=%s\nwant=%v", i, m.Name, tok, rawURL, body, want)
			}
		}
	}
}

// TestExtractRawPrefetchCarrier_RandomBase64BinaryParity generates 500 seeded
// random binary Generic (Redis-style) mocks with 1..4 encrypted tokens at
// random byte offsets (exercising all three base64 alignment phases), plus
// invalid stray ENC: text and arbitrary binary framing bytes, marshals each to
// YAML, and verifies extractBase64RawPrefetchCarrier matches the independent
// refFindEncTokenRuns reference with zero YAML-decode fallback needed.
func TestExtractRawPrefetchCarrier_RandomBase64BinaryParity(t *testing.T) {
	rng := rand.New(rand.NewSource(20261231))
	typeTags := []string{"string", "number", "boolean", "null", ""}

	randBytes := func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			// Avoid accidentally colliding with a base64 token continuation byte
			// right before/after delimiters by mixing control/delimiter bytes.
			b[i] = byte(rng.Intn(32))
		}
		return b
	}

	buildBinPayload := func(nToks int, padMod3 int) []byte {
		var buf []byte
		// Force exact alignment offset (0, 1, or 2 mod 3) before first token so
		// all three base64 prefixes (RU5DO / VOQz / FTkM6) are exercised.
		prefixLen := 9 + padMod3
		buf = append(buf, randBytes(prefixLen)...)
		for j := 0; j < nToks; j++ {
			keyID := fmt.Sprintf("rk_%d", rng.Intn(4))
			tag := typeTags[rng.Intn(len(typeTags))]
			var tok string
			if rng.Intn(5) == 0 {
				tok = makeValidStdLegacyToken(rng, keyID, 28+rng.Intn(36))
			} else {
				tok = makeValidRawURLToken(rng, tag, keyID, 28+rng.Intn(36))
			}
			buf = append(buf, '$')
			buf = append(buf, []byte(tok)...)
			buf = append(buf, '\r', '\n')
			if rng.Intn(2) == 0 {
				buf = append(buf, []byte("ENC:short:noise\r\n")...)
			}
			buf = append(buf, randBytes(3+rng.Intn(25))...)
		}
		return buf
	}

	var scratch []byte
	for i := 0; i < 500; i++ {
		reqRaw := buildBinPayload(1+rng.Intn(3), i%3)
		respRaw := buildBinPayload(1+rng.Intn(2), (i+1)%3)
		reqB64 := base64.StdEncoding.EncodeToString(reqRaw)
		respB64 := base64.StdEncoding.EncodeToString(respRaw)

		m := &Mock{
			Name: fmt.Sprintf("rand-b64-bin-%03d", i),
			Kind: GENERIC,
			Spec: MockSpec{
				GenericRequests: []Payload{
					{Origin: FromClient, Message: []OutputBinary{{Type: "binary", Data: reqB64}}},
				},
				GenericResponses: []Payload{
					{Origin: FromServer, Message: []OutputBinary{{Type: "binary", Data: respB64}}},
				},
			},
		}

		rawYAML, err := yaml.Marshal(m)
		if err != nil {
			t.Fatalf("seed %d yaml.Marshal: %v", i, err)
		}

		want := make(map[string]struct{})
		for _, bin := range [][]byte{reqRaw, respRaw} {
			s := string(bin)
			for _, r := range refFindEncTokenRuns(s) {
				tok := s[r[0]:r[1]]
				if isValidRefEncToken(tok) {
					want[tok] = struct{}{}
				}
			}
		}

		if !isBase64EncProtocol(m.Kind) || !rawHasBase64EncMarker(rawYAML) {
			t.Fatalf("binary mock %d (%s): rawHasBase64EncMarker=false (want true)", i, m.Name)
		}
		if !rawNeedsDecodeForTokenPrefetch(rawYAML, &scratch) {
			t.Fatalf("binary mock %d (%s): rawNeedsDecodeForTokenPrefetch=false (want true)", i, m.Name)
		}
		got, _ := runSqueezePrefetch(t, m.Kind, m.Name, rawYAML)
		for tok := range want {
			if _, ok := got[tok]; !ok {
				t.Fatalf("binary mock %d (%s): squeeze prefetch MISSED token %q; got=%v", i, m.Name, tok, got)
			}
		}
		for tok := range got {
			if !isValidRefEncToken(tok) {
				continue
			}
			if _, ok := want[tok]; !ok {
				t.Fatalf("binary mock %d (%s): squeeze prefetch emitted unexpected token %q; want=%v", i, m.Name, tok, want)
			}
		}
	}
}

func wrapBase64Width(s string, width int) string {
	var b strings.Builder
	for i := 0; i < len(s); i += width {
		end := i + width
		if end > len(s) {
			end = len(s)
		}
		if i > 0 {
			b.WriteString("\n          ")
		}
		b.WriteString(s[i:end])
	}
	return b.String()
}

// TestExtractBase64RawPrefetchCarrier_WrappedMultilineFallsBackToDecode proves
// that wrapped/multiline base64 (widths 60/64/72/76/80 and !!binary) never
// silently drops a second token by returning ok=true on a partial first line;
// it signals fallback to decode() so Pass 1 prefetches every token in 1 batch.
func TestExtractBase64RawPrefetchCarrier_WrappedMultilineFallsBackToDecode(t *testing.T) {
	tok1 := "ENC:string:k1:" + base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	tok2 := "ENC:string:k1:" + base64.RawURLEncoding.EncodeToString([]byte("fedcba9876543210fedcba9876543210"))
	tok1s := "ENC:string:k1:" + base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef0123456789ab"))
	tok2s := "ENC:string:k1:" + base64.RawURLEncoding.EncodeToString([]byte("fedcba9876543210fedcba987654"))
	stub := &Mock{Version: V1Beta1, Kind: GENERIC, Name: "wrapped-b64"}

	for _, width := range []int{60, 64, 72, 76, 80} {
		t.Run(fmt.Sprintf("caseA_single_plus_wrapped_w%d", width), func(t *testing.T) {
			f1 := base64.StdEncoding.EncodeToString([]byte("req=" + tok1))
			f2 := wrapBase64Width(base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", 55)+tok2)), width)
			raw := []byte("kind: Generic\nspec:\n  genericRequests:\n    - message:\n        - data: " + f1 + "\n  genericResponses:\n    - message:\n        - data: >-\n          " + f2 + "\n")
			var scratch []byte
			if !rawNeedsDecodeForTokenPrefetch(raw, &scratch) {
				t.Fatalf("width=%d: rawNeedsDecodeForTokenPrefetch=false, want true", width)
			}
		})

		t.Run(fmt.Sprintf("caseB_single_wrapped_two_tokens_w%d", width), func(t *testing.T) {
			fB := wrapBase64Width(base64.StdEncoding.EncodeToString([]byte(tok1s+" "+tok2s)), width)
			raw := []byte("kind: Generic\nspec:\n  genericRequests:\n    - message:\n        - data: >-\n          " + fB + "\n")
			var scratch []byte
			if !rawNeedsDecodeForTokenPrefetch(raw, &scratch) {
				t.Fatalf("width=%d: rawNeedsDecodeForTokenPrefetch=false, want true", width)
			}
		})

		t.Run(fmt.Sprintf("caseC_wrapped_only_split_marker_w%d", width), func(t *testing.T) {
			fC := wrapBase64Width(base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", 55)+tok2)), width)
			raw := []byte("kind: Generic\nspec:\n  genericResponses:\n    - message:\n        - data: >-\n          " + fC + "\n")
			var scratch []byte
			if !rawNeedsDecodeForTokenPrefetch(raw, &scratch) {
				t.Fatalf("width=%d: rawNeedsDecodeForTokenPrefetch=false, want true", width)
			}
		})
	}

	t.Run("yaml_binary_tag_fallback", func(t *testing.T) {
		var scratch []byte
		// Multiline !!binary block scalars with tokens must trigger decode fallback.
		fWrapped := wrapBase64Width(base64.StdEncoding.EncodeToString([]byte("x"+tok1)), 12)
		rawMulti := []byte("kind: Generic\nspec:\n  genericRequests:\n    - message:\n        - data: !!binary |\n            " + fWrapped + "\n")
		if !rawNeedsDecodeForTokenPrefetch(rawMulti, &scratch) {
			t.Fatal("expected multiline !!binary block to trigger decode fallback")
		}
		// Single-line !!binary with token triggers whole-message decode at all 3 alignments;
		// single-line !!binary without token skips extra decode.
		for align, pad := range []string{"", "x", "xx"} {
			f := base64.StdEncoding.EncodeToString([]byte(pad + tok1))
			rawSingle := []byte("kind: Generic\nspec:\n  genericRequests:\n    - message:\n        - data: !!binary " + f + "\n")
			if !rawNeedsDecodeForTokenPrefetch(rawSingle, &scratch) {
				t.Fatalf("align=%d: single-line !!binary with token returned false, want true", align)
			}
		}
		plain := base64.StdEncoding.EncodeToString([]byte("plain-no-token-payload"))
		rawPlain := []byte("kind: Generic\nspec:\n  genericRequests:\n    - message:\n        - data: !!binary " + plain + "\n")
		if rawNeedsDecodeForTokenPrefetch(rawPlain, &scratch) {
			t.Fatal("plain single-line !!binary without token unexpectedly triggered decode")
		}
		_ = stub
	})

	t.Run("b64_scratch_capped_at_1MiB", func(t *testing.T) {
		// >1 MiB single-line base64 payload must not permanently grow scratch.
		big := make([]byte, maxKeptSqueezeScratchBytes+4096)
		copy(big[32:], []byte("$"+tok1+"\r\n"))
		raw := []byte("kind: Generic\nspec:\n  genericRequests:\n    - message:\n        - data: " + base64.StdEncoding.EncodeToString(big) + "\n          type: binary\n")
		var scratch []byte
		if !rawNeedsDecodeForTokenPrefetch(raw, &scratch) {
			t.Fatal("expected >1 MiB base64 payload with token to return true")
		}
		if cap(scratch) > maxKeptSqueezeScratchBytes {
			t.Fatalf("scratch retained %d bytes > cap %d", cap(scratch), maxKeptSqueezeScratchBytes)
		}
	})
}
