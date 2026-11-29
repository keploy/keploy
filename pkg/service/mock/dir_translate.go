package mock

import "sync"

var (
	windowDirTranslatorMu sync.RWMutex
	windowDirTranslator   func(dir string) string
)

// SetWindowDirTranslator installs an optional hook that translates a test
// window's folder reported by an in-container test process (for example
// "/workspace/pkg/orders") back to its host path before setName makes it
// relative to the host repository root. Passing nil clears the hook.
//
// Native runs leave this nil (zero overhead and unchanged behavior).
// Enterprise installs it when running a Docker mock command whose project
// directory maps to a container path.
func SetWindowDirTranslator(fn func(dir string) string) {
	windowDirTranslatorMu.Lock()
	windowDirTranslator = fn
	windowDirTranslatorMu.Unlock()
}

func translateWindowDir(dir string) string {
	if dir == "" {
		return ""
	}
	windowDirTranslatorMu.RLock()
	fn := windowDirTranslator
	windowDirTranslatorMu.RUnlock()
	if fn == nil {
		return dir
	}
	return fn(dir)
}
