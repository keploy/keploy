//go:build linux

package linux

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

// TestCase43_ProvenMonitorsStayOffInProduction verifies SELF-REVIEW.md #7 and
// Case 43: provenMonitorsEnabled defaults to false, is never assigned anywhere
// in non-test production code, and every one of the three non-matching monitors
// (udpwatch, unixconn, readywatch) plus shrinkUnswitchedMaps checks it.
func TestCase43_ProvenMonitorsStayOffInProduction(t *testing.T) {
	if provenMonitorsEnabled {
		t.Fatal("provenMonitorsEnabled must default to false in production")
	}

	requiredReaders := map[string]bool{
		"shrinkUnswitchedMaps": false,
		"startProvenUDP":       false,
		"startUnixConn":        false,
		"startProvenReady":     false,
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
						if id, ok := lhs.(*ast.Ident); ok && id.Name == "provenMonitorsEnabled" {
							pos := fset.Position(node.Pos())
							t.Errorf("production code must never assign provenMonitorsEnabled (%s:%d)", pos.Filename, pos.Line)
						}
					}
				case *ast.Ident:
					if node.Name == "provenMonitorsEnabled" {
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
			t.Errorf("expected %s to gate on provenMonitorsEnabled", fnName)
		}
	}
}
