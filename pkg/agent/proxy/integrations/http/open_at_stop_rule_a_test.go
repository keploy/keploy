package http

import (
	"context"
	"errors"
	nethttp "net/http"
	"net/url"
	"os"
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

type startupOpenAtStopDb struct {
	*mockMemDb

	mu         sync.Mutex
	markedUsed []models.Mock
}

func (d *startupOpenAtStopDb) ExactServing() bool            { return true }
func (d *startupOpenAtStopDb) OutsideTestView() (bool, bool) { return true, true }
func (d *startupOpenAtStopDb) GetStartupMocks() ([]*models.Mock, error) {
	return d.mocks, nil
}
func (d *startupOpenAtStopDb) GetSessionScopedMocks() ([]*models.Mock, error) {
	return nil, nil
}
func (d *startupOpenAtStopDb) MarkMockAsUsed(m models.Mock) bool {
	d.mu.Lock()
	d.markedUsed = append(d.markedUsed, m)
	d.mu.Unlock()
	return true
}

func (d *startupOpenAtStopDb) usedNames() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, 0, len(d.markedUsed))
	for _, m := range d.markedUsed {
		out = append(out, m.Name)
	}
	return out
}

func newOpenAtStopHeldMock() *models.Mock {
	return &models.Mock{
		Name: "mock-held",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":      "HTTP_CLIENT",
				"operation": "GET",
				"lifetime":  "session",
			},
			HTTPReq: &models.HTTPReq{
				Method:     "GET",
				URL:        "http://127.0.0.1:18091/held",
				ProtoMajor: 1,
				ProtoMinor: 1,
				Header: map[string]string{
					"Host": "127.0.0.1:18091",
				},
			},
			HTTPResp: &models.HTTPResp{},
			Fault: &models.Fault{
				Kind:       models.FaultTimeout,
				OpenAtStop: true,
			},
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime: models.LifetimeSession,
		},
	}
}

func newExpectContinueRefusedMock() *models.Mock {
	return &models.Mock{
		Name: "mock-ec-413",
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                               "HTTP_CLIENT",
				"operation":                          "POST",
				"lifetime":                           "session",
				models.MetadataExpectContinueRefused: "true",
			},
			HTTPReq: &models.HTTPReq{
				Method:     "POST",
				URL:        "http://127.0.0.1:18091/upload",
				ProtoMajor: 1,
				ProtoMinor: 1,
				Header: map[string]string{
					"Host":           "127.0.0.1:18091",
					"Expect":         "100-continue",
					"Content-Length": "16",
				},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 413,
				Header:     map[string]string{"Content-Length": "0"},
			},
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime: models.LifetimeSession,
		},
	}
}

func TestHTTP_RuleAOutsideSecondLook_SkipsOpenAtStopAndExpectContinueRefused(t *testing.T) {
	heldMock := newOpenAtStopHeldMock()
	ecMock := newExpectContinueRefusedMock()
	db := &startupOpenAtStopDb{
		mockMemDb: &mockMemDb{
			mocks:                  []*models.Mock{heldMock, ecMock},
			updateUnFilteredReturn: true,
		},
	}
	h := &HTTP{Logger: zap.NewNop()}
	ctx := context.Background()

	heldURL, err := url.Parse("http://127.0.0.1:18091/held")
	if err != nil {
		t.Fatal(err)
	}
	heldIn := &req{
		method: nethttp.MethodGet,
		url:    heldURL,
		header: nethttp.Header{"Host": {"127.0.0.1:18091"}},
	}
	heldDest := liveDestination(ctx, heldIn)

	if got := h.selectOutsideRuleASecondLookFromStore(ctx, heldIn, heldDest, db, strictNoise{}, nil, nil, nil, true); got != nil {
		t.Fatalf("selectOutsideRuleASecondLookFromStore matched open_at_stop mock %q; want nil so openAtStopOnlyKey pass handles claim/MarkMockAsUsed", got.Name)
	}
	if got := h.selectOutsideRuleASecondLook(ctx, heldIn, heldDest, db, strictNoise{}, []*models.Mock{heldMock}, nil); got != nil {
		t.Fatalf("selectOutsideRuleASecondLook matched open_at_stop mock %q; want nil", got.Name)
	}
	if matches := findAllExactHTTPMatchesInRecordedSet(db, heldIn, heldDest); len(matches) != 0 {
		t.Fatalf("findAllExactHTTPMatchesInRecordedSet matched %d open_at_stop mock(s); want 0", len(matches))
	}

	ecURL, err := url.Parse("http://127.0.0.1:18091/upload")
	if err != nil {
		t.Fatal(err)
	}
	ecIn := &req{
		method: nethttp.MethodPost,
		url:    ecURL,
		header: nethttp.Header{
			"Host":           {"127.0.0.1:18091"},
			"Expect":         {"100-continue"},
			"Content-Length": {"16"},
		},
	}
	ecDest := liveDestination(ctx, ecIn)

	if got := h.selectOutsideRuleASecondLookFromStore(ctx, ecIn, ecDest, db, strictNoise{}, nil, nil, nil, true); got != nil {
		t.Fatalf("selectOutsideRuleASecondLookFromStore matched expect-continue refused mock %q; want nil", got.Name)
	}
	if got := h.selectOutsideRuleASecondLook(ctx, ecIn, ecDest, db, strictNoise{}, []*models.Mock{ecMock}, nil); got != nil {
		t.Fatalf("selectOutsideRuleASecondLook matched expect-continue refused mock %q; want nil", got.Name)
	}
}

