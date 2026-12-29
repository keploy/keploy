//go:build linux

package agent

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

type strictOptOutProxy struct {
	*servingProxy
}

func (p *strictOptOutProxy) SetStrictMockWindowOptedOut(optedOut bool) {
	p.mm.SetStrictMockWindowOptedOut(optedOut)
}

func TestUpdateMockParams_PropagatesStrictMockWindowOptOutToGuard(t *testing.T) {
	ctx := context.Background()
	a, _ := wireAgent(t, models.MODE_TEST)
	p := &strictOptOutProxy{servingProxy: newServingProxy()}
	a.Proxy = p

	base := time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC)
	mOwn := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.Mongo,
		Name:    "mock-own",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(10 * time.Second),
			ResTimestampMock: base.Add(10*time.Second + time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
	}
	mOther := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.Mongo,
		Name:    "mock-other",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(20 * time.Second),
			ResTimestampMock: base.Add(20*time.Second + time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
	}
	a.finalizeClientMocks(ctx, &ClientMockStorage{filtered: []*models.Mock{mOwn, mOther}})

	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:        base.Add(9 * time.Second),
		BeforeTime:       base.Add(12 * time.Second),
		StrictMockWindow: false,
	}); err != nil {
		t.Fatalf("UpdateMockParams(strict=false): %v", err)
	}
	if !p.mm.StrictMockWindowOptedOut() {
		t.Fatal("expected StrictMockWindowOptedOut() == true after StrictMockWindow: false")
	}
	if !integrations.AllowOutsideRecordingChangedValueWithKind(p.mm, mOther, dynamicval.VerdictDifferent, dynamicval.KindNone, false, true) {
		t.Fatal("strictMockWindow: false must bypass the shared outside-recording guard")
	}

	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:        base.Add(9 * time.Second),
		BeforeTime:       base.Add(12 * time.Second),
		StrictMockWindow: true,
	}); err != nil {
		t.Fatalf("UpdateMockParams(strict=true): %v", err)
	}
	if p.mm.StrictMockWindowOptedOut() {
		t.Fatal("expected StrictMockWindowOptedOut() == false after StrictMockWindow: true")
	}
	if integrations.AllowOutsideRecordingChangedValueWithKind(p.mm, mOther, dynamicval.VerdictDifferent, dynamicval.KindNone, false, true) {
		t.Fatal("strictMockWindow: true must enforce the shared outside-recording guard")
	}
}
