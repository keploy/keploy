package http

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// servedCall is what serveReported saw of one call: the answer's status and
// body, and the reports the parser made of it, misses and answers alike.
type servedCall struct {
	status  int
	body    string
	reports []*models.MockMismatchReport
}

// answers is the reports of c that say it was answered (ReportAnswer).
func (c servedCall) answers() []*models.MockMismatchReport {
	var out []*models.MockMismatchReport
	for _, r := range c.reports {
		if r.Answer != "" {
			out = append(out, r)
		}
	}
	return out
}

// serveReported serves raw, a whole request, through decodeHTTP's replay on
// a connection of its own, with a reporter that keeps every report.
func serveReported(t *testing.T, h *HTTP, db *mockMemDb, raw string) servedCall {
	t.Helper()
	return serveReportedWith(t, h, db, models.OutgoingOptions{}, raw)
}

// serveReportedWith is serveReported under opts (keploy.yml's noise, the
// noise mode).
func serveReportedWith(t *testing.T, h *HTTP, db *mockMemDb, opts models.OutgoingOptions, raw string) servedCall {
	t.Helper()
	var mu sync.Mutex
	var reports []*models.MockMismatchReport
	app, proxy := tcpPair(t)
	done := runDecode(t, proxy, func(ctx context.Context) error {
		ctx = models.WithMockMismatchReporter(ctx, func(err error) {
			var withReport interface {
				MismatchReport() *models.MockMismatchReport
			}
			if errors.As(err, &withReport) {
				mu.Lock()
				reports = append(reports, withReport.MismatchReport())
				mu.Unlock()
			}
		})
		return h.decodeHTTP(ctx, []byte(raw), proxy, &models.ConditionalDstCfg{Addr: "127.0.0.1:1"}, db, opts)
	})
	_ = app.SetReadDeadline(time.Now().Add(30 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(app), nil)
	if err != nil {
		t.Fatalf("the app got no answer: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	_ = app.Close()
	select {
	case <-done:
	case <-time.After(30 * time.Second): // the bound only turns a hang into a failure
		t.Fatal("decodeHTTP did not return once the app closed its connection")
	}
	mu.Lock()
	defer mu.Unlock()
	return servedCall{status: resp.StatusCode, body: string(body), reports: slices.Clone(reports)}
}

func getUser(id string) string {
	return "GET /users/" + id + " HTTP/1.1\r\nHost: users.local\r\n\r\n"
}

func searchCall(body string) string {
	return "POST /search HTTP/1.1\r\nHost: users.local\r\nContent-Type: application/json\r\nContent-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n" + body
}

// The quickstart's shape: the recording has GET /users/1 and GET /users/2,
// and a test calls GET /users/3. With the proven switch off the call is
// served user 1's recording, as #4289 made the default for a path id the
// recording lacks, and the parser reports it as answered with another call's
// recording (models.AnswerOtherID), naming the recording, its call and the
// segment that differs, never as the call's own answer. A call the
// recording has is answered with no such report. Under the switch the call
// is not served user 1's recording, and nothing reports it answered so.
func TestACallOfAnotherIDIsReportedAsAnsweredWithAnotherCallsRecording(t *testing.T) {
	recordings := func(t *testing.T, h *HTTP) *mockMemDb {
		return &mockMemDb{mocks: []*models.Mock{
			recordedAs(t, h, "mock-user-1", 1, getUser("1"), jsonAnswer(200, `{"id":1,"name":"Ada Lovelace"}`), nil),
			recordedAs(t, h, "mock-user-2", 2, getUser("2"), jsonAnswer(200, `{"id":2,"name":"Alan Turing"}`), nil),
		}, updateUnFilteredReturn: true}
	}
	t.Run("on", func(t *testing.T) {
		h := newHTTP()
		got := serveReported(t, h, recordings(t, h), getUser("3"))
		if strings.Contains(got.body, "Ada Lovelace") {
			t.Fatalf("GET /users/3 was served user 1's recording under the switch: %d %q", got.status, got.body)
		}
		for _, r := range got.answers() {
			t.Errorf("GET /users/3 was reported answered (%q with %q) under the switch", r.Answer, r.ClosestMock)
		}
		h = newHTTP()
		own := serveReported(t, h, recordings(t, h), getUser("1"))
		if own.status != 200 || !strings.Contains(own.body, "Ada Lovelace") || len(own.reports) != 0 {
			t.Fatalf("GET /users/1 got %d %q with %d reports, want its own recording and none", own.status, own.body, len(own.reports))
		}
	})
}
