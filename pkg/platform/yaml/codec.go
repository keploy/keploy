package yaml

import (
	"encoding/json"
	"fmt"
	"io"

	"go.keploy.io/server/v3/pkg/models"
	yamlLib "gopkg.in/yaml.v3"
)

// Format represents the serialization format for test data files.
type Format string

const (
	FormatYAML Format = "yaml"
	FormatJSON Format = "json"
)

// ParseFormat parses a string into a Format, defaulting to YAML.
func ParseFormat(s string) Format {
	switch s {
	case "json", "JSON":
		return FormatJSON
	default:
		return FormatYAML
	}
}

// FileExtension returns the file extension (without dot) for the format.
func (f Format) FileExtension() string {
	switch f {
	case FormatJSON:
		return "json"
	default:
		return "yaml"
	}
}

// otherFormat returns the other supported format. Used by the *Any helpers
// to implement "prefer configured format, fall back to the other" so replay
// keeps working when StorageFormat differs from the format existing files
// were recorded in.
func otherFormat(f Format) Format {
	if f == FormatJSON {
		return FormatYAML
	}
	return FormatJSON
}

// NetworkTrafficDocJSON is the JSON-friendly version of NetworkTrafficDoc.
// It uses json.RawMessage instead of yaml.Node for the polymorphic Spec field.
type NetworkTrafficDocJSON struct {
	Version      models.Version      `json:"version"`
	Kind         models.Kind         `json:"kind"`
	Name         string              `json:"name"`
	Spec         json.RawMessage     `json:"spec"`
	Async        *models.AsyncMeta   `json:"async,omitempty"`
	Noise        *DocNoise           `json:"noise,omitempty"`
	LastUpdated  *models.LastUpdated `json:"last_updated,omitempty"`
	Curl         string              `json:"curl,omitempty"`
	ConnectionID string              `json:"connectionId,omitempty"`
	Start        string              `json:"start,omitempty"`

	Variables models.MockVariables `json:"variables,omitempty"`

	// Clocks is NetworkTrafficDoc.Clocks.
	Clocks map[string]models.ClockOffset `json:"clocks,omitempty"`

	// Authored is NetworkTrafficDoc.Authored.
	Authored *models.Authored `json:"authored,omitempty"`

	// Real is NetworkTrafficDoc.Real.
	Real []string `json:"real,omitempty"`

	// Origin is NetworkTrafficDoc.Origin.
	Origin *models.Origin `json:"origin,omitempty"`
}

// DocToJSON converts a NetworkTrafficDoc to its JSON-friendly representation
// with a json.RawMessage spec. Exported so callers that want to stream the
// encoded document (e.g. json.NewEncoder(w).Encode(jsonDoc)) can do so without
// re-allocating a []byte.
func DocToJSON(doc *NetworkTrafficDoc) (*NetworkTrafficDocJSON, error) {
	var specData any
	if err := doc.Spec.Decode(&specData); err != nil {
		return nil, fmt.Errorf("failed to decode yaml.Node spec for JSON conversion: %w", err)
	}
	specBytes, err := json.Marshal(specData)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal spec to JSON: %w", err)
	}
	return &NetworkTrafficDocJSON{
		Version:      doc.Version,
		Kind:         doc.Kind,
		Name:         doc.Name,
		Spec:         specBytes,
		Async:        doc.Async,
		Noise:        doc.Noise,
		LastUpdated:  doc.LastUpdated,
		Curl:         doc.Curl,
		ConnectionID: doc.ConnectionID,
		Start:        doc.Start,
		Variables:    doc.Variables,
		Clocks:       doc.Clocks,
		Real:         doc.Real,
		Authored:     doc.Authored,
		Origin:       doc.Origin,
	}, nil
}

// prepareYAMLValue returns a yaml.Node built via EncodeQuoted when v holds any
// scalar that yaml.v3 would emit without round-tripping (unsafe block scalars,
// "<<" merge keys, or "=" value keys), and returns v unchanged otherwise.
func prepareYAMLValue(v any) (any, error) {
	if NeedsQuoting(v) {
		return EncodeQuoted(v)
	}
	return v, nil
}

// marshalYAMLSafe marshals v as YAML, routing through EncodeQuoted when v holds
// any scalar that yaml.v3 would emit without round-tripping.
func marshalYAMLSafe(v any) ([]byte, error) {
	v, err := prepareYAMLValue(v)
	if err != nil {
		return nil, err
	}
	return yamlLib.Marshal(v)
}

