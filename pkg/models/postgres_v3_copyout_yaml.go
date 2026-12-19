package models

import (
	"encoding/base64"
	"fmt"

	yamlLib "gopkg.in/yaml.v3"
)

// copyOutChunks is a YAML-only view of PostgresV3CopyOutPayload.Data.
// yaml.v3 encodes Go []byte as a sequence of decimal integers (one YAML
// node per byte, ~31x larger on disk and ~18x heavier to decode). This
// wrapper writes each CopyData chunk as a single !!binary base64 scalar
// and reads back either !!binary scalars or legacy integer sequences so
// existing mocks.yaml files keep loading without migration.
type copyOutChunks [][]byte

func (c copyOutChunks) MarshalYAML() (any, error) {
	if len(c) == 0 {
		return nil, nil
	}
	seq := &yamlLib.Node{
		Kind:    yamlLib.SequenceNode,
		Tag:     "!!seq",
		Content: make([]*yamlLib.Node, len(c)),
	}
	for i, chunk := range c {
		seq.Content[i] = &yamlLib.Node{
			Kind:  yamlLib.ScalarNode,
			Tag:   "!!binary",
			Value: base64.StdEncoding.EncodeToString(chunk),
		}
	}
	return seq, nil
}

func (c *copyOutChunks) UnmarshalYAML(value *yamlLib.Node) error {
	if value == nil {
		*c = nil
		return nil
	}
	for value.Kind == yamlLib.AliasNode && value.Alias != nil {
		value = value.Alias
	}
	if value.Tag == "!!null" {
		*c = nil
		return nil
	}
	if value.Kind != yamlLib.SequenceNode {
		return fmt.Errorf("postgres v3 copyOut data: expected YAML sequence, got kind %d", value.Kind)
	}
	out := make([][]byte, 0, len(value.Content))
	for i, elem := range value.Content {
		for elem.Kind == yamlLib.AliasNode && elem.Alias != nil {
			elem = elem.Alias
		}
		switch elem.Kind {
		case yamlLib.ScalarNode:
			if elem.Tag == "!!null" {
				out = append(out, nil)
				continue
			}
			raw, err := base64.StdEncoding.DecodeString(stripBase64Whitespace(elem.Value))
			if err != nil {
				return fmt.Errorf("postgres v3 copyOut data[%d]: decode base64: %w", i, err)
			}
			out = append(out, raw)
		case yamlLib.SequenceNode:
			// Legacy format: yaml.v3 encoded each []byte as an integer sequence.
			var legacy []byte
			if err := elem.Decode(&legacy); err != nil {
				return fmt.Errorf("postgres v3 copyOut data[%d]: decode legacy byte sequence: %w", i, err)
			}
			out = append(out, legacy)
		default:
			return fmt.Errorf("postgres v3 copyOut data[%d]: unexpected YAML node kind %d", i, elem.Kind)
		}
	}
	*c = out
	return nil
}

// MarshalYAML encodes PostgresV3CopyOutPayload with !!binary base64
// scalars for Data chunks. Field types on the struct remain unchanged so
// JSON, BSON, gob, and all Go callers continue working without changes.
func (p PostgresV3CopyOutPayload) MarshalYAML() (any, error) {
	type alias struct {
		OverallFormat     byte          `yaml:"overallFormat"`
		ColumnFormatCodes []uint16      `yaml:"columnFormatCodes,omitempty"`
		Data              copyOutChunks `yaml:"data,omitempty"`
	}
	return alias{
		OverallFormat:     p.OverallFormat,
		ColumnFormatCodes: p.ColumnFormatCodes,
		Data:              copyOutChunks(p.Data),
	}, nil
}

// UnmarshalYAML decodes PostgresV3CopyOutPayload from either the !!binary
// scalar form or the legacy integer-sequence form for Data chunks.
func (p *PostgresV3CopyOutPayload) UnmarshalYAML(value *yamlLib.Node) error {
	if value == nil {
		*p = PostgresV3CopyOutPayload{}
		return nil
	}
	for value.Kind == yamlLib.AliasNode && value.Alias != nil {
		value = value.Alias
	}
	if value.Tag == "!!null" {
		*p = PostgresV3CopyOutPayload{}
		return nil
	}
	type alias struct {
		OverallFormat     byte          `yaml:"overallFormat"`
		ColumnFormatCodes []uint16      `yaml:"columnFormatCodes,omitempty"`
		Data              copyOutChunks `yaml:"data,omitempty"`
	}
	var a alias
	if err := value.Decode(&a); err != nil {
		return err
	}
	p.OverallFormat = a.OverallFormat
	p.ColumnFormatCodes = a.ColumnFormatCodes
	p.Data = [][]byte(a.Data)
	return nil
}
