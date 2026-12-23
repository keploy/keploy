package manager

import (
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makeStartupHTTP2Mock(conn string, at time.Time, bodySize int) *models.Mock {
	return &models.Mock{
		Kind:         models.HTTP2,
		Name:         "startup-login",
		ConnectionID: conn,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
			},
			HTTP2Req: &models.HTTP2Req{
				Method: "PUT",
				URL:    "/v1/auth/userpass/login/app",
				Body:   strings.Repeat("x", bodySize),
			},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(5 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimePerTest,
			LifetimeDerived: true,
		},
	}
}

// TestStartupPressureBudgetScalesWithEffLimit verifies Condition (D):
// the startup pressure budget scales as effLimit/64, floored at 16 MiB.
func TestStartupPressureBudgetScalesWithEffLimit(t *testing.T) {
	t.Parallel()
	cases := []struct {
		effLimit int64
		want     int64
	}{
		{0, 16 << 20},
		{512 << 20, 16 << 20},
		{960 << 20, 16 << 20},
		{1024 << 20, 16 << 20},
		{2048 << 20, 32 << 20},
		{4096 << 20, 64 << 20},
	}
	for _, tc := range cases {
		if got := StartupPressureBudgetForLimit(tc.effLimit); got != tc.want {
			t.Errorf("StartupPressureBudgetForLimit(%d MiB) = %d MiB, want %d MiB",
				tc.effLimit>>20, got>>20, tc.want>>20)
		}
	}
}

// TestStartupMockNotSilentlyDroppedUnderMemoryPressure reproduces P14143:
// during a startup memory-pressure pause, the app's 5 startup HTTP/2 login
// mocks stay within the bounded startup budget, are tagged IsStartup, are
// forwarded to outChan, and leave later test cases un-orphaned.
func TestStartupMockNotSilentlyDroppedUnderMemoryPressure(t *testing.T) {
	t.Parallel()
	m := New(zap.NewNop())
	ch := make(chan *models.Mock, 16)
	m.SetOutputChannel(ch)

	var onDropCalls int
	m.OnDrop(func(*models.Mock) { onDropCalls++ })

	// Memory pressure activates right at app startup (0 test cases recorded).
	m.SetMemoryPressure(true)
	time.Sleep(2 * time.Millisecond)

	for i := 0; i < 5; i++ {
		mk := makeStartupHTTP2Mock("tls-gotls-startup-1", time.Now(), 1024)
		res := m.AddMock(mk)
		if res != MockTaken {
			t.Fatalf("startup login mock %d dropped under startup pressure: %q", i, res)
		}
		if !mk.TestModeInfo.IsStartup {
			t.Fatalf("startup login mock %d was not tagged IsStartup", i)
		}
	}

	m.SetMemoryPressure(false)
	if got := len(ch); got != 5 {
		t.Fatalf("expected all 5 startup login mocks forwarded to outChan, got %d", got)
	}
	if onDropCalls != 0 {
		t.Fatalf("unexpected OnDrop calls for kept startup mocks: %d", onDropCalls)
	}
	laterStart := time.Now().Add(10 * time.Millisecond)
	laterEnd := laterStart.Add(20 * time.Millisecond)
	if orphaned, _ := m.WasMockOrphanedInWindow(laterStart, laterEnd); orphaned {
		t.Fatalf("later test case wrongly orphaned when all startup mocks were preserved within budget")
	}
}

