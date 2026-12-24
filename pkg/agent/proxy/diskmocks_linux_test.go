//go:build linux

package proxy

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPlanPageCacheHints_WritebackFromFirstChunkAnd75PctEviction(t *testing.T) {
	const mib int64 = 1 << 20
	const container512 = 512 * mib

	// Without a container limit: no writeback and no eviction.
	p := planPageCacheHints(64*mib, 0, 0, 0, 450*mib)
	require.Zero(t, p.syncLen)
	require.Zero(t, p.evictLen)

	// Under 8 MiB step: waits for the 8 MiB chunk.
	p = planPageCacheHints(4*mib, 0, 0, container512, 300*mib)
	require.Zero(t, p.syncLen)
	require.Zero(t, p.evictLen)

	// First 8 MiB written: starts async writeback immediately, no eviction under 75% (384 MiB).
	p = planPageCacheHints(8*mib, 0, 0, container512, 300*mib)
	require.Equal(t, int64(0), p.syncStart)
	require.Equal(t, 8*mib, p.syncLen)
	require.Zero(t, p.evictLen)

	// Combined resident + file memory at 370 MiB < 384 MiB (75%): writes out without evicting.
	p = planPageCacheHints(190*mib, 182*mib, 0, container512, 370*mib)
	require.Equal(t, 182*mib, p.syncStart)
	require.Equal(t, 8*mib, p.syncLen)
	require.Zero(t, p.evictLen)

	// Combined memory at 456 MiB > 384 MiB (excess 72 MiB):
	// evicts [0, 72 MiB) which is already written out (<= 248 MiB) and leaves newest 32 MiB hot.
	p = planPageCacheHints(256*mib, 248*mib, 0, container512, 456*mib)
	require.Equal(t, 248*mib, p.syncStart)
	require.Equal(t, 8*mib, p.syncLen)
	require.Equal(t, int64(0), p.evictStart)
	require.Equal(t, 72*mib, p.evictLen)
	require.Equal(t, 72*mib, p.newEvictedOff)

	// Subsequent eviction re-hints up to 64 MiB before prevEvicted so pages
	// that finished async writeback since the prior call are dropped cleanly.
	p = planPageCacheHints(280*mib, 272*mib, 100*mib, container512, 424*mib)
	require.Equal(t, 36*mib, p.evictStart)
	require.Equal(t, 104*mib, p.evictLen)
	require.Equal(t, 140*mib, p.newEvictedOff)

	// Extreme memory pressure (500 MiB): never evicts past prevSynced or into
	// the newest 32 MiB hot tail.
	p = planPageCacheHints(64*mib, 56*mib, 0, container512, 500*mib)
	require.Equal(t, 56*mib, p.syncStart)
	require.Equal(t, 8*mib, p.syncLen)
	require.Equal(t, int64(0), p.evictStart)
	require.Equal(t, 32*mib, p.evictLen)
	require.Equal(t, 32*mib, p.newEvictedOff)
}
