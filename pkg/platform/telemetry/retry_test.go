package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

const wantJSONContentType = "application/json; charset=utf-8"

func assertValidUUIDv4(t *testing.T, id string) {
	t.Helper()
	parsed, err := uuid.Parse(id)
	if err != nil {
		t.Fatalf("event_id %q is not a valid UUID: %v", id, err)
	}
	if parsed.Version() != 4 {
		t.Fatalf("event_id %q UUID version = %d, want 4", id, parsed.Version())
	}
	if id != strings.ToLower(id) {
		t.Fatalf("event_id %q is not canonical lowercase UUID", id)
	}
}

func TestParseRetryAfter(t *testing.T) {
	fixedNow := time.Date(2026, time.December, 15, 12, 0, 0, 0, time.UTC)
	fixedNowHalfSec := fixedNow.Add(500 * time.Millisecond)

	cases := []struct {
		name     string
		raw      string
		now      time.Time
		maxDelay time.Duration
		want     time.Duration
		wantKind retryAfterKind
	}{
		{name: "empty", raw: "", now: fixedNow, maxDelay: 2 * time.Second, want: 0, wantKind: retryAfterNone},
		{name: "whitespace", raw: "   \t ", now: fixedNow, maxDelay: 2 * time.Second, want: 0, wantKind: retryAfterNone},
		{name: "zero rejected as non-positive", raw: "0", now: fixedNow, maxDelay: 2 * time.Second, want: 0, wantKind: retryAfterNone},
		{name: "zero padded rejected as non-positive", raw: "00", now: fixedNow, maxDelay: 2 * time.Second, want: 0, wantKind: retryAfterNone},
		{name: "zero with zero maxDelay", raw: "0", now: fixedNow, maxDelay: 0, want: 0, wantKind: retryAfterNone},
		{name: "zero with negative maxDelay", raw: "0", now: fixedNow, maxDelay: -time.Second, want: 0, wantKind: retryAfterNone},
		{name: "within cap 1s", raw: "1", now: fixedNow, maxDelay: 2 * time.Second, want: time.Second, wantKind: retryAfterWithinCap},
		{name: "trimmed digits", raw: " 1 ", now: fixedNow, maxDelay: 2 * time.Second, want: time.Second, wantKind: retryAfterWithinCap},
		{name: "at cap 2s", raw: "2", now: fixedNow, maxDelay: 2 * time.Second, want: 2 * time.Second, wantKind: retryAfterWithinCap},
		{name: "just above cap 3s", raw: "3", now: fixedNow, maxDelay: 2 * time.Second, want: 0, wantKind: retryAfterAboveCap},
		{name: "above cap 60s", raw: "60", now: fixedNow, maxDelay: 2 * time.Second, want: 0, wantKind: retryAfterAboveCap},
		{name: "max uint32", raw: "4294967295", now: fixedNow, maxDelay: 2 * time.Second, want: 0, wantKind: retryAfterAboveCap},
		{name: "beyond uint32 overflow", raw: "4294967296", now: fixedNow, maxDelay: 2 * time.Second, want: 0, wantKind: retryAfterAboveCap},
		{name: "duration overflow boundary", raw: "9223372037", now: fixedNow, maxDelay: 2 * time.Second, want: 0, wantKind: retryAfterAboveCap},
		{name: "max int64", raw: "9223372036854775807", now: fixedNow, maxDelay: 2 * time.Second, want: 0, wantKind: retryAfterAboveCap},
		{name: "max uint64", raw: "18446744073709551615", now: fixedNow, maxDelay: 2 * time.Second, want: 0, wantKind: retryAfterAboveCap},
		{name: "beyond uint64 overflow", raw: "99999999999999999999999999", now: fixedNow, maxDelay: 2 * time.Second, want: 0, wantKind: retryAfterAboveCap},
		{name: "sub-second maxDelay treats 1s as above cap", raw: "1", now: fixedNow, maxDelay: 500 * time.Millisecond, want: 0, wantKind: retryAfterAboveCap},
		{name: "zero maxDelay treats 1s as above cap", raw: "1", now: fixedNow, maxDelay: 0, want: 0, wantKind: retryAfterAboveCap},
		{name: "negative maxDelay treats 1s as above cap", raw: "1", now: fixedNow, maxDelay: -time.Second, want: 0, wantKind: retryAfterAboveCap},
		{name: "negative rejected", raw: "-5", now: fixedNow, maxDelay: 2 * time.Second, want: 0, wantKind: retryAfterNone},
		{name: "plus sign rejected", raw: "+2", now: fixedNow, maxDelay: 2 * time.Second, want: 0, wantKind: retryAfterNone},
		{name: "slash boundary below 0", raw: "/", now: fixedNow, maxDelay: 2 * time.Second, want: 0, wantKind: retryAfterNone},
		{name: "colon boundary above 9", raw: ":", now: fixedNow, maxDelay: 2 * time.Second, want: 0, wantKind: retryAfterNone},
		{name: "non-numeric rejected", raw: "garbage", now: fixedNow, maxDelay: 2 * time.Second, want: 0, wantKind: retryAfterNone},
		{name: "float rejected", raw: "1.5", now: fixedNow, maxDelay: 2 * time.Second, want: 0, wantKind: retryAfterNone},
		{name: "unit suffix rejected", raw: "1s", now: fixedNow, maxDelay: 2 * time.Second, want: 0, wantKind: retryAfterNone},
		{
			name:     "http-date in past rejected as non-positive",
			raw:      fixedNow.Add(-5 * time.Second).Format(http.TimeFormat),
			now:      fixedNow,
			maxDelay: 2 * time.Second,
			want:     0,
			wantKind: retryAfterNone,
		},
		{
			name:     "http-date equal to now rejected as non-positive",
			raw:      fixedNow.Format(http.TimeFormat),
			now:      fixedNow,
			maxDelay: 2 * time.Second,
			want:     0,
			wantKind: retryAfterNone,
		},
		{
			name:     "http-date within cap 1s",
			raw:      fixedNow.Add(time.Second).Format(http.TimeFormat),
			now:      fixedNow,
			maxDelay: 2 * time.Second,
			want:     time.Second,
			wantKind: retryAfterWithinCap,
		},
		{
			name:     "http-date sub-second delta within cap",
			raw:      fixedNow.Add(time.Second).Format(http.TimeFormat),
			now:      fixedNowHalfSec,
			maxDelay: 2 * time.Second,
			want:     500 * time.Millisecond,
			wantKind: retryAfterWithinCap,
		},
		{
			name:     "http-date at cap 2s",
			raw:      fixedNow.Add(2 * time.Second).Format(http.TimeFormat),
			now:      fixedNow,
			maxDelay: 2 * time.Second,
			want:     2 * time.Second,
			wantKind: retryAfterWithinCap,
		},
		{
			name:     "http-date trimmed whitespace within cap",
			raw:      "  " + fixedNow.Add(time.Second).Format(http.TimeFormat) + "  ",
			now:      fixedNow,
			maxDelay: 2 * time.Second,
			want:     time.Second,
			wantKind: retryAfterWithinCap,
		},
		{
			name:     "http-date RFC850 within cap",
			raw:      fixedNow.Add(time.Second).Format(time.RFC850),
			now:      fixedNow,
			maxDelay: 2 * time.Second,
			want:     time.Second,
			wantKind: retryAfterWithinCap,
		},
		{
			name:     "http-date just above cap 3s",
			raw:      fixedNow.Add(3 * time.Second).Format(http.TimeFormat),
			now:      fixedNow,
			maxDelay: 2 * time.Second,
			want:     0,
			wantKind: retryAfterAboveCap,
		},
		{
			name:     "http-date above cap 60s",
			raw:      fixedNow.Add(60 * time.Second).Format(http.TimeFormat),
			now:      fixedNow,
			maxDelay: 2 * time.Second,
			want:     0,
			wantKind: retryAfterAboveCap,
		},
		{
			name:     "http-date far future saturating duration",
			raw:      "Fri, 31 Dec 9999 23:59:59 GMT",
			now:      fixedNow,
			maxDelay: 2 * time.Second,
			want:     0,
			wantKind: retryAfterAboveCap,
		},
		{
			name:     "http-date with zero maxDelay treated as above cap",
			raw:      fixedNow.Add(time.Second).Format(http.TimeFormat),
			now:      fixedNow,
			maxDelay: 0,
			want:     0,
			wantKind: retryAfterAboveCap,
		},
		{
			name:     "http-date with negative maxDelay treated as above cap",
			raw:      fixedNow.Add(time.Second).Format(http.TimeFormat),
			now:      fixedNow,
			maxDelay: -time.Second,
			want:     0,
			wantKind: retryAfterAboveCap,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, kind := parseRetryAfter(tc.raw, tc.now, tc.maxDelay)
			if kind != tc.wantKind || got != tc.want {
				t.Fatalf("parseRetryAfter(%q, %v, %v) = (%v, %v), want (%v, %v)", tc.raw, tc.now, tc.maxDelay, got, kind, tc.want, tc.wantKind)
			}
		})
	}
}

