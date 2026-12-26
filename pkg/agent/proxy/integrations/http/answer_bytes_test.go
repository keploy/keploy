package http

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/md5"
	"encoding/base64"
	"fmt"
	"math/rand"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/bodydigest"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

// mainBuildMockResponseBytes is buildMockResponseBytes as origin/main
// (f6e2d456d) has it, copied verbatim but for its receiver: the rows compare
// the answers served with it.
func mainBuildMockResponseBytes(h *HTTP, stub *models.Mock) ([]byte, error) {
	name := ""
	if stub != nil {
		name = stub.Name
	}
	stub, err := withResponse(stub)
	if err != nil {
		return nil, err
	}
	if stub == nil || stub.Spec.HTTPResp == nil {
		return nil, fmt.Errorf("http: mock %q has no response to serialize", name)
	}
	protoMajor, protoMinor := 1, 1
	method := ""
	if stub.Spec.HTTPReq != nil {
		protoMajor, protoMinor = stub.Spec.HTTPReq.ProtoMajor, stub.Spec.HTTPReq.ProtoMinor
		method = string(stub.Spec.HTTPReq.Method)
	}
	statusLine := fmt.Sprintf("HTTP/%d.%d %d %s\r\n", protoMajor, protoMinor,
		stub.Spec.HTTPResp.StatusCode, http.StatusText(stub.Spec.HTTPResp.StatusCode))
	body := stub.Spec.HTTPResp.Body
	header := pkg.ToWireHTTPHeader(stub.Spec.HTTPResp.Header, stub.Spec.HTTPResp.HeaderLineLengths)
	var respBody string
	if encoding, ok := header["Content-Encoding"]; ok && len(encoding) > 0 {
		compressed, err := pkg.Compress(h.Logger, encoding[0], []byte(body))
		if err != nil {
			return nil, err
		}
		respBody = string(compressed)
	} else {
		respBody = body
	}
	// The digests the recorded body matched as its server sent it, over the
	// bytes sent now (models.MetadataBodyDigestsKey): obfuscation, encryption
	// and a variable rewrite a body, and keploy's compressor is not the
	// server's. Those it did not match are sent as recorded.
	bodydigest.Apply(stub.Spec.Metadata[models.MetadataBodyDigestsKey], header, body, respBody)
	noBody := responseHasNoBody(method, stub.Spec.HTTPResp.StatusCode)
	var headers string
	for key, values := range header {
		if key == "Content-Length" && !noBody {
			values = []string{strconv.Itoa(len(respBody))}
		}
		for _, value := range values {
			headers += fmt.Sprintf("%s: %s\r\n", key, value)
		}
	}
	return []byte(statusLine + headers + "\r\n" + respBody), nil
}

// answerShape splits an answer into its status line, its header lines sorted
// (a Go map gives them in a different order on each build) and its body.
func answerShape(t *testing.T, wire []byte) (string, []string, []byte) {
	t.Helper()
	head, body, ok := bytes.Cut(wire, []byte("\r\n\r\n"))
	if !ok {
		t.Fatalf("answer has no end of header: %q", wire)
	}
	lines := strings.Split(string(head), "\r\n")
	status, fields := lines[0], append([]string(nil), lines[1:]...)
	if len(fields) == 1 && fields[0] == "" {
		fields = nil
	}
	sort.Strings(fields)
	return status, fields, body
}

// sameAnswer fails unless got is the answer want is: the same status line,
// the same header lines and the same body bytes.
func sameAnswer(t *testing.T, what string, want, got []byte) {
	t.Helper()
	ws, wf, wb := answerShape(t, want)
	gs, gf, gb := answerShape(t, got)
	if ws != gs || strings.Join(wf, "\n") != strings.Join(gf, "\n") || !bytes.Equal(wb, gb) {
		t.Fatalf("%s: answer differs from main's\nmain:   %q\nbranch: %q", what, want, got)
	}
}

