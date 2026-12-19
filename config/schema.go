package config

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"
)

// GenerateSchema renders the JSON Schema (draft 2020-12) for
// keploy.yml from the Config struct's yaml tags — the same names
// the file carries. It is the single source for the committed
// keploy.schema.json (config/schema_test.go fails if the two
// drift), for editors via `keploy config schema`, and for
// `keploy config validate`.
//
// Every struct object forbids additional properties: an unknown
// or misspelled key in keploy.yml is exactly the failure this
// schema exists to catch statically, since the loader ignores
// unknown keys at runtime.
func GenerateSchema() ([]byte, error) {
	g := &schemaGen{defs: map[string]reflect.Type{}}
	root, err := g.objectSchema(reflect.TypeOf(Config{}), true)
	if err != nil {
		return nil, err
	}
	// Collect nested struct defs reachable from the root, then
	// resolve each (recursion through named refs so recursive
	// types terminate).
	for len(g.defs) > 0 {
		pending := g.defs
		g.defs = map[string]reflect.Type{}
		for name, t := range pending {
			if _, done := g.done[name]; done {
				continue
			}
			g.done[name] = true
			def, err := g.objectSchema(t, false)
			if err != nil {
				return nil, err
			}
			root["$defs"].(map[string]any)[name] = def
		}
	}
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal config schema: %w", err)
	}
	return append(out, '\n'), nil
}

type schemaGen struct {
	defs map[string]reflect.Type
	done map[string]bool
}

// objectSchema builds an object schema for struct type t. The root
// call inlines Config itself; nested named structs become $defs
// entries referenced by name.
func (g *schemaGen) objectSchema(t reflect.Type, root bool) (map[string]any, error) {
	props := map[string]any{}
	if err := g.collectFields(t, props, root); err != nil {
		return nil, err
	}
	obj := map[string]any{
		"type":                 "object",
		"properties":           props,
		"additionalProperties": false,
	}
	if root {
		obj["$schema"] = "https://json-schema.org/draft/2020-12/schema"
		obj["title"] = "keploy.yml"
		obj["$defs"] = map[string]any{}
		if g.done == nil {
			g.done = map[string]bool{}
		}
	}
	return obj, nil
}

func (g *schemaGen) collectFields(t reflect.Type, props map[string]any, root bool) error {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.PkgPath != "" && !f.Anonymous {
			continue // unexported
		}
		name, skip := yamlFieldName(f)
		if skip {
			continue
		}
		if f.Anonymous && name == "" {
			// Embedded struct without its own key: its fields
			// belong to the parent (yaml inline semantics).
			et := f.Type
			for et.Kind() == reflect.Pointer {
				et = et.Elem()
			}
			if et.Kind() == reflect.Struct {
				if err := g.collectFields(et, props, root); err != nil {
					return err
				}
				continue
			}
		}
		if name == "" {
			name = strings.ToLower(f.Name[:1]) + f.Name[1:]
		}
		s, err := g.schemaFor(f.Type)
		if err != nil {
			return fmt.Errorf("field %s.%s: %w", t.Name(), f.Name, err)
		}
		// appName is the one string field the runtime accepts as
		// YAML null ("appName:" with no value reads as no name —
		// see dropBlankAppName/AppName). Allow null for exactly
		// that field instead of rejecting supported configs.
		if root && f.Name == "AppName" {
			s = map[string]any{"anyOf": []any{s, map[string]any{"type": "null"}}}
		}
		props[name] = s
	}
	return nil
}

var durationType = reflect.TypeOf(time.Duration(0))

// durationPattern matches time.ParseDuration's grammar: an optional
// sign (either), then either a bare 0 or one or more
// <decimal><unit> groups where the decimal may omit the leading
// digit (".5s") or trailing fraction digits ("1.s") — units ns, us,
// µs, μs, ms, s, m, h. The schema layer checks shape; magnitude
// overflow is caught by the runtime parse in ValidateConfigFile's
// duration walk.
const durationPattern = `^[+-]?(0|(([0-9]+(\.[0-9]*)?|\.[0-9]+)(ns|us|µs|μs|ms|s|m|h))+)$`

// intBounds returns the exact minimum/maximum for an integer kind
// at its reflected width, as json.Number so large uint64 bounds
// marshal without float64 rounding.
func intBounds(kind reflect.Kind) (min, max json.Number) {
	switch kind {
	case reflect.Int8:
		return "-128", "127"
	case reflect.Int16:
		return "-32768", "32767"
	case reflect.Int32:
		return "-2147483648", "2147483647"
	case reflect.Int, reflect.Int64:
		return "-9223372036854775808", "9223372036854775807"
	case reflect.Uint8:
		return "0", "255"
	case reflect.Uint16:
		return "0", "65535"
	case reflect.Uint32:
		return "0", "4294967295"
	case reflect.Uint, reflect.Uint64:
		return "0", "18446744073709551615"
	}
	return "0", "0"
}

