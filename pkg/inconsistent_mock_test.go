package pkg

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// Under proven mode a test owns the mocks its mapping lists whatever
// their recorded times say: a mock whose stamps are in the wrong order (a
// recorder's bug, not a bad answer) is kept for the agent to serve, and
// nothing is said of a mock that is not left out.
func TestUnderTheSwitchAMockAnsweredBeforeItWasAskedIsKept(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)
	now := time.Now()
	inverted := &models.Mock{
		Name: "inverted-kept-under-the-switch", Kind: models.PostgresV3, Version: "api.keploy.io/v1beta1",
		Spec: models.MockSpec{ReqTimestampMock: now, ResTimestampMock: now.Add(-37 * time.Microsecond)},
	}
	got := FilterTcsMocks(context.Background(), zap.New(core), []*models.Mock{inverted}, now.Add(-time.Hour), now.Add(time.Hour), false)
	if len(got) != 1 || got[0].Name != inverted.Name {
		t.Fatalf("under the switch the test is served %v; want %s", got, inverted.Name)
	}
	if n := logs.FilterLevelExact(zapcore.WarnLevel).Len(); n != 0 {
		t.Errorf("under the switch the run warned %d times of a mock it keeps", n)
	}
}

// The mocks said of are bounded, so a long-lived agent replaying set after
// set does not hold one entry for every such mock it ever saw.
func TestTheMocksSaidOfAreBounded(t *testing.T) {
	now := time.Now()
	for i := 0; i < maxAnsweredBeforeAsked+10; i++ {
		at := now.Add(time.Duration(i) * time.Microsecond)
		WarnAnsweredBeforeAsked(zap.NewNop(), &models.Mock{Name: "bounded", Kind: models.HTTP,
			Spec: models.MockSpec{ReqTimestampMock: at, ResTimestampMock: at.Add(-time.Nanosecond)}})
	}
	answeredBeforeAskedMu.Lock()
	n := len(answeredBeforeAsked)
	answeredBeforeAskedMu.Unlock()
	if n > maxAnsweredBeforeAsked {
		t.Errorf("%d mocks are held; want at most %d", n, maxAnsweredBeforeAsked)
	}
}
