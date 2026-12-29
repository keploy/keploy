//go:build linux

package agent

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	nethttp "net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	genericparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func defaultMockReplayAgent(t *testing.T) (*Agent, *diskServingProxy) {
	t.Helper()
	p := &diskServingProxy{servingProxy: newServingProxy()}
	t.Cleanup(p.mm.Close)
	cfg := &config.Config{}
	cfg.Agent.Mode = models.MODE_TEST
	cfg.Agent.MockMode = true
	cfg.Test.StrictMockWindow = true
	a := &Agent{logger: zap.NewNop(), Proxy: p, config: cfg, Hooks: &countHooks{}}
	return a, p
}

func httpPostMock(name, path, reqBody, respBody string, at time.Time, lifetime string) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "mocks",
				models.MetadataLifetimeKey: lifetime,
			},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("POST"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://127.0.0.1:18093" + path,
				Header: map[string]string{
					"Host":           "127.0.0.1:18093",
					"Connection":     "close",
					"Content-Type":   "application/json",
					"Content-Length": strconv.Itoa(len(reqBody)),
				},
				Body:      reqBody,
				Timestamp: at,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header: map[string]string{
					"Content-Type":   "text/plain",
					"Content-Length": strconv.Itoa(len(respBody)),
					"Connection":     "close",
				},
				Body:      respBody,
				Timestamp: at.Add(time.Millisecond),
			},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
	}
}

func genericWirePayload(prefix, item string) string {
	var b strings.Builder
	b.WriteString(prefix)
	b.WriteString(" item=")
	b.WriteString(item)
	b.WriteByte(';')
	for i := 0; i < 64; i++ {
		fmt.Fprintf(&b, "field%02d=value%02d;", i, i)
	}
	return b.String()
}

func genericMock(name, reqPayload, respPayload string, at time.Time, lifetime string) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.GENERIC,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "mocks",
				models.MetadataLifetimeKey: lifetime,
			},
			GenericRequests: []models.Payload{
				{
					Origin: models.FromClient,
					Message: []models.OutputBinary{
						{Type: "binary", Data: base64.StdEncoding.EncodeToString([]byte(reqPayload))},
					},
				},
			},
			GenericResponses: []models.Payload{
				{
					Origin: models.FromServer,
					Message: []models.OutputBinary{
						{Type: models.String, Data: respPayload},
					},
				},
			},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
	}
}

func callHTTPPost(t *testing.T, p *diskServingProxy, path, body string) (int, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	acc := make(chan net.Conn, 1)
	go func() { c, _ := ln.Accept(); acc <- c }()
	app, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer func() { _ = app.Close() }()
	prox := <-acc
	defer func() { _ = prox.Close() }()
	ctx, cancel := context.WithTimeout(models.WithMockMismatchReporter(context.Background(), p.noteMiss), 5*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = httpparser.New(zap.NewNop()).MockOutgoing(ctx, prox, &models.ConditionalDstCfg{Port: 18093}, p.mm, models.OutgoingOptions{})
	}()
	defer func() {
		_ = app.Close()
		_ = prox.Close()
		<-done
	}()
	req := "POST " + path + " HTTP/1.1\r\nHost: 127.0.0.1:18093\r\nConnection: close\r\nContent-Type: application/json\r\nContent-Length: " +
		strconv.Itoa(len(body)) + "\r\n\r\n" + body
	_, err = io.WriteString(app, req)
	require.NoError(t, err)
	resp, err := nethttp.ReadResponse(bufio.NewReader(app), nil)
	require.NoError(t, err)
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, string(b)
}

func callGeneric(t *testing.T, p *diskServingProxy, payload string) (string, bool) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	acc := make(chan net.Conn, 1)
	go func() { c, _ := ln.Accept(); acc <- c }()
	app, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer func() { _ = app.Close() }()
	prox := <-acc
	defer func() { _ = prox.Close() }()
	ctx, cancel := context.WithTimeout(models.WithMockMismatchReporter(context.Background(), p.noteMiss), 5*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "1")
	ctx = context.WithValue(ctx, models.DestConnectionIDKey, "1")
	done := make(chan struct{})
	go func() {
		defer func() {
			_ = prox.Close()
			close(done)
		}()
		_ = genericparser.New(zap.NewNop()).MockOutgoing(ctx, prox, &models.ConditionalDstCfg{Port: 18094}, p.mm, models.OutgoingOptions{})
	}()
	defer func() {
		_ = app.Close()
		_ = prox.Close()
		<-done
	}()
	_, err = io.WriteString(app, payload)
	require.NoError(t, err)
	_ = app.(*net.TCPConn).CloseWrite()
	b, _ := io.ReadAll(app)
	return string(b), len(b) > 0
}

