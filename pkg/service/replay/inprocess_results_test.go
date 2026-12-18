package replay

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.keploy.io/server/v3/config"
	grpcMatcher "go.keploy.io/server/v3/pkg/matcher/grpc"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// storedResult is a test result as a report store that stores it hands it
// back: written out and read in (k8s-proxy's platform store sends it to its
// database as JSON), so every in-process-only field is gone.
func storedResult(t *testing.T, res models.TestResult) models.TestResult {
	t.Helper()
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var out models.TestResult
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// A gRPC result read back from a report store that stores results is
// learned from as the result the replay made: with the recorded schema's
// walk of its body (a string field whose bytes also parse as a message is
// a string), and with the noise patterns that hold its fields.
func TestALearnerReadsAStoredGRPCResultAsTheReplayMadeIt(t *testing.T) {
	protos, err := filepath.Abs(filepath.Join("testdata", "grpc_verdicts", "protos", "appointments"))
	if err != nil {
		t.Fatal(err)
	}
	const path = "/appointments.v1.AppointmentService/CreateAppointment"
	const recorded = "1: {\"Appointment created successfully\"}\n2: 1\n5: {\n  10: {\"2026-12-14T10:00:00Z\"}\n  9: {\"4a4d6548-a20d-4cd0-8d17-956f9536531f\"}\n}\n"
	// appointment.appointment_id (5.9), another UUID.
	const uuidDrift = "1: {\"Appointment created successfully\"}\n2: 1\n5: {\n  10: {\"2026-12-14T10:00:00Z\"}\n  9: {\"7e72b237-b093-4b47-8ede-d2de965f35ae\"}\n}\n"
	// status (2) now 0, its default, which proto3 leaves out of the wire.
	const statusDefault = "1: {\"Appointment created successfully\"}\n5: {\n  10: {\"2026-12-14T10:00:00Z\"}\n  9: {\"4a4d6548-a20d-4cd0-8d17-956f9536531f\"}\n}\n"
	replay := func(t *testing.T, replayed string, noise map[string][]string) models.TestResult {
		t.Helper()
		cfg := &config.Config{}
		cfg.Test.ProtoDir = protos
		r := &Replayer{config: cfg, logger: zap.NewNop()}
		tc := grpcVerdictCase(path, recorded, noise)
		act := grpcVerdictCase(path, replayed, nil).GrpcResp
		pass, res := r.compareGRPCWithSchemas(tc, &act, "set-1", false, false, false)
		if pass {
			t.Fatal("the replayed answer passed")
		}
		return models.TestResult{TestCaseID: "grpc-appointmentservice-1", Kind: models.GRPC_EXPORT, Status: models.TestStatusFailed, Result: *res}
	}
	// readBack is the result as RunTestSet hands it to the hooks: inserted
	// (insertTestCaseResult), stored, read back and restored.
	readBack := func(t *testing.T, res models.TestResult, restored bool) models.TestResult {
		t.Helper()
		var k inProcessResults
		k.keep("run-1", "set-1", &res)
		got := []models.TestResult{storedResult(t, res)}
		if restored {
			k.restore("run-1", "set-1", got)
		}
		return got[0]
	}
	learn := func(res models.TestResult) ([]string, []string, string) {
		paths, skipped, why, _ := grpcMatcher.NoiseFieldPaths(res.Result, true)
		var skips []string
		for _, s := range skipped {
			skips = append(skips, string(s.Reason)+" "+s.Path)
		}
		return paths, skips, why
	}

	t.Run("a nested string drifted", func(t *testing.T) {
		// Decoded by name with the release's protos, only appointment_id
		// (5.9) differing: learned as 5.9 whether or not the schema's walk
		// comes back with the result (a walk lost says nothing of nested
		// fields, so none is held back).
		res := replay(t, uuidDrift, nil)
		for _, restored := range []bool{false, true} {
			if paths, skips, why := learn(readBack(t, res, restored)); !slices.Equal(paths, []string{"5.9"}) || skips != nil || why != "" {
				t.Fatalf("read back (restored %v): paths %v skipped %v why %q, want 5.9", restored, paths, skips, why)
			}
		}
	})
	t.Run("a scalar now its default, left out of the wire", func(t *testing.T) {
		// Read with the schema's walk a value change of status (2); the
		// store's copy, handed to the hooks before, has no walk, and reads
		// a field removed.
		res := replay(t, statusDefault, nil)
		if paths, skips, why := learn(res); !slices.Equal(paths, []string{"2"}) || skips != nil || why != "" {
			t.Fatalf("as the replay made it: paths %v skipped %v why %q, want 2", paths, skips, why)
		}
		if paths, _, _ := learn(readBack(t, res, false)); slices.Equal(paths, []string{"2"}) {
			t.Fatalf("the store's copy learned %v: it no longer shows what it is meant to", paths)
		}
		if paths, skips, why := learn(readBack(t, res, true)); !slices.Equal(paths, []string{"2"}) || skips != nil || why != "" {
			t.Fatalf("read back: paths %v skipped %v why %q, want 2", paths, skips, why)
		}
	})
	t.Run("a field a noise pattern by name holds", func(t *testing.T) {
		res := replay(t, uuidDrift, map[string][]string{"body.appointment.appointment_id": {"^x$"}})
		want := []string{"PATTERN_TOO_NARROW 5.9"}
		if paths, skips, _ := learn(res); paths != nil || !slices.Equal(skips, want) {
			t.Fatalf("as the replay made it: paths %v skipped %v, want %v", paths, skips, want)
		}
		if paths, _, _ := learn(readBack(t, res, false)); paths == nil {
			t.Fatal("the store's copy learned nothing: it no longer shows what it is meant to")
		}
		if paths, skips, _ := learn(readBack(t, res, true)); paths != nil || !slices.Equal(skips, want) {
			t.Fatalf("read back: paths %v skipped %v, want %v", paths, skips, want)
		}
	})
}

// What is kept is each insert of a test case that did not pass, put back
// on the row the store keeps for that insert, on the body row it came from,
// never over what the store kept, and dropped with its set.
func TestInProcessResultsPutEachInsertBackOnItsRow(t *testing.T) {
	shapes := func(tag string) map[string]models.GrpcFieldShape {
		return map[string]models.GrpcFieldShape{tag: {Kind: models.GrpcFieldString}}
	}
	result := func(id, tag string) models.TestResult {
		return models.TestResult{TestCaseID: id, Status: models.TestStatusFailed, Result: models.Result{
			GrpcDecode: &models.GrpcDecodeInfo{OpaqueFieldsComplete: true, FieldShapes: shapes(tag), OpaqueFieldNumbers: []string{"4"}},
			BodyResult: []models.BodyResult{{Type: models.GrpcLength}, {Type: models.GrpcData, NoiseGuards: map[string]models.NoiseGuard{"1": {Entry: "body." + tag}}, UnplacedNoise: []string{"body.x"}}},
		}}
	}
	stored := func(id string) models.TestResult {
		return models.TestResult{TestCaseID: id, Result: models.Result{
			GrpcDecode: &models.GrpcDecodeInfo{},
			BodyResult: []models.BodyResult{{Type: models.GrpcLength}, {Type: models.GrpcData}},
		}}
	}
	// tagOf is the insert a row's fields came from; "" for none.
	tagOf := func(r models.TestResult) string {
		d, b := r.Result.GrpcDecode, r.Result.BodyResult[1]
		if d.FieldShapes == nil && b.NoiseGuards == nil {
			return ""
		}
		var tag string
		for k := range d.FieldShapes {
			tag = k
		}
		if !d.OpaqueFieldsComplete || !slices.Equal(d.OpaqueFieldNumbers, []string{"4"}) ||
			b.NoiseGuards["1"].Entry != "body."+tag || !slices.Equal(b.UnplacedNoise, []string{"body.x"}) {
			return "partial"
		}
		return tag
	}
	tags := func(rows []models.TestResult) []string {
		var out []string
		for _, r := range rows {
			out = append(out, tagOf(r))
		}
		return out
	}

	var k inProcessResults
	passed := result("tc-0", "passed")
	passed.Status = models.TestStatusPassed
	k.keep("run", "set", &passed)
	for _, res := range []models.TestResult{result("tc-1", "a"), result("tc-2", "b"), result("tc-1", "c")} {
		k.keep("run", "set", &res)
	}
	// tc-2 inserted again, with nothing in-process (an error's row).
	bare := models.TestResult{TestCaseID: "tc-2"}
	k.keep("run", "set", &bare)

	// A store that keeps every row, in insert order.
	all := []models.TestResult{stored("tc-0"), stored("tc-1"), stored("tc-2"), stored("tc-1"), stored("tc-2"), stored("tc-3")}
	k.restore("run", "set", all)
	if got, want := tags(all), []string{"", "a", "b", "c", "", ""}; !slices.Equal(got, want) {
		t.Fatalf("every row kept: rows got %v, want %v", got, want)
	}
	// A store that keeps a test case's last row.
	last := []models.TestResult{stored("tc-1"), stored("tc-2")}
	k.restore("run", "set", last)
	if got, want := tags(last), []string{"c", ""}; !slices.Equal(got, want) {
		t.Fatalf("last rows kept: rows got %v, want %v", got, want)
	}

	// Another set's, or another run's, results are not this one's.
	for _, key := range [][2]string{{"run", "other"}, {"other", "set"}} {
		other := []models.TestResult{stored("tc-1")}
		k.restore(key[0], key[1], other)
		if tagOf(other[0]) != "" {
			t.Fatalf("%v got the fields of run/set", key)
		}
	}

	// A row of another type at that index is not the row they came from.
	moved := []models.TestResult{stored("tc-1")}
	moved[0].Result.BodyResult[1].Type = models.JSON
	k.restore("run", "set", moved)
	if moved[0].Result.BodyResult[1].NoiseGuards != nil {
		t.Fatal("guards put on a row of another type")
	}

	// What the store kept stays as it handed it back.
	kept := []models.TestResult{stored("tc-1")}
	kept[0].Result.BodyResult[1].UnplacedNoise = []string{"body.kept"}
	kept[0].Result.BodyResult[1].NoiseGuards = map[string]models.NoiseGuard{"1": {Entry: "body.kept"}}
	kept[0].Result.GrpcDecode.OpaqueFieldNumbers = []string{"9"}
	k.restore("run", "set", kept)
	if !slices.Equal(kept[0].Result.BodyResult[1].UnplacedNoise, []string{"body.kept"}) || kept[0].Result.BodyResult[1].NoiseGuards["1"].Entry != "body.kept" ||
		!slices.Equal(kept[0].Result.GrpcDecode.OpaqueFieldNumbers, []string{"9"}) {
		t.Fatalf("a field the store handed back was replaced: %+v", kept[0].Result)
	}

	k.forget("run", "set")
	after := []models.TestResult{stored("tc-1")}
	k.restore("run", "set", after)
	if tagOf(after[0]) != "" {
		t.Fatal("restored after the set was forgotten")
	}
}

// Every insert of a test result keeps its in-process fields, the results
// RunTestSet reads back for its hooks get them back, and what is kept goes
// when the set's run ends.
func TestEveryTestResultInsertKeepsItsInProcessFields(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	sawRunTestSet := false
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		// Any use of a report store's InsertTestCaseResult (a call, a method
		// value, through any variable) is the wrapper's own.
		var inWrapper *ast.FuncDecl
		for _, decl := range f.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "insertTestCaseResult" && fn.Recv != nil {
				inWrapper = fn
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "InsertTestCaseResult" {
				return true
			}
			if inWrapper != nil && sel.Pos() >= inWrapper.Body.Pos() && sel.End() <= inWrapper.Body.End() {
				return true
			}
			t.Errorf("%s: a test result inserted into the report store directly; use r.insertTestCaseResult, which keeps its in-process fields for the copy read back (inProcessResults)", fset.Position(sel.Pos()))
			return true
		})
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name.Name != "RunTestSet" || fn.Body == nil {
				continue
			}
			sawRunTestSet = true
			checkRunTestSetRestores(t, fset, fn)
		}
	}
	if !sawRunTestSet {
		t.Fatal("no RunTestSet found")
	}
}