func gzipAt(t *testing.T, s string, level int) []byte {
	t.Helper()
	var b bytes.Buffer
	w, err := gzip.NewWriterLevel(&b, level)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(s)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// answerPool is n recorded HTTP mocks of every shape the serializer reads:
// request protocol and method (a HEAD's answer has no body), status codes with
// and without a body or a status text, no to a dozen header lines, a stale or
// missing Content-Length, gzip, brotli and an encoding keploy does not
// compress, a value recorded from several lines, and digest headers over the
// body and over a body compressed otherwise than keploy compresses it.
func answerPool(t *testing.T, n int) []*models.Mock {
	t.Helper()
	r := rand.New(rand.NewSource(int64(n)))
	methods := []models.Method{"GET", "POST", "HEAD", "PUT", "DELETE"}
	statuses := []int{200, 201, 204, 206, 301, 304, 404, 418, 500, 299, 103}
	encodings := []string{"", "", "gzip", "br", "deflate", "identity"}
	protos := [][2]int{{1, 1}, {1, 1}, {1, 0}, {2, 0}}
	pool := make([]*models.Mock, 0, n)
	for i := range n {
		body := ""
		switch r.Intn(4) {
		case 1:
			body = fmt.Sprintf(`{"id":%d,"name":"item-%d"}`, i, i)
		case 2:
			body = strings.Repeat(fmt.Sprintf("row %d;", i), 1+r.Intn(400))
		case 3:
			body = strings.Repeat("x", r.Intn(70_000))
		}
		header := map[string]string{"Content-Type": "application/json"}
		for h := range r.Intn(12) {
			header["X-H"+strconv.Itoa(h)] = strings.Repeat("v", r.Intn(40))
		}
		switch r.Intn(3) {
		case 0:
			header["Content-Length"] = strconv.Itoa(len(body))
		case 1:
			header["Content-Length"] = "999"
		}
		var lines models.HeaderLineLengths
		if r.Intn(4) == 0 {
			header["Set-Cookie"] = "a=1,b=22,c=333"
			lines = models.HeaderLineLengths{"Set-Cookie": {3, 4, 5}}
		}
		wire := []byte(body)
		if enc := encodings[r.Intn(len(encodings))]; enc != "" {
			header["Content-Encoding"] = enc
			if enc == "gzip" {
				wire = gzipAt(t, body, gzip.BestSpeed)
			}
		}
		if r.Intn(3) == 0 {
			sum := md5.Sum([]byte(body))
			if r.Intn(2) == 0 {
				sum = md5.Sum(wire)
			}
			header["Content-MD5"] = base64.StdEncoding.EncodeToString(sum[:])
		}
		meta := map[string]string{"type": "mocks"}
		if note := bodydigest.Note(header, []byte(body), wire); note != "" {
			meta[models.MetadataBodyDigestsKey] = note
		}
		proto := protos[r.Intn(len(protos))]
		m := &models.Mock{
			Kind: models.HTTP,
			Name: fmt.Sprintf("mock-%d", i),
			Spec: models.MockSpec{
				Metadata: meta,
				HTTPReq:  &models.HTTPReq{Method: methods[r.Intn(len(methods))], ProtoMajor: proto[0], ProtoMinor: proto[1], URL: fmt.Sprintf("http://dep/items/%d", i)},
				HTTPResp: &models.HTTPResp{StatusCode: statuses[r.Intn(len(statuses))], Header: header, Body: body, HeaderLineLengths: lines},
			},
		}
		m.MarkPooled()
		pool = append(pool, m)
	}
	return pool
}

// ownKeptAnswers gives t a table of kept answers of its own at the agent's
// limit (answerKeepLimit), the process's back after it. The process's table
// holds the answers of the rows before t until the collector takes their
// recordings (forget), so it may have no room left: an answer served again
// is then built on every serve, the same bytes (encodeAnswer), but not kept.
// Only a row that holds the table's own bookkeeping (what it keeps, how many
// builds go through it) reads a table of its own this way.
func ownKeptAnswers(t *testing.T) {
	t.Helper()
	was := keptAnswers
	keptAnswers = newAnswerTable(answerKeepLimit)
	t.Cleanup(func() { keptAnswers = was })
}

// A row that reads what the table keeps reads its own (ownKeptAnswers):
// with the process's table full, as the rows before it can leave it until
// the collector takes their recordings, an answer served again is still
// built twice and kept, and the process's table is back after the row.
func TestARowReadsItsOwnKeptAnswersWhateverTheProcesssHold(t *testing.T) {
	process := keptAnswers
	process.held.Add(answerKeepLimit)
	defer process.held.Add(-answerKeepLimit)
	t.Run("an answer served again", TestAnAnswerServedAgainIsNotBuiltAgain)
	if keptAnswers != process {
		t.Fatal("the row left its own table as the process's")
	}
}

// TestAnswersAreMainsAnswers serves every mock of pools of 100, 1k and 10k
// three times (built, built and kept, written from the kept bytes) with the
// proven switch off and on, and compares each answer with main's. The mocks
// share no state but the kept answers, which the agent's calls serve at once,
// so each pool's are served in shards at once (inShards).
func TestAnswersAreMainsAnswers(t *testing.T) {
	for _, proven := range []bool{false, true} {
		for _, n := range []int{100, 1_000, 10_000} {
			t.Run(fmt.Sprintf("proven=%v/n=%d", proven, n), func(t *testing.T) {
				t.Setenv(provenswitch.Env, map[bool]string{false: "0", true: "1"}[proven])
				h := newHTTP()
				pool := answerPool(t, n)
				inShards(t, len(pool), func(t *testing.T, i int) {
					m := pool[i]
					want, err := mainBuildMockResponseBytes(h, m)
					if err != nil {
						t.Fatalf("%s: main: %v", m.Name, err)
					}
					var kept []byte
					for serve := range 3 {
						got, err := h.buildMockResponseBytes(m)
						if err != nil {
							t.Fatalf("%s serve %d: %v", m.Name, serve, err)
						}
						sameAnswer(t, fmt.Sprintf("%s serve %d", m.Name, serve), want, got)
						if serve == 2 && len(got) <= answerKeepLimit && !bytes.Equal(got, kept) {
							t.Fatalf("%s: third serve is not the bytes kept at the second", m.Name)
						}
						kept = got
					}
					// A copy of the pooled mock (not pooled) is built.
					got, err := h.buildMockResponseBytes(m.ShallowCopy())
					if err != nil {
						t.Fatal(err)
					}
					sameAnswer(t, m.Name+" copy", want, got)
				})
			})
		}
	}
}

// TestAnswersAreMainsOnRecordedSets compares every answer of the HTTP mocks
// recorded under KEPLOY_HTTP_RECORDINGS (the box harness's sets) with main's.
func TestAnswersAreMainsOnRecordedSets(t *testing.T) {
	dir := os.Getenv("KEPLOY_HTTP_RECORDINGS")
	if dir == "" {
		t.Skip("KEPLOY_HTTP_RECORDINGS is not set")
	}
	h := newHTTP()
	sets := recordedHTTPSets(t, dir)
	if len(sets) == 0 {
		t.Fatalf("no HTTP mocks under %s", dir)
	}
	for path, pool := range sets {
		for _, m := range pool {
			want, err := mainBuildMockResponseBytes(h, m)
			if err != nil {
				t.Fatalf("%s %s: main: %v", path, m.Name, err)
			}
			for serve := range 3 {
				got, err := h.buildMockResponseBytes(m)
				if err != nil {
					t.Fatalf("%s %s serve %d: %v", path, m.Name, serve, err)
				}
				sameAnswer(t, fmt.Sprintf("%s %s serve %d", path, m.Name, serve), want, got)
			}
		}
		t.Logf("%s: %d answers x 3 serves equal to main's", path, len(pool))
	}
}

// TestAnswersServedRewrittenAreBuiltEachServe: an answer the variable pass or
// the correlation pass rewrites, a large parked answer (> 256 KiB), and one
// served from a mock that reads its response otherwise (a HEAD's) are built on
// every serve, while a small parked answer (<= 256 KiB) keeps its encoded wire
// bytes from the second serve on without re-hydrating from disk.
func TestAnswersServedRewrittenAreBuiltEachServe(t *testing.T) {
	h := newHTTP()
	resp := func() *models.HTTPResp {
		return &models.HTTPResp{StatusCode: 200, Body: `{"id":"r-1"}`, Header: map[string]string{"Content-Length": "12", "Content-Type": "application/json"}}
	}
	bigBody := strings.Repeat("B", spilledAnswerKeepMaxEntry+1024)
	largeSpilled := &models.Mock{Kind: models.HTTP, Name: "large-spilled", Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Method: "GET", ProtoMajor: 1, ProtoMinor: 1}}}
	largeSpilled.SetSpilledSize(func() (*models.HTTPResp, []models.MongoResponse, error) {
		return &models.HTTPResp{StatusCode: 200, Body: bigBody, Header: map[string]string{"Content-Type": "text/plain"}}, nil, nil
	}, int64(len(bigBody)))
	withVars := &models.Mock{Kind: models.HTTP, Name: "vars", Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Method: "GET", ProtoMajor: 1, ProtoMinor: 1}, HTTPResp: resp(),
		Variables: models.MockVariables{"id": {Recorded: "r-1"}}}}
	correlated := &models.Mock{Kind: models.HTTP, Name: "corr", Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Method: "GET", ProtoMajor: 1, ProtoMinor: 1}, HTTPResp: resp(),
		Correlations: []models.FieldCorrelation{{RequestPath: "body.id", RecordedValue: "r-1"}}}}
	for _, m := range []*models.Mock{largeSpilled, withVars, correlated} {
		m.MarkPooled()
		if keepsAnswer(m) {
			t.Fatalf("%s: keepsAnswer = true", m.Name)
		}
		if keepsSpilledAnswer(m) {
			t.Fatalf("%s: keepsSpilledAnswer = true", m.Name)
		}
		before := keptAnswers.builds.Load()
		for range 3 {
			want, err := mainBuildMockResponseBytes(h, m)
			if err != nil {
				t.Fatal(err)
			}
			got, err := h.buildMockResponseBytes(m)
			if err != nil {
				t.Fatal(err)
			}
			sameAnswer(t, m.Name, want, got)
		}
		if n := keptAnswers.builds.Load() - before; n != 0 {
			t.Fatalf("%s: %d builds went through the kept answers", m.Name, n)
		}
	}

	// Small parked answer (<= 256 KiB, gzipped): serves 1 and 2 hydrate and
	// encode; serves 3..5 reuse the kept wire bytes without re-hydrating.
	var hydrations atomic.Int64
	smallBody := strings.Repeat(`{"cfg":"v1","enabled":true}`, 4096) // ~110 KiB
	smallSpilled := &models.Mock{Kind: models.HTTP, Name: "small-spilled-gzip", Spec: models.MockSpec{
		HTTPReq: &models.HTTPReq{Method: "GET", ProtoMajor: 1, ProtoMinor: 1},
	}}
	smallSpilled.SetSpilledSize(func() (*models.HTTPResp, []models.MongoResponse, error) {
		hydrations.Add(1)
		return &models.HTTPResp{
			StatusCode: 200,
			Body:       smallBody,
			Header:     map[string]string{"Content-Type": "application/json", "Content-Encoding": "gzip"},
		}, nil, nil
	}, int64(len(smallBody)))
	smallSpilled.MarkPooled()
	if !keepsSpilledAnswer(smallSpilled) {
		t.Fatal("small-spilled-gzip: keepsSpilledAnswer = false, want true")
	}
	wantSmall, err := mainBuildMockResponseBytes(h, smallSpilled)
	if err != nil {
		t.Fatal(err)
	}
	hydrations.Store(0)
	beforeSmall := keptAnswers.builds.Load()
	for i := range 5 {
		got, err := h.buildMockResponseBytes(smallSpilled)
		if err != nil {
			t.Fatalf("serve %d: %v", i+1, err)
		}
		sameAnswer(t, "small-spilled-gzip", wantSmall, got)
	}
	if n := keptAnswers.builds.Load() - beforeSmall; n != 2 {
		t.Fatalf("small-spilled-gzip: %d builds across 5 serves, want 2 (1st marks seen, 2nd keeps, 3rd..5th reuse)", n)
	}
	if n := hydrations.Load(); n != 2 {
		t.Fatalf("small-spilled-gzip: %d disk hydrations across 5 serves, want 2", n)
	}

	// Live claim() + writeMockResponseBefore() loop on a small parked reusable
	// mock MUST also skip disk hydration on serves 3..5 (only 2 total disk
	// hydrations across 5 claims + writes, not 5).
	var claimHydrations atomic.Int64
	claimSpilled := &models.Mock{
		Kind: models.HTTP,
		Name: "small-spilled-claim-reuse",
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{Method: "GET", ProtoMajor: 1, ProtoMinor: 1},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
	claimSpilled.SetSpilledSize(func() (*models.HTTPResp, []models.MongoResponse, error) {
		claimHydrations.Add(1)
		return &models.HTTPResp{
			StatusCode: 200,
			Body:       smallBody,
			Header:     map[string]string{"Content-Type": "application/json", "Content-Encoding": "gzip"},
		}, nil, nil
	}, int64(len(smallBody)))
	claimSpilled.MarkPooled()
	claimDb := &mockMemDb{mocks: []*models.Mock{claimSpilled}, updateUnFilteredReturn: true}
	for i := range 5 {
		served, claimed, err := h.claim(context.Background(), claimSpilled, claimDb, nil, nil)
		if err != nil || !claimed {
			t.Fatalf("claim serve %d: claimed=%v err=%v", i+1, claimed, err)
		}
		var out bytes.Buffer
		if _, _, err := h.writeMockResponseBefore(context.Background(), &out, served, nil); err != nil {
			t.Fatalf("write serve %d: %v", i+1, err)
		}
		sameAnswer(t, fmt.Sprintf("claim-reuse-%d", i+1), wantSmall, out.Bytes())
	}
	if n := claimHydrations.Load(); n != 2 {
		t.Fatalf("small-spilled-claim-reuse: %d disk hydrations across 5 claim+write serves, want 2", n)
	}
	// Callers needing hydrated HTTPResp (e.g. learn/servedExchange, LearnMatch)
	// MUST still receive a hydrated response even when keptAnswers has a hit.
	needCtx := context.WithValue(context.Background(), needHydratedResponseKey{}, true)
	hydratedOut, claimed, err := h.claim(needCtx, claimSpilled, claimDb, nil, nil)
	if err != nil || !claimed || hydratedOut == nil || hydratedOut.Spec.HTTPResp == nil {
		t.Fatalf("needHydratedResponseKey claim: claimed=%v err=%v respNil=%v", claimed, err, hydratedOut == nil || hydratedOut.Spec.HTTPResp == nil)
	}
	if n := claimHydrations.Load(); n != 3 {
		t.Fatalf("needHydratedResponseKey claim: hydrations=%d, want 3", n)
	}

	// A small parked mock rewritten by renderCorrelations MUST detach its
	// spilled origin so distinct live bindings never collide in keptAnswers.
	corrSpilled := &models.Mock{
		Kind: models.HTTP,
		Name: "small-spilled-corr",
		Spec: models.MockSpec{
			HTTPReq:      &models.HTTPReq{Method: "GET", ProtoMajor: 1, ProtoMinor: 1},
			Correlations: []models.FieldCorrelation{{RequestPath: "body.id", RecordedValue: "r-1"}},
		},
	}
	corrSpilled.SetSpilledSize(func() (*models.HTTPResp, []models.MongoResponse, error) {
		return resp(), nil, nil
	}, int64(len(resp().Body)))
	corrSpilled.MarkPooled()
	hydratedCorr, err := withResponse(corrSpilled)
	if err != nil {
		t.Fatal(err)
	}
	rewritten := renderCorrelations(hydratedCorr, map[string]string{"body.id": "live-99"})
	if rewritten.SpilledResponseKey() != nil {
		t.Fatal("renderCorrelations must detach SpilledResponseKey on rewritten copy")
	}
	if keepsSpilledAnswer(rewritten) {
		t.Fatal("keepsSpilledAnswer must be false for rewritten correlation copy")
	}
	// One response, served from two mocks that read it otherwise: a GET's
	// and a HEAD's (a HEAD's answer keeps its recorded Content-Length, a
	// GET's has it recomputed), an HTTP/1.1 and an HTTP/1.0 request's (the
	// status line), and a mock with a body-digest note and one without (a
	// noted Content-MD5 is recomputed over the body sent, an unnoted one is
	// sent as recorded). Each pair is served alternately, so each mock's
	// answer is kept while the other's is served.
	pair := func(a, b *models.Mock) [2]*models.Mock {
		a.MarkPooled()
		b.MarkPooled()
		return [2]*models.Mock{a, b}
	}
	shared := resp()
	shared.Header["Content-Length"] = "999"
	digested := resp()
	recordedBody := []byte(`{"id":"recorded"}`)
	sum := md5.Sum(recordedBody)
	digested.Header["Content-MD5"] = base64.StdEncoding.EncodeToString(sum[:])
	note := bodydigest.Note(digested.Header, recordedBody, recordedBody)
	if note == "" {
		t.Fatal("precondition: no body-digest note for a Content-MD5 of the body")
	}
	req := func(method string, major, minor int) *models.HTTPReq {
		return &models.HTTPReq{Method: models.Method(method), ProtoMajor: major, ProtoMinor: minor}
	}
	protoResp := resp()
	pairs := [][2]*models.Mock{
		pair(&models.Mock{Kind: models.HTTP, Name: "get", Spec: models.MockSpec{HTTPReq: req("GET", 1, 1), HTTPResp: shared}},
			&models.Mock{Kind: models.HTTP, Name: "head", Spec: models.MockSpec{HTTPReq: req("HEAD", 1, 1), HTTPResp: shared}}),
		pair(&models.Mock{Kind: models.HTTP, Name: "http/1.1", Spec: models.MockSpec{HTTPReq: req("GET", 1, 1), HTTPResp: protoResp}},
			&models.Mock{Kind: models.HTTP, Name: "http/1.0", Spec: models.MockSpec{HTTPReq: req("GET", 1, 0), HTTPResp: protoResp}}),
		pair(&models.Mock{Kind: models.HTTP, Name: "noted", Spec: models.MockSpec{HTTPReq: req("GET", 1, 1), HTTPResp: digested,
			Metadata: map[string]string{models.MetadataBodyDigestsKey: note}}},
			&models.Mock{Kind: models.HTTP, Name: "unnoted", Spec: models.MockSpec{HTTPReq: req("GET", 1, 1), HTTPResp: digested}}),
	}
	for _, p := range pairs {
		var served [2][]byte
		for range 4 {
			for i, m := range p {
				want, err := mainBuildMockResponseBytes(h, m)
				if err != nil {
					t.Fatal(err)
				}
				got, err := h.buildMockResponseBytes(m)
				if err != nil {
					t.Fatal(err)
				}
				sameAnswer(t, m.Name, want, got)
				served[i] = got
			}
		}
		if bytes.Equal(served[0], served[1]) {
			t.Fatalf("precondition: %s and %s are served the same answer %q", p[0].Name, p[1].Name, served[0])
		}
	}
}

