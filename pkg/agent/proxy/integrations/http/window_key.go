package http

import (
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

const httpWindowGroupPrefix = "http\x00"

func init() {
	pathIndex.WindowGroup = httpPathKeyToWindowGroup
	requestIndex.WindowGroup = httpRequestKeyToWindowGroup
	integrations.RegisterWindowKeyExtractor(models.HTTP, httpWindowGroupKey)
}

// httpWindowGroupKey assigns every evictable HTTP/1.x mock to the coarsest
// keyed-lookup group (method + id-masked path, leading slash normalized) so
// admitting or evicting a group always moves the entire exactGroup / path /
// id-masked cursor cohort whole. Mocks that rely on unkeyed variable/learned-URL
// or open-at-stop scans stay pinned (ok=false).
func httpWindowGroupKey(m *models.Mock) (string, bool) {
	if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
		return "", false
	}
	if hasVariables(m) || learnsURL(m) {
		return "", false
	}
	if isOpenAtStop(m) {
		return "", false
	}
	method, path, ok := indexedRequest(m)
	if !ok || method == "" {
		return "", false
	}
	return httpWindowGroupForMethodPath(method, path), true
}

func httpWindowGroupForMethodPath(method, path string) string {
	return httpWindowGroupPrefix + idKey(method, strings.TrimPrefix(path, "/"))
}

// httpPathKeyToWindowGroup maps pathIndex keys ("p<METHOD> <path>" or
// "i<METHOD> <idMaskedPath>") to the canonical HTTP/1.x window group.
func httpPathKeyToWindowGroup(key string) (models.Kind, string, bool) {
	if len(key) < 3 {
		return "", "", false
	}
	prefix := key[0]
	if prefix != 'p' && prefix != 'i' {
		return "", "", false
	}
	rest := key[1:]
	sp := strings.IndexByte(rest, ' ')
	if sp <= 0 {
		return "", "", false
	}
	method, path := rest[:sp], rest[sp+1:]
	if prefix == 'i' {
		return models.HTTP, httpWindowGroupPrefix + "i" + method + " " + strings.TrimPrefix(path, "/"), true
	}
	return models.HTTP, httpWindowGroupForMethodPath(method, path), true
}

// httpRequestKeyToWindowGroup maps requestIndex keys
// ("<METHOD> <path>\x00<8-byte-hash>") to the canonical HTTP/1.x window group.
func httpRequestKeyToWindowGroup(key string) (models.Kind, string, bool) {
	if len(key) <= 9 || key[len(key)-9] != 0 {
		return "", "", false
	}
	head := key[:len(key)-9]
	sp := strings.IndexByte(head, ' ')
	if sp <= 0 {
		return "", "", false
	}
	return models.HTTP, httpWindowGroupForMethodPath(head[:sp], head[sp+1:]), true
}

// httpStrictKeyToWindowGroup maps strictKeyIndexOf path/body keys (when no URL
// noise is configured) to the canonical HTTP/1.x window group.
func httpStrictKeyToWindowGroup(key string) (models.Kind, string, bool) {
	if len(key) < 3 {
		return "", "", false
	}
	var head string
	switch key[0] {
	case 's', 'u':
		head = key[1:]
	case 'b':
		if len(key) <= 9 {
			return "", "", false
		}
		head = key[1 : len(key)-8]
	default:
		return "", "", false
	}
	sp := strings.IndexByte(head, ' ')
	if sp <= 0 {
		return "", "", false
	}
	// strictKey already trimmed one leading "/" from path; avoid trimming a
	// second time so rare "//v1/..." paths map to the exact same window group.
	return models.HTTP, httpWindowGroupPrefix + idKey(head[:sp], head[sp+1:]), true
}