func TestMockReplayExactMatching_UnmappedSetAndSessionReuse(t *testing.T) {
	a, p := defaultMockReplayAgent(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour)

	m1 := httpPostMock("mock-1", "/order", `{"id":1}`, "ok-1", at, models.MetadataLifetimePerTest)
	mCfg := httpPostMock("mock-cfg", "/cfg", `{"k":1}`, "cfg-ok", at.Add(time.Second), models.MetadataLifetimeSession)
	// Binary-encoded wire payload with 64 distinct fields so a 1-byte mutation
	// has >0.95 unique-shingle Jaccard similarity (served by lax generic
	// matcher, refused only when ExactMatchingArmed is true).
	genExact := genericWirePayload("ITEM", "book")
	genMut := genericWirePayload("ITEM", "booK")
	mGen := genericMock("mock-gen-1", genExact, "GEN-OK-1", at.Add(2*time.Second), models.MetadataLifetimeSession)

	require.NoError(t, a.StoreMocks(ctx, []*models.Mock{m1}, []*models.Mock{mCfg, mGen}))
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:     models.BaseTime,
		BeforeTime:    time.Now(),
		ExactMatching: true,
	}))

	require.True(t, p.mm.ExactMatchingArmed(), "ExactMatching staging must arm ExactMatchingArmed() in default mode")
	require.False(t, p.mm.ExactServing(), "ExactMatching staging must keep ExactServing() false (no exact view)")
	require.True(t, integrations.ExactMatching(p.mm), "integrations.ExactMatching must report true")
	require.False(t, integrations.OutsideTestView(p.mm), "mock replay whole-pool mode must not report OutsideTestView=true")

	// End-to-end Generic parser check: directly exercises ExactMatchingArmed().
	got, ok := callGeneric(t, p, genMut)
	require.False(t, ok, "1-byte mutated generic payload must be refused when ExactMatchingArmed=true, got %q", got)
	got, ok = callGeneric(t, p, genExact)
	require.True(t, ok)
	require.Equal(t, "GEN-OK-1", got)

	// 1-byte diff in HTTP request body must be refused (502).
	code, _ := callHTTPPost(t, p, "/order", `{"id":2}`)
	require.Equal(t, 502, code, "1-byte changed request body must be refused")

	// Unchanged per-test request is served once.
	code, body := callHTTPPost(t, p, "/order", `{"id":1}`)
	require.Equal(t, 200, code)
	require.Equal(t, "ok-1", body)

	// Session-lifetime mock stays reusable across repeated exact calls, while refusing 1-byte diff.
	for i := range 2 {
		code, body = callHTTPPost(t, p, "/cfg", `{"k":1}`)
		require.Equal(t, 200, code, "session mock call %d", i+1)
		require.Equal(t, "cfg-ok", body)
	}
	code, _ = callHTTPPost(t, p, "/cfg", `{"k":9}`)
	require.Equal(t, 502, code, "session mock must still refuse 1-byte diff")
}

