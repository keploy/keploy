package pkg

import (
	"context"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestFilterConfigMocksMappingNoDeepCopy_RespectsIsSessionMapped verifies that
// session mocks promoted from the worker scope (IsSessionMapped=true) receive
// IsFiltered=true in mapping mode even when absent from the per-test
// MockMapping list, while unmapped session mocks receive IsFiltered=false.
func TestFilterConfigMocksMappingNoDeepCopy_RespectsIsSessionMapped(t *testing.T) {
	sessMapped := &models.Mock{
		Version: models.GetVersion(),
		Name:    "curated-session-1",
		Kind:    models.HTTP,
		Spec:    models.MockSpec{Metadata: map[string]string{"type": "mocks"}},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimeSession,
			LifetimeDerived: true,
			IsSessionMapped: true,
		},
	}
	plainMapped := &models.Mock{
		Version: models.GetVersion(),
		Name:    "explicit-mapped-1",
		Kind:    models.HTTP,
		Spec:    models.MockSpec{Metadata: map[string]string{"type": "config"}},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimeSession,
			LifetimeDerived: true,
		},
	}
	unmapped := &models.Mock{
		Version: models.GetVersion(),
		Name:    "unmapped-session-1",
		Kind:    models.HTTP,
		Spec:    models.MockSpec{Metadata: map[string]string{"type": "config"}},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimeSession,
			LifetimeDerived: true,
		},
	}

	got := FilterConfigMocksMappingNoDeepCopy(
		context.Background(),
		zap.NewNop(),
		[]*models.Mock{sessMapped, plainMapped, unmapped},
		[]string{"explicit-mapped-1"},
		false,
	)
	if len(got) != 3 {
		t.Fatalf("len(got) = %d, want 3", len(got))
	}
	byName := make(map[string]*models.Mock, len(got))
	for _, m := range got {
		byName[m.Name] = m
	}
	if !byName["curated-session-1"].TestModeInfo.IsFiltered {
		t.Fatal("IsSessionMapped mock must have IsFiltered=true even when not in MockMapping")
	}
	if !byName["explicit-mapped-1"].TestModeInfo.IsFiltered {
		t.Fatal("explicitly mapped session mock must have IsFiltered=true")
	}
	if byName["unmapped-session-1"].TestModeInfo.IsFiltered {
		t.Fatal("unmapped session mock without IsSessionMapped must have IsFiltered=false")
	}
}
