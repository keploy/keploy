package agent

import (
	"fmt"
	"testing"
	"time"

	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestDiskFloorWriteFailureLogsOnceAndSummarizes(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	logger := zap.New(core)
	a := &Agent{logger: logger}
	baseTS := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	// Open and close a DiskMocks store so every subsequent Add fails,
	// reproducing a mid-load disk-floor failure across many recordings.
	d, err := proxyPkg.NewDiskMocksWithBudget(logger, 1<<20)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	st := &mockIngestState{
		storage:    &ClientMockStorage{},
		disk:       d,
		strictDisk: true,
	}

	const nMocks = 20
	for i := 0; i < nMocks; i++ {
		ts := baseTS.Add(time.Duration(i) * time.Second)
		m := &models.Mock{
			Name: fmt.Sprintf("pg-mock-%d", i),
			Kind: models.PostgresV2,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		}
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		if err := a.routeAndBoundMock(st, m, true); err != nil {
			t.Fatalf("routeAndBoundMock(%d): %v", i, err)
		}
	}
	st.logDiskWriteFailureSummary(logger)

	perMockWarns := logs.FilterMessage("on-disk mock write failed; keeping mock resident").All()
	if len(perMockWarns) != 1 {
		t.Fatalf("expected exactly 1 first-failure warning across %d failed writes, got %d", nMocks, len(perMockWarns))
	}
	summaryWarns := logs.FilterMessage("on-disk mock writes skipped during load; kept mocks resident").All()
	if len(summaryWarns) != 1 {
		t.Fatalf("expected exactly 1 summary warning, got %d", len(summaryWarns))
	}
	ctxMap := summaryWarns[0].ContextMap()
	if got := ctxMap["totalSkipped"]; got != int64(nMocks) {
		t.Fatalf("summary totalSkipped=%v, want %d", got, nMocks)
	}
	if got := ctxMap["filteredSkipped"]; got != int64(nMocks) {
		t.Fatalf("summary filteredSkipped=%v, want %d", got, nMocks)
	}
	if len(st.storage.filtered) != nMocks {
		t.Fatalf("expected all %d mocks retained resident on fail-open, got %d", nMocks, len(st.storage.filtered))
	}

	// Single failure emits only the one warning and no duplicate summary.
	singleCore, singleLogs := observer.New(zapcore.WarnLevel)
	singleLogger := zap.New(singleCore)
	singleAgent := &Agent{logger: singleLogger}
	singleState := &mockIngestState{
		storage:    &ClientMockStorage{},
		disk:       d,
		strictDisk: true,
	}
	m := &models.Mock{
		Name: "pg-single",
		Kind: models.PostgresV2,
		Spec: models.MockSpec{
			ReqTimestampMock: baseTS,
			ResTimestampMock: baseTS.Add(time.Millisecond),
		},
	}
	m.TestModeInfo.Lifetime = models.LifetimePerTest
	if err := singleAgent.routeAndBoundMock(singleState, m, true); err != nil {
		t.Fatalf("single routeAndBoundMock: %v", err)
	}
	singleState.logDiskWriteFailureSummary(singleLogger)
	if got := singleLogs.FilterMessage("on-disk mock write failed; keeping mock resident").Len(); got != 1 {
		t.Fatalf("expected 1 warning for single failure, got %d", got)
	}
	if got := singleLogs.FilterMessage("on-disk mock writes skipped during load; kept mocks resident").Len(); got != 0 {
		t.Fatalf("expected 0 summary warnings for single failure, got %d", got)
	}
}
