package http

import "strings"

// quoteMetaBytes are the bytes regexp.QuoteMeta escapes.
const quoteMetaBytes = `\.+*?()|[]{}^$`

// redactedURLLiterals holds the exact non-empty literal values extracted from
// anchored, quoted Mock.Noise entries (^QuoteMeta(v)$). Any non-literal regex
// pattern (such as "", ".*", ".", "^$", or invalid syntax) is ignored so URL
// query-value and path-segment matching fails closed on malformed noise.
type redactedURLLiterals map[string]struct{}

func newRedactedURLLiterals(noise []string) redactedURLLiterals {
	if len(noise) == 0 {
		return nil
	}
	var out redactedURLLiterals
	for _, n := range noise {
		if v, ok := quotedNoiseLiteral(n); ok && v != "" {
			if out == nil {
				out = make(redactedURLLiterals, len(noise))
			}
			out[v] = struct{}{}
		}
	}
	return out
}

func (r redactedURLLiterals) has(val string) bool {
	if len(r) == 0 || val == "" {
		return false
	}
	_, ok := r[val]
	return ok
}

// quotedNoiseLiteral parses an anchored, regexp.QuoteMeta-escaped literal
// (^value$) and returns its unescaped string. Any other regex pattern returns
// ok=false.
func quotedNoiseLiteral(p string) (string, bool) {
	if len(p) < 2 || p[0] != '^' || p[len(p)-1] != '$' {
		return "", false
	}
	p = p[1 : len(p)-1]
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case c == '\\':
			if i+1 == len(p) || !strings.ContainsRune(quoteMetaBytes, rune(p[i+1])) {
				return "", false
			}
			i++
			b.WriteByte(p[i])
		case strings.ContainsRune(quoteMetaBytes, rune(c)):
			return "", false
		default:
			b.WriteByte(c)
		}
	}
	return b.String(), true
}
