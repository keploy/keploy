package mockdb

import (
	"bufio"
	"bytes"
	"context"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	yamlLib "gopkg.in/yaml.v3"
)

// A test set's mock file is rewritten in place after a replay: the prune
// (UpdateMocks) drops the mocks no test consumed, and the noise write-back
// (PersistMockNoise) folds learned request-body noise into the mocks. Both
// used to read and decode the whole file, then write it back. A mock's YAML
// parse tree is ~10x its text, so on a 335 MB recording that peaked at 7 GiB
// and was OOM-killed — taking the recording, which the caller had not yet
// persisted anywhere else, with it.
//
// Both now stream: each mock is read, decoded, judged and (if it stays)
// written to a sibling temp file before the next one is read (a document the
// rewrite does not re-encode is copied as read: fileDoc.verbatim), so a rewrite
// holds one mock at a time whatever the file's size. The temp file replaces
// the original only once every mock is written, so a rewrite that fails, is
// cancelled or dies part way leaves the original as it was.

// fileDoc is one document of a yaml/json mock file, read and decoded.
type fileDoc struct {
	// mocks is the document's mock; none when the decoders skipped it.
	mocks []*models.Mock
	// raw is the document as read (see yaml.MockReader.ReadNextDocBytes).
	raw []byte
	// off and n are where, in the file, the bytes mocks were decoded from
	// are: raw's, but for the document before an unfinished separator, whose
	// mock is decoded from raw's whole lines.
	off int64
	n   int
	// name and kind are the document's own, when it parsed: for a document
	// the decoders skipped, they say what was skipped.
	name string
	kind models.Kind
	// doc is a YAML document as parsed (of an incomplete one, its whole
	// lines); nil for NDJSON, or when it does not parse.
	doc *yaml.NetworkTrafficDoc
	// separator says raw is no document: only the start of the separator
	// the file ends in (see nextDoc).
	separator bool
	// parseErr is, when the document before that separator does not parse,
	// the parse's error, which nextDoc's readErr does not carry.
	parseErr error
	// cutErr is, of an incomplete NDJSON line whose JSON parses, why its
	// spec does not decode.
	cutErr error
	// verbatim says a rewrite copies raw rather than re-encoding mocks:
	//   - the decoders skipped the document (an enterprise-only kind with no
	//     mapper registered, a kind, a connection-failure field or value this
	//     keploy does not know): what this keploy cannot decode it cannot
	//     judge, and dropping it would delete, from the user's recording,
	//     mocks that a newer keploy (or keploy enterprise) wrote and would
	//     replay;
	//   - it is a connection failure (copiedVerbatim): nothing in this keploy
	//     changes one (the prune keeps it, see pruneKeeps, and no noise is
	//     learned for it), and the copy keeps it as the keploy that recorded
	//     it wrote it;
	//   - it is the file's incomplete last document (see nextDoc);
	//   - persistLearned took the zero-decode fast path (fastSkipped) for a
	//     non-target document it changes nothing of.
	// (persistLearned also copies any decoded document it changes nothing of.)
	verbatim bool
	// fastSkipped says nextDocForPersist bypassed full YAML/JSON decoding for
	// this non-target standard mock document so persistLearned can copy raw
	// verbatim while still counting it in totalMocks.
	fastSkipped bool
	// unterminated says raw is the file's last document and ends part-way
	// through a line.
	unterminated bool
	// incomplete says it is the file's last document, ending part-way
	// through a line, and the read skipped it (see nextDoc). A rewrite does
	// not copy it: it moves it aside (mockFileRewriter.copyDoc).
	incomplete bool
	// inPlace is true when decodeYAMLDocInPlace decoded this document in one
	// pass without building a yaml.Node tree.
	inPlace bool
}

// nextDoc reads and decodes the reader's next document. readErr is io.EOF
// after the last document, or the error reading or parsing one; decodeErr is
// the error decoding a parsed one. Either fails the whole test set, except for
// the file's last document when the file ends part-way through a line
// (yaml.MockReader.Unterminated): a write that was interrupted (the recorder
// killed, the disk full; writeMockDoc writes a large document in pieces) leaves
// exactly that, and losing that one mock must not fail every test in the set.
//
// Such a YAML document is never served. That it parses, or even decodes,
// proves nothing: yaml.v3 reads almost any prefix of a document, and what it
// reads is the recorded mock with everything after the cut missing (a status
// code of 2, a URL cut short, a time with no clock). It is skipped, with one
// WARN naming the mock file, and a rewrite moves it aside. The one
// exception is a file that stops inside the separator before the next
// document (its last line is "-" or "--"): the document before the separator
// is complete, and is read as any other. An NDJSON line is a whole JSON object
// or does not parse, so a last line with no newline is read when it parses and
// decodes, and skipped, the same way, when it does not.
//
// rewrite says the caller rewrites the file (the prune, the noise write-back):
// it reports what it keeps as written at Debug, as a read of the set already
// reported it. logger is the caller's, naming the mock file.
func nextDoc(reader *yaml.MockReader, logger *zap.Logger, rewrite bool) (d fileDoc, readErr, decodeErr error) {
	raw, err := readNextNonEmptyDoc(reader)
	if err != nil {
		return d, err, nil
	}
	return decodeDocBytes(raw, reader.Format(), reader.Unterminated(), reader.DocOffset(), reader.LineNum(), logger, rewrite, true)
}

