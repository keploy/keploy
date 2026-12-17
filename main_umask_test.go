package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// TestMainDoesNotCallSetUmask guards against reintroducing a process-wide
// umask(0) in main.go. Keploy must inherit the caller's umask rather than
// clearing it globally.
func TestMainDoesNotCallSetUmask(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if sel.Sel.Name == "SetUmask" || sel.Sel.Name == "Umask" {
			t.Errorf("%s: main.go must not modify the process umask (%s)", fset.Position(call.Pos()), sel.Sel.Name)
		}
		return true
	})
}
