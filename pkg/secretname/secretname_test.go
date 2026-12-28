// Package secretname tests pin Name and nameSegments: the segmentation
// and keyword tables every caller (containerkey fingerprint redaction,
// learn-line masking) depends on.
package secretname

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestName pins Name's two routes: a secretParts substring in the
// separator-stripped lowercase name, or a whole segment in secretWords.
func TestName(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want bool
	}{
		// secretParts substrings (joined name).
		{name: "env password", in: "POSTGRES_PASSWORD", want: true},
		{name: "glued password", in: "PGPASSWORD", want: true},
		{name: "redis requirepass", in: "requirepass", want: true},
		{name: "api token env", in: "STRIPE_API_TOKEN", want: true},
		{name: "authorization header", in: "Authorization", want: true},
		{name: "connection string joined", in: "connection_string", want: true},
		{name: "session id glued", in: "sessionid", want: true},
		{name: "password with trailing digit still holds the part", in: "password1", want: true},

		// Segment-only keywords: in secretWords, not secretParts.
		{name: "bare key segment", in: "my_key", want: true},
		{name: "key after dot", in: "the.key", want: true},
		{name: "camelCase pwd segment", in: "dbPwd", want: true},
		{name: "pin segment", in: "pin-code", want: true},
		{name: "jwt segment", in: "jwt", want: true},
		{name: "all-caps KEY is one segment", in: "KEY", want: true},
		{name: "apikey acronym", in: "APIKey", want: true},

		// Broad substring matches, pinned as-is: the rule errs toward
		// redacting, and callers rely on the current behaviour.
		{name: "author holds auth", in: "author", want: true},
		{name: "passenger holds pass", in: "passenger", want: true},

		// Negatives.
		{name: "empty", in: "", want: false},
		{name: "separators only", in: "---", want: false},
		{name: "digits only", in: "123", want: false},
		{name: "username", in: "username", want: false},
		{name: "host", in: "host", want: false},
		{name: "createdAt camelCase", in: "createdAt", want: false},
		{name: "monkey is not key", in: "monkey", want: false},
		{name: "keyboard is not key", in: "keyboard", want: false},

		// Pinned quirks of the segmentation: digits glue to their
		// segment, and a lower-to-upper transition splits kEy into
		// k+ey, so case is not an invariant of Name.
		{name: "key1 is one glued segment", in: "key1", want: false},
		{name: "mixed-case kEy splits", in: "kEy", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, Name(tc.in), "Name(%q)", tc.in)
		})
	}
}

// TestNameSegments pins the splitter both routes share: non-letter or
// non-digit separators, lower-to-upper transitions, lowercased output.
func TestNameSegments(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want []string
	}{
		{name: "camelCase", in: "clientSecret", want: []string{"client", "secret"}},
		{name: "underscores", in: "MY_KEY_NAME", want: []string{"my", "key", "name"}},
		{name: "mixed separators", in: "the.key-name", want: []string{"the", "key", "name"}},
		{name: "acronym stays whole", in: "APIKey", want: []string{"apikey"}},
		{name: "all caps stays whole", in: "KEY", want: []string{"key"}},
		{name: "lower-to-upper splits", in: "kEy", want: []string{"k", "ey"}},
		{name: "digit glues to segment", in: "key1", want: []string{"key1"}},
		{name: "leading digit segment", in: "1password", want: []string{"1password"}},
		{name: "unicode lower then upper", in: "caféSecret", want: []string{"café", "secret"}},
		{name: "empty", in: "", want: nil},
		{name: "separators only", in: "---", want: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, nameSegments(tc.in), "nameSegments(%q)", tc.in)
		})
	}
}

// FuzzName asserts the properties that must hold for every input:
// Name never panics and is deterministic, and nameSegments yields
// only non-empty lowercase segments. Case-insensitivity is NOT an
// invariant (kEy splits where KEY does not), so it is not asserted.
func FuzzName(f *testing.F) {
	seeds := []string{
		"POSTGRES_PASSWORD", "PGPASSWORD", "requirepass", "STRIPE_API_TOKEN",
		"Authorization", "connection_string", "sessionid", "password1",
		"my_key", "the.key", "dbPwd", "pin-code", "jwt", "KEY", "APIKey",
		"author", "passenger", "username", "host", "createdAt", "monkey",
		"keyboard", "key1", "kEy", "clientSecret", "caféSecret", "", "---", "123",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		first := Name(in)
		require.Equal(t, first, Name(in), "Name must be deterministic")
		for _, seg := range nameSegments(in) {
			require.NotEmpty(t, seg)
			require.Equal(t, strings.ToLower(seg), seg, "segments are lowercased")
		}
	})
}
