package winproc

// DescendsMaxDepth bounds parent-chain traversal against cycles or
// pathological process trees.
const DescendsMaxDepth = 64

// DescendsByCreation reports whether pid is ancestor or one of its
// descendants. It follows parent up to DescendsMaxDepth links and accepts each
// parent only while it is a live process created no later than its child
// (created returns a live process's creation time). On Windows a process keeps
// the PID of an exited parent and a later process can reuse that PID, so
// checking parentCreated <= childCreated (equal times allowed for clock-tick
// granularity) prevents false lineage through recycled PIDs. Non-positive PIDs
// (including Windows System Idle PID 0) never match.
func DescendsByCreation(pid, ancestor int, parent func(pid int) (int, bool), created func(pid int) (uint64, bool)) bool {
	if pid <= 0 || ancestor <= 0 {
		return false
	}
	if pid == ancestor {
		return true
	}
	born, alive := created(pid)
	if !alive {
		return false
	}
	for i := 0; i < DescendsMaxDepth; i++ {
		ppid, found := parent(pid)
		if !found || ppid <= 0 || ppid == pid {
			return false
		}
		pborn, alive := created(ppid)
		if !alive || pborn > born {
			return false
		}
		if ppid == ancestor {
			return true
		}
		pid, born = ppid, pborn
	}
	return false
}

// DirectChild returns child's creation time when it is a live process whose
// parent is parent, itself a live process created no later than it; false
// otherwise. The child's time is read first so a child that exits while it is
// checked is answered with its own time, which a later process reusing that
// PID will not have.
func DirectChild(child, parent int, parentOf func(pid int) (int, bool), created func(pid int) (uint64, bool)) (uint64, bool) {
	if child <= 0 || parent <= 0 || child == parent {
		return 0, false
	}
	born, alive := created(child)
	if !alive {
		return 0, false
	}
	ppid, found := parentOf(child)
	if !found || ppid != parent {
		return 0, false
	}
	pborn, alive := created(parent)
	if !alive || pborn > born {
		return 0, false
	}
	return born, true
}
