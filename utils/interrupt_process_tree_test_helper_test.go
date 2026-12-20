package utils

import (
	"syscall"

	"go.uber.org/zap"
)

// InterruptProcessTreeKilled is a test helper wrapping interruptProcessTree
// without tracking reached processes.
func InterruptProcessTreeKilled(logger *zap.Logger, ppid int, sig syscall.Signal) (killed string, err error) {
	killed, _, err = interruptProcessTree(logger, ppid, sig, nil, false, nil)
	return killed, err
}
