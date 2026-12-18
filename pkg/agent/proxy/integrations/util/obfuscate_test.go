package util

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tokChecker matches any string holding a tok_... fragment.
func tokChecker() *NoiseChecker {
	return NewNoiseChecker([]string{"tok_.*"})
}

func TestNewNoiseChecker(t *testing.T) {
	assert.Nil(t, NewNoiseChecker(nil))
	assert.Nil(t, NewNoiseChecker([]string{}))
	assert.Nil(t, NewNoiseChecker([]string{"[invalid("}), "all-invalid patterns yield a nil checker")

	nc := NewNoiseChecker([]string{"^a+$", "[invalid("})
	require.NotNil(t, nc, "valid patterns survive alongside invalid ones")
	assert.True(t, nc.IsNoisy("aaa"))
	assert.False(t, nc.IsNoisy("aab"))
}

func TestNoiseCheckerNilReceiver(t *testing.T) {
	var nc *NoiseChecker
	assert.False(t, nc.IsNoisy("tok_1"))
	assert.False(t, nc.IsNoisyValue("tok_1"))
}

func TestIsNoisyValue(t *testing.T) {
	nc := tokChecker()
	assert.True(t, nc.IsNoisyValue("value-tok_123-end"))
	assert.False(t, nc.IsNoisyValue("plain"))
	assert.False(t, nc.IsNoisyValue(42), "non-strings are never noisy")
	assert.False(t, nc.IsNoisyValue(nil))
}

func TestStripNoisyFields(t *testing.T) {
	nc := tokChecker()
	in := map[string]interface{}{
		"keep":   "v",
		"drop":   "tok_123",
		"nested": map[string]interface{}{"drop2": "tok_x", "keep2": "w"},
		"arr":    []interface{}{"tok_noisy", "keepv", map[string]interface{}{"drop3": "tok_y", "k": "v"}},
	}
	want := map[string]interface{}{
		"keep":   "v",
		"nested": map[string]interface{}{"keep2": "w"},
		"arr":    []interface{}{"keepv", map[string]interface{}{"k": "v"}},
	}
	assert.Equal(t, want, StripNoisyFields(in, nc))
	assert.Equal(t, in, StripNoisyFields(in, nil), "nil checker returns data untouched")
}

func TestStripNoisyJSON(t *testing.T) {
	nc := tokChecker()
	assert.Equal(t, `{"b":"keep"}`, StripNoisyJSON(`{"a":"tok_1","b":"keep"}`, nc))
	assert.Equal(t, "not json", StripNoisyJSON("not json", nc), "invalid JSON passes through as-is")
	assert.Equal(t, `{"a":"tok_1"}`, StripNoisyJSON(`{"a":"tok_1"}`, nil), "nil checker passes through as-is")
}

func TestHasExtraNonNoisyKeys(t *testing.T) {
	nc := tokChecker()
	for _, tc := range []struct {
		name string
		mock interface{}
		req  interface{}
		want bool
	}{
		{
			name: "extra top-level key",
			mock: map[string]interface{}{"a": "tok_1"},
			req:  map[string]interface{}{"a": "other", "b": "extra"},
			want: true,
		},
		{
			name: "noisy mock value differs but keys match",
			mock: map[string]interface{}{"a": "tok_1", "b": float64(1)},
			req:  map[string]interface{}{"a": "anything", "b": float64(1)},
			want: false,
		},
		{
			name: "extra nested key under a shared parent",
			mock: map[string]interface{}{"n": map[string]interface{}{"x": "tok_1"}},
			req:  map[string]interface{}{"n": map[string]interface{}{"x": "other", "y": float64(2)}},
			want: true,
		},
		{
			name: "request array longer than mock array",
			mock: []interface{}{float64(1)},
			req:  []interface{}{float64(1), float64(2)},
			want: true,
		},
		{
			name: "type mismatch is not an extra key",
			mock: map[string]interface{}{"a": "x"},
			req:  "not-a-map",
			want: false,
		},
		{
			name: "scalar mock has no keys to exceed",
			mock: "tok_1",
			req:  "anything",
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, HasExtraNonNoisyKeys(tc.mock, tc.req, nc))
		})
	}
}

func TestJSONBodyMatchScore(t *testing.T) {
	nc := tokChecker()
	for _, tc := range []struct {
		name                              string
		mock, req                         interface{}
		wantMatched, wantTotal, wantNoisy int
	}{
		{name: "equal scalars", mock: "a", req: "a", wantMatched: 1, wantTotal: 1},
		{name: "differing scalars", mock: "a", req: "b", wantTotal: 1},
		{name: "noisy root scores as noisy only", mock: "tok_1", req: "other", wantNoisy: 1},
		{
			name:        "map with noisy, matched and mismatched fields",
			mock:        map[string]interface{}{"a": "tok_1", "b": float64(2), "c": "x"},
			req:         map[string]interface{}{"b": float64(2), "c": "y"},
			wantMatched: 1, wantTotal: 2, wantNoisy: 1,
		},
		{
			name:      "missing key counts total not matched",
			mock:      map[string]interface{}{"d": float64(1)},
			req:       map[string]interface{}{},
			wantTotal: 1,
		},
		{
			name:      "type mismatch counts one total",
			mock:      map[string]interface{}{"a": "x"},
			req:       "not-a-map",
			wantTotal: 1,
		},
		{
			name:        "array with noisy element and short request",
			mock:        []interface{}{float64(1), "tok_1", "z"},
			req:         []interface{}{float64(1)},
			wantMatched: 1, wantTotal: 2, wantNoisy: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			matched, total, noisy := JSONBodyMatchScore(tc.mock, tc.req, nc)
			assert.Equal(t, tc.wantMatched, matched, "matched")
			assert.Equal(t, tc.wantTotal, total, "total")
			assert.Equal(t, tc.wantNoisy, noisy, "noisy")
		})
	}
}
