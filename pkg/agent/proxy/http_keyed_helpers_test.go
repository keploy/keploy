package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

type wholeReads struct{ *MockManager }

var errWholeReads = errors.New("the row's reference reads the whole pool")

func (wholeReads) RangePerTestMocksWithKey(*integrations.MockIndex, string, func(*models.Mock) bool) error {
	return errWholeReads
}

// corpusMock is recording i of a corpus drawn by r: a GET or a POST of a few
// paths and bodies, so recordings share requests, some stateful (a cursor),
// some of the session tier, some outside the window or undated.
func corpusMock(r *rand.Rand, i int, at time.Time) (m *models.Mock, session bool) {
	method, path, body := corpusReq(r)
	hdr := map[string]string{"Host": "upstream"}
	if body != "" {
		hdr["Content-Type"] = corpusType(body)
	}
	resp := fmt.Sprintf("resp-%d", i)
	m = &models.Mock{
		Version: models.GetVersion(),
		Name:    "mock-" + strconv.Itoa(i),
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": models.HTTPClient},
			HTTPReq:  &models.HTTPReq{Method: models.Method(method), ProtoMajor: 1, ProtoMinor: 1, URL: "http://upstream" + path, Header: hdr, Body: body},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Header: map[string]string{"Content-Length": strconv.Itoa(len(resp))}, Body: resp},
		},
	}
	switch r.Intn(6) {
	case 0: // undated
	case 1: // before the window
		m.Spec.ReqTimestampMock = at.Add(-time.Hour)
		m.Spec.ResTimestampMock = m.Spec.ReqTimestampMock.Add(time.Millisecond)
	default:
		m.Spec.ReqTimestampMock = at.Add(time.Duration(i) * time.Millisecond)
		m.Spec.ResTimestampMock = m.Spec.ReqTimestampMock.Add(500 * time.Microsecond)
	}
	m.TestModeInfo.Lifetime, m.TestModeInfo.LifetimeDerived = models.LifetimePerTest, true
	if session = r.Intn(4) == 0; session {
		m.TestModeInfo.Lifetime = models.LifetimeSession
	}
	if r.Intn(3) == 0 {
		m.TestModeInfo.Consume = models.ConsumeCursorSaturate
	}
	return m, session
}

func corpusReq(r *rand.Rand) (method, path, body string) {
	paths := []string{"/a", "/b", "/a/1"}
	bodies := []string{"", `{"x":1}`, `{"x":2}`, `{"x":1,"y":[1,2]}`, "k=v"}
	method = []string{"GET", "POST"}[r.Intn(2)]
	path = paths[r.Intn(len(paths))]
	if method == "POST" {
		body = bodies[r.Intn(len(bodies))]
	}
	return method, path, body
}

func corpusType(body string) string {
	if strings.HasPrefix(body, "{") {
		return "application/json"
	}
	return "application/x-www-form-urlencoded"
}

// serveWith sends one call through the HTTP integration's replay path under
// opts, the call carrying the header lines extra too. A call that is not
// answered tells its miss too (missOf), so two managers that miss a call alike
// must also report it alike.
func serveWith(h integrations.Integrations, mm integrations.MockMemDb, opts models.OutgoingOptions, extra, method, path, body string) string {
	app, agent := net.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- h.MockOutgoing(ctx, agent, &models.ConditionalDstCfg{}, mm, opts)
		_ = agent.Close()
	}()
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s HTTP/1.1\r\nHost: upstream\r\n%s", method, path, extra)
	if body != "" {
		fmt.Fprintf(&b, "Content-Length: %d\r\nContent-Type: %s\r\n", len(body), corpusType(body))
	}
	b.WriteString("\r\n" + body)
	go func() { _, _ = app.Write([]byte(b.String())) }()
	resp, err := http.ReadResponse(bufio.NewReader(app), nil)
	if err != nil {
		_ = app.Close()
		return "no answer" + missOf(<-done)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	_ = app.Close()
	return fmt.Sprintf("%d %s", resp.StatusCode, got) + missOf(<-done)
}

// replayGap is the part of a repeat's next steps that tells how long after
// the earlier call the call came, at this replay.
var replayGap = regexp.MustCompile(`this call came \S+ after`)

// missOf is what the integration returned for a call, after " | ": its
// error and the miss report it carries, less what tells when the call was
// made (the report's time, a repeat's answer time and gap), so the misses of
// two managers serving one corpus compare. Nothing for no error.
func missOf(err error) string {
	if err == nil {
		return ""
	}
	s := " | " + err.Error()
	var rep interface {
		MismatchReport() *models.MockMismatchReport
	}
	if !errors.As(err, &rep) || rep.MismatchReport() == nil {
		return s
	}
	r := *rep.MismatchReport()
	r.At = time.Time{}
	if r.Repeat != nil {
		note := *r.Repeat
		note.AnsweredAt, note.ReplayGapSeconds = time.Time{}, 0
		r.Repeat = &note
	}
	r.NextSteps = replayGap.ReplaceAllString(r.NextSteps, "this call came later")
	js, err := json.Marshal(r)
	if err != nil {
		return s + " | the report does not encode: " + err.Error()
	}
	return s + " | " + string(js)
}

// The keyed exact-body pass answers every call as the whole read answers it:
// over random corpora of shared requests, stateful recordings, both tiers and
// mocks in and out of the window, each call is served the same recording, or
// missed, by a manager that reads by key and by one that reads the whole

func wideReq(r *rand.Rand) (method, path, body string) {
	paths := []string{"/a", "/a/1", "/u/123", "/u/456", "/u/0123456789abcdef", "/u/abc", "/s/tok1", "/s/tok22", "/b/5/c"}
	bodies := []string{"", `{"x":1}`, `{"x":2}`, `{"x":1,"y":[1,2]}`, `{"y":[1,2],"x":1}`, `{"x":3,"y":[2]}`, "k=v", "k=w"}
	queries := []string{"", "", "?id=1700000000123", "?id=1700000000456"}
	method = []string{"GET", "POST"}[r.Intn(2)]
	path = paths[r.Intn(len(paths))] + queries[r.Intn(len(queries))]
	if method == "POST" {
		body = bodies[r.Intn(len(bodies))]
	}
	return method, path, body
}

// sessionKeyRefused is the manager with its keyed session read refused: a
// call reads the whole pool, as when a store's keyed read fails.
type sessionKeyRefused struct{ *MockManager }

func (sessionKeyRefused) RangeSessionMocksWithKey(*integrations.MockIndex, string, func(*models.Mock) bool) error {
	return errWholeReads
}

// The keyed lax read answers every call as the whole read answers it: over
// random corpora of shared requests, stateful recordings, both tiers and mocks
// in and out of the window, calls that differ from every recording in their
// body, in an id segment, in a token segment, or that no recording answers
// are each served the same recording, or missed, by a manager that reads by
// key and by one that reads the whole pool: with no url noise, under url
// noise that relates paths no id mask does (tok1 and tok22), and under a bare
// pattern that masks every digit run, with the proven switch off and on. A
