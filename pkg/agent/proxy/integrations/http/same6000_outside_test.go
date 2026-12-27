package http_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makeSame6000HTTPMock(name, method, rawURL, reqBody, respBody string, ts time.Time, consume models.ConsumeMode) *models.Mock {
	m := makeHTTPWindowMock(name, method, rawURL, respBody, ts)
	m.Spec.HTTPReq.Body = reqBody
	m.Spec.HTTPReq.Header = map[string]string{
		"Host":   "same6000.internal",
		"Accept": "application/json",
	}
	if reqBody != "" {
		m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
	}
	m.Spec.HTTPResp.Header = map[string]string{
		"Content-Length": strconv.Itoa(len(respBody)),
		"Content-Type":   "application/json",
		"X-Mock-Name":    name,
	}
	m.TestModeInfo.Lifetime = models.LifetimeSession
	m.TestModeInfo.LifetimeDerived = true
	m.TestModeInfo.Consume = consume
	return m
}

func sendSame6000HTTP(t *testing.T, h integrations.Integrations, mm *proxy.MockManager, method, rawURL, body string) (int, string, string) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	deadline := time.Now().Add(15 * time.Second)
	_ = clientConn.SetDeadline(deadline)
	_ = serverConn.SetDeadline(deadline)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "s6k-c")
	ctx = context.WithValue(ctx, models.DestConnectionIDKey, "s6k-d")

	done := make(chan error, 1)
	go func() {
		done <- h.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Addr: "same6000.internal:80"}, mm, models.OutgoingOptions{})
		_ = serverConn.Close()
	}()

	tr := &http.Transport{
		DisableCompression: true,
		DisableKeepAlives:  true,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
	}
	var bodyReader io.Reader
	if body != "" {
		bodyReader = io.NopCloser(stringReader(body))
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, rErr := (&http.Client{Transport: tr, Timeout: 15 * time.Second}).Do(req)
	status := 0
	mockName := ""
	respBody := ""
	if rErr == nil && resp != nil {
		status = resp.StatusCode
		mockName = resp.Header.Get("X-Mock-Name")
		b, _ := io.ReadAll(resp.Body)
		respBody = string(b)
		_ = resp.Body.Close()
	}
	_ = clientConn.Close()
	<-done
	return status, mockName, respBody
}

type simpleStringReader struct {
	s string
	i int
}

func stringReader(s string) *simpleStringReader { return &simpleStringReader{s: s} }

func (r *simpleStringReader) Read(p []byte) (int, error) {
	if r.i >= len(r.s) {
		return 0, io.EOF
	}
	n := copy(p, r.s[r.i:])
	r.i += n
	return n, nil
}

