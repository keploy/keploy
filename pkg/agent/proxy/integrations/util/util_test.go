package util

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.keploy.io/server/v3/pkg/models"
)

func TestIsASCII(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want bool
	}{
		{name: "empty", in: "", want: true},
		{name: "plain ascii", in: "hello, world!\x7f", want: true},
		{name: "latin-1 accented", in: "café", want: false},
		{name: "emoji", in: "token 🔑", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, IsASCII(tc.in))
		})
	}
}

func TestBase64RoundTrip(t *testing.T) {
	assert.Equal(t, "aGVsbG8=", EncodeBase64([]byte("hello")))
	decoded, err := DecodeBase64("aGVsbG8=")
	require.NoError(t, err)
	assert.Equal(t, []byte("hello"), decoded)

	decoded, err = DecodeBase64("!!!not-base64!!!")
	assert.Error(t, err)
	assert.Nil(t, decoded)
}

func TestAdaptiveK(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		length, min, max, n, want int
	}{
		{name: "clamped to max", length: 100, min: 2, max: 5, n: 10, want: 5},
		{name: "clamped to min", length: 10, min: 2, max: 5, n: 10, want: 2},
		{name: "inside band", length: 35, min: 2, max: 5, n: 10, want: 3},
		{name: "exact boundary", length: 50, min: 2, max: 5, n: 10, want: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, AdaptiveK(tc.length, tc.min, tc.max, tc.n))
		})
	}
}

func TestCreateShingles(t *testing.T) {
	assert.Equal(t, map[string]struct{}{"ab": {}, "bc": {}, "cd": {}},
		CreateShingles([]byte("abcd"), 2))
	assert.Empty(t, CreateShingles([]byte("ab"), 5), "k longer than data yields no shingles")
	assert.Equal(t, map[string]struct{}{"abc": {}}, CreateShingles([]byte("abc"), 3))
}

func TestJaccardSimilarity(t *testing.T) {
	set := func(items ...string) map[string]struct{} {
		m := make(map[string]struct{}, len(items))
		for _, it := range items {
			m[it] = struct{}{}
		}
		return m
	}
	assert.Equal(t, 0.5, JaccardSimilarity(set("a", "b", "c"), set("b", "c", "d")))
	assert.Equal(t, 1.0, JaccardSimilarity(set("a"), set("a")))
	assert.Equal(t, 0.0, JaccardSimilarity(set("a"), set("b")))
	assert.Equal(t, 0.0, JaccardSimilarity(set(), set()), "empty union is 0, not NaN")
}

func TestGetMockByKind(t *testing.T) {
	mocks := []*models.Mock{
		{Kind: models.HTTP},
		{Kind: models.MySQL},
		{Kind: models.HTTP},
	}
	got := GetMockByKind(mocks, "Http")
	assert.Len(t, got, 2)
	assert.Same(t, mocks[0], got[0])
	assert.Same(t, mocks[2], got[1])
	assert.Empty(t, GetMockByKind(mocks, "Redis"))
	assert.Empty(t, GetMockByKind(nil, "Http"))
}