func TestHTTP_OpenAtStop_StartupHeldCall_MarkedUsedForFaultsServedSummary(t *testing.T) {
	const rawReq = "GET /held HTTP/1.1\r\nHost: 127.0.0.1:18091\r\n\r\n"

	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)
			heldMock := newOpenAtStopHeldMock()
			db := &startupOpenAtStopDb{
				mockMemDb: &mockMemDb{
					mocks:                  []*models.Mock{heldMock},
					updateUnFilteredReturn: true,
				},
			}
			app, proxy := tcpPair(t)
			t.Cleanup(func() { _ = app.Close() })
			if _, err := app.Write([]byte(rawReq)); err != nil {
				t.Fatal(err)
			}
			if _, err := readFullConn(proxy, len(rawReq)); err != nil {
				t.Fatal(err)
			}

			marks := newIdleMarks()
			ctx, cancel := context.WithCancel(integrations.WithRequestHolder(context.Background(), marks))
			t.Cleanup(cancel)
			core, logs := observer.New(zapcore.InfoLevel)
			done := make(chan error, 1)
			go func() {
				err := (&HTTP{Logger: zap.New(core)}).decodeHTTP(ctx, []byte(rawReq), proxy, nil, db, models.OutgoingOptions{})
				_ = proxy.Close()
				done <- err
			}()

			got, err := readsThenNothing(app, "", 200*time.Millisecond)
			if got != "" || !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("app read %q, err=%v; want empty body held until deadline", got, err)
			}
			awaitServed(t, logs)

			cancel()
			select {
			case err := <-done:
				if err != nil && !errors.Is(err, context.Canceled) {
					t.Fatalf("decodeHTTP returned %v on cancel; want nil or context.Canceled", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("decodeHTTP did not exit on cancel")
			}

			for _, entry := range logs.All() {
				if strings.Contains(entry.Message, "outside-of-test call answered by non-consuming second look") {
					t.Fatalf("open_at_stop mock was stolen by outside non-consuming second look: %q", entry.Message)
				}
			}

			used := db.usedNames()
			if len(used) != 1 || used[0] != "mock-held" {
				t.Fatalf("MarkMockAsUsed recorded %v; want [mock-held] so FaultsServed reports the served open_at_stop fault", used)
			}

			states := []models.MockState{{
				Name:      "mock-held",
				Timestamp: time.Now().UnixNano(),
			}}
			lines := models.FaultsServed(states, func(name string) string {
				if name == "mock-held" {
					return heldMock.FaultServed()
				}
				return ""
			})
			wantLine := "mock-held: open when the recording stopped: no answer, held until the application closed, as recorded"
			if len(lines) != 1 || lines[0] != wantLine {
				t.Fatalf("models.FaultsServed = %q; want [%q]", lines, wantLine)
			}
		})
	}
}
