package mockdb

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// allFileDocs indexes every document in content by its top-level name, failing
// if any document cannot be named or has an empty name.
func allFileDocs(t *testing.T, format yaml.Format, content string) map[string]string {
	t.Helper()
	out := map[string]string{}
	if format == yaml.FormatJSON {
		for _, line := range strings.Split(strings.TrimSpace(content), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			name := mockDocName([]byte(line), yaml.FormatJSON)
			if name == "" {
				t.Fatalf("could not extract JSON mock name from line: %q", line)
			}
			out[name] = line
		}
		return out
	}
	for i, part := range strings.Split(content, "---\n") {
		if i == 0 {
			// Strip leading file header comments as MockReader does.
			for strings.HasPrefix(part, "#") {
				nl := strings.IndexByte(part, '\n')
				if nl < 0 {
					part = ""
					break
				}
				part = part[nl+1:]
			}
		}
		if strings.TrimSpace(part) == "" {
			continue
		}
		name := mockDocName([]byte(part), yaml.FormatYAML)
		if name == "" {
			t.Fatalf("could not extract YAML mock name from doc %d: %q", i, part)
		}
		out[name] = part
	}
	return out
}

// TestPersistMockNoise_CopiesUnchangedVerbatimInAllModes proves that
// PersistMockNoise copies every unchanged document byte-for-byte in BOTH
// KEPLOY_PROVEN="" (default) and KEPLOY_PROVEN="1", for both YAML and NDJSON,
// while re-encoding only the documents that received learned noise.
func TestPersistMockNoise_CopiesUnchangedVerbatimInAllModes(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		for _, e := range learnedFileEdits("mock-1") {
			name := fmt.Sprintf("proven=%q/%s", proven, e.format)
			t.Run(name, func(t *testing.T) {
				t.Setenv(provenswitch.Env, proven)
				ys := NewWithFormat(zap.NewNop(), t.TempDir(), "mocks", e.format)
				set := "test-set-0"
				path, _, _ := learnedFileWithEdit(t, ys, set, e)

				// Append a third mock with a distinctive hand edit AFTER the changed mock
				// so we prove verbatim preservation both before and after changed docs.
				extra := noiseTestMock(`{"third":"keep-me"}`)
				if err := ys.InsertMock(context.Background(), extra, set); err != nil {
					t.Fatal(err)
				}
				rawBefore, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				editedAll := string(rawBefore)
				if e.format == yaml.FormatYAML {
					idx := strings.Index(editedAll, "name: mock-2\n")
					if idx < 0 {
						t.Fatal("precondition: mock-2 not found in YAML fixture")
					}
					editedAll = editedAll[:idx] + "# keep-after-hand-note\n" + editedAll[idx:]
				} else {
					editedAll = strings.Replace(editedAll, `"name":"mock-2"`, `"name":  "mock-2"`, 1)
				}
				if editedAll == string(rawBefore) {
					t.Fatal("precondition: failed to apply trailing hand edit")
				}
				if err := os.WriteFile(path, []byte(editedAll), 0o644); err != nil {
					t.Fatal(err)
				}

				if err := ys.PersistMockNoise(context.Background(), set, map[string]models.MockState{
					"mock-0": {Name: "mock-0", ReqBodyNoise: map[string][]string{"header.x-trace": {}}},
				}); err != nil {
					t.Fatalf("PersistMockNoise: %v", err)
				}

				rawAfter, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				docsBefore := allFileDocs(t, e.format, editedAll)
				docsAfter := allFileDocs(t, e.format, string(rawAfter))
				for _, keepName := range []string{"mock-1", "mock-2"} {
					if docsBefore[keepName] == "" {
						t.Fatalf("precondition: %s missing from docsBefore", keepName)
					}
					if docsAfter[keepName] != docsBefore[keepName] {
						t.Fatalf("%s changed on rewrite (proven=%q):\ngot:\n%s\nwant:\n%s",
							keepName, proven, docsAfter[keepName], docsBefore[keepName])
					}
				}
				gotMocks := learnedReadBack(t, ys, set)
				if _, ok := gotMocks["mock-0"].Spec.ReqBodyNoise["header.x-trace"]; !ok {
					t.Fatalf("mock-0 missing learned noise: %+v", gotMocks["mock-0"].Spec.ReqBodyNoise)
				}
			})
		}
	}
}

