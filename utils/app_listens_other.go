//go:build !linux

package utils

// appTreeSnapshotOf is not implemented off Linux: Supported is false so
// callers report honestly that process-tree inspection is unavailable on this OS
// instead of falsely claiming no listening ports exist.
func appTreeSnapshotOf(int, uint64) AppTreeState { return AppTreeState{} }
