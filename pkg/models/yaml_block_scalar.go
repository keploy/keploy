package models

import (
	"strings"
	"unicode/utf8"

	yamlLib "gopkg.in/yaml.v3"
)

// YAMLBlockScalarUnsafe reports whether yaml.v3 (v3.0.1), left to choose how
// to write the string s, writes it as a literal block scalar that does not
// read back as s.
//
// It writes a string that holds a line break as a literal block (`|`). When
// the string's first character is whitespace or a line break, the block needs
// an indentation indicator: the emitter writes none for a first tab, which
// the parser then refuses ("found a tab character where an indentation space
// is expected"), and for a first space or line break it writes one that is
// right only at the top level. Nested in a mock (a sequence item, a mapping
// under one), the document does not load ("did not find expected key") or
// loads another string. Tab-indented SQL and JSON, and text that opens with a
// line break, are ordinary payloads. Such a string is written double-quoted
// instead, which yaml.v3 escapes and reads back exactly anywhere.
//
// keploy/yaml, the fork go.mod replaces gopkg.in/yaml.v3 with, writes these
// block scalars readably. This is kept: mock files keep the format they have
// been written in, and a module built without the fork stays safe.
//
// A string that is not valid UTF-8 is written as base64 (!!binary), which
// never starts with whitespace, so it is never unsafe here.
func YAMLBlockScalarUnsafe(s string) bool {
	if s == "" || strings.IndexByte(s, '\n') < 0 {
		return false
	}
	switch s[0] {
	case ' ', '\t', '\n', '\r':
	default:
		// The other line breaks YAML knows: NEL, LINE SEPARATOR,
		// PARAGRAPH SEPARATOR.
		r, _ := utf8.DecodeRuneInString(s)
		if r != '\u0085' && r != '\u2028' && r != '\u2029' {
			return false
		}
	}
	return utf8.ValidString(s)
}

// YAMLScalarNeedsQuoting reports whether yaml.v3, left to choose how to write
// the string s, writes a scalar that does not round-trip as the string s:
//   - YAMLBlockScalarUnsafe(s): a block scalar yaml.v3 mis-indents
//   - "<<": the YAML 1.1 merge key (yaml.v3's resolveTable omits '<', so its
//     encoder leaves "<<" plain and its parser tags it !!merge; through
//     yaml.Node.Encode that writes `!!merge <<`, which fails to decode as a
//     map key and fails strict YAML parsers as a value)
//   - "=": the YAML 1.1 value key (yaml.v3 leaves "=" plain, which YAML 1.1
//     parsers such as PyYAML safe_load reject with ConstructorError for
//     tag:yaml.org,2002:value)
func YAMLScalarNeedsQuoting(s string) bool {
	return s == "<<" || s == "=" || YAMLBlockScalarUnsafe(s)
}

// YAMLNodeScalarNeedsQuoting reports whether a ScalarNode n would be emitted
// unsafely by yaml.v3 (as a !!merge scalar, or as an unquoted string scalar
// matching YAMLScalarNeedsQuoting). Keploy never intentionally emits a YAML
// merge key, so any !!merge scalar with value "<<" is flagged regardless of
// TaggedStyle.
func YAMLNodeScalarNeedsQuoting(n *yamlLib.Node) bool {
	if n == nil || n.Kind != yamlLib.ScalarNode {
		return false
	}
	if n.Tag == "!!merge" && n.Value == "<<" {
		return true
	}
	if n.Style&(yamlLib.DoubleQuotedStyle|yamlLib.SingleQuotedStyle) != 0 {
		return false
	}
	if n.Tag != "" && n.Tag != "!!str" {
		return false
	}
	return YAMLScalarNeedsQuoting(n.Value)
}

// FixYAMLMergeScalarNode rewrites a !!merge "<<" scalar node in place to a
// double-quoted !!str scalar (clearing TaggedStyle so the emitter writes "<<"
// without an explicit tag) and reports whether n was rewritten.
func FixYAMLMergeScalarNode(n *yamlLib.Node) bool {
	if n == nil || n.Kind != yamlLib.ScalarNode || n.Tag != "!!merge" || n.Value != "<<" {
		return false
	}
	n.Tag = "!!str"
	n.Style &^= yamlLib.TaggedStyle | yamlLib.SingleQuotedStyle | yamlLib.LiteralStyle | yamlLib.FoldedStyle
	n.Style |= yamlLib.DoubleQuotedStyle
	return true
}

// YAMLQuotingScanner is an optional interface for yaml.Marshaler types that
// can report whether direct marshaling would emit any scalar needing outer
// quoting, without allocating a full MarshalYAML representation during scans.
type YAMLQuotingScanner interface {
	YAMLNeedsQuoting() bool
}

// YAMLQuotingDirectStruct is an optional marker interface for yaml.Marshaler
// struct types whose MarshalYAML emits only their own exported struct fields
// without synthesizing new string scalars, allowing the quoting scanner to
// walk the struct fields directly without invoking MarshalYAML twice.
type YAMLQuotingDirectStruct interface {
	YAMLQuotingDirectStruct()
}