// TestPersistMockNoise_SkipsDecodingUnchangedStandardDocs verifies that the
// zero-decode fast path avoids YAML/JSON decoding of non-target standard and
// mapper-registered mocks while still reporting exact totalMocks and copying
// every unchanged document verbatim.
func TestPersistMockNoise_SkipsDecodingUnchangedStandardDocs(t *testing.T) {
	for _, format := range []yaml.Format{yaml.FormatYAML, yaml.FormatJSON} {
		t.Run(string(format), func(t *testing.T) {
			t.Setenv(provenswitch.Env, "")
			clearRegistry(t)
			mapperKind := models.Kind("CustomBroker")
			mapperDecodes := 0
			if format == yaml.FormatYAML {
				RegisterMockYAMLMapper(mapperKind, MockYAMLMapper{
					Encode: func(mock *models.Mock, doc *yaml.NetworkTrafficDoc) error {
						return doc.Spec.Encode(map[string]string{"topic": "orders"})
					},
					Decode: func(doc *yaml.NetworkTrafficDoc, mock *models.Mock) error {
						mapperDecodes++
						var m map[string]string
						if err := doc.Spec.Decode(&m); err != nil {
							return err
						}
						mock.Spec = models.MockSpec{Metadata: m}
						return nil
					},
				})
			}

			core, logs := observer.New(zapcore.InfoLevel)
			dir := t.TempDir()
			ys := NewWithFormat(zap.New(core), dir, "mocks", format)
			ctx := context.Background()
			set := "test-set-0"

			const total = 30
			for i := 0; i < total; i++ {
				var m *models.Mock
				switch {
				case format == yaml.FormatYAML && i%3 == 1:
					m = &models.Mock{
						Version: models.GetVersion(),
						Kind:    mapperKind,
						Spec:    models.MockSpec{Metadata: map[string]string{"topic": "orders"}},
					}
				case i%3 == 2:
					m = pruneMySQLMock(i, 1)
				default:
					m = pruneHTTPMock(i)
				}
				if err := ys.InsertMock(ctx, m, set); err != nil {
					t.Fatalf("insert %d: %v", i, err)
				}
			}

			targets := map[string]models.MockState{
				"mock-15": {Name: "mock-15", ReqBodyNoise: map[string][]string{"body.req_id": {}}},
			}

			// Verify nextDocForPersist directly on the file before write-back:
			// target mock-15 (and in YAML, the EOF document mock-29 so line-
			// boundary truncated tails are caught) must decode, while every
			// other unchanged document must take the zero-decode fast path.
			setDir := filepath.Join(dir, set)
			probeReader, err := yaml.NewMockReaderF(ctx, zap.NewNop(), setDir, "mocks", format)
			if err != nil {
				t.Fatalf("NewMockReaderF: %v", err)
			}
			var decodedNames []string
			for {
				doc, readErr, decodeErr := nextDocForPersist(probeReader, zap.NewNop(), targets)
				if errors.Is(readErr, io.EOF) {
					break
				}
				if readErr != nil || decodeErr != nil {
					t.Fatalf("nextDocForPersist: readErr=%v decodeErr=%v", readErr, decodeErr)
				}
				if !doc.fastSkipped {
					decodedNames = append(decodedNames, doc.name)
				}
			}
			_ = probeReader.Close()

			wantDecoded := []string{"mock-15", "mock-29"}
			if format == yaml.FormatJSON {
				wantDecoded = []string{"mock-15"}
			}
			if !reflect.DeepEqual(decodedNames, wantDecoded) {
				t.Fatalf("decoded documents = %v, want exact %v", decodedNames, wantDecoded)
			}

			if err := ys.PersistMockNoise(ctx, set, targets); err != nil {
				t.Fatalf("PersistMockNoise: %v", err)
			}
			if mapperDecodes > 0 {
				t.Fatalf("registered mapper Decode called %d times for unchanged mocks, want 0", mapperDecodes)
			}

			entries := logs.FilterMessage("persisted learned request-body noise onto mocks").All()
			if len(entries) != 1 {
				t.Fatalf("expected 1 persisted log entry, got %d", len(entries))
			}
			if gotTotal := entries[0].ContextMap()["totalMocks"]; gotTotal != int64(total) {
				t.Fatalf("totalMocks = %v, want %d", gotTotal, total)
			}

			got := learnedReadBack(t, ys, set)
			if len(got) != total {
				t.Fatalf("read back %d mocks, want %d", len(got), total)
			}
			if _, ok := got["mock-15"].Spec.ReqBodyNoise["body.req_id"]; !ok {
				t.Fatalf("mock-15 missing learned noise: %+v", got["mock-15"].Spec.ReqBodyNoise)
			}
		})
	}
}

