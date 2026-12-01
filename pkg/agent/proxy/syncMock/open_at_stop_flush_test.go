package manager

import (
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

func makeOpenAtStopHTTP1Mock(name string, reqAt time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "Http",
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
			},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://config.internal/v1/watch?watch=true",
			},
			Fault: &models.Fault{
				Kind:       models.FaultTimeout,
				OpenAtStop: true,
			},
			ReqTimestampMock: reqAt,
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime: models.LifetimePerTest,
		},
	}
}

func makeOpenAtStopHTTP2Mock(name string, reqAt time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP2,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "Http2",
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
			},
			HTTP2Req: &models.HTTP2Req{
				Method:    "GET",
				URL:       "/v1/buckets/app/values?watch=true",
				Authority: "config.internal:8443",
				Scheme:    "https",
			},
			Fault: &models.Fault{
				Kind:       models.FaultTimeout,
				OpenAtStop: true,
			},
			ReqTimestampMock: reqAt,
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime: models.LifetimePerTest,
		},
	}
}

func drainMocksFromChan(ch <-chan *models.Mock, want int, timeout time.Duration) []*models.Mock {
	out := make([]*models.Mock, 0, want)
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for len(out) < want {
		select {
		case m, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, m)
		case <-timer.C:
			return out
		}
	}
	return out
}

// TestOpenAtStopMocksFlushPastStartupWindow verifies that LifetimePerTest
// HTTP/1 and HTTP/2 OpenAtStop mocks whose ReqTimestampMock lies outside all
// resolved test windows are still flushed verbatim (with their names intact)
// after StartupMockTestCaseWindow (5) kept test windows have resolved, in both
// KEPLOY_PROVEN modes.
func TestOpenAtStopMocksFlushPastStartupWindow(t *testing.T) {
	for _, proven := range []string{"0", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			outCh := make(chan *models.Mock, 32)
			mgr := New(nil)
			mgr.SetOutputChannel(outCh)
			t.Cleanup(func() { mgr.CloseOutChan() })

			base := time.Now().Add(-30 * time.Second).Truncate(time.Millisecond)
			// Resolve 7 kept test windows (> StartupMockTestCaseWindow = 5).
			for i := 1; i <= 7; i++ {
				wStart := base.Add(time.Duration(i*2) * time.Second)
				wEnd := wStart.Add(500 * time.Millisecond)
				mgr.ResolveRange(wStart, wEnd, fmt.Sprintf("test-%d", i), true, true)
			}

			// Emit open-at-stop HTTP/1 and HTTP/2 watches outside every
			// resolved test window (one started after test-7, one between
			// test-6 and test-7) as happens when NoteStop wakes open watches.
			h1 := makeOpenAtStopHTTP1Mock("open-http1-watch", base.Add(16*time.Second))
			h2 := makeOpenAtStopHTTP2Mock("open-http2-watch", base.Add(13*time.Second))
			mgr.AddMock(h1)
			mgr.AddMock(h2)
			mgr.NoteStop(base.Add(20 * time.Second))
			mgr.FlushOwnedWindows()

			got := drainMocksFromChan(outCh, 2, 2*time.Second)
			if len(got) != 2 {
				t.Fatalf("flushed %d open-at-stop mocks past startup window, want 2", len(got))
			}
			names := map[string]bool{}
			for _, m := range got {
				if m.Spec.Fault == nil || !m.Spec.Fault.OpenAtStop {
					t.Fatalf("mock %q lost Fault.OpenAtStop", m.Name)
				}
				names[m.Name] = true
			}
			if !names["open-http1-watch"] || !names["open-http2-watch"] {
				t.Fatalf("flushed mock names = %v, want open-http1-watch and open-http2-watch", names)
			}
		})
	}
}

