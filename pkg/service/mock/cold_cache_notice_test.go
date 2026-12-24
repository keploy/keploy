package mock

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type coldNoticeStatsInstr struct {
	Instrumentation
	stats models.MockStats
}

func (c coldNoticeStatsInstr) GetMockStats(context.Context) (models.MockStats, error) {
	return c.stats, nil
}

// TestSayColdCacheReads_PrintsNoticesToConsoleAndLogger verifies that
// keploy mock replay reads cold-cache READ notices from /agent/mock/stats and
// prints start-up, between-test, and other-test origins to both the console
// writer and structured logger.
func TestSayColdCacheReads_PrintsNoticesToConsoleAndLogger(t *testing.T) {
	instr := coldNoticeStatsInstr{
		stats: models.MockStats{
			ColdCacheCounted: true,
			ColdCacheServed:  []string{"mock-boot", "mock-gap", "mock-t1"},
			ColdCacheNotices: []models.ColdCacheNotice{
				{
					Kind:      models.HTTP,
					CallShape: "GET /boot-cfg",
					OwnerTest: "",
					MockName:  "mock-boot",
					Message:   integrations.FormatColdCacheReadMessage(""),
				},
				{
					Kind:      models.HTTP,
					CallShape: "GET /refresh",
					OwnerTest: integrations.ColdCacheBetweenTests,
					MockName:  "mock-gap",
					Message:   integrations.FormatColdCacheReadMessage(integrations.ColdCacheBetweenTests),
				},
				{
					Kind:      models.HTTP,
					CallShape: "GET /flags",
					OwnerTest: "test-1",
					MockName:  "mock-t1",
					Message:   integrations.FormatColdCacheReadMessage("test-1"),
				},
			},
		},
	}

	_, notices := readMockStatsEpilogue(context.Background(), instr)
	if len(notices) != 3 {
		t.Fatalf("readMockStatsEpilogue returned %d notices, want 3", len(notices))
	}

	core, logs := observer.New(zap.InfoLevel)
	var console bytes.Buffer
	sayColdCacheReads(zap.New(core), &console, notices)

	out := console.String()
	for _, want := range []string{
		"answered from a start-up recording",
		"answered from a recording recorded between tests",
		"answered from the recording of test test-1",
		"mock-boot",
		"mock-gap",
		"mock-t1",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("console output missing %q:\n%s", want, out)
		}
	}
	if logs.Len() != 3 {
		t.Fatalf("logger recorded %d entries, want 3", logs.Len())
	}

	// Docker Compose path: MockOutcome carries ColdCacheNotices into sayColdCacheReads.
	outcome := models.MockOutcome{
		ColdCacheNotices: instr.stats.ColdCacheNotices[:1],
	}
	var composeConsole bytes.Buffer
	composeCore, composeLogs := observer.New(zap.InfoLevel)
	sayColdCacheReads(zap.New(composeCore), &composeConsole, outcome.ColdCacheNotices)
	if !strings.Contains(composeConsole.String(), "answered from a start-up recording") || !strings.Contains(composeConsole.String(), "mock-boot") {
		t.Fatalf("compose cold-cache console output missing notice:\n%s", composeConsole.String())
	}
	if composeLogs.Len() != 1 {
		t.Fatalf("compose cold-cache logger recorded %d entries, want 1", composeLogs.Len())
	}
}