func TestRetryBackoff(t *testing.T) {
	cases := []struct {
		name      string
		attempt   int
		baseDelay time.Duration
		maxDelay  time.Duration
		want      time.Duration
	}{
		{
			name:      "zero baseDelay returns 0",
			attempt:   0,
			baseDelay: 0,
			maxDelay:  2 * time.Second,
			want:      0,
		},
		{
			name:      "negative baseDelay returns 0",
			attempt:   1,
			baseDelay: -100 * time.Millisecond,
			maxDelay:  2 * time.Second,
			want:      0,
		},
		{
			name:      "baseDelay above maxDelay clamps on attempt 0",
			attempt:   0,
			baseDelay: 5 * time.Second,
			maxDelay:  2 * time.Second,
			want:      2 * time.Second,
		},
		{
			name:      "attempt 0 returns baseDelay",
			attempt:   0,
			baseDelay: 150 * time.Millisecond,
			maxDelay:  2 * time.Second,
			want:      150 * time.Millisecond,
		},
		{
			name:      "attempt 1 doubles baseDelay",
			attempt:   1,
			baseDelay: 150 * time.Millisecond,
			maxDelay:  2 * time.Second,
			want:      300 * time.Millisecond,
		},
		{
			name:      "attempt 2 quadruples baseDelay",
			attempt:   2,
			baseDelay: 150 * time.Millisecond,
			maxDelay:  2 * time.Second,
			want:      600 * time.Millisecond,
		},
		{
			name:      "exponential doubling crossing maxDelay/2 clamps to maxDelay",
			attempt:   2,
			baseDelay: 600 * time.Millisecond,
			maxDelay:  2 * time.Second,
			want:      2 * time.Second,
		},
		{
			name:      "large attempt clamps cleanly without overflow",
			attempt:   60,
			baseDelay: 150 * time.Millisecond,
			maxDelay:  2 * time.Second,
			want:      2 * time.Second,
		},
		{
			name:      "non-positive maxDelay leaves exponential delay uncapped",
			attempt:   2,
			baseDelay: 150 * time.Millisecond,
			maxDelay:  0,
			want:      600 * time.Millisecond,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := retryBackoff(tc.attempt, tc.baseDelay, tc.maxDelay)
			if got != tc.want {
				t.Fatalf("retryBackoff(%d, %v, %v) = %v, want %v", tc.attempt, tc.baseDelay, tc.maxDelay, got, tc.want)
			}
		})
	}
}

func TestRetryDelayForResponse(t *testing.T) {
	fixedNow := time.Date(2026, time.December, 15, 12, 0, 0, 0, time.UTC)
	baseDelay := 150 * time.Millisecond
	maxDelay := 2 * time.Second

	cases := []struct {
		name       string
		status     int
		retryAfter string
		attempt    int
		wantDelay  time.Duration
		wantRetry  bool
	}{
		{name: "429 missing gives up", status: http.StatusTooManyRequests, retryAfter: "", attempt: 0, wantDelay: 0, wantRetry: false},
		{name: "429 zero gives up", status: http.StatusTooManyRequests, retryAfter: "0", attempt: 0, wantDelay: 0, wantRetry: false},
		{name: "429 negative gives up", status: http.StatusTooManyRequests, retryAfter: "-1", attempt: 0, wantDelay: 0, wantRetry: false},
		{name: "429 garbage gives up", status: http.StatusTooManyRequests, retryAfter: "garbage", attempt: 0, wantDelay: 0, wantRetry: false},
		{name: "429 past date gives up", status: http.StatusTooManyRequests, retryAfter: fixedNow.Add(-time.Second).Format(http.TimeFormat), attempt: 0, wantDelay: 0, wantRetry: false},
		{name: "429 integer above cap gives up", status: http.StatusTooManyRequests, retryAfter: "60", attempt: 0, wantDelay: 0, wantRetry: false},
		{name: "429 max uint32 above cap gives up", status: http.StatusTooManyRequests, retryAfter: "4294967295", attempt: 0, wantDelay: 0, wantRetry: false},
		{name: "429 uint32 overflow above cap gives up", status: http.StatusTooManyRequests, retryAfter: "4294967296", attempt: 0, wantDelay: 0, wantRetry: false},
		{name: "429 date above cap gives up", status: http.StatusTooManyRequests, retryAfter: fixedNow.Add(60 * time.Second).Format(http.TimeFormat), attempt: 0, wantDelay: 0, wantRetry: false},
		{name: "429 valid integer within cap retries", status: http.StatusTooManyRequests, retryAfter: "1", attempt: 0, wantDelay: time.Second, wantRetry: true},
		{name: "429 valid date within cap retries", status: http.StatusTooManyRequests, retryAfter: fixedNow.Add(2 * time.Second).Format(http.TimeFormat), attempt: 0, wantDelay: 2 * time.Second, wantRetry: true},
		{name: "503 missing falls back to backoff", status: http.StatusServiceUnavailable, retryAfter: "", attempt: 1, wantDelay: 300 * time.Millisecond, wantRetry: true},
		{name: "503 zero falls back to backoff", status: http.StatusServiceUnavailable, retryAfter: "0", attempt: 0, wantDelay: 150 * time.Millisecond, wantRetry: true},
		{name: "503 invalid falls back to backoff", status: http.StatusServiceUnavailable, retryAfter: "garbage", attempt: 0, wantDelay: 150 * time.Millisecond, wantRetry: true},
		{name: "503 past date falls back to backoff", status: http.StatusServiceUnavailable, retryAfter: fixedNow.Add(-5 * time.Second).Format(http.TimeFormat), attempt: 0, wantDelay: 150 * time.Millisecond, wantRetry: true},
		{name: "503 valid integer within cap honored", status: http.StatusServiceUnavailable, retryAfter: "1", attempt: 0, wantDelay: time.Second, wantRetry: true},
		{name: "503 valid date within cap honored", status: http.StatusServiceUnavailable, retryAfter: fixedNow.Add(time.Second).Format(http.TimeFormat), attempt: 0, wantDelay: time.Second, wantRetry: true},
		{name: "503 integer above cap gives up", status: http.StatusServiceUnavailable, retryAfter: "60", attempt: 0, wantDelay: 0, wantRetry: false},
		{name: "503 max uint32 above cap gives up", status: http.StatusServiceUnavailable, retryAfter: "4294967295", attempt: 0, wantDelay: 0, wantRetry: false},
		{name: "503 uint32 overflow above cap gives up", status: http.StatusServiceUnavailable, retryAfter: "4294967296", attempt: 0, wantDelay: 0, wantRetry: false},
		{name: "503 overflow above cap gives up", status: http.StatusServiceUnavailable, retryAfter: "99999999999999999999999999", attempt: 0, wantDelay: 0, wantRetry: false},
		{name: "503 date above cap gives up", status: http.StatusServiceUnavailable, retryAfter: fixedNow.Add(60 * time.Second).Format(http.TimeFormat), attempt: 0, wantDelay: 0, wantRetry: false},
		{name: "502 integer above cap gives up", status: http.StatusBadGateway, retryAfter: "60", attempt: 0, wantDelay: 0, wantRetry: false},
		{name: "504 date above cap gives up", status: http.StatusGatewayTimeout, retryAfter: fixedNow.Add(10 * time.Second).Format(http.TimeFormat), attempt: 0, wantDelay: 0, wantRetry: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotDelay, gotRetry := retryDelayForResponse(tc.status, tc.retryAfter, tc.attempt, fixedNow, baseDelay, maxDelay)
			if gotRetry != tc.wantRetry || gotDelay != tc.wantDelay {
				t.Fatalf("retryDelayForResponse(%d, %q, %d) = (%v, %v), want (%v, %v)", tc.status, tc.retryAfter, tc.attempt, gotDelay, gotRetry, tc.wantDelay, tc.wantRetry)
			}
		})
	}
}

