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
	node, err := decodeSingleDocument(data)
	if err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	// The mapping budget runs on the node tree BEFORE the instance
	// decode below: node.Decode into Go maps is the quadratic step
	// the budget exists to refuse first.
	mappingBudget := maxValidateMappingEntries
	if err := checkDuplicateKeys(node, "", &mappingBudget); err != nil {
		return fmt.Errorf("invalid %s: %w", path, err)
	}
	if err := checkFloatPrecision(node, reflect.TypeOf(Config{}), "", map[*yaml.Node]struct{}{}); err != nil {
		return fmt.Errorf("invalid %s: %w", path, err)
	}
	var instance any
	if err := node.Decode(&instance); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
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
	// Hand the schema checker exact integers, not float64s: it
	// reparses a float's %v spelling as an exact rational, and
	// -9223372036854775808.0 prints as -9.223372036854776e+18,
	// which reads back below the int64 minimum the same value
	// satisfies. Integral floats at integer destinations (already
	// precision-checked above) become int64/uint64 here.
	instance = schemaIntegralFloats(reflect.TypeOf(Config{}), instance, 0)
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

// decodeSingleDocument parses exactly one YAML document into its
// node tree: a second document (even a junk one the
// first-document-only Unmarshal would never look at) is an error,
// as is any trailing parse failure. Trailing comments/blank lines
// are fine (EOF). The tree is NOT decoded into Go values here —
// callers run the linear node walks (mapping budget, duplicate
// keys) first, because yaml.v3's map decode compares every key
// pair in a mapping (quadratic) and must not run unbounded.
func decodeSingleDocument(data []byte) (*yaml.Node, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var node yaml.Node
	if err := dec.Decode(&node); err != nil {
		return nil, err
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("multiple YAML documents (only the first is keploy.yml)")
		}
		return nil, err
	}
	return &node, nil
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
			// Only scalar keys are decoded for resolution:
			// decoding a mapping/sequence key subtree here
			// is the quadratic work the budget refuses, and
			// complex keys cannot stringify anyway. Their
			// pairs are still budget-counted by the
			// recursion below. An alias key resolves to its
			// scalar target for comparison — the pinned
			// decoder's own duplicate check compares kind and
			// written value, so it misses an anchored scalar
			// re-used as a key beside its alias.
			effKey := kn
			if kn.Kind == yaml.AliasNode && kn.Alias != nil {
				effKey = kn.Alias
			}
			if kn.Tag != "!!merge" && effKey.Kind == yaml.ScalarNode {
				var kv any
				if err := effKey.Decode(&kv); err == nil {
					if ks, serr := stringifyYAMLKey(kv); serr == nil {
						if first, dup := seen[ks]; dup {
							return fmt.Errorf("%s: duplicate key %q (lines %d and %d)", path, ks, first, kn.Line)
						}
						seen[ks] = kn.Line
					}
				}
			}
			if kn.Kind == yaml.MappingNode || kn.Kind == yaml.SequenceNode {
				if err := checkDuplicateKeys(kn, path+"/<key>", budget); err != nil {
					return err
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

// keyString renders a mapping key for diagnostic paths. Only
// scalar keys (including aliases to scalars) are decoded —
// decoding a complex key here, before the instance decode, would
// expand its subtree through the decoder's quadratic duplicate
// check repeatedly and defeat the mapping-entry budget. Complex
// keys get a fixed label instead; paths are diagnostics, not data.
func keyString(n *yaml.Node) string {
	eff := n
	if n.Kind == yaml.AliasNode && n.Alias != nil {
		eff = n.Alias
	}
	if eff.Kind != yaml.ScalarNode {
		return "<complex key>"
	}
	var kv any
	if err := eff.Decode(&kv); err == nil {
		if ks, err := stringifyYAMLKey(kv); err == nil {
			return ks
		}
	}
	return eff.Value
}

func joinPath(path, key string) string {
	if path == "" {
		return "/" + key
	}
	return path + "/" + key
}

// checkFloatPrecision rejects float spellings that YAML decoding
// rounds to a DIFFERENT integer at integer destinations:
// 65535.000000000001 decodes to the float64 65535, which then
// passes integer bounds it should fail. At float destinations the
// same rounding is exactly what the runtime accepts
// (mock.minCoverage: 99.999999999999999 rounds to 100 and loads
// fine), so those are untouched. The written scalar text is
// compared EXACTLY (string arithmetic in exactDecimalInteger —
// any fixed-precision big.Float rounds the long-fraction
// spellings this check exists for) against its float64 rounding;
// non-integral floats (80.5, 0.1) are untouched. The walk carries
// destination types alongside nodes — struct fields by YAML name,
// map/slice elements by element type, aliases resolved to their
// target (cycle-guarded), merge keys recursed with the enclosing
// type — so a spelling is judged at the destination it actually
// feeds, however it is supplied. Unknown destinations keep the
// strict check.
func checkFloatPrecision(n *yaml.Node, t reflect.Type, path string, resolving map[*yaml.Node]struct{}) error {
	switch n.Kind {
	case yaml.DocumentNode:
		for _, c := range n.Content {
			if err := checkFloatPrecision(c, t, path, resolving); err != nil {
				return err
			}
		}
	case yaml.AliasNode:
		target := n.Alias
		if target == nil {
			return nil
		}
		if _, seen := resolving[target]; seen {
			return nil // recursive alias: the instance walks error on the cycle later
		}
		resolving[target] = struct{}{}
		defer delete(resolving, target)
		return checkFloatPrecision(target, t, path, resolving)
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			kn, vn := n.Content[i], n.Content[i+1]
			if err := checkFloatPrecision(vn, precisionChildType(t, kn), joinPath(path, keyString(kn)), resolving); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		elem := precisionElemType(t)
		for i, c := range n.Content {
			if err := checkFloatPrecision(c, elem, fmt.Sprintf("%s/%d", path, i), resolving); err != nil {
				return err
			}
		}
	case yaml.ScalarNode:
		if !integerDestination(t) {
			return nil
		}
		if n.Tag != "!!float" {
			return nil
		}
		text := strings.ReplaceAll(n.Value, "_", "")
		fv, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return nil // schema/type pass owns unparseable spellings (.nan/.inf are rejected in normalize)
		}
		if fv != math.Trunc(fv) || math.IsInf(fv, 0) || math.IsNaN(fv) {
			return nil
		}
		intStr, integral, ok := exactDecimalInteger(text)
		if !ok {
			return nil // not a plain decimal spelling (e.g. hex float); schema pass owns it
		}
		if !integral || intStr != floatIntegralString(fv) {
			return fmt.Errorf("%s: numeric value %s rounds to %v as a float64; write the exact value", path, n.Value, fv)
		}
	}
	return nil
}

// precisionChildType resolves the destination type of a mapping
// value for checkFloatPrecision: struct fields by YAML name (the
// same index canonicalizeKeys uses), map elements by element
// type, merge-key values by the enclosing type (merged fields
// belong to it). Nil means unknown — the strict check applies.
func precisionChildType(t reflect.Type, kn *yaml.Node) reflect.Type {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil {
		return nil
	}
	if kn.Tag == "!!merge" {
		return t
	}
	switch t.Kind() {
	case reflect.Struct:
		if f, ok := structFieldIndex(t)[strings.ToLower(keyString(kn))]; ok {
			return f.typ
		}
		return nil
	case reflect.Map:
		return t.Elem()
	}
	return nil
}

// precisionElemType is the element type a sequence feeds at
// checkFloatPrecision, or nil (strict) for non-sequence types.
func precisionElemType(t reflect.Type) reflect.Type {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil {
		return nil
	}
	if t.Kind() == reflect.Slice || t.Kind() == reflect.Array {
		return t.Elem()
	}
	return nil
}

// integerDestination reports whether a float spelling at t feeds
// an integer destination (including time.Duration, an int64): the
// only destinations where float64 rounding can smuggle a value
// past bounds. Float destinations accept the rounded value at
// runtime, so they are exempt; unknown destinations (nil) keep
// the strict check.
func integerDestination(t reflect.Type) bool {
	if t == nil || t == durationType {
		return true
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Float32, reflect.Float64:
		return false
	}
	return true
}

// floatIntegralString renders an integral float64's exact integer
// value as a decimal string (float64 values are binary-exact, so
// the conversion loses nothing).
func floatIntegralString(fv float64) string {
	bi, _ := new(big.Float).SetFloat64(fv).Int(nil)
	return bi.String()
}

// exactDecimalInteger evaluates a plain decimal float spelling
// (optional sign, digits with at most one '.', optional e/E
// exponent) using string arithmetic only, returning its exact
// integer decimal string when the value is integral. ok=false
// means the spelling is not a plain decimal (hex forms, empty
// mantissa, unparsable exponent) and the caller must not judge it.
// Work is linear in the spelling length; the exponent only ever
// shifts the digit boundary, never materializes that many zeros.
func exactDecimalInteger(text string) (intStr string, integral, ok bool) {
	s := text
	neg := false
	if strings.HasPrefix(s, "-") {
		neg = true
		s = s[1:]
	} else if strings.HasPrefix(s, "+") {
		s = s[1:]
	}
	exp := 0
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		e, err := strconv.Atoi(s[i+1:])
		if err != nil {
			return "", false, false
		}
		exp, s = e, s[:i]
	}
	intPart, fracPart := s, ""
	if i := strings.IndexByte(s, '.'); i >= 0 {
		intPart, fracPart = s[:i], s[i+1:]
	}
	digits := intPart + fracPart
	if digits == "" {
		return "", false, false
	}
	for _, r := range digits {
		if r < '0' || r > '9' {
			return "", false, false
		}
	}
	// Bound the exponent before any shift arithmetic: Atoi accepts
	// the full int range, and at the MinInt edge both
	// `exp - len(fracPart)` (underflow) and negating the shift
	// would overflow into a bogus slice index. Mantissa lengths
	// here are bounded by the input length, so an exponent past
	// 1<<62 can only mean: all-zero mantissa (exact zero), a value
	// far beyond any finite float64 integer (overflow marker), or
	// a nonzero fraction far below 1 (non-integral).
	if exp > (1 << 62) {
		if strings.Trim(digits, "0") == "" {
			return "0", true, true
		}
		return "overflow", true, true
	}
	if exp < -(1 << 62) {
		if strings.Trim(digits, "0") == "" {
			return "0", true, true
		}
		return "", false, true
	}
	shift := exp - len(fracPart)
	if shift >= 0 {
		trimmed := strings.TrimLeft(digits, "0")
		if trimmed == "" {
			return "0", true, true
		}
		if shift > 400 {
			// Far more integer digits than any finite float64
			// has (≤309): a marker that never equals the
			// float's exact string, without building the
			// enormous decimal expansion.
			return "overflow", true, true
		}
		out := strings.TrimLeft(digits, "0") + strings.Repeat("0", shift)
		if neg {
			out = "-" + out
		}
		return out, true, true
	}
	// Fractions beyond the digit boundary must all be zero.
	k := -shift
	if k >= len(digits) {
		if strings.Trim(digits, "0") != "" {
			return "", false, true
		}
		return "0", true, true
	}
	if strings.Trim(digits[len(digits)-k:], "0") != "" {
		return "", false, true
	}
	out := strings.TrimLeft(digits[:len(digits)-k], "0")
	if out == "" {
		return "0", true, true
	}
	if neg {
		out = "-" + out
	}
	return out, true, true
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
				// Same collision guard as the string-map
				// branches: lowercasing "0X1F90" onto an
				// existing "0x1f90" must error here, not
				// silently overwrite — normalizeYAMLKeys
				// never sees the lost entry.
				if _, dup := out[ck]; dup {
					return nil, fmt.Errorf("%s: keys collide after normalization: %q", path, ck)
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

// schemaIntegralFloats rewrites integral float64 values at
// integer destinations (including time.Duration, an int64) into
// exact int64/uint64 values for the schema pass, leaving every
// other value — fractional floats, mismatches the schema pass
// owns, out-of-width integers — untouched. It mirrors
// checkValueAgainstType's traversal (struct fields by their
// canonical names, map elements, slice elements) and mutates
// containers in place. Depth-bounded like the other walks;
// cycles have already errored there, so the bound is inert here.
func schemaIntegralFloats(t reflect.Type, v any, depth int) any {
	if depth > maxValidateDepth || t == nil {
		return v
	}
	if t == durationType {
		return integralFloatValue(v, 64, true)
	}
	for t.Kind() == reflect.Pointer {
		if v == nil {
			return v
		}
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Struct:
		m, ok := v.(map[string]any)
		if !ok {
			return v
		}
		fields := structFieldIndex(t)
		for k, elem := range m {
			if f, found := fields[strings.ToLower(k)]; found {
				m[k] = schemaIntegralFloats(f.typ, elem, depth+1)
			}
		}
		return m
	case reflect.Map:
		m, ok := v.(map[string]any)
		if !ok {
			return v
		}
		for k, elem := range m {
			m[k] = schemaIntegralFloats(t.Elem(), elem, depth+1)
		}
		return m
	case reflect.Slice, reflect.Array:
		items, ok := v.([]any)
		if !ok {
			return v
		}
		for i, elem := range items {
			items[i] = schemaIntegralFloats(t.Elem(), elem, depth+1)
		}
		return items
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return integralFloatValue(v, intKindBits(t.Kind()), true)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return integralFloatValue(v, intKindBits(t.Kind()), false)
	}
	return v
}

func intKindBits(k reflect.Kind) int {
	switch k {
	case reflect.Int8, reflect.Uint8:
		return 8
	case reflect.Int16, reflect.Uint16:
		return 16
	case reflect.Int32, reflect.Uint32:
		return 32
	case reflect.Int64, reflect.Uint64:
		return 64
	default: // Int, Uint: arch-sized
		return strconv.IntSize
	}
}

// integralFloatValue converts an integral float64 that fits the
// destination width to int64 (signed) or uint64 (unsigned),
// preserving the float's exact binary value. Anything else —
// non-float, fractional, non-finite, out of width — passes
// through unchanged for later passes to judge.
func integralFloatValue(v any, bits int, signed bool) any {
	fv, ok := v.(float64)
	if !ok || fv != math.Trunc(fv) || math.IsInf(fv, 0) || math.IsNaN(fv) {
		return v
	}
	bi, _ := new(big.Float).SetFloat64(fv).Int(nil)
	if signed {
		if !bi.IsInt64() {
			return v
		}
		iv := bi.Int64()
		if bits < 64 {
			min := -(int64(1) << (bits - 1))
			max := (int64(1) << (bits - 1)) - 1
			if iv < min || iv > max {
				return v
			}
		}
		return iv
	}
	if bi.Sign() < 0 || !bi.IsUint64() {
		return v
	}
	uv := bi.Uint64()
	if bits < 64 && uv >= (uint64(1)<<bits) {
		return v
	}
	return uv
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