// TestOpenAtStopMocksSurviveDuplicateWindowAndDeleteBefore verifies that
// per-test reapers (duplicate keep=false ResolveRange and
// DeleteMocksStrictlyBefore) flush OpenAtStop mocks instead of pruning them.
func TestOpenAtStopMocksSurviveDuplicateWindowAndDeleteBefore(t *testing.T) {
	for _, proven := range []string{"0", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			outCh := make(chan *models.Mock, 32)
			mgr := New(nil)
			mgr.SetOutputChannel(outCh)
			t.Cleanup(func() { mgr.CloseOutChan() })

			base := time.Now().Add(-30 * time.Second).Truncate(time.Millisecond)
			for i := 1; i <= 6; i++ {
				wStart := base.Add(time.Duration(i*2) * time.Second)
				mgr.ResolveRange(wStart, wStart.Add(500*time.Millisecond), fmt.Sprintf("test-%d", i), true, true)
			}

			dupStart := base.Add(20 * time.Second)
			dupEnd := dupStart.Add(time.Second)
			inDup := makeOpenAtStopHTTP1Mock("open-in-dup", dupStart.Add(200*time.Millisecond))
			mgr.AddMock(inDup)
			mgr.ResolveRange(dupStart, dupEnd, "dup-test", false, false)

			oldWatch := makeOpenAtStopHTTP2Mock("open-before-cutoff", base.Add(15*time.Second))
			mgr.AddMock(oldWatch)
			mgr.DeleteMocksStrictlyBefore(base.Add(25 * time.Second))

			got := drainMocksFromChan(outCh, 2, 2*time.Second)
			if len(got) != 2 {
				t.Fatalf("preserved %d open-at-stop mocks across duplicate/cutoff reapers, want 2", len(got))
			}
			names := map[string]bool{}
			for _, m := range got {
				names[m.Name] = true
			}
			if !names["open-in-dup"] || !names["open-before-cutoff"] {
				t.Fatalf("preserved mock names = %v, want open-in-dup and open-before-cutoff", names)
			}
		})
	}
}

// TestOpenAtStopMockDropDoesNotLeaveOutTests verifies that losing an
// OpenAtStop mock under queue/cutoff pressure never opens a shared leave-out
// span or revokes recorded test cases.
func TestOpenAtStopMockDropDoesNotLeaveOutTests(t *testing.T) {
	outCh := make(chan *models.Mock, 4)
	mgr := New(nil)
	mgr.SetOutputChannel(outCh)
	t.Cleanup(func() { mgr.CloseOutChan() })

	now := time.Now()
	m := makeOpenAtStopHTTP1Mock("open-dropped", now)
	if mgr.servedToAnyTest(m, "") {
		t.Fatal("servedToAnyTest(OpenAtStop) = true, want false")
	}
	if left := mgr.leaveOutAfter(m, "", 1, "queue_full"); left != (leftOut{}) {
		t.Fatalf("leaveOutAfter(OpenAtStop) = %+v, want zero leave-out", left)
	}
	if left, shared := mgr.leaveOutCut(m, 1, nil); shared || left != (leftOut{}) {
		t.Fatalf("leaveOutCut(OpenAtStop) = (%+v, %v), want zero leave-out and shared=false", left, shared)
	}
}

// TestOpenAtStopBootWatchReachesStreamPastStartupWindow verifies that a
// boot-time watch (requested before the first test) or a background watch
// (requested between test windows) emitted at recording stop with zero
// TestModeInfo.Lifetime (derived inside AddMock) still reaches the mock stream
// once more than StartupMockTestCaseWindow tests have resolved and EndRecording
// finishes, in both KEPLOY_PROVEN modes.
func TestOpenAtStopBootWatchReachesStreamPastStartupWindow(t *testing.T) {
	for _, where := range []string{"boot", "between-tests"} {
		for _, proven := range []string{"", "1"} {
			t.Run(where+"/KEPLOY_PROVEN="+proven, func(t *testing.T) {
				t.Setenv(provenswitch.Env, proven)
				m := New(nil)
				out := make(chan *models.Mock, 256)
				m.SetOutputChannel(out)
				t.Cleanup(func() { m.CloseOutChan() })
				m.SetFirstRequestSignaled()
				base := time.Now().Add(-30 * time.Second)
				boot := base.Add(-time.Second)
				n := models.StartupMockTestCaseWindow + 3
				for i := 0; i < n; i++ {
					at := base.Add(time.Duration(i) * time.Second)
					m.AddMock(&models.Mock{Kind: models.HTTP, Spec: models.MockSpec{
						Metadata:         map[string]string{"type": "HTTP_CLIENT"},
						HTTPReq:          &models.HTTPReq{Method: "GET", URL: fmt.Sprintf("http://dep.example/item?id=%d", i)},
						HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
						ReqTimestampMock: at.Add(10 * time.Millisecond),
						ResTimestampMock: at.Add(20 * time.Millisecond),
					}})
					m.ResolveRange(at, at.Add(100*time.Millisecond), fmt.Sprintf("test-%d", i), true, false)
				}
				reqAt := boot
				if where == "between-tests" {
					reqAt = base.Add(time.Duration(n-2)*time.Second + 500*time.Millisecond)
				}
				stopAt := time.Now()
				watch := &models.Mock{Kind: models.HTTP, Name: "watch", Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "HTTP_CLIENT"},
					HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://cfg.example/v1/buckets/app?watch=true"},
					ReqTimestampMock: reqAt,
					ResTimestampMock: reqAt,
					Fault:            &models.Fault{Kind: models.FaultTimeout, OpenAtStop: true, Observed: "no answer by the recording's end"},
				}}
				m.NoteStop(stopAt)
				drop := m.AddMock(watch)
				m.FlushOwnedWindows()
				m.EndRecording()
				got := 0
				for {
					select {
					case mk := <-out:
						if mk != nil && mk.Spec.Fault != nil && mk.Spec.Fault.OpenAtStop {
							got++
						}
						continue
					default:
					}
					break
				}
				if got != 1 {
					t.Fatalf("the open-at-stop watch (requested %s, AddMock=%q) reached the mock stream %d times, want 1", where, drop, got)
				}
			})
		}
	}
}

