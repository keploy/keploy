//go:build !race

package proxy

import "testing"

func disableRoundMutexHookForBench(b *testing.B) {
	b.Helper()
	origLock, origUnlock := roundMutexLockHook, roundMutexUnlockHook
	roundMutexLockHook, roundMutexUnlockHook = nil, nil
	b.Cleanup(func() {
		roundMutexLockHook, roundMutexUnlockHook = origLock, origUnlock
	})
}
