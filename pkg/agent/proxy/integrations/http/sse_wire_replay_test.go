//go:build linux || darwin || windows

package http

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/relay"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.uber.org/zap"
)

// sseReplayMockDb wraps mockMemDb so mocks loaded via mockdb.GetFilteredMocks
// (which derives LifetimePerTest + ConsumeCursorSaturate) can be marked used
// during replay.
type sseReplayMockDb struct {
	mockMemDb
}

func (m *sseReplayMockDb) MarkMockAsUsed(_ models.Mock) bool { return true }

// TestReplay_SSEMockPreservesExactWireBytes verifies end-to-end against a real
// SSE HTTP server that recording an outgoing text/event-stream response,
// persisting it to mocks.yaml (both via MockYaml.InsertMock and EncodeMock),
// and replaying it through MockOutgoing delivers the exact recorded bytes to
// the application under both KEPLOY_PROVEN modes.
func TestReplay_SSEMockPreservesExactWireBytes(t *testing.T) {
	cases := []struct {
		name string
		wire string
	}{
		{
			name: "data with optional space",
			wire: "data: longpoll-ok-after-615s\n\n",
		},
		{
			name: "data without optional space",
			wire: "data:no-space\n\n",
		},
		{
			name: "data with double leading space",
			wire: "data:  two-leading-spaces\n\n",
		},
		{
			name: "multi-line data with mixed spacing",
			wire: "data: line 1\ndata:line 2\ndata:  line 3\n\n",
		},
		{
			name: "event id retry with space",
			wire: "event: update\nid: 42\nretry: 3000\ndata: payload\n\n",
		},
		{
			name: "event id retry without space",
			wire: "event:update\nid:42\nretry:3000\ndata:payload\n\n",
		},
		{
			name: "comments with and without space",
			wire: ": keepalive\n\n:tight\n\ndata: after-comments\n\n",
		},
		{
			name: "CRLF line endings",
			wire: "event: crlf\r\nid: 7\r\nretry: 500\r\ndata: line 1\r\ndata: line 2\r\n\r\n",
		},
		{
			name: "LF line endings",
			wire: "event: lf\nid: 7\nretry: 500\ndata: line 1\ndata: line 2\n\n",
		},
		{
			name: "multiple events and extra blank line",
			wire: "data: first\n\n: ping\n\ndata: second\n\n\n",
		},
	}

	for _, tc := range cases {
		eitherSwitch(t, tc.name, func(t *testing.T) {
			// Real tiny SSE server sending tc.wire verbatim.
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Cache-Control", "no-cache")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tc.wire)
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
			}))
			defer srv.Close()

			u, err := url.Parse(srv.URL)
			require.NoError(t, err)
			port, err := strconv.Atoi(u.Port())
			require.NoError(t, err)

			// 1. Capture the real HTTP wire response from the live SSE server and
			// record it through HTTP.recordV2 (the production V2 HTTP recorder).
			rawReq := fmt.Sprintf("GET /events HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", u.Host)
			egressConn, err := net.DialTimeout("tcp", u.Host, 5*time.Second)
			require.NoError(t, err)
			require.NoError(t, egressConn.SetDeadline(time.Now().Add(10*time.Second)))
			_, err = io.WriteString(egressConn, rawReq)
			require.NoError(t, err)
			rawWireResp, err := io.ReadAll(egressConn)
			_ = egressConn.Close()
			require.NoError(t, err)

			// Confirm the live server actually served tc.wire verbatim.
			liveResp, err := http.ReadResponse(bufio.NewReader(strings.NewReader(string(rawWireResp))), nil)
			require.NoError(t, err)
			liveBytes, err := io.ReadAll(liveResp.Body)
			_ = liveResp.Body.Close()
			require.NoError(t, err)
			require.Equal(t, tc.wire, string(liveBytes), "live server bytes during record")

			recordedMock := recordWrites(t, rawReq, []string{string(rawWireResp)}, []time.Time{markAt(1)})
			h := &HTTP{Logger: zap.NewNop()}

			// 2a. Persist via MockYaml.InsertMock (encodeMockInPlace) and reload from disk.
			mockDir := t.TempDir()
			yamlDB := mockdb.New(zap.NewNop(), mockDir, "mocks")
			require.NoError(t, yamlDB.InsertMock(context.Background(), recordedMock, "test-set-0"))
			loadedMocks, err := yamlDB.GetFilteredMocks(context.Background(), "test-set-0", time.Time{}, time.Time{}, nil, nil)
			require.NoError(t, err)
			require.Len(t, loadedMocks, 1)

			// 2b. Also verify EncodeMock/DecodeMocks path (throughDisk).
			viaEncode := throughDisk(t, recordedMock)

			for _, path := range []struct {
				label string
				mock  *models.Mock
			}{
				{label: "InsertMock", mock: loadedMocks[0]},
				{label: "EncodeMock", mock: viaEncode},
			} {
				t.Run(path.label, func(t *testing.T) {
					replayClient, replayProxy := tcpPair(t)
					replayProxy = relay.CountClientWrites(replayProxy)
					mockErr := make(chan error, 1)
					mockCtx, mockCancel := context.WithTimeout(
						integrations.WithRequestHolder(context.Background(), newIdleMarks()),
						10*time.Second,
					)
					defer mockCancel()

					db := &sseReplayMockDb{mockMemDb: mockMemDb{
						mocks:                  []*models.Mock{path.mock},
						updateUnFilteredReturn: true,
						deleteFilteredReturn:   true,
					}}
					dstCfg := &models.ConditionalDstCfg{Port: uint(port)}
					go func() {
						defer func() { _ = replayProxy.Close() }()
						mockErr <- h.MockOutgoing(mockCtx, replayProxy, dstCfg, db, models.OutgoingOptions{})
					}()

					_, err := io.WriteString(replayClient, rawReq)
					require.NoError(t, err)
					require.NoError(t, replayClient.SetReadDeadline(time.Now().Add(10*time.Second)))
					replayedResp, err := http.ReadResponse(bufio.NewReader(replayClient), nil)
					require.NoError(t, err)
					replayedBytes, err := io.ReadAll(replayedResp.Body)
					_ = replayedResp.Body.Close()
					require.NoError(t, err)
					_ = replayClient.Close()
					if merr := <-mockErr; merr != nil && !errors.Is(merr, io.EOF) && !errors.Is(merr, net.ErrClosed) && !errors.Is(merr, context.Canceled) {
						t.Fatalf("MockOutgoing returned unexpected error: %v", merr)
					}
					require.Equal(t, tc.wire, string(replayedBytes),
						"replayed SSE bytes must match recorded bytes verbatim")
				})
			}
		})
	}
}

