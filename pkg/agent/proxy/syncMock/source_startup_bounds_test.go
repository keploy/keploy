package manager

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func sizedSourceMock(name, pod string, at time.Time, payloadBytes int) *models.Mock {
	m := &models.Mock{
		Name: name,
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"pod": pod},
			HTTPReq: &models.HTTPReq{
				Method: models.Method("PUT"),
				URL:    "https://vault.internal/v1/auth/kubernetes/login",
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       strings.Repeat("x", payloadBytes),
			},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimePerTest,
			LifetimeDerived: true,
		},
	}
	return m
}

// TestSourceStartup_UndecidedByteAndPerSourceBounds enforces INBOX 22:30 (b):
// a second pod's start-up calls held in m.undecided must be strictly bounded in
// BOTH per-source bytes, total bytes, and per-source count, and held-byte
// counters must return to zero when decided/flushed/stopped.
func TestSourceStartup_UndecidedByteAndPerSourceBounds(t *testing.T) {
	prevTotalBytes := maxUndecidedBytes
	prevPerSrcBytes := maxUndecidedBytesPerSource
	prevPerSrcCount := maxUndecidedPerSource
	t.Cleanup(func() {
		maxUndecidedBytes = prevTotalBytes
		maxUndecidedBytesPerSource = prevPerSrcBytes
		maxUndecidedPerSource = prevPerSrcCount
	})

	t.Run("per_source_byte_cap_limits_held_bytes", func(t *testing.T) {
		maxUndecidedBytes = 100 << 10       // 100 KiB total
		maxUndecidedBytesPerSource = 20 << 10 // 20 KiB per source
		maxUndecidedPerSource = 1000

		m := New(zap.NewNop())
		m.SetWindowsOpenLate()
		m.SetSourceOf(func(mk *models.Mock) string {
			if mk == nil || mk.Spec.Metadata == nil {
				return ""
			}
			return mk.Spec.Metadata["pod"]
		})
		out := make(chan *models.Mock, 64)
		m.SetOutputChannel(out)

		t0 := time.Now()
		m.SetFirstRequestSignaledFrom("pod-a", t0)

		// Each mock has ~8 KiB payload: at most 2 fit within 20 KiB per-source cap;
		// the 3rd must spill out of m.undecided into m.buffer instead of growing unbounded.
		for i := 0; i < 6; i++ {
			mk := sizedSourceMock(fmt.Sprintf("pod-b-boot-%d", i), "pod-b", t0.Add(time.Duration(i+1)*time.Millisecond), 8<<10)
			if drop := m.AddMock(mk); drop != "" {
				t.Fatalf("AddMock(%d) dropped: %q", i, drop)
			}
		}

		heldB := m.UndecidedSourceHeldBytes("pod-b")
		if heldB <= 0 || heldB > maxUndecidedBytesPerSource {
			t.Fatalf("pod-b undecided held bytes=%d, want in (0, %d]", heldB, maxUndecidedBytesPerSource)
		}
		heldAll := m.UndecidedHeldBytes()
		if heldAll != heldB {
			t.Fatalf("total undecided held bytes=%d, want %d", heldAll, heldB)
		}
		m.mu.Lock()
		undecidedCnt := len(m.undecided)
		bufCnt := len(m.buffer)
		m.mu.Unlock()
		if undecidedCnt >= 6 || bufCnt == 0 {
			t.Fatalf("expected overflow past per-source byte cap to fall back to buffer: undecided=%d buffer=%d", undecidedCnt, bufCnt)
		}

		// Second independent pod-c still gets its own per-source budget up to total cap.
		mkC := sizedSourceMock("pod-c-boot-0", "pod-c", t0.Add(20*time.Millisecond), 8<<10)
		if drop := m.AddMock(mkC); drop != "" {
			t.Fatalf("AddMock(pod-c) dropped: %q", drop)
		}
		if m.UndecidedSourceHeldBytes("pod-c") <= 0 {
			t.Fatalf("expected pod-c to hold its boot mock independently of pod-b's per-source cap")
		}

		// EndStoppedRecording delivers all held undecided mocks and zeroes held bytes.
		m.NoteStop(time.Now())
		m.EndStoppedRecording()
		if got := m.UndecidedHeldBytes(); got != 0 {
			t.Fatalf("after EndStoppedRecording, UndecidedHeldBytes=%d, want 0", got)
		}
		if got := m.UndecidedSourceHeldBytes("pod-b"); got != 0 {
			t.Fatalf("after EndStoppedRecording, pod-b held bytes=%d, want 0", got)
		}
		if got := m.UndecidedSourceHeldBytes("pod-c"); got != 0 {
			t.Fatalf("after EndStoppedRecording, pod-c held bytes=%d, want 0", got)
		}
	})

	t.Run("per_source_count_cap_enforced", func(t *testing.T) {
		maxUndecidedBytes = 16 << 20
		maxUndecidedBytesPerSource = 4 << 20
		maxUndecidedPerSource = 3

		m := New(zap.NewNop())
		m.SetWindowsOpenLate()
		m.SetSourceOf(func(mk *models.Mock) string { return mk.Spec.Metadata["pod"] })
		out := make(chan *models.Mock, 32)
		m.SetOutputChannel(out)

		t0 := time.Now()
		m.SetFirstRequestSignaledFrom("pod-a", t0)
		for i := 0; i < 5; i++ {
			m.AddMock(sizedSourceMock(fmt.Sprintf("b-%d", i), "pod-b", t0.Add(time.Duration(i+1)*time.Millisecond), 64))
		}
		m.mu.Lock()
		gotUndecided := m.undecidedOf["pod-b"]
		gotBuf := len(m.buffer)
		m.mu.Unlock()
		if gotUndecided != 3 || gotBuf != 2 {
			t.Fatalf("undecidedOf[pod-b]=%d buffer=%d, want 3 and 2", gotUndecided, gotBuf)
		}
		m.CloseOutChan()
		if m.UndecidedHeldBytes() != 0 {
			t.Fatalf("after CloseOutChan, UndecidedHeldBytes=%d, want 0", m.UndecidedHeldBytes())
		}
	})
}