func TestMockReplayExactMatching_MappedScopeKeepsReusableTierAndBackground(t *testing.T) {
	a, p := defaultMockReplayAgent(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour)

	mA := httpPostMock("mock-a", "/item", `{"k":1}`, "from-a", at, models.MetadataLifetimePerTest)
	mB := httpPostMock("mock-b", "/item", `{"k":2}`, "from-b", at.Add(time.Second), models.MetadataLifetimePerTest)
	mShared := httpPostMock("mock-shared", "/shared", `{"s":1}`, "shared-ok", at.Add(2*time.Second), models.MetadataLifetimeSession)
	mBoot := pingMock("mock-boot", "/boot", "boot-ok", at.Add(-time.Second))
	mBoot.Spec.Metadata = map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest}

	require.NoError(t, a.StoreMocks(ctx, []*models.Mock{mA, mB, mBoot}, []*models.Mock{mShared}))
	require.NoError(t, a.SetScopeTable(ctx, map[string][]string{
		"TestA": {"mock-a"},
		"TestB": {"mock-b"},
	}))
	// Background startup mock stored under a package key (non-PoolKeyNone).
	require.NoError(t, a.SetScopeBackground(ctx, []string{"mock-boot"}))
	require.NoError(t, a.SetScopePool(ctx, map[string][]string{"pkg/app": {"mock-boot"}}))
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:     models.BaseTime,
		BeforeTime:    time.Now(),
		ExactMatching: true,
	}))
	require.True(t, p.mm.ExactMatchingArmed())
	require.False(t, p.mm.ExactServing())

	// Open TestA: narrowed to mock-a, reusable session tier stays visible, and
	// @startup background under package key stays reachable while 1-byte diffs fail.
	require.NoError(t, a.BeginScope(ctx, "TestA", 0))
	require.True(t, p.mm.ExactMatchingArmed())
	require.False(t, p.mm.ExactServing())
	require.True(t, integrations.S12Background(p.mm), "S12Background must stay active inside mapped test scope")

	code, _ := callHTTPPost(t, p, "/item", `{"k":2}`)
	require.Equal(t, 502, code, "TestA must not match TestB's mock-b")
	code, _ = callHTTPPost(t, p, "/item", `{"k":9}`)
	require.Equal(t, 502, code, "TestA must refuse 1-byte diff")
	code, body := callHTTPPost(t, p, "/item", `{"k":1}`)
	require.Equal(t, 200, code)
	require.Equal(t, "from-a", body)
	code, body = callHTTPPost(t, p, "/shared", `{"s":1}`)
	require.Equal(t, 200, code, "reusable session mock must stay visible inside mapped test")
	require.Equal(t, "shared-ok", body)
	code, body = p.callSettled(t, "/boot")
	require.Equal(t, 200, code, "package-keyed startup background mock must stay reachable")
	require.Equal(t, "boot-ok", body)
	require.NoError(t, a.EndScope(ctx, "TestA", 0))

	// EndScope restores the pool without TestA's already-consumed mock-a, while
	// keeping ExactMatchingArmed armed and allowing TestA to retry cleanly.
	require.True(t, p.mm.ExactMatchingArmed())
	require.False(t, p.mm.ExactServing())
	code, _ = callHTTPPost(t, p, "/item", `{"k":1}`)
	require.Equal(t, 502, code, "consumed mock-a must not answer between tests")

	require.NoError(t, a.BeginScope(ctx, "TestA", 0))
	code, body = callHTTPPost(t, p, "/item", `{"k":1}`)
	require.Equal(t, 200, code, "retried TestA must receive fresh mock-a")
	require.Equal(t, "from-a", body)
	require.NoError(t, a.EndScope(ctx, "TestA", 0))
}

