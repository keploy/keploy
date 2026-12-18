// Package validate implements `keploy validate`: a read-only check
// of a recorded test-set tree (tests, mocks, mappings) that reports
// malformed files and inconsistent references with a suggested next
// step, without starting the application, Docker, or the agent.
// Decoding reuses the same readers replay uses (platform/yaml
// testdb/mockdb/mapdb codecs), so anything counted malformed here is
// malformed there too — plus the conditions replay tolerates
// silently (empty test files it skips, a truncated gob tail it
// accepts), which are exactly what this command exists to surface.
package validate

import (
	"bufio"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"go.keploy.io/server/v3/pkg/models"
	pyaml "go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/platform/yaml/mapdb"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.keploy.io/server/v3/pkg/platform/yaml/testdb"
	"go.uber.org/zap"
	gyaml "gopkg.in/yaml.v3"
)

// Severity of a Finding. Errors fail validation; warnings are
// reported but leave the exit status at 0.
type Severity string

const (
	SeverityError Severity = "error"
	SeverityWarn  Severity = "warn"
)

// Finding is one problem (or risk) found in the recording tree.
type Finding struct {
	Severity Severity `json:"severity"`
	Path     string   `json:"path"`
	Message  string   `json:"message"`
	NextStep string   `json:"nextStep,omitempty"`
}

// Result is the outcome of validating one keploy directory.
type Result struct {
	Sets         []string  `json:"sets"`
	TestsChecked int       `json:"testsChecked"`
	MocksChecked int       `json:"mocksChecked"`
	Findings     []Finding `json:"findings"`
}

// Failed reports whether any error-severity finding exists.
func (r Result) Failed() bool {
	for _, f := range r.Findings {
		if f.Severity == SeverityError {
			return true
		}
	}
	return false
}

// RenderText renders findings as stable lines plus a summary line.
func RenderText(r Result) string {
	var b strings.Builder
	for _, f := range r.Findings {
		fmt.Fprintf(&b, "%s %s: %s\n", strings.ToUpper(string(f.Severity)), f.Path, f.Message)
		if f.NextStep != "" {
			fmt.Fprintf(&b, "  -> %s\n", f.NextStep)
		}
	}
	fmt.Fprintf(&b, "summary: %d set(s), %d test(s), %d mock(s), %d finding(s)\n",
		len(r.Sets), r.TestsChecked, r.MocksChecked, len(r.Findings))
	return b.String()
}

const (
	// maxValidateFileBytes bounds any single recording file read, so a
	// hostile or corrupt tree cannot exhaust memory (the same reason
	// replay bounds its report reads).
	maxValidateFileBytes = 64 << 20
	nextRerecord         = "re-record the test set (keploy record), or restore the file from version control"
)

// errFileTooLarge marks a readCapped refusal for size alone. The
// file may be perfectly valid — a busy set's mocks.yaml can exceed
// the bound legitimately — validate simply did not look at it, so
// callers report it as a warning, never an error.
var errFileTooLarge = errors.New("file exceeds the validation size bound")

func tooLargeErr(path string, size int64) error {
	return fmt.Errorf("%w: %s is %d bytes, over the %d-byte validation bound", errFileTooLarge, path, size, maxValidateFileBytes)
}

func readCapped(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file")
	}
	if info.Size() > maxValidateFileBytes {
		return nil, tooLargeErr(path, info.Size())
	}
	return os.ReadFile(path)
}

// addReadError reports a readCapped failure for the file called
// `what` (a noun phrase: "test case", "mocks", "mappings").
// Oversize is a warning — the file was skipped, not found broken —
// so a healthy oversized recording does not fail validation;
// anything else stays an error with the re-record next step.
func addReadError(add func(Severity, string, string, string), rel, what string, err error) {
	if errors.Is(err, errFileTooLarge) {
		add(SeverityWarn, rel,
			fmt.Sprintf("%s skipped, not validated: %v", what, err),
			"recordings may legitimately exceed the bound; split into smaller sets to validate, or ignore while replay is healthy")
		return
	}
	add(SeverityError, rel, fmt.Sprintf("cannot read %s: %v", what, err), nextRerecord)
}

// Validate checks every test-set-* directory under root (the keploy
// directory itself, containing test-set-*/). It only reads.
func Validate(root string) Result {
	logger := zap.NewNop()
	result := Result{Findings: []Finding{}}
	add := func(sev Severity, path, msg, next string) {
		result.Findings = append(result.Findings, Finding{Severity: sev, Path: path, Message: msg, NextStep: next})
	}

	entries, err := os.ReadDir(root)
	if err != nil {
		add(SeverityError, root, fmt.Sprintf("cannot read the keploy directory: %v", err),
			"pass --path pointing at the project root or its keploy folder, in a directory where a recording exists")
		return result
	}
	sets := []string{}
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "test-set-") {
			sets = append(sets, e.Name())
		}
	}
	sort.Strings(sets)
	result.Sets = sets
	if len(sets) == 0 {
		add(SeverityError, root, "no test-set-* folders found",
			"record first (keploy record -c \"<app command>\"), or check --path")
		return result
	}

	for _, set := range sets {
		validateSet(logger, filepath.Join(root, set), set, &result)
	}
	return result
}

