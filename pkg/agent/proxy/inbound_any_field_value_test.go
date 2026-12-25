package proxy

import (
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

// findHasAnyInboundFieldValueCallers scans non-test Go files under rootDir and
// reports every selector or interface reference to HasAnyInboundFieldValue.
// The method declaration on KnownSet itself is an ast.FuncDecl and is allowed.
func findHasAnyInboundFieldValueCallers(rootDir string) ([]string, error) {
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
		file, parseErr := parser.ParseFile(fset, path, nil, 0)
		if parseErr != nil {
			return parseErr
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.SelectorExpr:
				if node.Sel != nil && node.Sel.Name == "HasAnyInboundFieldValue" {
					pos := fset.Position(node.Pos())
					hits = append(hits, pos.String())
				}
			case *ast.InterfaceType:
				if node.Methods != nil {
					for _, field := range node.Methods.List {
						for _, name := range field.Names {
							if name.Name == "HasAnyInboundFieldValue" {
								pos := fset.Position(name.Pos())
								hits = append(hits, pos.String())
							}
						}
					}
				}
			}
			return true
		})
		return nil
	})
	return hits, err
}

// allowedLearningHasAnyInboundFiles lists the exact learning-only files
// (--mock-noise-detection) permitted to call HasAnyInboundFieldValue.
// Ordinary strict matching must NEVER appear here.
var allowedLearningHasAnyInboundFiles = map[string]bool{
	"integrations/mysql/replayer/autolearn_strict.go": true,
}

// TestHasAnyInboundFieldValue_NoOrdinaryMatchingCallers enforces the contract
// that ordinary strict matching never calls HasAnyInboundFieldValue (only the
// learning paths under --mock-noise-detection may call it).
func TestHasAnyInboundFieldValue_NoOrdinaryMatchingCallers(t *testing.T) {
	hits, err := findHasAnyInboundFieldValueCallers(".")
	if err != nil {
		t.Fatalf("scan pkg/agent/proxy: %v", err)
	}
	var disallowed []string
	for _, h := range hits {
		filePath := h
		if idx := strings.IndexByte(h, ':'); idx >= 0 {
			filePath = filepath.ToSlash(filepath.Clean(h[:idx]))
		}
		if !allowedLearningHasAnyInboundFiles[filePath] {
			disallowed = append(disallowed, h)
		}
	}
	if len(disallowed) > 0 {
		t.Fatalf("ordinary matching must not call HasAnyInboundFieldValue; found callers: %v", disallowed)
	}

	// Verify the guard catches a caller if one is added to a non-test file.
	tmp := t.TempDir()
	badFile := filepath.Join(tmp, "ordinary_matcher.go")
	badSrc := "package tmp\nfunc f(ks interface{ HasAnyInboundFieldValue(string) bool }) bool { return ks.HasAnyInboundFieldValue(\"Leh\") }\n"
	if err := os.WriteFile(badFile, []byte(badSrc), 0o600); err != nil {
		t.Fatalf("write synthetic caller: %v", err)
	}
	badHits, err := findHasAnyInboundFieldValueCallers(tmp)
	if err != nil {
		t.Fatalf("scan synthetic caller: %v", err)
	}
	if len(badHits) == 0 {
		t.Fatal("guard failed to detect synthetic HasAnyInboundFieldValue caller")
	}
}
