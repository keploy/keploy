package agent

import (
	"context"
	"strings"
	"testing"

	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestAgentSetBackgroundMissClassifier_ForwardsToProxy(t *testing.T) {
	var installed func(*models.MockMismatchReport) string
	fp := &fakeBgProxy{onSet: func(fn func(*models.MockMismatchReport) string) { installed = fn }}
	a := &Agent{Proxy: fp, logger: zap.NewNop()}

	bgRep := &models.MockMismatchReport{
		Protocol:      "MongoDB",
		ActualSummary: "listIndexes on uiTestSetJoins",
		MatchPhase:    models.MatchPhaseNoMocks,
	}
	a.SetBackgroundMissClassifier(func(r *models.MockMismatchReport) string {
		if r.Protocol == "MongoDB" && r.ActualSummary == "listIndexes on uiTestSetJoins" {
			return "ui-join-backfill-list-indexes"
		}
		return ""
	})
	if installed == nil {
		t.Fatal("Agent.SetBackgroundMissClassifier did not forward classifier to Proxy")
	}
	if got := installed(bgRep); got != "ui-join-backfill-list-indexes" {
		t.Errorf("forwarded classifier returned %q for declared background report %+v, want ui-join-backfill-list-indexes", got, bgRep)
	}
	if got := installed(&models.MockMismatchReport{Protocol: "MongoDB", ActualSummary: "find on users"}); got != "" {
		t.Errorf("forwarded classifier returned %q for undeclared report, want empty", got)
	}
	a.SetBackgroundMissClassifier(nil)
	if installed != nil {
		t.Errorf("Agent.SetBackgroundMissClassifier(nil) did not clear Proxy classifier")
	}
}

// TestAgentTestEvidence_DeclaredBackgroundMissDoesNotFailOpenTest proves that a
// miss classified Background=true with BackgroundRule lands in ev.Background
// (preserving BackgroundRule through Sanitized(), never silently eaten) and NOT
// in ev.Misses (does not fail the open test), whereas an undeclared miss lands
// in ev.Misses and fails the open test.
func TestAgentTestEvidence_DeclaredBackgroundMissDoesNotFailOpenTest(t *testing.T) {
	p := &stubEvidenceProxy{
		misses: []models.UnmatchedCall{
			{
				Protocol:       "MongoDB",
				ActualSummary:  "listIndexes on uiTestSetJoins",
				MatchPhase:     models.MatchPhaseNoMocks,
				Background:     true,
				BackgroundRule: "ui-join-backfill-list-indexes",
			},
			{
				Protocol:      "MongoDB",
				ActualSummary: "find on users",
				MatchPhase:    models.MatchPhaseNoMocks,
				Background:    false,
			},
		},
	}
	a := &Agent{Proxy: p, logger: zap.NewNop()}
	ev, err := a.testEvidence(context.Background(), "pkg::TestInnocent", false, testBegin{})
	if err != nil {
		t.Fatalf("testEvidence: %v", err)
	}
	if len(ev.Background) != 1 || !ev.Background[0].Background || ev.Background[0].BackgroundRule != "ui-join-backfill-list-indexes" || !strings.HasPrefix(ev.Background[0].ActualSummary, "listIndexes on ") {
		t.Fatalf("ev.Background = %+v; want 1 declared background listIndexes miss with BackgroundRule", ev.Background)
	}
	if len(ev.Misses) != 1 || ev.Misses[0].Background || ev.Misses[0].BackgroundRule != "" || !strings.HasPrefix(ev.Misses[0].ActualSummary, "find on ") {
		t.Fatalf("ev.Misses = %+v; want 1 undeclared find miss", ev.Misses)
	}
}

type fakeBgProxy struct {
	*proxyPkg.Proxy
	onSet func(func(*models.MockMismatchReport) string)
}

func (f *fakeBgProxy) SetBackgroundMissClassifier(fn func(*models.MockMismatchReport) string) {
	if f.onSet != nil {
		f.onSet(fn)
	}
}

type stubEvidenceProxy struct {
	*proxyPkg.Proxy
	misses []models.UnmatchedCall
}

func (s *stubEvidenceProxy) GetMockErrors(context.Context) ([]models.UnmatchedCall, error) {
	return s.misses, nil
}
