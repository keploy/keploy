package models

import (
	"bytes"
	"encoding/gob"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	yamlLib "gopkg.in/yaml.v3"
)

func TestPostgresV3CopyOutPayload_MarshalYAMLUsesBinaryTag(t *testing.T) {
	orig := PostgresV3CopyOutPayload{
		OverallFormat:     1,
		ColumnFormatCodes: []uint16{0, 1},
		Data: [][]byte{
			[]byte("1\talpha\n"),
			{0x00, 0xFF, 0xFE, 0x01, 'z'},
			{},
		},
	}

	for _, tc := range []struct {
		name string
		val  any
	}{
		{name: "value", val: orig},
		{name: "pointer", val: &orig},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := yamlLib.Marshal(tc.val)
			if err != nil {
				t.Fatalf("yaml.Marshal: %v", err)
			}
			text := string(raw)
			if !strings.Contains(text, "!!binary") {
				t.Fatalf("expected !!binary tag in marshaled YAML, got:\n%s", text)
			}

			var doc yamlLib.Node
			if err := yamlLib.Unmarshal(raw, &doc); err != nil {
				t.Fatalf("yaml.Unmarshal to node: %v", err)
			}
			if len(doc.Content) != 1 || doc.Content[0].Kind != yamlLib.MappingNode {
				t.Fatalf("expected root mapping node, got:\n%s", text)
			}
			var dataNode *yamlLib.Node
			m := doc.Content[0]
			for i := 0; i+1 < len(m.Content); i += 2 {
				if m.Content[i].Value == "data" {
					dataNode = m.Content[i+1]
					break
				}
			}
			if dataNode == nil || dataNode.Kind != yamlLib.SequenceNode {
				t.Fatalf("expected data sequence node, got:\n%s", text)
			}
			if len(dataNode.Content) != len(orig.Data) {
				t.Fatalf("data node count = %d, want %d", len(dataNode.Content), len(orig.Data))
			}
			for i, elem := range dataNode.Content {
				if elem.Kind != yamlLib.ScalarNode || elem.Tag != "!!binary" {
					t.Fatalf("data[%d]: kind=%d tag=%q, want ScalarNode with !!binary (yaml:\n%s)", i, elem.Kind, elem.Tag, text)
				}
			}

			var decoded PostgresV3CopyOutPayload
			if err := yamlLib.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("yaml.Unmarshal: %v", err)
			}
			if decoded.OverallFormat != orig.OverallFormat {
				t.Fatalf("OverallFormat = %d, want %d", decoded.OverallFormat, orig.OverallFormat)
			}
			if !reflect.DeepEqual(decoded.ColumnFormatCodes, orig.ColumnFormatCodes) {
				t.Fatalf("ColumnFormatCodes = %v, want %v", decoded.ColumnFormatCodes, orig.ColumnFormatCodes)
			}
			if len(decoded.Data) != len(orig.Data) {
				t.Fatalf("len(Data) = %d, want %d", len(decoded.Data), len(orig.Data))
			}
			for i := range orig.Data {
				if !bytes.Equal(decoded.Data[i], orig.Data[i]) {
					t.Fatalf("Data[%d] = %x, want %x", i, decoded.Data[i], orig.Data[i])
				}
			}
		})
	}
}