// TestPreStagingBeforeFirstSetServesNothing verifies pre-staging isolation:
// before the first set is staged (fresh agent, after StoreMocks with both
// tiers including a DNS mock, and after StoreMocksStream), no mocks are served
// across any store door and ExactMatchingArmed is false. It also verifies that
// after a new replay session starts via MockOutgoing, ExactMatchingArmed stays
// armed across the reset gap (proven live with Generic: surviving set-1 session
// mock serves exact and refuses 1-byte mutation), set 2's stored-but-unstaged
// mock is not served, and staging set 2 without ExactMatching disarms it (so
// the 1-byte generic mutation serves leniently again).
func TestPreStagingBeforeFirstSetServesNothing(t *testing.T) {
	a, p := defaultMockReplayAgent(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour)

	assertServesNothing := func(phase string, checkStateless bool) {
		t.Helper()
		f, err := p.mm.GetFilteredMocks()
		require.NoError(t, err)
		require.Empty(t, f, "%s: GetFilteredMocks must be empty", phase)
		u, err := p.mm.GetUnFilteredMocks()
		require.NoError(t, err)
		require.Empty(t, u, "%s: GetUnFilteredMocks must be empty", phase)
		s, err := p.mm.GetSessionMocks()
		require.NoError(t, err)
		require.Empty(t, s, "%s: GetSessionMocks must be empty", phase)
		st, err := p.mm.GetStartupMocks()
		require.NoError(t, err)
		require.Empty(t, st, "%s: GetStartupMocks must be empty", phase)
		w, err := p.mm.GetPerTestMocksInWindow()
		require.NoError(t, err)
		require.Empty(t, w, "%s: GetPerTestMocksInWindow must be empty", phase)
		if checkStateless {
			sf, su, err := p.mm.GetStatelessMocksWithErr(models.DNS, "example.com.")
			require.NoError(t, err)
			require.Empty(t, sf, "%s: stateless filtered must be empty", phase)
			require.Empty(t, su, "%s: stateless unfiltered must be empty", phase)
		}
		code, _ := p.callSettled(t, "/first")
		require.Equal(t, 502, code, "%s: live call before set arrival must not be served", phase)
	}

	// 1. Fresh agent before any StoreMocks / UpdateMockParams arrives.
	require.False(t, p.mm.ExactMatchingArmed(), "fresh agent before first set has exact matching off")
	require.False(t, p.mm.ExactServing(), "fresh agent before first set has exact serving off")
	assertServesNothing("fresh agent before StoreMocks", true)

	// 2. After StoreMocks (filtered + unfiltered + DNS stateless), before UpdateMockParams stages the set.
	m1 := pingMock("mock-1", "/first", "first-ok", at)
	mUnf := pingMock("mock-unf", "/unf", "unf-ok", at)
	mDNS := &models.Mock{
		Version: models.GetVersion(),
		Name:    "mock-dns",
		Kind:    models.DNS,
		Spec: models.MockSpec{
			Metadata: map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimeSession},
			DNSReq:   &models.DNSReq{Name: "example.com.", Qtype: 1, Qclass: 1},
			DNSResp:  &models.DNSResp{Rcode: 0},
		},
	}
	require.NoError(t, a.StoreMocks(ctx, []*models.Mock{m1}, []*models.Mock{mUnf, mDNS}))
	require.False(t, p.mm.ExactMatchingArmed(), "StoreMocks alone must not arm exact matching before staging")
	assertServesNothing("after StoreMocks before staging", true)

	// 3. After StoreMocksStream, still before UpdateMockParams stages the set.
	mStream := ownMock("mock-stream", "/first", "stream-ok", at)
	storeOnDisk(t, a, mStream)
	require.False(t, p.mm.ExactMatchingArmed(), "StoreMocksStream alone must not arm exact matching before staging")
	assertServesNothing("after StoreMocksStream before staging", true)

	// 4. Stage set 1 with ExactMatching (HTTP + Generic session mock), verify
	//    it serves, then start a new replay session via MockOutgoing and store
	//    set 2 without staging it yet:
	//    - surviving set-1 session Generic mock STILL serves exact AND refuses 1-byte diff;
	//    - set 2's stored-but-unstaged mock is not served;
	//    - staging set 2 without ExactMatching disarms it (1-byte diff serves leniently).
	genExact := genericWirePayload("SESS", "book")
	genMut := genericWirePayload("SESS", "booK")
	mGenSess := genericMock("mock-gen-sess", genExact, "SESS-GEN-OK", at, models.MetadataLifetimeSession)
	require.NoError(t, a.StoreMocks(ctx, []*models.Mock{m1}, []*models.Mock{mGenSess}))
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:     models.BaseTime,
		BeforeTime:    time.Now(),
		ExactMatching: true,
	}))
	require.True(t, p.mm.ExactMatchingArmed())
	require.False(t, p.mm.ExactServing())
	code, body := p.callSettled(t, "/first")
	require.Equal(t, 200, code)
	require.Equal(t, "first-ok", body)

	require.NoError(t, a.MockOutgoing(ctx, models.OutgoingOptions{StartsTestSet: true, Mocking: true}))
	require.True(t, p.mm.ExactMatchingArmed(), "exact matching must stay armed across reset until replacement set stages")
	// Prove set-1 session mock actually survived reset AND remains exact:
	got, ok := callGeneric(t, p, genMut)
	require.False(t, ok, "surviving set-1 generic mock must refuse 1-byte diff during reset gap, got %q", got)
	got, ok = callGeneric(t, p, genExact)
	require.True(t, ok, "surviving set-1 generic mock must still serve exact payload during reset gap")
	require.Equal(t, "SESS-GEN-OK", got)

	m2 := pingMock("mock-2", "/second", "second-ok", at)
	mGen2 := genericMock("mock-gen-2", genExact, "SET2-GEN-OK", at, models.MetadataLifetimeSession)
	require.NoError(t, a.StoreMocks(ctx, []*models.Mock{m2}, []*models.Mock{mGen2}))
	code, _ = p.callSettled(t, "/second")
	require.Equal(t, 502, code, "set 2 mock stored before staging must not be served")

	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:  models.BaseTime,
		BeforeTime: time.Now(),
	}))
	require.False(t, p.mm.ExactMatchingArmed(), "staging a replacement set without ExactMatching must disarm it")
	code, body = p.callSettled(t, "/second")
	require.Equal(t, 200, code)
	require.Equal(t, "second-ok", body)
	// Confirm live disarm on Generic: 1-byte mutation now serves leniently.
	got, ok = callGeneric(t, p, genMut)
	require.True(t, ok, "disarmed set 2 must allow lenient generic match again")
	require.Equal(t, "SET2-GEN-OK", got)
}