func TestSleepWithContext(t *testing.T) {
	t.Run("zero duration with live ctx returns true", func(t *testing.T) {
		if !sleepWithContext(context.Background(), 0) {
			t.Fatal("sleepWithContext(live, 0) = false, want true")
		}
	})

	t.Run("negative duration with live ctx returns true", func(t *testing.T) {
		if !sleepWithContext(context.Background(), -time.Millisecond) {
			t.Fatal("sleepWithContext(live, -1ms) = false, want true")
		}
	})

	t.Run("positive timer completion returns true", func(t *testing.T) {
		if !sleepWithContext(context.Background(), 5*time.Millisecond) {
			t.Fatal("sleepWithContext(live, 5ms) = false, want true")
		}
	})

	t.Run("already canceled ctx returns false even for zero duration", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if sleepWithContext(ctx, 0) {
			t.Fatal("sleepWithContext(canceled, 0) = true, want false")
		}
		if sleepWithContext(ctx, time.Second) {
			t.Fatal("sleepWithContext(canceled, 1s) = true, want false")
		}
	})

	t.Run("cancels during sleep promptly", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		start := time.Now()
		if sleepWithContext(ctx, 2*time.Second) {
			t.Fatal("sleepWithContext returned true despite ctx cancellation")
		}
		if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
			t.Fatalf("sleepWithContext took %v after 20ms ctx cancellation, want prompt abort", elapsed)
		}
	})
}

func TestDefaultHTTPClientTimeout(t *testing.T) {
	t.Run("NewTelemetry sets bounded 2s client timeout", func(t *testing.T) {
		tel := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.12.0", InstallationID: "inst-timeout"})
		if tel.client == nil {
			t.Fatal("NewTelemetry().client is nil, want bounded http.Client")
		}
		if tel.client.Timeout != 2*time.Second {
			t.Fatalf("NewTelemetry().client.Timeout = %v, want 2s", tel.client.Timeout)
		}
	})

	t.Run("nil client fallback uses bounded 2s timeout", func(t *testing.T) {
		tel := &Telemetry{}
		hc := tel.httpClient()
		if hc == nil {
			t.Fatal("httpClient() returned nil")
		}
		if hc.Timeout != 2*time.Second {
			t.Fatalf("nil-client fallback Timeout = %v, want 2s", hc.Timeout)
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if ct := r.Header.Get("Content-Type"); ct != wantJSONContentType {
				t.Errorf("Content-Type = %q, want %q", ct, wantJSONContentType)
			}
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(srv.Close)

		if !tel.postEvent(context.Background(), srv.URL, models.TeleEvent{EventType: "TestRun"}) {
			t.Fatal("postEvent with nil client fallback returned false, want true")
		}
	})

	t.Run("slow server exceeding configured timeout aborts attempt and retries", func(t *testing.T) {
		var (
			attempts atomic.Int32
			mu       sync.Mutex
			eventIDs []string
		)
		unblock := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if ct := r.Header.Get("Content-Type"); ct != wantJSONContentType {
				t.Errorf("Content-Type = %q, want %q", ct, wantJSONContentType)
			}
			var ev models.TeleEvent
			if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
				t.Errorf("decode TeleEvent: %v", err)
			}
			cur := attempts.Add(1)
			mu.Lock()
			eventIDs = append(eventIDs, ev.EventID)
			mu.Unlock()

			if cur == 1 {
				select {
				case <-unblock:
				case <-r.Context().Done():
				}
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(srv.Close)
		t.Cleanup(func() { close(unblock) })

		tel := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.12.0", InstallationID: "inst-slow"})
		tel.client = &http.Client{Timeout: 40 * time.Millisecond}
		tel.sleepFn = func(ctx context.Context, _ time.Duration) bool { return ctx.Err() == nil }

		start := time.Now()
		if !tel.postEvent(context.Background(), srv.URL, models.TeleEvent{EventType: "TestRun"}) {
			t.Fatal("postEvent returned false after first attempt timed out and second succeeded, want true")
		}
		if elapsed := time.Since(start); elapsed >= time.Second {
			t.Fatalf("postEvent took %v, expected first attempt to abort around 40ms timeout", elapsed)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(eventIDs) != 2 {
			t.Fatalf("got %d attempts, want 2", len(eventIDs))
		}
		assertValidUUIDv4(t, eventIDs[0])
		if eventIDs[1] != eventIDs[0] {
			t.Fatalf("retry event_id = %q, want %q", eventIDs[1], eventIDs[0])
		}
	})
}

func TestTeleEventEventIDJSONOmitEmpty(t *testing.T) {
	t.Run("omits event_id when empty", func(t *testing.T) {
		raw, err := json.Marshal(models.TeleEvent{EventType: "test"})
		if err != nil {
			t.Fatalf("json.Marshal empty EventID: %v", err)
		}
		if strings.Contains(string(raw), `"event_id"`) {
			t.Fatalf("marshaled JSON unexpectedly contains event_id key: %s", raw)
		}
		var decoded map[string]interface{}
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("json.Unmarshal: %v", err)
		}
		if _, exists := decoded["event_id"]; exists {
			t.Fatalf("decoded JSON unexpectedly contains event_id key: %v", decoded)
		}
	})

	t.Run("serializes event_id when populated", func(t *testing.T) {
		const id = "550e8400-e29b-41d4-a716-446655440000"
		raw, err := json.Marshal(models.TeleEvent{EventID: id, EventType: "test"})
		if err != nil {
			t.Fatalf("json.Marshal populated EventID: %v", err)
		}
		var decoded map[string]interface{}
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("json.Unmarshal: %v", err)
		}
		if got, _ := decoded["event_id"].(string); got != id {
			t.Fatalf("decoded event_id = %q, want %q (raw=%s)", got, id, raw)
		}
	})
}

