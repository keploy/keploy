package proxy

import (
	"bytes"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	hooksConn "go.keploy.io/server/v3/pkg/agent/hooks/conn"
	"go.keploy.io/server/v3/pkg/agent/memoryguard"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type grpcIngressCounts struct{ seen, dropped atomic.Int64 }

// observeGRPCIngress installs a counting IngressStatsObserver before starting
// the ingress so its cleanup runs after the ingress stops.
func observeGRPCIngress(t *testing.T) *grpcIngressCounts {
	t.Helper()
	c := &grpcIngressCounts{}
	prev := hooksConn.IngressStatsObserver
	hooksConn.IngressStatsObserver = func(s, d bool) {
		if s {
			c.seen.Add(1)
		}
		if d {
			c.dropped.Add(1)
		}
	}
	t.Cleanup(func() { hooksConn.IngressStatsObserver = prev })
	return c
}

func (c *grpcIngressCounts) requireCounts(t *testing.T, label string, seen, dropped int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for (c.seen.Load() < seen || c.dropped.Load() < dropped) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	s, d := c.seen.Load(), c.dropped.Load()
	if s != seen || d != dropped {
		t.Errorf("%s: seen=%d dropped=%d, want %d/%d", label, s, d, seen, dropped)
	}
}

func runH2CPausedGet(t *testing.T, g *grpcIngress) {
	t.Helper()
	restore := memoryguard.SetRecordingPausedForTest(true)
	t.Cleanup(restore)
	handler := func(w http.ResponseWriter, _ *http.Request) {
		memoryguard.SetRecordingPausedForTest(false)
		_, _ = w.Write([]byte("ok"))
	}
	req, err := http.NewRequest(http.MethodGet, "http://vault.local:8200/v1/sys/health", nil)
	require.NoError(t, err)
	require.Equal(t, "ok", h2cThrough(t, g, handler, req))
}

func excludeSysFilter() models.IncomingOptions {
	return models.IncomingOptions{Filters: []models.Filter{{Path: "/v1/sys/.*", FilterPolicy: "exclude"}}}
}

func excludeShopFilter() models.IncomingOptions {
	return models.IncomingOptions{Filters: []models.Filter{{Path: "/shop.Orders/.*", FilterPolicy: "exclude"}}}
}

func snappyishFrame(b []byte) []byte { return append([]byte{0xff, 0x06}, b...) }

func TestRecordIncoming_H2CPauseDropIsSeen(t *testing.T) {
	c := observeGRPCIngress(t)
	g := startGRPCIngress(t)
	runH2CPausedGet(t, g)
	g.noneRecorded(t)
	c.requireCounts(t, "h2c pause drop", 1, 1)
}

func TestRecordIncoming_H2CPauseDropFilteredIsNotSeen(t *testing.T) {
	c := observeGRPCIngress(t)
	g := startGRPCIngressWith(t, nil, excludeSysFilter)
	runH2CPausedGet(t, g)
	g.noneRecorded(t)
	c.requireCounts(t, "h2c pause filtered", 0, 0)
}

func TestRecordIncoming_H2CPauseAfterEndIsNotSeen(t *testing.T) {
	c := observeGRPCIngress(t)
	g := startGRPCIngress(t)
	g.m.EndRecording()
	runH2CPausedGet(t, g)
	g.noneRecorded(t)
	c.requireCounts(t, "h2c pause after recording end", 0, 0)
}

func TestRecordIncoming_UninflatableCallIsSeen(t *testing.T) {
	c := observeGRPCIngress(t)
	g := startGRPCIngress(t)
	compressedCall(t, g, "snappy", snappyishFrame)
	g.noneRecorded(t)
	c.requireCounts(t, "uninflatable codec", 1, 1)
}

func TestRecordIncoming_InflatePastLimitIsSeen(t *testing.T) {
	c := observeGRPCIngress(t)
	g := startGRPCIngress(t)
	sidedCall(t, g, "gzip", func(b []byte) []byte { return squeezed(t, "gzip", b) },
		"gzip", func(b []byte) []byte { return squeezed(t, "gzip", b) }, bytes.Repeat([]byte{0}, 64<<20))
	g.noneRecorded(t)
	c.requireCounts(t, "inflate past limit", 1, 1)
}

func TestRecordIncoming_UninflatableFilteredIsNotSeen(t *testing.T) {
	c := observeGRPCIngress(t)
	g := startGRPCIngressWith(t, nil, excludeShopFilter)
	compressedCall(t, g, "snappy", snappyishFrame)
	g.noneRecorded(t)
	c.requireCounts(t, "uninflatable filtered", 0, 0)
}

func TestRecordIncoming_UninflatableAfterEndIsNotSeenNorWarned(t *testing.T) {
	c := observeGRPCIngress(t)
	core, logs := observer.New(zapcore.WarnLevel)
	g := startGRPCIngressLogged(t, zap.New(core), nil, nil)
	g.m.EndRecording()
	compressedCall(t, g, "snappy", snappyishFrame)
	g.noneRecorded(t)
	c.requireCounts(t, "uninflatable after recording end", 0, 0)
	if n := logs.FilterMessage("Not recording a gRPC call whose compressed message keploy cannot inflate").Len(); n != 0 {
		t.Errorf("got %d inflate warnings after recording ended, want 0", n)
	}
}

func TestRecordIncoming_RecordedCallNoHookSeenOnce(t *testing.T) {
	c := observeGRPCIngress(t)
	prev := hooksConn.GRPCCaptureHook
	hooksConn.GRPCCaptureHook = nil
	t.Cleanup(func() { hooksConn.GRPCCaptureHook = prev })
	g := startGRPCIngress(t)
	compressedCall(t, g, "gzip", func(b []byte) []byte { return squeezed(t, "gzip", b) })
	tc := g.recordedOne(t)
	require.Equal(t, models.GRPC_EXPORT, tc.Kind)
	c.requireCounts(t, "recorded call without hook", 1, 0)
}

func TestRecordIncoming_RecordedCallWithCountingHookNotDoubleCounted(t *testing.T) {
	c := observeGRPCIngress(t)
	prev := hooksConn.GRPCCaptureHook
	hooksConn.GRPCCaptureHook = func(req *models.GrpcReq, resp *models.GrpcResp) (bool, string) {
		c.seen.Add(1)
		return false, ""
	}
	t.Cleanup(func() { hooksConn.GRPCCaptureHook = prev })
	g := startGRPCIngress(t)
	compressedCall(t, g, "gzip", func(b []byte) []byte { return squeezed(t, "gzip", b) })
	_ = g.recordedOne(t)
	c.requireCounts(t, "recorded call with counting hook", 1, 0)
}
