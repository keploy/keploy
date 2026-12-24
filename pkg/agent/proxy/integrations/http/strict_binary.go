package http

import (
	"context"
	"sync/atomic"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// isBinaryBytes reports whether b is non-empty and not valid UTF-8.
// Binary payloads (such as archives, images, or compressed blobs) are not
// parsed by format; text payloads (valid UTF-8) stay strictly compared.
func isBinaryBytes(b []byte) bool {
	return len(b) > 0 && !utf8.Valid(b)
}

// inputMayBeBinary reports whether input carries non-UTF-8 binary bytes
// (either as the whole body or inside a multipart part, which also makes the
// enclosing body invalid UTF-8).
func inputMayBeBinary(input *req) bool {
	return input != nil && isBinaryBytes(input.body)
}

// strictDiffBinary compares input against m like strictDiff, except non-UTF-8
// binary bodies (and non-UTF-8 binary parts of multipart requests with equal
// part metadata/media type) are not compared byte-for-byte. Method, path,
// query, headers/Content-Type media type, and all text/JSON/form bodies and
// parts remain strictly compared.
func strictDiffBinary(ctx context.Context, input *req, live destination, m *models.Mock, n strictNoise) []strictField {
	return strictDiffCore(ctx, input, live, m, n, nil, nil, true)
}

// strictBinaryFits returns all candidates in pool (in pool order) that fit
// input when differing non-UTF-8 binary bodies or binary multipart parts are
// not compared. Callers run exact strictFits first so byte-equal binary bodies
// always win ahead of this fallback.
func strictBinaryFits(ctx context.Context, input *req, live destination, pool []*models.Mock, n strictNoise) ([]*models.Mock, error) {
	var fits []*models.Mock
	for _, m := range pool {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		if len(strictDiffBinary(ctx, input, live, m, n)) == 0 {
			fits = append(fits, m)
		}
	}
	return fits, nil
}

type binaryBodyNoticeSlot struct{}

type binaryBodyNoticeState struct {
	emitted atomic.Bool
}

// emitBinaryBodyNoticeOnce emits ONE Info notice per test set the first time
// a binary body (or binary multipart part) is answered via the non-UTF-8
// binary fallback, and logs at Debug thereafter. Resets automatically when
// the store stages a new set via WhenRestaged. Never logs body bytes.
func (h *HTTP) emitBinaryBodyNoticeOnce(mockDb integrations.MockMemDb, input *req, served *models.Mock) {
	if h.Logger == nil || served == nil {
		return
	}
	var state *binaryBodyNoticeState
	if v, ok := integrations.Keep(mockDb, binaryBodyNoticeSlot{}, func() any {
		return &binaryBodyNoticeState{}
	}); ok {
		state = v.(*binaryBodyNoticeState)
		integrations.WhenRestaged(mockDb, binaryBodyNoticeSlot{}, func() {
			state.emitted.Store(false)
		})
	}
	first := false
	if state != nil {
		first = state.emitted.CompareAndSwap(false, true)
	} else {
		first = h.binaryBodyNoticeOnce.CompareAndSwap(false, true)
	}
	pathShape := ""
	if input != nil {
		pathShape = utils.URLPathShape(input.url)
	}
	if first {
		h.Logger.Info("binary body differs, not compared",
			zap.String("mock", served.Name),
			zap.String("path", pathShape))
		return
	}
	h.Logger.Debug("binary body differs, not compared",
		zap.String("mock", served.Name),
		zap.String("path", pathShape))
}
