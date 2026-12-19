package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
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

// maxValidateDepth bounds instance walks: a recursive YAML alias
// decodes to a cyclic Go value, and an unbounded walk would stack
// -overflow instead of returning an error.
const maxValidateDepth = 100

// maxValidateMappingEntries bounds mapping work BEFORE the
// instance is decoded into Go maps: yaml.v3's node decode compares
// every key pair in a mapping (quadratic), so a shallow file with
// tens of thousands of distinct keys under the byte limit would
// burn minutes in decode before any later check could stop it.
// The node-tree walks are linear; refuse past this many pairs
// (a hand-written keploy.yml has hundreds).
const maxValidateMappingEntries = 10000

// ValidateConfigFile checks one keploy.yml against the generated
// schema (GenerateSchema): unknown keys on struct-shaped objects
// and type mismatches are reported with their YAML paths (maps
// with user-defined keys — selectedTests, port replacements —
// validate their values instead). It is a static check — the
// loader itself tolerates unknown keys at runtime, so this is the
// gate CI and editors use, not a second loader. Rules JSON Schema
// cannot express are checked against the Config types directly:
// duration strings must parse, numeric map keys must fit their
// destination width under the runtime decoder's base-0 rules,
// dotted user keys must not appear where viper would split them,
// and float spellings must not round into a different integer.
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
	mappingBudget := maxValidateMappingEntries
	if err := checkDuplicateKeys(node, "", &mappingBudget); err != nil {
		return fmt.Errorf("invalid %s: %w", path, err)
	}
	if err := checkFloatPrecision(node, ""); err != nil {
		return fmt.Errorf("invalid %s: %w", path, err)
	}
	// Canonicalize keys against the destination types (struct
	// field spellings resolved within their own struct; viper-style
	// lowercasing for user map keys outside test.globalNoise),
	// then stringify numeric keys for the string-keyed schema.
	instance, err = canonicalizeKeys(reflect.TypeOf(Config{}), instance, "", false, 0)
	if err != nil {
		return fmt.Errorf("invalid %s: %w", path, err)
	}
	instance, err = normalizeYAMLKeys(instance, "", 0)
	if err != nil {
		return fmt.Errorf("invalid %s: %w", path, err)
	}
	if err := checkValueAgainstType(reflect.TypeOf(Config{}), instance, "", false, false, 0); err != nil {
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

// checkDuplicateKeys walks the PHYSICAL YAML tree rejecting
// mappings whose keys collide AFTER resolution (0x1f90 vs 8080,
// "8080" vs 8080), and enforcing the mapping-entry budget before
// any quadratic decode work. Alias nodes are not followed: an
// anchor's definition is checked where it appears, and a recursive
// alias in a shadowed merge value must not send the walk around
// in a circle (the decoder itself skips overridden merge values,
// and the depth-bounded instance walks bound the rest). Merge
// keys (<<) are recursed into but not counted: YAML merge
// semantics intentionally re-declare keys.
func checkDuplicateKeys(n *yaml.Node, path string, budget *int) error {
	switch n.Kind {
	case yaml.DocumentNode:
		for _, c := range n.Content {
			if err := checkDuplicateKeys(c, path, budget); err != nil {
				return err
			}
		}
	case yaml.MappingNode:
		seen := map[string]int{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			*budget--
			if *budget < 0 {
				return fmt.Errorf("%s: too many mapping entries (over %d); refusing to decode further", path, maxValidateMappingEntries)
			}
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
			if err := checkDuplicateKeys(vn, joinPath(path, keyString(kn)), budget); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		for i, c := range n.Content {
			if err := checkDuplicateKeys(c, fmt.Sprintf("%s/%d", path, i), budget); err != nil {
				return err
			}
		}
	case yaml.AliasNode:
		// Deliberately not followed (see doc comment).
		return nil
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

// checkFloatPrecision rejects float spellings that YAML decoding
// rounds to a DIFFERENT integer: 65535.000000000001 decodes to the
// float64 65535, which then passes integer bounds it should fail.
// The written scalar text is compared exactly (big.Float at high
// precision, digit separators stripped — the decoder removes them
// too) against its float64 rounding; non-integral floats (80.5, 0.1)
// are untouched. Anchored/merged scalars are checked where they
// are written, which rejects the file regardless of destination.
func checkFloatPrecision(n *yaml.Node, path string) error {
	switch n.Kind {
	case yaml.DocumentNode:
		for _, c := range n.Content {
			if err := checkFloatPrecision(c, path); err != nil {
				return err
			}
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			if err := checkFloatPrecision(n.Content[i+1], joinPath(path, keyString(n.Content[i]))); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		for i, c := range n.Content {
			if err := checkFloatPrecision(c, fmt.Sprintf("%s/%d", path, i)); err != nil {
				return err
			}
		}
	case yaml.ScalarNode:
		if n.Tag != "!!float" {
			return nil
		}
		text := strings.ReplaceAll(n.Value, "_", "")
		bf, _, err := big.ParseFloat(text, 10, 256, big.ToNearestEven)
		if err != nil || bf == nil {
			return nil // schema/type pass owns unparseable spellings (.nan/.inf are rejected in normalize)
		}
		fv, _ := bf.Float64()
		if fv != math.Trunc(fv) || math.IsInf(fv, 0) || math.IsNaN(fv) {
			return nil
		}
		if new(big.Float).SetPrec(256).SetFloat64(fv).Cmp(bf) != 0 {
			return fmt.Errorf("%s: numeric value %s rounds to %v as a float64; write the exact value", path, n.Value, fv)
		}
	}
	return nil
}

// canonicalizeKeys renames instance mapping keys against the
// destination types, mirroring how the runtime loader resolves
// them: struct fields match case-insensitively and take their
// declared YAML spelling WITHIN their own struct (Record's
// opportunisticTlsIntercept vs Agent's opportunisticTLSIntercept
// stay distinct); user map keys lowercase outside
// test.globalNoise (viper parity) and keep their spelling inside
// it. Non-string keys are left for normalizeYAMLKeys to stringify.
// Collisions after renaming are errors, never silent overwrites.
func canonicalizeKeys(t reflect.Type, v any, path string, inGlobalNoise bool, depth int) (any, error) {
	if depth > maxValidateDepth {
		return nil, fmt.Errorf("%s: nesting exceeds %d levels (recursive YAML alias?)", path, maxValidateDepth)
	}
	if t == nil {
		return canonicalizeUntyped(v, path, inGlobalNoise, depth)
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Struct:
		m, _, ok := stringKeyedMap(v)
		if !ok {
			return v, nil
		}
		fields := structFieldIndex(t)
		out := make(map[string]any, len(m))
		for k, elem := range m {
			canonical, fieldType := k, reflect.Type(nil)
			if f, found := fields[strings.ToLower(k)]; found {
				canonical, fieldType = f.name, f.typ
			} else if !inGlobalNoise {
				canonical = strings.ToLower(k)
			}
			if _, dup := out[canonical]; dup {
				return nil, fmt.Errorf("%s: keys collide after normalization: %q", path, canonical)
			}
			childGN := inGlobalNoise || strings.EqualFold(canonical, "globalNoise")
			normalized, err := canonicalizeKeysOrUntyped(fieldType, elem, joinPath(path, canonical), childGN, depth+1)
			if err != nil {
				return nil, err
			}
			out[canonical] = normalized
		}
		return out, nil
	case reflect.Map:
		m, _, isStrMap := stringKeyedMap(v)
		if !isStrMap {
			// Mixed/non-string keys: stringification is
			// normalizeYAMLKeys' job; recurse values untyped.
			return canonicalizeUntyped(v, path, inGlobalNoise, depth)
		}
		out := make(map[string]any, len(m))
		for k, elem := range m {
			ck := k
			if !inGlobalNoise {
				ck = strings.ToLower(k)
			}
			if _, dup := out[ck]; dup {
				return nil, fmt.Errorf("%s: keys collide after normalization: %q", path, ck)
			}
			normalized, err := canonicalizeKeys(t.Elem(), elem, joinPath(path, ck), inGlobalNoise, depth+1)
			if err != nil {
				return nil, err
			}
			out[ck] = normalized
		}
		return out, nil
	case reflect.Slice, reflect.Array:
		items, ok := v.([]any)
		if !ok {
			return v, nil
		}
		for i, elem := range items {
			normalized, err := canonicalizeKeys(t.Elem(), elem, fmt.Sprintf("%s/%d", path, i), inGlobalNoise, depth+1)
			if err != nil {
				return nil, err
			}
			items[i] = normalized
		}
		return items, nil
	default:
		return v, nil
	}
}

func canonicalizeKeysOrUntyped(t reflect.Type, v any, path string, inGlobalNoise bool, depth int) (any, error) {
	if t == nil {
		return canonicalizeUntyped(v, path, inGlobalNoise, depth)
	}
	return canonicalizeKeys(t, v, path, inGlobalNoise, depth)
}

// canonicalizeUntyped lowercases mapping keys outside
// test.globalNoise where no destination type is known.
func canonicalizeUntyped(v any, path string, inGlobalNoise bool, depth int) (any, error) {
	if depth > maxValidateDepth {
		return nil, fmt.Errorf("%s: nesting exceeds %d levels (recursive YAML alias?)", path, maxValidateDepth)
	}
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, elem := range t {
			ck := k
			if !inGlobalNoise {
				ck = strings.ToLower(k)
			}
			if _, dup := out[ck]; dup {
				return nil, fmt.Errorf("%s: keys collide after normalization: %q", path, ck)
			}
			normalized, err := canonicalizeUntyped(elem, joinPath(path, ck), inGlobalNoise, depth+1)
			if err != nil {
				return nil, err
			}
			out[ck] = normalized
		}
		return out, nil
	case map[any]any:
		out := make(map[any]any, len(t))
		for k, elem := range t {
			if ks, ok := k.(string); ok {
				ck := ks
				if !inGlobalNoise {
					ck = strings.ToLower(ks)
				}
				normalized, err := canonicalizeUntyped(elem, joinPath(path, ck), inGlobalNoise, depth+1)
				if err != nil {
					return nil, err
				}
				out[ck] = normalized
				continue
			}
			normalized, err := canonicalizeUntyped(elem, joinPath(path, fmt.Sprint(k)), inGlobalNoise, depth+1)
			if err != nil {
				return nil, err
			}
			out[k] = normalized
		}
		return out, nil
	case []any:
		for i, elem := range t {
			normalized, err := canonicalizeUntyped(elem, fmt.Sprintf("%s/%d", path, i), inGlobalNoise, depth+1)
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

type structField struct {
	name string
	typ  reflect.Type
}

// structFieldIndex maps lowercased YAML field name -> declared
// field, for one struct type (embedded fields flattened the way
// the schema generator flattens them).
func structFieldIndex(t reflect.Type) map[string]structField {
	out := map[string]structField{}
	var walk func(rt reflect.Type)
	walk = func(rt reflect.Type) {
		for rt.Kind() == reflect.Pointer {
			rt = rt.Elem()
		}
		if rt.Kind() != reflect.Struct {
			return
		}
		for i := 0; i < rt.NumField(); i++ {
			f := rt.Field(i)
			if f.PkgPath != "" && !f.Anonymous {
				continue
			}
			name, skip := yamlFieldName(f)
			if skip {
				continue
			}
			if f.Anonymous && name == "" {
				walk(f.Type)
				continue
			}
			if name == "" {
				name = strings.ToLower(f.Name[:1]) + f.Name[1:]
			}
			if _, exists := out[strings.ToLower(name)]; !exists {
				out[strings.ToLower(name)] = structField{name: name, typ: f.Type}
			}
		}
	}
	walk(t)
	return out
}

// stringKeyedMap returns v as map[string]any when it already is
// one, or when every key of a map[any]any is a string.
func stringKeyedMap(v any) (map[string]any, bool, bool) {
	switch m := v.(type) {
	case map[string]any:
		return m, true, true
	case map[any]any:
		out := make(map[string]any, len(m))
		for k, elem := range m {
			ks, ok := k.(string)
			if !ok {
				return nil, false, false
			}
			out[ks] = elem
		}
		return out, true, true
	}
	return nil, false, false
}

// normalizeYAMLKeys rewrites decoded YAML mappings into
// map[string]any (stringifying scalar keys the way YAML-to-JSON
// conversion does; canonicalizeKeys already handled string-key
// casing). Collisions after stringification and non-finite
// numbers are errors. Depth bounds recursive-alias cycles.
func normalizeYAMLKeys(v any, path string, depth int) (any, error) {
	if depth > maxValidateDepth {
		return nil, fmt.Errorf("%s: nesting exceeds %d levels (recursive YAML alias?)", path, maxValidateDepth)
	}
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, elem := range t {
			normalized, err := normalizeYAMLKeys(elem, joinPath(path, k), depth+1)
			if err != nil {
				return nil, err
			}
			out[k] = normalized
		}
		return out, nil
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
			normalized, err := normalizeYAMLKeys(elem, joinPath(path, ks), depth+1)
			if err != nil {
				return nil, err
			}
			out[ks] = normalized
		}
		return out, nil
	case []any:
		for i, elem := range t {
			normalized, err := normalizeYAMLKeys(elem, fmt.Sprintf("%s/%d", path, i), depth+1)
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
// types: duration strings must time.ParseDuration (and integer
// durations must fit int64 nanoseconds), numeric map keys must
// fit their destination width under the runtime decoder's
// base-0 rules, and dotted user keys are rejected where viper
// would split them (maps outside sequences and outside
// test.globalNoise). Schema type errors are left to the schema
// pass; this walk only fires on values the schema already
// accepted structurally (it no-ops on mismatches).
func checkValueAgainstType(t reflect.Type, v any, path string, inGlobalNoise, inSequence bool, depth int) error {
	if depth > maxValidateDepth {
		return fmt.Errorf("%s: nesting exceeds %d levels (recursive YAML alias?)", path, maxValidateDepth)
	}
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
		return checkValueAgainstType(t.Elem(), v, path, inGlobalNoise, inSequence, depth)
	case reflect.Struct:
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		return checkStructFields(t, m, path, inGlobalNoise, inSequence, depth)
	case reflect.Map:
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		if err := checkNumericKeys(t.Key(), m, path); err != nil {
			return err
		}
		if !inGlobalNoise && !inSequence {
			if err := checkDottedKeys(m, path); err != nil {
				return err
			}
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if err := checkValueAgainstType(t.Elem(), m[k], joinPath(path, k), inGlobalNoise, inSequence, depth+1); err != nil {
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
			if err := checkValueAgainstType(t.Elem(), elem, fmt.Sprintf("%s/%d", path, i), inGlobalNoise, true, depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	return nil
}

func checkStructFields(t reflect.Type, m map[string]any, path string, inGlobalNoise, inSequence bool, depth int) error {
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
				if err := checkStructFields(et, m, path, inGlobalNoise, inSequence, depth); err != nil {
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
		childGN := inGlobalNoise || strings.EqualFold(name, "globalNoise")
		if err := checkValueAgainstType(f.Type, child, joinPath(path, name), childGN, inSequence, depth+1); err != nil {
			return err
		}
	}
	return nil
}

// checkDottedKeys rejects user map keys containing '.': viper
// splits dotted keys into nested maps at read time (except under
// test.globalNoise, whose subtree callers exempt), so a literal
// dotted key — a URL in replaceWith.global.url — decodes to a
// nested map and the runtime unmarshal fails. Validate must name
// it here instead of passing.
func checkDottedKeys(m map[string]any, path string) error {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if strings.Contains(k, ".") {
			return fmt.Errorf("%s: key %q contains '.': viper splits dotted keys into nested maps at runtime (only test.globalNoise keeps keys verbatim), so this file fails to load", path, k)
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