func validateSet(logger *zap.Logger, dir, set string, result *Result) {
	add := func(sev Severity, sub, msg, next string) {
		result.Findings = append(result.Findings, Finding{
			Severity: sev, Path: filepath.Join(set, sub), Message: msg, NextStep: next,
		})
	}

	testNames, testFiles := validateTests(logger, filepath.Join(dir, "tests"), set, result, add)
	mockNames, mocksComplete := validateMocks(filepath.Join(dir, "mocks.yaml"), filepath.Join(dir, "mocks.json"),
		filepath.Join(dir, "mocks.gob"), set, result, add)
	_ = testNames
	validateMappings(logger, dir, set, mockNames, mocksComplete, testFiles, add)
}

// validateTests decodes every test file with the same reader replay
// uses. It returns the decoded test names and the file basenames.
func validateTests(logger *zap.Logger, testsDir, set string, result *Result,
	add func(Severity, string, string, string)) (map[string]bool, map[string]bool) {
	names := map[string]bool{}
	files := map[string]bool{}
	entries, err := os.ReadDir(testsDir)
	if err != nil {
		add(SeverityError, "tests", fmt.Sprintf("cannot read the tests directory: %v", err), nextRerecord)
		return names, files
	}
	byBase := map[string][]string{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		ext := filepath.Ext(name)
		if ext != ".yaml" && ext != ".yml" && ext != ".json" {
			continue
		}
		base := strings.TrimSuffix(name, ext)
		byBase[base] = append(byBase[base], name)
		files[base] = true
	}
	for _, group := range byBase {
		if len(group) > 1 {
			sort.Strings(group)
			add(SeverityError, filepath.Join("tests", group[0]),
				fmt.Sprintf("the same test case exists in %d formats (%s); which one replay loads is ambiguous", len(group), strings.Join(group, ", ")),
				"keep one format per test case and delete the other")
		}
	}

	var fileNames []string
	for _, e := range entries {
		if !e.IsDir() {
			fileNames = append(fileNames, e.Name())
		}
	}
	sort.Strings(fileNames)
	for _, name := range fileNames {
		ext := filepath.Ext(name)
		if ext != ".yaml" && ext != ".yml" && ext != ".json" {
			continue
		}
		rel := filepath.Join("tests", name)
		data, err := readCapped(filepath.Join(testsDir, name))
		if err != nil {
			addReadError(add, rel, "test case", err)
			continue
		}
		if len(strings.TrimSpace(string(data))) == 0 {
			add(SeverityError, rel, "test case file is empty (replay silently skips it)", nextRerecord)
			continue
		}
		format := pyaml.FormatYAML
		if ext == ".json" {
			format = pyaml.FormatJSON
		}
		tc, err := decodeTestCase(logger, format, data)
		if err != nil {
			add(SeverityError, rel, fmt.Sprintf("malformed test case: %v", err), nextRerecord)
			continue
		}
		result.TestsChecked++
		if tc.Name != "" {
			names[tc.Name] = true
		}
	}
	return names, files
}

func decodeTestCase(logger *zap.Logger, format pyaml.Format, data []byte) (*models.TestCase, error) {
	if format == pyaml.FormatJSON {
		var jd pyaml.NetworkTrafficDocJSON
		if err := json.Unmarshal(data, &jd); err != nil {
			return nil, err
		}
		return testdb.DecodeJSON(&jd, logger)
	}
	doc, err := pyaml.UnmarshalDoc(format, data)
	if err != nil {
		return nil, err
	}
	if doc == nil {
		return nil, errors.New("empty document")
	}
	return testdb.Decode(doc, logger)
}