// TestOpenAtStopMocksUnboundReapersAndPressure verifies that when OpenAtStop
// mocks are buffered in SyncMockManager with the output channel unbound:
//   - a duplicate (keep=false) ResolveRange does NOT reap them;
//   - DeleteMocksStrictlyBefore does NOT prune them;
//   - SetMemoryPressure does NOT discard them via lostToPressureLocked.
func TestOpenAtStopMocksUnboundReapersAndPressure(t *testing.T) {
	drainAll := func(ch <-chan *models.Mock) map[string]bool {
		names := map[string]bool{}
		deadline := time.After(2 * time.Second)
		for {
			select {
			case m, ok := <-ch:
				if !ok {
					return names
				}
				if m != nil {
					names[m.Name] = true
				}
			case <-deadline:
				return names
			}
		}
	}

	for _, proven := range []string{"0", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			t.Run("unbound-duplicate-ResolveRange", func(t *testing.T) {
				mgr := New(nil)
				t.Cleanup(func() { mgr.CloseOutChan() })
				base := time.Now().Add(-30 * time.Second).Truncate(time.Millisecond)
				mgr.SetFirstRequestSignaled()
				for i := 1; i <= models.StartupMockTestCaseWindow+1; i++ {
					wStart := base.Add(time.Duration(i*2) * time.Second)
					mgr.ResolveRange(wStart, wStart.Add(500*time.Millisecond), fmt.Sprintf("kept-%d", i), true, true)
				}

				dupStart := base.Add(20 * time.Second)
				dupEnd := dupStart.Add(time.Second)
				inDup := makeOpenAtStopHTTP1Mock("open-unbound-dup", dupStart.Add(200*time.Millisecond))
				ordinaryDup := &models.Mock{
					Version: models.GetVersion(),
					Name:    "ordinary-dup",
					Kind:    models.HTTP,
					Spec: models.MockSpec{
						Metadata: map[string]string{
							"type":                     "Http",
							models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
						},
						ReqTimestampMock: dupStart.Add(300 * time.Millisecond),
						ResTimestampMock: dupStart.Add(350 * time.Millisecond),
						HTTPReq:          &models.HTTPReq{Method: models.Method("POST"), URL: "http://svc/dup"},
						HTTPResp:         &models.HTTPResp{StatusCode: 200},
					},
					TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
				}
				mgr.AddMock(inDup)
				mgr.AddMock(ordinaryDup)
				mgr.ResolveRange(dupStart, dupEnd, "dup-unbound", false, false)

				outCh := make(chan *models.Mock, 32)
				mgr.SetOutputChannel(outCh)
				mgr.EndRecording()
				mgr.CloseOutChan()
				names := drainAll(outCh)
				if !names["open-unbound-dup"] {
					t.Fatalf("open-unbound-dup was reaped by duplicate ResolveRange; got=%v", names)
				}
				if names["ordinary-dup"] {
					t.Fatalf("ordinary-dup was not reaped by duplicate ResolveRange; got=%v", names)
				}
			})

			t.Run("unbound-DeleteMocksStrictlyBefore", func(t *testing.T) {
				mgr := New(nil)
				t.Cleanup(func() { mgr.CloseOutChan() })
				base := time.Now().Add(-30 * time.Second).Truncate(time.Millisecond)
				mgr.SetFirstRequestSignaled()
				for i := 1; i <= models.StartupMockTestCaseWindow+1; i++ {
					wStart := base.Add(time.Duration(i*2) * time.Second)
					mgr.ResolveRange(wStart, wStart.Add(500*time.Millisecond), fmt.Sprintf("kept-%d", i), true, true)
				}

				beforeCutoff := makeOpenAtStopHTTP2Mock("open-unbound-cutoff", base.Add(15*time.Second))
				ordinaryOld := &models.Mock{
					Version: models.GetVersion(),
					Name:    "ordinary-old",
					Kind:    models.HTTP,
					Spec: models.MockSpec{
						Metadata: map[string]string{
							"type":                     "Http",
							models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
						},
						ReqTimestampMock: base.Add(15*time.Second + 100*time.Millisecond),
						ResTimestampMock: base.Add(15*time.Second + 150*time.Millisecond),
						HTTPReq:          &models.HTTPReq{Method: models.Method("POST"), URL: "http://svc/old"},
						HTTPResp:         &models.HTTPResp{StatusCode: 200},
					},
					TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
				}
				mgr.AddMock(beforeCutoff)
				mgr.AddMock(ordinaryOld)
				mgr.DeleteMocksStrictlyBefore(base.Add(20 * time.Second))

				outCh := make(chan *models.Mock, 32)
				mgr.SetOutputChannel(outCh)
				mgr.EndRecording()
				mgr.CloseOutChan()
				names := drainAll(outCh)
				if !names["open-unbound-cutoff"] {
					t.Fatalf("open-unbound-cutoff was pruned by DeleteMocksStrictlyBefore; got=%v", names)
				}
				if names["ordinary-old"] {
					t.Fatalf("ordinary-old was not pruned by DeleteMocksStrictlyBefore; got=%v", names)
				}
			})

			t.Run("unbound-memory-pressure", func(t *testing.T) {
				mgr := New(nil)
				t.Cleanup(func() { mgr.CloseOutChan() })
				base := time.Now().Add(-30 * time.Second).Truncate(time.Millisecond)
				mgr.SetFirstRequestSignaled()
				for i := 1; i <= models.StartupMockTestCaseWindow+1; i++ {
					wStart := base.Add(time.Duration(i*2) * time.Second)
					mgr.ResolveRange(wStart, wStart.Add(500*time.Millisecond), fmt.Sprintf("kept-%d", i), true, true)
				}
				mgr.SetMemoryPressure(true)
				now := time.Now()
				duringPressure := makeOpenAtStopHTTP1Mock("open-during-pressure", now)
				ordinaryPressure := &models.Mock{
					Version: models.GetVersion(),
					Name:    "ordinary-during-pressure",
					Kind:    models.HTTP,
					Spec: models.MockSpec{
						Metadata: map[string]string{
							"type":                     "Http",
							models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
						},
						ReqTimestampMock: now,
						ResTimestampMock: now.Add(time.Millisecond),
						HTTPReq:          &models.HTTPReq{Method: models.Method("POST"), URL: "http://svc/p"},
						HTTPResp:         &models.HTTPResp{StatusCode: 200},
					},
					TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
				}
				if drop := mgr.AddMock(duringPressure); drop != MockTaken {
					t.Fatalf("open-during-pressure was rejected during pressure: %q", drop)
				}
				if drop := mgr.AddMock(ordinaryPressure); drop != MockDroppedUnderPressure {
					t.Fatalf("ordinary-during-pressure drop=%q, want MockDroppedUnderPressure", drop)
				}
				mgr.SetMemoryPressure(false)

				outCh := make(chan *models.Mock, 32)
				mgr.SetOutputChannel(outCh)
				mgr.EndRecording()
				mgr.CloseOutChan()
				names := drainAll(outCh)
				if !names["open-during-pressure"] {
					t.Fatalf("open-during-pressure was dropped by memory pressure; got=%v", names)
				}
				if names["ordinary-during-pressure"] {
					t.Fatalf("ordinary-during-pressure was not dropped during memory pressure; got=%v", names)
				}
			})
		})
	}
}