func TestPostgresV3CopyOutPayload_UnmarshalYAML_LegacyAndBinaryForms(t *testing.T) {
	t.Run("legacy_integer_sequence", func(t *testing.T) {
		const legacyYAML = `overallFormat: 1
columnFormatCodes:
  - 1
  - 0
data:
  - - 0
    - 255
    - 104
    - 105
  - []
  - [65, 66, 67]
`
		var got PostgresV3CopyOutPayload
		if err := yamlLib.Unmarshal([]byte(legacyYAML), &got); err != nil {
			t.Fatalf("Unmarshal legacy YAML: %v", err)
		}
		if got.OverallFormat != 1 {
			t.Fatalf("OverallFormat = %d, want 1", got.OverallFormat)
		}
		if !reflect.DeepEqual(got.ColumnFormatCodes, []uint16{1, 0}) {
			t.Fatalf("ColumnFormatCodes = %v, want [1 0]", got.ColumnFormatCodes)
		}
		want := [][]byte{{0x00, 0xFF, 'h', 'i'}, {}, []byte("ABC")}
		if len(got.Data) != len(want) {
			t.Fatalf("len(Data) = %d, want %d", len(got.Data), len(want))
		}
		for i := range want {
			if !bytes.Equal(got.Data[i], want[i]) {
				t.Fatalf("Data[%d] = %x, want %x", i, got.Data[i], want[i])
			}
		}
	})

	t.Run("folded_multiline_binary_and_mixed", func(t *testing.T) {
		const mixedYAML = `overallFormat: 0
data:
  - !!binary >-
    SGVs
    bG8g
    V29y
    bGQK
  - [1, 2, 3]
  - !!binary ""
  - null
`
		var got PostgresV3CopyOutPayload
		if err := yamlLib.Unmarshal([]byte(mixedYAML), &got); err != nil {
			t.Fatalf("Unmarshal mixed YAML: %v", err)
		}
		if len(got.Data) != 4 {
			t.Fatalf("len(Data) = %d, want 4", len(got.Data))
		}
		if !bytes.Equal(got.Data[0], []byte("Hello World\n")) {
			t.Fatalf("Data[0] = %q, want %q", got.Data[0], "Hello World\n")
		}
		if !bytes.Equal(got.Data[1], []byte{1, 2, 3}) {
			t.Fatalf("Data[1] = %x, want 010203", got.Data[1])
		}
		if got.Data[2] == nil || len(got.Data[2]) != 0 {
			t.Fatalf("Data[2] = %#v, want non-nil empty slice", got.Data[2])
		}
		if got.Data[3] != nil {
			t.Fatalf("Data[3] = %#v, want nil", got.Data[3])
		}
	})

	t.Run("yaml_alias_chunk_and_null_alias", func(t *testing.T) {
		const aliasYAML = `overallFormat: 0
data:
  - &c0 !!binary YWJj
  - *c0
`
		var got PostgresV3CopyOutPayload
		if err := yamlLib.Unmarshal([]byte(aliasYAML), &got); err != nil {
			t.Fatalf("Unmarshal alias YAML: %v", err)
		}
		if len(got.Data) != 2 || !bytes.Equal(got.Data[0], []byte("abc")) || !bytes.Equal(got.Data[1], []byte("abc")) {
			t.Fatalf("unexpected alias decode: %#v", got.Data)
		}

		const nullAliasYAML = `anchor: &nilval null
payload:
  overallFormat: 0
  data: *nilval
`
		var wrapper struct {
			Payload PostgresV3CopyOutPayload `yaml:"payload"`
		}
		if err := yamlLib.Unmarshal([]byte(nullAliasYAML), &wrapper); err != nil {
			t.Fatalf("Unmarshal alias-to-null YAML: %v", err)
		}
		if wrapper.Payload.Data != nil {
			t.Fatalf("expected nil Data on alias-to-null, got %#v", wrapper.Payload.Data)
		}
	})

	t.Run("empty_and_null", func(t *testing.T) {
		orig := PostgresV3CopyOutPayload{OverallFormat: 0}
		raw, err := yamlLib.Marshal(&orig)
		if err != nil {
			t.Fatalf("Marshal empty: %v", err)
		}
		if strings.Contains(string(raw), "data:") {
			t.Fatalf("expected data to be omitted when empty, got:\n%s", raw)
		}
		var got PostgresV3CopyOutPayload
		if err := yamlLib.Unmarshal([]byte("overallFormat: 0\ndata: null\n"), &got); err != nil {
			t.Fatalf("Unmarshal null data: %v", err)
		}
		if got.Data != nil {
			t.Fatalf("expected nil Data on null YAML, got %#v", got.Data)
		}
	})

	t.Run("invalid_inputs_rejected", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			doc  string
		}{
			{name: "bad_base64", doc: "overallFormat: 0\ndata:\n  - !!binary \"not*valid*base64!\"\n"},
			{name: "non_sequence_data", doc: "overallFormat: 0\ndata: {a: 1}\n"},
			{name: "mapping_chunk", doc: "overallFormat: 0\ndata:\n  - {a: 1}\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var got PostgresV3CopyOutPayload
				if err := yamlLib.Unmarshal([]byte(tc.doc), &got); err == nil {
					t.Fatalf("expected error for %s, got %#v", tc.name, got)
				}
			})
		}
	})
}

