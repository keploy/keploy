//go:build !race

package proxy

import "sync"

// roundMutex is a thin sync.Mutex wrapper in non-race production builds so
// round.mu.Lock and Unlock add no runtime.Stack walk or heap allocation on the
// replay consume path. Test binaries install same-goroutine re-entry checks via
// exact_round_mutex_test.go; -race binaries compile exact_round_mutex_race.go
// with the re-entry guard always active.
type roundMutex struct {
	sync.Mutex
}

// roundMutexLockHook and roundMutexUnlockHook are nil in production binaries
// and installed by exact_round_mutex_test.go in non-race test binaries.
var (
	roundMutexLockHook   func(l *roundMutex)
	roundMutexUnlockHook func(l *roundMutex)
)

func (l *roundMutex) Lock() {
	if fn := roundMutexLockHook; fn != nil {
		fn(l)
		return
	}
	l.Mutex.Lock()
}

func (l *roundMutex) Unlock() {
	if fn := roundMutexUnlockHook; fn != nil {
		fn(l)
		return
	}
	l.Mutex.Unlock()
}
