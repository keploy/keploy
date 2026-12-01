package agent

import "go.keploy.io/server/v3/pkg/agent/winproc"

// descendsByCreation reports whether pid is ancestor or one of its
// descendants, delegating to the shared creation-time lineage walk.
func descendsByCreation(pid, ancestor int, parent func(pid int) (int, bool), created func(pid int) (uint64, bool)) bool {
	return winproc.DescendsByCreation(pid, ancestor, parent, created)
}

// directChild is child's creation time when it is a live process whose
// parent is parent, itself a live process created no later than it; false
// otherwise.
func directChild(child, parent int, parentOf func(pid int) (int, bool), created func(pid int) (uint64, bool)) (uint64, bool) {
	return winproc.DirectChild(child, parent, parentOf, created)
}
