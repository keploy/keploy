package proxy_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/routes"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// TestRetiredParserBeforeStopEmitsPlainEnglishSummary wires recordViaSupervisor
// end-to-end into routes.HandleIncoming on the process-global SyncMockManager.
// When a genuinely stuck parser retires as hung while the recording runs, the
// overlapping test case is left out and the end-of-recording WARN names the
// count, protocol, destination, and retirement reason ("parser hung").
func TestRetiredParserBeforeStopEmitsPlainEnglishSummary(t *testing.T) {
	proxy.IsolateGlobalSyncMock(t)
	core, logs := observer.New(zapcore.DebugLevel)
	logger := zap.New(core)

	tcs := make(chan *models.TestCase, 1)
	router := chi.NewRouter()
	routes.DefaultRoutes{}.New(router, incomingOnly{tc: tcs}, logger)
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	body, _ := json.Marshal(models.IncomingReq{})
	client := &http.Client{Timeout: time.Minute}
	resp, err := client.Post(srv.URL+"/agent/incoming", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("record route answered %d", resp.StatusCode)
	}

	sent, arrived, dstAddr := proxy.RetireAParserHungBeforeStop(t, logger)

	const name = "over-retired-parser"
	tcs <- &models.TestCase{
		Name:     name,
		Kind:     models.HTTP,
		HTTPReq:  models.HTTPReq{Timestamp: sent},
		HTTPResp: models.HTTPResp{Timestamp: arrived},
	}
	close(tcs)

	streamed, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading stream: %v", err)
	}
	if bytes.Contains(streamed, []byte(name)) {
		t.Errorf("test case overlapping retired parser was streamed")
	}

	deadline := time.Now().Add(30 * time.Second)
	for logs.FilterMessage("agent: recording complete").Len() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no summary once stream ended")
		}
		time.Sleep(time.Millisecond)
	}

	said := logs.FilterMessageSnippet("left out because the http recorder for").All()
	if len(said) != 1 {
		t.Fatalf("got %d retired-recorder summary WARNs, want 1; warns=%v", len(said), logs.FilterLevelExact(zapcore.WarnLevel).All())
	}
	e := said[0]
	if e.Level != zapcore.WarnLevel {
		t.Errorf("level=%v, want WARN", e.Level)
	}
	for _, wantSub := range []string{"1 test was left out", "http recorder for " + dstAddr + " retired (parser hung)"} {
		if !strings.Contains(e.Message, wantSub) {
			t.Errorf("summary %q missing %q", e.Message, wantSub)
		}
	}
	if strings.Contains(e.Message, "while traffic was active") {
		t.Errorf("summary must not claim 'while traffic was active': %q", e.Message)
	}
}