// TestARewrittenServeNeverReadsOrFillsKeptAnswers: a serve whose answer is
// rewritten for it (buildAnswer with a rewrite: here a stand-in for an
// identity alias, putting the serve's own pod name in the body and a header)
// is answered with its own rewrite, whether the recording's answer is kept or
// not, and leaves the kept answer as recorded: a serve after it is given the
// recorded answer, never another serve's rewrite.
func TestARewrittenServeNeverReadsOrFillsKeptAnswers(t *testing.T) {
	ownKeptAnswers(t)
	h := newHTTP()
	m := reusedAnswer(`{"holder":"recorded-pod"}`)
	alias := func(pod string) answerRewrite {
		return func(header http.Header, body string) (http.Header, string) {
			header.Set("X-Pod", pod)
			return header, strings.ReplaceAll(body, "recorded-pod", pod)
		}
	}
	recorded, err := mainBuildMockResponseBytes(h, m)
	if err != nil {
		t.Fatal(err)
	}
	plain := func(what string) {
		t.Helper()
		got, err := h.buildMockResponseBytes(m)
		if err != nil {
			t.Fatal(err)
		}
		sameAnswer(t, what, recorded, got)
	}
	rewritten := func(what, pod string) {
		t.Helper()
		got, err := h.buildAnswer(m, alias(pod))
		if err != nil {
			t.Fatal(err)
		}
		_, fields, body := answerShape(t, got)
		wantBody := `{"holder":"` + pod + `"}`
		header := strings.Join(fields, "\n")
		if string(body) != wantBody || !strings.Contains(header, "X-Pod: "+pod) || !strings.Contains(header, "Content-Length: "+strconv.Itoa(len(wantBody))) {
			t.Fatalf("%s: served %q, want the answer rewritten for %s", what, got, pod)
		}
	}
	entry := func() *keptAnswer {
		v, ok := keptAnswers.entries.Load(weak.Make(m.Spec.HTTPResp))
		if !ok {
			t.Fatal("the recording's answer has no entry after a plain serve")
		}
		return v.(*keptAnswer)
	}
	before := keptAnswers.builds.Load()
	plain("first plain serve")
	for i := range 3 {
		rewritten(fmt.Sprintf("rewritten serve %d before the answer is kept", i), fmt.Sprintf("pod-%d", i))
	}
	if entry().wire.Load() != nil {
		t.Fatal("rewritten serves filled the kept answer")
	}
	plain("second plain serve, which keeps the answer")
	if entry().wire.Load() == nil {
		t.Fatal("precondition: a plain answer served twice is not kept")
	}
	for i := range 3 {
		rewritten(fmt.Sprintf("rewritten serve %d after the answer is kept", i), fmt.Sprintf("pod-%d", 10+i))
	}
	plain("plain serve after rewritten ones")
	if n := keptAnswers.builds.Load() - before; n != 2 {
		t.Fatalf("%d builds went through the kept answers, want the two plain serves' only", n)
	}
	runtime.KeepAlive(m)
}

