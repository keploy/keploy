package report

import (
	"bufio"
	"bytes"
	"strings"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestPrintSummaryAbsentPropagatedHeadersSection(t *testing.T) {
	var buf bytes.Buffer
	repSvc := &Report{
		logger: zap.NewNop(),
		config: config.New(),
		out:    bufio.NewWriter(&buf),
	}
	reports := map[string]*models.TestReport{
		"test-set-0": {
			TestSet:                "test-set-0",
			Total:                  1,
			Success:                1,
			DroppedJavaAgents:      []string{"-javaagent:/opt/agents/header-agent.jar"},
			DroppedJavaAgentsState: models.DroppedJavaAgentsStateCheckedDropped,
			ExcusedAbsentHeaders: []models.ExcusedAbsentHeaderSummary{
				{Name: "x-tenant-id", Calls: 2},
			},
		},
		"test-set-1": {
			TestSet:                       "test-set-1",
			Total:                         1,
			Failure:                       1,
			DroppedJavaAgentsState:        models.DroppedJavaAgentsStateCheckedNone,
			AbsentHeadersNotApplied:       "absent propagated-header rules not applied: agent v3.5.0 predates them",
			AbsentHeadersNotExcusedReason: "absent propagated headers not excused: Keploy dropped no agent from this pod",
		},
	}
	if err := repSvc.printSummary(reports); err != nil {
		t.Fatalf("printSummary: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"PROPAGATED HEADER EXCUSAL:",
		"Dropped Java agent(s): -javaagent:/opt/agents/header-agent.jar",
		"Excused absent headers: x-tenant-id (2 call(s))",
		"Notice: absent propagated-header rules not applied: agent v3.5.0 predates them",
		"Note: absent propagated headers not excused: Keploy dropped no agent from this pod",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected summary to contain %q, got:\n%s", want, out)
		}
	}
}

func TestPrintSummaryAbsentHeadersRendersRuleAndReason(t *testing.T) {
	var buf bytes.Buffer
	repSvc := &Report{
		logger: zap.NewNop(),
		config: config.New(),
		out:    bufio.NewWriter(&buf),
	}
	reports := map[string]*models.TestReport{
		"test-set-0": {
			TestSet:                "test-set-0",
			Total:                  2,
			Success:                2,
			DroppedJavaAgents:      []string{"-javaagent:/opt/agents/apm-agent.jar"},
			DroppedJavaAgentsState: models.DroppedJavaAgentsStateCheckedDropped,
			ExcusedAbsentHeaders: []models.ExcusedAbsentHeaderSummary{
				{Name: "x-route-chain", Calls: 3, Rule: "agent_headers_hop_minted", Reason: "hop-minted from test response"},
				{Name: "elastic-apm-traceparent", Calls: 2, Rule: "agent_headers_minted_catalog", Reason: "minted by dropped agent"},
				{Name: "x-tenant-id", Calls: 1, Rule: "agent_headers"},
			},
		},
	}
	if err := repSvc.printSummary(reports); err != nil {
		t.Fatalf("printSummary: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"x-route-chain (3 call(s); rule=agent_headers_hop_minted: hop-minted from test response)",
		"elastic-apm-traceparent (2 call(s); rule=agent_headers_minted_catalog: minted by dropped agent)",
		"x-tenant-id (1 call(s); rule=agent_headers)",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected summary to contain %q, got:\n%s", want, out)
		}
	}

	// Legacy report without any absent-header fields must produce an empty block.
	if got := absentPropagatedHeadersBlock([]string{"plain"}, map[string]*models.TestReport{
		"plain": {TestSet: "plain", Total: 1, Success: 1},
	}); got != "" {
		t.Fatalf("expected empty block for legacy report, got %q", got)
	}
}