// nextDocBorrowed is nextDoc for streaming callers (decodeMockDocs, UpdateMocks)
// that process one document per iteration without retaining d.raw across reads
// or needing a parsed yaml.NetworkTrafficDoc tree (d.doc). It borrows the
// reader's reusable buffer and decodes YAML documents in a single pull-event
// pass via decodeYAMLDocInPlace.
func nextDocBorrowed(reader *yaml.MockReader, logger *zap.Logger, rewrite bool) (d fileDoc, readErr, decodeErr error) {
	raw, err := readNextNonEmptyDocBorrowed(reader)
	if err != nil {
		return d, err, nil
	}
	return decodeDocBytes(raw, reader.Format(), reader.Unterminated(), reader.DocOffset(), reader.LineNum(), logger, rewrite, false)
}

// nextDocForPersist reads the reader's next document for persistLearnedLocked.
// Non-target, non-last, terminated documents of known standard kinds (or kinds
// with a registered YAML mapper) bypass full YAML/JSON decoding and are
// returned with verbatim=true and fastSkipped=true so they can be streamed
// verbatim. Target mocks, the last/EOF or unterminated document, connection
// failures, fault kinds, documents carrying a spec.fault key, unknown/empty
// kinds, and non-standard header layouts fall back to full decoding via
// decodeDocBytes.
//
// Trade-off: for YAML files, bypassing full YAML unmarshaling on non-last,
// non-target documents means syntax or spec-decode errors inside an untouched
// earlier YAML document are copied verbatim rather than failing
// PersistMockNoise (the final document at EOF is always decoded so truncated
// writes fail loudly, and GetTestSetMocks / UpdateMocks still decode every
// document). For NDJSON, every line's JSON syntax is still validated by the
// envelope unmarshal in mockDocHeaderJSON.
func nextDocForPersist(reader *yaml.MockReader, logger *zap.Logger, targets map[string]models.MockState) (d fileDoc, readErr, decodeErr error) {
	raw, err := readNextNonEmptyDocBorrowed(reader)
	if err != nil {
		return d, err, nil
	}
	unterminated := reader.Unterminated()
	atEOF := reader.AtEOF()
	off := reader.DocOffset()
	format := reader.Format()
	if !unterminated && !atEOF {
		if name, kind, ok := mockDocHeader(raw, format); ok && isFastCopyKind(kind, format) {
			if _, wanted := targets[name]; !wanted {
				return fileDoc{
					raw:         raw,
					off:         off,
					n:           len(raw),
					name:        name,
					kind:        kind,
					verbatim:    true,
					fastSkipped: true,
				}, nil, nil
			}
		}
	}
	return decodeDocBytes(raw, format, unterminated, off, reader.LineNum(), logger, true, false)
}