// TestAnAnswerBuiltAgainIsTheBytesServedBefore: an answer's kept bytes go
// with its entry (forget, as when the collector takes its recording), and a
// table with no room keeps none; the answer built again after that is the
// bytes served before, its header lines in one order (encodeAnswer), and
// main's lines. On main they were written in the header map's order, so
// after an eviction the same mock could be served as other bytes. With 32
// header names and with 45: encodeAnswer sorts the names in an array of 32
// on its stack, and past 32 in one on the heap.
func TestAnAnswerBuiltAgainIsTheBytesServedBefore(t *testing.T) {
	for _, names := range []int{32, 45} {
		t.Run(fmt.Sprintf("%d header names", names), func(t *testing.T) {
			answerBuiltAgain(t, names)
		})
	}
}

func answerBuiltAgain(t *testing.T, names int) {
	h := newHTTP()
	m := reusedAnswer(`{"ok":true}`)
	for i := range names - len(m.Spec.HTTPResp.Header) {
		m.Spec.HTTPResp.Header["X-More-"+strconv.Itoa(i)] = "more-" + strconv.Itoa(i)
	}
	if len(m.Spec.HTTPResp.Header) != names {
		t.Fatalf("precondition: the answer has %d header names, want %d", len(m.Spec.HTTPResp.Header), names)
	}
	want, err := mainBuildMockResponseBytes(h, m)
	if err != nil {
		t.Fatal(err)
	}
	key := weak.Make(m.Spec.HTTPResp)
	first, err := h.buildMockResponseBytes(m)
	if err != nil {
		t.Fatal(err)
	}
	sameAnswer(t, "the first serve", want, first)
	for evict := range 50 {
		// Served again (kept, when the table has room) and from what is kept.
		for range 2 {
			got, err := h.buildMockResponseBytes(m)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, first) {
				t.Fatalf("eviction %d: a serve before it is not the first serve's bytes\nfirst: %q\nnow:   %q", evict, first, got)
			}
		}
		keptAnswers.forget(key)
		if _, ok := keptAnswers.entries.Load(key); ok {
			t.Fatal("precondition: the answer's entry is still held after its eviction")
		}
		before := keptAnswers.builds.Load()
		got, err := h.buildMockResponseBytes(m)
		if err != nil {
			t.Fatal(err)
		}
		if keptAnswers.builds.Load() == before {
			t.Fatal("precondition: the serve after an eviction was not built again")
		}
		if !bytes.Equal(got, first) {
			t.Fatalf("eviction %d: the answer built again is not the bytes served before\nbefore: %q\nagain:  %q", evict, first, got)
		}
	}
	full := newAnswerTable(0)
	for serve := range 50 {
		got, err := full.serve(m, h.encodeRecordedAnswer)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, first) {
			t.Fatalf("serve %d from a table with no room is not the bytes served before\nbefore: %q\nagain:  %q", serve, first, got)
		}
	}
	if full.held.Load() != 0 || full.builds.Load() != 50 {
		t.Fatalf("precondition: a table with no room holds %d bytes after %d builds, want 0 after 50", full.held.Load(), full.builds.Load())
	}
	runtime.KeepAlive(m)
}

