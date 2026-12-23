package proxy

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// TestHandleConnection_PartialHTTPHeaderCloseReturnsEOFWithoutErrorLog proves
// that when an application sends partial HTTP/1 headers and closes the socket
// — either immediately or after another partial chunk — handleConnection
// returns io.EOF promptly (never spinning on EOF) and emits zero ERROR logs.
func TestHandleConnection_PartialHTTPHeaderCloseReturnsEOFWithoutErrorLog(t *testing.T) {
	const deadline = 2 * time.Second

	cases := []struct {
		name   string
		chunks []string
	}{
		{
			name:   "close_immediately_after_first_partial_chunk",
			chunks: []string{"GET /half HTTP/1.1\r\n"},
		},
		{
			name:   "close_after_second_partial_chunk_in_continuation_loop",
			chunks: []string{"GET /half HTTP/1.1\r\n", "Host: api.example\r\n"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolateGlobalSyncMock(t)
			core, logs := observer.New(zap.ErrorLevel)
			logger := zap.New(core)

			cfg := config.New()
			cfg.Agent.Mode = models.MODE_TEST
			p := New(logger, fakeDestInfo{dest: ipv4Dest(t, "127.0.0.1:61613")}, cfg)
			p.nsswitchData = []byte("preseeded-by-test")
			if err := p.InitIntegrations(context.Background()); err != nil {
				t.Fatal(err)
			}
			if err := p.Mock(context.Background(), models.OutgoingOptions{DisableMysqlAutoDetect: true, Mocking: true}); err != nil {
				t.Fatal(err)
			}

			app, src := acceptedConn(t)
			ctx, cancel := context.WithTimeout(context.Background(), deadline)
			defer cancel()

			done := make(chan error, 1)
			go func() {
				done <- p.handleConnection(ctx, src)
			}()

			for i, chunk := range tc.chunks {
				if i > 0 {
					time.Sleep(20 * time.Millisecond)
				}
				if _, err := io.WriteString(app, chunk); err != nil {
					t.Fatalf("write chunk %d: %v", i, err)
				}
			}
			time.Sleep(20 * time.Millisecond)
			_ = app.Close()

			select {
			case err := <-done:
				if !errors.Is(err, io.EOF) {
					t.Fatalf("handleConnection err = %v, want io.EOF", err)
				}
			case <-time.After(deadline):
				t.Fatal("handleConnection did not return promptly after peer closed mid-HTTP-headers")
			}

			if logs.Len() != 0 {
				t.Fatalf("expected 0 ERROR logs on client close mid-headers, got %d: %+v", logs.Len(), logs.All())
			}
		})
	}
}