// readNextNonEmptyDoc advances reader to the next document with non-whitespace
// content, returning an owned slice matching ReadNextDocBytes /
// ReadNextDocJSONBytes.
func readNextNonEmptyDoc(reader *yaml.MockReader) ([]byte, error) {
	for {
		raw, err := reader.ReadNextDocument()
		if err != nil {
			return nil, err
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		return raw, nil
	}
}

// readNextNonEmptyDocBorrowed advances reader to the next document with
// non-whitespace content, returning a slice borrowed from reader's reusable
// buffer (valid until the next read on reader).
func readNextNonEmptyDocBorrowed(reader *yaml.MockReader) ([]byte, error) {
	for {
		raw, err := reader.ReadNextDocumentBorrowed()
		if err != nil {
			return nil, err
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		return raw, nil
	}
}

// decodeDocBytes parses and decodes one raw document read by yaml.MockReader.
// When needDoc is false, YAML documents use the one-pass pull-event decoder
// (decodeYAMLDocInPlace) and fall back to yamlLib.Unmarshal + decodeMocks only
// when needed; when needDoc is true (MockFileReader), d.doc is populated via
// yamlLib.Unmarshal as before.
func decodeDocBytes(raw []byte, format yaml.Format, unterminated bool, off int64, lineNum int, logger *zap.Logger, rewrite bool, needDoc bool) (d fileDoc, readErr, decodeErr error) {
	d.raw, d.unterminated = raw, unterminated
	d.off, d.n = off, len(raw)
	if format == yaml.FormatJSON {
		var parsed yaml.NetworkTrafficDocJSON
		var err error
		if uerr := json.Unmarshal(raw, &parsed); uerr != nil {
			err = fmt.Errorf("failed to decode JSON at line %d: %w", lineNum, uerr)
		}
		doc := &parsed
		if d.unterminated && err == nil {
			d.cutErr = jsonDocDecodeErr(doc)
		}
		if d.unterminated && (err != nil || d.cutErr != nil) {
			d.verbatim, d.incomplete = true, true
			if err == nil {
				d.name, d.kind = doc.Name, doc.Kind
			}
			reportIncompleteTail(logger, rewrite, yaml.FormatJSON, d.name)
			return d, nil, nil
		}
		if err != nil {
			return d, err, nil
		}
		d.name, d.kind = doc.Name, doc.Kind
		d.mocks, decodeErr = decodeMocksJSON([]*yaml.NetworkTrafficDocJSON{doc}, logger, rewrite)
	} else {
		var doc *yaml.NetworkTrafficDoc
		var err error
		if d.unterminated {
			lastLine := bytes.LastIndexByte(raw, '\n') + 1
			if !separatorPrefix(raw[lastLine:]) {
				d.verbatim, d.incomplete = true, true
				// Named from its whole lines only: the unfinished one may be
				// the name, cut short.
				if whole, perr := parseYAMLDoc(raw[:lastLine]); perr == nil {
					d.name, d.kind, d.doc = whole.Name, whole.Kind, whole
				}
				reportIncompleteTail(logger, rewrite, yaml.FormatYAML, d.name)
				return d, nil, nil
			}
			// The document before the unfinished separator is complete.
			if len(bytes.TrimSpace(raw[:lastLine])) == 0 {
				// Nothing but the start of a separator: no document.
				d.verbatim, d.separator = true, true
				return d, nil, nil
			}
			whole, perr := parseYAMLDoc(raw[:lastLine])
			if perr != nil {
				d.parseErr = perr
				return d, errors.New("failed to decode the mock document before the unfinished separator at the end of the file"), nil
			}
			doc, d.n = whole, lastLine
		} else {
			if !needDoc {
				if mocks, name, kind, handled, derr := decodeYAMLDocInPlace(raw, logger, rewrite); handled {
					d.name, d.kind = name, kind
					if derr != nil {
						return d, nil, derr
					}
					d.mocks = mocks
					d.inPlace = true
					d.verbatim = len(d.mocks) == 0 || copiedVerbatim(d.mocks)
					return d, nil, nil
				}
				if fastDoc, ok := decodeYAMLDocToNetworkTrafficDoc(raw); ok {
					doc = fastDoc
				}
			}
			if doc == nil {
				var parsed yaml.NetworkTrafficDoc
				if uerr := yamlLib.Unmarshal(raw, &parsed); uerr != nil {
					err = fmt.Errorf("failed to decode YAML at line %d: %w", lineNum, uerr)
				} else {
					doc = &parsed
				}
			}
		}
		if err != nil {
			return d, err, nil
		}
		d.name, d.kind, d.doc = doc.Name, doc.Kind, doc
		d.mocks, decodeErr = decodeMocks([]*yaml.NetworkTrafficDoc{doc}, logger, rewrite)
	}
	if decodeErr != nil {
		// Named, for MockFileReader; every other caller fails on decodeErr.
		d.mocks = nil
		return d, nil, decodeErr
	}
	d.verbatim = len(d.mocks) == 0 || copiedVerbatim(d.mocks)
	return d, nil, nil
}

// isFastCopyKind reports whether kind is a standard, non-fault, non-connection-
// failure mock kind that decodeMocks/decodeMocksJSON decodes directly without
// skipping at Debug. Unknown kinds, ConnectionFailure, and fault kinds return
// false so they continue through full decoding and keep their Debug reporting.
func isFastCopyKind(kind models.Kind, format yaml.Format) bool {
	switch kind {
	case models.HTTP, models.DNS, models.Mongo, models.GRPC_EXPORT,
		models.GENERIC, models.PostgresV2, models.MySQL,
		models.HTTP2, models.PostgresV3:
		return true
	}
	if format != yaml.FormatJSON && hasMapperForKind(kind) {
		return true
	}
	return false
}

// mockDocHeader extracts top-level name and kind from the header of a raw mock
// document without parsing its spec. Returns ok=false for any non-standard
// layout (missing/duplicate/quoted/post-spec name or kind) so callers fall
// back to full decoding.
func mockDocHeader(doc []byte, format yaml.Format) (string, models.Kind, bool) {
	if format == yaml.FormatJSON {
		return mockDocHeaderJSON(doc)
	}
	return mockDocHeaderYAML(doc)
}

func mockDocHeaderYAML(doc []byte) (string, models.Kind, bool) {
	var name, kind string
	for rest := doc; len(rest) > 0; {
		line := rest
		if i := bytes.IndexByte(rest, '\n'); i >= 0 {
			line, rest = rest[:i], rest[i+1:]
		} else {
			rest = nil
		}
		if n := len(line); n > 0 && line[n-1] == '\r' {
			line = line[:n-1]
		}
		trimmed := bytes.TrimLeft(line, " \t")
		if len(trimmed) == 0 || trimmed[0] == '#' {
			continue
		}
		// Reject any indented line before spec: (such as a multi-line plain
		// scalar continuation on name:/kind: or nested blocks).
		if len(trimmed) != len(line) {
			return "", "", false
		}
		switch {
		case bytes.HasPrefix(line, []byte("spec:")):
			// spec: must introduce a block mapping (only optional whitespace
			// or a comment after ':'), never flow syntax or a YAML alias.
			tail := bytes.TrimSpace(line[len("spec:"):])
			if len(tail) > 0 && tail[0] != '#' {
				return "", "", false
			}
			if name == "" || kind == "" {
				return "", "", false
			}
			if hasPostSpecHazardYAML(rest) {
				return "", "", false
			}
			return name, models.Kind(kind), true
		case bytes.HasPrefix(line, []byte("version:")):
			after := line[len("version:"):]
			if len(after) == 0 || (after[0] != ' ' && after[0] != '\t') {
				return "", "", false
			}
			if !isSimpleVersionScalar(bytes.TrimSpace(after)) {
				return "", "", false
			}
		case bytes.HasPrefix(line, []byte("name:")):
			if name != "" {
				return "", "", false
			}
			after := line[len("name:"):]
			if len(after) == 0 || (after[0] != ' ' && after[0] != '\t') {
				return "", "", false
			}
			val := bytes.TrimSpace(after)
			if !isSimpleHeaderScalar(val) {
				return "", "", false
			}
			name = string(val)
		case bytes.HasPrefix(line, []byte("kind:")):
			if kind != "" {
				return "", "", false
			}
			after := line[len("kind:"):]
			if len(after) == 0 || (after[0] != ' ' && after[0] != '\t') {
				return "", "", false
			}
			val := bytes.TrimSpace(after)
			if !isSimpleHeaderScalar(val) {
				return "", "", false
			}
			kind = string(val)
		default:
			// Unknown top-level key before spec: (could open a multi-line
			// scalar or YAML merge key); fall back to full decoding.
			return "", "", false
		}
	}
	return "", "", false
}

// hasPostSpecHazardYAML reports whether the bytes after `spec:` may contain a
// column-0 name:/kind: duplicate key (yaml.v3 rejects duplicate mapping keys
// with "already defined" rather than keeping the last value, so falling back
// preserves the decode error), a YAML merge key (`<<:`), or a `fault:` key that
// full decoding would skip at Debug rather than count as a normal mock.
func hasPostSpecHazardYAML(rest []byte) bool {
	if bytes.HasPrefix(rest, []byte("name:")) ||
		bytes.HasPrefix(rest, []byte("kind:")) ||
		bytes.HasPrefix(rest, []byte(`"name"`)) ||
		bytes.HasPrefix(rest, []byte(`'name'`)) ||
		bytes.HasPrefix(rest, []byte(`"kind"`)) ||
		bytes.HasPrefix(rest, []byte(`'kind'`)) ||
		bytes.Contains(rest, []byte("\nname:")) ||
		bytes.Contains(rest, []byte("\nkind:")) ||
		bytes.Contains(rest, []byte("\n\"name\"")) ||
		bytes.Contains(rest, []byte("\n'name'")) ||
		bytes.Contains(rest, []byte("\n\"kind\"")) ||
		bytes.Contains(rest, []byte("\n'kind'")) ||
		bytes.Contains(rest, []byte("<<:")) ||
		bytes.Contains(rest, []byte(`"fault"`)) ||
		bytes.Contains(rest, []byte(`'fault'`)) {
		return true
	}
	for s := rest; len(s) > 0; {
		i := bytes.Index(s, []byte("fault:"))
		if i < 0 {
			return false
		}
		if i == 0 || s[i-1] == ' ' || s[i-1] == '\t' || s[i-1] == '\n' || s[i-1] == '\r' || s[i-1] == '{' || s[i-1] == ',' {
			return true
		}
		s = s[i+len("fault:"):]
	}
	return false
}

// mockDocHeaderJSON unmarshals only the top-level JSON envelope (kind, name,
// and raw spec) without decoding the protocol-specific spec body. This keeps
// exact encoding/json semantics (case-insensitive keys, JSON escapes,
// last-key-wins duplicates, full line syntax validation, and spec.fault
// detection via jsonSpecFault).
func mockDocHeaderJSON(doc []byte) (string, models.Kind, bool) {
	var hdr struct {
		Kind models.Kind     `json:"kind"`
		Name string          `json:"name"`
		Spec json.RawMessage `json:"spec"`
	}
	if err := json.Unmarshal(doc, &hdr); err != nil {
		return "", "", false
	}
	if hdr.Name == "" || hdr.Kind == "" {
		return "", "", false
	}
	specTrimmed := bytes.TrimSpace(hdr.Spec)
	if len(specTrimmed) == 0 || specTrimmed[0] != '{' {
		return "", "", false
	}
	if jsonSpecFault(hdr.Spec) != nil {
		return "", "", false
	}
	return hdr.Name, hdr.Kind, true
}

// isSimpleVersionScalar reports whether val is a single-line plain version
// string such as api.keploy.io/v1beta1 (no quotes, spaces, comments, or colons).
func isSimpleVersionScalar(val []byte) bool {
	if len(val) == 0 {
		return false
	}
	for _, c := range val {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '/' {
			continue
		}
		return false
	}
	return true
}

// isSimpleHeaderScalar reports whether val is an unquoted plain identifier
// safe to read without a full YAML parser (no quotes, comments, spaces,
// escapes, or YAML null literals).
func isSimpleHeaderScalar(val []byte) bool {
	if len(val) == 0 {
		return false
	}
	if bytes.Equal(val, []byte("null")) || bytes.Equal(val, []byte("Null")) || bytes.Equal(val, []byte("NULL")) {
		return false
	}
	for _, c := range val {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			continue
		}
		return false
	}
	return true
}

// separatorPrefix reports whether line, the unfinished last line of a mock
// file, is the start of the "---" separator keploy writes, at the start of a
// line, before the next document.
func separatorPrefix(line []byte) bool {
	return len(line) > 0 && len(line) < 3 && bytes.HasPrefix([]byte("---"), line)
}

// parseYAMLDoc parses one YAML mock document; the error is the parse's, or
// says it is empty.
func parseYAMLDoc(data []byte) (*yaml.NetworkTrafficDoc, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, errors.New("the document is empty")
	}
	var doc yaml.NetworkTrafficDoc
	if err := yamlLib.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	return &doc, nil
}

