package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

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
// schema (GenerateSchema): unknown keys on struct-shaped objects
// and type mismatches are reported with their YAML paths (maps
// with user-defined keys — selectedTests, port replacements —
// validate their values instead). It is a static check — the
// loader itself tolerates unknown keys at runtime, so this is the
// gate CI and editors use, not a second loader. Two rule sets the
// schema cannot express are checked against the Config types
// directly: duration strings must parse, and numeric map keys
// must fit their destination width.
func ValidateConfigFile(path string) error {
	// Bounded read, same as the loader's: keploy.yml in an untrusted
	// checkout can be a symlink to /dev/zero or a FIFO, and an
	// unbounded read would exhaust memory or block forever.
	data, err := safeyaml.ReadFile(path, maxValidateConfigBytes)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, safeyaml.StripPath(err))
	}
	// One document, decoded as a node tree first so duplicate keys
	// are caught on RESOLVED values (8080 and 0x1f90 are the same
	// key though yaml.v3's own duplicate check compares written
	// spellings) before any map collapsing can hide them.
	node, instance, err := decodeSingleDocument(data)
	if err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	if err := checkDuplicateKeys(node, ""); err != nil {
		return fmt.Errorf("invalid %s: %w", path, err)
	}
	// YAML mappings with non-string keys (e.g. numeric port keys in
	// replaceWith) decode as map[any]any; JSON Schema objects are
	// string-keyed, so normalize (detecting stringification
	// collisions) before validating.
	instance, err = normalizeYAMLKeys(instance, "")
	if err != nil {
		return fmt.Errorf("invalid %s: %w", path, err)
	}
	if err := checkValueAgainstType(reflect.TypeOf(Config{}), instance, ""); err != nil {
		return fmt.Errorf("invalid %s: %w", path, err)
	}
	schema, err := compileConfigSchema()
	if err != nil {
		return err
	}
	if verr := schema.Validate(instance); verr != nil {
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

func compileConfigSchema() (*jsonschema.Schema, error) {
	schemaJSON, err := GenerateSchema()
	if err != nil {
		return nil, fmt.Errorf("generate config schema: %w", err)
	}
	schemaDoc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schemaJSON))
	if err != nil {
		return nil, fmt.Errorf("decode generated schema: %w", err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("keploy.schema.json", schemaDoc); err != nil {
		return nil, fmt.Errorf("register config schema: %w", err)
	}
	sch, err := compiler.Compile("keploy.schema.json")
	if err != nil {
		return nil, fmt.Errorf("compile config schema: %w", err)
	}
	return sch, nil
}

// decodeSingleDocument decodes exactly one YAML document: a second
// document (even a junk one the first-document-only Unmarshal would
// never look at) is an error, as is any trailing parse failure.
// Trailing comments/blank lines are fine (EOF).
func decodeSingleDocument(data []byte) (*yaml.Node, any, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var node yaml.Node
	if err := dec.Decode(&node); err != nil {
		return nil, nil, err
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, nil, fmt.Errorf("multiple YAML documents (only the first is keploy.yml)")
		}
		return nil, nil, err
	}
	var instance any
	if err := node.Decode(&instance); err != nil {
		return nil, nil, err
	}
	return &node, instance, nil
}

