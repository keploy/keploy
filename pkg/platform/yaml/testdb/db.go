// Package testdb provides functionality for working with test databases.
package testdb

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	yamlLib "gopkg.in/yaml.v3"
)

// NamingStrategy selects how default test case filenames are generated
// during recording.
type NamingStrategy string

const (
	// NamingDescriptive derives slugs from the HTTP method+path or
	// gRPC service/method of the recorded request.
	NamingDescriptive NamingStrategy = "descriptive"
	// NamingSequential preserves the legacy test-N.yaml numbering.
	NamingSequential NamingStrategy = "sequential"
)

type TestYaml struct {
	TcsPath        string
	logger         *zap.Logger
	Format         yaml.Format
	namingStrategy NamingStrategy

	// lastIndex caches the max test-index per test-set path so upsert
	// can mint "test-N" names without re-reading tests/ on every
	// insert. pprof measured 16% of the record client's CPU in
	// FindLastIndex at ~3000 accumulated tests; at steady state every
	// new test caused a getdents64 of the full directory.
	// Only used by the sequential naming path; descriptive mode keys
	// per-slug indices off NextIndexForPrefix instead.
	lastIndex sync.Map // map[string]*atomic.Int64
	// leftOut is the form file parts test cases were stored without, until
	// TakeFormPartsLeftOut takes them; leftOutMore counts those past
	// formPartsLeftOutMax.
	leftOutMu   sync.Mutex
	leftOut     []models.FormPartLeftOut
	leftOutMore int
	// slugIndex is the descriptive-naming twin of lastIndex: one
	// monotonically-increasing counter per (tests-dir, slug), so a test
	// case name can never be re-minted after auto-replay deletes the
	// executed files. Descriptive names used to be derived from a disk
	// scan alone (NextIndexForPrefix), and a directory that deletion
	// mutates is not a memory: the scan restarted numbering and aliased
	// two different captures under one name — corrupting name-keyed
	// mappings and verdicts, and collapsing same-named files on download.
	// Keyed by tcsPath+"\x00"+slug; values are *atomic.Int64 holding the
	// last index handed out.
	slugIndex sync.Map
}

func New(logger *zap.Logger, tcsPath string) *TestYaml {
	return NewWithFormatAndNaming(logger, tcsPath, yaml.FormatYAML, NamingDescriptive)
}

// NewWithFormat constructs a TestYaml whose on-disk encoding uses the
// given storage format (yaml or json). Naming defaults to descriptive.
func NewWithFormat(logger *zap.Logger, tcsPath string, format yaml.Format) *TestYaml {
	return NewWithFormatAndNaming(logger, tcsPath, format, NamingDescriptive)
}

// NewWithNaming constructs a TestYaml that uses the given naming
// strategy for test cases without an explicit name. Storage format
// defaults to yaml.
func NewWithNaming(logger *zap.Logger, tcsPath string, strategy NamingStrategy) *TestYaml {
	return NewWithFormatAndNaming(logger, tcsPath, yaml.FormatYAML, strategy)
}

// NewWithFormatAndNaming is the full constructor for TestYaml. Storage
// format and naming strategy are independent knobs — callers that want
// non-default values for either should prefer this entry point.
func NewWithFormatAndNaming(logger *zap.Logger, tcsPath string, format yaml.Format, strategy NamingStrategy) *TestYaml {
	if strategy == "" {
		strategy = NamingDescriptive
	}
	return &TestYaml{
		TcsPath:        tcsPath,
		logger:         logger,
		Format:         format,
		namingStrategy: strategy,
	}
}

// ParseNamingStrategy converts a user-supplied config string into a
// NamingStrategy, tolerating leading/trailing whitespace and case
// differences. It returns an error for unrecognised values so that
// callers can surface config typos instead of silently falling back.
// The returned strategy is always usable — unknown inputs default to
// NamingDescriptive so the caller may choose to log-and-continue.
func ParseNamingStrategy(s string) (NamingStrategy, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", string(NamingDescriptive):
		return NamingDescriptive, nil
	case string(NamingSequential):
		return NamingSequential, nil
	default:
		return NamingDescriptive, fmt.Errorf(
			"unknown testCaseNaming %q: supported values are %q and %q",
			s, NamingDescriptive, NamingSequential,
		)
	}
}

