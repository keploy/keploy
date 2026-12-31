package proxy

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestShapeWideLearn_ScopedPauseAndExactViewTransition(t *testing.T) {
	t.Run("scoped_pause_refusal_strips_pause_consume_and_does_not_poison_startup", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()

		base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
		mT1 := &models.Mock{
			Kind: models.HTTP,
			Name: "scoped-t1-pay",
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://svc/payments/1"},
				ReqTimestampMock: base.Add(10 * time.Second),
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
		}
		mT2 := &models.Mock{
			Kind: models.HTTP,
			Name: "scoped-t2-pay",
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://svc/payments/2"},
				ReqTimestampMock: base.Add(40 * time.Second),
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
		}

		// Non-exact scoped suite: initial stage, open test 1, close test 1 into pause 1.
		mm.SetScopeMocksWithReplaced(nil, nil, false, nil)
		mm.SetScopeMocksWithReplaced([]*models.Mock{mT1}, nil, true, nil)
		mm.SetScopeMocksWithReplaced(nil, nil, false, nil)

		if mm.WindowSnapshot().Active || !mm.HasAnyTestOrScopeFired() {
			t.Fatalf("scoped pause 1 after closing test 1 must report Active=false, HasAnyTestOrScopeFired=true; got snap=%+v anyFired=%v", mm.WindowSnapshot(), mm.HasAnyTestOrScopeFired())
		}

		// Consume a session mock with auto-learned noise during pause 1.
		if err := mm.recordConsume(models.MockState{
			Name:             "m-pause-1",
			Kind:             models.HTTP,
			Lifetime:         models.LifetimeSession,
			ReqBodyNoise:     map[string][]string{"body.tag": {}},
			AutoLearnedNoise: "body.tag",
		}, 0, true); err != nil {
			t.Fatalf("recordConsume failed: %v", err)
		}

		// Refuse GET /payments/999 during pause 1: must mark pause dirty, strip
		// m-pause-1, and NOT poison startupBgShapes.
		mm.NoteRefusedCallShape("http|get /payments/{}", false)

		if !mm.IsLearnWindowDirty() {
			t.Fatalf("pause 1 refusal must mark learnDirty=true")
		}
		drained := mm.GetConsumedMocks()
		for _, st := range drained {
			if st.Name == "m-pause-1" && (st.AutoLearnedNoise != "" || len(st.ReqBodyNoise) > 0) {
				t.Fatalf("pause 1 refusal must strip auto-learned noise from m-pause-1; got %+v", st)
			}
		}

		// Open scoped test 2 owning GET /payments/{} and refuse GET /payments/999:
		// must mark test 2 dirty (never excused via startupBgShapes).
		mm.SetScopeMocksWithReplaced([]*models.Mock{mT2}, nil, true, nil)
		mm.NoteRefusedCallShape("http|get /payments/{}", false)
		if !mm.IsLearnWindowDirty() {
			t.Fatalf("scoped test 2 own refusal on GET /payments/{} was falsely excused via startupBgShapes poisoned during pause 1")
		}
	})

	t.Run("exact_startup_to_first_test_window_keeps_first_test_fired_false_before_publish", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()

		base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
		mT1 := &models.Mock{
			Kind: models.HTTP,
			Name: "exact-t1",
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: models.Method("POST"), URL: "http://svc/orders"},
				ReqTimestampMock: base.Add(30 * time.Second),
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
		}
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(180*time.Second))

		// Record a startup session consume before test 1 opens.
		if err := mm.recordConsume(models.MockState{
			Name:             "m-startup-1",
			Kind:             models.HTTP,
			Lifetime:         models.LifetimeSession,
			ReqBodyNoise:     map[string][]string{"body.tag": {}},
			AutoLearnedNoise: "body.tag",
		}, 0, true); err != nil {
			t.Fatalf("recordConsume startup failed: %v", err)
		}

		var prePublishActive, prePublishFired bool
		var startupInPause bool
		mm.exact.beforePublish = func(_ *exactView) {
			snap := mm.WindowSnapshot()
			prePublishActive, prePublishFired = snap.Active, snap.FirstTestFired
			_ = mm.recordConsume(models.MockState{
				Name:             "m-startup-mid",
				Kind:             models.HTTP,
				Lifetime:         models.LifetimeSession,
				ReqBodyNoise:     map[string][]string{"body.tag": {}},
				AutoLearnedNoise: "body.tag",
			}, 0, true)
			mm.learnDirtyMu.RLock()
			_, startupInPause = mm.curPauseConsumed["m-startup-mid"]
			mm.learnDirtyMu.RUnlock()
			mm.NoteRefusedCallShape("http|get /startup-bg", false)
		}

		mm.ServeExactTest("test-1", []*models.Mock{mT1})
		mm.exact.beforePublish = nil

		if prePublishActive || prePublishFired {
			t.Fatalf("before test-1 view is published, WindowSnapshot must remain startup {Active:false FirstTestFired:false}; got {Active:%v FirstTestFired:%v}", prePublishActive, prePublishFired)
		}
		if startupInPause {
			t.Fatalf("startup consume occurring before test-1 view publish was misclassified into curPauseConsumed")
		}
		// The startup background poll observed before publish must be registered in
		// startupBgShapes so test-1 is not dirtied by the same poll.
		mm.NoteRefusedCallShape("http|get /startup-bg", false)
		if mm.IsLearnWindowDirty() {
			t.Fatalf("startup background shape observed before test-1 publish was lost instead of recorded in startupBgShapes")
		}
	})

	t.Run("exact_pause_to_test_transition_does_not_dirty_new_test_with_startup_bg_refusal", func(t *testing.T) {
		base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
		mT1 := &models.Mock{
			Kind: models.HTTP,
			Name: "exact-t1",
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: models.Method("POST"), URL: "http://svc/orders"},
				ReqTimestampMock: base.Add(30 * time.Second),
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
		}
		mT2 := &models.Mock{
			Kind: models.HTTP,
			Name: "exact-t2",
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: models.Method("POST"), URL: "http://svc/orders"},
				ReqTimestampMock: base.Add(90 * time.Second),
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
		}

		// A shape proven in startupBgShapes can NEVER dirty open test-2 (excused
		// before ownedByOpenTest). If NoteRefusedCallShape runs during the pause-1 ->
		// test-2 transition, either it lands in pause-1 (and ServeExactTest resets
		// learnDirty=false for test-2) or it lands in test-2 (where startupBg excuses
		// it). Leaving test-2 dirty proves learnDirty was reset before exact.view.Swap.
		for round := 0; round < 200; round++ {
			mm := NewMockManager(nil, nil, zap.NewNop())
			mm.SetExactMatching(true)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(180*time.Second))
			mm.NoteStartupBackgroundShape("http|get /bg-health")
			mm.ServeExactTest("test-1", []*models.Mock{mT1})
			mm.ServeExactPool("gap-1", nil)
			_ = mm.recordConsume(models.MockState{
				Name:             fmt.Sprintf("m-p1-%d", round),
				Kind:             models.HTTP,
				Lifetime:         models.LifetimeSession,
				ReqBodyNoise:     map[string][]string{"body.tag": {}},
				AutoLearnedNoise: "body.tag",
			}, 0, true)

			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				mm.ServeExactTest("test-2", []*models.Mock{mT2})
			}()
			go func() {
				defer wg.Done()
				<-start
				for k := 0; k < 64; k++ {
					mm.NoteRefusedCallShape("http|get /bg-health", false)
				}
			}()
			close(start)
			wg.Wait()

			dirty := mm.IsLearnWindowDirty()
			mm.Close()
			if dirty {
				t.Fatalf("round %d: test-2 ended dirty from startupBg refusal during pause-to-test transition (reset ran before view.Swap)", round)
			}
		}
	})
}
