//go:build race

package manager

import "time"

const asgardLockHoldLimit = 120 * time.Millisecond