// validateNameComponent rejects raw path components that would let a
// caller escape the keploy directory once they reach filepath.Join.
// We must reject path separators and ".." on the *unjoined* string
// because filepath.Join calls filepath.Clean, which collapses ".."
// segments before any downstream ValidatePath ever sees them — so
// inputs like testSetID="../etc" turn into "etc/tests" and pass the
// post-Join check even though they escape the configured root.
func validateNameComponent(label, s string) error {
	if s == "" {
		return nil
	}
	if strings.ContainsAny(s, `/\`) || strings.Contains(s, "..") || s == "." {
		return fmt.Errorf("invalid %s %q: must not contain path separators or parent references", label, s)
	}
	return nil
}

// nextTestIndex returns the next available test-N index for tcsPath.
// yaml.FindLastIndex already returns "max existing + 1" (i.e. the
// next available index on disk), so the first call seeds the counter
// with that value and returns it directly. Subsequent calls on the
// same tcsPath take the atomic Add(1) path. Safe for concurrent
// upserts on the same test-set.
func (ts *TestYaml) nextTestIndex(tcsPath string) (int, error) {
	if v, ok := ts.lastIndex.Load(tcsPath); ok {
		return int(v.(*atomic.Int64).Add(1)), nil
	}
	// Seed the cache with a format-aware scan so a tests/ directory recorded
	// in the opposite StorageFormat seeds against the right files instead of
	// returning 1 and clobbering existing test-N.* entries.
	seed, err := yaml.FindLastIndexF(tcsPath, ts.logger, ts.Format)
	if err != nil {
		return 0, err
	}
	// Store seed so the next caller sees Add(1)=seed+1, preserving
	// the "one monotonically-increasing counter per tcsPath" contract.
	var counter atomic.Int64
	counter.Store(int64(seed))
	actual, loaded := ts.lastIndex.LoadOrStore(tcsPath, &counter)
	if loaded {
		// Another goroutine raced us and won the LoadOrStore; advance
		// on the winning counter instead of overwriting it.
		return int(actual.(*atomic.Int64).Add(1)), nil
	}
	return seed, nil
}

// slugIndexKey is the single definition of the slugIndex map key. Minting,
// seeding and the on-collision resync all go through it so the three can
// never drift onto different keys for the same (directory, slug) pair — a
// drift that would silently make a seed or a resync target nothing.
func slugIndexKey(tcsPath, slug string) string {
	return tcsPath + "\x00" + slug
}

// raiseSlugIndex lifts a slug's counter to at least idx. Raise-only by
// construction: a counter already past idx is left alone, so no caller can
// rewind numbering and re-mint a name that has been issued.
func (ts *TestYaml) raiseSlugIndex(key string, idx int64) {
	var fresh atomic.Int64
	fresh.Store(idx)
	actual, loaded := ts.slugIndex.LoadOrStore(key, &fresh)
	if !loaded {
		return
	}
	c := actual.(*atomic.Int64)
	for {
		cur := c.Load()
		if cur >= idx || c.CompareAndSwap(cur, idx) {
			return
		}
	}
}

// resyncSlugIndexFromDisk raises a slug's counter past every name currently
// on disk, and is what keeps a FOREIGN write from costing more than one
// retry.
//
// The pre-counter code re-scanned the directory on every mint, so it always
// jumped straight past names it had not issued itself — a cloud-replay
// download dropping hundreds of files into a live recorder's tests dir, or a
// seed that came in lower than the directory's real contents. The counter
// alone can only climb one EEXIST per claimName attempt, so a gap wider than
// maxNameClaimAttempts would exhaust the loop and lose the capture. Resyncing
// here restores the jump: the next mint lands past the whole gap.
//
// Best-effort: on a scan error the caller simply retries with the counter it
// already has, which is exactly the pre-resync behaviour.
func (ts *TestYaml) resyncSlugIndexFromDisk(tcsPath string, tc *models.TestCase) {
	if tc == nil || ts.namingStrategy == NamingSequential {
		return
	}
	slug := BuildTestCaseSlug(tc)
	if slug == "" {
		return
	}
	// NextIndexForPrefix returns the next FREE index, so the counter (which
	// holds the last issued index) is raised to one below it.
	next, err := yaml.NextIndexForPrefix(tcsPath, slug)
	if err != nil || next < 1 {
		return
	}
	ts.raiseSlugIndex(slugIndexKey(tcsPath, slug), int64(next-1))
}

// nextSlugIndex returns the next index for a descriptive slug within
// tcsPath. First call per (tcsPath, slug) seeds from the on-disk scan
// (yaml.NextIndexForPrefix already returns "max existing + 1"); every
// later call is a pure atomic increment, so deleting the files —
// which auto-replay does to every executed test — can never rewind
// the numbering. Mirrors nextTestIndex's contract for sequential names.
func (ts *TestYaml) nextSlugIndex(tcsPath, slug string) (int, error) {
	key := slugIndexKey(tcsPath, slug)
	if v, ok := ts.slugIndex.Load(key); ok {
		return int(v.(*atomic.Int64).Add(1)), nil
	}
	seed, err := yaml.NextIndexForPrefix(tcsPath, slug)
	if err != nil {
		return 0, err
	}
	var counter atomic.Int64
	counter.Store(int64(seed))
	actual, loaded := ts.slugIndex.LoadOrStore(key, &counter)
	if loaded {
		return int(actual.(*atomic.Int64).Add(1)), nil
	}
	return seed, nil
}

// replaceFile puts a written test case in place of its file
// (yaml.ReplaceFile); tests swap it to make the replace fail.
var replaceFile = yaml.ReplaceFileInRecording

type tcsInfo struct {
	name string
	path string
}

func (ts *TestYaml) InsertTestCase(ctx context.Context, tc *models.TestCase, testSetID string, enableLog bool) error {
	// Skip curl generation for either form data requests or large body (>1MB),
	// a body kept as its bytes included
	if len(tc.HTTPReq.EffectiveBodyBytes()) <= LargeBodyThreshold && len(tc.HTTPReq.Form) == 0 {
		tc.Curl = pkg.MakeCurlCommand(tc.HTTPReq)
	}
	tcsInfo, err := ts.upsert(ctx, testSetID, tc)
	if err != nil {
		return err
	}

	if enableLog {
		ts.logger.Info("🟠 Keploy has captured test cases for the user's application.", zap.String("path", tcsInfo.path), zap.String("testcase name", tcsInfo.name))
	}

	return nil
}

func (ts *TestYaml) GetAllTestSetIDs(ctx context.Context) ([]string, error) {
	return yaml.ReadSessionIndices(ctx, ts.TcsPath, ts.logger, yaml.ModeDir)
}

func (ts *TestYaml) GetReportTestSets(ctx context.Context, latestRunID string) ([]string, error) {
	if latestRunID == "" {
		ts.logger.Debug("No latest run ID provided, returning empty test set IDs")
		return []string{}, nil
	}

	runReportPath := filepath.Join(ts.TcsPath, "reports", latestRunID)
	// Accept reports saved in either format so that replay-side tools
	// (e.g. "keploy report") keep working after a StorageFormat switch.
	reportNames, err := yaml.ReadSessionIndicesAny(ctx, runReportPath, ts.logger, yaml.ModeFile)
	if err != nil {
		return nil, err
	}

	testSetReports := make([]string, 0, len(reportNames))
	for _, name := range reportNames {
		if strings.HasSuffix(name, "-report") {
			testSetReports = append(testSetReports, name)
		}
	}

	return testSetReports, nil
}

// getTestCaseRefuses reports whether GetTestCase refuses name as a test set
// id or a test case name: one with a path separator or "..".
func getTestCaseRefuses(name string) bool {
	return filepath.Base(name) != name || strings.Contains(name, "..")
}

func (ts *TestYaml) GetTestCase(ctx context.Context, testSetID string, testCaseName string) (*models.TestCase, error) {
	// Validate inputs to prevent directory traversal.
	if getTestCaseRefuses(testSetID) {
		return nil, fmt.Errorf("invalid test set ID %q: must not contain path separators or '..'", testSetID)
	}
	if getTestCaseRefuses(testCaseName) {
		return nil, fmt.Errorf("invalid test case name %q: must not contain path separators or '..'", testCaseName)
	}
	path := filepath.Join(ts.TcsPath, testSetID, "tests")
	testPath, err := yaml.ValidatePath(path)
	if err != nil {
		return nil, err
	}
	// Auto-detect format on read so replay works even when StorageFormat
	// differs from the format the testcase was originally recorded in.
	data, detected, err := yaml.ReadRecordingFileAny(ctx, ts.logger, ts.TcsPath, testPath, testCaseName, ts.Format)
	if err != nil {
		return nil, fmt.Errorf("failed to read test case %q: %w", testCaseName, err)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("test case %q is empty", testCaseName)
	}
	// JSON file → decode directly from json.RawMessage spec; no yaml.Node
	// bridge on the hot path.
	if detected == yaml.FormatJSON {
		var jd yaml.NetworkTrafficDocJSON
		if err := json.Unmarshal(data, &jd); err != nil {
			return nil, fmt.Errorf("failed to unmarshal json test case %q: %w", testCaseName, err)
		}
		return DecodeJSON(&jd, ts.logger)
	}
	doc, err := yaml.UnmarshalDoc(detected, data)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal test case %q: %w", testCaseName, err)
	}
	if doc == nil {
		return nil, fmt.Errorf("test case %q is nil after unmarshal", testCaseName)
	}
	return Decode(doc, ts.logger)
}

// testCaseFileRef names one test case file of a test set: its name without
// the extension, and the storage format the extension says.
type testCaseFileRef struct {
	name   string
	format yaml.Format
}

// testCaseFiles lists the test case files of a test set that GetTestCases
// reads, in the order it reads them, and the directory they are in. ok is
// false when the set has no tests directory. A tests directory that is there
// but cannot be looked at (permission denied, I/O error, symlink loop) is an
// error, not "no tests": reading it as empty would report a recorded set as
// having nothing to run.
func (ts *TestYaml) testCaseFiles(testSetID string) (dir string, refs []testCaseFileRef, ok bool, err error) {
	path := filepath.Join(ts.TcsPath, testSetID, "tests")

	TestPath, err := yaml.ValidatePath(path)
	if err != nil {
		return "", nil, false, err
	}
	_, err = os.Stat(TestPath)
	if errors.Is(err, fs.ErrNotExist) {
		ts.logger.Debug("no tests are recorded for the session", zap.String("index", testSetID))
		return TestPath, nil, false, nil
	}
	if err != nil {
		utils.LogError(ts.logger, err, "failed to look at the directory containing yaml testcases", zap.String("path", TestPath))
		return TestPath, nil, false, err
	}
	d, err := yaml.ReadDir(TestPath, fs.ModePerm)
	if err != nil {
		utils.LogError(ts.logger, err, "failed to open the directory containing yaml testcases", zap.String("path", TestPath))
		return TestPath, nil, false, err
	}
	files, err := d.ReadDir(0)
	if closeErr := d.Close(); closeErr != nil {
		ts.logger.Debug("failed to close the directory containing yaml testcases", zap.String("path", TestPath), zap.Error(closeErr))
	}
	if err != nil {
		utils.LogError(ts.logger, err, "failed to read the file names of yaml testcases", zap.String("path", TestPath))
		return TestPath, nil, false, err
	}
	// Accept both .yaml and .json so a directory containing a mix of
	// formats (e.g. mid-migration, or a yaml-default `keploy normalize`
	// run that wrote .yaml siblings next to existing .json testcases) is
	// fully visible to replay. Each file is decoded using its own
	// extension-derived format.
	//
	// When both test-N.yaml and test-N.json exist for the same basename,
	// prefer the one matching the configured StorageFormat. Pre-sort the
	// directory listing so format-matching files come first; the
	// "first-wins" dedup below then picks the preferred file every time.
	// Without this sort, the dedup keeps whichever extension the
	// filesystem returned first (creation order on ext4), which silently
	// loaded stale pre-normalize testcases on the JSON-recorded /
	// YAML-normalized path.
	preferredExt := "." + ts.Format.FileExtension()
	sort.SliceStable(files, func(i, j int) bool {
		iMatch := filepath.Ext(files[i].Name()) == preferredExt
		jMatch := filepath.Ext(files[j].Name()) == preferredExt
		// Stable sort: format-matching files come before others; ties
		// retain their original (filesystem) order.
		return iMatch && !jMatch
	})

	seen := make(map[string]yaml.Format) // base-name -> format already loaded
	for _, j := range files {
		fileExt := filepath.Ext(j.Name())
		var fileFormat yaml.Format
		switch fileExt {
		case ".yaml":
			fileFormat = yaml.FormatYAML
		case ".json":
			fileFormat = yaml.FormatJSON
		default:
			continue
		}

		name := strings.TrimSuffix(j.Name(), fileExt)
		// Skip a stray mocks.yaml / mocks.json by its exact name only. A
		// substring match also dropped every test case whose name merely
		// contains "mocks" (e.g. get-k8s-proxy-mocks-download-1).
		if name == "mocks" {
			continue
		}
		// First-wins: pre-sort guarantees the format-matching file is
		// processed before its sibling, so any later occurrence of the
		// same basename is by definition the non-preferred format.
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = fileFormat
		refs = append(refs, testCaseFileRef{name: name, format: fileFormat})
	}
	return TestPath, refs, true, nil
}

// CountTestCases counts the non-empty regular test case files in testSetID
// without reading or decoding their contents. It returns (0, nil) when the set
// has no tests directory or only empty files, and returns an error when the
// tests directory or any candidate file cannot be inspected inside the
// recording (matching GetTestCases's failure semantics).
func (ts *TestYaml) CountTestCases(ctx context.Context, testSetID string) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	TestPath, refs, ok, err := ts.testCaseFiles(testSetID)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, nil
	}
	count := 0
	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		filePath := filepath.Join(TestPath, ref.name+"."+ref.format.FileExtension())
		fi, err := yaml.StatInRecording(ts.TcsPath, filePath)
		if err != nil {
			return 0, err
		}
		if !fi.Mode().IsRegular() {
			return 0, fmt.Errorf("test case %q is not a regular file", ref.name)
		}
		if fi.Size() == 0 {
			continue
		}
		count++
	}
	return count, nil
}

// TestCaseFiles returns the test case files of a test set as they are
// stored: every file GetTestCases reads and no other (an empty one left out,
// as it leaves it out), by test case number, then name. It fails as
// Interrupted does when the set holds files an interrupted ReplaceFiles left.
func (ts *TestYaml) TestCaseFiles(ctx context.Context, testSetID string) ([]yaml.File, error) {
	dir, refs, ok, err := ts.testCaseFiles(testSetID)
	if err != nil || !ok {
		return nil, err
	}
	if err := leftoversIn(filepath.Dir(dir), testSetID); err != nil {
		return nil, err
	}
	sort.SliceStable(refs, func(i, j int) bool {
		if ni, nj := extractTestNumber(refs[i].name), extractTestNumber(refs[j].name); ni != nj {
			return ni < nj
		}
		return refs[i].name < refs[j].name
	})
	out := make([]yaml.File, 0, len(refs))
	for _, ref := range refs {
		data, err := yaml.ReadRecordingFileF(ctx, ts.logger, ts.TcsPath, dir, ref.name, ref.format)
		if err != nil {
			return nil, err
		}
		if len(data) == 0 {
			continue
		}
		out = append(out, yaml.File{Path: filepath.Join(dir, ref.name+"."+ref.format.FileExtension()), Data: data})
	}
	return out, nil
}

// Interrupted fails with yaml.ErrReplaceInterrupted when the test set holds
// files an interrupted ReplaceFiles left (a keploy templatize killed while it
// replaced the set's files): the set is then not what one writer wrote, and
// may be half-written. The error names each file and the steps that leave the
// set in one state (yaml.Leftovers.Steps): put back as it was when the run
// had not replaced every file, else as it wrote it, its copies deleted. keploy
// test refuses such a set, and keploy templatize changes nothing in it.
func (ts *TestYaml) Interrupted(_ context.Context, testSetID string) error {
	if err := validateNameComponent("testSetID", testSetID); err != nil {
		return err
	}
	setDir, err := yaml.ValidatePath(filepath.Join(ts.TcsPath, testSetID))
	if err != nil {
		return err
	}
	return leftoversIn(setDir, testSetID)
}

// leftoversIn is Interrupted for the test set in setDir: what an interrupted
// ReplaceFiles left beside config.yaml or beside a test case.
func leftoversIn(setDir, testSetID string) error {
	left, err := yaml.FindLeftovers(setDir, filepath.Join(setDir, "tests"))
	if err != nil {
		return err
	}
	if len(left.Files) == 0 {
		return nil
	}
	// Each file named from the set's directory: tests/test-1.yaml.
	name := func(p string) string {
		if rel, relErr := filepath.Rel(setDir, p); relErr == nil {
			return filepath.ToSlash(rel)
		}
		return p
	}
	names := make([]string, 0, len(left.Files))
	for _, l := range left.Files {
		names = append(names, name(l))
	}
	return fmt.Errorf("%w in test set %s (%s): an earlier run was stopped while it replaced the set's files; %s; then run the command again",
		yaml.ErrReplaceInterrupted, testSetID, strings.Join(names, ", "), left.Steps(name))
}

// TestCaseFile returns the file UpdateTestCase stores tc in and tc's bytes
// from the encoder UpdateTestCase writes with, and writes nothing. tc is
// encoded as it is given: the recorder's asset step (saveAssets), which
// UpdateTestCase runs before it encodes, is not run, so no body is moved into
// the assets directory or dropped for its size, and no asset's path is
// rewritten. That step is for a test case just recorded; one read back from
// its set names its assets where they already are. tc must have a name.
func (ts *TestYaml) TestCaseFile(_ context.Context, tc *models.TestCase, testSetID string) (yaml.File, error) {
	if err := validateNameComponent("testSetID", testSetID); err != nil {
		return yaml.File{}, err
	}
	if tc.Name == "" {
		return yaml.File{}, errors.New("a test case without a name has no file")
	}
	if err := validateNameComponent("test case name", tc.Name); err != nil {
		return yaml.File{}, err
	}
	outPath, err := yaml.ValidatePath(filepath.Join(ts.TcsPath, testSetID, "tests", tc.Name+"."+ts.Format.FileExtension()))
	if err != nil {
		return yaml.File{}, fmt.Errorf("invalid testcase path: %w", err)
	}
	enc, err := ts.encodeTestCase(tc, tc.Name)
	if err != nil {
		return yaml.File{}, err
	}
	var buf bytes.Buffer
	if err := ts.writeEncoded(bufio.NewWriter(&buf), enc); err != nil {
		return yaml.File{}, err
	}
	return yaml.File{Path: outPath, Data: buf.Bytes()}, nil
}

// replaceFiles stores a group of files, all or none (yaml.ReplaceFiles);
// tests swap it to make a replace fail.
var replaceFiles = yaml.ReplaceFiles

// ReplaceFiles stores every file of files, or none of them
// (yaml.ReplaceFiles): the files TestCaseFile returned, and any other file of
// the test set that must change with them.
func (ts *TestYaml) ReplaceFiles(ctx context.Context, files []yaml.File) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// The recordings the group replaces, named before it is stored, for
	// the re-key rule (rekey.go).
	rks := ts.beginRekeys(files)
	if err := replaceFiles(ts.logger, ts.TcsPath, files); err != nil {
		return err
	}
	for _, k := range rks {
		k.done(ts.logger)
	}
	return nil
}

func (ts *TestYaml) GetTestCases(ctx context.Context, testSetID string) ([]*models.TestCase, error) {
	return ts.GetTestCasesKept(ctx, testSetID, nil)
}

// GetTestCasesKept is GetTestCases keeping, of each test case, what keep
// returns for it as it is decoded: a reader that needs a few fields of every
// case (names and times) holds those, not every recorded request and
// response at once. keep must leave the fields the cases are ordered by:
// Kind, Name, and HTTPReq, HTTPResp, GrpcReq and GrpcResp's Timestamp. A nil
// keep keeps each case whole; a nil result drops the case.
func (ts *TestYaml) GetTestCasesKept(ctx context.Context, testSetID string, keep func(*models.TestCase) *models.TestCase) ([]*models.TestCase, error) {
	if keep == nil {
		keep = func(tc *models.TestCase) *models.TestCase { return tc }
	}
	return ts.getTestCasesKept(ctx, testSetID, func(_ testCaseFileRef, tc *models.TestCase) *models.TestCase { return keep(tc) })
}

// TestCaseIndex is GetTestCases holding, of each test case, only its index
// copy (IndexCopy): what a replay reads of every test case of a set at once
// (names, times, URLs, headers, noise, assertions), not its bodies. A replay
// reads each test case whole, when it runs it, with GetTestCase by its name.
//
// note, when not nil, is given each test case whole, once, as it is read,
// before its bodies are dropped: what a caller learns from the bodies of the
// whole set needs no second read.
//
// ok is false when a test case's file is not named as the test case names
// itself (its document's name field): GetTestCase, which opens the file by
// the name it is given, could not read that test case back, so the caller
// reads the set whole (GetTestCases) instead. So is it when the set's id or
// a test case's name is one GetTestCase refuses (getTestCaseRefuses).
func (ts *TestYaml) TestCaseIndex(ctx context.Context, testSetID string, note func(*models.TestCase)) (cases []*models.TestCase, ok bool, err error) {
	if getTestCaseRefuses(testSetID) {
		return nil, false, nil
	}
	misnamed := ""
	cases, err = ts.getTestCasesKept(ctx, testSetID, func(ref testCaseFileRef, tc *models.TestCase) *models.TestCase {
		if (tc.Name != ref.name || getTestCaseRefuses(ref.name)) && misnamed == "" {
			misnamed = ref.name
		}
		if note != nil {
			note(tc)
		}
		return IndexCopy(tc)
	})
	if err != nil {
		return nil, false, err
	}
	if misnamed != "" {
		ts.logger.Debug("a test case file is not named as its test case: the test set is read whole",
			zap.String("testset", testSetID), zap.String("file", misnamed))
		return nil, false, nil
	}
	return cases, true, nil
}

// IndexCopy is tc without what only sending and judging it read: its request
// and response bodies (Body, BodyRaw, Binary, Form, a gRPC message's
// DecodedData), its curl and its mocks. Every other field is tc's, shared
// with it, not copied: names, kind, times, URL, method, protocol, headers,
// status, noise, assertions, app port, origin and the real destinations.
//
// A streamed response keeps one empty frame in place of its frames, so a
// predicate that reads whether a response has frames
// (pkg.IsHTTPStreamingTestCase) says of the copy what it says of tc. A gRPC
// call keeps each of its messages, with no data: its message count and order
// (Seq) stand.
func IndexCopy(tc *models.TestCase) *models.TestCase {
	if tc == nil {
		return nil
	}
	c := *tc
	c.HTTPReq.Body, c.HTTPReq.BodyRaw, c.HTTPReq.Binary, c.HTTPReq.Form = "", nil, "", nil
	c.HTTPResp.Body, c.HTTPResp.BodyRaw, c.HTTPResp.Binary = "", nil, ""
	c.HTTPResp.StreamBody = nil
	if len(tc.HTTPResp.StreamBody) > 0 {
		c.HTTPResp.StreamBody = []models.HTTPStreamChunk{{}}
	}
	c.GrpcReq.Body.DecodedData = ""
	c.GrpcReq.AdditionalMessages = withoutData(tc.GrpcReq.AdditionalMessages)
	c.GrpcResp.Body.DecodedData = ""
	c.GrpcResp.AdditionalMessages = withoutData(tc.GrpcResp.AdditionalMessages)
	c.Curl = ""
	c.Mocks = nil
	return &c
}

// withoutData is msgs, each without its DecodedData.
func withoutData(msgs []models.GrpcLengthPrefixedMessage) []models.GrpcLengthPrefixedMessage {
	if msgs == nil {
		return nil
	}
	out := make([]models.GrpcLengthPrefixedMessage, len(msgs))
	for i, m := range msgs {
		m.DecodedData = ""
		out[i] = m
	}
	return out
}

// getTestCasesKept is GetTestCasesKept with each case's file (ref) given to
// keep beside it.
func (ts *TestYaml) getTestCasesKept(ctx context.Context, testSetID string, keep func(testCaseFileRef, *models.TestCase) *models.TestCase) ([]*models.TestCase, error) {
	tcs := []*models.TestCase{}
	TestPath, refs, ok, err := ts.testCaseFiles(testSetID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	for _, ref := range refs {
		name, fileFormat := ref.name, ref.format

		data, err := yaml.ReadRecordingFileF(ctx, ts.logger, ts.TcsPath, TestPath, name, fileFormat)
		if err != nil {
			utils.LogError(ts.logger, err, "failed to read the testcase")
			return nil, err
		}

		if len(data) == 0 {
			ts.logger.Debug("skipping empty testcase", zap.String("testcase name", name))
			continue
		}

		// JSON files decode directly into TestCase via DecodeJSON — no
		// yaml.Node allocation on the per-testcase hot path.
		if fileFormat == yaml.FormatJSON {
			var jd yaml.NetworkTrafficDocJSON
			if err := json.Unmarshal(data, &jd); err != nil {
				utils.LogError(ts.logger, err, "failed to unmarshal json testcase data", zap.String("testcase name", name))
				return nil, err
			}
			tc, err := DecodeJSON(&jd, ts.logger)
			if err != nil {
				utils.LogError(ts.logger, err, "failed to decode json testcase", zap.String("testcase name", name))
				return nil, err
			}
			if kept := keep(ref, tc); kept != nil {
				tcs = append(tcs, kept)
			}
			continue
		}

		testCase, err := yaml.UnmarshalDoc(fileFormat, data)
		if err != nil {
			utils.LogError(ts.logger, err, "failed to unmarshal testcase data")
			return nil, err
		}

		if testCase == nil {
			ts.logger.Debug("skipping invalid testcase document", zap.String("testcase name", name))
			continue
		}

		tc, err := Decode(testCase, ts.logger)
		if err != nil {
			utils.LogError(ts.logger, err, "failed to decode the testcase")
			return nil, err
		}
		if kept := keep(ref, tc); kept != nil {
			tcs = append(tcs, kept)
		}
	}

	// Sort test cases by request timestamp, response timestamp, then test name numerically
	sort.SliceStable(tcs, func(i, j int) bool {
		var reqTimeI, reqTimeJ, respTimeI, respTimeJ time.Time

		// Get request and response timestamps for test case i
		if tcs[i].Kind == models.HTTP {
			reqTimeI = tcs[i].HTTPReq.Timestamp
			respTimeI = tcs[i].HTTPResp.Timestamp
		} else if tcs[i].Kind == models.GRPC_EXPORT {
			reqTimeI = tcs[i].GrpcReq.Timestamp
			respTimeI = tcs[i].GrpcResp.Timestamp
		}

		// Get request and response timestamps for test case j
		if tcs[j].Kind == models.HTTP {
			reqTimeJ = tcs[j].HTTPReq.Timestamp
			respTimeJ = tcs[j].HTTPResp.Timestamp
		} else if tcs[j].Kind == models.GRPC_EXPORT {
			reqTimeJ = tcs[j].GrpcReq.Timestamp
			respTimeJ = tcs[j].GrpcResp.Timestamp
		}

		// First, compare by request timestamp
		if !reqTimeI.Equal(reqTimeJ) {
			return reqTimeI.Before(reqTimeJ)
		}

		// If request timestamps are equal, compare by response timestamp
		if !respTimeI.Equal(respTimeJ) {
			return respTimeI.Before(respTimeJ)
		}

		// If both timestamps are equal, compare by test name numerically
		// Extract numeric part from test names (e.g., "test-2" -> 2, "test-11" -> 11)
		numI := extractTestNumber(tcs[i].Name)
		numJ := extractTestNumber(tcs[j].Name)
		return numI < numJ
	})

	return tcs, nil
}

func (ts *TestYaml) UpdateTestCase(ctx context.Context, tc *models.TestCase, testSetID string, enableLog bool) error {

	tcsInfo, err := ts.upsert(ctx, testSetID, tc)
	if err != nil {
		return err
	}

	if enableLog {
		ts.logger.Info("🔄 Keploy has updated the test cases for the user's application.", zap.String("path", tcsInfo.path), zap.String("testcase name", tcsInfo.name))
	}
	return nil
}

func (ts *TestYaml) upsert(ctx context.Context, testSetID string, tc *models.TestCase) (tcsInfo, error) {
	// Reject path-separator/".." injection on the raw components
	// before filepath.Join cleans them away. yaml.ValidatePath only
	// runs after Join, by which point the input has already been
	// normalised through filepath.Clean — so a hostile testSetID
	// like "../etc" would be silently rewritten into a path that
	// passes the no-".." check while still escaping ts.TcsPath.
	if err := validateNameComponent("testSetID", testSetID); err != nil {
		return tcsInfo{name: "", path: ""}, err
	}
	if err := validateNameComponent("test case name", tc.Name); err != nil {
		return tcsInfo{name: "", path: ""}, err
	}
	// Validate the joined testcase directory at the top of upsert so
	// the deferred placeholder cleanup, saveAssets and the temp-file
	// rename all operate on the same (potentially Clean'd) value
	// rather than on the raw input. Helpers such as claimName
	// validate the path again on their own; this is just the local
	// invariant for upsert's bookkeeping.
	tcsPath, err := yaml.ValidatePath(filepath.Join(ts.TcsPath, testSetID, "tests"))
	if err != nil {
		return tcsInfo{name: "", path: ""}, fmt.Errorf("validate testcase directory: %w", err)
	}
	var tcsName string
	var reservedPlaceholder bool
	if tc.Name == "" {
		// claimName generates a descriptive or sequential name (per
		// ts.namingStrategy) and atomically reserves the corresponding
		// {name}.{ext} placeholder so concurrent recorders cannot
		// collide. The reservation extension is driven by ts.Format —
		// see claimName for details.
		claimed, err := ts.claimName(tcsPath, tc)
		if err != nil {
			return tcsInfo{name: "", path: tcsPath}, err
		}
		tcsName = claimed
		reservedPlaceholder = true
	} else {
		tcsName = tc.Name
	}

	// If anything after the atomic filename reservation fails before
	// we successfully write the final testcase, remove the empty
	// placeholder we left behind in claimName so the testset
	// directory doesn't accumulate stale 0-byte files that would
	// also skew subsequent NextIndexForPrefix scans. The placeholder
	// extension matches whatever ts.Format the recorder is using.
	writeSucceeded := false
	defer func() {
		if reservedPlaceholder && !writeSucceeded {
			placeholder := filepath.Join(tcsPath, tcsName+"."+ts.Format.FileExtension())
			if rmErr := yaml.RemoveInRecording(ts.TcsPath, placeholder); rmErr != nil && !os.IsNotExist(rmErr) {
				// This is a secondary failure during error handling —
				// the primary upsert error is already returned to the
				// caller. Surface the cleanup miss at Debug so it
				// stays discoverable without polluting normal logs.
				ts.logger.Debug("failed to remove placeholder after upsert error",
					zap.String("path", placeholder),
					zap.Error(rmErr))
			}
		}
	}()

	// The recording this write replaces, named before anything of it (its
	// assets included) is replaced, for the re-key rule (rekey.go). A name
	// just claimed replaces none.
	var rk *rekey
	if !reservedPlaceholder {
		rk = ts.beginRekey(testSetID, tcsName, filepath.Join(tcsPath, tcsName+"."+ts.Format.FileExtension()))
	}

	err = ts.saveAssets(testSetID, tc, tcsName)
	if err != nil {
		return tcsInfo{name: tcsName, path: tcsPath}, err
	}

	enc, err := ts.encodeTestCase(tc, tcsName)
	if err != nil {
		return tcsInfo{name: tcsName, path: tcsPath}, err
	}

	// Stream the encoded testcase directly to disk via a temp file + rename
	// instead of buffering the full document in memory. This avoids allocating
	// a large bytes.Buffer per testcase. The final file's extension and
	// encoding are both driven by ts.Format (yaml or json).

	ext := "." + ts.Format.FileExtension()

	// Validate the output path to prevent directory traversal.
	outPath, err := yaml.ValidatePath(filepath.Join(tcsPath, tcsName+ext))
	if err != nil {
		return tcsInfo{name: tcsName, path: tcsPath}, fmt.Errorf("invalid testcase path: %w", err)
	}

	if err := yaml.MkdirAllInRecording(ts.TcsPath, tcsPath, 0o755); err != nil {
		return tcsInfo{name: tcsName, path: tcsPath}, fmt.Errorf("failed to create tests directory: %w", err)
	}

	tmpFile, err := yaml.CreateTempInRecording(ts.TcsPath, tcsPath, tcsName+"*"+ext+".tmp", 0o600)
	if err != nil {
		return tcsInfo{name: tcsName, path: tcsPath}, fmt.Errorf("failed to create temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			tmpFile.Close()
			_ = yaml.RemoveInRecording(ts.TcsPath, tmpPath)
		}
	}()

	if err := ts.writeEncoded(bufio.NewWriter(tmpFile), enc); err != nil {
		return tcsInfo{name: tcsName, path: tcsPath}, err
	}
	// Match the 0o644 file mode used by the hardened CreateYamlFile —
	// os.CreateTemp creates with 0o600 by default, so explicitly chmod
	// to the read-everyone, write-owner mode the rest of the testdb
	// tree now uses.
	if err := tmpFile.Chmod(0o644); err != nil {
		return tcsInfo{name: tcsName, path: tcsPath}, fmt.Errorf("failed to chmod temp file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return tcsInfo{name: tcsName, path: tcsPath}, fmt.Errorf("failed to close temp file: %w", err)
	}
	cleanup = false

	// Replace the destination with the freshly-written temp file.
	//
	// The rename replaces an existing target in one step, on POSIX and
	// on Windows alike (os.Rename there is MoveFileEx with
	// MOVEFILE_REPLACE_EXISTING). That is what we want, because
	// claimName has already created a zero-byte placeholder at outPath
	// that holds the name reservation: replacing it rather than
	// removing it first keeps that reservation alive throughout the
	// swap, so a concurrent recorder running claimName can't
	// O_EXCL-claim the same filename in the gap (and the deferred
	// placeholder cleanup can't accidentally delete a rival's
	// reservation if the rename later fails).
	//
	// When the rename cannot replace the target (a read-only file, or
	// one a scanner holds open), yaml.ReplaceFile moves the target
	// aside and back, so a replace that still fails leaves the existing
	// test case where it was. While the target is aside the name is
	// free, and a concurrent recorder can claim it; the delete-first
	// replace this branch used to do on Windows left that gap on every
	// write, and lost both the old and the new test case when the
	// rename after the delete failed.
	//
	// An error from the replace means outPath was not replaced, so the
	// deferred placeholder cleanup only ever removes the placeholder,
	// never the test case just put in place.
	//
	// outPath carries the configured ts.Format extension (yaml or
	// json), so this works equally for both storage formats.
	if err := replaceFile(ts.logger, ts.TcsPath, tmpPath, outPath); err != nil {
		_ = yaml.RemoveInRecording(ts.TcsPath, tmpPath)
		return tcsInfo{name: tcsName, path: tcsPath}, fmt.Errorf("failed to replace the testcase file with its temp file: %w", err)
	}

	writeSucceeded = true
	rk.done(ts.logger)
	// Propagate the auto-assigned name back onto tc so callers can observe
	// what was actually persisted. Wrappers around InsertTestCase (e.g.
	// k8s-proxy's testDBWrapper) key per-session dedupe and broadcast state
	// on tc.Name; without this propagation every auto-named capture in a
	// test set looks like the same nameless event and silently collapses
	// into one entry. Done here, after the rename succeeds, so a failure
	// earlier in upsert (which triggers the deferred placeholder cleanup)
	// leaves tc.Name unchanged — callers retrying the insert will not
	// observe a name that no .yaml file backs.
	if reservedPlaceholder {
		tc.Name = tcsName
	}
	return tcsInfo{name: tcsName, path: tcsPath}, nil
}

// encodedTestCase is a test case as its file holds it, in the one storage
// format it was encoded for.
type encodedTestCase struct {
	yaml *yaml.NetworkTrafficDoc
	json *yaml.NetworkTrafficDocJSON
}

// encodeTestCase builds the document tc's file holds under the name name, in
// ts.Format. For YAML it is a NetworkTrafficDoc (whose Spec is a yaml.Node);
// for JSON a NetworkTrafficDocJSON built directly (Spec is json.RawMessage).
// The JSON path skips the yaml.Node intermediate entirely — this is where the
// big win comes from.
func (ts *TestYaml) encodeTestCase(tc *models.TestCase, name string) (encodedTestCase, error) {
	// The encoder adds the time-shaped noise it finds to the case's own noise
	// map, so the caller's case carries what was written. A case can come with
	// no map (one created from the dashboard and read back from a store): it
	// gets one here, so it leaves the write as a case that came with one does.
	if tc.Noise == nil {
		tc.Noise = map[string][]string{}
	}
	if ts.Format == yaml.FormatJSON {
		jsonTc, err := EncodeTestcaseJSON(*tc, ts.logger)
		if err != nil {
			return encodedTestCase{}, err
		}
		jsonTc.Name = name
		return encodedTestCase{json: jsonTc}, nil
	}
	yamlTc, err := EncodeTestcase(*tc, ts.logger)
	if err != nil {
		return encodedTestCase{}, err
	}
	yamlTc.Name = name
	return encodedTestCase{yaml: yamlTc}, nil
}

// writeEncoded writes a test case's file to writer and flushes it: the one
// place that says what a test case file holds, for the file UpdateTestCase
// writes and the bytes TestCaseFile returns.
func (ts *TestYaml) writeEncoded(writer *bufio.Writer, enc encodedTestCase) error {
	// Version comment is a YAML-only concept (JSON has no comment syntax).
	if ts.Format == yaml.FormatYAML {
		if version := utils.GetVersionAsComment(); version != "" {
			if _, err := writer.WriteString(version); err != nil {
				return fmt.Errorf("failed to write version comment: %w", err)
			}
		}
	}

	switch ts.Format {
	case yaml.FormatJSON:
		// Pretty-print testcases so they're human-editable; json.Encoder
		// streams directly to writer with no intermediate []byte. The
		// document was built via EncodeTestcaseJSON which skips the yaml.Node
		// intermediate (no yaml_emitter_emit, no yaml parse-back).
		encoder := json.NewEncoder(writer)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(enc.json); err != nil {
			return fmt.Errorf("failed to encode testcase json: %w", err)
		}
	default:
		encoder := yamlLib.NewEncoder(writer)
		encoder.SetIndent(2)
		if err := encoder.Encode(&enc.yaml); err != nil {
			return fmt.Errorf("failed to encode testcase yaml: %w", err)
		}
		if err := encoder.Close(); err != nil {
			return fmt.Errorf("failed to close yaml encoder: %w", err)
		}
	}

	if err := writer.Flush(); err != nil {
		return fmt.Errorf("failed to flush writer: %w", err)
	}
	return nil
}

// generateName produces a default filename for a recorded test case
// based on the active naming strategy. Descriptive mode derives a slug
// from the request and appends a collision-resolving suffix; sequential
// mode preserves the legacy test-N numbering.
func (ts *TestYaml) generateName(tcsPath string, tc *models.TestCase) (string, error) {
	if ts.namingStrategy == NamingSequential {
		idx, err := ts.nextTestIndex(tcsPath)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("test-%d", idx), nil
	}

	slug := BuildTestCaseSlug(tc)
	idx, err := ts.nextSlugIndex(tcsPath, slug)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s-%d", slug, idx), nil
}

// maxNameClaimAttempts bounds the retry loop in claimName so a
// persistent filesystem error can't spin forever. It must comfortably
// exceed the number of recorders a user could realistically run
// against the same testset directory in parallel. The per-attempt
// cost is a single directory scan plus one failed OpenFile, so
// raising the bound is cheap; the value is sized well above any
// plausible concurrent-recorder count.
const maxNameClaimAttempts = 256

// claimName atomically reserves a unique filename for an auto-named
// test case. It calls generateName, then attempts to create the target
// file with O_CREATE|O_EXCL so two concurrent recorders writing to the
// same testset directory cannot end up writing to the same path. On a
// collision (another process wrote that name between our directory
// scan and the create), it rescans the directory for a new index and
// retries. The zero-length file created here is only a name
// reservation: upsert later writes the encoded testcase body into a
// sibling temp file and replaces the reservation with it via
// yaml.ReplaceFile, whose rename replaces it in one step on POSIX and
// Windows alike.
func (ts *TestYaml) claimName(tcsPath string, tc *models.TestCase) (string, error) {
	// Modes match yaml.CreateYamlFile (0o755 directories, 0o644
	// files). The effective file mode is further masked by the
	// process umask.
	validatedPath, err := yaml.ValidatePath(tcsPath)
	if err != nil {
		return "", fmt.Errorf("validate testcase directory: %w", err)
	}
	tcsPath = validatedPath
	if err := yaml.MkdirAllInRecording(ts.TcsPath, tcsPath, 0o755); err != nil {
		return "", fmt.Errorf("create testcase directory: %w", err)
	}
	var lastName string
	for attempt := 0; attempt < maxNameClaimAttempts; attempt++ {
		name, err := ts.generateName(tcsPath, tc)
		if err != nil {
			return "", err
		}
		lastName = name
		// Reservation extension matches ts.Format so the placeholder
		// has the same path the upsert temp-rename will land on. Two
		// concurrent recorders using different storage formats against
		// the same testset directory still get isolated reservations
		// (different extensions, no O_EXCL collision), which is the
		// correct outcome — the placeholder is bound to a particular
		// {name, format} pair.
		target := filepath.Join(tcsPath, name+"."+ts.Format.FileExtension())
		f, err := yaml.OpenFileInRecording(ts.TcsPath, target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			// Surface any Close error to the caller — on networked
			// filesystems (NFS, SMB) Close is when some writes are
			// actually flushed, so a broken reservation must not
			// proceed. Remove the half-reserved file first so a
			// retry picks a fresh name rather than EEXIST-looping.
			if closeErr := f.Close(); closeErr != nil {
				_ = yaml.RemoveInRecording(ts.TcsPath, target)
				return "", fmt.Errorf("close reserved testcase file %q: %w", name, closeErr)
			}
			return name, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", fmt.Errorf("reserve testcase file %q: %w", name, err)
		}
		// The name is taken by a file this counter never issued (a foreign
		// writer, or a seed lower than the directory's contents). Jump the
		// counter past the whole gap instead of climbing it one attempt at a
		// time — see resyncSlugIndexFromDisk.
		ts.resyncSlugIndexFromDisk(tcsPath, tc)
	}
	return "", fmt.Errorf("failed to allocate a unique testcase name after %d attempts (last candidate %q)", maxNameClaimAttempts, lastName)
}

// PartialDeleteError is returned by DeleteTests when one or more test cases
// could not be deleted. DeleteTests still attempts every requested test case:
// Deleted holds the unique IDs that were removed (or were already absent),
// Failed holds the unique IDs that could not be deleted, and Err joins every
// underlying deletion error in input order.
type PartialDeleteError struct {
	Deleted []string
	Failed  []string
	Err     error
}

// Error returns the joined error string for every test case that could not be
// deleted.
func (e *PartialDeleteError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

// Unwrap returns the joined underlying deletion errors so errors.Is and
// errors.As match any individual failure.
func (e *PartialDeleteError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// DeletedTestCases returns a copy of the test case IDs deleted despite the
// failure, allowing callers without a testdb import to inspect partial
// deletions via errors.As on an interface.
func (e *PartialDeleteError) DeletedTestCases() []string {
	if e == nil || len(e.Deleted) == 0 {
		return nil
	}
	return append([]string(nil), e.Deleted...)
}

// FailedTestCases returns a copy of the test case IDs that could not be
// deleted.
func (e *PartialDeleteError) FailedTestCases() []string {
	if e == nil || len(e.Failed) == 0 {
		return nil
	}
	return append([]string(nil), e.Failed...)
}

// isSinglePathSegment reports whether name is a single clean path segment with
// no directory separators, traversal segments, or volume prefix, and the same
// name on every OS: one that ends in a dot or a space is not, as Windows drops
// those from a path's last element. There "test-1." names test-1's assets
// folder (its file, test-1..yaml, stays another name), and "..." the set's
// whole assets folder.
func isSinglePathSegment(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, "/\\") || filepath.VolumeName(name) != "" {
		return false
	}
	if last := name[len(name)-1]; last == '.' || last == ' ' {
		return false
	}
	return filepath.Base(name) == name
}

// caseAssetsFolder says whether DeleteTests removes deleted test cases'
// assets from assetsPath, a test set's assets folder, or why it deletes none
// of the set's test cases. A folder there is removed from; none, or a file in
// its place, holds no test case's assets. Anything else there (a link, a
// Windows junction) is refused, wherever it leads: os.Root follows a link
// that stays inside the recording, so a set's assets folder linked to another
// set's would have the delete remove the assets of that set's test cases
// while their files stay. Refused before any file is removed, so no test case
// is left with its file gone and its assets kept.
func (ts *TestYaml) caseAssetsFolder(assetsPath string) (bool, error) {
	info, err := yaml.LstatInRecording(ts.TcsPath, assetsPath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, err
	case info.Mode().IsRegular():
		return false, nil
	case info.Mode().Type() == fs.ModeDir:
		return true, nil
	}
	// A link that leads out of the recording is said as the recording says one.
	if _, statErr := yaml.StatInRecording(ts.TcsPath, assetsPath); statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		return false, statErr
	}
	kind := "a link"
	if info.Mode()&fs.ModeSymlink == 0 {
		kind = "neither a folder nor a file (" + info.Mode().Type().String() + ")"
	}
	return false, fmt.Errorf("the test set's assets folder %q is %s: keploy removes a deleted test case's assets only from the set's own assets folder, so it deletes no test case of the set; put a folder there in its place (a copy of what it leads to) and delete again", assetsPath, kind)
}

// caseFileFormats are the formats a set's test case file is read in, the
// store's own first: the reader loads tests/<name>.yaml and tests/<name>.json
// alike (a set mid-migration, or one a normalize wrote in the other format).
func (ts *TestYaml) caseFileFormats() []yaml.Format {
	if ts.Format == yaml.FormatJSON {
		return []yaml.Format{yaml.FormatJSON, yaml.FormatYAML}
	}
	return []yaml.Format{yaml.FormatYAML, yaml.FormatJSON}
}

// deleteCaseFiles removes test case name's file from dir, a set's tests
// folder, in every format the reader loads it from, so a deleted test case is
// gone from the set whatever format it was kept in. It is fs.ErrNotExist when
// there was none; the first other failure stops it, and the test case stays
// (in the file that is left), so the caller keeps its assets.
func (ts *TestYaml) deleteCaseFiles(dir, name string) error {
	removed := false
	for _, f := range ts.caseFileFormats() {
		err := yaml.DeleteRecordingFileF(ts.logger, ts.TcsPath, dir, name, f)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		removed = true
	}
	if !removed {
		return fmt.Errorf("failed to delete the file: %w", fs.ErrNotExist)
	}
	return nil
}

// DeleteTests deletes the test cases testCaseIDs and their per-case asset
// directories (<set>/assets/<name>/) from the test set testSetID: a test
// case's file goes in each format the set may keep it in (.yaml and .json),
// then its assets, so no test case left in the set loses its assets.
// A test case whose file is already gone still has any leftover asset
// directory removed; once both are absent it counts as deleted, so asking
// again for one a prior call removed is not an error.
// A testSetID that is not one folder of the recording, or a set whose assets
// folder is a link, deletes none of the test cases: each is in Failed.
// When one or more test cases (or their assets) cannot be deleted, DeleteTests
// keeps deleting the remaining requested test cases and returns a
// *PartialDeleteError whose Err joins every failure and whose Deleted slice
// lists every test case that was removed (or already absent), so callers can
// update counts for exactly those.
func (ts *TestYaml) DeleteTests(ctx context.Context, testSetID string, testCaseIDs []string) error {
	path := filepath.Join(ts.TcsPath, testSetID, "tests")
	assetsPath := filepath.Join(ts.TcsPath, testSetID, "assets")
	seen := make(map[string]struct{}, len(testCaseIDs))
	var deleted []string
	var failed []string
	var errs []error
	// The set is one folder of the recording, as every write takes it: a path
	// ("set-1/.backup/<time>", "set-1/..", "") is refused, not cleaned onto
	// another folder, whose test cases and assets would go. A refusal of the
	// set deletes none of its test cases, and is said once.
	removeAssets, refused := false, error(nil)
	if !isSinglePathSegment(testSetID) {
		refused = fmt.Errorf("invalid testset id %q: a test set is one folder of the recording", testSetID)
	} else {
		removeAssets, refused = ts.caseAssetsFolder(assetsPath)
	}
	if refused != nil {
		for _, testCaseID := range testCaseIDs {
			if _, dup := seen[testCaseID]; !dup {
				seen[testCaseID] = struct{}{}
				failed = append(failed, testCaseID)
			}
		}
		if len(failed) == 0 {
			return nil
		}
		if ts.logger != nil {
			ts.logger.Error("failed to delete the testcases", zap.String("testset id", testSetID), zap.Int("count", len(failed)), zap.Error(refused))
		}
		return &PartialDeleteError{Failed: failed, Err: fmt.Errorf("delete testcases of test set %q: %w", testSetID, refused)}
	}
	for _, testCaseID := range testCaseIDs {
		if _, dup := seen[testCaseID]; dup {
			continue
		}
		seen[testCaseID] = struct{}{}
		if !isSinglePathSegment(testCaseID) {
			err := fmt.Errorf("invalid testcase id %q", testCaseID)
			if ts.logger != nil {
				ts.logger.Error("failed to delete the testcase", zap.String("testcase id", testCaseID), zap.String("testset id", testSetID), zap.Error(err))
			}
			failed = append(failed, testCaseID)
			errs = append(errs, fmt.Errorf("delete testcase %q: %w", testCaseID, err))
			continue
		}
		err := ts.deleteCaseFiles(path, testCaseID)
		if errors.Is(err, fs.ErrNotExist) {
			if ts.logger != nil {
				ts.logger.Debug("the testcase to delete is already gone", zap.String("testcase id", testCaseID), zap.String("testset id", testSetID))
			}
		} else if err != nil {
			if ts.logger != nil {
				ts.logger.Error("failed to delete the testcase", zap.String("testcase id", testCaseID), zap.String("testset id", testSetID), zap.Error(err))
			}
			failed = append(failed, testCaseID)
			errs = append(errs, fmt.Errorf("delete testcase %q: %w", testCaseID, err))
			continue
		}
		assetDir := filepath.Join(assetsPath, testCaseID)
		if !removeAssets {
			deleted = append(deleted, testCaseID)
			continue
		}
		if assetErr := yaml.RemoveAllInRecording(ts.TcsPath, assetDir); assetErr != nil && !errors.Is(assetErr, fs.ErrNotExist) {
			if ts.logger != nil {
				ts.logger.Error("failed to delete the testcase assets", zap.String("testcase id", testCaseID), zap.String("testset id", testSetID), zap.String("path", assetDir), zap.Error(assetErr))
			}
			failed = append(failed, testCaseID)
			errs = append(errs, fmt.Errorf("delete testcase %q assets: %w", testCaseID, assetErr))
			continue
		}
		deleted = append(deleted, testCaseID)
	}
	if len(errs) > 0 {
		return &PartialDeleteError{
			Deleted: deleted,
			Failed:  failed,
			Err:     errors.Join(errs...),
		}
	}
	return nil
}

func (ts *TestYaml) DeleteTestSet(ctx context.Context, testSetID string) error {
	path := filepath.Join(ts.TcsPath, testSetID)
	err := yaml.DeleteRecordingDir(ts.logger, ts.TcsPath, path)
	if err != nil {
		ts.logger.Error("failed to delete the testset", zap.String("testset id", testSetID))
		return err
	}
	return nil
}

// Root is the directory the test cases are written under: the files kept
// beside a test case (a large body, a form part) are named relative to it.
func (ts *TestYaml) Root() string {
	return ts.TcsPath
}

func (ts *TestYaml) ChangePath(path string) {

	ts.TcsPath = path
}

func (ts *TestYaml) UpdateAssertions(ctx context.Context, testCaseID string, testSetID string, assertions map[models.AssertionType]interface{}) error {
	// The test case file is rewritten where it lies, outside upsert: it is
	// re-keyed once, after (SetRewrite).
	rw, err := BeginSetRewrite(ts.logger, ts.TcsPath, testSetID)
	if err != nil {
		utils.LogError(ts.logger, err, "failed to update the assertions of the testcase", zap.String("testcase id", testCaseID), zap.String("testset id", testSetID))
		return err
	}
	defer rw.Done()
	return ts.updateAssertions(ctx, testCaseID, testSetID, assertions)
}

func (ts *TestYaml) updateAssertions(ctx context.Context, testCaseID string, testSetID string, assertions map[models.AssertionType]interface{}) error {
	tcsPath := filepath.Join(ts.TcsPath, testSetID, "tests")
	// Read whichever format the testcase was recorded in.
	data, detected, err := yaml.ReadRecordingFileAny(ctx, ts.logger, ts.TcsPath, tcsPath, testCaseID, ts.Format)
	if err != nil {
		utils.LogError(ts.logger, err, "failed to read the testcase")
		return err
	}
	if len(data) == 0 {
		ts.logger.Debug("skipping empty testcase", zap.String("testcase name", testCaseID))
		return nil
	}

	// Decode via the path that matches the file on disk — yaml.Node for
	// YAML files, json.RawMessage for JSON files. Write back in the SAME
	// format we read: don't silently convert an existing .yaml testcase
	// into .json just because StorageFormat flipped between record and
	// replay.
	var tc *models.TestCase
	if detected == yaml.FormatJSON {
		var jd yaml.NetworkTrafficDocJSON
		if err := json.Unmarshal(data, &jd); err != nil {
			utils.LogError(ts.logger, err, "failed to unmarshal json testcase data")
			return err
		}
		tc, err = DecodeJSON(&jd, ts.logger)
	} else {
		testCase, err := yaml.UnmarshalDoc(detected, data)
		if err != nil {
			utils.LogError(ts.logger, err, "failed to unmarshal testcase data")
			return err
		}
		if testCase == nil {
			ts.logger.Warn("skipping invalid testCase", zap.String("testcase name", testCaseID))
			return nil
		}
		tc, err = Decode(testCase, ts.logger)
		if err != nil {
			utils.LogError(ts.logger, err, "failed to decode the testcase")
			return err
		}
	}
	// Both branches above already returned on a nil document or decode
	// error; only the JSON branch's DecodeJSON err is left dangling here.
	if err != nil {
		utils.LogError(ts.logger, err, "failed to decode the testcase")
		return err
	}
	// The assertions given replace the case's, its noise among them when
	// they name it: tc.Noise is what the encoders write noise from, so it is
	// set from them too, or a noise given here would be dropped (none before)
	// or ignored (some before).
	// Noise is replaced only when the assertions given name it: an edit of
	// the others keeps the case's noise.
	tc.Assertions = map[models.AssertionType]interface{}{}
	if _, names := assertions[models.NoiseAssertion]; names {
		tc.Noise = map[string][]string{}
	}
	expandAssertionsJSON(tc, assertions)

	// Re-encode in the same format we read.
	if detected == yaml.FormatJSON {
		jsonDoc, err := EncodeTestcaseJSON(*tc, ts.logger)
		if err != nil {
			utils.LogError(ts.logger, err, "failed to encode the testcase (json)")
			return err
		}
		jsonDoc.Name = testCaseID
		out, err := json.MarshalIndent(jsonDoc, "", "  ")
		if err != nil {
			utils.LogError(ts.logger, err, "failed to marshal the json testcase")
			return err
		}
		out = append(out, '\n')
		if err := yaml.WriteRecordingFileF(ctx, ts.logger, ts.TcsPath, tcsPath, testCaseID, out, false, detected); err != nil {
			utils.LogError(ts.logger, err, "failed to write testcase file")
			return err
		}
		return nil
	}

	yamlTc, err := EncodeTestcase(*tc, ts.logger)
	if err != nil {
		utils.LogError(ts.logger, err, "failed to encode the testcase")
		return err
	}
	yamlTc.Name = testCaseID
	data, err = yaml.MarshalDoc(detected, yamlTc)
	if err != nil {
		utils.LogError(ts.logger, err, "failed to marshal the testcase")
		return err
	}
	err = yaml.WriteRecordingFileF(ctx, ts.logger, ts.TcsPath, tcsPath, testCaseID, data, false, detected)
	if err != nil {
		utils.LogError(ts.logger, err, "failed to write testcase file")
		return err
	}
	return nil
}

// extractTestNumber extracts the numeric part from test names like "test-2" or "test-11"
// Returns the number as an integer, or 0 if no number is found
func extractTestNumber(name string) int {
	// Find the last occurrence of "-" and extract everything after it
	parts := strings.Split(name, "-")
	if len(parts) < 2 {
		return 0
	}

	// Try to parse the last part as a number
	numStr := parts[len(parts)-1]
	num, err := strconv.Atoi(numStr)
	if err != nil {
		return 0
	}

	return num
}

// LargeBodyThreshold is the size threshold (1MB) above which request bodies
// are offloaded to the assets directory and response bodies are stored as hashes.
const LargeBodyThreshold = 1 * 1024 * 1024 // 1 MB

// keptAsset says whether paths[j], a form file part's path in a test case
// read back, names a regular file already kept inside the recording, as the
// replay reads it (relative to the keploy folder, only inside it), and where.
// A path that is absolute, leads out of the recording or names no file there
// is not one: the part is persisted from what else the test case carries, and
// that path is neither read nor removed.
func (ts *TestYaml) keptAsset(paths []string, j int) (string, bool) {
	if j >= len(paths) || filepath.IsAbs(paths[j]) {
		return "", false
	}
	p := filepath.Join(ts.TcsPath, paths[j])
	info, err := yaml.StatInRecording(ts.TcsPath, p)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	return p, true
}

// formPartsLeftOutMax bounds the parts kept for TakeFormPartsLeftOut: a
// caller that never takes them (a replay, a normalize) holds no more.
const formPartsLeftOutMax = 64

// formFileError is err, a failed write (or copy) of a form part's file at
// paths (the asset's, and a copy's source), with each path in its text in its
// log form (models.FormFilePathsInError): the file's name is the app's
// (multipart's filename=). The os package names the whole path, and the
// recording's file helpers the path within the recording, plain or quoted.
// errors.Is and errors.As still see err.
func (ts *TestYaml) formFileError(err error, paths ...string) error {
	var all []string
	for _, path := range paths {
		all = append(all, path)
		if rel, relErr := filepath.Rel(ts.TcsPath, path); relErr == nil && rel != path {
			all = append(all, rel)
		}
	}
	return models.FormFilePathsInError(err, all...)
}

// pathAt is paths[j], or "" when the part names no path.
func pathAt(paths []string, j int) string {
	if j < len(paths) {
		return paths[j]
	}
	return ""
}

// leaveOutFormPart says, at ERROR, that a test case is stored without a form
// part's file, naming the part, its file name's size and the path it named
// (models.FormFilePathLogText: the file name is the app's), and keeps the
// part for TakeFormPartsLeftOut.
func (ts *TestYaml) leaveOutFormPart(p models.FormPartLeftOut) {
	utils.LogError(ts.logger, fmt.Errorf("nothing to keep the form part's file from"), "the test case is stored without a form part's file: the part named no file a capture of this run left, carried no contents, and its path names no file in the recording",
		zap.String("testSet", p.TestSet),
		zap.String("testCase", p.TestCase),
		zap.String("key", p.Key),
		zap.String("fileName", models.FormFileNameLogText(p.FileName)),
		zap.String("path", models.FormFilePathLogText(p.Path)))
	ts.leftOutMu.Lock()
	defer ts.leftOutMu.Unlock()
	if len(ts.leftOut) >= formPartsLeftOutMax {
		ts.leftOutMore++
		return
	}
	ts.leftOut = append(ts.leftOut, p)
}

// TakeFormPartsLeftOut returns the form file parts test cases were stored
// without since the last call, oldest first, and how many more there were
// past the first formPartsLeftOutMax. A recording says them in its summary.
func (ts *TestYaml) TakeFormPartsLeftOut() (parts []models.FormPartLeftOut, more int) {
	ts.leftOutMu.Lock()
	defer ts.leftOutMu.Unlock()
	parts, more = ts.leftOut, ts.leftOutMore
	ts.leftOut, ts.leftOutMore = nil, 0
	return parts, more
}

// contentEncoded reports whether headers name a Content-Encoding other than
// identity.
func contentEncoded(headers map[string]string) bool {
	for k, v := range headers {
		if strings.EqualFold(k, "Content-Encoding") {
			v = strings.TrimSpace(v)
			return v != "" && !strings.EqualFold(v, "identity")
		}
	}
	return false
}

func (ts *TestYaml) saveAssets(testSetID string, tc *models.TestCase, tcsName string) error {
	// 1. Offload large request body (>1MB) to assets directory. A body kept as
	// its bytes (BodyRaw) is offloaded the same way, as those bytes, and keeps
	// BodyUndecoded, when its request carries no Content-Encoding: its asset is
	// then the body the application gets, and the replay sends it as it is
	// (pkg's prepareHTTPRequest). One still encoded under its Content-Encoding
	// (one keploy could not decode, or a binary body kept as it came) stays in
	// BodyRaw, as before: the stores that bring an offloaded body back
	// (keploy/k8s-proxy storedform.InlineBodyRef, keploy/enterprise's sandbox)
	// put its bytes in Body and do not read BodyUndecoded, so such a body would
	// reach them refused, or as an empty body, where BodyRaw replays it.
	if reqBody := tc.HTTPReq.EffectiveBodyBytes(); len(reqBody) > LargeBodyThreshold &&
		(!tc.HTTPReq.BodyUndecoded || !contentEncoded(tc.HTTPReq.Header)) {
		assetDir := filepath.Join(ts.TcsPath, testSetID, "assets", tcsName)
		if err := yaml.MkdirAllInRecording(ts.TcsPath, assetDir, 0o755); err != nil {
			utils.LogError(ts.logger, err, "failed to create assets directory for body", zap.String("path", assetDir))
			return err
		}
		bodyPath := filepath.Join(assetDir, "body.txt")
		bodyBytes := reqBody
		if err := yaml.WriteFileInRecording(ts.TcsPath, bodyPath, bodyBytes, 0o644); err != nil {
			utils.LogError(ts.logger, err, "failed to write request body asset", zap.String("path", bodyPath))
			return err
		}
		// Store path relative to keploy directory so it stays portable
		relBodyPath, relErr := filepath.Rel(ts.TcsPath, bodyPath)
		if relErr != nil {
			relBodyPath = bodyPath // fallback to absolute if Rel fails
		}
		tc.HTTPReq.BodyRef = models.BodyRef{
			Path: relBodyPath,
			Size: int64(len(bodyBytes)),
		}
		tc.HTTPReq.Body = "" // clear the body since it's now stored in assets
		tc.HTTPReq.BodyRaw = nil
		ts.logger.Debug("offloaded large request body to assets",
			zap.String("testcase", tcsName),
			zap.Int64("size", tc.HTTPReq.BodyRef.Size),
			zap.String("path", bodyPath))
	}

	// 2. Skip large response body (>1MB) — save only metadata, not the body
	if len(tc.HTTPResp.Body) > LargeBodyThreshold {
		contentType := tc.HTTPResp.Header["Content-Type"]
		if contentType == "" {
			contentType = "unknown"
		}
		tc.HTTPResp.BodySize = int64(len(tc.HTTPResp.Body))
		tc.HTTPResp.BodySkipped = true
		ts.logger.Debug("response body exceeds 1MB, skipping body storage",
			zap.String("testcase", tcsName),
			zap.Int64("body_size_bytes", tc.HTTPResp.BodySize),
			zap.String("content_type", contentType),
			zap.Int("status_code", tc.HTTPResp.StatusCode))
		tc.HTTPResp.Body = ""
	}

	// 3. Handle form data assets (files and large values)
	if tc.HTTPReq.Form == nil {
		return nil
	}

	for i, form := range tc.HTTPReq.Form {
		// 3a. Offload large form field values (>1MB) to assets (that are not actual files)
		if len(form.FileNames) == 0 && len(form.Paths) == 0 {
			hasLargeValue := false
			for _, value := range form.Values {
				if len(value) > LargeBodyThreshold {
					hasLargeValue = true
					break
				}
			}
			if hasLargeValue {
				// Pre-initialize Paths to same length as Values so indices stay aligned
				tc.HTTPReq.Form[i].Paths = make([]string, len(form.Values))
				for j, value := range form.Values {
					if len(value) > LargeBodyThreshold {
						formKey := filepath.Base(form.Key)
						if formKey == "." || formKey == string(filepath.Separator) || formKey == "" {
							formKey = "form"
						}
						assetDir := filepath.Join(ts.TcsPath, testSetID, "assets", tcsName, formKey)
						if err := yaml.MkdirAllInRecording(ts.TcsPath, assetDir, 0o755); err != nil {
							utils.LogError(ts.logger, err, "failed to create assets directory for form value", zap.String("path", assetDir))
							return err
						}
						fileName := fmt.Sprintf("value_%d.txt", j)
						destPath := filepath.Join(assetDir, fileName)
						if err := yaml.WriteFileInRecording(ts.TcsPath, destPath, []byte(value), 0o644); err != nil {
							utils.LogError(ts.logger, err, "failed to write large form value asset", zap.String("path", destPath))
							return err
						}
						// Replace value with empty string and store relative path at the same index
						tc.HTTPReq.Form[i].Values[j] = ""
						relPath, relErr := filepath.Rel(ts.TcsPath, destPath)
						if relErr != nil {
							relPath = destPath
						}
						tc.HTTPReq.Form[i].Paths[j] = relPath
						ts.logger.Debug("offloaded large form value to assets",
							zap.String("testcase", tcsName),
							zap.String("key", form.Key),
							zap.Int("size", len(value)),
							zap.String("path", destPath))
					}
					// Small values: Paths[j] stays "" — no offload needed
				}
			}
			continue
		}

		// 3b. Handle file-based form data (existing logic)
		if len(form.FileNames) > 0 {
			formKey := filepath.Base(form.Key)
			if formKey == "." || formKey == string(filepath.Separator) || formKey == "" {
				formKey = "form"
			}
			assetDir := filepath.Join(ts.TcsPath, testSetID, "assets", tcsName, formKey)
			if err := yaml.MkdirAllInRecording(ts.TcsPath, assetDir, 0o755); err != nil {
				utils.LogError(ts.logger, err, "failed to create assets directory", zap.String("path", assetDir))
				return err
			}

			// We need to rebuild Paths to point to assets
			var newPaths []string
			allFilesPersisted := true

			for j, fileName := range form.FileNames {
				if fileName == "" {
					continue
				}
				safeFileName := filepath.Base(fileName)
				if safeFileName == "." || safeFileName == string(filepath.Separator) || safeFileName == "" {
					safeFileName = "asset_file"
				}
				destPath := filepath.Join(assetDir, safeFileName)
				wroteFile := false

				// Case 1: the file the capture left the part in (Captured),
				// never a path the test case names: one read back from a
				// set's file or the cloud names no file to copy or remove.
				if j < len(form.Captured) && form.Captured[j] != "" {
					srcPath := form.Captured[j]
					// Check if srcPath exists
					if _, err := os.Stat(srcPath); err == nil {
						input, err := os.Open(srcPath)
						if err != nil {
							utils.LogError(ts.logger, models.FormFilePathsInError(err, srcPath), "failed to open temp asset file", zap.String("path", models.FormFilePathLogText(srcPath)))
							return err
						}
						output, err := yaml.OpenFileInRecording(ts.TcsPath, destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
						if err != nil {
							input.Close()
							err = ts.formFileError(err, destPath)
							utils.LogError(ts.logger, err, "failed to create asset file", zap.String("path", models.FormFilePathLogText(destPath)))
							return err
						}
						if _, err := io.Copy(output, input); err != nil {
							output.Close()
							input.Close()
							// Its read side names the source, its write side
							// the asset.
							err = ts.formFileError(err, destPath, srcPath)
							utils.LogError(ts.logger, err, "failed to copy asset file", zap.String("path", models.FormFilePathLogText(destPath)))
							return err
						}
						if err := output.Close(); err != nil {
							input.Close()
							err = ts.formFileError(err, destPath)
							utils.LogError(ts.logger, err, "failed to close asset file", zap.String("path", models.FormFilePathLogText(destPath)))
							return err
						}
						if err := input.Close(); err != nil {
							utils.LogError(ts.logger, models.FormFilePathsInError(err, srcPath), "failed to close temp asset file", zap.String("path", models.FormFilePathLogText(srcPath)))
							return err
						}
						wroteFile = true
						// Cleanup temp
						os.Remove(srcPath)
					} else {
						// Log only the directory of the staged multipart temp path.
						utils.LogError(ts.logger, fmt.Errorf("asset source file not found: %s", models.FormFilePathLogText(srcPath)), "failed to persist form file - ensure the temp file exists before saving", zap.String("path", models.FormFilePathLogText(srcPath)))
					}
				} else if kept, ok := ts.keptAsset(form.Paths, j); ok {
					// Case 1a: a test case read back already keeps the part
					// beside it: kept as it is.
					destPath = kept
					wroteFile = true
				} else if j < len(form.FileContents) && form.FileContents[j] != nil {
					// Case 1b: File content travelled with the test case (captured
					// in another process, e.g. the DaemonSet agent)
					if err := yaml.WriteFileInRecording(ts.TcsPath, destPath, form.FileContents[j], 0o644); err != nil {
						err = ts.formFileError(err, destPath)
						utils.LogError(ts.logger, err, "failed to write asset file", zap.String("path", models.FormFilePathLogText(destPath)))
						return err
					}
					wroteFile = true
				} else if j < len(form.Values) {
					// Case 2: File content is in Values (legacy/text fallback)
					content := []byte(form.Values[j])
					if err := yaml.WriteFileInRecording(ts.TcsPath, destPath, content, 0o644); err != nil {
						err = ts.formFileError(err, destPath)
						utils.LogError(ts.logger, err, "failed to write asset file", zap.String("path", models.FormFilePathLogText(destPath)))
						return err
					}
					wroteFile = true
				} else if j < len(form.Paths) && filepath.IsAbs(form.Paths[j]) {
					// An absolute path is where a capture leaves a part, but
					// this one is no file a capture of this run left
					// (Captured), and the test case carries no contents for
					// it: stored, the test case would lose the part's file
					// with nothing said to its caller. Refused instead; the
					// file the path names is neither read nor removed.
					return fmt.Errorf("the test case's form part %q (file %s) names %q, no file a capture of this run left, and carries no contents for it: keploy keeps a part's file only from the capture that made it, from contents the test case carries, or from a file in the recording it names by a relative path, and does not store a test case without its part's file", form.Key, models.FormFileNameLogText(fileName), models.FormFilePathLogText(form.Paths[j]))
				}

				if wroteFile {
					// Store path relative to keploy directory so it stays portable
					relPath, relErr := filepath.Rel(ts.TcsPath, destPath)
					if relErr != nil {
						relPath = destPath
					}
					newPaths = append(newPaths, relPath)
				} else {
					allFilesPersisted = false
					// Do not append non-existent paths to newPaths — they would
					// cause replay failures when the system tries to read them.
					// The test case is stored without the part's file: said
					// here, and kept for the caller's summary.
					ts.leaveOutFormPart(models.FormPartLeftOut{TestSet: testSetID, TestCase: tcsName, Key: form.Key, FileName: fileName, Path: pathAt(form.Paths, j)})
				}
			}

			tc.HTTPReq.Form[i].Paths = newPaths
			// Written to the assets above; never stored in the test case.
			// The captured files are gone (copied and removed): a later save
			// of this test case keeps the part where it now is (Case 1a).
			tc.HTTPReq.Form[i].FileContents = nil
			tc.HTTPReq.Form[i].Captured = nil
			if allFilesPersisted {
				tc.HTTPReq.Form[i].Values = nil
			}
		}
	}
	return nil
}
