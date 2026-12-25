package utils

import "sync/atomic"

var nativeCommandWrapper atomic.Pointer[func(string) string]

// SetNativeCommandWrapper installs (or clears, when fn is nil) an embedder
// hook that transforms a Native application command string right before
// ExecuteCommand launches it (after callers have inspected the original
// command for language detection, coverage instrumentation, or help text).
// Only invoked when kind == Native; pre/post scripts (Empty) and container
// commands (DockerRun, DockerCompose) are never passed to it.
func SetNativeCommandWrapper(fn func(string) string) {
	if fn == nil {
		nativeCommandWrapper.Store(nil)
		return
	}
	nativeCommandWrapper.Store(&fn)
}

func wrapNativeCommand(kind CmdType, userCmd string) string {
	if kind != Native {
		return userCmd
	}
	if p := nativeCommandWrapper.Load(); p != nil && *p != nil {
		if wrapped := (*p)(userCmd); wrapped != "" {
			return wrapped
		}
	}
	return userCmd
}