// TestPersistMockNoise_FastPathFallbacks covers non-standard headers and
// adversarial YAML/JSON constructs that MUST fall back to full decoding
// instead of taking the header-peek fast path.
func TestPersistMockNoise_FastPathFallbacks(t *testing.T) {
	t.Run("yaml_name_after_spec_and_quoted_name", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		dir := t.TempDir()
		set := "test-set-0"
		ys := NewWithFormat(zap.NewNop(), dir, "mocks", yaml.FormatYAML)
		for i := 0; i < 3; i++ {
			if err := ys.InsertMock(context.Background(), pruneHTTPMock(i), set); err != nil {
				t.Fatal(err)
			}
		}
		path := filepath.Join(dir, set, "mocks.yaml")
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		// mock-0: quoted name; mock-1: name moved after spec.
		s := strings.Replace(string(raw), "name: mock-0\n", "name: \"mock-0\"\n", 1)
		parts := strings.Split(s, "---\n")
		if len(parts) != 3 {
			t.Fatalf("expected 3 docs, got %d", len(parts))
		}
		parts[1] = strings.Replace(parts[1], "name: mock-1\n", "", 1) + "name: mock-1\n"
		if err := os.WriteFile(path, []byte(strings.Join(parts, "---\n")), 0o644); err != nil {
			t.Fatal(err)
		}

		if err := ys.PersistMockNoise(context.Background(), set, map[string]models.MockState{
			"mock-0": {Name: "mock-0", ReqBodyNoise: map[string][]string{"body.a": {}}},
			"mock-1": {Name: "mock-1", ReqBodyNoise: map[string][]string{"body.b": {}}},
		}); err != nil {
			t.Fatalf("PersistMockNoise: %v", err)
		}
		got := learnedReadBack(t, ys, set)
		if _, ok := got["mock-0"].Spec.ReqBodyNoise["body.a"]; !ok {
			t.Fatalf("quoted-name target mock-0 missing learned noise: %+v", got["mock-0"].Spec.ReqBodyNoise)
		}
		if _, ok := got["mock-1"].Spec.ReqBodyNoise["body.b"]; !ok {
			t.Fatalf("post-spec-name target mock-1 missing learned noise: %+v", got["mock-1"].Spec.ReqBodyNoise)
		}
	})

	t.Run("yaml_post_spec_duplicate_name_falls_back_and_fails", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		dir := t.TempDir()
		set := "test-set-0"
		ys := NewWithFormat(zap.NewNop(), dir, "mocks", yaml.FormatYAML)
		for i := 0; i < 3; i++ {
			if err := ys.InsertMock(context.Background(), pruneHTTPMock(i), set); err != nil {
				t.Fatal(err)
			}
		}
		path := filepath.Join(dir, set, "mocks.yaml")
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		parts := strings.Split(string(raw), "---\n")
		if len(parts) != 3 {
			t.Fatalf("expected 3 docs, got %d", len(parts))
		}
		// Duplicate top-level name: after spec on a non-last, non-target doc must
		// bypass the fast path and fail yaml.v3 unmarshal rather than fast-skipping.
		parts[1] = strings.Replace(parts[1], "name: mock-1\n", "name: mock-decoy\n", 1) + "name: mock-1\n"
		content := strings.Join(parts, "---\n")
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}

		err = ys.PersistMockNoise(context.Background(), set, map[string]models.MockState{
			"mock-0": {Name: "mock-0", ReqBodyNoise: map[string][]string{"body.a": {}}},
		})
		if err == nil || !strings.Contains(err.Error(), "already defined") {
			t.Fatalf("expected duplicate-key YAML error via full decode fallback, got: %v", err)
		}
	})

	t.Run("json_duplicate_case_and_post_spec_name", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		dir := t.TempDir()
		set := "test-set-0"
		ys := NewWithFormat(zap.NewNop(), dir, "mocks", yaml.FormatJSON)
		for i := 0; i < 4; i++ {
			if err := ys.InsertMock(context.Background(), pruneHTTPMock(i), set); err != nil {
				t.Fatal(err)
			}
		}
		path := filepath.Join(dir, set, "mocks.json")
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
		if len(lines) != 4 {
			t.Fatalf("expected 4 lines, got %d", len(lines))
		}
		// line 0: "name" after "spec"
		lines[0] = strings.TrimSuffix(strings.Replace(lines[0], `"name":"mock-0",`, "", 1), "}") + `,"name":"mock-0"}`
		// line 1: duplicate "name" before "spec" (last wins in encoding/json)
		lines[1] = strings.Replace(lines[1], `"name":"mock-1"`, `"name":"mock-decoy","name":"mock-1"`, 1)
		// line 2: case-variant "NAME" overriding earlier "name"
		lines[2] = strings.TrimSuffix(strings.Replace(lines[2], `"name":"mock-2"`, `"name":"mock-decoy2"`, 1), "}") + `,"NAME":"mock-2"}`
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		if err := ys.PersistMockNoise(context.Background(), set, map[string]models.MockState{
			"mock-0": {Name: "mock-0", ReqBodyNoise: map[string][]string{"body.a": {}}},
			"mock-1": {Name: "mock-1", ReqBodyNoise: map[string][]string{"body.b": {}}},
			"mock-2": {Name: "mock-2", ReqBodyNoise: map[string][]string{"body.c": {}}},
		}); err != nil {
			t.Fatalf("PersistMockNoise: %v", err)
		}
		got := learnedReadBack(t, ys, set)
		for name, field := range map[string]string{"mock-0": "body.a", "mock-1": "body.b", "mock-2": "body.c"} {
			if _, ok := got[name].Spec.ReqBodyNoise[field]; !ok {
				t.Fatalf("JSON target %s missing learned noise %s: %+v", name, field, got[name].Spec.ReqBodyNoise)
			}
		}
	})

	t.Run("json_corrupted_non_last_line_still_fails", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		dir := t.TempDir()
		set := "test-set-0"
		ys := NewWithFormat(zap.NewNop(), dir, "mocks", yaml.FormatJSON)
		for i := 0; i < 2; i++ {
			if err := ys.InsertMock(context.Background(), pruneHTTPMock(i), set); err != nil {
				t.Fatal(err)
			}
		}
		path := filepath.Join(dir, set, "mocks.json")
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
		broken := `{"version":"api.keploy.io/v1beta1","kind":"Http","name":"mock-broken","spec":{`
		content := strings.Join([]string{lines[0], broken, lines[1]}, "\n") + "\n"
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		err = ys.PersistMockNoise(context.Background(), set, map[string]models.MockState{
			"mock-0": {Name: "mock-0", ReqBodyNoise: map[string][]string{"body.x": {}}},
		})
		if err == nil {
			t.Fatal("expected PersistMockNoise to fail on corrupted non-last JSON line")
		}
		after, _ := os.ReadFile(path)
		if string(after) != content {
			t.Fatal("failed PersistMockNoise modified the mock file")
		}
	})

	t.Run("fault_in_standard_kind_keeps_debug_log_and_total_count", func(t *testing.T) {
		for _, format := range []yaml.Format{yaml.FormatYAML, yaml.FormatJSON} {
			t.Run(string(format), func(t *testing.T) {
				t.Setenv(provenswitch.Env, "")
				dir := t.TempDir()
				set := "test-set-0"
				core, logs := observer.New(zapcore.DebugLevel)
				ys := NewWithFormat(zap.New(core), dir, "mocks", format)
				for i := 0; i < 3; i++ {
					if err := ys.InsertMock(context.Background(), pruneHTTPMock(i), set); err != nil {
						t.Fatal(err)
					}
				}
				path := filepath.Join(dir, set, "mocks."+format.FileExtension())
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				// Inject a spec.fault into mock-1 (non-target, non-last, kind Http),
				// which decodeMocks/decodeMocksJSON skips at Debug ("kept as written")
				// and does NOT count in totalMocks.
				var patched string
				if format == yaml.FormatYAML {
					parts := strings.Split(string(raw), "---\n")
					parts[1] = strings.Replace(parts[1], "spec:\n", "spec:\n    fault:\n        kind: eof\n", 1)
					patched = strings.Join(parts, "---\n")
				} else {
					lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
					lines[1] = strings.Replace(lines[1], `"spec":{`, `"spec":{"fault":{"kind":"eof"},`, 1)
					patched = strings.Join(lines, "\n") + "\n"
				}
				if err := os.WriteFile(path, []byte(patched), 0o644); err != nil {
					t.Fatal(err)
				}

				if err := ys.PersistMockNoise(context.Background(), set, map[string]models.MockState{
					"mock-0": {Name: "mock-0", ReqBodyNoise: map[string][]string{"body.x": {}}},
				}); err != nil {
					t.Fatalf("PersistMockNoise: %v", err)
				}
				kept := logs.FilterMessageSnippet("kept as written").All()
				found := false
				for _, e := range kept {
					if e.Level == zapcore.DebugLevel && e.ContextMap()["mock"] == "mock-1" {
						found = true
					}
				}
				if !found {
					t.Fatalf("expected Debug 'kept as written' log for faulted mock-1, got %v", kept)
				}
				entries := logs.FilterMessage("persisted learned request-body noise onto mocks").All()
				if len(entries) != 1 || entries[0].ContextMap()["totalMocks"] != int64(2) {
					t.Fatalf("expected totalMocks=2 (excluding skipped faulted mock-1), got %v", entries)
				}
			})
		}
	})

	t.Run("binds_only_target_persists_with_fast_path", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		dir := t.TempDir()
		set := "test-set-0"
		ys := NewWithFormat(zap.NewNop(), dir, "mocks", yaml.FormatYAML)
		for i := 0; i < 4; i++ {
			if err := ys.InsertMock(context.Background(), pruneHTTPMock(i), set); err != nil {
				t.Fatal(err)
			}
		}
		// mock-1 has NO noise/variables of its own; it is only referenced by mock-2's Binds.
		states := map[string]models.MockState{
			"mock-2": {
				Name: "mock-2",
				Binds: map[string]models.MockVariables{
					"mock-1": {"tok": {Recorded: "abc", Bind: "body.token"}},
				},
			},
		}
		if _, err := ys.PersistLearned(context.Background(), set, states); err != nil {
			t.Fatalf("PersistLearned: %v", err)
		}
		got := learnedReadBack(t, ys, set)
		if v, ok := got["mock-1"].Spec.Variables["tok"]; !ok || v.Bind != "body.token" {
			t.Fatalf("binds-only target mock-1 missing variable: %+v", got["mock-1"].Spec.Variables)
		}
	})

	t.Run("header_parser_edge_cases", func(t *testing.T) {
		cases := []struct {
			desc   string
			format yaml.Format
			raw    string
			wantOK bool
			wantN  string
			wantK  models.Kind
		}{
			{"yaml standard", yaml.FormatYAML, "version: api.keploy.io/v1beta1\nkind: MySQL\nname: mock-42\nspec:\n    foo: bar\n", true, "mock-42", models.MySQL},
			{"yaml leading comment", yaml.FormatYAML, "# note\nkind: Http\nname: mock-1\nspec:\n    a: 1\n", true, "mock-1", models.HTTP},
			{"yaml crlf", yaml.FormatYAML, "kind: Http\r\nname: mock-1\r\nspec:\r\n    a: 1\r\n", true, "mock-1", models.HTTP},
			{"yaml default key allowed", yaml.FormatYAML, "kind: Http\nname: mock-1\nspec:\n    default: ok\n", true, "mock-1", models.HTTP},
			{"yaml inline comment rejected", yaml.FormatYAML, "kind: Http\nname: mock-1 # hi\nspec:\n", false, "", ""},
			{"yaml quoted name rejected", yaml.FormatYAML, "kind: Http\nname: \"mock-1\"\nspec:\n", false, "", ""},
			{"yaml null name rejected", yaml.FormatYAML, "kind: Http\nname: null\nspec:\n", false, "", ""},
			{"yaml missing space after colon", yaml.FormatYAML, "kind: Http\nname:mock-1\nspec:\n", false, "", ""},
			{"yaml duplicate name rejected", yaml.FormatYAML, "kind: Http\nname: mock-1\nname: mock-2\nspec:\n", false, "", ""},
			{"yaml name after spec rejected", yaml.FormatYAML, "kind: Http\nspec:\n    a: 1\nname: mock-1\n", false, "", ""},
			{"yaml post-spec duplicate name rejected", yaml.FormatYAML, "kind: Http\nname: mock-a\nspec:\n    a: 1\nname: mock-b\n", false, "", ""},
			{"yaml multiline name continuation rejected", yaml.FormatYAML, "kind: Http\nname: mock-0\n  continued\nspec:\n", false, "", ""},
			{"yaml unknown key before spec rejected", yaml.FormatYAML, "curl: \"multi\nkind: Http\nname: mock-fake\nspec:\n\"\n", false, "", ""},
			{"yaml flow spec rejected", yaml.FormatYAML, "kind: Http\nname: mock-1\nspec: {fault: {kind: eof}}\n", false, "", ""},
			{"yaml spec fault rejected", yaml.FormatYAML, "kind: Http\nname: mock-1\nspec:\n    fault:\n        kind: eof\n", false, "", ""},
			{"yaml merge key rejected", yaml.FormatYAML, "kind: Http\nname: mock-1\nspec:\n    <<: *base\n", false, "", ""},
			{"json standard", yaml.FormatJSON, `{"version":"v1","kind":"MySQL","name":"mock-9","spec":{"a":1}}`, true, "mock-9", models.MySQL},
			{"json post-spec name handled", yaml.FormatJSON, `{"version":"v1","kind":"Http","spec":{"a":1},"name":"mock-9"}`, true, "mock-9", models.HTTP},
			{"json duplicate name last wins", yaml.FormatJSON, `{"version":"v1","kind":"Http","name":"mock-a","name":"mock-b","spec":{"a":1}}`, true, "mock-b", models.HTTP},
			{"json case-variant name handled", yaml.FormatJSON, `{"version":"v1","kind":"Http","name":"mock-a","NAME":"mock-b","spec":{"a":1}}`, true, "mock-b", models.HTTP},
			{"json spec fault rejected", yaml.FormatJSON, `{"version":"v1","kind":"Http","name":"mock-9","spec":{"fault":{"kind":"eof"}}}`, false, "", ""},
			{"json spec escaped fault rejected", yaml.FormatJSON, `{"version":"v1","kind":"Http","name":"mock-9","spec":{"\u0066ault":{"kind":"eof"}}}`, false, "", ""},
			{"json broken syntax rejected", yaml.FormatJSON, `{"version":"v1","kind":"Http","name":"mock-9","spec":{`, false, "", ""},
			{"json non-object rejected", yaml.FormatJSON, `[1,2,3]`, false, "", ""},
		}
		for _, tc := range cases {
			t.Run(tc.desc, func(t *testing.T) {
				n, k, ok := mockDocHeader([]byte(tc.raw), tc.format)
				if ok != tc.wantOK {
					t.Fatalf("ok = %v, want %v (got name=%q kind=%q)", ok, tc.wantOK, n, k)
				}
				if ok && (n != tc.wantN || k != tc.wantK) {
					t.Fatalf("got (%q, %q), want (%q, %q)", n, k, tc.wantN, tc.wantK)
				}
			})
		}
	})
}

