package proxy

import (
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

// SetBackgroundMissClassifier installs an optional classifier consulted by
// sendMockNotFoundErrorFrom for misses not already marked Background (nor an
// answered call, trailing call, unowned recording, open-test extra call, empty
// no-request close, or a miss whose closest mock is the open test's own
// recording). The classifier returns the matching declared rule ID ("" means
// not background). Passing nil clears the classifier. Safe for concurrent
// calls.
func (p *Proxy) SetBackgroundMissClassifier(fn func(*models.MockMismatchReport) string) {
	if p == nil {
		return
	}
	if fn == nil {
		p.bgMissClassifier.Store(nil)
		return
	}
	p.bgMissClassifier.Store(&fn)
}

func (p *Proxy) classifyDeclaredBackground(r *models.MockMismatchReport) string {
	if p == nil || r == nil {
		return ""
	}
	fp := p.bgMissClassifier.Load()
	if fp == nil || *fp == nil {
		return ""
	}
	return (*fp)(r)
}

// isBackgroundMockName reports whether name is one of the set's background
// recordings (and never a recording owned by the currently open test). Used by
// sendMockNotFoundErrorFrom so a test's own drifted recording (Row A) is never
// classified as declared background, while a miss whose closest mock is a
// sibling or exhausted background recording can still be classified.
func (m *MockManager) isBackgroundMockName(name string) bool {
	if m == nil || name == "" {
		return false
	}
	if m.InBackground(name) {
		return true
	}
	if v := m.exactView(); v != nil {
		if _, own := v.index[name]; own {
			return false
		}
	}
	if in := m.background.Load(); in != nil {
		for _, list := range in.byKind {
			for _, rec := range list {
				if rec.Mock != nil && rec.Mock.Name == name {
					return !rec.Startup || !provenswitch.ExactMatching()
				}
			}
		}
	}
	return false
}
