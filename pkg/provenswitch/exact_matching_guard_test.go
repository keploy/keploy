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
	"strings"
	"testing"
)

// allowedExactMatchingFiles lists the replay/matching/verdict non-test files
// permitted to reference ExactMatching or ExactMatchingArmed. Any other
// non-test file (including every record-side file) fails
// TestExactMatchingAllowlist with file:line and instructions.
var allowedExactMatchingFiles = map[string]bool{
	"pkg/agent/proxy/app_start.go":                                  true,
	"pkg/agent/proxy/diskmocks.go":                                  true,
	"pkg/agent/proxy/exact.go":                                      true,
	"pkg/agent/proxy/exact_background.go":                           true,
	"pkg/agent/proxy/exact_round.go":                                true,
	"pkg/agent/proxy/integrations/dynamicval_options.go":            true,
	"pkg/agent/proxy/integrations/exact.go":                         true,
	"pkg/agent/proxy/integrations/generic/outside_notice.go":        true,
	"pkg/agent/proxy/integrations/http/async.go":                    true,
	"pkg/agent/proxy/integrations/http/decode.go":                   true,
	"pkg/agent/proxy/integrations/http/extra_call.go":               true,
	"pkg/agent/proxy/integrations/http/learn_export.go":             true,
	"pkg/agent/proxy/integrations/http/match.go":                    true,
	"pkg/agent/proxy/integrations/http/not_owned.go":                true,
	"pkg/agent/proxy/integrations/http/repeat_call.go":              true,
	"pkg/agent/proxy/integrations/http/strict_compare.go":           true,
	"pkg/agent/proxy/integrations/http/variables.go":                true,
	"pkg/agent/proxy/integrations/http/variables_export.go":         true,
	"pkg/agent/proxy/integrations/mocknoise/mocknoise.go":           true,
	"pkg/agent/proxy/integrations/mysql/replayer/outside_notice.go": true,
	"pkg/agent/proxy/integrations/own_repeat.go":                    true,
	"pkg/agent/proxy/kept_learning.go":                              true,
	"pkg/agent/proxy/legacy_protocol_db.go":                         true,
	"pkg/agent/proxy/mockmanager.go":                                true,
	"pkg/agent/proxy/recorded_destinations.go":                      true,
	"pkg/agent/proxy/scoped_mockdb.go":                              true,
	"pkg/agent/routes/replay.go":                                    true,
	"pkg/agent/routes/scope.go":                                     true,
	"pkg/agent/routes/storemocks_batched.go":                        true,
	"pkg/matcher/learn/classify.go":                                 true,
	"pkg/matcher/learn/follows.go":                                  true,
	"pkg/matcher/learn/reader_instant.go":                           true,
	"pkg/matcher/learn/tracker.go":                                  true,
	"pkg/matcher/utils.go":                                          true,
	"pkg/models/agent.go":                                           true,
	"pkg/models/protocol.go":                                        true,
	"pkg/provenswitch/protocol.go":                                  true,
	"pkg/service/agent/background_recordings.go":                    true,
	"pkg/service/agent/exact_proven.go":                             true,
	"pkg/service/agent/scope_stage.go":                              true,
	"pkg/service/agent/storemocks_staged.go":                        true,
	"pkg/service/mock/replay.go":                                    true,
	"pkg/service/replay/concurrent_shares.go":                       true,
	"pkg/service/replay/proven_verdicts.go":                         true,
	"pkg/service/replay/templates.go":                               true,
	"pkg/service/replay/test_request_read.go":                       true,
	"pkg/service/runner/runner.go":                                  true,
	"pkg/variables/table.go":                                        true,
}

