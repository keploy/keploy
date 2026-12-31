package proxy

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func deterministicTestUUIDv4(tag string, idx int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s-%d", tag, idx)))
	sum[6] = (sum[6] & 0x0f) | 0x40
	sum[8] = (sum[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

func makeLargePayloadBody(isForm bool, textBytes int, textSeed int, idVal string, extraTag string, idAtEnd bool) (contentType string, body string) {
	unit := fmt.Sprintf("line %d. ", textSeed)
	var b strings.Builder
	b.Grow(textBytes + 128)
	for b.Len() < textBytes {
		b.WriteString(unit)
	}
	payload := b.String()[:textBytes]
	if isForm {
		contentType = "application/x-www-form-urlencoded"
		enc := strings.ReplaceAll(payload, " ", "+")
		if extraTag != "" {
			if idAtEnd {
				return contentType, "text=" + enc + "&tag=" + extraTag + "&id=" + idVal
			}
			return contentType, "id=" + idVal + "&tag=" + extraTag + "&text=" + enc
		}
		if idAtEnd {
			return contentType, "text=" + enc + "&id=" + idVal
		}
		return contentType, "id=" + idVal + "&text=" + enc
	}
	contentType = "application/json"
	if extraTag != "" {
		if idAtEnd {
			return contentType, fmt.Sprintf(`{"text":%q,"tag":%q,"id":%q}`, payload, extraTag, idVal)
		}
		return contentType, fmt.Sprintf(`{"id":%q,"tag":%q,"text":%q}`, idVal, extraTag, payload)
	}
	if idAtEnd {
		return contentType, fmt.Sprintf(`{"text":%q,"id":%q}`, payload, idVal)
	}
	return contentType, fmt.Sprintf(`{"id":%q,"text":%q}`, idVal, payload)
}

func wireRecordedAllForTest(mm *MockManager, mocks []*models.Mock) {
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range mocks {
			mc := m
			if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
				break
			}
		}
		return nil
	})
}