// jsonDocDecodeErr is, without logging, the error the decoders return for an
// NDJSON document: nil when they take it (skipping it counts: that is not an
// error).
func jsonDocDecodeErr(doc *yaml.NetworkTrafficDocJSON) error {
	_, err := decodeMocksJSON([]*yaml.NetworkTrafficDocJSON{doc}, zap.NewNop(), true)
	return err
}

// reportIncompleteTail says that the mock file's last mock does not end with
// a newline and was not read (see nextDoc): at WARN on a read of the set, at
// Debug on a rewrite, which copies it as written.
func reportIncompleteTail(logger *zap.Logger, rewrite bool, format yaml.Format, name string) {
	if rewrite {
		logger.Debug("the mock file's last mock does not end with a newline; the rewrite moves it aside", zap.String("mock", name))
		return
	}
	if format == yaml.FormatJSON {
		// A whole NDJSON line that decodes is read (nextDoc): this one does
		// not, and a newline would not make it.
		logger.Warn("the last line of the mock file does not end with a newline and is not a whole mock, probably because a write was interrupted (the recorder stopped, or the disk filled), and was not read",
			zap.String("mock", name),
			zap.String("next_step", "re-record the test set"))
		return
	}
	logger.Warn("the last mock in the mock file does not end with a newline, probably because a write was interrupted (the recorder stopped, or the disk filled), and was not read",
		zap.String("mock", name),
		zap.String("next_step", "re-record the test set; if you saved this file by hand, add a final newline"))
}

