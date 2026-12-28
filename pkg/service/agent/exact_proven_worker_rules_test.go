package agent

import (
	"reflect"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

type recordingRuleReusableExactProxy struct {
	recordingReusableExactProxy
	ruleWorkerCalls   [][]string
	curatedCalls      [][]string
	ruleReusableCalls [][]string
}

func (p *recordingRuleReusableExactProxy) ServeExactWorkerReusableRules(names, curatedReusable, ruleReusable []string) error {
	p.ruleWorkerCalls = append(p.ruleWorkerCalls, append([]string(nil), names...))
	p.curatedCalls = append(p.curatedCalls, append([]string(nil), curatedReusable...))
	p.ruleReusableCalls = append(p.ruleReusableCalls, append([]string(nil), ruleReusable...))
	return nil
}

// TestServeWorkerExactlyForwardsWorkerRuleAndCuratedSeparately verifies that
// Agent.serveWorkerExactly splits user record.workerMocks rule entries from
// curated-background entries and forwards them to ServeExactWorkerReusableRules.
func TestServeWorkerExactlyForwardsWorkerRuleAndCuratedSeparately(t *testing.T) {
	a := &Agent{}
	a.testWorker = compactTestWorkerScope([]models.MockEntry{
		{Name: "jwks-1", Reason: models.WorkerRuleReason("jwks")},
		{Name: "curated-get-1", Rule: models.CuratedBackgroundRule},
		{Name: "poll-1"},
	})
	p := &recordingRuleReusableExactProxy{}
	if err := a.serveWorkerExactly(p); err != nil {
		t.Fatalf("serveWorkerExactly: %v", err)
	}
	if len(p.ruleWorkerCalls) != 1 || !reflect.DeepEqual(p.ruleWorkerCalls[0], []string{"jwks-1", "curated-get-1", "poll-1"}) {
		t.Fatalf("ruleWorkerCalls = %v; want [[jwks-1 curated-get-1 poll-1]]", p.ruleWorkerCalls)
	}
	if len(p.curatedCalls) != 1 || !reflect.DeepEqual(p.curatedCalls[0], []string{"curated-get-1"}) {
		t.Fatalf("curatedCalls = %v; want [[curated-get-1]]", p.curatedCalls)
	}
	if len(p.ruleReusableCalls) != 1 || !reflect.DeepEqual(p.ruleReusableCalls[0], []string{"jwks-1"}) {
		t.Fatalf("ruleReusableCalls = %v; want [[jwks-1]]", p.ruleReusableCalls)
	}
}
