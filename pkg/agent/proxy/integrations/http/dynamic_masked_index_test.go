package http

import (
	"context"
	"fmt"
	nethttp "net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// indexedExactTestDb implements the indexed non-shrinking MockMemDb surface
// (StagingGenerations + MockSpent + SharedReads + ExactServing) that
// ServeExactTest uses, so strictIndexedDynamicOrBinaryFast and strictIndex
// run on the real fast path.
type indexedExactTestDb struct {
	*mockMemDb
	mu       sync.Mutex
	gen      uint64
	viewID   uint64
	spent    map[string]bool
	consumed []*models.Mock
	kept     map[any]any
}

func newIndexedExactTestDb(mocks []*models.Mock) *indexedExactTestDb {
	return &indexedExactTestDb{
		mockMemDb: &mockMemDb{mocks: mocks, updateUnFilteredReturn: true},
		gen:       1,
		viewID:    1,
		spent:     make(map[string]bool, len(mocks)),
		kept:      make(map[any]any),
	}
}

func (d *indexedExactTestDb) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]*models.Mock, 0, len(d.mocks))
	for _, m := range d.mocks {
		if m != nil && !d.spent[m.Name] {
			out = append(out, m)
		}
	}
	return out, nil
}

func (d *indexedExactTestDb) GetSessionMocks() ([]*models.Mock, error) { return nil, nil }
func (d *indexedExactTestDb) ExactMatchingArmed() bool                 { return true }
func (d *indexedExactTestDb) ExactServing() bool                       { return true }
func (d *indexedExactTestDb) DeclaresSources() bool                    { return false }
func (d *indexedExactTestDb) StagingGeneration() uint64                { return d.gen }
func (d *indexedExactTestDb) StagingGenerationByKind(models.Kind) uint64 {
	return d.gen
}

func (d *indexedExactTestDb) MockSpent(name string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.spent[name]
}

func (d *indexedExactTestDb) DeleteFilteredMock(m models.Mock) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.spent[m.Name] {
		return false
	}
	d.spent[m.Name] = true
	for _, cur := range d.mocks {
		if cur != nil && cur.Name == m.Name {
			d.consumed = append(d.consumed, cur)
			break
		}
	}
	return true
}

func (d *indexedExactTestDb) ConsumedTestMocks() []*models.Mock {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]*models.Mock, len(d.consumed))
	copy(out, d.consumed)
	return out
}

func (d *indexedExactTestDb) OwnedByOpenTest(m *models.Mock) bool { return m != nil }
func (d *indexedExactTestDb) DynamicValKnownValue(string) bool    { return false }
func (d *indexedExactTestDb) DynamicValRecordedValue(string) bool { return false }

func (d *indexedExactTestDb) SharedGeneration(models.Kind) (integrations.SharedGen, bool) {
	return integrations.SharedGen{View: d.viewID, Store: d.gen}, true
}

func (d *indexedExactTestDb) SharedMocks() ([]*models.Mock, []*models.Mock, bool) {
	return nil, nil, true
}

func (d *indexedExactTestDb) OwnedUnanswered() ([]*models.Mock, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]*models.Mock, 0, len(d.mocks))
	for _, m := range d.mocks {
		if m != nil && !d.spent[m.Name] {
			out = append(out, m)
		}
	}
	return out, true
}

func (d *indexedExactTestDb) OwnedRecordings() (uint64, []*models.Mock, bool) {
	return d.viewID, d.mocks, true
}

func (d *indexedExactTestDb) OwnedUnansweredAt(view uint64, pos []int) ([]int, bool) {
	if view != d.viewID {
		return nil, false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]int, 0, len(pos))
	for _, p := range pos {
		if p >= 0 && p < len(d.mocks) {
			m := d.mocks[p]
			if m != nil && !d.spent[m.Name] {
				out = append(out, p)
			}
		}
	}
	return out, true
}

func (d *indexedExactTestDb) Keep(key any, init func() any) (any, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if v, ok := d.kept[key]; ok {
		return v, true
	}
	v := init()
	d.kept[key] = v
	return v, true
}

