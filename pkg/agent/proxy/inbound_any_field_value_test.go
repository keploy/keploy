package proxy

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

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestInboundOrigin_HasAnyInboundFieldValue_ShippedProxyPath verifies the full
// shipped proxy path (applyInboundTestRequest -> buildInboundTestRequestKnownSet
// -> MockManager.SetInboundOrigin -> integrations.InboundOriginOf ->
// HasAnyInboundFieldValue) across HTTP query/JSON/path/headers and gRPC
// protoscope requests, while confirming ordinary matching (FromOutside and
// HasInboundFieldValue) stays completely unchanged.
func TestInboundOrigin_HasAnyInboundFieldValue_ShippedProxyPath(t *testing.T) {
	t.Run("http_query_json_header_and_path_end_to_end", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)

		req := &models.TestRequest{
			Test: "test-trip-1",
			Parts: []models.TestRequestPart{
				{Name: "url", Recorded: "/v1/cities/BLR?from=Goa&to=Leh", Sent: "/v1/cities/BLR?from=Goa&to=Leh"},
				{Name: "header.X-Region", Recorded: "IN", Sent: "IN"},
				{Name: "body", Recorded: `{"note":"celebrate","tier":3}`, Sent: `{"note":"celebrate","tier":3}`},
			},
		}
		applyInboundTestRequest(mm, req)

		inb, unread := integrations.InboundOriginOf(mm)
		if unread || inb == nil {
			t.Fatalf("InboundOriginOf = (%v, %v), want non-nil and unread=false", inb, unread)
		}
		// Learning veto catches values under ANY unrelated column (e.g. to=Leh -> dest_city).
		for _, want := range []string{"BLR", "Goa", "Leh", "IN", "3", "celebrate"} {
			if !inb.HasAnyInboundFieldValue(want) {
				t.Fatalf("HasAnyInboundFieldValue(%q) = false, want true", want)
			}
		}
		// Sub-words (< 6 chars) and absent values stay false.
		for _, absent := range []string{"rat", "ebr", "Le", "Go", "Del", "99"} {
			if inb.HasAnyInboundFieldValue(absent) {
				t.Fatalf("HasAnyInboundFieldValue(%q) = true, want false", absent)
			}
		}
		// Ordinary matching behavior is unchanged: short scalars stay out of
		// FromOutside and HasInboundFieldValue remains field-name-scoped.
		for _, short := range []string{"BLR", "Goa", "Leh", "3"} {
			if inb.FromOutside(short) {
				t.Fatalf("FromOutside(%q) = true, want false (ordinary matching unchanged)", short)
			}
		}
		if inb.HasInboundFieldValue("dest_city", "Leh") || inb.HasInboundFieldValue("from", "Leh") {
			t.Fatal("HasInboundFieldValue must remain scoped to matching field name")
		}
		if !inb.HasInboundFieldValue("to", "Leh") {
			t.Fatal("HasInboundFieldValue(to, Leh) = false, want true")
		}
	})

	t.Run("grpc_protoscope_request_end_to_end", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)

		req := &models.TestRequest{
			Test: "test-grpc-1",
			Parts: []models.TestRequestPart{
				{Name: "header.:path", Recorded: "/trips.TripService/Book", Sent: "/trips.TripService/Book"},
				{Name: "body", Recorded: "1: 42\n2: {\"Leh\"}\n3: 8307i32\n", Sent: "1: 42\n2: {\"Leh\"}\n3: 8307i32\n"},
			},
		}
		applyInboundTestRequest(mm, req)

		inb, unread := integrations.InboundOriginOf(mm)
		if unread || inb == nil {
			t.Fatalf("InboundOriginOf = (%v, %v), want non-nil and unread=false", inb, unread)
		}
		for _, want := range []string{"42", "Leh", "8307"} {
			if !inb.HasAnyInboundFieldValue(want) {
				t.Fatalf("gRPC HasAnyInboundFieldValue(%q) = false, want true", want)
			}
		}
		for _, absent := range []string{"99", "Del", "Le", "1", "2", "3"} {
			if inb.HasAnyInboundFieldValue(absent) {
				t.Fatalf("gRPC HasAnyInboundFieldValue(%q) = true, want false", absent)
			}
		}
	})
}

// allowedHasAnyInboundFieldValueCallers names the exact (relative-file, function)
// pairs under pkg/agent/proxy that are permitted to reference
// HasAnyInboundFieldValue. Entries must either run strictly under
// --mock-noise-detection learning or act solely as a refusal veto (never
// loosening ordinary strict matching).
var allowedHasAnyInboundFieldValueCallers = map[string]map[string]bool{
	"integrations/http/strict_noise_detect.go": {
		"isBlockedLearnScalar": true,
	},
	"integrations/mysql/replayer/autolearn_strict.go": {
		"autoLearnLiveValueKnown": true,
	},
	"integrations/mysql/replayer/sole_own_write.go": {
		"mysqlSoleWriteValueKnownFromOrigin": true,
	},
	"integrations/mocknoise/learn_guard.go": {
		"isStep1KnownOrigin": true,
	},
}

