package proxy

import (
	"fmt"
	"os"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

const (
	ExactViewVerifyEnv  = "KEPLOY_EXACT_VIEW_VERIFY"
	ExactViewVerifyFlag = "exact-view-verify"
)

// ExactViewVerifyAgentArgs returns the hidden agent flag when
// KEPLOY_EXACT_VIEW_VERIFY=1 is set in the client process environment.
func ExactViewVerifyAgentArgs() []string {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(ExactViewVerifyEnv))) {
	case "1", "true", "yes", "on":
		return []string{"--" + ExactViewVerifyFlag}
	default:
		return nil
	}
}

// exactViewVerify turns on the exact view's verify mode: each read the view
// keeps materialised (an index it built once instead of on every call) is
// recomputed the way the view computed it before it kept it, and any
// difference panics (verifyExactRead). A stale index would hand a parser a
// mock the view no longer shows, or hide one it shows: a wrong answer, or a
// false green. On in this package's rows (TestMain) and wherever
// KEPLOY_EXACT_VIEW_VERIFY=1 (CI's lanes); off in a user's run, where the
// recomputation is the cost the index saves.
//
// The switch itself is integrations.ExactViewVerify, so the parsers' kept
// reads are checked under the same one.
var exactViewVerify = &integrations.ExactViewVerify

// SetExactViewVerify turns the verify mode on or off for this process. The
// agent calls it from its --exact-view-verify flag (ExactViewVerifyFlag):
// an agent inherits no environment from the keploy that starts it (sudo drops
// it, its container is not given it), so the flag is how CI lanes reach it.
func SetExactViewVerify(on bool) { exactViewVerify.Store(on) }

// verifyExactRead panics when got, a materialised read of the exact view, is
// not want, the same read recomputed: the same mocks, by identity, in the
// same order.
func verifyExactRead(what string, want, got []*models.Mock) {
	same := len(want) == len(got)
	for i := 0; same && i < len(want); i++ {
		same = want[i] == got[i]
	}
	if same {
		return
	}
	panic(fmt.Sprintf("exact view verify: %s: the kept read gives [%s], recomputed it gives [%s]", what, verifyNames(got), verifyNames(want)))
}

func verifyNames(mocks []*models.Mock) string {
	names := make([]string, 0, len(mocks))
	for _, mk := range mocks {
		if mk == nil {
			names = append(names, "<nil>")
			continue
		}
		names = append(names, mk.Name)
	}
	return strings.Join(names, ", ")
}
