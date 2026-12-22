package proxy

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// The agent keeps a mock answered before it was asked in the test's pool: the
// test owns it by its mapping, whatever its stamps say.
func TestUnderTheSwitchTheManagerKeepsAMockAnsweredBeforeItWasAsked(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)
	mm := NewMockManager(nil, nil, zap.New(core))
	defer mm.Close()
	start := time.Date(2026, 10, 17, 11, 19, 51, 0, time.UTC)
	m := newMockForTest("manager-inverted-kept", start.Add(time.Second), models.LifetimePerTest)
	m.Spec.ResTimestampMock = m.Spec.ReqTimestampMock.Add(-37 * time.Microsecond)
	mm.SetMocksWithWindow([]*models.Mock{m}, nil, start, start.Add(30*time.Second))
	got, err := mm.GetPerTestMocksInWindow()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Name != m.Name {
		t.Fatalf("under the switch the test's pool is %v; want %s", mockNames(got), m.Name)
	}
	if n := logs.FilterLevelExact(zapcore.WarnLevel).Len(); n != 0 {
		t.Errorf("under the switch the agent warned %d times of a mock it keeps", n)
	}
}

// Whether the open test owns a mock (OwnedByOpenTest) agrees with the
// windowed read: one answered before it was asked is in no window with the
// switch off, and in its request's window under the switch, where the read
// keeps it.
func TestAMockAnsweredBeforeItWasAskedIsInItsWindowOnlyUnderTheSwitch(t *testing.T) {
	start := time.Date(2026, 10, 17, 11, 19, 51, 0, time.UTC)
	m := newMockForTest("window-inverted", start.Add(time.Second), models.LifetimePerTest)
	m.Spec.ResTimestampMock = m.Spec.ReqTimestampMock.Add(-37 * time.Microsecond)
	if !inRecordedWindow(m, start, start.Add(time.Minute), time.Time{}, false, nil) {
		t.Error("the mock is in no window; the read keeps it")
	}
}
