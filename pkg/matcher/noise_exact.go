package matcher

import (
	"slices"
	"strings"
)

const ExactKeyPrefix = "\x00."

// ExactHeaderNoisePrefix is the printable, BSON- and YAML-safe prefix used in
// per-test-case TestCase.Noise maps to mark an exact-name header noise entry
// (for example "header.=x-trace-id"). Because "=" is invalid in RFC 7230 HTTP
// header names, it can never collide with a real header name, and SplitNoise
// translates it into ExactKey(name) for both HTTP and gRPC comparison without
// storing NUL bytes in persisted YAML/BSON.
const ExactHeaderNoisePrefix = "header.="

func ExactKey(path string) string {
	return ExactKeyPrefix + path
}

// ExactHeaderNoiseKey returns the persisted TestCase.Noise key for an
// exact-name header noise entry (for example "header.=x-trace-id").
func ExactHeaderNoiseKey(name string) string {
	return ExactHeaderNoisePrefix + strings.ToLower(strings.TrimSpace(name))
}

// ParseExactHeaderNoiseKey parses a persisted per-test-case exact-name header
// noise key (case-insensitive "header.=<name>") and returns the normalized
// lowercased header name. Returns ("", false) when key is not an exact header
// noise key or has an empty header name.
func ParseExactHeaderNoiseKey(key string) (name string, ok bool) {
	if len(key) <= len(ExactHeaderNoisePrefix) || !strings.EqualFold(key[:len(ExactHeaderNoisePrefix)], ExactHeaderNoisePrefix) {
		return "", false
	}
	name = strings.ToLower(strings.TrimSpace(key[len(ExactHeaderNoisePrefix):]))
	if name == "" || strings.Contains(name, "\x00") {
		return "", false
	}
	return name, true
}

func ExactPath(path string) string {
	var segs []string
	for i, s := range strings.Split(strings.ReplaceAll(path, "[]", ""), ".") {
		if s != "" && (i > 0 || s != "$") {
			segs = append(segs, s)
		}
	}
	return strings.ToLower(strings.Join(segs, "."))
}

func exactPath(key string) (string, bool) {
	rest, ok := strings.CutPrefix(key, ExactKeyPrefix)
	if !ok {
		return "", false
	}
	return ExactPath(rest), true
}

func exactCovers(path, entry string) bool {
	if entry == "" {
		return false
	}
	path = strings.TrimLeft(strings.ReplaceAll(path, "[]", ""), ".")
	return path == entry || strings.HasPrefix(path, entry+".")
}

func ExactKeyCovers(path, key string) (rank string, covers, exact bool) {
	p, ok := exactPath(key)
	if !ok {
		return "", false, false
	}
	rank, idKeys := NoiseEntryKey(p)
	at := strings.ToLower(path)
	if idKeys {
		at = CollapseIDKeys(at)
	}
	return rank, exactCovers(at, rank), true
}

func HeaderKeyCovers(name, key string) bool {
	return headerKeyCovers(strings.ToLower(name), key)
}

func headerKeyCovers(nameLower, key string) bool {
	if p, ok := strings.CutPrefix(key, ExactKeyPrefix); ok {
		return p != "" && nameLower == strings.ToLower(p)
	}
	if key == "" {
		return false
	}
	return strings.Contains(nameLower, strings.ToLower(key))
}

func HeaderNoiseEntry(name string, noise map[string][]string) (key string, patterns []string, ok bool) {
	nameLower := strings.ToLower(name)
	var keys [2]string
	var found [2]bool
	for k := range noise {
		if !headerKeyCovers(nameLower, k) {
			continue
		}
		i := 0
		if strings.HasPrefix(k, ExactKeyPrefix) {
			i = 1
		}
		if !found[i] || len(k) > len(keys[i]) || (len(k) == len(keys[i]) && k < keys[i]) {
			keys[i], found[i] = k, true
		}
	}
	other, rule := noise[keys[0]], noise[keys[1]]
	switch {
	case !found[1]:
		return keys[0], other, found[0]
	case !found[0], len(rule) == 0 && len(other) > 0:
		return keys[1], rule, true
	case len(other) == 0:
		return keys[0], other, true
	}
	return keys[0], append(slices.Clip(other), rule...), true
}

func eitherEntry(rule *noiseEntry, other noiseEntry) noiseEntry {
	if rule == nil || len(other.regexps) == 0 && !other.typeStrict {
		return other
	}
	if len(rule.regexps) == 0 && (!rule.typeStrict || len(other.regexps) > 0) {
		return *rule
	}
	if len(other.regexps) == 0 {
		return other
	}
	other.regexps = append(slices.Clip(other.regexps), rule.regexps...)
	return other
}