func (g *schemaGen) schemaFor(t reflect.Type) (any, error) {
	if t == durationType {
		// keploy.yml writes durations as strings ("30s"); a bare
		// integer (nanoseconds) is also accepted by the loader, but
		// only within int64 range — the runtime converts through
		// int64, so an out-of-range positive wraps negative.
		return map[string]any{"anyOf": []any{
			map[string]any{"type": "string", "pattern": durationPattern},
			map[string]any{"type": "integer", "minimum": json.Number("-9223372036854775808"), "maximum": json.Number("9223372036854775807")},
		}}, nil
	}
	switch t.Kind() {
	case reflect.Pointer:
		return g.schemaFor(t.Elem())
	case reflect.String:
		return map[string]any{"type": "string"}, nil
	case reflect.Bool:
		return map[string]any{"type": "boolean"}, nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		// Exact destination bounds: the runtime decoder truncates
		// out-of-range values into the field width (65536 into a
		// uint16 port becomes 0), so the schema must forbid what
		// the field cannot represent.
		min, max := intBounds(t.Kind())
		return map[string]any{"type": "integer", "minimum": min, "maximum": max}, nil
	case reflect.Float32, reflect.Float64:
		return map[string]any{"type": "number"}, nil
	case reflect.Slice, reflect.Array:
		items, err := g.schemaFor(t.Elem())
		if err != nil {
			return nil, err
		}
		return map[string]any{"type": "array", "items": items}, nil
	case reflect.Map:
		switch t.Key().Kind() {
		case reflect.String:
			// String keys validate as object properties below.
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			// Numeric-keyed maps (e.g. replaceWith port maps) reach
			// validation with stringified keys (see
			// normalizeYAMLKeys), so their VALUE schema applies via
			// additionalProperties AND propertyNames constrains the
			// keys back to numeric spellings ({"abc": 8081} must not
			// pass for a map[uint32]uint32).
			elem, err := g.schemaFor(t.Elem())
			if err != nil {
				return nil, err
			}
			// Base-0 spellings, matching the runtime decoder's
			// strconv.ParseInt/Uint(s, 0, bits) key rules: decimal,
			// 0x hex, 0o/leading-0 octal, 0b binary (underscores
			// allowed between digits). The CLI width check remains
			// the authority; this pattern is the editor/CI shape.
			// Each branch requires at least one digit after any base
			// prefix, with separators only between digits — "0x_"
			// and trailing-underscore spellings the parser rejects
			// must not pass here either. One separator may also
			// follow the prefix itself ("0x_1f90"), which base-0
			// parsing accepts.
			pattern := `^(0[xX]_?[0-9a-fA-F]+(_[0-9a-fA-F]+)*|0[oO]_?[0-7]+(_[0-7]+)*|0[bB]_?[01]+(_[01]+)*|0(_[0-7]+|[0-7]+(_[0-7]+)*)?|[1-9][0-9]*(_[0-9]+)*)$`
			switch t.Key().Kind() {
			case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
				pattern = `^-?(0[xX]_?[0-9a-fA-F]+(_[0-9a-fA-F]+)*|0[oO]_?[0-7]+(_[0-7]+)*|0[bB]_?[01]+(_[01]+)*|0(_[0-7]+|[0-7]+(_[0-7]+)*)?|[1-9][0-9]*(_[0-9]+)*)$`
			}
			return map[string]any{
				"type":                 "object",
				"additionalProperties": elem,
				"propertyNames":        map[string]any{"pattern": pattern},
			}, nil
		default:
			// Exotic key kinds cannot appear in YAML mappings the
			// loader accepts here; stay permissive rather than fail.
			return map[string]any{"type": "object"}, nil
		}
		elem, err := g.schemaFor(t.Elem())
		if err != nil {
			return nil, err
		}
		return map[string]any{"type": "object", "additionalProperties": elem}, nil
	case reflect.Struct:
		name := t.Name()
		if name == "" {
			// Anonymous struct: inline its object schema.
			props := map[string]any{}
			if err := g.collectFields(t, props, false); err != nil {
				return nil, err
			}
			return map[string]any{
				"type":                 "object",
				"properties":           props,
				"additionalProperties": false,
			}, nil
		}
		if queued, ok := g.defs[name]; ok && queued != t {
			return nil, fmt.Errorf("schema $defs name collision on %q (%s vs %s)", name, queued, t)
		}
		if _, queued := g.defs[name]; !queued {
			if g.done == nil || !g.done[name] {
				g.defs[name] = t
			}
		}
		// Same-named distinct types would collide in $defs; the
		// config graph has none (the schema test pins the output).
		return map[string]any{"$ref": "#/$defs/" + name}, nil
	case reflect.Interface:
		return map[string]any{}, nil
	default:
		return nil, fmt.Errorf("unsupported field type %s", t)
	}
}

// yamlFieldName extracts the YAML key for a struct field, preferring
// the yaml tag, then json, then mapstructure. skip reports a "-"
// name (never read from file).
func yamlFieldName(f reflect.StructField) (name string, skip bool) {
	for _, key := range []string{"yaml", "json", "mapstructure"} {
		tag := f.Tag.Get(key)
		if tag == "" {
			continue
		}
		name = strings.Split(tag, ",")[0]
		if name == "-" {
			return "", true
		}
		if name != "" {
			return name, false
		}
	}
	return "", false
}
