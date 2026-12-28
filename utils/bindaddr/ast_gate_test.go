package bindaddr

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var forbiddenSelectors = map[string]map[string]bool{
	"net": {
		"Listen":       true,
		"ListenTCP":    true,
		"ListenUDP":    true,
		"ListenPacket": true,
		"ListenIP":     true,
		"ListenConfig": true,
	},
	"go.keploy.io/server/v3/utils/plaintcp": {
		"Listen": true,
		"Config": true,
	},
	"net/http": {
		"ListenAndServe":    true,
		"ListenAndServeTLS": true,
	},
	"crypto/tls": {
		"Listen": true,
	},
	"syscall": {
		"Bind": true,
	},
	"golang.org/x/sys/unix": {
		"Bind": true,
	},
	"golang.org/x/sys/windows": {
		"Bind": true,
	},
}

// netlinkBindAllowlist names the only non-bindaddr files allowed to call
// unix.Bind, and ONLY for AF_NETLINK sockets (never IPv4/IPv6).
var netlinkBindAllowlist = map[string]bool{
	"pkg/agent/proxy/util/tcp_ends_linux.go":      true,
	"pkg/agent/hooks/linux/netlink_test_linux.go": true,
}

func checkBindPolicyAST(repoRoot string) ([]string, error) {
	var violations []string
	fset := token.NewFileSet()
	err := filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(repoRoot, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			switch rel {
			case ".git", "vendor", "utils/bindaddr", "utils/plaintcp", "internal/testnet", "tests", ".github":
				return filepath.SkipDir
			}
			// Skip nested git repos or separate Go modules checked out inside
			// the workspace by CI jobs (e.g. samples-go, samples-java).
			if rel != "." {
				if _, err := os.Stat(filepath.Join(path, ".git")); err == nil {
					return filepath.SkipDir
				}
				if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return fmt.Errorf("parse %s: %w", rel, err)
		}
		violations = append(violations, checkFileAST(fset, rel, file)...)
		return nil
	})
	return violations, err
}

func checkFileAST(fset *token.FileSet, rel string, file *ast.File) []string {
	var violations []string
	imports := make(map[string]string) // local ident -> import path
	for _, imp := range file.Imports {
		impPath := strings.Trim(imp.Path.Value, `"`)
		if _, tracked := forbiddenSelectors[impPath]; !tracked {
			continue
		}
		var local string
		if imp.Name != nil {
			if imp.Name.Name == "_" {
				continue
			}
			if imp.Name.Name == "." {
				pos := fset.Position(imp.Pos())
				violations = append(violations, fmt.Sprintf("%s:%d: forbidden dot-import of %s (bypasses bind-policy AST gate; route through utils/bindaddr)", rel, pos.Line, impPath))
				continue
			}
			local = imp.Name.Name
		} else {
			parts := strings.Split(impPath, "/")
			local = parts[len(parts)-1]
		}
		imports[local] = impPath
	}
	if len(imports) == 0 {
		return violations
	}
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		ident, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		impPath, ok := imports[ident.Name]
		if !ok {
			return true
		}
		if !forbiddenSelectors[impPath][sel.Sel.Name] {
			return true
		}
		if impPath == "golang.org/x/sys/unix" && sel.Sel.Name == "Bind" && netlinkBindAllowlist[rel] {
			return true
		}
		pos := fset.Position(sel.Pos())
		violations = append(violations, fmt.Sprintf("%s:%d: forbidden direct socket bind/listen reference %s.%s (route through utils/bindaddr)", rel, pos.Line, impPath, sel.Sel.Name))
		return true
	})
	return violations
}

func findRepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not locate repository root (go.mod)")
		}
		dir = parent
	}
}

func TestNoDirectWildcardOrRawListenOutsideBindaddr(t *testing.T) {
	root := findRepoRoot(t)
	violations, err := checkBindPolicyAST(root)
	if err != nil {
		t.Fatalf("AST bind-policy scan failed: %v", err)
	}
	if len(violations) > 0 {
		t.Fatalf("direct socket bind/listen references outside utils/bindaddr:\n- %s", strings.Join(violations, "\n- "))
	}
}

func TestBindPolicyASTGateRejectsAllDirectPatterns(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{"net.Listen call", "package p\nimport \"net\"\nfunc f(){ _, _ = net.Listen(\"tcp\", \":80\") }\n"},
		{"net.ListenPacket func value", "package p\nimport \"net\"\nvar fn = net.ListenPacket\n"},
		{"net.ListenConfig struct", "package p\nimport \"net\"\nvar lc net.ListenConfig\n"},
		{"aliased plaintcp.Listen", "package p\nimport pt \"go.keploy.io/server/v3/utils/plaintcp\"\nvar fn = pt.Listen\n"},
		{"http.ListenAndServe", "package p\nimport \"net/http\"\nfunc f(){ _ = http.ListenAndServe(\":80\", nil) }\n"},
		{"syscall.Bind", "package p\nimport \"syscall\"\nfunc f(){ _ = syscall.Bind(0, nil) }\n"},
		{"dot-import net", "package p\nimport . \"net\"\nfunc f(){ _, _ = Listen(\"tcp\", \":80\") }\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			if err := os.WriteFile(filepath.Join(tmp, "bad.go"), []byte(tc.src), 0o644); err != nil {
				t.Fatal(err)
			}
			v, err := checkBindPolicyAST(tmp)
			if err != nil {
				t.Fatal(err)
			}
			if len(v) == 0 {
				t.Fatalf("AST gate unexpectedly allowed %s", tc.name)
			}
		})
	}
}
