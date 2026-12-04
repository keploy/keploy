package replayer

import (
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
)

// RedactedValueEqualFunc reports whether a live scalar value redacts to a
// recorded placeholder value. Nil by default in open-source builds.
type RedactedValueEqualFunc func(live, recorded string) bool

var redactedValueEqualFn atomic.Pointer[RedactedValueEqualFunc]

// SetRedactedValueEqual installs an optional hook that compares a live scalar
// parameter or SQL literal against a recorded redacted placeholder. Passing nil
// clears the hook.
func SetRedactedValueEqual(fn RedactedValueEqualFunc) {
	if fn == nil {
		redactedValueEqualFn.Store(nil)
		return
	}
	redactedValueEqualFn.Store(&fn)
}

func getRedactedValueEqual() RedactedValueEqualFunc {
	p := redactedValueEqualFn.Load()
	if p == nil {
		return nil
	}
	return *p
}

func redactedValueEqual(live, recorded string) bool {
	fn := getRedactedValueEqual()
	if fn == nil {
		return false
	}
	return fn(live, recorded)
}

// dropRedactedValueMatches removes drifted leaf paths from drift when the
// optional redacted-value hook confirms that the live scalar value redacts to
// the recorded scalar value at that exact path.
func dropRedactedValueMatches(drift map[string][]string, recorded, live *mocknoise.JSONBody) map[string][]string {
	fn := getRedactedValueEqual()
	if fn == nil || len(drift) == 0 || recorded == nil || live == nil {
		return drift
	}
	var recDoc, liveDoc any
	if err := json.Unmarshal(recorded.Raw(), &recDoc); err != nil {
		return drift
	}
	if err := json.Unmarshal(live.Raw(), &liveDoc); err != nil {
		return drift
	}
	filtered := make(map[string][]string, len(drift))
	removed := false
	for path, vals := range drift {
		recLeaf, rok := lookupJSONScalar(recDoc, path)
		liveLeaf, lok := lookupJSONScalar(liveDoc, path)
		if rok && lok && redactedScalarMatches(fn, liveLeaf, recLeaf) {
			removed = true
			continue
		}
		filtered[path] = vals
	}
	if !removed {
		return drift
	}
	return filtered
}

func redactedScalarMatches(fn RedactedValueEqualFunc, liveLeaf, recLeaf string) bool {
	if fn(liveLeaf, recLeaf) {
		return true
	}
	// []byte parameters in MySQL StmtExecutePacket marshal as standard base64
	// strings inside the canonical JSON body.
	if lb, err1 := base64.StdEncoding.DecodeString(liveLeaf); err1 == nil && utf8.Valid(lb) {
		if rb, err2 := base64.StdEncoding.DecodeString(recLeaf); err2 == nil && utf8.Valid(rb) {
			if fn(string(lb), string(rb)) {
				return true
			}
		}
	}
	return false
}

func lookupJSONScalar(doc any, dottedPath string) (string, bool) {
	p := strings.TrimPrefix(dottedPath, "body.")
	if p == "" || doc == nil {
		return "", false
	}
	cur := doc
	for _, seg := range strings.Split(p, ".") {
		switch node := cur.(type) {
		case map[string]any:
			next, ok := node[seg]
			if !ok {
				return "", false
			}
			cur = next
		case []any:
			idx, err := strconv.Atoi(seg)
			if err != nil || idx < 0 || idx >= len(node) {
				return "", false
			}
			cur = node[idx]
		default:
			return "", false
		}
	}
	switch v := cur.(type) {
	case string:
		return v, true
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), true
	default:
		return "", false
	}
}
