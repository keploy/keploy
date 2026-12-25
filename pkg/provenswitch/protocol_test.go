package provenswitch_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/provenswitch"
)

func TestExactMatchingForTable(t *testing.T) {
	onCases := []string{
		provenswitch.ProtocolHTTP, "HTTP", "Http", "HttpFault",
		provenswitch.ProtocolGeneric, "Generic",
		provenswitch.ProtocolZooKeeper, "ZooKeeper", "zk",
		provenswitch.ProtocolAerospike, "Aerospike",
	}
	for _, p := range onCases {
		if !provenswitch.ExactMatchingFor(p) {
			t.Errorf("ExactMatchingFor(%q) = false, want true", p)
		}
	}

	offCases := []string{
		provenswitch.ProtocolMySQL, "MySQL",
		provenswitch.ProtocolPostgres, "Postgres", "PostgresV2", "PostgresV3", "postgres_v1", "postgres_v2", "postgres_v3", "PostgreSQL",
		provenswitch.ProtocolMongo, "Mongo", "MongoDB", "mongo_v1", "mongo_v2",
		provenswitch.ProtocolRedis, "Redis",
		provenswitch.ProtocolGRPC, "gRPC", "Http2", "http2", "HTTP/2", "GrpcFault", "Http2Fault",
		provenswitch.ProtocolKafka, "Kafka",
		provenswitch.ProtocolSQS, "SQS", "aws_sqs",
		provenswitch.ProtocolPulsar, "Pulsar",
		"DNS", "ConnectionFailure", "unknown", "",
	}
	for _, p := range offCases {
		if provenswitch.ExactMatchingFor(p) {
			t.Errorf("ExactMatchingFor(%q) = true, want false", p)
		}
	}

	// Verify NoteUnknownProtocol reports an unlisted kind exactly once, and
	// never reports known protocols or infrastructure kinds.
	if provenswitch.NoteUnknownProtocol(provenswitch.ProtocolHTTP) {
		t.Errorf("NoteUnknownProtocol(http) = true, want false")
	}
	if provenswitch.NoteUnknownProtocol("DNS") {
		t.Errorf("NoteUnknownProtocol(DNS) = true, want false")
	}
	if !provenswitch.NoteUnknownProtocol("SyntheticUnknownProtoX") {
		t.Errorf("first NoteUnknownProtocol(SyntheticUnknownProtoX) = false, want true")
	}
	if provenswitch.NoteUnknownProtocol("syntheticunknownprotox") {
		t.Errorf("second NoteUnknownProtocol(syntheticunknownprotox) = true, want false (must log once per kind)")
	}

	// Verify the table is constant code only: setting KEPLOY_PROVEN does not
	// turn OFF protocols on.
	t.Setenv(provenswitch.Env, "1")
	for _, p := range offCases {
		if provenswitch.ExactMatchingFor(p) {
			t.Errorf("with %s=1: ExactMatchingFor(%q) = true, want false", provenswitch.Env, p)
		}
	}
}

// keployParserProtocols maps each parser subdirectory under
// pkg/agent/proxy/integrations/ to its single allowed canonical protocol.
// Non-parser helper directories (e.g. mocknoise) are listed in
// keployNonParserIntegrationDirs.
var keployParserProtocols = map[string]string{
	"generic": provenswitch.ProtocolGeneric,
	"http":    provenswitch.ProtocolHTTP,
	"mysql":   provenswitch.ProtocolMySQL,
}

var keployNonParserIntegrationDirs = map[string]bool{
	"async":       true,
	"authid":      true,
	"dynamicval":  true,
	"mismatch":    true,
	"mocknoise":   true,
	"schemanoise": true,
	"sigv4":       true,
	"util":        true,
}

func resolveProtocolArg(expr ast.Expr) (string, bool) {
	switch x := expr.(type) {
	case *ast.BasicLit:
		if x.Kind == token.STRING {
			s, err := strconv.Unquote(x.Value)
			if err == nil {
				return provenswitch.CanonicalProtocol(s), true
			}
		}
	case *ast.SelectorExpr:
		if id, ok := x.X.(*ast.Ident); ok && id.Name == "provenswitch" {
			switch x.Sel.Name {
			case "ProtocolHTTP":
				return provenswitch.ProtocolHTTP, true
			case "ProtocolGeneric":
				return provenswitch.ProtocolGeneric, true
			case "ProtocolMySQL":
				return provenswitch.ProtocolMySQL, true
			case "ProtocolZooKeeper":
				return provenswitch.ProtocolZooKeeper, true
			case "ProtocolAerospike":
				return provenswitch.ProtocolAerospike, true
			case "ProtocolPostgres":
				return provenswitch.ProtocolPostgres, true
			case "ProtocolMongo":
				return provenswitch.ProtocolMongo, true
			case "ProtocolRedis":
				return provenswitch.ProtocolRedis, true
			case "ProtocolGRPC":
				return provenswitch.ProtocolGRPC, true
			case "ProtocolKafka":
				return provenswitch.ProtocolKafka, true
			case "ProtocolSQS":
				return provenswitch.ProtocolSQS, true
			case "ProtocolPulsar":
				return provenswitch.ProtocolPulsar, true
			}
		}
	}
	return "", false
}