// TestStartupMockOverBudgetDropsLoudlyAndMarksRecordingIncomplete verifies
// Condition (D)'s fail-loudly half: if startup mocks during memory pressure
// exceed the bounded budget, the dropped startup mock MUST open sharedLoss
// (WasMockOrphanedInWindow == true for later test cases) AND invoke OnDrop so
// both CLI and Console mark the recording incomplete (never silent).
func TestStartupMockOverBudgetDropsLoudlyAndMarksRecordingIncomplete(t *testing.T) {
	t.Parallel()
	m := New(zap.NewNop())
	m.SetStartupPressureBudgetForTest(64 << 10) // 64 KiB cap for fast deterministic test
	ch := make(chan *models.Mock, 16)
	m.SetOutputChannel(ch)

	var onDropCalls int
	var droppedStartup bool
	m.OnDrop(func(mk *models.Mock) {
		onDropCalls++
		if mk != nil && mk.TestModeInfo.IsStartup {
			droppedStartup = true
		}
	})

	m.SetMemoryPressure(true)
	time.Sleep(2 * time.Millisecond)

	// First 32 KiB startup mock fits within 64 KiB budget -> kept.
	mk1 := makeStartupHTTP2Mock("tls-gotls-startup-1", time.Now(), 32<<10)
	if res := m.AddMock(mk1); res != MockTaken {
		t.Fatalf("first startup mock within budget dropped: %q", res)
	}
	// Second 48 KiB startup mock exceeds 64 KiB budget -> dropped loudly.
	mk2 := makeStartupHTTP2Mock("tls-gotls-startup-1", time.Now(), 48<<10)
	if res := m.AddMock(mk2); res != MockDroppedUnderPressure {
		t.Fatalf("over-budget startup mock got %q, want MockDroppedUnderPressure", res)
	}
	if !mk2.TestModeInfo.IsStartup {
		t.Fatalf("over-budget dropped startup mock must carry IsStartup=true for downstream mock_loss_report")
	}

	m.SetMemoryPressure(false)

	// Open sharedLoss spans extend from the dropped startup mock's request up
	// to now; a subsequent test case window after the drop must be marked
	// orphaned.
	time.Sleep(5 * time.Millisecond)
	laterStart := time.Now().Add(-2 * time.Millisecond)
	laterEnd := time.Now()
	if orphaned, _ := m.WasMockOrphanedInWindow(laterStart, laterEnd); !orphaned {
		t.Fatalf("over-budget startup mock drop did not open sharedLoss orphan span for later test cases")
	}
	if onDropCalls != 1 || !droppedStartup {
		t.Fatalf("expected OnDrop called once with IsStartup=true mock, got calls=%d droppedStartup=%v", onDropCalls, droppedStartup)
	}
	// Conservation invariant (#5659): when OnDrop fired for the over-budget
	// startup pressure drop, DropBreakdown().PressureDropsCountable must stay
	// 0 so emitted + onDrop + TotalIngressUncountedDrops == processed (no
	// double-counting), while GetDropStats().pressureDropped still reports 1.
	if bd := m.DropBreakdown(); bd.PressureDropsCountable != 0 || bd.TotalIngressUncountedDrops() != 0 {
		t.Fatalf("over-budget startup drop with OnDrop registered double-counted in DropBreakdown: %+v", bd)
	}
	if _, pd, _, _ := m.GetDropStats(); pd != 1 {
		t.Fatalf("expected GetDropStats().pressureDropped=1, got %d", pd)
	}

	// Conversely, when no OnDrop hook is installed, the unhooked over-budget
	// startup pressure drop MUST be accounted for in PressureDropsCountable.
	mNoHook := New(zap.NewNop())
	mNoHook.SetStartupPressureBudgetForTest(64 << 10)
	chNoHook := make(chan *models.Mock, 16)
	mNoHook.SetOutputChannel(chNoHook)
	mNoHook.SetMemoryPressure(true)
	time.Sleep(2 * time.Millisecond)
	if res := mNoHook.AddMock(makeStartupHTTP2Mock("tls-gotls-nohook-1", time.Now(), 32<<10)); res != MockTaken {
		t.Fatalf("unhooked first startup mock dropped: %q", res)
	}
	if res := mNoHook.AddMock(makeStartupHTTP2Mock("tls-gotls-nohook-1", time.Now(), 48<<10)); res != MockDroppedUnderPressure {
		t.Fatalf("unhooked over-budget startup mock got %q, want MockDroppedUnderPressure", res)
	}
	if bd := mNoHook.DropBreakdown(); bd.PressureDropsCountable != 1 || bd.TotalIngressUncountedDrops() != 1 {
		t.Fatalf("unhooked over-budget startup drop must count once in DropBreakdown: %+v", bd)
	}

	// StartRecordSession resets the startup pressure byte counter for the next session.
	m.StartRecordSession()
	m.SetMemoryPressure(true)
	time.Sleep(2 * time.Millisecond)
	mk3 := makeStartupHTTP2Mock("tls-gotls-startup-2", time.Now(), 40<<10)
	if res := m.AddMock(mk3); res != MockTaken {
		t.Fatalf("new session startup mock within fresh budget dropped: %q", res)
	}
	// Switching output channel (re-record) also resets the startup pressure byte counter.
	ch2 := make(chan *models.Mock, 16)
	m.SetOutputChannel(ch2)
	mk4 := makeStartupHTTP2Mock("tls-gotls-startup-3", time.Now(), 40<<10)
	if res := m.AddMock(mk4); res != MockTaken {
		t.Fatalf("re-record session startup mock after SetOutputChannel dropped: %q", res)
	}
	m.SetMemoryPressure(false)
}
