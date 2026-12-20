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

// Under exact serving a test owns the mocks its mapping lists whatever their
// recorded times say: a mock whose stamps are in the wrong order (a recorder's
// bug, not a bad answer) is kept for the agent to serve, and nothing is warned
// about a mock that is not left out.
func TestAMockAnsweredBeforeItWasAskedIsKept(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)
	now := time.Now()
	inverted := &models.Mock{
		Name: "inverted-kept", Kind: models.PostgresV3, Version: "api.keploy.io/v1beta1",
		Spec: models.MockSpec{ReqTimestampMock: now, ResTimestampMock: now.Add(-37 * time.Microsecond)},
	}
	got := FilterTcsMocks(context.Background(), zap.New(core), []*models.Mock{inverted}, now.Add(-time.Hour), now.Add(time.Hour), false)
	if len(got) != 1 || got[0].Name != inverted.Name {
		t.Fatalf("FilterTcsMocks returned %v; want [%s]", got, inverted.Name)
	}
	if n := logs.FilterLevelExact(zapcore.WarnLevel).Len(); n != 0 {
		t.Errorf("FilterTcsMocks warned %d times for a mock it kept", n)
	}
}
