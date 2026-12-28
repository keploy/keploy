package agent

import (
	"reflect"
	"testing"

	coreAgent "go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/models"
)

type recordingReusableExactProxy struct {
	coreAgent.ExactServer
	names    []string
	reusable []string
	usedReus bool
}

func (p *recordingReusableExactProxy) ServeExactWorker(names []string) error {
	p.names = append([]string(nil), names...)
	p.reusable = nil
	p.usedReus = false
	return nil
}
func (p *recordingReusableExactProxy) ServeExactWorkerReusable(names, reusable []string) error {
	p.names = append([]string(nil), names...)
	p.reusable = append([]string(nil), reusable...)
	p.usedReus = true
	return nil
}

var _ coreAgent.ExactWorkerReusableServer = (*recordingReusableExactProxy)(nil)

func TestServeWorkerExactly_PassesCuratedBackgroundAsReusable(t *testing.T) {
	a := &Agent{}
	a.testWorker = compactTestWorkerScope([]models.MockEntry{
		{Name: "plain-worker"},
		{Name: "curated-bg-1", Rule: models.CuratedBackgroundRule, Optional: true},
		{Name: "curated-bg-later", Rule: models.CuratedBackgroundRule, Place: "test-z", Optional: true},
	})
	a.testReached = map[string]bool{}
	a.testReachAt = map[string]int{}

	px := &recordingReusableExactProxy{}
	if err := a.serveWorkerExactly(px); err != nil {
		t.Fatalf("serveWorkerExactly: %v", err)
	}
	if !px.usedReus {
		t.Fatalf("expected ServeExactWorkerReusable to be called when curated-background entries are reachable")
	}
	if want := []string{"plain-worker", "curated-bg-1"}; !reflect.DeepEqual(px.names, want) {
		t.Fatalf("reachable names = %v, want %v", px.names, want)
	}
	if want := []string{"curated-bg-1"}; !reflect.DeepEqual(px.reusable, want) {
		t.Fatalf("reusable names = %v, want %v", px.reusable, want)
	}
}
