package http_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makeGiantFieldMock(name, method, path, body, respBody string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "config"},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method(method),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://127.0.0.1:8097" + path,
				Header: map[string]string{
					"Host":           "127.0.0.1:8097",
					"Content-Type":   "application/json",
					"Content-Length": fmt.Sprintf("%d", len(body)),
				},
				Body: body,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header: map[string]string{
					"Content-Type":   "application/json",
					"Content-Length": fmt.Sprintf("%d", len(respBody)),
				},
				Body: respBody,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
	}
}

func sendGiantFieldHTTP1(t *testing.T, parser *httpparser.HTTP, mm *proxy.MockManager, method, path, body string) (int, string) {
	t.Helper()
	rawReq := fmt.Sprintf(
		"%s %s HTTP/1.1\r\nHost: 127.0.0.1:8097\r\nUser-Agent: Go-http-client/1.1\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		method, path, len(body), body,
	)
	c1, c2 := net.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "c-b2")
	ctx = context.WithValue(ctx, models.DestConnectionIDKey, "d-b2")
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = c2.Close() }()
		_ = parser.MockOutgoing(ctx, c2, &models.ConditionalDstCfg{Addr: "127.0.0.1:8097", Port: 8097}, mm, models.OutgoingOptions{Mocking: true})
	}()
	if _, err := io.WriteString(c1, rawReq); err != nil {
		t.Fatalf("write req: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c1), nil)
	_ = c1.Close()
	<-done
	if err != nil {
		t.Fatalf("ReadResponse: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// TestHTTPGiantOutsidePause_200ChangedWrites_6000Recs_OneParsePerRecording
// verifies that 200 distinct changed writes answered between tests against a
// 6,000-recording giant cohort with 10 JSON body fields parse each recording
// at most once (<= 1.10x of 6,000 recordings total across all 200 calls via
// the shared prepared scan, instead of 200 x 6,000 x 10 = 12,000,000 parses).
func TestHTTPGiantOutsidePause_200ChangedWrites_6000Recs_OneParsePerRecording(t *testing.T) {
	t0 := time.Date(2026, 12, 28, 8, 0, 0, 0, time.UTC)
	const nRecs = 6000
	const nCallers = 200

	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetSortByReqTime()

	own1 := makeGiantFieldMock("own-t1", "GET", "/own/1", "", `{"own":1}`, t0.Add(11*time.Second))
	if err := disk.Add(own1); err != nil {
		t.Fatalf("disk.Add own1: %v", err)
	}
	poolNames := make([]string, 0, nRecs)
	for i := 0; i < nRecs; i++ {
		ts := t0.Add(16*time.Second + time.Duration(i)*time.Microsecond)
		body := fmt.Sprintf(
			`{"tenant":"acme","env":"prod","region":"us-east","service":"billing","tier":"gold","shard":"s1","org":"o1","kind":"audit","version":"v1","event_id":"11111111-2222-4333-8444-%012d"}`,
			i+1,
		)
		m := makeGiantFieldMock(fmt.Sprintf("ev-%d", i), "POST", "/v1/events", body, `{"ok":true}`, ts)
		poolNames = append(poolNames, m.Name)
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add ev-%d: %v", i, err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(t0.Add(5 * time.Second))
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "test-2", Start: t0.Add(25 * time.Second), End: t0.Add(30 * time.Second)},
	})
	mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetRecordingSource(disk.RangeKeys)
	mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk})

	pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, false, time.Time{}, zap.NewNop())
	if err != nil {
		t.Fatalf("NewExactPoolWindow: %v", err)
	}
	mm.SetExactPoolWindow(pw)
	mm.ServeExactWorker(poolNames)
	mm.ServeExactPool(models.PoolKeyNone, poolNames)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactTest("test-1", []*models.Mock{own1})
	mm.ServeExactPool(models.PoolKeyNone, poolNames)

	httpparser.ResetHTTPGiantFieldJSONParsesForTest()
	parser := httpparser.New(zap.NewNop()).(*httpparser.HTTP)
	answered := 0
	for i := 0; i < nCallers; i++ {
		body := fmt.Sprintf(
			`{"tenant":"acme","env":"prod","region":"us-east","service":"billing","tier":"gold","shard":"s1","org":"o1","kind":"audit","version":"v1","event_id":"aaaaaaaa-bbbb-4ccc-8ddd-%012d"}`,
			900000+i,
		)
		code, respBody := sendGiantFieldHTTP1(t, parser, mm, "POST", "/v1/events", body)
		if code == http.StatusOK && respBody == `{"ok":true}` {
			answered++
		}
	}
	parses := httpparser.HTTPGiantFieldJSONParsesForTest()
	stats := integrations.InspectShapeScanStoreStats(mm)
	t.Logf("giant_field_200x6000_10fields: answered=%d/%d json_parses=%d (ratio=%.3fx of %d recs) shape_buckets=%d",
		answered, nCallers, parses, float64(parses)/float64(nRecs), nRecs, stats.Buckets)
	if answered != nCallers {
		t.Fatalf("expected %d/%d answered, got %d", nCallers, nCallers, answered)
	}
	maxAllowed := int64(nRecs) * 110 / 100
	if parses > maxAllowed {
		t.Fatalf("json parses=%d exceeded 1.10x of %d recordings (%d); expected one parse per recording", parses, nRecs, maxAllowed)
	}
}