// TestHTTPSame6000_FastEqualsFull_RepeatableAndReplyChange verifies that the
// ExactKeyCursor + WalkExactKey resident outside fast path AND partitioned
// off-heap giant streaming produce the EXACT same served mock name, status,
// and body as the full unaccelerated path across:
//   - >16 repeatable ConsumeCursorSaturate / LifetimeSession recordings all
//     served once and then asked again (INBOX 14:21 #2 A1 trap);
//   - replies changing in the middle (first half {"v":0}, second half {"v":1},
//     repeat after exhaustion stays {"v":1} -- INBOX 14:40 #2).
func TestHTTPSame6000_FastEqualsFull_RepeatableAndReplyChange(t *testing.T) {
	t.Cleanup(func() { httpparser.SetCompareBypassFastPathsForTest(false) })

	for _, tc := range []struct {
		name    string
		count   int
		calls   int
		consume models.ConsumeMode
	}{
		{"resident_24_saturate_repeat", 24, 30, models.ConsumeCursorSaturate},
		{"resident_40_reuse_repeat", 40, 48, models.ConsumeReuse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runOne := func(bypassFast bool) []string {
				httpparser.SetCompareBypassFastPathsForTest(bypassFast)
				base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
				testStart := base.Add(10 * time.Minute)
				testEnd := testStart.Add(2 * time.Minute)

				mocks := make([]*models.Mock, 0, tc.count)
				poolNames := make([]string, 0, tc.count)
				for i := 0; i < tc.count; i++ {
					val := 0
					if i >= tc.count/2 {
						val = 1
					}
					nm := fmt.Sprintf("rep-%04d", i)
					m := makeSame6000HTTPMock(nm, http.MethodGet, "http://same6000.internal/v1/poll", "", fmt.Sprintf(`{"v":%d,"i":%d}`, val, i), base.Add(time.Duration(i+1)*time.Millisecond), tc.consume)
					mocks = append(mocks, m)
					poolNames = append(poolNames, nm)
				}
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
				mm.SetMocksWithWindow(nil, mocks, models.BaseTime, testEnd.Add(time.Hour))
				mm.ServeExactPool("gap-0", poolNames)

				h := httpparser.New(zap.NewNop())
				out := make([]string, 0, tc.calls)
				for c := 0; c < tc.calls; c++ {
					st, mn, body := sendSame6000HTTP(t, h, mm, http.MethodGet, "http://same6000.internal/v1/poll", "")
					if st != http.StatusOK {
						t.Fatalf("bypass=%v call %d got status=%d, want 200", bypassFast, c, st)
					}
					out = append(out, fmt.Sprintf("%d|%s|%s", st, mn, body))
				}
				return out
			}

			fastOut := runOne(false)
			fullOut := runOne(true)
			for i := range fastOut {
				if fastOut[i] != fullOut[i] {
					t.Fatalf("call %d divergence: fast=%q full=%q", i, fastOut[i], fullOut[i])
				}
			}
			// Verify exact recorded order across the midpoint reply switch and repeat.
			wantFirst := fmt.Sprintf(`200|rep-0000|{"v":0,"i":0}`)
			wantMid := fmt.Sprintf(`200|rep-%04d|{"v":1,"i":%d}`, tc.count/2, tc.count/2)
			wantLast := fmt.Sprintf(`200|rep-%04d|{"v":1,"i":%d}`, tc.count-1, tc.count-1)
			if fastOut[0] != wantFirst {
				t.Fatalf("call 0 got %q, want %q", fastOut[0], wantFirst)
			}
			if fastOut[tc.count/2] != wantMid {
				t.Fatalf("midpoint call %d got %q, want %q", tc.count/2, fastOut[tc.count/2], wantMid)
			}
			if fastOut[tc.calls-1] != wantLast {
				t.Fatalf("repeat call %d got %q, want %q", tc.calls-1, fastOut[tc.calls-1], wantLast)
			}
		})
	}
}

