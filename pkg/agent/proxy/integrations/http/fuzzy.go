package http

import "errors"

// errClientGone is what a match returns when its client left before it ended.
var errClientGone = errors.New("the client left before its call was matched")