// TestPersistMockNoise_LargeSetScale benchmarks PersistMockNoise on a large
// synthetic recording (default 100,000 mocks, 1,000 changed; configurable via
// KEPLOY_PERSIST_SCALE_COUNT / KEPLOY_PERSIST_SCALE_CHANGED /
// KEPLOY_PERSIST_SCALE_ROWS) and asserts that every unchanged document comes
// through byte-for-byte identical while every changed mock carries the merged
// noise. Opt-in via KEPLOY_PERSIST_SCALE_TEST=1.
func TestPersistMockNoise_LargeSetScale(t *testing.T) {
	if os.Getenv("KEPLOY_PERSIST_SCALE_TEST") != "1" {
		t.Skip("set KEPLOY_PERSIST_SCALE_TEST=1 to run the large-set scale benchmark")
	}
	clearRegistry(t)
	pulsarKind := models.Kind("Pulsar")
	type pulsarSchema struct {
		Metadata         map[string]string `yaml:"metadata"`
		Requests         []models.Payload  `yaml:"requests,omitempty"`
		Responses        []models.Payload  `yaml:"responses,omitempty"`
		CreatedAt        int64             `yaml:"created,omitempty"`
		ReqTimestampMock time.Time         `yaml:"reqTimestampMock,omitempty"`
		ResTimestampMock time.Time         `yaml:"resTimestampMock,omitempty"`
	}
	RegisterMockYAMLMapper(pulsarKind, MockYAMLMapper{
		Encode: func(mock *models.Mock, doc *yaml.NetworkTrafficDoc) error {
			return doc.Spec.Encode(pulsarSchema{
				Metadata:         mock.Spec.Metadata,
				Requests:         mock.Spec.GenericRequests,
				Responses:        mock.Spec.GenericResponses,
				CreatedAt:        mock.Spec.Created,
				ReqTimestampMock: mock.Spec.ReqTimestampMock,
				ResTimestampMock: mock.Spec.ResTimestampMock,
			})
		},
		Decode: func(doc *yaml.NetworkTrafficDoc, mock *models.Mock) error {
			var s pulsarSchema
			if err := doc.Spec.Decode(&s); err != nil {
				return err
			}
			mock.Spec = models.MockSpec{
				Metadata:         s.Metadata,
				GenericRequests:  s.Requests,
				GenericResponses: s.Responses,
				Created:          s.CreatedAt,
				ReqTimestampMock: s.ReqTimestampMock,
				ResTimestampMock: s.ResTimestampMock,
			}
			return nil
		},
	})

	totalMocks := 100000
	if v := os.Getenv("KEPLOY_PERSIST_SCALE_COUNT"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			t.Fatalf("invalid KEPLOY_PERSIST_SCALE_COUNT=%q", v)
		}
		totalMocks = n
	}
	changedCount := 1000
	if v := os.Getenv("KEPLOY_PERSIST_SCALE_CHANGED"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			t.Fatalf("invalid KEPLOY_PERSIST_SCALE_CHANGED=%q", v)
		}
		changedCount = n
	}
	if changedCount > totalMocks/2 {
		changedCount = max(1, totalMocks/10)
	}
	mysqlRows := 1
	if v := os.Getenv("KEPLOY_PERSIST_SCALE_ROWS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			t.Fatalf("invalid KEPLOY_PERSIST_SCALE_ROWS=%q", v)
		}
		mysqlRows = n
	}
	provenVal := os.Getenv("KEPLOY_PERSIST_SCALE_PROVEN")
	t.Setenv(provenswitch.Env, provenVal)

	mysqlSample := pruneMySQLMock(0, mysqlRows)
	mysqlBytes, err := encodeTemplateYAML(mysqlSample)
	if err != nil {
		t.Fatalf("encode mysql template: %v", err)
	}
	pulsarPayload := base64.StdEncoding.EncodeToString([]byte(strings.Repeat(`{"topic":"orders","seq":123456,"ts":1700000000,"payload":"abcdefghij"}`, 22)))
	pulsarSample := &models.Mock{
		Version: models.GetVersion(),
		Kind:    pulsarKind,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "topic": "persistent://public/default/events"},
			GenericRequests: []models.Payload{{
				Origin:  models.FromClient,
				Message: []models.OutputBinary{{Type: "binary", Data: pulsarPayload}},
			}},
			GenericResponses: []models.Payload{{
				Origin:  models.FromServer,
				Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString([]byte("SEND_RECEIPT_OK"))}},
			}},
			Created:          pruneT0.Unix(),
			ReqTimestampMock: pruneT0,
			ResTimestampMock: pruneT0.Add(time.Millisecond),
		},
	}
	pulsarBytes, err := encodeTemplateYAML(pulsarSample)
	if err != nil {
		t.Fatalf("encode pulsar template: %v", err)
	}
	httpBody := fmt.Sprintf(`{"request_id":"req-0","items":%q}`, strings.Repeat("x", 1500))
	httpSample := noiseTestMock(httpBody)
	httpSample.Spec.ReqTimestampMock = pruneT0
	httpSample.Spec.ResTimestampMock = pruneT0.Add(time.Millisecond)
	httpBytes, err := encodeTemplateYAML(httpSample)
	if err != nil {
		t.Fatalf("encode http template: %v", err)
	}

	dir := t.TempDir()
	set := "test-set-0"
	setDir := filepath.Join(dir, set)
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mockPath := filepath.Join(setDir, "mocks.yaml")

	changedSet := make(map[int]bool, changedCount)
	states := make(map[string]models.MockState, changedCount)
	stride := max(1, totalMocks/changedCount)
	for i := 0; i < totalMocks && len(changedSet) < changedCount; i += stride {
		changedSet[i] = true
		name := fmt.Sprintf("mock-%d", i)
		states[name] = models.MockState{
			Name:         name,
			ReqBodyNoise: map[string][]string{"body.learned_field": {}},
		}
	}

	f, err := os.Create(mockPath)
	if err != nil {
		t.Fatal(err)
	}
	bw := bufio.NewWriterSize(f, 1<<20)
	if v := utils.GetVersionAsComment(); v != "" {
		_, _ = bw.WriteString(v)
	}
	for i := 0; i < totalMocks; i++ {
		if i > 0 {
			_, _ = bw.WriteString("---\n")
		}
		var tmpl []byte
		r := i % 100
		switch {
		case r < 62:
			tmpl = mysqlBytes
		case r < 92:
			tmpl = pulsarBytes
		default:
			tmpl = httpBytes
		}
		name := fmt.Sprintf("mock-%d", i)
		doc := bytes.Replace(tmpl, []byte("name: mock-template\n"), []byte("name: "+name+"\n"), 1)
		if !changedSet[i] && i%500 == 0 {
			doc = append(doc[:len(doc):len(doc)], []byte("# hand-note-"+name+"\n")...)
		}
		if _, err := bw.Write(doc); err != nil {
			t.Fatal(err)
		}
	}
	if err := bw.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	beforeInfo, err := os.Stat(mockPath)
	if err != nil {
		t.Fatal(err)
	}
	origCopyPath := filepath.Join(dir, "mocks-before.yaml")
	if err := copyFileForTest(mockPath, origCopyPath); err != nil {
		t.Fatal(err)
	}

	runtime.GC()
	var memBefore runtime.MemStats
	runtime.ReadMemStats(&memBefore)

	ys := NewWithFormat(zap.NewNop(), dir, "mocks", yaml.FormatYAML)
	start := time.Now()
	if err := ys.PersistMockNoise(context.Background(), set, states); err != nil {
		t.Fatalf("PersistMockNoise: %v", err)
	}
	elapsed := time.Since(start)

	var memAfter runtime.MemStats
	runtime.ReadMemStats(&memAfter)
	afterInfo, err := os.Stat(mockPath)
	if err != nil {
		t.Fatal(err)
	}

	t.Logf("SCALE_METRIC mocks=%d rows=%d changed=%d proven=%q before_bytes=%d after_bytes=%d elapsed_ms=%d elapsed=%s total_alloc_mb=%.1f heap_inuse_mb=%.1f num_gc=%d",
		totalMocks, mysqlRows, len(changedSet), provenVal,
		beforeInfo.Size(), afterInfo.Size(),
		elapsed.Milliseconds(), elapsed.Round(time.Millisecond),
		float64(memAfter.TotalAlloc-memBefore.TotalAlloc)/(1024*1024),
		float64(memAfter.HeapInuse)/(1024*1024),
		memAfter.NumGC-memBefore.NumGC)

	origR, err := yaml.NewMockReader(context.Background(), zap.NewNop(), dir, "mocks-before")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = origR.Close() }()
	afterR, err := yaml.NewMockReader(context.Background(), zap.NewNop(), setDir, "mocks")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = afterR.Close() }()

	unchangedChecked, changedChecked, mismatches := 0, 0, 0
	for i := 0; i < totalMocks; i++ {
		bDoc, err := origR.ReadNextDocument()
		if err != nil {
			t.Fatalf("orig doc %d: %v", i, err)
		}
		aDoc, err := afterR.ReadNextDocument()
		if err != nil {
			t.Fatalf("after doc %d: %v", i, err)
		}
		if changedSet[i] {
			changedChecked++
			if !bytes.Contains(aDoc, []byte("body.learned_field")) {
				t.Fatalf("changed mock-%d missing learned noise", i)
			}
		} else {
			unchangedChecked++
			if !bytes.Equal(aDoc, bDoc) {
				mismatches++
				if mismatches <= 3 {
					t.Logf("verbatim mismatch at mock-%d (before=%d bytes, after=%d bytes)", i, len(bDoc), len(aDoc))
				}
			}
		}
	}
	t.Logf("SCALE_VERIFY unchanged_checked=%d changed_checked=%d verbatim_mismatches=%d",
		unchangedChecked, changedChecked, mismatches)
	if mismatches > 0 {
		t.Fatalf("%d of %d unchanged documents were NOT copied verbatim", mismatches, unchangedChecked)
	}
}

