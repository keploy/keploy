package integrations

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

type loginWallScaleStore struct {
	MockMemDb
	mu           sync.Mutex
	gen          uint64
	httpMocks    []*models.Mock
	otherMocks   []*models.Mock
	kindScans    atomic.Int64
	allScans     atomic.Int64
	httpDecodes  atomic.Int64
	otherDecodes atomic.Int64
	onFirstScan  chan struct{}
	releaseScan  chan struct{}
	firstOnce    sync.Once
	keepSlots    map[any]any
	restageHooks map[any]func()
}

func (s *loginWallScaleStore) RecordedSetGen() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gen
}

func (s *loginWallScaleStore) Keep(slot any, init func() any) (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.keepSlots == nil {
		s.keepSlots = make(map[any]any)
	}
	if v, ok := s.keepSlots[slot]; ok {
		return v, true
	}
	v := init()
	s.keepSlots[slot] = v
	return v, true
}

func (s *loginWallScaleStore) WhenRestaged(slot any, fn func()) {
	s.mu.Lock()
	if s.restageHooks == nil {
		s.restageHooks = make(map[any]func())
	}
	s.restageHooks[slot] = fn
	s.mu.Unlock()
}

func (s *loginWallScaleStore) fireRestage() {
	s.mu.Lock()
	hooks := make([]func(), 0, len(s.restageHooks))
	for _, fn := range s.restageHooks {
		hooks = append(hooks, fn)
	}
	s.mu.Unlock()
	for _, fn := range hooks {
		fn()
	}
}

func (s *loginWallScaleStore) RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	s.kindScans.Add(1)
	if s.onFirstScan != nil && s.releaseScan != nil {
		s.firstOnce.Do(func() {
			close(s.onFirstScan)
			<-s.releaseScan
		})
	}
	if kind != models.HTTP {
		return true, nil
	}
	for _, m := range s.httpMocks {
		mc := m
		if !visit(mc.Name, func() (*models.Mock, error) {
			s.httpDecodes.Add(1)
			return mc, nil
		}) {
			break
		}
	}
	return true, nil
}

func (s *loginWallScaleStore) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	s.allScans.Add(1)
	for _, m := range s.otherMocks {
		mc := m
		if !visit(mc.Name, func() (*models.Mock, error) {
			s.otherDecodes.Add(1)
			return mc, nil
		}) {
			return true, nil
		}
	}
	for _, m := range s.httpMocks {
		mc := m
		if !visit(mc.Name, func() (*models.Mock, error) {
			s.httpDecodes.Add(1)
			return mc, nil
		}) {
			return true, nil
		}
	}
	return true, nil
}

func TestLoginWallIndexFor_SingleFlightAndKindScopedScan(t *testing.T) {
	const (
		nHTTP     = 20
		nOther    = 100
		nParallel = 32
	)
	httpMocks := make([]*models.Mock, 0, nHTTP)
	for i := 0; i < nHTTP; i++ {
		httpMocks = append(httpMocks, &models.Mock{
			Name: "http-mock-" + string(rune('a'+i%26)),
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("GET"),
					URL:    "http://api.example.com/profile",
					Header: map[string]string{
						"Host":          "api.example.com",
						"Authorization": "Bearer tok-alice",
					},
				},
			},
		})
	}
	otherMocks := make([]*models.Mock, 0, nOther)
	for i := 0; i < nOther; i++ {
		otherMocks = append(otherMocks, &models.Mock{
			Name: "pg-mock",
			Kind: models.PostgresV2,
		})
	}

	st := &loginWallScaleStore{
		gen:         1,
		httpMocks:   httpMocks,
		otherMocks:  otherMocks,
		onFirstScan: make(chan struct{}),
		releaseScan: make(chan struct{}),
	}

	results := make([]*models.LoginWallIndex, nParallel)
	var wg sync.WaitGroup
	wg.Add(nParallel)
	for i := 0; i < nParallel; i++ {
		i := i
		go func() {
			defer wg.Done()
			results[i] = LoginWallIndexFor(st, models.HTTP)
		}()
	}

	select {
	case <-st.onFirstScan:
	case <-time.After(3 * time.Second):
		t.Fatal("first builder never started")
	}
	// Give sibling goroutines time to enter the singleflight wait.
	time.Sleep(25 * time.Millisecond)
	close(st.releaseScan)
	wg.Wait()

	if got := st.kindScans.Load(); got != 1 {
		t.Fatalf("RangeRecordedSet(HTTP) scans = %d across %d parallel callers, want 1", got, nParallel)
	}
	if got := st.allScans.Load(); got != 0 {
		t.Fatalf("RangeAllRecordedSet scans = %d, want 0 (RangeRecordedSet must run first)", got)
	}
	if got := st.otherDecodes.Load(); got != 0 {
		t.Fatalf("non-HTTP decodes = %d, want 0", got)
	}
	if got := st.httpDecodes.Load(); got != nHTTP {
		t.Fatalf("HTTP decodes = %d, want %d", got, nHTTP)
	}
	if results[0] == nil {
		t.Fatal("LoginWallIndexFor returned nil")
	}
	for i := 1; i < nParallel; i++ {
		if results[i] != results[0] {
			t.Fatalf("goroutine %d got different LoginWallIndex pointer", i)
		}
	}

	// Restaging within the same RecordedSetGen (e.g. scoped mock replay) keeps
	// the cached index without triggering a rebuild.
	st.fireRestage()
	if got := LoginWallIndexFor(st, models.HTTP); got != results[0] {
		t.Fatal("same-gen restage unnecessarily invalidated LoginWallIndex cache")
	}
	if got := st.kindScans.Load(); got != 1 {
		t.Fatalf("kindScans after same-gen restage = %d, want 1", got)
	}

	// Advancing RecordedSetGen clears the stale entry on restage and rebuilds once.
	st.mu.Lock()
	st.gen = 2
	st.mu.Unlock()
	st.fireRestage()
	rebuilt := LoginWallIndexFor(st, models.HTTP)
	if rebuilt == nil || rebuilt == results[0] {
		t.Fatal("gen bump + restage should rebuild LoginWallIndex")
	}
	if got := st.kindScans.Load(); got != 2 {
		t.Fatalf("kindScans after gen bump = %d, want 2", got)
	}
}
