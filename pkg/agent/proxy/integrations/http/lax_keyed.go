package http

import (
	"strings"

	"go.keploy.io/server/v3/pkg/models"
)

// indexedRequest is the method and recorded path of m, an HTTP recording.
func indexedRequest(m *models.Mock) (string, string, bool) {
	if m == nil || m.Kind != models.Kind(models.HTTP) || m.Spec.HTTPReq == nil {
		return "", "", false
	}
	path, ok := recordedURLPath(m.Spec.HTTPReq.URL)
	return string(m.Spec.HTTPReq.Method), path, ok
}

// pathKey is the key of a request by its method and path.
func pathKey(method, path string) string {
	return "p" + method + " " + path
}

// idKey is the key of a request by its method and its path with each segment
// that looks like an id (urlSegmentTypeClass) written as its class.
func idKey(method, path string) string {
	var b strings.Builder
	b.Grow(len(method) + len(path) + 2)
	b.WriteString("i")
	b.WriteString(method)
	b.WriteByte(' ')
	for i, seg := range strings.Split(path, "/") {
		if i > 0 {
			b.WriteByte('/')
		}
		if c := urlSegmentTypeClass(seg); c != "" {
			b.WriteByte(0)
			b.WriteString(c)
			continue
		}
		b.WriteString(seg)
	}
	return b.String()
}

const noiseIndexesCap = 16