func encodeTemplateYAML(m *models.Mock) ([]byte, error) {
	cp := *m
	cp.Name = "mock-template"
	doc, err := EncodeMock(&cp, zap.NewNop())
	if err != nil {
		return nil, err
	}
	return yaml.MarshalDoc(yaml.FormatYAML, doc)
}

func copyFileForTest(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()
	if _, err := bufio.NewReaderSize(in, 1<<20).WriteTo(out); err != nil {
		return err
	}
	return out.Close()
}

// TestPersistMockNoise_ReadMarkMovesPastFastCopiedMocks verifies that a
// recorded read offset mark advances accurately through a noise write-back
// even when mocks appended past the mark take the zero-decode header fast path
// (preserving the exact byte offset where the first unread mock starts).
func TestPersistMockNoise_ReadMarkMovesPastFastCopiedMocks(t *testing.T) {
	for _, format := range []yaml.Format{yaml.FormatYAML, yaml.FormatJSON} {
		t.Run(string(format), func(t *testing.T) {
			dir := t.TempDir()
			set := "set-0"
			ys := NewWithFormat(zap.NewNop(), dir, "mocks", format)
			for i := 0; i < 6; i++ {
				if err := ys.InsertMock(context.Background(), pruneHTTPMock(i), set); err != nil {
					t.Fatal(err)
				}
			}
			setDir := filepath.Join(dir, set)
			path := filepath.Join(setDir, "mocks."+format.FileExtension())
			read, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			ys.noteRead(setDir, "mocks", read) // replay read mock-0..mock-5
			for i := 6; i < 10; i++ {          // appended after that read
				if err := ys.InsertMock(context.Background(), pruneHTTPMock(i), set); err != nil {
					t.Fatal(err)
				}
			}
			if err := ys.PersistMockNoise(context.Background(), set, map[string]models.MockState{
				"mock-0": {Name: "mock-0", ReqBodyNoise: map[string][]string{"body.req_id": {}}},
			}); err != nil {
				t.Fatal(err)
			}
			now, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			s := string(data)
			var want int
			if format == yaml.FormatYAML {
				i := strings.Index(s, "name: mock-6\n")
				if i < 0 {
					t.Fatalf("mock-6 not found in rewritten YAML")
				}
				want = strings.LastIndex(s[:i], "---\n")
			} else {
				i := strings.Index(s, `"name":"mock-6"`)
				if i < 0 {
					t.Fatalf("mock-6 not found in rewritten JSON")
				}
				want = strings.LastIndex(s[:i], "\n") + 1
			}
			if got := ys.readUpTo(setDir, "mocks", now); got != int64(want) {
				t.Fatalf("read mark after write-back = %d, want %d (offset of mock-6)", got, want)
			}
		})
	}
}

