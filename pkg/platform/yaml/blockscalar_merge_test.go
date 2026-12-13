package yaml

import (
	"bytes"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	yamlLib "gopkg.in/yaml.v3"
)

func TestEncodeNodeQuotesMergeScalarsForRoundTrip(t *testing.T) {
	type payload struct {
		URLParams map[string]string `yaml:"url_params,omitempty"`
		Header    map[string]string `yaml:"header,omitempty"`
		Body      string            `yaml:"body,omitempty"`
	}

	cases := []struct {
		name string
		in   payload
	}{
		{
			name: "map key literal merge token (rt-059 shape)",
			in: payload{
				URLParams: map[string]string{"<<": "shift-val", "normal": "ok"},
			},
		},
		{
			name: "map value and body literal merge token",
			in: payload{
				Header: map[string]string{"X-Merge": "<<"},
				Body:   "<<",
			},
		},
		{
			name: "literal merge token alongside block-scalar-unsafe string",
			in: payload{
				URLParams: map[string]string{"<<": "shift-val"},
				Header:    map[string]string{"X-Merge": "<<", "X-Unsafe": "line1\x00\nline2"},
				Body:      "a\r\nb",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var specNode yamlLib.Node
			if err := EncodeNode(&specNode, tc.in); err != nil {
				t.Fatalf("EncodeNode: %v", err)
			}

			doc := &NetworkTrafficDoc{
				Version: models.GetVersion(),
				Kind:    models.HTTP,
				Name:    "test-merge",
				Spec:    specNode,
			}

			raw, err := MarshalDoc(FormatYAML, doc)
			if err != nil {
				t.Fatalf("MarshalDoc: %v", err)
			}
			text := string(raw)
			if strings.Contains(text, "!!merge") {
				t.Fatalf("emitted YAML must not carry !!merge tag:\n%s", text)
			}
			if _, ok := tc.in.URLParams["<<"]; ok && !strings.Contains(text, `"<<":`) {
				t.Fatalf("expected double-quoted merge key in YAML:\n%s", text)
			}
			if tc.in.Body == "<<" && !strings.Contains(text, `body: "<<"`) {
				t.Fatalf("expected double-quoted merge value in YAML:\n%s", text)
			}

			// Verify EncodeDocTo and MarshalDocIndent also round-trip cleanly.
			var streamed bytes.Buffer
			if err := EncodeDocTo(&streamed, FormatYAML, doc); err != nil {
				t.Fatalf("EncodeDocTo: %v", err)
			}
			indented, err := MarshalDocIndent(FormatYAML, doc)
			if err != nil {
				t.Fatalf("MarshalDocIndent: %v", err)
			}

			for label, data := range map[string][]byte{
				"MarshalDoc":       raw,
				"MarshalDocIndent": indented,
				"EncodeDocTo":      streamed.Bytes(),
			} {
				parsed, err := UnmarshalDoc(FormatYAML, data)
				if err != nil {
					t.Fatalf("%s: UnmarshalDoc: %v\n%s", label, err, data)
				}
				var got payload
				if err := parsed.Spec.Decode(&got); err != nil {
					t.Fatalf("%s: Spec.Decode: %v\n%s", label, err, data)
				}
				if got.Body != tc.in.Body {
					t.Errorf("%s: body = %q, want %q", label, got.Body, tc.in.Body)
				}
				for k, want := range tc.in.URLParams {
					if got.URLParams[k] != want {
						t.Errorf("%s: url_params[%q] = %q, want %q", label, k, got.URLParams[k], want)
					}
				}
				for k, want := range tc.in.Header {
					if got.Header[k] != want {
						t.Errorf("%s: header[%q] = %q, want %q", label, k, got.Header[k], want)
					}
				}
			}
		})
	}
}

func TestMarshalGenericQuotesMergeScalars(t *testing.T) {
	in := map[string]any{
		"<<":     "literal-key",
		"header": map[string]string{"X-Op": "<<"},
	}
	if !HasMergeScalar(in) {
		t.Fatal("HasMergeScalar should detect literal << key/value")
	}
	raw, err := MarshalGeneric(FormatYAML, in)
	if err != nil {
		t.Fatalf("MarshalGeneric: %v", err)
	}
	if !strings.Contains(string(raw), `"<<":`) || !strings.Contains(string(raw), `X-Op: "<<"`) {
		t.Fatalf("expected double-quoted << scalars in MarshalGeneric output:\n%s", raw)
	}
	var out map[string]any
	if err := UnmarshalGeneric(FormatYAML, raw, &out); err != nil {
		t.Fatalf("UnmarshalGeneric: %v\n%s", err, raw)
	}
	if out["<<"] != "literal-key" {
		t.Fatalf("out[<<] = %v, want literal-key", out["<<"])
	}
}
