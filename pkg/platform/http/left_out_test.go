package http

import (
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
)

// partAgent is an agent whose test-case stream carries the parts write writes.
func partAgent(t *testing.T, write func(part func(name string, body any))) *AgentClient {
	t.Helper()
	inner := (&restartingAgent{conns: map[string]int{}, refuse: map[string]int{}, hang: map[string]int{}, slow: map[string]int{}}).handler(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/incoming" {
			inner.ServeHTTP(w, r)
			return
		}
		mw := multipart.NewWriter(w)
		w.Header().Set("Content-Type", "multipart/form-data; boundary="+mw.Boundary())
		write(func(name string, body any) {
			h := textproto.MIMEHeader{}
			h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"`, name))
			p, err := mw.CreatePart(h)
			if err != nil {
				return
			}
			if body != nil {
				_ = json.NewEncoder(p).Encode(body)
			}
		})
		_ = mw.Close()
	}))
	t.Cleanup(srv.Close)
	cfg := &config.Config{}
	cfg.Agent.AgentURI = srv.URL + "/agent"
	storeSession(t, cfg.Agent.AgentURI, false)
	return New(zap.NewNop(), nil, cfg)
}

// Each pod's recording has its own agent and its own receiver: a span reaches
// the recording whose agent told it, and no other. A part a client does not
// know, as "left-out" is to one built before it, is skipped, and the test
// cases around it still come; an agent built before it sends none.
func TestTheClientHandsEachRecordingItsAgentsLeftOutRequests(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	span := func(i int) models.LeftOutRequest {
		r, _ := models.NewLeftOutRequest(at.Add(time.Duration(i)*time.Minute), at.Add(time.Duration(i)*time.Minute+time.Second), models.LeftOutMemoryPressure)
		return r
	}
	testCase := func(name string) *models.TestCase { return &models.TestCase{Name: name, Kind: models.HTTP} }
	for _, tc := range []struct {
		name  string
		write func(part func(string, any))
		want  []models.LeftOutRequest
	}{
		{"pod one", func(part func(string, any)) {
			part("metadata", testCase("a"))
			part("delimiter", nil)
			part(models.LeftOutPart, span(1))
			part("delimiter", nil)
			part(models.LeftOutPart, "not a span")
			part("delimiter", nil)
			part("metadata", testCase("b"))
			part("delimiter", nil)
		}, []models.LeftOutRequest{span(1)}},
		{"pod two", func(part func(string, any)) {
			part("metadata", testCase("a"))
			part("delimiter", nil)
			part(models.LeftOutPart, span(2))
			part("delimiter", nil)
			part("metadata", testCase("b"))
			part("delimiter", nil)
		}, []models.LeftOutRequest{span(2)}},
		{"an older agent, and a part this client does not know", func(part func(string, any)) {
			part("metadata", testCase("a"))
			part("delimiter", nil)
			part("some-later-part", span(3))
			part("delimiter", nil)
			part("metadata", testCase("b"))
			part("delimiter", nil)
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := partAgent(t, tc.write)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			grp, gctx := errgroup.WithContext(ctx)
			gctx = context.WithValue(gctx, models.ErrGroupKey, grp)
			got := make(chan models.LeftOutRequest, 8)
			gctx = models.WithLeftOutReceiver(gctx, func(r models.LeftOutRequest) { got <- r })
			incoming, err := client.GetIncoming(gctx, models.IncomingOptions{})
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"a", "b"} {
				if c, _ := recv(t, incoming); c == nil || c.Name != want {
					t.Fatalf("the stream carried %+v, want test case %q", c, want)
				}
			}
			// "b" came after every span: each is in by now.
			if len(got) != len(tc.want) {
				t.Fatalf("the recording got %d spans, want %d", len(got), len(tc.want))
			}
			for _, want := range tc.want {
				if r := <-got; r != want {
					t.Errorf("got %+v, want %+v", r, want)
				}
			}
		})
	}
}