type failingStageProxy struct {
	*diskServingProxy
	failWindow bool
}

func (f *failingStageProxy) SetMocksWithWindow(ctx context.Context, fil, unf []*models.Mock, s, e time.Time) error {
	if f.failWindow {
		return errors.New("injected staging failure")
	}
	return f.diskServingProxy.SetMocksWithWindow(ctx, fil, unf, s, e)
}

func TestMockReplayExactMatching_StageErrorRollsBack(t *testing.T) {
	base := &diskServingProxy{servingProxy: newServingProxy()}
	t.Cleanup(base.mm.Close)
	fp := &failingStageProxy{diskServingProxy: base, failWindow: true}
	cfg := &config.Config{}
	cfg.Agent.Mode = models.MODE_TEST
	cfg.Agent.MockMode = true
	cfg.Test.StrictMockWindow = true
	a := &Agent{logger: zap.NewNop(), Proxy: fp, config: cfg, Hooks: &countHooks{}}
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour)

	require.NoError(t, a.StoreMocks(ctx, []*models.Mock{pingMock("m1", "/x", "ok", at)}, nil))
	err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:     models.BaseTime,
		BeforeTime:    time.Now(),
		ExactMatching: true,
	})
	require.Error(t, err)
	require.False(t, base.mm.ExactMatchingArmed(), "failed staging must roll back ExactMatchingArmed to prev (false)")
	require.False(t, a.exactMatching.Load(), "failed staging must roll back Agent.exactMatching to prev (false)")
}

// nonScopeStagerProxy implements Proxy + WindowedProxy + ExactMatchingSetter
// without implementing ScopeStager, exercising Agent.stageScope's fallback to
// Agent.UpdateMockParams.
type nonScopeStagerProxy struct {
	coreAgent.Proxy
	base *diskServingProxy
}

func (p *nonScopeStagerProxy) SetMocks(ctx context.Context, fil, unf []*models.Mock) error {
	return p.base.SetMocks(ctx, fil, unf)
}
func (p *nonScopeStagerProxy) SetMocksWithWindow(ctx context.Context, fil, unf []*models.Mock, s, e time.Time) error {
	return p.base.SetMocksWithWindow(ctx, fil, unf, s, e)
}
func (p *nonScopeStagerProxy) SetExactMatching(on bool) bool {
	return p.base.SetExactMatching(on)
}
func (p *nonScopeStagerProxy) ResetStatefulCursors()      { p.base.ResetStatefulCursors() }
func (p *nonScopeStagerProxy) SetMappedUniverse([]string) {}

func TestMockReplayExactMatching_NonScopeStagerFallbackPreservesExactMatching(t *testing.T) {
	base := &diskServingProxy{servingProxy: newServingProxy()}
	t.Cleanup(base.mm.Close)
	nsp := &nonScopeStagerProxy{base: base}
	// Compile-time check that nonScopeStagerProxy does NOT implement ScopeStager.
	_, isScopeStager := any(nsp).(coreAgent.ScopeStager)
	require.False(t, isScopeStager)

	cfg := &config.Config{}
	cfg.Agent.Mode = models.MODE_TEST
	cfg.Agent.MockMode = true
	cfg.Test.StrictMockWindow = true
	a := &Agent{logger: zap.NewNop(), Proxy: nsp, config: cfg, Hooks: &countHooks{}}
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour)

	m1 := pingMock("mock-1", "/a", "a-ok", at)
	require.NoError(t, a.StoreMocks(ctx, []*models.Mock{m1}, nil))
	require.NoError(t, a.SetScopeTable(ctx, map[string][]string{
		"TestEmpty": {},
		"TestOne":   {"mock-1"},
	}))
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:     models.BaseTime,
		BeforeTime:    time.Now(),
		ExactMatching: true,
	}))
	require.True(t, base.mm.ExactMatchingArmed())

	// BeginScope on a zero-mock test and EndScope both fall back to
	// UpdateMockParams with BaseTime + empty MockMapping (StagesSet == true):
	// ExactMatchingArmed MUST remain true across both transitions.
	require.NoError(t, a.BeginScope(ctx, "TestEmpty", 0))
	require.True(t, base.mm.ExactMatchingArmed(), "BeginScope (empty mapping) fallback must preserve ExactMatchingArmed")
	require.NoError(t, a.EndScope(ctx, "TestEmpty", 0))
	require.True(t, base.mm.ExactMatchingArmed(), "EndScope fallback must preserve ExactMatchingArmed")
}