func scanParserProtocolViolations(fset *token.FileSet, relPath, wantProto string, f *ast.File) []string {
	var viols []string
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pkgIdent, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		line := fset.Position(call.Pos()).Line
		switch pkgIdent.Name + "." + sel.Sel.Name {
		case "provenswitch.ExactMatching", "integrations.ExactMatching", "integrations.ExactServing":
			viols = append(viols, fmt.Sprintf("%s:%d calls general %s.%s instead of protocol-specific ExactMatchingFor/ExactServingFor(%q)", relPath, line, pkgIdent.Name, sel.Sel.Name, wantProto))
		case "provenswitch.ExactMatchingFor":
			if len(call.Args) != 1 {
				viols = append(viols, fmt.Sprintf("%s:%d calls provenswitch.ExactMatchingFor with %d args", relPath, line, len(call.Args)))
				return true
			}
			got, ok := resolveProtocolArg(call.Args[0])
			if !ok || got != wantProto {
				viols = append(viols, fmt.Sprintf("%s:%d calls provenswitch.ExactMatchingFor with protocol %q (want %q)", relPath, line, got, wantProto))
			}
		case "integrations.ExactMatchingFor", "integrations.ExactServingFor":
			if len(call.Args) != 2 {
				viols = append(viols, fmt.Sprintf("%s:%d calls %s.%s with %d args", relPath, line, pkgIdent.Name, sel.Sel.Name, len(call.Args)))
				return true
			}
			got, ok := resolveProtocolArg(call.Args[1])
			if !ok || got != wantProto {
				viols = append(viols, fmt.Sprintf("%s:%d calls %s.%s with protocol %q (want %q)", relPath, line, pkgIdent.Name, sel.Sel.Name, got, wantProto))
			}
		}
		return true
	})
	return viols
}

// TestParserExactMatchingProtocolGuard fails if any parser package under
// pkg/agent/proxy/integrations/<parser>/ calls the general provenswitch /
// integrations ExactMatching or ExactServing switch instead of asking only
// for its own protocol.
func TestParserExactMatchingProtocolGuard(t *testing.T) {
	root := repoRootDir(t)
	intRoot := filepath.Join(root, "pkg", "agent", "proxy", "integrations")
	fset := token.NewFileSet()
	var violations []string

	entries, err := os.ReadDir(intRoot)
	if err != nil {
		t.Fatalf("readdir %s: %v", intRoot, err)
	}
	for _, ent := range entries {
		if !ent.IsDir() || keployNonParserIntegrationDirs[ent.Name()] {
			continue
		}
		wantProto, known := keployParserProtocols[ent.Name()]
		if !known {
			violations = append(violations, fmt.Sprintf("pkg/agent/proxy/integrations/%s: unregistered parser dir (add to keployParserProtocols or keployNonParserIntegrationDirs)", ent.Name()))
			continue
		}
		dir := filepath.Join(intRoot, ent.Name())
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				return nil
			}
			if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return fmt.Errorf("parse %s: %w", rel, err)
			}
			violations = append(violations, scanParserProtocolViolations(fset, rel, wantProto, f)...)
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dir, err)
		}
	}

	sort.Strings(violations)
	if len(violations) > 0 {
		t.Errorf("parser protocol-switch guard violations:\n  %s", strings.Join(violations, "\n  "))
	}
}

func TestParserExactMatchingProtocolGuardCatchesViolations(t *testing.T) {
	fset := token.NewFileSet()
	src := `package http
import (
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/provenswitch"
)
func bad(db integrations.MockMemDb, dyn string) bool {
	_ = provenswitch.ExactMatching()
	_ = integrations.ExactMatching(db)
	_ = integrations.ExactServing(db)
	_ = provenswitch.ExactMatchingFor(provenswitch.ProtocolMySQL)
	_ = integrations.ExactMatchingFor(db, "postgres")
	_ = integrations.ExactServingFor(db, dyn)
	return provenswitch.ExactMatchingFor(provenswitch.ProtocolHTTP) &&
		integrations.ExactMatchingFor(db, provenswitch.ProtocolHTTP) &&
		integrations.ExactServingFor(db, provenswitch.ProtocolHTTP)
}
`
	f, err := parser.ParseFile(fset, "pkg/agent/proxy/integrations/http/bad.go", src, 0)
	if err != nil {
		t.Fatalf("parse synthetic: %v", err)
	}
	viols := scanParserProtocolViolations(fset, "pkg/agent/proxy/integrations/http/bad.go", provenswitch.ProtocolHTTP, f)
	if len(viols) != 6 {
		t.Fatalf("expected 6 violations (3 general calls + 3 wrong/dynamic protocol args), got %d: %v", len(viols), viols)
	}
}