func TestPostEventEventIDGenerationPreservationAndUniqueness(t *testing.T) {
	var (
		mu       sync.Mutex
		eventIDs []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ct := r.Header.Get("Content-Type"); ct != wantJSONContentType {
			t.Errorf("Content-Type = %q, want %q", ct, wantJSONContentType)
		}
		var body map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode payload: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		id, _ := body["event_id"].(string)
		mu.Lock()
		eventIDs = append(eventIDs, id)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	tel := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.12.0", InstallationID: "inst-1"})
	tel.sleepFn = func(ctx context.Context, _ time.Duration) bool { return ctx.Err() == nil }

	// Two separate events get distinct valid UUID v4 event_ids.
	if !tel.postEvent(context.Background(), srv.URL, models.TeleEvent{EventType: "TestRun"}) {
		t.Fatal("first postEvent returned false, want true")
	}
	if !tel.postEvent(context.Background(), srv.URL, models.TeleEvent{EventType: "TestRun"}) {
		t.Fatal("second postEvent returned false, want true")
	}

	// Whitespace-only event_id is replaced with a fresh UUID v4.
	if !tel.postEvent(context.Background(), srv.URL, models.TeleEvent{EventID: "   ", EventType: "TestRun"}) {
		t.Fatal("whitespace event_id postEvent returned false, want true")
	}

	// Caller-supplied non-empty event_id is preserved verbatim.
	callerID := "550e8400-e29b-41d4-a716-446655440000"
	if !tel.postEvent(context.Background(), srv.URL, models.TeleEvent{EventID: callerID, EventType: "TestRun"}) {
		t.Fatal("caller-supplied event_id postEvent returned false, want true")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(eventIDs) != 4 {
		t.Fatalf("received %d events, want 4", len(eventIDs))
	}
	assertValidUUIDv4(t, eventIDs[0])
	assertValidUUIDv4(t, eventIDs[1])
	assertValidUUIDv4(t, eventIDs[2])
	if eventIDs[0] == eventIDs[1] || eventIDs[0] == eventIDs[2] || eventIDs[1] == eventIDs[2] {
		t.Fatalf("expected distinct generated event_ids, got %v", eventIDs[:3])
	}
	if eventIDs[3] != callerID {
		t.Fatalf("caller-supplied event_id = %q, want %q", eventIDs[3], callerID)
	}
}

func TestPostEventRetriesRetryableStatusesWithStableEventID(t *testing.T) {
	fixedNow := time.Date(2026, time.December, 15, 12, 0, 0, 0, time.UTC)

	type responseSpec struct {
		status     int
		retryAfter string
	}

	cases := []struct {
		name       string
		callerID   string
		responses  []responseSpec
		wantSleeps []time.Duration
	}{
		{
			name: "503 with Retry-After integer succeeds on 3rd attempt",
			responses: []responseSpec{
				{status: http.StatusServiceUnavailable, retryAfter: "1"},
				{status: http.StatusServiceUnavailable, retryAfter: "2"},
				{status: http.StatusOK},
			},
			wantSleeps: []time.Duration{time.Second, 2 * time.Second},
		},
		{
			name: "503 with Retry-After HTTP-date within cap waits and retries",
			responses: []responseSpec{
				{status: http.StatusServiceUnavailable, retryAfter: fixedNow.Add(time.Second).Format(http.TimeFormat)},
				{status: http.StatusOK},
			},
			wantSleeps: []time.Duration{time.Second},
		},
		{
			name: "503 with missing Retry-After uses exponential backoff",
			responses: []responseSpec{
				{status: http.StatusServiceUnavailable},
				{status: http.StatusServiceUnavailable},
				{status: http.StatusOK},
			},
			wantSleeps: []time.Duration{150 * time.Millisecond, 300 * time.Millisecond},
		},
		{
			name: "503 with Retry-After 0 falls back to exponential backoff",
			responses: []responseSpec{
				{status: http.StatusServiceUnavailable, retryAfter: "0"},
				{status: http.StatusOK},
			},
			wantSleeps: []time.Duration{150 * time.Millisecond},
		},
		{
			name: "503 with past HTTP-date Retry-After falls back to exponential backoff",
			responses: []responseSpec{
				{status: http.StatusServiceUnavailable, retryAfter: fixedNow.Add(-5 * time.Second).Format(http.TimeFormat)},
				{status: http.StatusOK},
			},
			wantSleeps: []time.Duration{150 * time.Millisecond},
		},
		{
			name: "503 with invalid Retry-After falls back to exponential backoff",
			responses: []responseSpec{
				{status: http.StatusServiceUnavailable, retryAfter: "not-a-number"},
				{status: http.StatusServiceUnavailable, retryAfter: "-5"},
				{status: http.StatusOK},
			},
			wantSleeps: []time.Duration{150 * time.Millisecond, 300 * time.Millisecond},
		},
		{
			name: "500 retries with exponential backoff and succeeds",
			responses: []responseSpec{
				{status: http.StatusInternalServerError},
				{status: http.StatusInternalServerError},
				{status: http.StatusOK},
			},
			wantSleeps: []time.Duration{150 * time.Millisecond, 300 * time.Millisecond},
		},
		{
			name: "504 retries with exponential backoff and succeeds",
			responses: []responseSpec{
				{status: http.StatusGatewayTimeout},
				{status: http.StatusOK},
			},
			wantSleeps: []time.Duration{150 * time.Millisecond},
		},
		{
			name: "599 upper 5xx boundary retries and succeeds",
			responses: []responseSpec{
				{status: 599},
				{status: http.StatusOK},
			},
			wantSleeps: []time.Duration{150 * time.Millisecond},
		},
		{
			name: "429 with Retry-After 1 succeeds on retry",
			responses: []responseSpec{
				{status: http.StatusTooManyRequests, retryAfter: "1"},
				{status: http.StatusOK},
			},
			wantSleeps: []time.Duration{time.Second},
		},
		{
			name: "429 with Retry-After 2 at cap succeeds on retry",
			responses: []responseSpec{
				{status: http.StatusTooManyRequests, retryAfter: "2"},
				{status: http.StatusOK},
			},
			wantSleeps: []time.Duration{2 * time.Second},
		},
		{
			name: "429 with Retry-After 1 then 2 succeeds on 3rd attempt",
			responses: []responseSpec{
				{status: http.StatusTooManyRequests, retryAfter: "1"},
				{status: http.StatusTooManyRequests, retryAfter: "2"},
				{status: http.StatusOK},
			},
			wantSleeps: []time.Duration{time.Second, 2 * time.Second},
		},
		{
			name: "429 with Retry-After HTTP-date within cap waits and retries",
			responses: []responseSpec{
				{status: http.StatusTooManyRequests, retryAfter: fixedNow.Add(time.Second).Format(http.TimeFormat)},
				{status: http.StatusOK},
			},
			wantSleeps: []time.Duration{time.Second},
		},
		{
			name: "429 with Retry-After HTTP-date at cap waits and retries",
			responses: []responseSpec{
				{status: http.StatusTooManyRequests, retryAfter: fixedNow.Add(2 * time.Second).Format(http.TimeFormat)},
				{status: http.StatusOK},
			},
			wantSleeps: []time.Duration{2 * time.Second},
		},
		{
			name:     "caller-supplied event_id preserved across retries",
			callerID: "123e4567-e89b-42d3-a456-426614174000",
			responses: []responseSpec{
				{status: http.StatusBadGateway},
				{status: http.StatusOK},
			},
			wantSleeps: []time.Duration{150 * time.Millisecond},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu       sync.Mutex
				attempt  int
				eventIDs []string
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if ct := r.Header.Get("Content-Type"); ct != wantJSONContentType {
					t.Errorf("Content-Type = %q, want %q", ct, wantJSONContentType)
				}
				var ev models.TeleEvent
				if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
					t.Errorf("decode TeleEvent: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				idx := attempt
				attempt++
				eventIDs = append(eventIDs, ev.EventID)
				mu.Unlock()

				spec := tc.responses[len(tc.responses)-1]
				if idx < len(tc.responses) {
					spec = tc.responses[idx]
				}
				if spec.retryAfter != "" {
					w.Header().Set("Retry-After", spec.retryAfter)
				}
				w.WriteHeader(spec.status)
			}))
			t.Cleanup(srv.Close)

			var sleeps []time.Duration
			tel := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.12.0", InstallationID: "inst-1"})
			tel.nowFn = func() time.Time { return fixedNow }
			tel.sleepFn = func(ctx context.Context, d time.Duration) bool {
				sleeps = append(sleeps, d)
				return ctx.Err() == nil
			}

			ok := tel.postEvent(context.Background(), srv.URL, models.TeleEvent{
				EventID:   tc.callerID,
				EventType: "TestRun",
			})
			if !ok {
				t.Fatal("postEvent returned false, want true")
			}

			mu.Lock()
			defer mu.Unlock()
			if len(eventIDs) != len(tc.responses) {
				t.Fatalf("got %d attempts, want %d", len(eventIDs), len(tc.responses))
			}
			if tc.callerID != "" {
				if eventIDs[0] != tc.callerID {
					t.Fatalf("event_id = %q, want caller-supplied %q", eventIDs[0], tc.callerID)
				}
			} else {
				assertValidUUIDv4(t, eventIDs[0])
			}
			for i := 1; i < len(eventIDs); i++ {
				if eventIDs[i] != eventIDs[0] {
					t.Fatalf("attempt %d event_id = %q, want %q (must be identical across retries)", i+1, eventIDs[i], eventIDs[0])
				}
			}
			if !slices.Equal(sleeps, tc.wantSleeps) {
				t.Fatalf("backoff sleeps = %v, want %v", sleeps, tc.wantSleeps)
			}
		})
	}
}

