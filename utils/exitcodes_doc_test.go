package utils

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strconv"
	"strings"
	"testing"
)

// TestExitCodesDocumented guards docs/reference/exit-codes.md against
// the constants in exitcodes.go: every Keploy-assigned code must have
// a table row, and every numeric row must be a code Keploy assigns.
// Adding a constant without documenting it (or documenting a code
// that no longer exists) fails here. The non-numeric rows (the
// propagated runner code and 128+N signal stops) are checked by
// token, since they are ranges, not constants.
func TestExitCodesDocumented(t *testing.T) {
	raw, err := os.ReadFile("../docs/reference/exit-codes.md")
	if err != nil {
		t.Fatalf("read exit-codes doc: %v", err)
	}
	doc := string(raw)

	documented := map[int]bool{}
	for _, line := range strings.Split(doc, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "|") {
			continue
		}
		cells := strings.Split(line, "|")
		if len(cells) < 3 {
			continue
		}
		first := strings.Trim(strings.TrimSpace(cells[1]), "` ")
		if code, err := strconv.Atoi(first); err == nil {
			documented[code] = true
		}
	}

	// The assigned inventory is derived from the constant declarations
	// in exitcodes.go itself, parsed with go/parser (not regex, which
	// a trailing comment or explicit type would silently slip past):
	// a newly assigned constant that nobody documents fails here by
	// construction, and a declaration form this parser cannot read
	// as a plain integer literal fails loudly instead of being
	// skipped. The exact counted total is asserted so a missed
	// match cannot go green — bump wantExitConstants deliberately
	// when adding a code.
	const wantExitConstants = 5
	assigned := map[int]string{0: "success"}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "exitcodes.go", nil, 0)
	if err != nil {
		t.Fatalf("parse exitcodes.go: %v", err)
	}
	parsed := 0
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if !strings.HasPrefix(name.Name, "Exit") {
					continue
				}
				if i >= len(vs.Values) {
					t.Fatalf("exit constant %s has no value to read", name.Name)
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.INT {
					t.Fatalf("exit constant %s is not a plain integer literal (%T); teach this test to read it or restore the literal form", name.Name, vs.Values[i])
				}
				code, err := strconv.ParseInt(lit.Value, 0, 64)
				if err != nil {
					t.Fatalf("parse exit code for %s: %v", name.Name, err)
				}
				assigned[int(code)] = name.Name
				parsed++
			}
		}
	}
	if parsed != wantExitConstants {
		t.Fatalf("parsed %d exit constants from exitcodes.go, want exactly %d (bump wantExitConstants deliberately when adding a code)", parsed, wantExitConstants)
	}
	for code, name := range assigned {
		if !documented[code] {
			t.Errorf("exit code %d (%s) has no row in docs/reference/exit-codes.md", code, name)
		}
	}
	for code := range documented {
		if _, ok := assigned[code]; !ok {
			t.Errorf("docs/reference/exit-codes.md documents code %d, which keploy does not assign", code)
		}
	}

	for _, token := range []string{"`<runner>`", "`128+N`"} {
		if !strings.Contains(doc, token) {
			t.Errorf("exit-codes doc must document the %s row", token)
		}
	}
}
