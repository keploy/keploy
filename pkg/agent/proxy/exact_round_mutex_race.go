//go:build race

package proxy

import (
	"runtime"
	"sync"
	"sync/atomic"
)

// roundMutex wraps sync.Mutex for roundState in -race builds and panics loudly
// if the goroutine already holding it tries to lock it again, preventing silent
// single-goroutine self-deadlocks on round.mu.
type roundMutex struct {
	sync.Mutex
	owner atomic.Int64
}

func (l *roundMutex) Lock() {
	gid := currentGoroutineID()
	if gid != 0 && l.owner.Load() == gid {
		panic("proxy: MockManager round lock re-entered by the goroutine already holding it")
	}
	l.Mutex.Lock()
	l.owner.Store(gid)
}

func (l *roundMutex) Unlock() {
	l.owner.Store(0)
	l.Mutex.Unlock()
}

// currentGoroutineID parses the calling goroutine's ID from runtime.Stack.
// Because runtime.Stack escapes buf to the heap and walks/symbolizes the
// goroutine's stack on every call, this helper is compiled only into -race and
// test binaries (never production builds). Returns 0 if the header does not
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