func (d *indexedExactTestDb) WhenRestaged(any, func()) {}

func makeHighEntropyUUIDv4(seed uint64) string {
	// Deterministic splitmix64 to generate genuine high-entropy RFC 4122 v4 UUIDs.
	next := func(x uint64) uint64 {
		x += 0x9e3779b97f4a7c15
		x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
		x = (x ^ (x >> 27)) * 0x94d049bb133111eb
		return x ^ (x >> 31)
	}
	hi := next(seed*2 + 1)
	lo := next(seed*2 + 2)
	// Version 4 in nibble 12, RFC 4122 variant (10xx) in nibble 16.
	hi = (hi &^ 0x000000000000f000) | 0x0000000000004000
	lo = (lo &^ 0xc000000000000000) | 0x8000000000000000
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		uint32(hi>>32), uint16(hi>>16), uint16(hi), uint16(lo>>48), lo&0xffffffffffff)
}

func makeEventsPostMock(idx int, uuidStr, text string, ts time.Time) *models.Mock {
	body := fmt.Sprintf(`{"uuid":"%s","text":"%s"}`, uuidStr, text)
	resp := fmt.Sprintf(`{"event":%d}`, idx)
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    fmt.Sprintf("ev-%d", idx),
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "HttpClient",
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
			},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method(nethttp.MethodPost),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://api.local/events",
				Header: map[string]string{
					"Host":           "api.local",
					"Content-Type":   "application/json",
					"Content-Length": strconv.Itoa(len(body)),
				},
				Body: body,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				ProtoMajor: 1,
				ProtoMinor: 1,
				Header: map[string]string{
					"Content-Type":   "application/json",
					"Content-Length": strconv.Itoa(len(resp)),
				},
				Body: resp,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			IsFiltered: true,
			Lifetime:   models.LifetimePerTest,
		},
	}
	m.DeriveLifetime()
	return m
}

func makeDistinctEventText(idx int, large bool, withBracket bool) string {
	prefix := fmt.Sprintf("evt_%04d_payload_", idx)
	if withBracket {
		prefix = fmt.Sprintf("[evt_%04d]_payload_", idx)
	}
	if !large {
		return prefix + fmt.Sprintf("unique_body_marker_%04d", idx)
	}
	// ~27 KiB distinct body.text per recording (matches large POST /events repro).
	chunk := fmt.Sprintf("segment_%04d_abcdefghijklmnopqrstuvwxyz0123456789_", idx)
	var sb strings.Builder
	sb.Grow(27*1024 + 64)
	sb.WriteString(prefix)
	for sb.Len() < 27*1024 {
		sb.WriteString(chunk)
	}
	return sb.String()
}

