package http_test

import (
	"bufio"
	"context"
	"net"
	nethttp "net/http"
	"net/netip"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/containerkey"
	"go.keploy.io/server/v3/pkg/agent/proxy"
	httpInt "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type testContainerIndex map[string]containerkey.Container

func (r testContainerIndex) Lookup(dst netip.AddrPort) (containerkey.Container, bool, error) {
	c, ok := r[dst.String()]
	return c, ok, nil
}
func (testContainerIndex) Fingerprint(context.Context, string) (string, bool) { return "", false }
func (testContainerIndex) Pending(netip.AddrPort) ([]string, bool)            { return nil, true }
func (testContainerIndex) AwaitReadsOf(context.Context, []string)             {}
func (testContainerIndex) Bind(context.Context)                               {}
func (testContainerIndex) Watch(context.Context, *zap.Logger)                 {}
func (testContainerIndex) Endpoint() string                                   { return "unix:///fake.sock" }

func runMockOutgoingOnceCtx(t *testing.T, baseCtx context.Context, logger *zap.Logger, mm *proxy.MockManager, opts models.OutgoingOptions, rawReq string) int {
	t.Helper()
	h := httpInt.New(logger)
	cClient, cServer := net.Pipe()
	ctx, cancel := context.WithTimeout(baseCtx, 3*time.Second)
	defer cancel()
	dst := &models.ConditionalDstCfg{Addr: "127.0.0.1:8080", Port: 8080}
	done := make(chan error, 1)
	go func() {
		defer func() { _ = cServer.Close() }()
		done <- h.MockOutgoing(ctx, cServer, dst, mm, opts)
	}()
	_ = cClient.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := cClient.Write([]byte(rawReq)); err != nil {
		t.Fatalf("write request: %v", err)
	}
	resp, err := nethttp.ReadResponse(bufio.NewReader(cClient), nil)
	if err != nil {
		_ = cClient.Close()
		<-done
		t.Fatalf("read response: %v", err)
	}
	code := resp.StatusCode
	_ = resp.Body.Close()
	_ = cClient.Close()
	<-done
	return code
}

func legacyHostlessMock(name string, protoMajor, protoMinor int, host string) *models.Mock {
	hdr := map[string]string{
		"Accept":       "application/json",
		"Content-Type": "application/json",
		"User-Agent":   "axios/1.7.2",
	}
	if host != "" {
		hdr["Host"] = host
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{"name": "Http", "operation": "POST", "type": "HTTP_CLIENT"},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("POST"),
				ProtoMajor: protoMajor,
				ProtoMinor: protoMinor,
				URL:        "/v1/graphql",
				Header:     hdr,
				Body:       `{"query":"{ users { id } }"}`,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       `{"data":{"users":[]}}`,
			},
		},
		TestModeInfo: models.TestModeInfo{ID: 1, IsFiltered: true, Lifetime: models.LifetimePerTest},
	}
}

func runMockOutgoingOnce(t *testing.T, logger *zap.Logger, mm *proxy.MockManager, opts models.OutgoingOptions, rawReq string) int {
	t.Helper()
	return runMockOutgoingOnceCtx(t, context.Background(), logger, mm, opts, rawReq)
}

