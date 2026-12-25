//go:build race

package proxy

import "testing"

func disableRoundMutexHookForBench(b *testing.B) {
	b.Helper()
}