// findHasAnyInboundFieldValueCallers scans non-test Go files under rootDir and
// reports every selector or interface reference to HasAnyInboundFieldValue
// outside the explicit (relative-file, enclosing-function) allowlist.
// The method declaration on KnownSet itself is an ast.FuncDecl and is allowed.
func findHasAnyInboundFieldValueCallers(rootDir string, allowed map[string]map[string]bool) ([]string, error) {
	fset := token.NewFileSet()
	var hits []string
	err := filepath.WalkDir(rootDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, relErr := filepath.Rel(rootDir, path)
		if relErr != nil {
			return relErr
		}
		relSlash := filepath.ToSlash(rel)
		file, parseErr := parser.ParseFile(fset, path, nil, 0)
		if parseErr != nil {
			return parseErr
		}
		checkNode := func(root ast.Node, fnName string) {
			ast.Inspect(root, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.SelectorExpr:
					if node.Sel != nil && node.Sel.Name == "HasAnyInboundFieldValue" {
						if fnName != "" && allowed[relSlash][fnName] {
							return true
						}
						pos := fset.Position(node.Pos())
						hits = append(hits, fmt.Sprintf("%s (%s)", pos.String(), fnName))
					}
				case *ast.InterfaceType:
					if node.Methods != nil {
						for _, field := range node.Methods.List {
							for _, name := range field.Names {
								if name.Name == "HasAnyInboundFieldValue" {
									if fnName != "" && allowed[relSlash][fnName] {
										continue
									}
									pos := fset.Position(name.Pos())
									hits = append(hits, fmt.Sprintf("%s (%s)", pos.String(), fnName))
								}
							}
						}
					}
				}
				return true
			})
		}
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok {
				checkNode(fn, fn.Name.Name)
			} else {
				checkNode(decl, "")
			}
		}
		return nil
	})
	return hits, err
}

// TestHasAnyInboundFieldValue_NoOrdinaryMatchingCallers enforces the contract
// that ordinary strict matching never calls HasAnyInboundFieldValue (only the
// explicitly allowlisted learning functions under --mock-noise-detection may).
func TestHasAnyInboundFieldValue_NoOrdinaryMatchingCallers(t *testing.T) {
	hits, err := findHasAnyInboundFieldValueCallers(".", allowedHasAnyInboundFieldValueCallers)
	if err != nil {
		t.Fatalf("scan pkg/agent/proxy: %v", err)
	}
	if len(hits) > 0 {
		t.Fatalf("ordinary matching must not call HasAnyInboundFieldValue; found disallowed callers: %v", hits)
	}

	// Counter-check 1: a caller added to an ordinary non-test file is caught.
	tmp := t.TempDir()
	badFile := filepath.Join(tmp, "ordinary_matcher.go")
	badSrc := "package tmp\nfunc f(ks interface{ HasAnyInboundFieldValue(string) bool }) bool { return ks.HasAnyInboundFieldValue(\"Leh\") }\n"
	if err := os.WriteFile(badFile, []byte(badSrc), 0o600); err != nil {
		t.Fatalf("write synthetic caller: %v", err)
	}
	badHits, err := findHasAnyInboundFieldValueCallers(tmp, allowedHasAnyInboundFieldValueCallers)
	if err != nil {
		t.Fatalf("scan synthetic caller: %v", err)
	}
	if len(badHits) == 0 {
		t.Fatal("guard failed to detect synthetic HasAnyInboundFieldValue caller")
	}

	// Counter-check 2: a caller in an allowlisted file path but a DIFFERENT
	// function is still caught (allowlist enforces both file AND function).
	tmp2 := t.TempDir()
	sameFileDir := filepath.Join(tmp2, "integrations", "http")
	if err := os.MkdirAll(sameFileDir, 0o755); err != nil {
		t.Fatalf("mkdir synthetic allowlisted dir: %v", err)
	}
	sameFile := filepath.Join(sameFileDir, "strict_noise_detect.go")
	sameFileSrc := "package http\nfunc ordinaryMatchHelper(ks interface{ HasAnyInboundFieldValue(string) bool }) bool { return ks.HasAnyInboundFieldValue(\"Leh\") }\n"
	if err := os.WriteFile(sameFile, []byte(sameFileSrc), 0o600); err != nil {
		t.Fatalf("write synthetic same-file caller: %v", err)
	}
	sameFileHits, err := findHasAnyInboundFieldValueCallers(tmp2, allowedHasAnyInboundFieldValueCallers)
	if err != nil {
		t.Fatalf("scan synthetic same-file caller: %v", err)
	}
	if len(sameFileHits) == 0 {
		t.Fatal("guard failed to detect disallowed function inside allowlisted file")
	}
}
