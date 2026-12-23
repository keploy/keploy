package config

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseShard(t *testing.T) {
	for _, tc := range []struct {
		in        string
		wantIndex int
		wantTotal int
		wantErr   bool
	}{
		{"", 0, 0, false},
		{"0/1", 0, 1, false},
		{"0/4", 0, 4, false},
		{"3/4", 3, 4, false},
		{" 1 / 2 ", 1, 2, false},
		{"4/4", 0, 0, true},
		{"-1/2", 0, 0, true},
		{"0/0", 0, 0, true},
		{"0/-2", 0, 0, true},
		{"a/b", 0, 0, true},
		{"1", 0, 0, true},
		{"1/2/3", 0, 0, true},
		{"1.5/2", 0, 0, true},
		{"/2", 0, 0, true},
		{"1/", 0, 0, true},
	} {
		t.Run(tc.in, func(t *testing.T) {
			index, total, err := ParseShard(tc.in)
			if tc.wantErr {
				assert.Error(t, err, "ParseShard(%q)", tc.in)
				return
			}
			require.NoError(t, err, "ParseShard(%q)", tc.in)
			assert.Equal(t, tc.wantIndex, index, "ParseShard(%q) index", tc.in)
			assert.Equal(t, tc.wantTotal, total, "ParseShard(%q) total", tc.in)
		})
	}
}

func TestShardOfDeterministicAndInRange(t *testing.T) {
	for _, total := range []int{1, 2, 3, 4, 7, 16} {
		seen := map[int]bool{}
		for i := 0; i < 200; i++ {
			name := fmt.Sprintf("test-set-%d", i)
			shard := ShardOf(name, total)
			assert.Equal(t, shard, ShardOf(name, total), "ShardOf(%q, %d) must be stable", name, total)
			assert.GreaterOrEqual(t, shard, 0)
			assert.Less(t, shard, total)
			seen[shard] = true
		}
		if total <= 4 {
			assert.Len(t, seen, total, "200 set names over %d shards should hit every shard", total)
		}
	}
	assert.Equal(t, 0, ShardOf("test-set-0", 0), "total<=0 yields 0")
}