// reusedAnswer is a recorded answer with a dozen header lines.
func reusedAnswer(body string) *models.Mock {
	header := map[string]string{"Content-Type": "application/json", "Content-Length": strconv.Itoa(len(body))}
	for i := range 10 {
		header["X-Header-"+strconv.Itoa(i)] = "value-" + strconv.Itoa(i)
	}
	m := &models.Mock{Kind: models.HTTP, Name: "reused", Spec: models.MockSpec{
		HTTPReq:  &models.HTTPReq{Method: "GET", ProtoMajor: 1, ProtoMinor: 1},
		HTTPResp: &models.HTTPResp{StatusCode: 200, Header: header, Body: body},
	}}
	m.MarkPooled()
	return m
}

// TestAnAnswerServedAgainIsNotBuiltAgain: an answer served 1,000 times is
// built twice (served once, then served again and kept) and written from the
// kept bytes after, with no allocation. On main every serve built it: 68
// allocations a serve for this answer.
func TestAnAnswerServedAgainIsNotBuiltAgain(t *testing.T) {
	ownKeptAnswers(t)
	h := newHTTP()
	m := reusedAnswer(`{"ok":true}`)
	before := keptAnswers.builds.Load()
	for range 1_000 {
		if _, err := h.buildMockResponseBytes(m); err != nil {
			t.Fatal(err)
		}
	}
	if n := keptAnswers.builds.Load() - before; n != 2 {
		t.Fatalf("1,000 serves built the answer %d times, want 2", n)
	}
	allocs := testing.AllocsPerRun(1_000, func() {
		if _, err := h.buildMockResponseBytes(m); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("a serve of a kept answer allocates %v times, want 0", allocs)
	}
}

// TestAFirstServeAllocatesTheBufferAndAnEntry: an answer a test consumes once
// is built into one buffer of its size. Beyond the header map the wire header
// reads into (pkg.ToWireHTTPHeader), a serve allocates that buffer and the
// kept answers' entry: 25 allocations for this answer of 12 header lines, 12
// bytes or 64 KB. On main a serve allocated 68 times: a fmt.Sprintf and a
// longer string for each header line.
func TestAFirstServeAllocatesTheBufferAndAnEntry(t *testing.T) {
	h := newHTTP()
	const runs = 200
	for _, size := range []int{12, 64 << 10} {
		body := strings.Repeat("b", size)
		mocks := make([]*models.Mock, runs+1)
		for i := range mocks {
			mocks[i] = reusedAnswer(body)
		}
		wireHeader := testing.AllocsPerRun(runs, func() {
			pkg.ToWireHTTPHeader(mocks[0].Spec.HTTPResp.Header, nil)
		})
		next := 0
		allocs := testing.AllocsPerRun(runs, func() {
			if _, err := h.buildMockResponseBytes(mocks[next]); err != nil {
				t.Fatal(err)
			}
			next++
		})
		// The buffer (1), and the kept answers' entry (7: its weak handle,
		// the entry, the map's nodes and the cleanup with its call).
		if limit := wireHeader + 8; allocs > limit {
			t.Fatalf("%d B answer: a first serve allocates %v times, want at most %v (%v for the wire header)", size, allocs, limit, wireHeader)
		}
	}
}

// TestKeptAnswersGoWithTheirRecording: the kept bytes of an answer go when its
// recording is collected, and a table that is full keeps no more.
func TestKeptAnswersGoWithTheirRecording(t *testing.T) {
	h := newHTTP()
	table := newAnswerTable(1 << 20)
	func() {
		m := reusedAnswer(strings.Repeat("k", 1_000))
		for range 3 {
			if _, err := table.serve(m, h.encodeRecordedAnswer); err != nil {
				t.Fatal(err)
			}
		}
	}()
	if table.held.Load() == 0 {
		t.Fatal("an answer served three times is not kept")
	}
	// Cleanups run on their own goroutine after a collection; wait for it.
	for i := 0; table.held.Load() != 0 || entriesOf(table) != 0; i++ {
		if i == 10_000 {
			t.Fatalf("after %d collections the table still holds %d bytes in %d entries", i, table.held.Load(), entriesOf(table))
		}
		runtime.GC()
		time.Sleep(time.Millisecond)
	}

	small := newAnswerTable(100)
	m := reusedAnswer(strings.Repeat("s", 1_000))
	for range 5 {
		if _, err := small.serve(m, h.encodeRecordedAnswer); err != nil {
			t.Fatal(err)
		}
	}
	if small.held.Load() != 0 || small.builds.Load() != 5 {
		t.Fatalf("a full table holds %d bytes after %d builds, want 0 bytes after 5", small.held.Load(), small.builds.Load())
	}
	runtime.KeepAlive(m)
}

func entriesOf(t *answerTable) int {
	n := 0
	t.entries.Range(func(any, any) bool { n++; return true })
	return n
}