// copiedVerbatim reports whether a decoded document is one a rewrite copies
// as read rather than re-encodes (see fileDoc.verbatim).
func copiedVerbatim(mocks []*models.Mock) bool {
	return len(mocks) == 1 && mocks[0].Kind == models.ConnectionFailure
}

// pruneKeeps reports whether the prune keeps mock. A kept, consumed mock
// also takes the request-body noise the replay learned for it.
func pruneKeeps(mock *models.Mock, mockNames map[string]models.MockState, pruneBefore, startupCutoffTime time.Time) bool {
	if mock.Spec.Metadata["type"] == "config" {
		return true
	}
	// The prune drops what no test consumed. Nothing consumes a connection
	// failure at replay yet, so "not consumed" says nothing about whether one
	// is needed, and pruning it would delete it from a recording made by a
	// keploy that replays it. (The yaml/json prune copies these documents
	// before asking, see nextDoc; the gob prune asks here.)
	if mock.Kind == models.ConnectionFailure {
		return true
	}
	// An answer the client never read is never served (models.Mock.
	// IsUndelivered), so never consumed: the recording keeps it, as it says
	// what the dependency answered.
	if mock.IsUndelivered() {
		return true
	}
	if st, ok := mockNames[mock.Name]; ok {
		// Persist any request-body noise detected during schema-based
		// auto-replay matching (config.Test.SchemaNoiseDetection) onto the
		// disk-read mock before it is re-written. Stored uniformly on the
		// kind-agnostic MockSpec.ReqBodyNoise for every parser (HTTP included).
		// The learn step's variables ride the same way (mergeLearned); the
		// variables bound at this mock by others were written by
		// PersistLearned, before any prune.
		mergeLearned(mock, st, nil)
		return true
	}
	// Session read-through mocks (deduplicated read-only cache-warming calls)
	// may not be consumed in every batch or subset replay, so RemoveUnusedMocks
	// must retain them for future cold-cache replays. Checked AFTER mergeLearned
	// so noise learned on a consumed read-through mock is still persisted.
	if mock.IsReadThrough() {
		return true
	}
	// Preserve mocks written after replay start.
	if !mock.Spec.ReqTimestampMock.IsZero() && mock.Spec.ReqTimestampMock.After(pruneBefore) {
		return true
	}
	// Keep startup/init mocks: every mock recorded before startupCutoffTime
	// (app boot up to and including the first StartupMockTestCaseWindow test
	// cases) is connection-level or app-init traffic (DNS, TLS, DB handshake,
	// config fetch, etc.) plus the outbound calls of those early tests. In
	// multi-test-set replays without app restart, these won't be consumed in
	// later test-sets but are still needed for app startup on future replays.
	return !startupCutoffTime.IsZero() && !mock.Spec.ReqTimestampMock.IsZero() &&
		mock.Spec.ReqTimestampMock.Before(startupCutoffTime)
}