func TestPostEventGivesUpOnUnretryable429(t *testing.T) {
	fixedNow := time.Date(2026, time.December, 15, 12, 0, 0, 0, time.UTC)

	type responseSpec struct {
		status     int
		retryAfter string
	}

	cases := []struct {
		name         string
		responses    []responseSpec
		wantAttempts int
		wantSleeps   []time.Duration
	}{
		{
			name: "429 without Retry-After gives up immediately",
			responses: []responseSpec{
				{status: http.StatusTooManyRequests},
				{status: http.StatusOK},
			},
			wantAttempts: 1,
		},
		{
			name: "429 with Retry-After 0 gives up immediately",
			responses: []responseSpec{
				{status: http.StatusTooManyRequests, retryAfter: "0"},
				{status: http.StatusOK},
			},
			wantAttempts: 1,
		},
		{
			name: "429 with Retry-After 00 gives up immediately",
			responses: []responseSpec{
				{status: http.StatusTooManyRequests, retryAfter: "00"},
				{status: http.StatusOK},
			},
			wantAttempts: 1,
		},
		{
			name: "429 with negative Retry-After gives up immediately",
			responses: []responseSpec{
				{status: http.StatusTooManyRequests, retryAfter: "-1"},
				{status: http.StatusOK},
			},
			wantAttempts: 1,
		},
		{
			name: "429 with garbage Retry-After gives up immediately",
			responses: []responseSpec{
				{status: http.StatusTooManyRequests, retryAfter: "garbage"},
				{status: http.StatusOK},
			},
			wantAttempts: 1,
		},
		{
			name: "429 with Retry-After 3 just above cap gives up immediately",
			responses: []responseSpec{
				{status: http.StatusTooManyRequests, retryAfter: "3"},
				{status: http.StatusOK},
			},
			wantAttempts: 1,
		},
		{
			name: "429 with Retry-After 60 above cap gives up immediately",
			responses: []responseSpec{
				{status: http.StatusTooManyRequests, retryAfter: "60"},
				{status: http.StatusOK},
			},
			wantAttempts: 1,
		},
		{
			name: "429 with max uint32 Retry-After gives up immediately",
			responses: []responseSpec{
				{status: http.StatusTooManyRequests, retryAfter: "4294967295"},
				{status: http.StatusOK},
			},
			wantAttempts: 1,
		},
		{
			name: "429 with uint32 overflow Retry-After gives up immediately",
			responses: []responseSpec{
				{status: http.StatusTooManyRequests, retryAfter: "4294967296"},
				{status: http.StatusOK},
			},
			wantAttempts: 1,
		},
		{
			name: "429 with overflow Retry-After gives up immediately",
			responses: []responseSpec{
				{status: http.StatusTooManyRequests, retryAfter: "99999999999999999999999999"},
				{status: http.StatusOK},
			},
			wantAttempts: 1,
		},
		{
			name: "429 with past HTTP-date Retry-After gives up immediately",
			responses: []responseSpec{
				{status: http.StatusTooManyRequests, retryAfter: fixedNow.Add(-5 * time.Second).Format(http.TimeFormat)},
				{status: http.StatusOK},
			},
			wantAttempts: 1,
		},
		{
			name: "429 with current-time HTTP-date Retry-After gives up immediately",
			responses: []responseSpec{
				{status: http.StatusTooManyRequests, retryAfter: fixedNow.Format(http.TimeFormat)},
				{status: http.StatusOK},
			},
			wantAttempts: 1,
		},
		{
			name: "429 with future HTTP-date 3s above cap gives up immediately",
			responses: []responseSpec{
				{status: http.StatusTooManyRequests, retryAfter: fixedNow.Add(3 * time.Second).Format(http.TimeFormat)},
				{status: http.StatusOK},
			},
			wantAttempts: 1,
		},
		{
			name: "429 with future HTTP-date 60s above cap gives up immediately",
			responses: []responseSpec{
				{status: http.StatusTooManyRequests, retryAfter: fixedNow.Add(60 * time.Second).Format(http.TimeFormat)},
				{status: http.StatusOK},
			},
			wantAttempts: 1,
		},
		{
			name: "429 retryable then 429 above cap stops on second attempt",
			responses: []responseSpec{
				{status: http.StatusTooManyRequests, retryAfter: "1"},
				{status: http.StatusTooManyRequests, retryAfter: "60"},
				{status: http.StatusOK},
			},
			wantAttempts: 2,
			wantSleeps:   []time.Duration{time.Second},
		},
		{
			name: "429 retryable HTTP-date then 429 HTTP-date above cap stops on second attempt",
			responses: []responseSpec{
				{status: http.StatusTooManyRequests, retryAfter: fixedNow.Add(time.Second).Format(http.TimeFormat)},
				{status: http.StatusTooManyRequests, retryAfter: fixedNow.Add(60 * time.Second).Format(http.TimeFormat)},
				{status: http.StatusOK},
			},
			wantAttempts: 2,
			wantSleeps:   []time.Duration{time.Second},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu       sync.Mutex
				attempt  int
				eventIDs []string
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if ct := r.Header.Get("Content-Type"); ct != wantJSONContentType {
					t.Errorf("Content-Type = %q, want %q", ct, wantJSONContentType)
				}
				var ev models.TeleEvent
				if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
					t.Errorf("decode TeleEvent: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				idx := attempt
				attempt++
				eventIDs = append(eventIDs, ev.EventID)
				mu.Unlock()

				spec := tc.responses[len(tc.responses)-1]
				if idx < len(tc.responses) {
					spec = tc.responses[idx]
				}
				if spec.retryAfter != "" {
					w.Header().Set("Retry-After", spec.retryAfter)
				}
				w.WriteHeader(spec.status)
			}))
			t.Cleanup(srv.Close)

			var sleeps []time.Duration
			tel := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.12.0", InstallationID: "inst-1"})
			tel.nowFn = func() time.Time { return fixedNow }
			tel.sleepFn = func(ctx context.Context, d time.Duration) bool {
				sleeps = append(sleeps, d)
				return ctx.Err() == nil
			}

			if tel.postEvent(context.Background(), srv.URL, models.TeleEvent{EventType: "TestRun"}) {
				t.Fatal("postEvent returned true for unretryable 429, want false")
			}

			mu.Lock()
			defer mu.Unlock()
			if len(eventIDs) != tc.wantAttempts {
				t.Fatalf("got %d attempts, want %d", len(eventIDs), tc.wantAttempts)
			}
			assertValidUUIDv4(t, eventIDs[0])
			for i := 1; i < len(eventIDs); i++ {
				if eventIDs[i] != eventIDs[0] {
					t.Fatalf("attempt %d event_id = %q, want %q", i+1, eventIDs[i], eventIDs[0])
				}
			}
			if !slices.Equal(sleeps, tc.wantSleeps) {
				t.Fatalf("sleeps = %v, want %v", sleeps, tc.wantSleeps)
			}
		})
	}
}

func TestPostEventGivesUpOn5xxRetryAfterAboveCap(t *testing.T) {
	fixedNow := time.Date(2026, time.December, 15, 12, 0, 0, 0, time.UTC)

	type responseSpec struct {
		status     int
		retryAfter string
	}

	cases := []struct {
		name         string
		responses    []responseSpec
		wantAttempts int
		wantSleeps   []time.Duration
	}{
		{
			name: "503 with Retry-After 60 gives up immediately",
			responses: []responseSpec{
				{status: http.StatusServiceUnavailable, retryAfter: "60"},
				{status: http.StatusOK},
			},
			wantAttempts: 1,
		},
		{
			name: "503 with Retry-After 3 just above cap gives up immediately",
			responses: []responseSpec{
				{status: http.StatusServiceUnavailable, retryAfter: "3"},
				{status: http.StatusOK},
			},
			wantAttempts: 1,
		},
		{
			name: "503 with max uint32 Retry-After gives up immediately",
			responses: []responseSpec{
				{status: http.StatusServiceUnavailable, retryAfter: "4294967295"},
				{status: http.StatusOK},
			},
			wantAttempts: 1,
		},
		{
			name: "503 with uint32 overflow Retry-After gives up immediately",
			responses: []responseSpec{
				{status: http.StatusServiceUnavailable, retryAfter: "4294967296"},
				{status: http.StatusOK},
			},
			wantAttempts: 1,
		},
		{
			name: "503 with overflow Retry-After gives up immediately",
			responses: []responseSpec{
				{status: http.StatusServiceUnavailable, retryAfter: "99999999999999999999999999"},
				{status: http.StatusOK},
			},
			wantAttempts: 1,
		},
		{
			name: "503 with future HTTP-date 60s above cap gives up immediately",
			responses: []responseSpec{
				{status: http.StatusServiceUnavailable, retryAfter: fixedNow.Add(60 * time.Second).Format(http.TimeFormat)},
				{status: http.StatusOK},
			},
			wantAttempts: 1,
		},
		{
			name: "503 with future HTTP-date 3s above cap gives up immediately",
			responses: []responseSpec{
				{status: http.StatusServiceUnavailable, retryAfter: fixedNow.Add(3 * time.Second).Format(http.TimeFormat)},
				{status: http.StatusOK},
			},
			wantAttempts: 1,
		},
		{
			name: "502 with Retry-After 60 gives up immediately",
			responses: []responseSpec{
				{status: http.StatusBadGateway, retryAfter: "60"},
				{status: http.StatusOK},
			},
			wantAttempts: 1,
		},
		{
			name: "504 with future HTTP-date 60s above cap gives up immediately",
			responses: []responseSpec{
				{status: http.StatusGatewayTimeout, retryAfter: fixedNow.Add(60 * time.Second).Format(http.TimeFormat)},
				{status: http.StatusOK},
			},
			wantAttempts: 1,
		},
		{
			name: "503 retryable 1s then 503 above cap 60s stops on second attempt",
			responses: []responseSpec{
				{status: http.StatusServiceUnavailable, retryAfter: "1"},
				{status: http.StatusServiceUnavailable, retryAfter: "60"},
				{status: http.StatusOK},
			},
			wantAttempts: 2,
			wantSleeps:   []time.Duration{time.Second},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu       sync.Mutex
				attempt  int
				eventIDs []string
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if ct := r.Header.Get("Content-Type"); ct != wantJSONContentType {
					t.Errorf("Content-Type = %q, want %q", ct, wantJSONContentType)
				}
				var ev models.TeleEvent
				if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
					t.Errorf("decode TeleEvent: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				idx := attempt
				attempt++
				eventIDs = append(eventIDs, ev.EventID)
				mu.Unlock()

				spec := tc.responses[len(tc.responses)-1]
				if idx < len(tc.responses) {
					spec = tc.responses[idx]
				}
				if spec.retryAfter != "" {
					w.Header().Set("Retry-After", spec.retryAfter)
				}
				w.WriteHeader(spec.status)
			}))
			t.Cleanup(srv.Close)

			var sleeps []time.Duration
			tel := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.12.0", InstallationID: "inst-5xx-cap"})
			tel.nowFn = func() time.Time { return fixedNow }
			tel.sleepFn = func(ctx context.Context, d time.Duration) bool {
				sleeps = append(sleeps, d)
				return ctx.Err() == nil
			}

			if tel.postEvent(context.Background(), srv.URL, models.TeleEvent{EventType: "TestRun"}) {
				t.Fatal("postEvent returned true when 5xx Retry-After exceeded cap, want false")
			}

			mu.Lock()
			defer mu.Unlock()
			if len(eventIDs) != tc.wantAttempts {
				t.Fatalf("got %d attempts, want %d", len(eventIDs), tc.wantAttempts)
			}
			assertValidUUIDv4(t, eventIDs[0])
			for i := 1; i < len(eventIDs); i++ {
				if eventIDs[i] != eventIDs[0] {
					t.Fatalf("attempt %d event_id = %q, want %q", i+1, eventIDs[i], eventIDs[0])
				}
			}
			if !slices.Equal(sleeps, tc.wantSleeps) {
				t.Fatalf("sleeps = %v, want %v", sleeps, tc.wantSleeps)
			}
		})
	}
}

