package replay

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
)

// TestEveryResolveTestOutcomeCallerThreadsStrictFailure guards that no call
// site in pkg/service/replay hardcodes strictFailure=true instead of threading
// r.strictFailure() (SELF-REVIEW rule #7).
func TestEveryResolveTestOutcomeCallerThreadsStrictFailure(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	fset := token.NewFileSet()
	calls := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(".", name), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			ce, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			id, ok := ce.Fun.(*ast.Ident)
			if !ok || id.Name != "resolveTestOutcome" {
				return true
			}
			calls++
			if len(ce.Args) != 5 {
				t.Errorf("%s: resolveTestOutcome has %d args, want 5", fset.Position(ce.Pos()), len(ce.Args))
				return true
			}
			if argID, isIdent := ce.Args[4].(*ast.Ident); isIdent && argID.Name == "true" {
				t.Errorf("%s: resolveTestOutcome hardcodes strictFailure=true instead of threading r.strictFailure()", fset.Position(ce.Pos()))
			}
			return true
		})
	}
	if calls == 0 {
		t.Fatal("expected at least one production caller of resolveTestOutcome in pkg/service/replay")
	}
}

func TestStrictFailureDefaultFalseDemotesObsoleteAndTrueFails(t *testing.T) {
	cfgDefault := config.New()
	if cfgDefault.Test.StrictFailure {
		t.Fatal("config.New().Test.StrictFailure must default to false as in v3.13.23")
	}
	if cfgDefault.Test.CompareAll {
		t.Fatal("config.New().Test.CompareAll must default to false as in v3.13.23")
	}
	r := &Replayer{config: cfgDefault}
	if r.strictFailure() {
		t.Fatal("r.strictFailure() must be false by default")
	}
	outDefault := resolveTestOutcome(false, true, false, false, r.strictFailure())
	if outDefault.Status != models.TestStatusObsolete || outDefault.FailsTestSet {
		t.Fatalf("default strictFailure=false: got (%s, failsSet=%v), want (OBSOLETE, false)", outDefault.Status, outDefault.FailsTestSet)
	}
	r.config.Test.StrictFailure = true
	outStrict := resolveTestOutcome(false, true, false, false, r.strictFailure())
	if outStrict.Status != models.TestStatusFailed || !outStrict.FailsTestSet {
		t.Fatalf("strictFailure=true: got (%s, failsSet=%v), want (FAILED, true)", outStrict.Status, outStrict.FailsTestSet)
	}
}
