package models

import (
	"context"
	"errors"
)

// AgentCaller makes an authenticated HTTP request to the keploy agent the
// client is bound to, using the same base URI, transport, and bearer token
// as StoreMocks itself. path is relative to the agent base URI (for example,
// "/redaction/needs").
type AgentCaller interface {
	Call(ctx context.Context, method, path string, body []byte) (status int, resp []byte, err error)
}

// StoreMocksPrelude runs inside StoreMocks right after filtering mocks to
// AgentBound and before uploading them to the agent. A non-nil error becomes
// StoreMocks's error without uploading any mock.
type StoreMocksPrelude func(ctx context.Context, agent AgentCaller, filtered, unfiltered []*Mock) error

// StoreMocksPreludeSetter is implemented by an instrumentation or agent client
// that accepts a StoreMocksPrelude.
type StoreMocksPreludeSetter interface {
	SetStoreMocksPrelude(p StoreMocksPrelude)
}

// ErrStoreMocksPreludeUnsupported is returned by Replayer.SetStoreMocksPrelude
// when the replayer's instrumentation does not implement StoreMocksPreludeSetter.
var ErrStoreMocksPreludeUnsupported = errors.New("instrumentation does not support StoreMocksPrelude")