// mockFileRewriter writes the replacement of a yaml/json mock file one mock
// at a time, into a temp file beside it: each mock it writes (write) encoded
// exactly as the recorder-side rewrite always encoded it, and each document
// it copies (copyDoc) as the file held it. Nothing touches the original until
// commit.
type mockFileRewriter struct {
	logger     *zap.Logger
	root       string
	dir        string
	fileName   string
	format     yaml.Format
	targetPath string

	tmp     *os.File
	tmpPath string
	w       *bufio.Writer
	jsonEnc *json.Encoder
	written int
	done    bool
	// incomplete is the source's incomplete last document, which commit
	// moves aside (see copyDoc).
	incomplete []byte
}

func newMockFileRewriter(logger *zap.Logger, root, dir, fileName string, format yaml.Format) *mockFileRewriter {
	return &mockFileRewriter{
		logger:     logger,
		root:       root,
		dir:        dir,
		fileName:   fileName,
		format:     format,
		targetPath: filepath.Join(dir, fileName+"."+format.FileExtension()),
	}
}

// open creates the temp file on the first write, so a rewrite that keeps
// nothing never creates one.
func (rw *mockFileRewriter) open() error {
	if err := yaml.MkdirAllInRecording(rw.root, rw.dir, 0o755); err != nil {
		return err
	}
	tmp, err := yaml.CreateTempInRecording(rw.root, rw.dir, rw.fileName+".*.tmp", 0o600)
	if err != nil {
		return err
	}
	rw.tmp, rw.tmpPath = tmp, tmp.Name()
	rw.w = bufio.NewWriterSize(tmp, 256*1024)
	if rw.format == yaml.FormatJSON {
		rw.jsonEnc = json.NewEncoder(rw.w)
		return nil
	}
	if version := utils.GetVersionAsComment(); version != "" {
		if _, err := rw.w.WriteString(version); err != nil {
			return err
		}
	}
	return nil
}