// TestPersistMockNoise_YAMLVersionDecoyFallsBackAndPersistsTarget verifies
// that a multi-line quoted version scalar containing a decoy `name:` line is
// rejected by mockDocHeaderYAML (via isSimpleVersionScalar) so PersistMockNoise
// decodes the document via yaml.v3 and persists learned noise onto the real
// target mock.
func TestPersistMockNoise_YAMLVersionDecoyFallsBackAndPersistsTarget(t *testing.T) {
	dir := t.TempDir()
	set := "test-set-0"
	setDir := filepath.Join(dir, set)
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// In YAML, version is a double-quoted multi-line scalar whose body holds a
	// decoy "name: decoy" line; the only real top-level name key is "name : real"
	// after spec:. Without isSimpleVersionScalar, mockDocHeaderYAML would read
	// "decoy" and fast-copy the document without persisting noise onto "real".
	doc0 := "" +
		"version: \"x\n" +
		"name: decoy\n" +
		"# \"\n" +
		"kind: Http\n" +
		"spec:\n" +
		"    metadata: {}\n" +
		"    req:\n" +
		"        method: GET\n" +
		"        proto_major: 1\n" +
		"        proto_minor: 1\n" +
		"        url: http://svc.example/v1/version-decoy\n" +
		"        header:\n" +
		"            Host: svc.example\n" +
		"        body: \"\"\n" +
		"    resp:\n" +
		"        status_code: 200\n" +
		"        header: {}\n" +
		"        body: ok\n" +
		"name : real\n"

	if name, kind, ok := mockDocHeaderYAML([]byte(doc0)); ok {
		t.Fatalf("mockDocHeaderYAML accepted multi-line quoted version decoy: name=%q kind=%q", name, kind)
	}

	tailDoc := "" +
		"version: api.keploy.io/v1beta1\n" +
		"kind: Http\n" +
		"name: mock-tail\n" +
		"spec:\n" +
		"    metadata: {}\n" +
		"    req:\n" +
		"        method: GET\n" +
		"        proto_major: 1\n" +
		"        proto_minor: 1\n" +
		"        url: http://svc.example/v1/tail\n" +
		"        header:\n" +
		"            Host: svc.example\n" +
		"        body: \"\"\n" +
		"    resp:\n" +
		"        status_code: 200\n" +
		"        header: {}\n" +
		"        body: ok\n"

	fileContent := doc0 + "---\n" + tailDoc
	if err := os.WriteFile(filepath.Join(setDir, "mocks.yaml"), []byte(fileContent), 0o600); err != nil {
		t.Fatal(err)
	}

	ys := NewWithFormat(zap.NewNop(), dir, "mocks", yaml.FormatYAML)
	if err := ys.PersistMockNoise(context.Background(), set, map[string]models.MockState{
		"real": {Name: "real", ReqBodyNoise: map[string][]string{"body.learned_id": {}}},
	}); err != nil {
		t.Fatalf("PersistMockNoise: %v", err)
	}

	ctx := context.Background()
	unfiltered, err := ys.GetUnFilteredMocks(ctx, set, models.BaseTime, models.BaseTime.AddDate(100, 0, 0), nil, nil)
	if err != nil {
		t.Fatalf("GetUnFilteredMocks: %v", err)
	}
	filtered, err := ys.GetFilteredMocks(ctx, set, models.BaseTime, models.BaseTime.AddDate(100, 0, 0), nil, nil)
	if err != nil {
		t.Fatalf("GetFilteredMocks: %v", err)
	}
	got := map[string]*models.Mock{}
	for _, m := range append(unfiltered, filtered...) {
		got[m.Name] = m
	}
	m, ok := got["real"]
	if !ok {
		t.Fatalf("expected mock \"real\" after write-back, got keys %v", got)
	}
	if _, ok := m.Spec.ReqBodyNoise["body.learned_id"]; !ok {
		t.Fatalf("mock \"real\" lost learned noise: %+v", m.Spec.ReqBodyNoise)
	}
}

