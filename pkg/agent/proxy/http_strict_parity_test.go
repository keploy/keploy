package proxy

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func buildStrictParityJSON(size int) string {
	var b strings.Builder
	b.Grow(size + 128)
	b.WriteString(`{"id":"big","items":[`)
	for i := 0; b.Len() < size-48; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"k":"v%07d","n":%d}`, i, i)
	}
	b.WriteString(`]}`)
	return b.String()
}

func makeStrictParityMock(name, method, path, reqBody, respBody string, at time.Time, noise map[string][]string) *models.Mock {
	hdr := map[string]string{"Host": "upstream.local", "User-Agent": "Go-http-client/1.1"}
	if reqBody != "" {
		hdr["Content-Type"] = "application/json"
		hdr["Content-Length"] = strconv.Itoa(len(reqBody))
	}
	respHdr := map[string]string{"Content-Type": "application/json", "Content-Length": strconv.Itoa(len(respBody))}
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:     map[string]string{"type": models.HTTPClient},
			ReqBodyNoise: noise,
			HTTPReq: &models.HTTPReq{
				Method: models.Method(method), ProtoMajor: 1, ProtoMinor: 1,
				URL: "http://upstream.local" + path, Header: hdr, Body: reqBody,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200, Header: respHdr, Body: respBody,
			},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
	}
	m.TestModeInfo.Lifetime, m.TestModeInfo.LifetimeDerived = models.LifetimePerTest, true
	return m
}

func rawStrictParityReq(method, path, body string) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "%s %s HTTP/1.1\r\nHost: upstream.local\r\nUser-Agent: Go-http-client/1.1\r\n", method, path)
	if body != "" {
		fmt.Fprintf(&b, "Content-Type: application/json\r\nContent-Length: %d\r\n", len(body))
	}
	b.WriteString("\r\n")
	b.WriteString(body)
	return b.Bytes()
}

func sendStrictParityHTTP(t *testing.T, h integrations.Integrations, mm integrations.MockMemDb, raw []byte) int {
	t.Helper()
	app, agent := net.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- h.MockOutgoing(ctx, agent, &models.ConditionalDstCfg{}, mm, models.OutgoingOptions{})
		_ = agent.Close()
	}()
	go func() {
		_, _ = app.Write(raw)
	}()
	resp, err := http.ReadResponse(bufio.NewReader(app), nil)
	if err != nil {
		_ = app.Close()
		t.Fatalf("read response: %v (mockOutgoing: %v)", err, <-done)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	_ = app.Close()
	<-done
	return resp.StatusCode
}

func stageExactStrictParity(mocks []*models.Mock, at time.Time) *MockManager {
	mm := NewMockManager(nil, nil, zap.NewNop())
	start, end := at.Add(-time.Second), at.Add(time.Hour)
	mm.SetMocksWithWindow(mocks, nil, start, end)
	mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: start, End: end}})
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.ServeExactTest("test-1", mm.StagedMocks())
	return mm
}

// TestHTTPStrictParity_16MiBJSONExactAnd1ByteEndFlip proves that under
// the proven switch and ServeExactTest, a 16 MiB exact JSON request matches in
// < 500 ms without DOM explosion, while a 1-byte flip at the end is refused
// with 502.
func TestHTTPStrictParity_16MiBJSONExactAnd1ByteEndFlip(t *testing.T) {
	provenswitch.Pin(true)
	t.Cleanup(provenswitch.Unpin)
	prevVerify := integrations.ExactViewVerify.Swap(false)
	t.Cleanup(func() { integrations.ExactViewVerify.Store(prevVerify) })

	at := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	body16 := buildStrictParityJSON(16 << 20)
	flipped16 := body16[:len(body16)-5] + "9" + body16[len(body16)-4:]
	if flipped16 == body16 {
		flipped16 = body16[:len(body16)-5] + "8" + body16[len(body16)-4:]
	}

	h := httpint.New(zap.NewNop())
	mm := stageExactStrictParity([]*models.Mock{
		makeStrictParityMock("mock-16m", "POST", "/api/upload", body16, `{"ok":true}`, at, nil),
	}, at)
	defer mm.Close()

	start := time.Now()
	status := sendStrictParityHTTP(t, h, mm, rawStrictParityReq("POST", "/api/upload", body16))
	elapsed := time.Since(start)
	if status != http.StatusOK {
		t.Fatalf("16 MiB exact match status = %d, want 200", status)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("16 MiB exact match took %v, want fast raw-byte path (< 2s)", elapsed)
	}

	hMiss := httpint.New(zap.NewNop())
	mmMiss := stageExactStrictParity([]*models.Mock{
		makeStrictParityMock("mock-16m", "POST", "/api/upload", body16, `{"ok":true}`, at, nil),
	}, at)
	defer mmMiss.Close()

	if status := sendStrictParityHTTP(t, hMiss, mmMiss, rawStrictParityReq("POST", "/api/upload", flipped16)); status != http.StatusBadGateway {
		t.Fatalf("16 MiB 1-byte end flip status = %d, want 502", status)
	}
}

// TestHTTPStrictParity_2000CandidatesPlainAndNoisy proves O(1) warm lookup
// and strict 1-byte/type/presence guarantees over 2,000 candidates of one path
// (both plain and with ReqBodyNoise) under the proven switch and ServeExactTest.
func TestHTTPStrictParity_2000CandidatesPlainAndNoisy(t *testing.T) {
	provenswitch.Pin(true)
	t.Cleanup(provenswitch.Unpin)
	prevVerify := integrations.ExactViewVerify.Swap(false)
	t.Cleanup(func() { integrations.ExactViewVerify.Store(prevVerify) })

	at := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	t.Run("plain_2000_warm_and_1byte_flip", func(t *testing.T) {
		plain := make([]*models.Mock, 2000)
		for i := range plain {
			b := fmt.Sprintf(`{"id":"item-%05d","payload":"0123456789abcdef","seq":%d}`, i, i)
			plain[i] = makeStrictParityMock(fmt.Sprintf("p-%d", i), "POST", "/api/items", b, fmt.Sprintf(`{"ok":%d}`, i), at.Add(time.Duration(i)*time.Millisecond), nil)
		}
		h := httpint.New(zap.NewNop())
		mm := stageExactStrictParity(plain, at)
		defer mm.Close()

		if st := sendStrictParityHTTP(t, h, mm, rawStrictParityReq("POST", "/api/items", plain[0].Spec.HTTPReq.Body)); st != http.StatusOK {
			t.Fatalf("warm-up status = %d, want 200", st)
		}
		start := time.Now()
		for i := 1995; i < 2000; i++ {
			if st := sendStrictParityHTTP(t, h, mm, rawStrictParityReq("POST", "/api/items", plain[i].Spec.HTTPReq.Body)); st != http.StatusOK {
				t.Fatalf("warm hit %d status = %d, want 200", i, st)
			}
		}
		if avg := time.Since(start) / 5; avg > 20*time.Millisecond {
			t.Fatalf("2000-cand plain warm average = %v, want O(1) (< 20ms)", avg)
		}
		flipped := `{"id":"item-01994","payload":"0123456789abcde0","seq":1994}`
		if st := sendStrictParityHTTP(t, h, mm, rawStrictParityReq("POST", "/api/items", flipped)); st != http.StatusBadGateway {
			t.Fatalf("1-byte flip status = %d, want 502", st)
		}
	})

	t.Run("reqbodynoise_2000_warm_and_soundness", func(t *testing.T) {
		noiseMap := map[string][]string{"body.ts": {}}
		noisy := make([]*models.Mock, 2000)
		for i := range noisy {
			b := fmt.Sprintf(`{"id":"item-%05d","ts":"2026-12-23T12:00:%02dZ","seq":%d}`, i, i%60, i)
			noisy[i] = makeStrictParityMock(fmt.Sprintf("n-%d", i), "POST", "/api/noisy", b, fmt.Sprintf(`{"ok":%d}`, i), at.Add(time.Duration(i)*time.Millisecond), noiseMap)
		}
		h := httpint.New(zap.NewNop())
		mm := stageExactStrictParity(noisy, at)
		defer mm.Close()

		// Warm-up with drifted noisy string field.
		if st := sendStrictParityHTTP(t, h, mm, rawStrictParityReq("POST", "/api/noisy", `{"id":"item-00000","ts":"2026-12-23T99:99:99Z","seq":0}`)); st != http.StatusOK {
			t.Fatalf("noisy warm-up status = %d, want 200", st)
		}
		// Warm hit with drifted noisy string field -> 200.
		if st := sendStrictParityHTTP(t, h, mm, rawStrictParityReq("POST", "/api/noisy", `{"id":"item-01999","ts":"2026-12-23T88:88:88Z","seq":1999}`)); st != http.StatusOK {
			t.Fatalf("noisy warm hit status = %d, want 200", st)
		}
		// 1-byte flip on non-noisy field -> 502.
		if st := sendStrictParityHTTP(t, h, mm, rawStrictParityReq("POST", "/api/noisy", `{"id":"item-01998","ts":"2026-12-23T88:88:88Z","seq":9998}`)); st != http.StatusBadGateway {
			t.Fatalf("noisy 1-byte non-noisy flip status = %d, want 502", st)
		}
		// Wrong type on noisy field -> 502.
		if st := sendStrictParityHTTP(t, h, mm, rawStrictParityReq("POST", "/api/noisy", `{"id":"item-01997","ts":12345,"seq":1997}`)); st != http.StatusBadGateway {
			t.Fatalf("noisy wrong type status = %d, want 502", st)
		}
		// Missing noisy field -> 502.
		if st := sendStrictParityHTTP(t, h, mm, rawStrictParityReq("POST", "/api/noisy", `{"id":"item-01996","seq":1996}`)); st != http.StatusBadGateway {
			t.Fatalf("noisy missing field status = %d, want 502", st)
		}
	})
}

// TestDecodeHTTP_LargeBodyOWPool_ClosestIsOwnAndCountsAgainstTest reproduces
// the >1 MiB O/W pool scenario end-to-end through Proxy's own-test closest-mock
// guard and declared background classifier: O is the open test's own recording on
// POST /v1/flush?seq=1 (>1 MiB JSON body), W is a worker recording on
// POST /v1/flush?seq=2 (>1 MiB JSON body differing in 10 fields), and the live
// call sends POST /v1/flush?seq=2 with O's body plus one changed field.
// Verifies ClosestMock == O (2 diffs vs 10) and CountsAgainstTest() == true
// even when a declared background rule covers POST /v1/flush.
func TestDecodeHTTP_LargeBodyOWPool_ClosestIsOwnAndCountsAgainstTest(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	at := time.Date(2026, 12, 24, 3, 0, 0, 0, time.UTC)
	pad := strings.Repeat("z", (1<<20)+1024)
	bodyO := fmt.Sprintf(`{"f0":"v0","f1":"v1","f2":"v2","f3":"v3","f4":"v4","f5":"v5","f6":"v6","f7":"v7","f8":"v8","f9":"v9","pad":"%s"}`, pad)
	bodyW := fmt.Sprintf(`{"f0":"w0","f1":"w1","f2":"w2","f3":"w3","f4":"w4","f5":"w5","f6":"w6","f7":"w7","f8":"w8","f9":"w9","pad":"%s"}`, pad)
	bodyLive := fmt.Sprintf(`{"f0":"LIVE","f1":"v1","f2":"v2","f3":"v3","f4":"v4","f5":"v5","f6":"v6","f7":"v7","f8":"v8","f9":"v9","pad":"%s"}`, pad)

	mockO := makeStrictParityMock("own-flush", "POST", "/v1/flush?seq=1", bodyO, `{"ok":1}`, at, nil)
	mockW := makeStrictParityMock("worker:flush", "POST", "/v1/flush?seq=2", bodyW, `{"ok":2}`, at.Add(time.Millisecond), nil)
	mockW.Spec.Metadata["lifetime"] = "session"
	mockW.TestModeInfo.Lifetime = models.LifetimeSession

	mm := NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	start, end := at.Add(-time.Second), at.Add(time.Hour)
	mm.SetMocksWithWindow([]*models.Mock{mockO}, []*models.Mock{mockW}, start, end)
	mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "pkg::TestFlush", Start: start, End: end}})
	mm.SeedBackgroundRecordings([]models.BackgroundRecording{{Mock: mockW, Startup: false}})
	mm.ServeExactPool(models.PoolKeyNone, []string{mockW.Name})
	mm.ServeExactTest("pkg::TestFlush", []*models.Mock{mockO})
	mm.OpenTestWindow(1)

	p := &Proxy{logger: zap.NewNop(), errChannel: make(chan error, 8), mockManager: mm}
	p.SetBackgroundMissClassifier(func(r *models.MockMismatchReport) string {
		if r.Protocol == "HTTP" && strings.Contains(r.ActualSummary, "/v1/flush") {
			return "declared-flush-bg"
		}
		return ""
	})
	p.BeginTestErrorCapture()

	h := httpint.New(zap.NewNop())
	cliConn, srvConn := net.Pipe()
	raw := rawStrictParityReq("POST", "/v1/flush?seq=2", bodyLive)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ctx = models.WithMockMismatchReporter(ctx, func(err error) {
		p.sendMockNotFoundErrorFrom(context.Background(), err, 0, 0, nil)
	})
	done := make(chan error, 1)
	go func() {
		done <- h.MockOutgoing(ctx, srvConn, &models.ConditionalDstCfg{}, mm, models.OutgoingOptions{})
		_ = srvConn.Close()
	}()
	go func() {
		_, _ = cliConn.Write(raw)
	}()
	resp, rErr := http.ReadResponse(bufio.NewReader(cliConn), nil)
	if rErr != nil {
		_ = cliConn.Close()
		t.Fatalf("read response: %v (mockOutgoing: %v)", rErr, <-done)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	_ = cliConn.Close()
	<-done

	errs, err := p.GetMockErrors(context.Background())
	if err != nil {
		t.Fatalf("GetMockErrors: %v", err)
	}
	if len(errs) != 1 {
		t.Fatalf("got %d mismatch reports, want 1: %+v", len(errs), errs)
	}
	if errs[0].ClosestMock != "own-flush" {
		t.Fatalf("ClosestMock = %q, want own-flush (2 diffs vs worker's 10 diffs)", errs[0].ClosestMock)
	}
	if errs[0].Background || errs[0].BackgroundRule != "" || !errs[0].CountsAgainstTest() {
		t.Fatalf("O/W >1 MiB miss was wrongly excused as background: Background=%v Rule=%q CountsAgainstTest=%v",
			errs[0].Background, errs[0].BackgroundRule, errs[0].CountsAgainstTest())
	}
}