// TestRecordWritesThroughMockDB_SSEMarksPreserveExactWireBytes verifies that a
// multi-write chunked SSE mock keeps both its exact wire bytes (spaces after
// ':', CRLF line endings) and exact per-write Marks byte offsets through
// mocks.yaml persistence.
func TestRecordWritesThroughMockDB_SSEMarksPreserveExactWireBytes(t *testing.T) {
	head := "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n"
	w1 := "event: one\r\ndata: first\r\n\r\n"
	w2 := ": keepalive\r\n\r\ndata:second\r\ndata:  third\r\n\r\n"
	m := recordWrites(t, marksReq, []string{
		head + chunk(w1),
		chunk(w2) + "0\r\n\r\n",
	}, []time.Time{markAt(1), markAt(2)})

	wantBody := w1 + w2
	require.Equal(t, wantBody, m.Spec.HTTPResp.Body)

	reloaded := throughDisk(t, m)
	require.Equal(t, wantBody, reloaded.Spec.HTTPResp.Body)
	require.Empty(t, reloaded.Spec.HTTPResp.StreamBody, "mock must keep exact wire bytes rather than lossy frames")
	wantMarks(t, reloaded.Spec.HTTPResp.Marks, markAt(1),
		w(len(w1), 1),
		w(len(wantBody), 2),
	)
	require.Equal(t, w1, reloaded.Spec.HTTPResp.Body[:reloaded.Spec.HTTPResp.Marks.Writes[0].Offset])
	require.Equal(t, w2, reloaded.Spec.HTTPResp.Body[reloaded.Spec.HTTPResp.Marks.Writes[0].Offset:reloaded.Spec.HTTPResp.Marks.Writes[1].Offset])

	// Re-encoding a reloaded mock must stay idempotent and lossless.
	again := throughDisk(t, reloaded)
	require.Equal(t, wantBody, again.Spec.HTTPResp.Body)
	require.True(t, strings.Contains(again.Spec.HTTPResp.Body, "data: first\r\n\r\n"))
}