func TestStrictHTTP_LargeBucket_EqualLastAndNewUUIDEqualStaticLast(t *testing.T) {
	prevV := integrations.ExactViewVerify.Swap(false)
	defer integrations.ExactViewVerify.Store(prevV)

	parsedURL, _ := url.Parse("http://api.local/events")
	baseTS := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Second)

	for _, nRecs := range []int{17, 200} {
		for _, large := range []bool{false, true} {
			sizeTag := "small"
			if large {
				sizeTag = "27kb"
			}

			// Case 1: Equal recording standing LAST must win in O(1) without
			// entering dynamic matching.
			t.Run(fmt.Sprintf("equal_last_n%d_%s", nRecs, sizeTag), func(t *testing.T) {
				core, logs := observer.New(zapcore.InfoLevel)
				h := New(zap.New(core)).(*HTTP)
				mocks := make([]*models.Mock, nRecs)
				for i := 0; i < nRecs; i++ {
					u := makeHighEntropyUUIDv4(uint64(i + 1))
					mocks[i] = makeEventsPostMock(i+1, u, makeDistinctEventText(i+1, large, false), baseTS.Add(time.Duration(i)*time.Millisecond))
				}
				db := newIndexedExactTestDb(mocks)
				last := mocks[nRecs-1]
				liveBody := last.Spec.HTTPReq.Body
				in := &req{
					method: nethttp.MethodPost,
					url:    parsedURL,
					header: nethttp.Header{
						"Host":           {"api.local"},
						"Content-Type":   {"application/json"},
						"Content-Length": {strconv.Itoa(len(liveBody))},
					},
					body: []byte(liveBody),
				}
				before := strictDynamicJudged.Load()
				ok, stub, _, err := h.matchOf(context.Background(), in, db, db, nil, nil, nil, false, false, false, true, false)
				judged := strictDynamicJudged.Load() - before
				if err != nil || !ok || stub == nil {
					t.Fatalf("equal_last not served: ok=%v stub=%v err=%v", ok, stub, err)
				}
				want := fmt.Sprintf(`{"event":%d}`, nRecs)
				if stub.Spec.HTTPResp.Body != want {
					t.Fatalf("equal_last got %q, want %q", stub.Spec.HTTPResp.Body, want)
				}
				if judged != 0 {
					t.Fatalf("equal_last judged %d dynamic candidates, want 0", judged)
				}
				for _, e := range logs.All() {
					if strings.Contains(e.Message, "unclear") {
						t.Fatalf("unexpected unclear notice: %s", e.Message)
					}
				}
			})

			// Case 2: New UUID + LAST recording's static body.text must pick
			// the LAST recording with zero unclear notice and O(1) candidate
			// evaluations (both without and with '[' in body.text).
			for _, withBracket := range []bool{false, true} {
				bracketTag := "plain"
				if withBracket {
					bracketTag = "with_bracket"
				}
				t.Run(fmt.Sprintf("new_uuid_equal_static_last_n%d_%s_%s", nRecs, sizeTag, bracketTag), func(t *testing.T) {
					core, logs := observer.New(zapcore.InfoLevel)
					h := New(zap.New(core)).(*HTTP)
					mocks := make([]*models.Mock, nRecs)
					for i := 0; i < nRecs; i++ {
						u := makeHighEntropyUUIDv4(uint64(i + 1))
						mocks[i] = makeEventsPostMock(i+1, u, makeDistinctEventText(i+1, large, withBracket), baseTS.Add(time.Duration(i)*time.Millisecond))
					}
					db := newIndexedExactTestDb(mocks)
					lastText := makeDistinctEventText(nRecs, large, withBracket)
					liveBody := fmt.Sprintf(`{"uuid":"%s","text":"%s"}`, makeHighEntropyUUIDv4(900001), lastText)
					in := &req{
						method: nethttp.MethodPost,
						url:    parsedURL,
						header: nethttp.Header{
							"Host":           {"api.local"},
							"Content-Type":   {"application/json"},
							"Content-Length": {strconv.Itoa(len(liveBody))},
						},
						body: []byte(liveBody),
					}
					before := strictDynamicJudged.Load()
					ok, stub, _, err := h.matchOf(context.Background(), in, db, db, nil, nil, nil, false, false, false, true, false)
					judged := strictDynamicJudged.Load() - before
					if err != nil || !ok || stub == nil {
						t.Fatalf("new_uuid_equal_static_last not served: ok=%v stub=%v err=%v", ok, stub, err)
					}
					want := fmt.Sprintf(`{"event":%d}`, nRecs)
					if stub.Spec.HTTPResp.Body != want {
						t.Fatalf("new_uuid_equal_static_last got %q (mock %s), want %q", stub.Spec.HTTPResp.Body, stub.Name, want)
					}
					if judged > 4 {
						t.Fatalf("new_uuid_equal_static_last judged %d candidates (want <= 4, O(1))", judged)
					}
					for _, e := range logs.All() {
						if strings.Contains(e.Message, "unclear") {
							t.Fatalf("unexpected unclear notice: %s (fields=%v)", e.Message, e.ContextMap())
						}
					}
				})
			}
		}
	}

	// Case 3: 200 distinct POST /events replayed in reverse order with fresh
	// UUIDs + 27 KiB static text must achieve 200/200 exact static matches in
	// O(N) total candidate evaluations with zero unclear notices.
	t.Run("reverse_200_27kb_new_uuid_all_exact_static", func(t *testing.T) {
		const nRecs = 200
		core, logs := observer.New(zapcore.InfoLevel)
		h := New(zap.New(core)).(*HTTP)
		mocks := make([]*models.Mock, nRecs)
		for i := 0; i < nRecs; i++ {
			u := makeHighEntropyUUIDv4(uint64(i + 1))
			mocks[i] = makeEventsPostMock(i+1, u, makeDistinctEventText(i+1, true, false), baseTS.Add(time.Duration(i)*time.Millisecond))
		}
		db := newIndexedExactTestDb(mocks)
		before := strictDynamicJudged.Load()
		for i := nRecs - 1; i >= 0; i-- {
			liveUUID := makeHighEntropyUUIDv4(uint64(500000 + i))
			liveBody := fmt.Sprintf(`{"uuid":"%s","text":"%s"}`, liveUUID, makeDistinctEventText(i+1, true, false))
			in := &req{
				method: nethttp.MethodPost,
				url:    parsedURL,
				header: nethttp.Header{
					"Host":           {"api.local"},
					"Content-Type":   {"application/json"},
					"Content-Length": {strconv.Itoa(len(liveBody))},
				},
				body: []byte(liveBody),
			}
			ok, stub, _, err := h.matchOf(context.Background(), in, db, db, nil, nil, nil, false, false, false, true, false)
			if err != nil || !ok || stub == nil {
				t.Fatalf("call for event %d not served: ok=%v stub=%v err=%v", i+1, ok, stub, err)
			}
			want := fmt.Sprintf(`{"event":%d}`, i+1)
			if stub.Spec.HTTPResp.Body != want {
				t.Fatalf("call for event %d got %q, want %q", i+1, stub.Spec.HTTPResp.Body, want)
			}
		}
		judged := strictDynamicJudged.Load() - before
		if judged > 2*nRecs+16 {
			t.Fatalf("reverse_200 judged %d candidates (want <= %d, O(N))", judged, 2*nRecs+16)
		}
		for _, e := range logs.All() {
			if strings.Contains(e.Message, "unclear") {
				t.Fatalf("unexpected unclear notice: %s", e.Message)
			}
		}
	})

	// Case 4: Short 20-char unclear code (standing LAST among 17 and 200
	// recordings), both plain JSON (strict_fast_index.go:1689) and with a
	// JSON array field {"tags":["a"],...} (strict_dynamicval.go:1120).
	for _, nRecs := range []int{17, 200} {
		for _, withArray := range []bool{false, true} {
			tag := "plain"
			if withArray {
				tag = "json_array"
			}
			t.Run(fmt.Sprintf("short_20char_code_last_n%d_%s", nRecs, tag), func(t *testing.T) {
				core, logs := observer.New(zapcore.InfoLevel)
				h := New(zap.New(core)).(*HTTP)
				mocks := make([]*models.Mock, nRecs)
				makeCode := func(i int) string {
					return fmt.Sprintf("A9xK2mQ7pL4vR8nW%04d", i)
				}
				makeBody := func(u, code string) string {
					if withArray {
						return fmt.Sprintf(`{"tags":["a"],"uuid":"%s","label":"%s"}`, u, code)
					}
					return fmt.Sprintf(`{"uuid":"%s","label":"%s"}`, u, code)
				}
				for i := 0; i < nRecs; i++ {
					u := makeHighEntropyUUIDv4(uint64(2000 + i))
					body := makeBody(u, makeCode(i+1))
					resp := fmt.Sprintf(`{"event":%d}`, i+1)
					m := makeEventsPostMock(i+1, u, "placeholder", baseTS.Add(time.Duration(i)*time.Millisecond))
					m.Spec.HTTPReq.Body = body
					m.Spec.HTTPReq.Header["Content-Length"] = strconv.Itoa(len(body))
					m.Spec.HTTPResp.Body = resp
					m.Spec.HTTPResp.Header["Content-Length"] = strconv.Itoa(len(resp))
					mocks[i] = m
				}
				db := newIndexedExactTestDb(mocks)
				liveBody := makeBody(makeHighEntropyUUIDv4(999901), makeCode(nRecs))
				in := &req{
					method: nethttp.MethodPost,
					url:    parsedURL,
					header: nethttp.Header{
						"Host":           {"api.local"},
						"Content-Type":   {"application/json"},
						"Content-Length": {strconv.Itoa(len(liveBody))},
					},
					body: []byte(liveBody),
				}
				before := strictDynamicJudged.Load()
				ok, stub, _, err := h.matchOf(context.Background(), in, db, db, nil, nil, nil, false, false, false, true, false)
				judged := strictDynamicJudged.Load() - before
				if err != nil || !ok || stub == nil {
					t.Fatalf("short_20char_code_last not served: ok=%v stub=%v err=%v", ok, stub, err)
				}
				want := fmt.Sprintf(`{"event":%d}`, nRecs)
				if stub.Spec.HTTPResp.Body != want {
					t.Fatalf("short_20char_code_last got %q (mock %s), want %q", stub.Spec.HTTPResp.Body, stub.Name, want)
				}
				if judged > 4 {
					t.Fatalf("short_20char_code_last judged %d candidates (want <= 4, O(1))", judged)
				}
				for _, e := range logs.All() {
					if strings.Contains(e.Message, "unclear") {
						t.Fatalf("unexpected unclear notice: %s", e.Message)
					}
				}
			})
		}
	}

	// Case 5: 27 KiB body where the first 27 KiB are IDENTICAL across all 200
	// recordings and only the tail bytes differ, verifying zero truncation.
	t.Run("27kb_identical_prefix_tail_diff_n200", func(t *testing.T) {
		const nRecs = 200
		sharedPrefix := strings.Repeat("shared_prose_chunk_0123456789_abcdef_", 750) // ~27.7 KiB
		core, logs := observer.New(zapcore.InfoLevel)
		h := New(zap.New(core)).(*HTTP)
		mocks := make([]*models.Mock, nRecs)
		for i := 0; i < nRecs; i++ {
			u := makeHighEntropyUUIDv4(uint64(4000 + i))
			mocks[i] = makeEventsPostMock(i+1, u, sharedPrefix+fmt.Sprintf("TAIL_MARKER_%04d", i+1), baseTS.Add(time.Duration(i)*time.Millisecond))
		}
		db := newIndexedExactTestDb(mocks)
		liveBody := fmt.Sprintf(`{"uuid":"%s","text":"%sTAIL_MARKER_%04d"}`, makeHighEntropyUUIDv4(999902), sharedPrefix, nRecs)
		in := &req{
			method: nethttp.MethodPost,
			url:    parsedURL,
			header: nethttp.Header{
				"Host":           {"api.local"},
				"Content-Type":   {"application/json"},
				"Content-Length": {strconv.Itoa(len(liveBody))},
			},
			body: []byte(liveBody),
		}
		before := strictDynamicJudged.Load()
		ok, stub, _, err := h.matchOf(context.Background(), in, db, db, nil, nil, nil, false, false, false, true, false)
		judged := strictDynamicJudged.Load() - before
		if err != nil || !ok || stub == nil {
			t.Fatalf("tail_diff not served: ok=%v stub=%v err=%v", ok, stub, err)
		}
		want := fmt.Sprintf(`{"event":%d}`, nRecs)
		if stub.Spec.HTTPResp.Body != want {
			t.Fatalf("tail_diff got %q (mock %s), want %q", stub.Spec.HTTPResp.Body, stub.Name, want)
		}
		if judged > 4 {
			t.Fatalf("tail_diff judged %d candidates (want <= 4, O(1))", judged)
		}
		for _, e := range logs.All() {
			if strings.Contains(e.Message, "unclear") {
				t.Fatalf("unexpected unclear notice: %s", e.Message)
			}
		}
	})

	// Case 6: All-unclear bucket (writes_2000_unclear shape, N=100) still
	// stays O(1) candidate evaluations per call after Tier-1 proves no
	// 0-unclear match exists.
	t.Run("all_unclear_bucket_stays_o1", func(t *testing.T) {
		const nRecs = 100
		h := New(zap.NewNop()).(*HTTP)
		mocks := make([]*models.Mock, nRecs)
		for i := 0; i < nRecs; i++ {
			body := fmt.Sprintf(`{"batch_ref":"ref_rec_%06d","amount":100,"sku":"book"}`, i)
			resp := fmt.Sprintf(`{"event":%d}`, i)
			m := makeEventsPostMock(i, makeHighEntropyUUIDv4(uint64(6000+i)), "x", baseTS.Add(time.Duration(i)*time.Millisecond))
			m.Spec.HTTPReq.Body = body
			m.Spec.HTTPReq.Header["Content-Length"] = strconv.Itoa(len(body))
			m.Spec.HTTPResp.Body = resp
			m.Spec.HTTPResp.Header["Content-Length"] = strconv.Itoa(len(resp))
			mocks[i] = m
		}
		db := newIndexedExactTestDb(mocks)
		before := strictDynamicJudged.Load()
		for i := 0; i < nRecs; i++ {
			liveBody := fmt.Sprintf(`{"batch_ref":"ref_live_%06d","amount":100,"sku":"book"}`, i)
			in := &req{
				method: nethttp.MethodPost,
				url:    parsedURL,
				header: nethttp.Header{
					"Host":           {"api.local"},
					"Content-Type":   {"application/json"},
					"Content-Length": {strconv.Itoa(len(liveBody))},
				},
				body: []byte(liveBody),
			}
			ok, stub, _, err := h.matchOf(context.Background(), in, db, db, nil, nil, nil, false, false, false, true, false)
			if err != nil || !ok || stub == nil {
				t.Fatalf("all_unclear call %d not served: ok=%v stub=%v err=%v", i, ok, stub, err)
			}
			want := fmt.Sprintf(`{"event":%d}`, i)
			if stub.Spec.HTTPResp.Body != want {
				t.Fatalf("all_unclear call %d got %q, want %q", i, stub.Spec.HTTPResp.Body, want)
			}
		}
		judged := strictDynamicJudged.Load() - before
		if judged > nRecs+16 {
			t.Fatalf("all_unclear judged %d candidates across %d calls (want <= %d, O(N))", judged, nRecs, nRecs+16)
		}
	})
}

