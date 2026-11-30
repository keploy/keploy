package proxy

import "go.keploy.io/server/v3/pkg/models"

// SetBackgroundMissClassifier installs an optional classifier consulted by
// sendMockNotFoundErrorFrom for misses not already marked Background (nor an
// answered call, trailing call, unowned recording, open-test extra call, or
// empty no-request close). Passing nil clears the classifier. Safe for
// concurrent calls.
func (p *Proxy) SetBackgroundMissClassifier(fn func(*models.MockMismatchReport) bool) {
	if p == nil {
		return
	}
	if fn == nil {
		p.bgMissClassifier.Store(nil)
		return
	}
	p.bgMissClassifier.Store(&fn)
}

func (p *Proxy) classifyDeclaredBackground(r *models.MockMismatchReport) bool {
	if p == nil || r == nil {
		return false
	}
	fp := p.bgMissClassifier.Load()
	if fp == nil || *fp == nil {
		return false
	}
	return (*fp)(r)
}
