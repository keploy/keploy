package telemetry

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
)

const (
	defaultHTTPTimeout    = 2 * time.Second
	maxPostAttempts       = 3
	defaultRetryBaseDelay = 150 * time.Millisecond
	defaultRetryMaxDelay  = 2 * time.Second
	maxResponseDrainBytes = 64 * 1024
)

func defaultHTTPClient() *http.Client {
	return &http.Client{Timeout: defaultHTTPTimeout}
}

func (tel *Telemetry) httpClient() *http.Client {
	if tel != nil && tel.client != nil {
		return tel.client
	}
	return defaultHTTPClient()
}

func isRetryableStatus(statusCode int) bool {
	return statusCode == http.StatusTooManyRequests || (statusCode >= 500 && statusCode <= 599)
}

type retryAfterKind int

const (
	// retryAfterNone indicates a missing, empty, unparseable, or non-positive
	// Retry-After header.
	retryAfterNone retryAfterKind = iota
	// retryAfterWithinCap indicates an explicit positive Retry-After duration
	// satisfying 0 < delay <= maxDelay.
	retryAfterWithinCap
	// retryAfterAboveCap indicates an explicit Retry-After duration exceeding
	// maxDelay (including overflowing delay-seconds values).
	retryAfterAboveCap
)

// parseRetryAfterSeconds parses an RFC 9110 Retry-After delay-seconds value
// (ASCII digits only). It returns (secs, false, true) for an unsigned integer
// fitting in uint32, (0, true, true) for an all-digit value exceeding 2^32-1
// seconds (which exceeds any retry cap and maps to retryAfterAboveCap), and
// (0, false, false) otherwise.
func parseRetryAfterSeconds(s string) (secs uint64, overflow bool, ok bool) {
	if s == "" {
		return 0, false, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false, false
		}
	}
	secs, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		// All bytes are ASCII digits, so ParseUint only fails when the value
		// exceeds 2^32-1.
		return 0, true, true
	}
	return secs, false, true
}

// parseRetryAfter parses an RFC 9110 Retry-After header supporting both
// positive ASCII integer delay-seconds and HTTP-date values evaluated relative
// to now. Empty, unparseable, or non-positive values return
// (0, retryAfterNone). Positive values <= maxDelay return
// (delay, retryAfterWithinCap). Positive values > maxDelay (including
// overflowing delay-seconds) return (0, retryAfterAboveCap) so callers give up
// instead of retrying inside the server's requested wait window.
func parseRetryAfter(raw string, now time.Time, maxDelay time.Duration) (time.Duration, retryAfterKind) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, retryAfterNone
	}
	if secs, overflow, ok := parseRetryAfterSeconds(s); ok {
		if overflow {
			return 0, retryAfterAboveCap
		}
		if secs == 0 {
			return 0, retryAfterNone
		}
		if maxDelay <= 0 {
			return 0, retryAfterAboveCap
		}
		maxSecs := uint64(maxDelay / time.Second)
		if secs > maxSecs {
			return 0, retryAfterAboveCap
		}
		return time.Duration(secs) * time.Second, retryAfterWithinCap
	}

	target, err := http.ParseTime(s)
	if err != nil {
		return 0, retryAfterNone
	}
	delay := target.Sub(now)
	if delay <= 0 {
		return 0, retryAfterNone
	}
	if maxDelay <= 0 || delay > maxDelay {
		return 0, retryAfterAboveCap
	}
	return delay, retryAfterWithinCap
}

// retryBackoff computes the bounded exponential backoff delay after a failed
// 0-indexed attempt (baseDelay * 2^attempt, clamped to maxDelay).
func retryBackoff(attempt int, baseDelay, maxDelay time.Duration) time.Duration {
	if baseDelay <= 0 {
		return 0
	}
	delay := baseDelay
	for i := 0; i < attempt; i++ {
		if maxDelay > 0 && delay > maxDelay/2 {
			return maxDelay
		}
		delay *= 2
	}
	if maxDelay > 0 && delay > maxDelay {
		return maxDelay
	}
	return delay
}

// retryDelayForResponse decides whether a retryable HTTP status should be
// retried and computes the wait duration before the next attempt.
//
// For HTTP 429, retries proceed only when an explicit positive Retry-After
// header parses within maxDelay; missing, non-positive, unparseable, or
// above-cap headers give up immediately.
//
// For 5xx responses, an explicit Retry-After exceeding maxDelay gives up
// immediately rather than retrying inside the server's requested wait window;
// a valid positive Retry-After within maxDelay is honored; missing,
// non-positive, or unparseable headers fall back to exponential backoff.
func retryDelayForResponse(statusCode int, retryAfterHeader string, attempt int, now time.Time, baseDelay, maxDelay time.Duration) (time.Duration, bool) {
	delay, kind := parseRetryAfter(retryAfterHeader, now, maxDelay)
	if statusCode == http.StatusTooManyRequests {
		if kind != retryAfterWithinCap {
			return 0, false
		}
		return delay, true
	}
	switch kind {
	case retryAfterAboveCap:
		return 0, false
	case retryAfterWithinCap:
		return delay, true
	default:
		return retryBackoff(attempt, baseDelay, maxDelay), true
	}
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	if d <= 0 {
		return true
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// postEvent ensures event carries a stable UUID v4 EventID (preserving any
// caller-supplied non-empty value), marshals it once, and POSTs it to
// targetURL with bounded retries on transport errors, 5xx responses (giving up
// when an explicit Retry-After exceeds maxDelay), and 429 responses carrying an
// explicit positive Retry-After within maxDelay.
func (tel *Telemetry) postEvent(ctx context.Context, targetURL string, event models.TeleEvent) bool {
	if ctx.Err() != nil {
		return false
	}
	if strings.TrimSpace(event.EventID) == "" {
		event.EventID = uuid.NewString()
	}

	bin, err := marshalEvent(event)
	if err != nil {
		return false
	}

	client := tel.httpClient()
	baseDelay := tel.retryBaseDelay
	if baseDelay <= 0 {
		baseDelay = defaultRetryBaseDelay
	}
	maxDelay := tel.retryMaxDelay
	if maxDelay <= 0 {
		maxDelay = defaultRetryMaxDelay
	}
	sleep := tel.sleepFn
	if sleep == nil {
		sleep = sleepWithContext
	}
	now := tel.nowFn
	if now == nil {
		now = currentNow
	}

	for attempt := 0; attempt < maxPostAttempts; attempt++ {
		if ctx.Err() != nil {
			return false
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(bin))
		if err != nil {
			return false
		}
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		utils.SetClientVersionHeadersFor(req.Header, event.KeployVersion, event.Edition)

		var delay time.Duration
		resp, err := client.Do(req)
		if err != nil {
			if resp != nil && resp.Body != nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseDrainBytes))
				_ = resp.Body.Close()
			}
			if ctx.Err() != nil {
				return false
			}
			delay = retryBackoff(attempt, baseDelay, maxDelay)
		} else {
			statusCode := resp.StatusCode
			retryAfterHeader := resp.Header.Get("Retry-After")
			if resp.Body != nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseDrainBytes))
				_ = resp.Body.Close()
			}
			if !isRetryableStatus(statusCode) {
				return statusCode >= 200 && statusCode < 300
			}
			var shouldRetry bool
			delay, shouldRetry = retryDelayForResponse(statusCode, retryAfterHeader, attempt, now(), baseDelay, maxDelay)
			if !shouldRetry {
				return false
			}
		}

		if attempt == maxPostAttempts-1 {
			return false
		}
		if !sleep(ctx, delay) {
			return false
		}
	}
	return false
}