// blockingStageProxy pauses inside SetMocksWithWindow so a test can verify
// concurrent ARM and DISARM calls in Agent.stageMocks are strictly serialized
// with proxy pool publication.
type blockingStageProxy struct {
	*diskServingProxy
	enter    chan struct{}
	release  chan struct{}
	failOnce bool
}

func (p *blockingStageProxy) SetMocksWithWindow(ctx context.Context, fil, unf []*models.Mock, s, e time.Time) error {
	if p.enter != nil {
		select {
		case p.enter <- struct{}{}:
			<-p.release
		default:
		}
	}
	if p.failOnce {
		p.failOnce = false
		return errors.New("injected concurrent staging error")
	}
	return p.diskServingProxy.SetMocksWithWindow(ctx, fil, unf, s, e)
}

func TestMockReplayExactMatching_ConcurrentArmDisarmSerialized(t *testing.T) {
	base := &diskServingProxy{servingProxy: newServingProxy()}
	t.Cleanup(base.mm.Close)
	bp := &blockingStageProxy{
		diskServingProxy: base,
		enter:            make(chan struct{}, 1),
		release:          make(chan struct{}),
		failOnce:         true,
	}
	cfg := &config.Config{}
	cfg.Agent.Mode = models.MODE_TEST
	cfg.Agent.MockMode = true
	cfg.Test.StrictMockWindow = true
	a := &Agent{logger: zap.NewNop(), Proxy: bp, config: cfg, Hooks: &countHooks{}}
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour)
	require.NoError(t, a.StoreMocks(ctx, []*models.Mock{pingMock("m1", "/x", "ok", at)}, nil))

	// G1 attempts ARM and pauses inside SetMocksWithWindow (will fail).
	err1Ch := make(chan error, 1)
	go func() {
		err1Ch <- a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:     models.BaseTime,
			BeforeTime:    time.Now(),
			ExactMatching: true,
		})
	}()
	<-bp.enter

	// G2 attempts ARM while G1 holds exactMatchingMu; G2 must wait until G1
	// finishes and rolls back, then arm cleanly and succeed.
	err2Ch := make(chan error, 1)
	go func() {
		err2Ch <- a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:     models.BaseTime,
			BeforeTime:    time.Now(),
			ExactMatching: true,
		})
	}()
	close(bp.release)

	require.Error(t, <-err1Ch, "G1 must return injected staging failure")
	require.NoError(t, <-err2Ch, "G2 must succeed after G1 rolls back")
	require.True(t, base.mm.ExactMatchingArmed(), "serialized G2 must leave ExactMatchingArmed true")
	require.True(t, a.exactMatching.Load(), "serialized G2 must leave Agent.exactMatching true")
}

