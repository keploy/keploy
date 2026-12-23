package http

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/neterr"
	"go.uber.org/zap"
)

const errMsgServerClosedIdle = "http: server closed idle connection"

// postIdempotentJSON sends an idempotent JSON setup POST to the agent.
//
// Go's net/http.Transport does not retry a plain POST (without an
// Idempotency-Key header marker) on a reused keep-alive connection when the
// connection is closed or reset before any response byte arrives (for example
// a Windows loopback reset / WSAECONNRESET or an idle close race). For
// idempotent replay-setup POSTs, retry ONCE on an ownConnection (a fresh TCP
// connection for HTTP/HTTPS agent URIs) when and only when:
//   - the first attempt actually reused a pooled connection (GotConn.Reused),
//   - zero response bytes were received (GotFirstResponseByte never fired),
//   - the error is a peer reset, broken pipe, EOF, or idle-close error, and
//   - the caller's context is still live.
//
// Any other failure (a fresh-connection reset, a reset after any response byte,
// an HTTP error status, a cancelled context, a timeout, or a failure on the
// retry) fails closed without retrying. Non-idempotent POSTs must never call
// this helper.
func (a *AgentClient) postIdempotentJSON(ctx context.Context, url string, body []byte) (*http.Response, error) {
	var (
		reused       atomic.Bool
		gotFirstByte atomic.Bool
	)
	trace := &httptrace.ClientTrace{
		// Clear reused before each Transport connection attempt so an internal
		// Transport retry that dials a fresh connection cannot inherit Reused=true
		// from an earlier pooled attempt that failed before GotConn fired again.
		GetConn: func(string) {
			reused.Store(false)
		},
		GotConn: func(info httptrace.GotConnInfo) {
			reused.Store(info.Reused)
		},
		GotFirstResponseByte: func() {
			gotFirstByte.Store(true)
		},
	}
	req, err := newAgentRequest(httptrace.WithClientTrace(ctx, trace), http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := doAgent(&a.client, req)
	if err == nil {
		return res, nil
	}
	if res != nil && res.Body != nil {
		_ = res.Body.Close()
	}
	if !reused.Load() || gotFirstByte.Load() || !isReusedConnResetBeforeResponse(ctx, err) {
		return nil, err
	}
	retryReq, retryErr := newAgentRequest(ctx, http.MethodPost, url, bytes.NewReader(body))
	if retryErr != nil {
		return nil, err
	}
	retryReq.Header.Set("Content-Type", "application/json")
	own := a.ownConnection()
	retryRes, retryDoErr := doAgent(&own, retryReq)
	if retryDoErr != nil {
		if retryRes != nil && retryRes.Body != nil {
			_ = retryRes.Body.Close()
		}
		return nil, fmt.Errorf("%w (sent again after: %w)", retryDoErr, err)
	}
	if a.logger != nil {
		a.logger.Info("retried idempotent agent setup POST on a fresh connection after reused connection reset",
			zap.Error(err))
	}
	return retryRes, nil
}

// isReusedConnResetBeforeResponse reports whether err represents a reused
// keep-alive connection being closed or reset before any response byte arrived,
// across Linux, macOS, and Windows.
func isReusedConnResetBeforeResponse(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	// net.ErrClosed covers the keep-alive idle-close write race in
	// net/http.Transport where readLoop closes the connection on peer FIN/RST
	// before writeLoop finishes writing the request.
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	// neterr.IsPeerReset (not just IsConnReset) is intentional here: these are
	// idempotent local-agent setup POSTs before any response byte, and Winsock
	// reports a peer FIN-then-RST idle-close race on loopback as WSAECONNABORTED
	// (10053) / ERROR_NETNAME_DELETED (64) / ERROR_CONNECTION_ABORTED (1236) in
	// addition to WSAECONNRESET (10054).
	if neterr.IsPeerReset(err) || neterr.IsBrokenPipe(err) {
		return true
	}
	return isServerClosedIdleErr(err)
}

// isServerClosedIdleErr walks the error tree for net/http's unexported
// errServerClosedIdle ("http: server closed idle connection"), including when
// wrapped by ShownAgentURIError / agentRequestFailed whose Error() hides the
// inner message while Unwrap() preserves it.
func isServerClosedIdleErr(err error) bool {
	if err == nil {
		return false
	}
	if err.Error() == errMsgServerClosedIdle {
		return true
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		for _, sub := range multi.Unwrap() {
			if isServerClosedIdleErr(sub) {
				return true
			}
		}
		return false
	}
	return isServerClosedIdleErr(errors.Unwrap(err))
}
