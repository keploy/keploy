package proxy

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

var summaryT0 = time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

func summaryMock(name string, meta map[string]string, at time.Time) *models.Mock {
	m := &models.Mock{Name: name, Kind: models.Mongo, Spec: models.MockSpec{Metadata: meta, ReqTimestampMock: at, ResTimestampMock: at.Add(time.Millisecond)}}
	m.DeriveLifetime()
	return m
}

// startupLines are the startup phases' lines, with what each counted.
func startupLines(logs *observer.ObservedLogs) []string {
	var out []string
	for _, e := range logs.FilterLevelExact(zap.InfoLevel).All() {
		if served, ok := e.ContextMap()["served"]; ok {
			out = append(out, fmt.Sprintf("%s [served=%v]", e.Message, served))
		}
	}
	return out
}

func wantStartupLines(t *testing.T, logs *observer.ObservedLogs, want ...string) {
	t.Helper()
	got := startupLines(logs)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("startup lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A recording that answers five calls is five calls answered, not five
// recorded ones.
func TestStartupServeSummary_CountsCallsNotRecordings(t *testing.T) {
	for _, proven := range []string{"0", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			core, logs := observer.New(zap.InfoLevel)
			mm := NewMockManager(nil, nil, zap.New(core))
			defer mm.Close()
			hello := summaryMock("mock-0", map[string]string{"type": "config"}, summaryT0)
			mm.SetMocksWithWindow(nil, []*models.Mock{hello}, models.BaseTime, summaryT0.Add(time.Hour))
			if proven == "1" {
				mm.ServeExactPool("boot", []string{hello.Name})
			}
			for i := 0; i < 5; i++ {
				if !mm.MarkMockAsUsed(*hello) {
					t.Fatal("the recording was not served")
				}
			}
			if proven == "1" {
				mm.ServeExactTest("test-1", nil)
			} else {
				mm.SetMocksWithWindow(nil, []*models.Mock{hello}, summaryT0.Add(time.Minute), summaryT0.Add(2*time.Minute))
			}
			wantStartupLines(t, logs, "startup: 5 calls were answered from the recording before the first test [served=5]")
		})
	}
}

// keploy mock replay with the proven switch off stages nothing for a test that
// begins with its worker's pid or has no mapping, and is told of no test at all
// by a test command without a harness: the calls of its tests are not startup's.
func TestStartupServeSummary_MockReplayTestsAreNotStartup(t *testing.T) {
	for _, c := range []struct{ name, want string }{
		{"pid", "startup: 2 calls were answered from the recording before the first test [served=2]"},
		{"no_mapping", "startup: 2 calls were answered from the recording before the first test [served=2]"},
		{"no_harness", "keploy was told of no test: 302 calls were answered from the recording [served=302]"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, "0")
			core, logs := observer.New(zap.InfoLevel)
			mm := NewMockManager(nil, nil, zap.New(core))
			p := &Proxy{logger: zap.New(core), mockManager: mm, errChannel: make(chan error, 1)}
			p.shareWindows(mm)
			var all []*models.Mock
			for i := 0; i < 302; i++ {
				all = append(all, summaryMock(fmt.Sprintf("mock-%d", i), map[string]string{"lifetime": "perTest"}, summaryT0.Add(time.Duration(i)*time.Second)))
			}
			mm.SetMocksWithWindow(all, nil, models.BaseTime, summaryT0.Add(24*time.Hour))
			serve := func(ms []*models.Mock) (names []string) {
				for _, m := range ms {
					if !mm.DeleteFilteredMock(*m) {
						t.Fatalf("%s was not served", m.Name)
					}
					names = append(names, m.Name)
				}
				return names
			}
			serve(all[:2])
			for k := 0; k < 3; k++ {
				own := all[2+k*100 : 102+k*100]
				if c.name != "no_harness" {
					p.OpenTestWindow(uint64(k + 1))
					p.EndStartupPhase()
				}
				if c.name == "pid" {
					p.SetWorkerScope(4242, []string{own[0].Name})
				}
				serve(own)
				if c.name == "pid" {
					p.ClearWorkerScope(4242)
				}
				if c.name != "no_harness" {
					p.CloseTestWindow(uint64(k + 1))
				}
			}
			if err := p.SetGracefulShutdown(context.Background()); err != nil {
				t.Fatal(err)
			}
			mm.Close()
			wantStartupLines(t, logs, c.want)
		})
	}
}

// Calls answered while the first test opens count in the phase's one line or
// in none, never in a second line at the end of the run.
func TestStartupServeSummary_OneLineWhileServingRacesTheFirstTest(t *testing.T) {
	for _, proven := range []string{"0", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			for run := 0; run < 10; run++ {
				core, logs := observer.New(zap.InfoLevel)
				mm := NewMockManager(nil, nil, zap.New(core))
				hello := summaryMock("mock-0", map[string]string{"type": "config"}, summaryT0)
				mm.SetMocksWithWindow(nil, []*models.Mock{hello}, models.BaseTime, summaryT0.Add(time.Hour))
				if proven == "1" {
					mm.ServeExactPool("boot", []string{hello.Name})
				}
				var wg sync.WaitGroup
				var opened atomic.Bool
				serving := make(chan struct{}, 64)
				for g := 0; g < 64; g++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						mm.MarkMockAsUsed(*hello)
						serving <- struct{}{}
						for !opened.Load() {
							mm.MarkMockAsUsed(*hello)
						}
					}()
				}
				for g := 0; g < 64; g++ {
					<-serving
				}
				if proven == "1" {
					mm.ServeExactTest("test-1", nil)
				} else {
					mm.SetMocksWithWindow(nil, []*models.Mock{hello}, summaryT0.Add(time.Minute), summaryT0.Add(2*time.Minute))
				}
				opened.Store(true)
				wg.Wait()
				// A call that read the phase before the test opened counts late.
				mm.recordStartupServe(string(models.Mongo), true)
				mm.Close()
				if got := startupLines(logs); len(got) != 1 {
					t.Fatalf("run %d: %d startup lines, want 1: %v", run, len(got), got)
				}
			}
		})
	}
}