// TestMockReplayAndOldRecordingGenericParityWith31323 proves INBOX 22:43 #2:
//  1. keploy test (MockMode=false) on an old recording with no RecordedWindows
//     before Test 1 still answers session startup calls with changed fields
//     just as v3.13.23 (ExactMatching=false) does.
//  2. keploy mock replay (MockMode=true, ExactMatching=true) still answers
//     ordinary app binary calls with a new nonce or client id across NATS
//     (CONNECT, SUB _INBOX, PUB), AMQP after start-ok (queue.declare,
//     basic.consume with short or UUID consumer_tag), and Oracle (TNS Connect,
//     TNS Auth) everywhere v3.13.23 answers, while refusing an unrelated
//     1-byte business-word mutation ("book" -> "booK").
func TestMockReplayAndOldRecordingGenericParityWith31323(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	mkAMQPQueueDeclare := func(qname string) string {
		var pay []byte
		pay = append(pay, 0x00, 0x32, 0x00, 0x0a, 0x00, 0x00, byte(len(qname)))
		pay = append(pay, qname...)
		pay = append(pay, 0x02, 0x00, 0x00, 0x00, 0x00)
		frame := make([]byte, 7+len(pay)+1)
		frame[0] = 1
		binary.BigEndian.PutUint16(frame[1:3], 1)
		binary.BigEndian.PutUint32(frame[3:7], uint32(len(pay)))
		copy(frame[7:], pay)
		frame[len(frame)-1] = 0xCE
		return string(frame)
	}
	mkAMQPBasicConsume := func(ctag string) string {
		var pay []byte
		pay = append(pay, 0x00, 0x3c, 0x00, 0x14, 0x00, 0x00)
		q := "orders.q"
		pay = append(pay, byte(len(q)))
		pay = append(pay, q...)
		pay = append(pay, byte(len(ctag)))
		pay = append(pay, ctag...)
		pay = append(pay, 0x00, 0x00, 0x00, 0x00, 0x00)
		frame := make([]byte, 7+len(pay)+1)
		frame[0] = 1
		binary.BigEndian.PutUint16(frame[1:3], 1)
		binary.BigEndian.PutUint32(frame[3:7], uint32(len(pay)))
		copy(frame[7:], pay)
		frame[len(frame)-1] = 0xCE
		return string(frame)
	}
	mkOracleTNSConnect := func(host, pid string) string {
		desc := fmt.Sprintf("(DESCRIPTION=(ADDRESS=(PROTOCOL=TCP)(HOST=db.internal)(PORT=1521))(CONNECT_DATA=(SERVICE_NAME=orcl)(CID=(PROGRAM=orders-app)(HOST=%s)(USER=app)(PID=%s))))", host, pid)
		hdr := make([]byte, 58)
		binary.BigEndian.PutUint16(hdr[0:2], uint16(len(hdr)+len(desc)))
		hdr[4] = 0x01
		binary.BigEndian.PutUint16(hdr[8:10], 314)
		binary.BigEndian.PutUint16(hdr[24:26], uint16(len(desc)))
		binary.BigEndian.PutUint16(hdr[26:28], uint16(len(hdr)))
		return string(append(hdr, []byte(desc)...))
	}
	mkOracleTNSDataAuth := func(sessKey, terminal string) string {
		body := fmt.Sprintf("\x03\x76\x01AUTH_TERMINAL=%s\x00AUTH_SESSKEY=%s\x00AUTH_PROGRAM_NM=orders-app", terminal, sessKey)
		hdr := make([]byte, 10)
		binary.BigEndian.PutUint16(hdr[0:2], uint16(len(hdr)+len(body)))
		hdr[4] = 0x06
		return string(append(hdr, []byte(body)...))
	}

	runCase := func(t *testing.T, mockMode, exact bool, rec, live string) bool {
		t.Helper()
		p := &diskServingProxy{servingProxy: newServingProxy()}
		t.Cleanup(p.mm.Close)
		cfg := &config.Config{}
		cfg.Agent.Mode = models.MODE_TEST
		cfg.Agent.MockMode = mockMode
		cfg.Test.StrictMockWindow = true
		a := &Agent{logger: zap.NewNop(), Proxy: p, config: cfg, Hooks: &countHooks{}}
		m := genericMock("m1", rec, "OK", at, models.MetadataLifetimeSession)
		require.NoError(t, a.StoreMocks(ctx, nil, []*models.Mock{m}))
		require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:     models.BaseTime,
			BeforeTime:    at.Add(time.Hour),
			ExactMatching: exact,
		}))
		got, ok := callGeneric(t, p, live)
		if ok {
			require.Equal(t, "OK", got)
		}
		return ok
	}

	// Row 1: keploy test (MockMode=false) on an old recording with no recorded
	// test windows before Test 1 must match v3.13.23 (ExactMatching=false) on
	// unclear startup payloads, whereas keploy mock replay (MockMode=true)
	// refuses the same 1-byte mutation.
	t.Run("old_keploy_test_recording_without_windows", func(t *testing.T) {
		rec := genericWirePayload("BOOT", "book")
		live := genericWirePayload("BOOT", "booK")
		laxOK := runCase(t, false, false, rec, live)
		strictOK := runCase(t, false, true, rec, live)
		require.True(t, laxOK, "v3.13.23 baseline must answer old-recording startup call")
		require.True(t, strictOK, "keploy test (MockMode=false) on old recording without windows must still answer")
	})

	// Row 2: keploy mock replay (MockMode=true, ExactMatching=true) ordinary
	// NATS, AMQP after start-ok, and Oracle binary calls with new nonce or
	// client id must answer everywhere v3.13.23 answers.
	protoCases := []struct {
		name string
		rec  string
		live string
	}{
		{"nats_connect_nonce_clientid",
			"CONNECT {\"verbose\":false,\"pedantic\":false,\"lang\":\"go\",\"version\":\"1.31.0\",\"name\":\"orders-pod-a\",\"nonce\":\"a1b2c3d4e5f60718293a4b5c6d7e8f90\"}\r\n",
			"CONNECT {\"verbose\":false,\"pedantic\":false,\"lang\":\"go\",\"version\":\"1.31.0\",\"name\":\"orders-pod-b\",\"nonce\":\"9f8e7d6c5b4a39281706f5e4d3c2b1a0\"}\r\n",
		},
		{"nats_pub_client_uuid_nonce",
			"PUB orders.service.bootstrap.v1 150\r\n{\"service\":\"orders\",\"env\":\"prod\",\"region\":\"us-east-1\",\"client_id\":\"7c9e6679-7425-40de-944b-e07fc1f90ae7\",\"nonce\":\"4f9c2a7e1d8b6035a4e9f2c17b8d306a\"}\r\n",
			"PUB orders.service.bootstrap.v1 150\r\n{\"service\":\"orders\",\"env\":\"prod\",\"region\":\"us-east-1\",\"client_id\":\"3f2504e0-4f89-41d3-9a0c-0305e82c3301\",\"nonce\":\"8c3e71b50a4f9d26e1c8b3a75d094f2e\"}\r\n",
		},
		{"amqp_queue_declare_random_name",
			mkAMQPQueueDeclare("amq.gen-a1b2c3d4e5f60718"),
			mkAMQPQueueDeclare("amq.gen-9f8e7d6c5b4a3928"),
		},
		{"amqp_basic_consume_new_ctag_short",
			mkAMQPBasicConsume("ctag-pod-a"),
			mkAMQPBasicConsume("ctag-pod-b"),
		},
		{"amqp_basic_consume_new_ctag_uuid",
			mkAMQPBasicConsume("ctag-11111111-2222-4333-8444-555555555555"),
			mkAMQPBasicConsume("ctag-99999999-8888-4777-8666-555555555555"),
		},
		{"oracle_tns_connect_new_host_pid",
			mkOracleTNSConnect("dev-laptop-1", "10421"),
			mkOracleTNSConnect("ci-runner-9", "88312"),
		},
		{"oracle_tns_auth_new_sesskey_terminal",
			mkOracleTNSDataAuth("0123456789ABCDEF0123456789ABCDEF", "term-a"),
			mkOracleTNSDataAuth("FEDCBA9876543210FEDCBA9876543210", "term-b"),
		},
	}
	for _, tc := range protoCases {
		t.Run("mock_replay_"+tc.name, func(t *testing.T) {
			laxOK := runCase(t, true, false, tc.rec, tc.live)
			strictOK := runCase(t, true, true, tc.rec, tc.live)
			t.Logf("%s: 3.13.23_lax=%v strict_mock_replay=%v", tc.name, laxOK, strictOK)
			require.True(t, strictOK, "mock replay must answer %s with new nonce/client-id (3.13.23_lax=%v)", tc.name, laxOK)
		})
	}

	// Negative control: unrelated 1-byte business-word mutation in mock replay
	// stays strictly refused while v3.13.23 lax serves it.
	t.Run("mock_replay_1byte_business_word_refused", func(t *testing.T) {
		rec := genericWirePayload("ITEM", "book")
		live := genericWirePayload("ITEM", "booK")
		require.True(t, runCase(t, true, false, rec, live), "v3.13.23 lax negative control serves 1-byte mutation")
		require.False(t, runCase(t, true, true, rec, live), "strict mock replay must refuse 1-byte business-word mutation")
	})
}