// allowedMixedExactMatchingFuncs lists the exact FuncDecls permitted to
// reference ExactMatching or ExactMatchingArmed inside files that contain both
// record and replay code. Record-side functions (such as setMockManager,
// WantsIncoming, TakeIncoming, TakeComing, TakeClientCases, Record) must never
// appear here.
var allowedMixedExactMatchingFuncs = map[string]map[string]bool{
	"pkg/agent/proxy/proxy.go": {
		"(Proxy).EndTestErrorCapture":       true,
		"(Proxy).Mock":                      true,
		"(Proxy).TakeRecordedBegin":         true,
		"(Proxy).TakeTestRequest":           true,
		"(Proxy).getMockErrorsOn":           true,
		"(Proxy).giveExactOn":               true,
		"(Proxy).openCaptureOn":             true,
		"(Proxy).protocolReplayEnv":         true,
		"(Proxy).sendMockNotFoundErrorFrom": true,
		"(Proxy).serveConnection":           true,
		"(Proxy).warmLearnSet":              true,
		"(Proxy).wireReplayMockManager":     true,
		"(Proxy).withdrawCaptureOn":         true,
	},
	"pkg/agent/routes/record.go": {
		"(Agent).Health": true,
	},
	"pkg/platform/http/agent.go": {
		"(AgentClient).PushScopeTableWithBackground": true,
	},
	"pkg/service/agent/agent.go": {
		"(Agent).BeginTestErrorCapture":    true,
		"(Agent).ContinueTestErrorCapture": true,
		"(Agent).OpenTestCase":             true,
		"(Agent).ReadsTestRequest":         true,
		"(Agent).StoreMocks":               true,
		"(Agent).StoreMocksStream":         true,
		"(Agent).UpdateMockParams":         true,
		"(Agent).stageMocks":               true,
		"(Agent).wireAppClock":             true,
	},
}

type exactRef struct {
	relPath  string
	funcName string
	ident    string
	line     int
}

func repoRootDir(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("could not find go.mod above %s", dir)
		}
		dir = parent
	}
}

func exprBaseType(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.StarExpr:
		return exprBaseType(x.X)
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return x.Sel.Name
	case *ast.IndexExpr:
		return exprBaseType(x.X)
	case *ast.IndexListExpr:
		return exprBaseType(x.X)
	default:
		return "unknown"
	}
}

func formatFuncKey(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name
	}
	return fmt.Sprintf("(%s).%s", exprBaseType(fd.Recv.List[0].Type), fd.Name.Name)
}

func isGuardedIdent(name string) bool {
	return name == "ExactMatching" || name == "ExactMatchingArmed" || name == "ExactMatchingFor"
}

func scanFileExactRefs(fset *token.FileSet, relPath string, f *ast.File) []exactRef {
	var refs []exactRef
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			fname := formatFuncKey(d)
			if isGuardedIdent(d.Name.Name) {
				refs = append(refs, exactRef{
					relPath:  relPath,
					funcName: fname,
					ident:    d.Name.Name,
					line:     fset.Position(d.Name.Pos()).Line,
				})
			}
			if d.Type != nil {
				ast.Inspect(d.Type, func(n ast.Node) bool {
					if id, ok := n.(*ast.Ident); ok && isGuardedIdent(id.Name) {
						refs = append(refs, exactRef{
							relPath:  relPath,
							funcName: fname,
							ident:    id.Name,
							line:     fset.Position(id.Pos()).Line,
						})
					}
					return true
				})
			}
			if d.Body == nil {
				continue
			}
			ast.Inspect(d.Body, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && isGuardedIdent(id.Name) {
					refs = append(refs, exactRef{
						relPath:  relPath,
						funcName: fname,
						ident:    id.Name,
						line:     fset.Position(id.Pos()).Line,
					})
				}
				return true
			})
		case *ast.GenDecl:
			ast.Inspect(d, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && isGuardedIdent(id.Name) {
					refs = append(refs, exactRef{
						relPath:  relPath,
						funcName: "<top-level>",
						ident:    id.Name,
						line:     fset.Position(id.Pos()).Line,
					})
				}
				return true
			})
		}
	}
	return refs
}

func isModeTestCond(cond ast.Expr) bool {
	bin, ok := cond.(*ast.BinaryExpr)
	if !ok || bin.Op != token.EQL {
		return false
	}
	checkPair := func(a, b ast.Expr) bool {
		selA, okA := a.(*ast.SelectorExpr)
		selB, okB := b.(*ast.SelectorExpr)
		return okA && okB && selA.Sel.Name == "Mode" && selB.Sel.Name == "MODE_TEST"
	}
	return checkPair(bin.X, bin.Y) || checkPair(bin.Y, bin.X)
}