// copyDoc puts a document nextDoc read, and the rewrite does not re-encode
// (fileDoc.verbatim, or any document the noise write-back changes nothing of:
// persistLearned), in the replacement as it was read,
// ending with a newline, so the replacement always ends with one and a later
// append starts on a line of its own. Two documents at the end of a file that does not end
// with a newline are not copied:
//   - the last document the read skipped (fileDoc.incomplete) is held back,
//     and commit moves it aside;
//   - the start of a separator ("-", "--") a write stopped in is dropped: the
//     document before it is whole, and is copied without it.
func (rw *mockFileRewriter) copyDoc(d fileDoc) error {
	if d.incomplete {
		rw.incomplete = bytes.Clone(d.raw)
		return nil
	}
	raw := d.raw
	if d.unterminated && rw.format != yaml.FormatJSON {
		// A YAML document the read took ends inside a separator (nextDoc).
		raw = raw[:bytes.LastIndexByte(raw, '\n')+1]
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	return rw.writeRaw(raw)
}

// writeRaw copies one document into the replacement unchanged: one line of
// NDJSON (which the reader hands back without its newline), or one YAML
// document between separators (with the newline of its every line).
func (rw *mockFileRewriter) writeRaw(doc []byte) error {
	if rw.tmp == nil {
		if err := rw.open(); err != nil {
			return err
		}
	}
	if rw.format != yaml.FormatJSON && rw.written > 0 {
		if _, err := rw.w.WriteString("---\n"); err != nil {
			return err
		}
	}
	if _, err := rw.w.Write(doc); err != nil {
		return err
	}
	if rw.format == yaml.FormatJSON {
		if err := rw.w.WriteByte('\n'); err != nil {
			return err
		}
	}
	rw.written++
	return nil
}

func (rw *mockFileRewriter) write(mock *models.Mock) error {
	if rw.tmp == nil {
		if err := rw.open(); err != nil {
			return err
		}
	}
	if rw.format == yaml.FormatJSON {
		// NDJSON: one JSON object per line. The JSON write path is fully
		// yaml-free — EncodeMockJSON covers every kind that keploy records
		// (HTTP, DNS, Generic, Redis, Kafka, HTTP/2, gRPC, PostgresV2, MySQL,
		// Mongo). An unexpected kind is an error rather than a silent
		// fallback through yaml.Node.
		jsonDoc, handled, err := EncodeMockJSON(mock, rw.logger)
		if err != nil {
			return err
		}
		if !handled {
			return fmt.Errorf("mockdb: unsupported mock kind %q for JSON format", mock.Kind)
		}
		// json.Encoder appends the trailing newline.
		if err := rw.jsonEnc.Encode(jsonDoc); err != nil {
			return err
		}
		rw.written++
		return nil
	}
	if rw.written > 0 {
		if _, err := rw.w.WriteString("---\n"); err != nil {
			return err
		}
	}
	buf := getDocBuffer()
	defer putDocBuffer(buf)
	v, inPlace, err := encodeMockInPlace(mock)
	if err != nil {
		return err
	}
	if inPlace {
		if yaml.NeedsQuoting(v) {
			q, err := yaml.EncodeQuoted(v)
			if err != nil {
				return err
			}
			v = q
		}
		if err := encodeYAMLDoc(buf, v); err != nil {
			return err
		}
	} else {
		mockYaml, err := EncodeMock(mock, rw.logger)
		if err != nil {
			return err
		}
		if err := encodeYAMLDoc(buf, &mockYaml); err != nil {
			return err
		}
	}
	if _, err := rw.w.Write(buf.Bytes()); err != nil {
		return err
	}
	rw.written++
	return nil
}

// commit puts the rewritten file in place of the original. A rewrite that
// kept no mock removes the original instead, as a prune that keeps nothing
// always has. The source's incomplete last document, which the rewrite did
// not copy (copyDoc), is first written to a sibling file,
// <file>.incomplete-<unix nanos>, which nothing reads, and one WARN names
// both; when that copy or the replace fails, the copy is removed and the
// original left as it was.
func (rw *mockFileRewriter) commit() error {
	if rw.done {
		return errors.New("mockdb: rewrite already finished")
	}
	var aside string
	if rw.incomplete != nil {
		aside = fmt.Sprintf("%s.incomplete-%d", rw.targetPath, time.Now().UnixNano())
		if err := writeAsideFile(rw.root, aside, rw.incomplete, 0o644); err != nil {
			_ = yaml.RemoveInRecording(rw.root, aside)
			return fmt.Errorf("failed to move the incomplete last mock of %s aside: %w", rw.targetPath, err)
		}
	}
	if err := rw.replace(); err != nil {
		if aside != "" {
			_ = yaml.RemoveInRecording(rw.root, aside)
		}
		return err
	}
	if aside != "" {
		nextStep := "the moved-aside line is not a mock this keploy reads: delete it, or re-record the test set"
		if rw.format != yaml.FormatJSON {
			nextStep = "if the moved-aside text is a whole mock you saved by hand, append it back to the mock file, after a --- line, with a final newline; otherwise delete it, or re-record the test set"
		}
		rw.logger.Warn("the mock file's last mock did not end with a newline (an interrupted write, or a mock saved by hand without its final newline), so it was not read; the rewrite moved it aside",
			zap.String("mock_file", rw.targetPath),
			zap.String("moved_to", aside),
			zap.String("next_step", nextStep))
	}
	return nil
}

// writeAsideFile is yaml.WriteFileInRecording, replaceable by tests (a copy that cannot be
// written whole: the disk is full).
var writeAsideFile = yaml.WriteFileInRecording

// replace puts the rewritten file in place of the original, or removes the
// original when the rewrite kept nothing.
func (rw *mockFileRewriter) replace() error {
	if rw.tmp == nil {
		rw.done = true
		if err := yaml.RemoveInRecording(rw.root, rw.targetPath); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if err := rw.w.Flush(); err != nil {
		return err
	}
	if err := rw.tmp.Sync(); err != nil {
		return err
	}
	err := rw.tmp.Close()
	rw.tmp = nil
	if err != nil {
		return err
	}
	fileMode, err := resolveMockFileMode(rw.root, rw.targetPath)
	if err != nil {
		return err
	}
	if err := yaml.ChmodInRecording(rw.root, rw.tmpPath, fileMode); err != nil {
		return err
	}
	if err := replaceFile(rw.logger, rw.root, rw.tmpPath, rw.targetPath); err != nil {
		return err
	}
	rw.done = true
	return nil
}

// discard drops a rewrite that was not committed, leaving the original as it
// was. A no-op after commit, so callers defer it.
func (rw *mockFileRewriter) discard() {
	if rw.done {
		return
	}
	rw.done = true
	if rw.tmp != nil {
		_ = rw.tmp.Close()
	}
	if rw.tmpPath != "" {
		_ = yaml.RemoveInRecording(rw.root, rw.tmpPath)
	}
}

// forEachGobMock decodes a mocks.gob file one mock at a time and hands each
// to fn. The async writer holds one *gob.Encoder alive for the whole
// session, so the on-disk file is a single continuous gob stream — mirrored
// here with one *gob.Decoder that keeps the type table live across Decode
// calls. Mid-stream ErrUnexpectedEOF is treated as end-of-data (partial write
// from a crashed writer — we lose the tail mock, not the batch).
//
// Constraint: because the encoder session owns the type table, you cannot
// usefully append to an existing mocks.gob from a fresh encoder — the new
// encoder's type table will conflict. Readers that need to merge multiple
// sessions must read each file independently.
//
// path is a file of the recording at root, and is opened only inside it
// (yaml.OpenInRecording).
func forEachGobMock(root, path string, fn func(*models.Mock) error) error {
	_, err := forEachGobMockCut(root, path, fn)
	return err
}

// forEachGobMockCut is forEachGobMock that also says whether the stream ended
// part-way through a mock (cut): the file was cut, as an interrupted write
// leaves it, and that last mock was not read.
func forEachGobMockCut(root, path string, fn func(*models.Mock) error) (cut bool, err error) {
	f, err := yaml.OpenInRecording(root, path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	br := bufio.NewReader(f)
	// Verify the magic header. Files recorded before v1 did not emit
	// a header; we reject them with a clear error rather than decoding
	// a garbled Mock struct. Bump gobMockMagic to v2 when the on-disk
	// format changes in a breaking way.
	magic := make([]byte, len(gobMockMagic))
	if _, err := io.ReadFull(br, magic); err != nil {
		return false, fmt.Errorf("read gob mock magic: %w (file may be truncated or not a keploy gob mock)", err)
	}
	if string(magic) != gobMockMagic {
		return false, fmt.Errorf("gob mock file %s: unrecognized magic %q (want %q) — the file was written by a different keploy version", path, magic, gobMockMagic)
	}
	dec := gob.NewDecoder(br)
	for {
		var m models.Mock
		if err := dec.Decode(&m); err != nil {
			if err == io.EOF {
				return false, nil
			}
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return true, nil
			}
			return false, fmt.Errorf("decode gob mock: %w", err)
		}
		// Clearing on READ (not just on write) also repairs the recordings
		// already on disk (clearRuntimeOnly).
		clearRuntimeOnly(&m)
		// A fault mock is held under its fault kind (gobKinded): HttpFault
		// is an HTTP mock, GrpcFault a gRPC one. One with no fault stays of
		// that kind, which no parser takes: never served as a whole answer.
		if base, ok := models.FaultBaseKind(m.Kind); ok && m.Spec.Fault != nil {
			m.Kind = base
		}
		if err := fn(&m); err != nil {
			return false, err
		}
	}
}

// gobFileRewriter writes the replacement of a mocks.gob one mock at a time
// into a temp file beside it — a fresh single-encoder stream with the magic
// header, since gob does not support append — and renames it over the
// original on commit. Nothing touches the original until then.
type gobFileRewriter struct {
	root    string
	gobPath string
	tmp     *os.File
	tmpPath string
	bw      *bufio.Writer
	enc     *gob.Encoder
	done    bool
}

// newGobFileRewriter creates the temp file with mocks.gob's permissions.
// os.CreateTemp creates its file 0600, so without the chmod the rewrite would
// quietly narrow mocks.gob from whatever mode the record writer produced
// (typically 0644 via umask 0022) down to owner-only, which breaks replay for
// any other user/process on the box. Stat before CreateTemp: if the source
// file is gone, fall back to the same mode the gob writer uses when it opens
// mocks.gob fresh (0644) so we do not introduce a new mode-inheritance path.
func newGobFileRewriter(root, gobPath string) (*gobFileRewriter, error) {
	dir := filepath.Dir(gobPath)
	base := filepath.Base(gobPath)
	var originalMode os.FileMode = 0644
	if info, statErr := yaml.StatInRecording(root, gobPath); statErr == nil {
		originalMode = info.Mode().Perm()
	}
	tmp, err := yaml.CreateTempInRecording(root, dir, base+".rewrite.*.tmp", 0o600)
	if err != nil {
		return nil, fmt.Errorf("create gob rewrite tmp: %w", err)
	}
	rw := &gobFileRewriter{root: root, gobPath: gobPath, tmp: tmp, tmpPath: tmp.Name()}
	// Must happen before any concurrent reader observes the renamed file.
	if err := yaml.ChmodInRecording(root, rw.tmpPath, originalMode); err != nil {
		rw.discard()
		return nil, fmt.Errorf("chmod gob rewrite tmp to %o: %w", originalMode, err)
	}
	rw.bw = bufio.NewWriterSize(tmp, 256*1024)
	if _, err := rw.bw.WriteString(gobMockMagic); err != nil {
		rw.discard()
		return nil, fmt.Errorf("write gob magic to rewrite tmp: %w", err)
	}
	rw.enc = gob.NewEncoder(rw.bw)
	return rw, nil
}

func (rw *gobFileRewriter) write(mock *models.Mock) error {
	if err := rw.enc.Encode(gobKinded(persisted(mock))); err != nil {
		return fmt.Errorf("encode mock during gob rewrite: %w", err)
	}
	return nil
}

// commit renames the rewritten stream over mocks.gob. os.Rename on the same
// filesystem is atomic, so a concurrent reader either sees the full old file
// or the full new one.
func (rw *gobFileRewriter) commit() error {
	if rw.done {
		return errors.New("mockdb: gob rewrite already finished")
	}
	if err := rw.bw.Flush(); err != nil {
		return fmt.Errorf("flush gob rewrite tmp: %w", err)
	}
	if err := rw.tmp.Sync(); err != nil {
		return fmt.Errorf("sync gob rewrite tmp: %w", err)
	}
	err := rw.tmp.Close()
	rw.tmp = nil
	if err != nil {
		return fmt.Errorf("close gob rewrite tmp: %w", err)
	}
	if err := yaml.RenameInRecording(rw.root, rw.tmpPath, rw.gobPath); err != nil {
		return fmt.Errorf("rename gob rewrite tmp over %s: %w", rw.gobPath, err)
	}
	rw.done = true
	return nil
}

// discard drops a rewrite that was not committed. A no-op after commit.
func (rw *gobFileRewriter) discard() {
	if rw.done {
		return
	}
	rw.done = true
	if rw.tmp != nil {
		_ = rw.tmp.Close()
	}
	_ = yaml.RemoveInRecording(rw.root, rw.tmpPath)
}

// errStopScan ends a decode-only pass early once it has its answer.
var errStopScan = errors.New("mockdb: scan stopped")

// ctxCheckEvery is how many gob mocks pass between context checks. A
// yaml/json rewrite needs none of its own: its reader checks the context on
// every line. The gob stream has no such reader.
const ctxCheckEvery = 1024

func ctxErrEvery(ctx context.Context, i int) error {
	if i%ctxCheckEvery == 0 {
		return ctx.Err()
	}
	return nil
}
