package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.keploy.io/server/v3/pkg/platform/safeyaml"
	"gopkg.in/yaml.v3"
)

// maxValidateConfigBytes mirrors loader.MaxConfigBytes: validate
// reads with the same bound the loader applies, via safeyaml
// directly because importing config/loader from config would cycle
// (loader imports this package). Keep the two in step.
const maxValidateConfigBytes = 1 << 20

// ValidateConfigFile checks one keploy.yml against the generated
// schema (GenerateSchema): unknown keys (additionalProperties:
// false on every object) and type mismatches are reported with
// their YAML paths. It is a static check — the loader itself
// tolerates unknown keys at runtime, so this is the gate CI and
// editors use, not a second loader.
func ValidateConfigFile(path string) error {
	// Bounded read, same as the loader's: keploy.yml in an untrusted
	// checkout can be a symlink to /dev/zero or a FIFO, and an
	// unbounded read would exhaust memory or block forever.
	data, err := safeyaml.ReadFile(path, maxValidateConfigBytes)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, safeyaml.StripPath(err))
	}
	var instance any
	if err := yaml.Unmarshal(data, &instance); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	// YAML mappings with non-string keys (e.g. numeric port keys in
	// replaceWith) decode as map[any]any; JSON Schema objects are
	// string-keyed, so normalize (detecting stringification
	// collisions) before validating.
	instance, err = normalizeYAMLKeys(instance)
	if err != nil {
		return fmt.Errorf("invalid %s: %w", path, err)
	}
	schemaJSON, err := GenerateSchema()
	if err != nil {
		return fmt.Errorf("generate config schema: %w", err)
	}
	var schemaDoc any
	if err := json.Unmarshal(schemaJSON, &schemaDoc); err != nil {
		return fmt.Errorf("decode generated schema: %w", err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("keploy.schema.json", schemaDoc); err != nil {
		return fmt.Errorf("register config schema: %w", err)
	}
	sch, err := compiler.Compile("keploy.schema.json")
	if err != nil {
		return fmt.Errorf("compile config schema: %w", err)
	}
	if verr := sch.Validate(instance); verr != nil {
		var ve *jsonschema.ValidationError
		if errors.As(verr, &ve) {
			// The library's own rendering: one indented tree of
			// instance locations with the failing keyword and
			// expectation per cause.
			return fmt.Errorf("invalid %s:\n%s", path, indentLines(ve.Error()))
		}
		return fmt.Errorf("invalid %s: %w", path, verr)
	}
	return nil
}

// normalizeYAMLKeys rewrites decoded YAML mappings with non-string
// keys (map[any]any from yaml.v3) into map[string]any, stringifying
// scalar keys the way YAML-to-JSON conversion does. Two distinct
// keys stringifying alike (8080 and "8080") are a collision the
// caller must hear about, not a silent overwrite.
func normalizeYAMLKeys(v any) (any, error) {
	switch t := v.(type) {
	case map[string]any:
		for k, elem := range t {
			normalized, err := normalizeYAMLKeys(elem)
			if err != nil {
				return nil, err
			}
			t[k] = normalized
		}
		return t, nil
	case map[any]any:
		out := make(map[string]any, len(t))
		for k, elem := range t {
			ks, err := stringifyYAMLKey(k)
			if err != nil {
				return nil, err
			}
			if _, dup := out[ks]; dup {
				return nil, fmt.Errorf("mapping keys collide after stringification: %q", ks)
			}
			normalized, err := normalizeYAMLKeys(elem)
			if err != nil {
				return nil, err
			}
			out[ks] = normalized
		}
		return out, nil
	case []any:
		for i, elem := range t {
			normalized, err := normalizeYAMLKeys(elem)
			if err != nil {
				return nil, err
			}
			t[i] = normalized
		}
		return t, nil
	default:
		return v, nil
	}
}

func stringifyYAMLKey(k any) (string, error) {
	switch key := k.(type) {
	case string:
		return key, nil
	case int, int64, uint64, bool:
		return fmt.Sprint(key), nil
	default:
		return "", fmt.Errorf("unsupported mapping key type %T (want a scalar)", k)
	}
}

func indentLines(s string) string {
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = "  " + lines[i]
	}
	return strings.Join(lines, "\n")
}