func TestLegacyHostlessHTTP11MigrationAndStrictNotice(t *testing.T) {
	body := `{"query":"{ users { id } }"}`
	rawLive := "POST /v1/graphql HTTP/1.1\r\nHost: hasura.local:8080\r\nAccept: application/json\r\nContent-Type: application/json\r\nUser-Agent: axios/1.7.2\r\nContent-Length: 28\r\n\r\n" + body
	rawOtherHost := "POST /v1/graphql HTTP/1.1\r\nHost: other.local:8080\r\nAccept: application/json\r\nContent-Type: application/json\r\nUser-Agent: axios/1.7.2\r\nContent-Length: 28\r\n\r\n" + body

	t.Run("strict replay resolves pre-2025 hostless HTTP/1.1 mock on load without needing a prior learn pass", func(t *testing.T) {
		logger := zap.NewNop()
		m := legacyHostlessMock("mock-0", 1, 1, "")
		mm := proxy.NewMockManager(proxy.NewTreeDb(func(a, b interface{}) int { return 0 }), proxy.NewTreeDb(func(a, b interface{}) int { return 0 }), logger)
		mm.SetFilteredMocks([]*models.Mock{m})

		code := runMockOutgoingOnce(t, logger, mm, models.OutgoingOptions{}, rawLive)
		if code != 200 {
			t.Fatalf("strict replay of legacy hostless HTTP/1.1 mock status = %d; want 200", code)
		}

		// Host-bearing mock must remain 100% strict: a mock for api.example.com
		// must NEVER answer a request to hasura.local:8080.
		mHost := legacyHostlessMock("mock-host-strict", 1, 1, "api.example.com")
		mmHost := proxy.NewMockManager(proxy.NewTreeDb(func(a, b interface{}) int { return 0 }), proxy.NewTreeDb(func(a, b interface{}) int { return 0 }), logger)
		mmHost.SetFilteredMocks([]*models.Mock{mHost})
		if got := runMockOutgoingOnce(t, logger, mmHost, models.OutgoingOptions{}, rawLive); got != 502 {
			t.Fatalf("strict replay across mismatched recorded hosts = %d; want 502", got)
		}
	})

	t.Run("learn migration backfills Host via MockState and MergeLearned, then strict replay passes and rejects other hosts", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		logger := zap.New(core)
		diskMock := legacyHostlessMock("mock-0", 1, 1, "")
		runMock := legacyHostlessMock("mock-0", 1, 1, "")
		mm := proxy.NewMockManager(proxy.NewTreeDb(func(a, b interface{}) int { return 0 }), proxy.NewTreeDb(func(a, b interface{}) int { return 0 }), logger)
		mm.SetFilteredMocks([]*models.Mock{runMock})

		code := runMockOutgoingOnce(t, logger, mm, models.OutgoingOptions{Learn: true, LearnPool: true}, rawLive)
		if code != 200 {
			t.Fatalf("learn migration pass status = %d; want 200", code)
		}
		foundMigLog := false
		for _, entry := range logs.All() {
			if strings.Contains(entry.Message, "migrating legacy pre-Host HTTP/1.1 mock") {
				foundMigLog = true
				break
			}
		}
		if !foundMigLog {
			t.Fatalf("expected clear INFO migration notice, got logs: %+v", logs.All())
		}

		consumed := mm.GetConsumedMocks()
		var learnedState models.MockState
		for _, st := range consumed {
			if st.Name == "mock-0" && st.LearnedHost != "" {
				learnedState = st
				break
			}
		}
		if learnedState.LearnedHost != "hasura.local:8080" {
			t.Fatalf("consumed MockState.LearnedHost = %q; want %q", learnedState.LearnedHost, "hasura.local:8080")
		}

		// FoldLearned + MergeLearned persist Host onto the on-disk mock.
		withLearning, _ := learn.FoldLearned(map[string]models.MockState{"mock-0": learnedState})
		if _, ok := withLearning["mock-0"]; !ok {
			t.Fatalf("FoldLearned did not include mock carrying LearnedHost")
		}
		added := learn.MergeLearned(diskMock, learnedState, nil)
		if len(added) == 0 || diskMock.Spec.HTTPReq.Header["Host"] != "hasura.local:8080" {
			t.Fatalf("MergeLearned added=%v Host=%q; want hasura.local:8080", added, diskMock.Spec.HTTPReq.Header["Host"])
		}

		// Subsequent strict replay (!Learn) passes for the migrated host...
		mmStrict := proxy.NewMockManager(proxy.NewTreeDb(func(a, b interface{}) int { return 0 }), proxy.NewTreeDb(func(a, b interface{}) int { return 0 }), zap.NewNop())
		migratedCopy := *diskMock
		mmStrict.SetFilteredMocks([]*models.Mock{&migratedCopy})
		if got := runMockOutgoingOnce(t, zap.NewNop(), mmStrict, models.OutgoingOptions{}, rawLive); got != 200 {
			t.Fatalf("strict replay after migration for matching host = %d; want 200", got)
		}

		// ...and still rejects a different host (fail-closed preserved).
		mmOther := proxy.NewMockManager(proxy.NewTreeDb(func(a, b interface{}) int { return 0 }), proxy.NewTreeDb(func(a, b interface{}) int { return 0 }), zap.NewNop())
		migratedCopy2 := *diskMock
		mmOther.SetFilteredMocks([]*models.Mock{&migratedCopy2})
		if got := runMockOutgoingOnce(t, zap.NewNop(), mmOther, models.OutgoingOptions{}, rawOtherHost); got != 502 {
			t.Fatalf("strict replay after migration for foreign host = %d; want 502", got)
		}
	})

	t.Run("negative: HTTP/1.0 hostless mock and modern HTTP/1.1 mock with different Host are not migrated", func(t *testing.T) {
		m10 := legacyHostlessMock("mock-10", 1, 0, "")
		mm10 := proxy.NewMockManager(proxy.NewTreeDb(func(a, b interface{}) int { return 0 }), proxy.NewTreeDb(func(a, b interface{}) int { return 0 }), zap.NewNop())
		mm10.SetFilteredMocks([]*models.Mock{m10})
		if got := runMockOutgoingOnce(t, zap.NewNop(), mm10, models.OutgoingOptions{Learn: true, LearnPool: true}, rawLive); got != 502 {
			t.Fatalf("HTTP/1.0 hostless mock must not migrate onto HTTP/1.1 live host; got %d want 502", got)
		}

		mWithHost := legacyHostlessMock("mock-host", 1, 1, "api.example.com")
		mm := proxy.NewMockManager(proxy.NewTreeDb(func(a, b interface{}) int { return 0 }), proxy.NewTreeDb(func(a, b interface{}) int { return 0 }), zap.NewNop())
		mm.SetFilteredMocks([]*models.Mock{mWithHost})
		if got := runMockOutgoingOnce(t, zap.NewNop(), mm, models.OutgoingOptions{Learn: true, LearnPool: true}, rawLive); got != 502 {
			t.Fatalf("learn pass across mismatched recorded hosts = %d; want 502", got)
		}
	})

	t.Run("exact-view MockManager fast path still backfills LearnedHost when only Host differs", func(t *testing.T) {
		logger := zap.NewNop()
		diskMock := legacyHostlessMock("mock-exact-0", 1, 1, "")
		runMock := legacyHostlessMock("mock-exact-0", 1, 1, "")
		mm := proxy.NewMockManager(proxy.NewTreeDb(func(a, b interface{}) int { return 0 }), proxy.NewTreeDb(func(a, b interface{}) int { return 0 }), logger)
		mm.SetFilteredMocks([]*models.Mock{runMock})
		mm.ServeExactTest("t1", []*models.Mock{runMock})

		if code := runMockOutgoingOnce(t, logger, mm, models.OutgoingOptions{Learn: true, LearnPool: true}, rawLive); code != 200 {
			t.Fatalf("exact-view learn migration status = %d; want 200", code)
		}
		var learnedHost string
		for _, st := range mm.GetConsumedMocks() {
			if st.Name == "mock-exact-0" {
				learnedHost = st.LearnedHost
			}
		}
		if learnedHost != "hasura.local:8080" {
			t.Fatalf("exact-view fast path skipped Host backfill: LearnedHost = %q; want %q", learnedHost, "hasura.local:8080")
		}
		learn.MergeLearned(diskMock, models.MockState{Name: "mock-exact-0", LearnedHost: learnedHost}, nil)
		mmStrict := proxy.NewMockManager(proxy.NewTreeDb(func(a, b interface{}) int { return 0 }), proxy.NewTreeDb(func(a, b interface{}) int { return 0 }), logger)
		migrated := *diskMock
		mmStrict.SetFilteredMocks([]*models.Mock{&migrated})
		mmStrict.ServeExactTest("t1", []*models.Mock{&migrated})
		if got := runMockOutgoingOnce(t, logger, mmStrict, models.OutgoingOptions{}, rawLive); got != 200 {
			t.Fatalf("exact-view strict replay after migration = %d; want 200", got)
		}
	})

	t.Run("strict learnedMatchOf resolves hostless HTTP/1.1 mock with learned noise without prior learn pass", func(t *testing.T) {
		logger := zap.NewNop()
		m := legacyHostlessMock("mock-noise-0", 1, 1, "")
		m.Spec.ReqBodyNoise = map[string][]string{"header.user-agent": nil}
		mm := proxy.NewMockManager(proxy.NewTreeDb(func(a, b interface{}) int { return 0 }), proxy.NewTreeDb(func(a, b interface{}) int { return 0 }), logger)
		mm.SetFilteredMocks([]*models.Mock{m})
		mm.ServeExactTest("t1", []*models.Mock{m})

		// Strict replay (!Learn) enters learnedMatchOf -> learnedGroup/scopeOfEntries;
		// legacy host-less HTTP/1.1 mocks resolve cleanly on load.
		if got := runMockOutgoingOnce(t, logger, mm, models.OutgoingOptions{}, rawLive); got != 200 {
			t.Fatalf("strict replay via learnedMatchOf on hostless HTTP/1.1 mock: got %d; want 200", got)
		}
	})

	t.Run("keyed container live call pairs during learn migration and backfills Host", func(t *testing.T) {
		logger := zap.NewNop()
		idx := testContainerIndex{
			"172.18.0.5:9200": {ID: "es-1", Image: "elasticsearch:8.11", Port: 9200, Fingerprint: "abcdef123456"},
		}
		keyer := containerkey.NewKeyer(idx)
		keyer.Name(logger, "conn-es", "172.18.0.5:9200")
		keyedCtx := containerkey.WithConn(context.Background(), keyer, "conn-es")

		rawContainerLive := "POST /v1/graphql HTTP/1.1\r\nHost: elasticsearch:9200\r\nAccept: application/json\r\nContent-Type: application/json\r\nUser-Agent: axios/1.7.2\r\nContent-Length: 28\r\n\r\n" + body
		rawContainerOther := "POST /v1/graphql HTTP/1.1\r\nHost: other-svc:9200\r\nAccept: application/json\r\nContent-Type: application/json\r\nUser-Agent: axios/1.7.2\r\nContent-Length: 28\r\n\r\n" + body

		diskMock := legacyHostlessMock("mock-es-0", 1, 1, "")
		runMock := legacyHostlessMock("mock-es-0", 1, 1, "")
		mm := proxy.NewMockManager(proxy.NewTreeDb(func(a, b interface{}) int { return 0 }), proxy.NewTreeDb(func(a, b interface{}) int { return 0 }), logger)
		mm.SetFilteredMocks([]*models.Mock{runMock})
		mm.ServeExactTest("t1", []*models.Mock{runMock})

		if got := runMockOutgoingOnceCtx(t, keyedCtx, logger, mm, models.OutgoingOptions{Learn: true, LearnPool: true}, rawContainerLive); got != 200 {
			t.Fatalf("keyed container learn migration status = %d; want 200", got)
		}
		var learnedHost string
		for _, st := range mm.GetConsumedMocks() {
			if st.Name == "mock-es-0" {
				learnedHost = st.LearnedHost
			}
		}
		if learnedHost != "elasticsearch:9200" {
			t.Fatalf("keyed container LearnedHost = %q; want %q", learnedHost, "elasticsearch:9200")
		}
		learn.MergeLearned(diskMock, models.MockState{Name: "mock-es-0", LearnedHost: learnedHost}, nil)

		mmStrict := proxy.NewMockManager(proxy.NewTreeDb(func(a, b interface{}) int { return 0 }), proxy.NewTreeDb(func(a, b interface{}) int { return 0 }), logger)
		migrated := *diskMock
		mmStrict.SetFilteredMocks([]*models.Mock{&migrated})
		mmStrict.ServeExactTest("t1", []*models.Mock{&migrated})
		if got := runMockOutgoingOnceCtx(t, keyedCtx, logger, mmStrict, models.OutgoingOptions{}, rawContainerLive); got != 200 {
			t.Fatalf("keyed container strict replay after migration = %d; want 200", got)
		}

		mmOther := proxy.NewMockManager(proxy.NewTreeDb(func(a, b interface{}) int { return 0 }), proxy.NewTreeDb(func(a, b interface{}) int { return 0 }), logger)
		migrated2 := *diskMock
		mmOther.SetFilteredMocks([]*models.Mock{&migrated2})
		mmOther.ServeExactTest("t1", []*models.Mock{&migrated2})
		if got := runMockOutgoingOnceCtx(t, keyedCtx, logger, mmOther, models.OutgoingOptions{}, rawContainerOther); got != 502 {
			t.Fatalf("keyed container strict replay for foreign host = %d; want 502", got)
		}
	})
}