// TestStrictHTTP_LargeBucket_SizeFormatMatrixAndFewerUnclearTiebreak verifies
// the full INBOX 17:09 matrix:
//   - sizes: 1 KiB, 5 KiB, 27 KiB, 300 KiB, and 2 MiB (differing ONLY at the
//     very end of the body, proving zero prefix truncation and no 1 MiB drop);
//   - formats: plain JSON (strict_fast_index.go:1689), JSON with a list '['
//     (strict_dynamicval.go:1120), and application/x-www-form-urlencoded;
//   - pool sizes: 17 and 200 recordings, with the matching recording LAST
//     (both equal-body LAST and new-UUID + equal-tail-text LAST);
//   - fewer-unclear-leaves tiebreak: 1 unclear leaf beats 2 unclear leaves
//     standing earlier in the bucket.
func TestStrictHTTP_LargeBucket_SizeFormatMatrixAndFewerUnclearTiebreak(t *testing.T) {
	prevV := integrations.ExactViewVerify.Swap(false)
	defer integrations.ExactViewVerify.Store(prevV)

	parsedURL, _ := url.Parse("http://api.local/events")
	baseTS := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Second)

	type sizeSpec struct {
		name  string
		bytes int
	}
	sizes := []sizeSpec{
		{name: "1kb", bytes: 1 << 10},
		{name: "5kb", bytes: 5 << 10},
		{name: "27kb", bytes: 27 << 10},
		{name: "300kb", bytes: 300 << 10},
		{name: "2mb", bytes: 2 << 20},
	}
	formats := []struct {
		name string
		ct   string
		make func(uuidStr, text string) string
	}{
		{
			name: "json_plain",
			ct:   "application/json",
			make: func(u, txt string) string {
				return `{"uuid":"` + u + `","text":"` + txt + `"}`
			},
		},
		{
			name: "json_list",
			ct:   "application/json",
			make: func(u, txt string) string {
				return `{"tags":["alpha","beta"],"uuid":"` + u + `","text":"` + txt + `"}`
			},
		},
		{
			name: "form",
			ct:   "application/x-www-form-urlencoded",
			make: func(u, txt string) string {
				return "uuid=" + u + "&text=" + txt
			},
		},
	}

	for _, sz := range sizes {
		sharedPrefix := strings.Repeat("p", sz.bytes)
		for _, fm := range formats {
			for _, nRecs := range []int{17, 200} {
				// For 2 MiB with 200 recordings, skip only if -short is set;
				// full runs cover every cell of the matrix.
				if testing.Short() && sz.bytes >= (2<<20) && nRecs > 17 {
					continue
				}
				t.Run(fmt.Sprintf("%s_%s_n%d", sz.name, fm.name, nRecs), func(t *testing.T) {
					if sz.bytes >= (300 << 10) {
						defer runtime.GC()
					}
					mocks := make([]*models.Mock, nRecs)
					for i := 0; i < nRecs; i++ {
						u := makeHighEntropyUUIDv4(uint64(10000 + i))
						body := fm.make(u, sharedPrefix+fmt.Sprintf("_TAIL_%04d", i+1))
						resp := fmt.Sprintf(`{"event":%d}`, i+1)
						m := &models.Mock{
							Version: models.GetVersion(),
							Name:    fmt.Sprintf("mx-%s-%s-%d", sz.name, fm.name, i+1),
							Kind:    models.HTTP,
							Spec: models.MockSpec{
								Metadata: map[string]string{
									"type":                     "HttpClient",
									models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
								},
								HTTPReq: &models.HTTPReq{
									Method:     models.Method(nethttp.MethodPost),
									ProtoMajor: 1,
									ProtoMinor: 1,
									URL:        "http://api.local/events",
									Header: map[string]string{
										"Host":           "api.local",
										"Content-Type":   fm.ct,
										"Content-Length": strconv.Itoa(len(body)),
									},
									Body: body,
								},
								HTTPResp: &models.HTTPResp{
									StatusCode: 200,
									ProtoMajor: 1,
									ProtoMinor: 1,
									Header: map[string]string{
										"Content-Type":   "application/json",
										"Content-Length": strconv.Itoa(len(resp)),
									},
									Body: resp,
								},
								ReqTimestampMock: baseTS.Add(time.Duration(i) * time.Millisecond),
								ResTimestampMock: baseTS.Add(time.Duration(i)*time.Millisecond + time.Millisecond),
							},
							TestModeInfo: models.TestModeInfo{
								IsFiltered: true,
								Lifetime:   models.LifetimePerTest,
							},
						}
						m.DeriveLifetime()
						mocks[i] = m
					}
					want := fmt.Sprintf(`{"event":%d}`, nRecs)

					// (a) Equal recording LAST.
					{
						core, logs := observer.New(zapcore.InfoLevel)
						h := New(zap.New(core)).(*HTTP)
						db := newIndexedExactTestDb(mocks)
						liveBody := mocks[nRecs-1].Spec.HTTPReq.Body
						in := &req{
							method: nethttp.MethodPost,
							url:    parsedURL,
							header: nethttp.Header{
								"Host":           {"api.local"},
								"Content-Type":   {fm.ct},
								"Content-Length": {strconv.Itoa(len(liveBody))},
							},
							body: []byte(liveBody),
						}
						before := strictDynamicJudged.Load()
						ok, stub, _, err := h.matchOf(context.Background(), in, db, db, nil, nil, nil, false, false, false, true, false)
						judged := strictDynamicJudged.Load() - before
						if err != nil || !ok || stub == nil {
							t.Fatalf("equal_last not served: ok=%v stub=%v err=%v", ok, stub, err)
						}
						if stub.Spec.HTTPResp.Body != want {
							t.Fatalf("equal_last got %q, want %q", stub.Spec.HTTPResp.Body, want)
						}
						if judged != 0 {
							t.Fatalf("equal_last judged %d dynamic candidates, want 0", judged)
						}
						for _, e := range logs.All() {
							if strings.Contains(e.Message, "unclear") {
								t.Fatalf("equal_last unexpected unclear notice: %s", e.Message)
							}
						}
					}

					// (b) New UUID + LAST recording's tail-differing static text.
					{
						core, logs := observer.New(zapcore.InfoLevel)
						h := New(zap.New(core)).(*HTTP)
						db := newIndexedExactTestDb(mocks)
						liveBody := fm.make(makeHighEntropyUUIDv4(990001), sharedPrefix+fmt.Sprintf("_TAIL_%04d", nRecs))
						in := &req{
							method: nethttp.MethodPost,
							url:    parsedURL,
							header: nethttp.Header{
								"Host":           {"api.local"},
								"Content-Type":   {fm.ct},
								"Content-Length": {strconv.Itoa(len(liveBody))},
							},
							body: []byte(liveBody),
						}
						before := strictDynamicJudged.Load()
						ok, stub, _, err := h.matchOf(context.Background(), in, db, db, nil, nil, nil, false, false, false, true, false)
						judged := strictDynamicJudged.Load() - before
						if err != nil || !ok || stub == nil {
							t.Fatalf("new_uuid_last not served: ok=%v stub=%v err=%v", ok, stub, err)
						}
						if stub.Spec.HTTPResp.Body != want {
							t.Fatalf("new_uuid_last got %q (mock %s), want %q", stub.Spec.HTTPResp.Body, stub.Name, want)
						}
						if judged > 4 {
							t.Fatalf("new_uuid_last judged %d candidates (want <= 4, O(1))", judged)
						}
						for _, e := range logs.All() {
							if strings.Contains(e.Message, "unclear") {
								t.Fatalf("new_uuid_last unexpected unclear notice: %s", e.Message)
							}
						}
					}
				})
			}
		}
	}

	// Fewer-unclear-leaves tiebreak: in a 20-recording bucket where recordings
	// 1..19 differ on 2 unclear leaves (label + note) and recording 20 differs
	// on only 1 unclear leaf (label matches, note differs), recording 20 wins.
	t.Run("fewer_unclear_leaves_wins_over_earlier_two_unclear", func(t *testing.T) {
		const nRecs = 20
		h := New(zap.NewNop()).(*HTTP)
		mocks := make([]*models.Mock, nRecs)
		for i := 0; i < nRecs; i++ {
			label := fmt.Sprintf("lbl_rec_%04d", i+1)
			note := fmt.Sprintf("note_rec_%04d", i+1)
			if i == nRecs-1 {
				label = "lbl_live_match"
			}
			body := fmt.Sprintf(`{"label":"%s","note":"%s"}`, label, note)
			resp := fmt.Sprintf(`{"event":%d}`, i+1)
			m := makeEventsPostMock(i+1, makeHighEntropyUUIDv4(uint64(70000+i)), "x", baseTS.Add(time.Duration(i)*time.Millisecond))
			m.Spec.HTTPReq.Body = body
			m.Spec.HTTPReq.Header["Content-Length"] = strconv.Itoa(len(body))
			m.Spec.HTTPResp.Body = resp
			m.Spec.HTTPResp.Header["Content-Length"] = strconv.Itoa(len(resp))
			mocks[i] = m
		}
		db := newIndexedExactTestDb(mocks)
		liveBody := `{"label":"lbl_live_match","note":"note_live_only"}`
		in := &req{
			method: nethttp.MethodPost,
			url:    parsedURL,
			header: nethttp.Header{
				"Host":           {"api.local"},
				"Content-Type":   {"application/json"},
				"Content-Length": {strconv.Itoa(len(liveBody))},
			},
			body: []byte(liveBody),
		}
		ok, stub, _, err := h.matchOf(context.Background(), in, db, db, nil, nil, nil, false, false, false, true, false)
		if err != nil || !ok || stub == nil {
			t.Fatalf("fewer_unclear not served: ok=%v stub=%v err=%v", ok, stub, err)
		}
		want := fmt.Sprintf(`{"event":%d}`, nRecs)
		if stub.Spec.HTTPResp.Body != want {
			t.Fatalf("fewer_unclear got %q (mock %s), want %q", stub.Spec.HTTPResp.Body, stub.Name, want)
		}
	})
}