func TestPostEventRealSleepRetriesAndSucceeds(t *testing.T) {
	var (
		mu       sync.Mutex
		attempt  int
		eventIDs []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ct := r.Header.Get("Content-Type"); ct != wantJSONContentType {
			t.Errorf("Content-Type = %q, want %q", ct, wantJSONContentType)
		}
		var ev models.TeleEvent
		if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
			t.Errorf("decode TeleEvent: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		attempt++
		cur := attempt
		eventIDs = append(eventIDs, ev.EventID)
		mu.Unlock()

		if cur == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	// Leave sleepFn nil so postEvent uses the real timer-based sleepWithContext.
	tel := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.12.0", InstallationID: "inst-real-sleep"})
	tel.retryBaseDelay = 5 * time.Millisecond

	if !tel.postEvent(context.Background(), srv.URL, models.TeleEvent{EventType: "TestRun"}) {
		t.Fatal("postEvent with real backoff sleep returned false, want true")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(eventIDs) != 2 {
		t.Fatalf("got %d attempts, want 2", len(eventIDs))
	}
	assertValidUUIDv4(t, eventIDs[0])
	if eventIDs[1] != eventIDs[0] {
		t.Fatalf("retry event_id = %q, want %q", eventIDs[1], eventIDs[0])
	}
}

func TestPostEventRetriesOnConnectionResetAndTransportError(t *testing.T) {
	t.Run("hijacked connection reset retries with same event_id and succeeds", func(t *testing.T) {
		var (
			mu       sync.Mutex
			attempt  int
			eventIDs []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if ct := r.Header.Get("Content-Type"); ct != wantJSONContentType {
				t.Errorf("Content-Type = %q, want %q", ct, wantJSONContentType)
			}
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read request body: %v", err)
			}
			var ev models.TeleEvent
			if err := json.Unmarshal(raw, &ev); err != nil {
				t.Errorf("unmarshal TeleEvent: %v", err)
			}

			mu.Lock()
			attempt++
			cur := attempt
			eventIDs = append(eventIDs, ev.EventID)
			mu.Unlock()

			if cur == 1 {
				if hj, ok := w.(http.Hijacker); ok {
					conn, _, hijackErr := hj.Hijack()
					if hijackErr == nil {
						_ = conn.Close()
						return
					}
				}
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(srv.Close)

		var sleeps []time.Duration
		tel := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.12.0", InstallationID: "inst-1"})
		tel.sleepFn = func(ctx context.Context, d time.Duration) bool {
			sleeps = append(sleeps, d)
			return ctx.Err() == nil
		}

		if !tel.postEvent(context.Background(), srv.URL, models.TeleEvent{EventType: "TestRun"}) {
			t.Fatal("postEvent returned false after transient connection reset, want true")
		}

		mu.Lock()
		defer mu.Unlock()
		if len(eventIDs) != 2 {
			t.Fatalf("got %d attempts, want 2", len(eventIDs))
		}
		assertValidUUIDv4(t, eventIDs[0])
		if eventIDs[1] != eventIDs[0] {
			t.Fatalf("retry event_id = %q, want %q", eventIDs[1], eventIDs[0])
		}
		wantSleeps := []time.Duration{150 * time.Millisecond}
		if !slices.Equal(sleeps, wantSleeps) {
			t.Fatalf("sleeps = %v, want %v", sleeps, wantSleeps)
		}
	})

	t.Run("transport error retries up to 3 attempts", func(t *testing.T) {
		var attempts atomic.Int32
		tel := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.12.0", InstallationID: "inst-1"})
		tel.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			attempts.Add(1)
			return nil, errors.New("connection refused")
		})
		var sleeps []time.Duration
		tel.sleepFn = func(ctx context.Context, d time.Duration) bool {
			sleeps = append(sleeps, d)
			return ctx.Err() == nil
		}

		if tel.postEvent(context.Background(), "http://127.0.0.1:1/analytics", models.TeleEvent{EventType: "TestRun"}) {
			t.Fatal("postEvent returned true on persistent transport error, want false")
		}
		if got := attempts.Load(); got != 3 {
			t.Fatalf("attempts = %d, want 3", got)
		}
		wantSleeps := []time.Duration{150 * time.Millisecond, 300 * time.Millisecond}
		if !slices.Equal(sleeps, wantSleeps) {
			t.Fatalf("sleeps = %v, want %v", sleeps, wantSleeps)
		}
	})
}

func TestPostEventDoesNotSleepOrRetryWhenContextCanceledDuringDo(t *testing.T) {
	cases := []struct {
		name         string
		transportErr error
	}{
		{name: "wrapped non-canceled io.EOF after ctx cancel", transportErr: io.EOF},
		{name: "context.Canceled after ctx cancel", transportErr: context.Canceled},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var (
				attempts   atomic.Int32
				sleepCalls atomic.Int32
			)
			tel := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.12.0", InstallationID: "inst-cancel-do"})
			tel.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
				attempts.Add(1)
				cancel()
				return nil, tc.transportErr
			})
			// Count every invocation unconditionally so skipping the post-Do ctx.Err()
			// check fails immediately instead of hiding behind a ctx-aware sleep stub.
			tel.sleepFn = func(context.Context, time.Duration) bool {
				sleepCalls.Add(1)
				return true
			}

			if tel.postEvent(ctx, "http://127.0.0.1:1/analytics", models.TeleEvent{EventType: "TestRun"}) {
				t.Fatal("postEvent returned true when ctx was canceled during client.Do, want false")
			}
			if got := attempts.Load(); got != 1 {
				t.Fatalf("attempts = %d, want 1", got)
			}
			if got := sleepCalls.Load(); got != 0 {
				t.Fatalf("sleepCalls = %d, want 0 (must abort immediately when ctx is canceled)", got)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestPostEventDoesNotRetryNonRetryableStatuses(t *testing.T) {
	cases := []struct {
		status int
		wantOK bool
	}{
		{status: http.StatusOK, wantOK: true},
		{status: http.StatusNoContent, wantOK: true},
		{status: http.StatusMultipleChoices, wantOK: false},
		{status: http.StatusNotModified, wantOK: false},
		{status: http.StatusBadRequest, wantOK: false},
		{status: http.StatusUnauthorized, wantOK: false},
		{status: http.StatusForbidden, wantOK: false},
		{status: http.StatusNotFound, wantOK: false},
		{status: 499, wantOK: false},
		{status: 600, wantOK: false},
	}

	for _, tc := range cases {
		name := strconv.Itoa(tc.status)
		if text := http.StatusText(tc.status); text != "" {
			name += "_" + text
		}
		t.Run(name, func(t *testing.T) {
			var (
				attempts atomic.Int32
				mu       sync.Mutex
				gotID    string
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if ct := r.Header.Get("Content-Type"); ct != wantJSONContentType {
					t.Errorf("Content-Type = %q, want %q", ct, wantJSONContentType)
				}
				attempts.Add(1)
				var ev models.TeleEvent
				if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
					t.Errorf("decode TeleEvent: %v", err)
				}
				mu.Lock()
				gotID = ev.EventID
				mu.Unlock()
				// Even if a non-retryable response carries Retry-After, do not retry.
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(tc.status)
			}))
			t.Cleanup(srv.Close)

			var sleeps []time.Duration
			tel := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.12.0", InstallationID: "inst-1"})
			tel.sleepFn = func(ctx context.Context, d time.Duration) bool {
				sleeps = append(sleeps, d)
				return ctx.Err() == nil
			}

			ok := tel.postEvent(context.Background(), srv.URL, models.TeleEvent{EventType: "TestRun"})
			if ok != tc.wantOK {
				t.Fatalf("status %d: postEvent = %v, want %v", tc.status, ok, tc.wantOK)
			}
			if got := attempts.Load(); got != 1 {
				t.Fatalf("status %d: attempts = %d, want 1 (must not retry)", tc.status, got)
			}
			if len(sleeps) != 0 {
				t.Fatalf("status %d: recorded sleeps %v, want none", tc.status, sleeps)
			}
			mu.Lock()
			id := gotID
			mu.Unlock()
			assertValidUUIDv4(t, id)
		})
	}
}