// unguardedModeTestRefs reports any ExactMatching/ExactMatchingArmed identifier
// inside fn that is NOT enclosed in the true branch of `if *.Mode == *.MODE_TEST`.
func unguardedModeTestRefs(fset *token.FileSet, fn *ast.FuncDecl) []int {
	var bad []int
	var walk func(n ast.Node, inModeTest bool)
	walk = func(n ast.Node, inModeTest bool) {
		if n == nil {
			return
		}
		if ifStmt, ok := n.(*ast.IfStmt); ok {
			walk(ifStmt.Init, inModeTest)
			walk(ifStmt.Cond, inModeTest)
			walk(ifStmt.Body, inModeTest || isModeTestCond(ifStmt.Cond))
			walk(ifStmt.Else, inModeTest)
			return
		}
		if id, ok := n.(*ast.Ident); ok && isGuardedIdent(id.Name) {
			if !inModeTest {
				bad = append(bad, fset.Position(id.Pos()).Line)
			}
			return
		}
		ast.Inspect(n, func(child ast.Node) bool {
			if child == nil || child == n {
				return true
			}
			walk(child, inModeTest)
			return false
		})
	}
	if fn.Body != nil {
		walk(fn.Body, false)
	}
	return bad
}

func isSkippedDir(relPath, name string) bool {
	if relPath != "." && strings.HasPrefix(name, ".") {
		return true
	}
	switch name {
	case "vendor", "node_modules", "testdata":
		return true
	}
	return false
}

func checkFileRefs(relPath string, refs []exactRef) []string {
	var violations []string
	if allowedExactMatchingFiles[relPath] {
		return nil
	}
	if allowedFuncs, isMixed := allowedMixedExactMatchingFuncs[relPath]; isMixed {
		for _, r := range refs {
			if !allowedFuncs[r.funcName] {
				violations = append(violations, fmt.Sprintf(
					"%s:%d (%s references %s): nothing on the record side may use ExactMatching; switch this to provenswitch.On(), or add it to allowedMixedExactMatchingFuncs in pkg/provenswitch/exact_matching_guard_test.go only if it is strictly replay-only",
					r.relPath, r.line, r.funcName, r.ident))
			}
		}
		return violations
	}
	for _, r := range refs {
		violations = append(violations, fmt.Sprintf(
			"%s:%d (%s references %s): file is not in allowedExactMatchingFiles; nothing on the record side may use ExactMatching — switch this to provenswitch.On(), or add the file in pkg/provenswitch/exact_matching_guard_test.go only if it is strictly replay matching/verdicts",
			r.relPath, r.line, r.funcName, r.ident))
	}
	return violations
}

func TestExactMatchingAllowlist(t *testing.T) {
	root := repoRootDir(t)
	fset := token.NewFileSet()

	seenFiles := map[string]bool{}
	seenMixedFuncs := map[string]map[string]bool{}
	seenDirs := map[string]bool{}
	var violations []string

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if isSkippedDir(rel, d.Name()) {
				return filepath.SkipDir
			}
			seenDirs[rel] = true
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		if rel == "pkg/provenswitch/provenswitch.go" {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return fmt.Errorf("parse %s: %w", rel, err)
		}
		refs := scanFileExactRefs(fset, rel, f)
		if len(refs) == 0 {
			return nil
		}

		if allowedExactMatchingFiles[rel] {
			seenFiles[rel] = true
			return nil
		}
		if allowedFuncs, isMixed := allowedMixedExactMatchingFuncs[rel]; isMixed {
			if seenMixedFuncs[rel] == nil {
				seenMixedFuncs[rel] = map[string]bool{}
			}
			for _, r := range refs {
				if allowedFuncs[r.funcName] {
					seenMixedFuncs[rel][r.funcName] = true
				}
			}
			violations = append(violations, checkFileRefs(rel, refs)...)
			if rel == "pkg/agent/proxy/proxy.go" {
				for _, decl := range f.Decls {
					if fd, ok := decl.(*ast.FuncDecl); ok && formatFuncKey(fd) == "(Proxy).serveConnection" {
						if bad := unguardedModeTestRefs(fset, fd); len(bad) > 0 {
							violations = append(violations, fmt.Sprintf(
								"%s (Proxy).serveConnection lines %v: ExactMatching in serveConnection must stay strictly inside `if rule.Mode == models.MODE_TEST` so record connections never execute it",
								rel, bad))
						}
					}
				}
			}
			return nil
		}

		violations = append(violations, checkFileRefs(rel, refs)...)
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo: %v", err)
	}

	// Ensure key packages (including pkg/models, pkg/platform/http, pkg/service/record)
	// were actually walked and never silently skipped.
	for _, mustDir := range []string{"pkg/models", "pkg/platform/http", "pkg/service/record", "pkg/agent/proxy"} {
		if !seenDirs[mustDir] {
			t.Errorf("expected directory %s to be scanned by TestExactMatchingAllowlist", mustDir)
		}
	}

	sort.Strings(violations)
	if len(violations) > 0 {
		t.Errorf("disallowed ExactMatching / ExactMatchingArmed references:\n  %s", strings.Join(violations, "\n  "))
	}

	var stale []string
	for rel := range allowedExactMatchingFiles {
		if !seenFiles[rel] {
			stale = append(stale, rel)
		}
	}
	for rel, funcs := range allowedMixedExactMatchingFuncs {
		for fn := range funcs {
			if !seenMixedFuncs[rel][fn] {
				stale = append(stale, rel+":"+fn)
			}
		}
	}
	sort.Strings(stale)
	if len(stale) > 0 {
		t.Errorf("stale allowlist entries in pkg/provenswitch/exact_matching_guard_test.go (remove entries that no longer reference ExactMatching):\n  %s", strings.Join(stale, "\n  "))
	}
}

