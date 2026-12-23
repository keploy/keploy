package replay

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func enableProvenReadinessForTest(t *testing.T) {
	t.Helper()
	orig := provenReadinessEnabled
	provenReadinessEnabled = true
	t.Cleanup(func() { provenReadinessEnabled = orig })
}

// TestCase43_ReadinessUsesWaitForAppReadyByDefault verifies Case 43:
// production readiness uses v3.13.23's waitForAppReadyStatus without calling
// readywatch on the agent, markReadiness is a no-op, waitsForApp skips warm
// post-first sets, and provenReadinessEnabled is never mutated in non-test code.
func TestCase43_ReadinessUsesWaitForAppReadyByDefault(t *testing.T) {
	if provenReadinessEnabled {
		t.Fatal("provenReadinessEnabled must default to false in production")
	}
	if waitsForApp(true, false) {
		t.Fatal("waitsForApp(serveTest=true, firstSet=false) = true, want false")
	}
	if !waitsForApp(true, true) || !waitsForApp(false, false) {
		t.Fatal("waitsForApp must remain true on firstSet or fresh starts")
	}

	a := &fakeAgent{answers: []models.AppReadiness{{}}}
	r := &Replayer{logger: zap.NewNop(), config: testCfg(), instrumentation: readyInstr{fakeAgent: a}}
	r.markReadiness(context.Background())
	if a.count() != 0 || r.readySince != nil || r.readySinceErr != "" {
		t.Fatalf("markReadiness must not query agent while readywatch is off: calls=%d since=%v err=%q",
			a.count(), r.readySince, r.readySinceErr)
	}
	if ready, why := r.appReady(context.Background(), nil, "test-set-0", false, false); !ready || why != "" {
		t.Fatalf("appReady(not started) = (%v, %q), want (true, \"\")", ready, why)
	}

	// SELF-REVIEW.md #7: AST inventory ensuring provenReadinessEnabled is never
	// assigned in production code and all three readiness entry points check it.
	requiredReaders := map[string]bool{
		"appReady":      false,
		"markReadiness": false,
		"waitsForApp":   false,
	}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	fset := token.NewFileSet()
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("ParseFile(%s): %v", name, err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.AssignStmt:
					for _, lhs := range node.Lhs {
						if id, ok := lhs.(*ast.Ident); ok && id.Name == "provenReadinessEnabled" {
							pos := fset.Position(node.Pos())
							t.Errorf("production code must never assign provenReadinessEnabled (%s:%d)", pos.Filename, pos.Line)
						}
					}
				case *ast.Ident:
					if node.Name == "provenReadinessEnabled" {
						if _, watched := requiredReaders[fn.Name.Name]; watched {
							requiredReaders[fn.Name.Name] = true
						}
					}
				}
				return true
			})
		}
	}
	for fnName, seen := range requiredReaders {
		if !seen {
			t.Errorf("expected %s to gate on provenReadinessEnabled", fnName)
		}
	}
}