func TestPostEventBoundedMaxAttempts(t *testing.T) {
	var (
		mu       sync.Mutex
		eventIDs []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ct := r.Header.Get("Content-Type"); ct != wantJSONContentType {
			t.Errorf("Content-Type = %q, want %q", ct, wantJSONContentType)
		}
		var ev models.TeleEvent
		if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
			t.Errorf("decode TeleEvent: %v", err)
		}
		mu.Lock()
		eventIDs = append(eventIDs, ev.EventID)
		mu.Unlock()
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)

	var sleeps []time.Duration
	tel := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.12.0", InstallationID: "inst-1"})
	tel.sleepFn = func(ctx context.Context, d time.Duration) bool {
		sleeps = append(sleeps, d)
		return ctx.Err() == nil
	}

	if tel.postEvent(context.Background(), srv.URL, models.TeleEvent{EventType: "TestRun"}) {
		t.Fatal("postEvent returned true when all attempts failed with 503, want false")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(eventIDs) != 3 {
		t.Fatalf("got %d attempts, want bounded 3", len(eventIDs))
	}
	assertValidUUIDv4(t, eventIDs[0])
	for i := 1; i < len(eventIDs); i++ {
		if eventIDs[i] != eventIDs[0] {
			t.Fatalf("attempt %d event_id = %q, want %q", i+1, eventIDs[i], eventIDs[0])
		}
	}
	wantSleeps := []time.Duration{150 * time.Millisecond, 300 * time.Millisecond}
	if !slices.Equal(sleeps, wantSleeps) {
		t.Fatalf("sleeps = %v, want %v (must not sleep after final attempt)", sleeps, wantSleeps)
	}
}

func TestPostEventAbortsImmediatelyOnContextCancelDuringBackoff(t *testing.T) {
	t.Run("cancels during backoff sleep", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		t.Cleanup(srv.Close)

		enteredSleep := make(chan struct{})
		var enteredOnce sync.Once
		tel := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.12.0", InstallationID: "inst-1"})
		tel.sleepFn = func(ctx context.Context, d time.Duration) bool {
			enteredOnce.Do(func() { close(enteredSleep) })
			return sleepWithContext(ctx, d)
		}

		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)

		done := make(chan bool, 1)
		go func() {
			done <- tel.postEvent(ctx, srv.URL, models.TeleEvent{EventType: "TestRun"})
		}()

		select {
		case <-enteredSleep:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for retry backoff sleep to begin")
		}

		t0 := time.Now()
		cancel()

		select {
		case ok := <-done:
			if ok {
				t.Fatal("postEvent returned true after context cancel, want false")
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("postEvent did not abort promptly after context cancellation during backoff")
		}

		if elapsed := time.Since(t0); elapsed >= 500*time.Millisecond {
			t.Fatalf("postEvent took %v to abort after cancel, want immediate abort", elapsed)
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("attempts = %d, want 1 (must not send retry after context cancel)", got)
		}
	})

	t.Run("already canceled context makes zero attempts", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(srv.Close)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		tel := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.12.0", InstallationID: "inst-1"})
		if tel.postEvent(ctx, srv.URL, models.TeleEvent{EventType: "TestRun"}) {
			t.Fatal("postEvent returned true for canceled context, want false")
		}
		if got := attempts.Load(); got != 0 {
			t.Fatalf("attempts = %d, want 0", got)
		}
	})
}

func TestDispatchEventRetriesAndSendsDistinctEventIDs(t *testing.T) {
	disableHostSentinelForTest(t)

	var (
		mu       sync.Mutex
		attempts int
		eventIDs []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ct := r.Header.Get("Content-Type"); ct != wantJSONContentType {
			t.Errorf("Content-Type = %q, want %q", ct, wantJSONContentType)
		}
		var body map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode payload: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		id, _ := body["event_id"].(string)
		mu.Lock()
		attempts++
		cur := attempts
		eventIDs = append(eventIDs, id)
		mu.Unlock()

		// First delivery attempt fails transiently with 503; retry after
		// exponential backoff and subsequent event succeed with 200.
		if cur == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	origURL := teleURL
	teleURL = srv.URL + "/analytics"
	t.Cleanup(func() { teleURL = origURL })

	tel := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.12.0", InstallationID: "inst-e2e"})
	tel.sendTracked(models.TeleEventTestRun, map[string]interface{}{"Run-Status": "pass"})
	// Wait until the first event (attempt 1 + retry attempt 2) completes so the
	// ordering of received event_ids is deterministic before sending event 2.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(eventIDs)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	tel.sendTracked(models.TeleEventTestRun, map[string]interface{}{"Run-Status": "pass"})
	tel.Shutdown()

	mu.Lock()
	defer mu.Unlock()
	if len(eventIDs) != 3 {
		t.Fatalf("received %d requests, want 3 (2 for retried event + 1 for second event)", len(eventIDs))
	}
	assertValidUUIDv4(t, eventIDs[0])
	assertValidUUIDv4(t, eventIDs[2])
	if eventIDs[0] != eventIDs[1] {
		t.Fatalf("retried event changed event_id: attempt1=%q attempt2=%q", eventIDs[0], eventIDs[1])
	}
	if eventIDs[0] == eventIDs[2] {
		t.Fatalf("separate events reused the same event_id %q", eventIDs[0])
	}
}

type trackingReadCloser struct {
	remaining int
	bytesRead atomic.Int64
	closes    atomic.Int32
}

func (b *trackingReadCloser) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if n > b.remaining {
		n = b.remaining
	}
	for i := 0; i < n; i++ {
		p[i] = 'x'
	}
	b.remaining -= n
	b.bytesRead.Add(int64(n))
	return n, nil
}

func (b *trackingReadCloser) Close() error {
	b.closes.Add(1)
	return nil
}