// validateMocks decodes whichever mock files exist and returns the
// set of mock names they define.
// validateMocks decodes every mocks file present and returns the
// collected mock names plus whether every file decoded in full.
// The completeness flag gates validateMappings' missing-reference
// check: when a mocks file could not be read or decoded, the name
// set is known-incomplete and "not in the mock set" findings would
// be false positives for mocks that exist but were not decoded.
func validateMocks(yamlPath, jsonPath, gobPath, set string, result *Result,
	add func(Severity, string, string, string)) (map[string]bool, bool) {
	names := map[string]bool{}
	present := 0
	for _, p := range []string{yamlPath, jsonPath, gobPath} {
		if _, err := os.Stat(p); err == nil {
			present++
		}
	}
	if present == 0 {
		add(SeverityWarn, "mocks.yaml", "no mocks file (mocks.yaml, mocks.json or mocks.gob) in this set",
			"a set recorded with dependency calls should have one; re-record if replay reports no_mocks")
		// No file at all: referenced mocks really are absent.
		return names, true
	}
	complete := true
	if present > 1 {
		add(SeverityWarn, "mocks.yaml", "multiple mock files coexist (yaml/json/gob); which one replay loads depends on format detection",
			"keep one mock format per set and remove the others")
	}

	collect := func(mocks []*models.Mock, rel string) {
		for _, m := range mocks {
			result.MocksChecked++
			if names[m.Name] {
				add(SeverityWarn, rel, fmt.Sprintf("duplicate mock name %q", m.Name),
					"names must be unique within a set; re-record or rename by hand")
				continue
			}
			names[m.Name] = true
		}
	}

	if _, err := os.Stat(yamlPath); err == nil {
		data, err := readCapped(yamlPath)
		if err != nil {
			addReadError(add, "mocks.yaml", "mocks", err)
			complete = false
		} else if len(strings.TrimSpace(string(data))) == 0 {
			add(SeverityError, "mocks.yaml", "mocks file is empty", nextRerecord)
			complete = false
		} else {
			docs, err := decodeYAMLDocs(data)
			if err != nil {
				add(SeverityError, "mocks.yaml", fmt.Sprintf("malformed mocks YAML (doc %v): %v", errDocIndex(err), err), nextRerecord)
				complete = false
			} else {
				mocks, err := mockdb.DecodeMocks(docs, zap.NewNop())
				if err != nil {
					add(SeverityError, "mocks.yaml", fmt.Sprintf("cannot decode mocks: %v", err), nextRerecord)
					complete = false
				} else {
					collect(mocks, "mocks.yaml")
				}
			}
		}
	}

	if _, err := os.Stat(jsonPath); err == nil {
		data, err := readCapped(jsonPath)
		if err != nil {
			addReadError(add, "mocks.json", "mocks", err)
			complete = false
		} else {
			docs, err := decodeJSONDocs(data)
			if err != nil {
				add(SeverityError, "mocks.json", fmt.Sprintf("malformed mocks JSON: %v", err), nextRerecord)
				complete = false
			} else {
				mocks, err := mockdb.DecodeMocksJSON(docs, zap.NewNop())
				if err != nil {
					add(SeverityError, "mocks.json", fmt.Sprintf("cannot decode mocks: %v", err), nextRerecord)
					complete = false
				} else {
					collect(mocks, "mocks.json")
				}
			}
		}
	}

	if _, err := os.Stat(gobPath); err == nil {
		if !validateGobMocks(gobPath, set, result, add, collect) {
			complete = false
		}
	}
	return names, complete
}

type docError struct {
	index int
	err   error
}

func (e *docError) Error() string { return e.err.Error() }
func (e *docError) Unwrap() error { return e.err }

func errDocIndex(err error) int {
	var de *docError
	if errors.As(err, &de) {
		return de.index
	}
	return -1
}

// decodeYAMLDocs splits a multi-document YAML mock file the way
// mockdb's reader does (one NetworkTrafficDoc per document).
func decodeYAMLDocs(data []byte) ([]*pyaml.NetworkTrafficDoc, error) {
	dec := gyaml.NewDecoder(strings.NewReader(string(data)))
	var docs []*pyaml.NetworkTrafficDoc
	for i := 0; ; i++ {
		var doc pyaml.NetworkTrafficDoc
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, &docError{index: i, err: err}
		}
		docCopy := doc
		docs = append(docs, &docCopy)
	}
	return docs, nil
}

