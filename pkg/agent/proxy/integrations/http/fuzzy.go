package http

import (
	"errors"
	"runtime"
	"sync"
)

const (
	// heavyCallBytes is the most a call may weigh and be matched
	// beside any number of others: its body and the recordings of its
	// method.
	heavyCallBytes = 1 << 20
)

// errClientGone is what a match returns when its client left before it ended.
var errClientGone = errors.New("the client left before its call was matched")

// heavyTurns holds a turn for each heavy call being matched: GOMAXPROCS of
// them, read at the first heavy call.
var heavyTurns = sync.OnceValue(func() chan struct{} {
	return make(chan struct{}, runtime.GOMAXPROCS(0))
})