// TestSourceStartup_EndStoppedRecordingDeliversPodBBootMock proves that
// DaemonSet recording stop (NoteStop + EndStoppedRecording, without waiting for
// StaleHorizon or CloseOutChan) flushes a second pod's held boot mock tagged
// IsStartup=true.
func TestSourceStartup_EndStoppedRecordingDeliversPodBBootMock(t *testing.T) {
	m := New(zap.NewNop())
	m.SetWindowsOpenLate()
	m.SetSourceOf(func(mk *models.Mock) string { return mk.Spec.Metadata["pod"] })
	out := make(chan *models.Mock, 16)
	m.SetOutputChannel(out)

	t0 := time.Now()
	m.SetFirstRequestSignaledFrom("pod-a", t0)

	boot := sizedSourceMock("pod-b-login", "pod-b", t0.Add(10*time.Millisecond), 128)
	if drop := m.AddMock(boot); drop != "" {
		t.Fatalf("AddMock dropped: %q", drop)
	}

	m.NoteStop(time.Now())
	m.EndStoppedRecording()

	select {
	case got := <-out:
		if got.Name != "pod-b-login" {
			t.Fatalf("got mock %q, want pod-b-login", got.Name)
		}
		if !got.TestModeInfo.IsStartup {
			t.Fatalf("pod-b-login delivered with IsStartup=false, want true")
		}
	default:
		t.Fatalf("pod-b-login was NOT delivered by EndStoppedRecording")
	}
}

// TestSourceStartup_MemoryPressureRespectsStartupBudgetAndReleasesCharges proves
// that under memory pressure, a second pod's boot mocks are admitted ONLY within
// #5825's startup-pressure byte budget (never bypassing it) and release every
// charged byte when delivered via EndStoppedRecording.
func TestSourceStartup_MemoryPressureRespectsStartupBudgetAndReleasesCharges(t *testing.T) {
	m := New(zap.NewNop())
	m.startupPool = &startupPressurePool{}
	m.startupPool.limitBytes.Store(40 << 10) // 40 KiB process cap -> 20 KiB per-dest cap
	m.SetWindowsOpenLate()
	m.SetSourceOf(func(mk *models.Mock) string { return mk.Spec.Metadata["pod"] })
	out := make(chan *models.Mock, 32)
	m.SetOutputChannel(out)

	m.SetMemoryPressure(true)
	t.Cleanup(func() { m.SetMemoryPressure(false) })
	time.Sleep(2 * time.Millisecond)
	t0 := time.Now()
	m.SetFirstRequestSignaledFrom("pod-a", t0)

	admitted := 0
	dropped := 0
	for i := 0; i < 6; i++ {
		mk := sizedSourceMock(fmt.Sprintf("p-boot-%d", i), "pod-b", time.Now(), 12<<10)
		if drop := m.AddMock(mk); drop == "" {
			admitted++
		} else if drop == MockDroppedUnderPressure {
			dropped++
		} else {
			t.Fatalf("unexpected drop %q", drop)
		}
	}
	if admitted == 0 || dropped == 0 {
		t.Fatalf("expected bounded admission under memory pressure: admitted=%d dropped=%d", admitted, dropped)
	}
	if held := m.StartupPressureHeldBytes(); held <= 0 || held > 40<<10 {
		t.Fatalf("StartupPressureHeldBytes=%d, want in (0, %d]", held, 40<<10)
	}

	m.NoteStop(time.Now())
	m.EndStoppedRecording()

	// Drain delivered mocks so send callbacks release startup charges.
	deadline := time.Now().Add(2 * time.Second)
	for m.StartupPressureHeldBytes() != 0 && time.Now().Before(deadline) {
		select {
		case <-out:
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	if held := m.StartupPressureHeldBytes(); held != 0 {
		t.Fatalf("StartupPressureHeldBytes leaked after EndStoppedRecording: %d", held)
	}
	if poolHeld := m.startupPool.heldBytes.Load(); poolHeld != 0 {
		t.Fatalf("startupPool.heldBytes leaked after EndStoppedRecording: %d", poolHeld)
	}
}
