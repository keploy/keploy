//go:build !race

package proxy

import (
	"runtime"
	"sync"
)

// init installs same-goroutine round-lock re-entry detection for non-race
// `go test` binaries so re-entry panics loudly in tests without paying
// runtime.Stack's allocation and stack-walk cost in production builds.
func init() {
	var owners sync.Map // *roundMutex -> int64 (owning goroutine ID)
	roundMutexLockHook = func(l *roundMutex) {
		gid := currentGoroutineID()
		if gid != 0 {
			if cur, ok := owners.Load(l); ok && cur.(int64) == gid {
				panic("proxy: MockManager round lock re-entered by the goroutine already holding it")
			}
		}
		l.Mutex.Lock()
		if gid != 0 {
			owners.Store(l, gid)
		}
	}
	roundMutexUnlockHook = func(l *roundMutex) {
		owners.Delete(l)
		l.Mutex.Unlock()
	}
}

// currentGoroutineID parses the calling goroutine's ID from runtime.Stack.
// Because runtime.Stack escapes buf to the heap and walks/symbolizes the
// goroutine's stack on every call, this helper is compiled only into test and
// -race binaries (never production builds). Returns 0 if the header does not
// match the expected "goroutine <id> " prefix.
func currentGoroutineID() int64 {
	var buf [64]byte
	n := runtime.Stack(buf[:], false)
	const prefix = "goroutine "
	if n <= len(prefix) {
		return 0
	}
	for i := 0; i < len(prefix); i++ {
		if buf[i] != prefix[i] {
			return 0
		}
	}
	var id int64
	parsed := false
	for i := len(prefix); i < n; i++ {
		c := buf[i]
		if c < '0' || c > '9' {
			break
		}
		id = id*10 + int64(c-'0')
		parsed = true
	}
	if !parsed {
		return 0
	}
	return id
}