func decodeJSONDocs(data []byte) ([]*pyaml.NetworkTrafficDocJSON, error) {
	// A JSON mock file is either one array of documents or a stream of
	// concatenated objects; accept both, malformed either way is an error.
	var arr []*pyaml.NetworkTrafficDocJSON
	if err := json.Unmarshal(data, &arr); err == nil {
		return arr, nil
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	var docs []*pyaml.NetworkTrafficDocJSON
	for {
		var doc pyaml.NetworkTrafficDocJSON
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
		docCopy := doc
		docs = append(docs, &docCopy)
	}
	if len(docs) == 0 {
		return nil, errors.New("no JSON documents")
	}
	return docs, nil
}

// validateGobMocks mirrors mockdb's gob reader (magic header, then a
// gob stream of Mock values) but reports a truncated tail as a
// finding instead of accepting it the way replay does.
// validateGobMocks decodes the gob stream into collect and
// reports whether the file decoded in full. A truncated tail
// still collects the mocks decoded before the cut but reports
// incomplete, so mapping references to the lost mocks are not
// falsely reported missing.
func validateGobMocks(gobPath, set string, result *Result,
	add func(Severity, string, string, string), collect func([]*models.Mock, string)) bool {

	if info, err := os.Stat(gobPath); err == nil && info.Size() > maxValidateFileBytes {
		addReadError(add, "mocks.gob", "mocks", tooLargeErr(gobPath, info.Size()))
		return false
	}

	f, err := os.Open(gobPath)
	if err != nil {
		add(SeverityError, "mocks.gob", fmt.Sprintf("cannot read mocks: %v", err), nextRerecord)
		return false
	}
	defer func() { _ = f.Close() }()
	br := bufio.NewReader(f)

	magic := make([]byte, len(mockdb.GobMockMagic))
	if _, err := io.ReadFull(br, magic); err != nil {
		add(SeverityError, "mocks.gob",
			fmt.Sprintf("cannot read gob header (file may be truncated): %v", err), nextRerecord)
		return false
	}
	if string(magic) != mockdb.GobMockMagic {
		add(SeverityError, "mocks.gob",
			fmt.Sprintf("unrecognized gob header %q (want keploy gob mocks from this or a compatible version)", string(magic)),
			"re-record the set with this keploy version")
		return false
	}

	dec := gob.NewDecoder(br)
	var decoded []*models.Mock
	for {
		var m models.Mock
		if err := dec.Decode(&m); err != nil {
			switch {
			case errors.Is(err, io.EOF):
				collect(decoded, "mocks.gob")
				return true
			case errors.Is(err, io.ErrUnexpectedEOF):
				add(SeverityError, "mocks.gob",
					fmt.Sprintf("mocks file is truncated: %d mock(s) decoded before the cut", len(decoded)),
					nextRerecord+" (replay tolerates the truncated tail; the mocks after the cut are lost)")
				collect(decoded, "mocks.gob")
				return false
			default:
				add(SeverityError, "mocks.gob",
					fmt.Sprintf("cannot decode mock after %d decoded: %v", len(decoded), err), nextRerecord)
				collect(decoded, "mocks.gob")
				return false
			}
		}
		mCopy := m
		decoded = append(decoded, &mCopy)
	}
}

// validateMappings checks mappings.yaml/.json structure and —
// only when the mock set decoded completely (mocksComplete) —
// that every mock it names exists in the decoded mock set. With
// an incomplete mock set the missing-reference check would flood
// false positives for mocks that exist but were not decoded.
func validateMappings(logger *zap.Logger, dir, set string, mockNames map[string]bool, mocksComplete bool, testFiles map[string]bool,
	add func(Severity, string, string, string)) {

	var path string
	var format pyaml.Format
	switch {
	case fileExists(filepath.Join(dir, "mappings.yaml")):
		path, format = filepath.Join(dir, "mappings.yaml"), pyaml.FormatYAML
	case fileExists(filepath.Join(dir, "mappings.json")):
		path, format = filepath.Join(dir, "mappings.json"), pyaml.FormatJSON
	default:
		return // mappings are optional; replay derives them from timestamps
	}
	if fileExists(filepath.Join(dir, "mappings.yaml")) && fileExists(filepath.Join(dir, "mappings.json")) {
		add(SeverityWarn, "mappings.yaml", "both mappings.yaml and mappings.json exist; only one is read",
			"keep one mappings file and delete the other")
	}
	rel := filepath.Base(path)

	data, err := readCapped(path)
	if err != nil {
		addReadError(add, rel, "mappings", err)
		return
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		add(SeverityError, rel, "mappings file is empty", nextRerecord)
		return
	}
	mapping, err := mapdb.DecodeMappingF(data, logger, format)
	if err != nil {
		add(SeverityError, rel, fmt.Sprintf("malformed mappings: %v", err), nextRerecord)
		return
	}

	seenIDs := map[string]bool{}
	for _, tc := range mapping.TestCases {
		if seenIDs[tc.ID] {
			add(SeverityError, rel, fmt.Sprintf("duplicate mapping entries for test %q", tc.ID),
				"keep one entry per test and merge the mock lists by hand, or re-record")
		}
		seenIDs[tc.ID] = true
	}

	referenced := map[string]bool{}
	collectRefs := func(entries []models.MockEntry) {
		for _, e := range entries {
			referenced[e.Name] = true
		}
	}
	for _, tc := range mapping.TestCases {
		collectRefs(tc.Mocks)
	}
	collectRefs(mapping.Startup)
	collectRefs(mapping.Worker)
	collectRefs(mapping.Shared)
	collectRefs(mapping.Runner)

	if mocksComplete {
		var missing []string
		for name := range referenced {
			if !mockNames[name] {
				missing = append(missing, name)
			}
		}
		sort.Strings(missing)
		for _, name := range missing {
			add(SeverityError, rel, fmt.Sprintf("mappings reference mock %q, which is not in the mock set", name),
				"restore the missing mock (re-record the set), or remove the stale mapping entries")
		}
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