func TestStrictHTTP_LargeBodyParallelSelectionAndEndID(t *testing.T) {
	prevVerify := exactViewVerify.Swap(false)
	t.Cleanup(func() { exactViewVerify.Store(prevVerify) })
	recAt := time.Date(2026, 12, 25, 8, 20, 0, 0, time.UTC)

	sizes := []struct {
		name  string
		bytes int
		count int
	}{
		{name: "5KB", bytes: 5 * 1024, count: 20},
		{name: "27KB", bytes: 27 * 1024, count: 20},
		{name: "300KB", bytes: 300 * 1024, count: 17},
		{name: "2MB", bytes: 2 * 1024 * 1024, count: 17},
	}
	formats := []struct {
		name   string
		isForm bool
	}{
		{name: "json", isForm: false},
		{name: "form", isForm: true},
	}

	// (1) Parallel POST with new UUID + large unique text (id at END of body):
	// Every request must get its own recording, never a neighbor's, with zero
	// unclear notices.
	for _, sz := range sizes {
		for _, fm := range formats {
			sz, fm := sz, fm
			t.Run("dynamic_uuid_end_id/"+fm.name+"/"+sz.name, func(t *testing.T) {
				core, logs := observer.New(zap.InfoLevel)
				h := httpint.New(zap.New(core))

				mocks := make([]*models.Mock, 0, sz.count)
				for i := 0; i < sz.count; i++ {
					recID := deterministicTestUUIDv4("rec-big-"+fm.name+"-"+sz.name, i+1)
					ct, body := makeLargePayloadBody(fm.isForm, sz.bytes, i+1, recID, "", true)
					m := makeDynHTTPMock(
						fmt.Sprintf("big-dyn-%s-%s-%d", fm.name, sz.name, i+1),
						http.MethodPost, "events.local", "/events", ct, body,
						fmt.Sprintf(`{"owner":%d}`, i+1),
						recAt.Add(time.Duration(i)*time.Millisecond),
					)
					mocks = append(mocks, m)
				}

				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(10 * time.Second), true })
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				wireRecordedAllForTest(mm, mocks)
				mm.SetMocksWithWindow(mocks, nil, models.BaseTime, recAt.Add(time.Hour))
				mm.ServeExactTest("tc-big-dyn", mocks)

				// Replay in reverse order so the first unused mock in the >16
				// bucket is ALWAYS a neighbor rather than the caller's own.
				for step := 0; step < sz.count; step++ {
					i := sz.count - 1 - step
					liveID := deterministicTestUUIDv4("live-big-"+fm.name+"-"+sz.name, i+1)
					ct, body := makeLargePayloadBody(fm.isForm, sz.bytes, i+1, liveID, "", true)
					st, got, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "events.local", "/events", ct, body, nil))
					want := fmt.Sprintf(`{"owner":%d}`, i+1)
					if st != http.StatusOK || got != want {
						t.Fatalf("req %d (%s %s): status=%d body=%q, want 200 %q", i+1, fm.name, sz.name, st, got, want)
					}
				}
				for _, entry := range logs.All() {
					if strings.Contains(entry.Message, "unclear dynamic request value") {
						t.Fatalf("unexpected unclear notice when exact-text UUID recording exists: %s (%v)", entry.Message, entry.ContextMap())
					}
				}
			})
		}
	}

	// (2) Exact POST with identical large prefix and static id differing ONLY at
	// the END of the body (5 KB, 27 KB, 300 KB, 2 MB; JSON and form).
	for _, sz := range sizes {
		for _, fm := range formats {
			sz, fm := sz, fm
			t.Run("exact_end_id/"+fm.name+"/"+sz.name, func(t *testing.T) {
				h := httpint.New(zap.NewNop())

				mocks := make([]*models.Mock, 0, sz.count)
				for i := 0; i < sz.count; i++ {
					idVal := fmt.Sprintf("order-%04d", i+1)
					// Identical large prefix (seed=1) across ALL mocks; ONLY the
					// trailing id differs at the very end of the body.
					ct, body := makeLargePayloadBody(fm.isForm, sz.bytes, 1, idVal, "", true)
					m := makeDynHTTPMock(
						fmt.Sprintf("big-exact-%s-%s-%d", fm.name, sz.name, i+1),
						http.MethodPost, "events.local", "/events", ct, body,
						fmt.Sprintf(`{"exact":%d}`, i+1),
						recAt.Add(time.Duration(i)*time.Millisecond),
					)
					mocks = append(mocks, m)
				}

				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(10 * time.Second), true })
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				wireRecordedAllForTest(mm, mocks)
				mm.SetMocksWithWindow(mocks, nil, models.BaseTime, recAt.Add(time.Hour))
				mm.ServeExactTest("tc-big-exact", mocks)

				for step := 0; step < sz.count; step++ {
					i := sz.count - 1 - step
					idVal := fmt.Sprintf("order-%04d", i+1)
					ct, body := makeLargePayloadBody(fm.isForm, sz.bytes, 1, idVal, "", true)
					st, got, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "events.local", "/events", ct, body, nil))
					want := fmt.Sprintf(`{"exact":%d}`, i+1)
					if st != http.StatusOK || got != want {
						t.Fatalf("exact req %d (%s %s): status=%d body=%q, want 200 %q", i+1, fm.name, sz.name, st, got, want)
					}
				}
			})
		}
	}

	// (3) Unclear changing field + 27 KB unique text (both JSON and form):
	// own recording has 1 unclear diff (tag), neighbors have 2 (tag + text).
	for _, fm := range formats {
		fm := fm
		t.Run("unclear_fewer_diffs_27KB/"+fm.name, func(t *testing.T) {
			h := httpint.New(zap.NewNop())
			const nMocks = 18
			mocks := make([]*models.Mock, 0, nMocks)
			for i := 0; i < nMocks; i++ {
				idVal := deterministicTestUUIDv4("rec-unc-"+fm.name, i+1)
				ct, body := makeLargePayloadBody(fm.isForm, 27*1024, i+1, idVal, fmt.Sprintf("rec-tag-%d", i+1), true)
				m := makeDynHTTPMock(
					fmt.Sprintf("big-unclear-%s-%d", fm.name, i+1),
					http.MethodPost, "events.local", "/events", ct, body,
					fmt.Sprintf(`{"unclear":%d}`, i+1),
					recAt.Add(time.Duration(i)*time.Millisecond),
				)
				mocks = append(mocks, m)
			}

			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(10 * time.Second), true })
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SetMocksWithWindow(mocks, nil, models.BaseTime, recAt.Add(time.Hour))
			mm.ServeExactTest("tc-big-unclear", mocks)

			for step := 0; step < nMocks; step++ {
				i := nMocks - 1 - step
				liveID := deterministicTestUUIDv4("live-unc-"+fm.name, i+1)
				ct, body := makeLargePayloadBody(fm.isForm, 27*1024, i+1, liveID, fmt.Sprintf("live-tag-%d", i+1), true)
				st, got, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "events.local", "/events", ct, body, nil))
				want := fmt.Sprintf(`{"unclear":%d}`, i+1)
				if st != http.StatusOK || got != want {
					t.Fatalf("unclear req %d (%s): status=%d body=%q, want 200 %q", i+1, fm.name, st, got, want)
				}
			}
		})
	}

	// (4) Short 20-character unclear code + new UUID with 17 and 200 recordings,
	// where the matching recording stands LAST (index 16 and index 199).
	for _, nMocks := range []int{17, 200} {
		for _, fm := range formats {
			nMocks, fm := nMocks, fm
			t.Run(fmt.Sprintf("short_unclear_code_last/%s/n%d", fm.name, nMocks), func(t *testing.T) {
				core, logs := observer.New(zap.InfoLevel)
				h := httpint.New(zap.New(core))
				mocks := make([]*models.Mock, 0, nMocks)
				for i := 0; i < nMocks; i++ {
					recID := deterministicTestUUIDv4(fmt.Sprintf("rec-code-%s-%d", fm.name, nMocks), i+1)
					code := fmt.Sprintf("CODE-7890-ABCD-%05d", i+1)
					var ct, body string
					if fm.isForm {
						ct = "application/x-www-form-urlencoded"
						body = "code=" + code + "&id=" + recID
					} else {
						ct = "application/json"
						body = fmt.Sprintf(`{"code":%q,"id":%q}`, code, recID)
					}
					mocks = append(mocks, makeDynHTTPMock(
						fmt.Sprintf("short-code-%s-%d-%d", fm.name, nMocks, i+1),
						http.MethodPost, "events.local", "/events", ct, body,
						fmt.Sprintf(`{"code_owner":%d}`, i+1),
						recAt.Add(time.Duration(i)*time.Millisecond),
					))
				}

				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(10 * time.Second), true })
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				wireRecordedAllForTest(mm, mocks)
				mm.SetMocksWithWindow(mocks, nil, models.BaseTime, recAt.Add(time.Hour))
				mm.ServeExactTest("tc-short-code", mocks)

				// Ask for the LAST recording first (index nMocks-1).
				lastIdx := nMocks - 1
				liveID := deterministicTestUUIDv4(fmt.Sprintf("live-code-%s-%d", fm.name, nMocks), lastIdx+1)
				code := fmt.Sprintf("CODE-7890-ABCD-%05d", lastIdx+1)
				var ct, body string
				if fm.isForm {
					ct = "application/x-www-form-urlencoded"
					body = "code=" + code + "&id=" + liveID
				} else {
					ct = "application/json"
					body = fmt.Sprintf(`{"code":%q,"id":%q}`, code, liveID)
				}
				st, got, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "events.local", "/events", ct, body, nil))
				want := fmt.Sprintf(`{"code_owner":%d}`, lastIdx+1)
				if st != http.StatusOK || got != want {
					t.Fatalf("last-of-%d (%s): status=%d body=%q, want 200 %q", nMocks, fm.name, st, got, want)
				}
				for _, entry := range logs.All() {
					if strings.Contains(entry.Message, "unclear dynamic request value") {
						t.Fatalf("unexpected unclear notice when exact-code UUID recording exists: %s (%v)", entry.Message, entry.ContextMap())
					}
				}
			})
		}
	}
}