func TestPostgresV3CopyOutPayload_YAMLSizeRatioBound(t *testing.T) {
	// 16,000 COPY OUT rows of ~38 bytes each (~608 KiB raw).
	// Legacy integer-sequence encoding expands this to ~18.5 MiB (~31x);
	// !!binary base64 stays within ~1.4x (base64 is 4/3 plus per-line prefix).
	const rows = 16000
	chunks := make([][]byte, rows)
	rawBytes := 0
	for i := 0; i < rows; i++ {
		row := []byte(fmt.Sprintf("%08d\tpayload-row-content-%08d\n", i, i))
		chunks[i] = row
		rawBytes += len(row)
	}
	payload := &PostgresV3CopyOutPayload{
		OverallFormat:     0,
		ColumnFormatCodes: []uint16{0, 0},
		Data:              chunks,
	}

	encoded, err := yamlLib.Marshal(payload)
	if err != nil {
		t.Fatalf("yaml.Marshal 16k rows: %v", err)
	}
	// Base64 of 37-38 B is 52 B + 15 B ("    - !!binary ") = ~67 B (~1.75x at 38 B rows),
	// and well below 2.0x (vs 31x for integer sequences). For 512 B chunks it is <= 1.4x.
	if len(encoded) > rawBytes*2 {
		t.Fatalf("YAML size %d exceeds 2x raw bytes %d (ratio %.2fx)", len(encoded), rawBytes, float64(len(encoded))/float64(rawBytes))
	}

	// Larger 1 KiB chunks (realistic PG CopyData buffers) must stay <= 1.4x.
	bigChunks := make([][]byte, 512)
	bigRaw := 0
	for i := range bigChunks {
		b := bytes.Repeat([]byte{byte(i), 0x00, 0xFF, 'k'}, 256)
		bigChunks[i] = b
		bigRaw += len(b)
	}
	bigEncoded, err := yamlLib.Marshal(&PostgresV3CopyOutPayload{Data: bigChunks})
	if err != nil {
		t.Fatalf("yaml.Marshal 512x1KiB: %v", err)
	}
	if float64(len(bigEncoded)) > float64(bigRaw)*1.4 {
		t.Fatalf("1KiB-chunk YAML size %d exceeds 1.4x raw bytes %d (ratio %.2fx)", len(bigEncoded), bigRaw, float64(len(bigEncoded))/float64(bigRaw))
	}

	var decoded PostgresV3CopyOutPayload
	if err := yamlLib.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("yaml.Unmarshal 16k rows: %v", err)
	}
	if len(decoded.Data) != rows {
		t.Fatalf("decoded rows = %d, want %d", len(decoded.Data), rows)
	}
	for i := 0; i < rows; i++ {
		if !bytes.Equal(decoded.Data[i], chunks[i]) {
			t.Fatalf("row %d mismatch after round-trip", i)
		}
	}
}

func TestPostgresV3CopyOutPayload_JSONAndGobUnchanged(t *testing.T) {
	orig := PostgresV3CopyOutPayload{
		OverallFormat:     1,
		ColumnFormatCodes: []uint16{1, 0},
		Data:              [][]byte{{0x00, 0x01, 0xFF}, []byte("row\n")},
	}

	jb, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var fromJSON PostgresV3CopyOutPayload
	if err := json.Unmarshal(jb, &fromJSON); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if !reflect.DeepEqual(fromJSON, orig) {
		t.Fatalf("JSON round-trip mismatch: got %#v, want %#v", fromJSON, orig)
	}

	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(orig); err != nil {
		t.Fatalf("gob.Encode: %v", err)
	}
	var fromGob PostgresV3CopyOutPayload
	if err := gob.NewDecoder(&buf).Decode(&fromGob); err != nil {
		t.Fatalf("gob.Decode: %v", err)
	}
	if !reflect.DeepEqual(fromGob, orig) {
		t.Fatalf("gob round-trip mismatch: got %#v, want %#v", fromGob, orig)
	}
}
