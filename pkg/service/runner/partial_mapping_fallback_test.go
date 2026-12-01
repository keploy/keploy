package integration

import (
	"context"
	"slices"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestSendPerTestParamsFallsBackToTimeWindowWhenTestUnmapped(t *testing.T) {
	setup := &testSetSetup{
		mappings: map[string][]models.MockEntry{
			"test-2": {{Name: "mock-2"}},
		},
		startupMockNames: []string{"mock-boot"},
		useMappingBased:  true,
		totalConsumed:    map[string]models.MockState{},
	}
	instr := &paramsInstr{}
	r := &Runner{logger: zap.NewNop(), instrumentation: instr}

	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

	// Unmapped test-1: expectedMocksForTest returns nil; sendPerTestParams
	// must set UseMappingBased=false with empty MockMapping and preserve the
	// test's time window so the agent serves from the time window.
	expected1 := expectedMocksForTest(setup, "test-1")
	if err := r.sendPerTestParams(context.Background(), setup, expected1, t0, t0.Add(time.Second)); err != nil {
		t.Fatalf("sendPerTestParams(test-1): %v", err)
	}
	if instr.last.UseMappingBased {
		t.Fatalf("unmapped test-1 sent UseMappingBased=true; want false: %+v", instr.last)
	}
	if len(instr.last.MockMapping) != 0 {
		t.Fatalf("unmapped test-1 sent MockMapping=%v; want empty", instr.last.MockMapping)
	}
	if !instr.last.AfterTime.Equal(t0) || !instr.last.BeforeTime.Equal(t0.Add(time.Second)) {
		t.Fatalf("unmapped test-1 window [%v, %v] mismatch", instr.last.AfterTime, instr.last.BeforeTime)
	}

	// Mapped test-2: keeps UseMappingBased=true with its own mock + startup.
	expected2 := expectedMocksForTest(setup, "test-2")
	if err := r.sendPerTestParams(context.Background(), setup, expected2, t0.Add(2*time.Second), t0.Add(3*time.Second)); err != nil {
		t.Fatalf("sendPerTestParams(test-2): %v", err)
	}
	if !instr.last.UseMappingBased {
		t.Fatalf("mapped test-2 sent UseMappingBased=false; want true: %+v", instr.last)
	}
	if want := []string{"mock-2", "mock-boot"}; !slices.Equal(instr.last.MockMapping, want) {
		t.Fatalf("mapped test-2 MockMapping=%v, want %v", instr.last.MockMapping, want)
	}
}
