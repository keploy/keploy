package models

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type r3MirrorRawSource struct {
	raw     []byte
	isJSON  bool
	decode  func([]byte) (*Mock, error)
	mut     PayloadMutator
	bp      PayloadBatchPrefetcher
	decHits int
}

var (
	_ PayloadSource              = (*r3MirrorRawSource)(nil)
	_ RawPayloadStreamSource     = (*r3MirrorRawSource)(nil)
	_ StreamPayloadSource        = (*r3MirrorRawSource)(nil)
	_ BatchPayloadPrefetchSource = (*r3MirrorRawSource)(nil)
)

func (s *r3MirrorRawSource) decodeRaw() (*Mock, error) {
	s.decHits++
	if s.decode != nil {
		return s.decode(s.raw)
	}
	var m Mock
	if s.isJSON {
		if err := json.Unmarshal(s.raw, &m); err != nil {
			return nil, err
		}
		return &m, nil
	}
	if err := yaml.Unmarshal(s.raw, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

func (s *r3MirrorRawSource) LoadPayload(_ context.Context, _ PayloadAt) (*Mock, error) {
	return s.decodeRaw()
}

func (s *r3MirrorRawSource) SetPayloadMutator(mut PayloadMutator) { s.mut = mut }
func (s *r3MirrorRawSource) PayloadMutator() PayloadMutator       { return s.mut }

func (s *r3MirrorRawSource) SetBatchPayloadPrefetcher(bp PayloadBatchPrefetcher) { s.bp = bp }
func (s *r3MirrorRawSource) BatchPayloadPrefetcher() PayloadBatchPrefetcher      { return s.bp }

func (s *r3MirrorRawSource) StreamRawPayloads(_ context.Context, ats []PayloadAt, yield func(idx int, raw []byte, decode func() (*Mock, error)) error) error {
	for i := range ats {
		if err := yield(i, s.raw, s.decodeRaw); err != nil {
			return err
		}
	}
	return nil
}

func (s *r3MirrorRawSource) StreamPayloads(_ context.Context, ats []PayloadAt, _ int, yield func(startIdx int, loaded []*Mock) error) error {
	for i := range ats {
		m, err := s.decodeRaw()
		if err != nil {
			return err
		}
		if err := yield(i, []*Mock{m}); err != nil {
			return err
		}
	}
	return nil
}

func collectPrefetchTokensFromMock(m *Mock) map[string]struct{} {
	got := make(map[string]struct{})
	addFromText := func(s string) {
		for _, span := range refFindEncTokenRuns(s) {
			got[s[span[0]:span[1]]] = struct{}{}
		}
	}
	if m == nil {
		return got
	}
	if m.Spec.HTTPReq != nil {
		for _, v := range m.Spec.HTTPReq.Header {
			addFromText(v)
		}
		if m.Spec.HTTPReq.URL != "" {
			if unesc, err := url.QueryUnescape(m.Spec.HTTPReq.URL); err == nil {
				addFromText(unesc)
			}
			addFromText(m.Spec.HTTPReq.URL)
		}
	}
	scanGeneric := func(items []Payload) {
		for _, item := range items {
			for _, msg := range item.Message {
				if msg.Data == "" {
					continue
				}
				addFromText(msg.Data)
				if dec, err := base64.StdEncoding.DecodeString(msg.Data); err == nil {
					addFromText(string(dec))
				}
			}
		}
	}
	scanGeneric(m.Spec.GenericRequests)
	scanGeneric(m.Spec.GenericResponses)
	return got
}

func wrapWithSep(s string, width int, sep string) string {
	var b strings.Builder
	for i := 0; i < len(s); i += width {
		end := i + width
		if end > len(s) {
			end = len(s)
		}
		if i > 0 {
			b.WriteString(sep)
		}
		b.WriteString(s[i:end])
	}
	return b.String()
}

// TestMockPayload_B1_B2 reproduces the two remaining raw-scan
// prefetch blockers on real YAML/JSON documents through ForEachPayload:
//   - B1: escaped-newline wrapped base64 (CRLF via yaml.Marshal, LF via
//     json.Marshal, YAML double-quoted backslash-LF, short <16-char wrapped
//     lines, and canonical verbatim YAML binary tag) silently drops tok2.
//   - B2: percent-encoded URL scanner advances i=end across multiple %2F/%20
//     separated tokens (silently dropping tok2) and drops tok1 when a trailing
//     bare '%' causes url.QueryUnescape to fail.
func TestMockPayload_B1_B2(t *testing.T) {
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

	t.Run("B1a_yaml_crlf_wrapped_b64_two_tokens", func(t *testing.T) {
		plain := tok1s + "   " + tok2s
		wrapped := wrapWithSep(base64.StdEncoding.EncodeToString([]byte(plain)), 76, "\r\n")
		doc := &Mock{
			Version: V1Beta1,
			Kind:    GENERIC,
			Name:    "b1a-yaml-crlf",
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

	t.Run("B1b_json_lf_wrapped_b64_two_tokens", func(t *testing.T) {
		plain := tok1s + "   " + tok2s
		wrapped := wrapWithSep(base64.StdEncoding.EncodeToString([]byte(plain)), 76, "\n")
		doc := &Mock{
			Version: V1Beta1,
			Kind:    GENERIC,
			Name:    "b1b-json-lf",
			Spec: MockSpec{
				GenericRequests: []Payload{{
					Origin:  FromClient,
					Message: []OutputBinary{{Type: "binary", Data: wrapped}},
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
		assertHasAll(t, collectPrefetchTokensFromMock(&checkMock), tok1s, tok2s)
		got := runPrefetch(t, GENERIC, doc.Name, raw, true)
		assertHasAll(t, got, tok1s, tok2s)
	})

	t.Run("B1c_yaml_escaped_backslash_lf_split_marker", func(t *testing.T) {
		f1 := base64.StdEncoding.EncodeToString([]byte("req=" + tok1))
		f2Full := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", 55) + tok2))
		f2Escaped := f2Full[:76] + "\\\n          " + f2Full[76:]
		raw := []byte(
			"version: api.keploy.io/v1beta1\n" +
				"kind: Generic\n" +
				"name: b1c-backslash-lf\n" +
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
				"          data: \"" + f2Escaped + "\"\n",
		)
		var checkMock Mock
		if err := yaml.Unmarshal(raw, &checkMock); err != nil {
			t.Fatalf("fixture yaml.Unmarshal: %v", err)
		}
		assertHasAll(t, collectPrefetchTokensFromMock(&checkMock), tok1, tok2)
		got := runPrefetch(t, GENERIC, "b1c-backslash-lf", raw, false)
		assertHasAll(t, got, tok1, tok2)
	})

	t.Run("B1d_short_wrapped_lines_under_16_chars", func(t *testing.T) {
		f1 := base64.StdEncoding.EncodeToString([]byte("req=" + tok1))
		f2Short := wrapWithSep(base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", 55)+tok2)), 12, "\n            ")
		raw := []byte(
			"version: api.keploy.io/v1beta1\n" +
				"kind: Generic\n" +
				"name: b1d-short-wrap\n" +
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
				"            " + f2Short + "\n",
		)
		var checkMock Mock
		if err := yaml.Unmarshal(raw, &checkMock); err != nil {
			t.Fatalf("fixture yaml.Unmarshal: %v", err)
		}
		assertHasAll(t, collectPrefetchTokensFromMock(&checkMock), tok1, tok2)
		got := runPrefetch(t, GENERIC, "b1d-short-wrap", raw, false)
		assertHasAll(t, got, tok1, tok2)
	})

	t.Run("B1e_canonical_yaml_binary_tag_fallback", func(t *testing.T) {
		f := base64.StdEncoding.EncodeToString([]byte(tok1))
		raw := []byte(
			"kind: Generic\n" +
				"spec:\n" +
				"  genericRequests:\n" +
				"    - message:\n" +
				"        - data: !<tag:yaml.org,2002:binary> " + f + "\n",
		)
		var scratch []byte
		if !rawNeedsDecodeForTokenPrefetch(raw, &scratch) {
			t.Fatal("canonical !<tag:yaml.org,2002:binary> tag must trigger decode fallback")
		}
	})

	pctTok1 := "ENC:string:k_prod:" + strings.Repeat("A", 40)
	pctTok2 := "ENC:string:k_prod:" + strings.Repeat("B", 40)

	t.Run("B2a_two_pct2F_separated_tokens_in_url", func(t *testing.T) {
		rawURL := "http://svc.internal/v1/sessions%2F" + url.QueryEscape(pctTok1) + "%2F" + url.QueryEscape(pctTok2) + "%2Fapi"
		doc := &Mock{
			Version: V1Beta1,
			Kind:    HTTP,
			Name:    "b2a-two-pct2f",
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

	t.Run("B2b_two_pct20_separated_tokens_in_query", func(t *testing.T) {
		rawURL := "http://svc.internal/search?q=" + url.QueryEscape(pctTok1) + "%20" + url.QueryEscape(pctTok2)
		doc := &Mock{
			Version: V1Beta1,
			Kind:    HTTP,
			Name:    "b2b-two-pct20",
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

	t.Run("B2c_pct_encoded_token_with_trailing_stray_percent", func(t *testing.T) {
		rawURL := "http://svc.internal/search?q=" + url.QueryEscape(pctTok1) + "%20100%"
		doc := &Mock{
			Version: V1Beta1,
			Kind:    HTTP,
			Name:    "b2c-stray-percent",
			Spec:    MockSpec{HTTPReq: &HTTPReq{Method: "GET", URL: rawURL}},
		}
		raw, err := yaml.Marshal(doc)
		if err != nil {
			t.Fatalf("yaml.Marshal: %v", err)
		}
		direct := carrierTokenSet(extractRawPrefetchCarrier(doc, raw))
		assertHasAll(t, direct, pctTok1)
		got := runPrefetch(t, HTTP, doc.Name, raw, false)
		assertHasAll(t, got, pctTok1)
	})
}
