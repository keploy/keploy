package http

import (
	"context"
	"net"
	"sync"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// KeepAliveDelegator inspects a complete framed HTTP/1 request on a keep-alive
// connection and optionally handles it with a specialized protocol parser
// (such as SQS over HTTP/1) before HTTP matching runs. Returning handled=true
// indicates the delegator wrote the response (or returned a non-nil error).
type KeepAliveDelegator func(
	ctx context.Context,
	logger *zap.Logger,
	clientConn net.Conn,
	reqBuf []byte,
	dstCfg *models.ConditionalDstCfg,
	mockDb integrations.MockMemDb,
	opts models.OutgoingOptions,
) (handled bool, err error)

var keepAliveDelegators struct {
	mu  sync.RWMutex
	fns []KeepAliveDelegator
}

// RegisterKeepAliveDelegator registers fn to intercept sub-protocol requests
// arriving on an HTTP/1 keep-alive connection.
func RegisterKeepAliveDelegator(fn KeepAliveDelegator) {
	if fn == nil {
		return
	}
	keepAliveDelegators.mu.Lock()
	defer keepAliveDelegators.mu.Unlock()
	keepAliveDelegators.fns = append(keepAliveDelegators.fns, fn)
}

func delegateKeepAliveRequest(
	ctx context.Context,
	logger *zap.Logger,
	clientConn net.Conn,
	reqBuf []byte,
	dstCfg *models.ConditionalDstCfg,
	mockDb integrations.MockMemDb,
	opts models.OutgoingOptions,
) (bool, error) {
	keepAliveDelegators.mu.RLock()
	fns := keepAliveDelegators.fns
	keepAliveDelegators.mu.RUnlock()
	for _, fn := range fns {
		if handled, err := fn(ctx, logger, clientConn, reqBuf, dstCfg, mockDb, opts); handled || err != nil {
			return true, err
		}
	}
	return false, nil
}
