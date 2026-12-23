package replay

import (
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func shardTestSets(n int) []string {
	var out []string
	for i := 0; i < n; i++ {
		out = append(out, fmt.Sprintf("test-set-%d", i))
	}
	return out
}

// The two halves of a 2-shard split partition the recorded sets:
// disjoint, and together everything. (Which concrete sets land in
// which half is ShardOf's contract, pinned in config tests; this
// pins that selectTestSets applies it as a partition.)
func TestSelectTestSetsShardPartitions(t *testing.T) {
	t.Setenv(provenswitch.Env, "0")
	sets := shardTestSets(6)

	run := func(shard string) []string {
		cfg := config.New()
		cfg.Test.Shard = shard
		r := &Replayer{logger: zap.NewNop(), config: cfg}
		got, err := r.selectTestSets(sets)
		require.NoError(t, err, "shard %q", shard)
		return got
	}

	half0 := run("0/2")
	half1 := run("1/2")
	for _, id := range half0 {
		assert.NotContains(t, half1, id, "shards must be disjoint")
	}
	union := append(append([]string{}, half0...), half1...)
	assert.ElementsMatch(t, sets, union, "the two shards together cover every set")
	assert.NotEmpty(t, half0)
	assert.NotEmpty(t, half1)

	// No shard: every set, as before.
	assert.ElementsMatch(t, sets, run(""))
}

func TestSelectTestSetsShardFiltersSelectionAndErrorsWhenEmpty(t *testing.T) {
	t.Setenv(provenswitch.Env, "0")
	sets := shardTestSets(6)

	// Shard applies after -t selection: only selected sets are
	// candidates, and the shard picks its share of those.
	cfg := config.New()
	cfg.Test.Shard = "0/2"
	cfg.Test.SelectedTests = map[string][]string{"test-set-0": nil, "test-set-1": nil, "test-set-2": nil}
	r := &Replayer{logger: zap.NewNop(), config: cfg}
	got, err := r.selectTestSets(sets)
	require.NoError(t, err)
	var want []string
	for _, id := range []string{"test-set-0", "test-set-1", "test-set-2"} {
		if config.ShardOf(id, 2) == 0 {
			want = append(want, id)
		}
	}
	assert.ElementsMatch(t, want, got)

	// A shard that selects nothing fails loudly instead of passing
	// green with zero tests run.
	only := "test-set-0"
	otherShard := fmt.Sprintf("%d/2", 1-config.ShardOf(only, 2))
	cfg2 := config.New()
	cfg2.Test.Shard = otherShard
	r2 := &Replayer{logger: zap.NewNop(), config: cfg2}
	_, err = r2.selectTestSets([]string{only})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "selected no test sets", "empty shard must error, got %v", err)

	// And shards preserve the natural order, like the unsharded path.
	ordered := runShardsOrdered(t, sets)
	assert.True(t, slices.IsSorted(ordered), "sharded output stays in natural order: %v", ordered)
}

func runShardsOrdered(t *testing.T, sets []string) []string {
	t.Helper()
	cfg := config.New()
	cfg.Test.Shard = "1/3"
	r := &Replayer{logger: zap.NewNop(), config: cfg}
	got, err := r.selectTestSets(sets)
	require.NoError(t, err)
	return got
}