// heldLockCore says, of each startup line, which of the manager's locks it is
// written under.
type heldLockCore struct {
	zapcore.Core
	mm    *MockManager
	held  []string
	lines int
}

func (c *heldLockCore) With([]zapcore.Field) zapcore.Core { return c }
func (c *heldLockCore) Check(e zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if !strings.Contains(e.Message, "answered from the recording") {
		return ce
	}
	return ce.AddCore(e, c)
}
func (c *heldLockCore) Write(zapcore.Entry, []zapcore.Field) error {
	c.lines++
	if c.mm.swapMu.TryLock() {
		c.mm.swapMu.Unlock()
	} else {
		c.held = append(c.held, "swapMu")
	}
	if c.mm.treesMu.TryLock() {
		c.mm.treesMu.Unlock()
	} else {
		c.held = append(c.held, "treesMu")
	}
	if c.mm.exact.installMu.TryLock() {
		c.mm.exact.installMu.Unlock()
	} else {
		c.held = append(c.held, "exact.installMu")
	}
	if c.mm.startupSummary.mu.TryLock() {
		c.mm.startupSummary.mu.Unlock()
	} else {
		c.held = append(c.held, "startupSummary.mu")
	}
	return nil
}

func TestStartupServeSummary_WrittenUnderNoStagingLock(t *testing.T) {
	for _, proven := range []string{"0", "1"} {
		for _, end := range []string{"test", "scope", "rearm", "close"} {
			if end == "scope" && proven == "1" {
				continue // SetScopeMocks stages keploy mock replay's tests with the switch off
			}
			t.Run(end+"/proven="+proven, func(t *testing.T) {
				t.Setenv(provenswitch.Env, proven)
				base, _ := observer.New(zap.InfoLevel)
				core := &heldLockCore{Core: base}
				mm := NewMockManager(nil, nil, zap.New(core))
				core.mm = mm
				hello := summaryMock("mock-0", map[string]string{"type": "config"}, summaryT0)
				mm.SetMocksWithWindow(nil, []*models.Mock{hello}, models.BaseTime, summaryT0.Add(time.Hour))
				if proven == "1" {
					mm.ServeExactPool("boot", []string{hello.Name})
				}
				if !mm.MarkMockAsUsed(*hello) {
					t.Fatal("the recording was not served")
				}
				switch end {
				case "rearm":
					if err := mm.RearmAppStart(); err != nil {
						t.Fatal(err)
					}
				case "scope":
					mm.SetScopeMocks(nil, []*models.Mock{hello}, true)
				case "test":
					if proven == "1" {
						mm.ServeExactTest("test-1", nil)
					} else {
						mm.SetMocksWithWindow(nil, []*models.Mock{hello}, summaryT0.Add(time.Minute), summaryT0.Add(2*time.Minute))
					}
				}
				mm.Close()
				if core.lines != 1 || len(core.held) > 0 {
					t.Fatalf("%d lines (want 1), written while the manager held %v", core.lines, core.held)
				}
			})
		}
	}
}

// An HTTP/1 recording of the start-up that answers inside a test too, and one
// whose answer is still being written as the first test opens, count in no
// startup line.
func TestStartupServeSummary_HTTP1AnswersOfATestAreNotStartup(t *testing.T) {
	for _, proven := range []string{"0", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			core, logs := observer.New(zap.InfoLevel)
			mm := NewMockManager(nil, nil, zap.New(core))
			boot := summaryMock("mock-0", map[string]string{"type": "config"}, summaryT0)
			boot.Kind = models.HTTP
			mm.SetMocksWithWindow(nil, []*models.Mock{boot}, models.BaseTime, summaryT0.Add(time.Hour))
			if proven == "1" {
				mm.ServeExactPool("boot", []string{boot.Name})
			}
			phase, ok := mm.ClaimStartupWireLog(boot.Name)
			if !ok {
				t.Fatal("the start-up answer is not tracked")
			}
			mm.LogStartupWireServed(boot.Name, string(models.HTTP), phase, 10, "", true)
			if proven == "1" {
				mm.ServeExactTest("test-1", nil)
			} else {
				mm.SetMocksWithWindow(nil, []*models.Mock{boot}, summaryT0.Add(time.Minute), summaryT0.Add(2*time.Minute))
			}
			mm.LogStartupWireServed(boot.Name, string(models.HTTP), phase, 10, "", true)
			mm.Close()
			wantStartupLines(t, logs, "startup: 1 call was answered from the recording before the first test [served=1]")
		})
	}
}