// MarshalDoc serializes a NetworkTrafficDoc to bytes in the specified format.
// For YAML, it marshals the doc directly (using yaml.Node for Spec).
// For JSON, it converts yaml.Node Spec to json.RawMessage via a round-trip.
func MarshalDoc(format Format, doc *NetworkTrafficDoc) ([]byte, error) {
	switch format {
	case FormatJSON:
		jsonDoc, err := DocToJSON(doc)
		if err != nil {
			return nil, err
		}
		return json.Marshal(jsonDoc)
	default:
		return marshalYAMLSafe(doc)
	}
}

// MarshalDocIndent is like MarshalDoc but produces indented output for JSON.
func MarshalDocIndent(format Format, doc *NetworkTrafficDoc) ([]byte, error) {
	switch format {
	case FormatJSON:
		jsonDoc, err := DocToJSON(doc)
		if err != nil {
			return nil, err
		}
		return json.MarshalIndent(jsonDoc, "", "  ")
	default:
		return marshalYAMLSafe(doc)
	}
}

// UnmarshalDoc deserializes bytes into a NetworkTrafficDoc from the specified format.
// For YAML, it unmarshals directly.
// For JSON, it unmarshals to NetworkTrafficDocJSON, then converts Spec to yaml.Node.
func UnmarshalDoc(format Format, data []byte) (*NetworkTrafficDoc, error) {
	switch format {
	case FormatJSON:
		var jsonDoc NetworkTrafficDocJSON
		if err := json.Unmarshal(data, &jsonDoc); err != nil {
			return nil, fmt.Errorf("failed to unmarshal JSON doc: %w", err)
		}
		return jsonDocToYamlDoc(&jsonDoc)
	default:
		var doc NetworkTrafficDoc
		if err := yamlLib.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("failed to unmarshal YAML doc: %w", err)
		}
		return &doc, nil
	}
}

// jsonDocToYamlDoc converts a NetworkTrafficDocJSON to NetworkTrafficDoc
// by converting the json.RawMessage Spec to a yaml.Node.
func jsonDocToYamlDoc(jsonDoc *NetworkTrafficDocJSON) (*NetworkTrafficDoc, error) {
	doc := &NetworkTrafficDoc{
		Version:      jsonDoc.Version,
		Kind:         jsonDoc.Kind,
		Name:         jsonDoc.Name,
		Async:        jsonDoc.Async,
		Noise:        jsonDoc.Noise,
		LastUpdated:  jsonDoc.LastUpdated,
		Curl:         jsonDoc.Curl,
		ConnectionID: jsonDoc.ConnectionID,
		Start:        jsonDoc.Start,
		Variables:    jsonDoc.Variables,
		Clocks:       jsonDoc.Clocks,
		Real:         jsonDoc.Real,
		Authored:     jsonDoc.Authored,
		Origin:       jsonDoc.Origin,
	}

	// Convert json.RawMessage to a generic interface, then encode into yaml.Node
	if len(jsonDoc.Spec) > 0 {
		var specData any
		if err := json.Unmarshal(jsonDoc.Spec, &specData); err != nil {
			return nil, fmt.Errorf("failed to unmarshal JSON spec: %w", err)
		}
		if err := EncodeNode(&doc.Spec, specData); err != nil {
			return nil, fmt.Errorf("failed to encode spec into yaml.Node: %w", err)
		}
	}

	return doc, nil
}

// EncodeDocTo streams a NetworkTrafficDoc to w in the specified format.
//   - For JSON: writes a single compact JSON object followed by '\n' (NDJSON).
//   - For YAML: writes a single YAML document (no trailing document separator);
//     caller is responsible for writing the `---\n` separator between documents.
//
// Streaming avoids a full []byte allocation for each document.
func EncodeDocTo(w io.Writer, format Format, doc *NetworkTrafficDoc) error {
	switch format {
	case FormatJSON:
		jsonDoc, err := DocToJSON(doc)
		if err != nil {
			return err
		}
		// json.Encoder.Encode appends a trailing '\n', which is NDJSON-compatible.
		return json.NewEncoder(w).Encode(jsonDoc)
	default:
		v, err := prepareYAMLValue(doc)
		if err != nil {
			return err
		}
		enc := yamlLib.NewEncoder(w)
		if err := enc.Encode(v); err != nil {
			_ = enc.Close()
			return err
		}
		return enc.Close()
	}
}

// MarshalGeneric serializes any value to bytes in the specified format.
func MarshalGeneric(format Format, v any) ([]byte, error) {
	switch format {
	case FormatJSON:
		return json.MarshalIndent(v, "", "  ")
	default:
		return marshalYAMLSafe(v)
	}
}

// UnmarshalGeneric deserializes bytes into v using the specified format.
func UnmarshalGeneric(format Format, data []byte, v any) error {
	switch format {
	case FormatJSON:
		return json.Unmarshal(data, v)
	default:
		return yamlLib.Unmarshal(data, v)
	}
}