func TestExactMatchingAllowlistCatchesViolations(t *testing.T) {
	fset := token.NewFileSet()

	src := `package record
import "go.keploy.io/server/v3/pkg/provenswitch"
func badRecord() bool { return provenswitch.ExactMatching() }
func badArmed(m interface{ ExactMatchingArmed() bool }) bool { return m.ExactMatchingArmed() }
func badSigOnly(m interface{ ExactMatchingArmed() bool })
`
	for _, relPath := range []string{
		"pkg/service/record/record.go",
		"pkg/models/session_calls_handoff.go",
		"pkg/platform/http/client.go",
	} {
		f, err := parser.ParseFile(fset, relPath, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", relPath, err)
		}
		refs := scanFileExactRefs(fset, relPath, f)
		if len(refs) != 4 {
			t.Fatalf("%s: expected 4 guarded refs (ExactMatching + signature + body + sig-only ExactMatchingArmed), got %d: %+v", relPath, len(refs), refs)
		}
		if viols := checkFileRefs(relPath, refs); len(viols) != 4 {
			t.Fatalf("%s: expected 4 allowlist violations, got %d: %v", relPath, len(viols), viols)
		}
	}

	mixedSrc := `package proxy
import "go.keploy.io/server/v3/pkg/provenswitch"
func (p *Proxy) setMockManager() bool { return provenswitch.ExactMatching() }
func (p *Proxy) WantsIncoming() bool { return provenswitch.ExactMatching() }
func (p *Proxy) TakeClientCases() bool { return provenswitch.ExactMatching() }
func (p *Proxy) Mock() bool { return provenswitch.ExactMatching() }
`
	mf, err := parser.ParseFile(fset, "pkg/agent/proxy/proxy.go", mixedSrc, 0)
	if err != nil {
		t.Fatalf("parse mixed proxy.go: %v", err)
	}
	mrefs := scanFileExactRefs(fset, "pkg/agent/proxy/proxy.go", mf)
	if viols := checkFileRefs("pkg/agent/proxy/proxy.go", mrefs); len(viols) != 3 {
		t.Fatalf("mixed proxy.go: expected 3 violations (setMockManager, WantsIncoming, TakeClientCases) and 1 allowed (Mock), got %d: %v", len(viols), viols)
	}

	if !isSkippedDir(".go-mod-cache", ".go-mod-cache") || !isSkippedDir(".git", ".git") || isSkippedDir(".", ".") || isSkippedDir("pkg/models", "models") {
		t.Fatal("isSkippedDir did not match expected dot-dir / cache skipping rules")
	}

	serveSrc := `package proxy
import "go.keploy.io/server/v3/pkg/provenswitch"
func (p *Proxy) serveConnection() {
	if rule.Mode == models.MODE_TEST {
		_ = provenswitch.ExactMatching()
	} else {
		_ = provenswitch.ExactMatching()
	}
	_ = provenswitch.ExactMatching()
}
`
	sf, err := parser.ParseFile(fset, "serve.go", serveSrc, 0)
	if err != nil {
		t.Fatalf("parse serve.go: %v", err)
	}
	fn := sf.Decls[1].(*ast.FuncDecl)
	if bad := unguardedModeTestRefs(fset, fn); len(bad) != 2 {
		t.Fatalf("expected 2 unguarded lines in serveConnection (else + outside), got %v", bad)
	}
}