func TestPostEventDrainsAndClosesResponseBodyEveryAttempt(t *testing.T) {
	const (
		expectedDrainCap = 65536
		oversizedBody    = 128 * 1024
	)

	t.Run("503 retries drain bounded 64 KiB and 200 drains full body, closing once each", func(t *testing.T) {
		bodies := []*trackingReadCloser{
			{remaining: oversizedBody},
			{remaining: oversizedBody},
			{remaining: 32},
		}
		statuses := []int{
			http.StatusServiceUnavailable,
			http.StatusServiceUnavailable,
			http.StatusOK,
		}
		var attempt atomic.Int32
		tel := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.12.0", InstallationID: "inst-1"})
		tel.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			idx := int(attempt.Add(1)) - 1
			return &http.Response{
				StatusCode: statuses[idx],
				Header:     make(http.Header),
				Body:       bodies[idx],
				Request:    req,
			}, nil
		})
		tel.sleepFn = func(ctx context.Context, _ time.Duration) bool { return ctx.Err() == nil }

		if !tel.postEvent(context.Background(), "http://127.0.0.1/analytics", models.TeleEvent{EventType: "TestRun"}) {
			t.Fatal("postEvent returned false, want true")
		}
		if got := attempt.Load(); got != 3 {
			t.Fatalf("attempts = %d, want 3", got)
		}

		wantRead := []int64{expectedDrainCap, expectedDrainCap, 32}
		for i, body := range bodies {
			if got := body.bytesRead.Load(); got != wantRead[i] {
				t.Fatalf("attempt %d drained %d bytes, want %d", i+1, got, wantRead[i])
			}
			if got := body.closes.Load(); got != 1 {
				t.Fatalf("attempt %d Close() count = %d, want 1", i+1, got)
			}
		}
	})

	t.Run("non-retryable 400 drains and closes body once", func(t *testing.T) {
		body := &trackingReadCloser{remaining: 100}
		tel := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.12.0", InstallationID: "inst-1"})
		tel.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     make(http.Header),
				Body:       body,
				Request:    req,
			}, nil
		})
		tel.sleepFn = func(ctx context.Context, _ time.Duration) bool { return ctx.Err() == nil }

		if tel.postEvent(context.Background(), "http://127.0.0.1/analytics", models.TeleEvent{EventType: "TestRun"}) {
			t.Fatal("postEvent returned true for 400, want false")
		}
		if got := body.bytesRead.Load(); got != 100 {
			t.Fatalf("400 drained %d bytes, want 100", got)
		}
		if got := body.closes.Load(); got != 1 {
			t.Fatalf("400 Close() count = %d, want 1", got)
		}
	})

	t.Run("unretryable 429 drains and closes body once", func(t *testing.T) {
		body := &trackingReadCloser{remaining: 100}
		tel := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.12.0", InstallationID: "inst-1"})
		tel.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Retry-After": {"60"}},
				Body:       body,
				Request:    req,
			}, nil
		})
		tel.sleepFn = func(ctx context.Context, _ time.Duration) bool { return ctx.Err() == nil }

		if tel.postEvent(context.Background(), "http://127.0.0.1/analytics", models.TeleEvent{EventType: "TestRun"}) {
			t.Fatal("postEvent returned true for 429 with Retry-After: 60, want false")
		}
		if got := body.bytesRead.Load(); got != 100 {
			t.Fatalf("429 drained %d bytes, want 100", got)
		}
		if got := body.closes.Load(); got != 1 {
			t.Fatalf("429 Close() count = %d, want 1", got)
		}
	})

	t.Run("503 with Retry-After above cap drains and closes body once", func(t *testing.T) {
		body := &trackingReadCloser{remaining: 100}
		tel := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.12.0", InstallationID: "inst-1"})
		tel.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     http.Header{"Retry-After": {"60"}},
				Body:       body,
				Request:    req,
			}, nil
		})
		tel.sleepFn = func(ctx context.Context, _ time.Duration) bool { return ctx.Err() == nil }

		if tel.postEvent(context.Background(), "http://127.0.0.1/analytics", models.TeleEvent{EventType: "TestRun"}) {
			t.Fatal("postEvent returned true for 503 with Retry-After: 60, want false")
		}
		if got := body.bytesRead.Load(); got != 100 {
			t.Fatalf("503 drained %d bytes, want 100", got)
		}
		if got := body.closes.Load(); got != 1 {
			t.Fatalf("503 Close() count = %d, want 1", got)
		}
	})

	t.Run("oversized 200 body drains bounded 64 KiB and closes once", func(t *testing.T) {
		body := &trackingReadCloser{remaining: oversizedBody}
		tel := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.12.0", InstallationID: "inst-1"})
		tel.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       body,
				Request:    req,
			}, nil
		})
		tel.sleepFn = func(ctx context.Context, _ time.Duration) bool { return ctx.Err() == nil }

		if !tel.postEvent(context.Background(), "http://127.0.0.1/analytics", models.TeleEvent{EventType: "TestRun"}) {
			t.Fatal("postEvent returned false for 200, want true")
		}
		if got := body.bytesRead.Load(); got != expectedDrainCap {
			t.Fatalf("200 drained %d bytes, want bounded %d", got, expectedDrainCap)
		}
		if got := body.closes.Load(); got != 1 {
			t.Fatalf("200 Close() count = %d, want 1", got)
		}
	})

	t.Run("client error with non-nil response drains bounded 64 KiB and closes every attempt", func(t *testing.T) {
		var (
			mu     sync.Mutex
			bodies []*trackingReadCloser
		)
		tel := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.12.0", InstallationID: "inst-1"})
		tel.client.CheckRedirect = func(*http.Request, []*http.Request) error {
			return errors.New("redirects disabled")
		}
		tel.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body := &trackingReadCloser{remaining: oversizedBody}
			mu.Lock()
			bodies = append(bodies, body)
			mu.Unlock()
			return &http.Response{
				StatusCode:    http.StatusFound,
				Header:        http.Header{"Location": {"http://127.0.0.1/redirected"}},
				ContentLength: oversizedBody,
				Body:          body,
				Request:       req,
			}, nil
		})
		tel.sleepFn = func(ctx context.Context, _ time.Duration) bool { return ctx.Err() == nil }

		if tel.postEvent(context.Background(), "http://127.0.0.1/analytics", models.TeleEvent{EventType: "TestRun"}) {
			t.Fatal("postEvent returned true when CheckRedirect failed, want false")
		}

		mu.Lock()
		defer mu.Unlock()
		if len(bodies) != 3 {
			t.Fatalf("attempts = %d, want 3", len(bodies))
		}
		for i, body := range bodies {
			// ContentLength > 2 KiB prevents http.Client.Do from slurping the
			// body on redirect failure, so bytesRead verifies postEvent's own
			// bounded drain. http.Client.Do closes the body once before
			// returning (resp, err), and postEvent closes defensively once more.
			if got := body.bytesRead.Load(); got != expectedDrainCap {
				t.Fatalf("redirect-error attempt %d drained %d bytes, want bounded %d", i+1, got, expectedDrainCap)
			}
			if got := body.closes.Load(); got != 2 {
				t.Fatalf("redirect-error attempt %d Close() count = %d, want 2", i+1, got)
			}
		}
	})
}

func TestShutdownCancelsInflightRetryAfterDrainTimeout(t *testing.T) {
	disableHostSentinelForTest(t)

	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)

	origURL := teleURL
	teleURL = srv.URL + "/analytics"
	t.Cleanup(func() { teleURL = origURL })

	enteredSleep := make(chan struct{})
	sleepReturned := make(chan bool, 1)
	var enteredOnce sync.Once

	tel := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.12.0", InstallationID: "inst-shutdown"})
	tel.ensureFlushLoop()
	tel.sleepFn = func(ctx context.Context, _ time.Duration) bool {
		enteredOnce.Do(func() { close(enteredSleep) })
		ok := sleepWithContext(ctx, 30*time.Second)
		sleepReturned <- ok
		return ok
	}

	tel.sendTracked(models.TeleEventTestRun, map[string]interface{}{"Run-Status": "pass"})

	select {
	case <-enteredSleep:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for retry backoff sleep to begin")
	}

	tel.Shutdown()

	if !errors.Is(tel.dispatchCtx.Err(), context.Canceled) {
		t.Fatalf("dispatchCtx.Err() = %v, want context.Canceled after Shutdown", tel.dispatchCtx.Err())
	}

	select {
	case ok := <-sleepReturned:
		if ok {
			t.Fatal("sleepWithContext returned true after Shutdown canceled dispatchCtx, want false")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("in-flight retry did not abort promptly when Shutdown drain timeout expired")
	}

	deadline := time.Now().Add(500 * time.Millisecond)
	for tel.inflightN.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := tel.inflightN.Load(); got != 0 {
		t.Fatalf("inflightN = %d after Shutdown aborted retry, want 0", got)
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts = %d, want 1 (must not send retry after Shutdown timeout)", got)
	}
}
