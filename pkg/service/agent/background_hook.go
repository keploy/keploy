package agent

import "go.keploy.io/server/v3/pkg/models"

type backgroundMissClassifierSetter interface {
	SetBackgroundMissClassifier(func(*models.MockMismatchReport) string)
}

// SetBackgroundMissClassifier installs an optional declared-background miss
// classifier on the agent's proxy (when the proxy supports it). The classifier
// returns the matching rule ID ("" means not background). Passing nil clears
// any active classifier.
func (a *Agent) SetBackgroundMissClassifier(fn func(*models.MockMismatchReport) string) {
	if a == nil || a.Proxy == nil {
		return
	}
	if s, ok := a.Proxy.(backgroundMissClassifierSetter); ok {
		s.SetBackgroundMissClassifier(fn)
	}
}