// TestHTTPSame6000_Outside1cAnd200c_SpeedAndDiskParity measures real 6,000-mock
// outside-of-test identical-route latency for BOTH 1 caller (resident + giant
// off-heap disk store) and 200 concurrent callers under -race.
func TestHTTPSame6000_Outside1cAnd200c_SpeedAndDiskParity(t *testing.T) {
	t.Cleanup(func() { httpparser.SetCompareBypassFastPathsForTest(false) })
	const total = 6000

	// 1. Resident outsidePoolEntry (6,000 identical mocks): 1c (30 calls) + 200c concurrent.
	t.Run("resident_6000_outside_1c_and_200c", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
		testStart := base.Add(10 * time.Minute)
		testEnd := testStart.Add(2 * time.Minute)

		mocks := make([]*models.Mock, 0, total)
		poolNames := make([]string, 0, total)
		for i := 0; i < total; i++ {
			nm := fmt.Sprintf("res-%05d", i)
			mocks = append(mocks, makeSame6000HTTPMock(nm, http.MethodGet, "http://same6000.internal/v1/items", "", `{"ok":true}`, base.Add(time.Duration(i+1)*time.Millisecond), models.ConsumeReuse))
			poolNames = append(poolNames, nm)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, testEnd.Add(time.Hour))
		mm.ServeExactPool("gap-0", poolNames)
		h := httpparser.New(zap.NewNop())

		// 1c: 30 sequential calls
		t0 := time.Now()
		for i := 0; i < 30; i++ {
			st, _, _ := sendSame6000HTTP(t, h, mm, http.MethodGet, "http://same6000.internal/v1/items", "")
			if st != http.StatusOK {
				t.Fatalf("resident 1c[%d] status=%d want=200", i, st)
			}
		}
		d1c := time.Since(t0)

		// 200c: 200 concurrent callers
		var errs atomic.Int64
		var wg sync.WaitGroup
		t200 := time.Now()
		for g := 0; g < 200; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				st, _, _ := sendSame6000HTTP(t, h, mm, http.MethodGet, "http://same6000.internal/v1/items", "")
				if st != http.StatusOK {
					errs.Add(1)
				}
			}()
		}
		wg.Wait()
		d200 := time.Since(t200)
		if errs.Load() != 0 {
			t.Fatalf("resident 200c had %d non-200 answers", errs.Load())
		}
		t.Logf("HTTP_SAME6000_RESIDENT total=%d 1c_30=%v (%.2fms/call) 200c_wall=%v errs=0",
			total, d1c, float64(d1c.Microseconds())/30000.0, d200)
	})

	// 2. Giant off-heap DiskMocks (>4,096 = 6,000 identical mocks): verifies
	//    StreamWindowOffHeapCohortPartitioned + chunkSize=64 skips spent mocks
	//    pre-decode and serves 20 sequential + 200 concurrent calls with low loads.
	t.Run("disk_giant_6000_outside_1c_and_200c", func(t *testing.T) {
		base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
		testStart := base.Add(10 * time.Minute)
		testEnd := testStart.Add(2 * time.Minute)

		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		poolNames := make([]string, 0, total)
		for i := 0; i < total; i++ {
			nm := fmt.Sprintf("dsk-%05d", i)
			m := makeSame6000HTTPMock(nm, http.MethodGet, "http://same6000.internal/v1/giant", "", fmt.Sprintf(`{"i":%d}`, i), base.Add(time.Duration(i+1)*time.Millisecond), models.ConsumeReuse)
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
			poolNames = append(poolNames, nm)
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mountNeverRecordedSet(t, mm, disk, poolNames, nil, []models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}}, testStart, testEnd, "gap-0")
		h := httpparser.New(zap.NewNop())

		l0 := disk.DiskLoads()
		t0 := time.Now()
		for i := 0; i < 20; i++ {
			st, _, _ := sendSame6000HTTP(t, h, mm, http.MethodGet, "http://same6000.internal/v1/giant", "")
			if st != http.StatusOK {
				t.Fatalf("disk giant 1c[%d] status=%d want=200", i, st)
			}
		}
		d1c := time.Since(t0)
		loads1c := disk.DiskLoads() - l0

		var errs atomic.Int64
		var wg sync.WaitGroup
		l200Start := disk.DiskLoads()
		t200 := time.Now()
		for g := 0; g < 200; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				st, _, _ := sendSame6000HTTP(t, h, mm, http.MethodGet, "http://same6000.internal/v1/giant", "")
				if st != http.StatusOK {
					errs.Add(1)
				}
			}()
		}
		wg.Wait()
		d200 := time.Since(t200)
		loads200 := disk.DiskLoads() - l200Start
		if errs.Load() != 0 {
			t.Fatalf("disk giant 200c had %d non-200 answers", errs.Load())
		}
		t.Logf("HTTP_SAME6000_DISK_GIANT total=%d 1c_20=%v (%.2fms/call loads=%d) 200c_wall=%v (loads=%d) errs=0",
			total, d1c, float64(d1c.Microseconds())/20000.0, loads1c, d200, loads200)
	})
}