// checkRunTestSetRestores checks RunTestSet first defers forgetting what is
// kept of its set, and follows each read of the set's results with the
// restore of what is kept onto them.
func checkRunTestSetRestores(t *testing.T, fset *token.FileSet, fn *ast.FuncDecl) {
	t.Helper()
	isInProcessCall := func(call *ast.CallExpr, method string, args ...string) bool {
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != method {
			return false
		}
		recv, ok := sel.X.(*ast.SelectorExpr)
		if !ok || recv.Sel.Name != "inProcess" || len(call.Args) != len(args) {
			return false
		}
		for i, a := range call.Args {
			id, ok := a.(*ast.Ident)
			if !ok || id.Name != args[i] {
				return false
			}
		}
		return true
	}
	if d, ok := fn.Body.List[0].(*ast.DeferStmt); !ok || !isInProcessCall(d.Call, "forget", "testRunID", "testSetID") {
		t.Errorf("%s: RunTestSet does not first defer r.inProcess.forget(testRunID, testSetID): what is kept of the set outlives its run", fset.Position(fn.Pos()))
	}
	reads, checked := 0, 0
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "GetTestCaseResults" {
				reads++
			}
		}
		var list []ast.Stmt
		switch b := n.(type) {
		case *ast.BlockStmt:
			list = b.List
		case *ast.CaseClause:
			list = b.Body
		case *ast.CommClause:
			list = b.Body
		default:
			return true
		}
		for i, stmt := range list {
			as, ok := stmt.(*ast.AssignStmt)
			if !ok || len(as.Rhs) != 1 {
				continue
			}
			call, ok := as.Rhs[0].(*ast.CallExpr)
			if !ok {
				continue
			}
			if sel, ok := call.Fun.(*ast.SelectorExpr); !ok || sel.Sel.Name != "GetTestCaseResults" {
				continue
			}
			checked++
			lhs, _ := as.Lhs[0].(*ast.Ident)
			restored := false
			if lhs != nil && i+1 < len(list) {
				if es, ok := list[i+1].(*ast.ExprStmt); ok {
					if next, ok := es.X.(*ast.CallExpr); ok {
						restored = isInProcessCall(next, "restore", "testRunID", "testSetID", lhs.Name)
					}
				}
			}
			if !restored {
				t.Errorf("%s: RunTestSet reads the set's results back without r.inProcess.restore(testRunID, testSetID, <them>) right after", fset.Position(as.Pos()))
			}
		}
		return true
	})
	if reads != checked {
		t.Errorf("%s: RunTestSet reads the set's results back %d times, %d of them as a statement of their own this check sees followed by the restore: read them as `results, err := …GetTestCaseResults(…)` with r.inProcess.restore right after", fset.Position(fn.Pos()), reads, checked)
	}
	if reads == 0 {
		t.Errorf("%s: RunTestSet reads no results back: this check no longer sees the read its hooks are handed", fset.Position(fn.Pos()))
	}
}

