package models

import (
	"errors"
	"fmt"
	"strings"
)

// TokenCharsetBase64URL marks the URL-safe base64 alphabet (ASCII letters,
// digits, '-' and '_') for a learned whole-token shape (TokenForm.Charset).
const TokenCharsetBase64URL = "base64url"

// TokenForm is the shape a whole auto-learned random token keeps at replay
// (MockVariable.TokenForm, VariableBinding.TokenForm): a constant literal
// prefix ending in '_' or '-', an exact total byte length learned from the two
// recorded samples, and the character alphabet allowed after the prefix (such
// as TokenCharsetBase64URL). Replay refuses any value that changes the prefix,
// length (a variable-length generator fails closed when a later sample's length
// differs), or tail alphabet, or that cannot be validated because the form
// itself is malformed (fail closed). The first learned TokenForm on a variable
// is sticky across MergeVariables (an existing non-nil form is kept); replacing
// a learned form requires re-recording or editing the mock file.
type TokenForm struct {
	Prefix  string `json:"prefix,omitempty" yaml:"prefix,omitempty" bson:"prefix,omitempty"`
	Length  int    `json:"length" yaml:"length" bson:"length"`
	Charset string `json:"charset" yaml:"charset" bson:"charset"`
}

// Clone returns a copy of f that shares nothing with it; nil for nil.
func (f *TokenForm) Clone() *TokenForm {
	if f == nil {
		return nil
	}
	c := *f
	return &c
}

// Check reports why f is not a valid token shape keploy can enforce at replay,
// or nil when it is valid.
func (f TokenForm) Check() error {
	if len(f.Prefix) < 2 {
		return fmt.Errorf("a token form's prefix %q is empty or too short", f.Prefix)
	}
	last := f.Prefix[len(f.Prefix)-1]
	if last != '_' && last != '-' {
		return fmt.Errorf("a token form's prefix %q must end with '_' or '-'", f.Prefix)
	}
	if !mintable(f.Prefix) {
		return fmt.Errorf("a token form's prefix %q holds whitespace or an unprintable character", f.Prefix)
	}
	hasWord := false
	for i := 0; i < len(f.Prefix)-1; i++ {
		c := f.Prefix[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
			hasWord = true
			break
		}
	}
	if !hasWord {
		return fmt.Errorf("a token form's prefix %q holds no ASCII letter or digit before %q", f.Prefix, last)
	}
	if f.Length <= len(f.Prefix) {
		return fmt.Errorf("a token form's length (%d) leaves no tail after prefix %q", f.Length, f.Prefix)
	}
	if f.Charset != TokenCharsetBase64URL {
		if f.Charset == "" {
			return errors.New("a token form names no charset")
		}
		return fmt.Errorf("a token form's charset %q is unknown", f.Charset)
	}
	return nil
}

// Keeps reports whether v satisfies f: valid form, exact length, constant
// prefix, and every byte after the prefix within f.Charset.
func (f TokenForm) Keeps(v string) bool {
	if f.Check() != nil || len(v) != f.Length || !strings.HasPrefix(v, f.Prefix) {
		return false
	}
	tail := v[len(f.Prefix):]
	for i := 0; i < len(tail); i++ {
		if !isBase64URLByte(tail[i]) {
			return false
		}
	}
	return true
}

// Where describes f in human-readable form for replay refusal messages.
func (f TokenForm) Where() string {
	return fmt.Sprintf("prefix %q, length %d, and %s tail", f.Prefix, f.Length, f.Charset)
}

func isBase64URLByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_'
}