// checkDuplicateKeys walks a YAML node tree rejecting mappings
// whose keys collide AFTER resolution (0x1f90 vs 8080, "8080" vs
// 8080). Merge keys (<<) are recursed into but not counted: YAML
// merge semantics intentionally re-declare keys.
func checkDuplicateKeys(n *yaml.Node, path string) error {
	switch n.Kind {
	case yaml.DocumentNode:
		for _, c := range n.Content {
			if err := checkDuplicateKeys(c, path); err != nil {
				return err
			}
		}
	case yaml.MappingNode:
		seen := map[string]int{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			kn, vn := n.Content[i], n.Content[i+1]
			if kn.Tag != "!!merge" {
				var kv any
				if err := kn.Decode(&kv); err == nil {
					if ks, serr := stringifyYAMLKey(kv); serr == nil {
						if first, dup := seen[ks]; dup {
							return fmt.Errorf("%s: duplicate key %q (lines %d and %d)", path, ks, first, kn.Line)
						}
						seen[ks] = kn.Line
					}
				}
			}
			if err := checkDuplicateKeys(vn, joinPath(path, keyString(kn))); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		for i, c := range n.Content {
			if err := checkDuplicateKeys(c, fmt.Sprintf("%s/%d", path, i)); err != nil {
				return err
			}
		}
	case yaml.AliasNode:
		if n.Alias != nil {
			return checkDuplicateKeys(n.Alias, path)
		}
	}
	return nil
}

func keyString(n *yaml.Node) string {
	var kv any
	if err := n.Decode(&kv); err == nil {
		if ks, err := stringifyYAMLKey(kv); err == nil {
			return ks
		}
	}
	return n.Value
}

func joinPath(path, key string) string {
	if path == "" {
		return "/" + key
	}
	return path + "/" + key
}

// normalizeYAMLKeys rewrites decoded YAML mappings with non-string
// keys (map[any]any from yaml.v3) into map[string]any, stringifying
// scalar keys the way YAML-to-JSON conversion does. Two distinct
// keys stringifying alike (8080 and "8080") are a collision the
// caller must hear about, not a silent overwrite. Non-finite
// numbers (.nan/.inf) are rejected: JSON Schema has no spelling
// for them and the runtime rejects them.
func normalizeYAMLKeys(v any, path string) (any, error) {
	switch t := v.(type) {
	case map[string]any:
		for k, elem := range t {
			normalized, err := normalizeYAMLKeys(elem, joinPath(path, k))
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
				return nil, fmt.Errorf("%s: mapping keys collide after stringification: %q", path, ks)
			}
			normalized, err := normalizeYAMLKeys(elem, joinPath(path, ks))
			if err != nil {
				return nil, err
			}
			out[ks] = normalized
		}
		return out, nil
	case []any:
		for i, elem := range t {
			normalized, err := normalizeYAMLKeys(elem, fmt.Sprintf("%s/%d", path, i))
			if err != nil {
				return nil, err
			}
			t[i] = normalized
		}
		return t, nil
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return nil, fmt.Errorf("%s: non-finite number %v is not a valid config value", path, t)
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

// checkValueAgainstType applies the rules JSON Schema cannot
// express, walking the normalized instance against the Config
// types: duration strings must time.ParseDuration, and numeric
// map keys must fit their destination width. Schema type errors
// are left to the schema pass; this walk only fires on values the
// schema already accepted structurally (it no-ops on mismatches).
func checkValueAgainstType(t reflect.Type, v any, path string) error {
	if t == durationType {
		switch val := v.(type) {
		case string:
			if _, err := time.ParseDuration(val); err != nil {
				return fmt.Errorf("%s: invalid duration %q: %w", path, val, err)
			}
		case uint64:
			// The runtime converts through int64 nanoseconds; a
			// larger positive wraps negative there.
			if val > math.MaxInt64 {
				return fmt.Errorf("%s: integer duration %d overflows time.Duration (int64 nanoseconds)", path, val)
			}
		case float64:
			// YAML non-integer numerics land here; the schema
			// pass rejects them for integer duration fields, but
			// a float that overflowed int64 range must not slip
			// the walk either.
			if val > math.MaxInt64 || val < math.MinInt64 {
				return fmt.Errorf("%s: duration %v overflows time.Duration (int64 nanoseconds)", path, val)
			}
		}
		return nil
	}
	switch t.Kind() {
	case reflect.Pointer:
		if v == nil {
			return nil
		}
		return checkValueAgainstType(t.Elem(), v, path)
	case reflect.Struct:
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		return checkStructFields(t, m, path)
	case reflect.Map:
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		if err := checkNumericKeys(t.Key(), m, path); err != nil {
			return err
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if err := checkValueAgainstType(t.Elem(), m[k], joinPath(path, k)); err != nil {
				return err
			}
		}
		return nil
	case reflect.Slice, reflect.Array:
		items, ok := v.([]any)
		if !ok {
			return nil
		}
		for i, elem := range items {
			if err := checkValueAgainstType(t.Elem(), elem, fmt.Sprintf("%s/%d", path, i)); err != nil {
				return err
			}
		}
		return nil
	}
	return nil
}

func checkStructFields(t reflect.Type, m map[string]any, path string) error {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.PkgPath != "" && !f.Anonymous {
			continue
		}
		name, skip := yamlFieldName(f)
		if skip {
			continue
		}
		if f.Anonymous && name == "" {
			et := f.Type
			for et.Kind() == reflect.Pointer {
				et = et.Elem()
			}
			if et.Kind() == reflect.Struct {
				if err := checkStructFields(et, m, path); err != nil {
					return err
				}
				continue
			}
		}
		if name == "" {
			name = strings.ToLower(f.Name[:1]) + f.Name[1:]
		}
		child, present := m[name]
		if !present {
			continue
		}
		if err := checkValueAgainstType(f.Type, child, joinPath(path, name)); err != nil {
			return err
		}
	}
	return nil
}

// checkNumericKeys verifies every key of a numeric-keyed map
// parses at the destination key type's width — with the runtime
// decoder's rules, not decimal ones: keys parse base 0 (so
// "0x1f90" is 8080, octal-looking "010" is 8, and "080" is an
// error), and two spellings converting to the same key collide.
func checkNumericKeys(keyType reflect.Type, m map[string]any, path string) error {
	var bits int
	signed := false
	switch keyType.Kind() {
	case reflect.Int8:
		bits, signed = 8, true
	case reflect.Uint8:
		bits = 8
	case reflect.Int16:
		bits, signed = 16, true
	case reflect.Uint16:
		bits = 16
	case reflect.Int32:
		bits, signed = 32, true
	case reflect.Uint32:
		bits = 32
	case reflect.Int64:
		bits, signed = 64, true
	case reflect.Uint64:
		bits = 64
	case reflect.Int:
		bits, signed = 0, true // arch-sized: strconv default
	case reflect.Uint:
		bits = 0
	default:
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	seen := map[string]string{}
	for _, k := range keys {
		canonical, err := parseNumericKey(k, signed, bits)
		if err != nil {
			return fmt.Errorf("%s: key %q does not fit %s", path, k, keyType)
		}
		if prev, dup := seen[canonical]; dup {
			return fmt.Errorf("%s: keys %q and %q convert to the same %s key %s", path, prev, k, keyType, canonical)
		}
		seen[canonical] = k
	}
	return nil
}

// parseNumericKey converts a stringified YAML key back to its
// numeric value under the runtime decoder's base-0 rules,
// returning the canonical decimal spelling for collision checks.
func parseNumericKey(k string, signed bool, bits int) (string, error) {
	if signed {
		v, err := strconv.ParseInt(k, 0, bits)
		if err != nil {
			return "", err
		}
		return strconv.FormatInt(v, 10), nil
	}
	v, err := strconv.ParseUint(k, 0, bits)
	if err != nil {
		return "", err
	}
	return strconv.FormatUint(v, 10), nil
}

func indentLines(s string) string {
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = "  " + lines[i]
	}
	return strings.Join(lines, "\n")
}