// jsonReportDB stores test results as a report store that stores them does:
// written out as JSON, read back in.
type jsonReportDB struct {
	ReportDB
	stored map[string][]byte
}

func (s *jsonReportDB) InsertTestCaseResult(_ context.Context, _, _ string, res *models.TestResult) error {
	b, err := json.Marshal(res)
	if err != nil {
		return err
	}
	s.stored[res.TestCaseID] = b
	return nil
}

func (s *jsonReportDB) GetTestCaseResults(_ context.Context, _, _ string) ([]models.TestResult, error) {
	var out []models.TestResult
	for _, b := range s.stored {
		var r models.TestResult
		if err := json.Unmarshal(b, &r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// insertTestCaseResult stores the result and keeps its in-process fields
// for the copy the store hands back.
func TestInsertTestCaseResultKeepsWhatTheStoreDrops(t *testing.T) {
	store := &jsonReportDB{stored: map[string][]byte{}}
	r := &Replayer{reportDB: store, logger: zap.NewNop()}
	res := models.TestResult{TestCaseID: "tc-1", Result: models.Result{
		GrpcDecode: &models.GrpcDecodeInfo{Expected: "local", OpaqueFieldsComplete: true},
		BodyResult: []models.BodyResult{{Type: models.GrpcData, NoiseGuards: map[string]models.NoiseGuard{"1": {Entry: "body.name"}}}},
	}}
	if err := r.insertTestCaseResult(context.Background(), "run", "set", &res); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetTestCaseResults(context.Background(), "run", "set")
	if err != nil || len(got) != 1 {
		t.Fatalf("read back %d results: %v", len(got), err)
	}
	if got[0].Result.GrpcDecode.OpaqueFieldsComplete || got[0].Result.BodyResult[0].NoiseGuards != nil {
		t.Fatal("the store kept the in-process fields: it no longer shows what it is meant to")
	}
	r.inProcess.restore("run", "set", got)
	if !got[0].Result.GrpcDecode.OpaqueFieldsComplete || got[0].Result.BodyResult[0].NoiseGuards["1"].Entry != "body.name" {
		t.Fatalf("not restored: %+v", got[0].Result)
	}
}

// failingReportDB is a report store whose inserts of one test case fail
// from its nth on.
type failingReportDB struct {
	jsonReportDB
	rows    []models.TestResult
	failID  string
	failAt  int
	inserts map[string]int
}

func (s *failingReportDB) InsertTestCaseResult(_ context.Context, _, _ string, res *models.TestResult) error {
	s.inserts[res.TestCaseID]++
	if res.TestCaseID == s.failID && s.inserts[res.TestCaseID] >= s.failAt {
		return errors.New("insert failed")
	}
	s.rows = append(s.rows, storedCopy(res))
	return nil
}

func storedCopy(res *models.TestResult) models.TestResult {
	b, _ := json.Marshal(res)
	var out models.TestResult
	_ = json.Unmarshal(b, &out)
	return out
}

// A row the store failed to insert is never read back: nothing kept for
// it shifts what the test case's stored rows get back.
func TestAFailedInsertKeepsNothing(t *testing.T) {
	store := &failingReportDB{failID: "tc-1", failAt: 2, inserts: map[string]int{}}
	r := &Replayer{reportDB: store, logger: zap.NewNop()}
	insert := func(entry string) error {
		res := models.TestResult{TestCaseID: "tc-1", Status: models.TestStatusFailed, Result: models.Result{
			BodyResult: []models.BodyResult{{Type: models.GrpcData, NoiseGuards: map[string]models.NoiseGuard{"1": {Entry: entry}}}},
		}}
		return r.insertTestCaseResult(context.Background(), "run", "set", &res)
	}
	if err := insert("body.first"); err != nil {
		t.Fatal(err)
	}
	if err := insert("body.second"); err == nil {
		t.Fatal("the second insert did not fail: this test no longer shows what it is meant to")
	}
	r.inProcess.restore("run", "set", store.rows)
	if len(store.rows) != 1 || store.rows[0].Result.BodyResult[0].NoiseGuards["1"].Entry != "body.first" {
		t.Fatalf("the stored row got %+v, want the first insert's guards", store.rows[0].Result.BodyResult[0].NoiseGuards)
	}
}