// TestPersistMockNoise_NDJSONCallSiteUsesFastPath verifies behaviourally that
// PersistMockNoise's NDJSON pass goes through nextDocForPersist's zero-decode
// fast path: a non-target, non-last NDJSON line whose top-level envelope parses
// but whose protocol spec fails to decode is copied verbatim instead of failing
// the write-back.
func TestPersistMockNoise_NDJSONCallSiteUsesFastPath(t *testing.T) {
	dir := t.TempDir()
	set := "set-0"
	ys := NewWithFormat(zap.NewNop(), dir, "mocks", yaml.FormatJSON)
	for i := 0; i < 3; i++ {
		if err := ys.InsertMock(context.Background(), pruneHTTPMock(i), set); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(dir, set, "mocks."+yaml.FormatJSON.FileExtension())
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(data), "\n")
	edited := -1
	for i, l := range lines {
		if !strings.Contains(l, `"mock-1"`) {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("line %d: %v", i, err)
		}
		spec, ok := m["spec"].(map[string]any)
		if !ok {
			t.Fatalf("line %d has no object spec", i)
		}
		spec["req"] = 5 // envelope parses; spec does not decode
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		lines[i], edited = string(b), i
	}
	if edited < 0 {
		t.Fatalf("mock-1 line not found")
	}
	want := lines[edited]
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ys.PersistMockNoise(context.Background(), set, map[string]models.MockState{
		"mock-0": {Name: "mock-0", ReqBodyNoise: map[string][]string{"body.req_id": {}}},
	}); err != nil {
		t.Fatalf("PersistMockNoise (fast path must copy the non-target line): %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(after), want+"\n") {
		t.Fatalf("non-target line not kept verbatim")
	}
	if !strings.Contains(string(after), "body.req_id") {
		t.Fatalf("target noise not written")
	}
}
